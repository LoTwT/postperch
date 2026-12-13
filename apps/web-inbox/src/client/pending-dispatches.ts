import type { Delivery } from "../shared/types.js"

export const PENDING_DISPATCH_KEY_PREFIX =
  "postperch:web-inbox:pending-dispatch:v1:"

export interface StorageLike {
  readonly length: number
  key(index: number): string | null
  getItem(key: string): string | null
  setItem(key: string, value: string): void
  removeItem(key: string): void
}

export type PendingDispatchState = "in_flight" | "uncertain"

export interface PendingDispatchRecord {
  request_id: string
  message_id: string
  target_id: string
  created_at: string
  state: PendingDispatchState
  last_error?: string
}

export class PendingDispatchPersistenceError extends Error {
  constructor(message: string) {
    super(message)
    this.name = "PendingDispatchPersistenceError"
  }
}

export function pendingDispatchStorageKey(requestId: string): string {
  return `${PENDING_DISPATCH_KEY_PREFIX}${requestId}`
}

export function createUuid(): string {
  if (
    typeof globalThis.crypto !== "undefined" &&
    typeof globalThis.crypto.randomUUID === "function"
  ) {
    return globalThis.crypto.randomUUID()
  }
  const bytes = new Uint8Array(16)
  for (let i = 0; i < bytes.length; i += 1) {
    bytes[i] = Math.floor(Math.random() * 256)
  }
  const hex = [...bytes].map((b) => b.toString(16).padStart(2, "0")).join("")
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-4${hex.slice(13, 16)}-a${hex.slice(17, 20)}-${hex.slice(20, 32)}`
}

function isValidRecord(item: unknown): item is PendingDispatchRecord {
  if (typeof item !== "object" || item === null || Array.isArray(item)) {
    return false
  }
  const rec = item as Record<string, unknown>
  return (
    typeof rec.request_id === "string" &&
    rec.request_id.length > 0 &&
    typeof rec.message_id === "string" &&
    rec.message_id.length > 0 &&
    typeof rec.target_id === "string" &&
    rec.target_id.length > 0 &&
    typeof rec.created_at === "string" &&
    (rec.state === "in_flight" || rec.state === "uncertain")
  )
}

export function loadPendingDispatches(
  storage: StorageLike | undefined,
): PendingDispatchRecord[] {
  if (storage === undefined) {
    return []
  }
  const byId = new Map<string, PendingDispatchRecord>()
  try {
    const keys: string[] = []
    for (let i = 0; i < storage.length; i += 1) {
      const k = storage.key(i)
      if (k !== null && k.startsWith(PENDING_DISPATCH_KEY_PREFIX)) {
        keys.push(k)
      }
    }
    for (const k of keys) {
      const raw = storage.getItem(k)
      if (raw === null || raw.length === 0) {
        continue
      }
      try {
        const parsed: unknown = JSON.parse(raw)
        if (isValidRecord(parsed)) {
          byId.set(parsed.request_id, parsed)
        }
      } catch {
        // Ignore corrupted individual record without affecting other keys.
      }
    }
  } catch {
    return []
  }

  return [...byId.values()].sort((a, b) => {
    if (a.created_at !== b.created_at) {
      return a.created_at.localeCompare(b.created_at)
    }
    return a.request_id.localeCompare(b.request_id)
  })
}

/**
 * Persists a single dispatch intent under its own `request_id`-scoped key so
 * concurrent tabs writing different UUIDs never overwrite each other.
 * Throws PendingDispatchPersistenceError if durable storage fails so callers
 * abort before sending POST /api/deliveries.
 */
export function upsertPendingDispatch(
  storage: StorageLike | undefined,
  record: PendingDispatchRecord,
): PendingDispatchRecord[] {
  if (storage === undefined) {
    throw new PendingDispatchPersistenceError(
      "本地存储不可用，无法保存外发恢复记录",
    )
  }
  const key = pendingDispatchStorageKey(record.request_id)
  try {
    storage.setItem(key, JSON.stringify(record))
  } catch (error) {
    throw new PendingDispatchPersistenceError(
      error instanceof Error
        ? `无法保存本地外发恢复记录（${error.message}）`
        : "无法保存本地外发恢复记录",
    )
  }
  return loadPendingDispatches(storage)
}

export function hasPendingDispatch(
  storage: StorageLike | undefined,
  requestId: string,
): boolean {
  if (storage === undefined) {
    return false
  }
  try {
    return storage.getItem(pendingDispatchStorageKey(requestId)) !== null
  } catch {
    return false
  }
}

/**
 * Best-effort status update for an already-persisted record (used after a
 * network/5xx error so we do not mask the original transport outcome).
 * Will NOT resurrect a record that was already reconciled or manually cleared
 * while the request was in flight.
 */
export function markPendingDispatchUncertainIfPresent(
  storage: StorageLike | undefined,
  record: PendingDispatchRecord,
): { persisted: boolean; records: PendingDispatchRecord[] } {
  if (storage === undefined) {
    return { persisted: false, records: [] }
  }
  const key = pendingDispatchStorageKey(record.request_id)
  let exists = true
  try {
    exists = storage.getItem(key) !== null
  } catch {
    // If storage read fails transiently, assume the original in_flight key is still present.
    exists = true
  }
  if (!exists) {
    return { persisted: false, records: loadPendingDispatches(storage) }
  }
  try {
    storage.setItem(key, JSON.stringify(record))
  } catch {
    // Original in_flight key remains persisted in storage for recovery.
  }
  return { persisted: true, records: loadPendingDispatches(storage) }
}

/**
 * Best-effort status update for an already-persisted record (used after a
 * network/5xx error so we do not mask the original transport outcome).
 */
export function tryUpdatePendingDispatch(
  storage: StorageLike | undefined,
  record: PendingDispatchRecord,
): PendingDispatchRecord[] {
  return markPendingDispatchUncertainIfPresent(storage, record).records
}

export function removePendingDispatch(
  storage: StorageLike | undefined,
  requestId: string,
): PendingDispatchRecord[] {
  if (storage !== undefined) {
    try {
      storage.removeItem(pendingDispatchStorageKey(requestId))
    } catch {
      // Ignore storage removal errors.
    }
  }
  return loadPendingDispatches(storage)
}

export function reconcilePendingDispatches(
  storage: StorageLike | undefined,
  messageId: string,
  deliveries: readonly Delivery[],
): {
  matchedRequestIds: string[]
  matchedDeliveries: Delivery[]
  remainingForMessage: PendingDispatchRecord[]
  allRemaining: PendingDispatchRecord[]
} {
  const existing = loadPendingDispatches(storage)
  const deliveryByRequestId = new Map(deliveries.map((d) => [d.request_id, d]))
  const matchedRequestIds: string[] = []
  const matchedDeliveries: Delivery[] = []

  for (const record of existing) {
    if (record.message_id === messageId) {
      const matched = deliveryByRequestId.get(record.request_id)
      if (matched !== undefined) {
        matchedRequestIds.push(record.request_id)
        matchedDeliveries.push(matched)
        removePendingDispatch(storage, record.request_id)
      }
    }
  }

  const allRemaining = loadPendingDispatches(storage)
  return {
    matchedRequestIds,
    matchedDeliveries,
    remainingForMessage: allRemaining.filter((r) => r.message_id === messageId),
    allRemaining,
  }
}

export function reconcilePendingDispatchesFromDeliveries(
  storage: StorageLike | undefined,
  deliveries: readonly Delivery[],
): {
  matchedRequestIds: string[]
  matchedDeliveries: Delivery[]
  allRemaining: PendingDispatchRecord[]
} {
  const existing = loadPendingDispatches(storage)
  if (existing.length === 0 || deliveries.length === 0) {
    return {
      matchedRequestIds: [],
      matchedDeliveries: [],
      allRemaining: existing,
    }
  }
  const deliveryByKey = new Map(
    deliveries.map((d) => [`${d.message_id}\0${d.request_id}`, d]),
  )
  const matchedRequestIds: string[] = []
  const matchedDeliveries: Delivery[] = []

  for (const record of existing) {
    const matched = deliveryByKey.get(
      `${record.message_id}\0${record.request_id}`,
    )
    if (matched !== undefined) {
      matchedRequestIds.push(record.request_id)
      matchedDeliveries.push(matched)
      removePendingDispatch(storage, record.request_id)
    }
  }

  return {
    matchedRequestIds,
    matchedDeliveries,
    allRemaining:
      matchedRequestIds.length > 0 ? loadPendingDispatches(storage) : existing,
  }
}
