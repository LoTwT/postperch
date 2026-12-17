package ui

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	mygoui "github.com/egoist/mygo/ui"
)

type memKeychain struct {
	mu   sync.RWMutex
	data map[string][]byte
}

func newMemKeychain() *memKeychain {
	return &memKeychain{data: make(map[string][]byte)}
}

func (m *memKeychain) Get(key string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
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

type fakePower struct {
	mu       sync.Mutex
	handlers []func()
}

func (p *fakePower) OnResume(fn func()) func() {
	p.mu.Lock()
	idx := len(p.handlers)
	p.handlers = append(p.handlers, fn)
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		if idx < len(p.handlers) {
			p.handlers[idx] = nil
		}
		p.mu.Unlock()
	}
}

func (p *fakePower) KeepRunning(string) func() { return func() {} }

func (p *fakePower) TriggerResume() {
	p.mu.Lock()
	hs := append([]func(){}, p.handlers...)
	p.mu.Unlock()
	for _, fn := range hs {
		if fn != nil {
			fn()
		}
	}
}

func TestCanaryVerticalSliceImportSyncNativeViewAndTargetDelivery(t *testing.T) {
	ctx := context.Background()

	// Local HTTP fixture for Canary Source (supports probe, ETag/304 conditional GET, and cursor pagination).
	var feedRequests atomic.Int32
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feedRequests.Add(1)
		if r.URL.Query().Get("probe") == "1" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if r.Header.Get("If-None-Match") == `"etag-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"etag-v1"`)
		_, _ = w.Write([]byte(`{
			"items": [
				{
					"external_id": "canary-001",
					"kind": "article",
					"title": "Canary Vertical Slice Item",
					"content": "Ingested via moejs canary-source.ts and atomic commitBatch",
					"content_type": "text/plain"
				}
			],
			"next_cursor": "cursor-v1",
			"next_delay_ms": 60000
		}`))
	}))
	defer feedSrv.Close()

	// Local mock Webhook for Canary Target.
	var tokenBytes [16]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		t.Fatalf("rand.Read token: %v", err)
	}
	webhookToken := "tok_" + hex.EncodeToString(tokenBytes[:])

	var hmacBytes [16]byte
	if _, err := rand.Read(hmacBytes[:]); err != nil {
		t.Fatalf("rand.Read hmac: %v", err)
	}
	hmacSecret := "hmac_" + hex.EncodeToString(hmacBytes[:])

	type webhookCapture struct {
		authHeader     string
		sigHeader      string
		deliveryHeader string
		body           []byte
	}
	captureCh := make(chan webhookCapture, 4)
	var getAuthHeader atomic.Value

	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getAuthHeader.Store(r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		rawBody, _ := io.ReadAll(r.Body)
		captureCh <- webhookCapture{
			authHeader:     r.Header.Get("Authorization"),
			sigHeader:      r.Header.Get("X-PostPerch-Signature-256"),
			deliveryHeader: r.Header.Get("X-PostPerch-Delivery-Id"),
			body:           rawBody,
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"received":true}`))
	}))
	defer webhookSrv.Close()

	power := &fakePower{}
	svc, err := application.NewAppService(ctx, application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "vertical-slice-test",
			Injected:       true,
		},
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: newMemKeychain()},
		Power:          power,
		Autostart:      stubAutostart{},
		LeaseTTL:       4 * time.Second,
		PluginSchedulerOptions: &scheduler.ManagerOptions{
			DefaultPollInterval: 1 * time.Hour,
			MinPollDelay:        15 * time.Millisecond,
			MaxPollDelay:        5 * time.Minute,
			ResumeJitterMax:     20 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Errorf("svc.Close: %v", err)
		}
	})

	// 1. Fresh app MUST start with zero installed plugins (§5.3) and empty native inbox view.
	installed, err := svc.ListPlugins(ctx, nil)
	if err != nil {
		t.Fatalf("ListPlugins: %v", err)
	}
	if len(installed) != 0 {
		t.Fatalf("production app must start with 0 installed plugins, got %d", len(installed))
	}

	tt := mygoui.NewTester(NewMainView(svc), 960, 640)
	if !tt.HasText("收件箱暂无消息") || !tt.HasText("已载入 0 条") {
		t.Fatalf("expected empty native inbox state, got texts: %v", tt.Texts())
	}

	// 2. Import external canary-source.ts via static PreviewPlugin -> InstallPlugin -> TestPluginConnection -> SyncPluginNow.
	canarySourcePath := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	srcPreview, err := svc.PreviewPlugin(canarySourcePath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(canary-source): %v", err)
	}
	if srcPreview.Manifest.ID != "postperch.canary-source" || srcPreview.Manifest.Role != plugins.RoleSource {
		t.Fatalf("unexpected source preview: %+v", srcPreview.Manifest)
	}

	srcInst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "canary-src-1",
		ArtifactPath:           canarySourcePath,
		ExpectedArtifactSHA256: srcPreview.ArtifactSHA256,
		ExpectedManifestHash:   srcPreview.ManifestHash,
		Config:                 map[string]any{"feed_url": feedSrv.URL + "/feed"},
	})
	if err != nil {
		t.Fatalf("InstallPlugin(canary-source): %v", err)
	}

	probeRes, err := svc.TestPluginConnection(ctx, srcInst.InstanceID)
	if err != nil {
		t.Fatalf("TestPluginConnection(canary-source): %v", err)
	}
	if probeMap, ok := probeRes.(map[string]any); !ok || probeMap["ok"] != true {
		t.Fatalf("expected testConnection ok=true, got %v", probeRes)
	}

	syncSummary, err := svc.SyncPluginNow(ctx, srcInst.InstanceID)
	if err != nil {
		t.Fatalf("SyncPluginNow: %v", err)
	}
	if syncSummary.Committed != 1 || syncSummary.Revision != 1 {
		t.Fatalf("unexpected sync summary: %+v", syncSummary)
	}

	// Verify ResourceEventBus refreshed the thin native MyGo view automatically.
	waitForInboxIdle(t, tt, nil)
	if !tt.HasText("Canary Vertical Slice Item") {
		t.Fatalf("expected Canary message title in native view, got texts: %v", tt.Texts())
	}
	if !tt.HasText("已载入 1 条") {
		t.Fatalf("expected updated count '已载入 1 条', got texts: %v", tt.Texts())
	}
	assertReactiveHygiene(t, tt)

	// Verify second sync hits ETag/304 conditional GET cleanly (0 duplicate messages).
	sync304, err := svc.SyncPluginNow(ctx, srcInst.InstanceID)
	if err != nil {
		t.Fatalf("SyncPluginNow(304): %v", err)
	}
	if sync304.Committed != 0 {
		t.Fatalf("expected 0 committed on 304 Not Modified, got %+v", sync304)
	}

	// 3. Import external canary-target.ts via static PreviewPlugin -> InstallPlugin -> TestPluginConnection.
	canaryTargetPath := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	tgtPreview, err := svc.PreviewPlugin(canaryTargetPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(canary-target): %v", err)
	}
	if tgtPreview.Manifest.ID != "postperch.canary-target" || tgtPreview.Manifest.Role != plugins.RoleTarget {
		t.Fatalf("unexpected target preview: %+v", tgtPreview.Manifest)
	}

	tgtInst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "canary-tgt-1",
		ArtifactPath:           canaryTargetPath,
		ExpectedArtifactSHA256: tgtPreview.ArtifactSHA256,
		ExpectedManifestHash:   tgtPreview.ManifestHash,
		Config:                 map[string]any{"webhook_url": webhookSrv.URL + "/hook"},
		Secrets:                map[string]string{"webhook_token": webhookToken, "hmac_secret": hmacSecret},
		TargetID:               "canary-webhook",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      3,
	})
	if err != nil {
		t.Fatalf("InstallPlugin(canary-target): %v", err)
	}

	// testConnection uses GET -> 5-tuple auth_binding (methods: ["POST"]) must NOT inject Authorization header!
	if _, err := svc.TestPluginConnection(ctx, tgtInst.InstanceID); err != nil {
		t.Fatalf("TestPluginConnection(canary-target): %v", err)
	}
	if got := getAuthHeader.Load(); got != "" {
		t.Fatalf("5-tuple auth binding must NOT inject Authorization on GET testConnection, got %q", got)
	}

	// Changing webhook_url without explicit ApproveDerivedHosts must be rejected.
	if _, err := svc.UpdatePluginConfig(ctx, scheduler.UpdatePluginConfigInput{
		InstanceID: tgtInst.InstanceID,
		Config:     map[string]any{"webhook_url": webhookSrv.URL + "/other-path"},
	}); !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("expected ErrApprovalRequired changing webhook_url path without approval, got %v", err)
	}

	// 4. Create outbound delivery for the ingested message and verify Target Runner delivers end-to-end.
	listOut, err := svc.ListMessages(ctx, domain.MessageListInput{})
	if err != nil || len(listOut.Messages) != 1 {
		t.Fatalf("ListMessages: len=%d err=%v", len(listOut.Messages), err)
	}
	msg := listOut.Messages[0]

	delOut, err := svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: msg.ID,
		TargetID:  "canary-webhook",
		RequestID: "req-vertical-slice-1",
	})
	if err != nil {
		t.Fatalf("CreateDelivery: %v", err)
	}

	// Wait for webhook capture with bounded timeout (F18).
	var cap webhookCapture
	select {
	case cap = <-captureCh:
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for Canary Target webhook request")
	}

	if cap.authHeader != "Bearer "+webhookToken {
		t.Fatalf("Authorization header = %q, want Bearer <token>", cap.authHeader)
	}
	if cap.deliveryHeader != delOut.Delivery.ID {
		t.Fatalf("X-PostPerch-Delivery-Id = %q, want %q", cap.deliveryHeader, delOut.Delivery.ID)
	}

	var parsed map[string]any
	if err := json.Unmarshal(cap.body, &parsed); err != nil {
		t.Fatalf("unmarshal webhook body: %v", err)
	}
	if parsed["delivery_id"] != delOut.Delivery.ID {
		t.Fatalf("F19: expected snake_case delivery_id=%q, got %v", delOut.Delivery.ID, parsed["delivery_id"])
	}
	if _, hasCamel := parsed["deliveryId"]; hasCamel {
		t.Fatalf("F19: payload must not include deliveryId")
	}

	mac := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac.Write(cap.body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if cap.sigHeader != wantSig {
		t.Fatalf("HMAC-SHA256 signature = %q, want %q", cap.sigHeader, wantSig)
	}

	// Wait for delivery status to reach delivered in SQLite.
	deadline := time.Now().Add(4 * time.Second)
	var finalDel domain.Delivery
	for time.Now().Before(deadline) {
		finalDel, err = svc.GetDelivery(ctx, delOut.Delivery.ID)
		if err != nil {
			t.Fatalf("GetDelivery: %v", err)
		}
		if finalDel.Status == domain.DeliveryStatusDelivered {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalDel.Status != domain.DeliveryStatusDelivered {
		t.Fatalf("expected delivery status=delivered, got %q (err=%s)", finalDel.Status, string(finalDel.ErrorJSON))
	}

	// 5. Verify Power.OnResume propagates to SourceScheduler via AppService.
	beforeResume := feedRequests.Load()
	power.TriggerResume()
	resumeDeadline := time.Now().Add(2 * time.Second)
	for feedRequests.Load() == beforeResume && time.Now().Before(resumeDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if feedRequests.Load() <= beforeResume {
		t.Fatalf("expected Power.OnResume via AppService to trigger jittered source sync")
	}
}
