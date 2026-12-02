import { mkdirSync } from "node:fs"
import { dirname } from "node:path"
import { DatabaseSync, type SQLInputValue } from "node:sqlite"
import {
  type Clock,
  formatUtcRfc3339,
  parseLowerBoundTimestampMs,
  parseTimestampMs,
  systemClock,
} from "../domain/clock.js"
import {
  type PostPerchConfig,
  resolveTargetIdempotency,
  resolveTargetMaxAttempts,
} from "../domain/config.js"
import { encodeKeysetCursor } from "../domain/cursor.js"
import { conflict, notFound, type PostPerchError } from "../domain/errors.js"
import {
  makeDeliveryClaimedEvent,
  makeDeliveryDeliveredEvent,
  makeDeliveryFailedEvent,
  makeDeliveryPendingEvent,
  makeDeliveryUnknownEvent,
  makeMessageReadChangedEvent,
  makeMessageReceivedEvent,
  makeMessageTriagedEvent,
  type ParsedResourceUri,
} from "../domain/events.js"
import { type IdGenerator, randomIdGenerator } from "../domain/id.js"
import { deepJsonEqual } from "../domain/json.js"
import {
  evaluateDeliveryReport,
  isLeaseExpired,
  settleExpiredClaimedDelivery,
} from "../domain/settlement.js"
import type {
  ClaimedDelivery,
  ContentType,
  Delivery,
  DeliveryClaimInput,
  DeliveryClaimOutput,
  DeliveryCreateInput,
  DeliveryCreateOutput,
  DeliveryError,
  DeliveryGetInput,
  DeliveryGetOutput,
  DeliveryListInput,
  DeliveryListOutput,
  DeliveryReportInput,
  DeliveryReportOutput,
  DomainEvent,
  EventListInput,
  EventListOutput,
  EventType,
  JsonObject,
  Message,
  MessageCreateInput,
  MessageCreateOutput,
  MessageGetInput,
  MessageGetOutput,
  MessageListInput,
  MessageListOutput,
  MessageSetReadInput,
  MessageSetReadOutput,
  MessageTriageInput,
  MessageTriageOutput,
  NewDomainEvent,
  PendingDelivery,
  ReadStatus,
  TriageActor,
  TriageStatus,
} from "../domain/types.js"
import type {
  PostPerchStore,
  ResourceWatermark,
  StoreCommitListener,
} from "./interface.js"

export const CURRENT_SCHEMA_VERSION = 1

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
  read_status: string
  read_at: string | null
  triage_status: string
  labels_json: string
  summary: string | null
  triaged_by: string | null
  triaged_at: string | null
}

interface DeliveryRow {
  id: string
  message_id: string
  target_id: string
  request_id: string
  status: string
  attempt_count: number
  max_attempts: number
  created_at: string
  updated_at: string
  claim_id: string | null
  lease_expires_at: string | null
  finalized_by: string | null
  receipt_json: string | null
  error_json: string | null
}

interface EventRow {
  seq: number
  type: string
  recorded_at: string
  entity_id: string
  source_id: string
  target_id: string | null
  payload_json: string
}

interface TxTracker {
  events: DomainEvent[]
  deliveryStateChanged: boolean
}

export interface SqliteStoreOptions {
  dbPath: string
  config: PostPerchConfig
  clock?: Clock
  idGenerator?: IdGenerator
  busyTimeoutMs?: number
}

const V2_TABLES_AND_INDEXES_SQL = `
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
  read_status TEXT NOT NULL DEFAULT 'unread',
  read_at TEXT,
  triage_status TEXT NOT NULL DEFAULT 'untriaged',
  labels_json TEXT NOT NULL DEFAULT '[]',
  summary TEXT,
  triaged_by TEXT,
  triaged_at TEXT,
  UNIQUE(source_id, external_id)
);

CREATE TABLE IF NOT EXISTS deliveries (
  id TEXT PRIMARY KEY,
  message_id TEXT NOT NULL REFERENCES messages(id),
  target_id TEXT NOT NULL,
  request_id TEXT NOT NULL UNIQUE,
  status TEXT NOT NULL,
  attempt_count INTEGER NOT NULL DEFAULT 0,
  max_attempts INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  claim_id TEXT,
  lease_expires_at TEXT,
  finalized_by TEXT,
  receipt_json TEXT,
  error_json TEXT
);

CREATE TABLE IF NOT EXISTS events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  type TEXT NOT NULL,
  recorded_at TEXT NOT NULL,
  entity_id TEXT NOT NULL,
  source_id TEXT NOT NULL,
  target_id TEXT,
  payload_json TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_messages_received_order
  ON messages (received_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_deliveries_message_order
  ON deliveries (message_id, created_at ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_deliveries_created_desc
  ON deliveries (created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_deliveries_target_status_order
  ON deliveries (target_id, status, updated_at ASC, created_at ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_deliveries_claimed_expiry
  ON deliveries (status, lease_expires_at);

CREATE INDEX IF NOT EXISTS idx_events_type_seq
  ON events (type, seq ASC);

CREATE INDEX IF NOT EXISTS idx_events_source_seq
  ON events (source_id, seq ASC);

CREATE INDEX IF NOT EXISTS idx_events_target_seq
  ON events (target_id, seq ASC);
`

const EVENTS_AND_V2_INDEXES_SQL = `
CREATE TABLE IF NOT EXISTS events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  type TEXT NOT NULL,
  recorded_at TEXT NOT NULL,
  entity_id TEXT NOT NULL,
  source_id TEXT NOT NULL,
  target_id TEXT,
  payload_json TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_messages_received_order
  ON messages (received_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_deliveries_created_desc
  ON deliveries (created_at DESC, id DESC);

DROP INDEX IF EXISTS idx_deliveries_target_status_order;
CREATE INDEX IF NOT EXISTS idx_deliveries_target_status_order
  ON deliveries (target_id, status, updated_at ASC, created_at ASC, id ASC);

CREATE INDEX IF NOT EXISTS idx_events_type_seq
  ON events (type, seq ASC);

CREATE INDEX IF NOT EXISTS idx_events_source_seq
  ON events (source_id, seq ASC);

CREATE INDEX IF NOT EXISTS idx_events_target_seq
  ON events (target_id, seq ASC);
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
    read_status: row.read_status as ReadStatus,
    triage_status: row.triage_status as TriageStatus,
    labels: JSON.parse(row.labels_json) as string[],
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
  if (row.read_at !== null) {
    message.read_at = row.read_at
  }
  if (row.summary !== null) {
    message.summary = row.summary
  }
  if (row.triaged_by !== null) {
    message.triaged_by = row.triaged_by as TriageActor
  }
  if (row.triaged_at !== null) {
    message.triaged_at = row.triaged_at
  }
  return message
}

function rowToDelivery(row: DeliveryRow): Delivery {
  const base = {
    id: row.id,
    message_id: row.message_id,
    target_id: row.target_id,
    request_id: row.request_id,
    attempt_count: row.attempt_count,
    max_attempts: row.max_attempts,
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

function rowToEvent(row: EventRow): DomainEvent {
  const event: DomainEvent = {
    seq: row.seq,
    type: row.type as EventType,
    recorded_at: row.recorded_at,
    entity_id: row.entity_id,
    source_id: row.source_id,
    payload: JSON.parse(row.payload_json) as JsonObject,
  }
  if (row.target_id !== null) {
    event.target_id = row.target_id
  }
  return event
}

function compareDeliveriesByCreatedAsc(a: Delivery, b: Delivery): number {
  const timeDiff =
    parseTimestampMs(a.created_at) - parseTimestampMs(b.created_at)
  if (timeDiff !== 0) {
    return timeDiff
  }
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}

function compareDeliveriesForClaim(
  a: PendingDelivery,
  b: PendingDelivery,
): number {
  const updatedDiff =
    parseTimestampMs(a.updated_at) - parseTimestampMs(b.updated_at)
  if (updatedDiff !== 0) {
    return updatedDiff
  }
  return compareDeliveriesByCreatedAsc(a, b)
}

export class SqliteStore implements PostPerchStore {
  private readonly db: DatabaseSync
  private readonly config: PostPerchConfig
  readonly clock: Clock
  private readonly idGenerator: IdGenerator
  private commitListener: StoreCommitListener | undefined

  constructor(options: SqliteStoreOptions) {
    if (options.dbPath !== ":memory:") {
      mkdirSync(dirname(options.dbPath), { recursive: true })
    }
    this.config = options.config
    this.clock = options.clock ?? systemClock
    this.idGenerator = options.idGenerator ?? randomIdGenerator
    this.db = new DatabaseSync(options.dbPath)

    const busyTimeoutMs = Math.max(0, Math.trunc(options.busyTimeoutMs ?? 5000))
    this.db.exec(`PRAGMA busy_timeout = ${busyTimeoutMs};`)
    if (options.dbPath !== ":memory:") {
      this.db.exec("PRAGMA journal_mode = WAL;")
    }
    this.db.exec("PRAGMA synchronous = FULL;")
    this.db.exec("PRAGMA foreign_keys = ON;")

    this.initializeAndMigrateSchema()
  }

  setCommitListener(listener: StoreCommitListener | undefined): void {
    this.commitListener = listener
  }

  private getUserVersion(): number {
    const row = this.db.prepare("PRAGMA user_version").get() as
      | { user_version: number }
      | undefined
    return row?.user_version ?? 0
  }

  private getTableColumns(table: string): Set<string> {
    const rows = this.db.prepare(`PRAGMA table_info(${table})`).all() as Array<{
      name: string
    }>
    return new Set(rows.map((r) => r.name))
  }

  private initializeAndMigrateSchema(): void {
    this.db.exec("BEGIN IMMEDIATE")
    try {
      const version = this.getUserVersion()
      if (version > CURRENT_SCHEMA_VERSION) {
        throw new Error(
          `Unsupported database schema version ${version} (max supported: ${CURRENT_SCHEMA_VERSION})`,
        )
      }

      if (version === 0) {
        const hasMessages =
          this.db
            .prepare(
              "SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'messages'",
            )
            .get() !== undefined

        if (!hasMessages) {
          this.db.exec(V2_TABLES_AND_INDEXES_SQL)
        } else {
          // Migrate existing v0.1 database in-place within the write lock.
          const msgCols = this.getTableColumns("messages")
          if (!msgCols.has("read_status")) {
            this.db.exec(
              "ALTER TABLE messages ADD COLUMN read_status TEXT NOT NULL DEFAULT 'unread'",
            )
          }
          if (!msgCols.has("read_at")) {
            this.db.exec("ALTER TABLE messages ADD COLUMN read_at TEXT")
          }
          if (!msgCols.has("triage_status")) {
            this.db.exec(
              "ALTER TABLE messages ADD COLUMN triage_status TEXT NOT NULL DEFAULT 'untriaged'",
            )
          }
          if (!msgCols.has("labels_json")) {
            this.db.exec(
              "ALTER TABLE messages ADD COLUMN labels_json TEXT NOT NULL DEFAULT '[]'",
            )
          }
          if (!msgCols.has("summary")) {
            this.db.exec("ALTER TABLE messages ADD COLUMN summary TEXT")
          }
          if (!msgCols.has("triaged_by")) {
            this.db.exec("ALTER TABLE messages ADD COLUMN triaged_by TEXT")
          }
          if (!msgCols.has("triaged_at")) {
            this.db.exec("ALTER TABLE messages ADD COLUMN triaged_at TEXT")
          }

          const delCols = this.getTableColumns("deliveries")
          if (!delCols.has("attempt_count")) {
            this.db.exec(
              "ALTER TABLE deliveries ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0",
            )
          }
          if (!delCols.has("max_attempts")) {
            this.db.exec(
              "ALTER TABLE deliveries ADD COLUMN max_attempts INTEGER NOT NULL DEFAULT 1",
            )
          }

          this.db.exec(
            "UPDATE deliveries SET attempt_count = CASE WHEN status = 'pending' THEN 0 ELSE 1 END",
          )

          const targetRows = this.db
            .prepare("SELECT DISTINCT target_id FROM deliveries")
            .all() as Array<{ target_id: string }>
          const updateMax = this.db.prepare(
            "UPDATE deliveries SET max_attempts = ? WHERE target_id = ?",
          )
          for (const { target_id: targetId } of targetRows) {
            const maxAttempts = resolveTargetMaxAttempts(this.config, targetId)
            updateMax.run(maxAttempts, targetId)
          }

          this.db.exec(EVENTS_AND_V2_INDEXES_SQL)
        }

        this.db.exec(`PRAGMA user_version = ${CURRENT_SCHEMA_VERSION}`)
      }

      this.db.exec("COMMIT")
    } catch (error) {
      if (this.db.isTransaction) {
        this.db.exec("ROLLBACK")
      }
      throw error
    }
  }

  private runImmediateTransaction<T>(fn: (tx: TxTracker) => T): T {
    const tx: TxTracker = {
      events: [],
      deliveryStateChanged: false,
    }
    this.db.exec("BEGIN IMMEDIATE")
    let result: T
    try {
      result = fn(tx)
      this.db.exec("COMMIT")
    } catch (error) {
      if (this.db.isTransaction) {
        this.db.exec("ROLLBACK")
      }
      throw error
    }

    if (
      this.commitListener !== undefined &&
      (tx.events.length > 0 || tx.deliveryStateChanged)
    ) {
      this.commitListener({
        events: tx.events,
        deliveryStateChanged: tx.deliveryStateChanged,
      })
    }
    return result
  }

  private appendEvent(tx: TxTracker, event: NewDomainEvent): DomainEvent {
    const info = this.db
      .prepare(
        `INSERT INTO events (
          type, recorded_at, entity_id, source_id, target_id, payload_json
        ) VALUES (?, ?, ?, ?, ?, ?)`,
      )
      .run(
        event.type,
        event.recorded_at,
        event.entity_id,
        event.source_id,
        event.target_id ?? null,
        JSON.stringify(event.payload),
      )

    const seq = Number(info.lastInsertRowid)
    const persisted: DomainEvent = {
      seq,
      type: event.type,
      recorded_at: event.recorded_at,
      entity_id: event.entity_id,
      source_id: event.source_id,
      payload: event.payload,
    }
    if (event.target_id !== undefined) {
      persisted.target_id = event.target_id
    }
    tx.events.push(persisted)
    return persisted
  }

  private lookupMessageSourceId(messageId: string): string {
    const row = this.db
      .prepare("SELECT source_id FROM messages WHERE id = ?")
      .get(messageId) as { source_id: string } | undefined
    if (row === undefined) {
      throw new Error(`Corrupt reference: message "${messageId}" not found`)
    }
    return row.source_id
  }

  private persistDeliveryState(tx: TxTracker, delivery: Delivery): void {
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
             attempt_count = ?,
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
        delivery.attempt_count,
        delivery.updated_at,
        claimId,
        leaseExpiresAt,
        finalizedBy,
        receiptJson,
        errorJson,
        delivery.id,
      )
    tx.deliveryStateChanged = true
  }

  private emitSettledEvent(
    tx: TxTracker,
    settled: PendingDelivery | Extract<Delivery, { status: "unknown" }>,
    sourceId: string,
    nowIso: string,
  ): void {
    if (settled.status === "pending") {
      this.appendEvent(
        tx,
        makeDeliveryPendingEvent(settled, sourceId, "lease_expired", nowIso),
      )
    } else {
      this.appendEvent(tx, makeDeliveryUnknownEvent(settled, sourceId, nowIso))
    }
  }

  private settleExpiredRows(
    tx: TxTracker,
    rows: DeliveryRow[],
    now: Date,
  ): number {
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
      this.persistDeliveryState(tx, settled)
      const sourceId = this.lookupMessageSourceId(claimed.message_id)
      this.emitSettledEvent(tx, settled, sourceId, nowIso)
      settledCount += 1
    }

    return settledCount
  }

  recoverExpiredLeases(): number {
    return this.runImmediateTransaction((tx) => {
      const now = this.clock.now()
      const rows = this.db
        .prepare("SELECT * FROM deliveries WHERE status = 'claimed'")
        .all() as unknown as DeliveryRow[]
      return this.settleExpiredRows(tx, rows, now)
    })
  }

  getNextLeaseExpirationMs(): number | null {
    const rows = this.db
      .prepare(
        "SELECT lease_expires_at FROM deliveries WHERE status = 'claimed' AND lease_expires_at IS NOT NULL",
      )
      .all() as Array<{ lease_expires_at: string }>
    if (rows.length === 0) {
      return null
    }
    let earliest = Number.POSITIVE_INFINITY
    for (const row of rows) {
      const ms = parseTimestampMs(row.lease_expires_at)
      if (ms < earliest) {
        earliest = ms
      }
    }
    return Number.isFinite(earliest) ? earliest : null
  }

  getResourceWatermark(resource: ParsedResourceUri): ResourceWatermark {
    if (resource.kind === "events") {
      const row = this.db
        .prepare("SELECT COALESCE(MAX(seq), 0) AS latest_seq FROM events")
        .get() as { latest_seq: number }
      return { latest_seq: row.latest_seq }
    }
    if (resource.kind === "inbox") {
      const row = this.db
        .prepare(
          "SELECT COALESCE(MAX(seq), 0) AS latest_seq FROM events WHERE type LIKE 'message.%'",
        )
        .get() as { latest_seq: number }
      return { latest_seq: row.latest_seq }
    }
    const row = this.db
      .prepare(
        "SELECT COALESCE(MAX(seq), 0) AS latest_seq FROM events WHERE type = 'delivery.pending' AND target_id = ?",
      )
      .get(resource.targetId) as { latest_seq: number }
    return {
      target_id: resource.targetId,
      latest_seq: row.latest_seq,
    }
  }

  messageCreate(input: MessageCreateInput): MessageCreateOutput {
    return this.runImmediateTransaction((tx) => {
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
            received_at, occurred_at, original_url, metadata_json,
            read_status, read_at, triage_status, labels_json,
            summary, triaged_by, triaged_at
          ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'unread', NULL, 'untriaged', '[]', NULL, NULL, NULL)`,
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
        read_status: "unread",
        triage_status: "untriaged",
        labels: [],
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

      this.appendEvent(tx, makeMessageReceivedEvent(message))

      return {
        message,
        deduplicated: false,
      }
    })
  }

  messageGet(input: MessageGetInput): MessageGetOutput {
    return this.runImmediateTransaction((tx) => {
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
      this.settleExpiredRows(tx, claimedRows, now)

      const deliveryRows = this.db
        .prepare(
          "SELECT * FROM deliveries WHERE message_id = ? ORDER BY created_at ASC, id ASC",
        )
        .all(input.message_id) as unknown as DeliveryRow[]

      const deliveries = deliveryRows
        .map((row) => rowToDelivery(row))
        .toSorted(compareDeliveriesByCreatedAsc)

      return {
        message: rowToMessage(messageRow),
        deliveries,
      }
    })
  }

  messageList(input: MessageListInput): MessageListOutput {
    const conditions: string[] = []
    const params: SQLInputValue[] = []

    if (input.source_id !== undefined) {
      conditions.push("source_id = ?")
      params.push(input.source_id)
    }
    if (input.kind !== undefined) {
      conditions.push("kind = ?")
      params.push(input.kind)
    }
    if (input.read_status !== undefined) {
      conditions.push("read_status = ?")
      params.push(input.read_status)
    }
    if (input.triage_status !== undefined) {
      conditions.push("triage_status = ?")
      params.push(input.triage_status)
    }
    if (input.triaged_by !== undefined) {
      conditions.push("triaged_by = ?")
      params.push(input.triaged_by)
    }
    if (input.label !== undefined) {
      conditions.push(
        "EXISTS (SELECT 1 FROM json_each(messages.labels_json) WHERE json_each.value = ?)",
      )
      params.push(input.label)
    }
    if (input.received_after !== undefined) {
      const afterUtc = formatUtcRfc3339(
        new Date(parseLowerBoundTimestampMs(input.received_after)),
      )
      conditions.push("received_at >= ?")
      params.push(afterUtc)
    }
    if (input.received_before !== undefined) {
      const beforeUtc = formatUtcRfc3339(
        new Date(parseTimestampMs(input.received_before)),
      )
      conditions.push("received_at <= ?")
      params.push(beforeUtc)
    }
    if (input.cursor !== undefined) {
      const cursorTsUtc = formatUtcRfc3339(
        new Date(parseTimestampMs(input.cursor.ts)),
      )
      conditions.push("(received_at < ? OR (received_at = ? AND id < ?))")
      params.push(cursorTsUtc, cursorTsUtc, input.cursor.id)
    }

    const whereClause =
      conditions.length > 0 ? `WHERE ${conditions.join(" AND ")}` : ""
    const sql = `SELECT * FROM messages ${whereClause} ORDER BY received_at DESC, id DESC LIMIT ?`
    params.push(input.limit + 1)

    const rows = this.db.prepare(sql).all(...params) as unknown as MessageRow[]
    const hasMore = rows.length > input.limit
    const pageRows = hasMore ? rows.slice(0, input.limit) : rows
    const messages = pageRows.map((row) => rowToMessage(row))
    const last = messages.at(-1)
    const nextCursor =
      hasMore && last !== undefined
        ? encodeKeysetCursor("message", last.received_at, last.id)
        : null

    return {
      messages,
      next_cursor: nextCursor,
    }
  }

  messageSetRead(input: MessageSetReadInput): MessageSetReadOutput {
    return this.runImmediateTransaction((tx) => {
      const row = this.db
        .prepare("SELECT * FROM messages WHERE id = ?")
        .get(input.message_id) as unknown as MessageRow | undefined
      if (row === undefined) {
        throw notFound(`Message "${input.message_id}" not found`)
      }

      const current = rowToMessage(row)
      const targetStatus: ReadStatus = input.read ? "read" : "unread"
      if (current.read_status === targetStatus) {
        return { message: current }
      }

      const nowIso = formatUtcRfc3339(this.clock.now())
      const nextReadAt = targetStatus === "read" ? nowIso : null

      this.db
        .prepare(
          "UPDATE messages SET read_status = ?, read_at = ? WHERE id = ?",
        )
        .run(targetStatus, nextReadAt, current.id)

      const updated: Message = {
        ...current,
        read_status: targetStatus,
      }
      if (nextReadAt !== null) {
        updated.read_at = nextReadAt
      } else {
        delete updated.read_at
      }

      this.appendEvent(tx, makeMessageReadChangedEvent(updated, nowIso))
      return { message: updated }
    })
  }

  messageTriage(input: MessageTriageInput): MessageTriageOutput {
    return this.runImmediateTransaction((tx) => {
      const row = this.db
        .prepare("SELECT * FROM messages WHERE id = ?")
        .get(input.message_id) as unknown as MessageRow | undefined
      if (row === undefined) {
        throw notFound(`Message "${input.message_id}" not found`)
      }

      const current = rowToMessage(row)

      if (
        current.triaged_by === "human" &&
        current.triage_status !== "untriaged" &&
        input.actor === "agent" &&
        !input.override_human
      ) {
        throw conflict(
          `Message "${current.id}" was already triaged by human; pass override_human=true to override`,
        )
      }

      const nextLabels =
        input.labels === undefined ? current.labels : input.labels
      const nextSummary =
        input.summary.kind === "preserve"
          ? current.summary
          : input.summary.kind === "clear"
            ? undefined
            : input.summary.value

      // Idempotent no-op check prevents empty triage writes from emitting self-wakeup loops.
      if (
        current.triage_status === input.triage_status &&
        current.triaged_by === input.actor &&
        current.summary === nextSummary &&
        deepJsonEqual(current.labels, nextLabels)
      ) {
        return { message: current }
      }

      const nowIso = formatUtcRfc3339(this.clock.now())
      this.db
        .prepare(
          `UPDATE messages
           SET triage_status = ?,
               labels_json = ?,
               summary = ?,
               triaged_by = ?,
               triaged_at = ?
           WHERE id = ?`,
        )
        .run(
          input.triage_status,
          JSON.stringify(nextLabels),
          nextSummary ?? null,
          input.actor,
          nowIso,
          current.id,
        )

      const updated: Message = {
        ...current,
        triage_status: input.triage_status,
        labels: nextLabels,
        triaged_by: input.actor,
        triaged_at: nowIso,
      }
      if (nextSummary !== undefined) {
        updated.summary = nextSummary
      } else {
        delete updated.summary
      }

      this.appendEvent(tx, makeMessageTriagedEvent(updated, nowIso))
      return { message: updated }
    })
  }

  deliveryCreate(input: DeliveryCreateInput): DeliveryCreateOutput {
    return this.runImmediateTransaction((tx) => {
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
          const nowIso = formatUtcRfc3339(now)
          const idempotency = resolveTargetIdempotency(
            this.config,
            existing.target_id,
          )
          const settled = settleExpiredClaimedDelivery(
            existing,
            nowIso,
            idempotency,
          )
          this.persistDeliveryState(tx, settled)
          const sourceId = this.lookupMessageSourceId(existing.message_id)
          this.emitSettledEvent(tx, settled, sourceId, nowIso)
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

      const messageRow = this.db
        .prepare("SELECT source_id FROM messages WHERE id = ?")
        .get(input.message_id) as { source_id: string } | undefined
      if (messageRow === undefined) {
        throw notFound(`Message "${input.message_id}" not found`)
      }

      const nowIso = formatUtcRfc3339(this.clock.now())
      const maxAttempts = resolveTargetMaxAttempts(this.config, input.target_id)
      const delivery: PendingDelivery = {
        id: this.idGenerator.nextId(),
        message_id: input.message_id,
        target_id: input.target_id,
        request_id: input.request_id,
        status: "pending",
        attempt_count: 0,
        max_attempts: maxAttempts,
        created_at: nowIso,
        updated_at: nowIso,
      }

      this.db
        .prepare(
          `INSERT INTO deliveries (
            id, message_id, target_id, request_id, status,
            attempt_count, max_attempts, created_at, updated_at
          ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
        )
        .run(
          delivery.id,
          delivery.message_id,
          delivery.target_id,
          delivery.request_id,
          delivery.status,
          delivery.attempt_count,
          delivery.max_attempts,
          delivery.created_at,
          delivery.updated_at,
        )
      tx.deliveryStateChanged = true

      this.appendEvent(
        tx,
        makeDeliveryPendingEvent(
          delivery,
          messageRow.source_id,
          "created",
          nowIso,
        ),
      )

      return {
        delivery,
        deduplicated: false,
      }
    })
  }

  deliveryGet(input: DeliveryGetInput): DeliveryGetOutput {
    return this.runImmediateTransaction((tx) => {
      const row = this.db
        .prepare("SELECT * FROM deliveries WHERE id = ?")
        .get(input.delivery_id) as unknown as DeliveryRow | undefined
      if (row === undefined) {
        throw notFound(`Delivery "${input.delivery_id}" not found`)
      }

      const delivery = rowToDelivery(row)
      const now = this.clock.now()
      if (
        delivery.status === "claimed" &&
        isLeaseExpired(delivery.lease_expires_at, now.getTime())
      ) {
        const nowIso = formatUtcRfc3339(now)
        const idempotency = resolveTargetIdempotency(
          this.config,
          delivery.target_id,
        )
        const settled = settleExpiredClaimedDelivery(
          delivery,
          nowIso,
          idempotency,
        )
        this.persistDeliveryState(tx, settled)
        const sourceId = this.lookupMessageSourceId(delivery.message_id)
        this.emitSettledEvent(tx, settled, sourceId, nowIso)
        return { delivery: settled }
      }

      return { delivery }
    })
  }

  deliveryList(input: DeliveryListInput): DeliveryListOutput {
    return this.runImmediateTransaction((tx) => {
      // First settle expired claimed rows in the intersection of message_id and target_id.
      const settleConditions: string[] = ["status = 'claimed'"]
      const settleParams: SQLInputValue[] = []
      if (input.message_id !== undefined) {
        settleConditions.push("message_id = ?")
        settleParams.push(input.message_id)
      }
      if (input.target_id !== undefined) {
        settleConditions.push("target_id = ?")
        settleParams.push(input.target_id)
      }
      const claimedRows = this.db
        .prepare(
          `SELECT * FROM deliveries WHERE ${settleConditions.join(" AND ")}`,
        )
        .all(...settleParams) as unknown as DeliveryRow[]
      this.settleExpiredRows(tx, claimedRows, this.clock.now())

      // Now apply full query filters and keyset cursor pagination.
      const conditions: string[] = []
      const params: SQLInputValue[] = []
      if (input.message_id !== undefined) {
        conditions.push("message_id = ?")
        params.push(input.message_id)
      }
      if (input.target_id !== undefined) {
        conditions.push("target_id = ?")
        params.push(input.target_id)
      }
      if (input.status !== undefined) {
        conditions.push("status = ?")
        params.push(input.status)
      }
      if (input.finalized_by !== undefined) {
        conditions.push("finalized_by = ?")
        params.push(input.finalized_by)
      }
      if (input.cursor !== undefined) {
        const cursorTsUtc = formatUtcRfc3339(
          new Date(parseTimestampMs(input.cursor.ts)),
        )
        conditions.push("(created_at < ? OR (created_at = ? AND id < ?))")
        params.push(cursorTsUtc, cursorTsUtc, input.cursor.id)
      }

      const whereClause =
        conditions.length > 0 ? `WHERE ${conditions.join(" AND ")}` : ""
      const sql = `SELECT * FROM deliveries ${whereClause} ORDER BY created_at DESC, id DESC LIMIT ?`
      params.push(input.limit + 1)

      const rows = this.db
        .prepare(sql)
        .all(...params) as unknown as DeliveryRow[]
      const hasMore = rows.length > input.limit
      const pageRows = hasMore ? rows.slice(0, input.limit) : rows
      const deliveries = pageRows.map((row) => rowToDelivery(row))
      const last = deliveries.at(-1)
      const nextCursor =
        hasMore && last !== undefined
          ? encodeKeysetCursor("delivery", last.created_at, last.id)
          : null

      return {
        deliveries,
        next_cursor: nextCursor,
      }
    })
  }

  deliveryClaim(input: DeliveryClaimInput): DeliveryClaimOutput {
    return this.runImmediateTransaction((tx) => {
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
      this.settleExpiredRows(tx, claimedRows, now)

      const pendingRows = this.db
        .prepare(
          "SELECT * FROM deliveries WHERE target_id = ? AND status = 'pending' ORDER BY updated_at ASC, created_at ASC, id ASC",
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
        .toSorted(compareDeliveriesForClaim)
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
        attempt_count: chosen.attempt_count + 1,
        max_attempts: chosen.max_attempts,
        created_at: chosen.created_at,
        updated_at: nowIso,
        claim_id: this.idGenerator.nextId(),
        lease_expires_at: leaseExpiresAt,
      }
      this.persistDeliveryState(tx, claimed)

      const messageRow = this.db
        .prepare("SELECT * FROM messages WHERE id = ?")
        .get(claimed.message_id) as unknown as MessageRow | undefined
      if (messageRow === undefined) {
        throw new Error(
          `Corrupt delivery "${claimed.id}": message "${claimed.message_id}" missing`,
        )
      }

      const message = rowToMessage(messageRow)
      this.appendEvent(
        tx,
        makeDeliveryClaimedEvent(claimed, message.source_id, nowIso),
      )

      return {
        delivery: claimed,
        message,
      }
    })
  }

  deliveryReport(input: DeliveryReportInput): DeliveryReportOutput {
    const outcome = this.runImmediateTransaction<
      { ok: true; delivery: Delivery } | { ok: false; error: PostPerchError }
    >((tx) => {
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
      const now = this.clock.now()
      const nowIso = formatUtcRfc3339(now)
      const decision = evaluateDeliveryReport(
        record,
        input,
        now,
        targetIdempotency,
      )

      switch (decision.kind) {
        case "idempotent":
          return { ok: true, delivery: decision.delivery }
        case "finalize": {
          this.persistDeliveryState(tx, decision.delivery)
          const sourceId = this.lookupMessageSourceId(record.message_id)
          if (decision.delivery.status === "delivered") {
            this.appendEvent(
              tx,
              makeDeliveryDeliveredEvent(decision.delivery, sourceId, nowIso),
            )
          } else if (decision.delivery.status === "failed") {
            this.appendEvent(
              tx,
              makeDeliveryFailedEvent(decision.delivery, sourceId, nowIso),
            )
          } else {
            this.appendEvent(
              tx,
              makeDeliveryUnknownEvent(decision.delivery, sourceId, nowIso),
            )
          }
          return { ok: true, delivery: decision.delivery }
        }
        case "settle_and_reject": {
          // Commit the expired-lease settlement and its event before surfacing claim_not_active.
          this.persistDeliveryState(tx, decision.settled)
          const sourceId = this.lookupMessageSourceId(record.message_id)
          this.emitSettledEvent(tx, decision.settled, sourceId, nowIso)
          return { ok: false, error: decision.error }
        }
        case "error":
          return { ok: false, error: decision.error }
      }
    })

    if (!outcome.ok) {
      throw outcome.error
    }
    return { delivery: outcome.delivery }
  }

  eventList(input: EventListInput): EventListOutput {
    // Use a single deferred read transaction so events and latest_seq share one snapshot.
    this.db.exec("BEGIN")
    try {
      const maxRow = this.db
        .prepare("SELECT COALESCE(MAX(seq), 0) AS latest_seq FROM events")
        .get() as { latest_seq: number }
      const latestSeq = maxRow.latest_seq

      const conditions: string[] = ["seq > ?"]
      const params: SQLInputValue[] = [input.after_seq]

      if (input.types !== undefined && input.types.length > 0) {
        const placeholders = input.types.map(() => "?").join(", ")
        conditions.push(`type IN (${placeholders})`)
        params.push(...input.types)
      }
      if (input.source_id !== undefined) {
        conditions.push("source_id = ?")
        params.push(input.source_id)
      }
      if (input.target_id !== undefined) {
        conditions.push("target_id = ?")
        params.push(input.target_id)
      }

      const sql = `SELECT * FROM events WHERE ${conditions.join(" AND ")} ORDER BY seq ASC LIMIT ?`
      params.push(input.limit + 1)

      const rows = this.db.prepare(sql).all(...params) as unknown as EventRow[]
      this.db.exec("COMMIT")

      const hasMore = rows.length > input.limit
      const pageRows = hasMore ? rows.slice(0, input.limit) : rows
      const events = pageRows.map((row) => rowToEvent(row))
      const lastEvent = events.at(-1)
      const nextAfterSeq =
        hasMore && lastEvent !== undefined
          ? lastEvent.seq
          : Math.max(input.after_seq, latestSeq)

      return {
        events,
        next_after_seq: nextAfterSeq,
        has_more: hasMore,
        latest_seq: latestSeq,
      }
    } catch (error) {
      if (this.db.isTransaction) {
        this.db.exec("ROLLBACK")
      }
      throw error
    }
  }

  close(): void {
    this.db.close()
  }
}
