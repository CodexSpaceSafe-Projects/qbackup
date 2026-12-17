package browser

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qbackup/internal/drive"
)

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
				if e = p.seed(ctx, s, []drive.Cookie{cookie}); e != nil {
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
			} else if len(cs) != 1 || cs[0] != cookie {
				t.Fatal("profile cookie not restored")
			}
		}()
	}
}
