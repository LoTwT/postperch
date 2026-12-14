package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func newStepClock(t time.Time) *stepClock {
	return &stepClock{now: t}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type seqIDGen struct {
	prefix string
	next   atomic.Int64
}

func newSeqIDGen(prefix string) *seqIDGen {
	return &seqIDGen{prefix: prefix}
}

func (g *seqIDGen) NextID() string {
	n := g.next.Add(1)
	return fmt.Sprintf("%s-%04d", g.prefix, n)
}

func openTestStore(t *testing.T, opts Options) *SQLiteStore {
	t.Helper()
	if opts.DBPath == "" {
		opts.DBPath = filepath.Join(t.TempDir(), "desktop.sqlite")
	}
	st, err := Open(context.Background(), opts)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", opts.DBPath, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	})
	return st
}

func mustCountRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil {
		t.Fatalf("count rows in %s: %v", table, err)
	}
	return count
}

func TestConnectionPragmasForeignKeysAndSchemaVersion(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "pragmas.sqlite")
	st := openTestStore(t, Options{
		DBPath:       dbPath,
		MaxOpenConns: 2,
	})

	ctx := context.Background()
	// Hold two connections simultaneously so both connections are verified independently.
	conn1, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire conn1: %v", err)
	}
	defer func() { _ = conn1.Close() }()

	conn2, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire conn2: %v", err)
	}
	defer func() { _ = conn2.Close() }()

	for idx, conn := range []*sql.Conn{conn1, conn2} {
		var journalMode string
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("conn%d PRAGMA journal_mode: %v", idx+1, err)
		}
		if strings.ToLower(journalMode) != "wal" {
			t.Fatalf("conn%d journal_mode = %q, want wal", idx+1, journalMode)
		}

		var syncMode int
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
			t.Fatalf("conn%d PRAGMA synchronous: %v", idx+1, err)
		}
		if syncMode != 2 {
			t.Fatalf("conn%d synchronous = %d, want 2 (FULL)", idx+1, syncMode)
		}

		var fk int
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatalf("conn%d PRAGMA foreign_keys: %v", idx+1, err)
		}
		if fk != 1 {
			t.Fatalf("conn%d foreign_keys = %d, want 1", idx+1, fk)
		}

		var busyTimeout int
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
			t.Fatalf("conn%d PRAGMA busy_timeout: %v", idx+1, err)
		}
		if busyTimeout != 5000 {
			t.Fatalf("conn%d busy_timeout = %d, want 5000", idx+1, busyTimeout)
		}
	}

	// Verify foreign_keys constraint is actively enforced.
	_, fkErr := conn1.ExecContext(
		ctx,
		`INSERT INTO deliveries (
			id, message_id, target_id, target_instance_id, config_revision,
			target_idempotency, request_id, status, created_at, updated_at
		) VALUES ('del-1', 'missing-msg', 'tgt-1', 'missing-inst', 1, 'unknown', 'req-1', 'pending', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')`,
	)
	if fkErr == nil {
		t.Fatalf("expected foreign key violation inserting orphan delivery, got nil")
	}

	// Verify user_version == SupportedSchemaVersion and reopening works.
	var userVersion int
	if err := conn1.QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVersion); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if userVersion != SupportedSchemaVersion {
		t.Fatalf("user_version = %d, want %d", userVersion, SupportedSchemaVersion)
	}

	// Release connections before raising user_version and reopening.
	if err := conn1.Close(); err != nil {
		t.Fatalf("close conn1: %v", err)
	}
	if err := conn2.Close(); err != nil {
		t.Fatalf("close conn2: %v", err)
	}

	reopened, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("reopen v1 db failed: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close reopened db: %v", err)
	}

	// Bump user_version above SupportedSchemaVersion and ensure Open refuses it.
	if _, err := st.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", SupportedSchemaVersion+1)); err != nil {
		t.Fatalf("bump user_version: %v", err)
	}
	if futureStore, err := Open(ctx, Options{DBPath: dbPath}); err == nil {
		_ = futureStore.Close()
		t.Fatalf("expected unsupported_schema_version opening future DB, got nil")
	} else if !domain.IsErrorCode(err, domain.ErrCodeUnsupportedSchemaVersion) {
		t.Fatalf("expected unsupported_schema_version, got %v", err)
	}

	// Verify an unversioned pre-existing legacy DB (user_version=0 with existing table) is rejected.
	legacyPath := filepath.Join(t.TempDir(), "legacy.sqlite")
	legacyDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	if _, err := legacyDB.ExecContext(ctx, "CREATE TABLE messages (id TEXT PRIMARY KEY)"); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("create legacy table: %v", err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatalf("close legacy sqlite: %v", err)
	}
	if legacyStore, err := Open(ctx, Options{DBPath: legacyPath}); err == nil {
		_ = legacyStore.Close()
		t.Fatalf("expected unsupported_schema_version for unversioned legacy DB, got nil")
	} else if !domain.IsErrorCode(err, domain.ErrCodeUnsupportedSchemaVersion) {
		t.Fatalf("expected unsupported_schema_version for legacy DB, got %v", err)
	}
}

func TestTransactionRollbackOnCancelAndBadConnDiscard(t *testing.T) {
	t.Run("mid-transaction ctx cancellation rolls back via cleanup ctx under MaxOpenConns(1)", func(t *testing.T) {
		st := openTestStore(t, Options{
			DBPath:       filepath.Join(t.TempDir(), "cancel.sqlite"),
			MaxOpenConns: 1,
		})

		hookCalls := 0
		st.RegisterCommitHook(func([]domain.DomainEvent) {
			hookCalls++
		})

		txCtx, cancel := context.WithCancel(context.Background())
		err := st.withImmediateTx(txCtx, func(ctx context.Context, wtx *writeTx) error {
			if _, err := wtx.conn.ExecContext(
				ctx,
				`INSERT INTO messages (
					id, source_id, external_id, kind, title, content, content_type, received_at
				) VALUES ('msg-aborted', 'src-1', 'ext-aborted', 'note', 'Title', 'Body', 'text/plain', '2026-01-01T00:00:00.000Z')`,
			); err != nil {
				return err
			}
			if _, err := wtx.appendEvent(ctx, domain.NewDomainEvent{
				Type:       domain.EventMessageReceived,
				RecordedAt: "2026-01-01T00:00:00.000Z",
				EntityID:   "msg-aborted",
				SourceID:   "src-1",
				Payload:    []byte(`{"message_id":"msg-aborted"}`),
			}); err != nil {
				return err
			}
			cancel()
			return ctx.Err()
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}

		if got := mustCountRows(t, st.db, "messages"); got != 0 {
			t.Fatalf("messages count after cancelled tx = %d, want 0", got)
		}
		if got := mustCountRows(t, st.db, "events"); got != 0 {
			t.Fatalf("events count after cancelled tx = %d, want 0", got)
		}
		if hookCalls != 0 {
			t.Fatalf("commit hook calls after rollback = %d, want 0", hookCalls)
		}

		// Subsequent normal write transaction on the same single-connection pool must succeed cleanly.
		out, err := st.MessageCreate(context.Background(), domain.MessageCreateInput{
			SourceID:    "src-1",
			ExternalID:  "ext-ok",
			Kind:        "note",
			Title:       "Recovered",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("subsequent MessageCreate after cancelled tx failed: %v", err)
		}
		if out.Deduplicated {
			t.Fatalf("expected Deduplicated=false")
		}
		if got := mustCountRows(t, st.db, "messages"); got != 1 {
			t.Fatalf("messages count after recovery = %d, want 1", got)
		}
	})

	t.Run("rollback failure discards dirty connection via driver.ErrBadConn under MaxOpenConns(1)", func(t *testing.T) {
		st := openTestStore(t, Options{
			DBPath:       filepath.Join(t.TempDir(), "badconn.sqlite"),
			MaxOpenConns: 1,
		})

		rollbackErr := errors.New("simulated rollback timeout")
		var rollbackFailures atomic.Int32
		st.rollbackFunc = func(context.Context, *sql.Conn) error {
			// Deliberately do NOT execute ROLLBACK so the underlying connection stays in an open tx.
			return rollbackErr
		}
		st.onRollbackFailure = func(err error) {
			if errors.Is(err, rollbackErr) {
				rollbackFailures.Add(1)
			}
		}

		err := st.withImmediateTx(context.Background(), func(ctx context.Context, wtx *writeTx) error {
			if _, err := wtx.conn.ExecContext(
				ctx,
				`INSERT INTO messages (
					id, source_id, external_id, kind, title, content, content_type, received_at
				) VALUES ('msg-dirty', 'src-1', 'ext-dirty', 'note', 'Dirty', 'Body', 'text/plain', '2026-01-01T00:00:00.000Z')`,
			); err != nil {
				return err
			}
			return errors.New("forced write failure")
		})
		if err == nil {
			t.Fatalf("expected forced write failure, got nil")
		}
		if rollbackFailures.Load() != 1 {
			t.Fatalf("rollback failure hook count = %d, want 1", rollbackFailures.Load())
		}

		// Restore normal rollback behavior for future transactions.
		st.rollbackFunc = nil

		// If the dirty connection had been returned to the pool instead of discarded via
		// driver.ErrBadConn, the next BEGIN IMMEDIATE would fail with "cannot start a transaction within a transaction".
		out, err := st.MessageCreate(context.Background(), domain.MessageCreateInput{
			SourceID:    "src-1",
			ExternalID:  "ext-clean",
			Kind:        "note",
			Title:       "Clean After Discard",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate after bad-conn discard failed: %v", err)
		}
		if out.Message.ExternalID != "ext-clean" {
			t.Fatalf("unexpected message external_id: %q", out.Message.ExternalID)
		}

		if got := mustCountRows(t, st.db, "messages"); got != 1 {
			t.Fatalf("messages count = %d, want 1 (dirty row must not survive)", got)
		}
	})
}

func TestMessageCreateDeduplicationIgnoresContentDiff(t *testing.T) {
	clock := newStepClock(time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{
		Clock:       clock,
		IDGenerator: newSeqIDGen("msg"),
	})

	ctx := context.Background()
	first, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "rss-1",
		ExternalID:  "item-1",
		Kind:        "article",
		Title:       "Original Title",
		Content:     "Original Content",
		ContentType: domain.ContentTypeMarkdown,
		Metadata:    []byte(`{"version":1}`),
	})
	if err != nil {
		t.Fatalf("first MessageCreate failed: %v", err)
	}
	if first.Deduplicated {
		t.Fatalf("first insert should not be deduplicated")
	}

	clock.Advance(5 * time.Minute)
	second, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "rss-1",
		ExternalID:  "item-1",
		Kind:        "article",
		Title:       "Completely Different Title",
		Content:     "Completely Different Content",
		ContentType: domain.ContentTypePlain,
		Metadata:    []byte(`{"version":2}`),
	})
	if err != nil {
		t.Fatalf("second MessageCreate failed: %v", err)
	}
	if !second.Deduplicated {
		t.Fatalf("duplicate (source_id, external_id) must return Deduplicated=true")
	}
	if second.Message.ID != first.Message.ID || second.Message.Title != "Original Title" || second.Message.Content != "Original Content" {
		t.Fatalf("deduplicated message did not preserve original record: %+v", second.Message)
	}

	if got := mustCountRows(t, st.db, "events"); got != 1 {
		t.Fatalf("events count = %d, want 1 (dedup must not emit event)", got)
	}
	eventsWM, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark(events): %v", err)
	}
	inboxWM, err := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark(inbox): %v", err)
	}
	if eventsWM != 1 || inboxWM != 1 {
		t.Fatalf("watermarks = (%d, %d), want (1, 1)", eventsWM, inboxWM)
	}
}

func TestMessageGetAndSameMillisecondKeysetPagination(t *testing.T) {
	baseTime := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openTestStore(t, Options{
		Clock:       clock,
		IDGenerator: newSeqIDGen("msg"),
	})
	ctx := context.Background()

	// Create 5 messages in the exact same millisecond .000Z, plus 1 earlier and 1 later.
	clock.Set(baseTime.Add(-time.Millisecond))
	earliest, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-a",
		ExternalID:  "ext-earliest",
		Kind:        "email",
		Title:       "Earliest",
		Content:     "c",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("create earliest: %v", err)
	}

	clock.Set(baseTime)
	sameMsIDs := make([]string, 0, 5)
	for i := range 5 {
		out, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-a",
			ExternalID:  fmt.Sprintf("ext-same-%d", i),
			Kind:        "email",
			Title:       fmt.Sprintf("Same %d", i),
			Content:     "c",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("create same-ms %d: %v", i, err)
		}
		if out.Message.ReceivedAt != "2026-04-01T12:00:00.000Z" {
			t.Fatalf("received_at = %q, want 2026-04-01T12:00:00.000Z", out.Message.ReceivedAt)
		}
		sameMsIDs = append(sameMsIDs, out.Message.ID)
	}

	clock.Set(baseTime.Add(time.Millisecond))
	latest, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-b",
		ExternalID:  "ext-latest",
		Kind:        "issue",
		Title:       "Latest",
		Content:     "c",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("create latest: %v", err)
	}

	// Exact MessageGet & not_found.
	gotMsg, err := st.MessageGet(ctx, latest.Message.ID)
	if err != nil {
		t.Fatalf("MessageGet existing: %v", err)
	}
	if gotMsg.ID != latest.Message.ID || gotMsg.Title != "Latest" {
		t.Fatalf("MessageGet returned %+v", gotMsg)
	}
	if _, err := st.MessageGet(ctx, "does-not-exist"); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("expected not_found, got %v", err)
	}

	// Paginate all 7 messages with limit=2 and assert strict (received_at DESC, id DESC) without duplicates or gaps.
	var collected []string
	var cursor *string
	for pages := 0; pages < 10; pages++ {
		page, err := st.MessageList(ctx, domain.MessageListInput{
			Limit:  domain.Ptr(2),
			Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("MessageList page %d: %v", pages, err)
		}
		for _, m := range page.Messages {
			collected = append(collected, m.ID)
		}
		if page.NextCursor == nil {
			break
		}
		cursor = page.NextCursor
	}

	slices.Reverse(sameMsIDs) // msg-0006 .. msg-0002 (DESC)
	wantOrder := append([]string{latest.Message.ID}, sameMsIDs...)
	wantOrder = append(wantOrder, earliest.Message.ID)
	if !slices.Equal(collected, wantOrder) {
		t.Fatalf("paginated order = %v, want %v", collected, wantOrder)
	}

	// Validate RFC 3339 sub-ms received_after/received_before bounds.
	// Sub-ms after 12:00:00.0001Z rounds up to 12:00:00.001Z -> only latest matches.
	afterSubMs, err := st.MessageList(ctx, domain.MessageListInput{
		ReceivedAfter: domain.Ptr("2026-04-01T12:00:00.0001Z"),
	})
	if err != nil {
		t.Fatalf("MessageList received_after sub-ms: %v", err)
	}
	if len(afterSubMs.Messages) != 1 || afterSubMs.Messages[0].ID != latest.Message.ID {
		t.Fatalf("expected only latest message after .0001Z, got %d", len(afterSubMs.Messages))
	}

	// Validate limit bounds and invalid filter combinations.
	for _, badLimit := range []int{0, -1, 101} {
		if _, err := st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(badLimit)}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("expected invalid_argument for limit=%d, got %v", badLimit, err)
		}
	}
	if _, err := st.MessageList(ctx, domain.MessageListInput{
		ReceivedAfter:  domain.Ptr("2026-04-02T00:00:00Z"),
		ReceivedBefore: domain.Ptr("2026-04-01T00:00:00Z"),
	}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument when received_after > received_before, got %v", err)
	}
}

func TestMessageSetReadIdempotency(t *testing.T) {
	clock := newStepClock(time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{Clock: clock})
	ctx := context.Background()

	created, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-1",
		ExternalID:  "ext-read",
		Kind:        "note",
		Title:       "Read toggle",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	clock.Advance(time.Minute)
	read1, err := st.MessageSetRead(ctx, domain.MessageSetReadInput{MessageID: created.Message.ID, Read: true})
	if err != nil {
		t.Fatalf("MessageSetRead(true): %v", err)
	}
	if read1.ReadStatus != domain.ReadStatusRead || read1.ReadAt == nil || *read1.ReadAt != "2026-04-01T10:01:00.000Z" {
		t.Fatalf("unexpected read1 state: %+v", read1)
	}
	if got := mustCountRows(t, st.db, "events"); got != 2 {
		t.Fatalf("events count = %d, want 2", got)
	}

	// Repeating read=true is an idempotent no-op.
	clock.Advance(time.Minute)
	read2, err := st.MessageSetRead(ctx, domain.MessageSetReadInput{MessageID: created.Message.ID, Read: true})
	if err != nil {
		t.Fatalf("second MessageSetRead(true): %v", err)
	}
	if read2.ReadAt == nil || *read2.ReadAt != *read1.ReadAt {
		t.Fatalf("no-op MessageSetRead mutated read_at: %v vs %v", read2.ReadAt, read1.ReadAt)
	}
	if got := mustCountRows(t, st.db, "events"); got != 2 {
		t.Fatalf("events count after no-op read = %d, want 2", got)
	}

	unread, err := st.MessageSetRead(ctx, domain.MessageSetReadInput{MessageID: created.Message.ID, Read: false})
	if err != nil {
		t.Fatalf("MessageSetRead(false): %v", err)
	}
	if unread.ReadStatus != domain.ReadStatusUnread || unread.ReadAt != nil {
		t.Fatalf("unexpected unread state: %+v", unread)
	}
	if got := mustCountRows(t, st.db, "events"); got != 3 {
		t.Fatalf("events count = %d, want 3", got)
	}
}

func TestMessageTriageConcurrentCAS(t *testing.T) {
	st := openTestStore(t, Options{})
	ctx := context.Background()

	created, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-1",
		ExternalID:  "ext-cas",
		Kind:        "note",
		Title:       "CAS Target",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	const workers = 6
	type attemptResult struct {
		worker int
		msg    domain.Message
		err    error
	}
	start := make(chan struct{})
	results := make(chan attemptResult, workers)

	// Per F18, child goroutines never call t.Fatalf; all outcomes return through results.
	for i := range workers {
		go func(workerID int) {
			<-start
			msg, err := st.MessageTriage(ctx, domain.MessageTriageInput{
				MessageID:        created.Message.ID,
				TriageStatus:     domain.TriageStatusTriaged,
				Actor:            domain.TriageActorHuman,
				ExpectedRevision: 0,
				Summary:          domain.Set(fmt.Sprintf("winner-%d", workerID)),
			})
			results <- attemptResult{worker: workerID, msg: msg, err: err}
		}(i)
	}
	close(start)

	var (
		winners []domain.Message
		stales  []*domain.Error
	)
	deadline := time.After(5 * time.Second)
	for range workers {
		select {
		case res := <-results:
			if res.err == nil {
				winners = append(winners, res.msg)
				continue
			}
			var domErr *domain.Error
			if !errors.As(res.err, &domErr) || domErr.Code != domain.ErrCodeTriageStale {
				t.Fatalf("worker %d returned unexpected error: %v", res.worker, res.err)
			}
			stales = append(stales, domErr)
		case <-deadline:
			t.Fatalf("timed out waiting for concurrent triage workers")
		}
	}

	if len(winners) != 1 {
		t.Fatalf("winners count = %d, want 1", len(winners))
	}
	if len(stales) != workers-1 {
		t.Fatalf("stale conflicts count = %d, want %d", len(stales), workers-1)
	}

	winner := winners[0]
	if winner.TriageRevision != 1 {
		t.Fatalf("winner revision = %d, want 1", winner.TriageRevision)
	}
	for _, domErr := range stales {
		if domErr.Current == nil {
			t.Fatalf("triage_stale error missing Current message snapshot")
		}
		if domErr.Current.TriageRevision != 1 || domErr.Current.Summary == nil || *domErr.Current.Summary != *winner.Summary {
			t.Fatalf("stale snapshot = %+v, want winner %+v", domErr.Current, winner)
		}
	}
}

func TestMessageTriageHumanProtectionPrecedesCAS(t *testing.T) {
	st := openTestStore(t, Options{})
	ctx := context.Background()

	created, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-1",
		ExternalID:  "ext-protect",
		Kind:        "note",
		Title:       "Protected",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	triaged, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("human decision"),
		Labels:           domain.Set([]string{"important"}),
	})
	if err != nil {
		t.Fatalf("human triage: %v", err)
	}
	eventsBefore := mustCountRows(t, st.db, "events")

	// Agent with latest revision MUST be rejected with human_triage_protected.
	if _, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: triaged.TriageRevision,
		Summary:          domain.Set("agent override attempt"),
	}); !domain.IsErrorCode(err, domain.ErrCodeHumanTriageProtected) {
		t.Fatalf("agent with latest revision: got %v, want human_triage_protected", err)
	}

	// Agent with stale revision MUST ALSO hit human_triage_protected BEFORE CAS.
	if _, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
	}); !domain.IsErrorCode(err, domain.ErrCodeHumanTriageProtected) {
		t.Fatalf("agent with stale revision: got %v, want human_triage_protected", err)
	}

	after, err := st.MessageGet(ctx, created.Message.ID)
	if err != nil {
		t.Fatalf("MessageGet after rejected agent triage: %v", err)
	}
	if after.TriageRevision != 1 || after.TriageStatus != domain.TriageStatusTriaged || *after.Summary != "human decision" {
		t.Fatalf("message mutated by rejected agent triage: %+v", after)
	}
	if got := mustCountRows(t, st.db, "events"); got != eventsBefore {
		t.Fatalf("events count = %d, want %d", got, eventsBefore)
	}

	// Returning to untriaged hands the message back to agent triage.
	returned, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: after.TriageRevision,
	})
	if err != nil {
		t.Fatalf("human return to untriaged: %v", err)
	}
	agentTriaged, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: returned.TriageRevision,
	})
	if err != nil {
		t.Fatalf("agent triage after return to untriaged: %v", err)
	}
	if agentTriaged.TriagedBy == nil || *agentTriaged.TriagedBy != domain.TriageActorAgent || agentTriaged.TriageRevision != 3 {
		t.Fatalf("unexpected agent triaged state: %+v", agentTriaged)
	}
}

func TestMessageTriageFieldPatchLosslessLabelsAndNoOp(t *testing.T) {
	clock := newStepClock(time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{Clock: clock})
	ctx := context.Background()

	created, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-1",
		ExternalID:  "ext-patch",
		Kind:        "note",
		Title:       "Patch & Labels",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	losslessLabels := []string{
		"alpha,beta",
		"中文，标签",
		"line1\nline2",
		" leading and trailing ",
	}
	clock.Advance(time.Minute)
	v1, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("initial summary"),
		Labels:           domain.Set(losslessLabels),
	})
	if err != nil {
		t.Fatalf("initial triage: %v", err)
	}
	if !slices.Equal(v1.Labels, losslessLabels) {
		t.Fatalf("stored labels = %#v, want %#v", v1.Labels, losslessLabels)
	}

	// Exact label filter matches lossless label with comma/newline/spaces.
	for _, lbl := range losslessLabels {
		listed, err := st.MessageList(ctx, domain.MessageListInput{Label: domain.Ptr(lbl)})
		if err != nil {
			t.Fatalf("MessageList(label=%q): %v", lbl, err)
		}
		if len(listed.Messages) != 1 || listed.Messages[0].ID != created.Message.ID {
			t.Fatalf("label filter %q matched %d rows, want 1", lbl, len(listed.Messages))
		}
	}

	// No-op triage (all fields preserved and status/actor identical) must not bump revision,
	// must not refresh triaged_at, and must not emit any event.
	eventsBeforeNoOp := mustCountRows(t, st.db, "events")
	clock.Advance(5 * time.Minute)
	noop, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: v1.TriageRevision,
	})
	if err != nil {
		t.Fatalf("no-op triage: %v", err)
	}
	if noop.TriageRevision != v1.TriageRevision || *noop.TriagedAt != *v1.TriagedAt {
		t.Fatalf("no-op triage mutated revision or triaged_at: %+v vs %+v", noop, v1)
	}
	if got := mustCountRows(t, st.db, "events"); got != eventsBeforeNoOp {
		t.Fatalf("events count after no-op triage = %d, want %d", got, eventsBeforeNoOp)
	}

	// Clear summary while preserving lossless labels.
	clock.Advance(time.Minute)
	v2, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: v1.TriageRevision,
		Summary:          domain.Clear[string](),
		Labels:           domain.Preserve[[]string](),
	})
	if err != nil {
		t.Fatalf("clear summary triage: %v", err)
	}
	if v2.Summary != nil || !slices.Equal(v2.Labels, losslessLabels) || v2.TriageRevision != 2 {
		t.Fatalf("after clear summary: %+v", v2)
	}

	// Clear labels explicitly via empty slice ([]).
	clock.Advance(time.Minute)
	v3, err := st.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        created.Message.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: v2.TriageRevision,
		Labels:           domain.Set([]string{}),
	})
	if err != nil {
		t.Fatalf("clear labels triage: %v", err)
	}
	if len(v3.Labels) != 0 || v3.TriageRevision != 3 {
		t.Fatalf("after clear labels: %+v", v3)
	}
}

func TestResourceWatermarksAndEventListSnapshot(t *testing.T) {
	clock := newStepClock(time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC))
	st := openTestStore(t, Options{Clock: clock})
	ctx := context.Background()

	// 1. Message event advances both postperch://events and postperch://inbox.
	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-1",
		ExternalID:  "ext-wm-1",
		Kind:        "note",
		Title:       "WM 1",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate 1: %v", err)
	}
	eventsWM, err := st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark(events): %v", err)
	}
	inboxWM, err := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark(inbox): %v", err)
	}
	if eventsWM != 1 || inboxWM != 1 {
		t.Fatalf("after msg event watermarks = (%d, %d), want (1, 1)", eventsWM, inboxWM)
	}

	// 2. Pure delivery event advances ONLY postperch://events, NOT postperch://inbox.
	targetID := "tgt-1"
	if err := st.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		_, err := wtx.appendEvent(ctx, domain.NewDomainEvent{
			Type:       domain.EventDeliveryPending,
			RecordedAt: domain.FormatUTC(clock.Now()),
			EntityID:   "del-1",
			SourceID:   msgOut.Message.SourceID,
			TargetID:   &targetID,
			Payload:    []byte(`{"delivery_id":"del-1","reason":"created"}`),
		})
		return err
	}); err != nil {
		t.Fatalf("append delivery.pending event: %v", err)
	}

	eventsWM, err = st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark(events) after delivery: %v", err)
	}
	inboxWM, err = st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark(inbox) after delivery: %v", err)
	}
	if eventsWM != 2 || inboxWM != 1 {
		t.Fatalf("after delivery event watermarks = (%d, %d), want (2, 1)", eventsWM, inboxWM)
	}

	// 3. Sequence gap (jump) + deleting max seq row must NEVER regress persisted watermarks.
	if _, err := st.db.ExecContext(ctx, "UPDATE sqlite_sequence SET seq = 50 WHERE name = 'events'"); err != nil {
		t.Fatalf("bump sqlite_sequence: %v", err)
	}
	if _, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-1",
		ExternalID:  "ext-wm-2",
		Kind:        "note",
		Title:       "WM 2",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("MessageCreate 2: %v", err)
	}

	eventsWM, err = st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark(events) after gap: %v", err)
	}
	inboxWM, err = st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark(inbox) after gap: %v", err)
	}
	if eventsWM != 51 || inboxWM != 51 {
		t.Fatalf("after seq jump watermarks = (%d, %d), want (51, 51)", eventsWM, inboxWM)
	}

	// Delete the max seq row and verify watermarks + EventList.LatestSeq stay at 51.
	if _, err := st.db.ExecContext(ctx, "DELETE FROM events WHERE seq = 51"); err != nil {
		t.Fatalf("delete max seq event: %v", err)
	}

	eventsWM, err = st.GetResourceWatermark(ctx, domain.ResourceURIEvents)
	if err != nil {
		t.Fatalf("GetResourceWatermark(events) after delete: %v", err)
	}
	inboxWM, err = st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark(inbox) after delete: %v", err)
	}
	if eventsWM != 51 || inboxWM != 51 {
		t.Fatalf("watermarks regressed after delete: (%d, %d), want (51, 51)", eventsWM, inboxWM)
	}

	// EventList pagination and snapshot LatestSeq.
	page1, err := st.EventList(ctx, domain.EventListInput{
		AfterSeq: 0,
		Limit:    domain.Ptr(1),
	})
	if err != nil {
		t.Fatalf("EventList page1: %v", err)
	}
	if len(page1.Events) != 1 || page1.Events[0].Seq != 1 || !page1.HasMore || page1.NextAfterSeq != 1 || page1.LatestSeq != 51 {
		t.Fatalf("unexpected EventList page1: %+v", page1)
	}

	page2, err := st.EventList(ctx, domain.EventListInput{
		AfterSeq: page1.NextAfterSeq,
		Types:    []domain.EventType{domain.EventDeliveryPending},
		TargetID: domain.Ptr("tgt-1"),
		Limit:    domain.Ptr(10),
	})
	if err != nil {
		t.Fatalf("EventList page2: %v", err)
	}
	if len(page2.Events) != 1 || page2.Events[0].Seq != 2 || page2.HasMore || page2.NextAfterSeq != 51 || page2.LatestSeq != 51 {
		t.Fatalf("unexpected EventList page2: %+v", page2)
	}
}

func TestCommitHooksRunAfterLockReleaseWithPanicIsolation(t *testing.T) {
	var panicsMu sync.Mutex
	var capturedPanics []any

	st := openTestStore(t, Options{
		OnHookPanic: func(recovered any) {
			panicsMu.Lock()
			capturedPanics = append(capturedPanics, recovered)
			panicsMu.Unlock()
		},
	})
	ctx := context.Background()

	var (
		reentrantReadOK  atomic.Bool
		reentrantWriteOK atomic.Bool
		reentrantErrCh   = make(chan error, 1)
		listener3Events  []domain.DomainEvent
		listener3Mu      sync.Mutex
	)

	// Hook 1 performs a synchronous re-entrant read AND write; this would deadlock if writeMu
	// were still held during hook dispatch.
	unsub1 := st.RegisterCommitHook(func(events []domain.DomainEvent) {
		if len(events) == 0 || events[0].Type != domain.EventMessageReceived {
			return
		}
		msgID := events[0].EntityID
		if _, err := st.MessageGet(ctx, msgID); err != nil {
			reentrantErrCh <- fmt.Errorf("reentrant MessageGet: %w", err)
			return
		}
		reentrantReadOK.Store(true)

		if _, err := st.MessageSetRead(ctx, domain.MessageSetReadInput{
			MessageID: msgID,
			Read:      true,
		}); err != nil {
			reentrantErrCh <- fmt.Errorf("reentrant MessageSetRead: %w", err)
			return
		}
		reentrantWriteOK.Store(true)
	})
	defer unsub1()

	// Hook 2 panics on every invocation; must be isolated without crashing or blocking Hook 3.
	unsub2 := st.RegisterCommitHook(func([]domain.DomainEvent) {
		panic("listener-boom")
	})
	defer unsub2()

	// Hook 3 must still receive the events even though Hook 2 panicked.
	unsub3 := st.RegisterCommitHook(func(events []domain.DomainEvent) {
		listener3Mu.Lock()
		listener3Events = append(listener3Events, events...)
		listener3Mu.Unlock()
	})

	done := make(chan error, 1)
	go func() {
		_, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-hook",
			ExternalID:  "ext-hook-1",
			Kind:        "note",
			Title:       "Hook Test",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		})
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("MessageCreate with hooks failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("deadlock detected: MessageCreate did not finish while commit hook performed re-entrant read/write")
	}

	select {
	case err := <-reentrantErrCh:
		t.Fatalf("reentrant hook error: %v", err)
	default:
	}

	if !reentrantReadOK.Load() || !reentrantWriteOK.Load() {
		t.Fatalf("expected re-entrant read (%v) and write (%v) to succeed", reentrantReadOK.Load(), reentrantWriteOK.Load())
	}

	panicsMu.Lock()
	panicCount := len(capturedPanics)
	panicsMu.Unlock()
	if panicCount < 1 {
		t.Fatalf("expected panic from Hook 2 to be recovered and reported, got %d", panicCount)
	}

	listener3Mu.Lock()
	gotTypes := make([]domain.EventType, 0, len(listener3Events))
	for _, ev := range listener3Events {
		gotTypes = append(gotTypes, ev.Type)
	}
	listener3Mu.Unlock()
	if !slices.Contains(gotTypes, domain.EventMessageReceived) || !slices.Contains(gotTypes, domain.EventMessageReadChanged) {
		t.Fatalf("Hook 3 did not receive expected events after Hook 2 panicked: %v", gotTypes)
	}

	// Unsubscribe Hook 3 and verify it receives no further events.
	unsub3()
	prevCount := len(gotTypes)
	if _, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-hook",
		ExternalID:  "ext-hook-2",
		Kind:        "note",
		Title:       "Hook Test 2",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("second MessageCreate: %v", err)
	}
	listener3Mu.Lock()
	afterCount := len(listener3Events)
	listener3Mu.Unlock()
	if afterCount != prevCount {
		t.Fatalf("unsubscribed hook still received events: %d -> %d", prevCount, afterCount)
	}
}
