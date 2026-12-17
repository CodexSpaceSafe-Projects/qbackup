package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"qbackup/internal/drive"
	"qbackup/internal/transfer"
)

type Selection struct {
	Snapshot string
	Only     string
	// Pin durably records the selected ID before a task can create files.
	Pin func(id string) error
}

type Recovery struct {
	Snapshot    string `json:"snapshot"`
	Files       int    `json:"files"`
	Directories int    `json:"directories"`
	Bytes       int64  `json:"bytes"`
	Objects     int    `json:"unique_objects"`
}

// Choosing "latest" requires an unambiguous directory. When recovering by
// a trusted, previously saved ID, unrelated damaged names must not prevent
// recovery. The exact name must still be unique and its digest must verify.
func (r *Repository) selectSnapshot(ctx context.Context, id string) (Snapshot, error) {
	if id == "" || id == "latest" {
		snaps, err := r.list(ctx)
		if err != nil {
			return Snapshot{}, err
		}
		if len(snaps) == 0 {
			return Snapshot{}, errors.New("没有找到指定快照")
		}
		return snaps[0], nil
	}
	created, _, err := parseID(id)
	if err != nil {
		return Snapshot{}, err
	}
	if r.snapshots.ID == "" {
		return Snapshot{}, drive.ErrMissing
	}
	f, err := r.e.Client.Find(ctx, r.snapshots.ID, id+".json")
	if err != nil {
		return Snapshot{}, err
	}
	if f.Dir {
		return Snapshot{}, errManifest
	}
	return Snapshot{ID: id, Created: created, FID: f.ID, Size: f.Size}, nil
}

func (r *Repository) selectItems(ctx context.Context, sel Selection) (string, []Item, error) {
	if sel.Only != "" && !safePath(sel.Only) {
		return "", nil, drive.ErrUnsafe
	}
	s, err := r.selectSnapshot(ctx, sel.Snapshot)
	if err != nil {
		return "", nil, err
	}
	m, err := r.load(ctx, s)
	if err != nil {
		return "", nil, err
	}
	if sel.Pin != nil {
		if err = sel.Pin(s.ID); err != nil {
			return "", nil, err
		}
	}
	if sel.Only == "" {
		return s.ID, m.Items, nil
	}
	var out []Item
	for _, x := range m.Items {
		if x.Path == sel.Only || strings.HasPrefix(x.Path, sel.Only+"/") {
			out = append(out, x)
		}
	}
	if len(out) == 0 {
		return "", nil, drive.ErrMissing
	}
	return s.ID, out, nil
}

func Show(ctx context.Context, e *transfer.Engine, remote string, sel Selection) ([]Item, error) {
	r, err := open(ctx, e, remote, read)
	if err != nil {
		return nil, err
	}
	_, items, err := r.selectItems(ctx, sel)
	return items, err
}

// Recover performs a full content verification when dest is empty. It can
// run on a fresh machine after authenticating with the same real UID.
func Recover(ctx context.Context, e *transfer.Engine, remote, dest string, sel Selection) (Recovery, error) {
	var result Recovery
	r, err := open(ctx, e, remote, read)
	if err != nil {
		return result, err
	}
	id, items, err := r.selectItems(ctx, sel)
	if err != nil {
		return result, err
	}
	result.Snapshot = id
	objects := make(map[string]drive.Entry)
	// Check the repository boundary and all referenced object metadata
	// before creating the first file. A provider may assign a new FID after
	// a missing object is re-uploaded. The digest and shard remain binding.
	for _, x := range items {
		if x.Dir || x.FID == "" || objects[x.SHA256].ID != "" {
			continue
		}
		dir, children, err := r.bucket(ctx, x.SHA256[:2], false)
		if err != nil {
			return result, err
		}
		obj, ok := children[x.SHA256]
		if !ok || obj.Dir || obj.Size != x.Size {
			return result, fmt.Errorf("缺少或损坏的云端对象 %q: %w", x.Path, drive.ErrIntegrity)
		}
		f, err := e.Client.Info(ctx, obj.ID)
		if err != nil {
			return result, err
		}
		if f.Name != x.SHA256 || f.Dir || f.Parent != dir.ID || f.Size != x.Size {
			return result, drive.ErrIntegrity
		}
		objects[x.SHA256] = f
	}
	result.Objects = len(objects)
	var root *os.Root
	if dest != "" {
		root, err = e.Destination(dest)
		if err != nil {
			return result, err
		}
		defer root.Close()
	}
	verified := make(map[string]bool)
	for _, x := range items {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		if x.Dir {
			if root != nil {
				dir, err := e.Dir(root, x.Path)
				if err != nil {
					return result, err
				}
				if err = dir.Close(); err != nil {
					return result, err
				}
			}
			result.Directories++
			continue
		}
		f := objects[x.SHA256]
		if root != nil {
			attrs := transfer.Attributes{SHA256: x.SHA256, Executable: x.Executable, Mtime: x.Mtime}
			if x.FID == "" {
				err = e.RestoreEmpty(root, x.Path, attrs)
			} else {
				err = e.Download(ctx, root, x.Path, f, attrs)
			}
		} else if x.FID != "" && !verified[x.SHA256] {
			err = e.Verify(ctx, f, x.SHA256)
			verified[x.SHA256] = err == nil
		}
		if err != nil {
			return result, fmt.Errorf("校验或恢复 %q: %w", x.Path, err)
		}
		result.Files++
		result.Bytes += x.Size
	}
	return result, nil
}
