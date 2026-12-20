package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	mygoui "github.com/egoist/mygo/ui"
)

type auditUIClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *auditUIClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *auditUIClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

// TestAuditPR2_P1_17_SelectAllPreservesLockedRevision verifies P1-17 (PR-C1):
// When E1 is already selected at rev=0 and externally updated to rev=1, BatchSelectAllLoaded
// MUST preserve E1's locked rev=0 instead of overwriting it with rev=1.
func TestAuditPR2_P1_17_SelectAllPreservesLockedRevision(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	var entIDs []string
	for i := 1; i <= 2; i++ {
		out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-p117-sel",
			ExternalID:  fmt.Sprintf("p117-sel-%d", i),
			Kind:        "note",
			Title:       fmt.Sprintf("SelectAll #%d", i),
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage %d: %v", i, err)
		}
		entIDs = append(entIDs, out.Message.EntityID)
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
	ctrl := view.controller()

	ctrl.ToggleBatchMode()
	tt.Frame()
	ctrl.ToggleBatchSelectEntity(entIDs[0], 0)
	tt.Frame()

	// External agent updates entIDs[0] while keeping it untriaged (rev 0 -> rev 1).
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         entIDs[0],
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
		Summary:          domain.Set("agent summary"),
	}); err != nil {
		t.Fatalf("agent TriageEntity: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// Now click "Select All" -> entIDs[0] MUST retain locked rev=0 while entIDs[1] gets rev=0.
	ctrl.BatchSelectAllLoaded()
	tt.Frame()
	sel := ctrl.batchSelected.Peek()
	if gotRev, ok := sel[entIDs[0]]; !ok || gotRev != 0 {
		t.Fatalf("P1-17: BatchSelectAllLoaded overwrote locked rev for %q: got (%d, %v), want (0, true)", entIDs[0], gotRev, ok)
	}
	if _, ok := sel[entIDs[1]]; !ok {
		t.Fatalf("expected %q to be selected by BatchSelectAllLoaded", entIDs[1])
	}
}

// TestAuditPR2_P1_17_RetentionPruneRefreshDeliveriesBatchEditorAndEventBus verifies P1-17:
//   - Retention entity prune notifies ResourceEventBus (postperch://inbox) with 0 synthetic events.
//   - Deliveries messageTitleCache is cleared and Deliveries view refreshes to drop deleted delivery.
//   - batchSelected drops pruned entities.
//   - Selected entity disappearing (not_found) resets editor dirty signals.
func TestAuditPR2_P1_17_RetentionPruneRefreshDeliveriesBatchEditorAndEventBus(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	clk := &auditUIClock{now: base}
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", clk)

	// Seed 2 archived entities + 1 delivered delivery on entity 1.
	m1, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-ret-ui",
		ExternalID:  "ret-ui-1",
		Kind:        "note",
		Title:       "Expired Archived Item",
		Content:     "Old body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage 1: %v", err)
	}
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         m1.Message.EntityID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("Archive 1: %v", err)
	}
	if _, err := svc.Store().TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-ret-ui",
		PluginInstanceID: "inst-ret-ui",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      1,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	del1, err := svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: m1.Message.ID,
		TargetID:  "tgt-ret-ui",
		RequestID: "req-ret-ui-1",
	})
	if err != nil {
		t.Fatalf("CreateDelivery: %v", err)
	}
	claim, err := svc.Store().DeliveryClaim(ctx, domain.DeliveryClaimInput{
		TargetID: "tgt-ret-ui",
		LeaseTTL: 30 * time.Second,
	})
	if err != nil || claim.Delivery == nil {
		t.Fatalf("DeliveryClaim: (%+v, %v)", claim, err)
	}
	if _, err := svc.Store().DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID:  del1.Delivery.ID,
		ClaimID:     *claim.Delivery.ClaimID,
		Outcome:     domain.DeliveryStatusDelivered,
		ReceiptJSON: json.RawMessage(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("DeliveryReport: %v", err)
	}

	// Subscribe to postperch://inbox on EventBus to verify retention notifies Tray/MCP subscribers.
	var inboxBusNotified atomic.Int32
	unsubBus := svc.EventBus().Subscribe(domain.ResourceURIInbox, func(_ string) {
		inboxBusNotified.Add(1)
	})
	defer unsubBus()

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
	ctrl := view.controller()

	// Switch to Archived, select m1, make editor dirty, select it in batchSelected, and warm title cache.
	ctrl.SelectGroup(GroupArchived)
	waitForInboxIdle(t, tt, view)
	ctrl.SelectEntity(m1.Message.EntityID)
	waitForInboxIdle(t, tt, view)
	ctrl.editorSummary.Set("unsaved local summary edit")
	ctrl.OnSummaryInputChanged()
	if !ctrl.editorDirty.Peek() || !ctrl.editorSummaryDirty.Peek() {
		t.Fatal("expected editor dirty signals to be true before prune")
	}
	ctrl.ToggleBatchMode()
	ctrl.ToggleBatchSelectEntity(m1.Message.EntityID, 1)
	_, _ = ctrl.deliveries.resolveMessageTitle(m1.Message.ID)
	if _, cached := ctrl.deliveries.messageTitleCache[m1.Message.ID]; !cached {
		t.Fatal("expected messageTitleCache populated before prune")
	}

	// Enable entity archive retention and advance clock past 7 days.
	if _, err := svc.UpdateRetentionSettings(ctx, domain.RetentionSettings{
		EventRetentionDays:            30,
		EventMinKeepCount:             1000,
		EntityArchiveRetentionEnabled: true,
		EntityArchiveRetentionDays:    7,
	}); err != nil {
		t.Fatalf("UpdateRetentionSettings: %v", err)
	}
	clk.Set(base.Add(15 * 24 * time.Hour))

	beforeWM, _ := svc.Store().GetResourceWatermark(ctx, domain.ResourceURIInbox)
	inboxBusNotified.Store(0)

	summary, err := svc.RunRetentionNow(ctx)
	if err != nil {
		t.Fatalf("RunRetentionNow: %v", err)
	}
	if summary.EntitiesDeleted != 1 || summary.DeliveriesDeleted != 1 {
		t.Fatalf("unexpected retention summary: %+v", summary)
	}
	afterWM, _ := svc.Store().GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if afterWM != beforeWM {
		t.Fatalf("retention must not move persisted watermark: before=%d after=%d", beforeWM, afterWM)
	}
	if inboxBusNotified.Load() == 0 {
		t.Fatal("P1-17: expected Retention prune to notify postperch://inbox on ResourceEventBus")
	}

	waitForInboxIdle(t, tt, view)
	tt.Frame()

	// Selected entity was pruned -> editor dirty signals MUST be reset!
	if ctrl.editorDirty.Peek() || ctrl.editorSummaryDirty.Peek() || ctrl.editorLabelsDirty.Peek() {
		t.Fatalf("P1-17: expected editor dirty signals reset on not_found, got dirty=%v sumDirty=%v lblDirty=%v",
			ctrl.editorDirty.Peek(), ctrl.editorSummaryDirty.Peek(), ctrl.editorLabelsDirty.Peek())
	}
	// batchSelected MUST drop pruned entity!
	if len(ctrl.batchSelected.Peek()) != 0 {
		t.Fatalf("P1-17: expected pruned entity removed from batchSelected, got %+v", ctrl.batchSelected.Peek())
	}
	// messageTitleCache MUST be cleared!
	if _, stillCached := ctrl.deliveries.messageTitleCache[m1.Message.ID]; stillCached {
		t.Fatal("P1-17: expected messageTitleCache cleared after retention prune")
	}
	// Entering Deliveries view MUST reflect deleted delivery.
	ctrl.NavigateToSection(SectionDeliveries)
	ctrl.deliveries.SetStatusFilter(DeliveryFilterAll)
	tt.Frame()
	if len(ctrl.deliveries.listState.Peek().items) != 0 {
		t.Fatalf("P1-17: expected Deliveries view to drop pruned delivery, got %+v", ctrl.deliveries.listState.Peek().items)
	}
}

// TestAuditPR2_P1_18_ResendFeedbackVisibleAndNavigateToMessageClearsSearch verifies P1-18:
//   - ResendFailedDelivery and ConfirmUnknownResend preserve deliveryFeedback after SelectDelivery.
//   - NavigateToMessage clears activeSearchQuery, searchInput, and pending search debounce timer.
func TestAuditPR2_P1_18_ResendFeedbackVisibleAndNavigateToMessageClearsSearch(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	m1, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-p118",
		ExternalID:  "p118-1",
		Kind:        "note",
		Title:       "Target Original Message Alpha",
		Content:     "Body Alpha",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if _, err := svc.Store().TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-p118",
		PluginInstanceID: "inst-p118",
		Idempotency:      domain.TargetIdempotencyUnknown,
		MaxAttempts:      1,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}

	// Create 1 failed delivery and 1 unknown delivery.
	delFail, err := svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: m1.Message.ID,
		TargetID:  "tgt-p118",
		RequestID: "req-p118-fail",
	})
	if err != nil {
		t.Fatalf("CreateDelivery fail: %v", err)
	}
	cl1, err := svc.Store().DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-p118", LeaseTTL: 30 * time.Second})
	if err != nil || cl1.Delivery == nil {
		t.Fatalf("claim 1: (%+v, %v)", cl1, err)
	}
	failedDel, err := svc.Store().DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: delFail.Delivery.ID,
		ClaimID:    *cl1.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusFailed,
		ErrorJSON:  json.RawMessage(`{"code":"err","message":"failed"}`),
	})
	if err != nil {
		t.Fatalf("report failed: %v", err)
	}

	delUnk, err := svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: m1.Message.ID,
		TargetID:  "tgt-p118",
		RequestID: "req-p118-unk",
	})
	if err != nil {
		t.Fatalf("CreateDelivery unk: %v", err)
	}
	cl2, err := svc.Store().DeliveryClaim(ctx, domain.DeliveryClaimInput{TargetID: "tgt-p118", LeaseTTL: 30 * time.Second})
	if err != nil || cl2.Delivery == nil {
		t.Fatalf("claim 2: (%+v, %v)", cl2, err)
	}
	unkDel, err := svc.Store().DeliveryReport(ctx, domain.DeliveryReportInput{
		DeliveryID: delUnk.Delivery.ID,
		ClaimID:    *cl2.Delivery.ClaimID,
		Outcome:    domain.DeliveryStatusUnknown,
		ErrorJSON:  json.RawMessage(`{"code":"timeout","message":"uncertain"}`),
	})
	if err != nil {
		t.Fatalf("report unknown: %v", err)
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		searchDebounceDelay: 200 * time.Millisecond,
	}, 1280, 800)
	ctrl := view.controller()

	// 1. ResendFailedDelivery must keep visible deliveryFeedback after SelectDelivery.
	ctrl.NavigateToSection(SectionDeliveries)
	ctrl.deliveries.ResendFailedDelivery(failedDel)
	tt.Frame()
	if fb := ctrl.deliveries.deliveryFeedback.Peek(); !strings.Contains(fb, "已重新发送") {
		t.Fatalf("P1-18: ResendFailedDelivery deliveryFeedback was cleared or wrong: %q", fb)
	}

	// 2. ConfirmUnknownResend (from Deliveries view) must keep visible deliveryFeedback after SelectDelivery.
	ctrl.deliveries.RequestUnknownResend(unkDel)
	ctrl.deliveries.unknownConfirmChecked.Set(true)
	ctrl.deliveries.ConfirmUnknownResend()
	tt.Frame()
	if fb := ctrl.deliveries.deliveryFeedback.Peek(); !strings.Contains(fb, "已确认再次外发") {
		t.Fatalf("P1-18: ConfirmUnknownResend deliveryFeedback was cleared or wrong: %q", fb)
	}

	// 3. NavigateToMessage while an unrelated search query + pending debounce are active must clear both!
	ctrl.NavigateToSection(SectionInbox)
	ctrl.searchInput.Set("ZZZZ_NON_MATCHING_QUERY")
	ctrl.SubmitSearchQuery()
	waitForInboxIdle(t, tt, view)
	if len(ctrl.listState.Peek().entities) != 0 {
		t.Fatalf("expected 0 entities under non-matching search, got %d", len(ctrl.listState.Peek().entities))
	}
	// Start another pending debounce timer before navigating.
	ctrl.searchInput.Set("ANOTHER_DEBOUNCE_QUERY")
	ctrl.OnSearchInputChanged()

	ctrl.NavigateToMessage(m1.Message.ID)
	tt.Advance(300 * time.Millisecond) // Advance past old debounce window to prove timer was canceled!
	waitForInboxIdle(t, tt, view)
	if ctrl.activeSearchQuery.Peek() != "" || ctrl.searchInput.Peek() != "" {
		t.Fatalf("P1-18: NavigateToMessage failed to clear search: active=%q input=%q", ctrl.activeSearchQuery.Peek(), ctrl.searchInput.Peek())
	}
	if len(ctrl.listState.Peek().entities) != 1 || ctrl.selectedEntityID.Peek() != m1.Message.EntityID {
		t.Fatalf("P1-18: NavigateToMessage target entity hidden or unselected: count=%d selected=%q", len(ctrl.listState.Peek().entities), ctrl.selectedEntityID.Peek())
	}
}

// TestAuditPR2_P2_15_MCPNoOpCopyBoundedTitleCacheAndJumpNavigation verifies P2-15.
func TestAuditPR2_P2_15_MCPNoOpCopyBoundedTitleCacheAndJumpNavigation(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
	ctrl := view.controller()

	// 1. Same-address EnableMCP no-op displays unchanged-token feedback instead of claiming a new token.
	ctrl.NavigateToSection(SectionMCP)
	ctrl.mcpSettings.Enable()
	waitForInboxIdle(t, tt, view)
	if !strings.Contains(ctrl.mcpSettings.feedbackMsg.Peek(), "全新高熵访问令牌") {
		t.Fatalf("expected initial Enable feedback, got %q", ctrl.mcpSettings.feedbackMsg.Peek())
	}
	ctrl.mcpSettings.Enable()
	waitForInboxIdle(t, tt, view)
	if !strings.Contains(ctrl.mcpSettings.feedbackMsg.Peek(), "保持不变") {
		t.Fatalf("P2-15: same-address Enable no-op should say token unchanged, got %q", ctrl.mcpSettings.feedbackMsg.Peek())
	}

	// Reveal token, then JumpToDelivery must route through NavigateToSection and hide revealed token!
	ctrl.mcpSettings.ToggleRevealToken()
	if !ctrl.mcpSettings.tokenShown.Peek() {
		t.Fatal("expected token shown")
	}
	m, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-p215",
		ExternalID:  "p215-1",
		Kind:        "note",
		Title:       "P2-15",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if _, err := svc.Store().TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-p215",
		PluginInstanceID: "inst-p215",
		Idempotency:      domain.TargetIdempotencyUnknown,
		MaxAttempts:      1,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	delOut, err := svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: m.Message.ID,
		TargetID:  "tgt-p215",
		RequestID: "req-p215",
	})
	if err != nil {
		t.Fatalf("CreateDelivery: %v", err)
	}
	ctrl.deliveries.JumpToDelivery(delOut.Delivery.ID)
	tt.Frame()
	if ctrl.activeSection.Peek() != SectionDeliveries {
		t.Fatalf("JumpToDelivery section = %q, want deliveries", ctrl.activeSection.Peek())
	}
	if ctrl.mcpSettings.tokenShown.Peek() {
		t.Fatal("P2-15: JumpToDelivery via NavigateToSection must hide revealed MCP token")
	}

	// 2. Bounded messageTitleCache stays <= maxMessageTitleCacheEntries on cache miss inserts.
	ctrl.deliveries.clearMessageTitleCache()
	for i := 0; i < maxMessageTitleCacheEntries+32; i++ {
		id := fmt.Sprintf("synthetic-msg-%d", i)
		ctrl.deliveries.messageTitleCache[id] = "t"
		ctrl.deliveries.messageTitleOrder = append(ctrl.deliveries.messageTitleOrder, id)
	}
	_, _ = ctrl.deliveries.resolveMessageTitle(m.Message.ID)
	if len(ctrl.deliveries.messageTitleCache) > maxMessageTitleCacheEntries {
		t.Fatalf("P2-15: messageTitleCache exceeded cap: len=%d max=%d", len(ctrl.deliveries.messageTitleCache), maxMessageTitleCacheEntries)
	}

	// 3. Async DisableMCP completes cleanly off main thread.
	ctrl.NavigateToSection(SectionMCP)
	ctrl.mcpSettings.Disable()
	if !waitForUIText(tt, "外部 MCP 服务已关闭", 3*time.Second) {
		t.Fatalf("P2-15: async DisableMCP timed out; texts=%v", tt.Texts())
	}
	if svc.MCPStatus().Enabled {
		t.Fatal("expected MCP disabled after async DisableMCP")
	}
	_ = mcpserver.DefaultHost
	_ = mygoui.Flush
}

// TestAuditPR2_P1_17_LoadMoreRaceWithRetentionPruneCatchUp verifies P1-17:
// When LoadMore() races with a retention prune refresh, the inbox controller queues a catch-up
// refresh instead of silently dropping pruned list updates.
func TestAuditPR2_P1_17_LoadMoreRaceWithRetentionPruneCatchUp(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	clk := &auditUIClock{now: base}
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", clk)

	for i := 1; i <= 4; i++ {
		clk.Set(base.Add(time.Duration(i) * time.Minute))
		m, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-lm-race",
			ExternalID:  fmt.Sprintf("lm-race-%d", i),
			Kind:        "note",
			Title:       fmt.Sprintf("Archived LM #%d", i),
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
			EntityID:         m.Message.EntityID,
			TriageStatus:     domain.TriageStatusArchived,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
		}); err != nil {
			t.Fatalf("archive %d: %v", i, err)
		}
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{PageLimit: 2}, 1280, 800)
	ctrl := view.controller()
	ctrl.SelectGroup(GroupArchived)
	waitForInboxIdle(t, tt, view)
	if len(ctrl.listState.Peek().entities) != 2 || ctrl.listState.Peek().nextCursor == nil {
		t.Fatalf("expected 2 archived items + cursor, got %d", len(ctrl.listState.Peek().entities))
	}

	if _, err := svc.UpdateRetentionSettings(ctx, domain.RetentionSettings{
		EventRetentionDays:            30,
		EventMinKeepCount:             1000,
		EntityArchiveRetentionEnabled: true,
		EntityArchiveRetentionDays:    7,
	}); err != nil {
		t.Fatalf("UpdateRetentionSettings: %v", err)
	}
	clk.Set(base.Add(20 * 24 * time.Hour))

	// Trigger LoadMore concurrently with RunRetentionNow: final UI list must converge to 0 items!
	ctrl.LoadMore()
	if _, err := svc.RunRetentionNow(ctx); err != nil {
		t.Fatalf("RunRetentionNow: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if got := len(ctrl.listState.Peek().entities); got != 0 {
		t.Fatalf("P1-17: LoadMore racing with retention prune left %d stale archived items, want 0", got)
	}
}

// TestHardeningPRB_P1_6_MCPEnableAsyncSingleFlightAndAntiReentry verifies P1-6:
// mcpSettingsController.Enable runs asynchronously off the UI thread with single-flight
// opRunning protection so rapid duplicate calls cannot re-enter EnableMCP concurrently.
func TestHardeningPRB_P1_6_MCPEnableAsyncSingleFlightAndAntiReentry(t *testing.T) {
	svc := newTestAppService(t, "0.0.1-dev.0")
	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
	ctrl := view.controller()
	ctrl.NavigateToSection(SectionMCP)
	tt.Frame()

	// Fire multiple back-to-back Enable() calls on the UI thread before pumping frames.
	// Only the first call may acquire opRunning and spawn an async op.
	ctrl.mcpSettings.Enable()
	if !ctrl.mcpSettings.opRunning.Load() || !ctrl.mcpSettings.opInFlight.Peek() {
		t.Fatal("expected first Enable() to acquire opRunning and set opInFlight=true asynchronously")
	}
	inFlightAfterFirst := ctrl.asyncInFlight.Load()
	ctrl.mcpSettings.Enable()
	ctrl.mcpSettings.Enable()
	ctrl.mcpSettings.ToggleEnabled()
	if ctrl.asyncInFlight.Load() != inFlightAfterFirst {
		t.Fatalf("re-entrant Enable/ToggleEnabled spawned duplicate async op: before=%d after=%d",
			inFlightAfterFirst, ctrl.asyncInFlight.Load())
	}

	waitForInboxIdle(t, tt, view)
	if ctrl.mcpSettings.opRunning.Load() || ctrl.mcpSettings.opInFlight.Peek() {
		t.Fatal("expected opRunning/opInFlight cleared after async Enable completed")
	}
	st := svc.MCPStatus()
	if !st.Enabled || st.Endpoint == "" {
		t.Fatalf("expected MCP enabled after async Enable, got %+v", st)
	}
	if !strings.Contains(ctrl.mcpSettings.feedbackMsg.Peek(), "全新高熵访问令牌") {
		t.Fatalf("unexpected feedback after async Enable: %q", ctrl.mcpSettings.feedbackMsg.Peek())
	}
}
