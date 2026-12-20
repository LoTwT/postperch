# PostPerch

PostPerch Desktop 是一款纯 Go 单栈原生 macOS 消息中转与信息分拣桌面应用（`apps/desktop`），内置单核心 SQLite（Schema v5 + FTS5）、MyGo 原生界面、`moejs` 安全插件沙箱、四款官方内置非预装插件（`github-source`、`imap-source`、`rss-source`、`webhook-target`）以及默认关闭的本地回环外部 MCP 服务。

> 当前处于开发阶段（`apps/desktop/VERSION` 为 `0.0.1-dev.0`），尚未发布正式版本。

## 文档导航

- [文档索引](docs/index.md)：全仓架构、开发、发布与专项规格总目录。
- [架构说明](docs/architecture.md)：纯 Go 单栈桌面端总体架构、模块边界与安全约束。
- [开发与验证指南](docs/development.md)：本地环境准备、纯 Go 质量门禁、TS MCP SDK 互操作校验与 macOS `.app` 构建说明。
- [版本管理与发布说明](docs/release.md)：版本号唯一来源、发布前门禁与签名/公证流程。

## 快速开始

在 `apps/desktop/` 下运行纯 Go 质量门禁：

```bash
cd apps/desktop
GOTOOLCHAIN=auto go mod verify
gofmt -l .
GOTOOLCHAIN=auto CGO_ENABLED=0 go vet ./...
GOTOOLCHAIN=auto CGO_ENABLED=0 go vet -tags postperch_dev ./...
GOTOOLCHAIN=auto CGO_ENABLED=0 go tool mygo vet
GOTOOLCHAIN=auto CGO_ENABLED=0 go test -count=1 ./...
```

更多本地开发、`-race` 检测、TS MCP 互操作与打包步骤，请参阅 [开发与验证指南](docs/development.md)。
