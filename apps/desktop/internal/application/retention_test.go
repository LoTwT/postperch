package application

import (
	"context"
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
