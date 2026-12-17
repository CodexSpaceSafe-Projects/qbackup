package transfer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync"
	"time"

	"qbackup/internal/drive"
	"qbackup/internal/state"
)

type uploadState struct {
	Phase  string
	Upload drive.Upload
}

type uploadJob struct {
	e                *Engine
	s                *Source
	name, parent, id string
	cp               state.Checkpoint
	rec              uploadState
	m                *meter
}

func (j *uploadJob) stage(phase string, reset bool) error {
	j.rec.Phase = phase
	return j.cp.Save(j.id, j.rec, reset)
}

// Upload requires an exact, unambiguous lookup from the target directory.
// Passing nil means the caller just enumerated it and the name was absent.
// No existing object is replaced or deleted.
func (e *Engine) Upload(ctx context.Context, s *Source, parent, name string, known *drive.Entry) (drive.Entry, error) {
	if !drive.NameOK(name) || !drive.ValidID(parent) {
		return drive.Entry{}, drive.ErrUnsafe
	}
	if err := s.check(); err != nil {
		return drive.Entry{}, err
	}
	j := &uploadJob{e: e, s: s, parent: parent, name: name, id: s.identity(),
		cp: e.DB.Checkpoint(e.uid, state.Hash("upload", parent, name))}
	previous, err := j.cp.Load(&j.rec)
	if err != nil {
		return drive.Entry{}, err
	}
	if known != nil {
		if known.Dir || known.Name != name || known.Parent != parent || known.Size != s.Size {
			return drive.Entry{}, drive.ErrConflict
		}
		if previous == j.id && j.rec.Upload.FID != "" && known.ID != j.rec.Upload.FID {
			return drive.Entry{}, drive.ErrConflict
		}
		j.rec.Upload.FID = known.ID
		return j.confirm(ctx)
	}
	if previous != "" && (previous != j.id || e.opt.Restart) {
		if previous != j.id {
			e.notice("源文件身份或指纹变化，旧上传断点已作废")
		}
		if err = j.cp.Clear(); err != nil {
			return drive.Entry{}, err
		}
		j.rec = uploadState{}
	}
	j.m = e.meter("上传", name, s.Size)
	defer j.m.close()
	for attempt := 0; ; attempt++ {
		f, err := j.run(ctx)
		if !errors.Is(err, drive.ErrNoUpload) || attempt > 0 || j.rec.Phase != "parts" {
			return f, err
		}
		// No merge was ever attempted. Check for an already materialized
		// object before creating a new session for an expired upload.
		found, e2 := e.Client.Find(ctx, parent, name)
		if e2 == nil {
			if j.rec.Upload.FID != "" && j.rec.Upload.FID != found.ID {
				return drive.Entry{}, drive.ErrConflict
			}
			j.rec.Upload.FID = found.ID
			return j.confirm(ctx)
		}
		if !errors.Is(e2, drive.ErrMissing) {
			return drive.Entry{}, e2
		}
		if err = s.verify(ctx); err != nil {
			return drive.Entry{}, err
		}
		e.notice("原上传会话已过期，目标不存在，将重新发起上传")
		j.rec = uploadState{}
		j.m.done.Store(0)
	}
}

func (j *uploadJob) run(ctx context.Context) (drive.Entry, error) {
	client := j.e.Client
	u := &j.rec.Upload
	var zero drive.Entry
	// Ambiguous mutations are resolved by exact FID and byte read-back, not
	// by guessing that the service did or did not see the last request.
	switch j.rec.Phase {
	case "pre-sent", "hash-sent", "finish-sent":
		f, err := j.confirm(ctx)
		if errors.Is(err, drive.ErrMissing) {
			return zero, ErrUncertain
		}
		return f, err
	case "merge-sent":
		if u.FID != "" {
			if _, err := client.Info(ctx, u.FID); err == nil {
				return j.confirm(ctx)
			} else if !errors.Is(err, drive.ErrMissing) {
				return zero, err
			}
		}
		// An active upload ID with a matching parts list allows a safe
		// resubmission. An unknown outcome is never treated as success.
		if err := j.sendParts(ctx, true, true); err != nil {
			if errors.Is(err, drive.ErrNoUpload) || errors.Is(err, drive.ErrNoList) {
				return zero, ErrUncertain
			}
			return zero, err
		}
	case "", "prepared":
		var err error
		if j.rec.Phase == "" {
			if err = j.stage("pre-sent", true); err != nil {
				return zero, err
			}
			*u, err = client.Begin(ctx, j.parent, j.name, j.s.Size, j.s.Mtime/1e6)
			if err != nil {
				if errors.Is(err, drive.ErrRejected) {
					return zero, errors.Join(err, j.cp.Clear())
				}
				return zero, err
			}
		}
		if !u.Instant {
			if err = j.s.check(); err != nil {
				return zero, err
			}
			if err = j.stage("hash-sent", false); err != nil {
				return zero, err
			}
			if err = client.UpdateHash(ctx, u, j.s.MD5, j.s.SHA1); err != nil {
				if errors.Is(err, drive.ErrRejected) {
					return zero, errors.Join(err, j.stage("prepared", false))
				}
				return zero, err
			}
		}
		if u.Instant {
			if err = j.stage("accepted", false); err != nil {
				return zero, err
			}
		} else {
			if err = j.stage("parts", false); err != nil {
				return zero, err
			}
			if err = j.sendParts(ctx, false, false); err != nil {
				return zero, err
			}
		}
	case "parts":
		if err := j.sendParts(ctx, true, false); err != nil {
			return zero, err
		}
	case "merged", "waiting", "accepted":
	default:
		return zero, errors.New("未知的上传断点阶段")
	}
	if j.rec.Phase == "merged" {
		if err := j.s.verify(ctx); err != nil {
			return zero, err
		}
		if err := j.stage("finish-sent", false); err != nil {
			return zero, err
		}
		if err := client.Finish(ctx, u); err != nil {
			if errors.Is(err, drive.ErrRejected) {
				return zero, errors.Join(err, j.stage("merged", false))
			}
			return zero, err
		}
		next := "accepted"
		if u.Waiting != "" {
			next = "waiting"
		}
		if err := j.stage(next, false); err != nil {
			return zero, err
		}
	}
	if j.rec.Phase == "waiting" {
		if err := client.Await(ctx, u); err != nil {
			return zero, err
		}
		if err := j.stage("accepted", false); err != nil {
			return zero, err
		}
	}
	j.m.done.Store(j.s.Size)
	return j.confirm(ctx)
}

func (j *uploadJob) confirm(ctx context.Context) (drive.Entry, error) {
	var f drive.Entry
	var err error
	c := j.e.Client
	for i := 0; ; i++ {
		if id := j.rec.Upload.FID; id != "" {
			f, err = c.Info(ctx, id)
		} else {
			f, err = c.Find(ctx, j.parent, j.name)
		}
		if !errors.Is(err, drive.ErrMissing) || i >= 5 {
			break
		}
		if err = drive.Wait(ctx, 500*time.Millisecond); err != nil {
			return drive.Entry{}, err
		}
	}
	if err != nil {
		return drive.Entry{}, err
	}
	if f.Parent != j.parent || f.Name != j.name || !j.s.matches(f, "") {
		return drive.Entry{}, drive.ErrConflict
	}
	// Even instant uploads and deduplicated objects are read back before a
	// new SHA-256 receipt is trusted. A name or a reported size is not proof.
	if err = j.e.Verify(ctx, f, j.s.SHA256); err != nil {
		return drive.Entry{}, err
	}
	if err = j.s.verify(ctx); err != nil {
		return drive.Entry{}, err
	}
	if err = j.cp.Clear(); err != nil {
		return drive.Entry{}, err
	}
	return f, nil
}

func (j *uploadJob) sendParts(ctx context.Context, resuming, requireList bool) error {
	u := j.rec.Upload
	pieces, err := j.s.pieces(ctx, u.PartSize)
	if err != nil {
		return err
	}
	tags := make([]string, len(pieces))
	if resuming {
		recs, e := j.cp.Parts()
		if e != nil {
			return e
		}
		var seen map[int]drive.Receipt
		e = j.e.retry(ctx, func() error {
			return j.e.dataAttempt(ctx, func(ctx context.Context, _ func()) error {
				var err error
				seen, err = j.e.Client.ListParts(ctx, u)
				return err
			})
		})
		if errors.Is(e, drive.ErrNoList) && !requireList {
			// OSS PUT with an identical upload ID and part number replaces
			// only that part. Replay bytes instead of trusting stale receipts.
			j.e.notice("云端不允许枚举分片，将在原会话重发全部分片，不盲信本地 ETag")
		} else if e != nil {
			return e
		}
		for num, r := range seen {
			if num <= 0 || num > len(pieces) {
				return drive.ErrIntegrity
			}
			p := pieces[num-1]
			if r.Size != p.n || !strings.EqualFold(r.Tag, p.md5) {
				return drive.ErrIntegrity
			}
			if prior, ok := recs[num]; ok {
				if prior.Length != p.n || !strings.EqualFold(prior.Digest, r.Tag) {
					return drive.ErrIntegrity
				}
			} else if e = j.cp.Mark(state.Part{Num: num, Length: p.n, Digest: r.Tag}); e != nil {
				return e
			}
			tags[num-1] = r.Tag
			j.m.done.Add(p.n)
		}
	}
	err = j.e.parallel(ctx, len(pieces), u.PartThreads, func(ctx context.Context, i int) error {
		if tags[i] != "" {
			return nil
		}
		p := pieces[i]
		return j.e.retry(ctx, func() error {
			if e := j.s.check(); e != nil {
				return e
			}
			var tag string
			e := j.e.dataAttempt(ctx, func(sub context.Context, touch func()) error {
				in := &limited{ctx: sub, src: io.NewSectionReader(j.s.f, p.start, p.n), lim: &j.e.pace, m: j.m, onRead: touch}
				body := &hashedBody{src: in, h: sha256.New()}
				got, err := j.e.Client.Put(sub, u, i+1, p.prefix, body, p.n)
				if err != nil {
					return err
				}
				if !body.matches(p) {
					return ErrSource
				}
				if !strings.EqualFold(p.md5, got) {
					return fmt.Errorf("第 %d 片 ETag: %w", i+1, drive.ErrIntegrity)
				}
				tag = got
				return nil
			})
			if e != nil {
				return e
			}
			if e = j.s.check(); e != nil {
				return e
			}
			if e = j.cp.Mark(state.Part{Num: i + 1, Length: p.n, Digest: tag}); e != nil {
				return e
			}
			tags[i] = tag
			j.m.done.Add(p.n)
			return nil
		})
	})
	if err != nil {
		return err
	}
	if err = j.s.verify(ctx); err != nil {
		return err
	}
	if err = j.stage("merge-sent", false); err != nil {
		return err
	}
	merge, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err = j.e.Client.Merge(merge, u, tags); err != nil {
		if errors.Is(err, drive.ErrRejected) {
			return errors.Join(err, j.stage("parts", false))
		}
		return err
	}
	return j.stage("merged", false)
}

type hashedBody struct {
	mu  sync.Mutex
	src io.Reader
	h   hash.Hash
	n   int64
}

func (r *hashedBody) Read(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, err := r.src.Read(b)
	r.h.Write(b[:n])
	r.n += int64(n)
	return n, err
}
func (r *hashedBody) matches(p piece) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n == p.n && sum(r.h) == p.sha
}
