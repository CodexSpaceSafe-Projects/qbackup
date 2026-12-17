# 定时备份与失败通知

[返回使用说明](../README.md) · [配置示例](../examples/config.json) · [故障处理](SAFETY.md)

qbackup 每次运行只执行一次任务。系统调度器可以在重启、关机错过触发时间或上一次异常退出后再次调用它。同一账号在同一状态目录下有进程锁。不同账号可以并行运行。同一账号的多个任务请错开时间，或用本地脚本按顺序执行。

## 设置任务

以下操作使用普通用户，默认程序路径为 `~/.local/bin/qbackup`。在解压后的 qbackup 目录运行安装命令。首次运行先参照 [README](../README.md) 进行小样本验收。不要用 root 身份启动浏览器或定时器。

```sh
umask 077
mkdir -p "$HOME/.local/bin" "$HOME/.qbackup"
chmod 700 "$HOME/.qbackup"
test -e "$HOME/.qbackup/config.json" || \
    install -m 600 examples/config.json "$HOME/.qbackup/config.json"
install -m 700 examples/qbackup-notify "$HOME/.local/bin/qbackup-notify"
"$HOME/.local/bin/qbackup" accounts
```

编辑 `~/.qbackup/config.json`，按实际用户名、账号和路径替换下例的占位值。UID 必须为字符串。任务名称与 systemd 实例名保持相同，建议只使用英文字母、数字、短横线和下划线。

```json
{
  "workers": 4,
  "retries": 3,
  "chunk_bytes": 8388608,
  "bytes_per_second": 8388608,
  "auth_timeout_seconds": 180,
  "headless": false,
  "no_browser": false,
  "chrome": "",
  "notify": "/home/alice/.local/bin/qbackup-notify",
  "jobs": {
    "documents": {
      "account": "personal",
      "expected_uid": "替换成核实后的UID",
      "source": "/home/alice/Documents",
      "remote": "/Backups/documents",
      "exclude": [".git/", "*.tmp", "**/cache/", "/private/"]
    }
  }
}
```

- 状态目录可用 `--home` 或 `QBACKUP_HOME` 指定。配置从该目录加载，命令行传输参数优先。文件大小最多 1 MiB，未知字段会被拒绝。源、浏览器程序及通知脚本使用绝对路径，不展开 `~`、`$HOME` 或 shell 表达式。
- `expected_uid` 可以省略。定时任务推荐填入已核实的 UID，以便重装或误用别名时仍能拒绝写入错误账号。任务显式选择 `account`，与 `accounts use` 无关。附加的 `--exclude` 会和配置规则合并。
- `workers` 是单个文件的并发分片数。`bytes_per_second` 限制单进程文件数据的合计速率，包含重传和回读，不包含协议头、API 请求和浏览器流量。`no_range` 设为 true 会对下载和恢复禁用分片。两个账号各设 8 MiB/s 时，同时运行的合计可达到约 16 MiB/s。
- 先检查源盘是否挂载，再预演、手工首次提交、验证和恢复。`--dry-run` 会读取本地内容和远端索引，可能更新已验证的会话。不会创建云端目录、上传对象或写入新的持久化任务。请留意排除规则造成的历史保留计数。

```sh
export PATH="$HOME/.local/bin:$PATH"
qbackup -a personal auth check
qbackup -a personal quota
qbackup backup --job documents --dry-run
qbackup backup --job documents --progress
qbackup -a personal verify /Backups/documents
qbackup -a personal restore /Backups/documents "$HOME/qbackup-check"
```

## Debian systemd 用户定时器

示例文件为 [服务](../examples/systemd/qbackup@.service) 和 [定时器](../examples/systemd/qbackup@.timer)。以下命令会真的启用定时备份。确认任务和小样本验收均成功后再运行。若已修改过同名模板，先保留原配置并比较差异。

```sh
mkdir -p "$HOME/.config/systemd/user"
install -m 0644 examples/systemd/qbackup@.service "$HOME/.config/systemd/user/"
install -m 0644 examples/systemd/qbackup@.timer "$HOME/.config/systemd/user/"
systemctl --user daemon-reload
systemd-analyze --user verify "$HOME/.config/systemd/user/qbackup@.service" \
  "$HOME/.config/systemd/user/qbackup@.timer"
systemctl --user enable --now qbackup@documents.timer
systemctl --user list-timers 'qbackup@*'
```

每天本地时间 03:15 起随机延迟 0–10 分钟。`Persistent=true` 会在定时器重新启动时补一次错过的触发。服务运行期间没有固定完成时限。网络类退出码 8 及异常终止会触发 15 分钟后的重试，启动频率限制为两小时内最多三次。账号冲突、容量不足和需要人工处理的错误等到下次运行或人工处置。下次运行重新扫描源、验证已有对象并尝试复用未完成的分片。

无人登录的服务器若需持续运行用户服务，可先检查 `loginctl show-user "$USER" -p Linger`，按需由管理员启用 `loginctl enable-linger 用户名`。保持家目录可访问。独立挂载可在用户服务的 drop-in 中添加 `ConditionPathIsMountPoint=` 并填写挂载点，或维护一个本地标记文件配合 `ConditionPathExists=`。条件不满足会跳过服务，需另外监控挂载状态。

```sh
# 立即写入一次并查看日志
systemctl --user start qbackup@documents.service
systemctl --user status qbackup@documents.service
journalctl --user -u qbackup@documents.service -n 60 --no-pager
```

另一账号的独立任务，在配置及预演完成后才启用。

```sh
systemctl --user enable --now qbackup@photos.timer
```

停用时运行下面的命令。已在运行的服务可单独停止。

```sh
systemctl --user disable --now qbackup@documents.timer
systemctl --user stop qbackup@documents.service
```

服务传入 `--headless`。若独立浏览器不能自动恢复，需要本人在有图形会话的环境中运行 `qbackup login --browser -a personal`，或在终端运行 `qbackup login -a personal` 扫码。验证后查 `qbackup -a personal tasks`，再运行 `qbackup -a personal resume 任务ID`。也可以重新启动原服务。达到重启频率上限时先排除故障，再执行 `systemctl --user reset-failed qbackup@documents.service`。

## macOS Apple Silicon

示例为 [launchd 用户代理](../examples/macos/local.qbackup.documents.plist)。先将副本中所有 `/Users/alice` 替换为本机家目录，并在配置里改好源目录和通知程序路径。plist 不会执行 shell 变量替换。若系统要求授权访问文稿、桌面或外置卷，请使用本机的隐私设置授予必需权限。此示例需要用户登录会话。

```sh
mkdir -p "$HOME/Library/LaunchAgents"
agent="$HOME/Library/LaunchAgents/local.qbackup.documents.plist"
install -m 0600 examples/macos/local.qbackup.documents.plist "$agent"
# 在这一步用编辑器完成绝对路径替换
plutil -lint "$agent"
launchctl bootstrap "gui/$(id -u)" "$agent"
launchctl print "gui/$(id -u)/local.qbackup.documents"

# 查看一次运行的结果
tail -n 30 "$HOME/.qbackup/launchd.log" "$HOME/.qbackup/launchd.err"
```

需要停用时执行下列命令。

```sh
launchctl bootout "gui/$(id -u)" "$agent"
```

示例每天 03:15 启动，实际唤醒和补跑取决于 macOS 及用户会话。请管理日志大小和访问权限。本次仅校验了 plist 结构与交叉编译产物，未在 macOS 上启动服务。

## 通知与返回码

`--notify /绝对路径` 或 `config.json` 的 `notify` 指向本机可信可执行程序。qbackup 直接调用它，顺序传递三个独立参数 `事件名`、`账号别名`、`任务ID`。开始记录任务前 ID 可为空。通知不会收到完整错误、文件清单、签名 URL 或 Cookie。仅传入精简的 PATH、HOME、LANG，最长等待约 15 秒。通知失败不会掩盖原任务的退出码。不要依赖继承环境传送秘密。

[通知脚本](../examples/qbackup-notify) 在 Linux 使用本机 logger，有用户消息总线及 `notify-send` 时再发桌面通知。macOS 使用系统通知。无桌面的机器可自行接入已有监控程序。脚本默认不对外发送消息。进程被 SIGKILL、机器断电或配置无法解析时，程序本身无法保证发出通知，请同时检查系统服务日志和最近一次成功快照的时间。

| 退出码 | 事件 | 含义 |
|---|---|---|
| 0 | `completed` | 成功，不发送完成通知 |
| 1 | `failed` | 其他故障，包括协议不兼容，查本地诊断 |
| 2 | `usage` | 参数或用法错误，不触发通知 |
| 3 | `auth_required` | 需要登录或验证 |
| 4 | `identity_error` | UID 缺失或不匹配，拒绝继续 |
| 5 | `safety_stop` | 源变化、摘要错误、路径或同名冲突、提交结果未知等 |
| 6 | `disk_full` 或 `cloud_full` | 本地磁盘或网盘不足 |
| 7 | `busy` | 该账号正执行另一个任务 |
| 8 | `network_error` | 重试预算耗尽或下载链接持续失效 |
| 130 | `interrupted` | 收到中断或终止信号后退出，不触发通知 |

已识别账号的失败会触发对应事件，交互验证等待时也可能提前发送一次 `auth_required`。同一进程中相同事件只发送一次。`--json` 的失败对象包含 `error`、`message`、`exit` 和 `task_id`，提示及进度在标准错误流。日志中的文件名、UID 和仓库标识同样需要保护。
