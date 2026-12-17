package drive

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Cookie contains only the fields needed to rebuild a private cookie jar.
// HostOnly cookies must not become parent-domain cookies after a restart.
type Cookie struct {
	Name, Value, Domain, Path  string
	Expires                    int64
	HostOnly, Secure, HTTPOnly bool
}

type jar struct {
	values map[string]Cookie
	dirty  bool
}

func domainIs(host, domain string) bool { return host == domain || strings.HasSuffix(host, "."+domain) }

func newJar(values []Cookie) *jar {
	j := &jar{values: make(map[string]Cookie)}
	for _, v := range values {
		j.set(v)
	}
	j.dirty = false
	return j
}

func (j *jar) set(v Cookie) {
	v.Domain = strings.TrimPrefix(strings.ToLower(v.Domain), ".")
	if !domainIs(v.Domain, "quark.cn") || strings.ContainsAny(v.Domain, "/:\\@") {
		return
	}
	if v.Path == "" {
		v.Path = "/"
	}
	if !strings.HasPrefix(v.Path, "/") || strings.ContainsRune(v.Path, 0) {
		return
	}
	c := &http.Cookie{Name: v.Name, Value: v.Value, Domain: v.Domain, Path: v.Path}
	if c.Valid() != nil {
		return
	}
	key := v.Name + "\x00" + v.Domain + "\x00" + v.Path
	old, ok := j.values[key]
	if v.Expires != 0 && v.Expires <= time.Now().Unix() {
		if ok {
			delete(j.values, key)
			j.dirty = true
		}
	} else if !ok || old != v {
		j.values[key] = v
		j.dirty = true
	}
}

func (j *jar) receive(u *url.URL, cookies []*http.Cookie) {
	host := u.Hostname()
	for _, c := range cookies {
		d := strings.TrimPrefix(strings.ToLower(c.Domain), ".")
		if d == "" {
			d = host
		}
		if !domainIs(host, d) {
			continue
		}
		p := c.Path
		if !strings.HasPrefix(p, "/") {
			p = "/"
			if i := strings.LastIndex(u.Path, "/"); i > 0 {
				p = u.Path[:i]
			}
		}
		var until int64
		switch {
		case c.MaxAge < 0:
			until = -1
		case c.MaxAge > 0:
			until = time.Now().Unix() + int64(c.MaxAge)
		case !c.Expires.IsZero():
			until = c.Expires.Unix()
		}
		j.set(Cookie{Name: c.Name, Value: c.Value, Domain: d, Path: p, HostOnly: c.Domain == "", Expires: until, Secure: c.Secure, HTTPOnly: c.HttpOnly})
	}
}

func (j *jar) all() []Cookie {
	out := make([]Cookie, 0, len(j.values))
	for _, v := range j.values {
		if v.Expires == 0 || v.Expires > time.Now().Unix() {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, k int) bool {
		a, b := out[i], out[k]
		if a.Domain != b.Domain {
			return a.Domain < b.Domain
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Name < b.Name
	})
	return out
}

// Delegate domain and path matching to net/http. The set stays small and
// rebuilding it avoids a second, divergent source of persistence metadata.
func (j *jar) forURL(u *url.URL) []*http.Cookie {
	cj, _ := cookiejar.New(nil)
	for _, v := range j.all() {
		c := &http.Cookie{Name: v.Name, Value: v.Value, Path: v.Path, Secure: v.Secure, HttpOnly: v.HTTPOnly}
		if !v.HostOnly {
			c.Domain = v.Domain
		}
		cj.SetCookies(&url.URL{Scheme: "https", Host: v.Domain, Path: "/"}, []*http.Cookie{c})
	}
	return cj.Cookies(u)
}
