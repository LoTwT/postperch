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

  it("deterministically settles expired leases on deliveryGet, deliveryList, and messageGet without a timer, and respects sub-ms received_after", () => {
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [
        { target_id: "t-idem", idempotency: "delivery_id", max_attempts: 2 },
        { target_id: "t-unk" },
      ],
      lease_ttl: "10s",
    })
    const { clock, advanceMs } = createControllableClock(
      "2026-12-01T08:00:00.000Z",
    )
    const service = new PostPerchService(
      config,
      new SqliteStore({ dbPath: ":memory:", config, clock }),
    )

    try {
      const msg = service.messageCreate({
        source_id: "src",
        external_id: "lazy-1",
        kind: "issue",
        title: "Lazy Settlement",
        content: "Body",
        content_type: "text/plain",
      }).message

      // Sub-ms lower bound (.0009Z) must exclude message received at .000Z.
      expect(
        service.messageList({ received_after: "2026-12-01T08:00:00.0009Z" })
          .messages,
      ).toHaveLength(0)
      expect(
        service.messageList({ received_after: "2026-12-01T08:00:00.000000Z" })
          .messages,
      ).toHaveLength(1)

      const dGet = service.deliveryCreate({
        message_id: msg.id,
        target_id: "t-idem",
        request_id: "lazy-get",
      }).delivery
      const dListIdem = service.deliveryCreate({
        message_id: msg.id,
        target_id: "t-idem",
        request_id: "lazy-list-idem",
      }).delivery
      const dListUnk = service.deliveryCreate({
        message_id: msg.id,
        target_id: "t-unk",
        request_id: "lazy-list-unk",
      }).delivery
      advanceMs(1)
      const dMsgGet = service.deliveryCreate({
        message_id: msg.id,
        target_id: "t-unk",
        request_id: "lazy-msg-get",
      }).delivery

      // Claim dGet, dListIdem, dListUnk at T0+1ms; claim dMsgGet at T+5s so it expires later.
      service.deliveryClaim({ target_id: "t-idem" })
      service.deliveryClaim({ target_id: "t-idem" })
      service.deliveryClaim({ target_id: "t-unk" })
      advanceMs(5_000)
      service.deliveryClaim({ target_id: "t-unk" })

      // Advance to T+10s: first 3 leases expired, dMsgGet still active.
      advanceMs(5_000)
      const seqBeforeLazy = service.eventList({}).latest_seq

      // 1. deliveryGet directly settles dGet to pending and persists delivery.pending event.
      const got = service.deliveryGet({ delivery_id: dGet.id }).delivery
      expect(got.status).toBe("pending")
      expect(got.attempt_count).toBe(1)
      const afterGetEvents = service.eventList({
        after_seq: seqBeforeLazy,
      }).events
      expect(afterGetEvents).toHaveLength(1)
      expect(afterGetEvents[0]).toMatchObject({
        type: "delivery.pending",
        entity_id: dGet.id,
      })

      // 2. deliveryList with status filter settles dListIdem & dListUnk before filtering.
      const pendingList = service.deliveryList({
        target_id: "t-idem",
        status: "pending",
      })
      expect(pendingList.deliveries.map((d) => d.id).toSorted()).toEqual(
        [dGet.id, dListIdem.id].toSorted(),
      )
      const unknownList = service.deliveryList({
        target_id: "t-unk",
        status: "unknown",
        finalized_by: "lease_expired",
      })
      expect(unknownList.deliveries.map((d) => d.id)).toEqual([dListUnk.id])

      // 3. Advance to T+15s so dMsgGet expires; messageGet directly settles it and emits delivery.unknown.
      advanceMs(5_000)
      const seqBeforeMsgGet = service.eventList({}).latest_seq
      const readMsg = service.messageGet({ message_id: msg.id })
      const settledMsgDel = readMsg.deliveries.find((d) => d.id === dMsgGet.id)
      expect(settledMsgDel?.status).toBe("unknown")
      const msgGetEvents = service.eventList({
        after_seq: seqBeforeMsgGet,
      }).events
      expect(msgGetEvents).toHaveLength(1)
      expect(msgGetEvents[0]).toMatchObject({
        type: "delivery.unknown",
        entity_id: dMsgGet.id,
      })
    } finally {
      service.close()
    }
  })

  it("rolls back both business row and appended event without broadcasting when a transaction aborts mid-flight", () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-rollback-"))
    const dbPath = join(dir, "db.sqlite")
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [{ target_id: "t1", idempotency: "delivery_id" }],
      lease_ttl: "10s",
    })
    const store = new SqliteStore({ dbPath, config })
    const service = new PostPerchService(config, store)
    const seenUris: string[] = []
    service.subscribeResource(RESOURCE_URI_EVENTS, (uri) => seenUris.push(uri))

    try {
      // Install a trigger that aborts AFTER an event row is inserted into events.
      const raw = new DatabaseSync(dbPath)
      raw.exec(`
        CREATE TRIGGER abort_after_event_insert
        AFTER INSERT ON events
        WHEN NEW.entity_id IS NOT NULL
        BEGIN
          SELECT RAISE(ABORT, 'simulated mid-tx failure after event insert');
        END;
      `)
      raw.close()

      expect(() =>
        service.messageCreate({
          source_id: "src",
          external_id: "e-abort",
          kind: "issue",
          title: "Should Rollback",
          content: "Body",
          content_type: "text/plain",
        }),
      ).toThrow(/simulated mid-tx failure/)

      expect(service.messageList({}).messages).toHaveLength(0)
      expect(service.eventList({}).events).toHaveLength(0)
      expect(service.eventList({}).latest_seq).toBe(0)
      expect(seenUris).toEqual([])
    } finally {
      service.close()
      rmSync(dir, { recursive: true, force: true })
    }
  })

  it("applies exponential backoff on NextDeadlineTimer errors, avoids redundant reschedule, and isolates post-commit errors", () => {
    const { clock, advanceMs } = createControllableClock("2026-12-01T08:00:00Z")
    const scheduledDelays: number[] = []
    let pendingCb: (() => void) | undefined
    const firePending = () => {
      const cb = pendingCb
      pendingCb = undefined
      cb?.()
    }

    // 1. Failing onDeadlineReached backs off 100 -> 200 -> 400 -> 500ms, then resets on recovery.
    let shouldFailSettle = true
    let shouldFailLookup = false
    let deadline: number | null = clock.now().getTime() + 50
    let lookupCalls = 0
    const timer = new NextDeadlineTimer({
      getNextDeadlineMs: () => {
        lookupCalls += 1
        if (shouldFailLookup) {
          throw new Error("simulated lookup failure")
        }
        return deadline
      },
      onDeadlineReached: () => {
        if (shouldFailSettle) {
          throw new Error("simulated settle failure")
        }
        deadline = null
        // Simulate commitListener rescheduling inside onDeadlineReached.
        timer.reschedule()
      },
      clock,
      retryBackoffMs: 100,
      maxRetryBackoffMs: 500,
      scheduler: {
        setTimeout(cb, delayMs) {
          scheduledDelays.push(delayMs)
          pendingCb = cb
          return {}
        },
        clearTimeout() {
          pendingCb = undefined
        },
      },
    })

    timer.reschedule()
    expect(scheduledDelays).toEqual([50])

    advanceMs(50)
    firePending()
    firePending()
    firePending()
    firePending()
    expect(scheduledDelays).toEqual([50, 100, 200, 400, 500])

    // Recover: settlement succeeds and clears deadline; backoff resets.
    shouldFailSettle = false
    firePending()
    expect(pendingCb).toBeUndefined()

    // Lookup failure does NOT escape reschedule() and starts fresh from 100ms backoff.
    shouldFailLookup = true
    expect(() => timer.reschedule()).not.toThrow()
    expect(scheduledDelays.at(-1)).toBe(100)
    firePending()
    expect(scheduledDelays.at(-1)).toBe(200)

    // Normal settlement where commitListener already armed next timer must not double-reschedule.
    shouldFailLookup = false
    deadline = clock.now().getTime() + 20
    timer.reschedule()
    lookupCalls = 0
    advanceMs(20)
    // Next deadline after settlement is still present so commitListener arms handle.
    let settled = false
    const timer2 = new NextDeadlineTimer({
      getNextDeadlineMs: () => {
        lookupCalls += 1
        return settled ? clock.now().getTime() + 5000 : clock.now().getTime()
      },
      onDeadlineReached: () => {
        settled = true
        timer2.reschedule()
      },
      clock,
      scheduler: {
        setTimeout(cb) {
          pendingCb = cb
          return {}
        },
        clearTimeout() {
          pendingCb = undefined
        },
      },
    })
    timer2.reschedule()
    lookupCalls = 0
    firePending()
    expect(lookupCalls).toBe(1)
    timer.stop()
    timer2.stop()

    // 2. Post-commit side-effect errors must not turn a committed deliveryClaim into a failure,
    //    and non-canonical target URI subscription still receives delivery.pending events.
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [{ target_id: "feishu/ops#1", idempotency: "delivery_id" }],
      lease_ttl: "10s",
    })
    const store = new SqliteStore({ dbPath: ":memory:", config, clock })
    const service = new PostPerchService(config, store)
    const receivedNonCanonical: string[] = []
    service.subscribeResource(
      "postperch://targets/feishu%2fops%231/pending",
      (uri) => receivedNonCanonical.push(uri),
    )

    try {
      const msg = service.messageCreate({
        source_id: "src",
        external_id: "post-commit-1",
        kind: "issue",
        title: "Commit Isolation",
        content: "Body",
        content_type: "text/plain",
      }).message
      service.deliveryCreate({
        message_id: msg.id,
        target_id: "feishu/ops#1",
        request_id: "post-commit-req",
      })
      expect(receivedNonCanonical).toEqual([
        "postperch://targets/feishu%2Fops%231/pending",
      ])

      // Force getNextLeaseExpirationMs to throw after COMMIT during deliveryClaim.
      store.getNextLeaseExpirationMs = () => {
        throw new Error("simulated post-commit timer failure")
      }
      service.enableLeaseTimer()
      const claimResult = service.deliveryClaim({ target_id: "feishu/ops#1" })
      expect(claimResult.delivery?.status).toBe("claimed")
      expect(claimResult.delivery?.attempt_count).toBe(1)
    } finally {
      service.close()
    }
  })

  it("orders deliveryClaim deterministically by (updated_at, created_at, id) across same-ms ties and settles expired leases", () => {
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [
        { target_id: "t-idem", idempotency: "delivery_id", max_attempts: 2 },
      ],
      lease_ttl: "10s",
    })
    const { clock, advanceMs } = createControllableClock(
      "2026-12-01T08:00:00.000Z",
    )
    const ids = [
      "msg-1",
      "del-b",
      "del-a",
      "del-c",
      "claim-1",
      "claim-2",
      "claim-3",
      "del-0",
      "claim-4",
      "claim-5",
    ]
    let idx = 0
    const service = new PostPerchService(
      config,
      new SqliteStore({
        dbPath: ":memory:",
        config,
        clock,
        idGenerator: {
          nextId: () => {
            const next = ids[idx]
            idx += 1
            if (next === undefined) {
              throw new Error("Unexpected extra ID request")
            }
            return next
          },
        },
      }),
      { clock },
    )

    try {
      const { message } = service.messageCreate({
        source_id: "src",
        external_id: "tie-1",
        kind: "issue",
        title: "Same-ms ordering",
        content: "Body",
        content_type: "text/plain",
      })

      // Three deliveries created at exact same millisecond with out-of-order IDs -> claimed in id ASC order.
      service.deliveryCreate({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "req-b",
      })
      service.deliveryCreate({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "req-a",
      })
      service.deliveryCreate({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "req-c",
      })

      const first = service.deliveryClaim({ target_id: "t-idem" })
      expect(first.delivery?.id).toBe("del-a")

      const second = service.deliveryClaim({ target_id: "t-idem" })
      expect(second.delivery?.id).toBe("del-b")
      service.deliveryReport({
        delivery_id: "del-b",
        claim_id: second.delivery?.claim_id ?? "",
        outcome: "delivered",
        receipt: { ok: true },
      })

      const third = service.deliveryClaim({ target_id: "t-idem" })
      expect(third.delivery?.id).toBe("del-c")
      service.deliveryReport({
        delivery_id: "del-c",
        claim_id: third.delivery?.claim_id ?? "",
        outcome: "delivered",
        receipt: { ok: true },
      })

      // Advance to exact lease expiration of del-a (T0 + 10s) and create del-0 at that same ms.
      // Both share updated_at = T0 + 10s, and del-0.id < del-a.id, but del-a.created_at < del-0.created_at -> del-a wins.
      advanceMs(10_000)
      service.deliveryCreate({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "req-0",
      })

      const seqBeforeTieClaim = service.eventList({}).latest_seq
      const tieClaim1 = service.deliveryClaim({ target_id: "t-idem" })
      expect(tieClaim1.delivery?.id).toBe("del-a")
      expect(tieClaim1.delivery?.attempt_count).toBe(2)

      const tieEvents = service.eventList({
        after_seq: seqBeforeTieClaim,
      }).events
      expect(tieEvents.map((e) => [e.type, e.entity_id])).toEqual([
        ["delivery.pending", "del-a"],
        ["delivery.claimed", "del-a"],
      ])
      expect(tieEvents[0]?.payload).toMatchObject({
        reason: "lease_expired",
        attempt_count: 1,
        max_attempts: 2,
      })

      const tieClaim2 = service.deliveryClaim({ target_id: "t-idem" })
      expect(tieClaim2.delivery?.id).toBe("del-0")
      service.deliveryReport({
        delivery_id: "del-0",
        claim_id: tieClaim2.delivery?.claim_id ?? "",
        outcome: "delivered",
        receipt: { ok: true },
      })

      // Expire del-a on its final attempt -> deliveryClaim settles it to unknown and returns null.
      advanceMs(10_000)
      const seqBeforeFinalSettle = service.eventList({}).latest_seq
      const emptyClaim = service.deliveryClaim({ target_id: "t-idem" })
      expect(emptyClaim).toEqual({ delivery: null, message: null })

      const finalDelivery = service.deliveryGet({
        delivery_id: "del-a",
      }).delivery
      expect(finalDelivery).toMatchObject({
        id: "del-a",
        status: "unknown",
        finalized_by: "lease_expired",
        error: { code: "max_attempts_exceeded" },
      })
      const settleEvents = service.eventList({
        after_seq: seqBeforeFinalSettle,
      }).events
      expect(settleEvents).toHaveLength(1)
      expect(settleEvents[0]).toMatchObject({
        type: "delivery.unknown",
        entity_id: "del-a",
      })
    } finally {
      service.close()
    }
  })

  it("rolls back expired-lease settlement, claim update, and events atomically when deliveryClaim aborts mid-tx", () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-claim-rollback-"))
    const dbPath = join(dir, "db.sqlite")
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [
        { target_id: "t-idem", idempotency: "delivery_id", max_attempts: 2 },
      ],
      lease_ttl: "10s",
    })
    const { clock, advanceMs } = createControllableClock(
      "2026-12-01T08:00:00.000Z",
    )
    const store = new SqliteStore({ dbPath, config, clock })
    const service = new PostPerchService(config, store, { clock })
    const seenUris: string[] = []
    service.subscribeResource(RESOURCE_URI_EVENTS, (uri) => seenUris.push(uri))
    service.subscribeResource(buildTargetPendingUri("t-idem"), (uri) =>
      seenUris.push(uri),
    )

    try {
      const { message } = service.messageCreate({
        source_id: "src",
        external_id: "claim-abort-1",
        kind: "issue",
        title: "Claim Atomicity",
        content: "Body",
        content_type: "text/plain",
      })
      const d1 = service.deliveryCreate({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "claim-abort-r1",
      }).delivery
      service.deliveryClaim({ target_id: "t-idem" })

      advanceMs(1000)
      const d2 = service.deliveryCreate({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "claim-abort-r2",
      }).delivery

      advanceMs(9000)
      seenUris.length = 0
      const seqBeforeAbort = service.eventList({}).latest_seq

      // Abort inside deliveryClaim AFTER expired d1 settles and d2 updates to claimed.
      const raw = new DatabaseSync(dbPath)
      raw.exec(`
        CREATE TRIGGER abort_on_delivery_claimed
        AFTER INSERT ON events
        WHEN NEW.type = 'delivery.claimed'
        BEGIN
          SELECT RAISE(ABORT, 'simulated deliveryClaim mid-tx failure');
        END;
      `)
      raw.close()

      expect(() => service.deliveryClaim({ target_id: "t-idem" })).toThrow(
        /simulated deliveryClaim mid-tx failure/,
      )

      expect(service.eventList({ after_seq: seqBeforeAbort }).events).toEqual(
        [],
      )
      expect(seenUris).toEqual([])

      // Verify raw rows directly without triggering another lazy settlement.
      const inspectDb = new DatabaseSync(dbPath)
      const rows = inspectDb
        .prepare("SELECT id, status, attempt_count FROM deliveries ORDER BY id")
        .all() as Array<{ id: string; status: string; attempt_count: number }>
      inspectDb.close()

      const byId = new Map(rows.map((r) => [r.id, r]))
      expect(byId.get(d1.id)).toEqual({
        id: d1.id,
        status: "claimed",
        attempt_count: 1,
      })
      expect(byId.get(d2.id)).toEqual({
        id: d2.id,
        status: "pending",
        attempt_count: 0,
      })
    } finally {
      service.close()
      rmSync(dir, { recursive: true, force: true })
    }
  })
})
