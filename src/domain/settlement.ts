import { formatUtcRfc3339, parseTimestampMs } from "./clock.js"
import { claimNotActive, conflict, type PostPerchError } from "./errors.js"
import { deepJsonEqual } from "./json.js"
import type {
  ClaimedDelivery,
  DeliveredDelivery,
  Delivery,
  DeliveryError,
  DeliveryReportInput,
  FailedDelivery,
  LeaseExpiredUnknownDelivery,
  PendingDelivery,
  SenderUnknownDelivery,
  TargetIdempotency,
} from "./types.js"

export const LEASE_EXPIRED_ERROR: DeliveryError = {
  code: "lease_expired",
  message: "Delivery lease expired before sender reported an outcome.",
}

export const MAX_ATTEMPTS_EXCEEDED_ERROR: DeliveryError = {
  code: "max_attempts_exceeded",
  message:
    "Delivery reached max_attempts before sender reported a terminal outcome.",
}

export function isLeaseExpired(leaseExpiresAt: string, nowMs: number): boolean {
  return nowMs >= parseTimestampMs(leaseExpiresAt)
}

export function settleExpiredClaimedDelivery(
  delivery: ClaimedDelivery,
  nowIso: string,
  targetIdempotency: TargetIdempotency,
): PendingDelivery | LeaseExpiredUnknownDelivery {
  const base = {
    id: delivery.id,
    message_id: delivery.message_id,
    target_id: delivery.target_id,
    request_id: delivery.request_id,
    attempt_count: delivery.attempt_count,
    max_attempts: delivery.max_attempts,
    created_at: delivery.created_at,
    updated_at: nowIso,
  }

  if (targetIdempotency === "delivery_id") {
    if (delivery.attempt_count < delivery.max_attempts) {
      return {
        ...base,
        status: "pending",
      }
    }
    return {
      ...base,
      status: "unknown",
      claim_id: delivery.claim_id,
      lease_expires_at: delivery.lease_expires_at,
      finalized_by: "lease_expired",
      error: { ...MAX_ATTEMPTS_EXCEEDED_ERROR },
    }
  }

  return {
    ...base,
    status: "unknown",
    claim_id: delivery.claim_id,
    lease_expires_at: delivery.lease_expires_at,
    finalized_by: "lease_expired",
    error: { ...LEASE_EXPIRED_ERROR },
  }
}

export type ReportDecision =
  | { kind: "idempotent"; delivery: Delivery }
  | {
      kind: "finalize"
      delivery: DeliveredDelivery | FailedDelivery | SenderUnknownDelivery
    }
  | {
      kind: "settle_and_reject"
      settled: PendingDelivery | LeaseExpiredUnknownDelivery
      error: PostPerchError
    }
  | { kind: "error"; error: PostPerchError }

function matchesSenderTerminalPayload(
  delivery: DeliveredDelivery | FailedDelivery | SenderUnknownDelivery,
  input: DeliveryReportInput,
): boolean {
  if (delivery.status === "delivered") {
    return (
      input.outcome === "delivered" &&
      deepJsonEqual(delivery.receipt, input.receipt)
    )
  }
  if (delivery.status === "failed") {
    return (
      input.outcome === "failed" && deepJsonEqual(delivery.error, input.error)
    )
  }
  return (
    input.outcome === "unknown" && deepJsonEqual(delivery.error, input.error)
  )
}

export function evaluateDeliveryReport(
  record: Delivery,
  input: DeliveryReportInput,
  now: Date,
  targetIdempotency: TargetIdempotency,
): ReportDecision {
  // Step 3: idempotent retry / conflict check for an already accepted sender report.
  if (
    (record.status === "delivered" ||
      record.status === "failed" ||
      record.status === "unknown") &&
    record.finalized_by === "sender" &&
    record.claim_id === input.claim_id
  ) {
    if (matchesSenderTerminalPayload(record, input)) {
      return { kind: "idempotent", delivery: record }
    }
    return {
      kind: "error",
      error: conflict(
        `delivery_report payload conflicts with accepted report for claim_id "${input.claim_id}"`,
      ),
    }
  }

  const nowMs = now.getTime()
  const nowIso = formatUtcRfc3339(now)

  // Step 4: settle expired claimed lease and commit before returning claim_not_active.
  if (
    record.status === "claimed" &&
    isLeaseExpired(record.lease_expires_at, nowMs)
  ) {
    const settled = settleExpiredClaimedDelivery(
      record,
      nowIso,
      targetIdempotency,
    )
    return {
      kind: "settle_and_reject",
      settled,
      error: claimNotActive(
        `Claim for delivery "${record.id}" has expired and was settled`,
      ),
    }
  }

  // Step 5: active matching claim -> finalize with finalized_by = "sender" and clear lease_expires_at.
  if (record.status === "claimed" && record.claim_id === input.claim_id) {
    const base = {
      id: record.id,
      message_id: record.message_id,
      target_id: record.target_id,
      request_id: record.request_id,
      attempt_count: record.attempt_count,
      max_attempts: record.max_attempts,
      created_at: record.created_at,
      updated_at: nowIso,
      claim_id: record.claim_id,
      finalized_by: "sender" as const,
    }
    if (input.outcome === "delivered") {
      return {
        kind: "finalize",
        delivery: {
          ...base,
          status: "delivered",
          receipt: input.receipt,
        },
      }
    }
    if (input.outcome === "failed") {
      return {
        kind: "finalize",
        delivery: {
          ...base,
          status: "failed",
          error: input.error,
        },
      }
    }
    const unknownDelivery: SenderUnknownDelivery = {
      ...base,
      status: "unknown",
    }
    if (input.error !== undefined) {
      unknownDelivery.error = input.error
    }
    return {
      kind: "finalize",
      delivery: unknownDelivery,
    }
  }

  // Step 6: all other cases (pending, replaced claim_id, finalized by another claim or lease_expired).
  return {
    kind: "error",
    error: claimNotActive(
      `claim_id "${input.claim_id}" is not active for delivery "${record.id}"`,
    ),
  }
}
