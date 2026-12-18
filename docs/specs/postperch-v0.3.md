# PostPerch v0.3 Spec（最小闭环与插件边界）

> **历史归档参考规格**：本文档记录已于阶段 C `PR-C4` 正式退场的早期 TypeScript 原型栈（开发里程碑 `v0.3`，非已发布版本），仅保留用于历史设计追溯；当前主线架构与实现请查阅 [PostPerch Desktop 正式规格](desktop.md) 与 [架构说明](../architecture.md)。
> 本文档定义 PostPerch v0.3 的最小端到端闭环规格与早期插件边界，建立在 [PostPerch v0.2 规格](postperch-v0.2.md) 之上。v0.3 **不改动 PostPerch 核心协议与核心依赖**，聚焦于通过进程外 MCP Client 插件跑通「真实入站 → 分拣决策 → 定向外推 → 目标触达」的完整闭环。
> 历史说明：本文档中的 `v0.2` / `v0.3` 仅表示早期开发里程碑，不代表已发布的 SemVer 产品版本；产品版本治理见 [版本管理与发布说明](../release.md)。

## 目标与范围

### 本版纳入
1. **最小插件边界与 Workspace 组织**：在保留根包作为 PostPerch 核心的前提下，启用 `pnpm-workspace.yaml` 的 `plugins/*` 工作区；插件严格作为**进程外 MCP Client**，禁止 `import` 核心 `src/`。
2. **发送端通用骨架 `@postperch/target-worker`**（`plugins/target-worker`）：封装 v0.2 规格要求的订阅唤醒、断线/404 会话整套重建、低频兜底领空、单次超时校验、串行执行、三态结果映射与优雅退出。
3. **1 号参考目标插件 `@postperch/webhook-target`**（`plugins/webhook-target`）：基于 `@postperch/target-worker`，发送带版本号的通用 JSON 信封（`postperch.delivery.v1`）与 `X-PostPerch-Delivery-Id` 请求头，区分 `delivery_id` 与 `unknown` 两类目标的结果语义，并提供可选零鉴权 `--format ntfy` 预设。
4. **1 号参考来源插件 `@postperch/rss-source`**（`plugins/rss-source`）：零鉴权、完全无状态地拉取 RSS 2.0 / Atom 1.0，支持 `--once` / `--poll`、带命名空间的 `external_id`、去 HTML 标签与截断、首拉上限与内存条件 GET。
5. **可复现的确定性端到端闭环验收与本地联调体验**：不依赖 LLM 的自动化 E2E 闭环测试、一键本地联调脚本，以及使用现有 MCP Agent 充当中枢的接入说明。

### 明确不在 v0.3 范围（留待后续）
- 插件清单（manifest）、插件注册表、核心配置热加载、能力协商与插件宿主进程托管。
- `SourceClient` / `EventSubscriber` 通用 SDK、公开发布 npm 包。
- `delivery_release`（主动放弃领单）或租约续租工具、`message_list` 省略 `content` 投影。
- 图形化 Web 收件箱 UI、自主后台运行的 Triage Agent 守护进程、各外部平台专用插件（GitHub、飞书、Bark、邮件等）。

## 最小插件契约（防后续插件化返工）

所有 v0.3 及后续进程外插件须遵守以下 5 条极简约定：

1. **统一连接与实例参数**：通过 CLI 参数或环境变量接收连接与实例身份——`--postperch-url`（或 `POSTPERCH_URL`）、来源插件 `--source-id`（或 `POSTPERCH_SOURCE_ID`）、目标插件 `--target-id`（或 `POSTPERCH_TARGET_ID`）；**插件不读取核心 `config.json`**。
2. **区分插件类型与实例 ID**：同一插件程序可启动多个进程实例，分别绑定不同 `source_id` / `target_id`。
3. **统一进程行为**：结构化日志输出到 `stderr`；配置或参数非法时以非零退出码立即 fail-fast；收到 `SIGINT`/`SIGTERM` 时优雅退出。
4. **版本化载荷契约**：Webhook 通用投递信封携带显式 `schema` 版本号（`postperch.delivery.v1`）。
5. **协议隔离**：插件禁止引用核心 `src/` 或直接操作 SQLite，统一连接同一个常驻 PostPerch HTTP 网关（避免走 `stdio` 跨进程绕开实时推送与单闹钟）。

## 核心组件设计

### 1. `@postperch/target-worker`（`plugins/target-worker`）

仅依赖 `@modelcontextprotocol/sdk`，提供 `runTargetWorker(options)` 与可测的 `TargetWorker` 类：

- **必填配置与启动校验**：
  - `postperchUrl`、`targetId`、`leaseTtlMs`（正整数）、`sendTimeoutMs`（正整数）、`deliver(delivery, message, signal)` 回调。
  - **严格超时约束**：由于 v0.2 无续租与主动释放工具，启动时强制校验 `sendTimeoutMs < leaseTtlMs * 0.5`（含等号亦拒绝，fail-fast），留足上报与时钟漂移余量。
- **连接、订阅与 404 会话重建**：
  - 连接 PostPerch HTTP MCP → 订阅 `postperch://targets/${encodeURIComponent(targetId)}/pending` → **立即循环 `delivery_claim` 领空**；每次收到 `notifications/resources/updated` 再次触发循环领空。
  - 当请求/SSE 返回会话失效（`404`）或连接中断时，整体销毁并重建 `Client → initialize → 重新订阅 → 领空队列`，重连间隔采用指数退避（默认 `500ms` 起步，上限 `30s`）+ 抖动。
  - **低频兜底领空**：默认每 `60s`（可配置 `fallbackPollIntervalMs`，设为 `0` 可关闭）兜底执行一次领空，覆盖 loopback 下 SSE 无声断开。
- **串行执行与结果映射**：
  - v0.3 固定并发度 `1`（串行处理每条领出的交付，避免租约竞争与乱序）。
  - `deliver(...)` 返回以下 4 种显式动作之一：
    - `{ kind: "delivered", receipt }` → 调用 `delivery_report(outcome: "delivered", receipt)`；
    - `{ kind: "failed", error }` → 调用 `delivery_report(outcome: "failed", error)`；
    - `{ kind: "unknown", error? }` → 调用 `delivery_report(outcome: "unknown", error?)`；
    - `{ kind: "abandon", reason }` → **故意不调用 `delivery_report`**，等待租约过期由核心按 `max_attempts` 自动回退 `pending`（仅用于可重试瞬时错误；代价是等待满一个 `lease_ttl` 并消耗一次领取额度）。
  - 若 `delivery_report` 返回 `claim_not_active`（迟到回报），仅记日志并继续下一条，不视为崩溃。
- **优雅退出**：收到停止信号后立即停止新领单并取消重连/兜底定时器，等待当前在途 `deliver + delivery_report` 完成（带退出截止时间，默认 `Math.min(leaseTtlMs, sendTimeoutMs + 5000)`）再关闭客户端退出，防止在途 `unknown` 交付被无故丢弃成终态 `unknown`。

### 2. `@postperch/webhook-target`（`plugins/webhook-target`）

基于 `@postperch/target-worker`，依赖零第三方 HTTP 库（使用 Node 内置 `fetch`）：

- **CLI / 环境变量**：
  - 必填：`--postperch-url`（`POSTPERCH_URL`）、`--target-id`（`POSTPERCH_TARGET_ID`）、`--webhook-url`（`WEBHOOK_URL`）、`--lease-ttl`（与核心配置一致，默认 `"30s"`）。
  - 可选：`--idempotency <delivery_id|unknown>`（默认 `unknown`）、`--timeout`（默认 `Math.min(10s, floor(lease_ttl * 0.4))`，须满足 `< lease_ttl * 0.5`）、`--format <envelope|ntfy>`（默认 `envelope`）、`--header "Key: Value"`（可重复）、`--fallback-poll`（默认 `"60s"`）。
- **请求格式与安全约束**：
  - 所有请求强制设置 `redirect: "manual"`（防止 301/302 将 `POST` 悄悄改为 `GET`），使用 `Headers` 实例大小写不敏感地写入 `X-PostPerch-Delivery-Id: <delivery.id>` 与 `Content-Type`；CLI 启动阶段即校验自定义 `--header` 合法性并拒绝覆盖保留头名。
  - `--format envelope`（默认）：`Content-Type: application/json; charset=utf-8`，Body 为：
    ```json
    {
      "schema": "postperch.delivery.v1",
      "delivery": {
        "id": "...",
        "message_id": "...",
        "target_id": "...",
        "request_id": "...",
        "attempt_count": 1,
        "max_attempts": 3
      },
      "message": {
        "id": "...",
        "source_id": "...",
        "external_id": "...",
        "kind": "...",
        "title": "...",
        "content": "...",
        "content_type": "text/plain",
        "received_at": "...",
        "triage_status": "triaged",
        "labels": []
      }
    }
    ```
  - `--format ntfy`（零鉴权真实推送预设）：`Content-Type: text/plain; charset=utf-8`，`Title` / `Tags` 对非 ASCII 字符按 RFC 2047 UTF-8 Base64（`=?UTF-8?B?...?=`）编码、`Click`（若存在 `original_url`）映射至 ntfy 请求头，Body 为 `summary ?? content`。
- **HTTP 与网络错误映射**：
  - **请求构造失败**（如非法头值）：直接回报 `failed`（`code: "invalid_request"`），绝不误归为 `unknown` 或 `abandon`。
  - **2xx**：均回报 `delivered`，`receipt` 含 `{ status, body_preview }`（流式仅读取前 512 字节）。
  - **3xx**（因 `redirect: "manual"` 拦截）：均回报 `failed`（`code: "http_redirect"`）。
  - **`idempotency = "delivery_id"`**：
    - `4xx`（`408`、`429` 除外）→ `failed`（`code: "http_4xx"`）；
    - `408`、`429`、`5xx`、超时、连接中断/拒绝 → `abandon`（不回报，待租约过期自动重领）。
  - **`idempotency = "unknown"`**：
    - `4xx`（含 `408`/`429`）→ `failed`；
    - 明确未发出/未建立连接的错误（如 `ENOTFOUND`、`EAI_AGAIN`、`ECONNREFUSED`、`UND_ERR_CONNECT_TIMEOUT`）→ `failed`（`code: "network_unreachable"`）；
    - 请求可能已发出（`5xx`、超时、`ECONNRESET`、其他网络错误）→ `unknown`（`code: "http_5xx"` / `"delivery_uncertain"`）。

### 3. `@postperch/rss-source`（`plugins/rss-source`）

完全无状态、零鉴权，使用轻量级 `fast-xml-parser`（仅声明在 `plugins/rss-source/package.json`，不污染核心依赖）：

- **CLI / 环境变量**：
  - 必填：`--postperch-url`（`POSTPERCH_URL`）、`--source-id`（`POSTPERCH_SOURCE_ID`）、`--feed <url>`（可重复）。
  - 可选：`--once`（单次同步后退出，默认）或 `--poll <duration>`（如 `"5m"` 常驻轮询）、`--max-items <1..200>`（每个 feed 单次最多处理最新 N 条，默认 `20`）、`--max-content-bytes <整数>`（正文截断上限，默认 `2048`）、`--timeout <duration>`（拉取超时，默认 `"15s"`）。
- **解析、命名空间去重与上下文保护**：
  - 支持 RSS 2.0（`<rss><channel><item>`）与 Atom 1.0（`<feed><entry>`）。
  - `external_id` 带 feed 命名空间：`<sha256(feedUrl).slice(0, 12)>:<guid | atomId | link | sha256(title + "|" + published).slice(0, 16)>`，防止同一 `source_id` 下多个 feed 的简单 GUID 冲突。
    - RSS 条目同时缺少 GUID 和链接时，使用修正后的标题计算哈希，例如同日的 `Fix <T>` 与 `Fix <U>` 可分别入库。升级不会重写历史记录。若旧版曾错误移除标题中的尖括号内容或重复解码实体，首次重新拉取受影响的条目时可能重复入库。
    - 可见的 `original_url`、`occurred_at`、`metadata`（`author`、`categories` 等）以及影响它们的属性和 `xml:base` 按 XML 单次解码数字字符引用；`external_id` 保留旧版不解码数字字符引用的 GUID / Atom ID、链接回退与标题日期兜底键，不迁移历史数据。
  - 正文优先取 `description` / `summary`（回退 `content:encoded` / `content`），剥离 HTML 标签与多余空白并截断至 `maxContentBytes`（末尾附 `...`），以 `content_type: "text/plain"` 入库；原文链接写入 `original_url`；`kind` 为 `"rss.item"`（Atom 为 `"atom.entry"`）；`metadata` 记录 `{ feed_url, feed_title, author?, categories? }`。
  - **完全无状态**：不写本地状态文件；常驻 `--poll` 模式仅在内存中缓存每个 feed 的 `ETag` / `Last-Modified` 发起条件 GET（收到 `304` 直接跳过），重启后依靠核心 `(source_id, external_id)` 去重。

## 已知边界（v0.3 显式声明）

1. **中枢由人触发**：v0.3 使用现有 MCP Agent（或人通过 Agent）充当分拣与外发决策中枢，不做后台自主消费 Agent 守护进程。
2. **共享网关无按会话来源绑定**：共享 HTTP 网关同时服务 `rss-source`、Agent 与 `webhook-target` 时不能开启进程级 `--bound-source`，loopback 下任何本地客户端均可使用已配置的 `source_id` / `target_id`；按会话身份绑定留待后续插件宿主。
3. **通知可丢失与低频兜底**：SSE 通知仅作边沿唤醒提示，`TargetWorker` 通过启动/重连领空 + 60s 兜底领空兜底。
4. **无续租与主动释放**：瞬时失败重试需等待完整 `lease_ttl` 并消耗一次 `attempt_count`。

## 验收标准

1. **Workspace 与依赖隔离**：根包 `dependencies` 保持仅含 `@modelcontextprotocol/sdk`，`plugins/*` 零 `import` 核心 `src/`，根 `pnpm check` 覆盖核心与全部插件的 lint、format、typecheck、build 与测试。
2. **`TargetWorker` 韧性验证**（对抗真实编译后的 PostPerch HTTP 网关）：启动领空、实时推送领空、网关重启（404 会话失效）后自动重建并续领、超时 `>= lease_ttl * 0.5` 启动 fail-fast、迟到 `claim_not_active` 不崩溃、优雅退出等待在途发送完成。
3. **`webhook-target` 行为验证**：验证 `postperch.delivery.v1` 信封与 `X-PostPerch-Delivery-Id`、`redirect: "manual"`（302 记 `failed`）、`delivery_id` 目标（2xx=`delivered`、400=`failed`、500/超时=不回报并经租约过期重领成功）、`unknown` 目标（500/超时=`unknown`、连接拒绝=`failed`），以及 `--format ntfy`。
4. **`rss-source` 行为验证**：对抗本地 RSS 2.0 与 Atom 1.0 fixture，验证命名空间 `external_id`、重复拉取完全去重、HTML 去标签与截断、`--max-items` 生效、内存条件 GET 返回 `304` 跳过入库。
5. **确定性端到端闭环验收（零 LLM 依赖）**：本地 RSS fixture → `rss-source --once` 入库 → 确定性脚本通过 MCP 调用 `message_list` / `message_triage`（忽略噪音、标记高优并写摘要） / `delivery_create` → 常驻 `webhook-target` 经推送领单投递 → 本地 sink 断言收到预期请求头与 `postperch.delivery.v1` 负载、且 PostPerch 中交付进入 `delivered`。
