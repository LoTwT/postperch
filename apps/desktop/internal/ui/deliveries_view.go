package ui

import (
	"fmt"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

type deliveriesPaneWidths struct {
	List   float32
	Detail float32
}

// computeDeliveriesPaneWidths computes self-controlled master-detail widths for the
// Deliveries workspace (right of the left navigation rail + 1px divider):
//   - At 900px: nav=216, divider=1, avail=683 -> list=312, divider=1, detail=370
//   - At 1280px: nav=224, divider=1, avail=1055 -> list=614, divider=1, detail=440
func computeDeliveriesPaneWidths(windowWidth float32) deliveriesPaneWidths {
	if windowWidth <= 0 {
		windowWidth = defaultWindowWidth
	}
	navW := computeThreePaneWidths(windowWidth).Nav
	avail := windowWidth - navW - 1
	if avail <= 0 {
		return deliveriesPaneWidths{}
	}

	const (
		minList   float32 = 312
		minDetail float32 = 368
		maxDetail float32 = 440
		divider   float32 = 1
	)

	t := (windowWidth - 900) / (1280 - 900)
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	detail := roundTo4(minDetail + (maxDetail-minDetail)*t)
	list := avail - detail - divider
	if list < minList {
		list = minList
		detail = avail - list - divider
		if detail < 320 {
			detail = 320
			list = avail - detail - divider
		}
	}
	if list < 0 {
		list = 0
	}
	if detail < 0 {
		detail = 0
	}
	return deliveriesPaneWidths{
		List:   list,
		Detail: detail,
	}
}

func renderDeliveriesWorkspace(ctrl *inboxController) {
	dc := ctrl.deliveries
	if dc == nil {
		return
	}

	mygoui.Row().
		Label("deliveries-workspace").
		Style(
			s.Grow(1),
			s.Width(0),
			s.Height(s.Fill),
			s.Overflow(s.Clip),
		).
		Children(func() {
			renderDeliveriesListPane(ctrl, dc)
			renderSubtleVerticalRule()
			renderDeliveriesDetailPane(ctrl, dc)
		})
}

func renderDeliveriesListPane(ctrl *inboxController, dc *deliveriesController) {
	isCompact := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}

	mygoui.Column().
		Label("deliveries-list-pane").
		Style(
			s.Width(func() s.Length {
				w := computeDeliveriesPaneWidths(ctrl.uiCtx.Size().Get().Width)
				return s.Px(w.List)
			}),
			s.NoShrink(true),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceCanvas),
			s.Overflow(s.Clip),
		).
		Children(func() {
			// Fused titlebar drag strip
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			// Header: title + honest loaded count + single core status segmented filter
			mygoui.Column().
				Label("deliveries-header").
				Style(
					s.Width(s.Fill),
					s.Padding(0, 16, 12, 16),
					s.Gap(8),
					s.NoShrink(true),
					s.When(isCompact, s.Padding(0, 12, 8, 12), s.Gap(6)),
				).
				Children(func() {
					mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						mygoui.Text("交付记录").Style(
							s.FontSize(18),
							s.FontWeight(s.Bold),
							s.TextColor(paperSky.TextPrimary),
						)
						mygoui.Spacer()
						mygoui.Text(func() string {
							return formatDeliveriesLoadedStatus(dc.listState.Get())
						}).Style(
							s.FontSize(12),
							s.FontFeatures("tnum"),
							s.TextColor(paperSky.TextMuted),
						)
					})

					// Single core status segmented control (default: unknown)
					mygoui.Row().
						Label("deliveries-status-filter").
						Style(
							s.Width(s.Fill),
							s.Wrap(true),
							s.Align(s.Center),
							s.Gap(4),
							s.Padding(4),
							s.Radius(paperSky.RadiusSurface),
							s.Background(paperSky.SurfaceSubtle),
						).
						Children(func() {
							for _, sp := range deliveryFilterSpecs {
								spec := sp
								isSelected := func() bool { return dc.statusFilter.Get() == spec.ID }
								mygoui.Button(spec.Label).
									Label("状态筛选-"+string(spec.ID)).
									Style(
										s.NoShrink(true),
										s.FontSize(12),
										s.FontWeight(s.Medium),
										s.Padding(4, 8),
										s.Radius(paperSky.RadiusControl),
										s.Background(paperSky.SurfaceSubtle),
										s.TextColor(paperSky.TextSecondary),
										s.Hover(s.Background(paperSky.SurfaceHover), s.TextColor(paperSky.TextPrimary)),
										s.When(isSelected,
											s.Background(paperSky.SurfaceElevated),
											s.TextColor(paperSky.TextAccent),
											s.FontWeight(s.Semibold),
											s.BorderWidth(1),
											s.BorderColor(paperSky.BorderDefault),
										),
									).
									OnClick(func() {
										dc.SetStatusFilter(spec.ID)
									})
							}
						})

					// Auto-reconciled notice (when cross-restart pending dispatches matched existing deliveries)
					mygoui.Show(func() bool { return dc.autoReconciledNotice.Get() != "" }, func() {
						mygoui.Row().
							Label("pending-reconciled-notice").
							Style(
								s.Width(s.Fill),
								s.Align(s.Center),
								s.Gap(8),
								s.Padding(6, 10),
								s.Radius(paperSky.RadiusSurface),
								s.Background(paperSky.SuccessBg),
							).
							Children(func() {
								mygoui.Text(func() string { return dc.autoReconciledNotice.Get() }).Style(
									s.Grow(1),
									s.Width(0),
									s.FontSize(12),
									s.TextColor(paperSky.SuccessFg),
								)
								mygoui.Button("知道了").
									Label("关闭核对提示").
									Style(subtleTinyButtonStyle()).
									OnClick(dc.DismissAutoReconciledNotice)
							})
					})

					// Cross-restart unresolved pending_dispatches recovery warning panel (NEVER auto-replayed!)
					mygoui.Show(func() bool { return len(dc.unresolvedPending.Get()) > 0 }, func() {
						renderPendingDispatchRecoveryPanel(ctrl, dc)
					})
				})

			renderSubtleHorizontalRule()

			// Master delivery list: Error / Empty / Scrollable list + Keyset "Load More"
			mygoui.Show(
				func() bool { return dc.listState.Get().errMsg != "" },
				func() {
					mygoui.Column().Style(
						s.Grow(1),
						s.Width(s.Fill),
						s.Align(s.Center),
						s.Justify(s.Center),
						s.Padding(20),
						s.Gap(8),
					).Children(func() {
						mygoui.Text(func() string { return dc.listState.Get().errMsg }).Style(
							s.FontSize(13),
							s.TextColor(paperSky.DangerFg),
							s.TextAlign(s.Center),
						)
						mygoui.Button("重试").
							Label("重试加载交付").
							Style(secondaryCompactButtonStyle()).
							OnClick(dc.ReloadListResetPagination)
					})
				},
				func() {
					mygoui.Show(
						func() bool { return len(dc.listState.Get().items) == 0 },
						func() {
							renderDeliveriesEmptyState(dc)
						},
						func() {
							mygoui.ScrollView().
								Label("deliveries-list-scroll").
								Style(
									s.Grow(1),
									s.Height(0),
									s.Width(s.Fill),
									s.Padding(8),
								).
								Children(func() {
									mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
										mygoui.For(
											func() []deliveryRowItem { return dc.listState.Get().items },
											func(item deliveryRowItem) string {
												return fmt.Sprintf("%s:%s:%d:%s", item.Delivery.ID, item.Delivery.Status, item.Delivery.AttemptCount, item.Delivery.UpdatedAt)
											},
											func(item deliveryRowItem) {
												renderDeliveryRow(dc, item)
											},
										)

										mygoui.Show(
											func() bool { return dc.listState.Get().nextCursor != nil },
											func() {
												mygoui.Row().
													Style(s.Width(s.Fill), s.Justify(s.Center), s.Padding(8, 0)).
													Children(func() {
														mygoui.Button("加载更多").
															Label("加载更多交付").
															Style(secondaryCompactButtonStyle()).
															OnClick(dc.LoadMoreDeliveries)
													})
											},
										)
									})
								})
						},
					)
				},
			)
		})
}

func renderPendingDispatchRecoveryPanel(ctrl *inboxController, dc *deliveriesController) {
	isCompact := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}
	listMaxH := func() s.Length {
		if isCompact() {
			return s.Px(104)
		}
		return s.Px(156)
	}

	mygoui.Column().
		Label("pending-dispatch-recovery-panel").
		Style(
			s.Width(s.Fill),
			s.Padding(8, 12),
			s.Gap(6),
			s.Radius(paperSky.RadiusSurface),
			s.Background(paperSky.WarningBg),
			s.BorderWidth(1),
			s.BorderColor(paperSky.BorderDefault),
			s.When(isCompact, s.Padding(6, 10), s.Gap(4)),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				mygoui.Text(func() string {
					return fmt.Sprintf("未决外发意图恢复（%d 笔 · 未自动重放）", len(dc.unresolvedPending.Get()))
				}).Style(
					s.Grow(1),
					s.Width(0),
					s.FontSize(12),
					s.FontWeight(s.Semibold),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.WarningFg),
				)
				mygoui.Button("重新核对").
					Label("重新核对未决意图").
					Style(subtleTinyButtonStyle()).
					OnClick(dc.ReconcilePendingDispatches)
			})

			mygoui.Text("已按请求编号核对现有交付记录，以下外发尚未结清，绝不会自动静默重放。请根据状态提示人工处理。").Style(
				s.Width(s.Fill),
				s.FontSize(12),
				s.TextColor(paperSky.TextSecondary),
			)

			mygoui.ScrollView().
				Label("pending-dispatch-recovery-scroll").
				Style(
					s.Width(s.Fill),
					s.MaxHeight(listMaxH),
				).
				Children(func() {
					mygoui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
						mygoui.For(
							func() []unresolvedPendingItem { return dc.unresolvedPending.Get() },
							func(item unresolvedPendingItem) string {
								return fmt.Sprintf("%s:%s:%t:%s:%s", item.Dispatch.RequestID, item.State, item.CanResend, item.MatchedDeliveryID, item.StatusHint)
							},
							func(item unresolvedPendingItem) {
								reqID := item.Dispatch.RequestID
								mygoui.Column().
									Label("pending-recovery-row-"+reqID).
									Style(
										s.Width(s.Fill),
										s.Padding(6, 8),
										s.Gap(4),
										s.Radius(paperSky.RadiusControl),
										s.Background(paperSky.SurfaceElevated),
										s.BorderWidth(1),
										s.BorderColor(paperSky.BorderSubtle),
										s.Overflow(s.Clip),
									).
									Children(func() {
										// R5: TargetName uses Grow(1)+Width(0)+MaxLines(1)+Ellipsis so 50-char names never overflow 900x600.
										mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
											mygoui.Text(item.TargetName).
												Label("pending-recovery-target-"+reqID).
												Style(
													s.Grow(1),
													s.Width(0),
													s.FontSize(12),
													s.FontWeight(s.Semibold),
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

										mygoui.Text(item.MessageTitle).Style(
											s.Width(s.Fill),
											s.FontSize(12),
											s.TextColor(paperSky.TextSecondary),
											s.MaxLines(1),
											s.Ellipsis("…"),
										)

										mygoui.Text("请求编号："+reqID).Style(
											s.Width(s.Fill),
											s.FontSize(12),
											s.FontFeatures("tnum"),
											s.TextColor(paperSky.TextMuted),
											s.MaxLines(1),
											s.Ellipsis("…"),
										)

										if item.StatusHint != "" {
											mygoui.Text(item.StatusHint).Style(
												s.Width(s.Fill),
												s.FontSize(12),
												s.TextColor(paperSky.DangerFg),
											)
										}

										mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Justify(s.End), s.Gap(6)).Children(func() {
											switch item.State {
											case PendingIntentReconciledCleanupFailed:
												if item.MatchedDeliveryID != "" {
													matchedID := item.MatchedDeliveryID
													mygoui.Button("查看对应交付").
														Label("查看已匹配交付-" + reqID).
														Style(subtleTinyButtonStyle()).
														OnClick(func() {
															dc.JumpToDelivery(matchedID)
														})
												}
												mygoui.Button("重试清理").
													Label("重试清理未决意图-" + reqID).
													Style(secondaryCompactButtonStyle()).
													OnClick(func() {
														dc.DismissPendingDispatch(reqID)
													})
											case PendingIntentReconcileFailed:
												mygoui.Button("重新核对").
													Label("重新核对单条意图-" + reqID).
													Style(secondaryCompactButtonStyle()).
													OnClick(dc.ReconcilePendingDispatches)
											default:
												mygoui.Button("清理意图").
													Label("清理未决意图-" + reqID).
													Style(secondaryCompactButtonStyle()).
													OnClick(func() {
														dc.DismissPendingDispatch(reqID)
													})
												if item.CanResend {
													mygoui.Button("以新请求重发").
														Label("重发未决意图-" + reqID).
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
				})
		})
}

func renderDeliveriesEmptyState(dc *deliveriesController) {
	mygoui.Column().
		Style(
			s.Grow(1),
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(20),
			s.Gap(8),
		).
		Children(func() {
			mygoui.Text(func() string {
				spec := deliveryFilterSpecByID(dc.statusFilter.Get())
				if spec.ID == DeliveryFilterAll {
					return "暂无交付记录"
				}
				return fmt.Sprintf("当前「%s」状态下暂无交付记录", spec.Label)
			}).Style(
				s.FontSize(15),
				s.FontWeight(s.Semibold),
				s.TextColor(paperSky.TextPrimary),
				s.TextAlign(s.Center),
			)
			mygoui.Text("可在收件箱消息详情中选择活跃目标发起外发，或切换上方状态筛选查看其他交付记录。").Style(
				s.FontSize(12),
				s.TextColor(paperSky.TextMuted),
				s.TextAlign(s.Center),
				s.MaxWidth(320),
			)
		})
}

// renderDeliveryRow draws a flat Paper · Sky delivery row with zero left colored vertical stripe.
func renderDeliveryRow(dc *deliveriesController, item deliveryRowItem) {
	del := item.Delivery
	delID := del.ID
	pal := deliveryStatusPalette(del.Status)
	isSelected := func() bool { return dc.selectedDeliveryID.Get() == delID }

	mygoui.Column().
		Label("delivery-row-"+delID).
		Style(
			s.Width(s.Fill),
			s.Padding(10, 12),
			s.Gap(4),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceSubtle)),
			s.When(isSelected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			dc.SelectDelivery(delID)
		}).
		Children(func() {
			// Line 1: Target name + semantic status badge
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				mygoui.Text(item.TargetName).Style(
					s.Grow(1),
					s.Width(0),
					s.FontSize(14),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
					s.MaxLines(1),
					s.Ellipsis("…"),
					s.When(isSelected, s.TextColor(paperSky.TextAccent)),
				)
				mygoui.Text(pal.Label).Style(
					s.FontSize(12),
					s.FontWeight(s.Medium),
					s.TextColor(pal.Fg),
					s.Background(pal.Bg),
					s.Padding(2, 8),
					s.Radius(paperSky.RadiusControl),
					s.NoShrink(true),
				)
			})

			// Line 2: Associated message title
			mygoui.Text(item.MessageTitle).Style(
				s.Width(s.Fill),
				s.FontSize(13),
				s.TextColor(paperSky.TextSecondary),
				s.MaxLines(1),
				s.Ellipsis("…"),
			)

			// Line 3: Attempt count + short delivery ID + monospaced timestamp
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				mygoui.Text(fmt.Sprintf("尝试 %d / %d", del.AttemptCount, del.MaxAttempts)).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
					s.NoShrink(true),
				)
				mygoui.Text(formatShortID(del.ID)).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
					s.MaxLines(1),
					s.Ellipsis("…"),
				)
				mygoui.Spacer()
				mygoui.Text(formatCompactTimestamp(del.UpdatedAt)).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
					s.NoShrink(true),
				)
			})
		})
}

func renderDeliveriesDetailPane(ctrl *inboxController, dc *deliveriesController) {
	isCompact := func() bool {
		sz := ctrl.uiCtx.Size().Get()
		return isCompactDetailLayout(sz.Width, sz.Height)
	}

	mygoui.Column().
		Label("deliveries-detail-pane").
		Style(
			s.Grow(1),
			s.Width(0),
			s.MinWidth(320),
			s.Height(s.Fill),
			s.Background(paperSky.SurfaceElevated),
			s.Overflow(s.Clip),
		).
		Children(func() {
			// Fused titlebar drag band
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			mygoui.Show(
				func() bool { return dc.selectedDeliveryID.Get() == "" },
				func() {
					mygoui.Column().Style(
						s.Grow(1),
						s.Width(s.Fill),
						s.Align(s.Center),
						s.Justify(s.Center),
						s.Padding(24),
						s.Gap(8),
					).Children(func() {
						mygoui.Text("选择一条交付记录查看详情").Style(
							s.FontSize(16),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.TextPrimary),
						)
						mygoui.Text("默认优先展示「结果未知」记录，便于人工核对后再决定是否再次外发。").Style(
							s.FontSize(13),
							s.TextColor(paperSky.TextMuted),
							s.MaxWidth(340),
							s.TextAlign(s.Center),
						)
					})
				},
				func() {
					mygoui.Show(
						func() bool { return dc.detailState.Get().errMsg != "" },
						func() {
							mygoui.Column().Style(
								s.Grow(1),
								s.Width(s.Fill),
								s.Align(s.Center),
								s.Justify(s.Center),
								s.Padding(24),
								s.Gap(12),
							).Children(func() {
								mygoui.Text(func() string { return dc.detailState.Get().errMsg }).Style(
									s.FontSize(13),
									s.TextColor(paperSky.DangerFg),
								)
								mygoui.Button("重试加载").
									Style(secondaryCompactButtonStyle()).
									OnClick(func() {
										dc.SelectDelivery(dc.selectedDeliveryID.Peek())
									})
							})
						},
						func() {
							renderSelectedDeliveryInspector(ctrl, dc, isCompact)
						},
					)
				},
			)
		})
}

func renderSelectedDeliveryInspector(ctrl *inboxController, dc *deliveriesController, isCompact func() bool) {
	mygoui.ScrollView().
		Label("deliveries-detail-scroll").
		Style(
			s.Grow(1),
			s.Height(0),
			s.Width(s.Fill),
			s.Padding(4, 20, 20, 20),
			s.When(isCompact, s.Padding(4, 16, 16, 16)),
		).
		Children(func() {
			mygoui.DynamicOn(
				func() string {
					st := dc.detailState.Get()
					if !st.loaded {
						return ""
					}
					return fmt.Sprintf(
						"%s:%s:%d:%s:%t:%t:%s:%d:%d",
						st.delivery.ID,
						st.delivery.Status,
						st.delivery.AttemptCount,
						st.delivery.UpdatedAt,
						st.targetActive,
						st.canResendSameInstance,
						st.configVersionText,
						len(st.delivery.ReceiptJSON),
						len(st.delivery.ErrorJSON),
					)
				},
				func(_ string) {
					st := dc.detailState.Peek()
					if !st.loaded {
						return
					}
					del := st.delivery
					pal := deliveryStatusPalette(del.Status)

					mygoui.Column().Style(s.Width(s.Fill), s.Gap(16)).Children(func() {
						// 1. Target heading + status badge + idempotency badge
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
							mygoui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
								mygoui.Text(st.targetName).
									Label("delivery-detail-target").
									Style(
										s.Width(s.Fill),
										s.FontSize(18),
										s.FontWeight(s.Semibold),
										s.TextColor(paperSky.TextPrimary),
									)
								mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(6)).Children(func() {
									mygoui.Text(pal.Label).
										Label("delivery-detail-status").
										Style(
											s.FontSize(12),
											s.FontWeight(s.Semibold),
											s.TextColor(pal.Fg),
											s.Background(pal.Bg),
											s.Padding(2, 8),
											s.Radius(paperSky.RadiusControl),
											s.NoShrink(true),
										)
									mygoui.Text(formatIdempotencyLabel(del.TargetIdempotency)).Style(
										s.FontSize(12),
										s.TextColor(paperSky.TextSecondary),
										s.Background(paperSky.SurfaceSubtle),
										s.Padding(2, 8),
										s.Radius(paperSky.RadiusControl),
										s.NoShrink(true),
									)
								})
							})

							// Associated message row + "查看原消息" action
							mygoui.Row().
								Style(
									s.Width(s.Fill),
									s.Align(s.Center),
									s.Gap(8),
									s.Padding(8, 12),
									s.Radius(paperSky.RadiusSurface),
									s.Background(paperSky.SurfaceCanvas),
								).
								Children(func() {
									mygoui.Column().Style(s.Grow(1), s.Width(0), s.Gap(2)).Children(func() {
										mygoui.Text("关联消息").Style(
											s.FontSize(12),
											s.TextColor(paperSky.TextMuted),
										)
										mygoui.Text(st.messageTitle).
											Label("delivery-detail-message-title").
											Style(
												s.Width(s.Fill),
												s.FontSize(13),
												s.FontWeight(s.Medium),
												s.TextColor(paperSky.TextPrimary),
												s.MaxLines(2),
												s.Ellipsis("…"),
											)
									})
									if st.messageAvailable {
										msgID := del.MessageID
										mygoui.Button("查看原消息").
											Label("查看原消息").
											Style(secondaryCompactButtonStyle()).
											OnClick(func() {
												ctrl.NavigateToMessage(msgID)
											})
									}
								})
						})

						// Feedback / Error banners
						mygoui.Show(func() bool { return dc.deliveryError.Get() != "" }, func() {
							mygoui.Text(func() string { return dc.deliveryError.Get() }).Style(
								s.Width(s.Fill),
								s.FontSize(12),
								s.TextColor(paperSky.DangerFg),
								s.Background(paperSky.DangerBg),
								s.Padding(8, 12),
								s.Radius(paperSky.RadiusSurface),
							)
						})
						mygoui.Show(func() bool { return dc.deliveryFeedback.Get() != "" && dc.deliveryError.Get() == "" }, func() {
							mygoui.Text(func() string { return dc.deliveryFeedback.Get() }).Style(
								s.Width(s.Fill),
								s.FontSize(12),
								s.FontFeatures("tnum"),
								s.TextColor(paperSky.SuccessFg),
								s.Background(paperSky.SuccessBg),
								s.Padding(8, 12),
								s.Radius(paperSky.RadiusSurface),
							)
						})

						// 2. Terminal state resend actions (unknown -> secondary confirmation modal; failed -> direct resend)
						if del.Status == domain.DeliveryStatusUnknown {
							mygoui.Column().
								Label("unknown-action-card").
								Style(
									s.Width(s.Fill),
									s.Padding(12),
									s.Gap(8),
									s.Radius(paperSky.RadiusSurface),
									s.Background(paperSky.WarningBg),
								).
								Children(func() {
									mygoui.Text("此交付处于未知状态，下游可能已收到该消息。系统不会自动重试，请核实下游后再决定是否再次外发。").Style(
										s.Width(s.Fill),
										s.FontSize(12),
										s.TextColor(paperSky.WarningFg),
									)
									mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(8)).Children(func() {
										if !st.canResendSameInstance {
											mygoui.Text(st.resendBlockedReason).Style(
												s.Grow(1),
												s.Width(0),
												s.FontSize(12),
												s.TextColor(paperSky.DangerFg),
											)
										}
										mygoui.Spacer()
										delCopy := del.Clone()
										mygoui.Button("再次外发").
											Label("再次外发").
											Disabled(!st.canResendSameInstance).
											Style(
												s.NoShrink(true),
												s.FontSize(12),
												s.FontWeight(s.Medium),
												s.Padding(6, 12),
												s.Radius(paperSky.RadiusControl),
												s.Background(paperSky.AccentPrimary),
												s.TextColor(paperSky.AccentContrast),
												s.Hover(s.Background(paperSky.AccentHover)),
												s.Pressed(s.Background(paperSky.AccentPressed)),
												s.When(!st.canResendSameInstance,
													s.Background(paperSky.SurfaceSubtle),
													s.TextColor(paperSky.TextMuted),
													s.BorderWidth(1),
													s.BorderColor(paperSky.BorderSubtle),
												),
											).
											OnClick(func() {
												dc.RequestUnknownResend(delCopy)
											})
									})
								})
						} else if del.Status == domain.DeliveryStatusFailed {
							mygoui.Column().
								Label("failed-action-row").
								Style(
									s.Width(s.Fill),
									s.Gap(8),
									s.Padding(10, 12),
									s.Radius(paperSky.RadiusSurface),
									s.Background(paperSky.DangerBg),
								).
								Children(func() {
									hintText := "该交付已失败，可直接以新请求重新发送。"
									if !st.canResendSameInstance {
										hintText = st.resendBlockedReason
									}
									mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Align(s.Center), s.Gap(8)).Children(func() {
										mygoui.Text(hintText).Style(
											s.Grow(1),
											s.Width(0),
											s.FontSize(12),
											s.TextColor(paperSky.DangerFg),
										)
										delCopy := del.Clone()
										mygoui.Button("重新发送").
											Label("重新发送").
											Disabled(!st.canResendSameInstance).
											Style(
												s.NoShrink(true),
												s.FontSize(12),
												s.FontWeight(s.Medium),
												s.Padding(6, 12),
												s.Radius(paperSky.RadiusControl),
												s.Background(paperSky.AccentPrimary),
												s.TextColor(paperSky.AccentContrast),
												s.Hover(s.Background(paperSky.AccentHover)),
												s.Pressed(s.Background(paperSky.AccentPressed)),
												s.When(!st.canResendSameInstance,
													s.Background(paperSky.SurfaceSubtle),
													s.TextColor(paperSky.TextMuted),
													s.BorderWidth(1),
													s.BorderColor(paperSky.BorderSubtle),
												),
											).
											OnClick(func() {
												dc.ResendFailedDelivery(delCopy)
											})
									})
								})
						}

						renderSubtleHorizontalRule()

						// 3. Metadata & Target Config Version Hint (flat, clean 4px grid, tnum)
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
							mygoui.Text("交付信息").Style(
								s.FontSize(13),
								s.FontWeight(s.Semibold),
								s.TextColor(paperSky.TextPrimary),
							)
							renderDeliveryMetaRow("尝试次数", fmt.Sprintf("%d / %d", del.AttemptCount, del.MaxAttempts), true)
							renderDeliveryMetaRow("结算方式", formatFinalizedByLabel(del.FinalizedBy), false)
							sendFact := "尚未发起出站请求"
							if del.SendAttempted {
								sendFact = "已尝试发起出站请求"
							}
							renderDeliveryMetaRow("出站尝试记录", sendFact, false)
							renderDeliveryMetaRow("创建时间", formatDetailedTimestamp(del.CreatedAt), true)
							renderDeliveryMetaRow("更新时间", formatDetailedTimestamp(del.UpdatedAt), true)
							renderDeliveryMetaRow("交付编号", del.ID, true)
							renderDeliveryMetaRow("请求编号", del.RequestID, true)

							// Target configuration version hint (R5-a)
							verBg := paperSky.SurfaceSubtle
							verFg := paperSky.TextSecondary
							if st.configVersionWarn {
								verBg = paperSky.WarningBg
								verFg = paperSky.WarningFg
							}
							mygoui.Row().
								Label("delivery-config-version-hint").
								Style(
									s.Width(s.Fill),
									s.Padding(6, 10),
									s.Radius(paperSky.RadiusControl),
									s.Background(verBg),
								).
								Children(func() {
									mygoui.Text(st.configVersionText).Style(
										s.Grow(1),
										s.Width(0),
										s.FontSize(12),
										s.FontFeatures("tnum"),
										s.TextColor(verFg),
									)
								})
						})

						// 4. Error Summary & Sanitized Error Payload (untrusted plain text only)
						if len(del.ErrorJSON) > 0 {
							renderSubtleHorizontalRule()
							errSummary := summarizeDeliveryError(del.ErrorJSON)
							errPretty := formatSafeDeliveryJSON(del.ErrorJSON)
							mygoui.Column().
								Label("delivery-error-section").
								Style(s.Width(s.Fill), s.Gap(8)).
								Children(func() {
									mygoui.Text("错误摘要（纯文本安全视图）").Style(
										s.FontSize(13),
										s.FontWeight(s.Semibold),
										s.TextColor(paperSky.DangerFg),
									)
									if errSummary != "" {
										mygoui.Text(errSummary).
											Label("delivery-error-summary").
											Selectable().
											PreserveSpaces().
											Style(
												s.Width(s.Fill),
												s.FontSize(13),
												s.TextColor(paperSky.DangerFg),
												s.Background(paperSky.DangerBg),
												s.Padding(8, 12),
												s.Radius(paperSky.RadiusControl),
											)
									}
									mygoui.Text(errPretty).
										Label("delivery-error-payload").
										Selectable().
										PreserveSpaces().
										Style(
											s.Width(s.Fill),
											s.FontSize(12),
											s.FontFeatures("tnum"),
											s.TextColor(paperSky.TextPrimary),
											s.Background(paperSky.SurfacePanel),
											s.Padding(10, 12),
											s.Radius(paperSky.RadiusControl),
										)
								})
						}

						// 5. Sanitized Receipt Payload (untrusted plain text only)
						if len(del.ReceiptJSON) > 0 {
							renderSubtleHorizontalRule()
							receiptPretty := formatSafeDeliveryJSON(del.ReceiptJSON)
							mygoui.Column().
								Label("delivery-receipt-section").
								Style(s.Width(s.Fill), s.Gap(8)).
								Children(func() {
									mygoui.Text("回执详情（纯文本安全视图）").Style(
										s.FontSize(13),
										s.FontWeight(s.Semibold),
										s.TextColor(paperSky.TextPrimary),
									)
									mygoui.Text(receiptPretty).
										Label("delivery-receipt-payload").
										Selectable().
										PreserveSpaces().
										Style(
											s.Width(s.Fill),
											s.FontSize(12),
											s.FontFeatures("tnum"),
											s.TextColor(paperSky.TextPrimary),
											s.Background(paperSky.SurfacePanel),
											s.Padding(10, 12),
											s.Radius(paperSky.RadiusControl),
										)
								})
						}
					})
				},
			)
		})
}

func renderDeliveryMetaRow(label, value string, mono bool) {
	valAttrs := []s.Attr{
		s.Grow(1),
		s.Width(0),
		s.FontSize(12),
		s.TextColor(paperSky.TextPrimary),
	}
	if mono {
		valAttrs = append(valAttrs, s.FontFeatures("tnum"))
	}
	mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(8)).Children(func() {
		mygoui.Text(label).Style(
			s.Width(80),
			s.NoShrink(true),
			s.FontSize(12),
			s.TextColor(paperSky.TextMuted),
		)
		mygoui.Text(value).Selectable().Style(valAttrs...)
	})
}
