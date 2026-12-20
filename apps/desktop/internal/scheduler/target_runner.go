package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

const (
	defaultTargetLeaseTTL    = 30 * time.Second
	maxTargetRetryDelay      = 5 * time.Minute
	reportCommitTimeout      = 5 * time.Second
	deliverTimeoutRatioNumer = 45
	deliverTimeoutRatioDenom = 100
)

// TargetRunnerOptions configures TargetRunner timing and test hooks.
type TargetRunnerOptions struct {
	LeaseTTL                time.Duration
	DefaultRetryDelay       time.Duration
	beforeMarkSendAttempted func(del domain.Delivery)
	beforeSubmitReport      func(del domain.Delivery)
}

type targetWorker struct {
	targetID   string
	wakeCh     chan struct{}
	retireCh   chan struct{}
	retireOnce sync.Once
	retired    atomic.Bool

	mu               sync.Mutex
	retryNotBefore   time.Time
	retiredInstances []string
}

// TargetRunner is the host-managed delivery runner implementing:
//   - event-driven wakeup (zero idle polling) via ResourceEventBus
//   - startup expired-lease recovery & pending queue resumption
//   - serial per-target DeliveryClaim -> artifact SHA-256 gate -> MarkDeliverySendAttempted (R5-a/b)
//     -> sandbox deliver(delivery, message) (< lease_ttl * 0.5) -> DeliveryReport / DeliveryAbandon
//   - strict snake_case delivery_id payload (F19) & redacted receipts/errors
//   - graceful shutdown that stops new claims immediately and waits for in-flight deliver + report
type TargetRunner struct {
	manager                 *Manager
	leaseTTL                time.Duration
	defaultRetryDelay       time.Duration
	beforeMarkSendAttempted func(del domain.Delivery)
	beforeSubmitReport      func(del domain.Delivery)
	afterDeliveryClaim      func(del domain.Delivery) // unexported deterministic test hook (nil in production)

	stopCh         chan struct{}
	stopping       atomic.Bool
	inflightCtx    context.Context
	inflightCancel context.CancelFunc

	mu         sync.Mutex
	started    bool
	unsubBus   func()
	workers    map[string]*targetWorker
	workerWG   sync.WaitGroup
	inflightWG sync.WaitGroup
}

func newTargetRunner(mgr *Manager, opts TargetRunnerOptions) *TargetRunner {
	leaseTTL := opts.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultTargetLeaseTTL
	}
	inflightCtx, inflightCancel := context.WithCancel(context.Background())
	return &TargetRunner{
		manager:                 mgr,
		leaseTTL:                leaseTTL,
		defaultRetryDelay:       opts.DefaultRetryDelay,
		beforeMarkSendAttempted: opts.beforeMarkSendAttempted,
		beforeSubmitReport:      opts.beforeSubmitReport,
		stopCh:                  make(chan struct{}),
		inflightCtx:             inflightCtx,
		inflightCancel:          inflightCancel,
		workers:                 make(map[string]*targetWorker),
	}
}

// DeliverTimeout returns the strict per-attempt deliver() execution timeout (< lease_ttl * 0.5).
func (r *TargetRunner) DeliverTimeout() time.Duration {
	return computeDeliverTimeout(r.leaseTTL)
}

func computeDeliverTimeout(leaseTTL time.Duration) time.Duration {
	if leaseTTL <= 2*time.Millisecond {
		return time.Millisecond
	}
	d := (leaseTTL * deliverTimeoutRatioNumer) / deliverTimeoutRatioDenom
	half := leaseTTL / 2
	if d >= half {
		d = half - time.Millisecond
	}
	if d < time.Millisecond {
		d = time.Millisecond
	}
	return d
}

// Start executes startup expired-lease recovery, subscribes to post-commit delivery.pending
// events, and wakes workers for all targets with pending deliveries.
// No background worker is ever started before Start() is called (N1).
func (r *TargetRunner) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.started || r.stopping.Load() {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()

	// Startup / crash recovery: settle any expired claimed leases before subscribing or waking workers.
	if _, err := r.manager.store.RecoverExpiredLeases(ctx); err != nil {
		return fmt.Errorf("target runner startup recover expired leases: %w", err)
	}

	r.mu.Lock()
	if r.started || r.stopping.Load() {
		r.mu.Unlock()
		return nil
	}
	r.started = true
	if r.manager.eventBus != nil {
		r.unsubBus = r.manager.eventBus.SubscribeEvents(func(events []domain.DomainEvent) {
			if r.stopping.Load() {
				return
			}
			for _, ev := range events {
				if ev.Type == domain.EventDeliveryPending && ev.TargetID != nil && *ev.TargetID != "" {
					r.WakeTarget(*ev.TargetID)
				}
			}
		})
	}
	r.mu.Unlock()

	r.WakeAll()
	return nil
}

// WakeTarget signals (and lazily starts) the serial worker for targetID.
// No-op before Start() or after Stop() (N1).
func (r *TargetRunner) WakeTarget(targetID string) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" || r.stopping.Load() {
		return
	}

	r.mu.Lock()
	if !r.started || r.stopping.Load() {
		r.mu.Unlock()
		return
	}
	w, ok := r.workers[targetID]
	if !ok {
		w = &targetWorker{
			targetID: targetID,
			wakeCh:   make(chan struct{}, 1),
			retireCh: make(chan struct{}),
		}
		r.workers[targetID] = w
		r.workerWG.Add(1)
		go r.runWorker(w)
	}
	r.mu.Unlock()

	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// RetireTarget gracefully exits any active worker for a soft-deleted/uninstalled targetID,
// removes its entry from r.workers, and settles any orphaned pending deliveries via R5-a (P2-11).
func (r *TargetRunner) RetireTarget(targetID string) {
	r.RetireTargetInstance(targetID, "")
}

// RetireTargetInstance gracefully exits any active worker for a soft-deleted/uninstalled targetID,
// removes its entry from r.workers, and settles orphaned pending deliveries strictly scoped to
// targetInstanceID (R2: never touching a newly reinstalled target reusing the same target_id).
func (r *TargetRunner) RetireTargetInstance(targetID, targetInstanceID string) {
	targetID = strings.TrimSpace(targetID)
	targetInstanceID = strings.TrimSpace(targetInstanceID)
	if targetID == "" {
		return
	}

	r.mu.Lock()
	started := r.started
	stopping := r.stopping.Load()
	w, ok := r.workers[targetID]
	if ok {
		// R2-a.1: Keep w registered in r.workers[targetID] until w finishes its current
		// in-flight delivery and detaches itself in runWorker() so at most one worker ever
		// runs concurrently for targetID (preserving strict per-target serial delivery).
		if targetInstanceID != "" {
			w.mu.Lock()
			w.retiredInstances = append(w.retiredInstances, targetInstanceID)
			w.mu.Unlock()
		}
		w.retired.Store(true)
		w.retireOnce.Do(func() { close(w.retireCh) })
	}
	r.mu.Unlock()

	if stopping {
		return
	}
	if targetInstanceID != "" {
		// Always settle orphaned pending rows for this soft-deleted target_instance_id
		// strictly scoped to targetInstanceID (never touching a reinstalled target).
		r.settleOrphanedTargetInstance(targetInstanceID)
		// R2-a.1: Only spawn a fresh worker here when NO live worker exists for targetID.
		// If a live worker exists, runWorker() hands off to a new worker strictly after
		// finishing its in-flight delivery and removing itself from r.workers[targetID].
		if !ok {
			r.wakeTargetIfActiveWorkRemains(targetID)
		}
		return
	}
	if ok || !started {
		return
	}
	// Legacy fallback when caller did not provide targetInstanceID: only settle if targetID has no
	// active config (never claiming for a newly reinstalled target).
	checkCtx, releaseCheck, allowed := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
	if !allowed {
		return
	}
	_, tcErr := r.manager.store.TargetConfigGet(checkCtx, targetID)
	releaseCheck()
	if !domain.IsErrorCode(tcErr, domain.ErrCodeNotFound) {
		return
	}
	claimCtx, releaseClaim, allowed := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
	if !allowed {
		return
	}
	_, _ = r.manager.store.DeliveryClaim(claimCtx, domain.DeliveryClaimInput{
		TargetID: targetID,
		LeaseTTL: r.leaseTTL,
	})
	releaseClaim()
}

func (r *TargetRunner) settleOrphanedTargetInstance(targetInstanceID string) {
	targetInstanceID = strings.TrimSpace(targetInstanceID)
	if targetInstanceID == "" || r.stopping.Load() {
		return
	}
	ctx, release, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
	if !ok {
		return
	}
	_, _ = r.manager.store.SettleOrphanedPendingDeliveriesForTargetInstance(ctx, targetInstanceID)
	release()
}

func (r *TargetRunner) settleRetiredTargetInstances(w *targetWorker) {
	if w == nil || r.stopping.Load() {
		return
	}
	w.mu.Lock()
	ids := append([]string(nil), w.retiredInstances...)
	w.mu.Unlock()
	if len(ids) > 0 {
		for _, targetInstanceID := range ids {
			r.settleOrphanedTargetInstance(targetInstanceID)
		}
		return
	}
	// Legacy retire path without an explicit targetInstanceID: settle only if no active target
	// exists for w.targetID so a reinstalled target is never touched.
	checkCtx, releaseCheck, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
	if !ok {
		return
	}
	_, tcErr := r.manager.store.TargetConfigGet(checkCtx, w.targetID)
	releaseCheck()
	if !domain.IsErrorCode(tcErr, domain.ErrCodeNotFound) {
		return
	}
	claimCtx, releaseClaim, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
	if !ok {
		return
	}
	_, _ = r.manager.store.DeliveryClaim(claimCtx, domain.DeliveryClaimInput{
		TargetID: w.targetID,
		LeaseTTL: r.leaseTTL,
	})
	releaseClaim()
}

// wakeTargetIfActiveWorkRemains re-arms a fresh worker for targetID after an old worker retires
// whenever a newly reinstalled active Target reusing targetID has pending/expired deliveries
// whose wakeup may have been routed to the retiring worker (R2-a).
func (r *TargetRunner) wakeTargetIfActiveWorkRemains(targetID string) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" || r.stopping.Load() {
		return
	}
	r.mu.Lock()
	started := r.started
	_, hasWorker := r.workers[targetID]
	r.mu.Unlock()
	if !started || hasWorker || r.stopping.Load() {
		return
	}

	tcCtx, releaseTC, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
	if !ok {
		return
	}
	tc, tcErr := r.manager.store.TargetConfigGet(tcCtx, targetID)
	releaseTC()
	if tcErr != nil {
		return
	}

	workCtx, releaseWork, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
	if !ok {
		return
	}
	hasWork, hasWorkErr := r.manager.store.HasPendingOrExpiredDeliveryForTarget(workCtx, targetID)
	releaseWork()
	if hasWorkErr != nil || !hasWork {
		return
	}

	instCtx, releaseInst, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
	if !ok {
		return
	}
	inst, instErr := r.manager.store.PluginInstanceGet(instCtx, tc.PluginInstanceID)
	releaseInst()
	if instErr != nil || !inst.Enabled || inst.Paused || inst.Status == domain.PluginStatusReapprovalRequired {
		return
	}
	r.WakeTarget(targetID)
}

// WakeAll wakes workers for every active target and any target with pending deliveries.
// No-op before Start() or after Stop() (N1).
func (r *TargetRunner) WakeAll() {
	r.mu.Lock()
	started := r.started
	r.mu.Unlock()
	if !started || r.stopping.Load() {
		return
	}

	targets := make(map[string]struct{})
	if cfgCtx, releaseCfg, ok := r.manager.enterStoreAccess(nil, 2*time.Second); ok {
		cfgs, err := r.manager.store.TargetConfigList(cfgCtx, false)
		releaseCfg()
		if err == nil {
			for _, tc := range cfgs {
				targets[tc.TargetID] = struct{}{}
			}
		}
	} else {
		return
	}
	pendingStatus := domain.DeliveryStatusPending
	limit := domain.MaxListLimit
	if listCtx, releaseList, ok := r.manager.enterStoreAccess(nil, 2*time.Second); ok {
		out, err := r.manager.store.DeliveryList(listCtx, domain.DeliveryListInput{
			Status: &pendingStatus,
			Limit:  &limit,
		})
		releaseList()
		if err == nil {
			for _, del := range out.Deliveries {
				targets[del.TargetID] = struct{}{}
			}
		}
	} else {
		return
	}
	for targetID := range targets {
		r.WakeTarget(targetID)
	}
}

// BeginStop immediately prevents new delivery claims and detaches event bus wakeups
// without blocking on in-flight deliveries. Safe to call multiple times.
func (r *TargetRunner) BeginStop() {
	if !r.stopping.Swap(true) {
		r.mu.Lock()
		unsub := r.unsubBus
		r.unsubBus = nil
		r.mu.Unlock()
		if unsub != nil {
			unsub()
		}
		close(r.stopCh)
	}
}

// Stop stops claiming new deliveries immediately, waits for all in-flight deliver calls
// and their DeliveryReport/DeliveryAbandon commits within ctx, and cancels & returns if ctx expires.
func (r *TargetRunner) Stop(ctx context.Context) {
	r.BeginStop()

	done := make(chan struct{})
	go func() {
		r.workerWG.Wait()
		close(done)
	}()

	if ctx == nil {
		<-done
		r.inflightCancel()
		return
	}

	select {
	case <-done:
		r.inflightCancel()
	case <-ctx.Done():
		// R3-b.1: Honor the shutdown ctx budget rather than blocking unconditionally on <-done
		// (which would self-deadlock if a synchronous EventBus listener on a worker goroutine
		// re-entrantly called Manager.Close). Manager.Close subsequently closes sandboxes and
		// seals SQLiteStore access so resuming workers exit cleanly without DB errors.
		r.inflightCancel()
	}
}

func (r *TargetRunner) runWorker(w *targetWorker) {
	defer func() {
		retired := w.retired.Load()
		r.mu.Lock()
		if r.workers[w.targetID] == w {
			delete(r.workers, w.targetID)
		}
		r.mu.Unlock()
		// R2-a.1: Hand off to a fresh worker strictly AFTER removing w from r.workers[targetID]
		// so at most one worker ever executes for targetID at any moment.
		if retired && !r.stopping.Load() {
			r.wakeTargetIfActiveWorkRemains(w.targetID)
		}
		r.workerWG.Done()
	}()
	for {
		select {
		case <-r.stopCh:
			return
		case <-w.retireCh:
			if !r.stopping.Load() {
				r.settleRetiredTargetInstances(w)
			}
			return
		case <-w.wakeCh:
			if r.stopping.Load() {
				return
			}
			r.drainTarget(w)
			if w.retired.Load() {
				if !r.stopping.Load() {
					r.settleRetiredTargetInstances(w)
				}
				return
			}
		}
	}
}

type preVerifiedTargetContext struct {
	targetInstanceID string
	inst             domain.PluginInstance
	sb               *plugins.Sandbox
	runGen           uint64
	expect           store.PluginApprovalExpectation
	release          func()
}

func (r *TargetRunner) drainTarget(w *targetWorker) {
	for {
		if r.stopping.Load() {
			return
		}
		if w.retired.Load() {
			r.settleRetiredTargetInstances(w)
			return
		}

		// Respect retry_after_ms backoff without busy polling.
		w.mu.Lock()
		waitUntil := w.retryNotBefore
		w.mu.Unlock()
		if !waitUntil.IsZero() {
			wait := time.Until(waitUntil)
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-r.stopCh:
					timer.Stop()
					return
				case <-w.retireCh:
					timer.Stop()
				case <-timer.C:
				}
			}
			w.mu.Lock()
			if !w.retryNotBefore.After(time.Now()) {
				w.retryNotBefore = time.Time{}
			}
			w.mu.Unlock()
		}
		if r.stopping.Load() {
			return
		}

		// Check active TargetConfig & its plugin instance governance BEFORE claiming.
		checkCtx, releaseCheck, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
		if !ok {
			return
		}
		targetCfg, tcErr := r.manager.store.TargetConfigGet(checkCtx, w.targetID)
		releaseCheck()
		if tcErr != nil {
			if domain.IsErrorCode(tcErr, domain.ErrCodeNotFound) {
				// Target was soft-deleted (R5-a): call DeliveryClaim to settle any orphaned pending
				// rows via EvaluateRetryEligibility (!send_attempted -> failed, send_attempted -> unknown)
				// with zero outbound requests (destBHits == 0).
				if claimCtx, releaseClaim, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second); ok {
					_, _ = r.manager.store.DeliveryClaim(claimCtx, domain.DeliveryClaimInput{
						TargetID: w.targetID,
						LeaseTTL: r.leaseTTL,
					})
					releaseClaim()
				}
			}
			return
		}

		instCtx, releaseInst, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
		if !ok {
			return
		}
		inst, instErr := r.manager.store.PluginInstanceGet(instCtx, targetCfg.PluginInstanceID)
		releaseInst()
		if instErr != nil {
			return
		}
		if !inst.Enabled || inst.Paused || inst.Status == domain.PluginStatusReapprovalRequired {
			return
		}

		// P2-12: Fast read-only check before artifact disk read / Keychain IPC so idle wakes
		// and post-delivery loop termination skip redundant verification work.
		hasWorkCtx, releaseHasWork, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
		if !ok {
			return
		}
		hasWork, hasWorkErr := r.manager.store.HasPendingOrExpiredDeliveryForTarget(hasWorkCtx, w.targetID)
		releaseHasWork()
		if hasWorkErr != nil || !hasWork {
			return
		}

		// Pre-claim artifact SHA-256 verification & sandbox acquisition: never claim deliveries
		// for a tampered artifact, and reuse the verified sandbox when the claimed delivery binds
		// to the same target instance & generation (P2-12: avoids redundant disk read / Keychain IPC).
		deliverTimeout := r.DeliverTimeout()
		preInst, preSB, preRunGen, preExpect, preRelease, gateErr := r.manager.acquireVerifiedSandboxWithMeta(
			r.inflightCtx,
			inst.InstanceID,
			deliverTimeout,
		)
		if gateErr != nil {
			preRelease()
			if errors.Is(gateErr, plugins.ErrRedactionUnavailable) && !errors.Is(gateErr, plugins.ErrApprovalRequired) {
				r.manager.recordRun(inst.InstanceID, RunRecord{
					Timestamp:    r.manager.clock.Now().UTC(),
					Hook:         "deliver",
					Success:      false,
					Outcome:      "precheck_deferred",
					ErrorSummary: safeRedactionUnavailableSummary,
				})
				retryDelay := r.defaultRetryDelay
				if retryDelay <= 0 {
					retryDelay = 5 * time.Second
				}
				w.mu.Lock()
				w.retryNotBefore = time.Now().Add(retryDelay)
				w.mu.Unlock()
				continue
			}
			return
		}
		if !preInst.Enabled || preInst.Paused || preInst.Status == domain.PluginStatusReapprovalRequired {
			preRelease()
			return
		}

		if r.stopping.Load() || w.retired.Load() {
			preRelease()
			if w.retired.Load() && !r.stopping.Load() {
				r.settleRetiredTargetInstances(w)
			}
			return
		}

		claimCtx, releaseClaim, ok := r.manager.enterStoreAccess(r.inflightCtx, 2*time.Second)
		if !ok {
			preRelease()
			return
		}
		claimOut, claimErr := r.manager.store.DeliveryClaim(claimCtx, domain.DeliveryClaimInput{
			TargetID: w.targetID,
			LeaseTTL: r.leaseTTL,
		})
		releaseClaim()
		if claimErr != nil || claimOut.Delivery == nil || claimOut.Message == nil {
			preRelease()
			return
		}
		if hook := r.afterDeliveryClaim; hook != nil {
			hook(*claimOut.Delivery)
		}

		preCtx := &preVerifiedTargetContext{
			targetInstanceID: targetCfg.InstanceID,
			inst:             preInst,
			sb:               preSB,
			runGen:           preRunGen,
			expect:           preExpect,
			release:          preRelease,
		}
		retryDelay := r.processClaimedDeliveryWithPreCtx(*claimOut.Delivery, *claimOut.Message, preCtx, deliverTimeout)
		if retryDelay > 0 {
			w.mu.Lock()
			w.retryNotBefore = time.Now().Add(retryDelay)
			w.mu.Unlock()
		}
		if w.retired.Load() {
			if !r.stopping.Load() {
				r.settleRetiredTargetInstances(w)
			}
			return
		}
	}
}

func (r *TargetRunner) processClaimedDelivery(
	del domain.Delivery,
	msg domain.Message,
	pluginInstanceID string,
	deliverTimeout time.Duration,
) time.Duration {
	return r.processClaimedDeliveryWithPreCtx(del, msg, &preVerifiedTargetContext{
		targetInstanceID: "",
		inst:             domain.PluginInstance{InstanceID: pluginInstanceID},
	}, deliverTimeout)
}

func (r *TargetRunner) processClaimedDeliveryWithPreCtx(
	del domain.Delivery,
	msg domain.Message,
	preCtx *preVerifiedTargetContext,
	deliverTimeout time.Duration,
) time.Duration {
	r.inflightWG.Add(1)
	defer r.inflightWG.Done()

	if del.ClaimID == nil {
		if preCtx != nil && preCtx.release != nil {
			preCtx.release()
		}
		return 0
	}
	claimID := *del.ClaimID

	var (
		inst      domain.PluginInstance
		sb        *plugins.Sandbox
		runGen    uint64
		expect    store.PluginApprovalExpectation
		releaseSB func()
		gateErr   error
	)

	// P2-12: Always resolve the authoritative plugin_instance_id from del.TargetInstanceID to
	// avoid reinstall TOCTOU. Reuse preCtx when target_instance_id and generation still match.
	if preCtx != nil &&
		preCtx.sb != nil &&
		preCtx.targetInstanceID == del.TargetInstanceID &&
		r.manager.isInstanceGenCurrent(preCtx.inst.InstanceID, preCtx.runGen) {
		inst = preCtx.inst
		sb = preCtx.sb
		runGen = preCtx.runGen
		expect = preCtx.expect
		releaseSB = preCtx.release
	} else {
		if preCtx != nil && preCtx.release != nil {
			preCtx.release()
		}
		pluginInstanceID := ""
		if del.TargetInstanceID != "" {
			lookupCtx, releaseLookup, ok := r.manager.enterStoreAccess(nil, 2*time.Second)
			if !ok {
				return 0
			}
			tc, tcErr := r.manager.store.TargetConfigGetByInstanceID(lookupCtx, del.TargetInstanceID)
			releaseLookup()
			if tcErr == nil {
				pluginInstanceID = tc.PluginInstanceID
			} else if preCtx != nil && preCtx.inst.InstanceID != "" && preCtx.sb == nil {
				// Fallback only for direct white-box test calls without target_configs lookup.
				pluginInstanceID = preCtx.inst.InstanceID
			} else {
				r.releaseUnsentClaimForSupersededRun(del, claimID)
				return 0
			}
		} else if preCtx != nil {
			pluginInstanceID = preCtx.inst.InstanceID
		}
		inst, sb, runGen, expect, releaseSB, gateErr = r.manager.acquireVerifiedSandboxWithMeta(r.inflightCtx, pluginInstanceID, deliverTimeout)
	}
	if releaseSB == nil {
		releaseSB = func() {}
	}
	defer releaseSB()
	if gateErr != nil {
		// R2-b, P1-14, & P1-7: If a concurrent upgrade, disable, pause, graceful shutdown, or
		// temporary secret backend unavailability (ErrRedactionUnavailable without approval error)
		// prevented pre-send sandbox acquisition, release the unsent claim back to pending without
		// settling to failed/unknown or polluting instance error state.
		isTransientRedaction := errors.Is(gateErr, plugins.ErrRedactionUnavailable) &&
			!errors.Is(gateErr, plugins.ErrApprovalRequired)
		if errors.Is(gateErr, plugins.ErrRunExpired) ||
			errors.Is(gateErr, plugins.ErrInstanceClosed) ||
			errors.Is(gateErr, plugins.ErrInstanceDisabled) ||
			isTransientRedaction {
			wake := errors.Is(gateErr, plugins.ErrRunExpired)
			r.releaseUnsentClaim(del, claimID, wake)
			if isTransientRedaction {
				if inst.InstanceID != "" {
					r.manager.recordRun(inst.InstanceID, RunRecord{
						Timestamp:    r.manager.clock.Now().UTC(),
						Hook:         "deliver",
						Success:      false,
						DeliveryID:   del.ID,
						Outcome:      "released_pending",
						ErrorSummary: safeRedactionUnavailableSummary,
					})
				}
				retryDelay := r.defaultRetryDelay
				if retryDelay <= 0 {
					retryDelay = 5 * time.Second
				}
				return retryDelay
			}
			return 0
		}
		redactor, redactorErr := r.manager.buildInstanceRedactor(context.Background(), inst)
		redactedSummary := safeRedactSummary(redactor, redactorErr, gateErr, maxErrorSummaryBytes)
		errJSON := mustMarshalDeliveryError("plugin_unavailable", redactedSummary)
		outcome := domain.DeliveryStatusFailed
		if del.SendAttempted {
			outcome = domain.DeliveryStatusUnknown
		}
		reported, reportErr := r.submitReport(del, claimID, outcome, nil, errJSON)
		// R9: Pre-send approval gate failure already persisted authorization status (e.g.,
		// reapproval_required). Record delivery settlement diagnostics without resetting
		// plugin_instances.status back to idle.
		r.recordGateFailureReportOutcome(inst.InstanceID, del.ID, outcome, reported, reportErr, redactedSummary, redactor, redactorErr)
		return 0
	}

	// R1: Re-validate instance governance after sandbox acquisition/re-acquisition so a Target
	// paused/disabled between DeliveryClaim and MarkDeliverySendAttempted releases its unsent
	// claim back to pending without incrementing attempt_count or invoking deliver().
	if !inst.Enabled || inst.Paused || inst.Status == domain.PluginStatusReapprovalRequired {
		r.releaseUnsentClaim(del, claimID, false)
		return 0
	}

	// Optional deterministic test hook for injecting target config updates/deletions/upgrades
	// in the exact window between DeliveryClaim and MarkDeliverySendAttempted.
	if r.beforeMarkSendAttempted != nil {
		r.beforeMarkSendAttempted(del)
	}

	// R5-a / R5-b + R2-b gate: serialize generation re-check and MarkDeliverySendAttempted under
	// lifecycleMu so an upgrade closing the v1 sandbox can never slip between the generation check
	// and setting send_attempted=true. If superseded before send, release the unsent claim without
	// calling MarkDeliverySendAttempted, without settling to unknown, and without polluting v2.
	unlockLifecycle := r.manager.lockInstanceLifecycle(inst.InstanceID)
	supersededBeforeSend := !r.manager.isInstanceGenCurrent(inst.InstanceID, runGen)
	var (
		markedDel domain.Delivery
		markErr   error
	)
	if !supersededBeforeSend {
		if markCtx, releaseMark, ok := r.manager.enterStoreAccess(nil, reportCommitTimeout); ok {
			markedDel, markErr = r.manager.store.MarkDeliverySendAttempted(markCtx, del.ID, claimID)
			releaseMark()
		} else {
			supersededBeforeSend = true
		}
	}
	unlockLifecycle()

	if supersededBeforeSend {
		r.releaseUnsentClaimForSupersededRun(del, claimID)
		return 0
	}

	if markErr != nil {
		// Config changed/deleted or lease expired -> store ALREADY committed EvaluateRetryEligibility
		// settlement (!send_attempted -> failed; historical send_attempted -> unknown).
		// NEVER invoke plugin deliver() -> destBHits == 0!
		if r.manager.isInstanceGenCurrent(inst.InstanceID, runGen) {
			r.manager.recordRun(inst.InstanceID, RunRecord{
				Timestamp:    r.manager.clock.Now().UTC(),
				Hook:         "deliver",
				Success:      false,
				DeliveryID:   del.ID,
				Outcome:      string(markedDel.Status),
				ErrorSummary: redactAndTruncateError(sb.Redactor(), markErr, maxErrorSummaryBytes),
			})
		}
		return 0
	}
	del = markedDel

	// Build strict snake_case payloads (F19: delivery_id, never deliveryId).
	deliveryPayload := buildDeliveryPayload(del)
	messagePayload := buildMessagePayload(msg)

	// Invoke deliver(delivery, message) with strict timeout < lease_ttl * 0.5.
	deliverCtx, cancelDeliver := context.WithTimeout(r.inflightCtx, deliverTimeout)
	start := time.Now()
	rawResult, callErr := sb.Call(deliverCtx, "deliver", deliveryPayload, messagePayload)
	cancelDeliver()
	duration := time.Since(start)

	nowISO := domain.FormatUTC(r.manager.clock.Now())
	redactor := sb.Redactor()

	if callErr != nil {
		return r.handleDeliverError(inst, runGen, expect, del, claimID, callErr, redactor, duration, nowISO)
	}
	return r.handleDeliverResult(inst, runGen, expect, del, claimID, rawResult, redactor, duration, nowISO)
}

func (r *TargetRunner) releaseUnsentClaimForSupersededRun(del domain.Delivery, claimID string) {
	r.releaseUnsentClaim(del, claimID, true)
}

func (r *TargetRunner) releaseUnsentClaim(del domain.Delivery, claimID string, wake bool) {
	ctx, releaseDB, ok := r.manager.enterStoreAccess(nil, reportCommitTimeout)
	if !ok {
		return
	}
	released, err := r.manager.store.DeliveryReleaseUnsentClaim(ctx, del.ID, claimID)
	releaseDB()
	if wake && err == nil && released.Status == domain.DeliveryStatusPending {
		r.WakeTarget(del.TargetID)
	}
}

func (r *TargetRunner) handleDeliverResult(
	inst domain.PluginInstance,
	runGen uint64,
	expect store.PluginApprovalExpectation,
	del domain.Delivery,
	claimID string,
	rawResult any,
	redactor *plugins.Redactor,
	duration time.Duration,
	nowISO string,
) time.Duration {
	resMap, ok := rawResult.(map[string]any)
	if !ok || resMap == nil {
		errJSON := mustMarshalDeliveryError("invalid_plugin_result", "target deliver() returned non-object result")
		reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusUnknown, nil, errJSON)
		r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusUnknown, reported, reportErr, false, duration, "invalid_plugin_result", redactor, nowISO)
		return 0
	}

	outcomeStr, _ := resMap["outcome"].(string)
	outcomeStr = strings.ToLower(strings.TrimSpace(outcomeStr))

	switch outcomeStr {
	case "delivered":
		receiptJSON := marshalRedactedReceipt(resMap["receipt"], del.ID, redactor)
		reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusDelivered, receiptJSON, nil)
		r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusDelivered, reported, reportErr, true, duration, "", redactor, nowISO)
		return 0

	case "failed":
		errJSON := marshalRedactedErrorField(resMap["error"], "delivery_failed", "target plugin reported delivery failure", redactor)
		reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusFailed, nil, errJSON)
		r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusFailed, reported, reportErr, false, duration, formatDeliveryErrorSummary(errJSON), redactor, nowISO)
		return 0

	case "unknown":
		var errJSON json.RawMessage
		if _, hasErr := resMap["error"]; hasErr && resMap["error"] != nil {
			errJSON = marshalRedactedErrorField(resMap["error"], "delivery_unknown", "target plugin reported unknown outcome", redactor)
		}
		reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusUnknown, nil, errJSON)
		r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusUnknown, reported, reportErr, false, duration, formatDeliveryErrorSummary(errJSON), redactor, nowISO)
		return 0

	case "abandon":
		var errJSON json.RawMessage
		if _, hasErr := resMap["error"]; hasErr && resMap["error"] != nil {
			errJSON = marshalRedactedErrorField(resMap["error"], "delivery_abandoned", "target plugin requested retry", redactor)
		}
		settled, abandonErr := r.submitAbandon(del, claimID, errJSON)
		r.recordAbandonOutcome(inst.InstanceID, runGen, expect, del.ID, settled, abandonErr, duration, formatDeliveryErrorSummary(errJSON), redactor, nowISO)
		if abandonErr == nil && settled.Status == domain.DeliveryStatusPending {
			if retryMs := extractNumber(resMap["retry_after_ms"]); retryMs > 0 {
				return clampDelay(time.Duration(retryMs)*time.Millisecond, 10*time.Millisecond, maxTargetRetryDelay)
			}
			return r.defaultRetryDelay
		}
		return 0

	default:
		errJSON := mustMarshalDeliveryError("invalid_plugin_outcome", fmt.Sprintf("unsupported deliver() outcome %q", outcomeStr))
		reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusUnknown, nil, errJSON)
		r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusUnknown, reported, reportErr, false, duration, formatDeliveryErrorSummary(errJSON), redactor, nowISO)
		return 0
	}
}

func (r *TargetRunner) handleDeliverError(
	inst domain.PluginInstance,
	runGen uint64,
	expect store.PluginApprovalExpectation,
	del domain.Delivery,
	claimID string,
	callErr error,
	redactor *plugins.Redactor,
	duration time.Duration,
	nowISO string,
) time.Duration {
	phase, mayHaveSent := plugins.ClassifyNetworkError(callErr)
	msg := safeRedactSummary(redactor, nil, callErr, maxErrorSummaryBytes)

	var netErr *plugins.NetworkError
	isNetErr := errors.As(callErr, &netErr) ||
		errors.Is(callErr, plugins.ErrSSRFBlocked) ||
		errors.Is(callErr, plugins.ErrDomainDenied) ||
		errors.Is(callErr, plugins.ErrRedirectBlocked) ||
		errors.Is(callErr, plugins.ErrResponseTooLarge) ||
		errors.Is(callErr, plugins.ErrUnsupportedEncoding) ||
		errors.Is(callErr, context.DeadlineExceeded) ||
		errors.Is(callErr, context.Canceled)

	code := "plugin_error"
	if isNetErr && phase != "" {
		code = string(phase)
	}
	msg = stripRedundantCodePrefix(code, msg)
	errJSON := mustMarshalDeliveryError(code, msg)

	if isNetErr {
		switch phase {
		case plugins.PhaseSSRFBlocked, plugins.PhaseDomainDenied, plugins.PhaseRedirectBlocked, plugins.PhaseTLSError:
			// Only provably pre-send policy/TLS rejections (!mayHaveSent) settle as failed.
			// If the request may already have reached upstream (e.g. redirect_blocked after POST
			// received a 3xx response), settle conservatively as unknown.
			outcome := domain.DeliveryStatusFailed
			if mayHaveSent {
				outcome = domain.DeliveryStatusUnknown
			}
			reported, reportErr := r.submitReport(del, claimID, outcome, nil, errJSON)
			r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, outcome, reported, reportErr, false, duration, msg, redactor, nowISO)
			return 0

		case plugins.PhaseDNS, plugins.PhaseConnectRefused:
			// Pre-send transient error: retry when delivery_id has remaining attempts; else failed (or unknown if mayHaveSent).
			if del.TargetIdempotency == domain.TargetIdempotencyDeliveryID && del.AttemptCount < del.MaxAttempts {
				settled, abandonErr := r.submitAbandon(del, claimID, errJSON)
				r.recordAbandonOutcome(inst.InstanceID, runGen, expect, del.ID, settled, abandonErr, duration, msg, redactor, nowISO)
				if abandonErr == nil && settled.Status == domain.DeliveryStatusPending {
					return r.defaultRetryDelay
				}
				return 0
			}
			outcome := domain.DeliveryStatusFailed
			if mayHaveSent {
				outcome = domain.DeliveryStatusUnknown
			}
			reported, reportErr := r.submitReport(del, claimID, outcome, nil, errJSON)
			r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, outcome, reported, reportErr, false, duration, msg, redactor, nowISO)
			return 0

		case plugins.PhaseResponseTooLarge, plugins.PhaseUnsupportedEncoding:
			// Post-send rejection (upstream already received request; 0 bytes exposed to JS).
			reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusUnknown, nil, errJSON)
			r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusUnknown, reported, reportErr, false, duration, msg, redactor, nowISO)
			return 0

		case plugins.PhaseTimeout, plugins.PhaseReadInterrupted, plugins.PhaseNetworkError:
			// Uncertain post-send / timeout: retry via Abandon for delivery_id targets (which
			// re-evaluates R5-a/b and settles to unknown if config changed or max_attempts reached).
			if del.TargetIdempotency == domain.TargetIdempotencyDeliveryID && del.AttemptCount < del.MaxAttempts {
				settled, abandonErr := r.submitAbandon(del, claimID, errJSON)
				r.recordAbandonOutcome(inst.InstanceID, runGen, expect, del.ID, settled, abandonErr, duration, msg, redactor, nowISO)
				if abandonErr == nil && settled.Status == domain.DeliveryStatusPending {
					return r.defaultRetryDelay
				}
				return 0
			}
			// Provably pre-send (!mayHaveSent) network/timeout failures settle cleanly as failed
			// instead of falsely escalating to manual-intervention unknown.
			outcome := domain.DeliveryStatusUnknown
			if !mayHaveSent {
				outcome = domain.DeliveryStatusFailed
			}
			reported, reportErr := r.submitReport(del, claimID, outcome, nil, errJSON)
			r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, outcome, reported, reportErr, false, duration, msg, redactor, nowISO)
			return 0
		}
	}

	// Non-network runtime error after send_attempted=true -> conservatively report unknown.
	reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusUnknown, nil, errJSON)
	r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusUnknown, reported, reportErr, false, duration, msg, redactor, nowISO)
	return 0
}

func (r *TargetRunner) submitReport(
	del domain.Delivery,
	claimID string,
	outcome domain.DeliveryStatus,
	receiptJSON, errorJSON json.RawMessage,
) (domain.Delivery, error) {
	if r.beforeSubmitReport != nil {
		r.beforeSubmitReport(del)
	}
	ctx, releaseDB, ok := r.manager.enterStoreAccess(nil, reportCommitTimeout)
	if !ok {
		return domain.Delivery{}, plugins.ErrInstanceClosed
	}
	defer releaseDB()
	return r.manager.store.DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  del.ID,
		ClaimID:     claimID,
		Outcome:     outcome,
		ReceiptJSON: receiptJSON,
		ErrorJSON:   errorJSON,
	})
}

func (r *TargetRunner) submitAbandon(
	del domain.Delivery,
	claimID string,
	errorJSON json.RawMessage,
) (domain.Delivery, error) {
	if r.beforeSubmitReport != nil {
		r.beforeSubmitReport(del)
	}
	ctx, releaseDB, ok := r.manager.enterStoreAccess(nil, reportCommitTimeout)
	if !ok {
		return domain.Delivery{}, plugins.ErrInstanceClosed
	}
	defer releaseDB()
	return r.manager.store.DeliveryAbandon(ctx, domain.DeliveryAbandonInput{
		DeliveryID: del.ID,
		ClaimID:    claimID,
		ErrorJSON:  errorJSON,
	})
}

// recordGateFailureReportOutcome records delivery-settlement diagnostics for a pre-send
// approval/sandbox gate failure without mutating plugin_instances.status (preserving
// reapproval_required / disabled authorization state, R9).
func (r *TargetRunner) recordGateFailureReportOutcome(
	instanceID, deliveryID string,
	requestedOutcome domain.DeliveryStatus,
	persisted domain.Delivery,
	reportErr error,
	gateErrSummary string,
	redactor *plugins.Redactor,
	redactorErr error,
) {
	if instanceID == "" {
		return
	}
	outcomeLabel := string(persisted.Status)
	errSummary := gateErrSummary
	if reportErr != nil {
		errSummary = safeRedactSummary(redactor, redactorErr, reportErr, maxErrorSummaryBytes)
		outcomeLabel = "report_error"
		if domain.IsErrorCode(reportErr, domain.ErrCodeClaimNotActive) {
			if persisted.Status != "" {
				outcomeLabel = "claim_not_active:" + string(persisted.Status)
			} else {
				outcomeLabel = "claim_not_active"
			}
		}
	} else if outcomeLabel == "" {
		outcomeLabel = string(requestedOutcome)
	}
	r.manager.recordRun(instanceID, RunRecord{
		Timestamp:    r.manager.clock.Now().UTC(),
		Hook:         "deliver",
		Success:      false,
		DeliveryID:   deliveryID,
		Outcome:      outcomeLabel,
		ErrorSummary: errSummary,
	})
}

// recordReportOutcome records diagnostics strictly reflecting the persisted core outcome (R9):
// never records delivered/success when DeliveryReport fails (claim_not_active or DB error).
func (r *TargetRunner) recordReportOutcome(
	instanceID string,
	runGen uint64,
	expect store.PluginApprovalExpectation,
	deliveryID string,
	requestedOutcome domain.DeliveryStatus,
	persisted domain.Delivery,
	reportErr error,
	wantSuccess bool,
	duration time.Duration,
	deliverErrSummary string,
	redactor *plugins.Redactor,
	nowISO string,
) {
	if reportErr != nil {
		redactedErr := redactAndTruncateError(redactor, reportErr, maxErrorSummaryBytes)
		outcomeLabel := "report_error"
		if domain.IsErrorCode(reportErr, domain.ErrCodeClaimNotActive) {
			if persisted.Status != "" {
				outcomeLabel = "claim_not_active:" + string(persisted.Status)
			} else {
				outcomeLabel = "claim_not_active"
			}
		}
		r.recordTargetRun(instanceID, runGen, expect, deliveryID, outcomeLabel, false, duration, redactedErr, nowISO, domain.PluginStatusError)
		return
	}

	finalOutcome := string(persisted.Status)
	if finalOutcome == "" {
		finalOutcome = string(requestedOutcome)
	}
	isSuccess := wantSuccess && persisted.Status == domain.DeliveryStatusDelivered
	r.recordTargetRun(instanceID, runGen, expect, deliveryID, finalOutcome, isSuccess, duration, deliverErrSummary, nowISO, domain.PluginStatusIdle)
}

func (r *TargetRunner) recordAbandonOutcome(
	instanceID string,
	runGen uint64,
	expect store.PluginApprovalExpectation,
	deliveryID string,
	persisted domain.Delivery,
	abandonErr error,
	duration time.Duration,
	deliverErrSummary string,
	redactor *plugins.Redactor,
	nowISO string,
) {
	if abandonErr != nil {
		redactedErr := redactAndTruncateError(redactor, abandonErr, maxErrorSummaryBytes)
		outcomeLabel := "abandon_error"
		if domain.IsErrorCode(abandonErr, domain.ErrCodeClaimNotActive) {
			if persisted.Status != "" {
				outcomeLabel = "claim_not_active:" + string(persisted.Status)
			} else {
				outcomeLabel = "claim_not_active"
			}
		}
		r.recordTargetRun(instanceID, runGen, expect, deliveryID, outcomeLabel, false, duration, redactedErr, nowISO, domain.PluginStatusError)
		return
	}
	r.recordTargetRun(instanceID, runGen, expect, deliveryID, string(persisted.Status), false, duration, deliverErrSummary, nowISO, domain.PluginStatusIdle)
}

// recordTargetRun persists run state and diagnostics ONLY IF the instance's generation and
// approval snapshot still match (runGen, expect), preventing any stale pre-upgrade target run
// from writing last_error_summary or overwriting an upgraded instance's status (R2-b).
func (r *TargetRunner) recordTargetRun(
	instanceID string,
	runGen uint64,
	expect store.PluginApprovalExpectation,
	deliveryID, outcome string,
	success bool,
	duration time.Duration,
	errSummary string,
	nowISO string,
	pluginStatus domain.PluginInstanceStatus,
) {
	if instanceID == "" {
		return
	}
	var errPtr *string
	if !success && errSummary != "" {
		s := errSummary
		errPtr = &s
	}

	unlockLifecycle := r.manager.lockInstanceLifecycle(instanceID)
	if !r.manager.isInstanceGenUnchanged(instanceID, runGen) {
		unlockLifecycle()
		return
	}
	ctx, releaseDB, ok := r.manager.enterStoreAccess(nil, 2*time.Second)
	if !ok {
		unlockLifecycle()
		return
	}
	_, matched, err := r.manager.store.PluginInstanceRecordRunStateIfMatching(
		ctx,
		instanceID,
		expect,
		pluginStatus,
		&nowISO,
		errPtr,
		nil,
	)
	releaseDB()
	unlockLifecycle()
	if err == nil && !matched {
		return
	}

	r.manager.recordRun(instanceID, RunRecord{
		Timestamp:    r.manager.clock.Now().UTC(),
		Hook:         "deliver",
		Success:      success,
		Duration:     duration,
		DeliveryID:   deliveryID,
		Outcome:      outcome,
		ErrorSummary: errSummary,
	})
}

// buildDeliveryPayload constructs the strict snake_case delivery payload passed to deliver() (F19).
func buildDeliveryPayload(del domain.Delivery) map[string]any {
	return map[string]any{
		"delivery_id":        del.ID,
		"message_id":         del.MessageID,
		"target_id":          del.TargetID,
		"target_instance_id": del.TargetInstanceID,
		"config_revision":    del.ConfigRevision,
		"target_idempotency": string(del.TargetIdempotency),
		"request_id":         del.RequestID,
		"attempt_count":      del.AttemptCount,
		"max_attempts":       del.MaxAttempts,
		"created_at":         del.CreatedAt,
	}
}

func buildMessagePayload(msg domain.Message) map[string]any {
	out := map[string]any{
		"id":            msg.ID,
		"source_id":     msg.SourceID,
		"external_id":   msg.ExternalID,
		"kind":          msg.Kind,
		"title":         msg.Title,
		"content":       msg.Content,
		"content_type":  string(msg.ContentType),
		"received_at":   msg.ReceivedAt,
		"triage_status": string(msg.TriageStatus),
		"labels":        msg.Labels,
	}
	if msg.OccurredAt != nil {
		out["occurred_at"] = *msg.OccurredAt
	}
	if msg.OriginalURL != nil {
		out["original_url"] = *msg.OriginalURL
	}
	if msg.Summary != nil {
		out["summary"] = *msg.Summary
	}
	if len(msg.Metadata) > 0 {
		var meta any
		if err := json.Unmarshal(msg.Metadata, &meta); err == nil {
			out["metadata"] = meta
		}
	}
	return out
}

func marshalRedactedReceipt(raw any, deliveryID string, redactor *plugins.Redactor) json.RawMessage {
	var receiptMap map[string]any
	if m, ok := raw.(map[string]any); ok && len(m) > 0 {
		receiptMap = m
	} else {
		receiptMap = map[string]any{
			"status":      "delivered",
			"delivery_id": deliveryID,
		}
	}
	if redactor != nil {
		if redacted, ok := redactor.RedactValue(receiptMap).(map[string]any); ok {
			receiptMap = redacted
		}
	}
	b, err := json.Marshal(receiptMap)
	if err != nil || len(b) == 0 {
		return json.RawMessage(`{"status":"delivered"}`)
	}
	if redactor != nil {
		b = redactor.RedactJSON(b)
	}
	return json.RawMessage(b)
}

func marshalRedactedErrorField(raw any, defaultCode, defaultMessage string, redactor *plugins.Redactor) json.RawMessage {
	code := defaultCode
	message := defaultMessage

	switch x := raw.(type) {
	case map[string]any:
		if c, ok := x["code"].(string); ok && strings.TrimSpace(c) != "" {
			code = strings.TrimSpace(c)
		}
		if m, ok := x["message"].(string); ok && strings.TrimSpace(m) != "" {
			message = strings.TrimSpace(m)
		}
	case string:
		if strings.TrimSpace(x) != "" {
			message = strings.TrimSpace(x)
		}
	}

	if redactor != nil {
		code = redactor.RedactAndTruncate(code, 128)
		message = redactor.RedactAndTruncate(message, maxErrorSummaryBytes)
	}
	if strings.TrimSpace(code) == "" {
		code = defaultCode
	}
	if strings.TrimSpace(message) == "" {
		message = defaultMessage
	}
	message = stripRedundantCodePrefix(code, message)
	return mustMarshalDeliveryError(code, message)
}

// formatDeliveryErrorSummary extracts clean human-readable plain text from a serialized
// DeliveryError JSON payload for plugin_instances.last_error_summary and RunRecord diagnostics (P2-10).
func formatDeliveryErrorSummary(errJSON json.RawMessage) string {
	if len(errJSON) == 0 {
		return ""
	}
	var de domain.DeliveryError
	if err := json.Unmarshal(errJSON, &de); err != nil {
		return strings.TrimSpace(string(errJSON))
	}
	code := strings.TrimSpace(de.Code)
	msg := stripRedundantCodePrefix(code, strings.TrimSpace(de.Message))
	if msg != "" {
		return msg
	}
	return code
}

func stripRedundantCodePrefix(code, msg string) string {
	code = strings.TrimSpace(code)
	msg = strings.TrimSpace(msg)
	if code == "" || msg == "" {
		return msg
	}
	prefix := code + ":"
	for strings.HasPrefix(msg, prefix) {
		rest := strings.TrimSpace(strings.TrimPrefix(msg, prefix))
		if rest == "" {
			return msg
		}
		msg = rest
	}
	return msg
}

func mustMarshalDeliveryError(code, message string) json.RawMessage {
	b, err := json.Marshal(domain.DeliveryError{
		Code:    code,
		Message: message,
	})
	if err != nil {
		return json.RawMessage(`{"code":"internal_error","message":"delivery error"}`)
	}
	return json.RawMessage(b)
}
