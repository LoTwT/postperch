package ui

import (
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

func computeReviewDialogHeights(winH float32) (panelMaxH, bodyScrollMaxH float32) {
	if winH <= 0 {
		winH = defaultWindowHeight
	}
	panelMaxH = winH - 48
	if panelMaxH > 720 {
		panelMaxH = 720
	}
	if panelMaxH < 380 {
		panelMaxH = 380
	}
	// Reserve ~176px for header, error banner, optional loopback checkbox, and action footer.
	bodyScrollMaxH = panelMaxH - 176
	if bodyScrollMaxH < 140 {
		bodyScrollMaxH = 140
	}
	return panelMaxH, bodyScrollMaxH
}

// renderPluginReviewDialog displays the zero-execution Static Manifest Permission Review modal
// for both initial local plugin installation and artifact-change re-authorization.
func renderPluginReviewDialog(ctrl *inboxController) {
	pc := ctrl.plugins
	if pc == nil {
		return
	}

	panelMaxH := func() s.Length {
		p, _ := computeReviewDialogHeights(ctrl.uiCtx.Size().Get().Height)
		return s.Px(p)
	}
	bodyMaxH := func() s.Length {
		_, b := computeReviewDialogHeights(ctrl.uiCtx.Size().Get().Height)
		return s.Px(b)
	}

	// R3: Guard reviewOpen against Escape / backdrop dismissal while ConfirmReview is actively
	// submitting in the background, and wipe transient review secrets whenever dismissed while idle.
	mygoui.Watch(
		func() bool { return pc.reviewOpen.Get() },
		func(open, prev bool) {
			if !open && prev {
				if pc.reviewSubmitting.Load() {
					pc.reviewOpen.Set(true)
					return
				}
				if pc.reviewState.Peek() != nil {
					pc.clearReviewTransientState()
				}
			}
		},
	)

	mygoui.DialogBase(pc.reviewOpen, func(backdrop, panel mygoui.Element) {
		backdrop.Style(
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(20),
			s.Background(s.RGBA(22, 22, 21, 0.36)),
		)
		panel.
			Label("plugin-review-dialog").
			Style(
				s.Width(640),
				s.MaxWidth(s.Fill),
				s.MaxHeight(panelMaxH),
				s.Padding(20),
				s.Gap(12),
				s.Radius(paperSky.RadiusDialog),
				s.Background(paperSky.SurfaceElevated),
				s.BorderWidth(1),
				s.BorderColor(paperSky.BorderDefault),
				s.Overflow(s.Clip),
				s.Shadow(s.BoxShadow{Y: 12, Blur: 32, Color: s.RGBA(22, 22, 21, 0.16)}),
			)

		mygoui.DynamicOn(
			func() int {
				rs := pc.reviewState.Get()
				if rs == nil {
					return 0
				}
				return rs.Generation
			},
			func(gen int) {
				if gen == 0 {
					return
				}
				rs := pc.reviewState.Peek()
				if rs == nil || rs.Preview == nil {
					return
				}
				preview := rs.Preview
				m := preview.Manifest
				isReauth := rs.Mode == reviewModeReauthorize

				// 1. Pinned Header
				mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8), s.NoShrink(true)).Children(func() {
					title := "静态权限审查与授权确认"
					if isReauth {
						if rs.IsUpgrade {
							title = "审阅官方插件升级与权限差异"
						} else {
							title = "重新审阅权限与制品哈希"
						}
					}
					mygoui.Text(title).Style(
						s.FontSize(18),
						s.FontWeight(s.Bold),
						s.TextColor(paperSky.TextPrimary),
					)
					renderPluginRoleBadge(domain.PluginKind(m.Role))
					mygoui.Text("零代码执行预审").Style(
						s.FontSize(12),
						s.TextColor(paperSky.AgentFg),
						s.Background(paperSky.AgentBg),
						s.Padding(2, 8),
						s.Radius(paperSky.RadiusControl),
					)
				})

				// 2. Bounded Scrollable Middle Body
				mygoui.ScrollView().
					Label("plugin-review-scroll").
					Style(
						s.Width(s.Fill),
						s.MaxHeight(bodyMaxH),
						s.Shrink(1),
					).
					Children(func() {
						mygoui.Column().Style(s.Width(s.Fill), s.PaddingRight(10), s.Gap(14)).Children(func() {
							// Identity & SHA-256 / Manifest Hash summary
							mygoui.Column().
								Style(
									s.Width(s.Fill),
									s.Padding(12, 14),
									s.Gap(6),
									s.Radius(paperSky.RadiusSurface),
									s.Background(paperSky.SurfaceCanvas),
								).
								Children(func() {
									renderPluginMetaRow("插件名称与版本", fmt.Sprintf("%s · v%s", m.Name, m.Version), false)
									if isReauth && rs.IsUpgrade && rs.UpgradeFromVersion != "" {
										renderPluginMetaRow("版本升级路径", fmt.Sprintf("v%s → v%s（保留原配置、凭据与暂停状态）", rs.UpgradeFromVersion, m.Version), true)
									}
									renderPluginMetaRow("角色类型", formatPluginRoleLabel(domain.PluginKind(m.Role)), false)
									renderPluginMetaRow("制品文件", formatArtifactBasename(preview.ArtifactPath), false)
									renderPluginMetaRow("制品 SHA-256", shortDigest(preview.ArtifactSHA256), true)
									renderPluginMetaRow("清单规范化哈希", shortDigest(preview.ManifestHash), true)
									if isReauth {
										renderPluginMetaRow("原授权 SHA-256", shortDigest(rs.OldApprovedSHA256), true)
										if rs.OldManifestHash != "" {
											renderPluginMetaRow("原清单哈希", shortDigest(rs.OldManifestHash), true)
										}
									}
								})

							// Reauthorization diff highlight
							if isReauth && len(rs.PermissionDiffs) > 0 {
								mygoui.Column().
									Label("reauth-diff-section").
									Style(
										s.Width(s.Fill),
										s.Padding(12, 14),
										s.Gap(6),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.WarningBg),
									).
									Children(func() {
										mygoui.Text("检测到以下制品与权限变化").Style(
											s.FontSize(13),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.WarningFg),
										)
										for _, d := range rs.PermissionDiffs {
											mygoui.Text("• "+d).Style(
												s.Width(s.Fill),
												s.FontSize(12),
												s.TextColor(paperSky.TextPrimary),
											)
										}
									})
							}

							// Static Permissions Breakdown
							mygoui.Column().
								Style(
									s.Width(s.Fill),
									s.Padding(12, 14),
									s.Gap(8),
									s.Radius(paperSky.RadiusSurface),
									s.Background(paperSky.SurfaceCanvas),
								).
								Children(func() {
									mygoui.Text("静态权限声明").Style(
										s.FontSize(13),
										s.FontWeight(s.Semibold),
										s.TextColor(paperSky.TextPrimary),
									)

									staticHosts := "无静态域名"
									if len(m.Permissions.Network.Hosts) > 0 {
										staticHosts = strings.Join(m.Permissions.Network.Hosts, "、")
									}
									renderPluginMetaRow("声明静态域名", staticHosts, true)

									deriveRules := "无配置派生域名"
									if len(m.Permissions.Network.DeriveHostsFromConfig) > 0 {
										deriveRules = strings.Join(m.Permissions.Network.DeriveHostsFromConfig, "、")
									}
									renderPluginMetaRow("配置派生域名规则", deriveRules, true)

									redirectText := "禁止跟随重定向"
									if m.Permissions.Network.AllowPublicRedirects {
										maxR := m.Permissions.Network.MaxRedirects
										if maxR <= 0 {
											maxR = plugins.DefaultMaxRedirects
										}
										redirectText = fmt.Sprintf("允许公开无凭据源有限跳重定向（最多 %d 跳）", maxR)
									}
									renderPluginMetaRow("重定向策略", redirectText, false)

									exportsText := "标准生命周期入口"
									if len(m.Exports) > 0 {
										exportsText = strings.Join(m.Exports, "、")
									}
									renderPluginMetaRow("声明能力入口", exportsText, true)

									secretsText := "无需凭据"
									if len(m.Permissions.Secrets) > 0 {
										secretsText = strings.Join(m.Permissions.Secrets, "、")
									}
									renderPluginMetaRow("声明凭据槽位", secretsText, true)

									if nonDefaultLimits := formatNonDefaultRuntimeLimits(m.Limits); len(nonDefaultLimits) > 0 {
										mygoui.Column().
											Label("review-runtime-limits").
											Style(
												s.Width(s.Fill),
												s.Padding(8, 10),
												s.Gap(4),
												s.Radius(paperSky.RadiusControl),
												s.Background(paperSky.SurfaceElevated),
												s.BorderWidth(1),
												s.BorderColor(paperSky.BorderSubtle),
											).
											Children(func() {
												mygoui.Text("非默认运行预算（受宿主上限约束）").Style(
													s.FontSize(12),
													s.FontWeight(s.Semibold),
													s.TextColor(paperSky.TextAccent),
												)
												for _, item := range nonDefaultLimits {
													renderPluginMetaRow(item.Label, item.Value, true)
												}
											})
									}

									if len(m.Permissions.AuthBindings) > 0 {
										mygoui.Column().
											Label("review-auth-bindings").
											Style(s.Width(s.Fill), s.Gap(4)).
											Children(func() {
												mygoui.Text("五元组凭据注入规则").Style(
													s.FontSize(12),
													s.FontWeight(s.Semibold),
													s.TextColor(paperSky.TextMuted),
												)
												for _, b := range m.Permissions.AuthBindings {
													mygoui.Text("• "+formatAuthBindingDetail(b)).Style(
														s.Width(s.Fill),
														s.FontSize(12),
														s.FontFeatures("tnum"),
														s.TextColor(paperSky.TextPrimary),
													)
												}
											})
									}
									if isReauth && (len(rs.ResolvedDerivedHosts) > 0 || len(rs.ResolvedLoopbacks) > 0 || len(rs.ResolvedDerivedAuth) > 0 || rs.ResolvedIMAPEndpoint != nil) {
										mygoui.Column().
											Label("reauth-resolved-derived").
											Style(s.Width(s.Fill), s.Gap(4)).
											Children(func() {
												mygoui.Text("按当前配置解析的实际派生目标").Style(
													s.FontSize(12),
													s.FontWeight(s.Semibold),
													s.TextColor(paperSky.TextMuted),
												)
												if len(rs.ResolvedDerivedHosts) > 0 {
													renderPluginMetaRow("当前派生域名", strings.Join(rs.ResolvedDerivedHosts, "、"), true)
												}
												if len(rs.ResolvedLoopbacks) > 0 {
													renderPluginMetaRow("当前派生回环地址", strings.Join(rs.ResolvedLoopbacks, "、"), true)
												}
												if rs.ResolvedIMAPEndpoint != nil {
													renderPluginMetaRow("当前派生只读 IMAP 端点", fmt.Sprintf("imaps://%s:%d（凭据=%s）", rs.ResolvedIMAPEndpoint.Host, rs.ResolvedIMAPEndpoint.Port, rs.ResolvedIMAPEndpoint.SecretRef), true)
												}
												for _, db := range rs.ResolvedDerivedAuth {
													mygoui.Text("• "+formatAuthBindingDetail(db)).Style(
														s.Width(s.Fill),
														s.FontSize(12),
														s.FontFeatures("tnum"),
														s.TextColor(paperSky.TextPrimary),
													)
												}
											})
									}
									if len(m.Permissions.CryptoHMACSecrets) > 0 {
										renderPluginMetaRow("HMAC 签名凭据", strings.Join(m.Permissions.CryptoHMACSecrets, "、"), true)
									}
								})

							// Dedicated Read-Only IMAP Email Access Permission Block
							if m.Permissions.IMAP != nil {
								imapPerm := m.Permissions.IMAP
								mygoui.Column().
									Label("review-imap-permissions").
									Style(
										s.Width(s.Fill),
										s.Padding(12, 14),
										s.Gap(6),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.SurfaceCanvas),
										s.BorderWidth(1),
										s.BorderColor(paperSky.BorderSubtle),
									).
									Children(func() {
										mygoui.Text("只读 IMAP 邮箱接入").Style(
											s.FontSize(13),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.TextPrimary),
										)
										if isReauth {
											endpointText := fmt.Sprintf("由配置 %s / %s 派生", imapPerm.FromConfigHostKey, imapPerm.FromConfigPortKey)
											if rs.ResolvedIMAPEndpoint != nil {
												endpointText = fmt.Sprintf("imaps://%s:%d", rs.ResolvedIMAPEndpoint.Host, rs.ResolvedIMAPEndpoint.Port)
											}
											userText := fmt.Sprintf("由配置 %s 提供", imapPerm.FromConfigUsernameKey)
											if rs.ResolvedIMAPUsername != "" {
												userText = rs.ResolvedIMAPUsername
											}
											renderPluginMetaRow("目标服务器与端口", endpointText, true)
											renderPluginMetaRow("邮箱账号", userText, true)
										} else {
											mygoui.DynamicOn(
												func() string {
													return pc.reviewDerivedPreview.Get().Fingerprint
												},
												func(_ string) {
													dp := pc.reviewDerivedPreview.Peek()
													endpointText := fmt.Sprintf("填写下方 %s 与 %s 后实时显示", imapPerm.FromConfigHostKey, imapPerm.FromConfigPortKey)
													if dp.IMAPEndpoint != nil {
														endpointText = fmt.Sprintf("imaps://%s:%d", dp.IMAPEndpoint.Host, dp.IMAPEndpoint.Port)
													}
													userText := fmt.Sprintf("填写下方 %s 后实时显示", imapPerm.FromConfigUsernameKey)
													if dp.IMAPUsername != "" {
														userText = dp.IMAPUsername
													}
													renderPluginMetaRow("目标服务器与端口", endpointText, true)
													renderPluginMetaRow("邮箱账号", userText, true)
												},
											)
										}
										renderPluginMetaRow("凭据槽位", imapPerm.SecretRef+"（应用专用密码，强绑定至主机与端口）", true)
										renderPluginMetaRow("传输与只读限制", "强制 Implicit TLS（TLS 1.2+，禁明文与 STARTTLS）· 仅只读（EXAMINE + BODY.PEEK，绝不标记已读/移动/删除，不下载附件正文）", false)
										mygoui.Text("本地存储与隐私说明：已同步的邮件正文默认永久保存在本地 SQLite 数据库中（可在「数据保留」设置中按需开启归档清理）；该邮箱来源安装后默认不向本地 MCP（AI 客户端）暴露，您可在插件详情页按需手动开启。").Style(
											s.Width(s.Fill),
											s.FontSize(12),
											s.TextColor(paperSky.TextSecondary),
										)
									})
							}

							// Install-mode live derived targets & 5-tuple auth preview (updates as user edits config fields)
							if !isReauth && (len(m.Permissions.Network.DeriveHostsFromConfig) > 0 || len(collectAuthDerivedConfigKeys(&m)) > 0 || m.Permissions.IMAP != nil) {
								mygoui.Column().
									Label("install-resolved-derived").
									Style(
										s.Width(s.Fill),
										s.Padding(12, 14),
										s.Gap(6),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.SurfaceCanvas),
										s.BorderWidth(1),
										s.BorderColor(paperSky.BorderSubtle),
									).
									Children(func() {
										mygoui.Text("实时解析的具体派生目标与凭据路径").Style(
											s.FontSize(13),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.TextPrimary),
										)
										mygoui.DynamicOn(
											func() string {
												return pc.reviewDerivedPreview.Get().Fingerprint
											},
											func(_ string) {
												dp := pc.reviewDerivedPreview.Peek()
												if dp.Error != "" {
													mygoui.Text("当前输入暂无法解析为有效派生目标："+dp.Error).Style(
														s.Width(s.Fill),
														s.FontSize(12),
														s.TextColor(paperSky.WarningFg),
													)
													return
												}
												if len(dp.Hosts) == 0 && len(dp.Loopbacks) == 0 && len(dp.AuthBindings) == 0 && dp.IMAPEndpoint == nil {
													mygoui.Text("在下方填写配置项后，此处将实时预览具体派生域名、只读 IMAP 端点与五元组凭据注入路径。").Style(
														s.Width(s.Fill),
														s.FontSize(12),
														s.TextColor(paperSky.TextMuted),
													)
													return
												}
												if len(dp.Hosts) > 0 {
													renderPluginMetaRow("实时派生域名", strings.Join(dp.Hosts, "、"), true)
												}
												if len(dp.Loopbacks) > 0 {
													renderPluginMetaRow("实时派生回环地址", strings.Join(dp.Loopbacks, "、"), true)
												}
												if dp.IMAPEndpoint != nil {
													renderPluginMetaRow("实时派生只读 IMAP 端点", fmt.Sprintf("imaps://%s:%d（凭据=%s）", dp.IMAPEndpoint.Host, dp.IMAPEndpoint.Port, dp.IMAPEndpoint.SecretRef), true)
												}
												for _, db := range dp.AuthBindings {
													mygoui.Text("• "+formatAuthBindingDetail(db)).Style(
														s.Width(s.Fill),
														s.FontSize(12),
														s.FontFeatures("tnum"),
														s.TextColor(paperSky.TextPrimary),
													)
												}
											},
										)
									})
							}

							// Loopback risk warning banner if allow_loopback_config is true
							if m.Permissions.Network.AllowLoopbackConfig {
								mygoui.Column().
									Label("review-loopback-warning").
									Style(
										s.Width(s.Fill),
										s.Padding(12, 14),
										s.Gap(6),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.WarningBg),
									).
									Children(func() {
										mygoui.Text("本机回环地址访问风险提示").Style(
											s.FontSize(13),
											s.FontWeight(s.Bold),
											s.TextColor(paperSky.WarningFg),
										)
										mygoui.Text("此插件声明了本机回环地址配置权限（allow_loopback_config）。授权后，宿主仅会放行您在配置中显式指定的精确本机主机与端口，其余内网与元数据地址仍会被严格拦截。").Style(
											s.Width(s.Fill),
											s.FontSize(12),
											s.TextColor(paperSky.TextSecondary),
										)
									})
							}

							// Install-only: Source Restore vs New Independent Source explicit choice (when tombstones exist)
							if !isReauth && m.Role == plugins.RoleSource && len(rs.TombstonedSources) > 0 {
								renderSourceRestoreChoiceSection(pc, rs.TombstonedSources)
							}

							// Install-only: Display name, Target strategy, Manifest-driven initial config, Write-only secrets
							if !isReauth {
								mygoui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
									mygoui.Text("初始实例与配置").Style(
										s.FontSize(14),
										s.FontWeight(s.Semibold),
										s.TextColor(paperSky.TextPrimary),
									)

									// Display name
									mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
										mygoui.Text("显示名称").Style(s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.TextSecondary))
										ti := mygoui.TextInput(pc.reviewDisplayName).Placeholder(m.Name)
										ti.Label("review-display-name").Style(textFieldStyle(), s.Width(s.Fill))
									})

									// Target-specific target_id & retry strategy
									if m.Role == plugins.RoleTarget {
										mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
											mygoui.Text("目标标识").Style(s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.TextSecondary))
											ti := mygoui.TextInput(pc.reviewTargetID).Placeholder("例如 webhook-default")
											ti.Label("review-target-id").Style(textFieldStyle(), s.Width(s.Fill))
										})
										renderTargetDeliveryStrategyEditor(
											pc.reviewTargetIdem,
											pc.reviewTargetMaxAttempts,
											"review-target",
											nil,
										)
									}

									// Dynamic config fields strictly driven by Manifest config_schema
									for _, sp := range rs.ConfigSpecs {
										spec := sp
										renderSchemaConfigField(
											spec,
											pc.reviewCfgStrSignals[spec.Key],
											pc.reviewCfgBoolSignals[spec.Key],
											"review-cfg-"+spec.Key,
											pc.recomputeReviewDerivedTargets,
										)
									}

									// Write-only initial secrets
									if len(m.Permissions.Secrets) > 0 {
										mygoui.Text("初始凭据（只写不回显，可留空稍后设置）").Style(
											s.FontSize(13),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.TextPrimary),
										)
										for _, secRef := range m.Permissions.Secrets {
											ref := secRef
											optional := isSecretSlotOptional(&m, ref)
											sig := pc.reviewSecretInputs[ref]
											placeholder := "输入初始凭据（不会回显或写入配置表）"
											if optional {
												placeholder = "输入初始凭据（可选，可留空，不会回显或写入配置表）"
											}
											mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
												mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
													mygoui.Text(ref).Style(s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.TextSecondary))
													if optional {
														mygoui.Text("可选").Style(
															s.FontSize(11),
															s.FontWeight(s.Medium),
															s.TextColor(paperSky.TextAccent),
															s.Background(paperSky.AccentSoft),
															s.Padding(1, 6),
															s.Radius(paperSky.RadiusControl),
															s.NoShrink(true),
														)
													}
												})
												ti := mygoui.TextInput(sig).
													Password(true).
													Placeholder(placeholder)
												ti.Label("review-secret-"+ref).Style(textFieldStyle(), s.Width(s.Fill))
											})
										}
									}
								})
							}
						})
					})

				// 3. Pinned Footer: Loopback explicit confirmation + Error + Cancel/Confirm buttons
				mygoui.Column().
					Label("plugin-review-footer").
					Style(s.Width(s.Fill), s.Gap(10), s.NoShrink(true)).
					Children(func() {
						if m.Permissions.Network.AllowLoopbackConfig {
							mygoui.Checkbox(
								pc.reviewLoopbackConfirmed,
								"我已了解本机回环地址访问风险，确认仅授权我配置的精确本机地址",
							).
								Label("确认本机回环风险勾选框").
								Style(s.Width(s.Fill), s.FontSize(12), s.TextColor(paperSky.TextPrimary))
						}

						mygoui.Show(func() bool { return pc.reviewError.Get() != "" }, func() {
							mygoui.Row().
								Label("plugin-review-error").
								Style(
									s.Width(s.Fill),
									s.Padding(8, 10),
									s.Radius(paperSky.RadiusControl),
									s.Background(paperSky.DangerBg),
								).
								Children(func() {
									mygoui.Text(func() string { return pc.reviewError.Get() }).Style(
										s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.DangerFg),
									)
								})
						})

						mygoui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
							cancelDisabled := func() bool { return pc.reviewBusy.Get() }
							mygoui.Button("取消").
								Label("取消插件授权").
								Disabled(cancelDisabled).
								Style(
									s.FontSize(13),
									s.FontWeight(s.Medium),
									s.Padding(8, 16),
									s.Radius(paperSky.RadiusControl),
									s.Background(paperSky.SurfaceElevated),
									s.TextColor(paperSky.TextPrimary),
									s.BorderWidth(1),
									s.BorderColor(paperSky.BorderDefault),
									s.Hover(s.Background(paperSky.SurfaceSubtle)),
									s.When(cancelDisabled, disabledActionButtonStyle()),
								).
								OnClick(pc.CancelReview)

							confirmText := "确认授权并安装"
							confirmLabel := "确认授权并安装"
							if isReauth {
								if rs.IsUpgrade {
									confirmText = "确认升级并授权"
									confirmLabel = "确认升级并授权"
								} else {
									confirmText = "确认重新授权"
									confirmLabel = "确认重新授权"
								}
							}
							needsLoopback := m.Permissions.Network.AllowLoopbackConfig
							isDisabled := func() bool {
								return pc.reviewBusy.Get() || (needsLoopback && !pc.reviewLoopbackConfirmed.Get())
							}
							mygoui.Button(confirmText).
								Label(confirmLabel).
								Disabled(isDisabled).
								Style(
									primaryActionButtonStyle(),
									s.When(isDisabled, disabledActionButtonStyle()),
								).
								OnClick(pc.ConfirmReview)
						})
					})
			},
		)
	})
}

// renderSourceRestoreChoiceSection renders the explicit New Independent Source vs Restore Historical Source
// selector when installing a Source plugin that has restorable tombstoned sources under the same plugin_id.
func renderSourceRestoreChoiceSection(pc *pluginsController, tombstones []domain.Source) {
	isNew := func() bool { return pc.reviewRestoreMode.Get() != "restore" }
	isRestore := func() bool { return pc.reviewRestoreMode.Get() == "restore" }

	mygoui.Column().
		Label("review-source-restore-section").
		Style(
			s.Width(s.Fill),
			s.Padding(12, 14),
			s.Gap(10),
			s.Radius(paperSky.RadiusSurface),
			s.Background(paperSky.SurfaceCanvas),
			s.BorderWidth(1),
			s.BorderColor(paperSky.BorderSubtle),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
				mygoui.Text("历史来源归属选择").Style(
					s.FontSize(13),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
				)
				mygoui.Text(fmt.Sprintf("发现 %d 个已卸载历史来源", len(tombstones))).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextAccent),
					s.Background(paperSky.AccentSoft),
					s.Padding(2, 8),
					s.Radius(paperSky.RadiusControl),
				)
			})

			// Explicit two-choice selector: New Independent Source (default) vs Restore Historical Source
			mygoui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Stretch)).Children(func() {
				mygoui.Column().
					Label("restore-mode-new").
					Style(
						s.Grow(1),
						s.Width(0),
						s.Padding(10, 12),
						s.Gap(4),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.SurfaceElevated),
						s.BorderWidth(1),
						s.BorderColor(paperSky.BorderDefault),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(paperSky.SurfaceSubtle)),
						s.When(isNew,
							s.Background(paperSky.AccentSoft),
							s.BorderColor(paperSky.AccentPrimary),
						),
					).
					OnClick(func() { pc.SelectReviewRestoreMode("new") }).
					Children(func() {
						mygoui.Text("新建独立来源（默认）").Style(
							s.FontSize(13),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.TextPrimary),
							s.When(isNew, s.TextColor(paperSky.TextAccent)),
						)
						mygoui.Text("作为全新来源接入，与历史已卸载来源的观测和分拣记录完全隔离。").Style(
							s.Width(s.Fill),
							s.FontSize(12),
							s.TextColor(paperSky.TextSecondary),
						)
					})

				mygoui.Column().
					Label("restore-mode-restore").
					Style(
						s.Grow(1),
						s.Width(0),
						s.Padding(10, 12),
						s.Gap(4),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.SurfaceElevated),
						s.BorderWidth(1),
						s.BorderColor(paperSky.BorderDefault),
						s.Cursor(s.CursorPointer),
						s.Hover(s.Background(paperSky.SurfaceSubtle)),
						s.When(isRestore,
							s.Background(paperSky.AccentSoft),
							s.BorderColor(paperSky.AccentPrimary),
						),
					).
					OnClick(func() { pc.SelectReviewRestoreMode("restore") }).
					Children(func() {
						mygoui.Text("恢复历史来源").Style(
							s.FontSize(13),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.TextPrimary),
							s.When(isRestore, s.TextColor(paperSky.TextAccent)),
						)
						mygoui.Text("将本次新安装实例重新绑定至下方选中的历史已卸载来源，延续既有实体时间线。").Style(
							s.Width(s.Fill),
							s.FontSize(12),
							s.TextColor(paperSky.TextSecondary),
						)
					})
			})

			// Tombstoned source picker + mandatory security & lookback notices when restore mode is chosen
			mygoui.Show(isRestore, func() {
				mygoui.Column().
					Label("restore-source-picker").
					Style(s.Width(s.Fill), s.Gap(8)).
					Children(func() {
						mygoui.Text("选择要恢复的历史来源").Style(
							s.FontSize(12),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.TextSecondary),
						)

						for _, src := range tombstones {
							sItem := src
							srcKey := sItem.SourceKey
							dispName := strings.TrimSpace(sItem.DisplayName)
							if dispName == "" {
								dispName = formatShortID(srcKey)
							}
							isPicked := func() bool { return pc.reviewRestoreSourceKey.Get() == srcKey }

							mygoui.Row().
								Label("restore-source-opt-"+srcKey).
								Style(
									s.Width(s.Fill),
									s.Align(s.Center),
									s.Gap(8),
									s.Padding(8, 10),
									s.Radius(paperSky.RadiusControl),
									s.Background(paperSky.SurfaceElevated),
									s.BorderWidth(1),
									s.BorderColor(paperSky.BorderDefault),
									s.Cursor(s.CursorPointer),
									s.Hover(s.Background(paperSky.SurfaceSubtle)),
									s.When(isPicked,
										s.Background(paperSky.AccentSoft),
										s.BorderColor(paperSky.AccentPrimary),
									),
								).
								OnClick(func() { pc.SelectReviewRestoreSource(srcKey) }).
								Children(func() {
									mygoui.Text(dispName).Style(
										s.Grow(1),
										s.Width(0),
										s.FontSize(13),
										s.FontWeight(s.Medium),
										s.TextColor(paperSky.TextPrimary),
										s.MaxLines(1),
										s.Ellipsis("…"),
										s.When(isPicked, s.TextColor(paperSky.TextAccent), s.FontWeight(s.Semibold)),
									)
									mygoui.Text(fmt.Sprintf("卸载于 %s · %s", formatCompactTimestamp(sItem.UpdatedAt), formatShortID(srcKey))).Style(
										s.FontSize(12),
										s.FontFeatures("tnum"),
										s.TextColor(paperSky.TextMuted),
										s.NoShrink(true),
									)
								})
						}

						// Mandatory security isolation & lookback window boundary notices
						mygoui.Column().
							Label("restore-source-notices").
							Style(
								s.Width(s.Fill),
								s.Padding(10, 12),
								s.Gap(6),
								s.Radius(paperSky.RadiusControl),
								s.Background(paperSky.WarningBg),
							).
							Children(func() {
								mygoui.Text("恢复历史来源须知").Style(
									s.FontSize(12),
									s.FontWeight(s.Bold),
									s.TextColor(paperSky.WarningFg),
								)
								mygoui.Text("1. 权限与凭据隔离：新制品将接入该历史来源的既有观测与分拣记录，绝不继承旧授权或旧凭据。").Style(
									s.Width(s.Fill),
									s.FontSize(12),
									s.TextColor(paperSky.TextPrimary),
								)
								mygoui.Text("2. 回看窗口边界：恢复后首扫仍受回看窗口与首扫上限约束，停机超过回看窗口的极旧状态变更不自动回溯。").Style(
									s.Width(s.Fill),
									s.FontSize(12),
									s.TextColor(paperSky.TextPrimary),
								)
							})
					})
			})
		})
}

// renderPluginUninstallDialog displays a secondary confirmation modal before uninstalling a plugin.
func renderPluginUninstallDialog(ctrl *inboxController) {
	pc := ctrl.plugins
	if pc == nil {
		return
	}

	mygoui.DialogBase(pc.uninstallOpen, func(backdrop, panel mygoui.Element) {
		backdrop.Style(
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(20),
			s.Background(s.RGBA(22, 22, 21, 0.36)),
		)
		panel.
			Label("plugin-uninstall-dialog").
			Style(
				s.Width(460),
				s.MaxWidth(s.Fill),
				s.Padding(20),
				s.Gap(12),
				s.Radius(paperSky.RadiusDialog),
				s.Background(paperSky.SurfaceElevated),
				s.BorderWidth(1),
				s.BorderColor(paperSky.BorderDefault),
				s.Shadow(s.BoxShadow{Y: 12, Blur: 32, Color: s.RGBA(22, 22, 21, 0.16)}),
			)

		mygoui.DynamicOn(
			func() string {
				t := pc.uninstallTarget.Get()
				if t == nil {
					return ""
				}
				return t.InstanceID
			},
			func(id string) {
				if id == "" {
					return
				}
				target := pc.uninstallTarget.Peek()
				if target == nil {
					return
				}

				mygoui.Text("确认卸载插件").Style(
					s.FontSize(18),
					s.FontWeight(s.Bold),
					s.TextColor(paperSky.TextPrimary),
				)
				mygoui.Text(fmt.Sprintf("即将卸载「%s」（%s）。此操作会停止该插件的所有后台调度与运行任务，清除其隔离缓存与保存的凭据。", target.DisplayName, formatPluginRoleLabel(target.Kind))).Style(
					s.Width(s.Fill),
					s.FontSize(13),
					s.TextColor(paperSky.TextSecondary),
				)
				if target.Kind == domain.PluginKindSource {
					mygoui.Text("历史观测记录、分拣状态与来源名称将完整保留；日后重装同一插件时，可选择恢复该历史来源或新建独立来源。").Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.TextColor(paperSky.TextSecondary),
						s.Background(paperSky.SurfaceCanvas),
						s.Padding(8, 10),
						s.Radius(paperSky.RadiusControl),
					)
				}
				if target.Kind == domain.PluginKindTarget {
					mygoui.Text("目标配置将被软删除以保留历史交付记录，既有在途交付不会改投至其他目标。").Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.TextColor(paperSky.WarningFg),
						s.Background(paperSky.WarningBg),
						s.Padding(8, 10),
						s.Radius(paperSky.RadiusControl),
					)
				}

				mygoui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8), s.Padding(6, 0, 0, 0)).Children(func() {
					mygoui.Button("取消").
						Label("取消卸载插件").
						Style(secondaryCompactButtonStyle()).
						OnClick(pc.CancelUninstall)
					mygoui.Button("确认卸载").
						Label("确认卸载插件").
						Style(dangerCompactButtonStyle()).
						OnClick(pc.ConfirmUninstall)
				})
			},
		)
	})
}
