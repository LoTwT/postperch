package ui

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	mygoui "github.com/egoist/mygo/ui"
	_ "modernc.org/sqlite"
)

func writeUIIMAPPluginArtifact(t *testing.T, dir string) string {
	t.Helper()
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "test.ui.imap-source",
  "name": "IMAP 邮箱来源测试",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "exports": ["testConnection", "sync"],
  "permissions": {
    "secrets": ["imap_password"],
    "imap": {
      "from_config_host_key": "imap_host",
      "from_config_port_key": "imap_port",
      "from_config_username_key": "imap_username",
      "secret_ref": "imap_password",
      "require_tls": true
    }
  },
  "config_schema": {
    "type": "object",
    "required": ["imap_host", "imap_port", "imap_username"],
    "properties": {
      "imap_host": { "type": "string", "title": "IMAP 服务器", "x-order": 1 },
      "imap_port": { "type": "integer", "title": "端口", "default": 993, "minimum": 1, "maximum": 65535, "x-order": 2 },
      "imap_username": { "type": "string", "title": "邮箱账号", "x-order": 3 }
    }
  }
}
*/
export function testConnection() { return { ok: true }; }
export function sync() { return { ok: true }; }
`
	p := filepath.Join(dir, "imap-ui-test.js")
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatalf("write ui imap artifact: %v", err)
	}
	return p
}

// TestUIIMAPReviewBlockSourceMCPToggleAndDerivedEndpointRebind verifies:
//  1. Opening install review for an IMAP source renders the dedicated "只读 IMAP 邮箱接入" block
//     with host/port/username/secret slot/Implicit TLS/read-only/local SQLite retention/default MCP hidden notices.
//  2. Installing an IMAP source leaves "允许本地 MCP（AI 客户端）检索此来源内容" OFF by default;
//     toggling it persists to app_settings (mcp_excluded_source_keys) immediately.
//  3. Editing imap_host triggers derived-hosts-approval-box with NewIMAPEndpoint and credential re-entry guidance;
//     saving without re-entering password surfaces imap-credential-rebind-notice until secret is re-saved.
func TestUIIMAPReviewBlockSourceMCPToggleAndDerivedEndpointRebind(t *testing.T) {
	svc := newPR4cTestAppService(t, nil)
	ctx := context.Background()
	artPath := writeUIIMAPPluginArtifact(t, t.TempDir())

	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		PickPluginFile: func() (string, error) { return artPath, nil },
	}), 1280, 800)

	// Navigate to Plugins Management
	if err := tt.Click("empty-goto-plugins-btn"); err != nil {
		t.Fatalf("click empty-goto-plugins-btn: %v", err)
	}
	tt.Frame()

	// Pick local IMAP plugin file -> Static Permission Review modal
	if err := tt.Click("选择本地插件文件"); err != nil {
		t.Fatalf("click 选择本地插件文件: %v", err)
	}
	tt.Frame()

	// 1. Verify dedicated IMAP permission block in static review modal
	if _, ok := tt.Find("review-imap-permissions"); !ok {
		t.Fatalf("expected review-imap-permissions block in install review dialog, texts=%v", tt.Texts())
	}
	allModalText := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"只读 IMAP 邮箱接入", "imap_password", "Implicit TLS", "SQLite", "MCP"} {
		if !strings.Contains(allModalText, want) {
			t.Fatalf("expected %q in IMAP review dialog, got:\n%s", want, allModalText)
		}
	}

	// Scroll down modal body so dynamic config & secret inputs are reachable, fill them, and confirm install
	scrollAreaDown(t, tt, "plugin-review-scroll", 400)
	if err := tt.Focus("review-cfg-imap_host"); err != nil {
		t.Fatalf("focus review-cfg-imap_host: %v", err)
	}
	tt.Type("imap.example.com")
	if err := tt.Focus("review-cfg-imap_username"); err != nil {
		t.Fatalf("focus review-cfg-imap_username: %v", err)
	}
	tt.Type("alice@example.com")
	if err := tt.Focus("review-secret-imap_password"); err != nil {
		t.Fatalf("focus review-secret-imap_password: %v", err)
	}
	tt.Type("app-secret-1")
	tt.Frame()

	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	// Verify installed and auto-excluded from MCP
	list, err := svc.ListPlugins(ctx, domain.Ptr(domain.PluginKindSource))
	if err != nil || len(list) != 1 {
		t.Fatalf("expected 1 installed IMAP source, got len=%d err=%v texts=%v", len(list), err, tt.Texts())
	}
	inst := list[0]
	excluded, err := svc.GetMCPExcludedSourceKeys(ctx)
	if err != nil || !slices.Contains(excluded, inst.InstanceID) {
		t.Fatalf("expected IMAP source auto-excluded on install, got %v (err=%v)", excluded, err)
	}
	// Verify plaintext secret is never rendered in UI
	assertNoForbiddenInternalCopy(t, tt, "app-secret-1")

	// 2. Verify Source MCP visibility checkbox exists and toggles mcp_excluded_source_keys
	if _, ok := tt.Find("source-mcp-visible-checkbox"); !ok {
		scrollAreaDown(t, tt, "plugin-detail-scroll", 250)
	}
	if err := tt.Click("source-mcp-visible-checkbox"); err != nil {
		t.Fatalf("click source-mcp-visible-checkbox ON: %v", err)
	}
	tt.Frame()
	excludedAfterEnable, err := svc.GetMCPExcludedSourceKeys(ctx)
	if err != nil || slices.Contains(excludedAfterEnable, inst.InstanceID) {
		t.Fatalf("expected IMAP source visible after toggling checkbox ON, got %v (err=%v)", excludedAfterEnable, err)
	}
	if err := tt.Click("source-mcp-visible-checkbox"); err != nil {
		t.Fatalf("click source-mcp-visible-checkbox OFF: %v", err)
	}
	tt.Frame()
	excludedAfterDisable, err := svc.GetMCPExcludedSourceKeys(ctx)
	if err != nil || !slices.Contains(excludedAfterDisable, inst.InstanceID) {
		t.Fatalf("expected IMAP source hidden again after toggling checkbox OFF, got %v (err=%v)", excludedAfterDisable, err)
	}

	// 3. Verify derivedTargetsDiff detects IMAP host change & sets IMAPSecretRef,
	//    and saving new host without re-saving password surfaces imap-credential-rebind-notice until secret re-saved!
	var manifest plugins.Manifest
	var approval plugins.ApprovalRecord
	_ = json.Unmarshal(inst.ApprovedManifestJSON, &manifest)
	_ = json.Unmarshal(inst.ApprovalRecordJSON, &approval)
	diff, err := computeDerivedTargetsDiff(&manifest, &approval, map[string]any{
		"imap_host":     "imap.newserver.com",
		"imap_port":     993,
		"imap_username": "alice@example.com",
	})
	if err != nil || !diff.NeedsApproval || diff.NewIMAPEndpoint != "imaps://imap.newserver.com:993" || diff.IMAPSecretRef != "imap_password" {
		t.Fatalf("unexpected IMAP derived diff: %+v (err=%v)", diff, err)
	}

	if _, err := svc.UpdatePluginConfig(ctx, scheduler.UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     map[string]any{"imap_host": "imap.newserver.com", "imap_port": 993, "imap_username": "alice@example.com"},
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: diff.DerivedFingerprint,
	}); err != nil {
		t.Fatalf("UpdatePluginConfig new host: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("imap-credential-rebind-notice"); !ok {
		t.Fatalf("expected imap-credential-rebind-notice banner after changing IMAP host without re-saving password, texts=%v", tt.Texts())
	}

	if err := svc.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "app-secret-2"}); err != nil {
		t.Fatalf("SetPluginSecrets rebind: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("imap-credential-rebind-notice"); ok {
		t.Fatal("expected imap-credential-rebind-notice banner cleared after re-saving password")
	}
	assertNoForbiddenInternalCopy(t, tt, "app-secret-1", "app-secret-2")
}

// TestUISourceMCPVisibilityLoadErrorFailClosed (F1):
// Verifies that when reading mcp_excluded_source_keys fails (e.g. corrupt persisted JSON),
// the UI does NOT silently report sourceMCPAllowed=true: on first load it fails closed to false,
// surfaces source-mcp-load-error, disables source-mcp-visible-checkbox, and blocks mutations.
func TestUISourceMCPVisibilityLoadErrorFailClosed(t *testing.T) {
	svc := newPR4cTestAppService(t, nil)
	ctx := context.Background()
	artPath := writeUIIMAPPluginArtifact(t, t.TempDir())

	prev, err := svc.PreviewPlugin(artPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		DisplayName:            "Corrupt MCP Setting Source",
		ArtifactPath:           prev.ArtifactPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config: map[string]any{
			"imap_host":     "imap.example.com",
			"imap_port":     993,
			"imap_username": "alice@example.com",
		},
		Secrets: map[string]string{"imap_password": "secret-f1"},
		Enabled: domain.Ptr(true),
		Paused:  true,
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	// Corrupt app_settings.mcp_excluded_source_keys so GetMCPExcludedSourceKeys returns an error.
	db, err := sql.Open("sqlite", svc.Paths().DBPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO app_settings (key, value, updated_at) VALUES (?, ?, '2026-01-01T00:00:00.000Z')
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		domain.SettingKeyMCPExcludedSourceKeys,
		"{not-valid-json",
	); err != nil {
		_ = db.Close()
		t.Fatalf("corrupt mcp_excluded_source_keys: %v", err)
	}
	_ = db.Close()

	// 1. Direct controller snapshot on first load: must fail closed (SourceMCPAllowed=false) with explicit error.
	ctrl := newPluginsController(svc, nil, MainViewOptions{})
	snap := ctrl.loadPluginEditSnapshot(inst)
	if snap.SourceMCPLoadErr == "" {
		t.Fatal("expected non-empty SourceMCPLoadErr when mcp_excluded_source_keys is corrupt")
	}
	if snap.SourceMCPAllowed {
		t.Fatal("first-load failure MUST fail closed to SourceMCPAllowed=false, never misleading true")
	}

	// 2. Rendered UI: navigate to Plugins Management -> must show source-mcp-load-error and keep toggle locked.
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{}), 1280, 800)
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("source-mcp-load-error"); !ok {
		scrollAreaDown(t, tt, "plugin-detail-scroll", 250)
	}
	if _, ok := tt.Find("source-mcp-load-error"); !ok {
		t.Fatalf("expected source-mcp-load-error banner in UI, texts=%v", tt.Texts())
	}
	// Clicking the disabled checkbox must NOT overwrite the corrupt row or silently succeed.
	_ = tt.Click("source-mcp-visible-checkbox")
	tt.Frame()
	if _, err := svc.GetMCPExcludedSourceKeys(ctx); err == nil {
		t.Fatal("clicking disabled source-mcp-visible-checkbox during load error must not overwrite app_settings")
	}
}

// TestUISourceMCPVisibilityConsecutiveLoadFailuresAndSwitch (R3):
// Verifies that:
//  1. After a source loads with SourceMCPAllowed=true, 3 consecutive read failures on the
//     same SourceKey preserve SourceMCPAllowed=true while surfacing SourceMCPLoadErr and
//     locking the checkbox.
//  2. Once the setting recovers, Refresh clears SourceMCPLoadErr and reflects persisted state.
//  3. Switching to a different SourceKey while reads fail conservatively falls back to
//     SourceMCPAllowed=false (never leaking the previous source's true state).
func TestUISourceMCPVisibilityConsecutiveLoadFailuresAndSwitch(t *testing.T) {
	svc := newPR4cTestAppService(t, nil)
	ctx := context.Background()
	artPath := writeUIIMAPPluginArtifact(t, t.TempDir())

	prev, err := svc.PreviewPlugin(artPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	installSource := func(name, host string) domain.PluginInstance {
		t.Helper()
		inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
			DisplayName:            name,
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config: map[string]any{
				"imap_host":     host,
				"imap_port":     993,
				"imap_username": "alice@example.com",
			},
			Secrets: map[string]string{"imap_password": "secret-r3"},
			Enabled: domain.Ptr(true),
			Paused:  true,
		})
		if err != nil {
			t.Fatalf("InstallPlugin(%s): %v", name, err)
		}
		return inst
	}

	instA := installSource("Source A", "imap-a.example.com")
	instB := installSource("Source B", "imap-b.example.com")

	// Locate bound source keys and explicitly allow Source A in MCP (while Source B remains excluded by default).
	ctrl := newPluginsController(svc, nil, MainViewOptions{})
	defer ctrl.opCancel()
	srcA := ctrl.loadBoundSourceForInstance(instA.InstanceID)
	srcB := ctrl.loadBoundSourceForInstance(instB.InstanceID)
	if srcA == nil || srcB == nil || srcA.SourceKey == "" || srcB.SourceKey == "" || srcA.SourceKey == srcB.SourceKey {
		t.Fatalf("expected distinct bound source keys for instA/instB, got srcA=%+v srcB=%+v", srcA, srcB)
	}
	keyA := srcA.SourceKey
	keyB := srcB.SourceKey
	if _, err := svc.SetSourceMCPExcluded(ctx, keyA, false); err != nil {
		t.Fatalf("SetSourceMCPExcluded(keyA, false): %v", err)
	}
	ctrl.init()

	setRawMCPSetting := func(raw string) {
		t.Helper()
		db, err := sql.Open("sqlite", svc.Paths().DBPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer db.Close()
		if _, err := db.Exec(
			`INSERT INTO app_settings (key, value, updated_at) VALUES (?, ?, '2026-01-01T00:00:00.000Z')
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			domain.SettingKeyMCPExcludedSourceKeys,
			raw,
		); err != nil {
			t.Fatalf("update mcp_excluded_source_keys: %v", err)
		}
	}

	// Select Source A and verify clean initial load: allowed=true, no error.
	ctrl.SelectInstance(instA.InstanceID)
	es := ctrl.editState.Peek()
	if es == nil || es.BoundSource == nil || es.BoundSource.SourceKey != keyA {
		t.Fatalf("expected editState bound to keyA=%q, got %+v", keyA, es)
	}
	if !es.SourceMCPAllowed || es.SourceMCPLoadErr != "" {
		t.Fatalf("expected initial Source A allowed=true & no err, got allowed=%v err=%q", es.SourceMCPAllowed, es.SourceMCPLoadErr)
	}

	// Corrupt persisted setting and refresh 3 consecutive times on the SAME source.
	setRawMCPSetting("{corrupt-json-r3")
	for attempt := 1; attempt <= 3; attempt++ {
		ctrl.Refresh(false)
		es = ctrl.editState.Peek()
		if es == nil || es.BoundSource == nil || es.BoundSource.SourceKey != keyA {
			t.Fatalf("attempt %d: lost Source A selection", attempt)
		}
		if es.SourceMCPLoadErr == "" {
			t.Fatalf("attempt %d: expected non-empty SourceMCPLoadErr", attempt)
		}
		if !es.SourceMCPAllowed || !ctrl.sourceMCPAllowed.Peek() {
			t.Fatalf("attempt %d: consecutive load failure lost known SourceMCPAllowed=true (snap=%v sig=%v)",
				attempt, es.SourceMCPAllowed, ctrl.sourceMCPAllowed.Peek())
		}
		if ctrl.sourceMCPLoadErr.Peek() == "" {
			t.Fatalf("attempt %d: expected sourceMCPLoadErr signal non-empty", attempt)
		}
	}

	// Attempt to toggle during failure must be rejected without mutating DB.
	ctrl.sourceMCPAllowed.Set(false)
	ctrl.OnSourceMCPAllowedChanged()
	if !ctrl.sourceMCPAllowed.Peek() {
		t.Fatal("OnSourceMCPAllowedChanged during load error must revert to preserved state (true)")
	}
	if _, err := svc.GetMCPExcludedSourceKeys(ctx); err == nil {
		t.Fatal("OnSourceMCPAllowedChanged during load error must not overwrite corrupt DB row")
	}

	// Restore valid JSON (only keyB excluded) and refresh -> recovers cleanly.
	validRaw, err := json.Marshal([]string{keyB})
	if err != nil {
		t.Fatalf("marshal valid excluded keys: %v", err)
	}
	setRawMCPSetting(string(validRaw))
	ctrl.Refresh(false)
	es = ctrl.editState.Peek()
	if es.SourceMCPLoadErr != "" || ctrl.sourceMCPLoadErr.Peek() != "" {
		t.Fatalf("expected recovery to clear SourceMCPLoadErr, got snap=%q sig=%q", es.SourceMCPLoadErr, ctrl.sourceMCPLoadErr.Peek())
	}
	if !es.SourceMCPAllowed || !ctrl.sourceMCPAllowed.Peek() {
		t.Fatalf("expected recovered Source A allowed=true, got snap=%v sig=%v", es.SourceMCPAllowed, ctrl.sourceMCPAllowed.Peek())
	}

	// Corrupt again and switch selection to Source B (different SourceKey):
	// MUST fail closed to false instead of inheriting Source A's true.
	setRawMCPSetting("{corrupt-again-r3")
	ctrl.SelectInstance(instB.InstanceID)
	es = ctrl.editState.Peek()
	if es == nil || es.BoundSource == nil || es.BoundSource.SourceKey != keyB {
		t.Fatalf("expected editState bound to keyB=%q, got %+v", keyB, es)
	}
	if es.SourceMCPLoadErr == "" {
		t.Fatal("expected SourceMCPLoadErr when switching to Source B under corrupt DB")
	}
	if es.SourceMCPAllowed || ctrl.sourceMCPAllowed.Peek() {
		t.Fatalf("switching to different SourceKey under read failure MUST fail closed to false, got snap=%v sig=%v",
			es.SourceMCPAllowed, ctrl.sourceMCPAllowed.Peek())
	}

	// Consecutive failure on Source B continues to stay conservatively false.
	ctrl.Refresh(false)
	es = ctrl.editState.Peek()
	if es.SourceMCPLoadErr == "" || es.SourceMCPAllowed || ctrl.sourceMCPAllowed.Peek() {
		t.Fatalf("expected Source B consecutive failure to stay false with error, got allowed=%v err=%q",
			es.SourceMCPAllowed, es.SourceMCPLoadErr)
	}
}
