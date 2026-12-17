package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	mygoui "github.com/egoist/mygo/ui"
)

type stubKeychain struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (k *stubKeychain) Get(key string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.data[key]
	if !ok {
		return nil, secrets.ErrSecretNotFound
	}
	return append([]byte(nil), v...), nil
}

func (k *stubKeychain) Set(key string, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.data == nil {
		k.data = make(map[string][]byte)
	}
	k.data[key] = append([]byte(nil), value...)
	return nil
}

func (k *stubKeychain) Delete(key string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.data, key)
	return nil
}

type stubAutostart struct{}

func (stubAutostart) IsEnabled() (bool, error) { return false, nil }
func (stubAutostart) SetEnabled(bool) error    { return nil }
func (stubAutostart) WasOpenedAtLogin() bool   { return false }

func newTestAppService(t *testing.T, rootVersion string) *application.AppService {
	t.Helper()
	svc, err := application.NewAppService(context.Background(), application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: rootVersion,
			ShortVersion:   "0.0.1",
			CommitSHA:      "test-sha",
			Injected:       true,
		},
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      stubAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Errorf("svc.Close: %v", err)
		}
	})
	return svc
}

func assertReactiveHygiene(t *testing.T, tt *mygoui.Tester) {
	t.Helper()
	if got := tt.Untracked(); len(got) > 0 {
		t.Errorf("unexpected untracked signal reads: %v", got)
	}
	if got := tt.OwnedWrites(); len(got) > 0 {
		t.Errorf("unexpected owned signal writes: %v", got)
	}
	if got := tt.StoreWrites(); len(got) > 0 {
		t.Errorf("unexpected store writes: %v", got)
	}
	if got := tt.StaticEffects(); len(got) > 0 {
		t.Errorf("unexpected static effects: %v", got)
	}
}

func TestMainViewRendersVersionEmptyStateAndRefreshesOnPostCommitEvent(t *testing.T) {
	ctx := context.Background()
	desktopDir := filepath.Clean(filepath.Join("..", ".."))
	desktopVersion, err := buildinfo.ReadDesktopVersion(desktopDir)
	if err != nil {
		t.Fatalf("ReadDesktopVersion: %v", err)
	}

	svc := newTestAppService(t, desktopVersion)
	tt := mygoui.NewTester(NewMainView(svc), 960, 640)

	if !tt.HasText("PostPerch") {
		t.Fatalf("expected PostPerch title, got texts: %v", tt.Texts())
	}
	if !tt.HasText("v" + desktopVersion) {
		t.Fatalf("expected version badge v%s, got texts: %v", desktopVersion, tt.Texts())
	}
	if !tt.HasText("已载入 0 条") {
		t.Fatalf("expected loaded count 0, got texts: %v", tt.Texts())
	}
	if !tt.HasText("收件箱暂无消息") {
		t.Fatalf("expected empty inbox prompt, got texts: %v", tt.Texts())
	}

	if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-tech",
		ExternalID:  "post-001",
		Kind:        "article",
		Title:       "Go 1.27 Pure Native Desktop",
		Content:     "Full SQLite integration test body",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	waitForInboxIdle(t, tt, nil)

	if !tt.HasText("Go 1.27 Pure Native Desktop") {
		t.Fatalf("expected new message title after EventBus refresh, got texts: %v", tt.Texts())
	}
	if !tt.HasText("已载入 1 条") {
		t.Fatalf("expected updated loaded count, got texts: %v", tt.Texts())
	}
	if tt.HasText("收件箱暂无消息") {
		t.Fatalf("empty state should disappear after message arrives")
	}
	assertReactiveHygiene(t, tt)
}

func TestMainViewShowsTruncatedPreviewCountFor51Messages(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	for i := 1; i <= 51; i++ {
		if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "rss-bulk",
			ExternalID:  fmt.Sprintf("item-%03d", i),
			Kind:        "article",
			Title:       fmt.Sprintf("Bulk Message %03d", i),
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		}); err != nil {
			t.Fatalf("CreateMessage %d: %v", i, err)
		}
	}

	tt := mygoui.NewTester(NewMainView(svc), 960, 640)

	if !tt.HasExactText("已载入最近 50+ 条") {
		t.Fatalf("expected truncated preview indicator '已载入最近 50+ 条', got texts: %v", tt.Texts())
	}
	if tt.HasExactText("已载入 50 条") || tt.HasExactText("收件箱 50 条") {
		t.Fatalf("must not misreport truncated preview count as exact total, got texts: %v", tt.Texts())
	}
	assertReactiveHygiene(t, tt)
}

func TestMainViewHidesEmptyStateAndCountOnReadFailure(t *testing.T) {
	svc := newTestAppService(t, "0.0.1-dev.0")

	// Close the underlying SQLite store so ListMessages returns a read error.
	if err := svc.Store().Close(); err != nil {
		t.Fatalf("Store.Close: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 960, 640)

	if !tt.HasText("读取收件箱失败") {
		t.Fatalf("expected read error banner, got texts: %v", tt.Texts())
	}
	if !tt.HasExactText("读取失败") {
		t.Fatalf("expected header error status '读取失败', got texts: %v", tt.Texts())
	}
	if tt.HasText("收件箱暂无消息") || tt.HasText("当前数据库为空") {
		t.Fatalf("read failure must hide empty-database copy, got texts: %v", tt.Texts())
	}
	if tt.HasText("0 条") {
		t.Fatalf("read failure must not display unverified 0 count, got texts: %v", tt.Texts())
	}
	assertReactiveHygiene(t, tt)
}

func TestMainViewCapturesEventsCommittedDuringInitialLoadWindow(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	// Deterministically reproduce BOTH halves of the startup subscribe/query timing window:
	// 1. Message A commits after Subscribe() and before initial ListMessages().
	// 2. Message B commits after initial ListMessages() finishes and before the view finishes wiring its signal.
	view := newMainViewWithHooks(
		svc,
		func() {
			if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
				SourceID:    "race-src",
				ExternalID:  "race-a",
				Kind:        "event",
				Title:       "Window Message A (Post-Subscribe)",
				Content:     "Body A",
				ContentType: domain.ContentTypePlain,
			}); err != nil {
				t.Errorf("CreateMessage A: %v", err)
			}
		},
		func() {
			if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
				SourceID:    "race-src",
				ExternalID:  "race-b",
				Kind:        "event",
				Title:       "Window Message B (Post-Query Pre-Ready)",
				Content:     "Body B",
				ContentType: domain.ContentTypePlain,
			}); err != nil {
				t.Errorf("CreateMessage B: %v", err)
			}
		},
	)

	tt := mygoui.NewTester(view, 960, 640)
	// First waitForInboxIdle processes any pending compensatory reload posted for Message B.
	waitForInboxIdle(t, tt, nil)

	if !tt.HasText("Window Message A (Post-Subscribe)") {
		t.Fatalf("expected Message A from initial snapshot, got texts: %v", tt.Texts())
	}
	if !tt.HasText("Window Message B (Post-Query Pre-Ready)") {
		t.Fatalf("expected Message B via compensatory reload without event loss, got texts: %v", tt.Texts())
	}
	if !tt.HasExactText("已载入 2 条") {
		t.Fatalf("expected both messages loaded ('已载入 2 条'), got texts: %v", tt.Texts())
	}
	assertReactiveHygiene(t, tt)
}

func TestMainViewAndTrayReflectExternalMCPStatus(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	tt := mygoui.NewTester(NewMainView(svc), 960, 640)
	if !tt.HasExactText("外部 MCP：已关闭") {
		t.Fatalf("expected initial MCP disabled status badge, got texts: %v", tt.Texts())
	}

	disabledStatus := svc.MCPStatus()
	if got := FormatTrayMCPStatus(disabledStatus); got != "外部 MCP：已关闭" {
		t.Fatalf("FormatTrayMCPStatus(disabled) = %q", got)
	}
	if got := FormatTrayToolTip(disabledStatus); got != "PostPerch · 外部 MCP 已关闭" {
		t.Fatalf("FormatTrayToolTip(disabled) = %q", got)
	}

	enabledStatus, err := svc.EnableMCP(ctx, mcpserver.EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("EnableMCP: %v", err)
	}
	tt.Frame()

	if !tt.HasExactText("外部 MCP：已开启") {
		t.Fatalf("expected reactive MCP enabled status badge, got texts: %v", tt.Texts())
	}
	tok, err := svc.MCP().Token()
	if err != nil {
		t.Fatalf("MCP.Token: %v", err)
	}
	trayLabel := FormatTrayMCPStatus(enabledStatus)
	if !strings.Contains(trayLabel, "外部 MCP：已开启") || !strings.Contains(trayLabel, enabledStatus.Endpoint) {
		t.Fatalf("unexpected enabled tray label: %q", trayLabel)
	}
	if strings.Contains(trayLabel, tok) {
		t.Fatalf("tray label must never contain plaintext bearer token")
	}
	if got := FormatTrayToolTip(enabledStatus); got != "PostPerch · 外部 MCP 已开启" {
		t.Fatalf("FormatTrayToolTip(enabled) = %q", got)
	}

	if err := svc.DisableMCP(ctx); err != nil {
		t.Fatalf("DisableMCP: %v", err)
	}
	tt.Frame()

	if !tt.HasExactText("外部 MCP：已关闭") {
		t.Fatalf("expected reactive MCP disabled status badge after DisableMCP, got texts: %v", tt.Texts())
	}
	assertReactiveHygiene(t, tt)
}
