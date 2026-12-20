package scheduler

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

const (
	defaultDiagnosticCapacity       = 64
	maxErrorSummaryBytes            = 512
	defaultShutdownTimeout          = 5 * time.Second
	safeRedactionUnavailableSummary = "plugin execution failed: secret backend unavailable (details redacted)"
)

// ErrSyncInProgress is returned when SyncNow is invoked for a Source instance that is already syncing.
var ErrSyncInProgress = fmt.Errorf("scheduler: source sync already in progress: %w", plugins.ErrConcurrentCall)

// ErrRedactionUnavailable is returned when the secret backend fails while preparing instance
// secret redaction, forcing a fail-closed safe generic error with zero untrusted detail (R6).
var ErrRedactionUnavailable = plugins.ErrRedactionUnavailable

// PluginPreview is the zero-execution static inspection result returned before user authorization.
type PluginPreview struct {
	Manifest       plugins.Manifest `json:"manifest"`
	ArtifactPath   string           `json:"artifact_path"`
	ArtifactSHA256 string           `json:"artifact_sha256"`
	ManifestHash   string           `json:"manifest_hash"`
}

// InstallPluginInput configures importing and authorizing a single-file local plugin.
// ExpectedArtifactSHA256 and ExpectedManifestHash must come from PreviewArtifact to prevent
// preview-to-install TOCTOU substitution (R7).
type InstallPluginInput struct {
	InstanceID             string                   `json:"instance_id,omitempty"`
	DisplayName            string                   `json:"display_name,omitempty"`
	ArtifactPath           string                   `json:"artifact_path"`
	ManifestPath           string                   `json:"manifest_path,omitempty"`
	ExpectedArtifactSHA256 string                   `json:"expected_artifact_sha256"`
	ExpectedManifestHash   string                   `json:"expected_manifest_hash"`
	Config                 map[string]any           `json:"config,omitempty"`
	Secrets                map[string]string        `json:"secrets,omitempty"`
	Enabled                *bool                    `json:"enabled,omitempty"`
	Paused                 bool                     `json:"paused,omitempty"`
	RestoreSourceKey       string                   `json:"restore_source_key,omitempty"`
	TargetID               string                   `json:"target_id,omitempty"`
	TargetIdempotency      domain.TargetIdempotency `json:"target_idempotency,omitempty"`
	TargetMaxAttempts      int                      `json:"target_max_attempts,omitempty"`
	DestinationMetaJSON    json.RawMessage          `json:"destination_meta_json,omitempty"`
}

// ReauthorizePluginInput re-authorizes an installed plugin instance against the exact
// artifact SHA-256 and manifest hash the user reviewed in PreviewArtifact (R7).
// When NewArtifactPath is non-empty, ReauthorizePlugin atomically switches artifact_path
// to the new content-addressed artifact while strictly enforcing manifest.ID == inst.PluginID
// and manifest.Role == inst.Kind.
type ReauthorizePluginInput struct {
	InstanceID             string `json:"instance_id"`
	NewArtifactPath        string `json:"new_artifact_path,omitempty"`
	ExpectedArtifactSHA256 string `json:"expected_artifact_sha256"`
	ExpectedManifestHash   string `json:"expected_manifest_hash"`
	ManifestPath           string `json:"manifest_path,omitempty"`
}

// UpdatePluginConfigInput updates an installed plugin instance's non-secret configuration.
type UpdatePluginConfigInput struct {
	InstanceID                 string                    `json:"instance_id"`
	Config                     map[string]any            `json:"config"`
	ApproveDerivedHosts        bool                      `json:"approve_derived_hosts,omitempty"`
	ExpectedDerivedFingerprint string                    `json:"expected_derived_fingerprint,omitempty"`
	TargetIdempotency          *domain.TargetIdempotency `json:"target_idempotency,omitempty"`
	TargetMaxAttempts          *int                      `json:"target_max_attempts,omitempty"`
	DestinationMetaJSON        json.RawMessage           `json:"destination_meta_json,omitempty"`
}

// RunRecord captures one bounded, redacted execution diagnostic entry (F17).
type RunRecord struct {
	Timestamp    time.Time     `json:"timestamp"`
	Hook         string        `json:"hook"`
	Trigger      string        `json:"trigger,omitempty"`
	Success      bool          `json:"success"`
	Duration     time.Duration `json:"duration_ms"`
	ErrorSummary string        `json:"error_summary,omitempty"`
	Committed    int           `json:"committed,omitempty"`
	Deduplicated int           `json:"deduplicated,omitempty"`
	DeliveryID   string        `json:"delivery_id,omitempty"`
	Outcome      string        `json:"outcome,omitempty"`
}

// PluginDiagnostics aggregates all bounded per-instance diagnostics (F17).
type PluginDiagnostics struct {
	InstanceID         string                      `json:"instance_id"`
	Runs               []RunRecord                 `json:"runs"`
	Logs               []plugins.LogEntry          `json:"logs"`
	NetworkDiagnostics []plugins.NetworkDiagnostic `json:"network_diagnostics"`
}

// ManagerOptions configures Manager, SourceScheduler, and TargetRunner.
type ManagerOptions struct {
	Store               *store.SQLiteStore
	EventBus            *service.ResourceEventBus
	Secrets             secrets.SecretsStore
	Clock               domain.Clock
	IDGenerator         domain.IDGenerator
	TimerScheduler      service.TimerScheduler
	Resolver            plugins.IPResolver
	BaseTransport       http.RoundTripper
	TLSRootCAs          *x509.CertPool
	RawDialContext      func(ctx context.Context, network, addr string) (net.Conn, error)
	NetworkSettings     *domain.NetworkSettings
	SystemProxyDetector *plugins.SystemProxyDetector
	CatalogRootDir      string
	OfficialCatalog     *official.Catalog
	LeaseTTL            time.Duration
	DiagnosticCapacity  int

	// Source scheduler tuning (all optional with safe production defaults).
	DefaultPollInterval     time.Duration
	MinPollDelay            time.Duration
	MaxPollDelay            time.Duration
	InitialBackoff          time.Duration
	MaxBackoff              time.Duration
	ResumeJitterMax         time.Duration
	SyncAllPerSourceTimeout time.Duration
	RandInt63n              func(n int64) int64

	// Target runner tuning (optional).
	TargetRetryDelay        time.Duration
	beforeMarkSendAttempted func(del domain.Delivery)
	beforeSubmitReport      func(del domain.Delivery)
}

type instanceDiagnostics struct {
	runs *plugins.RingBuffer[RunRecord]
	logs *plugins.RingBuffer[plugins.LogEntry]
	net  *plugins.RingBuffer[plugins.NetworkDiagnostic]
}

type activeProbe struct {
	cancel  context.CancelFunc
	sandbox *plugins.Sandbox
}

type activeRunSandbox struct {
	instanceID string
	sandbox    *plugins.Sandbox
}

type lifecycleLockEntry struct {
	mu   sync.Mutex
	refs int
}

type deletedTargetRef struct {
	targetID         string
	targetInstanceID string
}

// Manager coordinates plugin authorization governance, SHA-256 execution gating,
// bounded diagnostics (F17), Source scheduling, and host-managed Target delivery execution.
type Manager struct {
	store           *store.SQLiteStore
	eventBus        *service.ResourceEventBus
	secProvider     *SecretsStoreProvider
	kvStore         *SQLiteKVStore
	committer       *SQLiteBatchCommitter
	entityLookup    *SQLiteEntityLookupStore
	clock           domain.Clock
	idGen           domain.IDGenerator
	resolver        plugins.IPResolver
	baseTransport   http.RoundTripper
	tlsRootCAs      *x509.CertPool
	rawDialContext  func(ctx context.Context, network, addr string) (net.Conn, error)
	systemProxy     *plugins.SystemProxyDetector
	catalogStore    *CatalogStore
	officialCatalog *official.Catalog
	diagCap         int

	sourceScheduler *SourceScheduler
	targetRunner    *TargetRunner

	mu              sync.Mutex
	lifecycleLocks  map[string]*lifecycleLockEntry // ref-counted per-instance lifecycle serialization lock (R5, R2)
	sandboxes       map[string]*plugins.Sandbox
	sandboxKey      map[string]string // cache key: approvedSHA256 + "|" + configJSON + "|" + networkGen + "|" + runTimeout
	instanceGen     map[string]uint64
	networkSettings domain.NetworkSettings
	networkGen      uint64
	mutating        map[string]int // per-instance revoking-mutation barrier preventing sandbox/probe escape (R8)
	activeRuns      map[uint64]*activeRunSandbox
	nextRunID       uint64
	activeProbes    map[string]map[uint64]*activeProbe
	nextProbeID     uint64
	diags           map[string]*instanceDiagnostics
	started         bool
	closed          bool
	closeCtx        context.Context
	closeCancel     context.CancelFunc
	probeWG         sync.WaitGroup
	adminOpWG       sync.WaitGroup

	// Shutdown barrier for background/cleanup SQLiteStore access: sealed before Manager.Close
	// returns so AppService.Close's store.Close() never races with lingering goroutines (R3).
	storeAccessMu sync.RWMutex
	storeSealed   bool
	storeOpCtx    context.Context
	storeOpCancel context.CancelFunc

	changeMu     sync.RWMutex
	nextChangeID uint64
	changeSubs   []changeSubEntry

	// Unexported deterministic test hooks (always nil in production).
	beforeInstallReserve     func(artifactPath string)
	beforeInstallActivate    func(instanceID string)
	beforeVerifyReadArtifact func(inst domain.PluginInstance)
	beforeReapprovalRecheck  func(inst domain.PluginInstance)
	beforePublishSandbox     func(instanceID string)
	beforeRegisterProbe      func(instanceID string)
}

type changeSubEntry struct {
	id uint64
	fn func()
}

// NewManager constructs a PluginManager with its SourceScheduler and TargetRunner.
// Production startup NEVER embeds or preinstalls any Canary plugins (§5.3).
func NewManager(opts ManagerOptions) *Manager {
	clock := opts.Clock
	if clock == nil {
		clock = domain.SystemClock{}
	}
	idGen := opts.IDGenerator
	if idGen == nil {
		idGen = domain.RandomIDGenerator{}
	}
	diagCap := opts.DiagnosticCapacity
	if diagCap <= 0 {
		diagCap = defaultDiagnosticCapacity
	}
	cat := opts.OfficialCatalog
	if cat == nil {
		cat = official.OfficialCatalog()
	}
	var catStore *CatalogStore
	if strings.TrimSpace(opts.CatalogRootDir) != "" {
		catStore = NewCatalogStore(opts.CatalogRootDir)
	}

	netSettings := domain.DefaultNetworkSettings()
	if opts.NetworkSettings != nil {
		if validated, vErr := domain.ValidateNetworkSettings(*opts.NetworkSettings); vErr == nil {
			netSettings = validated
		}
	}
	sysProxy := opts.SystemProxyDetector
	if sysProxy == nil {
		sysProxy = plugins.NewSystemProxyDetector(plugins.SystemProxyDetectorOptions{})
	}

	closeCtx, closeCancel := context.WithCancel(context.Background())
	storeOpCtx, storeOpCancel := context.WithCancel(context.Background())
	m := &Manager{
		store:           opts.Store,
		eventBus:        opts.EventBus,
		secProvider:     NewSecretsStoreProvider(opts.Secrets),
		clock:           clock,
		idGen:           idGen,
		resolver:        opts.Resolver,
		baseTransport:   opts.BaseTransport,
		tlsRootCAs:      opts.TLSRootCAs,
		rawDialContext:  opts.RawDialContext,
		systemProxy:     sysProxy,
		catalogStore:    catStore,
		officialCatalog: cat,
		diagCap:         diagCap,
		lifecycleLocks:  make(map[string]*lifecycleLockEntry),
		sandboxes:       make(map[string]*plugins.Sandbox),
		sandboxKey:      make(map[string]string),
		instanceGen:     make(map[string]uint64),
		networkSettings: netSettings,
		mutating:        make(map[string]int),
		activeRuns:      make(map[uint64]*activeRunSandbox),
		activeProbes:    make(map[string]map[uint64]*activeProbe),
		diags:           make(map[string]*instanceDiagnostics),
		closeCtx:        closeCtx,
		closeCancel:     closeCancel,
		storeOpCtx:      storeOpCtx,
		storeOpCancel:   storeOpCancel,
	}
	m.kvStore = &SQLiteKVStore{store: opts.Store, gate: m.enterStoreAccess}
	m.committer = &SQLiteBatchCommitter{store: opts.Store, gate: m.enterStoreAccess}
	m.entityLookup = &SQLiteEntityLookupStore{store: opts.Store, gate: m.enterStoreAccess}

	m.sourceScheduler = newSourceScheduler(m, SourceSchedulerOptions{
		Clock:                  clock,
		TimerScheduler:         opts.TimerScheduler,
		DefaultPollInterval:    opts.DefaultPollInterval,
		MinPollDelay:           opts.MinPollDelay,
		MaxPollDelay:           opts.MaxPollDelay,
		InitialBackoff:         opts.InitialBackoff,
		MaxBackoff:             opts.MaxBackoff,
		ResumeJitterMax:        opts.ResumeJitterMax,
		PerInstanceSyncTimeout: opts.SyncAllPerSourceTimeout,
		RandInt63n:             opts.RandInt63n,
	})
	m.targetRunner = newTargetRunner(m, TargetRunnerOptions{
		LeaseTTL:                opts.LeaseTTL,
		DefaultRetryDelay:       opts.TargetRetryDelay,
		beforeMarkSendAttempted: opts.beforeMarkSendAttempted,
		beforeSubmitReport:      opts.beforeSubmitReport,
	})
	return m
}

// SourceScheduler returns the managed SourceScheduler.
func (m *Manager) SourceScheduler() *SourceScheduler { return m.sourceScheduler }

// TargetRunner returns the managed TargetRunner.
func (m *Manager) TargetRunner() *TargetRunner { return m.targetRunner }

// NetworkSettings returns the currently active desktop network settings used for plugin sandboxes.
func (m *Manager) NetworkSettings() domain.NetworkSettings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.networkSettings
}

// UpdateNetworkSettings refreshes the active desktop proxy and TUN Fake-IP settings immediately,
// evicting idle cached sandboxes and monotonically updating EVERY live NetworkGuard (cached,
// in-flight Source/Target runs, and active testConnection probes) so repeated consecutive updates
// converge to the latest settings with zero stale guards.
func (m *Manager) UpdateNetworkSettings(settings domain.NetworkSettings) error {
	validated, err := domain.ValidateNetworkSettings(settings)
	if err != nil {
		return err
	}

	m.mu.Lock()
	m.networkSettings = validated
	m.networkGen++
	targetGen := m.networkGen

	activeSet := make(map[*plugins.Sandbox]struct{}, len(m.activeRuns))
	liveToUpdate := make(map[*plugins.Sandbox]struct{})
	for _, run := range m.activeRuns {
		if run != nil && run.sandbox != nil {
			activeSet[run.sandbox] = struct{}{}
			liveToUpdate[run.sandbox] = struct{}{}
		}
	}
	for _, instProbes := range m.activeProbes {
		for _, p := range instProbes {
			if p != nil && p.sandbox != nil {
				liveToUpdate[p.sandbox] = struct{}{}
			}
		}
	}
	idleToClose := make([]*plugins.Sandbox, 0, len(m.sandboxes))
	for id, sb := range m.sandboxes {
		delete(m.sandboxes, id)
		delete(m.sandboxKey, id)
		if sb == nil {
			continue
		}
		liveToUpdate[sb] = struct{}{}
		if _, inFlight := activeSet[sb]; !inFlight {
			idleToClose = append(idleToClose, sb)
		}
	}
	sysProxy := m.systemProxy
	m.mu.Unlock()

	if sysProxy != nil {
		sysProxy.Invalidate()
	}
	for sb := range liveToUpdate {
		if ng := sb.NetworkGuard(); ng != nil {
			_ = ng.UpdateNetworkConfigGen(targetGen, validated.ProxyMode, validated.ProxyURL, validated.AllowTUNFakeIP)
		}
	}
	for _, sb := range idleToClose {
		sb.Close()
	}
	m.notifyChange()
	return nil
}

// Start loads persisted plugin instances (0 on a fresh install) and starts the Source scheduler
// and Target runner (including expired lease startup recovery).
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return plugins.ErrInstanceClosed
	}
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	m.mu.Unlock()

	// P1-12: Reclaim any Phase-1 install reservation placeholders left behind by a crash.
	if _, err := m.store.PluginInstanceCleanupOrphanReservations(ctx); err != nil {
		m.mu.Lock()
		m.started = false
		m.mu.Unlock()
		return fmt.Errorf("cleanup orphan install reservations: %w", err)
	}

	if err := m.targetRunner.Start(ctx); err != nil {
		m.mu.Lock()
		m.started = false
		m.mu.Unlock()
		return err
	}
	if err := m.sourceScheduler.Start(ctx); err != nil {
		m.mu.Lock()
		m.started = false
		m.mu.Unlock()
		return err
	}
	_, _ = m.GCCatalogArtifacts(ctx)
	return nil
}

// OnResume notifies both the Source scheduler (with bounded random jitter) and the Target runner
// after the host wakes from sleep.
func (m *Manager) OnResume() {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return
	}
	m.sourceScheduler.OnResume()
	m.targetRunner.WakeAll()
}

// Close gracefully shuts down TargetRunner (stopping new claims immediately and waiting for
// in-flight deliver calls within ctx), SourceScheduler, active testConnection probes, and all
// cached sandboxes concurrently so a slow source sync cannot starve delivery shutdown.
func (m *Manager) Close(ctx context.Context) {
	// P1-14: Stop new target claims BEFORE setting m.closed so deliveries aren't freshly claimed
	// right as shutdown begins.
	m.targetRunner.BeginStop()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	var initialProbes []*activeProbe
	for instID, instProbes := range m.activeProbes {
		m.instanceGen[instID]++
		for _, p := range instProbes {
			initialProbes = append(initialProbes, p)
		}
	}
	m.activeProbes = make(map[string]map[uint64]*activeProbe)
	closeCancel := m.closeCancel
	m.mu.Unlock()

	if closeCancel != nil {
		closeCancel()
	}

	for _, p := range initialProbes {
		if p.cancel != nil {
			p.cancel()
		}
		if p.sandbox != nil {
			p.sandbox.Close()
		}
	}

	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer cancel()
	}

	// Stop SourceScheduler, TargetRunner, in-flight testConnection probes, and in-flight
	// administrative writes (InstallPlugin / ReauthorizePlugin) concurrently so slow Source
	// syncs cannot starve TargetRunner or administrative rollback before SQLite closes.
	var stopWG sync.WaitGroup
	stopWG.Add(4)
	go func() {
		defer stopWG.Done()
		m.sourceScheduler.Stop(ctx)
	}()
	go func() {
		defer stopWG.Done()
		m.targetRunner.Stop(ctx)
	}()
	go func() {
		defer stopWG.Done()
		probesDone := make(chan struct{})
		go func() {
			m.probeWG.Wait()
			close(probesDone)
		}()
		select {
		case <-probesDone:
		case <-ctx.Done():
		}
	}()
	go func() {
		defer stopWG.Done()
		adminDone := make(chan struct{})
		go func() {
			m.adminOpWG.Wait()
			close(adminDone)
		}()
		select {
		case <-adminDone:
		case <-ctx.Done():
		}
	}()
	stopWG.Wait()

	m.mu.Lock()
	seenSB := make(map[*plugins.Sandbox]struct{}, len(m.sandboxes)+len(m.activeRuns))
	sandboxes := make([]*plugins.Sandbox, 0, len(m.sandboxes)+len(m.activeRuns))
	for _, sb := range m.sandboxes {
		if sb != nil {
			seenSB[sb] = struct{}{}
			sandboxes = append(sandboxes, sb)
		}
	}
	for _, run := range m.activeRuns {
		if run != nil && run.sandbox != nil {
			if _, ok := seenSB[run.sandbox]; !ok {
				seenSB[run.sandbox] = struct{}{}
				sandboxes = append(sandboxes, run.sandbox)
			}
		}
	}
	var probes []*activeProbe
	for instID, instProbes := range m.activeProbes {
		m.instanceGen[instID]++
		for _, p := range instProbes {
			probes = append(probes, p)
		}
	}
	m.sandboxes = make(map[string]*plugins.Sandbox)
	m.sandboxKey = make(map[string]string)
	m.activeRuns = make(map[uint64]*activeRunSandbox)
	m.activeProbes = make(map[string]map[uint64]*activeProbe)
	m.mu.Unlock()

	for _, p := range probes {
		if p.cancel != nil {
			p.cancel()
		}
		if p.sandbox != nil {
			p.sandbox.Close()
		}
	}
	for _, sb := range sandboxes {
		sb.Close()
	}

	// R3: Seal all background/cleanup SQLiteStore access AFTER workers/schedulers stop (or their
	// shutdown budget expires) and sandboxes close, ensuring no goroutine can still access SQLite
	// once Manager.Close returns and AppService.Close invokes store.Close().
	m.sealStoreAccess()
}

// enterStoreAccess acquires a read lock on storeAccessMu so no background/cleanup goroutine
// starts a SQLiteStore call after Manager.Close has sealed store access, and Manager.Close waits
// for any already-executing SQLiteStore call to finish before returning. Callers must wrap only
// the short SQLiteStore call itself (never lifecycleMu, hooks, or sandbox execution).
func (m *Manager) enterStoreAccess(parent context.Context, timeout time.Duration) (context.Context, func(), bool) {
	m.storeAccessMu.RLock()
	if m.storeSealed {
		m.storeAccessMu.RUnlock()
		return nil, func() {}, false
	}
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if parent == nil {
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(m.storeOpCtx, timeout)
		} else {
			ctx, cancel = context.WithCancel(m.storeOpCtx)
		}
	} else {
		base, baseCancel := mergeCancelContexts(parent, m.storeOpCtx)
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
			m.storeAccessMu.RUnlock()
		})
	}
	// R3-b: Release storeAccessMu.RLock() immediately after SQLite COMMIT and strictly before
	// synchronous post-commit EventBus callbacks run so a listener calling Manager.Close()
	// cannot self-deadlock on storeAccessMu.
	ctx = store.WithBeforeCommitHooks(ctx, release)
	return ctx, release, true
}

func (m *Manager) sealStoreAccess() {
	if m.storeOpCancel != nil {
		m.storeOpCancel()
	}
	m.storeAccessMu.Lock()
	m.storeSealed = true
	m.storeAccessMu.Unlock()
}

// PreviewArtifact statically parses the plugin manifest and computes its SHA-256 digest
// WITHOUT compiling or executing any JS/TS code.
func (m *Manager) PreviewArtifact(artifactPath, manifestPath string) (*PluginPreview, error) {
	absArtifact, artifactBytes, manifest, err := loadArtifactAndManifestStatic(artifactPath, manifestPath)
	if err != nil {
		return nil, err
	}
	manifestHash, err := plugins.ComputeManifestHash(manifest)
	if err != nil {
		return nil, err
	}
	return &PluginPreview{
		Manifest:       *manifest,
		ArtifactPath:   absArtifact,
		ArtifactSHA256: plugins.ComputeArtifactHash(artifactBytes),
		ManifestHash:   manifestHash,
	}, nil
}

func (m *Manager) enterAdminOp(ctx context.Context) (context.Context, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, func() {}, plugins.ErrInstanceClosed
	}
	closeCtx := m.closeCtx
	m.adminOpWG.Add(1)
	m.mu.Unlock()

	opCtx, cancelOp := mergeCancelContexts(ctx, closeCtx)
	var once sync.Once
	leave := func() {
		once.Do(func() {
			cancelOp()
			m.adminOpWG.Done()
		})
	}
	return opCtx, leave, nil
}

func (m *Manager) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// InstallPlugin statically validates, verifies previewed expected artifact/manifest hashes (R7),
// authorizes, atomically persists plugin_instances (+ target_configs if target) BEFORE writing
// secrets (R5), stores write-only secrets with surgical rollback on partial failure, and activates
// scheduling/delivery if enabled and unpaused.
func (m *Manager) InstallPlugin(ctx context.Context, in InstallPluginInput) (domain.PluginInstance, error) {
	opCtx, leaveAdminOp, err := m.enterAdminOp(ctx)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	defer leaveAdminOp()

	expectedArtifactHash := strings.TrimSpace(in.ExpectedArtifactSHA256)
	expectedManifestHash := strings.TrimSpace(in.ExpectedManifestHash)
	if expectedArtifactHash == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("expected_artifact_sha256 is required (call PreviewArtifact first)")
	}
	if expectedManifestHash == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("expected_manifest_hash is required (call PreviewArtifact first)")
	}

	// R1 + R1-a: Validate canonical path identity (rejecting external symlink aliases into
	// managed catalogDir) and pin catalog version in memory BEFORE reading/validating so
	// concurrent GC cannot delete it between preview/validation and DB reference persistence.
	resolvedArtifactPath, unpinArtifact, err := m.validateAndPinCatalogArtifact(in.ArtifactPath)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	defer unpinArtifact()

	absArtifact, artifactBytes, manifest, err := loadArtifactAndManifestStatic(resolvedArtifactPath, in.ManifestPath)
	if err != nil {
		return domain.PluginInstance{}, err
	}

	// R7: Bind install strictly to the exact bytes & manifest hash the user reviewed in PreviewArtifact.
	actualArtifactHash := plugins.ComputeArtifactHash(artifactBytes)
	if !strings.EqualFold(actualArtifactHash, expectedArtifactHash) {
		return domain.PluginInstance{}, fmt.Errorf("%w: %w: expected %s, got %s", plugins.ErrApprovalRequired, plugins.ErrArtifactHashMismatch, expectedArtifactHash, actualArtifactHash)
	}
	actualManifestHash, err := plugins.ComputeManifestHash(manifest)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	if !strings.EqualFold(actualManifestHash, expectedManifestHash) {
		return domain.PluginInstance{}, fmt.Errorf("%w: %w: expected manifest hash %s, got %s", plugins.ErrApprovalRequired, plugins.ErrPermissionExpanded, expectedManifestHash, actualManifestHash)
	}

	if in.RestoreSourceKey != "" && strings.TrimSpace(in.RestoreSourceKey) == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("restore_source_key must not be whitespace-only")
	}
	restoreSourceKey := strings.TrimSpace(in.RestoreSourceKey)
	if restoreSourceKey != "" && domain.PluginKind(manifest.Role) != domain.PluginKindSource {
		return domain.PluginInstance{}, domain.InvalidArgument("restore_source_key is only allowed for source plugins")
	}

	cfg := in.Config
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return domain.PluginInstance{}, domain.InvalidArgument(fmt.Sprintf("marshal plugin config: %v", err))
	}

	approval, err := plugins.NewApprovalRecord(manifest, artifactBytes, cfg, m.clock.Now())
	if err != nil {
		return domain.PluginInstance{}, err
	}

	// Validate declared secrets only.
	for ref := range in.Secrets {
		if !slices.Contains(manifest.Permissions.Secrets, ref) {
			return domain.PluginInstance{}, fmt.Errorf("%w: secret %q not declared in manifest", plugins.ErrSecretNotAuthorized, ref)
		}
	}

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return domain.PluginInstance{}, fmt.Errorf("marshal approved manifest: %w", err)
	}
	approvalJSON, err := json.Marshal(approval)
	if err != nil {
		return domain.PluginInstance{}, fmt.Errorf("marshal approval record: %w", err)
	}

	instanceID := strings.TrimSpace(in.InstanceID)
	if instanceID == "" {
		instanceID = m.idGen.NextID()
	}
	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		displayName = manifest.Name
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	// Pre-validate compilation without executing hooks or touching any existing instance secrets.
	testSB, _, err := m.buildSandbox(instanceID, manifest, artifactBytes, approval, cfg, 0, nil, false)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	testSB.Close()

	if hook := m.beforeInstallReserve; hook != nil {
		hook(absArtifact)
	}

	// R5: Two-phase atomic installation serialized per instance_id with a unique reservation token:
	// Phase 1 reserves instance_id in SQLite as an unpublished disabled placeholder bound to
	// reservationToken WITHOUT creating active target_configs. Phase 2 verifies reservationToken,
	// publishes target_configs, and activates plugin_instances in ONE BEGIN IMMEDIATE transaction.
	var targetIn *domain.TargetConfigCreateInput
	if domain.PluginKind(manifest.Role) == domain.PluginKindTarget {
		targetID := strings.TrimSpace(in.TargetID)
		if targetID == "" {
			targetID = instanceID
		}
		idem := in.TargetIdempotency
		if idem == "" {
			idem = domain.TargetIdempotencyUnknown
		}
		targetIn = &domain.TargetConfigCreateInput{
			TargetID:            targetID,
			PluginInstanceID:    instanceID,
			DestinationMetaJSON: in.DestinationMetaJSON,
			Idempotency:         idem,
			MaxAttempts:         in.TargetMaxAttempts,
		}
	}

	unlockLifecycle := m.lockInstanceLifecycle(instanceID)
	inst, err := func() (domain.PluginInstance, error) {
		defer unlockLifecycle()

		if m.isClosed() {
			return domain.PluginInstance{}, plugins.ErrInstanceClosed
		}
		if opCtx.Err() != nil {
			return domain.PluginInstance{}, opCtx.Err()
		}

		reserved, reservationToken, reserveErr := m.store.PluginInstanceReserveInstall(opCtx, domain.PluginInstance{
			InstanceID:           instanceID,
			PluginID:             manifest.ID,
			Kind:                 domain.PluginKind(manifest.Role),
			DisplayName:          displayName,
			ArtifactPath:         absArtifact,
			ApprovedSHA256:       approval.ArtifactHash,
			ApprovedManifestJSON: manifestJSON,
			ApprovalRecordJSON:   approvalJSON,
			ConfigJSON:           cfgJSON,
		}, targetIn)
		if reserveErr != nil {
			return domain.PluginInstance{}, reserveErr
		}

		// Persist write-only secrets in deterministic order; if any write fails, verify ownership
		// via reservationToken before removing the placeholder row and ONLY the secrets written
		// by THIS install call, never swallowing cleanup errors (R5).
		writtenRefs := make([]string, 0, len(in.Secrets))
		if len(in.Secrets) > 0 {
			refs := make([]string, 0, len(in.Secrets))
			for ref := range in.Secrets {
				refs = append(refs, ref)
			}
			slices.Sort(refs)
			for _, ref := range refs {
				if m.isClosed() || opCtx.Err() != nil {
					cancelErr := opCtx.Err()
					if m.isClosed() {
						cancelErr = plugins.ErrInstanceClosed
					}
					dbCleanupErr := m.store.PluginInstanceRollbackReserved(context.Background(), reserved.InstanceID, reservationToken)
					var secCleanupErr error
					if dbCleanupErr == nil {
						secCleanupErr = m.deleteInstanceSecretsErr(reserved.InstanceID, writtenRefs)
					}
					return domain.PluginInstance{}, errors.Join(cancelErr, dbCleanupErr, secCleanupErr)
				}
				if secErr := m.secProvider.SetSecret(reserved.InstanceID, ref, in.Secrets[ref]); secErr != nil {
					dbCleanupErr := m.store.PluginInstanceRollbackReserved(context.Background(), reserved.InstanceID, reservationToken)
					var secCleanupErr error
					if dbCleanupErr == nil {
						secCleanupErr = m.deleteInstanceSecretsErr(reserved.InstanceID, writtenRefs)
					}
					return domain.PluginInstance{}, errors.Join(
						fmt.Errorf("store plugin secret %q: %w", ref, secErr),
						dbCleanupErr,
						secCleanupErr,
					)
				}
				writtenRefs = append(writtenRefs, ref)
			}
		}

		// Bind IMAP credential-endpoint ONLY AFTER Keychain write succeeded (never on failure).
		if manifest.Permissions.IMAP != nil && approval.ApprovedIMAPEndpoint != nil {
			if pwdVal, ok := in.Secrets[manifest.Permissions.IMAP.SecretRef]; ok && pwdVal != "" {
				approval.BindIMAPCredential(*approval.ApprovedIMAPEndpoint)
				boundApprovalJSON, marshalErr := json.Marshal(approval)
				if marshalErr != nil {
					dbCleanupErr := m.store.PluginInstanceRollbackReserved(context.Background(), reserved.InstanceID, reservationToken)
					var secCleanupErr error
					if dbCleanupErr == nil {
						secCleanupErr = m.deleteInstanceSecretsErr(reserved.InstanceID, writtenRefs)
					}
					return domain.PluginInstance{}, errors.Join(
						fmt.Errorf("marshal bound approval record: %w", marshalErr),
						dbCleanupErr,
						secCleanupErr,
					)
				}
				if bindErr := m.store.PluginInstanceUpdateReservedApprovalRecord(opCtx, reserved.InstanceID, reservationToken, boundApprovalJSON); bindErr != nil {
					dbCleanupErr := m.store.PluginInstanceRollbackReserved(context.Background(), reserved.InstanceID, reservationToken)
					var secCleanupErr error
					if dbCleanupErr == nil {
						secCleanupErr = m.deleteInstanceSecretsErr(reserved.InstanceID, writtenRefs)
					}
					return domain.PluginInstance{}, errors.Join(bindErr, dbCleanupErr, secCleanupErr)
				}
			}
		}

		if hook := m.beforeInstallActivate; hook != nil {
			hook(reserved.InstanceID)
		}

		if m.isClosed() || opCtx.Err() != nil {
			cancelErr := opCtx.Err()
			if m.isClosed() {
				cancelErr = plugins.ErrInstanceClosed
			}
			dbCleanupErr := m.store.PluginInstanceRollbackReserved(context.Background(), reserved.InstanceID, reservationToken)
			var secCleanupErr error
			if dbCleanupErr == nil {
				secCleanupErr = m.deleteInstanceSecretsErr(reserved.InstanceID, writtenRefs)
			}
			return domain.PluginInstance{}, errors.Join(cancelErr, dbCleanupErr, secCleanupErr)
		}

		// Phase 2: atomically verify reservationToken, bind/restore source or publish target_configs, and activate.
		activated, _, activateErr := m.store.PluginInstanceActivateWithSourceAndTarget(
			opCtx,
			reserved.InstanceID,
			reservationToken,
			enabled,
			in.Paused,
			restoreSourceKey,
			targetIn,
		)
		if activateErr != nil {
			dbCleanupErr := m.store.PluginInstanceRollbackReserved(context.Background(), reserved.InstanceID, reservationToken)
			var secCleanupErr error
			if dbCleanupErr == nil {
				secCleanupErr = m.deleteInstanceSecretsErr(reserved.InstanceID, writtenRefs)
			}
			return domain.PluginInstance{}, errors.Join(activateErr, dbCleanupErr, secCleanupErr)
		}
		if activated.Kind == domain.PluginKindSource && activated.Enabled && !activated.Paused {
			m.sourceScheduler.ScheduleInstance(activated.InstanceID)
		}
		return activated, nil
	}()
	if err != nil {
		return domain.PluginInstance{}, err
	}

	if inst.Kind == domain.PluginKindTarget && inst.Enabled && !inst.Paused {
		m.targetRunner.WakeAll()
	}
	m.notifyChange()
	return inst, nil
}

// ReauthorizePlugin re-reads the on-disk artifact once, verifies ExpectedArtifactSHA256 and
// ExpectedManifestHash from the user's preview (R7), persists the new approval snapshot, clears
// reapproval_required, and resumes scheduling/delivery if enabled and unpaused.
func (m *Manager) ReauthorizePlugin(ctx context.Context, in ReauthorizePluginInput) (domain.PluginInstance, error) {
	opCtx, leaveAdminOp, err := m.enterAdminOp(ctx)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	defer leaveAdminOp()

	expectedArtifactHash := strings.TrimSpace(in.ExpectedArtifactSHA256)
	expectedManifestHash := strings.TrimSpace(in.ExpectedManifestHash)
	if expectedArtifactHash == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("expected_artifact_sha256 is required (call PreviewArtifact first)")
	}
	if expectedManifestHash == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("expected_manifest_hash is required (call PreviewArtifact first)")
	}

	// R1: Pin new artifact path (if switching) before reading/validating; release pins inside
	// the lifecycle closure once DB commit completes so subsequent GC sees the updated DB state.
	unlockLifecycle := m.lockInstanceLifecycle(in.InstanceID)
	updated, err := func() (domain.PluginInstance, error) {
		defer unlockLifecycle()

		if m.isClosed() {
			return domain.PluginInstance{}, plugins.ErrInstanceClosed
		}
		inst, err := m.store.PluginInstanceGet(opCtx, in.InstanceID)
		if err != nil {
			return domain.PluginInstance{}, err
		}
		redactor, redactorErr := m.buildInstanceRedactor(opCtx, inst)

		targetArtifactPath := inst.ArtifactPath
		switchingArtifact := false
		if trimmedNew := strings.TrimSpace(in.NewArtifactPath); trimmedNew != "" {
			targetArtifactPath = trimmedNew
			switchingArtifact = true
		}
		resolvedTargetPath, unpinTarget, pinErr := m.validateAndPinCatalogArtifact(targetArtifactPath)
		if pinErr != nil {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr, pinErr)
		}
		defer unpinTarget()

		absArtifact, artifactBytes, manifest, err := loadArtifactAndManifestStatic(resolvedTargetPath, in.ManifestPath)
		if err != nil {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr, err)
		}
		actualArtifactHash := plugins.ComputeArtifactHash(artifactBytes)
		if !strings.EqualFold(actualArtifactHash, expectedArtifactHash) {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr,
				fmt.Errorf("%w: %w: expected %s, got %s", plugins.ErrApprovalRequired, plugins.ErrArtifactHashMismatch, expectedArtifactHash, actualArtifactHash),
			)
		}
		actualManifestHash, err := plugins.ComputeManifestHash(manifest)
		if err != nil {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr, err)
		}
		if !strings.EqualFold(actualManifestHash, expectedManifestHash) {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr,
				fmt.Errorf("%w: %w: expected manifest hash %s, got %s", plugins.ErrApprovalRequired, plugins.ErrPermissionExpanded, expectedManifestHash, actualManifestHash),
			)
		}
		if manifest.ID != inst.PluginID {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr,
				fmt.Errorf("%w: plugin id changed from %q to %q", plugins.ErrPermissionExpanded, inst.PluginID, manifest.ID),
			)
		}
		if string(manifest.Role) != string(inst.Kind) {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr,
				fmt.Errorf("%w: plugin role changed from %q to %q", plugins.ErrPermissionExpanded, inst.Kind, manifest.Role),
			)
		}
		cfg, err := decodeConfigJSON(inst.ConfigJSON)
		if err != nil {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr, err)
		}
		approval, err := plugins.NewApprovalRecord(manifest, artifactBytes, cfg, m.clock.Now())
		if err != nil {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr, err)
		}
		if manifest.Permissions.IMAP != nil && len(inst.ApprovalRecordJSON) > 0 {
			var oldApproval plugins.ApprovalRecord
			if json.Unmarshal(inst.ApprovalRecordJSON, &oldApproval) == nil {
				approval.IMAPCredentialBoundEndpoint = oldApproval.IMAPCredentialBoundEndpoint
				approval.IMAPCredentialBoundSecretRef = oldApproval.IMAPCredentialBoundSecretRef
			}
		}

		// Verify compilation before approving (using the exact verified bytes).
		testSB, _, err := m.buildSandbox(inst.InstanceID, manifest, artifactBytes, approval, cfg, 0, redactor, false)
		if err != nil {
			return domain.PluginInstance{}, safeRedactError(redactor, redactorErr, err)
		}
		testSB.Close()

		manifestJSON, err := json.Marshal(manifest)
		if err != nil {
			return domain.PluginInstance{}, err
		}
		approvalJSON, err := json.Marshal(approval)
		if err != nil {
			return domain.PluginInstance{}, err
		}

		newPathToStore := ""
		if switchingArtifact {
			newPathToStore = absArtifact
		}
		saved, err := m.store.PluginInstanceUpdateApproval(
			opCtx,
			inst.InstanceID,
			approval.ArtifactHash,
			manifestJSON,
			approvalJSON,
			newPathToStore,
		)
		if err != nil {
			return domain.PluginInstance{}, err
		}
		hadPriorBackoff := inst.Status == domain.PluginStatusError || inst.NextRunAt != nil
		m.invalidateSandbox(inst.InstanceID)
		m.sourceScheduler.clearRunningToken(inst.InstanceID)
		if saved.Kind == domain.PluginKindSource {
			shouldResetBackoff := saved.Enabled && !saved.Paused && saved.Status != domain.PluginStatusReapprovalRequired
			if manifest.Permissions.IMAP != nil && !approval.IsIMAPCredentialBound() {
				shouldResetBackoff = false
			}
			if shouldResetBackoff {
				if resetErr := m.sourceScheduler.resetErrorBackoffWithPriorLocked(opCtx, saved.InstanceID, hadPriorBackoff); resetErr != nil {
					return domain.PluginInstance{}, fmt.Errorf("reset source error backoff: %w", resetErr)
				}
				if refreshed, getErr := m.store.PluginInstanceGet(opCtx, saved.InstanceID); getErr == nil {
					saved = refreshed
				}
				if saved.Enabled && !saved.Paused && saved.Status != domain.PluginStatusReapprovalRequired {
					if !hadPriorBackoff {
						m.sourceScheduler.ScheduleInstance(saved.InstanceID)
					} else {
						m.sourceScheduler.EnsureScheduled(saved.InstanceID)
					}
				}
			} else if !saved.Enabled || saved.Paused {
				_ = m.sourceScheduler.resetErrorBackoffLocked(opCtx, saved.InstanceID)
			} else if saved.Status != domain.PluginStatusReapprovalRequired {
				preserved, preserveErr := m.sourceScheduler.preserveBackoffLocked(opCtx, inst, saved, true)
				if preserveErr != nil {
					return domain.PluginInstance{}, fmt.Errorf("preserve source error backoff: %w", preserveErr)
				}
				if preserved {
					if refreshed, getErr := m.store.PluginInstanceGet(opCtx, saved.InstanceID); getErr == nil {
						saved = refreshed
					}
				}
			}
		}
		return saved, nil
	}()
	if err != nil {
		return domain.PluginInstance{}, err
	}

	_, _ = m.GCCatalogArtifacts(opCtx)

	if updated.Kind == domain.PluginKindTarget && updated.Enabled && !updated.Paused {
		m.targetRunner.WakeAll()
	}
	m.notifyChange()
	return updated, nil
}

// UpdatePluginConfig updates non-secret configuration atomically with all bound target_configs
// config_revisions in a single SQLite BEGIN IMMEDIATE transaction (R1).
// Even when ApproveDerivedHosts is true, it strictly enforces that artifact SHA-256 and static
// manifest hash/permissions are completely unchanged (R3) so static permission expansions can
// never be approved through a config update.
func (m *Manager) UpdatePluginConfig(ctx context.Context, in UpdatePluginConfigInput) (domain.PluginInstance, error) {
	// N2: Never close or invalidate live sandboxes before validation and atomic DB commit succeed!
	// Invalid or rolled-back config updates must leave legitimate in-flight deliveries untouched.
	unlockLifecycle := m.lockInstanceLifecycle(in.InstanceID)
	updated, updatedTargetIDs, err := func() (domain.PluginInstance, []string, error) {
		defer unlockLifecycle()

		inst, err := m.store.PluginInstanceGet(ctx, in.InstanceID)
		if err != nil {
			return domain.PluginInstance{}, nil, err
		}
		expect := approvalExpectationFromInstance(inst)
		redactor, redactorErr := m.buildInstanceRedactor(ctx, inst)

		_, artifactBytes, manifest, err := loadArtifactAndManifestStatic(inst.ArtifactPath, "")
		if err != nil {
			return domain.PluginInstance{}, nil, safeRedactError(redactor, redactorErr, err)
		}
		// Never silently approve a tampered artifact during a config update.
		if actualHash := plugins.ComputeArtifactHash(artifactBytes); !strings.EqualFold(actualHash, inst.ApprovedSHA256) {
			gateErr := fmt.Errorf("%w: %w: expected %s, got %s", plugins.ErrApprovalRequired, plugins.ErrArtifactHashMismatch, inst.ApprovedSHA256, actualHash)
			m.invalidateSandbox(inst.InstanceID)
			m.markReapprovalRequired(ctx, inst.InstanceID, expect, redactor, redactorErr, gateErr)
			return domain.PluginInstance{}, nil, safeRedactError(redactor, redactorErr, gateErr)
		}

		var currentApproval plugins.ApprovalRecord
		if err := json.Unmarshal(inst.ApprovalRecordJSON, &currentApproval); err != nil {
			return domain.PluginInstance{}, nil, fmt.Errorf("decode stored approval record: %w", err)
		}

		// R3: Config updates NEVER approve static manifest changes or permission expansions.
		actualManifestHash, err := plugins.ComputeManifestHash(manifest)
		if err != nil {
			return domain.PluginInstance{}, nil, safeRedactError(redactor, redactorErr, err)
		}
		if !strings.EqualFold(actualManifestHash, currentApproval.ManifestHash) {
			gateErr := fmt.Errorf("%w: %w: static manifest changed (expected hash %s, got %s); full re-authorization required", plugins.ErrApprovalRequired, plugins.ErrPermissionExpanded, currentApproval.ManifestHash, actualManifestHash)
			m.invalidateSandbox(inst.InstanceID)
			m.markReapprovalRequired(ctx, inst.InstanceID, expect, redactor, redactorErr, gateErr)
			return domain.PluginInstance{}, nil, safeRedactError(redactor, redactorErr, gateErr)
		}

		cfg := in.Config
		if cfg == nil {
			cfg = map[string]any{}
		}
		cfgJSON, err := json.Marshal(cfg)
		if err != nil {
			return domain.PluginInstance{}, nil, domain.InvalidArgument(fmt.Sprintf("marshal config: %v", err))
		}

		nextApproval := &currentApproval
		if in.ApproveDerivedHosts {
			// N1: Enforce "what the user saw is what the backend approves" by requiring an exact
			// canonical SHA-256 derived-targets fingerprint match before updating ApprovalRecord.
			if in.ExpectedDerivedFingerprint == "" {
				return domain.PluginInstance{}, nil, safeRedactError(
					redactor,
					redactorErr,
					fmt.Errorf("%w: %w: expected_derived_fingerprint is required when approve_derived_hosts is true", plugins.ErrApprovalRequired, plugins.ErrDerivedFingerprintMismatch),
				)
			}
			derivedPreview, err := plugins.PreviewDerivedTargets(manifest, cfg)
			if err != nil {
				return domain.PluginInstance{}, nil, safeRedactError(redactor, redactorErr, err)
			}
			if in.ExpectedDerivedFingerprint != derivedPreview.Fingerprint {
				return domain.PluginInstance{}, nil, safeRedactError(
					redactor,
					redactorErr,
					fmt.Errorf("%w: %w: expected %s, got %s", plugins.ErrApprovalRequired, plugins.ErrDerivedFingerprintMismatch, in.ExpectedDerivedFingerprint, derivedPreview.Fingerprint),
				)
			}
			nextApproval, err = plugins.UpdateApprovalDerivedTargets(manifest, artifactBytes, cfg, &currentApproval, m.clock.Now())
			if err != nil {
				return domain.PluginInstance{}, nil, safeRedactError(redactor, redactorErr, err)
			}
		} else {
			if err := plugins.VerifyApproval(manifest, artifactBytes, cfg, &currentApproval); err != nil {
				return domain.PluginInstance{}, nil, safeRedactError(redactor, redactorErr, err)
			}
		}

		approvalJSON, err := json.Marshal(nextApproval)
		if err != nil {
			return domain.PluginInstance{}, nil, err
		}

		// R1: Atomically update plugin_instances AND advance config_revision on all bound active
		// target_configs inside ONE BEGIN IMMEDIATE transaction. Any validation error rolls back both.
		updated, updatedTargets, err := m.store.PluginInstanceUpdateConfigAndTargets(ctx, store.PluginInstanceConfigUpdateInput{
			InstanceID:           inst.InstanceID,
			ApprovedSHA256:       nextApproval.ArtifactHash,
			ApprovedManifestJSON: inst.ApprovedManifestJSON,
			ApprovalRecordJSON:   approvalJSON,
			ConfigJSON:           cfgJSON,
			DestinationMetaJSON:  in.DestinationMetaJSON,
			TargetIdempotency:    in.TargetIdempotency,
			TargetMaxAttempts:    in.TargetMaxAttempts,
		})
		if err != nil {
			return domain.PluginInstance{}, nil, safeRedactError(redactor, redactorErr, err)
		}

		// N2 + R8: Advance instanceGen and invalidate cached sandboxes + active probes ONLY AFTER
		// atomic DB commit succeeds. Keep sourceScheduler updates inside lifecycleMu (P1-15).
		hadPriorBackoff := inst.Status == domain.PluginStatusError || inst.NextRunAt != nil
		m.invalidateSandbox(inst.InstanceID)
		m.sourceScheduler.clearRunningToken(inst.InstanceID)
		if updated.Status != domain.PluginStatusReapprovalRequired &&
			updated.Kind == domain.PluginKindSource && updated.Enabled && !updated.Paused {
			shouldResetBackoff := true
			if manifest.Permissions.IMAP != nil && !nextApproval.IsIMAPCredentialBound() {
				shouldResetBackoff = false
			}
			if shouldResetBackoff {
				if resetErr := m.sourceScheduler.resetErrorBackoffWithPriorLocked(ctx, updated.InstanceID, hadPriorBackoff); resetErr != nil {
					return domain.PluginInstance{}, nil, fmt.Errorf("reset source error backoff: %w", resetErr)
				}
				if refreshed, getErr := m.store.PluginInstanceGet(ctx, updated.InstanceID); getErr == nil {
					updated = refreshed
				}
				m.sourceScheduler.EnsureScheduled(updated.InstanceID)
			} else {
				preserved, preserveErr := m.sourceScheduler.preserveBackoffLocked(ctx, inst, updated, false)
				if preserveErr != nil {
					return domain.PluginInstance{}, nil, fmt.Errorf("preserve source error backoff: %w", preserveErr)
				}
				if preserved {
					if refreshed, getErr := m.store.PluginInstanceGet(ctx, updated.InstanceID); getErr == nil {
						updated = refreshed
					}
				}
			}
		}
		return updated, updatedTargets, nil
	}()
	if err != nil {
		return domain.PluginInstance{}, err
	}

	// Wake updated target workers outside the SQLite write lock and lifecycle lock.
	if updated.Status != domain.PluginStatusReapprovalRequired {
		for _, targetID := range updatedTargetIDs {
			m.targetRunner.WakeTarget(targetID)
		}
	}
	m.notifyChange()

	return updated, nil
}

// SetPluginSecrets stores write-only secrets for declared secret refs and refreshes the instance sandbox.
func (m *Manager) SetPluginSecrets(ctx context.Context, instanceID string, secretValues map[string]string) error {
	unlockLifecycle := m.lockInstanceLifecycle(instanceID)
	err := func() error {
		defer unlockLifecycle()

		inst, err := m.store.PluginInstanceGet(ctx, instanceID)
		if err != nil {
			return err
		}
		var manifest plugins.Manifest
		if err := json.Unmarshal(inst.ApprovedManifestJSON, &manifest); err != nil {
			return fmt.Errorf("decode approved manifest: %w", err)
		}
		for ref := range secretValues {
			if !slices.Contains(manifest.Permissions.Secrets, ref) {
				return fmt.Errorf("%w: secret %q not declared in manifest", plugins.ErrSecretNotAuthorized, ref)
			}
		}
		refs := make([]string, 0, len(secretValues))
		for ref := range secretValues {
			refs = append(refs, ref)
		}
		slices.Sort(refs)
		for _, ref := range refs {
			if err := m.secProvider.SetSecret(instanceID, ref, secretValues[ref]); err != nil {
				return fmt.Errorf("store plugin secret %q: %w", ref, err)
			}
		}
		if manifest.Permissions.IMAP != nil {
			if pwdVal, ok := secretValues[manifest.Permissions.IMAP.SecretRef]; ok && pwdVal != "" {
				var approval plugins.ApprovalRecord
				if err := json.Unmarshal(inst.ApprovalRecordJSON, &approval); err != nil {
					return fmt.Errorf("decode approval record: %w", err)
				}
				if approval.ApprovedIMAPEndpoint != nil {
					approval.BindIMAPCredential(*approval.ApprovedIMAPEndpoint)
					approvalJSON, err := json.Marshal(&approval)
					if err != nil {
						return fmt.Errorf("marshal approval record: %w", err)
					}
					if _, err := m.store.PluginInstanceUpdateApprovalRecord(ctx, instanceID, approvalJSON); err != nil {
						return fmt.Errorf("persist imap credential endpoint binding: %w", err)
					}
				}
			}
		}
		m.invalidateSandbox(instanceID)
		if inst.Kind == domain.PluginKindSource {
			if len(secretValues) > 0 {
				if err := m.sourceScheduler.resetErrorBackoffLocked(ctx, inst.InstanceID); err != nil {
					return fmt.Errorf("reset source error backoff: %w", err)
				}
			}
			if inst.Enabled && !inst.Paused && inst.Status != domain.PluginStatusReapprovalRequired {
				m.sourceScheduler.EnsureScheduled(inst.InstanceID)
			}
		}
		return nil
	}()
	if err != nil {
		return err
	}
	m.notifyChange()
	return nil
}

// DeletePluginSecret removes a single write-only secret ref declared in the instance's approved
// manifest and invalidates cached sandboxes so subsequent runs observe the cleared state.
func (m *Manager) DeletePluginSecret(ctx context.Context, instanceID, secretRef string) error {
	unlockLifecycle := m.lockInstanceLifecycle(instanceID)
	err := func() error {
		defer unlockLifecycle()

		inst, err := m.store.PluginInstanceGet(ctx, instanceID)
		if err != nil {
			return err
		}
		var manifest plugins.Manifest
		if err := json.Unmarshal(inst.ApprovedManifestJSON, &manifest); err != nil {
			return fmt.Errorf("decode approved manifest: %w", err)
		}
		if !slices.Contains(manifest.Permissions.Secrets, secretRef) {
			return fmt.Errorf("%w: secret %q not declared in manifest", plugins.ErrSecretNotAuthorized, secretRef)
		}
		if err := m.secProvider.DeleteSecret(instanceID, secretRef); err != nil {
			return fmt.Errorf("delete plugin secret %q: %w", secretRef, err)
		}
		if manifest.Permissions.IMAP != nil && secretRef == manifest.Permissions.IMAP.SecretRef {
			var approval plugins.ApprovalRecord
			if err := json.Unmarshal(inst.ApprovalRecordJSON, &approval); err == nil {
				approval.IMAPCredentialBoundEndpoint = ""
				approval.IMAPCredentialBoundSecretRef = ""
				if approvalJSON, marshalErr := json.Marshal(&approval); marshalErr == nil {
					if _, updErr := m.store.PluginInstanceUpdateApprovalRecord(ctx, instanceID, approvalJSON); updErr != nil {
						return fmt.Errorf("clear imap credential endpoint binding: %w", updErr)
					}
				}
			}
		}
		m.invalidateSandbox(instanceID)
		if inst.Kind == domain.PluginKindSource && inst.Enabled && !inst.Paused && inst.Status != domain.PluginStatusReapprovalRequired {
			m.sourceScheduler.EnsureScheduled(inst.InstanceID)
		}
		return nil
	}()
	if err != nil {
		return err
	}
	m.notifyChange()
	return nil
}

// PluginSecretStatus returns a boolean presence map (configured vs unconfigured) for every secret
// declared in the instance's approved manifest. It NEVER returns secret plaintext values.
func (m *Manager) PluginSecretStatus(ctx context.Context, instanceID string) (map[string]bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	inst, err := m.store.PluginInstanceGet(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	var manifest plugins.Manifest
	if err := json.Unmarshal(inst.ApprovedManifestJSON, &manifest); err != nil {
		return nil, fmt.Errorf("decode approved manifest: %w", err)
	}
	status := make(map[string]bool, len(manifest.Permissions.Secrets))
	for _, ref := range manifest.Permissions.Secrets {
		if ref == "" {
			continue
		}
		val, getErr := m.secProvider.GetSecret(ctx, instanceID, ref)
		if getErr != nil {
			if errors.Is(getErr, secrets.ErrSecretNotFound) || errors.Is(getErr, plugins.ErrSecretNotFound) {
				status[ref] = false
				continue
			}
			return nil, ErrRedactionUnavailable
		}
		status[ref] = val != ""
	}
	return status, nil
}

// SetPluginEnabled enables or disables an installed plugin instance.
func (m *Manager) SetPluginEnabled(ctx context.Context, instanceID string, enabled bool) (domain.PluginInstance, error) {
	return m.setPluginEnabledPaused(ctx, instanceID, &enabled, nil)
}

// SetPluginPaused pauses or resumes an installed plugin instance.
func (m *Manager) SetPluginPaused(ctx context.Context, instanceID string, paused bool) (domain.PluginInstance, error) {
	return m.setPluginEnabledPaused(ctx, instanceID, nil, &paused)
}

func (m *Manager) setPluginEnabledPaused(ctx context.Context, instanceID string, enabled, paused *bool) (domain.PluginInstance, error) {
	revoking := (enabled != nil && !*enabled) || (paused != nil && *paused)
	unlockLifecycle := m.lockInstanceLifecycle(instanceID)
	updated, err := func() (domain.PluginInstance, error) {
		defer unlockLifecycle()
		if revoking {
			m.beginInstanceMutation(instanceID)
			defer m.endInstanceMutation(instanceID)
			m.sourceScheduler.UnscheduleInstance(instanceID)
			m.sourceScheduler.clearRunningToken(instanceID)
		}
		updated, err := m.store.PluginInstanceSetEnabledPaused(ctx, instanceID, enabled, paused)
		if err != nil {
			return domain.PluginInstance{}, err
		}
		if updated.Status == domain.PluginStatusReapprovalRequired {
			m.sourceScheduler.UnscheduleInstance(updated.InstanceID)
		} else if updated.Enabled && !updated.Paused && updated.Kind == domain.PluginKindSource {
			m.sourceScheduler.ScheduleInstance(updated.InstanceID)
		}
		return updated, nil
	}()
	if err != nil {
		return domain.PluginInstance{}, err
	}
	if updated.Status != domain.PluginStatusReapprovalRequired &&
		updated.Enabled && !updated.Paused && updated.Kind == domain.PluginKindTarget {
		m.targetRunner.WakeAll()
	}
	m.notifyChange()
	return updated, nil
}

// UninstallPlugin stops scheduling, cancels active runs, soft-deletes any bound target_configs (R5-a),
// removes plugin_instances + isolated KV + checkpoints, and deletes stored secrets.
func (m *Manager) UninstallPlugin(ctx context.Context, instanceID string) error {
	unlockLifecycle := m.lockInstanceLifecycle(instanceID)
	deletedTargets, err := func() ([]deletedTargetRef, error) {
		defer unlockLifecycle()
		m.beginInstanceMutation(instanceID)
		mutationEnded := false
		defer func() {
			if !mutationEnded {
				m.endInstanceMutation(instanceID)
			}
		}()

		inst, err := m.store.PluginInstanceGet(ctx, instanceID)
		if err != nil {
			return nil, err
		}
		m.sourceScheduler.UnscheduleInstance(instanceID)
		m.sourceScheduler.clearRunningToken(instanceID)

		var deletedTargets []deletedTargetRef
		if inst.Kind == domain.PluginKindTarget {
			targets, err := m.store.TargetConfigList(ctx, false)
			if err != nil {
				return nil, err
			}
			for _, tc := range targets {
				if tc.PluginInstanceID == instanceID {
					if _, err := m.store.TargetConfigDelete(ctx, tc.TargetID); err != nil && !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
						return nil, err
					}
					deletedTargets = append(deletedTargets, deletedTargetRef{
						targetID:         tc.TargetID,
						targetInstanceID: tc.InstanceID,
					})
				}
			}
		}

		var manifest plugins.Manifest
		_ = json.Unmarshal(inst.ApprovedManifestJSON, &manifest)

		if err := m.store.PluginInstanceDelete(ctx, instanceID); err != nil {
			return nil, err
		}
		m.deleteInstanceSecrets(instanceID, manifest.Permissions.Secrets)
		m.sourceScheduler.RemoveInstance(instanceID)

		// Finish mutation barrier before deleting per-instance map entries so uninstalled IDs
		// do not accumulate across install/uninstall cycles (P2-11).
		// Note: lifecycleLocks is ref-counted and reclaimed automatically when the final holder
		// unlocks, preventing both split-mutex races and post-uninstall map leaks (R2).
		m.endInstanceMutation(instanceID)
		mutationEnded = true

		m.mu.Lock()
		delete(m.diags, instanceID)
		delete(m.instanceGen, instanceID)
		m.mu.Unlock()
		return deletedTargets, nil
	}()
	if err != nil {
		return err
	}

	for _, ref := range deletedTargets {
		m.targetRunner.RetireTargetInstance(ref.targetID, ref.targetInstanceID)
	}
	_, _ = m.GCCatalogArtifacts(ctx)
	m.notifyChange()
	return nil
}

// ListOfficialCatalog returns a read-only snapshot of available official catalog plugins.
func (m *Manager) ListOfficialCatalog() []official.CatalogItem {
	if m == nil || m.officialCatalog == nil {
		return []official.CatalogItem{}
	}
	return m.officialCatalog.List()
}

// MaterializeOfficialPlugin atomically writes the requested official catalog plugin into the
// immutable content-addressed catalog directory and returns its absolute artifact path.
// It NEVER installs or authorizes the plugin; callers must still run PreviewArtifact and Install/Reauthorize.
func (m *Manager) MaterializeOfficialPlugin(pluginID string) (string, error) {
	if m == nil || m.catalogStore == nil {
		return "", ErrCatalogStoreUnavailable
	}
	if m.officialCatalog == nil {
		return "", fmt.Errorf("%w: %q", official.ErrCatalogItemNotFound, pluginID)
	}
	item, ok := m.officialCatalog.Get(pluginID)
	if !ok {
		return "", fmt.Errorf("%w: %q", official.ErrCatalogItemNotFound, pluginID)
	}
	return m.catalogStore.Materialize(item)
}

// AvailableOfficialUpgrade checks whether the official catalog provides a newer artifact SHA-256
// for the given installed plugin instance (matching both PluginID and Role/Kind).
func (m *Manager) AvailableOfficialUpgrade(inst domain.PluginInstance) (official.CatalogItem, bool) {
	if m == nil || m.officialCatalog == nil {
		return official.CatalogItem{}, false
	}
	item, ok := m.officialCatalog.Get(inst.PluginID)
	if !ok {
		return official.CatalogItem{}, false
	}
	if string(item.Role) != string(inst.Kind) {
		return official.CatalogItem{}, false
	}
	if strings.EqualFold(strings.TrimSpace(item.ArtifactSHA256), strings.TrimSpace(inst.ApprovedSHA256)) {
		return official.CatalogItem{}, false
	}
	return item, true
}

// GCCatalogArtifacts performs reference-counted garbage collection on <data_dir>/plugins/catalog/,
// atomically acquiring the catalog store lock BEFORE reading DB references and active in-memory
// pins, removing only version directories not referenced by any plugin_instances row, not pinned
// by any in-flight install/reauthorize, and not equal to the current catalog's latest SHA-256 (R1).
func (m *Manager) GCCatalogArtifacts(ctx context.Context) (CatalogGCResult, error) {
	if m == nil || m.catalogStore == nil || m.store == nil {
		return CatalogGCResult{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return m.catalogStore.GCWithProvider(func() ([]domain.PluginInstance, error) {
		instances, err := m.store.PluginInstanceList(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("list plugin instances for catalog GC: %w", err)
		}
		return instances, nil
	}, m.officialCatalog)
}

func (m *Manager) validateAndPinCatalogArtifact(artifactPath string) (string, func(), error) {
	if m == nil || m.catalogStore == nil {
		trimmed := strings.TrimSpace(artifactPath)
		if trimmed == "" {
			return "", func() {}, domain.InvalidArgument("artifact_path must be a non-empty string")
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return "", func() {}, fmt.Errorf("resolve artifact_path: %w", err)
		}
		return abs, func() {}, nil
	}
	return m.catalogStore.ValidateAndPinArtifactPath(artifactPath)
}

// ListPlugins lists installed plugin instances, optionally filtered by kind.
func (m *Manager) ListPlugins(ctx context.Context, kind *domain.PluginKind) ([]domain.PluginInstance, error) {
	return m.store.PluginInstanceList(ctx, kind)
}

// GetPlugin retrieves one installed plugin instance by instance_id.
func (m *Manager) GetPlugin(ctx context.Context, instanceID string) (domain.PluginInstance, error) {
	return m.store.PluginInstanceGet(ctx, instanceID)
}

// TestPluginConnection runs the plugin's read-only testConnection hook after enforcing
// the artifact SHA-256 and approval gate. Its ephemeral sandbox is tracked under the instance's
// cancellation & generation lifecycle (R8) so disabling, pausing, uninstalling, or reconfiguring
// the instance immediately aborts in-flight probes and blocks subsequent outbound requests.
func (m *Manager) TestPluginConnection(ctx context.Context, instanceID string) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, plugins.ErrInstanceClosed
	}
	if m.mutating[instanceID] > 0 {
		m.mu.Unlock()
		return nil, plugins.ErrRunExpired
	}
	if m.instanceGen[instanceID] == 0 {
		m.instanceGen[instanceID] = 1
	}
	startGen := m.instanceGen[instanceID]
	closeCtx := m.closeCtx
	m.probeWG.Add(1)
	m.mu.Unlock()
	defer m.probeWG.Done()

	mergedCtx, cancelMerged := mergeCancelContexts(ctx, closeCtx)
	defer cancelMerged()

	inst, manifest, artifactBytes, approval, cfg, redactor, err := m.verifyInstanceArtifactForGen(mergedCtx, instanceID, startGen)
	if err != nil {
		return nil, err
	}
	sb, builtNetGen, err := m.buildSandbox(inst.InstanceID, manifest, artifactBytes, approval, cfg, 0, redactor, true)
	if err != nil {
		return nil, safeRedactError(redactor, nil, err)
	}
	if hook := m.beforeRegisterProbe; hook != nil {
		hook(inst.InstanceID)
	}

	probeCtx, probeCancel := context.WithCancel(mergedCtx)
	probe := &activeProbe{cancel: probeCancel, sandbox: sb}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		probeCancel()
		sb.Close()
		return nil, plugins.ErrInstanceClosed
	}
	if m.mutating[inst.InstanceID] > 0 || m.instanceGen[inst.InstanceID] != startGen {
		m.mu.Unlock()
		probeCancel()
		sb.Close()
		return nil, plugins.ErrRunExpired
	}
	if m.networkGen != builtNetGen {
		if ng := sb.NetworkGuard(); ng != nil {
			_ = ng.UpdateNetworkConfigGen(m.networkGen, m.networkSettings.ProxyMode, m.networkSettings.ProxyURL, m.networkSettings.AllowTUNFakeIP)
		}
	}
	m.nextProbeID++
	probeID := m.nextProbeID
	if m.activeProbes[inst.InstanceID] == nil {
		m.activeProbes[inst.InstanceID] = make(map[uint64]*activeProbe)
	}
	m.activeProbes[inst.InstanceID][probeID] = probe
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if instProbes := m.activeProbes[inst.InstanceID]; instProbes != nil {
			delete(instProbes, probeID)
			if len(instProbes) == 0 {
				delete(m.activeProbes, inst.InstanceID)
			}
		}
		m.mu.Unlock()
		probeCancel()
		sb.Close()
	}()

	start := time.Now()
	res, callErr := sb.Call(probeCtx, "testConnection", map[string]any{
		"instance_id": inst.InstanceID,
	})
	rec := RunRecord{
		Timestamp: m.clock.Now().UTC(),
		Hook:      "testConnection",
		Trigger:   "manual",
		Success:   callErr == nil,
		Duration:  time.Since(start),
	}
	if callErr != nil {
		callErr = safeRedactError(sb.Redactor(), nil, callErr)
		rec.ErrorSummary = safeRedactSummary(sb.Redactor(), nil, callErr, maxErrorSummaryBytes)
	}
	m.recordRun(inst.InstanceID, rec)
	return res, callErr
}

// SyncNow triggers an immediate synchronous run of a Source plugin instance without overlapping
// any in-flight scheduled or manual sync.
func (m *Manager) SyncNow(ctx context.Context, instanceID string) (SourceRunSummary, error) {
	return m.sourceScheduler.SyncNow(ctx, instanceID)
}

// SyncAllEnabledSources triggers an immediate non-overlapping sync across every enabled,
// unpaused Source plugin instance that does not require re-authorization.
func (m *Manager) SyncAllEnabledSources(ctx context.Context) map[string]error {
	return m.sourceScheduler.SyncAllNow(ctx)
}

// SubscribeChanges registers a listener notified whenever plugin inventory, authorization,
// configuration, or runtime execution status changes. Always invoked outside Manager locks
// with independent panic recovery.
func (m *Manager) SubscribeChanges(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	m.changeMu.Lock()
	m.nextChangeID++
	id := m.nextChangeID
	m.changeSubs = append(m.changeSubs, changeSubEntry{id: id, fn: fn})
	m.changeMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.changeMu.Lock()
			defer m.changeMu.Unlock()
			for i, entry := range m.changeSubs {
				if entry.id == id {
					m.changeSubs = append(m.changeSubs[:i], m.changeSubs[i+1:]...)
					break
				}
			}
		})
	}
}

func (m *Manager) notifyChange() {
	m.changeMu.RLock()
	subs := make([]func(), len(m.changeSubs))
	for i, entry := range m.changeSubs {
		subs[i] = entry.fn
	}
	m.changeMu.RUnlock()

	for _, fn := range subs {
		invokeChangeCallbackSafe(fn)
	}
}

func invokeChangeCallbackSafe(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			_ = r
		}
	}()
	fn()
}

// GetDiagnostics returns bounded, redacted diagnostics for an installed plugin instance (F17).
func (m *Manager) GetDiagnostics(instanceID string) PluginDiagnostics {
	d := m.getOrCreateDiags(instanceID)
	return PluginDiagnostics{
		InstanceID:         instanceID,
		Runs:               d.runs.Snapshot(),
		Logs:               d.logs.Snapshot(),
		NetworkDiagnostics: d.net.Snapshot(),
	}
}

// verifyInstanceArtifact captures the instance's current generation and verifies its on-disk
// artifact against persisted approval without ever letting a stale pre-upgrade run pollute an
// upgraded instance (R2).
func (m *Manager) verifyInstanceArtifact(
	ctx context.Context,
	instanceID string,
) (domain.PluginInstance, *plugins.Manifest, []byte, *plugins.ApprovalRecord, map[string]any, *plugins.Redactor, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return domain.PluginInstance{}, nil, nil, nil, nil, nil, plugins.ErrInstanceClosed
	}
	if m.mutating[instanceID] > 0 {
		m.mu.Unlock()
		return domain.PluginInstance{}, nil, nil, nil, nil, nil, plugins.ErrRunExpired
	}
	startGen := m.instanceGen[instanceID]
	m.mu.Unlock()

	return m.verifyInstanceArtifactForGen(ctx, instanceID, startGen)
}

// verifyInstanceArtifactForGen re-reads the on-disk artifact, recomputes SHA-256, and verifies
// approval against stored approved_sha256 & approval_record_json while binding any failure side
// effects strictly to startGen and the inspected approval snapshot (R2, R6).
func (m *Manager) verifyInstanceArtifactForGen(
	ctx context.Context,
	instanceID string,
	startGen uint64,
) (domain.PluginInstance, *plugins.Manifest, []byte, *plugins.ApprovalRecord, map[string]any, *plugins.Redactor, error) {
	getCtx, releaseDB, ok := m.enterStoreAccess(ctx, 0)
	if !ok {
		return domain.PluginInstance{}, nil, nil, nil, nil, nil, plugins.ErrInstanceClosed
	}
	inst, err := m.store.PluginInstanceGet(getCtx, instanceID)
	releaseDB()
	if err != nil {
		return domain.PluginInstance{}, nil, nil, nil, nil, nil, err
	}
	if !inst.Enabled {
		return inst, nil, nil, nil, nil, nil, plugins.ErrInstanceDisabled
	}

	expect := approvalExpectationFromInstance(inst)
	redactor, redactorErr := m.buildInstanceRedactor(ctx, inst)

	if hook := m.beforeVerifyReadArtifact; hook != nil {
		hook(inst.Clone())
	}

	artifactBytes, err := os.ReadFile(inst.ArtifactPath)
	if err != nil {
		gateErr := fmt.Errorf("%w: read artifact %q: %w", plugins.ErrApprovalRequired, inst.ArtifactPath, err)
		return inst, nil, nil, nil, nil, nil, m.handleVerificationFailure(ctx, inst, startGen, expect, redactor, redactorErr, gateErr)
	}

	// Gate 1: Strict SHA-256 check against approved_sha256 BEFORE parsing or compiling anything.
	actualHash := plugins.ComputeArtifactHash(artifactBytes)
	if !strings.EqualFold(actualHash, inst.ApprovedSHA256) {
		gateErr := fmt.Errorf("%w: %w: expected %s, got %s", plugins.ErrApprovalRequired, plugins.ErrArtifactHashMismatch, inst.ApprovedSHA256, actualHash)
		return inst, nil, nil, nil, nil, nil, m.handleVerificationFailure(ctx, inst, startGen, expect, redactor, redactorErr, gateErr)
	}

	// Gate 2: Parse manifest statically and run full VerifyApproval (permissions + derived hosts).
	manifest, err := parseManifestForArtifact(inst.ArtifactPath, "", artifactBytes)
	if err != nil {
		gateErr := fmt.Errorf("%w: %w", plugins.ErrApprovalRequired, err)
		return inst, nil, nil, nil, nil, nil, m.handleVerificationFailure(ctx, inst, startGen, expect, redactor, redactorErr, gateErr)
	}
	var approval plugins.ApprovalRecord
	if err := json.Unmarshal(inst.ApprovalRecordJSON, &approval); err != nil {
		return inst, nil, nil, nil, nil, nil, safeRedactError(redactor, redactorErr, fmt.Errorf("decode approval record: %w", err))
	}
	cfg, err := decodeConfigJSON(inst.ConfigJSON)
	if err != nil {
		return inst, nil, nil, nil, nil, nil, safeRedactError(redactor, redactorErr, err)
	}
	if err := plugins.VerifyApproval(manifest, artifactBytes, cfg, &approval); err != nil {
		return inst, nil, nil, nil, nil, nil, m.handleVerificationFailure(ctx, inst, startGen, expect, redactor, redactorErr, err)
	}

	// F7: Persisted reapproval_required strictly blocks execution even when on-disk bytes
	// were reverted to the previously approved SHA-256. Only explicit ReauthorizePlugin may
	// clear reapproval_required. Guard with startGen so a stale run never unschedules a newly
	// reauthorized instance (R2).
	if inst.Status == domain.PluginStatusReapprovalRequired {
		if !m.isInstanceGenCurrent(inst.InstanceID, startGen) {
			return inst, nil, nil, nil, nil, nil, plugins.ErrRunExpired
		}
		unlockLifecycle := m.lockInstanceLifecycle(inst.InstanceID)
		stale := !m.isInstanceGenCurrent(inst.InstanceID, startGen)
		closed := false
		if !stale {
			if hook := m.beforeReapprovalRecheck; hook != nil {
				hook(inst.Clone())
			}
			// R3-a: Guard persisted reapproval_required re-read behind enterStoreAccess so
			// post-shutdown verification terminates cleanly instead of hitting closed SQLite.
			recheckCtx, releaseDB, ok := m.enterStoreAccess(ctx, 0)
			if !ok {
				closed = true
			} else {
				cur, getErr := m.store.PluginInstanceGet(recheckCtx, inst.InstanceID)
				releaseDB()
				if getErr != nil || cur.Status != domain.PluginStatusReapprovalRequired {
					stale = true
				} else {
					m.sourceScheduler.UnscheduleInstance(inst.InstanceID)
				}
			}
		}
		unlockLifecycle()
		if closed {
			return inst, nil, nil, nil, nil, nil, plugins.ErrInstanceClosed
		}
		if stale {
			return inst, nil, nil, nil, nil, nil, plugins.ErrRunExpired
		}
		gateErr := fmt.Errorf("%w: plugin instance %q requires explicit re-authorization before running", plugins.ErrApprovalRequired, inst.InstanceID)
		return inst, nil, nil, nil, nil, nil, safeRedactError(redactor, redactorErr, gateErr)
	}

	if redactorErr != nil {
		return inst, nil, nil, nil, nil, nil, safeRedactError(redactor, redactorErr, redactorErr)
	}
	return inst, manifest, artifactBytes, &approval, cfg, redactor, nil
}

// handleVerificationFailure serializes failure state transition against concurrent upgrades,
// reauthorizations, and uninstalls (R2). If the instance was upgraded, re-authorized, or
// uninstalled since the run started, it returns plugins.ErrRunExpired with ZERO writes, ZERO
// sandbox invalidation, and ZERO timer unscheduling. If a concurrent verification of the SAME
// approval snapshot already marked reapproval_required, it preserves and returns the redacted gateErr.
func (m *Manager) handleVerificationFailure(
	ctx context.Context,
	inst domain.PluginInstance,
	startGen uint64,
	expect store.PluginApprovalExpectation,
	redactor *plugins.Redactor,
	redactorErr error,
	gateErr error,
) error {
	if !m.isInstanceGenCurrent(inst.InstanceID, startGen) {
		if m.matchesPersistedReapproval(ctx, inst.InstanceID, expect) {
			return safeRedactError(redactor, redactorErr, gateErr)
		}
		return plugins.ErrRunExpired
	}

	unlockLifecycle := m.lockInstanceLifecycle(inst.InstanceID)
	defer unlockLifecycle()

	if !m.isInstanceGenCurrent(inst.InstanceID, startGen) {
		if m.matchesPersistedReapproval(ctx, inst.InstanceID, expect) {
			return safeRedactError(redactor, redactorErr, gateErr)
		}
		return plugins.ErrRunExpired
	}
	if !m.markReapprovalRequired(ctx, inst.InstanceID, expect, redactor, redactorErr, gateErr) {
		return plugins.ErrRunExpired
	}
	m.invalidateSandbox(inst.InstanceID)
	return safeRedactError(redactor, redactorErr, gateErr)
}

func (m *Manager) matchesPersistedReapproval(ctx context.Context, instanceID string, expect store.PluginApprovalExpectation) bool {
	getCtx, releaseDB, ok := m.enterStoreAccess(ctx, 2*time.Second)
	if !ok {
		return false
	}
	cur, err := m.store.PluginInstanceGet(getCtx, instanceID)
	releaseDB()
	if err != nil {
		return false
	}
	return cur.Status == domain.PluginStatusReapprovalRequired &&
		cur.ArtifactPath == expect.ArtifactPath &&
		strings.EqualFold(cur.ApprovedSHA256, expect.ApprovedSHA256) &&
		string(cur.ApprovalRecordJSON) == string(expect.ApprovalRecordJSON)
}

func (m *Manager) isInstanceGenCurrent(instanceID string, expectedGen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.mutating[instanceID] > 0 {
		return false
	}
	return m.instanceGen[instanceID] == expectedGen
}

// isInstanceGenUnchanged reports whether instanceID has not been superseded by an upgrade,
// re-authorization, config mutation, or uninstall (even while Manager is gracefully closing
// in-flight deliveries, R9 + R2-b).
func (m *Manager) isInstanceGenUnchanged(instanceID string, expectedGen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mutating[instanceID] > 0 {
		return false
	}
	return m.instanceGen[instanceID] == expectedGen
}

func (m *Manager) currentInstanceGen(instanceID string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.instanceGen[instanceID]
}

func approvalExpectationFromInstance(inst domain.PluginInstance) store.PluginApprovalExpectation {
	return store.PluginApprovalExpectation{
		ArtifactPath:       inst.ArtifactPath,
		ApprovedSHA256:     inst.ApprovedSHA256,
		ApprovalRecordJSON: append(json.RawMessage(nil), inst.ApprovalRecordJSON...),
	}
}

// acquireVerifiedSandboxWithMeta returns the verified sandbox together with the exact startGen,
// persisted approval expectation, and a release func that tracks the sandbox as an active in-flight
// run until completion so consecutive UpdateNetworkSettings calls always refresh it (R2).
func (m *Manager) acquireVerifiedSandboxWithMeta(
	ctx context.Context,
	instanceID string,
	runTimeoutOverride time.Duration,
) (domain.PluginInstance, *plugins.Sandbox, uint64, store.PluginApprovalExpectation, func(), error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return domain.PluginInstance{}, nil, 0, store.PluginApprovalExpectation{}, func() {}, plugins.ErrInstanceClosed
	}
	if m.mutating[instanceID] > 0 {
		m.mu.Unlock()
		return domain.PluginInstance{}, nil, 0, store.PluginApprovalExpectation{}, func() {}, plugins.ErrRunExpired
	}
	if m.instanceGen[instanceID] == 0 {
		m.instanceGen[instanceID] = 1
	}
	startGen := m.instanceGen[instanceID]
	m.mu.Unlock()

	inst, manifest, artifactBytes, approval, cfg, redactor, err := m.verifyInstanceArtifactForGen(ctx, instanceID, startGen)
	if err != nil {
		return inst, nil, startGen, store.PluginApprovalExpectation{}, func() {}, err
	}
	expect := approvalExpectationFromInstance(inst)
	actualHash := plugins.ComputeArtifactHash(artifactBytes)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return inst, nil, startGen, expect, func() {}, plugins.ErrInstanceClosed
	}
	if m.mutating[inst.InstanceID] > 0 || m.instanceGen[inst.InstanceID] != startGen {
		m.mu.Unlock()
		return inst, nil, startGen, expect, func() {}, plugins.ErrRunExpired
	}
	nGen := m.networkGen
	cacheKey := fmt.Sprintf("%s|%s|%s|%d|%d", actualHash, string(inst.ConfigJSON), string(inst.ApprovalRecordJSON), nGen, runTimeoutOverride.Nanoseconds())
	if existing, ok := m.sandboxes[inst.InstanceID]; ok && m.sandboxKey[inst.InstanceID] == cacheKey {
		release := m.registerActiveRunLocked(inst.InstanceID, existing)
		m.mu.Unlock()
		return inst, existing, startGen, expect, release, nil
	}
	m.mu.Unlock()

	sb, builtNetGen, err := m.buildSandbox(inst.InstanceID, manifest, artifactBytes, approval, cfg, runTimeoutOverride, redactor, true)
	if err != nil {
		return inst, nil, startGen, expect, func() {}, safeRedactError(redactor, nil, err)
	}
	if hook := m.beforePublishSandbox; hook != nil {
		hook(inst.InstanceID)
	}

	var (
		prevToClose *plugins.Sandbox
		release     func()
	)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		sb.Close()
		return inst, nil, startGen, expect, func() {}, plugins.ErrInstanceClosed
	}
	if m.mutating[inst.InstanceID] > 0 || m.instanceGen[inst.InstanceID] != startGen {
		m.mu.Unlock()
		sb.Close()
		return inst, nil, startGen, expect, func() {}, plugins.ErrRunExpired
	}
	latestGen := m.networkGen
	latestKey := fmt.Sprintf("%s|%s|%s|%d|%d", actualHash, string(inst.ConfigJSON), string(inst.ApprovalRecordJSON), latestGen, runTimeoutOverride.Nanoseconds())
	if existing, ok := m.sandboxes[inst.InstanceID]; ok && m.sandboxKey[inst.InstanceID] == latestKey {
		release = m.registerActiveRunLocked(inst.InstanceID, existing)
		m.mu.Unlock()
		sb.Close()
		return inst, existing, startGen, expect, release, nil
	}
	if latestGen != builtNetGen {
		if ng := sb.NetworkGuard(); ng != nil {
			_ = ng.UpdateNetworkConfigGen(latestGen, m.networkSettings.ProxyMode, m.networkSettings.ProxyURL, m.networkSettings.AllowTUNFakeIP)
		}
	}
	prev := m.sandboxes[inst.InstanceID]
	m.sandboxes[inst.InstanceID] = sb
	m.sandboxKey[inst.InstanceID] = latestKey
	release = m.registerActiveRunLocked(inst.InstanceID, sb)
	if prev != nil && !m.isSandboxInActiveRunsLocked(prev) {
		prevToClose = prev
	}
	m.mu.Unlock()

	if prevToClose != nil {
		prevToClose.Close()
	}
	return inst, sb, startGen, expect, release, nil
}

func (m *Manager) registerActiveRunLocked(instanceID string, sb *plugins.Sandbox) func() {
	m.nextRunID++
	runID := m.nextRunID
	m.activeRuns[runID] = &activeRunSandbox{
		instanceID: instanceID,
		sandbox:    sb,
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			var shouldClose bool
			m.mu.Lock()
			delete(m.activeRuns, runID)
			if sb != nil && m.sandboxes[instanceID] != sb && !m.isSandboxInActiveRunsLocked(sb) {
				shouldClose = true
			}
			m.mu.Unlock()
			if shouldClose {
				sb.Close()
			}
		})
	}
}

func (m *Manager) isSandboxInActiveRunsLocked(target *plugins.Sandbox) bool {
	if target == nil {
		return false
	}
	for _, run := range m.activeRuns {
		if run != nil && run.sandbox == target {
			return true
		}
	}
	return false
}

func (m *Manager) buildSandbox(
	instanceID string,
	manifest *plugins.Manifest,
	artifactBytes []byte,
	approval *plugins.ApprovalRecord,
	cfg map[string]any,
	runTimeoutOverride time.Duration,
	redactor *plugins.Redactor,
	attachSecretProvider bool,
) (*plugins.Sandbox, uint64, error) {
	d := m.getOrCreateDiags(instanceID)
	cfgCopy := make(map[string]any, len(cfg))
	maps.Copy(cfgCopy, cfg)

	var secProvider plugins.SecretProvider
	if attachSecretProvider {
		secProvider = m.secProvider
	}

	m.mu.Lock()
	netSettings := m.networkSettings
	netGen := m.networkGen
	sysProxy := m.systemProxy
	m.mu.Unlock()

	sb, err := plugins.NewSandbox(plugins.SandboxOptions{
		InstanceID:          instanceID,
		Manifest:            manifest,
		Source:              artifactBytes,
		Approval:            approval,
		Config:              cfgCopy,
		KVStore:             m.kvStore,
		BatchCommitter:      m.committer,
		EntityLookup:        m.entityLookup,
		SecretProvider:      secProvider,
		Redactor:            redactor,
		Resolver:            m.resolver,
		BaseTransport:       m.baseTransport,
		TLSRootCAs:          m.tlsRootCAs,
		RawDialContext:      m.rawDialContext,
		ProxyMode:           netSettings.ProxyMode,
		ProxyURL:            netSettings.ProxyURL,
		AllowTUNFakeIP:      netSettings.AllowTUNFakeIP,
		SystemProxyDetector: sysProxy,
		RunTimeout:          runTimeoutOverride,
		DiagnosticCapacity:  m.diagCap,
		LogCapacity:         m.diagCap,
		LogSink: func(entry plugins.LogEntry) {
			d.logs.Push(entry)
		},
		DiagnosticHook: func(diag plugins.NetworkDiagnostic) {
			d.net.Push(diag)
		},
	})
	return sb, netGen, err
}

// lockInstanceLifecycle acquires the per-instance lifecycle mutex so install/uninstall/enable/
// pause/reconfigure/reauthorize/secret updates on the same instance_id strictly serialize (R5).
// Entries are reference-counted and deleted automatically once the last holder/waiter unlocks
// so uninstalled instance IDs never leak even when an in-flight worker finishes afterward (R2).
// Lock ordering invariant: ALWAYS acquire lifecycleMu BEFORE m.mu (never reverse).
func (m *Manager) lockInstanceLifecycle(instanceID string) func() {
	m.mu.Lock()
	entry, ok := m.lifecycleLocks[instanceID]
	if !ok {
		entry = &lifecycleLockEntry{}
		m.lifecycleLocks[instanceID] = entry
	}
	entry.refs++
	m.mu.Unlock()

	entry.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			m.mu.Lock()
			entry.refs--
			if entry.refs == 0 && m.lifecycleLocks[instanceID] == entry {
				delete(m.lifecycleLocks, instanceID)
			}
			m.mu.Unlock()
		})
	}
}

func (m *Manager) beginInstanceMutation(instanceID string) {
	m.mu.Lock()
	m.mutating[instanceID]++
	m.instanceGen[instanceID]++
	sb, probes := m.detachInstanceLocked(instanceID)
	m.mu.Unlock()
	closeDetachedInstance(sb, probes)
}

func (m *Manager) endInstanceMutation(instanceID string) {
	m.mu.Lock()
	if m.mutating[instanceID] > 1 {
		m.mutating[instanceID]--
	} else {
		delete(m.mutating, instanceID)
	}
	m.instanceGen[instanceID]++
	sb, probes := m.detachInstanceLocked(instanceID)
	m.mu.Unlock()
	closeDetachedInstance(sb, probes)
}

func (m *Manager) invalidateSandbox(instanceID string) {
	m.mu.Lock()
	m.instanceGen[instanceID]++
	sb, probes := m.detachInstanceLocked(instanceID)
	m.mu.Unlock()
	closeDetachedInstance(sb, probes)
}

func (m *Manager) detachInstanceLocked(instanceID string) ([]*plugins.Sandbox, []*activeProbe) {
	seen := make(map[*plugins.Sandbox]struct{})
	var sbs []*plugins.Sandbox
	if sb := m.sandboxes[instanceID]; sb != nil {
		seen[sb] = struct{}{}
		sbs = append(sbs, sb)
	}
	delete(m.sandboxes, instanceID)
	delete(m.sandboxKey, instanceID)
	for _, run := range m.activeRuns {
		if run != nil && run.instanceID == instanceID && run.sandbox != nil {
			if _, ok := seen[run.sandbox]; !ok {
				seen[run.sandbox] = struct{}{}
				sbs = append(sbs, run.sandbox)
			}
		}
	}
	var probes []*activeProbe
	if instProbes := m.activeProbes[instanceID]; len(instProbes) > 0 {
		probes = make([]*activeProbe, 0, len(instProbes))
		for _, p := range instProbes {
			probes = append(probes, p)
		}
		delete(m.activeProbes, instanceID)
	}
	return sbs, probes
}

func closeDetachedInstance(sbs []*plugins.Sandbox, probes []*activeProbe) {
	for _, p := range probes {
		if p.cancel != nil {
			p.cancel()
		}
		if p.sandbox != nil {
			p.sandbox.Close()
		}
	}
	for _, sb := range sbs {
		if sb != nil {
			sb.Close()
		}
	}
}

// buildInstanceRedactor builds an instance-scoped Redactor pre-populated with all secrets
// declared in the persisted approved manifest (plus composed auth header templates) BEFORE any
// disk artifact or companion manifest is read or validated (R6).
// Distinguishes secrets.ErrSecretNotFound (unconfigured) from real backend failures: any backend
// read failure returns ErrRedactionUnavailable so callers fail closed with fixed safe copy.
func (m *Manager) buildInstanceRedactor(ctx context.Context, inst domain.PluginInstance) (*plugins.Redactor, error) {
	r := plugins.NewRedactor()
	if inst.InstanceID == "" {
		return r, nil
	}
	var approvedManifest plugins.Manifest
	if len(inst.ApprovedManifestJSON) > 0 {
		if err := json.Unmarshal(inst.ApprovedManifestJSON, &approvedManifest); err != nil {
			return nil, ErrRedactionUnavailable
		}
	}
	seenRefs := make(map[string]struct{}, len(approvedManifest.Permissions.Secrets))
	for _, ref := range approvedManifest.Permissions.Secrets {
		if ref != "" {
			seenRefs[ref] = struct{}{}
		}
	}
	for _, b := range approvedManifest.Permissions.AuthBindings {
		if b.SecretRef != "" {
			seenRefs[b.SecretRef] = struct{}{}
		}
	}
	for _, ref := range approvedManifest.Permissions.CryptoHMACSecrets {
		if ref != "" {
			seenRefs[ref] = struct{}{}
		}
	}
	var imapUsername string
	if approvedManifest.Permissions.IMAP != nil {
		if approvedManifest.Permissions.IMAP.SecretRef != "" {
			seenRefs[approvedManifest.Permissions.IMAP.SecretRef] = struct{}{}
		}
		if cfg, cfgErr := decodeConfigJSON(inst.ConfigJSON); cfgErr == nil {
			if rawUser, ok := cfg[approvedManifest.Permissions.IMAP.FromConfigUsernameKey]; ok {
				if s, isStr := rawUser.(string); isStr {
					imapUsername = strings.TrimSpace(s)
				}
			}
		}
	}
	if len(seenRefs) == 0 {
		return r, nil
	}
	if m.secProvider == nil {
		return nil, ErrRedactionUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for ref := range seenRefs {
		val, err := m.secProvider.GetSecret(ctx, inst.InstanceID, ref)
		if err != nil {
			if errors.Is(err, secrets.ErrSecretNotFound) {
				continue
			}
			return nil, ErrRedactionUnavailable
		}
		if val == "" {
			continue
		}
		r.AddSecret(val)
		if approvedManifest.Permissions.IMAP != nil && ref == approvedManifest.Permissions.IMAP.SecretRef {
			r.AddIMAPCredentials(imapUsername, val)
		}
		for _, b := range approvedManifest.Permissions.AuthBindings {
			if b.SecretRef == ref && b.HeaderTemplate != "" {
				r.AddSecret(strings.ReplaceAll(b.HeaderTemplate, "{{secret}}", val))
			}
		}
	}
	return r, nil
}

func (m *Manager) getOrCreateDiags(instanceID string) *instanceDiagnostics {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.diags[instanceID]
	if !ok {
		d = &instanceDiagnostics{
			runs: plugins.NewRingBuffer[RunRecord](m.diagCap),
			logs: plugins.NewRingBuffer[plugins.LogEntry](m.diagCap),
			net:  plugins.NewRingBuffer[plugins.NetworkDiagnostic](m.diagCap),
		}
		m.diags[instanceID] = d
	}
	return d
}

func (m *Manager) recordRun(instanceID string, rec RunRecord) {
	m.getOrCreateDiags(instanceID).runs.Push(rec)
	m.notifyChange()
}

func (m *Manager) markReapprovalRequired(
	ctx context.Context,
	instanceID string,
	expect store.PluginApprovalExpectation,
	redactor *plugins.Redactor,
	redactorErr error,
	err error,
) bool {
	summary := safeRedactSummary(redactor, redactorErr, err, maxErrorSummaryBytes)
	nowISO := domain.FormatUTC(m.clock.Now())
	persistCtx, releaseDB, ok := m.enterStoreAccess(nil, 2*time.Second)
	if !ok {
		return false
	}
	marked, markErr := m.store.PluginInstanceMarkReapprovalIfMatching(
		persistCtx,
		instanceID,
		expect,
		&nowISO,
		&summary,
	)
	releaseDB()
	if markErr != nil || !marked {
		return false
	}
	// F7: Cancel armed Source timer ONLY AFTER conditional DB reapproval commit succeeded for
	// the exact inspected version so stale pre-upgrade checks never unschedule a newer version.
	m.sourceScheduler.UnscheduleInstance(instanceID)
	m.recordRun(instanceID, RunRecord{
		Timestamp:    m.clock.Now().UTC(),
		Hook:         "verifyApproval",
		Success:      false,
		ErrorSummary: summary,
	})
	return true
}

func (m *Manager) deleteInstanceSecrets(instanceID string, secretRefs []string) {
	for _, ref := range secretRefs {
		_ = m.secProvider.DeleteSecret(instanceID, ref)
	}
}

func (m *Manager) deleteInstanceSecretsErr(instanceID string, secretRefs []string) error {
	var errs []error
	for _, ref := range secretRefs {
		if err := m.secProvider.DeleteSecret(instanceID, ref); err != nil && !errors.Is(err, secrets.ErrSecretNotFound) {
			errs = append(errs, fmt.Errorf("rollback plugin secret %q: %w", ref, err))
		}
	}
	return errors.Join(errs...)
}

func loadArtifactAndManifestStatic(artifactPath, manifestPath string) (string, []byte, *plugins.Manifest, error) {
	if strings.TrimSpace(artifactPath) == "" {
		return "", nil, nil, domain.InvalidArgument("artifact_path must be a non-empty string")
	}
	absArtifact, err := filepath.Abs(artifactPath)
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve artifact_path: %w", err)
	}
	artifactBytes, err := os.ReadFile(absArtifact)
	if err != nil {
		return "", nil, nil, fmt.Errorf("read plugin artifact %q: %w", absArtifact, err)
	}
	manifest, err := parseManifestForArtifact(absArtifact, manifestPath, artifactBytes)
	if err != nil {
		return "", nil, nil, err
	}
	return absArtifact, artifactBytes, manifest, nil
}

func parseManifestForArtifact(artifactPath, manifestPath string, artifactBytes []byte) (*plugins.Manifest, error) {
	if strings.TrimSpace(manifestPath) != "" {
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			return nil, fmt.Errorf("read manifest %q: %w", manifestPath, err)
		}
		return plugins.ParseManifestJSON(raw)
	}
	ext := filepath.Ext(artifactPath)
	companion := strings.TrimSuffix(artifactPath, ext) + ".manifest.json"
	if raw, err := os.ReadFile(companion); err == nil {
		return plugins.ParseManifestJSON(raw)
	}
	return plugins.ParseEmbeddedManifest(artifactBytes)
}

func decodeConfigJSON(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode plugin config_json: %w", err)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	return cfg, nil
}

func redactAndTruncateError(redactor *plugins.Redactor, err error, maxBytes int) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if redactor != nil {
		return redactor.RedactAndTruncate(msg, maxBytes)
	}
	// Even without an instance redactor, truncate cleanly on UTF-8 boundary.
	return plugins.NewRedactor().RedactAndTruncate(msg, maxBytes)
}

type safeRedactedError struct {
	msg       string
	sentinels []error
}

func (e *safeRedactedError) Error() string {
	return e.msg
}

func (e *safeRedactedError) Unwrap() []error {
	return e.sentinels
}

// safeRedactError fails closed whenever secret redaction is unavailable (R6): it NEVER formats
// untrusted error text (which may contain manifest/artifact/URL substrings) and preserves only
// known safe sentinel errors for programmatic errors.Is checks.
func safeRedactError(redactor *plugins.Redactor, redactorErr error, err error) error {
	if err == nil {
		return nil
	}
	if redactorErr != nil || errors.Is(err, plugins.ErrRedactionUnavailable) {
		sentinels := []error{ErrRedactionUnavailable}
		for _, candidate := range []error{
			plugins.ErrApprovalRequired,
			plugins.ErrArtifactHashMismatch,
			plugins.ErrManifestHashMismatch,
			plugins.ErrPermissionExpanded,
			plugins.ErrDerivedFingerprintMismatch,
			plugins.ErrDerivedHostNotAuthorized,
			plugins.ErrInstanceDisabled,
			plugins.ErrInstanceClosed,
			plugins.ErrSecretNotAuthorized,
		} {
			if errors.Is(err, candidate) {
				sentinels = append(sentinels, candidate)
			}
		}
		return &safeRedactedError{
			msg:       safeRedactionUnavailableSummary,
			sentinels: sentinels,
		}
	}
	if redactor != nil {
		return redactor.RedactError(err)
	}
	return err
}

func safeRedactSummary(redactor *plugins.Redactor, redactorErr error, err error, maxBytes int) string {
	if err == nil {
		return ""
	}
	if redactorErr != nil || errors.Is(err, plugins.ErrRedactionUnavailable) {
		return plugins.NewRedactor().RedactAndTruncate(safeRedactionUnavailableSummary, maxBytes)
	}
	return redactAndTruncateError(redactor, err, maxBytes)
}
