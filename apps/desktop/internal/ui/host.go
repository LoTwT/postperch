package ui

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"runtime"
	"sync"
	"sync/atomic"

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
)

// Host owns the thin native main window, macOS menu bar tray, close-to-tray interception,
// and graceful shutdown bridge to AppService.
type Host struct {
	svc           *application.AppService
	win           *mygo.Window
	tray          *mygo.Tray
	mcpStatusItem *mygo.MenuItem
	quitting      atomic.Bool

	mu         sync.Mutex
	unsubHooks []func()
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

// StartHost creates the main window and menu bar tray. Must be called from mygo.App.WhenReady.
func StartHost(svc *application.AppService) (*Host, error) {
	if svc == nil {
		return nil, fmt.Errorf("ui: AppService must not be nil")
	}

	h := &Host{svc: svc}
	initialMCPStatus := svc.MCPStatus()
	h.mcpStatusItem = &mygo.MenuItem{
		ID:       "mcp-status",
		Label:    FormatTrayMCPStatus(initialMCPStatus),
		Disabled: true,
	}

	menu := mygo.NewMenu([]*mygo.MenuItem{
		h.mcpStatusItem,
		mygo.Separator(),
		{
			Label: "打开 PostPerch 收件箱",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				h.ShowMainWindow()
			},
		},
		mygo.Separator(),
		{
			Label: "退出 PostPerch",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				h.Quit()
			},
		},
	})

	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:             "postperch-tray",
		Icon:           trayIconPNG(),
		IconIsTemplate: true,
		ToolTip:        FormatTrayToolTip(initialMCPStatus),
		Menu:           menu,
	})
	if err != nil {
		return nil, fmt.Errorf("ui: create menu bar tray: %w", err)
	}
	h.tray = tray

	h.addUnsub(svc.OnMCPStatusChange(func(status mcpserver.Status) {
		if h.quitting.Load() {
			return
		}
		if h.mcpStatusItem != nil {
			h.mcpStatusItem.SetLabel(FormatTrayMCPStatus(status))
		}
		if h.tray != nil {
			h.tray.SetToolTip(FormatTrayToolTip(status))
		}
	}))

	startHidden := svc.Autostart() != nil && svc.Autostart().WasOpenedAtLogin()
	h.win = mygo.NewWindow(mygo.WindowOptions{
		Title:         "PostPerch",
		Width:         defaultWindowWidth,
		Height:        defaultWindowHeight,
		MinWidth:      minWindowWidth,
		MinHeight:     minWindowHeight,
		Hidden:        startHidden,
		TitleBarStyle: mygo.TitleBarHiddenInset,
		Content:       mygoui.View(NewMainView(svc)),
	})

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
		h.ShowMainWindow()
	}))
	h.addUnsub(mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		h.quitting.Store(true)
	}))
	h.addUnsub(mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
		h.destroyTray()
	}))
	h.addUnsub(mygo.App.OnQuit(func() {
		h.cleanup()
		_ = h.svc.Close()
	}))

	return h, nil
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
	if h.tray != nil {
		h.tray.Destroy()
		h.tray = nil
	}
}

func (h *Host) cleanup() {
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
