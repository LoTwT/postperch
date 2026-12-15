package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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
)

const (
	defaultDiagnosticCapacity = 64
	maxErrorSummaryBytes      = 512
	defaultShutdownTimeout    = 5 * time.Second
)

// ErrSyncInProgress is returned when SyncNow is invoked for a Source instance that is already syncing.
var ErrSyncInProgress = fmt.Errorf("scheduler: source sync already in progress: %w", plugins.ErrConcurrentCall)

// PluginPreview is the zero-execution static inspection result returned before user authorization.
type PluginPreview struct {
	Manifest       plugins.Manifest `json:"manifest"`
	ArtifactPath   string           `json:"artifact_path"`
	ArtifactSHA256 string           `json:"artifact_sha256"`
	ManifestHash   string           `json:"manifest_hash"`
}

// InstallPluginInput configures importing and authorizing a single-file local plugin.
type InstallPluginInput struct {
	InstanceID          string                   `json:"instance_id,omitempty"`
	DisplayName         string                   `json:"display_name,omitempty"`
	ArtifactPath        string                   `json:"artifact_path"`
	ManifestPath        string                   `json:"manifest_path,omitempty"`
	Config              map[string]any           `json:"config,omitempty"`
	Secrets             map[string]string        `json:"secrets,omitempty"`
	Enabled             *bool                    `json:"enabled,omitempty"`
	Paused              bool                     `json:"paused,omitempty"`
	TargetID            string                   `json:"target_id,omitempty"`
	TargetIdempotency   domain.TargetIdempotency `json:"target_idempotency,omitempty"`
	TargetMaxAttempts   int                      `json:"target_max_attempts,omitempty"`
	DestinationMetaJSON json.RawMessage          `json:"destination_meta_json,omitempty"`
}

// UpdatePluginConfigInput updates an installed plugin instance's non-secret configuration.
type UpdatePluginConfigInput struct {
	InstanceID          string                    `json:"instance_id"`
	Config              map[string]any            `json:"config"`
	ApproveDerivedHosts bool                      `json:"approve_derived_hosts,omitempty"`
	TargetIdempotency   *domain.TargetIdempotency `json:"target_idempotency,omitempty"`
	TargetMaxAttempts   *int                      `json:"target_max_attempts,omitempty"`
	DestinationMetaJSON json.RawMessage           `json:"destination_meta_json,omitempty"`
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
	Store              *store.SQLiteStore
	EventBus           *service.ResourceEventBus
	Secrets            secrets.SecretsStore
	Clock              domain.Clock
	IDGenerator        domain.IDGenerator
	TimerScheduler     service.TimerScheduler
	Resolver           plugins.IPResolver
	LeaseTTL           time.Duration
	DiagnosticCapacity int

	// Source scheduler tuning (all optional with safe production defaults).
	DefaultPollInterval time.Duration
	MinPollDelay        time.Duration
	MaxPollDelay        time.Duration
	InitialBackoff      time.Duration
	MaxBackoff          time.Duration
	ResumeJitterMax     time.Duration
	RandInt63n          func(n int64) int64

	// Target runner tuning (optional).
	TargetRetryDelay        time.Duration
	BeforeMarkSendAttempted func(del domain.Delivery)
}

type instanceDiagnostics struct {
	runs *plugins.RingBuffer[RunRecord]
	logs *plugins.RingBuffer[plugins.LogEntry]
	net  *plugins.RingBuffer[plugins.NetworkDiagnostic]
}

// Manager coordinates plugin authorization governance, SHA-256 execution gating,
// bounded diagnostics (F17), Source scheduling, and host-managed Target delivery execution.
type Manager struct {
	store       *store.SQLiteStore
	eventBus    *service.ResourceEventBus
	secProvider *SecretsStoreProvider
	kvStore     *SQLiteKVStore
	committer   *SQLiteBatchCommitter
	clock       domain.Clock
	idGen       domain.IDGenerator
	resolver    plugins.IPResolver
	diagCap     int

	sourceScheduler *SourceScheduler
	targetRunner    *TargetRunner

	mu         sync.Mutex
	sandboxes  map[string]*plugins.Sandbox
	sandboxKey map[string]string // cache key: approvedSHA256 + "|" + configJSON + "|" + secretGen
	secretGen  map[string]uint64
	diags      map[string]*instanceDiagnostics
	started    bool
	closed     bool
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

	m := &Manager{
		store:       opts.Store,
		eventBus:    opts.EventBus,
		secProvider: NewSecretsStoreProvider(opts.Secrets),
		kvStore:     NewSQLiteKVStore(opts.Store),
		committer:   NewSQLiteBatchCommitter(opts.Store),
		clock:       clock,
		idGen:       idGen,
		resolver:    opts.Resolver,
		diagCap:     diagCap,
		sandboxes:   make(map[string]*plugins.Sandbox),
		sandboxKey:  make(map[string]string),
		secretGen:   make(map[string]uint64),
		diags:       make(map[string]*instanceDiagnostics),
	}

	m.sourceScheduler = newSourceScheduler(m, SourceSchedulerOptions{
		Clock:               clock,
		TimerScheduler:      opts.TimerScheduler,
		DefaultPollInterval: opts.DefaultPollInterval,
		MinPollDelay:        opts.MinPollDelay,
		MaxPollDelay:        opts.MaxPollDelay,
		InitialBackoff:      opts.InitialBackoff,
		MaxBackoff:          opts.MaxBackoff,
		ResumeJitterMax:     opts.ResumeJitterMax,
		RandInt63n:          opts.RandInt63n,
	})
	m.targetRunner = newTargetRunner(m, TargetRunnerOptions{
		LeaseTTL:                opts.LeaseTTL,
		DefaultRetryDelay:       opts.TargetRetryDelay,
		BeforeMarkSendAttempted: opts.BeforeMarkSendAttempted,
	})
	return m
}

// SourceScheduler returns the managed SourceScheduler.
func (m *Manager) SourceScheduler() *SourceScheduler { return m.sourceScheduler }

// TargetRunner returns the managed TargetRunner.
func (m *Manager) TargetRunner() *TargetRunner { return m.targetRunner }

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

	if err := m.targetRunner.Start(ctx); err != nil {
		return err
	}
	if err := m.sourceScheduler.Start(ctx); err != nil {
		return err
	}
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

// Close gracefully shuts down TargetRunner (waiting for in-flight deliver calls within ctx),
// SourceScheduler, and all cached sandboxes.
func (m *Manager) Close(ctx context.Context) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()

	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer cancel()
	}

	// Stop new target claims and wait for in-flight deliveries first, while stopping source timers.
	m.sourceScheduler.Stop(ctx)
	m.targetRunner.Stop(ctx)

	m.mu.Lock()
	sandboxes := make([]*plugins.Sandbox, 0, len(m.sandboxes))
	for _, sb := range m.sandboxes {
		sandboxes = append(sandboxes, sb)
	}
	m.sandboxes = make(map[string]*plugins.Sandbox)
	m.sandboxKey = make(map[string]string)
	m.mu.Unlock()

	for _, sb := range sandboxes {
		sb.Close()
	}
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

// InstallPlugin statically validates, authorizes (binding artifact SHA-256 and derived hosts),
// persists the plugin instance (and target_configs row if kind == "target"), stores write-only
// secrets, and activates scheduling/delivery if enabled and unpaused.
func (m *Manager) InstallPlugin(ctx context.Context, in InstallPluginInput) (domain.PluginInstance, error) {
	absArtifact, artifactBytes, manifest, err := loadArtifactAndManifestStatic(in.ArtifactPath, in.ManifestPath)
	if err != nil {
		return domain.PluginInstance{}, err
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

	// Pre-validate compilation without executing any hooks.
	testSB, err := m.buildSandbox(instanceID, manifest, artifactBytes, approval, cfg, 0)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	testSB.Close()

	// Persist secrets (write-only, never stored in SQLite config_json).
	for ref, val := range in.Secrets {
		if err := m.secProvider.SetSecret(instanceID, ref, val); err != nil {
			return domain.PluginInstance{}, fmt.Errorf("store plugin secret %q: %w", ref, err)
		}
	}

	inst, err := m.store.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           instanceID,
		PluginID:             manifest.ID,
		Kind:                 domain.PluginKind(manifest.Role),
		DisplayName:          displayName,
		ArtifactPath:         absArtifact,
		ApprovedSHA256:       approval.ArtifactHash,
		ApprovedManifestJSON: manifestJSON,
		ApprovalRecordJSON:   approvalJSON,
		ConfigJSON:           cfgJSON,
		Enabled:              enabled,
		Paused:               in.Paused,
	})
	if err != nil {
		m.deleteInstanceSecrets(instanceID, manifest.Permissions.Secrets)
		return domain.PluginInstance{}, err
	}

	if inst.Kind == domain.PluginKindTarget {
		targetID := strings.TrimSpace(in.TargetID)
		if targetID == "" {
			targetID = inst.InstanceID
		}
		idem := in.TargetIdempotency
		if idem == "" {
			idem = domain.TargetIdempotencyUnknown
		}
		if _, err := m.store.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
			TargetID:            targetID,
			PluginInstanceID:    inst.InstanceID,
			DestinationMetaJSON: in.DestinationMetaJSON,
			Idempotency:         idem,
			MaxAttempts:         in.TargetMaxAttempts,
		}); err != nil {
			_ = m.store.PluginInstanceDelete(ctx, inst.InstanceID)
			m.deleteInstanceSecrets(instanceID, manifest.Permissions.Secrets)
			return domain.PluginInstance{}, err
		}
	}

	if inst.Kind == domain.PluginKindSource && inst.Enabled && !inst.Paused {
		m.sourceScheduler.ScheduleInstance(inst.InstanceID)
	}
	if inst.Kind == domain.PluginKindTarget && inst.Enabled && !inst.Paused {
		m.targetRunner.WakeAll()
	}
	return inst, nil
}

// ReauthorizePlugin re-reads the on-disk artifact, builds a fresh SHA-256 & permission approval
// snapshot, clears reapproval_required, and resumes scheduling/delivery if enabled and unpaused.
func (m *Manager) ReauthorizePlugin(ctx context.Context, instanceID string) (domain.PluginInstance, error) {
	inst, err := m.store.PluginInstanceGet(ctx, instanceID)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	_, artifactBytes, manifest, err := loadArtifactAndManifestStatic(inst.ArtifactPath, "")
	if err != nil {
		return domain.PluginInstance{}, err
	}
	if string(manifest.Role) != string(inst.Kind) {
		return domain.PluginInstance{}, fmt.Errorf("%w: plugin role changed from %q to %q", plugins.ErrPermissionExpanded, inst.Kind, manifest.Role)
	}
	cfg, err := decodeConfigJSON(inst.ConfigJSON)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	approval, err := plugins.NewApprovalRecord(manifest, artifactBytes, cfg, m.clock.Now())
	if err != nil {
		return domain.PluginInstance{}, err
	}

	// Verify compilation before approving.
	testSB, err := m.buildSandbox(inst.InstanceID, manifest, artifactBytes, approval, cfg, 0)
	if err != nil {
		return domain.PluginInstance{}, err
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

	m.invalidateSandbox(inst.InstanceID)
	updated, err := m.store.PluginInstanceUpdateApproval(
		ctx,
		inst.InstanceID,
		approval.ArtifactHash,
		manifestJSON,
		approvalJSON,
		nil,
	)
	if err != nil {
		return domain.PluginInstance{}, err
	}

	if updated.Kind == domain.PluginKindSource && updated.Enabled && !updated.Paused {
		m.sourceScheduler.ScheduleInstance(updated.InstanceID)
	}
	if updated.Kind == domain.PluginKindTarget && updated.Enabled && !updated.Paused {
		m.targetRunner.WakeAll()
	}
	return updated, nil
}

// UpdatePluginConfig updates non-secret configuration, enforcing approval checks on any newly
// derived hosts/loopback addresses, invalidating any in-flight runGen, and atomically bumping
// target_configs.config_revision for Target plugins (R5-a).
func (m *Manager) UpdatePluginConfig(ctx context.Context, in UpdatePluginConfigInput) (domain.PluginInstance, error) {
	inst, err := m.store.PluginInstanceGet(ctx, in.InstanceID)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	_, artifactBytes, manifest, err := loadArtifactAndManifestStatic(inst.ArtifactPath, "")
	if err != nil {
		return domain.PluginInstance{}, err
	}
	// Never silently approve a tampered artifact during a config update.
	if actualHash := plugins.ComputeArtifactHash(artifactBytes); !strings.EqualFold(actualHash, inst.ApprovedSHA256) {
		m.markReapprovalRequired(ctx, inst.InstanceID, nil, fmt.Errorf("%w: %w", plugins.ErrApprovalRequired, plugins.ErrArtifactHashMismatch))
		return domain.PluginInstance{}, fmt.Errorf("%w: %w", plugins.ErrApprovalRequired, plugins.ErrArtifactHashMismatch)
	}

	var currentApproval plugins.ApprovalRecord
	if err := json.Unmarshal(inst.ApprovalRecordJSON, &currentApproval); err != nil {
		return domain.PluginInstance{}, fmt.Errorf("decode stored approval record: %w", err)
	}

	cfg := in.Config
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return domain.PluginInstance{}, domain.InvalidArgument(fmt.Sprintf("marshal config: %v", err))
	}

	nextApproval := &currentApproval
	if in.ApproveDerivedHosts {
		nextApproval, err = plugins.NewApprovalRecord(manifest, artifactBytes, cfg, m.clock.Now())
		if err != nil {
			return domain.PluginInstance{}, err
		}
	} else {
		if err := plugins.VerifyApproval(manifest, artifactBytes, cfg, &currentApproval); err != nil {
			return domain.PluginInstance{}, err
		}
	}

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	approvalJSON, err := json.Marshal(nextApproval)
	if err != nil {
		return domain.PluginInstance{}, err
	}

	// Cancel any in-flight execution & invalidate cached sandbox before updating config (§3.2).
	m.invalidateSandbox(inst.InstanceID)

	updated, err := m.store.PluginInstanceUpdateApproval(
		ctx,
		inst.InstanceID,
		nextApproval.ArtifactHash,
		manifestJSON,
		approvalJSON,
		cfgJSON,
	)
	if err != nil {
		return domain.PluginInstance{}, err
	}

	// R5-a: advance config_revision on any active target_configs bound to this Target plugin instance.
	if updated.Kind == domain.PluginKindTarget {
		targets, err := m.store.TargetConfigList(ctx, false)
		if err != nil {
			return domain.PluginInstance{}, err
		}
		for _, tc := range targets {
			if tc.PluginInstanceID != updated.InstanceID {
				continue
			}
			if _, err := m.store.TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
				TargetID:            tc.TargetID,
				InstanceID:          tc.InstanceID,
				ExpectedRevision:    tc.ConfigRevision,
				DestinationMetaJSON: in.DestinationMetaJSON,
				Idempotency:         in.TargetIdempotency,
				MaxAttempts:         in.TargetMaxAttempts,
			}); err != nil {
				return domain.PluginInstance{}, err
			}
			m.targetRunner.WakeTarget(tc.TargetID)
		}
	}

	return updated, nil
}

// SetPluginSecrets stores write-only secrets for declared secret refs and refreshes the instance sandbox.
func (m *Manager) SetPluginSecrets(ctx context.Context, instanceID string, secretValues map[string]string) error {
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
	for ref, val := range secretValues {
		if err := m.secProvider.SetSecret(instanceID, ref, val); err != nil {
			return fmt.Errorf("store plugin secret %q: %w", ref, err)
		}
	}
	m.mu.Lock()
	m.secretGen[instanceID]++
	m.mu.Unlock()
	m.invalidateSandbox(instanceID)
	return nil
}

// SetPluginEnabled enables or disables an installed plugin instance.
func (m *Manager) SetPluginEnabled(ctx context.Context, instanceID string, enabled bool) (domain.PluginInstance, error) {
	if !enabled {
		m.sourceScheduler.UnscheduleInstance(instanceID)
		m.invalidateSandbox(instanceID)
	}
	updated, err := m.store.PluginInstanceSetEnabledPaused(ctx, instanceID, &enabled, nil)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	if updated.Enabled && !updated.Paused && updated.Status != domain.PluginStatusReapprovalRequired {
		if updated.Kind == domain.PluginKindSource {
			m.sourceScheduler.ScheduleInstance(updated.InstanceID)
		} else {
			m.targetRunner.WakeAll()
		}
	}
	return updated, nil
}

// SetPluginPaused pauses or resumes an installed plugin instance.
func (m *Manager) SetPluginPaused(ctx context.Context, instanceID string, paused bool) (domain.PluginInstance, error) {
	if paused {
		m.sourceScheduler.UnscheduleInstance(instanceID)
		m.invalidateSandbox(instanceID)
	}
	updated, err := m.store.PluginInstanceSetEnabledPaused(ctx, instanceID, nil, &paused)
	if err != nil {
		return domain.PluginInstance{}, err
	}
	if updated.Enabled && !updated.Paused && updated.Status != domain.PluginStatusReapprovalRequired {
		if updated.Kind == domain.PluginKindSource {
			m.sourceScheduler.ScheduleInstance(updated.InstanceID)
		} else {
			m.targetRunner.WakeAll()
		}
	}
	return updated, nil
}

// UninstallPlugin stops scheduling, cancels active runs, soft-deletes any bound target_configs (R5-a),
// removes plugin_instances + isolated KV + checkpoints, and deletes stored secrets.
func (m *Manager) UninstallPlugin(ctx context.Context, instanceID string) error {
	inst, err := m.store.PluginInstanceGet(ctx, instanceID)
	if err != nil {
		return err
	}
	m.sourceScheduler.UnscheduleInstance(instanceID)
	m.invalidateSandbox(instanceID)

	var deletedTargets []string
	if inst.Kind == domain.PluginKindTarget {
		targets, err := m.store.TargetConfigList(ctx, false)
		if err != nil {
			return err
		}
		for _, tc := range targets {
			if tc.PluginInstanceID == instanceID {
				if _, err := m.store.TargetConfigDelete(ctx, tc.TargetID); err != nil && !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
					return err
				}
				deletedTargets = append(deletedTargets, tc.TargetID)
			}
		}
	}

	var manifest plugins.Manifest
	_ = json.Unmarshal(inst.ApprovedManifestJSON, &manifest)

	if err := m.store.PluginInstanceDelete(ctx, instanceID); err != nil {
		return err
	}
	m.deleteInstanceSecrets(instanceID, manifest.Permissions.Secrets)

	m.mu.Lock()
	delete(m.diags, instanceID)
	delete(m.secretGen, instanceID)
	m.mu.Unlock()

	for _, targetID := range deletedTargets {
		m.targetRunner.WakeTarget(targetID)
	}
	return nil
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
// the artifact SHA-256 and approval gate. It uses an isolated ephemeral sandbox so manual
// probes never evict or close an active scheduler/target-runner sandbox.
func (m *Manager) TestPluginConnection(ctx context.Context, instanceID string) (any, error) {
	inst, manifest, artifactBytes, approval, cfg, err := m.verifyInstanceArtifact(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	sb, err := m.buildSandbox(inst.InstanceID, manifest, artifactBytes, approval, cfg, 0)
	if err != nil {
		return nil, err
	}
	defer sb.Close()

	start := time.Now()
	res, callErr := sb.Call(ctx, "testConnection", map[string]any{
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
		rec.ErrorSummary = redactAndTruncateError(sb.Redactor(), callErr, maxErrorSummaryBytes)
	}
	m.recordRun(inst.InstanceID, rec)
	return res, callErr
}

// SyncNow triggers an immediate synchronous run of a Source plugin instance without overlapping
// any in-flight scheduled or manual sync.
func (m *Manager) SyncNow(ctx context.Context, instanceID string) (SourceRunSummary, error) {
	return m.sourceScheduler.SyncNow(ctx, instanceID)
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

// verifyInstanceArtifact re-reads the on-disk artifact, recomputes SHA-256, and verifies
// approval against stored approved_sha256 & approval_record_json. If tampered or expanded,
// marks status = reapproval_required and refuses execution.
func (m *Manager) verifyInstanceArtifact(
	ctx context.Context,
	instanceID string,
) (domain.PluginInstance, *plugins.Manifest, []byte, *plugins.ApprovalRecord, map[string]any, error) {
	inst, err := m.store.PluginInstanceGet(ctx, instanceID)
	if err != nil {
		return domain.PluginInstance{}, nil, nil, nil, nil, err
	}
	if !inst.Enabled {
		return inst, nil, nil, nil, nil, plugins.ErrInstanceDisabled
	}

	artifactBytes, err := os.ReadFile(inst.ArtifactPath)
	if err != nil {
		m.markReapprovalRequired(ctx, inst.InstanceID, nil, fmt.Errorf("%w: read artifact: %v", plugins.ErrApprovalRequired, err))
		return inst, nil, nil, nil, nil, fmt.Errorf("%w: read artifact %q: %w", plugins.ErrApprovalRequired, inst.ArtifactPath, err)
	}

	// Gate 1: Strict SHA-256 check against approved_sha256 BEFORE parsing or compiling anything.
	actualHash := plugins.ComputeArtifactHash(artifactBytes)
	if !strings.EqualFold(actualHash, inst.ApprovedSHA256) {
		gateErr := fmt.Errorf("%w: %w: expected %s, got %s", plugins.ErrApprovalRequired, plugins.ErrArtifactHashMismatch, inst.ApprovedSHA256, actualHash)
		m.invalidateSandbox(inst.InstanceID)
		m.markReapprovalRequired(ctx, inst.InstanceID, nil, gateErr)
		return inst, nil, nil, nil, nil, gateErr
	}

	// Gate 2: Parse manifest statically and run full VerifyApproval (permissions + derived hosts).
	manifest, err := parseManifestForArtifact(inst.ArtifactPath, "", artifactBytes)
	if err != nil {
		gateErr := fmt.Errorf("%w: %w", plugins.ErrApprovalRequired, err)
		m.invalidateSandbox(inst.InstanceID)
		m.markReapprovalRequired(ctx, inst.InstanceID, nil, gateErr)
		return inst, nil, nil, nil, nil, gateErr
	}
	var approval plugins.ApprovalRecord
	if err := json.Unmarshal(inst.ApprovalRecordJSON, &approval); err != nil {
		return inst, nil, nil, nil, nil, fmt.Errorf("decode approval record: %w", err)
	}
	cfg, err := decodeConfigJSON(inst.ConfigJSON)
	if err != nil {
		return inst, nil, nil, nil, nil, err
	}
	if err := plugins.VerifyApproval(manifest, artifactBytes, cfg, &approval); err != nil {
		m.invalidateSandbox(inst.InstanceID)
		m.markReapprovalRequired(ctx, inst.InstanceID, nil, err)
		return inst, nil, nil, nil, nil, err
	}
	return inst, manifest, artifactBytes, &approval, cfg, nil
}

// loadVerifiedSandbox enforces the artifact SHA-256 & approval gate and returns a cached or
// freshly compiled Sandbox for the instance.
func (m *Manager) loadVerifiedSandbox(
	ctx context.Context,
	instanceID string,
	runTimeoutOverride time.Duration,
) (domain.PluginInstance, *plugins.Sandbox, error) {
	inst, manifest, artifactBytes, approval, cfg, err := m.verifyInstanceArtifact(ctx, instanceID)
	if err != nil {
		return inst, nil, err
	}
	actualHash := plugins.ComputeArtifactHash(artifactBytes)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return inst, nil, plugins.ErrInstanceClosed
	}
	sGen := m.secretGen[inst.InstanceID]
	cacheKey := fmt.Sprintf("%s|%s|%d|%d", actualHash, string(inst.ConfigJSON), sGen, runTimeoutOverride.Nanoseconds())
	if existing, ok := m.sandboxes[inst.InstanceID]; ok && m.sandboxKey[inst.InstanceID] == cacheKey {
		m.mu.Unlock()
		return inst, existing, nil
	}
	m.mu.Unlock()

	sb, err := m.buildSandbox(inst.InstanceID, manifest, artifactBytes, approval, cfg, runTimeoutOverride)
	if err != nil {
		return inst, nil, err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		sb.Close()
		return inst, nil, plugins.ErrInstanceClosed
	}
	if existing, ok := m.sandboxes[inst.InstanceID]; ok && m.sandboxKey[inst.InstanceID] == cacheKey {
		m.mu.Unlock()
		sb.Close()
		return inst, existing, nil
	}
	if prev := m.sandboxes[inst.InstanceID]; prev != nil {
		prev.Close()
	}
	m.sandboxes[inst.InstanceID] = sb
	m.sandboxKey[inst.InstanceID] = cacheKey
	m.mu.Unlock()

	return inst, sb, nil
}

func (m *Manager) buildSandbox(
	instanceID string,
	manifest *plugins.Manifest,
	artifactBytes []byte,
	approval *plugins.ApprovalRecord,
	cfg map[string]any,
	runTimeoutOverride time.Duration,
) (*plugins.Sandbox, error) {
	d := m.getOrCreateDiags(instanceID)
	cfgCopy := make(map[string]any, len(cfg))
	maps.Copy(cfgCopy, cfg)

	return plugins.NewSandbox(plugins.SandboxOptions{
		InstanceID:         instanceID,
		Manifest:           manifest,
		Source:             artifactBytes,
		Approval:           approval,
		Config:             cfgCopy,
		KVStore:            m.kvStore,
		BatchCommitter:     m.committer,
		SecretProvider:     m.secProvider,
		Resolver:           m.resolver,
		RunTimeout:         runTimeoutOverride,
		DiagnosticCapacity: m.diagCap,
		LogCapacity:        m.diagCap,
		LogSink: func(entry plugins.LogEntry) {
			d.logs.Push(entry)
		},
		DiagnosticHook: func(diag plugins.NetworkDiagnostic) {
			d.net.Push(diag)
		},
	})
}

func (m *Manager) invalidateSandbox(instanceID string) {
	m.mu.Lock()
	sb := m.sandboxes[instanceID]
	delete(m.sandboxes, instanceID)
	delete(m.sandboxKey, instanceID)
	m.mu.Unlock()
	if sb != nil {
		sb.Close()
	}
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
}

func (m *Manager) markReapprovalRequired(ctx context.Context, instanceID string, redactor *plugins.Redactor, err error) {
	summary := redactAndTruncateError(redactor, err, maxErrorSummaryBytes)
	nowISO := domain.FormatUTC(m.clock.Now())
	persistCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = m.store.PluginInstanceRecordRunState(
		persistCtx,
		instanceID,
		domain.PluginStatusReapprovalRequired,
		&nowISO,
		&summary,
		nil,
	)
	m.recordRun(instanceID, RunRecord{
		Timestamp:    m.clock.Now().UTC(),
		Hook:         "verifyApproval",
		Success:      false,
		ErrorSummary: summary,
	})
}

func (m *Manager) deleteInstanceSecrets(instanceID string, secretRefs []string) {
	for _, ref := range secretRefs {
		_ = m.secProvider.DeleteSecret(instanceID, ref)
	}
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
