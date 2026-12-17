package ui

import (
	"fmt"
	"unicode/utf8"

	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

func computeDispatchStripReserve(winW, winH float32, hasTargets, hasDeliveries, hasPending, expanded bool) float32 {
	compact := isCompactDetailLayout(winW, winH)
	if !hasTargets && !hasDeliveries && !hasPending {
		if compact {
			return 28
		}
		return 32
	}
	if hasPending || expanded {
		if compact {
			return 72
		}
		return 116
	}
	if compact {
		return 44
	}
	return 52
}

func computeMaxTargetPillWidth(winW float32) float32 {
	detailW := computeThreePaneWidths(winW).Detail
	// Leave horizontal padding (32px) and room for labels/buttons on narrow 900px windows.
	capW := detailW - 132
	if capW < 148 {
		capW = 148
	}
	if capW > 240 {
		capW = 240
	}
	return capW
}

// renderDetailDispatchStrip renders the compact, restrained Paper · Sky outbound dispatch
// & pending-intent section inside the Inbox detail pane's docked bottom area.
// Its vertical budget is strictly bounded so the message body always keeps >= 120px height
// across 900x600..1280x800 viewports, and target pills are width-clamped against overflow (R5).
func renderDetailDispatchStrip(ctrl *inboxController) {
	dc := ctrl.deliveries
	if dc == nil {
		return
	}

	isCompact := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}

	maxPillW := func() s.Length {
		return s.Px(computeMaxTargetPillWidth(ctrl.uiCtx.Size().Get().Width))
	}

	stripMaxHeight := func() s.Length {
		sz := ctrl.uiCtx.Size().Get()
		selID := ctrl.selectedMessageID.Get()
		targets := dc.activeTargets.Get()
		dels := ctrl.detail.Get().deliveries
		pending := dc.PendingForMessage(selID)
		exp := dc.dispatchExpanded.Get()
		reserve := computeDispatchStripReserve(sz.Width, sz.Height, len(targets) > 0, len(dels) > 0, len(pending) > 0, exp)
		if isCompactDetailLayout(sz.Width, sz.Height) {
			return s.Px(reserve)
		}
		return s.Px(reserve + 12)
	}

	selectedLongTargetName := func() string {
		selID := dc.selectedDispatchTarget.Get()
		selInst := dc.selectedDispatchTargetInstance.Get()
		if selID == "" {
			return ""
		}
		for _, opt := range dc.activeTargets.Get() {
			if opt.TargetID == selID && (selInst == "" || opt.InstanceID == selInst) && utf8.RuneCountInString(opt.DisplayName) > 16 {
				return opt.DisplayName
			}
		}
		return ""
	}

	// R5: Never apply s.Overflow(s.Clip) on ScrollView itself so vertical scrolling works cleanly at 900x600.
	mygoui.ScrollView().
		Label("detail-dispatch-section").
		Style(
			s.Width(s.Fill),
			s.MaxHeight(stripMaxHeight),
			s.NoShrink(true),
			s.Background(paperSky.SurfaceCanvas),
			s.Padding(6, 20),
			s.When(isCompact, s.Padding(4, 16)),
		).
		Children(func() {
			mygoui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				// Top compact row: label + width-bounded active target pills + "发起外发" + status pills
				mygoui.Row().
					Style(
						s.Width(s.Fill),
						s.Wrap(true),
						s.Align(s.Center),
						s.Gap(6),
						s.When(isCompact, s.Gap(4)),
					).
					Children(func() {
						mygoui.Text("外发").Style(
							s.FontSize(12),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.TextSecondary),
							s.NoShrink(true),
						)

						// Show exact observation snapshot sequence being dispatched when entity has >1 observation
						mygoui.Show(
							func() bool {
								det := ctrl.detail.Get()
								return det.loaded && det.entity.ObservationSeq > 1
							},
							func() {
								isHist := func() bool { return ctrl.detail.Get().IsViewingHistorical() }
								mygoui.Text(func() string {
									det := ctrl.detail.Get()
									if det.IsViewingHistorical() {
										return fmt.Sprintf("历史快照 #%d", det.viewingMessage.ObservationSeq)
									}
									return fmt.Sprintf("快照 #%d", det.viewingMessage.ObservationSeq)
								}).
									Label("dispatch-snapshot-badge").
									Style(
										s.FontSize(12),
										s.FontWeight(s.Medium),
										s.FontFeatures("tnum"),
										s.TextColor(paperSky.TextAccent),
										s.Background(paperSky.AccentSoft),
										s.Padding(2, 6),
										s.Radius(paperSky.RadiusControl),
										s.NoShrink(true),
										s.When(isHist,
											s.TextColor(paperSky.WarningFg),
											s.Background(paperSky.WarningBg),
										),
									)
							},
						)

						mygoui.Show(
							func() bool { return len(dc.activeTargets.Get()) == 0 },
							func() {
								mygoui.Text("暂无活跃目标").Style(
									s.FontSize(12),
									s.TextColor(paperSky.TextMuted),
								)
							},
							func() {
								mygoui.For(
									func() []targetOption { return dc.activeTargets.Get() },
									func(opt targetOption) string { return opt.InstanceID + ":" + opt.TargetID + ":" + opt.DisplayName },
									func(opt targetOption) {
										tid := opt.TargetID
										instID := opt.InstanceID
										isSelected := func() bool {
											return dc.selectedDispatchTarget.Get() == tid &&
												dc.selectedDispatchTargetInstance.Get() == instID
										}
										// R5: Width-clamped pill with single-line ellipsis so 50-char names never overflow 900x600.
										mygoui.Row().
											Label("target-pick-"+tid).
											Style(
												s.MaxWidth(maxPillW),
												s.Align(s.Center),
												s.Padding(2, 8),
												s.Radius(paperSky.RadiusControl),
												s.Background(paperSky.SurfaceElevated),
												s.BorderWidth(1),
												s.BorderColor(paperSky.BorderDefault),
												s.Cursor(s.CursorPointer),
												s.Overflow(s.Clip),
												s.Hover(s.Background(paperSky.SurfaceSubtle)),
												s.When(isSelected,
													s.Background(paperSky.AccentSoft),
													s.BorderColor(paperSky.AccentPrimary),
												),
											).
											OnClick(func() {
												dc.SelectDispatchTarget(tid, instID)
											}).
											Children(func() {
												mygoui.Text(opt.DisplayName).Style(
													s.MaxWidth(s.Fill),
													s.FontSize(12),
													s.TextColor(paperSky.TextSecondary),
													s.MaxLines(1),
													s.Ellipsis("…"),
													s.When(isSelected,
														s.TextColor(paperSky.TextAccent),
														s.FontWeight(s.Medium),
													),
												)
											})
									},
								)

								mygoui.Button("发起外发").
									Label("发起外发").
									Disabled(func() bool { return dc.selectedDispatchTarget.Get() == "" }).
									Style(
										s.NoShrink(true),
										s.FontSize(12),
										s.FontWeight(s.Medium),
										s.Padding(4, 10),
										s.Radius(paperSky.RadiusControl),
										s.Background(paperSky.AccentPrimary),
										s.TextColor(paperSky.AccentContrast),
										s.Hover(s.Background(paperSky.AccentHover)),
										s.Pressed(s.Background(paperSky.AccentPressed)),
										s.When(isCompact, s.Padding(2, 8)),
									).
									OnClick(dc.DispatchSelectedMessage)
							},
						)

						// Delivery status summary pills for current message
						mygoui.For(
							func() []deliveryStatusCount {
								return summarizeMessageDeliveries(ctrl.detail.Get().deliveries)
							},
							func(item deliveryStatusCount) string {
								return fmt.Sprintf("%s:%d", item.Status, item.Count)
							},
							func(item deliveryStatusCount) {
								pal := deliveryStatusPalette(item.Status)
								mygoui.Text(fmt.Sprintf("%s ×%d", pal.Label, item.Count)).Style(
									s.FontSize(12),
									s.FontWeight(s.Medium),
									s.FontFeatures("tnum"),
									s.TextColor(pal.Fg),
									s.Background(pal.Bg),
									s.Padding(2, 8),
									s.Radius(paperSky.RadiusControl),
									s.NoShrink(true),
								)
							},
						)

						// Unresolved pending intents badge for this message
						mygoui.Show(
							func() bool { return len(dc.PendingForMessage(ctrl.selectedMessageID.Get())) > 0 },
							func() {
								mygoui.Text(func() string {
									return fmt.Sprintf("未决意图 ×%d", len(dc.PendingForMessage(ctrl.selectedMessageID.Get())))
								}).Style(
									s.FontSize(12),
									s.FontWeight(s.Semibold),
									s.FontFeatures("tnum"),
									s.TextColor(paperSky.WarningFg),
									s.Background(paperSky.WarningBg),
									s.Padding(2, 8),
									s.Radius(paperSky.RadiusControl),
									s.NoShrink(true),
								)
							},
						)

						mygoui.Spacer()

						mygoui.Show(
							func() bool { return len(ctrl.detail.Get().deliveries) > 0 },
							func() {
								mygoui.Button(func() string {
									if dc.dispatchExpanded.Get() {
										return "收起明细"
									}
									return "展开明细"
								}).
									Label("切换外发明细").
									Style(subtleTinyButtonStyle()).
									OnClick(func() {
										dc.dispatchExpanded.Set(!dc.dispatchExpanded.Peek())
									})
							},
						)

						mygoui.Button("交付记录").
							Label("跳转交付记录").
							Style(subtleTinyButtonStyle()).
							OnClick(func() {
								ctrl.NavigateToSection(SectionDeliveries)
							})
					})

				// R5: When a long target display name is truncated in the pill, show its full wrapped name cleanly.
				mygoui.Show(func() bool { return selectedLongTargetName() != "" }, func() {
					mygoui.Text(func() string { return "当前所选目标：" + selectedLongTargetName() }).
						Label("selected-target-full-name").
						Style(
							s.Width(s.Fill),
							s.FontSize(12),
							s.TextColor(paperSky.TextMuted),
						)
				})

				// Dispatch feedback or error strip
				mygoui.Show(func() bool { return dc.dispatchError.Get() != "" }, func() {
					mygoui.Text(func() string { return dc.dispatchError.Get() }).Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.TextColor(paperSky.DangerFg),
						s.Background(paperSky.DangerBg),
						s.Padding(4, 8),
						s.Radius(paperSky.RadiusControl),
					)
				})
				mygoui.Show(func() bool { return dc.dispatchFeedback.Get() != "" && dc.dispatchError.Get() == "" }, func() {
					mygoui.Text(func() string { return dc.dispatchFeedback.Get() }).Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.SuccessFg),
						s.Background(paperSky.SuccessBg),
						s.Padding(4, 8),
						s.Radius(paperSky.RadiusControl),
					)
				})

				// Unresolved pending dispatch intents belonging to this message (R2 / R3 / R5)
				mygoui.Show(
					func() bool { return len(dc.PendingForMessage(ctrl.selectedMessageID.Get())) > 0 },
					func() {
						mygoui.Column().
							Label("detail-pending-dispatches").
							Style(
								s.Width(s.Fill),
								s.Padding(6, 10),
								s.Gap(6),
								s.Radius(paperSky.RadiusSurface),
								s.Background(paperSky.WarningBg),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderSubtle),
							).
							Children(func() {
								mygoui.Text("以下未决外发记录待人工确认（绝不自动静默重放）：").Style(
									s.Width(s.Fill),
									s.FontSize(12),
									s.FontWeight(s.Medium),
									s.TextColor(paperSky.WarningFg),
								)
								mygoui.For(
									func() []unresolvedPendingItem { return dc.PendingForMessage(ctrl.selectedMessageID.Get()) },
									func(item unresolvedPendingItem) string {
										return fmt.Sprintf("%s:%s:%t:%s", item.Dispatch.RequestID, item.State, item.CanResend, item.MatchedDeliveryID)
									},
									func(item unresolvedPendingItem) {
										reqID := item.Dispatch.RequestID
										mygoui.Column().
											Label("detail-pending-row-"+reqID).
											Style(s.Width(s.Fill), s.Gap(4)).
											Children(func() {
												mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
													mygoui.Text(item.TargetName).Style(
														s.Grow(1),
														s.Width(0),
														s.FontSize(12),
														s.FontWeight(s.Medium),
														s.TextColor(paperSky.TextPrimary),
														s.MaxLines(1),
														s.Ellipsis("…"),
													)
													mygoui.Text(formatCompactTimestamp(item.Dispatch.CreatedAt)).Style(
														s.FontSize(12),
														s.FontFeatures("tnum"),
														s.TextColor(paperSky.TextMuted),
														s.NoShrink(true),
													)
												})
												if item.StatusHint != "" {
													mygoui.Text(item.StatusHint).Style(
														s.Width(s.Fill),
														s.FontSize(12),
														s.TextColor(paperSky.DangerFg),
													)
												}
												mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(6)).Children(func() {
													mygoui.Text("请求编号 "+formatShortID(reqID)).Style(
														s.FontSize(12),
														s.FontFeatures("tnum"),
														s.TextColor(paperSky.TextMuted),
													)
													mygoui.Spacer()
													switch item.State {
													case PendingIntentReconciledCleanupFailed:
														if item.MatchedDeliveryID != "" {
															matchedID := item.MatchedDeliveryID
															mygoui.Button("查看对应交付").
																Label("详情查看已匹配交付-" + reqID).
																Style(subtleTinyButtonStyle()).
																OnClick(func() {
																	dc.JumpToDelivery(matchedID)
																})
														}
														mygoui.Button("重试清理").
															Label("详情重试清理-" + reqID).
															Style(secondaryCompactButtonStyle()).
															OnClick(func() {
																dc.DismissPendingDispatch(reqID)
															})
													case PendingIntentReconcileFailed:
														mygoui.Button("重新核对").
															Label("详情重新核对-" + reqID).
															Style(secondaryCompactButtonStyle()).
															OnClick(dc.ReconcilePendingDispatches)
													default:
														mygoui.Button("清理").
															Label("详情清理未决意图-" + reqID).
															Style(subtleTinyButtonStyle()).
															OnClick(func() {
																dc.DismissPendingDispatch(reqID)
															})
														if item.CanResend {
															mygoui.Button("新请求重发").
																Label("详情重发未决意图-" + reqID).
																Style(primaryCompactButtonStyle()).
																OnClick(func() {
																	dc.ResendPendingDispatch(reqID)
																})
														}
													}
												})
											})
									},
								)
							})
					},
				)

				// Optional expanded per-message delivery list
				mygoui.Show(
					func() bool { return dc.dispatchExpanded.Get() && len(ctrl.detail.Get().deliveries) > 0 },
					func() {
						mygoui.Column().
							Label("detail-deliveries-list").
							Style(s.Width(s.Fill), s.Gap(4)).
							Children(func() {
								mygoui.For(
									func() []deliveryRowItem {
										dels := ctrl.detail.Get().deliveries
										out := make([]deliveryRowItem, len(dels))
										for i, del := range dels {
											out[i] = deliveryRowItem{
												Delivery:   del,
												TargetName: formatTargetDisplayName(del.TargetID, del.TargetInstanceID, dc.allTargets, dc.pluginNames),
											}
										}
										return out
									},
									func(item deliveryRowItem) string {
										return fmt.Sprintf("%s:%s:%d", item.Delivery.ID, item.Delivery.Status, item.Delivery.AttemptCount)
									},
									func(item deliveryRowItem) {
										del := item.Delivery
										pal := deliveryStatusPalette(del.Status)
										mygoui.Row().
											Style(
												s.Width(s.Fill),
												s.Align(s.Center),
												s.Gap(6),
												s.Padding(4, 8),
												s.Radius(paperSky.RadiusControl),
												s.Background(paperSky.SurfaceElevated),
											).
											Children(func() {
												mygoui.Text(item.TargetName).Style(
													s.Grow(1),
													s.Width(0),
													s.FontSize(12),
													s.FontWeight(s.Medium),
													s.TextColor(paperSky.TextPrimary),
													s.MaxLines(1),
													s.Ellipsis("…"),
												)
												mygoui.Text(pal.Label).Style(
													s.FontSize(12),
													s.FontWeight(s.Medium),
													s.TextColor(pal.Fg),
													s.Background(pal.Bg),
													s.Padding(0, 6),
													s.Radius(4),
													s.NoShrink(true),
												)
												mygoui.Text(fmt.Sprintf("%d/%d", del.AttemptCount, del.MaxAttempts)).Style(
													s.FontSize(12),
													s.FontFeatures("tnum"),
													s.TextColor(paperSky.TextMuted),
													s.NoShrink(true),
												)
												mygoui.Text(formatCompactTimestamp(del.CreatedAt)).Style(
													s.FontSize(12),
													s.FontFeatures("tnum"),
													s.TextColor(paperSky.TextMuted),
													s.NoShrink(true),
												)
												mygoui.Button("查看").
													Label("查看交付-" + del.ID).
													Style(subtleTinyButtonStyle()).
													OnClick(func() {
														dc.JumpToDelivery(del.ID)
													})
											})
									},
								)
							})
					},
				)
			})
		})
}
