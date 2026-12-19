package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"qbackup/internal/backup"
	"qbackup/internal/browser"
	"qbackup/internal/drive"
	"qbackup/internal/state"
	"qbackup/internal/transfer"
)

var Version = "0.1.2"

type Runtime struct {
	Out, Err  io.Writer
	Transport http.RoundTripper
	Browser   drive.Browser
}

func classify(err error) (int, string) {
	var u usageError
	switch {
	case err == nil:
		return 0, "completed"
	case errors.As(err, &u):
		return 2, "usage"
	case errors.Is(err, drive.ErrAuth) || errors.Is(err, sql.ErrNoRows):
		return 3, "auth_required"
	case errors.Is(err, state.ErrIdentity) || errors.Is(err, drive.ErrNoUID):
		return 4, "identity_error"
	case errors.Is(err, drive.ErrIntegrity) || errors.Is(err, drive.ErrUnsafe) || errors.Is(err, transfer.ErrSource) || errors.Is(err, drive.ErrChanged) || errors.Is(err, drive.ErrConflict) || errors.Is(err, transfer.ErrUncertain):
		return 5, "safety_stop"
	case errors.Is(err, drive.ErrQuota):
		return 6, "cloud_full"
	case errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || strings.Contains(err.Error(), "database or disk is full"):
		return 6, "disk_full"
	case errors.Is(err, state.ErrBusy):
		return 7, "busy"
	case errors.Is(err, drive.ErrRetry) || errors.Is(err, drive.ErrExpired):
		return 8, "network_error"
	case errors.Is(err, context.Canceled):
		return 130, "interrupted"
	}
	return 1, "failed"
}

func (r Runtime) Run(ctx context.Context, args []string) int {
	if r.Out == nil {
		r.Out = os.Stdout
	}
	if r.Err == nil {
		r.Err = os.Stderr
	}
	o, cmd, err := parse(args)
	if err != nil && slices.Contains(args, "--json") {
		o.json = true
	}
	d := &display{out: r.Out, err: r.Err, json: o.json, quiet: o.quiet}
	tty := false
	if f, ok := r.Err.(*os.File); ok {
		if st, e := f.Stat(); e == nil {
			tty = st.Mode()&os.ModeCharDevice != 0
		}
	}
	d.progress = !o.quiet && (o.progress || tty && !o.json)
	n := &notifier{d: d, exe: o.Notify, alias: o.alias, sent: make(map[string]bool)}
	if err == nil {
		var result any
		switch {
		case o.help || len(cmd) > 0 && cmd[0] == "help":
			result = helpText
		case o.version || len(cmd) > 0 && cmd[0] == "version":
			result = "qbackup " + Version
		case len(cmd) == 0:
			result = helpText
		default:
			result, err = r.execute(ctx, d, n, o, cmd)
		}
		if err == nil {
			err = d.print(result)
		}
	}
	if err == nil {
		return 0
	}
	code, event := classify(err)
	if code != 2 && code != 130 && state.ValidAlias(n.alias) {
		n.send(event)
	}
	msg := strings.Map(func(ch rune) rune {
		if unicode.IsControl(ch) {
			return ' '
		}
		return ch
	}, err.Error())
	if d.json {
		_ = json.NewEncoder(d.out).Encode(map[string]any{"error": event, "message": msg, "exit": code, "task_id": n.id})
	} else {
		fmt.Fprintln(d.err, "qbackup:", msg)
		if n.id != "" {
			fmt.Fprintf(d.err, "任务 %s，可执行 qbackup -a %s resume %s\n", n.id, n.alias, n.id)
		}
	}
	return code
}

func checkArgs(cmd []string) error {
	count := len(cmd) - 1
	switch cmd[0] {
	case "accounts":
		if count == 0 || count == 1 && cmd[1] == "list" || count == 2 && cmd[1] == "use" {
			return nil
		}
	case "auth":
		if count == 1 && (cmd[1] == "check" || cmd[1] == "refresh") {
			return nil
		}
	case "login", "quota", "tasks":
		if count == 0 {
			return nil
		}
	case "ls":
		if count <= 1 {
			return nil
		}
	case "stat", "mkdir", "snapshots", "show", "resume", "verify":
		if count == 1 {
			return nil
		}
	case "upload", "download", "backup", "restore":
		if count == 2 {
			return nil
		}
	default:
		return usage("未知命令，请查看 qbackup --help")
	}
	return usage("命令参数不完整或数量不符，请查看 qbackup --help")
}

func (r Runtime) execute(ctx context.Context, d *display, n *notifier, o flags, cmd []string) (result any, err error) {
	if err = checkArgs(cmd); err != nil {
		return nil, err
	}
	for _, arg := range cmd[1:] {
		if arg == "" {
			return nil, usage("路径或参数不能为空")
		}
	}
	db, err := state.Open(o.home)
	if err != nil {
		return nil, err
	}
	defer func() {
		if ce := db.Close(); err == nil && ce != nil {
			err = ce
		}
	}()
	action := cmd[0]
	if action == "accounts" {
		if len(cmd) <= 2 {
			return db.Accounts()
		}
		if !state.ValidAlias(cmd[2]) {
			return nil, usage("账号别名无效")
		}
		if err = db.Use(cmd[2]); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, usage("账号不存在")
			}
			return nil, err
		}
		return db.Account(cmd[2])
	}

	a, err := db.Account(o.alias)
	if errors.Is(err, sql.ErrNoRows) && action == "login" {
		a.Alias = o.alias
		if a.Alias == "" {
			a.Alias = "default"
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("请先执行 qbackup login -a 别名: %w", drive.ErrAuth)
	} else if err != nil {
		return nil, err
	}
	n.alias = a.Alias
	if a.UID != "" && o.expected != "" && a.UID != o.expected {
		return nil, state.ErrIdentity
	}
	lock, err := db.Lock(a.Alias)
	if errors.Is(err, state.ErrBusy) && action == "tasks" {
		return db.Runs(a.UID)
	}
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	// A concurrent first login may have completed after account selection.
	if a.UID == "" {
		if bound, e := db.Account(a.Alias); e == nil {
			a = bound
		} else if !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
	}
	boundUID := a.UID
	if o.expected != "" {
		if a.UID != "" && a.UID != o.expected {
			return nil, state.ErrIdentity
		}
		boundUID = o.expected
	}
	if a.UID != "" {
		if err = db.Interrupted(a.UID); err != nil {
			return nil, err
		}
	}
	if action == "tasks" {
		return db.Runs(a.UID)
	}
	var credentials []byte
	if a.UID != "" {
		if credentials, err = db.Cookies(a); err != nil {
			return nil, err
		}
	}
	br := r.Browser
	timeout := time.Duration(o.Timeout) * time.Second
	if br == nil {
		br = browser.Config{Home: db.Home, Alias: a.Alias, Executable: o.Chrome, Headless: o.Headless, Timeout: timeout, Notify: n.send}.Login
	}
	if o.NoBrowser {
		br = nil
	}
	c, err := drive.New(drive.Options{UID: boundUID, Credentials: credentials, Browser: br, Transport: r.Transport, Notify: n.send, Retries: o.Retries,
		Save: func(uid string, data []byte) error {
			return db.Bind(state.Account{Alias: a.Alias, UID: uid}, data)
		}})
	clear(credentials)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if action == "login" || action == "auth" {
		var rotated *bool
		switch {
		case action == "login" && o.browser:
			err = c.LoginBrowser(ctx)
		case action == "login":
			sub, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			cleanup := func() {}
			err = c.LoginQR(sub, func(link string) error {
				f, e := d.showQR(link, o.qrFile)
				if e == nil {
					cleanup = f
				}
				return e
			})
			cleanup()
		case cmd[1] == "check":
			err = c.Check(ctx, false)
		default:
			var changed bool
			changed, err = c.Refresh(ctx)
			rotated = &changed
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, drive.ErrNoUID) && action == "login" {
				return nil, fmt.Errorf("等待登录超时: %w", drive.ErrAuth)
			}
			return nil, err
		}
		return sessionResult{a.Alias, c.UID(), true, rotated}, nil
	}
	opt := transfer.Options{Workers: o.Workers, Chunk: o.Chunk, Rate: o.Rate, Retries: o.Retries, Restart: o.restart, NoRange: o.NoRange, Notice: d.notice}
	if d.progress {
		opt.Progress = d.progressLine
	}
	e, err := transfer.New(db, c, opt)
	if err != nil {
		return nil, err
	}
	switch action {
	case "upload", "download", "backup", "restore", "verify", "resume":
		return task(ctx, e, n, o, cmd)
	}
	if err = c.Check(ctx, true); err != nil {
		return nil, err
	}
	switch action {
	case "quota":
		return c.Quota(ctx)
	case "ls":
		target := "/"
		if len(cmd) > 1 {
			target = cmd[1]
		}
		start, err := c.Resolve(ctx, target, false)
		if err != nil {
			return nil, err
		}
		items := []listed{}
		err = c.Walk(ctx, start, o.recursive, func(rel string, f drive.Entry) error {
			items = append(items, listed{rel, f})
			return nil
		})
		return items, err
	case "stat", "mkdir":
		f, err := c.Resolve(ctx, cmd[1], action == "mkdir")
		if err != nil {
			return nil, err
		}
		if action == "stat" {
			return c.Info(ctx, f.ID)
		}
		return f, nil
	case "snapshots":
		return backup.List(ctx, e, cmd[1])
	case "show":
		return backup.Show(ctx, e, cmd[1], backup.Selection{Snapshot: o.snapshot, Only: o.only})
	}
	return nil, usage("未知命令")
}

type taskSpec struct {
	Action, Local, Remote, Snapshot, Only string
	Exclude                               []string
}

func task(ctx context.Context, e *transfer.Engine, n *notifier, o flags, cmd []string) (result any, err error) {
	var s taskSpec
	uid := e.Client.UID()
	id := ""
	if cmd[0] == "resume" {
		id = cmd[1]
		if !drive.ValidHash(id, 20) {
			return nil, usage("任务 ID 无效，请执行 tasks")
		}
		if err = e.DB.ReadRun(uid, id, &s); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, usage("未找到该账号的未完成任务")
			}
			return nil, err
		}
	} else {
		s = taskSpec{Action: cmd[0], Snapshot: o.snapshot, Only: o.only, Exclude: o.exclude}
		switch s.Action {
		case "upload", "backup":
			s.Local, s.Remote = cmd[1], cmd[2]
		case "download", "restore":
			s.Remote, s.Local = cmd[1], cmd[2]
		case "verify":
			s.Remote = cmd[1]
		}
		if s.Local != "" {
			s.Local, err = filepath.Abs(s.Local)
			if err != nil {
				return nil, err
			}
		}
		raw, err := json.Marshal(s)
		if err != nil {
			return nil, err
		}
		id = state.Hash(uid, string(raw))[:20]
		// Rerunning the same "restore latest" after a crash must not mix
		// files from an old snapshot with a subsequently published one.
		if s.Action == "restore" && s.Snapshot == "latest" {
			var prior taskSpec
			if readErr := e.DB.ReadRun(uid, id, &prior); readErr == nil {
				if prior.Action != s.Action || prior.Remote != s.Remote || prior.Local != s.Local || prior.Only != s.Only {
					return nil, state.ErrIdentity
				}
				if prior.Snapshot != "" && prior.Snapshot != "latest" {
					s.Snapshot = prior.Snapshot
					if !o.quiet {
						n.d.notice("继续未完成的恢复，沿用快照 " + s.Snapshot)
					}
				}
			} else if !errors.Is(readErr, sql.ErrNoRows) {
				return nil, readErr
			}
		}
	}
	sel := backup.Selection{Snapshot: s.Snapshot, Only: s.Only}
	if !o.dry {
		save := func(status string) error { return e.DB.SaveRun(uid, id, s.Action, status, s) }
		if err = save("running"); err != nil {
			return nil, err
		}
		n.id = id
		defer func() {
			_, status := classify(err)
			if ce := save(status); ce != nil {
				err = errors.Join(err, ce)
			}
		}()
		sel.Pin = func(snapshot string) error { s.Snapshot = snapshot; return save("running") }
	}
	if err = e.Client.Check(ctx, true); err != nil {
		return nil, err
	}
	switch s.Action {
	case "upload":
		return e.UploadTree(ctx, s.Local, s.Remote)
	case "download":
		return e.DownloadTree(ctx, s.Remote, s.Local)
	case "backup":
		return backup.Run(ctx, e, s.Local, s.Remote, backup.Options{DryRun: o.dry, Exclude: s.Exclude})
	case "verify", "restore":
		return backup.Recover(ctx, e, s.Remote, s.Local, sel)
	}
	return nil, errors.New("未知的任务类型")
}
