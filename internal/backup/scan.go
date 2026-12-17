package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"qbackup/internal/drive"
	"qbackup/internal/transfer"
)

type pattern struct {
	dir, base bool
	parts     []string
}

func patterns(values []string) ([]pattern, error) {
	var rules []pattern
	for _, value := range values {
		p := strings.TrimSuffix(strings.TrimPrefix(value, "/"), "/")
		if !fs.ValidPath(p) || p == "." || strings.Contains(p, "\\") {
			return nil, errors.New("无效的排除规则")
		}
		r := pattern{dir: strings.HasSuffix(value, "/"), base: !strings.Contains(p, "/") && !strings.HasPrefix(value, "/"), parts: strings.Split(p, "/")}
		for _, part := range r.parts {
			if _, err := path.Match(part, ""); err != nil {
				return nil, err
			}
		}
		rules = append(rules, r)
	}
	return rules, nil
}

// Match ** as zero or more path components without exponential backtracking.
func (r pattern) matches(rel string, dir bool) bool {
	if r.dir && !dir {
		return false
	}
	if r.base {
		ok, _ := path.Match(r.parts[0], path.Base(rel))
		return ok
	}
	names := strings.Split(rel, "/")
	dp := make([]bool, len(names)+1)
	dp[0] = true
	for _, part := range r.parts {
		if part == "**" {
			for i := range names {
				dp[i+1] = dp[i+1] || dp[i]
			}
		} else {
			for i := len(names) - 1; i >= 0; i-- {
				matches, _ := path.Match(part, names[i])
				dp[i+1] = dp[i] && matches
			}
			dp[0] = false
		}
	}
	return dp[len(names)]
}

type file struct {
	Item
	md5, sha1 string
}

func scan(ctx context.Context, e *transfer.Engine, root *os.Root, start string, rules []pattern) ([]file, int, error) {
	files := []file{}
	skipped := 0
	err := fs.WalkDir(root.FS(), start, func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		skip := e.Skip(root, rel, d)
		for _, r := range rules {
			if r.matches(rel, d.IsDir()) {
				skip = true
				break
			}
		}
		if skip {
			skipped++
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !safePath(rel) {
			return fmt.Errorf("无法安全恢复该文件名 %q: %w", rel, drive.ErrUnsafe)
		}
		x := file{Item: Item{Path: rel, Dir: d.IsDir()}}
		if !d.IsDir() {
			st, err := d.Info()
			if err != nil {
				return err
			}
			s, err := transfer.OpenSource(ctx, root, rel)
			if err != nil {
				return err
			}
			x.Size, x.SHA256, x.Mtime = s.Size, s.SHA256, s.Mtime
			x.Executable = st.Mode().Perm()&0100 != 0
			x.md5, x.sha1 = s.MD5, s.SHA1
			if err = s.Close(); err != nil {
				return err
			}
		}
		files = append(files, x)
		return nil
	})
	slices.SortFunc(files, func(a, b file) int { return strings.Compare(a.Path, b.Path) })
	return files, skipped, err
}
