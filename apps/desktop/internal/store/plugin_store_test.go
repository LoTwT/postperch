package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func TestPluginInstanceCRUDAndCleanup(t *testing.T) {
	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{Clock: clk, IDGenerator: newSeqIDGen("pinst")})

	// Fresh desktop database starts with 0 plugin instances (§5.3).
	initial, err := st.PluginInstanceList(ctx, nil)
	if err != nil {
		t.Fatalf("PluginInstanceList: %v", err)
	}
	if len(initial) != 0 {
		t.Fatalf("expected 0 initial plugin instances, got %d", len(initial))
	}

	created, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-canary-1",
		PluginID:             "postperch.canary-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Canary Source",
		ArtifactPath:         "/tmp/canary-source.ts",
		ApprovedSHA256:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.canary-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{"plugin_id":"postperch.canary-source","artifact_hash":"aaa"}`),
		ConfigJSON:           json.RawMessage(`{"feed_url":"http://127.0.0.1:9999/feed"}`),
		Enabled:              true,
		Paused:               false,
	})
	if err != nil {
		t.Fatalf("PluginInstanceCreate: %v", err)
	}
	if created.Status != domain.PluginStatusIdle {
		t.Fatalf("status = %q, want idle", created.Status)
	}

	// Duplicate instance_id rejected.
	if _, err := st.PluginInstanceCreate(ctx, created); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict on duplicate instance_id, got %v", err)
	}

	// Update run state -> reapproval_required, then reapprove -> idle.
	errSummary := "artifact hash mismatch"
	runAt := domain.FormatUTC(clk.Now())
	recorded, err := st.PluginInstanceRecordRunState(
		ctx,
		created.InstanceID,
		domain.PluginStatusReapprovalRequired,
		&runAt,
		&errSummary,
		nil,
	)
	if err != nil {
		t.Fatalf("PluginInstanceRecordRunState: %v", err)
	}
	if recorded.Status != domain.PluginStatusReapprovalRequired || recorded.LastErrorSummary == nil || *recorded.LastErrorSummary != errSummary {
		t.Fatalf("unexpected recorded state: %+v", recorded)
	}

	clk.Advance(time.Minute)
	reapproved, err := st.PluginInstanceUpdateApproval(
		ctx,
		created.InstanceID,
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		json.RawMessage(`{"id":"postperch.canary-source","role":"source","version":"1.0.1"}`),
		json.RawMessage(`{"plugin_id":"postperch.canary-source","artifact_hash":"bbb"}`),
		json.RawMessage(`{"feed_url":"http://127.0.0.1:9999/feed-v2"}`),
	)
	if err != nil {
		t.Fatalf("PluginInstanceUpdateApproval: %v", err)
	}
	if reapproved.Status != domain.PluginStatusIdle || reapproved.LastErrorSummary != nil {
		t.Fatalf("expected idle & cleared error after reapproval, got %+v", reapproved)
	}

	// Seed KV and checkpoint, then delete instance and verify cascade cleanup.
	if err := st.PluginKVSet(ctx, created.InstanceID, "etag", `"v1"`); err != nil {
		t.Fatalf("PluginKVSet: %v", err)
	}
	if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:     created.InstanceID,
		CheckpointJSON: json.RawMessage(`{"cursor":"c1"}`),
		HasCheckpoint:  true,
	}); err != nil {
		t.Fatalf("CommitSourceBatch: %v", err)
	}

	if err := st.PluginInstanceDelete(ctx, created.InstanceID); err != nil {
		t.Fatalf("PluginInstanceDelete: %v", err)
	}
	if _, err := st.PluginInstanceGet(ctx, created.InstanceID); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("expected not_found after delete, got %v", err)
	}
	if _, found, err := st.PluginKVGet(ctx, created.InstanceID, "etag"); err != nil || found {
		t.Fatalf("expected KV cleaned up after instance delete, found=%v err=%v", found, err)
	}
	if _, found, err := st.SourceCheckpointGet(ctx, created.InstanceID); err != nil || found {
		t.Fatalf("expected checkpoint cleaned up after instance delete, found=%v err=%v", found, err)
	}
}

func TestPluginKVIsolationCapacityAndWriteGuard(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, Options{
		PluginKVLimits: PluginKVLimits{
			MaxKeyBytes:         16,
			MaxValueBytes:       32,
			MaxKeysPerInstance:  2,
			MaxBytesPerInstance: 40,
		},
	})

	// Instance isolation: A cannot read or overwrite B.
	if err := st.PluginKVSet(ctx, "inst-a", "etag", "val-a"); err != nil {
		t.Fatalf("set inst-a: %v", err)
	}
	if err := st.PluginKVSet(ctx, "inst-b", "etag", "val-b"); err != nil {
		t.Fatalf("set inst-b: %v", err)
	}
	gotA, okA, err := st.PluginKVGet(ctx, "inst-a", "etag")
	if err != nil || !okA || gotA != "val-a" {
		t.Fatalf("inst-a get = (%q, %v, %v), want (val-a, true, nil)", gotA, okA, err)
	}
	gotB, okB, err := st.PluginKVGet(ctx, "inst-b", "etag")
	if err != nil || !okB || gotB != "val-b" {
		t.Fatalf("inst-b get = (%q, %v, %v), want (val-b, true, nil)", gotB, okB, err)
	}

	// Single key / value size caps.
	if err := st.PluginKVSet(ctx, "inst-a", strings.Repeat("k", 17), "x"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected key size rejection, got %v", err)
	}
	if err := st.PluginKVSet(ctx, "inst-a", "k2", strings.Repeat("v", 33)); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected value size rejection, got %v", err)
	}

	// Per-instance key count cap (max 2 keys).
	if err := st.PluginKVSet(ctx, "inst-a", "k2", "v2"); err != nil {
		t.Fatalf("set second key: %v", err)
	}
	if err := st.PluginKVSet(ctx, "inst-a", "k3", "v3"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected max keys per instance rejection, got %v", err)
	}
	// Updating an existing key still works within byte cap, but exceeding total instance bytes fails.
	if err := st.PluginKVSet(ctx, "inst-a", "k2", strings.Repeat("x", 32)); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected max bytes per instance rejection, got %v", err)
	}

	// Write-point guard failure rejects write cleanly without mutating DB.
	sentinel := errors.New("run_expired")
	if err := st.PluginKVSetWithGuard(ctx, "inst-a", "etag", "stale", func(context.Context) error {
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatalf("expected guard error, got %v", err)
	}
	gotA, okA, err = st.PluginKVGet(ctx, "inst-a", "etag")
	if err != nil || !okA || gotA != "val-a" {
		t.Fatalf("inst-a value mutated after guard rejection: (%q, %v, %v)", gotA, okA, err)
	}
}

func TestCommitSourceBatchAtomicRollbackCASAndSourceIsolation(t *testing.T) {
	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{Clock: clk, IDGenerator: newSeqIDGen("msg")})

	var hookEvents []domain.DomainEvent
	unsub := st.RegisterCommitHook(func(events []domain.DomainEvent) {
		hookEvents = append(hookEvents, events...)
	})
	defer unsub()

	// 1. Mid-batch validation error rolls back EVERYTHING (0 messages, 0 events, 0 checkpoints, 0 KV).
	rev0 := int64(0)
	_, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:       "src-a",
		ExpectedRevision: &rev0,
		CheckpointJSON:   json.RawMessage(`{"cursor":"page-1"}`),
		HasCheckpoint:    true,
		CheckpointKVKey:  "last_checkpoint",
		Messages: []domain.MessageCreateInput{
			{
				SourceID:    "src-a",
				ExternalID:  "ext-1",
				Kind:        "article",
				Title:       "Valid first message",
				Content:     "Body 1",
				ContentType: domain.ContentTypePlain,
			},
			{
				SourceID:    "src-a",
				ExternalID:  "", // Invalid! Must roll back message #1 and checkpoint too.
				Kind:        "article",
				Title:       "Invalid second message",
				Content:     "Body 2",
				ContentType: domain.ContentTypePlain,
			},
		},
	})
	if err == nil {
		t.Fatalf("expected mid-batch validation error, got nil")
	}
	if count := mustCountRows(t, st.db, "messages"); count != 0 {
		t.Fatalf("expected 0 messages after batch rollback, got %d", count)
	}
	if count := mustCountRows(t, st.db, "events"); count != 0 {
		t.Fatalf("expected 0 events after batch rollback, got %d", count)
	}
	if _, found, err := st.SourceCheckpointGet(ctx, "src-a"); err != nil || found {
		t.Fatalf("expected 0 checkpoints after batch rollback, found=%v err=%v", found, err)
	}
	if _, found, err := st.PluginKVGet(ctx, "src-a", "last_checkpoint"); err != nil || found {
		t.Fatalf("expected 0 KV checkpoint after batch rollback, found=%v err=%v", found, err)
	}
	if len(hookEvents) != 0 {
		t.Fatalf("expected 0 commit hook broadcasts on rollback, got %d", len(hookEvents))
	}

	// 2. Successful replay + forged source_id is hard-bound to src-a.
	nullCP := json.RawMessage(`null`)
	out1, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:         "src-a",
		ExpectedRevision:   &rev0,
		ExpectedCheckpoint: &nullCP,
		CheckpointJSON:     json.RawMessage(`{"cursor":"page-1"}`),
		HasCheckpoint:      true,
		CheckpointKVKey:    "last_checkpoint",
		Messages: []domain.MessageCreateInput{
			{
				SourceID:    "victim-source-b", // Attempted forgery!
				ExternalID:  "ext-1",
				Kind:        "article",
				Title:       "Item 1",
				Content:     "Body 1",
				ContentType: domain.ContentTypePlain,
			},
			{
				SourceID:    "victim-source-b",
				ExternalID:  "ext-2",
				Kind:        "article",
				Title:       "Item 2",
				Content:     "Body 2",
				ContentType: domain.ContentTypeMarkdown,
			},
		},
	})
	if err != nil {
		t.Fatalf("CommitSourceBatch #1: %v", err)
	}
	if out1.InsertedCount != 2 || out1.DeduplicatedCount != 0 || out1.Revision != 1 {
		t.Fatalf("unexpected batch #1 result: %+v", out1)
	}
	for _, m := range out1.Messages {
		if m.SourceID != "src-a" {
			t.Fatalf("expected hard-bound source_id=src-a, got %q", m.SourceID)
		}
	}
	// Verify victim-source-b has 0 messages.
	victimID := "victim-source-b"
	victimList, err := st.MessageList(ctx, domain.MessageListInput{SourceID: &victimID})
	if err != nil {
		t.Fatalf("MessageList(victim): %v", err)
	}
	if len(victimList.Messages) != 0 {
		t.Fatalf("expected 0 messages for forged source_id, got %d", len(victimList.Messages))
	}
	// Verify watermarks & commit hook broadcast.
	evWM, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark(events): %v", err)
	}
	inboxWM, err := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark(inbox): %v", err)
	}
	if evWM != 2 || inboxWM != 2 {
		t.Fatalf("watermarks = (events=%d, inbox=%d), want (2, 2)", evWM, inboxWM)
	}
	if len(hookEvents) != 2 {
		t.Fatalf("expected 2 post-commit events broadcast, got %d", len(hookEvents))
	}
	kvCP, ok, err := st.PluginKVGet(ctx, "src-a", "last_checkpoint")
	if err != nil || !ok || kvCP != `{"cursor":"page-1"}` {
		t.Fatalf("plugin_kv checkpoint = (%q, %v, %v), want {\"cursor\":\"page-1\"}", kvCP, ok, err)
	}

	// 3. Stale expected_revision CAS fails with conflict and writes 0 messages.
	_, err = st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:       "src-a",
		ExpectedRevision: &rev0, // stale! actual is 1
		CheckpointJSON:   json.RawMessage(`{"cursor":"page-stale"}`),
		HasCheckpoint:    true,
		Messages: []domain.MessageCreateInput{
			{
				ExternalID:  "ext-stale",
				Kind:        "article",
				Title:       "Should not commit",
				Content:     "Body",
				ContentType: domain.ContentTypePlain,
			},
		},
	})
	if !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict on stale expected_revision, got %v", err)
	}
	if count := mustCountRows(t, st.db, "messages"); count != 2 {
		t.Fatalf("expected still 2 messages after stale revision conflict, got %d", count)
	}

	// 4. Stale expected_checkpoint CAS against KV fails with conflict and writes 0 messages.
	wrongCP := json.RawMessage(`{"cursor":"page-wrong"}`)
	_, err = st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:         "src-a",
		ExpectedCheckpoint: &wrongCP,
		CheckpointKVKey:    "last_checkpoint",
		CheckpointJSON:     json.RawMessage(`{"cursor":"page-2"}`),
		HasCheckpoint:      true,
		Messages: []domain.MessageCreateInput{
			{
				ExternalID:  "ext-wrong-cp",
				Kind:        "article",
				Title:       "Should not commit",
				Content:     "Body",
				ContentType: domain.ContentTypePlain,
			},
		},
	})
	if !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict on mismatched expected_checkpoint, got %v", err)
	}
	if count := mustCountRows(t, st.db, "messages"); count != 2 {
		t.Fatalf("expected still 2 messages after checkpoint CAS conflict, got %d", count)
	}

	// 5. Incremental replay with matching CAS deduplicates ext-2 and inserts ext-3.
	rev1 := int64(1)
	expectedCP1 := json.RawMessage(`{"cursor":"page-1"}`)
	out2, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:         "src-a",
		ExpectedRevision:   &rev1,
		ExpectedCheckpoint: &expectedCP1,
		CheckpointKVKey:    "last_checkpoint",
		CheckpointJSON:     json.RawMessage(`{"cursor":"page-2"}`),
		HasCheckpoint:      true,
		Messages: []domain.MessageCreateInput{
			{
				ExternalID:  "ext-2", // duplicate!
				Kind:        "article",
				Title:       "Item 2 duplicate",
				Content:     "Body 2 changed",
				ContentType: domain.ContentTypePlain,
			},
			{
				ExternalID:  "ext-3", // new!
				Kind:        "article",
				Title:       "Item 3",
				Content:     "Body 3",
				ContentType: domain.ContentTypePlain,
			},
		},
	})
	if err != nil {
		t.Fatalf("CommitSourceBatch #2: %v", err)
	}
	if out2.InsertedCount != 1 || out2.DeduplicatedCount != 1 || out2.Revision != 2 {
		t.Fatalf("unexpected batch #2 result: %+v", out2)
	}
	if count := mustCountRows(t, st.db, "messages"); count != 3 {
		t.Fatalf("expected 3 total messages, got %d", count)
	}
	if count := mustCountRows(t, st.db, "events"); count != 3 {
		t.Fatalf("expected 3 total events (dedup emits no event), got %d", count)
	}
}
