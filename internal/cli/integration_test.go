package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"qbackup/internal/backup"
	"qbackup/internal/drive"
	"qbackup/internal/state"
	"qbackup/internal/transfer"
)

func writeFile(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func sameFile(t *testing.T, p string, want []byte) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(b, want) {
		t.Fatalf("file %s differs: %v", p, err)
	}
}
func readJSON[T any](t *testing.T, s string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRepositoryReinstallAndHistory(t *testing.T) {
	x := lab(t)
	base := t.TempDir()
	home := filepath.Join(base, "state")
	seed(t, home, "personal", fixtureUID)
	dir := filepath.Join(base, "data")
	file := filepath.Join(dir, "文档", "记录.txt")
	big := fixtureData()
	other := []byte("saved even after local deletion")
	writeFile(t, file, big)
	writeFile(t, filepath.Join(dir, "copy.bin"), big)
	writeFile(t, filepath.Join(dir, "empty.bin"), nil)
	writeFile(t, filepath.Join(dir, "can-delete"), other)
	writeFile(t, filepath.Join(dir, "junk.tmp"), []byte("excluded"))
	writeFile(t, filepath.Join(dir, "tmp", "secret"), []byte("excluded"))
	if err := os.Symlink(home, filepath.Join(dir, "private")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "empty-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	args := []string{"backup", dir, "/laptop", "--exclude", "*.tmp", "--exclude", "tmp/", "--workers", "4"}
	run := func(options ...string) backup.Report {
		t.Helper()
		return readJSON[backup.Report](t, runOK(t, home, x.rt, append(args, options...)...))
	}
	preview := run("--dry-run")
	if preview.Files != 4 || preview.Skipped != 3 || preview.NewObjects != 2 || preview.EmptyFiles != 1 || !preview.DryRun || x.count().pre != 0 || x.count().created != 0 {
		t.Fatal("invalid dry-run", preview, x.count())
	}
	if runOK(t, home, x.rt, "tasks") != "[]\n" {
		t.Fatal("dry-run added a task")
	}
	first := run()
	if !first.Published || first.NewObjects != 2 || first.EmptyFiles != 1 || first.Snapshot == "" || first.Reused != 1 {
		t.Fatal(first)
	}
	if x.count().pre != 3 {
		t.Fatal("expected 2 objects + manifest", x.count())
	}
	same := run()
	if same.Published || same.Snapshot != first.Snapshot || same.NewObjects != 0 || x.count().pre != 3 {
		t.Fatal(same, x.count())
	}
	stat, _ := os.Stat(file)
	newBytes := bytes.Clone(big)
	newBytes[16] ^= 1
	writeFile(t, file, newBytes)
	if err := os.Chtimes(file, stat.ModTime(), stat.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "can-delete")); err != nil {
		t.Fatal(err)
	}
	second := run()
	if second.NewObjects != 1 || second.Modified != 1 || second.Retained != 1 || second.Snapshot == first.Snapshot || x.count().pre != 5 {
		t.Fatal("incremental mismatch", second, x.count())
	}
	// Reinstall with an entirely new DB and key. Only the cloud model and
	// the actual UID survive. The local alias may change.
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	seed(t, home, "new-alias", fixtureUID)
	snaps := readJSON[[]backup.Snapshot](t, runOK(t, home, x.rt, "snapshots", "/laptop"))
	if len(snaps) != 2 || snaps[1].ID != first.Snapshot {
		t.Fatal(snaps)
	}
	runOK(t, home, x.rt, "verify", "/laptop", "--snapshot", first.Snapshot)
	dst := filepath.Join(base, "restore")
	runOK(t, home, x.rt, "restore", "/laptop", dst, "--snapshot", first.Snapshot, "--workers", "3")
	sameFile(t, filepath.Join(dst, "文档", "记录.txt"), big)
	sameFile(t, filepath.Join(dst, "can-delete"), other)
	sameFile(t, filepath.Join(dst, "empty.bin"), nil)
	if info, err := os.Stat(filepath.Join(dst, "empty-dir")); err != nil || !info.IsDir() {
		t.Fatal("missing empty dir")
	}
	for _, skipped := range []string{"junk.tmp", "tmp", "private"} {
		if _, err := os.Lstat(filepath.Join(dst, skipped)); !os.IsNotExist(err) {
			t.Fatal("restored excluded path", skipped)
		}
	}
	latest := filepath.Join(base, "latest")
	runOK(t, home, x.rt, "restore", "/laptop", latest, "--only", "文档")
	sameFile(t, filepath.Join(latest, "文档", "记录.txt"), newBytes)
	if _, err := os.Stat(filepath.Join(latest, "copy.bin")); !os.IsNotExist(err) {
		t.Fatal("restored extra file")
	}
	if code, _ := invoke(t, home, x.rt, "restore", "/laptop", dst); code != 5 {
		t.Fatal("overwrote old version", code)
	}
	sameFile(t, filepath.Join(dst, "文档", "记录.txt"), big)
	if again := run(); again.Published || x.count().pre != 5 {
		t.Fatal("reinstallation caused a full upload", again)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(newBytes))
	x.damage(x.find(hash).id)
	if code, _ := invoke(t, home, x.rt, "verify", "/laptop"); code != 5 {
		t.Fatal("corrupt data accepted", code)
	}
	x.damage(snaps[0].FID)
	unsafeTarget := filepath.Join(base, "bad")
	if code, _ := invoke(t, home, x.rt, "restore", "/laptop", unsafeTarget); code == 0 {
		t.Fatal("corrupt manifest accepted")
	}
	if _, err := os.Lstat(unsafeTarget); !os.IsNotExist(err) {
		t.Fatal("created target before manifest verification")
	}
}

func TestUploadFailureRecovery(t *testing.T) {
	for _, mode := range []string{"resume", "expired", "no-list", "mutation", "stale", "finish-lost", "cloud-full", "bad-etag", "retry"} {
		t.Run(mode, func(t *testing.T) {
			x := lab(t)
			home := t.TempDir()
			seed(t, home, "a", fixtureUID)
			src := filepath.Join(t.TempDir(), "large.bin")
			data := fixtureData()
			writeFile(t, src, data)
			x.configure(func(f *behavior) {
				switch mode {
				case "finish-lost":
					f.dropFinish = true
				case "cloud-full":
					f.quota = true
				case "bad-etag":
					f.corruptUploadTag = true
				case "mutation":
					f.afterPut = func(n int) {
						if n == 1 {
							tmp := bytes.Clone(data)
							tmp[400000] ^= 15
							if err := os.WriteFile(src, tmp, 0600); err != nil {
								t.Error(err)
							}
						}
					}
				default:
					f.failPut = 2
				}
			})
			args := []string{"upload", src, "/"}
			if mode == "retry" {
				runOK(t, home, x.rt, append(args, "--retries", "1")...)
				if x.count().put[2] != 2 || x.count().finish != 1 {
					t.Fatal(x.count())
				}
				return
			}
			code, output := invoke(t, home, x.rt, args...)
			if code == 0 {
				t.Fatal("fault not observed", output)
			}
			fail := readJSON[map[string]any](t, output)
			if mode != "finish-lost" && x.count().merge > 0 {
				t.Fatal("merged a bad upload")
			}
			if mode == "mutation" || mode == "bad-etag" {
				if code != 5 {
					t.Fatal(code, output)
				}
				return
			}
			if mode == "cloud-full" && code != 6 {
				t.Fatal("quota not classified", code, output)
			}
			id := fail["task_id"].(string)
			x.configure(func(f *behavior) {
				f.noList = mode == "no-list"
				f.expireSession = mode == "expired"
				f.quota = false
				f.asyncFinish = true
			})
			if mode == "stale" {
				old, _ := os.Stat(src)
				data[33] ^= 7
				writeFile(t, src, data)
				if err := os.Chtimes(src, old.ModTime(), old.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			runOK(t, home, x.rt, "resume", id)
			f := x.find("large.bin")
			if f == nil || !bytes.Equal(data, f.data) {
				t.Fatal("uploaded content differs")
			}
			count := x.count()
			if count.finish != 1 {
				t.Fatal("finish was replayed", count)
			}
			switch mode {
			case "resume":
				if count.put[1] != 1 || count.listed != 1 {
					t.Fatal("part was not reused", count)
				}
			case "expired", "stale":
				if count.pre != 2 || count.put[1] != 2 {
					t.Fatal("did not restart", count)
				}
			case "no-list":
				if count.put[1] != 2 || count.pre != 1 {
					t.Fatal("did not replay safely", count)
				}
			case "finish-lost":
				if count.merge != 1 || count.pre != 1 {
					t.Fatal("duplicated write", count)
				}
			}
		})
	}
}

func TestDownloadFailureRecovery(t *testing.T) {
	for _, mode := range []string{"network", "expired", "ignored", "bad-range", "truncated", "remote-change"} {
		t.Run(mode, func(t *testing.T) {
			x := lab(t)
			home := t.TempDir()
			seed(t, home, "a", fixtureUID)
			data := fixtureData()
			id := x.add("0", "test.bin", false, data)
			out := t.TempDir()
			name := filepath.Join(out, "test.bin")
			x.configure(func(f *behavior) {
				switch mode {
				case "expired":
					f.denyDownload = true
				case "ignored":
					f.full = true
				case "bad-range":
					f.corruptRange = true
				case "truncated":
					f.interruptRead = 1000
				default:
					f.disconnectRange = 65536
				}
			})
			code, s := invoke(t, home, x.rt, "download", "id:"+id, out)
			switch mode {
			case "expired", "ignored":
				if code != 0 {
					t.Fatal(code, s)
				}
				if mode == "expired" && x.count().links != 2 {
					t.Fatal("no relink")
				}
				if mode == "ignored" && x.count().rangeReq != 0 {
					t.Fatal("ignored 200 appended")
				}
			default:
				if code == 0 {
					t.Fatal("fault not observed")
				}
				if _, err := os.Stat(name); !os.IsNotExist(err) {
					t.Fatal("partial file published")
				}
				if mode == "bad-range" {
					id := readJSON[map[string]any](t, s)["task_id"].(string)
					before := x.count().rangeReq
					runOK(t, home, x.rt, "resume", id, "--no-range")
					if x.count().rangeReq != before || x.count().whole != 1 {
						t.Fatal("failed to disable ranges")
					}
					sameFile(t, name, data)
					return
				}
				if mode == "remote-change" {
					x.damage(id)
					data[0] ^= 1
				}
				runOK(t, home, x.rt, "download", "id:"+id, out, "--workers", "3")
				if mode == "network" && x.count().rangeReads[0] != 1 {
					t.Fatal("checkpoint lost")
				}
				if mode == "remote-change" && x.count().rangeReads[0] != 2 {
					t.Fatal("stale checkpoint")
				}
			}
			sameFile(t, name, data)
		})
	}
}

func TestDirectoryTransferAndFileIDs(t *testing.T) {
	x := lab(t)
	root := t.TempDir()
	home := filepath.Join(root, "state")
	seed(t, home, "a", fixtureUID)
	dir := filepath.Join(root, "src")
	duplicate := []byte("already in drive")
	x.add("0", "prior.txt", false, duplicate)
	writeFile(t, filepath.Join(dir, "sub", "a.txt"), duplicate)
	writeFile(t, filepath.Join(dir, "b.txt"), fixtureData())
	if err := os.Mkdir(filepath.Join(dir, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	target := readJSON[drive.Entry](t, runOK(t, home, x.rt, "mkdir", "/one/two"))
	summary := readJSON[transfer.Summary](t, runOK(t, home, x.rt, "upload", dir, "id:"+target.ID, "--workers=3"))
	if summary.Files != 2 || summary.Dirs != 3 || x.count().flash != 1 {
		t.Fatal("bad summary", summary, x.count())
	}
	rows := readJSON[[]listed](t, runOK(t, home, x.rt, "ls", "-R", "/one/two"))
	if len(rows) != 5 {
		t.Fatal("walk count", len(rows))
	}
	info := readJSON[drive.Entry](t, runOK(t, home, x.rt, "stat", "id:"+target.ID+"/src/b.txt"))
	if info.Size != int64(len(fixtureData())) {
		t.Fatal(info)
	}
	dst := filepath.Join(root, "out")
	runOK(t, home, x.rt, "download", "/one/two/src", dst)
	sameFile(t, filepath.Join(dst, "src", "b.txt"), fixtureData())
	sameFile(t, filepath.Join(dst, "src", "sub", "a.txt"), duplicate)
	if st, err := os.Stat(filepath.Join(dst, "src", "empty")); err != nil || !st.IsDir() {
		t.Fatal("lost empty folder")
	}
	if code, _ := invoke(t, home, x.rt, "upload", home, "/oops"); code != 5 {
		t.Fatal("state leaked", code)
	}
	for i := 0; i < 125; i++ {
		x.add(target.ID, fmt.Sprintf("extra-%03d", i), false, nil)
	}
	if rows = readJSON[[]listed](t, runOK(t, home, x.rt, "ls", "/one/two")); len(rows) != 126 {
		t.Fatalf("pagination got %d", len(rows))
	}
	q := readJSON[drive.Capacity](t, runOK(t, home, x.rt, "quota"))
	if q.Free != 987654321-123456789 {
		t.Fatal("bad quota", q)
	}
}

func TestConcurrentAccounts(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "state")
	uidB := "72222"
	seed(t, home, "a", fixtureUID)
	seed(t, home, "b", uidB)
	a, b := lab(t), lab(t)
	src := filepath.Join(dir, "files", "data")
	writeFile(t, src, fixtureData())
	var wg sync.WaitGroup
	for _, pair := range []struct {
		name string
		x    *laboratory
	}{{"a", a}, {"b", b}} {
		wg.Go(func() {
			code, result := invoke(t, home, pair.x.rt, "-a", pair.name, "upload", src, "/", "--workers", "3")
			if code != 0 {
				t.Errorf("concurrent upload for %s: %s", pair.name, result)
			}
		})
	}
	wg.Wait()
	if a.count().finish != 1 || b.count().finish != 1 {
		t.Fatal("cross account transfer")
	}
	runOK(t, home, b.rt, "accounts", "use", "b")
	who := readJSON[sessionResult](t, runOK(t, home, b.rt, "auth", "check"))
	if who.Alias != "b" || who.UID != uidB {
		t.Fatal(who)
	}
	aRuns := readJSON[[]state.Run](t, runOK(t, home, a.rt, "-a", "a", "tasks"))
	bRuns := readJSON[[]state.Run](t, runOK(t, home, b.rt, "tasks"))
	if len(aRuns) != 1 || len(bRuns) != 1 || aRuns[0].ID == bRuns[0].ID {
		t.Fatal("task namespace error")
	}
	if status, _ := invoke(t, home, b.rt, "resume", aRuns[0].ID); status != 2 {
		t.Fatal("wrong UID resumed another task")
	}
}

func TestQRAndRefresh(t *testing.T) {
	x := lab(t)
	base := t.TempDir()
	home := filepath.Join(base, "state")
	p := filepath.Join(base, "qr.png")
	s := runOK(t, home, x.rt, "login", "-a", "personal", "--qr-file", p)
	if !strings.Contains(s, fixtureUID) || strings.Contains(s, "test-ticket") || strings.Contains(s, "test-login-token") {
		t.Fatal("bad or unredacted QR login result")
	}
	if _, e := os.Lstat(p); !os.IsNotExist(e) {
		t.Fatal("login QR file retained")
	}
	session := readJSON[sessionResult](t, runOK(t, home, x.rt, "auth", "refresh"))
	if !session.Authenticated || session.Refreshed == nil || !*session.Refreshed {
		t.Fatal(session)
	}
	runOK(t, home, x.rt, "auth", "check")
	x.configure(func(f *behavior) { f.invalidCookie = true })
	if code, _ := invoke(t, home, x.rt, "auth", "check"); code != 3 {
		t.Fatal("invalid cookie accepted")
	}
}

func TestNoSnapshotOnFailureAndNotification(t *testing.T) {
	x := lab(t)
	root := t.TempDir()
	src := filepath.Join(root, "src")
	home := filepath.Join(root, "state")
	seed(t, home, "p", fixtureUID)
	writeFile(t, filepath.Join(src, "entry"), fixtureData())
	config, err := json.Marshal(config{Workers: 2, Retries: 1, Chunk: 65536, Timeout: 60, Jobs: map[string]job{"work": {Account: "p", Source: src, Remote: "/work"}}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, "config.json"), config)
	out := filepath.Join(root, "event")
	script := filepath.Join(root, "notify")
	writeFile(t, script, []byte("#!/bin/sh\nprintf '%s %s %s' \"$1\" \"$2\" \"$3\" > '"+out+"'\n"))
	if err = os.Chmod(script, 0700); err != nil {
		t.Fatal(err)
	}
	x.configure(func(f *behavior) { f.quota = true })
	code, s := invoke(t, home, x.rt, "backup", "--job", "work", "--notify", script)
	if code != 6 {
		t.Fatal(code, s)
	}
	id := readJSON[map[string]any](t, s)["task_id"].(string)
	sameFile(t, out, []byte("cloud_full p "+id))
	if runOK(t, home, x.rt, "snapshots", "/work") != "[]\n" {
		t.Fatal("published a failed snapshot")
	}
	x.configure(func(f *behavior) { f.quota = false })
	runOK(t, home, x.rt, "resume", id)
	if code, _ = invoke(t, home, x.rt, "backup", "--job", "work", "-a", "another"); code != 4 {
		t.Fatal("job account override")
	}
}

func TestPinnedRestoreAcrossNewSnapshot(t *testing.T) {
	x := lab(t)
	home := t.TempDir()
	seed(t, home, "a", fixtureUID)
	dir := t.TempDir()
	path := filepath.Join(dir, "doc")
	data := fixtureData()
	writeFile(t, path, data)
	runOK(t, home, x.rt, "backup", dir, "/pin")
	x.configure(func(f *behavior) { f.disconnectRange = 65536 })
	dest := t.TempDir()
	status, s := invoke(t, home, x.rt, "restore", "/pin", dest)
	if status == 0 {
		t.Fatal("no interruption")
	}
	id := readJSON[map[string]any](t, s)["task_id"].(string)
	writeFile(t, path, []byte("newer version"))
	runOK(t, home, x.rt, "backup", dir, "/pin")
	runOK(t, home, x.rt, "resume", id)
	sameFile(t, filepath.Join(dest, "doc"), data)
}

func TestLocalBoundaries(t *testing.T) {
	x := lab(t)
	base := t.TempDir()
	dst := filepath.Join(base, "dst")
	home := filepath.Join(base, "home")
	seed(t, home, "a", fixtureUID)
	writeFile(t, filepath.Join(base, "sibling", "victim"), []byte("old"))
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "sibling"), filepath.Join(dst, "folder")); err != nil {
		t.Fatal(err)
	}
	d := x.add("0", "folder", true, nil)
	x.add(d, "victim", false, []byte("new"))
	if code, _ := invoke(t, home, x.rt, "download", "/folder", dst); code != 5 {
		t.Fatal("followed directory symlink", code)
	}
	if err := os.Symlink(filepath.Join(base, "sibling", "victim"), filepath.Join(dst, "victim")); err != nil {
		t.Fatal(err)
	}
	if code, _ := invoke(t, home, x.rt, "download", "/folder/victim", dst); code != 5 {
		t.Fatal("followed target symlink", code)
	}
	sameFile(t, filepath.Join(base, "sibling", "victim"), []byte("old"))
	if code, _ := invoke(t, home, x.rt, "upload", base, "/unsafe", "--dry-run"); code != 2 {
		t.Fatal("invalid --dry-run accepted")
	}
	if code, _ := invoke(t, home, x.rt, "mkdir", "/dot/../escape"); code != 5 {
		t.Fatal("invalid remote path accepted")
	}
}

type intercept func(*http.Request) (*http.Response, error)

func (fn intercept) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestRejectedWritesAreResumable(t *testing.T) {
	for _, operation := range []string{"file/upload/pre", "file/update/hash", "file/upload/finish"} {
		for _, kind := range []string{"dial", "401", "dial-retry"} {
			t.Run(operation+"-"+kind, func(t *testing.T) {
				root := t.TempDir()
				home := filepath.Join(root, "home")
				src := filepath.Join(root, "payload")
				data := fixtureData()
				writeFile(t, src, data)
				seed(t, home, "a", fixtureUID)
				x := lab(t)
				var once atomic.Bool
				rt := intercept(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/1/clouddrive/"+operation && !once.Swap(true) {
						if req.Body != nil {
							req.Body.Close()
						}
						if kind == "401" {
							return &http.Response{StatusCode: 401, Body: http.NoBody, Header: make(http.Header)}, nil
						}
						return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ENETUNREACH}
					}
					return x.rt.RoundTrip(req)
				})
				if kind == "dial-retry" {
					runOK(t, home, rt, "upload", src, "/", "--retries=1")
				} else {
					code, s := invoke(t, home, rt, "upload", src, "/")
					if code == 0 {
						t.Fatal("no injected rejection")
					}
					id := readJSON[map[string]any](t, s)["task_id"].(string)
					runOK(t, home, rt, "resume", id)
				}
				stats := x.count()
				if !once.Load() || stats.pre != 1 || stats.merge != 1 || stats.finish != 1 || stats.put[1] != 1 {
					t.Fatal("repeated successful write", stats)
				}
				if !bytes.Equal(x.find("payload").data, data) {
					t.Fatal("content differs")
				}
			})
		}
	}
}

func TestRecoverDuringUpload(t *testing.T) {
	x := lab(t)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	seed(t, home, "a", fixtureUID)
	src := filepath.Join(root, "bin")
	writeFile(t, src, fixtureData())
	var count, launches atomic.Int32
	rt := intercept(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/1/clouddrive/file/upload/auth" && count.Add(1) == 2 {
			req.Body.Close()
			return &http.Response{StatusCode: 401, Body: http.NoBody, Header: make(http.Header)}, nil
		}
		return x.rt.RoundTrip(req)
	})
	var out, stderr bytes.Buffer
	r := Runtime{Out: &out, Err: &stderr, Transport: rt, Browser: func(_ context.Context, in []drive.Cookie, check func([]drive.Cookie) error) error {
		launches.Add(1)
		return check(append(in, drive.Cookie{Name: "rotated", Value: "recovered-cookie", Domain: "quark.cn", Path: "/"}))
	}}
	code := r.Run(context.Background(), []string{"--home", home, "upload", src, "/", "--progress", "--workers", "3"})
	if code != 0 || launches.Load() != 1 || x.count().finish != 1 || x.count().put[1] != 1 {
		t.Fatal("automatic resumption failed", code, stderr.String())
	}
	if strings.Contains(out.String()+stderr.String(), "recovered-cookie") || !strings.Contains(stderr.String(), "已确认") {
		t.Fatal("unsafe progress output")
	}
	runOK(t, home, intercept(func(req *http.Request) (*http.Response, error) {
		if ck, e := req.Cookie("rotated"); e != nil || ck.Value != "recovered-cookie" {
			t.Error("missing persisted update")
		}
		return x.rt.RoundTrip(req)
	}), "auth", "check")
}

func TestPinnedUIDAfterReinstall(t *testing.T) {
	x := lab(t)
	base := t.TempDir()
	home := filepath.Join(base, "state")
	var out bytes.Buffer
	rt := Runtime{Transport: x.rt, Out: &out, Err: &out, Browser: func(ctx context.Context, cookies []drive.Cookie, accept func([]drive.Cookie) error) error {
		return accept([]drive.Cookie{{Name: "fixture", Value: "9001", Domain: "quark.cn", Path: "/"}})
	}}
	login := []string{"login", "--browser", "-a", "personal", "--home", home, "--expect-uid"}
	if code := rt.Run(context.Background(), append(login, fixtureUID)); code != 4 {
		t.Fatal(code)
	}
	if got := runOK(t, home, x.rt, "accounts"); got != "[]\n" {
		t.Fatal("unauthorized initial binding")
	}
	if code := rt.Run(context.Background(), append(login, "9001")); code != 0 {
		t.Fatal(code)
	}
	src := filepath.Join(base, "data")
	writeFile(t, src, []byte("not allowed on another account"))
	jobFile, _ := json.Marshal(map[string]any{"jobs": map[string]job{
		"important": {Account: "personal", ExpectedUID: fixtureUID, Source: src, Remote: "/vault"},
	}})
	writeFile(t, filepath.Join(home, "config.json"), jobFile)
	code, _ := invoke(t, home, x.rt, "backup", "--job", "important")
	if code != 4 || x.count().created != 0 || x.count().pre != 0 {
		t.Fatal("bound UID changed after reinstall", code)
	}
}

func TestSkipCurrentAndRetiredState(t *testing.T) {
	x := lab(t)
	tree := t.TempDir()
	home := filepath.Join(tree, "current")
	retired := filepath.Join(tree, "archive", "retired")
	seed(t, home, "personal", fixtureUID)
	seed(t, retired, "previous", fixtureUID)
	writeFile(t, filepath.Join(tree, ".qbackup", "profiles", "data"), []byte("private profile"))
	writeFile(t, filepath.Join(tree, "regular"), []byte("public"))
	stats := readJSON[backup.Report](t, runOK(t, home, x.rt, "backup", tree, "/safe", "--dry-run"))
	if stats.Files != 1 || stats.Skipped != 3 || stats.Directories != 1 {
		t.Fatalf("state directories in preview %+v", stats)
	}
	runOK(t, home, x.rt, "backup", tree, "/safe")
	items := readJSON[[]backup.Item](t, runOK(t, home, x.rt, "show", "/safe"))
	if len(items) != 2 || items[1].Path != "regular" || !items[0].Dir {
		t.Fatal("private material in manifest", items)
	}
	for _, input := range []string{home, filepath.Join(home, "master.key"), retired, filepath.Join(retired, "master.key"), filepath.Join(tree, ".qbackup", "profiles")} {
		if code, _ := invoke(t, home, x.rt, "upload", input, "/ordinary"); code != 5 {
			t.Fatal("accepted private source", input, code)
		}
	}
	x.add("0", "untrusted", false, []byte("data"))
	if code, _ := invoke(t, home, x.rt, "download", "/untrusted", retired); code != 5 {
		t.Fatal("wrote into a retired state directory", code)
	}
}

func TestNoValidatorFallback(t *testing.T) {
	x := lab(t)
	home := t.TempDir()
	seed(t, home, "a", fixtureUID)
	x.configure(func(f *behavior) { f.noValidator = true })
	data := fixtureData()
	x.add("0", "big", false, data)
	out := t.TempDir()
	runOK(t, home, x.rt, "download", "/big", out)
	sameFile(t, filepath.Join(out, "big"), data)
	if got := x.count(); got.rangeReq != 0 || got.whole != 1 {
		t.Fatal("unversioned response was spliced", got)
	}
	input := filepath.Join(t.TempDir(), "entry")
	writeFile(t, input, []byte("same size damage test"))
	runOK(t, home, x.rt, "backup", input, "/archive")
	items := readJSON[[]backup.Item](t, runOK(t, home, x.rt, "show", "/archive"))
	before := x.count().pre
	x.damage(items[0].FID)
	if code, res := invoke(t, home, x.rt, "backup", input, "/archive"); code != 5 || x.count().pre != before {
		t.Fatal("trusted an unchanged FID and size without a content check", code, res)
	}
}

func TestDestinationAliasCollision(t *testing.T) {
	x := lab(t)
	home := t.TempDir()
	seed(t, home, "a", fixtureUID)
	src := t.TempDir()
	data := []byte("two separate entries")
	for _, name := range []string{"one", "two"} {
		writeFile(t, filepath.Join(src, name), data)
	}
	runOK(t, home, x.rt, "backup", src, "/source")
	target := t.TempDir()
	a, b := filepath.Join(target, "one"), filepath.Join(target, "two")
	writeFile(t, a, data)
	if err := os.Link(a, b); err != nil {
		t.Fatal(err)
	}
	if code, _ := invoke(t, home, x.rt, "restore", "/source", target); code != 5 {
		t.Fatal("two paths resolving to one node silently accepted", code)
	}
	sameFile(t, a, data)
	sameFile(t, b, data)
}

func TestSameRestoreCommandKeepsSnapshot(t *testing.T) {
	x := lab(t)
	home := t.TempDir()
	seed(t, home, "a", fixtureUID)
	src, dst := t.TempDir(), t.TempDir()
	p := filepath.Join(src, "doc")
	data := fixtureData()
	writeFile(t, p, data)
	first := readJSON[backup.Report](t, runOK(t, home, x.rt, "backup", src, "/repo"))
	x.configure(func(b *behavior) { b.disconnectRange = 65536 })
	if code, _ := invoke(t, home, x.rt, "restore", "/repo", dst); code != 8 {
		t.Fatal(code)
	}
	writeFile(t, p, []byte("new snapshot"))
	runOK(t, home, x.rt, "backup", src, "/repo")
	got := readJSON[backup.Recovery](t, runOK(t, home, x.rt, "restore", "/repo", dst))
	if got.Snapshot != first.Snapshot {
		t.Fatal("unannounced snapshot change")
	}
	sameFile(t, filepath.Join(dst, "doc"), data)
}

func TestResumableWhenBrowserMissing(t *testing.T) {
	x := lab(t)
	home := t.TempDir()
	seed(t, home, "a", fixtureUID)
	src := filepath.Join(t.TempDir(), "file")
	writeFile(t, src, []byte("will not upload until reauthenticated"))
	x.configure(func(f *behavior) { f.invalidCookie = true })
	code, out := invoke(t, home, x.rt, "--no-browser=false", "--chrome", filepath.Join(home, "missing-chrome"), "backup", src, "/account")
	if code != 3 || x.count().pre != 0 {
		t.Fatal(code, out)
	}
	id := readJSON[map[string]any](t, out)["task_id"].(string)
	x.configure(func(f *behavior) { f.invalidCookie = false })
	runOK(t, home, x.rt, "resume", id)
}

func TestServerWorkerLimit(t *testing.T) {
	for _, limit := range []int{1, 2, 0} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			x := lab(t)
			home := t.TempDir()
			seed(t, home, "a", fixtureUID)
			x.configure(func(f *behavior) { f.partThreads = limit })
			path := filepath.Join(t.TempDir(), "source")
			writeFile(t, path, fixtureData())
			var active, peak atomic.Int32
			expect := int32(limit)
			if expect == 0 {
				expect = 3
			}
			gate := make(chan struct{})
			var once sync.Once
			rt := intercept(func(r *http.Request) (*http.Response, error) {
				if r.Method == "PUT" {
					now := active.Add(1)
					defer active.Add(-1)
					for n := peak.Load(); n < now && !peak.CompareAndSwap(n, now); n = peak.Load() {
					}
					if now >= expect {
						once.Do(func() { close(gate) })
					}
					select {
					case <-gate:
					case <-time.After(4 * time.Second):
						return nil, fmt.Errorf("worker did not arrive")
					}
					time.Sleep(20 * time.Millisecond)
				}
				return x.rt.RoundTrip(r)
			})
			runOK(t, home, rt, "--workers", "3", "upload", path, "/")
			if peak.Load() != expect {
				t.Fatalf("peak PUT requests %d, expected %d", peak.Load(), expect)
			}
		})
	}
}

func TestEmptyBackupWithoutStorageObject(t *testing.T) {
	x := lab(t)
	home := t.TempDir()
	seed(t, home, "a", fixtureUID)
	dir := t.TempDir()
	src := filepath.Join(dir, "script")
	writeFile(t, src, nil)
	if err := os.Chmod(src, 0700); err != nil {
		t.Fatal(err)
	}
	epoch := time.Unix(0, 0)
	if err := os.Chtimes(src, epoch, epoch); err != nil {
		t.Fatal(err)
	}
	runOK(t, home, x.rt, "backup", dir, "/empty")
	before := x.count()
	if before.pre != 1 {
		t.Fatal("expected only a snapshot manifest upload", before)
	}
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	seed(t, home, "new-name", fixtureUID)
	items := readJSON[[]backup.Item](t, runOK(t, home, x.rt, "show", "/empty"))
	if len(items) != 1 || items[0].FID != "" || items[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256(nil)) {
		t.Fatal(items)
	}
	verified := readJSON[backup.Recovery](t, runOK(t, home, x.rt, "verify", "/empty"))
	if verified.Objects != 0 || verified.Files != 1 || verified.Bytes != 0 {
		t.Fatal(verified)
	}
	dst := t.TempDir()
	runOK(t, home, x.rt, "restore", "/empty", dst)
	found := filepath.Join(dst, "script")
	sameFile(t, found, nil)
	if st, err := os.Stat(found); err != nil || !st.ModTime().Equal(epoch) || st.Mode().Perm() != 0700 {
		t.Fatal("attributes not preserved", st, err)
	}
	runOK(t, home, x.rt, "restore", "/empty", dst)
	writeFile(t, found, []byte("do not truncate me"))
	if code, _ := invoke(t, home, x.rt, "restore", "/empty", dst); code != 5 {
		t.Fatal("existing data clobbered")
	}
	sameFile(t, found, []byte("do not truncate me"))
}

func TestFinishWithoutIDMustVerifyByName(t *testing.T) {
	x := lab(t)
	x.configure(func(b *behavior) { b.omitFID = true })
	home := t.TempDir()
	seed(t, home, "a", fixtureUID)
	src := filepath.Join(t.TempDir(), "example")
	writeFile(t, src, []byte("explicit finish needs proof"))
	runOK(t, home, x.rt, "upload", src, "/")
	if stats := x.count(); stats.pre != 1 || stats.finish != 1 || stats.whole != 1 {
		t.Fatal("did not confirm the remote object's exact contents", stats)
	}
}

func TestExplicitRecoveryWithDamagedNeighbor(t *testing.T) {
	x := lab(t)
	home := t.TempDir()
	seed(t, home, "a", fixtureUID)
	src := t.TempDir()
	data := []byte("this snapshot is independently recoverable")
	writeFile(t, filepath.Join(src, "doc"), data)
	first := readJSON[backup.Report](t, runOK(t, home, x.rt, "backup", src, "/repo"))
	dir := x.find("qbackup-snapshots-v1").id
	item := x.find(first.Snapshot + ".json")
	x.add(dir, "unexpected-copy.json", false, []byte("corrupted unrelated file"))
	before := x.count().pre
	if code, _ := invoke(t, home, x.rt, "backup", src, "/repo"); code == 0 || before != x.count().pre {
		t.Fatal("published into an ambiguous snapshots directory")
	}
	if code, _ := invoke(t, home, x.rt, "verify", "/repo"); code == 0 {
		t.Fatal("silently skipped malformed manifest when selecting latest")
	}
	runOK(t, home, x.rt, "verify", "/repo", "--snapshot", first.Snapshot)
	dest := t.TempDir()
	runOK(t, home, x.rt, "restore", "/repo", dest, "--snapshot", first.Snapshot)
	sameFile(t, filepath.Join(dest, "doc"), data)
	x.add(dir, item.name, false, item.data)
	if code, _ := invoke(t, home, x.rt, "verify", "/repo", "--snapshot", first.Snapshot); code != 5 {
		t.Fatal("ambiguous explicit ID accepted", code)
	}
}
