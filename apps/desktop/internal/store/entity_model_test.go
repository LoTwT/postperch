package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func TestSchemaV3ToV4OrderedMigrationGitHubGroupingCheckpointAbsorptionAndOrphans(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "desktop-v3.sqlite")

	// Construct a real Desktop v3 database with:
	// - active github-source plugin instance + checkpoint containing a silent-closed state (tracked_close_action=ignore)
	// - active target plugin instance (must NOT enter sources)
	// - unpublished Phase-1 install reservation placeholder source (must NOT enter sources)
	// - orphan source messages (must become non-restorable tombstones with plugin_id='')
	// - multi-message GitHub Issue (human triaged earlier, agent triaged later -> human wins + human_dismiss_protected=1)
	// - multi-message GitHub PR (no checkpoint item -> observed_state derived from head metadata_json)
	// - non-GitHub RSS message (1:1 entity_key="msg:"||id)
	// - pre-existing event + watermark + delivery (migration must emit 0 events, 0 watermark bumps, 0 deliveries)
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw v3 sqlite: %v", err)
	}
	for _, stmt := range []string{
		"PRAGMA foreign_keys = ON",
		desktopSchemaV1SQL,
		desktopSchemaV1ToV2SQL,
		desktopSchemaV2ToV3SQL,
		fmt.Sprintf("PRAGMA application_id = %d", DesktopApplicationID),
		"PRAGMA user_version = 3",
	} {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v3 schema: %v", err)
		}
	}

	// Seed plugin_instances: 1 active github-source, 1 active target, 1 unpublished reserved source.
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO plugin_instances (
			instance_id, plugin_id, kind, display_name, artifact_path,
			approved_sha256, approved_manifest_json, approval_record_json,
			config_json, enabled, paused, status, created_at, updated_at
		) VALUES
			('inst-gh', 'postperch.github-source', 'source', 'My GitHub', '/p/gh.ts', 'aaa', '{}', '{}', '{}', 1, 0, 'idle', '2026-05-01T00:00:00.000Z', '2026-05-01T00:00:00.000Z'),
			('inst-tgt', 'postperch.webhook-target', 'target', 'My Webhook', '/p/wh.ts', 'bbb', '{}', '{}', '{}', 1, 0, 'idle', '2026-05-01T00:00:00.000Z', '2026-05-01T00:00:00.000Z'),
			('inst-reserved', 'postperch.rss-source', 'source', 'Reserved Placeholder', '/p/rss.ts', 'ccc', '{}', '{}', '{}', 0, 0, 'disabled', '2026-05-01T00:00:00.000Z', '2026-05-01T00:00:00.000Z')
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed plugin_instances: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO plugin_kv (instance_id, key, value, updated_at)
		VALUES ('inst-reserved', ?, 'tok-placeholder', '2026-05-01T00:00:00.000Z')
	`, installReservationKVKey); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed reservation marker: %v", err)
	}

	// Seed github-source checkpoint where Issue #42 has silent closed state (ls="cn", h="hash-silent-42").
	ghCheckpoint := `{
		"schema_version": 2,
		"repos": {
			"octo/repo": {
				"repo_id": 1001,
				"issues": {
					"items": {
						"42": {"h": "hash-silent-42", "c": true, "ls": "cn"}
					}
				},
				"pulls": {"items": {}},
				"releases": {"items": {}}
			}
		}
	}`
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO source_checkpoints (instance_id, revision, checkpoint_json, updated_at)
		VALUES ('inst-gh', 5, ?, '2026-05-02T00:00:00.000Z')
	`, ghCheckpoint); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed github checkpoint: %v", err)
	}

	// Seed legacy messages:
	// 1. Issue #42 obs 1 (open, human triaged -> archived, rev 2)
	// 2. Issue #42 obs 2 (open update, agent triaged -> triaged, rev 3) -> human priority must win + human_dismiss_protected=1!
	// 3. PR #7 obs 1 (draft) & obs 2 (merged, no checkpoint item -> derived from head metadata!)
	// 4. Orphan source message (not in plugin_instances)
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO messages (
			id, source_id, external_id, kind, title, content, content_type,
			received_at, original_url, metadata_json,
			read_status, read_at, triage_status, labels_json, summary, triaged_by, triaged_at, triage_revision
		) VALUES
			('m-gh-i1', 'inst-gh', 'github:1001:issue:42:e1:u100:k0:hash11111111', 'github.issue', 'Issue 42 v1', 'body1', 'text/markdown',
			 '2026-05-01T10:00:00.000Z', 'https://github.com/octo/repo/issues/42', '{"repo_id":1001,"stream":"issues","number":42,"state":"open"}',
			 'read', '2026-05-01T10:05:00.000Z', 'archived', '["human-tag"]', 'human summary', 'human', '2026-05-01T10:06:00.000Z', 2),
			('m-gh-i2', 'inst-gh', 'github:1001:issue:42:e1:u200:k0:hash22222222', 'github.issue', 'Issue 42 v2', 'body2', 'text/markdown',
			 '2026-05-01T11:00:00.000Z', 'https://github.com/octo/repo/issues/42', '{"repo_id":1001,"stream":"issues","number":42,"state":"open"}',
			 'unread', NULL, 'triaged', '["agent-tag"]', 'agent summary', 'agent', '2026-05-01T11:05:00.000Z', 3),
			('m-gh-p1', 'inst-gh', 'github:1001:pr:7:e1:u100:k0:prhash111111', 'github.pull_request', 'PR 7 draft', 'pr1', 'text/markdown',
			 '2026-05-01T12:00:00.000Z', 'https://github.com/octo/repo/pull/7', '{"repo_id":1001,"stream":"pulls","number":7,"state":"open","draft":true,"merged":false}',
			 'unread', NULL, 'untriaged', '[]', NULL, NULL, NULL, 0),
			('m-gh-p2', 'inst-gh', 'github:1001:pr:7:e1:u200:k0:prhash222222', 'github.pull_request', 'PR 7 merged', 'pr2', 'text/markdown',
			 '2026-05-01T13:00:00.000Z', 'https://github.com/octo/repo/pull/7', '{"repo_id":1001,"stream":"pulls","number":7,"state":"closed","draft":false,"merged":true,"effective_status":"merged"}',
			 'read', '2026-05-01T13:10:00.000Z', 'untriaged', '[]', NULL, NULL, NULL, 0),
			('m-orphan', 'legacy-uninstalled-src', 'rss:99', 'article', 'Orphan post', 'orphan body', 'text/plain',
			 '2026-05-01T14:00:00.000Z', 'https://example.com/99', NULL,
			 'unread', NULL, 'untriaged', '[]', NULL, NULL, NULL, 0)
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 messages: %v", err)
	}

	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO events (type, recorded_at, entity_id, source_id, payload_json)
		VALUES ('message.received', '2026-05-01T10:00:00.000Z', 'm-gh-i1', 'inst-gh', '{}');
		INSERT INTO resource_watermarks (resource_key, latest_seq, updated_at) VALUES
			('postperch://events', 1, '2026-05-01T10:00:00.000Z'),
			('postperch://inbox', 1, '2026-05-01T10:00:00.000Z');
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 events/watermarks: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v3 db: %v", err)
	}

	// Open with SQLiteStore -> triggers single-tx v3 -> v4 migration.
	st, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open v3->v4 migration failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify user_version == 4 and zero migration events/watermark bumps.
	var userVer int
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVer); err != nil || userVer != 4 {
		t.Fatalf("user_version = (%d, %v), want (4, nil)", userVer, err)
	}
	if got := mustCountRows(t, st.db, "events"); got != 1 {
		t.Fatalf("migration must emit 0 business events; got total %d events, want 1", got)
	}
	if wm, _ := st.GetResourceWatermark(ctx, domain.ResourceURIEvents); wm != 1 {
		t.Fatalf("migration must not bump events watermark: got %d, want 1", wm)
	}
	if wm, _ := st.GetResourceWatermark(ctx, domain.ResourceURIInbox); wm != 1 {
		t.Fatalf("migration must not bump inbox watermark: got %d, want 1", wm)
	}

	// Verify sources: inst-gh active, legacy-uninstalled-src tombstoned with plugin_id='',
	// inst-tgt (target) and inst-reserved (placeholder) excluded.
	sources, err := st.ListSources(ctx, domain.SourceListInput{})
	if err != nil {
		t.Fatalf("ListSources: %v", err)
	}
	if len(sources) != 2 {
		t.Fatalf("expected exactly 2 sources (inst-gh + orphan), got %d: %+v", len(sources), sources)
	}
	ghSrc, err := st.SourceGet(ctx, "inst-gh")
	if err != nil || ghSrc.Status != domain.SourceStatusActive || ghSrc.BoundInstanceID == nil || *ghSrc.BoundInstanceID != "inst-gh" || ghSrc.PluginID != githubSourcePluginID {
		t.Fatalf("unexpected inst-gh source: %+v (err=%v)", ghSrc, err)
	}
	orphanSrc, err := st.SourceGet(ctx, "legacy-uninstalled-src")
	if err != nil || orphanSrc.Status != domain.SourceStatusTombstoned || orphanSrc.BoundInstanceID != nil || orphanSrc.PluginID != "" {
		t.Fatalf("unexpected orphan source: %+v (err=%v)", orphanSrc, err)
	}
	restorable, err := st.ListTombstonedSources(ctx, "")
	if err != nil {
		t.Fatalf("ListTombstonedSources: %v", err)
	}
	if len(restorable) != 0 {
		t.Fatalf("unknown orphan (plugin_id='') must NOT appear in ListTombstonedSources, got %+v", restorable)
	}

	// Verify 3 grouped entities: Issue #42 (2 obs), PR #7 (2 obs), Orphan (1 obs).
	ents, err := st.EntityList(ctx, domain.EntityListInput{Limit: domain.Ptr(10)})
	if err != nil {
		t.Fatalf("EntityList: %v", err)
	}
	if len(ents.Entities) != 3 {
		t.Fatalf("expected 3 grouped entities, got %d: %+v", len(ents.Entities), ents.Entities)
	}

	byKey := make(map[string]domain.EntityListItem)
	for _, e := range ents.Entities {
		byKey[e.EntityKey] = e
	}

	// Issue #42: grouped 2 obs, head=m-gh-i2, human triage priority won (archived, human, human_dismiss_protected=true),
	// observed_state="closed:not_planned" & observed_hash="hash-silent-42" absorbed from checkpoint!
	issueEnt, ok := byKey["github:1001:issue:42"]
	if !ok {
		t.Fatalf("missing grouped github:1001:issue:42 entity")
	}
	if issueEnt.ObservationSeq != 2 || issueEnt.HeadMessageID != "m-gh-i2" {
		t.Fatalf("issue entity seq/head = (%d, %q), want (2, m-gh-i2)", issueEnt.ObservationSeq, issueEnt.HeadMessageID)
	}
	if issueEnt.TriageStatus != domain.TriageStatusArchived || issueEnt.TriagedBy == nil || *issueEnt.TriagedBy != domain.TriageActorHuman || !issueEnt.HumanDismissProtected || issueEnt.LastHumanStatus == nil || *issueEnt.LastHumanStatus != domain.TriageStatusArchived || issueEnt.TriageRevision != 3 {
		t.Fatalf("issue entity triage inheritance mismatch: %+v", issueEnt.Entity)
	}
	if issueEnt.ObservedState != "closed:not_planned" || issueEnt.ObservedHash != "hash-silent-42" {
		t.Fatalf("issue entity failed to absorb silent checkpoint state: state=%q hash=%q", issueEnt.ObservedState, issueEnt.ObservedHash)
	}

	// PR #7: grouped 2 obs, head=m-gh-p2, observed_state="merged" derived from head metadata_json, hash="prhash222222".
	prEnt, ok := byKey["github:1001:pr:7"]
	if !ok {
		t.Fatalf("missing grouped github:1001:pr:7 entity")
	}
	if prEnt.ObservationSeq != 2 || prEnt.HeadMessageID != "m-gh-p2" || prEnt.ObservedState != "merged" || prEnt.ObservedHash != "prhash222222" {
		t.Fatalf("PR entity mismatch: %+v", prEnt.Entity)
	}
	prDetail, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: prEnt.ID})
	if err != nil {
		t.Fatalf("EntityGet(PR): %v", err)
	}
	if len(prDetail.Observations) != 2 || prDetail.Observations[0].ObservationSeq != 2 || prDetail.Observations[0].Change != domain.ObservationChangeTerminal || prDetail.Observations[1].ObservationSeq != 1 || prDetail.Observations[1].Change != domain.ObservationChangeCreated {
		t.Fatalf("unexpected PR observations timeline: %+v", prDetail.Observations)
	}

	// Legacy MessageList must only project head messages (3 rows, NOT 5 stacked rows!).
	msgList, err := st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(20)})
	if err != nil {
		t.Fatalf("MessageList after migration: %v", err)
	}
	if len(msgList.Messages) != 3 {
		t.Fatalf("MessageList must project only head messages (3), got %d", len(msgList.Messages))
	}

	// Reopen v4 DB cleanly.
	if err := st.Close(); err != nil {
		t.Fatalf("close migrated store: %v", err)
	}
	st2, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("reopen migrated v4 store failed: %v", err)
	}
	_ = st2.Close()
}

func TestSchemaV3ToV4RollbackOnCorruptedSchema(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "corrupt-v3.sqlite")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	for _, stmt := range []string{
		desktopSchemaV1SQL,
		desktopSchemaV1ToV2SQL,
		// Deliberately omit app_settings table while claiming user_version = 3!
		fmt.Sprintf("PRAGMA application_id = %d", DesktopApplicationID),
		"PRAGMA user_version = 3",
	} {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed corrupt v3: %v", err)
		}
	}
	_ = rawDB.Close()

	if st, err := Open(ctx, Options{DBPath: dbPath}); err == nil {
		_ = st.Close()
		t.Fatalf("expected Open to reject corrupted v3 schema")
	} else if !domain.IsErrorCode(err, domain.ErrCodeUnsupportedSchemaVersion) {
		t.Fatalf("expected unsupported_schema_version, got %v", err)
	}

	verifyDB, _ := sql.Open("sqlite", dbPath)
	defer func() { _ = verifyDB.Close() }()
	var ver int
	_ = verifyDB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver)
	if ver != 3 {
		t.Fatalf("failed migration mutated user_version to %d, want 3", ver)
	}
}

func TestSingleSourceOfTruthCrossProjectionAndHistoricalTargetDelivery(t *testing.T) {
	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{Clock: clk})

	// Seed active source + target.
	if _, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-1",
		PluginID:             "postperch.github-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "GitHub Main",
		ArtifactPath:         "/p/gh.ts",
		ApprovedSHA256:       "111",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.github-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate(source): %v", err)
	}
	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-1",
		PluginInstanceID: "inst-tgt-1",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}

	// Create entity with 2 observations (obs1 historical body, obs2 head body).
	obs1, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-1",
		EntityKey:     "github:1:issue:10",
		ObservedState: "open",
		ObservedHash:  "h1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "gh-10-obs1",
			Change:      domain.ObservationChangeCreated,
			Kind:        "github.issue",
			Title:       "Issue 10 Initial",
			Content:     "Historical snapshot body #1",
			ContentType: domain.ContentTypeMarkdown,
		},
	})
	if err != nil {
		t.Fatalf("EntityObserve(1): %v", err)
	}
	clk.Advance(time.Minute)
	obs2, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-1",
		EntityKey:     "github:1:issue:10",
		ObservedState: "closed",
		ObservedHash:  "h2",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "gh-10-obs2",
			Change:      domain.ObservationChangeTerminal,
			Kind:        "github.issue",
			Title:       "Issue 10 Closed",
			Content:     "Latest head body #2",
			ContentType: domain.ContentTypeMarkdown,
		},
	})
	if err != nil {
		t.Fatalf("EntityObserve(2): %v", err)
	}

	// Triage via legacy MessageTriage on obs1 -> must write ONLY entities (never deprecated messages cols).
	triagedMsg, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        obs1.Message.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("live entity summary"),
		Labels:           domain.Set([]string{"priority", "v4"}),
	})
	if err != nil {
		t.Fatalf("MessageTriage: %v", err)
	}
	if triagedMsg.TriageStatus != domain.TriageStatusTriaged || triagedMsg.TriageRevision != 1 {
		t.Fatalf("unexpected projected triagedMsg: %+v", triagedMsg)
	}

	// Read via legacy MessageSetRead -> must write ONLY entities.
	if _, err := st.MessageSetRead(ctx, domain.MessageSetReadInput{MessageID: obs2.Message.ID, Read: true}); err != nil {
		t.Fatalf("MessageSetRead: %v", err)
	}

	// Assert raw deprecated columns on messages were NEVER mutated!
	var rawStatus, rawRead string
	var rawRev int64
	if err := st.db.QueryRowContext(
		ctx,
		"SELECT triage_status, read_status, triage_revision FROM messages WHERE id = ?",
		obs1.Message.ID,
	).Scan(&rawStatus, &rawRead, &rawRev); err != nil {
		t.Fatalf("query raw messages cols: %v", err)
	}
	if rawStatus != "untriaged" || rawRead != "unread" || rawRev != 0 {
		t.Fatalf("deprecated messages columns were dual-written! status=%q read=%q rev=%d", rawStatus, rawRead, rawRev)
	}

	// Cross-consistency: EntityGet and EntityTriage CAS see exact state written via MessageTriage/MessageSetRead.
	entDetail, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: obs1.Entity.ID})
	if err != nil {
		t.Fatalf("EntityGet: %v", err)
	}
	if entDetail.Entity.TriageRevision != 1 || entDetail.Entity.ReadStatus != domain.ReadStatusRead || *entDetail.Entity.Summary != "live entity summary" {
		t.Fatalf("EntityGet did not reflect Message* mutations: %+v", entDetail.Entity)
	}

	// Update via EntityTriage (rev 1 -> 2), then check MessageGet & DeliveryClaim on HISTORICAL obs1!
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         obs1.Entity.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 1,
		Summary:          domain.Set("updated entity summary"),
		Labels:           domain.Set([]string{"shipped"}),
	}); err != nil {
		t.Fatalf("EntityTriage: %v", err)
	}

	// Delivery targeting HISTORICAL obs1 must deliver obs1's immutable body + LIVE entity summary/labels!
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: obs1.Message.ID,
		TargetID:  "tgt-1",
		RequestID: "req-hist-1",
	}); err != nil {
		t.Fatalf("DeliveryCreate(historical obs1): %v", err)
	}
	claimed, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-1"})
	if err != nil || claimed.Message == nil {
		t.Fatalf("DeliveryClaim: %v", err)
	}
	if claimed.Message.ID != obs1.Message.ID || claimed.Message.Content != "Historical snapshot body #1" {
		t.Fatalf("DeliveryClaim did not preserve historical immutable message snapshot: %+v", claimed.Message)
	}
	if claimed.Message.Summary == nil || *claimed.Message.Summary != "updated entity summary" || len(claimed.Message.Labels) != 1 || claimed.Message.Labels[0] != "shipped" {
		t.Fatalf("DeliveryClaim did not project live entity triage/labels/summary: %+v", claimed.Message)
	}

	// Legacy MessageList only projects head message (obs2), NOT stacked obs1+obs2.
	listed, err := st.MessageList(ctx, domain.MessageListInput{})
	if err != nil {
		t.Fatalf("MessageList: %v", err)
	}
	if len(listed.Messages) != 1 || listed.Messages[0].ID != obs2.Message.ID {
		t.Fatalf("MessageList expected only head message %q, got %+v", obs2.Message.ID, listed.Messages)
	}
}

func TestTriageLinkageMatrix7x4AutoArchiveAndSilentSnapshot(t *testing.T) {
	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{Clock: clk})

	if _, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-matrix",
		PluginID:             "postperch.github-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Matrix Source",
		ArtifactPath:         "/p/gh.ts",
		ApprovedSHA256:       "aaa",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.github-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate: %v", err)
	}

	newEntity := func(key string) domain.EntityObserveOutput {
		t.Helper()
		clk.Advance(time.Second)
		out, err := st.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     "src-matrix",
			EntityKey:     key,
			ObservedState: "open",
			ObservedHash:  "h0",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  key + ":1",
				Change:      domain.ObservationChangeCreated,
				Kind:        "github.issue",
				Title:       "Title " + key,
				Content:     "Body",
				ContentType: domain.ContentTypePlain,
			},
		})
		if err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		return out
	}

	observe := func(key, extSuffix string, change domain.ObservationChange, state string) domain.EntityObserveOutput {
		t.Helper()
		clk.Advance(time.Second)
		out, err := st.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     "src-matrix",
			EntityKey:     key,
			ObservedState: state,
			ObservedHash:  "h-" + extSuffix,
			Emit: &domain.EntityObserveEmit{
				ExternalID:  key + ":" + extSuffix,
				Change:      change,
				Kind:        "github.issue",
				Title:       "Title " + extSuffix,
				Content:     "Body " + extSuffix,
				ContentType: domain.ContentTypePlain,
			},
		})
		if err != nil {
			t.Fatalf("observe(%s, %s): %v", key, change, err)
		}
		return out
	}

	// 0. Invalid change rules: non-created on new entity, created on existing entity, silent on missing entity.
	if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-matrix",
		EntityKey:     "nonexistent",
		ObservedState: "closed",
		ObservedHash:  "hx",
		Emit:          nil,
	}); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("silent observed on nonexistent entity must fail with not_found, got %v", err)
	}
	if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-matrix",
		EntityKey:     "bad-new",
		ObservedState: "closed",
		ObservedHash:  "hx",
		Emit: &domain.EntityObserveEmit{
			ExternalID: "bad-new:1", Change: domain.ObservationChangeTerminal,
			Kind: "github.issue", Title: "Bad", Content: "B", ContentType: domain.ContentTypePlain,
		},
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("non-created change on new entity must fail invalid_argument, got %v", err)
	}

	// 1. Silent observed snapshot: updates ONLY observed_state/observed_hash/updated_at, ZERO side effects/events.
	silentBase := newEntity("e-silent")
	if _, err := st.EntitySetRead(ctx, domain.EntitySetReadInput{EntityID: silentBase.Entity.ID, Read: true}); err != nil {
		t.Fatalf("EntitySetRead: %v", err)
	}
	beforeSilent, _ := st.EntityGet(ctx, domain.EntityGetInput{EntityID: silentBase.Entity.ID})
	evBeforeSilent := mustCountRows(t, st.db, "events")
	wmBeforeSilent, _ := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)

	clk.Advance(time.Minute)
	silentOut, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-matrix",
		EntityKey:     "e-silent",
		ObservedState: "closed",
		ObservedHash:  "h-silent",
		Emit:          nil,
	})
	if err != nil {
		t.Fatalf("silent EntityObserve: %v", err)
	}
	if silentOut.Entity.ObservedState != "closed" || silentOut.Entity.ObservedHash != "h-silent" {
		t.Fatalf("silent update did not update observed_state/hash: %+v", silentOut.Entity)
	}
	if silentOut.Entity.HeadMessageID != beforeSilent.Entity.HeadMessageID ||
		silentOut.Entity.LastActivityAt != beforeSilent.Entity.LastActivityAt ||
		silentOut.Entity.ReadStatus != domain.ReadStatusRead ||
		silentOut.Entity.ObservationSeq != beforeSilent.Entity.ObservationSeq ||
		silentOut.Entity.TriageRevision != beforeSilent.Entity.TriageRevision {
		t.Fatalf("silent update had forbidden side effects: before=%+v after=%+v", beforeSilent.Entity, silentOut.Entity)
	}
	if mustCountRows(t, st.db, "events") != evBeforeSilent {
		t.Fatalf("silent update must emit 0 events")
	}
	if wm, _ := st.GetResourceWatermark(ctx, domain.ResourceURIInbox); wm != wmBeforeSilent {
		t.Fatalf("silent update must not advance inbox watermark")
	}

	// Duplicate change="created" on existing entity rejected.
	if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey: "src-matrix", EntityKey: "e-silent", ObservedState: "open", ObservedHash: "h2",
		Emit: &domain.EntityObserveEmit{
			ExternalID: "e-silent:dup-created", Change: domain.ObservationChangeCreated,
			Kind: "github.issue", Title: "T", Content: "B", ContentType: domain.ContentTypePlain,
		},
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("change=created on existing entity must fail invalid_argument, got %v", err)
	}

	// 2. untriaged + terminal with auto_archive_on_terminal=false (default) -> stays untriaged, unread, rev 0.
	u1 := newEntity("e-u-noauto")
	_, _ = st.EntitySetRead(ctx, domain.EntitySetReadInput{EntityID: u1.Entity.ID, Read: true})
	u1Term := observe("e-u-noauto", "2", domain.ObservationChangeTerminal, "closed")
	if u1Term.Entity.TriageStatus != domain.TriageStatusUntriaged || u1Term.Entity.ReadStatus != domain.ReadStatusUnread || u1Term.Entity.TriageRevision != 0 || u1Term.AutoArchived {
		t.Fatalf("untriaged+terminal (auto=off) unexpected: %+v", u1Term)
	}

	// 3. Enable auto_archive_on_terminal:
	//    - untriaged (no human protection) + terminal -> system auto-archives (+1 rev)
	//    - triaged + terminal -> MUST stay triaged, unread, NEVER auto-archive!
	//    - untriaged with human_dismiss_protected=1 (resurfaced from human archive) + terminal -> MUST NOT auto-archive!
	if _, err := st.SetSourceAutoArchiveOnTerminal(ctx, "src-matrix", true); err != nil {
		t.Fatalf("SetSourceAutoArchiveOnTerminal(true): %v", err)
	}
	_ = newEntity("e-u-auto")
	uAutoTerm := observe("e-u-auto", "2", domain.ObservationChangeTerminal, "closed")
	if !uAutoTerm.AutoArchived || uAutoTerm.Entity.TriageStatus != domain.TriageStatusArchived || uAutoTerm.Entity.TriagedBy == nil || *uAutoTerm.Entity.TriagedBy != domain.TriageActorSystem || uAutoTerm.Entity.TriageRevision != 1 {
		t.Fatalf("untriaged+terminal (auto=on) expected system auto-archive: %+v", uAutoTerm)
	}

	// triaged + terminal with auto_archive_on_terminal=true -> stays triaged, marks unread, no rev bump!
	triEnt := newEntity("e-triaged")
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID: triEnt.Entity.ID, TriageStatus: domain.TriageStatusTriaged, Actor: domain.TriageActorAgent, ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("agent triage: %v", err)
	}
	_, _ = st.EntitySetRead(ctx, domain.EntitySetReadInput{EntityID: triEnt.Entity.ID, Read: true})
	triTerm := observe("e-triaged", "2", domain.ObservationChangeTerminal, "closed")
	if triTerm.AutoArchived || triTerm.Entity.TriageStatus != domain.TriageStatusTriaged || triTerm.Entity.ReadStatus != domain.ReadStatusUnread || triTerm.Entity.TriageRevision != 1 {
		t.Fatalf("triaged+terminal must stay triaged & unread: %+v", triTerm)
	}

	// 4. archived (human) + terminal/lifecycle_other/update -> timeline only (no resurface, stays read);
	//    archived (human) + revive -> system resurfaces to untriaged, unread, rev++, human_dismiss_protected stays 1!
	//    And then terminal on that resurfaced (human_dismiss_protected=1) entity MUST NOT auto-archive!
	archHuman := newEntity("e-arch-human")
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID: archHuman.Entity.ID, TriageStatus: domain.TriageStatusArchived, Actor: domain.TriageActorHuman, ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("human archive: %v", err)
	}
	_, _ = st.EntitySetRead(ctx, domain.EntitySetReadInput{EntityID: archHuman.Entity.ID, Read: true})
	for _, ch := range []domain.ObservationChange{domain.ObservationChangeTerminal, domain.ObservationChangeLifecycleOther, domain.ObservationChangeUpdate} {
		out := observe("e-arch-human", "stay-"+string(ch), ch, "closed")
		if out.Resurfaced || out.Entity.TriageStatus != domain.TriageStatusArchived || out.Entity.ReadStatus != domain.ReadStatusRead || out.Entity.TriageRevision != 1 {
			t.Fatalf("archived(human)+%s must be timeline-only: %+v", ch, out)
		}
	}
	resurf := observe("e-arch-human", "revive", domain.ObservationChangeRevive, "open")
	if !resurf.Resurfaced || resurf.Entity.TriageStatus != domain.TriageStatusUntriaged || resurf.Entity.TriagedBy == nil || *resurf.Entity.TriagedBy != domain.TriageActorSystem || resurf.Entity.ReadStatus != domain.ReadStatusUnread || resurf.Entity.TriageRevision != 2 || !resurf.Entity.HumanDismissProtected {
		t.Fatalf("archived(human)+revive must resurface via system keeping human_dismiss_protected=1: %+v", resurf)
	}
	// Terminal after human-protected resurface must NOT auto-archive even with auto_archive_on_terminal=true!
	protectedTerm := observe("e-arch-human", "term-after-resurf", domain.ObservationChangeTerminal, "closed")
	if protectedTerm.AutoArchived || protectedTerm.Entity.TriageStatus != domain.TriageStatusUntriaged || protectedTerm.Entity.TriageRevision != 2 {
		t.Fatalf("human_dismiss_protected untriaged entity must NOT auto-archive on terminal: %+v", protectedTerm)
	}

	// 5. dismissed (human) + revive -> NEVER resurfaces, NEVER marks unread!
	dismHuman := newEntity("e-dism-human")
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID: dismHuman.Entity.ID, TriageStatus: domain.TriageStatusDismissed, Actor: domain.TriageActorHuman, ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("human dismiss: %v", err)
	}
	_, _ = st.EntitySetRead(ctx, domain.EntitySetReadInput{EntityID: dismHuman.Entity.ID, Read: true})
	dismHumanRevive := observe("e-dism-human", "revive", domain.ObservationChangeRevive, "open")
	if dismHumanRevive.Resurfaced || dismHumanRevive.Entity.TriageStatus != domain.TriageStatusDismissed || dismHumanRevive.Entity.ReadStatus != domain.ReadStatusRead || dismHumanRevive.Entity.TriageRevision != 1 {
		t.Fatalf("dismissed(human)+revive must NEVER resurface or mark unread: %+v", dismHumanRevive)
	}

	// 6. dismissed (agent) + update -> timeline only; dismissed (agent) + revive -> system resurfaces!
	dismAgent := newEntity("e-dism-agent")
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID: dismAgent.Entity.ID, TriageStatus: domain.TriageStatusDismissed, Actor: domain.TriageActorAgent, ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("agent dismiss: %v", err)
	}
	_, _ = st.EntitySetRead(ctx, domain.EntitySetReadInput{EntityID: dismAgent.Entity.ID, Read: true})
	dismAgentUpd := observe("e-dism-agent", "upd", domain.ObservationChangeUpdate, "closed")
	if dismAgentUpd.Resurfaced || dismAgentUpd.Entity.TriageStatus != domain.TriageStatusDismissed || dismAgentUpd.Entity.ReadStatus != domain.ReadStatusRead {
		t.Fatalf("dismissed(agent)+update must be timeline-only: %+v", dismAgentUpd)
	}
	dismAgentRevive := observe("e-dism-agent", "revive", domain.ObservationChangeRevive, "open")
	if !dismAgentRevive.Resurfaced || dismAgentRevive.Entity.TriageStatus != domain.TriageStatusUntriaged || dismAgentRevive.Entity.TriagedBy == nil || *dismAgentRevive.Entity.TriagedBy != domain.TriageActorSystem || dismAgentRevive.Entity.ReadStatus != domain.ReadStatusUnread || dismAgentRevive.Entity.TriageRevision != 2 {
		t.Fatalf("dismissed(agent)+revive must resurface via system: %+v", dismAgentRevive)
	}
}

func TestHumanDismissProtectedMultiStepBypassBlockedAndTriageErrorPriority(t *testing.T) {
	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{Clock: clk})

	if _, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-prot",
		PluginID:             "postperch.github-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Protected Source",
		ArtifactPath:         "/p/gh.ts",
		ApprovedSHA256:       "bbb",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.github-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate: %v", err)
	}

	created, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey: "src-prot", EntityKey: "github:1:issue:99", ObservedState: "open", ObservedHash: "h1",
		Emit: &domain.EntityObserveEmit{
			ExternalID: "i99:1", Change: domain.ObservationChangeCreated,
			Kind: "github.issue", Title: "Issue 99", Content: "Body", ContentType: domain.ContentTypePlain,
		},
	})
	if err != nil {
		t.Fatalf("create entity: %v", err)
	}

	// External actor="system" MUST be rejected.
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorSystem,
		ExpectedRevision: 0,
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("external actor=system must return invalid_argument, got %v", err)
	}

	// 1. Human archives -> human_dismiss_protected = true, last_human_status = archived (rev=1).
	arch, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID: created.Entity.ID, TriageStatus: domain.TriageStatusArchived, Actor: domain.TriageActorHuman, ExpectedRevision: 0,
	})
	if err != nil || !arch.HumanDismissProtected || arch.LastHumanStatus == nil || *arch.LastHumanStatus != domain.TriageStatusArchived {
		t.Fatalf("human archive failed to set protection: %+v (err=%v)", arch, err)
	}

	// 2. Revive -> system resurfaces to untriaged (rev=2, obs_seq=2, triaged_by=system, human_dismiss_protected STILL true!).
	resurf, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey: "src-prot", EntityKey: "github:1:issue:99", ObservedState: "open", ObservedHash: "h2",
		Emit: &domain.EntityObserveEmit{
			ExternalID: "i99:2", Change: domain.ObservationChangeRevive,
			Kind: "github.issue", Title: "Issue 99 reopened", Content: "Reopened", ContentType: domain.ContentTypePlain,
		},
	})
	if err != nil || !resurf.Resurfaced || !resurf.Entity.HumanDismissProtected {
		t.Fatalf("revive resurface failed: %+v (err=%v)", resurf, err)
	}

	// 3. Multi-step bypass step A: Agent attempts dismiss directly while triaged_by=system (even with stale rev & stale seq!)
	//    -> MUST hit human_triage_protected BEFORE triage_conflict and BEFORE stale_observation!
	_, err = st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,                    // stale!
		BasedOnSeq:       domain.Ptr(int64(1)), // stale!
	})
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != domain.ErrCodeHumanTriageProtected || domErr.CurrentEntity == nil {
		t.Fatalf("agent dismiss on system-resurfaced human-protected entity must hit human_triage_protected first, got %v", err)
	}

	// 4. Multi-step bypass step B: Agent archives first (triaged_by becomes agent, rev=3), then tries to dismiss!
	//    -> human_dismiss_protected MUST remain true and STILL block agent dismiss!
	agentArch, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 2,
		BasedOnSeq:       domain.Ptr(int64(2)),
	})
	if err != nil || !agentArch.HumanDismissProtected {
		t.Fatalf("agent archive after system resurface should succeed while keeping human_dismiss_protected=true: %+v (err=%v)", agentArch, err)
	}
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 3,
		BasedOnSeq:       domain.Ptr(int64(2)),
	}); !domain.IsErrorCode(err, domain.ErrCodeHumanTriageProtected) {
		t.Fatalf("multi-step bypass (system->agent archive->agent dismiss) MUST be blocked with human_triage_protected, got %v", err)
	}

	// 5. Priority order check: triage_conflict beats stale_observation and beats based_on_seq > current!
	_, err = st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 1,                    // stale (current=3)
		BasedOnSeq:       domain.Ptr(int64(1)), // also stale (current=2)
	})
	domErr = nil
	if !errors.As(err, &domErr) || domErr.Code != domain.ErrCodeTriageConflict || domErr.CurrentEntity == nil || domErr.CurrentEntity.TriageRevision != 3 || domErr.CurrentEntity.ObservationSeq != 2 {
		t.Fatalf("triage_conflict must precede stale_observation and carry both versions: got %v", err)
	}

	// 6. Matching revision + stale based_on_seq (< current) -> stale_observation with CurrentEntity.
	_, err = st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 3,
		BasedOnSeq:       domain.Ptr(int64(1)),
	})
	domErr = nil
	if !errors.As(err, &domErr) || domErr.Code != domain.ErrCodeStaleObservation || domErr.CurrentEntity == nil || domErr.CurrentEntity.ObservationSeq != 2 {
		t.Fatalf("expected stale_observation with CurrentEntity, got %v", err)
	}

	// 7. Matching revision + future based_on_seq (> current) -> invalid_argument.
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 3,
		BasedOnSeq:       domain.Ptr(int64(9)),
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("based_on_seq > current must return invalid_argument, got %v", err)
	}

	// 8. Human explicitly resets to untriaged -> clears human_dismiss_protected & last_human_status -> Agent can now dismiss!
	reset, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 3,
	})
	if err != nil || reset.HumanDismissProtected || reset.LastHumanStatus != nil {
		t.Fatalf("human reset to untriaged must clear protection: %+v (err=%v)", reset, err)
	}
	dismissedByAgent, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: reset.TriageRevision,
	})
	if err != nil || dismissedByAgent.TriageStatus != domain.TriageStatusDismissed {
		t.Fatalf("agent dismiss after explicit human untriaged reset should succeed: %+v (err=%v)", dismissedByAgent, err)
	}
}

func TestSourcesCheckConstraintsPartialUniqueIndexAndV2ToV4Upgrade(t *testing.T) {
	ctx := context.Background()

	// 1. Verify sources CHECK constraints and partial unique index on bound_instance_id.
	st := openTestStore(t, Options{})
	if _, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "inst-c1",
		PluginID:             "postperch.test-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Constraint Source",
		ArtifactPath:         "/p/s.ts",
		ApprovedSHA256:       "aaa",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.test-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate: %v", err)
	}

	// Active with NULL bound_instance_id -> rejected by CHECK.
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO sources (source_key, plugin_id, display_name, status, bound_instance_id, auto_archive_on_terminal, created_at, updated_at)
		VALUES ('bad-active', 'p', 'Bad', 'active', NULL, 0, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')
	`); err == nil {
		t.Fatalf("expected CHECK failure for active source with NULL bound_instance_id")
	}

	// Tombstoned with non-NULL bound_instance_id -> rejected by CHECK.
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO sources (source_key, plugin_id, display_name, status, bound_instance_id, auto_archive_on_terminal, created_at, updated_at)
		VALUES ('bad-tomb', 'p', 'Bad', 'tombstoned', 'inst-c1', 0, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')
	`); err == nil {
		t.Fatalf("expected CHECK failure for tombstoned source with non-NULL bound_instance_id")
	}

	// Second active source bound to same bound_instance_id -> rejected by partial UNIQUE index.
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO sources (source_key, plugin_id, display_name, status, bound_instance_id, auto_archive_on_terminal, created_at, updated_at)
		VALUES ('dup-bound', 'p', 'Dup', 'active', 'inst-c1', 0, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')
	`); err == nil {
		t.Fatalf("expected UNIQUE index failure for duplicate active bound_instance_id")
	}

	// 2. Verify v2 -> v3 -> v4 ordered upgrade path preserves data with zero events.
	v2Path := filepath.Join(t.TempDir(), "desktop-v2.sqlite")
	rawDB, err := sql.Open("sqlite", v2Path)
	if err != nil {
		t.Fatalf("open v2 db: %v", err)
	}
	for _, stmt := range []string{
		desktopSchemaV1SQL,
		desktopSchemaV1ToV2SQL,
		fmt.Sprintf("PRAGMA application_id = %d", DesktopApplicationID),
		"PRAGMA user_version = 2",
		`INSERT INTO messages (id, source_id, external_id, kind, title, content, content_type, received_at)
		 VALUES ('m-v2-1', 'orphan-v2', 'ext-v2', 'note', 'V2 Msg', 'Body', 'text/plain', '2026-04-01T00:00:00.000Z')`,
	} {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v2 db: %v", err)
		}
	}
	_ = rawDB.Close()

	upgraded, err := Open(ctx, Options{DBPath: v2Path})
	if err != nil {
		t.Fatalf("Open v2->v4 failed: %v", err)
	}
	defer func() { _ = upgraded.Close() }()

	if mustCountRows(t, upgraded.db, "events") != 0 {
		t.Fatalf("v2->v4 migration must emit 0 events")
	}
	ents, err := upgraded.EntityList(ctx, domain.EntityListInput{})
	if err != nil || len(ents.Entities) != 1 || ents.Entities[0].EntityKey != "msg:m-v2-1" || ents.Entities[0].SourceKey != "orphan-v2" {
		t.Fatalf("unexpected v2->v4 entity backfill: %+v (err=%v)", ents, err)
	}

	// R2: orphan source_id from v2->v4 migration must be recorded in used_instance_ids and blocked from reuse.
	if _, _, err := upgraded.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "orphan-v2",
		PluginID:             "postperch.test-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Reuse Orphan ID",
		ArtifactPath:         "/p/s.ts",
		ApprovedSHA256:       "aaa",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.test-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
	}, nil); !domain.IsErrorCode(err, domain.ErrCodeConflict) {
		t.Fatalf("expected conflict reusing migrated orphan source_id in Phase 1, got %v", err)
	}
}

func TestR1HumanMetadataEditVsExplicitStatusIntent(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t, Options{})
	if _, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-r1",
		PluginID:             "postperch.github-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "R1 Source",
		ArtifactPath:         "/p/gh.ts",
		ApprovedSHA256:       "aaa",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.github-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate: %v", err)
	}

	// 1. Human archives -> system revive resurfaces to untriaged (human_dismiss_protected=true)
	//    -> human edits summary keeping untriaged -> saves identical summary again
	//    -> protection stays true, revision does not increment, Agent dismissed still blocked.
	created, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-r1",
		EntityKey:     "github:10:issue:1",
		ObservedState: "open",
		ObservedHash:  "h1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "github:10:issue:1:h1",
			Kind:        "issue",
			Title:       "Issue #1",
			Content:     "Opened",
			ContentType: domain.ContentTypePlain,
			Change:      domain.ObservationChangeCreated,
		},
	})
	if err != nil {
		t.Fatalf("observe created: %v", err)
	}

	archived, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
	})
	if err != nil || !archived.HumanDismissProtected || archived.TriageRevision != 1 {
		t.Fatalf("human archive failed: %+v (err=%v)", archived, err)
	}

	revived, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-r1",
		EntityKey:     "github:10:issue:1",
		ObservedState: "open",
		ObservedHash:  "h2",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "github:10:issue:1:h2",
			Kind:        "issue",
			Title:       "Issue #1 reopened",
			Content:     "Reopened",
			ContentType: domain.ContentTypePlain,
			Change:      domain.ObservationChangeRevive,
		},
	})
	if err != nil || revived.Entity.TriageStatus != domain.TriageStatusUntriaged || !revived.Entity.HumanDismissProtected {
		t.Fatalf("expected system revive to resurface while preserving protection: %+v (err=%v)", revived.Entity, err)
	}

	edited, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: revived.Entity.TriageRevision,
		Summary:          domain.Set("Needs manual follow-up"),
	})
	if err != nil {
		t.Fatalf("human summary edit while untriaged: %v", err)
	}
	if !edited.HumanDismissProtected || edited.TriageStatus != domain.TriageStatusUntriaged ||
		edited.TriagedBy == nil || *edited.TriagedBy != domain.TriageActorSystem ||
		edited.LastHumanStatus == nil || *edited.LastHumanStatus != domain.TriageStatusArchived {
		t.Fatalf("pure metadata edit must preserve status/actor/protection: %+v", edited)
	}
	eventsBeforeRepeat := mustCountRows(t, st.db, "events")

	// Repeat saving the EXACT same summary with latest revision -> strict idempotent no-op!
	repeated, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: edited.TriageRevision,
		Summary:          domain.Set("Needs manual follow-up"),
	})
	if err != nil {
		t.Fatalf("repeat identical summary save: %v", err)
	}
	if repeated.TriageRevision != edited.TriageRevision || !repeated.HumanDismissProtected ||
		repeated.LastHumanStatus == nil || *repeated.LastHumanStatus != domain.TriageStatusArchived {
		t.Fatalf("repeat identical metadata edit must be no-op preserving protection: before=%+v after=%+v", edited, repeated)
	}
	if mustCountRows(t, st.db, "events") != eventsBeforeRepeat {
		t.Fatalf("repeat identical metadata edit must not emit events")
	}

	// Agent attempting dismissed MUST still be blocked by human_triage_protected!
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: repeated.TriageRevision,
	}); !domain.IsErrorCode(err, domain.ErrCodeHumanTriageProtected) {
		t.Fatalf("expected human_triage_protected after repeat summary save, got %v", err)
	}

	// 2. Human explicit pure status reset to untriaged (no summary/labels patch) clears protection.
	reset, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: repeated.TriageRevision,
	})
	if err != nil || reset.HumanDismissProtected || reset.LastHumanStatus != nil ||
		reset.TriagedBy == nil || *reset.TriagedBy != domain.TriageActorHuman {
		t.Fatalf("explicit pure status reset to untriaged must clear protection: %+v (err=%v)", reset, err)
	}
	// Repeating pure status reset to untriaged is idempotent.
	resetAgain, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created.Entity.ID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: reset.TriageRevision,
	})
	if err != nil || resetAgain.TriageRevision != reset.TriageRevision {
		t.Fatalf("repeat pure untriaged reset must be idempotent: before=%d after=%d err=%v", reset.TriageRevision, resetAgain.TriageRevision, err)
	}

	// 3. Agent archived entity -> human edits summary keeping archived -> triaged_by stays agent,
	//    human_dismiss_protected stays false!
	created2, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-r1",
		EntityKey:     "github:10:issue:2",
		ObservedState: "open",
		ObservedHash:  "h1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "github:10:issue:2:h1",
			Kind:        "issue",
			Title:       "Issue #2",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
			Change:      domain.ObservationChangeCreated,
		},
	})
	if err != nil {
		t.Fatalf("observe #2: %v", err)
	}
	agentArchived, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created2.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
	})
	if err != nil || agentArchived.HumanDismissProtected || agentArchived.TriagedBy == nil || *agentArchived.TriagedBy != domain.TriageActorAgent {
		t.Fatalf("agent archive failed: %+v (err=%v)", agentArchived, err)
	}
	humanMetaEdit, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created2.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: agentArchived.TriageRevision,
		Summary:          domain.Set("Human clarified note"),
	})
	if err != nil {
		t.Fatalf("human metadata edit on agent-archived entity: %v", err)
	}
	if humanMetaEdit.HumanDismissProtected ||
		humanMetaEdit.LastHumanStatus != nil ||
		humanMetaEdit.TriagedBy == nil || *humanMetaEdit.TriagedBy != domain.TriageActorAgent ||
		humanMetaEdit.Summary == nil || *humanMetaEdit.Summary != "Human clarified note" ||
		humanMetaEdit.TriageRevision != agentArchived.TriageRevision+1 {
		t.Fatalf("human metadata edit on agent-archived entity must preserve agent ownership and protection=false: %+v", humanMetaEdit)
	}

	// 4. Human pure status archived repeated on human-archived entity is strictly idempotent.
	humanArchived, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created2.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: humanMetaEdit.TriageRevision,
	})
	if err != nil || !humanArchived.HumanDismissProtected || humanArchived.TriagedBy == nil || *humanArchived.TriagedBy != domain.TriageActorHuman {
		t.Fatalf("human pure status archived failed: %+v (err=%v)", humanArchived, err)
	}
	evBeforeArchiveRepeat := mustCountRows(t, st.db, "events")
	humanArchivedAgain, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         created2.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: humanArchived.TriageRevision,
	})
	if err != nil || humanArchivedAgain.TriageRevision != humanArchived.TriageRevision {
		t.Fatalf("repeat pure human archived must be idempotent: before=%d after=%d err=%v", humanArchived.TriageRevision, humanArchivedAgain.TriageRevision, err)
	}
	if mustCountRows(t, st.db, "events") != evBeforeArchiveRepeat {
		t.Fatalf("repeat pure human archived must not emit events")
	}
}

func TestR3V3ToV4MigrationNormalizesCorruptLabelsJSON(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v3-corrupt-labels.sqlite")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	for _, stmt := range []string{
		desktopSchemaV1SQL,
		desktopSchemaV1ToV2SQL,
		desktopSchemaV2ToV3SQL,
		fmt.Sprintf("PRAGMA application_id = %d", DesktopApplicationID),
		"PRAGMA user_version = 3",
	} {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed v3 schema: %v", err)
		}
	}

	cases := []struct {
		id         string
		rawLabels  string
		wantLabels []string
	}{
		{id: "m-bad-bracket", rawLabels: "[", wantLabels: []string{}},
		{id: "m-bad-obj", rawLabels: "{invalid}", wantLabels: []string{}},
		{id: "m-bad-str", rawLabels: `"not-array"`, wantLabels: []string{}},
		{id: "m-bad-null", rawLabels: "null", wantLabels: []string{}},
		{id: "m-bad-intarr", rawLabels: "[123]", wantLabels: []string{}},
		{id: "m-bad-nullarr", rawLabels: "[null]", wantLabels: []string{}},
		{id: "m-valid", rawLabels: `["alpha", "beta"]`, wantLabels: []string{"alpha", "beta"}},
	}
	for i, tc := range cases {
		if _, err := rawDB.ExecContext(ctx, `
			INSERT INTO messages (
				id, source_id, external_id, kind, title, content, content_type,
				received_at, read_status, triage_status, labels_json, triage_revision
			) VALUES (?, 'src-labels', ?, 'note', ?, 'body', 'text/plain', ?, 'unread', 'untriaged', ?, 0)
		`, tc.id, "ext-"+tc.id, "Title "+tc.id, fmt.Sprintf("2026-05-01T00:00:%02d.000Z", i+1), tc.rawLabels); err != nil {
			_ = rawDB.Close()
			t.Fatalf("insert message %s: %v", tc.id, err)
		}
	}
	_ = rawDB.Close()

	st, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open v3->v4 with corrupt labels_json failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// EntityList and MessageList must succeed cleanly without JSON unmarshal errors.
	entList, err := st.EntityList(ctx, domain.EntityListInput{Limit: domain.Ptr(50)})
	if err != nil || len(entList.Entities) != len(cases) {
		t.Fatalf("EntityList failed: len=%d err=%v", len(entList.Entities), err)
	}
	msgList, err := st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(50)})
	if err != nil || len(msgList.Messages) != len(cases) {
		t.Fatalf("MessageList failed: len=%d err=%v", len(msgList.Messages), err)
	}

	for _, tc := range cases {
		gotMsg, err := st.MessageGet(ctx, tc.id)
		if err != nil {
			t.Fatalf("MessageGet(%s) failed: %v", tc.id, err)
		}
		if !slices.Equal(gotMsg.Message.Labels, tc.wantLabels) {
			t.Fatalf("MessageGet(%s) labels = %v, want %v", tc.id, gotMsg.Message.Labels, tc.wantLabels)
		}
		gotEnt, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: gotMsg.Message.EntityID})
		if err != nil {
			t.Fatalf("EntityGet(%s) failed: %v", tc.id, err)
		}
		if !slices.Equal(gotEnt.Entity.Labels, tc.wantLabels) {
			t.Fatalf("EntityGet(%s) labels = %v, want %v", tc.id, gotEnt.Entity.Labels, tc.wantLabels)
		}

		// Raw legacy messages.labels_json MUST remain unmodified.
		var rawStored string
		if err := st.db.QueryRowContext(ctx, "SELECT labels_json FROM messages WHERE id = ?", tc.id).Scan(&rawStored); err != nil {
			t.Fatalf("read raw messages.labels_json(%s): %v", tc.id, err)
		}
		if rawStored != tc.rawLabels {
			t.Fatalf("raw messages.labels_json(%s) was mutated: got %q want %q", tc.id, rawStored, tc.rawLabels)
		}
	}
}

func TestR4GitHubCheckpointPerItemFaultToleranceAndDeterministicWinner(t *testing.T) {
	ctx := context.Background()

	runMigrationWithCheckpoint := func(t *testing.T, checkpointJSON string) *SQLiteStore {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "v3-gh-cp.sqlite")
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open raw sqlite: %v", err)
		}
		for _, stmt := range []string{
			desktopSchemaV1SQL,
			desktopSchemaV1ToV2SQL,
			desktopSchemaV2ToV3SQL,
			fmt.Sprintf("PRAGMA application_id = %d", DesktopApplicationID),
			"PRAGMA user_version = 3",
			`INSERT INTO plugin_instances (
				instance_id, plugin_id, kind, display_name, artifact_path,
				approved_sha256, approved_manifest_json, approval_record_json,
				config_json, enabled, paused, status, created_at, updated_at
			) VALUES (
				'gh-inst', 'postperch.github-source', 'source', 'GitHub', '/p/gh.ts',
				'aaa', '{"id":"postperch.github-source","role":"source"}', '{}',
				'{}', 1, 0, 'idle', '2026-05-01T00:00:00.000Z', '2026-05-01T00:00:00.000Z'
			)`,
			`INSERT INTO messages (
				id, source_id, external_id, kind, title, content, content_type,
				metadata_json, received_at, read_status, triage_status, labels_json, triage_revision
			) VALUES (
				'm-42', 'gh-inst', 'github:900:issue:42:h-open', 'issue', 'Issue #42', 'Opened', 'text/plain',
				'{"stream":"issues","repo_id":900,"number":42,"state":"open"}',
				'2026-05-01T01:00:00.000Z', 'unread', 'untriaged', '[]', 0
			)`,
		} {
			if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
				_ = rawDB.Close()
				t.Fatalf("seed v3 db: %v", err)
			}
		}
		if _, err := rawDB.ExecContext(ctx, `
			INSERT INTO source_checkpoints (instance_id, checkpoint_json, updated_at)
			VALUES ('gh-inst', ?, '2026-05-02T00:00:00.000Z')
		`, checkpointJSON); err != nil {
			_ = rawDB.Close()
			t.Fatalf("insert checkpoint: %v", err)
		}
		_ = rawDB.Close()

		st, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("Open v3->v4 failed: %v", err)
		}
		return st
	}

	getIssue42 := func(t *testing.T, st *SQLiteStore) domain.Entity {
		t.Helper()
		list, err := st.EntityList(ctx, domain.EntityListInput{SourceKey: domain.Ptr("gh-inst")})
		if err != nil || len(list.Entities) != 1 {
			t.Fatalf("EntityList gh-inst: len=%d err=%v", len(list.Entities), err)
		}
		got, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: list.Entities[0].ID})
		if err != nil {
			t.Fatalf("EntityGet #42: %v", err)
		}
		return got.Entity
	}

	// 1. Corrupt sibling item ("43": {"c":"bad"}) and corrupt sibling repo must NOT discard valid #42.
	t.Run("corrupt_sibling_does_not_drop_valid_item", func(t *testing.T) {
		cp := `{
			"repos": {
				"broken/repo": "not-an-object",
				"org/app": {
					"repo_id": 900,
					"issues": {
						"items": {
							"43": {"c": "bad"},
							"42": {"h": "h-closed-42", "c": true, "ls": "cn", "u": 1700000042}
						}
					}
				}
			}
		}`
		st := runMigrationWithCheckpoint(t, cp)
		defer func() { _ = st.Close() }()

		ent := getIssue42(t, st)
		if ent.ObservedState != "closed:not_planned" || ent.ObservedHash != "h-closed-42" {
			t.Fatalf("expected #42 absorbed as closed:not_planned/h-closed-42, got state=%q hash=%q", ent.ObservedState, ent.ObservedHash)
		}
	})

	// 2. Duplicate repo_id across renamed repos (old/name older open vs new/name newer closed)
	//    must pick newer snapshot 100% deterministically across 30 consecutive migrations.
	t.Run("duplicate_repo_id_deterministic_newer_wins", func(t *testing.T) {
		cp := `{
			"repos": {
				"old/name": {
					"repo_id": 900,
					"issues": {
						"items": {
							"42": {"h": "h-old-open", "c": false, "ls": "o", "u": 1700000100}
						}
					}
				},
				"new/name": {
					"repo_id": 900,
					"issues": {
						"items": {
							"42": {"h": "h-new-closed", "c": true, "ls": "c", "u": 1700000200}
						}
					}
				}
			}
		}`
		for i := 0; i < 30; i++ {
			st := runMigrationWithCheckpoint(t, cp)
			ent := getIssue42(t, st)
			_ = st.Close()
			if ent.ObservedState != "closed" || ent.ObservedHash != "h-new-closed" {
				t.Fatalf("iter %d expected newer closed/h-new-closed, got state=%q hash=%q", i, ent.ObservedState, ent.ObservedHash)
			}
		}
	})

	// 3. Equal/missing timestamps: valid explicit ls beats missing ls deterministically;
	//    and single item without ls cleanly falls back via c boolean.
	t.Run("missing_ls_vs_valid_ls_deterministic", func(t *testing.T) {
		cpCoexist := `{
			"repos": {
				"aaa/legacy": {
					"repo_id": 900,
					"issues": {
						"items": {
							"42": {"h": "h-no-ls", "c": true}
						}
					}
				},
				"zzz/explicit": {
					"repo_id": 900,
					"issues": {
						"items": {
							"42": {"h": "h-with-ls", "c": true, "ls": "cn"}
						}
					}
				}
			}
		}`
		for i := 0; i < 30; i++ {
			st := runMigrationWithCheckpoint(t, cpCoexist)
			ent := getIssue42(t, st)
			_ = st.Close()
			if ent.ObservedState != "closed:not_planned" || ent.ObservedHash != "h-with-ls" {
				t.Fatalf("iter %d expected valid ls closed:not_planned/h-with-ls to beat missing ls, got state=%q hash=%q", i, ent.ObservedState, ent.ObservedHash)
			}
		}

		cpFallbackOnly := `{
			"repos": {
				"org/only": {
					"repo_id": 900,
					"issues": {
						"items": {
							"42": {"h": "h-fallback", "c": true}
						}
					}
				}
			}
		}`
		st := runMigrationWithCheckpoint(t, cpFallbackOnly)
		defer func() { _ = st.Close() }()
		ent := getIssue42(t, st)
		if ent.ObservedState != "closed" || ent.ObservedHash != "h-fallback" {
			t.Fatalf("expected fallback closed/h-fallback when ls missing, got state=%q hash=%q", ent.ObservedState, ent.ObservedHash)
		}
	})
}
