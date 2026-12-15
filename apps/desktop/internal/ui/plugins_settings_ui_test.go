package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"
)

type controllableAutostart struct {
	mu               sync.Mutex
	enabled          bool
	requiresApproval bool
	errOnEnable      error
	openedAtLogin    bool
	setCalls         []bool
}

func (a *controllableAutostart) IsEnabled() (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.enabled, nil
}

func (a *controllableAutostart) SetEnabled(enabled bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setCalls = append(a.setCalls, enabled)
	if enabled {
		if a.errOnEnable != nil {
			return a.errOnEnable
		}
		if a.requiresApproval {
			a.enabled = false
			return errors.New("mygo: allow PostPerch to open at login in System Settings > General > Login Items")
		}
		a.enabled = true
		return nil
	}
	a.enabled = false
	a.requiresApproval = false
	return nil
}

func (a *controllableAutostart) WasOpenedAtLogin() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.openedAtLogin
}

func newPR4cTestAppService(t *testing.T, autostart application.AutostartManager) *application.AppService {
	t.Helper()
	if autostart == nil {
		autostart = &controllableAutostart{}
	}
	svc, err := application.NewAppService(context.Background(), application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "test-sha",
			Injected:       true,
		},
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      autostart,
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

func randomTestSecret(t *testing.T, prefix string) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func copyFixtureToTemp(t *testing.T, srcPath string) string {
	t.Helper()
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatalf("read fixture %s: %v", srcPath, err)
	}
	dst := filepath.Join(t.TempDir(), filepath.Base(srcPath))
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		t.Fatalf("write temp fixture %s: %v", dst, err)
	}
	return dst
}

func assertNoForbiddenInternalCopy(t *testing.T, tt *mygoui.Tester, forbiddenSecrets ...string) {
	t.Helper()
	allText := strings.Join(tt.Texts(), "\n")
	for _, forbidden := range []string{"request_id", "delivery_id", "postperch://"} {
		if strings.Contains(allText, forbidden) {
			t.Errorf("UI exposed raw internal identifier %q in rendered text", forbidden)
		}
	}
	for _, sec := range forbiddenSecrets {
		if sec != "" && strings.Contains(allText, sec) {
			t.Errorf("UI leaked secret plaintext in rendered text")
		}
	}
}

func assertElementFitsWithinViewport(t *testing.T, tt *mygoui.Tester, label string, w, h float32) {
	t.Helper()
	rect, ok := tt.Find(label)
	if !ok {
		t.Fatalf("expected element %q to exist in layout", label)
	}
	if rect.X < -1 || rect.Y < -1 || rect.X+rect.W > w+1 || rect.Y+rect.H > h+1 {
		t.Errorf("element %q rect %+v overflows viewport %.0fx%.0f", label, rect, w, h)
	}
	if rect.W <= 0 || rect.H <= 0 {
		t.Errorf("element %q has degenerate rect %+v", label, rect)
	}
}

func savePNG(t *testing.T, path string, img image.Image) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create(%s): %v", path, err)
	}
	defer func() { _ = f.Close() }()
	if err := png.Encode(f, img); err != nil {
		t.Fatalf("png.Encode(%s): %v", path, err)
	}
}

func scrollAreaDown(t *testing.T, tt *mygoui.Tester, scrollLabel string, deltaY float32) {
	t.Helper()
	rect, ok := tt.Find(scrollLabel)
	if !ok {
		t.Fatalf("scrollAreaDown: cannot find %q", scrollLabel)
	}
	tt.Scroll(mygoui.Point{X: rect.X + rect.W/2, Y: rect.Y + rect.H/2}, 0, deltaY)
	tt.Frame()
}

func TestPR4cPluginsImportReviewSecretsConfigReauthorizeAndF7ZeroExecution(t *testing.T) {
	ctx := context.Background()

	var feedHits atomic.Int32
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feedHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("probe") == "1" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"items": [{
				"external_id": "pr4c-src-1",
				"kind": "article",
				"title": "PR-4c Canary Source Imported Via UI",
				"content": "Verified through real Plugins Management UI",
				"content_type": "text/plain"
			}],
			"next_cursor": "c1",
			"next_delay_ms": 60000
		}`))
	}))
	defer feedSrv.Close()

	var webhookHits atomic.Int32
	webhookSrvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"server":"A"}`))
	}))
	defer webhookSrvA.Close()

	webhookSrvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"server":"B"}`))
	}))
	defer webhookSrvB.Close()

	canarySourceFile := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	canaryTargetFile := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	origSourceBytes, err := os.ReadFile(canarySourceFile)
	if err != nil {
		t.Fatalf("read canarySourceFile: %v", err)
	}

	svc := newPR4cTestAppService(t, nil)

	// Fresh install MUST have 0 plugins (no embedded Canary).
	if initialPlugins, err := svc.ListPlugins(ctx, nil); err != nil || len(initialPlugins) != 0 {
		t.Fatalf("fresh install must have 0 plugins, got %d (err=%v)", len(initialPlugins), err)
	}

	pickedPath := canaryTargetFile
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		PickPluginFile: func() (string, error) { return pickedPath, nil },
	}), 1280, 800)

	// 1. Inbox first-run empty state has CTA leading directly to Plugins Management.
	if !tt.HasText("尚未安装来源插件") {
		t.Fatalf("expected source onboarding empty state in inbox, got texts: %v", tt.Texts())
	}
	if err := tt.Click("empty-goto-plugins-btn"); err != nil {
		t.Fatalf("click empty-goto-plugins-btn: %v", err)
	}
	tt.Frame()

	// Honest empty state in Plugins Management.
	if !tt.HasText("尚未安装任何插件") {
		t.Fatalf("expected honest empty plugins state, got texts: %v", tt.Texts())
	}

	// 2. Import Canary Target FIRST via file picker -> Static Permission Review dialog.
	if err := tt.Click("选择本地插件文件"); err != nil {
		t.Fatalf("click 选择本地插件文件: %v", err)
	}
	tt.Frame()

	if !tt.HasText("静态权限审查与授权确认") || !tt.HasText("Canary Target") || !tt.HasText("本机回环地址访问风险提示") {
		t.Fatalf("expected static manifest review modal for Canary Target, got texts: %v", tt.Texts())
	}
	// Confirm button MUST be disabled before loopback risk checkbox is checked!
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click disabled 确认授权并安装: %v", err)
	}
	tt.Frame()
	if list, _ := svc.ListPlugins(ctx, nil); len(list) != 0 {
		t.Fatalf("install must stay blocked before loopback risk confirmation")
	}

	// Fill dynamic webhook_url & write-only secrets in review dialog.
	tokVal := randomTestSecret(t, "wh_tok")
	hmacVal := randomTestSecret(t, "wh_hmac")

	if err := tt.Focus("review-cfg-webhook_url"); err != nil {
		t.Fatalf("focus review-cfg-webhook_url: %v", err)
	}
	tt.Type(webhookSrvA.URL + "/hook")
	if err := tt.Focus("review-secret-webhook_token"); err != nil {
		t.Fatalf("focus review-secret-webhook_token: %v", err)
	}
	tt.Type(tokVal)
	if err := tt.Focus("review-secret-hmac_secret"); err != nil {
		t.Fatalf("focus review-secret-hmac_secret: %v", err)
	}
	tt.Type(hmacVal)

	if err := tt.Click("确认本机回环风险勾选框"); err != nil {
		t.Fatalf("click loopback checkbox: %v", err)
	}
	tt.Frame()
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	tt.Frame()

	// Verify Target installed AND write-only secrets NEVER echoed anywhere in UI!
	if !tt.HasText("已配置") {
		t.Fatalf("expected secret configured badge after target install, got texts: %v", tt.Texts())
	}
	assertNoForbiddenInternalCopy(t, tt, tokVal, hmacVal)

	// Verify Inbox empty state STILL detects 0 Source plugins even when Target is installed!
	if err := tt.Click("nav-待分拣"); err != nil {
		t.Fatalf("click nav-待分拣: %v", err)
	}
	tt.Frame()
	if !tt.HasText("尚未安装来源插件") {
		t.Fatalf("inbox empty state must still prompt for source plugin when only target is installed")
	}
	if err := tt.Click("empty-goto-plugins-btn"); err != nil {
		t.Fatalf("click empty-goto-plugins-btn again: %v", err)
	}
	tt.Frame()

	// 3. Test Target connection & in-flight config version upgrade + derived host approval!
	if err := tt.Click("plugin-test-connection"); err != nil {
		t.Fatalf("click plugin-test-connection on target: %v", err)
	}
	tt.Frame()
	if !tt.HasText("连接测试成功") || webhookHits.Load() == 0 {
		t.Fatalf("expected target testConnection success, hits=%d, texts=%v", webhookHits.Load(), tt.Texts())
	}

	// Update Target webhook_url to webhookSrvB (new loopback port -> requires ApproveDerivedHosts checkbox).
	if err := tt.Focus("cfg-field-webhook_url"); err != nil {
		t.Fatalf("focus cfg-field-webhook_url: %v", err)
	}
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Type(webhookSrvB.URL + "/hook-b")
	tt.Frame()

	if !tt.HasText("保存配置将升级目标配置版本") {
		t.Fatalf("expected target in-flight config upgrade warning notice")
	}
	if !tt.HasText("配置变更派生出新的访问目标") {
		t.Fatalf("expected derived host approval prompt after changing target URL port, texts: %v", tt.Texts())
	}
	if err := tt.Click("确认授权派生地址"); err != nil {
		t.Fatalf("click 确认授权派生地址: %v", err)
	}
	tt.Frame()
	if err := tt.Click("plugin-save-config"); err != nil {
		t.Fatalf("click plugin-save-config: %v", err)
	}
	tt.Frame()
	if !tt.HasText("v1 → v2") {
		t.Fatalf("expected target config revision upgrade feedback, got texts: %v", tt.Texts())
	}

	// Update and clear a write-only secret, asserting zero plaintext leakage.
	scrollAreaDown(t, tt, "plugin-detail-scroll", 400)
	newTokVal := randomTestSecret(t, "wh_tok_v2")
	if err := tt.Focus("secret-input-webhook_token"); err != nil {
		t.Fatalf("focus secret-input-webhook_token: %v", err)
	}
	tt.Type(newTokVal)
	if err := tt.Click("secret-save-webhook_token"); err != nil {
		t.Fatalf("click secret-save-webhook_token: %v", err)
	}
	tt.Frame()
	assertNoForbiddenInternalCopy(t, tt, tokVal, hmacVal, newTokVal)

	if err := tt.Click("secret-clear-hmac_secret"); err != nil {
		t.Fatalf("click secret-clear-hmac_secret: %v", err)
	}
	tt.Frame()
	if !tt.HasText("未配置") {
		t.Fatalf("expected 未配置 badge after clearing hmac_secret")
	}
	scrollAreaDown(t, tt, "plugin-detail-scroll", -400)

	// 4. Import Canary Source via Plugins UI -> TestConnection -> SyncNow.
	pickedPath = canarySourceFile
	if err := tt.Click("导入插件"); err != nil {
		t.Fatalf("click 导入插件: %v", err)
	}
	tt.Frame()
	if !tt.HasText("Canary Source") {
		t.Fatalf("expected Canary Source in review modal, got texts: %v", tt.Texts())
	}
	if err := tt.Focus("review-cfg-feed_url"); err != nil {
		t.Fatalf("focus review-cfg-feed_url: %v", err)
	}
	tt.Type(feedSrv.URL + "/feed")
	if err := tt.Click("确认本机回环风险勾选框"); err != nil {
		t.Fatalf("click loopback confirm for source: %v", err)
	}
	tt.Frame()
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装 for source: %v", err)
	}
	tt.Frame()

	// Run TestConnection and SyncNow on Source.
	if err := tt.Click("plugin-test-connection"); err != nil {
		t.Fatalf("click source testConnection: %v", err)
	}
	tt.Frame()
	if !tt.HasText("连接测试成功") {
		t.Fatalf("expected source testConnection success, texts: %v", tt.Texts())
	}

	if err := tt.Click("plugin-sync-now"); err != nil {
		t.Fatalf("click plugin-sync-now: %v", err)
	}
	tt.Frame()
	if !tt.HasText("新增 1 条") {
		t.Fatalf("expected sync feedback showing 1 committed message, texts: %v", tt.Texts())
	}

	// 5. Tamper Canary Source artifact on disk -> trigger reapproval_required -> verify F7 + Reauthorize UI flow!
	hitsBeforeTamper := feedHits.Load()
	tampered := append(append([]byte(nil), origSourceBytes...), []byte("\n// tampered-ui-test\n")...)
	if err := os.WriteFile(canarySourceFile, tampered, 0o600); err != nil {
		t.Fatalf("tamper canarySourceFile: %v", err)
	}

	// Trigger SyncNow -> detects tamper, enters reapproval_required, 0 new HTTP hits!
	if err := tt.Click("plugin-sync-now"); err != nil {
		t.Fatalf("click plugin-sync-now on tampered source: %v", err)
	}
	tt.Frame()
	if feedHits.Load() != hitsBeforeTamper {
		t.Fatalf("tampered source must not execute HTTP requests")
	}
	if !tt.HasText("待重新授权") || !tt.HasText("重新审阅并授权") {
		t.Fatalf("expected reapproval_required badge & CTA banner, texts: %v", tt.Texts())
	}

	// F7 check: even after restoring exact original bytes, SyncNow via backend MUST still refuse!
	if err := os.WriteFile(canarySourceFile, origSourceBytes, 0o600); err != nil {
		t.Fatalf("restore origSourceBytes: %v", err)
	}
	sourcesList, _ := svc.ListPlugins(ctx, domain.Ptr(domain.PluginKindSource))
	if len(sourcesList) != 1 {
		t.Fatalf("expected 1 source plugin, got %d", len(sourcesList))
	}
	if _, err := svc.SyncPluginNow(ctx, sourcesList[0].InstanceID); err == nil {
		t.Fatalf("F7 violation: SyncPluginNow must stay blocked while reapproval_required even with reverted bytes")
	}
	if feedHits.Load() != hitsBeforeTamper {
		t.Fatalf("F7 violation: HTTP requests fired while reapproval_required")
	}

	// Click "重新审阅并授权" in UI -> review modal shows diff -> confirm -> restored to 正常!
	if err := tt.Click("plugin-reauthorize-btn"); err != nil {
		t.Fatalf("click plugin-reauthorize-btn: %v", err)
	}
	tt.Frame()
	if !tt.HasText("重新审阅权限与制品哈希") {
		t.Fatalf("expected reauthorization review modal, texts: %v", tt.Texts())
	}
	if err := tt.Click("确认本机回环风险勾选框"); err != nil {
		t.Fatalf("click loopback confirm in reauth modal: %v", err)
	}
	tt.Frame()
	if err := tt.Click("确认重新授权"); err != nil {
		t.Fatalf("click 确认重新授权: %v", err)
	}
	tt.Frame()
	if !tt.HasText("制品校验已恢复正常") {
		t.Fatalf("expected reauthorization success banner, texts: %v", tt.Texts())
	}

	// 6. Pause/Resume, Disable/Enable, and Uninstall with secondary confirmation dialog.
	if err := tt.Click("plugin-toggle-paused"); err != nil {
		t.Fatalf("click pause: %v", err)
	}
	tt.Frame()
	if !tt.HasText("已暂停") {
		t.Fatalf("expected 已暂停 status after pause")
	}
	if err := tt.Click("plugin-toggle-paused"); err != nil {
		t.Fatalf("click resume: %v", err)
	}
	tt.Frame()

	if err := tt.Click("plugin-uninstall-btn"); err != nil {
		t.Fatalf("click uninstall: %v", err)
	}
	tt.Frame()
	if !tt.HasText("确认卸载插件") {
		t.Fatalf("expected uninstall secondary confirmation dialog")
	}
	if err := tt.Click("确认卸载插件"); err != nil {
		t.Fatalf("click 确认卸载插件: %v", err)
	}
	tt.Frame()
	if remaining, _ := svc.ListPlugins(ctx, domain.Ptr(domain.PluginKindSource)); len(remaining) != 0 {
		t.Fatalf("expected source uninstalled, got %d remaining", len(remaining))
	}

	assertNoForbiddenInternalCopy(t, tt, tokVal, hmacVal, newTokVal)
	assertReactiveHygiene(t, tt)
}

func TestPR4cManifestDrivenDynamicSchemaFieldTypes(t *testing.T) {
	// Verify the config form dynamically supports string, integer, boolean, enum, and string_array
	// purely from manifest config_schema with zero hardcoded business field assumptions.
	dir := t.TempDir()
	pluginFile := filepath.Join(dir, "schema-rich.ts")
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.schema-rich",
  "name": "Schema Rich Plugin",
  "version": "2.1.0",
  "role": "source",
  "entry": "schema-rich.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "hosts": ["api.example.com"]
    }
  },
  "config_schema": {
    "type": "object",
    "required": ["endpoint_tag", "batch_size"],
    "properties": {
      "endpoint_tag": { "type": "string", "title": "端点标签" },
      "batch_size": { "type": "integer", "title": "每批拉取上限", "default": 25 },
      "include_archived": { "type": "boolean", "title": "包含已归档条目", "default": false },
      "sort_mode": { "type": "string", "title": "排序策略", "enum": ["newest", "oldest"], "default": "newest" },
      "watch_paths": { "type": "array", "title": "监听路径列表", "items": { "type": "string" } }
    }
  }
}
*/
export async function sync() { return { committed: 0 }; }
`
	if err := os.WriteFile(pluginFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write pluginFile: %v", err)
	}

	svc := newPR4cTestAppService(t, nil)
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		PickPluginFile: func() (string, error) { return pluginFile, nil },
	}), 1280, 800)

	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if err := tt.Click("选择本地插件文件"); err != nil {
		t.Fatalf("click 选择本地插件文件: %v", err)
	}
	tt.Frame()

	// Fill string, integer, boolean, enum, and string_array fields in review modal.
	scrollAreaDown(t, tt, "plugin-review-scroll", 500)
	if err := tt.Focus("review-cfg-endpoint_tag"); err != nil {
		t.Fatalf("focus endpoint_tag: %v", err)
	}
	tt.Type("alpha-stream")
	if err := tt.Focus("review-cfg-batch_size"); err != nil {
		t.Fatalf("focus batch_size: %v", err)
	}
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Type("40")
	scrollAreaDown(t, tt, "plugin-review-scroll", 400)
	if err := tt.Click("review-cfg-include_archived"); err != nil {
		t.Fatalf("toggle include_archived: %v", err)
	}
	if err := tt.Click("review-cfg-sort_mode-oldest"); err != nil {
		t.Fatalf("select enum oldest: %v", err)
	}
	scrollAreaDown(t, tt, "plugin-review-scroll", 300)
	if err := tt.Focus("review-cfg-watch_paths"); err != nil {
		t.Fatalf("focus watch_paths: %v", err)
	}
	tt.Type("/v1/news\n/v1/releases")
	tt.Frame()

	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	tt.Frame()

	list, err := svc.ListPlugins(context.Background(), nil)
	if err != nil || len(list) != 1 {
		t.Fatalf("expected 1 installed plugin, got %d (err=%v)", len(list), err)
	}
	cfg := decodePluginConfigMap(list[0].ConfigJSON)
	if cfg["endpoint_tag"] != "alpha-stream" {
		t.Errorf("endpoint_tag = %v, want alpha-stream", cfg["endpoint_tag"])
	}
	if cfg["batch_size"] != float64(40) {
		t.Errorf("batch_size = %v (%T), want 40", cfg["batch_size"], cfg["batch_size"])
	}
	if cfg["include_archived"] != true {
		t.Errorf("include_archived = %v, want true", cfg["include_archived"])
	}
	if cfg["sort_mode"] != "oldest" {
		t.Errorf("sort_mode = %v, want oldest", cfg["sort_mode"])
	}
	pathsRaw, ok := cfg["watch_paths"].([]any)
	if !ok || len(pathsRaw) != 2 || pathsRaw[0] != "/v1/news" || pathsRaw[1] != "/v1/releases" {
		t.Errorf("watch_paths = %#v, want [/v1/news /v1/releases]", cfg["watch_paths"])
	}

	assertReactiveHygiene(t, tt)
}

func TestPR4cExternalMCPSettingsFullLifecycleMaskCopyRotateAndRevoke(t *testing.T) {
	svc := newPR4cTestAppService(t, nil)
	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	if err := tt.Click("nav-MCP 接入"); err != nil {
		t.Fatalf("click nav-MCP 接入: %v", err)
	}
	tt.Frame()

	// 1. Default OFF + non-loopback host rejected clearly.
	if !tt.HasText("已关闭") || svc.MCPStatus().Enabled {
		t.Fatalf("expected MCP disabled by default")
	}
	if err := tt.Focus("mcp-host-input"); err != nil {
		t.Fatalf("focus mcp-host-input: %v", err)
	}
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Type("0.0.0.0")
	if err := tt.Click("mcp-toggle-btn"); err != nil {
		t.Fatalf("click mcp-toggle-btn with 0.0.0.0: %v", err)
	}
	tt.Frame()
	if svc.MCPStatus().Enabled || !tt.HasText("已拦截非本地回环地址") {
		t.Fatalf("non-loopback host 0.0.0.0 must be intercepted, texts: %v", tt.Texts())
	}

	// 2. Enable on 127.0.0.1 with ephemeral port 0.
	if err := tt.Focus("mcp-host-input"); err != nil {
		t.Fatalf("focus mcp-host-input: %v", err)
	}
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Type("127.0.0.1")
	if err := tt.Click("mcp-toggle-btn"); err != nil {
		t.Fatalf("click mcp-toggle-btn to enable: %v", err)
	}
	tt.Frame()

	st := svc.MCPStatus()
	if !st.Enabled || st.Endpoint == "" {
		t.Fatalf("expected MCP enabled with endpoint, got %+v", st)
	}
	tok1, err := svc.MCP().Token()
	if err != nil || len(tok1) < 43 {
		t.Fatalf("expected >=256-bit bearer token, got len=%d err=%v", len(tok1), err)
	}

	// 3. Token MUST be masked by default (zero plaintext in rendered text).
	if !tt.HasText(maskedMCPTokenDisplay) {
		t.Fatalf("expected masked token display by default")
	}
	assertNoForbiddenInternalCopy(t, tt, tok1)

	// Explicitly toggle reveal -> token visible -> toggle hide -> masked again.
	if err := tt.Click("临时显示"); err != nil {
		t.Fatalf("click reveal token: %v", err)
	}
	tt.Frame()
	if !tt.HasText(tok1) {
		t.Fatalf("expected token visible after explicit reveal")
	}
	if err := tt.Click("隐藏令牌"); err != nil {
		t.Fatalf("click hide token: %v", err)
	}
	tt.Frame()
	assertNoForbiddenInternalCopy(t, tt, tok1)

	// 4. One-click copy config writes valid JSON with endpoint + Authorization Bearer header to clipboard.
	if err := tt.Click("mcp-copy-config-btn"); err != nil {
		t.Fatalf("click copy config: %v", err)
	}
	tt.Frame()
	copied := tt.Clipboard()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(copied), &parsed); err != nil {
		t.Fatalf("copied MCP config is not valid JSON: %v (raw=%q)", err, copied)
	}
	if !strings.Contains(copied, st.Endpoint) || !strings.Contains(copied, "Bearer "+tok1) {
		t.Fatalf("copied MCP config missing endpoint or bearer token: %s", copied)
	}

	// 5. Establish a real HTTP MCP session with tok1, then rotate token via UI -> old session MUST get 401!
	initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test-client","version":"1.0.0"}}}`)
	req, _ := http.NewRequest(http.MethodPost, st.Endpoint, bytes.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+tok1)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("MCP initialize request: %v", err)
	}
	sessionID := resp.Header.Get("Mcp-Session-Id")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || sessionID == "" {
		t.Fatalf("expected 200 + Mcp-Session-Id on initialize, got status=%d sid=%q", resp.StatusCode, sessionID)
	}

	if err := tt.Click("mcp-rotate-token-btn"); err != nil {
		t.Fatalf("click rotate token: %v", err)
	}
	tt.Frame()
	if !tt.HasText("确认轮换外部 MCP 令牌") {
		t.Fatalf("expected rotate confirmation dialog")
	}
	if err := tt.Click("确认轮换令牌"); err != nil {
		t.Fatalf("click confirm rotate: %v", err)
	}
	tt.Frame()

	tok2, err := svc.MCP().Token()
	if err != nil || tok2 == tok1 {
		t.Fatalf("expected rotated token distinct from tok1")
	}

	// Old token + old session MUST return HTTP 401 immediately!
	reqOld, _ := http.NewRequest(http.MethodPost, st.Endpoint, bytes.NewReader(initBody))
	reqOld.Header.Set("Content-Type", "application/json")
	reqOld.Header.Set("Authorization", "Bearer "+tok1)
	reqOld.Header.Set("Mcp-Session-Id", sessionID)
	respOld, err := http.DefaultClient.Do(reqOld)
	if err != nil {
		t.Fatalf("post-rotate old token request: %v", err)
	}
	_ = respOld.Body.Close()
	if respOld.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for old token/session after UI rotation, got %d", respOld.StatusCode)
	}

	// New token + old session MUST ALSO return HTTP 401 (revoked session)!
	reqOldSid, _ := http.NewRequest(http.MethodPost, st.Endpoint, bytes.NewReader(initBody))
	reqOldSid.Header.Set("Content-Type", "application/json")
	reqOldSid.Header.Set("Authorization", "Bearer "+tok2)
	reqOldSid.Header.Set("Mcp-Session-Id", sessionID)
	respOldSid, err := http.DefaultClient.Do(reqOldSid)
	if err != nil {
		t.Fatalf("post-rotate old session request: %v", err)
	}
	_ = respOldSid.Body.Close()
	if respOldSid.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked old session with new token, got %d", respOldSid.StatusCode)
	}

	// 6. Disable MCP -> returns to 已关闭.
	if err := tt.Click("关闭外部 MCP"); err != nil {
		t.Fatalf("click disable MCP: %v", err)
	}
	tt.Frame()
	if svc.MCPStatus().Enabled || !tt.HasText("已关闭") {
		t.Fatalf("expected MCP disabled after toggle off")
	}

	assertNoForbiddenInternalCopy(t, tt, tok1, tok2)
	assertReactiveHygiene(t, tt)
}

func TestPR4cGeneralSettingsAutostartRequiresApprovalDataDirAndDiagnosticsRedaction(t *testing.T) {
	ctx := context.Background()
	auto := &controllableAutostart{requiresApproval: true}
	svc := newPR4cTestAppService(t, auto)

	// Install a plugin with a secret that fails with secret in error path to test Diagnostics redaction.
	secretVal := randomTestSecret(t, "diag_sec")
	dir := t.TempDir()
	pluginFile := filepath.Join(dir, "diag-src.ts")
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.diag-src",
  "name": "Diag Canary",
  "version": "1.0.0",
  "role": "source",
  "entry": "diag-src.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": { "hosts": ["api.example.com"] },
    "secrets": ["api_token"]
  }
}
*/
export async function testConnection() {
  host.log("warn", "probe note for postperch://inbox request_id=abc");
  return { ok: true };
}
export async function sync() { return { committed: 0 }; }
`
	if err := os.WriteFile(pluginFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write diag plugin: %v", err)
	}
	prev, err := svc.PreviewPlugin(pluginFile, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "diag-inst-1",
		ArtifactPath:           pluginFile,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Secrets:                map[string]string{"api_token": secretVal},
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}
	if _, err := svc.TestPluginConnection(ctx, inst.InstanceID); err != nil {
		t.Fatalf("TestPluginConnection: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 900, 600)

	// 1. General Settings: Autostart RequiresApproval -> System Settings approval -> Refresh -> Enabled -> Disabled.
	if err := tt.Click("nav-通用设置"); err != nil {
		t.Fatalf("click nav-通用设置: %v", err)
	}
	tt.Frame()

	if !tt.HasText("0.0.1-dev.0") || !tt.HasText(svc.Paths().DataDir) || !tt.HasText("关闭窗口常驻菜单栏") {
		t.Fatalf("general settings missing version, data dir, or tray explanation: %v", tt.Texts())
	}

	// Copy data dir path.
	if err := tt.Click("general-copy-datadir-btn"); err != nil {
		t.Fatalf("click general-copy-datadir-btn: %v", err)
	}
	tt.Frame()
	if got := tt.Clipboard(); got != svc.Paths().DataDir {
		t.Fatalf("copied dataDir = %q, want %q", got, svc.Paths().DataDir)
	}

	// Enable autostart -> enters RequiresApproval pending state!
	if err := tt.Click("开启自启"); err != nil {
		t.Fatalf("click 开启自启: %v", err)
	}
	tt.Frame()
	if !tt.HasText("待系统设置批准") || !tt.HasText("系统设置 → 通用 → 登录项") {
		t.Fatalf("expected RequiresApproval badge & guidance, texts: %v", tt.Texts())
	}

	// Simulate user approving in macOS System Settings, then click Refresh.
	auto.mu.Lock()
	auto.enabled = true
	auto.requiresApproval = false
	auto.mu.Unlock()

	if err := tt.Click("autostart-refresh-btn"); err != nil {
		t.Fatalf("click autostart-refresh-btn: %v", err)
	}
	tt.Frame()
	if !tt.HasText("已开启") {
		t.Fatalf("expected 已开启 after approval & refresh, texts: %v", tt.Texts())
	}

	// Disable autostart -> 已关闭.
	if err := tt.Click("关闭自启"); err != nil {
		t.Fatalf("click 关闭自启: %v", err)
	}
	tt.Frame()
	if !tt.HasText("已关闭") {
		t.Fatalf("expected 已关闭 after disabling autostart")
	}

	// Responsive 900x600 bounds verification on General Settings.
	assertElementFitsWithinViewport(t, tt, "nav-pane", 900, 600)
	assertElementFitsWithinViewport(t, tt, "general-settings-workspace", 900, 600)

	// 2. Runtime Diagnostics: health summary + F17 bounded runs + zero secret/internal URI leaks!
	if err := tt.Click("nav-运行诊断"); err != nil {
		t.Fatalf("click nav-运行诊断: %v", err)
	}
	tt.Frame()

	if !tt.HasText("核心运行健康摘要") || !tt.HasText("v0.0.1-dev.0") || !tt.HasText("v2") || !tt.HasText("Diag Canary") || !tt.HasText("连接测试") {
		t.Fatalf("diagnostics missing expected health or run records, texts: %v", tt.Texts())
	}
	assertNoForbiddenInternalCopy(t, tt, secretVal)
	assertElementFitsWithinViewport(t, tt, "nav-pane", 900, 600)
	assertElementFitsWithinViewport(t, tt, "diagnostics-workspace", 900, 600)
	assertReactiveHygiene(t, tt)
}

func TestPR4cTrayModelLiveLinkageCallbacksAndZeroHandleLeak(t *testing.T) {
	ctx := context.Background()

	var syncHits atomic.Int32
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		syncHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[],"next_delay_ms":60000}`))
	}))
	defer feedSrv.Close()

	svc := newPR4cTestAppService(t, nil)
	baseBusSubs := svc.EventBus().SubscriptionCount()

	nav := NewShellNavigator()
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		Navigator: nav,
	}), 1280, 800)

	busSubsBeforeTray := svc.EventBus().SubscriptionCount()

	var (
		updateCount atomic.Int32
		quitCalled  atomic.Bool
	)
	trayCtrl := NewTrayController(svc, TrayActionCallbacks{
		OpenInbox:    func() { nav.Navigate(SectionInbox) },
		OpenSettings: func() { nav.Navigate(SectionPlugins) },
		SyncAllSources: func() {
			_ = svc.SyncAllEnabledSources(ctx)
		},
		ToggleSourcePaused: func(instanceID string, paused bool) {
			_, _ = svc.SetPluginPaused(ctx, instanceID, paused)
		},
		SyncSourceNow: func(instanceID string) {
			_, _ = svc.SyncPluginNow(ctx, instanceID)
		},
		Quit: func() {
			quitCalled.Store(true)
		},
	}, func(_ TraySnapshot, _ []*mygo.MenuItem) {
		updateCount.Add(1)
	})

	if svc.EventBus().SubscriptionCount() != busSubsBeforeTray+1 {
		t.Fatalf("expected tray controller to add 1 EventBus sub, got %d vs %d", svc.EventBus().SubscriptionCount(), busSubsBeforeTray)
	}

	// 1. Fresh state: 0 sources -> SyncAll disabled, health normal, MCP disabled.
	snap, items := trayCtrl.Snapshot()
	if snap.Health != TrayHealthNormal || snap.HealthLabel != "运行状态：正常" || snap.EnabledRunnableSources != 0 {
		t.Fatalf("unexpected initial tray snapshot: %+v", snap)
	}
	syncAllItem := findMenuItemByID(items, "sync-all-sources")
	if syncAllItem == nil || !syncAllItem.Disabled {
		t.Fatalf("expected sync-all-sources disabled when 0 sources installed")
	}

	// 2. Install Canary Source -> Tray reactively rebuilds with source submenu and enabled SyncAll!
	srcPath := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	prev, err := svc.PreviewPlugin(srcPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "tray-src-1",
		DisplayName:            "Tray Canary Source",
		ArtifactPath:           srcPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 map[string]any{"feed_url": feedSrv.URL + "/feed"},
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	snap, items = trayCtrl.Snapshot()
	if snap.EnabledRunnableSources != 1 || len(snap.Sources) != 1 {
		t.Fatalf("expected 1 runnable source in tray, got %+v", snap)
	}
	syncAllItem = findMenuItemByID(items, "sync-all-sources")
	if syncAllItem == nil || syncAllItem.Disabled {
		t.Fatalf("expected sync-all-sources enabled after installing source")
	}

	// Click "立即同步全部已启用来源" -> executes SyncAllEnabledSources!
	syncAllItem.Click(syncAllItem, nil)
	if syncHits.Load() < 1 {
		t.Fatalf("expected SyncAllSources callback to run source sync, hits=%d", syncHits.Load())
	}

	// Click source submenu "暂停同步" -> pauses source & updates label to "恢复同步"!
	srcMenu := findMenuItemByID(items, "source-"+inst.InstanceID)
	if srcMenu == nil {
		t.Fatalf("expected source submenu item for %s", inst.InstanceID)
	}
	pauseItem := findMenuItemByID(srcMenu.Submenu, "source-pause-"+inst.InstanceID)
	if pauseItem == nil || pauseItem.Label != "暂停同步" {
		t.Fatalf("expected 暂停同步 item, got %+v", pauseItem)
	}
	pauseItem.Click(pauseItem, nil)

	snap, items = trayCtrl.Snapshot()
	if len(snap.Sources) != 1 || !snap.Sources[0].Paused || snap.EnabledRunnableSources != 0 {
		t.Fatalf("expected source paused in tray snapshot, got %+v", snap)
	}
	srcMenu = findMenuItemByID(items, "source-"+inst.InstanceID)
	resumeItem := findMenuItemByID(srcMenu.Submenu, "source-pause-"+inst.InstanceID)
	if resumeItem == nil || resumeItem.Label != "恢复同步" {
		t.Fatalf("expected 恢复同步 item after pause, got %+v", resumeItem)
	}
	resumeItem.Click(resumeItem, nil)

	// 3. Click "设置" & "打开 PostPerch 收件箱" -> ShellNavigator switches MainView sections!
	settingsItem := findMenuItemByID(items, "open-settings")
	settingsItem.Click(settingsItem, nil)
	tt.Frame()
	if !tt.HasText("插件管理") || !tt.HasText("Tray Canary Source") {
		t.Fatalf("expected tray 设置 to navigate main view to plugins section")
	}

	openInboxItem := findMenuItemByID(items, "open-inbox")
	openInboxItem.Click(openInboxItem, nil)
	tt.Frame()
	if !tt.HasText("待分拣") || !tt.HasText("已载入 0 条") {
		t.Fatalf("expected tray 打开 PostPerch 收件箱 to navigate back to inbox")
	}

	// 4. Enable MCP -> tray reflects enabled status without leaking token!
	if _, err := svc.EnableMCP(ctx, mcpserver.EnableOptions{Host: "127.0.0.1"}); err != nil {
		t.Fatalf("EnableMCP: %v", err)
	}
	tok, _ := svc.MCP().Token()
	snap, _ = trayCtrl.Snapshot()
	if !strings.Contains(snap.MCPLabel, "外部 MCP：已开启") || strings.Contains(snap.MCPLabel, tok) {
		t.Fatalf("unexpected tray MCP label: %q", snap.MCPLabel)
	}

	// 5. Tamper artifact & run -> tray health becomes "待重新授权"!
	if err := os.WriteFile(srcPath, []byte("// broken-tamper"), 0o600); err != nil {
		t.Fatalf("tamper srcPath: %v", err)
	}
	_, _ = svc.SyncPluginNow(ctx, inst.InstanceID)
	snap, _ = trayCtrl.Snapshot()
	if snap.Health != TrayHealthReapprovalRequired || snap.HealthLabel != "运行状态：待重新授权" {
		t.Fatalf("expected tray health reapproval_required, got %+v", snap)
	}

	// 6. Click Quit callback.
	quitItem := findMenuItemByID(items, "quit-app")
	quitItem.Click(quitItem, nil)
	if !quitCalled.Load() {
		t.Fatalf("expected quit callback invoked")
	}

	// 7. Close TrayController -> ZERO subscription leaks and ZERO callbacks after Close!
	trayCtrl.Close()
	if svc.EventBus().SubscriptionCount() != busSubsBeforeTray {
		t.Fatalf("tray Close leaked EventBus subscription: got %d, want %d (base=%d)", svc.EventBus().SubscriptionCount(), busSubsBeforeTray, baseBusSubs)
	}
	countAfterClose := updateCount.Load()
	_ = svc.DisableMCP(ctx)
	if updateCount.Load() != countAfterClose {
		t.Fatalf("closed TrayController received unexpected callback after Close")
	}

	assertReactiveHygiene(t, tt)
}

func findMenuItemByID(items []*mygo.MenuItem, id string) *mygo.MenuItem {
	for _, it := range items {
		if it != nil && it.ID == id {
			return it
		}
	}
	return nil
}

// TestPR4cCaptureVisualScreenshots renders the 4 required PR-4c visual verification screenshots
// into POSTPERCH_CAPTURE_SCREENSHOTS_DIR when that environment variable is set (never committed to Git).
func TestPR4cCaptureVisualScreenshots(t *testing.T) {
	outDir := strings.TrimSpace(os.Getenv("POSTPERCH_CAPTURE_SCREENSHOTS_DIR"))
	if outDir == "" {
		t.Skip("set POSTPERCH_CAPTURE_SCREENSHOTS_DIR to capture PR-4c visual screenshots")
	}
	ctx := context.Background()

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"external_id":"vis-1","kind":"article","title":"Canary Digest","content":"Sample body","content_type":"text/plain"}],"next_delay_ms":60000}`))
	}))
	defer feedSrv.Close()

	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	srcPath := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	tgtPath := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	origSrc, _ := os.ReadFile(srcPath)

	auto := &controllableAutostart{requiresApproval: true}
	svc := newPR4cTestAppService(t, auto)

	// Seed Canary Source & Canary Target so screenshot 1 shows both, with Target selected (showing dynamic config + write-only secrets)
	// and Source in reapproval_required state (showing amber badge in list & nav!).
	srcPrev, err := svc.PreviewPlugin(srcPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(src): %v", err)
	}
	srcInst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "canary-src-vis",
		DisplayName:            "Canary Source",
		ArtifactPath:           srcPath,
		ExpectedArtifactSHA256: srcPrev.ArtifactSHA256,
		ExpectedManifestHash:   srcPrev.ManifestHash,
		Config:                 map[string]any{"feed_url": feedSrv.URL + "/feed"},
	})
	if err != nil {
		t.Fatalf("InstallPlugin(src): %v", err)
	}
	_, _ = svc.SyncPluginNow(ctx, srcInst.InstanceID)

	tgtPrev, err := svc.PreviewPlugin(tgtPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(tgt): %v", err)
	}
	tgtInst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "canary-tgt-vis",
		DisplayName:            "Canary Target",
		ArtifactPath:           tgtPath,
		ExpectedArtifactSHA256: tgtPrev.ArtifactSHA256,
		ExpectedManifestHash:   tgtPrev.ManifestHash,
		Config:                 map[string]any{"webhook_url": webhookSrv.URL + "/hook"},
		Secrets:                map[string]string{"webhook_token": randomTestSecret(t, "tok")},
		TargetID:               "canary-webhook",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      3,
	})
	if err != nil {
		t.Fatalf("InstallPlugin(tgt): %v", err)
	}
	_, _ = svc.TestPluginConnection(ctx, tgtInst.InstanceID)

	// Tamper Canary Source so it enters reapproval_required while Canary Target stays healthy!
	_ = os.WriteFile(srcPath, append(append([]byte(nil), origSrc...), []byte("\n// tampered\n")...), 0o600)
	_, _ = svc.SyncPluginNow(ctx, srcInst.InstanceID)

	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		PickPluginFile: func() (string, error) { return tgtPath, nil },
	}), 1280, 800)

	// Screenshot 1: 1280x800 Plugins Management page (Canary Source reapproval_required + Canary Target dynamic config + write-only secrets)
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if err := tt.Click("plugin-row-" + tgtInst.InstanceID); err != nil {
		t.Fatalf("select target row: %v", err)
	}
	tt.Frame()
	savePNG(t, filepath.Join(outDir, "pr4c-1-plugins-1280x800.png"), tt.Image())

	// Screenshot 2: 1280x800 Static Manifest Permission Review Import Dialog
	if err := tt.Click("导入插件"); err != nil {
		t.Fatalf("click 导入插件: %v", err)
	}
	tt.Frame()
	savePNG(t, filepath.Join(outDir, "pr4c-2-review-dialog-1280x800.png"), tt.Image())
	if err := tt.Click("取消插件授权"); err != nil {
		t.Fatalf("close review dialog: %v", err)
	}
	tt.Frame()

	// Screenshot 3: 1280x800 External MCP Settings (enabled + masked token + rotate & copy config)
	if err := tt.Click("nav-MCP 接入"); err != nil {
		t.Fatalf("click nav-MCP 接入: %v", err)
	}
	tt.Frame()
	if err := tt.Click("开启外部 MCP"); err != nil {
		t.Fatalf("enable MCP: %v", err)
	}
	tt.Frame()
	savePNG(t, filepath.Join(outDir, "pr4c-3-mcp-settings-1280x800.png"), tt.Image())

	// Screenshot 4: 900x600 General Settings (with RequiresApproval state) + Diagnostics narrow viewport check
	tt.Resize(900, 600)
	tt.Frame()
	if err := tt.Click("nav-通用设置"); err != nil {
		t.Fatalf("click nav-通用设置: %v", err)
	}
	tt.Frame()
	if err := tt.Click("开启自启"); err != nil {
		t.Fatalf("trigger RequiresApproval: %v", err)
	}
	tt.Frame()
	savePNG(t, filepath.Join(outDir, "pr4c-4-general-900x600.png"), tt.Image())

	// Also capture 900x600 Diagnostics for complete visual verification of both pages at narrow width!
	if err := tt.Click("nav-运行诊断"); err != nil {
		t.Fatalf("click nav-运行诊断: %v", err)
	}
	tt.Frame()
	savePNG(t, filepath.Join(outDir, "pr4c-4b-diagnostics-900x600.png"), tt.Image())

	assertReactiveHygiene(t, tt)
}
