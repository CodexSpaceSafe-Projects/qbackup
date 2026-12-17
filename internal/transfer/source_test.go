package transfer

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPrefixState(t *testing.T) {
	h := sha1.New()
	h.Write(make([]byte, 64))
	s, err := prefixState(h, 64)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]string
	if err = json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	// SHA-1 compression of a single block of zeros, before padding.
	expected := map[string]string{"hash_type": "sha1", "h0": "2461271269", "h1": "1448643821", "h2": "1813695822", "h3": "3204792168", "h4": "167197331", "Nl": "512", "Nh": "0", "data": "", "num": "0"}
	if len(fields) != len(expected) {
		t.Fatal("extra hash fields")
	}
	for k, v := range expected {
		if fields[k] != v {
			t.Fatal(k, fields[k], v)
		}
	}
	for _, n := range []int64{0, 63, 65, 128} {
		if _, err := prefixState(h, n); err == nil {
			t.Fatal("accepted wrong SHA1 boundary", n)
		}
	}
}

func TestSourceReplacedOrChangedInPlace(t *testing.T) {
	for _, replace := range []bool{false, true} {
		p := t.TempDir()
		file := filepath.Join(p, "doc")
		if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(p)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		s, err := OpenSource(ctx, root, "doc")
		if err != nil {
			t.Fatal(err)
		}
		if replace {
			if err = os.Remove(file); err != nil {
				t.Fatal(err)
			}
		}
		if err = os.WriteFile(file, []byte("modified"), 0600); err != nil {
			t.Fatal(err)
		}
		mt := time.Unix(0, s.Mtime)
		if err = os.Chtimes(file, mt, mt); err != nil {
			t.Fatal(err)
		}
		if err = s.verify(ctx); !errors.Is(err, ErrSource) {
			t.Fatal("modification not detected", err)
		}
		s.Close()
		root.Close()
	}
}

func TestLimiterIsAggregateAndCancellable(t *testing.T) {
	l := limiter{rate: 1024}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	for range 4 {
		if err := l.wait(ctx, 64); err != nil {
			t.Fatal(err)
		}
	}
	if time.Since(start) < 170*time.Millisecond {
		t.Fatal("rate limit ignored")
	}
	cancel()
	if !errors.Is(l.wait(ctx, 1), context.Canceled) {
		t.Fatal("pacing ignored cancellation")
	}
}

func TestRanges(t *testing.T) {
	for _, size := range []int64{0, 1, 63, 64, 65, 128, 129, 100001} {
		n, err := countParts(size, 64)
		if err != nil {
			t.Fatal(err)
		}
		var pos int64
		for i := 0; i < n; i++ {
			start, length := span(i, size, 64)
			if start != pos || length < 0 || length > 64 {
				t.Fatal(start, pos, length)
			}
			pos += length
		}
		if pos != size {
			t.Fatal(pos, size)
		}
	}
	if strongTag("W/\"v1\"") || strongTag("abc") || !strongTag("\"abc\"") {
		t.Fatal("weak etag")
	}
}
