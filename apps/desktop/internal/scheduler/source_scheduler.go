package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

const (
	DefaultSourcePollInterval      = 5 * time.Minute
	DefaultSourceMinDelay          = 1 * time.Second
	DefaultSourceMaxDelay          = 24 * time.Hour
	DefaultSourceInitBackoff       = 5 * time.Second
	DefaultSourceMaxBackoff        = 30 * time.Minute
	DefaultResumeJitterMax         = 5 * time.Second
	DefaultSourceManualSyncTimeout = 65 * time.Second

	// Anti-risk-control backoff ladder for IMAP authentication failures (30m -> 6h -> 24h)
	// and pre-dial credential endpoint mismatch (30m starting backoff) to avoid rapid retries
	// triggering provider lockouts or log churn.
	imapAuthBackoffFirst          = 30 * time.Minute
	imapAuthBackoffSecond         = 6 * time.Hour
	imapAuthBackoffMax            = 24 * time.Hour
	imapCredentialMismatchBackoff = 30 * time.Minute
)

// SourceSchedulerOptions configures SourceScheduler timings and dependencies.
type SourceSchedulerOptions struct {
	Clock                  domain.Clock
	TimerScheduler         service.TimerScheduler
	DefaultPollInterval    time.Duration
	MinPollDelay           time.Duration
	MaxPollDelay           time.Duration
	InitialBackoff         time.Duration
	MaxBackoff             time.Duration
	ResumeJitterMax        time.Duration
	PerInstanceSyncTimeout time.Duration
	RandInt63n             func(n int64) int64
}

// SourceRunSummary reports the result of a single Source plugin sync execution.
type SourceRunSummary struct {
	InstanceID        string        `json:"instance_id"`
	Committed         int           `json:"committed"`
	Deduplicated      int           `json:"deduplicated"`
	ObservedUpdated   int           `json:"observed_updated,omitempty"`
	Revision          int64         `json:"revision"`
	NextDelay         time.Duration `json:"next_delay"`
	RateLimited       bool          `json:"rate_limited,omitempty"`
	ConsecutiveErrors int           `json:"consecutive_errors"`
	RawResult         any           `json:"-"`
}

type sourceBackoffClass uint8

const (
	sourceBackoffNormal sourceBackoffClass = iota
	sourceBackoffIMAPAuthFailed
	sourceBackoffIMAPEndpointMismatch
	sourceBackoffClassCount
)

func classifySourceErrorBackoff(callErr error) sourceBackoffClass {
	switch {
	case errors.Is(callErr, plugins.ErrIMAPAuthFailed):
		return sourceBackoffIMAPAuthFailed
	case errors.Is(callErr, plugins.ErrIMAPCredentialEndpointMismatch):
		return sourceBackoffIMAPEndpointMismatch
	default:
		return sourceBackoffNormal
	}
}

type sourceSlot struct {
	runMu             sync.Mutex
	timer             service.TimerHandle
	timerGen          uint64
	consecutiveErrors int
	classErrors       [sourceBackoffClassCount]int
	classUntil        [sourceBackoffClassCount]time.Time
	rateLimitUntil    time.Time
	scheduled         bool
}

func (slot *sourceSlot) clearBackoffState() {
	slot.consecutiveErrors = 0
	slot.classErrors = [sourceBackoffClassCount]int{}
	slot.classUntil = [sourceBackoffClassCount]time.Time{}
	slot.rateLimitUntil = time.Time{}
}

func (slot *sourceSlot) hasBackoffOrRateLimitState() bool {
	if slot == nil {
		return false
	}
	if slot.consecutiveErrors > 0 || !slot.rateLimitUntil.IsZero() {
		return true
	}
	for c := sourceBackoffClass(0); c < sourceBackoffClassCount; c++ {
		if slot.classErrors[c] > 0 || !slot.classUntil[c].IsZero() {
			return true
		}
	}
	return false
}

// SourceScheduler manages independent per-instance timers, anti-overlap mutexes,
// dynamic next_delay_ms/retry_after_ms clamping, exponential backoff, and Power.OnResume jitter.
type SourceScheduler struct {
	manager                *Manager
	clock                  domain.Clock
	timerScheduler         service.TimerScheduler
	defaultPoll            time.Duration
	minDelay               time.Duration
	maxDelay               time.Duration
	initBackoff            time.Duration
	maxBackoff             time.Duration
	resumeJitter           time.Duration
	perInstanceSyncTimeout time.Duration
	randInt63n             func(n int64) int64

	runCtx    context.Context
	runCancel context.CancelFunc

	// Shutdown barrier for SourceScheduler SQLiteStore access: Stop() seals this gate after
	// waiting up to ctx.Done() so lingering cleanup goroutines cannot hit a closed SQLiteStore
	// once Manager.Close / AppService.Close closes the database (R3).
	dbMu     sync.RWMutex
	dbSealed bool
	dbCtx    context.Context
	dbCancel context.CancelFunc

	mu            sync.Mutex
	started       bool
	stopped       bool
	slots         map[string]*sourceSlot
	nextRunToken  uint64
	runningTokens map[string]uint64

	wg sync.WaitGroup

	// Unexported deterministic test hooks (always nil in production).
	beforeMarkRunning           func(inst domain.PluginInstance)
	beforeCommitSuccess         func(inst domain.PluginInstance, summary SourceRunSummary)
	beforeReleaseExpiredRunning func(inst domain.PluginInstance, token uint64)
	beforeOnResumeRearm         func()
	beforeResetBackoffPersist   func(inst domain.PluginInstance)
	onStoreCleanupErr           func(err error)
}

func newSourceScheduler(mgr *Manager, opts SourceSchedulerOptions) *SourceScheduler {
	clk := opts.Clock
	if clk == nil {
		clk = domain.SystemClock{}
	}
	ts := opts.TimerScheduler
	if ts == nil {
		ts = service.RealTimerScheduler{}
	}
	minDelay := opts.MinPollDelay
	if minDelay <= 0 {
		minDelay = DefaultSourceMinDelay
	}
	maxDelay := opts.MaxPollDelay
	if maxDelay <= 0 {
		maxDelay = DefaultSourceMaxDelay
	}
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	defaultPoll := opts.DefaultPollInterval
	if defaultPoll <= 0 {
		defaultPoll = DefaultSourcePollInterval
	}
	defaultPoll = clampDelay(defaultPoll, minDelay, maxDelay)

	initBackoff := opts.InitialBackoff
	if initBackoff <= 0 {
		initBackoff = DefaultSourceInitBackoff
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultSourceMaxBackoff
	}
	if maxBackoff < initBackoff {
		maxBackoff = initBackoff
	}
	resumeJitter := opts.ResumeJitterMax
	if resumeJitter <= 0 {
		resumeJitter = DefaultResumeJitterMax
	}
	perInstanceSyncTimeout := opts.PerInstanceSyncTimeout
	if perInstanceSyncTimeout <= 0 {
		perInstanceSyncTimeout = DefaultSourceManualSyncTimeout
	}
	randFn := opts.RandInt63n
	if randFn == nil {
		randFn = cryptoRandInt63n
	}

	ctx, cancel := context.WithCancel(context.Background())
	dbCtx, dbCancel := context.WithCancel(context.Background())
	return &SourceScheduler{
		manager:                mgr,
		clock:                  clk,
		timerScheduler:         ts,
		defaultPoll:            defaultPoll,
		minDelay:               minDelay,
		maxDelay:               maxDelay,
		initBackoff:            initBackoff,
		maxBackoff:             maxBackoff,
		resumeJitter:           resumeJitter,
		perInstanceSyncTimeout: perInstanceSyncTimeout,
		randInt63n:             randFn,
		runCtx:                 ctx,
		runCancel:              cancel,
		dbCtx:                  dbCtx,
		dbCancel:               dbCancel,
		slots:                  make(map[string]*sourceSlot),
		runningTokens:          make(map[string]uint64),
	}
}

func (s *SourceScheduler) enterStoreAccess(parent context.Context, timeout time.Duration) (context.Context, func(), bool) {
	s.dbMu.RLock()
	if s.dbSealed {
		s.dbMu.RUnlock()
		return nil, func() {}, false
	}
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if parent == nil {
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(s.dbCtx, timeout)
		} else {
			ctx, cancel = context.WithCancel(s.dbCtx)
		}
	} else {
		base, baseCancel := mergeCancelContexts(parent, s.dbCtx)
		if timeout > 0 {
			var tCancel context.CancelFunc
			ctx, tCancel = context.WithTimeout(base, timeout)
			cancel = func() {
				tCancel()
				baseCancel()
			}
		} else {
			ctx, cancel = base, baseCancel
		}
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			s.dbMu.RUnlock()
		})
	}
	// R3-b: Release dbMu.RLock() before synchronous post-commit hooks run.
	ctx = store.WithBeforeCommitHooks(ctx, release)
	return ctx, release, true
}

func (s *SourceScheduler) sealStoreAccess() {
	if s.dbCancel != nil {
		s.dbCancel()
	}
	s.dbMu.Lock()
	s.dbSealed = true
	s.dbMu.Unlock()
}

// Start loads all persisted enabled, unpaused Source instances and arms their independent timers.
func (s *SourceScheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.started = true
	s.mu.Unlock()

	kind := domain.PluginKindSource
	listCtx, releaseDB, ok := s.enterStoreAccess(ctx, 0)
	if !ok {
		return nil
	}
	instances, err := s.manager.store.PluginInstanceList(listCtx, &kind)
	releaseDB()
	if err != nil {
		return err
	}
	for _, inst := range instances {
		if !inst.Enabled || inst.Paused || inst.Status == domain.PluginStatusReapprovalRequired {
			continue
		}
		unlockLifecycle := s.manager.lockInstanceLifecycle(inst.InstanceID)
		s.scheduleInstanceIfEligibleLocked(inst.InstanceID)
		unlockLifecycle()
	}
	return nil
}

func (s *SourceScheduler) scheduleInstanceIfEligibleLocked(instanceID string) {
	if !s.isActive() {
		return
	}
	getCtx, releaseDB, ok := s.enterStoreAccess(s.runCtx, 2*time.Second)
	if !ok {
		return
	}
	latest, err := s.manager.store.PluginInstanceGet(getCtx, instanceID)
	releaseDB()
	if err != nil ||
		latest.Kind != domain.PluginKindSource ||
		!latest.Enabled ||
		latest.Paused ||
		latest.Status == domain.PluginStatusReapprovalRequired {
		return
	}
	s.mu.Lock()
	if !s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	slot := s.getOrCreateSlotLocked(latest.InstanceID)
	slot.scheduled = true
	delay := s.computeAutoArmDelayLocked(latest, slot, s.clock.Now(), s.defaultPoll)
	s.armSlotLocked(latest.InstanceID, slot, delay, "scheduled")
	s.mu.Unlock()
}

func (s *SourceScheduler) computeAutoArmDelayLocked(
	inst domain.PluginInstance,
	slot *sourceSlot,
	now time.Time,
	fallback time.Duration,
) time.Duration {
	delay := fallback
	if slot != nil {
		for c := sourceBackoffClass(0); c < sourceBackoffClassCount; c++ {
			if slot.classUntil[c].After(now) {
				if rem := slot.classUntil[c].Sub(now); rem > delay {
					delay = clampDelay(rem, s.minDelay, s.maxDelay)
				}
			}
		}
		if slot.rateLimitUntil.After(now) {
			if rem := slot.rateLimitUntil.Sub(now); rem > delay {
				delay = clampDelay(rem, s.minDelay, s.maxDelay)
			}
		}
	}
	if inst.NextRunAt != nil {
		raw := strings.TrimSpace(*inst.NextRunAt)
		if raw != "" {
			if nextRunAt, err := time.Parse(time.RFC3339Nano, raw); err == nil {
				remaining := nextRunAt.Sub(now)
				switch inst.Status {
				case domain.PluginStatusError:
					if remaining > delay {
						delay = clampDelay(remaining, s.minDelay, s.maxDelay)
					}
				case domain.PluginStatusIdle:
					// Respect persisted graceful rate-limit windows (next_run_at far beyond defaultPoll)
					// across cold restarts and Power.OnResume, without blocking normal poll resume wakeups.
					if remaining > s.defaultPoll && remaining > delay {
						delay = clampDelay(remaining, s.minDelay, s.maxDelay)
					}
				}
			}
		}
	}
	return delay
}

// ScheduleInstance ensures an independent timer is armed for instanceID.
// No-op before Start() or after Stop() (N1).
func (s *SourceScheduler) ScheduleInstance(instanceID string) {
	s.scheduleInstanceWithDelay(instanceID, s.defaultPoll)
}

func (s *SourceScheduler) scheduleInstanceWithDelay(instanceID string, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.stopped {
		return
	}
	slot := s.getOrCreateSlotLocked(instanceID)
	slot.scheduled = true
	s.armSlotLocked(instanceID, slot, delay, "scheduled")
}

// EnsureScheduled ensures an enabled Source instance has a timer armed without duplicating or
// unnecessarily resetting an already-armed timer (N3). When arming a missing timer, it always
// respects unexpired in-memory error/rate-limit backoff and persisted next_run_at via
// computeAutoArmDelayLocked rather than resetting to defaultPoll. No-op before Start() or after Stop().
func (s *SourceScheduler) EnsureScheduled(instanceID string) {
	s.mu.Lock()
	if !s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	if slot, ok := s.slots[instanceID]; ok && slot.timer != nil {
		slot.scheduled = true
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	var latest domain.PluginInstance
	if getCtx, releaseDB, ok := s.enterStoreAccess(s.runCtx, 2*time.Second); ok {
		if fetched, err := s.manager.store.PluginInstanceGet(getCtx, instanceID); err == nil {
			latest = fetched
		}
		releaseDB()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.stopped {
		return
	}
	slot := s.getOrCreateSlotLocked(instanceID)
	slot.scheduled = true
	if slot.timer != nil {
		return
	}
	delay := s.computeAutoArmDelayLocked(latest, slot, s.clock.Now(), s.defaultPoll)
	s.armSlotLocked(instanceID, slot, delay, "scheduled")
}

// preserveBackoffLocked preserves any unexpired in-memory error/rate-limit backoff or prior
// persisted next_run_at across UpdatePluginConfig / ReauthorizePlugin when backoff must NOT
// be reset (e.g., IMAP !IsIMAPCredentialBound()). It synchronizes SQLite status/next_run_at
// with the remaining backoff window so cold restarts and memory timers agree 100%.
// Caller must already hold m.lockInstanceLifecycle(savedInst.InstanceID).
func (s *SourceScheduler) preserveBackoffLocked(
	ctx context.Context,
	priorInst domain.PluginInstance,
	savedInst domain.PluginInstance,
	forceArm bool,
) (bool, error) {
	if savedInst.Kind != domain.PluginKindSource {
		return false, nil
	}
	if !savedInst.Enabled || savedInst.Paused || savedInst.Status == domain.PluginStatusReapprovalRequired {
		return false, nil
	}

	now := s.clock.Now()
	var (
		preservedDelay    time.Duration
		hasUnexpiredError bool
	)

	s.mu.Lock()
	slot := s.slots[savedInst.InstanceID]
	if slot != nil {
		for c := sourceBackoffClass(0); c < sourceBackoffClassCount; c++ {
			if slot.classUntil[c].After(now) {
				hasUnexpiredError = true
				if rem := slot.classUntil[c].Sub(now); rem > preservedDelay {
					preservedDelay = rem
				}
			}
		}
		if slot.rateLimitUntil.After(now) {
			if rem := slot.rateLimitUntil.Sub(now); rem > preservedDelay {
				preservedDelay = rem
			}
		}
	}
	schedulerActive := s.started && !s.stopped
	s.mu.Unlock()

	if priorInst.NextRunAt != nil {
		if raw := strings.TrimSpace(*priorInst.NextRunAt); raw != "" {
			if parsedNext, err := time.Parse(time.RFC3339Nano, raw); err == nil && parsedNext.After(now) {
				rem := parsedNext.Sub(now)
				switch priorInst.Status {
				case domain.PluginStatusError:
					hasUnexpiredError = true
					if rem > preservedDelay {
						preservedDelay = rem
					}
				case domain.PluginStatusIdle:
					if rem > s.defaultPoll && rem > preservedDelay {
						preservedDelay = rem
					}
				}
			}
		}
	}

	if preservedDelay <= 0 {
		if forceArm {
			s.scheduleInstanceIfEligibleLocked(savedInst.InstanceID)
		} else {
			s.EnsureScheduled(savedInst.InstanceID)
		}
		return false, nil
	}

	clamped := clampDelay(preservedDelay, s.minDelay, s.maxDelay)
	nextISO := domain.FormatUTC(now.Add(clamped))
	nextStatus := domain.PluginStatusIdle
	var errSummaryPtr *string
	if hasUnexpiredError {
		nextStatus = domain.PluginStatusError
		if priorInst.LastErrorSummary != nil && strings.TrimSpace(*priorInst.LastErrorSummary) != "" {
			cp := *priorInst.LastErrorSummary
			errSummaryPtr = &cp
		} else {
			fallback := "IMAP 凭据端点尚未重新绑定，继续保留原有退避窗口"
			errSummaryPtr = &fallback
		}
	}

	expect := approvalExpectationFromInstance(savedInst)
	persistCtx, releasePersist, ok := s.enterStoreAccess(ctx, 2*time.Second)
	if !ok {
		return false, plugins.ErrInstanceClosed
	}
	_, matched, persistErr := s.manager.store.PluginInstanceRecordRunStateIfMatching(
		persistCtx,
		savedInst.InstanceID,
		expect,
		nextStatus,
		nil,
		errSummaryPtr,
		&nextISO,
	)
	releasePersist()
	if persistErr != nil {
		return false, persistErr
	}
	if !matched {
		return false, plugins.ErrRunExpired
	}

	if schedulerActive {
		s.mu.Lock()
		if s.started && !s.stopped {
			curSlot := s.getOrCreateSlotLocked(savedInst.InstanceID)
			curSlot.scheduled = true
			s.armSlotLocked(savedInst.InstanceID, curSlot, clamped, "scheduled")
		}
		s.mu.Unlock()
	}
	return true, nil
}

// ResetErrorBackoff clears accumulated error backoff under the per-instance lifecycle lock,
// atomically syncing SQLite status/last_error_summary/next_run_at for runnable instances before
// resetting in-memory counters and re-arming the timer to defaultPoll (fail-closed on DB error).
func (s *SourceScheduler) ResetErrorBackoff(ctx context.Context, instanceID string) error {
	unlockLifecycle := s.manager.lockInstanceLifecycle(instanceID)
	defer unlockLifecycle()
	return s.resetErrorBackoffLocked(ctx, instanceID)
}

// resetErrorBackoffLocked implements ResetErrorBackoff while the caller already holds
// m.lockInstanceLifecycle(instanceID).
func (s *SourceScheduler) resetErrorBackoffLocked(ctx context.Context, instanceID string) error {
	return s.resetErrorBackoffWithPriorLocked(ctx, instanceID, false)
}

func (s *SourceScheduler) resetErrorBackoffWithPriorLocked(
	ctx context.Context,
	instanceID string,
	hadPriorBackoff bool,
) error {
	getCtx, releaseGet, ok := s.enterStoreAccess(ctx, 2*time.Second)
	if !ok {
		return plugins.ErrInstanceClosed
	}
	latest, err := s.manager.store.PluginInstanceGet(getCtx, instanceID)
	releaseGet()
	if err != nil {
		return err
	}
	if latest.Kind != domain.PluginKindSource {
		return nil
	}

	// Disabled, paused, or reapproval-required instances: clear in-memory backoff counters only,
	// without altering persisted status or arming any timer.
	if !latest.Enabled || latest.Paused || latest.Status == domain.PluginStatusReapprovalRequired {
		s.mu.Lock()
		if slot, ok := s.slots[instanceID]; ok {
			slot.clearBackoffState()
		}
		s.mu.Unlock()
		return nil
	}

	now := s.clock.Now()
	s.mu.Lock()
	slot := s.slots[instanceID]
	hasMemState := slot.hasBackoffOrRateLimitState()
	schedulerActive := s.started && !s.stopped
	s.mu.Unlock()

	hasStaleNextRun := false
	if latest.NextRunAt != nil {
		if raw := strings.TrimSpace(*latest.NextRunAt); raw != "" {
			if parsedNext, parseErr := time.Parse(time.RFC3339Nano, raw); parseErr == nil && parsedNext.After(now.Add(s.defaultPoll)) {
				hasStaleNextRun = true
			}
		}
	}

	if !hasMemState && latest.Status != domain.PluginStatusError && !hasStaleNextRun && !hadPriorBackoff {
		return nil
	}

	nextStatus := domain.PluginStatusIdle
	if latest.Status == domain.PluginStatusRunning {
		nextStatus = domain.PluginStatusRunning
	}
	var nextRunPtr *string
	if schedulerActive {
		nextISO := domain.FormatUTC(now.Add(s.defaultPoll))
		nextRunPtr = &nextISO
	}
	expect := store.PluginApprovalExpectation{
		ArtifactPath:       latest.ArtifactPath,
		ApprovedSHA256:     latest.ApprovedSHA256,
		ApprovalRecordJSON: latest.ApprovalRecordJSON,
	}

	if hook := s.beforeResetBackoffPersist; hook != nil {
		hook(latest.Clone())
	}

	persistCtx, releasePersist, ok := s.enterStoreAccess(ctx, 2*time.Second)
	if !ok {
		return plugins.ErrInstanceClosed
	}
	_, matched, persistErr := s.manager.store.PluginInstanceRecordRunStateIfMatching(
		persistCtx,
		instanceID,
		expect,
		nextStatus,
		nil,
		nil,
		nextRunPtr,
	)
	releasePersist()
	if persistErr != nil {
		return persistErr
	}
	if !matched {
		return plugins.ErrRunExpired
	}

	s.mu.Lock()
	if curSlot := s.slots[instanceID]; curSlot != nil {
		curSlot.clearBackoffState()
		if s.started && !s.stopped {
			curSlot.scheduled = true
			s.armSlotLocked(instanceID, curSlot, s.defaultPoll, "scheduled")
		}
	} else if s.started && !s.stopped {
		newSlot := s.getOrCreateSlotLocked(instanceID)
		newSlot.scheduled = true
		s.armSlotLocked(instanceID, newSlot, s.defaultPoll, "scheduled")
	}
	s.mu.Unlock()
	return nil
}

// UnscheduleInstance cancels any armed timer for instanceID.
func (s *SourceScheduler) UnscheduleInstance(instanceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot, ok := s.slots[instanceID]; ok {
		slot.scheduled = false
		s.stopSlotTimerLocked(slot)
	}
}

// RemoveInstance cancels any armed timer and removes per-instance slot & running token state
// when a plugin instance is uninstalled (P2-11).
func (s *SourceScheduler) RemoveInstance(instanceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot, ok := s.slots[instanceID]; ok {
		slot.scheduled = false
		s.stopSlotTimerLocked(slot)
		delete(s.slots, instanceID)
	}
	delete(s.runningTokens, instanceID)
}

// OnResume handles Power.OnResume by re-arming all enabled, unpaused Source instances
// with bounded random jitter so the network stack can settle after wake-from-sleep.
// Each candidate instance is re-validated under its per-instance lifecycle lock before arming
// so stale list snapshots never resurrect uninstalled, disabled, or paused instances (R4).
func (s *SourceScheduler) OnResume() {
	s.mu.Lock()
	if !s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()

	kind := domain.PluginKindSource
	listCtx, releaseDB, ok := s.enterStoreAccess(s.runCtx, 2*time.Second)
	if !ok {
		return
	}
	instances, err := s.manager.store.PluginInstanceList(listCtx, &kind)
	releaseDB()
	if err != nil {
		return
	}

	if hook := s.beforeOnResumeRearm; hook != nil {
		hook()
	}

	for _, inst := range instances {
		if !inst.Enabled || inst.Paused || inst.Status == domain.PluginStatusReapprovalRequired {
			continue
		}
		if !s.isActive() {
			return
		}
		unlockLifecycle := s.manager.lockInstanceLifecycle(inst.InstanceID)
		s.rearmInstanceOnResumeLocked(inst.InstanceID)
		unlockLifecycle()
	}
}

func (s *SourceScheduler) rearmInstanceOnResumeLocked(instanceID string) {
	if !s.isActive() {
		return
	}
	getCtx, releaseDB, ok := s.enterStoreAccess(s.runCtx, 2*time.Second)
	if !ok {
		return
	}
	latest, err := s.manager.store.PluginInstanceGet(getCtx, instanceID)
	releaseDB()
	if err != nil ||
		latest.Kind != domain.PluginKindSource ||
		!latest.Enabled ||
		latest.Paused ||
		latest.Status == domain.PluginStatusReapprovalRequired {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.stopped {
		return
	}
	slot := s.getOrCreateSlotLocked(latest.InstanceID)
	slot.scheduled = true
	jitter := s.computeResumeJitter()
	delay := s.computeAutoArmDelayLocked(latest, slot, s.clock.Now(), jitter)
	s.armSlotLocked(latest.InstanceID, slot, delay, "resume")
}

// SyncNow executes a Source plugin sync synchronously. If the instance is already running,
// SyncNow returns ErrSyncInProgress without causing concurrent overlap.
func (s *SourceScheduler) SyncNow(ctx context.Context, instanceID string) (SourceRunSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return SourceRunSummary{}, plugins.ErrInstanceClosed
	}
	s.wg.Add(1)
	slot := s.getOrCreateSlotLocked(instanceID)
	s.mu.Unlock()
	defer s.wg.Done()

	if !slot.runMu.TryLock() {
		return SourceRunSummary{}, ErrSyncInProgress
	}
	defer slot.runMu.Unlock()

	runCtx, cancelRun := mergeCancelContexts(ctx, s.runCtx)
	defer cancelRun()

	return s.executeLockedWithCaller(runCtx, ctx, instanceID, slot, "manual")
}

// SyncAllNow triggers SyncNow across all enabled, non-paused Source instances and returns
// per-instance errors (skipping none, never overlapping active runs).
func (s *SourceScheduler) SyncAllNow(ctx context.Context) map[string]error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return map[string]error{"": plugins.ErrInstanceClosed}
	}
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()

	listCtx, cancelList := mergeCancelContexts(ctx, s.runCtx)
	defer cancelList()

	kind := domain.PluginKindSource
	storeListCtx, releaseDB, ok := s.enterStoreAccess(listCtx, 0)
	if !ok {
		return map[string]error{"": plugins.ErrInstanceClosed}
	}
	instances, err := s.manager.store.PluginInstanceList(storeListCtx, &kind)
	releaseDB()
	if err != nil {
		return map[string]error{"": err}
	}
	errs := make(map[string]error)
	for _, inst := range instances {
		if !inst.Enabled || inst.Paused || inst.Status == domain.PluginStatusReapprovalRequired {
			continue
		}
		if errors.Is(ctx.Err(), context.Canceled) || s.runCtx.Err() != nil {
			break
		}
		perTimeout := s.perInstanceSyncTimeout
		if perTimeout <= 0 {
			perTimeout = DefaultSourceManualSyncTimeout
		}
		instBaseCtx, cancelInstBase := context.WithCancel(context.WithoutCancel(ctx))
		stopParentCancel := context.AfterFunc(ctx, func() {
			if errors.Is(ctx.Err(), context.Canceled) {
				cancelInstBase()
			}
		})
		instCtx, cancelInstTimeout := context.WithTimeout(instBaseCtx, perTimeout)
		_, runErr := s.SyncNow(instCtx, inst.InstanceID)
		cancelInstTimeout()
		stopParentCancel()
		cancelInstBase()
		if runErr != nil {
			errs[inst.InstanceID] = runErr
		}
	}
	return errs
}

// Stop cancels all timers and in-flight source syncs and waits up to ctx.Done().
func (s *SourceScheduler) Stop(ctx context.Context) {
	s.mu.Lock()
	s.stopped = true
	for _, slot := range s.slots {
		slot.scheduled = false
		s.stopSlotTimerLocked(slot)
	}
	s.mu.Unlock()

	s.runCancel()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}

	// R3: Seal SQLiteStore access before Stop returns (waiting for any already-executing short DB
	// call to exit and rejecting any post-timeout cleanup DB call) so store.Close() never races.
	s.sealStoreAccess()
}

func (s *SourceScheduler) onTimerFired(instanceID string, gen uint64, trigger string) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	slot, ok := s.slots[instanceID]
	if !ok || slot.timerGen != gen || !slot.scheduled {
		s.mu.Unlock()
		return
	}
	slot.timer = nil
	s.mu.Unlock()

	if !slot.runMu.TryLock() {
		// Another run (e.g., manual SyncNow) is already executing; it will re-arm upon completion.
		return
	}
	defer slot.runMu.Unlock()

	_, _ = s.executeLockedWithCaller(s.runCtx, nil, instanceID, slot, trigger)
}

func (s *SourceScheduler) executeLocked(
	ctx context.Context,
	instanceID string,
	slot *sourceSlot,
	trigger string,
) (SourceRunSummary, error) {
	return s.executeLockedWithCaller(ctx, nil, instanceID, slot, trigger)
}

func (s *SourceScheduler) executeLockedWithCaller(
	ctx context.Context,
	callerCtx context.Context,
	instanceID string,
	slot *sourceSlot,
	trigger string,
) (SourceRunSummary, error) {
	if ctx == nil {
		ctx = s.runCtx
	}

	precheckStart := time.Now()
	inst, sb, runGen, expect, releaseSB, err := s.manager.acquireVerifiedSandboxWithMeta(ctx, instanceID, 0)
	defer releaseSB()
	if err != nil {
		if errors.Is(err, plugins.ErrRunExpired) {
			// N3 / R2: Generation was invalidated by a live upgrade/config/secret update (or stale
			// pre-upgrade verification failed after upgrade+GC); restore automatic polling if still active
			// without clobbering any newer timer.
			s.rearmAfterRunExpired(instanceID, slot)
			return SourceRunSummary{InstanceID: instanceID}, err
		}
		if s.runCtx.Err() != nil {
			return SourceRunSummary{InstanceID: instanceID}, plugins.ErrInstanceClosed
		}
		if trigger == "manual" && callerCtx != nil && errors.Is(callerCtx.Err(), context.Canceled) {
			s.rearmAfterRunExpired(instanceID, slot)
			return SourceRunSummary{InstanceID: instanceID}, context.Canceled
		}
		// Approval/hash verification failures already atomically unscheduled under lifecycleMu
		// when still current (R2). Only unschedule here for disabled/closed/deleted instances.
		if errors.Is(err, plugins.ErrInstanceDisabled) ||
			errors.Is(err, plugins.ErrInstanceClosed) ||
			domain.IsErrorCode(err, domain.ErrCodeNotFound) {
			s.UnscheduleInstance(instanceID)
			return SourceRunSummary{InstanceID: instanceID}, err
		}
		if errors.Is(err, plugins.ErrApprovalRequired) {
			return SourceRunSummary{InstanceID: instanceID}, err
		}
		// P0-3: Non-terminal transient pre-check failure (e.g. Keychain locked after wake
		// returning ErrRedactionUnavailable, or transient storage busy). Never leave an active
		// slot dangling with slot.scheduled == true && slot.timer == nil: record diagnostics,
		// advance error backoff, persist error state when current, and re-arm the backoff timer.
		return s.handlePrecheckTransientError(instanceID, slot, inst, runGen, trigger, precheckStart, err)
	}
	if inst.Kind != domain.PluginKindSource {
		s.UnscheduleInstance(instanceID)
		return SourceRunSummary{InstanceID: instanceID}, fmt.Errorf("%w: instance %q is not a source plugin", plugins.ErrUnsupportedRoleCapability, instanceID)
	}
	if trigger != "manual" && inst.Paused {
		unlockLifecycle := s.manager.lockInstanceLifecycle(inst.InstanceID)
		if s.manager.isInstanceGenCurrent(inst.InstanceID, runGen) {
			s.UnscheduleInstance(inst.InstanceID)
		}
		unlockLifecycle()
		return SourceRunSummary{InstanceID: instanceID}, nil
	}

	if hook := s.beforeMarkRunning; hook != nil {
		hook(inst.Clone())
	}

	// R2-a (Scene A): Guard entering "running" under lifecycleMu + runGen + DB snapshot match so
	// a stale pre-upgrade run can never overwrite a newly upgraded v2 instance into "running".
	startTime := time.Now()
	runToken, markedRunning := s.markSourceRunningIfCurrent(ctx, inst.InstanceID, runGen, expect)
	if !markedRunning {
		s.rearmAfterRunExpired(inst.InstanceID, slot)
		return SourceRunSummary{InstanceID: inst.InstanceID}, plugins.ErrRunExpired
	}
	s.manager.notifyChange()

	// Load current persisted checkpoint to supply to sync(ctx).
	var (
		cpVal any
		cpRev int64
	)
	if cpCtx, releaseDB, ok := s.enterStoreAccess(ctx, 0); ok {
		cp, found, cpErr := s.manager.store.SourceCheckpointGet(cpCtx, inst.InstanceID)
		releaseDB()
		if cpErr == nil && found {
			cpRev = cp.Revision
			if len(cp.CheckpointJSON) > 0 {
				var parsed any
				if uErr := json.Unmarshal(cp.CheckpointJSON, &parsed); uErr == nil {
					cpVal = parsed
				}
			}
		}
	}

	syncArg := map[string]any{
		"instance_id": inst.InstanceID,
		"checkpoint":  cpVal,
		"revision":    cpRev,
		"trigger":     trigger,
	}

	rawRes, callErr := sb.Call(ctx, "sync", syncArg)
	duration := time.Since(startTime)
	finishedAt := s.clock.Now()
	finishedISO := domain.FormatUTC(finishedAt)

	if callErr != nil {
		callErr = safeRedactError(sb.Redactor(), nil, callErr)
		if errors.Is(callErr, plugins.ErrRunExpired) || errors.Is(callErr, plugins.ErrInstanceClosed) {
			// N3 / R2-a: Host-initiated cancellation (upgrade/reconfigure/secret update vs disable/pause/uninstall).
			// Reclaim stale "running" status ONLY if this run still owns runningToken, then restore polling if active.
			if hook := s.beforeReleaseExpiredRunning; hook != nil {
				hook(inst.Clone(), runToken)
			}
			s.releaseRunningIfTokenOwner(inst.InstanceID, runToken, expect)
			s.rearmAfterRunExpired(inst.InstanceID, slot)
			return SourceRunSummary{InstanceID: inst.InstanceID}, plugins.ErrRunExpired
		}
		// P2-13: Distinguish explicit caller cancellation (e.g. UI navigated away during manual SyncNow)
		// or scheduler shutdown cancellation from real timeouts/errors so caller-canceled manual syncs
		// do not mark the plugin as error or escalate backoff.
		if s.runCtx.Err() != nil {
			if hook := s.beforeReleaseExpiredRunning; hook != nil {
				hook(inst.Clone(), runToken)
			}
			s.releaseRunningIfTokenOwner(inst.InstanceID, runToken, expect)
			return SourceRunSummary{InstanceID: inst.InstanceID}, plugins.ErrInstanceClosed
		}
		if trigger == "manual" && callerCtx != nil && errors.Is(callerCtx.Err(), context.Canceled) {
			if hook := s.beforeReleaseExpiredRunning; hook != nil {
				hook(inst.Clone(), runToken)
			}
			s.releaseRunningIfTokenOwner(inst.InstanceID, runToken, expect)
			s.rearmAfterRunExpired(inst.InstanceID, slot)
			return SourceRunSummary{InstanceID: inst.InstanceID}, context.Canceled
		}

		redactedErr := safeRedactSummary(sb.Redactor(), nil, callErr, maxErrorSummaryBytes)
		consecErrs, backoff, committed := s.commitSourceErrorIfCurrent(
			inst.InstanceID,
			slot,
			runGen,
			runToken,
			expect,
			finishedAt,
			finishedISO,
			callErr,
			redactedErr,
		)
		if !committed {
			if hook := s.beforeReleaseExpiredRunning; hook != nil {
				hook(inst.Clone(), runToken)
			}
			s.releaseRunningIfTokenOwner(inst.InstanceID, runToken, expect)
			s.rearmAfterRunExpired(inst.InstanceID, slot)
			return SourceRunSummary{InstanceID: inst.InstanceID}, plugins.ErrRunExpired
		}

		s.manager.recordRun(inst.InstanceID, RunRecord{
			Timestamp:    finishedAt.UTC(),
			Hook:         "sync",
			Trigger:      trigger,
			Success:      false,
			Duration:     duration,
			ErrorSummary: redactedErr,
		})
		return SourceRunSummary{
			InstanceID:        inst.InstanceID,
			NextDelay:         backoff,
			ConsecutiveErrors: consecErrs,
		}, callErr
	}

	summary := parseSyncResult(inst.InstanceID, rawRes, s.defaultPoll, s.minDelay, s.maxDelay)
	summary.RawResult = rawRes

	if hook := s.beforeCommitSuccess; hook != nil {
		hook(inst.Clone(), summary)
	}

	// R2-a (Scene B + secret update recovery): Guard committing completion status and re-arming
	// the timer under lifecycleMu + runGen + DB snapshot match. If superseded (e.g. SetPluginSecrets /
	// DeletePluginSecret), reclaim our own "running" status without touching timers or newer runs.
	// P2-13: Record finishedISO as last_run_at uniformly across success and error paths.
	effectiveDelay, committed := s.commitSourceSuccessIfCurrent(
		inst.InstanceID,
		slot,
		runGen,
		runToken,
		expect,
		finishedISO,
		finishedAt,
		summary.NextDelay,
		summary.RateLimited,
	)
	if !committed {
		if hook := s.beforeReleaseExpiredRunning; hook != nil {
			hook(inst.Clone(), runToken)
		}
		s.releaseRunningIfTokenOwner(inst.InstanceID, runToken, expect)
		s.rearmAfterRunExpired(inst.InstanceID, slot)
		return SourceRunSummary{InstanceID: inst.InstanceID}, plugins.ErrRunExpired
	}
	summary.NextDelay = effectiveDelay

	s.manager.recordRun(inst.InstanceID, RunRecord{
		Timestamp:    finishedAt.UTC(),
		Hook:         "sync",
		Trigger:      trigger,
		Success:      true,
		Duration:     duration,
		Committed:    summary.Committed,
		Deduplicated: summary.Deduplicated,
	})
	return summary, nil
}

func (s *SourceScheduler) setActiveRunningToken(instanceID string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runningTokens == nil {
		s.runningTokens = make(map[string]uint64)
	}
	s.nextRunToken++
	token := s.nextRunToken
	s.runningTokens[instanceID] = token
	return token
}

func (s *SourceScheduler) clearActiveRunningTokenIfMatch(instanceID string, token uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if token == 0 || s.runningTokens[instanceID] != token {
		return false
	}
	delete(s.runningTokens, instanceID)
	return true
}

func (s *SourceScheduler) clearRunningToken(instanceID string) {
	s.mu.Lock()
	delete(s.runningTokens, instanceID)
	s.mu.Unlock()
}

// releaseRunningIfTokenOwner clears a stale "running" status left by an expired sync ONLY IF
// this run still owns the active runningToken (no newer sync has taken over) and DB still holds
// status="running" for the exact same approval expectation (never overwriting upgraded, paused,
// disabled, reapproval_required, or error states, nor modifying last_error or timers).
func (s *SourceScheduler) releaseRunningIfTokenOwner(
	instanceID string,
	token uint64,
	expect store.PluginApprovalExpectation,
) {
	if token == 0 {
		return
	}
	unlockLifecycle := s.manager.lockInstanceLifecycle(instanceID)
	cleared := false
	if s.clearActiveRunningTokenIfMatch(instanceID, token) {
		if persistCtx, releaseDB, ok := s.enterStoreAccess(nil, 2*time.Second); ok {
			clearedOK, err := s.manager.store.PluginInstanceClearRunningIfMatching(persistCtx, instanceID, expect)
			releaseDB()
			if err != nil && s.onStoreCleanupErr != nil {
				s.onStoreCleanupErr(err)
			}
			if err == nil && clearedOK {
				cleared = true
			}
		}
	}
	unlockLifecycle()
	if cleared {
		s.manager.notifyChange()
	}
}

func (s *SourceScheduler) markSourceRunningIfCurrent(
	ctx context.Context,
	instanceID string,
	runGen uint64,
	expect store.PluginApprovalExpectation,
) (uint64, bool) {
	unlockLifecycle := s.manager.lockInstanceLifecycle(instanceID)
	defer unlockLifecycle()

	if !s.manager.isInstanceGenCurrent(instanceID, runGen) {
		return 0, false
	}
	dbCtx, releaseDB, ok := s.enterStoreAccess(ctx, 0)
	if !ok {
		return 0, false
	}
	_, matched, err := s.manager.store.PluginInstanceRecordRunStateIfMatching(
		dbCtx,
		instanceID,
		expect,
		domain.PluginStatusRunning,
		nil,
		nil,
		nil,
	)
	releaseDB()
	if err != nil || !matched {
		return 0, false
	}
	return s.setActiveRunningToken(instanceID), true
}

func (s *SourceScheduler) computeEffectiveErrorBackoffLocked(
	slot *sourceSlot,
	errClass sourceBackoffClass,
	now time.Time,
) (consecErrs int, classErrs int, classBackoff time.Duration, effectiveBackoff time.Duration) {
	consecErrs = slot.consecutiveErrors + 1
	classErrs = slot.classErrors[errClass] + 1
	classBackoff = s.computeErrorBackoff(errClass, classErrs)
	effectiveBackoff = classBackoff

	for c := sourceBackoffClass(0); c < sourceBackoffClassCount; c++ {
		if c == errClass {
			continue
		}
		if slot.classUntil[c].After(now) {
			if rem := slot.classUntil[c].Sub(now); rem > effectiveBackoff {
				effectiveBackoff = rem
			}
		}
	}
	if slot.rateLimitUntil.After(now) {
		if rem := slot.rateLimitUntil.Sub(now); rem > effectiveBackoff {
			effectiveBackoff = rem
		}
	}
	effectiveBackoff = clampDelay(effectiveBackoff, s.minDelay, s.maxDelay)
	return consecErrs, classErrs, classBackoff, effectiveBackoff
}

func (s *SourceScheduler) handlePrecheckTransientError(
	instanceID string,
	slot *sourceSlot,
	inst domain.PluginInstance,
	runGen uint64,
	trigger string,
	startTime time.Time,
	preErr error,
) (SourceRunSummary, error) {
	duration := time.Since(startTime)
	finishedAt := s.clock.Now()
	finishedISO := domain.FormatUTC(finishedAt)
	redactedErr := safeRedactSummary(nil, nil, preErr, maxErrorSummaryBytes)
	errClass := classifySourceErrorBackoff(preErr)

	unlockLifecycle := s.manager.lockInstanceLifecycle(instanceID)

	if runGen != 0 && !s.manager.isInstanceGenCurrent(instanceID, runGen) {
		unlockLifecycle()
		s.rearmAfterRunExpired(instanceID, slot)
		return SourceRunSummary{InstanceID: instanceID}, plugins.ErrRunExpired
	}

	s.mu.Lock()
	consecErrs, classErrs, classBackoff, backoff := s.computeEffectiveErrorBackoffLocked(slot, errClass, finishedAt)
	s.mu.Unlock()

	shouldRearm := s.isActive()
	if inst.InstanceID != "" && inst.ApprovedSHA256 != "" {
		expect := approvalExpectationFromInstance(inst)
		if getCtx, releaseGet, ok := s.enterStoreAccess(nil, 2*time.Second); ok {
			latest, latestErr := s.manager.store.PluginInstanceGet(getCtx, instanceID)
			releaseGet()
			if latestErr == nil {
				if !instanceMatchesExpectation(latest, expect) {
					unlockLifecycle()
					s.rearmAfterRunExpired(instanceID, slot)
					return SourceRunSummary{InstanceID: instanceID}, plugins.ErrRunExpired
				}
				if !latest.Enabled || latest.Paused || latest.Status == domain.PluginStatusReapprovalRequired {
					shouldRearm = false
				}
				var nextRunPtr *string
				if shouldRearm {
					nextISO := domain.FormatUTC(finishedAt.Add(backoff))
					nextRunPtr = &nextISO
				}
				if persistCtx, releasePersist, ok := s.enterStoreAccess(nil, 2*time.Second); ok {
					_, matched, persistErr := s.manager.store.PluginInstanceRecordRunStateIfMatching(
						persistCtx,
						instanceID,
						expect,
						domain.PluginStatusError,
						&finishedISO,
						&redactedErr,
						nextRunPtr,
					)
					releasePersist()
					if persistErr == nil && !matched {
						unlockLifecycle()
						s.rearmAfterRunExpired(instanceID, slot)
						return SourceRunSummary{InstanceID: instanceID}, plugins.ErrRunExpired
					}
				}
			}
		}
	}

	s.mu.Lock()
	slot.consecutiveErrors = consecErrs
	slot.classErrors[errClass] = classErrs
	slot.classUntil[errClass] = finishedAt.Add(classBackoff)
	s.mu.Unlock()
	if shouldRearm {
		s.rearmIfActive(instanceID, slot, backoff)
	} else {
		s.UnscheduleInstance(instanceID)
	}
	unlockLifecycle()

	s.manager.recordRun(instanceID, RunRecord{
		Timestamp:    finishedAt.UTC(),
		Hook:         "sync",
		Trigger:      trigger,
		Success:      false,
		Duration:     duration,
		ErrorSummary: redactedErr,
	})
	return SourceRunSummary{
		InstanceID:        instanceID,
		NextDelay:         backoff,
		ConsecutiveErrors: consecErrs,
	}, preErr
}

func (s *SourceScheduler) commitSourceErrorIfCurrent(
	instanceID string,
	slot *sourceSlot,
	runGen uint64,
	runToken uint64,
	expect store.PluginApprovalExpectation,
	finishedAt time.Time,
	finishedISO string,
	callErr error,
	redactedErr string,
) (int, time.Duration, bool) {
	unlockLifecycle := s.manager.lockInstanceLifecycle(instanceID)
	defer unlockLifecycle()

	if !s.manager.isInstanceGenCurrent(instanceID, runGen) {
		return 0, 0, false
	}

	getCtx, releaseGet, ok := s.enterStoreAccess(nil, 2*time.Second)
	if !ok {
		return 0, 0, false
	}
	latest, latestErr := s.manager.store.PluginInstanceGet(getCtx, instanceID)
	releaseGet()
	if latestErr != nil || !instanceMatchesExpectation(latest, expect) {
		return 0, 0, false
	}

	errClass := classifySourceErrorBackoff(callErr)
	s.mu.Lock()
	consecErrs, classErrs, classBackoff, backoff := s.computeEffectiveErrorBackoffLocked(slot, errClass, finishedAt)
	s.mu.Unlock()

	var nextRunPtr *string
	shouldRearm := latest.Enabled && !latest.Paused && latest.Status != domain.PluginStatusReapprovalRequired && s.isActive()
	if shouldRearm {
		nextISO := domain.FormatUTC(finishedAt.Add(backoff))
		nextRunPtr = &nextISO
	}

	persistCtx, releasePersist, ok := s.enterStoreAccess(nil, 2*time.Second)
	if !ok {
		return 0, 0, false
	}
	_, matched, err := s.manager.store.PluginInstanceRecordRunStateIfMatching(
		persistCtx,
		instanceID,
		expect,
		domain.PluginStatusError,
		&finishedISO,
		&redactedErr,
		nextRunPtr,
	)
	releasePersist()
	if err != nil || !matched {
		return 0, 0, false
	}

	s.clearActiveRunningTokenIfMatch(instanceID, runToken)
	s.mu.Lock()
	slot.consecutiveErrors = consecErrs
	slot.classErrors[errClass] = classErrs
	slot.classUntil[errClass] = finishedAt.Add(classBackoff)
	s.mu.Unlock()
	if shouldRearm {
		s.rearmIfActive(instanceID, slot, backoff)
	} else {
		s.UnscheduleInstance(instanceID)
	}
	return consecErrs, backoff, true
}

func (s *SourceScheduler) commitSourceSuccessIfCurrent(
	instanceID string,
	slot *sourceSlot,
	runGen uint64,
	runToken uint64,
	expect store.PluginApprovalExpectation,
	nowISO string,
	finishedAt time.Time,
	nextDelay time.Duration,
	rateLimited bool,
) (time.Duration, bool) {
	unlockLifecycle := s.manager.lockInstanceLifecycle(instanceID)
	defer unlockLifecycle()

	if !s.manager.isInstanceGenCurrent(instanceID, runGen) {
		return 0, false
	}

	getCtx, releaseGet, ok := s.enterStoreAccess(nil, 2*time.Second)
	if !ok {
		return 0, false
	}
	latest, latestErr := s.manager.store.PluginInstanceGet(getCtx, instanceID)
	releaseGet()
	if latestErr != nil || !instanceMatchesExpectation(latest, expect) {
		return 0, false
	}

	effectiveDelay := nextDelay
	if rateLimited {
		s.mu.Lock()
		for c := sourceBackoffClass(0); c < sourceBackoffClassCount; c++ {
			if slot.classUntil[c].After(finishedAt) {
				if rem := slot.classUntil[c].Sub(finishedAt); rem > effectiveDelay {
					effectiveDelay = rem
				}
			}
		}
		s.mu.Unlock()
		effectiveDelay = clampDelay(effectiveDelay, s.minDelay, s.maxDelay)
	}

	status := domain.PluginStatusIdle
	var nextRunPtr *string
	shouldRearm := false
	if !latest.Enabled {
		status = domain.PluginStatusDisabled
	} else if latest.Paused {
		status = domain.PluginStatusPaused
	} else if latest.Status == domain.PluginStatusReapprovalRequired {
		status = domain.PluginStatusReapprovalRequired
	} else if s.isActive() {
		nextISO := domain.FormatUTC(finishedAt.Add(effectiveDelay))
		nextRunPtr = &nextISO
		shouldRearm = true
	}

	persistCtx, releasePersist, ok := s.enterStoreAccess(nil, 2*time.Second)
	if !ok {
		return 0, false
	}
	_, matched, err := s.manager.store.PluginInstanceRecordRunStateIfMatching(
		persistCtx,
		instanceID,
		expect,
		status,
		&nowISO,
		nil,
		nextRunPtr,
	)
	releasePersist()
	if err != nil || !matched {
		return 0, false
	}

	s.clearActiveRunningTokenIfMatch(instanceID, runToken)
	s.mu.Lock()
	if rateLimited {
		slot.rateLimitUntil = finishedAt.Add(effectiveDelay)
	} else {
		slot.clearBackoffState()
	}
	s.mu.Unlock()
	if shouldRearm {
		s.rearmIfActive(instanceID, slot, effectiveDelay)
	}
	return effectiveDelay, true
}

func instanceMatchesExpectation(inst domain.PluginInstance, expect store.PluginApprovalExpectation) bool {
	return inst.ArtifactPath == expect.ArtifactPath &&
		strings.EqualFold(inst.ApprovedSHA256, expect.ApprovedSHA256) &&
		string(inst.ApprovalRecordJSON) == string(expect.ApprovalRecordJSON)
}

// rearmAfterRunExpired re-checks SQLite after a generation invalidation (ErrRunExpired /
// ErrInstanceClosed) and restores automatic polling ONLY when the instance still exists,
// is an enabled unpaused Source not requiring reapproval, the scheduler is active, the slot
// remains scheduled, and no newer timer is already armed (N3).
func (s *SourceScheduler) rearmAfterRunExpired(instanceID string, slot *sourceSlot) {
	if !s.isActive() {
		return
	}
	unlockLifecycle := s.manager.lockInstanceLifecycle(instanceID)
	defer unlockLifecycle()

	if !s.isActive() {
		return
	}
	lookupCtx, releaseDB, ok := s.enterStoreAccess(nil, 2*time.Second)
	if !ok {
		return
	}
	latest, err := s.manager.store.PluginInstanceGet(lookupCtx, instanceID)
	releaseDB()
	if err != nil {
		if domain.IsErrorCode(err, domain.ErrCodeNotFound) {
			s.UnscheduleInstance(instanceID)
			return
		}
		// Transient store read error: do NOT unschedule active slot; re-arm using
		// in-memory backoff/rate-limit deadlines if timer is missing.
		s.mu.Lock()
		if s.started && !s.stopped && s.slots[instanceID] == slot && slot.scheduled && slot.timer == nil {
			delay := s.computeAutoArmDelayLocked(domain.PluginInstance{}, slot, s.clock.Now(), s.defaultPoll)
			s.armSlotLocked(instanceID, slot, delay, "scheduled")
		}
		s.mu.Unlock()
		return
	}
	if latest.Kind != domain.PluginKindSource ||
		!latest.Enabled ||
		latest.Paused ||
		latest.Status == domain.PluginStatusReapprovalRequired {
		s.UnscheduleInstance(instanceID)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.stopped || s.slots[instanceID] != slot || !slot.scheduled || slot.timer != nil {
		return
	}
	delay := s.computeAutoArmDelayLocked(latest, slot, s.clock.Now(), s.defaultPoll)
	s.armSlotLocked(instanceID, slot, delay, "scheduled")
}

func (s *SourceScheduler) rearmIfActive(instanceID string, slot *sourceSlot, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.stopped || !slot.scheduled {
		return
	}
	s.armSlotLocked(instanceID, slot, delay, "scheduled")
}

func (s *SourceScheduler) getOrCreateSlotLocked(instanceID string) *sourceSlot {
	slot, ok := s.slots[instanceID]
	if !ok {
		slot = &sourceSlot{}
		s.slots[instanceID] = slot
	}
	return slot
}

func (s *SourceScheduler) armSlotLocked(instanceID string, slot *sourceSlot, delay time.Duration, trigger string) {
	s.stopSlotTimerLocked(slot)
	if s.stopped {
		return
	}
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	gen := slot.timerGen
	s.wg.Add(1)
	slot.timer = s.timerScheduler.AfterFunc(delay, func() {
		defer s.wg.Done()
		s.onTimerFired(instanceID, gen, trigger)
	})
}

func (s *SourceScheduler) stopSlotTimerLocked(slot *sourceSlot) {
	slot.timerGen++
	if slot.timer != nil {
		h := slot.timer
		slot.timer = nil
		if h.Stop() {
			s.wg.Done()
		}
	}
}

func (s *SourceScheduler) isActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started && !s.stopped
}

func (s *SourceScheduler) computeResumeJitter() time.Duration {
	maxNanos := int64(s.resumeJitter)
	if maxNanos <= int64(time.Millisecond) {
		return time.Millisecond
	}
	n := s.randInt63n(maxNanos)
	if n < int64(time.Millisecond) {
		n = int64(time.Millisecond)
	}
	return time.Duration(n)
}

func parseSyncResult(instanceID string, raw any, defaultPoll, minDelay, maxDelay time.Duration) SourceRunSummary {
	summary := SourceRunSummary{
		InstanceID: instanceID,
		NextDelay:  defaultPoll,
	}
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return summary
	}
	summary.Committed = int(extractNumber(m["committed"]))
	summary.Deduplicated = int(extractNumber(m["deduplicated"]))
	summary.ObservedUpdated = int(extractNumber(m["observed_updated"]))
	summary.Revision = int64(extractNumber(m["revision"]))

	nextDelayMs := extractNumber(m["next_delay_ms"])
	retryAfterMs := extractNumber(m["retry_after_ms"])
	rateLimited, _ := m["rate_limited"].(bool)
	if retryAfterMs > 0 {
		rateLimited = true
	}
	summary.RateLimited = rateLimited

	chosenMs := 0.0
	if retryAfterMs > 0 && nextDelayMs > 0 {
		chosenMs = math.Max(retryAfterMs, nextDelayMs)
	} else if retryAfterMs > 0 {
		chosenMs = retryAfterMs
	} else if nextDelayMs > 0 {
		chosenMs = nextDelayMs
	}
	if chosenMs > 0 {
		if chosenMs > float64(maxDelay.Milliseconds()) {
			summary.NextDelay = maxDelay
		} else {
			summary.NextDelay = clampDelay(time.Duration(chosenMs)*time.Millisecond, minDelay, maxDelay)
		}
	}
	return summary
}

func extractNumber(v any) float64 {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0
		}
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return 0
		}
		return f
	default:
		return 0
	}
}

func clampDelay(d, minD, maxD time.Duration) time.Duration {
	if d < minD {
		return minD
	}
	if d > maxD {
		return maxD
	}
	return d
}

func (s *SourceScheduler) computeErrorBackoff(errClass sourceBackoffClass, classErrors int) time.Duration {
	var raw time.Duration
	switch errClass {
	case sourceBackoffIMAPAuthFailed:
		switch {
		case classErrors <= 1:
			raw = imapAuthBackoffFirst
		case classErrors == 2:
			raw = imapAuthBackoffSecond
		default:
			raw = imapAuthBackoffMax
		}
	case sourceBackoffIMAPEndpointMismatch:
		raw = computeExpBackoff(imapCredentialMismatchBackoff, s.maxDelay, classErrors)
	default:
		raw = computeExpBackoff(s.initBackoff, s.maxBackoff, classErrors)
	}
	return clampDelay(raw, s.minDelay, s.maxDelay)
}

func computeExpBackoff(base, maxD time.Duration, consecutiveErrors int) time.Duration {
	delay := base
	for i := 1; i < consecutiveErrors; i++ {
		if delay >= maxD/2 {
			return maxD
		}
		delay *= 2
	}
	if delay > maxD {
		return maxD
	}
	return delay
}

func cryptoRandInt63n(n int64) int64 {
	if n <= 1 {
		return 0
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return n / 2
	}
	v := int64(binary.LittleEndian.Uint64(buf[:]) & ((1 << 63) - 1))
	return v % n
}

func mergeCancelContexts(a, b context.Context) (context.Context, context.CancelFunc) {
	if a == nil {
		a = context.Background()
	}
	if b == nil {
		return context.WithCancel(a)
	}
	ctx, cancel := context.WithCancel(a)
	stop := context.AfterFunc(b, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}
