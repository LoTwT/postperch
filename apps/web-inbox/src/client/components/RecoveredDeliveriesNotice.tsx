import type { Delivery } from "../../shared/types.js"
import { deliveryStatusChipClass, deliveryStatusLabel } from "../format.js"

export interface RecoveredDeliveriesNoticeProps {
  deliveries: readonly Delivery[]
  showMessageId?: boolean
  onInspectDelivery: (deliveryId: string) => void
  onOpenMessage?: (messageId: string) => void
  onDismiss: (deliveryId: string) => void
}

export function RecoveredDeliveriesNotice({
  deliveries,
  showMessageId = false,
  onInspectDelivery,
  onOpenMessage,
  onDismiss,
}: RecoveredDeliveriesNoticeProps) {
  if (deliveries.length === 0) {
    return null
  }

  return (
    <div class="recovered-ledger" role="status" aria-label="已核对恢复的交付">
      <div class="recovered-section-head">
        <span class="recovered-section-title">
          已核对建单（{deliveries.length}）
        </span>
      </div>
      <div class="flat-ledger">
        {deliveries.map((delivery) => (
          <div key={delivery.id} class="flat-ledger-row">
            <div class="flat-ledger-info">
              <span class="chip chip-ok">已核对建单</span>
              <span class={deliveryStatusChipClass(delivery.status)}>
                {deliveryStatusLabel(delivery.status)}
              </span>
              <span class="mono">{delivery.target_id}</span>
              <span class="mono">{delivery.id}</span>
              {showMessageId && (
                <span class="meta-text mono">{delivery.message_id}</span>
              )}
            </div>
            <div class="detail-actions">
              <button
                type="button"
                class="btn btn-sm btn-ghost-accent"
                onClick={() => {
                  onInspectDelivery(delivery.id)
                }}
              >
                查看交付
              </button>
              {onOpenMessage !== undefined && (
                <button
                  type="button"
                  class="btn btn-sm btn-ghost"
                  onClick={() => {
                    onOpenMessage(delivery.message_id)
                  }}
                >
                  查看原消息
                </button>
              )}
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                onClick={() => {
                  onDismiss(delivery.id)
                }}
              >
                关闭
              </button>
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}
