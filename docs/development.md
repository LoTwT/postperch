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

静态配置为 JSON 文件，包含 `sources`、`targets`（`idempotency` 默认 `unknown`）和正数 `lease_ttl`（毫秒数或如 `"30s"`、`"500ms"` 的时长字符串）：

```json
{
  "sources": [{ "source_id": "github-issues" }],
  "targets": [
    { "target_id": "feishu-idem", "idempotency": "delivery_id" },
    { "target_id": "webhook-default" }
  ],
  "lease_ttl": "30s"
}
```

启动本地 Streamable HTTP 服务（默认 `127.0.0.1:3721`，端点 `/mcp`）：

```bash
pnpm build
node dist/cli.js --config ./config.json --db ./postperch.sqlite --transport http --host 127.0.0.1 --port 3721
```

启动 stdio MCP 服务（可选 `--bound-source` 绑定可信来源）：

```bash
node dist/cli.js --config ./config.json --db ./postperch.sqlite --transport stdio --bound-source github-issues
```

CLI 启动日志统一输出到 `stderr`，避免污染 `stdio` 传输的 `stdout` JSON-RPC 通道。

## 测试结构

- `tests/unit/`：`domain/` 纯逻辑单元测试（配置解析、RFC 3339 跨时区比较、入参校验与配对、状态转移与过期结算）。
- `tests/harness/`：MCP 测试客户端、模拟来源/发送端/两类模拟目标与真实 HTTP 子进程启停工具。
- `tests/acceptance/v0.1.acceptance.test.ts`：对应 [PostPerch v0.1 规格草案](specs/postperch-v0.1.md) 的五组验收场景（真实 HTTP 并发与进程停机重启恢复）。
- `tests/acceptance/stdio.test.ts`：`stdio` 传输端到端冒烟与进程级可信来源绑定验证。
