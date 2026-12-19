package drive

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"qbackup/internal/state"
)

// A successful member lookup can rotate the cookie needed by userinfo.
// Each caller must retry just the read-only checks against that same jar.
func TestSessionUIDRetry(t *testing.T) {
	for _, op := range []string{"check", "refresh", "browser", "download", "accepted write", "fallback unavailable", "fallback invalid", "conflict", "never ready"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var lookups, grants, saves, actions, browsers int
				tr := transport(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/desktop/account/userinfo":
						lookups++
						if lookups == 1 || op == "never ready" {
							return reply(200, `{"success":true,"data":{"nickname":"not-an-id"}}`), nil
						}
						if ck, err := r.Cookie("id"); err != nil || ck.Value != "updated" {
							t.Fatal("lost member cookie")
						}
						if op == "conflict" {
							return reply(200, `{"success":true,"data":{"uid":"other"}}`), nil
						}
						return reply(200, `{"success":true,"data":{"uid":"17"}}`), nil
					case "/account/info":
						switch op {
						case "fallback unavailable":
							return reply(401, `{"message":"private"}`), nil
						case "fallback invalid":
							return reply(200, `{"success":true,"data":[]}`), nil
						}
						return reply(200, `{"success":true,"data":{}}`), nil
					case "/1/clouddrive/member":
						grants++
						return reply(200, `{"status":200,"data":{}}`, "id=updated; Domain=quark.cn; Path=/; Secure"), nil
					case "/1/clouddrive/config", "/object", "/1/clouddrive/file":
						actions++
						return reply(200, `{"status":200,"data":{"fid":"dir"}}`, "__puus=fresh; Domain=quark.cn; Path=/; Secure"), nil
					case "/1/clouddrive/file/info":
						return reply(200, `{"status":200,"data":{"fid":"dir","pdir_fid":"0","dir":true,"file_name":"ok"}}`), nil
					default:
						t.Fatal("unexpected request", r.URL.Path)
						return nil, ErrProtocol
					}
				})
				c, err := New(Options{UID: "17", Credentials: encoded("previous"), Retries: 2, Transport: tr,
					Browser: func(ctx context.Context, _ []Cookie, accept VerifySession) error {
						browsers++
						return accept(ctx, sample("new"))
					},
					Save: func(uid string, data []byte) error {
						saves++
						if uid != "17" || !strings.Contains(string(data), "updated") || lookups < 2 {
							t.Fatal("saved without verification")
						}
						return nil
					}})
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				ctx := t.Context()
				var want error
				wantLookups, wantSaves, wantActions, wantBrowsers := 2, 1, 0, 0
				switch op {
				case "refresh":
					wantActions = 1
					var changed bool
					changed, err = c.Refresh(ctx)
					if err == nil && !changed {
						t.Fatal("did not refresh")
					}
				case "download":
					wantActions = 1
					var res *http.Response
					res, err = c.Open(ctx, Link{"https://dl.pds.quark.cn/object"}, "", "")
					if res != nil {
						res.Body.Close()
					}
				case "accepted write":
					wantActions = 1
					c.checked = true
					_, err = c.MakeDir(ctx, "0", "ok")
				case "browser":
					wantBrowsers = 1
					err = c.LoginBrowser(ctx)
				default:
					if op == "conflict" {
						want, wantSaves = state.ErrIdentity, 0
					}
					if op == "never ready" {
						want, wantSaves, wantLookups = ErrNoUID, 0, 3
					}
					err = c.Check(ctx, true)
				}
				if !errors.Is(err, want) || lookups != wantLookups || grants != wantLookups || saves != wantSaves || actions != wantActions || browsers != wantBrowsers {
					t.Fatalf("got %v, lookups=%d member=%d saves=%d actions=%d browsers=%d", err, lookups, grants, saves, actions, browsers)
				}
				if want != nil && (c.checked || c.jar.all()[0].Value != "previous") {
					t.Fatal("failed verification changed the session")
				}
			})
		})
	}
}

func TestSessionCheckFailures(t *testing.T) {
	for _, op := range []string{"service unavailable", "empty session", "write then missing UID"} {
		t.Run(op, func(t *testing.T) {
			writes := 0
			c, _ := New(Options{UID: "17", Credentials: encoded("old"), Save: func(string, []byte) error { t.Fatal("saving a rejected session"); return nil }, Transport: transport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/1/clouddrive/file":
					writes++
					return reply(200, `{"status":200,"data":{"fid":"dir"}}`, "id=unverified; Domain=quark.cn; Path=/"), nil
				case "/desktop/account/userinfo", "/account/info":
					if op == "service unavailable" {
						return reply(503, ""), nil
					}
					if op == "empty session" {
						return reply(200, `{"success":true,"data":{"uid":"17"}}`), nil
					}
					return reply(200, `{"success":true,"data":{}}`), nil
				case "/1/clouddrive/member":
					if op == "empty session" {
						return reply(200, `{"status":200,"data":{}}`, "id=; Domain=quark.cn; Path=/; Max-Age=0"), nil
					}
					return reply(200, `{"status":200,"data":{}}`), nil
				}
				t.Fatal("unexpected path", r.URL.Path)
				return nil, ErrProtocol
			})})
			defer c.Close()
			var err, want error
			if op == "write then missing UID" {
				c.checked = true
				_, err = c.MakeDir(t.Context(), "0", "ok")
				if writes != 1 {
					t.Fatal("expected one write", writes)
				}
				want = ErrNoUID
			} else {
				err = c.Check(t.Context(), false)
				want = ErrRetry
				if op == "empty session" {
					want = ErrAuth
				}
			}
			if !errors.Is(err, want) || c.checked || len(c.jar.all()) != 1 || c.jar.all()[0].Value != "old" {
				t.Fatalf("got %v, want %v and previous credentials", err, want)
			}
		})
	}
}
