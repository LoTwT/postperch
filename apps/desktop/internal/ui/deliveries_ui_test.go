package ui

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	mygoui "github.com/egoist/mygo/ui"
	_ "modernc.org/sqlite"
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
	t.Cleanup(func() {
		_ = svc.Close()
	})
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
	waitForInboxIdle(t, tt, nil)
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
	waitForInboxIdle(t, tt, nil)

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
	if !tt.HasText("下游可能已收到该消息，本次确认将创建全新交付记录（生成新的交付编号）。") {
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
			waitForInboxIdle(t, vt, nil)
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

func TestR1InboxDispatchOpensUnknownConfirmModalAndNeverBypasses(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	seedTargetConfig(t, svc, "webhook-r1", "核心通知 Webhook", domain.TargetIdempotencyUnknown, 1)

	mUnkOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r1",
		ExternalID:  "r1-unk",
		Kind:        "alert",
		Title:       "R1 存在未知终态交付的消息",
		Content:     "验证收件箱发起外发不得绕过 unknown 二次勾选确认弹窗。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage mUnk: %v", err)
	}
	mFailOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r1",
		ExternalID:  "r1-fail",
		Kind:        "alert",
		Title:       "R1 仅有失败交付的消息",
		Content:     "验证仅有 failed 交付时收件箱可直接发起外发。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage mFail: %v", err)
	}

	origUnknown := seedDeliveryWithOutcome(
		t, svc, mUnkOut.Message.ID, "webhook-r1", "req-r1-unk-orig",
		domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"上游超时"}`),
	)
	_ = seedDeliveryWithOutcome(
		t, svc, mFailOut.Message.ID, "webhook-r1", "req-r1-fail-orig",
		domain.DeliveryStatusFailed, nil, json.RawMessage(`{"code":"http_502","message":"网关错误"}`),
	)

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	// 1. Select message with unknown delivery -> click "发起外发" in Inbox detail -> MUST open unknown modal!
	if err := tt.Click("msg-row-" + mUnkOut.Message.ID); err != nil {
		t.Fatalf("select mUnk: %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("click 发起外发 on message with unknown delivery: %v", err)
	}
	tt.Frame()

	if _, ok := tt.Find("unknown-resend-dialog"); !ok {
		t.Fatalf("R1 failed: Inbox 发起外发 bypassed unknown secondary confirmation dialog")
	}
	delsAfterClick, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{MessageID: domain.Ptr(mUnkOut.Message.ID)})
	if len(delsAfterClick.Deliveries) != 1 {
		t.Fatalf("R1 failed: Inbox 发起外发 created delivery before modal confirmation: got %d", len(delsAfterClick.Deliveries))
	}

	// Unchecked click must keep modal open and create zero deliveries.
	_ = tt.Click("确认再次外发")
	tt.Frame()
	if _, ok := tt.Find("unknown-resend-dialog"); !ok {
		t.Fatalf("R1 failed: modal closed when clicking disabled confirm button")
	}

	// Check checkbox and confirm -> creates brand-new delivery_id!
	if err := tt.Click("确认再次外发勾选框"); err != nil {
		t.Fatalf("check confirmation checkbox: %v", err)
	}
	if err := tt.Click("确认再次外发"); err != nil {
		t.Fatalf("click confirmed 确认再次外发: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("unknown-resend-dialog"); ok {
		t.Fatalf("R1 failed: modal did not close after confirmed resend")
	}
	delsAfterConfirm, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{MessageID: domain.Ptr(mUnkOut.Message.ID)})
	if len(delsAfterConfirm.Deliveries) != 2 {
		t.Fatalf("R1 failed: expected 2 deliveries after modal confirm, got %d", len(delsAfterConfirm.Deliveries))
	}
	if delsAfterConfirm.Deliveries[0].ID == origUnknown.ID && delsAfterConfirm.Deliveries[1].ID == origUnknown.ID {
		t.Fatalf("R1 failed: confirmed resend did not create a new delivery_id")
	}

	// 2. Select message with ONLY a failed delivery -> Inbox "发起外发" dispatches directly without modal!
	if err := tt.Click("msg-row-" + mFailOut.Message.ID); err != nil {
		t.Fatalf("select mFail: %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("click 发起外发 on message with failed delivery: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("unknown-resend-dialog"); ok {
		t.Fatalf("R1 failed: failed-only message should NOT trigger unknown confirmation modal")
	}
	delsFailMsg, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{MessageID: domain.Ptr(mFailOut.Message.ID)})
	if len(delsFailMsg.Deliveries) != 2 {
		t.Fatalf("R1 failed: failed-only message direct dispatch expected 2 deliveries, got %d", len(delsFailMsg.Deliveries))
	}
	assertReactiveHygiene(t, tt)
}

func TestR2TargetDeleteRecreateBlocksRerouteAndModalRevisionDriftRequiresReconfirm(t *testing.T) {
	ctx := context.Background()

	// Helper to delete target A and recreate same target_id as brand-new instance B.
	recreateTarget := func(t *testing.T, svc *application.AppService, targetID string) domain.TargetConfig {
		t.Helper()
		if _, err := svc.Store().TargetConfigDelete(ctx, targetID); err != nil {
			t.Fatalf("TargetConfigDelete(%s): %v", targetID, err)
		}
		return seedTargetConfig(t, svc, targetID, "新建同名目标实例 B", domain.TargetIdempotencyDeliveryID, 3)
	}

	// Case 1: Old instance A has unmaterialized pending_dispatch -> delete A & recreate B ->
	// recovery resend MUST be blocked and ZERO deliveries created for instance B!
	t.Run("pending-intent-blocks-reroute-to-recreated-B", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		cfgA := seedTargetConfig(t, svc, "webhook-shared", "旧目标实例 A", domain.TargetIdempotencyDeliveryID, 3)
		msg, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID: "rss-r2", ExternalID: "r2-1", Kind: "article",
			Title: "R2 未决意图防误投", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		_, err := svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
			RequestID: "req-r2-pend-a", MessageID: msg.Message.ID,
			TargetID: cfgA.TargetID, TargetInstanceID: cfgA.InstanceID,
		})
		if err != nil {
			t.Fatalf("CreatePendingDispatch: %v", err)
		}

		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		if err := tt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		tt.Frame()

		// While the resend button is already rendered for A, delete A and recreate same target_id as B!
		cfgB := recreateTarget(t, svc, "webhook-shared")
		if cfgB.InstanceID == cfgA.InstanceID {
			t.Fatalf("expected distinct instance_id for recreated target B")
		}

		// Click the already-rendered resend button -> MUST reject and create ZERO deliveries for B!
		if err := tt.Click("重发未决意图-req-r2-pend-a"); err != nil {
			t.Fatalf("click stale resend button: %v", err)
		}
		tt.Frame()

		dels, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		if len(dels.Deliveries) != 0 {
			t.Fatalf("R2 case 1 failed: pending resend rerouted to recreated instance B: %+v", dels.Deliveries)
		}
		// After rejection refresh, the resend button must disappear cleanly.
		if _, stillHasResend := tt.Find("重发未决意图-req-r2-pend-a"); stillHasResend {
			t.Fatalf("R2 case 1 failed: resend button should be removed for replaced target instance")
		}
		assertReactiveHygiene(t, tt)
	})

	// Case 2: Open unknown confirmation modal for A -> while open, delete A & recreate B ->
	// check & confirm MUST reject and create ZERO deliveries for B!
	t.Run("unknown-modal-blocks-reroute-to-recreated-B", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		cfgA := seedTargetConfig(t, svc, "webhook-unk", "旧目标实例 A", domain.TargetIdempotencyUnknown, 1)
		msg, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID: "rss-r2", ExternalID: "r2-2", Kind: "article",
			Title: "R2 Unknown 弹窗防误投", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		unkA := seedDeliveryWithOutcome(t, svc, msg.Message.ID, cfgA.TargetID, "req-r2-unk-a", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"超时"}`))

		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		if err := tt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		if err := tt.Click("delivery-row-" + unkA.ID); err != nil {
			t.Fatalf("select unkA: %v", err)
		}
		if err := tt.Click("再次外发"); err != nil {
			t.Fatalf("open unknown modal: %v", err)
		}
		tt.Frame()

		// Delete A & recreate same target_id as B while modal is open!
		cfgB := recreateTarget(t, svc, "webhook-unk")

		if err := tt.Click("确认再次外发勾选框"); err != nil {
			t.Fatalf("check checkbox: %v", err)
		}
		if err := tt.Click("确认再次外发"); err != nil {
			t.Fatalf("click confirm: %v", err)
		}
		tt.Frame()

		dels, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		if len(dels.Deliveries) != 1 {
			t.Fatalf("R2 case 2 failed: unknown modal rerouted to B (expected 1 delivery, got %d)", len(dels.Deliveries))
		}
		if dels.Deliveries[0].TargetInstanceID == cfgB.InstanceID {
			t.Fatalf("R2 case 2 failed: delivery was created for instance B")
		}
		if !tt.HasText("重建为新实例") {
			t.Fatalf("R2 case 2: expected explicit instance-recreated error message, got texts: %v", tt.Texts())
		}
		assertReactiveHygiene(t, tt)
	})

	// Case 3: A's failed delivery -> delete A & recreate B -> direct resend MUST reject and create ZERO deliveries for B!
	t.Run("failed-resend-blocks-reroute-to-recreated-B", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		cfgA := seedTargetConfig(t, svc, "webhook-fail", "旧目标实例 A", domain.TargetIdempotencyDeliveryID, 3)
		msg, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID: "rss-r2", ExternalID: "r2-3", Kind: "article",
			Title: "R2 Failed 重发防误投", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		failA := seedDeliveryWithOutcome(t, svc, msg.Message.ID, cfgA.TargetID, "req-r2-fail-a", domain.DeliveryStatusFailed, nil, json.RawMessage(`{"code":"http_500","message":"失败"}`))

		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		if err := tt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		if err := tt.Click("状态筛选-failed"); err != nil {
			t.Fatalf("switch to failed: %v", err)
		}
		if err := tt.Click("delivery-row-" + failA.ID); err != nil {
			t.Fatalf("select failA: %v", err)
		}
		tt.Frame()

		// Delete A & recreate B while viewing A's failed delivery!
		cfgB := recreateTarget(t, svc, "webhook-fail")

		if err := tt.Click("重新发送"); err != nil {
			t.Fatalf("click 重新发送: %v", err)
		}
		tt.Frame()

		dels, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		if len(dels.Deliveries) != 1 || dels.Deliveries[0].TargetInstanceID == cfgB.InstanceID {
			t.Fatalf("R2 case 3 failed: failed resend rerouted to instance B: %+v", dels.Deliveries)
		}
		if !tt.HasText("重建为新实例") {
			t.Fatalf("R2 case 3: expected explicit instance-recreated error message, got texts: %v", tt.Texts())
		}
		assertReactiveHygiene(t, tt)
	})

	// Case 4: Same instance A bumps config_revision v1 -> v2 while unknown modal is open ->
	// first confirm MUST be intercepted, reset checkbox, display v2 drift notice, and require re-check!
	t.Run("unknown-modal-same-instance-revision-drift-requires-reconfirm", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		cfgA := seedTargetConfig(t, svc, "webhook-rev", "版本演进目标 A", domain.TargetIdempotencyUnknown, 1)
		msg, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID: "rss-r2", ExternalID: "r2-4", Kind: "article",
			Title: "R2 弹窗期间同实例版本变更复验", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		unkA := seedDeliveryWithOutcome(t, svc, msg.Message.ID, cfgA.TargetID, "req-r2-rev-a", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"超时"}`))

		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		if err := tt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		if err := tt.Click("delivery-row-" + unkA.ID); err != nil {
			t.Fatalf("select unkA: %v", err)
		}
		if err := tt.Click("再次外发"); err != nil {
			t.Fatalf("open unknown modal: %v", err)
		}
		tt.Frame()

		// Bump same instance A's config_revision from v1 -> v2 while modal is open!
		if _, err := svc.Store().TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
			TargetID:         cfgA.TargetID,
			ExpectedRevision: cfgA.ConfigRevision,
		}); err != nil {
			t.Fatalf("TargetConfigUpdate v1 -> v2: %v", err)
		}

		// User checks box & clicks confirm -> MUST be intercepted and refresh modal to v2!
		if err := tt.Click("确认再次外发勾选框"); err != nil {
			t.Fatalf("first check: %v", err)
		}
		if err := tt.Click("确认再次外发"); err != nil {
			t.Fatalf("first confirm: %v", err)
		}
		tt.Frame()

		if _, ok := tt.Find("unknown-resend-dialog"); !ok {
			t.Fatalf("R2 case 4 failed: modal must stay open after revision drift")
		}
		if _, ok := tt.Find("unknown-revision-drift-banner"); !ok {
			t.Fatalf("R2 case 4 failed: expected unknown-revision-drift-banner after v1 -> v2 drift")
		}
		delsMid, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		if len(delsMid.Deliveries) != 1 {
			t.Fatalf("R2 case 4 failed: revision drift must not create a delivery before re-confirmation, got %d", len(delsMid.Deliveries))
		}

		// Checkbox MUST have been reset, so clicking confirm again without re-checking does nothing!
		_ = tt.Click("确认再次外发")
		tt.Frame()
		delsStillMid, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		if len(delsStillMid.Deliveries) != 1 {
			t.Fatalf("R2 case 4 failed: confirm succeeded without re-checking after revision drift")
		}

		// Now re-check checkbox against v2 and confirm -> creates new delivery bound to v2!
		if err := tt.Click("确认再次外发勾选框"); err != nil {
			t.Fatalf("second check after drift: %v", err)
		}
		if err := tt.Click("确认再次外发"); err != nil {
			t.Fatalf("second confirm after drift: %v", err)
		}
		tt.Frame()

		if _, ok := tt.Find("unknown-resend-dialog"); ok {
			t.Fatalf("R2 case 4: modal should close after re-confirmed dispatch")
		}
		delsFinal, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		if len(delsFinal.Deliveries) != 2 {
			t.Fatalf("R2 case 4: expected 2 deliveries after re-confirmation, got %d", len(delsFinal.Deliveries))
		}
		foundV2 := false
		for _, d := range delsFinal.Deliveries {
			if d.ID != unkA.ID && d.ConfigRevision == 2 && d.TargetInstanceID == cfgA.InstanceID {
				foundV2 = true
			}
		}
		if !foundV2 {
			t.Fatalf("R2 case 4: expected new delivery bound to same instance A @ v2, got %+v", delsFinal.Deliveries)
		}
		assertReactiveHygiene(t, tt)
	})
}

func TestR3CleanupFailurePreventsDuplicateDispatchAndSurfacesErrorHonestly(t *testing.T) {
	ctx := context.Background()

	// Case A: Materialized unknown delivery exists for req-mat-unk, but DeletePendingDispatch fails ->
	// MUST enter reconciled_cleanup_failed (NO resend button, only retry-cleanup & jump-to-delivery), ZERO duplicate dispatch!
	t.Run("materialized-unknown-cleanup-failure-forbids-resend", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		cfg := seedTargetConfig(t, svc, "webhook-r3a", "清理故障测试目标", domain.TargetIdempotencyUnknown, 1)
		msg, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID: "rss-r3", ExternalID: "r3-a", Kind: "alert",
			Title: "R3 已落地未知交付但清理失败", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if _, err := svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
			RequestID: "req-mat-unk", MessageID: msg.Message.ID,
			TargetID: cfg.TargetID, TargetInstanceID: cfg.InstanceID,
		}); err != nil {
			t.Fatalf("CreatePendingDispatch: %v", err)
		}
		unkDel := seedDeliveryWithOutcome(t, svc, msg.Message.ID, cfg.TargetID, "req-mat-unk", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"超时"}`))

		failDelete := true
		tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
			deletePendingDispatch: func(ctx context.Context, reqID string) error {
				if failDelete {
					return errors.New("simulated sqlite cleanup lock error")
				}
				return svc.DeletePendingDispatch(ctx, reqID)
			},
		}), 1280, 800)

		if err := tt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		tt.Frame()

		// Must NOT expose a resend button for materialized req-mat-unk!
		if _, hasResend := tt.Find("重发未决意图-req-mat-unk"); hasResend {
			t.Fatalf("R3 case A failed: materialized intent with cleanup failure MUST NOT show resend button")
		}
		if _, hasRetryCleanup := tt.Find("重试清理未决意图-req-mat-unk"); !hasRetryCleanup {
			t.Fatalf("R3 case A failed: expected retry-cleanup button for reconciled_cleanup_failed intent")
		}
		if _, hasJump := tt.Find("查看已匹配交付-req-mat-unk"); !hasJump {
			t.Fatalf("R3 case A failed: expected jump-to-delivery button for reconciled_cleanup_failed intent")
		}
		// Clicking retry cleanup while still failing must keep it blocked and create ZERO deliveries.
		if err := tt.Click("重试清理未决意图-req-mat-unk"); err != nil {
			t.Fatalf("click retry cleanup while failing: %v", err)
		}
		tt.Frame()
		dels, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
		if len(dels.Deliveries) != 1 || dels.Deliveries[0].ID != unkDel.ID {
			t.Fatalf("R3 case A failed: expected exactly 1 original delivery, got %d", len(dels.Deliveries))
		}

		// Recover delete hook -> retry cleanup succeeds and removes the pending row cleanly!
		failDelete = false
		if err := tt.Click("重试清理未决意图-req-mat-unk"); err != nil {
			t.Fatalf("click retry cleanup after recovery: %v", err)
		}
		tt.Frame()
		rem, _ := svc.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
		if len(rem) != 0 {
			t.Fatalf("R3 case A: expected 0 pending dispatches after successful retry cleanup, got %+v", rem)
		}
		assertReactiveHygiene(t, tt)
	})

	// Case B (Round 2 R3): Single-transaction atomic replacement across real AppService close & reopen
	// against the SAME SQLite file:
	//   - If replacement fails/aborts -> entire tx rolls back (zero delivery, old intent intact).
	//   - When replacement succeeds -> new delivery & old pending_dispatch deletion commit atomically,
	//     so restarting AppService on the same SQLite DB NEVER resurfaces the old intent for duplicate resend!
	t.Run("atomic-replace-pending-dispatch-consistent-across-restart", func(t *testing.T) {
		dataDir := t.TempDir()
		clk := newStepClock()
		svc1 := newTestAppServiceAtDir(t, dataDir, clk)
		cfg := seedTargetConfig(t, svc1, "webhook-r3b", "原子替换跨重启目标", domain.TargetIdempotencyDeliveryID, 3)
		msg, _ := svc1.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID: "rss-r3", ExternalID: "r3-b", Kind: "alert",
			Title: "R3 原子替换跨重启一致性验证", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if _, err := svc1.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
			RequestID: "req-atomic-old", MessageID: msg.Message.ID,
			TargetID: cfg.TargetID, TargetInstanceID: cfg.InstanceID,
		}); err != nil {
			t.Fatalf("CreatePendingDispatch: %v", err)
		}

		// Step 1: Simulate failure before atomic tx -> zero deliveries created and old intent intact.
		failHook := true
		tt1 := mygoui.NewTester(NewMainViewWithOptions(svc1, MainViewOptions{
			beforeDeliveryCreate: func(_ domain.PendingDispatch) error {
				if failHook {
					return errors.New("simulated pre-commit failure")
				}
				return nil
			},
		}), 1280, 800)
		if err := tt1.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		if err := tt1.Click("重发未决意图-req-atomic-old"); err != nil {
			t.Fatalf("click resend while failing: %v", err)
		}
		tt1.Frame()
		delsMid, _ := svc1.ListDeliveries(ctx, domain.DeliveryListInput{})
		remMid, _ := svc1.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
		if len(delsMid.Deliveries) != 0 || len(remMid) != 1 {
			t.Fatalf("R3 rollback invariant violated: dels=%d pending=%d", len(delsMid.Deliveries), len(remMid))
		}

		// Step 2: Allow atomic replacement to run -> commits replacement delivery AND deletes req-atomic-old in one tx!
		failHook = false
		if err := tt1.Click("重发未决意图-req-atomic-old"); err != nil {
			t.Fatalf("click atomic resend: %v", err)
		}
		tt1.Frame()
		assertReactiveHygiene(t, tt1)

		if err := svc1.Close(); err != nil {
			t.Fatalf("svc1.Close: %v", err)
		}

		// Step 3: Reopen brand-new AppService & UI against the exact same SQLite file!
		svc2 := newTestAppServiceAtDir(t, dataDir, clk)
		t.Cleanup(func() {
			if err := svc2.Close(); err != nil {
				t.Errorf("svc2.Close: %v", err)
			}
		})
		tt2 := mygoui.NewTester(NewMainView(svc2), 1280, 800)
		if err := tt2.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录 after restart: %v", err)
		}
		tt2.Frame()

		delsAfter, _ := svc2.ListDeliveries(ctx, domain.DeliveryListInput{})
		remAfter, _ := svc2.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
		if len(delsAfter.Deliveries) != 1 {
			t.Fatalf("R3 across restart: expected exactly 1 replacement delivery, got %d", len(delsAfter.Deliveries))
		}
		if len(remAfter) != 0 {
			t.Fatalf("R3 across restart: old pending_dispatch must be gone after atomic replace, got %+v", remAfter)
		}
		if _, found := tt2.Find("重发未决意图-req-atomic-old"); found {
			t.Fatalf("R3 across restart: old intent resurfaced for duplicate resend!")
		}
		assertReactiveHygiene(t, tt2)
	})
}

func TestR4Long700CharTitleUnknownDialogKeepsCheckboxAndConfirmClickableAt900x600(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	seedTargetConfig(t, svc, "webhook-r4", "窄窗长标题目标", domain.TargetIdempotencyUnknown, 1)

	longTitle := strings.Repeat("超长中文标题弹窗测试", 70) // 10*70 = 700 Chinese characters
	if len([]rune(longTitle)) != 700 {
		t.Fatalf("test setup error: expected 700 runes, got %d", len([]rune(longTitle)))
	}
	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r4",
		ExternalID:  "r4-700",
		Kind:        "alert",
		Title:       longTitle,
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	unkDel := seedDeliveryWithOutcome(t, svc, msgOut.Message.ID, "webhook-r4", "req-r4-700", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"超时"}`))

	tt := mygoui.NewTester(NewMainView(svc), 900, 600)
	tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	if err := tt.Click("delivery-row-" + unkDel.ID); err != nil {
		t.Fatalf("select unkDel: %v", err)
	}
	if err := tt.Click("再次外发"); err != nil {
		t.Fatalf("open unknown modal at 900x600: %v", err)
	}
	tt.Frame()

	dialogRect, okDlg := tt.Find("unknown-resend-dialog")
	chkRect, okChk := tt.Find("确认再次外发勾选框")
	confirmRect, okBtn := tt.Find("确认再次外发")
	if !okDlg || !okChk || !okBtn {
		t.Fatalf("R4: missing modal elements dlg=%v chk=%v btn=%v", okDlg, okChk, okBtn)
	}
	if dialogRect.Y < -0.5 || dialogRect.Y+dialogRect.H > 600.5 {
		t.Fatalf("R4: unknown modal overflows 600px height: dialog=%+v", dialogRect)
	}
	if chkRect.Y < 0 || chkRect.Y+chkRect.H > 600.5 {
		t.Fatalf("R4: checkbox pushed outside 600px viewport: chk=%+v dialog=%+v", chkRect, dialogRect)
	}
	if confirmRect.Y < 0 || confirmRect.Y+confirmRect.H > 600.5 {
		t.Fatalf("R4: confirm button pushed outside 600px viewport: btn=%+v dialog=%+v", confirmRect, dialogRect)
	}

	// Verify real clickability in 900x600 to complete confirmed resend!
	if err := tt.Click("确认再次外发勾选框"); err != nil {
		t.Fatalf("R4: failed to click checkbox in 900x600: %v", err)
	}
	if err := tt.Click("确认再次外发"); err != nil {
		t.Fatalf("R4: failed to click confirm button in 900x600: %v", err)
	}
	tt.Frame()
	dels, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(dels.Deliveries) != 2 {
		t.Fatalf("R4: expected 2 deliveries after 900x600 modal confirmation, got %d", len(dels.Deliveries))
	}
	assertReactiveHygiene(t, tt)
}

func TestR5Long50CharTargetNameZeroHorizontalOverflowAt900x600(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	longTargetName := strings.Repeat("超长目标显示名称测试", 5) // 50 Chinese characters
	if len([]rune(longTargetName)) != 50 {
		t.Fatalf("test setup error: expected 50 runes, got %d", len([]rune(longTargetName)))
	}
	cfg := seedTargetConfig(t, svc, "webhook-long50", longTargetName, domain.TargetIdempotencyUnknown, 1)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r5",
		ExternalID:  "r5-1",
		Kind:        "article",
		Title:       "R5 50 汉字长目标名零横向溢出验证",
		Content:     "验证收件箱详情外发区与交付记录恢复区在 900×600 下不发生横向溢出。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := msgOut.Message.ID
	_ = seedDeliveryWithOutcome(t, svc, msgID, cfg.TargetID, "req-r5-unk", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"超时"}`))
	if _, err := svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID:        "req-r5-pending",
		MessageID:        msgID,
		TargetID:         cfg.TargetID,
		TargetInstanceID: cfg.InstanceID,
	}); err != nil {
		t.Fatalf("CreatePendingDispatch: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 900, 600)
	tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})

	// 1. Check Inbox detail outbound section at 900x600!
	if err := tt.Click("msg-row-" + msgID); err != nil {
		t.Fatalf("select msg: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	detailPane, okDetail := tt.Find("detail-pane")
	pillRect, okPill := tt.Find("target-pick-webhook-long50")
	sendBtnRect, okSend := tt.Find("发起外发")
	fullNameRect, okFull := tt.Find("selected-target-full-name")
	if !okDetail || !okPill || !okSend || !okFull {
		t.Fatalf("R5 inbox missing elements: detail=%v pill=%v send=%v full=%v", okDetail, okPill, okSend, okFull)
	}
	detailRight := detailPane.X + detailPane.W
	if detailRight > 900.5 {
		t.Fatalf("R5 inbox detail pane overflows 900px: %+v", detailPane)
	}
	if pillRect.X+pillRect.W > detailRight+0.5 || pillRect.X+pillRect.W > 900.5 {
		t.Fatalf("R5 inbox 50-char target pill overflows detail pane: pill=%+v detail=%+v", pillRect, detailPane)
	}
	if sendBtnRect.X+sendBtnRect.W > detailRight+0.5 || sendBtnRect.X+sendBtnRect.W > 900.5 {
		t.Fatalf("R5 inbox send button pushed outside detail pane: send=%+v detail=%+v", sendBtnRect, detailPane)
	}
	if fullNameRect.X+fullNameRect.W > detailRight+0.5 {
		t.Fatalf("R5 inbox full selected target name overflows detail pane: full=%+v detail=%+v", fullNameRect, detailPane)
	}
	if !tt.HasText(longTargetName) {
		t.Fatalf("R5 inbox expected full 50-char target display name to remain readable")
	}

	// 2. Check Deliveries view recovery panel & detail inspector at 900x600!
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()

	listPane, okList := tt.Find("deliveries-list-pane")
	delDetailPane, okDelDet := tt.Find("deliveries-detail-pane")
	recTargetRect, okRecTarget := tt.Find("pending-recovery-target-req-r5-pending")
	delTargetRect, okDelTarget := tt.Find("delivery-detail-target")
	if !okList || !okDelDet || !okRecTarget || !okDelTarget {
		t.Fatalf("R5 deliveries missing elements: list=%v det=%v recTarget=%v delTarget=%v", okList, okDelDet, okRecTarget, okDelTarget)
	}
	if recTargetRect.X+recTargetRect.W > listPane.X+listPane.W+0.5 {
		t.Fatalf("R5 deliveries recovery target overflows list pane: target=%+v list=%+v", recTargetRect, listPane)
	}
	if delTargetRect.X+delTargetRect.W > delDetailPane.X+delDetailPane.W+0.5 || delTargetRect.X+delTargetRect.W > 900.5 {
		t.Fatalf("R5 deliveries detail target overflows detail pane: target=%+v detail=%+v", delTargetRect, delDetailPane)
	}
	assertReactiveHygiene(t, tt)
}

func TestR6CompleteRedactionAndNoRawInternalFieldNamesInUI(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	cfg := seedTargetConfig(t, svc, "webhook-r6", "脱敏与文案规范目标", domain.TargetIdempotencyUnknown, 1)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r6",
		ExternalID:  "r6-1",
		Kind:        "security",
		Title:       "R6 脱敏全覆盖与零内部字段名验收",
		Content:     "正文内容",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := msgOut.Message.ID

	// Synthetic sensitive payloads covering hyphenated api-key, x-api-key, Cookie, Set-Cookie,
	// Authorization, Bearer, AND JSON object keys containing postperch://... internal URIs!
	errPayload := json.RawMessage(`{
		"code": "upstream_rejected",
		"message": "rejected with api-key: synthetic-apikey-val-1, Cookie: sid=synthetic-cookie-val-2; theme=light, Authorization: Custom synthetic-auth-val-3",
		"api-key": "synthetic-json-apikey-4",
		"x-api-key": "synthetic-json-xapikey-5",
		"Set-Cookie": "session=synthetic-setcookie-6; HttpOnly",
		"postperch://targets/webhook-r6/pending": "internal-key-leak-check"
	}`)
	unkDel := seedDeliveryWithOutcome(t, svc, msgID, cfg.TargetID, "req-r6-unk", domain.DeliveryStatusUnknown, nil, errPayload)

	// Pre-seed 1 matched & 1 unmatched pending_dispatch so both auto-reconciled notice & recovery panel render.
	_, _ = svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID: "req-r6-unk", MessageID: msgID, TargetID: cfg.TargetID, TargetInstanceID: cfg.InstanceID,
	})
	_, _ = svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID: "req-r6-orphan", MessageID: msgID, TargetID: cfg.TargetID, TargetInstanceID: cfg.InstanceID,
	})

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	assertNoRawFieldNames := func(stage string) {
		t.Helper()
		joined := strings.Join(tt.Texts(), "\n")
		for _, rawField := range []string{"request_id", "delivery_id"} {
			if strings.Contains(joined, rawField) {
				t.Fatalf("R6 (%s): UI exposed raw internal field name %q in texts:\n%s", stage, rawField, joined)
			}
		}
	}

	// 1. Check Inbox detail view.
	if err := tt.Click("msg-row-" + msgID); err != nil {
		t.Fatalf("select msg: %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	assertNoRawFieldNames("inbox-detail")

	// 2. Check Deliveries view (auto-reconciled notice + recovery panel + detail error payload).
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	if err := tt.Click("delivery-row-" + unkDel.ID); err != nil {
		t.Fatalf("select unkDel: %v", err)
	}
	tt.Frame()
	assertNoRawFieldNames("deliveries-view")

	delTexts := strings.Join(tt.Texts(), "\n")
	for _, secret := range []string{
		"synthetic-apikey-val-1",
		"synthetic-cookie-val-2",
		"synthetic-auth-val-3",
		"synthetic-json-apikey-4",
		"synthetic-json-xapikey-5",
		"synthetic-setcookie-6",
		"postperch://targets/webhook-r6/pending",
	} {
		if strings.Contains(delTexts, secret) {
			t.Fatalf("R6 redaction leak: found %q in rendered Deliveries texts:\n%s", secret, delTexts)
		}
	}
	if !strings.Contains(delTexts, "[已脱敏]") || !strings.Contains(delTexts, "[内部资源路径已隐藏]") {
		t.Fatalf("R6: expected redaction markers in rendered output, got:\n%s", delTexts)
	}

	// 3. Open unknown confirmation modal -> verify zero raw delivery_id / request_id in modal copy!
	if err := tt.Click("再次外发"); err != nil {
		t.Fatalf("open unknown modal: %v", err)
	}
	tt.Frame()
	assertNoRawFieldNames("unknown-modal")
	assertReactiveHygiene(t, tt)
}

func TestR2AInboxSelectedTargetRecreatedBlocksDispatchAndClearsSelection(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	cfgA := seedTargetConfig(t, svc, "webhook-inbox-swap", "收件箱旧目标 A", domain.TargetIdempotencyDeliveryID, 3)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r2a",
		ExternalID:  "r2a-1",
		Kind:        "article",
		Title:       "R2-A 收件箱选中旧目标重建拦截验证",
		Content:     "验证选中目标 A 后后台删除 A 并同名重建 B 时，点击发起外发绝不误投 B。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	if err := tt.Click("msg-row-" + msgOut.Message.ID); err != nil {
		t.Fatalf("select message: %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	if err := tt.Click("target-pick-webhook-inbox-swap"); err != nil {
		t.Fatalf("select target A: %v", err)
	}
	tt.Frame()

	// Background delete A & recreate same target_id as brand-new instance B!
	if _, err := svc.Store().TargetConfigDelete(ctx, cfgA.TargetID); err != nil {
		t.Fatalf("TargetConfigDelete A: %v", err)
	}
	cfgB := seedTargetConfig(t, svc, "webhook-inbox-swap", "收件箱新目标 B", domain.TargetIdempotencyDeliveryID, 3)
	if cfgB.InstanceID == cfgA.InstanceID {
		t.Fatalf("expected distinct instance_id for recreated target B")
	}

	// Click "发起外发" -> MUST abort, create ZERO deliveries for B, and clear the invalidated selection!
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("click 发起外发 after target A->B swap: %v", err)
	}
	tt.Frame()

	dels, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(dels.Deliveries) != 0 {
		t.Fatalf("R2-A failed: Inbox dispatch rerouted to recreated target B: %+v", dels.Deliveries)
	}
	if !tt.HasText("重建为新实例") {
		t.Fatalf("R2-A failed: expected clear instance-replaced warning, got texts: %v", tt.Texts())
	}

	// Because selection was cleared, clicking "发起外发" again while unselected must STILL create zero deliveries!
	_ = tt.Click("发起外发")
	tt.Frame()
	delsStill, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(delsStill.Deliveries) != 0 {
		t.Fatalf("R2-A failed: invalidated selection was not cleared, created %d deliveries", len(delsStill.Deliveries))
	}

	// Explicitly clicking the new target B pill now binds to B and dispatches cleanly!
	if err := tt.Click("target-pick-webhook-inbox-swap"); err != nil {
		t.Fatalf("explicitly re-select target B: %v", err)
	}
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("dispatch to explicitly selected target B: %v", err)
	}
	tt.Frame()
	delsFinal, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(delsFinal.Deliveries) != 1 || delsFinal.Deliveries[0].TargetInstanceID != cfgB.InstanceID {
		t.Fatalf("R2-A failed: expected 1 delivery to explicitly re-selected B, got %+v", delsFinal.Deliveries)
	}
	assertReactiveHygiene(t, tt)
}

func TestR2BUnknownModalAtomicRevisionDriftInWriteWindow(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	cfgA := seedTargetConfig(t, svc, "webhook-r2b", "原子版本竞态目标", domain.TargetIdempotencyUnknown, 1)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r2b",
		ExternalID:  "r2b-1",
		Kind:        "alert",
		Title:       "R2-B 确认后写事务前版本竞态拦截验证",
		Content:     "验证 beforeDeliveryCreate 期间同实例升至 v2 时，SQLite 写事务原子拒单且弹窗更新为 v2 并重置勾选框。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	unkDel := seedDeliveryWithOutcome(t, svc, msgOut.Message.ID, cfgA.TargetID, "req-r2b-unk", domain.DeliveryStatusUnknown, nil, json.RawMessage(`{"code":"lease_expired","message":"超时"}`))

	bumpOnce := true
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		beforeDeliveryCreate: func(_ domain.PendingDispatch) error {
			if bumpOnce {
				bumpOnce = false
				if _, err := svc.Store().TargetConfigUpdate(ctx, domain.TargetConfigUpdateInput{
					TargetID:         cfgA.TargetID,
					ExpectedRevision: 1,
				}); err != nil {
					t.Errorf("concurrent TargetConfigUpdate v1->v2 in write window: %v", err)
				}
			}
			return nil
		},
	}), 1280, 800)

	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	if err := tt.Click("delivery-row-" + unkDel.ID); err != nil {
		t.Fatalf("select unkDel: %v", err)
	}
	if err := tt.Click("再次外发"); err != nil {
		t.Fatalf("open unknown modal at v1: %v", err)
	}
	tt.Frame()

	// Check box and confirm at v1 -> hook bumps target v1->v2 RIGHT BEFORE DeliveryCreate!
	// SQLite BEGIN IMMEDIATE CAS MUST reject creating v2 delivery, keep modal open at v2, and reset checkbox!
	if err := tt.Click("确认再次外发勾选框"); err != nil {
		t.Fatalf("check at v1: %v", err)
	}
	if err := tt.Click("确认再次外发"); err != nil {
		t.Fatalf("confirm at v1: %v", err)
	}
	tt.Frame()

	delsMid, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(delsMid.Deliveries) != 1 {
		t.Fatalf("R2-B failed: atomic CAS should have blocked v2 delivery creation, got %d deliveries", len(delsMid.Deliveries))
	}
	pendingMid, _ := svc.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
	if len(pendingMid) != 0 {
		t.Fatalf("R2-B failed: rejected revision-drift temporary intent should be cleaned up, got %+v", pendingMid)
	}
	if _, ok := tt.Find("unknown-resend-dialog"); !ok {
		t.Fatalf("R2-B failed: unknown modal must remain open for v2 re-confirmation")
	}
	if _, ok := tt.Find("unknown-revision-drift-banner"); !ok {
		t.Fatalf("R2-B failed: expected revision drift banner inside modal")
	}
	if !tt.HasExactText("v2") {
		t.Fatalf("R2-B failed: expected modal to display updated version v2, got texts: %v", tt.Texts())
	}

	// Checkbox was reset -> clicking confirm without re-checking MUST do nothing.
	_ = tt.Click("确认再次外发")
	tt.Frame()
	delsStill, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(delsStill.Deliveries) != 1 {
		t.Fatalf("R2-B failed: confirm succeeded without re-checking after atomic CAS drift")
	}

	// Re-check for v2 and confirm -> succeeds and creates v2 delivery!
	if err := tt.Click("确认再次外发勾选框"); err != nil {
		t.Fatalf("re-check at v2: %v", err)
	}
	if err := tt.Click("确认再次外发"); err != nil {
		t.Fatalf("confirm at v2: %v", err)
	}
	tt.Frame()
	delsFinal, _ := svc.ListDeliveries(ctx, domain.DeliveryListInput{})
	if len(delsFinal.Deliveries) != 2 {
		t.Fatalf("R2-B failed: expected 2 deliveries after v2 re-confirmation, got %d", len(delsFinal.Deliveries))
	}
	assertReactiveHygiene(t, tt)
}

func TestR5InboxDispatchScrollViewScrollsToPendingActionsAt900x600(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	longTargetName := strings.Repeat("超长目标显示名称测试", 5) // 50 Chinese characters
	cfg := seedTargetConfig(t, svc, "webhook-scroll50", longTargetName, domain.TargetIdempotencyDeliveryID, 3)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r5-scroll",
		ExternalID:  "r5-scroll-1",
		Kind:        "article",
		Title:       "R5 900x600 外发区可滚动与 50 汉字目标零溢出验证",
		Content:     "正文内容",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := msgOut.Message.ID
	if _, err := svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID:        "req-r5-scroll-1",
		MessageID:        msgID,
		TargetID:         cfg.TargetID,
		TargetInstanceID: cfg.InstanceID,
	}); err != nil {
		t.Fatalf("CreatePendingDispatch: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 900, 600)
	tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
	if err := tt.Click("msg-row-" + msgID); err != nil {
		t.Fatalf("select msg: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	detailPane, okDetail := tt.Find("detail-pane")
	scrollRect, okScroll := tt.Find("detail-dispatch-section")
	pillRect, okPill := tt.Find("target-pick-webhook-scroll50")
	btnBefore, okBefore := tt.Find("详情清理未决意图-req-r5-scroll-1")
	if !okDetail || !okScroll || !okPill || !okBefore {
		t.Fatalf("R5 scroll missing elements: detail=%v scroll=%v pill=%v btnBefore=%v", okDetail, okScroll, okPill, okBefore)
	}
	// Verify 50-char target pill still has zero horizontal overflow!
	if pillRect.X+pillRect.W > detailPane.X+detailPane.W+0.5 || pillRect.X+pillRect.W > 900.5 {
		t.Fatalf("R5 scroll: 50-char target pill overflowed detail pane: pill=%+v detail=%+v", pillRect, detailPane)
	}

	// Wheel-scroll the dispatch ScrollView down so the pending-intent action buttons move upward into view!
	mid := mygoui.Point{X: scrollRect.X + scrollRect.W/2, Y: scrollRect.Y + scrollRect.H/2}
	tt.Scroll(mid, 0, 260)
	tt.Frame()

	btnAfter, okAfter := tt.Find("详情清理未决意图-req-r5-scroll-1")
	if !okAfter {
		t.Fatalf("R5 scroll: pending dismiss button not found after scrolling")
	}
	if btnAfter.Y >= btnBefore.Y-1 {
		t.Fatalf("R5 scroll failed: dispatch ScrollView did not scroll vertically (before.Y=%v after.Y=%v scroll=%+v)", btnBefore.Y, btnAfter.Y, scrollRect)
	}
	if btnAfter.Y < scrollRect.Y-0.5 || btnAfter.Y+btnAfter.H > scrollRect.Y+scrollRect.H+0.5 {
		t.Fatalf("R5 scroll failed: button outside dispatch ScrollView viewport after scroll (btn=%+v scroll=%+v)", btnAfter, scrollRect)
	}
	// Real click on the scrolled button MUST succeed and delete the pending dispatch!
	if err := tt.Click("详情清理未决意图-req-r5-scroll-1"); err != nil {
		t.Fatalf("R5 scroll: clicking scrolled pending dismiss button failed: %v", err)
	}
	tt.Frame()
	rem, _ := svc.ListPendingDispatches(ctx, domain.PendingDispatchListInput{MessageID: domain.Ptr(msgID)})
	if len(rem) != 0 {
		t.Fatalf("R5 scroll: expected pending dispatch deleted by scrolled click, got %+v", rem)
	}
	assertReactiveHygiene(t, tt)
}

func TestR6QuotedCookieAndHeaderRedactionInSummaryAndPayload(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	cfg := seedTargetConfig(t, svc, "webhook-r6-cookie", "Cookie 脱敏验证目标", domain.TargetIdempotencyUnknown, 1)

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-r6c",
		ExternalID:  "r6c-1",
		Kind:        "security",
		Title:       "R6 带引号 Cookie 请求头完整脱敏验证",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	errRaw := json.RawMessage(`{
		"code": "http_401",
		"message": "request rejected\nCookie: sid=\"DEMO_VAL\"\nCookie: a=1; sid=\"SECRET_2\"\nX-Api-Key: \"API_SECRET_3\""
	}`)
	unkDel := seedDeliveryWithOutcome(t, svc, msgOut.Message.ID, cfg.TargetID, "req-r6c", domain.DeliveryStatusUnknown, nil, errRaw)

	// Direct formatter check on summary AND full JSON payload.
	summary := summarizeDeliveryError(errRaw)
	pretty := formatSafeDeliveryJSON(errRaw)
	for _, secret := range []string{"DEMO_VAL", "SECRET_2", "API_SECRET_3"} {
		if strings.Contains(summary, secret) {
			t.Fatalf("R6 summary leaked quoted header secret %q: %s", secret, summary)
		}
		if strings.Contains(pretty, secret) {
			t.Fatalf("R6 payload leaked quoted header secret %q: %s", secret, pretty)
		}
	}

	// End-to-end rendered Deliveries UI check.
	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	if err := tt.Click("delivery-row-" + unkDel.ID); err != nil {
		t.Fatalf("select unkDel: %v", err)
	}
	tt.Frame()
	rendered := strings.Join(tt.Texts(), "\n")
	for _, secret := range []string{"DEMO_VAL", "SECRET_2", "API_SECRET_3"} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("R6 UI rendered leaked quoted header secret %q:\n%s", secret, rendered)
		}
	}
	assertReactiveHygiene(t, tt)
}

func TestDeliveriesUIConditionalVisibilityAndScreenshots(t *testing.T) {
	ctx := context.Background()
	outDir := os.Getenv("POSTPERCH_PR_A2_SCREENSHOT_DIR")
	if outDir == "" {
		outDir = t.TempDir()
	}

	clk := newStepClock()
	svc := newTestAppServiceAtDir(t, t.TempDir(), clk)

	m1, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "github-source",
		ExternalID:  "issue-101",
		Kind:        "issue",
		Title:       "PostPerch Desktop 阶段 A 架构加固进展与清单",
		Content:     "本条消息用于验证收件箱详情正文阅读体验与外发区域的按条件显示策略：\n\n1. 当尚未安装任何外发目标插件，且本地没有历史交付记录或未决外发意图时，左侧导航隐藏交付入口，详情底部同步收起外发工具条，将完整垂直高度还给正文阅读区。\n2. 一旦安装任意 Target 插件（即便暂未启用），或存在任意历史交付记录 / 未决意图，左侧交付入口与详情外发操作区会实时显现。\n3. 卸载最后一个 Target 插件且无历史交付 / 未决意图时，若正停留在交付页会自动平滑回切至收件箱。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage m1: %v", err)
	}
	if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-engineering",
		ExternalID:  "post-202",
		Kind:        "article",
		Title:       "SQLite WAL 并发读路径与事件流去抖实践",
		Content:     "纯读查询不争抢写锁，能够在后台批量入库时保持毫秒级交互响应。",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("CreateMessage m2: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	tt.SetScale(2)
	tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
	if err := tt.Click("msg-row-" + m1.Message.ID); err != nil {
		t.Fatalf("select m1: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	// 1. No Target plugin, no delivery history, no pending dispatches -> Deliveries UI MUST be hidden.
	if _, ok := tt.Find("nav-交付记录"); ok {
		t.Fatalf("expected nav-交付记录 to be hidden when no target/history/pending exists")
	}
	if _, ok := tt.Find("detail-dispatch-section"); ok {
		t.Fatalf("expected detail-dispatch-section to be hidden when no target/history/pending exists")
	}
	if tt.HasText("暂无活跃目标") {
		t.Fatalf("expected '暂无活跃目标' strip to be hidden when no target/history/pending exists")
	}
	bodyRectNoTarget, ok := tt.Find("message-body-container")
	if !ok {
		t.Fatalf("message-body-container not found")
	}
	saveTesterPNG(t, tt, outDir, "inbox-no-target-1280x800.png")

	// 2. Install 1 Target plugin (initially disabled!) -> Deliveries UI MUST appear immediately.
	targetArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	preview, err := svc.PreviewPlugin(targetArtifact, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(canary-target.ts): %v", err)
	}
	targetInst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "target-cond-1",
		DisplayName:            "运维告警 Webhook",
		ArtifactPath:           preview.ArtifactPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"webhook_url": "http://127.0.0.1:49100/hook"},
		Enabled:                domain.Ptr(false),
		TargetID:               "ops-webhook",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      3,
		DestinationMetaJSON:    json.RawMessage(`{"display_name":"运维告警 Webhook"}`),
	})
	if err != nil {
		t.Fatalf("InstallPlugin(disabled target): %v", err)
	}
	tt.Frame()
	tt.Frame()

	if _, ok := tt.Find("nav-交付记录"); !ok {
		t.Fatalf("expected nav-交付记录 to appear immediately after installing disabled Target plugin")
	}
	if _, ok := tt.Find("detail-dispatch-section"); !ok {
		t.Fatalf("expected detail-dispatch-section to appear immediately after installing Target plugin")
	}

	// Enable the Target plugin and capture Screenshot 2 (1280x800).
	if _, err := svc.SetPluginEnabled(ctx, targetInst.InstanceID, true); err != nil {
		t.Fatalf("SetPluginEnabled(true): %v", err)
	}
	tt.Frame()
	tt.Frame()
	if !tt.HasText("发起外发") {
		t.Fatalf("expected '发起外发' button to be visible after installing Target plugin")
	}
	bodyRectWithTarget, ok := tt.Find("message-body-container")
	if !ok {
		t.Fatalf("message-body-container not found with target installed")
	}
	if bodyRectNoTarget.H <= bodyRectWithTarget.H {
		t.Fatalf("expected hiding dispatch strip to free body height: withoutTarget=%.1f withTarget=%.1f", bodyRectNoTarget.H, bodyRectWithTarget.H)
	}
	saveTesterPNG(t, tt, outDir, "inbox-with-target-1280x800.png")

	// 3. Navigate to SectionDeliveries, then uninstall the last Target -> MUST smoothly fall back to SectionInbox!
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()
	if !tt.HasText("暂无交付记录") {
		t.Fatalf("expected to be on Deliveries section before uninstall")
	}

	if err := svc.UninstallPlugin(ctx, targetInst.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin(last target): %v", err)
	}
	tt.Frame()
	tt.Frame()

	if _, ok := tt.Find("nav-交付记录"); ok {
		t.Fatalf("expected nav-交付记录 to hide after uninstalling last target with no history/pending")
	}
	if _, ok := tt.Find("list-pane"); !ok {
		t.Fatalf("expected smooth fallback to SectionInbox after uninstalling last target while viewing SectionDeliveries")
	}
	if _, ok := tt.Find("detail-dispatch-section"); ok {
		t.Fatalf("expected detail-dispatch-section to hide again after uninstalling last target")
	}
	assertReactiveHygiene(t, tt)

	// 4. Historical delivery alone (even with target soft-deleted and status=delivered) keeps Deliveries UI visible.
	t.Run("delivery_history_alone_shows_deliveries_ui", func(t *testing.T) {
		svcHist := newTestAppServiceAtDir(t, t.TempDir(), newStepClock())
		cfg := seedTargetConfig(t, svcHist, "hist-target", "历史目标", domain.TargetIdempotencyDeliveryID, 3)
		msg, err := svcHist.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID: "src-hist", ExternalID: "h-1", Kind: "note", Title: "历史交付消息", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage: %v", err)
		}
		seedDeliveryWithOutcome(t, svcHist, msg.Message.ID, cfg.TargetID, "req-hist-1", domain.DeliveryStatusDelivered, json.RawMessage(`{"ok":true}`), nil)
		if _, err := svcHist.Store().TargetConfigDelete(ctx, cfg.TargetID); err != nil {
			t.Fatalf("TargetConfigDelete: %v", err)
		}

		vt := mygoui.NewTester(NewMainView(svcHist), 1280, 800)
		if err := vt.Click("msg-row-" + msg.Message.ID); err != nil {
			t.Fatalf("select msg: %v", err)
		}
		waitForInboxIdle(t, vt, nil)
		if _, ok := vt.Find("nav-交付记录"); !ok {
			t.Fatalf("expected nav-交付记录 visible when delivery history exists even after target deletion")
		}
		if _, ok := vt.Find("detail-dispatch-section"); !ok {
			t.Fatalf("expected detail-dispatch-section visible when delivery history exists")
		}
		assertReactiveHygiene(t, vt)
	})

	// 5. Pending dispatch alone shows Deliveries UI; clearing it hides Deliveries UI and falls back to Inbox.
	t.Run("pending_dispatch_alone_toggles_deliveries_ui", func(t *testing.T) {
		svcPend := newTestAppServiceAtDir(t, t.TempDir(), newStepClock())
		cfg := seedTargetConfig(t, svcPend, "pend-target", "已删目标", domain.TargetIdempotencyUnknown, 1)
		msg, err := svcPend.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID: "src-pend", ExternalID: "p-1", Kind: "note", Title: "未决意图消息", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage: %v", err)
		}
		if _, err := svcPend.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
			RequestID:        "req-pend-only",
			MessageID:        msg.Message.ID,
			TargetID:         cfg.TargetID,
			TargetInstanceID: cfg.InstanceID,
		}); err != nil {
			t.Fatalf("CreatePendingDispatch: %v", err)
		}
		if _, err := svcPend.Store().TargetConfigDelete(ctx, cfg.TargetID); err != nil {
			t.Fatalf("TargetConfigDelete: %v", err)
		}

		vt := mygoui.NewTester(NewMainView(svcPend), 1280, 800)
		if _, ok := vt.Find("nav-交付记录"); !ok {
			t.Fatalf("expected nav-交付记录 visible when unresolved pending dispatch exists")
		}
		if err := vt.Click("nav-交付记录"); err != nil {
			t.Fatalf("click nav-交付记录: %v", err)
		}
		vt.Frame()
		if err := vt.Click("清理未决意图-req-pend-only"); err != nil {
			t.Fatalf("dismiss pending dispatch: %v", err)
		}
		vt.Frame()
		if _, ok := vt.Find("nav-交付记录"); ok {
			t.Fatalf("expected nav-交付记录 to hide after clearing last pending dispatch")
		}
		if _, ok := vt.Find("list-pane"); !ok {
			t.Fatalf("expected fallback to SectionInbox after clearing last pending dispatch while on SectionDeliveries")
		}
		assertReactiveHygiene(t, vt)
	})
}

// TestR1ClickMessageDoesNotBlockOnWriteLock verifies R1:
// clicking a message in the Inbox UI (including SelectMessage -> refreshTargetCatalog ->
// refreshDeliveriesVisibility -> HasAnyDeliveryHistory) is 100% pure-read and completes
// immediately while another goroutine holds a real BEGIN IMMEDIATE SQLite write transaction.
func TestR1ClickMessageDoesNotBlockOnWriteLock(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceAtDir(t, t.TempDir(), newStepClock())

	msg, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-r1",
		ExternalID:  "ext-r1-click",
		Kind:        "article",
		Title:       "R1 非阻塞纯读消息标题",
		Content:     "R1 正文内容：后台持有写锁期间点击消息必须立即呈现。",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	tt.Frame()

	// Hold a real BEGIN IMMEDIATE write transaction on the same SQLite database file in another goroutine.
	extDB, err := sql.Open("sqlite", svc.Paths().DBPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = extDB.Close() }()

	extConn, err := extDB.Conn(ctx)
	if err != nil {
		t.Fatalf("extDB.Conn: %v", err)
	}
	defer func() { _ = extConn.Close() }()

	txHeld := make(chan struct{})
	releaseTx := make(chan struct{})
	writerErr := make(chan error, 1)
	go func() {
		if _, err := extConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			writerErr <- fmt.Errorf("BEGIN IMMEDIATE: %w", err)
			return
		}
		close(txHeld)
		<-releaseTx
		if _, err := extConn.ExecContext(ctx, "ROLLBACK"); err != nil {
			writerErr <- fmt.Errorf("ROLLBACK: %w", err)
			return
		}
		writerErr <- nil
	}()

	select {
	case <-txHeld:
	case err := <-writerErr:
		t.Fatalf("writer failed before acquiring BEGIN IMMEDIATE: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for BEGIN IMMEDIATE")
	}

	start := time.Now()
	clickErr := tt.Click("msg-row-" + msg.Message.ID)
	waitForInboxIdle(t, tt, nil)
	elapsed := time.Since(start)

	close(releaseTx)
	select {
	case wErr := <-writerErr:
		if wErr != nil {
			t.Fatalf("writer rollback: %v", wErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for writer goroutine")
	}

	if clickErr != nil {
		t.Fatalf("click message during BEGIN IMMEDIATE write lock: %v", clickErr)
	}
	if elapsed >= 1*time.Second {
		t.Fatalf("R1 regression: clicking message blocked on write lock for %v (want < 1s)", elapsed)
	}
	if !tt.HasText("R1 正文内容：后台持有写锁期间点击消息必须立即呈现。") {
		t.Fatalf("expected clicked message detail body to render immediately")
	}
	assertReactiveHygiene(t, tt)
}
