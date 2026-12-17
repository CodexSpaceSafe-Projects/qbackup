package transfer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"qbackup/internal/drive"
)

// Reinstallations and alternate --home directories are common. Excluding only
// the running DB could upload an older DB and its decryption key together.
// Reserve the default directory name and recognize custom state directories
// by their paired files, including a partially lost database or key.
func stateDir(dir string) bool {
	if strings.EqualFold(filepath.Base(dir), ".qbackup") {
		return true
	}
	has := func(name string) bool {
		info, err := os.Lstat(filepath.Join(dir, name))
		return err == nil && info.Mode().IsRegular()
	}
	key, db := has("master.key"), has("state.sqlite")
	return key && db || (key || db) && has("init.lock")
}

// Check ancestors as well when given a single file or a subdirectory.
func (e *Engine) privatePath(dir string) bool {
	if Within(e.DB.Home, dir) {
		return true
	}
	for {
		if stateDir(dir) {
			return true
		}
		parent := filepath.Dir(dir)
		if dir == parent {
			return false
		}
		dir = parent
	}
}

// Local resolves only the explicitly supplied local source. Walkers never
// follow symlinks within a source tree. A file uses its containing directory.
func (e *Engine) Local(input string) (*os.Root, string, error) {
	abs, err := filepath.Abs(input)
	if err != nil {
		return nil, "", err
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return nil, "", err
	}
	if !st.IsDir() && !st.Mode().IsRegular() {
		return nil, "", drive.ErrUnsafe
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, "", err
	}
	name := "."
	if !st.IsDir() {
		name = filepath.Base(abs)
		abs = filepath.Dir(abs)
	}
	if e.privatePath(abs) {
		return nil, "", fmt.Errorf("拒绝上传 qbackup 状态及凭证目录: %w", drive.ErrUnsafe)
	}
	root, err := os.OpenRoot(abs)
	return root, name, err
}

// Skip keeps qbackup itself, partial downloads and special files out of
// backups. A symlink cannot be used to pull secrets from outside the tree.
func (e *Engine) Skip(root *os.Root, rel string, d fs.DirEntry) bool {
	p := filepath.Join(root.Name(), rel)
	if d.IsDir() {
		return Within(e.DB.Home, p) || stateDir(p)
	}
	return !d.Type().IsRegular() ||
		strings.HasPrefix(d.Name(), tmpPrefix) && drive.ValidHash(strings.TrimPrefix(d.Name(), tmpPrefix), 32)
}

type Summary struct {
	Files   int   `json:"files"`
	Dirs    int   `json:"directories"`
	Skipped int   `json:"skipped"`
	Bytes   int64 `json:"bytes"`
}

func (e *Engine) UploadTree(ctx context.Context, local, remoteDir string) (Summary, error) {
	var result Summary
	root, start, err := e.Local(local)
	if err != nil {
		return result, err
	}
	defer root.Close()
	target, err := e.Client.Resolve(ctx, remoteDir, true)
	if err != nil {
		return result, err
	}
	dirs := map[string]drive.Entry{"": target}
	cache := make(map[string][]drive.Entry)
	base := filepath.Base(root.Name())
	err = fs.WalkDir(root.FS(), start, func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if e.Skip(root, rel, d) {
			result.Skipped++
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		name, parent := d.Name(), path.Dir(rel)
		if rel == "." {
			name = base
			parent = ""
		} else if start != "." {
			parent = ""
		}
		if !drive.NameOK(name) {
			return fmt.Errorf("源文件名不受支持 %q: %w", name, drive.ErrUnsafe)
		}
		p := dirs[parent]
		list, ok := cache[p.ID]
		if !ok {
			list, err = e.Client.List(ctx, p.ID)
			if err != nil {
				return err
			}
			cache[p.ID] = list
		}
		item, err := drive.Lookup(list, name)
		if err != nil && !errors.Is(err, drive.ErrMissing) {
			return err
		}
		if d.IsDir() {
			if errors.Is(err, drive.ErrMissing) {
				item, err = e.Client.MakeDir(ctx, p.ID, name)
				if err != nil {
					return err
				}
			}
			if !item.Dir {
				return drive.ErrConflict
			}
			dirs[rel] = item
			result.Dirs++
			return nil
		}
		var existing *drive.Entry
		if err == nil {
			existing = &item
		}
		s, err := OpenSource(ctx, root, rel)
		if err != nil {
			return err
		}
		defer s.Close()
		if _, err = e.Upload(ctx, s, p.ID, name, existing); err != nil {
			return fmt.Errorf("上传 %q: %w", rel, err)
		}
		result.Files++
		result.Bytes += s.Size
		return nil
	})
	return result, err
}

func (e *Engine) DownloadTree(ctx context.Context, remote, localDir string) (Summary, error) {
	var result Summary
	start, err := e.Client.Resolve(ctx, remote, false)
	if err != nil {
		return result, err
	}
	dst, err := e.Destination(localDir)
	if err != nil {
		return result, err
	}
	defer dst.Close()
	base := ""
	mkdir := func(rel string) error {
		dir, err := e.Dir(dst, rel)
		if err != nil {
			return err
		}
		result.Dirs++
		return dir.Close()
	}
	if start.Dir && start.ID != "0" {
		base = start.Name
		if err = mkdir(base); err != nil {
			return result, err
		}
	}
	paths := make(map[string]bool)
	err = e.Client.Walk(ctx, start, true, func(rel string, f drive.Entry) error {
		rel = path.Join(base, rel)
		if paths[rel] {
			return drive.ErrConflict
		}
		paths[rel] = true
		if f.Dir {
			return mkdir(rel)
		}
		full, err := e.Client.Info(ctx, f.ID)
		if err != nil {
			return err
		}
		if full.Name != f.Name || full.Parent != f.Parent || full.Size != f.Size || full.Dir {
			return drive.ErrChanged
		}
		if err = e.Download(ctx, dst, rel, full, Attributes{}); err != nil {
			return fmt.Errorf("下载 %q: %w", rel, err)
		}
		result.Files++
		result.Bytes += f.Size
		return nil
	})
	return result, err
}
