package plugins

import (
	"container/list"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/MoeForge/moejs/webapi"
)

const maxCompiledModuleCacheEntries = 32

type compiledModuleCacheKey struct {
	entryName      string
	entryLang      EntryLang
	artifactSHA256 string
}

type compiledModuleCacheEntry struct {
	key compiledModuleCacheKey
	mod *moejs.Module
}

// compiledModuleCache is a bounded concurrency-safe LRU cache for immutable *moejs.Module
// instances. Verified against moejs@v0.2.0-alpha.3: Module is immutable and explicitly safe
// for concurrent Runtime.Load across goroutines (lazy fields use atomic.Pointer; bytecode.Function
// is immutable with per-realm inline caches in engine side tables).
type compiledModuleCache struct {
	mu    sync.Mutex
	limit int
	order *list.List
	items map[compiledModuleCacheKey]*list.Element
}

func newCompiledModuleCache(limit int) *compiledModuleCache {
	if limit < 1 {
		limit = maxCompiledModuleCacheEntries
	}
	return &compiledModuleCache{
		limit: limit,
		order: list.New(),
		items: make(map[compiledModuleCacheKey]*list.Element, limit),
	}
}

func (c *compiledModuleCache) get(key compiledModuleCacheKey) (*moejs.Module, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*compiledModuleCacheEntry).mod, true
	}
	return nil, false
}

func (c *compiledModuleCache) put(key compiledModuleCacheKey, mod *moejs.Module) {
	if mod == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		elem.Value.(*compiledModuleCacheEntry).mod = mod
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&compiledModuleCacheEntry{key: key, mod: mod})
	c.items[key] = elem
	for c.order.Len() > c.limit {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*compiledModuleCacheEntry).key)
	}
}

func (c *compiledModuleCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

var defaultCompiledModuleCache = newCompiledModuleCache(maxCompiledModuleCacheEntries)

func compilePluginModule(entryName string, entryLang EntryLang, source []byte) (*moejs.Module, error) {
	key := compiledModuleCacheKey{
		entryName:      entryName,
		entryLang:      entryLang,
		artifactSHA256: ComputeArtifactHash(source),
	}
	if cached, ok := defaultCompiledModuleCache.get(key); ok {
		return cached, nil
	}
	var (
		mod *moejs.Module
		err error
	)
	switch entryLang {
	case EntryLangTS:
		mod, err = moejs.CompileTS(entryName, string(source))
	default:
		mod, err = moejs.Compile(entryName, string(source))
	}
	if err != nil {
		return nil, err
	}
	if reqs := mod.Requests(); len(reqs) > 0 {
		return nil, fmt.Errorf("%w: module imports %v", ErrDynamicImportDisallowed, reqs)
	}
	defaultCompiledModuleCache.put(key, mod)
	return mod, nil
}

// SandboxOptions configures a single isolated plugin instance sandbox.
type SandboxOptions struct {
	InstanceID          string
	Manifest            *Manifest
	Source              []byte
	Approval            *ApprovalRecord
	Config              map[string]any
	KVStore             KVStore
	BatchCommitter      BatchCommitter
	EntityLookup        EntityLookupStore
	SecretProvider      SecretProvider
	Redactor            *Redactor
	Resolver            IPResolver
	BaseTransport       http.RoundTripper
	TLSRootCAs          *x509.CertPool
	RawDialContext      func(ctx context.Context, network, addr string) (net.Conn, error)
	ProxyMode           domain.NetworkProxyMode
	ProxyURL            string
	AllowTUNFakeIP      bool
	SystemProxyDetector *SystemProxyDetector
	LogSink             func(LogEntry)
	DiagnosticHook      func(NetworkDiagnostic)
	DiagnosticCapacity  int
	LogCapacity         int
	MaxLogBytes         int

	// Optional host ceiling overrides (strictly clamped to safe host ceilings).
	RunTimeout         time.Duration
	MemoryLimitBytes   int64
	MaxCompressedBytes int64
	MaxResponseBytes   int64
	MaxReturnBytes     int
	MaxDecodeBytes     int
}

// Sandbox runs one approved single-file JS/TS plugin inside an isolated moejs interpreter
// with TryLock concurrency control, monotonic runGen fencing, SSRF-guarded networking,
// controlled R2-a decompression, 5-tuple credential injection, and full-exit redaction.
type Sandbox struct {
	instanceID       string
	manifest         Manifest
	module           *moejs.Module
	config           map[string]any
	kv               KVStore
	committer        BatchCommitter
	entityLookup     EntityLookupStore
	secrets          SecretProvider
	redactor         *Redactor
	netGuard         *NetworkGuard
	logs             *RingBuffer[LogEntry]
	logSink          func(LogEntry)
	maxLogBytes      int
	runTimeout       time.Duration
	memoryLimitBytes int64
	maxReturnBytes   int
	maxDecodeBytes   int

	callMu   sync.Mutex
	disabled atomic.Bool
	closed   atomic.Bool

	stateMu      sync.Mutex
	runGen       uint64
	activeGen    uint64
	activeCancel context.CancelFunc
}

// NewSandbox verifies the static manifest and user approval snapshot (including artifact SHA-256
// and config-derived hosts), asserts pure Go interpreter mode (JIT disabled), compiles the
// single-file JS/TS module, and prepares the isolated network guard and redactor.
func NewSandbox(opts SandboxOptions) (*Sandbox, error) {
	if moejs.JITEnabled() {
		return nil, ErrJITEnabled
	}
	if opts.Manifest == nil {
		return nil, fmt.Errorf("%w: manifest is required", ErrManifestInvalid)
	}
	manifestCopy := *opts.Manifest
	manifestCopy.normalize()
	if err := manifestCopy.Validate(); err != nil {
		return nil, err
	}
	if err := VerifyApproval(&manifestCopy, opts.Source, opts.Config, opts.Approval); err != nil {
		return nil, err
	}

	instanceID := strings.TrimSpace(opts.InstanceID)
	if instanceID == "" {
		instanceID = manifestCopy.ID
	}

	entryName := manifestCopy.Entry
	if entryName == "" {
		if manifestCopy.EntryLang == EntryLangTS {
			entryName = manifestCopy.ID + ".ts"
		} else {
			entryName = manifestCopy.ID + ".js"
		}
	}

	mod, err := compilePluginModule(entryName, manifestCopy.EntryLang, opts.Source)
	if err != nil {
		return nil, err
	}

	redactor := opts.Redactor
	if redactor == nil {
		redactor = NewRedactor()
	}
	if opts.SecretProvider != nil {
		if err := preRegisterSecrets(context.Background(), instanceID, &manifestCopy, opts.Config, opts.SecretProvider, redactor); err != nil {
			return nil, err
		}
	}

	derivedHosts, derivedLoopbacks, err := DeriveNetworkTargetsFromConfig(&manifestCopy, opts.Config)
	if err != nil {
		return nil, scrubDerivedConfigError(err, redactor)
	}
	staticAuthBindings, derivedAuthBindings, err := ResolveAuthBindings(&manifestCopy, opts.Config)
	if err != nil {
		return nil, scrubDerivedConfigError(err, redactor)
	}
	effectiveAuthBindings := make([]AuthBinding, 0, len(staticAuthBindings)+len(derivedAuthBindings))
	effectiveAuthBindings = append(effectiveAuthBindings, staticAuthBindings...)
	effectiveAuthBindings = append(effectiveAuthBindings, derivedAuthBindings...)
	allAllowedHosts := mergeUniqueSorted(manifestCopy.Permissions.Network.Hosts, derivedHosts)

	runTimeout := resolveLimit(opts.RunTimeout, time.Duration(manifestCopy.Limits.RunTimeoutMS)*time.Millisecond, DefaultRunTimeout, MaxRunTimeout)
	memLimit := resolveLimit(opts.MemoryLimitBytes, manifestCopy.Limits.MemoryLimitBytes, DefaultMemoryLimitBytes, MaxMemoryLimitBytes)
	maxRespBytes := resolveLimit(opts.MaxResponseBytes, manifestCopy.Limits.MaxResponseBytes, DefaultMaxResponseBytes, MaxResponseBytesCeiling)
	maxCompBytes := opts.MaxCompressedBytes
	if maxCompBytes <= 0 || maxCompBytes > maxRespBytes {
		maxCompBytes = maxRespBytes
	}
	maxReturnBytes := resolveLimit(opts.MaxReturnBytes, manifestCopy.Limits.MaxReturnBytes, DefaultMaxReturnBytes, MaxReturnBytesCeiling)
	maxDecodeBytes := opts.MaxDecodeBytes
	if maxDecodeBytes <= 0 {
		maxDecodeBytes = DefaultMaxDecodeBytes
	}
	maxLogBytes := opts.MaxLogBytes
	if maxLogBytes <= 0 {
		maxLogBytes = DefaultMaxLogBytes
	}

	diagCap := opts.DiagnosticCapacity
	if diagCap <= 0 {
		diagCap = DefaultDiagnosticCap
	}
	logCap := opts.LogCapacity
	if logCap <= 0 {
		logCap = DefaultDiagnosticCap
	}

	netGuard, err := NewNetworkGuard(NetworkPolicy{
		InstanceID:                   instanceID,
		AllowedHosts:                 allAllowedHosts,
		AllowPublicRedirects:         manifestCopy.Permissions.Network.AllowPublicRedirects,
		MaxRedirects:                 effectiveMaxRedirects(manifestCopy.Permissions.Network),
		AllowLoopbackConfig:          manifestCopy.Permissions.Network.AllowLoopbackConfig,
		AllowedLoopbackAddrs:         derivedLoopbacks,
		DeclaredSecrets:              slices.Clone(manifestCopy.Permissions.Secrets),
		AuthBindings:                 effectiveAuthBindings,
		MaxCompressedBytes:           maxCompBytes,
		MaxResponseBytes:             maxRespBytes,
		Resolver:                     opts.Resolver,
		BaseTransport:                opts.BaseTransport,
		TLSRootCAs:                   opts.TLSRootCAs,
		RawDialContext:               opts.RawDialContext,
		ApprovedIMAPEndpoint:         cloneApprovedIMAPEndpoint(opts.Approval.ApprovedIMAPEndpoint),
		IMAPCredentialBoundEndpoint:  opts.Approval.IMAPCredentialBoundEndpoint,
		IMAPCredentialBoundSecretRef: opts.Approval.IMAPCredentialBoundSecretRef,
		ProxyMode:                    opts.ProxyMode,
		ProxyURL:                     opts.ProxyURL,
		AllowTUNFakeIP:               opts.AllowTUNFakeIP,
		SystemProxyDetector:          opts.SystemProxyDetector,
		SecretProvider:               opts.SecretProvider,
		Redactor:                     redactor,
		Diagnostics:                  NewRingBuffer[NetworkDiagnostic](diagCap),
		DiagnosticHook:               opts.DiagnosticHook,
	})
	if err != nil {
		return nil, err
	}

	cfgCopy := make(map[string]any, len(opts.Config))
	maps.Copy(cfgCopy, opts.Config)

	return &Sandbox{
		instanceID:       instanceID,
		manifest:         manifestCopy,
		module:           mod,
		config:           cfgCopy,
		kv:               opts.KVStore,
		committer:        opts.BatchCommitter,
		entityLookup:     opts.EntityLookup,
		secrets:          opts.SecretProvider,
		redactor:         redactor,
		netGuard:         netGuard,
		logs:             NewRingBuffer[LogEntry](logCap),
		logSink:          opts.LogSink,
		maxLogBytes:      maxLogBytes,
		runTimeout:       runTimeout,
		memoryLimitBytes: memLimit,
		maxReturnBytes:   maxReturnBytes,
		maxDecodeBytes:   maxDecodeBytes,
	}, nil
}

// NetworkGuard returns the instance's NetworkGuard so host orchestration can register
// verified derived credential paths or inspect bounded network diagnostics.
func (s *Sandbox) NetworkGuard() *NetworkGuard {
	return s.netGuard
}

// Logs returns the bounded ring buffer of redacted plugin log entries (F17).
func (s *Sandbox) Logs() *RingBuffer[LogEntry] {
	return s.logs
}

// Redactor returns the instance's secret redactor.
func (s *Sandbox) Redactor() *Redactor {
	return s.redactor
}

// RegisterVerifiedRepoDerivedPaths verifies repository metadata against an approved
// /repos/<owner>/<repo> binding and registers host-generated /repositories/<repo_id>/<stream> paths.
func (s *Sandbox) RegisterVerifiedRepoDerivedPaths(v RepoMetadataVerification) (int64, error) {
	return s.netGuard.RegisterVerifiedRepoDerivedPaths(v)
}

// Disable immediately disables this plugin instance, invalidating any active runGen and
// canceling any in-flight Call().
func (s *Sandbox) Disable() {
	s.disabled.Store(true)
	s.cancelActiveRun()
}

// Enable re-enables a previously disabled (non-closed) plugin instance.
func (s *Sandbox) Enable() error {
	if s.closed.Load() {
		return ErrInstanceClosed
	}
	s.disabled.Store(false)
	return nil
}

// Close permanently shuts down this plugin instance, canceling any active run and closing idle connections.
func (s *Sandbox) Close() {
	s.closed.Store(true)
	s.disabled.Store(true)
	s.cancelActiveRun()
	s.netGuard.CloseIdleConnections()
}

// Call executes an exported hook function on this plugin instance.
// Concurrency on the same instance is rejected immediately via callMu.TryLock() with ErrConcurrentCall.
func (s *Sandbox) Call(ctx context.Context, hookName string, args ...any) (any, error) {
	if !s.callMu.TryLock() {
		return nil, ErrConcurrentCall
	}
	defer s.callMu.Unlock()

	if s.closed.Load() {
		return nil, ErrInstanceClosed
	}
	if s.disabled.Load() {
		return nil, ErrInstanceDisabled
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// Refresh secret registrations before each run in case secrets were populated/rotated.
	// Fail closed immediately on any secret backend failure BEFORE executing any JS (R6).
	if s.secrets != nil {
		if err := preRegisterSecrets(ctx, s.instanceID, &s.manifest, s.config, s.secrets, s.redactor); err != nil {
			return nil, err
		}
	}

	// Reset per-call public-repo verification state and RequirePublicOnly derived bindings
	// so every Call (sync or testConnection) must freshly verify GET /repos/<o>/<r>.
	s.netGuard.ResetPublicRepoVerification()
	diagStartSeq := s.netGuard.Diagnostics().TotalPushed()

	runCtx, cancel := context.WithTimeout(ctx, s.runTimeout)
	gen := s.beginRun(runCtx, cancel)

	// Re-check disabled/closed after registering activeCancel so Disable()/Close() cannot race past us.
	if s.closed.Load() {
		s.invalidateRun(gen)
		cancel()
		return nil, ErrInstanceClosed
	}
	if s.disabled.Load() {
		s.invalidateRun(gen)
		cancel()
		return nil, ErrInstanceDisabled
	}

	rt := moejs.NewRuntime(moejs.Options{
		DisableDynamicCode: true,
		MemoryLimit:        s.memoryLimitBytes,
		Importer:           nil,
	})
	loop, err := eventloop.New(rt, eventloop.Options{})
	if err != nil {
		s.invalidateRun(gen)
		cancel()
		return nil, s.redactor.RedactError(err)
	}
	guardedRunCtx := withRunValidator(runCtx, func() error {
		return s.checkRunActive(runCtx, gen)
	})

	api, err := webapi.Install(loop, webapi.Options{
		Client: s.netGuard.Client(),
		Allow: func(req *http.Request) error {
			if err := s.checkRunActive(runCtx, gen); err != nil {
				return s.netGuard.recordAndWrapError(req, err)
			}
			return s.netGuard.AllowRequest(req)
		},
		Context: guardedRunCtx,
	})
	if err != nil {
		s.invalidateRun(gen)
		cancel()
		loop.Terminate()
		return nil, s.redactor.RedactError(err)
	}
	api.SetContext(guardedRunCtx)

	rs := newRunState(guardedRunCtx, gen, isReadOnlyHook(hookName))
	if err := installHostAPI(rt, s, rs); err != nil {
		s.invalidateRun(gen)
		cancel()
		api.Close()
		loop.Terminate()
		return nil, s.redactor.RedactError(err)
	}

	stopWatch := make(chan struct{})
	watchExited := make(chan struct{})
	go func() {
		defer close(watchExited)
		select {
		case <-runCtx.Done():
			s.invalidateRun(gen)
			loop.Interrupt(runCtx.Err())
		case <-stopWatch:
		}
	}()

	// Strict teardown order: invalidate runGen, force-close any IMAP conn with ZERO bytes written (R01),
	// stop watchdog, wait for watchdog exit, cancel runCtx, close webapi, terminate loop.
	defer func() {
		s.invalidateRun(gen)
		rs.forceCloseIMAPTeardown()
		close(stopWatch)
		<-watchExited
		cancel()
		api.Close()
		loop.Terminate()
	}()

	var (
		resVal    moejs.Value
		isPromise bool
	)

	runErr := loop.Run(func(rt *moejs.Runtime) error {
		if err := rt.Load(s.module); err != nil {
			return err
		}
		hook, err := s.module.Hook(hookName)
		if err != nil {
			return err
		}
		jsArgs := make([]moejs.Value, len(args))
		for i, a := range args {
			v, err := rt.FromGo(a)
			if err != nil {
				return err
			}
			jsArgs[i] = v
		}
		v, err := rt.Call(hook, jsArgs...)
		if err != nil {
			return err
		}
		resVal = v
		_, _, isPromise = moejs.PromiseResult(v)
		return nil
	})

	if runErr != nil {
		return nil, s.finalizeCallError(rt, rs, runCtx, runErr)
	}

	finalVal := resVal
	if isPromise {
		state, settled, _ := moejs.PromiseResult(resVal)
		switch state {
		case moejs.PromiseFulfilled:
			finalVal = settled
		case moejs.PromiseRejected:
			return nil, s.finalizeRejectedPromise(rs, runCtx, settled, diagStartSeq)
		default:
			if runCtx.Err() != nil {
				return nil, s.finalizeContextErrorWithRunState(rs, runCtx.Err())
			}
			return nil, s.redactor.RedactError(ErrPromiseUnsettled)
		}
	}

	if finalVal.IsUndefined() {
		rs.tryGracefulIMAPLogout(s)
		return nil, nil
	}
	goVal, err := rt.ToGoWith(finalVal, moejs.DecodeOptions{MaxBytes: s.maxReturnBytes})
	if err != nil {
		if errors.Is(err, moejs.ErrTooLarge) {
			return nil, s.redactor.RedactError(fmt.Errorf("%w: %w", ErrReturnTooLarge, err))
		}
		return nil, s.redactor.RedactError(err)
	}
	rs.tryGracefulIMAPLogout(s)
	return s.redactor.RedactValue(goVal), nil
}

func (s *Sandbox) finalizeCallError(rt *moejs.Runtime, rs *runState, runCtx context.Context, err error) error {
	// Preserve *moejs.MemoryLimitError / moejs.ErrMemoryLimit directly inside RedactedError.
	if errors.Is(err, moejs.ErrMemoryLimit) {
		return s.redactor.RedactError(err)
	}
	// If a host function threw an error carrying a Go sentinel (e.g., ErrRunExpired, *NetworkError), preserve it.
	if thrown, ok := rt.ThrownValue(err); ok {
		if hostErr, found := rs.lookupHostError(thrown); found {
			return s.redactor.RedactError(hostErr)
		}
	}
	// If the run was canceled due to Disable/Close or context timeout/cancel, preserve any
	// ErrRunExpired write-boundary error (wrapping both ErrRunExpired and context error) when present.
	if runCtx.Err() != nil {
		var intr *moejs.InterruptedError
		if errors.As(err, &intr) {
			return s.finalizeContextErrorWithRunState(rs, runCtx.Err())
		}
	}
	return s.redactor.RedactError(err)
}

func (s *Sandbox) finalizeRejectedPromise(rs *runState, runCtx context.Context, reason moejs.Value, diagStartSeq uint64) error {
	if hostErr, found := rs.lookupHostError(reason); found {
		return s.redactor.RedactError(hostErr)
	}
	if runCtx != nil && runCtx.Err() != nil {
		return s.finalizeContextErrorWithRunState(rs, runCtx.Err())
	}
	// Inspect own data property cause / cause.message without ever invoking untrusted JS getters or toString().
	var causeMsg string
	if reason.IsObject() {
		reasonObj := reason.AsObject()
		if reasonObj.Class() != engine.ClassProxy {
			if causeVal, ok := reasonObj.GetOwnDataValue(engine.InternKey("cause")); ok {
				if causeVal.IsString() {
					causeMsg = causeVal.AsString().String()
				} else if causeVal.IsObject() && causeVal.AsObject().Class() != engine.ClassProxy {
					if msgVal, ok := causeVal.AsObject().GetOwnDataValue(engine.InternKey("message")); ok && msgVal.IsString() {
						causeMsg = msgVal.AsString().String()
					}
				}
			}
		}
	}
	// If webapi.fetch rejected with TypeError("fetch failed", { cause }), link the matching
	// NetworkDiagnostic sentinel error recorded during THIS Call only.
	if causeMsg != "" {
		diags := s.netGuard.Diagnostics().SnapshotSince(diagStartSeq)
		for i := len(diags) - 1; i >= 0; i-- {
			if diags[i].Err != nil && strings.Contains(causeMsg, diags[i].Err.Error()) {
				return s.redactor.RedactError(diags[i].Err)
			}
		}
	}
	exc := &engine.Exception{Value: reason}
	if causeMsg != "" && !strings.Contains(exc.Error(), causeMsg) {
		return WrapRedactedError(fmt.Errorf("%w: %s", exc, causeMsg), s.redactor)
	}
	return s.redactor.RedactError(exc)
}

func scrubDerivedConfigError(err error, redactor *Redactor) error {
	if err == nil {
		return nil
	}
	msg := ScrubURLUserinfo(err.Error())
	if redactor != nil {
		msg = redactor.RedactString(msg)
	}
	return &RedactedError{
		message: msg,
		cause:   err,
	}
}

func (s *Sandbox) finalizeContextErrorWithRunState(rs *runState, ctxErr error) error {
	if expErr := rs.lastExpiredError(); expErr != nil {
		return s.redactor.RedactError(expErr)
	}
	return s.finalizeContextError(ctxErr)
}

func (s *Sandbox) finalizeContextError(ctxErr error) error {
	if s.closed.Load() {
		return s.redactor.RedactError(fmt.Errorf("%w: %w", ErrInstanceClosed, ctxErr))
	}
	if s.disabled.Load() {
		return s.redactor.RedactError(fmt.Errorf("%w: %w", ErrInstanceDisabled, ctxErr))
	}
	return s.redactor.RedactError(ctxErr)
}

func (s *Sandbox) beginRun(_ context.Context, cancel context.CancelFunc) uint64 {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.runGen++
	gen := s.runGen
	s.activeGen = gen
	s.activeCancel = cancel
	return gen
}

func (s *Sandbox) invalidateRun(gen uint64) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.activeGen == gen {
		s.activeGen = 0
		s.activeCancel = nil
	}
	if s.runGen == gen {
		s.runGen++
	}
}

func (s *Sandbox) cancelActiveRun() {
	s.stateMu.Lock()
	s.runGen++
	s.activeGen = 0
	cancel := s.activeCancel
	s.activeCancel = nil
	s.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// bumpRunGenOnly advances runGen without canceling runCtx or interrupting JS.
// Used in package tests to verify non-interrupted runGen drift rejection at write points (R1-b).
func (s *Sandbox) bumpRunGenOnly() {
	s.stateMu.Lock()
	s.runGen++
	s.activeGen = 0
	s.stateMu.Unlock()
}

func (s *Sandbox) checkRunActive(runCtx context.Context, gen uint64) error {
	if s.closed.Load() {
		return fmt.Errorf("%w: %w", ErrRunExpired, ErrInstanceClosed)
	}
	if s.disabled.Load() {
		return fmt.Errorf("%w: %w", ErrRunExpired, ErrInstanceDisabled)
	}
	if runCtx != nil && runCtx.Err() != nil {
		return fmt.Errorf("%w: %w", ErrRunExpired, runCtx.Err())
	}
	s.stateMu.Lock()
	active := s.activeGen
	current := s.runGen
	s.stateMu.Unlock()
	if active != gen || current != gen {
		return ErrRunExpired
	}
	return nil
}

func preRegisterSecrets(ctx context.Context, instanceID string, m *Manifest, cfg map[string]any, provider SecretProvider, redactor *Redactor) error {
	if provider == nil || m == nil || redactor == nil {
		return nil
	}
	seenRefs := make(map[string]struct{}, len(m.Permissions.Secrets))
	for _, ref := range m.Permissions.Secrets {
		if ref != "" {
			seenRefs[ref] = struct{}{}
		}
	}
	for _, b := range m.Permissions.AuthBindings {
		if b.SecretRef != "" {
			seenRefs[b.SecretRef] = struct{}{}
		}
	}
	for _, ref := range m.Permissions.CryptoHMACSecrets {
		if ref != "" {
			seenRefs[ref] = struct{}{}
		}
	}
	imapSecretRef := ""
	imapUsername := ""
	if m.Permissions.IMAP != nil {
		if m.Permissions.IMAP.SecretRef != "" {
			imapSecretRef = m.Permissions.IMAP.SecretRef
			seenRefs[imapSecretRef] = struct{}{}
		}
		if len(cfg) > 0 && m.Permissions.IMAP.FromConfigUsernameKey != "" {
			if rawUser, ok := lookupConfigValue(cfg, m.Permissions.IMAP.FromConfigUsernameKey); ok {
				if userStr, ok := rawUser.(string); ok {
					imapUsername = strings.TrimSpace(userStr)
				}
			}
		}
	}
	for ref := range seenRefs {
		val, err := provider.GetSecret(ctx, instanceID, ref)
		if err != nil {
			if errors.Is(err, ErrSecretNotFound) || errors.Is(err, secrets.ErrSecretNotFound) {
				continue
			}
			// R6: Fail closed with fixed safe copy; never expose untrusted/backend details or run JS unredacted.
			return fmt.Errorf("%w: plugin execution failed: secret backend unavailable (details redacted)", ErrRedactionUnavailable)
		}
		if val == "" {
			continue
		}
		redactor.AddSecret(val)
		if imapSecretRef != "" && ref == imapSecretRef {
			redactor.AddIMAPCredentials(imapUsername, val)
		}
		for _, b := range m.Permissions.AuthBindings {
			if b.SecretRef == ref && b.HeaderTemplate != "" {
				redactor.AddSecret(strings.ReplaceAll(b.HeaderTemplate, "{{secret}}", val))
			}
		}
	}
	return nil
}

func resolveLimit[T ~int | ~int64](hostOverride, manifestReq, def, ceil T) T {
	limit := def
	if manifestReq > 0 {
		limit = manifestReq
	}
	if limit > ceil {
		limit = ceil
	}
	if hostOverride > 0 {
		clamped := min(hostOverride, ceil)
		if manifestReq > 0 {
			if clamped < limit {
				limit = clamped
			}
		} else {
			limit = clamped
		}
	}
	return limit
}
