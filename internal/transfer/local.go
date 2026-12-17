package transfer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"qbackup/internal/drive"
)

func Within(base, child string) bool {
	rel, err := filepath.Rel(base, child)
	return err == nil && filepath.IsLocal(rel)
}

func safeRel(p string) bool {
	if !fs.ValidPath(p) || !filepath.IsLocal(p) {
		return false
	}
	for _, component := range strings.Split(p, "/") {
		if !drive.NameOK(component) {
			return false
		}
	}
	return true
}

func syncDir(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Destination resolves the user-supplied base exactly once. Cloud names are
// always resolved beneath that descriptor with os.Root, never filepath.Join
// against an untrusted absolute path.
func (e *Engine) Destination(dir string) (*os.Root, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if e.privatePath(abs) {
		return nil, drive.ErrUnsafe
	}
	if info, x := os.Lstat(abs); x == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, drive.ErrUnsafe
	}
	if err = os.MkdirAll(abs, 0700); err != nil {
		return nil, err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	if e.privatePath(abs) {
		return nil, drive.ErrUnsafe
	}
	e.targets = make(map[localID]string)
	return os.OpenRoot(abs)
}

type localID struct{ dev, ino uint64 }

// Distinct snapshot names can be aliases on case/normalization-insensitive
// filesystems. Even identical contents must not mask a collapsed path.
func (e *Engine) remember(st fs.FileInfo, rel string) error {
	sys := st.Sys().(*syscall.Stat_t)
	id := localID{uint64(sys.Dev), sys.Ino}
	if e.targets == nil {
		e.targets = make(map[localID]string)
	}
	if previous, ok := e.targets[id]; ok && previous != rel {
		return fmt.Errorf("本地路径 %q 与 %q 指向同一文件或目录: %w", previous, rel, drive.ErrConflict)
	}
	e.targets[id] = rel
	return nil
}

// Dir creates private subdirectories while rejecting preexisting symlinks.
// Recheck the opened descriptor so that a raced replacement is not accepted.
func (engine *Engine) Dir(root *os.Root, rel string) (*os.Root, error) {
	if rel != "." && !safeRel(rel) {
		return nil, drive.ErrUnsafe
	}
	if Within(engine.DB.Home, filepath.Join(root.Name(), rel)) {
		return nil, drive.ErrUnsafe
	}
	parent, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	if rel == "." {
		return parent, nil
	}
	current := ""
	for _, name := range strings.Split(rel, "/") {
		current = path.Join(current, name)
		if stateDir(filepath.Join(root.Name(), current)) {
			parent.Close()
			return nil, drive.ErrUnsafe
		}
		info, e := parent.Lstat(name)
		if os.IsNotExist(e) {
			if e = parent.Mkdir(name, 0700); e == nil {
				e = syncDir(parent)
			}
			if e == nil {
				info, e = parent.Lstat(name)
			}
		}
		if e != nil {
			parent.Close()
			return nil, e
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			parent.Close()
			return nil, drive.ErrUnsafe
		}
		next, e := parent.OpenRoot(name)
		parent.Close()
		if e != nil {
			return nil, e
		}
		actual, e := next.Stat(".")
		if e != nil || !os.SameFile(info, actual) {
			next.Close()
			return nil, drive.ErrUnsafe
		}
		if e = engine.remember(actual, current); e != nil {
			next.Close()
			return nil, e
		}
		parent = next
	}
	return parent, nil
}

type staging struct {
	Name          string
	Device, Inode uint64
	Size          int64
}

const tmpPrefix = ".qbackup-part-"

func (tmp staging) owns(st fs.FileInfo) bool {
	if tmp.Name == "" || !strings.HasPrefix(tmp.Name, tmpPrefix) || !drive.NameOK(tmp.Name) || !st.Mode().IsRegular() {
		return false
	}
	sys := st.Sys().(*syscall.Stat_t)
	return tmp.Device == uint64(sys.Dev) && tmp.Inode == sys.Ino && sys.Uid == uint32(os.Geteuid())
}
func (tmp staging) remove(dir *os.Root) error {
	if tmp.Name == "" {
		return nil
	}
	if !drive.NameOK(tmp.Name) || !strings.HasPrefix(tmp.Name, tmpPrefix) {
		return drive.ErrUnsafe
	}
	info, err := dir.Lstat(tmp.Name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !tmp.owns(info) {
		return fmt.Errorf("临时文件已被替换，拒绝删除: %w", drive.ErrUnsafe)
	}
	return dir.Remove(tmp.Name)
}

func (tmp staging) open(dir *os.Root) (*os.File, error) {
	if !drive.NameOK(tmp.Name) || !strings.HasPrefix(tmp.Name, tmpPrefix) {
		return nil, drive.ErrUnsafe
	}
	st, err := dir.Lstat(tmp.Name)
	if err != nil {
		return nil, err
	}
	if !tmp.owns(st) || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, drive.ErrUnsafe
	}
	f, err := dir.OpenFile(tmp.Name, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	now, err := f.Stat()
	if err != nil || !tmp.owns(now) || !os.SameFile(st, now) || now.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, drive.ErrUnsafe
	}
	return f, nil
}

func publish(dir *os.Root, tmp staging, name string) error {
	st, err := dir.Lstat(tmp.Name)
	if err != nil {
		return err
	}
	if !tmp.owns(st) || st.Size() != tmp.Size || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return drive.ErrUnsafe
	}
	// Creating a second hard link is atomic and fails if the destination
	// appears between our previous existence check and this call.
	if err = dir.Link(tmp.Name, name); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return drive.ErrConflict
		}
		return fmt.Errorf("无法安全发布文件，目标文件系统需支持硬链接: %w", err)
	}
	if err = syncDir(dir); err != nil {
		return err
	}
	if err = tmp.remove(dir); err != nil {
		return err
	}
	return syncDir(dir)
}
