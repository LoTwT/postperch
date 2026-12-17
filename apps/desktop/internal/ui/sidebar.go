package ui

import (
	"fmt"

	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

func renderSidebar(ctrl *inboxController) {
	version := ctrl.svc.BuildInfo().ProductVersion

	mygoui.Column().
		Label("nav-pane").
		Style(
			s.Width(func() s.Length {
				w := computeThreePaneWidths(ctrl.uiCtx.Size().Get().Width)
				return s.Px(w.Nav)
			}),
			s.NoShrink(true),
			s.Height(s.Fill),
			s.Background(paperSky.SurfacePanel),
			s.Overflow(s.Clip),
		).
		Children(func() {
			// Traffic-light safe area + window drag region (TitleBarHiddenInset)
			mygoui.Row().
				DragWindow().
				Style(
					s.Width(s.Fill),
					s.Height(func() s.Length { return s.Px(titleBarBandHeight(ctrl.uiCtx)) }),
					s.NoShrink(true),
				)

			// Brand header
			mygoui.Row().
				Style(
					s.Width(s.Fill),
					s.Align(s.Center),
					s.Padding(0, 16, 16, 16),
					s.Gap(8),
					s.NoShrink(true),
				).
				Children(func() {
					mygoui.Text("PostPerch").Style(
						s.FontSize(18),
						s.FontWeight(s.Bold),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Text("v"+version).Style(
						s.FontSize(12),
						s.FontFeatures("tnum"),
						s.TextColor(paperSky.TextMuted),
						s.Background(paperSky.SurfaceSubtle),
						s.Padding(2, 6),
						s.Radius(paperSky.RadiusControl),
					)
				})

			// Scrollable navigation groups separated by whitespace (compact spacing at <=660px height)
			compactNav := func() bool { return ctrl.uiCtx.Size().Get().Height <= 660 }
			mygoui.ScrollView().
				Label("nav-scroll").
				Style(
					s.Grow(1),
					s.Height(0),
					s.Width(s.Fill),
					s.Padding(0, 12, 12, 12),
				).
				Children(func() {
					mygoui.Column().Style(
						s.Width(s.Fill),
						s.Gap(24),
						s.When(compactNav, s.Gap(12)),
					).Children(func() {
						// Group 1: Inbox 5 Groups
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(4), s.When(compactNav, s.Gap(2))).Children(func() {
							mygoui.Text("收件箱").Style(navSectionHeadingStyle())
							for _, spec := range inboxGroupSpecs {
								g := spec
								isSelected := func() bool {
									return ctrl.activeSection.Get() == SectionInbox && ctrl.activeGroup.Get() == g.ID
								}
								renderNavItem(ctrl, g.Title, g.ID == GroupAgentDismissed, isSelected, func() {
									ctrl.SelectGroup(g.ID)
								})
							}
						})

						// Group 2: Quick Source Filters (backed by sources.display_name across active & tombstoned sources)
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(4), s.When(compactNav, s.Gap(2))).Children(func() {
							mygoui.Text("快捷来源").Style(navSectionHeadingStyle())
							renderNavItem(
								ctrl,
								"全部来源",
								false,
								func() bool {
									return ctrl.activeSection.Get() == SectionInbox && ctrl.sourceFilter.Get() == ""
								},
								func() { ctrl.SetSourceFilter("") },
							)
							mygoui.For(
								func() []sourceOption { return ctrl.sourceOptions.Get() },
								func(opt sourceOption) string {
									return fmt.Sprintf("%s|%s|%t", opt.ID, opt.DisplayName, opt.Tombstoned)
								},
								func(opt sourceOption) {
									renderSourceNavItem(ctrl, opt)
								},
							)
						})

						// Group 3: Deliveries & Settings
						mygoui.Column().Style(s.Width(s.Fill), s.Gap(4), s.When(compactNav, s.Gap(2))).Children(func() {
							mygoui.Text("工作区与设置").Style(navSectionHeadingStyle())
							mygoui.Show(
								func() bool { return ctrl.showDeliveriesUI() },
								func() {
									renderDeliveriesNavItem(ctrl)
								},
							)
							renderPluginsNavItem(ctrl)
							renderSectionNavItem(ctrl, "MCP 接入", SectionMCP)
							renderSectionNavItem(ctrl, "通用设置", SectionGeneral)
							renderSectionNavItem(ctrl, "运行诊断", SectionDiagnostics)
						})
					})
				})

			// Footer status strip: reactive external MCP badge (zero credentials exposed)
			renderSubtleHorizontalRule()
			mygoui.Row().
				Style(
					s.Width(s.Fill),
					s.Padding(12, 16),
					s.NoShrink(true),
				).
				Children(func() {
					mygoui.Text(func() string {
						return formatMCPStatusBadge(ctrl.mcpStatus.Get())
					}).Style(
						s.FontSize(12),
						s.TextColor(paperSky.AgentFg),
						s.Background(paperSky.AgentBg),
						s.Padding(4, 8),
						s.Radius(paperSky.RadiusControl),
						s.MaxLines(1),
						s.Ellipsis("…"),
					)
				})
		})
}

func renderSourceNavItem(ctrl *inboxController, opt sourceOption) {
	srcKey := opt.ID
	selected := func() bool {
		return ctrl.activeSection.Get() == SectionInbox && ctrl.sourceFilter.Get() == srcKey
	}
	compactNav := func() bool { return ctrl.uiCtx.Size().Get().Height <= 660 }

	mygoui.Row().
		Label("nav-"+opt.DisplayName).
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Padding(8, 12),
			s.When(compactNav, s.Padding(5, 12)),
			s.Gap(6),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceHover)),
			s.When(selected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			ctrl.SetSourceFilter(srcKey)
		}).
		Children(func() {
			mygoui.Text(opt.DisplayName).Style(
				s.Grow(1),
				s.Width(0),
				s.FontSize(13),
				s.TextColor(paperSky.TextSecondary),
				s.MaxLines(1),
				s.Ellipsis("…"),
				s.When(selected, s.TextColor(paperSky.TextAccent), s.FontWeight(s.Semibold)),
			)
			if opt.Tombstoned {
				mygoui.Text("已卸载").Style(
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
					s.Background(paperSky.SurfaceSubtle),
					s.Padding(0, 6),
					s.Radius(paperSky.RadiusControl),
					s.NoShrink(true),
				)
			}
		})
}

func renderNavItem(ctrl *inboxController, label string, isAgentGroup bool, selected func() bool, onClick func()) {
	compactNav := func() bool { return ctrl.uiCtx.Size().Get().Height <= 660 }
	mygoui.Row().
		Label("nav-"+label).
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Padding(8, 12),
			s.When(compactNav, s.Padding(5, 12)),
			s.Gap(8),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceHover)),
			s.When(selected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(onClick).
		Children(func() {
			mygoui.Text(label).Style(
				s.Grow(1),
				s.Width(0),
				s.FontSize(13),
				s.TextColor(paperSky.TextSecondary),
				s.MaxLines(1),
				s.Ellipsis("…"),
				s.When(selected, s.TextColor(paperSky.TextAccent), s.FontWeight(s.Semibold)),
			)
			if isAgentGroup {
				mygoui.Text("查漏").Style(
					s.FontSize(12),
					s.TextColor(paperSky.AgentFg),
					s.Background(paperSky.AgentBg),
					s.Padding(0, 6),
					s.Radius(paperSky.RadiusControl),
					s.NoShrink(true),
				)
			}
		})
}

func renderSectionNavItem(ctrl *inboxController, label string, sec ShellSection) {
	renderNavItem(
		ctrl,
		label,
		false,
		func() bool { return ctrl.activeSection.Get() == sec },
		func() { ctrl.NavigateToSection(sec) },
	)
}

func renderPluginsNavItem(ctrl *inboxController) {
	selected := func() bool { return ctrl.activeSection.Get() == SectionPlugins }
	compactNav := func() bool { return ctrl.uiCtx.Size().Get().Height <= 660 }
	mygoui.Row().
		Label("nav-插件管理").
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Padding(8, 12),
			s.When(compactNav, s.Padding(5, 12)),
			s.Gap(8),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceHover)),
			s.When(selected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			ctrl.NavigateToSection(SectionPlugins)
		}).
		Children(func() {
			mygoui.Text("插件管理").Style(
				s.Grow(1),
				s.Width(0),
				s.FontSize(13),
				s.TextColor(paperSky.TextSecondary),
				s.MaxLines(1),
				s.Ellipsis("…"),
				s.When(selected, s.TextColor(paperSky.TextAccent), s.FontWeight(s.Semibold)),
			)
			mygoui.Show(
				func() bool { return ctrl.reapprovalCount.Get() > 0 },
				func() {
					mygoui.Text("重授").Style(
						s.FontSize(12),
						s.TextColor(paperSky.WarningFg),
						s.Background(paperSky.WarningBg),
						s.Padding(0, 6),
						s.Radius(paperSky.RadiusControl),
						s.NoShrink(true),
					)
				},
			)
		})
}

func renderDeliveriesNavItem(ctrl *inboxController) {
	selected := func() bool { return ctrl.activeSection.Get() == SectionDeliveries }
	compactNav := func() bool { return ctrl.uiCtx.Size().Get().Height <= 660 }
	mygoui.Row().
		Label("nav-交付记录").
		Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Padding(8, 12),
			s.When(compactNav, s.Padding(5, 12)),
			s.Gap(8),
			s.Radius(paperSky.RadiusSurface),
			s.Cursor(s.CursorPointer),
			s.Hover(s.Background(paperSky.SurfaceHover)),
			s.When(selected, s.Background(paperSky.AccentSoft)),
		).
		OnClick(func() {
			ctrl.NavigateToSection(SectionDeliveries)
		}).
		Children(func() {
			mygoui.Text("交付记录").Style(
				s.Grow(1),
				s.Width(0),
				s.FontSize(13),
				s.TextColor(paperSky.TextSecondary),
				s.MaxLines(1),
				s.Ellipsis("…"),
				s.When(selected, s.TextColor(paperSky.TextAccent), s.FontWeight(s.Semibold)),
			)
			mygoui.Show(
				func() bool {
					return ctrl.deliveries != nil && len(ctrl.deliveries.unresolvedPending.Get()) > 0
				},
				func() {
					mygoui.Text("未决").Style(
						s.FontSize(12),
						s.TextColor(paperSky.WarningFg),
						s.Background(paperSky.WarningBg),
						s.Padding(0, 6),
						s.Radius(paperSky.RadiusControl),
						s.NoShrink(true),
					)
				},
			)
		})
}

func navSectionHeadingStyle() s.Attr {
	return s.Of(
		s.FontSize(12),
		s.FontWeight(s.Semibold),
		s.TextColor(paperSky.TextMuted),
		s.Padding(0, 12, 4, 12),
	)
}
