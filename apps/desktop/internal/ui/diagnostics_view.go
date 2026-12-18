package ui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

type diagnosticRunEntry struct {
	Key          string
	InstanceID   string
	PluginName   string
	Kind         domain.PluginKind
	Timestamp    time.Time
	HookLabel    string
	DurationMS   int64
	Success      bool
	Summary      string
	ErrorSummary string
}

type diagnosticsSnapshot struct {
	ProductVersion string
	SchemaVersion  int
	StartupSummary string
	ActiveSources  int
	TotalSources   int
	ActiveTargets  int
	TotalTargets   int
	MCPStatus      mcpserver.Status
	EventBusSubs   int
	Runs           []diagnosticRunEntry
	RedactedLogs   []diagnosticLogEntry
	RefreshedAt    string
	ErrMsg         string
	Generation     int
}

type diagnosticLogEntry struct {
	Key        string
	PluginName string
	Kind       domain.PluginKind
	Timestamp  time.Time
	Level      string
	Message    string
}

type diagnosticsController struct {
	svc    *application.AppService
	parent *inboxController

	closed       atomic.Bool
	reloadQueued atomic.Bool
	gen          int

	snapshot *mygoui.Signal[diagnosticsSnapshot]
}

func newDiagnosticsController(svc *application.AppService, parent *inboxController) *diagnosticsController {
	return &diagnosticsController{
		svc:    svc,
		parent: parent,
	}
}

func (d *diagnosticsController) init() {
	d.snapshot = mygoui.NewSignalFunc(d.collectSnapshot(), func(a, b diagnosticsSnapshot) bool {
		return a.Generation == b.Generation
	})

	triggerRefresh := func() {
		if d.closed.Load() {
			return
		}
		if d.reloadQueued.CompareAndSwap(false, true) {
			d.parent.uiCtx.Post(func() {
				d.reloadQueued.Store(false)
				if d.closed.Load() {
					return
				}
				// P2-15: Skip SQLite/diagnostics rebuild while Diagnostics section is hidden;
				// NavigateToSection(SectionDiagnostics) triggers Refresh() on demand.
				if d.parent.activeSection.Peek() != SectionDiagnostics {
					return
				}
				d.Refresh()
			})
		}
	}

	unsubPlugin := d.svc.OnPluginStateChange(triggerRefresh)
	unsubMCP := d.svc.OnMCPStatusChange(func(_ mcpserver.Status) { triggerRefresh() })
	mygoui.OnCleanup(func() {
		d.closed.Store(true)
		unsubPlugin()
		unsubMCP()
	})
}

func (d *diagnosticsController) Refresh() {
	d.snapshot.Set(d.collectSnapshot())
}

func (d *diagnosticsController) collectSnapshot() diagnosticsSnapshot {
	d.gen++
	snap := diagnosticsSnapshot{
		ProductVersion: d.svc.BuildInfo().ProductVersion,
		SchemaVersion:  d.svc.SchemaVersion(),
		StartupSummary: d.parent.opts.Startup.Snapshot().FormatSummary(),
		MCPStatus:      d.svc.MCPStatus(),
		EventBusSubs:   d.svc.EventBus().SubscriptionCount(),
		RefreshedAt:    formatCompactTimestamp(domain.FormatUTC(time.Now().UTC())),
		Generation:     d.gen,
	}

	instances, err := d.svc.ListPlugins(context.Background(), nil)
	if err != nil {
		snap.ErrMsg = "读取插件运行诊断失败：" + sanitizeUserVisibleSummary(err.Error())
		return snap
	}

	var runs []diagnosticRunEntry
	var logs []diagnosticLogEntry

	for _, inst := range instances {
		switch inst.Kind {
		case domain.PluginKindSource:
			snap.TotalSources++
			if inst.Enabled && !inst.Paused && inst.Status != domain.PluginStatusReapprovalRequired {
				snap.ActiveSources++
			}
		case domain.PluginKindTarget:
			snap.TotalTargets++
			if inst.Enabled && !inst.Paused && inst.Status != domain.PluginStatusReapprovalRequired {
				snap.ActiveTargets++
			}
		}

		diag := d.svc.GetPluginDiagnostics(inst.InstanceID)
		for idx, rec := range diag.Runs {
			runs = append(runs, diagnosticRunEntry{
				Key:          fmt.Sprintf("%s-run-%d-%d", inst.InstanceID, rec.Timestamp.UnixNano(), idx),
				InstanceID:   inst.InstanceID,
				PluginName:   inst.DisplayName,
				Kind:         inst.Kind,
				Timestamp:    rec.Timestamp,
				HookLabel:    formatDiagnosticHookLabel(rec.Hook),
				DurationMS:   rec.Duration.Milliseconds(),
				Success:      rec.Success,
				Summary:      formatDiagnosticRunSummary(rec),
				ErrorSummary: sanitizeUserVisibleSummary(rec.ErrorSummary),
			})
		}

		for idx, entry := range diag.Logs {
			logs = append(logs, diagnosticLogEntry{
				Key:        fmt.Sprintf("%s-log-%d-%d", inst.InstanceID, entry.Timestamp.UnixNano(), idx),
				PluginName: inst.DisplayName,
				Kind:       inst.Kind,
				Timestamp:  entry.Timestamp,
				Level:      strings.ToLower(strings.TrimSpace(entry.Level)),
				Message:    sanitizeUserVisibleSummary(entry.Message),
			})
		}
	}

	sort.Slice(runs, func(i, j int) bool {
		return runs[i].Timestamp.After(runs[j].Timestamp)
	})
	if len(runs) > 64 {
		runs = runs[:64]
	}

	sort.Slice(logs, func(i, j int) bool {
		return logs[i].Timestamp.After(logs[j].Timestamp)
	})
	if len(logs) > 32 {
		logs = logs[:32]
	}

	snap.Runs = runs
	snap.RedactedLogs = logs
	return snap
}

func formatDiagnosticHookLabel(hook string) string {
	switch hook {
	case "sync":
		return "来源同步"
	case "deliver":
		return "目标投递"
	case "testConnection":
		return "连接测试"
	case "verifyApproval":
		return "授权校验"
	default:
		if hook == "" {
			return "执行"
		}
		return sanitizeUserVisibleSummary(hook)
	}
}

func formatDiagnosticRunSummary(rec scheduler.RunRecord) string {
	if !rec.Success {
		if rec.ErrorSummary != "" {
			return sanitizeUserVisibleSummary(rec.ErrorSummary)
		}
		return "执行失败（已脱敏）"
	}
	switch rec.Hook {
	case "sync":
		return fmt.Sprintf("新增 %d 条，去重 %d 条", rec.Committed, rec.Deduplicated)
	case "deliver":
		if rec.Outcome != "" {
			return "投递结果：" + formatDiagnosticOutcome(rec.Outcome)
		}
		return "投递完成"
	case "testConnection":
		return "连通性验证通过"
	default:
		return "执行成功"
	}
}

func formatDiagnosticOutcome(outcome string) string {
	switch outcome {
	case "delivered":
		return "已送达"
	case "failed":
		return "已失败"
	case "unknown":
		return "结果未知"
	case "abandon":
		return "暂缓重试"
	default:
		return sanitizeUserVisibleSummary(outcome)
	}
}

func renderDiagnosticsWorkspace(ctrl *inboxController) {
	dc := ctrl.diagnostics
	if dc == nil {
		return
	}

	mygoui.Column().
		Label("diagnostics-workspace").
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
				Label("diagnostics-scroll").
				Style(s.Grow(1), s.Height(0), s.Width(s.Fill)).
				Children(func() {
					mygoui.Column().
						Style(s.Width(s.Fill), s.Padding(4, 24, 32, 24), s.Gap(20)).
						Children(func() {
							mygoui.Column().Style(s.Width(s.Fill), s.MaxWidth(760), s.Gap(20)).Children(func() {
								// Header + Manual Refresh
								mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(10)).Children(func() {
									mygoui.Column().Style(s.Grow(1), s.Width(0), s.Gap(4)).Children(func() {
										mygoui.Text("运行诊断").Style(
											s.FontSize(20),
											s.FontWeight(s.Bold),
											s.TextColor(paperSky.TextPrimary),
										)
										mygoui.Text("查看核心运行健康摘要与有界环形缓冲中的脱敏插件执行记录。所有诊断数据绝不含明文凭据。").Style(
											s.Width(s.Fill),
											s.FontSize(13),
											s.TextColor(paperSky.TextSecondary),
										)
									})
									mygoui.Button("刷新诊断").
										Label("diagnostics-refresh-btn").
										Style(secondaryCompactButtonStyle()).
										OnClick(dc.Refresh)
								})

								mygoui.DynamicOn(
									func() int { return dc.snapshot.Get().Generation },
									func(_ int) {
										snap := dc.snapshot.Peek()
										renderDiagnosticsSnapshotBody(snap)
									},
								)
							})
						})
				})
		})
}

func renderDiagnosticsSnapshotBody(snap diagnosticsSnapshot) {
	if snap.ErrMsg != "" {
		mygoui.Row().
			Style(
				s.Width(s.Fill),
				s.Padding(10, 12),
				s.Radius(paperSky.RadiusControl),
				s.Background(paperSky.DangerBg),
			).
			Children(func() {
				mygoui.Text(snap.ErrMsg).Style(
					s.Grow(1), s.Width(0), s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(paperSky.DangerFg),
				)
			})
	}

	// 1. Core Health Summary Grid (clean flat tinted tiles, no nested borders)
	mcpText := "已关闭"
	if snap.MCPStatus.Enabled {
		mcpText = fmt.Sprintf("监听中（%d 会话 · %d 订阅）", snap.MCPStatus.ActiveSessions, snap.MCPStatus.ActiveSubscriptions)
	}
	mygoui.Column().
		Label("diagnostics-health-summary").
		Style(
			s.Width(s.Fill),
			s.Padding(16),
			s.Gap(12),
			s.Radius(paperSky.RadiusSurface),
			s.Background(paperSky.SurfaceCanvas),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				mygoui.Text("核心运行健康摘要").Style(
					s.FontSize(14),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
				)
				mygoui.Spacer()
				mygoui.Text("刷新于 "+snap.RefreshedAt).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
				)
			})

			mygoui.Row().Style(s.Width(s.Fill), s.Wrap(true), s.Gap(12)).Children(func() {
				renderDiagMetricTile("产品版本", "v"+snap.ProductVersion)
				renderDiagMetricTile("数据库结构版本", fmt.Sprintf("v%d", snap.SchemaVersion))
				renderDiagMetricTile("活跃来源实例", fmt.Sprintf("%d / %d", snap.ActiveSources, snap.TotalSources))
				renderDiagMetricTile("活跃目标实例", fmt.Sprintf("%d / %d", snap.ActiveTargets, snap.TotalTargets))
				renderDiagMetricTile("外部 MCP 状态", mcpText)
				renderDiagMetricTile("事件总线订阅", fmt.Sprintf("运行中（%d 个监听器）", snap.EventBusSubs))
				if snap.StartupSummary != "" {
					renderDiagMetricTile("启动里程碑", snap.StartupSummary)
				}
			})
		})

	// 2. Bounded Ring Buffer Recent Plugin Execution Records
	mygoui.Column().
		Label("diagnostics-runs-section").
		Style(s.Width(s.Fill), s.Gap(10)).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				mygoui.Text("最近插件执行记录").Style(
					s.FontSize(15),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
				)
				mygoui.Text("有界环形缓冲 · 已脱敏").Style(
					s.FontSize(12),
					s.TextColor(paperSky.AgentFg),
					s.Background(paperSky.AgentBg),
					s.Padding(2, 8),
					s.Radius(paperSky.RadiusControl),
				)
			})

			if len(snap.Runs) == 0 {
				mygoui.Column().
					Style(
						s.Width(s.Fill),
						s.Padding(20),
						s.Align(s.Center),
						s.Radius(paperSky.RadiusSurface),
						s.Background(paperSky.SurfaceCanvas),
					).
					Children(func() {
						mygoui.Text("暂无插件执行记录。触发同步、连接测试或目标投递后，脱敏执行摘要将显示在此处。").Style(
							s.FontSize(13),
							s.TextColor(paperSky.TextMuted),
							s.TextAlign(s.Center),
						)
					})
			} else {
				mygoui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
					for _, run := range snap.Runs {
						renderDiagnosticRunRow(run)
					}
				})
			}
		})

	// 3. Recent Redacted Plugin Logs (when available)
	if len(snap.RedactedLogs) > 0 {
		mygoui.Column().
			Label("diagnostics-logs-section").
			Style(s.Width(s.Fill), s.Gap(8)).
			Children(func() {
				mygoui.Text("最近插件脱敏日志").Style(
					s.FontSize(15),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
				)
				mygoui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
					for _, lg := range snap.RedactedLogs {
						renderDiagnosticLogRow(lg)
					}
				})
			})
	}
}

func renderDiagMetricTile(label, value string) {
	mygoui.Column().
		Style(
			s.MinWidth(176),
			s.Grow(1),
			s.Padding(10, 12),
			s.Gap(4),
			s.Radius(paperSky.RadiusControl),
			s.Background(paperSky.SurfaceElevated),
		).
		Children(func() {
			mygoui.Text(label).Style(
				s.FontSize(12),
				s.TextColor(paperSky.TextMuted),
			)
			mygoui.Text(value).Style(
				s.FontSize(13),
				s.FontWeight(s.Semibold),
				s.FontFeatures("tnum"),
				s.TextColor(paperSky.TextPrimary),
			)
		})
}

func renderDiagnosticRunRow(run diagnosticRunEntry) {
	statusText := "成功"
	statusFg, statusBg := paperSky.SuccessFg, paperSky.SuccessBg
	if !run.Success {
		statusText = "失败"
		statusFg, statusBg = paperSky.DangerFg, paperSky.DangerBg
	}
	mygoui.Column().
		Style(
			s.Width(s.Fill),
			s.Padding(10, 12),
			s.Gap(6),
			s.Radius(paperSky.RadiusSurface),
			s.Background(paperSky.SurfaceCanvas),
		).
		Children(func() {
			mygoui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Wrap(true), s.Gap(8)).Children(func() {
				mygoui.Text(run.PluginName).Style(
					s.FontSize(13),
					s.FontWeight(s.Semibold),
					s.TextColor(paperSky.TextPrimary),
				)
				renderPluginRoleBadge(run.Kind)
				mygoui.Text(run.HookLabel).Style(
					s.FontSize(12),
					s.TextColor(paperSky.TextSecondary),
				)
				mygoui.Text(statusText).Style(
					s.FontSize(12),
					s.FontWeight(s.Semibold),
					s.TextColor(statusFg),
					s.Background(statusBg),
					s.Padding(1, 8),
					s.Radius(4),
				)
				mygoui.Spacer()
				mygoui.Text(fmt.Sprintf("%d ms", run.DurationMS)).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
				)
				mygoui.Text(formatCompactTimestamp(domain.FormatUTC(run.Timestamp))).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					s.TextColor(paperSky.TextMuted),
				)
			})
			if run.Summary != "" {
				summaryColor := paperSky.TextSecondary
				if !run.Success {
					summaryColor = paperSky.DangerFg
				}
				mygoui.Text(run.Summary).Style(
					s.Width(s.Fill),
					s.FontSize(12),
					s.TextColor(summaryColor),
				)
			}
		})
}

func renderDiagnosticLogRow(lg diagnosticLogEntry) {
	levelFg, levelBg := paperSky.AgentFg, paperSky.AgentBg
	switch lg.Level {
	case "warn":
		levelFg, levelBg = paperSky.WarningFg, paperSky.WarningBg
	case "error":
		levelFg, levelBg = paperSky.DangerFg, paperSky.DangerBg
	}
	mygoui.Row().
		Style(
			s.Width(s.Fill),
			s.Align(s.Start),
			s.Padding(8, 12),
			s.Gap(8),
			s.Radius(paperSky.RadiusControl),
			s.Background(paperSky.SurfaceCanvas),
		).
		Children(func() {
			mygoui.Text(strings.ToUpper(lg.Level)).Style(
				s.FontSize(12),
				s.FontWeight(s.Semibold),
				s.TextColor(levelFg),
				s.Background(levelBg),
				s.Padding(1, 6),
				s.Radius(4),
				s.NoShrink(true),
			)
			mygoui.Text(lg.PluginName).Style(
				s.FontSize(12),
				s.FontWeight(s.Medium),
				s.TextColor(paperSky.TextPrimary),
				s.NoShrink(true),
			)
			mygoui.Text(lg.Message).Style(
				s.Grow(1),
				s.Width(0),
				s.FontSize(12),
				s.TextColor(paperSky.TextSecondary),
			)
			mygoui.Text(formatCompactTimestamp(domain.FormatUTC(lg.Timestamp))).Style(
				s.FontSize(12),
				s.FontFeatures("tnum"),
				s.TextColor(paperSky.TextMuted),
				s.NoShrink(true),
			)
		})
}
