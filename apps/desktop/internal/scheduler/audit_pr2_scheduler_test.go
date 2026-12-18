package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

func writeAuditPluginFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write plugin %q: %v", p, err)
	}
	return p
}

func installAuditPlugin(t *testing.T, mgr *Manager, artifactPath string, cfg map[string]any, targetID string) domain.PluginInstance {
	t.Helper()
	preview, err := mgr.PreviewArtifact(artifactPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(%q): %v", artifactPath, err)
	}
	in := InstallPluginInput{
		ArtifactPath:           artifactPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 cfg,
		TargetID:               targetID,
	}
	inst, err := mgr.InstallPlugin(context.Background(), in)
	if err != nil {
		t.Fatalf("InstallPlugin(%q): %v", artifactPath, err)
	}
	return inst
}

// TestAuditPR2_P1_12_ManagerStartReclaimsOrphanReservation verifies P1-12 at Manager.Start.
func TestAuditPR2_P1_12_ManagerStartReclaimsOrphanReservation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "orphan.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, _, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "crashed-install-startup",
		PluginID:             "postperch.audit-src",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Orphan",
		ArtifactPath:         "/tmp/orphan.ts",
		ApprovedSHA256:       strings.Repeat("a", 64),
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.audit-src","role":"source","version":"1.0.0"}`),
		ApprovalRecordJSON:   json.RawMessage(`{"plugin_id":"postperch.audit-src"}`),
		ConfigJSON:           json.RawMessage(`{}`),
	}, nil); err != nil {
		t.Fatalf("PluginInstanceReserveInstall: %v", err)
	}

	bus := service.NewResourceEventBus()
	defer bus.Close()
	mgr := NewManager(ManagerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  newMemSecretsStore(),
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	if _, err := st.PluginInstanceGet(ctx, "crashed-install-startup"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("expected Manager.Start to reclaim orphan reservation, got err=%v", err)
	}
}

// TestAuditPR2_P1_14_ShutdownAndDisableReleaseUnsentClaimAndConcurrentStop verifies P1-14:
//   - Claimed unsent delivery hitting ErrInstanceClosed or ErrInstanceDisabled releases back to pending.
//   - Slow Source sync does NOT starve TargetRunner's graceful shutdown window during Manager.Close.
func TestAuditPR2_P1_14_ShutdownAndDisableReleaseUnsentClaimAndConcurrentStop(t *testing.T) {
	ctx := context.Background()

	// Part 1: Delivery hitting ErrInstanceClosed / ErrInstanceDisabled in pre-send gate releases back to pending.
	t.Run("unsent_claim_released_on_close_and_disable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		h := newTestHarness(t, nil)
		tgtSrc := fmt.Sprintf(`/* @postperch-manifest
{
  "id": "postperch.audit-p114-target",
  "name": "Audit P1-14 Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "target.ts",
  "permissions": {
    "network": {
      "allow_loopback_config": true,
      "derive_hosts_from_config": ["endpoint_url"]
    }
  },
  "config_schema": {
    "type": "object",
    "properties": { "endpoint_url": { "type": "string" } },
    "required": ["endpoint_url"]
  }
}
*/
export async function deliver(delivery, message) {
  await host.http.request({ method: "POST", url: host.config.get("endpoint_url"), body: JSON.stringify({ id: delivery.delivery_id }) });
  return { outcome: "delivered", receipt: { ok: true } };
}
`)
		tgtPath := writeAuditPluginFile(t, "target.ts", tgtSrc)
		inst := installAuditPlugin(t, h.mgr, tgtPath, map[string]any{"endpoint_url": srv.URL}, "tgt-p114")

		// Pause target so automatic worker does not claim while we test direct pre-send gate closure.
		if _, err := h.mgr.SetPluginPaused(ctx, inst.InstanceID, true); err != nil {
			t.Fatalf("SetPluginPaused: %v", err)
		}
		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-p114",
			ExternalID:  "ext-p114-1",
			Kind:        "note",
			Title:       "P1-14",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		del1, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-p114",
			RequestID: "req-p114-disable",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate 1: %v", err)
		}
		claim1, err := h.store.DeliveryClaim(ctx, domain.DeliveryClaimInput{
			TargetID: "tgt-p114",
			LeaseTTL: 30 * time.Second,
		})
		if err != nil || claim1.Delivery == nil {
			t.Fatalf("DeliveryClaim 1: (%+v, %v)", claim1, err)
		}

		// Disable plugin -> pre-send acquire returns ErrInstanceDisabled -> must release back to pending (NOT failed!).
		if _, err := h.mgr.SetPluginEnabled(ctx, inst.InstanceID, false); err != nil {
			t.Fatalf("SetPluginEnabled(false): %v", err)
		}
		h.mgr.TargetRunner().processClaimedDelivery(*claim1.Delivery, *claim1.Message, inst.InstanceID, 2*time.Second)
		got1, err := h.store.DeliveryGet(ctx, del1.Delivery.ID)
		if err != nil {
			t.Fatalf("DeliveryGet 1: %v", err)
		}
		if got1.Status != domain.DeliveryStatusPending || got1.AttemptCount != 0 {
			t.Fatalf("P1-14 disabled pre-send claim got status=%q attempts=%d, want pending + 0 attempts", got1.Status, got1.AttemptCount)
		}

		// Re-enable (keep paused), re-claim, then close Manager -> pre-send acquire returns ErrInstanceClosed -> release back to pending!
		if _, err := h.mgr.SetPluginEnabled(ctx, inst.InstanceID, true); err != nil {
			t.Fatalf("SetPluginEnabled(true): %v", err)
		}
		claim2, err := h.store.DeliveryClaim(ctx, domain.DeliveryClaimInput{
			TargetID: "tgt-p114",
			LeaseTTL: 30 * time.Second,
		})
		if err != nil || claim2.Delivery == nil {
			t.Fatalf("DeliveryClaim 2: (%+v, %v)", claim2, err)
		}
		h.mgr.mu.Lock()
		h.mgr.closed = true
		h.mgr.mu.Unlock()
		h.mgr.TargetRunner().processClaimedDelivery(*claim2.Delivery, *claim2.Message, inst.InstanceID, 2*time.Second)
		h.mgr.mu.Lock()
		h.mgr.closed = false
		h.mgr.mu.Unlock()

		got2, err := h.store.DeliveryGet(ctx, del1.Delivery.ID)
		if err != nil {
			t.Fatalf("DeliveryGet 2: %v", err)
		}
		if got2.Status != domain.DeliveryStatusPending || got2.AttemptCount != 0 {
			t.Fatalf("P1-14 closed pre-send claim got status=%q attempts=%d, want pending + 0 attempts", got2.Status, got2.AttemptCount)
		}
	})

	// Part 2: Concurrent shutdown ensures a slow Source sync does NOT starve an in-flight Target delivery.
	t.Run("slow_source_does_not_starve_target_shutdown", func(t *testing.T) {
		srcEntered := make(chan struct{}, 1)
		tgtEntered := make(chan struct{}, 1)
		tgtFinish := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/slow-src":
				select {
				case srcEntered <- struct{}{}:
				default:
				}
				// Block until canceled or test ends (longer than shutdown timeout).
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			case "/target":
				select {
				case tgtEntered <- struct{}{}:
				default:
				}
				select {
				case <-tgtFinish:
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
		}))
		defer srv.Close()

		h := newTestHarness(t, nil)
		srcPath := writeAuditPluginFile(t, "slow-src.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-slow-src",
  "name": "Slow Src",
  "version": "1.0.0",
  "role": "source",
  "entry": "slow-src.ts",
  "permissions": { "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["feed_url"] } },
  "config_schema": { "type": "object", "properties": { "feed_url": { "type": "string" } }, "required": ["feed_url"] }
}
*/
export async function sync() {
  await host.http.request({ method: "GET", url: host.config.get("feed_url") });
  return { committed: 0 };
}
`)
		tgtPath := writeAuditPluginFile(t, "fast-tgt.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-fast-tgt",
  "name": "Fast Tgt",
  "version": "1.0.0",
  "role": "target",
  "entry": "fast-tgt.ts",
  "permissions": { "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["endpoint_url"] } },
  "config_schema": { "type": "object", "properties": { "endpoint_url": { "type": "string" } }, "required": ["endpoint_url"] }
}
*/
export async function deliver(delivery) {
  await host.http.request({ method: "POST", url: host.config.get("endpoint_url"), body: delivery.delivery_id });
  return { outcome: "delivered", receipt: { ok: true } };
}
`)
		srcInst := installAuditPlugin(t, h.mgr, srcPath, map[string]any{"feed_url": srv.URL + "/slow-src"}, "")
		_ = installAuditPlugin(t, h.mgr, tgtPath, map[string]any{"endpoint_url": srv.URL + "/target"}, "tgt-p114-conc")

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-conc",
			ExternalID:  "ext-conc-1",
			Kind:        "note",
			Title:       "Conc",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-p114-conc",
			RequestID: "req-conc-1",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}

		go func() {
			_, _ = h.mgr.SyncNow(context.Background(), srcInst.InstanceID)
		}()

		select {
		case <-srcEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for slow source")
		}
		select {
		case <-tgtEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for target delivery")
		}

		// Allow target to finish 100ms after Close begins; both stop concurrently within 2s budget.
		go func() {
			time.Sleep(100 * time.Millisecond)
			close(tgtFinish)
		}()

		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		h.mgr.Close(closeCtx)

		got, err := h.store.DeliveryGet(ctx, delOut.Delivery.ID)
		if err != nil {
			t.Fatalf("DeliveryGet after Close: %v", err)
		}
		if got.Status != domain.DeliveryStatusDelivered {
			t.Fatalf("expected in-flight target delivery to complete during concurrent Close, got status=%q", got.Status)
		}
	})
}

// TestAuditPR2_P1_15_LifecycleSourceSchedulerLockOrderRace verifies P1-15:
// Concurrent enable/disable/pause/config/secrets mutations under lifecycleMu never leave ghost timers.
func TestAuditPR2_P1_15_LifecycleSourceSchedulerLockOrderRace(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, nil)
	srcPath := writeAuditPluginFile(t, "p115-src.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-p115",
  "name": "P1-15 Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "p115-src.ts",
  "permissions": { "secrets": ["api_key"] },
  "config_schema": { "type": "object", "properties": { "tag": { "type": "string" } } }
}
*/
export async function sync() { return { committed: 0 }; }
`)
	inst := installAuditPlugin(t, h.mgr, srcPath, map[string]any{"tag": "v0"}, "")

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				switch (idx + j) % 5 {
				case 0:
					_, _ = h.mgr.SetPluginEnabled(ctx, inst.InstanceID, j%2 == 0)
				case 1:
					_, _ = h.mgr.SetPluginPaused(ctx, inst.InstanceID, j%2 == 1)
				case 2:
					_, _ = h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
						InstanceID: inst.InstanceID,
						Config:     map[string]any{"tag": fmt.Sprintf("v-%d-%d", idx, j)},
					})
				case 3:
					_ = h.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"api_key": fmt.Sprintf("sec-%d-%d", idx, j)})
				case 4:
					_ = h.mgr.DeletePluginSecret(ctx, inst.InstanceID, "api_key")
				}
			}
		}()
	}
	wg.Wait()

	// Final explicit disable: MUST leave zero armed timer (no ghost timer!).
	if _, err := h.mgr.SetPluginEnabled(ctx, inst.InstanceID, false); err != nil {
		t.Fatalf("final SetPluginEnabled(false): %v", err)
	}
	ss := h.mgr.SourceScheduler()
	ss.mu.Lock()
	slot := ss.slots[inst.InstanceID]
	var scheduled bool
	var hasTimer bool
	if slot != nil {
		scheduled = slot.scheduled
		hasTimer = slot.timer != nil
	}
	ss.mu.Unlock()
	if scheduled || hasTimer {
		t.Fatalf("P1-15 ghost timer detected after final disable: scheduled=%v hasTimer=%v", scheduled, hasTimer)
	}
}

// TestAuditPR2_P1_16_SyncNowAndTestConnectionTrackedOnClose verifies P1-16:
// Active SyncNow and TestPluginConnection are canceled and waited before Manager.Close returns.
func TestAuditPR2_P1_16_SyncNowAndTestConnectionTrackedOnClose(t *testing.T) {
	syncEntered := make(chan struct{}, 1)
	probeEntered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sync":
			select {
			case syncEntered <- struct{}{}:
			default:
			}
		case "/probe":
			select {
			case probeEntered <- struct{}{}:
			default:
			}
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	st, err := store.Open(context.Background(), store.Options{DBPath: filepath.Join(t.TempDir(), "p116.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	mgr := NewManager(ManagerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  newMemSecretsStore(),
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}

	srcPath := writeAuditPluginFile(t, "p116.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-p116",
  "name": "P1-16",
  "version": "1.0.0",
  "role": "source",
  "entry": "p116.ts",
  "permissions": { "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["base_url"] } },
  "config_schema": { "type": "object", "properties": { "base_url": { "type": "string" } }, "required": ["base_url"] }
}
*/
export async function sync() {
  await host.http.request({ method: "GET", url: host.config.get("base_url") + "/sync" });
  return { committed: 0 };
}
export async function testConnection() {
  await host.http.request({ method: "GET", url: host.config.get("base_url") + "/probe" });
  return { ok: true };
}
`)
	inst := installAuditPlugin(t, mgr, srcPath, map[string]any{"base_url": srv.URL}, "")

	var syncDone, probeDone atomic.Bool
	go func() {
		_, _ = mgr.SyncNow(context.Background(), inst.InstanceID)
		syncDone.Store(true)
	}()
	go func() {
		_, _ = mgr.TestPluginConnection(context.Background(), inst.InstanceID)
		probeDone.Store(true)
	}()

	select {
	case <-syncEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SyncNow")
	}
	select {
	case <-probeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for TestPluginConnection")
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	mgr.Close(closeCtx)
	detach()
	bus.Close()
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	if !syncDone.Load() {
		t.Fatal("SyncNow goroutine was still running after Manager.Close returned")
	}
	if !probeDone.Load() {
		t.Fatal("TestPluginConnection goroutine was still running after Manager.Close returned")
	}
}

// TestAuditPR2_P2_10_To_P2_13_ErrorFormattingCleanupReuseAndCancel verifies P2-10, P2-11, P2-12, P2-13.
func TestAuditPR2_P2_10_To_P2_13_ErrorFormattingCleanupReuseAndCancel(t *testing.T) {
	ctx := context.Background()

	// P2-10(a): Missing secret via SecretsStoreProvider wraps ErrSecretNotFound + secrets.ErrSecretNotFound
	// WITHOUT redundant plugins.ErrSecretNotAuthorized.
	t.Run("P2_10_secret_not_found_no_extra_not_authorized", func(t *testing.T) {
		prov := NewSecretsStoreProvider(newMemSecretsStore())
		_, err := prov.GetSecret(ctx, "inst-1", "missing_ref")
		if !errors.Is(err, plugins.ErrSecretNotFound) || !errors.Is(err, secrets.ErrSecretNotFound) {
			t.Fatalf("expected ErrSecretNotFound + secrets.ErrSecretNotFound, got %v", err)
		}
		if errors.Is(err, plugins.ErrSecretNotAuthorized) {
			t.Fatalf("P2-10: GetSecret missing secret must not wrap redundant ErrSecretNotAuthorized: %v", err)
		}
		if strings.Contains(safeRedactionUnavailableSummary, "authorization check failed") {
			t.Fatalf("P2-10: fail-closed summary should not say authorization check failed: %q", safeRedactionUnavailableSummary)
		}
	})

	// P2-10(b) & P2-11 & P2-12: Plain-text last_error_summary, single artifact verification per delivery,
	// and complete map/worker cleanup on UninstallPlugin.
	t.Run("P2_10_11_12_target_summary_reuse_and_uninstall_cleanup", func(t *testing.T) {
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad payload"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		h := newTestHarness(t, nil)
		var verifyReads atomic.Int32
		h.mgr.beforeVerifyReadArtifact = func(_ domain.PluginInstance) {
			verifyReads.Add(1)
		}

		tgtPath := writeAuditPluginFile(t, "p210-tgt.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-p210-tgt",
  "name": "P2-10 Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "p210-tgt.ts",
  "permissions": { "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["endpoint_url"] } },
  "config_schema": { "type": "object", "properties": { "endpoint_url": { "type": "string" } }, "required": ["endpoint_url"] }
}
*/
export async function deliver(delivery) {
  const resp = await host.http.request({ method: "POST", url: host.config.get("endpoint_url"), body: delivery.delivery_id });
  if (resp.status >= 400) {
    return { outcome: "failed", error: { code: "http_400", message: "http_400: bad payload from upstream" } };
  }
  return { outcome: "delivered", receipt: { ok: true } };
}
`)
		tgtInst := installAuditPlugin(t, h.mgr, tgtPath, map[string]any{"endpoint_url": srv.URL}, "tgt-p210")

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-p210",
			ExternalID:  "ext-p210-1",
			Kind:        "note",
			Title:       "T",
			Content:     "C",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}

		verifyReads.Store(0)
		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-p210",
			RequestID: "req-p210-1",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}

		deadline := time.Now().Add(3 * time.Second)
		var settled domain.Delivery
		for time.Now().Before(deadline) {
			settled, _ = h.store.DeliveryGet(ctx, delOut.Delivery.ID)
			if settled.Status == domain.DeliveryStatusFailed {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if settled.Status != domain.DeliveryStatusFailed {
			t.Fatalf("expected failed delivery, got %+v", settled)
		}

		// P2-12: Single delivery should verify/read artifact at most once (not twice!).
		if reads := verifyReads.Load(); reads != 1 {
			t.Fatalf("P2-12: expected 1 artifact read for single delivery, got %d", reads)
		}

		// P2-10: last_error_summary must be clean plain text (no raw JSON braces, no duplicate code prefix).
		updatedInst, err := h.store.PluginInstanceGet(ctx, tgtInst.InstanceID)
		if err != nil {
			t.Fatalf("PluginInstanceGet: %v", err)
		}
		if updatedInst.LastErrorSummary == nil {
			t.Fatal("expected non-nil LastErrorSummary")
		}
		if strings.HasPrefix(*updatedInst.LastErrorSummary, "{") || strings.Contains(*updatedInst.LastErrorSummary, "http_400: http_400:") {
			t.Fatalf("P2-10: unexpected raw JSON or duplicate prefix in last_error_summary: %q", *updatedInst.LastErrorSummary)
		}
		if *updatedInst.LastErrorSummary != "bad payload from upstream" {
			t.Fatalf("P2-10: last_error_summary = %q, want %q", *updatedInst.LastErrorSummary, "bad payload from upstream")
		}

		// P2-11: Uninstall target plugin cleans up r.workers[targetID], m.lifecycleLocks[id], m.instanceGen[id].
		if err := h.mgr.UninstallPlugin(ctx, tgtInst.InstanceID); err != nil {
			t.Fatalf("UninstallPlugin: %v", err)
		}
		tr := h.mgr.TargetRunner()
		tr.mu.Lock()
		_, hasWorker := tr.workers["tgt-p210"]
		tr.mu.Unlock()
		if hasWorker {
			t.Fatal("P2-11: expected retired target worker removed from r.workers")
		}
		h.mgr.mu.Lock()
		_, hasLock := h.mgr.lifecycleLocks[tgtInst.InstanceID]
		_, hasGen := h.mgr.instanceGen[tgtInst.InstanceID]
		h.mgr.mu.Unlock()
		if hasLock || hasGen {
			t.Fatalf("P2-11: expected lifecycleLocks/instanceGen cleaned on uninstall (lock=%v gen=%v)", hasLock, hasGen)
		}
	})

	// P2-13: Caller-canceled SyncNow does NOT mark error or escalate backoff; last_run_at uses finish time.
	t.Run("P2_13_caller_cancel_vs_timeout_and_finish_timestamp", func(t *testing.T) {
		clk := &advancingClock{now: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)}
		entered := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/block" {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				return
			}
			// Advance clock during sync to verify last_run_at records finish time, not start time!
			clk.Advance(5 * time.Second)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		h := newTestHarness(t, func(m *ManagerOptions, s *store.Options) {
			m.Clock = clk
			s.Clock = clk
		})

		srcPath := writeAuditPluginFile(t, "p213-src.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-p213",
  "name": "P2-13 Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "p213-src.ts",
  "permissions": { "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["url"] } },
  "config_schema": { "type": "object", "properties": { "url": { "type": "string" } }, "required": ["url"] }
}
*/
export async function sync() {
  await host.http.request({ method: "GET", url: host.config.get("url") });
  return { committed: 0 };
}
`)
		inst := installAuditPlugin(t, h.mgr, srcPath, map[string]any{"url": srv.URL + "/block"}, "")

		// 1. Caller cancels manual SyncNow -> must return context.Canceled and NOT mark plugin error / backoff.
		callerCtx, callerCancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := h.mgr.SyncNow(callerCtx, inst.InstanceID)
			errCh <- err
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SyncNow HTTP call")
		}
		callerCancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller-canceled SyncNow err = %v, want context.Canceled", err)
		}
		afterCancel, err := h.store.PluginInstanceGet(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("PluginInstanceGet: %v", err)
		}
		if afterCancel.Status == domain.PluginStatusError {
			t.Fatalf("P2-13: caller-canceled SyncNow must NOT mark plugin status=error (got %+v)", afterCancel)
		}

		// 2. Successful SyncNow records finish timestamp in last_run_at (not start timestamp).
		if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
			InstanceID: inst.InstanceID,
			Config:     map[string]any{"url": srv.URL + "/ok"},
		}); err != nil {
			t.Fatalf("UpdatePluginConfig: %v", err)
		}
		startISO := domain.FormatUTC(clk.Now())
		if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
			t.Fatalf("SyncNow ok: %v", err)
		}
		endISO := domain.FormatUTC(clk.Now())
		if startISO == endISO {
			t.Fatal("expected clock to advance during sync")
		}
		afterOK, err := h.store.PluginInstanceGet(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("PluginInstanceGet ok: %v", err)
		}
		if afterOK.LastRunAt == nil || *afterOK.LastRunAt != endISO {
			t.Fatalf("P2-13: last_run_at = %v, want finish timestamp %q (start was %q)", afterOK.LastRunAt, endISO, startISO)
		}

		// P2-11: Uninstalling source cleans up s.slots[id].
		if err := h.mgr.UninstallPlugin(ctx, inst.InstanceID); err != nil {
			t.Fatalf("UninstallPlugin source: %v", err)
		}
		ss := h.mgr.SourceScheduler()
		ss.mu.Lock()
		_, hasSlot := ss.slots[inst.InstanceID]
		ss.mu.Unlock()
		if hasSlot {
			t.Fatal("P2-11: expected source slot deleted from s.slots on uninstall")
		}
	})
}

type advancingClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *advancingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *advancingClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}
