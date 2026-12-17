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
	BeforeMarkSendAttempted func(del domain.Delivery)
	BeforeSubmitReport      func(del domain.Delivery)
}

type targetWorker struct {
	targetID string
	wakeCh   chan struct{}

	mu             sync.Mutex
	retryNotBefore time.Time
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
		beforeMarkSendAttempted: opts.BeforeMarkSendAttempted,
		beforeSubmitReport:      opts.BeforeSubmitReport,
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

// WakeAll wakes workers for every active target and any target with pending deliveries.
// No-op before Start() or after Stop() (N1).
func (r *TargetRunner) WakeAll() {
	r.mu.Lock()
	started := r.started
	r.mu.Unlock()
	if !started || r.stopping.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	targets := make(map[string]struct{})
	if cfgs, err := r.manager.store.TargetConfigList(ctx, false); err == nil {
		for _, tc := range cfgs {
			targets[tc.TargetID] = struct{}{}
		}
	}
	pendingStatus := domain.DeliveryStatusPending
	limit := domain.MaxListLimit
	if out, err := r.manager.store.DeliveryList(ctx, domain.DeliveryListInput{
		Status: &pendingStatus,
		Limit:  &limit,
	}); err == nil {
		for _, del := range out.Deliveries {
			targets[del.TargetID] = struct{}{}
		}
	}
	for targetID := range targets {
		r.WakeTarget(targetID)
	}
}

// Stop stops claiming new deliveries immediately, waits for all in-flight deliver calls
// and their DeliveryReport/DeliveryAbandon commits within ctx, and cancels only if ctx expires.
func (r *TargetRunner) Stop(ctx context.Context) {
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

	done := make(chan struct{})
	go func() {
		r.workerWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		r.inflightCancel()
	case <-ctx.Done():
		r.inflightCancel()
		<-done
	}
}

func (r *TargetRunner) runWorker(w *targetWorker) {
	defer r.workerWG.Done()
	for {
		select {
		case <-r.stopCh:
			return
		case <-w.wakeCh:
			if r.stopping.Load() {
				return
			}
			r.drainTarget(w)
		}
	}
}

func (r *TargetRunner) drainTarget(w *targetWorker) {
	for {
		if r.stopping.Load() {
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
		checkCtx, cancelCheck := context.WithTimeout(r.inflightCtx, 2*time.Second)
		targetCfg, tcErr := r.manager.store.TargetConfigGet(checkCtx, w.targetID)
		cancelCheck()
		if tcErr != nil {
			if domain.IsErrorCode(tcErr, domain.ErrCodeNotFound) {
				// Target was soft-deleted (R5-a): call DeliveryClaim to settle any orphaned pending
				// rows via EvaluateRetryEligibility (!send_attempted -> failed, send_attempted -> unknown)
				// with zero outbound requests (destBHits == 0).
				claimCtx, cancelClaim := context.WithTimeout(r.inflightCtx, 2*time.Second)
				_, _ = r.manager.store.DeliveryClaim(claimCtx, domain.DeliveryClaimInput{
					TargetID: w.targetID,
					LeaseTTL: r.leaseTTL,
				})
				cancelClaim()
			}
			return
		}

		inst, instErr := r.manager.store.PluginInstanceGet(r.inflightCtx, targetCfg.PluginInstanceID)
		if instErr != nil {
			return
		}
		if !inst.Enabled || inst.Paused || inst.Status == domain.PluginStatusReapprovalRequired {
			return
		}

		// Pre-claim artifact SHA-256 verification gate: never claim deliveries for a tampered artifact.
		deliverTimeout := r.DeliverTimeout()
		if _, _, _, _, _, _, gateErr := r.manager.verifyInstanceArtifact(r.inflightCtx, inst.InstanceID); gateErr != nil {
			return
		}

		if r.stopping.Load() {
			return
		}

		claimCtx, cancelClaim := context.WithTimeout(r.inflightCtx, 2*time.Second)
		claimOut, claimErr := r.manager.store.DeliveryClaim(claimCtx, domain.DeliveryClaimInput{
			TargetID: w.targetID,
			LeaseTTL: r.leaseTTL,
		})
		cancelClaim()
		if claimErr != nil || claimOut.Delivery == nil || claimOut.Message == nil {
			return
		}

		retryDelay := r.processClaimedDelivery(*claimOut.Delivery, *claimOut.Message, targetCfg.PluginInstanceID, deliverTimeout)
		if retryDelay > 0 {
			w.mu.Lock()
			w.retryNotBefore = time.Now().Add(retryDelay)
			w.mu.Unlock()
		}
	}
}

func (r *TargetRunner) processClaimedDelivery(
	del domain.Delivery,
	msg domain.Message,
	pluginInstanceID string,
	deliverTimeout time.Duration,
) time.Duration {
	r.inflightWG.Add(1)
	defer r.inflightWG.Done()

	if del.ClaimID == nil {
		return 0
	}
	claimID := *del.ClaimID

	// Re-verify artifact SHA-256 & build sandbox BEFORE MarkDeliverySendAttempted (zero outbound I/O).
	inst, sb, runGen, expect, releaseSB, gateErr := r.manager.acquireVerifiedSandboxWithMeta(r.inflightCtx, pluginInstanceID, deliverTimeout)
	defer releaseSB()
	if gateErr != nil {
		// R2-b: If a concurrent plugin upgrade/re-authorization invalidated this pre-send run,
		// release the unsent claim back to pending for the upgraded version without marking unknown
		// or polluting the upgraded instance's error state.
		if errors.Is(gateErr, plugins.ErrRunExpired) {
			r.releaseUnsentClaimForSupersededRun(del, claimID)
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
		markCtx, cancelMark := context.WithTimeout(context.Background(), reportCommitTimeout)
		markedDel, markErr = r.manager.store.MarkDeliverySendAttempted(markCtx, del.ID, claimID)
		cancelMark()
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
	ctx, cancel := context.WithTimeout(context.Background(), reportCommitTimeout)
	released, err := r.manager.store.DeliveryReleaseUnsentClaim(ctx, del.ID, claimID)
	cancel()
	if err == nil && released.Status == domain.DeliveryStatusPending {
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
		r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusFailed, reported, reportErr, false, duration, string(errJSON), redactor, nowISO)
		return 0

	case "unknown":
		var errJSON json.RawMessage
		if _, hasErr := resMap["error"]; hasErr && resMap["error"] != nil {
			errJSON = marshalRedactedErrorField(resMap["error"], "delivery_unknown", "target plugin reported unknown outcome", redactor)
		}
		reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusUnknown, nil, errJSON)
		r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusUnknown, reported, reportErr, false, duration, string(errJSON), redactor, nowISO)
		return 0

	case "abandon":
		var errJSON json.RawMessage
		if _, hasErr := resMap["error"]; hasErr && resMap["error"] != nil {
			errJSON = marshalRedactedErrorField(resMap["error"], "delivery_abandoned", "target plugin requested retry", redactor)
		}
		settled, abandonErr := r.submitAbandon(del, claimID, errJSON)
		r.recordAbandonOutcome(inst.InstanceID, runGen, expect, del.ID, settled, abandonErr, duration, string(errJSON), redactor, nowISO)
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
		r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusUnknown, reported, reportErr, false, duration, string(errJSON), redactor, nowISO)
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
			reported, reportErr := r.submitReport(del, claimID, domain.DeliveryStatusUnknown, nil, errJSON)
			r.recordReportOutcome(inst.InstanceID, runGen, expect, del.ID, domain.DeliveryStatusUnknown, reported, reportErr, false, duration, msg, redactor, nowISO)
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
	ctx, cancel := context.WithTimeout(context.Background(), reportCommitTimeout)
	defer cancel()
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
	ctx, cancel := context.WithTimeout(context.Background(), reportCommitTimeout)
	defer cancel()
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, matched, err := r.manager.store.PluginInstanceRecordRunStateIfMatching(
		ctx,
		instanceID,
		expect,
		pluginStatus,
		&nowISO,
		errPtr,
		nil,
	)
	cancel()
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
	return mustMarshalDeliveryError(code, message)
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
