package mcpserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ErrControllerClosed is returned when Enable or RotateToken is called after Controller.Close.
var ErrControllerClosed = errors.New("mcpserver: controller is closed")

const (
	defaultNotifyTimeout       = 5 * time.Second
	defaultSSEDrainTimeout     = 2 * time.Second
	DefaultMaxRequestBodyBytes = int64(4 << 20) // 4 MiB
)

// ControllerOptions configures a local loopback Streamable HTTP MCP Controller.
type ControllerOptions struct {
	Store               *store.SQLiteStore
	EventBus            *service.ResourceEventBus
	Secrets             secrets.SecretsStore
	SecretKey           string
	ServerName          string
	ServerVersion       string
	SessionTimeout      time.Duration
	MaxRequestBodyBytes int64
	Logger              *slog.Logger
}

// Status describes the observable runtime state of the external MCP server.
// It intentionally never exposes the Bearer token.
type Status struct {
	Enabled             bool
	Endpoint            string
	Host                string
	Port                int
	Path                string
	ActiveSessions      int
	ActiveSubscriptions int
	HasToken            bool
}

type statusSubEntry struct {
	id uint64
	fn func(Status)
}

// Controller manages the lifecycle of the optional local loopback Streamable HTTP MCP server.
// By default it is disabled and binds no TCP port until Enable is explicitly invoked.
//
// Lock ordering invariant (strictly acyclic): lifecycleMu -> mu -> epoch.mu.
// HTTP request handlers only acquire mu and epoch.mu; status callbacks are always invoked
// after releasing lifecycleMu and mu so re-entrant lifecycle calls cannot interleave or deadlock.
type Controller struct {
	store               *store.SQLiteStore
	eventBus            *service.ResourceEventBus
	secrets             secrets.SecretsStore
	secretKey           string
	serverName          string
	serverVersion       string
	sessionTimeout      time.Duration
	maxRequestBodyBytes int64
	logger              *slog.Logger

	lifecycleMu sync.Mutex

	mu           sync.Mutex
	closed       bool
	enabled      bool
	host         string
	port         int
	path         string
	endpoint     string
	allowedHosts []string
	token        string
	hasToken     bool
	epochCounter uint64
	activeEpoch  *epochState
	httpServer   *http.Server
	listener     net.Listener
	serveDone    chan struct{}
	cleanupWG    sync.WaitGroup

	statusMu     sync.RWMutex
	nextStatusID uint64
	statusSubs   []statusSubEntry

	// Unexported deterministic test hook (nil in production).
	beforeUnexpectedExitCleanup func()
}

// NewController constructs a disabled MCP server controller.
func NewController(opts ControllerOptions) *Controller {
	secretKey := opts.SecretKey
	if secretKey == "" {
		secretKey = DefaultSecretKey
	}
	serverName := opts.ServerName
	if serverName == "" {
		serverName = DefaultServerName
	}
	serverVersion := opts.ServerVersion
	if serverVersion == "" {
		serverVersion = buildinfo.Current().ProductVersion
	}
	sessionTimeout := opts.SessionTimeout
	if sessionTimeout == 0 {
		sessionTimeout = DefaultSessionTimeout
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	maxReqBytes := opts.MaxRequestBodyBytes
	if maxReqBytes <= 0 {
		maxReqBytes = DefaultMaxRequestBodyBytes
	}

	return &Controller{
		store:               opts.Store,
		eventBus:            opts.EventBus,
		secrets:             opts.Secrets,
		secretKey:           secretKey,
		serverName:          serverName,
		serverVersion:       serverVersion,
		sessionTimeout:      sessionTimeout,
		maxRequestBodyBytes: maxReqBytes,
		logger:              logger,
		path:                DefaultPath,
	}
}

func (c *Controller) isClosed() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	return closed
}

// Enable starts the loopback-only Streamable HTTP MCP server.
// Every disabled -> enabled transition (and listener reconfiguration) generates a fresh
// >= 256-bit random Bearer token and persists it via internal/secrets so tokens from
// prior disabled runs are never reused (R1).
func (c *Controller) Enable(ctx context.Context, opts EnableOptions) (Status, error) {
	if c.store == nil {
		return Status{}, domain.InvalidArgument("mcpserver: store is required")
	}
	if c.secrets == nil {
		return Status{}, domain.InvalidArgument("mcpserver: secrets store is required")
	}
	if ctx != nil && ctx.Err() != nil {
		return Status{}, ctx.Err()
	}
	if c.isClosed() {
		return Status{}, ErrControllerClosed
	}

	cfg, err := normalizeEnableOptions(opts)
	if err != nil {
		return Status{}, err
	}

	c.lifecycleMu.Lock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.lifecycleMu.Unlock()
		return Status{}, ErrControllerClosed
	}
	if ctx != nil && ctx.Err() != nil {
		c.mu.Unlock()
		c.lifecycleMu.Unlock()
		return Status{}, ctx.Err()
	}
	wasEnabled := c.enabled
	sameConfig := wasEnabled && c.host == cfg.canonicalHost && c.path == cfg.path && (cfg.port == 0 || cfg.port == c.port)
	if sameConfig {
		status := c.statusLocked()
		c.mu.Unlock()
		c.lifecycleMu.Unlock()
		return status, nil
	}
	c.mu.Unlock()

	var disabledStatus Status
	if wasEnabled {
		var err error
		disabledStatus, err = c.disableLocked(ctx)
		if err != nil {
			c.lifecycleMu.Unlock()
			c.notifyStatus(disabledStatus)
			return Status{}, err
		}
		if ctx != nil && ctx.Err() != nil {
			c.lifecycleMu.Unlock()
			c.notifyStatus(disabledStatus)
			return Status{}, ctx.Err()
		}
	}

	// Generate and persist a brand-new >= 256-bit token inside lifecycleMu so no concurrent
	// RotateToken or Disable can interleave with listener startup (R1, R2).
	token, err := c.mintAndPersistTokenLocked()
	if err != nil {
		c.lifecycleMu.Unlock()
		if wasEnabled {
			c.notifyStatus(disabledStatus)
		}
		return Status{}, err
	}

	bindAddr := net.JoinHostPort(cfg.bindIP, strconv.Itoa(cfg.port))
	ln, err := net.Listen(cfg.network, bindAddr)
	if err != nil {
		_ = c.deletePersistedTokenLocked()
		c.lifecycleMu.Unlock()
		if wasEnabled {
			c.notifyStatus(disabledStatus)
		}
		return Status{}, fmt.Errorf("mcpserver: listen on %s: %w", bindAddr, err)
	}

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		_ = c.deletePersistedTokenLocked()
		c.lifecycleMu.Unlock()
		if wasEnabled {
			c.notifyStatus(disabledStatus)
		}
		return Status{}, errors.New("mcpserver: listener did not bind a TCP address")
	}

	boundPort := tcpAddr.Port
	httpSrv := &http.Server{
		Handler:           http.HandlerFunc(c.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveDone := make(chan struct{})

	c.mu.Lock()
	c.epochCounter++
	epoch := c.newEpochStateLocked(c.epochCounter, token)
	c.enabled = true
	c.host = cfg.canonicalHost
	c.port = boundPort
	c.path = cfg.path
	c.endpoint = formatEndpoint(cfg.canonicalHost, boundPort, cfg.path)
	c.allowedHosts = buildAllowedHosts(cfg.canonicalHost, boundPort)
	c.token = token
	c.hasToken = true
	c.activeEpoch = epoch
	c.httpServer = httpSrv
	c.listener = ln
	c.serveDone = serveDone
	status := c.statusLocked()
	c.mu.Unlock()

	go func(srv *http.Server, epEndpoint string) {
		defer close(serveDone)
		serveErr := srv.Serve(ln)
		if serveErr == nil || errors.Is(serveErr, http.ErrServerClosed) {
			return
		}
		c.logger.Error("mcpserver: HTTP listener exited unexpectedly", "endpoint", epEndpoint, "error", serveErr)

		// Sync controller state only if this server instance is still active (without acquiring
		// lifecycleMu here so Disable() waiting on serveDone can never deadlock).
		var (
			changed    bool
			exitEpoch  uint64
			nextStatus Status
			staleEpoch *epochState
		)
		c.mu.Lock()
		if c.httpServer == srv && c.enabled {
			c.enabled = false
			c.host = ""
			c.port = 0
			c.endpoint = ""
			c.allowedHosts = nil
			c.token = ""
			c.hasToken = false
			staleEpoch = c.activeEpoch
			c.activeEpoch = nil
			c.httpServer = nil
			c.listener = nil
			c.serveDone = nil
			c.epochCounter++
			exitEpoch = c.epochCounter
			nextStatus = c.statusLocked()
			// R5-a: Register cleanup task inside the same c.mu critical section that publishes
			// the disabled state so a concurrent Close() can never observe enabled=false with
			// cleanupWG == 0 and return before staleEpoch.shutdown() completes.
			c.cleanupWG.Add(1)
			changed = true
		}
		c.mu.Unlock()

		if changed {
			if hook := c.beforeUnexpectedExitCleanup; hook != nil {
				hook()
			}
			go func() {
				var doneOnce sync.Once
				finishCleanup := func() { doneOnce.Do(c.cleanupWG.Done) }
				defer finishCleanup()

				if staleEpoch != nil {
					staleEpoch.shutdown()
				}
				c.lifecycleMu.Lock()
				c.mu.Lock()
				stillDisabledAtExitEpoch := !c.enabled && !c.hasToken && c.epochCounter == exitEpoch
				c.mu.Unlock()
				if stillDisabledAtExitEpoch {
					_ = c.deletePersistedTokenLocked()
				}
				c.lifecycleMu.Unlock()

				// R5-b: Complete cleanupWG accounting strictly BEFORE invoking external status
				// callbacks so a SubscribeStatus listener calling Close() synchronously never
				// deadlocks waiting on itself.
				finishCleanup()

				if stillDisabledAtExitEpoch {
					c.notifyStatus(nextStatus)
				}
			}()
		}
	}(httpSrv, status.Endpoint)

	c.lifecycleMu.Unlock()

	c.notifyStatus(status)
	return status, nil
}

// Disable immediately terminates all active SSE streams, revokes all active MCP sessions,
// unsubscribes all EventBus listeners, closes the TCP listener, and deletes the persisted
// Bearer token so old tokens cannot be reused after re-enabling (F12, R1).
func (c *Controller) Disable(ctx context.Context) error {
	c.lifecycleMu.Lock()
	status, changed, err := c.disableAndReportLocked(ctx)
	c.lifecycleMu.Unlock()

	if changed {
		c.notifyStatus(status)
	}
	return err
}

func (c *Controller) disableLocked(ctx context.Context) (Status, error) {
	status, _, err := c.disableAndReportLocked(ctx)
	return status, err
}

func (c *Controller) disableAndReportLocked(_ context.Context) (Status, bool, error) {
	c.mu.Lock()
	wasEnabled := c.enabled
	hadToken := c.hasToken
	oldEpoch := c.activeEpoch
	httpSrv := c.httpServer
	serveDone := c.serveDone

	c.enabled = false
	c.host = ""
	c.port = 0
	c.endpoint = ""
	c.allowedHosts = nil
	c.token = ""
	c.hasToken = false
	c.activeEpoch = nil
	c.httpServer = nil
	c.listener = nil
	c.serveDone = nil
	if wasEnabled {
		c.epochCounter++
	}
	status := c.statusLocked()
	c.mu.Unlock()

	if !wasEnabled && !hadToken {
		// Still ensure no stale token lingers in secrets if one exists.
		if err := c.deletePersistedTokenLocked(); err != nil {
			return status, false, err
		}
		return status, false, nil
	}

	if oldEpoch != nil {
		oldEpoch.shutdown()
	}

	var errs []error
	if httpSrv != nil {
		httpSrv.SetKeepAlivesEnabled(false)
		if closeErr := httpSrv.Close(); closeErr != nil {
			errs = append(errs, closeErr)
		}
		if serveDone != nil {
			<-serveDone
		}
	}

	if delErr := c.deletePersistedTokenLocked(); delErr != nil {
		errs = append(errs, delErr)
	}

	return status, wasEnabled || hadToken, errors.Join(errs...)
}

// Close gracefully disables the MCP server, permanently seals it against future Enable/RotateToken
// calls, and cleans up all connections and subscriptions.
func (c *Controller) Close(ctx context.Context) error {
	c.lifecycleMu.Lock()
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	status, changed, err := c.disableAndReportLocked(ctx)
	c.lifecycleMu.Unlock()

	if changed {
		c.notifyStatus(status)
	}
	c.cleanupWG.Wait()
	return err
}

// RotateToken generates a new >= 256-bit random Bearer token, persists it via internal/secrets,
// immediately terminates all active SSE streams, revokes all old Mcp-Session-Id values,
// and cleans up all EventBus subscriptions from the previous epoch.
func (c *Controller) RotateToken(ctx context.Context) (string, error) {
	if c.secrets == nil {
		return "", domain.InvalidArgument("mcpserver: secrets store is required")
	}
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if c.isClosed() {
		return "", ErrControllerClosed
	}

	c.lifecycleMu.Lock()

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.lifecycleMu.Unlock()
		return "", ErrControllerClosed
	}
	if ctx != nil && ctx.Err() != nil {
		c.mu.Unlock()
		c.lifecycleMu.Unlock()
		return "", ctx.Err()
	}
	enabled := c.enabled
	startEpoch := c.epochCounter
	c.mu.Unlock()
	if !enabled {
		c.lifecycleMu.Unlock()
		return "", domain.InvalidArgument("mcpserver: cannot rotate token while MCP server is disabled")
	}

	newToken, err := c.mintAndPersistTokenLocked()
	if err != nil {
		c.lifecycleMu.Unlock()
		return "", err
	}

	c.mu.Lock()
	if !c.enabled || c.epochCounter != startEpoch || c.activeEpoch == nil {
		c.mu.Unlock()
		// R5: Listener exited or epoch changed while persisting the rotated token. Roll back
		// strictly if the currently persisted secret matches newToken so a subsequent Enable()
		// token can never be deleted, and never leave hasToken=true while disabled.
		_ = c.deletePersistedTokenIfMatchesLocked(newToken)
		c.lifecycleMu.Unlock()
		return "", domain.InvalidArgument("mcpserver: server disabled during token rotation")
	}

	c.token = newToken
	c.hasToken = true
	c.epochCounter++

	oldEpoch := c.activeEpoch
	c.activeEpoch = c.newEpochStateLocked(c.epochCounter, newToken)
	status := c.statusLocked()
	c.mu.Unlock()

	if oldEpoch != nil {
		oldEpoch.shutdown()
	}

	c.lifecycleMu.Unlock()

	c.notifyStatus(status)
	return newToken, nil
}

// Token returns the persisted Bearer token from internal/secrets (never logged).
func (c *Controller) Token() (string, error) {
	if c.secrets == nil {
		return "", domain.InvalidArgument("mcpserver: secrets store is required")
	}
	raw, err := c.secrets.Get(c.secretKey)
	if err != nil {
		return "", err
	}
	token := string(raw)
	if !isValidStoredToken(token) {
		return "", secrets.ErrSecretNotFound
	}
	return token, nil
}

// Status returns a point-in-time snapshot of the MCP server status.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked()
}

// Endpoint returns the active HTTP endpoint URL, or "" when disabled.
func (c *Controller) Endpoint() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.endpoint
}

// ActiveSubscriptions returns the total number of active external MCP resource subscriptions.
func (c *Controller) ActiveSubscriptions() int {
	c.mu.Lock()
	epoch := c.activeEpoch
	c.mu.Unlock()
	if epoch == nil {
		return 0
	}
	return epoch.subs.ActiveSubscriptions()
}

// BusSubscriptionCount returns the number of active ResourceEventBus handles held by the MCP server.
func (c *Controller) BusSubscriptionCount() int {
	c.mu.Lock()
	epoch := c.activeEpoch
	c.mu.Unlock()
	if epoch == nil {
		return 0
	}
	return epoch.subs.BusSubscriptionCount()
}

// ActiveTrackedSessions returns the number of currently tracked active sessions in the current epoch.
func (c *Controller) ActiveTrackedSessions() int {
	c.mu.Lock()
	epoch := c.activeEpoch
	c.mu.Unlock()
	if epoch == nil {
		return 0
	}
	return epoch.trackedSessionCount()
}

// SubscribeStatus registers a callback invoked whenever MCP status changes (enable/disable/rotate).
func (c *Controller) SubscribeStatus(fn func(Status)) func() {
	if fn == nil {
		return func() {}
	}
	c.statusMu.Lock()
	c.nextStatusID++
	id := c.nextStatusID
	c.statusSubs = append(c.statusSubs, statusSubEntry{id: id, fn: fn})
	c.statusMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.statusMu.Lock()
			defer c.statusMu.Unlock()
			for i, entry := range c.statusSubs {
				if entry.id == id {
					c.statusSubs = append(c.statusSubs[:i], c.statusSubs[i+1:]...)
					break
				}
			}
		})
	}
}

func (c *Controller) mintAndPersistTokenLocked() (string, error) {
	token, err := generateBearerToken()
	if err != nil {
		return "", err
	}
	if err := c.secrets.Set(c.secretKey, []byte(token)); err != nil {
		return "", fmt.Errorf("mcpserver: persist bearer token in secrets: %w", err)
	}
	return token, nil
}

func (c *Controller) deletePersistedTokenLocked() error {
	if c.secrets == nil {
		return nil
	}
	if err := c.secrets.Delete(c.secretKey); err != nil && !errors.Is(err, secrets.ErrSecretNotFound) {
		return fmt.Errorf("mcpserver: revoke bearer token in secrets: %w", err)
	}
	return nil
}

// deletePersistedTokenIfMatchesLocked revokes the persisted secret only when the stored value
// matches expectedToken, guaranteeing a rollback never deletes a newer token from a later Enable().
func (c *Controller) deletePersistedTokenIfMatchesLocked(expectedToken string) error {
	if c.secrets == nil || expectedToken == "" {
		return nil
	}
	raw, err := c.secrets.Get(c.secretKey)
	if err != nil {
		if errors.Is(err, secrets.ErrSecretNotFound) {
			return nil
		}
		return fmt.Errorf("mcpserver: read bearer token for conditional revoke: %w", err)
	}
	if subtle.ConstantTimeCompare(raw, []byte(expectedToken)) != 1 {
		return nil
	}
	return c.deletePersistedTokenLocked()
}

func (c *Controller) statusLocked() Status {
	activeSessions := 0
	activeSubs := 0
	if c.activeEpoch != nil {
		activeSessions = c.activeEpoch.activeSessionCount()
		activeSubs = c.activeEpoch.subs.ActiveSubscriptions()
	}
	return Status{
		Enabled:             c.enabled,
		Endpoint:            c.endpoint,
		Host:                c.host,
		Port:                c.port,
		Path:                c.path,
		ActiveSessions:      activeSessions,
		ActiveSubscriptions: activeSubs,
		HasToken:            c.hasToken,
	}
}

func (c *Controller) notifyEpochStatus(es *epochState) {
	c.mu.Lock()
	if !c.enabled || c.activeEpoch != es {
		c.mu.Unlock()
		return
	}
	status := c.statusLocked()
	c.mu.Unlock()
	c.notifyStatus(status)
}

func (c *Controller) notifyStatus(status Status) {
	c.statusMu.RLock()
	subs := make([]func(Status), len(c.statusSubs))
	for i, entry := range c.statusSubs {
		subs[i] = entry.fn
	}
	c.statusMu.RUnlock()

	for _, fn := range subs {
		invokeStatusCallbackSafe(fn, status)
	}
}

func invokeStatusCallbackSafe(fn func(Status), status Status) {
	defer func() {
		if r := recover(); r != nil {
			_ = r
		}
	}()
	fn(status)
}

func (c *Controller) serveHTTP(w http.ResponseWriter, req *http.Request) {
	c.mu.Lock()
	enabled := c.enabled
	allowedHosts := c.allowedHosts
	endpointPath := c.path
	epoch := c.activeEpoch
	c.mu.Unlock()

	if !enabled || epoch == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "MCP server is disabled")
		return
	}

	// 1. Exact Host header check (DNS rebinding protection, pure-ASCII).
	if !isAllowedHost(req.Host, allowedHosts) {
		writeJSONError(w, http.StatusForbidden, "forbidden_host", "Forbidden Host header")
		return
	}

	// 2. Strict Origin header check (allows missing Origin; rejects "null" and non-loopback, pure-ASCII).
	if !isAllowedOrigin(req.Header.Values("Origin")) {
		writeJSONError(w, http.StatusForbidden, "forbidden_origin", "Forbidden Origin header")
		return
	}

	// 3. Constant-time Bearer token check.
	if !verifyBearerToken(req.Header.Values("Authorization"), epoch.token) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="postperch"`)
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Unauthorized")
		return
	}

	// 4. Reject ambiguous or non-active Mcp-Session-Id with HTTP 401 (F12, R4).
	// Any Mcp-Session-Id not present in the current active epoch's live session set
	// (including revoked old-epoch IDs, rotated IDs, closed IDs, or forged IDs) receives 401
	// without maintaining any unbounded historical revocation map.
	sessionIDs := req.Header.Values("Mcp-Session-Id")
	if len(sessionIDs) > 1 {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", "Duplicate Mcp-Session-Id header")
		return
	}
	if len(sessionIDs) == 1 && sessionIDs[0] != "" {
		if !epoch.hasActiveSession(sessionIDs[0]) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="postperch"`)
			writeJSONError(w, http.StatusUnauthorized, "session_revoked", "Session is not active or has been revoked")
			return
		}
	}

	// 5. Exact endpoint path check.
	if req.URL.Path != endpointPath {
		writeJSONError(w, http.StatusNotFound, "not_found", "Endpoint not found")
		return
	}

	// 6. Enforce bounded request body size (default 4 MiB, P2-16).
	if req.ContentLength > c.maxRequestBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body exceeds maximum allowed size")
		return
	}
	if req.Body != nil {
		req.Body = http.MaxBytesReader(w, req.Body, c.maxRequestBodyBytes)
	}

	epoch.serveHTTP(w, req)
}

func writeJSONError(w http.ResponseWriter, statusCode int, code, message string) {
	payload, _ := json.Marshal(map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(statusCode)
	_, _ = w.Write(payload)
}

// epochState encapsulates all MCP server, session, SSE, and EventBus subscription state
// for a single Bearer token generation. Rotating the token or disabling the server tears
// down the entire epoch cleanly with zero residual sessions or subscriptions.
type epochState struct {
	epoch             uint64
	token             string
	ctx               context.Context
	cancel            context.CancelFunc
	mcpServer         *mcp.Server
	streamableHandler *mcp.StreamableHTTPHandler
	subs              *subscriptionRegistry
	onStateChange     func()

	mu             sync.Mutex
	closed         bool
	activeSessions map[string]struct{}           // live Mcp-Session-Id set (strictly O(active sessions))
	sessions       map[string]*mcp.ServerSession // tracked ServerSession handles with Wait() watchers
	activeSSE      map[string]int
	inFlightWG     sync.WaitGroup
}

func (e *epochState) emitStateChange() {
	if e == nil || e.onStateChange == nil {
		return
	}
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return
	}
	e.onStateChange()
}

func (c *Controller) newEpochStateLocked(epochNum uint64, token string) *epochState {
	epochCtx, epochCancel := context.WithCancel(context.Background())

	es := &epochState{
		epoch:          epochNum,
		token:          token,
		ctx:            epochCtx,
		cancel:         epochCancel,
		activeSessions: make(map[string]struct{}),
		sessions:       make(map[string]*mcp.ServerSession),
		activeSSE:      make(map[string]int),
	}
	es.onStateChange = func() {
		c.notifyEpochStatus(es)
	}

	var mcpServer *mcp.Server
	var excludedLookup func(context.Context) ([]string, error)
	if c.store != nil {
		excludedLookup = c.store.GetMCPExcludedSourceKeys
	}
	es.subs = newSubscriptionRegistry(c.eventBus, es.ctx, excludedLookup, c.logger, func(uri string) {
		if es.ctx.Err() != nil || mcpServer == nil {
			return
		}
		notifyCtx, cancel := context.WithTimeout(es.ctx, defaultNotifyTimeout)
		defer cancel()
		_ = mcpServer.ResourceUpdated(notifyCtx, &mcp.ResourceUpdatedNotificationParams{
			URI: uri,
		})
	})

	mcpServer = mcp.NewServer(&mcp.Implementation{
		Name:    c.serverName,
		Version: c.serverVersion,
	}, &mcp.ServerOptions{
		Logger: c.logger,
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{},
			Resources: &mcp.ResourceCapabilities{
				Subscribe: true,
			},
		},
		GetSessionID: func() string {
			sid, err := generateBearerToken()
			if err != nil {
				return ""
			}
			return sid
		},
		InitializedHandler: func(_ context.Context, req *mcp.InitializedRequest) {
			if req != nil && req.Session != nil {
				es.trackSession(req.Session)
			}
		},
		SubscribeHandler: func(_ context.Context, req *mcp.SubscribeRequest) error {
			if req == nil || req.Params == nil {
				return mcp.ResourceNotFoundError("")
			}
			if req.Session == nil {
				return mcp.ErrSessionMissing
			}
			es.trackSession(req.Session)
			if err := es.subs.Subscribe(req.Session.ID(), req.Params.URI); err != nil {
				return err
			}
			es.emitStateChange()
			return nil
		},
		UnsubscribeHandler: func(_ context.Context, req *mcp.UnsubscribeRequest) error {
			if req == nil || req.Params == nil {
				return mcp.ResourceNotFoundError("")
			}
			if req.Session == nil {
				return mcp.ErrSessionMissing
			}
			if err := es.subs.Unsubscribe(req.Session.ID(), req.Params.URI); err != nil {
				return err
			}
			es.emitStateChange()
			return nil
		},
	})

	registerWhitelistedTools(mcpServer, c.store, c.logger)
	registerWhitelistedResources(mcpServer, c.store, c.logger)

	es.mcpServer = mcpServer
	es.streamableHandler = mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server {
			return mcpServer
		},
		&mcp.StreamableHTTPOptions{
			JSONResponse:   true,
			SessionTimeout: c.sessionTimeout,
			Logger:         c.logger,
		},
	)
	return es
}

func (e *epochState) registerActiveSession(sid string) {
	if sid == "" {
		return
	}
	e.mu.Lock()
	added := false
	if !e.closed {
		if _, exists := e.activeSessions[sid]; !exists {
			e.activeSessions[sid] = struct{}{}
			added = true
		}
	}
	e.mu.Unlock()
	if added {
		e.emitStateChange()
	}
}

func (e *epochState) unregisterActiveSession(sid string) {
	if sid == "" {
		return
	}
	e.mu.Lock()
	delete(e.activeSessions, sid)
	e.mu.Unlock()
}

func (e *epochState) hasActiveSession(sid string) bool {
	if sid == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return false
	}
	_, ok := e.activeSessions[sid]
	return ok
}

func (e *epochState) trackedSessionCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.activeSessions)
}

func (e *epochState) ensureSessionTracked(sid string) {
	if sid == "" {
		return
	}
	ss := e.findSession(sid)
	if ss == nil {
		// Session already closed or failed initialization; ensure it does not linger in activeSessions.
		e.unregisterActiveSession(sid)
		return
	}
	e.trackSession(ss)
}

func (e *epochState) trackSession(ss *mcp.ServerSession) {
	if ss == nil {
		return
	}
	sid := ss.ID()
	if sid == "" {
		return
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		_ = ss.Close()
		return
	}
	e.activeSessions[sid] = struct{}{}
	if _, exists := e.sessions[sid]; exists {
		e.mu.Unlock()
		return
	}
	e.sessions[sid] = ss
	e.mu.Unlock()
	e.emitStateChange()

	go func() {
		_ = ss.Wait()
		e.onSessionClosed(sid, ss)
	}()
}

func (e *epochState) onSessionClosed(sid string, ss *mcp.ServerSession) {
	e.mu.Lock()
	if current, ok := e.sessions[sid]; ok && current == ss {
		delete(e.sessions, sid)
	}
	delete(e.activeSessions, sid)
	e.mu.Unlock()
	e.subs.CleanupSession(sid)
	e.emitStateChange()
}

func (e *epochState) findSession(sid string) *mcp.ServerSession {
	e.mu.Lock()
	ss := e.sessions[sid]
	e.mu.Unlock()
	if ss != nil {
		return ss
	}
	if e.mcpServer != nil {
		for cand := range e.mcpServer.Sessions() {
			if cand.ID() == sid {
				return cand
			}
		}
	}
	return nil
}

func (e *epochState) cleanupAndCloseSession(sid string) {
	if sid == "" {
		return
	}
	e.subs.CleanupSession(sid)
	e.mu.Lock()
	delete(e.activeSessions, sid)
	ss := e.sessions[sid]
	delete(e.sessions, sid)
	e.mu.Unlock()
	if ss == nil {
		ss = e.findSession(sid)
	}
	if ss != nil {
		_ = ss.Close()
	}
	e.emitStateChange()
}

func (e *epochState) activeSessionCount() int {
	if e.mcpServer == nil {
		return 0
	}
	count := 0
	for range e.mcpServer.Sessions() {
		count++
	}
	return count
}

func (e *epochState) serveHTTP(w http.ResponseWriter, req *http.Request) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Bearer realm="postperch"`)
		writeJSONError(w, http.StatusUnauthorized, "session_revoked", "Session has been revoked")
		return
	}
	e.inFlightWG.Add(1)
	e.mu.Unlock()
	defer e.inFlightWG.Done()

	origCtx := req.Context()
	reqCtx, cancelReq := context.WithCancel(origCtx)
	stopAfter := context.AfterFunc(e.ctx, cancelReq)
	defer func() {
		stopAfter()
		cancelReq()
	}()
	req = req.WithContext(reqCtx)

	sessionID := req.Header.Get("Mcp-Session-Id")

	if req.Method == http.MethodGet && sessionID != "" {
		e.mu.Lock()
		e.activeSSE[sessionID]++
		e.mu.Unlock()

		tw := &statusTrackingResponseWriter{ResponseWriter: w}
		e.streamableHandler.ServeHTTP(tw, req)

		e.mu.Lock()
		remaining := e.activeSSE[sessionID] - 1
		if remaining <= 0 {
			delete(e.activeSSE, sessionID)
			remaining = 0
		} else {
			e.activeSSE[sessionID] = remaining
		}
		e.mu.Unlock()

		// When a client abnormally drops its standalone SSE stream without sending DELETE or
		// resources/unsubscribe, immediately clean up its EventBus subscriptions and close
		// the orphaned session so zero handles leak.
		if tw.statusCode == http.StatusOK && remaining == 0 && origCtx.Err() != nil && e.ctx.Err() == nil {
			e.cleanupAndCloseSession(sessionID)
		}
		return
	}

	if req.Method == http.MethodDelete && sessionID != "" {
		tw := &statusTrackingResponseWriter{ResponseWriter: w}
		e.streamableHandler.ServeHTTP(tw, req)
		if tw.statusCode >= 200 && tw.statusCode < 300 {
			e.cleanupAndCloseSession(sessionID)
		}
		return
	}

	if req.Method == http.MethodPost && sessionID == "" {
		// New session initialization: register the issued Mcp-Session-Id BEFORE headers
		// hit the wire so immediate follow-up requests from the client are recognized,
		// and attach a Wait() watcher so closing/timeout removes it from activeSessions (R4).
		var issuedSID string
		tw := &statusTrackingResponseWriter{
			ResponseWriter: w,
			onWriteHeader: func(code int, hdr http.Header) {
				if code == http.StatusOK {
					if sid := hdr.Get("Mcp-Session-Id"); sid != "" {
						issuedSID = sid
						e.registerActiveSession(sid)
					}
				}
			},
		}
		e.streamableHandler.ServeHTTP(tw, req)
		if issuedSID != "" {
			e.ensureSessionTracked(issuedSID)
		}
		return
	}

	e.streamableHandler.ServeHTTP(w, req)
}

func (e *epochState) shutdown() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	tracked := make([]*mcp.ServerSession, 0, len(e.sessions))
	for _, ss := range e.sessions {
		tracked = append(tracked, ss)
	}
	e.sessions = make(map[string]*mcp.ServerSession)
	e.activeSessions = make(map[string]struct{})
	e.mu.Unlock()

	// 1. Cancel epoch context to unblock all in-flight SSE streams immediately.
	e.cancel()

	// 2. Unsubscribe all EventBus listeners immediately.
	e.subs.ClearAll()

	// 3. Close every active MCP session (both tracked and any initialized directly in mcp.Server).
	seen := make(map[*mcp.ServerSession]struct{}, len(tracked))
	for _, ss := range tracked {
		seen[ss] = struct{}{}
		_ = ss.Close()
	}
	if e.mcpServer != nil {
		for ss := range e.mcpServer.Sessions() {
			if _, ok := seen[ss]; !ok {
				_ = ss.Close()
			}
		}
	}

	// 4. Wait briefly for active HTTP/SSE handlers to finish writing EOF and exit.
	drained := make(chan struct{})
	go func() {
		e.inFlightWG.Wait()
		close(drained)
	}()
	timer := time.NewTimer(defaultSSEDrainTimeout)
	defer timer.Stop()
	select {
	case <-drained:
	case <-timer.C:
	}
}

type statusTrackingResponseWriter struct {
	http.ResponseWriter
	statusCode    int
	wroteHeader   bool
	onWriteHeader func(code int, hdr http.Header)
}

func (w *statusTrackingResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.statusCode = code
		w.wroteHeader = true
		if w.onWriteHeader != nil {
			w.onWriteHeader(code, w.ResponseWriter.Header())
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusTrackingResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusTrackingResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusTrackingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
