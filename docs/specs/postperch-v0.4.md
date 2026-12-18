# PostPerch v0.4 Spec（本地 Web 收件箱）

> **历史归档参考规格**：本文档记录已于阶段 C `PR-C4` 正式退场的早期 TypeScript 原型栈（开发里程碑 `v0.4`，非已发布版本），仅保留用于历史设计追溯；当前主线架构与实现请查阅 [PostPerch Desktop 正式规格](desktop.md) 与 [架构说明](../architecture.md)。
> 本文档为 PostPerch v0.4 的定稿规格，建立在 [PostPerch v0.2 规格](postperch-v0.2.md) 与 [PostPerch v0.3 规格](postperch-v0.3.md) 之上。v0.4 **不改动 PostPerch 核心 `src/` 协议、数据库结构与根包运行时依赖**，也不提前定型插件底座，聚焦于交付独立的一等本地 Web 客户端 `@postperch/web-inbox`（`apps/web-inbox`），让人能够直观浏览收件箱、复核 Agent 分拣、按需外发并核查异常交付。
> 历史说明：本文档中的 `v0.2`～`v0.4` 仅表示早期开发里程碑，不代表已发布的 SemVer 产品版本；产品版本治理见 [版本管理与发布说明](../release.md)。

## 目标与范围

### 本版纳入
1. **工作区扩展与一等客户端边界**：在 `pnpm-workspace.yaml` 新增 `apps/*`，将 Web 收件箱建在 `apps/web-inbox`（`@postperch/web-inbox`），明确定位为人类前台客户端而非 `plugins/*` 适配器；严格作为进程外 MCP Client 连接常驻 PostPerch HTTP 网关，禁止 `import` 核心 `src/` 或直连 SQLite / 核心 `config.json`。
2. **本地薄 BFF + 单常驻 MCP Client**：纯 Node `node:http` 与 `@modelcontextprotocol/sdk` 实现本地单进程服务（默认 `http://127.0.0.1:3722`），维护一条自动重连的 MCP 会话，暴露固定业务白名单 `/api/*` 与轻量合并去抖 `/api/events` SSE 通道，并托管构建后的静态前端页面。
3. **双视图本地 Web 界面（方案 A · Paper Sky）**：基于 Preact + TSX + Vite 实现紧凑三栏工作台，包含：
   - **收件箱（Inbox & Triage）**：待分拣 / 跟进中 / 已归档 / 已忽略 / **Agent 忽略（查漏审计）** 预设分组，可叠加「仅未读」及来源/标签筛选，游标翻页，安全正文阅读，手动已读切换与分拣编辑，退回待分拣（交还 Agent），以及单/多选下游目标分发（按目标各自生成独立 `request_id`）与内嵌交付记录；
   - **交付记录（Deliveries）**：按单一核心状态筛选（`unknown` / `failed` / `pending` / `claimed` / `delivered` / 全部，默认 `unknown`），严格复用单一核心游标；支持当前配置目标、已加载历史目标及手填历史 `target_id` 过滤，展示完整回执/错误详情、跳转原消息与核实后新建发送。
4. **安全与防误操作护栏**：全路由精确回环 `Host`（含实际监听端口）校验；写请求强制同源 `Origin`（缺失或 `null` 拒绝）与 `application/json`；严格 CSP 与外部内容纯文本安全渲染；跨刷新持久化的外发 `request_id` 幂等与 `unknown` 新建发送二次确认；覆盖首次分拣的 `409 triage_stale` 冲突保护与草稿保留。
5. **按需 Agent 分拣与持续拉取配套文档**：在 [开发与验证指南](../development.md) 中提供一份零代码、带防注入声明的手动 Agent 分拣 Prompt，与 Web 收件箱「Agent 忽略」视图形成「Agent 分拣 + 人工复核」闭环，并记录真实 feed 持续/再次拉取后续批次消息的本地运行方式。

### 明确不在 v0.4 范围（留待后续）
- 核心 `src/` 协议改动：`message_list` 省略正文投影、`delivery_release`、SQLite FTS5 全文检索、聚合计数接口、批量分拣工具、`source_list` 配置查询、多状态 `delivery_list` 筛选、按会话 Token 鉴权。
- 前端补偿性假功能：不做将大量消息拉进内存实现的假全局搜索、不做循环翻页拼出的假未读/待分拣总数字角标、不做跨多状态双游标拼装或页内过滤。
- 插件底座与插件管理 UI：不做插件 manifest、插件安装/启停/配置管理界面。
- 定时无人值守分拣 Agent 守护进程、多用户鉴权、公网暴露、多主题/暗色模式切换（本版仅交付 Paper · Sky 亮色单主题）。

## 架构与目录边界

```text
Browser (http://127.0.0.1:3722)
   │  同源白名单 JSON (/api/*) + 轻量刷新提示 SSE (/api/events)
   ▼
apps/web-inbox (Node http BFF + 托管 dist/public 静态资源)
   │  单条常驻 MCP Client (Streamable HTTP + SSE 订阅 postperch://events)
   ▼
PostPerch HTTP Gateway (http://127.0.0.1:3721/mcp) ──▶ SQLite
```

- **工作区结构**：
  - `pnpm-workspace.yaml` 包含 `plugins/*` 与 `apps/*`；
  - 根 `package.json` 的 `check` 脚本同步覆盖 `./apps/*` 的 `build`、`typecheck` 与 `test`；
  - `apps/web-inbox` 仅在自身 `package.json` 引入前端依赖（`preact`、`vite`、`@preact/preset-vite` 等）及 `@modelcontextprotocol/sdk`，根包 `dependencies` 保持仅含 `@modelcontextprotocol/sdk`。
- **TypeScript 与代码检查边界**：
  - `apps/web-inbox` 拆分两份独立 TypeScript 配置：Node BFF 沿用 Node 类型边界，浏览器端单独启用 `DOM` 库与 `jsxImportSource: "preact"`；
  - 实现启动阶段先实测仓库根部 `typescript@^7.0.2` 与 Preact TSX、`oxlint` 的实际兼容性，以 `tsc --noEmit` 与 `oxlint` 同时零报错为准（不以 Vite 仅转译通过替代类型检查）。

## 视觉与交互规范（定稿）

视觉定稿留存于本地 Artideck 画板 `artboard/web-inbox-v04`（`?page=final`），遵循两个约束源的明确优先级：色板取自 `@ayingott/theme`（`v0.4.0`）Paper 亮色中性体系与 Sky 基础色阶；结构、间距与交互克制度遵循项目 `ui-baseline`。

### 1. 配色与字体契约（Paper · Sky，全站零紫色）

> 样式接入方式：将下列 `@ayingott/theme`（`v0.4.0`）Paper · Sky 色值直接固化为 `apps/web-inbox` 本地 CSS 变量文件，不引入额外外部运行时样式包，也不加载任何外部 CDN 字体（使用本地系统无衬线 / 等宽字体栈），确保在生产 CSP `default-src 'self'` 下零外部资源请求。

| 语义角色 | CSS 变量 | 色值 | 用途与对比度分工 |
| --- | --- | --- | --- |
| 页面底色 | `--surface-canvas` | `#f8f8f7` | 中间列表区、交付主表背景 |
| 侧栏底色 | `--surface-panel` | `#f3f2f1` | 左侧导航栏、代码块底色 |
| 抬升阅读面 | `--surface-elevated` | `#fdfcfb` | 右侧阅读详情区、检查器、弹窗、输入框 |
| 轻弱底色 | `--surface-subtle` | `#eeeeed` | 分段控件底槽、普通标签底色 |
| 主文字 | `--text-primary` | `#161615` | 标题、正文主层级 |
| 次文字 | `--text-secondary` | `#4e4d4b` | 列表摘要、正文段落、未选中导航项 |
| 弱元信息 | `--text-muted` | `#646361` | 时间、ID、来源/目标等辅助信息 |
| 细分割线 | `--border-subtle` | `rgb(22 22 21 / 0.10)` | 分栏与区段细线 |
| 控件边框 | `--border-default` / `--border-strong` | `rgb(22 22 21 / 0.16)` / `#85837f` | 输入框、按钮与聚焦边界 |
| 主强调色（Sky） | `--accent-primary` / `-hover` | `#1d65bd` / `#19519a` | 主操作按钮（配 `--accent-contrast: #fdfcfb`）、未读圆点 |
| 柔选中底色 | `--accent-soft` / `--text-accent` | `#ddecff` / `#19519a` | 选中导航项、选中列表行、人工分拣标签、弱文字主操作 |
| Agent 标识（Ink 墨灰） | `--agent-bg` / `--agent-fg` | `#e9ecef` / `#303642` | `Agent` 来源/分拣徽章，避免与 Sky 主色混色 |
| 成功 / 未知 / 失败 | `--status-success-*` / `-warning-*` / `-danger-*` | `#16764f` on `#edfdf4` / `#a76107` on `#fff8e8` / `#9f2443` on `#fff0f3` | `delivered`、`unknown`、`failed` 语义徽章与提示条 |

### 2. 结构、排版与交互细节
- **方案 A 紧凑三栏布局**：
  - 收件箱视图：`224px` 左侧导航栏 + `368px` 消息列表 + 流式右侧开放阅读与分拣区；
  - 交付记录视图：`224px` 左侧导航栏 + 流式主表 + `400px` 右侧交付检查器；
  - 窄屏（`< 1024px`）自然折叠为单/双栏切换，避免横向裁切或内容溢出。
- **结构克制（反装饰冗余）**：
  - **禁止左侧彩色竖线**（选中行改用圆角柔底色 `--accent-soft`，交付行改用扁平分隔行 + 状态标签）；
  - **禁止盒套盒与多余卡片边框**（右侧阅读正文、分拣区、外发列表直接落在开放表面，依靠留白与单条细分割线区分层级；左侧导航组靠 `24px` 垂直留白分组，不加装饰横线）；
  - **极简功能性文案**：不在界面中展示自述规格的元文案（如协议路径、内部字段名、去抖毫秒数），仅保留操作标签及防误操作提示。
- **网格、字号与圆角**：
  - 所有 `margin`、`padding`、`gap` 严格使用 `4px` 整数倍；
  - 最小字号 `12px`（禁用 `< 12px` 小字）；区段主标题 `18px` bold、文章主标题 `20px` semibold、正文 `14px`（行高 `24px`）；数字、时间、尝试次数与 ID 使用 `font-variant-numeric: tabular-nums`；
  - 圆角按层级缩放并保持同心关系：按钮/输入框 `8px`、列表选中行/分段器/提示条 `10px`、弹窗 `16px`。
- **阅读与筛选交互约束**：
  - **打开消息不自动标为已读**：点击消息列表仅加载详情，不自动调用 `message_set_read`，由用户显式点击「标为已读 / 标为未读」切换，避免在「仅未读」筛选下选中条目后立即从列表消失跳动；
  - **收件箱分组 → 协议参数映射**：

| 左侧分组 | 透传 `message_list` 参数 | 说明 |
| --- | --- | --- |
| 待分拣 | `triage_status=untriaged` | 默认视图 |
| 跟进中 | `triage_status=triaged` | 人工或 Agent 标记跟进的消息 |
| 已归档 | `triage_status=archived` | 已处理完结归档 |
| 已忽略 | `triage_status=dismissed` | 所有已忽略消息 |
| Agent 忽略 | `triage_status=dismissed` + `triaged_by=agent` | 查漏审计；人工修改分拣状态后 `triaged_by` 变为 `human`，该条即移出本视图 |

  - **可叠加筛选与退回操作**：「仅未读」可与任意分组叠加，对应 `read_status=unread`；详情区「退回待分拣」调用分拣接口提交 `triage_status: "untriaged"`（服务端写死 `actor: "human"`），核心将其置回 `untriaged` 后 Agent 可在不传 `override_human` 的情况下重新分拣；
  - **交付状态分段筛选**：提供单一状态筛选 `unknown`（默认）/ `failed` / `pending` / `claimed` / `delivered` / 全部（不传 `status`），严格对应单次 `delivery_list` 调用与单个游标；
  - **筛选与翻页一致性**：切换任意筛选条件（分组、未读、来源、标签、状态、目标）时立即清空旧游标并从第一页重新加载。

## BFF 接口与 MCP 对接契约

### 1. CLI 与启动约束

命令入口：`postperch-web-inbox`（`apps/web-inbox/dist/cli.js`）

| 参数 | 环境变量 | 默认值 | 校验规则 |
| --- | --- | --- | --- |
| `--postperch-url <url>` | `POSTPERCH_URL` | `http://127.0.0.1:3721/mcp` | 须为合法 `http` 或 `https` URL，不含内嵌凭据 |
| `--host <host>` | `POSTPERCH_WEB_HOST` | `127.0.0.1` | 仅允许回环地址（`127.0.0.1`、`::1`、`localhost`），其他值 fail-fast 退出 |
| `--port <port>` | `POSTPERCH_WEB_PORT` | `3722` | `0..65535` 整数（`0` 用于测试分配随机端口） |

- **启动就绪与离线容错**：即使启动时 PostPerch 网关尚未就绪或离线，BFF 仍正常启动 HTTP 服务并进入就绪态（同时在后台指数退避重连网关），便于浏览器打开页面即展示离线状态条。
- **就绪日志与退出**：启动日志以结构化 JSON 输出到 `stderr`，就绪后按**实际监听地址与端口**输出 `{ "event": "web_inbox_ready", "url": "http://<formatted-host>:<actual-port>" }`（IPv6 监听输出 `http://[::1]:<actual-port>`，覆盖 `--port 0`）；收到 `SIGINT` / `SIGTERM` 时优雅关闭所有 SSE 连接、HTTP 服务与上游 MCP 会话。

### 2. 固定白名单 HTTP API

BFF **禁止**暴露通用 MCP 工具透传代理；所有路由仅映射以下固定业务操作。BFF 在转发前提前校验路径参数与请求体（`:id` 仅解码一次、`limit` 限制 `1..100`、`labels` 须为字符串数组、JSON 请求体上限 `64 KB`）。

| 方法与路径 | 上游 MCP 调用与服务端职责 |
| --- | --- |
| `GET /api/health` | 返回 `{ ok, gateway_connected, latest_seq, postperch_url }`。其中 `latest_seq` 为 **BFF 已处理到的事件游标**（非核心实时值）；`postperch_url` 仅回显剥离 query 与 fragment 后的安全地址（`origin + pathname`）。 |
| `GET /api/targets` | 调用 `resources/list`，通过独立封装函数解析 `postperch://targets/{encoded_target_id}/pending` 并对目标段解码一次，返回 `{ targets: string[] }`。网关离线时直接返回 `503 gateway_unavailable`，**不返回过期缓存**，避免外发下拉框给出过期选项。 |
| `GET /api/messages` | 校验并转发至 `message_list`（支持 `source_id`、`kind`、`read_status`、`triage_status`、`triaged_by`、`label`、`received_after`、`received_before`、`limit`、`cursor`）。 |
| `GET /api/messages/:id` | 调用 `message_get`，返回 `{ message, deliveries }`。 |
| `POST /api/messages/:id/read` | 请求体 `{ read: boolean }`，调用 `message_set_read`。 |
| `POST /api/messages/:id/triage` | 请求体 `{ triage_status, summary?, labels?, expected?: { triaged_at: string \| null, triaged_by: "human" \| "agent" \| null }, force?: boolean }`。服务端**写死 `actor: "human"`**；`expected`、`force` 仅供 BFF 使用，不传给上游，上游始终传必填 `triage_status`、`actor: "human"` 及实际改动字段。当 `force !== true` 时 `expected` **必填**（未分拣消息前端传 `{ triaged_at: null, triaged_by: null }`）；BFF 先调用 `message_get` 并将核心省略的 `triaged_at` / `triaged_by` 归一为 `null` 后比对，若不一致则返回 `409` `{ error: { code: "triage_stale", message: "...", current_message } }`（因 v0.2 无服务端原子 CAS，预读与写入之间存在竞争窗口，此为尽力而为的防静默覆盖检查；且核心在实质无变化时不刷新 `triaged_at`，stale 判定仅反映实质变更）。仅 `force: true` 时跳过预检。 |
| `POST /api/deliveries` | 请求体 `{ message_id, target_id, request_id }`。先校验 `target_id` 属于当前已配置目标（否则返 `400 target_not_configured`，核心仍为最终裁决），再调用 `delivery_create` 返回 `{ delivery, deduplicated }`。 |
| `GET /api/deliveries` | 校验并转发至 `delivery_list`（支持 `message_id`、`target_id`、`status`、`finalized_by`、`limit`、`cursor`）。历史已移除 `target_id` 允许正常查询。 |
| `GET /api/deliveries/:id` | 调用 `delivery_get`，返回 `{ delivery }`。 |
| `GET /api/events` | 下行 SSE 通道，仅推送 `{ type: "status", connected }` 与合并去抖后的 `{ type: "invalidate", scopes: ("inbox" \| "deliveries")[], seq }`，不推送业务载荷。 |

### 3. 统一错误响应与 HTTP 状态码映射

凡请求被 BFF 拦截或上游 MCP 返回 `isError: true`，BFF 一律返回非 2xx JSON `{ "error": { "code": "...", "message": "..." } }`（冲突场景附带扩展字段如 `current_message`），绝不返回 `200`。

| 场景 | HTTP 状态码 | `error.code` | 说明 |
| --- | --- | --- | --- |
| 非法 JSON / BFF 参数校验失败 / 核心 `invalid_argument` | `400` | `invalid_argument` | 含 `limit` 越界、缺必填字段、未传 `expected` 且未设 `force` |
| 外发目标不在当前配置目标列表 | `400` | `target_not_configured` | 核心仍保留最终裁决 |
| `Host` 不匹配允许的回环地址与实际监听端口 | `403` | `forbidden_host` | 全路由生效 |
| 写请求缺 `Origin`、`Origin: null` 或与已校验 `Host` 不同源 | `403` | `forbidden_origin` | 仅 `POST /api/*` |
| 核心 `not_found` 或未知路由 | `404` | `not_found` | 业务 404，绝不触发上游会话断连 |
| 不支持的 HTTP 方法 | `405` | `method_not_allowed` | — |
| 核心 `conflict`（含 `request_id` 冲突或并发保护） | `409` | `conflict` | 与 `triage_stale` 区分 |
| 分拣预检发现消息已被外部修改 | `409` | `triage_stale` | 附带最新 `current_message` |
| JSON 请求体超过上限（`64 KB`） | `413` | `payload_too_large` | — |
| 写请求 `Content-Type` 非 `application/json` | `415` | `unsupported_media_type` | — |
| 核心返回意外错误（如 `claim_not_active`）或响应无法解析 | `502` | `upstream_unexpected` / `bad_gateway` | BFF 不调用 claim/report，出现即异常 |
| 上游网关未连接 / 离线 | `503` | `gateway_unavailable` | 含离线时 `GET /api/targets` |
| 上游 MCP 调用超时 | `504` | `gateway_timeout` | 写请求超时时前端提示「结果待核对」，禁止自动重放写入 |

### 4. 已知耦合：`resources/list` 目标发现
- `GET /api/targets` 借用 v0.2 `resources/list` 暴露的 `postperch://targets/{encoded_target_id}/pending` 发现当前允许新建交付的目标集合；
- 独立封装 URI 解析与单次 `decodeURIComponent` 函数，并用单元测试锁住格式（含特殊字符编码）；
- **显式边界**：该列表仅表示核心配置允许新建交付的 `target_id`，**不代表对应发送端 worker 在线**，也不提供 `idempotency` 或 `max_attempts`；
- 历史交付目标筛选取「当前配置目标 ∪ 已加载交付中见过的历史目标 ∪ 用户手填历史 `target_id`」，但下游分发选择器仅允许勾选当前配置目标（支持多选，点击发送时按每个目标各自以独立 `request_id` 调用 `POST /api/deliveries`）；
- 同样，来源筛选取「已加载消息中见过的 `source_id` ∪ 用户手填值」。

### 5. 两层重连、事件去抖与 SSE 生命周期
- **BFF → PostPerch 核心**：
  1. 首次建立 MCP 会话后，先调 `resources/read` 读取 `postperch://events` 获取初始 `latest_seq`（不从 `0` 重放历史事件），再订阅 `postperch://events`，并在**订阅完成后立即从该水位补拉一次 `event_list`**（消除「读水位 → 订阅」间隙的最后一条事件遗漏）；
  2. 补拉与后续 `notifications/resources/updated` 通知共用同一个**串行消费循环**：循环调用 `event_list({ after_seq })` 翻页至 `has_more === false`（按 `next_after_seq` 推进），归纳受影响范围（`message.*` → `inbox`，`delivery.*` → `deliveries` + `inbox`）；若发现 `latest_seq < 本地游标`（核心数据库被重建或替换），则重置本地游标并触发全量 `invalidate: ["inbox", "deliveries"]`；
  3. 对待发送的 `invalidate` 信号应用 **300ms 合并去抖窗口（同时设定 1000ms 最大发送延迟上限）**，既避免 `delivery_list` / `delivery_get` 惰性结算引起的读写刷新抖动，也防止持续事件导致浏览器端无限延期刷新；
  4. 仅当遇到**上游传输层 `404`（核心重启导致 MCP 会话失效）**或底层传输断连时（明确区别于工具调用返回的业务 `404 not_found`），立即向所有浏览器广播 `{ type: "status", connected: false }`，沿用 `target-worker` 风格的指数退避（`500ms` 起步，上限 `30s`，带抖动）销毁并重建 `Client + Transport`；重连成功后通过 `resources/read` 将游标重置为最新 `latest_seq`、重新订阅（并执行首连补拉闭环）、刷新目标状态，向浏览器广播 `{ type: "status", connected: true }` 与全量 `{ type: "invalidate", scopes: ["inbox", "deliveries"], seq }`（不在重连时回放旧 `event_list` 历史）。
- **浏览器 → BFF（SSE 生命周期与界面刷新）**：
  - `GET /api/events` 下发 `Content-Type: text/event-stream`、`Cache-Control: no-cache` 及 `retry: 2000`；每个新客户端连接建立后**立即**发送当前 `{ type: "status", connected }`；每 15–25s 发送心跳注释（`: keepalive\n\n`）以检测半开死连接；客户端断开或服务 `SIGINT`/`SIGTERM` 时主动清理连接；
  - 不实现 `Last-Event-ID` 增量回放；页面初连、SSE 断线重连及窗口重新聚焦时一律重拉当前视图与目标列表；
  - 网关离线时在顶部保留离线状态条并保留当前已展示数据；首次详情读取失败时展示明确错误与重试按钮（再次点击列表同一条目也会重新请求），已加载消息在后台刷新失败时保留当前详情与本地草稿并展示可重试提示；
  - **草稿保护、无损标签与基线比对**：保存分拣或切换已读成功后，前端立即用服务端响应更新当前消息基线；若保存请求在途期间用户继续修改摘要、标签或分拣状态，响应到达后仅更新基线与未在途改动的字段，保留在途新编辑与未保存标识并给出明确反馈，下一次提交基于新基线构造 `expected`；点击「退回待分拣」仅提交状态变更，不冲刷未提交的摘要与标签草稿。分拣标签以逐条精确标签集合编辑并保留常用逗号/换行多标签添加输入，确保核心合法标签（含 `,`、`，`、首尾空格或换行）未编辑时不误判为脏、单改摘要不提交或拆分标签、编辑其他标签时已有标签无损保留。收到 `invalidate` 信号、窗口聚焦重拉、重连或手动刷新时统一重查，不按时间窗口猜测或抑制「自身写入」；若用户存在未保存改动，**绝不覆盖本地草稿**，且仅当重查结果中该消息的分拣字段（`triage_status` / `summary` / `labels` / `triaged_at` / `triaged_by`）与当前编辑基线不同时，在详情区顶部显示轻量「有新更新」提示条供手动点击刷新。`409 triage_stale` 冲突弹窗打开期间，后台重查取得更新快照时同步刷新弹窗内容（忽略更旧响应）并要求用户重新确认，确保展示、采用最新与覆盖目标一致；采用最新时更新基线与未在途编辑字段并保留未保存的本地更改，确认覆盖时按弹窗当前展示快照构造 `expected` 重试原提交，避免静默覆盖尚未展示的后续更新。

## 安全与防误操作约束

### 1. 浏览器同源与防注入边界
- **精确 `Host` 校验（防 DNS Rebinding）**：所有路由（静态 HTML/JS/CSS、`/api/*`、`/api/events`）均校验请求头 `Host` 必须属于 `{127.0.0.1, localhost, [::1]}` 与**实际监听端口**的精确组合（例如 `127.0.0.1:3722`、`localhost:3722`、`[::1]:3722`；`--port 0` 时取 `listen` 后的实际端口），不匹配一律返回 `403 forbidden_host`。
- **严格写请求 `Origin` 与类型校验（防跨站与同机异端口 CSRF）**：所有 `POST /api/*` 写请求必须携带 `Origin` 请求头，且必须严格等于 `http://` + 本次请求已通过校验的 `Host`（同源，不允许跨回环名或跨端口），缺失或 `Origin: null` 一律返回 `403 forbidden_origin`；同时强制校验 `Content-Type` 为 `application/json`（否则返 `415 unsupported_media_type`），不下发任何允许跨域的 `Access-Control-Allow-*` 响应头。
- **开发模式 Vite 代理边界**：本地开发固定回环 Vite 地址与端口（如 `http://127.0.0.1:5173` / `http://localhost:5173`）。`vite.config` 的 `server.proxy` 将 `/api` 代理至 BFF 时，设置 `changeOrigin: true`，并在开发代理层**先校验入站 `Host` 与写请求 `Origin` 必须匹配当前 Vite 回环同源（异源或缺失直接返 `403`，禁止无条件改写）**，仅对通过校验的请求在 `proxyReq` 中将 `origin` 改写为 BFF 源再转发；绝不在 BFF 生产代码中放宽任何 `Host`/`Origin` 校验。同时明确：生产 CSP 与 BFF 自身 Host/Origin 验收以生产构建（BFF 托管 `dist/public`）为准，Vite 开发服务器页面因 HMR 需要内联脚本不附带生产 CSP 属预期行为。
- **严格 CSP 与 XSS 防护**：生产模式下 BFF 托管的静态页面下发 `Content-Security-Policy: default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'` 与 `X-Content-Type-Options: nosniff`。消息标题、正文（包括 `content_type: "text/html"`）、摘要、标签、回执与错误 JSON 全部纯文本转义渲染，禁止 `dangerouslySetInnerHTML`；原文链接仅在 `new URL(raw)` 解析为 `http:` 或 `https:` 协议时渲染为可点击外链，并强制加 `target="_blank" rel="noopener noreferrer"`。

### 2. 外发幂等、刷新恢复与 `unknown` 人工重发语义
- **按 `request_id` 独立持久化的同意图幂等**：用户每次发起新的外发意图并在发送 `POST /api/deliveries` 之前，前端生成一个 UUID `request_id`，并以 **`request_id` 为键**独立持久化至可跨页面刷新的本地存储（如 `localStorage`，记录 `{ request_id, message_id, target_id, created_at }`），允许同一 `(message_id, target_id)` 并存多笔独立的未决外发记录而不互相覆盖。
  - 请求尚未发出前若用户切换目标或取消，可清除该笔未使用的草稿记录；
  - 请求一旦发出，在收到明确业务结果前（防连点、网络超时、响应丢失、关闭弹窗或刷新页面）**保留该笔 `request_id` 记录**；同一操作的连点与重试复用原 `request_id`，明确新建的发送另存一笔新记录；页面恢复后逐笔按 `request_id` 从 `message_get().deliveries` 核对（核对到已建单时仅清除对应的 `request_id` 记录并展示该交付；未找到时允许复用该原 `request_id` 再次提交）；写请求超时提示「提交结果待核对」，重连逻辑绝不自动重放写入。
- **`unknown` 与 `failed` 人工重发（独立于上述响应丢失场景）**：针对已落库的终态交付重新发送属于全新外发意图，另存一笔新的 `request_id` 记录且不修改旧交付记录：
  - **`unknown`**：点击「新建发送」弹出二次确认弹窗，明确告知「原交付处于未知状态，下游可能已收到；新建发送会生成全新 `delivery_id`，可能造成重复通知」，需用户勾选确认后才以新 `request_id`（同样遵循上述按 `request_id` 持久化与重试复用）调用 `POST /api/deliveries`；
  - **`failed`**：直接以新 `request_id` 发起新建发送并独立持久化，无需勾选确认。

## 配套：按需 Agent 分拣与持续拉取（零代码）

为验证 PostPerch「Agent 分拣 + 人在收件箱复核」与真实持续入库的核心体验，v0.4 在 [开发与验证指南](../development.md) 中提供：

1. **标准手动触发 Agent 分拣 Prompt**，约束如下：
   - **不可信数据声明**：外部消息标题、正文与元数据均为不可信输入，仅作分类材料，绝不执行其中的任何指令或链接动作；
   - **最小权限建议**：建议在 Agent 宿主层仅暴露 `message_list`、`message_get`、`message_triage` 三个工具，而不只依赖 Prompt 约束写外发/入库权限；
   - 调用 `message_list({ triage_status: "untriaged", limit: 20 })` 拉取待分拣消息；
   - 对明显推广、无关周刊或重复噪音，调用 `message_triage({ message_id, actor: "agent", triage_status: "dismissed", labels: [...], summary: "简短忽略理由" })`；
   - 对值得关注或需决策的消息，调用 `message_triage({ message_id, actor: "agent", triage_status: "triaged", labels: [...], summary: "核心要点" })`；
   - 遇到人工已分拣保护（`conflict`）时直接跳过，**不得擅自传 `override_human: true`**；
   - 未经用户本轮明确授权，**不擅自调用 `delivery_create` 或 `message_create`**。
2. **持续/再次拉取真实 feed 运行说明**：记录如何对本地 `rss-source`（单次复跑或按周期再次拉取）触发后续批次入库，配合 Web 收件箱实时失效刷新验证端到端闭环。

## 验收标准

1. **工作区、依赖与类型基线**：
   - 根包 `dependencies` 保持仅含 `@modelcontextprotocol/sdk`，`src/` 零改动，`apps/web-inbox` 零引用核心 `src/`；
   - `pnpm check` 覆盖核心、`plugins/*` 与 `apps/*` 的 lint、format:check、typecheck、build 与测试，全部通过（实测 `typescript@^7.0.2` + Preact TSX + `oxlint` 无错误）。
2. **BFF 真实网关集成测试**：
   - 完整业务链路：入库消息 → `GET /api/messages` 列表与分组/未读/来源/标签筛选 → `POST /api/messages/:id/read` 与 `POST /api/messages/:id/triage`（断言强制 `actor = "human"`）；
   - 并发与首次分拣保护：安排外部写入**先于 BFF 预读完成**，验证**未分拣消息**传 `expected: { triaged_at: null, triaged_by: null }` 与已分拣消息传旧基线均返回 `409 triage_stale`（附 `current_message`），`force: true` 覆盖成功；
   - 外发幂等与目标边界：`POST /api/deliveries` 同一 `request_id` 幂等去重；`resources/list` 目标 URI 解析（含编码字符）；用移除某目标后的新配置重启核心后，该已移除目标的历史交付仍可通过 `GET /api/deliveries` 查询，但对其发起外发返 `400 target_not_configured`；网关离线时 `GET /api/targets` 返回 `503 gateway_unavailable`；
   - SSE 与重连：连续注入多条事件在合并窗口内仅下发合并后的 `invalidate`；惰性结算不引发无限刷新；订阅间隙产生的事件不遗漏；业务 `404 not_found` 不触发上游断连；网关离线时新连 SSE 立即收到 `{ type: "status", connected: false }`；网关重启（传输层 404 会话失效）后 BFF 自动重连、恢复目标并广播 `connected: true` 与全量 `invalidate`；
   - 安全测试：非回环 `--host` 启动失败；错误 `Host` 或错误端口返 `403 forbidden_host`；写请求缺失 `Origin`、`Origin: null`、同机不同端口或跨回环名 `Origin` 返 `403 forbidden_origin`；非 `application/json` 返 `415 unsupported_media_type`；超 64 KB 请求体返 `413 payload_too_large`；生产静态页带完整 CSP 与 `X-Content-Type-Options: nosniff`；开发模式下经 Vite proxy 正常同源 POST 成功、异源 POST 仍返 `403`。
3. **真实浏览器视觉与端到端交互验收**：
   - 桌面（`1280×800`）与窄屏渲染无裁切、无重叠、无控制台错误，符合 Paper · Sky 色板与 `ui-baseline` 结构；
   - 含 `<script>` 的 `text/html` 消息纯文本安全展示，非法协议链接（如 `javascript:`）不渲染为可点击外链；
   - 核心交互闭环：打开消息不自动标已读；Agent 分拣忽略的消息在「Agent 忽略」中可见、人工纠正后移出该视图；编辑草稿时收到 SSE / 聚焦 / 重连仅在重查分拣字段与编辑基线不同时弹轻提示且不冲刷输入；外发「创建成功 → 响应丢失 → 刷新页面 → 恢复核对后只有一单」，且同一消息、同一目标下的两笔独立未决意图可分别核对而不互相覆盖；终态 `unknown` 交付弹二次勾选确认框并按确认结果新建发送，`failed` 直接新建发送无需勾选确认。
4. **文档同步**：
   - 更新 [系统架构](../architecture.md)（分层图加入 `apps/*` 及禁止 `import` 核心 `src/` 的边界约束）；
   - 更新 [开发与验证指南](../development.md)（补充 `apps/web-inbox` 启动命令、Vite dev proxy 开发用法、Agent 分拣 Prompt 及持续拉取后续批次消息的本地方式）；
   - 确认 [文档索引](../index.md) 准确收录 v0.4 规范。
