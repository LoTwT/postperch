import { useState } from "preact/hooks"
import type { Message } from "../../shared/types.js"
import { formatTimestamp, triageStatusLabel } from "../format.js"
import type { TriageSubmissionAction } from "../triage-draft.js"

export interface TriageConflictModalProps {
  currentMessage: Message
  action: TriageSubmissionAction
  submitting: boolean
  revision: number
  onAdoptLatest: () => void
  onForceOverwrite: () => void
  onCancel: () => void
}

export function TriageConflictModal({
  currentMessage,
  action,
  submitting,
  revision,
  onAdoptLatest,
  onForceOverwrite,
  onCancel,
}: TriageConflictModalProps) {
  const [confirmedRevision, setConfirmedRevision] = useState(0)
  const needsReconfirm = revision > 0
  const reconfirmed = !needsReconfirm || confirmedRevision === revision

  return (
    <div
      class="modal-backdrop"
      role="dialog"
      aria-modal="true"
      aria-labelledby="triage-conflict-title"
    >
      <div class="modal-panel">
        <h2 id="triage-conflict-title" class="modal-title">
          分拣状态已被外部更新
        </h2>

        <p class="modal-text">
          {action === "return_untriaged"
            ? "在你保存前，这条消息的分拣状态已发生变化。你可以采用服务端最新基线（保留未提交的草稿及之后的编辑），或按上次提交强制退回待分拣；未提交的草稿及之后的编辑仍需另行保存。"
            : "在你保存前，这条消息的分拣状态已发生变化。你可以采用服务端最新基线（保留原提交之后修改的字段），或按上次提交的内容强制覆盖；之后的编辑仍需另行保存。"}
        </p>

        {needsReconfirm && (
          <div class="notice notice-warn" role="alert">
            <span>
              服务端分拣状态已再次更新，以下已刷新为最新内容，请核对后重新确认。
            </span>
          </div>
        )}

        <dl class="kv-list">
          <dt>最新状态</dt>
          <dd>{triageStatusLabel(currentMessage.triage_status)}</dd>
          <dt>分拣方</dt>
          <dd>
            {currentMessage.triaged_by === "agent"
              ? "Agent"
              : currentMessage.triaged_by === "human"
                ? "人工"
                : "未分拣"}
          </dd>
          <dt>更新时间</dt>
          <dd class="mono">{formatTimestamp(currentMessage.triaged_at)}</dd>
          <dt>最新摘要</dt>
          <dd>{currentMessage.summary ?? "（无）"}</dd>
          <dt>最新标签</dt>
          <dd>
            {currentMessage.labels.length > 0 ? (
              <div class="label-chip-list">
                {currentMessage.labels.map((label) => (
                  <span key={label} class="chip chip-multiline">
                    <span class="label-chip-text">{label}</span>
                  </span>
                ))}
              </div>
            ) : (
              "（无）"
            )}
          </dd>
        </dl>

        {needsReconfirm && (
          <label class="checkbox-row">
            <input
              type="checkbox"
              checked={reconfirmed}
              disabled={submitting}
              onChange={(event) => {
                setConfirmedRevision(
                  (event.currentTarget as HTMLInputElement).checked
                    ? revision
                    : 0,
                )
              }}
            />
            <span>
              {action === "return_untriaged"
                ? "我已核对最新服务端状态，确认继续按上次提交强制退回待分拣"
                : "我已核对最新服务端状态，确认继续按上次提交强制覆盖"}
            </span>
          </label>
        )}

        <div class="modal-actions">
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            disabled={submitting}
            onClick={onCancel}
          >
            返回编辑
          </button>
          <button
            type="button"
            class="btn btn-sm"
            disabled={submitting}
            onClick={onAdoptLatest}
          >
            采用服务端最新
          </button>
          <button
            type="button"
            class="btn btn-sm btn-primary"
            disabled={submitting || !reconfirmed}
            onClick={onForceOverwrite}
          >
            {submitting ? "覆盖中..." : "强制覆盖保存"}
          </button>
        </div>
      </div>
    </div>
  )
}
