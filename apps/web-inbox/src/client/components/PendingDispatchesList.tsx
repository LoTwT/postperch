import type { PendingDispatchRecord } from "../pending-dispatches.js"

export interface PendingDispatchesListProps {
  records: readonly PendingDispatchRecord[]
  gatewayConnected: boolean
  retryingRequestIds: ReadonlySet<string>
  reconcilingMessageIds?: ReadonlySet<string>
  showMessageId?: boolean
  onOpenMessage?: (messageId: string) => void
  onReconcile: (record: PendingDispatchRecord) => void
  onRetry: (record: PendingDispatchRecord) => void
  onDiscard: (requestId: string) => void
}

export function PendingDispatchesList({
  records,
  gatewayConnected,
  retryingRequestIds,
  reconcilingMessageIds,
  showMessageId = false,
  onOpenMessage,
  onReconcile,
  onRetry,
  onDiscard,
}: PendingDispatchesListProps) {
  if (records.length === 0) {
    return null
  }

  return (
    <div class="flat-ledger" aria-label="待核对的外发请求">
      {records.map((pending) => {
        const isRetrying = retryingRequestIds.has(pending.request_id)
        const isReconciling =
          reconcilingMessageIds?.has(pending.message_id) ?? false
        return (
          <div key={pending.request_id} class="flat-ledger-row">
            <div class="flat-ledger-info">
              <span class="chip chip-warn">结果待核对</span>
              <span class="mono">{pending.target_id}</span>
              {showMessageId && (
                <span class="meta-text mono">{pending.message_id}</span>
              )}
              <span class="meta-text mono">{pending.request_id}</span>
            </div>
            <div class="detail-actions">
              {onOpenMessage !== undefined && (
                <button
                  type="button"
                  class="btn btn-sm btn-ghost-accent"
                  onClick={() => {
                    onOpenMessage(pending.message_id)
                  }}
                >
                  查看原消息
                </button>
              )}
              <button
                type="button"
                class="btn btn-sm"
                disabled={!gatewayConnected || isReconciling}
                onClick={() => {
                  onReconcile(pending)
                }}
              >
                {isReconciling ? "核对中..." : "核对状态"}
              </button>
              <button
                type="button"
                class="btn btn-sm btn-warn"
                disabled={!gatewayConnected || isRetrying}
                onClick={() => {
                  onRetry(pending)
                }}
              >
                {isRetrying ? "重试中..." : "复用原 ID 重试"}
              </button>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                disabled={isRetrying}
                onClick={() => {
                  onDiscard(pending.request_id)
                }}
              >
                清除记录
              </button>
            </div>
          </div>
        )
      })}
    </div>
  )
}
