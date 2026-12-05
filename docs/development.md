# 开发与验证指南

## 环境要求

- Node.js `>= 26.0.0`（使用内置 `node:sqlite` 与 `node:http`，无原生编译依赖）
- pnpm `12.x`（启用 `pnpm-workspace.yaml` 管理 `plugins/*`）

## 常用命令

```bash
pnpm install        # 安装核心与 plugins/* 工作区依赖
pnpm build          # 编译核心 TypeScript 到 dist/
pnpm lint           # 运行 oxlint（含 typeAware 规则，覆盖核心与 plugins/*）
pnpm format         # 使用 oxfmt 格式化
pnpm format:check   # 检查代码格式
pnpm typecheck      # 运行核心 tsc --noEmit
pnpm test           # 运行核心 Vitest 单测与验收测试（需先 build 核心与插件）
pnpm check          # 全量检查：lint + format:check + 核心与全部插件 typecheck/build/test
pnpm demo:loop      # 一键启动本地 v0.3 最小闭环联调（网关 + 本地 RSS + webhook-target + sink）
```

## 本地启动示例

### 1. 启动 PostPerch 核心网关

静态配置为 JSON 文件，包含 `sources`、`targets`（`idempotency` 默认 `unknown`、`max_attempts` 可选覆盖）、正数 `lease_ttl`（毫秒数或如 `"30s"`、`"500ms"` 的时长字符串）以及可选的 `default_max_attempts`（默认 `3`）：

```json
{
  "sources": [{ "source_id": "rss-demo" }],
  "targets": [
    { "target_id": "webhook-local", "idempotency": "delivery_id", "max_attempts": 3 },
    { "target_id": "ntfy-alerts" }
  ],
  "lease_ttl": "30s",
  "default_max_attempts": 3
}
```

> 注：`idempotency = "unknown"` 的目标若显式配置 `max_attempts`，其值必须为 `1`，否则启动时 fail-fast 报错。共享 HTTP 网关同时服务来源插件、MCP Agent 与目标插件时不要启用进程级 `--bound-source`。

```bash
pnpm build && pnpm --filter "./plugins/*" build
node dist/cli.js --config ./config.json --db ./postperch.sqlite --transport http --host 127.0.0.1 --port 3721
```

### 2. 运行参考插件（独立进程，统一连同一个 HTTP 网关）

拉取 RSS / Atom（单次同步或常驻轮询）：

```bash
node plugins/rss-source/dist/cli.js \
  --postperch-url http://127.0.0.1:3721/mcp \
  --source-id rss-demo \
  --feed https://example.com/rss.xml \
  --once
```

启动 Webhook 目标发送端（默认发送 `postperch.delivery.v1` JSON 信封；可选 `--format ntfy` 对接零鉴权 ntfy）：

```bash
node plugins/webhook-target/dist/cli.js \
  --postperch-url http://127.0.0.1:3721/mcp \
  --target-id webhook-local \
  --webhook-url http://127.0.0.1:8080/sink \
  --idempotency delivery_id \
  --lease-ttl 30s
```

### 3. 一键本地联调与 MCP Agent 接入

直接运行 `pnpm build && pnpm --filter "./plugins/*" build && pnpm demo:loop` 会自动在 `.postperch-demo/` 下拉起：PostPerch HTTP 网关（`http://127.0.0.1:3721/mcp`）、内置示例 RSS 与本地 Webhook Sink、`webhook-target` 进程，并执行一次 `rss-source --once` 入库示例消息。

将现有 MCP Agent 接入 `http://127.0.0.1:3721/mcp`（Streamable HTTP）后，按人触发的中枢闭环使用：

```json
{
  "mcpServers": {
    "postperch": {
      "url": "http://127.0.0.1:3721/mcp"
    }
  }
}
```

1. 调用 `message_list({ triage_status: "untriaged" })` 拉取待分拣消息；
2. 对噪音调用 `message_triage({ message_id, actor: "agent", triage_status: "dismissed", labels: ["noise"], summary: "..." })`；
3. 对重要消息调用 `message_triage({ message_id, actor: "agent", triage_status: "triaged", labels: [...], summary: "..." })`，再按需调用 `delivery_create({ message_id, target_id: "webhook-local", request_id: "..." })` 触发实时外推。

### 4. 启动 stdio MCP 服务（单客户端场景）

```bash
node dist/cli.js --config ./config.json --db ./postperch.sqlite --transport stdio --bound-source github-issues
```

CLI 启动日志统一输出到 `stderr`，避免污染 `stdio` 传输的 `stdout` JSON-RPC 通道。

## 测试结构

- `tests/unit/`：
  - `domain.test.ts`：`domain/` 纯逻辑单元测试（配置解析、RFC 3339 亚毫秒与跨时区比较、游标与 URI 编解码、入参校验、状态转移与超限结算）。
  - `store.test.ts`：`SqliteStore` 迁移（`PRAGMA user_version`）、同毫秒分页、重试让位、惰性结算、事务中回滚原子性、提交后异常隔离与 `NextDeadlineTimer` 退避单元测试。
- `tests/harness/`：MCP 测试客户端、模拟来源/发送端/两类模拟目标与真实 HTTP 子进程启停工具。
- `tests/acceptance/v0.1.acceptance.test.ts`：按 v0.2 Style A 工具名回归验证 [PostPerch v0.1 规格草案](specs/postperch-v0.1.md) 的五组既有不变量。
- `tests/acceptance/v0.2.acceptance.test.ts`：对应 [PostPerch v0.2 规格](specs/postperch-v0.2.md) 的 6 组端到端验收场景。
- `tests/acceptance/v0.3.loop.acceptance.test.ts`：对应 [PostPerch v0.3 规格](specs/postperch-v0.3.md) 的不依赖 LLM 确定性端到端闭环验收（真实 `rss-source` CLI → 确定性中枢分拣与外发 → 真实 `webhook-target` CLI → 本地 sink）。
- `tests/acceptance/stdio.test.ts`：`stdio` 传输 11 个工具清单、进程级可信来源绑定、同进程 `resources/subscribe` 推送与端到端收发验证。
- `plugins/*/tests/`：各进程外插件各自的单元与真实 HTTP 网关集成测试（`target-worker`、`webhook-target`、`rss-source`）。
