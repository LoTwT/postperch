package ui

import (
	"strings"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

type threePaneWidths struct {
	Nav    float32
	List   float32
	Detail float32
}

// computeThreePaneWidths enforces self-controlled minimum widths for the three-pane inbox
// layout (docs/specs/desktop.md §6.2):
//   - At 900px narrow window: nav=216, list=312, two 1px dividers=2, detail=370 (>= 350)
//   - At 1280px default window: nav=224, list=352, two 1px dividers=2, detail=702
//   - Guarantees zero horizontal overflow, zero overlap, and zero pane collapse.
func computeThreePaneWidths(windowWidth float32) threePaneWidths {
	const (
		minNav    float32 = 216
		maxNav    float32 = 224
		minList   float32 = 312
		maxList   float32 = 352
		dividers  float32 = 2
		minDetail float32 = 350
	)
	if windowWidth <= 0 {
		windowWidth = defaultWindowWidth
	}

	// Smoothly scale nav [216..224] and list [312..352] between 900px and 1160px.
	t := (windowWidth - 900) / (1160 - 900)
	if t < 0 {
		t = 0
	}
	if t > 1 {
		t = 1
	}
	nav := roundTo4(minNav + (maxNav-minNav)*t)
	list := roundTo4(minList + (maxList-minList)*t)
	detail := windowWidth - nav - list - dividers

	// Safety clamp if a caller constructs a sub-900px viewport in a test.
	if detail < minDetail {
		deficit := minDetail - detail
		listRoom := list - 260
		if listRoom > 0 {
			take := deficit
			if take > listRoom {
				take = listRoom
			}
			list -= take
			deficit -= take
		}
		if deficit > 0 {
			navRoom := nav - 192
			if navRoom > 0 {
				take := deficit
				if take > navRoom {
					take = navRoom
				}
				nav -= take
			}
		}
		detail = windowWidth - nav - list - dividers
		if detail < 0 {
			detail = 0
		}
	}

	return threePaneWidths{
		Nav:    nav,
		List:   list,
		Detail: detail,
	}
}

func roundTo4(v float32) float32 {
	return float32(int((v+2)/4) * 4)
}

func titleBarBandHeight(uiCtx *mygoui.Context) float32 {
	tb := uiCtx.TitleBar().Get()
	h := tb.Height
	if tb.Bottom > h {
		h = tb.Bottom
	}
	if h < 36 {
		return 36
	}
	return h
}

// NewMainView builds the Paper · Sky PostPerch Desktop native main view wired directly
// to AppService's SQLite entity inbox store, plugin registry, and post-commit ResourceEventBus.
func NewMainView(svc *application.AppService) func() {
	return NewMainViewWithOptions(svc, MainViewOptions{})
}

// NewMainViewWithOptions builds the Desktop main view with customizable options
// (injectable external URL opener, pagination size, and section slots).
func NewMainViewWithOptions(svc *application.AppService, opts MainViewOptions) func() {
	return func() {
		uiCtx := mygoui.Current()
		uiCtx.SetTheme(NewPaperSkyTheme())

		ctrl := newInboxController(svc, uiCtx, opts)
		ctrl.init()

		registerGlobalShortcuts(uiCtx, ctrl)

		mygoui.Row().
			Label("desktop-shell").
			Style(
				s.Width(s.Fill),
				s.Height(s.Fill),
				s.Background(paperSky.SurfaceCanvas),
				s.Overflow(s.Clip),
			).
			Children(func() {
				// Pane 1: Left Navigation Rail (SurfacePanel #f3f2f1)
				renderSidebar(ctrl)

				// 1px vertical subtle divider
				renderSubtleVerticalRule()

				// Right workspace: Inbox (Middle Entity List + Observation Timeline Detail) or Settings
				mygoui.DynamicOn(
					func() ShellSection { return ctrl.activeSection.Get() },
					func(sec ShellSection) {
						switch sec {
						case SectionInbox:
							renderInboxWorkspace(ctrl)
						case SectionDeliveries:
							if ctrl.opts.DeliveriesView != nil {
								ctrl.opts.DeliveriesView(ctrl.shellContext())
							} else {
								renderDeliveriesWorkspace(ctrl)
							}
						case SectionPlugins:
							if ctrl.opts.PluginsView != nil {
								ctrl.opts.PluginsView(ctrl.shellContext())
							} else {
								renderPluginsWorkspace(ctrl)
							}
						case SectionMCP:
							if ctrl.opts.MCPSettingsView != nil {
								ctrl.opts.MCPSettingsView(ctrl.shellContext())
							} else {
								renderMCPSettingsWorkspace(ctrl)
							}
						case SectionGeneral:
							if ctrl.opts.GeneralSettingsView != nil {
								ctrl.opts.GeneralSettingsView(ctrl.shellContext())
							} else {
								renderGeneralSettingsWorkspace(ctrl)
							}
						case SectionDiagnostics:
							if ctrl.opts.DiagnosticsView != nil {
								ctrl.opts.DiagnosticsView(ctrl.shellContext())
							} else {
								renderDiagnosticsWorkspace(ctrl)
							}
						default:
							renderInboxWorkspace(ctrl)
						}
					},
				)
			})

		// Atomic CAS triage_conflict comparison modal
		renderTriageConflictDialog(ctrl)

		// Terminal unknown delivery secondary checkbox confirmation modal
		renderUnknownResendDialog(ctrl)

		// Static Manifest Permission Review (with source restore choice), Plugin Uninstall, MCP Token Rotation
		renderPluginReviewDialog(ctrl)
		renderPluginUninstallDialog(ctrl)
		renderMCPRotateTokenDialog(ctrl)
	}
}

func newMainViewWithHooks(svc *application.AppService, afterSubscribe, afterInitialLoad func()) func() {
	return NewMainViewWithOptions(svc, MainViewOptions{
		afterSubscribe:   afterSubscribe,
		afterInitialLoad: afterInitialLoad,
	})
}

// registerGlobalShortcuts installs single-key and navigation shortcuts strictly guarded
// by FocusTakesText() (F2) so text inputs and Chinese IME composition are never intercepted.
func registerGlobalShortcuts(uiCtx *mygoui.Context, ctrl *inboxController) {
	canFire := func() bool {
		if uiCtx.FocusTakesText() {
			return false
		}
		if ctrl.conflictOpen.Peek() {
			return false
		}
		if ctrl.deliveries != nil && ctrl.deliveries.unknownConfirmOpen.Peek() {
			return false
		}
		if ctrl.plugins != nil && (ctrl.plugins.reviewOpen.Peek() || ctrl.plugins.uninstallOpen.Peek()) {
			return false
		}
		if ctrl.mcpSettings != nil && ctrl.mcpSettings.rotateConfirmOpen.Peek() {
			return false
		}
		return ctrl.activeSection.Peek() == SectionInbox
	}

	mygoui.Shortcut(0, mygoui.KeyJ, func() {
		if canFire() {
			ctrl.SelectAdjacentEntity(1)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyDown, func() {
		if canFire() {
			ctrl.SelectAdjacentEntity(1)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyK, func() {
		if canFire() {
			ctrl.SelectAdjacentEntity(-1)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyUp, func() {
		if canFire() {
			ctrl.SelectAdjacentEntity(-1)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyM, func() {
		if canFire() {
			ctrl.ToggleSelectedRead()
		}
	})
	mygoui.Shortcut(0, mygoui.KeyE, func() {
		if canFire() {
			ctrl.FocusTriageEditor()
		}
	})
	mygoui.Shortcut(0, mygoui.Key1, func() {
		if canFire() {
			ctrl.QuickTriage(domain.TriageStatusTriaged)
		}
	})
	mygoui.Shortcut(0, mygoui.Key2, func() {
		if canFire() {
			ctrl.QuickTriage(domain.TriageStatusArchived)
		}
	})
	mygoui.Shortcut(0, mygoui.Key3, func() {
		if canFire() {
			ctrl.QuickTriage(domain.TriageStatusDismissed)
		}
	})
	mygoui.Shortcut(0, mygoui.Key0, func() {
		if canFire() {
			ctrl.QuickTriage(domain.TriageStatusUntriaged)
		}
	})
	mygoui.Shortcut(0, mygoui.KeyEscape, func() {
		if uiCtx.FocusTakesText() || ctrl.conflictOpen.Peek() {
			return
		}
		if ctrl.deliveries != nil && ctrl.deliveries.unknownConfirmOpen.Peek() {
			ctrl.deliveries.CancelUnknownResend()
			return
		}
		if ctrl.plugins != nil && ctrl.plugins.reviewOpen.Peek() {
			ctrl.plugins.CancelReview()
			return
		}
		if ctrl.plugins != nil && ctrl.plugins.uninstallOpen.Peek() {
			ctrl.plugins.CancelUninstall()
			return
		}
		if ctrl.mcpSettings != nil && ctrl.mcpSettings.rotateConfirmOpen.Peek() {
			ctrl.mcpSettings.CancelRotateToken()
			return
		}
		if ctrl.showLabelFilterUI.Peek() {
			ctrl.showLabelFilterUI.Set(false)
			return
		}
		if ctrl.batchMode.Peek() {
			ctrl.exitBatchMode()
			return
		}
		if ctrl.editingLabelIndex.Peek() >= 0 {
			ctrl.CancelEditLabel()
		}
	})
}

func renderInboxWorkspace(ctrl *inboxController) {
	mygoui.Row().
		Style(
			s.Grow(1),
			s.Width(0),
			s.Height(s.Fill),
			s.Overflow(s.Clip),
		).
		Children(func() {
			renderEntityListPane(ctrl)
			renderSubtleVerticalRule()
			renderDetailPane(ctrl)
		})
}

func renderSubtleVerticalRule() {
	mygoui.Box().Style(
		s.Width(1),
		s.Height(s.Fill),
		s.Background(paperSky.BorderSubtle),
		s.NoShrink(true),
	)
}

var (
	uiDisplayLocationMu sync.RWMutex
	uiDisplayLocation   *time.Location
)

func currentUIDisplayLocation() *time.Location {
	uiDisplayLocationMu.RLock()
	loc := uiDisplayLocation
	uiDisplayLocationMu.RUnlock()
	if loc != nil {
		return loc
	}
	return time.Local
}

// setUIDisplayLocationForTest overrides the UI display timezone in tests and returns a restore func.
func setUIDisplayLocationForTest(loc *time.Location) func() {
	uiDisplayLocationMu.Lock()
	prev := uiDisplayLocation
	uiDisplayLocation = loc
	uiDisplayLocationMu.Unlock()
	return func() {
		uiDisplayLocationMu.Lock()
		uiDisplayLocation = prev
		uiDisplayLocationMu.Unlock()
	}
}

func formatCompactTimestamp(raw string) string {
	return formatCompactTimestampIn(raw, currentUIDisplayLocation())
}

func formatCompactTimestampIn(raw string, loc *time.Location) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if loc == nil {
		loc = time.Local
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.In(loc).Format("01-02 15:04")
		}
	}
	if len(trimmed) >= 16 && trimmed[10] == 'T' {
		return trimmed[5:10] + " " + trimmed[11:16]
	}
	return raw
}

func formatDetailedTimestamp(raw string) string {
	return formatDetailedTimestampIn(raw, currentUIDisplayLocation())
}

func formatDetailedTimestampIn(raw string, loc *time.Location) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if loc == nil {
		loc = time.Local
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.In(loc).Format("2006-01-02 15:04:05")
		}
	}
	return raw
}

func truncateForPill(raw string, maxRunes int) string {
	oneLine := strings.ReplaceAll(strings.ReplaceAll(raw, "\r", " "), "\n", " ")
	runes := []rune(oneLine)
	if len(runes) <= maxRunes {
		return oneLine
	}
	return string(runes[:maxRunes]) + "…"
}
