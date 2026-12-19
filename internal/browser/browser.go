// Package browser uses only a qbackup-owned profile. Chromium's debugging
// pipe is inherited by the child (fd 3/4); no TCP listener is created.
package browser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"qbackup/internal/drive"
	"qbackup/internal/state"
)

const (
	page     = "https://pan.quark.cn/list"
	driveURL = "https://drive-pc.quark.cn/1/clouddrive/member"
)

var errChrome = errors.New("无法与独立 Chrome/Chromium 通信，请确认浏览器可启动，且没有占用该账号配置目录")

type Config struct {
	Home, Alias, Executable string
	Headless                bool
	Timeout                 time.Duration
	Notify                  func(string)
}

func find(path string) (string, error) {
	if path != "" {
		if !filepath.IsAbs(path) {
			return "", errors.New("浏览器路径必须是绝对路径")
		}
		return exec.LookPath(path)
	}
	for _, p := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"} {
		if f, e := exec.LookPath(p); e == nil {
			return f, nil
		}
	}
	return "", errors.New("未找到 Chrome 或 Chromium，请安装浏览器或使用 login 扫码")
}

type proc struct {
	cmd  *exec.Cmd
	w, r *os.File
	in   *bufio.Reader
	done chan struct{}
	seq  int
}

func start(exe, dir string, headless bool) (*proc, error) {
	if err := state.PrivateDir(dir); err != nil {
		return nil, err
	}
	read, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer read.Close()
	r, write, err := os.Pipe()
	if err != nil {
		w.Close()
		return nil, err
	}
	defer write.Close()
	args := []string{"--user-data-dir=" + dir, "--remote-debugging-pipe", "--no-first-run", "--no-default-browser-check", "--disable-sync", "--disable-extensions", "--disable-background-networking"}
	if headless {
		args = append(args, "--headless=new")
	}
	args = append(args, "about:blank")
	cmd := exec.Command(exe, args...)
	cmd.ExtraFiles = []*os.File{read, write}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err = cmd.Start(); err != nil {
		w.Close()
		r.Close()
		return nil, errChrome
	}
	p := &proc{cmd: cmd, r: r, w: w, in: bufio.NewReaderSize(r, 64<<10), done: make(chan struct{})}
	go func() { cmd.Wait(); close(p.done) }()
	return p, nil
}

func (p *proc) close() {
	// Give Chrome a chance to flush its profile. On timeout only terminate
	// our own process group, never an existing user browser.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.call(ctx, "", "Browser.close", nil, nil)
	p.w.Close()
	p.r.Close()
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
	}
}

func (p *proc) call(ctx context.Context, session, method string, params any, out any) error {
	p.seq++
	req := map[string]any{"id": p.seq, "method": method}
	if session != "" {
		req["sessionId"] = session
	}
	if params != nil {
		req["params"] = params
	}
	b, err := json.Marshal(req)
	if err != nil {
		return errChrome
	}
	deadline := time.Now().Add(12 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	p.w.SetWriteDeadline(deadline)
	p.r.SetReadDeadline(deadline)
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { p.w.SetWriteDeadline(time.Now()); p.r.SetReadDeadline(time.Now()); close(stopped) })
	defer func() {
		if !stop() {
			<-stopped
		}
	}()
	if _, err = p.w.Write(append(b, 0)); err != nil {
		return errChrome
	}
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		var msg []byte
		for {
			chunk, e := p.in.ReadSlice(0)
			if len(msg)+len(chunk) > 8<<20 {
				return errChrome
			}
			msg = append(msg, chunk...)
			if e == bufio.ErrBufferFull {
				continue
			}
			if e != nil {
				return errChrome
			}
			break
		}
		var resp struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(msg[:len(msg)-1], &resp) != nil {
			return errChrome
		}
		if resp.ID != p.seq {
			continue
		}
		if len(resp.Error) > 0 {
			return errChrome
		}
		if out != nil && json.Unmarshal(resp.Result, out) != nil {
			return errChrome
		}
		return nil
	}
}

func (p *proc) target(ctx context.Context) (string, error) {
	var t struct {
		ID string `json:"targetId"`
	}
	var s struct {
		ID string `json:"sessionId"`
	}
	if err := p.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &t); err != nil {
		return "", err
	}
	if err := p.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": t.ID, "flatten": true}, &s); err != nil {
		return "", err
	}
	if s.ID == "" {
		return "", errChrome
	}
	return s.ID, nil
}

func (p *proc) cookies(ctx context.Context, session string) ([]drive.Cookie, error) {
	var r struct {
		Cookies []struct {
			Name, Value, Domain, Path string
			Expires                   float64
			Secure, HTTPOnly          bool
		}
	}
	urls := []string{page, "https://pan.quark.cn/desktop/account/userinfo", "https://pan.quark.cn/account/info", driveURL}
	err := p.call(ctx, session, "Network.getCookies", map[string]any{"urls": urls}, &r)
	if err != nil {
		return nil, err
	}
	var values []drive.Cookie
	for _, v := range r.Cookies {
		d := strings.TrimPrefix(v.Domain, ".")
		if d != "pan.quark.cn" && d != "drive-pc.quark.cn" && d != "quark.cn" {
			continue
		}
		values = append(values, drive.Cookie{Name: v.Name, Value: v.Value, Path: v.Path, Domain: d, Secure: v.Secure,
			HTTPOnly: v.HTTPOnly, HostOnly: d == v.Domain, Expires: max(0, int64(v.Expires))})
	}
	return values, nil
}

func (p *proc) seed(ctx context.Context, session string, values []drive.Cookie) error {
	var list []map[string]any
	for _, v := range values {
		if v.Domain != "pan.quark.cn" && v.Domain != "drive-pc.quark.cn" && v.Domain != "quark.cn" {
			continue
		}
		c := map[string]any{"name": v.Name, "value": v.Value, "path": v.Path, "secure": v.Secure, "httpOnly": v.HTTPOnly}
		if v.HostOnly {
			c["url"] = "https://" + v.Domain + "/"
		} else {
			c["domain"] = "." + v.Domain
		}
		if v.Expires > 0 {
			c["expires"] = v.Expires
		}
		list = append(list, c)
	}
	if len(list) == 0 {
		return nil
	}
	return p.call(ctx, session, "Network.setCookies", map[string]any{"cookies": list}, nil)
}

func (c Config) Login(ctx context.Context, initial []drive.Cookie, verify drive.VerifySession) (result error) {
	// A missing or unavailable browser requires manual authentication.
	// Preserve the distinction from a real UID conflict or network failure.
	defer func() {
		if errors.Is(result, errChrome) || errors.Is(result, context.DeadlineExceeded) && !errors.Is(result, drive.ErrNoUID) {
			result = errors.Join(drive.ErrAuth, result)
		}
	}()
	if !state.ValidAlias(c.Alias) {
		return errors.New("无效账号别名")
	}
	exe, err := find(c.Executable)
	if err != nil {
		return errors.Join(drive.ErrAuth, errors.New("找不到可执行的 Chrome 或 Chromium，请检查路径或改用终端扫码"))
	}
	headless := c.Headless || (runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "")
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	if headless {
		timeout = min(timeout, 20*time.Second)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base := filepath.Join(c.Home, "profiles")
	if err = state.PrivateDir(base); err != nil {
		return err
	}
	p, err := start(exe, filepath.Join(base, state.Hash(c.Alias)), headless)
	if err != nil {
		return err
	}
	defer p.close()
	session, err := p.target(ctx)
	if err != nil {
		return err
	}
	existing, err := p.cookies(ctx, session)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		if err = p.seed(ctx, session, initial); err != nil {
			return err
		}
	}
	if err = p.call(ctx, session, "Page.navigate", map[string]any{"url": page}, nil); err != nil {
		return err
	}
	return c.waitForLogin(ctx, func() ([]drive.Cookie, error) { return p.cookies(ctx, session) }, verify)
}

func (c Config) waitForLogin(ctx context.Context, cookies func() ([]drive.Cookie, error), verify drive.VerifySession) error {
	var last []byte
	// Keep the verifier's sanitized UID diagnostic only for the current session.
	timeoutErr := drive.ErrAuth
	for i := 0; ; i++ {
		if err := drive.Wait(ctx, 1500*time.Millisecond); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return timeoutErr
			}
			return err
		}
		cs, e := cookies()
		if e != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return timeoutErr
			}
			return e
		}
		b, _ := json.Marshal(cs)
		if len(cs) == 0 {
			last = nil
			timeoutErr = drive.ErrAuth
		} else if i%8 == 0 || !bytes.Equal(b, last) {
			last = b
			e = verify(ctx, cs)
			switch {
			case e == nil:
				return nil
			case errors.Is(e, drive.ErrAuth):
				timeoutErr = drive.ErrAuth
			case errors.Is(e, drive.ErrNoUID):
				timeoutErr = e
			default:
				return e
			}
		}
		if i == 2 && c.Notify != nil {
			c.Notify("auth_required")
		}
	}
}
