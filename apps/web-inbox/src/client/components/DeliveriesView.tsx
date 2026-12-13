import { useEffect, useRef, useState } from "preact/hooks"
import type { Delivery, DeliveryStatus } from "../../shared/types.js"
import {
  type DispatchFeedback,
  type ExecuteTrackedDeliveryIntent,
  formatDispatchSuccessText,
  formatReconcileAllFeedback,
  formatReconcileFeedback,
  getBrowserStorage,
  isFeedbackStale,
  type ReconcileAllResult,
  type ReconcileMessageResult,
  type RecoveredDeliveryRef,
  UNCERTAIN_DISPATCH_TEXT,
} from "../dispatch.js"
import {
  deliveryStatusChipClass,
  deliveryStatusLabel,
  formatJsonPretty,
  formatTimestamp,
} from "../format.js"
import {
  createUuid,
  hasPendingDispatch,
  type PendingDispatchRecord,
  removePendingDispatch,
} from "../pending-dispatches.js"
import { PendingDispatchesList } from "./PendingDispatchesList.js"
import { RecoveredDeliveriesNotice } from "./RecoveredDeliveriesNotice.js"
import { UnknownConfirmModal } from "./UnknownConfirmModal.js"

export type DeliveryStatusFilter = DeliveryStatus | "all"

const STATUS_OPTIONS: readonly {
  value: DeliveryStatusFilter
  label: string
}[] = [
  { value: "unknown", label: "未知" },
  { value: "failed", label: "失败" },
  { value: "pending", label: "待领" },
  { value: "claimed", label: "发送中" },
  { value: "delivered", label: "已送达" },
  { value: "all", label: "全部" },
] as const

export interface DeliveriesViewProps {
  statusFilter: DeliveryStatusFilter
  targetFilter: string
  configuredTargets: readonly string[]
  seenTargets: readonly string[]
  deliveries: readonly Delivery[]
  pendingDispatches: readonly PendingDispatchRecord[]
  recoveredDeliveries: readonly RecoveredDeliveryRef[]
  inFlightRequestIds: ReadonlySet<string>
  nextCursor: string | null
  loadingList: boolean
  loadingMore: boolean
  listError: string | null
  selectedDeliveryId: string | null
  selectedDelivery: Delivery | null
  gatewayConnected: boolean
  onChangeStatusFilter: (status: DeliveryStatusFilter) => void
  onChangeTargetFilter: (target: string) => void
  onRefresh: () => void
  onLoadMore: () => void
  onSelectDelivery: (deliveryId: string) => void
  onInspectDelivery: (deliveryId: string) => void
  onOpenMessage: (messageId: string) => void
  onReconcilePendingMessage: (
    messageId: string,
  ) => Promise<ReconcileMessageResult>
  onReconcileAllPending: () => Promise<ReconcileAllResult>
  onExecuteDeliveryIntent: ExecuteTrackedDeliveryIntent
  onDismissRecoveredDelivery: (deliveryId: string) => void
  onPendingChanged: () => void
}

export function DeliveriesView({
  statusFilter,
  targetFilter,
  configuredTargets,
  seenTargets,
  deliveries,
  pendingDispatches,
  recoveredDeliveries,
  inFlightRequestIds,
  nextCursor,
  loadingList,
  loadingMore,
  listError,
  selectedDeliveryId,
  selectedDelivery,
  gatewayConnected,
  onChangeStatusFilter,
  onChangeTargetFilter,
  onRefresh,
  onLoadMore,
  onSelectDelivery,
  onInspectDelivery,
  onOpenMessage,
  onReconcilePendingMessage,
  onReconcileAllPending,
  onExecuteDeliveryIntent,
  onDismissRecoveredDelivery,
  onPendingChanged,
}: DeliveriesViewProps) {
  const [resendingDeliveryIds, setResendingDeliveryIds] = useState<
    ReadonlySet<string>
  >(() => new Set())
  const [reconcilingMessageIds, setReconcilingMessageIds] = useState<
    ReadonlySet<string>
  >(() => new Set())
  const [reconcilingAll, setReconcilingAll] = useState(false)
  const [feedback, setFeedback] = useState<DispatchFeedback | null>(null)
  const [pendingFeedback, setPendingFeedback] =
    useState<DispatchFeedback | null>(null)
  const [unknownConfirm, setUnknownConfirm] = useState<{
    delivery: Delivery
    requestId: string
    submitting: boolean
    uncertain: boolean
    error: string | null
  } | null>(null)

  const failedResendDraftIdsRef = useRef<
    Map<string, { messageId: string; requestId: string }>
  >(new Map())
  const failedResendInFlightRef = useRef<Set<string>>(new Set())
  const reconcilingMessageIdsRef = useRef<Set<string>>(new Set())
  const reconcilingAllRef = useRef(false)
  const unknownConfirmInFlightRef = useRef(false)

  useEffect(() => {
    setFeedback(null)
  }, [selectedDeliveryId])

  // Evict draft UUIDs, stale feedback, and reconciled uncertain modals when pending state updates.
  useEffect(() => {
    const activeIds = new Set(pendingDispatches.map((p) => p.request_id))
    for (const [
      deliveryId,
      entry,
    ] of failedResendDraftIdsRef.current.entries()) {
      if (
        !activeIds.has(entry.requestId) &&
        !inFlightRequestIds.has(entry.requestId)
      ) {
        failedResendDraftIdsRef.current.delete(deliveryId)
      }
    }

    setFeedback((prev) =>
      isFeedbackStale(prev, activeIds, inFlightRequestIds) ? null : prev,
    )
    setPendingFeedback((prev) =>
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
  }, [pendingDispatches, inFlightRequestIds, unknownConfirm])

  const targetCandidates = [...new Set([...configuredTargets, ...seenTargets])]

  const clearDraftByRequestId = (requestId: string) => {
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

  const sendIntent = async (
    intent: { message_id: string; target_id: string; request_id: string },
    options?: {
      createdAt?: string
      feedbackTarget?: "inspector" | "pending"
    },
  ) => {
    const target = options?.feedbackTarget ?? "inspector"
    const applyFeedback = (next: DispatchFeedback) => {
      if (target === "pending") {
        setPendingFeedback(next)
      } else {
        setFeedback(next)
      }
    }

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
      onRefresh()
      applyFeedback({
        kind: "ok",
        text: formatDispatchSuccessText(
          outcome.delivery.id,
          outcome.deduplicated === true,
        ),
      })
      if (target === "pending") {
        setFeedback((prev) =>
          prev?.relatedRequestIds?.includes(intent.request_id) ? null : prev,
        )
      }
    } else if (outcome.uncertain) {
      applyFeedback({
        kind: "warn",
        text: outcome.errorText ?? UNCERTAIN_DISPATCH_TEXT,
        relatedRequestIds: [intent.request_id],
      })
    } else if (outcome.alreadyResolved) {
      onRefresh()
      applyFeedback({
        kind: "ok",
        text: outcome.errorText ?? "该请求已核对或已清除",
      })
      if (target === "pending") {
        setFeedback((prev) =>
          prev?.relatedRequestIds?.includes(intent.request_id) ? null : prev,
        )
      }
    } else {
      applyFeedback({
        kind: "danger",
        text: outcome.errorText ?? "新建发送失败",
      })
    }

    return outcome
  }

  const handleResendFailed = async (delivery: Delivery) => {
    if (failedResendInFlightRef.current.has(delivery.id)) {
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
      await sendIntent({
        message_id: delivery.message_id,
        target_id: delivery.target_id,
        request_id: requestId,
      })
    } finally {
      failedResendInFlightRef.current.delete(delivery.id)
      setResendingDeliveryIds(new Set(failedResendInFlightRef.current))
    }
  }

  const handleConfirmUnknown = async () => {
    if (unknownConfirm === null || unknownConfirmInFlightRef.current) {
      return
    }
    unknownConfirmInFlightRef.current = true
    const { delivery, requestId } = unknownConfirm
    setUnknownConfirm((prev) =>
      prev !== null ? { ...prev, submitting: true, error: null } : null,
    )
    try {
      const result = await sendIntent({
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
                error: result.errorText ?? "新建发送失败",
              }
            : null,
        )
      }
    } finally {
      unknownConfirmInFlightRef.current = false
    }
  }

  const handleRetryPending = async (record: PendingDispatchRecord) => {
    if (inFlightRequestIds.has(record.request_id)) {
      return
    }
    await sendIntent(
      {
        message_id: record.message_id,
        target_id: record.target_id,
        request_id: record.request_id,
      },
      {
        createdAt: record.created_at,
        feedbackTarget: "pending",
      },
    )
  }

  const handleReconcilePending = async (record: PendingDispatchRecord) => {
    if (reconcilingMessageIdsRef.current.has(record.message_id)) {
      return
    }
    reconcilingMessageIdsRef.current.add(record.message_id)
    setReconcilingMessageIds(new Set(reconcilingMessageIdsRef.current))
    setPendingFeedback(null)
    try {
      const result = await onReconcilePendingMessage(record.message_id)
      const matchedIds = new Set(
        result.matchedDeliveries.map((d) => d.request_id),
      )
      const remainingIds = pendingDispatches
        .filter((p) => p.message_id === record.message_id)
        .map((p) => p.request_id)
        .filter((id) => !matchedIds.has(id))
      setPendingFeedback(formatReconcileFeedback(result, remainingIds))
    } finally {
      reconcilingMessageIdsRef.current.delete(record.message_id)
      setReconcilingMessageIds(new Set(reconcilingMessageIdsRef.current))
    }
  }

  const handleReconcileAllPending = async () => {
    if (reconcilingAllRef.current) {
      return
    }
    reconcilingAllRef.current = true
    setReconcilingAll(true)
    setPendingFeedback(null)
    try {
      const result = await onReconcileAllPending()
      const matchedIds = new Set(
        result.matchedDeliveries.map((d) => d.request_id),
      )
      const remainingIds = pendingDispatches
        .map((p) => p.request_id)
        .filter((id) => !matchedIds.has(id))
      setPendingFeedback(formatReconcileAllFeedback(result, remainingIds))
    } finally {
      reconcilingAllRef.current = false
      setReconcilingAll(false)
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
    setPendingFeedback((prev) =>
      isFeedbackStale(prev, remainingIds, inFlightRequestIds) ? null : prev,
    )
    onPendingChanged()
  }

  const syncedSelectedDelivery =
    selectedDelivery !== null && selectedDelivery.id === selectedDeliveryId
      ? selectedDelivery
      : null

  const inspectorTargetConfigured =
    syncedSelectedDelivery !== null &&
    configuredTargets.includes(syncedSelectedDelivery.target_id)

  const pendingForSelectedDelivery =
    syncedSelectedDelivery === null
      ? []
      : pendingDispatches.filter(
          (p) =>
            p.message_id === syncedSelectedDelivery.message_id &&
            p.target_id === syncedSelectedDelivery.target_id,
        )

  return (
    <>
      <section class="deliveries-main" aria-label="交付记录列表">
        <div class="deliveries-header">
          <div class="deliveries-toolbar">
            <h1 class="pane-heading">交付记录</h1>
            <div class="detail-actions">
              <input
                class="input input-compact"
                type="text"
                list="deliveries-target-datalist"
                placeholder="筛选或手填 target_id"
                aria-label="按目标筛选"
                value={targetFilter}
                onInput={(event) => {
                  onChangeTargetFilter(
                    (event.currentTarget as HTMLInputElement).value,
                  )
                }}
              />
              <datalist id="deliveries-target-datalist">
                {targetCandidates.map((target) => (
                  <option key={target} value={target} />
                ))}
              </datalist>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                disabled={loadingList}
                onClick={onRefresh}
              >
                刷新
              </button>
            </div>
          </div>

          <div class="segmented" role="tablist" aria-label="按单一状态筛选">
            {STATUS_OPTIONS.map((opt) => (
              <button
                key={opt.value}
                type="button"
                role="tab"
                aria-selected={statusFilter === opt.value}
                class={`seg-btn${statusFilter === opt.value ? " active" : ""}`}
                onClick={() => {
                  onChangeStatusFilter(opt.value)
                }}
              >
                {opt.label}
              </button>
            ))}
          </div>
        </div>

        {listError !== null && (
          <div class="deliveries-error-wrap">
            <div class="notice notice-danger">{listError}</div>
          </div>
        )}

        {(pendingDispatches.length > 0 ||
          recoveredDeliveries.length > 0 ||
          pendingFeedback !== null) && (
          <div class="pending-deliveries-section">
            <RecoveredDeliveriesNotice
              deliveries={recoveredDeliveries}
              showMessageId
              onInspectDelivery={onInspectDelivery}
              onOpenMessage={onOpenMessage}
              onDismiss={onDismissRecoveredDelivery}
            />

            {pendingDispatches.length > 0 && (
              <div class="pending-section-head">
                <span class="pending-section-title">
                  待核对的外发请求（{pendingDispatches.length}）
                </span>
                <button
                  type="button"
                  class="btn btn-sm btn-ghost-accent"
                  disabled={!gatewayConnected || reconcilingAll}
                  onClick={() => {
                    void handleReconcileAllPending()
                  }}
                >
                  {reconcilingAll ? "核对中..." : "全部核对"}
                </button>
              </div>
            )}

            {pendingFeedback !== null && (
              <div
                class={`notice ${
                  pendingFeedback.kind === "ok"
                    ? "notice-ok"
                    : pendingFeedback.kind === "warn"
                      ? "notice-warn"
                      : "notice-danger"
                }`}
                role="status"
              >
                <span>{pendingFeedback.text}</span>
              </div>
            )}

            <PendingDispatchesList
              records={pendingDispatches}
              gatewayConnected={gatewayConnected}
              inFlightRequestIds={inFlightRequestIds}
              reconcilingMessageIds={reconcilingMessageIds}
              showMessageId
              onOpenMessage={onOpenMessage}
              onReconcile={(record) => {
                void handleReconcilePending(record)
              }}
              onRetry={(record) => {
                void handleRetryPending(record)
              }}
              onDiscard={handleDiscardPending}
            />
          </div>
        )}

        <div class="deliveries-table-wrap">
          {loadingList && deliveries.length === 0 ? (
            <div class="empty-state">加载中...</div>
          ) : deliveries.length === 0 ? (
            <div class="empty-state">当前条件下暂无交付记录</div>
          ) : (
            <table class="deliveries-table">
              <thead>
                <tr>
                  <th>状态</th>
                  <th>目标</th>
                  <th>消息 ID</th>
                  <th>尝试</th>
                  <th>更新时间</th>
                </tr>
              </thead>
              <tbody>
                {deliveries.map((item) => {
                  const isSelected = item.id === selectedDeliveryId
                  const isRemoved =
                    gatewayConnected &&
                    configuredTargets.length > 0 &&
                    !configuredTargets.includes(item.target_id)
                  return (
                    <tr
                      key={item.id}
                      class={isSelected ? "selected" : undefined}
                      onClick={() => {
                        onSelectDelivery(item.id)
                      }}
                    >
                      <td>
                        <span class={deliveryStatusChipClass(item.status)}>
                          {deliveryStatusLabel(item.status)}
                        </span>
                      </td>
                      <td class="mono">
                        {item.target_id}
                        {isRemoved && (
                          <span class="meta-text target-removed-tag">
                            已移除
                          </span>
                        )}
                      </td>
                      <td class="mono cell-id" title={item.message_id}>
                        {item.message_id}
                      </td>
                      <td class="num">
                        {item.attempt_count}/{item.max_attempts}
                      </td>
                      <td class="num">{formatTimestamp(item.updated_at)}</td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          )}
        </div>

        <footer class="list-footer">
          <span class="meta-text num">已载入 {deliveries.length} 条</span>
          {nextCursor !== null && (
            <button
              type="button"
              class="btn btn-sm"
              disabled={loadingMore}
              onClick={onLoadMore}
            >
              {loadingMore ? "加载中..." : "加载更多"}
            </button>
          )}
        </footer>
      </section>

      <aside class="inspector-pane" aria-label="交付详情检查器">
        <div class="inspector-header">
          <h2 class="section-title">交付详情</h2>
          {syncedSelectedDelivery !== null && (
            <button
              type="button"
              class="btn btn-sm btn-ghost-accent"
              onClick={() => {
                onOpenMessage(syncedSelectedDelivery.message_id)
              }}
            >
              查看原消息
            </button>
          )}
        </div>

        <div class="inspector-body">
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

          {syncedSelectedDelivery === null ? (
            <div class="empty-state">
              {selectedDeliveryId !== null
                ? "正在加载交付详情..."
                : "选择一条交付记录查看详情"}
            </div>
          ) : (
            <>
              <dl class="kv-list">
                <dt>状态</dt>
                <dd>
                  <span
                    class={deliveryStatusChipClass(
                      syncedSelectedDelivery.status,
                    )}
                  >
                    {deliveryStatusLabel(syncedSelectedDelivery.status)}
                  </span>
                </dd>
                <dt>交付 ID</dt>
                <dd class="mono">{syncedSelectedDelivery.id}</dd>
                <dt>消息 ID</dt>
                <dd class="mono">{syncedSelectedDelivery.message_id}</dd>
                <dt>目标</dt>
                <dd class="mono">{syncedSelectedDelivery.target_id}</dd>
                <dt>请求 ID</dt>
                <dd class="mono">{syncedSelectedDelivery.request_id}</dd>
                <dt>尝试次数</dt>
                <dd class="num">
                  {syncedSelectedDelivery.attempt_count} /{" "}
                  {syncedSelectedDelivery.max_attempts}
                </dd>
                {"finalized_by" in syncedSelectedDelivery && (
                  <>
                    <dt>终结方式</dt>
                    <dd class="mono">{syncedSelectedDelivery.finalized_by}</dd>
                  </>
                )}
                {"lease_expires_at" in syncedSelectedDelivery && (
                  <>
                    <dt>租约到期</dt>
                    <dd class="num">
                      {formatTimestamp(syncedSelectedDelivery.lease_expires_at)}
                    </dd>
                  </>
                )}
                <dt>创建时间</dt>
                <dd class="num">
                  {formatTimestamp(syncedSelectedDelivery.created_at)}
                </dd>
                <dt>更新时间</dt>
                <dd class="num">
                  {formatTimestamp(syncedSelectedDelivery.updated_at)}
                </dd>
              </dl>

              {syncedSelectedDelivery.status === "delivered" && (
                <div>
                  <div class="field-label">回执 JSON</div>
                  <pre class="code-block">
                    {formatJsonPretty(syncedSelectedDelivery.receipt)}
                  </pre>
                </div>
              )}

              {(syncedSelectedDelivery.status === "failed" ||
                syncedSelectedDelivery.status === "unknown") &&
                syncedSelectedDelivery.error !== undefined && (
                  <div>
                    <div class="field-label">错误详情</div>
                    <pre class="code-block">
                      {formatJsonPretty(syncedSelectedDelivery.error)}
                    </pre>
                  </div>
                )}

              {(syncedSelectedDelivery.status === "unknown" ||
                syncedSelectedDelivery.status === "failed") && (
                <div class="section-block">
                  {pendingForSelectedDelivery.length > 0 && (
                    <div class="notice notice-warn">
                      <span>
                        该消息发往此目标已有 {pendingForSelectedDelivery.length}{" "}
                        条待核对的外发请求，请先核对状态或复用原 ID
                        重试，避免重复建单。
                      </span>
                    </div>
                  )}
                  <div class="detail-actions">
                    {syncedSelectedDelivery.status === "unknown" ? (
                      <button
                        type="button"
                        class="btn btn-sm btn-warn"
                        disabled={
                          !gatewayConnected || !inspectorTargetConfigured
                        }
                        onClick={() => {
                          setUnknownConfirm({
                            delivery: syncedSelectedDelivery,
                            requestId: createUuid(),
                            submitting: false,
                            uncertain: false,
                            error: null,
                          })
                        }}
                      >
                        新建发送
                      </button>
                    ) : (
                      <button
                        type="button"
                        class="btn btn-sm btn-primary"
                        disabled={
                          !gatewayConnected ||
                          !inspectorTargetConfigured ||
                          resendingDeliveryIds.has(syncedSelectedDelivery.id)
                        }
                        onClick={() => {
                          void handleResendFailed(syncedSelectedDelivery)
                        }}
                      >
                        {resendingDeliveryIds.has(syncedSelectedDelivery.id)
                          ? "发送中..."
                          : "新建发送"}
                      </button>
                    )}
                    {!inspectorTargetConfigured && gatewayConnected && (
                      <span class="meta-text">
                        该目标当前未配置，无法新建外发
                      </span>
                    )}
                  </div>
                </div>
              )}
            </>
          )}
        </div>
      </aside>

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
            void handleConfirmUnknown()
          }}
        />
      )}
    </>
  )
}
