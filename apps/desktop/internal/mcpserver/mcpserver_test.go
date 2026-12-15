package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

type memKeychain struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemKeychain() *memKeychain {
	return &memKeychain{data: make(map[string][]byte)}
}

func (m *memKeychain) Get(key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[key]
	if !ok {
		return nil, secrets.ErrSecretNotFound
	}
	return append([]byte(nil), v...), nil
}

func (m *memKeychain) Set(key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = append([]byte(nil), value...)
	return nil
}

func (m *memKeychain) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

type testHarness struct {
	dbPath  string
	store   *store.SQLiteStore
	bus     *service.ResourceEventBus
	secrets secrets.SecretsStore
	ctrl    *Controller
	logBuf  *bytes.Buffer
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "desktop.sqlite")
	st, err := store.Open(context.Background(), store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)

	secStore, err := secrets.NewStore(secrets.Options{Keychain: newMemKeychain()})
	if err != nil {
		detach()
		_ = st.Close()
		t.Fatalf("secrets.NewStore: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctrl := NewController(ControllerOptions{
		Store:         st,
		EventBus:      bus,
		Secrets:       secStore,
		ServerVersion: "0.0.1-dev.0",
		Logger:        logger,
	})

	t.Cleanup(func() {
		_ = ctrl.Close(context.Background())
		detach()
		bus.Wait()
		bus.Clear()
		_ = st.Close()
	})

	return &testHarness{
		dbPath:  dbPath,
		store:   st,
		bus:     bus,
		secrets: secStore,
		ctrl:    ctrl,
		logBuf:  &logBuf,
	}
}

type authRoundTripper struct {
	base  http.RoundTripper
	token func() string
}

func (rt *authRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if tok := rt.token(); tok != "" {
		cloned.Header.Set("Authorization", "Bearer "+tok)
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

func connectGoMCPClient(
	t *testing.T,
	endpoint string,
	token string,
	onResourceUpdated func(context.Context, *mcp.ResourceUpdatedNotificationRequest),
) (*mcp.ClientSession, func()) {
	t.Helper()
	httpClient := &http.Client{
		Transport: &authRoundTripper{
			token: func() string { return token },
		},
	}
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "go-test-client",
		Version: "1.0.0",
	}, &mcp.ClientOptions{
		ResourceUpdatedHandler: onResourceUpdated,
	})
	transport := &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: httpClient,
		MaxRetries: -1,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("client.Connect(%s): %v", endpoint, err)
	}
	cleanup := func() {
		_ = session.Close()
		httpClient.CloseIdleConnections()
	}
	return session, cleanup
}

func initializeRawSession(t *testing.T, endpoint, hostHeader, token string) (sessionID string, status int, body []byte) {
	t.Helper()
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"raw-test","version":"1.0"}}}`
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(initBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if hostHeader != "" {
		req.Host = hostHeader
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("initialize POST failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.Header.Get("Mcp-Session-Id"), resp.StatusCode, data
}

func postRawJSONRPC(t *testing.T, endpoint, token, sessionID, payload string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-03-26")

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func parseToolError(t *testing.T, res *mcp.CallToolResult) *domain.Error {
	t.Helper()
	if res == nil || !res.IsError {
		t.Fatalf("expected IsError=true tool result, got %+v", res)
	}
	if len(res.Content) == 0 {
		t.Fatalf("expected error content, got empty")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	var env toolErrorEnvelope
	if err := json.Unmarshal([]byte(tc.Text), &env); err != nil {
		t.Fatalf("unmarshal tool error %q: %v", tc.Text, err)
	}
	if env.Error == nil {
		t.Fatalf("expected non-nil error payload in %q", tc.Text)
	}
	return env.Error
}

func parseToolJSON[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res == nil {
		t.Fatalf("nil tool result")
	}
	if res.IsError {
		t.Fatalf("unexpected tool error result: %+v", res.Content)
	}
	if len(res.Content) == 0 {
		t.Fatalf("empty tool result content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	var out T
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("unmarshal tool JSON %q: %v", tc.Text, err)
	}
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestDefaultDisabledAndCoreIndependent(t *testing.T) {
	h := newTestHarness(t)

	status := h.ctrl.Status()
	if status.Enabled {
		t.Fatalf("expected MCP server disabled by default")
	}
	if status.Endpoint != "" || status.Port != 0 {
		t.Fatalf("expected no endpoint/port while disabled, got %+v", status)
	}
	if status.HasToken {
		t.Fatalf("expected no token generated while disabled")
	}
	if _, err := h.ctrl.Token(); !errors.Is(err, secrets.ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound before first enable, got %v", err)
	}

	// Core inbox store & EventBus must work completely independently while MCP is disabled.
	gotUpdate := make(chan string, 1)
	unsub := h.bus.Subscribe(domain.ResourceURIInbox, func(uri string) {
		gotUpdate <- uri
	})
	defer unsub()

	created, err := h.store.MessageCreate(context.Background(), domain.MessageCreateInput{
		SourceID:    "local-src",
		ExternalID:  "ext-1",
		Kind:        "note",
		Title:       "Core works offline",
		Content:     "MCP is disabled",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	if created.Message.ID == "" {
		t.Fatalf("expected created message ID")
	}
	select {
	case uri := <-gotUpdate:
		if uri != domain.ResourceURIInbox {
			t.Fatalf("unexpected URI %q", uri)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for core EventBus notification")
	}
}

func TestLoopbackOnlyBindingAndIPv6Support(t *testing.T) {
	h := newTestHarness(t)

	rejectedHosts := []string{
		"0.0.0.0",
		"::",
		"[::]",
		"127.0.0.2",
		"192.168.1.5",
		"10.0.0.1",
		"example.com",
		"localhost.evil.com",
		" 127.0.0.1",
		"127.0.0.1 ",
	}
	for _, host := range rejectedHosts {
		if _, err := h.ctrl.Enable(context.Background(), EnableOptions{Host: host}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("Enable(host=%q) expected invalid_argument, got %v", host, err)
		}
	}
	if _, err := h.ctrl.Enable(context.Background(), EnableOptions{Port: -1}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for negative port, got %v", err)
	}
	if _, err := h.ctrl.Enable(context.Background(), EnableOptions{Port: 70000}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for port > 65535, got %v", err)
	}
	if _, err := h.ctrl.Enable(context.Background(), EnableOptions{Path: "mcp"}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for relative path, got %v", err)
	}

	// Default host binds 127.0.0.1.
	st4, err := h.ctrl.Enable(context.Background(), EnableOptions{})
	if err != nil {
		t.Fatalf("Enable default: %v", err)
	}
	if !st4.Enabled || st4.Host != "127.0.0.1" || st4.Port <= 0 || !strings.HasPrefix(st4.Endpoint, "http://127.0.0.1:") {
		t.Fatalf("unexpected default status: %+v", st4)
	}
	if err := h.ctrl.Disable(context.Background()); err != nil {
		t.Fatalf("Disable: %v", err)
	}

	// Explicit localhost host.
	stLocal, err := h.ctrl.Enable(context.Background(), EnableOptions{Host: "localhost"})
	if err != nil {
		t.Fatalf("Enable localhost: %v", err)
	}
	if !stLocal.Enabled || stLocal.Host != "localhost" || !strings.HasPrefix(stLocal.Endpoint, "http://localhost:") {
		t.Fatalf("unexpected localhost status: %+v", stLocal)
	}
	if err := h.ctrl.Disable(context.Background()); err != nil {
		t.Fatalf("Disable localhost: %v", err)
	}

	// Explicit IPv6 loopback ::1.
	st6, err := h.ctrl.Enable(context.Background(), EnableOptions{Host: "::1"})
	if err != nil {
		t.Fatalf("Enable ::1: %v", err)
	}
	if !st6.Enabled || st6.Host != "::1" || !strings.HasPrefix(st6.Endpoint, "http://[::1]:") {
		t.Fatalf("unexpected IPv6 status: %+v", st6)
	}
	token, err := h.ctrl.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	// Exact IPv6 Host header succeeds; forged Host and IPv4 Host against IPv6 listener return 403.
	sid, status, _ := initializeRawSession(t, st6.Endpoint, fmt.Sprintf("[::1]:%d", st6.Port), token)
	if status != http.StatusOK || sid == "" {
		t.Fatalf("IPv6 initialize failed: status=%d sid=%q", status, sid)
	}
	_, badStatus, _ := initializeRawSession(t, st6.Endpoint, fmt.Sprintf("127.0.0.1:%d", st6.Port), token)
	if badStatus != http.StatusForbidden {
		t.Fatalf("expected 403 for IPv4 Host against ::1 listener, got %d", badStatus)
	}
	_, rebindStatus, _ := initializeRawSession(t, st6.Endpoint, fmt.Sprintf("evil.example:%d", st6.Port), token)
	if rebindStatus != http.StatusForbidden {
		t.Fatalf("expected 403 for forged Host on IPv6 listener, got %d", rebindStatus)
	}
}

func TestHostOriginAndBearerAuthMatrix(t *testing.T) {
	h := newTestHarness(t)
	st, err := h.ctrl.Enable(context.Background(), EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}

	token, err := h.ctrl.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	// Verify >= 256-bit cryptographic entropy.
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("token must be raw base64url: %v", err)
	}
	if len(decoded) < 32 {
		t.Fatalf("expected >= 32 random bytes (256 bits), got %d", len(decoded))
	}

	send := func(host string, origins []string, authHeaders []string) (int, string) {
		initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"matrix","version":"1.0"}}}`
		req, err := http.NewRequest(http.MethodPost, st.Endpoint, strings.NewReader(initBody))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if host != "" {
			req.Host = host
		}
		for _, o := range origins {
			req.Header.Add("Origin", o)
		}
		for _, a := range authHeaders {
			req.Header.Add("Authorization", a)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")

		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	validHost := fmt.Sprintf("127.0.0.1:%d", st.Port)
	validAuth := []string{"Bearer " + token}

	// Host matrix.
	hostCases := []struct {
		name string
		host string
		want int
	}{
		{"exact_ipv4", validHost, http.StatusOK},
		{"exact_localhost", fmt.Sprintf("localhost:%d", st.Port), http.StatusOK},
		{"uppercase_localhost", fmt.Sprintf("LOCALHOST:%d", st.Port), http.StatusOK},
		{"wrong_port", fmt.Sprintf("127.0.0.1:%d", st.Port+1), http.StatusForbidden},
		{"missing_port_ipv4", "127.0.0.1", http.StatusForbidden},
		{"missing_port_localhost", "localhost", http.StatusForbidden},
		{"dns_rebinding_domain", fmt.Sprintf("evil.example:%d", st.Port), http.StatusForbidden},
		{"dns_rebinding_suffix", fmt.Sprintf("127.0.0.1.evil.example:%d", st.Port), http.StatusForbidden},
		{"dns_rebinding_sub_localhost", fmt.Sprintf("attacker.localhost:%d", st.Port), http.StatusForbidden},
		{"trailing_dot_localhost", fmt.Sprintf("localhost.:%d", st.Port), http.StatusForbidden},
		{"other_loopback_ip", fmt.Sprintf("127.0.0.2:%d", st.Port), http.StatusForbidden},
		{"ipv6_on_ipv4_listener", fmt.Sprintf("[::1]:%d", st.Port), http.StatusForbidden},
	}
	for _, tc := range hostCases {
		code, body := send(tc.host, nil, validAuth)
		if code != tc.want {
			t.Errorf("host %s (%q): got HTTP %d, want %d (body=%s)", tc.name, tc.host, code, tc.want, body)
		}
	}

	// Origin matrix.
	originCases := []struct {
		name    string
		origins []string
		want    int
	}{
		{"missing_origin", nil, http.StatusOK},
		{"http_ipv4", []string{"http://127.0.0.1"}, http.StatusOK},
		{"http_ipv4_port", []string{"http://127.0.0.1:5173"}, http.StatusOK},
		{"https_ipv4_port", []string{"https://127.0.0.1:8443"}, http.StatusOK},
		{"http_localhost", []string{"http://localhost"}, http.StatusOK},
		{"https_localhost_port", []string{"https://LOCALHOST:3000"}, http.StatusOK},
		{"http_ipv6", []string{"http://[::1]"}, http.StatusOK},
		{"https_ipv6_port", []string{"https://[::1]:8080"}, http.StatusOK},
		{"null_origin", []string{"null"}, http.StatusForbidden},
		{"NULL_origin", []string{"NULL"}, http.StatusForbidden},
		{"empty_origin", []string{""}, http.StatusForbidden},
		{"remote_https", []string{"https://evil.example"}, http.StatusForbidden},
		{"localhost_prefix_domain", []string{"http://localhost.evil.example"}, http.StatusForbidden},
		{"subdomain_localhost", []string{"http://evil.localhost:3000"}, http.StatusForbidden},
		{"other_loopback_origin", []string{"http://127.0.0.2:3000"}, http.StatusForbidden},
		{"file_scheme", []string{"file://localhost"}, http.StatusForbidden},
		{"ws_scheme", []string{"ws://127.0.0.1:3000"}, http.StatusForbidden},
		{"origin_with_path", []string{"http://127.0.0.1:3000/mcp"}, http.StatusForbidden},
		{"origin_with_query", []string{"http://127.0.0.1:3000?a=1"}, http.StatusForbidden},
		{"origin_with_userinfo", []string{"http://user@127.0.0.1:3000"}, http.StatusForbidden},
		{"origin_invalid_port", []string{"http://127.0.0.1:99999"}, http.StatusForbidden},
		{"origin_empty_port", []string{"http://127.0.0.1:"}, http.StatusForbidden},
		{"multiple_origins", []string{"http://127.0.0.1", "http://localhost"}, http.StatusForbidden},
	}
	for _, tc := range originCases {
		code, body := send(validHost, tc.origins, validAuth)
		if code != tc.want {
			t.Errorf("origin %s (%v): got HTTP %d, want %d (body=%s)", tc.name, tc.origins, code, tc.want, body)
		}
	}

	// Auth matrix (all unauthorized must return 401 and never leak token).
	authCases := []struct {
		name string
		auth []string
	}{
		{"missing", nil},
		{"empty", []string{""}},
		{"basic_scheme", []string{"Basic dXNlcjpwYXNz"}},
		{"bearer_without_token", []string{"Bearer"}},
		{"bearer_space_only", []string{"Bearer "}},
		{"bearer_extra_space", []string{"Bearer  " + token}},
		{"wrong_token", []string{"Bearer wrong-token-value-1234567890"}},
		{"prefix_token", []string{"Bearer " + token[:len(token)-1]}},
		{"duplicate_auth_headers", []string{"Bearer " + token, "Bearer " + token}},
	}
	for _, tc := range authCases {
		code, body := send(validHost, nil, tc.auth)
		if code != http.StatusUnauthorized {
			t.Errorf("auth %s: got HTTP %d, want 401 (body=%s)", tc.name, code, body)
		}
		if strings.Contains(body, token) {
			t.Fatalf("response body leaked plaintext token!")
		}
	}

	// Verify logs never contain the plaintext bearer token.
	if strings.Contains(h.logBuf.String(), token) {
		t.Fatalf("server logs leaked plaintext bearer token!")
	}
}

func TestTokenRotationAndDisableImmediatelyTerminateSSEAndRevokeSessions(t *testing.T) {
	h := newTestHarness(t)
	st, err := h.ctrl.Enable(context.Background(), EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token1, err := h.ctrl.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}

	// 1. Initialize session S1, open standalone GET SSE stream, and subscribe to inbox + events.
	sid1, code, body := initializeRawSession(t, st.Endpoint, "", token1)
	if code != http.StatusOK || sid1 == "" {
		t.Fatalf("initialize failed: code=%d sid=%q body=%s", code, sid1, string(body))
	}
	code, _ = postRawJSONRPC(t, st.Endpoint, token1, sid1, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("notifications/initialized failed: code=%d", code)
	}

	sseReq, err := http.NewRequest(http.MethodGet, st.Endpoint, nil)
	if err != nil {
		t.Fatalf("NewRequest GET: %v", err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+token1)
	sseReq.Header.Set("Mcp-Session-Id", sid1)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("MCP-Protocol-Version", "2025-03-26")

	sseClient := &http.Client{}
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		t.Fatalf("open SSE GET: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on SSE GET, got %d", sseResp.StatusCode)
	}
	sseReader := bufio.NewReader(sseResp.Body)
	// Read initial SSE priming comment line (": ok\n") to confirm stream is live.
	if _, err := sseReader.ReadString('\n'); err != nil {
		t.Fatalf("read initial SSE line: %v", err)
	}

	code, body = postRawJSONRPC(t, st.Endpoint, token1, sid1, `{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"postperch://inbox"}}`)
	if code != http.StatusOK {
		t.Fatalf("subscribe inbox failed: code=%d body=%s", code, string(body))
	}
	if got := h.ctrl.ActiveSubscriptions(); got != 1 {
		t.Fatalf("expected 1 active subscription, got %d", got)
	}
	if got := h.bus.SubscriptionCount(); got != 1 {
		t.Fatalf("expected 1 EventBus subscription, got %d", got)
	}

	// Start reading SSE stream until EOF in background goroutine.
	sseClosed := make(chan error, 1)
	go func() {
		_, readErr := io.Copy(io.Discard, sseReader)
		_ = sseResp.Body.Close()
		sseClosed <- readErr
	}()

	// 2. Rotate token: active SSE must terminate immediately, subscriptions drop to 0,
	// old token AND old Mcp-Session-Id (even with NEW token!) must return HTTP 401.
	token2, err := h.ctrl.RotateToken(context.Background())
	if err != nil {
		t.Fatalf("RotateToken: %v", err)
	}
	if token2 == "" || token2 == token1 {
		t.Fatalf("expected fresh distinct rotated token")
	}
	stored, err := h.ctrl.Token()
	if err != nil || stored != token2 {
		t.Fatalf("expected rotated token persisted in secrets")
	}

	select {
	case <-sseClosed:
	case <-time.After(2 * time.Second):
		t.Fatalf("in-flight SSE stream was NOT immediately terminated on RotateToken")
	}

	if got := h.ctrl.ActiveSubscriptions(); got != 0 {
		t.Fatalf("expected 0 active subscriptions after RotateToken, got %d", got)
	}
	if got := h.bus.SubscriptionCount(); got != 0 {
		t.Fatalf("expected 0 EventBus subscriptions after RotateToken, got %d", got)
	}

	// Old token rejected with 401.
	oldTokCode, _ := postRawJSONRPC(t, st.Endpoint, token1, sid1, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if oldTokCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for old token, got %d", oldTokCode)
	}
	// NEW token + OLD Mcp-Session-Id rejected with 401 (F12).
	reusedSidCode, _ := postRawJSONRPC(t, st.Endpoint, token2, sid1, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	if reusedSidCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for new token reusing revoked Mcp-Session-Id, got %d", reusedSidCode)
	}
	// GET SSE with NEW token + OLD Mcp-Session-Id also rejected with 401.
	reusedGetReq, _ := http.NewRequest(http.MethodGet, st.Endpoint, nil)
	reusedGetReq.Header.Set("Authorization", "Bearer "+token2)
	reusedGetReq.Header.Set("Mcp-Session-Id", sid1)
	reusedGetReq.Header.Set("Accept", "text/event-stream")
	reusedGetResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(reusedGetReq)
	if err != nil {
		t.Fatalf("GET with revoked session failed: %v", err)
	}
	_ = reusedGetResp.Body.Close()
	if reusedGetResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on GET with revoked Mcp-Session-Id, got %d", reusedGetResp.StatusCode)
	}

	// 3. New session S2 with token2 works, open SSE, then Disable() immediately terminates SSE & closes TCP port.
	sid2, code, _ := initializeRawSession(t, st.Endpoint, "", token2)
	if code != http.StatusOK || sid2 == "" || sid2 == sid1 {
		t.Fatalf("initialize with rotated token failed: code=%d sid=%q", code, sid2)
	}
	_, _ = postRawJSONRPC(t, st.Endpoint, token2, sid2, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	_, _ = postRawJSONRPC(t, st.Endpoint, token2, sid2, `{"jsonrpc":"2.0","id":5,"method":"resources/subscribe","params":{"uri":"postperch://events"}}`)

	sseReq2, _ := http.NewRequest(http.MethodGet, st.Endpoint, nil)
	sseReq2.Header.Set("Authorization", "Bearer "+token2)
	sseReq2.Header.Set("Mcp-Session-Id", sid2)
	sseReq2.Header.Set("Accept", "text/event-stream")
	sseResp2, err := sseClient.Do(sseReq2)
	if err != nil {
		t.Fatalf("open SSE2: %v", err)
	}
	sseReader2 := bufio.NewReader(sseResp2.Body)
	if _, err := sseReader2.ReadString('\n'); err != nil {
		t.Fatalf("read initial SSE2 line: %v", err)
	}
	sse2Closed := make(chan error, 1)
	go func() {
		_, readErr := io.Copy(io.Discard, sseReader2)
		_ = sseResp2.Body.Close()
		sse2Closed <- readErr
	}()

	boundAddr := fmt.Sprintf("127.0.0.1:%d", st.Port)
	if err := h.ctrl.Disable(context.Background()); err != nil {
		t.Fatalf("Disable: %v", err)
	}

	select {
	case <-sse2Closed:
	case <-time.After(2 * time.Second):
		t.Fatalf("in-flight SSE stream was NOT immediately terminated on Disable")
	}
	if h.ctrl.ActiveSubscriptions() != 0 || h.bus.SubscriptionCount() != 0 {
		t.Fatalf("expected 0 subscriptions after Disable")
	}

	// Confirm TCP port is no longer listening.
	if conn, dialErr := net.DialTimeout("tcp", boundAddr, 200*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatalf("expected TCP listener closed after Disable, but %s accepted connection", boundAddr)
	}

	// Re-enable: old session S2 from before Disable must STILL return 401!
	stReenabled, err := h.ctrl.Enable(context.Background(), EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("re-Enable: %v", err)
	}
	reusedAfterDisableCode, _ := postRawJSONRPC(t, stReenabled.Endpoint, token2, sid2, `{"jsonrpc":"2.0","id":6,"method":"tools/list"}`)
	if reusedAfterDisableCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 reusing pre-Disable Mcp-Session-Id after re-Enable, got %d", reusedAfterDisableCode)
	}

	// Neither token1 nor token2 may appear in logs.
	logs := h.logBuf.String()
	if strings.Contains(logs, token1) || strings.Contains(logs, token2) {
		t.Fatalf("server logs leaked plaintext token")
	}
}

func TestStrictToolWhitelistSchemasAndArguments(t *testing.T) {
	h := newTestHarness(t)
	st, err := h.ctrl.Enable(context.Background(), EnableOptions{})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, _ := h.ctrl.Token()

	session, cleanup := connectGoMCPClient(t, st.Endpoint, token, nil)
	defer cleanup()

	ctx := context.Background()

	// 1. Exact 4 whitelisted tools.
	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var toolNames []string
	var triageTool *mcp.Tool
	for _, tool := range listRes.Tools {
		toolNames = append(toolNames, tool.Name)
		if tool.Name == ToolMessageTriage {
			triageTool = tool
		}
	}
	slices.Sort(toolNames)
	wantTools := []string{"event_list", "message_get", "message_list", "message_triage"}
	if !slices.Equal(toolNames, wantTools) {
		t.Fatalf("ListTools = %v, want exact whitelist %v", toolNames, wantTools)
	}

	// Verify message_triage schema excludes override_human and restricts actor to "agent".
	schemaBytes, err := json.Marshal(triageTool.InputSchema)
	if err != nil {
		t.Fatalf("marshal triage schema: %v", err)
	}
	schemaText := string(schemaBytes)
	if strings.Contains(schemaText, "override_human") {
		t.Fatalf("message_triage schema must NOT contain override_human: %s", schemaText)
	}
	if strings.Contains(schemaText, `"human"`) {
		t.Fatalf("message_triage schema must NOT allow actor=human: %s", schemaText)
	}

	// 2. Every forbidden tool must fail with JSON-RPC error.
	forbiddenTools := []string{
		"message_create",
		"message_set_read",
		"delivery_create",
		"delivery_get",
		"delivery_list",
		"delivery_claim",
		"delivery_report",
	}
	for _, name := range forbiddenTools {
		if _, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      name,
			Arguments: map[string]any{},
		}); err == nil {
			t.Fatalf("forbidden tool %q must not be callable", name)
		}
	}

	// 3. Strict DisallowUnknownFields + trailing token + non-object rejection.
	var target messageGetArgs
	if err := decodeStrictJSONObject(json.RawMessage(`{"message_id":"m1"} {"extra":1}`), &target, false); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for trailing JSON object, got %v", err)
	}
	if err := decodeStrictJSONObject(json.RawMessage(`{"message_id":"m1"} garbage`), &target, false); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for trailing garbage token, got %v", err)
	}
	if err := decodeStrictJSONObject(json.RawMessage(`null`), &target, false); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for null arguments, got %v", err)
	}
	if err := decodeStrictJSONObject(json.RawMessage(`[]`), &target, true); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("expected invalid_argument for array arguments, got %v", err)
	}

	// Unknown fields rejected via live MCP calls on all 4 tools.
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{ToolMessageList, map[string]any{"unknown_field": true}},
		{ToolMessageGet, map[string]any{"message_id": "m1", "extra": 1}},
		{ToolMessageTriage, map[string]any{"message_id": "m1", "triage_status": "triaged", "expected_revision": 0, "override_human": true}},
		{ToolMessageTriage, map[string]any{"message_id": "m1", "triage_status": "triaged", "expected_revision": 0, "override_human": false}},
		{ToolEventList, map[string]any{"after_seq": 0, "bogus": "nope"}},
	} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      tc.tool,
			Arguments: tc.args,
		})
		if err != nil {
			t.Fatalf("CallTool(%s) transport error: %v", tc.tool, err)
		}
		domErr := parseToolError(t, res)
		if domErr.Code != domain.ErrCodeInvalidArgument {
			t.Fatalf("CallTool(%s, %v): got error code %q, want invalid_argument", tc.tool, tc.args, domErr.Code)
		}
	}
}

func TestWhitelistedToolsBehaviorTriageProtectionCASAndTriState(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	// Seed target + messages + delivery via internal store.
	if _, err := h.store.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "webhook-1",
		PluginInstanceID: "plug-1",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	m1, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "rss-a",
		ExternalID:  "ext-1",
		Kind:        "article",
		Title:       "First message",
		Content:     "Body 1",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate m1: %v", err)
	}
	m2, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "rss-b",
		ExternalID:  "ext-2",
		Kind:        "alert",
		Title:       "Human triaged message",
		Content:     "Body 2",
		ContentType: domain.ContentTypeMarkdown,
	})
	if err != nil {
		t.Fatalf("MessageCreate m2: %v", err)
	}
	if _, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m1.Message.ID,
		TargetID:  "webhook-1",
		RequestID: "req-1",
	}); err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	// Human triages m2.
	if _, err := h.store.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        m2.Message.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("human decision"),
	}); err != nil {
		t.Fatalf("human MessageTriage: %v", err)
	}

	st, err := h.ctrl.Enable(ctx, EnableOptions{})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, _ := h.ctrl.Token()
	session, cleanup := connectGoMCPClient(t, st.Endpoint, token, nil)
	defer cleanup()

	// 1. message_list with filter & keyset pagination.
	listRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolMessageList,
		Arguments: map[string]any{"limit": 1},
	})
	if err != nil {
		t.Fatalf("message_list: %v", err)
	}
	page1 := parseToolJSON[domain.MessageListOutput](t, listRes)
	if len(page1.Messages) != 1 || page1.NextCursor == nil {
		t.Fatalf("expected 1 message + next_cursor, got %+v", page1)
	}
	listRes2, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolMessageList,
		Arguments: map[string]any{"limit": 1, "cursor": *page1.NextCursor},
	})
	if err != nil {
		t.Fatalf("message_list page2: %v", err)
	}
	page2 := parseToolJSON[domain.MessageListOutput](t, listRes2)
	if len(page2.Messages) != 1 || page2.Messages[0].ID == page1.Messages[0].ID {
		t.Fatalf("expected distinct second page message, got %+v", page2)
	}

	// 2. message_get by primary key (F11) returns message + delivery summary.
	getRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolMessageGet,
		Arguments: map[string]any{"message_id": m1.Message.ID},
	})
	if err != nil {
		t.Fatalf("message_get: %v", err)
	}
	got := parseToolJSON[domain.MessageGetOutput](t, getRes)
	if got.Message.ID != m1.Message.ID || len(got.Deliveries) != 1 || got.Deliveries[0].TargetID != "webhook-1" {
		t.Fatalf("unexpected message_get output: %+v", got)
	}

	// message_get missing ID -> not_found.
	missingRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolMessageGet,
		Arguments: map[string]any{"message_id": "nonexistent-id"},
	})
	if err != nil {
		t.Fatalf("message_get missing: %v", err)
	}
	if domErr := parseToolError(t, missingRes); domErr.Code != domain.ErrCodeNotFound {
		t.Fatalf("expected not_found, got %q", domErr.Code)
	}

	// 3. message_triage: reject actor="human", actor=null, missing expected_revision.
	for _, badArgs := range []map[string]any{
		{"message_id": m1.Message.ID, "triage_status": "triaged", "expected_revision": 0, "actor": "human"},
		{"message_id": m1.Message.ID, "triage_status": "triaged", "expected_revision": 0, "actor": nil},
		{"message_id": m1.Message.ID, "triage_status": "triaged", "actor": "agent"},
	} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      ToolMessageTriage,
			Arguments: badArgs,
		})
		if err != nil {
			t.Fatalf("message_triage(%v): %v", badArgs, err)
		}
		if domErr := parseToolError(t, res); domErr.Code != domain.ErrCodeInvalidArgument {
			t.Fatalf("message_triage(%v): got %q, want invalid_argument", badArgs, domErr.Code)
		}
	}

	// 4. message_triage with actor omitted -> host hardcodes actor="agent", sets lossless labels & summary.
	triage1Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolMessageTriage,
		Arguments: map[string]any{
			"message_id":        m1.Message.ID,
			"triage_status":     "triaged",
			"expected_revision": 0,
			"summary":           "Agent summary",
			"labels":            []string{" a, b ", "line1\nline2"},
		},
	})
	if err != nil {
		t.Fatalf("message_triage 1: %v", err)
	}
	t1 := parseToolJSON[messageTriageOutput](t, triage1Res)
	if t1.Message.TriagedBy == nil || *t1.Message.TriagedBy != domain.TriageActorAgent {
		t.Fatalf("expected triaged_by=agent, got %+v", t1.Message.TriagedBy)
	}
	if t1.Message.TriageRevision != 1 || t1.Message.Summary == nil || *t1.Message.Summary != "Agent summary" {
		t.Fatalf("unexpected triage1 output: %+v", t1.Message)
	}
	if !slices.Equal(t1.Message.Labels, []string{" a, b ", "line1\nline2"}) {
		t.Fatalf("expected lossless labels preserved, got %#v", t1.Message.Labels)
	}

	// 5. Tri-state patch: omit summary (preserve) + null labels (clear).
	triage2Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolMessageTriage,
		Arguments: map[string]any{
			"message_id":        m1.Message.ID,
			"triage_status":     "dismissed",
			"actor":             "agent",
			"expected_revision": 1,
			"labels":            nil,
		},
	})
	if err != nil {
		t.Fatalf("message_triage 2: %v", err)
	}
	t2 := parseToolJSON[messageTriageOutput](t, triage2Res)
	if t2.Message.TriageRevision != 2 || t2.Message.Summary == nil || *t2.Message.Summary != "Agent summary" {
		t.Fatalf("expected summary preserved on omit, got %+v", t2.Message)
	}
	if len(t2.Message.Labels) != 0 {
		t.Fatalf("expected labels cleared on null, got %#v", t2.Message.Labels)
	}

	// 6. Tri-state patch: null summary (clear) + omit labels (preserve).
	triage3Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolMessageTriage,
		Arguments: map[string]any{
			"message_id":        m1.Message.ID,
			"triage_status":     "dismissed",
			"expected_revision": 2,
			"summary":           nil,
		},
	})
	if err != nil {
		t.Fatalf("message_triage 3: %v", err)
	}
	t3 := parseToolJSON[messageTriageOutput](t, triage3Res)
	if t3.Message.TriageRevision != 3 || t3.Message.Summary != nil {
		t.Fatalf("expected summary cleared on null, got %+v", t3.Message)
	}

	// 7. Stale expected_revision -> triage_conflict with current snapshot.
	conflictRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolMessageTriage,
		Arguments: map[string]any{
			"message_id":        m1.Message.ID,
			"triage_status":     "archived",
			"expected_revision": 1,
		},
	})
	if err != nil {
		t.Fatalf("message_triage conflict: %v", err)
	}
	conflictErr := parseToolError(t, conflictRes)
	if conflictErr.Code != domain.ErrCodeTriageConflict || conflictErr.Current == nil || conflictErr.Current.TriageRevision != 3 {
		t.Fatalf("expected triage_conflict with current revision 3, got %+v", conflictErr)
	}

	// 8. Human-triaged message protected (R6, even if expected_revision is stale).
	protectedRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolMessageTriage,
		Arguments: map[string]any{
			"message_id":        m2.Message.ID,
			"triage_status":     "dismissed",
			"expected_revision": 0,
		},
	})
	if err != nil {
		t.Fatalf("message_triage protected: %v", err)
	}
	protectedErr := parseToolError(t, protectedRes)
	if protectedErr.Code != domain.ErrCodeHumanTriageProtected || protectedErr.Current == nil || protectedErr.Current.TriageStatus != domain.TriageStatusArchived {
		t.Fatalf("expected human_triage_protected with current archived snapshot, got %+v", protectedErr)
	}

	// 9. event_list single snapshot returns events, latest_seq, next_after_seq, has_more.
	evRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolEventList,
		Arguments: map[string]any{"after_seq": 0, "limit": 2},
	})
	if err != nil {
		t.Fatalf("event_list: %v", err)
	}
	evOut := parseToolJSON[domain.EventListOutput](t, evRes)
	if len(evOut.Events) != 2 || !evOut.HasMore || evOut.NextAfterSeq != evOut.Events[1].Seq || evOut.LatestSeq < evOut.NextAfterSeq {
		t.Fatalf("unexpected event_list snapshot output: %+v", evOut)
	}
}

func TestResourcesWhitelistMonotonicWatermarksRoutingAndZeroLeaks(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	if _, err := h.store.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "target-alpha",
		PluginInstanceID: "plug-alpha",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}

	st, err := h.ctrl.Enable(ctx, EnableOptions{})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, _ := h.ctrl.Token()

	notifCh := make(chan string, 16)
	session, cleanup := connectGoMCPClient(t, st.Endpoint, token, func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
		notifCh <- req.Params.URI
	})
	defer cleanup()

	// 1. Exact 2 whitelisted resource URIs, zero templates.
	resList, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	var uris []string
	for _, r := range resList.Resources {
		uris = append(uris, r.URI)
	}
	slices.Sort(uris)
	wantURIs := []string{domain.ResourceURIEvents, domain.ResourceURIInbox}
	if !slices.Equal(uris, wantURIs) {
		t.Fatalf("ListResources = %v, want %v", uris, wantURIs)
	}
	tplList, err := session.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatalf("ListResourceTemplates: %v", err)
	}
	if len(tplList.ResourceTemplates) != 0 {
		t.Fatalf("expected 0 resource templates, got %+v", tplList.ResourceTemplates)
	}

	// Non-whitelisted URIs rejected for both read and subscribe.
	for _, forbiddenURI := range []string{
		domain.BuildTargetPendingURI("target-alpha"),
		"postperch://targets/any/pending",
		"postperch://unknown",
		"file:///etc/hosts",
	} {
		if _, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: forbiddenURI}); err == nil {
			t.Fatalf("ReadResource(%q) must fail", forbiddenURI)
		}
		if err := session.Subscribe(ctx, &mcp.SubscribeParams{URI: forbiddenURI}); err == nil {
			t.Fatalf("Subscribe(%q) must fail", forbiddenURI)
		}
	}

	readWatermark := func(uri string) int64 {
		t.Helper()
		res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatalf("ReadResource(%q): %v", uri, err)
		}
		if len(res.Contents) != 1 {
			t.Fatalf("expected 1 content item, got %d", len(res.Contents))
		}
		var payload resourceWatermarkPayload
		if err := json.Unmarshal([]byte(res.Contents[0].Text), &payload); err != nil {
			t.Fatalf("unmarshal watermark: %v", err)
		}
		if payload.URI != uri {
			t.Fatalf("watermark uri=%q, want %q", payload.URI, uri)
		}
		return payload.LatestSeq
	}

	// Initial watermarks are 0.
	if seq := readWatermark(domain.ResourceURIEvents); seq != 0 {
		t.Fatalf("initial events watermark = %d, want 0", seq)
	}
	if seq := readWatermark(domain.ResourceURIInbox); seq != 0 {
		t.Fatalf("initial inbox watermark = %d, want 0", seq)
	}

	// Subscribe to both whitelisted URIs.
	if err := session.Subscribe(ctx, &mcp.SubscribeParams{URI: domain.ResourceURIEvents}); err != nil {
		t.Fatalf("Subscribe events: %v", err)
	}
	if err := session.Subscribe(ctx, &mcp.SubscribeParams{URI: domain.ResourceURIInbox}); err != nil {
		t.Fatalf("Subscribe inbox: %v", err)
	}
	if h.ctrl.ActiveSubscriptions() != 2 || h.bus.SubscriptionCount() != 2 {
		t.Fatalf("expected 2 subscriptions, got ctrl=%d bus=%d", h.ctrl.ActiveSubscriptions(), h.bus.SubscriptionCount())
	}

	// Message write advances BOTH watermarks and emits notifications for BOTH URIs.
	created, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "rss-1",
		ExternalID:  "m-1",
		Kind:        "article",
		Title:       "Hello",
		Content:     "World",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case u := <-notifCh:
			seen[u] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for events+inbox notifications, got %v", seen)
		}
	}
	eventsSeq1 := readWatermark(domain.ResourceURIEvents)
	inboxSeq1 := readWatermark(domain.ResourceURIInbox)
	if eventsSeq1 != 1 || inboxSeq1 != 1 {
		t.Fatalf("expected watermarks (1, 1), got (%d, %d)", eventsSeq1, inboxSeq1)
	}

	// Non-message event (delivery.pending) advances ONLY postperch://events, NOT postperch://inbox!
	if _, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: created.Message.ID,
		TargetID:  "target-alpha",
		RequestID: "req-alpha-1",
	}); err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	select {
	case u := <-notifCh:
		if u != domain.ResourceURIEvents {
			t.Fatalf("expected postperch://events notification, got %q", u)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for postperch://events notification on delivery.pending")
	}
	// Ensure no spurious postperch://inbox notification arrives.
	select {
	case extra := <-notifCh:
		t.Fatalf("unexpected notification %q on delivery.pending event", extra)
	case <-time.After(120 * time.Millisecond):
	}

	eventsSeq2 := readWatermark(domain.ResourceURIEvents)
	inboxSeq2 := readWatermark(domain.ResourceURIInbox)
	if eventsSeq2 != 2 || inboxSeq2 != 1 {
		t.Fatalf("expected watermarks (2, 1) after delivery.pending, got (%d, %d)", eventsSeq2, inboxSeq2)
	}

	// Monotonicity check: even if the highest-seq row is deleted from events,
	// resource_watermarks does NOT regress!
	rawDB, err := sql.Open("sqlite", h.dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, "DELETE FROM events WHERE seq = ?", eventsSeq2); err != nil {
		_ = rawDB.Close()
		t.Fatalf("delete max event row: %v", err)
	}
	_ = rawDB.Close()

	if seqAfterDelete := readWatermark(domain.ResourceURIEvents); seqAfterDelete != eventsSeq2 {
		t.Fatalf("events watermark regressed after row deletion: got %d, want %d", seqAfterDelete, eventsSeq2)
	}

	// Explicit unsubscribe cleans up EventBus handles immediately.
	if err := session.Unsubscribe(ctx, &mcp.UnsubscribeParams{URI: domain.ResourceURIEvents}); err != nil {
		t.Fatalf("Unsubscribe events: %v", err)
	}
	if err := session.Unsubscribe(ctx, &mcp.UnsubscribeParams{URI: domain.ResourceURIInbox}); err != nil {
		t.Fatalf("Unsubscribe inbox: %v", err)
	}
	if h.ctrl.ActiveSubscriptions() != 0 || h.bus.SubscriptionCount() != 0 {
		t.Fatalf("expected 0 subscriptions after unsubscribe, got ctrl=%d bus=%d", h.ctrl.ActiveSubscriptions(), h.bus.SubscriptionCount())
	}
}

func TestAbnormalClientDisconnectAndDeleteZeroSubscriptionLeak(t *testing.T) {
	h := newTestHarness(t)
	st, err := h.ctrl.Enable(context.Background(), EnableOptions{})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, _ := h.ctrl.Token()

	// Case 1: Abnormal client disconnect (drop GET SSE TCP connection without DELETE or unsubscribe).
	sid1, code, _ := initializeRawSession(t, st.Endpoint, "", token)
	if code != http.StatusOK || sid1 == "" {
		t.Fatalf("initialize sid1 failed: %d", code)
	}
	_, _ = postRawJSONRPC(t, st.Endpoint, token, sid1, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	sseCtx, cancelSSE := context.WithCancel(context.Background())
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, st.Endpoint, nil)
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseReq.Header.Set("Mcp-Session-Id", sid1)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("MCP-Protocol-Version", "2025-03-26")

	tr := &http.Transport{}
	sseResp, err := (&http.Client{Transport: tr}).Do(sseReq)
	if err != nil || sseResp.StatusCode != http.StatusOK {
		t.Fatalf("open SSE for sid1 failed: resp=%v err=%v", sseResp, err)
	}
	// Confirm SSE stream is established.
	if _, err := bufio.NewReader(sseResp.Body).ReadString('\n'); err != nil {
		t.Fatalf("read priming comment: %v", err)
	}

	// Subscribe to both resources on sid1.
	code, _ = postRawJSONRPC(t, st.Endpoint, token, sid1, `{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"postperch://events"}}`)
	if code != http.StatusOK {
		t.Fatalf("subscribe events failed: %d", code)
	}
	code, _ = postRawJSONRPC(t, st.Endpoint, token, sid1, `{"jsonrpc":"2.0","id":3,"method":"resources/subscribe","params":{"uri":"postperch://inbox"}}`)
	if code != http.StatusOK {
		t.Fatalf("subscribe inbox failed: %d", code)
	}
	if h.ctrl.ActiveSubscriptions() != 2 || h.bus.SubscriptionCount() != 2 {
		t.Fatalf("expected 2 subscriptions before disconnect, got ctrl=%d bus=%d", h.ctrl.ActiveSubscriptions(), h.bus.SubscriptionCount())
	}

	// Abruptly sever the client SSE connection (no DELETE, no unsubscribe).
	cancelSSE()
	_ = sseResp.Body.Close()
	tr.CloseIdleConnections()

	waitUntil(t, 2*time.Second, "zero subscriptions after abnormal SSE disconnect", func() bool {
		return h.ctrl.ActiveSubscriptions() == 0 && h.bus.SubscriptionCount() == 0
	})

	// Case 2: Explicit session DELETE cleans up subscriptions synchronously.
	sid2, code, _ := initializeRawSession(t, st.Endpoint, "", token)
	if code != http.StatusOK || sid2 == "" {
		t.Fatalf("initialize sid2 failed: %d", code)
	}
	_, _ = postRawJSONRPC(t, st.Endpoint, token, sid2, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	code, _ = postRawJSONRPC(t, st.Endpoint, token, sid2, `{"jsonrpc":"2.0","id":4,"method":"resources/subscribe","params":{"uri":"postperch://inbox"}}`)
	if code != http.StatusOK {
		t.Fatalf("subscribe sid2 failed: %d", code)
	}
	if h.ctrl.ActiveSubscriptions() != 1 || h.bus.SubscriptionCount() != 1 {
		t.Fatalf("expected 1 subscription for sid2, got ctrl=%d bus=%d", h.ctrl.ActiveSubscriptions(), h.bus.SubscriptionCount())
	}

	delReq, _ := http.NewRequest(http.MethodDelete, st.Endpoint, nil)
	delReq.Header.Set("Authorization", "Bearer "+token)
	delReq.Header.Set("Mcp-Session-Id", sid2)
	delResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(delReq)
	if err != nil {
		t.Fatalf("DELETE session failed: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 on DELETE session, got %d", delResp.StatusCode)
	}
	if h.ctrl.ActiveSubscriptions() != 0 || h.bus.SubscriptionCount() != 0 {
		t.Fatalf("expected 0 subscriptions immediately after DELETE, got ctrl=%d bus=%d", h.ctrl.ActiveSubscriptions(), h.bus.SubscriptionCount())
	}
}
