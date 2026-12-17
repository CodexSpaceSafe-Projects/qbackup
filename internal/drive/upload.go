package drive

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// Upload contains temporary capabilities. Only persist this object inside
// state.Checkpoint's authenticated encryption, and never log it.
type Upload struct {
	Task        string          `json:"task_id"`
	ID          string          `json:"upload_id"`
	Key         string          `json:"obj_key"`
	Endpoint    string          `json:"upload_url"`
	Bucket      string          `json:"bucket"`
	Auth        string          `json:"auth_info"`
	Callback    json.RawMessage `json:"callback"`
	PartSize    int64           `json:"part_size"`
	PartThreads int             `json:"part_thread,omitempty"`
	FID         string          `json:"fid"`
	Instant     bool            `json:"finish"`
	MIME        string          `json:"mime"`
	Waiting     string          `json:"waiting,omitempty"`
}

func (Upload) String() string   { return "[上传会话]" }
func (Upload) GoString() string { return "[上传会话]" }

func (c *Client) Begin(ctx context.Context, parent, name string, size, mtime int64) (Upload, error) {
	if !ValidID(parent) || !NameOK(name) || size < 0 {
		return Upload{}, ErrUnsafe
	}
	typ, _, _ := mime.ParseMediaType(mime.TypeByExtension(path.Ext(name)))
	if typ == "" {
		typ = "application/octet-stream"
	}
	if mtime <= 0 {
		mtime = time.Now().UnixMilli()
	}
	body := map[string]any{"ccp_hash_update": true, "parallel_upload": true, "pdir_fid": parent,
		"dir_name": "", "file_name": name, "size": size, "format_type": typ, "l_created_at": mtime, "l_updated_at": mtime}
	r, err := c.call(ctx, "file/upload/pre", nil, body)
	if err != nil {
		return Upload{}, err
	}
	var u Upload
	if r.data(&u) != nil {
		return Upload{}, ErrProtocol
	}
	u.MIME = typ
	u.PartThreads = r.Meta.PartThreads
	u.Waiting = ""
	if u.FID != "" && (!ValidID(u.FID) || u.FID == "0") {
		return Upload{}, ErrProtocol
	}
	if u.Instant {
		return u, nil
	}
	if u.PartSize == 0 {
		u.PartSize = r.Meta.PartSize
	}
	if u.PartSize == 0 {
		u.PartSize = 4 << 20
	}
	if u.PartSize <= 0 || u.PartSize > 5<<30 || size > u.PartSize*10000 || size > u.PartSize && (u.PartSize < 100<<10 || u.PartSize%64 != 0) {
		return Upload{}, errors.New("服务端分片大小或分片数超出支持范围，未合并")
	}
	if u.Task == "" || u.ID == "" || u.Auth == "" || u.Key == "" || u.Bucket == "" || len(u.Callback) == 0 {
		return Upload{}, ErrProtocol
	}
	if _, err = u.target(); err != nil {
		return Upload{}, err
	}
	return u, nil
}

func (u *Upload) setFID(s scalar) error {
	if s == "" {
		return nil
	}
	if !ValidID(string(s)) || s == "0" || u.FID != "" && u.FID != string(s) {
		return ErrConflict
	}
	u.FID = string(s)
	return nil
}

func (c *Client) UpdateHash(ctx context.Context, u *Upload, md5sum, sha1sum string) error {
	r, err := c.call(ctx, "file/update/hash", nil, map[string]string{"task_id": u.Task, "md5": md5sum, "sha1": sha1sum})
	if err != nil {
		return err
	}
	var result struct {
		Finish bool   `json:"finish"`
		ID     scalar `json:"fid"`
	}
	if r.data(&result) != nil {
		return ErrProtocol
	}
	u.Instant = result.Finish
	return u.setFID(result.ID)
}

func (c *Client) Finish(ctx context.Context, u *Upload) error {
	r, err := c.call(ctx, "file/upload/finish", nil, map[string]string{"task_id": u.Task, "obj_key": u.Key})
	if err != nil {
		return err
	}
	var data struct {
		ID     scalar `json:"fid"`
		Finish *bool  `json:"finish"`
		Task   scalar `json:"task_id"`
	}
	if r.data(&data) != nil {
		return ErrProtocol
	}
	if err = u.setFID(data.ID); err != nil {
		return err
	}
	if data.Finish != nil && !*data.Finish {
		if data.Task == "" {
			return ErrProtocol
		}
		u.Waiting = string(data.Task)
	} else if u.FID == "" && data.Finish == nil {
		return ErrProtocol
	}
	// An explicit finish without a FID still requires an unambiguous
	// parent/name lookup and full digest verification by uploadJob.confirm.
	return nil
}

func (c *Client) Await(ctx context.Context, u *Upload) error {
	for i := 0; i < 60; i++ {
		r, err := c.call(ctx, "task", url.Values{"task_id": {u.Waiting}, "retry_index": {strconv.Itoa(i)}}, nil)
		if err != nil {
			return err
		}
		var data struct {
			ID     scalar `json:"fid"`
			Status *int   `json:"status"`
			Finish *bool  `json:"finish"`
		}
		if r.data(&data) != nil {
			return ErrProtocol
		}
		ready := data.Finish != nil && *data.Finish
		if data.Status != nil {
			if *data.Status == 3 {
				return errors.New("云端确认上传任务失败")
			}
			if *data.Status < 0 || *data.Status > 3 || data.Finish != nil && ready != (*data.Status == 2) {
				return ErrProtocol
			}
			ready = *data.Status == 2
		}
		if ready {
			u.Waiting = ""
			return u.setFID(data.ID)
		}
		if err = Wait(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	return errors.New("等待上传结果超时，已保留任务")
}

func (u Upload) target() (*url.URL, error) {
	if !ValidID(u.Bucket) || strings.Contains(u.Bucket, "_") || u.Key == "" || strings.HasPrefix(u.Key, "/") ||
		path.Clean(u.Key) != u.Key || strings.ContainsAny(u.Key, "\\\r\n?#") || u.Key == ".." || strings.HasPrefix(u.Key, "../") {
		return nil, ErrUnsafe
	}
	host := strings.TrimSuffix(u.Endpoint, "/")
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	if host == "" {
		host = "pds.quark.cn"
	}
	if strings.ContainsAny(host, "@:/\\?#") {
		return nil, ErrUnsafe
	}
	if !strings.HasPrefix(host, u.Bucket+".") {
		host = u.Bucket + "." + host
	}
	target, err := trusted("https://"+host, true)
	if err != nil {
		return nil, err
	}
	target.Path = "/" + u.Key
	return target, nil
}

const ossAgent = "aliyun-sdk-js/1.0.0 Chrome 145.0.0.0 on Windows 10 64-bit"

type operation struct {
	method            string
	part              int
	marker            int
	prefix            string
	payload           io.Reader
	length            int64
	bodyMD5, callback string
}

// A fresh signature is requested for each OSS operation. No Quark cookies
// accompany these requests. The canonical parameter set for ListParts
// excludes the pagination parameters.
func (c *Client) oss(ctx context.Context, u Upload, op operation) (*http.Response, error) {
	target, err := u.target()
	if err != nil {
		return nil, err
	}
	stamp := time.Now().UTC().Format(http.TimeFormat)
	typ := u.MIME
	if op.method == http.MethodPost {
		typ = "application/xml"
	}
	params := url.Values{"uploadId": {u.ID}}
	if op.part != 0 {
		params.Set("partNumber", strconv.Itoa(op.part))
	}
	resource := "/" + u.Bucket + target.EscapedPath() + "?" + params.Encode()
	if op.method == http.MethodGet {
		params.Set("max-parts", "1000")
		params.Set("part-number-marker", strconv.Itoa(op.marker))
	}
	target.RawQuery = params.Encode()
	h := make(http.Header)
	h.Set("Content-Type", typ)
	h.Set("Referer", origin+"/")
	h.Set("User-Agent", ua)
	if op.bodyMD5 != "" {
		h.Set("Content-MD5", op.bodyMD5)
	}
	lines := []string{op.method, op.bodyMD5, typ, stamp}
	for _, pair := range [][2]string{
		{"X-Oss-Hash-Ctx", op.prefix}, {"x-oss-callback", op.callback}, {"x-oss-date", stamp}, {"x-oss-user-agent", ossAgent},
	} {
		if pair[1] != "" {
			lines = append(lines, pair[0]+":"+pair[1])
			h.Set(pair[0], pair[1])
		}
	}
	lines = append(lines, resource)
	r, err := c.call(ctx, "file/upload/auth", nil, map[string]string{"task_id": u.Task, "auth_info": u.Auth, "auth_meta": strings.Join(lines, "\n")})
	if err != nil {
		// A failure to sign ListParts is not proof the upload ID expired.
		return nil, err
	}
	var auth struct {
		Key string `json:"auth_key"`
	}
	if r.data(&auth) != nil || auth.Key == "" {
		return nil, ErrProtocol
	}
	h.Set("Authorization", auth.Key)
	if op.length == 0 {
		op.payload = nil
	}
	req, err := http.NewRequestWithContext(ctx, op.method, target.String(), op.payload)
	if err != nil {
		return nil, ErrUnsafe
	}
	req.Header = h
	req.ContentLength = op.length
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, networkErr(ctx, err)
	}
	if resp.StatusCode == 200 || op.method == http.MethodPost && resp.StatusCode == 203 {
		return resp, nil
	}
	defer resp.Body.Close()
	var code struct {
		Code string `xml:"Code"`
	}
	_ = xml.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&code)
	if code.Code == "NoSuchUpload" {
		return nil, ErrNoUpload
	}
	if code.Code == "InvalidPart" || code.Code == "ContextCompareFailed" {
		return nil, ErrIntegrity
	}
	if resp.StatusCode == 507 {
		return nil, ErrQuota
	}
	if resp.StatusCode == 408 || resp.StatusCode == 429 || resp.StatusCode >= 500 {
		return nil, ErrRetry
	}
	if op.method == http.MethodGet && (resp.StatusCode == 400 || resp.StatusCode == 403 || resp.StatusCode == 405) {
		return nil, ErrNoList
	}
	if op.method == http.MethodPut && (resp.StatusCode == 401 || resp.StatusCode == 403) {
		return nil, ErrExpired
	}
	return nil, fmt.Errorf("OSS %s HTTP %d", op.method, resp.StatusCode)
}

func (c *Client) Put(ctx context.Context, u Upload, num int, prefix string, src io.Reader, n int64) (string, error) {
	if num < 1 || num > 10000 || num > 1 && prefix == "" || n < 0 || n > u.PartSize {
		return "", ErrProtocol
	}
	res, err := c.oss(ctx, u, operation{method: http.MethodPut, part: num, prefix: prefix, payload: src, length: n})
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 65536))
	tag := strings.Trim(res.Header.Get("ETag"), `"`)
	if !ValidHash(tag, 32) {
		return "", ErrIntegrity
	}
	return tag, nil
}

type Receipt struct {
	Number int    `xml:"PartNumber"`
	Size   int64  `xml:"Size"`
	Tag    string `xml:"ETag"`
}

func (c *Client) ListParts(ctx context.Context, u Upload) (map[int]Receipt, error) {
	seen := make(map[int]Receipt)
	marker := 0
	for i := 0; i < 11; i++ {
		res, err := c.oss(ctx, u, operation{method: http.MethodGet, marker: marker})
		if err != nil {
			return nil, err
		}
		var page struct {
			XMLName xml.Name  `xml:"ListPartsResult"`
			Key     string    `xml:"Key"`
			ID      string    `xml:"UploadId"`
			More    *bool     `xml:"IsTruncated"`
			Next    int       `xml:"NextPartNumberMarker"`
			Parts   []Receipt `xml:"Part"`
		}
		err = xml.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&page)
		res.Body.Close()
		if err != nil || page.Key != u.Key || page.ID != u.ID || page.More == nil {
			return nil, ErrProtocol
		}
		for _, p := range page.Parts {
			p.Tag = strings.Trim(p.Tag, `"`)
			if p.Number <= marker || p.Number > 10000 || seen[p.Number].Number != 0 || p.Size < 0 || !ValidHash(p.Tag, 32) {
				return nil, ErrProtocol
			}
			seen[p.Number] = p
		}
		if !*page.More {
			return seen, nil
		}
		if page.Next <= marker || page.Next > 10000 {
			return nil, ErrProtocol
		}
		marker = page.Next
	}
	return nil, ErrProtocol
}

func (c *Client) Merge(ctx context.Context, u Upload, tags []string) error {
	if len(tags) == 0 || len(tags) > 10000 {
		return ErrProtocol
	}
	var b bytes.Buffer
	b.WriteString("<CompleteMultipartUpload>")
	for i, tag := range tags {
		if !ValidHash(tag, 32) {
			return ErrIntegrity
		}
		fmt.Fprintf(&b, `<Part><PartNumber>%d</PartNumber><ETag>"%s"</ETag></Part>`, i+1, tag)
	}
	b.WriteString("</CompleteMultipartUpload>")
	sum := md5.Sum(b.Bytes())
	var cb bytes.Buffer
	if len(u.Callback) == 0 {
		return ErrProtocol
	}
	if u.Callback[0] == '"' {
		var s string
		if json.Unmarshal(u.Callback, &s) != nil || s == "" {
			return ErrProtocol
		}
		cb.WriteString(s)
	} else if u.Callback[0] != '{' || json.Compact(&cb, u.Callback) != nil {
		return ErrProtocol
	}
	op := operation{method: http.MethodPost, payload: &b, length: int64(b.Len()),
		bodyMD5: base64.StdEncoding.EncodeToString(sum[:]), callback: base64.StdEncoding.EncodeToString(cb.Bytes())}
	resp, err := c.oss(ctx, u, op)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 203 means the callback failed. Only the subsequent finish and exact
	// FID read-back can establish success, never the merge on its own.
	if resp.StatusCode == 203 {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ErrRetry
	}
	var x struct {
		XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
	}
	if xml.Unmarshal(raw, &x) == nil {
		return nil
	}
	var r envelope
	if json.Unmarshal(raw, &r) == nil && (r.Status == "OK" || r.Status == "200") && (r.Code == "" || r.Code == "0") {
		return nil
	}
	return ErrProtocol
}
