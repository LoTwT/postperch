package ui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	mygoui "github.com/egoist/mygo/ui"
)

// TriageDraft holds unsaved per-entity edits, isolated by entity ID so switching
// entities, inspecting historical observations, or receiving background refreshes
// never loses or cross-contaminates drafts.
type TriageDraft struct {
	EntityID           string
	BaseRevision       int64
	BaseObservationSeq int64
	BaseStatus         domain.TriageStatus
	BaseSummary        *string
	BaseLabels         []string

	Status         domain.TriageStatus
	StatusDirty    bool
	StatusExplicit bool
	SummaryText    string
	SummaryDirty   bool
	Labels         []string
	LabelsDirty    bool

	// In-flight label editor inputs (R2: isolated per entity & immune to background refreshes)
	NewLabelInput        string
	EditingLabelIndex    int
	EditingLabelOrig     string
	EditingLabelText     string
	EditingLabelOrphaned bool
	OrphanedLabelOrig    string
	OrphanedLabelText    string
}

func (d *TriageDraft) IsDirty() bool {
	if d == nil {
		return false
	}
	return d.StatusDirty || d.StatusExplicit || d.SummaryDirty || d.LabelsDirty
}

func (d *TriageDraft) HasInFlightLabelInput() bool {
	if d == nil {
		return false
	}
	return d.NewLabelInput != "" || d.EditingLabelIndex >= 0 || d.EditingLabelOrphaned
}

func (d *TriageDraft) HasPendingEdits() bool {
	if d == nil {
		return false
	}
	return d.IsDirty() || d.HasInFlightLabelInput()
}

// RebaseFromServer updates this draft's server baseline from fresh while preserving
// any fields the user actually dirtied and any in-flight label editor inputs (R1 / R2).
// Non-dirty fields synchronize to fresh so subsequent edits never resurrect stale values.
func (d *TriageDraft) RebaseFromServer(fresh domain.Entity, adoptStatus bool) {
	if d == nil {
		return
	}
	d.BaseRevision = fresh.TriageRevision
	d.BaseObservationSeq = fresh.ObservationSeq
	d.BaseStatus = fresh.TriageStatus
	d.BaseSummary = clonePtr(fresh.Summary)
	d.BaseLabels = slices.Clone(fresh.Labels)

	if adoptStatus || (!d.StatusDirty && !d.StatusExplicit) {
		d.Status = fresh.TriageStatus
	}
	if adoptStatus {
		d.StatusExplicit = false
	}
	d.StatusDirty = (d.Status != d.BaseStatus)

	if !d.SummaryDirty {
		d.SummaryText = stringPtrValue(fresh.Summary)
	}
	d.SummaryDirty = (d.SummaryText != stringPtrValue(d.BaseSummary))

	if !d.LabelsDirty {
		d.Labels = slices.Clone(fresh.Labels)
		if d.EditingLabelIndex >= 0 {
			if d.EditingLabelIndex < len(d.Labels) && d.Labels[d.EditingLabelIndex] == d.EditingLabelOrig {
				// Target label stayed at the same index; keep inline editor open.
			} else if newIdx := slices.Index(d.Labels, d.EditingLabelOrig); newIdx >= 0 {
				// Target label moved to a new index; follow its identity safely.
				d.EditingLabelIndex = newIdx
			} else {
				// Server removed the exact label being edited: preserve the user's in-flight edit
				// in dedicated orphaned-label recovery state without EVER touching NewLabelInput (R2).
				d.EditingLabelOrphaned = true
				d.OrphanedLabelOrig = d.EditingLabelOrig
				d.OrphanedLabelText = d.EditingLabelText
				d.EditingLabelIndex = -1
				d.EditingLabelOrig = ""
				d.EditingLabelText = ""
			}
		}
	}
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
}

func (d *TriageDraft) Clone() *TriageDraft {
	if d == nil {
		return nil
	}
	cp := *d
	cp.BaseSummary = clonePtr(d.BaseSummary)
	cp.BaseLabels = slices.Clone(d.BaseLabels)
	cp.Labels = slices.Clone(d.Labels)
	return &cp
}

// TriageConflictState captures an atomic CAS triage_conflict response so the user can
// compare server-latest entity state against their local draft and either discard or retry
// using the displayed server revision (never unconditional overwrite).
type TriageConflictState struct {
	EntityID            string
	EntityTitle         string
	AttemptedInput      domain.EntityTriageInput
	QuickStatusOnly     bool
	ServerLatest        domain.Entity
	LocalStatus         domain.TriageStatus
	LocalSummary        string
	LocalSummaryChanged bool
	LocalLabels         []string
	LocalLabelsChanged  bool
	ConflictCount       int
	ErrorHint           string
}

// FocusTriageEditor expands the triage editor panel, scrolls it to the summary input,
// and immediately focuses the summary TextArea even when transitioning from collapsed (F4 / R5).
func (c *inboxController) FocusTriageEditor() {
	if !c.detail.Peek().loaded {
		return
	}
	c.pendingSummaryFocus = true
	if !c.editorExpanded.Peek() {
		c.editorExpanded.Set(true)
		// Flush immediately mounts the Show branch so summaryFieldRef becomes valid in this handler.
		mygoui.Flush()
	}
	if c.consumePendingSummaryFocus() {
		return
	}
	c.uiCtx.Post(func() {
		c.consumePendingSummaryFocus()
	})
}

func (c *inboxController) consumePendingSummaryFocus() bool {
	if !c.pendingSummaryFocus {
		return true
	}
	if !c.summaryFieldRef.Valid() {
		return false
	}
	c.pendingSummaryFocus = false
	if c.triageScroll != nil {
		c.triageScroll.ScrollTo(0, 0)
	}
	c.summaryFieldRef.Focus()
	return true
}

func (c *inboxController) ensureDraftForSelected() *TriageDraft {
	det := c.detail.Peek()
	if !det.loaded {
		return nil
	}
	id := det.entity.ID
	if d, ok := c.drafts[id]; ok {
		return d
	}
	base := det.entity
	baseSeq := base.ObservationSeq
	if det.viewingMessage.ObservationSeq > 0 {
		baseSeq = det.viewingMessage.ObservationSeq
	}
	d := &TriageDraft{
		EntityID:           id,
		BaseRevision:       base.TriageRevision,
		BaseObservationSeq: baseSeq,
		BaseStatus:         base.TriageStatus,
		BaseSummary:        clonePtr(base.Summary),
		BaseLabels:         slices.Clone(base.Labels),
		Status:             base.TriageStatus,
		SummaryText:        stringPtrValue(base.Summary),
		Labels:             slices.Clone(base.Labels),
		EditingLabelIndex:  -1,
	}
	c.drafts[id] = d
	return d
}

func (c *inboxController) resetEditorSignals() {
	c.editorStatus.Set(domain.TriageStatusUntriaged)
	c.editorSummary.Set("")
	c.editorLabels.Set([]string{})
	c.editorDirty.Set(false)
	c.editorSummaryDirty.Set(false)
	c.editorLabelsDirty.Set(false)
	c.newLabelInput.Set("")
	c.editingLabelIndex.Set(-1)
	c.editingLabelText.Set("")
	c.editingLabelOrphaned.Set(false)
	c.orphanedLabelOrig.Set("")
	c.orphanedLabelText.Set("")
	c.labelError.Set("")
}

func (c *inboxController) syncEditorFromEntity(ent domain.Entity) {
	c.editorStatus.Set(ent.TriageStatus)
	c.editorSummary.Set(stringPtrValue(ent.Summary))
	c.editorLabels.Set(slices.Clone(ent.Labels))
	c.editorDirty.Set(false)
	c.editorSummaryDirty.Set(false)
	c.editorLabelsDirty.Set(false)
	c.newLabelInput.Set("")
	c.editingLabelIndex.Set(-1)
	c.editingLabelText.Set("")
	c.editingLabelOrphaned.Set(false)
	c.orphanedLabelOrig.Set("")
	c.orphanedLabelText.Set("")
	c.labelError.Set("")
}

func (c *inboxController) applyDraftToEditor(d *TriageDraft) {
	c.editorStatus.Set(d.Status)
	c.editorSummary.Set(d.SummaryText)
	c.editorLabels.Set(slices.Clone(d.Labels))
	c.editorDirty.Set(d.IsDirty())
	c.editorSummaryDirty.Set(d.SummaryDirty)
	c.editorLabelsDirty.Set(d.LabelsDirty)
	c.newLabelInput.Set(d.NewLabelInput)
	c.editingLabelIndex.Set(d.EditingLabelIndex)
	c.editingLabelText.Set(d.EditingLabelText)
	c.editingLabelOrphaned.Set(d.EditingLabelOrphaned)
	c.orphanedLabelOrig.Set(d.OrphanedLabelOrig)
	c.orphanedLabelText.Set(d.OrphanedLabelText)
}

func (c *inboxController) commitDraftDirtyState(d *TriageDraft) {
	dirty := d.IsDirty()
	c.editorDirty.Set(dirty)
	c.editorSummaryDirty.Set(d.SummaryDirty)
	c.editorLabelsDirty.Set(d.LabelsDirty)
	if !d.HasPendingEdits() {
		if latest := c.serverLatest.Peek(); latest == nil || (latest.TriageRevision == d.BaseRevision && latest.ObservationSeq == d.BaseObservationSeq) {
			delete(c.drafts, d.EntityID)
		}
	}
}

// SetDraftStatus updates the selected entity's draft triage_status without altering summary or labels.
func (c *inboxController) SetDraftStatus(st domain.TriageStatus) {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.Status = st
	d.StatusDirty = (st != d.BaseStatus)
	d.StatusExplicit = true
	c.editorStatus.Set(st)
	c.commitDraftDirtyState(d)
}

// OnSummaryInputChanged records summary text edits without touching LabelsDirty.
func (c *inboxController) OnSummaryInputChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	val := c.editorSummary.Peek()
	d.SummaryText = val
	d.SummaryDirty = (val != stringPtrValue(d.BaseSummary))
	c.commitDraftDirtyState(d)
}

// OnNewLabelInputChanged persists in-flight new-label input per entity (R2).
func (c *inboxController) OnNewLabelInputChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.NewLabelInput = c.newLabelInput.Peek()
	c.commitDraftDirtyState(d)
}

// OnEditingLabelTextChanged persists in-flight inline label edit text per entity (R2).
func (c *inboxController) OnEditingLabelTextChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.EditingLabelText = c.editingLabelText.Peek()
	c.commitDraftDirtyState(d)
}

// OnOrphanedLabelTextChanged persists edits to a label whose original value was removed
// concurrently on the server, without touching NewLabelInput (R2).
func (c *inboxController) OnOrphanedLabelTextChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.OrphanedLabelText = c.orphanedLabelText.Peek()
	c.commitDraftDirtyState(d)
}

// SaveOrphanedLabelAsNew appends the preserved orphaned label edit as a new lossless label
// without altering existing server labels or NewLabelInput (R2).
func (c *inboxController) SaveOrphanedLabelAsNew() bool {
	d := c.ensureDraftForSelected()
	if d == nil || !d.EditingLabelOrphaned {
		return false
	}
	raw := c.orphanedLabelText.Peek()
	if strings.TrimSpace(raw) == "" {
		c.labelError.Set("标签不能全为空白字符")
		return false
	}
	if slices.Contains(d.Labels, raw) {
		c.labelError.Set("已存在完全相同的标签")
		return false
	}
	c.labelError.Set("")
	d.Labels = append(slices.Clone(d.Labels), raw)
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
	d.EditingLabelOrphaned = false
	d.OrphanedLabelOrig = ""
	d.OrphanedLabelText = ""
	c.editorLabels.Set(slices.Clone(d.Labels))
	c.editingLabelOrphaned.Set(false)
	c.orphanedLabelOrig.Set("")
	c.orphanedLabelText.Set("")
	c.commitDraftDirtyState(d)
	return true
}

// DiscardOrphanedLabelEdit dismisses the orphaned label recovery card without touching NewLabelInput (R2).
func (c *inboxController) DiscardOrphanedLabelEdit() {
	if selID := c.selectedEntityID.Peek(); selID != "" {
		if d := c.drafts[selID]; d != nil {
			d.EditingLabelOrphaned = false
			d.OrphanedLabelOrig = ""
			d.OrphanedLabelText = ""
			c.commitDraftDirtyState(d)
		}
	}
	c.editingLabelOrphaned.Set(false)
	c.orphanedLabelOrig.Set("")
	c.orphanedLabelText.Set("")
	c.labelError.Set("")
}

// AddDraftLabel appends an exact lossless label (preserving commas, newlines, leading/trailing spaces).
func (c *inboxController) AddDraftLabel(raw string) bool {
	d := c.ensureDraftForSelected()
	if d == nil {
		return false
	}
	if strings.TrimSpace(raw) == "" {
		c.labelError.Set("标签不能全为空白字符")
		return false
	}
	if slices.Contains(d.Labels, raw) {
		c.labelError.Set("已存在完全相同的标签")
		return false
	}
	c.labelError.Set("")
	d.Labels = append(slices.Clone(d.Labels), raw)
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
	d.NewLabelInput = ""
	c.editorLabels.Set(slices.Clone(d.Labels))
	c.newLabelInput.Set("")
	c.commitDraftDirtyState(d)
	return true
}

// StartEditLabel opens inline raw-value editing for label at idx and persists the state in draft (R2).
func (c *inboxController) StartEditLabel(idx int) {
	d := c.ensureDraftForSelected()
	if d == nil || idx < 0 || idx >= len(d.Labels) {
		return
	}
	c.labelError.Set("")
	d.EditingLabelIndex = idx
	d.EditingLabelOrig = d.Labels[idx]
	d.EditingLabelText = d.Labels[idx]
	c.editingLabelIndex.Set(idx)
	c.editingLabelText.Set(d.Labels[idx])
	c.commitDraftDirtyState(d)
}

// CancelEditLabel closes inline raw-value label editing without changing the label.
func (c *inboxController) CancelEditLabel() {
	if selID := c.selectedEntityID.Peek(); selID != "" {
		if d := c.drafts[selID]; d != nil {
			d.EditingLabelIndex = -1
			d.EditingLabelOrig = ""
			d.EditingLabelText = ""
			c.commitDraftDirtyState(d)
		}
	}
	c.editingLabelIndex.Set(-1)
	c.editingLabelText.Set("")
	c.labelError.Set("")
}

// SaveEditLabel replaces label at idx with the exact raw text (never trimmed or split).
func (c *inboxController) SaveEditLabel(idx int, raw string) bool {
	d := c.ensureDraftForSelected()
	if d == nil || idx < 0 || idx >= len(d.Labels) {
		return false
	}
	if strings.TrimSpace(raw) == "" {
		c.labelError.Set("标签不能全为空白字符")
		return false
	}
	for i, existing := range d.Labels {
		if i != idx && existing == raw {
			c.labelError.Set("与其他标签完全重复")
			return false
		}
	}
	c.labelError.Set("")
	next := slices.Clone(d.Labels)
	next[idx] = raw
	d.Labels = next
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
	d.EditingLabelIndex = -1
	d.EditingLabelOrig = ""
	d.EditingLabelText = ""
	c.editorLabels.Set(slices.Clone(d.Labels))
	c.editingLabelIndex.Set(-1)
	c.editingLabelText.Set("")
	c.commitDraftDirtyState(d)
	return true
}

// RemoveDraftLabel deletes the label at idx losslessly.
func (c *inboxController) RemoveDraftLabel(idx int) {
	d := c.ensureDraftForSelected()
	if d == nil || idx < 0 || idx >= len(d.Labels) {
		return
	}
	next := make([]string, 0, len(d.Labels)-1)
	next = append(next, d.Labels[:idx]...)
	next = append(next, d.Labels[idx+1:]...)
	d.Labels = next
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
	c.editorLabels.Set(slices.Clone(d.Labels))
	if d.EditingLabelIndex == idx {
		d.EditingLabelIndex = -1
		d.EditingLabelOrig = ""
		d.EditingLabelText = ""
	} else if d.EditingLabelIndex > idx {
		d.EditingLabelIndex--
	}
	c.editingLabelIndex.Set(d.EditingLabelIndex)
	c.editingLabelText.Set(d.EditingLabelText)
	c.labelError.Set("")
	c.commitDraftDirtyState(d)
}

// DiscardDraftAndReloadLatest discards unsaved edits for the selected entity and loads
// the freshest server snapshot and latest observation head.
func (c *inboxController) DiscardDraftAndReloadLatest() {
	selID := c.selectedEntityID.Peek()
	if selID == "" {
		return
	}
	c.discardDraftAndReload(selID, "已加载最新状态", nil)
}

func (c *inboxController) discardDraftAndReload(entityID, feedbackMsg string, fallbackLatest *domain.Entity) {
	delete(c.drafts, entityID)
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")
	c.actionError.Set("")
	c.actionFeedback.Set(feedbackMsg)

	if c.detailCancel != nil {
		c.detailCancel()
		c.detailCancel = nil
	}
	c.bumpDetailReqGen()
	c.userDetailInFlight = false
	c.detailRefreshPending.Store(false)

	ctx := context.Background()
	knownCatalog := maps.Clone(c.sourceCatalog.Peek())
	res := c.fetchDetailAsyncPayload(ctx, entityID, "", defaultDetailObservationsLimit, true, knownCatalog)
	if res.err != nil {
		if fallbackLatest == nil {
			c.actionError.Set("加载最新事项失败：" + sanitizeUserVisibleSummary(res.err.Error()))
			return
		}
		fresh := fallbackLatest.Clone()
		curDet := c.detail.Peek()
		curDet.loaded = true
		curDet.entity = fresh
		c.detail.Set(curDet)
		c.syncEditorFromEntity(fresh)
		c.scheduleInboxEventBusRefresh()
		return
	}
	ent := res.entOut.Entity.Clone()
	headMsg := res.entOut.HeadMessage.Clone()
	viewMsg := res.msgOut.Message.Clone()
	dispName, tomb := c.resolveSourceDisplayPeek(ent.SourceKey, "")
	if res.sourceInfo != nil {
		dispName = res.sourceInfo.DisplayName
		tomb = res.sourceInfo.IsUninstalledPlugin()
	}

	c.serverLatest.Set(&ent)
	c.selectedMessageID.Set(viewMsg.ID)
	c.bodyContent.Set(viewMsg.Content)
	c.detail.Set(detailState{
		loaded:              true,
		entity:              ent,
		headMessage:         headMsg,
		viewingMessage:      viewMsg,
		observations:        cloneObservations(res.entOut.Observations),
		hasMoreObservations: res.entOut.HasMoreObservations,
		nextBeforeSeq:       clonePtr(res.entOut.NextBeforeSeq),
		deliveries:          res.msgOut.Deliveries,
		sourceDisplayName:   dispName,
		sourceTombstoned:    tomb,
	})
	c.syncEditorFromEntity(ent)
	c.scheduleInboxEventBusRefresh()
}

// QuickTriage submits an atomic human status transition (including "退回待分拣" -> untriaged)
// using PatchPreserve for summary and labels so unsaved text/label drafts are never clobbered.
func (c *inboxController) QuickTriage(targetStatus domain.TriageStatus) {
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	if activeKind := c.kindFilter.Peek(); activeKind != "" && det.headMessage.Kind != activeKind {
		return
	}
	id := det.entity.ID
	expectedRev := det.entity.TriageRevision
	basedOnSeq := det.entity.ObservationSeq
	if d := c.drafts[id]; d != nil {
		expectedRev = d.BaseRevision
		basedOnSeq = d.BaseObservationSeq
	}

	input := domain.EntityTriageInput{
		EntityID:         id,
		TriageStatus:     targetStatus,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: expectedRev,
		BasedOnSeq:       domain.Ptr(basedOnSeq),
		Summary:          domain.Preserve[string](),
		Labels:           domain.Preserve[[]string](),
		ExplicitStatus:   true,
	}
	c.executeTriage(input, true)
}

// SubmitDraft saves the user's draft triage edits with strict tri-state FieldPatch, CAS,
// BasedOnSeq staleness check, and R1 ExplicitStatus preservation.
func (c *inboxController) SubmitDraft() {
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	if activeKind := c.kindFilter.Peek(); activeKind != "" && det.headMessage.Kind != activeKind {
		return
	}
	id := det.entity.ID
	d := c.drafts[id]

	expectedRev := det.entity.TriageRevision
	basedOnSeq := det.entity.ObservationSeq
	targetStatus := c.editorStatus.Peek()
	summaryPatch := domain.Preserve[string]()
	labelsPatch := domain.Preserve[[]string]()
	explicitStatus := false

	if d != nil {
		expectedRev = d.BaseRevision
		basedOnSeq = d.BaseObservationSeq
		targetStatus = d.Status
		explicitStatus = d.StatusDirty || d.StatusExplicit
		if d.SummaryDirty {
			if strings.TrimSpace(d.SummaryText) == "" {
				summaryPatch = domain.Clear[string]()
			} else {
				summaryPatch = domain.Set(d.SummaryText)
			}
		}
		if d.LabelsDirty {
			if len(d.Labels) == 0 {
				labelsPatch = domain.Clear[[]string]()
			} else {
				labels := slices.Clone(d.Labels)
				if labels == nil {
					labels = []string{}
				}
				labelsPatch = domain.Set(labels)
			}
		}
	}

	input := domain.EntityTriageInput{
		EntityID:         id,
		TriageStatus:     targetStatus,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: expectedRev,
		BasedOnSeq:       domain.Ptr(basedOnSeq),
		Summary:          summaryPatch,
		Labels:           labelsPatch,
		ExplicitStatus:   explicitStatus,
	}
	c.executeTriage(input, false)
}

func (c *inboxController) executeTriage(input domain.EntityTriageInput, quickStatusOnly bool) {
	updated, err := c.svc.TriageEntity(context.Background(), input)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) {
			switch domErr.Code {
			case domain.ErrCodeTriageConflict:
				c.openOrUpdateConflictDialog(input, quickStatusOnly, domErr)
				return
			case domain.ErrCodeStaleObservation:
				c.handleStaleObservationError(input, domErr)
				return
			}
		}
		c.actionError.Set("保存分拣失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	c.applySuccessfulTriage(updated, quickStatusOnly)
}

func (c *inboxController) handleStaleObservationError(input domain.EntityTriageInput, domErr *domain.Error) {
	// If the conflict confirmation dialog is already open for this entity, advance its
	// ServerLatest (including ObservationSeq) so the user can review and confirm without looping.
	if c.conflictOpen.Peek() {
		if cs := c.conflictState.Peek(); cs != nil && cs.EntityID == input.EntityID {
			c.openOrUpdateConflictDialog(input, cs.QuickStatusOnly, domErr)
			c.scheduleInboxEventBusRefresh()
			return
		}
	}

	var latestSeq int64
	if domErr.CurrentEntity != nil {
		cp := domErr.CurrentEntity.Clone()
		latestSeq = cp.ObservationSeq
		c.serverLatest.Set(&cp)
	}
	baseSeq := int64(0)
	if input.BasedOnSeq != nil {
		baseSeq = *input.BasedOnSeq
	}
	if latestSeq > 0 && baseSeq > 0 {
		c.staleObservationNotice.Set(fmt.Sprintf(
			"该事项已有新观测（#%d），当前编辑基于快照 #%d，本地草稿已保留。请点击「切换至最新快照」核对后再保存。",
			latestSeq,
			baseSeq,
		))
	} else {
		c.staleObservationNotice.Set("该事项已有更新的观测快照，本地草稿已保留。请切换至最新快照核对后再保存。")
	}
	c.actionError.Set("")
	// Trigger an async single-flight refresh so the latest observation appears in the timeline immediately.
	c.scheduleInboxEventBusRefresh()
}

func (c *inboxController) applySuccessfulTriage(updated domain.Entity, quickStatusOnly bool) {
	c.conflictOpen.Set(false)
	c.conflictState.Set(nil)
	c.actionError.Set("")
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")

	id := updated.ID
	fresh := updated.Clone()
	c.serverLatest.Set(&fresh)

	curDet := c.detail.Peek()
	nextDet := curDet
	nextDet.loaded = true
	nextDet.entity = fresh
	nextDet.viewingMessage.TriageStatus = fresh.TriageStatus
	nextDet.viewingMessage.TriagedBy = clonePtr(fresh.TriagedBy)
	nextDet.viewingMessage.TriagedAt = clonePtr(fresh.TriagedAt)
	nextDet.viewingMessage.TriageRevision = fresh.TriageRevision
	nextDet.viewingMessage.Summary = clonePtr(fresh.Summary)
	nextDet.viewingMessage.Labels = slices.Clone(fresh.Labels)
	c.detail.Set(nextDet)

	if quickStatusOnly {
		if d := c.drafts[id]; d != nil && d.HasPendingEdits() {
			// R1 & R2: rebuild draft baseline from the returned server snapshot,
			// preserving truly modified fields and in-flight label inputs while
			// syncing non-dirty fields so subsequent saves never resurrect stale values.
			d.RebaseFromServer(fresh, true)
			c.applyDraftToEditor(d)
			c.commitDraftDirtyState(d)
		} else {
			delete(c.drafts, id)
			c.syncEditorFromEntity(fresh)
		}
		if fresh.TriageStatus == domain.TriageStatusUntriaged {
			c.actionFeedback.Set("已退回待分拣")
		} else {
			c.actionFeedback.Set("已更新状态：" + formatTriageStatusLabel(fresh.TriageStatus))
		}
	} else {
		if d := c.drafts[id]; d != nil && d.HasInFlightLabelInput() {
			d.StatusDirty = false
			d.StatusExplicit = false
			d.SummaryDirty = false
			d.LabelsDirty = false
			d.RebaseFromServer(fresh, true)
			c.applyDraftToEditor(d)
			c.commitDraftDirtyState(d)
		} else {
			delete(c.drafts, id)
			c.syncEditorFromEntity(fresh)
		}
		c.actionFeedback.Set("已保存分拣")
	}

	c.scheduleInboxEventBusRefresh()
}

func (c *inboxController) openOrUpdateConflictDialog(
	input domain.EntityTriageInput,
	quickStatusOnly bool,
	domErr *domain.Error,
) {
	var serverSnap domain.Entity
	entityTitle := c.detail.Peek().headMessage.Title
	if domErr.CurrentEntity != nil {
		serverSnap = domErr.CurrentEntity.Clone()
	} else if out, err := c.getEntityFn(context.Background(), domain.EntityGetInput{EntityID: input.EntityID}); err == nil {
		serverSnap = out.Entity.Clone()
		if out.HeadMessage.Title != "" {
			entityTitle = out.HeadMessage.Title
		}
	} else {
		c.actionError.Set("检测到并发更新，但无法读取最新事项：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	c.serverLatest.Set(&serverSnap)

	localSummary := c.editorSummary.Peek()
	localLabels := slices.Clone(c.editorLabels.Peek())
	localSummaryChanged := input.Summary.Op != domain.PatchPreserve
	localLabelsChanged := input.Labels.Op != domain.PatchPreserve

	prev := c.conflictState.Peek()
	conflictCount := 1
	hint := "你编辑期间该事项已被其他操作更新。请对比服务端最新状态与本地草稿后决定。"
	if prev != nil && prev.EntityID == input.EntityID && c.conflictOpen.Peek() {
		conflictCount = prev.ConflictCount + 1
		if domErr.Code == domain.ErrCodeStaleObservation ||
			(serverSnap.ObservationSeq > prev.ServerLatest.ObservationSeq && serverSnap.TriageRevision == prev.ServerLatest.TriageRevision) {
			hint = fmt.Sprintf(
				"确认覆盖期间服务端收到新观测（观测 #%d · 版本 #%d），已阻止无条件覆盖，请重新核对。",
				serverSnap.ObservationSeq,
				serverSnap.TriageRevision,
			)
		} else {
			hint = fmt.Sprintf(
				"确认覆盖期间服务端再次发生更新（最新版本 #%d · 观测 #%d），已阻止无条件覆盖，请重新核对。",
				serverSnap.TriageRevision,
				serverSnap.ObservationSeq,
			)
		}
	}

	cs := &TriageConflictState{
		EntityID:            input.EntityID,
		EntityTitle:         entityTitle,
		AttemptedInput:      input,
		QuickStatusOnly:     quickStatusOnly,
		ServerLatest:        serverSnap,
		LocalStatus:         input.TriageStatus,
		LocalSummary:        localSummary,
		LocalSummaryChanged: localSummaryChanged,
		LocalLabels:         localLabels,
		LocalLabelsChanged:  localLabelsChanged,
		ConflictCount:       conflictCount,
		ErrorHint:           hint,
	}
	c.conflictState.Set(cs)
	c.conflictOpen.Set(true)
}

// ResolveConflictDiscard closes the conflict modal, discards local draft, and loads server latest.
func (c *inboxController) ResolveConflictDiscard() {
	cs := c.conflictState.Peek()
	c.conflictOpen.Set(false)
	c.conflictState.Set(nil)
	if cs == nil {
		return
	}
	c.discardDraftAndReload(cs.EntityID, "已放弃本地草稿并加载服务端最新状态", &cs.ServerLatest)
}

// ResolveConflictOverwrite retries the human triage mutation using CAS against the exact
// ServerLatest.TriageRevision shown in the modal. If a 3rd concurrent update occurs while
// the modal is open, CAS rejects it again and refreshes the modal without losing the draft.
func (c *inboxController) ResolveConflictOverwrite() {
	cs := c.conflictState.Peek()
	if cs == nil {
		return
	}
	retryInput := cs.AttemptedInput
	retryInput.Actor = domain.TriageActorHuman
	retryInput.ExpectedRevision = cs.ServerLatest.TriageRevision
	retryInput.BasedOnSeq = domain.Ptr(cs.ServerLatest.ObservationSeq)
	c.executeTriage(retryInput, cs.QuickStatusOnly)
}
