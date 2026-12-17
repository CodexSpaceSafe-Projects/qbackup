package transfer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"qbackup/internal/drive"
	"qbackup/internal/state"
)

type Attributes struct {
	SHA256     string
	Executable bool
	Mtime      int64
}

type downloadJob struct {
	reader
	dir   *os.Root
	name  string
	attrs Attributes
	cp    state.Checkpoint
	tmp   staging
	fd    *os.File
	tag   string
}

func (e *Engine) Download(ctx context.Context, root *os.Root, rel string, file drive.Entry, attrs Attributes) error {
	if !safeRel(rel) || file.Dir || file.Size < 0 || attrs.SHA256 != "" && !drive.ValidHash(attrs.SHA256, 64) {
		return drive.ErrUnsafe
	}
	dir, err := e.Dir(root, path.Dir(rel))
	if err != nil {
		return err
	}
	defer dir.Close()
	target := filepath.Join(root.Name(), rel)
	if Within(e.DB.Home, target) {
		return drive.ErrUnsafe
	}
	j := &downloadJob{
		reader: reader{e: e, file: file, m: e.meter("下载", rel, file.Size)},
		dir:    dir, name: path.Base(rel), attrs: attrs, cp: e.DB.Checkpoint(e.uid, state.Hash("download", target)),
	}
	defer j.m.close()
	if err = j.run(ctx); err != nil {
		return err
	}
	st, err := dir.Lstat(j.name)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != file.Size {
		return drive.ErrConflict
	}
	return e.remember(st, rel)
}

func (j *downloadJob) run(ctx context.Context) error {
	prev, err := j.cp.Load(&j.tmp)
	if err != nil {
		return err
	}
	if st, e := j.dir.Lstat(j.name); e == nil {
		if !st.Mode().IsRegular() || st.Size() != j.file.Size {
			return drive.ErrConflict
		}
		src, err := OpenSource(ctx, j.dir, j.name)
		if err != nil {
			return err
		}
		defer src.Close()
		if !src.matches(j.file, j.attrs.SHA256) {
			return drive.ErrConflict
		}
		if j.attrs.SHA256 == "" {
			if err = j.e.Verify(ctx, j.file, src.SHA256); err != nil {
				return fmt.Errorf("现有文件与远端不符或无法确认: %w", err)
			}
		}
		if j.tmp.Name != "" && j.tmp.Name != j.name {
			if err = j.tmp.remove(j.dir); err != nil {
				return err
			}
			if err = syncDir(j.dir); err != nil {
				return err
			}
		}
		j.m.done.Store(j.file.Size)
		return j.cp.Clear()
	} else if !os.IsNotExist(e) {
		return e
	}

	ranged, err := j.probe(ctx)
	if err != nil {
		return err
	}
	id := state.Hash(j.file.ID, j.file.Parent, j.file.Name, strconv.FormatInt(j.file.Size, 10), j.file.MD5, j.file.SHA1,
		strconv.FormatInt(j.file.Updated, 10), j.tag, j.attrs.SHA256, strconv.FormatInt(j.e.opt.Chunk, 10))
	if prev != "" && prev == id && ranged && !j.e.opt.Restart {
		j.fd, err = j.tmp.open(j.dir)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if j.fd == nil {
		if err = j.tmp.remove(j.dir); err != nil {
			return err
		}
		if err = j.create(id); err != nil {
			return err
		}
	}
	defer j.fd.Close()
	if ranged {
		err = j.ranges(ctx)
		if errors.Is(err, errNoRange) {
			j.e.notice("服务端停止支持 Range，将重新串行下载完整文件")
			if err = j.cp.Save(id, j.tmp, true); err != nil {
				return err
			}
			ranged = false
		} else if err != nil {
			return err
		}
	}
	receivedSHA := j.attrs.SHA256
	if !ranged {
		j.m.done.Store(0)
		err = j.e.retry(ctx, func() error {
			return j.e.dataAttempt(ctx, func(sub context.Context, touch func()) error {
				if err := j.fd.Truncate(0); err != nil {
					return err
				}
				if _, err := j.fd.Seek(0, io.SeekStart); err != nil {
					return err
				}
				receipt, err := j.full(sub, j.fd, j.attrs.SHA256, touch)
				if err == nil {
					receivedSHA = receipt.SHA256
				}
				return err
			})
		})
		if err != nil {
			return err
		}
		j.m.done.Store(j.file.Size)
	}

	if err = j.fd.Sync(); err != nil {
		return err
	}
	if _, err = j.fd.Seek(0, io.SeekStart); err != nil {
		return err
	}
	fp, err := hashReader(ctx, j.fd)
	if err != nil {
		return err
	}
	if ranged && receivedSHA == "" && j.file.MD5 == "" && j.file.SHA1 == "" {
		if err = j.verifyReceipts(ctx); err != nil {
			return err
		}
	}
	if !fp.matches(j.file, receivedSHA) {
		if e := j.cp.Save(id, j.tmp, true); e != nil {
			return errors.Join(e, drive.ErrIntegrity)
		}
		return drive.ErrIntegrity
	}
	if err = j.unchanged(ctx); err != nil {
		return err
	}
	if err = j.tmp.commit(j.dir, j.fd, j.name, j.attrs); err != nil {
		return err
	}
	return j.cp.Clear()
}

// A strong ETag identifies a version but need not be a digest. If the API
// provides no checksum, recheck the on-disk data against each network receipt.
func (j *downloadJob) verifyReceipts(ctx context.Context) error {
	parts, err := j.cp.Parts()
	if err != nil {
		return err
	}
	n, err := countParts(j.file.Size, j.e.opt.Chunk)
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		start, size := span(i, j.file.Size, j.e.opt.Chunk)
		h := sha256.New()
		got, e := io.Copy(h, ctxReader{ctx, io.NewSectionReader(j.fd, start, size)})
		if e != nil {
			return e
		}
		p, ok := parts[i+1]
		if !ok || p.Length != size || got != size || p.Digest != sum(h) {
			return drive.ErrIntegrity
		}
	}
	return nil
}

func (j *downloadJob) create(id string) error {
	f, tmp, err := newStaging(j.dir, j.file.Size)
	if err != nil {
		return err
	}
	if err = j.cp.Save(id, tmp, true); err != nil {
		f.Close()
		_ = tmp.remove(j.dir)
		return err
	}
	j.fd, j.tmp = f, tmp
	return nil
}

func newStaging(dir *os.Root, size int64) (*os.File, staging, error) {
	var b [16]byte
	rand.Read(b[:])
	name := fmt.Sprintf("%s%x", tmpPrefix, b[:])
	f, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, staging{}, err
	}
	st, err := f.Stat()
	if err == nil {
		err = syncDir(dir)
	}
	if err != nil {
		f.Close()
		_ = dir.Remove(name)
		return nil, staging{}, err
	}
	stat := st.Sys().(*syscall.Stat_t)
	return f, staging{Name: name, Size: size, Device: uint64(stat.Dev), Inode: stat.Ino}, nil
}

func (tmp staging) commit(dir *os.Root, fd *os.File, name string, attrs Attributes) error {
	mode := os.FileMode(0600)
	if attrs.Executable {
		mode = 0700
	}
	if err := fd.Chmod(mode); err != nil {
		return err
	}
	if attrs.SHA256 != "" {
		at := time.Unix(0, attrs.Mtime)
		if err := dir.Chtimes(tmp.Name, at, at); err != nil {
			return err
		}
	}
	if err := fd.Sync(); err != nil {
		return err
	}
	if err := fd.Close(); err != nil {
		return err
	}
	if err := publish(dir, tmp, name); err != nil {
		return err
	}
	return nil
}

// RestoreEmpty publishes a manifest-proven empty file without depending on
// whether the provider accepts zero-byte uploads. No synthetic FID or remote
// response is involved. Use the same no-replace publish path as downloads.
func (e *Engine) RestoreEmpty(root *os.Root, rel string, attrs Attributes) error {
	if !safeRel(rel) {
		return drive.ErrUnsafe
	}
	if attrs.SHA256 != fmt.Sprintf("%x", sha256.Sum256(nil)) {
		return drive.ErrIntegrity
	}
	dir, err := e.Dir(root, path.Dir(rel))
	if err != nil {
		return err
	}
	defer dir.Close()
	name := path.Base(rel)
	st, err := dir.Lstat(name)
	if os.IsNotExist(err) {
		fd, tmp, createErr := newStaging(dir, 0)
		if createErr != nil {
			return createErr
		}
		defer fd.Close()
		if err = tmp.commit(dir, fd, name, attrs); err != nil {
			_ = tmp.remove(dir)
			return err
		}
		st, err = dir.Lstat(name)
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != 0 {
		return drive.ErrConflict
	}
	return e.remember(st, rel)
}

var errNoRange = errors.New("不支持 Range")

func byteRange(start, n int64) string { return fmt.Sprintf("bytes=%d-%d", start, start+n-1) }
func validRange(res *http.Response, start, n, total int64) bool {
	return res.StatusCode == 206 && res.Header.Get("Content-Range") == fmt.Sprintf("bytes %d-%d/%d", start, start+n-1, total) &&
		(res.ContentLength == -1 || res.ContentLength == n) && !strings.HasPrefix(strings.ToLower(res.Header.Get("Content-Type")), "multipart/")
}
func strongTag(s string) bool {
	if len(s) < 3 || s[0] != '"' || s[len(s)-1] != '"' {
		return false
	}
	for _, r := range s[1 : len(s)-1] {
		if r < '!' || r > '~' || r == '"' {
			return false
		}
	}
	return true
}

func (j *downloadJob) probe(ctx context.Context) (bool, error) {
	if j.e.opt.NoRange || j.file.Size <= j.e.opt.Chunk {
		return false, nil
	}
	supported := false
	err := j.e.retry(ctx, func() error {
		return j.e.dataAttempt(ctx, func(ctx context.Context, touch func()) error {
			res, err := j.open(ctx, byteRange(0, 1), "")
			if err != nil {
				return err
			}
			defer res.Body.Close()
			if res.StatusCode == 200 {
				return nil
			}
			if !validRange(res, 0, 1, j.file.Size) {
				return drive.ErrProtocol
			}
			if err = j.copy(ctx, res.Body, io.Discard, 1, touch); err != nil {
				return err
			}
			if tag := res.Header.Get("ETag"); strongTag(tag) {
				j.tag = tag
			}
			// Without a content digest or strong validator, different ranges
			// could refer to different versions. Prefer one complete response.
			supported = j.tag != "" || j.file.MD5 != "" || j.file.SHA1 != "" || j.attrs.SHA256 != ""
			return nil
		})
	})
	if !supported && err == nil {
		j.e.notice("服务端缺少可靠分段读取条件，将从头串行下载并校验")
	}
	return supported, err
}

func (j *downloadJob) ranges(ctx context.Context) error {
	parts, err := j.cp.Parts()
	if err != nil {
		return err
	}
	chunk := j.e.opt.Chunk
	n, err := countParts(j.file.Size, chunk)
	if err != nil {
		return err
	}
	if err = j.fd.Truncate(j.file.Size); err != nil {
		return err
	}
	return j.e.parallel(ctx, n, 0, func(ctx context.Context, i int) error {
		start, size := span(i, j.file.Size, chunk)
		if part, ok := parts[i+1]; ok && part.Length == size {
			h := sha256.New()
			got, err := io.Copy(h, ctxReader{ctx, io.NewSectionReader(j.fd, start, size)})
			if err != nil {
				return err
			}
			if got == size && sum(h) == part.Digest {
				j.m.done.Add(size)
				return nil
			}
		}
		return j.e.retry(ctx, func() error {
			return j.e.dataAttempt(ctx, func(sub context.Context, touch func()) error {
				res, err := j.open(sub, byteRange(start, size), j.tag)
				if err != nil {
					return err
				}
				defer res.Body.Close()
				if res.StatusCode == 200 {
					return errNoRange
				}
				if !validRange(res, start, size, j.file.Size) {
					return drive.ErrProtocol
				}
				if j.tag != "" && j.tag != res.Header.Get("ETag") {
					return drive.ErrChanged
				}
				h := sha256.New()
				dst := io.MultiWriter(io.NewOffsetWriter(j.fd, start), h)
				if err = j.copy(sub, res.Body, dst, size, touch); err != nil {
					return err
				}
				// Commit order is deliberate: data fsync must precede the
				// SQLite receipt. Even committed ranges are rehashed on resume.
				if err = j.fd.Sync(); err != nil {
					return err
				}
				if err = j.cp.Mark(state.Part{Num: i + 1, Length: size, Digest: sum(h)}); err != nil {
					return err
				}
				j.m.done.Add(size)
				return nil
			})
		})
	})
}
