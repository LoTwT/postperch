package ui

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"
)

const (
	defaultWindowWidth  = 1280
	defaultWindowHeight = 800
	minWindowWidth      = 900
	minWindowHeight     = 600
	trayActionTimeout   = 30 * time.Second
)

// HostOptions configures StartHostWithOptions.
type HostOptions struct {
	Startup *StartupTracker
}

// Host owns the thin native main window, macOS menu bar tray, close-to-tray interception,
// section navigation bridge, and graceful shutdown bridge to AppService.
type Host struct {
	svc        *application.AppService
	win        *mygo.Window
	tray       *mygo.Tray
	trayCtrl   *TrayController
	navigator  *ShellNavigator
	startup    *StartupTracker
	quitting   atomic.Bool
	syncingAll atomic.Bool
	opCtx      context.Context
	opCancel   context.CancelFunc

	mu             sync.Mutex
	unsubHooks     []func()
	togglingPaused map[string]bool
	syncingSource  map[string]bool
}

// FormatTrayMCPStatus formats the menu bar status line for the external MCP server
// without ever exposing credentials.
func FormatTrayMCPStatus(status mcpserver.Status) string {
	if status.Enabled {
		if status.Endpoint != "" {
			return fmt.Sprintf("外部 MCP：已开启（%s）", status.Endpoint)
		}
		return "外部 MCP：已开启"
	}
	return "外部 MCP：已关闭"
}

// FormatTrayToolTip formats the menu bar tray tooltip reflecting current external MCP state.
func FormatTrayToolTip(status mcpserver.Status) string {
	if status.Enabled {
		return "PostPerch · 外部 MCP 已开启"
	}
	return "PostPerch · 外部 MCP 已关闭"
}

// StartHost creates the main window and full reactive menu bar tray. Must be called from mygo.App.WhenReady.
func StartHost(svc *application.AppService) (*Host, error) {
	return StartHostWithOptions(svc, HostOptions{})
}

// StartHostWithOptions creates the main window, menu bar tray, and F15 startup milestone hooks.
func StartHostWithOptions(svc *application.AppService, opts HostOptions) (*Host, error) {
	if svc == nil {
		return nil, fmt.Errorf("ui: AppService must not be nil")
	}

	opCtx, opCancel := context.WithCancel(context.Background())
	h := &Host{
		svc:            svc,
		navigator:      NewShellNavigator(),
		startup:        opts.Startup,
		opCtx:          opCtx,
		opCancel:       opCancel,
		togglingPaused: make(map[string]bool),
		syncingSource:  make(map[string]bool),
	}

	callbacks := TrayActionCallbacks{
		OpenInbox: func() {
			h.OpenSection(SectionInbox)
		},
		OpenSettings: func() {
			h.OpenSection(SectionPlugins)
		},
		SyncAllSources: func() {
			if h.quitting.Load() || !h.syncingAll.CompareAndSwap(false, true) {
				return
			}
			go func() {
				defer h.syncingAll.Store(false)
				// Pass h.opCtx without a shared outer timeout so SourceScheduler.SyncAllNow
				// grants each source its own independent 65s timeout while still aborting
				// immediately when the app quits (context.Canceled).
				_ = svc.SyncAllEnabledSources(h.opCtx)
			}()
		},
		ToggleSourcePaused: func(instanceID string, paused bool) {
			if h.quitting.Load() || instanceID == "" {
				return
			}
			h.mu.Lock()
			if h.togglingPaused[instanceID] {
				h.mu.Unlock()
				return
			}
			h.togglingPaused[instanceID] = true
			h.mu.Unlock()
			go func() {
				defer func() {
					h.mu.Lock()
					delete(h.togglingPaused, instanceID)
					h.mu.Unlock()
				}()
				ctx, cancel := context.WithTimeout(h.opCtx, trayActionTimeout)
				defer cancel()
				_, _ = svc.SetPluginPaused(ctx, instanceID, paused)
			}()
		},
		SyncSourceNow: func(instanceID string) {
			if h.quitting.Load() || instanceID == "" {
				return
			}
			h.mu.Lock()
			if h.syncingSource[instanceID] {
				h.mu.Unlock()
				return
			}
			h.syncingSource[instanceID] = true
			h.mu.Unlock()
			go func() {
				defer func() {
					h.mu.Lock()
					delete(h.syncingSource, instanceID)
					h.mu.Unlock()
				}()
				ctx, cancel := context.WithTimeout(h.opCtx, manualSyncTimeout)
				defer cancel()
				_, _ = svc.SyncPluginNow(ctx, instanceID)
			}()
		},
		Quit: func() {
			h.Quit()
		},
	}

	h.trayCtrl = NewTrayControllerWithOptions(
		svc,
		callbacks,
		func(snap TraySnapshot, items []*mygo.MenuItem) {
			if h.quitting.Load() {
				return
			}
			h.mu.Lock()
			tray := h.tray
			h.mu.Unlock()
			if tray != nil {
				tray.SetMenu(mygo.NewMenu(items))
				tray.SetToolTip(snap.ToolTip)
			}
		},
		TrayControllerOptions{
			// R5: Marshal coalesced tray rebuilds serially onto the MyGo UI main thread.
			Dispatch: h.navigator.Post,
		},
	)

	initialSnap, initialItems := h.trayCtrl.Snapshot()
	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:             "postperch-tray",
		Icon:           trayIconPNG(),
		IconIsTemplate: true,
		ToolTip:        initialSnap.ToolTip,
		Menu:           mygo.NewMenu(initialItems),
	})
	if err != nil {
		h.trayCtrl.Close()
		return nil, fmt.Errorf("ui: create menu bar tray: %w", err)
	}
	h.mu.Lock()
	h.tray = tray
	h.mu.Unlock()
	h.addUnsub(h.trayCtrl.Close)

	// Post onto the UI main thread after BOTH OnReadyToShow (first frame drawn) and the first
	// error-free inbox list load succeed so first_interactive reflects a genuinely interactive inbox (F15).
	startupCoord := NewStartupCoordinator(h.startup, h.navigator.Post)

	startHidden := svc.Autostart() != nil && svc.Autostart().WasOpenedAtLogin()
	h.win = mygo.NewWindow(mygo.WindowOptions{
		Title:         "PostPerch",
		Width:         defaultWindowWidth,
		Height:        defaultWindowHeight,
		MinWidth:      minWindowWidth,
		MinHeight:     minWindowHeight,
		Hidden:        startHidden,
		TitleBarStyle: mygo.TitleBarHiddenInset,
		Content: mygoui.View(NewMainViewWithOptions(svc, MainViewOptions{
			Navigator:           h.navigator,
			Startup:             h.startup,
			OnInitialInboxReady: startupCoord.NotifyInboxReady,
		})),
	})

	h.addUnsub(h.win.OnReadyToShow(startupCoord.NotifyWindowReady))

	h.win.OnClose(func(e *mygo.CloseEvent) {
		if !h.quitting.Load() {
			e.PreventDefault()
			h.win.Hide()
		}
	})

	h.addUnsub(mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			h.ShowMainWindow()
		}
	}))
	h.addUnsub(svc.OnSecondInstance(func(_ []string, _ string) {
		if h.quitting.Load() {
			return
		}
		h.navigator.Post(h.ShowMainWindow)
	}))
	h.addUnsub(mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		h.quitting.Store(true)
		if h.opCancel != nil {
			h.opCancel()
		}
	}))
	h.addUnsub(mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		if h.opCancel != nil {
			h.opCancel()
		}
		if h.trayCtrl != nil {
			h.trayCtrl.Close()
		}
		h.destroyTray()
	}))
	h.addUnsub(mygo.App.OnQuit(func() {
		h.cleanup()
		_ = h.svc.Close()
	}))

	return h, nil
}

// OpenSection switches the main view to sec and brings the main window to the foreground.
func (h *Host) OpenSection(sec ShellSection) {
	if h == nil {
		return
	}
	if h.navigator != nil {
		h.navigator.Navigate(sec)
	}
	h.ShowMainWindow()
}

// ShowMainWindow reveals and focuses the main window (restoring it if minimized or hidden).
func (h *Host) ShowMainWindow() {
	if h == nil || h.win == nil {
		return
	}
	h.win.Restore()
	h.win.Show()
	h.win.Focus()
}

// Quit marks the host as quitting and triggers mygo.App.Quit, which runs AppService.Close()
// before process termination.
func (h *Host) Quit() {
	if h == nil {
		return
	}
	h.quitting.Store(true)
	mygo.App.Quit()
}

func (h *Host) addUnsub(fn func()) {
	if fn == nil {
		return
	}
	h.mu.Lock()
	h.unsubHooks = append(h.unsubHooks, fn)
	h.mu.Unlock()
}

func (h *Host) destroyTray() {
	h.mu.Lock()
	tray := h.tray
	h.tray = nil
	h.mu.Unlock()
	if tray != nil {
		tray.Destroy()
	}
}

func (h *Host) cleanup() {
	if h.opCancel != nil {
		h.opCancel()
	}
	h.mu.Lock()
	hooks := h.unsubHooks
	h.unsubHooks = nil
	h.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

// trayIconPNG generates a crisp 32x32 monochrome template PNG tray glyph (inbox envelope outline).
func trayIconPNG() []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
	ink := color.NRGBA{R: 29, G: 101, B: 189, A: 255}
	if runtime.GOOS == "darwin" {
		ink = color.NRGBA{A: 255}
	}
	brush := image.NewUniform(ink)
	for _, r := range []image.Rectangle{
		image.Rect(4, 7, 28, 10),
		image.Rect(4, 22, 28, 25),
		image.Rect(4, 7, 7, 25),
		image.Rect(25, 7, 28, 25),
		image.Rect(8, 12, 13, 15),
		image.Rect(19, 12, 24, 15),
		image.Rect(12, 15, 20, 18),
	} {
		draw.Draw(img, r, brush, image.Point{}, draw.Src)
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
