# RSS / Atom 订阅来源插件规格（Desktop 官方 `postperch.rss-source`）

本文档定义 PostPerch Desktop 官方 Source 插件 **`postperch.rss-source v1.0.0`** 的分发边界、权限与重定向安全边界、配置项、多编码转码与线性无回溯 XML 解析、实体键命名空间、首次截断抑制基线、终批原子发布 ETag、内容更新提醒语义及卸载恢复边界。

---

## 1. 分发边界、零预装与运行时约束

- **源码与嵌入**：单文件 TypeScript 源码位于 `apps/desktop/plugins/official/rss-source/rss-source.ts`，经 `//go:embed` 注册至 `apps/desktop/plugins/official/catalog.go`（ID `postperch.rss-source`、名称 `RSS / Atom 订阅来源`、版本 **`1.0.0`**、角色 `source`）。
- **零预装、零特权**：全新启动时已安装插件数恒为 `0`；用户经「插件管理 → 官方插件目录 → 审查并导入」落盘后，与本地单文件插件完全一致走 `PreviewArtifact` 零代码执行静态预审、静态权限弹窗（含由 `feed_url` 实时派生的允许主机预览）与双哈希绑定显式授权。
- **`moejs@v0.2.0-alpha.3` 约束**：纯 type-stripping 单文件 TypeScript（0 模块导入、无外部 npm 或 Node 依赖），直接复用宿主原生 **`host.http.request({ asBytes: true })`**、**`host.text.decode`**、**`host.crypto.sha256`**、**`host.entities.lookup`** 与 **`host.commitBatch`**（不手写纯 JS SHA-256）。

---

## 2. Manifest 权限、运行预算与重定向边界

- **导出入口**：`["sync", "testConnection"]`。
- **运行预算（`limits`）**：`run_timeout_ms: 20000`（20 秒）、`max_response_bytes: 4194304`（4 MiB，严格受宿主 `R2-a` 双阶段压缩与解压上限约束）。
- **零凭据权限**：`secrets`、`optional_secrets`、`auth_bindings`、`crypto_hmac_secrets` 均为空。
- **网络权限（`permissions.network`，零扩张现行安全模型）**：
  - `derive_hosts_from_config: ["feed_url"]`（动态允许主机严格派生自用户授权的 `feed_url`）；
  - `allow_public_redirects: true`；
  - `allow_loopback_config: false`（严禁回环、私网与云元数据地址，由宿主安装审批与 `NetworkGuard` IP 级 SSRF 防护双重拦截）。
- **同授权主机重定向边界（对齐 `docs/specs/moejs-plugins.md §4.2`）**：
  - 仅允许**同一派生主机内**有限跳重定向（如 `http://example.com/feed → https://example.com/atom.xml` 或同域路径迁移，默认上限 3 跳），且每跳均复验域名与 IP 级 SSRF；
  - 遇到跨主机跳转（如 `example.com → www.example.com` 或跳往第三方域名）时，由宿主 `NetworkGuard` 抛出 `domain_denied` 拦截（目标主机收到 `0` 请求）；插件捕获后返回清晰可操作错误，明确告知被拒目标主机并提示用户将配置项 `feed_url` 更新为最终规范主机 URL 后重新授权。

---

## 3. 配置 Schema（`config_schema`）

| `x-order` | 字段 | 类型 | 必填 | 默认值 | 范围与说明 |
|---:|---|---|---|---|---|
| 1 | `feed_url` | `string` (`uri`) | 是 | - | 公网 `http://` 或 `https://` RSS 2.0 / Atom 1.0 订阅地址（用于派生允许主机；不允许控制字符、空白或 userinfo） |
| 2 | `max_initial_items` | `integer` | 否 | `20` | 范围 `1..100`；首次建立基线时按最新优先最多导入的条目数，超出条数记入首次抑制基线，后续轮询不再补发 |
| 3 | `initial_lookback_hours` | `integer` | 否 | `168` | 范围 `0..8760`（默认 7 天）；首次扫描仅导入窗口内发布条目（无有效时间戳条目不因时间窗口被过滤，仅受 `max_initial_items` 约束）；`0` 表示不按时间截断、仅按条数截断 |
| 4 | `notify_on_content_updates` | `boolean` | 否 | `false` | 向前生效开关：关闭期间已跟踪条目内容变更仅静默更新 `observed_hash`（0 新消息、0 水位推进）；开启后仅对后续新发生的变更发出 `update` 观测，绝不集中重放关闭期间的历史变更 |

---

## 4. 编码转码、线性无回溯 XML 解析与预算保护

### 4.1 原始字节抓取与多编码转码

- 请求携带 `Accept: application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.8`、`User-Agent: PostPerch-RSS-Source/1.0.0` 及条件头（`If-None-Match` / `If-Modified-Since`，仅在 `sync` 且已建立基线且 `feed_hash` 未变时附带），并通过 `asBytes: true` 获取原始 `Uint8Array`。
- 字符集优先级（遵循 RFC 7303）：
  1. 字节序标记 BOM（UTF-8 `EF BB BF`、UTF-16BE `FE FF`、UTF-16LE `FF FE`）；
  2. HTTP `Content-Type` 响应头中的 `charset` 参数；
  3. 原始字节前 512 字节内线性嗅探的 XML 声明 `<?xml ... encoding="..."?>`；
  4. 默认回退 `utf-8`。
- 统一调用宿主 **`host.text.decode(rawBytes, charset)`** 完成安全转码（完整覆盖 UTF-8、GBK、GB18030、Shift_JIS、ISO-8859-1 等编码，并剥离前导 BOM）。当上游 `Content-Type` 声明非法/不支持的 charset 名称时，按候选编码顺序回退至 XML 声明或 `utf-8` 容错解码。

### 4.2 线性无回溯 XML 解析器与安全预算

- 采用单遍 `O(N)` 字符扫描解析器（禁止易灾难性回溯的复杂正则）：
  - **支持格式**：
    - **RSS 2.0**（`<rss>/<channel>/<item>`）：`<guid>`（含 `isPermaLink`）、`<link>`、`<title>`（纯文本中的 `<` / `>` 不被误当作 HTML 剥离）、`<description>`、`<content:encoded>`、`<pubDate>`（含带冒号时区偏移如 `+08:00`）、`<dc:date>`、`<category>`、`<author>` / `<dc:creator>`，完整支持元素级 `xml:base` 相对 URL 解析；
    - **Atom 1.0**（`<feed>/<entry>`）：`<id>`、`<link rel="alternate" href="...">`（缺省 `rel` 按 `alternate` 处理，相对链接严格按最终响应 URL 及元素级 `xml:base` 依 RFC 3986 解析，覆盖 `<feed>`/`<entry>`/`<link>`/`<content>`/`<summary>`/`<title>` 与嵌套 XHTML 元素）、`<title>`、`<summary>`、`<content>`（支持 `text` / `html` / `xhtml` 嵌套子树）、`<updated>`、`<published>`、`<category term="...">`、`<author><name>`。
  - **实体与内容净化**：完整处理 CDATA、XML 注释、命名实体与十进制/十六进制数字字符实体；危险块（`<script>`、`<style>`、`<noscript>`、`<iframe>`、`<object>`、`<embed>`、`<template>`、`<head>`、`<svg>`）连同内部文本彻底剥离；`javascript:` / `data:` 等非 HTTP(S) 链接降级为纯文本；`<img>` 仅保留 `alt` 文本、绝不输出自动外联图片的 Markdown 语法；无条件转义文本节点中的反斜杠并跨片段检查尾部 `!`，对 XHTML `<blockquote>`/`<li>` 续行补齐前缀/缩进并防止交错 `<a><pre>` 逃逸代码围栏；输出干净纯文本或安全 Markdown（`content_type` 为 `text/plain` 或 `text/markdown`）。
  - **防爆与防注入护栏**：
    - 严禁 DTD 实体扩展与外部实体（遇 XML `<!DOCTYPE` / `<!ENTITY` 立即以安全策略拒绝；对普通 HTML 网页 `<!DOCTYPE html>` 给出明确的“返回普通 HTML 网页而非 RSS/Atom 订阅源”提示）；
    - 未闭合标签、标签不匹配、未闭合 CDATA / 注释 / PI 立即抛错，**绝不推进 checkpoint**；
    - 嵌套深度上限 `64`、DOM 节点上限 `30,000`、总标签扫描上限 `250,000`、单条标题上限 `512B` UTF-8、单条正文上限 `32 KiB` UTF-8；
    - 单次最多处理前 **`500` 条**；若 Feed 超出 `500` 条，在校验完 XML 结构的同时精确计数截断条数，通过 `host.log("warn", ...)` 与 `sync` 返回诊断字段（`total_items` / `processed_items` / `truncated_items` / `truncated: true`）显式报告，绝不静默宣称全量无截断。

---

## 5. 实体键命名空间、首次截断抑制基线与终批原子 ETag

### 5.1 Feed 命名空间与固定长度实体键

- 规范化 `feed_url`（协议与主机小写、省略默认端口 `80`/`443`、空路径规范为 `/`、去除 `#fragment`）：
  - `feed_hash = host.crypto.sha256(canonicalFeedURL).slice(0, 16)`；
- `canonicalItemKey` 优先级：
  1. 非空 `<guid>` / `<id>`（`guid:<value>`）；
  2. 解析并规范化后的 `<link>`（去 fragment，`link:<normalizedLink>`）；
  3. 回退 `fallback:<title>\n<published_at>`；
- **`entity_key = "rss:" + feed_hash + ":" + host.crypto.sha256(canonicalItemKey).slice(0, 24)`**：
  - 固定长度 `45` 字节（严格低于宿主 `512B` 上限）；
  - 不同 Feed 即使包含相同 `<guid>` 也因 `feed_hash` 隔离而零碰撞；
  - 同一 Feed 内出现重复 `<guid>` 时先在解析层按首次出现去重，避免同批次 `expect` 自冲突。

### 5.2 Checkpoint 结构、首次截断基线与修改 `feed_url` 自动重置

```json
{
  "schema_version": 1,
  "feed_hash": "<16-hex>",
  "etag": "\"v1\" | null",
  "last_modified": "Wed, 17 Dec 2026 10:00:00 GMT | null",
  "baseline_initialized": true,
  "suppressed_keys": ["rss:<feed_hash>:<item_hash>"]
}
```

- **首次截断抑制基线（防次轮补发）**：
  - 首次扫描（`baseline_initialized == false`）对去重后的 Feed 条目按时间降序（无时间戳条目按 Feed 原序排在有时间戳条目之后，同时间戳按 Feed 原序稳定破平）排序，导入满足 `initial_lookback_hours` 且不超过 `max_initial_items` 的最新条目；其余被时间窗口或条数截断的历史条目键写入 `suppressed_keys`（有界最多 **`2,000`** 条，满容时对命中项执行 LRU 刷新）。
  - 后续轮询即使服务端返回 HTTP 200（无 304），位于 `suppressed_keys` 中的旧条目直接跳过，彻底杜绝静态 Feed 次轮补发（含无 `pubDate`、乱序日期、全量同时间戳、Feed 内重复 GUID 场景）。
- **修改 `feed_url` 自动重置**：
  - 检测到 `checkpoint.feed_hash !== currentFeedHash` 时，自动废弃旧 `etag`、`last_modified`、`suppressed_keys` 与 `baseline_initialized`，不向新 Feed 发送旧条件验证头，并以新 `feed_hash` 干净执行首次扫描（即使新旧两 Feed 返回相同 ETag 与相同 GUID 也绝不误复用或冲突）。

### 5.3 严格 `Entry` 分批提交、终批原子发布 ETag 与 `304` 零写入

- 所有条目先经 `host.entities.lookup`（每批 `<= 100` 键、`<= 60 KiB`）查询宿主持久化实体快照；
- 构造严格 `EntityBatchEntry`（必填 `expected_revision` CAS + `expect` + 精确按 Go `encoding/json` 字节计费满足单批 `<= 1.5 MiB`、`Entry <= 100`、`emit <= 50`）：
  - **非最终批次**：**绝不写入**新 `etag`、新 `last_modified` 或 `baseline_initialized: true`（仅保留原 checkpoint 的验证器与基线标志）；若中途任意批次失败，下轮不会触发误 304，可完整重放剩余未提交条目且已提交条目经 `lookup` 命中零重复；
  - **最终批次**：原子落盘最后一批实体与新 `etag` / `last_modified` / `baseline_initialized: true` / `suppressed_keys`；
- 收到 HTTP `304 Not Modified` 时：零 XML 解析、零 `lookup`、零 `commitBatch` 写入，直接返回 `{ committed: 0, deduplicated: 0, observed_updated: 0, revision, not_modified: true }`。

---

## 6. 卸载与 `RestoreSourceKey` 恢复边界

- 卸载实例后，宿主将对应 `sources` 置为 `tombstoned` 并清理旧 `source_checkpoints`，保留全部历史 `entities` 与 `messages`。
- 使用 `RestoreSourceKey` 重装并绑定回原来源时，新实例从空 checkpoint 启动：
  - 已存在数据库的实体经 `host.entities.lookup` 命中，**零重复入库**；
  - 因旧实例 `suppressed_keys` 随旧 checkpoint 清理，重装后首次扫描仍受 `max_initial_items` 与 `initial_lookback_hours` 保护（已存在实体计入最新前 N 选集且永不被抑制，其余超限旧条目重新进入新 `suppressed_keys`，防止历史条目涌入）；对于原本无稳定 `<guid>`/`<link>` 且标题或发布时间已变更的条目，按新首扫规则处理。

---

## 7. 只读 `testConnection` 契约

- 仅校验配置并执行单次只读 `GET`（不携带 `If-None-Match` / `If-Modified-Since`，**严禁**调用 `host.entities.lookup` 或 `host.commitBatch`）；
- 仅当响应状态码为 `HTTP 200` 且成功通过线性 RSS 2.0 / Atom 1.0 解析时返回 `{ ok: true, status: 200, format, feed_title, item_count, message }`（其中 `message` 包含可读格式、Feed 标题、条目数及截断提示；若超 500 条附带 `processed_items` 与 `truncated_items`）；
- 任意非 `200` 状态码（含 `304`/`404`/`429` 解析 `Retry-After`/`500`）、畸形 XML、普通 HTML 网页、DTD 拒绝或网络/跨主机重定向拦截均明确 `throw Error`（不自带重复“连接测试失败：”前缀），确保 UI 准确展示连接测试失败原因。
