# PostPerch `moejs` 全插件化底座正式规格

> **状态**：已定稿并持续随实现同步，与 [PostPerch Desktop 正式规格](desktop.md) 配套；M0–M5 底座、M6-1 官方插件目录、阶段 B `PR-B1`/`PR-B2`（实体宿主契约、`x-enum-aliases` 与 `postperch.github-source v1.2.0`），以及阶段 C `PR-C2`（`host.crypto.hasHmacSecret`、`may_have_sent` 对齐与 `postperch.webhook-target v1.0.0`）、`PR-C3`（`postperch.rss-source v1.0.0`）与 `PR-C4`（旧版 TS 栈正式退场与单栈收口）均已交付。邮件接入路线 1 的宿主扩展契约（`permissions.imap`、凭据-端点指纹绑定、只读 `host.imap` 与 `imaps` 网络/脱敏扩展，PR-1 `#45`）与第 4 款官方内置非预装插件 `postperch.imap-source v1.0.0`（PR-2）均已落地（完整规格见 [imap-source.md](imap-source.md)）。
> **引擎锁定**：`github.com/MoeForge/moejs@v0.2.0-alpha.3`（Go `1.27.3`、`CGO_ENABLED=0`、纯 Go 解释器、`moejs.JITEnabled() == false`）。
> **立项基线**：M0-B 初始基线 `bc2075fdc9ee9c49cc6f5e0cd9504a7344ea28b8`（下表 §6 保留 M1/PR-0 历史追溯）。

## 章节导览

1. [信任模型、静态 Manifest 预审与制品身份绑定](#1-信任模型静态-manifest-预审与制品身份绑定)
2. [Manifest Schema、生命周期 Hooks 与宿主 API 契约](#2-manifest-schema生命周期-hooks-与宿主-api-契约)
3. [执行生命周期、可证伪超时与双轨内存护栏](#3-执行生命周期可证伪超时与双轨内存护栏)
4. [安全网络、R2-a 受控解压、五元组凭据注入与全出口脱敏](#4-安全网络r2-a-受控解压五元组凭据注入与全出口脱敏)
5. [Source / Target 宿主托管、三大真实插件映射与 Canary 隔离](#5-source--target-宿主托管三大真实插件映射与-canary-隔离)
6. [历史发现追溯表（R1–R7、F1–F20 与规格修订项）](#6-历史发现追溯表r1r7f1f20-与规格修订项)

---

## 1. 信任模型、静态 Manifest 预审与制品身份绑定

### 1.1 首版信任边界（禁止过度承诺）

- **信任范围**：第一期底座明确限定为 **① PostPerch 官方插件** 与 **② 用户显式导入、审阅静态权限声明并授权的本地单文件 ESM 插件（`.js` / `.ts`）**。
- **隔离边界声明**：不承诺进程内 `moejs` 沙箱能对任意未审计恶意第三方代码提供 OS 级强隔离（若远期确需运行不可信第三方插件，保留外部隔离进程扩展路径）。
- **静态可审与零动态执行**：
  - 不内置 npm 安装器、不执行在线依赖解析；第三方纯 JS 依赖（如 `fast-xml-parser`）须由插件作者预打包进单文件 ESM 制品；
  - 宿主创建运行时强制 `DisableDynamicCode: true`（禁用 `eval`、`new Function`），并禁用任意动态模块加载与本地文件系统访问。

### 1.2 Manifest 静态预审与制品 SHA-256 哈希绑定

1. **零执行静态预审**：插件的权限声明、角色类型、配置 Schema 与凭据引用必须以静态 JSON Manifest 提供（与单文件代码配套的 `<plugin>.manifest.json` 伴随文件，或规范化的顶层静态元数据声明），确保宿主在**编译或执行任何一行插件 JS/TS 代码之前**即可确定性解析并向用户完整展示所需权限。
2. **制品内容 SHA-256 哈希绑定授权记录**：
   - 用户审阅权限并确认授权时，宿主计算并持久化 **单文件代码制品的 SHA-256 哈希**、**Manifest 规范化哈希**、**已授权静态域名 + 当前配置派生域名集合**与授权时间戳；
   - 每次加载或调度执行前，宿主校验制品与权限快照；凡命中以下任一条件，**立即拒绝自动执行并要求用户重新审阅授权**：
     1. 本地插件单文件代码内容的 SHA-256 哈希发生变化；
     2. Manifest 声明的权限范围扩大（新增静态域名、开启公开重定向、开启本地回环权限、新增凭据或认证绑定规则）；
     3. 用户修改插件配置导致新派生出未授权域名或新的本机回环地址。

---

## 2. Manifest Schema、生命周期 Hooks 与宿主 API 契约

### 2.1 静态 Manifest Schema 方向

```json
{
  "schema_version": 1,
  "id": "postperch.example-source",
  "name": "Example Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "example-source.ts",
  "permissions": {
    "network": {
      "hosts": ["api.example.com"],
      "derive_hosts_from_config": ["feed_urls"],
      "allow_public_redirects": false,
      "max_redirects": 3,
      "allow_loopback_config": false
    },
    "secrets": ["api_token"],
    "auth_bindings": [
      {
        "secret_ref": "api_token",
        "scheme": "https",
        "host": "api.example.com",
        "port": "443",
        "methods": ["GET"],
        "path_prefix": "/v1/items/",
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ],
    "crypto_hmac_secrets": []
  },
  "config_schema": {
    "type": "object",
    "properties": {
      "feed_urls": { "type": "array", "items": { "type": "string" } }
    }
  },
  "limits": {
    "run_timeout_ms": 15000,
    "memory_limit_bytes": 33554432,
    "max_response_bytes": 4194304,
    "max_return_bytes": 2097152
  }
}
```

- `role` 限定 `"source"` 或 `"target"`：Source 实例在非只读运行（`sync`）下暴露 `host.entities.lookup` 与 `host.commitBatch`，而在 `testConnection` 只读运行中两者均不可见且宿主回调双重校验拒绝；Target 实例绝不暴露 `host.entities` 或 `host.commitBatch`。
- `kind_labels`（可选 `map[string]string`，纯展示元数据，不影响网络、凭据或沙箱权限）：仅允许 `role: "source"` 插件声明非空映射（Target 插件声明非空返回 `ErrManifestInvalid`），供桌面端来源子类型快捷筛选条将通用 `messages.kind` 映射为友好展示名；`Manifest.Validate()` 严格校验条目数 `<= 32`、每个 key 非空且无首尾空白/无控制符或 NUL/`<= 128` 字节、每个 label trim 后非空且无控制符或 NUL/`<= 64` 字符。
- `config_schema` 驱动桌面端动态表单（首次安装弹窗与实例详情配置编辑复用同一渲染与校验管线，UI 零硬编码业务插件字段）：
  - 支持 `string`、`integer`、`number`、`boolean`、`array`（`items.type == "string"` 多行输入）与 JSON 回落字段，遵守 `required`、`default`、`minimum`/`maximum` 与 `minItems`/`maxItems` 约束；
  - 支持非 `boolean` 类型字段（主要为 `type: "string"` 或省略 `type`，亦覆盖含非空非 `null` 选项的 `integer` / `number` 等类型）的 `enum: [...]` 渲染为 Paper · Sky 分段选择按钮组（`plugins_schema.go`）：对 `type: "string"` 严格仅接受 JSON 字符串字面量（保留显式 `""`、丢弃 `null`/数字/布尔/对象/数组），若有效字符串选项为空（如 `[]` 或 `[null, 123]`）则标记为无效枚举并拒绝提交，绝不退化为自由文本输入；对含非空 `enum` 的 `integer` / `number` 等非 `boolean` 字段，各选项按字符串形式展示与白名单校验落盘；支持可选扩展 `x-enum-labels`（`map[string]string`）展示中文选项标签，缺失或非法条目安全回落至原始枚举值；支持通用插件无关扩展 **`x-enum-aliases`**（`map[string]string`，格式 `{"<old>": "<canonical>"}`）用于枚举值演进兼容——仅当映射目标 `<canonical>` 存在于该字段 `enum` 中且别名不与已有规范枚举值冲突时生效，在表单草稿回填、默认值解析与保存校验时自动将旧别名归一化为规范枚举值（例如存量 `tracked_close_action="notify"` 实例打开设置表单即可平滑显示并保存为 `"update_entity"`）；提交与草稿校验严格限定于 `enum` 白名单（别名归一化后校验），缺失时按 `default` 回填（插件升级引入新字段时，旧配置中尚未存在的字段在 UI 草稿自动填充 Schema `default`）；
  - 支持可选整数扩展 `x-order` 指定表单展示顺序（未指定者排在显式排序字段之后，按必填优先+字典序回落）；对 `x-order`、`x-enum-labels` 与 `x-enum-aliases` 均实施**局部容错解析**（如非整数 `x-order` 或非对象/非字符串/目标不在 `enum` 中的 `x-enum-labels`/`x-enum-aliases` 条目仅忽略该扩展或非法条目，绝不导致整张表单解析失败退化为 0 字段）。
- `limits` 在宿主硬天花板内尊重 Manifest 声明（默认 `run_timeout_ms = 15000` / 硬天花板 `60000`；默认 `max_response_bytes = 4 MiB` / 硬天花板 `16 MiB`；默认 `memory_limit_bytes = 32 MiB` / 硬天花板 `64 MiB`；默认 `max_return_bytes = 2 MiB` / 硬天花板 `4 MiB`）；任何超出硬天花板的声明均被宿主夹紧，静态权限审查弹窗与已安装实例详情页均显式标注非默认运行预算。
- `permissions.optional_secrets`（可选字符串数组）：显式声明可安全留空的凭据槽位（如可选 HMAC 签名密钥 `hmac_secret`）；Manifest 静态校验强制要求每项均已声明于 `permissions.secrets`、无空串且去重。UI 凭据可选标识（`isSecretSlotOptional`）严格遵守保守通用判定：① 任一 `auth_binding` 绑定该槽且 `optional == false`（必填绑定）时始终为必填（返回 `false`，必填优先）；② 否则若列在 `permissions.optional_secrets` 中则为可选；③ 否则仅当存在 `auth_binding` 绑定该槽且全部绑定均为 `optional == true` 时为可选；未显式声明于 `optional_secrets` 的纯 `crypto_hmac_secrets` 槽保守按必填处理（返回 `false`）。
- `auth_bindings` 支持静态路径、配置 URL 派生（`from_config_key`）与多仓 GitHub 派生（`repo_config_key` + `repo_streams` + `optional` + `require_public_only`）：
  - `repo_config_key` 仅允许搭配 `scheme: "https"`、`host: "api.github.com"`（端口 `443`，且须声明在 `permissions.network.hosts`）、`methods: ["GET"]`、`disallow_query_on_exact: true`、`require_public_only: true`、非空白名单 `allowed_query_params` 及白名单 `repo_streams`（`issues` / `pulls` / `releases`）；
  - `ResolveAuthBindings` 对每个 `<owner>/<repo>` 严格校验并统一小写规范化，为每仓派生 **1 条统一 `AuthBinding`**，同时覆盖元数据精确路径（`/repos/<owner_lower>/<repo_lower>`）与白名单流前缀（`/repos/<owner_lower>/<repo_lower>/<stream>`）；
  - `optional: true` 时，仅当凭据后端返回 `ErrSecretNotFound` 允许跳过注入并匿名访问公开端点；任何非 `ErrSecretNotFound` 的凭据后端故障或 `optional: false` 缺凭据一律 fail-closed 拒绝出站；
  - 全部路径规则均拒绝路径穿越/编码分隔符（`..`、`%2e`、`%2f`、`%5c`、`\`、双斜杠），且所有派生与核验规则在首次安装及重授权弹窗中实时明示；
  - **配置变更派生授权「所见即所批」指纹强绑定（`N1`）**：`internal/plugins` 提供单一规范化派生预览与指纹入口（`PreviewDerivedTargets` / `ComputeDerivedTargetsFingerprint`），对 Manifest 执行与后端审批完全一致的 `normalize()`、`DeriveNetworkTargetsFromConfig` 与 `ResolveAuthBindings`，将全部派生域名、回环地址及规范化五元组凭据绑定（路径/方法/查询参数/`optional`/`require_public_only` 等）序列化并计算确定性 SHA-256 指纹；UI 派生确认框与 `scheduler.UpdatePluginConfigInput.ExpectedDerivedFingerprint` 复用同一指纹，后端在 `ApproveDerivedHosts == true` 时强制校验 `ExpectedDerivedFingerprint` 非空且与事务内算出的规范指纹精确相等，不匹配或为空一律返回 `ErrApprovalRequired` + `ErrDerivedFingerprintMismatch` 且零 DB 写入。
- **`permissions.imap` 与凭据-端点指纹强绑定（PR-1 已落地，详参 [imap-source.md §2](imap-source.md#2-manifest-permissionsimap后端校验与凭据-端点强绑定pr-1)）**：
  - 在 `ManifestPermissions` 新增可选字段 `IMAP *IMAPPermissions`（`json:"imap,omitempty"`），与 `permissions.network` 严格正交（不将 IMAP 主机加入 HTTP 白名单）；仅 `RoleSource` 可声明（`RoleTarget` 声明非空返 `ErrManifestInvalid`）；
  - 字段包括 `from_config_host_key`、`from_config_port_key`、`from_config_username_key`、`secret_ref` 与 `require_tls`；**v1 显式不提供 `allow_starttls` 与 `allow_loopback_config`**，强制 Implicit TLS（`require_tls` 必须为 `true`），且 `secret_ref` 必须声明于 `permissions.secrets` 并禁止出现在 `optional_secrets`；
  - 后端配置校验独立于 UI：host 必须为合法域名（小写归一化、无空白/控制符/scheme/端口/路径，**禁止 IP 字面量**）、port 为整数 `1..65535`、username 非空且 `<= 256` 且无 CR/LF/NUL（不计入防外泄端点指纹）；
  - 新增 `ApprovedIMAPEndpoint { Host string, Port int, SecretRef string }` 纳入上述单一规范派生预览与指纹体系（`PreviewDerivedTargets` / `ComputeDerivedTargetsFingerprint` / `NewApprovalRecord` / `UpdateApprovalDerivedTargets` / `VerifyApproval` / `checkPermissionsExpanded` 及 `ExpectedDerivedFingerprint` CAS）；
  - 在 `ApprovalRecord` 中记录 `IMAPCredentialBoundEndpoint`（由 `ApprovedIMAPEndpoint.Host` 与 `Port` 投影为规范键 `endpointKey = "<host_lower>:<port>"` 并关联 `SecretRef`，记录用户最后一次成功写入并保存对应槽位凭据时绑定的端点）：若用户修改 `imap_host` 或 `imap_port` 而未同步重新输入密码，或插件升级变更 `SecretRef`，保留旧绑定/判为失效并在拨号前强拦截（0 出站连接）；**Keychain 写入失败时绝不更新 `IMAPCredentialBoundEndpoint`**，直至用户重新输入并成功保存凭据后自动刷新绑定。

### 2.2 JS/TS 生命周期 Hooks

单文件制品支持标准 ESM `.js` 及经 `moejs.CompileTS` 编译的 `.ts`；所有跨边界载荷字段名统一使用 snake_case 与核心协议对齐（如 `delivery_id`、`message_id`、`source_id`、`external_id`，`F19`）。

| 插件角色 | 导出 Hook 签名 | 返回契约与职责 |
|---|---|---|
| **Source** | `export async function sync(ctx: SyncContext): Promise<SyncResult>` | 拉取上游并分批调用 `host.commitBatch(messages, checkpoint, expectedRevision)`；返回本轮统计、可选部分失败诊断数组 `errors` 与动态调度建议 `next_delay_ms` / `retry_after_ms`（如遵守 GitHub `Retry-After`） |
| **Target** | `export async function deliver(delivery: DeliveryPayload, message: MessagePayload): Promise<DeliverResult>` | 执行单笔目标投递并结合宿主结构化网络错误阶段返回 4 态结果之一：`{ outcome: "delivered", receipt }`、`{ outcome: "failed", error }`、`{ outcome: "unknown", error? }`、`{ outcome: "abandon", error?, retry_after_ms? }` |
| **通用（可选）** | `export async function testConnection(ctx: TestContext): Promise<TestResult>` | 供插件配置页执行只读/探测连通性验证（同样受全部 SSRF、域名、凭据与脱敏约束，且不向收件箱写入消息） |

### 2.3 宿主注入 API 签名方向

所有宿主 API 均挂在全局冻结 `host` 对象及受控 `webapi.fetch` 下，插件无权篡改全局边界或读取明文密钥：

| API | 签名方向 | 安全与行为硬约束 |
|---|---|---|
| **实例元信息与配置** | `host.instanceId: string`<br>`host.config.get(key: string): unknown` | 仅返回当前实例的非敏感配置，**绝不包含任何明文密钥** |
| **受控网络** | `host.http.request(opts): HttpResponse`<br>`fetch(input, init): Promise<Response>` | 两者底层共享同一 `guardedRoundTripper` 与 `SSRFPolicy`；支持 `method`、`headers`、`body`、`timeoutMs`（**仅可缩短、不可延长宿主 `runCtx` 剩余预算**）、`asBytes`；返回结构化网络错误阶段（`error_phase`）；受控解压、硬字节上限与先脱敏后暴露完全一致 |
| **密码学能力** | `host.crypto.sha256(input: string \| Uint8Array): string`<br>`host.crypto.hasHmacSecret(secretRef: string): boolean`<br>`host.crypto.hmacSha256(secretRef: string, payload: string \| Uint8Array): string` | `hasHmacSecret`（精确 1 参数）与 `hmacSha256`（精确 2 参数，`payload` 须为 `string` 或有效未分离/未越界 `Uint8Array`，显式拒绝 detached `ArrayBuffer` 视图及缩容越界 `ResizableArrayBuffer` 视图，同时允许合法空 `new Uint8Array(0)`）均对 `secretRef` 执行严格非空字符串类型校验（拒绝数组/对象/数字/`null`/空串等隐式强转，抛 `invalid_argument`），且仅接受已在 Manifest `permissions.crypto_hmac_secrets` 中声明的 `secretRef`（未声明抛 `ErrSecretNotAuthorized`）；`hasHmacSecret` 在凭据缺失（`ErrSecretNotFound`）或空串时返回 `false`，存在有效非空密钥返回 `true`，Keychain 锁定或底层存储异常时必须 fail-closed 抛 `ErrRedactionUnavailable` 阻断发送（绝不静默降级跳过签名或泄露明文）；`hmacSha256` 由 Go 宿主在进程内代算 HEX 摘要，插件零明文接触 |
| **非 UTF-8 解码** | `host.text.decode(bytes: Uint8Array \| string, encoding: string): string` | 由 Go `golang.org/x/text/encoding` 解码（支持 `utf-8`、`gbk`、`gb18030`、`shift_jis`、`iso-8859-1` 等），解码后经统一脱敏管道再返回 JS；入参带 `ToGoWith` 字节上限 |
| **隔离轻量 KV** | `host.kv.get(key: string): string \| null`<br>`host.kv.set(key: string, value: string): void`<br>`host.kv.delete(key: string): void` | 按 `instance_id` 强隔离（用于 `ETag`/`Last-Modified` 等缓存）；写入点复验 `(runCtx, runGen)` 并强制先脱敏再落盘 |
| **只读实体查询** | `host.entities.lookup(keys: string[]): Record<string, { state: string, hash: string, seq: number }>` | **仅 Source 角色非只读运行可见**（Target 与 `testConnection` 不可见且回调双重校验拒绝）；仅接受 `entity_key` 字符串数组（严禁传入 `source_key`/`instance_id`）；按当前实例绑定的活跃 `source_key` 在 SQLite WAL 只读快照查询，经 `Redactor` 脱敏并以无原型对象返回；详情见 §2.3.1 |
| **原子批次提交** | `host.commitBatch(entries, checkpoint?, expectedRevOrOpts?): { committed: number, deduplicated: number, observed_updated: number, revision: number }` | **仅 Source 角色非只读运行可用**；单 SQLite `BEGIN IMMEDIATE` 事务内原子应用 Legacy 普通消息或严格三态实体 `Entry`（含 `expect`、强制 `expected_revision` CAS 与保留 `__obs__:` 命名空间）+ Outbox 事件 + 检查点 CAS；写入点复验 `(runCtx, runGen)`，所有字段先脱敏再落盘；详情见 §2.3.1 |
| **受控只读 IMAP（PR-1 宿主与 PR-2 官方 `postperch.imap-source` 插件均已落地）** | `host.imap.listMailboxes()`（仅 `testConnection`）<br>`host.imap.poll(opts)`（`testConnection` / `sync`）<br>`host.imap.fetchMessages(opts)`（仅 `sync`） | 仅当 `Manifest.Permissions.IMAP != nil && Manifest.Role == RoleSource` 时挂载冻结 `host.imap`；底层严格区分认证握手阶段（仅宿主内部执行 `CAPABILITY` / `LOGIN` 或 `AUTHENTICATE PLAIN` / 支持时发 RFC 2971 `ID`）与认证后只读薄包装（仅允许 `CAPABILITY` / `LIST` / `EXAMINE` / `UID SEARCH` / `UID FETCH BODY.PEEK[...]` / `LOGOUT`，禁用 `DebugWriter`），每条命令前复验 `(runCtx, runGen)`；`poll` 以省略 `after_uid`（初始化）vs 显式 `after_uid >= 0`（含 `0`，增量）区分模式防空箱漏收；单次 Call 最多 1 连接、底层 `countingConn` 读上限 `6 MiB`、`BODYSTRUCTURE` 迭代深度 `<= 16` / part 数 `<= 256`、严格零附件拉取且禁止 `BODY.PEEK[]` 整封回退、单 part `<= 512 KiB`、`poll` 上限 `100`（默认 `50`）、`fetchMessages` 上限 `50` 封 / 单封默认 `32 KiB`（最大 `64 KiB`）/ 聚合总正文 `<= 1 MiB` + 非正文元数据硬预算（`subject <= 1 KiB`、地址合计 `<= 64`、单头 `<= 1 KiB`、附件 `<= 32` 且单 `filename <= 256 B`）、`golang.org/x/net/html` 宿主纯文本提取；经 `Redactor` 脱敏与 `ChargeMemory` 计费后返回（插件仍须按实际 JSON 序列化字节 `< 1.5 MiB` 动态拆批）；详参 [imap-source.md §4](imap-source.md#4-宿主只读白名单薄包装3-个-hostimap-原语与-dos-硬上限pr-1) |
| **脱敏日志** | `host.log(level: "info" \| "warn" \| "error", message: string): void` | 先脱敏再截断，写入按实例隔离的**有界环形诊断缓冲**（防止长期运行内存累积，`F17`） |

#### 2.3.1 实体查询与原子批次提交契约（阶段 B `PR-B2`）

1. **同步只读 `host.entities.lookup(keys)`**：
   - **可见性与隔离**：仅在 `manifest.Role == "source" && !rs.readOnly` 时于冻结的 `host.entities` 上注册（Target 插件及 `testConnection` 只读运行均不可见，且回调内部双重校验拒绝）。严禁接受第二个参数（如插件企图传入 `source_key` 或 `instance_id`）；宿主仅在 SQLite WAL 只读事务内通过 `SELECT source_key FROM sources WHERE bound_instance_id = ? AND status = 'active'` 解析当前实例绑定的活跃来源（未绑定或已停用即拒绝）。
   - **输入限额与校验**：必须为非 `null` JS 数组；单次最多 `100` 个 key、单 key 长度 `<= 512` 字节、总跨界解码输入 `<= 64 KiB`；拒绝空字符串、纯空白与任何非字符串元素。
   - **三点运行生命周期保护**：在参数解码前、SQLite WAL 只读查询前及返回 JS 对象前均调用 `checkRunActive(rs.ctx, rs.gen)`；若实例已卸载、升级、失活或超时，整次失败且绝不返回部分数据。
   - **输出安全与最小信息面**：使用 `NewObjectWithProto(nil)` + `CreateDataPropertyOrThrow` 构造无原型对象，对 `__proto__` / `constructor` / `toString` 等敏感键名完全免疫原型污染；仅返回已存在实体的 `{ state, hash, seq }`（经 `Redactor` 脱敏，`seq` 为 `observation_seq` 整数），绝不暴露正文、标签、人工摘要、分拣状态或凭据。
2. **`host.commitBatch` 严格三态 `Entry`、强制 CAS 与保留 `__obs__:` 命名空间**：
   - **互斥三形态严格判别**（未知字段、混用 Legacy 与 Entry 字段、空 `{}`、仅 `expect`、`emit: null` 或 `expect: null` 一律返回 `invalid_argument`）：
     1. **Legacy 普通 Message**：仅含原消息字段（无 `entity_key` / `observed` / `emit` / `expect`），维持原有 1:1 自动建实体逻辑；
     2. **实体 `emit` Entry**：`entity_key` + `observed: { state, hash }` + `emit: Message & { change }`（可选 `expect`），进入 `EntityObserve` 状态机（产生 `entity.observed` 及联动 `entity.resurfaced` / `entity.triaged` 事件并推进 `postperch://inbox` 水位）；
     3. **静默 `observed` Entry**：`entity_key` + `observed: { state, hash }`（可选 `expect`，无 `emit`）——**仅允许更新已存在实体，严禁创建 `head_message_id = NULL` 的幽灵实体**（目标实体不存在时报错并整批回滚）；成功时更新 `observed_state`/`observed_hash` 并计入返回值 `observed_updated`，零消息、零事件、零水位推进。
   - **`expect` 校验与批内顺序语义**：`expect` 支持严格类型校验的 `exists?: boolean`、`state?: string`、`hash?: string`、`seq?: integer`（拒绝未知字段及小数/非整型 `seq`）；同批内同一 `(source_key, entity_key)` 按数组顺序逐条应用，每条 `expect` 对照**事务内前序条目应用后的状态**校验；任一条目失败或校验不匹配，整批（消息、实体、检查点、KV、事件与水位）完整原子回滚。
   - **强制 `expected_revision` CAS**：凡批次包含任意实体 `Entry`（无论是 `emit` 还是静默 `observed`），调用方**必须提供有效的非负整数 `expected_revision`**（缺失、`null`、负数、小数或非数值均返 `invalid_argument`；版本不匹配返冲突并整批回滚），彻底杜绝提交成功但响应丢失后的重试产生重复 `seq+1`。
   - **保留 `__obs__:` 命名空间**：实体 `emit` 省略 `external_id` 时，宿主在事务内原子生成 `__obs__:<entity_key>#<nextSeq>`（由 `UNIQUE(entity_id, observation_seq)` 与 `UNIQUE(source_id, external_id)` 双重兜底）；**禁止**任何 Legacy 普通消息或显式提供的 `emit.external_id` 使用 `__obs__:` 前缀（返 `invalid_argument`）。
   - **容量预算上限**：单批上限 `emit <= 50` 且总条目 `<= 100`（含静默 `observed`），且全部条目序列化 JSON 字节数严格 `<= 1.5 MiB`（`1572864` 字节）。

---

## 3. 执行生命周期、可证伪超时与双轨内存护栏

### 3.1 纯 Go 解释器与单实例互斥防重入

1. **纯 Go 解释器断言**：强制 `CGO_ENABLED=0`，且运行时与单元测试明确断言 `moejs.JITEnabled() == false`。
2. **单实例串行与 `TryLock` 防重入（`R1-b`）**：
   - 每个插件实例持有独立 `callMu` 互斥锁，调用 `Call()` 入口首先执行 `TryLock()`；任何并发触发或重入调用在触碰 `runCtx`/`runGen`/`runActive` 前即刻返回 `ErrConcurrentCall`；
   - 宿主不共享不同插件实例之间的 `moejs.Runtime`、KV、配置或网络授权白名单，异常崩溃仅隔离在单次任务内并可干净恢复。

### 3.2 统一任务上下文、`runGen` 代次与可证伪超时语义

每次插件任务启动分配独立派生 `runCtx`（受宿主超时预算约束）与严格单调递增的运行代次 **`runGen`**；以下任一事件均立即取消 `runCtx`、递增/作废 `runGen` 并中断 JS 执行器：

- 任务达到超时上限；
- 用户禁用、暂停或卸载该插件实例；
- 该插件实例的配置或授权被修改；
- 应用收到关闭/退出信号；
- 新的有效调度轮次被允许接管。

**全接口写入点复验（`R1` / `R1-b`）**：

- `host.http.request`、`webapi.fetch`、`host.entities.lookup`、`host.kv.set`、`host.kv.delete`、`host.commitBatch` 与 `host.imap.*`（PR-1 已落地，每次拨号与每条 IMAP 命令前）全部绑定当前任务的 `(runCtx, runGen)`；
- 在参数转换（如 JS `toString()` 副作用可能拖延或触发取消）完成后、实际落盘提交前的**写入临界点**，必须再次校验 `runCtx.Err() == nil` 且当前代次仍等于 `runGen`，否则立即返回 `ErrRunExpired`。
- **受控只读 IMAP 取消与 R01 Teardown 零写字节不变量（PR-1 已落地）**：TCP/TLS 建连后立即注册 `context.AfterFunc(rs.ctx, func() { _ = rawConn.SetDeadline(time.Now()); _ = rawConn.Close() })`，确保取消/禁用/暂停/卸载/看门狗超时在 `<= 1s` 内打断阻塞读；优雅 `LOGOUT` 仅在 JS Hook 正常返回前且 `rs` 仍 active 时尽力执行（硬 deadline `<= 1s`），一旦进入 `Call` defer teardown（`invalidateRun` 之后）严禁向连接写入任何字节，仅执行 `stop()` + `rawConn.Close()`。

**可证伪的超时与取消验收语义**（`PR-3a` / `PR-3b` 必测）：

1. **已提交合法批次保留**：超时/取消前已成功 `COMMIT` 的合法批次数据与检查点保持完整；
2. **未提交批次全回滚**：写入中途取消或失败的 SQLite 事务经独立有界清理上下文完整 `ROLLBACK`（失败则丢弃坏连接，`R1-a`），零部分写入、零幽灵事件，且后续正常写事务可立即成功；
3. **过期 `runGen` 零新写入/外发权限**：超时、取消或代次漂移后，旧任务无论经同步 HTTP、异步 `fetch`、直接 `kv.set` 还是 `commitBatch` 均无法产生任何新 SQLite 写入、KV 修改或出站 HTTP 请求；
4. **在途资源回收**：触发 `rt.Interrupt` + 取消 `runCtx` + 关闭在途 HTTP 连接 + 结束时调用 `api.Close()`，经多轮压测采样验证活跃连接回落至 `0` 且 goroutine / 堆内存呈稳定收敛趋势（`F6`、`F14`）。

### 3.3 双轨内存护栏与跨界字节上限

M1 实测证实 `moejs` 存在两类内存超限路径，宿主必须双轨覆盖：

1. **不可捕获的 `MemoryLimitError`**：由 `moejs.Options{ MemoryLimit: ... }` 触发的运行中断（JS `try/catch` 无法吞掉），用于拦截持续内存累积/死循环分配；
2. **可捕获的 `RangeError`**：单次超大分配（如超大 `Array`/`TypedArray`）触发标准 JS `RangeError`，宿主须正确处理未捕获异常返回，避免将单次可捕获异常误认为宿主崩溃；
3. **JS → Go 跨界硬字节上限**：凡将 JS 值解码回 Go（`ToGoWith`、`UnmarshalWith`、返回值、消息批次、检查点、HTTP 请求体、解码字节）一律传显式 `moejs.DecodeOptions{ MaxBytes: ... }`，超限直接报错，防止大对象跨界序列化引发宿主 OOM。

---

## 4. 安全网络、R2-a 受控解压、五元组凭据注入与全出口脱敏

### 4.1 `DialContext` IP 级 SSRF 防护、受控代理与 TUN Fake-IP 策略（`R3` / `M6-1d`）

1. **安全双通道与桌面端受控代理（纯 Go `CGO_ENABLED=0`）**：
   - 桌面端在独立 `app_settings` 表持久化 3 项网络通用设置（默认跟随系统代理并开启受控 TUN Fake-IP 放行；修改保存后立即失效并刷新在用插件沙箱网络策略，无需重启应用）：
     - `network_proxy_mode`：`"system"`（默认，macOS 经纯 Go 短超时/短 TTL 缓存调用 `scutil --proxy` 解析 `HTTP`/`HTTPS`/`SOCKS` 与 `ExceptionsList`，未启用或非 macOS 回落 `HTTPS_PROXY`/`HTTP_PROXY`/`ALL_PROXY`/`NO_PROXY`）| `"manual"`（手动指定代理）| `"direct"`（直连）；
     - `network_proxy_url`：仅 `"manual"` 模式生效；严格限定 `http` / `https` / `socks5` / `socks5h`、须含合法 host 与 port、禁止空白/换行，且**严禁携带嵌入账号密码（`user:pass@`）**以坚守 SQLite 零明文凭据红线（若系统/环境变量代理 URL 含 `userinfo`，所有错误文案与诊断出口强制脱敏）；
     - `network_allow_tun_fake_ip`：布尔开关（默认 `true`），控制直连路径对 `198.18.0.0/15` 的受控放行。
   - **外层防线零削弱**：无论直连或代理路径，`AllowRequest`（域名白名单、scheme 校验、非授权禁止原始 IP）、五元组凭据绑定 + 运行期公开仓核验、`CheckRedirect`（禁止带密重定向）、`R2-a` 受控解压双限额与 `Redactor` 全出口脱敏全部 100% 强制生效；插件 JS 绝无权指定、修改或绕过宿主代理目标。
   - **Loopback 与受限字面 IP 强制旁路代理**：凡目标为回环地址（`localhost` / `127.0.0.0/8` / `::1`）或非公网受限 IP 字面量（如 `169.254.169.254`、`10.0.0.1`、`198.18.0.81` 等），强制旁路代理并走原有 `guardedDialContext`；当有效代理存在且目标为非回环白名单域名时，经由独立隔离的 `proxyTransport`（仅连接该受控代理地址，完整开启 TLS 证书校验、`DisableCompression: true`、`ForceAttemptHTTP2: false`）出站，避免因代理监听 `127.0.0.1:<port>` 而被 `guardedDialContext` 误拦截。
2. **强制 `DialContext` 逐 IP 校验与受控 TUN Fake-IP（`198.18.0.0/15`）放行**：
   - 直连传输层强制设置 `Proxy: nil`；在 `DialContext` 中解析目标主机全部 IP（或校验字面 IP），遍历校验并拦截一切非公网地址：**loopback（`127.0.0.0/8`、`::1`）、RFC1918 私网、link-local（`169.254.0.0/16`、`fe80::/10`）、CGNAT（`100.64.0.0/10`）、云 metadata（`169.254.169.254`）、`0.0.0.0/8`、带 Zone 的 IPv6（如 `%en0`）、6to4/Teredo/废弃 site-local 与 IANA 保留前缀（`2002::/16`、`2001::/32`、`2001::/23`、`fec0::/10`、`192.88.99.0/24`）、组播、未指定地址及 IPv4-mapped IPv6（`::ffff:127.0.0.1` 等）**；
   - **回环例外**：仅当插件 Manifest 声明 `allow_loopback_config: true` 且用户显式确认本地地址后，仅对该实例配置的**精确 `ip:port` / `localhost:port` / `*.localhost:port`**（与 Manifest 侧 `isLoopbackHost` 对称一致，且要求解析结果本身为回环 IP）放行回环，其余一切内网/metadata 地址与端口仍一律拦截；
   - **受控 TUN Fake-IP 例外（仅限直连路径，4 项条件须同时满足）**：当且仅当同时满足 ① `network_allow_tun_fake_ip == true`、② 请求协议为 `https`（强制校验目标域名 TLS 证书，绝不放行明文 `http`）、③ 原始目标 `host` 为实例白名单域名（严禁原始 IP 字面量）、④ 解析 IP 落入 RFC 2544 `198.18.0.0/15` 时放行该 IP；其余所有受限网段（含混合解析记录中夹杂其他内网 IP）继续 100% 封禁。当开关关闭且白名单 **HTTPS** 域名解析到 `198.18.0.0/15` 时，在 `ErrSSRFBlocked` 错误中返回脱敏中文引导提示（指引在「通用设置 → 网络与代理」开启 Fake-IP 放行或配置代理）；明文 HTTP 命中 Fake-IP 直接提示仅允许 HTTPS 白名单域名。
   - **`DialGuardedTLS`、`imaps` 专属 TUN Fake-IP 与 SOCKS 优先代理边界（PR-1 已落地，详参 [imap-source.md §3](imap-source.md#3-网络dialguardedtlsimaps-fake-ip代理与断连不变量pr-1)）**：
     - 新增 `NetworkGuard.DialGuardedTLS(ctx, endpoint)`，拨号前复验 `checkRunActive(ctx)`、`ApprovedIMAPEndpoint` 与 `IMAPCredentialBoundEndpoint`，并接入网络诊断 RingBuffer；
     - dial meta 新增 `imaps` 类型，将 `allowTUNFakeIP` 放行条件扩展为 `(meta.scheme == "https" && g.isHostAllowed(meta.origHost)) || (meta.scheme == "imaps" && meta.origHost == approvedIMAP.Host)`（均伴随强制 TLS 证书链 + `ServerName == host` 校验，不将 IMAP 主机塞入 HTTP 白名单）；受限 IP 字面量在直连和代理模式下均绕过代理并走 guarded 拒绝；
     - `system_proxy.go` 新增面向非 HTTP TCP 协议的代理探测（`ProxyForTCP`），遵守 `ExceptionsList` / `NO_PROXY`，同时存在 `SOCKSProxy` 与 `HTTPSProxy` 时**优先选择 `SOCKSProxy`**，无 SOCKS 时回退 `HTTPSProxy`；手动代理严禁 userinfo（Basic 认证仅可能来自环境变量代理）；支持 `socks5`/`socks5h`（`golang.org/x/net/proxy`）、`http` 与 `https` 代理 `CONNECT`（两者均复用受控握手客户端并限制响应头 `<= 16 KiB`，对 `407` 与 `403`/`405` 拒 993 端口给出清晰中文指引，`https` 代理走 TLS-over-TLS）；显式声明经 `socks5h` / HTTP(S) `CONNECT` 代理时目标域名由代理侧解析，宿主严格保证连接对象仅限于用户明确审批的单一 `ApprovedIMAPEndpoint`。
3. **静态 + 配置派生动态域名白名单**：
   - 每个请求出站前必须命中该实例「Manifest 静态声明域名 ∪ 用户配置派生且已授权域名」集合，未声明域名直接返 `ErrDomainDenied`。
4. **精确哨兵错误与分阶段验证保证**：
   - 严格区分五类哨兵错误，并按拦截发生阶段拆分两类不可混用的验证断言：
     - **前置拒绝类（请求未发出或跳转未跟随）**：`ErrSSRFBlocked`、`ErrDomainDenied` 及被禁止的重定向下一跳（`ErrRedirectBlocked`）——必须按精确哨兵断言，并校验被拒目标（含重定向下一跳目标）**实收请求数为 `0`**；
     - **响应后拒绝类（上游已收到请求并回包）**：`ErrResponseTooLarge` 与 `ErrUnsupportedEncoding`（未知或堆叠编码）——必须按精确哨兵断言，并校验**响应内容零字节暴露给 JS、不触发任何后续请求**，且在交付语义上按**请求可能已发送**处理（见第 4.5 节 `unknown` 归类）。

### 4.2 分层重定向策略（区分实际重定向与 `304 Not Modified`）

| 请求类别 | 重定向策略 |
|---|---|
| **带凭据请求**（命中任意 `AuthInjection` 规则，或请求含 `Authorization` 头） | **强制禁止重定向**（`301`/`302`/`303`/`307`/`308` 等跳转，绝不跟随 `Location`），返回 `ErrRedirectBlocked`（防凭据外泄及 `POST → GET` 语义篡改） |
| **无凭据且未开启公开重定向的请求**（默认，含所有 Target 插件） | **强制禁止重定向**（绝不跟随 `Location`），返回 `ErrRedirectBlocked` |
| **无凭据且 Manifest 显式开启 `allow_public_redirects: true` 的公开源**（如 RSS） | 允许受控有限跳（默认最多 `3` 跳），**每一跳均重新执行域名白名单校验与 `DialContext` IP 级 SSRF 校验**（拦截允许域名跳转到未授权域名或内网/metadata IP） |

- **条件请求 `304 Not Modified` 明确放行（严格限定 `GET` / `HEAD`）**：依据 RFC 9110 §15.4.5 严格区分实际重定向与只读条件缓存命中——仅当请求方法为 **`GET` 或 `HEAD`**、携带条件请求头（`If-None-Match` / `If-Modified-Since`）且响应为 `304 Not Modified` 时，宿主**允许正常返回 `304` 给插件（绝不跟随任何 `Location` 头）**，覆盖带凭据的 GitHub 元数据条件请求与无凭据的 RSS 条件 GET；对 `POST` 等非只读方法（即便携带 `If-None-Match`）收到的 `304` 与其余一切被禁用的 `3xx` 状态码一律按 `ErrRedirectBlocked`（`MayHaveSent: true`）阻断。

### 4.3 R2-a 宿主统一受控解压与双阶段硬字节上限（`R2-a` / `F20`）

为防止压缩响应绕过响应体大小上限（Zip Bomb）或在宿主脱敏之后才被 `webapi` 解压导致密钥泄漏，确立以下不可违背管线：

1. **禁用传输层隐式解压**：`http.Transport` 强制设置 `DisableCompression: true`，所有解压完全由宿主 `guardedRoundTripper` 在单一点统一执行。
2. **检查全部 `Content-Encoding` 响应头（`F20`）**：
   - 必须读取 **`resp.Header.Values("Content-Encoding")`**（不得仅调用 `Header.Get`，防止攻击者发送多个同名 `Content-Encoding` 头绕过校验）；
   - 拆分并规范化全部头值：仅允许「无该头 / 单一 `identity`」、「单一 `gzip` 或 `x-gzip`」、「单一 `deflate`」三种情况；
   - 凡出现**多条同名头**、**逗号堆叠编码**（如 `gzip, gzip`、`gzip, deflate`）或**未知/未支持编码**（如 `br`、`zstd`）一律直接返回 `ErrUnsupportedEncoding`。
3. **压缩输入流与解压输出流双阶段显式硬字节上限（禁静默截断）**：
   - `identity`：最多读取 `MaxResponseBytes + 1` 字节，超限即返 `ErrResponseTooLarge`；
   - `gzip` / `x-gzip`：对**压缩输入流**和**解压输出流**均施加 `MaxResponseBytes` 硬上限；特别要求显式处理 **multi-member（多成员）gzip 流边界**——不可依赖单次 `gzip.Reader` 在读完某成员或压缩流触达限额时静默返回 `io.EOF` 而截断数据；必须检查压缩流是否已超出上限字节或解码后输出超出 `MaxResponseBytes`，任一超限均显式返回 `ErrResponseTooLarge`；
   - `deflate`：先对压缩输入流做 `MaxResponseBytes + 1` 截断检测（超限即返 `ErrResponseTooLarge`），再经 zlib/raw deflate 解压并对解压输出流做 `MaxResponseBytes + 1` 检测（超限即返 `ErrResponseTooLarge`）；
   - 解压完成后删除 `Content-Encoding` 头并置 `resp.Uncompressed = true`，再更新精确 `Content-Length`。
4. **先解压、再限额、再脱敏、后暴露 JS**：
   - 顺序不可颠倒：只有在完成受控解压并通过双阶段字节上限后，才执行响应正文脱敏；
   - 同步覆盖 **`resp.Status`（对应 JS `Response.statusText`）**、全部响应头（Header key 与全部 value）及响应正文（文本与二进制 `asBytes` 均覆盖），确保脱敏后的内容才进入 `moejs` / `webapi` 可见边界；
   - **响应后拦截验收口径**：`ErrUnsupportedEncoding` 与 `ErrResponseTooLarge` 发生于上游已收到请求并回包之后，测试不得虚构「上游实收 0 请求」，而须断言精确哨兵错误、响应内容零字节暴露给 JS、零后续请求，且对 Target 交付按「请求可能已发送」归类。

### 4.4 五元组凭据注入与全出口统一脱敏（`R2` / `R2-b`）

1. **五元组精确凭据绑定（含精确路径、边界保护、多仓派生与运行期公开仓门禁）**：
   - 每条凭据注入规则强制绑定精确五元组 **`(scheme, host, port, method, pathMatcher)`**（默认端口按 `http→80` / `https→443` 规范化）；`pathMatcher` 支持**精确路径**（如 `/repos/<owner>/<repo>`，可限制无查询参数）、**带路径边界保护的前缀/流路径**（如 `/repos/<owner>/<repo>/issues`、`/repos/<owner>/<repo>/pulls`、`/repos/<owner>/<repo>/releases`，绝不匹配相似前缀如 `/repos/<owner>/<repo>-evil`）以及**经宿主核验后动态绑定的受控派生路径**（如核实白名单仓 `GET /repos/<owner>/<repo>` 返回的 `repo_id` 后仅放行 `/repositories/<repo_id>/<stream>` 并继续执行分页查询参数白名单校验）；原始 URL 路径一律拒绝 `..`、`%2e`、`%2f`、`%5c`、`\` 与双斜杠，缺任一维度或任一校验不通过均绝不注入凭据头；
   - **独立运行期公开仓核验状态机（`require_public_only: true`，零信任 JS）**：严格区分「用户持久化授权（`ApprovalRecord`）」与「上游仓库当前公开性（运行期状态）」。每次 `Sandbox.Call` 开始前重置运行期公开仓核验态及旧 `/repositories/<repo_id>/<stream>` 派生绑定：
     - **未核验**：仅放行 `GET /repos/<o>/<r>` 元数据预检，前置拦截一切流路径与派生路径（`ErrRepoNotVerifiedPublic`，0 上游请求）；
     - **已核验公开**：宿主在完成 `R2-a` 解压与字节上限检查后独立解析 JSON，仅当 `200 OK`、`id > 0`、`strings.EqualFold(full_name, o+"/"+r)` 且 `private === false`（严格布尔值）时放行该仓白名单流路径并原子替换 `/repositories/<repo_id>/<stream>` 派生绑定；
     - **私有或异常**：凡 `private !== false` / 缺失 / 非 `200` / `304` / 被阻断 `3xx` / 传输失败，立即清除该仓运行期核验态并撤销派生绑定（私有返回 `ErrRepoPrivateForbidden`），阻断该仓本轮后续流请求；
   - **显式可选凭据（`optional: true`）**：仅当凭据查询明确返回 `ErrSecretNotFound` 时跳过注入 `Authorization` 头以支持公开匿名访问；任何非 `ErrSecretNotFound` 的后端故障（如 Keychain 不可用）仍严格 fail-closed；
   - 插件无任何读取明文密钥的 API；UI 配置页凭据字段采用「只写不回显」。
   - **凭据注入验收要求**：正例覆盖元数据精确路径、三流路径与已核验 `repo_id` 分页路径成功注入（含匿名/PAT 切换）；反例覆盖跨仓路径（其他 `owner/repo`）、相似前缀路径（如 `/repos/<owner>/<repo>2` 或 `/repos/<owner>/<repo>-extra`）、路径穿越/编码分隔符、未核验或伪造 `repo_id`（`/repositories/<unverified_id>/<stream>`）、公转私即刻撤销以及非白名单分页参数均**拒绝放行或拒绝注入凭据**。
2. **全出口统一先脱敏再截断**：
   - 脱敏规则覆盖该实例全部关联密钥（原始密钥值与拼装后的认证头值），同时匹配：**原文、大小写不敏感逐字节混合 `%XX` 百分号编码、双重编码 `%25XX` 以及标准 `Base64` 变体**，统一替换为 `[REDACTED]`；PR-1 已同步在 `Redactor` 中额外注册 **IMAP `LOGIN` quoted-string 转义后的密码形态**（转义 `\` 与 `"`）及 **SASL `PLAIN` 的 `base64("\x00" + username + "\x00" + password)` 组合形态（含标准与无 padding 变体）**，并强制禁用 `go-imap` `DebugWriter`；
   - 必须严格执行 **先脱敏再截断**（防止截断将密钥切开后漏脱敏尾部残片）；
   - 覆盖全部入站与出站出口：`resp.Status`（`statusText`）、响应头、响应正文、同步与异步 JS/Go 错误（保留 `errors.Unwrap()` 哨兵语义）、`host.log`、`host.kv`、`host.text.decode`、`messages` 全部字段、`source_checkpoints`、`deliveries.receipt_json` 与 `error_json`、MCP 响应及运行诊断导出；
   - 测试规范：验证入站隔离时，密钥必须由 Go 测试宿主随机生成（绝不写入 JS 源码），并通过宿主颁发的单向 SHA-256 探针在 JS 内部验证「未见明文且只见脱敏值」，再辅以独立无网络出口脱敏测试，避免仅靠外层返回值脱敏掩盖入站泄漏（`R2-b`）。

### 4.5 结构化网络错误阶段枚举

`host.http.request` 与宿主网络诊断层必须将 Go 底层网络与策略错误归类为稳定的 `error_phase` 枚举，供 Target 插件精确决策 `failed`（确定未发出）vs `unknown`（可能已发出）vs `abandon`（可重试瞬时错误）：

| `error_phase` | 典型触发原因 | Target 默认建议语义 |
|---|---|---|
| `ssrf_blocked` | `DialContext` 拦截内网/回环/metadata IP | `failed`（策略拒绝，未发出） |
| `domain_denied` | 目标域名不在实例白名单 | `failed`（策略拒绝，未发出） |
| `redirect_blocked` | 命中禁重定向或超过跳数 | 仅当 `!may_have_sent` 时判 `failed`；若已发出请求（如 `POST`）后收到上游 `3xx` 被阻断（`may_have_sent == true`，绝不跟随下一跳），宿主 `TargetRunner` 与 Target 插件统一按 **`unknown`** 结算 |
| `response_too_large` | 响应超 `MaxResponseBytes` | `unknown`（已发请求，回包超限） |
| `unsupported_encoding` | 未知或堆叠 `Content-Encoding` | `unknown`（已发请求，回包不可解码） |
| `dns` | DNS 解析失败 | `failed` 或 `abandon`（确定未建立连接） |
| `connect_refused` | TCP 连接被拒（`ECONNREFUSED`） | `failed` 或 `abandon`（确定未发请求体） |
| `tls_error` | TLS 握手或证书校验失败 | `failed`（确定未发应用层请求） |
| `timeout` | 请求/读取超时或上下文取消 | `unknown`（可能已发出，或按 `delivery_id` 策略 `abandon`） |
| `read_interrupted` | 建连/发送后连接重置或 `EOF` | `unknown`（可能已送达，或按 `delivery_id` 策略 `abandon`） |
| `network_error` | 其他未细分底层传输异常 | `unknown`（保守处理，人工核对） |

---

## 5. Source / Target 宿主托管、三大真实插件映射与 Canary 隔离

### 5.1 Source 调度与 Target Runner 宿主托管

- **Source 调度器（`PR-3b` / `PR-M6-1a`）**：
  - 按实例维护独立定时器与互斥锁，防重叠执行；
  - 采纳插件 `sync()` 正常返回时的 `next_delay_ms` / `retry_after_ms`（夹紧到宿主安全上下界 `1s..24h`，其中 `DefaultSourceMaxDelay = 24h` 以覆盖 `poll_interval_seconds` 上限与长限流退避）；对 `ErrIMAPAuthFailed` 采用 `30m → 6h → 24h` 防风控长退避阶梯，对 `ErrIMAPCredentialEndpointMismatch` 采用 `30m` 起步退避（均受 `[minDelay, maxDelay]` 夹紧）；UI 手动 `SyncNow` 上下文超时 `65s`（高于沙箱 60s 硬上限）；
  - 订阅 `mygo.Power.OnResume`，休眠唤醒后经随机抖动恢复拉取；
  - 数据可靠性完全依赖 `host.commitBatch` 单事务原子提交，严禁靠分离的写入 + `kv.set` 拼凑检查点。
- **Target Runner 宿主托管（`PR-3b`）**：
  - Go 宿主统一托管 `claim → 发送前配置复核与落盘 send_attempted = true → 调用插件 deliver(delivery, message) → report / abandon` 全循环，插件不接触租约与状态机内部细节；
  - 强制单次 `deliver` 超时 `< lease_ttl * 0.5`；
  - 与 [desktop.md 第 4.5 节](desktop.md#45-交付目标绑定与单调发送事实r5-a--r5-b) 的 `R5-a`/`R5-b` 规则无缝协同：发送前检测到目标已软删或 `config_revision` 变更时**绝不发起出站请求**，并统一调用 `evaluateRetryEligibility` 依据数据库持久化的历史 `send_attempted` 结算（仅 `!send_attempted` 结算 `failed`；若前一次尝试已持久化 `send_attempted == true`——含 `delivery_id` 超时退回 `pending` 后再次领单前发生配置变更的跨重试场景——或发送中/崩溃后发生配置变更与删除，一律结算 `unknown`）；
  - 优雅退出时停止新领单，等待在途 `deliver` 在有界窗口内完成并提交回执后再关闭。

### 5.2 三大真实插件契约映射矩阵（防 M6 返工硬约束）

底座契约（`PR-3a`/`PR-3b`）、阶段 B–C 扩展及邮件路线 1（`PR-1` / `PR-2`）已完整支撑全部四款官方业务插件（`github-source v1.2.0`、`imap-source v1.0.0`、`rss-source v1.0.0`、`webhook-target v1.0.0`）的业务与安全需求：

| 官方插件（`apps/desktop/plugins/official/`） | 关键业务与安全需求 | 对应底座契约硬要求 | 交付与分层结论 |
|---|---|---|---|
| **`rss-source`** (`apps/desktop/plugins/official/rss-source/rss-source.ts` & [rss-source.md](rss-source.md)) | • 经官方插件目录分发（`v1.0.0`，零特权、零预装），用户动态输入任意公网 `feed_url`，支持 RSS 2.0 / Atom 1.0 线性无回溯 XML 解析（CDATA、注释、命名空间、Atom XHTML、相对链接按最终响应 URL 解析、实体解码、危险标签剥离、禁止 DTD 与 `<= 500` 条诊断截断）<br>• 非 UTF-8 源（UTF-8 / GBK / GB18030 / Shift_JIS / ISO-8859-1）多编码转码（BOM → `Content-Type charset` → XML 声明 → UTF-8）<br>• 仅允许同一派生主机内有限跳重定向（跨主机跳转由 `domain_denied` 拦截并提示更新规范 `feed_url`）<br>• `feed_hash` 命名空间实体键 `rss:<feed_hash>:<item_hash>`（改 `feed_url` 自动重置）、首次截断抑制基线（`suppressed_keys <= 2000` 防次轮 HTTP 200 补发）、多批提交终批原子发布 ETag/`Last-Modified`、`304` 零写入与 `notify_on_content_updates` 向前生效；只读 `testConnection()` | • `derive_hosts_from_config: ["feed_url"]` + `allow_public_redirects: true`（逐跳复验同授权域名 + IP SSRF）+ `allow_loopback_config: false`<br>• 宿主提供 `host.http.request({ asBytes: true })`、`host.text.decode` 与 `host.crypto.sha256`（零外部 npm 依赖）<br>• `host.entities.lookup` + `host.commitBatch` 严格 `Entry`（强制 `expected_revision` CAS + `expect` + `1.5 MiB`/`emit<=50`/`Entry<=100` 分批） | 已在阶段 C `PR-C3` 交付为官方 `postperch.rss-source v1.0.0`（纯 JS 线性解析器，零外部 npm 打包依赖），全链路集成与卸载恢复验收通过 |
| **`github-source`** (`apps/desktop/plugins/official/github-source/github-source.ts` & [github-source.md](github-source.md)) | • 经官方插件目录分发（`v1.2.0`，零特权、零预装），支持最多 `20` 个白名单公开仓库的 Issues（`github.issue`）+ Pull Requests（`github.pull_request`）+ Releases（`github.release`）三流只读同步<br>• 固定 `https://api.github.com` 仅 `GET`，严禁 `3xx` 重定向；每轮每仓执行全量 `GET /repos/<o>/<r>`（不发 `If-None-Match`）由宿主与插件双重核验 `private === false`<br>• 可选 Fine-grained PAT（未配置时匿名公开访问，配置后仅注入已核验公开仓五元组并全出口脱敏）<br>• 彻底移除旧版 300/3,000 本地 `items` 指纹缓存与 `e<epoch>:u<ts>:k<seq>` 外部 ID，改为 `host.entities.lookup(keys)` 读取宿主持久实体 `{ state, hash, seq }` + `host.commitBatch` 严格 `Entry`（含 `expect` 与强制 `expected_revision` CAS + 宿主生成 `__obs__:<entity_key>#<nextSeq>`）+ 静默 `observed` Entry（根治 `N2`/`N3`）；精确 JSON 序列化分段提交（`emit <= 50`、总 `Entry <= 100`、`<= 1.5 MiB`）+ `22s` 软超时与 `sweep_done_streams` 公平轮转<br>• 三态分页语义校验（无效 `rel="next"` 不推进水位）、`403`/`429` 限流正常返回 `retry_after_ms`、单仓故障隔离、只读 `testConnection()`（绝不调用 `host.entities.lookup`）与 `tracked_close_action` `"notify"` → `"update_entity"` 平滑兼容 | • 单文件 `.ts` 经 `moejs.CompileTS` 纯 type-stripping 运行（零 Node 内置依赖）<br>• 统一 `repo_config_key` + `repo_streams` + `optional: true` + `require_public_only: true` 五元组绑定与宿主运行期公开仓核验状态机（自动派生 `/repositories/<repo_id>/<stream>`，公转私/异常即刻撤销）<br>• 宿主天花板内尊重 `limits`（`run_timeout_ms: 30000`、`max_response_bytes: 5242880`）与 `DefaultSourceMaxDelay = 24h`<br>• `host.entities.lookup` + `host.commitBatch` 严格 `Entry` / `expect` / 强制 `expected_revision` CAS + `x-enum-aliases` 通用别名归一化<br>• 测试专用底层 `BaseTransport` 注入缝支撑零修改真插件全链路本地 mock、v3→v4 升级衔接与桌面 UI E2E 验收 | 已在 M6-1 交付并经阶段 B `PR-B2` 升级至 `v1.2.0` 实体宿主化架构，全链路验收通过 |
| **`webhook-target`** (`apps/desktop/plugins/official/webhook-target/webhook-target.ts` & [webhook-target.md](webhook-target.md)) | • 经官方插件目录分发（`v1.0.0`，零特权、零预装），支持 `envelope`（`postperch.delivery.v1` JSON）与 `ntfy`（UTF-8 安全截断正文、RFC 2047 UTF-8 Base64 中文标题、`Tags`/`Click`/`Priority`）双格式<br>• 复用宿主 `target_configs.idempotency`（严禁重复配置字段），区分 `delivery_id` vs `unknown`；强制禁止 `3xx` 与内网/回环地址<br>• 可选五元组 Bearer（`auth_secret`，`POST`/`HEAD`）与可选 `HMAC-SHA256`（`hmac_secret`，经 `host.crypto.hasHmacSecret` 检查，后端故障强制阻断）<br>• 自定义头按 HTTP token 校验、去重、拦截控制字符与保留/ntfy 别名头；无副作用只读 `HEAD` `testConnection`（`2xx`/`405` 成功，鉴权/4xx/5xx/异常抛错）；512B UTF-8 脱敏回执 | • 宿主托管 Target Runner（`claim`/`send_attempted`/`deliver`/`report`/`abandon`/重启恢复）<br>• `R5-a`/`R5-b` 绑定 `(instance_id, config_revision, send_attempted)`，配置变更在途零改投（`destBHits == 0`）<br>• 宿主提供 `host.crypto.hasHmacSecret` + `host.crypto.hmacSha256` 与结构化 `error_phase` / `may_have_sent`（已发 POST 后 `redirect_blocked` 统一按 `unknown` 结算） | 已在阶段 C `PR-C2` 交付为官方 `postperch.webhook-target v1.0.0`，全链路集成与桌面 UI 历史快照外发验收通过 |
| **`imap-source`** (`apps/desktop/plugins/official/imap-source/imap-source.ts` & [imap-source.md](imap-source.md)) | • 经官方插件目录分发（`v1.0.0`，零特权、零预装），支持公网 Implicit TLS IMAP 邮箱只读增量同步（零 `\Seen` 改写、零附件下载、零追踪像素纯文本 Markdown 安全转义与附件元信息清单）<br>• 多文件夹 `UIDVALIDITY + initialized + last_uid` 检查点、空箱初始化（`last_uid = 0`）后显式 `after_uid: 0` 增量拉取、`initial_lookback_days` 精确 UTC `internal_date` 窗口精筛与 `UIDVALIDITY` 变更重置幂等去重<br>• 稳定防抢注 `external_id`、默认 `single` / 可选 `thread`（同批每线程最多 1 条观测 + 批前现查 `host.entities.lookup` 彻底闭合 R6 跨文件夹重放 CAS 冲突）、按 Go `encoding/json` 序列化字节 `< 1.5 MiB` 动态拆批与单条安全截断、仅在仍有未完成待办工作时返回 `next_delay_ms: 60000`（60 秒）平滑续传（默认保守配置 `poll_interval_seconds=900` 下限 `300`、`initial_lookback_days=3`、`max_initial_messages_per_mailbox=30`、`max_messages_per_run=30`）<br>• 三类邮件启发式分类（`mail.direct` / `mail.newsletter` / `mail.automated` 配合 `kind_labels`）与只读中文 `testConnection()` 诊断 | • `permissions.imap`（正交于 `permissions.network`）、`ApprovedIMAPEndpoint` 与 `IMAPCredentialBoundEndpoint` 凭据-端点强绑定<br>• 宿主受控只读 `host.imap` 三原语（`listMailboxes` / `poll` / `fetchMessages`）、两阶段协议白名单、`ErrIMAPAuthFailed` 透传（调度器 `30m → 6h → 24h` 防风控长退避）、`DialGuardedTLS` / `imaps` TUN Fake-IP / SOCKS 优先代理、DoS 硬上限与全出口脱敏<br>• 首次绑定自动加入 `mcp_excluded_source_keys`（默认对本地 MCP 隐藏，可在 UI 显式开关） | 已在邮件路线 1 `PR-1`（宿主）+ `PR-2`（插件）交付为第 4 款官方内置非预装插件 `postperch.imap-source v1.0.0`，全链路集成与桌面 UI E2E 验收通过 |

### 5.3 Canary 插件隔离策略

- **独立存放，严禁内嵌生产列表**：第一期底座用于纵切验证与 M5 端到端验收的合成 Canary 插件（Source Canary 与 Target Canary）独立存放于 **`apps/desktop/testdata/canary/`**（单文件 ESM 代码 + 静态 Manifest），**严禁打包内嵌进生产 `.app` 的默认已安装或默认启用插件列表**。
- **真实用户导入流程验收（`PR-5`）**：M5 验收必须使用干净构建的正式 `.app`（初始插件列表为空态），经由「插件管理 → 导入本地单文件 Canary 插件 → 静态 Manifest 权限审查与确认授权 → 配置参数与凭据 → 立即同步入库 → 人工分拣与外部 Agent MCP 协同 → 外发至本地 Canary Webhook → 关窗常驻、休眠唤醒与重启恢复」完整走通真实用户路径。

### 5.4 官方插件目录、内容寻址升级与引用计数 GC（`M6-1`）

- **统一目录与零特权红线**：
  - 官方单文件插件源码维护于 `apps/desktop/plugins/official/<id>/<entry>`，由 `apps/desktop/plugins/official/catalog.go` 通过 `//go:embed` 暴露只读目录索引（名称、版本、角色、说明、内嵌字节、完整 SHA-256 与规范化 Manifest Hash）；
  - **严格零预装、零特权**：全新启动时已安装插件数恒为 `0`；用户经插件管理「官方插件目录 → 审查并导入」触发落盘后，与本地导入插件走完全一致的 `PreviewArtifact` 零代码执行预审 → 静态权限审查弹窗（实时预览派生五元组与非默认运行预算）→ 双哈希绑定显式授权路径。
- **不可变内容寻址落地与引用计数 GC（`CatalogStore`）**：
  - 落盘路径固定为 `<data_dir>/plugins/catalog/<plugin_id>/<full_sha256>/<entry_filename>`（目录 `0700`、文件 `0600`），严格校验路径段与真实文件身份（拒绝穿越、外部符号链接别名及大小写变体别名），经 `temp + fsync + rename` 原子写入并回读校验 SHA-256，绝不原地覆盖已发布版本；
  - 多实例可共享同一不可变版本文件；启动、卸载或升级完成后由引用计数 GC 回收旧版本目录——仅当该 `<full_sha256>` 既不被 `plugin_instances` 任意行引用、无内存安装/升级 pin 锁定、且非当前内嵌最新版本时才会删除。
- **原子升级重授（`ReauthorizePlugin` + `NewArtifactPath`）**：
  - 当目录内存在同一 `plugin_id` 的更新 SHA-256 时，UI 展示「官方目录有更新版本 → 审阅升级」入口，打开新旧权限/版本/预算差异弹窗；
  - 确认升级时同事务原子更新 `artifact_path`、`approved_sha256`、`approved_manifest_json` 与 `approval_record_json`，强校验 **`manifest.ID == inst.PluginID && manifest.Role == inst.Kind`**，完整保留原配置、已保存凭据与暂停态，失败整事务回滚。

---

## 6. 历史发现追溯表（`R1`–`R7`、`F1`–`F20` 与规格修订项）

以下权威台账将 M1 评审的全部 Required（`R1`–`R7`）、Follow-up（`F1`–`F20`）以及 PR-0 用户拍板修订项逐一映射到正式规格不变量、归属 PR 与验证方式，确保后续每个 PR 无遗漏闭环。

### 6.1 M1 Required 发现追溯（`R1`–`R7`）

| 编号 | 历史发现摘要 | 对应正式不变量 / 规格章节 | 归属 PR | 验证与验收方式 |
|---|---|---|---|---|
| **`R1`（`R1-a`）** | SQLite 事务取消/失败时 `ROLLBACK` 严禁复用已取消 `ctx`，失败须经 `driver.ErrBadConn` 丢弃坏连接 | [desktop.md §4.2](desktop.md#42-连接事务清理回滚与-eventbus-纪律) | `PR-1a` | 中途取消写入事务注入测试：校验消息/事件/检查点零泄漏且下一正常写事务立即成功 |
| **`R1`（`R1-b`）** | 同步 HTTP 继承 `runCtx` 且插件仅可缩短预算；`Call()` 用 `TryLock()` 防并发/重入；`kv.set`/`commitBatch` 写入点复验 `(runCtx, runGen)` 并分别独立验证过期拒写 | [§3.1](#31-纯-go-解释器与单实例互斥防重入)、[§3.2](#32-统一任务上下文rungen-代次与可证伪超时语义) | `PR-3a`、`PR-3b` | 覆盖 CPU 死循环、异步 `fetch`、阻塞同步 HTTP 超时/主动取消、并发重入拒返及非中断场景下 `kv.set`（含 `toString` 漂移）与 `commitBatch` 独立过期拒写测试 |
| **`R2`（`R2-a`）** | 五元组精确凭据绑定（含精确路径、双流路径与已核验 `repo_id` 派生路径）；宿主统一受控解压（`DisableCompression: true`、压缩与解压双阶段硬上限含多成员 gzip 边界、检查全部 `Content-Encoding` 头拒未知/堆叠、`statusText` 脱敏） | [§4.3](#43-r2-a-宿主统一受控解压与双阶段硬字节上限r2-a--f20)、[§4.4](#44-五元组凭据注入与全出口统一脱敏r2--r2-b) | `PR-3a` | 单测覆盖合法元数据/双流/已核验 `repo_id` 注入与跨仓/相似前缀/未核验 `repo_id`/任一维失配拒注；`gzip`/`deflate` 解压后脱敏与 `statusText` 脱敏；多成员 gzip 炸弹返 `ErrResponseTooLarge`、多头/堆叠/`br` 返 `ErrUnsupportedEncoding` 且断言响应零暴露 JS、无后续请求、按可能已发送处理 |
| **`R2`（`R2-b`）** | JS 内部非可逆 SHA-256 探针验密（防外层返回值脱敏掩盖入站泄漏）、SQLite 重读非空回执脱敏、无网络独立出口脱敏（含原文/混合 `%XX`/`%25XX`/Base64） | [§4.4](#44-五元组凭据注入与全出口统一脱敏r2--r2-b) | `PR-3a`、`PR-3b` | 宿主随机假密钥 + JS SHA-256 入站探针 + 无网络独立出口脱敏测试（覆盖日志、KV、消息、检查点、非空 SQLite 回执、同步/异步错误） |
| **`R3`** | IP 级 SSRF 与分层重定向精确哨兵断言（`ErrSSRFBlocked` / `ErrDomainDenied` / `ErrRedirectBlocked`）、前置被拒目标零到达计数，以及合规条件请求 `304 Not Modified` 放行 | [§4.1](#41-dialcontext-ip-级-ssrf-防护受控代理与-tun-fake-ip-策略r3--m6-1d)、[§4.2](#42-分层重定向策略区分实际重定向与-304-not-modified) | `PR-3a` | 直连/DNS 重绑定（loopback/私网/metadata/CGNAT）、未声明域名、允许域名 302 跳至内网/未声明域名与带凭据 `301`/`302`/`307`/`308` 精确哨兵断言 + 被拒目标命中计数 `== 0`；带 `If-None-Match` 条件请求返回 `304` 放行且不跟随 `Location` |
| **`R4`** | GitHub 形态探针直连真实 SQLite `CommitSourceBatch`（快照变化、中途故障回滚、重放与旧 revision 冲突拒绝） | [§2.3](#23-宿主注入-api-签名方向)、[§5.2](#52-三大真实插件契约映射矩阵防-m6-返工硬约束) | `PR-3b` | 真实 SQLite 集成测试：首轮故障回滚（0 行 0 事件）→ 重放成功 → 快照增量去重 → 旧 `expectedRevision` 返冲突 |
| **`R5`（`R5-a`）** | `target_configs` tombstone 软删 + 不可复用 `instance_id` + 事务内严格单调递增 `config_revision`（防删除同名重建改投新目的地） | [desktop.md §4.5](desktop.md#45-交付目标绑定与单调发送事实r5-a--r5-b) | `PR-1b`、`PR-3b` | 单测覆盖复用/回退 `config_revision` 拒返冲突、向已软删目标建单返 `not_found`、删除并同名重建生成新 `instance_id` 且旧交付零命中新目的地 |
| **`R5`（`R5-b`）** | 持久化单调「可能已发送」事实 `send_attempted`，统一 `DeliveryAbandon`/租约过期/发送前配置失配/重启恢复的重试资格（曾可能发出的交付在配置变更/缺失时一律结算 `unknown`） | [desktop.md §4.5](desktop.md#45-交付目标绑定与单调发送事实r5-a--r5-b)、[§5.1](#51-source-调度与-target-runner-宿主托管) | `PR-1b`、`PR-3b` | 状态机全矩阵测试：`!send_attempted` 发送前配置失配结算 `failed`；**在原目标配置失配、变更或删除的前提下**，`send_attempted == true` 时无论处于跨重试发送前配置失配（首次发包超时退回 `pending` 后配置变更/软删，二次发送前零出站结算 `unknown`）、发送中失配、租约过期还是重启恢复均结算 `unknown` 且目标 B 零命中；当原目标配置仍匹配时，继续按统一重试矩阵执行（如 `delivery_id` 未达重试上限时租约过期退回 `pending`） |
| **`R6`** | 写事务内先执行人工分拣保护再执行 `triage_revision` CAS；外部 MCP 强制 `actor="agent"` 且排除 `override_human`；严格区分 `preserve`/`clear`/`set` 三态补丁 | [desktop.md §4.4](desktop.md#44-实体分拣联动矩阵防绕过人工保护与三态字段补丁r6--阶段-b)、[desktop.md §5.3](desktop.md#53-外部-mcp-工具白名单与资源-uri-白名单) | `PR-1a`、`PR-2b`、`PR-4a` | 领域单测 + 真实 TS MCP Client 互操作测试 + UI 冲突覆盖二次 CAS 测试 |
| **`R7`** | 干净最终 Head 构建产物溯源（`go version -m` 确认 `CGO_ENABLED=0`、`vcs.revision == Head`、`vcs.modified == false`）与原始可追溯验证日志留存 | [desktop.md §7.1](desktop.md#71-m1-多口径实测资源基线与阈值分级) | `PR-2a`、`PR-5` | 构建后核验 `go version -m` 字段并归档原始 `go test`、`mygo vet` 与 `footprint` 输出 |

### 6.2 M1 Follow-up 发现追溯（`F1`–`F20`）

| 编号 | Follow-up 摘要 | 对应正式不变量 / 规格章节 | 归属 PR | 验证与验收方式 |
|---|---|---|---|---|
| **`F1`** | 跨屏选区证据须覆盖真正跨视口滚动拖选、精确文本比较及后台刷新后完整选区比较 | [desktop.md §6.3](desktop.md#63-不可破坏的人机协作与输入交互不变量) | `PR-4a`、`PR-5` | UI 测试执行真实跨视口滚动拖选与精确文本/选区范围断言（刷新前后逐字节一致） |
| **`F2`** | 区分 `ui.Tester` 测试剪贴板与 macOS 系统剪贴板，M4/M5 完成实机系统剪贴板与真实中文 IME 点验 | [desktop.md §6.3](desktop.md#63-不可破坏的人机协作与输入交互不变量) | `PR-4a`、`PR-5` | `PR-4a` 测试注释明确口径；`PR-5` 实机验收记录中文 IME 选词上屏与跨应用 `Cmd+C/V` 点验结果 |
| **`F3`** | 无损标签视觉辨识度（防 `\n` 替为 `↵` 与字面 `↵` 混淆、首尾空格不可见），提供精确原值查看/编辑并验证超长单标签与 `900px` 编辑态 | [desktop.md §6.3](desktop.md#63-不可破坏的人机协作与输入交互不变量) | `PR-4a` | UI 测试覆盖含 `\n`、`↵`、首尾空格、逗号、超长标签的原值无损展示/编辑及 `900px` 布局无溢出 |
| **`F4`** | 长文末尾分拣操作可达性（提供快捷聚焦或可持续访问的分拣入口） | [desktop.md §6.3](desktop.md#63-不可破坏的人机协作与输入交互不变量) | `PR-4a` | UI 验证长文滚动顶部即可通过固定操作栏或快捷键直达分拣操作 |
| **`F5`** | XML 性能计时口径与完整探针耗时区分，并对解析条目数、末尾条目与摘要哈希加显式断言 | [§5.2](#52-三大真实插件契约映射矩阵防-m6-返工硬约束) | `PR-3a` / M6 RSS | 基准测试单独记录纯 XML 解析毫秒数并校验完整条目计数、末尾条目字段与 SHA-256 摘要 |
| **`F6`** | goroutine/资源回收断言须记录多轮运行后稳定趋势，不将宽容余量表述为严格零泄漏 | [§3.2](#32-统一任务上下文rungen-代次与可证伪超时语义)、[desktop.md §7.1](desktop.md#71-m1-多口径实测资源基线与阈值分级) | `PR-3a`、`PR-5` | 多轮（≥3 个采样段）超时/压测循环，记录各轮基线并断言无单调递增泄漏 |
| **`F7`** | TS 与 Desktop 数据库不双向共写（用户拍板破坏性独立新 Schema，无旧 TS `v1` 导入） | [desktop.md §1.2](desktop.md#12-能力与行为对照表零假功能红线)、[desktop.md §4.1](desktop.md#41-破坏性独立-desktop-schemav5与有序迁移校验) | `PR-0`、`PR-1a`、`PR-2a` | 数据目录物理隔离校验，确认 Desktop 不读写旧 TS 数据库路径 |
| **`F8`** | 租约过期状态机完整覆盖 `delivery_id` 按剩余尝试退回 `pending` vs `unknown`，以及 `delivery_report` 已接受终态的相同载荷重试与冲突载荷分支 | [desktop.md §4.3](desktop.md#43-规范化-json-深度等价比较归属纠偏)、[desktop.md §4.5](desktop.md#45-交付目标绑定与单调发送事实r5-a--r5-b) | `PR-1b` | 单元测试全分支覆盖（含大整数精度 `9007199254740992` vs `9007199254740993` 冲突校验） |
| **`F9`** | Outbox 提交后广播须同时满足：释放写互斥锁后执行 + 无论同步或异步均在实际执行各监听器的 goroutine 内做逐监听器独立 `recover()` 异常隔离 | [desktop.md §4.2](desktop.md#42-连接事务清理回滚与-eventbus-纪律) | `PR-1b` | 测试注册同步重入写事务与 panic 的监听器（含同步与异步派发路径），确认无死锁、不崩溃进程、不影响已提交结果且其余监听器正常收到事件 |
| **`F10`** | 回滚及故障恢复测试断言严禁忽略数据库查询错误 | [desktop.md §4.2](desktop.md#42-连接事务清理回滚与-eventbus-纪律) | `PR-1a`、`PR-1b`、`PR-3b` | 全部存储与回滚测试显式检查每次查询/扫描 `err == nil` |
| **`F11`** | `message_get` 须按 ID 直接查询，保持不退化 | [desktop.md §5.3](desktop.md#53-外部-mcp-工具白名单与资源-uri-白名单) | `PR-1a`、`PR-2b` | 存储与 MCP 测试验证 `message_get` 直接主键检索及不存在返 `not_found` |
| **`F12`** | MCP Bearer Token 完整生命周期（默认关闭、显式开启、高熵独立令牌、撤销/轮换即断旧 SSE 会话与旧 `Mcp-Session-Id` 返 `401`、明确允许的浏览器 Origin 策略） | [desktop.md §5.2](desktop.md#52-默认关闭与传输层安全护栏) | `PR-2b`、`PR-4c` | 集成测试验证默认未监听端口、开启后旧 Token/旧会话在轮换或关闭后即刻断 SSE 并返 `401`、合法/非法 `Origin` 全矩阵 |
| **`F13`** | `events` 支持安全受控连续前缀清理并通过同事务原子更新的持久化高水位表（`resource_watermarks`）按资源归属提供单调 `latest_seq`（`postperch://events` 随全部事件推进、`postperch://inbox` 随全部 `IsInboxEvent` 推进；严禁 `COUNT(*)` 及易受删行回退的裸 `MAX(seq)`）；资源通知统一消费提交后 EventBus | [desktop.md §4.1](desktop.md#41-破坏性独立-desktop-schemav5与有序迁移校验)、[desktop.md §5.3](desktop.md#53-外部-mcp-工具白名单与资源-uri-白名单) | `PR-1a`、`PR-2b`、`PR-C1` | 跳号及受控清理删行场景下验证 `latest_seq` 仍严格单调不回退；验证纯交付事件仅推进全局 `postperch://events` 水位、消息/实体事件同时推进两者；分别经 UI、插件、MCP 写入验证均触发 `resources/updated` 推送 |
| **`F14`** | 压测断言不得忽略 SQLite 读写错误，且需多轮采样观察趋势而非单轮前后两点 | [desktop.md §7.1](desktop.md#71-m1-多口径实测资源基线与阈值分级) | `PR-5` | M5 压测脚本零忽略错误，记录多轮堆内存、goroutine 与耗时采样序列 |
| **`F15`** | 冷启动口径需区分窗口就绪（`OnReadyToShow`）与首次可交互 | [desktop.md §7.1](desktop.md#71-m1-多口径实测资源基线与阈值分级) | `PR-2a`、`PR-5` | 日志分别打点 `core_ready`、`window_ready` 与首屏列表渲染完成的 `first_interactive` |
| **`F16`** | 双栈过渡期保持旧 TS 基线零破坏；`PR-C4` 退场后切换为纯 Go + 独立 `testdata/ts-interop` 双洁净门禁 | [desktop.md §2.1](desktop.md#21-目录布局与工具链隔离规范) | `PR-0`–`PR-C4` | 过渡期全绿，现由 `.github/workflows/desktop-ci.yml` 的 `desktop-go-pure` 与 `desktop-mcp-ts-interop` 双 job 持续把关 |
| **`F17`** | 插件网络错误诊断收集容器须限制容量或仅限测试观察接口，防止长期运行内存累积 | [§2.3](#23-宿主注入-api-签名方向) | `PR-3a`、`PR-3b` | 诊断日志与网络错误记录采用固定容量环形缓冲并在长跑测试中校验内存有界 |
| **`F18`** | 并发测试协程不得在子 goroutine 直接 `t.Fatalf()` 导致主协程通道永久挂起，须经结果通道回传错误并在主协程带超时断言 | 工程测试规范（全 Desktop Go 测试） | `PR-1a`–`PR-5` | 并发单测/压测统一经带缓冲 `errCh` + `select` 超时在主测试协程断言 |
| **`F19`** | 测试与插件载荷字段名须统一（如 `delivery_id` 而非 `deliveryId`）并在本地 fixture 校验实际收到的幂等 ID | [§2.2](#22-jsts-生命周期-hooks) | `PR-3b`、`PR-5` | Canary Target 插件与本地 mock 接收端严格断言 `delivery_id` 蛇形字段一致 |
| **`F20`** | 压缩响应编码解析须检查全部 `Header.Values("Content-Encoding")` 多个同名头，统一拒绝堆叠/未知编码 | [§4.3](#43-r2-a-宿主统一受控解压与双阶段硬字节上限r2-a--f20) | `PR-3a` | 单测构造多条同名 `Content-Encoding` 头（如 `gzip` + `gzip`、`gzip` + `br`）验证均返 `ErrUnsupportedEncoding` |

### 6.3 PR-0 规格修订项追溯

| 修订项 | 修订内容 | 对应章节 | 归属 PR |
|---|---|---|---|
| **破坏性独立 Schema** | 取消旧 TS `v1` SQLite 导入与双向共写，从头建立干净 Desktop Schema 并校验 `PRAGMA user_version` | [desktop.md §1.2](desktop.md#12-能力与行为对照表零假功能红线)、[desktop.md §4.1](desktop.md#41-破坏性独立-desktop-schemav5与有序迁移校验) | `PR-1a` |
| **JSON 等价比较归属纠偏** | 明确 `message_create` 按 `(source_id, external_id)` 直接去重不比内容；高精度规范化 JSON 等价比较归属 `delivery_report` 重复/冲突校验与空写幂等 | [desktop.md §4.3](desktop.md#43-规范化-json-深度等价比较归属纠偏) | `PR-1a`、`PR-1b` |
| **登录自启保留在第一期底座** | 纳入第一期底座范围，不再延后至 M6+ | [desktop.md §3.3](desktop.md#33-登录自启休眠唤醒与后台保活)、[desktop.md §8](desktop.md#8-已批准的总分期路线3-批-11-个-pr) | `PR-2a`、`PR-4c` |
| **版本单一权威来源派生** | 桌面版本按 SemVer（`0.0.1-dev.0`）派生注入（`-ldflags` 注入 `buildinfo.ProductVersion`/`buildinfo.CommitSHA`，`mygo.json` 不写 `version` 字段，禁硬编码 `0.1.0`）；现已彻底统一为 `apps/desktop/VERSION` 单一权威版本源 | [desktop.md §2.2](desktop.md#22-桌面端自有版本源与派生注入) | `PR-2a`、`PR-5`、`PR-A1`、`PR-C4` |
| **编译期凭据隔离** | 编译期 build tag 隔离生产与非生产构建，生产彻底拒绝/忽略 `POSTPERCH_DEV_SECRETS_FILE`，非生产禁静默降级且拒符号链接与宽松权限 | [desktop.md §3.4](desktop.md#34-开发态与生产态凭据隔离规范) | `PR-2a` |
| **Canary 严格外置** | Canary 置于 `apps/desktop/testdata/canary/`，绝不内嵌生产 `.app` 默认插件列表，M5 走真实导入审查流程验收 | [§5.3](#53-canary-插件隔离策略) | `PR-3b`、`PR-5` |
