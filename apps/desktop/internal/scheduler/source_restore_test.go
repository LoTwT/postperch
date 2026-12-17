package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

type toggleFailSecretsStore struct {
	base       secrets.SecretsStore
	failSet    atomic.Bool
	failDelete atomic.Bool
	setCalls   atomic.Int32
}

func (s *toggleFailSecretsStore) Get(key string) ([]byte, error) { return s.base.Get(key) }
func (s *toggleFailSecretsStore) Set(key string, value []byte) error {
	s.setCalls.Add(1)
	if s.failSet.Load() {
		return errors.New("keychain locked")
	}
	return s.base.Set(key, value)
}
func (s *toggleFailSecretsStore) Delete(key string) error {
	if s.failDelete.Load() {
		return errors.New("keychain delete failed")
	}
	return s.base.Delete(key)
}
func (s *toggleFailSecretsStore) Mode() secrets.Mode { return s.base.Mode() }

func TestSourceLifecycleTombstoneAndConcurrentAtomicRestore(t *testing.T) {
	ctx := context.Background()
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"items": [{
				"external_id": "item-1",
				"kind": "article",
				"title": "Restored source item",
				"content": "Body",
				"content_type": "text/plain"
			}],
			"next_cursor": "c1",
			"next_delay_ms": 3600000
		}`))
	}))
	defer feedSrv.Close()

	h := newTestHarness(t, nil)
	sourcePath := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	preview, err := h.mgr.PreviewArtifact(sourcePath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(source): %v", err)
	}

	// 1. Install initial source instance inst-v1 -> creates active sources row (source_key == inst-v1).
	inst1, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-v1",
		DisplayName:            "Canary Original",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": feedSrv.URL + "/feed"},
		Enabled:                domain.Ptr(false),
	})
	if err != nil {
		t.Fatalf("InstallPlugin(inst-v1): %v", err)
	}
	src1, err := h.store.SourceGet(ctx, inst1.InstanceID)
	if err != nil || src1.Status != domain.SourceStatusActive || src1.BoundInstanceID == nil || *src1.BoundInstanceID != "inst-v1" {
		t.Fatalf("unexpected initial source: %+v (err=%v)", src1, err)
	}

	// Commit a batch under inst-v1 so entity + message + checkpoint exist.
	if _, err := h.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID:     "inst-v1",
		CheckpointJSON: []byte(`{"cursor":"old"}`),
		HasCheckpoint:  true,
		Messages: []domain.MessageCreateInput{{
			SourceID:    "forged",
			ExternalID:  "before-uninstall",
			Kind:        "article",
			Title:       "Before Uninstall",
			Content:     "Preserved across reinstall",
			ContentType: domain.ContentTypePlain,
		}},
	}); err != nil {
		t.Fatalf("CommitSourceBatch(inst-v1): %v", err)
	}

	// 2. Uninstall inst-v1 -> source becomes tombstoned (bound_instance_id=NULL), display_name/entities/messages preserved,
	//    checkpoint & KV cleaned, and CommitSourceBatch on inst-v1 is now rejected!
	if err := h.mgr.UninstallPlugin(ctx, "inst-v1"); err != nil {
		t.Fatalf("UninstallPlugin(inst-v1): %v", err)
	}
	tomb, err := h.store.SourceGet(ctx, "inst-v1")
	if err != nil || tomb.Status != domain.SourceStatusTombstoned || tomb.BoundInstanceID != nil || tomb.DisplayName != "Canary Original" {
		t.Fatalf("expected tombstoned source preserving display_name, got %+v (err=%v)", tomb, err)
	}
	if _, err := h.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID: "inst-v1",
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("CommitSourceBatch on uninstalled instance must fail conflict, got %v", err)
	}
	tombstones, err := h.store.ListTombstonedSources(ctx, preview.Manifest.ID)
	if err != nil || len(tombstones) != 1 || tombstones[0].SourceKey != "inst-v1" {
		t.Fatalf("ListTombstonedSources = (%+v, %v), want [inst-v1]", tombstones, err)
	}

	// 3. Target plugin with RestoreSourceKey must be rejected with invalid_argument.
	targetPath := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	tgtPreview, err := h.mgr.PreviewArtifact(targetPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(target): %v", err)
	}
	if _, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		ArtifactPath:           targetPath,
		ExpectedArtifactSHA256: tgtPreview.ArtifactSHA256,
		ExpectedManifestHash:   tgtPreview.ManifestHash,
		Config:                 map[string]any{"webhook_url": feedSrv.URL + "/hook"},
		RestoreSourceKey:       "inst-v1",
		Enabled:                domain.Ptr(false),
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("target install with RestoreSourceKey must fail invalid_argument, got %v", err)
	}

	// 4. Concurrent race: 4 concurrent installs competing to restore the EXACT SAME tombstone "inst-v1"
	//    -> strictly ONE succeeds, all losers get ErrCodeConflict and roll back cleanly!
	const racers = 4
	type raceResult struct {
		instID string
		inst   domain.PluginInstance
		err    error
	}
	start := make(chan struct{})
	resCh := make(chan raceResult, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("inst-restore-%d", idx)
			<-start
			inst, installErr := h.mgr.InstallPlugin(ctx, InstallPluginInput{
				InstanceID:             id,
				DisplayName:            fmt.Sprintf("Restored Winner %d", idx),
				ArtifactPath:           sourcePath,
				ExpectedArtifactSHA256: preview.ArtifactSHA256,
				ExpectedManifestHash:   preview.ManifestHash,
				Config:                 map[string]any{"feed_url": feedSrv.URL + "/feed"},
				RestoreSourceKey:       "inst-v1",
				Enabled:                domain.Ptr(false),
			})
			resCh <- raceResult{instID: id, inst: inst, err: installErr}
		}(i)
	}
	close(start)
	wg.Wait()
	close(resCh)

	var winners []raceResult
	var losers []raceResult
	for r := range resCh {
		if r.err == nil {
			winners = append(winners, r)
		} else {
			if !domain.IsErrorCode(r.err, domain.ErrCodeConflict) {
				t.Fatalf("concurrent restore loser %s returned non-conflict error: %v", r.instID, r.err)
			}
			losers = append(losers, r)
		}
	}
	if len(winners) != 1 || len(losers) != racers-1 {
		t.Fatalf("concurrent restore winners=%d losers=%d, want 1 winner and %d losers", len(winners), len(losers), racers-1)
	}

	winner := winners[0]
	// All losers must have rolled back their reserved plugin_instances rows cleanly.
	for _, loser := range losers {
		if _, err := h.store.PluginInstanceGet(ctx, loser.instID); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
			t.Fatalf("loser %s placeholder was not rolled back: err=%v", loser.instID, err)
		}
	}

	// Restored source must keep source_key="inst-v1" and bind bound_instance_id=winner.instID!
	restoredSrc, err := h.store.SourceGet(ctx, "inst-v1")
	if err != nil || restoredSrc.Status != domain.SourceStatusActive || restoredSrc.BoundInstanceID == nil || *restoredSrc.BoundInstanceID != winner.instID {
		t.Fatalf("restored source binding mismatch: %+v (err=%v)", restoredSrc, err)
	}

	// 5. CommitSourceBatch using the NEW winner.instID must write messages with source_id == "inst-v1" (the restored source_key),
	//    while checkpoint is isolated under the NEW winner.instID!
	batchOut, err := h.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID:     winner.instID,
		CheckpointJSON: []byte(`{"cursor":"new-instance-cp"}`),
		HasCheckpoint:  true,
		Messages: []domain.MessageCreateInput{{
			SourceID:    "ignored-forged",
			ExternalID:  "after-restore",
			Kind:        "article",
			Title:       "After Restore",
			Content:     "Bound to original source_key",
			ContentType: domain.ContentTypePlain,
		}},
	})
	if err != nil {
		t.Fatalf("CommitSourceBatch(winner): %v", err)
	}
	if len(batchOut.Messages) != 1 || batchOut.Messages[0].SourceID != "inst-v1" {
		t.Fatalf("CommitSourceBatch must bind source_id to restored source_key 'inst-v1', got %+v", batchOut.Messages)
	}
	if _, foundOldCP, _ := h.store.SourceCheckpointGet(ctx, "inst-v1"); foundOldCP {
		t.Fatalf("old instance_id checkpoint must remain deleted/isolated")
	}
	if newCP, foundNewCP, err := h.store.SourceCheckpointGet(ctx, winner.instID); err != nil || !foundNewCP || string(newCP.CheckpointJSON) != `{"cursor":"new-instance-cp"}` {
		t.Fatalf("new instance_id checkpoint mismatch: cp=%+v found=%v err=%v", newCP, foundNewCP, err)
	}

	// Verify both historical and post-restore entities share source_key="inst-v1".
	ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: domain.Ptr("inst-v1")})
	if err != nil || len(ents.Entities) != 2 {
		t.Fatalf("expected 2 entities under restored source_key 'inst-v1', got %d (err=%v)", len(ents.Entities), err)
	}
}

func newSecretTestManager(t *testing.T, sec secrets.SecretsStore) (*store.SQLiteStore, *Manager) {
	t.Helper()
	st, err := store.Open(context.Background(), store.Options{DBPath: filepath.Join(t.TempDir(), "desktop.sqlite")})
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
	if err := mgr.Start(context.Background()); err != nil {
		detach()
		_ = st.Close()
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() {
		mgr.Close(context.Background())
		detach()
		_ = st.Close()
	})
	return st, mgr
}

func writeTestSecretSourceArtifact(t *testing.T) string {
	t.Helper()
	sourcePath := filepath.Join(t.TempDir(), "secret-source.ts")
	sourceCode := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.test-secret-source",
  "name": "Secret Test Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "secret-source.ts",
  "entry_lang": "ts",
  "exports": ["sync"],
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_public_redirects": false,
      "allow_loopback_config": true
    },
    "secrets": ["feed_token"]
  },
  "config_schema": {
    "type": "object",
    "properties": { "feed_url": { "type": "string" } }
  },
  "limits": {
    "run_timeout_ms": 5000,
    "memory_limit_bytes": 16777216,
    "max_response_bytes": 1048576,
    "max_return_bytes": 1048576
  }
}
*/
export function sync() { return { items: [] }; }
`
	if err := os.WriteFile(sourcePath, []byte(sourceCode), 0o600); err != nil {
		t.Fatalf("write temp secret source: %v", err)
	}
	return sourcePath
}

func TestPhase1SecretFailureLeavesTombstoneUntouched(t *testing.T) {
	ctx := context.Background()
	failSec := &toggleFailSecretsStore{base: newMemSecretsStore()}
	st, mgr := newSecretTestManager(t, failSec)

	sourcePath := writeTestSecretSourceArtifact(t)
	preview, err := mgr.PreviewArtifact(sourcePath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "src-keep-tomb",
		DisplayName:            "Keep Tombstone",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Enabled:                domain.Ptr(false),
	}); err != nil {
		t.Fatalf("install initial: %v", err)
	}
	if err := mgr.UninstallPlugin(ctx, "src-keep-tomb"); err != nil {
		t.Fatalf("uninstall initial: %v", err)
	}

	// Inject secret storage failure so install aborts between Phase 1 and Phase 2.
	failSec.failSet.Store(true)
	_, err = mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "src-failed-restore",
		DisplayName:            "Should Rollback",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Secrets:                map[string]string{"feed_token": "tok-1"},
		RestoreSourceKey:       "src-keep-tomb",
		Enabled:                domain.Ptr(false),
	})
	if err == nil {
		t.Fatalf("expected secret failure during install, got nil")
	}

	// Tombstone MUST remain intact and untouched!
	tomb, err := st.SourceGet(ctx, "src-keep-tomb")
	if err != nil || tomb.Status != domain.SourceStatusTombstoned || tomb.BoundInstanceID != nil || tomb.DisplayName != "Keep Tombstone" {
		t.Fatalf("Phase 1 failure must leave tombstone untouched, got %+v (err=%v)", tomb, err)
	}
	if _, err := st.PluginInstanceGet(ctx, "src-failed-restore"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("failed reserved placeholder was not rolled back: %v", err)
	}
}

func TestR2RetiredInstanceIDCannotBeReusedAcrossUninstallAndRestore(t *testing.T) {
	ctx := context.Background()
	failSec := &toggleFailSecretsStore{base: newMemSecretsStore()}
	st, mgr := newSecretTestManager(t, failSec)

	sourcePath := writeTestSecretSourceArtifact(t)
	preview, err := mgr.PreviewArtifact(sourcePath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(source): %v", err)
	}

	// 1. Install inst-v1, uninstall it, then attempt to reuse inst-v1 both WITHOUT and WITH
	//    RestoreSourceKey="inst-v1" -> BOTH rejected in Phase 1 with ZERO secret writes.
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-v1",
		DisplayName:            "Original V1",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Secrets:                map[string]string{"feed_token": "tok-v1"},
		Enabled:                domain.Ptr(false),
	}); err != nil {
		t.Fatalf("install inst-v1: %v", err)
	}
	if err := mgr.UninstallPlugin(ctx, "inst-v1"); err != nil {
		t.Fatalf("uninstall inst-v1: %v", err)
	}

	failSec.setCalls.Store(0)
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-v1",
		DisplayName:            "Reuse Without Restore",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Secrets:                map[string]string{"feed_token": "tok-reuse-1"},
		Enabled:                domain.Ptr(false),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict when reusing uninstalled inst-v1 without restore, got %v", err)
	}
	if got := failSec.setCalls.Load(); got != 0 {
		t.Fatalf("Phase 1 rejection must not touch secret writes, got %d Set calls", got)
	}

	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-v1",
		DisplayName:            "Reuse With Restore",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Secrets:                map[string]string{"feed_token": "tok-reuse-2"},
		RestoreSourceKey:       "inst-v1",
		Enabled:                domain.Ptr(false),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict when reusing uninstalled inst-v1 with restore, got %v", err)
	}
	if got := failSec.setCalls.Load(); got != 0 {
		t.Fatalf("Phase 1 rejection with RestoreSourceKey must not touch secret writes, got %d Set calls", got)
	}

	// 2. Multi-step chain: inst-v1 -> restore as inst-v2 -> uninstall inst-v2
	//    -> attempting to reuse inst-v1 OR inst-v2 is rejected; fresh inst-v3 succeeds!
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-v2",
		DisplayName:            "Restored V2",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Secrets:                map[string]string{"feed_token": "tok-v2"},
		RestoreSourceKey:       "inst-v1",
		Enabled:                domain.Ptr(false),
	}); err != nil {
		t.Fatalf("restore as inst-v2: %v", err)
	}
	if err := mgr.UninstallPlugin(ctx, "inst-v2"); err != nil {
		t.Fatalf("uninstall inst-v2: %v", err)
	}

	failSec.setCalls.Store(0)
	for _, retiredID := range []string{"inst-v1", "inst-v2"} {
		if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             retiredID,
			DisplayName:            "Attempt Reuse " + retiredID,
			ArtifactPath:           sourcePath,
			ExpectedArtifactSHA256: preview.ArtifactSHA256,
			ExpectedManifestHash:   preview.ManifestHash,
			Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
			Secrets:                map[string]string{"feed_token": "tok-bad"},
			RestoreSourceKey:       "inst-v1",
			Enabled:                domain.Ptr(false),
		}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
			t.Fatalf("expected conflict reusing retired %q after chain uninstall, got %v", retiredID, err)
		}
	}
	if got := failSec.setCalls.Load(); got != 0 {
		t.Fatalf("retired ID rejections must not touch secret writes, got %d Set calls", got)
	}

	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-v3",
		DisplayName:            "Restored V3",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Secrets:                map[string]string{"feed_token": "tok-v3"},
		RestoreSourceKey:       "inst-v1",
		Enabled:                domain.Ptr(false),
	}); err != nil {
		t.Fatalf("restore with fresh inst-v3 failed: %v", err)
	}
	srcV3, err := st.SourceGet(ctx, "inst-v1")
	if err != nil || srcV3.Status != domain.SourceStatusActive || srcV3.BoundInstanceID == nil || *srcV3.BoundInstanceID != "inst-v3" {
		t.Fatalf("expected source inst-v1 bound to inst-v3, got %+v (err=%v)", srcV3, err)
	}

	// 3. Simulated DeleteSecret failure on uninstall: old secret lingers under inst-sec-v1,
	//    reusing inst-sec-v1 is STILL blocked, and restoring with inst-sec-v2 uses its own
	//    isolated secret namespace without ever reading the leftover old secret.
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-sec-v1",
		DisplayName:            "Secret Isolation V1",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Secrets:                map[string]string{"feed_token": "secret-from-v1"},
		Enabled:                domain.Ptr(false),
	}); err != nil {
		t.Fatalf("install inst-sec-v1: %v", err)
	}

	failSec.failDelete.Store(true)
	if err := mgr.UninstallPlugin(ctx, "inst-sec-v1"); err != nil {
		failSec.failDelete.Store(false)
		t.Fatalf("uninstall inst-sec-v1: %v", err)
	}
	failSec.failDelete.Store(false)

	// Verify old secret still lingers under inst-sec-v1 namespace because DeleteSecret failed.
	prov := NewSecretsStoreProvider(failSec)
	if leaked, err := prov.GetSecret(ctx, "inst-sec-v1", "feed_token"); err != nil || leaked != "secret-from-v1" {
		t.Fatalf("expected leftover secret under inst-sec-v1 after failed DeleteSecret, got (%q, %v)", leaked, err)
	}

	// Reusing inst-sec-v1 MUST still be rejected in Phase 1 (zero secret writes).
	failSec.setCalls.Store(0)
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-sec-v1",
		DisplayName:            "Reuse After Delete Fail",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		Secrets:                map[string]string{"feed_token": "should-never-write"},
		RestoreSourceKey:       "inst-sec-v1",
		Enabled:                domain.Ptr(false),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict reusing inst-sec-v1 after failed DeleteSecret, got %v", err)
	}
	if got := failSec.setCalls.Load(); got != 0 {
		t.Fatalf("expected zero secret writes on rejected inst-sec-v1 reuse, got %d", got)
	}

	// Restoring tombstone inst-sec-v1 with fresh inst-sec-v2 without setting feed_token
	// must NOT read inst-sec-v1's leftover secret!
	if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-sec-v2",
		DisplayName:            "Restored Isolated V2",
		ArtifactPath:           sourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:9/feed"},
		RestoreSourceKey:       "inst-sec-v1",
		Enabled:                domain.Ptr(false),
	}); err != nil {
		t.Fatalf("restore inst-sec-v1 with fresh inst-sec-v2 failed: %v", err)
	}
	if got, err := prov.GetSecret(ctx, "inst-sec-v2", "feed_token"); err == nil || got != "" {
		t.Fatalf("fresh inst-sec-v2 must not read leftover secret from inst-sec-v1 namespace, got (%q, %v)", got, err)
	}
}
