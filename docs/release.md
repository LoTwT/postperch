# 版本管理与发布说明

本文档说明 PostPerch Desktop（`apps/desktop`，纯 Go 原生 macOS 桌面应用）的产品版本治理规则、`.app` 构建与签名/公证流程、自动化发布前门禁，以及版本号与 Git Tag / GitHub Release 的对应关系。

## 当前发布状态与首发目标

- **当前尚未发布任何正式版本**：仓库目前未创建正式发布 Git Tag，未发布 GitHub Release，未公开发布安装包或执行生产部署。
- **当前开发版本**：`0.0.1-dev.0`（预发布开发版本，由 [`apps/desktop/VERSION`](../apps/desktop/VERSION) 唯一维护）。
- **首次正式发布目标**：`0.0.1`。以下发布流程仅作为后续发布准备参考，未获明确批准前不得创建 Tag、GitHub Release、公开发包或部署。

## 产品版本、历史里程碑与契约版本的区别

| 类别 | 当前值 / 示例 | 演进方式与约束 |
| --- | --- | --- |
| **Desktop 产品版本（SemVer 2.0.0）** | `0.0.1-dev.0`（首发目标 `0.0.1`） | 以 [`apps/desktop/VERSION`](../apps/desktop/VERSION)（单行合法 SemVer 2.0.0，结尾换行）为全仓唯一权威产品版本源；[`apps/desktop/mygo.json`](../apps/desktop/mygo.json) 严禁自带 `version` 字段。 |
| **历史开发里程碑** | `v0.1`、`v0.2`、`v0.3`、`v0.4` | 仅表示早期已退场 TypeScript 原型栈的功能演进阶段，**不是**已发布的 SemVer 产品版本或 Git Tag。对应历史规格（`docs/specs/postperch-v0.1.md`～`postperch-v0.4.md`）按原路径归档保留供追溯；后续新增规格统一使用功能名或里程碑编号（如 `docs/specs/<feature>.md`），不再使用伪发布号。 |
| **契约与数据结构版本** | Desktop SQLite `PRAGMA user_version = 5`（`application_id = 0x50504431`）、Webhook 信封 `postperch.delivery.v1`、官方插件独立版本（`github-source v1.2.0`、`imap-source v1.0.0`、`rss-source v1.0.0`、`webhook-target v1.0.0`）、MCP 协议版本、第三方依赖版本 | 各自遵循对应协议、存储或插件的兼容演进语义，**不随产品版本号联动修改**。 |

---

## 一、Desktop 自有版本源与派生注入规则

- **单一权威来源**：[`apps/desktop/VERSION`](../apps/desktop/VERSION) 仅包含单行合法 SemVer 2.0.0（例如 `0.0.1-dev.0`，结尾换行）。禁止在源码或打包配置中硬编码产品版本号。
- **`mygo.json` 禁含版本字段**：[`apps/desktop/mygo.json`](../apps/desktop/mygo.json) 严禁写入 `version` 字段（由 `apps/desktop/internal/buildinfo/buildinfo_test.go` 强制测试拦截），杜绝静态配置与 `VERSION` 漂移。
- **构建注入与 macOS Bundle 映射**：
  - [`apps/desktop/scripts/build-macos.sh`](../apps/desktop/scripts/build-macos.sh) 以纯 POSIX / macOS `/bin/bash 3.2` 直接读取并校验 `apps/desktop/VERSION`（不依赖 Node.js 或 Python），派生纯数字 `SHORT_VERSION`（`MAJOR.MINOR.PATCH`，如 `0.0.1`）；
  - 构建时强制 `CGO_ENABLED=0` 并拒绝 `postperch_dev` build tag，经 `-ldflags` 注入 `buildinfo.ProductVersion=postperch.version=<PRODUCT_VERSION>`、`buildinfo.CommitSHA=<HEAD>` 与 `github.com/egoist/mygo.packageVersion=<PRODUCT_VERSION>`；
  - 将 `SHORT_VERSION` 写入 `Info.plist` 的 `CFBundleShortVersionString` 与 `CFBundleVersion`，同时经 `plutil` 将完整 `PRODUCT_VERSION`（含预发布后缀）写入 `CFBundleGetInfoString`。

---

## 二、发布前自动化门禁与构建、签名/公证核验

### 2.1 自动化质量门禁（对应 [`.github/workflows/desktop-ci.yml`](../.github/workflows/desktop-ci.yml)）

发布准备必须同时通过以下两个独立门禁（命令细则见 [开发与验证指南](development.md)）：

1. **纯 Go 洁净门禁（`desktop-go-pure`，零 Node / 零 `node_modules`）**：
   - `GOTOOLCHAIN=auto go mod verify`；
   - `gofmt -l .` 零差异；
   - `GOTOOLCHAIN=auto CGO_ENABLED=0 go vet ./...`；
   - `GOTOOLCHAIN=auto CGO_ENABLED=0 go vet -tags postperch_dev ./...`；
   - `GOTOOLCHAIN=auto CGO_ENABLED=0 go tool mygo vet`；
   - `GOTOOLCHAIN=auto CGO_ENABLED=0 go test -count=1 ./...`；
   - `GOTOOLCHAIN=auto CGO_ENABLED=1 go test -race -p 2 -timeout 15m -count=1 ./...`；
   - `GOTOOLCHAIN=auto CGO_ENABLED=0 go test -tags postperch_dev -count=1 ./internal/buildinfo ./internal/secrets ./internal/application`；
   - `./scripts/build-macos.sh --print-version`。
2. **TS MCP SDK 互操作门禁（`desktop-mcp-ts-interop`）**：
   - 使用自包含夹具 [`apps/desktop/testdata/ts-interop/package.json`](../apps/desktop/testdata/ts-interop/package.json) 与 [`apps/desktop/testdata/ts-interop/pnpm-lock.yaml`](../apps/desktop/testdata/ts-interop/pnpm-lock.yaml)（`pnpm@12.23.0` + `@modelcontextprotocol/sdk@1.32.2`）执行 `pnpm install --frozen-lockfile`；
   - 在 `POSTPERCH_REQUIRE_TS_INTEROP=1` 下实跑 `./internal/mcpserver`（`TestRealTypeScriptMCPClientInterop`）与 `./internal/ui`（`TestM5FullBaseEndToEndAcceptance`），缺失依赖时硬失败绝不假绿。

### 2.2 macOS `.app` 构建、代码签名与 Apple Notarization

1. **本地构建与签名（[`apps/desktop/scripts/build-macos.sh`](../apps/desktop/scripts/build-macos.sh)）**：
   - 本地开发与内部验收默认使用 ad-hoc 签名（`--sign "-"`）；
   - 面向外部用户的正式分发构建须使用合规 **Apple Developer ID Application** 证书：
     ```bash
     bash apps/desktop/scripts/build-macos.sh \
       --out /tmp/postperch-release \
       --platform darwin/arm64 \
       --sign "Developer ID Application: <Your Team Name> (<TEAM_ID>)"
     ```
     当 `--sign` 非 `"-"` 时，脚本自动附加 `--options runtime --timestamp` 启用 Hardened Runtime 与可信时间戳。
2. **强制产物与溯源校验**：
   - 构建结束前脚本自动执行 `codesign --verify --strict`、`Info.plist` 三版本字段（`CFBundleShortVersionString`、`CFBundleVersion`、`CFBundleGetInfoString`）精确比对，以及 `THIRD_PARTY_NOTICES` 逐字节一致性检查；
   - 二进制核验严格按路径区分保证边界：
     - **正常构建（宿主架构）**：核验 `go version -m` 含 `CGO_ENABLED=0`、不含 `postperch_dev` 标签、二进制内含 `buildinfo.ProductVersion` 注入标记（stamp），且运行 `--version` 精确匹配 `PostPerch <PRODUCT_VERSION> (<HEAD>)`；
     - **独立 `--verify-binary`（宿主架构）**：核验 `CGO_ENABLED=0`、不含 `postperch_dev` 标签与 `--version` 版本前缀匹配；
     - **跨架构核验**：静态核验 `CGO_ENABLED=0`、不含 `postperch_dev` 标签与二进制内 `buildinfo.ProductVersion` 注入标记（stamp）。
   - 发布前同时人工复核 `go version -m` 中 `vcs.revision == <release HEAD>`、`vcs.modified == false` 与 `otool -L` 仅链接 macOS 系统框架/库。
3. **`THIRD_PARTY_NOTICES` 随包封存**：
   - [`apps/desktop/THIRD_PARTY_NOTICES`](../apps/desktop/THIRD_PARTY_NOTICES) 须完整覆盖 `go list -deps ./cmd/postperch` 全部非标准库链接模块及上游数据/移植代码声明（由 `TestThirdPartyNoticesCoversAllLinkedModules` 自动校验）；
   - `build-macos.sh` 在 `codesign` 之前将其复制至 `PostPerch.app/Contents/Resources/THIRD_PARTY_NOTICES` 纳入签名封存，并在签名后经 `cmp -s` 逐字节核验一致。
4. **Apple 公证（Notarization）与装订（仅限获批正式发布）**：
   - 使用 Developer ID 签名并完成压缩归档（如 `ditto -c -k --keepParent PostPerch.app PostPerch.zip`）后，通过 `xcrun notarytool submit PostPerch.zip --keychain-profile "<profile>" --wait` 提交公证；
   - 公证通过后执行 `xcrun stapler staple PostPerch.app` 与 `spctl -a -vvv -t exec PostPerch.app` 核验 Gatekeeper 放行。

---

## 三、版本号、Git Tag 与 GitHub Release 关系（发布前参考）

> 注：以下为未来首次正式发布（目标 `0.0.1`）及后续版本准备时的约定；当前尚未执行任何正式发布。

1. **命名对应**：正式发布版本号遵循无前缀 SemVer（如 `0.0.1`），对应的 Git Tag 与 GitHub Release 名称统一使用 `v` 前缀（如 `v0.0.1`）。开发期预发布版本（如 `0.0.1-dev.0`）不对应正式 Tag 或正式 GitHub Release。
2. **发布准备顺序**（仅在明确批准发布后执行）：
   - 在发布准备分支中更新 [`apps/desktop/VERSION`](../apps/desktop/VERSION) 为目标 SemVer（例如 `0.0.1`，单行结尾换行）；
   - 执行完整的纯 Go 门禁 + 独立 `testdata/ts-interop` 的 `POSTPERCH_REQUIRE_TS_INTEROP=1` 互操作门禁 + `build-macos.sh` 构建、签名与公证核验（详见 [开发与验证指南](development.md)）；
   - 发布 PR 合入 `main` 后，由具备对应账号权限的维护者基于最终发布提交创建 `v<target-semver>` Git Tag 与 GitHub Release 并上传已签名公证的 `.app` 归档产物；
   - 如需公开发包或分发渠道扩展，须另行确认签名公证状态与分发策略。
3. **发布后开发版本**：如需在正式发布后继续预发布开发，将 [`apps/desktop/VERSION`](../apps/desktop/VERSION) 切回 `<next-semver>-dev.0`，同样不创建 Tag 或 Release。
