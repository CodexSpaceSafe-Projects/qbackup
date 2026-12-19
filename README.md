# qbackup

个人使用的夸克网盘命令行备份工具。Go 单文件程序，内置 SQLite。目标系统是 Debian Linux（amd64、arm64）与 Apple Silicon macOS（arm64）。

**当前为个人验证版。** 夸克 Web/PC 接口没有本项目可依赖的稳定性承诺。已在一个真实账号上用 10 MiB 样本完成扫码登录、上传、下载、增量备份和两版恢复。账号接口短暂缺失 UID 等异常分支使用本地测试验证。正式依赖之前，请先用小样本做[实盘验收](#实盘验收)，保留独立的第二份备份。

## 数据如何保存

- `upload`、`download` 用于普通文件和目录。保留原名，同名内容冲突时停止，不会覆盖本地或云端文件。
- `backup` 将内容按 SHA-256 去重保存。每次扫描会读取文件内容，首次全量，之后只上传缺少的对象和有变化的快照清单。备份目录在网盘里显示为摘要对象。使用 `show` 查看原始路径，使用 `restore` 还原目录结构。
- 新上传、秒传及新认领的对象都会完整下载回读，确认 SHA-256 后才发布清单。这会占用下行带宽。已确认且元数据一致的对象可复用。`verify` 可独立全量复查。
- 每份清单都能独立恢复。空目录和空文件直接记录在清单中。本地删除只会影响下一份清单，旧对象和历史版本继续保留。工具没有云端删除或自动清理历史的命令。请留意网盘容量。
- **备份内容和清单未做客户端加密**。文件内容和原始相对路径对网盘服务可见。本机加密保护的是会话、上传凭据、断点元数据与任务参数。详见[安全与恢复](docs/SAFETY.md)。

## 安装

### 使用发布包

从 [GitHub Releases 最新版](https://github.com/CodexSpaceSafe-Projects/qbackup/releases/latest) 将对应平台的压缩包和同一版本的 `SHA256SUMS` 下载到空目录中，先校验再解压。Linux 示例以 amd64 为例，ARM 机器选择 `linux-arm64`。下列命令使用 Bash 或 Zsh。

```sh
pkg=$(awk '/-linux-amd64[.]tar[.]gz$/ {print $2}' SHA256SUMS)
grep -F -- "$pkg" SHA256SUMS | sha256sum -c - && tar -xzf "$pkg"
cd qbackup
mkdir -p "$HOME/.local/bin"
install -m 0755 qbackup "$HOME/.local/bin/qbackup"
export PATH="$HOME/.local/bin:$PATH"
qbackup --version
```

Apple Silicon 使用以下命令。构建产物未经 Apple 开发者签名或公证。如果系统限制执行，可直接在本机从离线源码构建。

```sh
pkg=$(awk '/-darwin-arm64[.]tar[.]gz$/ {print $2}' SHA256SUMS)
grep -F -- "$pkg" SHA256SUMS | shasum -a 256 -c - && tar -xzf "$pkg"
cd qbackup
mkdir -p "$HOME/.local/bin"
install -m 0755 qbackup "$HOME/.local/bin/qbackup"
export PATH="$HOME/.local/bin:$PATH"
qbackup --version
```

将 PATH 设置放入常用的 shell 配置文件即可长期使用。程序需要系统 CA 证书，不需要 sqlite3 命令、Node、Python 或 C 编译器。扫码登录不依赖浏览器。需要浏览器登录或自动恢复时，Debian 可安装 `chromium`，macOS 可安装 Google Chrome 或 Chromium。

### 从源码构建

使用 Go 1.26 或更高版本。本次用 Go 1.26.12 验证。进入源码根目录，执行以下命令。

```sh
go version
go test ./...
mkdir -p build
CGO_ENABLED=0 go build -trimpath -buildvcs=false -o build/qbackup ./cmd/qbackup
mkdir -p "$HOME/.local/bin"
install -m 0755 build/qbackup "$HOME/.local/bin/qbackup"
export PATH="$HOME/.local/bin:$PATH"
```

发布的 `source.tar.gz` 已附带 `vendor/`。有兼容的本地 Go 工具链时可设置 `GOTOOLCHAIN=local GOPROXY=off` 离线运行。发布包使用随包依赖构建。希望重建同一程序时，请在解压的源码目录中用 Go 1.26.12 执行 `make build VERSION=版本号`（去掉发布标签开头的 `v`），再用 `cmp` 核对。Git 工作树默认通过 `go.mod` 和 `go.sum` 获取依赖。`make check` 运行 vet 和测试，`make package` 生成三种平台的二进制包、离线源码和校验清单。

### 自动发布

每次向任一分支推送后，[GitHub Actions](https://github.com/CodexSpaceSafe-Projects/qbackup/actions/workflows/release.yml) 会针对该次推送的最后一个提交运行静态检查、测试和离线验收，生成三个平台的程序包、含依赖的源码包及 `SHA256SUMS`。测试使用本地服务，无需网盘凭据。

默认分支发布正式版，其他分支发布预发行版。标签形如 `v0.1.2-build.12.g0123456789ab`，包含构建序号和提交短哈希。推送标签和删除分支不会触发发布。可在 [全部版本](https://github.com/CodexSpaceSafe-Projects/qbackup/releases) 中查找历史构建。

## 首次使用

状态目录默认是 `~/.qbackup`，支持 `QBACKUP_HOME` 或 `--home`。每台机器使用独立的本地目录，勿放到网盘同步目录、网络挂载或多人共享目录。

```sh
# 使用夸克 App 扫描当前控制终端内的二维码
qbackup login -a personal
qbackup accounts
qbackup -a personal auth check
qbackup -a personal quota

# 先看计划，按需排除目录和文件，再真正备份
qbackup -a personal backup "$HOME/Documents" /Backups/documents \
  --exclude '.git/' --exclude '*.tmp' --dry-run
qbackup -a personal backup "$HOME/Documents" /Backups/documents \
  --exclude '.git/' --exclude '*.tmp' --progress

# 验证可恢复性。首次恢复建议选用全新的空目录
qbackup -a personal snapshots /Backups/documents
qbackup -a personal verify /Backups/documents
qbackup -a personal restore /Backups/documents "$HOME/qbackup-restore-check"
```

**一个备份源对应一个专用仓库目录。** 不要把两个不同来源交替备份到同一个仓库，也不要从两台机器同时写入同一仓库。备份普通目录时记录其内部相对路径，恢复时把内容直接放到给定目录。备份单个文件时会保留文件名。

### 登录与账号

```sh
# 另一账号可以走浏览器登录
qbackup login --browser -a family
qbackup accounts use personal
qbackup -a family --json quota
qbackup -a personal auth refresh

# 无控制终端时可指定一个尚不存在的临时 PNG 路径
qbackup -a personal login --qr-file "$HOME/.qbackup/login-once.png"
```

- 别名为 1–64 个 ASCII 字母、数字、点、下划线或短横线，首字符必须是字母或数字。首次登录未指定别名时使用 `default`。之后未指定 `-a` 时使用默认账号。
- 扫码、浏览器登录、重新启动或更新会话时，如果网盘已授权、主账号接口正常响应但暂缺 UID，程序会保留临时 Cookie，默认分别等待 1、2、4 秒再核验。只复查身份，不重复换票或写入。每轮核验最多复查 5 次，取决于 `--retries`，设为 0 可关闭。登录时还受 `--auth-timeout` 限制。
- 只接受服务端返回的真实 UID。无法获得 UID、UID 改变或与其他别名冲突都会停止。可使用 `--expect-uid '已核实的UID'` 额外限制首次登录或单次操作。UID 请从 `accounts` 核对。
- `auth check` 只检查，不启动浏览器。`auth refresh` 主动尝试换发下载 Cookie，若服务未换发则重新验证当前登录，输出会说明是否获取到新 Cookie。
- 其他操作遇到明确的登录拒绝时，会尝试启动本账号专用的 Chrome/Chromium，成功后接着执行。浏览器仅在需要时启动，用完关闭。无图形会话的 Linux 或指定 `--headless` 时最多尝试 20 秒。扫码、二次验证仍须本人完成。无人值守时保留任务，登录后执行 `resume`。
- `--no-browser` 禁用自动浏览器。`--chrome /绝对路径` 指定可执行文件。`--auth-timeout 180` 设置登录等待秒数。不要用命令行或聊天发送 Cookie、密码、二维码、整个状态目录或已签名的 URL。

### 文件管理

```sh
qbackup ls /
qbackup --json ls -R /Pictures
qbackup stat /Pictures/photo.jpg
qbackup mkdir /Documents/2026
qbackup upload "$HOME/Documents/report.pdf" /Documents/2026
qbackup download /Pictures "$HOME/Downloads"
qbackup stat 'id:文件FID'
qbackup mkdir 'id:父目录FID/新建目录'
qbackup download 'id:文件FID' "$HOME/Downloads"
```

远端路径必须以 `/` 或 `id:` 开始，根目录 ID 为 `0`。`upload` 和 `download` 的第二个参数均为父目录。传入目录时会保留该目录的名字，下载网盘根目录时直接写入给定目录。`ls` 默认只查一层。批量操作如遇错误会停止，重新运行可核对并复用已有结果。

### 历史版本

```sh
qbackup snapshots /Backups/documents
qbackup show /Backups/documents --only '合同'
# 把第一列的完整 ID 填到下面
snapshot='完整快照ID'
qbackup show /Backups/documents --snapshot "$snapshot"
qbackup verify /Backups/documents --snapshot "$snapshot"
qbackup restore /Backups/documents "$HOME/old-copy" \
  --snapshot "$snapshot" --only '合同/原件.pdf'
```

`--snapshot` 省略时选择最新快照。`--only` 是相对于备份源的准确路径，选择目录时会包含其子树。恢复保留相对路径，不扁平化。历史版本不会覆盖当前文件，请恢复到其他目录。

### 传输与故障恢复

```sh
qbackup --workers 4 --limit 8388608 --retries 3 --progress upload ./data /Incoming
qbackup -a personal tasks
qbackup -a personal resume 任务ID
```

- `--workers` 是单个文件的并发分片数，默认 4，范围 1–32。若预上传返回更低的正整数 `metadata.part_thread`，按该上限执行。目录内的文件依次处理。多个账号可各自启动一个进程。同一账号的活动任务有进程锁，可另行查看 `tasks`。
- `--limit` 为进程传输总限速，单位 B/s，默认 0 不限。`--chunk` 是下载分片字节数，默认 8 MiB，支持 64 KiB 到 1 GiB。`--no-range` 强制从零开始串行下载，可用于不兼容 Range 的服务器。上传按服务端分片规格执行。`--retries` 默认 3，范围 0–12。
- 进度和提示发到标准错误。交互终端默认显示进度，`--progress` 强制显示，`--quiet` 关闭进度和普通提示。`--json` 将成功结果或失败对象写入标准输出。开始执行持久化任务后，失败输出含任务 ID。
- 断网、进程被杀或重启后，用原账号执行 `resume` 或重新运行同一条命令。任务不是后台进程，系统定时器会在下次触发时重新执行。`resume` 使用当前传输参数，恢复和校验会沿用已选定的快照。
- 遇到无法确认是否已提交的写入时，先检查云端和剩余空间。只有确定目标不存在，才用 `--restart` 重新发起。此选项会放弃本次操作涉及的旧分片，不会允许覆盖。服务端无法续传时的处理见[传输协议](docs/PROTOCOL.md)。

### 排除规则、定时运行和通知

`--exclude` 可重复。单段模式匹配任意层的名称，含 `/` 的规则按源目录相对路径匹配。开头的 `/` 锚定根，结尾的 `/` 只匹配目录。`*`、`?`、`[a-z]` 按路径段匹配，独立的 `**` 跨零到多层。请在 shell 中加单引号。默认跳过符号链接、特殊文件、`.qbackup` 和可识别的本工具状态目录以及自身下载临时文件。

复制 [配置示例](examples/config.json) 到 `~/.qbackup/config.json`，按实际情况修改账户、绝对路径和仓库。任务的可选 `expected_uid` 建议填入核对后的 UID 字符串。无需在配置文件填写密码或 Cookie。

```sh
mkdir -p "$HOME/.qbackup"
chmod 700 "$HOME/.qbackup"
# 仅在配置尚不存在时安装示例
test -e "$HOME/.qbackup/config.json" || install -m 600 examples/config.json "$HOME/.qbackup/config.json"
# 编辑 config.json 后检查
qbackup backup --job documents --dry-run
```

[定时与通知说明](docs/SCHEDULING.md) 包括 Debian 的 systemd 用户定时器、macOS 的 launchd 示例、并发任务及失败事件。示例不会自动安装或启用。

## 实盘验收

运行下面的命令会**实际写入当前账号网盘**。脚本在指定父目录下建立唯一测试子目录，上传 10 MiB 的随机数据，验证普通传输、增量备份、排除、空文件、本地删除、历史和最新版本恢复。云端测试目录会保留，由本人决定何时清理。先检查当前 UID，确认账号、带宽和剩余空间。

```sh
qbackup -a personal auth check
QBACKUP_BIN="$HOME/.local/bin/qbackup" sh scripts/live-smoke.sh personal /qbackup-acceptance
```

仅当这一步成功、自己实际比对过恢复文件，并且了解[风险和恢复流程](docs/SAFETY.md)后，再将需要长期保存的目录加入计划。任何云盘都不宜作为唯一副本。

## 其他文档

- [调研、许可与架构](docs/RESEARCH.md)
- [接口来源、已验证范围和安全降级](docs/PROTOCOL.md)
- [数据布局、安全边界和重装恢复](docs/SAFETY.md)
- [定时运行、并发及故障通知](docs/SCHEDULING.md)
- [测试报告与复现步骤](docs/TESTING.md)
- [第三方组件及许可](THIRD_PARTY_NOTICES.md)
