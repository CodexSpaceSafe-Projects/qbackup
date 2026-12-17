package drive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestTrustedTransfersAndRedirects(t *testing.T) {
	for _, s := range []string{
		"http://host.pds.quark.cn/a", "https://evilquark.cn/x", "https://bad.quark.cn.example.com", "https://bad.invalid@dl.pds.quark.cn/x",
		"file:///etc/passwd", "https://localhost/", "https://dl.pds.quark.cn:9000/x", "https://dl.pds.quark.cn./", "https://127.0.0.1/",
		"https://alibaba.example/#.quark.cn", "https://example.com/?host=.quark.cn",
	} {
		if _, err := trusted(s, false); err == nil {
			t.Fatalf("allowed %q", s)
		}
	}
	for _, raw := range []string{"https://pds.quark.cn", "http://pds.quark.cn/", "up.pds.quark.cn"} {
		u, err := (Upload{Bucket: "up", Endpoint: raw, Key: "objects/a"}).target()
		if err != nil || u.String() != "https://up.pds.quark.cn/objects/a" {
			t.Fatal(u, err)
		}
	}
	for _, raw := range []string{"https://thirdparty.invalid", "pds.quark.cn/user", "admin@pds.quark.cn", "drive.quark.cn"} {
		_, err := (Upload{Bucket: "up", Endpoint: raw, Key: "objects/a"}).target()
		if !errors.Is(err, ErrUnsafe) {
			t.Fatal("unsafe upload target", raw)
		}
	}
	hops := 0
	c, _ := New(Options{Transport: transport(func(r *http.Request) (*http.Response, error) {
		hops++
		res := reply(302, "")
		res.Request = r
		switch hops {
		case 1:
			if r.Header.Get("Cookie") != "__puus=scoped" {
				t.Error("wrong first-hop cookies")
			}
			res.Header.Set("Location", "https://cdn.aliyuncs.com/test")
		case 2:
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
				t.Error("leaked credentials")
			}
			res.Header.Set("Location", "https://unrelated.invalid/")
		default:
			t.Error("followed untrusted redirect")
		}
		return res, nil
	})})
	c.jar = newJar(append(sample("app-only"), Cookie{Name: "__puus", Value: "scoped", Domain: "quark.cn", Path: "/"}))
	l := Link{"https://a.pds.quark.cn/file?token=private"}
	_, err := c.Open(context.Background(), l, "bytes=0-0", "")
	if !errors.Is(err, ErrUnsafe) || hops != 2 {
		t.Fatal(hops, err)
	}
	if strings.Contains(fmt.Sprintf("%v %#v %v %#v", l, l, Upload{Auth: "private"}, Upload{Auth: "private"}), "private") {
		t.Fatal("capability printable")
	}
}

func TestDirectoryResponses(t *testing.T) {
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"status":200,"data":{"list":[{"fid":"a","file_name":"dir","file_type":0}]}}`, true},
		{`{"status":200,"data":{"list":[{"fid":"a","file_name":"dir","dir":1}]}}`, true},
		{`{"status":200,"data":{"list":[{"fid":"a","file_name":"bin","file":true,"size":0}]}}`, true},
		{`{"status":200,"data":{}}`, false},
		{`{"status":200,"data":{"list":[{"fid":"a","file_name":"../escape","dir":true}]}}`, false},
		{`{"status":200,"data":{"list":[{"fid":"a","pdir_fid":"b","file_name":"bin","dir":false,"size":1}]}}`, false},
		{`{"status":200,"data":{"list":[{"fid":"a","file_name":"N","dir":false,"file":false,"size":1}]}}`, false},
		{`{"status":200,"data":{"list":[{"fid":"a","file_name":"N","dir":false}]}}`, false},
		{`{"status":200,"data":{"list":[{"fid":"a","file_name":"a","dir":true},{"fid":"a","file_name":"b","dir":true}]}}`, false},
	} {
		c, _ := New(Options{Transport: transport(func(*http.Request) (*http.Response, error) { return reply(200, tc.body), nil })})
		c.checked = true
		_, err := c.pages(context.Background(), "0")
		if (err == nil) != tc.valid {
			t.Error(tc.body, err)
		}
	}
}

func FuzzRemotePath(f *testing.F) {
	for _, p := range []string{"/", "/photos/图片", "id:foo/sub", "../../x", "id:0/../y", "/a//b", "/x\\y"} {
		f.Add(p)
	}
	f.Fuzz(func(t *testing.T, s string) {
		id, p, err := parseRemote(s)
		if err != nil {
			return
		}
		if !ValidID(id) {
			t.Fatal("invalid id")
		}
		for _, v := range p {
			if v == "" || v == "." || v == ".." || strings.ContainsAny(v, "/\\\x00") {
				t.Fatal("invalid path")
			}
		}
	})
}
