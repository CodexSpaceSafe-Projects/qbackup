package cli

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// The transport streams a reproducible zero source and discards uploads.
// It does not allocate a file-sized slice and never contacts a network.
type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

const largeSize int64 = (600 << 20) + 37
const largePart = 4 << 20

type largeTransport struct {
	t                              *testing.T
	uploaded, readback, downloaded atomic.Int64
}

func (x *largeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := &http.Response{StatusCode: 200, Header: make(http.Header), Request: req, ContentLength: -1}
	body := `{"code":0,"data":{}}`
	switch req.URL.Path {
	case "/desktop/account/userinfo":
		body = `{"success":true,"data":{"uid":"` + fixtureUID + `"}}`
	case "/1/clouddrive/member":
	case "/1/clouddrive/file/info":
		body = fmt.Sprintf(`{"code":0,"data":{"fid":"large","file_name":"large.bin","pdir_fid":"0","size":%d,"file":true,"updated_at":20}}`, largeSize)
	case "/1/clouddrive/file/sort":
		body = `{"code":0,"data":{"list":[]}}`
	case "/1/clouddrive/file/upload/pre":
		body = `{"code":0,"data":{"fid":"large","task_id":"task","upload_id":"id","bucket":"up","upload_url":"https://pds.quark.cn","obj_key":"sink","auth_info":"synthetic","callback":{"callbackUrl":"https://callback.quark.cn/"}},"metadata":{"part_size":4194304}}`
	case "/1/clouddrive/file/update/hash":
		body = `{"code":0,"data":{"finish":false}}`
	case "/1/clouddrive/file/upload/auth":
		body = `{"code":0,"data":{"auth_key":"synthetic"}}`
	case "/1/clouddrive/file/upload/finish":
		body = `{"code":0,"data":{"finish":true,"fid":"large"}}`
	case "/1/clouddrive/file/download":
		body = `{"code":0,"data":[{"download_url":"https://dl.pds.quark.cn/stream","fid":"large"}]}`
	case "/sink":
		if req.Method == "PUT" {
			num, _ := strconv.Atoi(req.URL.Query().Get("partNumber"))
			if num > 1 {
				raw, _ := base64.StdEncoding.DecodeString(req.Header.Get("X-Oss-Hash-Ctx"))
				var v map[string]string
				bits := uint64(num-1) * largePart * 8
				if json.Unmarshal(raw, &v) != nil || v["Nl"] != fmt.Sprint(uint32(bits)) || v["Nh"] != fmt.Sprint(bits>>32) {
					x.t.Errorf("bad bit count at part %d", num)
				}
			}
			m := md5.New()
			n, err := io.Copy(m, req.Body)
			req.Body.Close()
			if err != nil || n != req.ContentLength {
				x.t.Errorf("upload body length %d", n)
			}
			x.uploaded.Add(n)
			r.Header.Set("ETag", fmt.Sprintf(`"%x"`, m.Sum(nil)))
			body = ""
		} else {
			body = `{"Status":"OK"}`
		}
	case "/stream":
		r.Header.Set("ETag", `"version1"`)
		n := largeSize
		if ran := req.Header.Get("Range"); ran != "" {
			var lo, hi int64
			if got, _ := fmt.Sscanf(ran, "bytes=%d-%d", &lo, &hi); got != 2 || lo > hi || hi >= largeSize || lo < 0 {
				return nil, fmt.Errorf("bad range")
			}
			n = hi - lo + 1
			if hi != 0 {
				x.downloaded.Add(n)
			}
			r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", lo, hi, largeSize))
			r.StatusCode = 206
		} else {
			x.readback.Add(n)
		}
		r.ContentLength = n
		r.Body = io.NopCloser(io.LimitReader(zeros{}, n))
		return r, nil
	default:
		x.t.Error("unexpected synthetic operation")
	}
	r.Body = io.NopCloser(strings.NewReader(body))
	return r, nil
}

func TestLargeTransfer(t *testing.T) {
	if os.Getenv("QBACKUP_TEST_LARGE") != "1" {
		t.Skip("set QBACKUP_TEST_LARGE=1 for a 600 MiB streaming test")
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	seed(t, home, "test", fixtureUID)
	src := filepath.Join(dir, "large.bin")
	writeFile(t, src, nil)
	if err := os.Truncate(src, largeSize); err != nil {
		t.Fatal(err)
	}
	rt := &largeTransport{t: t}
	runOK(t, home, rt, "upload", src, "/", "--workers=4")
	runOK(t, home, rt, "download", "id:large", filepath.Join(dir, "out"), "--chunk=4194304", "--workers=4")
	if rt.uploaded.Load() != largeSize || rt.readback.Load() != largeSize || rt.downloaded.Load() != largeSize {
		t.Fatal("incorrect number of bytes transferred")
	}
	f, err := os.Open(filepath.Join(dir, "out", "large.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var total int64
	buf := make([]byte, 128<<10)
	for {
		n, err := f.Read(buf)
		for _, b := range buf[:n] {
			if b != 0 {
				t.Fatal("unexpected non-zero content")
			}
		}
		total += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if total != largeSize {
		t.Fatal(total)
	}
	t.Logf("uploaded, read back and downloaded %d bytes", total)
}
