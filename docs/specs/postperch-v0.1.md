# PostPerch v0.1 Spec（修订草案）

> **历史归档参考规格**：本文档记录已于阶段 C `PR-C4` 正式退场的早期 TypeScript 原型栈（开发里程碑 `v0.1`，非已发布版本），仅保留用于历史设计追溯；当前主线架构与实现请查阅 [PostPerch Desktop 正式规格](desktop.md) 与 [架构说明](../architecture.md)。
> 字段名、工具名、状态名和错误码是首版实现与验收的建议默认值。
> 历史说明：本文档中的 `v0.1` 仅表示早期开发里程碑，不代表已发布的 SemVer 产品版本；产品版本治理见 [版本管理与发布说明](../release.md)。

## 产品目标

PostPerch（仓库名 `postperch`）是一个给个人用的消息中转站。工作邮件、GitHub Issue、飞书消息、公众号和博客内容可以进入同一个收件箱。用户可以自己读、自己分拣，或让 Agent 协助分拣，再把选中的消息交给人或 Agent。PostPerch 的职责到交付为止。

## v0.1 范围

首版交付一个可运行的本地 MCP 服务与持久化记录，用模拟来源、模拟发送端和模拟目标跑通「收消息 → 读回 → 显式创建交付 → 领取 → 回报 → 查状态」。来源和发送适配器各自对接外部系统。本体保存消息和交付状态，发送端主动领取并向下游发送。

- 首版面向单用户和受控的本地调用，提供五个 MCP 工具（`submit_message`、`get_message`、`create_delivery`、`claim_delivery`、`report_delivery`）。
- 通过 `get_message` 凭已知的 `message_id` 查询消息及关联交付。列表和状态筛选留待后续设计。
- 对支持按 `delivery.id` 去重的目标，租约到期后可再次显式领取。首版暂不设重领次数上限。

数据库、语言和框架的选型留待实现阶段。其他产品范围见「后续设计」。

## 静态配置与权限边界

本体启动时读取以下静态配置。

| 配置项 | 必填字段 | 约定 |
|---|---|---|
| 来源白名单（`sources`） | `source_id` | 允许写入消息的接入实例标识集合。 |
| 目标白名单（`targets`） | `target_id` | 允许创建和领取交付的目标集合。可选的 `idempotency` 取 `delivery_id`（下游保证按 `delivery.id` 去重）或 `unknown`（幂等能力未知，默认值）。 |
| 租约时长（`lease_ttl`） | 正数时长 | 每次 `claim_delivery` 签发 `lease_expires_at` 所用的有效期，须可配置（便于生产与验收测试使用不同时长）。 |

- `submit_message` 只接受已配置的 `source_id`。`create_delivery` 和 `claim_delivery` 只接受已配置的 `target_id`。恢复或结算已入库的交付时，如果目标已从配置移除，按 `idempotency = "unknown"` 处理。
- 本地运行方式可以为连接或进程绑定可信来源。存在绑定时，本体从绑定确定 `source_id`，并拒绝与绑定冲突的显式入参。
- 白名单校验只确认来源和目标是否已注册。受控本地环境内的调用方可以调用全部五个工具，多主体身份验证和角色隔离留待后续设计。

## 数据结构

### 核心记录

| 记录 | 字段 | 约定 |
|---|---|---|
| `Message` | 必填：`id`、`source_id`、`external_id`、`kind`、`title`、`content`、`content_type`、`received_at`。<br>可选：`occurred_at`、`original_url`、`metadata`。 | 本体生成 `id` 和 `received_at`。唯一去重键为 `(source_id, external_id)`，分别表示接入实例与该实例内的稳定消息标识。同键重复提交保留首次入库快照。 |
| `Delivery` | 必填：`id`、`message_id`、`target_id`、`request_id`、`status`、`created_at`、`updated_at`。<br>按状态附带：`claim_id`、`lease_expires_at`、`finalized_by`、`receipt`、`error`。 | 一条消息可有多次交付。`request_id` 在同一持久化数据库内全局唯一。发送端重发同一次交付时，始终使用该交付的 `id` 作为下游幂等键。 |

### 字段类型与状态留存约束

- **文本与元数据** `source_id`、`external_id`、`kind`、`title`、`message_id`、`delivery_id`、`target_id`、`request_id`、`claim_id` 为非空字符串。`content` 为字符串（允许空串）。`content_type` 仅允许 `text/plain`、`text/markdown` 或 `text/html`。`original_url`（若提供）为非空 URL 字符串。`metadata`（若提供）为 JSON 对象（不得为数组或标量）。
- **时间格式** 所有时间字段均为带时区的 RFC 3339 字符串。本体生成的时间字段（`received_at`、`created_at`、`updated_at`、`lease_expires_at`）须统一规范为 UTC（如 `Z` 结尾），且过期比较基于统一时间语义（不因不同时区偏移字符串直接字典序比较而出错）。
- **回执与错误结构**
  - `receipt`：非空 JSON 对象（至少包含一个键值对，不得为数组、标量或空对象 `{}`，用于承载下游受理回执信息）。
  - `error`：JSON 对象，至少包含非空字符串字段 `code` 与 `message`（可附可选 `details`）。
- **按状态附带的 `Delivery` 字段**
  - `pending`：`claim_id`、`lease_expires_at`、`finalized_by`、`receipt`、`error` 均为空/省略。
  - `claimed`：必含当前生效的 `claim_id` 与 `lease_expires_at`。`finalized_by`、`receipt`、`error` 为空/省略。
  - `delivered`：`finalized_by = "sender"`，必含促成终态的 `claim_id` 与非空 `receipt`，`lease_expires_at` 与 `error` 为空/省略。
  - `failed`：`finalized_by = "sender"`，必含促成终态的 `claim_id` 与非空 `error`，`lease_expires_at` 与 `receipt` 为空/省略。
  - `unknown`：不含 `receipt`，必含 `claim_id` 与 `finalized_by`：
    - 发送端已被接受的回报：`finalized_by = "sender"`，`lease_expires_at` 为空/省略，`error` 可选（若提供须符合 `error` 结构）。
    - 服务端因租约到期记下：`finalized_by = "lease_expired"`，`error` 由本体写入固定语义错误（如 `{ "code": "lease_expired", "message": "..." }`），并保留到期时的 `claim_id` 与 `lease_expires_at` 供审计。

读取和发送使用同一个 `Message` 结构，正文、原文引用和来源信息随消息完整保存。

## MCP 工具

### 工具清单

| 工具 | 输入 | 返回 | 核心行为与边界 |
|---|---|---|---|
| `submit_message` | 必填：`source_id`（若存在可信来源绑定可省略或须一致）、`external_id`、`kind`、`title`、`content`、`content_type`。<br>可选：`occurred_at`、`original_url`、`metadata`。<br>（禁止传入 `id`、`received_at`） | `{ message, deduplicated }` | 先完成来源白名单/绑定与全部入参校验，再在原子事务内按 `(source_id, external_id)` 写入或命中已有记录。命中时返回首次入库快照与 `deduplicated: true`，不因后续载荷变化而覆盖。不同 `source_id` 使用相同 `external_id` 视为独立消息。 |
| `get_message` | 必填：`message_id` | `{ message, deliveries }` | 原子读取消息并先对其关联的已到期 `claimed` 交付执行过期结算，再返回完整 `message` 及按 `created_at` 升序（同时间戳按 `id` 升序）排列的 `deliveries`。不存在返回 `not_found`。 |
| `create_delivery` | 必填：`message_id`、`target_id`、`request_id` | `{ delivery, deduplicated }` | 只接受已配置的 `target_id`。`request_id` 在同一持久化数据库内全局唯一：命中且 `(message_id, target_id)` 一致时，先结算该记录可能的过期状态并返回该既有交付与 `deduplicated: true`（无论其处于待发、已领或终态，均不重置）。`message_id` 或 `target_id` 任一不一致则返回 `conflict`。新请求须校验 `message_id` 存在后创建 `pending` 记录并返回 `deduplicated: false`。 |
| `claim_delivery` | 必填：`target_id` | `{ delivery, message }`（空队列返回 `{ delivery: null, message: null }`） | 只接受已配置的 `target_id`（未配置直接报错，不得返回 `delivery: null`）。在单事务内先结算该目标的过期领取，再原子挑选一条 `pending` 记录签发全新 `claim_id` 与 `lease_expires_at` 后返回。本体仅开放待领状态，由发送端主动拉取并发往目标。 |
| `report_delivery` | 必填：`delivery_id`、`claim_id`、`outcome`（仅限 `delivered`、`failed`、`unknown`）。<br>条件：`receipt`、`error` | `{ delivery }` | 校验 `outcome` 与 `receipt`/`error` 配对后，按下方原子顺序处理。仅允许当前未过期的匹配领取写入终态。仅允许**已被本体接受**的同一领取以完全一致的载荷幂等重送。其余回报均被拒绝，已到期的租约仍按统一规则结算。 |

### `report_delivery` 载荷配对规则

- `outcome = "delivered"`：必须提供非空 `receipt`，不得提供 `error`。记录只在本体收到并提交成功回执后成为 `delivered`。
- `outcome = "failed"`：必须提供合法 `error`，不得提供 `receipt`。
- `outcome = "unknown"`：不得提供 `receipt`，`error` 可选。

### 统一错误语义

所有 MCP 工具都应按下表返回对应的错误。

| 错误码 | 触发场景 |
|---|---|
| `invalid_argument` | 必填字段缺失或类型错误、枚举/时间戳/`metadata` 格式非法、误传只读字段（`id`/`received_at`）、`source_id` 或 `target_id` 未配置（或与可信来源绑定冲突）、`outcome` 与 `receipt`/`error` 配对不合法。 |
| `not_found` | `get_message` / `create_delivery` 指定的 `message_id` 不存在，或 `report_delivery` 指定的 `delivery_id` 不存在。 |
| `conflict` | `create_delivery` 复用既有 `request_id` 但 `message_id` 或 `target_id` 不同。或 `report_delivery` 对已被接受的同一 `claim_id` 重送了不同的 `outcome`/`receipt`/`error`。 |
| `claim_not_active` | `report_delivery` 中的 `claim_id` 不匹配，领取已过期或已被替代，交付仍在待发、已由其他领取终结，或已由本体因租约到期记为 `unknown`。 |

## 交付状态、租约过期与原子处理顺序

### 状态机

`Delivery` 共有 5 个状态：`pending`、`claimed`、`delivered`、`failed`、`unknown`。

- `pending`：待发，等待发送端通过 `claim_delivery` 显式领取。
- `claimed`：已被某次领取持有，有效租约期为 `now < lease_expires_at`。
- `delivered` / `failed` / `unknown`：均为**不可逆终态**，分别表示下游已受理、明确未受理、是否受理未知。下游受理后的后续业务处理由下游自行管理。若需针对 `failed` 或 `unknown` 重新发起交付，调用方必须使用新的 `request_id` 显式调用 `create_delivery`。

合法状态转移如下。

- `pending → claimed`：由 `claim_delivery` 触发，签发全新 `claim_id` 与 `lease_expires_at`。
- `claimed → delivered | failed | unknown`：在 `now < lease_expires_at` 时由匹配 `claim_id` 的 `report_delivery` 触发，写入 `finalized_by = "sender"`。
- `claimed → pending`（仅限 `idempotency = "delivery_id"` 目标）：当 `now >= lease_expires_at` 时由过期结算触发，清空当前 `claim_id` 与 `lease_expires_at`，重新进入待领队列，等待发送端下一次显式调用 `claim_delivery` 并以同一 `delivery.id` 恢复投递。
- `claimed → unknown`（仅限 `idempotency = "unknown"` 目标）：当 `now >= lease_expires_at` 时由过期结算触发，写入 `finalized_by = "lease_expired"` 与服务端过期 `error`，留给用户核实，不再允许领取。

### 一致的过期结算规则

本体不依赖纯内存定时器作为租约过期的唯一驱动。过期判定始终以持久化存储中的 `lease_expires_at` 与服务端当前 UTC 时间 `now` 比较为准，并在**启动恢复**以及每次涉及交付的读写事务（`get_message`、`create_delivery` 幂等命中、`claim_delivery`、`report_delivery`）内执行同构的原子结算，确保任何工具读到的过期后状态完全一致：

- `idempotency = "delivery_id"` 目标的过期 `claimed` 统一结算为 `pending`（等待发送端重新显式领取，本体不自动发送）。
- `idempotency = "unknown"` 目标的过期 `claimed` 统一结算为终态 `unknown`（`finalized_by = "lease_expired"`），即使没有发送端再次领取，`get_message` 也会结算并返回 `unknown`。

### 并发领取与 `report_delivery` 原子处理顺序

1. **`claim_delivery(target_id)` 原子顺序**（单事务内执行，保证多发送端并发互斥）：
   1. 校验 `target_id` 已配置。未配置直接返回 `invalid_argument`。
   2. 以事务内统一的 UTC 时间 `now` 结算该 `target_id` 下所有 `status == "claimed" && lease_expires_at <= now` 的记录（可幂等目标回退 `pending`，未知幂等目标转 `unknown` 且 `finalized_by = "lease_expired"`）。
   3. 原子挑选该 `target_id` 下最早创建（`created_at` 升序，`id` 升序）的 1 条 `pending` 记录。若无，则提交步骤 2 的结算并返回 `{ delivery: null, message: null }`。
   4. 生成全局唯一的新 `claim_id` 与 `lease_expires_at = now + lease_ttl`，将记录更新为 `status = "claimed"` 并更新 `updated_at`，读取同结构 `message`，提交持久化事务后返回 `{ delivery, message }`。
   5. 多个发送端并发调用 `claim_delivery` 竞争同一条待发记录（包括刚过期的可重领记录）时，存储事务/条件更新保证恰好 1 个发送端领取成功，其余发送端转向下一条记录或返回 `{ delivery: null, message: null }`。

2. **`report_delivery(delivery_id, claim_id, outcome, receipt?, error?)` 原子顺序**（单事务内执行）：
   1. 校验参数完整性以及 `outcome` 与 `receipt`/`error` 配对。不合法直接返回 `invalid_argument`。
   2. 查询 `delivery_id`。不存在返回 `not_found`。
   3. **优先判断已接受回报的幂等重送** 若记录已处于终态（`delivered`/`failed`/`unknown`）、`finalized_by == "sender"` 且 `record.claim_id == claim_id`：
      - 若 `(outcome, receipt, error)` 与已落库值一致，即使原租约已到期，也返回 `{ delivery: record }`。
      - 若任一字段不同，返回 `conflict` 并保留原记录。
   4. **结算当前过期租约** 以服务端 UTC 时间 `now` 检查，若 `record.status == "claimed"` 且 `now >= record.lease_expires_at`：
      - 按目标幂等能力原子执行过期结算（回退 `pending` 或转为 `unknown` 且 `finalized_by = "lease_expired"`）并提交落盘，然后返回 `claim_not_active`。
      - 过期后、重领前到达的回报也会被拒绝。服务端结算得到的 `unknown` 不会匹配步骤 3 的幂等重送条件。
   5. **校验有效领取并写入终态** 仅当 `record.status == "claimed"` 且 `record.claim_id == claim_id`（此时必有 `now < record.lease_expires_at`）时，写入 `status = outcome`、`finalized_by = "sender"`、`receipt`/`error`、`updated_at = now`（保留 `claim_id`，清空 `lease_expires_at`），提交持久化事务后返回 `{ delivery: record }`。
   6. 其余全部情况（如记录为 `pending`、`claim_id` 已被后续领取替代、已由其他领取终结或已由 `lease_expired` 终结）一律返回 `claim_not_active`，不改写记录。

## 持久化、崩溃与重启恢复

- **先落盘后响应** 所有写操作（`submit_message`、`create_delivery`、`claim_delivery`、`report_delivery` 以及读写触发的过期结算）必须在持久化事务提交落盘之后才返回 MCP 响应。
- **持久化即唯一真相源** 去重索引 `(source_id, external_id)`、`request_id` 全局唯一索引、待发队列、当前 `claim_id`、`lease_expires_at` 与 `finalized_by` 均以持久化存储为权威状态，不依赖仅存内存的队列、缓存或定时器。
- **启动恢复与重启可续跑** 本体崩溃或重启后，在对外服务前按服务端 UTC 时间对停机期间到期的 `claimed` 记录执行一次过期结算。重启后不仅凭已知 `message_id` 可读回消息与交付，且重启前已建立的幂等键、`pending` 待发记录以及未过期的有效 `claim_id` 均可持续流转并正常完成。
- **响应丢失容错** 若本体在提交 `claim_delivery` 后、响应送达发送端前崩溃或断连，发送端未拿到 `claim_id`。租约到期后，可幂等目标的交付回到 `pending` 可由后续 `claim_delivery` 恢复，未知幂等目标的交付转为 `unknown`（`finalized_by = "lease_expired"`）交由人工核实。

## 验收标准

模拟目标配置至少包含两类实例：一类声明 `idempotency = "delivery_id"`（按 `delivery.id` 去重），一类声明 `idempotency = "unknown"`（或省略配置走默认）。验收需覆盖以下五组行为。

1. **入站提交、校验与读回**
   - 模拟来源经 MCP 提交一条 Issue，返回 `deduplicated: false` 及本体生成的 `id` 与 UTC `received_at`。凭该 `message_id` 调用 `get_message` 读回后，标题、正文、类型、来源、原文链接、时间及 `metadata` 完整一致。
   - 提交未配置的 `source_id`、非法 `content_type`、非对象 `metadata` 或误传 `id`/`received_at` 时，返回 `invalid_argument` 且不写入记录。
2. **入站幂等与作用域隔离**
   - 同一来源重复提交同一个 `external_id`（含并发重复提交，以及载荷内容发生变化的二次提交），均返回首次入库的同一 `message.id` 与首次快照，且重复调用返回 `deduplicated: true`。
   - 不同已配置 `source_id` 提交相同的 `external_id`，生成两条独立消息与不同 `message.id`。
3. **显式交付、创建幂等、正常领取与回报幂等**
   - 为消息向已配置目标显式创建交付，返回 `deduplicated: false`。用同一 `request_id` 与相同参数重试只返回同一条交付且 `deduplicated: true`。用同一 `request_id` 配合另一条已有消息或另一个已配置目标调用时，返回 `conflict`。向未配置 `target_id` 创建或领取交付均返回 `invalid_argument`（`claim_delivery` 不得返回 `delivery: null`）。
   - 使用新的 `request_id` 可为同一消息创建第二条交付。目标无待发记录时 `claim_delivery` 返回 `{ delivery: null, message: null }`。
   - 模拟发送端领取后向模拟目标交付，带回执回报 `delivered`，`get_message` 读到 `delivered`、`finalized_by = "sender"` 与回执。同一 `claim_id` 用相同回执重送（含租约到期后重送）仍幂等成功。若改报另一个合法结果，或修改回执内容，则返回 `conflict`。
4. **并发领取、租约过期恢复、未知幂等转 `unknown` 与迟到回报拦截**
   - 两个模拟发送端并发调用 `claim_delivery` 竞争同一条 `pending`（及刚过期回退 `pending`）记录时，恰好 1 个领取成功，另 1 个返回 `delivery: null`。
   - 针对 `idempotency = "delivery_id"` 模拟目标：发送端领取后退出，或在下游受理后丢失回执。租约过期后，过期领取在重领前发出的迟到回报被拒绝（`claim_not_active`），此时 `get_message` 返回 `pending`。随后模拟发送端显式调用 `claim_delivery` 获得新 `claim_id` 并用同一 `delivery.id` 恢复投递，模拟目标仅受理一次，回报后成为 `delivered`。旧 `claim_id` 的迟到回报无法改写结果并返回 `claim_not_active`。
   - 针对 `idempotency = "unknown"` 模拟目标：发送端领取后不回报直至租约过期。即使无任何发送端再次调用 `claim_delivery`，`get_message` 也读到 `status = "unknown"` 与 `finalized_by = "lease_expired"`。后续 `claim_delivery` 不会再次领出该记录。原 `claim_id` 迟到提交任何 `outcome`（包括 `outcome = "unknown"`）均返回 `claim_not_active`，不得视为幂等重送。
5. **重启持久化、状态续跑与终态区分**
   - 停机前保留已入库的消息和一条 `pending` 交付，并让一条 `claimed` 交付在重启时仍有效。为两类目标各准备一条在停机期间到期的 `claimed` 交付。重启后凭已知 `message_id` 调用 `get_message`，可完整读回消息和交付。
   - 重放重启前的 `(source_id, external_id)` 与 `request_id` 仍命中幂等。重启前 `pending` 的交付可被正常领取并完成。重启前未过期的 `claimed` 交付凭原 `claim_id` 仍可成功回报。停机期间到期的两条交付分别结算为 `pending` 和 `unknown`，其中 `unknown` 的 `finalized_by` 为 `lease_expired`。
   - 发送端在租约内分别回报 `failed` 与 `unknown` 时，`get_message` 能明确区分 `failed`、发送端回报的 `unknown`（`finalized_by = "sender"`）以及租约到期记下的 `unknown`（`finalized_by = "lease_expired"`）。`delivered`、`failed`、`unknown` 均为不可逆终态，无法被再次领取或改写。

## 后续设计

- 分拣用 **Triage**。用户可以在应用内处理，也可以请 Agent 根据自己的偏好协助。分类规则、Agent 的启动方式和自动派发条件待单独设计。
- 阅读 UI、收件箱/交付列表检索、消息更新同步、重领上限与死信策略、插件的安装和运行方式、真实来源与下游的对接，以及多主体/公开部署所需的鉴权和传输配置，后续按真实接入需求设计。阅读、分拣和交付状态各自独立。
- 图标方向已记录。下方是打开的箱子，上方是邮件和折角纸页等信息载体，载体下方有朝向箱口的短拖尾。现有草图供参考，正式图标后续再设计。
