package drive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"qbackup/internal/state"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(code int, body string, cookies ...string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Set-Cookie": cookies}}
}
func sample(v string) []Cookie {
	return []Cookie{{Name: "id", Value: v, Domain: "quark.cn", Path: "/", Secure: true}}
}
func encoded(v string) []byte { b, _ := json.Marshal(sample(v)); return b }

func TestCookieScopeAndRemoval(t *testing.T) {
	j := newJar(nil)
	u, _ := url.Parse("https://pan.quark.cn/account/info")
	j.receive(u, []*http.Cookie{{Name: "pan", Value: "ok", Path: "/"}, {Name: "valid", Value: "shared", Domain: ".quark.cn", Path: "/"}, {Name: "other", Value: "bad", Domain: "cn"}, {Name: "bad", Value: "bad", Domain: "uop.quark.cn"}, {Name: "specific", Value: "ok"}})
	if got := j.forURL(u); len(got) != 3 {
		t.Fatal(len(got))
	}
	j = newJar(j.all())
	apiURL, _ := url.Parse(api + "member")
	if got := j.forURL(apiURL); len(got) != 1 || got[0].Name != "valid" {
		t.Fatal("bad scope")
	}
	j.receive(u, []*http.Cookie{{Name: "valid", Value: "", MaxAge: -1, Domain: "quark.cn", Path: "/"}})
	if len(j.forURL(apiURL)) != 0 || !j.dirty {
		t.Fatal("expired cookie retained")
	}
}

func TestReauthenticationAndRotation(t *testing.T) {
	var saved []byte
	var starts atomic.Int32
	var changed bool
	c, err := New(Options{UID: "9007199254740993", Credentials: encoded("before"), Save: func(uid string, b []byte) error {
		if uid != "9007199254740993" {
			t.Error("lossy UID")
		}
		saved = b
		return nil
	}, Browser: func(ctx context.Context, in []Cookie, accept func([]Cookie) error) error {
		starts.Add(1)
		return accept(sample("new"))
	}, Transport: transport(func(r *http.Request) (*http.Response, error) {
		cookie, _ := r.Cookie("id")
		switch r.URL.Path {
		case "/desktop/account/userinfo":
			return reply(200, `{"success":true,"data":{"uid":9007199254740993,"mobilekps":"never-log"}}`), nil
		case "/1/clouddrive/member":
			return reply(200, `{"code":0,"data":{"total_capacity":1000,"use_capacity":99}}`), nil
		case "/1/clouddrive/file/sort":
			if cookie.Value == "before" {
				return reply(401, `{"code":31001}`), nil
			}
			if !changed {
				changed = true
				return reply(200, `{"status":200,"data":{"list":[]}}`, "id=rotated; Domain=.quark.cn; Path=/; Secure; HttpOnly"), nil
			}
			if cookie.Value != "rotated" {
				t.Error("did not reuse rotated cookie")
			}
			return reply(200, `{"status":200,"data":{"list":[]}}`), nil
		}
		t.Error("unexpected path", r.URL.Path)
		return reply(400, ""), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, e := c.List(context.Background(), "0"); e != nil {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	if starts.Load() != 1 || !strings.Contains(string(saved), "rotated") {
		t.Fatal("incorrect recovery or persistence")
	}
}

func TestWrongUIDStopped(t *testing.T) {
	for _, test := range []string{"browser", "startup", "cookie-change", "missing"} {
		t.Run(test, func(t *testing.T) {
			var attempts int
			c, _ := New(Options{UID: "123", Credentials: encoded("old"), Save: func(string, []byte) error { t.Fatal("overwriting good credentials"); return nil },
				Browser: func(_ context.Context, _ []Cookie, accept func([]Cookie) error) error { return accept(sample("other")) },
			})
			c.http.Transport = transport(func(r *http.Request) (*http.Response, error) {
				v, _ := r.Cookie("id")
				switch r.URL.Path {
				case "/desktop/account/userinfo", "/account/info":
					if test == "missing" {
						return reply(200, `{"success":true,"data":{"nickname":"123"}}`), nil
					}
					if test == "startup" || v.Value == "other" {
						return reply(200, `{"success":true,"data":{"uid":"777"}}`), nil
					}
					return reply(200, `{"success":true,"data":{"uid":"123"}}`), nil
				case "/1/clouddrive/member":
					if test == "browser" && v.Value == "old" {
						return reply(401, ""), nil
					}
					return reply(200, `{"status":200,"data":{}}`), nil
				}
				attempts++
				return reply(200, `{"status":200,"data":{"list":[]}}`, "id=other; Domain=quark.cn; Path=/"), nil
			})
			_, err := c.List(context.Background(), "0")
			target := state.ErrIdentity
			if test == "missing" {
				target = ErrNoUID
			}
			if !errors.Is(err, target) {
				t.Fatal(err)
			}
			_, _ = c.MakeDir(context.Background(), "0", "wrong")
			if attempts > 1 || (test != "cookie-change" && attempts != 0) {
				t.Fatalf("request escaped UID guard %d", attempts)
			}
		})
	}
}

func TestNoBlindRetryOrTokenLeaks(t *testing.T) {
	const secret = "sensitive-cookie-value"
	attempts := 0
	c, _ := New(Options{UID: "2", Credentials: encoded(secret), Retries: 2, Transport: transport(func(r *http.Request) (*http.Response, error) {
		attempts++
		return nil, errors.New("request failed " + secret)
	})})
	c.checked = true
	_, e := c.MakeDir(context.Background(), "0", "new")
	if !errors.Is(e, ErrRetry) || strings.Contains(e.Error(), secret) || attempts != 1 {
		t.Fatal("ambiguous write retried or leaked")
	}
}

func TestExpiredCookieAfterAcceptedWrite(t *testing.T) {
	nWrite, nStart, nPersist := 0, 0, 0
	c, _ := New(Options{UID: "17", Credentials: encoded("valid"), Browser: func(_ context.Context, in []Cookie, accept func([]Cookie) error) error {
		nStart++
		return accept(sample("new"))
	}, Save: func(uid string, credentials []byte) error {
		nPersist++
		if uid != "17" || !strings.Contains(string(credentials), "new") {
			t.Fatal("wrong session")
		}
		return nil
	}, Transport: transport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/desktop/account/userinfo":
			return reply(200, `{"success":true,"data":{"uid":"17"}}`), nil
		case "/1/clouddrive/member":
			return reply(200, `{"status":200,"data":{}}`), nil
		case "/1/clouddrive/file":
			nWrite++
			return reply(200, `{"status":200,"data":{"fid":"dir"}}`, "id=; Domain=quark.cn; Path=/; Max-Age=0"), nil
		case "/1/clouddrive/file/info":
			if got, _ := r.Cookie("id"); got == nil || got.Value != "new" {
				t.Fatal("stale/absent cookie")
			}
			return reply(200, `{"status":200,"data":{"fid":"dir","pdir_fid":"0","dir":true,"file_name":"ok"}}`), nil
		default:
			t.Fatal(r.URL.Path)
			return nil, ErrProtocol
		}
	})})
	_, err := c.MakeDir(context.Background(), "0", "ok")
	if err != nil || nStart != 1 || nWrite != 1 || nPersist != 1 {
		t.Fatal("failed to resume after an accepted request", err, nWrite, nStart, nPersist)
	}
}

func TestExplicitAuthenticationCodes(t *testing.T) {
	for _, v := range []scalar{"NO_AUTH", "AUTH_ERROR", "AUTH_ERROR:50051", "AUTH_ERROR:50052", "31001", "31004"} {
		if !errors.Is(statusError(200, envelope{Code: v}), ErrAuth) {
			t.Error(v)
		}
	}
	if errors.Is(statusError(403, envelope{}), ErrAuth) {
		t.Fatal("blanket denial should not cause automatic login")
	}
}

func TestDownloadCookieRotation(t *testing.T) {
	for _, switchAccount := range []bool{true, false} {
		var saved []byte
		c, err := New(Options{UID: "17", Credentials: encoded("existing"), Save: func(_ string, b []byte) error { saved = b; return nil },
			Transport: transport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/object":
					if r.Header.Get("Cookie") != "" {
						t.Fatal("broad login cookie leaked")
					}
					return reply(200, "content", "__puus=rotated; Domain=.quark.cn; Secure; Path=/", "id=unrelated; Domain=quark.cn; Path=/"), nil
				case "/desktop/account/userinfo":
					if switchAccount {
						return reply(200, `{"success":true,"data":{"uid":"18"}}`), nil
					}
					return reply(200, `{"success":true,"data":{"uid":"17"}}`), nil
				case "/1/clouddrive/member":
					return reply(200, `{"status":200,"data":{}}`), nil
				}
				t.Fatal("unexpected endpoint", r.URL.Path)
				return nil, ErrProtocol
			})})
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.Open(context.Background(), Link{target: "https://dl.pds.quark.cn/object"}, "", "")
		if switchAccount {
			if !errors.Is(err, state.ErrIdentity) || res != nil || len(saved) > 0 {
				t.Fatal("cross-account cookie accepted", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if !strings.Contains(string(saved), "rotated") || strings.Contains(string(saved), "unrelated") {
			t.Fatal("unexpected stored cookies")
		}
	}
}
