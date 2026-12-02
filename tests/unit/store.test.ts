import { mkdtempSync, rmSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { DatabaseSync } from "node:sqlite"
import { describe, expect, it } from "vitest"
import type { Clock } from "../../src/domain/clock.js"
import { parsePostPerchConfig } from "../../src/domain/config.js"
import { PostPerchError } from "../../src/domain/errors.js"
import {
  buildTargetPendingUri,
  RESOURCE_URI_EVENTS,
} from "../../src/domain/events.js"
import {
  MAX_TIMEOUT_DELAY_MS,
  NextDeadlineTimer,
} from "../../src/service/lease-timer.js"
import { PostPerchService } from "../../src/service/postperch-service.js"
import {
  CURRENT_SCHEMA_VERSION,
  SqliteStore,
} from "../../src/store/sqlite-store.js"

function createControllableClock(initialIso: string): {
  clock: Clock
  advanceMs: (ms: number) => void
} {
  let currentMs = Date.parse(initialIso)
  return {
    clock: {
      now: () => new Date(currentMs),
    },
    advanceMs: (ms: number) => {
      currentMs += ms
    },
  }
}

const V1_SCHEMA_SQL = `
CREATE TABLE messages (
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
CREATE TABLE deliveries (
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
`

describe("SqliteStore v0.2 migration, atomicity, and deterministic invariants", () => {
  it("migrates a v0.1 database losslessly, stays idempotent on restart, and rejects future user_version", () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-v1-migrate-"))
    const dbPath = join(dir, "db.sqlite")
    const { clock } = createControllableClock("2026-12-01T08:00:10.000Z")

    try {
      // Seed a v0.1 schema database (user_version = 0).
      const rawDb = new DatabaseSync(dbPath)
      rawDb.exec(V1_SCHEMA_SQL)
      rawDb
        .prepare(
          `INSERT INTO messages (id, source_id, external_id, kind, title, content, content_type, received_at)
           VALUES ('m1', 'src-a', 'ext-1', 'issue', 'Legacy', 'Body', 'text/plain', '2026-12-01T08:00:00.000Z')`,
        )
        .run()
      // pending delivery on delivery_id target
      rawDb
        .prepare(
          `INSERT INTO deliveries (id, message_id, target_id, request_id, status, created_at, updated_at)
           VALUES ('d-pend', 'm1', 't-idem', 'req-1', 'pending', '2026-12-01T08:00:01.000Z', '2026-12-01T08:00:01.000Z')`,
        )
        .run()
      // active claimed delivery on delivery_id target
      rawDb
        .prepare(
          `INSERT INTO deliveries (id, message_id, target_id, request_id, status, created_at, updated_at, claim_id, lease_expires_at)
           VALUES ('d-act', 'm1', 't-idem', 'req-2', 'claimed', '2026-12-01T08:00:02.000Z', '2026-12-01T08:00:02.000Z', 'c-act', '2026-12-01T08:01:00.000Z')`,
        )
        .run()
      // expired claimed delivery on removed target
      rawDb
        .prepare(
          `INSERT INTO deliveries (id, message_id, target_id, request_id, status, created_at, updated_at, claim_id, lease_expires_at)
           VALUES ('d-rem', 'm1', 't-removed', 'req-3', 'claimed', '2026-12-01T08:00:03.000Z', '2026-12-01T08:00:03.000Z', 'c-rem', '2026-12-01T08:00:05.000Z')`,
        )
        .run()
      rawDb.close()

      const config1 = parsePostPerchConfig({
        sources: [{ source_id: "src-a" }],
        targets: [
          { target_id: "t-idem", idempotency: "delivery_id", max_attempts: 4 },
        ],
        lease_ttl: "10s",
      })
      const service1 = new PostPerchService(
        config1,
        new SqliteStore({ dbPath, config: config1, clock }),
      )

      // Before startup recovery, events table exists with latest_seq = 0 (no backfill).
      expect(service1.eventList({}).latest_seq).toBe(0)
      expect(service1.recoverOnStartup()).toBe(1)

      const read1 = service1.messageGet({ message_id: "m1" })
      expect(read1.message.read_status).toBe("unread")
      expect(read1.message.triage_status).toBe("untriaged")
      expect(read1.message.labels).toEqual([])
      expect("read_at" in read1.message).toBe(false)
      expect("summary" in read1.message).toBe(false)

      const byId = new Map(read1.deliveries.map((d) => [d.id, d]))
      expect(byId.get("d-pend")).toMatchObject({
        status: "pending",
        attempt_count: 0,
        max_attempts: 4,
      })
      expect(byId.get("d-act")).toMatchObject({
        status: "claimed",
        attempt_count: 1,
        max_attempts: 4,
      })
      expect(byId.get("d-rem")).toMatchObject({
        status: "unknown",
        finalized_by: "lease_expired",
        attempt_count: 1,
        max_attempts: 1,
      })
      service1.close()

      // Restart with lower max_attempts: migration is idempotent and does NOT alter snapshotted max_attempts.
      const config2 = parsePostPerchConfig({
        sources: [{ source_id: "src-a" }],
        targets: [
          { target_id: "t-idem", idempotency: "delivery_id", max_attempts: 2 },
        ],
        lease_ttl: "10s",
      })
      const service2 = new PostPerchService(
        config2,
        new SqliteStore({ dbPath, config: config2, clock }),
      )
      const read2 = service2.messageGet({ message_id: "m1" })
      expect(
        read2.deliveries.find((d) => d.id === "d-pend")?.max_attempts,
      ).toBe(4)
      service2.close()

      // Verify user_version == CURRENT_SCHEMA_VERSION, and bump to future version -> fail-fast.
      const checkDb = new DatabaseSync(dbPath)
      const versionRow = checkDb.prepare("PRAGMA user_version").get() as {
        user_version: number
      }
      expect(versionRow.user_version).toBe(CURRENT_SCHEMA_VERSION)
      checkDb.exec(`PRAGMA user_version = ${CURRENT_SCHEMA_VERSION + 1}`)
      checkDb.close()

      expect(() => new SqliteStore({ dbPath, config: config2, clock })).toThrow(
        /Unsupported database schema version/,
      )
    } finally {
      rmSync(dir, { recursive: true, force: true })
    }
  })

  it("handles exact now == lease_expires_at, commits events on claim_not_active, and leaves no events on rollback", () => {
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [
        { target_id: "t-idem", idempotency: "delivery_id", max_attempts: 2 },
      ],
      lease_ttl: "10s",
    })
    const { clock, advanceMs } = createControllableClock("2026-12-01T08:00:00Z")
    const service = new PostPerchService(
      config,
      new SqliteStore({ dbPath: ":memory:", config, clock }),
      { clock },
    )
    const seenUris: string[] = []
    service.subscribeResource(RESOURCE_URI_EVENTS, (uri) => seenUris.push(uri))
    service.subscribeResource(buildTargetPendingUri("t-idem"), (uri) =>
      seenUris.push(uri),
    )

    try {
      const { message } = service.messageCreate({
        source_id: "src",
        external_id: "e1",
        kind: "issue",
        title: "Boundary",
        content: "Body",
        content_type: "text/plain",
      })
      const { delivery } = service.deliveryCreate({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "req-1",
      })
      const claimed = service.deliveryClaim({ target_id: "t-idem" })
      if (!claimed.delivery) {
        throw new Error("Expected claim")
      }

      // Deduplicated delivery_create and rolled-back conflict both produce zero events.
      const beforeConflictSeq = service.eventList({}).latest_seq
      expect(() =>
        service.deliveryCreate({
          message_id: message.id,
          target_id: "t-idem",
          request_id: "req-1",
        }),
      ).not.toThrow()
      expect(service.eventList({}).latest_seq).toBe(beforeConflictSeq)

      const m2 = service.messageCreate({
        source_id: "src",
        external_id: "e2",
        kind: "issue",
        title: "Second",
        content: "Body",
        content_type: "text/plain",
      }).message
      const afterM2Seq = service.eventList({}).latest_seq
      expect(() =>
        service.deliveryCreate({
          message_id: m2.id,
          target_id: "t-idem",
          request_id: "req-1",
        }),
      ).toThrow(PostPerchError)
      expect(service.eventList({}).latest_seq).toBe(afterM2Seq)

      seenUris.length = 0
      // Advance to exact lease_expires_at boundary (now === lease_expires_at).
      advanceMs(10_000)

      // Late report commits settlement + delivery.pending event and broadcasts, even while throwing claim_not_active.
      let caught: unknown
      try {
        service.deliveryReport({
          delivery_id: delivery.id,
          claim_id: claimed.delivery.claim_id,
          outcome: "delivered",
          receipt: { ok: true },
        })
      } catch (error) {
        caught = error
      }
      expect(caught).toBeInstanceOf(PostPerchError)
      if (!(caught instanceof PostPerchError)) {
        throw new Error("Expected PostPerchError")
      }
      expect(caught.code).toBe("claim_not_active")
      expect(seenUris).toContain(RESOURCE_URI_EVENTS)
      expect(seenUris).toContain(buildTargetPendingUri("t-idem"))

      const events = service.eventList({ after_seq: afterM2Seq })
      expect(events.events).toHaveLength(1)
      expect(events.events[0]).toMatchObject({
        type: "delivery.pending",
        source_id: "src",
        target_id: "t-idem",
        payload: {
          reason: "lease_expired",
          attempt_count: 1,
          max_attempts: 2,
        },
      })
    } finally {
      service.close()
    }
  })

  it("clamps NextDeadlineTimer delays to 2^31-1 ms and handles early wake without spinning", () => {
    const { clock, advanceMs } = createControllableClock("2026-12-01T08:00:00Z")
    const scheduledDelays: number[] = []
    let pendingCb: (() => void) | undefined
    let settledCalls = 0
    const farDeadlineMs = clock.now().getTime() + MAX_TIMEOUT_DELAY_MS + 5000

    const timer = new NextDeadlineTimer({
      getNextDeadlineMs: () => (settledCalls > 0 ? null : farDeadlineMs),
      onDeadlineReached: () => {
        settledCalls += 1
      },
      clock,
      scheduler: {
        setTimeout(cb, delayMs) {
          scheduledDelays.push(delayMs)
          pendingCb = cb
          return 1
        },
        clearTimeout() {
          pendingCb = undefined
        },
      },
    })

    const firePending = () => {
      const cb = pendingCb
      pendingCb = undefined
      cb?.()
    }

    timer.reschedule()
    expect(scheduledDelays).toEqual([MAX_TIMEOUT_DELAY_MS])

    // Simulate waking before deadline (segmented long timer / early wake): must reschedule, not settle.
    advanceMs(MAX_TIMEOUT_DELAY_MS)
    firePending()
    expect(settledCalls).toBe(0)
    expect(scheduledDelays).toEqual([MAX_TIMEOUT_DELAY_MS, 5000])

    // Advance past deadline and fire: settles once and stops (no further timer).
    advanceMs(5000)
    firePending()
    expect(settledCalls).toBe(1)
    expect(pendingCb).toBeUndefined()
    timer.stop()
  })

  it("supports same-millisecond message_list pagination and delivery_claim retry yielding", () => {
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [
        { target_id: "t-idem", idempotency: "delivery_id", max_attempts: 2 },
      ],
      lease_ttl: "10s",
    })
    const { clock, advanceMs } = createControllableClock("2026-12-01T08:00:00Z")
    let seq = 0
    const service = new PostPerchService(
      config,
      new SqliteStore({
        dbPath: ":memory:",
        config,
        clock,
        idGenerator: {
          nextId: () => {
            seq += 1
            return `id-${String(seq).padStart(3, "0")}`
          },
        },
      }),
      { clock },
    )

    try {
      // Three messages created at exact same millisecond -> ordered by id DESC.
      service.messageCreate({
        source_id: "src",
        external_id: "1",
        kind: "k",
        title: "t1",
        content: "",
        content_type: "text/plain",
      })
      service.messageCreate({
        source_id: "src",
        external_id: "2",
        kind: "k",
        title: "t2",
        content: "",
        content_type: "text/plain",
      })
      service.messageCreate({
        source_id: "src",
        external_id: "3",
        kind: "k",
        title: "t3",
        content: "",
        content_type: "text/plain",
      })

      const p1 = service.messageList({ limit: 2 })
      expect(p1.messages.map((m) => m.id)).toEqual(["id-003", "id-002"])
      expect(p1.next_cursor).not.toBeNull()

      const p2 = service.messageList({ limit: 2, cursor: p1.next_cursor ?? "" })
      expect(p2.messages.map((m) => m.id)).toEqual(["id-001"])
      expect(p2.next_cursor).toBeNull()

      // Retry yielding: D1 claimed at T0, D2 created at T+1s, D1 expires at T+10s -> D2 claimed before D1.
      const d1 = service.deliveryCreate({
        message_id: "id-001",
        target_id: "t-idem",
        request_id: "r1",
      }).delivery
      service.deliveryClaim({ target_id: "t-idem" })

      advanceMs(1000)
      const d2 = service.deliveryCreate({
        message_id: "id-002",
        target_id: "t-idem",
        request_id: "r2",
      }).delivery

      advanceMs(9000)
      const nextClaim1 = service.deliveryClaim({ target_id: "t-idem" })
      expect(nextClaim1.delivery?.id).toBe(d2.id)
      const nextClaim2 = service.deliveryClaim({ target_id: "t-idem" })
      expect(nextClaim2.delivery?.id).toBe(d1.id)
      expect(nextClaim2.delivery?.attempt_count).toBe(2)
    } finally {
      service.close()
    }
  })
})
