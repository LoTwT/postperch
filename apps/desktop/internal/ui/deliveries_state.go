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

const defaultDeliveryPageLimit = 50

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
	loaded            bool
	delivery          domain.Delivery
	targetName        string
	messageTitle      string
	messageAvailable  bool
	configVersionText string
	configVersionWarn bool
	targetActive      bool
	errMsg            string
}

type unresolvedPendingItem struct {
	Dispatch     domain.PendingDispatch
	TargetName   string
	MessageTitle string
	ConflictHint string
	TargetActive bool
}

type unknownResendTarget struct {
	Delivery     domain.Delivery
	TargetName   string
	MessageTitle string
}

// deliveriesController manages outbound dispatch, cross-restart pending_dispatches
// reconciliation, the Deliveries workspace, and the unknown secondary confirmation modal.
type deliveriesController struct {
	svc       *application.AppService
	inbox     *inboxController
	pageLimit int

	// Targets catalog (active for dispatch picker; all including tombstones for historical lookup)
	activeTargets *mygoui.Signal[[]targetOption]
	allTargets    []domain.TargetConfig
	pluginNames   map[string]string

	// Inbox detail dispatch controls
	selectedDispatchTarget *mygoui.Signal[string]
	dispatchExpanded       *mygoui.Signal[bool]
	dispatchFeedback       *mygoui.Signal[string]
	dispatchError          *mygoui.Signal[string]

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

	// Lightweight title cache to avoid redundant message reads during list rendering
	messageTitleCache map[string]string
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
	if len(activeOpts) > 0 {
		initialSelectedTarget = activeOpts[0].TargetID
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
	d.selectedDispatchTarget = mygoui.NewSignal(initialSelectedTarget)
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

func (d *deliveriesController) loadTargetCatalog() []targetOption {
	ctx := context.Background()
	pNames := make(map[string]string)
	if plugins, err := d.svc.ListPlugins(ctx, domain.Ptr(domain.PluginKindTarget)); err == nil {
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
	sort.Slice(active, func(i, j int) bool {
		return active[i].TargetID < active[j].TargetID
	})
	return active
}

func (d *deliveriesController) refreshTargetCatalog() {
	active := d.loadTargetCatalog()
	d.activeTargets.Set(active)
	cur := d.selectedDispatchTarget.Peek()
	valid := false
	for _, opt := range active {
		if opt.TargetID == cur {
			valid = true
			break
		}
	}
	if !valid {
		if len(active) > 0 {
			d.selectedDispatchTarget.Set(active[0].TargetID)
		} else {
			d.selectedDispatchTarget.Set("")
		}
	}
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
	d.messageTitleCache[messageID] = title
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
		rec, recErr := d.svc.ReconcilePendingDispatch(ctx, pd.RequestID)
		if recErr == nil && rec.Found && rec.Delivery != nil {
			// Delivery already exists in SQLite -> settle by deleting the resolved pending intent.
			if delErr := d.svc.DeletePendingDispatch(ctx, pd.RequestID); delErr == nil {
				settledCount++
				continue
			}
		}

		// Never auto-replay missing or conflicted pending dispatches!
		msgTitle, _ := d.resolveMessageTitle(pd.MessageID)
		targetName := formatTargetDisplayName(pd.TargetID, pd.TargetInstanceID, d.allTargets, d.pluginNames)
		activeTarget := d.findActiveTarget(pd.TargetID)

		conflictHint := ""
		if recErr != nil {
			conflictHint = "核对发现冲突：" + sanitizeUntrustedText(recErr.Error())
		} else if activeTarget == nil {
			conflictHint = "原目标当前已删除，无法直接重发，可确认后清理该未决意图。"
		} else if activeTarget.InstanceID != pd.TargetInstanceID {
			conflictHint = "原目标已被删除并重建，若需发送请手动以新请求重新发送。"
		}

		unresolved = append(unresolved, unresolvedPendingItem{
			Dispatch:     pd,
			TargetName:   targetName,
			MessageTitle: msgTitle,
			ConflictHint: conflictHint,
			TargetActive: activeTarget != nil,
		})
	}

	var notice string
	if settledCount > 0 {
		notice = fmt.Sprintf("已按 request_id 自动核对并结清 %d 笔未决外发记录，对应交付已存在（未重复建单）。", settledCount)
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

	// Keep selection if still present in filtered list; otherwise select first item if any.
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

	return deliveryDetailState{
		loaded:            true,
		delivery:          del,
		targetName:        targetName,
		messageTitle:      msgTitle,
		messageAvailable:  msgAvail,
		configVersionText: verText,
		configVersionWarn: verWarn,
		targetActive:      activeTarget != nil,
	}
}

func (d *deliveriesController) reloadSelectedDelivery(deliveryID string) {
	d.detailState.Set(d.loadDeliveryDetailRaw(deliveryID))
}

// refreshDeliveriesFromEventBus refreshes the Deliveries view and selected detail smoothly
// whenever a delivery.% domain event commits, with zero flicker and zero draft/selection loss.
func (d *deliveriesController) refreshDeliveriesFromEventBus() {
	if d.inbox == nil || d.inbox.closed.Load() || !d.inbox.ready.Load() {
		return
	}
	d.refreshTargetCatalog()

	// Refresh unresolved pending intents display without auto-replaying anything.
	unresolved, _ := d.reconcilePendingDispatchesRaw()
	d.unresolvedPending.Set(unresolved)

	next := d.queryDeliveryPages(d.statusFilter.Peek(), d.loadedPages)
	d.listState.Set(next)

	selID := d.selectedDeliveryID.Peek()
	if selID != "" {
		d.reloadSelectedDelivery(selID)
	} else if len(next.items) > 0 {
		d.SelectDelivery(next.items[0].Delivery.ID)
	}
}

// SelectDispatchTarget picks the active target for outbound dispatch in the Inbox detail pane.
func (d *deliveriesController) SelectDispatchTarget(targetID string) {
	d.dispatchError.Set("")
	d.dispatchFeedback.Set("")
	d.selectedDispatchTarget.Set(targetID)
}

// DispatchSelectedMessage initiates an outbound dispatch for the currently selected inbox message.
func (d *deliveriesController) DispatchSelectedMessage() {
	det := d.inbox.detail.Peek()
	if !det.loaded {
		return
	}
	targetID := d.selectedDispatchTarget.Peek()
	if targetID == "" {
		d.dispatchError.Set("请先选择一个活跃外发目标")
		return
	}
	del, err := d.executeDispatch(det.message.ID, targetID)
	if err != nil {
		d.dispatchFeedback.Set("")
		d.dispatchError.Set("发起外发失败：" + sanitizeUntrustedText(err.Error()))
		return
	}
	d.dispatchError.Set("")
	d.dispatchFeedback.Set(fmt.Sprintf("已创建交付 %s（请求 %s）", formatShortID(del.ID), formatShortID(del.RequestID)))
}

// executeDispatch implements the strict PR-4b two-step outbound intent protocol:
//  1. Generate a brand-new unique request_id and persist a pending_dispatches row FIRST.
//     Multiple intents for the same (message_id, target_id) coexist independently.
//  2. Invoke CreateDelivery with that exact request_id.
//  3. Only after CreateDelivery commits cleanly, delete that specific request_id from
//     pending_dispatches (never touching any other unresolved intents). If CreateDelivery
//     fails or is interrupted, the persisted pending_dispatch stays intact for explicit recovery.
func (d *deliveriesController) executeDispatch(messageID, targetID string) (domain.Delivery, error) {
	ctx := context.Background()
	d.refreshTargetCatalog()

	activeTarget := d.findActiveTarget(targetID)
	if activeTarget == nil {
		return domain.Delivery{}, fmt.Errorf("目标 %s 不存在或已删除", targetID)
	}

	reqID := d.svc.NextRequestID()
	pd, err := d.svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID:        reqID,
		MessageID:        messageID,
		TargetID:         activeTarget.TargetID,
		TargetInstanceID: activeTarget.InstanceID,
	})
	if err != nil {
		return domain.Delivery{}, err
	}

	// Refresh unresolved list immediately so the persisted intent is observable before CreateDelivery.
	d.syncUnresolvedPendingWithoutAutoReplay()

	if d.inbox != nil && d.inbox.opts.beforeDeliveryCreate != nil {
		if hookErr := d.inbox.opts.beforeDeliveryCreate(pd); hookErr != nil {
			// Simulate failure/interruption after PendingDispatchCreate: keep the persisted intent intact!
			d.syncUnresolvedPendingWithoutAutoReplay()
			return domain.Delivery{}, hookErr
		}
	}

	out, err := d.svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: messageID,
		TargetID:  activeTarget.TargetID,
		RequestID: reqID,
	})
	if err != nil {
		// Delivery creation did not succeed; retain pending_dispatches row for explicit user recovery.
		d.syncUnresolvedPendingWithoutAutoReplay()
		return domain.Delivery{}, err
	}

	// Delivery durably committed: settle ONLY this request_id; leave any prior unresolved intents untouched.
	_ = d.svc.DeletePendingDispatch(ctx, reqID)
	d.syncUnresolvedPendingWithoutAutoReplay()
	d.inbox.refreshSelectedMessageDeliveries()
	d.refreshDeliveriesFromEventBus()
	return out.Delivery, nil
}

// syncUnresolvedPendingWithoutAutoReplay reads pending_dispatches from SQLite and updates
// the unresolvedPending signal without creating or deleting any records.
func (d *deliveriesController) syncUnresolvedPendingWithoutAutoReplay() {
	ctx := context.Background()
	rows, err := d.svc.ListPendingDispatches(ctx, domain.PendingDispatchListInput{})
	if err != nil {
		return
	}
	items := make([]unresolvedPendingItem, 0, len(rows))
	for _, pd := range rows {
		msgTitle, _ := d.resolveMessageTitle(pd.MessageID)
		targetName := formatTargetDisplayName(pd.TargetID, pd.TargetInstanceID, d.allTargets, d.pluginNames)
		activeTarget := d.findActiveTarget(pd.TargetID)
		hint := ""
		if activeTarget == nil {
			hint = "原目标当前已删除，无法直接重发，可确认后清理该未决意图。"
		} else if activeTarget.InstanceID != pd.TargetInstanceID {
			hint = "原目标已被删除并重建，若需发送请手动以新请求重新发送。"
		}
		items = append(items, unresolvedPendingItem{
			Dispatch:     pd,
			TargetName:   targetName,
			MessageTitle: msgTitle,
			ConflictHint: hint,
			TargetActive: activeTarget != nil,
		})
	}
	d.unresolvedPending.Set(items)
}

// DismissPendingDispatch deletes an unresolved pending dispatch intent after explicit human action.
func (d *deliveriesController) DismissPendingDispatch(requestID string) {
	if requestID == "" {
		return
	}
	if err := d.svc.DeletePendingDispatch(context.Background(), requestID); err != nil {
		msg := "清理未决意图失败：" + sanitizeUntrustedText(err.Error())
		d.deliveryError.Set(msg)
		d.dispatchError.Set(msg)
		return
	}
	d.deliveryError.Set("")
	d.dispatchError.Set("")
	fb := fmt.Sprintf("已清理未决意图 %s", formatShortID(requestID))
	d.deliveryFeedback.Set(fb)
	d.dispatchFeedback.Set(fb)
	d.syncUnresolvedPendingWithoutAutoReplay()
}

// ResendPendingDispatch manually creates a brand-new delivery with a fresh request_id for an
// unresolved pending dispatch intent, and clears the old unresolved intent once the new one succeeds.
func (d *deliveriesController) ResendPendingDispatch(oldRequestID string) {
	if oldRequestID == "" {
		return
	}
	pd, err := d.svc.GetPendingDispatch(context.Background(), oldRequestID)
	if err != nil {
		msg := "读取未决意图失败：" + sanitizeUntrustedText(err.Error())
		d.deliveryError.Set(msg)
		d.dispatchError.Set(msg)
		return
	}
	del, err := d.executeDispatch(pd.MessageID, pd.TargetID)
	if err != nil {
		msg := "手动重新发送失败：" + sanitizeUntrustedText(err.Error())
		d.deliveryError.Set(msg)
		d.dispatchError.Set(msg)
		return
	}
	// Clear the old unresolved intent now that the user explicitly replaced it with a new delivery.
	_ = d.svc.DeletePendingDispatch(context.Background(), oldRequestID)
	d.syncUnresolvedPendingWithoutAutoReplay()

	d.deliveryError.Set("")
	d.dispatchError.Set("")
	fb := fmt.Sprintf("已以新请求创建交付 %s（原未决意图已结清）", formatShortID(del.ID))
	d.deliveryFeedback.Set(fb)
	d.dispatchFeedback.Set(fb)
}

// RequestUnknownResend opens the mandatory secondary checkbox confirmation modal for an
// unknown terminal delivery. It never dispatches until the user explicitly checks and confirms.
func (d *deliveriesController) RequestUnknownResend(del domain.Delivery) {
	if del.Status != domain.DeliveryStatusUnknown {
		return
	}
	d.refreshTargetCatalog()
	if d.findActiveTarget(del.TargetID) == nil {
		d.deliveryError.Set("原目标已删除，无法对该目标再次外发")
		return
	}
	d.deliveryError.Set("")
	msgTitle, _ := d.resolveMessageTitle(del.MessageID)
	targetName := formatTargetDisplayName(del.TargetID, del.TargetInstanceID, d.allTargets, d.pluginNames)
	d.unknownConfirmChecked.Set(false)
	d.unknownConfirmTarget.Set(&unknownResendTarget{
		Delivery:     del.Clone(),
		TargetName:   targetName,
		MessageTitle: msgTitle,
	})
	d.unknownConfirmOpen.Set(true)
}

// CancelUnknownResend closes the unknown confirmation modal and resets its checkbox.
func (d *deliveriesController) CancelUnknownResend() {
	d.unknownConfirmOpen.Set(false)
	d.unknownConfirmChecked.Set(false)
	d.unknownConfirmTarget.Set(nil)
}

// ConfirmUnknownResend creates a brand-new delivery (new request_id & new delivery_id) ONLY
// when the user has explicitly checked the secondary confirmation checkbox.
func (d *deliveriesController) ConfirmUnknownResend() {
	if !d.unknownConfirmChecked.Peek() {
		return
	}
	target := d.unknownConfirmTarget.Peek()
	if target == nil {
		d.CancelUnknownResend()
		return
	}
	d.unknownConfirmOpen.Set(false)
	d.unknownConfirmChecked.Set(false)
	d.unknownConfirmTarget.Set(nil)

	del, err := d.executeDispatch(target.Delivery.MessageID, target.Delivery.TargetID)
	if err != nil {
		d.deliveryFeedback.Set("")
		d.deliveryError.Set("再次外发失败：" + sanitizeUntrustedText(err.Error()))
		return
	}
	d.deliveryError.Set("")
	d.deliveryFeedback.Set(fmt.Sprintf("已确认再次外发，新建交付 %s（请求 %s）", formatShortID(del.ID), formatShortID(del.RequestID)))
	d.SelectDelivery(del.ID)
}

// ResendFailedDelivery directly creates a brand-new delivery (new request_id & new delivery_id)
// for a failed terminal delivery WITHOUT opening the unknown confirmation modal.
func (d *deliveriesController) ResendFailedDelivery(del domain.Delivery) {
	if del.Status != domain.DeliveryStatusFailed {
		return
	}
	newDel, err := d.executeDispatch(del.MessageID, del.TargetID)
	if err != nil {
		d.deliveryFeedback.Set("")
		d.deliveryError.Set("重新发送失败：" + sanitizeUntrustedText(err.Error()))
		return
	}
	d.deliveryError.Set("")
	d.deliveryFeedback.Set(fmt.Sprintf("已重新发送，新建交付 %s（请求 %s）", formatShortID(newDel.ID), formatShortID(newDel.RequestID)))
	d.SelectDelivery(newDel.ID)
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
		deliveryEqual(a.delivery, b.delivery)
}

func unresolvedPendingEqual(a, b []unresolvedPendingItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Dispatch != b[i].Dispatch ||
			a[i].TargetName != b[i].TargetName ||
			a[i].MessageTitle != b[i].MessageTitle ||
			a[i].ConflictHint != b[i].ConflictHint ||
			a[i].TargetActive != b[i].TargetActive {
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
		deliveryEqual(a.Delivery, b.Delivery)
}
