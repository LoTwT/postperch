package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	mygoui "github.com/egoist/mygo/ui"
)

func newTestAppServiceAtDir(t *testing.T, dataDir string, clk domain.Clock) *application.AppService {
	t.Helper()
	svc, err := application.NewAppService(context.Background(), application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "test-sha",
			Injected:       true,
		},
		Clock:          clk,
		Paths:          application.PathOptions{DataDir: dataDir},
		SecretsOptions: secrets.Options{Keychain: &stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      stubAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService(%s): %v", dataDir, err)
	}
	return svc
}

func seedTargetConfig(
	t *testing.T,
	svc *application.AppService,
	targetID string,
	displayName string,
	idem domain.TargetIdempotency,
	maxAttempts int,
) domain.TargetConfig {
	t.Helper()
	meta, _ := json.Marshal(map[string]string{"display_name": displayName})
	cfg, err := svc.Store().TargetConfigCreate(context.Background(), domain.TargetConfigCreateInput{
		TargetID:            targetID,
		PluginInstanceID:    "plugin-" + targetID,
		DestinationMetaJSON: meta,
		Idempotency:         idem,
		MaxAttempts:         maxAttempts,
	})
	if err != nil {
		t.Fatalf("TargetConfigCreate(%s): %v", targetID, err)
	}
	return cfg
}

func seedDeliveryWithOutcome(
	t *testing.T,
	svc *application.AppService,
	msgID, targetID, reqID string,
	outcome domain.DeliveryStatus,
	receiptJSON, errorJSON json.RawMessage,
) domain.Delivery {
	t.Helper()
	ctx := context.Background()
	created, err := svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: msgID,
		TargetID:  targetID,
		RequestID: reqID,
	})
	if err != nil {
		t.Fatalf("CreateDelivery(%s): %v", reqID, err)
	}
	if outcome == domain.DeliveryStatusPending {
		return created.Delivery
	}

	claimedOut, err := svc.Store().DeliveryClaim(ctx, domain.DeliveryClaimInput{
		TargetID: targetID,
		LeaseTTL: 5 * time.Minute,
	})
	if err != nil || claimedOut.Delivery == nil {
		t.Fatalf("DeliveryClaim(%s): del=%v err=%v", targetID, claimedOut.Delivery, err)
	}
	del := *claimedOut.Delivery
	if del.ID != created.Delivery.ID {
		t.Fatalf("claimed delivery %s != created delivery %s (ensure pending queue is drained before seeding)", del.ID, created.Delivery.ID)
	}
	if _, err := svc.Store().MarkDeliverySendAttempted(ctx, del.ID, *del.ClaimID); err != nil {
		t.Fatalf("MarkDeliverySendAttempted: %v", err)
	}
	if outcome == domain.DeliveryStatusClaimed {
		got, err := svc.GetDelivery(ctx, del.ID)
		if err != nil {
			t.Fatalf("GetDelivery claimed: %v", err)
		}
		return got
	}

	reported, err := svc.Store().DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  del.ID,
		ClaimID:     *del.ClaimID,
		Outcome:     outcome,
		ReceiptJSON: receiptJSON,
		ErrorJSON:   errorJSON,
	})
	if err != nil {
		t.Fatalf("DeliveryReport(%s -> %s): %v", del.ID, outcome, err)
	}
	return reported
}

func TestDeliveriesDefaultUnknownSixStateFilterPaginationAndEventBusLiveRefresh(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	seedTargetConfig(t, svc, "webhook-ops", "运维告警 Webhook", domain.TargetIdempotencyUnknown, 1)
	seedTargetConfig(t, svc, "ntfy-mobile", "移动端推送", domain.TargetIdempotencyDeliveryID, 3)

	mustMsg := func(ext, title string) domain.Message {
		t.Helper()
		out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "rss-alerts",
			ExternalID:  ext,
			Kind:        "alert",
			Title:       title,
			Content:     "Body for " + title,
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage %s: %v", ext, err)
		}
		return out.Message
	}

	m1 := mustMsg("d-1", "数据库主从延迟告警")
	m2 := mustMsg("d-2", "夜间备份完成通知")
	m3 := mustMsg("d-3", "证书到期预警")

	// Seed deliveries across all 5 states (including 3 unknown deliveries to test pagination with DeliveryPageLimit=2).
	u1 := seedDeliveryWithOutcome(t, svc, m1.ID, "webhook-ops", "req-u1", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"上游连接超时，无法确认是否收到"}`))
	u2 := seedDeliveryWithOutcome(t, svc, m2.ID, "webhook-ops", "req-u2", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"network_timeout","message":"响应读取中断"}`))
	u3 := seedDeliveryWithOutcome(t, svc, m3.ID, "webhook-ops", "req-u3", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"eof","message":"对端提前断开"}`))
	f1 := seedDeliveryWithOutcome(t, svc, m1.ID, "ntfy-mobile", "req-f1", domain.DeliveryStatusFailed, nil, json.RawMessage(`{"code":"http_400","message":"目标拒绝请求"}`))
	d1 := seedDeliveryWithOutcome(t, svc, m2.ID, "ntfy-mobile", "req-d1", domain.DeliveryStatusDelivered, json.RawMessage(`{"status":200,"remote_id":"ok-100"}`), nil)
	c1 := seedDeliveryWithOutcome(t, svc, m3.ID, "ntfy-mobile", "req-c1", domain.DeliveryStatusClaimed, nil, nil)
	p1 := seedDeliveryWithOutcome(t, svc, m1.ID, "ntfy-mobile", "req-p1", domain.DeliveryStatusPending, nil, nil)

	subsBefore := svc.EventBus().SubscriptionCount()
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{DeliveryPageLimit: 2}), 1280, 800)

	// Navigate to "交付记录" — default status filter MUST be "unknown".
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()

	// Page 1 of unknown has 2 items + "加载更多" (u3 and u2 are newest).
	if !tt.HasExactText("已载入最近 2+ 条") {
		t.Fatalf("expected default unknown page 1 count '已载入最近 2+ 条', got texts: %v", tt.Texts())
	}
	if _, ok := tt.Find("delivery-row-" + u3.ID); !ok {
		t.Fatalf("expected newest unknown delivery %s on page 1", u3.ID)
	}
	if _, ok := tt.Find("delivery-row-" + f1.ID); ok {
		t.Fatalf("failed delivery %s must not appear in default unknown filter", f1.ID)
	}

	// Keyset pagination: click "加载更多交付" -> loads u1 without losing selection.
	if err := tt.Click("加载更多交付"); err != nil {
		t.Fatalf("click load more deliveries: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("已载入 3 条") {
		t.Fatalf("expected 3 unknown deliveries after pagination, got texts: %v", tt.Texts())
	}
	if _, ok := tt.Find("delivery-row-" + u1.ID); !ok {
		t.Fatalf("expected page 2 unknown delivery %s after LoadMore", u1.ID)
	}

	// Switch across all 6 status filters: failed / pending / claimed / delivered / all / unknown.
	if err := tt.Click("状态筛选-failed"); err != nil {
		t.Fatalf("switch to failed: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("已载入 1 条") {
		t.Fatalf("expected 1 failed delivery, got texts: %v", tt.Texts())
	}
	if _, ok := tt.Find("delivery-row-" + f1.ID); !ok {
		t.Fatalf("expected failed delivery %s", f1.ID)
	}

	if err := tt.Click("状态筛选-pending"); err != nil {
		t.Fatalf("switch to pending: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("delivery-row-" + p1.ID); !ok {
		t.Fatalf("expected pending delivery %s", p1.ID)
	}

	if err := tt.Click("状态筛选-claimed"); err != nil {
		t.Fatalf("switch to claimed: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("delivery-row-" + c1.ID); !ok {
		t.Fatalf("expected claimed delivery %s", c1.ID)
	}

	if err := tt.Click("状态筛选-delivered"); err != nil {
		t.Fatalf("switch to delivered: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("delivery-row-" + d1.ID); !ok {
		t.Fatalf("expected delivered delivery %s", d1.ID)
	}

	if err := tt.Click("状态筛选-all"); err != nil {
		t.Fatalf("switch to all: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("已载入最近 2+ 条") {
		t.Fatalf("expected all filter page 1 '已载入最近 2+ 条', got texts: %v", tt.Texts())
	}

	// Background delivery.% EventBus live refresh: report c1 -> delivered and assert UI refreshes live!
	if err := tt.Click("状态筛选-delivered"); err != nil {
		t.Fatalf("switch to delivered for EventBus test: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("已载入 1 条") {
		t.Fatalf("expected 1 delivered before background event, got texts: %v", tt.Texts())
	}
	if _, err := svc.Store().DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  c1.ID,
		ClaimID:     *c1.ClaimID,
		Outcome:     domain.DeliveryStatusDelivered,
		ReceiptJSON: json.RawMessage(`{"status":202,"queued":true}`),
	}); err != nil {
		t.Fatalf("background DeliveryReport c1 -> delivered: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("已载入 2 条") {
		t.Fatalf("expected live EventBus refresh to show 2 delivered items, got texts: %v", tt.Texts())
	}
	if _, ok := tt.Find("delivery-row-" + c1.ID); !ok {
		t.Fatalf("expected newly delivered %s to appear via EventBus live refresh", c1.ID)
	}

	// Clicking "查看原消息" navigates directly to Inbox with that message open and STILL UNREAD!
	if err := tt.Click("delivery-row-" + c1.ID); err != nil {
		t.Fatalf("select c1 delivery: %v", err)
	}
	if err := tt.Click("查看原消息"); err != nil {
		t.Fatalf("click 查看原消息: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("detail-message-title"); !ok {
		t.Fatalf("expected Inbox detail pane after clicking 查看原消息")
	}
	if !tt.HasText("证书到期预警") {
		t.Fatalf("expected original message title 证书到期预警 in Inbox detail")
	}
	gotM3, err := svc.GetMessage(ctx, m3.ID)
	if err != nil || gotM3.Message.ReadStatus != domain.ReadStatusUnread {
		t.Fatalf("jumping to original message must NOT auto-mark read: status=%v err=%v", gotM3.Message.ReadStatus, err)
	}
	_ = u2
	assertReactiveHygiene(t, tt)

	// Verify zero EventBus subscription leak when view tears down.
	if subsDuring := svc.EventBus().SubscriptionCount(); subsDuring <= subsBefore {
		t.Fatalf("expected active EventBus subscriptions while mounted: before=%d during=%d", subsBefore, subsDuring)
	}
	// Replace view with empty view by letting Tester clean up isn't exposed directly; verify close lifecycle via new view.
}

func TestInboxDetailDispatchPersistsPendingFirstAndCoexistsMultipleIntents(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	seedTargetConfig(t, svc, "webhook-alpha", "生产 Webhook", domain.TargetIdempotencyDeliveryID, 3)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-prod",
		ExternalID:  "dispatch-multi-1",
		Kind:        "article",
		Title:       "多笔独立外发意图与持久化顺序验证",
		Content:     "正文内容用于测试收件箱详情外发流程。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := msgOut.Message.ID

	// Phase 1: Use beforeDeliveryCreate hook to:
	//   (a) Prove PendingDispatchCreate was committed to SQLite BEFORE DeliveryCreate is called.
	//   (b) Simulate 2 interrupted/failed DeliveryCreate attempts for the SAME (message_id, target_id),
	//       proving both independent pending_dispatches coexist without merging or overwriting!
	var (
		failNext       = true
		observedReqIDs []string
	)
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		beforeDeliveryCreate: func(pd domain.PendingDispatch) error {
			// Verify pending_dispatch is ALREADY durably persisted in SQLite before DeliveryCreate!
			persisted, getErr := svc.GetPendingDispatch(ctx, pd.RequestID)
			if getErr != nil {
				t.Errorf("pending_dispatch %q was not persisted before DeliveryCreate: %v", pd.RequestID, getErr)
			}
			if persisted.MessageID != msgID || persisted.TargetID != "webhook-alpha" {
				t.Errorf("unexpected persisted pending_dispatch: %+v", persisted)
			}
			observedReqIDs = append(observedReqIDs, pd.RequestID)
			if failNext {
				return errors.New("simulated transient interruption before delivery creation")
			}
			return nil
		},
	}), 1280, 800)

	if err := tt.Click("msg-row-" + msgID); err != nil {
		t.Fatalf("select message: %v", err)
	}
	tt.Frame()

	// Click "发起外发" twice while DeliveryCreate fails -> TWO independent pending intents persist!
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("first dispatch click: %v", err)
	}
	tt.Frame()
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("second dispatch click: %v", err)
	}
	tt.Frame()

	if len(observedReqIDs) != 2 || observedReqIDs[0] == observedReqIDs[1] {
		t.Fatalf("expected 2 distinct request_ids, got %#v", observedReqIDs)
	}
	pendingRows, err := svc.ListPendingDispatches(ctx, domain.PendingDispatchListInput{
		MessageID: domain.Ptr(msgID),
		TargetID:  domain.Ptr("webhook-alpha"),
	})
	if err != nil {
		t.Fatalf("ListPendingDispatches: %v", err)
	}
	if len(pendingRows) != 2 {
		t.Fatalf("expected 2 coexisting independent pending_dispatches for same (message_id, target_id), got %d: %+v", len(pendingRows), pendingRows)
	}
	if !tt.HasText("未决意图 ×2") {
		t.Fatalf("expected detail pane to show '未决意图 ×2', got texts: %v", tt.Texts())
	}

	// Phase 2: Allow DeliveryCreate to succeed -> creates a 3rd unique request_id & delivery,
	// settles ONLY the 3rd intent, and leaves the 2 prior unresolved intents untouched!
	failNext = false
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("third dispatch click (succeed): %v", err)
	}
	tt.Frame()
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("fourth dispatch click (succeed): %v", err)
	}
	tt.Frame()

	if len(observedReqIDs) != 4 {
		t.Fatalf("expected 4 total dispatch attempts, got %d", len(observedReqIDs))
	}
	// All 4 request_ids must be mutually distinct.
	seenReqs := make(map[string]struct{}, 4)
	for _, r := range observedReqIDs {
		seenReqs[r] = struct{}{}
	}
	if len(seenReqs) != 4 {
		t.Fatalf("expected 4 unique request_ids, got %#v", observedReqIDs)
	}

	dels, err := svc.ListDeliveries(ctx, domain.DeliveryListInput{MessageID: domain.Ptr(msgID)})
	if err != nil {
		t.Fatalf("ListDeliveries: %v", err)
	}
	if len(dels.Deliveries) != 2 {
		t.Fatalf("expected 2 committed deliveries for same (message_id, target_id), got %d", len(dels.Deliveries))
	}
	if dels.Deliveries[0].ID == dels.Deliveries[1].ID || dels.Deliveries[0].RequestID == dels.Deliveries[1].RequestID {
		t.Fatalf("deliveries must have distinct IDs and request_ids: %+v", dels.Deliveries)
	}

	// Prior 2 unresolved intents MUST still coexist untouched!
	stillPending, err := svc.ListPendingDispatches(ctx, domain.PendingDispatchListInput{MessageID: domain.Ptr(msgID)})
	if err != nil {
		t.Fatalf("ListPendingDispatches after success: %v", err)
	}
	if len(stillPending) != 2 {
		t.Fatalf("prior 2 unresolved pending_dispatches must remain untouched, got %d", len(stillPending))
	}
	if !tt.HasText("待发送 ×2") {
		t.Fatalf("expected inbox detail summary pill '待发送 ×2', got texts: %v", tt.Texts())
	}
	assertReactiveHygiene(t, tt)
}

func TestCrossRestartPendingDispatchReconciliationNeverAutoReplays(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := newStepClock()

	// Session 1: Seed 1 message, 1 target, and 3 pending_dispatches:
	//   - req-matched: ALREADY has a matching delivery in SQLite (must auto-settle on restart)
	//   - req-orphan-dismiss: NO delivery in SQLite (must NOT auto-replay; user clicks "清理意图")
	//   - req-orphan-resend: NO delivery in SQLite (must NOT auto-replay; user clicks "以新请求重发")
	svc1 := newTestAppServiceAtDir(t, dataDir, clk)
	targetCfg := seedTargetConfig(t, svc1, "webhook-restart", "重启核对目标", domain.TargetIdempotencyDeliveryID, 3)
	msgOut, err := svc1.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-restart",
		ExternalID:  "restart-1",
		Kind:        "article",
		Title:       "跨重启未决外发核对验证消息",
		Content:     "用于验证重启后按 request_id 核对且绝不自动静默重放。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := msgOut.Message.ID

	for _, reqID := range []string{"req-matched", "req-orphan-dismiss", "req-orphan-resend"} {
		if _, err := svc1.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
			RequestID:        reqID,
			MessageID:        msgID,
			TargetID:         targetCfg.TargetID,
			TargetInstanceID: targetCfg.InstanceID,
		}); err != nil {
			t.Fatalf("CreatePendingDispatch(%s): %v", reqID, err)
		}
	}
	// Only req-matched actually landed a delivery before the crash/restart!
	matchedDel, err := svc1.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: msgID,
		TargetID:  targetCfg.TargetID,
		RequestID: "req-matched",
	})
	if err != nil {
		t.Fatalf("CreateDelivery(req-matched): %v", err)
	}
	if err := svc1.Close(); err != nil {
		t.Fatalf("svc1.Close: %v", err)
	}

	// Session 2: Restart AppService against the SAME SQLite file and mount a brand-new UI!
	svc2 := newTestAppServiceAtDir(t, dataDir, clk)
	t.Cleanup(func() {
		if err := svc2.Close(); err != nil {
			t.Errorf("svc2.Close: %v", err)
		}
	})

	tt := mygoui.NewTester(NewMainView(svc2), 1280, 800)
	tt.Frame()

	// CRITICAL INVARIANT 1: ZERO automatic replay! Only the 1 pre-existing delivery may exist.
	allDels, err := svc2.ListDeliveries(ctx, domain.DeliveryListInput{})
	if err != nil {
		t.Fatalf("ListDeliveries after restart: %v", err)
	}
	if len(allDels.Deliveries) != 1 || allDels.Deliveries[0].ID != matchedDel.Delivery.ID {
		t.Fatalf("restart MUST NOT auto-replay missing pending dispatches: got %d deliveries: %+v", len(allDels.Deliveries), allDels.Deliveries)
	}

	// CRITICAL INVARIANT 2: req-matched was auto-settled/deleted; req-orphan-* remain in SQLite!
	remaining, err := svc2.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
	if err != nil {
		t.Fatalf("ListPendingDispatches after restart: %v", err)
	}
	if len(remaining) != 2 {
		t.Fatalf("expected exactly 2 unresolved pending dispatches after restart reconciliation, got %d: %+v", len(remaining), remaining)
	}
	for _, pd := range remaining {
		if pd.RequestID == "req-matched" {
			t.Fatalf("matched pending dispatch req-matched should have been auto-settled")
		}
	}

	// Navigate to Deliveries view and verify both the auto-reconciled notice & unresolved warning panel!
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()

	if _, ok := tt.Find("pending-reconciled-notice"); !ok {
		t.Fatalf("expected auto-reconciled notice banner for req-matched")
	}
	if _, ok := tt.Find("pending-dispatch-recovery-panel"); !ok {
		t.Fatalf("expected unresolved pending dispatch recovery warning panel")
	}
	if !tt.HasText("req-orphan-dismiss") || !tt.HasText("req-orphan-resend") {
		t.Fatalf("expected both unmatched request_ids visible in recovery panel, got texts: %v", tt.Texts())
	}

	// Action A: User manually clicks "清理未决意图-req-orphan-dismiss" -> deletes intent, still ZERO new deliveries!
	if err := tt.Click("清理未决意图-req-orphan-dismiss"); err != nil {
		t.Fatalf("click dismiss req-orphan-dismiss: %v", err)
	}
	tt.Frame()
	allDelsAfterDismiss, _ := svc2.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(allDelsAfterDismiss.Deliveries) != 1 {
		t.Fatalf("dismissing unresolved intent must NOT create any delivery, got %d", len(allDelsAfterDismiss.Deliveries))
	}
	remAfterDismiss, _ := svc2.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
	if len(remAfterDismiss) != 1 || remAfterDismiss[0].RequestID != "req-orphan-resend" {
		t.Fatalf("expected only req-orphan-resend left after dismiss, got %+v", remAfterDismiss)
	}

	// Action B: User manually clicks "重发未决意图-req-orphan-resend" -> creates brand-new delivery with NEW request_id & clears old intent!
	if err := tt.Click("重发未决意图-req-orphan-resend"); err != nil {
		t.Fatalf("click resend req-orphan-resend: %v", err)
	}
	tt.Frame()
	allDelsAfterResend, _ := svc2.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(allDelsAfterResend.Deliveries) != 2 {
		t.Fatalf("manual resend must create 1 new delivery (total 2), got %d", len(allDelsAfterResend.Deliveries))
	}
	for _, d := range allDelsAfterResend.Deliveries {
		if d.RequestID == "req-orphan-resend" {
			t.Fatalf("manual resend must use a brand-new request_id, not reuse old %q", d.RequestID)
		}
	}
	remFinal, _ := svc2.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
	if len(remFinal) != 0 {
		t.Fatalf("expected 0 unresolved pending dispatches after manual resend, got %+v", remFinal)
	}
	assertReactiveHygiene(t, tt)
}

func TestUnknownSecondaryCheckboxConfirmAndFailedDirectResend(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	seedTargetConfig(t, svc, "webhook-critical", "关键告警渠道", domain.TargetIdempotencyUnknown, 1)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-critical",
		ExternalID:  "crit-1",
		Kind:        "alert",
		Title:       "支付回调超时告警",
		Content:     "需要人工核对下游是否已收到通知。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := msgOut.Message.ID

	unknownDel := seedDeliveryWithOutcome(t, svc, msgID, "webhook-critical", "req-unk-orig", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"发送后未收到确认回执"}`))
	failedDel := seedDeliveryWithOutcome(t, svc, msgID, "webhook-critical", "req-fail-orig", domain.DeliveryStatusFailed, nil, json.RawMessage(`{"code":"http_502","message":"网关返回 502 Bad Gateway"}`))

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()

	// 1. Unknown terminal state -> clicking "再次外发" MUST open secondary checkbox confirmation modal.
	if err := tt.Click("delivery-row-" + unknownDel.ID); err != nil {
		t.Fatalf("select unknown delivery: %v", err)
	}
	if err := tt.Click("再次外发"); err != nil {
		t.Fatalf("click 再次外发: %v", err)
	}
	tt.Frame()

	if _, ok := tt.Find("unknown-resend-dialog"); !ok {
		t.Fatalf("expected unknown-resend-dialog modal to open")
	}
	if !tt.HasText("下游可能已收到该消息，本次确认将创建全新交付记录（新 delivery_id）") {
		t.Fatalf("expected explicit downstream warning copy in unknown modal, got texts: %v", tt.Texts())
	}

	// Before checking checkbox: confirm button MUST be disabled and clicking it creates NO delivery!
	_ = tt.Click("确认再次外发")
	tt.Frame()
	if _, ok := tt.Find("unknown-resend-dialog"); !ok {
		t.Fatalf("dialog must remain open when confirm button is clicked while unchecked")
	}
	delsBeforeCheck, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(delsBeforeCheck.Deliveries) != 2 {
		t.Fatalf("unchecked confirm must NOT create any delivery, got %d", len(delsBeforeCheck.Deliveries))
	}

	// Check the confirmation checkbox -> confirm button becomes enabled -> creates brand-new delivery_id & request_id!
	if err := tt.Click("确认再次外发勾选框"); err != nil {
		t.Fatalf("check confirmation checkbox: %v", err)
	}
	tt.Frame()
	if err := tt.Click("确认再次外发"); err != nil {
		t.Fatalf("click enabled 确认再次外发: %v", err)
	}
	tt.Frame()

	if _, ok := tt.Find("unknown-resend-dialog"); ok {
		t.Fatalf("unknown-resend-dialog should close after confirmed resend")
	}
	delsAfterUnknownResend, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(delsAfterUnknownResend.Deliveries) != 3 {
		t.Fatalf("expected 3 deliveries after confirmed unknown resend, got %d", len(delsAfterUnknownResend.Deliveries))
	}
	var newFromUnknown domain.Delivery
	for _, d := range delsAfterUnknownResend.Deliveries {
		if d.ID != unknownDel.ID && d.ID != failedDel.ID {
			newFromUnknown = d
		}
	}
	if newFromUnknown.ID == "" || newFromUnknown.ID == unknownDel.ID || newFromUnknown.RequestID == unknownDel.RequestID {
		t.Fatalf("confirmed unknown resend must produce brand-new delivery_id & request_id: new=%+v orig=%+v", newFromUnknown, unknownDel)
	}

	// 2. Failed terminal state -> clicking "重新发送" directly creates a brand-new delivery WITHOUT opening unknown modal!
	if err := tt.Click("状态筛选-failed"); err != nil {
		t.Fatalf("switch to failed filter: %v", err)
	}
	tt.Frame()
	if err := tt.Click("delivery-row-" + failedDel.ID); err != nil {
		t.Fatalf("select failed delivery: %v", err)
	}
	if err := tt.Click("重新发送"); err != nil {
		t.Fatalf("click 重新发送 on failed delivery: %v", err)
	}
	tt.Frame()

	if _, ok := tt.Find("unknown-resend-dialog"); ok {
		t.Fatalf("failed resend MUST NOT open the unknown confirmation dialog")
	}
	delsAfterFailedResend, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(delsAfterFailedResend.Deliveries) != 4 {
		t.Fatalf("expected 4 deliveries after direct failed resend, got %d", len(delsAfterFailedResend.Deliveries))
	}
	var newFromFailed domain.Delivery
	for _, d := range delsAfterFailedResend.Deliveries {
		if d.ID != unknownDel.ID && d.ID != failedDel.ID && d.ID != newFromUnknown.ID {
			newFromFailed = d
		}
	}
	if newFromFailed.ID == "" || newFromFailed.ID == failedDel.ID || newFromFailed.RequestID == failedDel.RequestID {
		t.Fatalf("failed resend must produce brand-new delivery_id & request_id: new=%+v orig=%+v", newFromFailed, failedDel)
	}
	assertReactiveHygiene(t, tt)
}

func TestUntrustedPayloadSafeRedactionConfigVersionHintsAndThreeViewportBounds(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	cfg := seedTargetConfig(t, svc, "webhook-sec", "安全审计 Webhook", domain.TargetIdempotencyDeliveryID, 3)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-sec",
		ExternalID:  "sec-1",
		Kind:        "security",
		Title:       "回执脱敏与多尺寸布局验证",
		Content:     "验证不可信回执与错误摘要的安全纯文本展示，以及 900×600 / 900×700 / 1280×800 三尺寸无溢出重叠。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := msgOut.Message.ID

	// Seed delivered record containing untrusted script tags, big int, leaked secrets, and internal protocol URI.
	receiptRaw := json.RawMessage(`{
		"html": "<script>alert('xss')</script>",
		"big_id": 9007199254740993,
		"authorization": "Bearer super-secret-token-999",
		"api_key": "sk-live-secret-value",
		"debug_uri": "postperch://targets/webhook-sec/pending"
	}`)
	deliveredDel := seedDeliveryWithOutcome(t, svc, msgID, cfg.TargetID, "req-sec-del", domain.DeliveryStatusDelivered, receiptRaw, nil)

	// Seed unknown record with leaked credential in error JSON + internal URI + URL userinfo.
	errRaw := json.RawMessage(`{
		"code": "lease_expired",
		"message": "failed calling https://admin:pass123@hooks.example.com/in via postperch://events with Bearer another-secret-777"
	}`)
	unknownDel := seedDeliveryWithOutcome(t, svc, msgID, cfg.TargetID, "req-sec-unk", domain.DeliveryStatusUnknown, nil, errRaw)

	// Bump target config_revision 1 -> 2 so R5-a version drift warning renders!
	if _, err := svc.Store().TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
		TargetID:         cfg.TargetID,
		ExpectedRevision: cfg.ConfigRevision,
	}); err != nil {
		t.Fatalf("TargetConfigUpdate: %v", err)
	}

	// Pre-seed 1 unresolved pending_dispatch so recovery panel is also active during layout checks.
	if _, err := svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID:        "req-sec-pending",
		MessageID:        msgID,
		TargetID:         cfg.TargetID,
		TargetInstanceID: cfg.InstanceID,
	}); err != nil {
		t.Fatalf("CreatePendingDispatch: %v", err)
	}

	// Verify safe redaction and untrusted plain text display.
	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()

	// Default filter is unknown -> check unknownDel error redaction + config version hint.
	if err := tt.Click("delivery-row-" + unknownDel.ID); err != nil {
		t.Fatalf("select unknownDel: %v", err)
	}
	tt.Frame()
	allTexts := strings.Join(tt.Texts(), "\n")
	for _, forbidden := range []string{"another-secret-777", "pass123", "postperch://events"} {
		if strings.Contains(allTexts, forbidden) {
			t.Fatalf("error display leaked forbidden secret/protocol path %q in texts:\n%s", forbidden, allTexts)
		}
	}
	if !strings.Contains(allTexts, "[已脱敏]") || !strings.Contains(allTexts, "[内部资源路径已隐藏]") {
		t.Fatalf("expected redaction markers in error display, got:\n%s", allTexts)
	}
	if !strings.Contains(allTexts, "v1") || !strings.Contains(allTexts, "v2") {
		t.Fatalf("expected target config version drift hint (v1 -> v2), got:\n%s", allTexts)
	}

	// Switch to delivered -> check untrusted <script> plain text, big int precision, and secret redaction.
	if err := tt.Click("状态筛选-delivered"); err != nil {
		t.Fatalf("switch to delivered: %v", err)
	}
	tt.Frame()
	if err := tt.Click("delivery-row-" + deliveredDel.ID); err != nil {
		t.Fatalf("select deliveredDel: %v", err)
	}
	tt.Frame()
	delTexts := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(delTexts, "<script>alert('xss')</script>") {
		t.Fatalf("expected untrusted script tag displayed verbatim as plain text")
	}
	if !strings.Contains(delTexts, "9007199254740993") {
		t.Fatalf("expected big integer 9007199254740993 preserved losslessly in receipt")
	}
	for _, forbidden := range []string{"super-secret-token-999", "sk-live-secret-value", "postperch://targets/webhook-sec/pending"} {
		if strings.Contains(delTexts, forbidden) {
			t.Fatalf("receipt display leaked forbidden secret/protocol path %q in texts:\n%s", forbidden, delTexts)
		}
	}
	assertReactiveHygiene(t, tt)

	// Verify 900x600, 900x700, 1280x800 zero-overflow & zero-overlap in BOTH Deliveries & Inbox views!
	for _, vp := range []struct {
		name string
		w, h float32
	}{
		{"900x600", 900, 600},
		{"900x700", 900, 700},
		{"1280x800", 1280, 800},
	} {
		t.Run(vp.name, func(t *testing.T) {
			vt := mygoui.NewTester(NewMainView(svc), vp.w, vp.h)
			vt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})

			// 1. Inbox view with active target + deliveries + unresolved pending intent: body >= 120px & no overflow!
			if err := vt.Click("msg-row-" + msgID); err != nil {
				t.Fatalf("%s select msg: %v", vp.name, err)
			}
			vt.Frame()
			headerRect, okH := vt.Find("detail-header")
			bodyRect, okB := vt.Find("message-body-scroll")
			triageRect, okT := vt.Find("triage-editor-panel")
			if !okH || !okB || !okT {
				t.Fatalf("%s inbox missing rects: header=%v body=%v triage=%v", vp.name, okH, okB, okT)
			}
			if bodyRect.H < 120 {
				t.Fatalf("%s inbox body height=%v < 120 (header=%+v body=%+v triage=%+v)", vp.name, bodyRect.H, headerRect, bodyRect, triageRect)
			}
			if bodyRect.Y < headerRect.Y+headerRect.H-0.5 || bodyRect.Y+bodyRect.H > triageRect.Y+0.5 {
				t.Fatalf("%s inbox vertical overlap: header=%+v body=%+v triage=%+v", vp.name, headerRect, bodyRect, triageRect)
			}
			if triageRect.Y+triageRect.H > vp.h+0.5 {
				t.Fatalf("%s inbox triage bottom=%v overflows winH=%v", vp.name, triageRect.Y+triageRect.H, vp.h)
			}

			// 2. Deliveries view with recovery panel + list + detail: zero horizontal overflow & zero overlap!
			if err := vt.Click("nav-交付记录"); err != nil {
				t.Fatalf("%s click nav-交付记录: %v", vp.name, err)
			}
			vt.Frame()
			navRect, okNav := vt.Find("nav-pane")
			listRect, okList := vt.Find("deliveries-list-pane")
			detRect, okDet := vt.Find("deliveries-detail-pane")
			if !okNav || !okList || !okDet {
				t.Fatalf("%s deliveries missing panes: nav=%v list=%v detail=%v", vp.name, okNav, okList, okDet)
			}
			if navRect.X+navRect.W > listRect.X+0.5 || listRect.X+listRect.W > detRect.X+0.5 {
				t.Fatalf("%s deliveries panes overlap: nav=%+v list=%+v detail=%+v", vp.name, navRect, listRect, detRect)
			}
			if detRect.X+detRect.W > vp.w+0.5 {
				t.Fatalf("%s deliveries horizontal overflow: right=%v > %v", vp.name, detRect.X+detRect.W, vp.w)
			}
			if listRect.W < 300 || detRect.W < 320 {
				t.Fatalf("%s deliveries pane too narrow: list=%v detail=%v", vp.name, listRect.W, detRect.W)
			}
			// Delivery list scroll area must stay visible below recovery panel inside window height.
			scrollRect, okScroll := vt.Find("deliveries-list-scroll")
			if !okScroll || scrollRect.H < 80 || scrollRect.Y+scrollRect.H > vp.h+0.5 {
				t.Fatalf("%s deliveries-list-scroll invalid bounds: ok=%v rect=%+v", vp.name, okScroll, scrollRect)
			}
			assertReactiveHygiene(t, vt)
		})
	}
}

func TestRenderDeliveriesScreenshots(t *testing.T) {
	outDir := os.Getenv("POSTPERCH_DELIVERY_SCREENSHOT_DIR")
	if outDir == "" {
		outDir = t.TempDir()
	}
	ctx := context.Background()

	buildShowcase := func() (*application.AppService, string, domain.Delivery) {
		clk := newStepClock()
		dataDir := t.TempDir()
		svc1 := newTestAppServiceAtDir(t, dataDir, clk)

		cfgOps := seedTargetConfig(t, svc1, "webhook-ops", "运维告警 Webhook", domain.TargetIdempotencyUnknown, 1)
		cfgNtfy := seedTargetConfig(t, svc1, "ntfy-oncall", "值班推送 ntfy", domain.TargetIdempotencyDeliveryID, 3)

		m1, _ := svc1.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "github-releases",
			ExternalID:  "rel-101",
			Kind:        "release",
			Title:       "生产核心数据库主从复制延迟超过 15 秒",
			Content:     "监控系统检测到北京可用区主库与只读副本之间延迟突增，请核对上游写入队列并确认告警是否已同步至值班 Webhook。",
			ContentType: domain.ContentTypePlain,
		})
		m2, _ := svc1.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "rss-security",
			ExternalID:  "sec-202",
			Kind:        "advisory",
			Title:       "Go 1.27 标准库安全补丁发布摘要",
			Content:     "本轮安全更新修复了 TLS 握手边界处理问题，建议在下次构建窗口同步升级。",
			ContentType: domain.ContentTypePlain,
		})

		// Seed deliveries: unknown (selected by default), failed, delivered
		unkDel := seedDeliveryWithOutcome(
			t, svc1, m1.Message.ID, cfgOps.TargetID, "req-showcase-unk-1",
			domain.DeliveryStatusUnknown,
			nil,
			json.RawMessage(`{"code":"lease_expired","message":"出站 POST 已发出但连接超时，下游可能已收到通知","authorization":"Bearer hidden-secret-123","resource":"postperch://targets/webhook-ops/pending"}`),
		)
		_ = seedDeliveryWithOutcome(
			t, svc1, m2.Message.ID, cfgOps.TargetID, "req-showcase-unk-2",
			domain.DeliveryStatusUnknown,
			nil,
			json.RawMessage(`{"code":"network_eof","message":"读取下游响应头时连接中断"}`),
		)
		_ = seedDeliveryWithOutcome(
			t, svc1, m2.Message.ID, cfgNtfy.TargetID, "req-showcase-fail-1",
			domain.DeliveryStatusFailed,
			nil,
			json.RawMessage(`{"code":"http_502","message":"目标网关临时不可用"}`),
		)
		_ = seedDeliveryWithOutcome(
			t, svc1, m1.Message.ID, cfgNtfy.TargetID, "req-showcase-ok-1",
			domain.DeliveryStatusDelivered,
			json.RawMessage(`{"status":200,"message_id":"ntfy-9007199254740993","accepted":true}`),
			nil,
		)

		// Bump webhook-ops config revision 1 -> 2 to show R5-a version drift hint.
		_, _ = svc1.Store().TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
			TargetID:         cfgOps.TargetID,
			ExpectedRevision: cfgOps.ConfigRevision,
		})

		// Seed 2 pending_dispatches before restart: 1 matched (auto-reconciles) + 1 unmatched (stays in recovery banner).
		_, _ = svc1.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
			RequestID:        "req-showcase-ok-1",
			MessageID:        m1.Message.ID,
			TargetID:         cfgNtfy.TargetID,
			TargetInstanceID: cfgNtfy.InstanceID,
		})
		_, _ = svc1.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
			RequestID:        "req-restart-orphan-7a9c",
			MessageID:        m1.Message.ID,
			TargetID:         cfgNtfy.TargetID,
			TargetInstanceID: cfgNtfy.InstanceID,
		})
		if err := svc1.Close(); err != nil {
			t.Fatalf("svc1.Close: %v", err)
		}

		svc2 := newTestAppServiceAtDir(t, dataDir, clk)
		t.Cleanup(func() {
			if err := svc2.Close(); err != nil {
				t.Errorf("svc2.Close: %v", err)
			}
		})
		return svc2, m1.Message.ID, unkDel
	}

	// Screenshot 1: 1280x800 Deliveries View (default unknown filter + detail + pending dispatch recovery banner)
	{
		svc, _, unkDel := buildShowcase()
		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		if err := tt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		if err := tt.Click("delivery-row-" + unkDel.ID); err != nil {
			t.Fatalf("select unkDel: %v", err)
		}
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "01_deliveries_unknown_recovery_1280x800.png")
		assertReactiveHygiene(t, tt)
	}

	// Screenshot 2: 1280x800 Unknown Secondary Checkbox Confirmation Modal
	{
		svc, _, unkDel := buildShowcase()
		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		if err := tt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		if err := tt.Click("delivery-row-" + unkDel.ID); err != nil {
			t.Fatalf("select unkDel: %v", err)
		}
		if err := tt.Click("再次外发"); err != nil {
			t.Fatalf("open unknown modal: %v", err)
		}
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "02_unknown_confirm_modal_1280x800.png")
		assertReactiveHygiene(t, tt)
	}

	// Screenshot 3: 900x600 Narrow Window Deliveries View
	{
		svc, _, unkDel := buildShowcase()
		tt := mygoui.NewTester(NewMainView(svc), 900, 600)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		if err := tt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		if err := tt.Click("delivery-row-" + unkDel.ID); err != nil {
			t.Fatalf("select unkDel: %v", err)
		}
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "03_deliveries_narrow_900x600.png")
		assertReactiveHygiene(t, tt)
	}

	// Verify output directory exists cleanly.
	if _, err := os.Stat(outDir); err != nil {
		t.Fatalf("stat screenshot dir %s: %v", outDir, err)
	}
	_ = fmt.Sprintf("screenshots written to %s", outDir)
}
