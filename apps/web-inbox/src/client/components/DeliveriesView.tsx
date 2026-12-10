import { useState } from "preact/hooks"
import type { Delivery, DeliveryStatus } from "../../shared/types.js"
import { ApiClientError, createDelivery } from "../api.js"
import {
  deliveryStatusChipClass,
  deliveryStatusLabel,
  formatJsonPretty,
  formatTimestamp,
} from "../format.js"
import {
  createUuid,
  PendingDispatchPersistenceError,
  removePendingDispatch,
  tryUpdatePendingDispatch,
  upsertPendingDispatch,
} from "../pending-dispatches.js"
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
  onOpenMessage: (messageId: string) => void
  onPendingChanged: () => void
}

export function DeliveriesView({
  statusFilter,
  targetFilter,
  configuredTargets,
  seenTargets,
  deliveries,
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
  onOpenMessage,
  onPendingChanged,
}: DeliveriesViewProps) {
  const [resending, setResending] = useState(false)
  const [feedback, setFeedback] = useState<{
    kind: "ok" | "warn" | "danger"
    text: string
  } | null>(null)
  const [unknownConfirm, setUnknownConfirm] = useState<{
    delivery: Delivery
    requestId: string
    submitting: boolean
    error: string | null
  } | null>(null)

  const targetCandidates = [...new Set([...configuredTargets, ...seenTargets])]

  const sendWithNewRequestId = async (
    delivery: Delivery,
    requestId: string,
  ): Promise<{ ok: boolean; errorText?: string }> => {
    const storage =
      typeof window !== "undefined" ? window.localStorage : undefined
    const record = {
      request_id: requestId,
      message_id: delivery.message_id,
      target_id: delivery.target_id,
      created_at: new Date().toISOString(),
      state: "in_flight" as const,
    }
    try {
      upsertPendingDispatch(storage, record)
      onPendingChanged()
    } catch (error) {
      const msg =
        error instanceof PendingDispatchPersistenceError
          ? `${error.message}，已中止发送以免响应丢失后无法核对`
          : "无法保存本地恢复记录，已中止发送"
      setFeedback({ kind: "danger", text: msg })
      return { ok: false, errorText: msg }
    }

    try {
      const res = await createDelivery({
        message_id: delivery.message_id,
        target_id: delivery.target_id,
        request_id: requestId,
      })
      removePendingDispatch(storage, requestId)
      onPendingChanged()
      onRefresh()
      setFeedback({
        kind: "ok",
        text: `已新建交付（${res.delivery.id}）`,
      })
      return { ok: true }
    } catch (error) {
      if (error instanceof ApiClientError && error.isUncertainOutcome) {
        tryUpdatePendingDispatch(storage, {
          ...record,
          state: "uncertain",
          last_error: error.message,
        })
        onPendingChanged()
        const msg = "提交结果待核对，已保留请求 ID"
        setFeedback({ kind: "warn", text: msg })
        return { ok: false, errorText: msg }
      }
      removePendingDispatch(storage, requestId)
      onPendingChanged()
      const msg = error instanceof Error ? error.message : "新建发送失败"
      setFeedback({ kind: "danger", text: msg })
      return { ok: false, errorText: msg }
    }
  }

  const handleResendFailed = async (delivery: Delivery) => {
    setResending(true)
    setFeedback(null)
    try {
      await sendWithNewRequestId(delivery, createUuid())
    } finally {
      setResending(false)
    }
  }

  const handleConfirmUnknown = async () => {
    if (unknownConfirm === null) {
      return
    }
    setUnknownConfirm((prev) =>
      prev !== null ? { ...prev, submitting: true, error: null } : null,
    )
    const result = await sendWithNewRequestId(
      unknownConfirm.delivery,
      unknownConfirm.requestId,
    )
    if (result.ok) {
      setUnknownConfirm(null)
    } else {
      setUnknownConfirm((prev) =>
        prev !== null
          ? {
              ...prev,
              submitting: false,
              error: result.errorText ?? "新建发送失败",
            }
          : null,
      )
    }
  }

  const syncedSelectedDelivery =
    selectedDelivery !== null && selectedDelivery.id === selectedDeliveryId
      ? selectedDelivery
      : null

  const inspectorTargetConfigured =
    syncedSelectedDelivery !== null &&
    configuredTargets.includes(syncedSelectedDelivery.target_id)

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
                          resending
                        }
                        onClick={() => {
                          void handleResendFailed(syncedSelectedDelivery)
                        }}
                      >
                        {resending ? "发送中..." : "新建发送"}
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
