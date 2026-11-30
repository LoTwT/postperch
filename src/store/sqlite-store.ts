import { mkdirSync } from "node:fs"
import { dirname } from "node:path"
import { DatabaseSync } from "node:sqlite"
import {
  type Clock,
  formatUtcRfc3339,
  parseTimestampMs,
  systemClock,
} from "../domain/clock.js"
import {
  type PostPerchConfig,
  resolveTargetIdempotency,
} from "../domain/config.js"
import { conflict, notFound, type PostPerchError } from "../domain/errors.js"
import { type IdGenerator, randomIdGenerator } from "../domain/id.js"
import {
  evaluateReportDelivery,
  isLeaseExpired,
  settleExpiredClaimedDelivery,
} from "../domain/settlement.js"
import type {
  ClaimDeliveryInput,
  ClaimDeliveryOutput,
  ClaimedDelivery,
  ContentType,
  CreateDeliveryInput,
  CreateDeliveryOutput,
  Delivery,
  DeliveryError,
  GetMessageInput,
  GetMessageOutput,
  JsonObject,
  Message,
  PendingDelivery,
  ReportDeliveryInput,
  ReportDeliveryOutput,
  SubmitMessageInput,
  SubmitMessageOutput,
} from "../domain/types.js"
import type { PostPerchStore } from "./interface.js"

interface MessageRow {
  id: string
  source_id: string
  external_id: string
  kind: string
  title: string
  content: string
  content_type: string
  received_at: string
  occurred_at: string | null
  original_url: string | null
  metadata_json: string | null
}

interface DeliveryRow {
  id: string
  message_id: string
  target_id: string
  request_id: string
  status: string
  created_at: string
  updated_at: string
  claim_id: string | null
  lease_expires_at: string | null
  finalized_by: string | null
  receipt_json: string | null
  error_json: string | null
}

export interface SqliteStoreOptions {
  dbPath: string
  config: PostPerchConfig
  clock?: Clock
  idGenerator?: IdGenerator
  busyTimeoutMs?: number
}

const SCHEMA_SQL = `
CREATE TABLE IF NOT EXISTS messages (
  id TEXT PRIMARY KEY,
  source_id TEXT NOT NULL,
  external_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  title TEXT NOT NULL,
  content TEXT NOT NULL,
  content_type TEXT NOT NULL,
  received_at TEXT NOT NULL,
  occurred_at TEXT,
  original_url TEXT,
  metadata_json TEXT,
  UNIQUE(source_id, external_id)
);

CREATE TABLE IF NOT EXISTS deliveries (
  id TEXT PRIMARY KEY,
  message_id TEXT NOT NULL REFERENCES messages(id),
  target_id TEXT NOT NULL,
  request_id TEXT NOT NULL UNIQUE,
  status TEXT NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  claim_id TEXT,
  lease_expires_at TEXT,
  finalized_by TEXT,
  receipt_json TEXT,
  error_json TEXT
);

CREATE INDEX IF NOT EXISTS idx_deliveries_message_order
  ON deliveries (message_id, created_at ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_deliveries_target_status_order
  ON deliveries (target_id, status, created_at ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_deliveries_claimed_expiry
  ON deliveries (status, lease_expires_at);
`

function rowToMessage(row: MessageRow): Message {
  const message: Message = {
    id: row.id,
    source_id: row.source_id,
    external_id: row.external_id,
    kind: row.kind,
    title: row.title,
    content: row.content,
    content_type: row.content_type as ContentType,
    received_at: row.received_at,
  }
  if (row.occurred_at !== null) {
    message.occurred_at = row.occurred_at
  }
  if (row.original_url !== null) {
    message.original_url = row.original_url
  }
  if (row.metadata_json !== null) {
    message.metadata = JSON.parse(row.metadata_json) as JsonObject
  }
  return message
}

function rowToDelivery(row: DeliveryRow): Delivery {
  const base = {
    id: row.id,
    message_id: row.message_id,
    target_id: row.target_id,
    request_id: row.request_id,
    created_at: row.created_at,
    updated_at: row.updated_at,
  }

  switch (row.status) {
    case "pending":
      return { ...base, status: "pending" }
    case "claimed": {
      if (row.claim_id === null || row.lease_expires_at === null) {
        throw new Error(
          `Corrupt claimed delivery "${row.id}": missing claim_id or lease_expires_at`,
        )
      }
      return {
        ...base,
        status: "claimed",
        claim_id: row.claim_id,
        lease_expires_at: row.lease_expires_at,
      }
    }
    case "delivered": {
      if (row.claim_id === null || row.receipt_json === null) {
        throw new Error(
          `Corrupt delivered delivery "${row.id}": missing claim_id or receipt`,
        )
      }
      return {
        ...base,
        status: "delivered",
        claim_id: row.claim_id,
        finalized_by: "sender",
        receipt: JSON.parse(row.receipt_json) as JsonObject,
      }
    }
    case "failed": {
      if (row.claim_id === null || row.error_json === null) {
        throw new Error(
          `Corrupt failed delivery "${row.id}": missing claim_id or error`,
        )
      }
      return {
        ...base,
        status: "failed",
        claim_id: row.claim_id,
        finalized_by: "sender",
        error: JSON.parse(row.error_json) as DeliveryError,
      }
    }
    case "unknown": {
      if (row.claim_id === null) {
        throw new Error(
          `Corrupt unknown delivery "${row.id}": missing claim_id`,
        )
      }
      if (row.finalized_by === "lease_expired") {
        if (row.lease_expires_at === null || row.error_json === null) {
          throw new Error(
            `Corrupt lease_expired delivery "${row.id}": missing lease_expires_at or error`,
          )
        }
        return {
          ...base,
          status: "unknown",
          claim_id: row.claim_id,
          lease_expires_at: row.lease_expires_at,
          finalized_by: "lease_expired",
          error: JSON.parse(row.error_json) as DeliveryError,
        }
      }
      const delivery: Delivery = {
        ...base,
        status: "unknown",
        claim_id: row.claim_id,
        finalized_by: "sender",
      }
      if (row.error_json !== null) {
        delivery.error = JSON.parse(row.error_json) as DeliveryError
      }
      return delivery
    }
    default:
      throw new Error(`Unknown delivery status "${row.status}"`)
  }
}

function compareDeliveriesByOrder(a: Delivery, b: Delivery): number {
  const timeDiff =
    parseTimestampMs(a.created_at) - parseTimestampMs(b.created_at)
  if (timeDiff !== 0) {
    return timeDiff
  }
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}

export class SqliteStore implements PostPerchStore {
  private readonly db: DatabaseSync
  private readonly config: PostPerchConfig
  private readonly clock: Clock
  private readonly idGenerator: IdGenerator

  constructor(options: SqliteStoreOptions) {
    if (options.dbPath !== ":memory:") {
      mkdirSync(dirname(options.dbPath), { recursive: true })
    }
    this.config = options.config
    this.clock = options.clock ?? systemClock
    this.idGenerator = options.idGenerator ?? randomIdGenerator
    this.db = new DatabaseSync(options.dbPath)

    const busyTimeoutMs = options.busyTimeoutMs ?? 5000
    this.db.exec(`PRAGMA busy_timeout = ${busyTimeoutMs};`)
    if (options.dbPath !== ":memory:") {
      this.db.exec("PRAGMA journal_mode = WAL;")
    }
    this.db.exec("PRAGMA synchronous = FULL;")
    this.db.exec("PRAGMA foreign_keys = ON;")
    this.db.exec(SCHEMA_SQL)
  }

  private runImmediateTransaction<T>(fn: () => T): T {
    this.db.exec("BEGIN IMMEDIATE")
    try {
      const result = fn()
      this.db.exec("COMMIT")
      return result
    } catch (error) {
      if (this.db.isTransaction) {
        this.db.exec("ROLLBACK")
      }
      throw error
    }
  }

  private persistDeliveryState(delivery: Delivery): void {
    const claimId = "claim_id" in delivery ? delivery.claim_id : null
    const leaseExpiresAt =
      "lease_expires_at" in delivery ? delivery.lease_expires_at : null
    const finalizedBy =
      "finalized_by" in delivery ? delivery.finalized_by : null
    const receiptJson =
      "receipt" in delivery ? JSON.stringify(delivery.receipt) : null
    const errorJson =
      "error" in delivery && delivery.error !== undefined
        ? JSON.stringify(delivery.error)
        : null

    this.db
      .prepare(
        `UPDATE deliveries
         SET status = ?,
             updated_at = ?,
             claim_id = ?,
             lease_expires_at = ?,
             finalized_by = ?,
             receipt_json = ?,
             error_json = ?
         WHERE id = ?`,
      )
      .run(
        delivery.status,
        delivery.updated_at,
        claimId,
        leaseExpiresAt,
        finalizedBy,
        receiptJson,
        errorJson,
        delivery.id,
      )
  }

  private settleExpiredRows(rows: DeliveryRow[], now: Date): number {
    const nowMs = now.getTime()
    const nowIso = formatUtcRfc3339(now)
    let settledCount = 0

    for (const row of rows) {
      if (row.status !== "claimed") {
        continue
      }
      const claimed = rowToDelivery(row) as ClaimedDelivery
      if (!isLeaseExpired(claimed.lease_expires_at, nowMs)) {
        continue
      }
      const idempotency = resolveTargetIdempotency(
        this.config,
        claimed.target_id,
      )
      const settled = settleExpiredClaimedDelivery(claimed, nowIso, idempotency)
      this.persistDeliveryState(settled)
      settledCount += 1
    }

    return settledCount
  }

  recoverExpiredLeases(): number {
    return this.runImmediateTransaction(() => {
      const now = this.clock.now()
      const rows = this.db
        .prepare("SELECT * FROM deliveries WHERE status = 'claimed'")
        .all() as unknown as DeliveryRow[]
      return this.settleExpiredRows(rows, now)
    })
  }

  submitMessage(input: SubmitMessageInput): SubmitMessageOutput {
    return this.runImmediateTransaction(() => {
      const existing = this.db
        .prepare(
          "SELECT * FROM messages WHERE source_id = ? AND external_id = ?",
        )
        .get(input.source_id, input.external_id) as unknown as
        | MessageRow
        | undefined

      if (existing !== undefined) {
        return {
          message: rowToMessage(existing),
          deduplicated: true,
        }
      }

      const id = this.idGenerator.nextId()
      const receivedAt = formatUtcRfc3339(this.clock.now())
      const metadataJson =
        input.metadata === undefined ? null : JSON.stringify(input.metadata)

      this.db
        .prepare(
          `INSERT INTO messages (
            id, source_id, external_id, kind, title, content, content_type,
            received_at, occurred_at, original_url, metadata_json
          ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
        )
        .run(
          id,
          input.source_id,
          input.external_id,
          input.kind,
          input.title,
          input.content,
          input.content_type,
          receivedAt,
          input.occurred_at ?? null,
          input.original_url ?? null,
          metadataJson,
        )

      const message: Message = {
        id,
        source_id: input.source_id,
        external_id: input.external_id,
        kind: input.kind,
        title: input.title,
        content: input.content,
        content_type: input.content_type,
        received_at: receivedAt,
      }
      if (input.occurred_at !== undefined) {
        message.occurred_at = input.occurred_at
      }
      if (input.original_url !== undefined) {
        message.original_url = input.original_url
      }
      if (input.metadata !== undefined) {
        message.metadata = input.metadata
      }

      return {
        message,
        deduplicated: false,
      }
    })
  }

  getMessage(input: GetMessageInput): GetMessageOutput {
    return this.runImmediateTransaction(() => {
      const messageRow = this.db
        .prepare("SELECT * FROM messages WHERE id = ?")
        .get(input.message_id) as unknown as MessageRow | undefined

      if (messageRow === undefined) {
        throw notFound(`Message "${input.message_id}" not found`)
      }

      const now = this.clock.now()
      const claimedRows = this.db
        .prepare(
          "SELECT * FROM deliveries WHERE message_id = ? AND status = 'claimed'",
        )
        .all(input.message_id) as unknown as DeliveryRow[]
      this.settleExpiredRows(claimedRows, now)

      const deliveryRows = this.db
        .prepare(
          "SELECT * FROM deliveries WHERE message_id = ? ORDER BY created_at ASC, id ASC",
        )
        .all(input.message_id) as unknown as DeliveryRow[]

      const deliveries = deliveryRows
        .map((row) => rowToDelivery(row))
        .toSorted(compareDeliveriesByOrder)

      return {
        message: rowToMessage(messageRow),
        deliveries,
      }
    })
  }

  createDelivery(input: CreateDeliveryInput): CreateDeliveryOutput {
    return this.runImmediateTransaction(() => {
      const existingRow = this.db
        .prepare("SELECT * FROM deliveries WHERE request_id = ?")
        .get(input.request_id) as unknown as DeliveryRow | undefined

      if (existingRow !== undefined) {
        if (
          existingRow.message_id !== input.message_id ||
          existingRow.target_id !== input.target_id
        ) {
          throw conflict(
            `request_id "${input.request_id}" already exists with a different message_id or target_id`,
          )
        }

        const now = this.clock.now()
        const existing = rowToDelivery(existingRow)
        if (
          existing.status === "claimed" &&
          isLeaseExpired(existing.lease_expires_at, now.getTime())
        ) {
          const idempotency = resolveTargetIdempotency(
            this.config,
            existing.target_id,
          )
          const settled = settleExpiredClaimedDelivery(
            existing,
            formatUtcRfc3339(now),
            idempotency,
          )
          this.persistDeliveryState(settled)
          return {
            delivery: settled,
            deduplicated: true,
          }
        }

        return {
          delivery: existing,
          deduplicated: true,
        }
      }

      const messageExists = this.db
        .prepare("SELECT 1 FROM messages WHERE id = ?")
        .get(input.message_id)
      if (messageExists === undefined) {
        throw notFound(`Message "${input.message_id}" not found`)
      }

      const nowIso = formatUtcRfc3339(this.clock.now())
      const delivery: PendingDelivery = {
        id: this.idGenerator.nextId(),
        message_id: input.message_id,
        target_id: input.target_id,
        request_id: input.request_id,
        status: "pending",
        created_at: nowIso,
        updated_at: nowIso,
      }

      this.db
        .prepare(
          `INSERT INTO deliveries (
            id, message_id, target_id, request_id, status, created_at, updated_at
          ) VALUES (?, ?, ?, ?, ?, ?, ?)`,
        )
        .run(
          delivery.id,
          delivery.message_id,
          delivery.target_id,
          delivery.request_id,
          delivery.status,
          delivery.created_at,
          delivery.updated_at,
        )

      return {
        delivery,
        deduplicated: false,
      }
    })
  }

  claimDelivery(input: ClaimDeliveryInput): ClaimDeliveryOutput {
    return this.runImmediateTransaction(() => {
      const now = this.clock.now()
      const nowIso = formatUtcRfc3339(now)
      const leaseExpiresAt = formatUtcRfc3339(
        new Date(now.getTime() + this.config.leaseTtlMs),
      )

      const claimedRows = this.db
        .prepare(
          "SELECT * FROM deliveries WHERE target_id = ? AND status = 'claimed'",
        )
        .all(input.target_id) as unknown as DeliveryRow[]
      this.settleExpiredRows(claimedRows, now)

      const pendingRows = this.db
        .prepare(
          "SELECT * FROM deliveries WHERE target_id = ? AND status = 'pending' ORDER BY created_at ASC, id ASC",
        )
        .all(input.target_id) as unknown as DeliveryRow[]

      if (pendingRows.length === 0) {
        return {
          delivery: null,
          message: null,
        }
      }

      const pendingDeliveries = pendingRows
        .map((row) => rowToDelivery(row) as PendingDelivery)
        .toSorted(compareDeliveriesByOrder)
      const chosen = pendingDeliveries[0]
      if (chosen === undefined) {
        return {
          delivery: null,
          message: null,
        }
      }

      const claimed: ClaimedDelivery = {
        id: chosen.id,
        message_id: chosen.message_id,
        target_id: chosen.target_id,
        request_id: chosen.request_id,
        status: "claimed",
        created_at: chosen.created_at,
        updated_at: nowIso,
        claim_id: this.idGenerator.nextId(),
        lease_expires_at: leaseExpiresAt,
      }
      this.persistDeliveryState(claimed)

      const messageRow = this.db
        .prepare("SELECT * FROM messages WHERE id = ?")
        .get(claimed.message_id) as unknown as MessageRow | undefined
      if (messageRow === undefined) {
        throw new Error(
          `Corrupt delivery "${claimed.id}": message "${claimed.message_id}" missing`,
        )
      }

      return {
        delivery: claimed,
        message: rowToMessage(messageRow),
      }
    })
  }

  reportDelivery(input: ReportDeliveryInput): ReportDeliveryOutput {
    const outcome = this.runImmediateTransaction<
      { ok: true; delivery: Delivery } | { ok: false; error: PostPerchError }
    >(() => {
      const row = this.db
        .prepare("SELECT * FROM deliveries WHERE id = ?")
        .get(input.delivery_id) as unknown as DeliveryRow | undefined

      if (row === undefined) {
        return {
          ok: false,
          error: notFound(`Delivery "${input.delivery_id}" not found`),
        }
      }

      const record = rowToDelivery(row)
      const targetIdempotency = resolveTargetIdempotency(
        this.config,
        record.target_id,
      )
      const decision = evaluateReportDelivery(
        record,
        input,
        this.clock.now(),
        targetIdempotency,
      )

      switch (decision.kind) {
        case "idempotent":
          return { ok: true, delivery: decision.delivery }
        case "finalize":
          this.persistDeliveryState(decision.delivery)
          return { ok: true, delivery: decision.delivery }
        case "settle_and_reject":
          // Commit the expired-lease settlement before surfacing claim_not_active.
          this.persistDeliveryState(decision.settled)
          return { ok: false, error: decision.error }
        case "error":
          return { ok: false, error: decision.error }
      }
    })

    if (!outcome.ok) {
      throw outcome.error
    }
    return { delivery: outcome.delivery }
  }

  close(): void {
    this.db.close()
  }
}
