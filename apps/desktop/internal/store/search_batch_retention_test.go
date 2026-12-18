package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func createBaselineV4DB(t *testing.T, dbPath string) {
	t.Helper()
	ctx := context.Background()
	dsn, err := buildSQLiteDSN(dbPath, defaultBusyTimeout)
	if err != nil {
		t.Fatalf("buildSQLiteDSN: %v", err)
	}
	rawDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open raw v4: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	if _, err := rawDB.ExecContext(ctx, desktopSchemaV1SQL); err != nil {
		t.Fatalf("apply v1: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, desktopSchemaV1ToV2SQL); err != nil {
		t.Fatalf("apply v1->v2: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, desktopSchemaV2ToV3SQL); err != nil {
		t.Fatalf("apply v2->v3: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, desktopSchemaV3ToV4DDL); err != nil {
		t.Fatalf("apply v3->v4 DDL: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, desktopSchemaV4PostBackfillSQL); err != nil {
		t.Fatalf("apply v4 post backfill: %v", err)
	}
	now := "2026-01-10T10:00:00.000Z"
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO resource_watermarks (resource_key, latest_seq, updated_at) VALUES
			('postperch://events', 10, ?),
			('postperch://inbox', 10, ?);
		INSERT INTO sources (source_key, plugin_id, display_name, status, bound_instance_id, auto_archive_on_terminal, created_at, updated_at)
		VALUES ('src-v4', 'postperch.github-source', 'V4 GitHub', 'tombstoned', NULL, 0, ?, ?);
		INSERT INTO messages (
			id, entity_id, source_id, external_id, observation_seq, change,
			kind, title, content, content_type, received_at, read_status, triage_status, labels_json, triage_revision
		) VALUES (
			'msg-v4-1', NULL, 'src-v4', 'ext-v4-1', 1, 'created',
			'github.issue', '网络代理配置异常排查', '使用 Clash TUN Fake-IP 连接失败', 'text/plain', ?, 'unread', 'untriaged', '[]', 0
		);
		INSERT INTO entities (
			id, source_key, entity_key, observed_state, observed_hash,
			observation_seq, head_message_id, original_url, last_activity_at,
			read_status, read_at, triage_status, triaged_by, triaged_at,
			last_human_status, human_dismiss_protected, triage_revision,
			labels_json, summary, created_at, updated_at
		) VALUES (
			'ent-v4-1', 'src-v4', 'github:1:issue:42', 'open', 'h1',
			1, 'msg-v4-1', NULL, ?,
			'unread', NULL, 'untriaged', NULL, NULL,
			NULL, 0, 1,
			'["代理排障","PR-C1"]', '需要检查 DNS 解析和代理设置', ?, ?
		);
		UPDATE messages SET entity_id = 'ent-v4-1' WHERE id = 'msg-v4-1';
		INSERT INTO used_instance_ids (instance_id, created_at) VALUES ('src-v4', ?);
	`, now, now, now, now, now, now, now, now, now); err != nil {
		t.Fatalf("seed v4 rows: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d; PRAGMA user_version = 4;", DesktopApplicationID)); err != nil {
		t.Fatalf("set v4 pragmas: %v", err)
	}
}

func TestSchemaV4ToV5MigrationBackfillIntegrityAndVacuum(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v4_to_v5.db")
	createBaselineV4DB(t, dbPath)

	st, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open v4->v5: %v", err)
	}

	var ver int
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != 5 {
		t.Fatalf("user_version = (%d, %v), want (5, nil)", ver, err)
	}
	// Migration must emit zero events and never move watermarks.
	var evCount int
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM events").Scan(&evCount); err != nil || evCount != 0 {
		t.Fatalf("migration emitted %d events (err=%v), want 0", evCount, err)
	}
	wm, err := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil || wm != 10 {
		t.Fatalf("inbox watermark = (%d, %v), want (10, nil)", wm, err)
	}

	// Verify backfilled Chinese trigram, English, short 1-2 rune, and label text search (without JSON quotes/brackets).
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"代理配置", 1},
		{"Fake-IP", 1},
		{"DNS", 1},
		{"代理", 1},
		{"PR", 1},
		{"代理排障", 1},
		{`["`, 0}, // JSON syntax characters must NOT match labels_text
	} {
		out, err := st.EntityList(ctx, domain.EntityListInput{Query: tc.query})
		if err != nil {
			t.Fatalf("EntityList(query=%q): %v", tc.query, err)
		}
		if len(out.Entities) != tc.want {
			t.Fatalf("EntityList(query=%q) returned %d entities, want %d", tc.query, len(out.Entities), tc.want)
		}
	}

	// VACUUM must keep doc_id <-> FTS rowid intact.
	if _, err := st.db.ExecContext(ctx, "VACUUM"); err != nil {
		t.Fatalf("VACUUM: %v", err)
	}
	out, err := st.EntityList(ctx, domain.EntityListInput{Query: "代理配置 Fake-IP"})
	if err != nil || len(out.Entities) != 1 {
		t.Fatalf("EntityList after VACUUM = (%d, %v), want (1, nil)", len(out.Entities), err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening at v5 passes verifyDesktopSchemaV5.
	reopened, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Reopen v5: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close reopened: %v", err)
	}

	// Corrupt bidirectional integrity (drop FTS row while keeping entity_search_docs):
	// Open takes the fast read-only structural path (P1-10), while explicit VerifyIntegrity must detect and refuse it.
	dsn, _ := buildSQLiteDSN(dbPath, defaultBusyTimeout)
	corruptDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open for corruption: %v", err)
	}
	if _, err := corruptDB.ExecContext(ctx, "DELETE FROM entity_search_fts"); err != nil {
		t.Fatalf("corrupt FTS: %v", err)
	}
	_ = corruptDB.Close()

	corruptStore, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open with row-level FTS corruption should succeed via fast structural check, got %v", err)
	}
	defer func() { _ = corruptStore.Close() }()
	if err := corruptStore.VerifyIntegrity(ctx); !domain.IsErrorCode(err, domain.ErrCodeUnsupportedSchemaVersion) {
		t.Fatalf("VerifyIntegrity with corrupted FTS integrity err = %v, want unsupported_schema_version", err)
	}
}

func TestFTS5WritePathsQuerySemanticsAndInjectionSafety(t *testing.T) {
	ctx := context.Background()
	clk := newStepClock(time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC))
	st, err := Open(ctx, Options{DBPath: ":memory:", Clock: clk})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Write path 1: MessageCreate
	m1, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-legacy",
		ExternalID:  "ext-1",
		Kind:        "note",
		Title:       "Go 并发调度器诊断",
		Content:     `包含特殊符号 title:secret AND OR NOT NEAR * - "quoted"`,
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	clk.Advance(time.Minute)

	// Setup active source for Write paths 2, 3, 4, 5
	inst := domain.PluginInstance{
		InstanceID:           "inst-search-1",
		PluginID:             "postperch.github-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Search Source",
		ArtifactPath:         "/tmp/github.ts",
		ApprovedSHA256:       strings.Repeat("a", 64),
		ApprovedManifestJSON: []byte(`{"id":"postperch.github-source"}`),
		ApprovalRecordJSON:   []byte(`{"approved":true}`),
		ConfigJSON:           []byte(`{}`),
		Enabled:              true,
		Status:               domain.PluginStatusIdle,
	}
	if _, err := st.PluginInstanceCreate(ctx, inst); err != nil {
		t.Fatalf("PluginInstanceCreate: %v", err)
	}

	// Write path 2: CommitSourceBatch legacy message path
	if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID: inst.InstanceID,
		Messages: []domain.MessageCreateInput{
			{
				SourceID:    inst.InstanceID,
				ExternalID:  "legacy-batch-1",
				Kind:        "notice",
				Title:       "批量旧消息路径验证",
				Content:     "BetaRelease notes for proxy",
				ContentType: domain.ContentTypePlain,
			},
		},
	}); err != nil {
		t.Fatalf("CommitSourceBatch legacy: %v", err)
	}
	clk.Advance(time.Minute)

	// Write path 3: observeEntityTx initial creation
	obs1, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     inst.InstanceID,
		EntityKey:     "github:10:issue:1",
		ObservedState: "open",
		ObservedHash:  "h1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "gh:10:issue:1:1",
			Change:      domain.ObservationChangeCreated,
			Kind:        "github.issue",
			Title:       "旧标题独有词 AlphaOldToken",
			Content:     "旧正文独有词 OldBodyWord",
			ContentType: domain.ContentTypePlain,
		},
	})
	if err != nil {
		t.Fatalf("EntityObserve created: %v", err)
	}
	clk.Advance(time.Minute)

	// Verify initial head is searchable
	if res, err := st.EntityList(ctx, domain.EntityListInput{Query: "AlphaOldToken"}); err != nil || len(res.Entities) != 1 {
		t.Fatalf("search initial head = (%d, %v), want 1", len(res.Entities), err)
	}

	// Write path 4: observeEntityTx head replacement (old non-head text must NO LONGER match)
	if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     inst.InstanceID,
		EntityKey:     "github:10:issue:1",
		ObservedState: "open",
		ObservedHash:  "h2",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "gh:10:issue:1:2",
			Change:      domain.ObservationChangeUpdate,
			Kind:        "github.issue",
			Title:       "新标题 全文检索优化",
			Content:     "支持中文三元组与短词",
			ContentType: domain.ContentTypePlain,
		},
	}); err != nil {
		t.Fatalf("EntityObserve update: %v", err)
	}
	if res, err := st.EntityList(ctx, domain.EntityListInput{Query: "AlphaOldToken"}); err != nil || len(res.Entities) != 0 {
		t.Fatalf("old non-head title still matched: (%d, %v), want 0", len(res.Entities), err)
	}
	if res, err := st.EntityList(ctx, domain.EntityListInput{Query: "全文检索优化"}); err != nil || len(res.Entities) != 1 {
		t.Fatalf("new head title = (%d, %v), want 1", len(res.Entities), err)
	}

	// Silent observed update must leave search index intact.
	if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     inst.InstanceID,
		EntityKey:     "github:10:issue:1",
		ObservedState: "closed",
		ObservedHash:  "h3",
	}); err != nil {
		t.Fatalf("silent observe: %v", err)
	}

	// Write path 5: entityTriageTx updates summary & labels
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         obs1.Entity.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("核心摘要：阶段C搜索引擎"),
		Labels:           domain.Set([]string{"高优", "FTS5"}),
	}); err != nil {
		t.Fatalf("EntityTriage: %v", err)
	}

	// Cross-column mixed long + short AND query + filters
	res, err := st.EntityList(ctx, domain.EntityListInput{
		TriageStatus: domain.Ptr(domain.TriageStatusTriaged),
		TriagedBy:    domain.Ptr(domain.TriageActorHuman),
		Query:        "全文检索 高优 fts5",
	})
	if err != nil || len(res.Entities) != 1 || res.Entities[0].ID != obs1.Entity.ID {
		t.Fatalf("mixed search + filters = (%+v, %v), want obs1", res.Entities, err)
	}

	// FTS5 operator injection safety: literal symbols/keywords must never cause syntax errors.
	for _, q := range []string{
		`title:secret`,
		`AND OR NOT NEAR`,
		`"quoted"`,
		`* - ()`,
		`Go 并发调度`,
	} {
		got, err := st.EntityList(ctx, domain.EntityListInput{Query: q})
		if err != nil {
			t.Fatalf("injection query %q failed: %v", q, err)
		}
		if q == `title:secret` || q == `"quoted"` || q == `Go 并发调度` {
			if len(got.Entities) != 1 || got.Entities[0].ID != m1.Message.EntityID {
				t.Fatalf("literal query %q returned %d items, want m1", q, len(got.Entities))
			}
		}
	}

	// Whitespace-only query behaves identically to no search.
	allNoQuery, err := st.EntityList(ctx, domain.EntityListInput{})
	if err != nil {
		t.Fatalf("EntityList empty: %v", err)
	}
	allBlankQuery, err := st.EntityList(ctx, domain.EntityListInput{Query: "   \t\n  "})
	if err != nil || len(allBlankQuery.Entities) != len(allNoQuery.Entities) {
		t.Fatalf("blank query mismatch: %d vs %d (err=%v)", len(allBlankQuery.Entities), len(allNoQuery.Entities), err)
	}

	// Validation limits: >200 runes or >10 distinct terms must fail with invalid_argument.
	if _, err := st.EntityList(ctx, domain.EntityListInput{Query: strings.Repeat("中", 201)}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("201-rune query err = %v, want invalid_argument", err)
	}
	if _, err := st.EntityList(ctx, domain.EntityListInput{Query: "t1 t2 t3 t4 t5 t6 t7 t8 t9 t10 t11"}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("11-term query err = %v, want invalid_argument", err)
	}

	// Duplicate terms beyond 10 raw tokens but <=10 distinct terms are accepted.
	if _, err := st.EntityList(ctx, domain.EntityListInput{Query: "Go Go Go Go Go Go Go Go Go Go Go"}); err != nil {
		t.Fatalf("deduped terms query should pass: %v", err)
	}

	// Keyset pagination combined with search query.
	p1, err := st.EntityList(ctx, domain.EntityListInput{
		Query: "a", // matches BetaRelease and Alpha... wait use a shared term
		Limit: domain.Ptr(1),
	})
	if err != nil {
		t.Fatalf("paginated search: %v", err)
	}
	_ = p1
	// Add 2 more entities sharing "分页检索词" to verify cursor pagination.
	for i := 0; i < 3; i++ {
		clk.Advance(time.Minute)
		if _, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-page",
			ExternalID:  fmt.Sprintf("pg-%d", i),
			Kind:        "note",
			Title:       fmt.Sprintf("分页检索词 #%d", i),
			Content:     "分页内容",
			ContentType: domain.ContentTypePlain,
		}); err != nil {
			t.Fatalf("seed page msg %d: %v", i, err)
		}
	}
	page1, err := st.EntityList(ctx, domain.EntityListInput{Query: "分页检索词", Limit: domain.Ptr(2)})
	if err != nil || len(page1.Entities) != 2 || page1.NextCursor == nil {
		t.Fatalf("search page1 = (%d, cursor=%v, err=%v), want 2 + cursor", len(page1.Entities), page1.NextCursor, err)
	}
	page2, err := st.EntityList(ctx, domain.EntityListInput{Query: "分页检索词", Limit: domain.Ptr(2), Cursor: page1.NextCursor})
	if err != nil || len(page2.Entities) != 1 || page2.NextCursor != nil {
		t.Fatalf("search page2 = (%d, cursor=%v, err=%v), want 1 + nil cursor", len(page2.Entities), page2.NextCursor, err)
	}
}

func TestFTS5MaintainedDuringLegacyGitHubConsolidation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	inst := domain.PluginInstance{
		InstanceID:           "gh-cons-1",
		PluginID:             "postperch.github-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "GH Cons",
		ArtifactPath:         "/tmp/gh.ts",
		ApprovedSHA256:       strings.Repeat("b", 64),
		ApprovedManifestJSON: []byte(`{"id":"postperch.github-source"}`),
		ApprovalRecordJSON:   []byte(`{"approved":true}`),
		ConfigJSON:           []byte(`{}`),
		Enabled:              true,
		Status:               domain.PluginStatusIdle,
	}
	if _, err := st.PluginInstanceCreate(ctx, inst); err != nil {
		t.Fatalf("PluginInstanceCreate: %v", err)
	}

	// Create two legacy msg:% transition entities for the same GitHub issue.
	if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID: inst.InstanceID,
		Messages: []domain.MessageCreateInput{
			{
				SourceID:    inst.InstanceID,
				ExternalID:  "github:55:issue:7:u1700000001:h1",
				Kind:        "github.issue",
				Title:       "旧归并标题 LegacyOnlyTitle",
				Content:     "旧内容",
				ContentType: domain.ContentTypePlain,
			},
			{
				SourceID:    inst.InstanceID,
				ExternalID:  "github:55:issue:7:u1700000002:h2",
				Kind:        "github.issue",
				Title:       "存活归并标题 SurvivorTitle",
				Content:     "新内容",
				ContentType: domain.ContentTypePlain,
			},
		},
	}); err != nil {
		t.Fatalf("CommitSourceBatch: %v", err)
	}

	if err := st.ConsolidateLegacyGitHubEntities(ctx, inst.InstanceID); err != nil {
		t.Fatalf("ConsolidateLegacyGitHubEntities: %v", err)
	}

	// Verify v5 integrity (zero orphan docs/FTS rows) and search reflects survivor head.
	if err := st.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return verifyDesktopSchemaV5(ctx, conn)
	}); err != nil {
		t.Fatalf("verifyDesktopSchemaV5 after consolidation: %v", err)
	}
	if res, err := st.EntityList(ctx, domain.EntityListInput{Query: "SurvivorTitle"}); err != nil || len(res.Entities) != 1 {
		t.Fatalf("search SurvivorTitle = (%d, %v), want 1", len(res.Entities), err)
	}
	if res, err := st.EntityList(ctx, domain.EntityListInput{Query: "LegacyOnlyTitle"}); err != nil || len(res.Entities) != 0 {
		t.Fatalf("search LegacyOnlyTitle = (%d, %v), want 0", len(res.Entities), err)
	}
}

func TestEntityBatchTriageAndBatchSetRead(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed 3 entities.
	var entIDs []string
	for i := 0; i < 3; i++ {
		out, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-batch",
			ExternalID:  fmt.Sprintf("b-%d", i),
			Kind:        "note",
			Title:       fmt.Sprintf("Batch item %d", i),
			Content:     "body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		entIDs = append(entIDs, out.Message.EntityID)
	}

	// Reject non-human actors & invalid counts & conflicting duplicate revisions.
	for _, actor := range []domain.TriageActor{domain.TriageActorAgent, domain.TriageActorSystem, ""} {
		if _, err := st.EntityBatchTriage(ctx, domain.EntityBatchTriageInput{
			Items:        []domain.EntityBatchTriageItem{{EntityID: entIDs[0], ExpectedRevision: 0}},
			TriageStatus: domain.TriageStatusArchived,
			Actor:        actor,
		}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("batch triage actor %q err = %v, want invalid_argument", actor, err)
		}
		if _, err := st.EntityBatchSetRead(ctx, domain.EntityBatchSetReadInput{
			EntityIDs: []string{entIDs[0]},
			Read:      true,
			Actor:     actor,
		}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("batch set_read actor %q err = %v, want invalid_argument", actor, err)
		}
	}
	if _, err := st.EntityBatchTriage(ctx, domain.EntityBatchTriageInput{
		Items: []domain.EntityBatchTriageItem{
			{EntityID: entIDs[0], ExpectedRevision: 0},
			{EntityID: entIDs[0], ExpectedRevision: 1},
		},
		TriageStatus: domain.TriageStatusArchived,
		Actor:        domain.TriageActorHuman,
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("conflicting duplicate revision err = %v, want invalid_argument", err)
	}

	// Pre-triage entIDs[1] to human archived so it becomes an idempotent no-op (rev=1),
	// and bump entIDs[2] to rev=1 so passing ExpectedRevision=0 triggers triage_conflict.
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         entIDs[1],
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("pre-triage ent1: %v", err)
	}
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         entIDs[2],
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("pre-triage ent2: %v", err)
	}

	var hookEvents []domain.DomainEvent
	unsub := st.RegisterCommitHook(func(events []domain.DomainEvent) {
		hookEvents = append(hookEvents, events...)
	})
	defer unsub()

	res, err := st.EntityBatchTriage(ctx, domain.EntityBatchTriageInput{
		Items: []domain.EntityBatchTriageItem{
			{EntityID: entIDs[0], ExpectedRevision: 0},    // succeeds
			{EntityID: entIDs[0], ExpectedRevision: 0},    // identical duplicate -> deduped
			{EntityID: entIDs[1], ExpectedRevision: 1},    // idempotent no-op
			{EntityID: entIDs[2], ExpectedRevision: 0},    // triage_conflict
			{EntityID: "missing-id", ExpectedRevision: 0}, // not_found
		},
		TriageStatus: domain.TriageStatusArchived,
		Actor:        domain.TriageActorHuman,
	})
	if err != nil {
		t.Fatalf("EntityBatchTriage: %v", err)
	}
	if len(res.SucceededIDs) != 1 || res.SucceededIDs[0] != entIDs[0] {
		t.Fatalf("SucceededIDs = %v, want [%s]", res.SucceededIDs, entIDs[0])
	}
	if len(res.SkippedNoOpIDs) != 1 || res.SkippedNoOpIDs[0] != entIDs[1] {
		t.Fatalf("SkippedNoOpIDs = %v, want [%s]", res.SkippedNoOpIDs, entIDs[1])
	}
	if len(res.Failed) != 2 || res.Failed[0].Code != domain.ErrCodeTriageConflict || res.Failed[1].Code != domain.ErrCodeNotFound {
		t.Fatalf("Failed = %+v, want [triage_conflict, not_found]", res.Failed)
	}
	if len(hookEvents) != 1 || hookEvents[0].EntityID != entIDs[0] {
		t.Fatalf("hookEvents = %+v, want 1 event for ent0", hookEvents)
	}

	// Verify human_dismiss_protected was set on ent0 (ExplicitStatus=true).
	ent0, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: entIDs[0]})
	if err != nil || !ent0.Entity.HumanDismissProtected || ent0.Entity.TriageStatus != domain.TriageStatusArchived {
		t.Fatalf("ent0 after batch triage = %+v (err=%v)", ent0.Entity, err)
	}

	// Inject a fatal error mid-batch -> entire transaction MUST roll back (including item 0).
	hookEvents = nil
	st.beforeBatchItemHook = func(index int, _ string) error {
		if index == 1 {
			return errors.New("simulated sqlite failure")
		}
		return nil
	}
	_, err = st.EntityBatchTriage(ctx, domain.EntityBatchTriageInput{
		Items: []domain.EntityBatchTriageItem{
			{EntityID: entIDs[0], ExpectedRevision: 1},
			{EntityID: entIDs[1], ExpectedRevision: 1},
		},
		TriageStatus: domain.TriageStatusDismissed,
		Actor:        domain.TriageActorHuman,
	})
	st.beforeBatchItemHook = nil
	if err == nil {
		t.Fatalf("expected injected batch failure")
	}
	if len(hookEvents) != 0 {
		t.Fatalf("rolled-back batch emitted %d hook events", len(hookEvents))
	}
	ent0After, _ := st.EntityGet(ctx, domain.EntityGetInput{EntityID: entIDs[0]})
	if ent0After.Entity.TriageStatus != domain.TriageStatusArchived || ent0After.Entity.TriageRevision != 1 {
		t.Fatalf("ent0 was not rolled back: status=%s rev=%d", ent0After.Entity.TriageStatus, ent0After.Entity.TriageRevision)
	}

	// BatchSetRead: mark ent0+ent1 read, then mark ent0+ent2+missing read (ent0 should be SkippedNoOp).
	r1, err := st.EntityBatchSetRead(ctx, domain.EntityBatchSetReadInput{
		EntityIDs: []string{entIDs[0], entIDs[1]},
		Read:      true,
		Actor:     domain.TriageActorHuman,
	})
	if err != nil || len(r1.SucceededIDs) != 2 {
		t.Fatalf("BatchSetRead #1 = (%+v, %v)", r1, err)
	}
	r2, err := st.EntityBatchSetRead(ctx, domain.EntityBatchSetReadInput{
		EntityIDs: []string{entIDs[0], entIDs[2], "missing-id"},
		Read:      true,
		Actor:     domain.TriageActorHuman,
	})
	if err != nil || len(r2.SucceededIDs) != 1 || len(r2.SkippedNoOpIDs) != 1 || len(r2.Failed) != 1 {
		t.Fatalf("BatchSetRead #2 = (%+v, %v)", r2, err)
	}
}

func TestRetentionEntitiesCyclicFKProtectionAndFaultRollback(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := newStepClock(baseTime)
	st, err := Open(ctx, Options{DBPath: ":memory:", Clock: clk})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Create target config so we can test deliveries and pending_dispatches protection.
	tc, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-ret",
		PluginInstanceID: "inst-tgt-ret",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      3,
	})
	if err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	_ = tc

	seedEnt := func(extID, title string, triageStatus domain.TriageStatus, triageAtOffset time.Duration) (string, string) {
		clk.Set(baseTime)
		m, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-ret",
			ExternalID:  extID,
			Kind:        "note",
			Title:       title,
			Content:     "content " + extID,
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed %s: %v", extID, err)
		}
		if triageStatus != domain.TriageStatusUntriaged {
			clk.Set(baseTime.Add(triageAtOffset))
			if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
				EntityID:         m.Message.EntityID,
				TriageStatus:     triageStatus,
				Actor:            domain.TriageActorHuman,
				ExpectedRevision: 0,
				ExplicitStatus:   true,
			}); err != nil {
				t.Fatalf("triage %s: %v", extID, err)
			}
		}
		return m.Message.EntityID, m.Message.ID
	}

	// 1. Eligible archived entity with terminal delivered delivery -> MUST be pruned.
	eligArchEnt, eligArchMsg := seedEnt("ret-elig-arch", "EligibleArchiveToken", domain.TriageStatusArchived, time.Hour)
	clk.Set(baseTime.Add(2 * time.Hour))
	dArch, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: eligArchMsg,
		TargetID:  "tgt-ret",
		RequestID: "req-arch-delivered",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate delivered: %v", err)
	}
	claimed, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-ret"})
	if err != nil || claimed.Delivery == nil || claimed.Delivery.ID != dArch.Delivery.ID {
		t.Fatalf("DeliveryClaim: %+v, %v", claimed, err)
	}
	if _, err := st.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  dArch.Delivery.ID,
		ClaimID:     *claimed.Delivery.ClaimID,
		Outcome:     domain.DeliveryStatusDelivered,
		ReceiptJSON: []byte(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("DeliveryReport: %v", err)
	}

	// 2. Protected: untriaged (even if old)
	protUntriaged, _ := seedEnt("ret-untriaged", "ProtectedUntriaged", domain.TriageStatusUntriaged, 0)
	// 3. Protected: triaged (even if old)
	protTriaged, _ := seedEnt("ret-triaged", "ProtectedTriaged", domain.TriageStatusTriaged, time.Hour)
	// 4. Protected: archived long ago, but edited recently (updated_at >= cutoff)
	protEdited, _ := seedEnt("ret-recent-edit", "ProtectedEdited", domain.TriageStatusArchived, time.Hour)
	clk.Set(baseTime.Add(110 * 24 * time.Hour))
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         protEdited,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 1,
		Summary:          domain.Set("刚编辑过摘要"),
	}); err != nil {
		t.Fatalf("recent edit: %v", err)
	}
	// 5. Protected: archived old, has pending delivery
	protPendingDelEnt, protPendingDelMsg := seedEnt("ret-pending-del", "ProtectedPendingDel", domain.TriageStatusArchived, time.Hour)
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: protPendingDelMsg,
		TargetID:  "tgt-ret",
		RequestID: "req-pending",
	}); err != nil {
		t.Fatalf("DeliveryCreate pending: %v", err)
	}
	// 6. Protected: archived old, has unknown delivery
	protUnknownDelEnt, protUnknownDelMsg := seedEnt("ret-unknown-del", "ProtectedUnknownDel", domain.TriageStatusDismissed, time.Hour)
	dUnk, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: protUnknownDelMsg,
		TargetID:  "tgt-ret",
		RequestID: "req-unknown",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate unknown: %v", err)
	}
	// Claim the pending delivery first or directly claim; let's force status='unknown' on dUnk via SQL to isolate test cleanly.
	if _, err := st.db.ExecContext(ctx, "UPDATE deliveries SET status = 'unknown' WHERE id = ?", dUnk.Delivery.ID); err != nil {
		t.Fatalf("set unknown status: %v", err)
	}
	// 7. Protected: archived old, has pending_dispatches row
	protPendingDispEnt, protPendingDispMsg := seedEnt("ret-pending-disp", "ProtectedPendingDisp", domain.TriageStatusDismissed, time.Hour)
	if _, err := st.PendingDispatchCreate(ctx, domain.PendingDispatchCreateInput{
		RequestID: "req-pd-1",
		MessageID: protPendingDispMsg,
		TargetID:  "tgt-ret",
	}); err != nil {
		t.Fatalf("PendingDispatchCreate: %v", err)
	}

	cutoff := domain.FormatUTC(baseTime.Add(30 * 24 * time.Hour))

	// Fault injection on EVERY destructive step: transaction must roll back with zero partial state!
	for _, step := range []string{"delete_search_index", "delete_deliveries", "detach_messages", "delete_entities", "delete_messages"} {
		st.beforeRetentionStepHook = func(s string) error {
			if s == step {
				return fmt.Errorf("injected fault at %s", step)
			}
			return nil
		}
		if _, err := st.PruneExpiredEntitiesBatch(ctx, cutoff, 200, 1000); err == nil {
			t.Fatalf("expected fault at step %q", step)
		}
		st.beforeRetentionStepHook = nil

		// Verify eligible entity and its FTS & delivery are still completely intact.
		if _, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: eligArchEnt}); err != nil {
			t.Fatalf("after rollback at %q, eligArchEnt missing: %v", step, err)
		}
		if err := st.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
			return verifyDesktopSchemaV5(ctx, conn)
		}); err != nil {
			t.Fatalf("v5 integrity failed after rollback at %q: %v", step, err)
		}
	}

	// Real pruning run: must prune ONLY eligArchEnt, zero synthetic events, zero FK violations.
	var emitted int
	unsub := st.RegisterCommitHook(func(events []domain.DomainEvent) { emitted += len(events) })
	defer unsub()

	res, err := st.PruneExpiredEntitiesBatch(ctx, cutoff, 200, 1000)
	if err != nil {
		t.Fatalf("PruneExpiredEntitiesBatch: %v", err)
	}
	if res.EntitiesDeleted != 1 || res.MessagesDeleted != 1 || res.DeliveriesDeleted != 1 {
		t.Fatalf("PruneExpiredEntitiesBatch = %+v, want {1,1,1}", res)
	}
	if emitted != 0 {
		t.Fatalf("entity pruning emitted %d synthetic events, want 0", emitted)
	}

	// Verify eligArchEnt is gone from entities, messages, and FTS search.
	if _, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: eligArchEnt}); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("eligArchEnt still exists: %v", err)
	}
	if found, err := st.EntityList(ctx, domain.EntityListInput{Query: "EligibleArchiveToken"}); err != nil || len(found.Entities) != 0 {
		t.Fatalf("pruned entity still searchable: (%d, %v)", len(found.Entities), err)
	}

	// Verify all 6 protected entities survive.
	for _, id := range []string{protUntriaged, protTriaged, protEdited, protPendingDelEnt, protUnknownDelEnt, protPendingDispEnt} {
		if _, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: id}); err != nil {
			t.Fatalf("protected entity %q was pruned: %v", id, err)
		}
	}

	// Verify sources and used_instance_ids are untouched and full v5 integrity + foreign_key_check hold.
	if _, err := st.SourceGet(ctx, "src-ret"); err != nil {
		t.Fatalf("source src-ret was deleted: %v", err)
	}
	if err := st.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return verifyDesktopSchemaV5(ctx, conn)
	}); err != nil {
		t.Fatalf("verifyDesktopSchemaV5 after pruning: %v", err)
	}
}

func TestRetentionEventsPrefixKeepFloorAndGapDetected(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := newStepClock(baseTime)
	st, err := Open(ctx, Options{DBPath: ":memory:", Clock: clk})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed 12 events with an AUTOINCREMENT seq hole (insert 1..15 and delete 11..13)
	// and a clock skew at seq=5 (fresh recorded_at) so only seq 1..4 form a contiguous expired prefix!
	for i := 1; i <= 15; i++ {
		recorded := baseTime.Add(time.Duration(i) * time.Hour)
		if i == 5 || i >= 10 {
			// Fresh timestamps (>= cutoff)
			recorded = baseTime.Add(60 * 24 * time.Hour).Add(time.Duration(i) * time.Hour)
		}
		if _, err := st.db.ExecContext(
			ctx,
			`INSERT INTO events (seq, type, recorded_at, entity_id, source_id, payload_json)
			 VALUES (?, 'entity.observed', ?, ?, 'src-ev', '{}')`,
			i,
			domain.FormatUTC(recorded),
			fmt.Sprintf("ent-%d", i),
		); err != nil {
			t.Fatalf("insert event %d: %v", i, err)
		}
	}
	// Create a seq gap (remove seq 11, 12, 13) -> 12 actual rows remain: 1..10, 14, 15.
	if _, err := st.db.ExecContext(ctx, "DELETE FROM events WHERE seq IN (11, 12, 13)"); err != nil {
		t.Fatalf("create seq hole: %v", err)
	}
	if _, err := st.db.ExecContext(
		ctx,
		"UPDATE resource_watermarks SET latest_seq = 15 WHERE resource_key = ?",
		domain.ResourceURIEvents,
	); err != nil {
		t.Fatalf("set watermark: %v", err)
	}

	cutoff := domain.FormatUTC(baseTime.Add(30 * 24 * time.Hour))

	// With minKeepCount=10 out of 12 actual rows, keepFromSeq is the 10th newest row = seq 3!
	// Even though seq 1..4 are expired, actual-row keep floor keeps >=10 rows so only seq 1, 2 can be deleted.
	r1, err := st.PruneExpiredEventsBatch(ctx, cutoff, 10, 500)
	if err != nil {
		t.Fatalf("PruneExpiredEventsBatch #1: %v", err)
	}
	if r1.EventsDeleted != 2 || r1.PrunedThroughSeq != 2 {
		t.Fatalf("r1 = %+v, want {EventsDeleted:2, PrunedThroughSeq:2}", r1)
	}
	var remaining int
	_ = st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM events").Scan(&remaining)
	if remaining != 10 {
		t.Fatalf("remaining events = %d, want 10 (actual-row keep floor)", remaining)
	}

	// Now lower minKeepCount=5: keepFromSeq is seq 8, expired rows <8 are {3,4,6,7},
	// but seq 5 is NOT expired -> contiguous prefix stops at seq 4!
	r2, err := st.PruneExpiredEventsBatch(ctx, cutoff, 5, 500)
	if err != nil {
		t.Fatalf("PruneExpiredEventsBatch #2: %v", err)
	}
	if r2.EventsDeleted != 2 || r2.PrunedThroughSeq != 4 {
		t.Fatalf("r2 = %+v, want {EventsDeleted:2, PrunedThroughSeq:4}", r2)
	}

	// Verify resource_watermarks never regressed.
	wm, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil || wm != 15 {
		t.Fatalf("events watermark = (%d, %v), want 15", wm, err)
	}

	// Verify EventList gap_detected semantics in one read snapshot.
	evZero, err := st.EventList(ctx, domain.EventListInput{AfterSeq: 0})
	if err != nil || evZero.PrunedThroughSeq != 4 || evZero.GapDetected {
		t.Fatalf("EventList(after_seq=0) = (pruned=%d, gap=%v, err=%v), want (4, false)", evZero.PrunedThroughSeq, evZero.GapDetected, err)
	}
	evStale, err := st.EventList(ctx, domain.EventListInput{AfterSeq: 2})
	if err != nil || evStale.PrunedThroughSeq != 4 || !evStale.GapDetected {
		t.Fatalf("EventList(after_seq=2) = (pruned=%d, gap=%v, err=%v), want (4, true)", evStale.PrunedThroughSeq, evStale.GapDetected, err)
	}
	evCaughtUp, err := st.EventList(ctx, domain.EventListInput{AfterSeq: 4})
	if err != nil || evCaughtUp.PrunedThroughSeq != 4 || evCaughtUp.GapDetected {
		t.Fatalf("EventList(after_seq=4) = (pruned=%d, gap=%v, err=%v), want (4, false)", evCaughtUp.PrunedThroughSeq, evCaughtUp.GapDetected, err)
	}
}

func TestRetentionOversizedEntityBudgetAndSQLiteVarLimit(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	oldTS := domain.FormatUTC(baseTime)
	cutoff := domain.FormatUTC(baseTime.Add(30 * 24 * time.Hour))

	seedOversizedHistory := func(t *testing.T, st *SQLiteStore, entityID, sourceID string, extraNonHead int) {
		t.Helper()
		tc, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
			TargetID:         "tgt-big",
			PluginInstanceID: "inst-tgt-big",
			Idempotency:      domain.TargetIdempotencyDeliveryID,
			MaxAttempts:      3,
		})
		if err != nil {
			t.Fatalf("TargetConfigCreate tgt-big: %v", err)
		}
		targetInstanceID := tc.InstanceID
		tx, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin bulk seed tx: %v", err)
		}
		stmtMsg, err := tx.PrepareContext(
			ctx,
			`INSERT INTO messages (
				id, entity_id, source_id, external_id, kind, title, content, content_type,
				received_at, read_status, triage_status, triage_revision, labels_json,
				observation_seq, change, metadata_json
			) VALUES (?, ?, ?, ?, 'note', 'hist', 'hist body', 'plain', ?, 'read', 'archived', 1, '[]', ?, 'updated', '{}')`,
		)
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("prepare msg insert: %v", err)
		}
		stmtDel, err := tx.PrepareContext(
			ctx,
			`INSERT INTO deliveries (
				id, message_id, target_id, target_instance_id, config_revision,
				target_idempotency, request_id, status, attempt_count,
				created_at, updated_at
			) VALUES (?, ?, 'tgt-big', ?, 1, 'at_most_once', ?, 'delivered', 1, ?, ?)`,
		)
		if err != nil {
			_ = stmtMsg.Close()
			_ = tx.Rollback()
			t.Fatalf("prepare delivery insert: %v", err)
		}
		for i := 0; i < extraNonHead; i++ {
			msgID := fmt.Sprintf("hist-%s-%06d", entityID, i)
			extID := fmt.Sprintf("ext-%s-%06d", entityID, i)
			if _, err := stmtMsg.ExecContext(ctx, msgID, entityID, sourceID, extID, oldTS, i+2); err != nil {
				_ = stmtMsg.Close()
				_ = stmtDel.Close()
				_ = tx.Rollback()
				t.Fatalf("insert hist msg %d: %v", i, err)
			}
			// Attach terminal delivery to every 500th historical observation to exercise chunked delivery pruning too.
			if i%500 == 0 {
				delID := fmt.Sprintf("del-%s-%06d", entityID, i)
				reqID := fmt.Sprintf("req-%s-%06d", entityID, i)
				if _, err := stmtDel.ExecContext(ctx, delID, msgID, targetInstanceID, reqID, oldTS, oldTS); err != nil {
					_ = stmtMsg.Close()
					_ = stmtDel.Close()
					_ = tx.Rollback()
					t.Fatalf("insert hist delivery %d: %v", i, err)
				}
			}
		}
		_ = stmtMsg.Close()
		_ = stmtDel.Close()
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE entities SET last_activity_at = ?, updated_at = ?, triaged_at = ?, observation_seq = ? WHERE id = ?`,
			oldTS, oldTS, oldTS, extraNonHead+2, entityID,
		); err != nil {
			_ = tx.Rollback()
			t.Fatalf("update oversized entity timestamps: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit bulk seed tx: %v", err)
		}
	}

	verifyIntegrity := func(t *testing.T, st *SQLiteStore, label string) {
		t.Helper()
		var fkViolations int
		rows, err := st.db.QueryContext(ctx, "PRAGMA foreign_key_check")
		if err != nil {
			t.Fatalf("%s PRAGMA foreign_key_check: %v", label, err)
		}
		for rows.Next() {
			fkViolations++
		}
		_ = rows.Close()
		if fkViolations != 0 {
			t.Fatalf("%s found %d foreign_key_check violations", label, fkViolations)
		}
		if err := st.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
			return verifyDesktopSchemaV5(ctx, conn)
		}); err != nil {
			t.Fatalf("%s verifyDesktopSchemaV5 failed: %v", label, err)
		}
	}

	// Case A: 1,001 messages with maxMessages = 1000 + a second eligible archived entity behind it.
	t.Run("max_messages_1001_two_batches", func(t *testing.T) {
		clk := newStepClock(baseTime)
		st, err := Open(ctx, Options{DBPath: ":memory:", Clock: clk})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		bigMsg, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-big",
			ExternalID:  "big-head",
			Kind:        "note",
			Title:       "OversizedArchived1001",
			Content:     "head content",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed big head: %v", err)
		}
		if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
			EntityID:         bigMsg.Message.EntityID,
			TriageStatus:     domain.TriageStatusArchived,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			ExplicitStatus:   true,
		}); err != nil {
			t.Fatalf("archive big entity: %v", err)
		}
		seedOversizedHistory(t, st, bigMsg.Message.EntityID, "src-big", 1000) // total = 1001 messages

		clk.Set(baseTime.Add(time.Hour))
		smallMsg, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-big",
			ExternalID:  "small-head",
			Kind:        "note",
			Title:       "TrailingEligibleEntity",
			Content:     "small body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed small entity: %v", err)
		}
		if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
			EntityID:         smallMsg.Message.EntityID,
			TriageStatus:     domain.TriageStatusArchived,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			ExplicitStatus:   true,
		}); err != nil {
			t.Fatalf("archive small entity: %v", err)
		}

		// Micro-batch 1: MUST trim strictly <= 1000 non-head messages and keep entity + head valid.
		r1, err := st.PruneExpiredEntitiesBatch(ctx, cutoff, 200, 1000)
		if err != nil {
			t.Fatalf("batch 1 failed: %v", err)
		}
		if r1.EntitiesDeleted != 0 || r1.MessagesDeleted != 1000 {
			t.Fatalf("batch 1 = %+v, want EntitiesDeleted=0 MessagesDeleted=1000", r1)
		}
		if _, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: bigMsg.Message.EntityID}); err != nil {
			t.Fatalf("big entity missing mid-trim: %v", err)
		}
		verifyIntegrity(t, st, "case A mid-trim")

		// Micro-batch 2: Remaining 1 message of big entity + 1 message of small entity -> both deleted.
		r2, err := st.PruneExpiredEntitiesBatch(ctx, cutoff, 200, 1000)
		if err != nil {
			t.Fatalf("batch 2 failed: %v", err)
		}
		if r2.EntitiesDeleted != 2 || r2.MessagesDeleted != 2 {
			t.Fatalf("batch 2 = %+v, want EntitiesDeleted=2 MessagesDeleted=2", r2)
		}
		verifyIntegrity(t, st, "case A final")
	})

	// Case B: 33,000 messages (> SQLite 32,766 parameter limit) + trailing eligible entity must never fail or starve.
	t.Run("exceeds_sqlite_var_limit_33000_messages", func(t *testing.T) {
		clk := newStepClock(baseTime)
		st, err := Open(ctx, Options{DBPath: ":memory:", Clock: clk})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		hugeMsg, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-huge",
			ExternalID:  "huge-head",
			Kind:        "note",
			Title:       "HugeArchived33000",
			Content:     "head body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed huge head: %v", err)
		}
		if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
			EntityID:         hugeMsg.Message.EntityID,
			TriageStatus:     domain.TriageStatusArchived,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			ExplicitStatus:   true,
		}); err != nil {
			t.Fatalf("archive huge entity: %v", err)
		}
		seedOversizedHistory(t, st, hugeMsg.Message.EntityID, "src-huge", 33000) // total = 33001 messages

		clk.Set(baseTime.Add(time.Hour))
		afterMsg, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-huge",
			ExternalID:  "after-huge",
			Kind:        "note",
			Title:       "AfterHugeEntity",
			Content:     "must not starve",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed trailing entity: %v", err)
		}
		if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
			EntityID:         afterMsg.Message.EntityID,
			TriageStatus:     domain.TriageStatusArchived,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			ExplicitStatus:   true,
		}); err != nil {
			t.Fatalf("archive trailing entity: %v", err)
		}

		var totalEnt, totalMsg int64
		batches := 0
		for {
			res, err := st.PruneExpiredEntitiesBatch(ctx, cutoff, 200, 1000)
			if err != nil {
				t.Fatalf("batch %d failed (must never hit too many SQL variables): %v", batches, err)
			}
			if res.MessagesDeleted > 1000 {
				t.Fatalf("batch %d exceeded maxMessages budget: deleted %d > 1000", batches, res.MessagesDeleted)
			}
			totalEnt += res.EntitiesDeleted
			totalMsg += res.MessagesDeleted
			batches++
			if res.EntitiesDeleted == 0 && res.MessagesDeleted == 0 {
				break
			}
			if batches > 50 {
				t.Fatalf("too many batches (%d), possible infinite loop", batches)
			}
		}
		if totalEnt != 2 || totalMsg != 33002 {
			t.Fatalf("total pruned = (entities=%d, messages=%d), want (2, 33002)", totalEnt, totalMsg)
		}
		verifyIntegrity(t, st, "case B 33000 final")
	})
}

func TestSchemaV5RejectsCorruptedDocIDPrimaryKeyAndOrphanFTS(t *testing.T) {
	ctx := context.Background()

	seedTwoEntitiesFile := func(t *testing.T) string {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "corrupt-v5.db")
		st, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("Open seed: %v", err)
		}
		for i := 1; i <= 2; i++ {
			if _, err := st.MessageCreate(ctx, domain.MessageCreateInput{
				SourceID:    "src-v5-corrupt",
				ExternalID:  fmt.Sprintf("v5-c-%d", i),
				Kind:        "note",
				Title:       fmt.Sprintf("Entity %d", i),
				Content:     fmt.Sprintf("Content %d", i),
				ContentType: domain.ContentTypePlain,
			}); err != nil {
				_ = st.Close()
				t.Fatalf("MessageCreate %d: %v", i, err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close seed: %v", err)
		}
		return dbPath
	}

	assertRejected := func(t *testing.T, dbPath, caseName string) {
		t.Helper()
		st, err := Open(ctx, Options{DBPath: dbPath})
		if err == nil {
			_ = st.Close()
			t.Fatalf("%s: expected Open to reject corrupted v5 DB, got nil", caseName)
		}
		if !domain.IsErrorCode(err, domain.ErrCodeUnsupportedSchemaVersion) {
			t.Fatalf("%s: expected unsupported_schema_version error, got %v", caseName, err)
		}
	}

	// 1. Duplicate doc_id (recreate entity_search_docs without PRIMARY KEY, both rows share doc_id=1).
	t.Run("duplicate_doc_id", func(t *testing.T) {
		dbPath := seedTwoEntitiesFile(t)
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer func() { _ = raw.Close() }()
		stmts := []string{
			`CREATE TABLE entity_search_docs_bad (
				doc_id INTEGER NOT NULL,
				entity_id TEXT NOT NULL UNIQUE REFERENCES entities(id),
				labels_text TEXT NOT NULL DEFAULT ''
			)`,
			`INSERT INTO entity_search_docs_bad (doc_id, entity_id, labels_text)
			 SELECT 1, entity_id, labels_text FROM entity_search_docs`,
			`DROP TABLE entity_search_docs`,
			`ALTER TABLE entity_search_docs_bad RENAME TO entity_search_docs`,
		}
		for _, q := range stmts {
			if _, err := raw.ExecContext(ctx, q); err != nil {
				t.Fatalf("corrupt duplicate_doc_id (%s): %v", q, err)
			}
		}
		_ = raw.Close()
		assertRejected(t, dbPath, "duplicate_doc_id")
	})

	// 2. Missing doc_id INTEGER PRIMARY KEY constraint (unique integer values, but no PK constraint).
	t.Run("missing_doc_id_primary_key", func(t *testing.T) {
		dbPath := seedTwoEntitiesFile(t)
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer func() { _ = raw.Close() }()
		stmts := []string{
			`CREATE TABLE entity_search_docs_nopk (
				doc_id INTEGER NOT NULL,
				entity_id TEXT NOT NULL UNIQUE REFERENCES entities(id),
				labels_text TEXT NOT NULL DEFAULT ''
			)`,
			`INSERT INTO entity_search_docs_nopk (doc_id, entity_id, labels_text)
			 SELECT doc_id, entity_id, labels_text FROM entity_search_docs`,
			`DROP TABLE entity_search_docs`,
			`ALTER TABLE entity_search_docs_nopk RENAME TO entity_search_docs`,
		}
		for _, q := range stmts {
			if _, err := raw.ExecContext(ctx, q); err != nil {
				t.Fatalf("corrupt missing_doc_id_primary_key (%s): %v", q, err)
			}
		}
		_ = raw.Close()
		assertRejected(t, dbPath, "missing_doc_id_primary_key")
	})

	// 3. Orphan FTS rowid not present in entity_search_docs.doc_id (row-level corruption -> detected by VerifyIntegrity).
	t.Run("orphan_fts_rowid", func(t *testing.T) {
		dbPath := seedTwoEntitiesFile(t)
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer func() { _ = raw.Close() }()
		if _, err := raw.ExecContext(
			ctx,
			`INSERT INTO entity_search_fts (rowid, title, content, summary, labels_text)
			 VALUES (999999, 'orphan', 'orphan body', '', '')`,
		); err != nil {
			t.Fatalf("insert orphan fts row: %v", err)
		}
		_ = raw.Close()
		st, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("orphan_fts_rowid: Open fast structural check err = %v", err)
		}
		defer func() { _ = st.Close() }()
		if err := st.VerifyIntegrity(ctx); !domain.IsErrorCode(err, domain.ErrCodeUnsupportedSchemaVersion) {
			t.Fatalf("orphan_fts_rowid: expected VerifyIntegrity unsupported_schema_version error, got %v", err)
		}
	})
}
