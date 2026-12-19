# GitHub 只读来源插件规格（Desktop 官方 `postperch.github-source`）

本文档定义 PostPerch Desktop 官方 Source 插件 **`postperch.github-source v1.2.0`**（位于 `apps/desktop/plugins/official/github-source/github-source.ts`，经 `//go:embed` 注册至 Desktop 官方插件目录，运行于 `moejs@v0.2.0-alpha.3` 沙箱，严格仅限公开仓库，支持 Issues / PRs / Releases 三流增量同步）的分发边界、权限契约、过滤与状态机、宿主持久实体模型、轻量检查点与只读探测契约。

> **注**：早期进程外 TS 插件 `@postperch/github-source` 已随旧版 TS 栈在阶段 C `PR-C4` 正式退场；当前唯一受支持的 GitHub 来源实现为本规格定义的 Desktop 官方单文件插件。

---

## 1. 分发边界、零预装与运行时约束

- **源码与嵌入**：单文件 TypeScript 源码位于 `apps/desktop/plugins/official/github-source/github-source.ts`，在 `apps/desktop/plugins/official/catalog.go` 中经 `//go:embed` 注册为只读官方目录条目（ID `postperch.github-source`、名称 `GitHub 公开仓库来源`、版本 **`1.2.0`**、角色 `source`）。
- **零预装、零特权与升级兼容**：全新启动时已安装插件数恒为 `0`；用户通过「插件管理 → 官方插件目录 → 审查并导入」触发内容寻址落盘，与本地插件一致走 `PreviewArtifact` 零代码执行预审、静态权限弹窗（实时展示派生五元组与 `30s` / `5 MiB` 非默认运行预算）与双哈希绑定显式授权。已安装的 `v1.0.0` / `v1.1.0` 实例经 Schema v3→v4 迁移回填宿主持久实体并通过官方目录标准升级差异审阅原子升级至 `v1.2.0`，保留原配置、凭据、暂停状态与游标 checkpoint（平滑忽略旧 checkpoint 中的 `items` 字段并升级为 `schema_version: 2`，未重存的 `"tracked_close_action": "notify"` 在运行时自动等价于 `"update_entity"`，并在 UI 表单中经 `x-enum-aliases` 自动归一化显示与保存）。
- **`moejs@v0.2.0-alpha.3` 约束**：纯 type-stripping TypeScript（不使用 `enum`、带值 `namespace`、构造函数参数属性，0 模块导入）；零 Node 内置依赖，使用纯 JS UTF-8 字节计数与完整 Unicode 码点安全截断（正确处理 UTF-16 surrogate pairs，不劈裂 CJK/emoji），使用 `host.crypto.sha256` 计算哈希，并通过同步 `host.entities.lookup(keys)` 与 `host.commitBatch` 严格 `Entry`（含 `expect` 与强制 `expected_revision` CAS）与宿主实体模型交互。

---

## 2. Manifest 权限、预算与 `config_schema`（`v1.2.0`）

- **运行预算（`limits`）**：`run_timeout_ms: 30000`（30 秒，低于宿主 60 秒天花板）、`max_response_bytes: 5242880`（5 MiB，低于宿主 16 MiB 天花板）。
- **子类型展示名声明（`kind_labels`）**：顶层声明 `{"github.issue": "Issue", "github.pull_request": "PR", "github.release": "Release"}`（纯展示元数据，不涉及权限扩张且保持 `version = "1.2.0"` 不变）；桌面端在来源快捷筛选栏按「已安装实例 `approved_manifest.kind_labels` → 官方目录 `OfficialCatalog().Get("postperch.github-source")` 兜底」解析，确保存量已安装 `v1.2.0` 实例与已卸载墓碑来源均立即获得友好胶囊文案。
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
| 16 | `poll_interval_seconds` | `integer` | 否 | `3600` | `60..86400` 秒（默认 `3600` 秒 / 1 小时；未配置 `github_pat` 时匿名配额仅 60 次/小时，缩短间隔或多仓监控建议配置只读 `github_pat` 提额至 5,000 次/小时） |
| 17 | `max_content_bytes` | `integer` | 否 | `16384` | `1024..65536` UTF-8 字节（默认 16 KiB） |

---

## 3. 公开仓双重门禁、首次最新 N 条策略、过滤降噪与三流状态机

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
   - **三流状态机与严格三态分页校验**：每仓每流维护 `{ watermark, candidate_watermark, resume, history_floor }`（**彻底删除 `items` 与 `baseline_epoch`**），每流每轮最多 `5` 页；`parseNextLink` 同步按本次请求实际 `direction` 校验 `Link: rel="next"` 查询语义一致性，任一漂移立即判定 `invalid` 并中止当前流而不推进 `watermark`。

---

## 4. 宿主持久实体、`__obs__:` 保留命名空间与轻量 Checkpoint v2

- **彻底删除本地 300/3,000 指纹缓存（根治 N3）**：
  - `v1.2.0` 彻底移除旧版 `300`/流 与 `3,000`/实例 `items` 淘汰缓存、`enforceItemCaps` 与 `e<epoch>:u<ts>:k<seq>` 合成外部 ID；
  - 所有已跟踪实体的权威状态 `{ state, hash, seq }` 统一持久化于宿主 SQLite `entities` 表，每页扫描前按 `<= 100` 个键分批调用同步只读 `host.entities.lookup(keys)` 批量读取，突破单流 300 / 整实例 3,000 上限，追踪数千乃至更多实体后关闭最早条目仍零漏信号；
  - `checkpoint` 升级为 `schema_version: 2`，仅保留极轻量的扫描游标（`watermark`、`candidate_watermark`、`resume`、`history_floor`、`pass_ids`）、多仓调度进度（`next_repo_index`、`sweep_pending`、`sweep_done_streams`、`sweep_remaining`、`sweep_failed_all`）与仓级退避状态；读取旧 `v1.0.0` / `v1.1.0` checkpoint 时平滑忽略遗留的 `items` 与 `baseline_epoch` 字段，读取旧版 v2 checkpoint 中已淘汰的遗留/未知字段（如历史 `scan_anchor`）时同样向后兼容忽略，不报错、不丢失游标。
- **保留 `__obs__:` 命名空间与确定性去重**：
  - 所有实体 `emit` Entry 省略 `external_id`，由宿主在 `commitBatch` 事务内原子生成 `__obs__:<entity_key>#<nextSeq>`，借助 `UNIQUE(entity_id, observation_seq)`、`UNIQUE(source_id, external_id)`、`expect` 断言与强制 `expected_revision` CAS 保证评论零噪音、同秒多变迁不冲突、响应丢失重试不产生重复 `seq+1`。
- **消息正文、外部字段有界化与零标签污染**：
  - `content_type: "text/markdown"`（桌面端以「Markdown（纯文本安全视图）」渲染），由结构化头部（仓库、类型与编号/Tag、状态与触发原因、作者、GitHub 原仓标签、评审人、原文链接）+ `---` + 按 UTF-8 码点安全截断的正文组成（总字节 `<= max_content_bytes`）；
  - 所有不可信外部字段（`title`、`author`、`tag_name`、Release `name`、单条/总计 `github_labels` 与 `requested_reviewers`、`original_url`）均实施有界截断，并由最终单条硬上限兜底确保序列化后绝不超过 `1.5 MiB`；
  - `original_url` 严格校验 `https://github.com/<owner>/<repo>/...`（且长度 `<= 2048 B`），非法链接安全回退规范链接；
  - **GitHub 原仓标签仅保留在正文摘要与 `metadata.github_labels` 中，绝不写入 PostPerch 分拣标签（`labels` 恒为空数组）**。

---

## 5. 候选快照分段提交、逻辑扫描轮转、限流隔离与只读 `testConnection()`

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
- **只读 `testConnection()`**：最多探测前 `5` 个配置仓库的 `GET /repos/<o>/<r>`，核验 `200` 与 `private === false`，复用 `detectRateLimit()` 检测 `429` 与 `403` 主/次级限流（输出等待时长，并在匿名 60 次/小时模式下提示配置可选 `github_pat` 提额至 5,000 次/小时），遇 `401` 或限流立即短路中断循环；对 404/更名/非 JSON 响应给出中文化报错，部分仓失败返回 `{ ok: false, ... }` 并由 UI 按失败态展示；**绝不调用 `host.entities.lookup`**、零 KV 写入、零 `commitBatch`。
