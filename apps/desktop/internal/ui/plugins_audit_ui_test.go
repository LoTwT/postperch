package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
)

func TestP12P13TestConnectionUIStateOkFalseAndRSSDetails(t *testing.T) {
	// 1. Unit assertions for testConnectionResultOK and formatRedactedTestResult.
	if testConnectionResultOK(map[string]any{"ok": false, "status": 200, "message": "partial fail"}) {
		t.Fatalf("testConnectionResultOK({ok:false}) = true, want false")
	}
	if !testConnectionResultOK(map[string]any{"ok": true, "status": 200, "message": "all good"}) {
		t.Fatalf("testConnectionResultOK({ok:true}) = false, want true")
	}
	if !testConnectionResultOK(nil) {
		t.Fatalf("testConnectionResultOK(nil) = false, want true")
	}

	rssSummary := formatRedactedTestResult(map[string]any{
		"ok":         true,
		"status":     200,
		"format":     "rss2",
		"feed_title": "Engineering Blog",
		"item_count": 12,
		"message":    "格式: RSS 2.0 · 标题: Engineering Blog · 共 12 条",
	})
	if !strings.Contains(rssSummary, "RSS 2.0") || !strings.Contains(rssSummary, "Engineering Blog") || !strings.Contains(rssSummary, "12") {
		t.Fatalf("formatRedactedTestResult dropped RSS details: %q", rssSummary)
	}

	// 2. End-to-end pluginsController.TestConnection with real plugins returning {ok:false} vs HTTP 404 error.
	svc := newPR4cTestAppService(t, nil)
	ctx := context.Background()
	tmpDir := t.TempDir()

	writeAndInstall := func(id, filename, src string) domain.PluginInstance {
		t.Helper()
		artPath := filepath.Join(tmpDir, filename)
		if err := os.WriteFile(artPath, []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", filename, err)
		}
		prev, err := svc.PreviewPlugin(artPath, "")
		if err != nil {
			t.Fatalf("PreviewPlugin(%s): %v", filename, err)
		}
		inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
			InstanceID:             id,
			ArtifactPath:           artPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
		})
		if err != nil {
			t.Fatalf("InstallPlugin(%s): %v", id, err)
		}
		return inst
	}

	instPartial := writeAndInstall("inst-partial-ui", "partial.js", `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "test.partial.fail",
  "name": "Partial Fail Probe",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": { "network": {} }
}
*/
export async function testConnection() {
  return { ok: false, status: 200, message: "已核验 1/2 个公开仓 · 异常: org/missing: HTTP 404" };
}
export async function sync() { return { committed: 0 }; }
`)

	inst404 := writeAndInstall("inst-404-ui", "rss404.js", `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "test.rss.err",
  "name": "RSS 404 Probe",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": { "network": {} }
}
*/
export async function testConnection() {
  throw new Error("订阅源返回 HTTP 404（期望 HTTP 200）");
}
export async function sync() { return { committed: 0 }; }
`)

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 960, 640)
	ctrl := view.controller()
	pCtrl := ctrl.plugins
	pCtrl.Refresh(true)
	tt.Frame()

	waitTestResult := func() string {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			tt.Frame()
			if msg := pCtrl.testConnResultMsg.Peek(); msg != "" {
				return msg
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for testConnResultMsg")
		return ""
	}

	// Select partial-fail plugin and run TestConnection -> MUST show failure state (ok=false), NOT green success!
	pCtrl.SelectInstance(instPartial.InstanceID)
	pCtrl.TestConnection(instPartial)
	msgPartial := waitTestResult()
	if pCtrl.testConnResultOK.Peek() {
		t.Fatalf("UI rendered {ok:false} testConnection as success (green)! msg=%q", msgPartial)
	}
	if !strings.HasPrefix(msgPartial, "连接测试失败：") {
		t.Fatalf("expected failure prefix for {ok:false}, got %q", msgPartial)
	}

	// Select 404 plugin and run TestConnection -> MUST NOT have duplicated "连接测试失败：" or duplicated error body!
	pCtrl.SelectInstance(inst404.InstanceID)
	pCtrl.TestConnection(inst404)
	msg404 := waitTestResult()
	if pCtrl.testConnResultOK.Peek() {
		t.Fatalf("expected failure state for 404, got ok=true msg=%q", msg404)
	}
	if strings.Count(msg404, "连接测试失败：") != 1 {
		t.Fatalf("expected single '连接测试失败：' prefix, got %q", msg404)
	}
	if strings.Count(msg404, "订阅源返回 HTTP 404") != 1 {
		t.Fatalf("expected single error body occurrence (no P1-1 duplication), got %q", msg404)
	}
}

func TestP118SanitizeUserVisibleSummaryAndInboxErrorRedaction(t *testing.T) {
	// 1. Direct sanitizeUserVisibleSummary redaction & truncation checks.
	raw := "fail postperch://inbox request_id=123 Bearer sk_live_secret_987654 https://alice:p@ssword@proxy.local:7890/api?token=ghp_abc123456\x00\x1b[31m"
	clean := sanitizeUserVisibleSummary(raw)
	for _, secret := range []string{"sk_live_secret_987654", "p@ssword", "alice:", "ghp_abc123456", "\x00", "\x1b", "postperch://inbox", "request_id"} {
		if strings.Contains(clean, secret) {
			t.Fatalf("sanitizeUserVisibleSummary leaked %q in %q", secret, clean)
		}
	}
	if !strings.Contains(clean, "收件箱事件流") || !strings.Contains(clean, "外发请求编号") || !strings.Contains(clean, "[已脱敏]") {
		t.Fatalf("sanitizeUserVisibleSummary missing expected localized/redacted markers: %q", clean)
	}

	longStr := strings.Repeat("x", maxUserVisibleSummaryRunes+200)
	trunc := sanitizeUserVisibleSummary(longStr)
	if len([]rune(trunc)) > maxUserVisibleSummaryRunes+2 {
		t.Fatalf("sanitizeUserVisibleSummary did not truncate long string: len=%d", len([]rune(trunc)))
	}

	// 2. Verify inboxController ToggleSelectedRead & executeTriage sanitize sensitive tokens in error text.
	svc := newPR4cTestAppService(t, nil)
	_, view := mountObservableMainView(t, svc, MainViewOptions{}, 960, 640)
	ctrl := view.controller()

	sensitiveID := "ent-Bearer sk_inbox_secret_5555-https://u:p@ss@evil.local/x"
	ctrl.detail.Set(detailState{
		loaded: true,
		entity: domain.Entity{
			ID:        sensitiveID,
			SourceKey: "src-1",
			EntityKey: "ek-1",
		},
	})
	ctrl.ToggleSelectedRead()
	errText := ctrl.actionError.Peek()
	if errText == "" {
		t.Fatalf("expected actionError for non-existent entity on ToggleSelectedRead")
	}
	if strings.Contains(errText, "sk_inbox_secret_5555") || strings.Contains(errText, "p@ss") {
		t.Fatalf("inbox ToggleSelectedRead actionError leaked secret material: %q", errText)
	}

	ctrl.executeTriage(domain.EntityTriageInput{
		EntityID:     sensitiveID,
		TriageStatus: domain.TriageStatusTriaged,
		Actor:        domain.TriageActorHuman,
	}, false)
	errText2 := ctrl.actionError.Peek()
	if errText2 == "" {
		t.Fatalf("expected actionError for executeTriage on missing entity")
	}
	if strings.Contains(errText2, "sk_inbox_secret_5555") || strings.Contains(errText2, "p@ss") {
		t.Fatalf("inbox executeTriage actionError leaked secret material: %q", errText2)
	}
}
