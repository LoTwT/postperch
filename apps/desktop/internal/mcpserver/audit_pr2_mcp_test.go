package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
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
