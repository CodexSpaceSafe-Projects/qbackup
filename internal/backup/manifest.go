// Package backup implements a write-once, one-way snapshot repository. The
// cloud manifest is authoritative; the SQLite database is disposable for
// recovery after all committed snapshots have been verified.
package backup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"qbackup/internal/drive"
	"qbackup/internal/state"
)

const (
	version     = "qbackup/v1"
	stamp       = "20060102T150405.000000000Z"
	maxManifest = 64 << 20
	objectsDir  = "qbackup-objects-v1"
	snapDir     = "qbackup-snapshots-v1"
)

var (
	emptyDigest = digest(nil)
	errManifest = errors.New("快照清单无效，已拒绝恢复或追加")
	idPattern   = regexp.MustCompile(`^([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)-([0-9a-f]{64})$`)
)

type Item struct {
	Path       string `json:"path"`
	Dir        bool   `json:"directory,omitempty"`
	Size       int64  `json:"size,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	FID        string `json:"fid,omitempty"`
	Mtime      int64  `json:"mtime_ns,omitempty"`
	Executable bool   `json:"executable,omitempty"`
}

type manifest struct {
	Format     string `json:"format"`
	UID        string `json:"uid"`
	Repository string `json:"repository_fid"`
	Created    string `json:"created"`
	Previous   string `json:"previous,omitempty"`
	Items      []Item `json:"entries"`
}

type Snapshot struct {
	ID      string `json:"id"`
	Created string `json:"created"`
	Size    int64  `json:"manifest_bytes"`
	FID     string `json:"fid"`
}

func safePath(p string) bool {
	if p == "." || !fs.ValidPath(p) || len(p) > 4096 || strings.Count(p, "/") > 255 {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if !drive.NameOK(s) || len(s) > 255 {
			return false
		}
	}
	return true
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func parseID(id string) (string, string, error) {
	m := idPattern.FindStringSubmatch(id)
	if len(m) != 3 {
		return "", "", errManifest
	}
	if _, err := time.Parse(stamp, m[1]); err != nil {
		return "", "", errManifest
	}
	return m[1], m[2], nil
}

func (m manifest) validate(uid, root string) error {
	if m.UID != uid {
		return state.ErrIdentity
	}
	if m.Format != version || m.Repository != root || m.Items == nil {
		return errManifest
	}
	if _, err := time.Parse(stamp, m.Created); err != nil {
		return errManifest
	}
	if m.Previous != "" {
		date, _, err := parseID(m.Previous)
		if err != nil || date >= m.Created {
			return errManifest
		}
	}
	dirs := map[string]bool{".": true}
	known := make(map[string]Item)
	ids := make(map[string]string)
	last := ""
	for _, item := range m.Items {
		if !safePath(item.Path) || item.Path <= last || !dirs[path.Dir(item.Path)] {
			return errManifest
		}
		last = item.Path
		if item.Dir {
			if item.Size != 0 || item.FID != "" || item.SHA256 != "" || item.Executable || item.Mtime != 0 {
				return errManifest
			}
			dirs[item.Path] = true
			continue
		}
		if item.Size == 0 {
			if item.SHA256 != emptyDigest {
				return errManifest
			}
			// Contents are completely described by the empty digest.
			if item.FID == "" {
				continue
			}
		} else if item.SHA256 == emptyDigest {
			return errManifest
		}
		if item.Size < 0 || !drive.ValidID(item.FID) || item.FID == "0" || !drive.ValidHash(item.SHA256, 64) || strings.ToLower(item.SHA256) != item.SHA256 {
			return errManifest
		}
		if other, ok := known[item.SHA256]; ok && (other.Size != item.Size || other.FID != item.FID) {
			return errManifest
		}
		if sha, ok := ids[item.FID]; ok && sha != item.SHA256 {
			return errManifest
		}
		known[item.SHA256] = item
		ids[item.FID] = item.SHA256
	}
	return nil
}

func decode(b []byte, id, uid, root string) (manifest, error) {
	var m manifest
	date, sha, err := parseID(id)
	if err != nil || len(b) > maxManifest || !utf8.Valid(b) || digest(b) != sha {
		return m, errManifest
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(&m) != nil || d.Decode(new(any)) != io.EOF || m.Created != date {
		return m, errManifest
	}
	if err = m.validate(uid, root); err != nil {
		return manifest{}, err
	}
	return m, nil
}
