# PostPerch Desktop 正式规格

> **状态**：已定稿并持续随实现同步。M0–M5 纯 Go 底座（`PR-1a`–`PR-5`）、M6-1 官方插件目录与受控代理/枚举 UI（`PR #25–#29`）、阶段 A 解耦与稳定性加固（`PR-A1`/`PR-A2` #30–#31）、阶段 B 一等事项实体模型、`github-source v1.2.0` 与异步单飞实体收件箱 UI（`PR-B1`–`PR-B3`），以及阶段 C 全部四步——`PR-C1`（Schema v5 FTS5 中英文全文搜索、UI 人工多选批量分拣与受控数据保留清理）、`PR-C2`（`host.crypto.hasHmacSecret`、已发 POST 后 `redirect_blocked` 语义对齐、可选凭据 UI 标识与官方 Target 插件 `postperch.webhook-target v1.0.0`）、`PR-C3`（官方 Source 插件 `postperch.rss-source v1.0.0`）与 `PR-C4`（自包含 `apps/desktop/testdata/ts-interop/` 夹具、单栈 CI 切换、旧版 TS 栈正式退场与全仓文档单栈化收口）——以及邮件接入路线 1（`PR-0` `#44` 契约、`PR-1` `#45` 宿主只读 `host.imap` + 来源级 MCP 隐私开关、`PR-2` 官方 `postperch.imap-source v1.0.0`）均已落实。Sunset Gate 已正式达成，当前仓库为纯 Go Desktop 单栈架构，四款官方内置非预装业务插件（`github-source v1.2.0`、`imap-source v1.0.0`、`rss-source v1.0.0`、`webhook-target v1.0.0`）全部就位。
> **当前版本**：`apps/desktop/VERSION` 为 `0.0.1-dev.0`（暂不创建 Tag、GitHub Release 或公开发布；M0-B 初始立项基线为 `bc2075fdc9ee9c49cc6f5e0cd9504a7344ea28b8`）。
> **关联文档**：插件宿主与安全沙箱细则见 [moejs 全插件化底座规格](moejs-plugins.md)；产品版本治理见 [版本管理与发布说明](../release.md)；单栈架构与开发门禁见 [架构说明](../architecture.md) 与 [开发与验证指南](../development.md)。

## 章节导览

1. [产品定位、锁定技术栈与能力对照](#1-产品定位锁定技术栈与能力对照)
2. [目录边界、工具链隔离、版本派生与 TS 旧栈治理](#2-目录边界工具链隔离版本派生与-ts-旧栈治理)
3. [总体架构、唯一核心所有权与系统生命周期](#3-总体架构唯一核心所有权与系统生命周期)
4. [Desktop 独立 SQLite Schema、事务纪律与核心状态机](#4-desktop-独立-sqlite-schema事务纪律与核心状态机)
5. [外部 MCP 安全边界与调用者权限矩阵](#5-外部-mcp-安全边界与调用者权限矩阵)
6. [MyGo 原生 UI 规范与人机协作不变量](#6-mygo-原生-ui-规范与人机协作不变量)
7. [资源基线、验收阈值与第三方声明归属](#7-资源基线验收阈值与第三方声明归属)
8. [已批准的总分期路线（3 批 11 个 PR）](#8-已批准的总分期路线3-批-11-个-pr)

---

## 1. 产品定位、锁定技术栈与能力对照

PostPerch Desktop 是面向 macOS 的纯 Go 单二进制原生桌面应用，集「单一权威核心存储与状态机、统一 `moejs` 插件宿主运行时、Paper · Sky 原生收件箱 UI、受控本地回环 MCP 服务端」于一体，消除进程分裂并彻底去除 Node.js 运行时打包依赖。

### 1.1 锁定技术栈与依赖版本

| 层次 | 锁定选型与精确版本 | 关键硬约束 |
|---|---|---|
| **语言与编译工具链** | Go `1.27.3` | 强制 `CGO_ENABLED=0`、`GOTOOLCHAIN=auto`；不引入 CGO 依赖 |
| **原生 UI 与系统能力** | `github.com/egoist/mygo@v1.0.0-beta.2` | Signals 保留树；内置窗口、菜单栏 Tray、`Secrets`、`Power`、登录自启 |
| **插件脚本引擎** | `github.com/MoeForge/moejs@v0.2.0-alpha.3` | 纯 Go 解释器；启动与测试断言 `moejs.JITEnabled() == false` |
| **本地数据库** | `modernc.org/sqlite@v1.64.0` | 纯 Go SQLite 驱动，连接 DSN 强制启用 WAL/FULL/FK/busy_timeout |
| **外部 MCP 服务端** | `github.com/modelcontextprotocol/go-sdk@v1.9.1` | 仅本地回环 Streamable HTTP，默认关闭 |
| **非 UTF-8 字符集解码** | `golang.org/x/text@v0.45.0` | 供宿主 `host.text.decode` 支持 GBK / GB18030 / Shift_JIS / ISO-8859-1 等 |
| **环境变量代理与 `NO_PROXY` 解析** | `golang.org/x/net@v0.59.0` | 供 `internal/plugins/system_proxy.go` 经 `golang.org/x/net/http/httpproxy` 解析环境变量代理与 `NO_PROXY` 规则及 `idna` 域名规范化；HTTP/HTTPS/SOCKS5 代理传输由 Go 标准库 `net/http.Transport` 配合 `http.ProxyURL` 实现（PR-1 宿主 IMAP 同步复用既有 `golang.org/x/net/html` 纯文本提取与 `golang.org/x/net/proxy` SOCKS5 拨号，零额外引入） |
| **只读 IMAP 客户端与 MIME 解析（PR-1 已落地）** | `github.com/emersion/go-imap/v2@v2.0.0-beta.10`（MIT）<br>`github.com/emersion/go-message@v0.18.2`（MIT）<br>`github.com/emersion/go-sasl@v0.0.0-20241020182733-b788ff22d5a6`（MIT） | 纯 Go 保持 `CGO_ENABLED=0`；供宿主 `host.imap` 协议级只读白名单薄包装（`imapclient` + 离线单测用内存 `imapserver`）、SASL PLAIN 认证与流式 MIME / RFC 2047 邮件头解码；配套 PR-2 官方 `postperch.imap-source v1.0.0` 插件已落地，详细契约见 [imap-source.md](imap-source.md) |

### 1.2 能力与行为对照表（零假功能红线）

> **硬红线**：任何未在核心或宿主层具备真实能力的特性，严禁出现在界面、菜单栏或文案中（禁止虚构未读红点数字、禁止前端全量翻页拼凑搜索或计数、禁止用特殊标签冒充收藏）。

| 分类 | 能力与行为范围 |
|---|---|
| **保持与 TS 相同语义的行为** | • `message_create` 按 `(source_id, external_id)` 直接去重返回 `deduplicated: true`，不比较新旧消息内容<br>• 固定 3 位毫秒 UTC 时间戳（`2006-01-02T15:04:05.000Z`）与 `(received_at DESC, id DESC)` 文本键集分页<br>• `delivery_id` 目标按剩余尝试次数重试 vs `unknown` 目标不自动重试、`max_attempts` 上限与错误码<br>• 迟到 `delivery_report` 遇已过期租约时先提交过期结算及 Outbox 事件再返 `claim_not_active`<br>• 收件箱 5 分组（待分拣 / 跟进中 / 已归档 / 已忽略 / **Agent 忽略**）+ 可叠加「仅未读」与来源/标签筛选<br>• 打开消息不自动标为已读；无损标签保护；外发幂等 `request_id` 持久化恢复与 `unknown` 二次确认<br>• Paper · Sky 亮色视觉色板与防误操作护栏（对齐 [PostPerch v0.4 规格](postperch-v0.4.md)） |
| **Desktop 主动强化的行为** | • **唯一核心所有权**：原生 UI 与内置插件进程内直调 Go Application Service，单实例常驻菜单栏<br>• **一等事项实体（`sources` / `entities`）与分拣联动矩阵（Schema v4→v5）**：`entities` 作为分拣/已读/标签/摘要唯一真源，支持 7×4 上游观测分拣联动（含可选 `auto_archive_on_terminal`、静默快照零副作用、`system` 内部状态机身份）、跨重装原子来源恢复与 `human_dismiss_protected` 防多步绕过保护<br>• **中英文全文搜索（Schema v5 FTS5）**：基于 `entity_search_docs` 稳定 `doc_id` 映射表 + `entity_search_fts`（FTS5 `trigram`），全部 7 处实体写路径事务内强一致维护；`>=3` rune 词项走双引号纯字面短语防语法注入，`1–2` rune 短词走字面量子串匹配，多词 `AND` 并与分组/来源/未读/标签筛选及键集分页无缝组合（同时覆盖 UI 与 MCP `entity_list`）<br>• **UI 人工多选批量分拣（仅限人工，不暴露 MCP）**：单 `BEGIN IMMEDIATE` 事务按锁定的 `{entity_id, expected_revision}` 逐项校验（仅 `triage_conflict`/`not_found` 记入部分失败，任何 SQL/FTS/事件写错或取消整批回滚），与标签筛选面板互斥收起守住 `900×600` 高度预算<br>• **受控数据保留与清理**：默认自动保留 30 天事件日志（至少保留 5,000 条实际记录），超期归档/已忽略实体老化清理默认关闭可按需开启；全程 `foreign_keys = ON` 破环微批删除并严格保护待分拣/跟进中/未决交付项；事件连续前缀清理单调推进 `events_pruned_through_seq` 并在 `event_list` 声明 `gap_detected`<br>• **原子分拣保护与三态补丁**：写事务内严格按人工保护/`human_dismiss_protected` → `triage_revision` CAS → `based_on_seq` 顺序校验；区分 `preserve`/`clear`/`set`；冲突返最新快照且确认覆盖仍走 CAS<br>• **交付目标强绑定（R5-a / R5-b）**：`target_configs` tombstone 软删 + 不可复用 `instance_id` + 事务内单调递增 `config_revision` + 持久化单调「可能已发送」事实 `send_attempted`<br>• **高精度 JSON 等价校验**：`delivery_report` 重复/冲突载荷与空写幂等保留大整数精度（防 `float64` 精度丢失）<br>• **外部 MCP 默认关闭与最小权限**：独立高熵 Bearer Token、轮换即断旧 SSE、仅 5 工具（`entity_list`/`entity_get`/`entity_triage`/`message_get`/`event_list`）与 2 资源 URI 白名单<br>• **统一 `moejs` 插件宿主**：静态 Manifest 预审 + SHA-256 哈希绑定授权、IP 级 SSRF、R2-a 宿主受控解压与全出口脱敏<br>• **桌面系统能力**：登录自启（第一期底座必选）、`Power.OnResume` + `KeepRunning` 休眠保活、编译期生产/开发凭据隔离 |
| **明确停止支持或破坏性变更的能力** | • **破坏性独立 Desktop Schema（无旧 TS `v1` 导入）**：PostPerch 此前未投入真实使用，Desktop 从头建立独立数据目录与干净 Schema，**不实现旧 TS `v1` SQLite 数据库导入或双向共写**<br>• **取消直连 SQLite 的 `stdio` MCP**：杜绝多进程争抢写锁及分裂 EventBus / 租约闹钟（若远期确有需要，仅允许极薄的 `stdio → local HTTP` 代理）<br>• **取消外部 Agent `override_human`**：外部 MCP 工具白名单彻底排除 `override_human`，且不向外部 Agent 暴露 `message_create`、`message_set_read`、`delivery_create`、`delivery_claim`、`delivery_report` 或任何批量写工具 |
| **已完成的四款官方业务插件与延后能力** | • 官方插件目录四款官方内置非预装业务插件已全部就位：`postperch.github-source v1.2.0`（[github-source.md](github-source.md)）、`postperch.imap-source v1.0.0`（[imap-source.md](imap-source.md)）、`postperch.rss-source v1.0.0`（[rss-source.md](rss-source.md)）与 `postperch.webhook-target v1.0.0`（[webhook-target.md](webhook-target.md)）；Sunset Gate 已正式达成，旧版 TS 栈已于阶段 C `PR-C4` 正式退场并保留自包含 `apps/desktop/testdata/ts-interop/` 互操作夹具（底座验收继续使用外置 Canary 插件夹具）<br>• 后续延后能力：GitHub 私有仓隔离、插件市场与在线 npm 安装、深色模式、多语言、精准未读数字红点角标、收藏、自主无人值守常驻分拣 Agent、自动更新、Windows / Linux 分发、SQLite 在线备份与恢复 UI、正式发布 Tag / GitHub Release |

---

## 2. 目录边界、工具链隔离、版本派生与 TS 旧栈治理

### 2.1 目录布局与工具链隔离规范

Desktop 纯 Go 模块固定位于 `apps/desktop/`（不含生产态 Node 依赖），仓库已于 `PR-C4` 完成旧版 TS 栈退场，当前仅保留：

- `apps/desktop/`：纯 Go 桌面应用源码、内嵌官方单文件插件（`apps/desktop/plugins/official/`）、外置 Canary 测试夹具（`apps/desktop/testdata/canary/`）与独立 TS MCP SDK 互操作夹具（`apps/desktop/testdata/ts-interop/`，含锁定 `@modelcontextprotocol/sdk@1.32.2` 与 `pnpm@12.23.0` 的 `package.json` + `pnpm-lock.yaml`）；
- `.gitignore`：覆盖 `node_modules/`（含 `apps/desktop/testdata/ts-interop/node_modules/`）、`apps/desktop/build/` 与 `*.app/`，防止本地编译产物、依赖目录与签名包意外入库。

**Go 质量门禁约定**：

- 仓库配置的单栈桌面端 CI 工作流 [`.github/workflows/desktop-ci.yml`](../../.github/workflows/desktop-ci.yml) 拆分为纯 Go 门禁 job **`desktop-go-pure`**（零 Node / 零 `node_modules`）与真实 TS SDK 互操作 job **`desktop-mcp-ts-interop`**（基于 `apps/desktop/testdata/ts-interop/pnpm-lock.yaml` 与 `POSTPERCH_REQUIRE_TS_INTEROP=1` 强门禁，SDK 探测严格限定 2 级：`POSTPERCH_MCP_SDK_DIR` → `apps/desktop/testdata/ts-interop/node_modules`）。
- 凡涉及 `apps/desktop/` 的 PR，合入前必须在本地与 CI 通过双洁净环境门禁：
  ```bash
  # 环境 A：纯 Go 洁净门禁（零 node_modules）
  cd apps/desktop
  GOTOOLCHAIN=auto go mod verify
  gofmt -l .                                  # 必须输出为空
  GOTOOLCHAIN=auto CGO_ENABLED=0 go vet ./...
  GOTOOLCHAIN=auto CGO_ENABLED=0 go vet -tags postperch_dev ./...
  GOTOOLCHAIN=auto CGO_ENABLED=0 go tool mygo vet
  GOTOOLCHAIN=auto CGO_ENABLED=0 go test -count=1 ./...
  GOTOOLCHAIN=auto CGO_ENABLED=1 go test -race -p 2 -timeout 15m -count=1 ./...
  GOTOOLCHAIN=auto CGO_ENABLED=0 go test -tags postperch_dev -count=1 ./internal/buildinfo ./internal/secrets ./internal/application
  ./scripts/build-macos.sh --print-version

  # 环境 B：独立 testdata/ts-interop SDK 强校验（缺失依赖直接硬失败）
  (cd testdata/ts-interop && pnpm install --frozen-lockfile)
  POSTPERCH_REQUIRE_TS_INTEROP=1 GOTOOLCHAIN=auto CGO_ENABLED=0 go test -v -count=1 ./internal/mcpserver -run '^TestRealTypeScriptMCPClientInterop$'
  POSTPERCH_REQUIRE_TS_INTEROP=1 GOTOOLCHAIN=auto CGO_ENABLED=0 go test -v -count=1 ./internal/ui -run '^TestM5FullBaseEndToEndAcceptance$'
  ```

### 2.2 桌面端自有版本源与派生注入

遵循 [版本管理与发布说明](../release.md) 的版本治理原则，桌面端以独立版本文件作为全仓唯一权威版本源：

- **桌面端唯一权威版本源**：[`apps/desktop/VERSION`](../../apps/desktop/VERSION)（单行合法 SemVer 2.0.0，结尾换行；当前为 `0.0.1-dev.0`）。生产代码与纯 Go 测试零 Node.js 依赖。
- **禁止硬编码版本**：严禁在 `apps/desktop/mygo.json`、Go 源码或 MCP `Implementation.Version` 中硬编码 `0.1.0` 等伪版本号；**`apps/desktop/mygo.json` 明确不写 `version` 字段**（由 `internal/buildinfo/buildinfo_test.go` 单测强约束）。
- **派生注入机制**：
  1. **Go 运行时版本**：[`apps/desktop/scripts/build-macos.sh`](../../apps/desktop/scripts/build-macos.sh) 以纯 POSIX / macOS `/bin/bash 3.2` 直接读取 `apps/desktop/VERSION` 并校验 SemVer，通过 `-ldflags "-X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.ProductVersion=postperch.version=<semver> -X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.CommitSHA=<sha> -X github.com/egoist/mygo.packageVersion=<semver>"` 注入二进制，统一供应 MCP `Implementation.Version`、`--version` 输出、诊断页面与宿主元信息；未注入（如裸 `go test`）时回退为 `0.0.0-dev`（`buildinfo.DevFallbackVersion`），并在 `build-macos.sh --verify-binary` 中拦截生产构建遗漏。
  2. **macOS Bundle 版本映射**：`apps/desktop/mygo.json` 不含 `version` 字段；`build-macos.sh` 将 `apps/desktop/VERSION` 派生为纯数字 `SHORT_VERSION`（`MAJOR.MINOR.PATCH`，如 `0.0.1`）经 `-version "${SHORT_VERSION}"` 传给 `go tool mygo build` 写入 `CFBundleShortVersionString` / `CFBundleVersion`，同时经 `plutil` 在 `Info.plist` 的 `CFBundleGetInfoString` 中完整保留全量 SemVer（如 `0.0.1-dev.0`）。
  3. **发布红线**：未获明确批准前保持 `0.0.1-dev.0`，严禁创建 Git Tag、GitHub Release 或执行公开发布。

### 2.3 TS 旧栈维护冻结与退场条件

1. **历史维护冻结期（`PR-1a`–`PR-C3`）**：自 `PR-1a` 合并起，早期 TS 原型栈进入维护冻结，仅保持基线绿灯、不再同步追加 Desktop 新特性。
2. **Sunset Gate 正式达成与退场完成（`PR-C4`）**：M5 底座 `.app` 与全部三款官方业务插件（`postperch.github-source v1.2.0`、`postperch.webhook-target v1.0.0`、`postperch.rss-source v1.0.0`）均已通过验收合入 `main`，Sunset Gate 全部条件正式达成；`PR-C4` 已按授权移除旧版 TS 栈代码与根配置文件，将真实 `@modelcontextprotocol/sdk` 互操作测试迁移至自包含 `apps/desktop/testdata/ts-interop/` 夹具，并保留 `docs/specs/postperch-v0.1.md`～`v0.4.md` 为历史归档参考规格。

---

## 3. 总体架构、唯一核心所有权与系统生命周期

### 3.1 唯一核心所有权架构

```text
MyGo Native UI (Paper · Sky) ─────┐
                                  ▼
moejs 插件宿主 & 实例调度器 ──▶ Go Application Service（唯一权威核心）
                                  ▲         │
本地回环 HTTP MCP（默认关闭）──────┘         ├── 纯 Go SQLite（独立 Desktop Schema / 单写者 / BEGIN IMMEDIATE）
                                            ├── 进程内 EventBus（释放写锁后逐监听器独立 recover 隔离广播）
                                            ├── 租约单闹钟（绑定 mygo.Power.OnResume）
                                            └── 凭据服务（编译期隔离：生产强制 mygo.Secrets）
```

- **单一所有者**：PostPerch Desktop 进程是数据库、EventBus、租约闹钟与插件调度器的唯一所有者。原生 UI 与内置插件全部进程内直调 Go Application Service，外部 MCP 关闭时应用 100% 正常工作。
- **单实例运行**：二次启动激活已有主窗口，严禁同数据目录下拉起第二个核心实例。
- **常驻菜单栏与优雅退出**：
  - 点击主窗口关闭按钮默认 `PreventDefault()` 并隐藏至 macOS 菜单栏常驻；
  - 菜单栏点击「退出 PostPerch」或收到系统退出信号时，按严格顺序清理：**① 停止插件调度与新领单 → ② 取消/等待在途插件与 Target 交付并调用 `api.Close()` 释放连接 → ③ 停止外部 MCP HTTP 服务并断开所有活跃 SSE 流 → ④ 停止租约单闹钟 → ⑤ 关闭 SQLite 连接并退出**。

### 3.2 应用数据目录隔离

Desktop 使用独立于旧 TS CLI 的本地应用数据目录，且**开发态与生产打包 `.app` 再次隔离**（通过独立的 App Identifier / `PathUserData` 目录区分）：

- 生产打包 `.app`：`~/Library/Application Support/PostPerch/`（示例基准，由正式 Bundle Identifier 决定，开发与生产使用不同 Identifier）。
- 开发态（`mygo dev` / 非生产构建）：独立的开发数据目录（如 `PostPerch Dev`），支持测试通过专用配置指向隔离临时目录。
- 无论开发态还是生产态，均**绝不读取、迁移、覆盖或共写**旧 TS CLI 的 SQLite 数据库。

### 3.3 登录自启、休眠唤醒与后台保活

- **登录自启（第一期底座必选）**：`PR-2a` 接入 MyGo 原生登录自启系统能力，提供幂等的查询与开关接口；`PR-4c` 在「设置 → 通用」提供真实可控开关并与系统状态同步。
- **休眠唤醒与 App Nap 防护**：
  - 租约单闹钟与插件调度器同时订阅 `mygo.Power.OnResume`：系统从休眠唤醒后，租约闹钟**立即**触发一次过期扫描与结算，插件调度器经受控随机抖动（等待网络栈就绪）后恢复定时拉取与待发送检查；
  - 常驻菜单栏且存在活跃插件调度或未决交付时，启用 `mygo.Power.KeepRunning` 防止 macOS App Nap 节流导致租约监控与同步停摆。

### 3.4 开发态与生产态凭据隔离规范

M1 实测确认：签名打包 `.app` 重启读写 macOS Keychain 耗时仅 `9–20 ms` 且无额外弹窗；而 `mygo dev` 默认 ad-hoc 签名在每次重编后都会变更二进制签名标识，导致 macOS 反复弹出 Keychain 授权框（M1 实测 `rev-2`/`rev-3` 重编读取阻塞 `6.2 s`–`12.2 s`）。据此确立以下**编译期硬隔离**规则：

1. **编译期区分（禁止仅靠运行时布尔环境变量）**：
   - 使用 Go build tag 在编译期区分生产构建（默认无 `postperch_dev` tag）与非生产开发构建（`-tags postperch_dev`）。
2. **生产构建强制 `mygo.Secrets`**：
   - 生产二进制**仅链接 `mygo.Secrets`（macOS Keychain）实现**，彻底不编译文件凭据后端；即使运行环境中存在 `POSTPERCH_DEV_SECRETS_FILE` 也必须**彻底忽略或显式拒绝**，绝不读写本地明文/文件凭据。
3. **非生产开发构建护栏**：
   - 日常开发优先推荐配置免费 Apple Development 证书（Xcode `Settings > Accounts > Manage Certificates`），保持 `mygo dev` 签名身份稳定从而无弹窗使用真实 Keychain；
   - 未设置 `POSTPERCH_DEV_SECRETS_FILE` 时，非生产构建默认仍使用 `mygo.Secrets`，若 Keychain 调用失败**必须显式报错，严禁静默降级到文件存储**；
   - 显式设置 `POSTPERCH_DEV_SECRETS_FILE` 指向本地开发凭据文件时，读写前必须执行 `os.Lstat` 校验：**拒绝符号链接**，且文件权限不得宽松于 `0600`（`mode & 0o077 != 0` 直接报错拒绝）；创建新文件必须以 `0600` 权限落盘。

---

## 4. Desktop 独立 SQLite Schema、事务纪律与核心状态机

### 4.1 破坏性独立 Desktop Schema（v5）与有序迁移校验

由于 PostPerch 此前未投入真实生产使用，Desktop 从头建立干净的独立 SQLite Schema（当前 **`SupportedSchemaVersion = 5`**，文件头身份标识 `PRAGMA application_id = 0x50504431` 即 ASCII `"PPD1"`，仅服务 Desktop 独立库，不兼容旧 TS `v1` 库）：

- **版本、身份校验与单事务有序迁移（`v1 → v2 → v3 → v4 → v5`）**：打开数据库时先走只读快速路径检查 `PRAGMA user_version`、`PRAGMA application_id` 与 v5 结构/必需索引（`idx_entities_head_message_id`、`idx_pending_dispatches_message_id`），无需迁移且索引齐备时跳过冷启 `BEGIN IMMEDIATE` 与全表行级扫描；仅在建库、版本迁移或补建缺失 v5 FK 索引时进入单个 `BEGIN IMMEDIATE` 事务，迁移期绝不发出业务事件、推进原水位或触发历史交付：
  1. **版本越界拒绝**：若 `user_version > 5` 或 `user_version < 0`，立即拒绝启动并返回 `unsupported_schema_version`，绝不以低版本代码强行读写高版本库；
  2. **非 Desktop 库拒绝**：若 `user_version ∈ {1, 2, 3, 4, 5}` 但 `application_id != 0x50504431`（包括旧 TS `v1` 数据库），立即拒绝启动并返回 `unsupported_schema`；
  3. **非空 `v0` 库拒绝**：若 `user_version == 0`，要求 `application_id == 0` 且 `sqlite_master` 中不存在任何非 `sqlite_*` 对象（按字面转义下划线 `name NOT LIKE 'sqlite\_%' ESCAPE '\'`），否则立即返回 `unsupported_schema`，杜绝误写陌生数据库；
  4. **v1 / v2 / v3 / v4 → v5 单事务有序无损升级**：按有序迁移表依次执行各版本前置校验、结构升级与后置校验；v3 → v4 阶段两步回填 `sources`、确定性归并存量 `postperch.github-source` 实体并对非 GitHub 消息按 1:1 回填 `entity_key = "msg:" || id`；v4 → v5 阶段建立 `entity_search_docs(doc_id, entity_id UNIQUE, labels_text)`、`entity_search_fts USING fts5(title, content, summary, labels_text, tokenize='trigram')` 与两条 FK 索引（`idx_entities_head_message_id`、`idx_pending_dispatches_message_id`），按 `WHERE e.id > ? ORDER BY e.id ASC LIMIT 500` 键集分批流式回填存量实体并直插双表（`labels_text` 存解码后空格拼接纯文本）；迁移后与显式诊断接口 `SQLiteStore.VerifyIntegrity` 统一经 `verifyDesktopSchemaV5` 核验 `messages.entity_id IS NULL == 0`、`head_message_id` 同实体归属、`messages.source_id == entities.source_key`、`entity_search_docs` 唯一性与双向 1:1 完整性及 `PRAGMA foreign_key_check` 零违例后写 `PRAGMA user_version = 5`；任一步失败整事务回滚。
- **核心与底座表蓝图**（完整 DDL 见 `apps/desktop/internal/store/schema.go`）：

| 表名 | 职责与核心约束 |
|---|---|
| `sources` | （v4 新增）持久逻辑来源身份表：`source_key PRIMARY KEY`、`plugin_id`（未知孤儿为 `''` 不可恢复）、`display_name`（卸载后保留）、`status`（`active`/`tombstoned`）、`bound_instance_id REFERENCES plugin_instances(instance_id)`、`auto_archive_on_terminal`（默认 `0`）、`created_at`、`updated_at`；含 `CHECK((status='active' AND bound_instance_id IS NOT NULL) OR (status='tombstoned' AND bound_instance_id IS NULL))` 与部分唯一索引 `UNIQUE(bound_instance_id) WHERE status = 'active'`。卸载在同事务内先 tombstone 化再删实例；重装恢复在 Phase 2 同事务内条件更新并强制校验 `RowsAffected() == 1` |
| `used_instance_ids` | （v4 新增）已使用/已退役 `instance_id` 永久登记表：`instance_id TEXT PRIMARY KEY`、`created_at TEXT NOT NULL`；v3→v4 迁移时从既有 `plugin_instances`、`sources.source_key`、`messages.source_id` 与历史 `target_configs.plugin_instance_id`（含软删除行）预填充，Phase 1 安装预留时原子校验并写入，卸载或回滚永不删除，杜绝卸载后复用历史 `instance_id` 引发凭据命名空间串读 |
| `entities` | （v4 新增）收件箱一等事项实体表，为分拣、已读、标签与摘要的**唯一真源**：`id PRIMARY KEY`、`source_key REFERENCES sources(source_key)`、`entity_key`（`UNIQUE(source_key, entity_key)`）、`observed_state`、`observed_hash`、`observation_seq`（仅 emit 递增）、`head_message_id REFERENCES messages(id)`、`original_url`（部分索引 `WHERE original_url IS NOT NULL`）、`last_activity_at`（建 `(triage_status, last_activity_at DESC, id DESC)` 等稳定键集索引）、`read_status`、`read_at`、`triage_status`、`triaged_by`（`human`/`agent`/`system`/NULL）、`triaged_at`、`last_human_status`、`human_dismiss_protected`（`0`/`1`）、`triage_revision`、`labels_json`、`summary`、`created_at`、`updated_at` |
| `messages` | 不可变观测快照表。保留不可变正文与元数据列（`id`、`source_id`、`external_id`、`kind`、`title`、`content`、`content_type`、`received_at`、`occurred_at`、`original_url`、`metadata_json`），v4 新增 **`entity_id REFERENCES entities(id)`**、**`change`**（`created`/`terminal`/`revive`/`lifecycle_other`/`update`）与 **`observation_seq`**（`UNIQUE(entity_id, observation_seq)`）；强约束 `UNIQUE(source_id, external_id)`。旧分拣/已读列自 v4 起冻结废弃，**严禁双写**——过渡期 `MessageTriage`/`MessageSetRead` 直接委托给 `EntityTriage`/`EntitySetRead`，`MessageList`/`MessageGet` 与 `DeliveryClaim` 均通过 `JOIN entities` 投影实时分拣/已读/标签/摘要（`MessageList` 仅投影 `m.id = e.head_message_id`） |
| `target_configs` | 交付目标配置与身份表。主键为不可复用 **`instance_id TEXT PRIMARY KEY`**，含 `target_id TEXT NOT NULL`（活跃未软删目标 `target_id` 唯一，经部分唯一索引 `WHERE deleted_at IS NULL` 保障）、`plugin_instance_id`、`destination_meta_json`（非敏感执行策略快照）、`idempotency`（`delivery_id` / `unknown`）、`max_attempts`、**严格单调递增 `config_revision INTEGER NOT NULL`**、**tombstone 软删列 `deleted_at TEXT`**、`updated_at` |
| `deliveries` | 交付任务与状态机记录。含 `id`、`message_id REFERENCES messages(id)`、`target_id`、`request_id UNIQUE`、`status`（`pending`/`claimed`/`delivered`/`failed`/`unknown`）、`attempt_count`、`max_attempts`、`claim_id`、`lease_expires_at`、`finalized_by`、`receipt_json`、`error_json`、`created_at`、`updated_at`；新增强绑定列 **`target_instance_id TEXT NOT NULL REFERENCES target_configs(instance_id)`**、**`config_revision INTEGER NOT NULL`**、**`target_idempotency TEXT NOT NULL`** 以及持久化单调发送事实 **`send_attempted INTEGER NOT NULL DEFAULT 0`** |
| `events` | 同事务 Outbox 事件表（支持按连续历史前缀受控清理）：`seq INTEGER PRIMARY KEY AUTOINCREMENT`、`type`（含 `message.*`、`entity.observed`/`entity.triaged`/`entity.resurfaced`/`entity.read_changed` 与 `delivery.*`）、`recorded_at`、`entity_id`、`source_id`、`target_id`、`payload_json` |
| `resource_watermarks` | 持久化全局及分资源单调高水位表：`resource_key TEXT PRIMARY KEY`、`latest_seq INTEGER NOT NULL DEFAULT 0`、`updated_at TEXT NOT NULL`；与 `events` 写入在同一事务内按资源归属原子推进 `MAX(latest_seq, new_seq)`——**`postperch://events` 随全部事件推进，`postperch://inbox` 随全部 `domain.IsInboxEvent`（`message.*` + `entity.*`）事件推进**，确保跳号或清理删行场景下严格单调不回退 |
| `plugin_instances` | （v2 新增）已安装插件实例与授权记录表：主键 `instance_id`，含 `plugin_id`、`kind`、`display_name`、`artifact_path`、**`approved_sha256`**（制品 SHA-256 哈希绑定）、**`approved_manifest_json`**（静态 Manifest 快照）、**`approval_record_json`**（已授权域名/回环/派生认证绑定记录）、`config_json`（不含明文密钥）、`enabled`、`paused`、`status`、`last_run_at`、`last_error_summary`、`next_run_at`、`created_at`、`updated_at`（详细契约见 [moejs-plugins.md](moejs-plugins.md)） |
| `source_checkpoints` | Source 插件检查点：`instance_id PRIMARY KEY`、`revision INTEGER NOT NULL DEFAULT 0`、`checkpoint_json`、`updated_at`（严格按新 `instance_id` 隔离，与批次提交同事务原子落盘） |
| `plugin_kv` | 按 `instance_id` 强隔离的轻量键值表：`(instance_id, key)` 主键、`value`、`updated_at`（用于 `ETag`/`Last-Modified` 等非关键缓存） |
| `pending_dispatches` | Desktop 本地外发未决意图持久化表：以 `request_id` 为主键，记录 `(message_id, target_id, target_instance_id, created_at, status)`，支持同一 `(message_id, target_id)` 并存多笔独立未决意图与跨重启恢复核对 |
| `app_settings` | （v3 新增）桌面端通用键值设置表：`key TEXT PRIMARY KEY`、`value TEXT NOT NULL`、`updated_at TEXT NOT NULL`；用于持久化桌面级非敏感配置（`network_proxy_mode`、`network_proxy_url`、`network_allow_tun_fake_ip`、`retention_settings`、单调清理水位 `events_pruned_through_seq`，以及 PR-1 已落地的来源级 MCP 隐藏列表 `mcp_excluded_source_keys`，零 Schema v5 变更，严禁存明文凭据） |
| `entity_search_docs` & `entity_search_fts` | （v5 新增）全文搜索稳定整数映射表与 FTS5 虚表：`entity_search_docs(doc_id INTEGER PRIMARY KEY AUTOINCREMENT, entity_id TEXT NOT NULL UNIQUE REFERENCES entities(id), labels_text TEXT NOT NULL DEFAULT '')` 与 `entity_search_fts USING fts5(title, content, summary, labels_text, tokenize = 'trigram')`（`entity_search_fts.rowid == entity_search_docs.doc_id`，`VACUUM` 安全）；仅索引 `entities`（`summary`、`labels_text`）与当前 head 消息（`title`、`content`），由全部 7 处实体写路径事务内强一致维护 |

### 4.2 连接、事务、清理回滚与 EventBus 纪律

1. **每连接 PRAGMA 强制生效**：通过 `modernc.org/sqlite` 连接 DSN 为连接池中的每一个连接统一附加：
   - `_pragma=journal_mode(WAL)`
   - `_pragma=synchronous(FULL)`
   - `_pragma=foreign_keys(ON)`
   - `_pragma=busy_timeout(5000)`
2. **单写者与 `BEGIN IMMEDIATE`（与只读 WAL 快照分离）**：所有写操作以及确需执行惰性过期结算的交付读取统一经进程内单写者互斥锁（`writeMu`）获取连接并显式 `BEGIN IMMEDIATE`。`delivery_get` / `delivery_list` 读前先走 WAL 只读快照检查是否存在到期租约（命中 `idx_deliveries_claimed_expiry`），仅存在到期租约时才升级写锁回收；`message_get`（`SQLiteStore.MessageGet`）采用纯只读 WAL 快照事务（不持有 `writeMu`、不开启 `BEGIN IMMEDIATE`、零写副作用），避免用户点开消息详情时与后台 Source 批量入库事务争写锁。严禁在持锁或写事务内等待 JS 执行、网络 I/O 或 UI 交互。
3. **独立清理上下文回滚（`R1-a`）**：事务中任意错误或调用方 `ctx` 取消时，执行 `ROLLBACK` **严禁复用可能已取消的调用方 `ctx`**，必须使用独立有界清理上下文（如 `context.WithTimeout(context.Background(), 2*time.Second)`）；若 `ROLLBACK` 自身失败，必须通过 `conn.Raw(func(any) error { return driver.ErrBadConn })` 标记并强制丢弃坏连接，防止将处于脏事务状态的连接归还连接池。
4. **固定毫秒 UTC 时间戳**：所有持久化时间字段统一使用 `t.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")`，保证文本字典序与时间序严格等价，彻底消除 RFC 3339 变长小数位导致的分页乱序。
5. **Outbox 同事务落盘与释放锁后异常隔离广播（`F9`）**：
   - 所有状态变更与惰性过期结算必须在同一 SQLite 事务内追加 `events` 记录；事务回滚则既无事件落盘也不广播；
   - `COMMIT` 成功后，必须**同时满足两项强制条件**：① **先释放 `writeMu` 写锁**再投递已提交事件集合至进程内 EventBus（杜绝监听器同步回查/写入导致死锁）；② **逐监听器独立 `recover()` 异常隔离**——无论同步派发还是异步 goroutine 派发，每次监听器调用均须在**实际执行该监听器的 goroutine 的独立函数作用域内**通过 `defer func() { if recovered := recover(); recovered != nil { /* 记录脱敏诊断 */ } }()` 捕获 panic（Go 中直接写 `defer recover()` 无法捕获 panic，且子 goroutine 未捕获 panic 会终止整个进程），确保单个监听器 panic 绝不崩溃进程、不影响已提交结果，且其余监听器仍正常收到事件。

### 4.3 规范化 JSON 深度等价比较归属纠偏

- **`message_create` 直接去重**：延续既有消息幂等契约——遇到已存在的 `(source_id, external_id)` 直接返回已有消息及 `deduplicated: true`，**不比较新旧内容**，也不报错。
- **保留大整数精度的规范化 JSON 深度等价比较**：专门归属于：
  1. `delivery_report` 对已接受的 `finalized_by = "sender"` 同 `claim_id` 终态执行重复/冲突载荷校验（比对 `receipt` 或 `error`）；
  2. 空写幂等校验（判断传入载荷与已存储规范化 JSON 是否语义等价）。
- **数值精度要求**：比较器必须使用 `json.NewDecoder` + `UseNumber()` 解析数值并按精确数值语义规范化（而非反序列化为 `float64`），保证如 `9007199254740992` 与 `9007199254740993` 等超出 IEEE 754 双精度安全整数范围的大整数不被误判为相等。

### 4.4 实体分拣联动矩阵、防绕过人工保护与三态字段补丁（`R6` / 阶段 B）

#### 1. 7×4 观测分拣联动矩阵

- `created` 仅允许用于首次创建实体（初始化 `observation_seq = 1`、`triage_revision = 0`、`read_status = unread`）；
- **静默 `observed` 快照**仅更新 `observed_state`、`observed_hash` 与 `updated_at`，严禁创建无 `head_message_id` 的幽灵实体，绝不改动 `head_message_id`/`last_activity_at`/`read_status`/`triage_status`/`observation_seq`/`triage_revision`，且零事件、零水位推进；
- 发出新观测时按以下矩阵更新所属 `entities`：

| 当前状态（`triage_status / triaged_by`） | `terminal` | `revive` | `lifecycle_other` | `update` |
|---|---|---|---|---|
| **`untriaged`** | 置未读；仅当来源开启 `auto_archive_on_terminal` 且 `triaged_by ∈ {null, system, agent}` 且 `human_dismiss_protected == 0` 时由 `system` 自动归档（`triage_revision +1`） | 置未读 | 置未读 | 置未读 |
| **`triaged`** | **保持跟进中、置未读**（绝不自动归档） | 置未读 | 置未读 | 置未读 |
| **`archived`（human / agent / system）** | 仅追加时间线（不浮现、不置未读） | **`system` 浮现为 `untriaged`、置未读、`triage_revision +1`** | 仅追加时间线 | 仅追加时间线 |
| **`dismissed`（human）** | 仅追加时间线 | **仅追加时间线（永不自动浮现）** | 仅追加时间线 | 仅追加时间线 |
| **`dismissed`（agent）** | 仅追加时间线 | **`system` 浮现为 `untriaged`、置未读、`triage_revision +1`** | 仅追加时间线 | 仅追加时间线 |

#### 2. `human_dismiss_protected` 生命周期与 `EntityTriage` 固定 7 步顺序

- **人工保护标记**：人工将状态设为 `triaged`/`archived`/`dismissed` 时写入 `last_human_status` 并置 `human_dismiss_protected = 1`；人工仅修改 `summary`/`labels`（未改变 `triage_status`）保持该标记不变；人工显式将状态重置为 `untriaged` 才清除 `human_dismiss_protected = 0` 与 `last_human_status = NULL`；Agent、`system`、静默快照与已读切换一律禁止清除该标记。
- **固定 7 步事务校验顺序**：
  1. **入参与外部身份校验**：外部接口仅允许 `actor ∈ {"human", "agent"}`（拒绝 `"system"`；MCP 硬编码 `"agent"`）；
  2. **实体存在性校验**（缺失返 `not_found`）；
  3. **双重人工保护（优先于 CAS 与 `based_on_seq`）**：① `triaged_by == "human" && triage_status != "untriaged"` 时禁止 Agent 一切分拣写入；② `human_dismiss_protected == 1` 时无论当前 `triaged_by` 为 `system` 或 `agent`，一律禁止 Agent 将状态设为 `dismissed`（彻底封死 `system 浮现 → Agent 归档 → Agent 驳回` 多步绕过），拒绝并返回 `human_triage_protected` 及 `CurrentEntity`；
  4. **`expected_revision` 乐观锁 CAS**：校验 `expected_revision == current.triage_revision`，不匹配返 `triage_conflict` 并附带含两个版本号的最新 `CurrentEntity`；
  5. **可选 `based_on_seq` 过期观测校验**：若 `< current.observation_seq` 返 `stale_observation` 并附 `CurrentEntity`；若 `> current.observation_seq` 返 `invalid_argument`；
  6. **严格三态字段补丁（`FieldPatch`）与幂等空操作**：区分 `preserve`（省略）、`clear`（`null` 或空数组 `[]`）、`set`（非空值）；有效状态无变更时不递增 `triage_revision`、不刷新 `triaged_at`、不发事件；
  7. **落盘并递增 `triage_revision`、写入 `entity.triaged` Outbox 事件**。
- **防第三次更新无条件覆盖**：UI 收到冲突并向用户展示最新状态后，用户点击「以本地草稿覆盖」提交的请求必须携带最新对比到的 `triage_revision` 再次走 CAS，严禁无条件覆盖。

### 4.5 交付目标绑定与单调发送事实（`R5-a` / `R5-b`）

为彻底消除「修改或删除重建 Target 后旧交付改投新地址」与「可能已发包的交付被误判 `failed` 或退回 `pending` 导致重复投递」两类安全与数据完整性风险，确立以下强制不变量：

1. **目标配置身份与版本（`R5-a`）**：
   - `target_configs` 使用 **tombstone 软删（`deleted_at`）+ 不可复用 `instance_id` + 事务内严格单调递增 `config_revision`**；
   - 更新目标配置时，写事务内校验新 `config_revision > existing.config_revision`（或由写事务原子 `+1` 分配），拒绝回退或复用版本号；
   - 向不存在或已软删（`deleted_at IS NOT NULL`）的目标创建交付，必须返回 `not_found`；
   - 删除并同名重建同一 `target_id` 时，必须生成全新 `instance_id`，原 tombstone 行保留供历史交付外键与审计追溯，**旧交付绝不匹配或改投新建目标**；
   - 创建交付时将当前活跃目标的 `(instance_id, config_revision, idempotency, max_attempts)` 原子快照写入 `deliveries`。
2. **持久化单调「可能已发送」事实（`R5-b`）**：
   - `deliveries` 维护单调标志 `send_attempted`（`false → true` 不可逆）。Target Runner 领单后，**在发起任何出站网络 I/O 之前**，必须先在写事务中校验目标配置仍然匹配（同 `target_instance_id`、未软删、同 `config_revision`）并持久化 `send_attempted = true`；
   - 若发送前校验即发现目标已软删或配置已变更，则**绝不发起网络请求**，直接调用统一的 `evaluateRetryEligibility`，**依据数据库持久化的历史 `send_attempted` 结算**：仅当整笔交付跨所有尝试均从未发起过出站 I/O（`!send_attempted`）时结算为 `failed`；若前一次尝试已持久化 `send_attempted = true`（例如 `delivery_id` 目标首次发包超时退回 `pending`，再次领单前发生目标配置变更或软删），即使本次尚未发包，也**一律结算为 `unknown`**（人工核对），绝不误判 `failed` 引发重复投递。
3. **统一重试资格与配置失配结算矩阵**（`DeliveryAbandon`、租约过期结算、发送前配置失配检查与重启恢复共用同一判定函数 `evaluateRetryEligibility`）：

| 当前目标配置状态 | `send_attempted` | `target_idempotency` & 尝试次数 | 统一结算结果与原因 |
|---|---|---|---|
| **目标已软删 / `instance_id` 失配 / `config_revision` 变更** | **`false`（确定从未发出）** | 任意 | **直接结算为 `failed`**（如 `target_config_changed` / `target_deleted`），不重试 |
| **目标已软删 / `instance_id` 失配 / `config_revision` 变更** | **`true`（历史上可能已发出）** | 任意 | **一律结算为 `unknown`（人工核对）**，绝不退回 `pending`，也绝不误判为 `failed` |
| **目标活跃且 `(instance_id, config_revision)` 精确匹配** | 任意 | `delivery_id` 且 `attempt_count < max_attempts` | **退回 `pending`**（释放租约，写 `delivery.pending` 事件 `reason = "lease_expired"` 或重试让位） |
| **目标活跃且 `(instance_id, config_revision)` 精确匹配** | 任意 | `delivery_id` 且 `attempt_count >= max_attempts` | **结算为 `unknown`**（`finalized_by = "lease_expired"`，`max_attempts_exceeded`） |
| **目标活跃且 `(instance_id, config_revision)` 精确匹配** | 任意 | `unknown` | **结算为 `unknown`**（`finalized_by = "lease_expired"`，`lease_expired`） |

4. **迟到 `delivery_report` 与单闹钟协调**：
   - `delivery_report` 收到已过期租约的报告时，必须在同一写事务内先按上表提交过期结算与 Outbox 事件，提交并释放锁后广播事件，再向调用方返回 `claim_not_active`；
   - 租约单闹钟仅维护 1 个定时器指向全库最早 `claimed` 记录的 `lease_expires_at`（无 `claimed` 记录时 0 唤醒），并与惰性读取共享同一 `BEGIN IMMEDIATE` 结算逻辑防止重复结算。

---

## 5. 外部 MCP 安全边界与调用者权限矩阵

### 5.1 调用者权限矩阵

| 调用者 | 接入通道 | 授权边界 |
|---|---|---|
| **原生桌面 UI** | 进程内 Go Service 直调 | 完整人工操作（强制 `actor = "human"`），可编辑设置、授权插件、管理外发 |
| **内置 Source 插件** | 进程内 `moejs` 宿主 API | 仅向自身 `instance_id` 批次提交消息与检查点（`commitBatch`）及隔离 KV，无权读取其他实例或发起外发 |
| **内置 Target 插件** | 进程内 `moejs` 宿主 API | 仅执行宿主分派给自身的单笔交付 `deliver(delivery, message)`，无权自行 `claim` 或修改核心状态机 |
| **外部 AI Agent** | 本地回环 Streamable HTTP（**默认关闭**） | 仅开放最小白名单（精确 5 工具 + 2 资源 URI），强制高熵 Bearer Token、严格 `Host`/`Origin`、强制 `actor = "agent"` 且禁 `override_human` |

### 5.2 默认关闭与传输层安全护栏

1. **默认关闭**：首次启动与默认配置下外部 MCP 服务处于关闭状态，**不监听任何 TCP 端口**；UI、插件与本地交付完全独立运行。
2. **仅回环监听**：显式开启时仅允许绑定 `127.0.0.1`、`::1` 或 `localhost`（默认 `127.0.0.1`，拒绝 `0.0.0.0`、`::` 或局域网地址）。
3. **高熵 Bearer Token 与立即吊销（`F12`）**：
   - 开启时自动生成密码学高熵随机 Bearer Token（至少 256-bit 熵，存储于凭据服务），校验使用 `crypto/subtle.ConstantTimeCompare`；
   - **轮换 Token 或关闭外部 MCP 时**：服务端立即终止所有已建立的 SSE 长连接，并撤销所有旧 `Mcp-Session-Id`，此后任何携带旧 Token 或旧会话 ID 的请求一律返回 HTTP `401 Unauthorized`；关闭状态下调用 `RotateToken` 返回 `invalid_argument` 并拒绝持久化新令牌。
4. **精确 `Host` 与 `Origin` 校验**：
   - `Host` 必须精确匹配实际回环监听地址与端口（`127.0.0.1:<port>`、`localhost:<port>`、`[::1]:<port>`），否则返 `403`；
   - `Origin` 缺失允许（兼容本地 CLI / 桌面 Agent 客户端）；若存在 `Origin` 头，拒绝 `"null"` 与一切非回环源，仅允许 `http` / `https` 协议下的回环主机（`127.0.0.1` / `localhost` / `::1`），否则返 `403`。
5. **严格入参解码、请求体上限与内部错误脱敏**：全部工具入参经 `json.NewDecoder` + `DisallowUnknownFields()` 校验并拒绝尾随 token，未知或禁用字段（如外部传入 `override_human`）以及含 `\x00` 的 `query` 均直接返回 `invalid_argument`；HTTP 入口强制 `http.MaxBytesReader`（默认 4 MiB）限制请求体大小；非 `*domain.Error` 底层错误仅记内部日志，对外统一映射为脱敏 `internal_error`。

### 5.3 外部 MCP 工具白名单与资源 URI 白名单

明确区分**工具（Tools）**与**资源协议（Resources）**两个独立白名单：

- **工具白名单（精确 5 个，已一次性破坏性移除 `message_list` 与 `message_triage`，且绝不暴露任何批量写工具）**：
  1. `entity_list`：只读实体列表查询（支持 `source_key` / `kind` / `read_status` / `triage_status` / `triaged_by` / `label` 过滤——其中可选 `kind` 禁止 NUL/控制符、首尾空白裁剪后非空且长度 `<= 128` 字符，按实体 head 消息的 `messages.kind` 匹配——可选 `query` 全文搜索——空白等价无搜索，上限 200 runes / 10 去重词项，严格拒绝 `null`/非字符串/重复键/大小写别名/未知键——以及 `(last_activity_at DESC, id DESC)` 稳定键集游标分页，默认 `20`、上限 `100`）。
  2. `entity_get`：按 `entity_id` 返回实体状态、head 快照及有界最近观测摘要（默认 `10`、上限 `50`，支持 `before_observation_seq` 倒序翻页；纯读零副作用）。
  3. `entity_triage`（唯一写工具）：宿主硬编码强制 `actor = "agent"`、Schema 排除 `override_human`、拒绝非 `"agent"` 的 `actor`（含 `"human"`/`"system"`/`null`）；必填 `expected_revision`、可选 `based_on_seq` 与 `summary`/`labels` 三态补丁；按 §4.4 固定顺序返回 `human_triage_protected` / `triage_conflict` / `stale_observation`（附 `CurrentEntity`）。
  4. `message_get`：按 `message_id` 直接主键查询单条不可变观测快照及有界脱敏交付摘要（`LIMIT 50` + `has_more`；纯读零副作用）。
  5. `event_list`：单只读快照事务（`BEGIN`）按 `after_seq` 增量读取事件（覆盖 `message.*`、`entity.observed`/`entity.triaged`/`entity.resurfaced`/`entity.read_changed`、`delivery.*`，上限 `100`）并返回同快照 `latest_seq`、`next_after_seq`、`has_more`、以及受控事件清理后的 `pruned_through_seq` 与 `gap_detected`（当 `after_seq > 0 && after_seq < pruned_through_seq` 时为 `true`，提示离线消费者通过 `entity_list` 重建快照再从 `latest_seq` 续跑）。
  - **明确禁止暴露的工具**：`message_list`、`message_triage`、`message_create`、`message_set_read`、`entity_set_read`、批量分拣/批量已读、`delivery_create`、`delivery_get`、`delivery_list`、`delivery_claim`、`delivery_report`。
- **资源 URI 白名单（`resources/list`、`resources/read`、`resources/subscribe`、`resources/unsubscribe`）**：
  - 仅开放 `postperch://events` 与 `postperch://inbox`（不向外部 Agent 暴露 `postperch://targets/.../pending`）；
  - **真实持久化单调资源水位（`F13`）**：`resource_watermarks` 表在与事件写入同一事务内按资源归属原子持久化单调高水位——**`postperch://events` 随全部事件原子推进，`postperch://inbox` 随全部 `domain.IsInboxEvent`（`message.*` 与 `entity.*`）事件原子推进**；`resources/read` 返回 `{ "uri": ..., "latest_seq": <int64> }` 直接读取对应资源的持久化高水位（**严禁使用 `COUNT(*)`，也不依赖删除最大序号行即会回退的裸 `MAX(seq)`**），确保在跳号或受控事件前缀清理后资源水位亦严格单调不回退；
  - **统一事件驱动与防泄漏清理**：`resources/updated` 通知统一订阅核心提交后 EventBus（覆盖原生 UI、内置插件、外部 MCP 全部写入，以及受控实体清理后通过不落库纯通知 `NotifyResourceURIs(postperch://inbox)` 触发的刷新）；按 `Mcp-Session-Id` 登记订阅并在客户端异常断连、会话关闭或 Token 轮换时自动退订清理，确保零订阅句柄泄漏。

### 5.4 来源级 MCP 可见性开关（PR-1 已落地）

> **状态说明**：本节契约已随 PR-1（宿主只读 `host.imap` 与来源级 MCP 隐私开关）完整落地，零 SQLite Schema v5 变更；配套 PR-2 官方 `postperch.imap-source v1.0.0` 插件亦已落地并完成端到端验收。

为防止敏感来源内容（如邮箱验证码、账单与私密邮件）在用户不知情的情况下被本地 MCP 暴露给外部 AI 客户端，确立以下来源级 MCP 隔离契约：

1. **持久化存储（零 Schema v5 变更）**：
   - 在既有 `app_settings` 表新增键 `domain.SettingKeyMCPExcludedSourceKeys = "mcp_excluded_source_keys"`，值为确定性排序去重的 JSON 字符串数组（`[]string`，保存所有禁止向外部 MCP 暴露的 `source_key`）；
   - 提供 `SQLiteStore.GetMCPExcludedSourceKeys(ctx)` 与 `SetSourceMCPExcluded(ctx, sourceKey, excluded)`；
   - **IMAP 来源默认隐藏、重装恢复与卸载保底**：首次绑定声明 `permissions.imap != nil` 的新 `source_key`、重装恢复已卸载（`tombstoned`）IMAP 来源，或既有非 IMAP 来源经升级重授权首次新增声明 `permissions.imap` 时，宿主在同一写事务内将其 `source_key` 原子加入 `mcp_excluded_source_keys`（默认对外部 MCP 隐藏；GitHub / RSS 等非 IMAP 来源默认保持可见；已声明 `permissions.imap` 的来源仅普通升级重授权时不覆盖用户后续手动开启的可见偏好）；卸载实例后来源转为 `tombstoned` 时**保留**其排除记录，确保历史邮件绝不会在卸载后突然泄漏给 MCP。
2. **全部 5 个外部 MCP 工具、2 个资源（`resources/read`）与 SSE 订阅推送统一拦截**：
   - **`entity_list`**：通过内部非 JSON 导出字段 `EntityListInput.ExcludeSourceKeys`（`json:"-"`）在 SQL 层过滤，即便外部调用方显式指定被隐藏的 `source_key` 也仅返回空列表；
   - **`entity_get`**：查询实体后若 `Entity.SourceKey` 位于排除集合内，直接返回 `domain.NotFound("entity not found")`；
   - **`entity_triage`**：在写事务内及校验前核对实体 `source_key`，若位于排除集合内直接返回 `domain.NotFound("entity not found")` 且零写入；
   - **`message_get`**：若 `Message.SourceID` 位于排除集合内，直接返回 `domain.NotFound("message not found")`；
   - **`event_list`**：通过内部非 JSON 导出字段 `EventListInput.ExcludeSourceIDs`（`json:"-"`）在同一只读快照事务内精确计算全部返回字段：
     - **`events`**：SQL 层附加 `(source_id IS NULL OR source_id NOT IN (...))` 过滤（即使显式传入隐藏 `source_id` 也返回空列表）；
     - **`latest_seq`**：在同一次只读快照事务中**仅计算可见来源事件的 `COALESCE(MAX(seq), 0)`**（不读取全局 `resource_watermarks` 或全表 `MAX(seq)`），确保仅隐藏来源产生新事件时 `latest_seq` 纹丝不动；
     - **`next_after_seq`**：`has_more == true` 时取 `events[last].Seq`；`has_more == false` 时取 `max(after_seq, visible_latest_seq)`（仅隐藏来源活动时游标绝不前移）；
     - **`pruned_through_seq` 与 `gap_detected`**：
       - 当 `visible_latest_seq > 0`：`pruned_through_seq = min(global_pruned_through_seq, visible_latest_seq)`，且 `gap_detected = (after_seq > 0 && after_seq < pruned_through_seq)`；
       - 当 `visible_latest_seq == 0`（完整三分支）：
         - `after_seq == 0` → `pruned_through_seq = 0`、`gap_detected = false`（不暴露隐藏来源曾被清理）；
         - `0 < after_seq < global_pruned_through_seq` → `pruned_through_seq = global_pruned_through_seq`、`gap_detected = true`（确保旧游标不静默丢失清理缺口告警，并维持 `after_seq < pruned_through_seq` 不变量）；
         - `after_seq > 0 && after_seq >= global_pruned_through_seq` → `pruned_through_seq = 0`、`gap_detected = false`。
   - **`resources/read`（`postperch://events` 与 `postperch://inbox`）**：通过 `GetMCPVisibleResourceWatermark` 在单只读快照事务内读取 `mcp_excluded_source_keys`；排除集为空时走 `resource_watermarks` 快路径，非空时按 `(source_id IS NULL OR source_id NOT IN (...))` 计算可见 `COALESCE(MAX(seq), 0)`（对 `postperch://inbox` 额外限定 `domain.InboxEventTypes()` 集合），确保隐藏来源的同步、已读与分拣绝不推高外部资源水位且与 `event_list.latest_seq` 严格一致；
   - **SSE 资源订阅推送（`notifications/resources/updated`）**：按已提交的 `DomainEvent` 批次过滤，推送前读取 `mcp_excluded_source_keys`（读失败时 **fail-closed 抑制推送**），仅当批次中至少包含一条非排除来源的对应资源事件（`postperch://inbox` 须为非排除来源的 Inbox 事件，`postperch://events` 须为非排除来源的任意事件）时才向已订阅会话推送；同时保留无事件的显式刷新通路（`NotifyResourceURIs`）。
   - **隐私承诺与诚实边界**：
     - **`entity_list` / `entity_get` / `entity_triage` / `message_get`**：对被排除来源返回空列表或与不存在完全一致的 `not_found`，不泄露任何正文、实体、消息或存在性；
     - **`event_list` / `resources/read` / `notifications/resources/updated`**：隐藏来源事件载荷绝不返回，仅隐藏来源活动时 `events`、`latest_seq`、`next_after_seq`、2 个 Resource 的 `latest_seq` 均无变化且产生 0 次 `notifications/resources/updated` 推送；同时由于 `events` 共用单表自增主键 `seq`，当可见来源与隐藏来源事件交错产生时，可见事件保留原 `seq` 不重编号（与既有按 `source_id`/`types` 过滤一致），且正数 `after_seq` 落入全局清理窗口时保留表级 `pruned_through_seq` 兼容语义，不宣称消除表级全局 `seq` 跳号或正数游标落入全局清理窗口时的兼容语义。
3. **UI 显式控制与权限预览**：
   - 在「设置与管理 → 插件管理」的插件详情页（所有 Source 插件通用）提供显式开关：**「允许本地 MCP（AI 客户端）检索此来源内容」**（GitHub / RSS 默认开启，IMAP 邮件来源默认关闭，用户可随时切换）；
   - 安装或重授权声明 `permissions.imap` 的插件时，权限审查弹窗新增「只读 IMAP 邮箱接入」块，明示目标服务器、端口、仅只读（`EXAMINE` + `BODY.PEEK`）、已同步邮件正文默认永久保存在本地 SQLite（可在数据保留设置中按需开启归档清理）及默认不向本地 MCP 暴露（可在插件详情页按需放开）。

---

## 6. MyGo 原生 UI 规范与人机协作不变量

### 6.1 Paper · Sky Desktop 视觉契约（独立 `PaperSkyTokens`）

桌面端沿用 [PostPerch v0.4 规格](postperch-v0.4.md) 定稿的 **Paper · Sky 亮色单主题**，在 MyGo `v1.0.0-beta.2` 中通过独立的 `PaperSkyTokens` 构造自定义 `*ui.Theme`，**不依赖 MyGo 默认 `LightTheme`**，全站零紫色：

| Token 字段 | 色值 | 语义与用途 |
|---|---|---|
| `SurfaceCanvas` / `SurfacePanel` | `#f8f8f7` / `#f3f2f1` | 中间列表底色 / 左侧导航栏与代码块底色 |
| `SurfaceElevated` / `SurfaceSubtle` | `#fdfcfb` / `#eeeeed` | 右侧阅读详情、弹窗、输入框 / 分段器底槽、普通标签 |
| `TextPrimary` / `TextSecondary` / `TextMuted` | `#161615` / `#4e4d4b` / `#646361` | 主标题与正文 / 列表摘要与次级文案 / 时间、ID 等弱元信息 |
| `BorderSubtle` / `BorderDefault` / `BorderStrong` | `rgba(22,22,21,0.10)` / `rgba(22,22,21,0.16)` / `#85837f` | 细分割线 / 控件边框 / 聚焦边界 |
| `AccentPrimary` / `AccentHover` / `AccentContrast` | `#1d65bd` / `#19519a` / `#fdfcfb` | Sky 主操作按钮与未读圆点 |
| `AccentSoft` / `TextAccent` | `#ddecff` / `#19519a` | 选中导航项、选中列表行、人工分拣标签 |
| `AgentBg` / `AgentFg` | `#e9ecef` / `#303642` | Agent 徽章与标识（Ink 墨灰，不与 Sky 混色） |
| `Success` / `Warning` / `Danger` | `#16764f` on `#edfdf4` / `#a76107` on `#fff8e8` / `#9f2443` on `#fff0f3` | `delivered`、`unknown`、`failed` 状态徽章与提示条 |

- **版式与结构克制**：4px 间距网格、最小字号 `12px`、正文 `14px`、圆角层级 `8px / 10px / 16px`、时间与 ID 使用等宽数字；**禁止左侧彩色竖线**、**禁止盒套盒与多余卡片边框**、禁止在 UI 中展示协议路径或内部字段名等元文案。

### 6.2 融合标题栏、自定义三栏布局与信息架构

- **融合标题栏与窗口护栏**：使用 `mygo.TitleBarHiddenInset`；默认窗口 `1280×800`，最小尺寸 `900×600`。
- **自定义最小宽度三栏与 900px 窄窗保护**：采用自控最小宽度分栏布局（而非无护栏拖拽导致某栏坍缩），在 `900px` 窄窗下强制保障三栏可读（实测布局：`nav = 216px`、`list = 312px`、`detail = 370px`，含两条 `1px` 分割线），无横向溢出或控件遮挡。
- **信息架构**：
  ```text
  PostPerch Desktop（主窗口）
  ├── 收件箱（默认视图）
  │   ├── 待分拣        (triage_status = untriaged，默认选中)
  │   ├── 跟进中        (triage_status = triaged)
  │   ├── 已归档        (triage_status = archived)
  │   ├── 已忽略        (triage_status = dismissed)
  │   └── Agent 忽略    (triage_status = dismissed AND triaged_by = agent)
  ├── 快捷来源筛选（按活跃及已卸载历史来源的 `sources.display_name` 过滤，可与「仅未读」、来源子类型及标签叠加；选中具体来源且该来源存在 `>= 2` 种 head `kind` 或已选中某个 `kind` 时，在来源胶囊正下方按纯只读 `EntityListKindsBySource` 异步展示单行轻量 `kind` 快捷筛选条，文案零硬编码按「已安装实例 `approved_manifest.kind_labels` → `OfficialCatalog` 同 `plugin_id` 兜底 → 脱敏截断原值（48 字符）」解析，切源与定位原消息时同步清空 `kind` 筛选；单类型来源与全部来源视图完全隐藏，多类型超出 `900×600` 列表栏宽时支持横向滚动防撑爆）
  ├── 交付记录（按条件显示：仅当已安装任意 Target 插件、存在历史交付记录或存在未决外发意图时展示；单一核心状态筛选：unknown[默认] / failed / pending / claimed / delivered / 全部）
  └── 设置与管理
      ├── 插件管理      (导入本地单文件、静态 Manifest 权限审查、重装恢复历史来源/新建独立来源显式选择、配置、来源 `auto_archive_on_terminal` 开关、来源级 MCP 可见性开关、凭据只写不回显、启停/暂停/立即同步、状态诊断)
      ├── MCP 接入      (外部 Agent 开关、回环地址、高熵 Token 生成/轮换、5 工具最小权限白名单说明、一键复制配置)
      ├── 通用          (登录自启开关、关窗常驻菜单栏说明、应用数据目录位置、网络与代理、数据保留与存储清理策略及手动立即清理)
      └── 运行诊断      (核心状态、最近插件执行记录、脱敏错误摘要)

  macOS 菜单栏（常驻后台入口）
  ├── 运行状态（正常 / 同步中 / 存在异常）与外部 MCP 开启状态
  ├── 打开 PostPerch 收件箱
  ├── 立即同步全部已启用来源
  ├── 各来源最近同步摘要 / 暂停与恢复
  ├── 设置
  └── 退出 PostPerch（触发完整优雅退出）
  ```
- **首次引导空态**：全新安装无插件或无消息时，提供清晰空态引导（指向「插件管理」导入并授权插件），不伪造任何示例数据写入生产数据库。

### 6.3 不可破坏的人机协作与输入交互不变量

1. **打开消息不自动标为已读**：点击列表项仅加载详情，已读/未读仅由用户显式切换。
2. **「Agent 忽略」查漏闭环与退回待分拣**：人工修改「Agent 忽略」中任意消息分拣状态后，`triaged_by` 变为 `human`，消息自动移出该分组；详情区提供「退回待分拣」将 `triage_status` 置回 `untriaged`，交还 Agent 重新分拣。
3. **连续可滚动正文阅读与安全外链**：
   - 正文使用连续可滚动文本容器，**严禁使用虚拟化按段落拆分正文而破坏跨屏选区与复制**（M1 已验证 ≥50 KB 长文 `Cmd+A` / `Cmd+C` 55,635 bytes 精确匹配）；`PR-4a` 与 `PR-5` 须补齐真正跨视口滚动拖选、精确文本对比与后台刷新后完整选区保真验证（`F1`）；
   - 外部消息的标题、正文（含 `text/html`）、摘要、标签、回执与错误均按不可信文本处理；原文链接仅允许 `http:` / `https:` 经 Go 宿主调用系统浏览器打开；若支持 `text/markdown` 展示，**必须禁止任何自动联网加载外链图片**。
4. **长文快捷分拣入口（`F4`）**：详情区顶部或固定操作栏提供快捷聚焦/直达分拣与状态切换入口，避免阅读超长正文时必须滚到底部才能完成分拣。
5. **草稿保护与原子冲突弹窗**：
   - 后台事件到达或列表刷新时，**绝不覆盖未保存的摘要/标签草稿，也不清空正在阅读的正文选区**；切换消息时保留各自未保存草稿、不串写且清空旧消息正文选区；
   - 遇到 `triage_conflict` 时弹出对比弹窗，展示最新消息状态并保留本地草稿；用户确认覆盖时必须使用最新 `triage_revision` 再次走 CAS（防第三次更新无条件覆盖）。
6. **无损标签编辑（`F3`）**：
   - 核心允许合法标签包含 `,`、`，`、换行符或首尾空格。UI **严禁使用会自动 `TrimSpace` 或按逗号切分的控件（如 MyGo 内置 `TokenField`）**；
   - 单改摘要时不得损坏已有标签集合；标签展示须保证换行与首尾空格的视觉辨识度（防止将 `\n` 简单替换为 `↵` 与字面 `↵` 混淆），并提供精确原值查看与单条编辑能力，验收须覆盖超长单标签与 `900px` 窄窗编辑态。
7. **交付入口按条件显示、外发幂等恢复与 `unknown` 二次确认**：
   - 响应式条件 `showDeliveriesUI := hasAnyInstalledTarget || hasAnyDeliveryHistory || hasPendingDispatches`：当无已安装 Target 插件（含未启用）、无历史交付记录且无未决外发意图时，左侧导航隐藏「交付记录」入口并收起收件箱详情底部的「外发」工具条以释放正文阅读高度；若正停留在「交付记录」页时卸载最后一个 Target 且不再满足显示条件，自动平滑回切至收件箱；
   - 每次在详情页发起外发均生成独立 `request_id` 并持久化到 `pending_dispatches`（支持同一 `(message_id, target_id)` 并存多笔独立未决意图）；重启恢复后按 `request_id` 核对交付记录，**绝不自动静默重放未决写请求**；
   - 终态 `unknown` 再次外发必须弹出二次勾选确认弹窗（明确提示下游可能已收到，本次将创建全新 `delivery_id`）；`failed` 可直接以新 `request_id` 新建发送。
   - 收件箱事件总线刷新（`postperch://inbox`）采用覆盖完整生命周期的异步单飞调度（`inboxReloadInFlight` + `inboxReloadQueued`，从后台 SQLite 查询延续至 `uiCtx.Post` 在 UI 线程落盘状态完成）与单调递增 `listReqGen` / `detailReqGen` 乱序丢弃，配以有界超时上下文、失败保旧与指数退避重试，将突发批量入库事件合并为最少次数单飞查询（避免挤爆 SQLite 连接池），并在纯事件刷新时复用缓存的 `sources.display_name` 目录；详情区维护 `selectedEntityID` + `selectedMessageID` 双选中态与紧凑观测时间线（在 `900×600` 最小窗口下保持正文与分拣区零裁切、零重叠）、`BaseObservationSeq` 非破坏性软提示、历史快照精准按 `message_id` 手动外发与 `NavigateToMessage` 精确回跳。
8. **中文双击行为、快捷键守卫与实机 IME/剪贴板点验（`F2`）**：
   - 已知特性记录：M1 实测 MyGo `v1.0.0-beta.2` 在纯中文文本上双击选中单个汉字（`rune_len = 1`），无系统分词，确认可接受且不阻塞底座交付；
   - 全局快捷键（列表上下移动、快捷分拣、`Esc` 等）必须以 **`FocusTakesText()` 守卫**，在文本输入框或中文 IME 组合输入态下严禁拦截按键；
   - 测试中严格区分 `ui.Tester` 测试剪贴板与 macOS 系统剪贴板，`PR-5` 验收必须包含实机中文 IME 输入与 macOS 系统剪贴板跨应用粘贴点验清单。

---

## 7. 资源基线、验收阈值与第三方声明归属

### 7.1 M1 多口径实测资源基线与阈值分级

> **测量口径说明**：macOS 下 `footprint`（`phys_footprint`）反映进程真实物理内存占用（排除跨进程共享的只读 dyld/系统框架映射），而 `ps rss` 包含共享只读映射页；两者属于不同口径，规范中严格分列记录，禁止混用。冷启动耗时严格区分**窗口就绪（`OnReadyToShow`）**与**首次可交互**两个里程碑（`F15`）。

| 指标 | M1 实测基线（`darwin/arm64`） | 口径类型 | 底座目标 | 回退 / 重评阈值 |
|---|---|---|---|---|
| **`.app` 打包体积** | `24.38 MiB`（`24.4 MB`） | 强门禁项 | `≤ 80 MiB` | `> 100 MiB` |
| **macOS 物理内存（`Footprint`）** | `101 MB`（峰值 `105 MB`；Go `HeapAlloc ≈ 19.0–20.7 MiB`，图形/IOSurface 约 `38 MB`） | 强门禁项 | `≤ 150 MB` | `> 220 MB` |
| **进程常驻集（`ps rss`）** | `158.23 MiB`（`162,032 KB`；隐藏态稳定约 `161.6 MiB`） | 辅助记录项 | 同口径记录趋势 | 仅作回归观察，不替代 `Footprint` |
| **窗口就绪耗时（`OnReadyToShow`）** | 温/常态 `516–549 ms`（首次冷启 `1064 ms`，核心就绪 `4–8 ms`） | 强门禁项 | `≤ 1.5 s` | `> 3.0 s` |
| **首次可交互耗时（首屏列表可操作）** | M5 实机独立打点补录（`F15`） | 强门禁项 | `≤ 2.0 s` | `> 3.0 s` |
| **关窗隐藏后台 CPU** | 30 次采样均值 `0.153%`（第 3–30 次均为 `0.0%`） | 强门禁项 | `≤ 1.0%` | `> 3.0%` |
| **多轮压测内存与协程趋势** | 200 轮 `moejs`+SQLite 压测 `goroutines 8→8`、`HeapAlloc 15.32→15.33 MB` | 强门禁项 | 多轮采样无持续单调爬升且零 SQLite 错误（`F6`/`F14`） | 出现持续泄漏趋势即阻断合并 |

**构建产物溯源门禁（`R7`）**：发布与验收构建的本地 `.app` 必须来自干净最终 Head，经 `go version -m <app-binary>` 核验满足 `CGO_ENABLED=0`、`vcs.revision == Head`、`vcs.modified == false`，并留存原始可追溯的 `go test`、`mygo vet` 与 `footprint` 实测日志。

### 7.2 `THIRD_PARTY_NOTICES` 依赖归属表

`PR-5` 必须在仓库与 `.app` Bundle 资源内交付完整的 `THIRD_PARTY_NOTICES` 文件，逐项覆盖编译进最终二进制的全部 Go 模块及其携带的上游数据/移植代码声明（以下清单依据 M1 最终产物 `go version -m` 实际链接列表与各模块上游 LICENSE / NOTICE 核实）：

#### A. 直接依赖模块（9 项，与 `apps/desktop/go.mod` 与 `THIRD_PARTY_NOTICES` 一致）

| 模块 | 锁定版本 | 许可证 | 说明与上游附带声明 |
|---|---|---|---|
| `github.com/egoist/mygo` | `v1.0.0-beta.2` | MIT | 原生桌面 UI 与系统能力 |
| `github.com/MoeForge/moejs` | `v0.2.0-alpha.3` | Apache-2.0 | 纯 Go JS/TS 引擎；**编译产物携带上游 `THIRD_PARTY_NOTICES` 第 1–4 项**（见下表 C） |
| `modernc.org/sqlite` | `v1.64.0` | BSD-3-Clause | 纯 Go SQLite 驱动；**编译产物携带上游 `LICENSE-3RD-PARTY.md` 第 1 节**（见下表 C） |
| `github.com/modelcontextprotocol/go-sdk` | `v1.9.1` | MIT / Apache-2.0（许可证过渡双条款） | 官方 Go MCP SDK |
| `golang.org/x/text` | `v0.45.0` | BSD-3-Clause | 字符集解码 |
| `golang.org/x/net` | `v0.59.0` | BSD-3-Clause | `golang.org/x/net/http/httpproxy` 环境变量代理、`NO_PROXY` 规则解析、`idna` 域名规范化，以及 PR-1 复用的 `golang.org/x/net/html` 邮件 HTML 纯文本提取与 `golang.org/x/net/proxy` SOCKS5 拨号 |
| `github.com/emersion/go-imap/v2` | `v2.0.0-beta.10` | MIT | PR-1 已落地：宿主只读 `host.imap` 客户端薄包装（`imapclient`）与离线单测用内存 `imapserver` |
| `github.com/emersion/go-message` | `v0.18.2` | MIT | PR-1 已落地：流式 MIME 结构解析与 RFC 2047 邮件头解码 |
| `github.com/emersion/go-sasl` | `v0.0.0-20241020182733-b788ff22d5a6` | MIT | PR-1 已落地：SASL `PLAIN` 认证支持 |

#### B. 实际编译入二进制的间接 Go 模块与 Go 运行时（19 个间接模块 + Go 运行时）

| 模块 | 版本 | 许可证 | 引入路径 |
|---|---|---|---|
| `github.com/MoeForge/moego` | `v0.1.0-alpha.3` | MIT | `moejs` |
| `github.com/dustin/go-humanize` | `v1.1.0` | MIT | `modernc.org/libc` |
| `github.com/ebitengine/purego` | `v0.11.1` | Apache-2.0 | `mygo` |
| `github.com/go-text/typesetting` | `v0.3.5` | Unlicense OR BSD-3-Clause | `mygo` |
| `github.com/google/jsonschema-go` | `v0.4.3` | MIT | `modelcontextprotocol/go-sdk` |
| `github.com/google/uuid` | `v1.6.0` | BSD-3-Clause | `modernc.org/sqlite` / `modernc.org/libc` |
| `github.com/mattn/go-isatty` | `v0.0.24` | MIT | `modernc.org/libc` |
| `github.com/ncruces/go-strftime` | `v1.1.0` | MIT | `modernc.org/sqlite` |
| `github.com/remyoudompheng/bigfft` | `v0.0.0-20230129092748-24d4a6f8daec` | BSD-3-Clause | `modernc.org/libc` / `mathutil` |
| `github.com/segmentio/asm` | `v1.1.3` | MIT | `segmentio/encoding` |
| `github.com/segmentio/encoding` | `v0.5.4` | MIT | `modelcontextprotocol/go-sdk` |
| `github.com/yosida95/uritemplate/v3` | `v3.0.2` | BSD-3-Clause | `modelcontextprotocol/go-sdk` |
| `golang.org/x/oauth2` | `v0.35.0` | BSD-3-Clause | `modelcontextprotocol/go-sdk` |
| `golang.org/x/sync` | `v0.25.0` | BSD-3-Clause | `modelcontextprotocol/go-sdk` / `modernc.org/libc` / `golang.org/x/text` |
| `golang.org/x/sys` | `v0.49.0` | BSD-3-Clause | `mygo` / `modernc.org/sqlite` / `modernc.org/libc` / `modelcontextprotocol/go-sdk` |
| `golang.org/x/time` | `v0.15.0` | BSD-3-Clause | `modelcontextprotocol/go-sdk` |
| `modernc.org/libc` | `v1.80.1` | BSD-3-Clause | `modernc.org/sqlite` |
| `modernc.org/mathutil` | `v1.7.1` | BSD-3-Clause | `modernc.org/libc` |
| `modernc.org/memory` | `v1.12.1` | BSD-3-Clause | `modernc.org/libc` |
| Go 标准库与运行时 | Go `1.27.3` | BSD-3-Clause | Go 编译器 |

#### C. 随依赖编译进二进制的上游数据与移植代码声明（必带入 `THIRD_PARTY_NOTICES`）

| 来源模块 | 上游组件 / 数据 | 许可证 |
|---|---|---|
| `github.com/MoeForge/moejs` | Unicode CLDR `48.0`（`Intl` 区域/日期/数字/时区数据表） | Unicode-3.0 |
| `github.com/MoeForge/moejs` | Unicode Character Database & IDNA `17.0.0` | Unicode-3.0 |
| `github.com/MoeForge/moejs` | ICU `78.3` 移植代码 | Unicode-3.0 + ICU License（1.8.1–57.1） |
| `github.com/MoeForge/moejs` | V8（branch-heads/13.6）移植代码（日期解析与堆栈格式） | BSD-3-Clause |
| `github.com/MoeForge/moejs` | IANA Time Zone Database `2026c` | Public Domain |
| `modernc.org/sqlite` / `libc` | SQLite `3.54.1` 转译代码（及可选 `sqlite-vec` MIT） | Public Domain（`sqlite-vec` 为 MIT，仅导入 `vec/` 时链接） |
| `modernc.org/libc` | `musl libc`、`NixOS/nixpkgs`、`go-netdb`、部分 Go 派生代码 | MIT / BSD-3-Clause |

> 注：上述实测直接依赖（9 项）与链接间接模块（19 项 + Go 1.27.3 运行时）已随 PR-1 经 `go list -deps ./cmd/postperch` 与 `TestThirdPartyNoticesCoversAllLinkedModules` 核验同步归档入 `apps/desktop/THIRD_PARTY_NOTICES`（PR-2 官方 `postperch.imap-source v1.0.0` 为纯 TypeScript 单文件插件，不引入额外 Go 模块依赖）。

---

## 8. 已批准的总分期路线（3 批 11 个 PR）

全套底座交付划分为 **3 批共 11 个 PR**，合并后方可启动 M6+ 官方业务插件开发：

| 批次 | PR 编号 | 里程碑 | 前置依赖 / 并行关系 | 核心交付范围与退出门禁 |
|---|---|---|---|---|
| **第 1 批** | **`PR-0`** | M0-B | `origin/main` | 落盘 `docs/specs/desktop.md`、`docs/specs/moejs-plugins.md`，更新 `docs/index.md`；文档链接零破坏（历史双栈过渡期同步保持旧栈门禁通过） |
| **第 2 批** | **`PR-1a`** | M2a-1 | 依赖 `PR-0` | `apps/desktop/` Go 模块脚手架与历史双栈工具链隔离 + 全新破坏性 Desktop SQLite Schema（`user_version` 校验拒高版本，无旧 TS 导入）、单写者/`BEGIN IMMEDIATE` + 独立清理上下文 `ROLLBACK` 坏连接丢弃（`R1-a`）+ 消息去重/固定 `.000Z` 键集分页/原子 `triage_revision` CAS + 人工保护 + 三态补丁（`R6`）；**自此 PR 合并起早期 TS 栈进入维护冻结** |
| **第 2 批** | **`PR-1b`** | M2a-2 | 依赖 `PR-1a` | 交付状态机（`request_id`、`R5-a` tombstone/不可复用 `instance_id`/单调 `config_revision`、`R5-b` 持久化单调 `send_attempted`、高精度 JSON `delivery_report` 重复/冲突校验、租约过期全分支与迟到报告先提交结算再返 `claim_not_active`）+ 释放写锁后异常隔离 EventBus（`F9`）+ 租约单闹钟 |
| **第 2 批** | **`PR-2a`** | M2b-1 | 依赖 `PR-1b` | 单实例 Go 原生应用壳、开发/生产独立数据目录、编译期隔离凭据模块（生产强制 `mygo.Secrets` 拒/忽略 `POSTPERCH_DEV_SECRETS_FILE`，非生产显式 `0600` 文件开关与负向测试）、`Power.OnResume`/`KeepRunning` 接入租约闹钟、**登录自启系统能力接入**、最薄可运行 MyGo `v1.0.0-beta.2` 原生窗口与菜单栏、首次可签名 `.app` 构建骨架与版本单一来源派生注入（后于 `PR-A1` 解耦至 `apps/desktop/VERSION`） |
| **第 2 批** | **`PR-2b`** | M2b-2 | 依赖 `PR-2a`（可与 `PR-3a` 并行） | 受控本地回环 Streamable HTTP MCP（`go-sdk@v1.9.1`，默认关闭、高熵 Token、轮换/关闭立即断旧 SSE 并使旧 `Mcp-Session-Id` 返 `401`、严格 `Host`/`Origin`、`DisallowUnknownFields`、4 工具白名单含按 ID 查询 `message_get`、强制 `actor="agent"` 且禁 `override_human`、2 资源 URI 白名单与真实单调水位/同快照 `event_list`、按 session 退订清理、真实 TS MCP Client 互操作） |
| **第 2 批** | **`PR-3a`** | M3-1 | 依赖 `PR-1b`（可与 `PR-2a`/`PR-2b` 并行） | `moejs@v0.2.0-alpha.3` 沙箱运行时（无 JIT、静态 Manifest 预审 + 制品 SHA-256 绑定授权、禁动态代码、同实例互斥防重入、`runCtx`/`runGen` 写入点复验、双轨内存护栏与 `ToGoWith` 上限）+ IP 级 SSRF + 静态/动态域名 + 分层重定向 + **`R2-a` 宿主受控解压**（双阶段上限含多成员 gzip 边界、检查全部 `Header.Values("Content-Encoding")`、`statusText` 脱敏）+ 五元组凭据注入与全出口脱敏 + `host.crypto` + 非 UTF-8 解码 |
| **第 2 批** | **`PR-3b`** | M3-2 | 依赖 `PR-2a`、`PR-3a` | 插件实例调度器（互斥、动态 `Retry-After` 退避、绑定 `Power.OnResume`）、Source `commitBatch` 原子提交 + 隔离 KV、宿主托管 Target Runner（4 态、结构化网络错误阶段、重启恢复、`R5-a/b` 协同）+ 外置单文件 Canary 制品（`apps/desktop/testdata/canary/`，不内嵌生产默认列表）打通最薄原生窗口纵切闭环 |
| **第 3 批** | **`PR-4a`** | M4-1 | 依赖 `PR-3b` | 独立 `PaperSkyTokens` 主题 + 融合标题栏 + 自控最小宽度三栏（900px 保护）+ 收件箱 5 分组（含「Agent 忽略」）+ 叠加筛选 + 打开不自动标已读 + 连续可滚动安全正文/跨视口选区/安全外链（Markdown 禁外联图片）+ 长文快捷分拣入口/草稿保护/原子冲突弹窗（防三次更新无条件覆盖）/无损标签编辑器（原值可视/编辑）/退回待分拣 + `FocusTakesText()` 键盘导航与 IME 隔离 |
| **第 3 批** | **`PR-4b`** | M4-2 | 依赖 `PR-4a` | 外发与交付记录 UI（单一状态筛选默认 `unknown`、消息详情发起外发、多笔独立未决意图按 `request_id` 跨重启持久化恢复、`unknown` 二次勾选确认弹窗、`failed` 直接新建发送） |
| **第 3 批** | **`PR-4c`** | M4-3 | 依赖 `PR-4b` | Manifest 驱动的插件授权导入与管理 UI（导入本地单文件、静态权限审查、制品变更重授、配置表单、凭据只写不回显、在途配置变更提示、启停/暂停/立即同步、状态诊断）+ 外部 MCP 设置（开关/地址/Token 轮换/复制配置）+ 通用设置（含**登录自启**、关窗隐藏、数据目录）+ 运行诊断页（脱敏日志）+ 首次引导空态 + 完整菜单栏状态联动 |
| **第 3 批** | **`PR-5`** | M5 | 依赖 `PR-4c` | 补齐完整 `THIRD_PARTY_NOTICES`、同步更新 `docs/architecture.md` 与 `docs/development.md`、在干净最终 Head 构建本地 `.app`（`CGO_ENABLED=0`、`vcs.modified=false`）并用外置 Canary 跑通完整底座端到端实机验收（同口径资源基线复测、实机中文 IME 与 macOS 系统剪贴板点验；保持 `0.0.1-dev.0` 不发布） |

- **M6+ / 阶段 C 交付完成记录**：M0–M5 纯 Go 底座（`PR-1a`–`PR-5`）已验收交付；`PR #25–#29`（M6-1）已落地只读官方插件目录（`apps/desktop/plugins/official`）、受控网络代理/HTTPS TUN Fake-IP 与 JSON Schema 枚举分段选择 UI；阶段 A–B（`PR-A1`–`PR-B3`）已交付 `apps/desktop/VERSION` 解耦、一等实体模型、官方 `postperch.github-source v1.2.0` 与异步单飞实体收件箱 UI；阶段 C 全部四步均已完成：`PR-C1` 交付 Schema v5 FTS5 中英文全文搜索、UI 人工多选批量分拣与受控数据保留清理；`PR-C2` 交付底座 `host.crypto.hasHmacSecret`、已发 POST 后 `redirect_blocked` `may_have_sent` 对齐、可选凭据 UI 标识及官方 Target 插件 `postperch.webhook-target v1.0.0`（支持 `envelope`/`ntfy` 双格式）；`PR-C3` 交付官方 Source 插件 `postperch.rss-source v1.0.0`（RSS 2.0 / Atom 1.0、多编码转码、线性 XML 解析、首次截断抑制基线与终批原子发布 ETag）；`PR-C4` 完成自包含 `apps/desktop/testdata/ts-interop/` 夹具、`.github/workflows/desktop-ci.yml` 切换、旧版 TS 栈正式退场与全仓文档单栈化收口。
