package state

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func newTestDB(t *testing.T, dir string) *DB {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestIsolationAndDurability(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state ?#")
	s := newTestDB(t, root)
	a := Account{Alias: "a", UID: "123"}
	b := Account{Alias: "b", UID: "456"}
	secret := []byte("sensitive-session-test-value")
	must(t, s.Bind(a, secret))
	must(t, s.Bind(b, secret))
	for _, bad := range []Account{{Alias: "a", UID: "456"}, {Alias: "b", UID: "999"}, {Alias: "c", UID: "123"}} {
		if !errors.Is(s.Bind(bad, secret), ErrIdentity) {
			t.Fatal("rebound", bad)
		}
	}
	if err := s.Use("none"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if d, err := s.Account(""); err != nil || d.Alias != "a" {
		t.Fatal(d, err)
	}
	must(t, s.Use("b"))
	lock, err := s.Lock("a")
	must(t, err)
	defer lock.Close()
	s2 := newTestDB(t, root)
	if _, err = s2.Lock("a"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	other, err := s2.Lock("b")
	must(t, err)
	other.Close()
	p := s.Checkpoint(a.UID, "key")
	must(t, p.Save("i", secret, false))
	must(t, p.Mark(Part{1, 25, "abcd"}))
	must(t, p.Save("i", secret, false))
	if got, err := s2.Checkpoint(b.UID, "key").Parts(); err != nil || len(got) > 0 {
		t.Fatal(got, err)
	}
	must(t, s.SaveRun(a.UID, "test", "backup", "running", secret))
	must(t, s2.Close())
	must(t, s.Close())
	data, err := os.ReadFile(filepath.Join(root, "state.sqlite"))
	must(t, err)
	if bytes.Contains(data, secret) {
		t.Fatal("cleartext secret")
	}
	s = newTestDB(t, root)
	if d, err := s.Account(""); err != nil || d.Alias != "b" {
		t.Fatal(d, err)
	}
	if raw, err := s.Cookies(a); err != nil || !bytes.Equal(raw, secret) {
		t.Fatal(err)
	}
	must(t, s.Interrupted(a.UID))
	if runs, err := s.Runs(a.UID); err != nil || len(runs) != 1 || runs[0].Status != "interrupted" {
		t.Fatal(runs, err)
	}
	var spec []byte
	must(t, s.ReadRun(a.UID, "test", &spec))
	if !bytes.Equal(spec, secret) {
		t.Fatal("spec")
	}
	p = s.Checkpoint(a.UID, "key")
	if id, err := p.Load(&spec); err != nil || id != "i" {
		t.Fatal(id, err)
	}
	if m, err := p.Parts(); err != nil || m[1].Length != 25 {
		t.Fatal(m, err)
	}
	must(t, p.Save("new", secret, false))
	if m, err := p.Parts(); err != nil || len(m) != 0 {
		t.Fatal(m, err)
	}
	_, err = s.conn.Exec("UPDATE accounts SET cookies=(SELECT cookies FROM accounts WHERE alias='b') WHERE alias='a'")
	must(t, err)
	if _, err = s.Cookies(a); !errors.Is(err, ErrSecret) {
		t.Fatal("swapped cookies", err)
	}
	var sync int
	var journal string
	must(t, s.conn.QueryRow("pragma synchronous").Scan(&sync))
	must(t, s.conn.QueryRow("pragma journal_mode").Scan(&journal))
	if sync != 2 || journal != "wal" {
		t.Fatal(sync, journal)
	}
}
func TestPrivateFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	s := newTestDB(t, dir)
	must(t, s.Close())
	key := filepath.Join(dir, "master.key")
	must(t, os.Chmod(key, 0644))
	if _, err := Open(dir); err == nil {
		t.Fatal("insecure key")
	}
	must(t, os.Remove(key))
	if _, err := Open(dir); !errors.Is(err, ErrSecret) {
		t.Fatal(err)
	}
}

func TestMain(m *testing.M) { PrivateProcess(); os.Exit(m.Run()) }

func TestConcurrentRotation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shared")
	const users = 5
	dbs := make([]*DB, users)
	for i := range dbs {
		dbs[i] = newTestDB(t, root)
	}
	prepare := make(chan struct{})
	done := make(chan error, users)
	for i, db := range dbs {
		go func() {
			<-prepare
			a := Account{Alias: fmt.Sprintf("client-%d", i), UID: fmt.Sprintf("500%d", i)}
			for n := range 25 {
				if err := db.Bind(a, []byte(fmt.Sprintf("session-%d-%d", i, n))); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	close(prepare)
	for range dbs {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	accounts, err := dbs[0].Accounts()
	must(t, err)
	if len(accounts) != users {
		t.Fatal(accounts)
	}
	defaults := 0
	for i, a := range accounts {
		if a.Default {
			defaults++
		}
		raw, err := dbs[1].Cookies(a)
		must(t, err)
		if string(raw) != fmt.Sprintf("session-%d-24", i) {
			t.Fatal("lost the last rotation", i)
		}
	}
	if defaults != 1 {
		t.Fatal("default accounts", defaults)
	}
}
