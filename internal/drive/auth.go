package drive

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"time"

	"qbackup/internal/state"
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func ValidID(id string) bool { return identifier.MatchString(id) }
func validUID(uid string) bool {
	return ValidID(uid) && uid != "0" && uid != "null" && uid != "undefined"
}

type identity struct {
	UID    scalar `json:"uid"`
	UserID scalar `json:"user_id"`
}

func (x identity) value() string {
	if validUID(string(x.UID)) {
		return string(x.UID)
	}
	if validUID(string(x.UserID)) {
		return string(x.UserID)
	}
	return ""
}

type Capacity struct {
	Total      int64  `json:"total_bytes"`
	Used       int64  `json:"used_bytes"`
	Free       int64  `json:"free_bytes"`
	MemberType string `json:"member_type"`
}

func memberQuery() url.Values {
	return url.Values{"fetch_subscribe": {"true"}, "fetch_identity": {"true"}, "_ch": {"home"}}
}

// The primary lookup succeeded without an ID and member authorized the drive.
var errUIDPending = fmt.Errorf("%w（网盘已授权，账号 UID 暂缺）", ErrNoUID)

func accountUID(r envelope) (string, error) {
	if r.Success != nil && !*r.Success ||
		r.Code != "" && r.Code != "OK" && r.Code != "0" && r.Code != "200" ||
		r.Status != "" && r.Status != "200" && r.Status != "0" && r.Status != "OK" {
		return "", ErrProtocol
	}
	var x identity
	dataErr := r.data(&x)
	if dataErr == nil {
		if uid := x.value(); uid != "" {
			return uid, nil
		}
	}
	if r.Success != nil && *r.Success {
		if uid := (identity{r.UID, r.UserID}).value(); uid != "" {
			return uid, nil
		}
	}
	if dataErr != nil && len(r.Data) != 0 && string(r.Data) != "null" ||
		r.Success == nil && r.Code == "" && r.Status == "" ||
		x.UID != "" || x.UserID != "" || r.UID != "" || r.UserID != "" {
		return "", ErrProtocol
	}
	return "", nil
}

// A valid pan session alone is insufficient. Also require authorized access
// to the actual drive and compare both explicit UIDs whenever available.
func (c *Client) validate(ctx context.Context, j *jar) (string, error) {
	if len(j.all()) == 0 {
		return "", ErrAuth
	}
	uid := ""
	var primaryOK bool
	var lookupErr, networkErr error
	for _, endpoint := range []string{"/desktop/account/userinfo", "/account/info"} {
		var q url.Values
		if endpoint == "/account/info" {
			q = url.Values{"fr": {"pc"}, "platform": {"pc"}}
		}
		r, err := c.raw(ctx, j, origin+endpoint, q, nil, ua, true)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err == nil {
			uid, err = accountUID(r)
		}
		if endpoint == "/desktop/account/userinfo" {
			primaryOK = err == nil
		}
		if errors.Is(err, ErrRetry) {
			networkErr = fmt.Errorf("%s: %w", endpoint, err)
		}
		if err != nil && lookupErr == nil {
			// Only the fixed path and local error, never the response or URL.
			lookupErr = fmt.Errorf("%s: %w", endpoint, err)
		}
		if uid != "" {
			break
		}
	}
	r, err := c.drive(ctx, j, "member", memberQuery(), nil)
	if err != nil {
		return "", err
	}
	var m identity
	if r.data(&m) != nil {
		return "", ErrProtocol
	}
	if other := m.value(); other != "" {
		if uid != "" && other != uid {
			return "", state.ErrIdentity
		}
		uid = other
	}
	if uid == "" {
		if m.UID != "" || m.UserID != "" {
			return "", fmt.Errorf("%w（member 返回无效 UID）", ErrNoUID)
		}
		if networkErr != nil && !primaryOK {
			return "", networkErr
		}
		if lookupErr != nil {
			// An unavailable optional fallback must not suppress a retry of
			// a healthy primary. Never treat its error as a login rejection.
			reason := ErrNoUID
			if primaryOK {
				reason = errUIDPending
			}
			return "", fmt.Errorf("%w（%v）", reason, lookupErr)
		}
		return "", errUIDPending
	}
	if c.uid != "" && uid != c.uid {
		return "", state.ErrIdentity
	}
	return uid, nil
}

func (c *Client) accept(ctx context.Context, j *jar) error {
	// Stage verification cookies until the UID and drive grant agree. Keep
	// using this jar across checks, including cookies just issued by member.
	save := j != c.jar || j.dirty || c.uid == ""
	if j == c.jar {
		j = newJar(j.all())
	}
	var uid string
	for attempt := 0; ; attempt++ {
		var err error
		uid, err = c.validate(ctx, j)
		if err == nil {
			break
		}
		if !errors.Is(err, errUIDPending) {
			return err
		}
		if attempt >= min(c.retries, 5) {
			return fmt.Errorf("%w，已复查 %d 次", err, attempt)
		}
		// Only repeat read-only identity checks, never the operation that
		// triggered verification (ticket exchange, upload or other write).
		if waitErr := Wait(ctx, time.Second<<min(attempt, 2)); waitErr != nil {
			if errors.Is(waitErr, context.DeadlineExceeded) {
				return fmt.Errorf("%w，等待 UID 超时: %w", err, waitErr)
			}
			return waitErr
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cookies := j.all()
	if len(cookies) == 0 {
		return ErrAuth
	}
	if c.save != nil && (save || j.dirty) {
		raw, err := json.Marshal(cookies)
		if err != nil {
			return err
		}
		if err = c.save(uid, raw); err != nil {
			return err
		}
	}
	c.jar = j
	c.uid = uid
	c.checked = true
	j.dirty = false
	return nil
}

func (c *Client) check(ctx context.Context, j *jar, auto bool) error {
	if c.blocked != nil {
		return c.blocked
	}
	c.checked = false
	err := c.accept(ctx, j)
	if errors.Is(err, state.ErrIdentity) {
		c.blocked = err
	}
	if auto && errors.Is(err, ErrAuth) {
		return c.recover(ctx)
	}
	return err
}

// Check is read-only on the drive. auto=false never opens a browser.
func (c *Client) Check(ctx context.Context, auto bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.check(ctx, c.jar, auto)
}

func (c *Client) Quota(ctx context.Context) (Capacity, error) {
	r, err := c.call(ctx, "member", memberQuery(), nil)
	if err != nil {
		return Capacity{}, err
	}
	var d struct {
		Total *int64 `json:"total_capacity"`
		Used  *int64 `json:"use_capacity"`
		Type  string `json:"member_type"`
	}
	if r.data(&d) != nil || d.Total == nil || d.Used == nil || *d.Total < 0 || *d.Used < 0 {
		return Capacity{}, ErrProtocol
	}
	return Capacity{*d.Total, *d.Used, max(0, *d.Total-*d.Used), d.Type}, nil
}

// Refresh requests a new download-session cookie on a temporary jar. Do not
// destroy a valid session if the service declines to rotate it.
func (c *Client) Refresh(ctx context.Context) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blocked != nil {
		return false, c.blocked
	}
	j := newJar(c.jar.all())
	for k, v := range j.values {
		if v.Name == "__puus" {
			delete(j.values, k)
		}
	}
	_, err := c.drive(ctx, j, "config", nil, nil)
	if err == nil {
		for _, v := range j.all() {
			if v.Name == "__puus" && v.Value != "" {
				return true, c.accept(ctx, j)
			}
		}
	}
	return false, c.check(ctx, c.jar, true)
}

func (c *Client) recover(ctx context.Context) error {
	if c.blocked != nil {
		return c.blocked
	}
	c.checked = false
	var err error
	if c.browser == nil {
		err = ErrAuth
	} else {
		err = c.browser(ctx, c.jar.all(), func(verifyCtx context.Context, values []Cookie) error { return c.accept(verifyCtx, newJar(values)) })
		if err == nil && !c.checked {
			err = ErrAuth
		}
	}
	if err != nil {
		c.blocked = err // stop queued workers from launching additional browsers
		if c.notify != nil && errors.Is(err, ErrAuth) {
			c.notify("auth_required")
		}
	}
	return err
}

func (c *Client) LoginBrowser(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recover(ctx)
}

type qrData struct {
	Members struct {
		Token  string `json:"token"`
		Ticket string `json:"service_ticket"`
	} `json:"members"`
}

func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// LoginQR only passes the short-lived scan link to the supplied renderer.
// Never put the URL, ticket or QR bitmap in stdout, logs or command arguments.
func (c *Client) LoginQR(ctx context.Context, show func(string) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	j := newJar(nil)
	q := url.Values{"client_id": {"532"}, "v": {"1.2"}, "request_id": {uuid()}}
	r, err := c.raw(ctx, j, sso+"getTokenForQrcodeLogin", q, nil, ua, false)
	if err != nil {
		return err
	}
	var d qrData
	if r.Status != "2000000" || r.data(&d) != nil || d.Members.Token == "" {
		return ErrProtocol
	}
	scan := url.Values{"token": {d.Members.Token}, "client_id": {"532"}, "ssb": {"weblogin"}, "uc_param_str": {""},
		"uc_biz_str": {"S:custom|OPT:SAREA@0|OPT:IMMERSIVE@1|OPT:BACK_BTN_STYLE@0"}}
	if err = show("https://su.quark.cn/4_eMHBJ?" + scan.Encode()); err != nil {
		return err
	}
	q.Set("token", d.Members.Token)
	for {
		if err = Wait(ctx, 2*time.Second); err != nil {
			return err
		}
		r, err = c.raw(ctx, j, sso+"getServiceTicketByQrcodeToken", q, nil, ua, true)
		if err != nil {
			return err
		}
		switch r.Status {
		case "50004001":
			continue
		case "50004002", "50004003", "50004004":
			return fmt.Errorf("二维码已失效或登录已取消: %w", ErrAuth)
		case "2000000":
			var ticket qrData
			if r.data(&ticket) != nil || ticket.Members.Ticket == "" {
				return ErrProtocol
			}
			_, err = c.raw(ctx, j, origin+"/account/info", url.Values{"st": {ticket.Members.Ticket}, "lw": {"scan"}}, nil, ua, false)
			if err != nil {
				return err
			}
			// This read-only request may set __puus on a new QR session.
			_, _ = c.drive(ctx, j, "file/sort", url.Values{"pdir_fid": {"0"}, "_page": {"1"}, "_size": {"50"}, "_fetch_total": {"1"}}, nil)
			return c.accept(ctx, j)
		default:
			return ErrProtocol
		}
	}
}
