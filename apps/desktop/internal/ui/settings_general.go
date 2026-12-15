package ui

import (
	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

type autostartUIState string

const (
	autostartStateDisabled         autostartUIState = "disabled"
	autostartStateEnabled          autostartUIState = "enabled"
	autostartStateRequiresApproval autostartUIState = "requires_approval"
)

type generalSettingsController struct {
	svc    *application.AppService
	parent *inboxController

	autostartState *mygoui.Signal[autostartUIState]
	feedbackMsg    *mygoui.Signal[string]
	errorMsg       *mygoui.Signal[string]
}

func newGeneralSettingsController(svc *application.AppService, parent *inboxController) *generalSettingsController {
	return &generalSettingsController{
		svc:    svc,
		parent: parent,
	}
}

func (g *generalSettingsController) init() {
	initState := autostartStateDisabled
	initErr := ""
	if mgr := g.svc.Autostart(); mgr != nil {
		enabled, err := mgr.IsEnabled()
		if err != nil {
			if application.IsAutostartRequiresApproval(err) {
				initState = autostartStateRequiresApproval
			} else {
				initErr = "读取登录自启状态失败：" + sanitizeUserVisibleSummary(err.Error())
			}
		} else if enabled {
			initState = autostartStateEnabled
		}
	}
	g.autostartState = mygoui.NewSignal(initState)
	g.feedbackMsg = mygoui.NewSignal("")
	g.errorMsg = mygoui.NewSignal(initErr)
}

func (g *generalSettingsController) RefreshAutostartStatus(showFeedback bool) {
	g.errorMsg.Set("")
	if showFeedback {
		g.feedbackMsg.Set("")
	}
	mgr := g.svc.Autostart()
	if mgr == nil {
		g.autostartState.Set(autostartStateDisabled)
		return
	}
	enabled, err := mgr.IsEnabled()
	if err != nil {
		if application.IsAutostartRequiresApproval(err) {
			g.autostartState.Set(autostartStateRequiresApproval)
			return
		}
		g.errorMsg.Set("读取登录自启状态失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	if enabled {
		g.autostartState.Set(autostartStateEnabled)
		if showFeedback {
			g.feedbackMsg.Set("已同步系统登录自启状态：当前已开启。")
		}
		return
	}
	// Preserve pending RequiresApproval state if user refreshed before approving in macOS System Settings.
	if g.autostartState.Peek() == autostartStateRequiresApproval {
		if showFeedback {
			g.feedbackMsg.Set("尚未在 macOS 系统设置中批准，请在「系统设置 → 通用 → 登录项」中允许后再次刷新。")
		}
		return
	}
	g.autostartState.Set(autostartStateDisabled)
	if showFeedback {
		g.feedbackMsg.Set("已同步系统登录自启状态：当前已关闭。")
	}
}

func (g *generalSettingsController) ToggleAutostart() {
	g.errorMsg.Set("")
	g.feedbackMsg.Set("")
	mgr := g.svc.Autostart()
	if mgr == nil {
		g.errorMsg.Set("当前运行环境不支持登录自启设置")
		return
	}
	cur := g.autostartState.Peek()
	wantEnable := cur == autostartStateDisabled

	if err := mgr.SetEnabled(wantEnable); err != nil {
		if wantEnable && application.IsAutostartRequiresApproval(err) {
			g.autostartState.Set(autostartStateRequiresApproval)
			g.feedbackMsg.Set("已向系统登记登录自启，请前往 macOS「系统设置 → 通用 → 登录项」批准 PostPerch。")
			return
		}
		g.errorMsg.Set("更新登录自启失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	if wantEnable {
		g.autostartState.Set(autostartStateEnabled)
		g.feedbackMsg.Set("已开启登录时自动启动 PostPerch。")
	} else {
		g.autostartState.Set(autostartStateDisabled)
		g.feedbackMsg.Set("已关闭登录自启。")
	}
}

func (g *generalSettingsController) CopyDataDir() {
	g.errorMsg.Set("")
	g.feedbackMsg.Set("")
	dir := g.svc.Paths().DataDir
	if err := g.parent.writeClipboardText(dir); err != nil {
		g.errorMsg.Set("复制数据目录路径失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	g.feedbackMsg.Set("已复制应用数据目录路径至剪贴板。")
}

func formatAutostartBadgeLabel(st autostartUIState) string {
	switch st {
	case autostartStateEnabled:
		return "已开启"
	case autostartStateRequiresApproval:
		return "待系统设置批准"
	default:
		return "已关闭"
	}
}

func renderGeneralSettingsWorkspace(ctrl *inboxController) {
	gc := ctrl.generalSettings
	if gc == nil {
		return
	}
	info := ctrl.svc.BuildInfo()
	dataDir := ctrl.svc.Paths().DataDir
	buildModeLabel := "正式构建"
	if info.IsDevBuild {
		buildModeLabel = "开发构建"
	}

	mygoui.Column().
		Label("general-settings-workspace").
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
				Label("general-settings-scroll").
				Style(s.Grow(1), s.Height(0), s.Width(s.Fill)).
				Children(func() {
					mygoui.Column().
						Style(s.Width(s.Fill), s.Padding(4, 24, 32, 24), s.Gap(20)).
						Children(func() {
							mygoui.Column().Style(s.Width(s.Fill), s.MaxWidth(720), s.Gap(20)).Children(func() {
								// Header
								mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
									mygoui.Text("通用设置").Style(
										s.FontSize(20),
										s.FontWeight(s.Bold),
										s.TextColor(paperSky.TextPrimary),
									)
									mygoui.Text("管理登录自启、菜单栏常驻行为、应用数据目录与当前产品版本。").Style(
										s.Width(s.Fill),
										s.FontSize(13),
										s.TextColor(paperSky.TextSecondary),
									)
								})

								// Feedback / Error banners
								mygoui.Show(func() bool { return gc.feedbackMsg.Get() != "" }, func() {
									mygoui.Row().
										Label("general-feedback-banner").
										Style(
											s.Width(s.Fill),
											s.Padding(10, 12),
											s.Radius(paperSky.RadiusControl),
											s.Background(paperSky.SuccessBg),
										).
										Children(func() {
											mygoui.Text(func() string { return gc.feedbackMsg.Get() }).Style(
												s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.SuccessFg),
											)
										})
								})
								mygoui.Show(func() bool { return gc.errorMsg.Get() != "" }, func() {
									mygoui.Row().
										Label("general-error-banner").
										Style(
											s.Width(s.Fill),
											s.Padding(10, 12),
											s.Radius(paperSky.RadiusControl),
											s.Background(paperSky.DangerBg),
										).
										Children(func() {
											mygoui.Text(func() string { return gc.errorMsg.Get() }).Style(
												s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.DangerFg),
											)
										})
								})

								// Section 1: Login Autostart
								mygoui.Column().
									Label("general-autostart-section").
									Style(
										s.Width(s.Fill),
										s.Padding(16),
										s.Gap(12),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.SurfaceCanvas),
									).
									Children(func() {
										mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(10)).Children(func() {
											mygoui.Column().Style(s.Grow(1), s.Width(0), s.Gap(4)).Children(func() {
												mygoui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
													mygoui.Text("登录时自动启动").Style(
														s.FontSize(14),
														s.FontWeight(s.Semibold),
														s.TextColor(paperSky.TextPrimary),
													)
													mygoui.Text(func() string {
														return formatAutostartBadgeLabel(gc.autostartState.Get())
													}).
														Label("autostart-status-badge").
														Style(
															s.FontSize(12),
															s.FontWeight(s.Semibold),
															s.Padding(2, 8),
															s.Radius(paperSky.RadiusControl),
															s.TextColor(paperSky.TextMuted),
															s.Background(paperSky.SurfaceSubtle),
															s.When(func() bool { return gc.autostartState.Get() == autostartStateEnabled },
																s.TextColor(paperSky.SuccessFg),
																s.Background(paperSky.SuccessBg),
															),
															s.When(func() bool { return gc.autostartState.Get() == autostartStateRequiresApproval },
																s.TextColor(paperSky.WarningFg),
																s.Background(paperSky.WarningBg),
															),
														)
												})
												mygoui.Text("登录 macOS 后自动在后台常驻菜单栏启动，保持已启用来源的增量同步与交付监控。").Style(
													s.Width(s.Fill),
													s.FontSize(12),
													s.TextColor(paperSky.TextSecondary),
												)
											})

											mygoui.Row().Style(s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
												mygoui.Button("刷新状态").
													Label("autostart-refresh-btn").
													Style(secondaryCompactButtonStyle()).
													OnClick(func() { gc.RefreshAutostartStatus(true) })

												mygoui.Button(func() string {
													switch gc.autostartState.Get() {
													case autostartStateEnabled:
														return "关闭自启"
													case autostartStateRequiresApproval:
														return "取消登记"
													default:
														return "开启自启"
													}
												}).
													Label("autostart-toggle-btn").
													Style(
														primaryCompactButtonStyle(),
														s.When(func() bool { return gc.autostartState.Get() != autostartStateDisabled }, secondaryCompactButtonStyle()),
													).
													OnClick(gc.ToggleAutostart)
											})
										})

										// RequiresApproval pending callout
										mygoui.Show(func() bool { return gc.autostartState.Get() == autostartStateRequiresApproval }, func() {
											mygoui.Column().
												Label("autostart-approval-notice").
												Style(
													s.Width(s.Fill),
													s.Padding(10, 12),
													s.Gap(4),
													s.Radius(paperSky.RadiusControl),
													s.Background(paperSky.WarningBg),
												).
												Children(func() {
													mygoui.Text("等待 macOS 系统设置批准").Style(
														s.FontSize(12),
														s.FontWeight(s.Semibold),
														s.TextColor(paperSky.WarningFg),
													)
													mygoui.Text("请打开 macOS「系统设置 → 通用 → 登录项」，在允许于后台运行列表中批准 PostPerch，完成后点击「刷新状态」确认生效。").Style(
														s.Width(s.Fill),
														s.FontSize(12),
														s.TextColor(paperSky.TextSecondary),
													)
												})
										})
									})

								// Section 2: Close-to-menu-bar Explanation
								mygoui.Column().
									Label("general-tray-behavior-section").
									Style(
										s.Width(s.Fill),
										s.Padding(16),
										s.Gap(8),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.SurfaceCanvas),
									).
									Children(func() {
										mygoui.Text("关闭窗口常驻菜单栏").Style(
											s.FontSize(14),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.TextPrimary),
										)
										mygoui.Text("点击主窗口关闭按钮默认将窗口隐藏至 macOS 顶部菜单栏，不会中断后台插件调度、来源同步、租约监控或待发送投递。").Style(
											s.Width(s.Fill),
											s.FontSize(13),
											s.TextColor(paperSky.TextSecondary),
										)
										mygoui.Text("如需完整停止所有后台任务并安全关闭数据库，请在顶部菜单栏中点击「退出 PostPerch」。").Style(
											s.Width(s.Fill),
											s.FontSize(12),
											s.TextColor(paperSky.TextMuted),
										)
									})

								// Section 3: App Data Directory & Product Version
								mygoui.Column().
									Label("general-storage-version-section").
									Style(
										s.Width(s.Fill),
										s.Padding(16),
										s.Gap(12),
										s.Radius(paperSky.RadiusSurface),
										s.Background(paperSky.SurfaceCanvas),
									).
									Children(func() {
										mygoui.Text("应用数据目录与版本").Style(
											s.FontSize(14),
											s.FontWeight(s.Semibold),
											s.TextColor(paperSky.TextPrimary),
										)

										mygoui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
											mygoui.Text("本地数据目录（独立桌面数据库与单实例锁文件）").Style(
												s.FontSize(12),
												s.TextColor(paperSky.TextMuted),
											)
											mygoui.Row().
												Style(
													s.Width(s.Fill),
													s.Align(s.Center),
													s.Gap(8),
													s.Padding(8, 12),
													s.Radius(paperSky.RadiusControl),
													s.Background(paperSky.SurfaceElevated),
													s.BorderWidth(1),
													s.BorderColor(paperSky.BorderSubtle),
												).
												Children(func() {
													mygoui.Text(dataDir).
														Label("general-data-dir-path").
														Style(
															s.Grow(1),
															s.Width(0),
															s.FontSize(12),
															s.FontFeatures("tnum"),
															s.TextColor(paperSky.TextPrimary),
														)
													mygoui.Button("复制路径").
														Label("general-copy-datadir-btn").
														Style(secondaryCompactButtonStyle()).
														OnClick(gc.CopyDataDir)
												})
										})

										renderPluginMetaRow("当前产品版本", info.ProductVersion, true)
										renderPluginMetaRow("构建模式", buildModeLabel, false)
									})
							})
						})
				})
		})
}
