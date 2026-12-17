package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"qbackup/internal/drive"
	"qbackup/internal/state"
)

type job struct {
	ExpectedUID string   `json:"expected_uid,omitempty"`
	Account     string   `json:"account"`
	Source      string   `json:"source"`
	Remote      string   `json:"remote"`
	Exclude     []string `json:"exclude"`
}

type config struct {
	Workers   int            `json:"workers"`
	Retries   int            `json:"retries"`
	Chunk     int64          `json:"chunk_bytes"`
	Rate      int64          `json:"bytes_per_second"`
	Chrome    string         `json:"chrome"`
	Timeout   int            `json:"auth_timeout_seconds"`
	Headless  bool           `json:"headless"`
	NoBrowser bool           `json:"no_browser"`
	NoRange   bool           `json:"no_range"`
	Notify    string         `json:"notify"`
	Jobs      map[string]job `json:"jobs"`
}

func defaults() config { return config{Workers: 4, Retries: 3, Chunk: 8 << 20, Timeout: 180} }

type flags struct {
	config
	home, alias, expected, qrFile, snapshot, only, job                     string
	exclude                                                                []string
	json, help, version, browser, recursive, dry, restart, quiet, progress bool
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }
func usage(msg string) error       { return usageError{msg} }

func loadConfig(home string) (config, error) {
	cfg := defaults()
	name := filepath.Join(home, "config.json")
	st, err := os.Lstat(name)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() > 1<<20 {
		return cfg, errors.New("config.json 须为不可被其他用户写入的普通文件，且不超过 1 MiB")
	}
	b, err := os.ReadFile(name)
	if err != nil {
		return cfg, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return cfg, errors.New("config.json 格式或字段不正确")
	}
	return cfg, nil
}

func (o *flags) flagSet() *flag.FlagSet {
	f := flag.NewFlagSet("qbackup", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&o.home, "home", o.home, "")
	f.StringVar(&o.alias, "account", "", "")
	f.StringVar(&o.alias, "a", "", "")
	f.StringVar(&o.expected, "expect-uid", "", "")
	f.BoolVar(&o.json, "json", false, "")
	f.BoolVar(&o.version, "version", false, "")
	f.BoolVar(&o.help, "help", false, "")
	f.BoolVar(&o.help, "h", false, "")
	f.IntVar(&o.Workers, "workers", o.Workers, "")
	f.IntVar(&o.Retries, "retries", o.Retries, "")
	f.Int64Var(&o.Chunk, "chunk", o.Chunk, "")
	f.Int64Var(&o.Rate, "limit", o.Rate, "")
	f.IntVar(&o.Timeout, "auth-timeout", o.Timeout, "")
	f.StringVar(&o.Chrome, "chrome", o.Chrome, "")
	f.StringVar(&o.Notify, "notify", o.Notify, "")
	f.BoolVar(&o.Headless, "headless", o.Headless, "")
	f.BoolVar(&o.NoBrowser, "no-browser", o.NoBrowser, "")
	f.BoolVar(&o.NoRange, "no-range", o.NoRange, "")
	f.BoolVar(&o.browser, "browser", false, "")
	f.StringVar(&o.qrFile, "qr-file", "", "")
	f.BoolVar(&o.recursive, "recursive", false, "")
	f.BoolVar(&o.recursive, "R", false, "")
	f.BoolVar(&o.dry, "dry-run", false, "")
	f.BoolVar(&o.restart, "restart", false, "")
	f.BoolVar(&o.progress, "progress", false, "")
	f.BoolVar(&o.quiet, "quiet", false, "")
	f.StringVar(&o.job, "job", "", "")
	f.StringVar(&o.snapshot, "snapshot", "latest", "")
	f.StringVar(&o.only, "only", "", "")
	f.Func("exclude", "", func(v string) error { o.exclude = append(o.exclude, v); return nil })
	return f
}

// Standard flag stops at the first positional argument. Normalize once so
// global and command flags work on either side of the command. Preserve --.
func reorder(f *flag.FlagSet, args []string) ([]string, error) {
	var opts, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}
		name, _, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
		v := f.Lookup(name)
		if v == nil {
			return nil, usage("未知选项，请查看 qbackup --help")
		}
		opts = append(opts, a)
		_, boolean := v.Value.(interface{ IsBoolFlag() bool })
		if !hasValue && !boolean {
			i++
			if i >= len(args) || strings.HasPrefix(args[i], "-") {
				return nil, usage("选项 --" + name + " 缺少值，若值以 - 开头请使用等号")
			}
			opts = append(opts, args[i])
		}
	}
	return append(append(opts, "--"), pos...), nil
}

func parse(args []string) (flags, []string, error) {
	o := flags{config: defaults(), home: os.Getenv("QBACKUP_HOME")}
	if o.home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return o, nil, err
		}
		o.home = filepath.Join(user, ".qbackup")
	}
	set := o.flagSet()
	norm, err := reorder(set, args)
	if err != nil {
		return o, nil, err
	}
	if set.Parse(norm) != nil {
		return o, nil, usage("选项值无效，请查看 qbackup --help")
	}
	cmd := set.Args()
	if o.help || o.version || len(cmd) == 0 || cmd[0] == "help" || cmd[0] == "version" {
		return o, cmd, nil
	}
	if o.home == "" {
		return o, nil, usage("状态目录不能为空")
	}
	if err = state.PrivateDir(o.home); err != nil {
		return o, nil, err
	}
	cfg, err := loadConfig(o.home)
	if err != nil {
		return o, nil, err
	}
	o = flags{config: cfg, home: o.home}
	set = o.flagSet()
	if set.Parse(norm) != nil {
		return o, nil, usage("参数不正确")
	}
	allowed := map[string][]string{
		"browser": {"login"}, "qr-file": {"login"}, "recursive": {"ls"}, "R": {"ls"},
		"dry-run": {"backup"}, "exclude": {"backup"}, "job": {"backup"},
		"no-range": {"download", "restore", "resume"},
		"restart":  {"backup", "upload", "download", "restore", "resume"},
		"snapshot": {"show", "restore", "verify"}, "only": {"show", "restore", "verify"},
	}
	set.Visit(func(f *flag.Flag) {
		if list, ok := allowed[f.Name]; ok && !slices.Contains(list, cmd[0]) {
			err = usage(fmt.Sprintf("--%s 不适用于该命令", f.Name))
		}
	})
	if err != nil {
		return o, nil, err
	}
	if o.job != "" {
		j, ok := o.Jobs[o.job]
		if cmd[0] != "backup" || len(cmd) != 1 || !ok || !state.ValidAlias(j.Account) || !filepath.IsAbs(j.Source) || j.Remote == "" {
			return o, nil, usage("请检查任务名、账号、源绝对路径和远端仓库配置")
		}
		if o.alias != "" && o.alias != j.Account {
			return o, nil, state.ErrIdentity
		}
		o.alias = j.Account
		if j.ExpectedUID != "" {
			if o.expected != "" && o.expected != j.ExpectedUID {
				return o, nil, state.ErrIdentity
			}
			o.expected = j.ExpectedUID
		}
		o.exclude = append(j.Exclude, o.exclude...)
		cmd = append(cmd, j.Source, j.Remote)
	}
	if o.expected != "" && (!drive.ValidID(o.expected) || o.expected == "0" || cmd[0] == "accounts") {
		return o, nil, usage("预期 UID 无效，或用于无需认证的账号管理命令")
	}
	if o.alias != "" && !state.ValidAlias(o.alias) {
		return o, nil, usage("账号别名须为 1–64 个字母、数字或 ._-，并以字母或数字开头")
	}
	if o.Timeout < 1 || o.Timeout > 3600 || o.Workers < 1 || o.Workers > 32 || o.Retries < 0 || o.Retries > 12 || o.Chunk < 64<<10 || o.Chunk > 1<<30 || o.Rate < 0 || o.Rate > 1<<50 {
		return o, nil, usage("并发、重试、分片、速度或登录超时参数越界")
	}
	if o.Notify != "" && !filepath.IsAbs(o.Notify) || o.Chrome != "" && !filepath.IsAbs(o.Chrome) {
		return o, nil, usage("浏览器和通知程序须配置绝对路径")
	}
	if o.browser && (o.qrFile != "" || o.NoBrowser) {
		return o, nil, usage("浏览器登录与 --qr-file 或 --no-browser 冲突")
	}
	return o, cmd, nil
}
