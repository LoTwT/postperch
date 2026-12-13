import { useEffect, useRef, useState } from "preact/hooks"
import type { Delivery, Message } from "../../shared/types.js"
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
import { formatTimestamp, type MessageUpdateScope } from "../format.js"
import {
  type PendingDispatchRecord,
  removePendingDispatch,
} from "../pending-dispatches.js"
import { MessageDetail } from "./MessageDetail.js"
import { PendingDispatchesList } from "./PendingDispatchesList.js"
import { INBOX_GROUPS, type InboxGroupId } from "./Rail.js"
import { RecoveredDeliveriesNotice } from "./RecoveredDeliveriesNotice.js"

export interface InboxViewProps {
  activeGroup: InboxGroupId
  unreadOnly: boolean
  sourceFilter: string
  labelFilter: string
  seenSources: readonly string[]
  messages: readonly Message[]
  nextCursor: string | null
  loadingList: boolean
  loadingMore: boolean
  listError: string | null
  selectedMessageId: string | null
  selectedMessage: Message | null
  selectedDeliveries: readonly Delivery[]
  pendingDispatchesForSelected: readonly PendingDispatchRecord[]
  otherPendingDispatches: readonly PendingDispatchRecord[]
  recoveredDeliveriesForSelected: readonly RecoveredDeliveryRef[]
  otherRecoveredDeliveries: readonly RecoveredDeliveryRef[]
  inFlightRequestIds: ReadonlySet<string>
  configuredTargets: readonly string[]
  gatewayConnected: boolean
  loadingDetail: boolean
  detailError: string | null
  mobileShowDetail: boolean
  onToggleUnreadOnly: () => void
  onChangeSourceFilter: (value: string) => void
  onChangeLabelFilter: (value: string) => void
  onRefreshList: () => void
  onLoadMore: () => void
  onSelectMessage: (messageId: string) => void
  onRefreshMessage: (messageId: string) => Promise<void>
  onReconcilePendingMessage: (
    messageId: string,
  ) => Promise<ReconcileMessageResult>
  onReconcileAllPending: () => Promise<ReconcileAllResult>
  onExecuteDeliveryIntent: ExecuteTrackedDeliveryIntent
  onDismissRecoveredDelivery: (deliveryId: string) => void
  onMessageUpdated: (updated: Message, scope?: MessageUpdateScope) => void
  onPendingChanged: () => void
  onInspectDelivery: (deliveryId: string) => void
  onBackMobile: () => void
}

export function InboxView({
  activeGroup,
  unreadOnly,
  sourceFilter,
  labelFilter,
  seenSources,
  messages,
  nextCursor,
  loadingList,
  loadingMore,
  listError,
  selectedMessageId,
  selectedMessage,
  selectedDeliveries,
  pendingDispatchesForSelected,
  otherPendingDispatches,
  recoveredDeliveriesForSelected,
  otherRecoveredDeliveries,
  inFlightRequestIds,
  configuredTargets,
  gatewayConnected,
  loadingDetail,
  detailError,
  mobileShowDetail,
  onToggleUnreadOnly,
  onChangeSourceFilter,
  onChangeLabelFilter,
  onRefreshList,
  onLoadMore,
  onSelectMessage,
  onRefreshMessage,
  onReconcilePendingMessage,
  onReconcileAllPending,
  onExecuteDeliveryIntent,
  onDismissRecoveredDelivery,
  onMessageUpdated,
  onPendingChanged,
  onInspectDelivery,
  onBackMobile,
}: InboxViewProps) {
  const [pendingFeedback, setPendingFeedback] =
    useState<DispatchFeedback | null>(null)
  const [reconcilingMessageIds, setReconcilingMessageIds] = useState<
    ReadonlySet<string>
  >(() => new Set())
  const [reconcilingAll, setReconcilingAll] = useState(false)

  const reconcilingMessageIdsRef = useRef<Set<string>>(new Set())
  const reconcilingAllRef = useRef(false)

  useEffect(() => {
    const activeIds = new Set(otherPendingDispatches.map((p) => p.request_id))
    setPendingFeedback((prev) =>
      isFeedbackStale(prev, activeIds, inFlightRequestIds) ? null : prev,
    )
  }, [otherPendingDispatches, inFlightRequestIds])

  const groupDef =
    INBOX_GROUPS.find((item) => item.id === activeGroup) ?? INBOX_GROUPS[0]

  const handleRetryOtherPending = async (record: PendingDispatchRecord) => {
    if (inFlightRequestIds.has(record.request_id)) {
      return
    }
    const outcome = await onExecuteDeliveryIntent(
      {
        message_id: record.message_id,
        target_id: record.target_id,
        request_id: record.request_id,
      },
      { createdAt: record.created_at },
    )
    if (outcome.duplicateInFlight) {
      return
    }
    if (outcome.ok && outcome.delivery !== undefined) {
      setPendingFeedback({
        kind: "ok",
        text: formatDispatchSuccessText(
          outcome.delivery.id,
          outcome.deduplicated === true,
        ),
      })
    } else if (outcome.uncertain) {
      setPendingFeedback({
        kind: "warn",
        text: outcome.errorText ?? UNCERTAIN_DISPATCH_TEXT,
        relatedRequestIds: [record.request_id],
      })
    } else if (outcome.alreadyResolved) {
      setPendingFeedback({
        kind: "ok",
        text: outcome.errorText ?? "该请求已核对或已清除",
      })
    } else {
      setPendingFeedback({
        kind: "danger",
        text: outcome.errorText ?? "重试外发失败",
      })
    }
  }

  const handleReconcileOtherPending = async (record: PendingDispatchRecord) => {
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
      const remainingIds = otherPendingDispatches
        .filter((p) => p.message_id === record.message_id)
        .map((p) => p.request_id)
        .filter((id) => !matchedIds.has(id))
      setPendingFeedback(formatReconcileFeedback(result, remainingIds))
    } finally {
      reconcilingMessageIdsRef.current.delete(record.message_id)
      setReconcilingMessageIds(new Set(reconcilingMessageIdsRef.current))
    }
  }

  const handleReconcileAllOtherPending = async () => {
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
      const remainingIds = otherPendingDispatches
        .map((p) => p.request_id)
        .filter((id) => !matchedIds.has(id))
      setPendingFeedback(formatReconcileAllFeedback(result, remainingIds))
    } finally {
      reconcilingAllRef.current = false
      setReconcilingAll(false)
    }
  }

  const handleDiscardOtherPending = (requestId: string) => {
    if (inFlightRequestIds.has(requestId)) {
      return
    }
    removePendingDispatch(getBrowserStorage(), requestId)
    const remainingIds = new Set(
      otherPendingDispatches
        .map((p) => p.request_id)
        .filter((id) => id !== requestId),
    )
    setPendingFeedback((prev) =>
      isFeedbackStale(prev, remainingIds, inFlightRequestIds) ? null : prev,
    )
    onPendingChanged()
  }

  return (
    <>
      <section
        class={`list-pane${mobileShowDetail ? " mobile-hidden" : ""}`}
        aria-label="消息列表"
      >
        <div class="list-header">
          <div class="list-header-top">
            <h1 class="pane-heading">{groupDef?.label ?? "收件箱"}</h1>
            <div class="detail-actions">
              <button
                type="button"
                class={`btn btn-sm${unreadOnly ? " btn-active" : ""}`}
                aria-pressed={unreadOnly}
                onClick={onToggleUnreadOnly}
              >
                仅未读
              </button>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                disabled={loadingList}
                onClick={onRefreshList}
              >
                刷新
              </button>
            </div>
          </div>

          <div class="filter-row">
            <input
              class="input input-compact"
              type="text"
              list="seen-sources-datalist"
              placeholder="来源 source_id"
              aria-label="按来源筛选"
              value={sourceFilter}
              onInput={(event) => {
                onChangeSourceFilter(
                  (event.currentTarget as HTMLInputElement).value,
                )
              }}
            />
            <datalist id="seen-sources-datalist">
              {seenSources.map((src) => (
                <option key={src} value={src} />
              ))}
            </datalist>

            <input
              class="input input-compact"
              type="text"
              placeholder="标签 label"
              aria-label="按标签筛选"
              value={labelFilter}
              onInput={(event) => {
                onChangeLabelFilter(
                  (event.currentTarget as HTMLInputElement).value,
                )
              }}
            />
          </div>
        </div>

        {listError !== null && (
          <div class="list-error-wrap">
            <div class="notice notice-danger">{listError}</div>
          </div>
        )}

        {(otherPendingDispatches.length > 0 ||
          otherRecoveredDeliveries.length > 0 ||
          pendingFeedback !== null) && (
          <div class="pending-inbox-section" aria-label="未决外发恢复提示">
            <RecoveredDeliveriesNotice
              deliveries={otherRecoveredDeliveries}
              showMessageId
              onInspectDelivery={onInspectDelivery}
              onOpenMessage={(messageId) => {
                setPendingFeedback(null)
                onSelectMessage(messageId)
              }}
              onDismiss={onDismissRecoveredDelivery}
            />

            {otherPendingDispatches.length > 0 && (
              <div class="pending-section-head">
                <span class="pending-section-title">
                  待核对外发（{otherPendingDispatches.length}）
                </span>
                <button
                  type="button"
                  class="btn btn-sm btn-ghost-accent"
                  disabled={!gatewayConnected || reconcilingAll}
                  onClick={() => {
                    void handleReconcileAllOtherPending()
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
              records={otherPendingDispatches}
              gatewayConnected={gatewayConnected}
              inFlightRequestIds={inFlightRequestIds}
              reconcilingMessageIds={reconcilingMessageIds}
              showMessageId
              onOpenMessage={(messageId) => {
                setPendingFeedback(null)
                onSelectMessage(messageId)
              }}
              onReconcile={(record) => {
                void handleReconcileOtherPending(record)
              }}
              onRetry={(record) => {
                void handleRetryOtherPending(record)
              }}
              onDiscard={handleDiscardOtherPending}
            />
          </div>
        )}

        <div class="msg-list" role="list">
          {loadingList && messages.length === 0 ? (
            <div class="empty-state">加载中...</div>
          ) : messages.length === 0 ? (
            <div class="empty-state">当前分组暂无消息</div>
          ) : (
            messages.map((msg) => {
              const isSelected = msg.id === selectedMessageId
              const isRead = msg.read_status === "read"
              const preview = msg.summary ?? msg.content.slice(0, 120)
              return (
                <button
                  key={msg.id}
                  type="button"
                  role="listitem"
                  class={`msg-row${isSelected ? " selected" : ""}${isRead ? " read" : ""}`}
                  onClick={() => {
                    setPendingFeedback(null)
                    onSelectMessage(msg.id)
                  }}
                >
                  <div class="msg-head">
                    {isRead ? (
                      <span class="read-spacer" aria-hidden="true" />
                    ) : (
                      <span class="unread-dot" aria-label="未读" />
                    )}
                    <span class="msg-title">{msg.title}</span>
                    <span class="msg-time num">
                      {formatTimestamp(msg.received_at)}
                    </span>
                  </div>
                  <div class="msg-summary">{preview}</div>
                  <div class="msg-meta">
                    <span class="meta-text mono">{msg.source_id}</span>
                    {msg.triaged_by === "agent" && (
                      <span class="chip chip-agent">Agent</span>
                    )}
                    {msg.triaged_by === "human" && (
                      <span class="chip chip-human">人工</span>
                    )}
                    {msg.labels.slice(0, 2).map((lbl) => (
                      <span key={lbl} class="chip">
                        {lbl}
                      </span>
                    ))}
                  </div>
                </button>
              )
            })
          )}
        </div>

        <footer class="list-footer">
          <span class="meta-text num">已载入 {messages.length} 条</span>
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

      <MessageDetail
        expectedMessageId={selectedMessageId}
        message={selectedMessage}
        deliveries={selectedDeliveries}
        pendingDispatches={pendingDispatchesForSelected}
        recoveredDeliveries={recoveredDeliveriesForSelected}
        inFlightRequestIds={inFlightRequestIds}
        configuredTargets={configuredTargets}
        gatewayConnected={gatewayConnected}
        loading={loadingDetail}
        detailError={detailError}
        mobileHidden={!mobileShowDetail}
        onRefreshMessage={onRefreshMessage}
        onReconcilePendingMessage={onReconcilePendingMessage}
        onExecuteDeliveryIntent={onExecuteDeliveryIntent}
        onDismissRecoveredDelivery={onDismissRecoveredDelivery}
        onMessageUpdated={onMessageUpdated}
        onPendingChanged={onPendingChanged}
        onInspectDelivery={onInspectDelivery}
        onBackMobile={onBackMobile}
      />
    </>
  )
}
