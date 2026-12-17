package transfer

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"os"
	"strconv"
	"syscall"

	"qbackup/internal/drive"
	"qbackup/internal/state"
)

// SHA-256 is the backup identity. MD5 and SHA-1 exist only for the cloud's
// legacy deduplication, storage ETag, and upload context protocols.
type Fingerprint struct {
	SHA256, MD5, SHA1 string
	Size, Mtime       int64
	Device, Inode     uint64
}

func (f Fingerprint) identity() string {
	b, _ := json.Marshal(f)
	return state.Hash(string(b))
}

type Source struct {
	Fingerprint
	root *os.Root
	path string
	f    *os.File
	info os.FileInfo
}

func OpenSource(ctx context.Context, root *os.Root, name string) (*Source, error) {
	meta, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !meta.Mode().IsRegular() {
		return nil, drive.ErrUnsafe
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	s := &Source{root: root, path: name, f: f, info: meta}
	if err = s.check(); err != nil {
		f.Close()
		return nil, err
	}
	fp, err := hashReader(ctx, io.NewSectionReader(f, 0, meta.Size()))
	if err != nil {
		f.Close()
		return nil, err
	}
	if fp.Size != meta.Size() {
		f.Close()
		return nil, ErrSource
	}
	fp.Mtime = meta.ModTime().UnixNano()
	st := meta.Sys().(*syscall.Stat_t)
	fp.Inode = st.Ino
	fp.Device = uint64(st.Dev)
	s.Fingerprint = fp
	if err = s.check(); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

func (s *Source) Close() error { return s.f.Close() }

func (s *Source) check() error {
	cur, err := s.root.Lstat(s.path)
	if err != nil {
		return ErrSource
	}
	fd, err := s.f.Stat()
	if err != nil {
		return err
	}
	for _, st := range []os.FileInfo{cur, fd} {
		if !st.Mode().IsRegular() || !os.SameFile(s.info, st) || st.Size() != s.info.Size() || !st.ModTime().Equal(s.info.ModTime()) {
			return ErrSource
		}
	}
	return nil
}

func (s *Source) verify(ctx context.Context) error {
	if err := s.check(); err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(h, ctxReader{ctx, io.NewSectionReader(s.f, 0, s.Size)})
	if err != nil {
		return err
	}
	if n != s.Size || sum(h) != s.SHA256 {
		return ErrSource
	}
	return s.check()
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func sum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

func hashReader(ctx context.Context, r io.Reader) (Fingerprint, error) {
	a, b, c := sha256.New(), md5.New(), sha1.New()
	n, err := io.Copy(io.MultiWriter(a, b, c), ctxReader{ctx, r})
	if err != nil {
		return Fingerprint{}, err
	}
	return Fingerprint{SHA256: sum(a), MD5: sum(b), SHA1: sum(c), Size: n}, nil
}

// The storage service wants the unpadded SHA-1 chaining state just before
// each part. Verify the standard library's serialized layout before reading
// it. No unsafe pointers or guessed partial blocks.
func prefixState(h hash.Hash, offset int64) (string, error) {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return "", errors.New("SHA-1 不支持导出分片状态")
	}
	b, err := m.MarshalBinary()
	if err != nil {
		return "", err
	}
	if offset%64 != 0 || len(b) != 96 || string(b[:4]) != "sha\x01" || binary.BigEndian.Uint64(b[88:]) != uint64(offset) {
		return "", errors.New("SHA-1 序列化格式或分片边界不受支持")
	}
	bits := uint64(offset) * 8
	dec := func(v uint32) string { return strconv.FormatUint(uint64(v), 10) }
	row := map[string]string{"hash_type": "sha1", "Nl": dec(uint32(bits)), "Nh": dec(uint32(bits >> 32)), "data": "", "num": "0"}
	for i := 0; i < 5; i++ {
		row["h"+strconv.Itoa(i)] = dec(binary.BigEndian.Uint32(b[4+i*4:]))
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

type piece struct {
	start, n         int64
	prefix, md5, sha string
}

// A serial pass prepares hash states; bounded workers can then send any part
// in any order directly from the source FD without buffering a full part.
func (s *Source) pieces(ctx context.Context, size int64) ([]piece, error) {
	n, err := countParts(s.Size, size)
	if err != nil {
		return nil, err
	}
	if n > 10000 {
		return nil, drive.ErrProtocol
	}
	items := make([]piece, n)
	h, total := sha1.New(), sha256.New()
	buf := make([]byte, 128<<10)
	for i := range items {
		p := &items[i]
		p.start, p.n = span(i, s.Size, size)
		if i > 0 {
			if p.prefix, err = prefixState(h, p.start); err != nil {
				return nil, err
			}
		}
		m, d := md5.New(), sha256.New()
		r := io.NewSectionReader(s.f, p.start, p.n)
		got, err := io.CopyBuffer(io.MultiWriter(m, d, h, total), ctxReader{ctx, r}, buf)
		if err != nil {
			return nil, err
		}
		if got != p.n {
			return nil, ErrSource
		}
		p.md5, p.sha = sum(m), sum(d)
	}
	if sum(total) != s.SHA256 || sum(h) != s.SHA1 {
		return nil, ErrSource
	}
	return items, s.check()
}
