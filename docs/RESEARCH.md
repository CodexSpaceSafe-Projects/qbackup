# 实现调研与设计取舍

2026-12-17 检出并阅读下列十个仓库。链接锁定所读版本。比较范围为个人长期备份会遇到的认证、传输和恢复路径。表中的限制只针对该用途和该版本，不表示上游项目不能用其他办法实现。

| 仓库、版本及许可 | 读过的实现与优点 | 对 qbackup 的启示和限制 |
|---|---|---|
| [A-510/kkpan-cli · cb9c5e6](https://github.com/A-510/kkpan-cli/tree/cb9c5e6dc0dd41577f03468c2edb122d8c11c738) · Apache-2.0 | `quarkpan/auth.go` 给出二维码令牌、轮询、换票和会话预热。`internal/transfer/uploader.go` 支持并发和逐片 ETag。 | `deriveStableUID` 在缺少显式 ID 时使用昵称等信息构造标识，不能证明账号身份。`internal/kkconfig/config.go` 将 Cookie 放进配置。这里要求服务端的真实 UID，凭证单独加密。 |
| [jinhuang712/quark-cli · 9e79df4](https://github.com/jinhuang712/quark-cli/tree/9e79df4afa3457f23ec4a4b18ffdbe7f85cc8e52) · MIT | `src/jar.js`、`session.js` 将 Chrome 个人资料与轻量 HTTP 会话结合，区分请求是否已经发出。`ranged.js` 先探测 Range 再下载。 | 复用单一 profile 不适合多个独立账号。连续前缀无法表达乱序完成的所有分片。此处按账号开浏览器，并持久化每一片。 |
| [mofafengtan/quarkclouddrive-hybrid · 17382d4](https://github.com/mofafengtan/quarkclouddrive-hybrid/tree/17382d42d77fafd6ea70fe997244d41ebca0df62) · 未找到明确的仓库级授权 | `scripts/quark-web-session.py` 通过 config 检查和尝试换发 __puus，`quark-token-refresh.py` 将开放平台令牌维护与 Web 会话分开。 | 依赖多套配置及外部组件，混用 Web FID 与其他 API 的 ID 有转换风险。只研究公开请求行为，不复用脚本、资源、应用密钥或签名逻辑。 |
| [sqslm/quark-drive-cli · 27e754a](https://github.com/sqslm/quark-drive-cli/tree/27e754ac13ef3d1754bcd4f5003b627fb1bef2e8) · MIT | `src/quark_cli/transfer.py` 检查 OSS ListParts 的 Key、UploadId、分片长度和 MD5，显式处理提交不明。`backup.py` 重视 FID 和对象边界。`auth.py` 展示扫码补充会话的流程。 | 该版本上传主循环逐片处理，本地账本不能替代异机恢复所需的完整云端目录树。这里预计算哈希上下文后并发上传，最后写入独立清单。 |
| [ButterFuture/GoQuark · 4f0ca9b](https://github.com/ButterFuture/GoQuark/tree/4f0ca9b5627e9d96390b59fbbc905454076407f7) · AGPL-3.0 | `internal/api/api.go` 使用 desktop/account/userinfo 和 member。`internal/download/urlsource.go` 汇合并发换链，`store_sqlite.go` 持久化下载任务。`internal/output/user.go` 过滤凭证。 | 守护进程、UI、会话策略让部署更复杂。此处每次运行只启动一个 CLI 进程，调度交给系统。 |
| [niuhuan/quarkpan-rs · 41b26b0](https://github.com/niuhuan/quarkpan-rs/tree/41b26b0cd8a03696c4c22bf2c006ad981b6f5d44) · GPL-3.0-only | `libquarkpan/src/upload.rs` 可导出、恢复上传会话。`quarkpan/src/main.rs` 将下一片序号和 ETag 随任务保存。`api.rs` 拒绝续传时返回的普通 200。 | 单个 next_part_number 很难表达并行任务的缺口。只检查 206 也不足以确认返回区间及文件版本。 |
| [i-sync/quark-cli · 9713f53](https://github.com/i-sync/quark-cli/tree/9713f53ebbc25f997caccd5cf0fab785c376b18c) · GPL-3.0-only | 比较了与前一仓库的 `libquarkpan/src/api.rs` 差异。下载显式请求 identity 并关闭自动解压，`quarkcli/src/main.rs` 支持目录任务和 JSON。 | 两者共享大量实现，不能当作两份独立的服务验证。命令行 Cookie 有历史记录和进程参数泄露风险，qbackup 不提供此入口。 |
| [zhangjingwei/kuake_cli · f6eb261](https://github.com/zhangjingwei/kuake_cli/tree/f6eb2619787a18a0d1d15da6604ff546a03399ec) · AGPL-3.0 | `sdk/file.go` 和 `sdk/hash_ctx_test.go` 说明后续分片需要前缀 SHA-1 状态，且累计比特数需拆分高低位。`sdk/download_state.go` 管理临时文件。 | 大分片排队可能增加内存。这里用文件区间读取器，先检查 Go 可导出哈希状态的格式，再构造协议字段。 |
| [OpenListTeam/OpenList · b3061d8](https://github.com/OpenListTeam/OpenList/tree/b3061d87af4a3d1c0cf35f93f1634cd5e5c55f12) · AGPL-3.0 | `drivers/quark_uc/{driver,util,types}.go` 可交叉核对目录、配额、Cookie 换发、预上传、MD5/SHA-1 秒传和 OSS 合并流程。另读 `drivers/quark_open/driver.go` 对照授权边界。 | quark_uc 的 Put 循环在单次调用内重试，无法直接提供跨进程的分片收据。此处只使用 Web/PC 会话，不接入第三方令牌服务。 |
| [rclone/rclone · ef60470](https://github.com/rclone/rclone/tree/ef60470c51e7256375de14f0cf7276f2b32e230a) · MIT | `fs/operations/multithread.go` 按能力选择分块写入，`check.go` 支持回读，`fs/sync/sync.go` 将比较、传输、备份与删除策略分离。 | 通用复制或镜像策略不能直接表达本项目的不可变快照和按 UID 恢复。这里没有同步删除命令，也不依赖 rclone 进程。 |

## 独立实现边界

以上仓库只用于理解接口事实、观察失败模式和比较设计。没有把上游代码、图标、打包产物或密钥复制、链接或作为运行时依赖引入。各仓库许可仍适用于各自原作。外部依赖和随二进制分发的许可见 [第三方声明](../THIRD_PARTY_NOTICES.md)。

## 从调研得到的架构

- `cmd/qbackup` 和 `internal/cli` 处理命令、输出、通知、任务恢复与系统信号。
- `internal/state` 使用 SQLite WAL，状态事务与分片收据分开。账号别名和真实 UID 双向唯一。账号锁仅限制同账号的写入流程。
- `internal/drive` 只处理夸克 Web/PC 和对象存储协议。登录与短 API 请求串行化，数据流独立并发。`internal/browser` 仅控制本工具创建的浏览器配置。
- `internal/transfer` 负责流式读写、限速、续传核对、重试、回读和无覆盖发布。
- `internal/backup` 从云端重建增量比较基线。对象先于清单，快照与 SQLite 生命周期相互独立。

实施顺序为源码调研、身份和本地状态、文件 API、分片传输、快照与恢复、故障测试、交付验证。接口验证级别见 [协议与验证边界](PROTOCOL.md)。
