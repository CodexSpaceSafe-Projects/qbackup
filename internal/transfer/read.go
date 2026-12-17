package transfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"qbackup/internal/drive"
)

// A single signed URL is shared among workers. Expiration only invalidates
// the generation that saw the denial; peers reuse the newly resolved URL.
type reader struct {
	e       *Engine
	file    drive.Entry
	m       *meter
	mu      sync.Mutex
	link    drive.Link
	have    bool
	version int
}

func sameVersion(a, b drive.Entry) bool {
	return !a.Dir && !b.Dir && a.ID == b.ID && a.Size == b.Size && a.Parent == b.Parent && a.Name == b.Name &&
		a.MD5 == b.MD5 && a.SHA1 == b.SHA1 && a.Updated == b.Updated
}
func (r *reader) unchanged(ctx context.Context) error {
	cur, err := r.e.Client.Info(ctx, r.file.ID)
	if err != nil {
		return err
	}
	if !sameVersion(r.file, cur) {
		return drive.ErrChanged
	}
	return nil
}
func (r *reader) address(ctx context.Context) (drive.Link, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.have {
		if r.version != 0 {
			if err := r.unchanged(ctx); err != nil {
				return drive.Link{}, 0, err
			}
		}
		link, err := r.e.Client.DownloadLink(ctx, r.file)
		if err != nil {
			return drive.Link{}, 0, err
		}
		r.link = link
		r.have = true
		r.version++
	}
	return r.link, r.version, nil
}

func (r *reader) open(ctx context.Context, span, etag string) (*http.Response, error) {
	for i := 0; i < 2; i++ {
		link, version, err := r.address(ctx)
		if err != nil {
			return nil, err
		}
		res, err := r.e.Client.Open(ctx, link, span, etag)
		if !errors.Is(err, drive.ErrExpired) {
			return res, err
		}
		r.mu.Lock()
		if version == r.version && r.have {
			r.have = false
			if i == 1 {
				if _, err = r.e.Client.Refresh(ctx); err != nil {
					r.mu.Unlock()
					return nil, err
				}
			}
		}
		r.mu.Unlock()
	}
	return nil, drive.ErrExpired
}

type remoteReader struct{ io.Reader }

func (r remoteReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if err != nil && err != io.EOF {
		return n, drive.ErrRetry
	}
	return n, err
}

func (r *reader) copy(ctx context.Context, body io.Reader, w io.Writer, size int64, touch func()) error {
	in := &limited{ctx: ctx, src: remoteReader{body}, lim: &r.e.pace, m: r.m, onRead: touch}
	n, err := io.Copy(w, io.LimitReader(in, size))
	if err != nil {
		return err
	}
	if n != size {
		return drive.ErrRetry
	}
	var extra [1]byte
	nn, err := in.Read(extra[:])
	if nn != 0 {
		return drive.ErrIntegrity
	}
	if err != io.EOF {
		return drive.ErrRetry
	}
	return nil
}

func (f Fingerprint) matches(file drive.Entry, want string) bool {
	return !file.Dir && file.Size == f.Size && (want == "" || f.SHA256 == want) &&
		(file.MD5 == "" || strings.EqualFold(file.MD5, f.MD5)) &&
		(file.SHA1 == "" || strings.EqualFold(file.SHA1, f.SHA1))
}

func (r *reader) full(ctx context.Context, w io.Writer, want string, touch func()) (Fingerprint, error) {
	var fp Fingerprint
	res, err := r.open(ctx, "", "")
	if err != nil {
		return fp, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.ContentLength >= 0 && res.ContentLength != r.file.Size {
		return fp, drive.ErrProtocol
	}
	a, b, c := sha256.New(), md5.New(), sha1.New()
	if err = r.copy(ctx, res.Body, io.MultiWriter(w, a, b, c), r.file.Size, touch); err != nil {
		return fp, err
	}
	fp = Fingerprint{SHA256: sum(a), MD5: sum(b), SHA1: sum(c), Size: r.file.Size}
	if !fp.matches(r.file, want) {
		return fp, drive.ErrIntegrity
	}
	return fp, nil
}

func (e *Engine) Verify(ctx context.Context, f drive.Entry, want string) error {
	if f.Dir || !drive.ValidHash(want, 64) {
		return drive.ErrIntegrity
	}
	m := e.meter("校验", f.Name, f.Size)
	defer m.close()
	r := reader{e: e, file: f, m: m}
	err := e.retry(ctx, func() error {
		return e.dataAttempt(ctx, func(ctx context.Context, touch func()) error {
			_, err := r.full(ctx, io.Discard, want, touch)
			return err
		})
	})
	if err != nil {
		return err
	}
	m.done.Store(f.Size)
	return nil
}

// ReadSmall is deliberately bounded and only used for snapshot manifests.
func (e *Engine) ReadSmall(ctx context.Context, f drive.Entry, maxSize int64, want string) ([]byte, error) {
	if f.Dir || f.Size < 0 || f.Size > maxSize {
		return nil, fmt.Errorf("清单大小超过限制 %d", maxSize)
	}
	var b bytes.Buffer
	r := reader{e: e, file: f}
	err := e.retry(ctx, func() error {
		b.Reset()
		return e.dataAttempt(ctx, func(ctx context.Context, touch func()) error {
			_, err := r.full(ctx, &b, want, touch)
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
