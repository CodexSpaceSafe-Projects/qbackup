package drive

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type Entry struct {
	ID      string `json:"fid"`
	Parent  string `json:"pdir_fid,omitempty"`
	Name    string `json:"file_name"`
	Dir     bool   `json:"dir"`
	Size    int64  `json:"size"`
	MD5     string `json:"md5,omitempty"`
	SHA1    string `json:"sha1,omitempty"`
	Updated int64  `json:"updated_at,omitempty"`
	Created int64  `json:"created_at,omitempty"`
	MIME    string `json:"format_type,omitempty"`
}

func NameOK(name string) bool {
	return name != "" && name != "." && name != ".." && utf8.ValidString(name) && !strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func ValidHash(v string, n int) bool {
	if len(v) != n {
		return false
	}
	_, e := hex.DecodeString(v)
	return e == nil
}

type flag bool

func (v *flag) UnmarshalJSON(b []byte) error {
	switch string(b) {
	case "true", "1":
		*v = true
	case "false", "0":
		*v = false
	default:
		return ErrProtocol
	}
	return nil
}

type fileData struct {
	ID      scalar `json:"fid"`
	Parent  scalar `json:"pdir_fid"`
	Name    string `json:"file_name"`
	Dir     *flag  `json:"dir"`
	File    *flag  `json:"file"`
	Type    *int   `json:"file_type"`
	Size    *int64 `json:"size"`
	MD5     string `json:"md5"`
	SHA1    string `json:"sha1"`
	Updated int64  `json:"updated_at"`
	Created int64  `json:"created_at"`
	MIME    string `json:"format_type"`
}

func (f fileData) entry(parent string) (Entry, error) {
	e := Entry{ID: string(f.ID), Parent: string(f.Parent), Name: f.Name, MD5: strings.ToLower(f.MD5), SHA1: strings.ToLower(f.SHA1), Updated: f.Updated, Created: f.Created, MIME: f.MIME}
	if e.Parent == "" {
		e.Parent = parent
	}
	if !ValidID(e.ID) || e.ID == "0" || !ValidID(e.Parent) || e.ID == e.Parent || (parent != "" && parent != e.Parent) || !NameOK(e.Name) {
		return Entry{}, ErrProtocol
	}
	switch {
	case f.Dir != nil:
		e.Dir = bool(*f.Dir)
	case f.File != nil:
		e.Dir = !bool(*f.File)
	case f.Type != nil:
		e.Dir = *f.Type == 0
	default:
		return Entry{}, ErrProtocol
	}
	if f.File != nil && bool(*f.File) == e.Dir {
		return Entry{}, ErrProtocol
	}
	if f.Size != nil {
		e.Size = *f.Size
	}
	if !e.Dir && (f.Size == nil || e.Size < 0 || (e.MD5 != "" && !ValidHash(e.MD5, 32)) || (e.SHA1 != "" && !ValidHash(e.SHA1, 40))) {
		return Entry{}, ErrProtocol
	}
	return e, nil
}

func (c *Client) Info(ctx context.Context, id string) (Entry, error) {
	if id == "0" {
		return Entry{ID: "0", Name: "/", Dir: true}, nil
	}
	if !ValidID(id) {
		return Entry{}, ErrUnsafe
	}
	r, err := c.call(ctx, "file/info", url.Values{"fid": {id}, "_fetch_full_path": {"0"}}, nil)
	if err != nil {
		return Entry{}, err
	}
	var f fileData
	if r.data(&f) != nil || string(f.ID) != id {
		return Entry{}, ErrProtocol
	}
	return f.entry("")
}

var errPages = errors.New("远程目录分页重复或数量变化，请重试")

func (c *Client) List(ctx context.Context, dir string) ([]Entry, error) {
	if !ValidID(dir) {
		return nil, ErrUnsafe
	}
	for n := 0; ; n++ {
		items, err := c.pages(ctx, dir)
		if !errors.Is(err, errPages) || n >= 2 {
			return items, err
		}
		if err = Backoff(ctx, n); err != nil {
			return nil, err
		}
	}
}

func (c *Client) pages(ctx context.Context, dir string) ([]Entry, error) {
	const count = 100
	items := []Entry{}
	seen := make(map[string]bool)
	total := -1
	for page := 1; ; page++ {
		q := url.Values{"pdir_fid": {dir}, "_page": {strconv.Itoa(page)}, "_size": {strconv.Itoa(count)}, "_fetch_total": {"1"}, "_sort": {"file_name:asc"}}
		r, err := c.call(ctx, "file/sort", q, nil)
		if err != nil {
			return nil, err
		}
		var data struct {
			List  []fileData `json:"list"`
			Total *int       `json:"_total"`
			Count *int       `json:"total"`
		}
		if r.data(&data) != nil || data.List == nil {
			return nil, ErrProtocol
		}
		for _, v := range []*int{data.Total, data.Count, r.Meta.Total} {
			if v != nil {
				if *v < 0 || (total >= 0 && total != *v) {
					return nil, errPages
				}
				total = *v
			}
		}
		for _, f := range data.List {
			e, err := f.entry(dir)
			if err != nil {
				return nil, err
			}
			if seen[e.ID] {
				return nil, errPages
			}
			seen[e.ID] = true
			items = append(items, e)
		}
		if total >= 0 {
			if len(items) == total {
				break
			}
			if len(items) > total || len(data.List) == 0 {
				return nil, errPages
			}
		} else if len(data.List) < count {
			break
		}
	}
	return items, nil
}

var ErrConflict = errors.New("同名对象冲突，已拒绝覆盖")

func Lookup(list []Entry, name string) (Entry, error) {
	var found Entry
	for _, f := range list {
		if f.Name == name {
			if found.ID != "" {
				return Entry{}, ErrConflict
			}
			found = f
		}
	}
	if found.ID == "" {
		return Entry{}, ErrMissing
	}
	return found, nil
}

func (c *Client) Find(ctx context.Context, parent, name string) (Entry, error) {
	list, err := c.List(ctx, parent)
	if err != nil {
		return Entry{}, err
	}
	return Lookup(list, name)
}

func (c *Client) MakeDir(ctx context.Context, parent, name string) (Entry, error) {
	if !NameOK(name) || !ValidID(parent) {
		return Entry{}, ErrUnsafe
	}
	r, err := c.call(ctx, "file", nil, map[string]any{"pdir_fid": parent, "file_name": name, "dir_init_lock": false, "dir_path": ""})
	if err != nil {
		return Entry{}, err
	}
	var f struct {
		ID scalar `json:"fid"`
	}
	if r.data(&f) != nil || !ValidID(string(f.ID)) {
		return Entry{}, fmt.Errorf("新建目录缺少有效 FID: %w", ErrProtocol)
	}
	for i := 0; ; i++ {
		d, err := c.Info(ctx, string(f.ID))
		if err == nil {
			if !d.Dir || d.Name != name || d.Parent != parent {
				return Entry{}, ErrConflict
			}
			return d, nil
		}
		if !errors.Is(err, ErrMissing) || i >= 5 {
			return Entry{}, err
		}
		if err = Wait(ctx, time.Second/2); err != nil {
			return Entry{}, err
		}
	}
}

func parseRemote(p string) (string, []string, error) {
	id := "0"
	if strings.HasPrefix(p, "id:") {
		id, p, _ = strings.Cut(strings.TrimPrefix(p, "id:"), "/")
		if !ValidID(id) {
			return "", nil, ErrUnsafe
		}
	} else if !strings.HasPrefix(p, "/") {
		return "", nil, errors.New("远端路径须以 / 或 id:<fid> 开头")
	}
	p = strings.Trim(p, "/")
	if p == "" {
		return id, nil, nil
	}
	names := strings.Split(p, "/")
	for _, name := range names {
		if !NameOK(name) {
			return "", nil, ErrUnsafe
		}
	}
	return id, names, nil
}

// Resolve accepts absolute paths, id:FID and id:FID/relative/path.
// Missing components are created only if mkdir is true.
func (c *Client) Resolve(ctx context.Context, p string, mkdir bool) (Entry, error) {
	id, names, err := parseRemote(p)
	if err != nil {
		return Entry{}, err
	}
	cur, err := c.Info(ctx, id)
	if err != nil {
		return Entry{}, err
	}
	for _, name := range names {
		if !cur.Dir {
			return Entry{}, ErrConflict
		}
		next, e := c.Find(ctx, cur.ID, name)
		if mkdir && errors.Is(e, ErrMissing) {
			next, e = c.MakeDir(ctx, cur.ID, name)
		}
		if e != nil {
			return Entry{}, e
		}
		cur = next
	}
	if mkdir && !cur.Dir {
		return Entry{}, ErrConflict
	}
	return cur, nil
}

func (c *Client) Walk(ctx context.Context, root Entry, recursive bool, visit func(string, Entry) error) error {
	if !root.Dir {
		return visit(root.Name, root)
	}
	type node struct{ id, rel string }
	stack := []node{{root.ID, ""}}
	seen := map[string]bool{root.ID: true}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		list, err := c.List(ctx, n.id)
		if err != nil {
			return err
		}
		for _, f := range list {
			rel := path.Join(n.rel, f.Name)
			if seen[f.ID] {
				return ErrProtocol
			}
			seen[f.ID] = true
			if err = visit(rel, f); err != nil {
				return err
			}
			if f.Dir && recursive {
				stack = append(stack, node{f.ID, rel})
			}
		}
	}
	return nil
}
