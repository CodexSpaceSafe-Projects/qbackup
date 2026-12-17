package drive

import (
	"context"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"
)

// Public, unauthenticated read probes only. No user profile, cookies or login
// are imported, no scan URL is displayed, and no drive mutation is sent.
func TestPublicHandshake(t *testing.T) {
	if os.Getenv("QBACKUP_TEST_PUBLIC") != "1" {
		t.Skip("requires explicit anonymous Internet probes")
	}
	c, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for _, tc := range []struct {
		where string
		q     url.Values
	}{
		{"member", memberQuery()},
		{"file/sort", url.Values{"pdir_fid": {"0"}, "_page": {"1"}, "_size": {"100"}, "_fetch_total": {"1"}, "_sort": {"file_name:asc"}}},
		{"file/info", url.Values{"fid": {"0"}, "_fetch_full_path": {"0"}}},
		{"config", nil},
	} {
		_, err := c.drive(ctx, newJar(nil), tc.where, tc.q, nil)
		if !errors.Is(err, ErrAuth) {
			t.Errorf("expected an anonymous authentication rejection on %s; got %v", tc.where, err)
		} else {
			t.Log(tc.where, "rejected unauthenticated access")
		}
	}
	for _, path := range []string{"/desktop/account/userinfo", "/account/info?fr=pc&platform=pc"} {
		r, err := c.raw(ctx, newJar(nil), origin+path, nil, nil, ua, false)
		if err != nil && !errors.Is(err, ErrAuth) {
			t.Errorf("unexpected anonymous account error: %v", err)
			continue
		}
		var x identity
		if r.data(&x) == nil && x.value() != "" {
			t.Fatal("unexpected authenticated session")
		}
		t.Log(path, "no authenticated UID")
	}
	j := newJar(nil)
	q := url.Values{"client_id": {"532"}, "v": {"1.2"}, "request_id": {uuid()}}
	r, err := c.raw(ctx, j, sso+"getTokenForQrcodeLogin", q, nil, ua, false)
	if err != nil {
		t.Fatal(err)
	}
	var data qrData
	if r.Status != "2000000" || r.data(&data) != nil || data.Members.Token == "" {
		t.Fatal("QR token format changed")
	}
	t.Log("QR token obtained without displaying or saving it")
	q.Set("token", data.Members.Token)
	if err = Wait(ctx, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	r, err = c.raw(ctx, j, sso+"getServiceTicketByQrcodeToken", q, nil, ua, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "50004001" {
		t.Fatal("unexpected QR poll status")
	}
	t.Log("confirmed waiting-for-scan status")
}
