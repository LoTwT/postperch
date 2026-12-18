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
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

const (
	defaultKeepRunningReason = "PostPerch background lease monitoring and inbox sync"
	defaultShutdownHookTTL   = 5 * time.Second
)

// Options configures NewAppService.
type Options struct {
	BuildInfo              *buildinfo.Info
	Paths                  PathOptions
	Clock                  domain.Clock
	IDGenerator            domain.IDGenerator
	LeaseTTL               time.Duration
	TimerScheduler         service.TimerScheduler
	Secrets                secrets.SecretsStore
	SecretsOptions         secrets.Options
	MCPOptions             *mcpserver.ControllerOptions
	Power                  PowerController
	Autostart              AutostartManager
	SingleInstance         SingleInstanceGuard
	KeepRunningReason      string
	DisableKeepRunning     bool
	PluginResolver         plugins.IPResolver
	PluginSchedulerOptions *scheduler.ManagerOptions
	OfficialCatalog        *official.Catalog
	RetentionInitialDelay  time.Duration
	RetentionInterval      time.Duration
	DisableAutoRetention   bool
	OnRetentionError       func(error)
	OnTimerError           func(error)
	OnEventPanic           service.PanicHandler
	OnStoreHookPanic       func(any)
}

// Option customizes Options passed to NewAppService.
type Option func(*Options)

// WithOfficialCatalog overrides the default read-only official plugin catalog (primarily for tests).
func WithOfficialCatalog(cat *official.Catalog) Option {
	return func(o *Options) {
		if o != nil {
			o.OfficialCatalog = cat
		}
	}
}

type resumeHookEntry struct {
	id uint64
	fn func()
}

type shutdownHookEntry struct {
	id uint64
	fn func(context.Context)
}

type retentionPrunedHookEntry struct {
	id uint64
	fn func(domain.RetentionRunSummary)
}

// AppService is the single-process composition root owning PostPerch Desktop's SQLite store,
// post-commit EventBus, single-alarm lease deadline timer, secrets store, power hooks,
// login autostart controller, single-instance lock, and product build metadata.
type AppService struct {
	buildInfo      buildinfo.Info
	paths          DataPaths
	idGen          domain.IDGenerator
	store          *store.SQLiteStore
	entityService  *service.EntityService
	eventBus       *service.ResourceEventBus
	leaseTimer     *service.NextDeadlineTimer
	retention      *retentionRunner
	pluginManager  *scheduler.Manager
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
	retentionHooks     []retentionPrunedHookEntry

	closeOnce sync.Once
	closeErr  error
}

// NewAppService initializes the Desktop application core and acquires the single-instance lock
// before opening SQLite to prevent concurrent WAL access.
func NewAppService(ctx context.Context, opts Options, optFns ...Option) (*AppService, error) {
	for _, fn := range optFns {
		if fn != nil {
			fn(&opts)
		}
	}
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

	var (
		detachBus   func()
		detachTimer func()
		leaseTimer  *service.NextDeadlineTimer
		bus         *service.ResourceEventBus
	)
	cleanupOnErr := func(releaseGuard bool, st *store.SQLiteStore, releaseKeep func()) {
		if detachTimer != nil {
			detachTimer()
			detachTimer = nil
		}
		if leaseTimer != nil {
			leaseTimer.Stop()
			leaseTimer.Wait()
			leaseTimer = nil
		}
		if detachBus != nil {
			detachBus()
			detachBus = nil
		}
		if bus != nil {
			bus.Close()
			bus = nil
		}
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
		secOpts := opts.SecretsOptions
		if secOpts.Service == "" && paths.KeychainService != "" {
			secOpts.Service = paths.KeychainService
		}
		secStore, err = secrets.NewStore(secOpts)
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
	bus = service.NewResourceEventBus(busOpts...)
	detachBus = bus.AttachStore(st)

	leaseTimer = service.NewNextDeadlineTimer(service.NextDeadlineTimerOptions{
		Store:     st,
		Clock:     opts.Clock,
		Scheduler: opts.TimerScheduler,
		OnError:   opts.OnTimerError,
	})
	detachTimer = leaseTimer.AttachStore(st)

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

	persistedNetSettings, err := st.GetNetworkSettings(ctx)
	if err != nil {
		cleanupOnErr(true, st, releaseKeep)
		return nil, fmt.Errorf("application: load network settings: %w", err)
	}

	mgrOpts := scheduler.ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         secStore,
		Clock:           opts.Clock,
		IDGenerator:     opts.IDGenerator,
		TimerScheduler:  opts.TimerScheduler,
		Resolver:        opts.PluginResolver,
		NetworkSettings: &persistedNetSettings,
		CatalogRootDir:  paths.PluginCatalogDir,
		OfficialCatalog: opts.OfficialCatalog,
		LeaseTTL:        opts.LeaseTTL,
	}
	if opts.PluginSchedulerOptions != nil {
		override := *opts.PluginSchedulerOptions
		if override.DiagnosticCapacity > 0 {
			mgrOpts.DiagnosticCapacity = override.DiagnosticCapacity
		}
		if override.DefaultPollInterval > 0 {
			mgrOpts.DefaultPollInterval = override.DefaultPollInterval
		}
		if override.MinPollDelay > 0 {
			mgrOpts.MinPollDelay = override.MinPollDelay
		}
		if override.MaxPollDelay > 0 {
			mgrOpts.MaxPollDelay = override.MaxPollDelay
		}
		if override.InitialBackoff > 0 {
			mgrOpts.InitialBackoff = override.InitialBackoff
		}
		if override.MaxBackoff > 0 {
			mgrOpts.MaxBackoff = override.MaxBackoff
		}
		if override.ResumeJitterMax > 0 {
			mgrOpts.ResumeJitterMax = override.ResumeJitterMax
		}
		if override.RandInt63n != nil {
			mgrOpts.RandInt63n = override.RandInt63n
		}
		if override.TargetRetryDelay > 0 {
			mgrOpts.TargetRetryDelay = override.TargetRetryDelay
		}
		if override.BeforeMarkSendAttempted != nil {
			mgrOpts.BeforeMarkSendAttempted = override.BeforeMarkSendAttempted
		}
		if override.BeforeSubmitReport != nil {
			mgrOpts.BeforeSubmitReport = override.BeforeSubmitReport
		}
		if override.Resolver != nil {
			mgrOpts.Resolver = override.Resolver
		}
		if override.BaseTransport != nil {
			mgrOpts.BaseTransport = override.BaseTransport
		}
		if override.NetworkSettings != nil {
			mgrOpts.NetworkSettings = override.NetworkSettings
		}
		if override.SystemProxyDetector != nil {
			mgrOpts.SystemProxyDetector = override.SystemProxyDetector
		}
		if override.CatalogRootDir != "" {
			mgrOpts.CatalogRootDir = override.CatalogRootDir
		}
		if override.OfficialCatalog != nil {
			mgrOpts.OfficialCatalog = override.OfficialCatalog
		}
	}
	pluginMgr := scheduler.NewManager(mgrOpts)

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

	idGen := opts.IDGenerator
	if idGen == nil {
		idGen = domain.RandomIDGenerator{}
	}

	svc := &AppService{
		buildInfo:          info,
		paths:              paths,
		idGen:              idGen,
		store:              st,
		entityService:      service.NewEntityService(st),
		eventBus:           bus,
		leaseTimer:         leaseTimer,
		pluginManager:      pluginMgr,
		secrets:            secStore,
		mcp:                mcpCtrl,
		power:              powerCtrl,
		autostart:          autostartMgr,
		singleInstance:     guard,
		detachEventBus:     detachBus,
		detachLeaseTimer:   detachTimer,
		releaseKeepRunning: releaseKeep,
	}

	svc.retention = newRetentionRunner(retentionRunnerOptions{
		Store:        st,
		Clock:        opts.Clock,
		InitialDelay: opts.RetentionInitialDelay,
		Interval:     opts.RetentionInterval,
		DisableAuto:  opts.DisableAutoRetention,
		OnPruned:     svc.handleRetentionPruned,
		OnError:      opts.OnRetentionError,
	})

	svc.RegisterResumeHook(pluginMgr.OnResume)
	svc.RegisterShutdownHook(pluginMgr.Close)

	svc.unsubResume = powerCtrl.OnResume(svc.handleResume)
	svc.unsubSecondInstance = guard.OnSecondInstance(svc.handleSecondInstance)

	// Perform immediate startup recovery of expired leases and arm the single alarm.
	leaseTimer.Start()

	// Start controlled background retention scheduler (shares single-flight executor with manual RunRetentionNow).
	svc.retention.Start()

	// Start plugin manager (loads persisted plugin_instances only; empty by default per §5.3).
	if err := pluginMgr.Start(ctx); err != nil {
		_ = svc.Close()
		return nil, fmt.Errorf("application: start plugin manager: %w", err)
	}

	return svc, nil
}

func (a *AppService) BuildInfo() buildinfo.Info              { return a.buildInfo }
func (a *AppService) Paths() DataPaths                       { return a.paths }
func (a *AppService) Store() *store.SQLiteStore              { return a.store }
func (a *AppService) Entities() *service.EntityService       { return a.entityService }
func (a *AppService) EventBus() *service.ResourceEventBus    { return a.eventBus }
func (a *AppService) LeaseTimer() *service.NextDeadlineTimer { return a.leaseTimer }
func (a *AppService) Plugins() *scheduler.Manager            { return a.pluginManager }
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

// PreviewPlugin statically inspects a single-file plugin and its manifest without executing code.
func (a *AppService) PreviewPlugin(artifactPath, manifestPath string) (*scheduler.PluginPreview, error) {
	return a.pluginManager.PreviewArtifact(artifactPath, manifestPath)
}

// ListOfficialCatalog returns a read-only snapshot of official plugins available in the catalog.
func (a *AppService) ListOfficialCatalog() []official.CatalogItem {
	if a == nil || a.pluginManager == nil {
		return []official.CatalogItem{}
	}
	return a.pluginManager.ListOfficialCatalog()
}

// MaterializeOfficialPlugin atomically materializes an official catalog plugin into the
// immutable content-addressed catalog store without bypassing static review or user approval.
func (a *AppService) MaterializeOfficialPlugin(pluginID string) (string, error) {
	if a == nil || a.pluginManager == nil {
		return "", scheduler.ErrCatalogStoreUnavailable
	}
	return a.pluginManager.MaterializeOfficialPlugin(pluginID)
}

// AvailableOfficialUpgrade reports whether the official catalog contains a newer artifact SHA-256
// for the given installed plugin instance.
func (a *AppService) AvailableOfficialUpgrade(instance domain.PluginInstance) (official.CatalogItem, bool) {
	if a == nil || a.pluginManager == nil {
		return official.CatalogItem{}, false
	}
	return a.pluginManager.AvailableOfficialUpgrade(instance)
}

// GCCatalogArtifacts runs reference-counted garbage collection on the official catalog store.
func (a *AppService) GCCatalogArtifacts(ctx context.Context) (scheduler.CatalogGCResult, error) {
	if a == nil || a.pluginManager == nil {
		return scheduler.CatalogGCResult{}, nil
	}
	return a.pluginManager.GCCatalogArtifacts(ctx)
}

// InstallPlugin authorizes and installs a local single-file plugin instance.
func (a *AppService) InstallPlugin(ctx context.Context, in scheduler.InstallPluginInput) (domain.PluginInstance, error) {
	return a.pluginManager.InstallPlugin(ctx, in)
}

// ReauthorizePlugin re-approves an installed plugin instance against previewed hashes (R7).
func (a *AppService) ReauthorizePlugin(ctx context.Context, in scheduler.ReauthorizePluginInput) (domain.PluginInstance, error) {
	return a.pluginManager.ReauthorizePlugin(ctx, in)
}

// UpdatePluginConfig updates non-secret plugin configuration and bumps target config_revision if applicable.
func (a *AppService) UpdatePluginConfig(ctx context.Context, in scheduler.UpdatePluginConfigInput) (domain.PluginInstance, error) {
	return a.pluginManager.UpdatePluginConfig(ctx, in)
}

// SetPluginSecrets stores write-only secrets for declared secret refs on an installed plugin instance.
func (a *AppService) SetPluginSecrets(ctx context.Context, instanceID string, secretValues map[string]string) error {
	return a.pluginManager.SetPluginSecrets(ctx, instanceID, secretValues)
}

// DeletePluginSecret clears a declared write-only secret ref on an installed plugin instance.
func (a *AppService) DeletePluginSecret(ctx context.Context, instanceID, secretRef string) error {
	return a.pluginManager.DeletePluginSecret(ctx, instanceID, secretRef)
}

// PluginSecretStatus returns configured/unconfigured presence booleans for declared secrets
// without ever returning plaintext secret values.
func (a *AppService) PluginSecretStatus(ctx context.Context, instanceID string) (map[string]bool, error) {
	return a.pluginManager.PluginSecretStatus(ctx, instanceID)
}

// SetPluginEnabled enables or disables an installed plugin instance.
func (a *AppService) SetPluginEnabled(ctx context.Context, instanceID string, enabled bool) (domain.PluginInstance, error) {
	return a.pluginManager.SetPluginEnabled(ctx, instanceID, enabled)
}

// SetPluginPaused pauses or resumes an installed plugin instance.
func (a *AppService) SetPluginPaused(ctx context.Context, instanceID string, paused bool) (domain.PluginInstance, error) {
	return a.pluginManager.SetPluginPaused(ctx, instanceID, paused)
}

// UninstallPlugin removes an installed plugin instance and soft-deletes any bound target config.
func (a *AppService) UninstallPlugin(ctx context.Context, instanceID string) error {
	return a.pluginManager.UninstallPlugin(ctx, instanceID)
}

// ListPlugins returns persisted plugin instances (empty by default on fresh install).
func (a *AppService) ListPlugins(ctx context.Context, kind *domain.PluginKind) ([]domain.PluginInstance, error) {
	return a.pluginManager.ListPlugins(ctx, kind)
}

// GetPlugin retrieves one persisted plugin instance by ID.
func (a *AppService) GetPlugin(ctx context.Context, instanceID string) (domain.PluginInstance, error) {
	return a.pluginManager.GetPlugin(ctx, instanceID)
}

// TestPluginConnection executes a plugin's read-only testConnection hook.
func (a *AppService) TestPluginConnection(ctx context.Context, instanceID string) (any, error) {
	return a.pluginManager.TestPluginConnection(ctx, instanceID)
}

// SyncPluginNow triggers an immediate non-overlapping sync for a Source plugin instance.
func (a *AppService) SyncPluginNow(ctx context.Context, instanceID string) (scheduler.SourceRunSummary, error) {
	return a.pluginManager.SyncNow(ctx, instanceID)
}

// SyncAllEnabledSources triggers an immediate non-overlapping sync across every enabled,
// non-paused Source plugin instance that does not require re-authorization.
func (a *AppService) SyncAllEnabledSources(ctx context.Context) map[string]error {
	if a == nil || a.pluginManager == nil {
		return nil
	}
	return a.pluginManager.SyncAllEnabledSources(ctx)
}

// OnPluginStateChange registers a listener notified whenever plugin inventory, authorization,
// configuration, or runtime execution status changes.
func (a *AppService) OnPluginStateChange(fn func()) func() {
	if a == nil || a.pluginManager == nil {
		return func() {}
	}
	return a.pluginManager.SubscribeChanges(fn)
}

// SchemaVersion returns the Desktop SQLite schema version supported by this build.
func (a *AppService) SchemaVersion() int {
	return store.SupportedSchemaVersion
}

// GetNetworkSettings reads the persisted desktop-wide proxy and TUN Fake-IP settings.
func (a *AppService) GetNetworkSettings(ctx context.Context) (domain.NetworkSettings, error) {
	if a == nil || a.store == nil {
		return domain.DefaultNetworkSettings(), nil
	}
	return a.store.GetNetworkSettings(ctx)
}

// UpdateNetworkSettings validates, persists, and immediately applies desktop-wide proxy and
// TUN Fake-IP settings to all active/cached plugin sandboxes without restarting the app.
func (a *AppService) UpdateNetworkSettings(ctx context.Context, in domain.NetworkSettings) (domain.NetworkSettings, error) {
	if a == nil || a.store == nil {
		return domain.NetworkSettings{}, domain.InvalidArgument("application store unavailable")
	}
	saved, err := a.store.SetNetworkSettings(ctx, in)
	if err != nil {
		return domain.NetworkSettings{}, err
	}
	if a.pluginManager != nil {
		if err := a.pluginManager.UpdateNetworkSettings(saved); err != nil {
			return domain.NetworkSettings{}, err
		}
	}
	return saved, nil
}

// GetPluginDiagnostics returns bounded, redacted run/log/network diagnostics for a plugin instance.
func (a *AppService) GetPluginDiagnostics(instanceID string) scheduler.PluginDiagnostics {
	return a.pluginManager.GetDiagnostics(instanceID)
}

// CreateDelivery creates an outbound delivery bound to an active target configuration.
func (a *AppService) CreateDelivery(ctx context.Context, in domain.DeliveryCreateInput) (domain.DeliveryCreateOutput, error) {
	return a.store.DeliveryCreate(ctx, in)
}

// CreateDeliveryReplacingPendingDispatch atomically checks that an unresolved pending_dispatches
// row still has no materialized delivery and still binds to the active target instance, creates
// the replacement delivery under NewRequestID, and deletes OldRequestID in one SQLite transaction.
func (a *AppService) CreateDeliveryReplacingPendingDispatch(
	ctx context.Context,
	in domain.DeliveryCreateReplacingPendingDispatchInput,
) (domain.DeliveryCreateOutput, error) {
	return a.store.DeliveryCreateReplacingPendingDispatch(ctx, in)
}

// GetDelivery fetches a single delivery record by ID (lazily settling expired leases).
func (a *AppService) GetDelivery(ctx context.Context, deliveryID string) (domain.Delivery, error) {
	return a.store.DeliveryGet(ctx, deliveryID)
}

// ListDeliveries queries delivery records with optional filters.
func (a *AppService) ListDeliveries(ctx context.Context, in domain.DeliveryListInput) (domain.DeliveryListOutput, error) {
	return a.store.DeliveryList(ctx, in)
}

// HasAnyDeliveryHistory reports whether any delivery history record exists on a pure read path
// without acquiring the SQLite write lock or triggering lazy lease settlement.
func (a *AppService) HasAnyDeliveryHistory(ctx context.Context) (bool, error) {
	return a.store.HasAnyDeliveryHistory(ctx)
}

// ListTargetConfigs lists active (or all) target configurations.
func (a *AppService) ListTargetConfigs(ctx context.Context, includeDeleted bool) ([]domain.TargetConfig, error) {
	return a.store.TargetConfigList(ctx, includeDeleted)
}

// GetTargetConfigByInstanceID retrieves a target configuration by its immutable instance_id,
// including soft-deleted tombstone records for historical delivery display.
func (a *AppService) GetTargetConfigByInstanceID(ctx context.Context, instanceID string) (domain.TargetConfig, error) {
	return a.store.TargetConfigGetByInstanceID(ctx, instanceID)
}

// NextRequestID generates a fresh unique request_id for an outbound dispatch intent.
func (a *AppService) NextRequestID() string {
	if a == nil || a.idGen == nil {
		return domain.RandomIDGenerator{}.NextID()
	}
	return a.idGen.NextID()
}

// CreatePendingDispatch persists an independent local outbound dispatch intent keyed by request_id.
func (a *AppService) CreatePendingDispatch(ctx context.Context, in domain.PendingDispatchCreateInput) (domain.PendingDispatch, error) {
	return a.store.PendingDispatchCreate(ctx, in)
}

// GetPendingDispatch retrieves a persisted pending dispatch intent by request_id.
func (a *AppService) GetPendingDispatch(ctx context.Context, requestID string) (domain.PendingDispatch, error) {
	return a.store.PendingDispatchGet(ctx, requestID)
}

// ListPendingDispatches lists persisted pending dispatch intents matching optional filters.
func (a *AppService) ListPendingDispatches(ctx context.Context, in domain.PendingDispatchListInput) ([]domain.PendingDispatch, error) {
	return a.store.PendingDispatchList(ctx, in)
}

// DeletePendingDispatch deletes a settled or manually cleared pending dispatch intent by request_id.
func (a *AppService) DeletePendingDispatch(ctx context.Context, requestID string) error {
	return a.store.PendingDispatchDelete(ctx, requestID)
}

// ReconcilePendingDispatch checks whether a persisted pending dispatch intent has a matching
// delivery record in SQLite without ever automatically replaying or creating a delivery.
func (a *AppService) ReconcilePendingDispatch(ctx context.Context, requestID string) (domain.PendingDispatchReconcileResult, error) {
	return a.store.PendingDispatchReconcile(ctx, requestID)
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

// GetSource retrieves a source identity record by source_key.
func (a *AppService) GetSource(ctx context.Context, sourceKey string) (domain.Source, error) {
	return a.entityService.GetSource(ctx, sourceKey)
}

// ListSources lists active and/or tombstoned logical sources.
func (a *AppService) ListSources(ctx context.Context, in domain.SourceListInput) ([]domain.Source, error) {
	return a.entityService.ListSources(ctx, in)
}

// ListTombstonedSources lists restorable tombstoned sources (excluding unknown plugin_id="" orphans).
func (a *AppService) ListTombstonedSources(ctx context.Context, pluginID string) ([]domain.Source, error) {
	return a.entityService.ListTombstonedSources(ctx, pluginID)
}

// SetSourceAutoArchiveOnTerminal toggles the opt-in terminal auto-archive setting for a source.
func (a *AppService) SetSourceAutoArchiveOnTerminal(ctx context.Context, sourceKey string, enabled bool) (domain.Source, error) {
	return a.entityService.SetSourceAutoArchiveOnTerminal(ctx, sourceKey, enabled)
}

// ListEntities queries inbox entities with filters and stable (last_activity_at DESC, id DESC) keyset pagination.
func (a *AppService) ListEntities(ctx context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
	return a.entityService.ListEntities(ctx, in)
}

// GetEntity retrieves an entity, its head snapshot, and bounded recent observation summaries.
func (a *AppService) GetEntity(ctx context.Context, in domain.EntityGetInput) (domain.EntityGetOutput, error) {
	return a.entityService.GetEntity(ctx, in)
}

// SetEntityRead marks an entity read or unread.
func (a *AppService) SetEntityRead(ctx context.Context, in domain.EntitySetReadInput) (domain.Entity, error) {
	return a.entityService.SetEntityRead(ctx, in)
}

// TriageEntity executes an atomic entity triage update with human protection, CAS, and optional based_on_seq.
func (a *AppService) TriageEntity(ctx context.Context, in domain.EntityTriageInput) (domain.Entity, error) {
	return a.entityService.TriageEntity(ctx, in)
}

// BatchTriageEntities executes a human-only multi-select batch triage update inside one transaction.
func (a *AppService) BatchTriageEntities(ctx context.Context, in domain.EntityBatchTriageInput) (domain.EntityBatchResult, error) {
	return a.entityService.BatchTriageEntities(ctx, in)
}

// BatchSetEntitiesRead executes a human-only multi-select batch read/unread update inside one transaction.
func (a *AppService) BatchSetEntitiesRead(ctx context.Context, in domain.EntityBatchSetReadInput) (domain.EntityBatchResult, error) {
	return a.entityService.BatchSetEntitiesRead(ctx, in)
}

// GetRetentionSettings reads the persisted controlled retention & pruning policy.
func (a *AppService) GetRetentionSettings(ctx context.Context) (domain.RetentionSettings, error) {
	if a == nil || a.store == nil {
		return domain.DefaultRetentionSettings(), nil
	}
	return a.store.GetRetentionSettings(ctx)
}

// UpdateRetentionSettings validates and persists the desktop retention & pruning policy.
func (a *AppService) UpdateRetentionSettings(ctx context.Context, in domain.RetentionSettings) (domain.RetentionSettings, error) {
	if a == nil || a.store == nil {
		return domain.RetentionSettings{}, domain.InvalidArgument("application store unavailable")
	}
	return a.store.SetRetentionSettings(ctx, in)
}

// RunRetentionNow triggers an immediate controlled pruning cycle through the shared single-flight runner.
func (a *AppService) RunRetentionNow(ctx context.Context) (domain.RetentionRunSummary, error) {
	if a == nil || a.retention == nil {
		return domain.RetentionRunSummary{}, domain.InvalidArgument("retention runner unavailable")
	}
	return a.retention.RunNow(ctx)
}

// OnRetentionPruned registers an internal UI refresh signal notified whenever a retention run
// actually deletes entities (without emitting synthetic business events).
func (a *AppService) OnRetentionPruned(fn func(domain.RetentionRunSummary)) func() {
	if a == nil || fn == nil {
		return func() {}
	}
	a.hookMu.Lock()
	a.nextHookID++
	id := a.nextHookID
	a.retentionHooks = append(a.retentionHooks, retentionPrunedHookEntry{id: id, fn: fn})
	a.hookMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			a.hookMu.Lock()
			defer a.hookMu.Unlock()
			for i, entry := range a.retentionHooks {
				if entry.id == id {
					a.retentionHooks = append(a.retentionHooks[:i], a.retentionHooks[i+1:]...)
					break
				}
			}
		})
	}
}

func (a *AppService) handleRetentionPruned(summary domain.RetentionRunSummary) {
	if a.eventBus != nil && (summary.EntitiesDeleted > 0 || summary.MessagesDeleted > 0) {
		a.eventBus.NotifyResourceURIs(domain.ResourceURIInbox)
	}

	a.hookMu.RLock()
	hooks := make([]func(domain.RetentionRunSummary), len(a.retentionHooks))
	for i, entry := range a.retentionHooks {
		hooks[i] = entry.fn
	}
	a.hookMu.RUnlock()

	for _, fn := range hooks {
		invokeSafe(func() { fn(summary) })
	}
}

// ObserveEntity applies either a silent observed update or appends a new observation with 7x4 triage linkage.
func (a *AppService) ObserveEntity(ctx context.Context, in domain.EntityObserveInput) (domain.EntityObserveOutput, error) {
	return a.entityService.ObserveEntity(ctx, in)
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
		a.retentionHooks = nil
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
		if a.retention != nil {
			a.retention.Stop()
		}
		if a.detachEventBus != nil {
			a.detachEventBus()
		}
		if a.eventBus != nil {
			a.eventBus.Close()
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
