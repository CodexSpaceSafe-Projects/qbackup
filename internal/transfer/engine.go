// Package transfer coordinates durable, bounded-memory file transfers.
// Operations on a single Engine are sequential; a file's parts run in parallel.
package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"qbackup/internal/drive"
	"qbackup/internal/state"
)

var (
	ErrSource    = errors.New("上传源文件发生变化，已停止使用原断点")
	ErrUncertain = errors.New("写入结果未确认，请核对云端后重试。若确认目标不存在，可使用 --restart 重建该文件的会话")
)

type Options struct {
	Workers  int
	Retries  int
	Chunk    int64
	Rate     int64
	Restart  bool
	NoRange  bool
	Progress func(Progress)
	Notice   func(string)
}

type Engine struct {
	DB      *state.DB
	Client  *drive.Client
	uid     string
	opt     Options
	pace    limiter
	targets map[localID]string
}

func New(db *state.DB, c *drive.Client, o Options) (*Engine, error) {
	if o.Workers == 0 {
		o.Workers = 4
	}
	if o.Chunk == 0 {
		o.Chunk = 8 << 20
	}
	if o.Workers < 1 || o.Workers > 32 || o.Retries < 0 || o.Retries > 12 || o.Rate < 0 || o.Rate > 1<<50 || o.Chunk < 64<<10 || o.Chunk > 1<<30 {
		return nil, errors.New("传输参数越界 (并发 1–32，重试 0–12，下载分片 64 KiB–1 GiB)")
	}
	uid := c.UID()
	if uid == "" {
		return nil, drive.ErrNoUID
	}
	return &Engine{DB: db, Client: c, uid: uid, opt: o, pace: limiter{rate: o.Rate}}, nil
}

func (e *Engine) notice(msg string) {
	if e.opt.Notice != nil {
		e.opt.Notice(msg)
	}
}

type Progress struct {
	Action                   string
	Name                     string
	Done, Total, Transferred int64
	Elapsed                  time.Duration
}

type meter struct {
	emit          func(Progress)
	start         time.Time
	action, name  string
	total         int64
	done, wire    atomic.Int64
	stop, stopped chan struct{}
}

func (e *Engine) meter(action, name string, total int64) *meter {
	m := &meter{emit: e.opt.Progress, start: time.Now(), action: action, name: name, total: total}
	if m.emit != nil {
		m.stop = make(chan struct{})
		m.stopped = make(chan struct{})
		go func() {
			defer close(m.stopped)
			tick := time.NewTicker(500 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-tick.C:
					m.print()
				case <-m.stop:
					m.print()
					return
				}
			}
		}()
	}
	return m
}
func (m *meter) print() {
	m.emit(Progress{m.action, m.name, m.done.Load(), m.total, m.wire.Load(), time.Since(m.start)})
}
func (m *meter) close() {
	if m.stop != nil {
		close(m.stop)
		<-m.stopped
	}
}

type limiter struct {
	mu   sync.Mutex
	rate int64
	next time.Time
}

func (l *limiter) wait(ctx context.Context, n int) error {
	if l.rate == 0 || n == 0 {
		return ctx.Err()
	}
	l.mu.Lock()
	start := time.Now()
	if start.Before(l.next) {
		start = l.next
	}
	l.next = start.Add(time.Duration(int64(n) * int64(time.Second) / l.rate))
	delay := time.Until(start)
	l.mu.Unlock()
	if delay <= 0 {
		return ctx.Err()
	}
	return drive.Wait(ctx, delay)
}

type limited struct {
	ctx    context.Context
	src    io.Reader
	lim    *limiter
	m      *meter
	onRead func()
}

func (r *limited) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	maxRead := min(len(p), 64<<10)
	if r.lim.rate > 0 {
		maxRead = min(maxRead, max(1, int(r.lim.rate/8)))
	}
	n, err := r.src.Read(p[:maxRead])
	if n > 0 {
		if r.onRead != nil {
			r.onRead()
		}
		if e := r.lim.wait(r.ctx, n); e != nil {
			return 0, e
		}
		if r.m != nil {
			r.m.wire.Add(int64(n))
		}
	}
	return n, err
}

// A slow, continuously moving transfer has no arbitrary total deadline.
func (e *Engine) dataAttempt(ctx context.Context, fn func(context.Context, func()) error) error {
	sub, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	const idle = 2 * time.Minute
	watch := time.AfterFunc(idle, func() { cancel(drive.ErrRetry) })
	defer watch.Stop()
	err := fn(sub, func() { watch.Reset(idle) })
	if errors.Is(context.Cause(sub), drive.ErrRetry) {
		return drive.ErrRetry
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (e *Engine) retry(ctx context.Context, fn func() error) error {
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if i >= e.opt.Retries || !errors.Is(err, drive.ErrRetry) && !errors.Is(err, drive.ErrExpired) {
			return err
		}
		if err = drive.Backoff(ctx, i); err != nil {
			return err
		}
	}
}

func (e *Engine) parallel(ctx context.Context, n, serverLimit int, fn func(context.Context, int) error) error {
	sub, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var index atomic.Int64
	var wg sync.WaitGroup
	workers := min(e.opt.Workers, n)
	if serverLimit > 0 {
		workers = min(workers, serverLimit)
	}
	for range workers {
		wg.Go(func() {
			for sub.Err() == nil {
				i := int(index.Add(1)) - 1
				if i >= n {
					return
				}
				if err := fn(sub, i); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	wg.Wait()
	return context.Cause(sub)
}

func countParts(size, chunk int64) (int, error) {
	if chunk <= 0 || size < 0 {
		return 0, drive.ErrProtocol
	}
	if size == 0 {
		return 1, nil
	}
	n := (size-1)/chunk + 1
	if n > math.MaxInt32 || n > 1_000_000 {
		return 0, fmt.Errorf("分片过多 (%d)，请增大下载分片", n)
	}
	return int(n), nil
}

func span(i int, size, chunk int64) (int64, int64) {
	start := int64(i) * chunk
	return start, min(size-start, chunk)
}
