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
		var updatedInst domain.PluginInstance
		var instErr error
		for time.Now().Before(deadline) {
			settled, _ = h.store.DeliveryGet(ctx, delOut.Delivery.ID)
			updatedInst, instErr = h.store.PluginInstanceGet(ctx, tgtInst.InstanceID)
			if settled.Status == domain.DeliveryStatusFailed && instErr == nil && updatedInst.LastErrorSummary != nil {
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
		if instErr != nil {
			t.Fatalf("PluginInstanceGet: %v", instErr)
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
		workerDeadline := time.Now().Add(2 * time.Second)
		hasWorker := true
		for time.Now().Before(workerDeadline) {
			tr.mu.Lock()
			_, hasWorker = tr.workers["tgt-p210"]
			tr.mu.Unlock()
			if !hasWorker {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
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

// TestAuditPR2_R1_PausedTargetAfterClaimDoesNotDeliver deterministically verifies R1:
// pausing a Target right after delivery.claimed (before re-verification or MarkDeliverySendAttempted)
// releases the unsent claim back to pending with attempt_count=0, send_attempted=false, and zero HTTP sends.
func TestAuditPR2_R1_PausedTargetAfterClaimDoesNotDeliver(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, hookPoint string) {
		var sendHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sendHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		var (
			pauseOnce sync.Once
			pausedCh  = make(chan struct{})
			tgtIDRef  atomic.Value
		)
		var mgrRef atomic.Pointer[Manager]

		h := newTestHarness(t, func(m *ManagerOptions, _ *store.Options) {
			if hookPoint == "before_mark" {
				m.beforeMarkSendAttempted = func(del domain.Delivery) {
					pauseOnce.Do(func() {
						instID, _ := tgtIDRef.Load().(string)
						if mgr := mgrRef.Load(); mgr != nil && instID != "" {
							_, _ = mgr.SetPluginPaused(context.Background(), instID, true)
						}
						close(pausedCh)
					})
				}
			}
		})
		mgrRef.Store(h.mgr)

		tgtPath := writeAuditPluginFile(t, "r1-tgt-"+hookPoint+".ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r1-tgt",
  "name": "R1 Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "r1-tgt.ts",
  "permissions": { "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["url"] } },
  "config_schema": { "type": "object", "properties": { "url": { "type": "string" } }, "required": ["url"] }
}
*/
export async function deliver(delivery, message) {
  await host.http.request({ method: "POST", url: host.config.get("url"), body: JSON.stringify({ id: delivery.delivery_id }) });
  return { outcome: "delivered", receipt: { ok: true } };
}
`)
		tgtInst := installAuditPlugin(t, h.mgr, tgtPath, map[string]any{"url": srv.URL + "/send"}, "tgt-r1")
		tgtIDRef.Store(tgtInst.InstanceID)

		if hookPoint == "after_claim" {
			h.mgr.TargetRunner().afterDeliveryClaim = func(del domain.Delivery) {
				pauseOnce.Do(func() {
					_, _ = h.mgr.SetPluginPaused(context.Background(), tgtInst.InstanceID, true)
					close(pausedCh)
				})
			}
		}

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-r1",
			ExternalID:  "ext-r1-" + hookPoint,
			Kind:        "note",
			Title:       "R1",
			Content:     "pause after claim",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}

		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-r1",
			RequestID: "req-r1-" + hookPoint,
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}

		select {
		case <-pausedCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s pause hook", hookPoint)
		}

		// Wait for unsent claim to return to pending with attempt_count=0 and send_attempted=false.
		deadline := time.Now().Add(3 * time.Second)
		var cur domain.Delivery
		for time.Now().Before(deadline) {
			cur, err = h.store.DeliveryGet(ctx, delOut.Delivery.ID)
			if err == nil && cur.Status == domain.DeliveryStatusPending && cur.ClaimID == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if cur.Status != domain.DeliveryStatusPending || cur.ClaimID != nil {
			t.Fatalf("R1(%s): expected delivery released back to pending, got status=%s claim=%v attempts=%d sendAttempted=%v",
				hookPoint, cur.Status, cur.ClaimID, cur.AttemptCount, cur.SendAttempted)
		}
		if cur.AttemptCount != 0 {
			t.Fatalf("R1(%s): attempt_count = %d, want 0", hookPoint, cur.AttemptCount)
		}
		if cur.SendAttempted {
			t.Fatalf("R1(%s): expected send_attempted=false", hookPoint)
		}
		if hits := sendHits.Load(); hits != 0 {
			t.Fatalf("R1(%s): paused target sent %d HTTP requests, want 0", hookPoint, hits)
		}
		instAfter, err := h.store.PluginInstanceGet(ctx, tgtInst.InstanceID)
		if err != nil || !instAfter.Paused {
			t.Fatalf("R1(%s): expected target instance paused=true, got %+v (err=%v)", hookPoint, instAfter, err)
		}

		// Verify unpausing delivers normally with attempt_count=1 and 1 HTTP hit.
		if _, err := h.mgr.SetPluginPaused(ctx, tgtInst.InstanceID, false); err != nil {
			t.Fatalf("SetPluginPaused(false): %v", err)
		}
		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			cur, err = h.store.DeliveryGet(ctx, delOut.Delivery.ID)
			if err == nil && cur.Status == domain.DeliveryStatusDelivered {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if cur.Status != domain.DeliveryStatusDelivered || cur.AttemptCount != 1 || sendHits.Load() != 1 {
			t.Fatalf("R1(%s): after unpause got status=%s attempts=%d hits=%d",
				hookPoint, cur.Status, cur.AttemptCount, sendHits.Load())
		}
	}

	t.Run("after_claim_before_reverify", func(t *testing.T) { runCase(t, "after_claim") })
	t.Run("before_mark_send_attempted", func(t *testing.T) { runCase(t, "before_mark") })
}

// TestAuditPR2_R2_UninstallActiveTargetSettlesOrphansAndCleansLocks deterministically verifies R2:
//  1. Pausing delivery #1 in-flight -> creating pending delivery #2 -> uninstalling the Target ->
//     reinstalling a new Target with the SAME target_id + creating delivery #3 -> releasing delivery #1
//     settles both old deliveries (#1 and #2) cleanly while delivery #3 for the new instance succeeds.
//  2. No stale lifecycleLocks / instanceGen / diags entry remains for the uninstalled instance after worker exit.
func TestAuditPR2_R2_UninstallActiveTargetSettlesOrphansAndCleansLocks(t *testing.T) {
	ctx := context.Background()

	var (
		hits1     atomic.Int32
		hits2     atomic.Int32
		d1Entered = make(chan struct{})
		d1Release = make(chan struct{})
		enterOnce sync.Once
	)
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits1.Add(1)
		enterOnce.Do(func() { close(d1Entered) })
		<-d1Release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits2.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv2.Close()

	h := newTestHarness(t, nil)

	tgtPath := writeAuditPluginFile(t, "r2-tgt.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r2-tgt",
  "name": "R2 Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "r2-tgt.ts",
  "permissions": { "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["url"] } },
  "config_schema": { "type": "object", "properties": { "url": { "type": "string" } }, "required": ["url"] }
}
*/
export async function deliver(delivery, message) {
  await host.http.request({ method: "POST", url: host.config.get("url"), body: JSON.stringify({ id: delivery.delivery_id }) });
  return { outcome: "delivered", receipt: { ok: true } };
}
`)
	inst1 := installAuditPlugin(t, h.mgr, tgtPath, map[string]any{"url": srv1.URL + "/send"}, "tgt-r2")

	createMsg := func(ext string) string {
		t.Helper()
		m, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-r2",
			ExternalID:  ext,
			Kind:        "note",
			Title:       "R2 " + ext,
			Content:     "body " + ext,
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate(%s): %v", ext, err)
		}
		return m.Message.ID
	}

	// 1. Create delivery #1 and wait until worker #1 is blocked in-flight inside deliver().
	m1 := createMsg("ext-r2-1")
	d1Out, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m1,
		TargetID:  "tgt-r2",
		RequestID: "req-r2-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d1: %v", err)
	}
	select {
	case <-d1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for d1 to enter deliver()")
	}

	// 2. Create pending delivery #2 bound to old inst1 while d1 is still claimed.
	m2 := createMsg("ext-r2-2")
	d2Out, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m2,
		TargetID:  "tgt-r2",
		RequestID: "req-r2-2",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d2: %v", err)
	}

	// 3. Uninstall active target inst1 while d1 is in-flight and d2 is pending.
	if err := h.mgr.UninstallPlugin(ctx, inst1.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin inst1: %v", err)
	}

	// 4. Reinstall a brand-new Target plugin reusing the EXACT SAME target_id="tgt-r2",
	//    and create delivery #3 before releasing d1 so retiring worker #1 runs concurrently.
	inst2 := installAuditPlugin(t, h.mgr, tgtPath, map[string]any{"url": srv2.URL + "/send"}, "tgt-r2")
	m3 := createMsg("ext-r2-3")
	d3Out, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m3,
		TargetID:  "tgt-r2",
		RequestID: "req-r2-3",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d3: %v", err)
	}

	// 5. Release d1 so old worker #1 finishes reporting & exits.
	close(d1Release)

	deadline := time.Now().Add(4 * time.Second)
	var d1, d2, d3 domain.Delivery
	for time.Now().Before(deadline) {
		d1, _ = h.store.DeliveryGet(ctx, d1Out.Delivery.ID)
		d2, _ = h.store.DeliveryGet(ctx, d2Out.Delivery.ID)
		d3, _ = h.store.DeliveryGet(ctx, d3Out.Delivery.ID)
		if d1.Status != domain.DeliveryStatusClaimed &&
			d1.Status != domain.DeliveryStatusPending &&
			d2.Status == domain.DeliveryStatusFailed &&
			d3.Status == domain.DeliveryStatusDelivered {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if d1.Status == domain.DeliveryStatusClaimed || d1.Status == domain.DeliveryStatusPending {
		t.Fatalf("R2: expected d1 to reach terminal state, got %+v", d1)
	}
	if d2.Status != domain.DeliveryStatusFailed {
		t.Fatalf("R2: expected orphaned pending d2 to settle to failed, got %+v", d2)
	}
	if hits1.Load() != 1 {
		t.Fatalf("R2: old target endpoint hits = %d, want 1 (d2 must never be sent)", hits1.Load())
	}
	if d3.Status != domain.DeliveryStatusDelivered || hits2.Load() != 1 {
		t.Fatalf("R2: reinstalled target delivery d3 harmed: status=%s hits2=%d", d3.Status, hits2.Load())
	}

	// Uninstall inst2 as well so we can wait for workerWG to drain cleanly without stopping harness early,
	// or poll until inst1's lifecycleLock is reclaimed after w1 completes recordTargetRun.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mgr.mu.Lock()
		_, hasLock := h.mgr.lifecycleLocks[inst1.InstanceID]
		_, hasGen := h.mgr.instanceGen[inst1.InstanceID]
		_, hasDiag := h.mgr.diags[inst1.InstanceID]
		h.mgr.mu.Unlock()
		if !hasLock && !hasGen && !hasDiag {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	h.mgr.mu.Lock()
	_, hasLock := h.mgr.lifecycleLocks[inst1.InstanceID]
	_, hasGen := h.mgr.instanceGen[inst1.InstanceID]
	_, hasDiag := h.mgr.diags[inst1.InstanceID]
	h.mgr.mu.Unlock()
	if hasLock || hasGen || hasDiag {
		t.Fatalf("R2: stale maps leaked for uninstalled inst1 (lifecycleLock=%v instanceGen=%v diags=%v)",
			hasLock, hasGen, hasDiag)
	}

	// Cleanup inst2 and confirm workerWG drains cleanly.
	if err := h.mgr.UninstallPlugin(ctx, inst2.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin inst2: %v", err)
	}
	tr := h.mgr.TargetRunner()
	waitDone := make(chan struct{})
	go func() {
		tr.workerWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("R2: timed out waiting for retired target workers to exit")
	}
}

// TestAuditPR2_R3_ShutdownBudgetExpiredCleanupDoesNotHitClosedSQLite deterministically verifies R3:
// when Manager.Close hits a 100ms shutdown budget while SyncNow cleanup is blocked waiting on a lock,
// closing SQLiteStore immediately afterward and then releasing the lock produces zero
// "sql: database is closed" errors and never deadlocks.
func TestAuditPR2_R3_ShutdownBudgetExpiredCleanupDoesNotHitClosedSQLite(t *testing.T) {
	ctx := context.Background()

	syncEntered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case syncEntered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r3.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	defer bus.Close()
	sec := newMemSecretsStore()
	mgr := NewManager(ManagerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  sec,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}

	srcPath := writeAuditPluginFile(t, "r3-src.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r3-src",
  "name": "R3 Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "r3-src.ts",
  "permissions": { "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["url"] } },
  "config_schema": { "type": "object", "properties": { "url": { "type": "string" } }, "required": ["url"] }
}
*/
export async function sync() {
  await host.http.request({ method: "GET", url: host.config.get("url") });
  return { committed: 0 };
}
`)
	inst := installAuditPlugin(t, mgr, srcPath, map[string]any{"url": srv.URL + "/hang"}, "")

	var (
		cleanupErrMu sync.Mutex
		cleanupErrs  []error
		hookEntered  = make(chan struct{})
		hookOnce     sync.Once
	)
	ss := mgr.SourceScheduler()
	ss.onStoreCleanupErr = func(err error) {
		cleanupErrMu.Lock()
		cleanupErrs = append(cleanupErrs, err)
		cleanupErrMu.Unlock()
	}
	// Hold instance lifecycle lock across shutdown budget + store.Close() so releaseRunningIfTokenOwner
	// genuinely blocks waiting on the lock until AFTER SQLiteStore is closed.
	var unlockHeldLock func()
	lockHeld := make(chan struct{})
	ss.beforeReleaseExpiredRunning = func(_ domain.PluginInstance, _ uint64) {
		hookOnce.Do(func() { close(hookEntered) })
		<-lockHeld
	}

	syncDone := make(chan error, 1)
	go func() {
		_, runErr := mgr.SyncNow(context.Background(), inst.InstanceID)
		syncDone <- runErr
	}()

	select {
	case <-syncEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SyncNow HTTP request")
	}

	// Acquire lifecycle lock right before Close(100ms) so releaseRunningIfTokenOwner waits on it.
	unlockHeldLock = mgr.lockInstanceLifecycle(inst.InstanceID)
	close(lockHeld)

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	closeDone := make(chan struct{})
	go func() {
		mgr.Close(closeCtx)
		close(closeDone)
	}()

	select {
	case <-hookEntered:
	case <-time.After(3 * time.Second):
		unlockHeldLock()
		closeCancel()
		t.Fatal("timed out waiting for SyncNow cleanup hook")
	}

	// Manager.Close must finish promptly when the 100ms shutdown budget expires (must not deadlock on held lifecycle lock).
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		unlockHeldLock()
		closeCancel()
		t.Fatal("R3: Manager.Close deadlocked while cleanup held/waited on lifecycle lock")
	}
	closeCancel()

	// Immediately close SQLiteStore (same order as AppService.Close).
	if err := st.Close(); err != nil {
		unlockHeldLock()
		t.Fatalf("store.Close: %v", err)
	}

	// Now release the held lifecycle lock so SyncNow's cleanup enters releaseRunningIfTokenOwner AFTER store.Close().
	unlockHeldLock()

	select {
	case <-syncDone:
	case <-time.After(3 * time.Second):
		t.Fatal("R3: SyncNow cleanup goroutine deadlocked after releasing lock")
	}

	cleanupErrMu.Lock()
	errsCopy := append([]error(nil), cleanupErrs...)
	cleanupErrMu.Unlock()
	if len(errsCopy) > 0 {
		t.Fatalf("R3: expected zero SQLite cleanup errors after store.Close(), got %v", errsCopy)
	}
}

// TestAuditPR2_R4_OnResumeStaleSnapshotDoesNotResurrectSource deterministically verifies R4:
// when a Source is uninstalled, disabled, or paused between OnResume's PluginInstanceList snapshot
// and per-instance re-arming, OnResume must never recreate slots or arm ghost timers.
func TestAuditPR2_R4_OnResumeStaleSnapshotDoesNotResurrectSource(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, func(m *ManagerOptions, _ *store.Options) {
		m.ResumeJitterMax = 10 * time.Second
		m.RandInt63n = func(n int64) int64 { return n - 1 }
	})

	srcPath := writeAuditPluginFile(t, "r4-src.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r4-src",
  "name": "R4 Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "r4-src.ts",
  "config_schema": { "type": "object", "properties": { "tag": { "type": "string" } } }
}
*/
export async function sync() {
  return { committed: 0 };
}
`)
	srcUninstall := installAuditPlugin(t, h.mgr, srcPath, map[string]any{"tag": "uninstall"}, "")
	srcDisable := installAuditPlugin(t, h.mgr, srcPath, map[string]any{"tag": "disable"}, "")
	srcPause := installAuditPlugin(t, h.mgr, srcPath, map[string]any{"tag": "pause"}, "")
	srcActive := installAuditPlugin(t, h.mgr, srcPath, map[string]any{"tag": "active"}, "")

	snapshotTaken := make(chan struct{})
	allowRearm := make(chan struct{})
	var snapOnce sync.Once

	ss := h.mgr.SourceScheduler()
	ss.beforeOnResumeRearm = func() {
		snapOnce.Do(func() { close(snapshotTaken) })
		<-allowRearm
	}

	resumeDone := make(chan struct{})
	go func() {
		h.mgr.OnResume()
		close(resumeDone)
	}()

	select {
	case <-snapshotTaken:
	case <-time.After(3 * time.Second):
		close(allowRearm)
		t.Fatal("timed out waiting for OnResume snapshot")
	}

	// Mutate three instances AFTER OnResume took its PluginInstanceList snapshot.
	if err := h.mgr.UninstallPlugin(ctx, srcUninstall.InstanceID); err != nil {
		close(allowRearm)
		t.Fatalf("UninstallPlugin: %v", err)
	}
	if _, err := h.mgr.SetPluginEnabled(ctx, srcDisable.InstanceID, false); err != nil {
		close(allowRearm)
		t.Fatalf("SetPluginEnabled(false): %v", err)
	}
	if _, err := h.mgr.SetPluginPaused(ctx, srcPause.InstanceID, true); err != nil {
		close(allowRearm)
		t.Fatalf("SetPluginPaused(true): %v", err)
	}

	close(allowRearm)
	select {
	case <-resumeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnResume to complete")
	}

	ss.mu.Lock()
	_, hasUninstalledSlot := ss.slots[srcUninstall.InstanceID]
	disableSlot := ss.slots[srcDisable.InstanceID]
	pauseSlot := ss.slots[srcPause.InstanceID]
	activeSlot := ss.slots[srcActive.InstanceID]
	disableArmed := disableSlot != nil && (disableSlot.scheduled || disableSlot.timer != nil)
	pauseArmed := pauseSlot != nil && (pauseSlot.scheduled || pauseSlot.timer != nil)
	activeArmed := activeSlot != nil && activeSlot.scheduled && activeSlot.timer != nil
	ss.mu.Unlock()

	if hasUninstalledSlot {
		t.Fatal("R4: OnResume resurrected slot for uninstalled Source")
	}
	if disableArmed {
		t.Fatal("R4: OnResume armed ghost timer for disabled Source")
	}
	if pauseArmed {
		t.Fatal("R4: OnResume armed ghost timer for paused Source")
	}
	if !activeArmed {
		t.Fatal("R4: expected active Source to be re-armed by OnResume")
	}

	h.mgr.mu.Lock()
	_, hasUninstalledLock := h.mgr.lifecycleLocks[srcUninstall.InstanceID]
	h.mgr.mu.Unlock()
	if hasUninstalledLock {
		t.Fatal("R4: expected no stale lifecycleLock for uninstalled Source after OnResume")
	}
}

type blockingDeleteSecretsStore struct {
	secrets.SecretsStore
	enterOnce sync.Once
	enteredCh chan struct{}
	releaseCh chan struct{}
}

func (b *blockingDeleteSecretsStore) Delete(key string) error {
	b.enterOnce.Do(func() { close(b.enteredCh) })
	<-b.releaseCh
	return b.SecretsStore.Delete(key)
}

// TestAuditPR2_R2a_ConcurrentReinstallDuringUninstallSecretsDeleteWakesNewTarget deterministically
// reproduces R2-a:
//  1. Old Target inst1 has an active worker in r.workers[target_id] blocked on delivery #1.
//  2. UninstallPlugin(inst1) commits DB deletion and pauses inside SecretsStore.Delete() before
//     calling RetireTargetInstance().
//  3. A new Target inst2 reusing the SAME target_id is installed and delivery #2 is created,
//     routing its WakeTarget() into the still-registered old worker.
//  4. SecretsStore.Delete() resumes -> RetireTargetInstance() detaches/retires the old worker ->
//     delivery #1 finishes -> old worker exits.
//  5. Delivery #2 for inst2 MUST be picked up by a newly spawned worker and reach delivered.
func TestAuditPR2_R2a_ConcurrentReinstallDuringUninstallSecretsDeleteWakesNewTarget(t *testing.T) {
	ctx := context.Background()

	var (
		hits1     atomic.Int32
		hits2     atomic.Int32
		d1Entered = make(chan struct{})
		d1Release = make(chan struct{})
		d1Once    sync.Once
	)
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits1.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits2.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv2.Close()

	st, err := store.Open(ctx, store.Options{
		DBPath:   filepath.Join(t.TempDir(), "r2a.sqlite"),
		LeaseTTL: 4 * time.Second,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detachBus := bus.AttachStore(st)

	blockSec := &blockingDeleteSecretsStore{
		SecretsStore: newMemSecretsStore(),
		enteredCh:    make(chan struct{}),
		releaseCh:    make(chan struct{}),
	}
	mgr := NewManager(ManagerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  blockSec,
		LeaseTTL: 4 * time.Second,
		beforeSubmitReport: func(_ domain.Delivery) {
			d1Once.Do(func() {
				close(d1Entered)
				<-d1Release
			})
		},
	})
	if err := mgr.Start(ctx); err != nil {
		detachBus()
		bus.Close()
		_ = st.Close()
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mgr.Close(closeCtx)
		detachBus()
		bus.Close()
		_ = st.Close()
	})

	tgtPath := writeAuditPluginFile(t, "r2a-tgt.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r2a-tgt",
  "name": "R2-a Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "r2a-tgt.ts",
  "permissions": {
    "secrets": ["api_key"],
    "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["url"] }
  },
  "config_schema": { "type": "object", "properties": { "url": { "type": "string" } }, "required": ["url"] }
}
*/
export async function deliver(delivery, message) {
  await host.http.request({ method: "POST", url: host.config.get("url"), body: JSON.stringify({ id: delivery.delivery_id }) });
  return { outcome: "delivered", receipt: { ok: true } };
}
`)

	preview, err := mgr.PreviewArtifact(tgtPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst1, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		ArtifactPath:           tgtPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"url": srv1.URL + "/send"},
		Secrets:                map[string]string{"api_key": "secret-old"},
		TargetID:               "tgt-r2a",
	})
	if err != nil {
		t.Fatalf("InstallPlugin inst1: %v", err)
	}

	m1, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "src-r2a", ExternalID: "ext-r2a-1", Kind: "note", Title: "M1", Content: "C1", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate m1: %v", err)
	}
	d1Out, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m1.Message.ID,
		TargetID:  "tgt-r2a",
		RequestID: "req-r2a-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d1: %v", err)
	}
	select {
	case <-d1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for d1 to enter BeforeSubmitReport")
	}

	// Start UninstallPlugin(inst1): it deletes DB rows, then blocks inside SecretsStore.Delete()
	// BEFORE RetireTargetInstance() can remove the old worker from r.workers["tgt-r2a"].
	uninstallErrCh := make(chan error, 1)
	go func() {
		uninstallErrCh <- mgr.UninstallPlugin(context.Background(), inst1.InstanceID)
	}()
	select {
	case <-blockSec.enteredCh:
	case <-time.After(3 * time.Second):
		close(blockSec.releaseCh)
		close(d1Release)
		t.Fatal("timed out waiting for UninstallPlugin to enter SecretsStore.Delete")
	}

	// Concurrently reinstall inst2 with the EXACT SAME target_id="tgt-r2a" and create delivery d2.
	// Its WakeTarget("tgt-r2a") is delivered into the still-registered old worker!
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		ArtifactPath:           tgtPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"url": srv2.URL + "/send"},
		Secrets:                map[string]string{"api_key": "secret-new"},
		TargetID:               "tgt-r2a",
	}); err != nil {
		close(blockSec.releaseCh)
		close(d1Release)
		t.Fatalf("InstallPlugin inst2: %v", err)
	}

	m2, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "src-r2a", ExternalID: "ext-r2a-2", Kind: "note", Title: "M2", Content: "C2", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		close(blockSec.releaseCh)
		close(d1Release)
		t.Fatalf("MessageCreate m2: %v", err)
	}
	d2Out, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m2.Message.ID,
		TargetID:  "tgt-r2a",
		RequestID: "req-r2a-2",
	})
	if err != nil {
		close(blockSec.releaseCh)
		close(d1Release)
		t.Fatalf("DeliveryCreate d2: %v", err)
	}

	// Resume SecretsStore.Delete() so RetireTargetInstance() detaches/retires the old worker,
	// then release d1 so the old worker finishes and exits.
	close(blockSec.releaseCh)
	if uErr := <-uninstallErrCh; uErr != nil {
		close(d1Release)
		t.Fatalf("UninstallPlugin inst1: %v", uErr)
	}
	close(d1Release)

	deadline := time.Now().Add(4 * time.Second)
	var d1, d2 domain.Delivery
	for time.Now().Before(deadline) {
		d1, _ = st.DeliveryGet(ctx, d1Out.Delivery.ID)
		d2, _ = st.DeliveryGet(ctx, d2Out.Delivery.ID)
		if d1.Status == domain.DeliveryStatusDelivered && d2.Status == domain.DeliveryStatusDelivered {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if d2.Status != domain.DeliveryStatusDelivered || hits2.Load() != 1 {
		t.Fatalf("R2-a: new target delivery d2 lost wakeup after old worker retired: status=%s hits2=%d (d1=%s hits1=%d)",
			d2.Status, hits2.Load(), d1.Status, hits1.Load())
	}
}

// TestAuditPR2_R3a_ReapprovalRecheckAfterShutdownTimeoutDoesNotHitClosedSQLite deterministically
// reproduces R3-a: verifyInstanceArtifactForGen's persisted reapproval_required re-check branch
// must be guarded by enterStoreAccess so post-timeout store.Close() returns ErrInstanceClosed
// instead of hitting closed SQLite with "sql: database is closed".
func TestAuditPR2_R3a_ReapprovalRecheckAfterShutdownTimeoutDoesNotHitClosedSQLite(t *testing.T) {
	ctx := context.Background()

	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r3a.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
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

	origCode := `/* @postperch-manifest
{
  "id": "postperch.audit-r3a-src",
  "name": "R3-a Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "r3a-src.ts"
}
*/
export async function sync() { return { committed: 0 }; }
`
	srcPath := writeAuditPluginFile(t, "r3a-src.ts", origCode)
	inst := installAuditPlugin(t, mgr, srcPath, nil, "")

	// Tamper artifact so SyncNow persists status=reapproval_required, then restore original bytes
	// so Gate 1 & Gate 2 pass and verifyInstanceArtifactForGen enters the reapproval_required re-check.
	if err := os.WriteFile(srcPath, []byte(origCode+"\n// tampered\n"), 0o600); err != nil {
		t.Fatalf("tamper artifact: %v", err)
	}
	if _, err := mgr.SyncNow(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("expected ErrApprovalRequired on tampered SyncNow, got %v", err)
	}
	if err := os.WriteFile(srcPath, []byte(origCode), 0o600); err != nil {
		t.Fatalf("restore artifact: %v", err)
	}

	recheckEntered := make(chan struct{})
	allowRecheck := make(chan struct{})
	var enterOnce sync.Once
	mgr.beforeReapprovalRecheck = func(_ domain.PluginInstance) {
		enterOnce.Do(func() { close(recheckEntered) })
		<-allowRecheck
	}

	syncErrCh := make(chan error, 1)
	go func() {
		_, runErr := mgr.SyncNow(context.Background(), inst.InstanceID)
		syncErrCh <- runErr
	}()

	select {
	case <-recheckEntered:
	case <-time.After(3 * time.Second):
		close(allowRecheck)
		t.Fatal("timed out waiting for beforeReapprovalRecheck hook")
	}

	// Shut down Manager with a 100ms budget while SyncNow is paused inside reapproval re-check,
	// then immediately close SQLiteStore (matching AppService.Close).
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	closeDone := make(chan struct{})
	go func() {
		mgr.Close(closeCtx)
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(3 * time.Second):
		close(allowRecheck)
		closeCancel()
		t.Fatal("R3-a: Manager.Close deadlocked while SyncNow paused in reapproval re-check")
	}
	closeCancel()

	if err := st.Close(); err != nil {
		close(allowRecheck)
		t.Fatalf("store.Close: %v", err)
	}

	// Release hook after SQLiteStore is closed: verifyInstanceArtifactForGen must abort cleanly.
	close(allowRecheck)
	var syncErr error
	select {
	case syncErr = <-syncErrCh:
	case <-time.After(3 * time.Second):
		t.Fatal("R3-a: SyncNow deadlocked after releasing beforeReapprovalRecheck")
	}
	if !errors.Is(syncErr, plugins.ErrInstanceClosed) {
		t.Fatalf("R3-a: expected plugins.ErrInstanceClosed after store sealed, got %v", syncErr)
	}
	if strings.Contains(strings.ToLower(syncErr.Error()), "database is closed") {
		t.Fatalf("R3-a: hit closed SQLite database: %v", syncErr)
	}
}

// TestAuditPR2_R3b_SyncCommitListenerCallingManagerCloseDoesNotDeadlock deterministically
// reproduces R3-b: a synchronous EventBus delivery.failed listener fired during
// RetireTargetInstance -> SettleOrphanedPendingDeliveriesForTargetInstance calling Manager.Close()
// must NOT self-deadlock on storeAccessMu and must finish cleanly with zero DB errors.
func TestAuditPR2_R3b_SyncCommitListenerCallingManagerCloseDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()

	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r3b.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detachBus := bus.AttachStore(st)
	defer func() {
		detachBus()
		bus.Close()
	}()

	mgr := NewManager(ManagerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  newMemSecretsStore(),
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}

	tgtPath := writeAuditPluginFile(t, "r3b-tgt.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r3b-tgt",
  "name": "R3-b Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "r3b-tgt.ts"
}
*/
export async function deliver() { return { outcome: "delivered" }; }
`)
	preview, err := mgr.PreviewArtifact(tgtPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	tgtInst, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		ArtifactPath:           tgtPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Paused:                 true, // keep delivery pending until UninstallPlugin settles it
		TargetID:               "tgt-r3b",
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "src-r3b", ExternalID: "ext-r3b-1", Kind: "note", Title: "R3b", Content: "C", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-r3b",
		RequestID: "req-r3b-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}

	closeReturned := make(chan struct{})
	var closeOnce sync.Once
	unsub := bus.SubscribeEvents(func(events []domain.DomainEvent) {
		for _, ev := range events {
			if ev.Type == domain.EventDeliveryFailed && ev.EntityID == delOut.Delivery.ID {
				closeOnce.Do(func() {
					closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					// Synchronously invoke Manager.Close inside the post-commit EventBus listener!
					mgr.Close(closeCtx)
					close(closeReturned)
				})
			}
		}
	})
	defer unsub()

	uninstallDone := make(chan error, 1)
	go func() {
		uninstallDone <- mgr.UninstallPlugin(ctx, tgtInst.InstanceID)
	}()

	select {
	case <-closeReturned:
	case <-time.After(3 * time.Second):
		t.Fatal("R3-b: synchronous delivery.failed listener calling Manager.Close deadlocked on storeAccessMu")
	}
	select {
	case uErr := <-uninstallDone:
		if uErr != nil {
			t.Fatalf("UninstallPlugin: %v", uErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("R3-b: UninstallPlugin deadlocked after Manager.Close returned")
	}

	gotDel, err := st.DeliveryGet(ctx, delOut.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet: %v", err)
	}
	if gotDel.Status != domain.DeliveryStatusFailed {
		t.Fatalf("R3-b: delivery status = %s, want failed", gotDel.Status)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
}

// TestAuditPR2_R2a1_ConcurrentReinstallPreservesSingleWorkerSerialOrder deterministically
// reproduces R2-a.1:
//  1. Old Target inst1 has an active idle worker in r.workers[target_id].
//  2. UninstallPlugin(inst1) commits DB deletion and blocks inside SecretsStore.Delete().
//  3. A new Target inst2 reusing the SAME target_id is installed; its 1st delivery d1 is picked up
//     by the still-registered worker and blocks in BeforeMarkSendAttempted.
//  4. A 2nd delivery d2 for inst2 is created, then UninstallPlugin(inst1) resumes and completes
//     while d1 remains blocked.
//  5. While d1 is blocked, ONLY 1 worker may exist for target_id and d2 MUST remain pending
//     (never overtaking d1). Once d1 is released, d1 and d2 must complete strictly in order [d1, d2].
func TestAuditPR2_R2a1_ConcurrentReinstallPreservesSingleWorkerSerialOrder(t *testing.T) {
	ctx := context.Background()

	const d1RequestID = "req-r2a1-1"
	var (
		orderMu    sync.Mutex
		order      []string
		hits2      atomic.Int32
		d1Blocked  = make(chan struct{})
		d1Release  = make(chan struct{})
		d1BlockOne sync.Once
	)
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		orderMu.Lock()
		order = append(order, body.ID)
		orderMu.Unlock()
		hits2.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv2.Close()

	st, err := store.Open(ctx, store.Options{
		DBPath:   filepath.Join(t.TempDir(), "r2a1.sqlite"),
		LeaseTTL: 4 * time.Second,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detachBus := bus.AttachStore(st)

	blockSec := &blockingDeleteSecretsStore{
		SecretsStore: newMemSecretsStore(),
		enteredCh:    make(chan struct{}),
		releaseCh:    make(chan struct{}),
	}
	mgr := NewManager(ManagerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  blockSec,
		LeaseTTL: 4 * time.Second,
		beforeMarkSendAttempted: func(del domain.Delivery) {
			if del.RequestID == d1RequestID {
				d1BlockOne.Do(func() {
					close(d1Blocked)
					<-d1Release
				})
			}
		},
	})
	if err := mgr.Start(ctx); err != nil {
		detachBus()
		bus.Close()
		_ = st.Close()
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mgr.Close(closeCtx)
		detachBus()
		bus.Close()
		_ = st.Close()
	})

	tgtPath := writeAuditPluginFile(t, "r2a1-tgt.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r2a1-tgt",
  "name": "R2-a.1 Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "r2a1-tgt.ts",
  "permissions": {
    "secrets": ["api_key"],
    "network": { "allow_loopback_config": true, "derive_hosts_from_config": ["url"] }
  },
  "config_schema": { "type": "object", "properties": { "url": { "type": "string" } }, "required": ["url"] }
}
*/
export async function deliver(delivery, message) {
  await host.http.request({ method: "POST", url: host.config.get("url"), body: JSON.stringify({ id: delivery.delivery_id }) });
  return { outcome: "delivered", receipt: { ok: true } };
}
`)
	preview, err := mgr.PreviewArtifact(tgtPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst1, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		ArtifactPath:           tgtPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"url": srv1.URL + "/send"},
		Secrets:                map[string]string{"api_key": "old-secret"},
		TargetID:               "tgt-r2a1",
	})
	if err != nil {
		t.Fatalf("InstallPlugin inst1: %v", err)
	}

	// Warm up worker for tgt-r2a1 so w1 is registered and idle in r.workers["tgt-r2a1"].
	m0, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "src-r2a1", ExternalID: "ext-r2a1-0", Kind: "note", Title: "M0", Content: "C0", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate m0: %v", err)
	}
	d0Out, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m0.Message.ID,
		TargetID:  "tgt-r2a1",
		RequestID: "req-r2a1-0",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d0: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got, _ := st.DeliveryGet(ctx, d0Out.Delivery.ID); got.Status == domain.DeliveryStatusDelivered {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Start UninstallPlugin(inst1): commits DB delete, pauses in SecretsStore.Delete().
	uninstallErrCh := make(chan error, 1)
	go func() {
		uninstallErrCh <- mgr.UninstallPlugin(context.Background(), inst1.InstanceID)
	}()
	select {
	case <-blockSec.enteredCh:
	case <-time.After(3 * time.Second):
		close(blockSec.releaseCh)
		t.Fatal("timed out waiting for UninstallPlugin to enter SecretsStore.Delete")
	}

	// Reinstall inst2 with the SAME target_id="tgt-r2a1".
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		ArtifactPath:           tgtPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"url": srv2.URL + "/send"},
		Secrets:                map[string]string{"api_key": "new-secret"},
		TargetID:               "tgt-r2a1",
	}); err != nil {
		close(blockSec.releaseCh)
		t.Fatalf("InstallPlugin inst2: %v", err)
	}

	// Create inst2's 1st delivery d1 and block it in BeforeMarkSendAttempted on the existing worker.
	m1, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "src-r2a1", ExternalID: "ext-r2a1-1", Kind: "note", Title: "M1", Content: "C1", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		close(blockSec.releaseCh)
		t.Fatalf("MessageCreate m1: %v", err)
	}
	d1Out, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m1.Message.ID,
		TargetID:  "tgt-r2a1",
		RequestID: d1RequestID,
	})
	if err != nil {
		close(blockSec.releaseCh)
		t.Fatalf("DeliveryCreate d1: %v", err)
	}
	mgr.TargetRunner().WakeTarget("tgt-r2a1")
	select {
	case <-d1Blocked:
	case <-time.After(3 * time.Second):
		close(blockSec.releaseCh)
		close(d1Release)
		t.Fatal("timed out waiting for d1 to block in BeforeMarkSendAttempted")
	}

	// Create inst2's 2nd delivery d2 while d1 is still blocked.
	m2, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "src-r2a1", ExternalID: "ext-r2a1-2", Kind: "note", Title: "M2", Content: "C2", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		close(blockSec.releaseCh)
		close(d1Release)
		t.Fatalf("MessageCreate m2: %v", err)
	}
	d2Out, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m2.Message.ID,
		TargetID:  "tgt-r2a1",
		RequestID: "req-r2a1-2",
	})
	if err != nil {
		close(blockSec.releaseCh)
		close(d1Release)
		t.Fatalf("DeliveryCreate d2: %v", err)
	}

	// Resume old inst1 uninstall while keeping d1 STILL blocked.
	close(blockSec.releaseCh)
	if uErr := <-uninstallErrCh; uErr != nil {
		close(d1Release)
		t.Fatalf("UninstallPlugin inst1: %v", uErr)
	}

	// Keep d1 blocked briefly and verify NO second worker overtakes d1 to deliver d2!
	time.Sleep(120 * time.Millisecond)

	d1Mid, err := st.DeliveryGet(ctx, d1Out.Delivery.ID)
	if err != nil {
		close(d1Release)
		t.Fatalf("DeliveryGet d1Mid: %v", err)
	}
	d2Mid, err := st.DeliveryGet(ctx, d2Out.Delivery.ID)
	if err != nil {
		close(d1Release)
		t.Fatalf("DeliveryGet d2Mid: %v", err)
	}
	tr := mgr.TargetRunner()
	tr.mu.Lock()
	workerCount := len(tr.workers)
	tr.mu.Unlock()
	if workerCount != 1 {
		close(d1Release)
		t.Fatalf("R2-a.1: expected strictly 1 worker for tgt-r2a1 while d1 is in-flight, got %d", workerCount)
	}
	if d1Mid.Status != domain.DeliveryStatusClaimed {
		close(d1Release)
		t.Fatalf("R2-a.1: expected d1 still claimed while blocked, got %s", d1Mid.Status)
	}
	if d2Mid.Status != domain.DeliveryStatusPending || hits2.Load() != 0 {
		close(d1Release)
		t.Fatalf("R2-a.1: d2 overtook blocked d1 (double-worker race): d2=%s hits2=%d", d2Mid.Status, hits2.Load())
	}

	// Release d1: both d1 and d2 must finish strictly in serial order [d1, d2].
	close(d1Release)

	deadline = time.Now().Add(4 * time.Second)
	var d1Final, d2Final domain.Delivery
	for time.Now().Before(deadline) {
		d1Final, _ = st.DeliveryGet(ctx, d1Out.Delivery.ID)
		d2Final, _ = st.DeliveryGet(ctx, d2Out.Delivery.ID)
		if d1Final.Status == domain.DeliveryStatusDelivered && d2Final.Status == domain.DeliveryStatusDelivered {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if d1Final.Status != domain.DeliveryStatusDelivered || d2Final.Status != domain.DeliveryStatusDelivered {
		t.Fatalf("R2-a.1: expected both d1 and d2 delivered, got d1=%s d2=%s", d1Final.Status, d2Final.Status)
	}
	orderMu.Lock()
	gotOrder := append([]string(nil), order...)
	orderMu.Unlock()
	if len(gotOrder) != 2 || gotOrder[0] != d1Out.Delivery.ID || gotOrder[1] != d2Out.Delivery.ID {
		t.Fatalf("R2-a.1: expected strict serial delivery order [%s %s], got %v",
			d1Out.Delivery.ID, d2Out.Delivery.ID, gotOrder)
	}
}

// TestAuditPR2_R3b1_WorkerSyncDeliveryFailedReentrantCloseDoesNotDeadlock deterministically
// reproduces R3-b.1 across BOTH worker-side synchronous delivery.failed paths:
//  1. Normal failed DeliveryReport inside a TargetRunner worker goroutine.
//  2. Retired TargetRunner worker settling an orphaned pending delivery on exit.
//
// In both cases, a synchronous EventBus delivery.failed listener calling Manager.Close(100ms)
// MUST return within budget without self-deadlocking on TargetRunner.Stop's workerWG.Wait(),
// and subsequent store.Close() must succeed cleanly with zero "sql: database is closed" errors.
func TestAuditPR2_R3b1_WorkerSyncDeliveryFailedReentrantCloseDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()

	t.Run("failed_delivery_report_worker", func(t *testing.T) {
		st, err := store.Open(ctx, store.Options{
			DBPath:   filepath.Join(t.TempDir(), "r3b1-report.sqlite"),
			LeaseTTL: 4 * time.Second,
		})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		bus := service.NewResourceEventBus()
		detachBus := bus.AttachStore(st)
		defer func() {
			detachBus()
			bus.Close()
		}()

		mgr := NewManager(ManagerOptions{
			Store:    st,
			EventBus: bus,
			Secrets:  newMemSecretsStore(),
			LeaseTTL: 4 * time.Second,
		})
		if err := mgr.Start(ctx); err != nil {
			_ = st.Close()
			t.Fatalf("mgr.Start: %v", err)
		}

		tgtPath := writeAuditPluginFile(t, "r3b1-fail-tgt.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r3b1-fail",
  "name": "R3-b.1 Fail Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "r3b1-fail-tgt.ts"
}
*/
export async function deliver() {
  return { outcome: "failed", error: { code: "bad_request", message: "permanent failure" } };
}
`)
		installAuditPlugin(t, mgr, tgtPath, nil, "tgt-r3b1-report")

		closeDone := make(chan time.Duration, 1)
		var closeOnce sync.Once
		unsub := bus.SubscribeEvents(func(events []domain.DomainEvent) {
			for _, ev := range events {
				if ev.Type == domain.EventDeliveryFailed && ev.TargetID != nil && *ev.TargetID == "tgt-r3b1-report" {
					closeOnce.Do(func() {
						start := time.Now()
						closeCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
						defer cancel()
						mgr.Close(closeCtx)
						closeDone <- time.Since(start)
					})
				}
			}
		})
		defer unsub()

		msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "src-r3b1", ExternalID: "ext-r3b1-report", Kind: "note", Title: "T", Content: "C", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-r3b1-report",
			RequestID: "req-r3b1-report",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}

		select {
		case elapsed := <-closeDone:
			if elapsed > 2*time.Second {
				t.Fatalf("R3-b.1(report): Manager.Close took too long (%v)", elapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("R3-b.1(report): worker-stack synchronous delivery.failed listener calling Manager.Close deadlocked")
		}

		// Close SQLiteStore immediately after Manager.Close returns (AppService.Close order),
		// then verify the worker exits cleanly without hitting closed SQLite.
		gotDel, err := st.DeliveryGet(ctx, delOut.Delivery.ID)
		if err != nil || gotDel.Status != domain.DeliveryStatusFailed {
			t.Fatalf("R3-b.1(report): expected failed delivery before store.Close, got %+v (err=%v)", gotDel, err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("store.Close: %v", err)
		}

		tr := mgr.TargetRunner()
		workersDone := make(chan struct{})
		go func() {
			tr.workerWG.Wait()
			close(workersDone)
		}()
		select {
		case <-workersDone:
		case <-time.After(3 * time.Second):
			t.Fatal("R3-b.1(report): worker did not exit cleanly after re-entrant Manager.Close")
		}
	})

	t.Run("retired_worker_settlement", func(t *testing.T) {
		st, err := store.Open(ctx, store.Options{
			DBPath:   filepath.Join(t.TempDir(), "r3b1-retire.sqlite"),
			LeaseTTL: 4 * time.Second,
		})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		bus := service.NewResourceEventBus()
		detachBus := bus.AttachStore(st)
		defer func() {
			detachBus()
			bus.Close()
		}()

		d1Paused := make(chan struct{})
		d1Release := make(chan struct{})
		var pauseOnce sync.Once

		mgr := NewManager(ManagerOptions{
			Store:    st,
			EventBus: bus,
			Secrets:  newMemSecretsStore(),
			LeaseTTL: 4 * time.Second,
			beforeSubmitReport: func(_ domain.Delivery) {
				pauseOnce.Do(func() {
					close(d1Paused)
					<-d1Release
				})
			},
		})
		if err := mgr.Start(ctx); err != nil {
			_ = st.Close()
			t.Fatalf("mgr.Start: %v", err)
		}

		tgtPath := writeAuditPluginFile(t, "r3b1-retire-tgt.ts", `/* @postperch-manifest
{
  "id": "postperch.audit-r3b1-retire",
  "name": "R3-b.1 Retire Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "r3b1-retire-tgt.ts"
}
*/
export async function deliver() {
  return { outcome: "delivered", receipt: { ok: true } };
}
`)
		installAuditPlugin(t, mgr, tgtPath, nil, "tgt-r3b1-retire")

		m1, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "src-r3b1", ExternalID: "ext-r3b1-retire-1", Kind: "note", Title: "M1", Content: "C1", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate m1: %v", err)
		}
		if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: m1.Message.ID,
			TargetID:  "tgt-r3b1-retire",
			RequestID: "req-r3b1-retire-1",
		}); err != nil {
			t.Fatalf("DeliveryCreate d1: %v", err)
		}
		select {
		case <-d1Paused:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for d1 to pause in BeforeSubmitReport")
		}

		m2, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "src-r3b1", ExternalID: "ext-r3b1-retire-2", Kind: "note", Title: "M2", Content: "C2", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			close(d1Release)
			t.Fatalf("MessageCreate m2: %v", err)
		}
		d2Out, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: m2.Message.ID,
			TargetID:  "tgt-r3b1-retire",
			RequestID: "req-r3b1-retire-2",
		})
		if err != nil {
			close(d1Release)
			t.Fatalf("DeliveryCreate d2: %v", err)
		}

		closeDone := make(chan time.Duration, 1)
		var closeOnce sync.Once
		unsub := bus.SubscribeEvents(func(events []domain.DomainEvent) {
			for _, ev := range events {
				if ev.Type == domain.EventDeliveryFailed && ev.EntityID == d2Out.Delivery.ID {
					closeOnce.Do(func() {
						start := time.Now()
						closeCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
						defer cancel()
						mgr.Close(closeCtx)
						closeDone <- time.Since(start)
					})
				}
			}
		})
		defer unsub()

		// Soft-delete target config and retire active worker via legacy RetireTarget(targetID)
		// so d2 is settled directly by the retiring worker goroutine's settleRetiredTargetInstances!
		if _, err := st.TargetConfigDelete(ctx, "tgt-r3b1-retire"); err != nil {
			close(d1Release)
			t.Fatalf("TargetConfigDelete: %v", err)
		}
		mgr.TargetRunner().RetireTarget("tgt-r3b1-retire")

		// Release d1 so the retired worker runs settleRetiredTargetInstances -> delivery.failed -> Manager.Close(100ms).
		close(d1Release)

		select {
		case elapsed := <-closeDone:
			if elapsed > 2*time.Second {
				t.Fatalf("R3-b.1(retire): Manager.Close took too long (%v)", elapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("R3-b.1(retire): retired worker settlement delivery.failed listener calling Manager.Close deadlocked")
		}

		gotD2, err := st.DeliveryGet(ctx, d2Out.Delivery.ID)
		if err != nil || gotD2.Status != domain.DeliveryStatusFailed {
			t.Fatalf("R3-b.1(retire): expected d2 failed before store.Close, got %+v (err=%v)", gotD2, err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("store.Close: %v", err)
		}

		tr := mgr.TargetRunner()
		workersDone := make(chan struct{})
		go func() {
			tr.workerWG.Wait()
			close(workersDone)
		}()
		select {
		case <-workersDone:
		case <-time.After(3 * time.Second):
			t.Fatal("R3-b.1(retire): retired worker did not exit cleanly after re-entrant Manager.Close")
		}
	})
}
