package ui

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/egoist/mygo"
)

// TrayRuntimeHealth summarizes the aggregate plugin runtime health shown in the macOS menu bar.
type TrayRuntimeHealth string

const (
	TrayHealthNormal             TrayRuntimeHealth = "normal"
	TrayHealthSyncing            TrayRuntimeHealth = "syncing"
	TrayHealthError              TrayRuntimeHealth = "error"
	TrayHealthReapprovalRequired TrayRuntimeHealth = "reapproval_required"
)

// TraySourceEntry captures one installed Source plugin instance for the menu bar submenu.
type TraySourceEntry struct {
	InstanceID     string
	DisplayName    string
	Enabled        bool
	Paused         bool
	Status         domain.PluginInstanceStatus
	LastRunAt      *string
	SummaryLabel   string
	CanTogglePause bool
	CanSyncNow     bool
}

// TraySnapshot is the complete, immutable point-in-time menu bar state derived from AppService.
type TraySnapshot struct {
	Health                 TrayRuntimeHealth
	HealthLabel            string
	MCPStatus              mcpserver.Status
	MCPLabel               string
	ToolTip                string
	EnabledRunnableSources int
	Sources                []TraySourceEntry
}

// TrayActionCallbacks defines all interactive menu bar item handlers.
type TrayActionCallbacks struct {
	OpenInbox          func()
	OpenSettings       func()
	SyncAllSources     func()
	ToggleSourcePaused func(instanceID string, paused bool)
	SyncSourceNow      func(instanceID string)
	Quit               func()
}

// FormatTrayRuntimeHealth formats the aggregate runtime status line for the menu bar.
func FormatTrayRuntimeHealth(health TrayRuntimeHealth) string {
	switch health {
	case TrayHealthReapprovalRequired:
		return "运行状态：待重新授权"
	case TrayHealthError:
		return "运行状态：存在异常"
	case TrayHealthSyncing:
		return "运行状态：同步中"
	default:
		return "运行状态：正常"
	}
}

// FormatTrayToolTipWithHealth formats the tray tooltip combining runtime health and MCP status
// without ever exposing credentials.
func FormatTrayToolTipWithHealth(health TrayRuntimeHealth, mcpStatus mcpserver.Status) string {
	base := FormatTrayToolTip(mcpStatus)
	switch health {
	case TrayHealthReapprovalRequired:
		return base + " · 待重新授权"
	case TrayHealthError:
		return base + " · 存在异常"
	case TrayHealthSyncing:
		return base + " · 同步中"
	default:
		return base
	}
}

func formatTraySourceSummary(inst domain.PluginInstance) string {
	switch inst.Status {
	case domain.PluginStatusReapprovalRequired:
		return "待重新授权"
	case domain.PluginStatusRunning:
		return "同步中"
	case domain.PluginStatusError:
		return "存在异常"
	case domain.PluginStatusDisabled:
		return "已禁用"
	case domain.PluginStatusPaused:
		return "已暂停"
	default:
		if !inst.Enabled {
			return "已禁用"
		}
		if inst.Paused {
			return "已暂停"
		}
		if inst.LastRunAt != nil && *inst.LastRunAt != "" {
			return "最近同步 " + formatCompactTimestamp(*inst.LastRunAt)
		}
		return "尚未同步"
	}
}

// BuildTraySnapshot queries AppService for current plugin and MCP state to construct a
// credential-free TraySnapshot.
func BuildTraySnapshot(svc *application.AppService) TraySnapshot {
	mcpStatus := svc.MCPStatus()
	health := TrayHealthNormal
	var sources []TraySourceEntry
	enabledRunnable := 0

	if allPlugins, err := svc.ListPlugins(context.Background(), nil); err == nil {
		for _, inst := range allPlugins {
			switch inst.Status {
			case domain.PluginStatusReapprovalRequired:
				health = TrayHealthReapprovalRequired
			case domain.PluginStatusError:
				if health != TrayHealthReapprovalRequired {
					health = TrayHealthError
				}
			case domain.PluginStatusRunning:
				if health == TrayHealthNormal {
					health = TrayHealthSyncing
				}
			}

			if inst.Kind == domain.PluginKindSource {
				canSync := inst.Enabled && !inst.Paused && inst.Status != domain.PluginStatusReapprovalRequired
				if canSync {
					enabledRunnable++
				}
				canPause := inst.Enabled && inst.Status != domain.PluginStatusReapprovalRequired
				sources = append(sources, TraySourceEntry{
					InstanceID:     inst.InstanceID,
					DisplayName:    inst.DisplayName,
					Enabled:        inst.Enabled,
					Paused:         inst.Paused,
					Status:         inst.Status,
					LastRunAt:      cloneStringPtr(inst.LastRunAt),
					SummaryLabel:   formatTraySourceSummary(inst),
					CanTogglePause: canPause,
					CanSyncNow:     canSync,
				})
			}
		}
	}

	return TraySnapshot{
		Health:                 health,
		HealthLabel:            FormatTrayRuntimeHealth(health),
		MCPStatus:              mcpStatus,
		MCPLabel:               FormatTrayMCPStatus(mcpStatus),
		ToolTip:                FormatTrayToolTipWithHealth(health, mcpStatus),
		EnabledRunnableSources: enabledRunnable,
		Sources:                sources,
	}
}

// BuildTrayMenuItems translates a TraySnapshot into the docs/specs/desktop.md §6.2 macOS menu bar tree.
func BuildTrayMenuItems(snap TraySnapshot, cb TrayActionCallbacks) []*mygo.MenuItem {
	items := []*mygo.MenuItem{
		{
			ID:       "runtime-status",
			Label:    snap.HealthLabel,
			Disabled: true,
		},
		{
			ID:       "mcp-status",
			Label:    snap.MCPLabel,
			Disabled: true,
		},
		mygo.Separator(),
		{
			ID:    "open-inbox",
			Label: "打开 PostPerch 收件箱",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if cb.OpenInbox != nil {
					cb.OpenInbox()
				}
			},
		},
		{
			ID:       "sync-all-sources",
			Label:    "立即同步全部已启用来源",
			Disabled: snap.EnabledRunnableSources == 0,
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if cb.SyncAllSources != nil {
					cb.SyncAllSources()
				}
			},
		},
		mygo.Separator(),
	}

	if len(snap.Sources) == 0 {
		items = append(items, &mygo.MenuItem{
			ID:       "sources-empty",
			Label:    "来源插件：尚未安装",
			Disabled: true,
		})
	} else {
		for _, src := range snap.Sources {
			entry := src
			pauseLabel := "暂停同步"
			nextPaused := true
			if entry.Paused {
				pauseLabel = "恢复同步"
				nextPaused = false
			}
			items = append(items, &mygo.MenuItem{
				ID:    "source-" + entry.InstanceID,
				Label: fmt.Sprintf("%s · %s", entry.DisplayName, entry.SummaryLabel),
				Submenu: []*mygo.MenuItem{
					{
						ID:       "source-summary-" + entry.InstanceID,
						Label:    "状态：" + entry.SummaryLabel,
						Disabled: true,
					},
					mygo.Separator(),
					{
						ID:       "source-pause-" + entry.InstanceID,
						Label:    pauseLabel,
						Disabled: !entry.CanTogglePause,
						Click: func(*mygo.MenuItem, *mygo.Window) {
							if cb.ToggleSourcePaused != nil {
								cb.ToggleSourcePaused(entry.InstanceID, nextPaused)
							}
						},
					},
					{
						ID:       "source-sync-" + entry.InstanceID,
						Label:    "立即同步此来源",
						Disabled: !entry.CanSyncNow,
						Click: func(*mygo.MenuItem, *mygo.Window) {
							if cb.SyncSourceNow != nil {
								cb.SyncSourceNow(entry.InstanceID)
							}
						},
					},
				},
			})
		}
	}

	items = append(items,
		mygo.Separator(),
		&mygo.MenuItem{
			ID:    "open-settings",
			Label: "设置",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if cb.OpenSettings != nil {
					cb.OpenSettings()
				}
			},
		},
		&mygo.MenuItem{
			ID:    "quit-app",
			Label: "退出 PostPerch",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if cb.Quit != nil {
					cb.Quit()
				}
			},
		},
	)

	return items
}

// TrayController observes core EventBus, plugin manager state, and external MCP state,
// rebuilding the menu bar snapshot and menu items reactively with deterministic cleanup.
type TrayController struct {
	svc      *application.AppService
	cb       TrayActionCallbacks
	onUpdate func(TraySnapshot, []*mygo.MenuItem)

	closed atomic.Bool

	mu       sync.Mutex
	snapshot TraySnapshot
	items    []*mygo.MenuItem
	unsubs   []func()
}

// NewTrayController creates a reactive TrayController subscribed to plugin, MCP, and inbox events.
func NewTrayController(
	svc *application.AppService,
	cb TrayActionCallbacks,
	onUpdate func(TraySnapshot, []*mygo.MenuItem),
) *TrayController {
	tc := &TrayController{
		svc:      svc,
		cb:       cb,
		onUpdate: onUpdate,
	}

	snap := BuildTraySnapshot(svc)
	items := BuildTrayMenuItems(snap, cb)
	tc.snapshot = snap
	tc.items = items

	tc.unsubs = append(tc.unsubs,
		svc.OnMCPStatusChange(func(_ mcpserver.Status) { tc.Refresh() }),
		svc.OnPluginStateChange(func() { tc.Refresh() }),
		svc.EventBus().Subscribe(domain.ResourceURIInbox, func(_ string) { tc.Refresh() }),
	)
	return tc
}

// Snapshot returns the most recently computed TraySnapshot and menu items.
func (t *TrayController) Snapshot() (TraySnapshot, []*mygo.MenuItem) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshot, t.items
}

// Refresh recomputes the TraySnapshot from AppService and notifies onUpdate unless closed.
func (t *TrayController) Refresh() {
	if t == nil || t.closed.Load() {
		return
	}
	snap := BuildTraySnapshot(t.svc)
	items := BuildTrayMenuItems(snap, t.cb)

	t.mu.Lock()
	if t.closed.Load() {
		t.mu.Unlock()
		return
	}
	t.snapshot = snap
	t.items = items
	fn := t.onUpdate
	t.mu.Unlock()

	if fn != nil {
		fn(snap, items)
	}
}

// Close unsubscribes all MCP, plugin, and EventBus listeners with zero residual handles.
func (t *TrayController) Close() {
	if t == nil {
		return
	}
	if !t.closed.CompareAndSwap(false, true) {
		return
	}
	t.mu.Lock()
	unsubs := t.unsubs
	t.unsubs = nil
	t.mu.Unlock()
	for _, fn := range unsubs {
		if fn != nil {
			fn()
		}
	}
}
