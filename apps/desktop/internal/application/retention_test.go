package application

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
)

type controllableClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *controllableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *controllableClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func TestAppServiceRetentionAutoScheduleSingleFlightAndCloseOrder(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := &controllableClock{now: base}

	dataDir := t.TempDir()
	svc, err := NewAppService(ctx, Options{
		Paths:                 PathOptions{DataDir: dataDir},
		Clock:                 clk,
		SecretsOptions:        secrets.Options{Keychain: &memKeychain{data: make(map[string][]byte)}},
		Power:                 &fakePower{},
		Autostart:             &fakeAutostart{},
		DisableKeepRunning:    true,
		RetentionInitialDelay: 25 * time.Millisecond,
		RetentionInterval:     50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}

	var prunedCount atomic.Int64
	unsub := svc.OnRetentionPruned(func(summary domain.RetentionRunSummary) {
		prunedCount.Add(summary.EntitiesDeleted)
	})
	defer unsub()

	// Seed an archived entity at base time.
	msg, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-app-ret",
		ExternalID:  "app-ret-1",
		Kind:        "note",
		Title:       "Old archived item",
		Content:     "body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         msg.Message.EntityID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("TriageEntity: %v", err)
	}

	// Enable entity archive retention (7 days) and advance clock by 20 days.
	settings := domain.DefaultRetentionSettings()
	settings.EntityArchiveRetentionEnabled = true
	settings.EntityArchiveRetentionDays = 7
	if _, err := svc.UpdateRetentionSettings(ctx, settings); err != nil {
		t.Fatalf("UpdateRetentionSettings: %v", err)
	}
	clk.Set(base.Add(20 * 24 * time.Hour))

	// Wait for the scheduled auto retention runner to prune the entity and fire OnRetentionPruned.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if prunedCount.Load() >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if prunedCount.Load() != 1 {
		t.Fatalf("auto retention pruned %d entities, want 1", prunedCount.Load())
	}

	// Exercise manual RunRetentionNow concurrently with Close() to ensure Close waits for
	// retention goroutines BEFORE store.Close() without racing or panicking.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = svc.RunRetentionNow(ctx)
	}()
	time.Sleep(5 * time.Millisecond)
	if err := svc.Close(); err != nil {
		t.Fatalf("AppService.Close: %v", err)
	}
	wg.Wait()

	// After Close(), RunRetentionNow must cleanly fail with context.Canceled (never touch closed DB).
	if _, err := svc.RunRetentionNow(ctx); err != context.Canceled {
		t.Fatalf("RunRetentionNow after Close err = %v, want context.Canceled", err)
	}
}

func TestAppServiceRetentionPartialCommitPreservesSummaryAndNotifiesUI(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := &controllableClock{now: base}

	svc, err := NewAppService(ctx, Options{
		Paths:                PathOptions{DataDir: t.TempDir()},
		Clock:                clk,
		SecretsOptions:       secrets.Options{Keychain: &memKeychain{data: make(map[string][]byte)}},
		Power:                &fakePower{},
		Autostart:            &fakeAutostart{},
		DisableKeepRunning:   true,
		DisableAutoRetention: true,
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Seed 1 expired archived entity.
	msg, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-r5",
		ExternalID:  "r5-1",
		Kind:        "note",
		Title:       "R5 Partial Commit Entity",
		Content:     "body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         msg.Message.EntityID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("TriageEntity: %v", err)
	}

	settings := domain.DefaultRetentionSettings()
	settings.EntityArchiveRetentionEnabled = true
	settings.EntityArchiveRetentionDays = 7
	if _, err := svc.UpdateRetentionSettings(ctx, settings); err != nil {
		t.Fatalf("UpdateRetentionSettings: %v", err)
	}
	clk.Set(base.Add(30 * 24 * time.Hour))

	var notified []domain.RetentionRunSummary
	var notifyMu sync.Mutex
	unsub := svc.OnRetentionPruned(func(summary domain.RetentionRunSummary) {
		notifyMu.Lock()
		notified = append(notified, summary)
		notifyMu.Unlock()
	})
	defer unsub()

	// Cancel caller context immediately after micro-batch 1 commits the entity deletion.
	runCtx, cancelRun := context.WithCancel(ctx)
	svc.retention.afterBatchFn = func(batch int) {
		if batch == 1 {
			cancelRun()
		}
	}
	defer func() { svc.retention.afterBatchFn = nil }()

	summary, err := svc.RunRetentionNow(runCtx)
	if err != context.Canceled {
		t.Fatalf("RunRetentionNow err = %v, want context.Canceled", err)
	}
	if summary.EntitiesDeleted != 1 || summary.MessagesDeleted != 1 {
		t.Fatalf("partial summary lost committed counts: %+v, want EntitiesDeleted=1 MessagesDeleted=1", summary)
	}

	notifyMu.Lock()
	gotNotifications := append([]domain.RetentionRunSummary(nil), notified...)
	notifyMu.Unlock()
	if len(gotNotifications) != 1 || gotNotifications[0].EntitiesDeleted != 1 {
		t.Fatalf("OnRetentionPruned notifications = %+v, want 1 notification with EntitiesDeleted=1", gotNotifications)
	}
}

func seedOversizedArchivedEntityInAppDB(
	t *testing.T,
	ctx context.Context,
	svc *AppService,
	oldTime time.Time,
	nonHeadCount int,
) (entityID string, headMsgID string) {
	t.Helper()
	msg, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-r7-app",
		ExternalID:  fmt.Sprintf("r7-head-%d", nonHeadCount),
		Kind:        "note",
		Title:       "R7 Oversized Head",
		Content:     "head body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         msg.Message.EntityID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("TriageEntity: %v", err)
	}

	oldTS := domain.FormatUTC(oldTime)
	headSeq := nonHeadCount + 1
	raw, err := sql.Open("sqlite", svc.Paths().DBPath)
	if err != nil {
		t.Fatalf("sql.Open app db: %v", err)
	}
	defer func() { _ = raw.Close() }()

	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET observation_seq = ? WHERE id = ?", headSeq, msg.Message.ID); err != nil {
		_ = tx.Rollback()
		t.Fatalf("bump head observation_seq: %v", err)
	}
	stmt, err := tx.PrepareContext(
		ctx,
		`INSERT INTO messages (
			id, entity_id, source_id, external_id, kind, title, content, content_type,
			received_at, read_status, triage_status, triage_revision, labels_json,
			observation_seq, change, metadata_json
		) VALUES (?, ?, 'src-r7-app', ?, 'note', ?, ?, 'plain', ?, 'read', 'archived', 1, '[]', ?, 'updated', '{}')`,
	)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("prepare hist insert: %v", err)
	}
	for seq := 1; seq <= nonHeadCount; seq++ {
		id := fmt.Sprintf("r7-app-hist-%s-%06d", msg.Message.EntityID, seq)
		ext := fmt.Sprintf("r7-app-ext-%s-%06d", msg.Message.EntityID, seq)
		if _, err := stmt.ExecContext(ctx, id, msg.Message.EntityID, ext, fmt.Sprintf("Hist #%d", seq), fmt.Sprintf("Body #%d", seq), oldTS, seq); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("insert hist %d: %v", seq, err)
		}
	}
	_ = stmt.Close()
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE entities SET observation_seq = ?, last_activity_at = ?, updated_at = ?, triaged_at = ? WHERE id = ?`,
		headSeq, oldTS, oldTS, oldTS, msg.Message.EntityID,
	); err != nil {
		_ = tx.Rollback()
		t.Fatalf("update entity timestamps: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}
	return msg.Message.EntityID, msg.Message.ID
}

func TestAppServiceRetentionMessagesOnlyNotifyBatchCapAutoAndPartialCancel(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Subtest 1: Reached 20-batch cap with EntitiesDeleted==0 && MessagesDeleted==20000 -> MUST notify OnRetentionPruned.
	t.Run("batch_cap_20_messages_only_notifies", func(t *testing.T) {
		clk := &controllableClock{now: base}
		svc, err := NewAppService(ctx, Options{
			Paths:                PathOptions{DataDir: t.TempDir()},
			Clock:                clk,
			SecretsOptions:       secrets.Options{Keychain: &memKeychain{data: make(map[string][]byte)}},
			Power:                &fakePower{},
			Autostart:            &fakeAutostart{},
			DisableKeepRunning:   true,
			DisableAutoRetention: true,
		})
		if err != nil {
			t.Fatalf("NewAppService: %v", err)
		}
		defer func() { _ = svc.Close() }()

		seedOversizedArchivedEntityInAppDB(t, ctx, svc, base, 20004)
		settings := domain.DefaultRetentionSettings()
		settings.EntityArchiveRetentionEnabled = true
		settings.EntityArchiveRetentionDays = 7
		if _, err := svc.UpdateRetentionSettings(ctx, settings); err != nil {
			t.Fatalf("UpdateRetentionSettings: %v", err)
		}
		clk.Set(base.Add(30 * 24 * time.Hour))

		var mu sync.Mutex
		var notified []domain.RetentionRunSummary
		unsub := svc.OnRetentionPruned(func(s domain.RetentionRunSummary) {
			mu.Lock()
			notified = append(notified, s)
			mu.Unlock()
		})
		defer unsub()

		summary, err := svc.RunRetentionNow(ctx)
		if err != nil {
			t.Fatalf("RunRetentionNow: %v", err)
		}
		if summary.EntitiesDeleted != 0 || summary.MessagesDeleted != 20000 || !summary.ReachedBatchCap {
			t.Fatalf("summary = %+v, want EntitiesDeleted=0 MessagesDeleted=20000 ReachedBatchCap=true", summary)
		}
		mu.Lock()
		got := append([]domain.RetentionRunSummary(nil), notified...)
		mu.Unlock()
		if len(got) != 1 || got[0].EntitiesDeleted != 0 || got[0].MessagesDeleted != 20000 {
			t.Fatalf("OnRetentionPruned = %+v, want 1 notification with MessagesDeleted=20000", got)
		}
	})

	// Subtest 2: Partial commit then cancel with EntitiesDeleted==0 && MessagesDeleted==1000 -> preserves summary & notifies.
	t.Run("partial_cancel_messages_only_notifies", func(t *testing.T) {
		clk := &controllableClock{now: base}
		svc, err := NewAppService(ctx, Options{
			Paths:                PathOptions{DataDir: t.TempDir()},
			Clock:                clk,
			SecretsOptions:       secrets.Options{Keychain: &memKeychain{data: make(map[string][]byte)}},
			Power:                &fakePower{},
			Autostart:            &fakeAutostart{},
			DisableKeepRunning:   true,
			DisableAutoRetention: true,
		})
		if err != nil {
			t.Fatalf("NewAppService: %v", err)
		}
		defer func() { _ = svc.Close() }()

		seedOversizedArchivedEntityInAppDB(t, ctx, svc, base, 1500)
		settings := domain.DefaultRetentionSettings()
		settings.EntityArchiveRetentionEnabled = true
		settings.EntityArchiveRetentionDays = 7
		if _, err := svc.UpdateRetentionSettings(ctx, settings); err != nil {
			t.Fatalf("UpdateRetentionSettings: %v", err)
		}
		clk.Set(base.Add(30 * 24 * time.Hour))

		var mu sync.Mutex
		var notified []domain.RetentionRunSummary
		unsub := svc.OnRetentionPruned(func(s domain.RetentionRunSummary) {
			mu.Lock()
			notified = append(notified, s)
			mu.Unlock()
		})
		defer unsub()

		runCtx, cancelRun := context.WithCancel(ctx)
		svc.retention.afterBatchFn = func(batch int) {
			if batch == 1 {
				cancelRun()
			}
		}
		defer func() { svc.retention.afterBatchFn = nil }()

		summary, err := svc.RunRetentionNow(runCtx)
		if err != context.Canceled {
			t.Fatalf("RunRetentionNow err = %v, want context.Canceled", err)
		}
		if summary.EntitiesDeleted != 0 || summary.MessagesDeleted != 1000 {
			t.Fatalf("partial summary = %+v, want EntitiesDeleted=0 MessagesDeleted=1000", summary)
		}
		mu.Lock()
		got := append([]domain.RetentionRunSummary(nil), notified...)
		mu.Unlock()
		if len(got) != 1 || got[0].EntitiesDeleted != 0 || got[0].MessagesDeleted != 1000 {
			t.Fatalf("OnRetentionPruned = %+v, want 1 notification with MessagesDeleted=1000", got)
		}
	})

	// Subtest 3: Auto cycle with EntitiesDeleted==0 && MessagesDeleted==1000 -> MUST notify OnRetentionPruned.
	t.Run("auto_cycle_messages_only_notifies", func(t *testing.T) {
		clk := &controllableClock{now: base}
		svc, err := NewAppService(ctx, Options{
			Paths:                PathOptions{DataDir: t.TempDir()},
			Clock:                clk,
			SecretsOptions:       secrets.Options{Keychain: &memKeychain{data: make(map[string][]byte)}},
			Power:                &fakePower{},
			Autostart:            &fakeAutostart{},
			DisableKeepRunning:   true,
			DisableAutoRetention: true,
		})
		if err != nil {
			t.Fatalf("NewAppService: %v", err)
		}
		defer func() { _ = svc.Close() }()

		seedOversizedArchivedEntityInAppDB(t, ctx, svc, base, 1500)
		settings := domain.DefaultRetentionSettings()
		settings.EntityArchiveRetentionEnabled = true
		settings.EntityArchiveRetentionDays = 7
		if _, err := svc.UpdateRetentionSettings(ctx, settings); err != nil {
			t.Fatalf("UpdateRetentionSettings: %v", err)
		}
		clk.Set(base.Add(30 * 24 * time.Hour))

		var mu sync.Mutex
		var notified []domain.RetentionRunSummary
		unsub := svc.OnRetentionPruned(func(s domain.RetentionRunSummary) {
			mu.Lock()
			notified = append(notified, s)
			mu.Unlock()
		})
		defer unsub()

		svc.retention.maxBatches = 1
		svc.retention.runAutoCycle()

		mu.Lock()
		got := append([]domain.RetentionRunSummary(nil), notified...)
		mu.Unlock()
		if len(got) != 1 || got[0].EntitiesDeleted != 0 || got[0].MessagesDeleted != 1000 {
			t.Fatalf("auto OnRetentionPruned = %+v, want 1 notification with MessagesDeleted=1000", got)
		}
	})
}
