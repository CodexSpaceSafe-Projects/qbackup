package drive

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"qbackup/internal/state"
)

// The ticket response and the member response may both lack a UID. A new
// session can then be bound only when userinfo supplies a verified identity.
func TestQRIdentity(t *testing.T) {
	const missing = `{"success":true,"code":"OK","data":{"nickname":"do-not-log"}}`
	const ready = `{"success":true,"code":"OK","data":{"uid":"expected"}}`
	const member = `{"status":200,"code":0,"data":{"total_capacity":123}}`
	for _, tc := range []struct {
		name                    string
		first, next, membership string
		retries, checks         int
		want                    error
	}{
		{"ready", ready, "", member, 3, 1, nil},
		{"delayed", missing, ready, member, 3, 2, nil},
		{"disabled", missing, ready, member, 0, 1, ErrNoUID},
		{"slow propagation", missing, ready, member, 3, 4, nil},
		{"exhausted", missing, missing, member, 12, 6, ErrNoUID},
		{"one retry", missing, missing, member, 1, 2, ErrNoUID},
		{"pinned mismatch", missing, `{"success":true,"data":{"uid":"other"}}`, member, 3, 2, state.ErrIdentity},
		{"conflict", ready, "", `{"status":200,"data":{"uid":"other"}}`, 3, 1, state.ErrIdentity},
		{"member denied", missing, ready, `{"status":401,"code":31001}`, 3, 1, ErrAuth},
		{"userinfo denied", `{"status":401,"code":31001}`, ready, member, 3, 1, ErrNoUID},
		{"top-level conflict", `{"success":true,"uid":"other","data":[]}`, "", `{"status":200,"data":{"uid":"expected"}}`, 3, 1, state.ErrIdentity},
		{"rejected status", `{"status":403}`, ready, member, 3, 1, ErrNoUID},
		{"indeterminate", `{}`, ready, member, 3, 1, ErrNoUID},
		{"invalid uid", `{"success":true,"data":{"uid":"bad/string"}}`, ready, member, 3, 1, ErrNoUID},
		{"malformed", `{"success":true,"data":{"uid":[]}}`, ready, member, 3, 1, ErrNoUID},
		{"timeout", missing, ready, member, 3, 1, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var scans, tickets, checks, grants, saves int
				var firstLookup time.Time
				tr := transport(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/cas/ajax/getTokenForQrcodeLogin":
						return reply(200, `{"status":2000000,"data":{"members":{"token":"test-token"}}}`), nil
					case "/cas/ajax/getServiceTicketByQrcodeToken":
						return reply(200, `{"status":2000000,"data":{"members":{"service_ticket":"test-ticket"}}}`), nil
					case "/account/info":
						if r.URL.Query().Has("st") {
							tickets++
							return reply(200, missing, "id=fresh; Domain=quark.cn; Path=/; Secure"), nil
						}
						return reply(200, missing), nil
					case "/1/clouddrive/file/sort":
						return reply(200, `{"status":200,"data":{"list":[]}}`), nil
					case "/desktop/account/userinfo":
						checks++
						if checks == 1 {
							firstLookup = time.Now()
							return reply(200, tc.first), nil
						}
						if ck, err := r.Cookie("id"); err != nil || ck.Value != "rotated" {
							t.Fatal("retry lost the pending session")
						}
						if tc.name == "slow propagation" && time.Since(firstLookup) < 5*time.Second {
							return reply(200, missing), nil
						}
						return reply(200, tc.next), nil
					case "/1/clouddrive/member":
						grants++
						return reply(200, tc.membership, "id=rotated; Domain=quark.cn; Path=/; Secure"), nil
					default:
						t.Fatal("unexpected request", r.URL.Path)
						return nil, ErrProtocol
					}
				})
				opts := Options{Retries: tc.retries, Transport: tr,
					Save: func(uid string, raw []byte) error {
						saves++
						if uid != "expected" || !strings.Contains(string(raw), "rotated") {
							t.Fatal("incorrect binding")
						}
						return nil
					}}
				// Successful cases must work on an empty installation, without
				// any local identity or credentials to fall back to.
				if tc.want != nil {
					opts.UID, opts.Credentials = "expected", encoded("previous")
				}
				c, err := New(opts)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				ctx := t.Context()
				if tc.want == context.DeadlineExceeded {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 2*time.Second+time.Millisecond)
					defer cancel()
				}
				err = c.LoginQR(ctx, func(string) error { scans++; return nil })
				if !errors.Is(err, tc.want) || checks != tc.checks || grants != tc.checks || tickets != 1 || scans != 1 {
					t.Fatalf("got %v, checks=%d grants=%d tickets=%d scans=%d; want %v, %d checks", err, checks, grants, tickets, scans, tc.want, tc.checks)
				}
				if tc.name == "timeout" && !errors.Is(err, ErrNoUID) {
					t.Fatal("timeout during UID verification lost its cause", err)
				}
				if err == nil {
					if saves != 1 || !c.checked || c.UID() != "expected" {
						t.Fatal("missing or repeated save")
					}
				} else {
					if old := c.jar.all(); saves != 0 || len(old) != 1 || old[0].Value != "previous" || strings.Contains(err.Error(), "do-not-log") {
						t.Fatal("failed login modified session or leaked data")
					}
					if (tc.name == "userinfo denied" || tc.name == "malformed") && !strings.Contains(err.Error(), "userinfo") {
						t.Fatal("userinfo failure was hidden")
					}
				}
			})
		})
	}
}
