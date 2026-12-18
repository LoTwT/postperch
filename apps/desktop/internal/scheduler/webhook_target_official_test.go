package scheduler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

type whRoundTripFunc func(*http.Request) (*http.Response, error)

func (f whRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeWHResp(req *http.Request, status int, body string, headers map[string]string) *http.Response {
	h := make(http.Header)
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

type capturedWHReq struct {
	Method  string
	URL     string
	Headers http.Header
	Body    []byte
}

func materializeOfficialWebhookTarget(t *testing.T, mgr *Manager) string {
	t.Helper()
	p, err := mgr.MaterializeOfficialPlugin("postperch.webhook-target")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin(postperch.webhook-target): %v", err)
	}
	return p
}

// failOnceSecretsStore delegates to memSecretsStore but can inject Keychain failure on demand.
type faultSecretsStore struct {
	base    *memSecretsStore
	mu      sync.Mutex
	failErr error
}

func (f *faultSecretsStore) Get(key string) ([]byte, error) {
	f.mu.Lock()
	err := f.failErr
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return f.base.Get(key)
}

func (f *faultSecretsStore) Set(key string, value []byte) error {
	return f.base.Set(key, value)
}

func (f *faultSecretsStore) Delete(key string) error {
	return f.base.Delete(key)
}

func (f *faultSecretsStore) Mode() secrets.Mode { return secrets.ModeKeychain }

func (f *faultSecretsStore) SetFailErr(err error) {
	f.mu.Lock()
	f.failErr = err
	f.mu.Unlock()
}

type dynSecretProvider struct {
	fn func(ctx context.Context, instanceID, secretRef string) (string, error)
}

func (d *dynSecretProvider) GetSecret(ctx context.Context, instanceID, secretRef string) (string, error) {
	return d.fn(ctx, instanceID, secretRef)
}

func newWebhookTestHarnessWithSecrets(
	t *testing.T,
	secStore secrets.SecretsStore,
	transport http.RoundTripper,
	customize func(*ManagerOptions),
) (*store.SQLiteStore, *Manager) {
	t.Helper()
	st, err := store.Open(context.Background(), store.Options{
		DBPath:   filepath.Join(t.TempDir(), "desktop.sqlite"),
		LeaseTTL: 4 * time.Second,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detachBus := bus.AttachStore(st)

	opts := ManagerOptions{
		Store:            st,
		EventBus:         bus,
		Secrets:          secStore,
		CatalogRootDir:   filepath.Join(t.TempDir(), "catalog"),
		OfficialCatalog:  official.OfficialCatalog(),
		LeaseTTL:         4 * time.Second,
		TargetRetryDelay: 15 * time.Millisecond,
		BaseTransport:    transport,
	}
	if customize != nil {
		customize(&opts)
	}
	mgr := NewManager(opts)
	if err := mgr.Start(context.Background()); err != nil {
		detachBus()
		_ = st.Close()
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mgr.Close(closeCtx)
		detachBus()
		bus.Wait()
		bus.Clear()
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st, mgr
}

func TestOfficialWebhookTargetEnvelopeAndAuthHMACMatrix(t *testing.T) {
	const (
		authSecret = "wh_bearer_tok_secret_a1b2c3d4"
		hmacSecret = "wh_hmac_signing_key_z9y8x7w6"
		webhookURL = "https://hooks.example.com/v1/postperch"
	)

	var (
		mu       sync.Mutex
		requests []capturedWHReq
	)
	transport := whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		requests = append(requests, capturedWHReq{
			Method:  req.Method,
			URL:     req.URL.String(),
			Headers: req.Header.Clone(),
			Body:    body,
		})
		mu.Unlock()
		return makeWHResp(req, http.StatusOK, `{"accepted":true}`, map[string]string{
			"Content-Type": "application/json",
		}), nil
	})

	faultSec := &faultSecretsStore{base: newMemSecretsStore()}
	st, mgr := newWebhookTestHarnessWithSecrets(t, faultSec, transport, nil)
	ctx := context.Background()

	occurred := "2026-12-17T08:00:00.000Z"
	origURL := "https://github.com/LoTwT/PostPerch/issues/42"
	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-wh-1",
		ExternalID:  "ext-wh-1",
		Kind:        "github.issue",
		Title:       "Webhook 双格式外发测试",
		Content:     "正文快照内容 🚀",
		ContentType: domain.ContentTypeMarkdown,
		OccurredAt:  &occurred,
		OriginalURL: &origURL,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}
	// Triage entity with summary and labels to verify live projection in envelope.
	sum := "人工分拣摘要"
	_, err = st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         msgOut.Message.EntityID,
		ExpectedRevision: 0,
		Actor:            domain.TriageActorHuman,
		TriageStatus:     domain.TriageStatusTriaged,
		Summary:          domain.Set(sum),
		Labels:           domain.Set([]string{"urgent", "desktop"}),
	})
	if err != nil {
		t.Fatalf("EntityTriage: %v", err)
	}

	artPath := materializeOfficialWebhookTarget(t, mgr)

	cases := []struct {
		name     string
		instID   string
		targetID string
		secrets  map[string]string
		wantAuth bool
		wantHMAC bool
	}{
		{"no_secrets", "wh-none", "tgt-none", nil, false, false},
		{"bearer_only", "wh-auth", "tgt-auth", map[string]string{"auth_secret": authSecret}, true, false},
		{"hmac_only", "wh-hmac", "tgt-hmac", map[string]string{"hmac_secret": hmacSecret}, false, true},
		{"both_secrets", "wh-both", "tgt-both", map[string]string{"auth_secret": authSecret, "hmac_secret": hmacSecret}, true, true},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			requests = nil
			mu.Unlock()

			mustPreviewAndInstall(t, mgr, InstallPluginInput{
				InstanceID:   tc.instID,
				ArtifactPath: artPath,
				Config: map[string]any{
					"webhook_url": webhookURL,
					"format":      "envelope",
					"custom_headers": []string{
						"X-Route: first",
						"x-route: deduped-final",
						"X-App: postperch",
					},
				},
				Secrets:           tc.secrets,
				TargetID:          tc.targetID,
				TargetIdempotency: domain.TargetIdempotencyDeliveryID,
				TargetMaxAttempts: 3,
			})

			delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
				MessageID: msgOut.Message.ID,
				TargetID:  tc.targetID,
				RequestID: fmt.Sprintf("req-env-%d", i),
			})
			if err != nil {
				t.Fatalf("DeliveryCreate: %v", err)
			}
			done := waitForDeliveryStatus(t, st, delOut.Delivery.ID, domain.DeliveryStatusDelivered)

			mu.Lock()
			reqs := append([]capturedWHReq(nil), requests...)
			mu.Unlock()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 POST request, got %d", len(reqs))
			}
			req := reqs[0]
			if req.Method != http.MethodPost || req.URL != webhookURL {
				t.Fatalf("unexpected method/url: %s %s", req.Method, req.URL)
			}
			if ct := req.Headers.Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Fatalf("Content-Type = %q, want application/json; charset=utf-8", ct)
			}
			if gotID := req.Headers.Get("X-PostPerch-Delivery-Id"); gotID != delOut.Delivery.ID {
				t.Fatalf("X-PostPerch-Delivery-Id = %q, want %q", gotID, delOut.Delivery.ID)
			}
			// Verify case-insensitive deduplication of custom_headers.
			if gotRoute := req.Headers.Values("X-Route"); len(gotRoute) != 1 || gotRoute[0] != "deduped-final" {
				t.Fatalf("X-Route values = %v, want [deduped-final]", gotRoute)
			}
			if gotApp := req.Headers.Get("X-App"); gotApp != "postperch" {
				t.Fatalf("X-App = %q, want postperch", gotApp)
			}

			gotAuth := req.Headers.Get("Authorization")
			if tc.wantAuth {
				if gotAuth != "Bearer "+authSecret {
					t.Fatalf("Authorization = %q, want Bearer <secret>", gotAuth)
				}
			} else if gotAuth != "" {
				t.Fatalf("unexpected Authorization header when auth_secret unconfigured: %q", gotAuth)
			}

			gotSig := req.Headers.Get("X-PostPerch-Signature-256")
			if tc.wantHMAC {
				mac := hmac.New(sha256.New, []byte(hmacSecret))
				_, _ = mac.Write(req.Body)
				wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
				if gotSig != wantSig {
					t.Fatalf("X-PostPerch-Signature-256 = %q, want %q", gotSig, wantSig)
				}
			} else if gotSig != "" {
				t.Fatalf("unexpected X-PostPerch-Signature-256 when hmac_secret unconfigured: %q", gotSig)
			}

			// Verify exact postperch.delivery.v1 envelope JSON contract.
			var env map[string]any
			if err := json.Unmarshal(req.Body, &env); err != nil {
				t.Fatalf("unmarshal envelope JSON: %v", err)
			}
			if env["schema"] != "postperch.delivery.v1" {
				t.Fatalf("schema = %v, want postperch.delivery.v1", env["schema"])
			}
			delMap := env["delivery"].(map[string]any)
			if delMap["id"] != delOut.Delivery.ID || delMap["message_id"] != msgOut.Message.ID ||
				delMap["target_id"] != tc.targetID || delMap["request_id"] != fmt.Sprintf("req-env-%d", i) {
				t.Fatalf("unexpected delivery envelope fields: %#v", delMap)
			}
			msgMap := env["message"].(map[string]any)
			if msgMap["id"] != msgOut.Message.ID || msgMap["title"] != "Webhook 双格式外发测试" ||
				msgMap["content"] != "正文快照内容 🚀" || msgMap["occurred_at"] != occurred ||
				msgMap["original_url"] != origURL || msgMap["summary"] != sum {
				t.Fatalf("unexpected message envelope fields: %#v", msgMap)
			}
			labels, ok := msgMap["labels"].([]any)
			if !ok || len(labels) != 2 {
				t.Fatalf("expected 2 labels in envelope message, got %#v", msgMap["labels"])
			}
			if done.Status != domain.DeliveryStatusDelivered || len(done.ReceiptJSON) == 0 {
				t.Fatalf("expected delivered with receipt, got %+v", done)
			}
		})
	}

	// Keychain locked / backend fault MUST block sending (0 outbound HTTP hits, never degrade to unsigned send!).
	t.Run("keychain_fault_blocks_sending", func(t *testing.T) {
		mu.Lock()
		requests = nil
		mu.Unlock()

		// 1. Keychain fault triggered mid-deliver right when webhook-target calls host.crypto.hasHmacSecret("hmac_secret"):
		//    Sandbox is constructed with working provider, then provider fails on GetSecret during deliver().
		item, ok := official.OfficialCatalog().Get("postperch.webhook-target")
		if !ok {
			t.Fatalf("missing official webhook-target")
		}
		var failNow atomic.Bool
		var directHits atomic.Int32
		dynSec := plugins.SecretProvider(nil)
		dynSec = &dynSecretProvider{
			fn: func(_ context.Context, _, ref string) (string, error) {
				if failNow.Load() {
					return "", fmt.Errorf("keychain locked: raw=%s", hmacSecret)
				}
				if ref == "hmac_secret" {
					return hmacSecret, nil
				}
				return "", secrets.ErrSecretNotFound
			},
		}
		cfg := map[string]any{"webhook_url": webhookURL, "format": "envelope"}
		approval, err := plugins.NewApprovalRecord(&item.Manifest, item.SourceBytes, cfg, time.Now().UTC())
		if err != nil {
			t.Fatalf("NewApprovalRecord: %v", err)
		}
		sb, err := plugins.NewSandbox(plugins.SandboxOptions{
			InstanceID:     "wh-keychain-direct",
			Manifest:       &item.Manifest,
			Source:         item.SourceBytes,
			Approval:       approval,
			Config:         cfg,
			SecretProvider: dynSec,
			BaseTransport: whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				directHits.Add(1)
				return makeWHResp(req, http.StatusOK, `{"ok":true}`, nil), nil
			}),
		})
		if err != nil {
			t.Fatalf("NewSandbox: %v", err)
		}
		defer sb.Close()

		failNow.Store(true)
		_, callErr := sb.Call(ctx, "deliver",
			map[string]any{
				"delivery_id":        "dlv-kc-1",
				"message_id":         msgOut.Message.ID,
				"target_id":          "tgt-both",
				"target_instance_id": "wh-keychain-direct",
				"config_revision":    1,
				"target_idempotency": "delivery_id",
				"request_id":         "req-kc-1",
				"attempt_count":      1,
				"max_attempts":       3,
				"created_at":         "2026-12-17T08:00:00.000Z",
			},
			map[string]any{
				"id":           msgOut.Message.ID,
				"source_id":    msgOut.Message.SourceID,
				"external_id":  msgOut.Message.ExternalID,
				"kind":         msgOut.Message.Kind,
				"title":        msgOut.Message.Title,
				"content":      msgOut.Message.Content,
				"content_type": string(msgOut.Message.ContentType),
				"received_at":  msgOut.Message.ReceivedAt,
			},
		)
		if callErr == nil {
			t.Fatalf("expected deliver() to throw on Keychain failure, got nil")
		}
		if directHits.Load() != 0 {
			t.Fatalf("Keychain failure MUST block outbound HTTP sending, got %d hits", directHits.Load())
		}
		if strings.Contains(callErr.Error(), hmacSecret) || strings.Contains(callErr.Error(), authSecret) {
			t.Fatalf("Keychain failure error leaked secret: %v", callErr)
		}

		// 2. Also verify TargetRunner fails closed when Keychain is locked pre-claim (0 outbound HTTP hits).
		faultSec.SetFailErr(fmt.Errorf("keychain locked: raw=%s", hmacSecret))
		defer faultSec.SetFailErr(nil)
		if _, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-both",
			RequestID: "req-keychain-fault-runner",
		}); err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		mu.Lock()
		hits := len(requests)
		mu.Unlock()
		if hits != 0 {
			t.Fatalf("TargetRunner with locked Keychain MUST send 0 HTTP requests, got %d", hits)
		}
	})
}

func TestOfficialWebhookTargetNtfyFormatRFC2047TruncationAndHMAC(t *testing.T) {
	const (
		hmacSecret = "ntfy_hmac_secret_55667788"
		ntfyURL    = "https://ntfy.example.com/postperch-alerts"
	)

	var (
		mu       sync.Mutex
		requests []capturedWHReq
	)
	transport := whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		requests = append(requests, capturedWHReq{
			Method:  req.Method,
			URL:     req.URL.String(),
			Headers: req.Header.Clone(),
			Body:    body,
		})
		mu.Unlock()
		return makeWHResp(req, http.StatusOK, `{"id":"ntfy_ok"}`, nil), nil
	})

	st, mgr := newWebhookTestHarnessWithSecrets(t, newMemSecretsStore(), transport, nil)
	ctx := context.Background()
	artPath := materializeOfficialWebhookTarget(t, mgr)

	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:   "wh-ntfy-high",
		ArtifactPath: artPath,
		Config: map[string]any{
			"webhook_url":   ntfyURL,
			"format":        "ntfy",
			"ntfy_priority": "urgent",
		},
		Secrets:           map[string]string{"hmac_secret": hmacSecret},
		TargetID:          "tgt-ntfy-high",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 2,
	})

	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:   "wh-ntfy-default",
		ArtifactPath: artPath,
		Config: map[string]any{
			"webhook_url":   ntfyURL,
			"format":        "ntfy",
			"ntfy_priority": "default",
		},
		TargetID:          "tgt-ntfy-default",
		TargetIdempotency: domain.TargetIdempotencyUnknown,
		TargetMaxAttempts: 1,
	})

	// 1. Long Chinese + emoji body (> 4000 bytes), Chinese title with control chars, labels with comma/control chars, valid Click URL.
	longBody := strings.Repeat("中文告警正文🔥", 400) // ~6400 bytes UTF-8
	validClick := "https://github.com/LoTwT/PostPerch/pull/99"
	m1, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-ntfy",
		ExternalID:  "ntfy-1",
		Kind:        "alert",
		Title:       "紧急告警\r\n包含控制符\x07与多字节标题🚀",
		Content:     longBody,
		ContentType: domain.ContentTypePlain,
		OriginalURL: &validClick,
	})
	if err != nil {
		t.Fatalf("MessageCreate #1: %v", err)
	}
	_, err = st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         m1.Message.EntityID,
		ExpectedRevision: 0,
		Actor:            domain.TriageActorHuman,
		TriageStatus:     domain.TriageStatusTriaged,
		Labels:           domain.Set([]string{"sev1,comma", "ops\x07line\n", "SEV1COMMA", "warning"}),
	})
	if err != nil {
		t.Fatalf("EntityTriage #1: %v", err)
	}

	d1, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m1.Message.ID,
		TargetID:  "tgt-ntfy-high",
		RequestID: "req-ntfy-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #1: %v", err)
	}
	waitForDeliveryStatus(t, st, d1.Delivery.ID, domain.DeliveryStatusDelivered)

	mu.Lock()
	req1 := requests[0]
	mu.Unlock()

	if ct := req1.Headers.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("ntfy Content-Type = %q, want text/plain; charset=utf-8", ct)
	}
	if len(req1.Body) > 4000 || !utf8.Valid(req1.Body) || !strings.HasSuffix(string(req1.Body), "...") {
		t.Fatalf("ntfy body truncation invalid: len=%d validUTF8=%v suffix=%q", len(req1.Body), utf8.Valid(req1.Body), string(req1.Body[max(0, len(req1.Body)-10):]))
	}
	// HMAC MUST be computed over the exact final truncated UTF-8 body bytes!
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac.Write(req1.Body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig := req1.Headers.Get("X-PostPerch-Signature-256"); gotSig != wantSig {
		t.Fatalf("ntfy HMAC mismatch: got %q want %q", gotSig, wantSig)
	}
	if gotDelID := req1.Headers.Get("X-PostPerch-Delivery-Id"); gotDelID != d1.Delivery.ID {
		t.Fatalf("ntfy X-PostPerch-Delivery-Id = %q, want %q", gotDelID, d1.Delivery.ID)
	}
	// Title MUST be RFC 2047 UTF-8 Base64 encoded and decode cleanly back to sanitized UTF-8.
	rawTitleHdr := req1.Headers.Get("Title")
	if !strings.HasPrefix(rawTitleHdr, "=?UTF-8?B?") {
		t.Fatalf("non-ASCII ntfy Title must use RFC 2047 UTF-8 Base64, got %q", rawTitleHdr)
	}
	decodedTitle, err := new(mime.WordDecoder).DecodeHeader(rawTitleHdr)
	if err != nil {
		t.Fatalf("DecodeHeader(%q): %v", rawTitleHdr, err)
	}
	if decodedTitle != "紧急告警 包含控制符与多字节标题🚀" {
		t.Fatalf("decoded ntfy Title = %q, want %q", decodedTitle, "紧急告警 包含控制符与多字节标题🚀")
	}
	if gotTags := req1.Headers.Get("Tags"); gotTags != "sev1comma,opsline,warning" {
		t.Fatalf("ntfy Tags = %q, want %q", gotTags, "sev1comma,opsline,warning")
	}
	if gotClick := req1.Headers.Get("Click"); gotClick != validClick {
		t.Fatalf("ntfy Click = %q, want %q", gotClick, validClick)
	}
	if gotPri := req1.Headers.Get("Priority"); gotPri != "urgent" {
		t.Fatalf("ntfy Priority = %q, want urgent", gotPri)
	}

	// 2. Pure ASCII title, default priority (no Priority header), non-http Click URL omitted.
	ftpClick := "ftp://example.com/file"
	m2, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-ntfy",
		ExternalID:  "ntfy-2",
		Kind:        "alert",
		Title:       "Plain ASCII Alert",
		Content:     "short body",
		ContentType: domain.ContentTypePlain,
		OriginalURL: &ftpClick,
	})
	if err != nil {
		t.Fatalf("MessageCreate #2: %v", err)
	}
	d2, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: m2.Message.ID,
		TargetID:  "tgt-ntfy-default",
		RequestID: "req-ntfy-2",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #2: %v", err)
	}
	waitForDeliveryStatus(t, st, d2.Delivery.ID, domain.DeliveryStatusDelivered)

	mu.Lock()
	req2 := requests[1]
	mu.Unlock()
	if got := req2.Headers.Get("Title"); got != "Plain ASCII Alert" {
		t.Fatalf("ASCII ntfy Title = %q, want Plain ASCII Alert", got)
	}
	if got := req2.Headers.Get("Priority"); got != "" {
		t.Fatalf("default ntfy priority must omit Priority header, got %q", got)
	}
	if got := req2.Headers.Get("Click"); got != "" {
		t.Fatalf("non-http Click URL must be omitted, got %q", got)
	}

	// 3. Direct sandbox check: strict Click URL validation (reject control chars, missing host, bad/out-of-range port, userinfo; accept valid host/IPv6/port URLs).
	item, _ := official.OfficialCatalog().Get("postperch.webhook-target")
	cfg := map[string]any{"webhook_url": ntfyURL, "format": "ntfy"}
	approval, err := plugins.NewApprovalRecord(&item.Manifest, item.SourceBytes, cfg, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	var lastClick string
	sbClick, err := plugins.NewSandbox(plugins.SandboxOptions{
		InstanceID:     "wh-ntfy-click-ctl",
		Manifest:       &item.Manifest,
		Source:         item.SourceBytes,
		Approval:       approval,
		Config:         cfg,
		SecretProvider: plugins.MapSecretProvider{},
		BaseTransport: whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			lastClick = req.Header.Get("Click")
			return makeWHResp(req, http.StatusOK, "ok", nil), nil
		}),
	})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer sbClick.Close()

	clickCases := []struct {
		name      string
		origURL   string
		wantClick string
	}{
		{"control_chars", "https://example.com/ok\r\nX-Evil: 1", ""},
		{"empty_host_with_port", "https://:443/path", ""},
		{"non_numeric_port", "https://example.com:abc/path", ""},
		{"port_out_of_range", "https://example.com:99999/path", ""},
		{"port_zero", "https://example.com:0/path", ""},
		{"empty_port", "https://example.com:/path", ""},
		{"userinfo_rejected", "https://user:pass@example.com/path", ""},
		{"valid_domain_with_port", "https://example.com:8443/path?a=1#frag", "https://example.com:8443/path?a=1#frag"},
		{"valid_ipv6_with_port", "https://[2001:db8::1]:443/item", "https://[2001:db8::1]:443/item"},
	}
	for i, tc := range clickCases {
		lastClick = "UNSET"
		if _, err := sbClick.Call(ctx, "deliver",
			map[string]any{
				"delivery_id":        fmt.Sprintf("dlv-click-%d", i),
				"message_id":         fmt.Sprintf("msg-click-%d", i),
				"target_id":          "tgt-ntfy-default",
				"target_instance_id": "wh-ntfy-click-ctl",
				"config_revision":    1,
				"target_idempotency": "unknown",
				"request_id":         fmt.Sprintf("req-click-%d", i),
				"attempt_count":      1,
				"max_attempts":       1,
				"created_at":         "2026-12-17T08:00:00.000Z",
			},
			map[string]any{
				"id":           fmt.Sprintf("msg-click-%d", i),
				"source_id":    "src-ntfy",
				"external_id":  fmt.Sprintf("ext-click-%d", i),
				"kind":         "alert",
				"title":        "Click Validation",
				"content":      "body",
				"content_type": "text/plain",
				"received_at":  "2026-12-17T08:00:00.000Z",
				"original_url": tc.origURL,
			},
		); err != nil {
			t.Fatalf("deliver Click case %s (%q) failed: %v", tc.name, tc.origURL, err)
		}
		if lastClick != tc.wantClick {
			t.Fatalf("Click case %s (%q): got %q, want %q", tc.name, tc.origURL, lastClick, tc.wantClick)
		}
	}
}

func TestOfficialWebhookTargetCustomHeadersBlockingAndReceiptRedaction(t *testing.T) {
	const (
		authSecret = "receipt_auth_secret_99112233"
		hmacSecret = "receipt_hmac_secret_44556677"
		webhookURL = "https://hooks.example.com/hook"
	)

	var (
		hits        atomic.Int32
		respBodyMu  sync.Mutex
		respBodyStr = fmt.Sprintf(`{"echo_auth":"%s","echo_hmac":"%s","msg":"%s"}`, authSecret, hmacSecret, strings.Repeat("中文回执内容🔥", 120))
	)
	transport := whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		respBodyMu.Lock()
		body := respBodyStr
		respBodyMu.Unlock()
		return makeWHResp(req, http.StatusOK, body, map[string]string{
			"Content-Type": "application/json",
		}), nil
	})

	st, mgr := newWebhookTestHarnessWithSecrets(t, newMemSecretsStore(), transport, nil)
	ctx := context.Background()
	artPath := materializeOfficialWebhookTarget(t, mgr)

	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-hdr",
		ExternalID:  "hdr-1",
		Kind:        "note",
		Title:       "Header Block Test",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	// 1. Forbidden reserved headers, ntfy alias headers, and CRLF control characters MUST be blocked with 0 outbound HTTP hits.
	blockedCases := []struct {
		name   string
		format string
		header string
	}{
		{"reserved_authorization", "envelope", "Authorization: Bearer fake"},
		{"reserved_host", "envelope", "Host: evil.example"},
		{"reserved_content_length", "envelope", "Content-Length: 99"},
		{"reserved_content_type", "envelope", "Content-Type: text/html"},
		{"reserved_delivery_id", "envelope", "X-PostPerch-Delivery-Id: fake"},
		{"reserved_signature", "envelope", "X-PostPerch-Signature-256: sha256=deadbeef"},
		{"crlf_injection", "envelope", "X-Custom: ok\r\nX-Injected: evil"},
		{"nul_injection", "envelope", "X-Custom: ok\x00evil"},
		{"invalid_token_name", "envelope", "Bad Header Name: val"},
		{"ntfy_title", "ntfy", "Title: spoof"},
		{"ntfy_tags", "ntfy", "Tags: spoof"},
		{"ntfy_click", "ntfy", "Click: https://evil.example"},
		{"ntfy_priority", "ntfy", "Priority: urgent"},
		{"ntfy_x_title", "ntfy", "X-Title: spoof"},
		{"ntfy_x_tags", "ntfy", "X-Tags: spoof"},
		{"ntfy_x_click", "ntfy", "X-Click: https://evil.example"},
		{"ntfy_x_priority", "ntfy", "X-Priority: 5"},
		{"ntfy_alias_t", "ntfy", "t: spoof"},
		{"ntfy_alias_ta", "ntfy", "ta: spoof"},
		{"ntfy_alias_p", "ntfy", "p: 5"},
	}

	for i, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			beforeHits := hits.Load()
			instID := fmt.Sprintf("wh-blk-%d", i)
			targetID := fmt.Sprintf("tgt-blk-%d", i)
			mustPreviewAndInstall(t, mgr, InstallPluginInput{
				InstanceID:   instID,
				ArtifactPath: artPath,
				Config: map[string]any{
					"webhook_url":    webhookURL,
					"format":         tc.format,
					"custom_headers": []string{tc.header},
				},
				TargetID:          targetID,
				TargetIdempotency: domain.TargetIdempotencyDeliveryID,
				TargetMaxAttempts: 2,
			})

			// testConnection must also reject invalid custom_headers with error and 0 HTTP hits.
			if _, tcErr := mgr.TestPluginConnection(ctx, instID); tcErr == nil {
				t.Fatalf("testConnection expected error for %q, got nil", tc.header)
			}

			delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
				MessageID: msgOut.Message.ID,
				TargetID:  targetID,
				RequestID: fmt.Sprintf("req-blk-%d", i),
			})
			if err != nil {
				t.Fatalf("DeliveryCreate: %v", err)
			}
			done := waitForDeliveryStatus(t, st, delOut.Delivery.ID, domain.DeliveryStatusFailed)
			if !strings.Contains(string(done.ErrorJSON), "invalid_config") {
				t.Fatalf("expected invalid_config error, got %s", string(done.ErrorJSON))
			}
			if hits.Load() != beforeHits {
				t.Fatalf("blocked custom header %q must issue 0 HTTP hits, got %d", tc.header, hits.Load()-beforeHits)
			}
		})
	}

	// 2. 512B UTF-8 safe redacted receipt when upstream echoes both auth_secret and hmac_secret.
	t.Run("receipt_512b_utf8_redacted", func(t *testing.T) {
		mustPreviewAndInstall(t, mgr, InstallPluginInput{
			InstanceID:   "wh-rcpt",
			ArtifactPath: artPath,
			Config: map[string]any{
				"webhook_url": webhookURL,
				"format":      "envelope",
			},
			Secrets: map[string]string{
				"auth_secret": authSecret,
				"hmac_secret": hmacSecret,
			},
			TargetID:          "tgt-rcpt",
			TargetIdempotency: domain.TargetIdempotencyUnknown,
			TargetMaxAttempts: 1,
		})

		delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-rcpt",
			RequestID: "req-rcpt-1",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		done := waitForDeliveryStatus(t, st, delOut.Delivery.ID, domain.DeliveryStatusDelivered)

		rcptBytes := []byte(done.ReceiptJSON)
		if len(rcptBytes) > 512 {
			t.Fatalf("persisted receipt_json exceeds 512 bytes: len=%d body=%s", len(rcptBytes), string(rcptBytes))
		}
		if !utf8.Valid(rcptBytes) {
			t.Fatalf("persisted receipt_json is not valid UTF-8: %q", string(rcptBytes))
		}
		if strings.Contains(string(rcptBytes), authSecret) || strings.Contains(string(rcptBytes), hmacSecret) {
			t.Fatalf("receipt_json leaked secret plaintext: %s", string(rcptBytes))
		}
		if !strings.Contains(string(rcptBytes), plugins.RedactedPlaceholder) {
			t.Fatalf("expected [REDACTED] in receipt_json, got: %s", string(rcptBytes))
		}
		var parsed map[string]any
		if err := json.Unmarshal(rcptBytes, &parsed); err != nil {
			t.Fatalf("receipt_json must be valid JSON object: %v (%s)", err, string(rcptBytes))
		}
		if parsed["delivery_id"] != delOut.Delivery.ID {
			t.Fatalf("receipt delivery_id mismatch: %#v", parsed)
		}

		// R2 regression: U+2028 / U+2029 / < > & Go JSON escape expansion + Chinese + emoji + dual secret echo MUST stay <= 512 bytes persisted!
		escapePayloads := []struct {
			reqID string
			body  string
		}{
			{
				reqID: "req-rcpt-u2028",
				body:  strings.Repeat("\u2028a", 200),
			},
			{
				reqID: "req-rcpt-html-u2029-secrets",
				body:  fmt.Sprintf("%s %s <script>&\"\\\u2029\u2028中文🔥%s", authSecret, hmacSecret, strings.Repeat("<>&&\u2028\u2029中文🔥", 40)),
			},
		}
		for _, ep := range escapePayloads {
			respBodyMu.Lock()
			respBodyStr = ep.body
			respBodyMu.Unlock()

			dEsc, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
				MessageID: msgOut.Message.ID,
				TargetID:  "tgt-rcpt",
				RequestID: ep.reqID,
			})
			if err != nil {
				t.Fatalf("DeliveryCreate(%s): %v", ep.reqID, err)
			}
			doneEsc := waitForDeliveryStatus(t, st, dEsc.Delivery.ID, domain.DeliveryStatusDelivered)
			gotBytes := []byte(doneEsc.ReceiptJSON)
			if len(gotBytes) > 512 {
				t.Fatalf("R2 violation (%s): persisted receipt_json len=%d > 512: %s", ep.reqID, len(gotBytes), string(gotBytes))
			}
			if !utf8.Valid(gotBytes) {
				t.Fatalf("R2 violation (%s): persisted receipt_json is invalid UTF-8", ep.reqID)
			}
			if strings.Contains(string(gotBytes), authSecret) || strings.Contains(string(gotBytes), hmacSecret) {
				t.Fatalf("R2 violation (%s): receipt leaked secret: %s", ep.reqID, string(gotBytes))
			}
			var obj map[string]any
			if err := json.Unmarshal(gotBytes, &obj); err != nil {
				t.Fatalf("R2 violation (%s): receipt invalid JSON: %v", ep.reqID, err)
			}
		}
	})
}

func TestOfficialWebhookTargetTestConnectionHEADMatrix(t *testing.T) {
	const (
		authSecret = "head_probe_token_889900"
		webhookURL = "https://hooks.example.com/probe"
	)

	var (
		mu          sync.Mutex
		statusMode  int
		errMode     error
		postCount   int
		headCount   int
		lastAuthHdr string
	)
	transport := whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		if req.Method == http.MethodPost {
			postCount++
		}
		if req.Method == http.MethodHead {
			headCount++
		}
		lastAuthHdr = req.Header.Get("Authorization")
		st := statusMode
		em := errMode
		mu.Unlock()

		if em != nil {
			return nil, em
		}
		hdrs := map[string]string{}
		if st == http.StatusFound {
			hdrs["Location"] = "https://hooks.example.com/next"
		}
		return makeWHResp(req, st, "", hdrs), nil
	})

	_, mgr := newWebhookTestHarnessWithSecrets(t, newMemSecretsStore(), transport, nil)
	ctx := context.Background()
	artPath := materializeOfficialWebhookTarget(t, mgr)

	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:        "wh-head-auth",
		ArtifactPath:      artPath,
		Config:            map[string]any{"webhook_url": webhookURL, "format": "envelope"},
		Secrets:           map[string]string{"auth_secret": authSecret},
		TargetID:          "tgt-head-auth",
		TargetIdempotency: domain.TargetIdempotencyUnknown,
		TargetMaxAttempts: 1,
	})

	// 1. 200 OK -> ok=true + HEAD success note + Bearer injected.
	mu.Lock()
	statusMode, errMode = http.StatusOK, nil
	mu.Unlock()
	res, err := mgr.TestPluginConnection(ctx, "wh-head-auth")
	if err != nil {
		t.Fatalf("HEAD 200 failed: %v", err)
	}
	rm := res.(map[string]any)
	if rm["ok"] != true || rm["note"] != "端点可达（HEAD 成功）" {
		t.Fatalf("HEAD 200 unexpected result: %#v", rm)
	}
	mu.Lock()
	gotAuth := lastAuthHdr
	mu.Unlock()
	if gotAuth != "Bearer "+authSecret {
		t.Fatalf("HEAD with auth_secret expected Bearer header, got %q", gotAuth)
	}

	// 2. 405 Method Not Allowed -> ok=true + explicit HEAD-unsupported note.
	mu.Lock()
	statusMode, errMode = http.StatusMethodNotAllowed, nil
	mu.Unlock()
	res405, err := mgr.TestPluginConnection(ctx, "wh-head-auth")
	if err != nil {
		t.Fatalf("HEAD 405 failed: %v", err)
	}
	rm405 := res405.(map[string]any)
	if rm405["ok"] != true || rm405["note"] != "端点可达（上游不支持 HEAD，未验证 POST 投递能力）" {
		t.Fatalf("HEAD 405 unexpected result: %#v", rm405)
	}

	// 3. 401 / 403 / 404 / 500 / 302 redirect_blocked / network error -> MUST return error!
	failStatuses := []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError, http.StatusFound}
	for _, code := range failStatuses {
		mu.Lock()
		statusMode, errMode = code, nil
		mu.Unlock()
		if out, err := mgr.TestPluginConnection(ctx, "wh-head-auth"); err == nil {
			t.Fatalf("HEAD %d must throw error, got result=%#v", code, out)
		}
	}

	mu.Lock()
	statusMode, errMode = 0, &net.DNSError{Err: "no such host", Name: "hooks.example.com", IsNotFound: true}
	mu.Unlock()
	if out, err := mgr.TestPluginConnection(ctx, "wh-head-auth"); err == nil {
		t.Fatalf("HEAD DNS error must throw error, got result=%#v", out)
	}

	mu.Lock()
	posts, heads := postCount, headCount
	mu.Unlock()
	if posts != 0 {
		t.Fatalf("testConnection must NEVER issue POST requests, got %d", posts)
	}
	if heads < 7 {
		t.Fatalf("expected >= 7 HEAD probes, got %d", heads)
	}
}

func TestOfficialWebhookTargetFullDecisionMatrixAndTargetRunnerAlignment(t *testing.T) {
	const webhookURL = "https://hooks.example.com/deliver"

	var (
		mu           sync.Mutex
		mode         string
		attemptCount int
		redirectHits atomic.Int32
	)
	transport := whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/redirected-dest" {
			redirectHits.Add(1)
			return makeWHResp(req, http.StatusOK, "should-not-hit", nil), nil
		}
		mu.Lock()
		curMode := mode
		attemptCount++
		att := attemptCount
		mu.Unlock()

		switch curMode {
		case "http_400":
			return makeWHResp(req, http.StatusBadRequest, "bad request", nil), nil
		case "http_429_then_200":
			if att == 1 {
				return makeWHResp(req, http.StatusTooManyRequests, "rate limited", map[string]string{
					"Retry-After": "1",
				}), nil
			}
			return makeWHResp(req, http.StatusOK, `{"ok":true}`, nil), nil
		case "http_408_always":
			return makeWHResp(req, http.StatusRequestTimeout, "timeout", nil), nil
		case "http_503_always":
			return makeWHResp(req, http.StatusServiceUnavailable, "unavailable", nil), nil
		case "dns_then_200":
			if att == 1 {
				return nil, &net.DNSError{Err: "no such host", Name: "hooks.example.com", IsNotFound: true}
			}
			return makeWHResp(req, http.StatusOK, `{"ok":true}`, nil), nil
		case "dns_always":
			return nil, &net.DNSError{Err: "no such host", Name: "hooks.example.com", IsNotFound: true}
		case "conn_refused_always":
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		case "tls_error":
			return nil, x509.HostnameError{Host: "hooks.example.com", Certificate: &x509.Certificate{}}
		case "ssrf_blocked":
			return nil, fmt.Errorf("%w: blocked private IP", plugins.ErrSSRFBlocked)
		case "domain_denied":
			return nil, fmt.Errorf("%w: blocked domain", plugins.ErrDomainDenied)
		case "timeout_then_200":
			if att == 1 {
				return nil, context.DeadlineExceeded
			}
			return makeWHResp(req, http.StatusOK, `{"ok":true}`, nil), nil
		case "eof_always":
			return nil, io.ErrUnexpectedEOF
		case "response_too_large":
			return makeWHResp(req, http.StatusOK, strings.Repeat("A", 2<<20), nil), nil // exceeds 1 MiB limit
		case "unsupported_encoding":
			return makeWHResp(req, http.StatusOK, "compressed", map[string]string{
				"Content-Encoding": "br",
			}), nil
		case "post_redirect_302":
			return makeWHResp(req, http.StatusFound, "", map[string]string{
				"Location": "https://hooks.example.com/redirected-dest",
			}), nil
		case "post_304":
			return makeWHResp(req, http.StatusNotModified, "", nil), nil
		default:
			return makeWHResp(req, http.StatusOK, `{"ok":true}`, nil), nil
		}
	})

	st, mgr := newWebhookTestHarnessWithSecrets(t, newMemSecretsStore(), transport, nil)
	ctx := context.Background()
	artPath := materializeOfficialWebhookTarget(t, mgr)

	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-mtx",
		ExternalID:  "mtx-1",
		Kind:        "note",
		Title:       "Matrix",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:        "wh-mtx-idem",
		ArtifactPath:      artPath,
		Config:            map[string]any{"webhook_url": webhookURL, "format": "envelope"},
		TargetID:          "tgt-mtx-idem",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 2,
	})
	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:        "wh-mtx-unk",
		ArtifactPath:      artPath,
		Config:            map[string]any{"webhook_url": webhookURL, "format": "envelope"},
		TargetID:          "tgt-mtx-unk",
		TargetIdempotency: domain.TargetIdempotencyUnknown,
		TargetMaxAttempts: 1,
	})

	runCase := func(reqID, targetID, m string, wantStatus domain.DeliveryStatus, wantCode string, wantAttempts int) {
		t.Helper()
		mu.Lock()
		mode = m
		attemptCount = 0
		mu.Unlock()

		delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  targetID,
			RequestID: reqID,
		})
		if err != nil {
			t.Fatalf("DeliveryCreate(%s): %v", reqID, err)
		}
		done := waitForDeliveryStatus(t, st, delOut.Delivery.ID, wantStatus)
		if wantAttempts > 0 && done.AttemptCount != wantAttempts {
			t.Fatalf("%s: attempt_count=%d, want %d (status=%s err=%s)", reqID, done.AttemptCount, wantAttempts, done.Status, string(done.ErrorJSON))
		}
		if wantCode != "" && !strings.Contains(string(done.ErrorJSON), wantCode) {
			t.Fatalf("%s: expected error code %q in %s", reqID, wantCode, string(done.ErrorJSON))
		}
	}

	// Normal 4xx -> failed for both.
	runCase("m-400-idem", "tgt-mtx-idem", "http_400", domain.DeliveryStatusFailed, "http_400", 1)
	runCase("m-400-unk", "tgt-mtx-unk", "http_400", domain.DeliveryStatusFailed, "http_400", 1)

	// 429 with Retry-After -> delivery_id retries & delivers; 408/503 on unknown -> unknown immediately.
	runCase("m-429-idem", "tgt-mtx-idem", "http_429_then_200", domain.DeliveryStatusDelivered, "", 2)
	runCase("m-408-unk", "tgt-mtx-unk", "http_408_always", domain.DeliveryStatusUnknown, "http_408", 1)
	runCase("m-503-unk", "tgt-mtx-unk", "http_503_always", domain.DeliveryStatusUnknown, "http_503", 1)

	// Pre-send dns / connect_refused -> delivery_id retries; unknown -> failed!
	runCase("m-dns-idem", "tgt-mtx-idem", "dns_then_200", domain.DeliveryStatusDelivered, "", 2)
	runCase("m-dns-unk", "tgt-mtx-unk", "dns_always", domain.DeliveryStatusFailed, "dns", 1)
	runCase("m-conn-unk", "tgt-mtx-unk", "conn_refused_always", domain.DeliveryStatusFailed, "connect_refused", 1)

	// Pre-send policy/TLS rejections (!may_have_sent) -> failed for both!
	runCase("m-tls-idem", "tgt-mtx-idem", "tls_error", domain.DeliveryStatusFailed, "tls_error", 1)
	runCase("m-ssrf-idem", "tgt-mtx-idem", "ssrf_blocked", domain.DeliveryStatusFailed, "ssrf_blocked", 1)
	runCase("m-dom-unk", "tgt-mtx-unk", "domain_denied", domain.DeliveryStatusFailed, "domain_denied", 1)

	// Timeout / read_interrupted -> delivery_id retries; unknown -> unknown!
	runCase("m-to-idem", "tgt-mtx-idem", "timeout_then_200", domain.DeliveryStatusDelivered, "", 2)
	runCase("m-eof-unk", "tgt-mtx-unk", "eof_always", domain.DeliveryStatusUnknown, "read_interrupted", 1)

	// response_too_large / unsupported_encoding -> ALWAYS unknown (never retries, never failed)!
	runCase("m-big-idem", "tgt-mtx-idem", "response_too_large", domain.DeliveryStatusUnknown, "response_too_large", 1)
	runCase("m-big-unk", "tgt-mtx-unk", "response_too_large", domain.DeliveryStatusUnknown, "response_too_large", 1)
	runCase("m-enc-idem", "tgt-mtx-idem", "unsupported_encoding", domain.DeliveryStatusUnknown, "unsupported_encoding", 1)
	runCase("m-enc-unk", "tgt-mtx-unk", "unsupported_encoding", domain.DeliveryStatusUnknown, "unsupported_encoding", 1)

	// Post-POST 302 redirect_blocked (may_have_sent == true) -> ALWAYS unknown (both idempotency modes), 0 redirect dest hits!
	runCase("m-redir-idem", "tgt-mtx-idem", "post_redirect_302", domain.DeliveryStatusUnknown, "redirect_blocked", 1)
	runCase("m-redir-unk", "tgt-mtx-unk", "post_redirect_302", domain.DeliveryStatusUnknown, "redirect_blocked", 1)
	if redirectHits.Load() != 0 {
		t.Fatalf("redirect destination must receive 0 hits, got %d", redirectHits.Load())
	}

	// R1 regression: POST with custom_headers ["If-None-Match: *"] receiving HTTP 304 MUST NOT bypass redirect_blocked;
	// it must settle as unknown (redirect_blocked, may_have_sent=true) under BOTH idempotency strategies!
	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:   "wh-inm-idem",
		ArtifactPath: artPath,
		Config: map[string]any{
			"webhook_url":    webhookURL,
			"format":         "envelope",
			"custom_headers": []string{"If-None-Match: *"},
		},
		TargetID:          "tgt-inm-idem",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 2,
	})
	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:   "wh-inm-unk",
		ArtifactPath: artPath,
		Config: map[string]any{
			"webhook_url":    webhookURL,
			"format":         "envelope",
			"custom_headers": []string{"If-None-Match: *"},
		},
		TargetID:          "tgt-inm-unk",
		TargetIdempotency: domain.TargetIdempotencyUnknown,
		TargetMaxAttempts: 1,
	})
	runCase("m-post-304-idem", "tgt-inm-idem", "post_304", domain.DeliveryStatusUnknown, "redirect_blocked", 1)
	runCase("m-post-304-unk", "tgt-inm-unk", "post_304", domain.DeliveryStatusUnknown, "redirect_blocked", 1)

	// Also verify TargetRunner.handleDeliverError directly when a target plugin does NOT catch the error!
	uncaughtPluginPath := filepath.Join(t.TempDir(), "uncaught-target.ts")
	uncaughtSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.uncaught-redir-target",
  "name": "Uncaught Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "uncaught-target.ts",
  "entry_lang": "ts",
  "exports": ["deliver"],
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["webhook_url"],
      "allow_public_redirects": false,
      "allow_loopback_config": false
    }
  }
}
*/
export async function deliver(_d: any, _m: any) {
  host.http.request({
    url: host.config.get("webhook_url"),
    method: "POST",
    body: "{}"
  });
  return { outcome: "delivered" };
}
`
	if err := os.WriteFile(uncaughtPluginPath, []byte(uncaughtSrc), 0o600); err != nil {
		t.Fatalf("write uncaught plugin: %v", err)
	}
	mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:        "tgt-uncaught-inst",
		ArtifactPath:      uncaughtPluginPath,
		Config:            map[string]any{"webhook_url": webhookURL},
		TargetID:          "tgt-uncaught",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 2,
	})
	// Post-POST 302 uncaught -> TargetRunner MUST settle as unknown (may_have_sent == true)!
	runCase("m-uncaught-302", "tgt-uncaught", "post_redirect_302", domain.DeliveryStatusUnknown, "redirect_blocked", 1)
	// Pre-send domain_denied uncaught -> TargetRunner MUST settle as failed (!may_have_sent)!
	runCase("m-uncaught-dom", "tgt-uncaught", "domain_denied", domain.DeliveryStatusFailed, "domain_denied", 1)
}

func TestOfficialWebhookTargetConfigChangeInFlightDestBHitsZero(t *testing.T) {
	const (
		destAURL = "https://dest-a.example/hook"
		destBURL = "https://dest-b.example/hook"
	)

	var (
		destAHits atomic.Int32
		destBHits atomic.Int32
		failDestA atomic.Bool
	)
	transport := whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Hostname() {
		case "dest-a.example":
			destAHits.Add(1)
			if failDestA.Load() {
				return makeWHResp(req, http.StatusServiceUnavailable, "retry me", nil), nil
			}
			return makeWHResp(req, http.StatusOK, `{"ok":true}`, nil), nil
		case "dest-b.example":
			destBHits.Add(1)
			return makeWHResp(req, http.StatusOK, `{"ok":true}`, nil), nil
		default:
			return nil, fmt.Errorf("%w: unexpected host %s", plugins.ErrDomainDenied, req.URL.Hostname())
		}
	})

	beforeMarkCh := make(chan domain.Delivery, 4)
	resumeMarkCh := make(chan struct{}, 4)

	st, mgr := newWebhookTestHarnessWithSecrets(t, newMemSecretsStore(), transport, func(o *ManagerOptions) {
		o.BeforeMarkSendAttempted = func(del domain.Delivery) {
			if del.RequestID == "req-inflight-presend" {
				beforeMarkCh <- del
				<-resumeMarkCh
			}
		}
	})
	ctx := context.Background()
	artPath := materializeOfficialWebhookTarget(t, mgr)

	msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-r5",
		ExternalID:  "r5-1",
		Kind:        "note",
		Title:       "Config Change Protection",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate: %v", err)
	}

	inst := mustPreviewAndInstall(t, mgr, InstallPluginInput{
		InstanceID:        "wh-r5",
		ArtifactPath:      artPath,
		Config:            map[string]any{"webhook_url": destAURL, "format": "envelope"},
		TargetID:          "tgt-r5",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 3,
	})

	// 1. Pre-send config mutation A -> B: delivery settles to failed (!send_attempted), destBHits == 0!
	d1, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-r5",
		RequestID: "req-inflight-presend",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #1: %v", err)
	}
	select {
	case <-beforeMarkCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for BeforeMarkSendAttempted")
	}

	var manifest plugins.Manifest
	if err := json.Unmarshal(inst.ApprovedManifestJSON, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	newCfg := map[string]any{"webhook_url": destBURL, "format": "envelope"}
	prevDerived, err := plugins.PreviewDerivedTargets(&manifest, newCfg)
	if err != nil {
		t.Fatalf("PreviewDerivedTargets: %v", err)
	}
	if _, err := mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     newCfg,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: prevDerived.Fingerprint,
	}); err != nil {
		t.Fatalf("UpdatePluginConfig A->B: %v", err)
	}
	resumeMarkCh <- struct{}{}

	done1 := waitForDeliveryStatus(t, st, d1.Delivery.ID, domain.DeliveryStatusFailed)
	if done1.SendAttempted {
		t.Fatalf("pre-send config change must keep send_attempted=false")
	}
	if destBHits.Load() != 0 {
		t.Fatalf("in-flight delivery for dest A MUST NEVER be sent to dest B, got destBHits=%d", destBHits.Load())
	}

	// 2. New delivery created AFTER config revision B goes cleanly to dest B.
	d2, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "tgt-r5",
		RequestID: "req-after-switch-b",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate #2: %v", err)
	}
	waitForDeliveryStatus(t, st, d2.Delivery.ID, domain.DeliveryStatusDelivered)
	if destBHits.Load() != 1 {
		t.Fatalf("expected exactly 1 hit on dest B for new delivery, got %d", destBHits.Load())
	}
}

func TestOfficialWebhookTargetAuditProbeAndNtfyHeaderFixes(t *testing.T) {
	ctx := context.Background()

	t.Run("p120_testConnection_checks_hmac_keychain_and_localizes_network_errors", func(t *testing.T) {
		const webhookURL = "https://hooks.example.com/audit-probe"
		var (
			mu      sync.Mutex
			headCnt int
			errMode error
		)
		transport := whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			headCnt++
			em := errMode
			mu.Unlock()
			if em != nil {
				return nil, em
			}
			return makeWHResp(req, http.StatusOK, "", nil), nil
		})
		faultSec := &faultSecretsStore{base: newMemSecretsStore()}
		_, mgr := newWebhookTestHarnessWithSecrets(t, faultSec, transport, nil)
		artPath := materializeOfficialWebhookTarget(t, mgr)
		mustPreviewAndInstall(t, mgr, InstallPluginInput{
			InstanceID:        "wh-audit-probe",
			ArtifactPath:      artPath,
			Config:            map[string]any{"webhook_url": webhookURL, "format": "envelope"},
			TargetID:          "tgt-audit-probe",
			TargetIdempotency: domain.TargetIdempotencyUnknown,
			TargetMaxAttempts: 1,
		})

		// 1. Corrupt/locked Keychain during testConnection fails fast BEFORE sending any HEAD request!
		faultSec.SetFailErr(fmt.Errorf("keychain locked"))
		_, err := mgr.TestPluginConnection(ctx, "wh-audit-probe")
		if err == nil {
			t.Fatalf("expected Keychain error during testConnection")
		}
		mu.Lock()
		hc1 := headCnt
		mu.Unlock()
		if hc1 != 0 {
			t.Fatalf("locked Keychain must fail before sending HEAD, got %d HEAD requests", hc1)
		}

		// 2. Restore Keychain and verify DNS failure returns localized Chinese message.
		faultSec.SetFailErr(nil)
		mu.Lock()
		errMode = &net.DNSError{Err: "no such host", Name: "hooks.example.com", IsNotFound: true}
		mu.Unlock()
		_, err = mgr.TestPluginConnection(ctx, "wh-audit-probe")
		if err == nil || !strings.Contains(err.Error(), "DNS 解析失败") {
			t.Fatalf("expected localized Chinese DNS error, got %v", err)
		}
	})

	t.Run("p214c_ntfy_tags_and_click_headers_are_pure_ascii_safe", func(t *testing.T) {
		const ntfyURL = "https://ntfy.example.com/alerts"
		var (
			mu       sync.Mutex
			captured []capturedWHReq
		)
		transport := whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(req.Body)
			mu.Lock()
			captured = append(captured, capturedWHReq{
				Method:  req.Method,
				URL:     req.URL.String(),
				Headers: req.Header.Clone(),
				Body:    b,
			})
			mu.Unlock()
			return makeWHResp(req, http.StatusOK, `{"id":"ok"}`, nil), nil
		})
		st, mgr := newWebhookTestHarnessWithSecrets(t, newMemSecretsStore(), transport, nil)
		artPath := materializeOfficialWebhookTarget(t, mgr)
		mustPreviewAndInstall(t, mgr, InstallPluginInput{
			InstanceID:        "wh-ntfy-ascii",
			ArtifactPath:      artPath,
			Config:            map[string]any{"webhook_url": ntfyURL, "format": "ntfy"},
			TargetID:          "tgt-ntfy-ascii",
			TargetIdempotency: domain.TargetIdempotencyDeliveryID,
			TargetMaxAttempts: 1,
		})

		origURL := "https://example.com/文章/测试?q=告警"
		msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-ntfy",
			ExternalID:  "ext-ntfy-ascii-1",
			Kind:        "rss.item",
			Title:       "中文标题",
			Content:     "正文",
			ContentType: domain.ContentTypePlain,
			OriginalURL: &origURL,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
			EntityID:         msgOut.Message.EntityID,
			ExpectedRevision: 0,
			Actor:            domain.TriageActorHuman,
			TriageStatus:     domain.TriageStatusTriaged,
			Labels:           domain.Set([]string{"告警", "重要"}),
		}); err != nil {
			t.Fatalf("EntityTriage: %v", err)
		}
		delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID,
			TargetID:  "tgt-ntfy-ascii",
			RequestID: "req-ntfy-ascii-1",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		waitForDeliveryStatus(t, st, delOut.Delivery.ID, domain.DeliveryStatusDelivered)

		mu.Lock()
		defer mu.Unlock()
		if len(captured) != 1 {
			t.Fatalf("expected 1 ntfy POST, got %d", len(captured))
		}
		tagsHdr := captured[0].Headers.Get("Tags")
		clickHdr := captured[0].Headers.Get("Click")
		if !strings.HasPrefix(tagsHdr, "=?UTF-8?B?") {
			t.Fatalf("non-ASCII Tags header expected RFC 2047 encoding, got %q", tagsHdr)
		}
		for i := 0; i < len(tagsHdr); i++ {
			if tagsHdr[i] < 0x20 || tagsHdr[i] > 0x7e {
				t.Fatalf("Tags header contains non-ASCII byte 0x%02x in %q", tagsHdr[i], tagsHdr)
			}
		}
		wantClick := "https://example.com/%E6%96%87%E7%AB%A0/%E6%B5%8B%E8%AF%95?q=%E5%91%8A%E8%AD%A6"
		if clickHdr != wantClick {
			t.Fatalf("Click header = %q, want %q", clickHdr, wantClick)
		}
	})
}
