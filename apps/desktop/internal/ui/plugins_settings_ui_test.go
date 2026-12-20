package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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
	waitForInboxIdle(t, tt, nil)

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
	if !waitForUIText(tt, "连接测试成功", 3*time.Second) || webhookHits.Load() == 0 {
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
	waitForInboxIdle(t, tt, nil)

	// Run TestConnection and SyncNow on Source.
	if err := tt.Click("plugin-test-connection"); err != nil {
		t.Fatalf("click source testConnection: %v", err)
	}
	if !waitForUIText(tt, "连接测试成功", 3*time.Second) {
		t.Fatalf("expected source testConnection success, texts: %v", tt.Texts())
	}

	if err := tt.Click("plugin-sync-now"); err != nil {
		t.Fatalf("click plugin-sync-now: %v", err)
	}
	if !waitForUIText(tt, "新增 1 条", 3*time.Second) {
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
	if !waitForUIText(tt, "重新审阅并授权", 3*time.Second) {
		t.Fatalf("expected reapproval_required badge & CTA banner, texts: %v", tt.Texts())
	}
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
	waitForInboxIdle(t, tt, nil)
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
	waitForInboxIdle(t, tt, nil)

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
	waitForInboxIdle(t, tt, nil)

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
	if !waitForUIText(tt, "令牌已轮换", 3*time.Second) {
		t.Fatalf("timed out waiting for async MCP token rotation to complete; texts=%v", tt.Texts())
	}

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
	if !waitForUIText(tt, "外部 MCP 服务已关闭", 3*time.Second) {
		t.Fatalf("timed out waiting for async MCP disable; texts=%v", tt.Texts())
	}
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

	if !tt.HasText("核心运行健康摘要") || !tt.HasText("v0.0.1-dev.0") || !tt.HasText(fmt.Sprintf("v%d", svc.SchemaVersion())) || !tt.HasText("Diag Canary") || !tt.HasText("连接测试") {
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

	snap, items = waitForTraySnapshot(t, trayCtrl, 2*time.Second, func(s TraySnapshot) bool {
		return s.EnabledRunnableSources == 1 && len(s.Sources) == 1
	})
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

	snap, items = waitForTraySnapshot(t, trayCtrl, 2*time.Second, func(s TraySnapshot) bool {
		return len(s.Sources) == 1 && s.Sources[0].Paused && s.EnabledRunnableSources == 0
	})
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
	snap, _ = waitForTraySnapshot(t, trayCtrl, 2*time.Second, func(s TraySnapshot) bool {
		return strings.Contains(s.MCPLabel, "外部 MCP：已开启")
	})
	if !strings.Contains(snap.MCPLabel, "外部 MCP：已开启") || strings.Contains(snap.MCPLabel, tok) {
		t.Fatalf("unexpected tray MCP label: %q", snap.MCPLabel)
	}

	// 5. Tamper artifact & run -> tray health becomes "待重新授权"!
	if err := os.WriteFile(srcPath, []byte("// broken-tamper"), 0o600); err != nil {
		t.Fatalf("tamper srcPath: %v", err)
	}
	_, _ = svc.SyncPluginNow(ctx, inst.InstanceID)
	snap, _ = waitForTraySnapshot(t, trayCtrl, 2*time.Second, func(s TraySnapshot) bool {
		return s.Health == TrayHealthReapprovalRequired
	})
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

func waitForUIText(tt *mygoui.Tester, substr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		tt.Frame()
		if tt.HasText(substr) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func waitForTraySnapshot(
	t *testing.T,
	ctrl *TrayController,
	timeout time.Duration,
	cond func(TraySnapshot) bool,
) (TraySnapshot, []*mygo.MenuItem) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		snap, items := ctrl.Snapshot()
		if cond(snap) {
			return snap, items
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for tray snapshot condition; last=%+v", snap)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func writeCustomAuthBindingPlugin(t *testing.T, dir, fileName, version, pathPrefix string, disallowQueryExact bool, allowedQuery []string) string {
	t.Helper()
	allowedJSON, err := json.Marshal(allowedQuery)
	if err != nil {
		t.Fatalf("marshal allowedQuery: %v", err)
	}
	src := fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "r2.authbinding.probe",
  "name": "R2 AuthBinding Probe",
  "version": %q,
  "role": "source",
  "entry": %q,
  "entry_lang": "ts",
  "exports": ["sync", "testConnection"],
  "permissions": {
    "network": {
      "hosts": ["api.example.com"],
      "derive_hosts_from_config": ["api_url"],
      "allow_public_redirects": false,
      "allow_loopback_config": true
    },
    "secrets": ["api_key"],
    "auth_bindings": [
      {
        "secret_ref": "api_key",
        "scheme": "https",
        "host": "api.example.com",
        "port": "443",
        "methods": ["GET", "POST"],
        "path_prefixes": [%q],
        "exact_paths": ["/health"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}",
        "allowed_query_params": %s,
        "disallow_query_on_exact": %t
      },
      {
        "secret_ref": "api_key",
        "from_config_key": "api_url",
        "methods": ["GET"],
        "header_name": "X-Api-Key",
        "header_template": "{{secret}}",
        "disallow_query_on_exact": true
      }
    ]
  },
  "config_schema": {
    "type": "object",
    "required": ["api_url"],
    "properties": {
      "api_url": {
        "type": "string",
        "format": "uri",
        "title": "API 地址"
      }
    }
  },
  "limits": {
    "run_timeout_ms": 15000,
    "memory_limit_bytes": 33554432,
    "max_response_bytes": 4194304,
    "max_return_bytes": 2097152
  }
}
*/
export async function sync(_ctx: Record<string, unknown>) {
  return { items: [], next_delay_ms: 60000 };
}
export async function testConnection(_ctx: Record<string, unknown>) {
  return { ok: true, status: 200 };
}
`, version, fileName, pathPrefix, string(allowedJSON), disallowQueryExact)
	path := filepath.Join(dir, fileName)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("writeCustomAuthBindingPlugin: %v", err)
	}
	return path
}

// TestPR4cR2AuthBindingsFullFiveTupleReviewAndReauthDiff verifies R2:
// Static permission review & reauthorization modals render the full normalized 5-tuple
// AuthBinding details and detect AuthBindings-only changes (path_prefixes / query rules)
// rather than falsely reporting "静态权限范围未扩大".
func TestPR4cR2AuthBindingsFullFiveTupleReviewAndReauthDiff(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	pluginFile := writeCustomAuthBindingPlugin(t, dir, "probe-source.ts", "1.0.0", "/v1/feed", true, []string{"cursor"})

	svc := newPR4cTestAppService(t, nil)
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		PickPluginFile: func() (string, error) { return pluginFile, nil },
	}), 1280, 800)

	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()

	// 1. Open install review modal and verify full 5-tuple details are rendered!
	if err := tt.Click("选择本地插件文件"); err != nil {
		t.Fatalf("click 选择本地插件文件: %v", err)
	}
	tt.Frame()
	scrollAreaDown(t, tt, "plugin-review-scroll", 250)
	for _, want := range []string{
		"五元组凭据注入规则",
		"凭据=api_key",
		"目标=https://api.example.com:443",
		"方法=GET/POST",
		"精确路径=/health（禁止查询参数）",
		"路径前缀=/v1/feed",
		"允许查询参数=cursor",
		"请求头=Authorization: Bearer {{secret}}",
		"目标=配置派生(api_url)",
		"请求头=X-Api-Key: {{secret}}",
	} {
		if !tt.HasText(want) {
			t.Fatalf("R2 install review missing %q; got texts: %v", want, tt.Texts())
		}
	}

	// Fill config + secret + loopback confirm and install.
	if err := tt.Focus("review-cfg-api_url"); err != nil {
		t.Fatalf("focus review-cfg-api_url: %v", err)
	}
	tt.Type("http://127.0.0.1:18080/v1/feed")
	if err := tt.Focus("review-secret-api_key"); err != nil {
		t.Fatalf("focus review-secret-api_key: %v", err)
	}
	tt.Type(randomTestSecret(t, "r2_key"))
	if err := tt.Click("确认本机回环风险勾选框"); err != nil {
		t.Fatalf("click loopback confirm: %v", err)
	}
	tt.Frame()
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	// 2. Modify ONLY AuthBindings (same version 1.0.0; only path_prefixes & query rules changed) on disk!
	_ = writeCustomAuthBindingPlugin(t, dir, "probe-source.ts", "1.0.0", "/v2/admin", false, []string{"cursor", "limit"})

	// Trigger tamper detection so instance enters reapproval_required.
	list, err := svc.ListPlugins(ctx, domain.Ptr(domain.PluginKindSource))
	if err != nil || len(list) != 1 {
		t.Fatalf("ListPlugins: %v (len=%d)", err, len(list))
	}
	_, _ = svc.SyncPluginNow(ctx, list[0].InstanceID)
	if !waitForUIText(tt, "重新审阅并授权", 3*time.Second) {
		t.Fatalf("expected reapproval_required CTA after auth_binding tamper, texts: %v", tt.Texts())
	}

	// 3. Open reauthorization modal and assert AuthBindings change + current config resolved targets are explicitly shown!
	if err := tt.Click("plugin-reauthorize-btn"); err != nil {
		t.Fatalf("click plugin-reauthorize-btn: %v", err)
	}
	tt.Frame()
	scrollAreaDown(t, tt, "plugin-review-scroll", 180)
	if tt.HasText("静态权限范围未扩大") {
		t.Fatalf("R2 violation: AuthBindings-only change must NEVER report 静态权限范围未扩大; texts=%v", tt.Texts())
	}
	for _, want := range []string{
		"新增凭据注入规则：",
		"移除凭据注入规则：",
		"路径前缀=/v2/admin",
		"路径前缀=/v1/feed",
		"允许查询参数=cursor, limit",
		"按当前配置解析的实际派生目标",
		"127.0.0.1:18080",
	} {
		if !tt.HasText(want) {
			t.Fatalf("R2 reauth diff missing %q; got texts: %v", want, tt.Texts())
		}
	}

	assertReactiveHygiene(t, tt)
}

// TestPR4cR3DerivedHostApprovalBoundToFingerprintResetOnAddressB verifies R3:
// Checking "确认授权派生地址" for address A binds approval to address A's derived diff fingerprint;
// editing the field to address B immediately clears the checkbox and blocks saving until re-checked.
func TestPR4cR3DerivedHostApprovalBoundToFingerprintResetOnAddressB(t *testing.T) {
	ctx := context.Background()
	srvInitial := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srvInitial.Close()
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srvB.Close()

	svc := newPR4cTestAppService(t, nil)
	tgtPath := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	prev, err := svc.PreviewPlugin(tgtPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "r3-target",
		DisplayName:            "R3 Target",
		ArtifactPath:           tgtPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 map[string]any{"webhook_url": srvInitial.URL + "/init"},
		Secrets:                map[string]string{"webhook_token": randomTestSecret(t, "r3_tok")},
		TargetID:               "r3-webhook",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      3,
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()

	// Step 1: Change webhook_url to Address A and check derived-host approval checkbox.
	if err := tt.Focus("cfg-field-webhook_url"); err != nil {
		t.Fatalf("focus cfg-field-webhook_url: %v", err)
	}
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Type(srvA.URL + "/hook-a")
	tt.Frame()
	if !tt.HasText("配置变更派生出新的访问目标") {
		t.Fatalf("expected derived target prompt for address A")
	}
	if err := tt.Click("确认授权派生地址"); err != nil {
		t.Fatalf("click 确认授权派生地址 for A: %v", err)
	}
	tt.Frame()

	// Step 2: Without saving, edit webhook_url further to Address B (different loopback port).
	if err := tt.Focus("cfg-field-webhook_url"); err != nil {
		t.Fatalf("refocus cfg-field-webhook_url: %v", err)
	}
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Type(srvB.URL + "/hook-b")
	tt.Frame()

	if tt.Checked("确认授权派生地址") {
		t.Fatalf("R3 violation: derived approval checkbox stayed checked after changing Address A -> Address B")
	}

	// Clicking save MUST NOT persist Address B because Address A's checkbox was automatically cleared!
	_ = tt.Click("plugin-save-config")
	tt.Frame()

	gotInst, err := svc.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin: %v", err)
	}
	if strings.Contains(string(gotInst.ConfigJSON), "/hook-b") {
		t.Fatalf("R3 violation: Address B was saved without fresh derived-host approval! cfg=%s", string(gotInst.ConfigJSON))
	}

	// Step 3: Re-check the checkbox for Address B -> save now succeeds!
	if err := tt.Click("确认授权派生地址"); err != nil {
		t.Fatalf("click 确认授权派生地址 for B: %v", err)
	}
	tt.Frame()
	if err := tt.Click("plugin-save-config"); err != nil {
		t.Fatalf("click plugin-save-config after re-approving B: %v", err)
	}
	tt.Frame()

	gotInst, err = svc.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin after B save: %v", err)
	}
	if !strings.Contains(string(gotInst.ConfigJSON), "/hook-b") {
		t.Fatalf("expected Address B saved after fresh approval, got cfg=%s", string(gotInst.ConfigJSON))
	}

	assertReactiveHygiene(t, tt)
}

// TestPR4cR4InstallNewInstanceClearsAndIsolatesSecretDrafts verifies R4:
// Typing an unsaved secret draft on Instance A and then importing/installing Instance B
// that declares the same secret_ref MUST NOT carry over Instance A's secret draft.
func TestPR4cR4InstallNewInstanceClearsAndIsolatesSecretDrafts(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tgtPathA := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	tgtPathB := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))

	svc := newPR4cTestAppService(t, nil)
	prevA, err := svc.PreviewPlugin(tgtPathA, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(A): %v", err)
	}
	if _, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "r4-target-a",
		DisplayName:            "R4 Target A",
		ArtifactPath:           tgtPathA,
		ExpectedArtifactSHA256: prevA.ArtifactSHA256,
		ExpectedManifestHash:   prevA.ManifestHash,
		Config:                 map[string]any{"webhook_url": srv.URL + "/a"},
		Secrets:                map[string]string{"webhook_token": randomTestSecret(t, "a_init")},
		TargetID:               "r4-webhook-a",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      3,
	}); err != nil {
		t.Fatalf("InstallPlugin(A): %v", err)
	}

	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		PickPluginFile: func() (string, error) { return tgtPathB, nil },
	}), 1280, 800)
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()

	// 1. Type an UNSAVED secret draft into Instance A's webhook_token input.
	scrollAreaDown(t, tt, "plugin-detail-scroll", 400)
	unsavedDraftA := randomTestSecret(t, "draft_from_a")
	if err := tt.Focus("secret-input-webhook_token"); err != nil {
		t.Fatalf("focus secret-input-webhook_token on A: %v", err)
	}
	tt.Type(unsavedDraftA)
	tt.Frame()
	scrollAreaDown(t, tt, "plugin-detail-scroll", -400)

	// 2. Import and install Instance B (same Canary Target manifest declaring webhook_token).
	if err := tt.Click("导入插件"); err != nil {
		t.Fatalf("click 导入插件: %v", err)
	}
	tt.Frame()
	if err := tt.Focus("review-cfg-webhook_url"); err != nil {
		t.Fatalf("focus review-cfg-webhook_url: %v", err)
	}
	tt.Type(srv.URL + "/b")
	if err := tt.Focus("review-secret-webhook_token"); err != nil {
		t.Fatalf("focus review-secret-webhook_token: %v", err)
	}
	tt.Type(randomTestSecret(t, "b_init"))
	if err := tt.Click("确认本机回环风险勾选框"); err != nil {
		t.Fatalf("click loopback confirm: %v", err)
	}
	tt.Frame()
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装 for B: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	// 3. Instance B is now selected; clicking "保存凭据" without typing MUST fail with "请输入「webhook_token」的新凭据值"
	// proving Instance B's secret input is strictly empty (zero leakage of Instance A's draft!).
	scrollAreaDown(t, tt, "plugin-detail-scroll", 400)
	if err := tt.Click("secret-save-webhook_token"); err != nil {
		t.Fatalf("click secret-save-webhook_token on B: %v", err)
	}
	tt.Frame()
	if !tt.HasText("请输入「webhook_token」的新凭据值") {
		t.Fatalf("R4 violation: Instance B inherited Instance A's unsaved secret draft! texts=%v", tt.Texts())
	}

	assertReactiveHygiene(t, tt)
}

// TestPR4cR5TrayRefreshSerializedCoalescedAndSafeUnderRace verifies R5:
// Concurrent refreshes from plugins, MCP, and EventBus interleaved with Close()
// execute serially on the dispatch queue with zero concurrent SetMenu calls,
// latest-wins state convergence, and zero callbacks after Close().
func TestPR4cR5TrayRefreshSerializedCoalescedAndSafeUnderRace(t *testing.T) {
	ctx := context.Background()
	svc := newPR4cTestAppService(t, nil)

	// Simulate serialized main-thread dispatch queue.
	dispatchCh := make(chan func(), 256)
	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		for fn := range dispatchCh {
			if fn != nil {
				fn()
			}
		}
	}()

	var (
		inCallback      atomic.Int32
		maxConcurrency  atomic.Int32
		closedFlag      atomic.Bool
		afterCloseCalls atomic.Int32
		lastMu          sync.Mutex
		lastSnap        TraySnapshot
	)

	ctrl := NewTrayControllerWithOptions(svc, TrayActionCallbacks{}, func(snap TraySnapshot, _ []*mygo.MenuItem) {
		cur := inCallback.Add(1)
		defer inCallback.Add(-1)
		for {
			prev := maxConcurrency.Load()
			if cur <= prev || maxConcurrency.CompareAndSwap(prev, cur) {
				break
			}
		}
		if closedFlag.Load() {
			afterCloseCalls.Add(1)
		}
		lastMu.Lock()
		lastSnap = snap
		lastMu.Unlock()
		time.Sleep(time.Millisecond)
	}, TrayControllerOptions{
		Dispatch: func(fn func()) {
			dispatchCh <- fn
		},
	})

	// Hammer concurrent Refresh calls alongside real MCP toggles.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				ctrl.Refresh()
			}
		}()
	}
	if _, err := svc.EnableMCP(ctx, mcpserver.EnableOptions{Host: "127.0.0.1"}); err != nil {
		t.Fatalf("EnableMCP: %v", err)
	}
	wg.Wait()

	// Wait until final dispatched state reflects MCP enabled.
	waitForTraySnapshot(t, ctrl, 3*time.Second, func(s TraySnapshot) bool {
		return strings.Contains(s.MCPLabel, "外部 MCP：已开启")
	})

	// Verify final rendered callback snapshot matches latest state and concurrency never exceeded 1.
	deadline := time.Now().Add(3 * time.Second)
	for {
		lastMu.Lock()
		ok := strings.Contains(lastSnap.MCPLabel, "外部 MCP：已开启")
		lastMu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("R5 violation: latest tray state did not converge on callback")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if maxConcurrency.Load() > 1 {
		t.Fatalf("R5 violation: concurrent tray onUpdate calls detected: max=%d", maxConcurrency.Load())
	}

	// Interleave Refresh storms with Close() -> ZERO callbacks after Close() returns!
	var closeWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			for j := 0; j < 30; j++ {
				ctrl.Refresh()
			}
		}()
	}
	time.Sleep(2 * time.Millisecond)
	ctrl.Close()
	closedFlag.Store(true)
	closeWG.Wait()
	_ = svc.DisableMCP(ctx)

	// Drain dispatch queue completely to verify queued closures check closed under applyMu.
	close(dispatchCh)
	<-dispatchDone

	if afterCloseCalls.Load() != 0 {
		t.Fatalf("R5 violation: %d tray callbacks executed after Close()", afterCloseCalls.Load())
	}
}

// TestPR4cR6AsyncSyncAndTestConnectionNeverBlockUIAndCancelOnClose verifies R6:
// Clicking "测试连接" and "立即同步" returns immediately without blocking the UI thread,
// allows navigating and interacting with other controls while in-flight, renders final results
// upon release, and cancels in-flight operations promptly on unmount/close.
func TestPR4cR6AsyncSyncAndTestConnectionNeverBlockUIAndCancelOnClose(t *testing.T) {
	ctx := context.Background()

	var (
		blockMu     sync.Mutex
		blockCh     = make(chan struct{})
		reqStarted  = make(chan struct{}, 8)
		reqCanceled = make(chan struct{}, 8)
	)
	getBlockCh := func() chan struct{} {
		blockMu.Lock()
		defer blockMu.Unlock()
		return blockCh
	}
	resetBlockCh := func() chan struct{} {
		blockMu.Lock()
		defer blockMu.Unlock()
		blockCh = make(chan struct{})
		return blockCh
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case reqStarted <- struct{}{}:
		default:
		}
		ch := getBlockCh()
		select {
		case <-ch:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"external_id":"r6-1","kind":"article","title":"Async Item","content":"Body","content_type":"text/plain"}],"next_delay_ms":60000}`))
		case <-r.Context().Done():
			select {
			case reqCanceled <- struct{}{}:
			default:
			}
		}
	}))
	defer srv.Close()

	svc := newPR4cTestAppService(t, nil)
	srcPath := copyFixtureToTemp(t, filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	prev, err := svc.PreviewPlugin(srcPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	if _, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "r6-source",
		DisplayName:            "R6 Blocking Source",
		ArtifactPath:           srcPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/feed"},
	}); err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	mounted := mygoui.NewSignal(true)
	mainView := NewMainView(svc)
	tt := mygoui.NewTester(func() {
		mygoui.Show(mounted.Get, mainView)
	}, 1280, 800)
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()

	// 1. Click "测试连接" while HTTP server blocks -> Click MUST return immediately!
	start := time.Now()
	if err := tt.Click("plugin-test-connection"); err != nil {
		t.Fatalf("click plugin-test-connection: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("R6 violation: TestConnection blocked UI click for %v", elapsed)
	}
	tt.Frame()
	if !tt.HasText("测试中…") {
		t.Fatalf("expected 测试中… in-progress label while TestConnection is blocked, texts=%v", tt.Texts())
	}
	select {
	case <-reqStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for TestConnection HTTP request to start")
	}

	// While blocked, UI MUST remain responsive: switch to 通用设置 and back!
	if err := tt.Click("nav-通用设置"); err != nil {
		t.Fatalf("click nav-通用设置 while TestConnection in-flight: %v", err)
	}
	tt.Frame()
	if !tt.HasText("通用设置") || !tt.HasText("登录自启") {
		t.Fatalf("UI was not responsive while TestConnection in-flight")
	}
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理 back: %v", err)
	}
	tt.Frame()

	// Unblock TestConnection -> UI displays completion result!
	close(getBlockCh())
	if !waitForUIText(tt, "连接测试成功", 3*time.Second) {
		t.Fatalf("expected 连接测试成功 after unblocking TestConnection, texts=%v", tt.Texts())
	}

	// 2. Click "立即同步" while HTTP server blocks -> returns immediately, UI responsive, unblocks cleanly!
	ch2 := resetBlockCh()
	start = time.Now()
	if err := tt.Click("plugin-sync-now"); err != nil {
		t.Fatalf("click plugin-sync-now: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("R6 violation: SyncNow blocked UI click for %v", elapsed)
	}
	tt.Frame()
	if !tt.HasText("同步中…") {
		t.Fatalf("expected 同步中… in-progress label while SyncNow is blocked, texts=%v", tt.Texts())
	}
	select {
	case <-reqStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for SyncNow HTTP request to start")
	}
	close(ch2)
	if !waitForUIText(tt, "新增 1 条", 3*time.Second) {
		t.Fatalf("expected 新增 1 条 after unblocking SyncNow, texts=%v", tt.Texts())
	}

	// 3. Start another blocked TestConnection and unmount/close the view -> cancels in-flight HTTP request!
	ch3 := resetBlockCh()
	defer func() {
		select {
		case <-ch3:
		default:
			close(ch3)
		}
	}()
	if err := tt.Click("plugin-test-connection"); err != nil {
		t.Fatalf("click plugin-test-connection for cancel check: %v", err)
	}
	select {
	case <-reqStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for cancellable TestConnection request")
	}
	assertReactiveHygiene(t, tt)
	mounted.Set(false)
	tt.Frame()

	select {
	case <-reqCanceled:
	case <-time.After(3 * time.Second):
		t.Fatalf("R6 violation: unmounting view did not cancel in-flight plugin HTTP request")
	}
}

type r7AuthRoundTripper struct {
	token string
}

func (rt *r7AuthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if rt.token != "" {
		cloned.Header.Set("Authorization", "Bearer "+rt.token)
	}
	return http.DefaultTransport.RoundTrip(cloned)
}

// TestPR4cR7MCPLiveSessionAndSubscriptionCountsInUI verifies R7:
// Enabling MCP in the mounted UI, connecting a real MCP client, subscribing to postperch://inbox,
// unsubscribing, and closing the session updates the MCP Settings view counts in real time
// (0 -> 1 个会话 · 1 项订阅 -> 1 个会话 · 0 项订阅 -> 0 个会话 · 0 项订阅).
func TestPR4cR7MCPLiveSessionAndSubscriptionCountsInUI(t *testing.T) {
	ctx := context.Background()
	svc := newPR4cTestAppService(t, nil)
	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	if err := tt.Click("nav-MCP 接入"); err != nil {
		t.Fatalf("click nav-MCP 接入: %v", err)
	}
	tt.Frame()
	if err := tt.Click("开启外部 MCP"); err != nil {
		t.Fatalf("click 开启外部 MCP: %v", err)
	}
	tt.Frame()
	if !waitForUIText(tt, "0 个会话 · 0 项订阅", 2*time.Second) {
		t.Fatalf("expected initial 0 个会话 · 0 项订阅, texts=%v", tt.Texts())
	}

	status := svc.MCPStatus()
	token, err := svc.MCP().Token()
	if err != nil || token == "" {
		t.Fatalf("MCP Token: %v", err)
	}

	httpClient := &http.Client{
		Transport: &r7AuthRoundTripper{token: token},
	}
	defer httpClient.CloseIdleConnections()
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "r7-ui-client",
		Version: "1.0.0",
	}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(context.Context, *mcp.ResourceUpdatedNotificationRequest) {},
	})
	transport := &mcp.StreamableClientTransport{
		Endpoint:   status.Endpoint,
		HTTPClient: httpClient,
		MaxRetries: -1,
	}

	connCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	session, err := client.Connect(connCtx, transport, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}

	// Real-time update: 1 session, 0 subscriptions.
	if !waitForUIText(tt, "1 个会话 · 0 项订阅", 3*time.Second) {
		_ = session.Close()
		t.Fatalf("R7 violation: UI did not update to 1 个会话 · 0 项订阅 after connect; texts=%v", tt.Texts())
	}

	// Subscribe to postperch://inbox -> real-time update to 1 session, 1 subscription!
	if err := session.Subscribe(connCtx, &mcp.SubscribeParams{URI: "postperch://inbox"}); err != nil {
		_ = session.Close()
		t.Fatalf("session.Subscribe: %v", err)
	}
	if !waitForUIText(tt, "1 个会话 · 1 项订阅", 3*time.Second) {
		_ = session.Close()
		t.Fatalf("R7 violation: UI did not update to 1 个会话 · 1 项订阅 after subscribe; texts=%v", tt.Texts())
	}

	// Unsubscribe -> real-time update back to 1 session, 0 subscriptions!
	if err := session.Unsubscribe(connCtx, &mcp.UnsubscribeParams{URI: "postperch://inbox"}); err != nil {
		_ = session.Close()
		t.Fatalf("session.Unsubscribe: %v", err)
	}
	if !waitForUIText(tt, "1 个会话 · 0 项订阅", 3*time.Second) {
		_ = session.Close()
		t.Fatalf("R7 violation: UI did not update to 1 个会话 · 0 项订阅 after unsubscribe; texts=%v", tt.Texts())
	}

	// Close session -> real-time update back to 0 sessions, 0 subscriptions!
	if err := session.Close(); err != nil {
		t.Fatalf("session.Close: %v", err)
	}
	if !waitForUIText(tt, "0 个会话 · 0 项订阅", 3*time.Second) {
		t.Fatalf("R7 violation: UI did not return to 0 个会话 · 0 项订阅 after session close; texts=%v", tt.Texts())
	}

	assertReactiveHygiene(t, tt)
}

// TestPR4cR7MCPConcurrentOutOfOrderNotificationsNeverRegress verifies R7 Round 2:
// When two MCP clients concurrently connect/subscribe and Client A's earlier status
// notification (1 session · 0 subscriptions) is delayed so it reaches the UI listener
// AFTER Client B's newer notification (2 sessions · 1 subscription), the UI reads the
// authoritative latest svc.MCPStatus() on the UI thread and never regresses the counts.
func TestPR4cR7MCPConcurrentOutOfOrderNotificationsNeverRegress(t *testing.T) {
	ctx := context.Background()
	svc := newPR4cTestAppService(t, nil)

	// Register a probe listener BEFORE mounting MainView so notifyStatus invokes it
	// ahead of the UI listener, letting us deterministically hold Client A's stale
	// (1 session, 0 subs) notification until after Client B reaches (2 sessions, 1 sub).
	var heldOnce atomic.Bool
	staleNotifyEntered := make(chan struct{})
	releaseStaleNotify := make(chan struct{})
	staleNotifyFinished := make(chan struct{})

	unsubProbe := svc.OnMCPStatusChange(func(st mcpserver.Status) {
		if st.Enabled && st.ActiveSessions == 1 && st.ActiveSubscriptions == 0 && heldOnce.CompareAndSwap(false, true) {
			close(staleNotifyEntered)
			<-releaseStaleNotify
		}
	})
	defer unsubProbe()

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	// Register a trailing listener AFTER MainView so we know for certain when the UI
	// listener has finished posting the delayed stale notification!
	var trailingOnce atomic.Bool
	unsubTrailing := svc.OnMCPStatusChange(func(st mcpserver.Status) {
		if st.Enabled && st.ActiveSessions == 1 && st.ActiveSubscriptions == 0 && trailingOnce.CompareAndSwap(false, true) {
			close(staleNotifyFinished)
		}
	})
	defer unsubTrailing()

	if err := tt.Click("nav-MCP 接入"); err != nil {
		t.Fatalf("click nav-MCP 接入: %v", err)
	}
	tt.Frame()
	if err := tt.Click("开启外部 MCP"); err != nil {
		t.Fatalf("click 开启外部 MCP: %v", err)
	}
	if !waitForUIText(tt, "0 个会话 · 0 项订阅", 2*time.Second) {
		t.Fatalf("expected initial 0 个会话 · 0 项订阅, texts=%v", tt.Texts())
	}

	status := svc.MCPStatus()
	token, err := svc.MCP().Token()
	if err != nil || token == "" {
		t.Fatalf("MCP Token: %v", err)
	}

	newClient := func(name string) (*mcp.Client, *mcp.StreamableClientTransport, *http.Client) {
		hc := &http.Client{Transport: &r7AuthRoundTripper{token: token}}
		cl := mcp.NewClient(&mcp.Implementation{Name: name, Version: "1.0.0"}, &mcp.ClientOptions{
			ResourceUpdatedHandler: func(context.Context, *mcp.ResourceUpdatedNotificationRequest) {},
		})
		tr := &mcp.StreamableClientTransport{
			Endpoint:   status.Endpoint,
			HTTPClient: hc,
			MaxRetries: -1,
		}
		return cl, tr, hc
	}

	// 1. Start Client A connection in background; its notifyStatus(1 session, 0 subs)
	// will pause in unsubProbe BEFORE reaching MainView's UI listener.
	clientA, trA, hcA := newClient("r7-client-a")
	defer hcA.CloseIdleConnections()
	sessACh := make(chan *mcp.ClientSession, 1)
	errACh := make(chan error, 1)
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		s, err := clientA.Connect(cctx, trA, nil)
		if err != nil {
			errACh <- err
			return
		}
		sessACh <- s
	}()

	select {
	case <-staleNotifyEntered:
	case err := <-errACh:
		t.Fatalf("clientA.Connect failed before notification: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Client A stale notification to enter probe")
	}

	// Ensure releaseStaleNotify is always unblocked even if an assertion fails early.
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			close(releaseStaleNotify)
		}
	}
	defer releaseOnce()

	// 2. While Client A's stale notification is held, connect Client B and subscribe to postperch://inbox!
	clientB, trB, hcB := newClient("r7-client-b")
	defer hcB.CloseIdleConnections()
	connCtxB, cancelB := context.WithTimeout(ctx, 5*time.Second)
	defer cancelB()
	sessB, err := clientB.Connect(connCtxB, trB, nil)
	if err != nil {
		t.Fatalf("clientB.Connect: %v", err)
	}
	defer func() { _ = sessB.Close() }()

	if err := sessB.Subscribe(connCtxB, &mcp.SubscribeParams{URI: "postperch://inbox"}); err != nil {
		t.Fatalf("clientB.Subscribe: %v", err)
	}

	// UI MUST reach 2 sessions · 1 subscription from Client B's newer notifications!
	if !waitForUIText(tt, "2 个会话 · 1 项订阅", 3*time.Second) {
		t.Fatalf("expected 2 个会话 · 1 项订阅 after Client B subscribe, texts=%v", tt.Texts())
	}

	// 3. NOW release Client A's stale (1 session, 0 subs) notification so it arrives OUT-OF-ORDER!
	releaseOnce()

	select {
	case <-staleNotifyFinished:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for delayed Client A notification to finish dispatching")
	}

	var sessA *mcp.ClientSession
	select {
	case sessA = <-sessACh:
		defer func() { _ = sessA.Close() }()
	case err := <-errACh:
		t.Fatalf("clientA.Connect failed: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Client A session completion")
	}

	// Pump UI frames to execute the posted delayed notification callback!
	for i := 0; i < 5; i++ {
		tt.Frame()
		time.Sleep(10 * time.Millisecond)
	}

	// UI MUST strictly retain 2 个会话 · 1 项订阅 and NEVER regress to 1 个会话 · 0 项订阅!
	if !tt.HasText("2 个会话 · 1 项订阅") || tt.HasText("1 个会话 · 0 项订阅") {
		t.Fatalf("R7 out-of-order regression: stale notification overwrote live counts! texts=%v", tt.Texts())
	}

	// Cleanly close both sessions and confirm UI returns to 0 个会话 · 0 项订阅.
	_ = sessB.Close()
	_ = sessA.Close()
	if !waitForUIText(tt, "0 个会话 · 0 项订阅", 3*time.Second) {
		t.Fatalf("expected 0 个会话 · 0 项订阅 after closing both sessions, texts=%v", tt.Texts())
	}

	assertReactiveHygiene(t, tt)
}
