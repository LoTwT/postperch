import { useEffect, useRef, useState } from "preact/hooks"
import type {
  Delivery,
  Message,
  MessageTriageRequest,
  TriageStatus,
} from "../../shared/types.js"
import { ApiClientError, setMessageRead, triageMessage } from "../api.js"
import {
  type DeliveryIntent,
  type DispatchFeedback,
  type ExecuteTrackedDeliveryIntent,
  formatDispatchSuccessText,
  formatReconcileFeedback,
  getBrowserStorage,
  isFeedbackStale,
  type ReconcileMessageResult,
  type RecoveredDeliveryRef,
  UNCERTAIN_DISPATCH_TEXT,
} from "../dispatch.js"
import {
  deliveryStatusChipClass,
  deliveryStatusLabel,
  formatTimestamp,
  hasReadFieldsChanged,
  hasTriageBaselineChanged,
  hasUnsavedTriageDraft,
  type MessageUpdateScope,
  mergeReadFields,
  mergeTriageFields,
  parseLabelsInput,
  parseSafeExternalUrl,
  triageStatusLabel,
} from "../format.js"
import {
  createUuid,
  hasPendingDispatch,
  type PendingDispatchRecord,
  removePendingDispatch,
} from "../pending-dispatches.js"
import {
  buildTriageSubmission,
  commitDraftLabelInput,
  createEmptyTriageDraft,
  createTriageDraft,
  type ExternalLatestRecord,
  isStaleRelativeToConflict,
  isStrictlyOlderTriageSnapshot,
  reconcileConflictAdoptLatest,
  reconcileTriageSaveSuccess,
  removeDraftLabel,
  selectNewerTriageSnapshot,
  type TriageBasePayload,
  type TriageDraft,
  type TriageSubmissionAction,
  type TriageSubmissionSnapshot,
  updateDraftLabelInput,
  updateDraftSummary,
  updateDraftTriageStatus,
} from "../triage-draft.js"
import { PendingDispatchesList } from "./PendingDispatchesList.js"
import { RecoveredDeliveriesNotice } from "./RecoveredDeliveriesNotice.js"
import { TriageConflictModal } from "./TriageConflictModal.js"
import { UnknownConfirmModal } from "./UnknownConfirmModal.js"

const TRIAGE_OPTIONS: readonly TriageStatus[] = [
  "untriaged",
  "triaged",
  "archived",
  "dismissed",
] as const

type DetailFeedback = DispatchFeedback & {
  source?: "triage"
}

interface TriageConflictState {
  messageId: string
  currentMessage: Message
  retryPayload: TriageBasePayload
  snapshot: TriageSubmissionSnapshot
  revision: number
}

export type { DeliveryIntent }

export interface MessageDetailProps {
  expectedMessageId: string | null
  message: Message | null
  deliveries: readonly Delivery[]
  pendingDispatches: readonly PendingDispatchRecord[]
  recoveredDeliveries: readonly RecoveredDeliveryRef[]
  inFlightRequestIds: ReadonlySet<string>
  configuredTargets: readonly string[]
  gatewayConnected: boolean
  loading: boolean
  detailError: string | null
  mobileHidden?: boolean
  onRefreshMessage: (messageId: string) => Promise<void>
  onReconcilePendingMessage: (
    messageId: string,
  ) => Promise<ReconcileMessageResult>
  onExecuteDeliveryIntent: ExecuteTrackedDeliveryIntent
  onDismissRecoveredDelivery: (deliveryId: string) => void
  onMessageUpdated: (updated: Message, scope?: MessageUpdateScope) => void
  onPendingChanged: () => void
  onInspectDelivery: (deliveryId: string) => void
  onBackMobile?: () => void
}

export function MessageDetail({
  expectedMessageId,
  message,
  deliveries,
  pendingDispatches,
  recoveredDeliveries,
  inFlightRequestIds,
  configuredTargets,
  gatewayConnected,
  loading,
  detailError,
  mobileHidden = false,
  onRefreshMessage,
  onReconcilePendingMessage,
  onExecuteDeliveryIntent,
  onDismissRecoveredDelivery,
  onMessageUpdated,
  onPendingChanged,
  onInspectDelivery,
  onBackMobile,
}: MessageDetailProps) {
  const [baseline, setBaseline] = useState<Message | null>(message)
  const [draft, setDraft] = useState<TriageDraft>(() =>
    message !== null ? createTriageDraft(message) : createEmptyTriageDraft(),
  )
  const [externalLatest, setExternalLatest] =
    useState<ExternalLatestRecord | null>(null)
  const [conflictState, setConflictState] =
    useState<TriageConflictState | null>(null)
  const [savingTriage, setSavingTriage] = useState(false)
  const [togglingRead, setTogglingRead] = useState(false)
  const [feedback, setFeedback] = useState<DetailFeedback | null>(null)

  const [selectedTargets, setSelectedTargets] = useState<string[]>([])
  const [dispatching, setDispatching] = useState(false)
  const [resendingDeliveryIds, setResendingDeliveryIds] = useState<
    ReadonlySet<string>
  >(() => new Set())
  const [reconcilingMessageIds, setReconcilingMessageIds] = useState<
    ReadonlySet<string>
  >(() => new Set())
  const [unknownConfirm, setUnknownConfirm] = useState<{
    delivery: Delivery
    requestId: string
    submitting: boolean
    uncertain: boolean
    error: string | null
  } | null>(null)

  // Stable draft UUIDs per target / failed delivery for in-session uncertain retries.
  const draftRequestIdsRef = useRef<
    Map<string, { messageId: string; requestId: string }>
  >(new Map())
  const failedResendDraftIdsRef = useRef<
    Map<string, { messageId: string; requestId: string }>
  >(new Map())

  // Synchronous per-action guards complement the App-level shared in-flight request_id lock.
  const dispatchInFlightRef = useRef(false)
  const failedResendInFlightRef = useRef<Set<string>>(new Set())
  const reconcilingRef = useRef(false)
  const unknownConfirmInFlightRef = useRef(false)

  // Live triage refs prevent stale closures when edits or refreshes arrive while a save is in flight.
  const baselineRef = useRef<Message | null>(baseline)
  const draftRef = useRef<TriageDraft>(draft)
  const externalLatestRef = useRef<ExternalLatestRecord | null>(externalLatest)
  const conflictStateRef = useRef<TriageConflictState | null>(conflictState)
  const externalLatestSeqRef = useRef(0)
  const triageSessionTokenRef = useRef(0)
  const activeTriageRequestTokenRef = useRef(0)
  const inFlightTriageSessionTokenRef = useRef<number | null>(null)
  const inFlightTriageSnapshotRef = useRef<TriageSubmissionSnapshot | null>(
    null,
  )
  const readRequestTokenRef = useRef(0)
  const inFlightReadSessionTokenRef = useRef<number | null>(null)

  const prevMessageIdRef = useRef<string | null>(null)
  const activeMessageIdRef = useRef<string | null>(expectedMessageId)
  activeMessageIdRef.current = expectedMessageId

  useEffect(() => {
    return () => {
      activeMessageIdRef.current = null
      triageSessionTokenRef.current += 1
    }
  }, [])

  const setExternalLatestRecord = (next: ExternalLatestRecord | null) => {
    externalLatestRef.current = next
    setExternalLatest(next)
  }

  const setConflictStateRecord = (next: TriageConflictState | null) => {
    conflictStateRef.current = next
    setConflictState(next)
  }

  const recordExternalLatest = (incoming: Message) => {
    const current = externalLatestRef.current
    if (
      current !== null &&
      (!hasTriageBaselineChanged(current.message, incoming) ||
        isStrictlyOlderTriageSnapshot(incoming, current.message))
    ) {
      return
    }
    const nextSeq = externalLatestSeqRef.current + 1
    externalLatestSeqRef.current = nextSeq
    setExternalLatestRecord({ message: incoming, seq: nextSeq })
  }

  const updateDraft = (updater: (current: TriageDraft) => TriageDraft) => {
    const next = updater(draftRef.current)
    if (next === draftRef.current) {
      return
    }
    draftRef.current = next
    setDraft(next)
    const currentBaseline = baselineRef.current
    const nextDirty =
      currentBaseline !== null && hasUnsavedTriageDraft(currentBaseline, next)
    setFeedback((prev) => {
      if (prev === null || prev.source !== "triage") {
        return prev
      }
      if (prev.kind === "ok") {
        return null
      }
      if (prev.kind === "warn" && !nextDirty) {
        return null
      }
      return prev
    })
  }

  useEffect(() => {
    if (message === null) {
      triageSessionTokenRef.current += 1
      activeTriageRequestTokenRef.current += 1
      inFlightTriageSessionTokenRef.current = null
      inFlightTriageSnapshotRef.current = null
      externalLatestSeqRef.current = 0
      setSavingTriage(false)
      readRequestTokenRef.current += 1
      inFlightReadSessionTokenRef.current = null
      setTogglingRead(false)
      prevMessageIdRef.current = null
      baselineRef.current = null
      setBaseline(null)
      const emptyDraft = createEmptyTriageDraft()
      draftRef.current = emptyDraft
      setDraft(emptyDraft)
      setExternalLatestRecord(null)
      setConflictStateRecord(null)
      setUnknownConfirm(null)
      setFeedback(null)
      draftRequestIdsRef.current.clear()
      failedResendDraftIdsRef.current.clear()
      return
    }

    const isDifferentMessage = prevMessageIdRef.current !== message.id
    if (isDifferentMessage) {
      triageSessionTokenRef.current += 1
      activeTriageRequestTokenRef.current += 1
      inFlightTriageSessionTokenRef.current = null
      inFlightTriageSnapshotRef.current = null
      externalLatestSeqRef.current = 0
      setSavingTriage(false)
      readRequestTokenRef.current += 1
      inFlightReadSessionTokenRef.current = null
      setTogglingRead(false)
      prevMessageIdRef.current = message.id
      baselineRef.current = message
      setBaseline(message)
      const nextDraft = createTriageDraft(message)
      draftRef.current = nextDraft
      setDraft(nextDraft)
      setExternalLatestRecord(null)
      setConflictStateRecord(null)
      setUnknownConfirm(null)
      setFeedback(null)
      draftRequestIdsRef.current.clear()
      failedResendDraftIdsRef.current.clear()
      return
    }

    const currentBaseline = baselineRef.current
    if (currentBaseline === null) {
      baselineRef.current = message
      setBaseline(message)
      const nextDraft = createTriageDraft(message)
      draftRef.current = nextDraft
      setDraft(nextDraft)
      return
    }

    // Echo of our own save/adopt state update: avoid clearing a newer externalLatest notice.
    if (message === currentBaseline) {
      return
    }

    const currentDraft = draftRef.current
    const baselineChanged = hasTriageBaselineChanged(currentBaseline, message)
    const readChanged = hasReadFieldsChanged(currentBaseline, message)

    // Keep open 409 conflict modal synchronized with newer server snapshots while ignoring stale reads.
    const activeConflict = conflictStateRef.current
    if (activeConflict !== null && activeConflict.messageId === message.id) {
      if (readChanged) {
        const withRead = mergeReadFields(currentBaseline, message)
        baselineRef.current = withRead
        setBaseline(withRead)
      }
      const isStaleConflictRead = isStaleRelativeToConflict(
        message,
        activeConflict.currentMessage,
        activeConflict.snapshot.submittedBaseline,
      )
      if (!isStaleConflictRead) {
        if (baselineChanged) {
          recordExternalLatest(message)
        }
        if (
          inFlightTriageSnapshotRef.current === null &&
          hasTriageBaselineChanged(activeConflict.currentMessage, message)
        ) {
          setConflictStateRecord({
            ...activeConflict,
            currentMessage: message,
            revision: activeConflict.revision + 1,
          })
        }
      }
      return
    }

    // Never overwrite triage baseline or draft from a background refresh while a triage save is in flight
    // (an edit reverted to the old baseline value must still survive until the save reconciles).
    if (inFlightTriageSnapshotRef.current !== null) {
      if (readChanged) {
        const withRead = mergeReadFields(currentBaseline, message)
        baselineRef.current = withRead
        setBaseline(withRead)
      }
      if (baselineChanged) {
        recordExternalLatest(message)
      }
      return
    }

    const dirty = hasUnsavedTriageDraft(currentBaseline, currentDraft)

    if (!dirty) {
      baselineRef.current = message
      setBaseline(message)
      if (baselineChanged) {
        const nextDraft: TriageDraft = {
          ...createTriageDraft(message),
          labelDraftInput: currentDraft.labelDraftInput,
          statusRev: currentDraft.statusRev,
          summaryRev: currentDraft.summaryRev,
          labelsRev: currentDraft.labelsRev,
        }
        draftRef.current = nextDraft
        setDraft(nextDraft)
        setExternalLatestRecord(null)
      } else if (!readChanged) {
        setExternalLatestRecord(null)
      }
      setFeedback((prev) =>
        prev !== null && prev.source === "triage" && prev.kind === "warn"
          ? null
          : prev,
      )
    } else if (baselineChanged) {
      if (readChanged) {
        const withRead = mergeReadFields(currentBaseline, message)
        baselineRef.current = withRead
        setBaseline(withRead)
      }
      recordExternalLatest(message)
    } else if (readChanged) {
      const withRead = mergeReadFields(currentBaseline, message)
      baselineRef.current = withRead
      setBaseline(withRead)
    } else if (
      externalLatestRef.current === null ||
      !isStrictlyOlderTriageSnapshot(message, externalLatestRef.current.message)
    ) {
      setExternalLatestRecord(null)
    }
  }, [message])

  useEffect(() => {
    setSelectedTargets((prev) => {
      const valid = prev.filter((t) => configuredTargets.includes(t))
      if (valid.length > 0) {
        return valid.length === prev.length ? prev : valid
      }
      // Pre-select the first configured target for quick 1-click single dispatch.
      return configuredTargets.length > 0 && configuredTargets[0] !== undefined
        ? [configuredTargets[0]]
        : []
    })
  }, [configuredTargets])

  // Evict draft UUIDs and stale pending feedback once records are reconciled (including SSE/focus) or cleared.
  useEffect(() => {
    const activeIds = new Set(pendingDispatches.map((p) => p.request_id))
    const currentMessageId = message?.id ?? null

    for (const [targetId, entry] of draftRequestIdsRef.current.entries()) {
      if (
        entry.messageId !== currentMessageId ||
        (!activeIds.has(entry.requestId) &&
          !inFlightRequestIds.has(entry.requestId))
      ) {
        draftRequestIdsRef.current.delete(targetId)
      }
    }

    for (const [
      deliveryId,
      entry,
    ] of failedResendDraftIdsRef.current.entries()) {
      if (
        entry.messageId !== currentMessageId ||
        (!activeIds.has(entry.requestId) &&
          !inFlightRequestIds.has(entry.requestId))
      ) {
        failedResendDraftIdsRef.current.delete(deliveryId)
      }
    }

    setFeedback((prev) =>
      isFeedbackStale(prev, activeIds, inFlightRequestIds) ? null : prev,
    )

    if (
      unknownConfirm !== null &&
      unknownConfirm.uncertain &&
      !unknownConfirm.submitting &&
      !activeIds.has(unknownConfirm.requestId)
    ) {
      setUnknownConfirm(null)
      setFeedback({
        kind: "ok",
        text: "原未决请求已核对或已清除",
      })
    }
  }, [pendingDispatches, inFlightRequestIds, message?.id, unknownConfirm])

  const isDetailSynced =
    message !== null &&
    baseline !== null &&
    expectedMessageId !== null &&
    message.id === expectedMessageId &&
    baseline.id === expectedMessageId

  if (!isDetailSynced) {
    const hasInitialError =
      expectedMessageId !== null && detailError !== null && !loading
    return (
      <section
        class={`detail-pane${mobileHidden ? " mobile-hidden" : ""}`}
        aria-label="消息详情"
      >
        <div class="empty-state">
          {expectedMessageId === null ? (
            <span>从左侧选择一条消息</span>
          ) : hasInitialError ? (
            <>
              <div class="notice notice-danger" role="alert">
                <span>加载消息详情失败：{detailError}</span>
              </div>
              <div class="detail-actions">
                {onBackMobile !== undefined && (
                  <button
                    type="button"
                    class="btn btn-sm btn-ghost mobile-only-btn"
                    onClick={onBackMobile}
                  >
                    返回列表
                  </button>
                )}
                <button
                  type="button"
                  class="btn btn-sm btn-primary"
                  onClick={() => {
                    void onRefreshMessage(expectedMessageId)
                  }}
                >
                  重试
                </button>
              </div>
            </>
          ) : (
            <span>正在加载消息...</span>
          )}
        </div>
      </section>
    )
  }

  const displayMessage = message
  const safeExternalUrl = parseSafeExternalUrl(displayMessage.original_url)
  const isDirty = hasUnsavedTriageDraft(baseline, draft)

  const applyServerMessage = (
    updated: Message,
    conflictSnapshot?: TriageSubmissionSnapshot,
  ) => {
    let nextMessage = updated
    if (activeMessageIdRef.current === updated.id) {
      const currentBaseline = baselineRef.current
      nextMessage =
        currentBaseline !== null && currentBaseline.id === updated.id
          ? mergeTriageFields(currentBaseline, updated)
          : updated
      if (conflictSnapshot !== undefined) {
        const adopted = reconcileConflictAdoptLatest({
          updated: nextMessage,
          currentDraft: draftRef.current,
          snapshot: conflictSnapshot,
        })
        baselineRef.current = adopted.nextBaseline
        setBaseline(adopted.nextBaseline)
        draftRef.current = adopted.nextDraft
        setDraft(adopted.nextDraft)
        setExternalLatestRecord(null)
        setConflictStateRecord(null)
        setFeedback((prev) => {
          if (adopted.stillDirty) {
            return {
              kind: "warn",
              text: "已采用服务端最新基线，原提交之后的本地编辑已保留",
              source: "triage",
            }
          }
          return prev !== null && prev.source === "triage" ? null : prev
        })
      } else {
        baselineRef.current = nextMessage
        setBaseline(nextMessage)
        const nextDraft = createTriageDraft(nextMessage)
        draftRef.current = nextDraft
        setDraft(nextDraft)
        setExternalLatestRecord(null)
        setConflictStateRecord(null)
        setFeedback((prev) =>
          prev !== null && prev.source === "triage" ? null : prev,
        )
      }
    }
    onMessageUpdated(nextMessage, "triage")
  }

  const handleToggleRead = async () => {
    const targetId = displayMessage.id
    const nextRead = displayMessage.read_status !== "read"
    const sessionToken = triageSessionTokenRef.current
    if (inFlightReadSessionTokenRef.current === sessionToken) {
      return
    }
    const readToken = readRequestTokenRef.current + 1
    readRequestTokenRef.current = readToken
    inFlightReadSessionTokenRef.current = sessionToken
    setTogglingRead(true)
    setFeedback(null)
    try {
      const res = await setMessageRead(targetId, nextRead)
      const isSameActiveSession =
        triageSessionTokenRef.current === sessionToken &&
        activeMessageIdRef.current === targetId
      if (isSameActiveSession) {
        // Merge only read fields into baseline so a late read response never rolls back triage state or drafts.
        const currentBaseline = baselineRef.current
        if (currentBaseline !== null && currentBaseline.id === res.message.id) {
          const nextBaseline = mergeReadFields(currentBaseline, res.message)
          baselineRef.current = nextBaseline
          setBaseline(nextBaseline)
        }
        onMessageUpdated(res.message, "read")
      } else if (activeMessageIdRef.current !== targetId) {
        onMessageUpdated(res.message, "read")
      } else {
        void onRefreshMessage(targetId)
      }
    } catch (error) {
      if (
        triageSessionTokenRef.current === sessionToken &&
        activeMessageIdRef.current === targetId
      ) {
        setFeedback({
          kind: "danger",
          text: error instanceof Error ? error.message : "更新已读状态失败",
        })
      }
    } finally {
      if (readRequestTokenRef.current === readToken) {
        inFlightReadSessionTokenRef.current = null
        setTogglingRead(false)
      }
    }
  }

  const submitTriagePayload = async (
    targetMessageId: string,
    basePayload: TriageBasePayload,
    snapshot: TriageSubmissionSnapshot,
    options?: {
      expectedBaseline?: Message
      overwrittenMessage?: Message
    },
  ) => {
    const sessionToken = triageSessionTokenRef.current
    if (inFlightTriageSessionTokenRef.current === sessionToken) {
      return
    }
    const requestToken = activeTriageRequestTokenRef.current + 1
    activeTriageRequestTokenRef.current = requestToken
    inFlightTriageSessionTokenRef.current = sessionToken
    inFlightTriageSnapshotRef.current = snapshot
    const observedExternalSeqAtSubmit = externalLatestSeqRef.current
    setSavingTriage(true)
    setFeedback(null)
    try {
      const expectedBaseline =
        options?.expectedBaseline ?? snapshot.submittedBaseline
      const payload: MessageTriageRequest = {
        ...basePayload,
        expected: {
          triaged_at: expectedBaseline.triaged_at ?? null,
          triaged_by: expectedBaseline.triaged_by ?? null,
        },
      }

      const res = await triageMessage(targetMessageId, payload)
      const isSameActiveSession =
        triageSessionTokenRef.current === sessionToken &&
        activeMessageIdRef.current === targetMessageId

      if (isSameActiveSession) {
        if (activeTriageRequestTokenRef.current === requestToken) {
          inFlightTriageSnapshotRef.current = null
        }
        const currentBaseline = baselineRef.current
        const mergedUpdated =
          currentBaseline !== null && currentBaseline.id === res.message.id
            ? mergeTriageFields(currentBaseline, res.message)
            : res.message
        const result = reconcileTriageSaveSuccess({
          updated: mergedUpdated,
          currentDraft: draftRef.current,
          snapshot,
          currentExternalLatest: externalLatestRef.current,
          observedExternalSeqAtSubmit,
          overwrittenMessage: options?.overwrittenMessage,
        })
        baselineRef.current = result.nextBaseline
        draftRef.current = result.nextDraft
        setBaseline(result.nextBaseline)
        setDraft(result.nextDraft)
        setExternalLatestRecord(result.nextExternalLatest)
        setConflictStateRecord(null)
        setFeedback({
          kind: result.feedbackKind,
          text: result.feedbackText,
          source: "triage",
        })
        onMessageUpdated(result.nextBaseline, "triage")
      } else if (activeMessageIdRef.current !== targetMessageId) {
        onMessageUpdated(res.message, "triage")
      } else {
        void onRefreshMessage(targetMessageId)
      }
    } catch (error) {
      const isSameActiveSession =
        triageSessionTokenRef.current === sessionToken &&
        activeMessageIdRef.current === targetMessageId
      if (!isSameActiveSession) {
        return
      }
      if (
        error instanceof ApiClientError &&
        error.status === 409 &&
        error.code === "triage_stale" &&
        error.currentMessage !== undefined
      ) {
        const existingConflict = conflictStateRef.current
        const hasOpenConflictForMessage =
          existingConflict !== null &&
          existingConflict.messageId === targetMessageId
        let resolvedCurrent = selectNewerTriageSnapshot(
          error.currentMessage,
          externalLatestRef.current?.message,
        )
        if (hasOpenConflictForMessage) {
          resolvedCurrent = selectNewerTriageSnapshot(
            resolvedCurrent,
            existingConflict.currentMessage,
          )
        }
        if (externalLatestRef.current !== null) {
          recordExternalLatest(resolvedCurrent)
        }
        const nextRevision = hasOpenConflictForMessage
          ? hasTriageBaselineChanged(
              existingConflict.currentMessage,
              resolvedCurrent,
            ) || options?.overwrittenMessage !== undefined
            ? existingConflict.revision + 1
            : existingConflict.revision
          : 0
        setConflictStateRecord({
          messageId: targetMessageId,
          currentMessage: resolvedCurrent,
          retryPayload: basePayload,
          snapshot,
          revision: nextRevision,
        })
      } else {
        const activeConflict = conflictStateRef.current
        const latestExternal = externalLatestRef.current?.message
        if (
          activeConflict !== null &&
          activeConflict.messageId === targetMessageId &&
          latestExternal !== undefined &&
          !isStaleRelativeToConflict(
            latestExternal,
            activeConflict.currentMessage,
            activeConflict.snapshot.submittedBaseline,
          ) &&
          hasTriageBaselineChanged(
            activeConflict.currentMessage,
            latestExternal,
          )
        ) {
          setConflictStateRecord({
            ...activeConflict,
            currentMessage: latestExternal,
            revision: activeConflict.revision + 1,
          })
        }
        setFeedback({
          kind: "danger",
          text: error instanceof Error ? error.message : "保存分拣失败",
          source: "triage",
        })
      }
    } finally {
      if (activeTriageRequestTokenRef.current === requestToken) {
        inFlightTriageSessionTokenRef.current = null
        inFlightTriageSnapshotRef.current = null
        setSavingTriage(false)
      }
    }
  }

  const submitTriage = async (
    targetStatus: TriageStatus,
    action: TriageSubmissionAction,
  ) => {
    const currentBaseline = baselineRef.current ?? baseline
    const currentDraft = draftRef.current
    const { basePayload, snapshot } = buildTriageSubmission(
      currentBaseline,
      currentDraft,
      targetStatus,
      action,
    )
    await submitTriagePayload(displayMessage.id, basePayload, snapshot)
  }

  const clearDraftByRequestId = (requestId: string) => {
    for (const [targetId, entry] of draftRequestIdsRef.current.entries()) {
      if (entry.requestId === requestId) {
        draftRequestIdsRef.current.delete(targetId)
      }
    }
    for (const [
      deliveryId,
      entry,
    ] of failedResendDraftIdsRef.current.entries()) {
      if (entry.requestId === requestId) {
        failedResendDraftIdsRef.current.delete(deliveryId)
      }
    }
  }

  const isDraftStillActive = (requestId: string): boolean => {
    const storage = getBrowserStorage()
    if (storage !== undefined) {
      return hasPendingDispatch(storage, requestId)
    }
    return pendingDispatches.some((p) => p.request_id === requestId)
  }

  const executeDeliverySend = async (
    intent: DeliveryIntent,
    options?: {
      createdAt?: string
      skipRefresh?: boolean
      skipFeedback?: boolean
    },
  ) => {
    const outcome = await onExecuteDeliveryIntent(
      intent,
      options?.createdAt !== undefined
        ? { createdAt: options.createdAt }
        : undefined,
    )

    if (outcome.duplicateInFlight) {
      return outcome
    }

    if (!outcome.uncertain) {
      clearDraftByRequestId(intent.request_id)
    }

    if (outcome.ok && outcome.delivery !== undefined) {
      if (
        !options?.skipRefresh &&
        activeMessageIdRef.current === intent.message_id
      ) {
        await onRefreshMessage(intent.message_id)
      }
      if (
        !options?.skipFeedback &&
        activeMessageIdRef.current === intent.message_id
      ) {
        setFeedback({
          kind: "ok",
          text: formatDispatchSuccessText(
            outcome.delivery.id,
            outcome.deduplicated === true,
          ),
        })
      }
    } else if (outcome.uncertain) {
      if (
        !options?.skipFeedback &&
        activeMessageIdRef.current === intent.message_id
      ) {
        setFeedback({
          kind: "warn",
          text: outcome.errorText ?? UNCERTAIN_DISPATCH_TEXT,
          relatedRequestIds: [intent.request_id],
        })
      }
    } else if (outcome.alreadyResolved) {
      if (
        !options?.skipRefresh &&
        activeMessageIdRef.current === intent.message_id
      ) {
        await onRefreshMessage(intent.message_id)
      }
      if (
        !options?.skipFeedback &&
        activeMessageIdRef.current === intent.message_id
      ) {
        setFeedback({
          kind: "ok",
          text: outcome.errorText ?? "该请求已核对或已清除",
        })
      }
    } else if (
      !options?.skipFeedback &&
      activeMessageIdRef.current === intent.message_id
    ) {
      setFeedback({
        kind: "danger",
        text: outcome.errorText ?? "外发失败",
      })
    }

    return outcome
  }

  const toggleTargetSelection = (targetId: string) => {
    setSelectedTargets((prev) => {
      if (prev.includes(targetId)) {
        draftRequestIdsRef.current.delete(targetId)
        return prev.filter((item) => item !== targetId)
      }
      return [...prev, targetId]
    })
  }

  const handleToggleAllTargets = () => {
    if (selectedTargets.length === configuredTargets.length) {
      draftRequestIdsRef.current.clear()
      setSelectedTargets([])
    } else {
      setSelectedTargets([...configuredTargets])
    }
  }

  const handleNewDispatch = async () => {
    if (
      selectedTargets.length === 0 ||
      dispatching ||
      dispatchInFlightRef.current
    ) {
      return
    }
    const targetMessageId = displayMessage.id
    const targetsToSend = selectedTargets.filter((t) =>
      configuredTargets.includes(t),
    )
    if (targetsToSend.length === 0) {
      return
    }

    dispatchInFlightRef.current = true
    const intents: DeliveryIntent[] = targetsToSend.map((targetId) => {
      const existing = draftRequestIdsRef.current.get(targetId)
      let requestId: string
      if (
        existing !== undefined &&
        existing.messageId === targetMessageId &&
        isDraftStillActive(existing.requestId)
      ) {
        requestId = existing.requestId
      } else {
        requestId = createUuid()
        draftRequestIdsRef.current.set(targetId, {
          messageId: targetMessageId,
          requestId,
        })
      }
      return {
        message_id: targetMessageId,
        target_id: targetId,
        request_id: requestId,
      }
    })

    setDispatching(true)
    setFeedback(null)
    try {
      const results = await Promise.all(
        intents.map(async (intent) => ({
          intent,
          outcome: await executeDeliverySend(intent, {
            skipRefresh: true,
            skipFeedback: true,
          }),
        })),
      )

      let succeeded = 0
      let uncertain = 0
      let alreadyResolved = 0
      let failed = 0
      let lastError: string | undefined
      let singleDeliveryId: string | undefined
      let singleDeduplicated = false
      const uncertainRequestIds: string[] = []

      for (const { intent, outcome } of results) {
        if (outcome.duplicateInFlight) {
          continue
        }
        if (outcome.ok) {
          succeeded += 1
          singleDeliveryId = outcome.delivery?.id
          singleDeduplicated = outcome.deduplicated === true
        } else if (outcome.uncertain) {
          uncertain += 1
          uncertainRequestIds.push(intent.request_id)
        } else if (outcome.alreadyResolved) {
          alreadyResolved += 1
        } else {
          failed += 1
          lastError = outcome.errorText
        }
      }

      if (activeMessageIdRef.current === targetMessageId) {
        if (succeeded > 0 || alreadyResolved > 0) {
          await onRefreshMessage(targetMessageId)
        }
        if (results.length === 1) {
          if (succeeded === 1) {
            setFeedback({
              kind: "ok",
              text: formatDispatchSuccessText(
                singleDeliveryId ?? "",
                singleDeduplicated,
              ),
            })
          } else if (uncertain === 1) {
            setFeedback({
              kind: "warn",
              text: UNCERTAIN_DISPATCH_TEXT,
              relatedRequestIds: uncertainRequestIds,
            })
          } else if (alreadyResolved === 1) {
            setFeedback({
              kind: "ok",
              text: "该请求已核对或已清除，无需重复发送",
            })
          } else if (failed === 1) {
            setFeedback({ kind: "danger", text: lastError ?? "分发失败" })
          }
        } else if (uncertain === 0 && failed === 0) {
          setFeedback({
            kind: "ok",
            text:
              alreadyResolved === 0
                ? `已向 ${succeeded} 个目标创建交付`
                : `已向 ${succeeded + alreadyResolved} 个目标完成处理`,
          })
        } else {
          const parts: string[] = []
          if (succeeded > 0) parts.push(`成功 ${succeeded} 个`)
          if (alreadyResolved > 0) parts.push(`已核对 ${alreadyResolved} 个`)
          if (uncertain > 0) parts.push(`待核对 ${uncertain} 个`)
          if (failed > 0) parts.push(`失败 ${failed} 个`)
          setFeedback({
            kind: uncertain > 0 ? "warn" : "danger",
            text: `批量分发结果：${parts.join("，")}`,
            ...(uncertainRequestIds.length > 0
              ? { relatedRequestIds: uncertainRequestIds }
              : {}),
          })
        }
      }
    } finally {
      dispatchInFlightRef.current = false
      setDispatching(false)
    }
  }

  const handleRetryPending = async (record: PendingDispatchRecord) => {
    if (inFlightRequestIds.has(record.request_id)) {
      return
    }
    await executeDeliverySend(
      {
        message_id: record.message_id,
        target_id: record.target_id,
        request_id: record.request_id,
      },
      { createdAt: record.created_at },
    )
  }

  const handleReconcilePending = async (record: PendingDispatchRecord) => {
    if (reconcilingRef.current) {
      return
    }
    reconcilingRef.current = true
    setReconcilingMessageIds(new Set([record.message_id]))
    setFeedback(null)
    try {
      const result = await onReconcilePendingMessage(record.message_id)
      if (activeMessageIdRef.current === record.message_id) {
        const matchedIds = new Set(
          result.matchedDeliveries.map((d) => d.request_id),
        )
        const remainingIds = pendingDispatches
          .map((p) => p.request_id)
          .filter((id) => !matchedIds.has(id))
        setFeedback(formatReconcileFeedback(result, remainingIds))
      }
    } finally {
      reconcilingRef.current = false
      setReconcilingMessageIds(new Set())
    }
  }

  const handleDiscardPending = (requestId: string) => {
    if (inFlightRequestIds.has(requestId)) {
      return
    }
    removePendingDispatch(getBrowserStorage(), requestId)
    clearDraftByRequestId(requestId)
    const remainingIds = new Set(
      pendingDispatches
        .map((p) => p.request_id)
        .filter((id) => id !== requestId),
    )
    setFeedback((prev) =>
      isFeedbackStale(prev, remainingIds, inFlightRequestIds) ? null : prev,
    )
    onPendingChanged()
  }

  const handleResendFailed = async (delivery: Delivery) => {
    if (
      failedResendInFlightRef.current.has(delivery.id) ||
      dispatchInFlightRef.current
    ) {
      return
    }
    failedResendInFlightRef.current.add(delivery.id)
    setResendingDeliveryIds(new Set(failedResendInFlightRef.current))
    setFeedback(null)

    const existing = failedResendDraftIdsRef.current.get(delivery.id)
    let requestId: string
    if (
      existing !== undefined &&
      existing.messageId === delivery.message_id &&
      isDraftStillActive(existing.requestId)
    ) {
      requestId = existing.requestId
    } else {
      requestId = createUuid()
      failedResendDraftIdsRef.current.set(delivery.id, {
        messageId: delivery.message_id,
        requestId,
      })
    }

    try {
      await executeDeliverySend({
        message_id: delivery.message_id,
        target_id: delivery.target_id,
        request_id: requestId,
      })
    } finally {
      failedResendInFlightRef.current.delete(delivery.id)
      setResendingDeliveryIds(new Set(failedResendInFlightRef.current))
    }
  }

  const handleOpenUnknownConfirm = (delivery: Delivery) => {
    setUnknownConfirm({
      delivery,
      requestId: createUuid(),
      submitting: false,
      uncertain: false,
      error: null,
    })
  }

  const handleConfirmUnknownResend = async () => {
    if (unknownConfirm === null || unknownConfirmInFlightRef.current) {
      return
    }
    unknownConfirmInFlightRef.current = true
    const { delivery, requestId } = unknownConfirm
    setUnknownConfirm((prev) =>
      prev !== null ? { ...prev, submitting: true, error: null } : null,
    )
    try {
      const result = await executeDeliverySend({
        message_id: delivery.message_id,
        target_id: delivery.target_id,
        request_id: requestId,
      })
      if (result.ok || result.alreadyResolved) {
        setUnknownConfirm(null)
      } else {
        setUnknownConfirm((prev) =>
          prev !== null
            ? {
                ...prev,
                submitting: false,
                uncertain: result.uncertain === true,
                error: result.errorText ?? "发送失败",
              }
            : null,
        )
      }
    } finally {
      unknownConfirmInFlightRef.current = false
    }
  }

  return (
    <section
      class={`detail-pane${mobileHidden ? " mobile-hidden" : ""}`}
      aria-label="消息详情"
    >
      <header class="detail-topbar">
        <div class="detail-actions">
          {onBackMobile !== undefined && (
            <button
              type="button"
              class="btn btn-sm btn-ghost mobile-only-btn"
              onClick={onBackMobile}
            >
              返回列表
            </button>
          )}
          <button
            type="button"
            class="btn btn-sm"
            disabled={togglingRead}
            onClick={() => {
              void handleToggleRead()
            }}
          >
            {displayMessage.read_status === "read" ? "标为未读" : "标为已读"}
          </button>
          {baseline.triage_status !== "untriaged" && (
            <button
              type="button"
              class="btn btn-sm btn-ghost-accent"
              disabled={savingTriage}
              onClick={() => {
                void submitTriage("untriaged", "return_untriaged")
              }}
            >
              退回待分拣
            </button>
          )}
        </div>

        <div class="detail-actions">
          {safeExternalUrl !== null && (
            <a
              class="btn btn-sm btn-ghost-accent"
              href={safeExternalUrl}
              target="_blank"
              rel="noopener noreferrer"
            >
              打开原文
            </a>
          )}
        </div>
      </header>

      <div class="detail-content">
        {detailError !== null && (
          <div class="notice notice-danger" role="alert">
            <span>刷新消息详情失败：{detailError}（已保留当前展示与草稿）</span>
            <button
              type="button"
              class="btn btn-sm"
              disabled={loading}
              onClick={() => {
                void onRefreshMessage(displayMessage.id)
              }}
            >
              {loading ? "重试中..." : "重试"}
            </button>
          </div>
        )}

        {externalLatest !== null && (
          <div class="notice notice-sky" role="status">
            <span>此消息已有外部更新，你的本地草稿已保留。</span>
            <div class="detail-actions">
              <button
                type="button"
                class="btn btn-sm btn-primary"
                disabled={savingTriage}
                onClick={() => {
                  applyServerMessage(externalLatest.message)
                }}
              >
                载入最新
              </button>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                onClick={() => {
                  setExternalLatestRecord(null)
                }}
              >
                忽略
              </button>
            </div>
          </div>
        )}

        {feedback !== null && (
          <div
            class={`notice ${
              feedback.kind === "ok"
                ? "notice-ok"
                : feedback.kind === "warn"
                  ? "notice-warn"
                  : "notice-danger"
            }`}
            role="status"
          >
            <span>{feedback.text}</span>
          </div>
        )}

        <article>
          <h1 class="article-title">{displayMessage.title}</h1>
          <div class="article-meta">
            <span class="mono">{displayMessage.source_id}</span>
            <span>{displayMessage.kind}</span>
            <span class="num">
              {formatTimestamp(displayMessage.received_at)}
            </span>
            <span class="mono">{displayMessage.content_type}</span>
            {displayMessage.triaged_by === "agent" && (
              <span class="chip chip-agent">Agent 分拣</span>
            )}
            {displayMessage.triaged_by === "human" && (
              <span class="chip chip-human">人工分拣</span>
            )}
          </div>
        </article>

        <pre class="article-prose">{displayMessage.content}</pre>

        <div class="section-block">
          <div class="section-head">
            <h2 class="section-title">分拣</h2>
            <div class="segmented" role="radiogroup" aria-label="分拣状态">
              {TRIAGE_OPTIONS.map((status) => (
                <button
                  key={status}
                  type="button"
                  role="radio"
                  aria-checked={draft.triageStatus === status}
                  class={`seg-btn${draft.triageStatus === status ? " active" : ""}`}
                  onClick={() => {
                    updateDraft((current) =>
                      updateDraftTriageStatus(current, status),
                    )
                  }}
                >
                  {triageStatusLabel(status)}
                </button>
              ))}
            </div>
          </div>

          <div class="triage-inputs">
            <div>
              <label class="field-label" for="triage-summary">
                摘要
              </label>
              <textarea
                id="triage-summary"
                class="textarea"
                rows={3}
                placeholder="补充要点或忽略原因"
                value={draft.summary}
                onInput={(event) => {
                  const nextSummary = (
                    event.currentTarget as HTMLTextAreaElement
                  ).value
                  updateDraft((current) =>
                    updateDraftSummary(current, nextSummary),
                  )
                }}
              />
            </div>

            <div class="label-editor">
              <label class="field-label" for="triage-labels">
                标签（支持逗号或换行添加多个）
              </label>
              <div class="label-input-row">
                <textarea
                  id="triage-labels"
                  class="input label-input"
                  rows={1}
                  placeholder="例如 release, priority"
                  value={draft.labelDraftInput}
                  onInput={(event) => {
                    const nextInput = (
                      event.currentTarget as HTMLTextAreaElement
                    ).value
                    updateDraft((current) =>
                      updateDraftLabelInput(current, nextInput),
                    )
                  }}
                  onKeyDown={(event) => {
                    if (
                      event.key === "Enter" &&
                      !event.isComposing &&
                      !event.shiftKey
                    ) {
                      event.preventDefault()
                      updateDraft(commitDraftLabelInput)
                    }
                  }}
                />
                <button
                  type="button"
                  class="btn btn-label-add"
                  disabled={
                    parseLabelsInput(draft.labelDraftInput).length === 0
                  }
                  onClick={() => {
                    updateDraft(commitDraftLabelInput)
                  }}
                >
                  添加
                </button>
              </div>
              {draft.labels.length > 0 && (
                <div class="label-chip-list" role="list" aria-label="当前标签">
                  {draft.labels.map((label) => (
                    <span
                      key={label}
                      class="chip chip-editable"
                      role="listitem"
                    >
                      <span class="label-chip-text">{label}</span>
                      <button
                        type="button"
                        class="chip-remove"
                        aria-label={`移除标签 ${label}`}
                        onClick={() => {
                          updateDraft((current) =>
                            removeDraftLabel(current, label),
                          )
                        }}
                      >
                        ×
                      </button>
                    </span>
                  ))}
                </div>
              )}
            </div>
          </div>

          <div class="detail-actions">
            <button
              type="button"
              class="btn btn-sm btn-primary"
              disabled={savingTriage}
              onClick={() => {
                void submitTriage(draftRef.current.triageStatus, "save")
              }}
            >
              {savingTriage ? "保存中..." : "保存分拣"}
            </button>
            {isDirty && <span class="meta-text">有未保存更改</span>}
          </div>
        </div>

        <div class="section-block">
          <div class="section-head">
            <h2 class="section-title">分发到下游与交付记录</h2>
            {gatewayConnected && configuredTargets.length > 1 && (
              <button
                type="button"
                class="btn btn-sm btn-ghost-accent"
                disabled={dispatching}
                onClick={handleToggleAllTargets}
              >
                {selectedTargets.length === configuredTargets.length
                  ? "取消全选"
                  : "全选目标"}
              </button>
            )}
          </div>

          <div class="dispatch-bar">
            {!gatewayConnected || configuredTargets.length === 0 ? (
              <span class="meta-text">
                {gatewayConnected
                  ? "当前无已配置下游目标"
                  : "网关离线，暂不可分发"}
              </span>
            ) : (
              <div
                class="target-picker"
                role="group"
                aria-label="选择分发下游目标"
              >
                {configuredTargets.map((target) => {
                  const checked = selectedTargets.includes(target)
                  const disabled = !gatewayConnected || dispatching
                  return (
                    <label
                      key={target}
                      class={`target-toggle${checked ? " checked" : ""}${disabled ? " disabled" : ""}`}
                    >
                      <input
                        type="checkbox"
                        checked={checked}
                        disabled={disabled}
                        onChange={() => {
                          toggleTargetSelection(target)
                        }}
                      />
                      <span>{target}</span>
                    </label>
                  )
                })}
              </div>
            )}

            <div class="dispatch-actions">
              <button
                type="button"
                class="btn btn-sm btn-primary"
                disabled={
                  !gatewayConnected ||
                  configuredTargets.length === 0 ||
                  selectedTargets.length === 0 ||
                  dispatching
                }
                onClick={() => {
                  void handleNewDispatch()
                }}
              >
                {dispatching
                  ? "分发中..."
                  : selectedTargets.length > 0
                    ? `分发到已选（${selectedTargets.length}）`
                    : "选择目标后分发"}
              </button>
            </div>
          </div>

          <RecoveredDeliveriesNotice
            deliveries={recoveredDeliveries}
            onInspectDelivery={onInspectDelivery}
            onDismiss={onDismissRecoveredDelivery}
          />

          <PendingDispatchesList
            records={pendingDispatches}
            gatewayConnected={gatewayConnected}
            inFlightRequestIds={inFlightRequestIds}
            reconcilingMessageIds={reconcilingMessageIds}
            onReconcile={(record) => {
              void handleReconcilePending(record)
            }}
            onRetry={(record) => {
              void handleRetryPending(record)
            }}
            onDiscard={handleDiscardPending}
          />

          {deliveries.length === 0 ? (
            <div class="meta-text">暂无交付记录</div>
          ) : (
            <div class="flat-ledger">
              {deliveries.map((delivery) => {
                const targetConfigured = configuredTargets.includes(
                  delivery.target_id,
                )
                return (
                  <div key={delivery.id} class="flat-ledger-row">
                    <div class="flat-ledger-info">
                      <span class={deliveryStatusChipClass(delivery.status)}>
                        {deliveryStatusLabel(delivery.status)}
                      </span>
                      <span class="mono">{delivery.target_id}</span>
                      <span class="meta-text num">
                        {delivery.attempt_count}/{delivery.max_attempts} 次
                      </span>
                      <span class="meta-text num">
                        {formatTimestamp(delivery.updated_at)}
                      </span>
                    </div>
                    <div class="detail-actions">
                      {delivery.status === "unknown" && (
                        <button
                          type="button"
                          class="btn btn-sm btn-warn"
                          disabled={!gatewayConnected || !targetConfigured}
                          onClick={() => {
                            handleOpenUnknownConfirm(delivery)
                          }}
                        >
                          新建发送
                        </button>
                      )}
                      {delivery.status === "failed" && (
                        <button
                          type="button"
                          class="btn btn-sm"
                          disabled={
                            !gatewayConnected ||
                            !targetConfigured ||
                            dispatching ||
                            resendingDeliveryIds.has(delivery.id)
                          }
                          onClick={() => {
                            void handleResendFailed(delivery)
                          }}
                        >
                          {resendingDeliveryIds.has(delivery.id)
                            ? "发送中..."
                            : "新建发送"}
                        </button>
                      )}
                      <button
                        type="button"
                        class="btn btn-sm btn-ghost-accent"
                        onClick={() => {
                          onInspectDelivery(delivery.id)
                        }}
                      >
                        详情
                      </button>
                    </div>
                  </div>
                )
              })}
            </div>
          )}
        </div>
      </div>

      {conflictState !== null && (
        <TriageConflictModal
          currentMessage={conflictState.currentMessage}
          action={conflictState.snapshot.action}
          submitting={savingTriage}
          revision={conflictState.revision}
          onAdoptLatest={() => {
            applyServerMessage(
              conflictState.currentMessage,
              conflictState.snapshot,
            )
          }}
          onForceOverwrite={() => {
            void submitTriagePayload(
              conflictState.messageId,
              conflictState.retryPayload,
              conflictState.snapshot,
              {
                expectedBaseline: conflictState.currentMessage,
                overwrittenMessage: conflictState.currentMessage,
              },
            )
          }}
          onCancel={() => {
            setConflictStateRecord(null)
          }}
        />
      )}

      {unknownConfirm !== null && (
        <UnknownConfirmModal
          delivery={unknownConfirm.delivery}
          requestId={unknownConfirm.requestId}
          submitting={unknownConfirm.submitting}
          errorMessage={unknownConfirm.error}
          errorKind={unknownConfirm.uncertain ? "warn" : "danger"}
          pendingCountForTarget={
            pendingDispatches.filter(
              (p) =>
                p.message_id === unknownConfirm.delivery.message_id &&
                p.target_id === unknownConfirm.delivery.target_id &&
                p.request_id !== unknownConfirm.requestId,
            ).length
          }
          onCancel={() => {
            setUnknownConfirm(null)
          }}
          onConfirm={() => {
            void handleConfirmUnknownResend()
          }}
        />
      )}
    </section>
  )
}
