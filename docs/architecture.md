# 架构说明

本文档说明 PostPerch v0.1 的模块分层、依赖边界与关键实现约束。功能规格与验收标准见 [PostPerch v0.1 规格草案](specs/postperch-v0.1.md)。

## 分层与依赖方向

```text
src/cli.ts ──▶ src/mcp/ ──▶ src/service/ ──▶ src/store/ ──▶ src/domain/
                   │              │
                   └──────────────┴────────────────────────▶ src/domain/
```

| 目录 / 文件    | 职责                                                                                                               | 边界约束                                                                                           |
| -------------- | ------------------------------------------------------------------------------------------------------------------ | -------------------------------------------------------------------------------------------------- |
| `src/domain/`  | 数据模型、静态配置解析、统一错误码、入参校验、JSON 语义比对、状态转移与过期结算纯规则、时钟与 ID 抽象              | 纯逻辑，不依赖数据库或传输层                                                                       |
| `src/store/`   | `PostPerchStore` 契约与 `SqliteStore`（基于 Node 内置 `node:sqlite`）                                              | 以原子操作粒度封装单事务（启动恢复 + 5 个工具），复用 `domain/` 纯规则                             |
| `src/service/` | `PostPerchService` 应用门面                                                                                        | 负责前置校验、白名单与可信来源绑定检查，再委托 `store` 执行原子事务                                |
| `src/mcp/`     | 工具 JSON Schema 声明、`createMcpServer` 工厂、统一结果/错误映射、`stdio` 与本地 `http`（Streamable HTTP）传输入口 | 不做隐式 schema 裁切；把原始入参交由 `service` 校验，按请求/连接创建 MCP `Server` 实例             |
| `src/cli.ts`   | 组合根与进程生命周期                                                                                               | 读配置并 fail-fast 校验 → 打开 SQLite → 启动恢复 → 启动所选传输 → 处理 `SIGINT`/`SIGTERM` 优雅关闭 |

## 关键约束

- **事务与落盘语义**：`SqliteStore` 启用 `WAL`、`synchronous = FULL`、`foreign_keys = ON` 与 `busy_timeout`，所有读写操作均在 `BEGIN IMMEDIATE` 事务中执行，避免多客户端/多进程并发下的读写锁升级冲突。`report_delivery` 遇到已过期租约时，先提交过期结算落盘再抛出 `claim_not_active`。
- **统一校验与 MCP 响应**：`mcp/` 层通过低层 `Server` 注册 `tools/list` 与 `tools/call`，确保禁用字段（如 `id`、`received_at`）不被静默丢弃；领域错误统一返回 `isError: true` 及 `{ error: { code, message } }`，成功结果同时返回 JSON 文本与 `structuredContent`。
- **双传输共享核心**：`stdio` 入口与本地 `127.0.0.1` Streamable HTTP（无状态每请求实例，路径 `/mcp`，附 `/health` 就绪端点）共用同一 `PostPerchService` 与 SQLite 文件；启动时均可通过 `--bound-source`（或 `POSTPERCH_BOUND_SOURCE`）绑定可信来源。
