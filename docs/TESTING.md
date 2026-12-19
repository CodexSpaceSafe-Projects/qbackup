# 测试报告与复现步骤

[返回使用说明](../README.md) · [接口验证边界](PROTOCOL.md) · [恢复演练](SAFETY.md)

验证日期为 2026-12-17。宿主环境为 Debian 13 amd64，主构建工具链为 Go 1.26.12。另在本机使用 Go 1.27.5 运行常规测试。下列结果适用于本次源码和列出的试验范围。

## 如何理解结果

| 试验环境 | 实际做过的验证 | 未覆盖部分 |
|---|---|---|
| 真实夸克，无账号 | 用 Go 客户端请求二维码令牌，确认未扫描时的等待状态。匿名访问账号、目录、配额、配置均未获得已登录身份。命令行二维码 PNG 为 0600，超时返回 3，PNG 被清理，账号列表为空 | 未扫码确认，未得到真实账号 UID，未真实执行换票、续期、建目录、上传、下载、备份、恢复或耗尽配额 |
| 真实夸克，单个已授权账号 | 扫码换票、核对 UID、重新启动后检查登录和容量。10 MiB 随机样本的上传、下载、增量备份、两版恢复与逐字节比对 | 首次缺少 UID 时未记录原始响应，无法确定当时的接口状态。未实测长期续期、断电、满额或跨账号切换 |
| 真实 Linux Chromium 156 | 用独立临时 profile 和调试管道启动、关闭、重开浏览器，使用专用测试 Cookie 检查跨 profile 隔离及持久化 | 未读取用户日常浏览器、未验证夸克真实的二次验证及登录行为 |
| 测试 HTTP 服务及测试专用传输层 | 在本机运行实际 CLI 逻辑、SQLite、文件系统读写、摘要运算、分片及故障恢复。部分测试通过本机 TCP 主动断开连接，部分直接注入响应 | 服务端行为由测试控制，不代表夸克实盘兼容或真实网速 |
| QEMU 10.0.13 系统虚拟机 | Debian Linux 6.12.117 cloud-amd64，磁盘为独立 raw ext4，突然终止虚拟机并重启。真实 tmpfs 写满后扩容 | 使用测试数据源，虚拟机无网卡。未对物理主机拔电，无法覆盖硬盘固件和设备断电缓存行为 |
| 平台与调度 | Linux amd64 原生执行。Linux arm64 用 QEMU 用户态执行大部分测试。Darwin arm64 交叉编译。systemd 用户单元静态验证，plist 结构解析 | 未在 Apple Silicon 真机运行，未验证 Gatekeeper、钥匙串、launchd 调度以及真实用户系统服务的定时触发 |

## 关键故障矩阵

以下场景已通过对应的自动化检查。测试文件位于 `internal/cli`、`internal/drive`、`internal/state`、`internal/browser`、`internal/backup` 和 `internal/transfer`。生产命令无演示账号、测试服务器开关或伪造成功路径。

| 需求 | 注入或实际故障 | 通过条件与定位 |
|---|---|---|
| 断网 | 本机 HTTP 服务在 PUT 或 Range 传输期间断开连接、短响应、丢失完成响应 | 保留收据，只补缺片或核实已完成写入，完成请求不重复。`TestUploadFailureRecovery`、`TestDownloadFailureRecovery` |
| 断电和重启 | 在第一片数据同步且 SQLite 收据提交后，对 QEMU 进程送 SIGKILL，不执行客户机 sync 或关机 | 同一张未干净卸载的 ext4 盘重启后识别任务并复用第一片，最终逐字节一致。`TestPowerGuest` |
| 进程强杀 | 父进程强制终止正在下载或上传的真实 Go 测试子进程，随后重新打开数据库 | 未发布半文件。未损坏的第一片不重传，破坏暂存数据时会补取。上传恢复向测试服务列举分片。`TestSIGKILL`、`TestSIGKILLUpload` |
| Cookie 失效 | 返回 HTTP 401、显式鉴权错误、成功写入同时使会话到期、无可用浏览器 | 单次恢复后继续任务，不重复已接受的写入。人工介入时保留任务。`TestReauthenticationAndRotation`、`TestExpiredCookieAfterAcceptedWrite`、`TestRecoverDuringUpload`、`TestResumableWhenBrowserMissing` |
| 扫码后缺少 UID | 模拟 UID 延迟 5 秒、始终缺失、变成其他账号、授权拒绝、响应异常和超时 | 只换票一次。复查沿用本次会话，超时保留 UID 缺失的原因，失败不覆盖已有会话。`TestQRIdentity` |
| 登录后缺少 UID | 启动、浏览器回调、会话刷新、下载或已接受的写请求触发核验。模拟备用账号接口异常、Cookie 变化和临时网络错误 | 补查身份并核对原 UID。写入只提交一次。失败保留原会话，网络错误单独报告。`TestSessionUIDRetry`、`TestSessionCheckFailures` |
| 浏览器会话 | 临时 Chromium 配置中的账号路径 Cookie、等待 UID 超时、会话过期 | 可读取特定路径的 Cookie，区分等待 UID 与登录过期。`TestChromiumPipe`、`TestLoginTimeout` |
| 账号切换 | 伪造同名不同 UID、登录返回其他 UID、轮换后 UID 改变、重装后预期 UID 不匹配，同时运行不同账号 | 拒绝错绑和跨账号续传。同账号加锁，不同账号可使用相同路径。`TestWrongUIDStopped`、`TestConcurrentAccounts`、`TestPinnedUIDAfterReinstall`、`TestConcurrentRotation` |
| 上传中源变化 | 上传一片后改写、相同长度和时间戳但不同内容、替换 inode | 拒绝混合内容，后续重新计算指纹。`TestSourceReplacedOrChangedInPlace` 和 `TestUploadFailureRecovery` |
| 磁盘空间不足 | 虚拟机中把目标 tmpfs 限制为 112 KiB，写入实际触发 ENOSPC，再扩到 8 MiB | 返回 `disk_full`，目标路径未出现半文件，扩容后跳过已确认片。`TestPowerGuest` |
| 云端空间不足 | 测试服务注入预上传配额拒绝，随后解除。没有写满真实网盘 | 返回 `cloud_full`，本地通知收到正确事件，失败时不发布快照。恢复容量后可继续。`TestNoSnapshotOnFailureAndNotification` |
| 重装后恢复 | 删除临时测试状态目录、密钥和 SQLite，以同 UID 新别名重新建库，旧备份仅留在测试服务 | 恢复历史版本、已删除内容、空目录和空文件，未改动部分不再上传。`TestRepositoryReinstallAndHistory`、`TestEmptyBackupWithoutStorageObject` |
| 下载链接失效、服务缺少续传能力 | 过期链接、忽略 Range、区间错位、没有版本标记、禁止 ListParts、上传会话消失 | 重新取链，完整串行降级或安全停止。检查 `--no-range`，以及同会话重发或重开上传。`TestNoValidatorFallback` 和传输恢复测试 |
| 完整性和本地冲突 | 错误 ETag、损坏清单或对象、仅 ETag 的下载中途改写磁盘、暂存文件被替换、符号链接、竞争创建目标、两个路径指向同一 inode | 错误版本不会被发布到恢复目标，现有内容保留。`TestETagOnlyDiskVerification`、`TestRefuseReplacedStaging`、`TestPublishDuringRace`、`TestDestinationAliasCollision`、`TestExplicitRecoveryWithDamagedNeighbor` |
| 并发与断点 | 服务声明 1、2 或未声明并发上限，用户给 3。恢复期间产生一份更新快照 | 实测同时进入 PUT 请求的峰值依次为 1、2、3。重跑中断恢复和 `resume` 均沿用原快照。`TestServerWorkerLimit`、`TestPinnedRestoreAcrossNewSnapshot`、`TestSameRestoreCommandKeepsSnapshot` |
| 凭据和隐私 | 检查 SQLite、WAL、SHM 是否有已知测试秘密明文，交换两个账号的密文，构造跨域重定向 | 测试标记未在输出及状态中以明文出现。拒绝换位密文和不可信地址。`TestIsolationAndDurability`、`TestSIGKILLUpload`、`TestTrustedTransfersAndRedirects`、`TestSkipCurrentAndRetiredState` |

这些检查覆盖指定的失败点，无法证明所有断电时序、并发竞争或服务协议变化都已穷尽。恢复演练仍然重要。

## 常规复现

在源码根目录运行。默认测试会使用本机回环地址、临时目录和子进程，不需要夸克账号。本次在启用 Chromium 与离线验收脚本测试时，对 `internal` 各包合并测得语句覆盖率 78.4%。发布的源码压缩包自带 vendor，可加 `GOPROXY=off GOTOOLCHAIN=local`。

```sh
make check
go test -race -count=1 ./...
go test -count=3 -run 'TestSIGKILL|TestUploadFailureRecovery|TestDownloadFailureRecovery' ./internal/cli
mkdir -p build
go test -count=1 -coverpkg=./internal/... -coverprofile=build/cover.out ./...
go tool cover -func=build/cover.out
```

`-race` 需要本机支持和 C 编译器。发布用的程序以 `CGO_ENABLED=0` 构建。依赖模块校验使用 `go mod verify`。本次对源码执行了 `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...`，当次未报告可达的已知漏洞。该工具会访问漏洞数据库，不能排除未知问题。

```sh
# 两项模糊测试各自有独立时间预算
go test -run='^$' -fuzz=FuzzManifest -fuzztime=20s ./internal/backup
go test -run='^$' -fuzz=FuzzRemotePath -fuzztime=15s ./internal/drive

# 显式启用本机 Chromium 隔离测试，需要可执行的 Chromium 或 Chrome
QBACKUP_TEST_CHROME=1 go test -count=1 -v ./internal/browser

# 在本机 HTTP 服务上跑验收脚本，不会连接真实网盘
QBACKUP_TEST_SCRIPT=1 go test -count=1 -v -run '^TestLiveScriptOffline$' ./internal/cli

# 大文件测试，需要至少约 650 MiB 临时空间及构建缓存空间
QBACKUP_TEST_LARGE=1 go test -count=1 -v -run '^TestLargeTransfer$' ./internal/cli

# 可选匿名联网，只验证未登录响应、令牌及等待扫码。不会打印令牌
QBACKUP_TEST_PUBLIC=1 go test -count=1 -v -run '^TestPublicHandshake$' ./internal/drive
```

大文件用例生成 629,145,637 字节的稀疏零文件，用四个并发工作线程、4 MiB 分片流式上传到测试接收端，模拟回读并实际写出完整下载文件，逐字节核对结果。检查跨过 512 MiB 后的 SHA-1 上下文高低位。本次单独运行 `CGO_ENABLED=0 go test -c` 产生的测试程序，用 Linux `getrusage(RUSAGE_CHILDREN)` 测到一次最大常驻内存 19,872 KiB。数值随平台及工具链变化，不含文件系统页缓存和在线浏览器开销。

## 复现虚拟机断电与空间耗尽

仅在 Linux 测试环境中使用。脚本创建一次性镜像、嵌入测试程序、启动无网卡的 QEMU，用后删除镜像。不要将真实块设备或自己的备份盘交给测试。宿主机需要 Python 3、Go、`qemu-system-x86_64`、静态 BusyBox、`mke2fs`，还需带内置 ext4 和 virtio_pci 的 x86_64 Linux 内核。本次 Debian cloud 内核的 virtio_blk 是外部模块，使用与内核完全匹配的 `.ko.xz`。

```sh
# 将版本和可读内核镜像路径换成本机实际值
version='6.12.117+deb13-cloud-amd64'
python3 scripts/powercut.py \
  --kernel "/boot/vmlinuz-$version" \
  --module "/usr/lib/modules/$version/kernel/drivers/block/virtio_blk.ko.xz" \
  --busybox /bin/busybox
```

若内核已内置 virtio_blk，省略 `--module`。QEMU 使用 TCG，不要求 KVM 或 root。镜像所在卷需要支持 `cache=none`。本次真实控制台出现以下检查点，首次启动在第一条后被终止，其余来自重启和断言。

```text
QBACKUP-CHECKPOINT-DURABLE
Guest lost power. Booting the same unclean disk.
QBACKUP-RECOVERED-FIRST-RANGE
QBACKUP-ENOSPC-SAFE
QBACKUP-SPACE-RECOVERED
QBACKUP-VM-DONE
PASS: power loss, WAL recovery, ENOSPC and resume
```

## 平台与发布包

```sh
# 在 amd64 Linux 上借助用户态 QEMU 测试 arm64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go test -count=1 \
  -exec=qemu-aarch64 -skip 'TestSIGKILL|TestNoSnapshotOnFailureAndNotification' ./...

make package
(cd dist && sha256sum -c SHA256SUMS)
```

用户态 QEMU 测试跳过需要直接拉起异构子进程的强杀和通知用例，这些用例在 amd64 原生环境运行。macOS 上用 `shasum -a 256 -c SHA256SUMS` 校验全部压缩包。若只下载其中一个包，见[按平台安装](../README.md#安装)。

实盘验收另用 [live-smoke.sh](../scripts/live-smoke.sh)，会向已登录账号的网盘写入测试文件并保留。该脚本的离线演练结果不能代替实盘验收。真实账号验收后，再按[灾难恢复流程](SAFETY.md)使用另一个状态目录恢复历史快照并比对。
