package ui

import (
	"fmt"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

func renderDetailPane(ctrl *inboxController) {
	mygoui.Column().
		Label("detail-pane").
		Style(
			s.Grow(1),
			s.Width(0),
			s.MinWidth(350),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceElevated),
			s.Overflow(s.Clip),
		).
		Children(func() {
			// Fused titlebar drag band aligned with sidebar & list headers.
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			mygoui.Show(
				func() bool { return ctrl.selectedID.Get() == "" },
				func() {
					renderDetailEmptyState(ctrl)
				},
				func() {
					mygoui.Show(
						func() bool { return ctrl.detail.Get().errMsg != "" },
						func() {
							renderDetailErrorState(ctrl)
						},
						func() {
							renderSelectedMessageDetail(ctrl)
						},
					)
				},
			)
		})
}

func renderDetailEmptyState(ctrl *inboxController) {
	mygoui.Column().
		Style(
			s.Grow(1),
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(24),
			s.Gap(12),
		).
		Children(func() {
			mygoui.Show(
				func() bool { return ctrl.pluginCount.Get() == 0 && len(ctrl.listState.Get().messages) == 0 },
				func() {
					mygoui.Text("准备就绪，等待接入来源").Style(
						s.FontSize(18),
						s.FontWeight(s.Semibold),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Text("当前尚未安装任何来源插件。前往「插件管理」导入并授权本地来源插件后，消息将自动汇入收件箱。").Style(
						s.FontSize(13),
						s.TextColor(paperSky.TextSecondary),
						s.MaxWidth(420),
						s.TextAlign(s.Center),
					)
					mygoui.Button("前往插件管理").
						Style(
							s.FontSize(13),
							s.FontWeight(s.Medium),
							s.Padding(8, 16),
							s.Radius(paperSky.RadiusControl),
							s.Background(paperSky.AccentPrimary),
							s.TextColor(paperSky.AccentContrast),
							s.Hover(s.Background(paperSky.AccentHover)),
						).
						OnClick(func() {
							ctrl.activeSection.Set(SectionPlugins)
						})
				},
				func() {
					mygoui.Text("选择一条消息开始阅读").Style(
						s.FontSize(16),
						s.FontWeight(s.Semibold),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Text("打开消息不会自动标为已读；按 j / k 切换条目，按 e 快速聚焦分拣，按 m 切换已读。").Style(
						s.FontSize(13),
						s.TextColor(paperSky.TextMuted),
						s.MaxWidth(400),
						s.TextAlign(s.Center),
					)
				},
			)
		})
}

func renderDetailErrorState(ctrl *inboxController) {
	mygoui.Column().
		Style(
			s.Grow(1),
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(24),
			s.Gap(12),
		).
		Children(func() {
			mygoui.Text(func() string { return ctrl.detail.Get().errMsg }).Style(
				s.FontSize(13),
				s.TextColor(paperSky.DangerFg),
			)
			mygoui.Button("重试加载").
				Style(secondaryCompactButtonStyle()).
				OnClick(func() {
					ctrl.SelectMessage(ctrl.selectedID.Peek())
				})
		})
}

func isCompactDetailLayout(winW, winH float32) bool {
	return winW < 1080 || winH < 760
}

// computeTriagePanelMaxHeight computes a smooth, jump-free vertical cap for the docked
// triage editor panel across all valid window dimensions (>= 900x600) so:
//   - The reading body retains >= 120px readable viewport without overlap or inversion.
//   - The triage editor panel bottom edge never exceeds winH, keeping scrolled controls clickable.
func computeTriagePanelMaxHeight(winW, winH float32, hasURL, hasBanner bool, dispatchReserve float32) float32 {
	const (
		minBodyReserve float32 = 136
		minTriageCap   float32 = 96
		maxTriageCap   float32 = 316
		dividers       float32 = 3
	)
	if winH <= 0 {
		winH = defaultWindowHeight
	}
	if winW <= 0 {
		winW = defaultWindowWidth
	}

	topBudget := float32(204)
	if isCompactDetailLayout(winW, winH) {
		topBudget = 224
	}
	if hasURL {
		topBudget += 32
	}
	if hasBanner {
		topBudget += 44
	}

	avail := winH - topBudget - minBodyReserve - dispatchReserve - dividers
	pctCap := winH * 0.44
	capPx := avail
	if capPx > pctCap {
		capPx = pctCap
	}
	if capPx > maxTriageCap {
		capPx = maxTriageCap
	}
	if capPx < minTriageCap {
		capPx = minTriageCap
	}
	return capPx
}

func renderSelectedMessageDetail(ctrl *inboxController) {
	isCompactHeight := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}

	// 1. Pinned Top Header + Quick Triage Bar (F4 / R4): stays fixed above the body ScrollView
	// so long messages (>=50 KB) can be triaged or returned to untriaged without scrolling,
	// while staying compact on 900x600 narrow windows so the body always keeps >= 120px height.
	mygoui.Column().
		Label("detail-header").
		Style(
			s.Width(s.Fill),
			s.Padding(4, 20, 12, 20),
			s.Gap(8),
			s.NoShrink(true),
			s.When(isCompactHeight, s.Padding(0, 16, 8, 16), s.Gap(4)),
		).
		Children(func() {
			// Title
			mygoui.Text(func() string { return ctrl.detail.Get().message.Title }).
				Label("detail-message-title").
				Style(
					s.Width(s.Fill),
					s.FontSize(20),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
					s.MaxLines(2),
					s.Ellipsis("…"),
					s.When(isCompactHeight, s.FontSize(16)),
				)

			// Metadata & Explicit Read Toggle Row
			mygoui.Row().
				Style(
					s.Width(s.Fill),
					s.Wrap(true),
					s.Align(s.Center),
					s.Gap(6),
					s.When(isCompactHeight, s.Gap(4)),
				).
				Children(func() {
					mygoui.Text(func() string { return ctrl.detail.Get().message.SourceID }).Style(
						s.FontSize(12),
						s.FontWeight(s.Medium),
						s.TextColor(paperSky.TextSecondary),
						s.Background(paperSky.SurfaceSubtle),
						s.Padding(2, 8),
						s.Radius(paperSky.RadiusControl),
					)
					mygoui.Text(func() string { return ctrl.detail.Get().message.Kind }).Style(
						s.FontSize(12),
						s.TextColor(paperSky.TextMuted),
					)
					mygoui.Text(func() string {
						ct := ctrl.detail.Get().message.ContentType
						if isCompactHeight() {
							switch ct {
							case domain.ContentTypeMarkdown:
								return "Markdown"
							case domain.ContentTypeHTML:
								return "HTML 原文"
							default:
								return "纯文本"
							}
						}
						return formatContentTypeBadge(ct)
					}).Style(
						s.FontSize(12),
						s.TextColor(paperSky.TextMuted),
						s.Background(paperSky.SurfaceSubtle),
						s.Padding(2, 8),
						s.Radius(paperSky.RadiusControl),
					)
					mygoui.Text(func() string {
						ts := ctrl.detail.Get().message.ReceivedAt
						if isCompactHeight() {
							return formatCompactTimestamp(ts)
						}
						return ts
					}).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
					)
					mygoui.Text(func() string {
						return fmt.Sprintf("版本 #%d", ctrl.detail.Get().message.TriageRevision)
					}).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
					)

					mygoui.Spacer()

					// Explicit Read / Unread Toggle (opening a message never auto-marks read)
					mygoui.Button(func() string {
						if ctrl.detail.Get().message.ReadStatus == domain.ReadStatusRead {
							return "标为未读"
						}
						return "标为已读"
					}).
						Label("切换已读状态").
						Style(
							s.NoShrink(true),
							s.FontSize(12),
							s.FontWeight(s.Medium),
							s.Padding(4, 10),
							s.Radius(paperSky.RadiusControl),
							s.Background(paperSky.SurfaceElevated),
							s.TextColor(paperSky.TextPrimary),
							s.BorderWidth(1),
							s.BorderColor(paperSky.BorderDefault),
							s.Hover(s.Background(paperSky.SurfaceSubtle)),
							s.When(isCompactHeight, s.Padding(2, 8)),
						).
						OnClick(ctrl.ToggleSelectedRead)
				})

			// Safe External URL Row (http:/https: only; dangerous schemes explicitly blocked)
			mygoui.Show(
				func() bool {
					u := ctrl.detail.Get().message.OriginalURL
					return u != nil && *u != ""
				},
				func() {
					mygoui.Row().
						Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).
						Children(func() {
							mygoui.Show(
								func() bool {
									u := ctrl.detail.Get().message.OriginalURL
									if u == nil {
										return false
									}
									_, ok := ValidateSafeExternalURL(*u)
									return ok
								},
								func() {
									mygoui.Button("打开原文").
										Label("打开原文链接").
										Style(
											s.NoShrink(true),
											s.FontSize(12),
											s.FontWeight(s.Medium),
											s.Padding(4, 10),
											s.Radius(paperSky.RadiusControl),
											s.Background(paperSky.AccentSoft),
											s.TextColor(paperSky.TextAccent),
											s.Hover(s.Background(paperSky.AccentPrimary), s.TextColor(paperSky.AccentContrast)),
										).
										OnClick(func() {
											if u := ctrl.detail.Peek().message.OriginalURL; u != nil {
												ctrl.OpenExternalURL(*u)
											}
										})
									mygoui.Text(func() string {
										if u := ctrl.detail.Get().message.OriginalURL; u != nil {
											return *u
										}
										return ""
									}).Style(
										s.Grow(1),
										s.Width(0),
										s.FontSize(12),
										s.TextColor(paperSky.TextMuted),
										s.MaxLines(1),
										s.Ellipsis("…"),
									)
								},
								func() {
									mygoui.Text("原文链接协议不受支持，已阻止打开").Style(
										s.FontSize(12),
										s.TextColor(paperSky.WarningFg),
										s.Background(paperSky.WarningBg),
										s.Padding(2, 8),
										s.Radius(paperSky.RadiusControl),
									)
								},
							)
						})
				},
			)

			// Quick Triage Action Bar (F4)
			mygoui.Row().
				Style(
					s.Width(s.Fill),
					s.Wrap(true),
					s.Align(s.Center),
					s.Gap(6),
					s.PaddingTop(2),
					s.When(isCompactHeight, s.Gap(4), s.PaddingTop(0)),
				).
				Children(func() {
					// Current triage status + actor badge
					mygoui.Text(func() string {
						return formatTriageStatusLabel(ctrl.detail.Get().message.TriageStatus)
					}).Style(
						s.FontSize(12),
						s.FontWeight(s.Semibold),
						s.TextColor(paperSky.TextPrimary),
						s.Background(paperSky.SurfaceSubtle),
						s.Padding(2, 8),
						s.Radius(paperSky.RadiusControl),
					)
					mygoui.DynamicOn(
						func() string {
							a := ctrl.detail.Get().message.TriagedBy
							if a == nil {
								return ""
							}
							return string(*a)
						},
						func(actorStr string) {
							if actorStr == "" {
								renderActorBadge(nil)
								return
							}
							a := domain.TriageActor(actorStr)
							renderActorBadge(&a)
						},
					)

					renderQuickTriageButton(ctrl, "跟进中", domain.TriageStatusTriaged)
					renderQuickTriageButton(ctrl, "已归档", domain.TriageStatusArchived)
					renderQuickTriageButton(ctrl, "已忽略", domain.TriageStatusDismissed)
					mygoui.Show(
						func() bool {
							msg := ctrl.detail.Get().message
							return msg.TriageStatus != domain.TriageStatusUntriaged ||
								(msg.TriagedBy != nil && *msg.TriagedBy == domain.TriageActorSystem)
						},
						func() {
							renderQuickTriageButton(ctrl, "退回待分拣", domain.TriageStatusUntriaged)
						},
					)

					mygoui.Spacer()

					mygoui.Button("快速分拣").
						Label("快速聚焦分拣编辑区").
						Style(
							s.NoShrink(true),
							s.FontSize(12),
							s.FontWeight(s.Medium),
							s.Padding(4, 10),
							s.Radius(paperSky.RadiusControl),
							s.Background(paperSky.AccentSoft),
							s.TextColor(paperSky.TextAccent),
							s.Hover(s.Background(paperSky.AccentPrimary), s.TextColor(paperSky.AccentContrast)),
							s.When(isCompactHeight, s.Padding(2, 8)),
						).
						OnClick(ctrl.FocusTriageEditor)

					mygoui.Button(func() string {
						if ctrl.editorExpanded.Get() {
							return "收起分拣"
						}
						return "展开分拣"
					}).
						Style(subtleTinyButtonStyle()).
						OnClick(func() {
							ctrl.editorExpanded.Set(!ctrl.editorExpanded.Peek())
						})
				})

			// Non-destructive background server update banner (compact on 900x600 per R4)
			mygoui.Show(func() bool { return ctrl.serverUpdateNotice.Get() != "" }, func() {
				mygoui.Row().
					Label("server-update-banner").
					Style(
						s.Width(s.Fill),
						s.Align(s.Center),
						s.Gap(8),
						s.Padding(6, 10),
						s.Radius(paperSky.RadiusSurface),
						s.Background(paperSky.WarningBg),
						s.When(isCompactHeight, s.Padding(4, 8)),
					).
					Children(func() {
						mygoui.Text(func() string { return ctrl.serverUpdateNotice.Get() }).Style(
							s.Grow(1),
							s.Width(0),
							s.FontSize(12),
							s.TextColor(paperSky.WarningFg),
							s.When(isCompactHeight, s.MaxLines(2), s.Ellipsis("…")),
						)
						mygoui.Button("加载最新").
							Style(subtleTinyButtonStyle()).
							OnClick(ctrl.DiscardDraftAndReloadLatest)
					})
			})

			// Action error or feedback line
			mygoui.Show(func() bool { return ctrl.actionError.Get() != "" }, func() {
				mygoui.Text(func() string { return ctrl.actionError.Get() }).Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.DangerFg),
					s.Background(paperSky.DangerBg),
					s.Padding(6, 10),
					s.Radius(paperSky.RadiusSurface),
				)
			})
			mygoui.Show(func() bool { return ctrl.actionFeedback.Get() != "" && ctrl.actionError.Get() == "" }, func() {
				mygoui.Text(func() string { return ctrl.actionFeedback.Get() }).Style(
					s.FontSize(12),
					s.TextColor(paperSky.SuccessFg),
					s.Background(paperSky.SuccessBg),
					s.Padding(4, 10),
					s.Radius(paperSky.RadiusSurface),
				)
			})
		})

	renderSubtleHorizontalRule()

	// 2. Single Continuous Scrollable Selectable Body (F1 / R4):
	// Keyed strictly by selectedID so:
	//   - Background EventBus updates for the same message NEVER remount the ScrollView
	//     and NEVER disturb active text selection or scroll offset.
	//   - Switching to another message remounts cleanly, clearing old selection and resetting scroll.
	//   - No virtualization or paragraph splitting, guaranteeing continuous cross-viewport selection.
	//   - Minimum readable height is enforced so 900x600 narrow windows never crush or invert the body.
	mygoui.Column().
		Label("message-body-container").
		Style(
			s.Grow(1),
			s.Height(0),
			s.MinHeight(128),
			s.Width(s.Fill),
			s.Overflow(s.Clip),
		).
		Children(func() {
			mygoui.DynamicOn(
				func() string { return ctrl.selectedID.Get() },
				func(selID string) {
					if selID == "" {
						return
					}
					ctrl.bodyScroll = mygoui.NewScrollState()
					mygoui.ScrollView().
						Label("message-body-scroll").
						TrackScroll(ctrl.bodyScroll).
						Style(
							s.Grow(1),
							s.Height(0),
							s.Width(s.Fill),
							s.Padding(16, 20),
							s.When(isCompactHeight, s.Padding(10, 16)),
						).
						Children(func() {
							mygoui.Text(func() string { return ctrl.bodyContent.Get() }).
								Label("message-body-text").
								Selectable().
								PreserveSpaces().
								Style(
									s.Width(s.Fill),
									s.FontSize(paperSky.FontSizeBody),
									s.FixedLineHeight(paperSky.LineHeight),
									s.TextColor(paperSky.TextPrimary),
								)
						})
				},
			)
		})

	renderSubtleHorizontalRule()

	// 3. Docked Triage & Lossless Labels Panel (always reachable without scrolling long body)
	renderDockedTriagePanel(ctrl)
}

func renderQuickTriageButton(ctrl *inboxController, label string, target domain.TriageStatus) {
	isCurrent := func() bool { return ctrl.detail.Get().message.TriageStatus == target }
	mygoui.Button(label).
		Label("快捷分拣-"+label).
		Style(
			s.NoShrink(true),
			s.FontSize(12),
			s.FontWeight(s.Medium),
			s.Padding(4, 10),
			s.Radius(paperSky.RadiusControl),
			s.Background(paperSky.SurfaceElevated),
			s.TextColor(paperSky.TextSecondary),
			s.BorderWidth(1),
			s.BorderColor(paperSky.BorderDefault),
			s.Hover(s.Background(paperSky.SurfaceSubtle), s.TextColor(paperSky.TextPrimary)),
			s.When(isCurrent,
				s.Background(paperSky.AccentSoft),
				s.TextColor(paperSky.TextAccent),
				s.BorderColor(paperSky.AccentPrimary),
			),
		).
		OnClick(func() {
			ctrl.QuickTriage(target)
		})
}

func renderDockedTriagePanel(ctrl *inboxController) {
	isCompact := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}
	triageMaxHeight := func() s.Length {
		sz := ctrl.uiCtx.Size().Get()
		hasBanner := ctrl.serverUpdateNotice.Get() != "" || ctrl.actionError.Get() != ""
		hasURL := false
		if u := ctrl.detail.Get().message.OriginalURL; u != nil && *u != "" {
			hasURL = true
		}
		var dispatchReserve float32
		if dc := ctrl.deliveries; dc != nil && ctrl.showDeliveriesUI() {
			selID := ctrl.selectedID.Get()
			targets := dc.activeTargets.Get()
			dels := ctrl.detail.Get().deliveries
			pending := dc.PendingForMessage(selID)
			exp := dc.dispatchExpanded.Get()
			dispatchReserve = computeDispatchStripReserve(sz.Width, sz.Height, len(targets) > 0, len(dels) > 0, len(pending) > 0, exp)
		}
		return s.Px(computeTriagePanelMaxHeight(sz.Width, sz.Height, hasURL, hasBanner, dispatchReserve))
	}

	mygoui.Column().
		Label("triage-editor-panel").
		Style(
			s.Width(s.Fill),
			s.Background(paperSky.SurfaceElevated),
			s.Shrink(1),
			s.Overflow(s.Clip),
		).
		Children(func() {
			mygoui.Show(
				func() bool { return ctrl.showDeliveriesUI() },
				func() {
					renderDetailDispatchStrip(ctrl)
					renderSubtleHorizontalRule()
				},
			)

			mygoui.Show(
				func() bool { return ctrl.editorExpanded.Get() },
				func() {
					mygoui.ScrollView().
						Label("triage-editor-scroll").
						TrackScroll(ctrl.triageScroll).
						Style(
							s.Width(s.Fill),
							s.MaxHeight(triageMaxHeight),
							s.Shrink(1),
							s.Padding(12, 20, 12, 20),
							s.When(isCompact, s.Padding(8, 16, 8, 16)),
						).
						Children(func() {
							mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
								// Status selector + Save / Reset controls
								mygoui.Row().
									Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(8)).
									Children(func() {
										mygoui.Text("分拣与标签").Style(
											s.FontSize(13),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.TextPrimary),
										)
										mygoui.Show(func() bool { return ctrl.editorDirty.Get() }, func() {
											mygoui.Text("未保存草稿").Style(
												s.FontSize(12),
												s.TextColor(paperSky.WarningFg),
												s.Background(paperSky.WarningBg),
												s.Padding(2, 8),
												s.Radius(paperSky.RadiusControl),
											)
										})
										mygoui.Spacer()

										mygoui.Show(func() bool { return ctrl.editorDirty.Get() }, func() {
											mygoui.Button("放弃草稿").
												Style(secondaryCompactButtonStyle()).
												OnClick(ctrl.DiscardDraftAndReloadLatest)
										})
										mygoui.Button("保存分拣").
											Label("保存分拣").
											Style(primaryCompactButtonStyle()).
											OnClick(ctrl.SubmitDraft)
									})

								// Draft target status segmented row
								mygoui.Row().
									Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(4)).
									Children(func() {
										mygoui.Text("状态：").Style(s.FontSize(12), s.TextColor(paperSky.TextMuted))
										renderDraftStatusPill(ctrl, "待分拣", domain.TriageStatusUntriaged)
										renderDraftStatusPill(ctrl, "跟进中", domain.TriageStatusTriaged)
										renderDraftStatusPill(ctrl, "已归档", domain.TriageStatusArchived)
										renderDraftStatusPill(ctrl, "已忽略", domain.TriageStatusDismissed)
									})

								// Summary TextArea
								mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
									mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
										mygoui.Text("摘要").Style(
											s.FontSize(12),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.TextSecondary),
										)
										mygoui.Show(func() bool { return ctrl.editorSummaryDirty.Get() }, func() {
											mygoui.Text("已修改").Style(
												s.FontSize(12),
												s.TextColor(paperSky.TextAccent),
												s.Background(paperSky.AccentSoft),
												s.Padding(2, 8),
												s.Radius(paperSky.RadiusControl),
											)
										})
									})
									summaryArea := mygoui.TextArea(ctrl.editorSummary).
										Placeholder("输入人工摘要或处理备注（留空保存将清空摘要）").
										Lines(2, 3).
										OnChange(ctrl.OnSummaryInputChanged).
										OnSubmit(ctrl.SubmitDraft)
									summaryArea.
										Label("分拣摘要输入").
										Ref(&ctrl.summaryFieldRef).
										Style(
											s.Width(s.Fill),
											s.MinHeight(52),
											s.Height(52),
											s.FontSize(13),
											s.Padding(6, 10),
											s.Radius(paperSky.RadiusControl),
											s.Background(paperSky.SurfaceElevated),
											s.BorderWidth(1),
											s.BorderColor(paperSky.BorderDefault),
											s.TextColor(paperSky.TextPrimary),
										)
								})

								// Lossless Label Editor (F3)
								renderLosslessLabelEditor(ctrl)
							})
						})
				},
				func() {
					// Collapsed compact strip
					mygoui.Row().
						Style(
							s.Width(s.Fill),
							s.Align(s.Center),
							s.Padding(10, 20),
							s.Gap(8),
						).
						Children(func() {
							mygoui.Text(func() string {
								labels := ctrl.editorLabels.Get()
								if len(labels) == 0 {
									return "分拣面板已收起 · 暂无标签"
								}
								return fmt.Sprintf("分拣面板已收起 · %d 个标签", len(labels))
							}).Style(
								s.FontSize(12),
								s.FontFeatures("tnum"),
								s.TextColor(paperSky.TextMuted),
							)
							mygoui.Show(func() bool { return ctrl.editorDirty.Get() }, func() {
								mygoui.Text("有未保存草稿").Style(
									s.FontSize(12),
									s.TextColor(paperSky.WarningFg),
									s.Background(paperSky.WarningBg),
									s.Padding(2, 8),
									s.Radius(paperSky.RadiusControl),
								)
							})
							mygoui.Spacer()
							mygoui.Button("展开分拣").
								Style(secondaryCompactButtonStyle()).
								OnClick(ctrl.FocusTriageEditor)
						})
				},
			)
		})
}

func renderDraftStatusPill(ctrl *inboxController, label string, st domain.TriageStatus) {
	selected := func() bool { return ctrl.editorStatus.Get() == st }
	mygoui.Button(label).
		Label("草稿状态-"+label).
		Style(
			s.NoShrink(true),
			s.FontSize(12),
			s.Padding(4, 10),
			s.Radius(paperSky.RadiusControl),
			s.Background(paperSky.SurfaceSubtle),
			s.TextColor(paperSky.TextSecondary),
			s.Hover(s.Background(paperSky.SurfaceHover), s.TextColor(paperSky.TextPrimary)),
			s.When(selected,
				s.Background(paperSky.AccentSoft),
				s.TextColor(paperSky.TextAccent),
				s.FontWeight(s.Semibold),
			),
		).
		OnClick(func() {
			ctrl.SetDraftStatus(st)
		})
}

func renderSubtleHorizontalRule() {
	mygoui.Box().Style(
		s.Width(s.Fill),
		s.Height(1),
		s.Background(paperSky.BorderSubtle),
		s.NoShrink(true),
	)
}
