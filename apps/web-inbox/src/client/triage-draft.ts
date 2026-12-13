import type {
  Message,
  MessageTriageRequest,
  TriageStatus,
} from "../shared/types.js"
import {
  hasTriageBaselineChanged,
  hasUnsavedTriageDraft,
  labelsEqual,
  mergeLabelsWithInput,
} from "./format.js"

export type TriageBasePayload = Omit<MessageTriageRequest, "expected" | "force">

export type TriageSubmissionAction = "save" | "return_untriaged"

export interface TriageDraft {
  triageStatus: TriageStatus
  summary: string
  labels: string[]
  labelDraftInput: string
  statusRev: number
  summaryRev: number
  labelsRev: number
}

export interface TriageSubmissionSnapshot {
  action: TriageSubmissionAction
  submittedSummary: boolean
  submittedLabels: boolean
  sentStatusRev: number
  sentSummaryRev: number
  sentLabelsRev: number
  submittedBaseline: Message
}

export interface TriageSaveSuccessResult {
  nextBaseline: Message
  nextDraft: TriageDraft
  stillDirty: boolean
  feedbackKind: "ok" | "warn"
  feedbackText: string
  nextExternalLatest: Message | null
}

export function createEmptyTriageDraft(): TriageDraft {
  return {
    triageStatus: "untriaged",
    summary: "",
    labels: [],
    labelDraftInput: "",
    statusRev: 0,
    summaryRev: 0,
    labelsRev: 0,
  }
}

export function createTriageDraft(message: Message): TriageDraft {
  return {
    triageStatus: message.triage_status,
    summary: message.summary ?? "",
    labels: [...message.labels],
    labelDraftInput: "",
    statusRev: 0,
    summaryRev: 0,
    labelsRev: 0,
  }
}

export function getEffectiveDraftLabels(
  draft: Pick<TriageDraft, "labels" | "labelDraftInput">,
): string[] {
  return mergeLabelsWithInput(draft.labels, draft.labelDraftInput)
}

export function updateDraftTriageStatus(
  draft: TriageDraft,
  triageStatus: TriageStatus,
): TriageDraft {
  if (draft.triageStatus === triageStatus) {
    return draft
  }
  return {
    ...draft,
    triageStatus,
    statusRev: draft.statusRev + 1,
  }
}

export function updateDraftSummary(
  draft: TriageDraft,
  summary: string,
): TriageDraft {
  if (draft.summary === summary) {
    return draft
  }
  return {
    ...draft,
    summary,
    summaryRev: draft.summaryRev + 1,
  }
}

export function updateDraftLabelInput(
  draft: TriageDraft,
  labelDraftInput: string,
): TriageDraft {
  if (draft.labelDraftInput === labelDraftInput) {
    return draft
  }
  return {
    ...draft,
    labelDraftInput,
    labelsRev: draft.labelsRev + 1,
  }
}

export function commitDraftLabelInput(draft: TriageDraft): TriageDraft {
  if (draft.labelDraftInput.trim().length === 0) {
    return draft
  }
  const nextLabels = mergeLabelsWithInput(draft.labels, draft.labelDraftInput)
  return {
    ...draft,
    labels: nextLabels,
    labelDraftInput: "",
    labelsRev: draft.labelsRev + 1,
  }
}

export function removeDraftLabel(
  draft: TriageDraft,
  label: string,
): TriageDraft {
  if (!draft.labels.includes(label)) {
    return draft
  }
  return {
    ...draft,
    labels: draft.labels.filter((item) => item !== label),
    labelsRev: draft.labelsRev + 1,
  }
}

export function buildTriageSubmission(
  baseline: Message,
  draft: TriageDraft,
  targetStatus: TriageStatus,
  action: TriageSubmissionAction,
): {
  basePayload: TriageBasePayload
  snapshot: TriageSubmissionSnapshot
} {
  const includeDraftFields = action === "save"
  const basePayload: TriageBasePayload = {
    triage_status: targetStatus,
  }
  if (includeDraftFields) {
    const baselineSummary = baseline.summary ?? ""
    if (draft.summary !== baselineSummary) {
      basePayload.summary =
        draft.summary.trim().length === 0 ? null : draft.summary
    }
    const effectiveLabels = getEffectiveDraftLabels(draft)
    if (!labelsEqual(effectiveLabels, baseline.labels)) {
      basePayload.labels = effectiveLabels
    }
  }
  return {
    basePayload,
    snapshot: {
      action,
      submittedSummary: includeDraftFields,
      submittedLabels: includeDraftFields,
      sentStatusRev: draft.statusRev,
      sentSummaryRev: draft.summaryRev,
      sentLabelsRev: draft.labelsRev,
      submittedBaseline: baseline,
    },
  }
}

export function reconcileTriageSaveSuccess(params: {
  updated: Message
  currentDraft: TriageDraft
  snapshot: TriageSubmissionSnapshot
  currentExternalLatest: Message | null
}): TriageSaveSuccessResult {
  const { updated, currentDraft, snapshot, currentExternalLatest } = params

  const statusChangedInFlight =
    currentDraft.statusRev !== snapshot.sentStatusRev
  const nextTriageStatus = statusChangedInFlight
    ? currentDraft.triageStatus
    : updated.triage_status

  const summaryChangedInFlight =
    currentDraft.summaryRev !== snapshot.sentSummaryRev
  const preserveSummary = snapshot.submittedSummary
    ? summaryChangedInFlight
    : summaryChangedInFlight ||
      currentDraft.summary !== (snapshot.submittedBaseline.summary ?? "")
  const nextSummary = preserveSummary
    ? currentDraft.summary
    : (updated.summary ?? "")

  const labelsChangedInFlight =
    currentDraft.labelsRev !== snapshot.sentLabelsRev
  const preserveLabels = snapshot.submittedLabels
    ? labelsChangedInFlight
    : labelsChangedInFlight ||
      currentDraft.labelDraftInput.length > 0 ||
      !labelsEqual(
        getEffectiveDraftLabels(currentDraft),
        snapshot.submittedBaseline.labels,
      )
  const nextLabels = preserveLabels
    ? [...currentDraft.labels]
    : [...updated.labels]
  const nextLabelDraftInput = preserveLabels ? currentDraft.labelDraftInput : ""

  const nextDraft: TriageDraft = {
    triageStatus: nextTriageStatus,
    summary: nextSummary,
    labels: nextLabels,
    labelDraftInput: nextLabelDraftInput,
    statusRev: currentDraft.statusRev,
    summaryRev: currentDraft.summaryRev,
    labelsRev: currentDraft.labelsRev,
  }

  const stillDirty = hasUnsavedTriageDraft(updated, nextDraft)
  const feedbackKind: "ok" | "warn" = stillDirty ? "warn" : "ok"
  let feedbackText: string
  if (snapshot.action === "return_untriaged") {
    feedbackText = stillDirty
      ? "已退回待分拣，未保存的草稿更改已保留"
      : "已退回待分拣"
  } else {
    feedbackText = stillDirty
      ? "先前提交已保存，当前仍有未保存更改"
      : "分拣已保存"
  }

  const nextExternalLatest =
    currentExternalLatest !== null &&
    hasTriageBaselineChanged(updated, currentExternalLatest)
      ? currentExternalLatest
      : null

  return {
    nextBaseline: updated,
    nextDraft,
    stillDirty,
    feedbackKind,
    feedbackText,
    nextExternalLatest,
  }
}
