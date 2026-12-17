package application

import (
	"context"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

const (
	DefaultRetentionInitialDelay   = 60 * time.Second
	DefaultRetentionInterval       = 24 * time.Hour
	defaultMaxRetentionMicroBatch  = 20
	retentionEntityMicroBatchLimit = store.DefaultRetentionEntityBatchLimit
	retentionMsgMicroBatchLimit    = store.DefaultRetentionMessageBatchLimit
	retentionEventMicroBatchLimit  = store.DefaultRetentionEventBatchLimit
)

type retentionRunnerOptions struct {
	Store        *store.SQLiteStore
	Clock        domain.Clock
	InitialDelay time.Duration
	Interval     time.Duration
	MaxBatches   int
	DisableAuto  bool
	OnPruned     func(domain.RetentionRunSummary)
	OnError      func(error)
	AfterBatchFn func(batch int)
}

// retentionRunner coordinates automatic periodic retention and manual "Run Now" pruning
// through a single-flight executor with strict shutdown synchronization prior to store.Close().
type retentionRunner struct {
	store        *store.SQLiteStore
	clock        domain.Clock
	initialDelay time.Duration
	interval     time.Duration
	maxBatches   int
	disableAuto  bool
	onPruned     func(domain.RetentionRunSummary)
	onError      func(error)
	afterBatchFn func(batch int)

	sem chan struct{}

	mu         sync.Mutex
	started    bool
	closed     bool
	stopCtx    context.Context
	stopCancel context.CancelFunc
	wg         sync.WaitGroup
}

func newRetentionRunner(opts retentionRunnerOptions) *retentionRunner {
	clk := opts.Clock
	if clk == nil {
		clk = domain.SystemClock{}
	}
	initialDelay := opts.InitialDelay
	if initialDelay <= 0 {
		initialDelay = DefaultRetentionInitialDelay
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = DefaultRetentionInterval
	}
	maxBatches := opts.MaxBatches
	if maxBatches <= 0 {
		maxBatches = defaultMaxRetentionMicroBatch
	}
	stopCtx, stopCancel := context.WithCancel(context.Background())
	return &retentionRunner{
		store:        opts.Store,
		clock:        clk,
		initialDelay: initialDelay,
		interval:     interval,
		maxBatches:   maxBatches,
		disableAuto:  opts.DisableAuto,
		onPruned:     opts.OnPruned,
		onError:      opts.OnError,
		afterBatchFn: opts.AfterBatchFn,
		sem:          make(chan struct{}, 1),
		stopCtx:      stopCtx,
		stopCancel:   stopCancel,
	}
}

func (r *retentionRunner) Start() {
	if r == nil || r.disableAuto {
		return
	}
	r.mu.Lock()
	if r.started || r.closed {
		r.mu.Unlock()
		return
	}
	r.started = true
	r.wg.Add(1)
	r.mu.Unlock()

	go r.autoLoop()
}

func (r *retentionRunner) autoLoop() {
	defer r.wg.Done()

	initTimer := time.NewTimer(r.initialDelay)
	select {
	case <-r.stopCtx.Done():
		initTimer.Stop()
		return
	case <-initTimer.C:
	}

	r.runAutoCycle()

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCtx.Done():
			return
		case <-ticker.C:
			r.runAutoCycle()
		}
	}
}

func (r *retentionRunner) runAutoCycle() {
	// Non-blocking single-flight: skip an auto tick if a manual or prior cycle is active.
	select {
	case r.sem <- struct{}{}:
		defer func() { <-r.sem }()
	default:
		return
	}
	if r.stopCtx.Err() != nil {
		return
	}
	summary, err := r.executeCycle(r.stopCtx)
	if (summary.EntitiesDeleted > 0 || summary.MessagesDeleted > 0) && r.onPruned != nil {
		r.onPruned(summary)
	}
	if err != nil {
		if r.onError != nil && r.stopCtx.Err() == nil {
			r.onError(err)
		}
		return
	}
}

// RunNow executes a manual retention cycle sharing the single-flight executor with auto retention.
func (r *retentionRunner) RunNow(ctx context.Context) (domain.RetentionRunSummary, error) {
	if r == nil || r.store == nil {
		return domain.RetentionRunSummary{}, domain.InvalidArgument("retention store unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return domain.RetentionRunSummary{}, context.Canceled
	}
	r.wg.Add(1)
	r.mu.Unlock()
	defer r.wg.Done()

	runCtx, cancel := mergeCancelContexts(ctx, r.stopCtx)
	defer cancel()

	select {
	case r.sem <- struct{}{}:
		defer func() { <-r.sem }()
	case <-runCtx.Done():
		return domain.RetentionRunSummary{}, runCtx.Err()
	}

	summary, err := r.executeCycle(runCtx)
	if (summary.EntitiesDeleted > 0 || summary.MessagesDeleted > 0) && r.onPruned != nil {
		r.onPruned(summary)
	}
	if err != nil {
		return summary, err
	}
	return summary, nil
}

// Stop cancels all active and scheduled retention work and blocks until every goroutine exits.
// AppService.Close MUST call Stop() BEFORE store.Close().
func (r *retentionRunner) Stop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	alreadyClosed := r.closed
	r.closed = true
	cancel := r.stopCancel
	r.mu.Unlock()

	if !alreadyClosed && cancel != nil {
		cancel()
	}
	r.wg.Wait()
}

func (r *retentionRunner) executeCycle(ctx context.Context) (domain.RetentionRunSummary, error) {
	var summary domain.RetentionRunSummary
	prunedThrough, err := r.store.GetEventsPrunedThroughSeq(ctx)
	if err != nil {
		return domain.RetentionRunSummary{}, err
	}
	summary.EventsPrunedThroughSeq = prunedThrough

	for batch := 0; batch < r.maxBatches; batch++ {
		if err := ctx.Err(); err != nil {
			return summary, err
		}

		// Re-read settings between micro-batches so user updates take effect immediately.
		settings, err := r.store.GetRetentionSettings(ctx)
		if err != nil {
			return summary, err
		}

		now := r.clock.Now().UTC()
		eventCutoff := domain.FormatUTC(now.Add(-time.Duration(settings.EventRetentionDays) * 24 * time.Hour))
		evRes, err := r.store.PruneExpiredEventsBatch(
			ctx,
			eventCutoff,
			settings.EventMinKeepCount,
			retentionEventMicroBatchLimit,
		)
		if err != nil {
			return summary, err
		}
		summary.EventsDeleted += evRes.EventsDeleted
		if evRes.PrunedThroughSeq > summary.EventsPrunedThroughSeq {
			summary.EventsPrunedThroughSeq = evRes.PrunedThroughSeq
		}

		var entRes store.RetentionEntityBatchResult
		if settings.EntityArchiveRetentionEnabled {
			if err := ctx.Err(); err != nil {
				return summary, err
			}
			entityCutoff := domain.FormatUTC(now.Add(-time.Duration(settings.EntityArchiveRetentionDays) * 24 * time.Hour))
			entRes, err = r.store.PruneExpiredEntitiesBatch(
				ctx,
				entityCutoff,
				retentionEntityMicroBatchLimit,
				retentionMsgMicroBatchLimit,
			)
			if err != nil {
				return summary, err
			}
			summary.EntitiesDeleted += entRes.EntitiesDeleted
			summary.MessagesDeleted += entRes.MessagesDeleted
			summary.DeliveriesDeleted += entRes.DeliveriesDeleted
		}

		if evRes.EventsDeleted == 0 && entRes.EntitiesDeleted == 0 && entRes.MessagesDeleted == 0 {
			break
		}

		summary.BatchesExecuted++
		if r.afterBatchFn != nil {
			r.afterBatchFn(summary.BatchesExecuted)
		}
		if batch == r.maxBatches-1 {
			summary.ReachedBatchCap = true
		}
	}

	if (summary.EventsDeleted > 0 || summary.EntitiesDeleted > 0 || summary.MessagesDeleted > 0) && ctx.Err() == nil {
		if err := r.store.RunPostRetentionMaintenance(ctx); err != nil && r.onError != nil {
			r.onError(err)
		}
	}

	return summary, nil
}

func mergeCancelContexts(a, b context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(a)
	stop := context.AfterFunc(b, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}
