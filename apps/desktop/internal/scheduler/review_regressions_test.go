package scheduler

import (
	"context"
	"database/sql"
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

// TestR1AtomicConfigAndTargetRevisionRollbackPreventsDestBMisdelivery reproduces Astra's R1 counterexample:
// pause target A -> create rev-1 delivery -> UpdatePluginConfig to Dest B with TargetMaxAttempts=-1 (fails)
// -> resume target -> config must remain A, revision must remain 1, destBHits == 0, plus concurrent interleaving.
func TestR1AtomicConfigAndTargetRevisionRollbackPreventsDestBMisdelivery(t *testing.T) {
	token := randomSecret(t)
	hmacSec := randomSecret(t)

	var destAHits atomic.Int32
	var destBHits atomic.Int32
	destA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destAHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"dest":"A"}`))
	}))
	defer destA.Close()

	destB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destBHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"dest":"B"}`))
	}))
	defer destB.Close()

	h := newTestHarness(t, nil)
	ctx := context.Background()

	// 1. Install target plugin paused pointing to Dest A.
	inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:        "tgt-r1",
		ArtifactPath:      canaryPath(t, "canary-target.ts"),
		Config:            map[string]any{"webhook_url": destA.URL + "/hook"},
		Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
		Paused:            true,
		TargetID:          "target-r1",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 3,
	})

	msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "s1", ExternalID: "r1-msg", Kind: "article", Title: "R1", Content: "Body", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	// Create rev-1 delivery while paused.
	delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "target-r1",
		RequestID: "req-r1-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	if delOut.Delivery.ConfigRevision != 1 {
		t.Fatalf("expected initial delivery config_revision=1, got %d", delOut.Delivery.ConfigRevision)
	}

	// Attempt config update to Dest B with invalid TargetMaxAttempts=-1 -> MUST roll back BOTH tables!
	badAttempts := -1
	destBCfg := map[string]any{"webhook_url": destB.URL + "/hook"}
	destBFP := mustDerivedFingerprint(t, h.mgr, inst.InstanceID, destBCfg)
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     destBCfg,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: destBFP,
		TargetMaxAttempts:          &badAttempts,
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for TargetMaxAttempts=-1, got %v", err)
	}

	// Verify config_json is STILL Dest A and target_configs.config_revision is STILL 1.
	reloadedInst, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin: %v", err)
	}
	if !strings.Contains(string(reloadedInst.ConfigJSON), destA.URL) || strings.Contains(string(reloadedInst.ConfigJSON), destB.URL) {
		t.Fatalf("R1 violation: plugin config was mutated despite target update failure: %s", string(reloadedInst.ConfigJSON))
	}
	tc, err := h.store.TargetConfigGet(ctx, "target-r1")
	if err != nil {
		t.Fatalf("TargetConfigGet: %v", err)
	}
	if tc.ConfigRevision != 1 {
		t.Fatalf("R1 violation: target config_revision changed to %d after failed update", tc.ConfigRevision)
	}

	// Resume target: rev-1 delivery MUST go to Dest A; Dest B hits MUST be 0!
	if _, err := h.mgr.SetPluginPaused(ctx, inst.InstanceID, false); err != nil {
		t.Fatalf("SetPluginPaused(false): %v", err)
	}
	done := waitForDeliveryStatus(t, h.store, delOut.Delivery.ID, domain.DeliveryStatusDelivered)
	if done.Status != domain.DeliveryStatusDelivered {
		t.Fatalf("expected delivered to Dest A, got %q", done.Status)
	}
	if destAHits.Load() != 1 {
		t.Fatalf("expected 1 hit on Dest A, got %d", destAHits.Load())
	}
	if destBHits.Load() != 0 {
		t.Fatalf("R1 violation: Dest B received %d hits, want 0", destBHits.Load())
	}

	// 2. Concurrent interleaving: hammer invalid config updates (to Dest B) concurrently while rev-1 deliveries run.
	errCh := make(chan error, 1)
	go func() {
		for i := 0; i < 12; i++ {
			invalid := -1
			_, uErr := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
				InstanceID:                 inst.InstanceID,
				Config:                     destBCfg,
				ApproveDerivedHosts:        true,
				ExpectedDerivedFingerprint: destBFP,
				TargetMaxAttempts:          &invalid,
			})
			if !domain.IsErrorCode(uErr, domain.ErrCodeInvalidArgument) {
				errCh <- fmt.Errorf("iter %d expected invalid_argument, got %v", i, uErr)
				return
			}
		}
		errCh <- nil
	}()

	for i := 0; i < 6; i++ {
		d, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "target-r1",
			RequestID: fmt.Sprintf("req-r1-conc-%d", i),
		})
		if err != nil {
			t.Fatalf("DeliveryCreate conc %d: %v", i, err)
		}
		waitForDeliveryStatus(t, h.store, d.Delivery.ID, domain.DeliveryStatusDelivered)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("concurrent update goroutine failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for concurrent update goroutine")
	}
	if destBHits.Load() != 0 {
		t.Fatalf("R1 concurrent violation: Dest B received %d hits, want 0", destBHits.Load())
	}
}

// TestR2ManagerRejectsConfigPathTrimBypass verifies end-to-end that authorizing /b%20
// does NOT permit changing config to /b without ApproveDerivedHosts or injecting credentials to /b.
func TestR2ManagerRejectsConfigPathTrimBypass(t *testing.T) {
	token := randomSecret(t)
	hmacSec := randomSecret(t)

	var pathBAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/b" {
			pathBAuth.Store(r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	h := newTestHarness(t, nil)
	ctx := context.Background()

	inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:        "tgt-r2",
		ArtifactPath:      canaryPath(t, "canary-target.ts"),
		Config:            map[string]any{"webhook_url": srv.URL + "/b%20"},
		Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
		TargetID:          "target-r2",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 1,
	})

	// Attempting to switch config from "/b%20" to "/b" without ApproveDerivedHosts MUST fail!
	_, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:          inst.InstanceID,
		Config:              map[string]any{"webhook_url": srv.URL + "/b"},
		ApproveDerivedHosts: false,
	})
	if !errors.Is(err, plugins.ErrDerivedHostNotAuthorized) || !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("R2 violation: changing /b%%20 to /b without approval must fail, got %v", err)
	}
	if got := pathBAuth.Load(); got != nil && got != "" {
		t.Fatalf("R2 violation: /b received Authorization header %q", got)
	}
}

// TestR3ApproveDerivedHostsNeverSilentlyApprovesStaticManifestExpansion reproduces Astra's R3 counterexample:
// keep .ts bytes identical while adding static host "example.net" to companion .manifest.json,
// then call UpdatePluginConfig(ApproveDerivedHosts: true) -> MUST fail and leave stored approval untouched.
func TestR3ApproveDerivedHostsNeverSilentlyApprovesStaticManifestExpansion(t *testing.T) {
	dir := t.TempDir()
	tsPath := filepath.Join(dir, "plugin.ts")
	manifestPath := filepath.Join(dir, "plugin.manifest.json")

	tsSource := []byte(`export async function sync() { return { committed: 0 }; }`)
	manifestV1 := []byte(`{
  "schema_version": 1,
  "id": "postperch.r3-test",
  "name": "R3 Test",
  "version": "1.0.0",
  "role": "source",
  "entry": "plugin.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "hosts": ["api.example.com"],
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    }
  }
}`)
	if err := os.WriteFile(tsPath, tsSource, 0o600); err != nil {
		t.Fatalf("write ts: %v", err)
	}
	if err := os.WriteFile(manifestPath, manifestV1, 0o600); err != nil {
		t.Fatalf("write manifestV1: %v", err)
	}

	h := newTestHarness(t, nil)
	ctx := context.Background()

	inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:   "src-r3",
		ArtifactPath: tsPath,
		Config:       map[string]any{"feed_url": "http://127.0.0.1:41001/a"},
	})
	origApprovalJSON := string(inst.ApprovalRecordJSON)
	origManifestJSON := string(inst.ApprovedManifestJSON)

	// Keep .ts bytes IDENTICAL, but expand companion .manifest.json with static host "example.net".
	manifestV2 := []byte(`{
  "schema_version": 1,
  "id": "postperch.r3-test",
  "name": "R3 Test",
  "version": "1.0.0",
  "role": "source",
  "entry": "plugin.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "hosts": ["api.example.com", "example.net"],
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    }
  }
}`)
	if err := os.WriteFile(manifestPath, manifestV2, 0o600); err != nil {
		t.Fatalf("write manifestV2: %v", err)
	}

	// UpdatePluginConfig with ApproveDerivedHosts=true MUST reject the static manifest expansion!
	nextFeedCfg := map[string]any{"feed_url": "http://127.0.0.1:41002/b"}
	_, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     nextFeedCfg,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: mustDerivedFingerprint(t, h.mgr, inst.InstanceID, nextFeedCfg),
	})
	if !errors.Is(err, plugins.ErrPermissionExpanded) || !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("R3 violation: UpdatePluginConfig(ApproveDerivedHosts=true) must reject static manifest expansion, got %v", err)
	}

	// Verify stored approval & manifest snapshots were NOT overwritten.
	after, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin: %v", err)
	}
	if string(after.ApprovalRecordJSON) != origApprovalJSON || string(after.ApprovedManifestJSON) != origManifestJSON {
		t.Fatalf("R3 violation: stored approval/manifest mutated after rejected expansion")
	}
	if after.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("expected status=reapproval_required after static manifest change, got %q", after.Status)
	}
}

type failingSecretsStore struct {
	*memSecretsStore
	failOnKeySubstring string
	getErr             error
	onGet              func(key string) error
	onSet              func(key string) error
	setCalls           []string
	deleteCalls        []string
	mu                 sync.Mutex
}

func (f *failingSecretsStore) Get(key string) ([]byte, error) {
	f.mu.Lock()
	gErr := f.getErr
	hook := f.onGet
	f.mu.Unlock()
	if hook != nil {
		if err := hook(key); err != nil {
			return nil, err
		}
	}
	if gErr != nil {
		return nil, gErr
	}
	return f.memSecretsStore.Get(key)
}

func (f *failingSecretsStore) Set(key string, value []byte) error {
	f.mu.Lock()
	f.setCalls = append(f.setCalls, key)
	failSub := f.failOnKeySubstring
	hook := f.onSet
	f.mu.Unlock()
	if hook != nil {
		if err := hook(key); err != nil {
			return err
		}
	}
	if failSub != "" && strings.Contains(key, failSub) {
		return errors.New("simulated keychain failure")
	}
	return f.memSecretsStore.Set(key, value)
}

func (f *failingSecretsStore) Delete(key string) error {
	f.mu.Lock()
	f.deleteCalls = append(f.deleteCalls, key)
	f.mu.Unlock()
	return f.memSecretsStore.Delete(key)
}

// TestR5DuplicateInstallPreservesSecretsPartialRollbackAndUnambiguousKeyEncoding verifies all 3 parts of R5.
func TestR5DuplicateInstallPreservesSecretsPartialRollbackAndUnambiguousKeyEncoding(t *testing.T) {
	ctx := context.Background()

	// Part 1: Unambiguous key encoding isolates ("a:b", "c") vs ("a", "b:c").
	memSec := newMemSecretsStore()
	prov := NewSecretsStoreProvider(memSec)
	if err := prov.SetSecret("a:b", "c", "val-1"); err != nil {
		t.Fatalf("SetSecret(a:b, c): %v", err)
	}
	if err := prov.SetSecret("a", "b:c", "val-2"); err != nil {
		t.Fatalf("SetSecret(a, b:c): %v", err)
	}
	got1, err := prov.GetSecret(ctx, "a:b", "c")
	if err != nil || got1 != "val-1" {
		t.Fatalf("R5 key collision: GetSecret(a:b, c) = (%q, %v), want val-1", got1, err)
	}
	got2, err := prov.GetSecret(ctx, "a", "b:c")
	if err != nil || got2 != "val-2" {
		t.Fatalf("R5 key collision: GetSecret(a, b:c) = (%q, %v), want val-2", got2, err)
	}

	// Part 2 & 3: Duplicate install with empty Secrets NEVER deletes existing secrets;
	// partial secret write failure on new install rolls back ONLY keys written in that call.
	failSec := &failingSecretsStore{memSecretsStore: newMemSecretsStore()}
	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r5.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()
	mgr := NewManager(ManagerOptions{Store: st, EventBus: bus, Secrets: failSec})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	targetPath := canaryPath(t, "canary-target.ts")
	preview, err := mgr.PreviewArtifact(targetPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}

	origToken := randomSecret(t)
	origHMAC := randomSecret(t)
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-existing",
		ArtifactPath:           targetPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"webhook_url": "http://127.0.0.1:42001/hook"},
		Secrets:                map[string]string{"webhook_token": origToken, "hmac_secret": origHMAC},
		TargetID:               "tgt-existing",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      2,
	}); err != nil {
		t.Fatalf("initial InstallPlugin: %v", err)
	}

	// Duplicate install with SAME instance_id and EMPTY secrets -> conflict, ZERO secret deletes!
	_, dupErr := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-existing",
		ArtifactPath:           targetPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"webhook_url": "http://127.0.0.1:42001/hook"},
		Secrets:                nil,
		TargetID:               "tgt-existing-2",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      2,
	})
	if !domain.IsErrorCode(dupErr, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict on duplicate instance_id, got %v", dupErr)
	}

	// Original instance secrets MUST remain completely intact.
	checkProv := NewSecretsStoreProvider(failSec)
	if tok, err := checkProv.GetSecret(ctx, "inst-existing", "webhook_token"); err != nil || tok != origToken {
		t.Fatalf("R5 violation: existing webhook_token lost after duplicate install: (%q, %v)", tok, err)
	}
	if hm, err := checkProv.GetSecret(ctx, "inst-existing", "hmac_secret"); err != nil || hm != origHMAC {
		t.Fatalf("R5 violation: existing hmac_secret lost after duplicate install: (%q, %v)", hm, err)
	}

	// Partial secret write failure on a brand-new instance:
	// sorted refs are ["hmac_secret", "webhook_token"], so fail on "webhook_token".
	failSec.mu.Lock()
	failSec.failOnKeySubstring = "webhook_token"
	failSec.deleteCalls = nil
	failSec.mu.Unlock()

	_, partErr := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-partial",
		ArtifactPath:           targetPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"webhook_url": "http://127.0.0.1:42002/hook"},
		Secrets:                map[string]string{"webhook_token": "tok-new", "hmac_secret": "hmac-new"},
		TargetID:               "tgt-partial",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      2,
	})
	if partErr == nil {
		t.Fatalf("expected secret storage error on partial install")
	}
	// Verify ONLY inst-partial's hmac_secret was rolled back, NOT inst-existing's secrets, and DB row rolled back.
	if _, err := checkProv.GetSecret(ctx, "inst-partial", "hmac_secret"); err == nil {
		t.Fatalf("expected newly written hmac_secret for inst-partial to be rolled back")
	}
	if _, err := mgr.GetPlugin(ctx, "inst-partial"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("expected inst-partial DB row rolled back, got %v", err)
	}
	if _, err := st.TargetConfigGet(ctx, "tgt-partial"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("expected tgt-partial DB row rolled back, got %v", err)
	}
	if tok, err := checkProv.GetSecret(ctx, "inst-existing", "webhook_token"); err != nil || tok != origToken {
		t.Fatalf("inst-existing secrets must remain untouched after inst-partial rollback")
	}
}

// TestR6ApprovalFailurePathsRedactSecretsAcrossAllExits reproduces Astra's R6 counterexample:
// inject an existing instance's random secret into a modified companion manifest's id,
// then exercise TestPluginConnection, SyncNow, and Target Runner delivery failure -> ZERO plaintext leak!
func TestR6ApprovalFailurePathsRedactSecretsAcrossAllExits(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, nil)

	// Subtest 1: Source plugin (TestPluginConnection + SyncNow).
	t.Run("source_testConnection_and_sync", func(t *testing.T) {
		secretVal := randomSecret(t)
		dir := t.TempDir()
		tsPath := filepath.Join(dir, "src-r6.ts")
		manifestPath := filepath.Join(dir, "src-r6.manifest.json")

		if err := os.WriteFile(tsPath, []byte(`export async function testConnection(){return{ok:true};} export async function sync(){return{committed:0};}`), 0o600); err != nil {
			t.Fatalf("write ts: %v", err)
		}
		origManifest := `{"schema_version":1,"id":"postperch.r6-src","name":"R6 Src","version":"1.0.0","role":"source","entry":"src-r6.ts","entry_lang":"ts","permissions":{"network":{},"secrets":["api_token"]}}`
		if err := os.WriteFile(manifestPath, []byte(origManifest), 0o600); err != nil {
			t.Fatalf("write manifest: %v", err)
		}

		inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
			InstanceID:   "r6-src-inst",
			ArtifactPath: tsPath,
			Secrets:      map[string]string{"api_token": secretVal},
		})

		// Replace companion manifest id with the instance's secret (VerifyApproval error includes manifest.id!).
		poisonedManifest := fmt.Sprintf(`{"schema_version":1,"id":"%s","name":"R6 Src","version":"1.0.0","role":"source","entry":"src-r6.ts","entry_lang":"ts","permissions":{"network":{},"secrets":["api_token"]}}`, secretVal)
		if err := os.WriteFile(manifestPath, []byte(poisonedManifest), 0o600); err != nil {
			t.Fatalf("poison manifest: %v", err)
		}

		// TestPluginConnection failure must redact secret from returned error, diagnostics, and SQLite.
		_, testErr := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
		if !errors.Is(testErr, plugins.ErrApprovalRequired) {
			t.Fatalf("expected ErrApprovalRequired on TestPluginConnection, got %v", testErr)
		}
		if strings.Contains(testErr.Error(), secretVal) {
			t.Fatalf("R6 violation: plaintext secret leaked in TestPluginConnection error: %s", testErr.Error())
		}
		if !strings.Contains(testErr.Error(), plugins.RedactedPlaceholder) {
			t.Fatalf("expected [REDACTED] in TestPluginConnection error, got: %s", testErr.Error())
		}

		// SyncNow failure must also redact secret.
		_, syncErr := h.mgr.SyncNow(ctx, inst.InstanceID)
		if !errors.Is(syncErr, plugins.ErrApprovalRequired) {
			t.Fatalf("expected ErrApprovalRequired on SyncNow, got %v", syncErr)
		}
		if strings.Contains(syncErr.Error(), secretVal) {
			t.Fatalf("R6 violation: plaintext secret leaked in SyncNow error: %s", syncErr.Error())
		}

		reloaded, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin: %v", err)
		}
		if reloaded.LastErrorSummary == nil || strings.Contains(*reloaded.LastErrorSummary, secretVal) || !strings.Contains(*reloaded.LastErrorSummary, plugins.RedactedPlaceholder) {
			t.Fatalf("R6 violation in SQLite last_error_summary: %v", reloaded.LastErrorSummary)
		}
		for _, rec := range h.mgr.GetDiagnostics(inst.InstanceID).Runs {
			if strings.Contains(rec.ErrorSummary, secretVal) {
				t.Fatalf("R6 violation in diagnostic RunRecord: %+v", rec)
			}
		}
	})

	// Subtest 2: Target Runner pre-send approval failure redacts deliveries.error_json and last_error_summary.
	t.Run("target_runner_delivery_gate_failure", func(t *testing.T) {
		secretVal := randomSecret(t)
		dir := t.TempDir()
		tsPath := filepath.Join(dir, "tgt-r6.ts")
		manifestPath := filepath.Join(dir, "tgt-r6.manifest.json")

		if err := os.WriteFile(tsPath, []byte(`export async function deliver(){return{outcome:"delivered",receipt:{ok:true}};}`), 0o600); err != nil {
			t.Fatalf("write ts: %v", err)
		}
		origManifest := `{"schema_version":1,"id":"postperch.r6-tgt","name":"R6 Tgt","version":"1.0.0","role":"target","entry":"tgt-r6.ts","entry_lang":"ts","permissions":{"network":{},"secrets":["webhook_token"]}}`
		if err := os.WriteFile(manifestPath, []byte(origManifest), 0o600); err != nil {
			t.Fatalf("write manifest: %v", err)
		}

		inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
			InstanceID:        "r6-tgt-inst",
			ArtifactPath:      tsPath,
			Secrets:           map[string]string{"webhook_token": secretVal},
			Paused:            true,
			TargetID:          "r6-target",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 1,
		})

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "r6-m", Kind: "article", Title: "R6", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "r6-target",
			RequestID: "req-r6-1",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		// Claim directly, then poison companion manifest right before processClaimedDelivery runs!
		claimOut, err := h.store.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "r6-target"})
		if err != nil || claimOut.Delivery == nil {
			t.Fatalf("DeliveryClaim: %v", err)
		}
		poisonedManifest := fmt.Sprintf(`{"schema_version":1,"id":"%s","name":"R6 Tgt","version":"1.0.0","role":"target","entry":"tgt-r6.ts","entry_lang":"ts","permissions":{"network":{},"secrets":["webhook_token"]}}`, secretVal)
		if err := os.WriteFile(manifestPath, []byte(poisonedManifest), 0o600); err != nil {
			t.Fatalf("poison manifest: %v", err)
		}
		if _, err := h.mgr.SetPluginPaused(ctx, inst.InstanceID, false); err != nil {
			t.Fatalf("unpause: %v", err)
		}

		// Execute processClaimedDelivery directly for the claimed row.
		h.mgr.TargetRunner().processClaimedDelivery(*claimOut.Delivery, *claimOut.Message, inst.InstanceID, h.mgr.TargetRunner().DeliverTimeout())

		gotDel, err := h.store.DeliveryGet(ctx, delOut.Delivery.ID)
		if err != nil {
			t.Fatalf("DeliveryGet: %v", err)
		}
		if gotDel.Status != domain.DeliveryStatusFailed {
			t.Fatalf("expected failed on pre-send gate error, got %q", gotDel.Status)
		}
		if strings.Contains(string(gotDel.ErrorJSON), secretVal) || !strings.Contains(string(gotDel.ErrorJSON), plugins.RedactedPlaceholder) {
			t.Fatalf("R6 violation in deliveries.error_json: %s", string(gotDel.ErrorJSON))
		}
		reloaded, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin: %v", err)
		}
		if reloaded.Status != domain.PluginStatusReapprovalRequired {
			t.Fatalf("R9 violation: target status overwritten after delivery gate failure report: got %q, want %q", reloaded.Status, domain.PluginStatusReapprovalRequired)
		}
		if reloaded.LastErrorSummary != nil && strings.Contains(*reloaded.LastErrorSummary, secretVal) {
			t.Fatalf("R6 violation in target last_error_summary: %s", *reloaded.LastErrorSummary)
		}
	})
}

// TestR7PreviewToInstallAndReauthorizeTOCTOUHashBinding verifies R7:
// preview A -> swap file on disk to B -> InstallPlugin & ReauthorizePlugin with A's hashes MUST fail cleanly.
func TestR7PreviewToInstallAndReauthorizeTOCTOUHashBinding(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, nil)

	dir := t.TempDir()
	pluginPath := filepath.Join(dir, "toctou.ts")

	artifactA := []byte(`/* @postperch-manifest
{"schema_version":1,"id":"postperch.toctou","name":"TOCTOU","version":"1.0.0","role":"source","entry_lang":"ts","permissions":{"network":{}}}
*/
export async function sync() { return { committed: 0 }; }
`)
	artifactB := []byte(`/* @postperch-manifest
{"schema_version":1,"id":"postperch.toctou","name":"TOCTOU","version":"1.0.0","role":"source","entry_lang":"ts","permissions":{"network":{}}}
*/
export async function sync() { return { committed: 999 }; }
`)

	if err := os.WriteFile(pluginPath, artifactA, 0o600); err != nil {
		t.Fatalf("write artifactA: %v", err)
	}

	previewA, err := h.mgr.PreviewArtifact(pluginPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(A): %v", err)
	}

	// Missing expected hashes must be rejected with invalid_argument.
	if _, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:   "toctou-missing",
		ArtifactPath: pluginPath,
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument when expected hashes omitted, got %v", err)
	}

	// Swap disk file from A to B BEFORE calling InstallPlugin with A's preview hashes.
	if err := os.WriteFile(pluginPath, artifactB, 0o600); err != nil {
		t.Fatalf("swap to artifactB: %v", err)
	}
	if _, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "toctou-inst",
		ArtifactPath:           pluginPath,
		ExpectedArtifactSHA256: previewA.ArtifactSHA256,
		ExpectedManifestHash:   previewA.ManifestHash,
	}); !errors.Is(err, plugins.ErrArtifactHashMismatch) || !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("R7 violation: InstallPlugin must reject swapped artifact with ErrArtifactHashMismatch, got %v", err)
	}
	// Verify nothing was persisted to SQLite.
	if _, err := h.mgr.GetPlugin(ctx, "toctou-inst"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("R7 violation: instance must not be persisted after TOCTOU mismatch, got %v", err)
	}

	// Now install B cleanly with B's preview hashes.
	previewB, err := h.mgr.PreviewArtifact(pluginPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(B): %v", err)
	}
	inst, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "toctou-inst",
		ArtifactPath:           pluginPath,
		ExpectedArtifactSHA256: previewB.ArtifactSHA256,
		ExpectedManifestHash:   previewB.ManifestHash,
	})
	if err != nil {
		t.Fatalf("InstallPlugin(B): %v", err)
	}

	// Reauthorize TOCTOU: write A, preview A, then swap to C before ReauthorizePlugin with A's hashes.
	if err := os.WriteFile(pluginPath, artifactA, 0o600); err != nil {
		t.Fatalf("write A: %v", err)
	}
	rePrevA, err := h.mgr.PreviewArtifact(pluginPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(re-A): %v", err)
	}
	artifactC := append(append([]byte(nil), artifactA...), []byte("// swapped-C\n")...)
	if err := os.WriteFile(pluginPath, artifactC, 0o600); err != nil {
		t.Fatalf("swap to C: %v", err)
	}
	if _, err := h.mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		ExpectedArtifactSHA256: rePrevA.ArtifactSHA256,
		ExpectedManifestHash:   rePrevA.ManifestHash,
	}); !errors.Is(err, plugins.ErrArtifactHashMismatch) || !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("R7 violation: ReauthorizePlugin must reject swapped artifact, got %v", err)
	}
	// Stored approved_sha256 must still be B's hash.
	after, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin: %v", err)
	}
	if after.ApprovedSHA256 != previewB.ArtifactSHA256 {
		t.Fatalf("R7 violation: approved_sha256 mutated after failed reauthorization")
	}
}

// TestR8TestPluginConnectionCancelsOnDisableUninstallAndReconfigure verifies R8:
// hold testConnection on 1st HTTP request -> disable/uninstall/reconfigure -> release 1st response ->
// testConnection aborts early and 2nd HTTP request receives 0 hits (F18 main goroutine assertions).
func TestR8TestPluginConnectionCancelsOnDisableUninstallAndReconfigure(t *testing.T) {
	actions := []struct {
		name   string
		mutate func(ctx context.Context, mgr *Manager, instID, altURL string) error
	}{
		{
			name: "disable",
			mutate: func(ctx context.Context, mgr *Manager, instID, _ string) error {
				_, err := mgr.SetPluginEnabled(ctx, instID, false)
				return err
			},
		},
		{
			name: "uninstall",
			mutate: func(ctx context.Context, mgr *Manager, instID, _ string) error {
				return mgr.UninstallPlugin(ctx, instID)
			},
		},
		{
			name: "reconfigure",
			mutate: func(ctx context.Context, mgr *Manager, instID, altURL string) error {
				nextCfg := map[string]any{"endpoint": altURL}
				fp, fpErr := derivedFingerprintForInstance(ctx, mgr, instID, nextCfg)
				if fpErr != nil {
					return fpErr
				}
				_, err := mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
					InstanceID:                 instID,
					Config:                     nextCfg,
					ApproveDerivedHosts:        true,
					ExpectedDerivedFingerprint: fp,
				})
				return err
			},
		},
	}

	for _, tc := range actions {
		t.Run(tc.name, func(t *testing.T) {
			firstEntered := make(chan struct{}, 1)
			releaseFirst := make(chan struct{})
			var secondHits atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/step1" {
					select {
					case firstEntered <- struct{}{}:
					default:
					}
					select {
					case <-releaseFirst:
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("step1-ok"))
					case <-r.Context().Done():
						return
					}
					return
				}
				if r.URL.Path == "/step2" {
					secondHits.Add(1)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("step2-should-never-run"))
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			pluginFile := filepath.Join(t.TempDir(), "probe-r8.ts")
			src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r8-probe",
  "name": "R8 Probe",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["endpoint"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function testConnection() {
  const base = host.config.get("endpoint") as string;
  try {
    host.http.request({ url: base + "/step1" });
  } catch (_e) {
    // Even if plugin catches step1 abort and tries step2, sandbox runGen/cancel must block step2!
  }
  host.http.request({ url: base + "/step2" });
  return { ok: true };
}
export async function sync() { return { committed: 0 }; }
`
			if err := os.WriteFile(pluginFile, []byte(src), 0o600); err != nil {
				t.Fatalf("write probe plugin: %v", err)
			}

			h := newTestHarness(t, nil)
			ctx := context.Background()
			inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
				InstanceID:   "r8-" + tc.name,
				ArtifactPath: pluginFile,
				Config:       map[string]any{"endpoint": srv.URL},
			})

			probeErrCh := make(chan error, 1)
			go func() {
				_, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
				probeErrCh <- err
			}()

			select {
			case <-firstEntered:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for testConnection step1")
			}

			if err := tc.mutate(ctx, h.mgr, inst.InstanceID, srv.URL+"/alt"); err != nil {
				close(releaseFirst)
				t.Fatalf("mutate(%s): %v", tc.name, err)
			}
			close(releaseFirst)

			select {
			case err := <-probeErrCh:
				if err == nil {
					t.Fatalf("R8 violation: expected TestPluginConnection to fail after %s, got nil", tc.name)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for aborted TestPluginConnection after %s", tc.name)
			}

			if got := secondHits.Load(); got != 0 {
				t.Fatalf("R8 violation: step2 received %d hits after %s, want 0", got, tc.name)
			}
		})
	}
}

type mutableClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestR9TargetRunnerHandlesReportPersistenceFailuresAndClaimNotActive verifies R9:
// 1. Expired lease -> DeliveryReport returns claim_not_active -> diagnostics MUST NOT report delivered/success.
// 2. DB error on DeliveryReport (including during graceful shutdown) -> diagnostics record report_error, NOT delivered.
func TestR9TargetRunnerHandlesReportPersistenceFailuresAndClaimNotActive(t *testing.T) {
	token := randomSecret(t)
	hmacSec := randomSecret(t)

	// Subtest 1: Lease expires right before DeliveryReport -> claim_not_active!
	t.Run("claim_not_active_never_records_delivered", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		clk := &mutableClock{now: time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)}
		reportAttempted := make(chan struct{}, 1)

		h := newTestHarness(t, func(mOpts *ManagerOptions, stOpts *store.Options) {
			stOpts.Clock = clk
			stOpts.LeaseTTL = 2 * time.Second
			mOpts.Clock = clk
			mOpts.LeaseTTL = 2 * time.Second
			mOpts.beforeSubmitReport = func(del domain.Delivery) {
				// Advance store clock past lease_expires_at right before DeliveryReport runs,
				// so DeliveryReport commits expired-lease settlement and returns claim_not_active!
				clk.Advance(10 * time.Second)
				select {
				case reportAttempted <- struct{}{}:
				default:
				}
			}
		})
		ctx := context.Background()

		inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
			InstanceID:        "tgt-r9-expired",
			ArtifactPath:      canaryPath(t, "canary-target.ts"),
			Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
			Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
			TargetID:          "target-r9-expired",
			TargetIdempotency: domain.TargetIdempotencyUnknown,
			TargetMaxAttempts: 1,
		})
		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "r9-1", Kind: "article", Title: "R9", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "target-r9-expired",
			RequestID: "req-r9-expired",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}

		select {
		case <-reportAttempted:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for submitReport")
		}

		settled := waitForDeliveryStatus(t, h.store, delOut.Delivery.ID, domain.DeliveryStatusUnknown)
		if settled.Status != domain.DeliveryStatusUnknown {
			t.Fatalf("expected unknown from expired lease settlement, got %q", settled.Status)
		}

		// Wait briefly for recordReportOutcome to push diagnostic RunRecord.
		deadline := time.Now().Add(2 * time.Second)
		var runs []RunRecord
		for time.Now().Before(deadline) {
			runs = h.mgr.GetDiagnostics(inst.InstanceID).Runs
			if len(runs) > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if len(runs) == 0 {
			t.Fatalf("expected diagnostic RunRecord after claim_not_active report")
		}
		last := runs[len(runs)-1]
		if last.Success || last.Outcome == "delivered" {
			t.Fatalf("R9 violation: claim_not_active must NOT record delivered/success; got %+v", last)
		}
		if !strings.HasPrefix(last.Outcome, "claim_not_active") {
			t.Fatalf("expected outcome prefix claim_not_active, got %+v", last)
		}
	})

	// Subtest 2: SQLite persistence error during DeliveryReport (including graceful shutdown) -> records report_error, NOT delivered.
	t.Run("db_error_on_report_during_shutdown_records_report_error", func(t *testing.T) {
		deliverEntered := make(chan struct{}, 1)
		releaseDeliver := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case deliverEntered <- struct{}{}:
			default:
			}
			<-releaseDeliver
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		dbPath := filepath.Join(t.TempDir(), "r9-dberr.sqlite")
		st, err := store.Open(context.Background(), store.Options{DBPath: dbPath, LeaseTTL: 4 * time.Second})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		bus := service.NewResourceEventBus()
		detach := bus.AttachStore(st)
		defer detach()
		sec := newMemSecretsStore()

		var closeOnce sync.Once
		mgr := NewManager(ManagerOptions{
			Store:    st,
			EventBus: bus,
			Secrets:  sec,
			LeaseTTL: 4 * time.Second,
			beforeSubmitReport: func(del domain.Delivery) {
				// Close underlying SQLite DB right before DeliveryReport to inject real DB error!
				closeOnce.Do(func() {
					_ = st.Close()
				})
			},
		})
		if err := mgr.Start(context.Background()); err != nil {
			t.Fatalf("mgr.Start: %v", err)
		}

		ctx := context.Background()
		inst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
			InstanceID:        "tgt-r9-dberr",
			ArtifactPath:      canaryPath(t, "canary-target.ts"),
			Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
			Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
			TargetID:          "target-r9-dberr",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 2,
		})
		msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "r9-2", Kind: "article", Title: "R9-2", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "target-r9-dberr",
			RequestID: "req-r9-dberr",
		}); err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}

		select {
		case <-deliverEntered:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for deliver to enter")
		}

		// Trigger graceful Close while deliver is in-flight, then release deliver -> submitReport hits closed DB!
		closeDone := make(chan struct{})
		go func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			mgr.Close(shutdownCtx)
			close(closeDone)
		}()
		time.Sleep(40 * time.Millisecond)
		close(releaseDeliver)

		select {
		case <-closeDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for graceful Close")
		}

		runs := mgr.GetDiagnostics(inst.InstanceID).Runs
		if len(runs) == 0 {
			t.Fatalf("expected diagnostic RunRecord after DB report error")
		}
		last := runs[len(runs)-1]
		if last.Success || last.Outcome == "delivered" {
			t.Fatalf("R9 violation: DB report error must NOT record delivered/success; got %+v", last)
		}
		if last.Outcome != "report_error" || last.ErrorSummary == "" {
			t.Fatalf("expected outcome=report_error with error summary, got %+v", last)
		}
		if strings.Contains(last.ErrorSummary, token) || strings.Contains(last.ErrorSummary, hmacSec) {
			t.Fatalf("R6/R9 violation: secret leaked in report_error summary: %s", last.ErrorSummary)
		}
	})
}

// TestR5TwoPhaseInstallBlocksDeliveriesUntilSecretsSucceedAndCleansUpOnFailure reproduces Astra's
// Round 2 R5 scenario: while secret persistence is blocked during InstallPlugin, concurrent
// DeliveryCreate against the target MUST fail (target not published yet), and when secret write
// fails, zero residual plugin_instances or target_configs rows remain.
func TestR5TwoPhaseInstallBlocksDeliveriesUntilSecretsSucceedAndCleansUpOnFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r5-twophase.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	inSecretWrite := make(chan struct{}, 1)
	releaseSecretWrite := make(chan struct{})
	failSec := &failingSecretsStore{
		memSecretsStore: newMemSecretsStore(),
		onSet: func(key string) error {
			// Sorted secret refs for canary-target are ["hmac_secret", "webhook_token"].
			// Let hmac_secret succeed, then block & fail on webhook_token.
			if strings.Contains(key, "webhook_token") {
				select {
				case inSecretWrite <- struct{}{}:
				default:
				}
				<-releaseSecretWrite
				return errors.New("simulated keychain failure during install")
			}
			return nil
		},
	}

	mgr := NewManager(ManagerOptions{Store: st, EventBus: bus, Secrets: failSec})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-r5",
		ExternalID:  "msg-r5-1",
		Kind:        "article",
		Title:       "R5 Two-Phase",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	targetPath := canaryPath(t, "canary-target.ts")
	preview, err := mgr.PreviewArtifact(targetPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}

	installErrCh := make(chan error, 1)
	go func() {
		_, instErr := mgr.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             "inst-r5-twophase",
			ArtifactPath:           targetPath,
			ExpectedArtifactSHA256: preview.ArtifactSHA256,
			ExpectedManifestHash:   preview.ManifestHash,
			Config:                 map[string]any{"webhook_url": "http://127.0.0.1:42010/hook"},
			Secrets:                map[string]string{"webhook_token": "tok-new", "hmac_secret": "hmac-new"},
			TargetID:               "tgt-r5-twophase",
			TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts:      2,
		})
		installErrCh <- instErr
	}()

	select {
	case <-inSecretWrite:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for InstallPlugin to enter secret write hook")
	}

	// While InstallPlugin is blocked writing secrets, target_configs MUST NOT be published yet!
	if _, tcErr := st.TargetConfigGet(ctx, "tgt-r5-twophase"); !domain.IsErrorCode(tcErr, domain.ErrCodeNotFound) {
		close(releaseSecretWrite)
		t.Fatalf("R5 violation: target_configs was visible before secrets succeeded: %v", tcErr)
	}
	if _, delErr := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-r5-twophase",
		RequestID: "req-r5-during-install",
	}); !domain.IsErrorCode(delErr, domain.ErrCodeNotFound) {
		close(releaseSecretWrite)
		t.Fatalf("R5 violation: DeliveryCreate succeeded against unpublished installing target: %v", delErr)
	}

	close(releaseSecretWrite)

	select {
	case instErr := <-installErrCh:
		if instErr == nil {
			t.Fatalf("expected InstallPlugin to fail when secret write fails")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for InstallPlugin failure")
	}

	// Verify zero residual plugin instance, zero residual active target, and rolled-back hmac_secret.
	if _, err := mgr.GetPlugin(ctx, "inst-r5-twophase"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("R5 violation: residual plugin_instances row after failed install: %v", err)
	}
	if _, err := st.TargetConfigGet(ctx, "tgt-r5-twophase"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("R5 violation: residual active target_configs row after failed install: %v", err)
	}
	checkProv := NewSecretsStoreProvider(failSec)
	if _, err := checkProv.GetSecret(ctx, "inst-r5-twophase", "hmac_secret"); err == nil {
		t.Fatalf("R5 violation: previously written hmac_secret was not rolled back")
	}
}

// TestR6SecretBackendUnavailableFailsClosedWithoutLeakingSecrets reproduces Astra's Round 2 R6
// counterexample: configured random secret -> secret backend returns unavailable error ->
// companion manifest id replaced with the secret -> TestPluginConnection, SyncNow, and
// Target Runner delivery MUST fail closed with zero plaintext secret in errors, diagnostics,
// SQLite last_error_summary, or deliveries.error_json.
func TestR6SecretBackendUnavailableFailsClosedWithoutLeakingSecrets(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r6-failclosed.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	failSec := &failingSecretsStore{memSecretsStore: newMemSecretsStore()}
	mgr := NewManager(ManagerOptions{Store: st, EventBus: bus, Secrets: failSec})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	// 1. Source plugin path (TestPluginConnection + SyncNow)
	srcSecret := randomSecret(t)
	srcDir := t.TempDir()
	srcTS := filepath.Join(srcDir, "src-r6-fc.ts")
	srcManifest := filepath.Join(srcDir, "src-r6-fc.manifest.json")
	if err := os.WriteFile(srcTS, []byte(`export async function testConnection(){return{ok:true};} export async function sync(){return{committed:0};}`), 0o600); err != nil {
		t.Fatalf("write src ts: %v", err)
	}
	if err := os.WriteFile(srcManifest, []byte(`{"schema_version":1,"id":"postperch.r6-fc-src","name":"R6 FC Src","version":"1.0.0","role":"source","entry":"src-r6-fc.ts","entry_lang":"ts","permissions":{"network":{},"secrets":["api_token"]}}`), 0o600); err != nil {
		t.Fatalf("write src manifest: %v", err)
	}
	srcInst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:   "r6-fc-src-inst",
		ArtifactPath: srcTS,
		Secrets:      map[string]string{"api_token": srcSecret},
	})

	// 2. Target plugin path (processClaimedDelivery gate failure)
	tgtSecret := randomSecret(t)
	tgtDir := t.TempDir()
	tgtTS := filepath.Join(tgtDir, "tgt-r6-fc.ts")
	tgtManifest := filepath.Join(tgtDir, "tgt-r6-fc.manifest.json")
	if err := os.WriteFile(tgtTS, []byte(`export async function deliver(){return{outcome:"delivered",receipt:{ok:true}};}`), 0o600); err != nil {
		t.Fatalf("write tgt ts: %v", err)
	}
	if err := os.WriteFile(tgtManifest, []byte(`{"schema_version":1,"id":"postperch.r6-fc-tgt","name":"R6 FC Tgt","version":"1.0.0","role":"target","entry":"tgt-r6-fc.ts","entry_lang":"ts","permissions":{"network":{},"secrets":["webhook_token"]}}`), 0o600); err != nil {
		t.Fatalf("write tgt manifest: %v", err)
	}
	tgtInst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:        "r6-fc-tgt-inst",
		ArtifactPath:      tgtTS,
		Secrets:           map[string]string{"webhook_token": tgtSecret},
		Paused:            true,
		TargetID:          "r6-fc-target",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 1,
	})

	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "s1", ExternalID: "r6-fc-m", Kind: "article", Title: "R6 FC", Content: "Body", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "r6-fc-target",
		RequestID: "req-r6-fc-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	claimOut, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "r6-fc-target"})
	if err != nil || claimOut.Delivery == nil {
		t.Fatalf("DeliveryClaim: %v", err)
	}

	// Simulate secret backend outage + poison both companion manifests with the plaintext secrets.
	failSec.mu.Lock()
	failSec.getErr = errors.New("keychain daemon unreachable")
	failSec.mu.Unlock()

	if err := os.WriteFile(srcManifest, []byte(fmt.Sprintf(`{"schema_version":1,"id":"%s","name":"R6 FC Src","version":"1.0.0","role":"source","entry":"src-r6-fc.ts","entry_lang":"ts","permissions":{"network":{},"secrets":["api_token"]}}`, srcSecret)), 0o600); err != nil {
		t.Fatalf("poison src manifest: %v", err)
	}
	if err := os.WriteFile(tgtManifest, []byte(fmt.Sprintf(`{"schema_version":1,"id":"%s","name":"R6 FC Tgt","version":"1.0.0","role":"target","entry":"tgt-r6-fc.ts","entry_lang":"ts","permissions":{"network":{},"secrets":["webhook_token"]}}`, tgtSecret)), 0o600); err != nil {
		t.Fatalf("poison tgt manifest: %v", err)
	}

	// Source: TestPluginConnection + SyncNow
	_, testErr := mgr.TestPluginConnection(ctx, srcInst.InstanceID)
	if !errors.Is(testErr, ErrRedactionUnavailable) || !errors.Is(testErr, plugins.ErrApprovalRequired) {
		t.Fatalf("expected ErrRedactionUnavailable + ErrApprovalRequired, got %v", testErr)
	}
	if strings.Contains(testErr.Error(), srcSecret) {
		t.Fatalf("R6 violation: plaintext secret leaked in TestPluginConnection error when secret backend failed: %s", testErr.Error())
	}

	_, syncErr := mgr.SyncNow(ctx, srcInst.InstanceID)
	if !errors.Is(syncErr, ErrRedactionUnavailable) {
		t.Fatalf("expected ErrRedactionUnavailable on SyncNow, got %v", syncErr)
	}
	if strings.Contains(syncErr.Error(), srcSecret) {
		t.Fatalf("R6 violation: plaintext secret leaked in SyncNow error when secret backend failed: %s", syncErr.Error())
	}

	reloadedSrc, err := mgr.GetPlugin(ctx, srcInst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin(src): %v", err)
	}
	if reloadedSrc.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("expected src status=reapproval_required, got %q", reloadedSrc.Status)
	}
	if reloadedSrc.LastErrorSummary == nil || strings.Contains(*reloadedSrc.LastErrorSummary, srcSecret) || *reloadedSrc.LastErrorSummary != safeRedactionUnavailableSummary {
		t.Fatalf("R6 violation in src last_error_summary: got %v, want %q", reloadedSrc.LastErrorSummary, safeRedactionUnavailableSummary)
	}
	for _, rec := range mgr.GetDiagnostics(srcInst.InstanceID).Runs {
		if strings.Contains(rec.ErrorSummary, srcSecret) {
			t.Fatalf("R6 violation in src diagnostic RunRecord: %+v", rec)
		}
	}

	// Target: processClaimedDelivery pre-send gate failure
	mgr.TargetRunner().processClaimedDelivery(*claimOut.Delivery, *claimOut.Message, tgtInst.InstanceID, mgr.TargetRunner().DeliverTimeout())

	gotDel, err := st.DeliveryGet(ctx, delOut.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet: %v", err)
	}
	if gotDel.Status != domain.DeliveryStatusFailed {
		t.Fatalf("expected failed delivery on pre-send gate failure, got %q", gotDel.Status)
	}
	if strings.Contains(string(gotDel.ErrorJSON), tgtSecret) || !strings.Contains(string(gotDel.ErrorJSON), safeRedactionUnavailableSummary) {
		t.Fatalf("R6 violation in deliveries.error_json: %s", string(gotDel.ErrorJSON))
	}
	reloadedTgt, err := mgr.GetPlugin(ctx, tgtInst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin(tgt): %v", err)
	}
	if reloadedTgt.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("R9 violation: target status overwritten when secret backend failed: got %q", reloadedTgt.Status)
	}
	if reloadedTgt.LastErrorSummary == nil || strings.Contains(*reloadedTgt.LastErrorSummary, tgtSecret) || *reloadedTgt.LastErrorSummary != safeRedactionUnavailableSummary {
		t.Fatalf("R6 violation in target last_error_summary: got %v", reloadedTgt.LastErrorSummary)
	}
	for _, rec := range mgr.GetDiagnostics(tgtInst.InstanceID).Runs {
		if strings.Contains(rec.ErrorSummary, tgtSecret) {
			t.Fatalf("R6 violation in target diagnostic RunRecord: %+v", rec)
		}
	}
}

// TestR8MutationBarrierBlocksProbeEscapeWhileSQLiteWriteLockHeld reproduces Astra's Round 2 R8
// scenario: hold SQLite's write lock to stall disable/pause/uninstall/reconfigure DB commit,
// launch TestPluginConnection during that exact window, release write lock, and verify zero
// escaped probes and secondHits == 0 (F18 main goroutine assertions).
func TestR8MutationBarrierBlocksProbeEscapeWhileSQLiteWriteLockHeld(t *testing.T) {
	actions := []struct {
		name   string
		mutate func(ctx context.Context, mgr *Manager, instID, altURL string) error
	}{
		{
			name: "disable",
			mutate: func(ctx context.Context, mgr *Manager, instID, _ string) error {
				_, err := mgr.SetPluginEnabled(ctx, instID, false)
				return err
			},
		},
		{
			name: "pause",
			mutate: func(ctx context.Context, mgr *Manager, instID, _ string) error {
				_, err := mgr.SetPluginPaused(ctx, instID, true)
				return err
			},
		},
		{
			name: "uninstall",
			mutate: func(ctx context.Context, mgr *Manager, instID, _ string) error {
				return mgr.UninstallPlugin(ctx, instID)
			},
		},
		{
			name: "reconfigure",
			mutate: func(ctx context.Context, mgr *Manager, instID, altURL string) error {
				nextCfg := map[string]any{"endpoint": altURL}
				fp, fpErr := derivedFingerprintForInstance(ctx, mgr, instID, nextCfg)
				if fpErr != nil {
					return fpErr
				}
				_, err := mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
					InstanceID:                 instID,
					Config:                     nextCfg,
					ApproveDerivedHosts:        true,
					ExpectedDerivedFingerprint: fp,
				})
				return err
			},
		},
	}

	for _, tc := range actions {
		t.Run(tc.name, func(t *testing.T) {
			firstEntered := make(chan struct{}, 1)
			releaseFirst := make(chan struct{})
			var secondHits atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/step1" {
					select {
					case firstEntered <- struct{}{}:
					default:
					}
					select {
					case <-releaseFirst:
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("step1-ok"))
					case <-r.Context().Done():
						return
					}
					return
				}
				if r.URL.Path == "/step2" {
					secondHits.Add(1)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("step2-must-not-run"))
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			pluginFile := filepath.Join(t.TempDir(), "probe-r8-lock.ts")
			src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r8-lock-probe",
  "name": "R8 Lock Probe",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["endpoint"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function testConnection() {
  const base = host.config.get("endpoint") as string;
  try {
    host.http.request({ url: base + "/step1" });
  } catch (_e) {}
  host.http.request({ url: base + "/step2" });
  return { ok: true };
}
export async function sync() { return { committed: 0 }; }
`
			if err := os.WriteFile(pluginFile, []byte(src), 0o600); err != nil {
				t.Fatalf("write probe plugin: %v", err)
			}

			ctx := context.Background()
			dbPath := filepath.Join(t.TempDir(), "r8-lock.sqlite")
			st, err := store.Open(ctx, store.Options{DBPath: dbPath, BusyTimeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			bus := service.NewResourceEventBus()
			detach := bus.AttachStore(st)
			defer detach()
			mgr := NewManager(ManagerOptions{Store: st, EventBus: bus, Secrets: newMemSecretsStore()})
			if err := mgr.Start(ctx); err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			defer mgr.Close(ctx)

			inst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
				InstanceID:   "r8-lock-" + tc.name,
				ArtifactPath: pluginFile,
				Config:       map[string]any{"endpoint": srv.URL},
			})

			// Start probe #1 and wait until it is actively blocked inside /step1.
			probe1ErrCh := make(chan error, 1)
			go func() {
				_, pErr := mgr.TestPluginConnection(ctx, inst.InstanceID)
				probe1ErrCh <- pErr
			}()
			select {
			case <-firstEntered:
			case <-time.After(3 * time.Second):
				close(releaseFirst)
				t.Fatalf("timed out waiting for probe #1 to enter /step1")
			}

			// Acquire an external SQLite BEGIN IMMEDIATE write lock to deterministically stall
			// the mutation's DB commit after beginInstanceMutation has entered.
			lockDB, err := sql.Open("sqlite", dbPath)
			if err != nil {
				close(releaseFirst)
				t.Fatalf("open lockDB: %v", err)
			}
			defer func() { _ = lockDB.Close() }()
			lockConn, err := lockDB.Conn(ctx)
			if err != nil {
				close(releaseFirst)
				t.Fatalf("lockDB.Conn: %v", err)
			}
			defer func() { _ = lockConn.Close() }()
			if _, err := lockConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				close(releaseFirst)
				t.Fatalf("BEGIN IMMEDIATE on lockConn: %v", err)
			}
			lockHeld := true
			releaseLock := func() {
				if lockHeld {
					lockHeld = false
					_, _ = lockConn.ExecContext(context.Background(), "ROLLBACK")
				}
			}
			defer releaseLock()

			// Start mutation; revoking mutations (disable/pause/uninstall) enter beginInstanceMutation
			// immediately before stalling on the SQLite lock, whereas reconfigure (N2) waits to
			// invalidate until DB commit succeeds so invalid updates never kill valid live runs.
			mutateErrCh := make(chan error, 1)
			go func() {
				mutateErrCh <- tc.mutate(ctx, mgr, inst.InstanceID, srv.URL+"/alt")
			}()

			probe2ErrCh := make(chan error, 1)
			if tc.name != "reconfigure" {
				// Wait deterministically until mgr.mutating[inst.InstanceID] > 0.
				deadline := time.Now().Add(3 * time.Second)
				for {
					mgr.mu.Lock()
					mutCount := mgr.mutating[inst.InstanceID]
					mgr.mu.Unlock()
					if mutCount > 0 {
						break
					}
					if time.Now().After(deadline) {
						releaseLock()
						close(releaseFirst)
						t.Fatalf("timed out waiting for mutation barrier on %s", tc.name)
					}
					time.Sleep(2 * time.Millisecond)
				}

				// Launch probe #2 WHILE mutation is stalled pre-commit: MUST be rejected by mutation barrier (zero escape!).
				go func() {
					_, pErr := mgr.TestPluginConnection(ctx, inst.InstanceID)
					probe2ErrCh <- pErr
				}()

				select {
				case p2Err := <-probe2ErrCh:
					if !errors.Is(p2Err, plugins.ErrRunExpired) {
						releaseLock()
						close(releaseFirst)
						t.Fatalf("R8 violation: probe #2 during stalled %s expected ErrRunExpired, got %v", tc.name, p2Err)
					}
				case <-time.After(3 * time.Second):
					releaseLock()
					close(releaseFirst)
					t.Fatalf("R8 violation: probe #2 escaped mutation barrier during stalled %s", tc.name)
				}
			} else {
				// Give reconfigure a moment to block on SQLite lock, then launch probe #2 alongside probe #1.
				time.Sleep(25 * time.Millisecond)
				go func() {
					_, pErr := mgr.TestPluginConnection(ctx, inst.InstanceID)
					probe2ErrCh <- pErr
				}()
				time.Sleep(25 * time.Millisecond)
			}

			// Release SQLite write lock so mutation commits cleanly, then release /step1.
			releaseLock()
			select {
			case mErr := <-mutateErrCh:
				if mErr != nil {
					close(releaseFirst)
					t.Fatalf("mutate(%s) failed: %v", tc.name, mErr)
				}
			case <-time.After(3 * time.Second):
				close(releaseFirst)
				t.Fatalf("timed out waiting for mutate(%s) commit", tc.name)
			}
			close(releaseFirst)

			select {
			case p1Err := <-probe1ErrCh:
				if p1Err == nil {
					t.Fatalf("R8 violation: probe #1 succeeded after %s", tc.name)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for aborted probe #1 after %s", tc.name)
			}
			if tc.name == "reconfigure" {
				select {
				case p2Err := <-probe2ErrCh:
					if p2Err == nil {
						t.Fatalf("R8 violation: probe #2 succeeded after reconfigure")
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("timed out waiting for aborted probe #2 after reconfigure")
				}
			}

			if got := secondHits.Load(); got != 0 {
				t.Fatalf("R8 violation: /step2 received %d hits after %s, want 0", got, tc.name)
			}
		})
	}
}

// TestN1NoBackgroundWorkersBeforeStart verifies N1: installing enabled Target/Source plugins
// before Manager.Start() MUST NOT spawn background TargetRunner workers or SourceScheduler timers,
// eliminating startup lease-recovery claim races until Start() is explicitly called.
func TestN1NoBackgroundWorkersBeforeStart(t *testing.T) {
	ctx := context.Background()
	var webhookHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "n1-prestart.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	// Intentionally DO NOT call mgr.Start(ctx) yet!
	mgr := NewManager(ManagerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  newMemSecretsStore(),
	})
	defer mgr.Close(ctx)

	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:        "n1-tgt",
		ArtifactPath:      canaryPath(t, "canary-target.ts"),
		Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
		Secrets:           map[string]string{"webhook_token": randomSecret(t), "hmac_secret": randomSecret(t)},
		TargetID:          "n1-target",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 2,
	})

	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID: "s1", ExternalID: "n1-m1", Kind: "article", Title: "N1", Content: "Body", ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "n1-target",
		RequestID: "req-n1-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}

	// Explicit WakeTarget/WakeAll/OnResume before Start() must also remain strict no-ops.
	mgr.TargetRunner().WakeTarget("n1-target")
	mgr.TargetRunner().WakeAll()
	mgr.OnResume()
	time.Sleep(60 * time.Millisecond)

	if hits := webhookHits.Load(); hits != 0 {
		t.Fatalf("N1 violation: background TargetRunner delivered %d times before Manager.Start()", hits)
	}
	curDel, err := st.DeliveryGet(ctx, delOut.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet: %v", err)
	}
	if curDel.Status != domain.DeliveryStatusPending {
		t.Fatalf("N1 violation: delivery status changed to %q before Manager.Start()", curDel.Status)
	}

	// Once Start() is called, TargetRunner wakes and delivers cleanly.
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	delivered := waitForDeliveryStatus(t, st, delOut.Delivery.ID, domain.DeliveryStatusDelivered)
	if delivered.Status != domain.DeliveryStatusDelivered || webhookHits.Load() != 1 {
		t.Fatalf("expected delivery to succeed after Start(): status=%q hits=%d", delivered.Status, webhookHits.Load())
	}
}

// TestR5ConcurrentUninstallAndReinstallCannotClobberNewInstanceOrSecrets reproduces Astra's
// Round 3 R5 probe: block install #1 on its 2nd secret write -> attempt concurrent Uninstall +
// fresh Install for the same instance_id -> release install #1 with failure -> verify per-instance
// lifecycle serialization and reservation ownership tokens prevent any deletion of the new
// instance, its secrets, or active targets.
func TestR5ConcurrentUninstallAndReinstallCannotClobberNewInstanceOrSecrets(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r5-reinstall.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	inFirstInstallSecondSecret := make(chan struct{}, 1)
	releaseFirstInstall := make(chan struct{})
	var firstTokenWriteHit atomic.Bool

	failSec := &failingSecretsStore{
		memSecretsStore: newMemSecretsStore(),
		onSet: func(key string) error {
			// Sorted refs for canary-target: ["hmac_secret", "webhook_token"].
			// Block & fail ONLY the first attempt's webhook_token write; let reinstall succeed!
			if strings.Contains(key, "inst-r5-race") && strings.Contains(key, "webhook_token") && firstTokenWriteHit.CompareAndSwap(false, true) {
				select {
				case inFirstInstallSecondSecret <- struct{}{}:
				default:
				}
				<-releaseFirstInstall
				return errors.New("simulated keychain outage on install #1")
			}
			return nil
		},
	}

	mgr := NewManager(ManagerOptions{Store: st, EventBus: bus, Secrets: failSec})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	targetPath := canaryPath(t, "canary-target.ts")
	preview, err := mgr.PreviewArtifact(targetPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}

	oldToken := randomSecret(t)
	oldHMAC := randomSecret(t)
	newToken := randomSecret(t)
	newHMAC := randomSecret(t)

	install1ErrCh := make(chan error, 1)
	go func() {
		_, iErr := mgr.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             "inst-r5-race",
			ArtifactPath:           targetPath,
			ExpectedArtifactSHA256: preview.ArtifactSHA256,
			ExpectedManifestHash:   preview.ManifestHash,
			Config:                 map[string]any{"webhook_url": "http://127.0.0.1:42101/old"},
			Secrets:                map[string]string{"webhook_token": oldToken, "hmac_secret": oldHMAC},
			TargetID:               "tgt-r5-race",
			TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts:      2,
		})
		install1ErrCh <- iErr
	}()

	select {
	case <-inFirstInstallSecondSecret:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for install #1 to reach 2nd secret write")
	}

	// Launch concurrent uninstall + reuse attempt (must be rejected under R2) + fresh install
	// with a new instance_id while install #1 is stalled.
	type concurrentResult struct {
		reuseErr error
		freshErr error
	}
	reinstallDone := make(chan concurrentResult, 1)
	go func() {
		_ = mgr.UninstallPlugin(ctx, "inst-r5-race")
		_, reuseErr := mgr.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             "inst-r5-race",
			ArtifactPath:           targetPath,
			ExpectedArtifactSHA256: preview.ArtifactSHA256,
			ExpectedManifestHash:   preview.ManifestHash,
			Config:                 map[string]any{"webhook_url": "http://127.0.0.1:42102/reuse"},
			Secrets:                map[string]string{"webhook_token": newToken, "hmac_secret": newHMAC},
			TargetID:               "tgt-r5-race",
			TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts:      3,
		})
		_, freshErr := mgr.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             "inst-r5-race-v2",
			ArtifactPath:           targetPath,
			ExpectedArtifactSHA256: preview.ArtifactSHA256,
			ExpectedManifestHash:   preview.ManifestHash,
			Config:                 map[string]any{"webhook_url": "http://127.0.0.1:42102/new"},
			Secrets:                map[string]string{"webhook_token": newToken, "hmac_secret": newHMAC},
			TargetID:               "tgt-r5-race",
			TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts:      3,
		})
		reinstallDone <- concurrentResult{reuseErr: reuseErr, freshErr: freshErr}
	}()

	// Verify reinstall is serialized behind install #1 (must NOT overtake while install #1 holds lifecycle lock).
	select {
	case res := <-reinstallDone:
		close(releaseFirstInstall)
		t.Fatalf("R5 violation: concurrent reinstall overtook in-flight install #1 (res=%+v)", res)
	case <-time.After(30 * time.Millisecond):
	}

	// Now release install #1 to fail & roll back.
	close(releaseFirstInstall)

	select {
	case i1Err := <-install1ErrCh:
		if i1Err == nil {
			t.Fatalf("expected install #1 to fail")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for install #1")
	}

	select {
	case res := <-reinstallDone:
		if !domain.IsErrorCode(res.reuseErr, domain.ErrCodeConflict) {
			t.Fatalf("expected reusing rolled-back instance_id to return conflict, got %v", res.reuseErr)
		}
		if res.freshErr != nil {
			t.Fatalf("expected fresh install with new instance_id to succeed cleanly after install #1 rolled back, got %v", res.freshErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for reinstall #2")
	}

	// Assert the new instance, its target, and its secrets are 100% intact!
	inst, err := mgr.GetPlugin(ctx, "inst-r5-race-v2")
	if err != nil {
		t.Fatalf("R5 violation: new instance missing after install #1 rollback: %v", err)
	}
	if !strings.Contains(string(inst.ConfigJSON), "42102/new") {
		t.Fatalf("expected new instance config, got %s", string(inst.ConfigJSON))
	}
	tc, err := st.TargetConfigGet(ctx, "tgt-r5-race")
	if err != nil || tc.MaxAttempts != 3 {
		t.Fatalf("R5 violation: new target_configs missing or wrong: (%+v, %v)", tc, err)
	}
	prov := NewSecretsStoreProvider(failSec)
	if got, err := prov.GetSecret(ctx, "inst-r5-race-v2", "webhook_token"); err != nil || got != newToken {
		t.Fatalf("R5 violation: new webhook_token clobbered: (%q, %v)", got, err)
	}
	if got, err := prov.GetSecret(ctx, "inst-r5-race-v2", "hmac_secret"); err != nil || got != newHMAC {
		t.Fatalf("R5 violation: new hmac_secret clobbered: (%q, %v)", got, err)
	}

	// Part 2: Store-level instance_id non-reuse blocks re-reserving a deleted ID, and
	// reservation ownership token directly blocks stale rollback/activation.
	_, oldResToken, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "inst-r5-token-check",
		PluginID:             inst.PluginID,
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Old Placeholder",
		ArtifactPath:         inst.ArtifactPath,
		ApprovedSHA256:       inst.ApprovedSHA256,
		ApprovedManifestJSON: inst.ApprovedManifestJSON,
		ApprovalRecordJSON:   inst.ApprovalRecordJSON,
		ConfigJSON:           inst.ConfigJSON,
	}, nil)
	if err != nil {
		t.Fatalf("ReserveInstall #1: %v", err)
	}
	if err := st.PluginInstanceDelete(ctx, "inst-r5-token-check"); err != nil {
		t.Fatalf("out-of-band delete: %v", err)
	}
	if _, _, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "inst-r5-token-check",
		PluginID:             inst.PluginID,
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Reused Instance",
		ArtifactPath:         inst.ArtifactPath,
		ApprovedSHA256:       inst.ApprovedSHA256,
		ApprovedManifestJSON: inst.ApprovedManifestJSON,
		ApprovalRecordJSON:   inst.ApprovalRecordJSON,
		ConfigJSON:           inst.ConfigJSON,
	}, nil); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected reusing deleted instance_id to return conflict, got %v", err)
	}
	_, newResToken, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "inst-r5-token-check-v2",
		PluginID:             inst.PluginID,
		Kind:                 domain.PluginKindSource,
		DisplayName:          "New Instance",
		ArtifactPath:         inst.ArtifactPath,
		ApprovedSHA256:       inst.ApprovedSHA256,
		ApprovedManifestJSON: inst.ApprovedManifestJSON,
		ApprovalRecordJSON:   inst.ApprovalRecordJSON,
		ConfigJSON:           inst.ConfigJSON,
	}, nil)
	if err != nil {
		t.Fatalf("ReserveInstall #2: %v", err)
	}
	if err := st.PluginInstanceRollbackReserved(ctx, "inst-r5-token-check-v2", oldResToken); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("R5 violation: wrong reservation token rollback must return conflict, got %v", err)
	}
	if _, _, err := st.PluginInstanceActivateWithSourceAndTarget(ctx, "inst-r5-token-check-v2", oldResToken, true, false, "", nil); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("R5 violation: wrong reservation token activate must return conflict, got %v", err)
	}
	if _, _, err := st.PluginInstanceActivateWithSourceAndTarget(ctx, "inst-r5-token-check-v2", newResToken, true, false, "", nil); err != nil {
		t.Fatalf("Activate #2: %v", err)
	}
	if err := st.PluginInstanceRollbackReserved(ctx, "inst-r5-token-check-v2", newResToken); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("R5 violation: post-activation stale reservation token rollback must return conflict, got %v", err)
	}
	stillThere, err := st.PluginInstanceGet(ctx, "inst-r5-token-check-v2")
	if err != nil || stillThere.DisplayName != "New Instance" || !stillThere.Enabled {
		t.Fatalf("R5 violation: newer instance damaged by stale rollback: (%+v, %v)", stillThere, err)
	}
}

// TestR6MidFlightSecretBackendOutageAfterInitialReadFailsClosedZeroLeak reproduces Astra's
// Round 3 R6 counterexample: initial buildInstanceRedactor read succeeds, then the subsequent
// sandbox preRegisterSecrets read (either in NewSandbox or Sandbox.Call) encounters a backend
// outage while JS would throw an error containing the random secret -> MUST fail closed BEFORE
// executing JS with zero plaintext leak across API errors, diagnostics, SQLite, and error_json.
func TestR6MidFlightSecretBackendOutageAfterInitialReadFailsClosedZeroLeak(t *testing.T) {
	ctx := context.Background()

	// Fail on 2nd secret Get (inside NewSandbox) and on 3rd secret Get (inside Sandbox.Call).
	for _, failAtCall := range []int32{2, 3} {
		t.Run(fmt.Sprintf("fail_at_secret_read_%d", failAtCall), func(t *testing.T) {
			st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r6-midflight.sqlite")})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			bus := service.NewResourceEventBus()
			detach := bus.AttachStore(st)
			defer detach()

			var readCounter atomic.Int32
			var failEnabled atomic.Bool
			failSec := &failingSecretsStore{
				memSecretsStore: newMemSecretsStore(),
				onGet: func(key string) error {
					if !failEnabled.Load() {
						return nil
					}
					n := readCounter.Add(1)
					if n >= failAtCall {
						return errors.New("simulated mid-flight keychain failure")
					}
					return nil
				},
			}

			mgr := NewManager(ManagerOptions{Store: st, EventBus: bus, Secrets: failSec})
			if err := mgr.Start(ctx); err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			defer mgr.Close(ctx)

			srcSecret := randomSecret(t)
			srcFile := filepath.Join(t.TempDir(), "src-r6-mid.ts")
			srcCode := fmt.Sprintf(`/* @postperch-manifest
{"schema_version":1,"id":"postperch.r6-mid-src","name":"R6 Mid Src","version":"1.0.0","role":"source","entry_lang":"ts","permissions":{"network":{},"secrets":["api_token"]}}
*/
export async function testConnection() { throw new Error("js leaked %s"); }
export async function sync() { throw new Error("js leaked %s"); }
`, srcSecret, srcSecret)
			if err := os.WriteFile(srcFile, []byte(srcCode), 0o600); err != nil {
				t.Fatalf("write src plugin: %v", err)
			}
			srcInst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
				InstanceID:   "r6-mid-src",
				ArtifactPath: srcFile,
				Secrets:      map[string]string{"api_token": srcSecret},
			})

			tgtSecret := randomSecret(t)
			tgtFile := filepath.Join(t.TempDir(), "tgt-r6-mid.ts")
			tgtCode := fmt.Sprintf(`/* @postperch-manifest
{"schema_version":1,"id":"postperch.r6-mid-tgt","name":"R6 Mid Tgt","version":"1.0.0","role":"target","entry_lang":"ts","permissions":{"network":{},"secrets":["webhook_token"]}}
*/
export async function deliver() { throw new Error("js target leaked %s"); }
`, tgtSecret)
			if err := os.WriteFile(tgtFile, []byte(tgtCode), 0o600); err != nil {
				t.Fatalf("write tgt plugin: %v", err)
			}
			tgtInst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
				InstanceID:        "r6-mid-tgt",
				ArtifactPath:      tgtFile,
				Secrets:           map[string]string{"webhook_token": tgtSecret},
				Paused:            true,
				TargetID:          "r6-mid-target",
				TargetIdempotency: domain.TargetIdempotencyDeliveryID,
				TargetMaxAttempts: 1,
			})

			// 1. TestPluginConnection: 1st read (buildInstanceRedactor) succeeds, failAtCall fails!
			readCounter.Store(0)
			failEnabled.Store(true)
			_, tcErr := mgr.TestPluginConnection(ctx, srcInst.InstanceID)
			if !errors.Is(tcErr, plugins.ErrRedactionUnavailable) {
				t.Fatalf("expected ErrRedactionUnavailable on TestPluginConnection, got %v", tcErr)
			}
			if strings.Contains(tcErr.Error(), srcSecret) {
				t.Fatalf("R6 violation: secret leaked in TestPluginConnection error: %s", tcErr.Error())
			}

			// 2. SyncNow: reset readCounter so 1st read succeeds and failAtCall fails!
			readCounter.Store(0)
			_, syncErr := mgr.SyncNow(ctx, srcInst.InstanceID)
			if !errors.Is(syncErr, plugins.ErrRedactionUnavailable) {
				t.Fatalf("expected ErrRedactionUnavailable on SyncNow, got %v", syncErr)
			}
			if strings.Contains(syncErr.Error(), srcSecret) {
				t.Fatalf("R6 violation: secret leaked in SyncNow error: %s", syncErr.Error())
			}
			reloadedSrc, err := mgr.GetPlugin(ctx, srcInst.InstanceID)
			if err != nil {
				t.Fatalf("GetPlugin(src): %v", err)
			}
			if reloadedSrc.LastErrorSummary != nil && strings.Contains(*reloadedSrc.LastErrorSummary, srcSecret) {
				t.Fatalf("R6 violation: secret leaked in src last_error_summary: %s", *reloadedSrc.LastErrorSummary)
			}
			for _, rec := range mgr.GetDiagnostics(srcInst.InstanceID).Runs {
				if strings.Contains(rec.ErrorSummary, srcSecret) {
					t.Fatalf("R6 violation: secret leaked in src diagnostics: %+v", rec)
				}
			}

			// 3. Target Runner deliver path: claim while paused, then execute processClaimedDelivery.
			failEnabled.Store(false)
			msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
				SourceID: "s1", ExternalID: fmt.Sprintf("r6-mid-%d", failAtCall), Kind: "article", Title: "R6 Mid", Content: "Body", ContentType: domain.ContentTypePlain,
			})
			if err != nil {
				t.Fatalf("MessageCreate: %v", err)
			}
			delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
				MessageID: msgOut.Message.ID,
				TargetID:  "r6-mid-target",
				RequestID: fmt.Sprintf("req-r6-mid-%d", failAtCall),
			})
			if err != nil {
				t.Fatalf("DeliveryCreate: %v", err)
			}
			claimOut, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "r6-mid-target"})
			if err != nil || claimOut.Delivery == nil {
				t.Fatalf("DeliveryClaim: %v", err)
			}
			if _, err := mgr.SetPluginPaused(ctx, tgtInst.InstanceID, false); err != nil {
				t.Fatalf("unpause tgt: %v", err)
			}

			readCounter.Store(0)
			failEnabled.Store(true)
			mgr.TargetRunner().processClaimedDelivery(*claimOut.Delivery, *claimOut.Message, tgtInst.InstanceID, mgr.TargetRunner().DeliverTimeout())
			failEnabled.Store(false)

			gotDel, err := st.DeliveryGet(ctx, delOut.Delivery.ID)
			if err != nil {
				t.Fatalf("DeliveryGet: %v", err)
			}
			if strings.Contains(string(gotDel.ErrorJSON), tgtSecret) {
				t.Fatalf("R6 violation: secret leaked in deliveries.error_json: %s", string(gotDel.ErrorJSON))
			}
			if failAtCall == 2 {
				// Pre-sandbox ErrRedactionUnavailable releases unsent claim back to pending (P1-7)
				// and records fixed safe summary in diagnostics with zero secret leakage.
				if gotDel.Status != domain.DeliveryStatusPending || gotDel.AttemptCount != 0 {
					t.Fatalf("expected pre-sandbox ErrRedactionUnavailable to release claim back to pending (0 attempts), got status=%q attempts=%d", gotDel.Status, gotDel.AttemptCount)
				}
				runs := mgr.GetDiagnostics(tgtInst.InstanceID).Runs
				if len(runs) == 0 || !strings.Contains(runs[len(runs)-1].ErrorSummary, safeRedactionUnavailableSummary) {
					t.Fatalf("expected fixed safe summary in target diagnostics for pre-sandbox ErrRedactionUnavailable, got %+v", runs)
				}
			} else if !strings.Contains(string(gotDel.ErrorJSON), safeRedactionUnavailableSummary) {
				t.Fatalf("expected fixed safe summary in deliveries.error_json, got %s", string(gotDel.ErrorJSON))
			}
			reloadedTgt, err := mgr.GetPlugin(ctx, tgtInst.InstanceID)
			if err != nil {
				t.Fatalf("GetPlugin(tgt): %v", err)
			}
			if reloadedTgt.LastErrorSummary != nil && strings.Contains(*reloadedTgt.LastErrorSummary, tgtSecret) {
				t.Fatalf("R6 violation: secret leaked in target last_error_summary: %s", *reloadedTgt.LastErrorSummary)
			}
			for _, rec := range mgr.GetDiagnostics(tgtInst.InstanceID).Runs {
				if strings.Contains(rec.ErrorSummary, tgtSecret) {
					t.Fatalf("R6 violation: secret leaked in target diagnostics: %+v", rec)
				}
			}
		})
	}
}

// TestR8SyncNowBlockedDuringSecretReadAbortsAfterDisableWithZeroHTTPHits reproduces Astra's
// Round 3 R8 counterexample: SyncNow reads enabled=true and blocks during buildInstanceRedactor's
// secret read -> SetPluginEnabled(false) completes -> secret read unblocks -> loadVerifiedSandbox
// detects generation change and aborts with ErrRunExpired and 0 outbound HTTP requests.
func TestR8SyncNowBlockedDuringSecretReadAbortsAfterDisableWithZeroHTTPHits(t *testing.T) {
	ctx := context.Background()
	var syncHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		syncHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	inSecretRead := make(chan struct{}, 1)
	releaseSecretRead := make(chan struct{})
	var blockOnce atomic.Bool
	var armed atomic.Bool

	failSec := &failingSecretsStore{
		memSecretsStore: newMemSecretsStore(),
		onGet: func(key string) error {
			if armed.Load() && strings.Contains(key, "r8-sync-disable") && blockOnce.CompareAndSwap(false, true) {
				select {
				case inSecretRead <- struct{}{}:
				default:
				}
				<-releaseSecretRead
			}
			return nil
		},
	}

	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "r8-sync-disable.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()
	mgr := NewManager(ManagerOptions{Store: st, EventBus: bus, Secrets: failSec})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	pluginFile := filepath.Join(t.TempDir(), "r8-sync.ts")
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r8-sync",
  "name": "R8 Sync",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    },
    "secrets": ["api_token"]
  }
}
*/
export async function sync() {
  const url = host.config.get("feed_url") as string;
  host.http.request({ url });
  return { committed: 0 };
}
`
	if err := os.WriteFile(pluginFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write sync plugin: %v", err)
	}

	inst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:   "r8-sync-disable",
		ArtifactPath: pluginFile,
		Config:       map[string]any{"feed_url": srv.URL + "/feed"},
		Secrets:      map[string]string{"api_token": randomSecret(t)},
	})

	armed.Store(true)
	syncErrCh := make(chan error, 1)
	go func() {
		_, sErr := mgr.SyncNow(ctx, inst.InstanceID)
		syncErrCh <- sErr
	}()

	select {
	case <-inSecretRead:
	case <-time.After(3 * time.Second):
		close(releaseSecretRead)
		t.Fatalf("timed out waiting for SyncNow to enter secret read")
	}

	// Disable the plugin and wait for Disable to return BEFORE unblocking SyncNow's secret read.
	if _, err := mgr.SetPluginEnabled(ctx, inst.InstanceID, false); err != nil {
		close(releaseSecretRead)
		t.Fatalf("SetPluginEnabled(false): %v", err)
	}

	close(releaseSecretRead)

	select {
	case sErr := <-syncErrCh:
		if !errors.Is(sErr, plugins.ErrRunExpired) {
			t.Fatalf("R8 violation: expected ErrRunExpired after Disable during SyncNow verification, got %v", sErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for SyncNow after Disable")
	}

	if got := syncHits.Load(); got != 0 {
		t.Fatalf("R8 violation: disabled Source plugin emitted %d HTTP requests after Disable returned, want 0", got)
	}
}

// TestN3SourcePollingResumesAfterReconfigureDuringSecretReadAndStaysStoppedWhenDisabled reproduces
// Astra's Round 4 N3 counterexample:
//  1. Enabled Source (30ms poll) blocks during scheduled tick's secret read -> UpdatePluginConfig
//     commits new URL -> secret read unblocks -> without manual SyncNow, automatic polling continues
//     hitting the NEW config URL (covering both immediate-unblock and delayed-unblock Case A2).
//  2. Disable / Pause / Uninstall / reapproval_required during scheduled tick's secret read MUST
//     NEVER re-arm the timer (0 HTTP hits and slot stays unscheduled with timer == nil).
func TestN3SourcePollingResumesAfterReconfigureDuringSecretReadAndStaysStoppedWhenDisabled(t *testing.T) {
	const pluginTemplate = `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.n3-poll",
  "name": "N3 Poll",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    },
    "secrets": ["api_token"]
  }
}
*/
export async function sync() {
  const url = host.config.get("feed_url") as string;
  host.http.request({ url });
  return { committed: 0, next_delay_ms: 30 };
}
`

	// Subtest 1: Reconfigure (and secret rotation) during blocked scheduled secret read -> polling resumes automatically.
	for _, tc := range []struct {
		name              string
		waitBeforeUnblock time.Duration
		alsoRotateSecret  bool
	}{
		{name: "reconfigure_immediate_unblock", waitBeforeUnblock: 0},
		{name: "reconfigure_after_timer_overlap", waitBeforeUnblock: 50 * time.Millisecond},
		{name: "secret_rotation_during_tick", waitBeforeUnblock: 50 * time.Millisecond, alsoRotateSecret: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var v1Hits atomic.Int32
			var v2Hits atomic.Int32
			v2ReachedTwo := make(chan struct{}, 1)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1":
					v1Hits.Add(1)
				case "/v2":
					if v2Hits.Add(1) >= 2 {
						select {
						case v2ReachedTwo <- struct{}{}:
						default:
						}
					}
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"items":[]}`))
			}))
			defer srv.Close()

			inSecretRead := make(chan struct{}, 1)
			releaseSecretRead := make(chan struct{})
			var blockOnce atomic.Bool
			var armed atomic.Bool

			failSec := &failingSecretsStore{
				memSecretsStore: newMemSecretsStore(),
				onGet: func(key string) error {
					if armed.Load() && strings.Contains(key, "n3-src") && blockOnce.CompareAndSwap(false, true) {
						select {
						case inSecretRead <- struct{}{}:
						default:
						}
						<-releaseSecretRead
					}
					return nil
				},
			}

			st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "n3-resume.sqlite")})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			bus := service.NewResourceEventBus()
			detach := bus.AttachStore(st)
			defer detach()

			mgr := NewManager(ManagerOptions{
				Store:               st,
				EventBus:            bus,
				Secrets:             failSec,
				DefaultPollInterval: 30 * time.Millisecond,
				MinPollDelay:        10 * time.Millisecond,
				MaxPollDelay:        1 * time.Second,
			})
			if err := mgr.Start(ctx); err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			defer mgr.Close(ctx)

			pluginFile := filepath.Join(t.TempDir(), "n3-poll.ts")
			if err := os.WriteFile(pluginFile, []byte(pluginTemplate), 0o600); err != nil {
				t.Fatalf("write plugin: %v", err)
			}

			armed.Store(true)
			inst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
				InstanceID:   "n3-src",
				ArtifactPath: pluginFile,
				Config:       map[string]any{"feed_url": srv.URL + "/v1"},
				Secrets:      map[string]string{"api_token": randomSecret(t)},
			})

			select {
			case <-inSecretRead:
			case <-time.After(3 * time.Second):
				close(releaseSecretRead)
				t.Fatalf("timed out waiting for scheduled tick to enter secret read")
			}

			// Reconfigure to /v2 while scheduled tick is blocked in secret read.
			v2Cfg := map[string]any{"feed_url": srv.URL + "/v2"}
			if _, err := mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
				InstanceID:                 inst.InstanceID,
				Config:                     v2Cfg,
				ApproveDerivedHosts:        true,
				ExpectedDerivedFingerprint: mustDerivedFingerprint(t, mgr, inst.InstanceID, v2Cfg),
			}); err != nil {
				close(releaseSecretRead)
				t.Fatalf("UpdatePluginConfig: %v", err)
			}
			if tc.alsoRotateSecret {
				if err := mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"api_token": randomSecret(t)}); err != nil {
					close(releaseSecretRead)
					t.Fatalf("SetPluginSecrets: %v", err)
				}
			}

			if tc.waitBeforeUnblock > 0 {
				time.Sleep(tc.waitBeforeUnblock)
			}
			close(releaseSecretRead)

			// Without ANY manual SyncNow, automatic polling MUST continue hitting /v2 repeatedly!
			select {
			case <-v2ReachedTwo:
			case <-time.After(3 * time.Second):
				t.Fatalf("N3 violation (%s): Source stopped automatic polling after reconfigure (v1Hits=%d v2Hits=%d)", tc.name, v1Hits.Load(), v2Hits.Load())
			}

			if gotV1 := v1Hits.Load(); gotV1 != 0 {
				t.Fatalf("expected 0 hits to old /v1 after reconfigure during secret read, got %d", gotV1)
			}
		})
	}

	// Subtest 2: Disable / Pause / Uninstall / reapproval_required during scheduled tick MUST NOT re-arm!
	stopCases := []struct {
		name   string
		action func(ctx context.Context, mgr *Manager, instID, pluginFile string) error
	}{
		{
			name: "disable",
			action: func(ctx context.Context, mgr *Manager, instID, _ string) error {
				_, err := mgr.SetPluginEnabled(ctx, instID, false)
				return err
			},
		},
		{
			name: "pause",
			action: func(ctx context.Context, mgr *Manager, instID, _ string) error {
				_, err := mgr.SetPluginPaused(ctx, instID, true)
				return err
			},
		},
		{
			name: "uninstall",
			action: func(ctx context.Context, mgr *Manager, instID, _ string) error {
				return mgr.UninstallPlugin(ctx, instID)
			},
		},
		{
			name: "reapproval_required",
			action: func(ctx context.Context, mgr *Manager, instID, pluginFile string) error {
				// Tamper file on disk and trigger UpdatePluginConfig so SQLite persists reapproval_required
				// and invalidates instanceGen while the scheduled tick is still blocked on secret read.
				if err := os.WriteFile(pluginFile, []byte(pluginTemplate+"\n// tampered\n"), 0o600); err != nil {
					return err
				}
				_, err := mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
					InstanceID: instID,
					Config:     map[string]any{"feed_url": "http://127.0.0.1:1/tampered"},
				})
				if !errors.Is(err, plugins.ErrApprovalRequired) {
					return fmt.Errorf("expected ErrApprovalRequired on tampered file, got %v", err)
				}
				return nil
			},
		},
	}

	for _, sc := range stopCases {
		t.Run("no_rearm_on_"+sc.name, func(t *testing.T) {
			ctx := context.Background()
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"items":[]}`))
			}))
			defer srv.Close()

			inSecretRead := make(chan struct{}, 1)
			releaseSecretRead := make(chan struct{})
			var blockOnce atomic.Bool
			var armed atomic.Bool

			failSec := &failingSecretsStore{
				memSecretsStore: newMemSecretsStore(),
				onGet: func(key string) error {
					if armed.Load() && strings.Contains(key, "n3-stop") && blockOnce.CompareAndSwap(false, true) {
						select {
						case inSecretRead <- struct{}{}:
						default:
						}
						<-releaseSecretRead
					}
					return nil
				},
			}

			st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "n3-stop-"+sc.name+".sqlite")})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			bus := service.NewResourceEventBus()
			detach := bus.AttachStore(st)
			defer detach()

			mgr := NewManager(ManagerOptions{
				Store:               st,
				EventBus:            bus,
				Secrets:             failSec,
				DefaultPollInterval: 30 * time.Millisecond,
				MinPollDelay:        10 * time.Millisecond,
				MaxPollDelay:        1 * time.Second,
			})
			if err := mgr.Start(ctx); err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			defer mgr.Close(ctx)

			pluginFile := filepath.Join(t.TempDir(), "n3-stop.ts")
			if err := os.WriteFile(pluginFile, []byte(pluginTemplate), 0o600); err != nil {
				t.Fatalf("write plugin: %v", err)
			}

			armed.Store(true)
			inst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
				InstanceID:   "n3-stop-" + sc.name,
				ArtifactPath: pluginFile,
				Config:       map[string]any{"feed_url": srv.URL + "/v1"},
				Secrets:      map[string]string{"api_token": randomSecret(t)},
			})

			select {
			case <-inSecretRead:
			case <-time.After(3 * time.Second):
				close(releaseSecretRead)
				t.Fatalf("timed out waiting for scheduled tick secret read")
			}

			if err := sc.action(ctx, mgr, inst.InstanceID, pluginFile); err != nil {
				close(releaseSecretRead)
				t.Fatalf("stop action %s failed: %v", sc.name, err)
			}
			close(releaseSecretRead)

			// Wait across multiple 30ms poll intervals and assert 0 HTTP requests and no armed timer.
			time.Sleep(110 * time.Millisecond)

			if got := hits.Load(); got != 0 {
				t.Fatalf("N3 violation (%s): Source emitted %d HTTP hits after stop action, want 0", sc.name, got)
			}
			sched := mgr.SourceScheduler()
			sched.mu.Lock()
			slot := sched.slots[inst.InstanceID]
			stillScheduled := slot != nil && slot.scheduled
			hasTimer := slot != nil && slot.timer != nil
			sched.mu.Unlock()
			if stillScheduled || hasTimer {
				t.Fatalf("N3 violation (%s): timer re-armed on stopped Source (scheduled=%v timer=%v)", sc.name, stillScheduled, hasTimer)
			}
		})
	}
}

// TestN3UpdateConfigPreservesReapprovalRequiredUntilExplicitReauthorize reproduces Astra's exact
// sequence: install enabled Source -> tamper artifact until SQLite persists reapproval_required ->
// restore original bytes WITHOUT ReauthorizePlugin -> call UpdatePluginConfig changing path on the
// same host -> verify returned & persisted status remain reapproval_required, error summary is
// preserved, and 0 automatic HTTP requests fire over 200ms -> then call ReauthorizePlugin and
// verify automatic polling resumes.
func TestN3UpdateConfigPreservesReapprovalRequiredUntilExplicitReauthorize(t *testing.T) {
	ctx := context.Background()
	var afterUpdateHits atomic.Int32
	var trackHits atomic.Bool
	hitAfterReauth := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if trackHits.Load() {
			if afterUpdateHits.Add(1) >= 1 {
				select {
				case hitAfterReauth <- struct{}{}:
				default:
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "n3-reapproval.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	mgr := NewManager(ManagerOptions{
		Store:               st,
		EventBus:            bus,
		Secrets:             newMemSecretsStore(),
		DefaultPollInterval: 30 * time.Millisecond,
		MinPollDelay:        10 * time.Millisecond,
		MaxPollDelay:        1 * time.Second,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	origSrc := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.n3-reapproval",
  "name": "N3 Reapproval",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function sync() {
  const url = host.config.get("feed_url") as string;
  host.http.request({ url });
  return { committed: 0, next_delay_ms: 30 };
}
`)
	pluginFile := filepath.Join(t.TempDir(), "n3-reapproval.ts")
	if err := os.WriteFile(pluginFile, origSrc, 0o600); err != nil {
		t.Fatalf("write orig plugin: %v", err)
	}

	inst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:   "n3-reapproval-src",
		ArtifactPath: pluginFile,
		Config:       map[string]any{"feed_url": srv.URL + "/a"},
	})

	// Tamper artifact on disk and wait for SQLite to persist reapproval_required + error summary.
	if err := os.WriteFile(pluginFile, append(append([]byte(nil), origSrc...), []byte("\n// tampered\n")...), 0o600); err != nil {
		t.Fatalf("tamper plugin: %v", err)
	}
	var origErrSummary string
	deadline := time.Now().Add(3 * time.Second)
	for {
		cur, err := mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin: %v", err)
		}
		if cur.Status == domain.PluginStatusReapprovalRequired && cur.LastErrorSummary != nil && *cur.LastErrorSummary != "" {
			origErrSummary = *cur.LastErrorSummary
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for reapproval_required; got status=%q summary=%v", cur.Status, cur.LastErrorSummary)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Restore original bytes WITHOUT calling ReauthorizePlugin, then update path on same host.
	if err := os.WriteFile(pluginFile, origSrc, 0o600); err != nil {
		t.Fatalf("restore orig plugin: %v", err)
	}
	trackHits.Store(true)
	afterUpdateHits.Store(0)

	updated, err := mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config:     map[string]any{"feed_url": srv.URL + "/b"},
	})
	if err != nil {
		t.Fatalf("UpdatePluginConfig after restoring bytes: %v", err)
	}
	if updated.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("N3 violation: UpdatePluginConfig reset status to %q, want %q", updated.Status, domain.PluginStatusReapprovalRequired)
	}
	if updated.LastErrorSummary == nil || *updated.LastErrorSummary != origErrSummary {
		t.Fatalf("N3 violation: UpdatePluginConfig cleared or altered last_error_summary: got %v, want %q", updated.LastErrorSummary, origErrSummary)
	}

	reloaded, err := mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin after UpdatePluginConfig: %v", err)
	}
	if reloaded.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("N3 violation: persisted status reset to %q, want %q", reloaded.Status, domain.PluginStatusReapprovalRequired)
	}
	if reloaded.LastErrorSummary == nil || *reloaded.LastErrorSummary != origErrSummary {
		t.Fatalf("N3 violation: persisted last_error_summary altered: got %v, want %q", reloaded.LastErrorSummary, origErrSummary)
	}

	// Wait 200ms (>6 poll intervals): automatic HTTP requests MUST remain 0!
	time.Sleep(200 * time.Millisecond)
	if got := afterUpdateHits.Load(); got != 0 {
		t.Fatalf("N3 violation: Source resumed automatic polling (%d hits) without ReauthorizePlugin", got)
	}

	// Now explicitly re-authorize via PreviewArtifact + ReauthorizePlugin -> polling MUST resume!
	preview, err := mgr.PreviewArtifact(pluginFile, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	reauth, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
	})
	if err != nil {
		t.Fatalf("ReauthorizePlugin: %v", err)
	}
	if reauth.Status != domain.PluginStatusIdle {
		t.Fatalf("expected status=idle after ReauthorizePlugin, got %q", reauth.Status)
	}

	select {
	case <-hitAfterReauth:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected automatic polling to resume after explicit ReauthorizePlugin (hits=%d)", afterUpdateHits.Load())
	}
}

// TestF7ConfigUpdateTamperCancelsArmedTimerAndBlocksRevertedBytesUntilReauthorized closes PR-3b F7:
//  1. Source has an armed scheduled timer.
//  2. UpdatePluginConfig discovers disk tampering BEFORE the armed timer fires -> enters reapproval_required
//     and immediately cancels the armed timer (UnscheduleInstance).
//  3. Disk bytes are reverted to the EXACT original bytes WITHOUT calling ReauthorizePlugin.
//  4. Subsequent UpdatePluginConfig (without ReauthorizePlugin), original timer deadline, SyncNow, and
//     TestPluginConnection MUST all execute 0 times until explicit ReauthorizePlugin is called.
func TestF7ConfigUpdateTamperCancelsArmedTimerAndBlocksRevertedBytesUntilReauthorized(t *testing.T) {
	ctx := context.Background()

	var totalHits atomic.Int32
	hitAfterReauth := make(chan struct{}, 1)
	var afterReauth atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		if afterReauth.Load() {
			select {
			case hitAfterReauth <- struct{}{}:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	pluginFile := filepath.Join(t.TempDir(), "f7-source.ts")
	origSrc := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.f7-source",
  "name": "F7 Source",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function testConnection() {
  const u = host.config.get("feed_url");
  const resp = host.http.request({ url: u, method: "GET" });
  return { ok: resp.ok, status: resp.status };
}
export async function sync() {
  const u = host.config.get("feed_url");
  host.http.request({ url: u, method: "GET" });
  return { committed: 0, next_delay_ms: 40 };
}
`)
	if err := os.WriteFile(pluginFile, origSrc, 0o600); err != nil {
		t.Fatalf("write plugin: %v", err)
	}

	st, err := store.Open(ctx, store.Options{DBPath: filepath.Join(t.TempDir(), "f7.sqlite")})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	// Use a 180ms poll delay so the initial armed timer is still pending when UpdatePluginConfig detects tampering.
	mgr := NewManager(ManagerOptions{
		Store:               st,
		EventBus:            bus,
		Secrets:             newMemSecretsStore(),
		DefaultPollInterval: 180 * time.Millisecond,
		MinPollDelay:        30 * time.Millisecond,
		MaxPollDelay:        5 * time.Second,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	inst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:   "src-f7",
		ArtifactPath: pluginFile,
		Config:       map[string]any{"feed_url": srv.URL + "/v1"},
	})

	// Tamper artifact BEFORE the initial 180ms timer fires, then trigger UpdatePluginConfig.
	tampered := append(append([]byte(nil), origSrc...), []byte("\n// tampered-before-timer\n")...)
	if err := os.WriteFile(pluginFile, tampered, 0o600); err != nil {
		t.Fatalf("tamper plugin: %v", err)
	}
	if _, err := mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config:     map[string]any{"feed_url": srv.URL + "/v2"},
	}); !errors.Is(err, plugins.ErrApprovalRequired) || !errors.Is(err, plugins.ErrArtifactHashMismatch) {
		t.Fatalf("expected ErrApprovalRequired+ErrArtifactHashMismatch from UpdatePluginConfig, got %v", err)
	}

	got, err := mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin: %v", err)
	}
	if got.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("expected status=reapproval_required after tamper detection, got %q", got.Status)
	}

	// Restore exact original bytes WITHOUT calling ReauthorizePlugin, then update config on same host.
	if err := os.WriteFile(pluginFile, origSrc, 0o600); err != nil {
		t.Fatalf("restore original bytes: %v", err)
	}
	updated, err := mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config:     map[string]any{"feed_url": srv.URL + "/v2"},
	})
	if err != nil {
		t.Fatalf("UpdatePluginConfig after restoring bytes: %v", err)
	}
	if updated.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("expected status to stay reapproval_required, got %q", updated.Status)
	}

	// Wait well past the original 180ms timer deadline: original timer MUST have 0 executions!
	time.Sleep(350 * time.Millisecond)
	if hits := totalHits.Load(); hits != 0 {
		t.Fatalf("F7 violation: original armed timer fired after reapproval_required (%d hits, want 0)", hits)
	}

	// Even direct SyncNow and TestPluginConnection MUST reject execution while status==reapproval_required
	// despite disk bytes matching the previously approved SHA-256!
	if _, err := mgr.SyncNow(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("F7 violation: SyncNow must fail with ErrApprovalRequired while reapproval_required, got %v", err)
	}
	if _, err := mgr.TestPluginConnection(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("F7 violation: TestPluginConnection must fail with ErrApprovalRequired while reapproval_required, got %v", err)
	}
	if hits := totalHits.Load(); hits != 0 {
		t.Fatalf("F7 violation: plugin executed despite reapproval_required (%d hits, want 0)", hits)
	}

	// Explicit PreviewArtifact + ReauthorizePlugin clears reapproval_required and resumes execution.
	afterReauth.Store(true)
	prev, err := mgr.PreviewArtifact(pluginFile, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	reauth, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
	})
	if err != nil {
		t.Fatalf("ReauthorizePlugin: %v", err)
	}
	if reauth.Status != domain.PluginStatusIdle {
		t.Fatalf("expected status=idle after ReauthorizePlugin, got %q", reauth.Status)
	}
	select {
	case <-hitAfterReauth:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected polling to resume after explicit ReauthorizePlugin")
	}
}

// TestR1PR4cReapprovalRequiredSurvivesDisableEnableAndRestartForSourceAndTarget verifies PR-4c R1:
// For BOTH Source and Target plugins:
// reapproval_required -> disable -> re-enable -> close & reopen DB -> persisted status MUST remain
// reapproval_required (with original redacted error summary), automatic/manual execution rejected with
// 0 HTTP hits even with reverted original bytes, until explicit ReauthorizePlugin restores execution.
func TestR1PR4cReapprovalRequiredSurvivesDisableEnableAndRestartForSourceAndTarget(t *testing.T) {
	ctx := context.Background()

	t.Run("source", func(t *testing.T) {
		var hits atomic.Int32
		hitCh := make(chan struct{}, 2)
		var allowHit atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if allowHit.Load() {
				select {
				case hitCh <- struct{}{}:
				default:
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		dir := t.TempDir()
		dbPath := filepath.Join(dir, "r1-source.sqlite")
		pluginFile := filepath.Join(dir, "r1-src.ts")
		origSrc := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r1-src",
  "name": "R1 Source",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function testConnection() {
  const resp = host.http.request({ url: host.config.get("feed_url"), method: "GET" });
  return { ok: resp.ok };
}
export async function sync() {
  host.http.request({ url: host.config.get("feed_url"), method: "GET" });
  return { committed: 0, next_delay_ms: 40 };
}
`)
		if err := os.WriteFile(pluginFile, origSrc, 0o600); err != nil {
			t.Fatalf("write src: %v", err)
		}

		sec := newMemSecretsStore()
		openEnv := func() (*store.SQLiteStore, *Manager, func()) {
			st, err := store.Open(ctx, store.Options{DBPath: dbPath})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			bus := service.NewResourceEventBus()
			detach := bus.AttachStore(st)
			mgr := NewManager(ManagerOptions{
				Store:               st,
				EventBus:            bus,
				Secrets:             sec,
				DefaultPollInterval: 50 * time.Millisecond,
				MinPollDelay:        30 * time.Millisecond,
				MaxPollDelay:        5 * time.Second,
			})
			if err := mgr.Start(ctx); err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			return st, mgr, func() {
				mgr.Close(ctx)
				detach()
				_ = st.Close()
			}
		}

		_, mgr1, close1 := openEnv()
		inst := mustPreviewAndInstall(t, mgr1, InstallPluginInput{
			InstanceID:   "r1-src-1",
			ArtifactPath: pluginFile,
			Config:       map[string]any{"feed_url": srv.URL + "/a"},
			Paused:       true,
		})

		// Tamper artifact and detect via UpdatePluginConfig -> enters reapproval_required.
		if err := os.WriteFile(pluginFile, append(append([]byte(nil), origSrc...), []byte("\n// tampered\n")...), 0o600); err != nil {
			t.Fatalf("tamper: %v", err)
		}
		if _, err := mgr1.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
			InstanceID: inst.InstanceID,
			Config:     map[string]any{"feed_url": srv.URL + "/a"},
		}); !errors.Is(err, plugins.ErrApprovalRequired) {
			t.Fatalf("expected ErrApprovalRequired, got %v", err)
		}
		afterTamper, err := mgr1.GetPlugin(ctx, inst.InstanceID)
		if err != nil || afterTamper.Status != domain.PluginStatusReapprovalRequired || afterTamper.LastErrorSummary == nil {
			t.Fatalf("expected reapproval_required + summary, got %+v (err=%v)", afterTamper, err)
		}
		origSummary := *afterTamper.LastErrorSummary

		// Restore exact original bytes WITHOUT ReauthorizePlugin.
		if err := os.WriteFile(pluginFile, origSrc, 0o600); err != nil {
			t.Fatalf("restore origSrc: %v", err)
		}

		// Disable -> re-enable -> unpause: status & summary MUST stay reapproval_required!
		dis, err := mgr1.SetPluginEnabled(ctx, inst.InstanceID, false)
		if err != nil {
			t.Fatalf("SetPluginEnabled(false): %v", err)
		}
		if dis.Enabled || dis.Status != domain.PluginStatusReapprovalRequired {
			t.Fatalf("R1 violation on disable: enabled=%v status=%q, want false/reapproval_required", dis.Enabled, dis.Status)
		}
		en, err := mgr1.SetPluginEnabled(ctx, inst.InstanceID, true)
		if err != nil {
			t.Fatalf("SetPluginEnabled(true): %v", err)
		}
		if !en.Enabled || en.Status != domain.PluginStatusReapprovalRequired {
			t.Fatalf("R1 violation on re-enable: enabled=%v status=%q, want true/reapproval_required", en.Enabled, en.Status)
		}
		unp, err := mgr1.SetPluginPaused(ctx, inst.InstanceID, false)
		if err != nil {
			t.Fatalf("SetPluginPaused(false): %v", err)
		}
		if unp.Paused || unp.Status != domain.PluginStatusReapprovalRequired {
			t.Fatalf("R1 violation on unpause: paused=%v status=%q, want false/reapproval_required", unp.Paused, unp.Status)
		}
		close1()

		// Reopen SQLite DB + Manager -> status MUST still be reapproval_required, 0 auto/manual HTTP hits!
		_, mgr2, close2 := openEnv()
		defer close2()

		reloaded, err := mgr2.GetPlugin(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin after reopen: %v", err)
		}
		if reloaded.Status != domain.PluginStatusReapprovalRequired || reloaded.LastErrorSummary == nil || *reloaded.LastErrorSummary != origSummary {
			t.Fatalf("R1 violation after DB reopen: status=%q summary=%v, want reapproval_required/%q", reloaded.Status, reloaded.LastErrorSummary, origSummary)
		}

		time.Sleep(220 * time.Millisecond)
		if _, err := mgr2.SyncNow(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrApprovalRequired) {
			t.Fatalf("R1 violation: SyncNow after disable/enable/reopen must fail with ErrApprovalRequired, got %v", err)
		}
		if _, err := mgr2.TestPluginConnection(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrApprovalRequired) {
			t.Fatalf("R1 violation: TestPluginConnection after disable/enable/reopen must fail with ErrApprovalRequired, got %v", err)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("R1 violation: source issued %d HTTP hits while reapproval_required, want 0", got)
		}

		// Explicit ReauthorizePlugin restores execution.
		allowHit.Store(true)
		prev, err := mgr2.PreviewArtifact(pluginFile, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}
		reauth, err := mgr2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
			InstanceID:             inst.InstanceID,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
		})
		if err != nil || reauth.Status != domain.PluginStatusIdle {
			t.Fatalf("ReauthorizePlugin: status=%q err=%v", reauth.Status, err)
		}
		select {
		case <-hitCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("expected source to resume polling after ReauthorizePlugin")
		}
	})

	t.Run("target", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		dir := t.TempDir()
		dbPath := filepath.Join(dir, "r1-target.sqlite")
		pluginFile := filepath.Join(dir, "r1-tgt.ts")
		origSrc := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r1-tgt",
  "name": "R1 Target",
  "version": "1.0.0",
  "role": "target",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["webhook_url"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function testConnection() {
  const resp = host.http.request({ url: host.config.get("webhook_url"), method: "GET" });
  return { ok: resp.ok };
}
export async function deliver(delivery, message) {
  const resp = host.http.request({ url: host.config.get("webhook_url"), method: "POST", body: JSON.stringify({ id: delivery.delivery_id }) });
  return { outcome: resp.ok ? "delivered" : "failed", receipt: { status: resp.status } };
}
`)
		if err := os.WriteFile(pluginFile, origSrc, 0o600); err != nil {
			t.Fatalf("write tgt: %v", err)
		}

		sec := newMemSecretsStore()
		openEnv := func() (*store.SQLiteStore, *Manager, func()) {
			st, err := store.Open(ctx, store.Options{DBPath: dbPath})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			bus := service.NewResourceEventBus()
			detach := bus.AttachStore(st)
			mgr := NewManager(ManagerOptions{
				Store:    st,
				EventBus: bus,
				Secrets:  sec,
			})
			if err := mgr.Start(ctx); err != nil {
				t.Fatalf("mgr.Start: %v", err)
			}
			return st, mgr, func() {
				mgr.Close(ctx)
				detach()
				_ = st.Close()
			}
		}

		st1, mgr1, close1 := openEnv()
		inst := mustPreviewAndInstall(t, mgr1, InstallPluginInput{
			InstanceID:        "r1-tgt-1",
			ArtifactPath:      pluginFile,
			Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
			TargetID:          "r1-target",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 2,
		})
		msgOut, err := st1.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "r1-m1", Kind: "article", Title: "R1 Msg", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}

		// Tamper artifact and detect via TestPluginConnection -> enters reapproval_required.
		if err := os.WriteFile(pluginFile, append(append([]byte(nil), origSrc...), []byte("\n// tampered\n")...), 0o600); err != nil {
			t.Fatalf("tamper: %v", err)
		}
		if _, err := mgr1.TestPluginConnection(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrApprovalRequired) {
			t.Fatalf("expected ErrApprovalRequired on tampered target, got %v", err)
		}
		// Restore exact original bytes WITHOUT ReauthorizePlugin.
		if err := os.WriteFile(pluginFile, origSrc, 0o600); err != nil {
			t.Fatalf("restore origSrc: %v", err)
		}

		// Disable -> re-enable -> status MUST remain reapproval_required!
		if dis, err := mgr1.SetPluginEnabled(ctx, inst.InstanceID, false); err != nil || dis.Status != domain.PluginStatusReapprovalRequired {
			t.Fatalf("R1 target disable: status=%q err=%v", dis.Status, err)
		}
		if en, err := mgr1.SetPluginEnabled(ctx, inst.InstanceID, true); err != nil || en.Status != domain.PluginStatusReapprovalRequired {
			t.Fatalf("R1 target re-enable: status=%q err=%v", en.Status, err)
		}
		close1()

		// Reopen SQLite DB + Manager -> enqueue delivery -> 0 HTTP hits, stays reapproval_required!
		st2, mgr2, close2 := openEnv()
		defer close2()

		reloaded, err := mgr2.GetPlugin(ctx, inst.InstanceID)
		if err != nil || reloaded.Status != domain.PluginStatusReapprovalRequired {
			t.Fatalf("R1 target after reopen: status=%q err=%v", reloaded.Status, err)
		}
		if _, err := mgr2.TestPluginConnection(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrApprovalRequired) {
			t.Fatalf("R1 target TestPluginConnection must fail with ErrApprovalRequired, got %v", err)
		}
		if _, err := st2.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "r1-target",
			RequestID: "req-r1-blocked",
		}); err != nil {
			t.Fatalf("DeliveryCreate(blocked): %v", err)
		}
		time.Sleep(220 * time.Millisecond)
		if got := hits.Load(); got != 0 {
			t.Fatalf("R1 violation: target delivered %d HTTP hits while reapproval_required, want 0", got)
		}

		// Explicit ReauthorizePlugin restores target execution!
		prev, err := mgr2.PreviewArtifact(pluginFile, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}
		if reauth, err := mgr2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
			InstanceID:             inst.InstanceID,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
		}); err != nil || reauth.Status != domain.PluginStatusIdle {
			t.Fatalf("ReauthorizePlugin: status=%q err=%v", reauth.Status, err)
		}
		del2, err := st2.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "r1-target",
			RequestID: "req-r1-after-reauth",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate(after-reauth): %v", err)
		}
		done := waitForDeliveryStatus(t, st2, del2.Delivery.ID, domain.DeliveryStatusDelivered)
		if done.Status != domain.DeliveryStatusDelivered || hits.Load() < 1 {
			t.Fatalf("expected delivery after ReauthorizePlugin, status=%q hits=%d", done.Status, hits.Load())
		}
	})
}

// TestN1UpdatePluginConfigEnforcesDerivedFingerprintBinding verifies N1:
// ApproveDerivedHosts=true requires ExpectedDerivedFingerprint to be non-empty and exactly
// match the canonical SHA-256 fingerprint computed inside the backend for (manifest, config).
// Empty, stale, or tampered fingerprints are strictly rejected with zero DB writes and leave
// the stored config and approval snapshot untouched.
func TestN1UpdatePluginConfigEnforcesDerivedFingerprintBinding(t *testing.T) {
	token := randomSecret(t)
	hmacSec := randomSecret(t)

	destA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"dest":"A"}`))
	}))
	defer destA.Close()
	destB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"dest":"B"}`))
	}))
	defer destB.Close()
	destC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"dest":"C"}`))
	}))
	defer destC.Close()

	h := newTestHarness(t, nil)
	ctx := context.Background()

	inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:        "tgt-n1",
		ArtifactPath:      canaryPath(t, "canary-target.ts"),
		Config:            map[string]any{"webhook_url": destA.URL + "/hook"},
		Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
		TargetID:          "target-n1",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 2,
	})
	origCfgJSON := string(inst.ConfigJSON)
	origApprovalJSON := string(inst.ApprovalRecordJSON)
	origTC, err := h.store.TargetConfigGet(ctx, "target-n1")
	if err != nil {
		t.Fatalf("TargetConfigGet: %v", err)
	}

	cfgB := map[string]any{"webhook_url": destB.URL + "/hook"}
	cfgC := map[string]any{"webhook_url": destC.URL + "/hook"}
	fpA := mustDerivedFingerprint(t, h.mgr, inst.InstanceID, map[string]any{"webhook_url": destA.URL + "/hook"})
	fpB := mustDerivedFingerprint(t, h.mgr, inst.InstanceID, cfgB)
	fpC := mustDerivedFingerprint(t, h.mgr, inst.InstanceID, cfgC)
	if fpA == fpB || fpB == fpC {
		t.Fatalf("expected distinct derived fingerprints: A=%s B=%s C=%s", fpA, fpB, fpC)
	}

	assertUntouched := func(step string) {
		t.Helper()
		reloaded, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("%s: GetPlugin: %v", step, err)
		}
		if string(reloaded.ConfigJSON) != origCfgJSON {
			t.Fatalf("%s: config_json mutated: got %s, want %s", step, string(reloaded.ConfigJSON), origCfgJSON)
		}
		if string(reloaded.ApprovalRecordJSON) != origApprovalJSON {
			t.Fatalf("%s: approval_record_json mutated", step)
		}
		tc, err := h.store.TargetConfigGet(ctx, "target-n1")
		if err != nil {
			t.Fatalf("%s: TargetConfigGet: %v", step, err)
		}
		if tc.ConfigRevision != origTC.ConfigRevision {
			t.Fatalf("%s: target config_revision mutated: got %d, want %d", step, tc.ConfigRevision, origTC.ConfigRevision)
		}
	}

	// 1. Empty ExpectedDerivedFingerprint with ApproveDerivedHosts=true MUST be rejected.
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:          inst.InstanceID,
		Config:              cfgB,
		ApproveDerivedHosts: true,
	}); !errors.Is(err, plugins.ErrApprovalRequired) || !errors.Is(err, plugins.ErrDerivedFingerprintMismatch) {
		t.Fatalf("expected ErrApprovalRequired+ErrDerivedFingerprintMismatch for empty fingerprint, got %v", err)
	}
	assertUntouched("empty_fingerprint")

	// 2. Stale fingerprint (from destA) when submitting destB MUST be rejected.
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     cfgB,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: fpA,
	}); !errors.Is(err, plugins.ErrApprovalRequired) || !errors.Is(err, plugins.ErrDerivedFingerprintMismatch) {
		t.Fatalf("expected ErrApprovalRequired+ErrDerivedFingerprintMismatch for stale fingerprint, got %v", err)
	}
	assertUntouched("stale_fingerprint")

	// 3. Mismatched/tampered fingerprint (destC fingerprint for destB config) MUST be rejected.
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     cfgB,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: fpC,
	}); !errors.Is(err, plugins.ErrApprovalRequired) || !errors.Is(err, plugins.ErrDerivedFingerprintMismatch) {
		t.Fatalf("expected ErrApprovalRequired+ErrDerivedFingerprintMismatch for mismatched fingerprint, got %v", err)
	}
	assertUntouched("tampered_fingerprint")

	// 4. Exact matching canonical fingerprint for destB MUST succeed and update both config & approval.
	updated, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     cfgB,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: fpB,
	})
	if err != nil {
		t.Fatalf("UpdatePluginConfig with exact ExpectedDerivedFingerprint: %v", err)
	}
	if !strings.Contains(string(updated.ConfigJSON), destB.URL) {
		t.Fatalf("expected updated config to contain %s, got %s", destB.URL, string(updated.ConfigJSON))
	}
	tcAfter, err := h.store.TargetConfigGet(ctx, "target-n1")
	if err != nil {
		t.Fatalf("TargetConfigGet after success: %v", err)
	}
	if tcAfter.ConfigRevision != origTC.ConfigRevision+1 {
		t.Fatalf("expected target config_revision=%d, got %d", origTC.ConfigRevision+1, tcAfter.ConfigRevision)
	}
}

// Keep secrets import used cleanly across all test fixtures.
var _ secrets.SecretsStore = (*failingSecretsStore)(nil)
