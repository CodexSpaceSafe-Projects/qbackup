// Package drive implements the unofficial Quark web/PC protocols. It never
// returns a server-provided message, cookie, upload ticket or URL in an error.
package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"qbackup/internal/state"
)

const (
	origin    = "https://pan.quark.cn"
	api       = "https://drive-pc.quark.cn/1/clouddrive/"
	sso       = "https://uop.quark.cn/cas/ajax/"
	ua        = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	desktopUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) quark-cloud-drive/2.5.56 Chrome/100.0.4896.160 Electron/18.3.5.12-a038f7b798 Safari/537.36 Channel/pckk_other_ch"
)

var (
	// ErrRejected marks a request known not to have performed a write.
	// Never infer this from a bare timeout or a lost response.
	ErrRejected  = errors.New("写请求未发出或被明确拒绝")
	errDial      = errors.New("连接建立失败")
	ErrAuth      = errors.New("登录状态无效，需要扫码或在独立浏览器中完成验证")
	ErrNoUID     = errors.New("服务端未提供可核对的真实 UID，已停止")
	ErrProtocol  = errors.New("夸克响应格式或状态不符合已知协议")
	ErrQuota     = errors.New("云端容量不足")
	ErrMissing   = errors.New("远程文件或目录不存在")
	ErrRetry     = errors.New("暂时性网络或服务异常")
	ErrExpired   = errors.New("传输链接已过期或被拒绝")
	ErrNoUpload  = errors.New("服务端上传会话已不存在")
	ErrNoList    = errors.New("服务端不允许查询已上传分片")
	ErrChanged   = errors.New("远程文件版本发生变化")
	ErrUnsafe    = errors.New("不安全的路径或传输地址")
	ErrIntegrity = errors.New("文件内容完整性校验失败")
)

// The browser supplies its own login deadline for the HTTP identity checks.
type VerifySession func(context.Context, []Cookie) error
type Browser func(context.Context, []Cookie, VerifySession) error

type Options struct {
	UID         string
	Credentials []byte
	Save        func(uid string, credentials []byte) error
	Browser     Browser
	Notify      func(event string)
	Retries     int
	Transport   http.RoundTripper
}

type Client struct {
	// Serialize short control-plane calls. Cookie rotation and reauth are
	// ordered; storage PUT/GET bodies are never transferred with mu held.
	mu      sync.Mutex
	http    *http.Client
	uid     string
	jar     *jar
	save    func(string, []byte) error
	browser Browser
	notify  func(string)
	retries int
	checked bool
	blocked error
}

func New(o Options) (*Client, error) {
	var cookies []Cookie
	if len(o.Credentials) > 0 && json.Unmarshal(o.Credentials, &cookies) != nil {
		return nil, state.ErrSecret
	}
	tr := o.Transport
	if tr == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = 45 * time.Second
		t.TLSHandshakeTimeout = 15 * time.Second
		t.MaxIdleConnsPerHost = 16
		tr = t
	}
	return &Client{http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		jar: newJar(cookies), uid: o.UID, save: o.Save, browser: o.Browser, notify: o.Notify, retries: o.Retries}, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) UID() string { c.mu.Lock(); defer c.mu.Unlock(); return c.uid }

func Wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func Backoff(ctx context.Context, attempt int) error {
	d := (250 * time.Millisecond) << min(attempt, 6)
	return Wait(ctx, d+time.Duration(rand.Int64N(int64(d/3))))
}

// scalar preserves numeric identifiers larger than 2^53 without rounding.
type scalar string

func (s *scalar) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var v string
		if e := json.Unmarshal(b, &v); e != nil {
			return e
		}
		*s = scalar(v)
		return nil
	}
	if _, e := strconv.ParseInt(string(b), 10, 64); e != nil {
		if _, e = strconv.ParseUint(string(b), 10, 64); e != nil {
			return ErrProtocol
		}
	}
	*s = scalar(b)
	return nil
}

type envelope struct {
	UID     scalar          `json:"uid"`
	UserID  scalar          `json:"user_id"`
	Status  scalar          `json:"status"`
	Code    scalar          `json:"code"`
	Success *bool           `json:"success"`
	Data    json.RawMessage `json:"data"`
	Message string          `json:"message"`
	Msg     string          `json:"msg"`
	Meta    struct {
		Total       *int  `json:"_total"`
		PartSize    int64 `json:"part_size"`
		PartThreads int   `json:"part_thread"`
	} `json:"metadata"`
}

func statusError(httpCode int, r envelope) error {
	m := strings.ToLower(r.Message + " " + r.Msg)
	switch {
	case httpCode == 401 || r.Status == "401" || r.Code == "31001" || r.Code == "31004" || r.Code == "NO_AUTH" || r.Code == "AUTH_ERROR" || r.Code == "AUTH_ERROR:50051" || r.Code == "AUTH_ERROR:50052" || r.Code == "20001" || strings.Contains(m, "未登录") || strings.Contains(m, "登录已失效"):
		return ErrAuth
	case r.Code == "23006" || httpCode == 507 || r.Status == "507" || strings.Contains(m, "容量不足") || strings.Contains(m, "空间不足") || strings.Contains(m, "capacity") || strings.Contains(m, "quota exceeded") || strings.Contains(m, "not enough space"):
		return ErrQuota
	case r.Code == "23008" || r.Code == "23015" || httpCode == 404 || r.Status == "404" || strings.Contains(m, "文件不存在"):
		return ErrMissing
	case r.Code == "23018" || httpCode == 408 || httpCode == 429 || httpCode >= 500 || r.Status == "429" || r.Status == "503":
		return fmt.Errorf("%w (HTTP %d)", ErrRetry, httpCode)
	case httpCode < 200 || httpCode >= 300:
		return fmt.Errorf("夸克拒绝请求 (HTTP %d)", httpCode)
	}
	return nil
}

func (r envelope) data(v any) error {
	if len(r.Data) == 0 || string(r.Data) == "null" || json.Unmarshal(r.Data, v) != nil {
		return ErrProtocol
	}
	return nil
}

// Raw requests are only constructed from fixed endpoint constants. Parsing
// never includes untrusted response text or query parameters in diagnostics.
func (c *Client) raw(ctx context.Context, j *jar, endpoint string, q url.Values, body any, agent string, retry bool) (envelope, error) {
	var out envelope
	method := http.MethodGet
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return out, ErrProtocol
		}
		method = http.MethodPost
	}
	if len(q) != 0 {
		endpoint += "?" + q.Encode()
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		resp, err := c.exchange(ctx, j, method, endpoint, payload, agent)
		if (!retry && !errors.Is(err, errDial)) || !errors.Is(err, ErrRetry) || attempt >= c.retries {
			return resp, err
		}
		if err = Backoff(ctx, attempt); err != nil {
			return out, err
		}
	}
}
func (c *Client) exchange(ctx context.Context, j *jar, method, endpoint string, payload []byte, agent string) (envelope, error) {
	var out envelope
	sub, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(sub, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return out, ErrProtocol
	}
	req.Header.Set("User-Agent", agent)
	req.Header.Set("Referer", origin+"/")
	req.Header.Set("Origin", origin)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	}
	for _, ck := range j.forURL(req.URL) {
		req.AddCookie(ck)
	}
	res, err := c.http.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return out, fmt.Errorf("%w: %w", networkErr(ctx, err), errDial)
		}
		return out, networkErr(ctx, err)
	}
	defer res.Body.Close()
	j.receive(req.URL, res.Cookies())
	const maxBody = 8 << 20
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return out, networkErr(ctx, err)
	}
	if len(b) > maxBody {
		return out, ErrProtocol
	}
	parseErr := json.Unmarshal(b, &out)
	if err = statusError(res.StatusCode, out); err != nil {
		return out, err
	}
	if parseErr != nil {
		return out, ErrProtocol
	}
	return out, nil
}

func networkErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var e interface{ Timeout() bool }
	if errors.As(err, &e) && e.Timeout() {
		return fmt.Errorf("%w (超时)", ErrRetry)
	}
	return ErrRetry
}

func (c *Client) drive(ctx context.Context, j *jar, path string, q url.Values, body any) (envelope, error) {
	if q == nil {
		q = url.Values{}
	}
	q.Set("pr", "ucpro")
	q.Set("fr", "pc")
	q.Set("uc_param_str", "")
	agent := ua
	if path == "file/download" {
		agent = desktopUA
	}
	r, err := c.raw(ctx, j, api+path, q, body, agent, body == nil || path == "file/download" || path == "file/upload/auth")
	if err != nil {
		return r, err
	}
	if (r.Code != "" && r.Code != "0") || (r.Status != "" && r.Status != "200") || (r.Success != nil && !*r.Success) ||
		(r.Code == "" && r.Status == "" && r.Success == nil) {
		if len(r.Code) > 0 && len(r.Code) <= 9 {
			if n, e := strconv.Atoi(string(r.Code)); e == nil {
				return r, fmt.Errorf("夸克业务请求失败 (code=%d)", n)
			}
		}
		return r, ErrProtocol
	}
	return r, nil
}

func (c *Client) call(ctx context.Context, path string, q url.Values, body any) (envelope, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blocked != nil {
		return envelope{}, fmt.Errorf("%w: %w", ErrRejected, c.blocked)
	}
	if !c.checked {
		if err := c.check(ctx, c.jar, true); err != nil {
			return envelope{}, fmt.Errorf("%w: %w", ErrRejected, err)
		}
	}
	for n := 0; ; n++ {
		pending := newJar(c.jar.all())
		r, err := c.drive(ctx, pending, path, q, body)
		if errors.Is(err, ErrAuth) {
			c.checked = false
			// Only an explicit authentication rejection permits replay of
			// a mutating request. A network timeout is not a rejection.
			if n == 0 {
				if e := c.recover(ctx); e != nil {
					return r, fmt.Errorf("%w: %w", ErrRejected, e)
				}
				continue
			}
			return r, fmt.Errorf("%w: %w", ErrRejected, ErrAuth)
		}
		if errors.Is(err, errDial) || errors.Is(err, ErrQuota) {
			err = fmt.Errorf("%w: %w", ErrRejected, err)
		}
		if pending.dirty {
			// The response can both accept a write and end the session.
			// Recover the owner without resubmitting the accepted write.
			c.checked = false
			if e := c.check(ctx, pending, true); e != nil {
				return r, e
			}
		}
		if err != nil {
			return r, fmt.Errorf("%s: %w", path, err)
		}
		return r, nil
	}
}
