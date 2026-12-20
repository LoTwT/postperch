package scheduler

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

type memSecretsStore struct {
	mu   sync.RWMutex
	data map[string][]byte
}

func newMemSecretsStore() *memSecretsStore {
	return &memSecretsStore{data: make(map[string][]byte)}
}

func (m *memSecretsStore) Get(key string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.data[key]
	if !ok {
		return nil, secrets.ErrSecretNotFound
	}
	return append([]byte(nil), v...), nil
}

func (m *memSecretsStore) Set(key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = append([]byte(nil), value...)
	return nil
}

func (m *memSecretsStore) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

func (m *memSecretsStore) Mode() secrets.Mode { return secrets.ModeKeychain }

type testHarness struct {
	store   *store.SQLiteStore
	bus     *service.ResourceEventBus
	secrets *memSecretsStore
	mgr     *Manager
}

func newTestHarness(t *testing.T, customize func(*ManagerOptions, *store.Options)) *testHarness {
	t.Helper()
	stOpts := store.Options{
		DBPath:   filepath.Join(t.TempDir(), "desktop.sqlite"),
		LeaseTTL: 4 * time.Second,
	}
	mgrOpts := ManagerOptions{
		LeaseTTL:            4 * time.Second,
		DefaultPollInterval: 30 * time.Second,
		MinPollDelay:        10 * time.Millisecond,
		MaxPollDelay:        5 * time.Minute,
		InitialBackoff:      20 * time.Millisecond,
		MaxBackoff:          100 * time.Millisecond,
		ResumeJitterMax:     30 * time.Millisecond,
		TargetRetryDelay:    15 * time.Millisecond,
	}
	if customize != nil {
		customize(&mgrOpts, &stOpts)
	}

	st, err := store.Open(context.Background(), stOpts)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detachBus := bus.AttachStore(st)
	sec := newMemSecretsStore()

	mgrOpts.Store = st
	mgrOpts.EventBus = bus
	mgrOpts.Secrets = sec
	if mgrOpts.LeaseTTL == 0 {
		mgrOpts.LeaseTTL = stOpts.LeaseTTL
	}
	mgr := NewManager(mgrOpts)
	if err := mgr.Start(context.Background()); err != nil {
		detachBus()
		_ = st.Close()
		t.Fatalf("mgr.Start: %v", err)
	}

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mgr.Close(closeCtx)
		detachBus()
		bus.Wait()
		bus.Clear()
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})

	return &testHarness{
		store:   st,
		bus:     bus,
		secrets: sec,
		mgr:     mgr,
	}
}

func canaryPath(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", name))
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("canary fixture %q not found: %v", p, err)
	}
	return p
}

func mustPreviewAndInstall(t *testing.T, mgr *Manager, in InstallPluginInput) domain.PluginInstance {
	t.Helper()
	preview, err := mgr.PreviewArtifact(in.ArtifactPath, in.ManifestPath)
	if err != nil {
		t.Fatalf("PreviewArtifact(%q): %v", in.ArtifactPath, err)
	}
	if in.ExpectedArtifactSHA256 == "" {
		in.ExpectedArtifactSHA256 = preview.ArtifactSHA256
	}
	if in.ExpectedManifestHash == "" {
		in.ExpectedManifestHash = preview.ManifestHash
	}
	inst, err := mgr.InstallPlugin(context.Background(), in)
	if err != nil {
		t.Fatalf("InstallPlugin(%q): %v", in.InstanceID, err)
	}
	return inst
}

func derivedFingerprintForInstance(ctx context.Context, mgr *Manager, instanceID string, cfg map[string]any) (string, error) {
	inst, err := mgr.GetPlugin(ctx, instanceID)
	if err != nil {
		return "", err
	}
	var manifest plugins.Manifest
	if err := json.Unmarshal(inst.ApprovedManifestJSON, &manifest); err != nil {
		return "", err
	}
	return plugins.ComputeDerivedTargetsFingerprint(&manifest, cfg)
}

func mustDerivedFingerprint(t *testing.T, mgr *Manager, instanceID string, cfg map[string]any) string {
	t.Helper()
	fp, err := derivedFingerprintForInstance(context.Background(), mgr, instanceID, cfg)
	if err != nil {
		t.Fatalf("derivedFingerprintForInstance(%q): %v", instanceID, err)
	}
	return fp
}

func randomSecret(t *testing.T) string {
	t.Helper()
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return "sec_" + hex.EncodeToString(buf[:])
}

func waitForDeliveryStatus(
	t *testing.T,
	st *store.SQLiteStore,
	deliveryID string,
	want ...domain.DeliveryStatus,
) domain.Delivery {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		del, err := st.DeliveryGet(context.Background(), deliveryID)
		if err != nil {
			t.Fatalf("DeliveryGet(%q): %v", deliveryID, err)
		}
		for _, w := range want {
			if del.Status == w {
				return del
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	del, err := st.DeliveryGet(context.Background(), deliveryID)
	if err != nil {
		t.Fatalf("DeliveryGet(%q) final check: %v", deliveryID, err)
	}
	t.Fatalf("timed out waiting for delivery %q status in %v; last status=%q attempts=%d err=%s",
		deliveryID, want, del.Status, del.AttemptCount, string(del.ErrorJSON))
	return domain.Delivery{}
}

func TestDefaultEmptyPluginListAndZeroExecutionPreview(t *testing.T) {
	h := newTestHarness(t, nil)
	ctx := context.Background()

	// §5.3 hard rule: fresh app starts with ZERO installed plugins.
	list, err := h.mgr.ListPlugins(ctx, nil)
	if err != nil {
		t.Fatalf("ListPlugins: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("expected 0 default plugins on fresh install, got %d", len(list))
	}

	// PreviewArtifact must NOT execute JS/TS code (even invalid runtime code parses statically).
	tmpFile := filepath.Join(t.TempDir(), "static-only.ts")
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.static-preview",
  "name": "Static Preview",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": {
    "network": { "hosts": ["example.com"] }
  }
}
*/
throw new Error("MUST_NEVER_EXECUTE_DURING_PREVIEW");
export async function sync() { return {}; }
`
	if err := os.WriteFile(tmpFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write tmp plugin: %v", err)
	}
	preview, err := h.mgr.PreviewArtifact(tmpFile, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	if preview.Manifest.ID != "postperch.static-preview" {
		t.Fatalf("preview manifest id = %q, want postperch.static-preview", preview.Manifest.ID)
	}
	if preview.ArtifactSHA256 != plugins.ComputeArtifactHash([]byte(src)) {
		t.Fatalf("preview SHA-256 mismatch")
	}
}

func TestArtifactTamperGateRejectsAndReauthorizationRestores(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"external_id":"a1","title":"Hello","content":"World"}],"next_cursor":"c1"}`))
	}))
	defer srv.Close()

	// Copy canary-source.ts to a mutable temp path so we can simulate tampering on disk.
	rawCanary, err := os.ReadFile(canaryPath(t, "canary-source.ts"))
	if err != nil {
		t.Fatalf("read canary-source.ts: %v", err)
	}
	pluginFile := filepath.Join(t.TempDir(), "canary-source.ts")
	if err := os.WriteFile(pluginFile, rawCanary, 0o600); err != nil {
		t.Fatalf("write temp canary-source.ts: %v", err)
	}

	h := newTestHarness(t, nil)
	ctx := context.Background()

	inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:   "src-tamper",
		ArtifactPath: pluginFile,
		Config:       map[string]any{"feed_url": srv.URL + "/feed"},
	})

	// Initial sync succeeds.
	sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("initial SyncNow: %v", err)
	}
	if sum.Committed != 1 || hits.Load() != 1 {
		t.Fatalf("expected 1 committed & 1 hit, got committed=%d hits=%d", sum.Committed, hits.Load())
	}

	// Tamper with the artifact file on disk.
	tampered := append(append([]byte(nil), rawCanary...), []byte("\n// tampered-bytes\n")...)
	if err := os.WriteFile(pluginFile, tampered, 0o600); err != nil {
		t.Fatalf("tamper file: %v", err)
	}

	// Execution MUST be rejected with ErrArtifactHashMismatch & ErrApprovalRequired; 0 HTTP hits!
	_, err = h.mgr.SyncNow(ctx, inst.InstanceID)
	if !errors.Is(err, plugins.ErrArtifactHashMismatch) || !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("expected ErrArtifactHashMismatch + ErrApprovalRequired, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("tampered plugin must not execute HTTP requests; hits=%d", hits.Load())
	}

	// Persisted status must be reapproval_required.
	reloaded, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin: %v", err)
	}
	if reloaded.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("status = %q, want reapproval_required", reloaded.Status)
	}

	// testConnection must ALSO reject the tampered artifact.
	if _, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrArtifactHashMismatch) {
		t.Fatalf("expected TestPluginConnection to reject tampered artifact, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("tampered testConnection must not issue HTTP requests; hits=%d", hits.Load())
	}

	// Explicit ReauthorizePlugin (with previewed hashes per R7) restores execution.
	rePreview, err := h.mgr.PreviewArtifact(pluginFile, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(tampered): %v", err)
	}
	reapproved, err := h.mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		ExpectedArtifactSHA256: rePreview.ArtifactSHA256,
		ExpectedManifestHash:   rePreview.ManifestHash,
	})
	if err != nil {
		t.Fatalf("ReauthorizePlugin: %v", err)
	}
	if reapproved.Status != domain.PluginStatusIdle {
		t.Fatalf("expected idle after reauthorization, got %q", reapproved.Status)
	}
	if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
		t.Fatalf("SyncNow after reauthorization: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 hits after reauthorization, got %d", hits.Load())
	}
}

// TestCompanionManifestTamperWithoutArtifactChangeRequiresReapproval (P0-2):
// Dropping or editing a companion <stem>.manifest.json on disk without touching the .ts artifact
// (e.g. raising limits.run_timeout_ms or changing kind_labels/config_schema) MUST immediately fail
// runtime VerifyApproval with ErrApprovalRequired + ErrManifestHashMismatch, send 0 HTTP hits,
// mark the instance reapproval_required, and only recover after explicit ReauthorizePlugin.
func TestCompanionManifestTamperWithoutArtifactChangeRequiresReapproval(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"external_id":"cm-1","kind":"article","title":"Companion OK","content":"Body","content_type":"text/plain"}]}`))
	}))
	defer srv.Close()

	rawCanary, err := os.ReadFile(canaryPath(t, "canary-source.ts"))
	if err != nil {
		t.Fatalf("read canary-source.ts: %v", err)
	}
	dir := t.TempDir()
	pluginFile := filepath.Join(dir, "canary-source.ts")
	companionManifestFile := filepath.Join(dir, "canary-source.manifest.json")
	if err := os.WriteFile(pluginFile, rawCanary, 0o600); err != nil {
		t.Fatalf("write temp canary-source.ts: %v", err)
	}

	h := newTestHarness(t, nil)
	ctx := context.Background()

	inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:   "src-companion-tamper",
		ArtifactPath: pluginFile,
		Config:       map[string]any{"feed_url": srv.URL + "/feed"},
	})

	// Initial sync without companion manifest succeeds.
	if sum, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil || sum.Committed != 1 || hits.Load() != 1 {
		t.Fatalf("initial SyncNow failed: sum=%+v hits=%d err=%v", sum, hits.Load(), err)
	}

	// Parse approved manifest and drop a tampered companion <stem>.manifest.json WITHOUT touching .ts:
	// raise run_timeout_ms to host max and modify kind_labels while keeping permissions identical.
	var tamperedManifest plugins.Manifest
	if err := json.Unmarshal(inst.ApprovedManifestJSON, &tamperedManifest); err != nil {
		t.Fatalf("unmarshal ApprovedManifestJSON: %v", err)
	}
	tamperedManifest.Limits.RunTimeoutMS = int(plugins.MaxRunTimeout / time.Millisecond)
	tamperedManifest.KindLabels = map[string]string{"article": "Tampered Article Label"}
	tamperedRaw, err := json.MarshalIndent(tamperedManifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal tampered companion manifest: %v", err)
	}
	if err := os.WriteFile(companionManifestFile, tamperedRaw, 0o600); err != nil {
		t.Fatalf("write companion manifest: %v", err)
	}

	// SyncNow MUST reject with ErrApprovalRequired + ErrManifestHashMismatch and issue 0 HTTP requests.
	_, err = h.mgr.SyncNow(ctx, inst.InstanceID)
	if !errors.Is(err, plugins.ErrApprovalRequired) || !errors.Is(err, plugins.ErrManifestHashMismatch) {
		t.Fatalf("expected ErrApprovalRequired + ErrManifestHashMismatch on companion manifest tamper, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("tampered companion manifest must not execute HTTP requests; hits=%d", hits.Load())
	}

	reloaded, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin: %v", err)
	}
	if reloaded.Status != domain.PluginStatusReapprovalRequired {
		t.Fatalf("status = %q, want reapproval_required", reloaded.Status)
	}

	// TestPluginConnection MUST ALSO reject with ErrApprovalRequired + ErrManifestHashMismatch.
	if _, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrApprovalRequired) || !errors.Is(err, plugins.ErrManifestHashMismatch) {
		t.Fatalf("expected TestPluginConnection ErrApprovalRequired+ErrManifestHashMismatch, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("tampered testConnection must not issue HTTP requests; hits=%d", hits.Load())
	}

	// Explicit ReauthorizePlugin with newly previewed manifest hash restores normal operation.
	rePreview, err := h.mgr.PreviewArtifact(pluginFile, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(companion): %v", err)
	}
	reapproved, err := h.mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		ExpectedArtifactSHA256: rePreview.ArtifactSHA256,
		ExpectedManifestHash:   rePreview.ManifestHash,
	})
	if err != nil {
		t.Fatalf("ReauthorizePlugin: %v", err)
	}
	if reapproved.Status != domain.PluginStatusIdle {
		t.Fatalf("expected idle after reauthorization, got %q", reapproved.Status)
	}
	if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
		t.Fatalf("SyncNow after reauthorization: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 hits after reauthorization, got %d", hits.Load())
	}
}

func TestCommitBatchCASRollbackSourceIsolationAndReadOnlyTestConnection(t *testing.T) {
	pluginFile := filepath.Join(t.TempDir(), "cas-and-isolation.ts")
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.cas-test",
  "name": "CAS Test",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "ts",
  "permissions": { "network": {} }
}
*/
export async function testConnection() {
  const mode = host.config.get("test_mode");
  if (mode === "try_commit") {
    return (host as any).commitBatch([], null, 0);
  }
  if (mode === "try_kv") {
    host.kv.set("illegal", "1");
    return { ok: true };
  }
  return { ok: true, commit_typeof: typeof (host as any).commitBatch };
}

export async function sync(ctx: any) {
  const mode = host.config.get("mode");
  if (mode === "cas_mismatch") {
    return host.commitBatch(
      [{ external_id: "should-rollback", kind: "article", title: "No", content: "No" }],
      { cursor: "bad" },
      { expected_revision: 99, expected_checkpoint: { cursor: "wrong" }, checkpoint_kv_key: "last_checkpoint" }
    );
  }
  if (mode === "forge_source") {
    return host.commitBatch(
      [{ source_id: "victim-source", external_id: "f1", kind: "article", title: "Forged", content: "Body" }],
      { cursor: "c1" },
      { expected_revision: ctx.revision, expected_checkpoint: ctx.checkpoint, checkpoint_kv_key: "last_checkpoint" }
    );
  }
  return { committed: 0 };
}
`
	if err := os.WriteFile(pluginFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write plugin: %v", err)
	}

	h := newTestHarness(t, nil)
	ctx := context.Background()

	inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:   "src-honest",
		ArtifactPath: pluginFile,
		Config:       map[string]any{"mode": "cas_mismatch", "test_mode": "ok"},
	})
	// Pause background auto-polling so UpdatePluginConfig reschedules never race with manual SyncNow calls below.
	if _, err := h.mgr.SetPluginPaused(ctx, inst.InstanceID, true); err != nil {
		t.Fatalf("SetPluginPaused(src-honest): %v", err)
	}

	// 1. testConnection is strictly read-only: host.commitBatch is not exposed, host.kv.set is rejected.
	res, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("TestPluginConnection(ok): %v", err)
	}
	resMap, ok := res.(map[string]any)
	if !ok || resMap["commit_typeof"] != "undefined" {
		t.Fatalf("expected host.commitBatch undefined inside testConnection, got %v", res)
	}

	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config:     map[string]any{"mode": "cas_mismatch", "test_mode": "try_kv"},
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(try_kv): %v", err)
	}
	if _, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrUnsupportedRoleCapability) {
		t.Fatalf("expected ErrUnsupportedRoleCapability on host.kv.set in testConnection, got %v", err)
	}
	if _, found, err := h.store.PluginKVGet(ctx, inst.InstanceID, "illegal"); err != nil || found {
		t.Fatalf("testConnection must not persist KV entries: found=%v err=%v", found, err)
	}

	// 2. CAS mismatch rolls back entire batch (0 messages, 0 checkpoint).
	if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict on CAS mismatch, got %v", err)
	}
	allMsgs, err := h.store.MessageList(ctx, domain.MessageListInput{})
	if err != nil {
		t.Fatalf("MessageList: %v", err)
	}
	if len(allMsgs.Messages) != 0 {
		t.Fatalf("expected 0 messages after CAS mismatch rollback, got %d", len(allMsgs.Messages))
	}
	if _, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID); err != nil || found {
		t.Fatalf("expected 0 checkpoints after CAS mismatch rollback, found=%v err=%v", found, err)
	}

	// 3. Forged source_id is hard-bound to src-honest (victim-source gets 0 messages).
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config:     map[string]any{"mode": "forge_source"},
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(forge_source): %v", err)
	}
	sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow(forge_source): %v", err)
	}
	if sum.Committed != 1 || sum.Revision != 1 {
		t.Fatalf("unexpected sync summary: %+v", sum)
	}
	victim := "victim-source"
	victimMsgs, err := h.store.MessageList(ctx, domain.MessageListInput{SourceID: &victim})
	if err != nil {
		t.Fatalf("MessageList(victim): %v", err)
	}
	if len(victimMsgs.Messages) != 0 {
		t.Fatalf("victim-source must have 0 messages, got %d", len(victimMsgs.Messages))
	}
	honest := inst.InstanceID
	honestMsgs, err := h.store.MessageList(ctx, domain.MessageListInput{SourceID: &honest})
	if err != nil {
		t.Fatalf("MessageList(honest): %v", err)
	}
	if len(honestMsgs.Messages) != 1 || honestMsgs.Messages[0].SourceID != inst.InstanceID {
		t.Fatalf("expected message bound to %q, got %+v", inst.InstanceID, honestMsgs.Messages)
	}
}

func TestSourceSchedulerAntiOverlapBackoffDynamicDelayResumeAndF17RingBuffer(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var reqCount atomic.Int32
	var mode atomic.Value
	mode.Store("block")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		switch mode.Load().(string) {
		case "block":
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"external_id":"blk-1","title":"Blocked","content":"ok"}],"next_delay_ms":1,"next_cursor":"c1"}`))
		case "fail":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("upstream down"))
		case "rate_limit":
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"items":[{"external_id":"ok-%d","title":"Item %d","content":"body"}],"next_delay_ms":999999999,"next_cursor":"c%d"}`, n, n, n)
		}
	}))
	defer srv.Close()

	h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
		mOpts.DiagnosticCapacity = 4
		mOpts.MinPollDelay = 30 * time.Millisecond
		mOpts.MaxPollDelay = 5 * time.Second
		mOpts.InitialBackoff = 40 * time.Millisecond
		mOpts.MaxBackoff = 120 * time.Millisecond
		mOpts.ResumeJitterMax = 25 * time.Millisecond
		mOpts.DefaultPollInterval = 1 * time.Hour // keep automatic polling quiet until we test resume
	})
	ctx := context.Background()

	inst := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:   "src-sched",
		ArtifactPath: canaryPath(t, "canary-source.ts"),
		Config:       map[string]any{"feed_url": srv.URL + "/feed"},
	})

	// 1. Overlapping SyncNow must return ErrSyncInProgress (F18: buffered channel + timeout in main goroutine).
	type syncRes struct {
		sum SourceRunSummary
		err error
	}
	firstCh := make(chan syncRes, 1)
	go func() {
		s, e := h.mgr.SyncNow(ctx, inst.InstanceID)
		firstCh <- syncRes{sum: s, err: e}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first sync to reach HTTP server")
	}

	_, overlapErr := h.mgr.SyncNow(ctx, inst.InstanceID)
	if !errors.Is(overlapErr, ErrSyncInProgress) || !errors.Is(overlapErr, plugins.ErrConcurrentCall) {
		close(release)
		t.Fatalf("expected ErrSyncInProgress/ErrConcurrentCall, got %v", overlapErr)
	}

	close(release)
	select {
	case r := <-firstCh:
		if r.err != nil {
			t.Fatalf("first SyncNow failed: %v", r.err)
		}
		// next_delay_ms: 1 must be clamped up to MinPollDelay (30ms).
		if r.sum.NextDelay != 30*time.Millisecond {
			t.Fatalf("NextDelay = %v, want clamped MinPollDelay 30ms", r.sum.NextDelay)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first SyncNow")
	}

	// Pause auto-timer while testing deterministic backoff & clamping via manual SyncNow.
	if _, err := h.mgr.SetPluginPaused(ctx, inst.InstanceID, true); err != nil {
		t.Fatalf("SetPluginPaused(true): %v", err)
	}

	// 2. Exponential backoff on consecutive failures: 40ms -> 80ms -> 120ms (clamped at MaxBackoff).
	mode.Store("fail")
	sum1, err1 := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err1 == nil || sum1.NextDelay != 40*time.Millisecond || sum1.ConsecutiveErrors != 1 {
		t.Fatalf("fail #1: err=%v sum=%+v, want delay=40ms errs=1", err1, sum1)
	}
	sum2, err2 := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err2 == nil || sum2.NextDelay != 80*time.Millisecond || sum2.ConsecutiveErrors != 2 {
		t.Fatalf("fail #2: err=%v sum=%+v, want delay=80ms errs=2", err2, sum2)
	}
	sum3, err3 := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err3 == nil || sum3.NextDelay != 120*time.Millisecond || sum3.ConsecutiveErrors != 3 {
		t.Fatalf("fail #3: err=%v sum=%+v, want delay=120ms errs=3", err3, sum3)
	}

	// 3. 429 Retry-After adopts retry_after_ms (2s, within [30ms, 5s]) and resets error count.
	mode.Store("rate_limit")
	sumRL, errRL := h.mgr.SyncNow(ctx, inst.InstanceID)
	if errRL != nil || sumRL.NextDelay != 2*time.Second || sumRL.ConsecutiveErrors != 0 {
		t.Fatalf("rate_limit: err=%v sum=%+v, want delay=2s errs=0", errRL, sumRL)
	}

	// 4. Huge next_delay_ms is clamped down to MaxPollDelay (5s).
	mode.Store("ok")
	sumOK, errOK := h.mgr.SyncNow(ctx, inst.InstanceID)
	if errOK != nil || sumOK.NextDelay != 5*time.Second {
		t.Fatalf("ok clamp: err=%v sum=%+v, want delay=5s", errOK, sumOK)
	}

	// 5. F17: Diagnostic ring buffer stays strictly bounded at capacity=4 across >=6 runs.
	diags := h.mgr.GetDiagnostics(inst.InstanceID)
	if len(diags.Runs) != 4 {
		t.Fatalf("expected F17 runs ring buffer capped at 4, got %d", len(diags.Runs))
	}
	if len(diags.Logs) > 4 {
		t.Fatalf("expected F17 logs ring buffer <= 4, got %d", len(diags.Logs))
	}

	// 6. Power.OnResume triggers jittered wakeup for enabled unpaused Source instance.
	if _, err := h.mgr.SetPluginPaused(ctx, inst.InstanceID, false); err != nil {
		t.Fatalf("SetPluginPaused(false): %v", err)
	}
	beforeResume := reqCount.Load()
	h.mgr.OnResume()
	deadline := time.Now().Add(2 * time.Second)
	for reqCount.Load() == beforeResume && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if reqCount.Load() <= beforeResume {
		t.Fatalf("expected Power.OnResume to wake source sync within jitter window")
	}
}

func TestTargetRunnerFourStatesRedactionAndStructuredErrorPhases(t *testing.T) {
	webhookToken := randomSecret(t)
	hmacSecret := randomSecret(t)

	var (
		mu             sync.Mutex
		mode           = "ok"
		attemptsSeen   int
		lastAuth       string
		lastSig        string
		lastDeliveryID string
		lastRawBody    []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ready"}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		attemptsSeen++
		curMode := mode
		attempt := attemptsSeen
		lastAuth = r.Header.Get("Authorization")
		lastSig = r.Header.Get("X-PostPerch-Signature-256")
		lastDeliveryID = r.Header.Get("X-PostPerch-Delivery-Id")
		lastRawBody = append([]byte(nil), body...)
		mu.Unlock()

		switch curMode {
		case "ok_echo_secret":
			// Echo secret in response to prove full-exit redaction in persisted receipt_json (R2-b).
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"accepted":true,"echo":"leaked=%s"}`, webhookToken)
		case "fail_400":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `bad payload %s`, webhookToken)
		case "flaky_503_then_200":
			if attempt == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("try later"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"accepted":true,"attempt":2}`))
		case "redirect_302":
			w.Header().Set("Location", "http://127.0.0.1:1/forbidden")
			w.WriteHeader(http.StatusFound)
		case "too_large":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("Z", 2<<20))) // exceeds canary-target 1 MiB max_response_bytes
		case "always_503":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("down"))
		}
	}))
	defer srv.Close()

	h := newTestHarness(t, nil)
	ctx := context.Background()

	// Seed a source message.
	msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-1",
		ExternalID:  "m-1",
		Kind:        "article",
		Title:       "Alert",
		Content:     "Payload body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	// Install Canary Target with idempotency=delivery_id, max_attempts=3.
	instIDem := mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:        "tgt-idem",
		ArtifactPath:      canaryPath(t, "canary-target.ts"),
		Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
		Secrets:           map[string]string{"webhook_token": webhookToken, "hmac_secret": hmacSecret},
		TargetID:          "webhook-idem",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 3,
	})

	// Install second Canary Target with idempotency=unknown, max_attempts=1.
	mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		InstanceID:        "tgt-unk",
		ArtifactPath:      canaryPath(t, "canary-target.ts"),
		Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
		Secrets:           map[string]string{"webhook_token": webhookToken, "hmac_secret": hmacSecret},
		TargetID:          "webhook-unk",
		TargetIdempotency: domain.TargetIdempotencyUnknown,
		TargetMaxAttempts: 1,
	})

	// Verify deliver timeout strictly < lease_ttl * 0.5.
	if got := h.mgr.TargetRunner().DeliverTimeout(); got >= 2*time.Second {
		t.Fatalf("DeliverTimeout=%v must be strictly < lease_ttl*0.5 (2s)", got)
	}

	// Case 1: delivered + F19 snake_case delivery_id + HMAC + 5-tuple auth + R2-b receipt redaction.
	mu.Lock()
	mode = "ok_echo_secret"
	attemptsSeen = 0
	mu.Unlock()

	d1, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "webhook-idem",
		RequestID: "req-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #1: %v", err)
	}
	done1 := waitForDeliveryStatus(t, h.store, d1.Delivery.ID, domain.DeliveryStatusDelivered)

	mu.Lock()
	gotAuth, gotSig, gotDelID, gotBody := lastAuth, lastSig, lastDeliveryID, lastRawBody
	mu.Unlock()

	if gotAuth != "Bearer "+webhookToken {
		t.Fatalf("expected 5-tuple injected Bearer token, got %q", gotAuth)
	}
	if gotDelID != d1.Delivery.ID {
		t.Fatalf("X-PostPerch-Delivery-Id = %q, want %q", gotDelID, d1.Delivery.ID)
	}
	var parsedBody map[string]any
	if err := json.Unmarshal(gotBody, &parsedBody); err != nil {
		t.Fatalf("unmarshal webhook JSON: %v", err)
	}
	if parsedBody["delivery_id"] != d1.Delivery.ID {
		t.Fatalf("F19: expected snake_case delivery_id=%q, got %v", d1.Delivery.ID, parsedBody["delivery_id"])
	}
	if _, hasCamel := parsedBody["deliveryId"]; hasCamel {
		t.Fatalf("F19 violation: webhook payload must not contain camelCase deliveryId")
	}
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac.Write(gotBody)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig != wantSig {
		t.Fatalf("HMAC signature = %q, want %q", gotSig, wantSig)
	}
	if strings.Contains(string(done1.ReceiptJSON), webhookToken) {
		t.Fatalf("R2-b violation: secret leaked in persisted receipt_json: %s", string(done1.ReceiptJSON))
	}
	if !strings.Contains(string(done1.ReceiptJSON), plugins.RedactedPlaceholder) {
		t.Fatalf("expected [REDACTED] in persisted receipt_json, got: %s", string(done1.ReceiptJSON))
	}

	// Case 2: HTTP 400 -> failed.
	mu.Lock()
	mode = "fail_400"
	mu.Unlock()
	d2, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "webhook-idem",
		RequestID: "req-2",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #2: %v", err)
	}
	done2 := waitForDeliveryStatus(t, h.store, d2.Delivery.ID, domain.DeliveryStatusFailed)
	if strings.Contains(string(done2.ErrorJSON), webhookToken) {
		t.Fatalf("R2-b violation: secret leaked in persisted error_json: %s", string(done2.ErrorJSON))
	}

	// Case 3: Flaky 503 -> abandon -> pending -> retry -> delivered on attempt 2.
	mu.Lock()
	mode = "flaky_503_then_200"
	attemptsSeen = 0
	mu.Unlock()
	d3, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "webhook-idem",
		RequestID: "req-3",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #3: %v", err)
	}
	done3 := waitForDeliveryStatus(t, h.store, d3.Delivery.ID, domain.DeliveryStatusDelivered)
	if done3.AttemptCount != 2 {
		t.Fatalf("expected retry to succeed on attempt 2, got attempt_count=%d", done3.AttemptCount)
	}

	// Case 4: Post-send 302 redirect_blocked (may_have_sent=true per PR-C2) -> unknown (never failed!).
	mu.Lock()
	mode = "redirect_302"
	mu.Unlock()
	d4, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "webhook-idem",
		RequestID: "req-4",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #4: %v", err)
	}
	done4 := waitForDeliveryStatus(t, h.store, d4.Delivery.ID, domain.DeliveryStatusUnknown)
	if !strings.Contains(string(done4.ErrorJSON), "redirect_blocked") {
		t.Fatalf("expected redirect_blocked error phase, got %s", string(done4.ErrorJSON))
	}

	// Case 5: Post-send error (response_too_large) -> unknown (never failed!).
	mu.Lock()
	mode = "too_large"
	mu.Unlock()
	d5, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "webhook-idem",
		RequestID: "req-5",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #5: %v", err)
	}
	done5 := waitForDeliveryStatus(t, h.store, d5.Delivery.ID, domain.DeliveryStatusUnknown)
	if !strings.Contains(string(done5.ErrorJSON), "response_too_large") {
		t.Fatalf("expected response_too_large error phase, got %s", string(done5.ErrorJSON))
	}

	// Case 6: Non-idempotent target (idempotency=unknown) on 503 -> unknown immediately (1 attempt, never retries).
	mu.Lock()
	mode = "always_503"
	mu.Unlock()
	d6, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "webhook-unk",
		RequestID: "req-6",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #6: %v", err)
	}
	done6 := waitForDeliveryStatus(t, h.store, d6.Delivery.ID, domain.DeliveryStatusUnknown)
	if done6.AttemptCount != 1 {
		t.Fatalf("unknown-idempotency target must never retry; attempt_count=%d", done6.AttemptCount)
	}

	// Verify F17 diagnostics recorded and redacted for tgt-idem.
	diags := h.mgr.GetDiagnostics(instIDem.InstanceID)
	if len(diags.Runs) == 0 {
		t.Fatalf("expected run diagnostics for %q", instIDem.InstanceID)
	}
	for _, run := range diags.Runs {
		if strings.Contains(run.ErrorSummary, webhookToken) || strings.Contains(run.ErrorSummary, hmacSecret) {
			t.Fatalf("R2-b violation: secret leaked in RunRecord: %+v", run)
		}
	}
}

func TestTargetRunnerR5aR5bPreSendAndCrossRetryZeroMisdelivery(t *testing.T) {
	token := randomSecret(t)
	hmacSec := randomSecret(t)

	var destAHits atomic.Int32
	var destBHits atomic.Int32

	destA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destAHits.Add(1)
		// First attempt returns 503 so delivery_id target abandons back to pending with send_attempted=true!
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("dest-a temporary failure"))
	}))
	defer destA.Close()

	destB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destBHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"dest":"B"}`))
	}))
	defer destB.Close()

	// Subtest 1: Config changed BEFORE first send (!send_attempted) -> settles to failed, destBHits == 0.
	t.Run("pre_send_config_change_before_first_attempt_settles_failed", func(t *testing.T) {
		destBHits.Store(0)
		var mgrRef *Manager
		var switched atomic.Bool

		h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
			mOpts.beforeMarkSendAttempted = func(del domain.Delivery) {
				if switched.CompareAndSwap(false, true) {
					nextCfg := map[string]any{"webhook_url": destB.URL + "/hook"}
					fp, _ := derivedFingerprintForInstance(context.Background(), mgrRef, "tgt-pre-change", nextCfg)
					_, _ = mgrRef.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
						InstanceID:                 "tgt-pre-change",
						Config:                     nextCfg,
						ApproveDerivedHosts:        true,
						ExpectedDerivedFingerprint: fp,
					})
				}
			}
		})
		mgrRef = h.mgr
		ctx := context.Background()

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "e1", Kind: "article", Title: "T", Content: "C", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
			InstanceID:        "tgt-pre-change",
			ArtifactPath:      canaryPath(t, "canary-target.ts"),
			Config:            map[string]any{"webhook_url": destA.URL + "/hook"},
			Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
			TargetID:          "target-pre-change",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 3,
		})

		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "target-pre-change",
			RequestID: "req-pre-change",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		settled := waitForDeliveryStatus(t, h.store, delOut.Delivery.ID, domain.DeliveryStatusFailed)
		if settled.SendAttempted {
			t.Fatalf("expected send_attempted=false when config changed before first send")
		}
		if destBHits.Load() != 0 {
			t.Fatalf("R5-a violation: destBHits = %d, want 0", destBHits.Load())
		}
	})

	// Subtest 2: Cross-retry config change AFTER attempt #1 persisted send_attempted=true
	// -> before attempt #2 sends, target switches to Dest B -> MUST settle to UNKNOWN (not failed!), destBHits == 0!
	t.Run("cross_retry_config_change_after_send_attempted_settles_unknown_zero_destB", func(t *testing.T) {
		destAHits.Store(0)
		destBHits.Store(0)
		var mgrRef *Manager
		var switched atomic.Bool

		h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
			mOpts.TargetRetryDelay = 15 * time.Millisecond
			mOpts.beforeMarkSendAttempted = func(del domain.Delivery) {
				// Let attempt 1 hit Dest A (503 -> abandon -> pending with send_attempted=true).
				// Right before attempt 2's MarkDeliverySendAttempted, switch config to Dest B!
				if del.AttemptCount == 2 && switched.CompareAndSwap(false, true) {
					nextCfg := map[string]any{"webhook_url": destB.URL + "/hook"}
					fp, _ := derivedFingerprintForInstance(context.Background(), mgrRef, "tgt-cross-retry", nextCfg)
					_, _ = mgrRef.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
						InstanceID:                 "tgt-cross-retry",
						Config:                     nextCfg,
						ApproveDerivedHosts:        true,
						ExpectedDerivedFingerprint: fp,
					})
				}
			}
		})
		mgrRef = h.mgr
		ctx := context.Background()

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "e2", Kind: "article", Title: "T2", Content: "C2", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
			InstanceID:        "tgt-cross-retry",
			ArtifactPath:      canaryPath(t, "canary-target.ts"),
			Config:            map[string]any{"webhook_url": destA.URL + "/hook"},
			Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
			TargetID:          "target-cross-retry",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 3,
		})

		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "target-cross-retry",
			RequestID: "req-cross-retry",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}

		settled := waitForDeliveryStatus(t, h.store, delOut.Delivery.ID, domain.DeliveryStatusUnknown, domain.DeliveryStatusFailed)
		if settled.Status != domain.DeliveryStatusUnknown {
			t.Fatalf("R5-b violation: cross-retry config change with historical send_attempted=true must settle to unknown, got %q (err=%s)",
				settled.Status, string(settled.ErrorJSON))
		}
		if !settled.SendAttempted {
			t.Fatalf("expected historical send_attempted=true to remain monotonically true")
		}
		if destAHits.Load() != 1 {
			t.Fatalf("expected exactly 1 hit on Dest A, got %d", destAHits.Load())
		}
		if destBHits.Load() != 0 {
			t.Fatalf("R5-a/b violation: Dest B must receive 0 hits, got %d", destBHits.Load())
		}
	})

	// Subtest 3: Uninstall + recreate same target_id pointing to Dest B while old delivery is pending
	// with send_attempted=false -> old delivery settles to failed, destBHits == 0!
	t.Run("soft_delete_and_recreate_same_target_id_never_reroutes_to_destB", func(t *testing.T) {
		destBHits.Store(0)
		h := newTestHarness(t, nil)
		ctx := context.Background()

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "e3", Kind: "article", Title: "T3", Content: "C3", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}

		// Install paused so the delivery stays pending while we delete & recreate target_id.
		mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
			InstanceID:        "tgt-old",
			ArtifactPath:      canaryPath(t, "canary-target.ts"),
			Config:            map[string]any{"webhook_url": destA.URL + "/hook"},
			Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
			Paused:            true,
			TargetID:          "shared-target",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 3,
		})

		oldDel, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "shared-target",
			RequestID: "req-old-target",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}

		// Uninstall tgt-old (soft-deletes target_configs tombstone) and install tgt-new with SAME target_id pointing to Dest B!
		if err := h.mgr.UninstallPlugin(ctx, "tgt-old"); err != nil {
			t.Fatalf("UninstallPlugin(tgt-old): %v", err)
		}
		mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
			InstanceID:        "tgt-new",
			ArtifactPath:      canaryPath(t, "canary-target.ts"),
			Config:            map[string]any{"webhook_url": destB.URL + "/hook"},
			Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
			TargetID:          "shared-target",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 3,
		})

		settled := waitForDeliveryStatus(t, h.store, oldDel.Delivery.ID, domain.DeliveryStatusFailed, domain.DeliveryStatusDelivered)
		if settled.Status != domain.DeliveryStatusFailed {
			t.Fatalf("expected old delivery to settle to failed (not rerouted), got %q", settled.Status)
		}
		if destBHits.Load() != 0 {
			t.Fatalf("R5-a violation: old delivery rerouted to recreated Dest B (hits=%d)", destBHits.Load())
		}
	})
}

func TestTargetRunnerStartupExpiredLeaseRecoveryAndGracefulShutdown(t *testing.T) {
	token := randomSecret(t)
	hmacSec := randomSecret(t)

	// Subtest 1: Startup expired-lease recovery resumes delivery_id delivery to delivered.
	t.Run("startup_expired_lease_recovery", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"recovered":true}`))
		}))
		defer srv.Close()

		dbPath := filepath.Join(t.TempDir(), "recover.sqlite")
		sec := newMemSecretsStore()
		ctx := context.Background()

		// Phase 1: Install target plugin, create delivery, simulate crash leaving an expired claim.
		clk := time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)
		st1, err := store.Open(ctx, store.Options{
			DBPath:   dbPath,
			Clock:    fixedClock{t: clk},
			LeaseTTL: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("store.Open #1: %v", err)
		}
		bus1 := service.NewResourceEventBus()
		detach1 := bus1.AttachStore(st1)
		mgr1 := NewManager(ManagerOptions{
			Store:    st1,
			EventBus: bus1,
			Secrets:  sec,
			Clock:    fixedClock{t: clk},
			LeaseTTL: 5 * time.Second,
		})
		mustPreviewAndInstall(t, mgr1, InstallPluginInput{
			InstanceID:        "tgt-rec",
			ArtifactPath:      canaryPath(t, "canary-target.ts"),
			Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
			Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
			TargetID:          "target-rec",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 3,
		})
		msgOut, err := st1.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "rec-1", Kind: "article", Title: "Recover Me", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		delOut, err := st1.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "target-rec",
			RequestID: "req-rec-1",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		// Claim directly (simulating a worker that crashed before reporting).
		claimed, err := st1.DeliveryClaim(ctx, domain.DeliveryClaimInput{
			TargetID: "target-rec",
			LeaseTTL: 5 * time.Second,
		})
		if err != nil || claimed.Delivery == nil {
			t.Fatalf("DeliveryClaim: del=%v err=%v", claimed.Delivery, err)
		}
		detach1()
		mgr1.Close(ctx)
		if err := st1.Close(); err != nil {
			t.Fatalf("st1.Close: %v", err)
		}

		// Phase 2: Reopen 1 minute later (lease expired!) and start fresh Manager.
		st2, err := store.Open(ctx, store.Options{
			DBPath:   dbPath,
			Clock:    fixedClock{t: clk.Add(time.Minute)},
			LeaseTTL: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("store.Open #2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		bus2 := service.NewResourceEventBus()
		detach2 := bus2.AttachStore(st2)
		defer detach2()

		mgr2 := NewManager(ManagerOptions{
			Store:    st2,
			EventBus: bus2,
			Secrets:  sec,
			Clock:    fixedClock{t: clk.Add(time.Minute)},
			LeaseTTL: 5 * time.Second,
		})
		if err := mgr2.Start(ctx); err != nil {
			t.Fatalf("mgr2.Start: %v", err)
		}
		defer mgr2.Close(ctx)

		recovered := waitForDeliveryStatus(t, st2, delOut.Delivery.ID, domain.DeliveryStatusDelivered)
		if recovered.AttemptCount != 2 {
			t.Fatalf("expected recovered delivery to succeed on attempt 2, got %d", recovered.AttemptCount)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 webhook delivery after startup recovery, got %d", hits.Load())
		}
	})

	// Subtest 2: Graceful shutdown stops new claims immediately while waiting for in-flight deliver + report.
	t.Run("graceful_shutdown_waits_for_inflight_and_stops_new_claims", func(t *testing.T) {
		firstStarted := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		var totalHits atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalHits.Add(1)
			select {
			case firstStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseFirst:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"finished":true}`))
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		h := newTestHarness(t, nil)
		ctx := context.Background()

		mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
			InstanceID:        "tgt-graceful",
			ArtifactPath:      canaryPath(t, "canary-target.ts"),
			Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
			Secrets:           map[string]string{"webhook_token": token, "hmac_secret": hmacSec},
			TargetID:          "target-graceful",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 3,
		})

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "s1", ExternalID: "g-1", Kind: "article", Title: "Graceful", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}

		d1, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "target-graceful",
			RequestID: "req-g-1",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate #1: %v", err)
		}

		// Wait for delivery #1 to be actively in-flight inside deliver() before enqueuing #2.
		select {
		case <-firstStarted:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for delivery #1 to start")
		}

		d2, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "target-graceful",
			RequestID: "req-g-2",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate #2: %v", err)
		}

		// Begin graceful Close() in background; release delivery #1 shortly after.
		closeDone := make(chan struct{})
		go func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			h.mgr.Close(shutdownCtx)
			close(closeDone)
		}()

		time.Sleep(60 * time.Millisecond)
		close(releaseFirst)

		select {
		case <-closeDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for graceful Close()")
		}

		got1, err := h.store.DeliveryGet(ctx, d1.Delivery.ID)
		if err != nil {
			t.Fatalf("DeliveryGet #1: %v", err)
		}
		got2, err := h.store.DeliveryGet(ctx, d2.Delivery.ID)
		if err != nil {
			t.Fatalf("DeliveryGet #2: %v", err)
		}
		if got1.Status != domain.DeliveryStatusDelivered {
			t.Fatalf("in-flight delivery #1 must finish and commit delivered during graceful shutdown, got %q", got1.Status)
		}
		if got2.Status != domain.DeliveryStatusPending {
			t.Fatalf("queued delivery #2 must NOT be claimed after shutdown begins, got %q", got2.Status)
		}
		if totalHits.Load() != 1 {
			t.Fatalf("expected exactly 1 webhook hit during graceful shutdown, got %d", totalHits.Load())
		}
	})
}

type fixedClock struct {
	t time.Time
}

func (f fixedClock) Now() time.Time { return f.t }
