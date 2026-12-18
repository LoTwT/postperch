package service

import (
	"context"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

const (
	DefaultMinTimerDelay   = 1 * time.Millisecond
	DefaultMaxTimerDelay   = 2_147_483_647 * time.Millisecond
	DefaultRetryBackoff    = 1 * time.Second
	DefaultMaxRetryBackoff = 30 * time.Second
)

// TimerHandle represents an armed single-shot timer that can be cancelled.
type TimerHandle interface {
	Stop() bool
}

// TimerScheduler schedules single-shot callbacks; injectable for deterministic tests.
type TimerScheduler interface {
	AfterFunc(d time.Duration, fn func()) TimerHandle
}

// RealTimerScheduler uses Go's standard time.AfterFunc.
type RealTimerScheduler struct{}

func (RealTimerScheduler) AfterFunc(d time.Duration, fn func()) TimerHandle {
	return time.AfterFunc(d, fn)
}

// LeaseStore is the minimal store interface required by NextDeadlineTimer.
type LeaseStore interface {
	NextLeaseExpiration(ctx context.Context) (*time.Time, error)
	RecoverExpiredLeases(ctx context.Context) (domain.RecoverExpiredLeasesOutput, error)
}

// NextDeadlineTimerOptions configures NextDeadlineTimer.
type NextDeadlineTimerOptions struct {
	Store           LeaseStore
	Clock           domain.Clock
	Scheduler       TimerScheduler
	MinDelay        time.Duration
	MaxDelay        time.Duration
	RetryBackoff    time.Duration
	MaxRetryBackoff time.Duration
	OnError         func(err error)
}

// NextDeadlineTimer maintains a single global alarm targeting the earliest claimed delivery's
// lease_expires_at (0 wakeups when no claimed rows exist), with clamped delays, exponential
// backoff (1s..30s) on errors, and immediate wake-from-sleep recovery via OnResume().
type NextDeadlineTimer struct {
	store           LeaseStore
	clock           domain.Clock
	scheduler       TimerScheduler
	minDelay        time.Duration
	maxDelay        time.Duration
	retryBackoff    time.Duration
	maxRetryBackoff time.Duration
	onError         func(err error)

	ctx    context.Context
	cancel context.CancelFunc

	mu                sync.Mutex
	stopped           bool
	handle            TimerHandle
	armedGen          uint64
	consecutiveErrors int
	backoffActive     bool
	settling          bool
	reschedulePending bool
	resumePending     bool

	callbackWG sync.WaitGroup
}

// NewNextDeadlineTimer creates a single-alarm lease deadline monitor.
func NewNextDeadlineTimer(opts NextDeadlineTimerOptions) *NextDeadlineTimer {
	clock := opts.Clock
	if clock == nil {
		clock = domain.SystemClock{}
	}
	scheduler := opts.Scheduler
	if scheduler == nil {
		scheduler = RealTimerScheduler{}
	}
	minDelay := opts.MinDelay
	if minDelay <= 0 {
		minDelay = DefaultMinTimerDelay
	}
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = DefaultMaxTimerDelay
	}
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	retryBackoff := opts.RetryBackoff
	if retryBackoff <= 0 {
		retryBackoff = DefaultRetryBackoff
	}
	maxRetryBackoff := opts.MaxRetryBackoff
	if maxRetryBackoff <= 0 {
		maxRetryBackoff = DefaultMaxRetryBackoff
	}
	if maxRetryBackoff < retryBackoff {
		maxRetryBackoff = retryBackoff
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &NextDeadlineTimer{
		store:           opts.Store,
		clock:           clock,
		scheduler:       scheduler,
		minDelay:        minDelay,
		maxDelay:        maxDelay,
		retryBackoff:    retryBackoff,
		maxRetryBackoff: maxRetryBackoff,
		onError:         opts.OnError,
		ctx:             ctx,
		cancel:          cancel,
	}
}

// AttachStore registers a post-commit hook on st so any delivery state change recalculates the alarm.
func (t *NextDeadlineTimer) AttachStore(st *store.SQLiteStore) func() {
	if st == nil {
		return func() {}
	}
	return st.RegisterCommitHook(func(events []domain.DomainEvent) {
		for _, ev := range events {
			if domain.IsDeliveryEvent(ev.Type) {
				t.NotifyDeliveryChanged()
				return
			}
		}
	})
}

// Start performs an immediate startup recovery pass and arms the timer for the next active lease.
func (t *NextDeadlineTimer) Start() {
	t.OnResume()
}

// NotifyDeliveryChanged recalculates the earliest active lease deadline and arms or disarms the
// single timer. Safe to call re-entrantly from post-commit hooks without deadlocking.
func (t *NextDeadlineTimer) NotifyDeliveryChanged() {
	t.trigger(false)
}

// OnResume immediately recovers any leases that expired (e.g. while the host was asleep) and
// re-arms the timer for the next unexpired claimed delivery. Intended for mygo.Power.OnResume.
func (t *NextDeadlineTimer) OnResume() {
	t.trigger(true)
}

func (t *NextDeadlineTimer) trigger(settleNow bool) {
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return
	}
	// Check settling before backoffActive so notifications arriving during an active recovery
	// pass (e.g. a post-commit hook synchronously re-claiming a delivery with a fresh lease)
	// coalesce into reschedulePending instead of being dropped.
	if t.settling {
		t.reschedulePending = true
		if settleNow {
			t.resumePending = true
		}
		t.mu.Unlock()
		return
	}
	// Only ignore ordinary notifications while idle and waiting for a recovery backoff alarm.
	if !settleNow && t.backoffActive {
		t.mu.Unlock()
		return
	}
	t.settling = true
	t.callbackWG.Add(1)
	ctx := t.ctx
	t.mu.Unlock()

	defer t.callbackWG.Done()
	t.runLoop(ctx, settleNow)
}

func (t *NextDeadlineTimer) runLoop(ctx context.Context, settleNow bool) {
	for {
		if t.isStopped() {
			t.finishSettling()
			return
		}

		var (
			nextDeadline *time.Time
			err          error
		)
		if settleNow {
			var out domain.RecoverExpiredLeasesOutput
			out, err = t.store.RecoverExpiredLeases(ctx)
			nextDeadline = out.NextLeaseExpires
		} else {
			nextDeadline, err = t.store.NextLeaseExpiration(ctx)
		}
		if err != nil {
			if !t.isStopped() {
				t.reportError(err)
			}
			t.scheduleBackoffAndFinishSettling()
			return
		}

		t.mu.Lock()
		if t.stopped {
			t.stopTimerLocked()
			t.settling = false
			t.reschedulePending = false
			t.resumePending = false
			t.mu.Unlock()
			return
		}
		if settleNow {
			t.consecutiveErrors = 0
			t.backoffActive = false
		}
		if t.reschedulePending || t.resumePending {
			nextSettle := t.resumePending
			t.reschedulePending = false
			t.resumePending = false
			if !nextSettle && t.backoffActive {
				t.settling = false
				t.mu.Unlock()
				return
			}
			settleNow = nextSettle
			ctx = t.ctx
			t.mu.Unlock()
			continue
		}
		if !settleNow && t.backoffActive {
			t.settling = false
			t.mu.Unlock()
			return
		}
		t.armForDeadlineLocked(nextDeadline)
		t.settling = false
		t.mu.Unlock()
		return
	}
}

func (t *NextDeadlineTimer) armForDeadlineLocked(deadline *time.Time) {
	if t.stopped || deadline == nil {
		// Zero wakeups when stopped or when no claimed deliveries exist.
		t.stopTimerLocked()
		return
	}

	remaining := deadline.Sub(t.clock.Now())
	delay := clampDuration(remaining, t.minDelay, t.maxDelay)
	targetDeadline := *deadline
	t.armTimerLocked(delay, func(gen uint64) {
		t.onDeadlineTimerFired(gen, targetDeadline)
	})
}

func (t *NextDeadlineTimer) onDeadlineTimerFired(gen uint64, targetDeadline time.Time) {
	t.mu.Lock()
	if t.stopped || gen != t.armedGen {
		t.mu.Unlock()
		return
	}
	t.handle = nil
	settleNow := !t.clock.Now().Before(targetDeadline)
	if t.settling {
		t.reschedulePending = true
		if settleNow {
			t.resumePending = true
		}
		t.mu.Unlock()
		return
	}
	if !settleNow && t.backoffActive {
		t.mu.Unlock()
		return
	}
	t.settling = true
	ctx := t.ctx
	t.mu.Unlock()

	t.runLoop(ctx, settleNow)
}

func (t *NextDeadlineTimer) scheduleBackoffAndFinishSettling() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.settling = false
	t.reschedulePending = false
	t.resumePending = false
	if t.stopped {
		t.stopTimerLocked()
		return
	}
	t.consecutiveErrors++
	t.backoffActive = true
	delay := computeBackoffDelay(t.retryBackoff, t.maxRetryBackoff, t.consecutiveErrors)
	t.armTimerLocked(delay, func(gen uint64) {
		t.onBackoffTimerFired(gen)
	})
}

func (t *NextDeadlineTimer) onBackoffTimerFired(gen uint64) {
	t.mu.Lock()
	if t.stopped || gen != t.armedGen {
		t.mu.Unlock()
		return
	}
	t.handle = nil
	if t.settling {
		t.reschedulePending = true
		t.resumePending = true
		t.mu.Unlock()
		return
	}
	t.settling = true
	ctx := t.ctx
	t.mu.Unlock()

	t.runLoop(ctx, true)
}

func (t *NextDeadlineTimer) armTimerLocked(delay time.Duration, fn func(gen uint64)) {
	t.stopTimerLocked()
	if t.stopped {
		return
	}
	gen := t.armedGen
	t.callbackWG.Add(1)
	t.handle = t.scheduler.AfterFunc(delay, func() {
		defer t.callbackWG.Done()
		fn(gen)
	})
}

func (t *NextDeadlineTimer) stopTimerLocked() {
	t.armedGen++
	if t.handle != nil {
		handle := t.handle
		t.handle = nil
		if handle.Stop() {
			t.callbackWG.Done()
		}
	}
}

func (t *NextDeadlineTimer) finishSettling() {
	t.mu.Lock()
	t.settling = false
	t.reschedulePending = false
	t.resumePending = false
	t.mu.Unlock()
}

func (t *NextDeadlineTimer) isStopped() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stopped
}

func (t *NextDeadlineTimer) reportError(err error) {
	if t.onError == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			_ = r
		}
	}()
	t.onError(err)
}

// Stop permanently stops the timer, cancels any in-flight context, and disarms any pending alarm.
func (t *NextDeadlineTimer) Stop() {
	t.mu.Lock()
	t.stopped = true
	t.stopTimerLocked()
	cancel := t.cancel
	t.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

// Wait waits for any currently executing timer callback goroutines to finish.
func (t *NextDeadlineTimer) Wait() {
	t.callbackWG.Wait()
}

func clampDuration(d, minDelay, maxDelay time.Duration) time.Duration {
	if d < minDelay {
		return minDelay
	}
	if d > maxDelay {
		return maxDelay
	}
	return d
}

func computeBackoffDelay(base, maxDelay time.Duration, consecutiveErrors int) time.Duration {
	delay := base
	for i := 1; i < consecutiveErrors; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}
