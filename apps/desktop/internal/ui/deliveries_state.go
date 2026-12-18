package ui

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	mygoui "github.com/egoist/mygo/ui"
)

const (
	defaultDeliveryPageLimit    = 50
	maxMessageTitleCacheEntries = 512
)

// DeliveryFilterStatus represents the single core status filter for the Deliveries view.
// Defaults to DeliveryFilterUnknown per docs/specs/desktop.md §6.2.
type DeliveryFilterStatus string

const (
	DeliveryFilterUnknown   DeliveryFilterStatus = "unknown"
	DeliveryFilterFailed    DeliveryFilterStatus = "failed"
	DeliveryFilterPending   DeliveryFilterStatus = "pending"
	DeliveryFilterClaimed   DeliveryFilterStatus = "claimed"
	DeliveryFilterDelivered DeliveryFilterStatus = "delivered"
	DeliveryFilterAll       DeliveryFilterStatus = "all"
)

type deliveryFilterSpec struct {
	ID     DeliveryFilterStatus
	Label  string
	Status *domain.DeliveryStatus
}

var deliveryFilterSpecs = []deliveryFilterSpec{
	{ID: DeliveryFilterUnknown, Label: "结果未知", Status: domain.Ptr(domain.DeliveryStatusUnknown)},
	{ID: DeliveryFilterFailed, Label: "失败", Status: domain.Ptr(domain.DeliveryStatusFailed)},
	{ID: DeliveryFilterPending, Label: "待发送", Status: domain.Ptr(domain.DeliveryStatusPending)},
	{ID: DeliveryFilterClaimed, Label: "发送中", Status: domain.Ptr(domain.DeliveryStatusClaimed)},
	{ID: DeliveryFilterDelivered, Label: "已送达", Status: domain.Ptr(domain.DeliveryStatusDelivered)},
	{ID: DeliveryFilterAll, Label: "全部", Status: nil},
}

func deliveryFilterSpecByID(id DeliveryFilterStatus) deliveryFilterSpec {
	for _, sp := range deliveryFilterSpecs {
		if sp.ID == id {
			return sp
		}
	}
	return deliveryFilterSpecs[0]
}

// PendingIntentState strictly classifies persisted pending_dispatches so materialized
// or failed-to-reconcile intents can never be resent and cause duplicate deliveries (R3).
type PendingIntentState string

const (
	PendingIntentUnmaterialized          PendingIntentState = "unmaterialized"
	PendingIntentReconciledCleanupFailed PendingIntentState = "reconciled_cleanup_failed"
	PendingIntentReconcileFailed         PendingIntentState = "reconcile_failed"
)

type targetOption struct {
	TargetID         string
	InstanceID       string
	DisplayName      string
	Idempotency      domain.TargetIdempotency
	MaxAttempts      int
	ConfigRevision   int64
	PluginInstanceID string
}

type deliveryRowItem struct {
	Delivery     domain.Delivery
	TargetName   string
	MessageTitle string
}

type deliveriesListState struct {
	items      []deliveryRowItem
	nextCursor *string
	errMsg     string
}

type deliveryDetailState struct {
	loaded                bool
	delivery              domain.Delivery
	targetName            string
	messageTitle          string
	messageAvailable      bool
	configVersionText     string
	configVersionWarn     bool
	targetActive          bool
	canResendSameInstance bool
	resendBlockedReason   string
	errMsg                string
}

type unresolvedPendingItem struct {
	Dispatch           domain.PendingDispatch
	State              PendingIntentState
	TargetName         string
	MessageTitle       string
	StatusHint         string
	MatchedDeliveryID  string
	SameInstanceActive bool
	CanResend          bool
}

type unknownResendTarget struct {
	Delivery               domain.Delivery
	TargetName             string
	MessageTitle           string
	ExpectedInstanceID     string
	ExpectedConfigRevision int64
	RevisionDriftNotice    string
	RevisionCheckCount     int
	FromInbox              bool
}

// deliveriesController manages outbound dispatch, cross-restart pending_dispatches
// reconciliation, the Deliveries workspace, and the unknown secondary confirmation modal.
type deliveriesController struct {
	svc       *application.AppService
	inbox     *inboxController
	pageLimit int

	// Targets catalog (active for dispatch picker; all including tombstones for historical lookup)
	activeTargets      *mygoui.Signal[[]targetOption]
	allTargets         []domain.TargetConfig
	pluginNames        map[string]string
	hasInstalledTarget bool
	showDeliveriesUI   *mygoui.Signal[bool]

	// Inbox detail dispatch controls (R2-A: bind both target_id and immutable instance_id)
	selectedDispatchTarget         *mygoui.Signal[string]
	selectedDispatchTargetInstance *mygoui.Signal[string]
	selectionInvalidated           bool
	dispatchExpanded               *mygoui.Signal[bool]
	dispatchFeedback               *mygoui.Signal[string]
	dispatchError                  *mygoui.Signal[string]

	// Cross-restart pending_dispatches reconciliation state
	unresolvedPending    *mygoui.Signal[[]unresolvedPendingItem]
	autoReconciledNotice *mygoui.Signal[string]

	// Deliveries view list & keyset pagination
	statusFilter *mygoui.Signal[DeliveryFilterStatus]
	listState    *mygoui.Signal[deliveriesListState]
	loadedPages  int

	// Selected delivery inspector
	selectedDeliveryID *mygoui.Signal[string]
	detailState        *mygoui.Signal[deliveryDetailState]
	deliveryFeedback   *mygoui.Signal[string]
	deliveryError      *mygoui.Signal[string]

	// Unknown terminal state secondary checkbox confirmation modal
	unknownConfirmOpen    *mygoui.Signal[bool]
	unknownConfirmChecked *mygoui.Signal[bool]
	unknownConfirmTarget  *mygoui.Signal[*unknownResendTarget]

	// Lightweight bounded title cache to avoid redundant message reads during list rendering (P2-15)
	messageTitleCache   map[string]string
	messageTitleOrder   []string
	lastClearedPruneGen uint64
	staleHidden         bool
}

func newDeliveriesController(svc *application.AppService, inbox *inboxController, opts MainViewOptions) *deliveriesController {
	limit := opts.DeliveryPageLimit
	if limit < domain.MinListLimit || limit > domain.MaxListLimit {
		limit = defaultDeliveryPageLimit
	}
	return &deliveriesController{
		svc:               svc,
		inbox:             inbox,
		pageLimit:         limit,
		loadedPages:       1,
		pluginNames:       make(map[string]string),
		messageTitleCache: make(map[string]string),
	}
}

func (d *deliveriesController) init() {
	activeOpts := d.loadTargetCatalog()
	initialSelectedTarget := ""
	initialSelectedInstance := ""
	if len(activeOpts) > 0 {
		initialSelectedTarget = activeOpts[0].TargetID
		initialSelectedInstance = activeOpts[0].InstanceID
	}

	// Cross-restart reconciliation: check all persisted pending_dispatches by request_id.
	// Matched intents (existing delivery) settle automatically; unmatched intents are NEVER
	// silently replayed and are surfaced explicitly for human cleanup or manual resend.
	unresolved, autoNotice := d.reconcilePendingDispatchesRaw()

	// Default filter is "unknown" per docs/specs/desktop.md §6.2.
	initialList := d.queryDeliveryPages(DeliveryFilterUnknown, 1)
	var (
		initialSelectedDeliveryID string
		initialDetail             deliveryDetailState
	)
	if len(initialList.items) > 0 {
		initialSelectedDeliveryID = initialList.items[0].Delivery.ID
		initialDetail = d.loadDeliveryDetailRaw(initialSelectedDeliveryID)
	}

	d.activeTargets = mygoui.NewSignalFunc(activeOpts, targetOptionsEqual)
	d.showDeliveriesUI = mygoui.NewSignal(d.hasInstalledTarget || d.hasAnyDeliveryHistory() || len(unresolved) > 0)
	d.selectedDispatchTarget = mygoui.NewSignal(initialSelectedTarget)
	d.selectedDispatchTargetInstance = mygoui.NewSignal(initialSelectedInstance)
	d.dispatchExpanded = mygoui.NewSignal(false)
	d.dispatchFeedback = mygoui.NewSignal("")
	d.dispatchError = mygoui.NewSignal("")

	d.unresolvedPending = mygoui.NewSignalFunc(unresolved, unresolvedPendingEqual)
	d.autoReconciledNotice = mygoui.NewSignal(autoNotice)

	d.statusFilter = mygoui.NewSignal(DeliveryFilterUnknown)
	d.listState = mygoui.NewSignalFunc(initialList, deliveriesListStateEqual)

	d.selectedDeliveryID = mygoui.NewSignal(initialSelectedDeliveryID)
	d.detailState = mygoui.NewSignalFunc(initialDetail, deliveryDetailStateEqual)
	d.deliveryFeedback = mygoui.NewSignal("")
	d.deliveryError = mygoui.NewSignal("")

	d.unknownConfirmOpen = mygoui.NewSignal(false)
	d.unknownConfirmChecked = mygoui.NewSignal(false)
	d.unknownConfirmTarget = mygoui.NewSignalFunc[*unknownResendTarget](nil, unknownResendTargetEqual)
}

func (d *deliveriesController) deletePendingDispatch(ctx context.Context, requestID string) error {
	if d.inbox != nil && d.inbox.opts.deletePendingDispatch != nil {
		return d.inbox.opts.deletePendingDispatch(ctx, requestID)
	}
	return d.svc.DeletePendingDispatch(ctx, requestID)
}

func (d *deliveriesController) loadTargetCatalog() []targetOption {
	ctx := context.Background()
	pNames := make(map[string]string)
	hasTargetPlugin := false
	if plugins, err := d.svc.ListPlugins(ctx, domain.Ptr(domain.PluginKindTarget)); err == nil {
		hasTargetPlugin = len(plugins) > 0
		for _, p := range plugins {
			if strings.TrimSpace(p.DisplayName) != "" {
				pNames[p.InstanceID] = p.DisplayName
			}
		}
	}
	d.pluginNames = pNames

	allTargets, err := d.svc.ListTargetConfigs(ctx, true)
	if err != nil {
		d.allTargets = nil
		d.hasInstalledTarget = hasTargetPlugin
		return []targetOption{}
	}
	d.allTargets = allTargets

	active := make([]targetOption, 0, len(allTargets))
	for _, cfg := range allTargets {
		if cfg.DeletedAt != nil {
			continue
		}
		active = append(active, targetOption{
			TargetID:         cfg.TargetID,
			InstanceID:       cfg.InstanceID,
			DisplayName:      formatTargetDisplayName(cfg.TargetID, cfg.InstanceID, allTargets, pNames),
			Idempotency:      cfg.Idempotency,
			MaxAttempts:      cfg.MaxAttempts,
			ConfigRevision:   cfg.ConfigRevision,
			PluginInstanceID: cfg.PluginInstanceID,
		})
	}
	d.hasInstalledTarget = hasTargetPlugin || len(active) > 0
	sort.Slice(active, func(i, j int) bool {
		return active[i].TargetID < active[j].TargetID
	})
	return active
}

func (d *deliveriesController) hasAnyDeliveryHistory() bool {
	ctx, cancel := context.WithTimeout(context.Background(), eventBusRefreshTimeout)
	defer cancel()
	exists, err := d.svc.HasAnyDeliveryHistory(ctx)
	return err == nil && exists
}

// refreshDeliveriesVisibility recomputes whether delivery navigation and inbox dispatch
// controls should be visible: true iff any Target plugin/config is installed, any delivery
// history exists, or any unresolved pending dispatch intent exists. If the user is currently
// on SectionDeliveries when visibility becomes false (e.g. after uninstalling the last Target),
// smoothly fall back to SectionInbox.
func (d *deliveriesController) refreshDeliveriesVisibility() {
	if d.showDeliveriesUI == nil {
		return
	}
	hasPending := d.unresolvedPending != nil && len(d.unresolvedPending.Peek()) > 0
	show := d.hasInstalledTarget || d.hasAnyDeliveryHistory() || hasPending
	d.showDeliveriesUI.Set(show)
	if !show && d.inbox != nil && d.inbox.activeSection != nil &&
		d.inbox.activeSection.Peek() == SectionDeliveries &&
		d.inbox.opts.DeliveriesView == nil {
		d.inbox.NavigateToSection(SectionInbox)
	}
}

func (d *deliveriesController) refreshTargetCatalog() {
	active := d.loadTargetCatalog()
	d.activeTargets.Set(active)
	curTarget := d.selectedDispatchTarget.Peek()
	curInst := d.selectedDispatchTargetInstance.Peek()

	if curTarget != "" {
		// R2-A: Selected target remains valid ONLY if the exact (TargetID, InstanceID) pair is still active.
		// If A was deleted or deleted-and-recreated as same-name B, clear selection rather than hijacking B!
		valid := false
		for _, opt := range active {
			if opt.TargetID == curTarget && (curInst == "" || opt.InstanceID == curInst) {
				if curInst == "" {
					d.selectedDispatchTargetInstance.Set(opt.InstanceID)
				}
				valid = true
				break
			}
		}
		if !valid {
			d.selectedDispatchTarget.Set("")
			d.selectedDispatchTargetInstance.Set("")
			d.selectionInvalidated = true
		}
		d.refreshDeliveriesVisibility()
		return
	}

	// When no target was previously selected (and selection was not invalidated by deletion/recreation),
	// auto-select the first newly added active target for convenience.
	if !d.selectionInvalidated && len(active) > 0 {
		d.selectedDispatchTarget.Set(active[0].TargetID)
		d.selectedDispatchTargetInstance.Set(active[0].InstanceID)
	}
	d.refreshDeliveriesVisibility()
}

func (d *deliveriesController) findActiveTarget(targetID string) *domain.TargetConfig {
	for i := range d.allTargets {
		if d.allTargets[i].TargetID == targetID && d.allTargets[i].DeletedAt == nil {
			cp := d.allTargets[i].Clone()
			return &cp
		}
	}
	return nil
}

func (d *deliveriesController) findBoundTarget(instanceID string) *domain.TargetConfig {
	for i := range d.allTargets {
		if d.allTargets[i].InstanceID == instanceID {
			cp := d.allTargets[i].Clone()
			return &cp
		}
	}
	return nil
}

func (d *deliveriesController) clearMessageTitleCache() {
	clear(d.messageTitleCache)
	d.messageTitleOrder = d.messageTitleOrder[:0]
}

func (d *deliveriesController) syncRetentionPruneCache() bool {
	if d.inbox == nil {
		return false
	}
	curGen := d.inbox.retentionPruneGen.Load()
	if curGen != d.lastClearedPruneGen {
		d.lastClearedPruneGen = curGen
		d.clearMessageTitleCache()
		return true
	}
	return false
}

func (d *deliveriesController) resolveMessageTitle(messageID string) (string, bool) {
	if messageID == "" {
		return "（未知消息）", false
	}
	if title, ok := d.messageTitleCache[messageID]; ok {
		return title, true
	}
	out, err := d.svc.GetMessage(context.Background(), messageID)
	if err != nil {
		return "消息 " + formatShortID(messageID), false
	}
	title := sanitizeUntrustedText(out.Message.Title)
	if strings.TrimSpace(title) == "" {
		title = "（无标题消息）"
	}
	if len(d.messageTitleCache) >= maxMessageTitleCacheEntries {
		for len(d.messageTitleCache) >= maxMessageTitleCacheEntries && len(d.messageTitleOrder) > 0 {
			evictID := d.messageTitleOrder[0]
			d.messageTitleOrder = d.messageTitleOrder[1:]
			delete(d.messageTitleCache, evictID)
		}
		if len(d.messageTitleCache) >= maxMessageTitleCacheEntries {
			d.clearMessageTitleCache()
		}
	}
	d.messageTitleCache[messageID] = title
	d.messageTitleOrder = append(d.messageTitleOrder, messageID)
	return title, true
}

func (d *deliveriesController) reconcilePendingDispatchesRaw() ([]unresolvedPendingItem, string) {
	ctx := context.Background()
	pendingList, err := d.svc.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
	if err != nil {
		return []unresolvedPendingItem{}, ""
	}
	if len(pendingList) == 0 {
		return []unresolvedPendingItem{}, ""
	}

	settledCount := 0
	unresolved := make([]unresolvedPendingItem, 0, len(pendingList))
	for _, pd := range pendingList {
		msgTitle, _ := d.resolveMessageTitle(pd.MessageID)
		targetName := formatTargetDisplayName(pd.TargetID, pd.TargetInstanceID, d.allTargets, d.pluginNames)

		// Reconcile against deliveries by request_id (read + lazy lease settle, zero auto-replay).
		rec, recErr := d.svc.ReconcilePendingDispatch(ctx, pd.RequestID)
		if recErr != nil {
			// R3: Reconcile failed -> strictly forbid resend; only offer "重新核对".
			unresolved = append(unresolved, unresolvedPendingItem{
				Dispatch:     pd,
				State:        PendingIntentReconcileFailed,
				TargetName:   targetName,
				MessageTitle: msgTitle,
				StatusHint:   "核对失败：" + sanitizeUntrustedText(recErr.Error()),
				CanResend:    false,
			})
			continue
		}

		if rec.Found && rec.Delivery != nil {
			// Delivery already exists in SQLite -> settle by deleting the resolved pending intent.
			if delErr := d.deletePendingDispatch(ctx, pd.RequestID); delErr == nil {
				settledCount++
				continue
			} else {
				// R3: Materialized delivery exists, cleanup failed -> strictly forbid resend!
				unresolved = append(unresolved, unresolvedPendingItem{
					Dispatch:          pd,
					State:             PendingIntentReconciledCleanupFailed,
					TargetName:        targetName,
					MessageTitle:      msgTitle,
					MatchedDeliveryID: rec.Delivery.ID,
					StatusHint:        "已落地对应交付，但清理旧未决记录失败：" + sanitizeUntrustedText(delErr.Error()),
					CanResend:         false,
				})
				continue
			}
		}

		// Case 3: Confirmed unmaterialized (!Found). Never auto-replay!
		// R2: Resend is permitted ONLY if the exact original TargetInstanceID is still active.
		activeTarget := d.findActiveTarget(pd.TargetID)
		sameInstanceActive := activeTarget != nil && activeTarget.InstanceID == pd.TargetInstanceID
		statusHint := ""
		if activeTarget == nil {
			statusHint = "原目标当前已删除，禁止重发；可确认后清理该未决意图并返回收件箱重新选择目标。"
		} else if !sameInstanceActive {
			statusHint = "原目标已被删除并重建为新实例，为防止误投新目标已禁止直接重发；请清理该意图并返回收件箱重新选择目标。"
		}

		unresolved = append(unresolved, unresolvedPendingItem{
			Dispatch:           pd,
			State:              PendingIntentUnmaterialized,
			TargetName:         targetName,
			MessageTitle:       msgTitle,
			StatusHint:         statusHint,
			SameInstanceActive: sameInstanceActive,
			CanResend:          sameInstanceActive,
		})
	}

	var notice string
	if settledCount > 0 {
		notice = fmt.Sprintf("已按请求编号自动核对并结清 %d 笔未决外发记录，对应交付已存在（未重复建单）。", settledCount)
	}
	return unresolved, notice
}

// ReconcilePendingDispatches re-checks persisted pending_dispatches against deliveries by
// request_id without ever silently replaying missing write requests.
func (d *deliveriesController) ReconcilePendingDispatches() {
	d.refreshTargetCatalog()
	unresolved, notice := d.reconcilePendingDispatchesRaw()
	d.unresolvedPending.Set(unresolved)
	if notice != "" {
		d.autoReconciledNotice.Set(notice)
	}
	d.refreshDeliveriesFromEventBus()
}

// refreshUnresolvedPendingState reconciles persisted pending_dispatches into the signal
// without auto-replaying any missing delivery.
func (d *deliveriesController) refreshUnresolvedPendingState() {
	unresolved, notice := d.reconcilePendingDispatchesRaw()
	d.unresolvedPending.Set(unresolved)
	if notice != "" {
		d.autoReconciledNotice.Set(notice)
	}
	d.refreshDeliveriesVisibility()
}

// DismissAutoReconciledNotice hides the startup auto-reconciliation info banner.
func (d *deliveriesController) DismissAutoReconciledNotice() {
	d.autoReconciledNotice.Set("")
}

func (d *deliveriesController) buildDeliveryListInput(filter DeliveryFilterStatus, cursor *string) domain.DeliveryListInput {
	spec := deliveryFilterSpecByID(filter)
	return domain.DeliveryListInput{
		Status: spec.Status,
		Limit:  domain.Ptr(d.pageLimit),
		Cursor: cursor,
	}
}

func (d *deliveriesController) queryDeliveryPages(filter DeliveryFilterStatus, pages int) deliveriesListState {
	if pages < 1 {
		pages = 1
	}
	ctx := context.Background()
	var (
		all        []deliveryRowItem
		seen       = make(map[string]struct{})
		cursor     *string
		nextCursor *string
	)
	for page := 0; page < pages; page++ {
		out, err := d.svc.ListDeliveries(ctx, d.buildDeliveryListInput(filter, cursor))
		if err != nil {
			return deliveriesListState{
				errMsg: "读取交付记录失败：" + sanitizeUntrustedText(err.Error()),
			}
		}
		for _, del := range out.Deliveries {
			if _, ok := seen[del.ID]; !ok {
				seen[del.ID] = struct{}{}
				title, _ := d.resolveMessageTitle(del.MessageID)
				all = append(all, deliveryRowItem{
					Delivery:     del,
					TargetName:   formatTargetDisplayName(del.TargetID, del.TargetInstanceID, d.allTargets, d.pluginNames),
					MessageTitle: title,
				})
			}
		}
		nextCursor = out.NextCursor
		if nextCursor == nil {
			break
		}
		cursor = nextCursor
	}
	return deliveriesListState{
		items:      all,
		nextCursor: nextCursor,
	}
}

// SetStatusFilter switches the single core delivery status filter and resets keyset pagination.
func (d *deliveriesController) SetStatusFilter(filter DeliveryFilterStatus) {
	if d.statusFilter.Peek() == filter && d.listState.Peek().errMsg == "" {
		return
	}
	d.deliveryFeedback.Set("")
	d.deliveryError.Set("")
	d.statusFilter.Set(filter)
	d.loadedPages = 1
	d.refreshTargetCatalog()
	next := d.queryDeliveryPages(filter, 1)
	d.listState.Set(next)

	curSel := d.selectedDeliveryID.Peek()
	found := false
	for _, item := range next.items {
		if item.Delivery.ID == curSel {
			found = true
			break
		}
	}
	if !found {
		if len(next.items) > 0 {
			d.SelectDelivery(next.items[0].Delivery.ID)
		} else {
			d.selectedDeliveryID.Set("")
			d.detailState.Set(deliveryDetailState{})
		}
	} else if curSel != "" {
		d.reloadSelectedDelivery(curSel)
	}
}

// ReloadListResetPagination reloads page 1 for the active status filter.
func (d *deliveriesController) ReloadListResetPagination() {
	d.loadedPages = 1
	d.refreshTargetCatalog()
	next := d.queryDeliveryPages(d.statusFilter.Peek(), 1)
	d.listState.Set(next)
	if sel := d.selectedDeliveryID.Peek(); sel != "" {
		d.reloadSelectedDelivery(sel)
	}
}

// LoadMoreDeliveries appends the next keyset page without disturbing selection.
func (d *deliveriesController) LoadMoreDeliveries() {
	cur := d.listState.Peek()
	if cur.nextCursor == nil || cur.errMsg != "" {
		return
	}
	out, err := d.svc.ListDeliveries(context.Background(), d.buildDeliveryListInput(d.statusFilter.Peek(), cur.nextCursor))
	if err != nil {
		d.deliveryError.Set("加载更多交付记录失败：" + sanitizeUntrustedText(err.Error()))
		return
	}
	d.deliveryError.Set("")
	seen := make(map[string]struct{}, len(cur.items)+len(out.Deliveries))
	merged := make([]deliveryRowItem, 0, len(cur.items)+len(out.Deliveries))
	for _, item := range cur.items {
		seen[item.Delivery.ID] = struct{}{}
		merged = append(merged, item)
	}
	for _, del := range out.Deliveries {
		if _, ok := seen[del.ID]; !ok {
			seen[del.ID] = struct{}{}
			title, _ := d.resolveMessageTitle(del.MessageID)
			merged = append(merged, deliveryRowItem{
				Delivery:     del,
				TargetName:   formatTargetDisplayName(del.TargetID, del.TargetInstanceID, d.allTargets, d.pluginNames),
				MessageTitle: title,
			})
		}
	}
	d.loadedPages++
	d.listState.Set(deliveriesListState{
		items:      merged,
		nextCursor: out.NextCursor,
	})
}

// SelectDelivery selects a delivery and loads its full detail snapshot.
func (d *deliveriesController) SelectDelivery(deliveryID string) {
	if deliveryID == "" {
		return
	}
	d.deliveryFeedback.Set("")
	d.deliveryError.Set("")
	d.selectedDeliveryID.Set(deliveryID)
	d.reloadSelectedDelivery(deliveryID)
}

// JumpToDelivery switches to the Deliveries view showing deliveryID via NavigateToSection (P2-15).
func (d *deliveriesController) JumpToDelivery(deliveryID string) {
	if deliveryID == "" {
		return
	}
	if d.inbox != nil {
		d.inbox.NavigateToSection(SectionDeliveries)
	}
	d.SetStatusFilter(DeliveryFilterAll)
	d.SelectDelivery(deliveryID)
}

func (d *deliveriesController) loadDeliveryDetailRaw(deliveryID string) deliveryDetailState {
	if deliveryID == "" {
		return deliveryDetailState{}
	}
	del, err := d.svc.GetDelivery(context.Background(), deliveryID)
	if err != nil {
		return deliveryDetailState{
			loaded: false,
			errMsg: "加载交付详情失败：" + sanitizeUntrustedText(err.Error()),
		}
	}
	msgTitle, msgAvail := d.resolveMessageTitle(del.MessageID)
	boundTarget := d.findBoundTarget(del.TargetInstanceID)
	activeTarget := d.findActiveTarget(del.TargetID)
	verText, verWarn := describeTargetConfigVersion(del, boundTarget, activeTarget)
	targetName := formatTargetDisplayName(del.TargetID, del.TargetInstanceID, d.allTargets, d.pluginNames)

	sameInstance := activeTarget != nil && activeTarget.InstanceID == del.TargetInstanceID
	blockedReason := ""
	if activeTarget == nil {
		blockedReason = "原目标已删除，无法直接重发；请返回收件箱重新选择活跃目标。"
	} else if !sameInstance {
		blockedReason = "原目标已删除并重建为新实例，为防止误投已禁止直接重发；请返回收件箱重新显式选择目标。"
	}

	return deliveryDetailState{
		loaded:                true,
		delivery:              del,
		targetName:            targetName,
		messageTitle:          msgTitle,
		messageAvailable:      msgAvail,
		configVersionText:     verText,
		configVersionWarn:     verWarn,
		targetActive:          activeTarget != nil,
		canResendSameInstance: sameInstance,
		resendBlockedReason:   blockedReason,
	}
}

func (d *deliveriesController) reloadSelectedDelivery(deliveryID string) {
	d.detailState.Set(d.loadDeliveryDetailRaw(deliveryID))
}

// OnSectionEntered refreshes the Deliveries view on demand when navigating to SectionDeliveries (P2-15).
func (d *deliveriesController) OnSectionEntered() {
	d.syncRetentionPruneCache()
	d.ReconcilePendingDispatches()
	if d.staleHidden {
		d.staleHidden = false
		d.refreshDeliveriesListAndDetail()
	}
}

func (d *deliveriesController) refreshDeliveriesListAndDetail() {
	next := d.queryDeliveryPages(d.statusFilter.Peek(), d.loadedPages)
	d.listState.Set(next)

	selID := d.selectedDeliveryID.Peek()
	if selID != "" {
		if _, err := d.svc.GetDelivery(context.Background(), selID); err != nil && domain.IsErrorCode(err, domain.ErrCodeNotFound) {
			if len(next.items) > 0 {
				d.SelectDelivery(next.items[0].Delivery.ID)
			} else {
				d.selectedDeliveryID.Set("")
				d.detailState.Set(deliveryDetailState{})
			}
			return
		}
		d.reloadSelectedDelivery(selID)
	} else if len(next.items) > 0 {
		d.SelectDelivery(next.items[0].Delivery.ID)
	}
}

// refreshDeliveriesFromEventBus refreshes the Deliveries view and selected detail smoothly
// whenever a delivery.% domain event commits or retention prunes entities, deferring full list
// queries until SectionDeliveries is visible (P1-17, P2-15).
func (d *deliveriesController) refreshDeliveriesFromEventBus() {
	if d.inbox == nil || d.inbox.closed.Load() || !d.inbox.ready.Load() {
		return
	}
	d.syncRetentionPruneCache()
	d.refreshTargetCatalog()

	// Refresh unresolved pending intents display without auto-replaying anything.
	unresolved, _ := d.reconcilePendingDispatchesRaw()
	d.unresolvedPending.Set(unresolved)
	d.refreshDeliveriesVisibility()

	if d.inbox.activeSection.Peek() != SectionDeliveries {
		d.staleHidden = true
		return
	}
	d.staleHidden = false
	d.refreshDeliveriesListAndDetail()
}

// SelectDispatchTarget picks the active target (binding both target_id and immutable
// instance_id per R2-A) for outbound dispatch in the Inbox detail pane.
func (d *deliveriesController) SelectDispatchTarget(targetID, instanceID string) {
	d.dispatchError.Set("")
	d.dispatchFeedback.Set("")
	d.selectionInvalidated = false
	d.selectedDispatchTarget.Set(targetID)
	d.selectedDispatchTargetInstance.Set(instanceID)
}

// DispatchSelectedMessage initiates an outbound dispatch for the currently selected inbox message.
// R2-A: Verifies the selected (target_id, instance_id) is still active; if deleted or replaced by a
// recreated same-name target B, aborts immediately, clears selection, and prompts explicit re-selection.
// R1: Before dispatching, checks SQLite for any existing terminal "unknown" delivery for the active
// (message_id, target_instance_id); if found, opens the shared unknown secondary confirmation modal.
func (d *deliveriesController) DispatchSelectedMessage() {
	det := d.inbox.detail.Peek()
	if !det.loaded {
		return
	}
	targetID := d.selectedDispatchTarget.Peek()
	expectedInstanceID := d.selectedDispatchTargetInstance.Peek()
	if targetID == "" {
		d.dispatchError.Set("请先选择一个活跃外发目标")
		return
	}

	d.refreshTargetCatalog()
	activeTarget := d.findActiveTarget(targetID)
	if activeTarget == nil || (expectedInstanceID != "" && activeTarget.InstanceID != expectedInstanceID) {
		d.selectedDispatchTarget.Set("")
		d.selectedDispatchTargetInstance.Set("")
		d.selectionInvalidated = true
		d.dispatchFeedback.Set("")
		d.dispatchError.Set("所选目标已删除或已重建为新实例，为防止误投已中止外发；请重新显式选择活跃目标")
		return
	}

	// Dispatch the exact currently viewed observation snapshot (selectedMessageID),
	// verifying it belongs to the currently selected entity before creating any delivery.
	if det.entity.ID == "" || det.entity.ID != d.inbox.selectedEntityID.Peek() {
		return
	}
	targetMsgID := det.viewingMessage.ID
	if targetMsgID == "" || det.viewingMessage.EntityID != det.entity.ID {
		return
	}
	if selMsgID := d.inbox.selectedMessageID.Peek(); selMsgID != "" && selMsgID != targetMsgID {
		return
	}

	// R1: Always check core SQLite for terminal "unknown" deliveries for (message_id, target_id)
	// matching the active target instance before creating any new delivery.
	existingUnknown, err := d.findLatestUnknownDeliveryForInstance(targetMsgID, activeTarget.TargetID, activeTarget.InstanceID)
	if err != nil {
		d.dispatchFeedback.Set("")
		d.dispatchError.Set("核查历史交付状态失败：" + sanitizeUntrustedText(err.Error()))
		return
	}
	if existingUnknown != nil {
		d.dispatchError.Set("")
		d.dispatchFeedback.Set("")
		d.openUnknownResendDialog(*existingUnknown, *activeTarget, true)
		return
	}

	del, dispatchErr, cleanupErr := d.executeDispatchForInstance(targetMsgID, activeTarget.TargetID, activeTarget.InstanceID, 0)
	if dispatchErr != nil {
		d.dispatchFeedback.Set("")
		d.dispatchError.Set("发起外发失败：" + sanitizeUntrustedText(dispatchErr.Error()))
		return
	}
	if cleanupErr != nil {
		d.dispatchFeedback.Set("")
		d.dispatchError.Set(fmt.Sprintf("已创建交付 %s，但清理临时未决记录失败：%s（请稍后重试清理）", formatShortID(del.ID), sanitizeUntrustedText(cleanupErr.Error())))
		return
	}
	d.dispatchError.Set("")
	if det.entity.ObservationSeq > 1 && det.viewingMessage.ObservationSeq > 0 {
		d.dispatchFeedback.Set(fmt.Sprintf("已外发快照 #%d · 创建交付 %s（请求编号 %s）", det.viewingMessage.ObservationSeq, formatShortID(del.ID), formatShortID(del.RequestID)))
	} else {
		d.dispatchFeedback.Set(fmt.Sprintf("已创建交付 %s（请求编号 %s）", formatShortID(del.ID), formatShortID(del.RequestID)))
	}
}

func (d *deliveriesController) findLatestUnknownDeliveryForInstance(
	messageID string,
	targetID string,
	targetInstanceID string,
) (*domain.Delivery, error) {
	ctx := context.Background()
	var cursor *string
	for {
		out, err := d.svc.ListDeliveries(ctx, domain.DeliveryListInput{
			MessageID: domain.Ptr(messageID),
			TargetID:  domain.Ptr(targetID),
			Status:    domain.Ptr(domain.DeliveryStatusUnknown),
			Limit:     domain.Ptr(domain.MaxListLimit),
			Cursor:    cursor,
		})
		if err != nil {
			return nil, err
		}
		for i := range out.Deliveries {
			if out.Deliveries[i].TargetInstanceID == targetInstanceID {
				cp := out.Deliveries[i].Clone()
				return &cp, nil
			}
		}
		if out.NextCursor == nil {
			return nil, nil
		}
		cursor = out.NextCursor
	}
}

// executeDispatchForInstance implements the strict PR-4b two-step outbound intent protocol
// with strict R2 target instance binding and optional R2-B atomic ExpectedConfigRevision CAS:
//  1. Verify active target exists and matches expectedInstanceID (preventing reroute after delete+recreate).
//  2. Generate a brand-new unique request_id and persist a pending_dispatches row bound to that instance FIRST.
//  3. Invoke CreateDelivery with that exact request_id and ExpectedConfigRevision inside BEGIN IMMEDIATE.
//  4. If CreateDelivery is rejected due to ExpectedConfigRevision conflict (zero writes), clean up the unused
//     temporary intent; otherwise, after CreateDelivery commits, delete that specific request_id from
//     pending_dispatches and surface any cleanup error honestly (R3).
func (d *deliveriesController) executeDispatchForInstance(
	messageID string,
	targetID string,
	expectedInstanceID string,
	expectedConfigRevision int64,
) (domain.Delivery, error, error) {
	ctx := context.Background()
	d.refreshTargetCatalog()

	activeTarget := d.findActiveTarget(targetID)
	if activeTarget == nil {
		return domain.Delivery{}, fmt.Errorf("原目标已删除，无法发送；请返回收件箱重新选择活跃目标"), nil
	}
	if expectedInstanceID != "" && activeTarget.InstanceID != expectedInstanceID {
		return domain.Delivery{}, fmt.Errorf("原目标已被删除并重建为新实例，为防止误投新目标已禁止直接重发；请返回收件箱重新显式选择目标"), nil
	}

	reqID := d.svc.NextRequestID()
	pd, err := d.svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID:        reqID,
		MessageID:        messageID,
		TargetID:         activeTarget.TargetID,
		TargetInstanceID: activeTarget.InstanceID,
	})
	if err != nil {
		return domain.Delivery{}, err, nil
	}

	d.refreshUnresolvedPendingState()

	if d.inbox != nil && d.inbox.opts.beforeDeliveryCreate != nil {
		if hookErr := d.inbox.opts.beforeDeliveryCreate(pd); hookErr != nil {
			d.refreshUnresolvedPendingState()
			return domain.Delivery{}, hookErr, nil
		}
	}

	out, err := d.svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID:              messageID,
		TargetID:               activeTarget.TargetID,
		RequestID:              reqID,
		ExpectedConfigRevision: expectedConfigRevision,
	})
	if err != nil {
		if expectedConfigRevision > 0 && domain.IsErrorCode(err, domain.ErrCodeConflict) {
			// R2-B: Atomic BEGIN IMMEDIATE CAS rejected the write with zero deliveries created;
			// discard the unused temporary intent so no stale row lingers while user re-confirms.
			_ = d.deletePendingDispatch(ctx, reqID)
		}
		d.refreshUnresolvedPendingState()
		return domain.Delivery{}, err, nil
	}

	cleanupErr := d.deletePendingDispatch(ctx, reqID)
	d.refreshUnresolvedPendingState()
	d.inbox.refreshSelectedMessageDeliveries()
	d.refreshDeliveriesFromEventBus()
	return out.Delivery, nil, cleanupErr
}

// DismissPendingDispatch deletes a pending dispatch intent after explicit human action
// (also used as "重试清理" for reconciled_cleanup_failed rows).
func (d *deliveriesController) DismissPendingDispatch(requestID string) {
	if requestID == "" {
		return
	}
	if err := d.deletePendingDispatch(context.Background(), requestID); err != nil {
		msg := "清理未决意图失败：" + sanitizeUntrustedText(err.Error())
		d.deliveryFeedback.Set("")
		d.dispatchFeedback.Set("")
		d.deliveryError.Set(msg)
		d.dispatchError.Set(msg)
		d.refreshUnresolvedPendingState()
		return
	}
	d.deliveryError.Set("")
	d.dispatchError.Set("")
	fb := fmt.Sprintf("已清理未决意图（请求编号 %s）", formatShortID(requestID))
	d.deliveryFeedback.Set(fb)
	d.dispatchFeedback.Set(fb)
	d.refreshUnresolvedPendingState()
}

// ResendPendingDispatch atomically replaces an unmaterialized pending_dispatches intent
// with a brand-new delivery inside a single BEGIN IMMEDIATE transaction (R2 + R3):
//  1. Pre-check ReconcilePendingDispatch so already-materialized intents settle or enter
//     reconciled_cleanup_failed without ever attempting a duplicate delivery.
//  2. Inside CreateDeliveryReplacingPendingDispatch (one BEGIN IMMEDIATE tx), SQLite
//     re-verifies OldRequestID has no delivery, verifies active target matches
//     pd.TargetInstanceID, inserts the new delivery under NewRequestID, and deletes
//     OldRequestID atomically — eliminating cross-restart split-state duplication.
func (d *deliveriesController) ResendPendingDispatch(oldRequestID string) {
	if oldRequestID == "" {
		return
	}
	ctx := context.Background()

	// Pre-reconcile so already-materialized rows transition to settled or reconciled_cleanup_failed cleanly.
	rec, recErr := d.svc.ReconcilePendingDispatch(ctx, oldRequestID)
	if recErr != nil {
		msg := "重发前核对失败，已中止重发：" + sanitizeUntrustedText(recErr.Error())
		d.deliveryFeedback.Set("")
		d.dispatchFeedback.Set("")
		d.deliveryError.Set(msg)
		d.dispatchError.Set(msg)
		d.refreshUnresolvedPendingState()
		return
	}
	if rec.Found && rec.Delivery != nil {
		if delErr := d.deletePendingDispatch(ctx, oldRequestID); delErr != nil {
			msg := fmt.Sprintf("核对发现对应交付 %s 已存在（已阻止重复建单），但清理旧未决记录失败：%s", formatShortID(rec.Delivery.ID), sanitizeUntrustedText(delErr.Error()))
			d.deliveryFeedback.Set("")
			d.dispatchFeedback.Set("")
			d.deliveryError.Set(msg)
			d.dispatchError.Set(msg)
		} else {
			fb := fmt.Sprintf("核对发现对应交付 %s 已存在，已自动结清旧记录（未重复建单）", formatShortID(rec.Delivery.ID))
			d.deliveryError.Set("")
			d.dispatchError.Set("")
			d.deliveryFeedback.Set(fb)
			d.dispatchFeedback.Set(fb)
		}
		d.refreshUnresolvedPendingState()
		d.refreshDeliveriesFromEventBus()
		return
	}

	var pd domain.PendingDispatch
	if rec.Dispatch != nil {
		pd = *rec.Dispatch
	} else {
		var err error
		pd, err = d.svc.GetPendingDispatch(ctx, oldRequestID)
		if err != nil {
			msg := "读取未决意图失败：" + sanitizeUntrustedText(err.Error())
			d.deliveryFeedback.Set("")
			d.dispatchFeedback.Set("")
			d.deliveryError.Set(msg)
			d.dispatchError.Set(msg)
			return
		}
	}

	// R2: Pre-check original target instance before entering write transaction for crisp localized messaging.
	d.refreshTargetCatalog()
	activeTarget := d.findActiveTarget(pd.TargetID)
	if activeTarget == nil {
		msg := "手动重新发送失败：原目标已删除，无法发送；请清理该意图并返回收件箱重新选择活跃目标"
		d.deliveryFeedback.Set("")
		d.dispatchFeedback.Set("")
		d.deliveryError.Set(msg)
		d.dispatchError.Set(msg)
		d.refreshUnresolvedPendingState()
		return
	}
	if activeTarget.InstanceID != pd.TargetInstanceID {
		msg := "手动重新发送失败：原目标已被删除并重建为新实例，为防止误投新目标已禁止直接重发；请清理该意图并返回收件箱重新显式选择目标"
		d.deliveryFeedback.Set("")
		d.dispatchFeedback.Set("")
		d.deliveryError.Set(msg)
		d.dispatchError.Set(msg)
		d.refreshUnresolvedPendingState()
		return
	}

	newReqID := d.svc.NextRequestID()
	if d.inbox != nil && d.inbox.opts.beforeDeliveryCreate != nil {
		if hookErr := d.inbox.opts.beforeDeliveryCreate(domain.PendingDispatch{
			RequestID:        newReqID,
			MessageID:        pd.MessageID,
			TargetID:         pd.TargetID,
			TargetInstanceID: pd.TargetInstanceID,
			Status:           domain.PendingDispatchStatusPending,
		}); hookErr != nil {
			msg := "手动重新发送失败：" + sanitizeUntrustedText(hookErr.Error())
			d.deliveryFeedback.Set("")
			d.dispatchFeedback.Set("")
			d.deliveryError.Set(msg)
			d.dispatchError.Set(msg)
			d.refreshUnresolvedPendingState()
			return
		}
	}

	// R3: Single BEGIN IMMEDIATE transaction atomically creates the replacement delivery and deletes oldRequestID.
	out, err := d.svc.CreateDeliveryReplacingPendingDispatch(ctx, domain.DeliveryCreateReplacingPendingDispatchInput{
		OldRequestID:           oldRequestID,
		NewRequestID:           newReqID,
		MessageID:              pd.MessageID,
		TargetID:               pd.TargetID,
		ExpectedTargetInstance: pd.TargetInstanceID,
	})
	if err != nil {
		msg := "手动重新发送失败：" + sanitizeUntrustedText(err.Error())
		d.deliveryFeedback.Set("")
		d.dispatchFeedback.Set("")
		d.deliveryError.Set(msg)
		d.dispatchError.Set(msg)
		d.refreshUnresolvedPendingState()
		d.refreshDeliveriesFromEventBus()
		return
	}

	d.refreshUnresolvedPendingState()
	d.inbox.refreshSelectedMessageDeliveries()
	d.refreshDeliveriesFromEventBus()
	d.deliveryError.Set("")
	d.dispatchError.Set("")
	fb := fmt.Sprintf("已以新请求创建交付 %s（原未决意图已原子结清）", formatShortID(out.Delivery.ID))
	d.deliveryFeedback.Set(fb)
	d.dispatchFeedback.Set(fb)
}

func (d *deliveriesController) openUnknownResendDialog(del domain.Delivery, activeTarget domain.TargetConfig, fromInbox bool) {
	msgTitle, _ := d.resolveMessageTitle(del.MessageID)
	targetName := formatTargetDisplayName(del.TargetID, del.TargetInstanceID, d.allTargets, d.pluginNames)
	d.unknownConfirmChecked.Set(false)
	d.unknownConfirmTarget.Set(&unknownResendTarget{
		Delivery:               del.Clone(),
		TargetName:             targetName,
		MessageTitle:           msgTitle,
		ExpectedInstanceID:     activeTarget.InstanceID,
		ExpectedConfigRevision: activeTarget.ConfigRevision,
		RevisionDriftNotice:    "",
		RevisionCheckCount:     0,
		FromInbox:              fromInbox,
	})
	d.unknownConfirmOpen.Set(true)
}

// RequestUnknownResend opens the mandatory secondary checkbox confirmation modal for an
// unknown terminal delivery bound strictly to its original TargetInstanceID (R2).
func (d *deliveriesController) RequestUnknownResend(del domain.Delivery) {
	if del.Status != domain.DeliveryStatusUnknown {
		return
	}
	d.refreshTargetCatalog()
	activeTarget := d.findActiveTarget(del.TargetID)
	if activeTarget == nil {
		d.deliveryFeedback.Set("")
		d.deliveryError.Set("原目标已删除，无法对该目标再次外发；请返回收件箱重新选择活跃目标")
		d.reloadSelectedDelivery(del.ID)
		return
	}
	if activeTarget.InstanceID != del.TargetInstanceID {
		d.deliveryFeedback.Set("")
		d.deliveryError.Set("原目标已删除并重建为新实例，为防止误投新目标已禁止直接再次外发；请返回收件箱重新显式选择目标")
		d.reloadSelectedDelivery(del.ID)
		return
	}
	d.deliveryError.Set("")
	d.openUnknownResendDialog(del, *activeTarget, false)
}

// CancelUnknownResend closes the unknown confirmation modal and resets its checkbox.
func (d *deliveriesController) CancelUnknownResend() {
	d.unknownConfirmOpen.Set(false)
	d.unknownConfirmChecked.Set(false)
	d.unknownConfirmTarget.Set(nil)
}

// ConfirmUnknownResend creates a brand-new delivery ONLY when:
//  1. The user explicitly checked the confirmation checkbox;
//  2. The original TargetInstanceID is still active (R2: refuses deleted or recreated instance B);
//  3. The active target's config_revision has not changed since the modal was shown (R2: on drift,
//     refreshes the modal with the new version and requires explicit re-check before dispatching).
func (d *deliveriesController) ConfirmUnknownResend() {
	if !d.unknownConfirmChecked.Peek() {
		return
	}
	target := d.unknownConfirmTarget.Peek()
	if target == nil {
		d.CancelUnknownResend()
		return
	}

	// R2: Re-verify live target identity & config_revision at confirmation time.
	d.refreshTargetCatalog()
	liveActive := d.findActiveTarget(target.Delivery.TargetID)
	if liveActive == nil || liveActive.InstanceID != target.ExpectedInstanceID {
		d.CancelUnknownResend()
		msg := "原目标已删除或已重建为新实例，为防止误投新目标已中止再次外发；请返回收件箱重新显式选择目标"
		if target.FromInbox {
			d.dispatchFeedback.Set("")
			d.dispatchError.Set(msg)
		} else {
			d.deliveryFeedback.Set("")
			d.deliveryError.Set(msg)
			d.reloadSelectedDelivery(target.Delivery.ID)
		}
		return
	}

	if liveActive.ConfigRevision != target.ExpectedConfigRevision {
		// Same instance, but config_revision drifted while modal was open -> force explicit re-confirm!
		prevRev := target.ExpectedConfigRevision
		updated := *target
		updated.ExpectedConfigRevision = liveActive.ConfigRevision
		updated.TargetName = formatTargetDisplayName(liveActive.TargetID, liveActive.InstanceID, d.allTargets, d.pluginNames)
		updated.RevisionCheckCount++
		updated.RevisionDriftNotice = fmt.Sprintf(
			"确认期间该目标配置已由 v%d 更新至 v%d，已暂停提交。请重新核对最新配置版本并再次勾选确认。",
			prevRev,
			liveActive.ConfigRevision,
		)
		d.unknownConfirmChecked.Set(false)
		d.unknownConfirmTarget.Set(&updated)
		return
	}

	// R2-B: Pass ExpectedConfigRevision into SQLite's BEGIN IMMEDIATE transaction so any
	// concurrent revision bump between confirmation and write is rejected atomically with zero writes.
	del, dispatchErr, cleanupErr := d.executeDispatchForInstance(
		target.Delivery.MessageID,
		target.Delivery.TargetID,
		target.ExpectedInstanceID,
		target.ExpectedConfigRevision,
	)
	if dispatchErr != nil {
		if domain.IsErrorCode(dispatchErr, domain.ErrCodeConflict) {
			d.refreshTargetCatalog()
			liveNow := d.findActiveTarget(target.Delivery.TargetID)
			if liveNow != nil && liveNow.InstanceID == target.ExpectedInstanceID && liveNow.ConfigRevision != target.ExpectedConfigRevision {
				// Atomic CAS caught concurrent config_revision drift -> keep modal open, refresh version, reset checkbox!
				prevRev := target.ExpectedConfigRevision
				updated := *target
				updated.ExpectedConfigRevision = liveNow.ConfigRevision
				updated.TargetName = formatTargetDisplayName(liveNow.TargetID, liveNow.InstanceID, d.allTargets, d.pluginNames)
				updated.RevisionCheckCount++
				updated.RevisionDriftNotice = fmt.Sprintf(
					"提交期间该目标配置已由 v%d 更新至 v%d，写事务已原子拦截建单。请重新核对最新配置版本并再次勾选确认。",
					prevRev,
					liveNow.ConfigRevision,
				)
				d.unknownConfirmChecked.Set(false)
				d.unknownConfirmTarget.Set(&updated)
				d.unknownConfirmOpen.Set(true)
				return
			}
		}

		d.CancelUnknownResend()
		msg := "再次外发失败：" + sanitizeUntrustedText(dispatchErr.Error())
		if target.FromInbox {
			d.dispatchFeedback.Set("")
			d.dispatchError.Set(msg)
		} else {
			d.deliveryFeedback.Set("")
			d.deliveryError.Set(msg)
			d.reloadSelectedDelivery(target.Delivery.ID)
		}
		return
	}

	d.CancelUnknownResend()
	if cleanupErr != nil {
		msg := fmt.Sprintf("已确认再次外发并创建交付 %s，但清理临时未决记录失败：%s（请稍后重试清理）", formatShortID(del.ID), sanitizeUntrustedText(cleanupErr.Error()))
		if target.FromInbox {
			d.dispatchFeedback.Set("")
			d.dispatchError.Set(msg)
		} else {
			d.deliveryFeedback.Set("")
			d.deliveryError.Set(msg)
		}
		return
	}

	fb := fmt.Sprintf("已确认再次外发，新建交付 %s（请求编号 %s）", formatShortID(del.ID), formatShortID(del.RequestID))
	if target.FromInbox {
		d.dispatchError.Set("")
		d.dispatchFeedback.Set(fb)
	} else {
		// P1-18: SelectDelivery clears feedback/error, so select first then set success feedback.
		d.SelectDelivery(del.ID)
		d.deliveryError.Set("")
		d.deliveryFeedback.Set(fb)
	}
}

// ResendFailedDelivery directly creates a brand-new delivery for a failed terminal delivery
// WITHOUT opening the unknown confirmation modal, while strictly enforcing original instance
// binding (R2: refuses rerouting to a deleted-and-recreated target instance B).
func (d *deliveriesController) ResendFailedDelivery(del domain.Delivery) {
	if del.Status != domain.DeliveryStatusFailed {
		return
	}
	newDel, dispatchErr, cleanupErr := d.executeDispatchForInstance(del.MessageID, del.TargetID, del.TargetInstanceID, 0)
	if dispatchErr != nil {
		d.deliveryFeedback.Set("")
		d.deliveryError.Set("重新发送失败：" + sanitizeUntrustedText(dispatchErr.Error()))
		d.reloadSelectedDelivery(del.ID)
		return
	}
	if cleanupErr != nil {
		d.deliveryFeedback.Set("")
		d.deliveryError.Set(fmt.Sprintf("已重新发送并创建交付 %s，但清理临时未决记录失败：%s（请稍后重试清理）", formatShortID(newDel.ID), sanitizeUntrustedText(cleanupErr.Error())))
		return
	}
	// P1-18: SelectDelivery clears feedback/error, so select first then set success feedback.
	d.SelectDelivery(newDel.ID)
	d.deliveryError.Set("")
	d.deliveryFeedback.Set(fmt.Sprintf("已重新发送，新建交付 %s（请求编号 %s）", formatShortID(newDel.ID), formatShortID(newDel.RequestID)))
}

// PendingForMessage filters unresolved pending dispatches belonging to messageID.
func (d *deliveriesController) PendingForMessage(messageID string) []unresolvedPendingItem {
	if messageID == "" {
		return nil
	}
	all := d.unresolvedPending.Get()
	var matched []unresolvedPendingItem
	for _, item := range all {
		if item.Dispatch.MessageID == messageID {
			matched = append(matched, item)
		}
	}
	return matched
}

func formatDeliveriesLoadedStatus(st deliveriesListState) string {
	if st.errMsg != "" {
		return "读取失败"
	}
	if st.nextCursor != nil {
		return fmt.Sprintf("已载入最近 %d+ 条", len(st.items))
	}
	return fmt.Sprintf("已载入 %d 条", len(st.items))
}

func targetOptionsEqual(a, b []targetOption) bool {
	return slices.Equal(a, b)
}

func deliveryRowItemsEqual(a, b []deliveryRowItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].TargetName != b[i].TargetName || a[i].MessageTitle != b[i].MessageTitle {
			return false
		}
		if !deliveryEqual(a[i].Delivery, b[i].Delivery) {
			return false
		}
	}
	return true
}

func deliveriesListStateEqual(a, b deliveriesListState) bool {
	return a.errMsg == b.errMsg &&
		equalOptString(a.nextCursor, b.nextCursor) &&
		deliveryRowItemsEqual(a.items, b.items)
}

func deliveryEqual(a, b domain.Delivery) bool {
	return a.ID == b.ID &&
		a.MessageID == b.MessageID &&
		a.TargetID == b.TargetID &&
		a.TargetInstanceID == b.TargetInstanceID &&
		a.ConfigRevision == b.ConfigRevision &&
		a.TargetIdempotency == b.TargetIdempotency &&
		a.RequestID == b.RequestID &&
		a.Status == b.Status &&
		a.AttemptCount == b.AttemptCount &&
		a.MaxAttempts == b.MaxAttempts &&
		a.SendAttempted == b.SendAttempted &&
		equalOptString(a.ClaimID, b.ClaimID) &&
		equalOptString(a.LeaseExpiresAt, b.LeaseExpiresAt) &&
		equalOptFinalizedBy(a.FinalizedBy, b.FinalizedBy) &&
		bytes.Equal(a.ReceiptJSON, b.ReceiptJSON) &&
		bytes.Equal(a.ErrorJSON, b.ErrorJSON) &&
		a.CreatedAt == b.CreatedAt &&
		a.UpdatedAt == b.UpdatedAt
}

func equalOptFinalizedBy(a, b *domain.FinalizedBy) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func deliveryDetailStateEqual(a, b deliveryDetailState) bool {
	return a.loaded == b.loaded &&
		a.errMsg == b.errMsg &&
		a.targetName == b.targetName &&
		a.messageTitle == b.messageTitle &&
		a.messageAvailable == b.messageAvailable &&
		a.configVersionText == b.configVersionText &&
		a.configVersionWarn == b.configVersionWarn &&
		a.targetActive == b.targetActive &&
		a.canResendSameInstance == b.canResendSameInstance &&
		a.resendBlockedReason == b.resendBlockedReason &&
		deliveryEqual(a.delivery, b.delivery)
}

func unresolvedPendingEqual(a, b []unresolvedPendingItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Dispatch != b[i].Dispatch ||
			a[i].State != b[i].State ||
			a[i].TargetName != b[i].TargetName ||
			a[i].MessageTitle != b[i].MessageTitle ||
			a[i].StatusHint != b[i].StatusHint ||
			a[i].MatchedDeliveryID != b[i].MatchedDeliveryID ||
			a[i].SameInstanceActive != b[i].SameInstanceActive ||
			a[i].CanResend != b[i].CanResend {
			return false
		}
	}
	return true
}

func unknownResendTargetEqual(a, b *unknownResendTarget) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.TargetName == b.TargetName &&
		a.MessageTitle == b.MessageTitle &&
		a.ExpectedInstanceID == b.ExpectedInstanceID &&
		a.ExpectedConfigRevision == b.ExpectedConfigRevision &&
		a.RevisionDriftNotice == b.RevisionDriftNotice &&
		a.RevisionCheckCount == b.RevisionCheckCount &&
		a.FromInbox == b.FromInbox &&
		deliveryEqual(a.Delivery, b.Delivery)
}
