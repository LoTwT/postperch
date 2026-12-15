package ui

import (
	"fmt"

	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

func computeUnknownDialogHeights(winH float32) (panelMaxH, bodyScrollMaxH float32) {
	if winH <= 0 {
		winH = defaultWindowHeight
	}
	panelMaxH = winH - 48
	if panelMaxH > 680 {
		panelMaxH = 680
	}
	if panelMaxH < 360 {
		panelMaxH = 360
	}
	// Reserve ~220px for panel padding, header, pinned checkbox, and action footer so the
	// checkbox and confirm button remain anchored inside the viewport even with 700-char titles.
	bodyScrollMaxH = panelMaxH - 220
	if bodyScrollMaxH < 120 {
		bodyScrollMaxH = 120
	}
	return panelMaxH, bodyScrollMaxH
}

// renderUnknownResendDialog displays the mandatory secondary checkbox confirmation modal
// before re-dispatching a terminal "unknown" delivery (docs/specs/desktop.md §6.3 #7).
// The confirm button remains strictly disabled until the user explicitly checks the box.
func renderUnknownResendDialog(ctrl *inboxController) {
	dc := ctrl.deliveries
	if dc == nil {
		return
	}

	panelMaxH := func() s.Length {
		p, _ := computeUnknownDialogHeights(ctrl.uiCtx.Size().Get().Height)
		return s.Px(p)
	}
	bodyMaxH := func() s.Length {
		_, b := computeUnknownDialogHeights(ctrl.uiCtx.Size().Get().Height)
		return s.Px(b)
	}

	mygoui.DialogBase(dc.unknownConfirmOpen, func(backdrop, panel mygoui.Element) {
		backdrop.Style(
			s.Align(s.Center),
			s.Justify(s.Center),
			s.Padding(20),
			s.Background(s.RGBA(22, 22, 21, 0.36)),
		)
		panel.
			Label("unknown-resend-dialog").
			Style(
				s.Width(520),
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
			func() string {
				t := dc.unknownConfirmTarget.Get()
				if t == nil {
					return ""
				}
				return fmt.Sprintf("%s#%d#%d", t.Delivery.ID, t.ExpectedConfigRevision, t.RevisionCheckCount)
			},
			func(_ string) {
				target := dc.unknownConfirmTarget.Peek()
				if target == nil {
					return
				}
				del := target.Delivery

				// 1. Pinned Header
				mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
					mygoui.Text("确认再次外发").Style(
						s.FontSize(18),
						s.FontWeight(s.Bold),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Text("结果未知").Style(
						s.FontSize(12),
						s.FontWeight(s.Semibold),
						s.TextColor(paperSky.WarningFg),
						s.Background(paperSky.WarningBg),
						s.Padding(2, 8),
						s.Radius(paperSky.RadiusControl),
					)
				})

				// 2. Bounded Scrollable Middle Body (R4: prevents 700-char titles from pushing
				//    the checkbox & action buttons outside 900x600 viewport)
				mygoui.ScrollView().
					Label("unknown-dialog-scroll").
					Style(
						s.Width(s.Fill),
						s.MaxHeight(bodyMaxH),
						s.Shrink(1),
					).
					Children(func() {
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
							// R2: Revision drift warning banner when target config updated while modal was open
							if target.RevisionDriftNotice != "" {
								mygoui.Row().
									Label("unknown-revision-drift-banner").
									Style(
										s.Width(s.Fill),
										s.Padding(10, 12),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.DangerBg),
									).
									Children(func() {
										mygoui.Text(target.RevisionDriftNotice).Style(
											s.Grow(1),
											s.Width(0),
											s.FontSize(12),
											s.FontWeight(s.Medium),
											s.TextColor(paperSky.DangerFg),
										)
									})
							}

							// Explicit downstream duplicate-delivery warning (R6: no raw internal field names)
							mygoui.Column().
								Style(
									s.Width(s.Fill),
									s.Padding(12),
									s.Gap(6),
									s.Radius(paperSky.RadiusSurface),
									s.Background(paperSky.WarningBg),
								).
								Children(func() {
									mygoui.Text("下游可能已收到该消息，本次确认将创建全新交付记录（生成新的交付编号）。").Style(
										s.Width(s.Fill),
										s.FontSize(13),
										s.FontWeight(s.Semibold),
										s.TextColor(paperSky.WarningFg),
									)
									mygoui.Text("原交付记录不会被覆盖或修改；若下游已处理原请求，再次外发可能产生重复通知。").Style(
										s.Width(s.Fill),
										s.FontSize(12),
										s.TextColor(paperSky.TextSecondary),
									)
								})

							// Target & original delivery context
							mygoui.Column().
								Style(
									s.Width(s.Fill),
									s.Padding(12),
									s.Gap(6),
									s.Radius(paperSky.RadiusSurface),
									s.Background(paperSky.SurfaceCanvas),
								).
								Children(func() {
									renderDeliveryMetaRow("目标", target.TargetName, false)
									renderDeliveryMetaRow("当前配置版本", fmt.Sprintf("v%d", target.ExpectedConfigRevision), true)
									renderDeliveryMetaRow("原消息", target.MessageTitle, false)
									renderDeliveryMetaRow("原交付编号", del.ID, true)
									renderDeliveryMetaRow("尝试次数", fmt.Sprintf("%d / %d", del.AttemptCount, del.MaxAttempts), true)
								})
						})
					})

				// 3. Pinned Bottom Confirmation Checkbox + Footer Buttons (R4)
				mygoui.Column().
					Label("unknown-dialog-footer").
					Style(s.Width(s.Fill), s.Gap(12), s.NoShrink(true)).
					Children(func() {
						mygoui.Checkbox(
							dc.unknownConfirmChecked,
							"我已核实下游状态，确认以全新请求创建全新交付记录（生成新的交付编号）",
						).
							Label("确认再次外发勾选框").
							Style(
								s.Width(s.Fill),
								s.FontSize(13),
								s.TextColor(paperSky.TextPrimary),
							)

						mygoui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
							mygoui.Button("取消").
								Label("取消再次外发").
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
								).
								OnClick(dc.CancelUnknownResend)

							isDisabled := func() bool { return !dc.unknownConfirmChecked.Get() }
							mygoui.Button("确认再次外发").
								Label("确认再次外发").
								Disabled(isDisabled).
								Style(
									s.FontSize(13),
									s.FontWeight(s.Medium),
									s.Padding(8, 16),
									s.Radius(paperSky.RadiusControl),
									s.Background(paperSky.AccentPrimary),
									s.TextColor(paperSky.AccentContrast),
									s.Hover(s.Background(paperSky.AccentHover)),
									s.Pressed(s.Background(paperSky.AccentPressed)),
									s.When(isDisabled,
										s.Background(paperSky.SurfaceSubtle),
										s.TextColor(paperSky.TextMuted),
										s.BorderWidth(1),
										s.BorderColor(paperSky.BorderSubtle),
									),
								).
								OnClick(dc.ConfirmUnknownResend)
						})
					})
			},
		)
	})
}
