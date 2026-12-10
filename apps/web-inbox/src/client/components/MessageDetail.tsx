import { useEffect, useRef, useState } from "preact/hooks"
import type {
  Delivery,
  Message,
  MessageTriageRequest,
  TriageStatus,
} from "../../shared/types.js"
import {
  ApiClientError,
  createDelivery,
  setMessageRead,
  triageMessage,
} from "../api.js"
import {
  deliveryStatusChipClass,
  deliveryStatusLabel,
  formatTimestamp,
  hasTriageBaselineChanged,
  hasUnsavedTriageDraft,
  labelsEqual,
  parseLabelsInput,
  parseSafeExternalUrl,
  triageStatusLabel,
} from "../format.js"
import {
  createUuid,
  PendingDispatchPersistenceError,
  type PendingDispatchRecord,
  removePendingDispatch,
  tryUpdatePendingDispatch,
  upsertPendingDispatch,
} from "../pending-dispatches.js"
import { TriageConflictModal } from "./TriageConflictModal.js"
import { UnknownConfirmModal } from "./UnknownConfirmModal.js"

const TRIAGE_OPTIONS: readonly TriageStatus[] = [
  "untriaged",
  "triaged",
  "archived",
  "dismissed",
] as const

type TriageBasePayload = Omit<MessageTriageRequest, "expected" | "force">

export interface DeliveryIntent {
  message_id: string
  target_id: string
  request_id: string
}

export interface MessageDetailProps {
  expectedMessageId: string | null
  message: Message | null
  deliveries: readonly Delivery[]
  pendingDispatches: readonly PendingDispatchRecord[]
  configuredTargets: readonly string[]
  gatewayConnected: boolean
  loading: boolean
  mobileHidden?: boolean
  onRefreshMessage: (messageId: string) => Promise<void>
  onMessageUpdated: (updated: Message) => void
  onPendingChanged: () => void
  onInspectDelivery: (deliveryId: string) => void
  onBackMobile?: () => void
}

export function MessageDetail({
  expectedMessageId,
  message,
  deliveries,
  pendingDispatches,
  configuredTargets,
  gatewayConnected,
  loading,
  mobileHidden = false,
  onRefreshMessage,
  onMessageUpdated,
  onPendingChanged,
  onInspectDelivery,
  onBackMobile,
}: MessageDetailProps) {
  const [baseline, setBaseline] = useState<Message | null>(message)
  const [triageStatus, setTriageStatus] = useState<TriageStatus>(
    message?.triage_status ?? "untriaged",
  )
  const [summary, setSummary] = useState<string>(message?.summary ?? "")
  const [labelsInput, setLabelsInput] = useState<string>(
    message?.labels.join(", ") ?? "",
  )
  const [externalLatest, setExternalLatest] = useState<Message | null>(null)
  const [conflictState, setConflictState] = useState<{
    messageId: string
    currentMessage: Message
    retryPayload: TriageBasePayload
  } | null>(null)
  const [savingTriage, setSavingTriage] = useState(false)
  const [togglingRead, setTogglingRead] = useState(false)
  const [feedback, setFeedback] = useState<{
    kind: "ok" | "warn" | "danger"
    text: string
  } | null>(null)

  const [selectedTargets, setSelectedTargets] = useState<string[]>([])
  const [dispatching, setDispatching] = useState(false)
  const [retryingRequestId, setRetryingRequestId] = useState<string | null>(
    null,
  )
  const [unknownConfirm, setUnknownConfirm] = useState<{
    delivery: Delivery
    requestId: string
    submitting: boolean
    error: string | null
  } | null>(null)

  // Stable draft UUIDs per target for the current message's multi-target form before submission.
  const draftRequestIdsRef = useRef<
    Map<string, { messageId: string; requestId: string }>
  >(new Map())

  const prevMessageIdRef = useRef<string | null>(null)
  const activeMessageIdRef = useRef<string | null>(expectedMessageId)
  activeMessageIdRef.current = expectedMessageId

  useEffect(() => {
    if (message === null) {
      prevMessageIdRef.current = null
      setBaseline(null)
      setExternalLatest(null)
      setConflictState(null)
      setUnknownConfirm(null)
      setFeedback(null)
      draftRequestIdsRef.current.clear()
      return
    }

    const isDifferentMessage = prevMessageIdRef.current !== message.id
    if (isDifferentMessage) {
      prevMessageIdRef.current = message.id
      setBaseline(message)
      setTriageStatus(message.triage_status)
      setSummary(message.summary ?? "")
      setLabelsInput(message.labels.join(", "))
      setExternalLatest(null)
      setConflictState(null)
      setUnknownConfirm(null)
      setFeedback(null)
      draftRequestIdsRef.current.clear()
      return
    }

    if (baseline === null) {
      setBaseline(message)
      setTriageStatus(message.triage_status)
      setSummary(message.summary ?? "")
      setLabelsInput(message.labels.join(", "))
      return
    }

    const dirty = hasUnsavedTriageDraft(baseline, {
      triageStatus,
      summary,
      labelsInput,
    })

    if (!dirty) {
      setBaseline(message)
      setTriageStatus(message.triage_status)
      setSummary(message.summary ?? "")
      setLabelsInput(message.labels.join(", "))
      setExternalLatest(null)
    } else if (hasTriageBaselineChanged(baseline, message)) {
      setExternalLatest(message)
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

  const isDetailSynced =
    message !== null &&
    baseline !== null &&
    expectedMessageId !== null &&
    message.id === expectedMessageId &&
    baseline.id === expectedMessageId

  if (!isDetailSynced) {
    return (
      <section
        class={`detail-pane${mobileHidden ? " mobile-hidden" : ""}`}
        aria-label="消息详情"
      >
        <div class="empty-state">
          <span>
            {loading || expectedMessageId !== null
              ? "正在加载消息..."
              : "从左侧选择一条消息"}
          </span>
        </div>
      </section>
    )
  }

  const displayMessage = message
  const safeExternalUrl = parseSafeExternalUrl(displayMessage.original_url)
  const isDirty = hasUnsavedTriageDraft(baseline, {
    triageStatus,
    summary,
    labelsInput,
  })

  const applyServerMessage = (updated: Message) => {
    if (activeMessageIdRef.current === updated.id) {
      setBaseline(updated)
      setTriageStatus(updated.triage_status)
      setSummary(updated.summary ?? "")
      setLabelsInput(updated.labels.join(", "))
      setExternalLatest(null)
      setConflictState(null)
    }
    onMessageUpdated(updated)
  }

  const handleToggleRead = async () => {
    const targetId = displayMessage.id
    const nextRead = displayMessage.read_status !== "read"
    setTogglingRead(true)
    setFeedback(null)
    try {
      const res = await setMessageRead(targetId, nextRead)
      if (activeMessageIdRef.current === targetId) {
        // Update read_status on baseline without disturbing any unsaved triage draft.
        setBaseline((prev) =>
          prev !== null && prev.id === res.message.id
            ? {
                ...prev,
                read_status: res.message.read_status,
                ...(res.message.read_at !== undefined
                  ? { read_at: res.message.read_at }
                  : {}),
              }
            : prev,
        )
      }
      onMessageUpdated(res.message)
    } catch (error) {
      if (activeMessageIdRef.current === targetId) {
        setFeedback({
          kind: "danger",
          text: error instanceof Error ? error.message : "更新已读状态失败",
        })
      }
    } finally {
      setTogglingRead(false)
    }
  }

  const submitTriagePayload = async (
    targetMessageId: string,
    basePayload: TriageBasePayload,
    force: boolean,
  ) => {
    setSavingTriage(true)
    setFeedback(null)
    try {
      const payload: MessageTriageRequest = {
        ...basePayload,
        ...(force
          ? { force: true }
          : {
              expected: {
                triaged_at: baseline.triaged_at ?? null,
                triaged_by: baseline.triaged_by ?? null,
              },
            }),
      }

      const res = await triageMessage(targetMessageId, payload)
      applyServerMessage(res.message)
      if (activeMessageIdRef.current === targetMessageId) {
        setFeedback({ kind: "ok", text: "分拣已保存" })
      }
    } catch (error) {
      if (activeMessageIdRef.current !== targetMessageId) {
        return
      }
      if (
        error instanceof ApiClientError &&
        error.status === 409 &&
        error.code === "triage_stale" &&
        error.currentMessage !== undefined
      ) {
        setConflictState({
          messageId: targetMessageId,
          currentMessage: error.currentMessage,
          retryPayload: basePayload,
        })
      } else {
        setFeedback({
          kind: "danger",
          text: error instanceof Error ? error.message : "保存分拣失败",
        })
      }
    } finally {
      setSavingTriage(false)
    }
  }

  const submitTriage = async (
    targetStatus: TriageStatus,
    includeDraftFields: boolean,
  ) => {
    const basePayload: TriageBasePayload = {
      triage_status: targetStatus,
    }
    if (includeDraftFields) {
      const baselineSummary = baseline.summary ?? ""
      if (summary !== baselineSummary) {
        basePayload.summary = summary.trim().length === 0 ? null : summary
      }
      const parsedLabels = parseLabelsInput(labelsInput)
      if (!labelsEqual(parsedLabels, baseline.labels)) {
        basePayload.labels = parsedLabels
      }
    }
    await submitTriagePayload(displayMessage.id, basePayload, false)
  }

  const executeDeliverySend = async (
    intent: DeliveryIntent,
    options?: { skipRefresh?: boolean; skipFeedback?: boolean },
  ): Promise<{
    ok: boolean
    uncertain?: boolean
    deliveryId?: string
    deduplicated?: boolean
    errorText?: string
  }> => {
    const storage =
      typeof window !== "undefined" ? window.localStorage : undefined
    const record: PendingDispatchRecord = {
      request_id: intent.request_id,
      message_id: intent.message_id,
      target_id: intent.target_id,
      created_at: new Date().toISOString(),
      state: "in_flight",
    }

    try {
      upsertPendingDispatch(storage, record)
      onPendingChanged()
    } catch (error) {
      const msg =
        error instanceof PendingDispatchPersistenceError
          ? `${error.message}，已中止发送以免响应丢失后无法核对`
          : "无法保存本地恢复记录，已中止发送"
      if (
        !options?.skipFeedback &&
        activeMessageIdRef.current === intent.message_id
      ) {
        setFeedback({ kind: "danger", text: msg })
      }
      return { ok: false, errorText: msg }
    }

    try {
      const res = await createDelivery(intent)
      removePendingDispatch(storage, intent.request_id)
      onPendingChanged()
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
          text: res.deduplicated
            ? `已复用原交付（${res.delivery.id}）`
            : `已创建交付（${res.delivery.id}）`,
        })
      }
      return {
        ok: true,
        deliveryId: res.delivery.id,
        deduplicated: res.deduplicated,
      }
    } catch (error) {
      if (error instanceof ApiClientError && error.isUncertainOutcome) {
        tryUpdatePendingDispatch(storage, {
          ...record,
          state: "uncertain",
          last_error: error.message,
        })
        onPendingChanged()
        const msg = "提交结果待核对，已保留请求 ID；请核对状态或复用原 ID 重试"
        if (
          !options?.skipFeedback &&
          activeMessageIdRef.current === intent.message_id
        ) {
          setFeedback({ kind: "warn", text: msg })
        }
        return { ok: false, uncertain: true, errorText: msg }
      }
      removePendingDispatch(storage, intent.request_id)
      onPendingChanged()
      const msg = error instanceof Error ? error.message : "外发失败"
      if (
        !options?.skipFeedback &&
        activeMessageIdRef.current === intent.message_id
      ) {
        setFeedback({ kind: "danger", text: msg })
      }
      return { ok: false, errorText: msg }
    }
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
    if (selectedTargets.length === 0 || dispatching) {
      return
    }
    const targetMessageId = displayMessage.id
    const targetsToSend = selectedTargets.filter((t) =>
      configuredTargets.includes(t),
    )
    if (targetsToSend.length === 0) {
      return
    }

    const intents: DeliveryIntent[] = targetsToSend.map((targetId) => {
      const existing = draftRequestIdsRef.current.get(targetId)
      let requestId: string
      if (existing !== undefined && existing.messageId === targetMessageId) {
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
      let failed = 0
      let lastError: string | undefined
      let singleDeliveryId: string | undefined
      let singleDeduplicated = false

      for (const { intent, outcome } of results) {
        if (outcome.ok) {
          succeeded += 1
          singleDeliveryId = outcome.deliveryId
          singleDeduplicated = outcome.deduplicated === true
          draftRequestIdsRef.current.delete(intent.target_id)
        } else if (outcome.uncertain) {
          uncertain += 1
        } else {
          failed += 1
          lastError = outcome.errorText
          draftRequestIdsRef.current.delete(intent.target_id)
        }
      }

      if (activeMessageIdRef.current === targetMessageId) {
        if (succeeded > 0) {
          await onRefreshMessage(targetMessageId)
        }
        if (results.length === 1) {
          if (succeeded === 1) {
            setFeedback({
              kind: "ok",
              text: singleDeduplicated
                ? `已复用原交付（${singleDeliveryId ?? ""}）`
                : `已创建交付（${singleDeliveryId ?? ""}）`,
            })
          } else if (uncertain === 1) {
            setFeedback({
              kind: "warn",
              text: "提交结果待核对，已保留请求 ID；请核对状态或复用原 ID 重试",
            })
          } else {
            setFeedback({ kind: "danger", text: lastError ?? "分发失败" })
          }
        } else if (uncertain === 0 && failed === 0) {
          setFeedback({
            kind: "ok",
            text: `已向 ${succeeded} 个目标创建交付`,
          })
        } else {
          const parts: string[] = []
          if (succeeded > 0) parts.push(`成功 ${succeeded} 个`)
          if (uncertain > 0) parts.push(`待核对 ${uncertain} 个`)
          if (failed > 0) parts.push(`失败 ${failed} 个`)
          setFeedback({
            kind: uncertain > 0 ? "warn" : "danger",
            text: `批量分发结果：${parts.join("，")}`,
          })
        }
      }
    } finally {
      setDispatching(false)
    }
  }

  const handleRetryPending = async (record: PendingDispatchRecord) => {
    setRetryingRequestId(record.request_id)
    setFeedback(null)
    try {
      await executeDeliverySend({
        message_id: record.message_id,
        target_id: record.target_id,
        request_id: record.request_id,
      })
    } finally {
      setRetryingRequestId(null)
    }
  }

  const handleReconcilePending = async () => {
    setFeedback(null)
    await onRefreshMessage(displayMessage.id)
  }

  const handleDiscardPending = (requestId: string) => {
    const storage =
      typeof window !== "undefined" ? window.localStorage : undefined
    removePendingDispatch(storage, requestId)
    onPendingChanged()
  }

  const handleResendFailed = async (delivery: Delivery) => {
    setDispatching(true)
    setFeedback(null)
    try {
      await executeDeliverySend({
        message_id: delivery.message_id,
        target_id: delivery.target_id,
        request_id: createUuid(),
      })
    } finally {
      setDispatching(false)
    }
  }

  const handleOpenUnknownConfirm = (delivery: Delivery) => {
    setUnknownConfirm({
      delivery,
      requestId: createUuid(),
      submitting: false,
      error: null,
    })
  }

  const handleConfirmUnknownResend = async () => {
    if (unknownConfirm === null) {
      return
    }
    const { delivery, requestId } = unknownConfirm
    setUnknownConfirm((prev) =>
      prev !== null ? { ...prev, submitting: true, error: null } : null,
    )
    const result = await executeDeliverySend({
      message_id: delivery.message_id,
      target_id: delivery.target_id,
      request_id: requestId,
    })
    if (result.ok) {
      setUnknownConfirm(null)
    } else {
      setUnknownConfirm((prev) =>
        prev !== null
          ? {
              ...prev,
              submitting: false,
              error: result.errorText ?? "发送失败",
            }
          : null,
      )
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
                void submitTriage("untriaged", false)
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
        {externalLatest !== null && (
          <div class="notice notice-sky" role="status">
            <span>此消息已有外部更新，你的本地草稿已保留。</span>
            <div class="detail-actions">
              <button
                type="button"
                class="btn btn-sm btn-primary"
                onClick={() => {
                  applyServerMessage(externalLatest)
                }}
              >
                载入最新
              </button>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                onClick={() => {
                  setExternalLatest(null)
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
                  aria-checked={triageStatus === status}
                  class={`seg-btn${triageStatus === status ? " active" : ""}`}
                  onClick={() => {
                    setTriageStatus(status)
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
                value={summary}
                onInput={(event) => {
                  setSummary((event.currentTarget as HTMLTextAreaElement).value)
                }}
              />
            </div>

            <div>
              <label class="field-label" for="triage-labels">
                标签（逗号分隔）
              </label>
              <input
                id="triage-labels"
                class="input"
                type="text"
                placeholder="例如 release, priority"
                value={labelsInput}
                onInput={(event) => {
                  setLabelsInput(
                    (event.currentTarget as HTMLInputElement).value,
                  )
                }}
              />
            </div>
          </div>

          <div class="detail-actions">
            <button
              type="button"
              class="btn btn-sm btn-primary"
              disabled={savingTriage}
              onClick={() => {
                void submitTriage(triageStatus, true)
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

          {pendingDispatches.length > 0 && (
            <div class="flat-ledger" aria-label="待核对的外发请求">
              {pendingDispatches.map((pending) => (
                <div key={pending.request_id} class="flat-ledger-row">
                  <div class="flat-ledger-info">
                    <span class="chip chip-warn">结果待核对</span>
                    <span class="mono">{pending.target_id}</span>
                    <span class="meta-text mono">{pending.request_id}</span>
                  </div>
                  <div class="detail-actions">
                    <button
                      type="button"
                      class="btn btn-sm"
                      onClick={() => {
                        void handleReconcilePending()
                      }}
                    >
                      核对状态
                    </button>
                    <button
                      type="button"
                      class="btn btn-sm btn-warn"
                      disabled={
                        !gatewayConnected ||
                        retryingRequestId === pending.request_id
                      }
                      onClick={() => {
                        void handleRetryPending(pending)
                      }}
                    >
                      {retryingRequestId === pending.request_id
                        ? "重试中..."
                        : "复用原 ID 重试"}
                    </button>
                    <button
                      type="button"
                      class="btn btn-sm btn-ghost"
                      onClick={() => {
                        handleDiscardPending(pending.request_id)
                      }}
                    >
                      清除记录
                    </button>
                  </div>
                </div>
              ))}
            </div>
          )}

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
                            dispatching
                          }
                          onClick={() => {
                            void handleResendFailed(delivery)
                          }}
                        >
                          新建发送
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
          submitting={savingTriage}
          onAdoptLatest={() => {
            applyServerMessage(conflictState.currentMessage)
          }}
          onForceOverwrite={() => {
            void submitTriagePayload(
              conflictState.messageId,
              conflictState.retryPayload,
              true,
            )
          }}
          onCancel={() => {
            setConflictState(null)
          }}
        />
      )}

      {unknownConfirm !== null && (
        <UnknownConfirmModal
          delivery={unknownConfirm.delivery}
          requestId={unknownConfirm.requestId}
          submitting={unknownConfirm.submitting}
          errorMessage={unknownConfirm.error}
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
