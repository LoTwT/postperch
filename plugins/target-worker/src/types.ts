export type JsonObject = Record<string, unknown>

export type TargetIdempotency = "delivery_id" | "unknown"

export interface DeliveryError {
  code: string
  message: string
  details?: unknown
  [key: string]: unknown
}

export interface ClaimedDelivery {
  id: string
  message_id: string
  target_id: string
  request_id: string
  status: "claimed"
  attempt_count: number
  max_attempts: number
  created_at: string
  updated_at: string
  claim_id: string
  lease_expires_at: string
}

export interface PostPerchMessage {
  id: string
  source_id: string
  external_id: string
  kind: string
  title: string
  content: string
  content_type: "text/plain" | "text/markdown" | "text/html"
  received_at: string
  occurred_at?: string
  original_url?: string
  metadata?: JsonObject
  read_status: "unread" | "read"
  read_at?: string
  triage_status: "untriaged" | "triaged" | "archived" | "dismissed"
  labels: string[]
  summary?: string
  triaged_by?: "human" | "agent"
  triaged_at?: string
}

export type DeliveryClaimResult =
  | { delivery: ClaimedDelivery; message: PostPerchMessage }
  | { delivery: null; message: null }

export type DeliverOutcome =
  | { kind: "delivered"; receipt: JsonObject }
  | { kind: "failed"; error: DeliveryError }
  | { kind: "unknown"; error?: DeliveryError }
  | { kind: "abandon"; reason: string }

export type DeliverHandler = (
  delivery: ClaimedDelivery,
  message: PostPerchMessage,
  signal: AbortSignal,
) => Promise<DeliverOutcome>

export interface WorkerLogRecord {
  level: "info" | "warn" | "error"
  event: string
  [key: string]: unknown
}

export type WorkerLogger = (record: WorkerLogRecord) => void

export interface TargetWorkerOptions {
  postperchUrl: string
  targetId: string
  leaseTtlMs: number
  sendTimeoutMs: number
  deliver: DeliverHandler
  clientName?: string
  clientVersion?: string
  fallbackPollIntervalMs?: number
  reconnectBaseDelayMs?: number
  reconnectMaxDelayMs?: number
  shutdownGraceMs?: number
  logger?: WorkerLogger
  onFatalError?: (error: Error) => void
}

const DURATION_PATTERN = /^(\d+(?:\.\d+)?)(ms|s|m|h)$/
const INTEGER_MS_PATTERN = /^\d+$/

const DURATION_MULTIPLIERS: Record<string, number> = {
  ms: 1,
  s: 1000,
  m: 60_000,
  h: 3_600_000,
}

export function parseDurationMs(
  raw: number | string,
  fieldName = "duration",
  allowZero = false,
): number {
  if (typeof raw === "number") {
    if (
      !Number.isFinite(raw) ||
      !Number.isInteger(raw) ||
      raw < 0 ||
      (!allowZero && raw === 0)
    ) {
      throw new Error(
        `Invalid ${fieldName}: must be a ${allowZero ? "non-negative" : "positive"} integer (ms)`,
      )
    }
    return raw
  }
  const trimmed = raw.trim()
  if (INTEGER_MS_PATTERN.test(trimmed)) {
    const ms = Number(trimmed)
    if (!Number.isSafeInteger(ms) || (!allowZero && ms === 0)) {
      throw new Error(
        `Invalid ${fieldName} "${raw}": must be a ${allowZero ? "non-negative" : "positive"} integer (ms)`,
      )
    }
    return ms
  }
  const match = DURATION_PATTERN.exec(trimmed)
  if (!match) {
    throw new Error(
      `Invalid ${fieldName} "${raw}": expected duration like "30s", "500ms", or integer milliseconds`,
    )
  }
  const amount = Number(match[1])
  const unit = match[2]
  const multiplier = unit === undefined ? undefined : DURATION_MULTIPLIERS[unit]
  if (
    !Number.isFinite(amount) ||
    amount < 0 ||
    (!allowZero && amount === 0) ||
    multiplier === undefined
  ) {
    throw new Error(`Invalid ${fieldName} "${raw}"`)
  }
  const ms = Math.round(amount * multiplier)
  if (!allowZero && ms <= 0) {
    throw new Error(`Invalid ${fieldName} "${raw}" rounds to 0ms`)
  }
  return ms
}

export function defaultStderrLogger(record: WorkerLogRecord): void {
  console.error(JSON.stringify({ ts: new Date().toISOString(), ...record }))
}
