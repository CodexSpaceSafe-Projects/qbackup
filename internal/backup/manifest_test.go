package backup

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"qbackup/internal/state"
)

func TestManifestValidation(t *testing.T) {
	good := manifest{Format: version, Created: "20261217T080000.000000000Z", UID: "test", Repository: "folder",
		Items: []Item{{Path: "a", Dir: true}, {Path: "a/x", SHA256: strings.Repeat("7", 64), FID: "object", Size: 123}}}
	b, _ := json.Marshal(good)
	id := good.Created + "-" + digest(b)
	if _, err := decode(b, id, "test", "folder"); err != nil {
		t.Fatal(err)
	}
	if _, err := decode(b, id, "another", "folder"); !errors.Is(err, state.ErrIdentity) {
		t.Fatal("foreign UID")
	}
	if _, err := decode(b, id, "test", "other"); err == nil {
		t.Fatal("foreign repo")
	}
	if _, err := decode(append(b, ' '), id, "test", "folder"); err == nil {
		t.Fatal("digest mismatch")
	}
	for _, name := range []string{".", "..", "../other", "/tmp/out", "a/../../file", "a//sub", "a/./c", "a/no-parent/c", "a\\bad", "a/\x00", "a/\n", "a/" + strings.Repeat("x", 256)} {
		v := good
		v.Items = append([]Item{}, good.Items...)
		v.Items[1].Path = name
		data, _ := json.Marshal(v)
		if _, err := decode(data, good.Created+"-"+digest(data), "test", "folder"); err == nil {
			t.Fatalf("unsafe manifest path %q", name)
		}
	}
	for _, f := range []func(*manifest){
		func(v *manifest) { v.Items[0].Dir = false },
		func(v *manifest) { v.Items[1].FID = "0" },
		func(v *manifest) { v.Items[1].Size = -1 },
		func(v *manifest) { v.Items[1].SHA256 = "deadbeef" },
		func(v *manifest) { v.Items[1].Path = v.Items[0].Path },
		func(v *manifest) {
			v.Items = append(v.Items, Item{Path: "b", SHA256: strings.Repeat("8", 64), FID: "object", Size: 123})
		},
		func(v *manifest) { v.Previous = id },
		func(v *manifest) { v.Format = "unknown" },
	} {
		v := good
		v.Items = append([]Item{}, good.Items...)
		f(&v)
		if err := v.validate("test", "folder"); err == nil {
			t.Fatal("accepted invalid manifest", v)
		}
	}
}

func TestExcludes(t *testing.T) {
	for _, test := range []struct {
		pattern, path string
		dir, want     bool
	}{
		{"*.tmp", "sub/a.tmp", false, true},
		{"/a.tmp", "sub/a.tmp", false, false},
		{"tmp/", "root/tmp", true, true},
		{"tmp/", "root/tmp", false, false},
		{"assets/**/cache/*.log", "assets/cache/a.log", false, true},
		{"assets/**/cache/*.log", "assets/a/b/cache/a.log", false, true},
		{"assets/*/cache", "assets/a/b/cache", true, false},
		{"**/private/**", "private", true, true},
		{"a[0-9]", "a9", false, true},
		{"/a/b", "other/a/b", false, false},
	} {
		p, err := patterns([]string{test.pattern})
		if err != nil {
			t.Fatal(err)
		}
		if p[0].matches(test.path, test.dir) != test.want {
			t.Error(test)
		}
	}
	for _, bad := range []string{"", "../a", "a//b", "./a", "a/[", "/"} {
		if _, err := patterns([]string{bad}); err == nil {
			t.Error("invalid pattern", bad)
		}
	}
}

func FuzzManifest(f *testing.F) {
	f.Add([]byte(`{"format":"qbackup/v1","uid":"u","repository_fid":"f","created":"20261217T080000.000000000Z","entries":[]}`))
	f.Add([]byte(`{"entries":[{"path":"../unsafe"}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		id := "20261217T080000.000000000Z-" + digest(b)
		m, err := decode(b, id, "u", "f")
		if err == nil {
			for _, v := range m.Items {
				if !safePath(v.Path) {
					t.Fatal("unsafe accepted")
				}
			}
		}
	})
}
