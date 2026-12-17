package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/skip2/go-qrcode"
	"qbackup/internal/backup"
	"qbackup/internal/drive"
	"qbackup/internal/state"
	"qbackup/internal/transfer"
)

const helpText = `qbackup   夸克网盘个人备份工具

用法  qbackup [通用选项] 命令 [参数] [选项]

账号
  login [-a 别名] [--browser | --qr-file 新文件.png]    默认使用终端扫码
  accounts [list] | accounts use 别名                  列出或设置默认账号
  auth check | auth refresh                           仅检查或主动续期
  quota                                                容量、已用与剩余

文件
  ls [-R] [远端目录]                  默认列出 /
  stat 远端路径                        显示文件详情
  mkdir 远端目录                       递归创建
  upload 本地路径 远端父目录            保留源文件或目录的名字
  download 远端路径 本地父目录          同名不同内容时拒绝覆盖

备份
  backup 本地源 远端仓库 [--exclude 规则]... [--dry-run]
  backup --job 任务名 [--dry-run]      读取状态目录下的 config.json
  snapshots 远端仓库                   最新在前
  show 远端仓库 [--snapshot ID] [--only 相对路径]
  verify 远端仓库 [--snapshot ID] [--only 相对路径]
  restore 远端仓库 本地目录 [--snapshot ID] [--only 相对路径]
  tasks | resume 任务ID                查看任务或继续中断的任务

通用选项
  -a, --account 别名                   使用绑定账号
  --expect-uid UID                     额外核对预期真实 UID
  --home 目录                          默认 $QBACKUP_HOME 或 ~/.qbackup
  --workers 4     --retries 3          分片并发 1–32，重试 0–12
  --chunk 8388608 --limit 0            下载分片字节数，进程总限速 B/s，0 不限速
  --progress | --quiet                 强制进度或安静模式，进度发到标准错误
  --json                               标准输出只写 JSON
  --no-browser | --headless            禁用自动浏览器或使用无界面模式
  --auth-timeout 180 --chrome 绝对路径   登录等待秒数及浏览器程序
  --notify 绝对路径                     调用本地失败通知程序
  --no-range                           禁用分片下载，从头完整读取
  --restart                            明确放弃该次传输的旧分片，仍不覆盖目标
  --help | --version

远端写为 /绝对路径、id:文件ID 或 id:目录ID/子路径。
快照默认 latest。仅备份支持预演。删除本地文件不删除已备份的云端内容。
`

type listed struct {
	Path string `json:"path"`
	drive.Entry
}

type sessionResult struct {
	Alias         string `json:"alias"`
	UID           string `json:"uid"`
	Authenticated bool   `json:"authenticated"`
	Refreshed     *bool  `json:"new_download_cookie,omitempty"`
}

type display struct {
	out, err              io.Writer
	json, quiet, progress bool
	mu                    sync.Mutex
}

func (d *display) notice(s string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.quiet {
		fmt.Fprintln(d.err, s)
	}
}

func (d *display) progressLine(p transfer.Progress) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rate := float64(p.Transferred) / max(p.Elapsed.Seconds(), 0.001)
	fmt.Fprintf(d.err, "%s %q  已确认 %d/%d B  已传输 %d B  %.1f KiB/s\n", p.Action, p.Name, p.Done, p.Total, p.Transferred, rate/1024)
}

func (d *display) print(v any) error {
	if d.json {
		return json.NewEncoder(d.out).Encode(v)
	}
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	switch v := v.(type) {
	case []state.Account:
		for _, a := range v {
			mark := " "
			if a.Default {
				mark = "*"
			}
			line("%s %s\tUID %s", mark, a.Alias, a.UID)
		}
	case state.Account:
		line("默认账号 %s  UID %s", v.Alias, v.UID)
	case sessionResult:
		line("已验证 %s  UID %s", v.Alias, v.UID)
		if v.Refreshed != nil {
			if *v.Refreshed {
				line("已收到新的下载会话 Cookie")
			} else {
				line("现有登录有效，未确认下发新的下载 Cookie")
			}
		}
	case drive.Capacity:
		line("总容量 %d B  已用 %d B  剩余 %d B", v.Total, v.Used, v.Free)
	case []listed:
		for _, f := range v {
			kind := "文件"
			if f.Dir {
				kind = "目录"
			}
			line("%s\t%d\t%s\t%s", kind, f.Size, f.ID, f.Path)
		}
	case drive.Entry:
		line("名称 %s\nFID %s\n父目录 %s\n目录 %t\n大小 %d B\n修改时间 %d ms\nMD5 %s\nSHA1 %s", v.Name, v.ID, v.Parent, v.Dir, v.Size, v.Updated, v.MD5, v.SHA1)
	case transfer.Summary:
		line("文件 %d  目录 %d  跳过 %d  合计 %d B", v.Files, v.Dirs, v.Skipped, v.Bytes)
	case backup.Report:
		if v.DryRun {
			line("备份预演，未写入云端")
		} else if v.Published {
			line("已发布快照 %s", v.Snapshot)
		} else {
			line("没有变化，沿用快照 %s", v.Snapshot)
		}
		line("文件 %d（含空文件 %d）  目录 %d  跳过 %d  新对象 %d (%d B)  复用 %d", v.Files, v.EmptyFiles, v.Directories, v.Skipped, v.NewObjects, v.NewBytes, v.Reused)
		line("新增 %d  修改 %d  本地已移除并保留历史 %d", v.Added, v.Modified, v.Retained)
		for _, x := range v.Changes {
			line("%s\t%s", x.Action, x.Path)
		}
	case []backup.Snapshot:
		for _, s := range v {
			line("%s\t%d B", s.ID, s.Size)
		}
	case []backup.Item:
		for _, x := range v {
			if x.Dir {
				line("目录\t%s/", x.Path)
			} else {
				line("%s\t%d\t%s", x.SHA256, x.Size, x.Path)
			}
		}
	case backup.Recovery:
		line("快照 %s\n文件 %d  目录 %d  唯一对象 %d  合计 %d B", v.Snapshot, v.Files, v.Directories, v.Objects, v.Bytes)
	case []state.Run:
		for _, r := range v {
			line("%s\t%s\t%s\t%s", r.ID, r.Action, r.Status, time.Unix(r.Changed, 0).Format(time.RFC3339))
		}
	case string:
		line("%s", v)
	default:
		return errors.New("未知输出类型")
	}
	_, err := io.WriteString(d.out, b.String())
	return err
}

func (d *display) showQR(link, filename string) (func(), error) {
	q, err := qrcode.New(link, qrcode.Medium)
	if err != nil {
		return nil, errors.New("无法编码登录二维码")
	}
	if filename == "" {
		f, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0)
		if err != nil {
			return nil, errors.New("无可用控制终端，请指定 --qr-file 新文件.png 或 --browser")
		}
		defer f.Close()
		_, err = fmt.Fprintf(f, "请用夸克 App 扫码并确认，不要分享此二维码\n\x1b[97;40m%s\x1b[0m\n", q.ToSmallString(false))
		if err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	data, err := q.PNG(512)
	if err != nil {
		return nil, errors.New("二维码生成失败")
	}
	f, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	st, statErr := f.Stat()
	cleanup := func() {
		if cur, e := os.Lstat(filename); e == nil && st != nil && os.SameFile(cur, st) {
			_ = os.Remove(filename)
		}
	}
	if statErr == nil {
		_, err = f.Write(data)
	} else {
		err = statErr
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		cleanup()
		return nil, err
	}
	d.notice("请使用夸克 App 扫描指定的 PNG 文件。登录退出时将删除该文件。")
	return cleanup, nil
}

type notifier struct {
	d              *display
	exe, alias, id string
	sent           map[string]bool
}

func (n *notifier) send(event string) {
	if n.sent[event] {
		return
	}
	n.sent[event] = true
	if event == "auth_required" {
		n.d.notice("请在账号专用浏览器完成扫码或二次验证。若无人值守，请稍后执行 login 和 resume。")
	}
	if n.exe == "" || !filepath.IsAbs(n.exe) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, n.exe, event, n.alias, n.id)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + os.Getenv("HOME"), "LANG=" + os.Getenv("LANG")}
	cmd.WaitDelay = 2 * time.Second
	if cmd.Run() != nil {
		n.d.notice("本地通知程序执行失败，请检查程序及其权限")
	}
}
