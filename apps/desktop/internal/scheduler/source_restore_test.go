package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

type toggleFailSecretsStore struct {
	base    secrets.SecretsStore
	failSet atomic.Bool
}

func (s *toggleFailSecretsStore) Get(key string) ([]byte, error) { return s.base.Get(key) }
func (s *toggleFailSecretsStore) Set(key string, value []byte) error {
	if s.failSet.Load() {
		return errors.New("keychain locked")
	}
	return s.base.Set(key, value)
}
func (s *toggleFailSecretsStore) Delete(key string) error { return s.base.Delete(key) }
func (s *toggleFailSecretsStore) Mode() secrets.Mode      { return s.base.Mode() }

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

func TestPhase1SecretFailureLeavesTombstoneUntouched(t *testing.T) {
	ctx := context.Background()
	failSec := &toggleFailSecretsStore{base: newMemSecretsStore()}
	h := newTestHarness(t, func(mo *ManagerOptions, _ *store.Options) {
		mo.Secrets = failSec
	})

	sourcePath := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	preview, err := h.mgr.PreviewArtifact(sourcePath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	if _, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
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
	if err := h.mgr.UninstallPlugin(ctx, "src-keep-tomb"); err != nil {
		t.Fatalf("uninstall initial: %v", err)
	}

	// Inject secret storage failure so install aborts between Phase 1 and Phase 2.
	failSec.failSet.Store(true)
	_, err = h.mgr.InstallPlugin(ctx, InstallPluginInput{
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
	tomb, err := h.store.SourceGet(ctx, "src-keep-tomb")
	if err != nil || tomb.Status != domain.SourceStatusTombstoned || tomb.BoundInstanceID != nil || tomb.DisplayName != "Keep Tombstone" {
		t.Fatalf("Phase 1 failure must leave tombstone untouched, got %+v (err=%v)", tomb, err)
	}
	if _, err := h.store.PluginInstanceGet(ctx, "src-failed-restore"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("failed reserved placeholder was not rolled back: %v", err)
	}
}
