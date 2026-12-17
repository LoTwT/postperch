# 版本管理与发布说明

本文档说明 PostPerch 的产品版本治理规则，并明确区分 **PostPerch Desktop（`apps/desktop`，当前主线）** 与 **维护冻结中的 TypeScript Monorepo（根 `package.json`、`src/`、`plugins/*`、`apps/web-inbox`）** 的版本权威来源、打包/门禁契约及 Git Tag / GitHub Release 对应关系。

## 当前发布状态与首发目标

- **当前尚未发布任何正式版本**：仓库目前未创建正式发布 Git Tag，未发布 GitHub Release，未公开发布安装包/npm 包或执行生产部署。
- **当前统一开发版本**：`0.0.1-dev.0`（预发布开发版本；Desktop 由 [`apps/desktop/VERSION`](../apps/desktop/VERSION) 管理，维护冻结中的 TS 工作区包均保持 `"private": true`）。
- **首次正式发布目标**：`0.0.1`。正式发布流程仅作为后续发布准备参考，未获明确批准前不得创建 Tag、GitHub Release、公开发包或部署。

## 产品版本、开发里程碑与契约版本的区别

| 类别 | 当前值 / 示例 | 演进方式与约束 |
| --- | --- | --- |
| **Desktop 产品版本（SemVer 2.0.0，当前主线）** | `0.0.1-dev.0`（首发目标 `0.0.1`） | 以 [`apps/desktop/VERSION`](../apps/desktop/VERSION)（单行合法 SemVer 2.0.0，结尾换行）为桌面端唯一权威版本源，与维护冻结中的 TS 根 `package.json` 解耦；`apps/desktop/mygo.json` 禁止自带 `version` 字段。 |
| **TS 旧栈产品版本（维护冻结）** | `0.0.1-dev.0` | 仅覆盖根包与 `pnpm-workspace.yaml` 声明的 TS 工作区包，以仓库根 [`package.json`](../package.json) 的 `version` 为单一权威来源，通过 `scripts/version.mjs` 防漂移。 |
| **历史开发里程碑** | `v0.1`、`v0.2`、`v0.3`、`v0.4` | 仅表示早期功能演进阶段，**不是**已发布的 SemVer 产品版本或 Git Tag。既有规格文档与验收测试路径（如 `docs/specs/postperch-v0.1.md`～`postperch-v0.4.md`、`tests/acceptance/v0.*.test.ts`）保留原路径与引用以维持追溯；后续新增规格与文档改用功能名或里程碑编号（如 `docs/specs/<feature>.md`、`docs/specs/milestone-<n>-<topic>.md`），不再使用伪发布号。 |
| **契约与数据结构版本** | Desktop SQLite `PRAGMA user_version = 3`（`application_id = 0x50504431`）、TS 旧栈 SQLite `PRAGMA user_version = 1`、Webhook 信封 `postperch.delivery.v1`、MCP 协议版本、第三方主题/依赖版本 | 各自遵循对应协议、存储或上游的兼容演进语义，**不随产品版本号联动修改**。 |

---

## 一、PostPerch Desktop（`apps/desktop`，当前主线）版本与发布门禁契约

### 1.1 桌面端自有版本源与派生规则

- **单一权威来源**：[`apps/desktop/VERSION`](../apps/desktop/VERSION)（仅含单行 SemVer 2.0.0，例如 `0.0.1-dev.0`，结尾换行）。
- **`mygo.json` 约束**：[`apps/desktop/mygo.json`](../apps/desktop/mygo.json) 严禁写入 `version` 字段（由 `apps/desktop/internal/buildinfo/buildinfo_test.go` 强制校验），杜绝静态元数据与 `VERSION` 漂移。
- **构建注入与 macOS Bundle 映射**：
  - [`apps/desktop/scripts/build-macos.sh`](../apps/desktop/scripts/build-macos.sh) 以纯 POSIX / macOS `/bin/bash 3.2` 直接读取 `apps/desktop/VERSION`（不依赖根 `package.json`、`node` 或 `python3`），严格校验 SemVer 2.0.0 并派生纯数字 `SHORT_VERSION`（`MAJOR.MINOR.PATCH`，如 `0.0.1`）；
  - 构建时强制 `CGO_ENABLED=0` 并拒绝 `postperch_dev` build tag，经 `-ldflags` 注入 `buildinfo.ProductVersion=postperch.version=<PRODUCT_VERSION>`、`buildinfo.CommitSHA=<HEAD>` 与 `github.com/egoist/mygo.packageVersion=<PRODUCT_VERSION>`；
  - 将 `SHORT_VERSION` 写入 `Info.plist` 的 `CFBundleShortVersionString` 与 `CFBundleVersion`，并将完整 `PRODUCT_VERSION` 写入 `CFBundleGetInfoString`。

### 1.2 桌面端纯 Go 门禁、代码签名与 `THIRD_PARTY_NOTICES` 封包要求

1. **自动化门禁（对应 [`.github/workflows/desktop-ci.yml`](../.github/workflows/desktop-ci.yml)）**：
   - **纯 Go 门禁（`desktop-go-pure`，不依赖 Node / `node_modules`）**：`gofmt -l .` 零差异、`CGO_ENABLED=0 go vet ./...`、`CGO_ENABLED=0 go tool mygo vet`、`CGO_ENABLED=0 go test -count=1 ./...`、`CGO_ENABLED=1 go test -race -count=1 ./...`、`CGO_ENABLED=0 go test -tags postperch_dev -count=1 ./internal/buildinfo ./internal/secrets ./internal/application`、`./scripts/build-macos.sh --print-version`。
   - **TS MCP SDK 互操作门禁（`desktop-mcp-ts-interop`）**：在 `POSTPERCH_REQUIRE_TS_INTEROP=1` 下实跑 `./internal/mcpserver` 与 `./internal/ui` 真实 `@modelcontextprotocol/sdk` 互操作测试，缺失依赖时硬失败绝不假绿。
2. **代码签名与产物核验（`build-macos.sh`）**：
   - 本地开发/验收默认 ad-hoc 签名（`--sign "-"`）；面向外部用户的正式发布须使用合规 Apple Developer ID Application 证书（`--sign "<Developer ID>"`，脚本自动启用 `--options runtime --timestamp`）并完成 Apple Notarization（未获批准前不执行正式发布）；
   - 构建结束前强制执行 `codesign --verify --strict` 与 `Info.plist` 三版本字段比对；二进制核验按实际执行路径严格区分保证边界：
     - **正常构建（宿主架构）**：检查 `go version -m` 含 `CGO_ENABLED=0`、不含 `postperch_dev` 标签、二进制内 `buildinfo.ProductVersion` 注入标记（stamp），以及执行 `--version` 精确比对完整版本与 Commit SHA；
     - **独立 `--verify-binary`（宿主架构）**：检查 `CGO_ENABLED=0`、不含 `postperch_dev` 标签以及执行 `--version` 版本前缀匹配（不强制 stamp 或精确 Commit SHA）；
     - **跨架构核验**：不执行目标二进制，静态检查 `CGO_ENABLED=0`、不含 `postperch_dev` 标签与二进制内 `buildinfo.ProductVersion` 注入标记（stamp）。
3. **`THIRD_PARTY_NOTICES` 随包交付**：
   - [`apps/desktop/THIRD_PARTY_NOTICES`](../apps/desktop/THIRD_PARTY_NOTICES) 须覆盖 `go list -deps ./cmd/postperch` 全部非标准库链接模块及上游数据/移植代码声明（由 `TestThirdPartyNoticesCoversAllLinkedModules` 自动校验）；
   - `build-macos.sh` 在 `codesign` 之前将其复制至 `PostPerch.app/Contents/Resources/THIRD_PARTY_NOTICES`（纳入代码签名封存）并在签名后通过 `cmp -s` 逐字节校验一致。

---

## 二、TypeScript Monorepo（维护冻结）版本治理

> 以下规则仅适用于维护冻结中的 TS 根包与工作区包（`pnpm-workspace.yaml` 显式排除 `!apps/desktop`），不再驱动 `apps/desktop` 版本。

### 单一权威版本来源与运行时派生

- **单一权威来源**：仓库根 [`package.json`](../package.json) 的 `version` 字段为维护冻结 TS Monorepo 的唯一权威产品版本。
- **工作区包清单**：根包 `postperch` 与 `pnpm-workspace.yaml` 声明的全部工作区包（当前包括 `@postperch/target-worker`、`@postperch/webhook-target`、`@postperch/rss-source`、`@postperch/github-source`、`@postperch/web-inbox`）统一保持相同版本号，且当前保持 `"private": true`。
- **运行时派生与边界**：核心 MCP 服务端（`postperch`）、各进程外插件客户端（`postperch-target-worker`、`postperch-webhook-target`、`postperch-rss-source` 及 RSS `User-Agent` `PostPerch-RSS-Source/<version>`、`postperch-github-source` 及 GitHub `User-Agent` `PostPerch-GitHub-Source/<version>`）和本地 Web 收件箱 BFF 客户端（`postperch-web-inbox`）在运行时均从**各自包的 `package.json`** 派生产品版本，不硬编码产品版本号，也不跨包 `import` 核心 `src/`，保持各工作区包独立构建、独立运行与进程边界。`@postperch/target-worker` 仍保留调用方显式传入自定义 `clientVersion` 时的覆盖语义。

### 统一版本维护命令（仅 TS 工作区）

仓库通过 [`scripts/version.mjs`](../scripts/version.mjs) 提供纯本地的 TS 工作区版本校验与同步命令。**不得使用会自动创建 Git Commit / Tag 或触发发布的 `npm version` / `pnpm version` 命令。**

```bash
pnpm version:check             # 校验根包为合法 SemVer 2.0.0，且全部工作区包与根版本一致
pnpm version:sync              # 以根 package.json 为准，幂等同步全部工作区包版本
pnpm version:set 0.0.1-dev.1   # 校验并更新根包及全部工作区包版本（不创建 commit/tag，不发布）
```

- **防漂移门禁**：`pnpm check` 默认首先执行 `pnpm version:check`；若任何工作区包版本与根 `package.json` 不一致或根版本非法，检查会立即失败并列出漂移项。
- **自动发现工作区**：`scripts/version.mjs` 直接通过 `pnpm -r list --depth -1 --json` 枚举 `pnpm-workspace.yaml` 生效的全部工作区包（无法获取可靠列表时显式失败）；新增插件或应用包后无需手动维护脚本清单。

---

## 三、版本号、Git Tag 与 GitHub Release 关系（发布前参考）

> 注：以下为未来首次正式发布（目标 `0.0.1`）及后续版本准备时的约定；当前尚未执行任何正式发布。

1. **命名对应**：正式发布版本号遵循无前缀 SemVer（如 `0.0.1`），对应的 Git Tag 与 GitHub Release 名称统一使用 `v` 前缀（如 `v0.0.1`）。开发期预发布版本（如 `0.0.1-dev.0`）不对应正式 Tag 或正式 GitHub Release。
2. **发布准备顺序**（仅在明确批准发布后执行）：
   - 在发布准备分支中更新 [`apps/desktop/VERSION`](../apps/desktop/VERSION) 为 `<target-semver>`（例如 `0.0.1`）；若历史 TS 栈仍在仓库中且需同步版本号，按需运行 `pnpm version:set <target-semver>`；
   - 执行完整的 Desktop 纯 Go 门禁 + `POSTPERCH_REQUIRE_TS_INTEROP=1` 互操作门禁 + `build-macos.sh` 构建与签名/公证核验，以及（若 TS 栈仍在）`pnpm check`（详见 [开发与验证指南](development.md)）；
   - 发布 PR 合入 `main` 后，再由具备对应账号权限的维护者基于最终发布提交创建对应 `v<target-semver>` Git Tag 与 GitHub Release；
   - 如需公开发包或部署，须另行确认分发渠道、签名公证状态及包可见性。
3. **发布后开发版本**：如需在正式发布后继续预发布开发，将 [`apps/desktop/VERSION`](../apps/desktop/VERSION) 切回 `<next-semver>-dev.0`（及按需同步 TS 工作区），同样不创建 Tag 或 Release。
