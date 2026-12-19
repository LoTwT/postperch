package ui

import (
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

type pluginsPaneWidths struct {
	List   float32
	Detail float32
}

// computePluginsPaneWidths enforces self-controlled master-detail widths for Plugins Management:
//   - At 900px: nav=216, divider=1, avail=683 -> list=248, divider=1, detail=434
//   - At 1280px: nav=224, divider=1, avail=1055 -> list=320, divider=1, detail=734
func computePluginsPaneWidths(windowWidth float32) pluginsPaneWidths {
	if windowWidth <= 0 {
		windowWidth = defaultWindowWidth
	}
	navW := computeThreePaneWidths(windowWidth).Nav
	avail := windowWidth - navW - 1
	if avail <= 0 {
		return pluginsPaneWidths{}
	}
	const (
		minList   float32 = 248
		maxList   float32 = 320
		minDetail float32 = 380
		divider   float32 = 1
	)
	t := (windowWidth - 900) / (1280 - 900)
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	list := roundTo4(minList + (maxList-minList)*t)
	detail := avail - list - divider
	if detail < minDetail {
		detail = minDetail
		list = avail - detail - divider
		if list < 220 {
			list = 220
			detail = avail - list - divider
		}
	}
	if list < 0 {
		list = 0
	}
	if detail < 0 {
		detail = 0
	}
	return pluginsPaneWidths{List: list, Detail: detail}
}

func renderPluginsWorkspace(ctrl *inboxController) {
	pc := ctrl.plugins
	if pc == nil {
		return
	}

	mygoui.Row().
		Label("plugins-workspace").
		Style(
			s.Grow(1),
			s.Width(0),
			s.Height(s.Fill),
			s.Overflow(s.Clip),
		).
		Children(func() {
			mygoui.Show(
				func() bool { return len(pc.instances.Get()) == 0 },
				func() {
					renderPluginsEmptyWorkspace(ctrl, pc)
				},
				func() {
					renderPluginsListPane(ctrl, pc)
					renderSubtleVerticalRule()
					renderPluginsDetailPane(ctrl, pc)
				},
			)
		})
}

func renderPluginsEmptyWorkspace(ctrl *inboxController, pc *pluginsController) {
	mygoui.Column().
		Label("plugins-empty-workspace").
		Style(
			s.Grow(1),
			s.Width(0),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceElevated),
			s.Overflow(s.Clip),
		).
		Children(func() {
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			mygoui.ScrollView().
				Style(s.Grow(1), s.Height(0), s.Width(s.Fill)).
				Children(func() {
					mygoui.Column().
						Style(
							s.Width(s.Fill),
							s.Align(s.Center),
							s.Padding(36, 24),
							s.Gap(16),
						).
						Children(func() {
							mygoui.Column().
								Style(
									s.Width(s.Fill),
									s.MaxWidth(620),
									s.Align(s.Center),
									s.Gap(12),
								).
								Children(func() {
									mygoui.Text("尚未安装任何插件").Style(
										s.FontSize(20),
										s.FontWeight(s.Bold),
										s.TextColor(paperSky.TextPrimary),
									)
									mygoui.Text("全新安装默认不包含任何预装或内置测试插件。选择官方目录条目或本地单文件插件（.ts / .js）后，宿主将在零代码执行的前提下静态解析权限清单，待您确认授权后再安装。").Style(
										s.FontSize(14),
										s.TextColor(paperSky.TextSecondary),
										s.TextAlign(s.Center),
									)

									mygoui.Row().Style(s.Gap(10), s.Align(s.Center), s.Padding(8, 0, 4, 0)).Children(func() {
										mygoui.Button("选择本地插件文件").
											Label("选择本地插件文件").
											Style(primaryActionButtonStyle()).
											OnClick(pc.PickAndPreviewPlugin)
									})

									// Official Plugin Catalog (zero-privilege static review entry)
									renderOfficialPluginCatalogSection(pc, false)

									// Direct path entry for power users and deterministic tests
									mygoui.Column().
										Style(
											s.Width(s.Fill),
											s.Padding(16),
											s.Gap(8),
											s.Radius(paperSky.RadiusSurface),
											s.Background(paperSky.SurfaceCanvas),
										).
										Children(func() {
											mygoui.Text("或直接输入本地单文件插件路径").Style(
												s.FontSize(12),
												s.FontWeight(s.Medium),
												s.TextColor(paperSky.TextSecondary),
											)
											mygoui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
												ti := mygoui.TextInput(pc.importPathInput).
													Placeholder("/path/to/plugin.ts").
													OnSubmit(func() {
														pc.OpenInstallPreview(pc.importPathInput.Peek())
													})
												ti.Label("插件路径输入").Style(textFieldStyle(), s.Grow(1), s.Width(0))
												mygoui.Button("静态审查并导入").
													Label("静态审查并导入").
													Style(secondaryCompactButtonStyle()).
													OnClick(func() {
														pc.OpenInstallPreview(pc.importPathInput.Peek())
													})
											})
										})

									renderPluginFeedbackBanners(pc)
								})
						})
				})
		})
}

func renderPluginsListPane(ctrl *inboxController, pc *pluginsController) {
	mygoui.Column().
		Label("plugins-list-pane").
		Style(
			s.Width(func() s.Length {
				w := computePluginsPaneWidths(ctrl.uiCtx.Size().Get().Width)
				return s.Px(w.List)
			}),
			s.NoShrink(true),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceCanvas),
			s.Overflow(s.Clip),
		).
		Children(func() {
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			// List header + Import trigger
			mygoui.Column().
				Style(
					s.Width(s.Fill),
					s.Padding(0, 16, 12, 16),
					s.Gap(8),
					s.NoShrink(true),
				).
				Children(func() {
					mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						mygoui.Text("插件管理").Style(
							s.FontSize(18),
							s.FontWeight(s.Bold),
							s.TextColor(paperSky.TextPrimary),
						)
						mygoui.Spacer()
						mygoui.Button("导入插件").
							Label("导入插件").
							Style(primaryCompactButtonStyle()).
							OnClick(func() {
								if pc.opts.PickPluginFile != nil {
									pc.PickAndPreviewPlugin()
									return
								}
								pc.showImportBar.Set(!pc.showImportBar.Peek())
							})
					})

					mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						mygoui.Text(func() string {
							return fmt.Sprintf("已安装 %d 个实例", len(pc.instances.Get()))
						}).Style(
							s.FontSize(12),
							s.FontFeatures("tnum"),
							s.TextColor(paperSky.TextMuted),
						)
						mygoui.Spacer()
						mygoui.Button("按路径导入").
							Label("切换路径导入栏").
							Style(subtleTinyButtonStyle()).
							OnClick(func() {
								pc.showImportBar.Set(!pc.showImportBar.Peek())
							})
					})

					mygoui.Show(func() bool { return pc.showImportBar.Get() }, func() {
						mygoui.Column().
							Label("plugins-import-bar").
							Style(
								s.Width(s.Fill),
								s.Padding(10),
								s.Gap(8),
								s.Radius(paperSky.RadiusSurface),
								s.Background(paperSky.SurfaceElevated),
							).
							Children(func() {
								mygoui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
									mygoui.Button("浏览文件").
										Label("选择本地插件文件").
										Style(secondaryCompactButtonStyle()).
										OnClick(pc.PickAndPreviewPlugin)
								})
								mygoui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
									ti := mygoui.TextInput(pc.importPathInput).
										Placeholder("输入本地插件文件路径").
										OnSubmit(func() {
											pc.OpenInstallPreview(pc.importPathInput.Peek())
										})
									ti.Label("插件路径输入").Style(textFieldStyle(), s.Grow(1), s.Width(0))
									mygoui.Button("审查").
										Label("静态审查并导入").
										Style(primaryCompactButtonStyle()).
										OnClick(func() {
											pc.OpenInstallPreview(pc.importPathInput.Peek())
										})
								})
							})
					})
				})

			renderSubtleHorizontalRule()

			mygoui.ScrollView().
				Label("plugins-list-scroll").
				Style(s.Grow(1), s.Height(0), s.Width(s.Fill), s.Padding(8)).
				Children(func() {
					mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
						mygoui.For(
							func() []domain.PluginInstance { return pc.instances.Get() },
							func(inst domain.PluginInstance) string { return inst.InstanceID },
							func(inst domain.PluginInstance) {
								renderPluginListRow(pc, inst)
							},
						)
						mygoui.Row().Style(s.Width(s.Fill), s.Padding(8, 4, 4, 4)).Children(func() {
							renderSubtleHorizontalRule()
						})
						renderOfficialPluginCatalogSection(pc, true)
					})
				})
		})
}

func renderPluginListRow(pc *pluginsController, initial domain.PluginInstance) {
	instID := initial.InstanceID
	isSelected := func() bool { return pc.selectedID.Get() == instID }

	mygoui.Column().
		Label("plugin-row-"+instID).
		Style(
			s.Width(s.Fill),
			s.Padding(10, 12),
			s.Gap(6),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceSubtle)),
			s.When(isSelected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			pc.SelectInstance(instID)
		}).
		Children(func() {
			mygoui.DynamicOn(
				func() string {
					cur := initial
					for _, item := range pc.instances.Get() {
						if item.InstanceID == instID {
							cur = item
							break
						}
					}
					_ = pc.officialCatalog.Get()
					upgradeSHA := ""
					if up, ok := pc.svc.AvailableOfficialUpgrade(cur); ok {
						upgradeSHA = up.ArtifactSHA256
					}
					return fmt.Sprintf("%s|%s|%v|%v|%s|%s",
						cur.DisplayName,
						cur.Status,
						cur.Enabled,
						cur.Paused,
						stringPtrValue(cur.LastRunAt),
						upgradeSHA,
					)
				},
				func(_ string) {
					cur := initial
					for _, item := range pc.instances.Peek() {
						if item.InstanceID == instID {
							cur = item
							break
						}
					}
					mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
						mygoui.Text(cur.DisplayName).Style(
							s.Grow(1),
							s.Width(0),
							s.FontSize(14),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.TextPrimary),
							s.MaxLines(1),
							s.Ellipsis("…"),
							s.When(isSelected, s.TextColor(paperSky.TextAccent)),
						)
						renderPluginRoleBadge(cur.Kind)
					})

					mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
						renderPluginStatusBadge(cur)
						if _, hasUpgrade := pc.svc.AvailableOfficialUpgrade(cur); hasUpgrade {
							mygoui.Text("有更新").Style(
								s.FontSize(11),
								s.FontWeight(s.Semibold),
								s.TextColor(paperSky.TextAccent),
								s.Background(paperSky.AccentSoft),
								s.Padding(2, 6),
								s.Radius(paperSky.RadiusControl),
								s.NoShrink(true),
							)
						}
						mygoui.Spacer()
						if cur.LastRunAt != nil && *cur.LastRunAt != "" {
							mygoui.Text(formatCompactTimestamp(*cur.LastRunAt)).Style(
								s.FontSize(12),
								s.FontFeatures("tnum"),
								s.TextColor(paperSky.TextMuted),
								s.NoShrink(true),
							)
						}
					})
				},
			)
		})
}

func renderPluginsDetailPane(ctrl *inboxController, pc *pluginsController) {
	mygoui.Column().
		Label("plugins-detail-pane").
		Style(
			s.Grow(1),
			s.Width(0),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceElevated),
			s.Overflow(s.Clip),
		).
		Children(func() {
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			mygoui.DynamicOn(
				func() string {
					es := pc.editState.Get()
					inst := pc.SelectedInstance()
					_ = pc.officialCatalog.Get()
					if es == nil || inst == nil {
						return ""
					}
					upgradeSHA := ""
					if up, ok := pc.svc.AvailableOfficialUpgrade(*inst); ok {
						upgradeSHA = up.ArtifactSHA256
					}
					return fmt.Sprintf("%s|%s|%v|%v|%s|%s|%s|%s",
						es.RevisionKey,
						inst.Status,
						inst.Enabled,
						inst.Paused,
						stringPtrValue(inst.LastRunAt),
						stringPtrValue(inst.NextRunAt),
						stringPtrValue(inst.LastErrorSummary),
						upgradeSHA,
					)
				},
				func(key string) {
					if key == "" {
						mygoui.Column().Style(
							s.Grow(1), s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(24),
						).Children(func() {
							mygoui.Text("请选择左侧插件查看权限与配置").Style(
								s.FontSize(14), s.TextColor(paperSky.TextMuted),
							)
						})
						return
					}
					es := pc.editState.Peek()
					inst := pc.SelectedInstancePeek()
					if es == nil || inst == nil {
						return
					}
					renderSelectedPluginDetail(pc, *inst, es)
				},
			)
		})
}

func renderSelectedPluginDetail(pc *pluginsController, inst domain.PluginInstance, es *pluginDetailEditState) {
	mygoui.ScrollView().
		Label("plugin-detail-scroll").
		Style(s.Grow(1), s.Height(0), s.Width(s.Fill)).
		Children(func() {
			mygoui.Column().
				Style(s.Width(s.Fill), s.Padding(4, 20, 24, 20), s.Gap(14)).
				Children(func() {
					// 1. Header: Name, Role, Status, Version & Control Buttons
					mygoui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
						mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
							mygoui.Text(inst.DisplayName).Style(
								s.FontSize(20),
								s.FontWeight(s.Bold),
								s.TextColor(paperSky.TextPrimary),
							)
							renderPluginRoleBadge(inst.Kind)
							renderPluginStatusBadge(inst)
							if !inst.Enabled && inst.Status == domain.PluginStatusReapprovalRequired {
								mygoui.Text("已禁用").Style(
									s.FontSize(12),
									s.FontWeight(s.Medium),
									s.TextColor(paperSky.TextMuted),
									s.Background(paperSky.SurfaceSubtle),
									s.Padding(2, 8),
									s.Radius(paperSky.RadiusControl),
									s.NoShrink(true),
								)
							}
							if es.Manifest != nil && es.Manifest.Version != "" {
								mygoui.Text("v"+es.Manifest.Version).Style(
									s.FontSize(12),
									s.FontFeatures("tnum"),
									s.TextColor(paperSky.TextMuted),
								)
							}
						})

						// Action toolbar
						mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(8)).Children(func() {
							toggleLabel := "启用"
							if inst.Enabled {
								toggleLabel = "禁用"
							}
							mygoui.Button(toggleLabel).
								Label("plugin-toggle-enabled").
								Style(secondaryCompactButtonStyle()).
								OnClick(func() { pc.ToggleEnabled(inst) })

							if inst.Enabled {
								pauseLabel := "暂停"
								if inst.Paused {
									pauseLabel = "恢复"
								}
								mygoui.Button(pauseLabel).
									Label("plugin-toggle-paused").
									Style(secondaryCompactButtonStyle()).
									OnClick(func() { pc.TogglePaused(inst) })
							}

							if inst.Kind == domain.PluginKindSource {
								baseCanSync := inst.Enabled && !inst.Paused && inst.Status != domain.PluginStatusReapprovalRequired
								instID := inst.InstanceID
								mygoui.Show(func() bool { return pc.isSyncing(instID) }, func() {
									mygoui.Button("同步中…").
										Label("plugin-sync-now").
										Disabled(true).
										Style(
											primaryCompactButtonStyle(),
											disabledCompactButtonStyle(),
										)
								})
								mygoui.Show(func() bool { return !pc.isSyncing(instID) }, func() {
									mygoui.Button("立即同步").
										Label("plugin-sync-now").
										Disabled(!baseCanSync).
										Style(
											primaryCompactButtonStyle(),
											s.When(func() bool { return !baseCanSync }, disabledCompactButtonStyle()),
										).
										OnClick(func() { pc.SyncNow(inst) })
								})
							}

							baseCanTest := inst.Enabled && inst.Status != domain.PluginStatusReapprovalRequired
							testInstID := inst.InstanceID
							mygoui.Show(func() bool { return pc.isTesting(testInstID) }, func() {
								mygoui.Button("测试中…").
									Label("plugin-test-connection").
									Disabled(true).
									Style(
										secondaryCompactButtonStyle(),
										disabledCompactButtonStyle(),
									)
							})
							mygoui.Show(func() bool { return !pc.isTesting(testInstID) }, func() {
								mygoui.Button("测试连接").
									Label("plugin-test-connection").
									Disabled(!baseCanTest).
									Style(
										secondaryCompactButtonStyle(),
										s.When(func() bool { return !baseCanTest }, disabledCompactButtonStyle()),
									).
									OnClick(func() { pc.TestConnection(inst) })
							})

							mygoui.Spacer()

							mygoui.Button("卸载插件").
								Label("plugin-uninstall-btn").
								Style(dangerCompactButtonStyle()).
								OnClick(func() { pc.RequestUninstall(inst) })
						})

						renderPluginFeedbackBanners(pc)

						// Test connection redacted result banner
						mygoui.Show(func() bool { return pc.testConnResultMsg.Get() != "" }, func() {
							isOK := func() bool { return pc.testConnResultOK.Get() }
							mygoui.Row().
								Label("plugin-test-result").
								Style(
									s.Width(s.Fill),
									s.Padding(10, 12),
									s.Radius(paperSky.RadiusSurface),
									s.Background(paperSky.DangerBg),
									s.When(isOK, s.Background(paperSky.SuccessBg)),
								).
								Children(func() {
									mygoui.Text(func() string { return pc.testConnResultMsg.Get() }).Style(
										s.Grow(1),
										s.Width(0),
										s.FontSize(13),
										s.FontWeight(s.Medium),
										s.TextColor(paperSky.DangerFg),
										s.When(isOK, s.TextColor(paperSky.SuccessFg)),
									)
								})
						})
					})

					// 2. Prominent Re-authorization Banner when status == reapproval_required
					if inst.Status == domain.PluginStatusReapprovalRequired {
						mygoui.Column().
							Label("plugin-reapproval-banner").
							Style(
								s.Width(s.Fill),
								s.Padding(14, 16),
								s.Gap(10),
								s.Radius(paperSky.RadiusSurface),
								s.Background(paperSky.WarningBg),
							).
							Children(func() {
								mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
									mygoui.Text("制品或权限已变更，已暂停自动与手动执行").Style(
										s.Grow(1),
										s.Width(0),
										s.FontSize(14),
										s.FontWeight(s.Bold),
										s.TextColor(paperSky.WarningFg),
									)
									mygoui.Button("重新审阅并授权").
										Label("plugin-reauthorize-btn").
										Style(primaryCompactButtonStyle()).
										OnClick(func() { pc.OpenReauthorizePreview(inst.InstanceID) })
								})
								reason := "检测到本地插件代码或清单与已授权快照不一致，需人工重新静态审阅并确认授权后方可恢复运行。"
								if inst.LastErrorSummary != nil && strings.TrimSpace(*inst.LastErrorSummary) != "" {
									reason = "脱敏校验摘要：" + sanitizeUserVisibleSummary(*inst.LastErrorSummary)
								}
								mygoui.Text(reason).Style(
									s.Width(s.Fill),
									s.FontSize(12),
									s.TextColor(paperSky.TextSecondary),
								)
							})
					}

					// 2b. Official Catalog Upgrade Banner when a newer SHA-256 exists in OfficialCatalog
					if upgradeItem, hasUpgrade := pc.svc.AvailableOfficialUpgrade(inst); hasUpgrade {
						targetUpgrade := upgradeItem
						currentInst := inst
						mygoui.Column().
							Label("plugin-official-upgrade-banner").
							Style(
								s.Width(s.Fill),
								s.Padding(14, 16),
								s.Gap(8),
								s.Radius(paperSky.RadiusSurface),
								s.Background(paperSky.AccentSoft),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderSubtle),
							).
							Children(func() {
								mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
									mygoui.Text("官方目录有更新版本").Style(
										s.Grow(1),
										s.Width(0),
										s.FontSize(14),
										s.FontWeight(s.Bold),
										s.TextColor(paperSky.TextAccent),
									)
									mygoui.Button("审阅升级").
										Label("plugin-official-upgrade-btn").
										Style(primaryCompactButtonStyle()).
										OnClick(func() { pc.OpenOfficialUpgradePreview(currentInst) })
								})
								verSummary := fmt.Sprintf("可升级至 %s v%s（SHA-256: %s）。", targetUpgrade.Name, targetUpgrade.Version, shortDigest(targetUpgrade.ArtifactSHA256))
								if es.Manifest != nil && es.Manifest.Version != "" {
									verSummary = fmt.Sprintf("当前版本 v%s → 官方目录新版本 v%s（SHA-256: %s）。", es.Manifest.Version, targetUpgrade.Version, shortDigest(targetUpgrade.ArtifactSHA256))
								}
								if targetUpgrade.Summary != "" {
									verSummary += " " + targetUpgrade.Summary
								}
								verSummary += " 升级需人工审阅新旧权限差异，确认后原子切换并保留原配置、凭据与暂停状态。"
								mygoui.Text(verSummary).Style(
									s.Width(s.Fill),
									s.FontSize(12),
									s.TextColor(paperSky.TextSecondary),
								)
							})
					}

					// 3. Runtime & Schedule Summary
					mygoui.Column().
						Style(
							s.Width(s.Fill),
							s.Padding(12, 14),
							s.Gap(6),
							s.Radius(paperSky.RadiusSurface),
							s.Background(paperSky.SurfaceCanvas),
						).
						Children(func() {
							mygoui.Text("运行状态与授权摘要").Style(
								s.FontSize(13),
								s.FontWeight(s.Semibold),
								s.TextColor(paperSky.TextPrimary),
							)
							renderPluginMetaRow("制品文件", formatArtifactBasename(inst.ArtifactPath), false)
							renderPluginMetaRow("已授权 SHA-256", shortDigest(inst.ApprovedSHA256), true)
							if es.Approval != nil && len(es.Approval.ApprovedHosts) > 0 {
								renderPluginMetaRow("已授权访问域名", strings.Join(es.Approval.ApprovedHosts, "、"), true)
							}
							if es.Approval != nil && len(es.Approval.ApprovedLoopbackAddrs) > 0 {
								renderPluginMetaRow("已授权本机回环地址", strings.Join(es.Approval.ApprovedLoopbackAddrs, "、"), true)
							}
							if es.Approval != nil && es.Approval.ApprovedIMAPEndpoint != nil {
								imapEp := fmt.Sprintf("imaps://%s:%d（仅只读 · Implicit TLS）", es.Approval.ApprovedIMAPEndpoint.Host, es.Approval.ApprovedIMAPEndpoint.Port)
								renderPluginMetaRow("已授权只读 IMAP 端点", imapEp, true)
								bindText := "已绑定凭据"
								if !es.Approval.IsIMAPCredentialBound() {
									bindText = fmt.Sprintf("待重新输入保存「%s」以绑定新端点", es.Approval.ApprovedIMAPEndpoint.SecretRef)
								}
								renderPluginMetaRow("IMAP 凭据-端点绑定", bindText, false)
							}
							lastRun := "尚未运行"
							if inst.LastRunAt != nil && *inst.LastRunAt != "" {
								lastRun = formatCompactTimestamp(*inst.LastRunAt)
							}
							renderPluginMetaRow("最近运行时间", lastRun, true)
							if inst.Kind == domain.PluginKindSource {
								if es.BoundSource != nil {
									renderPluginMetaRow("绑定来源名称", es.BoundSource.DisplayName, false)
								}
								nextRun := "未计划"
								if inst.NextRunAt != nil && *inst.NextRunAt != "" {
									nextRun = formatCompactTimestamp(*inst.NextRunAt)
								}
								renderPluginMetaRow("下次同步时间", nextRun, true)
							}
							if es.TargetConfig != nil {
								renderPluginMetaRow("当前目标配置版本", fmt.Sprintf("v%d", es.TargetConfig.ConfigRevision), true)
							}
							if es.Manifest != nil {
								if nonDefaultLimits := formatNonDefaultRuntimeLimits(es.Manifest.Limits); len(nonDefaultLimits) > 0 {
									parts := make([]string, 0, len(nonDefaultLimits))
									for _, item := range nonDefaultLimits {
										parts = append(parts, item.Label+" "+item.Value)
									}
									renderPluginMetaRow("非默认运行预算", strings.Join(parts, " · "), true)
								}
							}
							if inst.LastErrorSummary != nil && strings.TrimSpace(*inst.LastErrorSummary) != "" && inst.Status != domain.PluginStatusReapprovalRequired {
								mygoui.Column().
									Style(
										s.Width(s.Fill),
										s.Padding(8, 10),
										s.Gap(4),
										s.Radius(paperSky.RadiusControl),
										s.Background(paperSky.DangerBg),
									).
									Children(func() {
										mygoui.Text("最近错误摘要（已脱敏）").Style(
											s.FontSize(12),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.DangerFg),
										)
										mygoui.Text(sanitizeUserVisibleSummary(*inst.LastErrorSummary)).Style(
											s.Width(s.Fill),
											s.FontSize(12),
											s.TextColor(paperSky.TextSecondary),
										)
									})
							}
						})

					// 3a. IMAP Credential-Endpoint Rebind Banner when host/port/secret_ref is not yet bound
					if es.Approval != nil && es.Approval.ApprovedIMAPEndpoint != nil && !es.Approval.IsIMAPCredentialBound() {
						ep := es.Approval.ApprovedIMAPEndpoint
						mygoui.Column().
							Label("imap-credential-rebind-notice").
							Style(
								s.Width(s.Fill),
								s.Padding(12, 14),
								s.Gap(6),
								s.Radius(paperSky.RadiusSurface),
								s.Background(paperSky.WarningBg),
							).
							Children(func() {
								mygoui.Text("IMAP 服务器端点待重新绑定凭据").Style(
									s.FontSize(13),
									s.FontWeight(s.Semibold),
									s.TextColor(paperSky.WarningFg),
								)
								mygoui.Text(fmt.Sprintf("当前授权端点为 imaps://%s:%d，但尚未完成凭据与该端点的安全绑定（例如首次未填写密码，或刚刚修改了服务器主机/端口）。为防凭据误发至其他服务器，拨号已被拦截；请在下方「凭据管理」重新输入并保存「%s」后再测试连接或同步。", ep.Host, ep.Port, ep.SecretRef)).Style(
									s.Width(s.Fill),
									s.FontSize(12),
									s.TextColor(paperSky.TextSecondary),
								)
							})
					}

					// 3b. Source Inbox Linkage & MCP Visibility Toggles
					if inst.Kind == domain.PluginKindSource && es.BoundSource != nil {
						mygoui.Column().
							Label("source-linkage-section").
							Style(
								s.Width(s.Fill),
								s.Padding(12, 14),
								s.Gap(8),
								s.Radius(paperSky.RadiusSurface),
								s.Background(paperSky.SurfaceCanvas),
							).
							Children(func() {
								mygoui.Text("收件箱联动与本地 MCP 隐私设置").Style(
									s.FontSize(13),
									s.FontWeight(s.Semibold),
									s.TextColor(paperSky.TextPrimary),
								)
								mygoui.Checkbox(
									pc.sourceAutoArchive,
									"上游关闭/合并时自动归档待分拣事项（不影响跟进中与人工决定）",
								).
									Label("source-auto-archive-checkbox").
									OnChange(pc.OnSourceAutoArchiveChanged).
									Style(
										s.Width(s.Fill),
										s.FontSize(13),
										s.TextColor(paperSky.TextPrimary),
									)
								mygoui.Text("默认关闭。开启后，仅对仍处于「待分拣」且未被人工决定保护的事项在上游进入终态（如关闭或合并）时由系统自动归档。").Style(
									s.Width(s.Fill),
									s.FontSize(12),
									s.TextColor(paperSky.TextMuted),
								)
								renderSubtleHorizontalRule()
								mcpToggleDisabled := es.SourceMCPLoadErr != ""
								mygoui.Checkbox(
									pc.sourceMCPAllowed,
									"允许本地 MCP（AI 客户端）检索此来源内容",
								).
									Label("source-mcp-visible-checkbox").
									Disabled(mcpToggleDisabled).
									OnChange(pc.OnSourceMCPAllowedChanged).
									Style(
										s.Width(s.Fill),
										s.FontSize(13),
										s.TextColor(paperSky.TextPrimary),
										s.When(func() bool { return mcpToggleDisabled }, s.TextColor(paperSky.TextMuted)),
									)
								if es.SourceMCPLoadErr != "" {
									mygoui.Column().
										Label("source-mcp-load-error").
										Style(
											s.Width(s.Fill),
											s.Padding(8, 10),
											s.Gap(4),
											s.Radius(paperSky.RadiusControl),
											s.Background(paperSky.DangerBg),
										).
										Children(func() {
											mygoui.Text(es.SourceMCPLoadErr+"（已锁定开关以防误暴露，请检查本地设置后刷新重试）").Style(
												s.Width(s.Fill),
												s.FontSize(12),
												s.FontWeight(s.Medium),
												s.TextColor(paperSky.DangerFg),
											)
										})
								}
								mygoui.Text("IMAP 邮件来源默认关闭，以防验证码、账单和私密邮件在不知情时暴露给本地 AI 客户端；GitHub / RSS 等来源默认开启。关闭后全部外部 MCP 工具均无法检索或操作此来源的内容与事件，您可随时切换。").Style(
									s.Width(s.Fill),
									s.FontSize(12),
									s.TextColor(paperSky.TextMuted),
								)
							})
					}

					renderSubtleHorizontalRule()

					// 4. Manifest-driven Dynamic Config Form
					renderPluginDynamicConfigSection(pc, inst, es)

					// 5. Write-only Secrets Management (never echoes or prefills stored plaintext)
					if es.Manifest != nil && len(es.Manifest.Permissions.Secrets) > 0 {
						renderSubtleHorizontalRule()
						renderPluginWriteOnlySecretsSection(pc, es)
					}
				})
		})
}

func renderPluginDynamicConfigSection(pc *pluginsController, inst domain.PluginInstance, es *pluginDetailEditState) {
	mygoui.Column().
		Label("plugin-config-section").
		Style(s.Width(s.Fill), s.Gap(12)).
		Children(func() {
			mygoui.Text("实例配置（由插件清单动态生成）").Style(
				s.FontSize(15),
				s.FontWeight(s.Semibold),
				s.TextColor(paperSky.TextPrimary),
			)

			// Target in-flight config version upgrade notice
			if es.TargetConfig != nil {
				noticeTitle := fmt.Sprintf("保存配置将升级目标配置版本（v%d → v%d）", es.TargetConfig.ConfigRevision, es.TargetConfig.ConfigRevision+1)
				noticeBody := "既有的在途或待发送交付仍严格绑定原配置版本，绝不会自动改投至新地址。"
				if es.InFlightCount > 0 {
					noticeBody = fmt.Sprintf("当前有 %d 笔待发送/在途交付仍绑定在 v%d 版本，保存新配置后它们绝不会改投至新地址，仅新创建的交付使用 v%d。", es.InFlightCount, es.TargetConfig.ConfigRevision, es.TargetConfig.ConfigRevision+1)
				}
				mygoui.Column().
					Label("target-inflight-config-notice").
					Style(
						s.Width(s.Fill),
						s.Padding(10, 12),
						s.Gap(4),
						s.Radius(paperSky.RadiusSurface),
						s.Background(paperSky.WarningBg),
					).
					Children(func() {
						mygoui.Text(noticeTitle).Style(
							s.FontSize(12),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.WarningFg),
						)
						mygoui.Text(noticeBody).Style(
							s.Width(s.Fill),
							s.FontSize(12),
							s.TextColor(paperSky.TextSecondary),
						)
					})
			}

			if len(es.ConfigSpecs) == 0 && es.TargetConfig == nil {
				mygoui.Text("该插件清单未声明可编辑配置项。").Style(
					s.FontSize(13),
					s.TextColor(paperSky.TextMuted),
				)
			} else {
				for _, sp := range es.ConfigSpecs {
					spec := sp
					renderSchemaConfigField(
						spec,
						pc.getOrCreateCfgStrSignal(spec.Key),
						pc.getOrCreateCfgBoolSignal(spec.Key),
						"cfg-field-"+spec.Key,
						pc.onConfigFieldChanged,
					)
				}

				if es.TargetConfig != nil {
					renderTargetDeliveryStrategyEditor(
						pc.targetIdemSig,
						pc.targetMaxAttemptsSig,
						"cfg-target",
						pc.onConfigFieldChanged,
					)
				}
			}

			// Derived host change explicit approval checkbox
			mygoui.Show(func() bool { return pc.derivedDiff.Get().NeedsApproval }, func() {
				mygoui.Column().
					Label("derived-hosts-approval-box").
					Style(
						s.Width(s.Fill),
						s.Padding(12),
						s.Gap(8),
						s.Radius(paperSky.RadiusSurface),
						s.Background(paperSky.WarningBg),
					).
					Children(func() {
						mygoui.Text("配置变更派生出新的访问目标，需显式授权").Style(
							s.FontSize(13),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.WarningFg),
						)
						mygoui.Text(func() string {
							d := pc.derivedDiff.Get()
							var parts []string
							if len(d.NewHosts) > 0 {
								parts = append(parts, "新增域名："+strings.Join(d.NewHosts, "、"))
							}
							if len(d.NewLoopbackAddrs) > 0 {
								parts = append(parts, "新增本机回环地址："+strings.Join(d.NewLoopbackAddrs, "、"))
							}
							if len(d.NewAuthEndpoints) > 0 {
								parts = append(parts, "新增凭据绑定端点："+strings.Join(d.NewAuthEndpoints, "、"))
							}
							if d.NewIMAPEndpoint != "" {
								parts = append(parts, "新增只读 IMAP 端点："+d.NewIMAPEndpoint)
							}
							return strings.Join(parts, "；")
						}).Style(
							s.Width(s.Fill),
							s.FontSize(12),
							s.TextColor(paperSky.TextSecondary),
						)
						mygoui.Show(func() bool { return pc.derivedDiff.Get().NewIMAPEndpoint != "" }, func() {
							mygoui.Text(func() string {
								secretRef := pc.derivedDiff.Get().IMAPSecretRef
								if secretRef == "" {
									secretRef = "imap_password"
								}
								return fmt.Sprintf("安全提示：修改 IMAP 主机或端口后，既有密码不会自动发往新服务器；保存配置后请在下方「凭据管理」重新输入并保存「%s」以刷新端点绑定。", secretRef)
							}).Style(
								s.Width(s.Fill),
								s.FontSize(12),
								s.FontWeight(s.Medium),
								s.TextColor(paperSky.WarningFg),
							)
						})
						mygoui.Checkbox(
							pc.approveDerived,
							"我确认授权此插件访问上述新增配置派生地址",
						).
							Label("确认授权派生地址").
							OnChange(pc.syncApprovedDerivedFingerprint).
							Style(s.Width(s.Fill), s.FontSize(13), s.TextColor(paperSky.TextPrimary))
					})
			})

			if len(es.ConfigSpecs) > 0 || es.TargetConfig != nil {
				mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
					saveDisabled := func() bool {
						return !pc.isDerivedApprovalValidReactive()
					}
					mygoui.Button("保存配置").
						Label("plugin-save-config").
						Disabled(saveDisabled).
						Style(
							primaryActionButtonStyle(),
							s.When(saveDisabled, disabledActionButtonStyle()),
						).
						OnClick(pc.SaveSelectedConfig)
				})
			}
		})
}

func renderPluginWriteOnlySecretsSection(pc *pluginsController, es *pluginDetailEditState) {
	mygoui.Column().
		Label("plugin-secrets-section").
		Style(s.Width(s.Fill), s.Gap(12)).
		Children(func() {
			mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
				mygoui.Text("凭据管理（只写不回显）").Style(
					s.FontSize(15),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
				)
				mygoui.Text("凭据仅保存在系统凭据库中并由宿主按规则注入，界面绝不读取、预填或回显已保存的明文。").Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
				)
			})

			for _, secRef := range es.Manifest.Permissions.Secrets {
				ref := secRef
				configured := es.SecretPresence[ref]
				optional := isSecretSlotOptional(es.Manifest, ref)
				sig := pc.getOrCreateSecretInput(es.InstanceID, ref)

				mygoui.Column().
					Label("secret-row-"+ref).
					Style(
						s.Width(s.Fill),
						s.Padding(10, 12),
						s.Gap(6),
						s.Radius(paperSky.RadiusSurface),
						s.Background(paperSky.SurfaceCanvas),
					).
					Children(func() {
						mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
							mygoui.Text(ref).Style(
								s.FontSize(13),
								s.FontWeight(s.Semibold),
								s.TextColor(paperSky.TextPrimary),
							)
							if optional {
								mygoui.Text("可选").Style(
									s.FontSize(11),
									s.FontWeight(s.Medium),
									s.TextColor(paperSky.TextAccent),
									s.Background(paperSky.AccentSoft),
									s.Padding(2, 6),
									s.Radius(paperSky.RadiusControl),
									s.NoShrink(true),
								)
							}
							if configured {
								mygoui.Text("已配置").Style(
									s.FontSize(12),
									s.FontWeight(s.Medium),
									s.TextColor(paperSky.SuccessFg),
									s.Background(paperSky.SuccessBg),
									s.Padding(2, 8),
									s.Radius(paperSky.RadiusControl),
								)
							} else {
								mygoui.Text("未配置").Style(
									s.FontSize(12),
									s.TextColor(paperSky.TextMuted),
									s.Background(paperSky.SurfaceSubtle),
									s.Padding(2, 8),
									s.Radius(paperSky.RadiusControl),
								)
							}
						})

						placeholder := "输入新凭据以设置或覆盖（只写不回显）"
						if optional {
							placeholder = "输入新凭据以设置或覆盖（可选，可留空，只写不回显）"
						}
						mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
							ti := mygoui.TextInput(sig).
								Password(true).
								Placeholder(placeholder)
							ti.Label("secret-input-"+ref).Style(textFieldStyle(), s.Grow(1), s.Width(0))

							mygoui.Button("保存凭据").
								Label("secret-save-" + ref).
								Style(primaryCompactButtonStyle()).
								OnClick(func() { pc.SaveSelectedSecret(ref) })

							if configured {
								mygoui.Button("清空").
									Label("secret-clear-" + ref).
									Style(dangerTinyButtonStyle()).
									OnClick(func() { pc.ClearSelectedSecret(ref) })
							}
						})
					})
			}
		})
}

func renderSchemaConfigField(
	spec configFieldSpec,
	strSig *mygoui.Signal[string],
	boolSig *mygoui.Signal[bool],
	labelPrefix string,
	onChanged func(),
) {
	mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
		if spec.Type == configFieldBoolean {
			cbLabel := spec.Label
			if spec.Required {
				cbLabel += " *"
			}
			cb := mygoui.Checkbox(boolSig, cbLabel).Label(labelPrefix)
			cb.Style(s.Width(s.Fill), s.FontSize(13), s.TextColor(paperSky.TextPrimary))
			if onChanged != nil {
				cb.OnChange(onChanged)
			}
			if spec.Description != "" {
				mygoui.Text(spec.Description).Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
				)
			}
			return
		}

		mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			title := spec.Label
			if spec.Required {
				title += " *"
			}
			mygoui.Text(title).Style(
				s.FontSize(13),
				s.FontWeight(s.Medium),
				s.TextColor(paperSky.TextPrimary),
			)
			if spec.DerivesHost {
				mygoui.Text("派生访问域名").Style(
					s.FontSize(12),
					s.TextColor(paperSky.TextAccent),
					s.Background(paperSky.AccentSoft),
					s.Padding(0, 6),
					s.Radius(4),
				)
			} else if spec.DerivesAuth {
				mygoui.Text("派生凭据路径").Style(
					s.FontSize(12),
					s.TextColor(paperSky.TextAccent),
					s.Background(paperSky.AccentSoft),
					s.Padding(0, 6),
					s.Radius(4),
				)
			} else if spec.DerivesIMAP {
				mygoui.Text("派生 IMAP 端点").Style(
					s.FontSize(12),
					s.TextColor(paperSky.TextAccent),
					s.Background(paperSky.AccentSoft),
					s.Padding(0, 6),
					s.Radius(4),
				)
			}
		})

		switch spec.Type {
		case configFieldEnum:
			if spec.InvalidEnum || len(spec.Enum) == 0 {
				mygoui.Text("该字段的枚举定义无效（无可用字符串选项），无法保存配置").
					Label(labelPrefix).
					Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.TextColor(paperSky.DangerFg),
						s.Background(paperSky.DangerBg),
						s.Padding(6, 10),
						s.Radius(paperSky.RadiusControl),
					)
				break
			}
			mygoui.Row().
				Label(labelPrefix).
				Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8)).
				Children(func() {
					for _, opt := range spec.Enum {
						val := opt
						optLabel := spec.EnumOptionLabel(val)
						isSelected := func() bool { return strSig.Get() == val }
						mygoui.Button(optLabel).
							Label(labelPrefix+"-"+val).
							Style(
								s.FontSize(12),
								s.Padding(5, 12),
								s.Radius(paperSky.RadiusControl),
								s.Background(paperSky.SurfaceElevated),
								s.TextColor(paperSky.TextSecondary),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderDefault),
								s.Cursor(s.CursorPointer),
								s.Hover(s.Background(paperSky.SurfaceSubtle)),
								s.When(isSelected,
									s.Background(paperSky.AccentSoft),
									s.TextColor(paperSky.TextAccent),
									s.BorderColor(paperSky.AccentPrimary),
									s.FontWeight(s.Semibold),
								),
							).
							OnClick(func() {
								strSig.Set(val)
								if onChanged != nil {
									onChanged()
								}
							})
					}
				})
		case configFieldStringArray:
			ta := mygoui.TextArea(strSig).Placeholder("每行填写一项")
			if onChanged != nil {
				ta.OnChange(onChanged)
			}
			ta.Label(labelPrefix).Style(
				textFieldStyle(),
				s.Width(s.Fill),
				s.MinHeight(68),
			)
		default:
			placeholder := "请输入 " + spec.Label
			if spec.Type == configFieldInteger || spec.Type == configFieldNumber {
				placeholder = "请输入数字"
			} else if spec.DerivesHost || spec.Format == "uri" || spec.Format == "url" {
				placeholder = "https://example.com/..."
			}
			ti := mygoui.TextInput(strSig).Placeholder(placeholder)
			if onChanged != nil {
				ti.OnChange(onChanged)
			}
			ti.Label(labelPrefix).Style(textFieldStyle(), s.Width(s.Fill))
		}

		if spec.Description != "" {
			mygoui.Text(spec.Description).Style(
				s.Width(s.Fill),
				s.FontSize(12),
				s.TextColor(paperSky.TextMuted),
			)
		}
	})
}

func renderTargetDeliveryStrategyEditor(
	idemSig *mygoui.Signal[string],
	maxAttemptsSig *mygoui.Signal[string],
	labelPrefix string,
	onChanged func(),
) {
	mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
		mygoui.Text("目标重试与幂等策略").Style(
			s.FontSize(13),
			s.FontWeight(s.Medium),
			s.TextColor(paperSky.TextPrimary),
		)
		mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(8)).Children(func() {
			options := []struct {
				val   string
				key   string
				label string
			}{
				{string(domain.TargetIdempotencyDeliveryID), "retryable", "支持幂等重试"},
				{string(domain.TargetIdempotencyUnknown), "single", "不自动重试（单次）"},
			}
			for _, o := range options {
				opt := o
				sel := func() bool { return idemSig.Get() == opt.val }
				mygoui.Button(opt.label).
					Label(labelPrefix+"-idem-"+opt.key).
					Style(
						s.FontSize(12),
						s.Padding(6, 10),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.SurfaceElevated),
						s.TextColor(paperSky.TextSecondary),
						s.BorderWidth(1),
						s.BorderColor(paperSky.BorderDefault),
						s.When(sel,
							s.Background(paperSky.AccentSoft),
							s.TextColor(paperSky.TextAccent),
							s.BorderColor(paperSky.AccentPrimary),
							s.FontWeight(s.Semibold),
						),
					).
					OnClick(func() {
						idemSig.Set(opt.val)
						if opt.val == string(domain.TargetIdempotencyUnknown) {
							maxAttemptsSig.Set("1")
						} else if strings.TrimSpace(maxAttemptsSig.Peek()) == "" || maxAttemptsSig.Peek() == "1" {
							maxAttemptsSig.Set("3")
						}
						if onChanged != nil {
							onChanged()
						}
					})
			}
		})

		mygoui.Show(func() bool { return idemSig.Get() == string(domain.TargetIdempotencyDeliveryID) }, func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				mygoui.Text("最大尝试次数").Style(s.FontSize(12), s.TextColor(paperSky.TextSecondary))
				ti := mygoui.TextInput(maxAttemptsSig).Placeholder("3")
				if onChanged != nil {
					ti.OnChange(onChanged)
				}
				ti.Label(labelPrefix+"-max-attempts").Style(textFieldStyle(), s.Width(84))
			})
		})
	})
}

func renderOfficialPluginCatalogSection(pc *pluginsController, compact bool) {
	padV := float32(16)
	padH := float32(16)
	bg := paperSky.SurfaceCanvas
	if compact {
		padV = 10
		padH = 10
		bg = paperSky.SurfaceElevated
	}

	mygoui.Column().
		Label("official-plugin-catalog").
		Style(
			s.Width(s.Fill),
			s.Padding(padV, padH),
			s.Gap(10),
			s.Radius(paperSky.RadiusSurface),
			s.Background(bg),
			s.BorderWidth(1),
			s.BorderColor(paperSky.BorderSubtle),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
				mygoui.Text("官方插件目录").Style(
					s.FontSize(14),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
				)
				mygoui.Text("零特权 · 需静态审查").Style(
					s.FontSize(11),
					s.FontWeight(s.Medium),
					s.TextColor(paperSky.TextAccent),
					s.Background(paperSky.AccentSoft),
					s.Padding(2, 6),
					s.Radius(paperSky.RadiusControl),
					s.NoShrink(true),
				)
			})

			mygoui.DynamicOn(
				func() string {
					items := pc.officialCatalog.Get()
					var b strings.Builder
					for _, it := range items {
						b.WriteString(it.ID)
						b.WriteByte(':')
						b.WriteString(it.ArtifactSHA256)
						b.WriteByte(';')
					}
					return b.String()
				},
				func(_ string) {
					items := pc.officialCatalog.Peek()
					if len(items) == 0 {
						mygoui.Text("当前版本官方插件目录暂无可导入条目。PostPerch 绝不预装任何插件，您可随时通过本地单文件入口导入插件。").Style(
							s.Width(s.Fill),
							s.FontSize(12),
							s.TextColor(paperSky.TextMuted),
						)
						return
					}

					mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
						for _, rawItem := range items {
							item := rawItem
							renderOfficialCatalogItemCard(pc, item, compact)
						}
					})
				},
			)
		})
}

func renderOfficialCatalogItemCard(pc *pluginsController, item official.CatalogItem, compact bool) {
	itemID := item.ID
	cardBg := paperSky.SurfaceElevated
	if compact {
		cardBg = paperSky.SurfaceCanvas
	}

	mygoui.Column().
		Label("official-catalog-item-"+itemID).
		Style(
			s.Width(s.Fill),
			s.Padding(12, 12),
			s.Gap(8),
			s.Radius(paperSky.RadiusSurface),
			s.Background(cardBg),
			s.BorderWidth(1),
			s.BorderColor(paperSky.BorderSubtle),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(6)).Children(func() {
				mygoui.Text(item.Name).Style(
					s.FontSize(14),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
				)
				if item.Version != "" {
					mygoui.Text("v"+item.Version).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
					)
				}
				renderPluginRoleBadge(domain.PluginKind(item.Role))
				if !compact {
					mygoui.Spacer()
					mygoui.Button("审查并导入").
						Label("official-catalog-import-" + itemID).
						Style(primaryCompactButtonStyle()).
						OnClick(func() { pc.OpenOfficialCatalogImport(itemID) })
				}
			})

			if item.Summary != "" {
				mygoui.Text(item.Summary).Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.TextSecondary),
				)
			}

			if compact {
				mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
					mygoui.Text(shortDigest(item.ArtifactSHA256)).Style(
						s.FontSize(11),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
					)
					mygoui.Spacer()
					mygoui.Button("审查并导入").
						Label("official-catalog-import-" + itemID).
						Style(primaryCompactButtonStyle()).
						OnClick(func() { pc.OpenOfficialCatalogImport(itemID) })
				})
			} else {
				mygoui.Text(fmt.Sprintf("插件标识：%s · 制品 SHA-256：%s", item.ID, shortDigest(item.ArtifactSHA256))).Style(
					s.Width(s.Fill),
					s.FontSize(11),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
				)
			}
		})
}

func renderPluginFeedbackBanners(pc *pluginsController) {
	mygoui.Show(func() bool { return pc.feedbackMsg.Get() != "" }, func() {
		mygoui.Row().
			Label("plugin-feedback-banner").
			Style(
				s.Width(s.Fill),
				s.Padding(8, 12),
				s.Radius(paperSky.RadiusControl),
				s.Background(paperSky.SuccessBg),
			).
			Children(func() {
				mygoui.Text(func() string { return pc.feedbackMsg.Get() }).Style(
					s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.SuccessFg),
				)
			})
	})
	mygoui.Show(func() bool { return pc.errorMsg.Get() != "" }, func() {
		mygoui.Row().
			Label("plugin-error-banner").
			Style(
				s.Width(s.Fill),
				s.Padding(8, 12),
				s.Radius(paperSky.RadiusControl),
				s.Background(paperSky.DangerBg),
			).
			Children(func() {
				mygoui.Text(func() string { return pc.errorMsg.Get() }).Style(
					s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.DangerFg),
				)
			})
	})
}

func renderPluginRoleBadge(kind domain.PluginKind) {
	bg, fg := paperSky.AccentSoft, paperSky.TextAccent
	if kind == domain.PluginKindTarget {
		bg, fg = paperSky.AgentBg, paperSky.AgentFg
	}
	mygoui.Text(formatPluginRoleLabel(kind)).Style(
		s.FontSize(12),
		s.FontWeight(s.Medium),
		s.TextColor(fg),
		s.Background(bg),
		s.Padding(2, 8),
		s.Radius(paperSky.RadiusControl),
		s.NoShrink(true),
	)
}

func renderPluginStatusBadge(inst domain.PluginInstance) {
	fg, bg := paperSky.SuccessFg, paperSky.SuccessBg
	switch inst.Status {
	case domain.PluginStatusReapprovalRequired:
		fg, bg = paperSky.WarningFg, paperSky.WarningBg
	case domain.PluginStatusError:
		fg, bg = paperSky.DangerFg, paperSky.DangerBg
	case domain.PluginStatusRunning:
		fg, bg = paperSky.TextAccent, paperSky.AccentSoft
	case domain.PluginStatusPaused, domain.PluginStatusDisabled:
		fg, bg = paperSky.TextMuted, paperSky.SurfaceSubtle
	default:
		if !inst.Enabled || inst.Paused {
			fg, bg = paperSky.TextMuted, paperSky.SurfaceSubtle
		}
	}
	mygoui.Text(formatPluginStatusLabel(inst)).Style(
		s.FontSize(12),
		s.FontWeight(s.Semibold),
		s.TextColor(fg),
		s.Background(bg),
		s.Padding(2, 8),
		s.Radius(paperSky.RadiusControl),
		s.NoShrink(true),
	)
}

func renderPluginMetaRow(label, value string, tabular bool) {
	mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(12)).Children(func() {
		mygoui.Text(label).Style(
			s.Width(132),
			s.NoShrink(true),
			s.FontSize(12),
			s.TextColor(paperSky.TextMuted),
		)
		valStyle := s.Of(
			s.Grow(1),
			s.Width(0),
			s.FontSize(12),
			s.TextColor(paperSky.TextPrimary),
		)
		if tabular {
			valStyle = s.Of(valStyle, s.FontFeatures("tnum"))
		}
		mygoui.Text(value).Style(valStyle)
	})
}

func textFieldStyle() s.Attr {
	return s.Of(
		s.FontSize(13),
		s.Padding(6, 10),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.SurfaceElevated),
		s.TextColor(paperSky.TextPrimary),
		s.BorderWidth(1),
		s.BorderColor(paperSky.BorderDefault),
	)
}

func primaryActionButtonStyle() s.Attr {
	return s.Of(
		s.FontSize(13),
		s.FontWeight(s.Medium),
		s.Padding(8, 16),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.AccentPrimary),
		s.TextColor(paperSky.AccentContrast),
		s.Cursor(s.CursorPointer),
		s.Hover(s.Background(paperSky.AccentHover)),
		s.Pressed(s.Background(paperSky.AccentPressed)),
	)
}

func disabledActionButtonStyle() s.Attr {
	return s.Of(
		s.Background(paperSky.SurfaceSubtle),
		s.TextColor(paperSky.TextMuted),
		s.BorderWidth(1),
		s.BorderColor(paperSky.BorderSubtle),
	)
}

func disabledCompactButtonStyle() s.Attr {
	return s.Of(
		s.Background(paperSky.SurfaceSubtle),
		s.TextColor(paperSky.TextMuted),
		s.BorderWidth(1),
		s.BorderColor(paperSky.BorderSubtle),
	)
}

func dangerCompactButtonStyle() s.Attr {
	return s.Of(
		s.FontSize(12),
		s.FontWeight(s.Medium),
		s.Padding(6, 12),
		s.Radius(paperSky.RadiusControl),
		s.Background(paperSky.DangerBg),
		s.TextColor(paperSky.DangerFg),
		s.Cursor(s.CursorPointer),
		s.Hover(s.Background(s.Hex("#ffe2e8"))),
	)
}
