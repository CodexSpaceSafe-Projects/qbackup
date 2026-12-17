package cli

// This file is an independent, deliberately small model of the documented
// HTTP exchanges for offline failure testing. It is not linked into qbackup.
// Passing these tests cannot establish compatibility with a live account.

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type object struct {
	id, parent, name string
	dir              bool
	data             []byte
	updated          int64
}

func (o *object) wire() map[string]any {
	x := map[string]any{"fid": o.id, "pdir_fid": o.parent, "file_name": o.name, "dir": o.dir, "file": !o.dir, "size": len(o.data), "updated_at": o.updated}
	if !o.dir {
		x["md5"] = fmt.Sprintf("%x", md5.Sum(o.data))
		x["sha1"] = fmt.Sprintf("%x", sha1.Sum(o.data))
	}
	return x
}

type session struct {
	id, key, parent, name, md5, sha1 string
	size                             int
	parts                            map[int][]byte
	merged                           bool
}

type behavior struct {
	omitFID                                                                                                                bool
	partThreads                                                                                                            int
	full, quota, noList, expireSession, denyDownload, corruptRange, corruptUploadTag, dropFinish, noValidator, asyncFinish bool
	failPut, disconnectRange, interruptRead                                                                                int
	afterPut                                                                                                               func(int)
	invalidCookie                                                                                                          bool
}

type counters struct {
	pre, finish, flash, merge, sign, listed, links, rangeReq, whole, created int
	put                                                                      map[int]int
	rangeReads                                                               map[int]int
}

type laboratory struct {
	t       *testing.T
	mu      sync.Mutex
	rt      *loopback
	objects map[string]*object
	uploads map[string]*session
	flags   behavior
	stats   counters
	next    int
}

type loopback struct {
	host string
	http *http.Transport
}

func (l *loopback) RoundTrip(req *http.Request) (*http.Response, error) {
	copy := req.Clone(req.Context())
	copy.URL.Scheme = "http"
	copy.URL.Host = l.host
	copy.Host = req.URL.Hostname()
	return l.http.RoundTrip(copy)
}
func (l *loopback) CloseIdleConnections() { l.http.CloseIdleConnections() }

func lab(t *testing.T) *laboratory {
	t.Helper()
	x := &laboratory{t: t, objects: map[string]*object{}, uploads: map[string]*session{},
		stats: counters{put: map[int]int{}, rangeReads: map[int]int{}}}
	s := httptest.NewServer(x)
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	x.rt = &loopback{u.Host, &http.Transport{DisableKeepAlives: true}}
	return x
}

func (x *laboratory) configure(f func(*behavior)) {
	x.mu.Lock()
	defer x.mu.Unlock()
	f(&x.flags)
}

func (x *laboratory) count() counters {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := x.stats
	out.put = map[int]int{}
	out.rangeReads = map[int]int{}
	for k, v := range x.stats.put {
		out.put[k] = v
	}
	for k, v := range x.stats.rangeReads {
		out.rangeReads[k] = v
	}
	return out
}

func (x *laboratory) newID() string { x.next++; return fmt.Sprintf("o%d", x.next) }

func (x *laboratory) add(parent, name string, dir bool, data []byte) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	id := x.newID()
	x.objects[id] = &object{id, parent, name, dir, bytes.Clone(data), 1}
	return id
}

func (x *laboratory) find(name string) *object {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, o := range x.objects {
		if o.name == name {
			v := *o
			v.data = bytes.Clone(o.data)
			return &v
		}
	}
	return nil
}

func (x *laboratory) damage(id string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.objects[id].data[0] ^= 1
}

func (x *laboratory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	x.mu.Lock()
	defer x.mu.Unlock()
	wire := func(o *object) map[string]any {
		v := o.wire()
		if x.flags.noValidator {
			delete(v, "sha1")
			delete(v, "md5")
		}
		return v
	}
	ok := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "status": 200, "data": v}) }
	bad := func(reason string) {
		x.t.Errorf("unexpected HTTP %s %s: %s", r.Method, r.URL.Path, reason)
		w.WriteHeader(400)
	}
	if r.Host == "up.pds.quark.cn" {
		x.oss(w, r)
		return
	}
	if r.Host == "dl.pds.quark.cn" {
		x.download(w, r)
		return
	}
	if r.Host == "uop.quark.cn" {
		switch r.URL.Path {
		case "/cas/ajax/getTokenForQrcodeLogin":
			fmt.Fprint(w, `{"status":2000000,"data":{"members":{"token":"test-login-token"}}}`)
		case "/cas/ajax/getServiceTicketByQrcodeToken":
			if r.URL.Query().Get("token") != "test-login-token" {
				bad("missing token")
				return
			}
			fmt.Fprint(w, `{"status":2000000,"data":{"members":{"service_ticket":"test-ticket"}}}`)
		default:
			bad("unknown QR route")
		}
		return
	}
	if r.Host == "pan.quark.cn" && r.URL.Path == "/account/info" && r.URL.Query().Get("st") == "test-ticket" {
		http.SetCookie(w, &http.Cookie{Name: "fixture", Value: fixtureUID, Domain: "quark.cn", Secure: true, Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "fixture-download", Domain: "quark.cn", Secure: true, Path: "/"})
		fmt.Fprint(w, `{"success":true,"data":{}}`)
		return
	}
	cookie, err := r.Cookie("fixture")
	if err != nil || x.flags.invalidCookie {
		w.WriteHeader(401)
		fmt.Fprint(w, `{"status":401,"code":31001}`)
		return
	}
	if r.Host == "pan.quark.cn" {
		if r.URL.Path != "/desktop/account/userinfo" && r.URL.Path != "/account/info" {
			bad("pan route")
			return
		}
		fmt.Fprintf(w, `{"success":true,"data":{"uid":%q,"mobilekps":"sensitive-auth-info"}}`, cookie.Value)
		return
	}
	if r.Host != "drive-pc.quark.cn" || r.URL.Query().Get("pr") != "ucpro" || r.URL.Query().Get("fr") != "pc" {
		bad("service domain/query")
		return
	}
	var body map[string]any
	if r.Method == "POST" {
		if err = json.NewDecoder(r.Body).Decode(&body); err != nil {
			bad("JSON")
			return
		}
	}
	parent, _ := body["pdir_fid"].(string)
	name, _ := body["file_name"].(string)
	task, _ := body["task_id"].(string)
	q := r.URL.Query()
	switch r.URL.Path {
	case "/1/clouddrive/member":
		ok(map[string]any{"uid": cookie.Value, "total_capacity": 987654321, "use_capacity": 123456789, "member_type": "NORMAL"})
	case "/1/clouddrive/config":
		http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "fixture-download", Domain: "quark.cn", Secure: true, Path: "/"})
		ok(map[string]any{})
	case "/1/clouddrive/file/sort":
		p := q.Get("pdir_fid")
		ids := []string{}
		for _, o := range x.objects {
			if o.parent == p {
				ids = append(ids, o.id)
			}
		}
		slices.Sort(ids)
		page, _ := strconv.Atoi(q.Get("_page"))
		count, _ := strconv.Atoi(q.Get("_size"))
		if page <= 0 || count <= 0 || count > 100 {
			bad("pagination")
			return
		}
		list := []any{}
		for _, id := range ids[min((page-1)*count, len(ids)):min(page*count, len(ids))] {
			list = append(list, wire(x.objects[id]))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"list": list}, "metadata": map[string]any{"_total": len(ids)}})
	case "/1/clouddrive/file/info":
		f := x.objects[q.Get("fid")]
		if f == nil {
			w.WriteHeader(404)
			return
		}
		ok(wire(f))
	case "/1/clouddrive/file":
		if parent == "" || name == "" || r.Method != "POST" {
			bad("create directory")
			return
		}
		x.stats.created++
		id := x.newID()
		x.objects[id] = &object{id, parent, name, true, nil, 1}
		ok(map[string]any{"fid": id})
	case "/1/clouddrive/file/download":
		ids, _ := body["fids"].([]any)
		if len(ids) != 1 {
			bad("download IDs")
			return
		}
		f := x.objects[ids[0].(string)]
		if f == nil {
			w.WriteHeader(404)
			return
		}
		x.stats.links++
		a := wire(f)
		a["download_url"] = fmt.Sprintf("https://dl.pds.quark.cn/%s?sig=do-not-print-signature&generation=%d", f.id, x.stats.links)
		ok([]any{a})
	case "/1/clouddrive/file/upload/pre":
		if body["parallel_upload"] != true || body["ccp_hash_update"] != true || name == "" || parent == "" {
			bad("pre body")
			return
		}
		x.stats.pre++
		if x.flags.quota {
			fmt.Fprint(w, `{"status":400,"code":23006,"message":"insufficient capacity sensitive-auth-info"}`)
			return
		}
		id := x.newID()
		size := int(body["size"].(float64))
		x.uploads[id] = &session{id: id, key: "objects/" + id, parent: parent, name: name, size: size, parts: map[int][]byte{}}
		data := map[string]any{"fid": id, "task_id": id, "upload_id": "up-" + id, "obj_key": "objects/" + id,
			"bucket": "up", "upload_url": "https://pds.quark.cn", "callback": map[string]string{"callbackUrl": "https://callback.quark.cn/", "callbackBody": "test"},
			"auth_info": "sensitive-auth-info"}
		if x.flags.omitFID {
			delete(data, "fid")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0, "data": data, "metadata": map[string]any{"part_size": 131072, "part_thread": x.flags.partThreads}})
	case "/1/clouddrive/file/update/hash":
		s := x.uploads[task]
		if s == nil {
			bad("hash task")
			return
		}
		s.md5, _ = body["md5"].(string)
		s.sha1, _ = body["sha1"].(string)
		for _, f := range x.objects {
			if !f.dir && fmt.Sprintf("%x", md5.Sum(f.data)) == s.md5 && fmt.Sprintf("%x", sha1.Sum(f.data)) == s.sha1 {
				x.objects[s.id] = &object{s.id, s.parent, s.name, false, bytes.Clone(f.data), 1}
				x.stats.flash++
				ok(map[string]any{"finish": true, "fid": task})
				return
			}
		}
		ok(map[string]any{"finish": false})
	case "/1/clouddrive/file/upload/auth":
		if body["auth_info"] != "sensitive-auth-info" || x.uploads[task] == nil {
			bad("auth info")
			return
		}
		x.stats.sign++
		meta := body["auth_meta"].(string)
		if !strings.Contains(meta, "/up/objects/"+task+"?") || !strings.Contains(meta, "x-oss-date:") {
			bad("canonical auth")
			return
		}
		ok(map[string]any{"auth_key": "signed-oss-token"})
	case "/1/clouddrive/file/upload/finish":
		s := x.uploads[task]
		if s == nil || !s.merged || body["obj_key"] != s.key {
			bad("finish before merge")
			return
		}
		var merged []byte
		for i := 1; i <= len(s.parts); i++ {
			merged = append(merged, s.parts[i]...)
		}
		if len(merged) != s.size || fmt.Sprintf("%x", md5.Sum(merged)) != s.md5 || fmt.Sprintf("%x", sha1.Sum(merged)) != s.sha1 {
			bad("bad final hash")
			return
		}
		x.objects[task] = &object{task, s.parent, s.name, false, merged, 1}
		x.stats.finish++
		if x.flags.dropFinish {
			x.flags.dropFinish = false
			drop(w)
			return
		}
		if x.flags.asyncFinish {
			ok(map[string]any{"finish": false, "task_id": task})
			return
		}
		if x.flags.omitFID {
			ok(map[string]any{"finish": true})
			return
		}
		ok(map[string]any{"finish": true, "fid": task})
	case "/1/clouddrive/task":
		ok(map[string]any{"status": 2, "finish": true, "fid": q.Get("task_id")})
	default:
		bad("unknown route")
	}
}

func drop(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

func (x *laboratory) oss(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "signed-oss-token" {
		x.t.Error("unexpected storage credentials")
		w.WriteHeader(403)
		return
	}
	q := r.URL.Query()
	s := x.uploads[strings.TrimPrefix(q.Get("uploadId"), "up-")]
	if s == nil || r.URL.Path != "/"+s.key {
		w.WriteHeader(404)
		return
	}
	switch r.Method {
	case "PUT":
		number, _ := strconv.Atoi(q.Get("partNumber"))
		if number <= 0 {
			x.t.Error("invalid part number")
			w.WriteHeader(400)
			return
		}
		x.stats.put[number]++
		if x.flags.failPut == number {
			x.flags.failPut = 0
			drop(w)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil || int64(len(b)) != r.ContentLength {
			x.t.Error("bad part body")
			w.WriteHeader(400)
			return
		}
		if number > 1 {
			raw, err := base64.StdEncoding.DecodeString(r.Header.Get("X-Oss-Hash-Ctx"))
			var cx map[string]string
			if err != nil || json.Unmarshal(raw, &cx) != nil || cx["hash_type"] != "sha1" || cx["Nl"] != strconv.Itoa((number-1)*131072*8) {
				x.t.Error("missing or invalid upload hash context")
				w.WriteHeader(400)
				return
			}
		}
		s.parts[number] = b
		if x.flags.afterPut != nil {
			x.flags.afterPut(number)
		}
		tag := fmt.Sprintf(`"%X"`, md5.Sum(b))
		if x.flags.corruptUploadTag {
			tag = `"11111111111111111111111111111111"`
		}
		w.Header().Set("ETag", tag)
		w.WriteHeader(200)
	case "GET":
		x.stats.listed++
		if x.flags.noList {
			w.WriteHeader(403)
			return
		}
		if x.flags.expireSession {
			x.flags.expireSession = false
			w.WriteHeader(404)
			fmt.Fprint(w, "<Error><Code>NoSuchUpload</Code></Error>")
			return
		}
		fmt.Fprintf(w, "<ListPartsResult><Bucket>internal</Bucket><UploadId>up-%s</UploadId><Key>%s</Key><IsTruncated>false</IsTruncated>", s.id, s.key)
		for num, b := range s.parts {
			fmt.Fprintf(w, `<Part><PartNumber>%d</PartNumber><Size>%d</Size><ETag>"%X"</ETag></Part>`, num, len(b), md5.Sum(b))
		}
		fmt.Fprint(w, "</ListPartsResult>")
	case "POST":
		x.stats.merge++
		raw, _ := io.ReadAll(r.Body)
		h := md5.Sum(raw)
		if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(h[:]) || r.Header.Get("X-Oss-Callback") == "" {
			x.t.Error("missing merge auth")
			w.WriteHeader(400)
			return
		}
		var xmlBody struct {
			Parts []struct {
				N   int    `xml:"PartNumber"`
				Tag string `xml:"ETag"`
			} `xml:"Part"`
		}
		if xml.Unmarshal(raw, &xmlBody) != nil || len(xmlBody.Parts) != len(s.parts) {
			x.t.Error("invalid merge")
			w.WriteHeader(400)
			return
		}
		for i, p := range xmlBody.Parts {
			if p.N != i+1 || p.Tag != fmt.Sprintf(`"%X"`, md5.Sum(s.parts[i+1])) {
				x.t.Error("wrong merge order")
				w.WriteHeader(400)
				return
			}
		}
		s.merged = true
		fmt.Fprint(w, `{"Status":"OK"}`)
	default:
		x.t.Error("unexpected storage operation")
		w.WriteHeader(405)
	}
}

func (x *laboratory) download(w http.ResponseWriter, r *http.Request) {
	f := x.objects[strings.TrimPrefix(r.URL.Path, "/")]
	if f == nil {
		w.WriteHeader(404)
		return
	}
	if r.Header.Get("Cookie") != "__puus=fixture-download" || r.Header.Get("Authorization") != "" || r.Header.Get("Accept-Encoding") != "identity" {
		x.t.Error("unexpected download headers")
		w.WriteHeader(403)
		return
	}
	if x.flags.denyDownload {
		x.flags.denyDownload = false
		w.WriteHeader(403)
		return
	}
	if !x.flags.noValidator {
		tag := md5.Sum(f.data)
		w.Header().Set("ETag", `"`+hex.EncodeToString(tag[:])+`"`)
	}
	body := f.data
	code := 200
	if ran := r.Header.Get("Range"); ran != "" && !x.flags.full {
		var start, end int
		if n, _ := fmt.Sscanf(ran, "bytes=%d-%d", &start, &end); n != 2 || start < 0 || end < start || end >= len(body) {
			w.WriteHeader(416)
			return
		}
		if end > 0 {
			x.stats.rangeReads[start]++
			x.stats.rangeReq++
			if x.flags.disconnectRange > 0 && start == x.flags.disconnectRange {
				x.flags.disconnectRange = 0
				drop(w)
				return
			}
		}
		offset := start
		if x.flags.corruptRange && end > 0 {
			offset++
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end, len(body)))
		body = body[start : end+1]
		code = 206
	} else {
		x.stats.whole++
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	if x.flags.interruptRead > 0 && len(body) > x.flags.interruptRead {
		n := x.flags.interruptRead
		x.flags.interruptRead = 0
		w.Write(body[:n])
		w.(http.Flusher).Flush()
		drop(w)
		return
	}
	w.Write(body)
}
