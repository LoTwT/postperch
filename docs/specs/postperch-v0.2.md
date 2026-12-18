# PostPerch v0.2 Spec（修订草案）

> **历史归档参考规格**：本文档记录已于阶段 C `PR-C4` 正式退场的早期 TypeScript 原型栈（开发里程碑 `v0.2`，非已发布版本），仅保留用于历史设计追溯；当前主线架构与实现请查阅 [PostPerch Desktop 正式规格](desktop.md) 与 [架构说明](../architecture.md)。
> 本文档为 PostPerch v0.2 的完整增量与演进规格草案，建立在 [PostPerch v0.1 规格](postperch-v0.1.md) 之上。v0.2 在保留 v0.1 全部底层持久化与原子事务不变量的同时，对 MCP 工具名做了统一规范改名（pre-1.0 破坏性改名，见「工具命名迁移」），并支持对存量 v0.1 SQLite 数据库无损启动迁移。
> 历史说明：本文档中的 `v0.1` / `v0.2` 仅表示早期开发里程碑，不代表已发布的 SemVer 产品版本；产品版本治理见 [版本管理与发布说明](../release.md)。

## 核心定位与设计原则

PostPerch 是一个面向个人与协作 Agent 的本地消息中转站，围绕 **3 个解耦对象** 与 **两条消息终点** 组织：

1. **`Message`（消息与站内消费）**：保存入站快照，并维护彼此独立的**阅读状态**与**分拣状态（Triage）**。绝大多数消息在站内被直接消费（人阅读归档、Agent 总结/打标/拦截忽略），**无需外推**。
2. **`Delivery`（定向交付账本）**：严格遵循 **1 条 `Delivery` = 1 个 `target_id`**。仅用于少数需要可靠送达外部目标的消息，由发送端领单（`delivery_claim`）并回报结果（`delivery_report`），管到不可逆终态（`delivered` / `failed` / `unknown`）为止。
3. **`Event`（一对多事件广播）**：在业务写事务内同步落盘的事实流水（Transactional Outbox），负责**实时唤醒**（叫醒分拣 Agent、叫醒发送端领单、推送异常通知），不取代 `Delivery` 的锁与账本语义。

```mermaid
flowchart LR
  Src["来源"] -->|"message_create"| Msg["Message (入站快照 + 阅读 + Triage)"]
  Msg -->|"站内消费: message_set_read / message_triage"| Done1["站内消化完毕 (不外推)"]
  Msg -->|"定向外发: delivery_create (一单一目标)"| Del["Delivery (pending -> claimed -> 终态)"]
  Del <-->|"后台发送端: delivery_claim / delivery_report"| Sender["发送端"]

  Msg & Del -->|"同事务追加"| Ev["Event 流水 (自增 seq)"]
  Ev -.->|"MCP resources/subscribe 唤醒 + event_list 补拉"| Sub["Triage Agent / 发送端 / UI"]
```

## v0.2 范围

### 本版纳入
1. **统一命名体系（风格 A）**：MCP 工具统一为 `<对象>_<动作>`，领域事件统一为 `<对象>.<过去式或到达的状态>`。
2. **收件箱与交付检索**：`message_list`、`delivery_get`、`delivery_list`，支持多条件筛选、稳定游标分页与一致的过期结算。
3. **独立阅读与分拣（Triage）状态**：`message_set_read` 与 `message_triage`（含 `summary`、`labels`、`triaged_by` 与防后台 Agent 误覆盖人工决策保护）。
4. **可幂等目标领取上限（`max_attempts`）与重试让位**：防止异常交付无限重领并缓解队头阻塞。
5. **事件驱动基础层**：SQLite 事务内 `events` 表（Outbox）、`event_list` 补拉、有状态 Streamable HTTP + `stdio` 统一支持 MCP 原生 `resources/subscribe` 推送，以及常驻 HTTP 模式的单闹钟（Next-Deadline Timer）到期唤醒。

### 仍不在 v0.2 范围（留待后续）
- 真实外部来源/目标适配器（GitHub、飞书、邮件、RSS 等）。
- 图形化阅读与 Triage UI。
- 自动分类/自动派发规则引擎、稍后再看（`snooze_until`）、独立优先级枚举（`priority`）、独立 `triage_reason`。
- 全文检索（FTS）、上游消息编辑/删除同步、插件安装机制、非 MCP 的平行 HTTP `/events` 端点、多主体鉴权与公网部署。

## 静态配置扩展

在 v0.1 静态配置（`sources`、`targets`、`lease_ttl`）基础上新增以下可选字段：

| 配置项 | 类型与默认值 | 约定 |
|---|---|---|
| `default_max_attempts` | 可选正整数，默认 `3` | `idempotency = "delivery_id"` 目标未单独声明 `max_attempts` 时的默认最大领取次数。 |
| `targets[].max_attempts` | 可选正整数 | 覆盖单个目标的最大领取次数。 |

启动期 fail-fast 校验规则：
- `default_max_attempts` 若提供须为正整数（`>= 1`）。
- `idempotency = "delivery_id"` 目标的 `max_attempts` 若提供须为正整数；省略时取 `default_max_attempts`。
- `idempotency = "unknown"`（含省略 `idempotency`）目标单次租约到期即进入终态，不可重领；仅允许省略 `max_attempts` 或显式配置整数 `1`，其他任意值（含 `0`、负数、非整数、`> 1`）启动直接报错拒绝启动。
- **配置变更说明**：`idempotency` 始终按当前配置读取（不随 `Delivery` 固化），确保将目标降级为 `unknown` 时能立刻中止在途 `claimed` 的后续重领；降级前应先排空该目标下已尝试过（`attempt_count > 0`）的 `pending` 交付。

## 数据结构演进

### 1. `Message` 扩展字段

保留 v0.1 全部入站字段（`id`、`source_id`、`external_id`、`kind`、`title`、`content`、`content_type`、`received_at`、可选 `occurred_at` / `original_url` / `metadata`），新增两套由本体维护、彼此独立的状态字段（均禁止在 `message_create` 入参中传入，误传返回 `invalid_argument`）：

| 分组 | 字段 | 类型 | 初始值与约定 |
|---|---|---|---|
| **阅读状态** | `read_status` | `"unread" \| "read"` | 入库初始 `"unread"`。 |
| | `read_at` | 可选 UTC RFC 3339 | `read_status = "read"` 时必含；`"unread"` 时为空/省略。 |
| **分拣状态** | `triage_status` | `"untriaged" \| "triaged" \| "archived" \| "dismissed"` | 入库初始 `"untriaged"`。四态含义：`untriaged` 待分拣、`triaged` 保留跟进、`archived` 有价值且已消化归档、`dismissed` 噪音忽略不外推。四态间可逆切换。 |
| | `labels` | `string[]` | 入库初始 `[]`。元素为非空字符串，写入时按首次出现顺序去重。 |
| | `summary` | 可选非空字符串 | 入库初始为空/省略；承载 Agent 或人提炼的内容摘要与简短处置说明。 |
| | `triaged_by` | 可选 `"human" \| "agent"` | 首次调用 `message_triage` 前为空/省略；之后记录最近一次分拣操作方。 |
| | `triaged_at` | 可选 UTC RFC 3339 | 首次调用 `message_triage` 前为空/省略；之后记录最近一次分拣的 UTC 时间。 |

- **三态解耦**：修改阅读状态或分拣状态不影响任何 `Delivery`（例如 `dismissed` 消息仍允许显式调用 `delivery_create`）；任何 `Delivery` 操作也不隐式修改阅读或分拣状态。
- **可选字段序列化**：沿用 v0.1 约定，无值的可选字段在工具 JSON 返回与事件 `payload` 中统一省略键名，不返回 `null`。
- **与入站去重交互**：同一 `(source_id, external_id)` 重复调用 `message_create` 命中去重时，入站内容快照保持首次入库值，同时**完整保留当前已发生的阅读与分拣状态**，不重置回 `unread`/`untriaged`，也不发射新的 `message.received` 事件。

### 2. `Delivery` 扩展字段

保留 v0.1 全部字段与 5 个状态（`pending` / `claimed` / `delivered` / `failed` / `unknown`），新增 2 个必填整数字段：

| 字段 | 类型 | 约定 |
|---|---|---|
| `attempt_count` | 非负整数 | `delivery_create` 创建 `pending` 时为 `0`；每次 `delivery_claim` 成功领出原子加 `1`。租约过期回退 `pending` 时保留已累计值，不归零。 |
| `max_attempts` | 正整数 | 在 `delivery_create` 时从目标配置快照固化（`delivery_id` 目标取其有效上限；`unknown` 目标固定为 `1`）。单条交付生命周期内不可变，始终满足 `0 <= attempt_count <= max_attempts`。 |

> 创建时固化 `max_attempts` 可避免后续调低静态配置时，使已有 `pending` 记录陷入 `attempt_count >= max_attempts` 却无 `claim_id` 的孤儿状态。

### 3. `Event` 记录（Transactional Outbox）

| 字段 | 类型 | 约定 |
|---|---|---|
| `seq` | 正整数 | 全局单调递增游标（SQLite `INTEGER PRIMARY KEY AUTOINCREMENT`）。 |
| `type` | 字符串 | 见下方 8 个事件名（`<对象>.<过去式或到达的状态>`）。 |
| `recorded_at` | UTC RFC 3339 | 本体记录该事件的服务端 UTC 时间（与事务时间一致，区别于 `Message.occurred_at`）。 |
| `entity_id` | 非空字符串 | 关联实体 ID（`message.*` 为 `message_id`；`delivery.*` 为 `delivery_id`）。 |
| `source_id` | 非空字符串 | 关联消息所属来源 ID（`message.*` 与 `delivery.*` 均必填，后者从关联消息回填）。 |
| `target_id` | 可选非空字符串 | 交付所属目标 ID（`delivery.*` 必含；`message.*` 省略）。 |
| `payload` | JSON 对象 | 事件核心载荷快照。 |

### 4. 存量 v0.1 SQLite 数据库迁移

启动打开 SQLite 数据库时，在执行启动恢复前通过 `PRAGMA user_version` 管理表结构版本（v0.1 = `0`，v0.2 = `1`）：
- **前置条件**：升级前须先停止全部旧版 v0.1 写入进程。若打开的数据库 `user_version > 1`，服务直接拒绝启动（fail-fast）。
- **事务内幂等迁移**：在 `BEGIN IMMEDIATE` 写锁内重新读取 `user_version`；仅当 `user_version == 0` 且存在既有 v0.1 表时，在同一事务内完成建列（新必填列带 `NOT NULL DEFAULT`）、回填、建表/建索引并将 `user_version` 置为 `1`（新库直接按 v0.2 建表并置 `1`）：
  - `messages` 存量行回填 `read_status = "unread"`、`triage_status = "untriaged"`、`labels_json = "[]"`，其余新增可选列为 `NULL`。
  - `deliveries` 存量 `pending` 行 `attempt_count = 0`（对 v0.1 曾重领回队的记录属于下限近似值），非 `pending` 行 `attempt_count = 1`；`max_attempts` 按当前静态配置固化（`delivery_id` 取有效上限，`unknown` 或已移除目标取 `1`）。
  - 创建 `events` 表及对应索引（存量历史不回填事件）。

## MCP 工具与命名迁移

### 工具命名迁移（v0.1 → v0.2）

| v0.1 旧名 | v0.2 新名 | 变更性质 |
|---|---|---|
| `submit_message` | `message_create` | 改名；新增禁传只读状态字段校验、首次入库写 `message.received` |
| `get_message` | `message_get` | 改名；返回完整扩展后的 `message` 与 `deliveries` |
| `create_delivery` | `delivery_create` | 改名；固化 `max_attempts`，首次创建写 `delivery.pending` |
| `claim_delivery` | `delivery_claim` | 改名；排序改为 `(updated_at ASC, created_at ASC, id ASC)`，`attempt_count += 1`，写 `delivery.claimed` |
| `report_delivery` | `delivery_report` | 改名；终态落盘写对应 `delivery.delivered/failed/unknown`，过期结算按新规则写事件 |

### 完整工具清单（共 11 个）

统一错误码沿用 v0.1 的 4 个：`invalid_argument`、`not_found`、`conflict`、`claim_not_active`。

#### 前台：消息与站内消费（5 个）

| 工具 | 输入 | 返回 | 核心行为与边界 |
|---|---|---|---|
| `message_create` | 必填：`source_id`（存在可信绑定可省略或须一致）、`external_id`、`kind`、`title`、`content`、`content_type`。<br>可选：`occurred_at`、`original_url`、`metadata`。<br>（禁止传入 `id`、`received_at` 及任何阅读/分拣状态字段） | `{ message, deduplicated }` | 先完成绑定、白名单与入参校验，再在单事务按 `(source_id, external_id)` 去重。首次入库返回 `deduplicated: false` 并写 `message.received`；命中去重返回首次内容快照 + 当前阅读/分拣状态与 `deduplicated: true`，不写事件。 |
| `message_get` | 必填：`message_id` | `{ message, deliveries }` | 原子读取消息并先结算该消息下已到期 `claimed` 交付（同步写结算事件），再返回完整 `message` 及按 `(created_at ASC, id ASC)` 排序的 `deliveries`。不存在返 `not_found`。 |
| `message_list` | 均可选：`source_id`、`kind`、`read_status`、`triage_status`、`triaged_by`、`label`、`received_after`、`received_before`、`limit`（整数 `1..100`，默认 `20`）、`cursor` | `{ messages, next_cursor }` | 按 `(received_at DESC, id DESC)` 返回匹配消息（不含嵌套 `deliveries`），使用基于 `(received_at, id)` 的不透明游标分页，无更多数据时 `next_cursor = null`。允许按已移除的历史 `source_id` 筛选。 |
| `message_set_read` | 必填：`message_id`、`read`（严格布尔值） | `{ message }` | 不存在返 `not_found`。`read: true` 将未读置为 `read` 并写 `read_at = now`、发射 `message.read_changed`；已是 `read` 时幂等返回原记录且不改 `read_at`、不发事件。`read: false` 置为 `unread` 并清空 `read_at`、发射 `message.read_changed`；已是 `unread` 时幂等返回不发事件。 |
| `message_triage` | 必填：`message_id`、`triage_status`、`actor`（`"human" \| "agent"`）。<br>可选：`summary`（`string \| null`）、`labels`（`string[]`）、`override_human`（布尔值，默认 `false`） | `{ message }` | 单事务内原子校验与更新，不存在返 `not_found`。**防误覆盖保护**：仅当当前 `triaged_by == "human"` **且** `triage_status != "untriaged"` 且 `actor == "agent"` 且 `override_human !== true` 时返回 `conflict`（人工重置为 `untriaged` 后允许 Agent 重新分拣；`actor == "human"` 时忽略 `override_human`）。`labels` 提供即整体替换去重、省略保留；`summary` 提供非空字符串更新、`null` 或 `""` 清空、省略保留。若合并后 `(triage_status, labels, summary, triaged_by)` 均无实际变化，则幂等返回原记录，不刷新 `triaged_at` 也不写 `message.triaged`；否则更新并同事务写 `message.triaged`。 |

#### 前台：交付发起与查看（3 个）

| 工具 | 输入 | 返回 | 核心行为与边界 |
|---|---|---|---|
| `delivery_create` | 必填：`message_id`、`target_id`、`request_id` | `{ delivery, deduplicated }` | 只接受已配置 `target_id`。`request_id` 全局唯一：命中且 `(message_id, target_id)` 一致时先结算过期状态（若有结算则写事件）返回 `deduplicated: true`（不写新创建事件）；不一致返 `conflict`。新请求校验 `message_id` 存在后创建 `pending`（`attempt_count = 0`，固化 `max_attempts`），同事务写 `delivery.pending (reason: "created")`，返回 `deduplicated: false`。 |
| `delivery_get` | 必填：`delivery_id` | `{ delivery }` | 不存在返 `not_found`。单事务内若记录为已到期 `claimed` 则先原子结算并写事件，再返回最新 `delivery`。 |
| `delivery_list` | 均可选：`message_id`、`target_id`、`status`、`finalized_by`、`limit`（整数 `1..100`，默认 `20`）、`cursor` | `{ deliveries, next_cursor }` | 单事务内先对查询范围内已到期 `claimed` 执行过期结算（同步写事件），再按 `(created_at DESC, id DESC)` 返回匹配交付与游标。允许按已移除的历史 `target_id` 筛选。 |

#### 后台：发送端领单与回报（2 个）

| 工具 | 输入 | 返回 | 核心行为与边界 |
|---|---|---|---|
| `delivery_claim` | 必填：`target_id` | `{ delivery, message }` 或 `{ delivery: null, message: null }` | 只接受已配置 `target_id`（未配置直接 `invalid_argument`）。单事务内先结算该 `target_id` 下所有已到期 `claimed`（同步写事件），再按 `(updated_at ASC, created_at ASC, id ASC)` 原子挑选最早 1 条 `pending`，`attempt_count += 1`，签发新 `claim_id` 与 `lease_expires_at`，同事务写 `delivery.claimed`，提交后返回。 |
| `delivery_report` | 必填：`delivery_id`、`claim_id`、`outcome`。<br>条件：`receipt`、`error` | `{ delivery }` | 沿用 v0.1 载荷配对与严格 6 步原子顺序：步骤 3 幂等重送不写新事件、冲突返 `conflict`；步骤 4 过期先提交结算及对应事件再返 `claim_not_active`；步骤 5 写入终态并同事务写 `delivery.delivered` / `delivery.failed` / `delivery.unknown`。 |

#### 事件：补拉与回放（1 个）

| 工具 | 输入 | 返回 | 核心行为与边界 |
|---|---|---|---|
| `event_list` | 均可选：`after_seq`（非负整数，默认 `0`）、`types`（非空事件名数组）、`source_id`、`target_id`、`limit`（整数 `1..100`，默认 `50`） | `{ events, next_after_seq, has_more, latest_seq }` | 同一读快照内按 `seq ASC` 返回 `seq > after_seq` 且匹配条件的事件（最多 `limit` 条，允许按历史 `source_id`/`target_id` 筛选）：被截断时 `has_more = true` 且 `next_after_seq` 为本页末条 `seq`；未截断时 `has_more = false` 且 `next_after_seq = max(after_seq, latest_seq)`（不倒退游标）。`latest_seq` 为该快照的全库最大序号（空库 `0`），调用方须按 `next_after_seq` 循环拉取直至 `has_more == false`。 |

### 新增参数校验补充（统一返回 `invalid_argument`）
- `message_list`：`received_after` / `received_before` 为**闭区间**（按统一 UTC 比较 `>=` / `<=`），须为带时区 RFC 3339，若 `received_after > received_before` 返回 `invalid_argument`；非空字符串筛选为空/纯空白、枚举筛选越界、`limit` 不在 `1..100` 或非法 `cursor` 均返 `invalid_argument`。
- `message_triage`：`labels`（若提供）须为字符串数组且每个元素按 `trim().length > 0` 校验（原样精确去重）；`summary` 传 `null` 或 `""` 清空、纯空白字符串（如 `"   "`）返 `invalid_argument`；`override_human`（若提供）须为布尔值。
- `delivery_list` / `event_list`：非空字符串筛选为空/纯空白、枚举筛选越界、`limit` 不在 `1..100`、非法 `cursor`、`after_seq` 非非负整数或 `types` 含非法事件名均返 `invalid_argument`。

## 领取上限、队列顺序与过期结算规则

### 过期结算细化

当 `status == "claimed"` 且 `now >= lease_expires_at` 时，在单事务内按以下规则结算并同步写入对应事件（适用于启动恢复、单闹钟定时结算、`message_get`、`delivery_create` 幂等命中、`delivery_get`、`delivery_list`、`delivery_claim`、`delivery_report`）：

1. **目标已从配置移除，或目标为 `idempotency = "unknown"`**：
   - 转为不可逆终态 `status = "unknown"`、`finalized_by = "lease_expired"`、`updated_at = now`，保留 `claim_id`、`lease_expires_at`、`attempt_count`、`max_attempts`，写入固定错误 `{ "code": "lease_expired", "message": "..." }`。
   - 同事务追加事件：`delivery.unknown`。
2. **目标为 `idempotency = "delivery_id"` 且 `attempt_count < max_attempts`**：
   - 回退 `status = "pending"`、`updated_at = now`，清空 `claim_id` 与 `lease_expires_at`，保留 `attempt_count` 与 `max_attempts`。
   - 同事务追加事件：`delivery.pending`（`reason: "lease_expired"`）。
3. **目标为 `idempotency = "delivery_id"` 且 `attempt_count >= max_attempts`**：
   - 转为不可逆终态 `status = "unknown"`、`finalized_by = "lease_expired"`、`updated_at = now`，保留末次 `claim_id`、`lease_expires_at`、`attempt_count` 与 `max_attempts`，写入固定错误 `{ "code": "max_attempts_exceeded", "message": "..." }`。
   - 同事务追加事件：`delivery.unknown`。
   - 后续无法再次领取，迟到回报返回 `claim_not_active`；如需人工重试须用新 `request_id` 调用 `delivery_create`（将生成全新 `delivery.id`，原下游幂等键无法对本次新交付去重）。

### 队列顺序与 `delivery_list` 结算范围
- `delivery_claim` 按 `(updated_at ASC, created_at ASC, id ASC)` 选取待发记录：新创建的 `pending` 满足 `updated_at == created_at` 保持 FIFO；过期回退的记录因 `updated_at = now` 自然排到 `updated_at` 更早的等待记录之后，避免队头阻塞。
- `delivery_list` 须先按 `message_id` 与 `target_id` 的交集（两者均未指定则全库）原子结算所有已到期 `claimed` 并落盘写事件，再应用 `status`、`finalized_by` 筛选与游标分页。

## 领域事件与 MCP 实时推送

### 8 个领域事件清单

| 事件名 | 触发时机 | `entity_id` | 核心 `payload` 字段 |
|---|---|---|---|
| `message.received` | `message_create` 首次入库 | `message_id` | `message_id`, `source_id`, `external_id`, `kind`, `received_at` |
| `message.read_changed` | `message_set_read` 实际改变状态 | `message_id` | `message_id`, `read_status`, `read_at?` |
| `message.triaged` | `message_triage` 成功落盘 | `message_id` | `message_id`, `triage_status`, `triaged_by`, `labels`, `summary?`, `triaged_at` |
| `delivery.pending` | `delivery_create` 首次创建，或可幂等交付未超限过期回退 | `delivery_id` | `delivery_id`, `message_id`, `target_id`, `reason` (`created` \| `lease_expired`), `attempt_count`, `max_attempts` |
| `delivery.claimed` | `delivery_claim` 签发租约 | `delivery_id` | `delivery_id`, `message_id`, `target_id`, `claim_id`, `attempt_count`, `max_attempts`, `lease_expires_at` |
| `delivery.delivered` | `delivery_report` 写入 `delivered` | `delivery_id` | `delivery_id`, `message_id`, `target_id`, `claim_id`, `receipt` |
| `delivery.failed` | `delivery_report` 写入 `failed` | `delivery_id` | `delivery_id`, `message_id`, `target_id`, `claim_id`, `error` |
| `delivery.unknown` | `delivery_report` 写入 `unknown`，或租约到期转终态 `unknown` | `delivery_id` | `delivery_id`, `message_id`, `target_id`, `claim_id`, `finalized_by`, `attempt_count`, `max_attempts`, `error?` |

### MCP 传输升级与推送约定

1. **有状态 Streamable HTTP + `stdio` 统一推送**：
   - `http` 传输由无状态升级为**有状态 Streamable HTTP**（禁用 SDK EventStore，靠 `event_list` 与发送端循环领单兜底）：`POST /mcp`（`initialize`）签发 `Mcp-Session-Id` 并维护会话；`GET /mcp` 建立 SSE 下行通道；`DELETE /mcp` 关闭会话并清理订阅；对失效/未知会话返回 `404`。`/health` 保持不变。
   - **连接安全与生命周期**：无 `Origin` 请求头直接放行（兼容本地非浏览器 MCP 客户端），携带 `Origin` 头时仅放行 loopback（`localhost` / `127.0.0.1` / `[::1]`），其余返回 `403`；对无活跃 SSE 长连接的闲置会话执行超时回收；进程优雅退出时主动关闭所有活跃会话与 SSE 连接再关闭 SQLite。
   - **多进程可见性边界**：v0.2 的实时推送与单闹钟仅保证在**单常驻 HTTP 网关进程内**生效（真正 0 轮询）。跨进程直连共享 SQLite 不跨进程推送或刷新闹钟，统一通过 `event_list` 补拉；`stdio` 复用同一 `createMcpServer` 工厂与事件订阅机制（断开自动退订），但 `stdio` 下的 `resources/subscribe` 仅覆盖本进程内的写事件。
2. **MCP 原生 Resources 订阅（`capabilities.resources.subscribe = true`）**：
   - `resources/list` 列出全局资源与所有已配置目标的待发资源（URI 中 `target_id` 使用 `encodeURIComponent` 编码），并通过 `resources/templates/list` 暴露 `postperch://targets/{target_id}/pending`。未知 URI 或未配置 `target_id` 的读取/订阅直接报错；`resources/unsubscribe` 对未订阅 URI 幂等成功。
   - `resources/read` 为纯只读操作，固定返回 `mimeType: "application/json"` 及对应事件水位（保证资源内容变化与通知触发严格等价）：
     - `postperch://events` → `{ "latest_seq": <全库最大事件 seq, 空为 0> }`（任意事件提交触发通知）
     - `postperch://inbox` → `{ "latest_seq": <message.* 最大 seq, 无为 0> }`（任意 `message.*` 提交触发通知）
     - `postperch://targets/{encoded_target_id}/pending` → `{ "target_id": "<原值>", "latest_seq": <该目标 delivery.pending 最大 seq, 无为 0> }`（该目标产生 `delivery.pending` 触发通知）
   - **提交后广播与去重原则**：**任何提交了状态变更或写入了事件的事务**（包括读工具惰性结算，以及 `delivery_report` 提交结算后返回 `claim_not_active` 的路径）在 `COMMIT` 后均触发广播，单次事务内对同一 URI 最多推送 1 条 `notifications/resources/updated`；事务回滚不写事件也不广播。
   - **消费端标准用法（通知可丢失）**：通知仅作边沿唤醒提示，不保证离线送达（迁移存量 `pending`、订阅前积压或 SSE 断连期间均不补推）。发送端在**订阅建立、重连成功及每次收到通知后**均须循环调用 `delivery_claim` 直至返回 `null`；其他订阅方凭本地游标循环调用 `event_list(after_seq)` 直至 `has_more == false`。
3. **租约到期单闹钟（Next-Deadline Timer，仅常驻 HTTP 模式）**：
   - 启动恢复完成后及**任何提交了交付状态变更的事务**之后，查询当前库内 `MIN(lease_expires_at)`（仅限 `status = 'claimed'`）。
   - 无 `claimed` 记录时取消定时器（0 唤醒、0 轮询）；存在时仅维护 **1 个** `setTimeout`，延迟按 `clamp(deadline - now, 1, 2_147_483_647)` 计算（防止超过 32 位上限约 24.85 天时回绕，并防止提前 ~1ms 唤醒导致自旋）：唤醒时若 `now < deadline` 仅重挂不结算，否则执行原子过期结算、广播事件并重新对准下一条最早到期时间。
   - 该定时器仅用于无外部请求时及时触发事件，**不作为正确性的唯一驱动**；停机恢复与每次读写前原子结算保持不变。

## 验收标准

v0.2 验收须覆盖全部 **v0.1 五组既有不变量**（按新工具名回归通过），并额外验证以下 **6 组行为**：

1. **存量 v0.1 数据库无损迁移与配置校验**
   - 预置含 `pending`、有效 `claimed`、已到期 `claimed` 及已移除目标的 v0.1 库，以 v0.2 启动后无损迁移至 `user_version = 1`；精确断言默认阅读/分拣字段、`attempt_count`、`max_attempts` 与 `event_list` 初始 `latest_seq = 0`，并验证并发首次启动、二次重启幂等、调低配置不重置已固化上限，以及遇 `user_version > 1` 拒绝启动。
   - 对 `idempotency = "unknown"` 目标配置非 `1` 的 `max_attempts`（如 `0`、`-1`、`2`）时启动 fail-fast 报错。
2. **收件箱检索与稳定游标分页（`message_list`）**
   - 按 `source_id`、`kind`、`read_status`、`triage_status`、`triaged_by`、`label`、`received_after`/`received_before`（闭区间、含跨时区偏移）及已移除历史 `source_id` 筛选准确。
   - 沿 `next_cursor` 按 `(received_at DESC, id DESC)`（含同毫秒按 `id DESC`）完整翻页无漏无重；翻页中途有新消息写入时后续页不重复。非法 `cursor` 或 `received_after > received_before` 返回 `invalid_argument`。
3. **独立阅读、站内分拣消费与防误覆盖（`message_set_read`、`message_triage`）**
   - `message_set_read` 切换已读/未读，重复设为已读幂等不改 `read_at` 且不重复发事件；取消已读清空 `read_at`。
   - Agent 调用 `message_triage(actor = "agent")` 写 `summary`、`labels`（保序去重）并设为 `dismissed` 或 `triaged`；人工（`actor = "human"`）覆盖状态并验证省略保留 vs `null`/`""` 清空 `summary`（纯空白串返 `invalid_argument`）。
   - 人工设为非 `untriaged` 状态后，`actor = "agent"` 不带 `override_human` 返回 `conflict`；显式传 `override_human: true` 可更新；人工重置为 `untriaged` 后，后台 Agent 不带 `override_human` 可正常重新分拣；`message_triage` 实质无变化时幂等不刷新 `triaged_at` 且不发 `message.triaged`。
   - 阅读/分拣不影响 `Delivery`（`dismissed` 仍允许显式 `delivery_create`）；重复 `message_create` 命中去重保留首次内容快照与当前阅读/分拣状态且不发新事件；`message_create` 误传只读状态字段返 `invalid_argument`。
4. **交付单条/列表查询与一致过期结算（`delivery_get`、`delivery_list`）**
   - 按 `message_id`、`target_id`、`status`、`finalized_by` 筛选与游标分页准确。
   - 存在已到期未结算的 `claimed` 交付时，直接调用 `delivery_get` 或 `delivery_list`（含带 `status = "pending"` / `status = "unknown"` 筛选）能先原子结算落盘并写对应事件，再命中筛选并返回最新一致状态。
5. **领取上限（`max_attempts`）、重试让位与超限收敛**
   - `delivery_id` 目标配 `max_attempts = 2`。D1 被领（`attempt_count = 1`）后创建 D2（`pending`）；推进时钟使 D1 过期回退 `pending` 后，下一次 `delivery_claim` 优先领出 `updated_at` 更早的 D2，随后再领出 D1（`attempt_count = 2`）。
   - D1 第 2 次过期后不再回退 `pending`，直接转终态 `unknown`（`finalized_by = "lease_expired"`、`error.code = "max_attempts_exceeded"`），保留末次 `claim_id` 与 `lease_expires_at`；后续不可再领，迟到回报返 `claim_not_active`；停机重启后状态完整保留。
6. **事件落盘、实时唤醒推送与断线补拉（Outbox + MCP Subscribe + 单闹钟）**
   - 经有状态 HTTP（`POST /mcp` + `GET /mcp` SSE）订阅 `postperch://targets/{encoded}/pending`、`postperch://inbox` 与 `postperch://events`：
     - `message_create` 首次入库实时推送 `postperch://inbox` 更新（重复去重不推）；
     - `delivery_create` 实时推送 `postperch://targets/{encoded}/pending` 更新，发送端按循环领空约定消费 `delivery_claim`；
     - 租约到期且**无任何外部工具调用**时，单闹钟在有界时间内完成结算并实时推送 `postperch://targets/{encoded}/pending`（未超限）或 `postperch://events`（超限 / `unknown` 目标），并用可控时钟验证 `now == lease_expires_at` 边界。
   - 事务与去重断言：事务回滚不留事件也不推送；`delivery_report` 过期提交结算并返回 `claim_not_active` 时对应事件仍落盘并广播；幂等重送/无变化操作不写重复事件；`event_list` 在带过滤且超过单页 `limit` 时沿 `next_after_seq` 翻页零遗漏。
   - 协议与生命周期断言：验证 `resources/read` 三个 URI 水位结构（含特殊字符 `target_id` 编码）、非法 `Origin` 返 `403`、`DELETE /mcp` 后不再收到推送且复用会话返 `404`；在 `stdio` 传输上验证订阅 `postperch://inbox` 后同进程写入能收到 `notifications/resources/updated`。
