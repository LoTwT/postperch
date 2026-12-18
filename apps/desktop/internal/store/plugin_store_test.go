package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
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
	recorded, matched, err := st.PluginInstanceRecordRunStateIfMatching(
		ctx,
		created.InstanceID,
		PluginApprovalExpectation{
			ArtifactPath:       created.ArtifactPath,
			ApprovedSHA256:     created.ApprovedSHA256,
			ApprovalRecordJSON: created.ApprovalRecordJSON,
		},
		domain.PluginStatusReapprovalRequired,
		&runAt,
		&errSummary,
		nil,
	)
	if err != nil || !matched {
		t.Fatalf("PluginInstanceRecordRunStateIfMatching: matched=%v err=%v", matched, err)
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
		"",
	)
	if err != nil {
		t.Fatalf("PluginInstanceUpdateApproval: %v", err)
	}
	if reapproved.Status != domain.PluginStatusIdle || reapproved.LastErrorSummary != nil || reapproved.ArtifactPath != created.ArtifactPath {
		t.Fatalf("expected idle, cleared error & preserved artifact_path after in-place reapproval, got %+v", reapproved)
	}
	if string(reapproved.ConfigJSON) != string(created.ConfigJSON) {
		t.Fatalf("expected config preserved on approval update, got %s vs %s", reapproved.ConfigJSON, created.ConfigJSON)
	}

	// Atomically switch artifact_path during upgrade approval while preserving enabled/paused state.
	clk.Advance(time.Minute)
	upgradedPath := "/tmp/catalog/postperch.canary-source/cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc/canary-source.ts"
	upgraded, err := st.PluginInstanceUpdateApproval(
		ctx,
		created.InstanceID,
		"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		json.RawMessage(`{"id":"postperch.canary-source","role":"source","version":"2.0.0"}`),
		json.RawMessage(`{"plugin_id":"postperch.canary-source","artifact_hash":"ccc"}`),
		upgradedPath,
	)
	if err != nil {
		t.Fatalf("PluginInstanceUpdateApproval upgrade path: %v", err)
	}
	if upgraded.ArtifactPath != upgradedPath || upgraded.ApprovedSHA256 != "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" {
		t.Fatalf("expected atomic artifact_path upgrade, got %+v", upgraded)
	}
	if string(upgraded.ConfigJSON) != string(reapproved.ConfigJSON) {
		t.Fatalf("expected config preserved on nil configJSON, got %s vs %s", upgraded.ConfigJSON, reapproved.ConfigJSON)
	}

	// R2: Conditional reapproval must reject stale pre-upgrade expectation and accept matching expectation.
	staleSummary := "stale v1 read failed"
	markedStale, err := st.PluginInstanceMarkReapprovalIfMatching(
		ctx,
		created.InstanceID,
		PluginApprovalExpectation{
			ArtifactPath:       reapproved.ArtifactPath,
			ApprovedSHA256:     reapproved.ApprovedSHA256,
			ApprovalRecordJSON: reapproved.ApprovalRecordJSON,
		},
		&runAt,
		&staleSummary,
	)
	if err != nil || markedStale {
		t.Fatalf("stale expectation must not mark upgraded instance reapproval_required: marked=%v err=%v", markedStale, err)
	}
	stillUpgraded, err := st.PluginInstanceGet(ctx, created.InstanceID)
	if err != nil || stillUpgraded.Status != domain.PluginStatusIdle || stillUpgraded.LastErrorSummary != nil {
		t.Fatalf("upgraded instance must remain idle after stale conditional mark, got %+v (err=%v)", stillUpgraded, err)
	}

	matchSummary := "real v2 hash mismatch"
	markedCurrent, err := st.PluginInstanceMarkReapprovalIfMatching(
		ctx,
		created.InstanceID,
		PluginApprovalExpectation{
			ArtifactPath:       upgraded.ArtifactPath,
			ApprovedSHA256:     upgraded.ApprovedSHA256,
			ApprovalRecordJSON: upgraded.ApprovalRecordJSON,
		},
		&runAt,
		&matchSummary,
	)
	if err != nil || !markedCurrent {
		t.Fatalf("matching expectation must mark instance reapproval_required: marked=%v err=%v", markedCurrent, err)
	}
	markedRow, err := st.PluginInstanceGet(ctx, created.InstanceID)
	if err != nil || markedRow.Status != domain.PluginStatusReapprovalRequired || markedRow.LastErrorSummary == nil || *markedRow.LastErrorSummary != matchSummary {
		t.Fatalf("expected reapproval_required after matching conditional mark, got %+v (err=%v)", markedRow, err)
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

	// Register active source plugin instance so src-a has a bound active sources row.
	if _, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-a",
		PluginID:             "postperch.test-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Test Source A",
		ArtifactPath:         "/tmp/test-source.ts",
		ApprovedSHA256:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.test-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{"artifact_hash":"aaa"}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate(src-a): %v", err)
	}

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

func TestR4BaselineDesktopV1UpgradesSmoothlyToV2PreservingAllData(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "baseline-desktop-v1.sqlite")

	// Construct an exact baseline Desktop v1 database (user_version=1, DesktopApplicationID,
	// all v1 tables WITHOUT plugin_instances) populated with messages, targets, deliveries,
	// events, resource_watermarks, source_checkpoints, and plugin_kv.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open raw baseline v1: %v", err)
	}
	seedSQL := desktopSchemaV1SQL + fmt.Sprintf(`
INSERT INTO messages (
  id, source_id, external_id, kind, title, content, content_type,
  received_at, read_status, triage_status, labels_json, triage_revision
) VALUES (
  'msg-v1-1', 'src-v1', 'ext-v1-1', 'article', 'Baseline V1 Message', 'Preserved body', 'text/plain',
  '2026-05-01T10:00:00.000Z', 'unread', 'untriaged', '["v1-tag"]', 2
);
INSERT INTO target_configs (
  instance_id, target_id, plugin_instance_id, destination_meta_json,
  idempotency, max_attempts, config_revision, deleted_at, updated_at
) VALUES (
  'tinst-v1-1', 'tgt-v1', 'pinst-v1', '{}',
  'delivery_id', 3, 1, NULL, '2026-05-01T10:00:00.000Z'
);
INSERT INTO deliveries (
  id, message_id, target_id, target_instance_id, config_revision,
  target_idempotency, request_id, status, attempt_count, max_attempts,
  send_attempted, created_at, updated_at
) VALUES (
  'del-v1-1', 'msg-v1-1', 'tgt-v1', 'tinst-v1-1', 1,
  'delivery_id', 'req-v1-1', 'pending', 0, 3,
  0, '2026-05-01T10:00:00.000Z', '2026-05-01T10:00:00.000Z'
);
INSERT INTO events (
  seq, type, recorded_at, entity_id, source_id, target_id, payload_json
) VALUES (
  7, 'message.received', '2026-05-01T10:00:00.000Z', 'msg-v1-1', 'src-v1', NULL, '{"message_id":"msg-v1-1"}'
);
INSERT INTO resource_watermarks (resource_key, latest_seq, updated_at) VALUES
  ('postperch://events', 7, '2026-05-01T10:00:00.000Z'),
  ('postperch://inbox', 7, '2026-05-01T10:00:00.000Z');
INSERT INTO source_checkpoints (instance_id, revision, checkpoint_json, updated_at) VALUES
  ('src-v1', 4, '{"cursor":"v1-cursor"}', '2026-05-01T10:00:00.000Z');
INSERT INTO plugin_kv (instance_id, key, value, updated_at) VALUES
  ('src-v1', 'etag', '"v1-etag"', '2026-05-01T10:00:00.000Z');
PRAGMA application_id = %d;
PRAGMA user_version = 1;
`, DesktopApplicationID)
	if _, err := rawDB.ExecContext(ctx, seedSQL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed baseline v1 DB: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw baseline v1 DB: %v", err)
	}

	// Open with current Desktop store: must smoothly upgrade v1 -> v2 in BEGIN IMMEDIATE.
	st, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open(baseline v1 DB) failed: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("st.Close: %v", closeErr)
		}
	}()

	var ver int
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil {
		t.Fatalf("read upgraded user_version: %v", err)
	}
	if ver != SupportedSchemaVersion {
		t.Fatalf("upgraded user_version = %d, want %d", ver, SupportedSchemaVersion)
	}

	// Verify all pre-existing v1 data survived intact.
	msgOut, err := st.MessageGet(ctx, "msg-v1-1")
	if err != nil {
		t.Fatalf("MessageGet(msg-v1-1): %v", err)
	}
	if msgOut.Message.Title != "Baseline V1 Message" || msgOut.Message.TriageRevision != 2 || len(msgOut.Deliveries) != 1 || msgOut.Deliveries[0].ID != "del-v1-1" {
		t.Fatalf("preserved message/delivery mismatch: %+v", msgOut)
	}
	cp, foundCP, err := st.SourceCheckpointGet(ctx, "src-v1")
	if err != nil || !foundCP || cp.Revision != 4 || string(cp.CheckpointJSON) != `{"cursor":"v1-cursor"}` {
		t.Fatalf("preserved checkpoint mismatch: cp=%+v found=%v err=%v", cp, foundCP, err)
	}
	kvVal, foundKV, err := st.PluginKVGet(ctx, "src-v1", "etag")
	if err != nil || !foundKV || kvVal != `"v1-etag"` {
		t.Fatalf("preserved plugin_kv mismatch: val=%q found=%v err=%v", kvVal, foundKV, err)
	}
	evWM, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil || evWM != 7 {
		t.Fatalf("preserved events watermark = (%d, %v), want (7, nil)", evWM, err)
	}
	inboxWM, err := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil || inboxWM != 7 {
		t.Fatalf("preserved inbox watermark = (%d, %v), want (7, nil)", inboxWM, err)
	}

	// Verify plugin_instances table is now active and writable.
	if _, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "post-upgrade-inst",
		PluginID:             "postperch.canary-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Upgraded Source",
		ArtifactPath:         "/tmp/canary-source.ts",
		ApprovedSHA256:       strings.Repeat("a", 64),
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.canary-source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{"plugin_id":"postperch.canary-source"}`),
		ConfigJSON:           json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate after v1->v2 upgrade: %v", err)
	}
}
