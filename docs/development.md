# 开发与验证指南

## 环境要求

- Node.js `>= 26.0.0`（使用内置 `node:sqlite` 与 `node:http`，无原生编译依赖）
- pnpm `12.x`

## 常用命令

```bash
pnpm install        # 安装依赖
pnpm build          # 编译 TypeScript 到 dist/
pnpm lint           # 运行 oxlint（含 typeAware 规则）
pnpm format         # 使用 oxfmt 格式化
pnpm format:check   # 检查代码格式
pnpm typecheck      # 运行 tsc --noEmit
pnpm test           # 运行 Vitest 单测与验收测试（需先执行 pnpm build）
pnpm check          # 全量检查：lint + format:check + typecheck + build + test
```

## 本地启动示例

静态配置为 JSON 文件，包含 `sources`、`targets`（`idempotency` 默认 `unknown`、`max_attempts` 可选覆盖）、正数 `lease_ttl`（毫秒数或如 `"30s"`、`"500ms"` 的时长字符串）以及可选的 `default_max_attempts`（默认 `3`）：

```json
{
  "sources": [{ "source_id": "github-issues" }],
  "targets": [
    { "target_id": "feishu-idem", "idempotency": "delivery_id", "max_attempts": 3 },
    { "target_id": "webhook-default" }
  ],
  "lease_ttl": "30s",
  "default_max_attempts": 3
}
```

> 注：`idempotency = "unknown"` 的目标若显式配置 `max_attempts`，其值必须为 `1`，否则启动时 fail-fast 报错。

启动本地有状态 Streamable HTTP 服务（默认 `127.0.0.1:3721`，端点 `/mcp`，支持 `POST`/`GET` SSE/`DELETE` 与 `resources/subscribe` 实时推送及单闹钟租约结算）：

```bash
pnpm build
node dist/cli.js --config ./config.json --db ./postperch.sqlite --transport http --host 127.0.0.1 --port 3721
```

启动 stdio MCP 服务（可选 `--bound-source` 绑定可信来源，同样支持同进程内 `resources/subscribe`）：

```bash
node dist/cli.js --config ./config.json --db ./postperch.sqlite --transport stdio --bound-source github-issues
```

CLI 启动日志统一输出到 `stderr`，避免污染 `stdio` 传输的 `stdout` JSON-RPC 通道。

## 测试结构

- `tests/unit/`：
  - `domain.test.ts`：`domain/` 纯逻辑单元测试（配置解析与 `max_attempts` 约束、RFC 3339 跨时区比较、游标与 URI 编解码、入参校验、状态转移与超限结算）。
  - `store.test.ts`：`SqliteStore` 迁移（`PRAGMA user_version`）、同毫秒分页、重试让位、`now == lease_expires_at` 边界、事务提交/回滚事件语义与 `NextDeadlineTimer` 防溢出/防提前唤醒单元测试。
- `tests/harness/`：MCP 测试客户端（含 `resources/subscribe` 通知等待与 HTTP 会话终止）、模拟来源/发送端/两类模拟目标与真实 HTTP 子进程启停工具。
- `tests/acceptance/v0.1.acceptance.test.ts`：按 v0.2 Style A 工具名回归验证 [PostPerch v0.1 规格草案](specs/postperch-v0.1.md) 的五组既有不变量。
- `tests/acceptance/v0.2.acceptance.test.ts`：对应 [PostPerch v0.2 规格](specs/postperch-v0.2.md) 的 6 组端到端验收场景（并发迁移、检索分页、阅读/分拣防误覆盖、交付查询惰性结算、`max_attempts` 重试让位与超限收敛、Outbox + SSE 实时推送 + 单闹钟 + 断线补拉 + `Origin`/`DELETE` 生命周期）。
- `tests/acceptance/stdio.test.ts`：`stdio` 传输 11 个工具清单、进程级可信来源绑定、同进程 `resources/subscribe` 推送与端到端收发验证。
