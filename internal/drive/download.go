package drive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Link is intentionally opaque. A signed URL must never reach task state.
type Link struct{ target string }

func (Link) String() string   { return "[临时下载链接]" }
func (Link) GoString() string { return "[临时下载链接]" }

func trusted(raw string, upload bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return nil, ErrUnsafe
	}
	h := strings.ToLower(u.Hostname())
	for _, s := range strings.Split(h, ".") {
		if !ValidID(s) || len(s) > 63 || strings.Contains(s, "_") || s[0] == '-' || s[len(s)-1] == '-' {
			return nil, ErrUnsafe
		}
	}
	if upload {
		if !strings.HasSuffix(h, ".pds.quark.cn") && !strings.HasSuffix(h, ".aliyuncs.com") {
			return nil, ErrUnsafe
		}
	} else if !domainIs(h, "quark.cn") && !domainIs(h, "aliyuncs.com") && !domainIs(h, "aliyun.com") {
		return nil, ErrUnsafe
	}
	return u, nil
}

func (c *Client) DownloadLink(ctx context.Context, f Entry) (Link, error) {
	q := url.Values{"sys": {"win32"}, "ve": {"2.5.56"}, "guid": {""}, "ut": {""}}
	r, err := c.call(ctx, "file/download", q, map[string]any{"fids": []string{f.ID}})
	if err != nil {
		return Link{}, err
	}
	type address struct {
		ID   scalar `json:"fid"`
		URL  string `json:"download_url"`
		Size *int64 `json:"size"`
		MD5  string `json:"md5"`
	}
	var rows []address
	if json.Unmarshal(r.Data, &rows) != nil {
		var wrap struct {
			List []address `json:"list"`
		}
		if r.data(&wrap) != nil {
			return Link{}, ErrProtocol
		}
		rows = wrap.List
	}
	if len(rows) != 1 || rows[0].URL == "" {
		return Link{}, ErrProtocol
	}
	a := rows[0]
	if a.ID != "" && string(a.ID) != f.ID || a.Size != nil && *a.Size != f.Size ||
		a.MD5 != "" && f.MD5 != "" && !strings.EqualFold(a.MD5, f.MD5) {
		return Link{}, ErrChanged
	}
	if _, err = trusted(a.URL, false); err != nil {
		return Link{}, err
	}
	return Link{a.URL}, nil
}

func storageCookieHost(u *url.URL) bool {
	h := strings.ToLower(u.Hostname())
	return strings.HasSuffix(h, ".pds.quark.cn") || strings.HasSuffix(h, ".drive.quark.cn")
}
func (c *Client) addDownloadCookie(req *http.Request) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blocked != nil {
		return c.blocked
	}
	if storageCookieHost(req.URL) {
		for _, ck := range c.jar.forURL(req.URL) {
			if ck.Name == "__puus" {
				req.AddCookie(ck)
				break
			}
		}
	}
	return nil
}
func (c *Client) rotateDownloadCookie(ctx context.Context, resp *http.Response, u *url.URL) error {
	if !storageCookieHost(u) {
		return nil
	}
	var cookies []*http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == "__puus" {
			cookies = append(cookies, ck)
		}
	}
	if len(cookies) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blocked != nil {
		return c.blocked
	}
	next := newJar(c.jar.all())
	next.receive(u, cookies)
	if !next.dirty {
		return nil
	}
	err := c.accept(ctx, next)
	if err != nil && !errors.Is(err, ErrRetry) {
		c.blocked = err
	}
	return err
}

// Open follows each redirect manually, validating the new host and building
// the minimal cookie header from scratch. An empty range requests all bytes.
func (c *Client) Open(ctx context.Context, link Link, byteRange, etag string) (*http.Response, error) {
	raw := link.target
	for hop := 0; hop <= 5; hop++ {
		u, err := trusted(raw, false)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, ErrUnsafe
		}
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("User-Agent", desktopUA)
		req.Header.Set("Referer", origin+"/")
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		if err = c.addDownloadCookie(req); err != nil {
			return nil, err
		}
		res, err := c.http.Do(req)
		if err != nil {
			return nil, networkErr(ctx, err)
		}
		if err = c.rotateDownloadCookie(ctx, res, u); err != nil {
			res.Body.Close()
			return nil, err
		}
		switch res.StatusCode {
		case 301, 302, 303, 307, 308:
			res.Body.Close()
			loc, e := res.Location()
			if e != nil {
				return nil, ErrUnsafe
			}
			raw = loc.String()
			continue
		case 200, 206:
			if encoding := res.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
				res.Body.Close()
				return nil, ErrProtocol
			}
			return res, nil
		}
		res.Body.Close()
		switch res.StatusCode {
		case 401, 403, 404, 410:
			return nil, ErrExpired
		case 412, 416:
			return nil, ErrChanged
		case 408, 429, 500, 502, 503, 504:
			return nil, ErrRetry
		}
		return nil, fmt.Errorf("下载服务 HTTP %d", res.StatusCode)
	}
	return nil, ErrUnsafe
}
