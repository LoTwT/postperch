package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func explainQueryPlanLines(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan EXPLAIN QUERY PLAN: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate EXPLAIN QUERY PLAN: %v", err)
	}
	return details
}

// TestAuditPR2_P1_8_FKIndexesCreatedAndUsedByDeleteMessage verifies P1-8:
//   - Both idx_entities_head_message_id and idx_pending_dispatches_message_id exist on fresh DBs
//     and are idempotently added when opening an older v5 DB that lacked them.
//   - Deleting from messages under foreign_keys=ON never triggers SCAN entities or SCAN pending_dispatches.
func TestAuditPR2_P1_8_FKIndexesCreatedAndUsedByDeleteMessage(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "p1_8_fk_indexes.db")

	st, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open fresh: %v", err)
	}

	assertIndexesAndPlan := func(label string, s *SQLiteStore) {
		t.Helper()
		for _, idx := range []string{"idx_entities_head_message_id", "idx_pending_dispatches_message_id"} {
			var name string
			if err := s.db.QueryRowContext(
				ctx,
				"SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?",
				idx,
			).Scan(&name); err != nil {
				t.Fatalf("%s: expected index %q to exist: %v", label, idx, err)
			}
		}

		plan := explainQueryPlanLines(t, s.db, "DELETE FROM messages WHERE id = ?", "msg-1")
		joined := strings.Join(plan, "\n")
		if strings.Contains(joined, "SCAN entities") {
			t.Fatalf("%s: DELETE FROM messages triggered full SCAN entities:\n%s", label, joined)
		}
		if strings.Contains(joined, "SCAN pending_dispatches") {
			t.Fatalf("%s: DELETE FROM messages triggered full SCAN pending_dispatches:\n%s", label, joined)
		}
		if !strings.Contains(joined, "idx_entities_head_message_id") {
			t.Fatalf("%s: expected plan to reference idx_entities_head_message_id:\n%s", label, joined)
		}
		if !strings.Contains(joined, "idx_pending_dispatches_message_id") {
			t.Fatalf("%s: expected plan to reference idx_pending_dispatches_message_id:\n%s", label, joined)
		}
	}

	assertIndexesAndPlan("fresh_v5", st)
	if err := st.Close(); err != nil {
		t.Fatalf("Close fresh: %v", err)
	}

	// Simulate an existing pre-PR2 Schema v5 database missing both FK indexes.
	dsn, err := buildSQLiteDSN(dbPath, defaultBusyTimeout)
	if err != nil {
		t.Fatalf("buildSQLiteDSN: %v", err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open raw: %v", err)
	}
	if _, err := raw.ExecContext(ctx, "DROP INDEX idx_entities_head_message_id; DROP INDEX idx_pending_dispatches_message_id;"); err != nil {
		_ = raw.Close()
		t.Fatalf("drop FK indexes: %v", err)
	}
	_ = raw.Close()

	reopened, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Reopen older v5 DB: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	assertIndexesAndPlan("reopened_legacy_v5", reopened)
}

// TestAuditPR2_P1_9_V4ToV5KeysetBatchedFTS5Backfill verifies P1-9:
// v4 -> v5 migration streams entities in 500-row keyset batches and indexes all rows across multiple batches.
func TestAuditPR2_P1_9_V4ToV5KeysetBatchedFTS5Backfill(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "p1_9_batched_backfill.db")
	createBaselineV4DB(t, dbPath)

	dsn, err := buildSQLiteDSN(dbPath, defaultBusyTimeout)
	if err != nil {
		t.Fatalf("buildSQLiteDSN: %v", err)
	}
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open v4: %v", err)
	}
	const extraEntities = 620
	now := "2026-01-10T10:05:00.000Z"
	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		_ = raw.Close()
		t.Fatalf("begin seed tx: %v", err)
	}
	for i := 1; i <= extraEntities; i++ {
		msgID := fmt.Sprintf("msg-batch-%04d", i)
		entID := fmt.Sprintf("ent-batch-%04d", i)
		title := fmt.Sprintf("BatchTitle%04d", i)
		content := fmt.Sprintf("BodyPayloadToken%04d", i)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO messages (
				id, entity_id, source_id, external_id, observation_seq, change,
				kind, title, content, content_type, received_at, read_status, triage_status, labels_json, triage_revision
			) VALUES (?, NULL, 'src-v4', ?, 1, 'created', 'note', ?, ?, 'text/plain', ?, 'unread', 'untriaged', '[]', 0)`,
			msgID, fmt.Sprintf("ext-batch-%04d", i), title, content, now,
		); err != nil {
			_ = tx.Rollback()
			_ = raw.Close()
			t.Fatalf("insert msg %d: %v", i, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO entities (
				id, source_key, entity_key, observed_state, observed_hash,
				observation_seq, head_message_id, original_url, last_activity_at,
				read_status, read_at, triage_status, triaged_by, triaged_at,
				last_human_status, human_dismiss_protected, triage_revision,
				labels_json, summary, created_at, updated_at
			) VALUES (?, 'src-v4', ?, 'open', 'h', 1, ?, NULL, ?, 'unread', NULL, 'untriaged', NULL, NULL, NULL, 0, 0, '["batch-lbl"]', ?, ?, ?)`,
			entID, fmt.Sprintf("batch:%04d", i), msgID, now, fmt.Sprintf("SummaryMark%04d", i), now, now,
		); err != nil {
			_ = tx.Rollback()
			_ = raw.Close()
			t.Fatalf("insert ent %d: %v", i, err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE messages SET entity_id = ? WHERE id = ?", entID, msgID); err != nil {
			_ = tx.Rollback()
			_ = raw.Close()
			t.Fatalf("link msg %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		_ = raw.Close()
		t.Fatalf("commit seed tx: %v", err)
	}
	_ = raw.Close()

	st, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open v4->v5 multi-batch: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.VerifyIntegrity(ctx); err != nil {
		t.Fatalf("VerifyIntegrity after multi-batch backfill: %v", err)
	}

	var docCount, ftsCount int
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM entity_search_docs").Scan(&docCount); err != nil {
		t.Fatalf("count docs: %v", err)
	}
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM entity_search_fts").Scan(&ftsCount); err != nil {
		t.Fatalf("count fts: %v", err)
	}
	wantTotal := extraEntities + 1 // +1 from createBaselineV4DB
	if docCount != wantTotal || ftsCount != wantTotal {
		t.Fatalf("backfill counts = (docs=%d, fts=%d), want %d", docCount, ftsCount, wantTotal)
	}

	// Verify searchable across batch 1, boundary (500/501), and batch 2 (620).
	for _, token := range []string{"BodyPayloadToken0001", "BodyPayloadToken0500", "BodyPayloadToken0501", "BodyPayloadToken0620"} {
		out, err := st.EntityList(ctx, domain.EntityListInput{Query: token})
		if err != nil || len(out.Entities) != 1 {
			t.Fatalf("EntityList(query=%q) = (%d, %v), want (1, nil)", token, len(out.Entities), err)
		}
	}
}

// TestAuditPR2_P1_10_FastReadOnlyOpenAndRangeExistsPlan verifies P1-10:
//   - Opening an already-v5 DB with indexes takes a read-only fast path (succeeds even while another
//     connection holds BEGIN IMMEDIATE) and defers full data integrity scans to VerifyIntegrity.
//   - Legacy GitHub msg: detection uses a covering index range scan instead of LIKE 'msg:%'.
func TestAuditPR2_P1_10_FastReadOnlyOpenAndRangeExistsPlan(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "p1_10_fast_open.db")

	seed, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open seed: %v", err)
	}
	if _, err := seed.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-p1-10",
		ExternalID:  "ext-1",
		Kind:        "note",
		Title:       "Hello",
		Content:     "World",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		_ = seed.Close()
		t.Fatalf("MessageCreate: %v", err)
	}

	// Verify EXPLAIN QUERY PLAN of the range EXISTS query uses the (source_key, entity_key) range index.
	plan := explainQueryPlanLines(t, seed.db, `
		SELECT s.source_key
		FROM sources s
		WHERE s.plugin_id = ?
		  AND EXISTS (
		    SELECT 1 FROM entities e
		    WHERE e.source_key = s.source_key
		      AND e.entity_key >= 'msg:'
		      AND e.entity_key < 'msg;'
		  )`, githubSourcePluginID)
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "entity_key>?") || !strings.Contains(joined, "entity_key<?") {
		t.Fatalf("expected EXISTS query to use entity_key range bounds, got:\n%s", joined)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("Close seed: %v", err)
	}

	// Hold an active BEGIN IMMEDIATE write lock on another connection with a very short busy_timeout
	// on the opener: if Open() tried to execute BEGIN IMMEDIATE, it would fail with SQLITE_BUSY!
	dsn, err := buildSQLiteDSN(dbPath, defaultBusyTimeout)
	if err != nil {
		t.Fatalf("buildSQLiteDSN: %v", err)
	}
	holder, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open holder: %v", err)
	}
	defer func() { _ = holder.Close() }()
	holderConn, err := holder.Conn(ctx)
	if err != nil {
		t.Fatalf("holder Conn: %v", err)
	}
	if _, err := holderConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		_ = holderConn.Close()
		t.Fatalf("holder BEGIN IMMEDIATE: %v", err)
	}
	defer func() {
		_, _ = holderConn.ExecContext(ctx, "ROLLBACK")
		_ = holderConn.Close()
	}()

	fastStore, err := Open(ctx, Options{
		DBPath:      dbPath,
		BusyTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open on clean v5 DB must take read-only fast path without BEGIN IMMEDIATE, got: %v", err)
	}
	defer func() { _ = fastStore.Close() }()
	if err := fastStore.VerifyIntegrity(ctx); err != nil {
		t.Fatalf("VerifyIntegrity on clean v5 DB: %v", err)
	}
}

// TestAuditPR2_P1_11_RejectNULByteInEntityListQuery verifies P1-11.
func TestAuditPR2_P1_11_RejectNULByteInEntityListQuery(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, Options{})

	_, err := st.EntityList(ctx, domain.EntityListInput{
		Query: "abc\x00def",
	})
	if !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("EntityList with NUL query err = %v, want invalid_argument", err)
	}
}

// TestAuditPR2_P1_12_ReservationHiddenRejectedAndReclaimed verifies P1-12.
func TestAuditPR2_P1_12_ReservationHiddenRejectedAndReclaimed(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, Options{})

	reserved, _, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "inst-crashed-reserve",
		PluginID:             "postperch.rss-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Crashed Install",
		ArtifactPath:         "/tmp/rss-source.ts",
		ApprovedSHA256:       strings.Repeat("a", 64),
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.rss-source","role":"source","version":"1.0.0"}`),
		ApprovalRecordJSON:   json.RawMessage(`{"plugin_id":"postperch.rss-source"}`),
		ConfigJSON:           json.RawMessage(`{}`),
	}, nil)
	if err != nil {
		t.Fatalf("PluginInstanceReserveInstall: %v", err)
	}

	// Must not appear in PluginInstanceList (both unfiltered and filtered by kind).
	listed, err := st.PluginInstanceList(ctx, nil)
	if err != nil {
		t.Fatalf("PluginInstanceList: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("expected 0 instances in PluginInstanceList for reserved placeholder, got %+v", listed)
	}
	srcKind := domain.PluginKindSource
	listedSrc, err := st.PluginInstanceList(ctx, &srcKind)
	if err != nil || len(listedSrc) != 0 {
		t.Fatalf("expected 0 source instances, got (%+v, %v)", listedSrc, err)
	}

	// SetEnabledPaused, UpdateApproval, and UpdateConfigAndTargets must all reject reserved placeholder.
	en := true
	if _, err := st.PluginInstanceSetEnabledPaused(ctx, reserved.InstanceID, &en, nil); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("PluginInstanceSetEnabledPaused on reserved err = %v, want conflict", err)
	}
	if _, err := st.PluginInstanceUpdateApproval(
		ctx,
		reserved.InstanceID,
		strings.Repeat("b", 64),
		json.RawMessage(`{"id":"postperch.rss-source","role":"source","version":"1.0.0"}`),
		json.RawMessage(`{"plugin_id":"postperch.rss-source"}`),
		"",
	); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("PluginInstanceUpdateApproval on reserved err = %v, want conflict", err)
	}
	if _, _, err := st.PluginInstanceUpdateConfigAndTargets(ctx, PluginInstanceConfigUpdateInput{
		InstanceID:           reserved.InstanceID,
		ApprovedSHA256:       strings.Repeat("a", 64),
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.rss-source","role":"source","version":"1.0.0"}`),
		ApprovalRecordJSON:   json.RawMessage(`{"plugin_id":"postperch.rss-source"}`),
		ConfigJSON:           json.RawMessage(`{}`),
	}); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("PluginInstanceUpdateConfigAndTargets on reserved err = %v, want conflict", err)
	}

	// Startup orphan reclamation removes the placeholder and preserves used_instance_ids.
	cleaned, err := st.PluginInstanceCleanupOrphanReservations(ctx)
	if err != nil || cleaned != 1 {
		t.Fatalf("PluginInstanceCleanupOrphanReservations = (%d, %v), want (1, nil)", cleaned, err)
	}
	if _, err := st.PluginInstanceGet(ctx, reserved.InstanceID); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("expected reserved instance deleted after cleanup, got err=%v", err)
	}
	var usedCount int
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM used_instance_ids WHERE instance_id = ?", reserved.InstanceID).Scan(&usedCount); err != nil || usedCount != 1 {
		t.Fatalf("expected used_instance_ids to preserve crashed ID, count=%d err=%v", usedCount, err)
	}
}

// TestAuditPR2_P1_13_LegacyGitHubGuardCarryForwardAndCleanup verifies P1-13 (PR-B2 follow-up):
//   - Explicitly re-saving the identical legacy v1 checkpoint carries forward legacy_github_obs_guard.
//   - Saving a non-legacy v2 checkpoint idempotently deletes legacy_github_obs_guard even if prior CP wasn't v1.
//   - PluginInstanceDelete removes legacy_github_obs_guard:<source_key> in the same transaction.
func TestAuditPR2_P1_13_LegacyGitHubGuardCarryForwardAndCleanup(t *testing.T) {
	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC))
	dbPath := filepath.Join(t.TempDir(), "p1_13_github_guard.db")

	st, err := Open(ctx, Options{DBPath: dbPath, Clock: clk})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Install & activate a github-source instance.
	_, resTok, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "gh-p1-13",
		PluginID:             githubSourcePluginID,
		Kind:                 domain.PluginKindSource,
		DisplayName:          "GitHub P1-13",
		ArtifactPath:         "/tmp/github-source.ts",
		ApprovedSHA256:       strings.Repeat("1", 64),
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.github-source","role":"source","version":"1.2.0"}`),
		ApprovalRecordJSON:   json.RawMessage(`{"plugin_id":"postperch.github-source"}`),
		ConfigJSON:           json.RawMessage(`{}`),
	}, nil)
	if err != nil {
		t.Fatalf("ReserveInstall: %v", err)
	}
	if _, _, err := st.PluginInstanceActivateWithSourceAndTarget(ctx, "gh-p1-13", resTok, true, false, "", nil); err != nil {
		t.Fatalf("Activate: %v", err)
	}

	legacyCP := json.RawMessage(`{"schema_version":1,"items":{"101:issue:5":{"state":"closed","hash":"old-h","ts":1700000000}}}`)
	// Seed initial entity + legacy v1 checkpoint (rev 1).
	rev0 := int64(0)
	out1, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:       "gh-p1-13",
		ExpectedRevision: &rev0,
		HasCheckpoint:    true,
		CheckpointJSON:   legacyCP,
		Items: []domain.SourceBatchItem{
			{
				EntityEntry: &domain.EntityBatchEntry{
					EntityKey:     "github:101:issue:5",
					ObservedState: "open",
					ObservedHash:  "new-reopen-h",
					Emit: &domain.EntityObserveEmit{
						ExternalID:  "github:101:issue:5:obs1",
						Change:      domain.ObservationChangeCreated,
						Kind:        "github.issue",
						Title:       "Issue #5",
						Content:     "Reopened",
						ContentType: domain.ContentTypePlain,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("CommitSourceBatch #1: %v", err)
	}

	// Explicitly re-save the IDENTICAL v1 checkpoint (HasCheckpoint=true, same JSON) without touching issue #5.
	rev1 := out1.Revision
	out2, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:       "gh-p1-13",
		ExpectedRevision: &rev1,
		HasCheckpoint:    true,
		CheckpointJSON:   legacyCP,
		Items:            nil,
	})
	if err != nil {
		t.Fatalf("CommitSourceBatch #2 (same v1 cp): %v", err)
	}
	if out2.Revision != rev1+1 {
		t.Fatalf("expected revision %d, got %d", rev1+1, out2.Revision)
	}

	// Reopen DB: consolidation must NOT regress issue #5 from "open" back to stale v1 "closed"!
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(ctx, Options{DBPath: dbPath, Clock: clk})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	listOut, err := reopened.EntityList(ctx, domain.EntityListInput{SourceKey: domain.Ptr("gh-p1-13")})
	if err != nil || len(listOut.Entities) != 1 {
		t.Fatalf("EntityList = (%+v, %v)", listOut, err)
	}
	if listOut.Entities[0].ObservedState != "open" {
		t.Fatalf("P1-13 regression: identical v1 checkpoint re-save failed to carry forward guard; observed_state=%q want open", listOut.Entities[0].ObservedState)
	}

	// Verify guard exists in app_settings, then verify PluginInstanceDelete removes it in the same tx.
	var guardVal string
	guardKey := legacyGitHubObsGuardKey("gh-p1-13")
	if err := reopened.db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key = ?", guardKey).Scan(&guardVal); err != nil {
		t.Fatalf("expected guard key %q to exist before delete: %v", guardKey, err)
	}
	if err := reopened.PluginInstanceDelete(ctx, "gh-p1-13"); err != nil {
		t.Fatalf("PluginInstanceDelete: %v", err)
	}
	if err := reopened.db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key = ?", guardKey).Scan(&guardVal); err != sql.ErrNoRows {
		t.Fatalf("expected guard key %q deleted on uninstall, got err=%v val=%q", guardKey, err, guardVal)
	}

	// Also verify saving a v2 checkpoint idempotently deletes a stale guard even when currentCP is empty.
	_, resTok2, err := reopened.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "gh-p1-13-v2",
		PluginID:             githubSourcePluginID,
		Kind:                 domain.PluginKindSource,
		DisplayName:          "GitHub V2",
		ArtifactPath:         "/tmp/github-source.ts",
		ApprovedSHA256:       strings.Repeat("2", 64),
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.github-source","role":"source","version":"1.2.0"}`),
		ApprovalRecordJSON:   json.RawMessage(`{"plugin_id":"postperch.github-source"}`),
		ConfigJSON:           json.RawMessage(`{}`),
	}, nil)
	if err != nil {
		t.Fatalf("ReserveInstall v2: %v", err)
	}
	if _, _, err := reopened.PluginInstanceActivateWithSourceAndTarget(ctx, "gh-p1-13-v2", resTok2, true, false, "", nil); err != nil {
		t.Fatalf("Activate v2: %v", err)
	}
	guardKey2 := legacyGitHubObsGuardKey("gh-p1-13-v2")
	if _, err := reopened.db.ExecContext(ctx, "INSERT INTO app_settings (key, value, updated_at) VALUES (?, '{}', ?)", guardKey2, domain.FormatUTC(clk.Now())); err != nil {
		t.Fatalf("seed stale guard: %v", err)
	}
	r0 := int64(0)
	if _, err := reopened.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:       "gh-p1-13-v2",
		ExpectedRevision: &r0,
		HasCheckpoint:    true,
		CheckpointJSON:   json.RawMessage(`{"schema_version":2,"repos":{}}`),
	}); err != nil {
		t.Fatalf("CommitSourceBatch v2: %v", err)
	}
	if err := reopened.db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key = ?", guardKey2).Scan(&guardVal); err != sql.ErrNoRows {
		t.Fatalf("expected stale guard %q cleaned when persisting v2 checkpoint, got err=%v", guardKey2, err)
	}
}

// TestAuditPR2_P2_6_To_P2_9_RetentionDeliveriesAndSettlement verifies P2-6, P2-7, P2-8, P2-9.
func TestAuditPR2_P2_6_To_P2_9_RetentionDeliveriesAndSettlement(t *testing.T) {
	ctx := context.Background()

	// P2-6: Invalid cutoffISO rejected with InvalidArgument.
	t.Run("P2_6_invalid_cutoff_rejected", func(t *testing.T) {
		st := openTestStore(t, Options{})
		for _, bad := range []string{"", "not-a-date", "2026-01-01", "9999"} {
			if _, err := st.PruneExpiredEntitiesBatch(ctx, bad, 10, 10); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
				t.Fatalf("PruneExpiredEntitiesBatch(%q) err = %v, want invalid_argument", bad, err)
			}
			if _, err := st.PruneExpiredEventsBatch(ctx, bad, 10, 10); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
				t.Fatalf("PruneExpiredEventsBatch(%q) err = %v, want invalid_argument", bad, err)
			}
		}
	})

	// P2-7: RunPostRetentionMaintenance serializes PRAGMA optimize under writeMu without SQLITE_BUSY.
	t.Run("P2_7_maintenance_serialized", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "p2_7_maint.db")
		st, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for i := 0; i < 4; i++ {
			wg.Add(2)
			idx := i
			go func() {
				defer wg.Done()
				if err := st.RunPostRetentionMaintenance(ctx); err != nil {
					errCh <- err
				}
			}()
			go func() {
				defer wg.Done()
				if _, err := st.MessageCreate(ctx, domain.MessageCreateInput{
					SourceID:    "src-maint",
					ExternalID:  fmt.Sprintf("ext-maint-%d", idx),
					Kind:        "note",
					Title:       "Maint",
					Content:     "Body",
					ContentType: domain.ContentTypePlain,
				}); err != nil {
					errCh <- err
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent RunPostRetentionMaintenance + write failed: %v", err)
		}
	})

	// P2-8: DeliveryGet/DeliveryList use read-only WAL snapshot when no lease is expired,
	// and lease_expires_at <= ? hits idx_deliveries_claimed_expiry.
	t.Run("P2_8_delivery_read_snapshot_and_index", func(t *testing.T) {
		clk := newStepClock(time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC))
		dbPath := filepath.Join(t.TempDir(), "p2_8_deliveries.db")
		st, err := Open(ctx, Options{DBPath: dbPath, Clock: clk, LeaseTTL: 30 * time.Second})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		plan := explainQueryPlanLines(
			t,
			st.db,
			"SELECT id FROM deliveries WHERE status = 'claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?",
			"2026-06-01T10:00:00.000Z",
		)
		if !strings.Contains(strings.Join(plan, "\n"), "idx_deliveries_claimed_expiry") {
			t.Fatalf("expected idx_deliveries_claimed_expiry in plan, got: %v", plan)
		}

		msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-p28",
			ExternalID:  "ext-p28",
			Kind:        "note",
			Title:       "T",
			Content:     "C",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
			TargetID:         "tgt-p28",
			PluginInstanceID: "inst-p28",
			Idempotency:      domain.TargetIdempotencyDeliveryID,
			MaxAttempts:      2,
		}); err != nil {
			t.Fatalf("TargetConfigCreate: %v", err)
		}
		delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-p28",
			RequestID: "req-p28",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		claimOut, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{
			TargetID: "tgt-p28",
			LeaseTTL: 30 * time.Second,
		})
		if err != nil || claimOut.Delivery == nil {
			t.Fatalf("DeliveryClaim: (%+v, %v)", claimOut, err)
		}

		// Hold writeMu while lease is NOT expired: DeliveryGet & DeliveryList must still succeed via read tx!
		st.writeMu.Lock()
		got, getErr := st.DeliveryGet(ctx, delOut.Delivery.ID)
		listed, listErr := st.DeliveryList(ctx, domain.DeliveryListInput{TargetID: domain.Ptr("tgt-p28")})
		st.writeMu.Unlock()
		if getErr != nil || got.Status != domain.DeliveryStatusClaimed {
			t.Fatalf("DeliveryGet while writeMu held = (%+v, %v), want claimed", got, getErr)
		}
		if listErr != nil || len(listed.Deliveries) != 1 || listed.Deliveries[0].Status != domain.DeliveryStatusClaimed {
			t.Fatalf("DeliveryList while writeMu held = (%+v, %v), want 1 claimed", listed, listErr)
		}

		// Advance clock past lease expiry -> DeliveryList & DeliveryGet lazily settle to pending.
		clk.Advance(31 * time.Second)
		listed2, err := st.DeliveryList(ctx, domain.DeliveryListInput{TargetID: domain.Ptr("tgt-p28")})
		if err != nil || len(listed2.Deliveries) != 1 || listed2.Deliveries[0].Status != domain.DeliveryStatusPending {
			t.Fatalf("DeliveryList after expiry = (%+v, %v), want pending", listed2, err)
		}
	})

	// P2-9(a): v3 -> v4 migration with dirty triaged_by='human' + invalid triage_status succeeds without CHECK error.
	t.Run("P2_9a_v3_to_v4_dirty_human_triage_status", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "p2_9a_dirty_v3.db")
		dsn, err := buildSQLiteDSN(dbPath, defaultBusyTimeout)
		if err != nil {
			t.Fatalf("buildSQLiteDSN: %v", err)
		}
		raw, err := sql.Open("sqlite", dsn)
		if err != nil {
			t.Fatalf("sql.Open raw v3: %v", err)
		}
		for _, q := range []string{
			desktopSchemaV1SQL,
			desktopSchemaV1ToV2SQL,
			desktopSchemaV2ToV3SQL,
			`INSERT INTO resource_watermarks (resource_key, latest_seq, updated_at) VALUES
				('postperch://events', 0, '2026-01-01T00:00:00.000Z'),
				('postperch://inbox', 0, '2026-01-01T00:00:00.000Z')`,
			`INSERT INTO messages (
				id, source_id, external_id, kind, title, content, content_type,
				received_at, read_status, triage_status, labels_json, triaged_by, triage_revision
			) VALUES (
				'msg-dirty-1', 'src-dirty', 'ext-dirty-1', 'note', 'Dirty', 'Body', 'text/plain',
				'2026-01-01T00:00:00.000Z', 'unread', 'corrupted_status_value', '[]', 'human', 1
			)`,
			fmt.Sprintf("PRAGMA application_id = %d; PRAGMA user_version = 3;", DesktopApplicationID),
		} {
			if _, err := raw.ExecContext(ctx, q); err != nil {
				_ = raw.Close()
				t.Fatalf("seed v3 dirty row (%s): %v", q[:min(40, len(q))], err)
			}
		}
		_ = raw.Close()

		st, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("Open dirty v3->v5 failed: %v", err)
		}
		defer func() { _ = st.Close() }()

		ents, err := st.EntityList(ctx, domain.EntityListInput{})
		if err != nil || len(ents.Entities) != 1 {
			t.Fatalf("EntityList = (%+v, %v)", ents, err)
		}
		if ents.Entities[0].TriageStatus != domain.TriageStatusUntriaged || ents.Entities[0].HumanDismissProtected {
			t.Fatalf("expected sanitized untriaged entity without human dismiss protection, got %+v", ents.Entities[0])
		}
	})

	// P2-9(c): EvaluateRetryEligibility preserves abandonError when max_attempts is reached.
	t.Run("P2_9c_abandon_max_attempts_preserves_abandon_error", func(t *testing.T) {
		del := domain.Delivery{
			ID:                "del-1",
			TargetID:          "tgt-1",
			TargetInstanceID:  "ti-1",
			ConfigRevision:    1,
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			AttemptCount:      3,
			MaxAttempts:       3,
			SendAttempted:     true,
		}
		live := &domain.TargetConfig{
			InstanceID:     "ti-1",
			TargetID:       "tgt-1",
			ConfigRevision: 1,
		}
		customErr := json.RawMessage(`{"code":"upstream_503","message":"upstream overloaded"}`)
		settled, err := domain.EvaluateRetryEligibility(del, live, domain.RetryTriggerAbandon, customErr, "2026-06-01T10:00:00.000Z")
		if err != nil {
			t.Fatalf("EvaluateRetryEligibility: %v", err)
		}
		if settled.Delivery.Status != domain.DeliveryStatusUnknown {
			t.Fatalf("status = %q, want unknown", settled.Delivery.Status)
		}
		if string(settled.Delivery.ErrorJSON) != string(customErr) {
			t.Fatalf("ErrorJSON = %s, want preserved %s", settled.Delivery.ErrorJSON, customErr)
		}
	})

	// P2-9(d): DeliveryReport expired-lease branch returns settled Delivery alongside ErrCodeClaimNotActive.
	t.Run("P2_9d_delivery_report_expired_returns_settled", func(t *testing.T) {
		clk := newStepClock(time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC))
		st := openTestStore(t, Options{Clock: clk, LeaseTTL: 10 * time.Second})

		msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-p29d",
			ExternalID:  "ext-p29d",
			Kind:        "note",
			Title:       "T",
			Content:     "C",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
			TargetID:         "tgt-p29d",
			PluginInstanceID: "inst-p29d",
			Idempotency:      domain.TargetIdempotencyUnknown,
			MaxAttempts:      1,
		}); err != nil {
			t.Fatalf("TargetConfigCreate: %v", err)
		}
		delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-p29d",
			RequestID: "req-p29d",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		claimOut, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{
			TargetID: "tgt-p29d",
			LeaseTTL: 10 * time.Second,
		})
		if err != nil || claimOut.Delivery == nil || claimOut.Delivery.ClaimID == nil {
			t.Fatalf("DeliveryClaim: (%+v, %v)", claimOut, err)
		}

		clk.Advance(15 * time.Second)
		settled, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
			DeliveryID:  delOut.Delivery.ID,
			ClaimID:     *claimOut.Delivery.ClaimID,
			Outcome:     domain.DeliveryStatusDelivered,
			ReceiptJSON: json.RawMessage(`{"ok":true}`),
		})
		if !domain.IsErrorCode(err, domain.ErrCodeClaimNotActive) {
			t.Fatalf("DeliveryReport expired err = %v, want claim_not_active", err)
		}
		if settled.ID != delOut.Delivery.ID || settled.Status != domain.DeliveryStatusUnknown {
			t.Fatalf("DeliveryReport expired returned inconsistent delivery %+v, want ID=%q Status=unknown", settled, delOut.Delivery.ID)
		}
	})
}
