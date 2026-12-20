# IMAP 只读邮件来源规格（宿主 `host.imap` 与官方 `postperch.imap-source`）

> **状态**：**全部 3-PR 已落地（PR-0 `#44` 契约文档、PR-1 `#45` 宿主只读 `host.imap` 基础设施与来源级 MCP 可见性开关、PR-2 官方单文件插件 `postperch.imap-source v1.0.0` 及目录注册与全链路验收）**。
> **分发边界**：`postperch.imap-source v1.0.0` 已作为第 4 款官方内置业务插件注册至只读官方目录（`apps/desktop/plugins/official/catalog.go`），保持**零预装、零特权**，用户显式审查导入后走完整 `PreviewArtifact` 与双哈希授权，且首次绑定来源自动对本地 MCP 隐藏。
> **关联文档**：插件宿主运行时与权限审批体系见 [moejs 全插件化底座正式规格](moejs-plugins.md)；锁定依赖、第三方归属与来源级 MCP 可见性开关见 [PostPerch Desktop 正式规格](desktop.md)。

本文档定义 PostPerch Desktop 邮件接入路线 1 的完整契约，覆盖支持范围与显式非目标、宿主只读 `host.imap` 与协议白名单薄包装、`permissions.imap` 与凭据-端点指纹强绑定、`DialGuardedTLS` / `imaps` TUN Fake-IP / SOCKS 优先代理与断连零写字节不变量、收窄后的 3 个只读原语与 DoS 护栏、官方单文件插件 **`postperch.imap-source v1.0.0`**、隐私与 MCP 默认隐藏联动，以及 3-PR 强制验收门禁。

## 章节导览

1. [支持范围、显式非目标与分层边界](#1-支持范围显式非目标与分层边界)
2. [Manifest `permissions.imap`、后端校验与凭据-端点强绑定（PR-1）](#2-manifest-permissionsimap后端校验与凭据-端点强绑定pr-1)
3. [网络、`DialGuardedTLS`、`imaps` Fake-IP、代理与断连不变量（PR-1）](#3-网络dialguardedtlsimaps-fake-ip代理与断连不变量pr-1)
4. [宿主只读白名单薄包装、3 个 `host.imap` 原语与 DoS 硬上限（PR-1）](#4-宿主只读白名单薄包装3-个-hostimap-原语与-dos-硬上限pr-1)
5. [官方插件 `postperch.imap-source v1.0.0` 契约（PR-2）](#5-官方插件-postperchimap-source-v100-契约pr-2)
6. [隐私告知、来源级 MCP 默认隐藏与权限预览（PR-1 / PR-2）](#6-隐私告知来源级-mcp-默认隐藏与权限预览pr-1--pr-2)
7. [分期交付计划与强制验收门禁清单](#7-分期交付计划与强制验收门禁清单)

---

## 1. 支持范围、显式非目标与分层边界

### 1.1 支持范围与显式非目标

| 分类 | 范围界定 |
|---|---|
| **v1 明确支持** | • **Gmail（个人账号，开启两步验证 2SV + 16 位应用专用密码）**<br>• **iCloud Mail**（应用专用密码）<br>• **QQ 邮箱**（IMAP 授权码）<br>• **163 / 126 邮箱**（IMAP 客户端授权密码，宿主在认证成功后、`EXAMINE` 前按服务端能力自动发送 RFC 2971 `ID`）<br>• **Fastmail**（应用专用密码）<br>• **Yahoo Mail**（应用专用密码）<br>• **公网可达且使用系统受信任 TLS 证书的自建 IMAP 服务器**（仅限 Implicit TLS，默认端口 `993`，允许任意已审批端口 `1..65535`） |
| **v1 显式非目标** | • **Outlook.com / Microsoft 365 / Exchange Online**：已停用 IMAP 基本认证，必须走 OAuth2 / XOAUTH2<br>• **Proton Mail Bridge**：依赖本机回环与自签证书，与强制系统根证书校验及默认禁回环策略冲突<br>• **仅内网私有 IP 可达的企业自建邮箱**：直连受 IP 级 SSRF（RFC 1918 等非公网地址）封禁保护<br>• **Google Workspace 管理员禁用了应用专用密码的组织账号**<br>• **邮件附件下载、发信（SMTP）及写回远端邮箱状态**（已读 `\Seen`、归档、删除、移动文件夹等） |

### 1.2 宿主 Go 层 vs 官方单文件插件职责边界

| 层级 | 负责内容 | 硬约束 |
|---|---|---|
| **宿主 Go 层（`internal/plugins/` + `internal/store/` + `internal/mcpserver/` + `internal/ui/`，PR-1 已落地）** | `permissions.imap` 静态校验与派生审批、`ApprovedIMAPEndpoint` 与 `IMAPCredentialBoundEndpoint` 凭据-端点强绑定、`DialGuardedTLS`（Direct / SSRF / `imaps` TUN Fake-IP / SOCKS 优先代理 / HTTP(S) `CONNECT`）、强制 Implicit TLS（无 STARTTLS）、分阶段协议白名单（连接认证握手阶段仅宿主内部执行 `CAPABILITY` / `LOGIN` 或 `AUTHENTICATE PLAIN` / RFC 2971 `ID`；认证后只读薄包装仅暴露 `CAPABILITY` / `LIST` / `EXAMINE` / `UID SEARCH` / `UID FETCH BODY.PEEK[...]` / `LOGOUT`）、`poll` 合并水位初始化与过滤、`BODYSTRUCTURE` 迭代深度/part 护栏与严格零附件传输（零 `BODY.PEEK[]` 回退）、`golang.org/x/net/html` 宿主侧纯文本提取、单封/聚合正文与非正文元数据预算及底层 `countingConn` 硬字节限流、`Redactor`（含 IMAP quoted-string 与 SASL PLAIN 变体）、`context.AfterFunc` ≤ 1s 立即断连、**来源级 MCP 可见性开关** | 零具体邮箱商业务逻辑硬编码；零 SQLite Schema v5 变更；保持 `CGO_ENABLED=0`；强制禁用 `DebugWriter` |
| **官方单文件插件（`apps/desktop/plugins/official/imap-source/imap-source.ts`，PR-2 已落地）** | 邮箱配置（`config_schema` 驱动 UI，UI 零硬编码）、`UIDVALIDITY + initialized + last_uid` 多文件夹检查点、`internal_date` 窗口精筛、默认 `single` / 可选 `thread`（同批每线程最多 1 条 + 批前现查 `host.entities.lookup`）实体建模、跨文件夹去重与重放保护、按实际序列化字节动态拆批、纯文本安全 Markdown 转义与元信息/附件清单排版、`mail.direct` / `mail.newsletter` / `mail.automated` 启发式分类（配合 `kind_labels`）、只读 `testConnection()` 中文诊断 | 零预装、零特权；永不接触明文密码；无权指定或连接未审批端点；永不修改远端邮箱任何状态（含 `\Seen`） |

### 1.3 锁定纯 Go 依赖（PR-1 已引入，保持 `CGO_ENABLED=0`）

已在 PR-1 于 `apps/desktop/go.mod` 与 `apps/desktop/THIRD_PARTY_NOTICES` 中引入以下锁定依赖（同步记载于 [desktop.md §1.1](desktop.md#11-锁定技术栈与依赖版本) 与 [desktop.md §7.2](desktop.md#72-third_party_notices-依赖归属表)）：

- **`github.com/emersion/go-imap/v2` 精确版本 `v2.0.0-beta.10`**（MIT）：`imapclient` 客户端实现与离线单元测试用内存 `imapserver`；
- **`github.com/emersion/go-message` 精确版本 `v0.18.2`**（MIT）：流式 MIME 解析与 RFC 2047 邮件头解码；
- **`github.com/emersion/go-sasl` 精确版本 `v0.0.0-20241020182733-b788ff22d5a6`**（MIT）：用于 SASL `PLAIN` 认证协议支持；
- **复用既有依赖，零额外引入**：
  - 字符集解码直接复用 `apps/desktop/internal/plugins/hostapi.go` 中的 `decodeTextWithEncoding`（同一事实只在一处定义）；
  - HTML 纯文本提取复用既有 `golang.org/x/net/html`；
  - SOCKS5 拨号复用既有 `golang.org/x/net/proxy`。

---

## 2. Manifest `permissions.imap`、后端校验与凭据-端点强绑定（PR-1）

### 2.1 Manifest 声明扩展（严格正交于 `permissions.network`）

在 `ManifestPermissions`（`apps/desktop/internal/plugins/manifest.go`）新增可选字段 `IMAP *IMAPPermissions`（`json:"imap,omitempty"`），独立于 HTTP `permissions.network`（绝不将 IMAP 服务器主机混入 `permissions.network.hosts` HTTP 白名单）：

```json
"permissions": {
  "network": {
    "hosts": [],
    "allow_public_redirects": false
  },
  "secrets": ["imap_password"],
  "imap": {
    "from_config_host_key": "imap_host",
    "from_config_port_key": "imap_port",
    "from_config_username_key": "username",
    "secret_ref": "imap_password",
    "require_tls": true
  }
}
```

- **v1 显式不提供 `allow_starttls` 与 `allow_loopback_config`**：
  - 仅支持 **Implicit TLS**（默认端口 `993`，允许任意已审批端口 `1..65535`，但 TCP/代理隧道建立后**必须立即执行 TLS 握手并校验系统根证书**），从协议层彻底消除明文 `PREAUTH`（CVE-2020-12398）、STARTTLS 响应注入与自签回环证书风险。

### 2.2 静态校验、后端配置格式校验与单一规范派生指纹

1. **角色限定**：仅 `RoleSource`（`role: "source"`）可声明 `permissions.imap`；`RoleTarget` 声明非空 `permissions.imap` 时 `Manifest.Validate()` 返回 `ErrManifestInvalid`。
2. **强制 TLS 与必填凭据**：`require_tls` 必须为 `true`；`secret_ref` 必须非空、已声明于 `permissions.secrets`，且**严禁**出现在 `permissions.optional_secrets` 中。
3. **后端配置格式校验（不依赖 UI 校验，审批与建连前强制执行）**：
   - `imap_host`：非空、trim 后无空白与控制字符、禁止携带 scheme（`://`）、禁止携带端口（`:`）或路径（`/`）、**禁止为 IP 字面量（IPv4 / IPv6）**、必须为合法域名并统一小写归一化；
   - `imap_port`：整数，严格在 `1..65535` 范围内；
   - `username`：非空、trim 后长度 `<= 256` 且不含 CR（`\r`）、LF（`\n`）或 NUL（`\x00`）（防协议命令注入；`username` 仅用于展示与登录，不计入凭据防外泄端点指纹）。
4. **纳入单一规范派生预览与指纹体系**：
   - 新增 `ApprovedIMAPEndpoint { Host string, Port int, SecretRef string }`（`Host` 小写归一化）；
   - 统一接入 `PreviewDerivedTargets`、`ComputeDerivedTargetsFingerprint`、`NewApprovalRecord`、`UpdateApprovalDerivedTargets`、`VerifyApproval` 与 `checkPermissionsExpanded`；
   - 完整复用现有配置页内联派生变更确认复选框与 `ExpectedDerivedFingerprint` CAS 机制（`apps/desktop/internal/ui/plugins_view.go`），确保「所见即所批」。

### 2.3 凭据-端点指纹强绑定（`IMAPCredentialBoundEndpoint`）

为防止用户（或配置变更流程）修改 `imap_host` / `imap_port` 后，宿主将 Keychain 中保留的旧邮箱密码自动发送至新服务器（潜在恶意端点）：

- **设计依据**：macOS Keychain 与本地 SQLite 无法跨存储原子联动，因此**不采用**「改主机时自动删除 Keychain 凭据」的非原子做法；
- **强绑定机制**：在 `ApprovalRecord` 中持久化 `IMAPCredentialBoundEndpoint`（由已审批的 `ApprovedIMAPEndpoint.Host` 与 `ApprovedIMAPEndpoint.Port` 投影为规范键 `endpointKey = "<host_lower>:<port>"`，并关联绑定的 `SecretRef`，记录用户最后一次成功写入并保存对应槽位凭据时绑定的端点）：
  1. 首次安装并成功将 `imap_password` 写入凭据后端时，写入 `IMAPCredentialBoundEndpoint = "<host_lower>:<port>"`（关联当前 `SecretRef`）；**若 Keychain / 凭据后端写入失败，绝不更新 `IMAPCredentialBoundEndpoint`**（保持原绑定不变，形成失败闭环）；
  2. 仅修改其他配置（如 `mailboxes`、`poll_interval_seconds`）或仅修改 `username` 时，端点与 `SecretRef` 均未变，绑定继续有效；
  3. 修改 `imap_host` 或 `imap_port` 时，若用户在本次保存中**未**同步重新输入并成功保存 `imap_password`，保留旧的 `IMAPCredentialBoundEndpoint` 不刷新；若插件升级更换了 `permissions.imap.secret_ref`（凭据槽位名变更），同样视为绑定失效，需用户为新槽位重新输入并成功保存凭据后才刷新绑定；
  4. **拨号前强拦截**：`DialGuardedTLS` 与 `host.imap` 建连前强制校验 `ApprovedIMAPEndpoint` 的规范投影 `"<host_lower>:<port>"` 与 `IMAPCredentialBoundEndpoint` 精确匹配（且 `SecretRef` 未漂移）；若不一致，**在发起任何 TCP/TLS 网络连接之前直接拒绝并返回明确中文错误**：
     > `IMAP 服务器端点已变更，为防止旧密码发往新服务器，请重新输入并保存 imap_password 凭据`
  5. 用户在插件配置页重新输入并成功保存 `imap_password` 后，自动将 `IMAPCredentialBoundEndpoint` 刷新为当前已审批端点的 `"<host_lower>:<port>"`。

---

## 3. 网络、`DialGuardedTLS`、`imaps` Fake-IP、代理与断连不变量（PR-1）

### 3.1 `NetworkGuard.DialGuardedTLS(ctx, endpoint)`

1. **前置守卫**：
   - 每次拨号前调用 `checkRunActive(ctx)`；
   - 精确核验 `endpoint` 与 `ApprovalRecord.ApprovedIMAPEndpoint` 一致，且与 `IMAPCredentialBoundEndpoint` 一致；
   - 拨号事件与错误统一接入现有网络诊断有界 RingBuffer（`internal/plugins/netguard.go`）。
2. **强制 Implicit TLS 与系统根证书校验**：
   - 无论直连还是代理隧道，建连后立即发起 TLS 握手，强制设置 `ServerName: approvedIMAP.Host` 并校验证书链（使用系统受信任根证书，严禁跳过校验或允许自签证书）。

### 3.2 `imaps` 专属 TUN Fake-IP 放行

- 在 dial 元数据中新增 `imaps` 协议类型（独立于 HTTP/HTTPS，不将 IMAP 主机加入 `permissions.network.hosts`）；
- `allowTUNFakeIP` 放行条件扩展为（均要求 `network_allow_tun_fake_ip == true`、非原始 IP 字面量、解析 IP 落入 RFC 2544 `198.18.0.0/15`）：
  - `meta.scheme == "https" && g.isHostAllowed(meta.origHost)` **或**
  - `meta.scheme == "imaps" && meta.origHost == approvedIMAP.Host`；
- 两者均伴随强制 TLS 证书链 + `ServerName == host` 校验，其余一切非公网/受限网段继续 100% 封禁；
- 受限 IP 字面量（loopback、RFC 1918 私网、link-local、CGNAT、metadata 等）在直连和代理模式下均强制旁路代理并走 `guardedDialContext` 拒绝。

### 3.3 SOCKS 优先代理与代理侧 DNS 语义

- 在 `apps/desktop/internal/plugins/system_proxy.go` 新增面向非 HTTP TCP 协议的代理探测入口（如 `ProxyForTCP(host, port)`）：
  - 严格遵守 `ExceptionsList` / `NO_PROXY`；
  - 当系统代理同时配置 `SOCKSProxy` 与 `HTTPSProxy` 时，**优先选择 `SOCKSProxy`**；无 SOCKS 代理时回退 `HTTPSProxy`；
  - 手动代理遵循 `network_proxy_url` 既有规则（严禁携带 `user:pass@` userinfo；Basic 代理认证仅可能来自环境变量代理，且所有错误与诊断出口强制脱敏）。
- **隧道传输协议支持**：
  - **`socks5` / `socks5h`**：复用 `golang.org/x/net/proxy` 拨号建隧道后在其上执行 Implicit TLS；
  - **`http` 代理 `CONNECT`**：自实现受控 `CONNECT` 握手客户端，严格限制代理响应头总大小 **`<= 16 KiB`**（`16384` 字节，超限立即拒绝）；精确识别 `407`（代理需认证）与 `403` / `405`（多数 HTTP 代理默认拒绝非 443 端口如 `993` 隧道），对 `993` 被拒返回清晰中文诊断，建议改用 SOCKS5 代理或开启 TUN 模式；
  - **`https` 代理 `CONNECT`（TLS-over-TLS）**：先与代理建立校验系统根证书的 TLS 连接，再复用同一受控 `CONNECT` 握手客户端发送 `CONNECT <host>:<port>`（同样强制限制代理响应头总大小 **`<= 16 KiB`**），隧道建立后再与 IMAP 服务器建立内层 Implicit TLS 连接。
- **代理侧 DNS / SSRF 边界显式声明**：
  - 经 `socks5h` 或 HTTP(S) `CONNECT` 代理出站时，目标域名由代理侧解析，宿主不执行本地 DNS 逐 IP 检查；宿主仍保证连接目标严格限定于用户明确审阅并授权的单一 `ApprovedIMAPEndpoint` 域名与端口，且内层 TLS 强制校验 `ServerName == approvedIMAP.Host` 与系统根证书。

### 3.4 取消、超时与 R01 Teardown 零写字节不变量

- **≤ 1s 立即断连**：TCP/TLS 建连成功后立即注册：
  ```go
  stop := context.AfterFunc(rs.ctx, func() {
      _ = rawConn.SetDeadline(time.Now())
      _ = rawConn.Close()
  })
  ```
  确保 `Disable`、`Pause`、`Uninstall`、`Manager.Close` 或看门狗超时触发取消后，在 **`<= 1s`** 内打断任何阻塞中的网络读/写；
- **命令前复验**：**每条 IMAP 命令发送之前**必须调用 `checkRunActive(rs)`，过期或已取消立即中止返回 `ErrRunExpired`；
- **R01 Teardown 零写字节不变量**：
  - 优雅 `LOGOUT` **仅**允许在 JS Hook 正常返回之前、且 `rs` 仍处于 active 状态时尽力执行（硬 deadline **`<= 1s`**）；
  - 一旦进入 `Sandbox.Call` 的 `defer` teardown 阶段（`invalidateRun` 之后），**严禁向底层连接写入任何字节**（不发 `LOGOUT` 尾包），仅执行 `stop()` + `rawConn.Close()`。

---

## 4. 宿主只读白名单薄包装、3 个 `host.imap` 原语与 DoS 硬上限（PR-1）

### 4.1 两阶段协议白名单（认证握手 + 只读薄包装）与凭据脱敏扩展

宿主严格区分「连接认证握手阶段」与「认证后只读操作阶段」，禁止插件 JS 绕过薄包装直接调用底层 `imapclient.Client`：

1. **连接认证握手阶段（仅宿主内部调用，不向 JS 暴露）**：
   - 建连并完成 Implicit TLS 握手后，由宿主依次执行：`CAPABILITY` → `LOGIN`（或 `AUTHENTICATE PLAIN`，由 `go-imap/v2` 按服务端能力择一执行，凭据仅由宿主从 Keychain 注入）；
   - 当 `LOGIN` / `AUTHENTICATE` 收到服务端显式认证拒绝（`*imap.Error` 的 `NO`/`BAD` 状态响应，排除 `UNAVAILABLE`/`SERVERBUG`/`TRYCREATE` 等临时服务端故障，且绝不误判网络超时、EOF、连接重置或 DNS 错误）时，宿主以导出哨兵错误 `plugins.ErrIMAPAuthFailed` 包装并经 `moejs` 沙箱透传（`sync()` 保留原宿主错误对象不经 `new Error(...)` 吞掉），由 `SourceScheduler` 触发防风控长退避阶梯：**第 1 次连续失败 `30m`、第 2 次 `6h`、第 3 次及以上 `24h`**（受 `[minDelay, maxDelay]` 夹紧）；`ErrIMAPCredentialEndpointMismatch` 亦以 `30m` 起步退避避免高频空转日志。用户经 `SetPluginSecrets` 更新凭据后自动重置错误退避，配合手动 `SyncNow` 可立即恢复同步；
   - 若服务端能力声明支持 `ID`，在认证成功后、`EXAMINE` 之前自动发送 RFC 2971 `ID`（客户端名固定为 `PostPerch`，版本号从 `internal/buildinfo` 动态派生，以兼容 163 / 126 邮箱等要求客户端身份声明的服务端）。
2. **认证后只读操作阶段（独立薄包装 `readOnlyIMAPClient` 白名单）**：
   - 编译期仅暴露以下只读命令，彻底杜绝写命令调用面：
     - `CAPABILITY`
     - `LIST`
     - `EXAMINE`（只读打开邮箱，绝不调用 `SELECT`）
     - `UID SEARCH`
     - `UID FETCH ... BODY.PEEK[...]`（仅允许 `PEEK` 变体，绝不触发服务端自动置位 `\Seen`）
     - `LOGOUT`（仅 active 状态下正常结束时尽力执行）
   - 严禁调用 `SELECT`、`STORE`、`EXPUNGE`、`APPEND`、`COPY`、`MOVE`、`CREATE`、`DELETE`、`RENAME` 及任何非 `PEEK` 的 `BODY[...]` 命令。
- **禁止协议原始日志**：强制禁用 `go-imap` 的 `DebugWriter`，防止凭据或邮件明文意外落盘/输出。
- **`Redactor` 增补 IMAP / SASL 变体**：在既有全出口脱敏（原文、逐字节混合 `%XX`、`%25XX`、标准 Base64）基础上，额外注册：
  1. IMAP `LOGIN` quoted-string 转义后的密码形态（转义 `\` 与 `"`）；
  2. SASL `PLAIN` 载荷 `base64("\x00" + username + "\x00" + password)` 组合形态（同时覆盖标准 padding 与无 padding 变体）。

### 4.2 收窄后的 3 个 `host.imap` 只读原语

仅当 `Manifest.Permissions.IMAP != nil && Manifest.Role == RoleSource` 时，宿主在冻结的 `host.imap` 命名空间下按运行模式挂载以下 3 个原语：

#### 1. `host.imap.listMailboxes()`（仅 `testConnection` 只读模式暴露）

- **可见性**：仅在 `testConnection` 只读运行中暴露；`sync` 模式下不可见且调用返回拒绝错误。
- **返回值**：`Array<{ name: string, delimiter: string, attributes: string[] }>`，最多返回 **`256`** 个文件夹，文件夹名已由宿主完成 Modified UTF-7 → UTF-8 解码并经 `Redactor` 脱敏。

#### 2. `host.imap.poll(opts)`（`testConnection` 与 `sync` 均可用）

- **入参**：
  ```ts
  {
    mailbox: string;
    after_uid?: number;   // 省略（undefined / Go *uint32 == nil）= 初始化模式；显式传入整数 >= 0（含显式 0）= 增量模式
    since_date?: string;  // "YYYY-MM-DD"，仅初始化模式（省略 after_uid）时生效
    limit?: number;       // 整数 1..100，默认 50
  }
  ```
- **返回值**：
  ```ts
  {
    mailbox: string;
    uid_validity: number;
    uid_next: number;
    exists: number;
    watermark_uid: number;
    uids: number[];
    truncated: boolean;
  }
  ```
- **宿主固化水位不变量**（严禁以 `after_uid == 0` 充当初始化哨兵，避免空邮箱初始化 `last_uid == 0` 后次轮永远停在初始化模式而漏收 UID 1）：
  1. **强制 `UIDVALIDITY` 校验**：执行 `EXAMINE mailbox`；若服务端未返回有效非零 `UIDVALIDITY`，直接报错中止。
  2. **基准最大 UID 快照 `baselineMaxUID`**：
     - 若 `EXAMINE` 返回 `UIDNEXT > 0`，取 `baselineMaxUID = UIDNEXT - 1`；
     - 若服务端省略 `UIDNEXT`（或为 `0`），执行 `UID SEARCH ALL`（服务端支持 `ESEARCH` 能力时优先 `UID SEARCH RETURN (MAX) ALL`）取实际最大 UID（空文件夹为 `0`）。
  3. **初始化模式（`after_uid` 缺省 / 未传 / `undefined` / Go `*uint32 == nil`）**：
     - 未提供 `since_date`（对应 `initial_lookback_days == 0`）：直接返回 `uids: []`、`watermark_uid: baselineMaxUID`、`truncated: false`（**只立水位、零回灌历史**）；
     - 提供 `since_date`：执行 `UID SEARCH SINCE <DD-Mon-YYYY>`，结果按 UID 升序排列；若数量超过 `limit`，截取**最新的 `limit` 封**并置 `truncated: true`；`watermark_uid = max(baselineMaxUID, max(uids))`（即便回看窗口内为 0 封，`watermark_uid` 仍保持等于 `baselineMaxUID`，**绝不归零**）。
  4. **增量模式（显式传入 `after_uid >= 0`，含显式 `0`）**：
     - 若已知 `UIDNEXT > 0 && after_uid >= UIDNEXT - 1`：直接短路返回 `uids: []`、`watermark_uid: after_uid`、`truncated: false`；
     - 否则执行 `UID SEARCH UID <after_uid+1>:*`（例如空箱初始化后显式传 `after_uid: 0` 时查询 `UID 1:*`），**宿主无条件过滤 `uid > after_uid`**（彻底消除 RFC 3501 `n:*` 在无新邮件时返回文件夹最大 UID 的协议陷阱），按 UID 升序排列；
     - 若超出 `limit`，取**最旧的 `limit` 封**并置 `truncated: true`，且此时 `watermark_uid` 设为本批最大 UID（确保下轮顺序追赶不漏封）；未截断时 `watermark_uid = max(after_uid, baselineMaxUID, max(uids))`。

#### 3. `host.imap.fetchMessages(opts)`（仅 `sync` 暴露）

- **可见性**：为保持最小能力面，**仅在 `sync` 非只读运行中暴露**；`testConnection` 模式下不可见且调用返回拒绝错误。
- **入参**：
  ```ts
  {
    mailbox: string;
    uids: number[];          // 1..50 个正整数 UID
    max_body_bytes?: number; // 1..65536，默认 32768（32 KiB）
  }
  ```
- **返回值**：`{ uid_validity: number, messages: IMAPMessageSummary[] }`，其中每封 `IMAPMessageSummary` 包含：`uid`、`internal_date`（规范 UTC 时间戳）、`size`、`message_id`、`in_reply_to`、`references`、`subject`、`from`、`to`、`cc`、`date`、`headers`（`list_id` / `list_unsubscribe` / `auto_submitted` / `precedence`）、`body_text`、`body_source`（`"plain" | "html" | "none"`）、`body_truncated` 与 `attachments`（`Array<{ filename, content_type, size }>`，最多 32 个）。
- **宿主侧两阶段零附件拉取与纯文本提取**：
  1. **阶段 1（头与结构）**：执行 `UID FETCH <uidset> (UID INTERNALDATE RFC822.SIZE BODYSTRUCTURE BODY.PEEK[HEADER.FIELDS (Message-ID In-Reply-To References Subject From To Cc Date List-Id List-Unsubscribe Auto-Submitted Precedence Content-Type)])`；
  2. **阶段 2（受控单文本 Part 拉取，严格零附件传输）**：
     - **迭代遍历 `BODYSTRUCTURE`**（严禁无界递归）：最大嵌套深度硬上限 **`16`**、总 part 数硬上限 **`256`**；
     - **零 `BODY.PEEK[]` 整封回退**：当 `BODYSTRUCTURE` 缺失、畸形或超出深度/part 上限时，**严禁回退执行整封 `BODY.PEEK[]` 拉取**，安全降级为仅保留已获取的元数据/头信息，返回 `body_text: ""`、`body_source: "none"`、`body_truncated: true`，100% 兑现「任何二进制附件字节永不经网络传输」不变量；
     - 正常遍历时优先选择非附件 `text/plain`；仅当不存在非附件 `text/plain` 时退选非附件 `text/html`；仅拉取选中的**单个**文本 part（要求 `part.Size <= 512 KiB`，超限跳过拉取并标 `body_truncated: true`），**绝不拉取任何二进制附件 part**；
     - 附件元信息（文件名经 RFC 2231 / RFC 2047 解码并截断至 `<= 256` 字节、MIME 类型、估算字节数）直接从 `BODYSTRUCTURE` 提取，单封上限 **`32`** 个；
  3. **字符集解码与零追踪像素纯文本提取**：
     - 字符集解码复用 `decodeTextWithEncoding`；
     - 若选中 `text/html`，宿主直接通过 `golang.org/x/net/html` tokenizer 剥离全部标签（彻底丢弃 `<script>`、`<style>`、`<img>` 及一切外链与追踪像素），保留段落换行与可读文本，输出单份 UTF-8 码点安全截断至 `max_body_bytes`（默认 `32 KiB`、上限 `64 KiB`）的 `body_text`，并标注 `body_source: "plain" | "html" | "none"` 与 `body_truncated`；
  4. **正文与非正文元数据双预算护栏**：
     - **聚合正文预算**：单次 `fetchMessages` 所有邮件返回给 JS 的 `body_text` 总字节硬上限 **`<= 1 MiB`**（超限后剩余邮件正文截断并标记 `body_truncated: true`），以控制单次调用的 `moejs` 内存占用；
     - **非正文元数据硬预算**（防邮件头与地址列表膨胀）：`subject <= 1 KiB`；`from` / `to` / `cc` 合计地址数 `<= 64` 且单条地址/显示名 `<= 256` 字节；单个头字段值（`message_id` / `in_reply_to` / `list_id` / `list_unsubscribe` / `auto_submitted` / `precedence` / `date` 等）`<= 1 KiB`（`references` 列表有界且单值 `<= 1 KiB`）；附件元信息 `<= 32` 个/封且单个 `filename <= 256` 字节；
     - **序列化提交仍由插件按实际 JSON 字节动态拆批**：由于 Markdown 转义、元信息排版与 Go `encoding/json` 字符转义（如 `"` / `\` / `<` / `>` / `&`）可能放大载荷体积，聚合 `<= 1 MiB` 正文并不等同于 50 封最坏情形一定装入单个 `1.5 MiB` `commitBatch`，插件必须以最终序列化 JSON 字节数 `< 1.5 MiB` 为准动态拆批（见 §5.3）；
  5. **脱敏与内存计费**：全部返回字段先经 `Redactor` 脱敏并调用 `r.ChargeMemory` 计费后再暴露给 JS。

### 4.3 宿主资源与解析 DoS 硬上限表

| 维度 | 硬上限 |
|---|---|
| 单次 `Sandbox.Call` 最大 IMAP 连接数 | `1` |
| `run_timeout_ms` | 插件声明 `30000`（30 秒）；宿主天花板 `60000`（60 秒） |
| 底层 `countingConn` 单次 `Call` 累计网络读字节 | **`6 MiB`**（超限立即中断读取并报错） |
| 单文本 Part 拉取（零 `BODY.PEEK[]` 整封回退） | **`<= 512 KiB`**（缺失/超限安全降级 `body_source: "none"` + `body_truncated: true`） |
| HTTP / HTTPS 代理 `CONNECT` 响应头大小 | **`<= 16 KiB`**（`16384` 字节） |
| `LIST` 文件夹数 / `SEARCH` 解析保护 | `LIST` 最多 **`256`** 个文件夹；`SEARCH` 响应启用上限保护防内存膨胀 |
| `BODYSTRUCTURE` 迭代遍历护栏 | 最大嵌套深度 **`16`**、最大 part 数 **`256`**（超限安全降级 `body_text: ""` / `body_source: "none"` / `body_truncated: true`，附 fuzz 测试） |
| 单次 `poll` 最大返回 UIDs | **`100`**（默认 `50`） |
| 单次 `fetchMessages` 封数 / 单封正文 / 聚合正文 | 最多 **`50`** 封 / 单封默认 **`32 KiB`**（最大 **`64 KiB`**）/ 聚合总正文 **`<= 1 MiB`** |
| 单封非正文元数据护栏 | `subject <= 1 KiB`；`from`/`to`/`cc` 合计 `<= 64` 个且单地址/显示名 `<= 256` 字节；单个头值 `<= 1 KiB`；附件元信息 `<= 32` 个且单 `filename <= 256` 字节（RFC 2231 / RFC 2047 解码） |

---

## 5. 官方插件 `postperch.imap-source v1.0.0` 契约（PR-2）

### 5.1 分发边界、预算与 `kind_labels`

- **源码与目录注册**：单文件 TypeScript 源码位于 `apps/desktop/plugins/official/imap-source/imap-source.ts`，经 `//go:embed` 注册至 `apps/desktop/plugins/official/catalog.go`（ID `postperch.imap-source`、名称 `IMAP 只读邮箱来源`、版本 **`1.0.0`**、角色 `source`、**非预装、零特权**）。
- **导出入口**：`["sync", "testConnection"]`。
- **运行预算（`limits`）**：`run_timeout_ms: 30000`（30 秒），其余采用宿主默认预算。
- **子类型展示名声明（`kind_labels`）**：
  ```json
  "kind_labels": {
    "mail.direct": "直达邮件",
    "mail.newsletter": "订阅通讯",
    "mail.automated": "自动通知"
  }
  ```
  - **启发式分类规则**：
    - 存在非空 `List-Unsubscribe`、`List-Id` 或 `Precedence: list | bulk` 头 → `mail.newsletter`；
    - 否则若 `Auto-Submitted`（非空且非 `"no"`）、`Precedence`（`auto_reply` / `auto-reply` / `junk`）或典型 `noreply@` / `no-reply@` / `notifications@` / `mailer-daemon@` 自动发件特征命中 → `mail.automated`；
    - 其余归为 `mail.direct`。

### 5.2 配置 Schema（`config_schema`，零 UI 硬编码）

| `x-order` | 字段 | 类型 | 必填 | 默认值 | 约束与说明 |
|---:|---|---|---|---|---|
| 1 | `imap_host` | `string` | 是 | - | IMAP 服务器域名（常用参考：Gmail `imap.gmail.com`、iCloud `imap.mail.me.com`、QQ `imap.qq.com`、163 `imap.163.com`、Fastmail `imap.fastmail.com`、Yahoo `imap.mail.yahoo.com`；注明暂不支持 Outlook/M365 OAuth2 与 Proton Bridge） |
| 2 | `imap_port` | `integer` | 否 | `993` | 范围 `1..65535`，Implicit TLS 端口（默认 `993`） |
| 3 | `username` | `string` | 是 | - | 邮箱登录账号（如完整邮箱地址） |
| 4 | `mailboxes` | `string[]` | 否 | `["INBOX"]` | `minItems: 1`、`maxItems: 10`，待同步文件夹列表 |
| 5 | `initial_lookback_days` | `integer` | 否 | `3` | 范围 `0..30`；首次同步回看天数，`0` 表示**仅记录当前水位、不导入任何历史邮件** |
| 6 | `max_initial_messages_per_mailbox` | `integer` | 否 | `30` | 范围 `1..100`；首次同步每个文件夹最多拉取封数 |
| 7 | `max_messages_per_run` | `integer` | 否 | `30` | 范围 `1..100`；单轮 `sync` 最多拉取总封数（默认单轮最多 5 个 6 封分块） |
| 8 | `thread_grouping` | `string` (`enum`) | 否 | `"single"` | 枚举 `["single", "thread"]`；`x-enum-labels`：`{"single": "每封邮件独立事项（推荐）", "thread": "按邮件线程归并（已归档会话收新回复不自动回箱）"}` |
| 9 | `poll_interval_seconds` | `integer` | 否 | `900` | 范围 `300..86400`（默认 `900` 秒 / 15 分钟，兼顾 Gmail / iCloud / QQ / 163 防限流；建议 Gmail 使用固定代理节点、国内邮箱 QQ / 163 优先直连；运行时对 `< 300` 的存量配置安全夹紧至 `300`） |

### 5.3 检查点、`internal_date` 窗口精筛与实体去重建模

1. **多文件夹 `UIDVALIDITY + initialized + last_uid` 可恢复检查点与公平轮转**：
   - 顶层检查点 v1 记录 `{ schema_version: 1, mailboxes: { [mb]: { uid_validity, initialized, last_uid, init_pending_uids?, init_cutoff_utc?, init_watermark_uid? } }, next_mailbox_index? }`；
   - **多文件夹防饥饿轮转**：当配置多个文件夹时，按可选 `next_mailbox_index`（默认 `0`）环形轮转遍历，每次提交原子推进 `next_mailbox_index = (curIdx + 1) % mailboxes.length`，防止首个高流量文件夹持续来信饿死后续文件夹；
   - **`initialized != true`（首次同步、可恢复初始化续传或检测到 `uid_validity` 变更重置后）**：
     - 尚无 `init_pending_uids` 时，若本轮运行预算已耗尽则暂不 `poll` 直接续传；否则**始终以用户完整 `max_initial_messages_per_mailbox`（绝不用剩余运行预算缩小）**调用 `host.imap.poll` 并**省略 `after_uid`**（`initial_lookback_days > 0` 时附带 `since_date`，为 `0` 时亦省略 `since_date`）；
     - 若返回 `uids` 为空，立即落盘 `{ uid_validity, last_uid: watermark_uid, initialized: true }`；否则将 `init_pending_uids`（升序待处理 UID 队列）、`init_cutoff_utc`（固化的 UTC 回看截止时间）与 `init_watermark_uid` 纳入可恢复队列并保持 `initialized: false`；
     - 续传恢复 `init_pending_uids` 时，先轻量校验 `uid_validity`（变更则重启初始化），再按 `FETCH_CHUNK_SIZE = 6` 分块消费并**全程沿用固化的 `init_cutoff_utc` 执行 `internal_date >= init_cutoff_utc` 二次精筛**；每提交一批即从 `init_pending_uids` 剔除已处理 UID（含被时间窗过滤掉的 UID）并推进 `last_uid`；**仅当 `init_pending_uids` 全部消费完毕**才原子落盘 `initialized: true`、`last_uid: max(last_uid, init_watermark_uid)` 并清除全部 `init_*` 字段；
   - **`initialized == true`（增量轮询，含空箱初始化得到的 `last_uid == 0`）**：调用 `host.imap.poll` 时**必须显式传入 `after_uid: last_uid`**（例如 `after_uid: 0`），确保原本为空的邮箱随后收到 UID 1 新邮件时绝不漏收；
   - **首次回看窗口精筛**：由于 IMAP `SINCE` 协议搜索仅按日期（忽略时区），首次回看及跨轮恢复时插件均按宿主返回的精确 UTC `internal_date >= init_cutoff_utc` 执行二次精筛；
   - **小分块拉取、6 MiB 读上限续传与按实际序列化字节动态拆批**：插件每次 `host.imap.fetchMessages` 以 `FETCH_CHUNK_SIZE = 6` 小分块拉取并立即提交前缀进度（确保多封 450–512 KiB 大正文邮件亦可在 6 MiB 宿主连接读上限内稳定推进；若本轮已有前缀推进后后续分块触发宿主 6 MiB 读上限，优雅中止本轮并返回 `next_delay_ms: 60000` 由下轮全新连接续传，零停滞）；每批严格以**最终 UTF-8 JSON 序列化字节数（按 Go `encoding/json` 转义口径严格 `< 1.5 MiB` 留安全余量，且每批 `emit <= 50` 条、总条目 `<= 100`）**作为实际拆批依据，强制携带 `expected_revision` CAS；若单封邮件在 Markdown 与 JSON 转义后仍逼近单批安全上限，按 UTF-8 码点边界安全截断 `content` 并附截断提示；**仅当存在未完成的待处理工作**（如剩余 `init_pending_uids`、增量截断 `poll.truncated == true`、单轮预算 `max_messages_per_run` / `22s` 软超时 / 推进后 `6 MiB` 读上限提前暂停，或同步中途检测到 `UIDVALIDITY` 轮转）时，原子落盘当前前缀状态并返回 `next_delay_ms: 60000`（60 秒）平滑续传；**已完成本轮全部待办工作时返回正常 `poll_interval_seconds * 1000`**。
2. **稳定防抢注 `external_id`**：
   - 存在非空 `message_id` 时：
     `mail:msg:<sha256_32(lowercase(message_id) + "\x00" + internal_date + "\x00" + lowercase(first_from_addr))>`
     （加入 `internal_date` 与首个发件人地址摘要盐：一方面防止攻击者伪造相同 `Message-ID` 抢注已有邮件 ID，另一方面使同一封邮件在 Gmail 多标签 / 多文件夹映射下保持幂等一致去重）；
   - 缺失 `message_id` 时：
     `mail:uid:<sha256_16(mailbox)>:<uid_validity>:<uid>`。
3. **实体键（`entity_key`）与 `single` / `thread` 语义（同批每线程最多 1 条 + 批前现查）**：
   - **`single`（默认，推荐）**：`entity_key` 直接等于 `external_id`；每封新邮件 emit `change: "created"`，必进收件箱、全量进入 FTS5 索引、零 `References` 头部伪造归并攻击面。
   - **`thread`（可选）**：取 `rootID = references[0] || in_reply_to || message_id`，构造 `entity_key = "mail:thread:" + sha256_32(lowercase(rootID))`（无任一标识时回退为 `external_id`）。为彻底避免跨文件夹重放旧邮件被宿主幂等去重后导致内存预估 `seq` 与数据库真实 `seq` 分叉，插件采用**「同批每线程最多 1 条观测 + 批前现查 `host.entities.lookup`」**确定性算法：
     1. 按 UID 严格升序遍历拉取到的邮件并组装待提交批次；
     2. 规定**单个 `commitBatch` 批次内同一 `entity_key` 最多只包含 1 条观测**（并保持批内 `external_id` 去重、单批 `emit <= 50` 条且按 Go `encoding/json` 序列化字节 `< 1.5 MiB`）；
     3. 当按 UID 升序扫描遇到其 `entity_key` 已出现在当前待提交批次中的邮件时，**立即在此之前切分批次**：先提交当前批次（携带该前缀最后一条邮件对应的 `last_uid` 原子更新检查点，保持检查点单调且崩溃安全），随后在构造下一批次之前**重新调用 `host.entities.lookup(uniqueEntityKeys)` 读取数据库真实落库状态**；
     4. 每批构造 Entry 时严格对照本次 `lookup` 返回的数据库真实快照 `{ state, hash, seq }`：
        - 不存在 → emit `change: "created"`、`observed: { state: "received", hash: external_id }`、`expect: { exists: false }`；
        - 已存在且 `existing.hash === external_id` → 跳过（重放/多文件夹幂等去重）；
        - 已存在且 `existing.hash !== external_id` → emit `change: "update"`、`observed: { state: "received", hash: external_id }`、`expect: { exists: true, state: existing.state, hash: existing.hash, seq: existing.seq }`。
        由此即使前批某封旧邮件因命中历史 `(source_id, external_id)` 被宿主幂等去重而未推进 `seq`，下一批 `lookup` 亦自动拿到真实未变的 `{ state, hash, seq }`，后续新邮件携带的 `expect` 与数据库 100% 精确一致，绝无 CAS 冲突。
     - **行为明确告知**：在 [desktop.md §4.4](desktop.md#44-实体分拣联动矩阵防绕过人工保护与三态字段补丁r6--阶段-b) 的 7×4 观测分拣联动矩阵下，处于 `archived` 或 `dismissed` 的实体收到 `update` 时**仅追加时间线，不会自动回箱或置为未读**；因此默认采用 `single` 并在 `x-enum-labels` 中向用户明示该行为差异。
4. **观测状态与时间**：
   - `observed.state` 固定为 `"received"`；
   - `occurred_at` 优先取邮件 `Date` 头（解析失败或越界回退 `internal_date`）。

### 5.4 正文排版与附件元信息清单

- 宿主已完成 HTML 剥离与零追踪像素纯文本提取（`body_text`），插件负责：
  1. 对不可信头部与纯文本正文执行安全 Markdown 转义，输出 `content_type: "text/markdown"`；
  2. 顶部附加结构化元信息块（发件人、收件人、抄送、时间、所属文件夹、正文截断提示）；
  3. 存在附件时在底部附加**附件元信息清单**（文件名、MIME 类型、大小），并明确标注「PostPerch 仅同步附件清单，不自动下载邮件附件」。

### 5.5 只读 `testConnection()` 中文诊断

- 严禁调用 `host.imap.fetchMessages`、`host.entities.lookup` 或 `host.commitBatch`；
- 先调用 `host.imap.listMailboxes()` 获取可用文件夹列表（用于校验失败时给出文件夹名称中文建议），再对配置的每个文件夹调用 `host.imap.poll({ mailbox, limit: 1 })`（省略 `after_uid` 与 `since_date`，仅执行只读 `EXAMINE` 与水位核验，绝不扫描历史邮件）验证只读可达性与 `UIDVALIDITY`；
- 成功返回 `{ ok: true, mailboxes_checked, message }` 摘要；
- 失败明确 `throw Error`，并按失败场景提供精准中文诊断：
  - 端点已变更未重填密码（直出宿主中文拦截提示）；
  - 认证失败提示核对 Gmail 两步验证 + 16 位应用专用密码 / QQ·163 邮箱授权码（非网页登录密码）；
  - HTTP 代理返回 `403` / `405` 拒绝 993 隧道时提示改用 SOCKS5 代理或开启 TUN 模式；
  - 配置文件夹不存在时列出服务端实际可用文件夹供参考。

---

## 6. 隐私告知、来源级 MCP 默认隐藏与权限预览（PR-1 / PR-2）

详细存储与拦截契约以 [desktop.md §5.4](desktop.md#54-来源级-mcp-可见性开关pr-1-已落地) 为准，此处明确邮件场景联动要求：

1. **本地正文持久化告知**：已同步邮件正文默认永久保存在本地 SQLite 中（不自动删除）；用户可在「设置 → 通用 → 数据保留与存储清理」按需开启归档/已忽略实体超期自动清理。
2. **默认不对本地 MCP 暴露（零内容与独立活动水位泄露）**：
   - 首次绑定声明 `permissions.imap != nil` 的新 `source_key`、重装恢复已卸载（`tombstoned`）IMAP 来源，或既有非 IMAP 来源经升级重授权首次新增声明 `permissions.imap` 时，宿主在事务内将其原子加入 `app_settings` 的 `mcp_excluded_source_keys`（零 Schema v5 变更）；
   - 卸载实例后来源进入 `tombstoned` 状态时**保留**其排除记录，防止历史邮件在卸载后意外暴露给外部 AI 客户端；
   - 外部 MCP 拦截与诚实边界与 [desktop.md §5.4](desktop.md#54-来源级-mcp-可见性开关pr-1-已落地) 保持完全一致：`entity_list` / `entity_get` / `entity_triage` / `message_get` 对被排除来源返回空列表或与不存在完全一致的 `not_found`，不泄露任何正文、实体、消息或存在性；`event_list` 与 2 个资源（`resources/read` 的 `postperch://inbox`、`postperch://events`）及 SSE 订阅推送（`notifications/resources/updated`，读排除集失败时 fail-closed 不推送）均严格按 `mcp_excluded_source_keys` 过滤——仅隐藏来源同步/分拣/已读时 `events`、`latest_seq`、`next_after_seq` 与 2 个资源的 `latest_seq` 均无变化且产生 0 次订阅推送，同时诚实保留单表全局 `seq` 跳号与正数 `after_seq` 落入全局清理窗口时的 `pruned_through_seq` 兼容语义；
   - 用户可在插件详情页通过「允许本地 MCP（AI 客户端）检索此来源内容」开关按需显式放开或重新隐藏。
3. **安装 / 重授权权限预览块**：
   - 当 Manifest 声明 `permissions.imap` 时，权限审查弹窗新增「只读 IMAP 邮箱接入」区块，清晰展示：目标服务器域名、端口、仅只读协议承诺（`EXAMINE` + `BODY.PEEK`，不标记已读/不删改）、已同步正文默认本地永久保存提示，以及默认不向本地 MCP 暴露提示。

---

## 7. 分期交付计划与强制验收门禁清单

### 7.1 3-PR 交付计划

| PR | 范围 | 退出门禁 |
|---|---|---|
| **PR-0：文档与契约先行（已合入 `#44`）** | 新增本文档 `docs/specs/imap-source.md`；同步更新 `docs/specs/moejs-plugins.md`、`docs/specs/desktop.md`、`docs/index.md`（及最小同步 `docs/architecture.md`） | 仅改 `docs/**`；`git diff --check` 零告警；相对链接与 `#anchor` 零死链；五份文档（`docs/specs/imap-source.md`、`moejs-plugins.md`、`desktop.md`、`docs/index.md`、`docs/architecture.md`）字段名/上限/版本号/状态标注 100% 一致 |
| **PR-1：宿主只读 `host.imap` + 来源级 MCP 隐私开关（已合入 `#45`）** | `go.mod` 引入 `go-imap/v2 v2.0.0-beta.10` + `go-message v0.18.2` + `go-sasl v0.0.0-20241020182733-b788ff22d5a6` 及更新 `THIRD_PARTY_NOTICES`；`manifest.go` 新增 `permissions.imap` / `ApprovedIMAPEndpoint` / `IMAPCredentialBoundEndpoint`；`netguard.go` + `system_proxy.go` 新增 `DialGuardedTLS` + `imaps` Fake-IP + SOCKS 优先代理 + HTTP(S) `CONNECT`；`hostapi.go` + `imap_host.go` 实现两阶段协议白名单（认证握手 + 只读薄包装）、3 原语、`BODYSTRUCTURE` 护栏（零 `BODY.PEEK[]` 回退）、`x/net/html` 纯文本提取、元数据/正文预算、`countingConn`、`context.AfterFunc` 断连与 `Redactor` 补全；`store`/`mcpserver`/`ui` 实现来源级 MCP 隐藏开关与权限预览 UI | 全量纯 Go 门禁 + `-race` + TS MCP 互操作 + 下述 §7.2 全部 PR-1 强制自动化门禁通过 |
| **PR-2：官方 `postperch.imap-source v1.0.0` 插件（已落地）** | 新增 `apps/desktop/plugins/official/imap-source/imap-source.ts` 并注册官方目录（第 4 款官方内置非预装插件）；实现多文件夹 `UIDVALIDITY + initialized + last_uid`、默认 `single`/可选 `thread`（同批每线程最多 1 条 + 批前现查 `host.entities.lookup`）、`internal_date` 精筛、3 种 `kind_labels`、附件清单、按实际序列化字节动态拆批、中文 `testConnection()`；补齐 `scheduler` 集成测试与 `ui` E2E 测试并完成文档状态终核 | 全量纯 Go 门禁 + `-race` + TS MCP 互操作 + `build-macos.sh --verify-binary` + 下述 §7.2 全部 PR-2 强制自动化门禁通过 |

### 7.2 强制自动化验收门禁清单（零外网依赖，离线内存 `imapserver` 闭环）

- **PR-1 宿主强制门禁**：
  1. **水位初始化与空箱增量 6 场景**：① 省略 `after_uid` 且无 `since_date`（`initial_lookback_days == 0`）仅立水位、返回 0 封；② 省略 `after_uid` 且有 `since_date`、窗口内 0 封时 `watermark_uid` 仍等于 `baselineMaxUID` 不归零；③ **空箱初始化（省略 `after_uid` 得到 `last_uid = 0`）后首次收到 UID 1 新邮件，次轮显式传入 `after_uid: 0` 准确拉取 UID 1 不漏收**；④ 服务端省略 `UIDNEXT` 时回退 `UID SEARCH ALL` / `ESEARCH RETURN (MAX)` 正确获取基准；⑤ 增量模式（显式 `after_uid >= 0`）`UID SEARCH UID <after_uid+1>:*` 服务端返回最大旧 UID 时宿主无条件过滤 `uid > after_uid`；⑥ 增量或首次截断（`truncated: true`）时 `watermark_uid` 按规范推进且次轮续传不漏封。
  2. **`imaps` TUN Fake-IP 放行与拦截**：开关开启且目标为已审批 `ApprovedIMAPEndpoint` 域名解析至 `198.18.0.0/15` 时走 Implicit TLS 放行；开关关闭、非审批域名、原始 IP 字面量或混合私网 IP 解析均拦截。
  3. **SOCKS 优先代理与 HTTP/HTTPS `CONNECT` 护栏**：同配 `SOCKSProxy` + `HTTPSProxy` 时优先 SOCKS；遵守 `ExceptionsList`；手动代理拒绝 userinfo；**同时测试 HTTP 代理与 HTTPS 代理的 `CONNECT` 响应头超 `16 KiB` 被拒以及精确 `16 KiB`（`16384` 字节）边界通过**；`403`/`405`/`407` 返回精准诊断；HTTPS 代理 TLS-over-TLS 走通。
  4. **≤ 1s 断连与 R01 Teardown 零写字节**：阻塞读期间触发取消/`Disable`/`Pause`/超时，`<= 1s` 内打断连接；断言进入 `Call` defer teardown（`invalidateRun` 后）向底层连接写入字节数严格等于 `0`。
  5. **两阶段协议命令 Transcript 白名单断言**：记录离线 `imapserver` 收到的全部命令序列，断言每条命令均属于「认证握手白名单（`CAPABILITY` / `LOGIN` 或 `AUTHENTICATE PLAIN` / `ID`）∪ 认证后只读白名单（`CAPABILITY` / `LIST` / `EXAMINE` / `UID SEARCH` / `UID FETCH ... BODY.PEEK[...]` / `LOGOUT`）」，严禁出现 `SELECT`、`STORE`、`EXPUNGE`、`APPEND`、`COPY`、`MOVE`、`CREATE`、`DELETE`、`RENAME` 或任何非 `PEEK` 的 `BODY[`，并断言服务端支持 `ID` 时 `ID` 在认证后、`EXAMINE` 之前发送且携带 `buildinfo` 派生版本。
  6. **解析炸弹、Fuzz、严格零附件传输与字节/元数据硬上限**：`BODYSTRUCTURE` / `LIST` / `SEARCH` fuzz 测试；构造嵌套深度 `> 16`、总 part 数 `> 256` 的恶意 `BODYSTRUCTURE` 断言安全降级（`body_text: ""` / `body_source: "none"` / `body_truncated: true`）不崩溃；**构造 `BODYSTRUCTURE` 缺失且含小体积二进制附件的邮件，断言零 `BODY.PEEK[]` 整封回退、二进制附件网络传输 0 字节且安全降级并标 `body_truncated: true`**；验证正常邮件二进制附件 part 收到 0 次 `FETCH`；单 part `> 512 KiB` 拒拉；底层 `countingConn` 累计读超 `6 MiB` 立即中断报错；验证非正文元数据超限截断（`subject > 1 KiB`、地址总数 `> 64`、单头值 `> 1 KiB`、附件 `> 32` / `filename > 256 B`）及聚合正文 `<= 1 MiB` 护栏在 `moejs` 32 MiB 预算内无 OOM。
  7. **凭据-端点强绑定**：修改 `imap_host` 或 `imap_port` 且未同步重填 `imap_password` 时，拨号前直接拦截并返回中文提示，断言目标服务器实收 TCP 连接数为 `0`；验证 `SecretRef` 变更视为重新绑定；验证 Keychain 写入失败时不更新 `IMAPCredentialBoundEndpoint`；重新成功保存 `imap_password` 后刷新绑定为 `"<host_lower>:<port>"` 并正常建连。
  8. **全出口脱敏与 `DebugWriter` 禁用**：构造含 `\` 与 `"` 的密码及 SASL `PLAIN` 载荷，断言所有错误、日志、KV、消息与返回值中原文、quoted-string 转义形态与 SASL `PLAIN` Base64（含/不含 padding）均脱敏为 `[REDACTED]`，且未启用 `DebugWriter`。
  9. **来源级 MCP 隐藏 5 工具拦截与 `event_list` 专项测试**：声明 `permissions.imap` 的新来源首次绑定自动加入 `mcp_excluded_source_keys`；`entity_list` / `entity_get` / `entity_triage` / `message_get` 对被排除来源返回空列表或与不存在完全一致的 `not_found`（不泄露任何正文、实体、消息或存在性）；卸载 `tombstoned` 后保留排除记录；显式打开开关后 5 工具正常可见。其中 `event_list` 绝不返回隐藏来源事件载荷，并专项覆盖三组用例：① 仅隐藏来源产生事件时 `events == []` 且 `latest_seq` / `next_after_seq` 均无变化；② 可见与隐藏来源事件交错时仅返回可见事件（保留原 `seq`）且游标正确推进；③ 清理后查询四子场景（`visible_latest_seq > 0`；`visible_latest_seq == 0` 且 `after_seq == 0` 返 `pruned_through_seq = 0, gap_detected = false`；`visible_latest_seq == 0` 且 `0 < after_seq < global_pruned_through_seq` 返 `pruned_through_seq = global_pruned_through_seq, gap_detected = true`；**`visible_latest_seq == 0` 且 `after_seq > 0 && after_seq >= global_pruned_through_seq`（如 `100` / `120`）返 `pruned_through_seq = 0, gap_detected = false`**）。
- **PR-2 插件与端到端强制门禁**：
  1. `scheduler` 集成测试覆盖多文件夹 `UIDVALIDITY + initialized + last_uid`、`UIDVALIDITY` 变更重置、空箱初始化（`last_uid = 0`）后收到 UID 1 不漏收、`internal_date` 窗口精筛、Gmail 多标签同一封邮件 `external_id` 去重、恶意相同 `Message-ID` 防抢注、默认 `single` 建模、**`thread` 模式三组专项用例（① 同批新线程多封邮件按每线程最多 1 条自动切分顺序提交、零 CAS 回滚；② 同批已有线程多封新回复按线程切分并批前现查顺序追加；③ 线程已有历史邮件 A、B（`seq = 2`），另一文件夹同批拉到旧邮件 A 与新邮件 C 时，自动按线程切分顺序提交：A 幂等去重跳过、下批重查真实状态后 C 正常追加、最终 `seq = 3`、检查点正确推进且零 CAS 回滚）**、**极端转义膨胀输入（50 封含大量双引号/反斜杠及长头/附件邮件）下按序列化字节自动拆批、单批 `< 1.5 MiB` 零超限、32 MiB 零 OOM 且 50 封零漏信**、`22s` 软超时续传、HTML 纯文本零追踪像素排版与附件清单、只读 `testConnection()` 中文诊断；
  2. `ui` E2E 测试覆盖官方目录导入 `postperch.imap-source`、权限预览「只读 IMAP 邮箱接入」块、安装默认 MCP 隐藏开关联动、以及 3 种 `kind_labels`（`直达邮件` / `订阅通讯` / `自动通知`）来源快捷筛选条验证；
  3. 完整运行纯 Go 门禁、`-race`、独立 `testdata/ts-interop` 互操作测试与 `build-macos.sh --verify-binary`。

### 7.3 实机手工冒烟清单（推荐点验，非 CI / PR 合并阻塞门禁）

由于自动化测试与 CI 严禁依赖外网或真实个人邮箱凭据，以下实机联调为 **PR-2 合并后 / 发版前推荐执行的手工点验清单**（如实记录点验结果，**不作为阻塞自动化 CI 或 PR 合入的强制门禁**）：

- 抽样实测 1–2 个真实受支持邮箱（如 Gmail 2SV 应用专用密码、QQ 邮箱或 163 邮箱授权码）的「官方目录导入 → 权限预览 → `testConnection` → 首次回看同步 → 增量拉取 → 验证远端未读状态未被改写 → 验证默认 MCP 不可见 → 手动切换 MCP 可见开关」全流程。
