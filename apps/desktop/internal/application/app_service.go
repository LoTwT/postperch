package application

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

const (
	defaultKeepRunningReason = "PostPerch background lease monitoring and inbox sync"
	defaultShutdownHookTTL   = 5 * time.Second
)

// Options configures NewAppService.
type Options struct {
	BuildInfo          *buildinfo.Info
	Paths              PathOptions
	Clock              domain.Clock
	IDGenerator        domain.IDGenerator
	LeaseTTL           time.Duration
	TimerScheduler     service.TimerScheduler
	Secrets            secrets.SecretsStore
	SecretsOptions     secrets.Options
	MCPOptions         *mcpserver.ControllerOptions
	Power              PowerController
	Autostart          AutostartManager
	SingleInstance     SingleInstanceGuard
	KeepRunningReason  string
	DisableKeepRunning bool
	OnTimerError       func(error)
	OnEventPanic       service.PanicHandler
	OnStoreHookPanic   func(any)
}

type resumeHookEntry struct {
	id uint64
	fn func()
}

type shutdownHookEntry struct {
	id uint64
	fn func(context.Context)
}

// AppService is the single-process composition root owning PostPerch Desktop's SQLite store,
// post-commit EventBus, single-alarm lease deadline timer, secrets store, power hooks,
// login autostart controller, single-instance lock, and product build metadata.
type AppService struct {
	buildInfo      buildinfo.Info
	paths          DataPaths
	store          *store.SQLiteStore
	eventBus       *service.ResourceEventBus
	leaseTimer     *service.NextDeadlineTimer
	secrets        secrets.SecretsStore
	mcp            *mcpserver.Controller
	power          PowerController
	autostart      AutostartManager
	singleInstance SingleInstanceGuard

	detachEventBus      func()
	detachLeaseTimer    func()
	unsubResume         func()
	unsubSecondInstance func()
	releaseKeepRunning  func()

	hookMu             sync.RWMutex
	nextHookID         uint64
	resumeHooks        []resumeHookEntry
	shutdownHooks      []shutdownHookEntry
	secondInstanceSubs []secondInstanceEntry

	closeOnce sync.Once
	closeErr  error
}

// NewAppService initializes the Desktop application core and acquires the single-instance lock
// before opening SQLite to prevent concurrent WAL access.
func NewAppService(ctx context.Context, opts Options) (*AppService, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	info := buildinfo.Current()
	if opts.BuildInfo != nil {
		info = *opts.BuildInfo
	}

	paths, err := ResolveDataPaths(opts.Paths)
	if err != nil {
		return nil, err
	}

	guard := opts.SingleInstance
	if guard == nil {
		guard = NewFileSingleInstanceGuard(paths.LockPath)
	}
	acquired, err := guard.Acquire()
	if err != nil {
		return nil, fmt.Errorf("application: acquire single-instance lock: %w", err)
	}
	if !acquired {
		return nil, ErrAlreadyRunning
	}

	cleanupOnErr := func(releaseGuard bool, st *store.SQLiteStore, releaseKeep func()) {
		if releaseKeep != nil {
			releaseKeep()
		}
		if st != nil {
			_ = st.Close()
		}
		if releaseGuard {
			_ = guard.Release()
		}
	}

	secStore := opts.Secrets
	if secStore == nil {
		secStore, err = secrets.NewStore(opts.SecretsOptions)
		if err != nil {
			cleanupOnErr(true, nil, nil)
			return nil, fmt.Errorf("application: initialize secrets store: %w", err)
		}
	}

	st, err := store.Open(ctx, store.Options{
		DBPath:      paths.DBPath,
		Clock:       opts.Clock,
		IDGenerator: opts.IDGenerator,
		LeaseTTL:    opts.LeaseTTL,
		OnHookPanic: opts.OnStoreHookPanic,
	})
	if err != nil {
		cleanupOnErr(true, nil, nil)
		return nil, fmt.Errorf("application: open sqlite store: %w", err)
	}

	var busOpts []service.EventBusOption
	if opts.OnEventPanic != nil {
		busOpts = append(busOpts, service.WithPanicHandler(opts.OnEventPanic))
	}
	bus := service.NewResourceEventBus(busOpts...)
	detachBus := bus.AttachStore(st)

	leaseTimer := service.NewNextDeadlineTimer(service.NextDeadlineTimerOptions{
		Store:     st,
		Clock:     opts.Clock,
		Scheduler: opts.TimerScheduler,
		OnError:   opts.OnTimerError,
	})
	detachTimer := leaseTimer.AttachStore(st)

	powerCtrl := opts.Power
	if powerCtrl == nil {
		powerCtrl = NewMyGoPowerController()
	}
	autostartMgr := opts.Autostart
	if autostartMgr == nil {
		autostartMgr = NewMyGoAutostartManager()
	}

	var releaseKeep func()
	if !opts.DisableKeepRunning {
		reason := opts.KeepRunningReason
		if reason == "" {
			reason = defaultKeepRunningReason
		}
		releaseKeep = powerCtrl.KeepRunning(reason)
	}

	var mcpOpts mcpserver.ControllerOptions
	if opts.MCPOptions != nil {
		mcpOpts = *opts.MCPOptions
	}
	mcpOpts.Store = st
	mcpOpts.EventBus = bus
	mcpOpts.Secrets = secStore
	if mcpOpts.ServerVersion == "" {
		mcpOpts.ServerVersion = info.ProductVersion
	}
	mcpCtrl := mcpserver.NewController(mcpOpts)

	svc := &AppService{
		buildInfo:          info,
		paths:              paths,
		store:              st,
		eventBus:           bus,
		leaseTimer:         leaseTimer,
		secrets:            secStore,
		mcp:                mcpCtrl,
		power:              powerCtrl,
		autostart:          autostartMgr,
		singleInstance:     guard,
		detachEventBus:     detachBus,
		detachLeaseTimer:   detachTimer,
		releaseKeepRunning: releaseKeep,
	}

	svc.unsubResume = powerCtrl.OnResume(svc.handleResume)
	svc.unsubSecondInstance = guard.OnSecondInstance(svc.handleSecondInstance)

	// Perform immediate startup recovery of expired leases and arm the single alarm.
	leaseTimer.Start()

	return svc, nil
}

func (a *AppService) BuildInfo() buildinfo.Info              { return a.buildInfo }
func (a *AppService) Paths() DataPaths                       { return a.paths }
func (a *AppService) Store() *store.SQLiteStore              { return a.store }
func (a *AppService) EventBus() *service.ResourceEventBus    { return a.eventBus }
func (a *AppService) LeaseTimer() *service.NextDeadlineTimer { return a.leaseTimer }
func (a *AppService) Secrets() secrets.SecretsStore          { return a.secrets }
func (a *AppService) Autostart() AutostartManager            { return a.autostart }
func (a *AppService) MCP() *mcpserver.Controller             { return a.mcp }

// EnableMCP explicitly starts the controlled local loopback Streamable HTTP MCP server.
func (a *AppService) EnableMCP(ctx context.Context, opts mcpserver.EnableOptions) (mcpserver.Status, error) {
	return a.mcp.Enable(ctx, opts)
}

// DisableMCP stops the external MCP server, terminates all SSE streams, and revokes sessions.
func (a *AppService) DisableMCP(ctx context.Context) error {
	return a.mcp.Disable(ctx)
}

// RotateMCPToken rotates the external MCP Bearer token, terminating SSE streams and revoking old sessions.
func (a *AppService) RotateMCPToken(ctx context.Context) (string, error) {
	return a.mcp.RotateToken(ctx)
}

// MCPStatus returns the current external MCP runtime status (never exposing the Bearer token).
func (a *AppService) MCPStatus() mcpserver.Status {
	if a == nil || a.mcp == nil {
		return mcpserver.Status{}
	}
	return a.mcp.Status()
}

// MCPEndpoint returns the active local loopback MCP HTTP endpoint, or "" when disabled.
func (a *AppService) MCPEndpoint() string {
	if a == nil || a.mcp == nil {
		return ""
	}
	return a.mcp.Endpoint()
}

// OnMCPStatusChange registers a listener notified whenever external MCP status changes.
func (a *AppService) OnMCPStatusChange(fn func(mcpserver.Status)) func() {
	if a == nil || a.mcp == nil {
		return func() {}
	}
	return a.mcp.SubscribeStatus(fn)
}

// CreateMessage inserts or deduplicates an inbox message.
func (a *AppService) CreateMessage(ctx context.Context, in domain.MessageCreateInput) (domain.MessageCreateOutput, error) {
	return a.store.MessageCreate(ctx, in)
}

// ListMessages queries inbox messages using keyset pagination.
func (a *AppService) ListMessages(ctx context.Context, in domain.MessageListInput) (domain.MessageListOutput, error) {
	return a.store.MessageList(ctx, in)
}

// GetMessage retrieves a single message by ID along with its delivery summaries.
func (a *AppService) GetMessage(ctx context.Context, messageID string) (domain.MessageGetOutput, error) {
	return a.store.MessageGet(ctx, messageID)
}

// SetMessageRead marks a message read or unread.
func (a *AppService) SetMessageRead(ctx context.Context, in domain.MessageSetReadInput) (domain.Message, error) {
	return a.store.MessageSetRead(ctx, in)
}

// TriageMessage executes an atomic triage update with human protection and CAS.
func (a *AppService) TriageMessage(ctx context.Context, in domain.MessageTriageInput) (domain.Message, error) {
	return a.store.MessageTriage(ctx, in)
}

// ListEvents reads durable domain events inside a single read-only snapshot transaction.
func (a *AppService) ListEvents(ctx context.Context, in domain.EventListInput) (domain.EventListOutput, error) {
	return a.store.EventList(ctx, in)
}

// RegisterResumeHook registers an additional callback invoked after LeaseTimer.OnResume()
// whenever the host wakes from sleep (e.g., for the PR-3b plugin scheduler).
func (a *AppService) RegisterResumeHook(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	a.hookMu.Lock()
	a.nextHookID++
	id := a.nextHookID
	a.resumeHooks = append(a.resumeHooks, resumeHookEntry{id: id, fn: fn})
	a.hookMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			a.hookMu.Lock()
			defer a.hookMu.Unlock()
			for i, entry := range a.resumeHooks {
				if entry.id == id {
					a.resumeHooks = append(a.resumeHooks[:i], a.resumeHooks[i+1:]...)
					break
				}
			}
		})
	}
}

// RegisterShutdownHook registers a pre-core cleanup callback executed in LIFO order at the start
// of Close() (for plugin scheduler and external MCP HTTP server teardown in subsequent PRs).
func (a *AppService) RegisterShutdownHook(fn func(context.Context)) func() {
	if fn == nil {
		return func() {}
	}
	a.hookMu.Lock()
	a.nextHookID++
	id := a.nextHookID
	a.shutdownHooks = append(a.shutdownHooks, shutdownHookEntry{id: id, fn: fn})
	a.hookMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			a.hookMu.Lock()
			defer a.hookMu.Unlock()
			for i, entry := range a.shutdownHooks {
				if entry.id == id {
					a.shutdownHooks = append(a.shutdownHooks[:i], a.shutdownHooks[i+1:]...)
					break
				}
			}
		})
	}
}

// OnSecondInstance registers a callback invoked when a second launch forwards to this instance.
func (a *AppService) OnSecondInstance(fn SecondInstanceHandler) func() {
	if fn == nil {
		return func() {}
	}
	a.hookMu.Lock()
	a.nextHookID++
	id := a.nextHookID
	a.secondInstanceSubs = append(a.secondInstanceSubs, secondInstanceEntry{id: id, fn: fn})
	a.hookMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			a.hookMu.Lock()
			defer a.hookMu.Unlock()
			for i, entry := range a.secondInstanceSubs {
				if entry.id == id {
					a.secondInstanceSubs = append(a.secondInstanceSubs[:i], a.secondInstanceSubs[i+1:]...)
					break
				}
			}
		})
	}
}

func (a *AppService) handleResume() {
	if a.leaseTimer != nil {
		invokeSafe(a.leaseTimer.OnResume)
	}

	a.hookMu.RLock()
	hooks := make([]func(), len(a.resumeHooks))
	for i, entry := range a.resumeHooks {
		hooks[i] = entry.fn
	}
	a.hookMu.RUnlock()

	for _, fn := range hooks {
		invokeSafe(fn)
	}
}

func (a *AppService) handleSecondInstance(args []string, workingDir string) {
	a.hookMu.RLock()
	subs := make([]SecondInstanceHandler, len(a.secondInstanceSubs))
	for i, entry := range a.secondInstanceSubs {
		subs[i] = entry.fn
	}
	a.hookMu.RUnlock()

	for _, fn := range subs {
		invokeSafe(func() { fn(args, workingDir) })
	}
}

// Close executes the strict graceful shutdown sequence:
// 1. Run pre-core shutdown hooks (LIFO)
// 2. Unsubscribe system hooks and stop/wait NextDeadlineTimer
// 3. Wait for and clear ResourceEventBus
// 4. Release Power.KeepRunning
// 5. Close SQLiteStore
// 6. Release SingleInstanceGuard
func (a *AppService) Close() error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		var errs []error

		a.hookMu.Lock()
		shutdownHooks := make([]func(context.Context), len(a.shutdownHooks))
		for i, entry := range a.shutdownHooks {
			shutdownHooks[i] = entry.fn
		}
		a.shutdownHooks = nil
		a.resumeHooks = nil
		a.secondInstanceSubs = nil
		a.hookMu.Unlock()

		if len(shutdownHooks) > 0 {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownHookTTL)
			for i := len(shutdownHooks) - 1; i >= 0; i-- {
				fn := shutdownHooks[i]
				invokeSafe(func() { fn(shutdownCtx) })
			}
			cancel()
		}

		if a.mcp != nil {
			mcpShutdownCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownHookTTL)
			if err := a.mcp.Close(mcpShutdownCtx); err != nil {
				errs = append(errs, err)
			}
			cancel()
		}

		if a.unsubResume != nil {
			a.unsubResume()
		}
		if a.unsubSecondInstance != nil {
			a.unsubSecondInstance()
		}
		if a.detachLeaseTimer != nil {
			a.detachLeaseTimer()
		}
		if a.leaseTimer != nil {
			a.leaseTimer.Stop()
			a.leaseTimer.Wait()
		}
		if a.detachEventBus != nil {
			a.detachEventBus()
		}
		if a.eventBus != nil {
			a.eventBus.Wait()
			a.eventBus.Clear()
		}
		if a.releaseKeepRunning != nil {
			a.releaseKeepRunning()
		}
		if a.store != nil {
			if err := a.store.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if a.singleInstance != nil {
			if err := a.singleInstance.Release(); err != nil {
				errs = append(errs, err)
			}
		}

		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

func invokeSafe(fn func()) {
	if fn == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			_ = r
		}
	}()
	fn()
}
