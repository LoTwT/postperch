package ui

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func (c *inboxController) stopInboxRetryTimer() {
	c.inboxRetryMu.Lock()
	cancel := c.inboxRetryCancel
	c.inboxRetryCancel = nil
	c.inboxRetryAttempts = 0
	c.inboxRetryGen++
	c.inboxRetryMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *inboxController) computeInboxRetryDelay(attempt int) time.Duration {
	base := c.opts.inboxRetryBackoff
	if base <= 0 {
		base = defaultInboxRetryBackoff
	}
	maxDelay := c.opts.inboxMaxRetryBackoff
	if maxDelay <= 0 {
		maxDelay = defaultInboxMaxRetryBackoff
	}
	if maxDelay < base {
		maxDelay = base
	}
	delay := base
	for i := 1; i < attempt; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

func (c *inboxController) scheduleInboxRetryTimer() {
	c.inboxRetryMu.Lock()
	prevCancel := c.inboxRetryCancel
	c.inboxRetryCancel = nil
	if c.closed.Load() {
		c.inboxRetryGen++
		c.inboxRetryMu.Unlock()
		if prevCancel != nil {
			prevCancel()
		}
		return
	}
	c.inboxRetryAttempts++
	c.inboxRetryGen++
	gen := c.inboxRetryGen
	delay := c.computeInboxRetryDelay(c.inboxRetryAttempts)
	cancelFn := c.uiCtx.After(delay, func() {
		c.inboxRetryMu.Lock()
		if c.closed.Load() || c.inboxRetryGen != gen {
			c.inboxRetryMu.Unlock()
			return
		}
		c.inboxRetryCancel = nil
		c.inboxRetryMu.Unlock()
		c.scheduleInboxEventBusRefresh()
	})
	c.inboxRetryCancel = cancelFn
	c.inboxRetryMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

// scheduleInboxEventBusRefresh coalesces bursty postperch://inbox notifications into an
// async single-flight refresh cycle. inboxReloadInFlight remains true across the ENTIRE
// lifecycle (UI snapshot -> background SQLite goroutine -> uiCtx.Post UI state commit),
// ensuring bursts never stack concurrent SQLite queries against the 4-connection pool.
func (c *inboxController) scheduleInboxEventBusRefresh() {
	if c.closed.Load() {
		return
	}
	c.inboxReloadQueued.Store(true)
	if c.inboxReloadInFlight.CompareAndSwap(false, true) {
		c.asyncInFlight.Add(1)
		c.uiCtx.Post(c.startSingleFlightInboxRefresh)
		c.notifyAsyncWake()
	}
}

type asyncDetailResult struct {
	entityID       string
	requestedMsgID string
	fellBackToHead bool
	entOut         domain.EntityGetOutput
	msgOut         domain.MessageGetOutput
	sourceInfo     *sourceDisplayInfo
	notFound       bool
	err            error
}

func (c *inboxController) fetchDetailAsyncPayload(
	ctx context.Context,
	entityID string,
	requestedMsgID string,
	obsLimit int,
	followLatest bool,
	knownCatalog map[string]sourceDisplayInfo,
) asyncDetailResult {
	if obsLimit < defaultDetailObservationsLimit {
		obsLimit = defaultDetailObservationsLimit
	}
	if obsLimit > domain.MaxEntityObservationLimit {
		obsLimit = domain.MaxEntityObservationLimit
	}
	entOut, err := c.getEntityFn(ctx, domain.EntityGetInput{
		EntityID:          entityID,
		ObservationsLimit: domain.Ptr(obsLimit),
	})
	if err != nil {
		return asyncDetailResult{
			entityID:       entityID,
			requestedMsgID: requestedMsgID,
			notFound:       domain.IsErrorCode(err, domain.ErrCodeNotFound),
			err:            err,
		}
	}

	targetMsgID := requestedMsgID
	if targetMsgID == "" || followLatest {
		targetMsgID = entOut.Entity.HeadMessageID
	}

	fellBackToHead := false
	msgOut, err := c.getMessageFn(ctx, targetMsgID)
	if err != nil {
		// If a requested historical message disappeared, fall back cleanly to head; otherwise surface transient error.
		if domain.IsErrorCode(err, domain.ErrCodeNotFound) && targetMsgID != entOut.Entity.HeadMessageID {
			fellBackToHead = true
			targetMsgID = entOut.Entity.HeadMessageID
			msgOut, err = c.getMessageFn(ctx, targetMsgID)
		}
		if err != nil {
			return asyncDetailResult{
				entityID:       entityID,
				requestedMsgID: targetMsgID,
				notFound:       domain.IsErrorCode(err, domain.ErrCodeNotFound),
				err:            err,
			}
		}
	}
	if msgOut.Message.EntityID != entOut.Entity.ID {
		return asyncDetailResult{
			entityID:       entityID,
			requestedMsgID: targetMsgID,
			err:            fmt.Errorf("message %s belongs to entity %s, expected %s", msgOut.Message.ID, msgOut.Message.EntityID, entOut.Entity.ID),
		}
	}

	var srcInfo *sourceDisplayInfo
	if info, ok := knownCatalog[entOut.Entity.SourceKey]; ok {
		cp := info
		srcInfo = &cp
	} else if src, sErr := c.svc.GetSource(ctx, entOut.Entity.SourceKey); sErr == nil {
		name := strings.TrimSpace(src.DisplayName)
		if name == "" {
			name = src.SourceKey
		}
		boundID := ""
		if src.BoundInstanceID != nil {
			boundID = strings.TrimSpace(*src.BoundInstanceID)
		}
		srcInfo = &sourceDisplayInfo{
			DisplayName:     name,
			Status:          src.Status,
			PluginID:        src.PluginID,
			BoundInstanceID: boundID,
		}
	}

	return asyncDetailResult{
		entityID:       entityID,
		requestedMsgID: targetMsgID,
		fellBackToHead: fellBackToHead,
		entOut:         entOut,
		msgOut:         msgOut,
		sourceInfo:     srcInfo,
	}
}

func (c *inboxController) startSingleFlightInboxRefresh() {
	if c.closed.Load() || !c.ready.Load() {
		c.inboxReloadQueued.Store(false)
		c.inboxReloadInFlight.Store(false)
		c.stopInboxRetryTimer()
		c.finishAsyncOp()
		return
	}
	c.inboxReloadQueued.Store(false)

	fk := c.currentFilterKey()
	group := fk.group
	unreadOnly := fk.unreadOnly
	sourceFilter := fk.sourceKey
	kindFilter := fk.kind
	labelFilter := fk.label
	searchQuery := fk.query
	pages := c.loadedPages
	selEntityID := c.selectedEntityID.Peek()
	selMsgID := c.selectedMessageID.Peek()
	prevDetail := c.detail.Peek()
	draft := c.drafts[selEntityID]

	obsLimit := defaultDetailObservationsLimit
	if prevDetail.loaded && prevDetail.entity.ID == selEntityID && len(prevDetail.observations) > obsLimit {
		obsLimit = len(prevDetail.observations)
	}
	// Follow latest head automatically ONLY when no explicit historical snapshot is targeted
	// and the user was already viewing head for this entity with no dirty draft.
	followLatest := selMsgID == "" ||
		(prevDetail.loaded && prevDetail.entity.ID == selEntityID && !prevDetail.IsViewingHistorical() && (draft == nil || !draft.IsDirty()))

	listGen := c.bumpListReqGen()
	if c.listResetInFlight {
		if c.listCancel != nil {
			c.listCancel()
			c.listCancel = nil
		}
		c.listResetGen = listGen
	}

	// Never bump detailReqGen or hijack an in-flight user-initiated entity/observation navigation.
	// If user navigation is in flight, record detailRefreshPending so a coalesced catch-up runs
	// once userDetailInFlight settles without spinning during navigation (R7).
	shouldFetchDetail := selEntityID != "" && !c.userDetailInFlight
	if selEntityID != "" && c.userDetailInFlight {
		c.detailRefreshPending.Store(true)
	}
	snapPruneGen := c.retentionPruneGen.Load()
	var snapDetailGen uint64
	var bgDetailGen uint64
	resetObsHistory := false
	if shouldFetchDetail {
		snapDetailGen = c.detailReqGen
		bgDetailGen = c.bumpBgDetailReqGen()
		resetObsHistory = snapPruneGen > c.appliedRetentionPruneGen
		if resetObsHistory {
			c.bumpEarlierObsReqGen()
		}
	} else if selEntityID == "" && snapPruneGen > c.appliedRetentionPruneGen {
		c.appliedRetentionPruneGen = snapPruneGen
	}

	knownCatalog := maps.Clone(c.sourceCatalog.Peek())
	timeout := c.refreshTimeout()

	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		ctx, cancel := context.WithTimeout(c.bgCtx, timeout)
		defer cancel()

		nextList := c.queryListPagesCtx(ctx, group, unreadOnly, sourceFilter, kindFilter, labelFilter, searchQuery, pages)

		// Refresh source catalog only if any returned entity references an unknown source_key.
		var refreshedCatalog map[string]sourceDisplayInfo
		if nextList.errMsg == "" {
			needsSourceRefresh := false
			for _, ent := range nextList.entities {
				if _, ok := knownCatalog[ent.SourceKey]; !ok {
					needsSourceRefresh = true
					break
				}
			}
			if needsSourceRefresh && ctx.Err() == nil {
				if allSources, sErr := c.listSourcesFn(ctx, domain.SourceListInput{}); sErr == nil {
					refreshedCatalog = make(map[string]sourceDisplayInfo, len(allSources))
					for _, src := range allSources {
						name := strings.TrimSpace(src.DisplayName)
						if name == "" {
							name = src.SourceKey
						}
						boundID := ""
						if src.BoundInstanceID != nil {
							boundID = strings.TrimSpace(*src.BoundInstanceID)
						}
						refreshedCatalog[src.SourceKey] = sourceDisplayInfo{
							DisplayName:     name,
							Status:          src.Status,
							PluginID:        src.PluginID,
							BoundInstanceID: boundID,
						}
					}
					knownCatalog = refreshedCatalog
				}
			}
		}

		var detRes *asyncDetailResult
		if shouldFetchDetail {
			if ctx.Err() != nil {
				detRes = &asyncDetailResult{entityID: selEntityID, requestedMsgID: selMsgID, err: ctx.Err()}
			} else {
				res := c.fetchDetailAsyncPayload(ctx, selEntityID, selMsgID, obsLimit, followLatest, knownCatalog)
				detRes = &res
			}
		}

		if c.closed.Load() {
			c.inboxReloadInFlight.Store(false)
			c.finishAsyncOp()
			return
		}

		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if c.closed.Load() || !c.ready.Load() {
				c.inboxReloadInFlight.Store(false)
				return
			}

			if listGen == c.listResetGen {
				c.setListResetInFlight(false)
			}

			listOK := true
			if listGen == c.listReqGen && fk == c.currentFilterKey() {
				if nextList.errMsg != "" {
					// Preserve previously loaded good list instead of overwriting UI with a transient error.
					if prev := c.listState.Peek(); prev.errMsg != "" {
						c.listState.Set(nextList)
					}
					listOK = false
				} else {
					prevItemsFK := c.listItemsFilterKey.Peek()
					c.activeFilterKey = fk
					c.listItemsFilterKey.Set(fk)
					if prevItemsFK != fk {
						c.clearBatchSelection()
					} else {
						c.pruneBatchSelectionAgainstLoaded(nextList.entities)
					}
					c.listState.Set(nextList)
					if fk.kind != "" {
						if det := c.detail.Peek(); det.loaded && det.headMessage.Kind != fk.kind {
							c.clearDetailSelectionForFilterChange()
						}
					}
					if snapPruneGen > c.appliedListPruneGen {
						c.appliedListPruneGen = snapPruneGen
					}
					c.syncEntityDerivedCatalogs(nextList.entities, refreshedCatalog)
					c.notifyInitialInboxReady(nextList)
				}
			} else if fk == c.currentFilterKey() && !c.listResetInFlight {
				// A concurrent LoadMore() bumped listReqGen while this refresh was in flight;
				// queue one catch-up refresh so retention deletions or fresh events are never dropped (P1-17).
				c.inboxReloadQueued.Store(true)
			}

			detailOK := true
			if detRes != nil {
				if bgDetailGen == c.bgDetailReqGen &&
					snapDetailGen == c.detailReqGen &&
					!c.userDetailInFlight &&
					c.selectedEntityID.Peek() == detRes.entityID {
					detailOK = c.applyBackgroundDetailResult(*detRes, selEntityID, selMsgID, followLatest, resetObsHistory)
					if detailOK && snapPruneGen > c.appliedRetentionPruneGen {
						c.appliedRetentionPruneGen = snapPruneGen
					}
				} else if c.selectedEntityID.Peek() != "" && (c.userDetailInFlight || snapDetailGen != c.detailReqGen) {
					if c.userDetailInFlight {
						c.detailRefreshPending.Store(true)
					} else if c.selectedEntityID.Peek() == detRes.entityID {
						c.detailRefreshPending.Store(true)
						c.flushPendingDetailRefresh()
					}
				}
			}

			if listOK && detailOK {
				c.stopInboxRetryTimer()
				c.inboxReloadInFlight.Store(false)
				if !c.closed.Load() && c.inboxReloadQueued.Load() {
					if c.inboxReloadInFlight.CompareAndSwap(false, true) {
						c.asyncInFlight.Add(1)
						c.uiCtx.Post(c.startSingleFlightInboxRefresh)
						c.notifyAsyncWake()
					}
				}
				return
			}

			// Transient failure (e.g. timeout): preserve prior UI state and schedule bounded backoff retry.
			c.inboxReloadQueued.Store(true)
			c.inboxReloadInFlight.Store(false)
			if !c.closed.Load() {
				c.scheduleInboxRetryTimer()
			}
		})
		c.notifyAsyncWake()
	}()
}

func (c *inboxController) applyBackgroundDetailResult(
	res asyncDetailResult,
	targetEntityID string,
	targetMessageID string,
	followLatest bool,
	resetObsHistory bool,
) bool {
	if res.err != nil {
		if res.notFound {
			if c.selectedEntityID.Peek() == targetEntityID {
				c.bumpEarlierObsReqGen()
				c.selectedEntityID.Set("")
				c.selectedMessageID.Set("")
				c.detail.Set(detailState{loaded: false})
				c.bodyContent.Set("")
				c.serverLatest.Set(nil)
				c.serverUpdateNotice.Set("")
				c.staleObservationNotice.Set("")
				delete(c.drafts, targetEntityID)
				c.resetEditorSignals()
				if c.conflictOpen.Peek() {
					if cs := c.conflictState.Peek(); cs != nil && cs.EntityID == targetEntityID {
						c.conflictOpen.Set(false)
						c.conflictState.Set(nil)
					}
				}
			}
			return true
		}
		return false
	}

	freshEnt := res.entOut.Entity.Clone()
	freshHead := res.entOut.HeadMessage.Clone()
	freshViewing := res.msgOut.Message.Clone()

	// Hard invariant checks: never apply a mismatched entity or cross-entity message snapshot.
	if freshEnt.ID == "" || freshEnt.ID != targetEntityID || c.selectedEntityID.Peek() != freshEnt.ID {
		return true
	}
	if activeKind := c.kindFilter.Peek(); activeKind != "" && freshHead.Kind != activeKind {
		c.clearDetailSelectionForFilterChange()
		return true
	}
	if freshViewing.EntityID != freshEnt.ID {
		return true
	}
	if !followLatest && targetMessageID != "" {
		if c.selectedMessageID.Peek() != targetMessageID {
			return true
		}
		if !res.fellBackToHead && freshViewing.ID != targetMessageID {
			return true
		}
	}

	prevDetail := c.detail.Peek()
	obs := cloneObservations(res.entOut.Observations)
	hasMoreObs := res.entOut.HasMoreObservations
	nextBeforeSeq := clonePtr(res.entOut.NextBeforeSeq)
	gapReset := false
	if !resetObsHistory && prevDetail.loaded && prevDetail.entity.ID == freshEnt.ID {
		obs, hasMoreObs, nextBeforeSeq, gapReset = mergeBackgroundObservations(
			prevDetail.observations,
			obs,
			prevDetail.hasMoreObservations,
			prevDetail.nextBeforeSeq,
			hasMoreObs,
			nextBeforeSeq,
		)
	}
	if resetObsHistory || gapReset || !equalPtr(prevDetail.nextBeforeSeq, nextBeforeSeq) {
		c.bumpEarlierObsReqGen()
	}

	dispName, tomb := c.resolveSourceDisplayPeek(freshEnt.SourceKey, "")
	if res.sourceInfo != nil {
		dispName = res.sourceInfo.DisplayName
		tomb = res.sourceInfo.IsUninstalledPlugin()
	}

	c.serverLatest.Set(&freshEnt)

	draft := c.drafts[freshEnt.ID]
	if draft != nil && draft.IsDirty() {
		// Never overwrite unsaved draft, active text selection, or in-flight label inputs!
		// Refresh read status, timeline observations, head pointer, observed_state, and deliveries.
		// If the currently viewed historical observation was pruned (fellBackToHead), safely fall
		// back to head while keeping the unsaved triage draft intact.
		mergedEnt := prevDetail.entity.Clone()
		viewingMsg := prevDetail.viewingMessage.Clone()
		if !prevDetail.loaded || prevDetail.entity.ID != freshEnt.ID || viewingMsg.EntityID != freshEnt.ID {
			mergedEnt = freshEnt.Clone()
			viewingMsg = freshViewing.Clone()
			if res.fellBackToHead {
				c.selectedMessageID.Set(freshViewing.ID)
				c.bodyContent.Set(freshViewing.Content)
			}
		} else {
			mergedEnt.ReadStatus = freshEnt.ReadStatus
			mergedEnt.ReadAt = clonePtr(freshEnt.ReadAt)
			mergedEnt.ObservedState = freshEnt.ObservedState
			mergedEnt.ObservedHash = freshEnt.ObservedHash
			mergedEnt.ObservationSeq = freshEnt.ObservationSeq
			mergedEnt.HeadMessageID = freshEnt.HeadMessageID
			mergedEnt.LastActivityAt = freshEnt.LastActivityAt
			if res.fellBackToHead {
				viewingMsg = freshViewing.Clone()
				c.selectedMessageID.Set(freshViewing.ID)
				c.bodyContent.Set(freshViewing.Content)
			} else {
				viewingMsg.ReadStatus = freshEnt.ReadStatus
				viewingMsg.ReadAt = clonePtr(freshEnt.ReadAt)
			}
		}
		c.detail.Set(detailState{
			loaded:              true,
			entity:              mergedEnt,
			headMessage:         freshHead,
			viewingMessage:      viewingMsg,
			observations:        obs,
			hasMoreObservations: hasMoreObs,
			nextBeforeSeq:       nextBeforeSeq,
			deliveries:          res.msgOut.Deliveries,
			sourceDisplayName:   dispName,
			sourceTombstoned:    tomb,
		})
		if freshEnt.ObservationSeq > draft.BaseObservationSeq {
			c.staleObservationNotice.Set(fmt.Sprintf(
				"该事项已有新观测（#%d），当前编辑基于快照 #%d，本地草稿已保留。",
				freshEnt.ObservationSeq,
				draft.BaseObservationSeq,
			))
		} else {
			c.staleObservationNotice.Set("")
		}
		if freshEnt.TriageRevision != draft.BaseRevision {
			c.serverUpdateNotice.Set(fmt.Sprintf(
				"此事项在后台已更新至版本 #%d（%s · %s），本地草稿已保留。",
				freshEnt.TriageRevision,
				formatTriageActorLabel(freshEnt.TriagedBy),
				formatTriageStatusLabel(freshEnt.TriageStatus),
			))
		}
		// Keep conflict modal synchronized if open for this entity (track both TriageRevision AND ObservationSeq).
		if c.conflictOpen.Peek() {
			if cs := c.conflictState.Peek(); cs != nil && cs.EntityID == freshEnt.ID &&
				(freshEnt.TriageRevision > cs.ServerLatest.TriageRevision || freshEnt.ObservationSeq > cs.ServerLatest.ObservationSeq) {
				updatedCS := *cs
				updatedCS.ServerLatest = freshEnt.Clone()
				if freshHead.Title != "" {
					updatedCS.EntityTitle = freshHead.Title
				}
				if freshEnt.ObservationSeq > cs.ServerLatest.ObservationSeq && freshEnt.TriageRevision == cs.ServerLatest.TriageRevision {
					updatedCS.ErrorHint = fmt.Sprintf(
						"服务端已收到新观测（观测 #%d · 版本 #%d），请重新核对后再确认覆盖。",
						freshEnt.ObservationSeq,
						freshEnt.TriageRevision,
					)
				} else {
					updatedCS.ErrorHint = fmt.Sprintf(
						"服务端已更新至版本 #%d（观测 #%d），请重新核对后再确认覆盖。",
						freshEnt.TriageRevision,
						freshEnt.ObservationSeq,
					)
				}
				c.conflictState.Set(&updatedCS)
			}
		}
		return true
	}

	// Update selectedMessageID & bodyContent only when viewing snapshot actually changed;
	// identical content is a signal no-op and preserves active text selection & scroll (F1).
	c.selectedMessageID.Set(freshViewing.ID)
	c.bodyContent.Set(freshViewing.Content)

	if draft != nil && draft.HasInFlightLabelInput() {
		c.detail.Set(detailState{
			loaded:              true,
			entity:              freshEnt,
			headMessage:         freshHead,
			viewingMessage:      freshViewing,
			observations:        obs,
			hasMoreObservations: hasMoreObs,
			nextBeforeSeq:       nextBeforeSeq,
			deliveries:          res.msgOut.Deliveries,
			sourceDisplayName:   dispName,
			sourceTombstoned:    tomb,
		})
		if !prevDetail.loaded || !entityEqual(prevDetail.entity, freshEnt) {
			draft.RebaseFromServer(freshEnt, true)
			c.applyDraftToEditor(draft)
			c.commitDraftDirtyState(draft)
		}
		c.serverUpdateNotice.Set("")
		c.staleObservationNotice.Set("")
		return true
	}

	// Clean state (no unsaved draft or in-flight label edits).
	c.detail.Set(detailState{
		loaded:              true,
		entity:              freshEnt,
		headMessage:         freshHead,
		viewingMessage:      freshViewing,
		observations:        obs,
		hasMoreObservations: hasMoreObs,
		nextBeforeSeq:       nextBeforeSeq,
		deliveries:          res.msgOut.Deliveries,
		sourceDisplayName:   dispName,
		sourceTombstoned:    tomb,
	})
	if !prevDetail.loaded || !entityEqual(prevDetail.entity, freshEnt) {
		c.syncEditorFromEntity(freshEnt)
	}
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")
	return true
}

// mergeBackgroundObservations merges the latest background observation page with previously
// paginated history when sequence continuity holds (freshMinSeq <= prevMaxSeq + 1).
// When a large burst creates a sequence gap (freshMinSeq > prevMaxSeq + 1), stale tail pages
// are discarded in favor of fresh pagination cursors so intermediate observations remain reachable,
// and gapReset is reported as true so in-flight earlier-observation pages are invalidated.
func mergeBackgroundObservations(
	prevObs []domain.EntityObservationSummary,
	freshObs []domain.EntityObservationSummary,
	prevHasMore bool,
	prevNextBefore *int64,
	freshHasMore bool,
	freshNextBefore *int64,
) ([]domain.EntityObservationSummary, bool, *int64, bool) {
	if len(prevObs) == 0 || len(freshObs) == 0 {
		return cloneObservations(freshObs), freshHasMore, clonePtr(freshNextBefore), false
	}
	prevMaxSeq := prevObs[0].ObservationSeq
	for _, o := range prevObs[1:] {
		if o.ObservationSeq > prevMaxSeq {
			prevMaxSeq = o.ObservationSeq
		}
	}
	freshMinSeq := freshObs[len(freshObs)-1].ObservationSeq
	for _, o := range freshObs {
		if o.ObservationSeq < freshMinSeq {
			freshMinSeq = o.ObservationSeq
		}
	}
	if freshMinSeq > prevMaxSeq+1 {
		return cloneObservations(freshObs), freshHasMore, clonePtr(freshNextBefore), true
	}

	seen := make(map[int64]struct{}, len(freshObs)+len(prevObs))
	merged := make([]domain.EntityObservationSummary, 0, len(freshObs)+len(prevObs))
	for _, o := range freshObs {
		if _, ok := seen[o.ObservationSeq]; !ok {
			seen[o.ObservationSeq] = struct{}{}
			merged = append(merged, o.Clone())
		}
	}
	keptOlderHistory := false
	for _, o := range prevObs {
		if _, ok := seen[o.ObservationSeq]; ok {
			continue
		}
		seen[o.ObservationSeq] = struct{}{}
		merged = append(merged, o.Clone())
		if o.ObservationSeq < freshMinSeq {
			keptOlderHistory = true
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].ObservationSeq > merged[j].ObservationSeq
	})
	if keptOlderHistory {
		return merged, prevHasMore, clonePtr(prevNextBefore), false
	}
	return merged, freshHasMore, clonePtr(freshNextBefore), false
}

// reloadListResetPagination asynchronously reloads page 1 for the active filters,
// clearing pagination state immediately on the UI thread, cancelling any superseded list request,
// and discarding stale out-of-order responses via listReqGen + activeFilterKey.
func (c *inboxController) reloadListResetPagination() {
	if c.closed.Load() {
		return
	}
	if c.listCancel != nil {
		c.listCancel()
		c.listCancel = nil
	}
	c.loadedPages = 1
	fk := c.currentFilterKey()
	c.activeFilterKey = fk
	gen := c.bumpListReqGen()
	c.setListResetInFlight(true)
	c.listResetGen = gen

	// Immediately clear stale nextCursor on the UI thread so LoadMore cannot run against old filter pages.
	if prev := c.listState.Peek(); prev.nextCursor != nil {
		prev.nextCursor = nil
		c.listState.Set(prev)
	}

	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	c.listCancel = cancel

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()
		next := c.queryListPagesCtx(ctx, fk.group, fk.unreadOnly, fk.sourceKey, fk.kind, fk.label, fk.query, 1)
		var catSnap *sourceCatalogSnapshot
		if next.errMsg == "" && ctx.Err() == nil {
			s := c.loadSourcesAndPluginCountCtx(ctx, next.entities, fk.sourceKey)
			catSnap = &s
		}

		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if gen == c.listResetGen {
				c.setListResetInFlight(false)
			}
			if c.closed.Load() || gen != c.listReqGen || fk != c.currentFilterKey() {
				return
			}
			c.activeFilterKey = fk
			if next.errMsg == "" {
				prevItemsFK := c.listItemsFilterKey.Peek()
				c.listItemsFilterKey.Set(fk)
				if prevItemsFK != fk {
					c.clearBatchSelection()
				}
			}
			c.listState.Set(next)
			if fk.kind != "" {
				if det := c.detail.Peek(); det.loaded && det.headMessage.Kind != fk.kind {
					c.clearDetailSelectionForFilterChange()
				}
			}
			if catSnap != nil {
				c.applySourceCatalogSnapshot(*catSnap, next.entities)
			}
			c.notifyInitialInboxReady(next)
		})
		c.notifyAsyncWake()
	}()
}

// LoadMore asynchronously appends the next keyset page without altering selection, drafts, or scroll position.
func (c *inboxController) LoadMore() {
	if c.closed.Load() || c.listResetInFlight {
		return
	}
	cur := c.listState.Peek()
	if cur.nextCursor == nil || cur.errMsg != "" {
		return
	}
	fk := c.currentFilterKey()
	if fk != c.activeFilterKey || fk != c.listItemsFilterKey.Peek() || strings.TrimSpace(c.searchInput.Peek()) != fk.query {
		return
	}
	cursorVal := *cur.nextCursor
	snapPruneGen := c.retentionPruneGen.Load()
	gen := c.bumpListReqGen()

	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	if c.listCancel != nil {
		c.listCancel()
	}
	c.listCancel = cancel

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()
		out, err := c.listEntitiesFn(ctx, c.buildEntityListInput(fk.group, fk.unreadOnly, fk.sourceKey, fk.kind, fk.label, fk.query, &cursorVal))
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if c.closed.Load() || c.listResetInFlight || gen != c.listReqGen || fk != c.currentFilterKey() || fk != c.activeFilterKey || fk != c.listItemsFilterKey.Peek() || strings.TrimSpace(c.searchInput.Peek()) != fk.query {
				return
			}
			if c.retentionPruneGen.Load() != snapPruneGen {
				c.scheduleInboxEventBusRefresh()
				return
			}
			if err != nil {
				c.actionError.Set("加载更多事项失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			latestCur := c.listState.Peek()
			seen := make(map[string]struct{}, len(latestCur.entities)+len(out.Entities))
			merged := make([]domain.EntityListItem, 0, len(latestCur.entities)+len(out.Entities))
			for _, item := range latestCur.entities {
				seen[item.ID] = struct{}{}
				merged = append(merged, item)
			}
			for _, item := range out.Entities {
				if _, exists := seen[item.ID]; !exists {
					seen[item.ID] = struct{}{}
					merged = append(merged, item)
				}
			}
			c.loadedPages++
			c.listState.Set(inboxListState{
				entities:   merged,
				nextCursor: out.NextCursor,
			})
			c.syncDerivedCatalogs(merged)
		})
		c.notifyAsyncWake()
	}()
}

// SelectGroup switches the active inbox group and resets pagination.
func (c *inboxController) SelectGroup(group InboxGroup) {
	c.NavigateToSection(SectionInbox)
	if c.activeGroup.Peek() == group {
		return
	}
	c.clearBatchSelection()
	c.activeGroup.Set(group)
	c.reloadListResetPagination()
}

// ToggleUnreadOnly overlays or clears read_status=unread on the active group.
func (c *inboxController) ToggleUnreadOnly() {
	c.clearBatchSelection()
	c.unreadOnly.Set(!c.unreadOnly.Peek())
	c.reloadListResetPagination()
}

func (c *inboxController) clearKindFilterState() {
	if c.kindsCancel != nil {
		c.kindsCancel()
		c.kindsCancel = nil
	}
	c.bumpKindsReqGen()
	if c.kindFilter != nil {
		c.kindFilter.Set("")
	}
	if c.activeKindFallbackLabel != nil {
		c.activeKindFallbackLabel.Set("")
	}
	if c.availableKinds != nil {
		c.availableKinds.Set([]kindFilterOption{})
	}
}

func (c *inboxController) markSourceKindsDirty(sources map[string]struct{}, all bool) {
	if c.closed.Load() || (!all && len(sources) == 0) {
		return
	}
	c.kindsDirtyMu.Lock()
	if all {
		c.kindsDirtyAll = true
	} else {
		if c.kindsDirtySources == nil {
			c.kindsDirtySources = make(map[string]struct{}, len(sources))
		}
		for src := range sources {
			c.kindsDirtySources[src] = struct{}{}
		}
	}
	shouldPost := c.ready.Load() && c.kindsRefreshQueued.CompareAndSwap(false, true)
	c.kindsDirtyMu.Unlock()
	if shouldPost {
		c.uiCtx.Post(c.drainPendingKindsRefresh)
		c.notifyAsyncWake()
	}
}

func (c *inboxController) drainPendingKindsRefresh() {
	c.kindsDirtyMu.Lock()
	dirtyAll := c.kindsDirtyAll
	dirtySources := c.kindsDirtySources
	c.kindsDirtyAll = false
	c.kindsDirtySources = nil
	c.kindsRefreshQueued.Store(false)
	c.kindsDirtyMu.Unlock()
	defer c.notifyAsyncWake()

	if c.closed.Load() || !c.ready.Load() {
		return
	}
	curSource := c.sourceFilter.Peek()
	if curSource == "" {
		return
	}
	if dirtyAll {
		c.refreshAvailableKindsAsync(curSource)
		return
	}
	if _, ok := dirtySources[curSource]; ok {
		c.refreshAvailableKindsAsync(curSource)
	}
}

func (c *inboxController) refreshAvailableKindsAsync(sourceKey string) {
	if c.closed.Load() || sourceKey == "" {
		return
	}
	if c.kindsCancel != nil {
		c.kindsCancel()
		c.kindsCancel = nil
	}
	gen := c.bumpKindsReqGen()
	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	c.kindsCancel = cancel
	knownCatalog := maps.Clone(c.sourceCatalog.Peek())

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()

		kinds, err := c.listKindsBySourceFn(ctx, sourceKey)
		var options []kindFilterOption
		if err == nil && ctx.Err() == nil {
			kindLabels := c.resolveKindLabelsForSourceCtx(ctx, sourceKey, knownCatalog)
			options = buildKindFilterOptions(kinds, kindLabels)
		}

		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if c.closed.Load() || !c.ready.Load() || gen != c.kindsReqGen || c.sourceFilter.Peek() != sourceKey {
				return
			}
			if err != nil {
				return
			}
			c.availableKinds.Set(options)
			if activeKind := c.kindFilter.Peek(); activeKind != "" {
				for _, opt := range options {
					if opt.Kind == activeKind {
						c.activeKindFallbackLabel.Set(opt.Label)
						break
					}
				}
			}
		})
		c.notifyAsyncWake()
	}()
}

// SetSourceFilter sets or clears the source_key overlay filter, immediately clearing any
// previous source's kind filter and asynchronously loading available kinds for the new source.
func (c *inboxController) SetSourceFilter(sourceKey string) {
	c.NavigateToSection(SectionInbox)
	if c.sourceFilter.Peek() == sourceKey {
		return
	}
	c.clearBatchSelection()
	c.clearKindFilterState()
	c.sourceFilter.Set(sourceKey)
	c.reloadListResetPagination()
	if sourceKey != "" {
		c.refreshAvailableKindsAsync(sourceKey)
	}
}

// clearDetailSelectionForFilterChange synchronously clears an incompatible entity selection
// (preserving per-entity unsaved drafts in c.drafts) and cancels any in-flight detail load so
// read/triage actions during or after a filter switch can never mutate an out-of-scope entity.
func (c *inboxController) clearDetailSelectionForFilterChange() {
	if c.detailCancel != nil {
		c.detailCancel()
		c.detailCancel = nil
	}
	c.bumpDetailReqGen()
	c.bumpBgDetailReqGen()
	c.userDetailInFlight = false
	c.detailRefreshPending.Store(false)
	c.selectedEntityID.Set("")
	c.selectedMessageID.Set("")
	c.detail.Set(detailState{loaded: false})
	c.bodyContent.Set("")
	c.serverLatest.Set(nil)
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")
	c.actionFeedback.Set("")
	c.actionError.Set("")
	c.resetEditorSignals()
	if c.conflictOpen.Peek() {
		c.conflictOpen.Set(false)
		c.conflictState.Set(nil)
	}
}

// SetKindFilter sets or clears the head message kind filter for the currently selected source.
func (c *inboxController) SetKindFilter(kind string) {
	if c.closed.Load() {
		return
	}
	if kind != "" {
		if c.sourceFilter.Peek() == "" {
			return
		}
		normalized, err := domain.ValidateEntityKind(kind)
		if err != nil {
			return
		}
		kind = normalized
	}
	if c.kindFilter.Peek() == kind {
		return
	}
	c.clearBatchSelection()
	if kind != "" {
		det := c.detail.Peek()
		if c.userDetailInFlight ||
			(c.selectedEntityID.Peek() != "" && !det.loaded) ||
			(det.loaded && det.headMessage.Kind != kind) {
			c.clearDetailSelectionForFilterChange()
		}
	}
	c.kindFilter.Set(kind)
	if kind == "" {
		c.activeKindFallbackLabel.Set("")
	} else {
		label := ""
		for _, opt := range c.availableKinds.Peek() {
			if opt.Kind == kind {
				label = opt.Label
				break
			}
		}
		if label == "" {
			label = sanitizeKindLabelText(kind, maxKindFilterLabelRunes)
		}
		if label == "" {
			label = "已选类型"
		}
		c.activeKindFallbackLabel.Set(label)
	}
	c.reloadListResetPagination()
}

// ToggleLabelFilterUI toggles the exact label filter panel and collapses batch mode
// mutually exclusively so 900x600 height budget is preserved.
func (c *inboxController) ToggleLabelFilterUI() {
	next := !c.showLabelFilterUI.Peek()
	if next && c.batchMode.Peek() {
		c.exitBatchMode()
	}
	c.showLabelFilterUI.Set(next)
}

// ApplyLabelFilter applies an exact (untrimmed) label filter.
func (c *inboxController) ApplyLabelFilter(label string) {
	if label == "" {
		c.ClearLabelFilter()
		return
	}
	if strings.TrimSpace(label) == "" {
		c.actionError.Set("标签筛选条件不能全为空白字符")
		return
	}
	c.clearBatchSelection()
	c.actionError.Set("")
	c.labelFilter.Set(label)
	c.labelFilterInput.Set(label)
	c.reloadListResetPagination()
}

// ClearLabelFilter removes any active label filter.
func (c *inboxController) ClearLabelFilter() {
	c.clearBatchSelection()
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.reloadListResetPagination()
}

// ClearAllOverlayFilters resets unread, source, kind, label, and search query filters.
func (c *inboxController) ClearAllOverlayFilters() {
	c.cancelSearchDebounceUI()
	c.clearBatchSelection()
	c.clearKindFilterState()
	c.unreadOnly.Set(false)
	c.sourceFilter.Set("")
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.searchInput.Set("")
	c.activeSearchQuery.Set("")
	c.reloadListResetPagination()
}

func (c *inboxController) searchDebounceDelay() time.Duration {
	if c.opts.searchDebounceDelay > 0 {
		return c.opts.searchDebounceDelay
	}
	return defaultSearchDebounceDelay
}

func (c *inboxController) stopSearchDebounceTimer() {
	c.searchDebounceMu.Lock()
	cancel := c.searchDebounceCancel
	c.searchDebounceCancel = nil
	c.searchDebounceGen++
	c.searchDebounceMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *inboxController) cancelSearchDebounceUI() {
	c.stopSearchDebounceTimer()
	if c.searchDebouncePending != nil {
		c.searchDebouncePending.Set(false)
	}
}

// OnSearchInputChanged schedules a 200ms debounced search refresh when the user edits the query box.
func (c *inboxController) OnSearchInputChanged() {
	if c.closed.Load() {
		return
	}
	c.searchDebounceMu.Lock()
	prevCancel := c.searchDebounceCancel
	c.searchDebounceCancel = nil
	c.searchDebounceGen++
	gen := c.searchDebounceGen
	delay := c.searchDebounceDelay()
	if c.searchDebouncePending != nil {
		c.searchDebouncePending.Set(true)
	}
	cancelFn := c.uiCtx.After(delay, func() {
		c.searchDebounceMu.Lock()
		if c.closed.Load() || c.searchDebounceGen != gen {
			c.searchDebounceMu.Unlock()
			return
		}
		c.searchDebounceCancel = nil
		c.searchDebounceMu.Unlock()
		if c.searchDebouncePending != nil {
			c.searchDebouncePending.Set(false)
		}
		c.applySearchQuery(c.searchInput.Peek())
	})
	c.searchDebounceCancel = cancelFn
	c.searchDebounceMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

// SubmitSearchQuery cancels any pending debounce timer and queries immediately on Enter.
func (c *inboxController) SubmitSearchQuery() {
	c.cancelSearchDebounceUI()
	c.applySearchQuery(c.searchInput.Peek())
}

// ClearSearchQuery cancels debounce, clears the search box, and reloads the active group.
func (c *inboxController) ClearSearchQuery() {
	c.cancelSearchDebounceUI()
	wasNonEmpty := c.searchInput.Peek() != "" || c.activeSearchQuery.Peek() != ""
	c.searchInput.Set("")
	if !wasNonEmpty {
		return
	}
	c.applySearchQuery("")
}

func (c *inboxController) applySearchQuery(raw string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == c.activeSearchQuery.Peek() {
		return
	}
	c.clearBatchSelection()
	c.activeSearchQuery.Set(trimmed)
	c.reloadListResetPagination()
}

// handleDeliveryEventBusUpdate coalesces committed delivery.% EventBus notifications
// onto the UI thread, updating both the Deliveries workspace and the selected observation
// snapshot's delivery summary without disturbing text selection or unsaved triage drafts.
func (c *inboxController) handleDeliveryEventBusUpdate() {
	c.deliveryReloadQueued.Store(false)
	if c.closed.Load() || !c.ready.Load() {
		return
	}
	c.refreshSelectedMessageDeliveries()
	if c.deliveries != nil {
		c.deliveries.refreshDeliveriesFromEventBus()
	}
}

// refreshSelectedMessageDeliveries refreshes only the deliveries slice of the currently
// viewed observation snapshot (selectedMessageID), preserving body selection and triage drafts.
func (c *inboxController) refreshSelectedMessageDeliveries() {
	selMsgID := c.selectedMessageID.Peek()
	if selMsgID == "" {
		return
	}
	prev := c.detail.Peek()
	if !prev.loaded || prev.viewingMessage.ID != selMsgID {
		return
	}
	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	defer cancel()
	out, err := c.getMessageFn(ctx, selMsgID)
	if err != nil {
		return
	}
	if c.selectedMessageID.Peek() != selMsgID {
		return
	}
	nextDet := prev
	nextDet.deliveries = out.Deliveries
	c.detail.Set(nextDet)
}

// NavigateToMessage jumps from Deliveries or Diagnostics straight to the exact historical
// observation snapshot messageID inside its owning entity, aligning the inbox group and
// clearing blocking overlay filters without marking the entity read.
func (c *inboxController) NavigateToMessage(messageID string) {
	if messageID == "" || c.closed.Load() {
		return
	}
	out, err := c.getMessageFn(context.Background(), messageID)
	if err != nil {
		c.actionError.Set("定位原消息失败：" + sanitizeUntrustedText(err.Error()))
		return
	}
	entityID := out.Message.EntityID
	if entityID == "" {
		c.actionError.Set("定位原消息失败：消息未关联事项")
		return
	}

	targetGroup := GroupUntriaged
	switch out.Message.TriageStatus {
	case domain.TriageStatusTriaged:
		targetGroup = GroupTriaged
	case domain.TriageStatusArchived:
		targetGroup = GroupArchived
	case domain.TriageStatusDismissed:
		targetGroup = GroupDismissed
	default:
		targetGroup = GroupUntriaged
	}

	c.clearBatchSelection()
	c.clearKindFilterState()
	c.cancelSearchDebounceUI()
	c.searchInput.Set("")
	c.activeSearchQuery.Set("")
	c.unreadOnly.Set(false)
	c.sourceFilter.Set("")
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.activeGroup.Set(targetGroup)
	c.NavigateToSection(SectionInbox)
	c.reloadListResetPagination()
	c.SelectEntityObservation(entityID, messageID)
}

// OpenExternalURL validates rawURL against http/https and invokes the host/injected opener.
func (c *inboxController) OpenExternalURL(rawURL string) {
	opener := c.opts.OpenURL
	if opener == nil {
		opener = func(u string) error {
			c.uiCtx.OpenURL(u)
			return nil
		}
	}
	if err := OpenSafeExternalURL(rawURL, opener); err != nil {
		c.actionError.Set("已阻止打开不受支持的外部链接")
		return
	}
	c.actionError.Set("")
}
