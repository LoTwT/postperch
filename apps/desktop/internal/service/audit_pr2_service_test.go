package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

type blockingLeaseStore struct {
	entered chan struct{}
	release chan struct{}
	done    atomic.Bool
}

func (s *blockingLeaseStore) NextLeaseExpiration(_ context.Context) (*time.Time, error) {
	return nil, nil
}

func (s *blockingLeaseStore) RecoverExpiredLeases(ctx context.Context) (domain.RecoverExpiredLeasesOutput, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		// Simulate store query finishing shortly after cancellation.
		time.Sleep(10 * time.Millisecond)
	}
	s.done.Store(true)
	return domain.RecoverExpiredLeasesOutput{}, nil
}

// TestAuditPR2_P1_16_LeaseTimerOnResumeTrackedByWait verifies P1-16:
// Stop() + Wait() blocks until a concurrent synchronous OnResume() call finishes accessing store.
func TestAuditPR2_P1_16_LeaseTimerOnResumeTrackedByWait(t *testing.T) {
	ls := &blockingLeaseStore{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	timer := NewNextDeadlineTimer(NextDeadlineTimerOptions{
		Store: ls,
	})

	resumeDone := make(chan struct{})
	go func() {
		defer close(resumeDone)
		timer.OnResume()
	}()

	select {
	case <-ls.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnResume to enter RecoverExpiredLeases")
	}

	timer.Stop()
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		timer.Wait()
	}()

	select {
	case <-waitDone:
		if !ls.done.Load() {
			t.Fatal("Wait() returned before synchronous OnResume() finished accessing store")
		}
	case <-time.After(2 * time.Second):
		close(ls.release)
		t.Fatal("timed out waiting for Stop()+Wait() after OnResume()")
	}
	<-resumeDone
}

// TestAuditPR2_P1_16_EventBusConcurrentPublishNotifyWaitClose verifies P1-16 & P1-17:
//   - Concurrent PublishEvents / NotifyResourceURIs / Wait / Close never panic with WaitGroup reuse.
//   - NotifyResourceURIs deduplicates and fans out non-persisted URI notifications.
func TestAuditPR2_P1_16_EventBusConcurrentPublishNotifyWaitClose(t *testing.T) {
	bus := NewResourceEventBus()
	var uriHits atomic.Int64
	var eventHits atomic.Int64

	bus.SubscribeAsync(domain.ResourceURIInbox, func(uri string) {
		if uri == domain.ResourceURIInbox {
			uriHits.Add(1)
		}
		time.Sleep(time.Millisecond)
	})
	bus.SubscribeEventsAsync(func(_ []domain.DomainEvent) {
		eventHits.Add(1)
		time.Sleep(time.Millisecond)
	})

	// Deduplicated NotifyResourceURIs should invoke listener once per call.
	bus.NotifyResourceURIs(domain.ResourceURIInbox, domain.ResourceURIInbox, "")
	bus.Wait()
	if got := uriHits.Load(); got != 1 {
		t.Fatalf("NotifyResourceURIs hits = %d, want 1", got)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				bus.PublishEvents([]domain.DomainEvent{
					{Seq: int64(j + 1), Type: domain.EventMessageReceived, EntityID: "e1", SourceID: "s1"},
				})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				bus.NotifyResourceURIs(domain.ResourceURIInbox)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				bus.Wait()
			}
		}()
	}

	time.Sleep(5 * time.Millisecond)
	bus.Close()
	wg.Wait()

	// Post-Close notifications must be dropped cleanly without spawning goroutines.
	before := uriHits.Load()
	bus.NotifyResourceURIs(domain.ResourceURIInbox)
	bus.Wait()
	if after := uriHits.Load(); after != before {
		t.Fatalf("NotifyResourceURIs after Close still fired (%d -> %d)", before, after)
	}
}
