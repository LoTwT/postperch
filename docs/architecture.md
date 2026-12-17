# 架构说明

本文档说明 PostPerch 的整体架构、模块分层、依赖边界、唯一核心所有权及关键实现约束。

当前仓库同时包含：

- **PostPerch Desktop（`apps/desktop`，当前主线架构）**：面向 macOS 的纯 Go（`CGO_ENABLED=0`）单二进制原生桌面应用，集成单一权威 SQLite 核心、MyGo 原生 UI、`moejs` 插件宿主运行时与受控本地回环 Streamable HTTP MCP。详细设计与安全不变量见 [PostPerch Desktop 正式规格](specs/desktop.md) 与 [moejs 全插件化底座正式规格](specs/moejs-plugins.md)。
- **TypeScript 核心与进程外旧栈（`src/`、`plugins/*`、`apps/web-inbox`，维护冻结态）**：早期开发里程碑 `v0.1`–`v0.4` 沉淀的 Node.js 核心与进程外适配栈（规格见 [v0.1](specs/postperch-v0.1.md)、[v0.2](specs/postperch-v0.2.md)、[v0.3](specs/postperch-v0.3.md)、[v0.4](specs/postperch-v0.4.md) 与 [GitHub 来源插件规格](specs/github-source.md)）。自 Desktop `PR-1a` 合并起，TS `src/` 及相关旧栈进入**维护冻结（Maintenance Freeze）**——仅保持 `pnpm check` 绿灯，不再同步追加 Desktop 新特性；待 M5 底座 `.app` 与 M6 官方业务插件全部验收后再决策退场。

---

## 一、PostPerch Desktop 纯 Go 原生架构（`apps/desktop`）

### 1.1 单核心唯一所有权与分层

```text
MyGo Native UI (Paper · Sky, internal/ui) ────┐
                                              ▼
moejs 插件宿主 & 调度器 (plugins/scheduler) ──▶ internal/application (AppService 唯一权威核心)
                                              ▲         │
受控本地回环 HTTP MCP（默认关闭, mcpserver）───┘         ├── internal/store (modernc.org/sqlite, 独立 Schema v3 / 单写者)
                                                        ├── internal/service (EventBus 释放锁后异常隔离广播 / 租约单闹钟)
                                                        ├── internal/secrets (编译期隔离: 生产强制 mygo.Secrets Keychain)
                                                        └── internal/domain & buildinfo (纯领域模型 / apps/desktop/VERSION 版本注入)
```

| 包路径 | 职责 | 关键边界与约束 |
| --- | --- | --- |
| `apps/desktop/cmd/postperch` | 组合根、单实例锁、F15 启动三阶段打点与优雅退出 | 进程启动即强制 `mygo.App.RequestSingleInstanceLock()`；日志按顺序打点 `core_ready` / `window_ready` / `first_interactive`；支持 `POSTPERCH_DATA_DIR` 隔离运行 |
| `apps/desktop/internal/buildinfo` | 桌面端自有版本源解析与编译期生产/开发模式标记 | 从 [`apps/desktop/VERSION`](../apps/desktop/VERSION) 派生注入产品版本（当前 `0.0.1-dev.0`），与旧 TS 栈根 `package.json` 解耦且 `mygo.json` 不写 `version` 字段；绝不硬编码伪版本号；经 build tag（`!postperch_dev` vs `postperch_dev`）编译期区分生产与开发构建 |
| `apps/desktop/internal/domain` | 纯领域实体、状态机、高精度 JSON 等价比较、三态补丁、网络代理设置校验与统一结算矩阵 | 纯逻辑，不依赖数据库或 UI；时间统一 `2006-01-02T15:04:05.000Z` 固定 3 位毫秒 UTC；`FieldPatch` 区分 `preserve`/`clear`/`set`；`network_settings.go` 校验代理模式/URL（禁嵌入凭据）与 TUN Fake-IP 开关；`evaluateRetryEligibility` 统一目标配置失配与重试资格 |
| `apps/desktop/internal/store` | 纯 Go SQLite 持久化层（`modernc.org/sqlite`，`CGO_ENABLED=0`） | 独立 Desktop Schema **`PRAGMA user_version = 3`** + `PRAGMA application_id = 0x50504431`（`"PPD1"`），新增 `app_settings` 表持久化桌面端通用设置（网络代理模式/URL/TUN Fake-IP 开关）；支持经 `application_id` 与表结构核验的 Desktop v1/v2 → v3 单事务原子升级；拒绝非空 v0（`application_id != 0` 或含既有非 `sqlite_*` 对象）、旧 TS `v1` 库与高版本库；每连接强制 `WAL`/`synchronous=FULL`/`foreign_keys=ON`/`busy_timeout(5000)`；进程内单写者 `writeMu` + `BEGIN IMMEDIATE`；失败回滚使用独立有界清理上下文并经 `driver.ErrBadConn` 丢弃坏连接（`R1-a`） |
| `apps/desktop/internal/service` | 进程内 `ResourceEventBus` 与唯一租约单闹钟 `NextDeadlineTimer` | Outbox 同事务写 `events` 与单调持久高水位 `resource_watermarks`；`COMMIT` 成功后**先释放 `writeMu` 写锁**再按监听器独立 `recover()` 隔离广播（`F9`）；单闹钟绑定 `Power.OnResume` |
| `apps/desktop/internal/secrets` | 编译期隔离的桌面凭据后端 | 生产构建（默认无 `postperch_dev` tag）仅链接 `mygo.Secrets`（macOS Keychain），彻底不编译文件后端并忽略 `POSTPERCH_DEV_SECRETS_FILE`；非生产 `-tags postperch_dev` 显式指定 `POSTPERCH_DEV_SECRETS_FILE` 时经 `os.Lstat` 拒绝符号链接与宽松于 `0600` 权限 |
| `apps/desktop/internal/mcpserver` | 受控本地回环 Streamable HTTP MCP 服务端（`modelcontextprotocol/go-sdk`） | **默认关闭、零端口监听**；开启仅允许回环（`127.0.0.1`/`::1`/`localhost`）、256-bit 高熵 Bearer Token（常量时间比对）、精确 `Host`/`Origin` 校验、`DisallowUnknownFields`；仅暴露 4 工具（`message_list`/`message_get`/`message_triage`/`event_list`）与 2 资源 URI（`postperch://events`/`postperch://inbox`），强制 `actor="agent"` 且彻底排除 `override_human`；轮换 Token 或关闭即刻断旧 SSE 并令旧令牌/旧 `Mcp-Session-Id` 返 `401`（`F12`） |
| `apps/desktop/plugins/official` | 只读官方插件目录（`catalog.go`）与内嵌单文件官方插件源码 | 经 `//go:embed` 注册官方单文件插件（当前内置 `github-source/github-source.ts` v1.1.0）；**零预装、零特权**，用户显式导入时经内容寻址 `CatalogStore` 落盘并走完整 `PreviewArtifact` 与双哈希显式授权 |
| `apps/desktop/internal/plugins` | `moejs` 纯 Go 解释器沙箱、静态 Manifest 预审、安全网络管线与 `system_proxy.go` 代理/TUN Fake-IP 控制 | 断言 `moejs.JITEnabled() == false`、禁 `eval`/`new Function`、双轨内存护栏与 `ToGoWith` 字节上限；零执行静态预审 + 制品 SHA-256 哈希绑定授权；`DialContext` IP 级 SSRF + `system_proxy.go`（纯 Go `scutil --proxy` / 环境变量探测、回环与受限字面 IP 强制旁路代理）+ 直连四条件受控 HTTPS TUN Fake-IP（`198.18.0.0/15`）放行 + 静态/派生域名白名单 + 分层重定向（放行条件 `304`）；`R2-a` 宿主统一受控解压（`DisableCompression: true`、全 `Header.Values("Content-Encoding")` 校验、压缩与解压双阶段硬上限含多成员 gzip 边界）；五元组精确凭据注入（含多仓 GitHub 运行期公开仓核验状态机）与全出口先脱敏再截断 |
| `apps/desktop/internal/scheduler` | 插件实例调度器、内容寻址 `CatalogStore`、Source 原子提交与宿主托管 Target Runner | 同实例 `TryLock` 防重入 + `(runCtx, runGen)` 写入点复验；Source `host.commitBatch` 单事务原子落盘消息+Outbox+检查点 CAS；Target Runner 托管 `claim → 发送前配置复核并持久化 send_attempted=true → deliver → report/abandon`，与 `R5-a`/`R5-b` 协同防止改投或误判；内容寻址官方插件落盘、原子 `ReauthorizePlugin` 升级与引用计数 GC；有界环形诊断缓冲（`F17`） |
| `apps/desktop/internal/application` | `AppService` 应用门面与系统生命周期协调 | 独占 SQLite/EventBus/LeaseTimer/PluginManager/MCPController；协调开发/生产独立数据目录、官方目录门面、桌面端网络代理设置热刷新、`Power.OnResume`/`KeepRunning`、登录自启与严格有序优雅退出 |
| `apps/desktop/internal/ui` | MyGo 原生界面（Paper · Sky 主题）与 macOS 菜单栏常驻宿主 | 独立 `PaperSkyTokens`、融合标题栏、900px 保护自控三栏布局、收件箱 5 分组（含「Agent 忽略」）、无损标签编辑器、原子 CAS 冲突弹窗、外发未决意图 `pending_dispatches` 跨重启零静默重放恢复、Manifest 静态审查（含官方目录导入/升级 diff 与 JSON Schema 枚举分段选择）、插件/MCP/通用（含网络与代理设置）/诊断视图、`FocusTakesText()` 快捷键守卫与菜单栏状态联动 |

### 1.2 独立 Desktop SQLite v3 Schema 与关键不变量

- **独立库身份、单事务升级与防误开保护**：Desktop 使用独立应用数据目录（生产 `~/Library/Application Support/PostPerch/`，开发态 `PostPerch Dev`），SQLite 文件头写入 `PRAGMA application_id = 0x50504431`（`"PPD1"`）与 **`PRAGMA user_version = 3`**（包含 v1 核心表 `messages`、`target_configs`、`deliveries`、`events`、`resource_watermarks`、`source_checkpoints`、`plugin_kv`、`pending_dispatches`，v2 新增 `plugin_instances`，以及 v3 新增 `app_settings`）。打开数据库时在单个 `BEGIN IMMEDIATE` 事务内执行版本与身份校验：
  - **v1 / v2 → v3 单事务升级**：先校验 `PRAGMA application_id == 0x50504431` 及对应版本必需表与列（如 `messages.triage_revision`），在同一事务内原子补建缺失表（v2 `plugin_instances`、v3 `app_settings`）并推进 `user_version = 3`；
  - **严格拒开非 Desktop 或非空 v0 库**：若 `user_version > 3` 或 `< 0`，返回 `unsupported_schema_version`；若 `user_version ∈ {1, 2, 3}` 但 `application_id != 0x50504431`（例如旧 TS `v1` 库），返回 `unsupported_schema`；若 `user_version == 0` 但 `application_id != 0` 或 `sqlite_master` 已存在任意非 `sqlite_*` 对象，同样拒绝初始化并返回 `unsupported_schema`。
- **原子分拣保护与三态补丁（`R6`）**：分拣写事务内先校验人工分拣保护，再校验 `triage_revision` 乐观锁 CAS；冲突返回最新快照，UI 二次确认覆盖仍走最新 `triage_revision` CAS。
- **交付目标强绑定与单调发送事实（`R5-a` / `R5-b`）**：`target_configs` 采用 tombstone 软删（`deleted_at`）、不可复用 `instance_id` 与事务内单调递增 `config_revision`；`deliveries` 持久化单调标志 `send_attempted`，配置失配/软删时若历史上从未发包结算为 `failed`，曾可能发包一律结算为 `unknown`。
- **外置 Canary 隔离策略（[moejs-plugins.md §5.3](specs/moejs-plugins.md#53-canary-插件隔离策略)）**：用于底座端到端验收的合成插件 `apps/desktop/testdata/canary/canary-source.ts` 与 `canary-target.ts` 严格外置于测试夹具目录，**绝不内嵌或预装到生产默认插件列表**；全新安装默认 0 插件、0 消息。
- **第三方声明归属（[desktop.md §7.2](specs/desktop.md#72-third_party_notices-依赖归属表)）**：仓库维护完整的 [`apps/desktop/THIRD_PARTY_NOTICES`](../apps/desktop/THIRD_PARTY_NOTICES)，打包脚本 [`apps/desktop/scripts/build-macos.sh`](../apps/desktop/scripts/build-macos.sh) 在签名封包前将其复制至 `PostPerch.app/Contents/Resources/THIRD_PARTY_NOTICES` 并逐字节校验一致。

---

## 二、TypeScript 核心与进程外旧栈（维护冻结）

> **状态**：自 Desktop `PR-1a` 合并起进入**维护冻结（Maintenance Freeze）**，仅维持 `pnpm check` 通过与历史追溯，不再新增特性；相关目录边界与约束保留如下。

### 分层与依赖方向

```text
apps/* (一等人类客户端，如 apps/web-inbox)    plugins/* (独立进程外适配器)
    │                                              │
    └────────── 仅通过 HTTP MCP (+ SSE) 通信，禁止 import 核心 src/ ──────────┘
                                │
                                ▼
src/cli.ts ──▶ src/mcp/ ──▶ src/service/ ──▶ src/store/ ──▶ src/domain/
                   │              │
                   └──────────────┴────────────────────────▶ src/domain/
```

| 目录 / 文件            | 职责                                                                                                                                             | 边界约束                                                                                                                 |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------ |
| `src/domain/`          | 数据模型、静态配置解析（含 `default_max_attempts`/`max_attempts`）、统一错误码、入参校验、稳定游标编解码、事件构建与 URI 解析、状态转移纯规则    | 纯逻辑，不依赖数据库或传输层                                                                                             |
| `src/store/`           | `PostPerchStore` 契约与 `SqliteStore`（基于 Node 内置 `node:sqlite`）                                                                            | 负责 `PRAGMA user_version` 迁移（`0 → 1`）、原子业务事务 + 同事务 Outbox `events` 落盘与 `COMMIT` 后提交回调             |
| `src/service/`         | `PostPerchService` 应用门面、进程内 `ResourceEventBus`、单闹钟 `NextDeadlineTimer`                                                               | 负责前置校验、白名单与可信来源绑定检查、提交后按受影响 URI 去重广播、在常驻 HTTP 模式下维护唯一租约到期单闹钟            |
| `src/mcp/`             | 11 个 Style A 工具 Schema、`createMcpServer` 工厂（工具 + MCP Resources/Subscribe）、`stdio` 与本地有状态 `http`（Streamable HTTP + SSE）入口 | 不做隐式 schema 裁切；`resources/read` 仅返回只读事件水位 JSON；HTTP 侧执行 `Origin` 回环校验、`DELETE /mcp` 与空闲回收 |
| `src/cli.ts`           | 组合根与进程生命周期                                                                                                                             | 读配置并 fail-fast 校验 → 打开 SQLite 并迁移 → 启动恢复 →（HTTP 模式启用单闹钟）→ 启动所选传输 → `SIGINT`/`SIGTERM` 关闭 |
| `plugins/target-worker`| `@postperch/target-worker` 发送端通用骨架（仅依赖 `@modelcontextprotocol/sdk`）                                                                  | 封装订阅唤醒、404 会话重建、兜底领空、`< lease_ttl * 0.5` 超时校验、串行执行与优雅退出；禁止 import 核心 `src/`          |
| `plugins/webhook-target`| `@postperch/webhook-target` 通用 HTTP Webhook 参考目标插件                                                                                      | 基于 `target-worker` 与内置 `fetch`，发送 `postperch.delivery.v1` 信封或 `--format ntfy`，`redirect: "manual"`           |
| `plugins/rss-source`   | `@postperch/rss-source` 无状态 RSS 2.0 / Atom 1.0 参考来源插件                                                                                   | 仅在插件自身引入 `fast-xml-parser`；带 feed 命名空间的 `external_id`、HTML 去标签截断与内存条件 GET                      |
| `plugins/github-source`| `@postperch/github-source` 只读 GitHub.com Issue / PR 快照来源插件                                                                               | 仅连固定 `https://api.github.com` GET（手动拒重定向、校验分页路径）；显式本地检查点（`0600`、独占锁、原子替换）；禁止 import 核心 `src/` |
| `apps/web-inbox`       | `@postperch/web-inbox` 一等本地 Web 收件箱客户端（Node `node:http` 薄 BFF + Preact/Vite 静态前端）                                               | 仅通过常驻 HTTP MCP Client + SSE 连接核心网关，禁止 `import` 核心 `src/` 或直连 SQLite / `config.json`；前端依赖隔离在包内 |

### TS 旧栈关键约束

- **工具链物理隔离**：`pnpm-workspace.yaml` 显式排除 `"!apps/desktop"`，`.oxlintrc.json` 与 `.oxfmtrc.json` 精确排除 `apps/desktop/**`，确保 TS Monorepo 工具链与 Desktop Go 模块互不干扰。
- **事务、迁移与 Outbox 落盘语义**：
  - `SqliteStore` 启用 `WAL`、`synchronous = FULL`、`foreign_keys = ON` 与 `busy_timeout`，在 `BEGIN IMMEDIATE` 事务内通过 `PRAGMA user_version` 完成 v0.1 → v0.2 幂等无损迁移（遇 `user_version > 1` 拒绝启动）。
  - 所有写操作及需惰性结算的读取（`message_get`、`delivery_get`、`delivery_list`）均在 `BEGIN IMMEDIATE` 事务中执行；`event_list` 使用 `BEGIN` 延迟只读快照事务保证事件与 `latest_seq` 一致；`message_list` 与资源水位查询使用单条只读 `SELECT`。任何改变状态的写操作与惰性过期结算均在同一事务内写入 `events` 表，并在 `COMMIT` 成功后才触发提交监听器。
- **单进程网关与双传输共享核心**：`stdio` 与本地 `127.0.0.1` Streamable HTTP 共用同一 `PostPerchService` 与 SQLite 文件；`ResourceEventBus` 与 `NextDeadlineTimer` 作用域限定在单个常驻 HTTP 网关进程内。
