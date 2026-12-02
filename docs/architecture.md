# 架构说明

本文档说明 PostPerch v0.2 的模块分层、依赖边界与关键实现约束。功能规格与验收标准见 [PostPerch v0.2 规格](specs/postperch-v0.2.md)（v0.1 基线见 [PostPerch v0.1 规格草案](specs/postperch-v0.1.md)）。

## 分层与依赖方向

```text
src/cli.ts ──▶ src/mcp/ ──▶ src/service/ ──▶ src/store/ ──▶ src/domain/
                   │              │
                   └──────────────┴────────────────────────▶ src/domain/
```

| 目录 / 文件    | 职责                                                                                                                                             | 边界约束                                                                                                                 |
| -------------- | ------------------------------------------------------------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------ |
| `src/domain/`  | 数据模型、静态配置解析（含 `default_max_attempts`/`max_attempts`）、统一错误码、入参校验、稳定游标编解码、事件构建与 URI 解析、状态转移纯规则    | 纯逻辑，不依赖数据库或传输层                                                                                             |
| `src/store/`   | `PostPerchStore` 契约与 `SqliteStore`（基于 Node 内置 `node:sqlite`）                                                                            | 负责 `PRAGMA user_version` 迁移（`0 → 1`）、原子业务事务 + 同事务 Outbox `events` 落盘与 `COMMIT` 后提交回调             |
| `src/service/` | `PostPerchService` 应用门面、进程内 `ResourceEventBus`、单闹钟 `NextDeadlineTimer`                                                               | 负责前置校验、白名单与可信来源绑定检查、提交后按受影响 URI 去重广播、在常驻 HTTP 模式下维护唯一租约到期单闹钟            |
| `src/mcp/`     | 11 个 Style A 工具 Schema、`createMcpServer` 工厂（工具 + MCP Resources/Subscribe）、`stdio` 与本地有状态 `http`（Streamable HTTP + SSE）入口 | 不做隐式 schema 裁切；`resources/read` 仅返回只读事件水位 JSON；HTTP 侧执行 `Origin` 回环校验、`DELETE /mcp` 与空闲回收 |
| `src/cli.ts`   | 组合根与进程生命周期                                                                                                                             | 读配置并 fail-fast 校验 → 打开 SQLite 并迁移 → 启动恢复 →（HTTP 模式启用单闹钟）→ 启动所选传输 → `SIGINT`/`SIGTERM` 关闭 |

## 关键约束

- **事务、迁移与 Outbox 落盘语义**：
  - `SqliteStore` 启用 `WAL`、`synchronous = FULL`、`foreign_keys = ON` 与 `busy_timeout`，在 `BEGIN IMMEDIATE` 事务内通过 `PRAGMA user_version` 完成 v0.1 → v0.2 幂等无损迁移（遇 `user_version > 1` 拒绝启动）。
  - 所有写操作及需惰性结算的读取（`message_get`、`delivery_get`、`delivery_list`）均在 `BEGIN IMMEDIATE` 事务中执行；`event_list` 使用 `BEGIN` 延迟只读快照事务保证事件与 `latest_seq` 一致；`message_list` 与资源水位查询使用单条只读 `SELECT`。任何改变状态的写操作与惰性过期结算均在同一事务内写入 `events` 表，并在 `COMMIT` 成功后才触发提交监听器（提交后副作用异常隔离，不影响已提交结果；事务回滚不写事件也不广播）。
  - `delivery_report` 遇到已过期租约时，先提交过期结算及对应事件并触发广播，再抛出 `claim_not_active`。
- **单进程网关与实时唤醒边界**：
  - 本地 HTTP 模式升级为有状态 Streamable HTTP（`Mcp-Session-Id` + `POST`/`GET`/`DELETE /mcp`），支持客户端通过 `resources/subscribe` 订阅 `postperch://events`、`postperch://inbox` 与 `postperch://targets/{encoded_target_id}/pending`。
  - `ResourceEventBus` 与 `NextDeadlineTimer` 作用域限定在**单个常驻 HTTP 网关进程**内：跨进程共享同一 SQLite 文件不做轮询同步，外部进程写入通过 `event_list(after_seq)` 增量补拉。
  - `NextDeadlineTimer` 仅维护 1 个 `setTimeout`，延迟按 `clamp(deadline - now, 1, 2_147_483_647)` 计算并在提前唤醒时只重挂不结算，无 `claimed` 记录时 0 唤醒。
- **统一校验与 MCP 响应**：`mcp/` 层通过低层 `Server` 注册 `tools/*` 与 `resources/*`，禁用字段（如 `id`、`received_at`、阅读/分拣状态字段）不被静默丢弃；领域错误统一返回 `isError: true` 及 `{ error: { code, message } }`，成功结果同时返回 JSON 文本与 `structuredContent`。
- **双传输共享核心**：`stdio` 与本地 `127.0.0.1` Streamable HTTP（附 `/health` 就绪端点）共用同一 `PostPerchService` 与 SQLite 文件；启动时均可通过 `--bound-source`（或 `POSTPERCH_BOUND_SOURCE`）绑定可信来源。
