import type { Delivery } from "../shared/types.js"
import { ApiClientError, createDelivery } from "./api.js"
import {
  markPendingDispatchUncertainIfPresent,
  PendingDispatchPersistenceError,
  type PendingDispatchRecord,
  removePendingDispatch,
  type StorageLike,
  upsertPendingDispatch,
} from "./pending-dispatches.js"

export interface DeliveryIntent {
  message_id: string
  target_id: string
  request_id: string
}

export interface RecoveredDeliveryRef {
  id: string
  message_id: string
  target_id: string
}

export interface DispatchFeedback {
  kind: "ok" | "warn" | "danger"
  text: string
  relatedRequestIds?: readonly string[]
}

export interface ReconcileMessageResult {
  ok: boolean
  matchedCount: number
  matchedDeliveries: Delivery[]
  errorText?: string
}

export interface ReconcileAllResult {
  ok: boolean
  matchedCount: number
  matchedDeliveries: Delivery[]
  failedCount: number
}

export interface DispatchOutcome {
  ok: boolean
  duplicateInFlight?: boolean
  uncertain?: boolean
  alreadyResolved?: boolean
  delivery?: Delivery
  deduplicated?: boolean
  errorText?: string
}

export type ExecuteTrackedDeliveryIntent = (
  intent: DeliveryIntent,
  options?: { createdAt?: string },
) => Promise<DispatchOutcome>

export function isFeedbackStale(
  feedback: DispatchFeedback | null,
  activePendingIds: ReadonlySet<string>,
  inFlightRequestIds: ReadonlySet<string>,
): boolean {
  if (
    feedback === null ||
    feedback.relatedRequestIds === undefined ||
    feedback.relatedRequestIds.length === 0
  ) {
    return false
  }
  return feedback.relatedRequestIds.every(
    (id) => !activePendingIds.has(id) && !inFlightRequestIds.has(id),
  )
}

export const UNCERTAIN_DISPATCH_TEXT =
  "提交结果待核对，已保留请求 ID；请核对状态或复用原 ID 重试"

export function getBrowserStorage(): StorageLike | undefined {
  return typeof window !== "undefined" ? window.localStorage : undefined
}

export function formatDispatchSuccessText(
  deliveryId: string,
  deduplicated: boolean,
): string {
  return deduplicated
    ? `已复用原交付（${deliveryId}）`
    : `已创建交付（${deliveryId}）`
}

export function formatReconcileFeedback(
  result: ReconcileMessageResult,
  remainingRequestIds: readonly string[] = [],
): DispatchFeedback {
  if (!result.ok) {
    return {
      kind: "danger",
      text: result.errorText ?? "核对状态失败",
    }
  }
  if (result.matchedCount > 0) {
    return {
      kind: "ok",
      text: `已核对到 ${result.matchedCount} 条交付已创建，已同步列表`,
    }
  }
  return {
    kind: "warn",
    text: "暂未查到对应交付记录，可复用原 ID 重试",
    ...(remainingRequestIds.length > 0
      ? { relatedRequestIds: remainingRequestIds }
      : {}),
  }
}

export function formatReconcileAllFeedback(
  result: ReconcileAllResult,
  remainingRequestIds: readonly string[] = [],
): DispatchFeedback {
  if (result.matchedCount > 0 && result.failedCount === 0) {
    return {
      kind: "ok",
      text: `已核对到 ${result.matchedCount} 条交付已创建，已同步列表`,
    }
  }
  if (result.failedCount > 0) {
    return {
      kind: "danger",
      text:
        result.matchedCount > 0
          ? `已核对到 ${result.matchedCount} 条交付，另有 ${result.failedCount} 条核对失败`
          : "核对状态失败，请确认网关连接后重试",
    }
  }
  return {
    kind: "warn",
    text: "暂未查到对应交付记录，可复用原 ID 重试",
    ...(remainingRequestIds.length > 0
      ? { relatedRequestIds: remainingRequestIds }
      : {}),
  }
}

export async function executeDeliveryIntent(
  intent: DeliveryIntent,
  options?: {
    storage?: StorageLike | undefined
    createdAt?: string
    onPendingChanged?: () => void
  },
): Promise<DispatchOutcome> {
  const storage =
    options !== undefined && "storage" in options
      ? options.storage
      : getBrowserStorage()
  const record: PendingDispatchRecord = {
    request_id: intent.request_id,
    message_id: intent.message_id,
    target_id: intent.target_id,
    created_at: options?.createdAt ?? new Date().toISOString(),
    state: "in_flight",
  }

  try {
    upsertPendingDispatch(storage, record)
    options?.onPendingChanged?.()
  } catch (error) {
    const errorText =
      error instanceof PendingDispatchPersistenceError
        ? `${error.message}，已中止发送以免响应丢失后无法核对`
        : "无法保存本地恢复记录，已中止发送"
    return { ok: false, errorText }
  }

  try {
    const res = await createDelivery(intent)
    removePendingDispatch(storage, intent.request_id)
    options?.onPendingChanged?.()
    return {
      ok: true,
      delivery: res.delivery,
      deduplicated: res.deduplicated,
    }
  } catch (error) {
    if (error instanceof ApiClientError && error.isUncertainOutcome) {
      const { persisted } = markPendingDispatchUncertainIfPresent(storage, {
        ...record,
        state: "uncertain",
        last_error: error.message,
      })
      options?.onPendingChanged?.()
      if (!persisted) {
        return {
          ok: false,
          uncertain: false,
          alreadyResolved: true,
          errorText: "该请求已核对或已清除，无需重复发送",
        }
      }
      return {
        ok: false,
        uncertain: true,
        errorText: UNCERTAIN_DISPATCH_TEXT,
      }
    }
    removePendingDispatch(storage, intent.request_id)
    options?.onPendingChanged?.()
    return {
      ok: false,
      errorText: error instanceof Error ? error.message : "外发失败",
    }
  }
}
