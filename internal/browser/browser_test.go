package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"qbackup/internal/drive"
)

func TestLoginTimeout(t *testing.T) {
	noUID := fmt.Errorf("%w (userinfo)", drive.ErrNoUID)
	for _, tc := range []struct {
		name, next string
		want       error
	}{
		{"pending", "pending", noUID},
		{"rejected", "expired", drive.ErrAuth},
		{"cleared", "", drive.ErrAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
				defer cancel()
				value := "pending"
				cookies := func() ([]drive.Cookie, error) {
					if value == "" {
						return nil, nil
					}
					return []drive.Cookie{{Name: "test", Value: value}}, nil
				}
				verify := func(verifyCtx context.Context, cs []drive.Cookie) error {
					if verifyCtx != ctx {
						t.Fatal("verifier lost the browser login deadline")
					}
					value = tc.next
					if cs[0].Value == "expired" {
						return drive.ErrAuth
					}
					return noUID
				}
				err := (Config{}).waitForLogin(ctx, cookies, verify)
				if !errors.Is(err, tc.want) || errors.Is(err, drive.ErrAuth) != (tc.want == drive.ErrAuth) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			})
		})
	}
}

// This optional test never navigates to a real site or touches a user profile.
func TestChromiumPipe(t *testing.T) {
	if os.Getenv("QBACKUP_TEST_CHROME") == "" {
		t.Skip("set QBACKUP_TEST_CHROME=1 to run a local Chromium pipe test")
	}
	exe, err := find("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	cookie := drive.Cookie{Name: "qbackup_test", Value: "sample-data", Domain: "quark.cn", Path: "/", Expires: time.Now().Add(time.Hour).Unix(), Secure: true, HTTPOnly: true}
	account := cookie
	account.Name, account.Domain, account.Path, account.HostOnly = "qbackup_account", "pan.quark.cn", "/desktop/account", true
	for i, profile := range []string{"one", "two", "one"} {
		func() {
			p, e := start(exe, filepath.Join(dir, profile), true)
			if e != nil {
				t.Fatal(e)
			}
			defer p.close()
			s, e := p.target(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if i == 0 {
				if e = p.seed(ctx, s, []drive.Cookie{cookie, account}); e != nil {
					t.Fatal(e)
				}
			}
			cs, e := p.cookies(ctx, s)
			if e != nil {
				t.Fatal(e)
			}
			if i == 1 {
				if len(cs) != 0 {
					t.Fatal("profile leaked")
				}
			} else if len(cs) != 2 || !slices.Contains(cs, cookie) || !slices.Contains(cs, account) {
				t.Fatal("missing root or desktop account cookie")
			}
		}()
	}
}
