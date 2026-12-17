package ui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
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

	// Desktop-wide network proxy & TUN Fake-IP settings
	persistedProxyURL string
	proxyMode         *mygoui.Signal[domain.NetworkProxyMode]
	proxyURL          *mygoui.Signal[string]
	allowTUNFakeIP    *mygoui.Signal[bool]
	networkFeedback   *mygoui.Signal[string]
	networkError      *mygoui.Signal[string]

	// Controlled data retention & storage pruning settings
	persistedRetention         *mygoui.Signal[domain.RetentionSettings]
	retentionLoaded            *mygoui.Signal[bool]
	retentionEventDaysInput    *mygoui.Signal[string]
	retentionEventMinKeepInput *mygoui.Signal[string]
	retentionArchiveEnabled    *mygoui.Signal[bool]
	retentionArchiveDaysInput  *mygoui.Signal[string]
	retentionRunning           *mygoui.Signal[bool]
	retentionFeedback          *mygoui.Signal[string]
	retentionError             *mygoui.Signal[string]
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
	initNet := domain.DefaultNetworkSettings()
	initNetErr := ""
	if loaded, err := g.svc.GetNetworkSettings(context.Background()); err != nil {
		initNetErr = "读取网络与代理设置失败：" + sanitizeUserVisibleSummary(err.Error())
	} else {
		initNet = loaded
	}

	initRet := domain.DefaultRetentionSettings()
	initRetLoaded := false
	initRetErr := ""
	if loaded, err := g.svc.GetRetentionSettings(context.Background()); err != nil {
		initRetErr = "读取数据保留策略失败：" + sanitizeUserVisibleSummary(err.Error())
	} else {
		initRet = loaded
		initRetLoaded = true
	}

	g.autostartState = mygoui.NewSignal(initState)
	g.feedbackMsg = mygoui.NewSignal("")
	g.errorMsg = mygoui.NewSignal(initErr)
	g.persistedProxyURL = initNet.ProxyURL
	g.proxyMode = mygoui.NewSignal(initNet.ProxyMode)
	g.proxyURL = mygoui.NewSignal(initNet.ProxyURL)
	g.allowTUNFakeIP = mygoui.NewSignal(initNet.AllowTUNFakeIP)
	g.networkFeedback = mygoui.NewSignal("")
	g.networkError = mygoui.NewSignal(initNetErr)

	g.persistedRetention = mygoui.NewSignal(initRet)
	g.retentionLoaded = mygoui.NewSignal(initRetLoaded)
	g.retentionEventDaysInput = mygoui.NewSignal(strconv.Itoa(initRet.EventRetentionDays))
	g.retentionEventMinKeepInput = mygoui.NewSignal(strconv.Itoa(initRet.EventMinKeepCount))
	g.retentionArchiveEnabled = mygoui.NewSignal(initRet.EntityArchiveRetentionEnabled)
	g.retentionArchiveDaysInput = mygoui.NewSignal(strconv.Itoa(initRet.EntityArchiveRetentionDays))
	g.retentionRunning = mygoui.NewSignal(false)
	g.retentionFeedback = mygoui.NewSignal("")
	g.retentionError = mygoui.NewSignal(initRetErr)
}

// RefreshNetworkSettings reloads the persisted network settings from SQLite and resets any
// unsaved manual proxy draft or stale banner so returning to General Settings starts clean.
func (g *generalSettingsController) RefreshNetworkSettings() {
	g.networkFeedback.Set("")
	g.networkError.Set("")
	loaded, err := g.svc.GetNetworkSettings(context.Background())
	if err != nil {
		g.networkError.Set("读取网络与代理设置失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	g.persistedProxyURL = loaded.ProxyURL
	g.proxyMode.Set(loaded.ProxyMode)
	g.proxyURL.Set(loaded.ProxyURL)
	g.allowTUNFakeIP.Set(loaded.AllowTUNFakeIP)
}

func (g *generalSettingsController) SetProxyMode(mode domain.NetworkProxyMode) {
	if !mode.IsValid() {
		return
	}
	g.proxyMode.Set(mode)
	g.networkFeedback.Set("")
	g.networkError.Set("")
}

func (g *generalSettingsController) OnNetworkFieldChanged() {
	g.networkFeedback.Set("")
	g.networkError.Set("")
}

func (g *generalSettingsController) SaveNetworkSettings() {
	g.networkFeedback.Set("")
	g.networkError.Set("")
	g.feedbackMsg.Set("")
	g.errorMsg.Set("")

	mode := g.proxyMode.Peek()
	submitURL := g.persistedProxyURL
	if mode == domain.NetworkProxyModeManual {
		submitURL = g.proxyURL.Peek()
	} else {
		// In system/direct mode the manual proxy URL box is disabled: keep any valid draft or
		// fall back to the last persisted valid URL so an unsaved invalid manual draft never
		// blocks saving system/direct mode (domain still strictly validates all persisted URLs).
		if draft := g.proxyURL.Peek(); draft == "" {
			submitURL = ""
		} else if validDraft, err := domain.ValidateManualProxyURL(draft); err == nil {
			submitURL = validDraft
		}
	}

	in := domain.NetworkSettings{
		ProxyMode:      mode,
		ProxyURL:       submitURL,
		AllowTUNFakeIP: g.allowTUNFakeIP.Peek(),
	}
	if _, err := domain.ValidateNetworkSettings(in); err != nil {
		g.networkError.Set(sanitizeUserVisibleSummary(err.Error()))
		return
	}

	saved, err := g.svc.UpdateNetworkSettings(context.Background(), in)
	if err != nil {
		g.networkError.Set("保存网络与代理设置失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	g.persistedProxyURL = saved.ProxyURL
	g.proxyMode.Set(saved.ProxyMode)
	g.proxyURL.Set(saved.ProxyURL)
	g.allowTUNFakeIP.Set(saved.AllowTUNFakeIP)
	g.networkFeedback.Set("已保存网络与代理设置，所有插件连接将立即生效（无需重启应用）。")
}

// RefreshRetentionSettings reloads persisted retention settings from SQLite.
func (g *generalSettingsController) RefreshRetentionSettings() {
	g.retentionFeedback.Set("")
	g.retentionError.Set("")
	loaded, err := g.svc.GetRetentionSettings(context.Background())
	if err != nil {
		g.retentionLoaded.Set(false)
		g.retentionError.Set("读取数据保留策略失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	g.persistedRetention.Set(loaded)
	g.retentionLoaded.Set(true)
	g.retentionEventDaysInput.Set(strconv.Itoa(loaded.EventRetentionDays))
	g.retentionEventMinKeepInput.Set(strconv.Itoa(loaded.EventMinKeepCount))
	g.retentionArchiveEnabled.Set(loaded.EntityArchiveRetentionEnabled)
	g.retentionArchiveDaysInput.Set(strconv.Itoa(loaded.EntityArchiveRetentionDays))
}

func (g *generalSettingsController) hasUnsavedRetentionChanges() bool {
	if !g.retentionLoaded.Get() {
		return false
	}
	p := g.persistedRetention.Get()
	return strings.TrimSpace(g.retentionEventDaysInput.Get()) != strconv.Itoa(p.EventRetentionDays) ||
		strings.TrimSpace(g.retentionEventMinKeepInput.Get()) != strconv.Itoa(p.EventMinKeepCount) ||
		g.retentionArchiveEnabled.Get() != p.EntityArchiveRetentionEnabled ||
		strings.TrimSpace(g.retentionArchiveDaysInput.Get()) != strconv.Itoa(p.EntityArchiveRetentionDays)
}

func (g *generalSettingsController) hasUnsavedRetentionChangesPeek() bool {
	if !g.retentionLoaded.Peek() {
		return false
	}
	p := g.persistedRetention.Peek()
	return strings.TrimSpace(g.retentionEventDaysInput.Peek()) != strconv.Itoa(p.EventRetentionDays) ||
		strings.TrimSpace(g.retentionEventMinKeepInput.Peek()) != strconv.Itoa(p.EventMinKeepCount) ||
		g.retentionArchiveEnabled.Peek() != p.EntityArchiveRetentionEnabled ||
		strings.TrimSpace(g.retentionArchiveDaysInput.Peek()) != strconv.Itoa(p.EntityArchiveRetentionDays)
}

func (g *generalSettingsController) OnRetentionFieldChanged() {
	g.retentionFeedback.Set("")
	g.retentionError.Set("")
}

func (g *generalSettingsController) parseRetentionDraft() (domain.RetentionSettings, error) {
	eventDays, err := strconv.Atoi(strings.TrimSpace(g.retentionEventDaysInput.Peek()))
	if err != nil {
		return domain.RetentionSettings{}, fmt.Errorf("事件日志保留天数必须为 %d–%d 之间的整数", domain.MinEventRetentionDays, domain.MaxEventRetentionDays)
	}
	minKeep, err := strconv.Atoi(strings.TrimSpace(g.retentionEventMinKeepInput.Peek()))
	if err != nil {
		return domain.RetentionSettings{}, fmt.Errorf("事件最少保留条数必须为 %d–%d 之间的整数", domain.MinEventMinKeepCount, domain.MaxEventMinKeepCount)
	}
	archiveDays, err := strconv.Atoi(strings.TrimSpace(g.retentionArchiveDaysInput.Peek()))
	if err != nil {
		return domain.RetentionSettings{}, fmt.Errorf("归档/已忽略保留天数必须为 %d–%d 之间的整数", domain.MinEntityArchiveRetentionDays, domain.MaxEntityArchiveRetentionDays)
	}
	return domain.ValidateRetentionSettings(domain.RetentionSettings{
		EventRetentionDays:            eventDays,
		EventMinKeepCount:             minKeep,
		EntityArchiveRetentionEnabled: g.retentionArchiveEnabled.Peek(),
		EntityArchiveRetentionDays:    archiveDays,
	})
}

func (g *generalSettingsController) SaveRetentionSettings() {
	g.retentionFeedback.Set("")
	g.retentionError.Set("")
	parsed, err := g.parseRetentionDraft()
	if err != nil {
		g.retentionError.Set(sanitizeUserVisibleSummary(err.Error()))
		return
	}
	saved, err := g.svc.UpdateRetentionSettings(context.Background(), parsed)
	if err != nil {
		g.retentionError.Set("保存数据保留策略失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	g.persistedRetention.Set(saved)
	g.retentionLoaded.Set(true)
	g.retentionEventDaysInput.Set(strconv.Itoa(saved.EventRetentionDays))
	g.retentionEventMinKeepInput.Set(strconv.Itoa(saved.EventMinKeepCount))
	g.retentionArchiveEnabled.Set(saved.EntityArchiveRetentionEnabled)
	g.retentionArchiveDaysInput.Set(strconv.Itoa(saved.EntityArchiveRetentionDays))
	g.retentionFeedback.Set("已保存数据保留与清理策略，将应用于后续自动清理与手动立即清理。")
}

func (g *generalSettingsController) RunRetentionNow() {
	if g.retentionRunning.Peek() || g.parent.closed.Load() {
		return
	}
	if !g.retentionLoaded.Peek() {
		g.retentionFeedback.Set("")
		g.retentionError.Set("当前数据保留策略尚未成功读取，请先刷新或保存清理策略后再执行立即清理。")
		return
	}
	if g.hasUnsavedRetentionChangesPeek() {
		g.retentionFeedback.Set("")
		g.retentionError.Set("请先点击「保存清理策略」使修改生效后再执行立即清理")
		return
	}
	g.retentionFeedback.Set("")
	g.retentionError.Set("")
	g.retentionRunning.Set(true)

	g.parent.asyncInFlight.Add(1)
	g.parent.bgWG.Add(1)
	go func() {
		defer g.parent.bgWG.Done()
		ctx, cancel := context.WithTimeout(g.parent.bgCtx, 30*time.Second)
		defer cancel()

		var (
			summary domain.RetentionRunSummary
			err     error
		)
		if g.parent.opts.runRetentionNow != nil {
			summary, err = g.parent.opts.runRetentionNow(ctx)
		} else {
			summary, err = g.svc.RunRetentionNow(ctx)
		}
		if g.parent.closed.Load() {
			g.parent.finishAsyncOp()
			return
		}
		g.parent.uiCtx.Post(func() {
			defer g.parent.finishAsyncOp()
			g.retentionRunning.Set(false)
			if g.parent.closed.Load() {
				return
			}
			if err != nil {
				if summary.EventsDeleted > 0 || summary.EntitiesDeleted > 0 || summary.MessagesDeleted > 0 {
					g.retentionError.Set(fmt.Sprintf(
						"部分清理已完成（已移除 %d 条事件、%d 项归档/忽略事项、%d 条历史快照、%d 条终态交付记录），但后续中断：%s",
						summary.EventsDeleted,
						summary.EntitiesDeleted,
						summary.MessagesDeleted,
						summary.DeliveriesDeleted,
						sanitizeUserVisibleSummary(err.Error()),
					))
					return
				}
				g.retentionError.Set("执行清理失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			if summary.EventsDeleted == 0 && summary.EntitiesDeleted == 0 && summary.MessagesDeleted == 0 {
				g.retentionFeedback.Set("已完成检查：当前没有符合保留策略条件的超期事件或可清理事项。")
				return
			}
			msg := fmt.Sprintf(
				"清理完成：移除 %d 条超期事件、%d 项归档/忽略事项（%d 条历史快照、%d 条终态交付记录）。",
				summary.EventsDeleted,
				summary.EntitiesDeleted,
				summary.MessagesDeleted,
				summary.DeliveriesDeleted,
			)
			if summary.ReachedBatchCap {
				msg += " 本轮已达单次微批上限，可稍后再次执行或等待自动清理继续推进。"
			}
			g.retentionFeedback.Set(msg)
		})
		g.parent.notifyAsyncWake()
	}()
}

func formatNetworkProxyModeSummary(mode domain.NetworkProxyMode) string {
	switch mode {
	case domain.NetworkProxyModeManual:
		return "通过指定代理转发外网请求；本机回环地址始终旁路代理，代理 URL 严禁包含账号密码。"
	case domain.NetworkProxyModeDirect:
		return "不使用任何系统或环境变量代理，所有受控外网请求均直连上游并执行逐 IP SSRF 校验。"
	default:
		return "优先跟随 macOS 系统代理设置（支持例外列表），未启用时自动回落至 HTTPS_PROXY / HTTP_PROXY / ALL_PROXY 环境变量。"
	}
}

func formatNetworkProxyModeBadge(mode domain.NetworkProxyMode) string {
	switch mode {
	case domain.NetworkProxyModeManual:
		return "手动代理"
	case domain.NetworkProxyModeDirect:
		return "直连"
	default:
		return "跟随系统代理"
	}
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
						Style(s.Width(s.Fill), s.Padding(4, 24, 24, 24), s.Gap(14)).
						Children(func() {
							mygoui.Column().Style(s.Width(s.Fill), s.MaxWidth(720), s.Gap(14)).Children(func() {
								// Header
								mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
									mygoui.Text("通用设置").Style(
										s.FontSize(20),
										s.FontWeight(s.Bold),
										s.TextColor(paperSky.TextPrimary),
									)
									mygoui.Text("管理网络与代理策略、登录自启、菜单栏常驻行为、应用数据目录与当前产品版本。").Style(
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

								// Section 4: Network & Proxy
								renderGeneralNetworkProxySection(gc)

								// Section 5: Data Retention & Storage Pruning
								renderGeneralRetentionSection(gc)
							})
						})
				})
		})
}

func renderGeneralNetworkProxySection(gc *generalSettingsController) {
	isManual := func() bool { return gc.proxyMode.Get() == domain.NetworkProxyModeManual }

	mygoui.Column().
		Label("general-network-proxy-section").
		Style(
			s.Width(s.Fill),
			s.Padding(14, 16),
			s.Gap(10),
			s.Radius(paperSky.RadiusSurface),
			s.Background(paperSky.SurfaceCanvas),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(10)).Children(func() {
				mygoui.Column().Style(s.Grow(1), s.Width(0), s.Gap(4)).Children(func() {
					mygoui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
						mygoui.Text("网络与代理").Style(
							s.FontSize(14),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.TextPrimary),
						)
						mygoui.Text(func() string {
							return formatNetworkProxyModeBadge(gc.proxyMode.Get())
						}).
							Label("network-proxy-mode-badge").
							Style(
								s.FontSize(12),
								s.FontWeight(s.Semibold),
								s.Padding(2, 8),
								s.Radius(paperSky.RadiusControl),
								s.TextColor(paperSky.TextAccent),
								s.Background(paperSky.AccentSoft),
							)
					})
					mygoui.Text("配置插件外网代理与 TUN Fake-IP 受控放行；域名白名单、五元组凭据绑定与 TLS 校验始终强制生效。").Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.TextColor(paperSky.TextSecondary),
					)
				})
				mygoui.Button("保存网络设置").
					Label("network-settings-save-btn").
					Style(primaryCompactButtonStyle(), s.NoShrink(true)).
					OnClick(gc.SaveNetworkSettings)
			})

			// Inline validation error / save confirmation banners
			mygoui.Show(func() bool { return strings.TrimSpace(gc.networkError.Get()) != "" }, func() {
				mygoui.Row().
					Label("network-settings-error").
					Style(
						s.Width(s.Fill),
						s.Padding(8, 12),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.DangerBg),
					).
					Children(func() {
						mygoui.Text(func() string { return gc.networkError.Get() }).Style(
							s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.DangerFg),
						)
					})
			})
			mygoui.Show(func() bool { return strings.TrimSpace(gc.networkFeedback.Get()) != "" }, func() {
				mygoui.Row().
					Label("network-settings-feedback").
					Style(
						s.Width(s.Fill),
						s.Padding(8, 12),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.SuccessBg),
					).
					Children(func() {
						mygoui.Text(func() string { return gc.networkFeedback.Get() }).Style(
							s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.SuccessFg),
						)
					})
			})

			// Proxy mode selector
			mygoui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
					mygoui.Text("代理模式").Style(
						s.FontSize(13),
						s.FontWeight(s.Medium),
						s.TextColor(paperSky.TextPrimary),
					)
					modes := []struct {
						mode  domain.NetworkProxyMode
						label string
					}{
						{domain.NetworkProxyModeSystem, "跟随系统代理"},
						{domain.NetworkProxyModeManual, "手动代理"},
						{domain.NetworkProxyModeDirect, "直连"},
					}
					for _, item := range modes {
						m := item.mode
						sel := func() bool { return gc.proxyMode.Get() == m }
						mygoui.Button(item.label).
							Label("network-proxy-mode-"+string(m)).
							Style(
								s.FontSize(12),
								s.Padding(5, 12),
								s.Radius(paperSky.RadiusControl),
								s.Background(paperSky.SurfaceElevated),
								s.TextColor(paperSky.TextSecondary),
								s.BorderWidth(1),
								s.BorderColor(paperSky.BorderDefault),
								s.Cursor(s.CursorPointer),
								s.When(sel,
									s.Background(paperSky.AccentSoft),
									s.TextColor(paperSky.TextAccent),
									s.BorderColor(paperSky.AccentPrimary),
									s.FontWeight(s.Semibold),
								),
							).
							OnClick(func() { gc.SetProxyMode(m) })
					}
				})
				mygoui.Text(func() string {
					return formatNetworkProxyModeSummary(gc.proxyMode.Get())
				}).Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
				)
			})

			// Manual proxy URL input (enabled only in manual mode)
			mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
				mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
					mygoui.Text("手动代理地址").Style(
						s.FontSize(13),
						s.FontWeight(s.Medium),
						s.TextColor(paperSky.TextPrimary),
					)
					mygoui.Show(func() bool { return !isManual() }, func() {
						mygoui.Text("切换为「手动代理」后可编辑").Style(
							s.FontSize(11),
							s.TextColor(paperSky.TextMuted),
						)
					})
				})
				ti := mygoui.TextInput(gc.proxyURL).
					Placeholder("http://127.0.0.1:7890 或 socks5://127.0.0.1:7891").
					OnChange(gc.OnNetworkFieldChanged).
					OnSubmit(gc.SaveNetworkSettings).
					Disabled(func() bool { return !isManual() })
				ti.Label("network-proxy-url-input").Style(
					textFieldStyle(),
					s.Width(s.Fill),
					s.When(func() bool { return !isManual() },
						s.Background(paperSky.SurfaceSubtle),
						s.TextColor(paperSky.TextMuted),
						s.BorderColor(paperSky.BorderSubtle),
					),
				)
				mygoui.Text("支持 http / https / socks5 / socks5h 且须指定端口，禁止空白或内嵌账号密码（user:pass@）。").Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
				)
			})

			// Controlled TUN Fake-IP toggle
			mygoui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
				mygoui.Checkbox(
					gc.allowTUNFakeIP,
					"允许本地 TUN Fake-IP 网段（198.18.0.0/15，仅限白名单 HTTPS 域名）",
				).
					Label("network-allow-tun-fake-ip-checkbox").
					OnChange(gc.OnNetworkFieldChanged).
					Style(s.Width(s.Fill), s.FontSize(13), s.TextColor(paperSky.TextPrimary))
				mygoui.Text("兼容 Clash / Mihomo / Surge 的 TUN Fake-IP 模式；明文 HTTP、原始 IP 及其他内网/回环地址继续严格拦截。").Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(paperSky.TextMuted),
				)
			})
		})
}

func renderGeneralRetentionSection(gc *generalSettingsController) {
	isRunning := func() bool { return gc.retentionRunning.Get() }
	archiveEnabled := func() bool { return gc.retentionArchiveEnabled.Get() }
	runNowDisabled := func() bool {
		return gc.retentionRunning.Get() || !gc.retentionLoaded.Get() || gc.hasUnsavedRetentionChanges()
	}

	mygoui.Column().
		Label("general-retention-section").
		Style(
			s.Width(s.Fill),
			s.Padding(14, 16),
			s.Gap(10),
			s.Radius(paperSky.RadiusSurface),
			s.Background(paperSky.SurfaceCanvas),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(10)).Children(func() {
				mygoui.Column().Style(s.Grow(1), s.Width(0), s.Gap(4)).Children(func() {
					mygoui.Row().Style(s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
						mygoui.Text("数据保留与存储清理").Style(
							s.FontSize(14),
							s.FontWeight(s.Semibold),
							s.TextColor(paperSky.TextPrimary),
						)
						mygoui.Text(func() string {
							if !gc.retentionLoaded.Get() {
								return "策略加载失败"
							}
							if gc.persistedRetention.Get().EntityArchiveRetentionEnabled {
								return "事件 + 归档老化清理已开启"
							}
							return "仅清理超期事件（归档清理关闭）"
						}).
							Label("retention-status-badge").
							Style(
								s.FontSize(12),
								s.FontWeight(s.Semibold),
								s.Padding(2, 8),
								s.Radius(paperSky.RadiusControl),
								s.TextColor(paperSky.TextAccent),
								s.Background(paperSky.AccentSoft),
								s.When(func() bool { return !gc.retentionLoaded.Get() },
									s.TextColor(paperSky.DangerFg),
									s.Background(paperSky.DangerBg),
								),
							)
						mygoui.Show(gc.hasUnsavedRetentionChanges, func() {
							mygoui.Text("有未保存更改").
								Label("retention-unsaved-badge").
								Style(
									s.FontSize(12),
									s.FontWeight(s.Semibold),
									s.Padding(2, 8),
									s.Radius(paperSky.RadiusControl),
									s.TextColor(paperSky.WarningFg),
									s.Background(paperSky.WarningBg),
								)
						})
					})
					mygoui.Text("后台每 24 小时按微批执行受控清理，也可随时手动触发；不会中断正常同步与阅读。").Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.TextColor(paperSky.TextSecondary),
					)
				})

				mygoui.Row().Style(s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
					mygoui.Button(func() string {
						if gc.retentionRunning.Get() {
							return "清理中…"
						}
						return "立即清理"
					}).
						Label("retention-run-now-btn").
						Disabled(runNowDisabled).
						Style(
							secondaryCompactButtonStyle(),
							s.When(runNowDisabled,
								s.Background(paperSky.SurfaceSubtle),
								s.TextColor(paperSky.TextMuted),
								s.BorderColor(paperSky.BorderSubtle),
							),
						).
						OnClick(gc.RunRetentionNow)

					mygoui.Button("保存清理策略").
						Label("retention-save-btn").
						Disabled(isRunning).
						Style(primaryCompactButtonStyle()).
						OnClick(gc.SaveRetentionSettings)
				})
			})

			mygoui.Show(func() bool { return strings.TrimSpace(gc.retentionError.Get()) != "" }, func() {
				mygoui.Row().
					Label("retention-settings-error").
					Style(
						s.Width(s.Fill),
						s.Padding(8, 12),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.DangerBg),
					).
					Children(func() {
						mygoui.Text(func() string { return gc.retentionError.Get() }).Style(
							s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.DangerFg),
						)
					})
			})
			mygoui.Show(func() bool { return strings.TrimSpace(gc.retentionFeedback.Get()) != "" }, func() {
				mygoui.Row().
					Label("retention-settings-feedback").
					Style(
						s.Width(s.Fill),
						s.Padding(8, 12),
						s.Radius(paperSky.RadiusControl),
						s.Background(paperSky.SuccessBg),
					).
					Children(func() {
						mygoui.Text(func() string { return gc.retentionFeedback.Get() }).Style(
							s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.SuccessFg),
						)
					})
			})

			// Event log retention controls
			mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(12)).Children(func() {
				mygoui.Column().Style(s.Grow(1), s.MinWidth(200), s.Gap(4)).Children(func() {
					mygoui.Text("事件日志保留天数（7–365 天）").Style(
						s.FontSize(12),
						s.FontWeight(s.Medium),
						s.TextColor(paperSky.TextPrimary),
					)
					ti := mygoui.TextInput(gc.retentionEventDaysInput).
						Placeholder("30").
						OnChange(gc.OnRetentionFieldChanged).
						OnSubmit(gc.SaveRetentionSettings)
					ti.Label("retention-event-days-input").Style(textFieldStyle(), s.Width(s.Fill))
				})

				mygoui.Column().Style(s.Grow(1), s.MinWidth(200), s.Gap(4)).Children(func() {
					mygoui.Text("事件最少保留条数（500–100000 条）").Style(
						s.FontSize(12),
						s.FontWeight(s.Medium),
						s.TextColor(paperSky.TextPrimary),
					)
					ti := mygoui.TextInput(gc.retentionEventMinKeepInput).
						Placeholder("5000").
						OnChange(gc.OnRetentionFieldChanged).
						OnSubmit(gc.SaveRetentionSettings)
					ti.Label("retention-event-min-keep-input").Style(textFieldStyle(), s.Width(s.Fill))
				})
			})

			// Opt-in archived/dismissed entity pruning controls
			mygoui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				mygoui.Checkbox(
					gc.retentionArchiveEnabled,
					"允许自动清理超期的「已归档 / 已忽略」事项及历史快照（默认关闭）",
				).
					Label("retention-archive-enabled-checkbox").
					OnChange(gc.OnRetentionFieldChanged).
					Style(s.Width(s.Fill), s.FontSize(13), s.TextColor(paperSky.TextPrimary))

				mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(10)).Children(func() {
					mygoui.Text("归档/已忽略保留天数（7–3650 天）").Style(
						s.FontSize(12),
						s.FontWeight(s.Medium),
						s.TextColor(paperSky.TextPrimary),
					)
					ti := mygoui.TextInput(gc.retentionArchiveDaysInput).
						Placeholder("90").
						OnChange(gc.OnRetentionFieldChanged).
						OnSubmit(gc.SaveRetentionSettings).
						Disabled(func() bool { return !archiveEnabled() })
					ti.Label("retention-archive-days-input").Style(
						textFieldStyle(),
						s.Width(120),
						s.When(func() bool { return !archiveEnabled() },
							s.Background(paperSky.SurfaceSubtle),
							s.TextColor(paperSky.TextMuted),
							s.BorderColor(paperSky.BorderSubtle),
						),
					)
					mygoui.Show(func() bool { return !archiveEnabled() }, func() {
						mygoui.Text("勾选上方开关后可编辑").Style(
							s.FontSize(11),
							s.TextColor(paperSky.TextMuted),
						)
					})
				})
			})

			// Honest product boundary explanation
			mygoui.Column().
				Style(
					s.Width(s.Fill),
					s.Padding(8, 10),
					s.Gap(3),
					s.Radius(paperSky.RadiusControl),
					s.Background(paperSky.SurfaceElevated),
					s.BorderWidth(1),
					s.BorderColor(paperSky.BorderSubtle),
				).
				Children(func() {
					mygoui.Text("说明：清理按记录条数移除超期事件与超期归档/已忽略事项及历史快照（不会必然立即缩小磁盘文件体积）；绝不自动删除待分拣、跟进中或存在未决外发交付的事项。").Style(
						s.Width(s.Fill),
						s.FontSize(12),
						s.TextColor(paperSky.TextSecondary),
					)
					mygoui.Text("若上游来源（如无本地跳过基线的全量源）仍持续返回已清理旧条目，后续同步可能重新发现该事项。").Style(
						s.Width(s.Fill),
						s.FontSize(11),
						s.TextColor(paperSky.TextMuted),
					)
				})
		})
}
