# 文档索引

## 文档导航

只收录已有的项目文档。每个条目使用相对链接，写明何时查阅。现有项目规则明确要求在操作前阅读时，标为「操作前必读」。新增、移动或移除文档时同步维护导航。

例如「修改模块边界时查阅 `architecture.md`」。若项目规定发布前必须查看 `release.md`，则将它标为「发布前必读」。

- 了解 PostPerch Desktop 纯 Go 原生架构（单核心 SQLite v5 + FTS5、MyGo UI、`moejs` 插件底座、官方插件目录、受控外部 MCP）与维护冻结中的 TS 旧栈模块边界时，查阅 [架构说明](architecture.md)。
- 本地搭建、运行 Desktop Go 质量门禁、构建 macOS `.app`、执行外置 Canary 端到端验收/实机手工点验或运行 TS `pnpm check` 时，查阅 [开发与验证指南](development.md)。
- 修改版本号、排查版本漂移或准备发布时，查阅 [版本管理与发布说明](release.md)（版本变更与发布前必读）。
- 设计、实现或验收首版 MCP 服务（历史开发里程碑 `v0.1`，非已发布版本）时，查阅 [PostPerch v0.1 规格草案](specs/postperch-v0.1.md)。
- 评审、设计或实现 `v0.2` 里程碑的检索、站内消费（Triage）、重领上限与事件驱动推送（历史开发里程碑，非已发布版本）时，查阅 [PostPerch v0.2 规格草案](specs/postperch-v0.2.md)。
- 了解、实现或验收 `v0.3` 里程碑的最小闭环、进程外插件契约与参考插件（`target-worker` / `webhook-target` / `rss-source`，历史开发里程碑，非已发布版本）时，查阅 [PostPerch v0.3 规格](specs/postperch-v0.3.md)。
- 设计、实现或验收 `v0.4` 里程碑的本地 Web 收件箱（`apps/web-inbox`）、薄 BFF 安全边界与 Paper · Sky 视觉定稿（历史开发里程碑，非已发布版本）时，查阅 [PostPerch v0.4 规格](specs/postperch-v0.4.md)。
- 配置、使用、实现或验收只读 GitHub 来源插件（Desktop 官方 `postperch.github-source` 单文件三流插件 `apps/desktop/plugins/official/github-source/github-source.ts` 及维护冻结中的旧版 `plugins/github-source`）的权限边界、公开仓门禁、增量同步算法、检查点与限制时，查阅 [GitHub 只读来源插件规格](specs/github-source.md)。
- 配置、使用、实现或验收 Desktop 官方 RSS / Atom 订阅来源插件（`postperch.rss-source v1.0.0`，位于 `apps/desktop/plugins/official/rss-source/rss-source.ts`）的 RSS 2.0 / Atom 1.0 线性解析、多编码转码、同授权主机重定向边界、实体键命名空间、首次截断抑制基线、终批原子发布 ETag 与重装恢复边界时，查阅 [RSS / Atom 订阅来源插件规格](specs/rss-source.md)。
- 配置、使用、实现或验收 Desktop 官方通用 Webhook / ntfy 外发目标插件（`postperch.webhook-target v1.0.0`，位于 `apps/desktop/plugins/official/webhook-target/webhook-target.ts`）的双格式载荷（`envelope`/`ntfy`）、历史快照外发语义、自定义请求头清洗、无副作用 `HEAD` 探测、可选 Bearer/HMAC 凭据与投递决策矩阵时，查阅 [Webhook / ntfy 外发目标插件规格](specs/webhook-target.md)。
- 设计、实现或验收 PostPerch Desktop 原生桌面端（`apps/desktop`）的总体架构、独立 SQLite Schema 与核心状态机、外部 MCP 安全边界、MyGo 原生 UI 规范、凭据与版本治理、资源基线及 3 批 11 个 PR 分期路线时，查阅 [PostPerch Desktop 正式规格](specs/desktop.md)。
- 设计、实现或验收基于 `MoeForge/moejs` 的插件宿主运行时、静态 Manifest 预审与制品 SHA-256 绑定、多仓公开权限契约与运行期公开仓门禁、官方插件目录与内容寻址升级/GC、安全网络与受控解压、凭据注入与全出口脱敏、Source / Target 生命周期、三大真实插件映射、Canary 隔离及历史发现追溯时，查阅 [moejs 全插件化底座正式规格](specs/moejs-plugins.md)。

## 目录约定

`docs/` 下的其他文件和目录有实际内容时再创建；可沿用已有的合理结构。下表说明常见内容的归属，不限定全部可用路径，表中路径均相对于 `docs/`。

其他独立的项目级指导可用准确的主题名命名为 Markdown 文件，平铺在 `docs/` 下；需要组织多份相关文档时，可按主题建立子目录。

| 路径 | 内容归属 |
|---|---|
| `architecture.md` | 全局架构、模块关系、依赖边界与共享约束。 |
| `development.md` | 环境准备、开发方式、项目特有的编码约定、测试与验证方法。 |
| `release.md` | 版本管理、发布流程、发布专属检查与发布后验证。 |
| `specs/` | 专项需求、设计、必要的调研结论与取舍依据、接口合同、验收标准。 |
| `references/` | 供查阅的领域资料、第三方约束与资料来源，由相关规格或实现引用。 |
| `decisions/` | 需要独立保存的重要决策历史、当时的背景与取舍。 |

## 内容维护

- 全局结构与共享约束由架构文档维护，具体功能的设计与行为由相关规格维护。
- 日常开发与验证方法归入 `development.md`，发布流程引用共用的方法或已有脚本，仅单独说明发布所需的步骤与检查。
- 参考资料保留事实与来源；被项目采用的设计选择和约束写入相关规格，并引用支撑资料。
- 简短的设计理由直接写在相关规格中；需要独立追溯决策时再创建 `decisions/` 中的记录，由当前规格引用。
- 较长的文档在开头给出概要或章节结构，便于按章节查阅。
- 草案与尚未确认的内容明确标注；被替代的决策指向后续决定，保留必要的历史背景。
- 历史规格 `docs/specs/postperch-v0.1.md`～`postperch-v0.4.md` 保留原路径与引用以维持追溯；后续新增规格与设计文档统一使用功能名或里程碑编号（如 `docs/specs/<feature>.md` 或 `docs/specs/milestone-<n>-<topic>.md`），不使用伪发布号 `v0.x`。
