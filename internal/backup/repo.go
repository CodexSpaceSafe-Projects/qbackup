package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"qbackup/internal/drive"
	"qbackup/internal/transfer"
)

type Repository struct {
	e                        *transfer.Engine
	root, objects, snapshots drive.Entry
	shards                   map[string]drive.Entry
	contents                 map[string]map[string]drive.Entry
}

// mode separates preview (missing is empty), backup (create) and recovery
// (read-only, missing is fatal). A repository is scoped to one invocation.
type mode int

const (
	read mode = iota
	create
	preview
)

func open(ctx context.Context, e *transfer.Engine, remote string, how mode) (*Repository, error) {
	r := &Repository{e: e, shards: make(map[string]drive.Entry), contents: make(map[string]map[string]drive.Entry)}
	root, err := e.Client.Resolve(ctx, remote, how == create)
	if errors.Is(err, drive.ErrMissing) && how == preview {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if !root.Dir {
		return nil, drive.ErrConflict
	}
	r.root = root
	names, err := e.Client.List(ctx, root.ID)
	if err != nil {
		return nil, err
	}
	for _, spec := range []struct {
		name string
		dest *drive.Entry
	}{{snapDir, &r.snapshots}, {objectsDir, &r.objects}} {
		dir, err := drive.Lookup(names, spec.name)
		if errors.Is(err, drive.ErrMissing) {
			if how == create {
				dir, err = e.Client.MakeDir(ctx, root.ID, spec.name)
			} else {
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		if !dir.Dir {
			return nil, drive.ErrConflict
		}
		*spec.dest = dir
	}
	return r, nil
}

func (r *Repository) list(ctx context.Context) ([]Snapshot, error) {
	out := []Snapshot{}
	if r.snapshots.ID == "" {
		return out, nil
	}
	files, err := r.e.Client.List(ctx, r.snapshots.ID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	for _, f := range files {
		if f.Dir || !strings.HasSuffix(f.Name, ".json") {
			continue
		}
		id := strings.TrimSuffix(f.Name, ".json")
		created, _, err := parseID(id)
		if err != nil {
			return nil, fmt.Errorf("快照目录含未知清单 %q: %w", f.Name, err)
		}
		if seen[id] {
			return nil, drive.ErrConflict
		}
		seen[id] = true
		out = append(out, Snapshot{ID: id, Created: created, FID: f.ID, Size: f.Size})
	}
	slices.SortFunc(out, func(a, b Snapshot) int { return strings.Compare(b.ID, a.ID) })
	return out, nil
}

func List(ctx context.Context, e *transfer.Engine, remote string) ([]Snapshot, error) {
	r, err := open(ctx, e, remote, read)
	if err != nil {
		return nil, err
	}
	return r.list(ctx)
}

func (r *Repository) load(ctx context.Context, snap Snapshot) (manifest, error) {
	var zero manifest
	f, err := r.e.Client.Info(ctx, snap.FID)
	if err != nil {
		return zero, err
	}
	if f.Name != snap.ID+".json" || f.Parent != r.snapshots.ID || f.Dir || f.Size != snap.Size {
		return zero, errManifest
	}
	_, sha, err := parseID(snap.ID)
	if err != nil {
		return zero, err
	}
	raw, err := r.e.ReadSmall(ctx, f, maxManifest, sha)
	if err != nil {
		return zero, err
	}
	return decode(raw, snap.ID, r.e.Client.UID(), r.root.ID)
}

func (r *Repository) bucket(ctx context.Context, prefix string, makeDir bool) (drive.Entry, map[string]drive.Entry, error) {
	var empty drive.Entry
	if r.objects.ID == "" {
		return empty, nil, nil
	}
	if r.shards == nil {
		return empty, nil, errManifest
	}
	if r.contents[prefix] != nil {
		return r.shards[prefix], r.contents[prefix], nil
	}
	if len(r.shards) == 0 {
		dirs, err := r.e.Client.List(ctx, r.objects.ID)
		if err != nil {
			return empty, nil, err
		}
		for _, d := range dirs {
			if !drive.ValidHash(d.Name, 2) {
				continue
			}
			if !d.Dir || r.shards[d.Name].ID != "" {
				return empty, nil, drive.ErrConflict
			}
			r.shards[d.Name] = d
		}
	}
	dir := r.shards[prefix]
	children := make(map[string]drive.Entry)
	if dir.ID == "" && makeDir {
		var err error
		dir, err = r.e.Client.MakeDir(ctx, r.objects.ID, prefix)
		if err != nil {
			return empty, nil, err
		}
		r.shards[prefix] = dir
	} else if dir.ID != "" {
		files, err := r.e.Client.List(ctx, dir.ID)
		if err != nil {
			return empty, nil, err
		}
		for _, f := range files {
			if children[f.Name].ID != "" {
				return empty, nil, drive.ErrConflict
			}
			children[f.Name] = f
		}
	}
	r.contents[prefix] = children
	return dir, children, nil
}

// Publish exactly one self-checking manifest after all objects succeeded.
// No mutable "latest" pointer or local catalog is needed during recovery.
func (r *Repository) publish(ctx context.Context, id string, raw []byte) (err error) {
	f, err := os.CreateTemp(r.e.DB.Home, ".manifest-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(r.e.DB.Home)
	if err != nil {
		return err
	}
	defer root.Close()
	src, err := transfer.OpenSource(ctx, root, filepath.Base(f.Name()))
	if err != nil {
		return err
	}
	defer src.Close()
	if src.SHA256 != digest(raw) {
		return drive.ErrIntegrity
	}
	_, err = r.e.Upload(ctx, src, r.snapshots.ID, id+".json", nil)
	return err
}
