import { useState } from "preact/hooks"
import type { Delivery } from "../../shared/types.js"

export interface UnknownConfirmModalProps {
  delivery: Delivery
  requestId: string
  submitting: boolean
  errorMessage: string | null
  onCancel: () => void
  onConfirm: () => void
}

export function UnknownConfirmModal({
  delivery,
  requestId,
  submitting,
  errorMessage,
  onCancel,
  onConfirm,
}: UnknownConfirmModalProps) {
  const [checked, setChecked] = useState(false)

  return (
    <div
      class="modal-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="unknown-resend-title"
    >
      <div class="modal-panel">
        <h2 id="unknown-resend-title" class="modal-title">
          确认针对未知状态交付新建发送
        </h2>

        <div class="notice notice-warn">
          <span>
            原交付处于未知状态，下游可能已收到；新建发送会生成全新{" "}
            <span class="mono">delivery_id</span>，可能造成重复通知。
          </span>
        </div>

        <dl class="kv-list">
          <dt>原交付 ID</dt>
          <dd class="mono">{delivery.id}</dd>
          <dt>目标</dt>
          <dd class="mono">{delivery.target_id}</dd>
          <dt>新请求 ID</dt>
          <dd class="mono">{requestId}</dd>
        </dl>

        <label class="checkbox-row">
          <input
            type="checkbox"
            checked={checked}
            disabled={submitting}
            onChange={(event) => {
              setChecked((event.currentTarget as HTMLInputElement).checked)
            }}
          />
          <span>我已核实下游状态，确认以新的请求新建发送</span>
        </label>

        {errorMessage !== null && (
          <div class="notice notice-danger">{errorMessage}</div>
        )}

        <div class="modal-actions">
          <button
            type="button"
            class="btn btn-sm"
            disabled={submitting}
            onClick={onCancel}
          >
            取消
          </button>
          <button
            type="button"
            class="btn btn-sm btn-primary"
            disabled={!checked || submitting}
            onClick={onConfirm}
          >
            {submitting ? "发送中..." : "确认新建发送"}
          </button>
        </div>
      </div>
    </div>
  )
}
