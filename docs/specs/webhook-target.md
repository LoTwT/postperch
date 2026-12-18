# Webhook / ntfy 外发目标插件规格（Desktop 官方 `postperch.webhook-target`）

本文档定义 PostPerch Desktop 官方 Target 插件 **`postperch.webhook-target v1.0.0`** 的分发边界、权限契约、配置项、双格式载荷（`envelope` / `ntfy`）、历史快照外发语义、自定义请求头清洗、无副作用 `HEAD` 探测及投递决策矩阵。

---

## 1. 分发边界、零预装与运行时约束

- **源码与嵌入**：单文件 TypeScript 源码位于 `apps/desktop/plugins/official/webhook-target/webhook-target.ts`，经 `//go:embed` 注册至 `apps/desktop/plugins/official/catalog.go`（ID `postperch.webhook-target`、名称 `通用 Webhook / ntfy 外发目标`、版本 **`1.0.0`**、角色 `target`）。
- **零预装、零特权**：全新启动时已安装插件数恒为 `0`；用户经「插件管理 → 官方插件目录 → 审查并导入」落盘后，与本地插件一致走 `PreviewArtifact` 零代码执行静态预审、静态权限弹窗（含实时派生目标预览、宿主「目标重试与幂等策略」与可选凭据「可选」标识）与双哈希绑定显式授权。安装任一 Target 插件后，左侧导航「交付记录」与收件箱详情底部「外发」条自动按条件显现。
- **`moejs@v0.2.0-alpha.3` 约束**：纯 type-stripping 单文件 TypeScript（0 模块导入、无 Node 内置依赖），使用纯 JS UTF-8 码点级字节计数与安全截断、纯 JS RFC 2047 UTF-8 Base64 编码，通过 `host.crypto.hasHmacSecret` / `host.crypto.hmacSha256` 与 `host.http.request` 与 Go 宿主交互。

---

## 2. Manifest 权限、运行预算与可选凭据

- **导出入口**：`["deliver", "testConnection"]`。
- **运行预算（`limits`）**：`run_timeout_ms: 12000`（12 秒，严格低于默认 `lease_ttl * 0.5` 与宿主 60 秒上限）、`max_response_bytes: 1048576`（1 MiB）。
- **网络权限（`permissions.network`）**：
  - `derive_hosts_from_config: ["webhook_url"]`（动态域名严格派生自用户授权的 `webhook_url`）；
  - `allow_public_redirects: false`（Target 角色强制禁止 `3xx` 重定向）；
  - `allow_loopback_config: false`（严禁内网、本机回环与元数据地址）。
- **凭据权限与五元组绑定（均显式声明可选，可留空）**：
  - `permissions.secrets: ["auth_secret", "hmac_secret"]`；
  - `permissions.optional_secrets: ["auth_secret", "hmac_secret"]`（通用显式可选凭据声明，由 Manifest 校验确保均已声明于 `permissions.secrets`、无空串且去重）；
  - `permissions.auth_bindings`：单条派生五元组 `{ secret_ref: "auth_secret", optional: true, from_config_key: "webhook_url", methods: ["POST", "HEAD"], header_name: "Authorization", header_template: "Bearer {{secret}}" }`——配置 `auth_secret` 时由 Go 宿主在匹配目标的 `POST`/`HEAD` 请求自动注入 `Authorization: Bearer <secret>`，留空则跳过注入；
  - `permissions.crypto_hmac_secrets: ["hmac_secret"]`——发送前通过只读宿主 API **`host.crypto.hasHmacSecret("hmac_secret")`** 检查是否已配置有效密钥；缺失或空字符串返回 `false`（跳过签名），存在则返回 `true` 并调用 `host.crypto.hmacSha256("hmac_secret", bodyStr)`；**Keychain 锁定或底层存储故障时强制抛错阻断发送，绝不静默降级为无签名发送**；
  - 插件详情与安装审查弹窗依据 Manifest 显式声明（`optional_secrets` 与 `auth_bindings[].optional`）对 `auth_secret` 与 `hmac_secret` 槽位显示「可选」标识，提示用户两者均可按需留空。

---

## 3. 配置 Schema（`config_schema`）

> **重要约定**：插件 `config_schema` **绝不**声明重复的 `idempotency` 字段，唯一复用宿主 `target_configs.idempotency`（`delivery_id` / `unknown`）与 `max_attempts` 及插件管理页「目标重试与幂等策略」UI。

| `x-order` | 字段 | 类型 | 必填 | 默认值 | 说明 |
|---:|---|---|---|---|---|
| 1 | `webhook_url` | `string` (`uri`) | 是 | - | 公网 `http://` 或 `https://` 端点（用于派生允许域名与五元组凭据绑定；不允许首尾空白与控制字符） |
| 2 | `format` | `string` (`enum`) | 否 | `"envelope"` | 枚举 `["envelope", "ntfy"]`（`x-enum-labels`：`标准 JSON 信封 (envelope)` / `ntfy 文本推送 (ntfy)`） |
| 3 | `ntfy_priority` | `string` (`enum`) | 否 | `"default"` | 枚举 `["default", "min", "low", "high", "urgent"]`（中文 `x-enum-labels`）；仅 `format == "ntfy"` 时生效，`"default"` 不附加 `Priority` 头 |
| 4 | `custom_headers` | `string[]` | 否 | 未声明（省略时按 `[]` 处理） | 最多 `20` 条，每行 `Key: Value`（复用多行 `TextArea`）；**严禁在 `custom_headers` 中存放任何凭据或 Token**（敏感凭据必须写入 `auth_secret` / `hmac_secret` 槽位以享受五元组限定与全出口脱敏） |

### 3.1 `custom_headers` 校验、清洗与屏蔽规则

在 `deliver` 与 `testConnection` 发起任何网络请求之前统一执行以下校验：

1. **格式与条数**：必须为长度 `<= 20` 的字符串数组；忽略纯空白行；非空行必须包含 `:` 分隔符；
2. **控制字符拦截与清洗**：行内含 `\r`、`\n` 或 `\x00`（防 CRLF / NUL 头注入）直接拒绝；头值内其余 ASCII 控制字符（`0x01..0x1f`、`0x7f`）替换为空格并去除首尾空白（单值上限 `2048` UTF-8 字节）；
3. **HTTP Token 校验与去重**：头名须满足 RFC 9110 `tchar`（`^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$`，长度 `<= 128`）；同名头按大小写无关去重（保留最后一条有效定义）；
4. **严格屏蔽保留头（大小写无关，命中即拒绝发送）**：
   - 通用保留头：`authorization`、`proxy-authorization`、`host`、`content-length`、`content-type`、`x-postperch-delivery-id`、`x-postperch-signature-256`；
   - `ntfy` 模式额外屏蔽协议头与别名头：`title`、`tags`、`click`、`priority`、`x-title`、`x-tags`、`x-click`、`x-priority`、`t`、`ta`、`p`。

---

## 4. 双格式载荷、统一签名与历史快照语义

### 4.1 历史快照正文 vs 实体实时摘要/标签语义

PostPerch Desktop 详情页支持查看并向目标外发某事项实体的**历史观测快照**（例如 `obs #1` 而非最新 `head`）：

- 投递消息中的 `id`、`source_id`、`external_id`、`kind`、`title`、`content`、`content_type`、`received_at`、`occurred_at`、`original_url` 严格对应所选**历史快照消息（不可变）**；
- `summary` 与 `labels` 对应所属事项实体的**当前实时分拣投影**（人工或 Agent 最新维护的摘要与标签）。

### 4.2 `envelope` 格式（默认）

- `Content-Type: application/json; charset=utf-8`
- 请求体为 UTF-8 JSON 对象（`schema: "postperch.delivery.v1"`）：

```json
{
  "schema": "postperch.delivery.v1",
  "delivery": {
    "id": "<delivery.delivery_id>",
    "message_id": "<delivery.message_id>",
    "target_id": "<delivery.target_id>",
    "request_id": "<delivery.request_id>",
    "attempt_count": 1,
    "max_attempts": 3
  },
  "message": {
    "id": "<message.id>",
    "source_id": "<message.source_id>",
    "external_id": "<message.external_id>",
    "kind": "<message.kind>",
    "title": "<message.title>",
    "content": "<message.content>",
    "content_type": "<message.content_type>",
    "received_at": "<message.received_at>",
    "occurred_at": "<string | null>",
    "original_url": "<string | null>",
    "labels": ["<string>"],
    "summary": "<string | null>"
  }
}
```

### 4.3 `ntfy` 格式

- `Content-Type: text/plain; charset=utf-8`
- **正文**：优先取 `message.content`（为空时依次回退 `summary` / `title`），按 **`4000` UTF-8 字节**执行码点边界安全截断（超长附加 `...`，绝不劈裂中文或 emoji 多字节 UTF-8 序列）；
- **`Title` 头**：清洗控制字符（`\r\n\t` 转空格，移除其余 `0x00..0x1f`/`0x7f`）并按 **`256` UTF-8 字节**安全截断；纯可打印 ASCII（且不含 `=?`）直出，非 ASCII 按 **RFC 2047 UTF-8 Base64**（`=?UTF-8?B?...?=`，每段载荷 `<= 45` UTF-8 字节以遵守单编码词 `<= 75` 字符限制）分段编码；
- **`Tags` 头**：取 `message.labels`，逐项移除控制字符与逗号 `,`、去重并按单个 `<= 64B` / 最多 20 项 / 总长 `<= 512B` 逗号拼接，空结果省略该头；含非 ASCII 或 `=?` 时按 RFC 2047 UTF-8 Base64 安全编码；
- **`Click` 头**：仅当 `message.original_url` 严格为无控制字符、无空白、无 userinfo（`@`）、长度 `<= 2048B` 且具备合法非空主机（域名/IPv4/方括号 IPv6）与可选有效端口（纯数字 `1..65535`）的 `http://` 或 `https://` URL 时附加，否则省略；URL 含非 ASCII 字符时对非 ASCII 字节做百分号编码确保请求头纯可打印 ASCII；
- **`Priority` 头**：仅当 `ntfy_priority != "default"` 时附加（`min` / `low` / `high` / `urgent`）。

### 4.4 统一幂等头、HMAC 签名与 512B 脱敏回执

- **幂等头**：两种格式均携带 `X-PostPerch-Delivery-Id: <delivery.delivery_id>`；
- **统一原始字节 HMAC 签名**：当 `host.crypto.hasHmacSecret("hmac_secret")` 返回 `true` 时，对**最终发送的原始 UTF-8 正文字节**（`envelope` 为序列化 JSON 字符串，`ntfy` 为截断后的最终纯文本正文）计算 `host.crypto.hmacSha256("hmac_secret", bodyStr)` 并附加 `X-PostPerch-Signature-256: sha256=<hex>`；
- **512B UTF-8 安全脱敏回执**：上游返回 `2xx` 时，响应体已先经宿主 `NetworkGuard` 完成全出口密钥脱敏（包含 `auth_secret` 与 `hmac_secret` 及其编码变体），再由插件按与 Go `encoding/json` 一致的转义字节成本（含 `U+2028`、`U+2029`、`<`、`>`、`&` 及控制字符的 `\uXXXX` 6 字节转义膨胀）构造结构化回执 `{ status, format, delivery_id, body_preview? }` 并按 Unicode 码点边界截断，严格保证最终落库 `deliveries.receipt_json` `<= 512` UTF-8 字节且零劈裂多字节字符，落库前再经 `TargetRunner` 二次脱敏。

---

## 5. 无副作用只读 `testConnection`（`HEAD`）

1. 先完整执行 `webhook_url`、`format`、`ntfy_priority` 与 `custom_headers` 校验，并调用 `host.crypto.hasHmacSecret("hmac_secret")` 提前暴露锁定/损坏的 Keychain（任一无效直接 `throw Error`，0 出站请求）；
2. 仅发送只读 **`HEAD`** 请求（**绝不发 `POST`**；若已配置 `auth_secret`，宿主五元组自动注入 `Authorization: Bearer ...`；网络/SSRF/重定向错误中文化包装）；
3. 响应判定（与宿主 `Manager` / UI 报错机制严格对齐）：
   - **`2xx`** → 返回 `{ ok: true, status, note: "端点可达（HEAD 成功）" }`；
   - **`405`** → 返回 `{ ok: true, status, note: "端点可达（上游不支持 HEAD，未验证 POST 投递能力）" }`；
   - **`401` / `403` / 其他 `4xx` / `5xx` / 任意网络或守卫异常** → 明确 **`throw Error`**，确保 Manager 与插件管理 UI 展示连接测试失败。

---

## 6. 投递结果决策矩阵（与宿主 `TargetRunner` 严格对齐）

| 上游结果 / 网络阶段 | `target_idempotency == "unknown"` | `target_idempotency == "delivery_id"`（可重试） | 说明 |
|---|---|---|---|
| `2xx` | `delivered` | `delivered` | 返回脱敏且 `<= 512B` UTF-8 结构化回执 |
| 配置/自定义头无效（发送前） | `failed` | `failed` | `invalid_config`，0 出站请求 |
| Keychain / 密钥后端异常 | 抛错阻断 | 抛错阻断 | 0 出站请求，绝不降级跳过签名 |
| 普通 `4xx`（非 `408`/`429`） | `failed` | `failed` | 客户端/鉴权/端点永久错误 |
| `408` / `429` / `5xx` | `unknown` | `abandon`（带解析的 `retry_after_ms`） | 支持秒数与 HTTP-date `Retry-After` 解析并夹紧至 `[100ms, 300s]` |
| 发送前 `dns` / `connect_refused`（`!may_have_sent`） | `failed` | `abandon` | 确定未到达上游；幂等目标可重试 |
| 发送前 `ssrf_blocked` / `domain_denied` / `tls_error` / `!may_have_sent` 的 `redirect_blocked` | `failed` | `failed` | 确定未发送应用层请求 |
| 超时 / 连接中断 / 未知网络异常 | `unknown` | `abandon` | 可能已送达；非幂等目标绝不自动重试 |
| `response_too_large` / `unsupported_encoding` | `unknown` | `unknown` | 上游已收包但回包被宿主阻断（0 字节暴露 JS） |
| 已发 `POST` 后收到禁止跳转（含带 `If-None-Match` 收到 `304`，`redirect_blocked` 且 `may_have_sent == true`） | `unknown` | `unknown` | `POST` 已到达第一跳上游（`304` 仅对 `GET`/`HEAD` 放行，绝不跟随 `Location`，重定向目标实收 0 请求），宿主与插件统一按 `unknown` 结算 |
| 在途期间修改 `webhook_url` 或删除 Target | 按 `R5-a`/`R5-b` 结算 | 按 `R5-a`/`R5-b` 结算 | 宿主保证旧交付绝不改投新目标（`destBHits == 0`） |
