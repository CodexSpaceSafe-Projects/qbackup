package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qbackup/internal/drive"
	"qbackup/internal/state"
)

const fixtureUID = "9007199254740993"

func seed(t *testing.T, home, alias, uid string) {
	t.Helper()
	db, err := state.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	b, _ := json.Marshal([]drive.Cookie{
		{Name: "fixture", Value: uid, Domain: "quark.cn", Path: "/", Secure: true, HTTPOnly: true},
		{Name: "__puus", Value: "fixture-download", Domain: "quark.cn", Path: "/", Secure: true},
	})
	if err = db.Bind(state.Account{Alias: alias, UID: uid}, b); err != nil {
		t.Fatal(err)
	}
}

func invoke(t *testing.T, home string, rt http.RoundTripper, args ...string) (int, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	code := Runtime{Out: &out, Err: &stderr, Transport: rt}.Run(ctx, append([]string{"--home", home, "--json", "--no-browser", "--retries", "0", "--workers", "1", "--chunk", "65536"}, args...))
	if !json.Valid(out.Bytes()) {
		t.Fatalf("bad JSON: %q, stderr: %s", out.String(), stderr.String())
	}
	for _, secret := range []string{"fixture-download", "do-not-print-signature", "sensitive-auth-info", "signed-oss-token"} {
		if strings.Contains(out.String()+stderr.String(), secret) {
			t.Fatal("credential leak")
		}
	}
	return code, out.String()
}

func runOK(t *testing.T, home string, rt http.RoundTripper, args ...string) string {
	t.Helper()
	code, s := invoke(t, home, rt, args...)
	if code != 0 {
		t.Fatalf("%v exit %d: %s", args, code, s)
	}
	return s
}

func fixtureData() []byte {
	b := make([]byte, 512*1024+17)
	for i := range b {
		b[i] = byte(i*7 + i/777)
	}
	return b
}

// This is a synthetic HTTP transport for process and virtual-machine crash
// tests. No credentials, account, browser or real cloud service are involved.
type downloadFixture struct {
	noMD5   bool
	mu      sync.Mutex
	data    []byte
	onChunk func(int)
	first   int
}

func (f *downloadFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &http.Response{StatusCode: 200, Header: make(http.Header), Request: r}
	var data []byte
	switch r.URL.Path {
	case "/desktop/account/userinfo":
		data = []byte(`{"success":true,"data":{"uid":"` + fixtureUID + `"}}`)
	case "/1/clouddrive/member":
		data = []byte(`{"status":200,"code":0,"data":{"total_capacity":999999,"use_capacity":0}}`)
	case "/1/clouddrive/file/info":
		data = []byte(fmt.Sprintf(`{"status":200,"code":0,"data":{"fid":"file1","pdir_fid":"0","file_name":"payload.bin","dir":false,"size":%d,"md5":"%x","updated_at":1234}}`, len(f.data), md5.Sum(f.data)))
		if f.noMD5 {
			data = []byte(fmt.Sprintf(`{"status":200,"code":0,"data":{"fid":"file1","pdir_fid":"0","file_name":"payload.bin","dir":false,"size":%d,"updated_at":1234}}`, len(f.data)))
		}
	case "/1/clouddrive/file/download":
		data = []byte(`{"code":0,"data":[{"fid":"file1","download_url":"https://dl.pds.quark.cn/object?token=do-not-print-signature"}]}`)
	case "/object":
		data = f.data
		if r.Header.Get("Cookie") != "__puus=fixture-download" {
			return nil, fmt.Errorf("invalid storage cookie scope")
		}
		if ran := r.Header.Get("Range"); ran != "" {
			var lo, hi int
			if n, _ := fmt.Sscanf(ran, "bytes=%d-%d", &lo, &hi); n != 2 || lo < 0 || hi < lo || hi >= len(data) {
				return nil, fmt.Errorf("invalid range")
			}
			if hi > 0 {
				if lo == 0 {
					f.first++
				}
				if f.onChunk != nil {
					f.onChunk(lo)
				}
			}
			out.StatusCode = 206
			out.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, len(data)))
			data = data[lo : hi+1]
		}
		out.Header.Set("ETag", `"fixture-v1"`)
	default:
		return nil, fmt.Errorf("unexpected fixture route")
	}
	out.ContentLength = int64(len(data))
	out.Body = io.NopCloser(bytes.NewReader(data))
	return out, nil
}

const readyMarker = "QBACKUP-CHECKPOINT-DURABLE"

func startDownloadAndBlock(t *testing.T, base string) {
	t.Helper()
	home := filepath.Join(base, "state")
	seed(t, home, "test", fixtureUID)
	rt := &downloadFixture{data: fixtureData(), onChunk: func(offset int) {
		// This callback runs in worker 1 on the next range, immediately
		// after range 1's fsync and SQLite commit. Never sync the guest.
		if offset == 65536 {
			fmt.Println(readyMarker)
			<-time.After(3 * time.Minute)
		}
	}}
	code, s := invoke(t, home, rt, "download", "id:file1", filepath.Join(base, "out"))
	t.Fatalf("download not interrupted: exit %d %s", code, s)
}

func resumeDownload(t *testing.T, base string, corrupt bool) {
	t.Helper()
	home := filepath.Join(base, "state")
	out := filepath.Join(base, "out")
	if _, err := os.Lstat(filepath.Join(out, "payload.bin")); !os.IsNotExist(err) {
		t.Fatal("published partial target")
	}
	parts, err := filepath.Glob(filepath.Join(out, ".qbackup-part-*"))
	if err != nil || len(parts) != 1 {
		t.Fatal("missing staging file", err, len(parts))
	}
	if corrupt {
		fd, e := os.OpenFile(parts[0], os.O_WRONLY, 0)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = fd.WriteAt([]byte("corruption"), 13); e != nil {
			t.Fatal(e)
		}
		fd.Close()
	}
	rt := &downloadFixture{data: fixtureData()}
	var runs []state.Run
	s := runOK(t, home, rt, "tasks")
	if json.Unmarshal([]byte(s), &runs) != nil || len(runs) != 1 || runs[0].Status != "interrupted" {
		t.Fatal("no recorded interrupted task", s)
	}
	runOK(t, home, rt, "resume", runs[0].ID)
	content, err := os.ReadFile(filepath.Join(out, "payload.bin"))
	if err != nil || !bytes.Equal(content, rt.data) {
		t.Fatal("recovered bytes differ", err)
	}
	if !corrupt && rt.first != 0 || corrupt && rt.first != 1 {
		t.Fatal("unexpected number of first-range requests", rt.first)
	}
	if remains, _ := filepath.Glob(filepath.Join(out, ".qbackup-part-*")); len(remains) > 0 {
		t.Fatal("stale part")
	}
}

func TestCrashHelper(t *testing.T) {
	if base := os.Getenv("QBACKUP_TEST_CRASH_BASE"); base != "" {
		startDownloadAndBlock(t, base)
	}
	t.Skip("only launched by TestSIGKILL")
}

func TestSIGKILL(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(fmt.Sprint("corrupt_", corrupt), func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashHelper$", "-test.v")
			child.Env = append(os.Environ(), "QBACKUP_TEST_CRASH_BASE="+dir)
			child.Stderr = os.Stderr
			output, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err = child.Start(); err != nil {
				t.Fatal(err)
			}
			killed := false
			var log strings.Builder
			sc := bufio.NewScanner(output)
			for sc.Scan() {
				log.WriteString(sc.Text() + "\n")
				if strings.Contains(sc.Text(), readyMarker) {
					if err = child.Process.Kill(); err != nil {
						t.Fatal(err)
					}
					killed = true
					break
				}
			}
			if err = child.Wait(); err == nil || !killed {
				t.Fatalf("failed to inject SIGKILL: %v %s", err, log.String())
			}
			resumeDownload(t, dir, corrupt)
		})
	}
}

// Run only in the disposable VM created by scripts/powercut.py.
func TestPowerGuest(t *testing.T) {
	switch os.Getenv("QBACKUP_POWER_GUEST") {
	case "cut":
		startDownloadAndBlock(t, "/disk")
	case "recover":
		resumeDownload(t, "/disk", false)
		fmt.Println("QBACKUP-RECOVERED-FIRST-RANGE")
		rt := &downloadFixture{data: fixtureData()}
		code, s := invoke(t, "/disk/state", rt, "download", "id:file1", "/small")
		if code != 6 || !strings.Contains(s, "disk_full") {
			t.Fatal("wanted ENOSPC", code, s)
		}
		if _, err := os.Stat("/small/payload.bin"); !os.IsNotExist(err) {
			t.Fatal("published partial target on ENOSPC")
		}
		fmt.Println("QBACKUP-ENOSPC-SAFE")
	case "space":
		rt := &downloadFixture{data: fixtureData()}
		runOK(t, "/disk/state", rt, "download", "id:file1", "/small")
		b, err := os.ReadFile("/small/payload.bin")
		if err != nil || !bytes.Equal(b, rt.data) || rt.first != 0 {
			t.Fatal("did not resume after adding disk space", err, rt.first)
		}
		fmt.Println("QBACKUP-SPACE-RECOVERED")
	default:
		t.Skip("only for the isolated QEMU guest")
	}
}

func TestMain(m *testing.M) { state.PrivateProcess(); os.Exit(m.Run()) }

func TestKillUploadHelper(t *testing.T) {
	base := os.Getenv("QBACKUP_TEST_KILL_UPLOAD")
	if base == "" {
		t.Skip("only for the upload SIGKILL test")
	}
	host := os.Getenv("QBACKUP_TEST_SERVER")
	if !strings.HasPrefix(host, "127.0.0.1:") {
		t.Fatal("expected loopback")
	}
	rt := &loopback{host: host, http: &http.Transport{DisableKeepAlives: true}}
	gate := intercept(func(req *http.Request) (*http.Response, error) {
		if req.Method == "PUT" && req.URL.Query().Get("partNumber") == "2" {
			fmt.Println(readyMarker)
			<-time.After(3 * time.Minute)
		}
		return rt.RoundTrip(req)
	})
	code, s := invoke(t, filepath.Join(base, "home"), gate, "upload", filepath.Join(base, "source"), "/")
	t.Fatalf("upload not interrupted: exit %d %s", code, s)
}

func TestSIGKILLUpload(t *testing.T) {
	x := lab(t)
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	seed(t, home, "a", fixtureUID)
	writeFile(t, filepath.Join(dir, "source"), fixtureData())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKillUploadHelper$", "-test.v")
	child.Env = append(os.Environ(), "QBACKUP_TEST_KILL_UPLOAD="+dir, "QBACKUP_TEST_SERVER="+x.rt.host)
	child.Stderr = os.Stderr
	output, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	var log strings.Builder
	sc := bufio.NewScanner(output)
	var id string
	for sc.Scan() {
		log.WriteString(sc.Text() + "\n")
		if strings.Contains(sc.Text(), readyMarker) {
			runs := readJSON[[]state.Run](t, runOK(t, home, x.rt, "tasks"))
			if len(runs) != 1 || runs[0].Status != "running" {
				t.Fatal("live task not visible")
			}
			id = runs[0].ID
			if code, _ := invoke(t, home, x.rt, "-a", "a", "quota"); code != 7 {
				t.Fatal("running account should be locked", code)
			}
			// A separate process can still bind another UID and run its
			// own upload, despite identical remote paths and task data.
			other := lab(t)
			seed(t, home, "b", "97777")
			runOK(t, home, other.rt, "-a", "b", "upload", filepath.Join(dir, "source"), "/")
			if got := other.count(); got.finish != 1 || got.pre != 1 {
				t.Fatal("other process reused the wrong upload", got)
			}
			if err = child.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			killed = true
			break
		}
	}
	if err = child.Wait(); err == nil || !killed {
		t.Fatalf("failed to kill upload: %v %s", err, log.String())
	}
	// Verify that offline recovery state does not expose the task's
	// authorization info or any of the cookie jar values.
	for _, name := range []string{"state.sqlite", "state.sqlite-wal", "state.sqlite-shm"} {
		b, e := os.ReadFile(filepath.Join(home, name))
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			t.Fatal(e)
		}
		for _, secret := range []string{"fixture-download", "sensitive-auth-info", "signed-oss-token"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Fatal("unencrypted secret in " + name)
			}
		}
	}
	runOK(t, home, x.rt, "resume", id)
	count := x.count()
	if count.put[1] != 1 || count.merge != 1 || count.finish != 1 || count.listed != 1 {
		t.Fatal("upload did not resume", count)
	}
	if !bytes.Equal(fixtureData(), x.find("source").data) {
		t.Fatal("bad resumed upload")
	}
}

// A provider may expose an opaque strong ETag but no content digest.
// Damage already received bytes during another range, before finalization.
func TestETagOnlyDiskVerification(t *testing.T) {
	home, out := t.TempDir(), t.TempDir()
	seed(t, home, "user", fixtureUID)
	data := fixtureData()
	rt := &downloadFixture{data: data, noMD5: true}
	damaged := false
	rt.onChunk = func(offset int) {
		if offset != 65536 || damaged {
			return
		}
		paths, err := filepath.Glob(filepath.Join(out, ".qbackup-part-*"))
		if err != nil || len(paths) != 1 {
			t.Error("no temporary file", err)
			return
		}
		f, err := os.OpenFile(paths[0], os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		if _, err = f.WriteAt([]byte("damage"), 4); err != nil {
			t.Error(err)
			return
		}
		damaged = true
	}
	code, reply := invoke(t, home, rt, "download", "id:file1", out)
	if code != 5 || !damaged {
		t.Fatal("corruption not detected", code, reply)
	}
	name := filepath.Join(out, "payload.bin")
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal("published corrupt range")
	}
	runOK(t, home, rt, "resume", readJSON[map[string]any](t, reply)["task_id"].(string))
	if rt.first != 2 {
		t.Fatal("failed to refetch invalid range", rt.first)
	}
	sameFile(t, name, data)
}

func TestPublishDuringRace(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	seed(t, home, "a", fixtureUID)
	target := filepath.Join(dir, "payload.bin")
	other := []byte("arrived after the transfer started")
	rt := &downloadFixture{data: fixtureData(), onChunk: func(offset int) {
		if offset == 65536 {
			if err := os.WriteFile(target, other, 0600); err != nil {
				t.Error(err)
			}
		}
	}}
	if code, reply := invoke(t, home, rt, "download", "id:file1", dir); code != 5 {
		t.Fatal(code, reply)
	}
	sameFile(t, target, other)
}

func TestRefuseReplacedStaging(t *testing.T) {
	for _, kind := range []string{"link", "symlink", "replacement"} {
		t.Run(kind, func(t *testing.T) {
			x := lab(t)
			home, dst := t.TempDir(), t.TempDir()
			seed(t, home, "a", fixtureUID)
			fid := x.add("0", "payload", false, fixtureData())
			x.configure(func(b *behavior) { b.disconnectRange = 65536 })
			code, result := invoke(t, home, x.rt, "download", "id:"+fid, dst)
			if code != 8 {
				t.Fatal(code, result)
			}
			id := readJSON[map[string]any](t, result)["task_id"].(string)
			paths, err := filepath.Glob(filepath.Join(dst, ".qbackup-part-*"))
			if err != nil || len(paths) != 1 {
				t.Fatal(err)
			}
			p := paths[0]
			outside := filepath.Join(t.TempDir(), "outside")
			switch kind {
			case "link":
				err = os.Link(p, outside)
			case "symlink", "replacement":
				if err = os.Rename(p, outside); err != nil {
					t.Fatal(err)
				}
				if kind == "symlink" {
					err = os.Symlink(outside, p)
				} else {
					writeFile(t, p, []byte("different file"))
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(outside)
			if err != nil {
				t.Fatal(err)
			}
			if code, reply := invoke(t, home, x.rt, "resume", id); code != 5 {
				t.Fatal(code, reply)
			}
			sameFile(t, outside, before)
			if _, err = os.Stat(filepath.Join(dst, "payload")); !os.IsNotExist(err) {
				t.Fatal("published after tampering")
			}
		})
	}
}
