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
				func() bool { return ctrl.selectedEntityID.Get() == "" },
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
							renderSelectedEntityDetail(ctrl)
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
				func() bool { return ctrl.pluginCount.Get() == 0 && len(ctrl.listState.Get().entities) == 0 },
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
							ctrl.NavigateToSection(SectionPlugins)
						})
				},
				func() {
					mygoui.Text("选择一条事项开始阅读").Style(
						s.FontSize(16),
						s.FontWeight(s.Semibold),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Text("打开事项不会自动标为已读；按 j / k 切换条目，按 e 快速聚焦分拣，按 m 切换已读。").Style(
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
					ctrl.SelectEntityObservation(ctrl.selectedEntityID.Peek(), ctrl.selectedMessageID.Peek())
				})
		})
}

func isCompactDetailLayout(winW, winH float32) bool {
	return winW < 1080 || winH < 760
}

func countDetailHeaderBanners(ctrl *inboxController, det detailState) int {
	n := 0
	if det.IsViewingHistorical() {
		n++
	}
	if ctrl.staleObservationNotice.Get() != "" {
		n++
	}
	if ctrl.serverUpdateNotice.Get() != "" {
		n++
	}
	if ctrl.actionError.Get() != "" || ctrl.actionFeedback.Get() != "" {
		n++
	}
	return n
}

func isStackedCompactDetail(ctrl *inboxController, winW, winH float32, det detailState) bool {
	if !isCompactDetailLayout(winW, winH) {
		return false
	}
	banners := countDetailHeaderBanners(ctrl, det)
	if banners >= 2 {
		return true
	}
	return banners >= 1 && ctrl.showDeliveriesUI()
}

func computeObservationTimelineReserve(winW, winH float32, hasTimeline, expanded, stackedCompact bool) float32 {
	if !hasTimeline {
		return 0
	}
	compact := isCompactDetailLayout(winW, winH)
	if !expanded {
		if compact {
			return 28
		}
		return 32
	}
	if compact {
		if stackedCompact {
			return 68
		}
		return 94
	}
	return 136
}

// computeTriagePanelMaxHeight computes a smooth, jump-free vertical cap for the docked
// triage editor panel across all valid window dimensions (>= 900x600) so:
//   - The reading body retains >= 120px readable viewport without overlap or inversion.
//   - The observation timeline stays visible & scrollable without clipping.
//   - The triage editor panel bottom edge never exceeds winH, keeping "保存分拣" and scrolled controls clickable.
func computeTriagePanelMaxHeight(
	winW, winH float32,
	hasURL bool,
	bannerCount int,
	timelineReserve, dispatchReserve float32,
) float32 {
	const (
		minBodyReserve float32 = 124
		minTriageCap   float32 = 88
		maxTriageCap   float32 = 316
		dividers       float32 = 4
	)
	if winH <= 0 {
		winH = defaultWindowHeight
	}
	if winW <= 0 {
		winW = defaultWindowWidth
	}

	compact := isCompactDetailLayout(winW, winH)
	topBudget := float32(204)
	if compact {
		topBudget = 168
	}
	if hasURL {
		topBudget += 26
	}
	if bannerCount > 0 {
		if compact {
			if bannerCount == 1 {
				topBudget += 28
			} else {
				// Compact stacked banners live inside a 50px-capped ScrollView.
				topBudget += 54
			}
		} else {
			extra := float32(bannerCount) * 34
			if extra > 120 {
				extra = 120
			}
			topBudget += extra
		}
	}

	avail := winH - topBudget - timelineReserve - minBodyReserve - dispatchReserve - dividers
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

func renderSelectedEntityDetail(ctrl *inboxController) {
	isCompactHeight := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}
	hasTimeline := func() bool {
		det := ctrl.detail.Get()
		return det.loaded && (len(det.observations) > 1 || det.entity.ObservationSeq > 1)
	}

	// 1. Pinned Top Header + Quick Triage Bar (F4 / R4): stays fixed above the timeline & body
	// so long messages (>=50 KB) can be triaged or returned to untriaged without scrolling,
	// while staying compact on 900x600 narrow windows so the body always keeps >= 120px height.
	mygoui.Column().
		Label("detail-header").
		Style(
			s.Width(s.Fill),
			s.Padding(4, 20, 10, 20),
			s.Gap(6),
			s.NoShrink(true),
			s.When(isCompactHeight, s.Padding(0, 16, 6, 16), s.Gap(4)),
		).
		Children(func() {
			// Title of the currently viewed observation snapshot
			mygoui.Text(func() string { return ctrl.detail.Get().viewingMessage.Title }).
				Label("detail-message-title").
				Style(
					s.Width(s.Fill),
					s.FontSize(20),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
					s.MaxLines(2),
					s.Ellipsis("…"),
					s.When(isCompactHeight, s.FontSize(16), s.MaxLines(1)),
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
					// Readable sources.display_name (never raw UUID)
					mygoui.Text(func() string {
						det := ctrl.detail.Get()
						name, _ := ctrl.resolveSourceDisplayReactive(det.entity.SourceKey, det.sourceDisplayName)
						return name
					}).
						Label("detail-source-name").
						Style(
							s.FontSize(12),
							s.FontWeight(s.Medium),
							s.TextColor(paperSky.TextSecondary),
							s.Background(paperSky.SurfaceSubtle),
							s.Padding(2, 8),
							s.Radius(paperSky.RadiusControl),
						)
					mygoui.Show(
						func() bool {
							det := ctrl.detail.Get()
							_, tomb := ctrl.resolveSourceDisplayReactive(det.entity.SourceKey, det.sourceDisplayName)
							return tomb || det.sourceTombstoned
						},
						func() {
							mygoui.Text("已卸载来源").Style(
								s.FontSize(12),
								s.TextColor(paperSky.TextMuted),
								s.Background(paperSky.SurfaceSubtle),
								s.Padding(2, 6),
								s.Radius(paperSky.RadiusControl),
							)
						},
					)

					// Upstream observed_state badge (and triaged-terminal highlight)
					mygoui.Show(
						func() bool { return formatObservedStateLabel(ctrl.detail.Get().entity.ObservedState) != "" },
						func() {
							mygoui.DynamicOn(
								func() string {
									ent := ctrl.detail.Get().entity
									return string(ent.TriageStatus) + "|" + ent.ObservedState
								},
								func(_ string) {
									ent := ctrl.detail.Peek().entity
									lbl := formatObservedStateLabel(ent.ObservedState)
									if lbl == "" {
										return
									}
									if ent.TriageStatus == domain.TriageStatusTriaged && isTerminalObservedState(ent.ObservedState) {
										mygoui.Text("上游已结束").Style(
											s.FontSize(12),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.WarningFg),
											s.Background(paperSky.WarningBg),
											s.Padding(2, 8),
											s.Radius(paperSky.RadiusControl),
											s.NoShrink(true),
										)
									}
									renderObservedStateBadge(ent.ObservedState, lbl)
								},
							)
						},
					)

					mygoui.Text(func() string { return ctrl.detail.Get().viewingMessage.Kind }).Style(
						s.FontSize(12),
						s.TextColor(paperSky.TextMuted),
					)
					mygoui.Text(func() string {
						ct := ctrl.detail.Get().viewingMessage.ContentType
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
						ts := ctrl.detail.Get().viewingMessage.ReceivedAt
						if isCompactHeight() {
							return formatCompactTimestamp(ts)
						}
						return formatDetailedTimestamp(ts)
					}).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
					)
					mygoui.Text(func() string {
						det := ctrl.detail.Get()
						if det.entity.ObservationSeq > 1 {
							return fmt.Sprintf("快照 #%d/%d · 版本 #%d", det.viewingMessage.ObservationSeq, det.entity.ObservationSeq, det.entity.TriageRevision)
						}
						return fmt.Sprintf("版本 #%d", det.entity.TriageRevision)
					}).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
					)

					mygoui.Spacer()

					// Explicit Read / Unread Toggle (opening an entity never auto-marks read)
					mygoui.Button(func() string {
						if ctrl.detail.Get().entity.ReadStatus == domain.ReadStatusRead {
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
					u := ctrl.detail.Get().viewingMessage.OriginalURL
					return u != nil && *u != ""
				},
				func() {
					mygoui.Row().
						Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).
						Children(func() {
							mygoui.Show(
								func() bool {
									u := ctrl.detail.Get().viewingMessage.OriginalURL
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
											s.When(isCompactHeight, s.Padding(2, 8)),
										).
										OnClick(func() {
											if u := ctrl.detail.Peek().viewingMessage.OriginalURL; u != nil {
												ctrl.OpenExternalURL(*u)
											}
										})
									mygoui.Text(func() string {
										if u := ctrl.detail.Get().viewingMessage.OriginalURL; u != nil {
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
						return formatTriageStatusLabel(ctrl.detail.Get().entity.TriageStatus)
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
							a := ctrl.detail.Get().entity.TriagedBy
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
							ent := ctrl.detail.Get().entity
							return ent.TriageStatus != domain.TriageStatusUntriaged ||
								ent.HumanDismissProtected ||
								(ent.TriagedBy != nil && *ent.TriagedBy == domain.TriageActorSystem)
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

			// Contextual banners container: bounded scrollable strip on compact viewports when
			// multiple notices stack so detail-header never pushes the bottom triage panel off-screen (R5).
			hasAnyBanner := func() bool {
				return countDetailHeaderBanners(ctrl, ctrl.detail.Get()) > 0
			}
			isCompactStackedBanners := func() bool {
				return isCompactHeight() && countDetailHeaderBanners(ctrl, ctrl.detail.Get()) >= 2
			}
			mygoui.Show(hasAnyBanner, func() {
				mygoui.ScrollView().
					Label("detail-header-banners").
					Style(
						s.Width(s.Fill),
						s.When(isCompactStackedBanners, s.MaxHeight(50)),
					).
					Children(func() {
						mygoui.Column().
							Style(
								s.Width(s.Fill),
								s.Gap(4),
								s.When(isCompactHeight, s.Gap(3)),
							).
							Children(func() {
								// Historical snapshot indicator bar with one-click return to latest observation
								mygoui.Show(func() bool { return ctrl.detail.Get().IsViewingHistorical() }, func() {
									mygoui.Row().
										Label("historical-snapshot-banner").
										Style(
											s.Width(s.Fill),
											s.Align(s.Center),
											s.Gap(8),
											s.Padding(5, 10),
											s.Radius(paperSky.RadiusSurface),
											s.Background(paperSky.AccentSoft),
											s.When(isCompactHeight, s.Padding(2, 8), s.Gap(6)),
										).
										Children(func() {
											mygoui.Text(func() string {
												det := ctrl.detail.Get()
												return fmt.Sprintf(
													"正在查看历史观测快照 #%d（%s · 最新为 #%d）",
													det.viewingMessage.ObservationSeq,
													formatObservationChangeLabel(det.viewingMessage.Change),
													det.entity.ObservationSeq,
												)
											}).Style(
												s.Grow(1),
												s.Width(0),
												s.FontSize(12),
												s.FontWeight(s.Medium),
												s.FontFeatures("tnum"),
												s.TextColor(paperSky.TextAccent),
												s.MaxLines(1),
												s.Ellipsis("…"),
											)
											mygoui.Button("返回最新观测").
												Label("返回最新观测").
												Style(primaryCompactButtonStyle(), s.When(isCompactHeight, s.Padding(2, 8))).
												OnClick(ctrl.ReturnToLatestObservation)
										})
								})

								// Non-destructive BaseObservationSeq soft notice (new observation arrived during editing)
								mygoui.Show(func() bool { return ctrl.staleObservationNotice.Get() != "" }, func() {
									mygoui.Row().
										Label("stale-observation-banner").
										Style(
											s.Width(s.Fill),
											s.Align(s.Center),
											s.Gap(8),
											s.Padding(6, 10),
											s.Radius(paperSky.RadiusSurface),
											s.Background(paperSky.WarningBg),
											s.When(isCompactHeight, s.Padding(2, 8), s.Gap(6)),
										).
										Children(func() {
											mygoui.Text(func() string { return ctrl.staleObservationNotice.Get() }).Style(
												s.Grow(1),
												s.Width(0),
												s.FontSize(12),
												s.FontFeatures("tnum"),
												s.TextColor(paperSky.WarningFg),
												s.When(isCompactHeight, s.MaxLines(1), s.Ellipsis("…")),
											)
											mygoui.Button("切换至最新快照").
												Label("切换至最新快照").
												Style(primaryCompactButtonStyle(), s.When(isCompactHeight, s.Padding(2, 8))).
												OnClick(ctrl.AdoptLatestObservationForDraft)
										})
								})

								// Non-destructive background server triage revision update banner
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
											s.When(isCompactHeight, s.Padding(2, 8), s.Gap(6)),
										).
										Children(func() {
											mygoui.Text(func() string { return ctrl.serverUpdateNotice.Get() }).Style(
												s.Grow(1),
												s.Width(0),
												s.FontSize(12),
												s.TextColor(paperSky.WarningFg),
												s.When(isCompactHeight, s.MaxLines(1), s.Ellipsis("…")),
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
										s.When(isCompactHeight, s.Padding(2, 8), s.MaxLines(1), s.Ellipsis("…")),
										s.Radius(paperSky.RadiusSurface),
									)
								})
								mygoui.Show(func() bool { return ctrl.actionFeedback.Get() != "" && ctrl.actionError.Get() == "" }, func() {
									mygoui.Text(func() string { return ctrl.actionFeedback.Get() }).Style(
										s.FontSize(12),
										s.TextColor(paperSky.SuccessFg),
										s.Background(paperSky.SuccessBg),
										s.Padding(4, 10),
										s.When(isCompactHeight, s.Padding(2, 8), s.MaxLines(1), s.Ellipsis("…")),
										s.Radius(paperSky.RadiusSurface),
									)
								})
							})
					})
			})
		})

	renderSubtleHorizontalRule()

	// 1b. Compact Bounded Observation Timeline (visible for multi-observation entities; strictly
	// height-capped at 900x600 so body >= 120px and docked triage panel remain fully clickable).
	mygoui.Show(hasTimeline, func() {
		renderObservationTimeline(ctrl)
		renderSubtleHorizontalRule()
	})

	// 2. Single Continuous Scrollable Selectable Body (F1 / R4):
	// Keyed strictly by selectedEntityID + "|" + selectedMessageID so:
	//   - Background EventBus updates for the same snapshot NEVER remount the ScrollView
	//     and NEVER disturb active text selection or scroll offset.
	//   - Switching entities OR switching historical observations remounts cleanly,
	//     clearing old selection and resetting scroll.
	//   - Minimum readable height is enforced so 900x600 narrow windows never crush or invert the body.
	mygoui.Column().
		Label("message-body-container").
		Style(
			s.Grow(1),
			s.Height(0),
			s.MinHeight(120),
			s.Width(s.Fill),
			s.Overflow(s.Clip),
		).
		Children(func() {
			mygoui.DynamicOn(
				func() string {
					return ctrl.selectedEntityID.Get() + "|" + ctrl.selectedMessageID.Get()
				},
				func(selKey string) {
					if selKey == "|" || ctrl.selectedEntityID.Peek() == "" {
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
							s.Padding(14, 20),
							s.When(isCompactHeight, s.Padding(8, 16)),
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

	// 3. Docked Outbound Dispatch + Triage & Lossless Labels Panel
	renderDockedTriagePanel(ctrl)
}

func renderObservationTimeline(ctrl *inboxController) {
	isCompact := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}
	listMaxH := func() s.Length {
		sz := ctrl.uiCtx.Size().Get()
		if isCompactDetailLayout(sz.Width, sz.Height) {
			if isStackedCompactDetail(ctrl, sz.Width, sz.Height, ctrl.detail.Get()) {
				return s.Px(38)
			}
			return s.Px(62)
		}
		return s.Px(104)
	}

	mygoui.Column().
		Label("observation-timeline").
		Style(
			s.Width(s.Fill),
			s.NoShrink(true),
			s.Background(paperSky.SurfaceCanvas),
			s.Padding(6, 20, 6, 20),
			s.Gap(4),
			s.When(isCompact, s.Padding(4, 16, 4, 16), s.Gap(3)),
		).
		Children(func() {
			// Compact header strip
			mygoui.Row().
				Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).
				Children(func() {
					mygoui.Text("观测时间线").Style(
						s.FontSize(12),
						s.FontWeight(s.Semibold),
						s.TextColor(paperSky.TextSecondary),
					)
					mygoui.Text(func() string {
						det := ctrl.detail.Get()
						return fmt.Sprintf("共 %d 条（已载入 %d 条）", det.entity.ObservationSeq, len(det.observations))
					}).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
					)
					mygoui.Spacer()

					mygoui.Show(
						func() bool { return ctrl.detail.Get().hasMoreObservations },
						func() {
							mygoui.Button(func() string {
								if ctrl.loadingMoreObs.Get() {
									return "加载中…"
								}
								return "加载更早观测"
							}).
								Label("加载更早观测").
								Disabled(func() bool { return ctrl.loadingMoreObs.Get() }).
								Style(subtleTinyButtonStyle()).
								OnClick(ctrl.LoadEarlierObservations)
						},
					)

					mygoui.Button(func() string {
						if ctrl.timelineExpanded.Get() {
							return "收起"
						}
						return "展开"
					}).
						Label("切换观测时间线").
						Style(subtleTinyButtonStyle()).
						OnClick(func() {
							ctrl.timelineExpanded.Set(!ctrl.timelineExpanded.Peek())
						})
				})

			// Scrollable bounded list of observations (ordered newest-first)
			mygoui.Show(func() bool { return ctrl.timelineExpanded.Get() }, func() {
				mygoui.ScrollView().
					Label("observation-timeline-scroll").
					Style(
						s.Width(s.Fill),
						s.MaxHeight(listMaxH),
					).
					Children(func() {
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
							mygoui.For(
								func() []domain.EntityObservationSummary { return ctrl.detail.Get().observations },
								func(o domain.EntityObservationSummary) string {
									return fmt.Sprintf("%s|%d|%s|%s", o.MessageID, o.ObservationSeq, o.Change, o.Title)
								},
								func(o domain.EntityObservationSummary) {
									renderObservationTimelineRow(ctrl, o)
								},
							)
						})
					})
			})
		})
}

func renderObservationTimelineRow(ctrl *inboxController, obs domain.EntityObservationSummary) {
	msgID := obs.MessageID
	isSelected := func() bool { return ctrl.selectedMessageID.Get() == msgID }
	isCompact := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}

	changeBg, changeFg := paperSky.SurfaceSubtle, paperSky.TextSecondary
	switch obs.Change {
	case domain.ObservationChangeTerminal:
		changeBg, changeFg = paperSky.WarningBg, paperSky.WarningFg
	case domain.ObservationChangeRevive:
		changeBg, changeFg = paperSky.AccentSoft, paperSky.TextAccent
	case domain.ObservationChangeCreated:
		changeBg, changeFg = paperSky.SuccessBg, paperSky.SuccessFg
	}

	mygoui.Row().
		Label("obs-row-"+msgID).
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Gap(6),
			s.Padding(4, 8),
			s.When(isCompact, s.Padding(2, 6), s.Gap(4)),
			s.Radius(paperSky.RadiusControl),
			s.Background(paperSky.SurfaceElevated),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceSubtle)),
			s.When(isSelected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			ctrl.SelectObservation(msgID)
		}).
		Children(func() {
			mygoui.Text(fmt.Sprintf("#%d", obs.ObservationSeq)).Style(
				s.FontSize(12),
				s.FontWeight(s.Semibold),
				s.FontFeatures("tnum"),
				s.TextColor(paperSky.TextPrimary),
				s.NoShrink(true),
				s.When(isSelected, s.TextColor(paperSky.TextAccent)),
			)
			mygoui.Text(formatObservationChangeLabel(obs.Change)).Style(
				s.FontSize(12),
				s.FontWeight(s.Medium),
				s.TextColor(changeFg),
				s.Background(changeBg),
				s.Padding(0, 6),
				s.Radius(4),
				s.NoShrink(true),
			)
			mygoui.Text(obs.Title).Style(
				s.Grow(1),
				s.Width(0),
				s.FontSize(12),
				s.TextColor(paperSky.TextSecondary),
				s.MaxLines(1),
				s.Ellipsis("…"),
				s.When(isSelected, s.TextColor(paperSky.TextAccent), s.FontWeight(s.Medium)),
			)
			mygoui.Text(formatCompactTimestamp(obs.ReceivedAt)).Style(
				s.FontSize(12),
				s.FontFeatures("tnum"),
				s.TextColor(paperSky.TextMuted),
				s.NoShrink(true),
			)
		})
}

func renderQuickTriageButton(ctrl *inboxController, label string, target domain.TriageStatus) {
	isCurrent := func() bool { return ctrl.detail.Get().entity.TriageStatus == target }
	isCompact := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}
	mygoui.Button(label).
		Label("快捷分拣-"+label).
		Style(
			s.NoShrink(true),
			s.FontSize(12),
			s.FontWeight(s.Medium),
			s.Padding(4, 10),
			s.When(isCompact, s.Padding(2, 7)),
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
		det := ctrl.detail.Get()
		bannerCount := countDetailHeaderBanners(ctrl, det)
		hasURL := false
		if u := det.viewingMessage.OriginalURL; u != nil && *u != "" {
			hasURL = true
		}
		hasTimeline := det.loaded && (len(det.observations) > 1 || det.entity.ObservationSeq > 1)
		stackedCompact := isStackedCompactDetail(ctrl, sz.Width, sz.Height, det)
		timelineReserve := computeObservationTimelineReserve(sz.Width, sz.Height, hasTimeline, ctrl.timelineExpanded.Get(), stackedCompact)

		var dispatchReserve float32
		if dc := ctrl.deliveries; dc != nil && ctrl.showDeliveriesUI() {
			selMsgID := ctrl.selectedMessageID.Get()
			targets := dc.activeTargets.Get()
			dels := det.deliveries
			pending := dc.PendingForMessage(selMsgID)
			exp := dc.dispatchExpanded.Get()
			dispatchReserve = computeDispatchStripReserve(sz.Width, sz.Height, len(targets) > 0, len(dels) > 0, len(pending) > 0, exp)
		}
		return s.Px(computeTriagePanelMaxHeight(
			sz.Width, sz.Height,
			hasURL, bannerCount,
			timelineReserve, dispatchReserve,
		))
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
							s.When(isCompact, s.Padding(6, 16, 8, 16)),
						).
						Children(func() {
							mygoui.Column().Style(s.Width(s.Fill), s.Gap(8), s.When(isCompact, s.Gap(6))).Children(func() {
								// Status selector + Save / Reset controls
								mygoui.Row().
									Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(8), s.When(isCompact, s.Gap(4))).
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
												s.When(isCompact, s.Padding(1, 6)),
												s.Radius(paperSky.RadiusControl),
											)
										})
										mygoui.Spacer()

										mygoui.Show(func() bool { return ctrl.editorDirty.Get() }, func() {
											mygoui.Button("放弃草稿").
												Style(secondaryCompactButtonStyle(), s.When(isCompact, s.Padding(2, 8))).
												OnClick(ctrl.DiscardDraftAndReloadLatest)
										})
										mygoui.Button("保存分拣").
											Label("保存分拣").
											Style(primaryCompactButtonStyle(), s.When(isCompact, s.Padding(2, 8))).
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
