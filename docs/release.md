# 版本管理与发布说明

本文档说明 PostPerch 的产品版本治理规则、单一权威版本来源、同步与防漂移校验命令，以及版本号与 Git Tag / GitHub Release 的对应关系。

## 当前发布状态与首发目标

- **当前尚未发布任何正式版本**：仓库目前未创建正式发布 Git Tag，未发布 GitHub Release，未公开发布 npm 包或执行生产部署。
- **当前统一开发版本**：`0.0.1-dev.0`（预发布开发版本，所有包均保持 `"private": true`）。
- **首次正式发布目标**：`0.0.1`。正式发布流程仅作为后续发布准备参考，未获明确批准前不得创建 Tag、GitHub Release、公开发包或部署。

## 产品版本、开发里程碑与契约版本的区别

| 类别 | 当前值 / 示例 | 演进方式与约束 |
| --- | --- | --- |
| **产品版本（SemVer 2.0.0）** | `0.0.1-dev.0`（首发目标 `0.0.1`） | 根包与全部工作区包统一采用 SemVer 2.0.0，以仓库根 `package.json` 的 `version` 为单一权威来源。 |
| **历史开发里程碑** | `v0.1`、`v0.2`、`v0.3`、`v0.4` | 仅表示早期功能演进阶段，**不是**已发布的 SemVer 产品版本或 Git Tag。既有规格文档与验收测试路径（如 `docs/specs/postperch-v0.1.md`～`postperch-v0.4.md`、`tests/acceptance/v0.*.test.ts`）保留原路径与引用以维持追溯；后续新增规格与文档改用功能名或里程碑编号（如 `docs/specs/<feature>.md`、`docs/specs/milestone-<n>-<topic>.md`），不再使用伪发布号。 |
| **契约与数据结构版本** | SQLite `PRAGMA user_version = 1`、Webhook 信封 `postperch.delivery.v1`、MCP 协议版本、第三方主题/依赖版本 | 各自遵循对应协议、存储或上游的兼容演进语义，**不随产品版本号联动修改**。 |

## 单一权威版本来源与运行时派生

- **单一权威来源**：仓库根 [`package.json`](../package.json) 的 `version` 字段为整个 PostPerch Monorepo 的唯一权威产品版本。
- **工作区包清单**：根包 `postperch` 与 `pnpm-workspace.yaml` 声明的全部工作区包（当前包括 `@postperch/target-worker`、`@postperch/webhook-target`、`@postperch/rss-source`、`@postperch/github-source`、`@postperch/web-inbox`）统一保持相同版本号，且当前保持 `"private": true`。
- **运行时派生与边界**：核心 MCP 服务端（`postperch`）、各进程外插件客户端（`postperch-target-worker`、`postperch-webhook-target`、`postperch-rss-source` 及 RSS `User-Agent` `PostPerch-RSS-Source/<version>`、`postperch-github-source` 及 GitHub `User-Agent` `PostPerch-GitHub-Source/<version>`）和本地 Web 收件箱 BFF 客户端（`postperch-web-inbox`）在运行时均从**各自包的 `package.json`** 派生产品版本，不硬编码产品版本号，也不跨包 `import` 核心 `src/`，保持各工作区包独立构建、独立运行与进程边界。`@postperch/target-worker` 仍保留调用方显式传入自定义 `clientVersion` 时的覆盖语义。

## 统一版本维护命令

仓库通过 [`scripts/version.mjs`](../scripts/version.mjs) 提供纯本地的版本校验与同步命令。**不得使用会自动创建 Git Commit / Tag 或触发发布的 `npm version` / `pnpm version` 命令。**

```bash
pnpm version:check             # 校验根包为合法 SemVer 2.0.0，且全部工作区包与根版本一致
pnpm version:sync              # 以根 package.json 为准，幂等同步全部工作区包版本
pnpm version:set 0.0.1-dev.1   # 校验并更新根包及全部工作区包版本（不创建 commit/tag，不发布）
```

- **防漂移门禁**：`pnpm check` 默认首先执行 `pnpm version:check`；若任何工作区包版本与根 `package.json` 不一致或根版本非法，检查会立即失败并列出漂移项。
- **自动发现工作区**：`scripts/version.mjs` 直接通过 `pnpm -r list --depth -1 --json` 枚举 `pnpm-workspace.yaml` 生效的全部工作区包（无法获取可靠列表时显式失败）；新增插件或应用包后无需手动维护脚本清单。

## 版本号、Git Tag 与 GitHub Release 关系（发布前参考）

> 注：以下为未来首次正式发布（目标 `0.0.1`）及后续版本准备时的约定；当前尚未执行任何正式发布。

1. **命名对应**：正式发布版本号遵循无前缀 SemVer（如 `0.0.1`），对应的 Git Tag 与 GitHub Release 名称统一使用 `v` 前缀（如 `v0.0.1`）。开发期预发布版本（如 `0.0.1-dev.0`）不对应正式 Tag 或正式 GitHub Release。
2. **发布准备顺序**（仅在明确批准发布后执行）：
   - 在发布准备分支中运行 `pnpm version:set <target-semver>`（例如 `0.0.1`），确认所有包版本一致且文档无误；
   - 执行完整的 `pnpm check`（含 `pnpm version:check`、lint、格式、类型检查、构建与全部测试，详见 [开发与验证指南](development.md)）；
   - 发布 PR 合入 `main` 后，再由具备对应账号权限的维护者基于最终发布提交创建对应 `v<target-semver>` Git Tag 与 GitHub Release；
   - 如需公开发包或部署，须另行确认包可见性（当前全部包为 `"private": true`）及对应发布检查项。
3. **发布后开发版本**：如需在正式发布后继续预发布开发，可通过 `pnpm version:set <next-semver>-dev.0` 切回开发预发布版本，同样不创建 Tag 或 Release。
