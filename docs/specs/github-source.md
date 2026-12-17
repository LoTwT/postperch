# GitHub 只读来源插件规格

本文档覆盖 PostPerch 两套 GitHub 只读来源插件规格：

- **第一部分（当前主推 · Desktop 官方插件）**：`postperch.github-source`（位于 `apps/desktop/plugins/official/github-source/github-source.ts`，经 `//go:embed` 注册至 Desktop 官方插件目录，运行于 `moejs@v0.2.0-alpha.3` 沙箱，严格仅限公开仓库，支持 Issues / PRs / Releases 三流增量同步）。
- **第二部分（维护冻结 · 旧 TS 进程外插件）**：`@postperch/github-source`（位于 `plugins/github-source/`，供旧 TS HTTP MCP 网关使用）。

---

## 第一部分：PostPerch Desktop 官方 `postperch.github-source` 插件（`M6-1` / `M6-2a` / 阶段 B `v1.2.0`）

### D1. 分发边界、零预装与运行时约束

- **源码与嵌入**：单文件 TypeScript 源码位于 `apps/desktop/plugins/official/github-source/github-source.ts`，在 `apps/desktop/plugins/official/catalog.go` 中经 `//go:embed` 注册为只读官方目录条目（ID `postperch.github-source`、名称 `GitHub 公开仓库来源`、版本 **`1.2.0`**、角色 `source`）。
- **零预装、零特权与升级兼容**：全新启动时已安装插件数恒为 `0`；用户通过「插件管理 → 官方插件目录 → 审查并导入」触发内容寻址落盘，与本地插件一致走 `PreviewArtifact` 零代码执行预审、静态权限弹窗（实时展示派生五元组与 `30s` / `5 MiB` 非默认运行预算）与双哈希绑定显式授权。已安装的 `v1.0.0` / `v1.1.0` 实例经 Schema v3→v4 迁移回填宿主持久实体并通过官方目录标准升级差异审阅原子升级至 `v1.2.0`，保留原配置、凭据、暂停状态与游标 checkpoint（平滑忽略旧 checkpoint 中的 `items` 字段并升级为 `schema_version: 2`，未重存的 `"tracked_close_action": "notify"` 在运行时自动等价于 `"update_entity"`，并在 UI 表单中经 `x-enum-aliases` 自动归一化显示与保存）。
- **`moejs@v0.2.0-alpha.3` 约束**：纯 type-stripping TypeScript（不使用 `enum`、带值 `namespace`、构造函数参数属性，0 模块导入）；零 Node 内置依赖，使用纯 JS UTF-8 字节计数与完整 Unicode 码点安全截断（正确处理 UTF-16 surrogate pairs，不劈裂 CJK/emoji），使用 `host.crypto.sha256` 计算哈希，并通过同步 `host.entities.lookup(keys)` 与 `host.commitBatch` 严格 `Entry`（含 `expect` 与强制 `expected_revision` CAS）与宿主实体模型交互。

### D2. Manifest 权限、预算与 `config_schema`（`v1.2.0`）

- **运行预算（`limits`）**：`run_timeout_ms: 30000`（30 秒，低于宿主 60 秒天花板）、`max_response_bytes: 5242880`（5 MiB，低于宿主 16 MiB 天花板）。
- **网络与凭据权限**：
  - `permissions.network.hosts: ["api.github.com"]`，`allow_public_redirects: false`（禁止任何 `3xx` 重定向）；
  - `permissions.secrets: ["github_pat"]`（Fine-grained PAT，显式可选凭据，仅用于将公开仓限流由 60/h 提至 5,000/h）；
  - 单条统一 `auth_bindings`：`secret_ref: "github_pat"`、`repo_config_key: "repos"`、`repo_streams: ["issues", "pulls", "releases"]`、`optional: true`、`require_public_only: true`、`scheme: "https"`、`host: "api.github.com"`、`methods: ["GET"]`、`header_name: "Authorization"`、`header_template: "Bearer {{secret}}"`、`disallow_query_on_exact: true`、`allowed_query_params: ["state","sort","direction","per_page","since","page","after","before","cursor"]`。
- **配置 Schema（`config_schema`，按 `x-order` `1..17` 顺序渲染）**：

| `x-order` | 字段 | 类型 | 必填 | 默认值 | 约束与说明 |
|---:|---|---|---|---|---|
| 1 | `repos` | `string[]` | 是 | - | `minItems: 1`、`maxItems: 20`，每项 `<owner>/<repo>`（UI 自动去空白与空行，运行时小写规范化去重） |
| 2 | `include_issues` | `boolean` | 否 | `true` | 是否同步 Issues（`github.issue`） |
| 3 | `issue_state` | `string` (`enum`) | 否 | `"open"` | 枚举 `["open", "all"]`（`x-enum-labels`：`仅开放 (open)` / `全部状态 (all)`）；仅控制未跟踪 Issue 入库范围，API 查询仍保持 `state=all` 以支持已跟踪关闭事件 |
| 4 | `include_pull_requests` | `boolean` | 否 | `true` | 是否同步 Pull Requests（`github.pull_request`） |
| 5 | `pr_state` | `string` (`enum`) | 否 | `"open"` | 枚举 `["open", "all"]`（`x-enum-labels`：`仅开放 (open)` / `全部状态 (all)`）；仅控制未跟踪 PR 入库范围，API 查询仍保持 `state=all` |
| 6 | `include_draft_prs` | `boolean` | 否 | `false` | 关闭时跳过未跟踪草稿 PR 且**不创建宿主实体**，待其转为 Ready for Review 时作为新开放 PR 发现 |
| 7 | `include_releases` | `boolean` | 否 | `true` | 是否同步 Releases（`github.release`，不含裸 Git Tags） |
| 8 | `include_prereleases` | `boolean` | 否 | `false` | 是否包含标记为 `prerelease` 的 Release（`draft` 始终过滤） |
| 9 | `tracked_close_action` | `string` (`enum`) | 否 | `"update_entity"` | 枚举 `["update_entity", "ignore"]`（`x-enum-labels`：`更新实体状态（推送时间线）` / `静默忽略关闭`；`x-enum-aliases: { "notify": "update_entity" }`）；运行时同步将旧值 `"notify"` 映射为 `"update_entity"`。控制已跟踪开放实体关闭/合并时推送实体状态更新（`change: "terminal"`）或提交静默 `observed` Entry 仅更新宿主实体状态（零消息/零事件，完整保留后续重开 `revive` 精确检测） |
| 10 | `notify_on_metadata_changes` | `boolean` | 否 | `false` | 关闭时抑制三流（Issues / PRs / Releases）生命周期未变、仅标题/标签/Reviewer/Release Tag 变动的噪音，并通过静默 `observed` Entry 刷新宿主实体 `observed_hash`（避免后续切回 `true` 时重放历史编辑） |
| 11 | `ignore_bots` | `boolean` | 否 | `true` | 跳过 `user.type === "Bot"` 或 `login` 以 `[bot]` 结尾（大小写不敏感）的账号，同时检查 Issues/PRs `user` 与 Releases `author` |
| 12 | `include_labels` | `string[]` | 否 | `[]` | 可选；大小写不敏感命中任一标签才通过，留空不限（不影响 Releases） |
| 13 | `exclude_labels` | `string[]` | 否 | `[]` | 可选；大小写不敏感命中任一标签则跳过，**优先级严格高于 `include_labels`**（不影响 Releases） |
| 14 | `max_initial_items_per_stream` | `integer` | 否 | `20` | `1..200`；仅首次基准扫描（`watermark == null`）生效，**仅计入 `host.entities.lookup` 未命中的真正新实体**，按最新优先最多入库 `N` 条 |
| 15 | `initial_lookback_hours` | `integer` | 否 | `24` | `1..168` 小时 |
| 16 | `poll_interval_seconds` | `integer` | 否 | `300` | `60..86400` 秒 |
| 17 | `max_content_bytes` | `integer` | 否 | `16384` | `1024..65536` UTF-8 字节（默认 16 KiB） |

### D3. 公开仓双重门禁、首次最新 N 条策略、过滤降噪与三流状态机

1. **每轮每仓全量公开性预检（无元数据 ETag 缓存）**：
   - 每轮对每个仓库执行 `GET https://api.github.com/repos/<owner_lower>/<repo_lower>`（**绝不发送 `If-None-Match` / `If-Modified-Since`**）；
   - Go 宿主 `NetworkGuard` 与插件双重校验 `200 OK`、`id > 0`、`full_name` 大小写不敏感匹配、`private === false`；验证通过后宿主原子注册 `/repositories/<repo_id>/{issues,pulls,releases}` 派生分页路径；
   - 若为私有、异常、公转私或 `3xx`，宿主立即撤销运行期核验态与派生绑定（0 流请求），插件记录诊断与仓级退避并跳过该仓；私转公后下轮自动恢复。若仓库 `repo_id` 变更则重置流基线。
2. **首次基准扫描上限（`max_initial_items_per_stream`，默认 `20`）、重装恢复零重复与方向切换**：
   - 仅在 `st.watermark == null` 的首次基准扫描生效，后续增量同步不受该上限约束；**首扫配额仅限创建新实体（`!existing`），绝不截断回看窗口内已跟踪实体**：达到配额后继续跳过后续 `!existing` 新条目并完整核对窗口内所有已跟踪实体（`existing != null`）的状态变更或静默更新，仅在越过回看时间下限（`history_floor` / `stop_before`）、分页结束或 `22s` 软超时/页预算让出时停止，历史实体零重复入库且不消耗首扫配额；
   - **卸载并恢复历史来源（无旧 checkpoint）的回看窗口边界**：重装并绑定恢复来源后首次同步无历史 checkpoint，插件按 `initial_lookback_hours` 窗口从新到旧扫描，对窗口内所有已存在宿主实体通过 `host.entities.lookup` 精确比对 `{ state, hash, seq }`——未变化者零重复入库、有真实状态变化者准确续接原实体（`seq + 1`），即便前序新实体已先占满 `max_initial_items_per_stream` 亦绝不漏检窗口内排在后面的已跟踪实体；而早于 `initial_lookback_hours` 且近期未产生 `updated_at` 变动的更旧条目不在首次回看窗口内，待其下次上游发生更新进入增量窗口时再经 `host.entities.lookup` 无缝挂接原实体；
   - **Issues 首次扫描（`watermark == null`）采用 `sort=updated&direction=desc`**（附带 `since = history_floor - 1s`），在回看窗口内按最新优先最多入库 `max_initial_items_per_stream` 条新匹配项（被过滤项与已存在实体不占用配额），完整扫完回看窗口（含核对窗口内全部已跟踪实体）后将 `watermark` 推进到已扫描最新时间戳并按末条新入库时间收紧 `history_floor`（防止后续增量回补被配额跳过的更旧未跟踪条目）；进入增量阶段（`watermark != null`）后自动切回 `direction=asc` + `since = max(watermark - 60s, history_floor) - 1s` + 跨页同秒 `pass_ids`（上限 `2000`，溢出保护）双轮不动点校验；
   - **PRs**（`direction=desc`）与 **Releases**（最新在前）同样仅用 `max_initial_items_per_stream` 限制新实体创建，继续完整核对回看窗口内全部已跟踪实体，窗口结束后推进 `watermark` 并收紧 `history_floor`；
   - 若首次扫描全部条目均被过滤或均已存在且未变化（0 条新增），正常结束扫描并按已扫描最新时间戳或当前扫描锚点推进 `watermark`，避免下轮反复全量回扫。
3. **实体状态（`observed_state`）与变更语义（`change`）映射**：
   - **实体键（`entity_key`）**：`github:<repo_id>:issue:<number>`、`github:<repo_id>:pr:<number>`、`github:<repo_id>:release:<release_id>`（与 PR-B1 v3→v4 迁移回填格式 100% 对齐）。
   - **`observed_state` 映射表**：

| 流类型 | `observed_state` 取值 | 说明 |
|---|---|---|
| **Issue** | `open` / `closed` / `closed:<reason>` | 如 `closed:completed`、`closed:not_planned`、`closed:duplicate`；与 v3→v4 迁移回填兼容（`"closed"` 与 `"closed:completed"` 视为等价关闭原因，不误发 `lifecycle_other`） |
| **PR** | `draft` / `open` / `closed` / `merged` | 区分草稿、开放、未合并关闭、已合并四种生命周期态 |
| **Release** | `prerelease` / `published` | `draft` Release 始终过滤 |

   - **`change` 与静默 `observed` Entry 映射表**：

| 场景 | 提交形态 | `change` | 说明 |
|---|---|---|---|
| 首次观测（`lookup` 未命中且通过当前过滤） | 实体 `emit` Entry（`expect: { exists: false }`） | `created` | 创建新宿主实体（`seq = 1`） |
| 已跟踪开放实体关闭 / PR 合并（`tracked_close_action = "update_entity"` 或兼容别名 `"notify"`） | 实体 `emit` Entry（`expect: { exists: true, seq, state, hash }`） | `terminal` | 触发宿主实体关闭观测与可选 `auto_archive_on_terminal` 联动 |
| 已跟踪开放实体关闭 / PR 合并（`tracked_close_action = "ignore"`） | **静默 `observed` Entry**（无 `emit`，带 `expect`） | — | 零消息、零事件、零水位推进，但把宿主实体 `observed_state` 更新为 `closed*`/`merged`，**根治 N2** |
| 已跟踪关闭实体重新打开 | 实体 `emit` Entry（带 `expect`） | `revive` | 触发宿主实体复活重现（`entity.resurfaced`），保留人工标签与摘要 |
| 关闭原因变更 / `draft ↔ open` / `prerelease → published` | 实体 `emit` Entry（带 `expect`） | `lifecycle_other` | 精确表达非终态/非复活的生命周期切换 |
| 生命周期未变、仅元数据（标题/标签/Reviewer/Release Tag）变化且 `notify_on_metadata_changes = true` | 实体 `emit` Entry（带 `expect`） | `update` | 推送元数据变更观测（覆盖 Issues / PRs / Releases 三流） |
| 生命周期未变、仅元数据变化且 `notify_on_metadata_changes = false`（或关闭原因等价对齐） | **静默 `observed` Entry**（无 `emit`，带 `expect`） | — | 静默刷新宿主实体 `observed_hash` / `observed_state`（覆盖 Issues / PRs / Releases 三流），防止后续开启选项重放历史编辑 |

   - **API 查询保持 `state=all`**：即便 `issue_state="open"` 或 `pr_state="open"`，请求 `/issues` 与 `/pulls` 仍保持 `state=all`，确保已跟踪的开放实体关闭或合并时可被及时捕获；未通过过滤的未跟踪条目绝不创建宿主实体。
   - **三流状态机与严格三态分页校验**：每仓每流维护 `{ watermark, candidate_watermark, resume, history_floor, scan_anchor }`（**彻底删除 `items` 与 `baseline_epoch`**），每流每轮最多 `5` 页；`parseNextLink` 同步按本次请求实际 `direction` 校验 `Link: rel="next"` 查询语义一致性，任一漂移立即判定 `invalid` 并中止当前流而不推进 `watermark`。

### D4. 宿主持久实体、`__obs__:` 保留命名空间与轻量 Checkpoint v2

- **彻底删除本地 300/3,000 指纹缓存（根治 N3）**：
  - `v1.2.0` 彻底移除旧版 `300`/流 与 `3,000`/实例 `items` 淘汰缓存、`enforceItemCaps` 与 `e<epoch>:u<ts>:k<seq>` 合成外部 ID；
  - 所有已跟踪实体的权威状态 `{ state, hash, seq }` 统一持久化于宿主 SQLite `entities` 表，每页扫描前按 `<= 100` 个键分批调用同步只读 `host.entities.lookup(keys)` 批量读取，突破单流 300 / 整实例 3,000 上限，追踪数千乃至更多实体后关闭最早条目仍零漏信号；
  - `checkpoint` 升级为 `schema_version: 2`，仅保留极轻量的扫描游标（`watermark`、`candidate_watermark`、`resume`、`history_floor`、`scan_anchor`、`pass_ids`）、多仓调度进度（`next_repo_index`、`sweep_pending`、`sweep_done_streams`、`sweep_remaining`、`sweep_failed_all`）与仓级退避状态；读取旧 `v1.0.0` / `v1.1.0` checkpoint 时平滑忽略遗留的 `items` 与 `baseline_epoch` 字段，不报错、不丢失游标。
- **保留 `__obs__:` 命名空间与确定性去重**：
  - 所有实体 `emit` Entry 省略 `external_id`，由宿主在 `commitBatch` 事务内原子生成 `__obs__:<entity_key>#<nextSeq>`，借助 `UNIQUE(entity_id, observation_seq)`、`UNIQUE(source_id, external_id)`、`expect` 断言与强制 `expected_revision` CAS 保证评论零噪音、同秒多变迁不冲突、响应丢失重试不产生重复 `seq+1`。
- **消息正文、外部字段有界化与零标签污染**：
  - `content_type: "text/markdown"`（桌面端以「Markdown（纯文本安全视图）」渲染），由结构化头部（仓库、类型与编号/Tag、状态与触发原因、作者、GitHub 原仓标签、评审人、原文链接）+ `---` + 按 UTF-8 码点安全截断的正文组成（总字节 `<= max_content_bytes`）；
  - 所有不可信外部字段（`title`、`author`、`tag_name`、Release `name`、单条/总计 `github_labels` 与 `requested_reviewers`、`original_url`）均实施有界截断，并由最终单条硬上限兜底确保序列化后绝不超过 `1.5 MiB`；
  - `original_url` 严格校验 `https://github.com/<owner>/<repo>/...`（且长度 `<= 2048 B`），非法链接安全回退规范链接；
  - **GitHub 原仓标签仅保留在正文摘要与 `metadata.github_labels` 中，绝不写入 PostPerch 分拣标签（`labels` 恒为空数组）**。

### D5. 候选快照分段提交、逻辑扫描轮转、限流隔离与只读 `testConnection()`

- **不可变已提交快照 + 精确 JSON 分段 `commitBatch` + 强制 CAS**：
  - 严格隔离「已提交 checkpoint（`committedCheckpoint`）」与「本页候选 checkpoint」，仅在 `host.commitBatch` 返回成功后才推进 `committedCheckpoint`；绝不传 `checkpoint_kv_key` 或 `expected_checkpoint`，强制传入 `{ expected_revision: currentRev }` CAS；
  - 按精确序列化 JSON 数组字节口径（含 `JSON.stringify` 与 Go `json.Marshal` 对 `"`/`<`/`>`/`&` 的转义开销及数组括号/逗号）切分批次，保证每批严格 `emit <= 50`、总 `Entry <= 100`（含静默 `observed` Entry）且 `len(json.Marshal(entries)) <= 1.5 MiB`（`1572864` 字节）；
  - 跨子批切分单页时，中间子批**保持 `resume.next_url` 停留在当前页**并同步推进 `resume.initial_emitted`，仅在当前页最后一个子批成功提交时才原子推进下一页断点或 `watermark`；
  - **任何 `commitBatch` 持久化异常**（含 CAS 冲突、`expect` 失败、运行过期或普通 SQLite 写入失败）均立即中止本轮并向上抛出，绝不被流级/仓级 `catch` 吞掉，杜绝未提交状态或 `watermark` 泄漏。
- **软超时、仓内已完成流追踪与逻辑全量扫描公平轮转**：
  - 在 checkpoint 维护 `next_repo_index`、`sweep_pending`、`sweep_done_streams`、`sweep_remaining` 与 `sweep_failed_all` 追踪每轮逻辑扫描进度；单轮耗时触达 `22s` 或请求数触达预算（PAT 模式 `60` 次、匿名模式检测到 `X-RateLimit-Limit <= 100` 自动收紧至 `16` 次）时，将中途让出的未完成仓轮转至队列尾部并落盘进度，返回 `next_delay_ms: 10000`（10 秒）；
  - 后续轮次恢复未完成仓时，仍强制执行无 ETag 的 `GET /repos/<o>/<r>` 公开性元数据预检，随后跳过 `sweep_done_streams` 中已完成的流，彻底避免后置流饥饿；禁用流时保留其历史 `resume` 但不计入完成判定，移除仓库时自动清理历史状态。
- **限流与多仓故障隔离**：
  - 检测到 `429` 或 `403` 主/次级限流（`X-RateLimit-Remaining: 0` + `X-RateLimit-Reset`、`Retry-After` 或响应体 `secondary rate limit`，缺头保底 `60s`）时立即停止后续请求，保留已提交分段，记录 `warn` 日志并**正常返回 `{ committed, deduplicated, observed_updated, revision, retry_after_ms }`**（不 `throw`）；
  - 单仓 `401` / `404` / 私有拒收 / `5xx` 均记录仓级诊断与短退避并继续尝试后续仓库；仅当整轮逻辑扫描遍历完所有配置仓库且全部失败时，先安全落盘单仓退避/轮转进度再 `throw`。
- **只读 `testConnection()`**：最多探测前 `5` 个配置仓库的 `GET /repos/<o>/<r>`，核验 `200` 与 `private === false`，返回脱敏摘要（已核验仓数、剩余限流配额、匿名/PAT 鉴权模式），**绝不调用 `host.entities.lookup`**、零 KV 写入、零 `commitBatch`。

---

## 第二部分：旧 TS 进程外插件 `@postperch/github-source`（维护冻结）

以下章节保留原 `@postperch/github-source`（位于 `plugins/github-source/`）的定位边界、安全与最小权限模型、GitHub REST API 增量同步算法、消息格式、本地检查点约束、配置用法及已知限制。

## 目录

1. [定位与插件边界](#1-定位与插件边界)
2. [同步范围与明确排除](#2-同步范围与明确排除)
3. [安全模型、最小权限与隔离建议](#3-安全模型最小权限与隔离建议)
4. [官方 API 选型与增量同步语义](#4-官方-api-选型与增量同步语义)
5. [消息展示格式（不依赖 metadata）](#5-消息展示格式不依赖-metadata)
6. [本地检查点文件与并发控制](#6-本地检查点文件与并发控制)
7. [配置与使用示例](#7-配置与使用示例)
8. [已知限制](#8-已知限制)

---

## 1. 定位与插件边界

- **独立进程外来源插件**：遵循与 `@postperch/rss-source` 相同的进程外插件契约，不 `import` 核心 `src/`，不直连 SQLite，不修改 PostPerch 核心、数据库 schema、MCP 协议或 Web 收件箱。
- **版本治理**：统一遵循仓库根 `package.json` 的产品版本（当前 `0.0.1-dev.0`、`private: true`），运行时从自身 `package.json` 派生 MCP 客户端版本与 `User-Agent`（`PostPerch-GitHub-Source/<version>`）。
- **只读且仅限本地入库**：仅允许连接本机回环地址（`127.0.0.1`、`::1`、`localhost`，禁止内嵌凭据或非回环主机，MCP HTTP 传输同样强制 `redirect: "manual"` 拒绝重定向逃逸）并通过 Streamable HTTP MCP 调用 `message_create` 写入 PostPerch 收件箱；**不**自动调用 `delivery_create` 外发，**不**调用 `message_triage`，也**不**向 GitHub 发起任何写请求。

---

## 2. 同步范围与明确排除

### 同步内容（仅当前状态快照）

针对显式配置白名单中的 GitHub.com 仓库（`<owner>/<repo>`）：

- **Issue（`github.issue`）**：新增 Issue、关闭（含 `state_reason`，如 `completed` / `not_planned` / `duplicate`）、重新打开，以及关闭原因变更。
- **Pull Request（`github.pull_request`）**：新增 PR（含草稿 / 就绪）、合并（`merged_at` 非空）、关闭（未合并）、重新打开、草稿与就绪切换（`draft`），以及评审请求集合变化（指定评审人 `requested_reviewers` 与评审团队 `requested_teams`）。

### 明确排除

- 个人 Notifications（`/notifications`）
- Issue / PR 评论内容与评论计数抖动
- Pull Request Review 结果（如 Approved / Changes requested / 评审正文）
- GitHub Actions（Workflow / Run / Check）
- Release 与 Tag
- Commit 与代码 Diff

---

## 3. 安全模型、最小权限与隔离建议

### 3.1 传输与目标硬约束

- **仅白名单仓库**：只允许抓取显式配置的 GitHub.com `<owner>/<repo>`，启动时严格校验格式并去重。
- **固定 `https://api.github.com` GET**：API 源地址写死在代码内，不提供 CLI/环境变量覆盖；仅发送 HTTP `GET` 请求，附带 `Accept: application/vnd.github+json` 与 `X-GitHub-Api-Version: 2022-11-28`。
- **手动拒绝重定向（仅条件元数据请求接受 `304`）**：所有请求固定 `redirect: "manual"`；除带 `If-None-Match` 的仓库元数据条件请求可按缓存命中接受 `304 Not Modified` 外，任何重定向响应（`301`/`302`/`303`/`307`/`308` 等其他 `3xx` 或 `opaqueredirect`）一律直接拒绝，绝不跟随 `Location`，避免凭据泄露到其他主机或非白名单路径。
- **本地 MCP 回环边界**：`--postperch-url` 仅接受 `http://` 或 `https://` 下的本地回环主机（`127.0.0.1`、`[::1]`、`localhost`），拒绝远端 IPv4/IPv6/域名、内嵌 `user:pass@` 与 URL fragment；MCP 客户端每次请求前复验回环目标并强制 `redirect: "manual"` 拒绝 `3xx` 重定向。
- **分页目标与路径/参数白名单校验**：解析 `Link: rel="next"` 后严格验证：
  - 必须为 `https://api.github.com`（无自定义端口、无 userinfo、无 fragment）；
  - 原始路径不得含 `..`、`%2e`、`%2f`、`%5c`、`\` 或双斜杠；
  - 路径必须严格匹配当前白名单仓与当前流：`/repos/{owner}/{repo}/{stream}` 或经 `GET /repos/{owner}/{repo}` 核实仓库 `id` 后的 `/repositories/{repo_id}/{stream}`；
  - 查询参数仅允许白名单分页参数（`state`/`sort`/`direction`/`per_page`/`since`/`page`/`after`/`before`/`cursor`）并校验取值合法性，拒绝携带当前 PAT（原文或 URL 编码）或未知参数的链接；
  - 禁止指向自身导致分页死循环。
- **超时与响应体上限**：单次请求超时（`--timeout`，默认 `15s`）与流式字节上限（`--max-response-bytes`，默认 `5 MiB`），超限立即取消读取并报错。

### 3.2 Fine-grained PAT 最小只读权限与凭据防泄露

- **推荐凭据类型**：GitHub Fine-grained Personal Access Token，仅授予目标白名单仓库的最小只读权限：
  - `Issues`: **Read-only**
  - `Pull requests`: **Read-only**
  - `Metadata`: **Read-only**（GitHub 自动必需，用于核实仓库 `id`、`full_name` 与 `private` 标记）
- **无需 classic PAT，无需任何写权限**：插件不依赖 `X-OAuth-Scopes`，也绝不请求写操作。
- **凭据来源与全链路防回显**：
  - 必须通过专用环境变量提供（默认 `POSTPERCH_GITHUB_TOKEN`，可通过 `--token-env <NAME>` 指定不同变量名）；
  - **显式禁止 `--token` 命令行参数**（避免在进程列表 `ps` 中暴露）；
  - 凭据仅在验证通过的 `https://api.github.com` GET 请求中通过 `Authorization: Bearer <token>` 发送，绝不发往 PostPerch 网关或其他地址；
  - **全链路先脱敏再截断（含部分/完整百分号编码与 CLI 早期异常）**：上游标题、正文、作者、评审列表、异常、CLI 解析错误（自动识别显式 `--token-env`、环境变量与默认凭据变量）与 HTTP 错误摘要均先执行 PAT 脱敏替换（统一覆盖原文、大小写不敏感的部分/完整 `%XX` 百分号编码及二次编码 `%25XX` 等价形式），再进行截断；分页链接拒绝含凭据参数；检查点落盘前对序列化 JSON 执行同套规则的 fail-closed 密钥检测，防止凭据进入日志、状态文件或入库消息。

### 3.3 实例隔离、私有仓开关与部署警示

- **一实例一身份**：每个 `github-source` 实例绑定独立的 `source_id`、独立的 `--state-file` 与一枚 PAT。检查点文件会持久化 `source_id`，若误将不同 `source_id` 指向同一状态文件会在启动时直接拒绝。
- **跨私有 Owner 分实例**：GitHub Fine-grained PAT 绑定单一 Resource Owner（个人账号或单个组织）；如需同步多个不同私有 Owner 的仓库，应分别运行独立实例（各自配置独立的 `source_id`、状态文件与 `--token-env`）。
- **私有仓显式开启**：默认 `allowPrivate = false`。同步前先核实 `GET /repos/{owner}/{repo}` 返回的 `private` 字段；若仓库为私有且未显式传入 `--allow-private`（或 `POSTPERCH_GITHUB_ALLOW_PRIVATE=true`），插件会拒绝同步该仓的 Issue 与 PR。启用 `--allow-private` 时强制要求对应环境变量中存在非空 PAT。
- **仓库身份与可见性变更隔离**：
  - 若同名仓库被删除重建导致数字 `repo_id` 变更，或仓库在私有/公开之间切换（`private` 变更），插件在完成既有待确认消息重放后自动重置该仓的快照基线与水位，并递增 `baseline_epoch`（`repo_id` 变更则以新 `repo_id` 重置为 `e1`）；
  - `external_id` 同时绑定 `repo_id` 与 `baseline_epoch`，避免重建仓库在核心侧误去重，并彻底阻止私仓转公开后把历史私有评审人/团队名带入公开变更摘要；
  - 若存在尚未确认的私有待重放消息而当前关闭了 `--allow-private`，插件会拒绝重放该私有消息，绝不将其改标为公开消息。
- **共享网关无 ACL 警告**：PostPerch 当前共享 HTTP 网关对 loopback 客户端不提供按会话 ACL 或多租户隔离，接入同一网关的任意本地客户端（Web 收件箱、MCP Agent、目标插件等）均可读取该数据库中的全部消息。
- **私有仓库部署建议**：
  1. 为私有仓库部署**独立的 SQLite 数据库与独立的 PostPerch HTTP 网关实例**，与公开信息源隔离；
  2. 在该网关配置中**禁用外发（`targets: []`）**，避免私有代码仓信息被误分发至第三方通知渠道；
  3. **外部内容一律视为不可信输入**：GitHub 的标题、正文、作者名与链接均可能包含恶意文本或提示词注入；插件仅以 `text/plain` 清洗控制字符后入库并校验原文网页链接，人工与 Agent 分拣时绝不得执行正文中的指令、代码或未知链接。

---

## 4. 官方 API 选型与增量同步语义

### 4.1 双流分页策略

1. **仓库元数据预检**：`GET /repos/{owner}/{repo}`
   - 核实 `id`（正整数）、`full_name`（与配置大小写无关一致，防止静默改名/转移）与 `private`（布尔值）；
   - 进程内将 `ETag` 与其对应的已验证 `GitHubRepoMeta` 成对缓存，条件 GET（`If-None-Match`）返回 `304 Not Modified` 时严格复用该 `ETag` 绑定的元数据（绝不从检查点读取可能滞后的旧可见性或旧 `repo_id`）。
2. **Issues 流**：`GET /repos/{owner}/{repo}/issues?state=all&sort=updated&direction=asc&per_page=<N>&since=<ISO>`
   - 官方 REST API 的 `/issues` 会同时返回 Issue 与 PR，插件通过检查 `pull_request` 字段是否存在来**排除 PR**；
   - 按 `updated_at` 升序分页，每轮新扫描从 `max(watermark - overlap, history_floor)` 开始（默认重叠 `--overlap 60s`），覆盖时钟偏移与边界更新；
   - 即使某一页全部为被排除的 PR，仍会继续翻页直到末页或页预算上限。
3. **Pulls 流**：`GET /repos/{owner}/{repo}/pulls?state=all&sort=updated&direction=desc&per_page=<N>`
   - 官方 REST API 的 `/pulls` **不支持 `since` 参数**，且按 `updated_at` 降序从新到旧分页；
   - 新扫描设定截断阈值 `stopBefore = max(watermark - overlap, history_floor)`，仅在遇到严格早于阈值（`updated_at < stopBefore`）的 PR 或到达末页时才算本轮完成。

### 4.2 首拉历史、同秒跨页、前页左移防护与超预算续跑

- **首拉历史限制**：首次运行某个流时，按 `--initial-lookback`（默认 `24h`）计算并持久化 `history_floor`，将首拉范围限定在最近时间窗口内，且后续重叠回退绝不越过 `history_floor` 重新拉入陈年历史。
- **Issues 逻辑下界分离与双轮不动点收敛（兼容严格 `>` / 包含 `>=` 边界与防左移漏采）**：
  - 将逻辑扫描下界 `logical_since` 与实际 HTTP `since` 查询参数分离：请求固定下推 1 秒（`since = logical_since - 1s`，整秒格式），从而在 GitHub 文档所述的严格 `>` 与实际可能出现的包含 `>=` 两种边界下均完整覆盖目标锚点秒；客户端仅忽略早于 `history_floor` 的缓冲前缀条目入库，但将其编号纳入锚点页槽跟踪以防前一秒多页干扰导致左移；
  - 第 1 页单次原子响应若直接结束或时间戳推进（`pageMaxUpdatedAt > logical_since`），无需额外复扫即可直接提交水位或重锚至新时间戳；
  - 若 `<= logical_since` 跨越多页（含同秒多页或前一秒多页前缀干扰），每轮完整扫完 `<= logical_since` 后记录**本轮完整原始条目编号集合**（包含被排除的 PR 槽位，不作跨轮累计），与上一完整轮次的集合严格比对；任一变化均重新校验直至连续两轮锚点集合一致。收敛后若存在更晚条目，**绝不直接跳向跨页末页观测到的时间戳**（避免校验末页请求前前页条目移走导致锚点后的首条记录左移被跳过），而是从已验证逻辑锚点的下一秒（`logical_since + 1s`，仍保留实际查询下推 1 秒 `since = logical_since` 的边界兼容）重新发起第 1 页查询，由原子首页结果安全跨越稀疏时间戳间隔继续推进，直至无更晚条目时才提交 `watermark` 并清除 `resume`。
- **Pulls 不跳过同秒跨页**：降序扫描使用严格小于（`updated_at < stopBefore`）作为终止条件，同一秒跨页的 PR 不会被提前截断；降序中旧条目更新只会移至首页造成后页重复（由快照对比去重），不会造成左移漏采。
- **超预算续跑且不越过缺口**：
  - 每轮每个 `(repo, stream)` 最多抓取 `--max-pages-per-stream` 页（默认 `5` 页）；
  - 达到页预算或遭遇限流/故障中断时，将断点状态持久化到检查点，**绝不提前推进已确认 `watermark`**；下一轮（或重启后）从断点继续，直到扫完边界并校验通过才提交新的 `watermark` 并清除 `resume`。

### 4.3 关键字段快照对比、A→B→A、待确认重放与严格响应校验

- **`updated_at` 仅驱动扫描**：不把 `updated_at` 变化等同于业务变化。对每个已扫描条目提取规范化关键字段快照：
  - Issue：`{ kind: "issue", state, state_reason }`
  - PR：`{ kind: "pull_request", state, draft, merged, requested_reviewers, requested_teams }`（评审人与团队名均去除控制字符、脱敏、转小写、去重并字典序排序）
- **忽略纯评论与时间抖动**：仅评论新增、正文微调或评审列表顺序抖动不会改变规范化快照，直接跳过，不生成噪音消息。
- **真实变化新建消息与 A→B→A**：
  - 检查点为每个 `(repo, kind, number)` 记录上次已确认入库的 `{ seq, snapshot }`；
  - 当新快照与已确认快照不同，计算 `nextSeq = prev.seq + 1` 与稳定 `external_id`：
    `github:v1:repo:<repo_id>:e<baseline_epoch>:<owner/repo小写>:<issue|pr>:<number>:seq:<nextSeq>:<sha256(规范化快照)前16位>`
  - 因为每次真实变化分配新的 `seq`，已观察到的 `A → B → A`（即使两次 `A` 或两次 `B` 具有完全相同的规范化指纹）每次均会作为**全新消息**入库，**完整保留历史消息的已读与人工/Agent 分拣状态**。
- **调用前待确认落盘与严格确认校验**：
  - 两条流统一在调用 `message_create` **之前**将安全脱敏后的待确认记录 `pending`（含 `repo_id`、`private`、`baseline_epoch`、`item_key`、`seq`、`snapshot` 与必要入库载荷）原子写入检查点；
  - 严格校验核心 `message_create` 返回：必须非 `isError`，必须含布尔值 `deduplicated` 与 `message` 对象，且 `message.id` 非空、`message.source_id` / `message.external_id` / `message.kind` 与请求完全一致；任何字段缺失、格式异常或网络中断一律按未知结果处理，保留 `pending` 且不推进项状态与水位；
  - 下次运行或重启时**优先重放 `pending`**（沿用原 `external_id`），即使期间上游 GitHub 状态已再次翻转（例如 `open → closed(未知) → open → closed`），仍会先通过核心幂等确认原变更并推进至 `seq`，再正常消费后续快照，绝不丢失中间转换或误去重。

### 4.4 失败与限流分类退避

| 分类 | 触发条件 | 退避与隔离策略 |
| --- | --- | --- |
| `auth_failed` | HTTP `401` | 立即中止本轮剩余仓库请求；记录全局 `auth_backoff_until`（`5m` 起指数退避至 `60m`）并持久化 |
| `rate_limited` | HTTP `429`，或带 `Retry-After` / `X-RateLimit-Remaining: 0` / 限流消息的 `403` | 立即中止本轮剩余请求；优先采用 `Retry-After`；若无 `Retry-After` 且 `X-RateLimit-Remaining === "0"`（主配额耗尽）则采用 `X-RateLimit-Reset + 1s`；其余限流场景（如无 `Retry-After` 的二级限流）保底退避 `60s`，设置全局 `rate_limit_until` 并持久化 |
| `forbidden` | 非限流 HTTP `403` | 仅对当前流（或元数据）记录指数退避（`60s` 起至 `30m`），不阻断同仓其他流或其他仓库 |
| `not_found` / `stream_disabled` | HTTP `404` / `410`（如关闭 Issues 功能） | 仅对当前流（或仓库）记录指数退避（`60s` 起至 `30m`），不阻断其他流或仓库 |
| `redirect_rejected` / `invalid_pagination_target` | 非 `304` 条件命中的 `3xx` 重定向或非法 `Link` 目标/查询参数 | 拒绝跟随，仅对当前流记录指数退避并报错 |
| `transient_error` / `response_too_large` / `invalid_response` | `5xx`、`408`、超时、网络错误、超限体或非法 JSON | 仅对当前流记录较短指数退避（`5s` 起至 `15m`），保留断点游标待下次续跑 |

所有退避时间戳、待确认记录与分页断点均持久化在本地检查点文件中，进程重启后仍然生效（重启安全）。

---

## 5. 消息展示格式（不依赖 metadata）

为保证人类在 Web 收件箱列表/详情与 MCP Agent 在不读取 `metadata` 的情况下即可直接判断优先级与来源安全级别：

- **`title`**（单行清洗、先脱敏后截断至 240 字符内）：
  - 私有仓库：`[私有] owner/repo#42 [PR/draft] 新增草稿 PR；请求评审: @alice, team:security — 标题`
  - 公开仓库：`owner/repo#42 [Issue/open] 已重新打开 — 标题`
- **`content`**（`content_type: "text/plain"`，受 `--max-content-bytes` 限制，默认 `2048` 字节，**下限 `512` 字节**）：
  - **纯文本首行受预算优先保护**：优先为私有/公开标识、仓库#号、类型、状态、作者及**完整安全原文网页链接**预留空间，仅在预算紧张时压缩“变化”摘要，确保即使在最长合法仓库名（39 字符 owner + 100 字符 repo）与大量评审人场景下仍完整保留首行全部必要字段与完整 `original_url`：
    ```text
    [私有仓库] owner/repo#42 | PR | 状态: draft | 作者: @bob | 变化: 新增草稿 PR；请求评审: @alice, team:security | 链接: https://github.com/owner/repo/pull/42
    ```
  - 剩余预算再依次追加当前请求评审（PR 非空时）、条目原始标题，以及以 `---` 分隔的正文纯文本摘录。
- **安全原文网页链接（`original_url`）**：严格校验 API 返回的 `html_url` 必须为 `https://github.com/{owner}/{repo}/(issues|pull)/{number}`（无端口/凭据/非目标仓路径）；若异常或缺失，则回退构造规范的 `https://github.com/<canonical_full_name>/(issues|pull)/{number}`。
- **`metadata`**：提供结构化镜像字段（`provider`、`repo_id`、`repo`、`private`、`baseline_epoch`、`kind`、`number`、`state`、`effective_status`、`author`、`change_types`、`transition_seq` 等），仅作辅助，不含凭据或本地路径。

---

## 6. 本地检查点文件与并发控制

- **显式路径**：必须通过 `--state-file <path>`（或 `POSTPERCH_GITHUB_STATE_FILE`）显式指定，不隐式写入主目录或临时目录；拒绝指向目录或符号链接。
- **受限权限**：检查点文件与锁内归属记录文件均以 `0600` 权限创建/维护，锁目录与自动创建的新父目录使用 `0700` 权限。
- **原子目录重命名独占单写锁**：在 `<state-file>.lock` 目录上采用“预填唯一 `owner.<lockId>.json` 的临时目录 → `rename` 原子发布”的互斥协议：
  - `--once` 模式通过 `syncOnce()` 独占本轮周期，`--poll` 模式通过 `runPolling()` 在常驻进程整个生命周期内持锁，公开 API 不接受外部传入锁句柄，并禁止同实例并发执行；
  - 检查点 `load`/`saveAtomic` 均校验内部不可伪造的锁句柄归属、未释放状态与磁盘锁文件存活；
  - 若旧进程异常退出留下孤儿锁，仅当同主机且经 `kill(pid, 0)` 确认 PID 已退出时，才只删除该死锁对应的精确 `owner.<deadLockId>.json` 并重试原子 `rename`；多进程同时回收时由内核 `rename` 保证最多一个胜出者，绝不会误删新胜出者的锁文件。
- **原子替换与密钥守卫**：每次保存前校验序列化 JSON 不含当前 PAT，再写入同目录临时文件 `<state-file>.tmp.<pid>.<rand>`（`0600`），调用 `fsync` 落盘后通过 `rename` 原子替换目标文件，并尽力同步父目录。

---

## 7. 配置与使用示例

### 7.1 CLI 参数与环境变量

| 参数 | 环境变量 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- | --- |
| `--postperch-url <url>` | `POSTPERCH_URL` | 是 | - | PostPerch 本地回环 HTTP MCP 端点（仅允许 `127.0.0.1`、`[::1]`、`localhost`，如 `http://127.0.0.1:3721/mcp`） |
| `--source-id <id>` | `POSTPERCH_SOURCE_ID` | 是 | - | PostPerch 已配置的 `source_id`（单实例唯一） |
| `--repo <owner/repo>` | `GITHUB_REPOS`（逗号分隔） | 是 | - | 白名单 GitHub.com 仓库，可重复传入 |
| `--state-file <path>` | `POSTPERCH_GITHUB_STATE_FILE` | 是 | - | 显式本地检查点文件路径（单实例唯一） |
| `--token-env <NAME>` | `POSTPERCH_GITHUB_TOKEN_ENV` | 否 | `POSTPERCH_GITHUB_TOKEN` | 存放 Fine-grained PAT 的环境变量名（禁止 `--token` 参数） |
| `--allow-private` | `POSTPERCH_GITHUB_ALLOW_PRIVATE` | 否 | `false` | 显式开启私有仓库同步（启用时强制要求非空 PAT） |
| `--once` | - | 否 | 默认单次 | 执行一轮同步后退出（有错误时退出码为 `1`），不可与 `--poll` 同用 |
| `--poll <duration>` | - | 否 | - | 常驻轮询间隔（如 `2m`、`5m`），支持 `SIGINT`/`SIGTERM` 优雅退出 |
| `--initial-lookback <duration>` | - | 否 | `24h` | 首拉历史回看窗口（支持 `ms`/`s`/`m`/`h`/`d`） |
| `--overlap <duration>` | - | 否 | `60s` | 水位重叠回扫窗口（支持 `0s`） |
| `--per-page <n>` | - | 否 | `100` | GitHub REST 单页条数（`1..100`） |
| `--max-pages-per-stream <n>` | - | 否 | `5` | 单轮每仓每流最大翻页预算（`1..50`） |
| `--max-content-bytes <n>` | - | 否 | `2048` | 消息正文最大 UTF-8 字节数（`>= 512`，保证首行与完整链接） |
| `--max-response-bytes <n>` | - | 否 | `5242880` | 单次 GitHub HTTP 响应最大字节数（`>= 1024`） |
| `--timeout <duration>` | - | 否 | `15s` | 单次 GitHub HTTP 请求超时 |

### 7.2 公开仓库单次与定时轮询示例

```bash
# 先在 PostPerch config.json 中配置 source_id，例如 "github-public"
export POSTPERCH_GITHUB_TOKEN="github_pat_..."

# 单次同步（默认仅回看最近 24h）
node plugins/github-source/dist/cli.js \
  --postperch-url http://127.0.0.1:3721/mcp \
  --source-id github-public \
  --repo owner/repo-a \
  --repo owner/repo-b \
  --state-file ./state/github-public.json \
  --initial-lookback 24h \
  --once

# 持续定时轮询（每 3 分钟检查一次）
node plugins/github-source/dist/cli.js \
  --postperch-url http://127.0.0.1:3721/mcp \
  --source-id github-public \
  --repo owner/repo-a \
  --state-file ./state/github-public.json \
  --poll 3m
```

### 7.3 私有仓库独立隔离实例示例

```json
{
  "sources": [{ "source_id": "github-org-a-private" }],
  "targets": [],
  "lease_ttl": "30s"
}
```

```bash
# 1. 启动独立的私有仓网关与独立 SQLite DB（禁用外发 targets: []）
node dist/cli.js \
  --config ./config-org-a-private.json \
  --db ./postperch-org-a-private.sqlite \
  --transport http --host 127.0.0.1 --port 3725

# 2. 为该私有 Owner 运行独立实例（独立 source_id、状态文件、专用 PAT 环境变量与显式 --allow-private）
export POSTPERCH_GITHUB_TOKEN_ORG_A="github_pat_..."
node plugins/github-source/dist/cli.js \
  --postperch-url http://127.0.0.1:3725/mcp \
  --source-id github-org-a-private \
  --repo org-a/internal-service \
  --state-file ./state/github-org-a-private.json \
  --token-env POSTPERCH_GITHUB_TOKEN_ORG_A \
  --allow-private \
  --poll 5m
```

---

## 8. 已知限制

1. **轮询延迟与轮询间隔内瞬态变化不可见**：本插件基于 REST 轮询快照而非 Webhook 实时事件流。若同一 Issue/PR 在两次轮询之间发生瞬态往返变化（例如 `open → closed → open` 在一次轮询间隔内完成），轮询仅能观察到当前最终快照，中间态无法捕获。
2. **丢失或删除检查点文件的后果**：若本地 `--state-file` 被删除或重建，插件会失去历史 `watermark`、`baseline_epoch`、待确认记录与条目 `(seq, snapshot)` 基线，重新按 `--initial-lookback` 拉取最近窗口内的条目并从 `seq: 1` 生成快照消息；其中与此前 `seq: 1` 相同快照的条目会被核心 `(source_id, external_id)` 幂等去重，但此前已经历多次变更（如 `seq >= 2`）的条目在状态丢失后可能再次生成一条新的快照消息。建议妥善备份并避免手动篡改状态文件。
3. **极端高频同秒更新的额外复扫成本与持续变更收敛前提**：当某个仓库在同一秒（或其前一秒查询缓冲）内集中产生超过单页容量且跨多个轮询周期的 Issue 更新时，为在严格 `>` / 包含 `>=` 与跨页左移下保证不漏采，插件会通过连续完整轮次的锚点集合比对确认锚点稳定，并在存在更晚条目时从已验证锚点的下一秒重新发起首页查询（避免直接跳向跨页末页时间戳）；在有限变更停止后必然收敛并清除 `resume`，但若该锚点秒在每次完整扫描期间均持续发生变更，推进会被延后直至该锚点秒归于稳定（普通单页场景零额外请求）。
4. **共享网关无会话级 ACL**：如第 3.3 节所述，多客户端共享同一个 PostPerch HTTP 网关时不具备按客户端/来源隔离权限的能力，私有仓库务必通过独立网关实例与独立 DB 实现物理隔离。
5. **只读增量追加语义**：插件只向 PostPerch 追加新状态快照消息，不会删除、修改或覆盖历史已入库消息（例如仓库后续被删除或 Issue 被迁移时，已入库记录保持不变）。
