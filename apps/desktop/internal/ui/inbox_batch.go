package ui

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

// ToggleBatchMode enters or exits human-only multi-select batch mode, collapsing the label
// filter panel mutually exclusively to preserve the 900x600 height budget.
func (c *inboxController) ToggleBatchMode() {
	if c.batchMode.Peek() {
		c.exitBatchMode()
		return
	}
	c.showLabelFilterUI.Set(false)
	c.batchMode.Set(true)
	c.batchFeedback.Set("")
	c.batchError.Set("")
	c.batchNotice.Set("")
}

func (c *inboxController) exitBatchMode() {
	c.batchMode.Set(false)
	c.clearBatchSelection()
	c.batchFeedback.Set("")
	c.batchError.Set("")
}

func (c *inboxController) clearBatchSelection() {
	c.batchSessionGen++
	if c.batchSelected != nil && len(c.batchSelected.Peek()) > 0 {
		c.batchSelected.Set(map[string]int64{})
	}
	if c.batchNotice != nil {
		c.batchNotice.Set("")
	}
}

// ToggleBatchSelectEntity locks {entityID, selectedRevision} at click time so background refreshes
// never silently swap the selected revision behind the user's back.
func (c *inboxController) ToggleBatchSelectEntity(entityID string, revision int64) {
	if entityID == "" || c.isBatchSelectionBlockedPeek() {
		return
	}
	cur := c.batchSelected.Peek()
	next := maps.Clone(cur)
	if next == nil {
		next = make(map[string]int64)
	}
	if _, exists := next[entityID]; exists {
		delete(next, entityID)
		c.batchNotice.Set("")
	} else {
		if len(next) >= domain.MaxEntityBatchSize {
			c.batchNotice.Set(fmt.Sprintf("单次批量操作最多选择 %d 项。", domain.MaxEntityBatchSize))
			return
		}
		next[entityID] = revision
		c.batchNotice.Set("")
	}
	c.batchSelected.Set(next)
	c.batchFeedback.Set("")
	c.batchError.Set("")
}

// BatchSelectAllLoaded selects up to MaxEntityBatchSize (100) currently loaded entities (locking
// each item's current triage_revision), or clears selection when all target items are already selected.
func (c *inboxController) BatchSelectAllLoaded() {
	if c.isBatchSelectionBlockedPeek() {
		return
	}
	entities := c.listState.Peek().entities
	if len(entities) == 0 {
		return
	}
	targetCount := len(entities)
	truncated := false
	if targetCount > domain.MaxEntityBatchSize {
		targetCount = domain.MaxEntityBatchSize
		truncated = true
	}

	cur := c.batchSelected.Peek()
	allAlreadySelected := len(cur) == targetCount
	if allAlreadySelected {
		for i := 0; i < targetCount; i++ {
			if _, ok := cur[entities[i].ID]; !ok {
				allAlreadySelected = false
				break
			}
		}
	}
	if allAlreadySelected {
		c.batchSelected.Set(map[string]int64{})
		c.batchNotice.Set("")
		return
	}

	next := make(map[string]int64, targetCount)
	for i := 0; i < targetCount; i++ {
		id := entities[i].ID
		if lockedRev, alreadyLocked := cur[id]; alreadyLocked {
			// P1-17: Preserve already-locked CAS revision so "Select All" never overwrites it.
			next[id] = lockedRev
		} else {
			next[id] = entities[i].TriageRevision
		}
	}
	c.batchSelected.Set(next)
	c.batchFeedback.Set("")
	c.batchError.Set("")
	if truncated {
		c.batchNotice.Set(fmt.Sprintf("单次批量操作最多支持 %d 项，已选中当前列表前 %d 项。", domain.MaxEntityBatchSize, domain.MaxEntityBatchSize))
	} else {
		c.batchNotice.Set("")
	}
}

// BatchClearSelection empties the active multi-select set without leaving batch mode.
func (c *inboxController) BatchClearSelection() {
	if c.batchSubmitting.Peek() {
		return
	}
	c.clearBatchSelection()
	c.batchFeedback.Set("")
	c.batchError.Set("")
}

// BatchTriage submits a human-only batch triage status update under single-flight locking,
// freezing the locked {entity_id, selected_revision} snapshot and guarding callbacks against
// concurrent filter/mode transitions.
func (c *inboxController) BatchTriage(targetStatus domain.TriageStatus) {
	if c.closed.Load() || c.isBatchSelectionBlockedPeek() {
		return
	}
	sel := c.batchSelected.Peek()
	if len(sel) == 0 {
		c.batchError.Set("请先勾选至少一条事项")
		return
	}

	// Deterministic order matching current list order (with fallback sort for off-page items).
	items := make([]domain.EntityBatchTriageItem, 0, len(sel))
	added := make(map[string]struct{}, len(sel))
	for _, ent := range c.listState.Peek().entities {
		if rev, ok := sel[ent.ID]; ok {
			items = append(items, domain.EntityBatchTriageItem{
				EntityID:         ent.ID,
				ExpectedRevision: rev,
			})
			added[ent.ID] = struct{}{}
		}
	}
	var remaining []string
	for id := range sel {
		if _, ok := added[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	sort.Strings(remaining)
	for _, id := range remaining {
		items = append(items, domain.EntityBatchTriageItem{
			EntityID:         id,
			ExpectedRevision: sel[id],
		})
	}

	submitSessionGen := c.batchSessionGen
	c.batchSubmitting.Set(true)
	c.batchFeedback.Set("")
	c.batchError.Set("")
	c.batchNotice.Set("")

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
		defer cancel()

		res, err := c.svc.BatchTriageEntities(ctx, domain.EntityBatchTriageInput{
			Items:        items,
			TriageStatus: targetStatus,
			Actor:        domain.TriageActorHuman,
		})
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			c.batchSubmitting.Set(false)
			if c.closed.Load() {
				return
			}
			if err != nil {
				c.batchError.Set("批量分拣失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			if submitSessionGen == c.batchSessionGen {
				c.pruneCompletedBatchSelection(res)
			}
			c.batchFeedback.Set(formatBatchResultSummary("设为"+formatTriageStatusLabel(targetStatus), res))
			c.scheduleInboxEventBusRefresh()
		})
		c.notifyAsyncWake()
	}()
}

// BatchSetRead submits a human-only batch read/unread update under single-flight locking.
func (c *inboxController) BatchSetRead(read bool) {
	if c.closed.Load() || c.isBatchSelectionBlockedPeek() {
		return
	}
	sel := c.batchSelected.Peek()
	if len(sel) == 0 {
		c.batchError.Set("请先勾选至少一条事项")
		return
	}

	entityIDs := make([]string, 0, len(sel))
	added := make(map[string]struct{}, len(sel))
	for _, ent := range c.listState.Peek().entities {
		if _, ok := sel[ent.ID]; ok {
			entityIDs = append(entityIDs, ent.ID)
			added[ent.ID] = struct{}{}
		}
	}
	var remaining []string
	for id := range sel {
		if _, ok := added[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	sort.Strings(remaining)
	entityIDs = append(entityIDs, remaining...)

	submitSessionGen := c.batchSessionGen
	c.batchSubmitting.Set(true)
	c.batchFeedback.Set("")
	c.batchError.Set("")
	c.batchNotice.Set("")

	actionLabel := "标为未读"
	if read {
		actionLabel = "标为已读"
	}

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
		defer cancel()

		res, err := c.svc.BatchSetEntitiesRead(ctx, domain.EntityBatchSetReadInput{
			EntityIDs: entityIDs,
			Read:      read,
			Actor:     domain.TriageActorHuman,
		})
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			c.batchSubmitting.Set(false)
			if c.closed.Load() {
				return
			}
			if err != nil {
				c.batchError.Set("批量更新已读状态失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			if submitSessionGen == c.batchSessionGen {
				c.pruneCompletedBatchSelection(res)
			}
			c.batchFeedback.Set(formatBatchResultSummary(actionLabel, res))
			c.scheduleInboxEventBusRefresh()
		})
		c.notifyAsyncWake()
	}()
}

func (c *inboxController) pruneCompletedBatchSelection(res domain.EntityBatchResult) {
	next := maps.Clone(c.batchSelected.Peek())
	if next == nil {
		next = make(map[string]int64)
	}
	for _, id := range res.SucceededIDs {
		delete(next, id)
	}
	for _, id := range res.SkippedNoOpIDs {
		delete(next, id)
	}
	c.batchSelected.Set(next)
}

func formatBatchResultSummary(actionLabel string, res domain.EntityBatchResult) string {
	var parts []string
	if len(res.SucceededIDs) > 0 {
		parts = append(parts, fmt.Sprintf("已%s %d 项", actionLabel, len(res.SucceededIDs)))
	}
	if len(res.SkippedNoOpIDs) > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d 项（无变更）", len(res.SkippedNoOpIDs)))
	}
	if len(res.Failed) > 0 {
		conflictCount := 0
		notFoundCount := 0
		for _, f := range res.Failed {
			switch f.Code {
			case domain.ErrCodeTriageConflict:
				conflictCount++
			case domain.ErrCodeNotFound:
				notFoundCount++
			}
		}
		if conflictCount > 0 && notFoundCount == 0 {
			parts = append(parts, fmt.Sprintf("%d 项版本冲突已跳过（已保留勾选）", conflictCount))
		} else if notFoundCount > 0 && conflictCount == 0 {
			parts = append(parts, fmt.Sprintf("%d 项已不存在", notFoundCount))
		} else {
			parts = append(parts, fmt.Sprintf("%d 项未完成", len(res.Failed)))
		}
	}
	if len(parts) == 0 {
		return "未产生变更"
	}
	return strings.Join(parts, "，")
}

func (c *inboxController) pruneBatchSelectionAgainstLoaded(entities []domain.EntityListItem) {
	if c.batchSelected == nil {
		return
	}
	cur := c.batchSelected.Peek()
	if len(cur) == 0 {
		return
	}
	loadedSet := make(map[string]struct{}, len(entities))
	for _, ent := range entities {
		loadedSet[ent.ID] = struct{}{}
	}
	changed := false
	for id := range cur {
		if _, exists := loadedSet[id]; !exists {
			changed = true
			break
		}
	}
	if !changed {
		return
	}
	next := make(map[string]int64, len(cur))
	for id, rev := range cur {
		if _, exists := loadedSet[id]; exists {
			next[id] = rev
		}
	}
	c.batchSelected.Set(next)
}
