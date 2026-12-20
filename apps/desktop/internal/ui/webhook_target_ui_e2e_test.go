package ui

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

func TestOfficialWebhookTargetDesktopUIEndToEnd(t *testing.T) {
	const (
		webhookURL = "https://hooks.example.com/postperch/inbox"
		hmacSecret = "ui_e2e_hmac_secret_778899"
	)

	ctx := context.Background()

	type capturedPost struct {
		Method  string
		URL     string
		Headers http.Header
		Body    []byte
	}
	var (
		mu    sync.Mutex
		posts []capturedPost
	)
	transport := uiRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		posts = append(posts, capturedPost{
			Method:  req.Method,
			URL:     req.URL.String(),
			Headers: req.Header.Clone(),
			Body:    body,
		})
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"received":true,"id":"rcpt_e2e_1"}`)),
			Request:    req,
		}, nil
	})

	svc, err := application.NewAppService(ctx, application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "e2e-wh-sha",
			Injected:       true,
		},
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      &controllableAutostart{},
		PluginSchedulerOptions: &scheduler.ManagerOptions{
			BaseTransport: transport,
		},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if initialPlugins, err := svc.ListPlugins(ctx, nil); err != nil || len(initialPlugins) != 0 {
		t.Fatalf("fresh Desktop startup MUST have 0 preinstalled plugins, got %d (err=%v)", len(initialPlugins), err)
	}

	// Seed an entity with 2 observations (historical snapshot #1 + newer head #2) and live triage summary/labels.
	st := svc.Store()
	origURL := "https://github.com/LoTwT/PostPerch/issues/101"
	obs1, err := st.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-ui-wh",
		ExternalID:  "gh:issue:101",
		Kind:        "github.issue",
		Title:       "历史快照标题 #1",
		Content:     "这是历史快照 #1 的原始正文内容",
		ContentType: domain.ContentTypeMarkdown,
		OriginalURL: &origURL,
	})
	if err != nil {
		t.Fatalf("MessageCreate #1: %v", err)
	}
	ent1, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: obs1.Message.EntityID})
	if err != nil {
		t.Fatalf("EntityGet #1: %v", err)
	}
	obs2, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     ent1.Entity.SourceKey,
		EntityKey:     ent1.Entity.EntityKey,
		ObservedState: "closed",
		ObservedHash:  "h2",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "gh:issue:101#2",
			Change:      domain.ObservationChangeUpdate,
			Kind:        "github.issue",
			Title:       "最新快照标题 #2",
			Content:     "这是最新快照 #2 的更新正文内容",
			ContentType: domain.ContentTypeMarkdown,
			OriginalURL: &origURL,
		},
	})
	if err != nil {
		t.Fatalf("EntityObserve #2: %v", err)
	}
	liveSummary := "实时实体分拣摘要（跨快照共享）"
	if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         obs2.Entity.ID,
		ExpectedRevision: obs2.Entity.TriageRevision,
		Actor:            domain.TriageActorHuman,
		TriageStatus:     domain.TriageStatusUntriaged,
		Summary:          domain.Set(liveSummary),
		Labels:           domain.Set([]string{"follow-up", "webhook"}),
	}); err != nil {
		t.Fatalf("EntityTriage: %v", err)
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)

	waitUntilUI := func(timeout time.Duration, pred func() bool, msg string) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			tt.Frame()
			if pred() {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("%s; texts=%v", msg, tt.Texts())
	}

	// 1. BEFORE installing any Target plugin: select the entity and verify 「交付记录」 nav and detail dispatch strip MUST be hidden!
	if err := tt.Click("entity-row-" + obs2.Entity.ID); err != nil {
		t.Fatalf("click entity-row before install: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if tt.HasText("交付记录") {
		t.Fatalf("before installing target plugin, 交付记录 nav must be hidden, texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("detail-dispatch-section"); ok {
		t.Fatalf("before installing target plugin, detail-dispatch-section must be hidden")
	}

	// 2. Navigate to 插件管理 -> open official catalog import for postperch.webhook-target.
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()

	if !tt.HasText("通用 Webhook / ntfy 外发目标") {
		t.Fatalf("official catalog missing 通用 Webhook / ntfy 外发目标, texts=%v", tt.Texts())
	}
	if err := tt.Click("official-catalog-import-postperch.webhook-target"); err != nil {
		t.Fatalf("click official-catalog-import-postperch.webhook-target: %v", err)
	}
	tt.Frame()

	modalTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"通用 Webhook / ntfy 外发目标 · v1.0.0",
		"零代码执行预审",
		"目标重试与幂等策略",
		"标准 JSON 信封 (envelope)",
		"ntfy 文本推送 (ntfy)",
		"auth_secret",
		"hmac_secret",
		"可选",
	} {
		if !strings.Contains(modalTexts, want) {
			t.Fatalf("webhook-target review modal missing %q;\ntexts:\n%s", want, modalTexts)
		}
	}

	// Fill webhook_url and optional hmac_secret (leave auth_secret blank to verify optional auth).
	scrollAreaDown(t, tt, "plugin-review-scroll", 480)
	if err := tt.Focus("review-cfg-webhook_url"); err != nil {
		t.Fatalf("focus review-cfg-webhook_url: %v", err)
	}
	tt.Type(webhookURL)
	tt.Frame()

	liveTexts := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(liveTexts, "hooks.example.com") {
		t.Fatalf("expected live derived host hooks.example.com in review modal, texts:\n%s", liveTexts)
	}

	scrollAreaDown(t, tt, "plugin-review-scroll", 420)
	if err := tt.Focus("review-secret-hmac_secret"); err != nil {
		t.Fatalf("focus review-secret-hmac_secret: %v", err)
	}
	tt.Type(hmacSecret)
	tt.Frame()

	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	// Verify installed instance detail shows optional secret badges and sidebar now reveals 「交付记录」!
	waitUntilUI(3*time.Second, func() bool {
		_, ok := tt.Find("nav-交付记录")
		return ok
	}, "expected nav-交付记录 to appear automatically after installing official webhook-target")

	detailTexts := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(detailTexts, "可选") {
		t.Fatalf("expected 可选 badge on optional secret slots in plugin detail view, texts:\n%s", detailTexts)
	}

	// 3. Switch back to Inbox -> verify detail dispatch strip appears automatically!
	if err := tt.Click("nav-待分拣"); err != nil {
		t.Fatalf("click nav-待分拣: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if err := tt.Click("entity-row-" + obs2.Entity.ID); err != nil {
		t.Fatalf("click entity-row after install: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	waitUntilUI(3*time.Second, func() bool {
		_, ok := tt.Find("detail-dispatch-section")
		return ok && tt.HasText("最新快照标题 #2")
	}, "expected inbox detail pane with detail-dispatch-section")

	// 4. Switch to historical snapshot #1 from the expanded observation timeline -> dispatch!
	if err := tt.Click("obs-row-" + obs1.Message.ID); err != nil {
		t.Fatalf("click historical obs-row-%s: %v", obs1.Message.ID, err)
	}
	waitForInboxIdle(t, tt, view)

	waitUntilUI(3*time.Second, func() bool {
		return tt.HasText("历史快照 #1") && tt.HasText("这是历史快照 #1 的原始正文内容")
	}, "expected viewing historical snapshot #1")

	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("click 发起外发: %v", err)
	}
	tt.Frame()

	// 5. Wait for real HTTP POST delivery to complete and receipt to be persisted in SQLite!
	var persisted domain.Delivery
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		out, err := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		if err == nil && len(out.Deliveries) == 1 && out.Deliveries[0].Status == domain.DeliveryStatusDelivered {
			persisted = out.Deliveries[0]
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if persisted.Status != domain.DeliveryStatusDelivered {
		out, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		t.Fatalf("expected persisted delivered record, got %+v", out.Deliveries)
	}
	if persisted.MessageID != obs1.Message.ID {
		t.Fatalf("delivery message_id = %q, want historical snapshot #1 %q", persisted.MessageID, obs1.Message.ID)
	}
	if len(persisted.ReceiptJSON) == 0 || !strings.Contains(string(persisted.ReceiptJSON), "rcpt_e2e_1") {
		t.Fatalf("expected persisted receipt_json with upstream receipt, got %s", string(persisted.ReceiptJSON))
	}

	// Verify captured HTTP POST payload: historical snapshot #1 content + live entity summary & labels + valid HMAC!
	mu.Lock()
	gotPosts := append([]capturedPost(nil), posts...)
	mu.Unlock()
	if len(gotPosts) != 1 {
		t.Fatalf("expected 1 outbound POST, got %d", len(gotPosts))
	}
	post := gotPosts[0]
	if post.Method != http.MethodPost || post.URL != webhookURL {
		t.Fatalf("unexpected outbound request: %s %s", post.Method, post.URL)
	}
	if post.Headers.Get("Authorization") != "" {
		t.Fatalf("auth_secret left empty must omit Authorization header, got %q", post.Headers.Get("Authorization"))
	}
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac.Write(post.Body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if gotSig := post.Headers.Get("X-PostPerch-Signature-256"); gotSig != wantSig {
		t.Fatalf("HMAC mismatch: got %q want %q", gotSig, wantSig)
	}
	var env map[string]any
	if err := json.Unmarshal(post.Body, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	msgMap := env["message"].(map[string]any)
	if msgMap["id"] != obs1.Message.ID ||
		msgMap["content"] != "这是历史快照 #1 的原始正文内容" ||
		msgMap["summary"] != liveSummary {
		t.Fatalf("historical snapshot dispatch payload mismatch: %#v", msgMap)
	}
	labels, _ := msgMap["labels"].([]any)
	if len(labels) != 2 {
		t.Fatalf("expected live entity labels projected on historical snapshot dispatch, got %#v", msgMap["labels"])
	}

	// 6. Navigate to 「交付记录」 and confirm the delivered record is displayed!
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()
	if err := tt.Click("del-filter-delivered"); err != nil {
		// Fall back to "全部" filter if label differs.
		_ = tt.Click("已送达")
	}
	tt.Frame()
	waitUntilUI(2*time.Second, func() bool {
		return tt.HasText("历史快照标题 #1") || tt.HasText(fmt.Sprintf("%s", persisted.TargetID))
	}, "expected delivered record visible in 交付记录 view")
}

func TestIsSecretSlotOptionalMatrix(t *testing.T) {
	// 1. Pure HMAC secret WITHOUT optional_secrets -> conservatively false.
	pureHMACRequired := &plugins.Manifest{
		Permissions: plugins.ManifestPermissions{
			Secrets:           []string{"hmac_secret"},
			CryptoHMACSecrets: []string{"hmac_secret"},
		},
	}
	if isSecretSlotOptional(pureHMACRequired, "hmac_secret") {
		t.Fatalf("pure HMAC secret without optional_secrets must default to false")
	}

	// 2. Pure HMAC secret WITH explicit optional_secrets -> true.
	pureHMACOptional := &plugins.Manifest{
		Permissions: plugins.ManifestPermissions{
			Secrets:           []string{"hmac_secret"},
			OptionalSecrets:   []string{"hmac_secret"},
			CryptoHMACSecrets: []string{"hmac_secret"},
		},
	}
	if !isSecretSlotOptional(pureHMACOptional, "hmac_secret") {
		t.Fatalf("pure HMAC secret listed in optional_secrets must return true")
	}

	// 3. Required auth_binding (optional=false) ALWAYS takes precedence over optional_secrets -> false.
	requiredBindingConflict := &plugins.Manifest{
		Permissions: plugins.ManifestPermissions{
			Secrets:         []string{"api_token"},
			OptionalSecrets: []string{"api_token"},
			AuthBindings: []plugins.AuthBinding{
				{SecretRef: "api_token", Optional: false},
			},
		},
	}
	if isSecretSlotOptional(requiredBindingConflict, "api_token") {
		t.Fatalf("required auth_binding (optional=false) must override optional_secrets and return false")
	}

	// 4. Optional auth_binding (optional=true) without optional_secrets -> true.
	optionalBindingOnly := &plugins.Manifest{
		Permissions: plugins.ManifestPermissions{
			Secrets: []string{"github_pat"},
			AuthBindings: []plugins.AuthBinding{
				{SecretRef: "github_pat", Optional: true},
			},
		},
	}
	if !isSecretSlotOptional(optionalBindingOnly, "github_pat") {
		t.Fatalf("all-optional auth_binding must return true")
	}

	// 5. Official postperch.webhook-target manifest -> both auth_secret and hmac_secret are true.
	whItem, ok := official.OfficialCatalog().Get("postperch.webhook-target")
	if !ok {
		t.Fatalf("postperch.webhook-target missing from OfficialCatalog")
	}
	if !isSecretSlotOptional(&whItem.Manifest, "auth_secret") {
		t.Fatalf("webhook-target auth_secret must be optional")
	}
	if !isSecretSlotOptional(&whItem.Manifest, "hmac_secret") {
		t.Fatalf("webhook-target hmac_secret must be optional")
	}
}
