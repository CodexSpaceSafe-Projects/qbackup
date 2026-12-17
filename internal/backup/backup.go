package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"qbackup/internal/drive"
	"qbackup/internal/transfer"
)

type Options struct {
	Exclude []string
	DryRun  bool
}

type Change struct {
	Action string `json:"action"`
	Path   string `json:"path"`
}

type Report struct {
	DryRun      bool     `json:"dry_run"`
	Snapshot    string   `json:"snapshot,omitempty"`
	Published   bool     `json:"published"`
	Files       int      `json:"files"`
	EmptyFiles  int      `json:"empty_files"`
	Directories int      `json:"directories"`
	Skipped     int      `json:"skipped"`
	NewObjects  int      `json:"new_objects"`
	NewBytes    int64    `json:"new_bytes"`
	Reused      int      `json:"reused"`
	Added       int      `json:"added"`
	Modified    int      `json:"modified"`
	Retained    int      `json:"removed_locally_retained_in_history"`
	Changes     []Change `json:"changes,omitempty"`
}

func Run(ctx context.Context, e *transfer.Engine, local, remote string, o Options) (Report, error) {
	result := Report{DryRun: o.DryRun}
	rules, err := patterns(o.Exclude)
	if err != nil {
		return result, err
	}
	root, start, err := e.Local(local)
	if err != nil {
		return result, err
	}
	defer root.Close()
	files, skipped, err := scan(ctx, e, root, start, rules)
	if err != nil {
		return result, err
	}
	result.Skipped = skipped
	how := create
	if o.DryRun {
		how = preview
	}
	repo, err := open(ctx, e, remote, how)
	if err != nil {
		return result, err
	}
	snaps, err := repo.list(ctx)
	if err != nil {
		return result, err
	}
	var last manifest
	if len(snaps) > 0 {
		last, err = repo.load(ctx, snaps[0])
		if err != nil {
			return result, fmt.Errorf("无法验证最新快照: %w", err)
		}
		result.Snapshot = snaps[0].ID
	}
	byHash := make(map[string]Item)
	byPath := make(map[string]Item)
	for _, old := range last.Items {
		if !old.Dir {
			byHash[old.SHA256] = old
		}
		byPath[old.Path] = old
	}
	change := func(action, name string) {
		if o.DryRun {
			result.Changes = append(result.Changes, Change{action, name})
		}
	}
	m := manifest{Format: version, UID: e.Client.UID(), Repository: repo.root.ID, Previous: result.Snapshot, Items: make([]Item, 0, len(files))}
	resolved := make(map[string]string)
	for _, f := range files {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		item := f.Item
		old, present := byPath[f.Path]
		delete(byPath, f.Path)
		old.FID = ""
		switch {
		case !present:
			result.Added++
			change("add", item.Path)
		case old != item:
			result.Modified++
			change("modify", item.Path)
		}
		if f.Dir {
			result.Directories++
		} else {
			result.Files++
			sha := f.SHA256
			if f.Size == 0 {
				result.EmptyFiles++
			} else if id, ok := resolved[sha]; ok {
				item.FID = id
				result.Reused++
			} else {
				item.FID, err = repo.store(ctx, root, f, byHash[sha], &result)
				if err != nil {
					return result, fmt.Errorf("备份 %q: %w", item.Path, err)
				}
				resolved[sha] = item.FID
			}
		}
		m.Items = append(m.Items, item)
	}
	for name := range byPath {
		result.Retained++
		change("retain_history", name)
	}
	slices.SortFunc(result.Changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
	if o.DryRun {
		return result, nil
	}
	if last.Format != "" && slices.Equal(m.Items, last.Items) {
		return result, nil
	}
	// Re-scan after all network writes to catch changed, added, and removed
	// sources before publishing. This does not replace a filesystem snapshot.
	after, _, err := scan(ctx, e, root, start, rules)
	if err != nil {
		return result, err
	}
	if !slices.Equal(files, after) {
		return result, transfer.ErrSource
	}
	current, err := repo.list(ctx)
	if err != nil {
		return result, err
	}
	if len(current) != len(snaps) || len(current) > 0 && current[0].ID != result.Snapshot {
		return result, errors.New("另一个客户端修改了快照目录，拒绝发布，请重试")
	}
	m.Created = time.Now().UTC().Format(stamp)
	if m.Created <= last.Created {
		return result, errors.New("本机时钟不晚于最新快照，请先校准系统时间")
	}
	if err = m.validate(e.Client.UID(), repo.root.ID); err != nil {
		return result, err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return result, err
	}
	if len(raw) > maxManifest {
		return result, errors.New("清单超过 64 MiB，建议拆分备份目录")
	}
	id := m.Created + "-" + digest(raw)
	if err = repo.publish(ctx, id, raw); err != nil {
		return result, fmt.Errorf("清单发布未确认: %w", err)
	}
	result.Published = true
	result.Snapshot = id
	return result, nil
}

func (r *Repository) store(ctx context.Context, root *os.Root, f file, prior Item, report *Report) (string, error) {
	dir, children, err := r.bucket(ctx, f.SHA256[:2], !report.DryRun)
	if err != nil {
		return "", err
	}
	obj, ok := children[f.SHA256]
	var existing *drive.Entry
	if ok {
		if obj.Dir || obj.Size != f.Size || obj.MD5 != "" && obj.MD5 != f.md5 || obj.SHA1 != "" && obj.SHA1 != f.sha1 {
			return "", drive.ErrIntegrity
		}
		report.Reused++
		// An unchanged ID and byte count cannot detect same-size damage.
		// Without a service checksum fall through to full SHA-256 read-back.
		if prior.FID == obj.ID && prior.Size == f.Size && (obj.MD5 != "" || obj.SHA1 != "") {
			return obj.ID, nil
		}
		// An orphaned upload, e.g. from a power cut before publication, is
		// reusable only after downloading and checking the full SHA-256.
		existing = &obj
	} else {
		report.NewObjects++
		report.NewBytes += f.Size
	}
	if report.DryRun {
		return obj.ID, nil
	}
	src, err := transfer.OpenSource(ctx, root, f.Path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	if src.SHA256 != f.SHA256 || src.Size != f.Size || src.Mtime != f.Mtime {
		return "", transfer.ErrSource
	}
	newObj, err := r.e.Upload(ctx, src, dir.ID, f.SHA256, existing)
	if err != nil {
		return "", err
	}
	children[f.SHA256] = newObj
	return newObj.ID, nil
}
