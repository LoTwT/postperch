package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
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

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeTimerEntry struct {
	id        int
	delay     time.Duration
	fn        func()
	cancelled bool
	fired     bool
}

type fakeTimerHandle struct {
	sched *fakeScheduler
	entry *fakeTimerEntry
}

func (h *fakeTimerHandle) Stop() bool {
	h.sched.mu.Lock()
	defer h.sched.mu.Unlock()
	if h.entry.cancelled || h.entry.fired {
		return false
	}
	h.entry.cancelled = true
	return true
}

type fakeScheduler struct {
	mu      sync.Mutex
	nextID  int
	entries []*fakeTimerEntry
}

func (s *fakeScheduler) AfterFunc(d time.Duration, fn func()) TimerHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	entry := &fakeTimerEntry{
		id:    s.nextID,
		delay: d,
		fn:    fn,
	}
	s.entries = append(s.entries, entry)
	return &fakeTimerHandle{sched: s, entry: entry}
}

func (s *fakeScheduler) activeEntries() []*fakeTimerEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var active []*fakeTimerEntry
	for _, e := range s.entries {
		if !e.cancelled && !e.fired {
			active = append(active, e)
		}
	}
	return active
}

func (s *fakeScheduler) allDelays() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]time.Duration, len(s.entries))
	for i, e := range s.entries {
		out[i] = e.delay
	}
	return out
}

func (s *fakeScheduler) fireLatestActive(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	var target *fakeTimerEntry
	for i := len(s.entries) - 1; i >= 0; i-- {
		e := s.entries[i]
		if !e.cancelled && !e.fired {
			target = e
			e.fired = true
			break
		}
	}
	s.mu.Unlock()
	if target == nil {
		t.Fatalf("no active timer to fire")
	}
	target.fn()
}

// dispatchLatestActiveGated marks the active timer fired (so handle.Stop() returns false)
// and launches its callback in a goroutine that blocks on release before entering fn.
func (s *fakeScheduler) dispatchLatestActiveGated(t *testing.T) (release chan struct{}, entered chan struct{}, done chan struct{}) {
	t.Helper()
	s.mu.Lock()
	var target *fakeTimerEntry
	for i := len(s.entries) - 1; i >= 0; i-- {
		e := s.entries[i]
		if !e.cancelled && !e.fired {
			target = e
			e.fired = true
			break
		}
	}
	s.mu.Unlock()
	if target == nil {
		t.Fatalf("no active timer to dispatch")
	}
	release = make(chan struct{})
	entered = make(chan struct{})
	done = make(chan struct{})
	go func(fn func()) {
		defer close(done)
		<-release
		close(entered)
		fn()
	}(target.fn)
	return release, entered, done
}

func openServiceTestStore(t *testing.T, clock domain.Clock, leaseTTL time.Duration) *store.SQLiteStore {
	t.Helper()
	st, err := store.Open(context.Background(), store.Options{
		DBPath:   filepath.Join(t.TempDir(), "service.sqlite"),
		Clock:    clock,
		LeaseTTL: leaseTTL,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return st
}

func TestResourceEventBusPostCommitLockReleaseAndPanicIsolation(t *testing.T) {
	clock := newStepClock(time.Date(2026, 4, 2, 14, 0, 0, 0, time.UTC))
	st := openServiceTestStore(t, clock, 30*time.Second)
	ctx := context.Background()

	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-bus",
		PluginInstanceID: "plug-bus",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      2,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}

	var (
		panicsMu     sync.Mutex
		panicRecords []string
	)
	// Diagnostic panic handler itself panics on the first invocation to prove secondary panic isolation.
	var panicCalls atomic.Int32
	bus := NewResourceEventBus(WithPanicHandler(func(uri string, recovered any) {
		panicsMu.Lock()
		panicRecords = append(panicRecords, fmt.Sprintf("%s:%v", uri, recovered))
		panicsMu.Unlock()
		if panicCalls.Add(1) == 1 {
			panic("diagnostic-callback-boom")
		}
	}))
	detach := bus.AttachStore(st)
	defer detach()

	var (
		reentrantErrCh   = make(chan error, 1)
		reentrantWriteOK atomic.Bool
		syncURIsMu       sync.Mutex
		syncURIs         []string
		asyncURIsMu      sync.Mutex
		asyncURIs        []string
	)

	// Sync listener 1: re-entrantly reads message AND writes a delivery -> would deadlock if writeMu were held!
	unsubReentrant := bus.Subscribe(domain.ResourceURIInbox, func(uri string) {
		syncURIsMu.Lock()
		syncURIs = append(syncURIs, "reentrant:"+uri)
		syncURIsMu.Unlock()

		listed, err := st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(10)})
		if err != nil {
			reentrantErrCh <- fmt.Errorf("reentrant MessageList: %w", err)
			return
		}
		if len(listed.Messages) == 0 {
			reentrantErrCh <- errors.New("reentrant MessageList returned 0 messages after commit")
			return
		}
		if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: listed.Messages[0].ID,
			TargetID:  "tgt-bus",
			RequestID: "reentrant-del-" + listed.Messages[0].ID,
		}); err != nil {
			reentrantErrCh <- fmt.Errorf("reentrant DeliveryCreate: %w", err)
			return
		}
		reentrantWriteOK.Store(true)
	})
	defer unsubReentrant()

	// Sync listener 2: panics on postperch://events -> must NOT block subsequent listeners.
	unsubSyncPanic := bus.Subscribe(domain.ResourceURIEvents, func(string) {
		panic("sync-listener-boom")
	})
	defer unsubSyncPanic()

	// Async listener 1: panics inside its own goroutine -> must NOT crash the process!
	unsubAsyncPanic := bus.SubscribeAsync(domain.ResourceURIEvents, func(string) {
		panic("async-listener-boom")
	})
	defer unsubAsyncPanic()

	// Sync listener 3 & Async listener 2: must still receive events cleanly!
	unsubSyncOK := bus.Subscribe(domain.ResourceURIEvents, func(uri string) {
		syncURIsMu.Lock()
		syncURIs = append(syncURIs, "ok:"+uri)
		syncURIsMu.Unlock()
	})
	defer unsubSyncOK()

	targetPendingURI := domain.BuildTargetPendingURI("tgt-bus")
	unsubAsyncOK := bus.SubscribeAsync(targetPendingURI, func(uri string) {
		asyncURIsMu.Lock()
		asyncURIs = append(asyncURIs, uri)
		asyncURIsMu.Unlock()
	})
	defer unsubAsyncOK()

	// Execute MessageCreate in a goroutine with timeout (F18) to detect any deadlock deterministically.
	done := make(chan error, 1)
	go func() {
		_, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-bus",
			ExternalID:  "ext-bus-1",
			Kind:        "note",
			Title:       "Bus Test",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		})
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("MessageCreate failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("deadlock detected during post-commit EventBus dispatch")
	}

	bus.Wait()

	select {
	case err := <-reentrantErrCh:
		t.Fatalf("re-entrant listener error: %v", err)
	default:
	}

	if !reentrantWriteOK.Load() {
		t.Fatalf("expected re-entrant DeliveryCreate inside inbox listener to succeed")
	}

	syncURIsMu.Lock()
	gotSync := slices.Clone(syncURIs)
	syncURIsMu.Unlock()
	if !slices.Contains(gotSync, "ok:"+domain.ResourceURIEvents) {
		t.Fatalf("sync listener after panicking listener did not receive events: %v", gotSync)
	}

	asyncURIsMu.Lock()
	gotAsync := slices.Clone(asyncURIs)
	asyncURIsMu.Unlock()
	if !slices.Equal(gotAsync, []string{targetPendingURI}) {
		t.Fatalf("async target pending URIs = %v, want [%s]", gotAsync, targetPendingURI)
	}

	panicsMu.Lock()
	gotPanics := slices.Clone(panicRecords)
	panicsMu.Unlock()
	if len(gotPanics) < 2 {
		t.Fatalf("expected both sync and async panics to be recovered, got %v", gotPanics)
	}

	// Verify URI deduplication within a single event batch.
	var dedupCount atomic.Int32
	unsubDedup := bus.Subscribe(domain.ResourceURIInbox, func(string) {
		dedupCount.Add(1)
	})
	defer unsubDedup()
	bus.PublishEvents([]domain.DomainEvent{
		{Seq: 100, Type: domain.EventMessageReceived},
		{Seq: 101, Type: domain.EventMessageTriaged},
		{Seq: 102, Type: domain.EventMessageReadChanged},
	})
	bus.Wait()
	if dedupCount.Load() != 1 {
		t.Fatalf("expected deduplicated inbox notification count=1 for 3 message events, got %d", dedupCount.Load())
	}
}

type faultLeaseStore struct {
	mu           sync.Mutex
	failuresLeft int
	nextCalls    int
	recoverCalls int
	delegate     LeaseStore
}

func (f *faultLeaseStore) NextLeaseExpiration(ctx context.Context) (*time.Time, error) {
	f.mu.Lock()
	f.nextCalls++
	if f.failuresLeft > 0 {
		f.failuresLeft--
		f.mu.Unlock()
		return nil, errors.New("simulated db busy")
	}
	f.mu.Unlock()
	return f.delegate.NextLeaseExpiration(ctx)
}

func (f *faultLeaseStore) RecoverExpiredLeases(ctx context.Context) (domain.RecoverExpiredLeasesOutput, error) {
	f.mu.Lock()
	f.recoverCalls++
	if f.failuresLeft > 0 {
		f.failuresLeft--
		f.mu.Unlock()
		return domain.RecoverExpiredLeasesOutput{}, errors.New("simulated db busy")
	}
	f.mu.Unlock()
	return f.delegate.RecoverExpiredLeases(ctx)
}

func TestNextDeadlineTimerDeterministicClampingBackoffAndOnResume(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 15, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openServiceTestStore(t, clock, 10*time.Second)
	ctx := context.Background()

	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-timer",
		PluginInstanceID: "plug-timer",
		Idempotency:      domain.TargetIdempotencyUnknown,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-timer",
		ExternalID:  "ext-timer-1",
		Kind:        "note",
		Title:       "Timer",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	sched := &fakeScheduler{}
	timer := NewNextDeadlineTimer(NextDeadlineTimerOptions{
		Store:     st,
		Clock:     clock,
		Scheduler: sched,
		MaxDelay:  1 * time.Hour,
	})
	defer timer.Stop()
	detach := timer.AttachStore(st)
	defer detach()

	// 1. No claimed deliveries -> 0 timers armed (0 wakeups).
	timer.Start()
	if active := sched.activeEntries(); len(active) != 0 {
		t.Fatalf("expected 0 active timers with no claimed rows, got %d", len(active))
	}

	// 2. Claim d1 with 10s lease and d2 with 25s lease -> single timer armed for earliest (10s).
	d1, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-timer",
		RequestID: "req-timer-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d1: %v", err)
	}
	clock.Advance(time.Millisecond)
	d2, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-timer",
		RequestID: "req-timer-2",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d2: %v", err)
	}

	c1, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-timer", LeaseTTL: 10 * time.Second})
	if err != nil || c1.Delivery == nil || c1.Delivery.ID != d1.Delivery.ID {
		t.Fatalf("claim d1: (%+v, %v), want %s", c1, err, d1.Delivery.ID)
	}
	c2, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-timer", LeaseTTL: 25 * time.Second})
	if err != nil || c2.Delivery == nil || c2.Delivery.ID != d2.Delivery.ID {
		t.Fatalf("claim d2: (%+v, %v), want %s", c2, err, d2.Delivery.ID)
	}

	active := sched.activeEntries()
	if len(active) != 1 || active[0].delay != 10*time.Second {
		t.Fatalf("active timers = %+v, want single 10s timer", active)
	}

	// Advance clock by 10s and fire timer -> d1 settled by timer itself (verified via read-only EventList
	// before DeliveryGet so lazy settlement cannot mask timer bugs), and single timer re-armed for d2 (15s).
	clock.Advance(10 * time.Second)
	sched.fireLatestActive(t)

	evAfterD1, err := st.EventList(ctx, domain.EventListInput{
		AfterSeq: 0,
		Types:    []domain.EventType{domain.EventDeliveryUnknown},
	})
	if err != nil {
		t.Fatalf("EventList after timer fired: %v", err)
	}
	if len(evAfterD1.Events) != 1 || evAfterD1.Events[0].EntityID != d1.Delivery.ID {
		t.Fatalf("timer did not settle d1: unknown events = %+v, want [%s]", evAfterD1.Events, d1.Delivery.ID)
	}
	got1, err := st.DeliveryGet(ctx, d1.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet d1: %v", err)
	}
	if got1.Status != domain.DeliveryStatusUnknown {
		t.Fatalf("d1 status = %q, want unknown after timer fired", got1.Status)
	}
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != 15*time.Second {
		t.Fatalf("after d1 settled, active timers = %+v, want single 15s timer for d2", active)
	}

	// 3. Simulate sleep past d2's deadline (advance +20s) and invoke OnResume() ->
	//    immediately settles d2 (verified via read-only EventList) and disarms timer (0 active timers!).
	clock.Advance(20 * time.Second)
	timer.OnResume()

	evAfterD2, err := st.EventList(ctx, domain.EventListInput{
		AfterSeq: 0,
		Types:    []domain.EventType{domain.EventDeliveryUnknown},
	})
	if err != nil {
		t.Fatalf("EventList after OnResume: %v", err)
	}
	if len(evAfterD2.Events) != 2 || evAfterD2.Events[1].EntityID != d2.Delivery.ID {
		t.Fatalf("OnResume did not settle d2: unknown events = %+v", evAfterD2.Events)
	}
	got2, err := st.DeliveryGet(ctx, d2.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet d2: %v", err)
	}
	if got2.Status != domain.DeliveryStatusUnknown {
		t.Fatalf("d2 status = %q, want unknown after OnResume", got2.Status)
	}
	if active := sched.activeEntries(); len(active) != 0 {
		t.Fatalf("expected 0 active timers after all leases settled, got %d", len(active))
	}

	// 4. Verify MaxDelay clamping for long lease (3h > MaxDelay=1h -> clamps to 1h, early wake re-arms).
	d3, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-timer",
		RequestID: "req-timer-long",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate d3: %v", err)
	}
	if _, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-timer", LeaseTTL: 3 * time.Hour}); err != nil {
		t.Fatalf("claim d3: %v", err)
	}
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != time.Hour {
		t.Fatalf("long lease timer = %+v, want clamped 1h", active)
	}
	// Fire after 1h (still 2h before deadline): must NOT settle d3, must re-arm for another 1h.
	clock.Advance(time.Hour)
	sched.fireLatestActive(t)
	got3, err := st.DeliveryGet(ctx, d3.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet d3 after clamped tick: %v", err)
	}
	if got3.Status != domain.DeliveryStatusClaimed {
		t.Fatalf("d3 settled prematurely on clamped tick: %+v", got3)
	}

	// 4b. Verify MinDelay clamping (deadline <= now during NotifyDeliveryChanged clamps to 1ms,
	//     and firing that 1ms timer settles d3).
	clock.Advance(3 * time.Hour)
	timer.NotifyDeliveryChanged()
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != DefaultMinTimerDelay {
		t.Fatalf("overdue lease timer = %+v, want clamped %v", active, DefaultMinTimerDelay)
	}
	sched.fireLatestActive(t)
	evAfterD3, err := st.EventList(ctx, domain.EventListInput{
		AfterSeq: 0,
		Types:    []domain.EventType{domain.EventDeliveryUnknown},
	})
	if err != nil {
		t.Fatalf("EventList after min-delay fire: %v", err)
	}
	if len(evAfterD3.Events) != 3 || evAfterD3.Events[2].EntityID != d3.Delivery.ID {
		t.Fatalf("min-delay timer did not settle d3: unknown events = %+v", evAfterD3.Events)
	}
	if active := sched.activeEntries(); len(active) != 0 {
		t.Fatalf("expected 0 active timers after d3 settled, got %d", len(active))
	}

	// 5. Exponential backoff 1s -> 2s -> 4s -> 8s -> 16s -> 30s -> 30s, then reset after success.
	faultSched := &fakeScheduler{}
	faultStore := &faultLeaseStore{
		failuresLeft: 7,
		delegate:     st,
	}
	var errCount atomic.Int32
	faultTimer := NewNextDeadlineTimer(NextDeadlineTimerOptions{
		Store:           faultStore,
		Clock:           clock,
		Scheduler:       faultSched,
		RetryBackoff:    1 * time.Second,
		MaxRetryBackoff: 30 * time.Second,
		OnError: func(error) {
			errCount.Add(1)
		},
	})
	defer faultTimer.Stop()

	faultTimer.NotifyDeliveryChanged() // fail #1 -> 1s
	for range 6 {
		faultSched.fireLatestActive(t) // fail #2..#7 -> 2s, 4s, 8s, 16s, 30s, 30s
	}
	wantBackoffs := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	if got := faultSched.allDelays(); !slices.Equal(got, wantBackoffs) {
		t.Fatalf("backoff delays = %v, want %v", got, wantBackoffs)
	}
	if errCount.Load() != 7 {
		t.Fatalf("OnError count = %d, want 7", errCount.Load())
	}

	// Next firing succeeds (failuresLeft == 0) and resets consecutiveErrors; next error starts at 1s again.
	faultSched.fireLatestActive(t)
	faultStore.mu.Lock()
	faultStore.failuresLeft = 1
	faultStore.mu.Unlock()
	faultTimer.NotifyDeliveryChanged()
	delays := faultSched.allDelays()
	if delays[len(delays)-1] != 1*time.Second {
		t.Fatalf("backoff did not reset to 1s after recovery: delays=%v", delays)
	}
}

func TestNextDeadlineTimerConcurrentWithLazyReadsNoDuplicateSettlement(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 16, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openServiceTestStore(t, clock, 5*time.Second)
	ctx := context.Background()

	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-race",
		PluginInstanceID: "plug-race",
		Idempotency:      domain.TargetIdempotencyUnknown,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-race",
		ExternalID:  "ext-race",
		Kind:        "note",
		Title:       "Race",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-race",
		RequestID: "req-race",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	if _, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-race"}); err != nil {
		t.Fatalf("DeliveryClaim: %v", err)
	}

	bus := NewResourceEventBus()
	detachBus := bus.AttachStore(st)
	defer detachBus()

	var (
		unknownEventsMu sync.Mutex
		unknownEvents   []domain.DomainEvent
	)
	unsubEvents := bus.SubscribeEvents(func(events []domain.DomainEvent) {
		unknownEventsMu.Lock()
		for _, ev := range events {
			if ev.Type == domain.EventDeliveryUnknown {
				unknownEvents = append(unknownEvents, ev)
			}
		}
		unknownEventsMu.Unlock()
	})
	defer unsubEvents()

	timer := NewNextDeadlineTimer(NextDeadlineTimerOptions{
		Store: st,
		Clock: clock,
	})
	defer func() {
		timer.Stop()
		timer.Wait()
	}()
	detachTimer := timer.AttachStore(st)
	defer detachTimer()

	// Expire the lease, then race OnResume + DeliveryGet + MessageGet + DeliveryList concurrently.
	// Per F18, child goroutines never call t.Fatalf; all errors return via errCh.
	clock.Advance(10 * time.Second)

	const contenders = 8
	start := make(chan struct{})
	errCh := make(chan error, contenders)

	for i := range contenders {
		go func(idx int) {
			<-start
			switch idx % 4 {
			case 0:
				timer.OnResume()
				errCh <- nil
			case 1:
				got, err := st.DeliveryGet(ctx, delOut.Delivery.ID)
				if err != nil {
					errCh <- fmt.Errorf("DeliveryGet: %w", err)
					return
				}
				if got.Status != domain.DeliveryStatusUnknown {
					errCh <- fmt.Errorf("DeliveryGet status=%q, want unknown", got.Status)
					return
				}
				errCh <- nil
			case 2:
				got, err := st.MessageGet(ctx, msgOut.Message.ID)
				if err != nil {
					errCh <- fmt.Errorf("MessageGet: %w", err)
					return
				}
				// MessageGet is a pure WAL read (never settles leases), so racing against
				// OnResume/DeliveryGet/DeliveryList may observe either pre-settle claimed
				// or post-settle unknown without error or blocking.
				if len(got.Deliveries) != 1 || (got.Deliveries[0].Status != domain.DeliveryStatusClaimed && got.Deliveries[0].Status != domain.DeliveryStatusUnknown) {
					errCh <- fmt.Errorf("MessageGet deliveries=%+v, want 1 claimed or unknown", got.Deliveries)
					return
				}
				errCh <- nil
			case 3:
				got, err := st.DeliveryList(ctx, domain.DeliveryListInput{TargetID: domain.Ptr("tgt-race")})
				if err != nil {
					errCh <- fmt.Errorf("DeliveryList: %w", err)
					return
				}
				if len(got.Deliveries) != 1 || got.Deliveries[0].Status != domain.DeliveryStatusUnknown {
					errCh <- fmt.Errorf("DeliveryList deliveries=%+v, want 1 unknown", got.Deliveries)
					return
				}
				errCh <- nil
			}
		}(i)
	}
	close(start)

	deadline := time.After(5 * time.Second)
	for range contenders {
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("concurrent contender failed: %v", err)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for concurrent settlement contenders")
		}
	}

	// After all contenders finish, pure-read MessageGet must observe the settled unknown delivery.
	finalMsg, err := st.MessageGet(ctx, msgOut.Message.ID)
	if err != nil {
		t.Fatalf("final MessageGet: %v", err)
	}
	if len(finalMsg.Deliveries) != 1 || finalMsg.Deliveries[0].Status != domain.DeliveryStatusUnknown {
		t.Fatalf("final MessageGet deliveries=%+v, want 1 unknown", finalMsg.Deliveries)
	}

	// Verify strictly ONE delivery.unknown event in the database and in EventBus broadcasts.
	evOut, err := st.EventList(ctx, domain.EventListInput{
		AfterSeq: 0,
		Types:    []domain.EventType{domain.EventDeliveryUnknown},
	})
	if err != nil {
		t.Fatalf("EventList(delivery.unknown): %v", err)
	}
	if len(evOut.Events) != 1 {
		t.Fatalf("persisted delivery.unknown events = %d, want 1", len(evOut.Events))
	}
	var payload map[string]any
	if err := json.Unmarshal(evOut.Events[0].Payload, &payload); err != nil {
		t.Fatalf("unmarshal delivery.unknown payload: %v", err)
	}
	if payload["finalized_by"] != string(domain.FinalizedByLeaseExpired) {
		t.Fatalf("event finalized_by = %v, want lease_expired", payload["finalized_by"])
	}

	unknownEventsMu.Lock()
	broadcastCount := len(unknownEvents)
	unknownEventsMu.Unlock()
	if broadcastCount != 1 {
		t.Fatalf("EventBus delivery.unknown broadcast count = %d, want 1", broadcastCount)
	}
}

type splitFaultLeaseStore struct {
	mu                  sync.Mutex
	recoverFailuresLeft int
	nextCalls           int
	recoverCalls        int
	delegate            LeaseStore
}

func (f *splitFaultLeaseStore) NextLeaseExpiration(ctx context.Context) (*time.Time, error) {
	f.mu.Lock()
	f.nextCalls++
	f.mu.Unlock()
	return f.delegate.NextLeaseExpiration(ctx)
}

func (f *splitFaultLeaseStore) RecoverExpiredLeases(ctx context.Context) (domain.RecoverExpiredLeasesOutput, error) {
	f.mu.Lock()
	f.recoverCalls++
	if f.recoverFailuresLeft > 0 {
		f.recoverFailuresLeft--
		f.mu.Unlock()
		return domain.RecoverExpiredLeasesOutput{}, errors.New("simulated recover write failure")
	}
	f.mu.Unlock()
	return f.delegate.RecoverExpiredLeases(ctx)
}

func TestNextDeadlineTimerPreservesRecoveryBackoffAcrossDeliveryNotifications(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 17, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openServiceTestStore(t, clock, 5*time.Second)
	ctx := context.Background()

	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-r3",
		PluginInstanceID: "plug-r3",
		Idempotency:      domain.TargetIdempotencyUnknown,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-r3",
		ExternalID:  "ext-r3",
		Kind:        "note",
		Title:       "R3",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-r3",
		RequestID: "req-r3-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	if _, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-r3", LeaseTTL: 5 * time.Second}); err != nil {
		t.Fatalf("DeliveryClaim: %v", err)
	}

	// Expire the lease so NextLeaseExpiration returns an already-overdue deadline while RecoverExpiredLeases fails.
	clock.Advance(10 * time.Second)

	sched := &fakeScheduler{}
	faultStore := &splitFaultLeaseStore{
		recoverFailuresLeft: 3,
		delegate:            st,
	}
	var errCount atomic.Int32
	timer := NewNextDeadlineTimer(NextDeadlineTimerOptions{
		Store:           faultStore,
		Clock:           clock,
		Scheduler:       sched,
		RetryBackoff:    1 * time.Second,
		MaxRetryBackoff: 30 * time.Second,
		OnError: func(error) {
			errCount.Add(1)
		},
	})
	defer func() {
		timer.Stop()
		timer.Wait()
	}()

	// Attempt #1 fails -> arms 1s recovery backoff.
	timer.OnResume()
	active := sched.activeEntries()
	if len(active) != 1 || active[0].delay != 1*time.Second {
		t.Fatalf("after failure #1 active timers = %+v, want single 1s backoff", active)
	}

	// Ordinary NotifyDeliveryChanged() calls MUST NOT reset consecutiveErrors or compress backoff to 1ms!
	timer.NotifyDeliveryChanged()
	timer.NotifyDeliveryChanged()
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != 1*time.Second {
		t.Fatalf("NotifyDeliveryChanged bypassed 1s backoff: active = %+v", active)
	}

	// Backoff attempt #2 fails -> arms 2s backoff; interleaved NotifyDeliveryChanged still preserves 2s!
	sched.fireLatestActive(t)
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != 2*time.Second {
		t.Fatalf("after failure #2 active timers = %+v, want single 2s backoff", active)
	}
	timer.NotifyDeliveryChanged()
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != 2*time.Second {
		t.Fatalf("NotifyDeliveryChanged bypassed 2s backoff: active = %+v", active)
	}

	// Backoff attempt #3 fails -> arms 4s backoff.
	sched.fireLatestActive(t)
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != 4*time.Second {
		t.Fatalf("after failure #3 active timers = %+v, want single 4s backoff", active)
	}

	// Backoff attempt #4 succeeds -> settles expired delivery, resets backoff, disarms (0 active timers).
	sched.fireLatestActive(t)
	if active := sched.activeEntries(); len(active) != 0 {
		t.Fatalf("expected 0 active timers after recovery succeeded, got %+v", active)
	}
	evOut, err := st.EventList(ctx, domain.EventListInput{
		AfterSeq: 0,
		Types:    []domain.EventType{domain.EventDeliveryUnknown},
	})
	if err != nil {
		t.Fatalf("EventList after recovery: %v", err)
	}
	if len(evOut.Events) != 1 || evOut.Events[0].EntityID != delOut.Delivery.ID {
		t.Fatalf("recovery did not settle expired delivery: %+v", evOut.Events)
	}

	// Subsequent recovery failure MUST start fresh at 1s (not 8s), proving consecutiveErrors reset ONLY after real recovery.
	faultStore.mu.Lock()
	faultStore.recoverFailuresLeft = 1
	faultStore.mu.Unlock()
	timer.OnResume()
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != 1*time.Second {
		t.Fatalf("backoff did not reset to 1s after recovery success: active = %+v", active)
	}
	if errCount.Load() != 4 {
		t.Fatalf("OnError count = %d, want 4", errCount.Load())
	}
}

func TestNextDeadlineTimerStopWaitSynchronizesWithDispatchedCallback(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 18, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openServiceTestStore(t, clock, 10*time.Second)
	ctx := context.Background()

	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-r4",
		PluginInstanceID: "plug-r4",
		Idempotency:      domain.TargetIdempotencyUnknown,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-r4",
		ExternalID:  "ext-r4",
		Kind:        "note",
		Title:       "R4",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-r4",
		RequestID: "req-r4",
	}); err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	if _, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-r4", LeaseTTL: 10 * time.Second}); err != nil {
		t.Fatalf("DeliveryClaim: %v", err)
	}

	// Part 1: Stopping an UNFIRED armed timer pairs Stop()==true with Done() so Wait() returns immediately.
	schedCancel := &fakeScheduler{}
	timerCancel := NewNextDeadlineTimer(NextDeadlineTimerOptions{
		Store:     st,
		Clock:     clock,
		Scheduler: schedCancel,
	})
	timerCancel.NotifyDeliveryChanged()
	if len(schedCancel.activeEntries()) != 1 {
		t.Fatalf("expected 1 armed timer before Stop")
	}
	timerCancel.Stop()
	cancelWaitDone := make(chan struct{})
	go func() {
		timerCancel.Wait()
		close(cancelWaitDone)
	}()
	select {
	case <-cancelWaitDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Wait() blocked after stopping an unfired timer")
	}

	// Part 2: Callback has been dispatched (handle.Stop() returns false) but has NOT entered fn yet.
	// Stop(); Wait() MUST block until the dispatched callback actually executes and finishes!
	schedDispatched := &fakeScheduler{}
	timerDispatched := NewNextDeadlineTimer(NextDeadlineTimerOptions{
		Store:     st,
		Clock:     clock,
		Scheduler: schedDispatched,
	})
	timerDispatched.NotifyDeliveryChanged()
	if len(schedDispatched.activeEntries()) != 1 {
		t.Fatalf("expected 1 armed timer before dispatch")
	}

	clock.Advance(15 * time.Second)
	release, entered, cbDone := schedDispatched.dispatchLatestActiveGated(t)

	// Stop while callback is dispatched (fired=true -> handle.Stop()==false) and blocked before fn.
	timerDispatched.Stop()

	waitDone := make(chan struct{})
	go func() {
		timerDispatched.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
		close(release)
		t.Fatalf("Wait() returned prematurely before dispatched callback ran")
	case <-time.After(40 * time.Millisecond):
		// Expected: Wait() is still waiting on the dispatched callback's lifecycle count.
	}

	// Allow callback to enter and exit (it sees stopped==true and performs no settlement).
	close(release)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("dispatched callback did not enter")
	}
	select {
	case <-cbDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("dispatched callback did not finish")
	}
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Wait() did not unblock after dispatched callback finished")
	}

	// Verify stopped callback did NOT settle the delivery.
	evOut, err := st.EventList(ctx, domain.EventListInput{
		AfterSeq: 0,
		Types:    []domain.EventType{domain.EventDeliveryUnknown},
	})
	if err != nil {
		t.Fatalf("EventList after stopped callback: %v", err)
	}
	if len(evOut.Events) != 0 {
		t.Fatalf("stopped callback unexpectedly settled delivery: %+v", evOut.Events)
	}
}

func TestNextDeadlineTimerReentrantClaimDuringBackoffRecoveryArmsNewLease(t *testing.T) {
	baseTime := time.Date(2026, 4, 2, 19, 0, 0, 0, time.UTC)
	clock := newStepClock(baseTime)
	st := openServiceTestStore(t, clock, 10*time.Second)
	ctx := context.Background()

	if _, err := st.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-reclaim",
		PluginInstanceID: "plug-reclaim",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      3,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-reclaim",
		ExternalID:  "ext-reclaim",
		Kind:        "note",
		Title:       "Reentrant Backoff Reclaim",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-reclaim",
		RequestID: "req-reclaim",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	if _, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{
		TargetID: "tgt-reclaim",
		LeaseTTL: 10 * time.Second,
	}); err != nil {
		t.Fatalf("initial DeliveryClaim: %v", err)
	}

	// Expire the initial 10s lease.
	clock.Advance(15 * time.Second)

	sched := &fakeScheduler{}
	faultStore := &splitFaultLeaseStore{
		recoverFailuresLeft: 1,
		delegate:            st,
	}
	timer := NewNextDeadlineTimer(NextDeadlineTimerOptions{
		Store:           faultStore,
		Clock:           clock,
		Scheduler:       sched,
		RetryBackoff:    1 * time.Second,
		MaxRetryBackoff: 30 * time.Second,
	})
	defer func() {
		timer.Stop()
		timer.Wait()
	}()

	detachTimer := timer.AttachStore(st)
	defer detachTimer()

	// Synchronous post-commit listener: as soon as backoff recovery settles the expired lease
	// back to pending (while RecoverExpiredLeases has not yet returned to NextDeadlineTimer),
	// synchronously re-claim the delivery with a fresh 5s lease. That claim commits and triggers
	// timer.NotifyDeliveryChanged() while settling==true and backoffActive==true.
	var (
		reclaimedOnce atomic.Bool
		reclaimErrCh  = make(chan error, 1)
	)
	unsubReclaim := st.RegisterCommitHook(func(events []domain.DomainEvent) {
		for _, ev := range events {
			if ev.Type != domain.EventDeliveryPending {
				continue
			}
			var payload struct {
				Reason domain.PendingReason `json:"reason"`
			}
			if err := json.Unmarshal(ev.Payload, &payload); err != nil {
				reclaimErrCh <- fmt.Errorf("unmarshal delivery.pending payload: %w", err)
				return
			}
			if payload.Reason != domain.PendingReasonLeaseExpired {
				continue
			}
			if !reclaimedOnce.CompareAndSwap(false, true) {
				return
			}
			claimed, err := st.DeliveryClaim(ctx, domain.DeliveryClaimInput{
				TargetID: "tgt-reclaim",
				LeaseTTL: 5 * time.Second,
			})
			if err != nil {
				reclaimErrCh <- fmt.Errorf("re-entrant DeliveryClaim: %w", err)
				return
			}
			if claimed.Delivery == nil || claimed.Delivery.ID != delOut.Delivery.ID {
				reclaimErrCh <- fmt.Errorf("re-entrant DeliveryClaim returned %+v, want %s", claimed.Delivery, delOut.Delivery.ID)
				return
			}
		}
	})
	defer unsubReclaim()

	// Step 1: OnResume fails RecoverExpiredLeases #1 -> enters recovery backoff (1s timer).
	timer.OnResume()
	active := sched.activeEntries()
	if len(active) != 1 || active[0].delay != 1*time.Second {
		t.Fatalf("after initial recover failure, active timers = %+v, want single 1s backoff", active)
	}

	// Step 2: Backoff timer fires -> RecoverExpiredLeases succeeds, commit hook synchronously
	// re-claims a 5s lease before RecoverExpiredLeases returns NextLeaseExpires==nil.
	sched.fireLatestActive(t)

	select {
	case err := <-reclaimErrCh:
		t.Fatalf("re-entrant claim hook error: %v", err)
	default:
	}
	if !reclaimedOnce.Load() {
		t.Fatalf("expected re-entrant claim hook to run during backoff recovery")
	}

	// Step 3: Timer MUST have re-queried NextLeaseExpiration and armed exactly 1 alarm for 5s!
	active = sched.activeEntries()
	if len(active) != 1 || active[0].delay != 5*time.Second {
		t.Fatalf("active timers after re-entrant claim during backoff recovery = %+v, want single 5s timer", active)
	}

	// Verify firing that 5s timer at +5s settles the newly claimed attempt cleanly.
	clock.Advance(5 * time.Second)
	sched.fireLatestActive(t)
	got, err := st.DeliveryGet(ctx, delOut.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet after 5s timer fired: %v", err)
	}
	if got.Status != domain.DeliveryStatusPending || got.AttemptCount != 2 {
		t.Fatalf("delivery after 5s timer fired = %+v, want pending(attempt=2)", got)
	}
	if active := sched.activeEntries(); len(active) != 0 {
		t.Fatalf("expected 0 active timers after second attempt settled, got %+v", active)
	}
}
