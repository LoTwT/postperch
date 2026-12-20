package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type auditBearerRT struct {
	token string
	base  http.RoundTripper
}

func (rt auditBearerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	cp := req.Clone(req.Context())
	cp.Header.Set("Authorization", "Bearer "+rt.token)
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cp)
}

func newAuditBearerHTTPClient(token string) *http.Client {
	return &http.Client{Transport: auditBearerRT{token: token}}
}

func newAuditTestSecrets(t *testing.T) secrets.SecretsStore {
	t.Helper()
	sec, err := secrets.NewStore(secrets.Options{Keychain: newMemKeychain()})
	if err != nil {
		t.Fatalf("secrets.NewStore: %v", err)
	}
	return sec
}

// TestAuditPR2_P1_19_InternalErrorsSanitizedAndDisabledRotateRejected verifies P1-19:
//   - RotateToken() while disabled returns domain.ErrCodeInvalidArgument and persists zero secrets.
//   - Non-*domain.Error internal store failures on tools & resources are logged internally and
//     mapped to sanitized "internal_error" without leaking SQLite/file details.
func TestAuditPR2_P1_19_InternalErrorsSanitizedAndDisabledRotateRejected(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	sec := newAuditTestSecrets(t)
	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctrl := NewController(ControllerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  sec,
		Logger:   logger,
	})
	defer func() { _ = ctrl.Close(ctx) }()

	// 1. Disabled RotateToken MUST fail with InvalidArgument and NOT persist a token.
	if tok, err := ctrl.RotateToken(ctx); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) || tok != "" {
		t.Fatalf("RotateToken while disabled = (%q, %v), want empty + invalid_argument", tok, err)
	}
	if _, err := sec.Get(DefaultSecretKey); err == nil {
		t.Fatal("RotateToken while disabled must not persist a token in secrets store")
	}

	// 2. Enable server, connect MCP client, then close SQLite store to force non-*domain.Error failures.
	status, err := ctrl.Enable(ctx, EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, err := ctrl.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "p1-19-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   status.Endpoint,
		HTTPClient: newAuditBearerHTTPClient(token),
	}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	// Close the underlying store so subsequent tool/resource calls trigger non-domain "sql: database is closed".
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Tool call must return sanitized internal_error, never "sql: database is closed".
	toolRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolEntityList,
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool returned transport error instead of sanitized tool error: %v", err)
	}
	if !toolRes.IsError || len(toolRes.Content) == 0 {
		t.Fatalf("expected IsError tool result, got %+v", toolRes)
	}
	tc, ok := toolRes.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", toolRes.Content[0])
	}
	if strings.Contains(strings.ToLower(tc.Text), "sql") || strings.Contains(strings.ToLower(tc.Text), "closed") {
		t.Fatalf("tool error leaked internal DB details: %s", tc.Text)
	}
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(tc.Text), &env); err != nil {
		t.Fatalf("unmarshal tool error envelope: %v (raw=%s)", err, tc.Text)
	}
	if env.Error.Code != "internal_error" {
		t.Fatalf("tool error code = %q, want internal_error (raw=%s)", env.Error.Code, tc.Text)
	}

	// Resource read must return sanitized internal_error, never raw SQLite error text.
	_, resErr := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: domain.ResourceURIInbox})
	if resErr == nil {
		t.Fatal("expected ReadResource error on closed DB")
	}
	if strings.Contains(strings.ToLower(resErr.Error()), "database is closed") || strings.Contains(strings.ToLower(resErr.Error()), "sqlite") {
		t.Fatalf("ReadResource leaked internal DB error: %v", resErr)
	}
	if !strings.Contains(resErr.Error(), "internal_error") {
		t.Fatalf("ReadResource error = %v, want internal_error", resErr)
	}

	// Internal logger MUST have recorded the real underlying error for diagnostics.
	logged := logBuf.String()
	if !strings.Contains(logged, "mcpserver tool internal error") || !strings.Contains(logged, "mcpserver resource read internal error") {
		t.Fatalf("expected internal logger to record tool & resource errors, got:\n%s", logged)
	}
}

// TestAuditPR2_P2_16_MaxBytesReaderListenerSyncAndRetentionNotify verifies P2-16 & P1-17 MCP linkage:
//   - Oversized request body (known Content-Length and chunked) is rejected by MaxBytesReader.
//   - Unexpected listener closure logs error and flips Controller status to disabled.
//   - ResourceEventBus.NotifyResourceURIs(ResourceURIInbox) pushes notifications/resources/updated to MCP clients.
func TestAuditPR2_P2_16_MaxBytesReaderListenerSyncAndRetentionNotify(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	defer bus.Close()
	sec := newAuditTestSecrets(t)
	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctrl := NewController(ControllerOptions{
		Store:               st,
		EventBus:            bus,
		Secrets:             sec,
		MaxRequestBodyBytes: 1024, // 1 KiB for fast test
		Logger:              logger,
	})
	defer func() { _ = ctrl.Close(ctx) }()

	status, err := ctrl.Enable(ctx, EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, err := ctrl.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}

	// 1. Oversized request with explicit Content-Length -> HTTP 413.
	bigPayload := bytes.Repeat([]byte("a"), 2048)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, status.Endpoint, bytes.NewReader(bigPayload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("oversized POST failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized Content-Length status = %d, want 413", resp.StatusCode)
	}

	// 2. Oversized chunked request (ContentLength = -1) -> blocked by http.MaxBytesReader (non-2xx).
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"pad":"`))
		_, _ = pw.Write(bytes.Repeat([]byte("x"), 4096))
		_, _ = pw.Write([]byte(`"}}`))
		_ = pw.Close()
	}()
	chunkedReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, status.Endpoint, pr)
	chunkedReq.ContentLength = -1
	chunkedReq.Header.Set("Authorization", "Bearer "+token)
	chunkedReq.Header.Set("Content-Type", "application/json")
	chunkedResp, chunkedErr := http.DefaultClient.Do(chunkedReq)
	if chunkedErr == nil {
		_ = chunkedResp.Body.Close()
		if chunkedResp.StatusCode >= 200 && chunkedResp.StatusCode < 300 {
			t.Fatalf("expected oversized chunked body to be rejected, got HTTP %d", chunkedResp.StatusCode)
		}
	}

	// 3. P1-17: Subscribe to postperch://inbox and verify non-persisted NotifyResourceURIs reaches MCP client.
	notifiedCh := make(chan string, 2)
	client := mcp.NewClient(&mcp.Implementation{Name: "p2-16-client", Version: "1.0.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			if req != nil && req.Params != nil {
				select {
				case notifiedCh <- req.Params.URI:
				default:
				}
			}
		},
	})
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   status.Endpoint,
		HTTPClient: newAuditBearerHTTPClient(token),
	}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	if err := session.Subscribe(ctx, &mcp.SubscribeParams{URI: domain.ResourceURIInbox}); err != nil {
		_ = session.Close()
		t.Fatalf("Subscribe inbox: %v", err)
	}
	bus.NotifyResourceURIs(domain.ResourceURIInbox)
	select {
	case uri := <-notifiedCh:
		if uri != domain.ResourceURIInbox {
			t.Fatalf("notified URI = %q, want %q", uri, domain.ResourceURIInbox)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MCP resource updated notification after NotifyResourceURIs")
	}
	_ = session.Close()

	// 4. Unexpected listener closure syncs Controller status to disabled & logs error.
	disabledCh := make(chan Status, 2)
	unsub := ctrl.SubscribeStatus(func(s Status) {
		if !s.Enabled {
			select {
			case disabledCh <- s:
			default:
			}
		}
	})
	defer unsub()

	ctrl.mu.Lock()
	ln := ctrl.listener
	ctrl.mu.Unlock()
	if ln == nil {
		t.Fatal("expected active listener")
	}
	_ = ln.Close()

	select {
	case s := <-disabledCh:
		if s.Enabled {
			t.Fatalf("expected disabled status after unexpected listener exit, got %+v", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Controller to sync disabled state after unexpected listener close; status=%+v", ctrl.Status())
	}
	if !strings.Contains(logBuf.String(), "HTTP listener exited unexpectedly") {
		t.Fatalf("expected listener exit to be logged, got:\n%s", logBuf.String())
	}
}

type blockingNthSetSecrets struct {
	secrets.SecretsStore
	mu        sync.Mutex
	setCalls  int
	targetNth int
	enteredCh chan struct{}
	releaseCh chan struct{}
}

func (b *blockingNthSetSecrets) Set(key string, value []byte) error {
	b.mu.Lock()
	b.setCalls++
	nth := b.setCalls
	b.mu.Unlock()
	if nth == b.targetNth {
		close(b.enteredCh)
		<-b.releaseCh
	}
	return b.SecretsStore.Set(key, value)
}

// TestAuditPR2_R5_RotateTokenConcurrentListenerExitCleansPersistedToken deterministically verifies R5:
//  1. When RotateToken() blocks in the 2nd SecretsStore.Set while the HTTP listener exits unexpectedly
//     (and serveDone closes), resuming Set must roll back the rotated token, return an error, and leave
//     enabled=false, hasToken=false, and zero persisted token in SecretsStore.
//  2. A subsequent Enable() immediately afterward must succeed without its new persisted token being
//     deleted by any lingering listener-exit cleanup goroutine.
func TestAuditPR2_R5_RotateTokenConcurrentListenerExitCleansPersistedToken(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	defer bus.Close()

	baseSec := newAuditTestSecrets(t)
	blockingSec := &blockingNthSetSecrets{
		SecretsStore: baseSec,
		targetNth:    2, // 1st Set is Enable(), 2nd Set is RotateToken()
		enteredCh:    make(chan struct{}),
		releaseCh:    make(chan struct{}),
	}

	ctrl := NewController(ControllerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  blockingSec,
	})
	defer func() { _ = ctrl.Close(ctx) }()

	// 1. Enable MCP server (1st SecretsStore.Set succeeds).
	if _, err := ctrl.Enable(ctx, EnableOptions{Host: "127.0.0.1"}); err != nil {
		t.Fatalf("Enable #1: %v", err)
	}

	// Capture active listener & serveDone before starting concurrent RotateToken.
	ctrl.mu.Lock()
	ln := ctrl.listener
	serveDone := ctrl.serveDone
	ctrl.mu.Unlock()
	if ln == nil || serveDone == nil {
		t.Fatal("expected active listener and serveDone after Enable #1")
	}

	// 2. Start RotateToken and wait until it blocks inside the 2nd SecretsStore.Set.
	type rotateResult struct {
		token string
		err   error
	}
	rotCh := make(chan rotateResult, 1)
	go func() {
		tok, rErr := ctrl.RotateToken(ctx)
		rotCh <- rotateResult{token: tok, err: rErr}
	}()

	select {
	case <-blockingSec.enteredCh:
	case <-time.After(3 * time.Second):
		close(blockingSec.releaseCh)
		t.Fatal("timed out waiting for RotateToken to enter 2nd SecretsStore.Set")
	}

	// 3. Close the listener unexpectedly and wait for serveDone so Serve() flips enabled=false & bumps epoch.
	_ = ln.Close()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		close(blockingSec.releaseCh)
		t.Fatal("timed out waiting for serveDone after unexpected listener close")
	}

	// 4. Unblock 2nd SecretsStore.Set and verify RotateToken fails cleanly with zero leftover token.
	close(blockingSec.releaseCh)
	res := <-rotCh
	if res.err == nil {
		t.Fatalf("R5: expected RotateToken to return error after concurrent listener exit, got token=%q err=nil", res.token)
	}

	// Wait for any listener-exit cleanup goroutine to finish before checking disabled invariant.
	ctrl.cleanupWG.Wait()

	statusAfter := ctrl.Status()
	if statusAfter.Enabled || statusAfter.HasToken {
		t.Fatalf("R5: expected enabled=false hasToken=false after race, got %+v", statusAfter)
	}
	if _, err := baseSec.Get(DefaultSecretKey); err != secrets.ErrSecretNotFound {
		t.Fatalf("R5: expected persisted token deleted in disabled state, got err=%v", err)
	}

	// 5. Phase 2: Repeat race where Enable() is invoked IMMEDIATELY after RotateToken returns,
	//    verifying a lingering listener-exit cleanup goroutine can NEVER delete the new Enable token.
	blockingSec2 := &blockingNthSetSecrets{
		SecretsStore: baseSec,
		targetNth:    2,
		enteredCh:    make(chan struct{}),
		releaseCh:    make(chan struct{}),
	}
	ctrl2 := NewController(ControllerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  blockingSec2,
	})
	defer func() { _ = ctrl2.Close(ctx) }()

	if _, err := ctrl2.Enable(ctx, EnableOptions{Host: "127.0.0.1"}); err != nil {
		t.Fatalf("ctrl2 Enable #1: %v", err)
	}
	ctrl2.mu.Lock()
	ln2 := ctrl2.listener
	serveDone2 := ctrl2.serveDone
	ctrl2.mu.Unlock()

	rotCh2 := make(chan error, 1)
	go func() {
		_, rErr := ctrl2.RotateToken(ctx)
		rotCh2 <- rErr
	}()
	<-blockingSec2.enteredCh
	_ = ln2.Close()
	<-serveDone2
	close(blockingSec2.releaseCh)
	if rErr := <-rotCh2; rErr == nil {
		t.Fatal("R5 phase 2: expected RotateToken error")
	}

	// Immediately re-Enable without waiting for cleanupWG first.
	reenabled, err := ctrl2.Enable(ctx, EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("R5 phase 2: re-Enable failed: %v", err)
	}
	ctrl2.cleanupWG.Wait()

	if !reenabled.Enabled || !reenabled.HasToken {
		t.Fatalf("R5 phase 2: expected re-enabled status, got %+v", reenabled)
	}
	finalStatus := ctrl2.Status()
	if !finalStatus.Enabled || !finalStatus.HasToken {
		t.Fatalf("R5 phase 2: expected final status enabled=true hasToken=true, got %+v", finalStatus)
	}
	tokAfterReenable, err := ctrl2.Token()
	if err != nil || tokAfterReenable == "" {
		t.Fatalf("R5 phase 2: re-enabled token was erroneously deleted by cleanup (err=%v)", err)
	}
}

// TestAuditPR2_R5a_CloseWaitsForUnexpectedExitCleanupRegisteredUnderMu deterministically reproduces
// R5-a: once the Serve goroutine publishes disabled state under c.mu, cleanupWG.Add(1) has already
// executed inside the same c.mu critical section so a concurrent Close() never returns before
// staleEpoch.shutdown() and conditional token deletion complete.
func TestAuditPR2_R5a_CloseWaitsForUnexpectedExitCleanupRegisteredUnderMu(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	defer bus.Close()
	sec := newAuditTestSecrets(t)

	ctrl := NewController(ControllerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  sec,
	})
	defer func() { _ = ctrl.Close(ctx) }()

	if _, err := ctrl.Enable(ctx, EnableOptions{Host: "127.0.0.1"}); err != nil {
		t.Fatalf("Enable: %v", err)
	}

	ctrl.mu.Lock()
	ln := ctrl.listener
	staleEpoch := ctrl.activeEpoch
	ctrl.mu.Unlock()
	if ln == nil || staleEpoch == nil {
		t.Fatal("expected active listener and epoch")
	}

	hookEntered := make(chan struct{})
	allowCleanup := make(chan struct{})
	var hookOnce sync.Once
	ctrl.beforeUnexpectedExitCleanup = func() {
		hookOnce.Do(func() { close(hookEntered) })
		<-allowCleanup
	}

	// Trigger unexpected listener exit and pause right after c.mu published disabled state.
	_ = ln.Close()
	select {
	case <-hookEntered:
	case <-time.After(3 * time.Second):
		close(allowCleanup)
		t.Fatal("timed out waiting for beforeUnexpectedExitCleanup hook")
	}

	// Call Close() concurrently: it MUST NOT return before cleanup completes!
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- ctrl.Close(ctx)
	}()

	select {
	case err := <-closeDone:
		close(allowCleanup)
		t.Fatalf("R5-a: Close() returned prematurely before unexpected-exit cleanup completed (err=%v)", err)
	case <-time.After(80 * time.Millisecond):
	}

	// Verify staleEpoch has not yet shut down while cleanup is paused.
	staleEpoch.mu.Lock()
	closedBefore := staleEpoch.closed
	staleEpoch.mu.Unlock()
	if closedBefore {
		close(allowCleanup)
		t.Fatal("expected staleEpoch to remain open while cleanup hook is paused")
	}

	// Unblock cleanup and verify Close() returns ONLY after staleEpoch is closed and token revoked.
	close(allowCleanup)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close(): %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("R5-a: Close() deadlocked after releasing cleanup hook")
	}

	staleEpoch.mu.Lock()
	closedAfter := staleEpoch.closed
	staleEpoch.mu.Unlock()
	if !closedAfter {
		t.Fatal("R5-a: expected staleEpoch.closed == true when Close() returned")
	}
	if _, err := sec.Get(DefaultSecretKey); err != secrets.ErrSecretNotFound {
		t.Fatalf("R5-a: expected persisted token deleted when Close() returned, got err=%v", err)
	}
}

// TestAuditPR2_R5b_StatusCallbackReentrantCloseDoesNotDeadlock deterministically reproduces R5-b:
// a SubscribeStatus() callback synchronously invoking ctrl.Close(ctx) upon unexpected listener exit
// must NOT deadlock waiting on its own cleanupWG.Done().
func TestAuditPR2_R5b_StatusCallbackReentrantCloseDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	defer bus.Close()
	sec := newAuditTestSecrets(t)

	ctrl := NewController(ControllerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  sec,
	})
	defer func() { _ = ctrl.Close(ctx) }()

	if _, err := ctrl.Enable(ctx, EnableOptions{Host: "127.0.0.1"}); err != nil {
		t.Fatalf("Enable: %v", err)
	}

	closeErrCh := make(chan error, 1)
	var closeOnce sync.Once
	unsub := ctrl.SubscribeStatus(func(s Status) {
		if !s.Enabled {
			closeOnce.Do(func() {
				closeErrCh <- ctrl.Close(ctx)
			})
		}
	})
	defer unsub()

	ctrl.mu.Lock()
	ln := ctrl.listener
	ctrl.mu.Unlock()
	if ln == nil {
		t.Fatal("expected active listener")
	}
	_ = ln.Close()

	select {
	case err := <-closeErrCh:
		if err != nil {
			t.Fatalf("R5-b: re-entrant Close() returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("R5-b: SubscribeStatus callback calling Close() deadlocked on cleanupWG.Wait()")
	}

	status := ctrl.Status()
	if status.Enabled || status.HasToken {
		t.Fatalf("R5-b: expected disabled status after re-entrant Close(), got %+v", status)
	}
	if _, err := sec.Get(DefaultSecretKey); err != secrets.ErrSecretNotFound {
		t.Fatalf("R5-b: expected persisted token deleted, got err=%v", err)
	}
}

type countingSecretsStore struct {
	base     secrets.SecretsStore
	setCalls atomic.Int32
}

func (s *countingSecretsStore) Get(key string) ([]byte, error) { return s.base.Get(key) }
func (s *countingSecretsStore) Set(key string, value []byte) error {
	s.setCalls.Add(1)
	return s.base.Set(key, value)
}
func (s *countingSecretsStore) Delete(key string) error { return s.base.Delete(key) }
func (s *countingSecretsStore) Mode() secrets.Mode      { return s.base.Mode() }

// TestHardeningPRB_R2_ClosedControllerAndCanceledContextRefuseEnableAndRotate verifies R2:
//  1. Canceled ctx on Enable / RotateToken fails immediately with context.Canceled, zero Keychain
//     writes, and zero TCP listeners bound.
//  2. After Close(), Enable (with canceled or active ctx) and RotateToken fail immediately with
//     ErrControllerClosed / context.Canceled, zero Keychain writes, and zero TCP listeners bound.
func TestHardeningPRB_R2_ClosedControllerAndCanceledContextRefuseEnableAndRotate(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	defer bus.Close()
	sec := &countingSecretsStore{base: newAuditTestSecrets(t)}

	ctrl := NewController(ControllerOptions{
		Store:    st,
		EventBus: bus,
		Secrets:  sec,
	})

	// 1. Pre-canceled context on open controller must fail immediately without touching Keychain or binding TCP.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ctrl.Enable(canceledCtx, EnableOptions{Host: "127.0.0.1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Enable(canceledCtx) err = %v, want context.Canceled", err)
	}
	if sec.setCalls.Load() != 0 {
		t.Fatalf("Enable(canceledCtx) wrote Keychain %d times, want 0", sec.setCalls.Load())
	}
	if stNow := ctrl.Status(); stNow.Enabled || stNow.Port != 0 || stNow.Endpoint != "" {
		t.Fatalf("Enable(canceledCtx) started server: %+v", stNow)
	}

	// Enable once legitimately, then verify RotateToken(canceledCtx) refuses without Keychain writes.
	if _, err := ctrl.Enable(ctx, EnableOptions{Host: "127.0.0.1"}); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	setsAfterEnable := sec.setCalls.Load()
	if _, err := ctrl.RotateToken(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RotateToken(canceledCtx) err = %v, want context.Canceled", err)
	}
	if sec.setCalls.Load() != setsAfterEnable {
		t.Fatalf("RotateToken(canceledCtx) wrote Keychain unexpectedly")
	}

	// 2. Close() permanently seals controller: subsequent Enable / RotateToken MUST fail with zero side effects.
	if err := ctrl.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	setsAfterClose := sec.setCalls.Load()

	if _, err := ctrl.Enable(canceledCtx, EnableOptions{Host: "127.0.0.1"}); err == nil {
		t.Fatal("Enable(canceledCtx) after Close() must fail")
	}
	if _, err := ctrl.Enable(ctx, EnableOptions{Host: "127.0.0.1"}); !errors.Is(err, ErrControllerClosed) {
		t.Fatalf("Enable(ctx) after Close() err = %v, want ErrControllerClosed", err)
	}
	if _, err := ctrl.RotateToken(canceledCtx); err == nil {
		t.Fatal("RotateToken(canceledCtx) after Close() must fail")
	}
	if _, err := ctrl.RotateToken(ctx); !errors.Is(err, ErrControllerClosed) {
		t.Fatalf("RotateToken(ctx) after Close() err = %v, want ErrControllerClosed", err)
	}
	if sec.setCalls.Load() != setsAfterClose {
		t.Fatalf("Enable/RotateToken after Close() wrote Keychain %d extra times", sec.setCalls.Load()-setsAfterClose)
	}
	if stFinal := ctrl.Status(); stFinal.Enabled || stFinal.Port != 0 || stFinal.Endpoint != "" || stFinal.HasToken {
		t.Fatalf("controller became active after Close(): %+v", stFinal)
	}
	if _, err := sec.Get(DefaultSecretKey); err != secrets.ErrSecretNotFound {
		t.Fatalf("expected no persisted MCP token after Close(), got err=%v", err)
	}
}
