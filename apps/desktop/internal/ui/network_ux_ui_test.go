package ui

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
	mygoui "github.com/egoist/mygo/ui"
)

type fakeStaticResolver map[string][]net.IPAddr

func (r fakeStaticResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := r[host]; ok {
		return ips, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func TestLocalTimezoneTimestampFormatting(t *testing.T) {
	cst := time.FixedZone("CST", 8*3600)
	restore := setUIDisplayLocationForTest(cst)
	defer restore()

	utcInput := "2026-12-16T03:06:45.000Z"
	if got := formatCompactTimestamp(utcInput); got != "12-16 11:06" {
		t.Fatalf("formatCompactTimestamp(%q) in UTC+8 = %q, want %q", utcInput, got, "12-16 11:06")
	}
	if got := formatDetailedTimestamp(utcInput); got != "2026-12-16 11:06:45" {
		t.Fatalf("formatDetailedTimestamp(%q) in UTC+8 = %q, want %q", utcInput, got, "2026-12-16 11:06:45")
	}

	// Day-boundary rollover check: 2026-12-16T18:30:00Z -> 2026-12-17 02:30 in UTC+8.
	if got := formatCompactTimestamp("2026-12-16T18:30:00Z"); got != "12-17 02:30" {
		t.Fatalf("day rollover formatCompactTimestamp = %q, want %q", got, "12-17 02:30")
	}
}

func TestConfigSchemaXOrderAndOfficialGitHubSourceFieldOrder(t *testing.T) {
	t.Parallel()

	// 1. Official GitHub source manifest fields follow exact semantic x-order.
	item, ok := official.OfficialCatalog().Get("postperch.github-source")
	if !ok {
		t.Fatalf("postperch.github-source missing from official catalog")
	}
	specs := parseConfigSchemaForManifest(&item.Manifest)
	gotKeys := make([]string, 0, len(specs))
	for _, sp := range specs {
		gotKeys = append(gotKeys, sp.Key)
	}
	wantKeys := []string{
		"repos",
		"include_issues",
		"issue_state",
		"include_pull_requests",
		"pr_state",
		"include_draft_prs",
		"include_releases",
		"include_prereleases",
		"tracked_close_action",
		"notify_on_metadata_changes",
		"ignore_bots",
		"include_labels",
		"exclude_labels",
		"max_initial_items_per_stream",
		"initial_lookback_hours",
		"poll_interval_seconds",
		"max_content_bytes",
	}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("github-source config field order = %v, want %v", gotKeys, wantKeys)
	}

	// 2. Fallback behavior when x-order is omitted remains required-first then alphabetical.
	rawNoOrder := json.RawMessage(`{
		"type": "object",
		"required": ["zebra"],
		"properties": {
			"beta": { "type": "string", "title": "Beta" },
			"alpha": { "type": "string", "title": "Alpha" },
			"zebra": { "type": "string", "title": "Zebra" }
		}
	}`)
	fallbackSpecs := parseConfigSchema(rawNoOrder, nil)
	fallbackKeys := make([]string, 0, len(fallbackSpecs))
	for _, sp := range fallbackSpecs {
		fallbackKeys = append(fallbackKeys, sp.Key)
	}
	wantFallback := []string{"zebra", "alpha", "beta"}
	if !slices.Equal(fallbackKeys, wantFallback) {
		t.Fatalf("fallback schema order = %v, want %v", fallbackKeys, wantFallback)
	}
}

func TestGeneralSettingsNetworkProxyValidationSaveAndPersistenceUI(t *testing.T) {
	svc := newPR4cTestAppService(t, nil)
	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	if err := tt.Click("nav-通用设置"); err != nil {
		t.Fatalf("click nav-通用设置: %v", err)
	}
	tt.Frame()

	if !tt.HasText("网络与代理") || !tt.HasText("允许本地 TUN Fake-IP 网段（198.18.0.0/15，仅限白名单 HTTPS 域名）") {
		t.Fatalf("missing network & proxy UI controls: %v", tt.Texts())
	}

	// Switch to manual mode and reject embedded credentials (user:pass@).
	if err := tt.Click("network-proxy-mode-manual"); err != nil {
		t.Fatalf("click network-proxy-mode-manual: %v", err)
	}
	tt.Frame()

	if err := tt.Click("network-proxy-url-input"); err != nil {
		t.Fatalf("focus network-proxy-url-input: %v", err)
	}
	tt.Type("http://user:pass@127.0.0.1:7890")
	tt.Frame()
	if err := tt.Click("network-settings-save-btn"); err != nil {
		t.Fatalf("click save with userinfo: %v", err)
	}
	tt.Frame()

	if !tt.HasText("禁止携带账号密码") {
		t.Fatalf("expected user:pass@ validation error banner, texts: %v", tt.Texts())
	}
	persisted, err := svc.GetNetworkSettings(context.Background())
	if err != nil {
		t.Fatalf("GetNetworkSettings: %v", err)
	}
	if persisted.ProxyMode != domain.NetworkProxyModeSystem {
		t.Fatalf("invalid manual save must not persist; got %+v", persisted)
	}

	// Replace with valid manual proxy URL, toggle Fake-IP off, and save.
	if err := tt.Click("network-proxy-url-input"); err != nil {
		t.Fatalf("refocus network-proxy-url-input: %v", err)
	}
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Type("http://127.0.0.1:7890")
	tt.Frame()
	if err := tt.Click("network-allow-tun-fake-ip-checkbox"); err != nil {
		t.Fatalf("toggle Fake-IP checkbox: %v", err)
	}
	tt.Frame()
	if err := tt.Click("network-settings-save-btn"); err != nil {
		t.Fatalf("click save valid settings: %v", err)
	}
	tt.Frame()

	if !tt.HasText("已保存网络与代理设置") {
		t.Fatalf("expected save confirmation banner, texts: %v", tt.Texts())
	}
	persisted, err = svc.GetNetworkSettings(context.Background())
	if err != nil {
		t.Fatalf("GetNetworkSettings after save: %v", err)
	}
	if persisted.ProxyMode != domain.NetworkProxyModeManual || persisted.ProxyURL != "http://127.0.0.1:7890" || persisted.AllowTUNFakeIP {
		t.Fatalf("unexpected persisted network settings: %+v", persisted)
	}
}

func TestGeneralSettingsStaleInvalidManualDraftDoesNotBlockDirectOrSystemSaveUI(t *testing.T) {
	ctx := context.Background()
	svc := newPR4cTestAppService(t, nil)
	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	// Step 1: Open General Settings, switch to manual mode, and type an invalid draft "oops".
	if err := tt.Click("nav-通用设置"); err != nil {
		t.Fatalf("click nav-通用设置: %v", err)
	}
	tt.Frame()
	if err := tt.Click("network-proxy-mode-manual"); err != nil {
		t.Fatalf("click network-proxy-mode-manual: %v", err)
	}
	tt.Frame()
	if err := tt.Click("network-proxy-url-input"); err != nil {
		t.Fatalf("focus network-proxy-url-input: %v", err)
	}
	tt.Type("oops")
	tt.Frame()

	// Manual mode MUST still block invalid draft clearly on save.
	if err := tt.Click("network-settings-save-btn"); err != nil {
		t.Fatalf("click save with invalid manual draft: %v", err)
	}
	tt.Frame()
	if !tt.HasText("不支持的代理协议") && !tt.HasText("代理地址格式无效") {
		t.Fatalf("expected invalid manual proxy error banner, texts: %v", tt.Texts())
	}

	// Step 2: Navigate away to Plugins and back to General Settings (resets unsaved draft!).
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if err := tt.Click("nav-通用设置"); err != nil {
		t.Fatalf("return to nav-通用设置: %v", err)
	}
	tt.Frame()

	// Step 3 & 4: Switch to Direct mode and click Save -> MUST succeed and persist direct!
	if err := tt.Click("network-proxy-mode-direct"); err != nil {
		t.Fatalf("click network-proxy-mode-direct: %v", err)
	}
	tt.Frame()
	if err := tt.Click("network-settings-save-btn"); err != nil {
		t.Fatalf("click save direct after nav round-trip: %v", err)
	}
	tt.Frame()
	if !tt.HasText("已保存网络与代理设置") {
		t.Fatalf("expected save confirmation after switching to direct, texts: %v", tt.Texts())
	}
	persisted, err := svc.GetNetworkSettings(ctx)
	if err != nil {
		t.Fatalf("GetNetworkSettings: %v", err)
	}
	if persisted.ProxyMode != domain.NetworkProxyModeDirect {
		t.Fatalf("persisted ProxyMode = %q, want %q", persisted.ProxyMode, domain.NetworkProxyModeDirect)
	}

	// Also verify same-page switching without leaving General Settings:
	// type invalid draft "oops" in manual mode -> switch directly to system -> click Save -> succeeds!
	if err := tt.Click("network-proxy-mode-manual"); err != nil {
		t.Fatalf("click manual mode: %v", err)
	}
	tt.Frame()
	if err := tt.Click("network-proxy-url-input"); err != nil {
		t.Fatalf("focus proxy url input: %v", err)
	}
	tt.Type("oops")
	tt.Frame()
	if err := tt.Click("network-proxy-mode-system"); err != nil {
		t.Fatalf("switch to system mode while invalid draft in box: %v", err)
	}
	tt.Frame()
	if err := tt.Click("network-settings-save-btn"); err != nil {
		t.Fatalf("click save system mode: %v", err)
	}
	tt.Frame()
	if !tt.HasText("已保存网络与代理设置") {
		t.Fatalf("expected save confirmation for system mode despite discarded manual draft, texts: %v", tt.Texts())
	}
	persisted, err = svc.GetNetworkSettings(ctx)
	if err != nil {
		t.Fatalf("GetNetworkSettings(system): %v", err)
	}
	if persisted.ProxyMode != domain.NetworkProxyModeSystem || persisted.ProxyURL != "" {
		t.Fatalf("persisted after system save = %+v, want system with empty URL", persisted)
	}
}

func TestManualSyncFailureRefreshesBothBadgesDeduplicatesErrorAndRecoversUI(t *testing.T) {
	ctx := context.Background()
	cst := time.FixedZone("CST", 8*3600)
	restoreTZ := setUIDisplayLocationForTest(cst)
	defer restoreTZ()

	var failMode atomic.Bool
	failMode.Store(true)

	// Toggleable transport: when failMode is true, delegates to a real NetworkGuard with Fake-IP blocked
	// so we exercise the genuine ssrf_blocked error chain; when false, returns healthy mock GitHub responses.
	blockingGuard, err := plugins.NewNetworkGuard(plugins.NetworkPolicy{
		InstanceID:     "probe-block",
		AllowedHosts:   []string{"api.github.com"},
		ProxyMode:      domain.NetworkProxyModeDirect,
		AllowTUNFakeIP: false,
		Resolver: fakeStaticResolver{
			"api.github.com": {{IP: net.ParseIP("198.18.0.81")}},
		},
	})
	if err != nil {
		t.Fatalf("NewNetworkGuard: %v", err)
	}
	mockTransport := uiRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if failMode.Load() {
			return blockingGuard.RoundTrip(req)
		}
		if req.URL.Path == "/repos/architect9331/maapetit" {
			return makeUIMockGHResp(req, http.StatusOK, `{"id":9331,"full_name":"architect9331/MaaPetit","private":false}`, nil), nil
		}
		return makeUIMockGHResp(req, http.StatusOK, `[]`, nil), nil
	})

	fixedClock := fixedTestClock{now: time.Date(2026, 12, 16, 3, 6, 0, 0, time.UTC)}

	svc, err := application.NewAppService(ctx, application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "test-sha",
			Injected:       true,
		},
		Clock:              fixedClock,
		Paths:              application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions:     secrets.Options{Keychain: &stubKeychain{}},
		Power:              application.NoopPowerController{},
		Autostart:          &controllableAutostart{},
		DisableKeepRunning: true,
		PluginSchedulerOptions: &scheduler.ManagerOptions{
			BaseTransport: mockTransport,
		},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	artifactPath, err := svc.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin: %v", err)
	}
	prev, err := svc.PreviewPlugin(artifactPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "gh-real-ux",
		DisplayName:            "GitHub 公开仓库来源",
		ArtifactPath:           artifactPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config: map[string]any{
			"repos":                 []string{"architect9331/MaaPetit"},
			"include_issues":        true,
			"include_pull_requests": true,
			"include_releases":      true,
			"include_prereleases":   false,
		},
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()

	// Before sync failure: both left card and right detail badge show 正常.
	if countText(tt.Texts(), "正常") < 2 {
		t.Fatalf("expected at least 2 '正常' badges before sync failure, texts: %v", tt.Texts())
	}

	// Trigger manual SyncNow -> fails with deduplicated ssrf_blocked error.
	if err := tt.Click("plugin-sync-now"); err != nil {
		t.Fatalf("click plugin-sync-now: %v", err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		tt.Frame()
		return countText(tt.Texts(), "存在异常") >= 2
	}, "both left list card and right detail header badge should update to 存在异常 after failed SyncNow")

	allTexts := strings.Join(tt.Texts(), "\n")
	if strings.Contains(allTexts, "ssrf_blocked: Get ") || strings.Contains(allTexts, "plugins: SSRF blocked:") {
		t.Fatalf("found duplicated/noisy SSRF error prefix in UI texts:\n%s", allTexts)
	}
	if !strings.Contains(allTexts, "ssrf_blocked:") || !strings.Contains(allTexts, "198.18.0.0/15") {
		t.Fatalf("expected clean ssrf_blocked error with Fake-IP guidance in UI texts:\n%s", allTexts)
	}
	if countText(tt.Texts(), "正常") != 0 {
		t.Fatalf("stale green '正常' badge still present after sync failure: %v", tt.Texts())
	}
	if !strings.Contains(allTexts, "12-16 11:06") || strings.Contains(allTexts, "12-16 03:06") {
		t.Fatalf("expected local CST timestamp 12-16 11:06 (not UTC 03:06) in UI texts:\n%s", allTexts)
	}

	// Verify DB persisted status == error.
	persisted, err := svc.GetPlugin(ctx, inst.InstanceID)
	if err != nil || persisted.Status != domain.PluginStatusError {
		t.Fatalf("persisted status = %q (err=%v), want %q", persisted.Status, err, domain.PluginStatusError)
	}

	// Optional screenshot capture for PR-M6-1d visual verification (never runs in normal go test).
	if outDir := strings.TrimSpace(os.Getenv("POSTPERCH_CAPTURE_PR_M6_1D_SCREENSHOTS")); outDir != "" {
		savePNG(t, filepath.Join(outDir, "pr-m6-1d-github-source-detail-1280x800.png"), tt.Image())

		if err := tt.Click("nav-通用设置"); err != nil {
			t.Fatalf("click nav-通用设置 for screenshot: %v", err)
		}
		tt.Frame()
		savePNG(t, filepath.Join(outDir, "pr-m6-1d-general-network-1280x800.png"), tt.Image())

		if err := tt.Click("nav-插件管理"); err != nil {
			t.Fatalf("return to nav-插件管理: %v", err)
		}
		tt.Frame()
	}

	// Recover network and run SyncNow again -> BOTH left card and right detail badge return to 正常!
	failMode.Store(false)
	if err := tt.Click("plugin-sync-now"); err != nil {
		t.Fatalf("click plugin-sync-now for recovery: %v", err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		tt.Frame()
		return countText(tt.Texts(), "正常") >= 2 && countText(tt.Texts(), "存在异常") == 0
	}, "both badges should recover to 正常 after successful SyncNow")
}

func countText(texts []string, exact string) int {
	n := 0
	for _, item := range texts {
		if item == exact {
			n++
		}
	}
	return n
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", msg)
}

type fixedTestClock struct {
	now time.Time
}

func (c fixedTestClock) Now() time.Time { return c.now }
