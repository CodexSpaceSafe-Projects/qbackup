# 第三方组件

qbackup 的原创实现供本项目使用。这里列出随二进制或离线源码分发的第三方内容。参考仓库的源码未打包进 qbackup，其版本与许可见[调研记录](docs/RESEARCH.md)。

| 组件 | 版本 | 用途 | 许可证 |
|---|---|---|---|
| Go 运行时、标准库及其中的 Go Authors 代码 | 构建工具链 go1.26.12 | 运行时、HTTP、密码库、文件系统 | [BSD-3-Clause](licenses/go.txt) · [Go 专利声明](licenses/go-patents.txt) |
| [github.com/ncruces/go-sqlite3](https://github.com/ncruces/go-sqlite3) | v0.39.0 | database/sql 驱动 | [MIT](licenses/github.com-ncruces-go-sqlite3.txt) |
| [github.com/ncruces/go-sqlite3-wasm/v6](https://github.com/ncruces/go-sqlite3-wasm) | v6.8.35500 | 由 SQLite Wasm 生成的 Go 实现 | [MIT-0](licenses/github.com-ncruces-go-sqlite3-wasm-v6.txt) |
| [github.com/ncruces/julianday](https://github.com/ncruces/julianday) | v1.0.0 | 驱动时间处理 | [MIT](licenses/github.com-ncruces-julianday.txt) |
| [github.com/skip2/go-qrcode](https://github.com/skip2/go-qrcode) | v0.0.0-20200617195104-da1b6568686e | 本机二维码编码 | [MIT](licenses/github.com-skip2-go-qrcode.txt) |
| [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) | v0.51.0 | 平台系统调用 | [BSD-3-Clause](licenses/golang.org-x-sys.txt) |

SQLite 本身为[公有领域软件](https://sqlite.org/copyright.html)。完整许可文本随包保存在 `licenses/`，离线源码包另含 Go 依赖源码及其原始许可。Chrome、Chromium、QEMU 和测试虚拟机内的 Linux 发行版均未随包分发。

夸克及其服务、商标归相应权利人所有。本工具与夸克没有隶属或官方授权关系，不包含第三方账号、登录密钥或共享令牌。
