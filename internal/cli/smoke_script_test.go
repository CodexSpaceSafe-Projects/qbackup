package cli

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Exercise the actual acceptance script with a test-binary-only transport.
// No endpoint override, credential importer or demo mode exists in main.
func TestScriptChild(t *testing.T) {
	host := os.Getenv("QBACKUP_TEST_SCRIPT_HOST")
	if host == "" {
		t.Skip("only invoked by TestLiveScriptOffline")
	}
	index := slices.Index(os.Args, "--")
	if index < 0 || !strings.HasPrefix(host, "127.0.0.1:") {
		t.Fatal("invalid test invocation")
	}
	rt := &loopback{host: host, http: &http.Transport{DisableKeepAlives: true}}
	cmd := Runtime{Transport: rt}
	os.Exit(cmd.Run(context.Background(), os.Args[index+1:]))
}

func TestLiveScriptOffline(t *testing.T) {
	if os.Getenv("QBACKUP_TEST_SCRIPT") != "1" {
		t.Skip("set QBACKUP_TEST_SCRIPT=1 to validate the acceptance script against the local HTTP fixture")
	}
	x := lab(t)
	dir := t.TempDir()
	home := filepath.Join(dir, "state")
	seed(t, home, "scratch", fixtureUID)
	wrapper := filepath.Join(dir, "test-binary")
	writeFile(t, wrapper, []byte("#!/bin/sh\nexec \"$QBACKUP_TEST_EXE\" -test.run '^TestScriptChild$' -- \"$@\"\n"))
	if err := os.Chmod(wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	p := exec.CommandContext(ctx, "sh", "../../scripts/live-smoke.sh", "scratch", "/acceptance")
	p.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "QBACKUP_HOME=" + home,
		"QBACKUP_BIN=" + wrapper, "QBACKUP_TEST_EXE=" + exe, "QBACKUP_TEST_SCRIPT_HOST=" + x.rt.host}
	if b, err := p.CombinedOutput(); err != nil {
		t.Fatalf("test script failed against the local HTTP fixture: %v\n%s", err, b)
	}
	if count := x.count(); count.flash == 0 || count.finish == 0 || count.rangeReq == 0 {
		t.Fatal("missing transfer coverage", count)
	}
}
