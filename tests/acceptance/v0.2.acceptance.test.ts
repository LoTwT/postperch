import { DatabaseSync } from "node:sqlite"
import { afterEach, describe, expect, it } from "vitest"
import type { RawPostPerchConfig } from "../../src/domain/config.js"
import {
  buildTargetPendingUri,
  RESOURCE_URI_EVENTS,
  RESOURCE_URI_INBOX,
} from "../../src/domain/events.js"
import {
  delay,
  deliveryCreateViaMcp,
  deliveryGetViaMcp,
  deliveryListViaMcp,
  eventListViaMcp,
  expectDefined,
  expectDeliveryStatus,
  expectErr,
  expectOk,
  messageGetViaMcp,
  messageListViaMcp,
  messageSetReadViaMcp,
  messageTriageViaMcp,
  PostPerchMcpClient,
  type RunningHttpProcess,
  SimulatedSender,
  SimulatedSource,
  TestWorkspace,
} from "../harness/simulators.js"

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

const DEFAULT_V2_CONFIG: RawPostPerchConfig = {
  sources: [{ source_id: "github-issues" }, { source_id: "feishu-inbox" }],
  targets: [
    {
      target_id: "target-idempotent",
      idempotency: "delivery_id",
      max_attempts: 2,
    },
    { target_id: "feishu/ops#1", idempotency: "delivery_id", max_attempts: 2 },
    { target_id: "target-unknown" },
  ],
  lease_ttl: "300ms",
  default_max_attempts: 3,
}

describe("PostPerch v0.2 acceptance criteria (HTTP MCP + CLI)", () => {
  const cleanups: Array<() => Promise<void>> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn) {
        await fn()
      }
    }
  })

  async function setupServer(
    config: RawPostPerchConfig = DEFAULT_V2_CONFIG,
  ): Promise<{
    workspace: TestWorkspace
    proc: RunningHttpProcess
    client: PostPerchMcpClient
  }> {
    const workspace = new TestWorkspace(config)
    const proc = await workspace.startHttpProcess()
    const client = await PostPerchMcpClient.connectHttp(proc.url)
    cleanups.push(async () => {
      await client.close()
      await proc.stop()
      workspace.cleanup()
    })
    return { workspace, proc, client }
  }

  it("Group 1: lossless concurrent v0.1 migration, restart idempotency, and unknown max_attempts fail-fast", async () => {
    const workspace = new TestWorkspace({
      sources: [{ source_id: "github-issues" }],
      targets: [
        {
          target_id: "target-idempotent",
          idempotency: "delivery_id",
          max_attempts: 4,
        },
      ],
      lease_ttl: "30s",
    })
    cleanups.push(async () => {
      workspace.cleanup()
    })

    // Seed a v0.1 SQLite DB with pending, valid claimed, expired claimed, and removed target.
    const raw = new DatabaseSync(workspace.dbPath)
    raw.exec(V1_SCHEMA_SQL)
    raw
      .prepare(
        `INSERT INTO messages (id, source_id, external_id, kind, title, content, content_type, received_at)
         VALUES ('m-legacy', 'removed-source', 'ext-1', 'issue', 'Legacy Msg', 'Body', 'text/plain', '2026-12-01T08:00:00.000Z')`,
      )
      .run()
    raw
      .prepare(
        `INSERT INTO deliveries (id, message_id, target_id, request_id, status, created_at, updated_at)
         VALUES ('d-pending', 'm-legacy', 'target-idempotent', 'req-p', 'pending', '2026-12-01T08:00:01.000Z', '2026-12-01T08:00:01.000Z')`,
      )
      .run()
    raw
      .prepare(
        `INSERT INTO deliveries (id, message_id, target_id, request_id, status, created_at, updated_at, claim_id, lease_expires_at)
         VALUES ('d-active', 'm-legacy', 'target-idempotent', 'req-a', 'claimed', '2026-12-01T08:00:02.000Z', '2026-12-01T08:00:02.000Z', 'c-active', '2099-01-01T00:00:00.000Z')`,
      )
      .run()
    raw
      .prepare(
        `INSERT INTO deliveries (id, message_id, target_id, request_id, status, created_at, updated_at, claim_id, lease_expires_at)
         VALUES ('d-expired-removed', 'm-legacy', 'removed-target', 'req-r', 'claimed', '2026-12-01T08:00:03.000Z', '2026-12-01T08:00:03.000Z', 'c-rem', '2020-01-01T00:00:00.000Z')`,
      )
      .run()
    raw.close()

    // Launch two v0.2 HTTP processes concurrently against the same v0.1 DB.
    const [procA, procB] = await Promise.all([
      workspace.startHttpProcess(),
      workspace.startHttpProcess(),
    ])
    const clientA = await PostPerchMcpClient.connectHttp(procA.url)
    cleanups.push(async () => {
      await clientA.close()
      await procA.stop()
      await procB.stop()
    })

    const legacy = expectOk(await messageGetViaMcp(clientA, "m-legacy"))
    expect(legacy.message.read_status).toBe("unread")
    expect(legacy.message.triage_status).toBe("untriaged")
    expect(legacy.message.labels).toEqual([])
    expect("read_at" in legacy.message).toBe(false)

    const byId = new Map(legacy.deliveries.map((d) => [d.id, d]))
    expect(byId.get("d-pending")).toMatchObject({
      status: "pending",
      attempt_count: 0,
      max_attempts: 4,
    })
    expect(byId.get("d-active")).toMatchObject({
      status: "claimed",
      attempt_count: 1,
      max_attempts: 4,
    })
    expect(byId.get("d-expired-removed")).toMatchObject({
      status: "unknown",
      finalized_by: "lease_expired",
      attempt_count: 1,
      max_attempts: 1,
    })

    // Startup recovery settled d-expired-removed (1 event), while d-pending had no backfill event.
    const eventsAfterMigration = expectOk(await eventListViaMcp(clientA, {}))
    expect(eventsAfterMigration.events).toHaveLength(1)
    expect(eventsAfterMigration.events[0]?.type).toBe("delivery.unknown")
    expect(eventsAfterMigration.events[0]?.entity_id).toBe("d-expired-removed")

    // Sender catches migrated pending delivery immediately by draining claims.
    const sender = new SimulatedSender(clientA, "target-idempotent")
    const drained = await sender.drainClaims()
    expect(drained.map((item) => item.delivery.id)).toEqual(["d-pending"])

    await clientA.close()
    await procA.stop()
    await procB.stop()

    // Restart with lower max_attempts: snapshotted max_attempts stays 4.
    workspace.writeConfig({
      sources: [{ source_id: "github-issues" }],
      targets: [
        {
          target_id: "target-idempotent",
          idempotency: "delivery_id",
          max_attempts: 2,
        },
      ],
      lease_ttl: "30s",
    })
    const procC = await workspace.startHttpProcess()
    const clientC = await PostPerchMcpClient.connectHttp(procC.url)
    cleanups.push(async () => {
      await clientC.close()
      await procC.stop()
    })
    const afterRestart = expectOk(await deliveryGetViaMcp(clientC, "d-active"))
    expect(afterRestart.delivery.max_attempts).toBe(4)

    // Invalid config: unknown target with max_attempts != 1 fails fast on CLI startup.
    for (const badMax of [0, -1, 2]) {
      const badWs = new TestWorkspace({
        sources: [{ source_id: "s" }],
        targets: [
          {
            target_id: "t-unk",
            idempotency: "unknown",
            max_attempts: badMax,
          },
        ],
        lease_ttl: "10s",
      })
      try {
        await expect(badWs.startHttpProcess()).rejects.toThrow(/max_attempts/)
      } finally {
        badWs.cleanup()
      }
    }
  })

  it("Group 2: message_list filtering (including timezone & removed source) and stable keyset pagination", async () => {
    const { workspace, proc, client } = await setupServer({
      sources: [{ source_id: "github-issues" }, { source_id: "feishu-inbox" }],
      targets: [{ target_id: "target-unknown" }],
      lease_ttl: "10s",
    })
    const gh = new SimulatedSource(client, "github-issues")
    const fs = new SimulatedSource(client, "feishu-inbox")

    const m1 = expectOk(
      await gh.create({
        external_id: "l-1",
        kind: "github.issue",
        title: "First",
        content: "Body 1",
        content_type: "text/plain",
      }),
    ).message
    await delay(15)
    const m2 = expectOk(
      await fs.create({
        external_id: "l-2",
        kind: "feishu.chat",
        title: "Second",
        content: "Body 2",
        content_type: "text/plain",
      }),
    ).message
    await delay(15)
    const m3 = expectOk(
      await gh.create({
        external_id: "l-3",
        kind: "github.pr",
        title: "Third",
        content: "Body 3",
        content_type: "text/plain",
      }),
    ).message

    expectOk(
      await messageSetReadViaMcp(client, { message_id: m2.id, read: true }),
    )
    expectOk(
      await messageTriageViaMcp(client, {
        message_id: m2.id,
        actor: "agent",
        triage_status: "triaged",
        labels: ["urgent", "ops"],
        summary: "Action required",
      }),
    )

    // Filter by source_id, kind, read_status, triage_status, triaged_by, label.
    const filtered = expectOk(
      await messageListViaMcp(client, {
        source_id: "feishu-inbox",
        kind: "feishu.chat",
        read_status: "read",
        triage_status: "triaged",
        triaged_by: "agent",
        label: "ops",
      }),
    )
    expect(filtered.messages.map((m) => m.id)).toEqual([m2.id])

    // Closed-interval received_after / received_before with non-Z timezone offset (+08:00).
    const m2Ms = Date.parse(m2.received_at)
    const m2Plus8 = `${new Date(m2Ms + 8 * 3600_000).toISOString().slice(0, -1)}+08:00`
    const closedInterval = expectOk(
      await messageListViaMcp(client, {
        received_after: m2Plus8,
        received_before: m2.received_at,
      }),
    )
    expect(closedInterval.messages.map((m) => m.id)).toEqual([m2.id])

    // Keyset pagination stability when a newer message is inserted mid-paging.
    const page1 = expectOk(await messageListViaMcp(client, { limit: 2 }))
    expect(page1.messages.map((m) => m.id)).toEqual([m3.id, m2.id])
    const cursor1 = expectDefined(page1.next_cursor)

    // Insert a brand-new message after fetching page 1; page 2 must not duplicate m3/m2.
    await delay(15)
    expectOk(
      await gh.create({
        external_id: "l-4",
        kind: "github.issue",
        title: "Inserted Mid-Page",
        content: "Body 4",
        content_type: "text/plain",
      }),
    )
    const page2 = expectOk(
      await messageListViaMcp(client, { limit: 2, cursor: cursor1 }),
    )
    expect(page2.messages.map((m) => m.id)).toEqual([m1.id])
    expect(page2.next_cursor).toBeNull()

    // Invalid cursor and reversed time window return invalid_argument.
    expectErr(
      await messageListViaMcp(client, { cursor: "not-a-valid-cursor" }),
      "invalid_argument",
    )
    expectErr(
      await messageListViaMcp(client, {
        received_after: m3.received_at,
        received_before: m1.received_at,
      }),
      "invalid_argument",
    )

    // Historical source_id removed from config still remains queryable.
    await client.close()
    await proc.stop()
    workspace.writeConfig({
      sources: [{ source_id: "github-issues" }],
      targets: [{ target_id: "target-unknown" }],
      lease_ttl: "10s",
    })
    const restarted = await workspace.startHttpProcess()
    const client2 = await PostPerchMcpClient.connectHttp(restarted.url)
    cleanups.push(async () => {
      await client2.close()
      await restarted.stop()
    })
    const removedSourceList = expectOk(
      await messageListViaMcp(client2, { source_id: "feishu-inbox" }),
    )
    expect(removedSourceList.messages.map((m) => m.id)).toEqual([m2.id])
  })

  it("Group 3: independent read/triage state, human override guard, no-op idempotency, and delivery independence", async () => {
    const { client } = await setupServer()
    const source = new SimulatedSource(client, "github-issues")

    // Reject read/triage fields on message_create.
    for (const forbidden of [
      { read_status: "read" },
      { read_at: "2026-12-01T00:00:00Z" },
      { triage_status: "triaged" },
      { summary: "no" },
      { labels: ["x"] },
    ]) {
      expectErr(
        await source.create({
          external_id: `bad-${JSON.stringify(forbidden)}`,
          kind: "issue",
          title: "Bad",
          content: "Body",
          content_type: "text/plain",
          ...forbidden,
        }),
        "invalid_argument",
      )
    }

    const created = expectOk(
      await source.create({
        external_id: "g3-msg",
        kind: "issue",
        title: "Triage me",
        content: "Body",
        content_type: "text/plain",
      }),
    )
    const msgId = created.message.id

    // message_set_read: mark read, idempotent re-read preserves read_at & emits no event, unread clears read_at.
    const r1 = expectOk(
      await messageSetReadViaMcp(client, { message_id: msgId, read: true }),
    )
    expect(r1.message.read_status).toBe("read")
    const firstReadAt = expectDefined(r1.message.read_at)
    const seqAfterRead = expectOk(await eventListViaMcp(client, {})).latest_seq

    await delay(15)
    const r2 = expectOk(
      await messageSetReadViaMcp(client, { message_id: msgId, read: true }),
    )
    expect(r2.message.read_at).toBe(firstReadAt)
    expect(expectOk(await eventListViaMcp(client, {})).latest_seq).toBe(
      seqAfterRead,
    )

    const rUnread = expectOk(
      await messageSetReadViaMcp(client, { message_id: msgId, read: false }),
    )
    expect(rUnread.message.read_status).toBe("unread")
    expect("read_at" in rUnread.message).toBe(false)

    // Whitespace-only label returns invalid_argument.
    expectErr(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "agent",
        triage_status: "dismissed",
        labels: ["   "],
      }),
      "invalid_argument",
    )

    // Agent triage: dedups labels preserving order, sets summary & dismissed.
    const tAgent = expectOk(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "agent",
        triage_status: "dismissed",
        summary: "Low priority",
        labels: ["p3", "noise", "p3", "digest"],
      }),
    )
    expect(tAgent.message.triage_status).toBe("dismissed")
    expect(tAgent.message.triaged_by).toBe("agent")
    expect(tAgent.message.summary).toBe("Low priority")
    expect(tAgent.message.labels).toEqual(["p3", "noise", "digest"])
    const seqAfterAgentTriage = expectOk(
      await eventListViaMcp(client, {}),
    ).latest_seq

    // No-op triage does not refresh triaged_at or emit a new event.
    await delay(15)
    const tNoop = expectOk(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "agent",
        triage_status: "dismissed",
        summary: "Low priority",
        labels: ["p3", "noise", "digest"],
      }),
    )
    expect(tNoop.message.triaged_at).toBe(tAgent.message.triaged_at)
    expect(expectOk(await eventListViaMcp(client, {})).latest_seq).toBe(
      seqAfterAgentTriage,
    )

    // Dismissed message can still create an explicit delivery.
    expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msgId,
        target_id: "target-idempotent",
        request_id: "g3-del-1",
      }),
    )

    // Human overrides triage; omitting labels retains existing labels; ""/null clears summary; whitespace fails.
    expectErr(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "human",
        summary: "   ",
      }),
      "invalid_argument",
    )
    const tHuman = expectOk(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "human",
        triage_status: "triaged",
        summary: "",
      }),
    )
    expect(tHuman.message.triage_status).toBe("triaged")
    expect(tHuman.message.triaged_by).toBe("human")
    expect("summary" in tHuman.message).toBe(false)
    expect(tHuman.message.labels).toEqual(["p3", "noise", "digest"])

    // Agent without override_human gets conflict when triaged_by === "human" && triage_status !== "untriaged".
    expectErr(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "agent",
        triage_status: "dismissed",
      }),
      "conflict",
    )

    // With override_human: true, agent succeeds.
    const tOverride = expectOk(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "agent",
        triage_status: "dismissed",
        summary: "Re-evaluated with override",
        override_human: true,
      }),
    )
    expect(tOverride.message.triage_status).toBe("dismissed")
    expect(tOverride.message.triaged_by).toBe("agent")

    // Human resets to untriaged -> agent can triage again WITHOUT override_human.
    const tReset = expectOk(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "human",
        triage_status: "untriaged",
        summary: null,
      }),
    )
    expect(tReset.message.triage_status).toBe("untriaged")
    expect(tReset.message.triaged_by).toBe("human")
    expect("summary" in tReset.message).toBe(false)

    const tAgentAgain = expectOk(
      await messageTriageViaMcp(client, {
        message_id: msgId,
        actor: "agent",
        triage_status: "triaged",
        summary: "Fresh triage",
      }),
    )
    expect(tAgentAgain.message.triage_status).toBe("triaged")
    expect(tAgentAgain.message.triaged_by).toBe("agent")

    // Duplicate message_create preserves original content snapshot and current read/triage state, emitting no event.
    const seqBeforeDup = expectOk(await eventListViaMcp(client, {})).latest_seq
    const dup = expectOk(
      await source.create({
        external_id: "g3-msg",
        kind: "issue",
        title: "Mutated Title",
        content: "Mutated Body",
        content_type: "text/plain",
      }),
    )
    expect(dup.deduplicated).toBe(true)
    expect(dup.message.title).toBe("Triage me")
    expect(dup.message.triage_status).toBe("triaged")
    expect(dup.message.summary).toBe("Fresh triage")
    expect(expectOk(await eventListViaMcp(client, {})).latest_seq).toBe(
      seqBeforeDup,
    )
  })

  it("Group 4: delivery_get & delivery_list filtering, cursor pagination, and consistent lazy expiry settlement", async () => {
    const { client } = await setupServer({
      ...DEFAULT_V2_CONFIG,
      lease_ttl: "250ms",
    })
    const source = new SimulatedSource(client, "github-issues")
    const idemSender = new SimulatedSender(client, "target-idempotent")
    const unkSender = new SimulatedSender(client, "target-unknown")

    const msg = expectOk(
      await source.create({
        external_id: "g4-msg",
        kind: "issue",
        title: "Delivery Queries",
        content: "Body",
        content_type: "text/plain",
      }),
    ).message

    const dIdem = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msg.id,
        target_id: "target-idempotent",
        request_id: "g4-req-1",
      }),
    ).delivery
    await delay(15)
    const dUnk = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msg.id,
        target_id: "target-unknown",
        request_id: "g4-req-2",
      }),
    ).delivery

    expectDefined(expectOk(await idemSender.claim()).delivery)
    expectDefined(expectOk(await unkSender.claim()).delivery)

    // Wait for both leases to expire; verify delivery_list with status filters returns consistent settled states.
    await delay(350)

    const pendingList = expectOk(
      await deliveryListViaMcp(client, {
        message_id: msg.id,
        status: "pending",
      }),
    )
    expect(pendingList.deliveries.map((d) => d.id)).toEqual([dIdem.id])

    const unknownList = expectOk(
      await deliveryListViaMcp(client, {
        target_id: "target-unknown",
        status: "unknown",
        finalized_by: "lease_expired",
      }),
    )
    expect(unknownList.deliveries.map((d) => d.id)).toEqual([dUnk.id])

    const singleRead = expectOk(await deliveryGetViaMcp(client, dUnk.id))
    expect(singleRead.delivery.status).toBe("unknown")
    expect(singleRead.delivery.message_id).toBe(msg.id)
    expectErr(await deliveryGetViaMcp(client, "missing-id"), "not_found")

    // Cursor pagination over deliveries (created_at DESC, id DESC).
    const p1 = expectOk(await deliveryListViaMcp(client, { limit: 1 }))
    expect(p1.deliveries.map((d) => d.id)).toEqual([dUnk.id])
    const p2 = expectOk(
      await deliveryListViaMcp(client, {
        limit: 1,
        cursor: expectDefined(p1.next_cursor),
      }),
    )
    expect(p2.deliveries.map((d) => d.id)).toEqual([dIdem.id])
    expect(p2.next_cursor).toBeNull()
  })

  it("Group 5: max_attempts=2 retry yielding, max_attempts_exceeded convergence, restart persistence, and manual re-delivery", async () => {
    const workspace = new TestWorkspace({
      sources: [{ source_id: "github-issues" }],
      targets: [
        {
          target_id: "target-idempotent",
          idempotency: "delivery_id",
          max_attempts: 2,
        },
      ],
      lease_ttl: "250ms",
    })
    let proc = await workspace.startHttpProcess()
    let client = await PostPerchMcpClient.connectHttp(proc.url)
    cleanups.push(async () => {
      await client.close()
      await proc.stop()
      workspace.cleanup()
    })

    const source = new SimulatedSource(client, "github-issues")
    const sender = new SimulatedSender(client, "target-idempotent")

    const msg = expectOk(
      await source.create({
        external_id: "g5-msg",
        kind: "issue",
        title: "Retry Yielding",
        content: "Body",
        content_type: "text/plain",
      }),
    ).message

    const d1 = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msg.id,
        target_id: "target-idempotent",
        request_id: "g5-d1",
      }),
    ).delivery
    const d1Attempt1 = expectDefined(expectOk(await sender.claim()).delivery)
    expect(d1Attempt1.id).toBe(d1.id)
    expect(d1Attempt1.attempt_count).toBe(1)

    await delay(30)
    const d2 = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msg.id,
        target_id: "target-idempotent",
        request_id: "g5-d2",
      }),
    ).delivery

    // Wait for D1 lease to expire and requeue (updated_at of D1 > updated_at of D2).
    await delay(320)

    // Next claim MUST pick D2 (older updated_at), then D1 (attempt_count = 2).
    const pickedFirst = expectDefined(expectOk(await sender.claim()).delivery)
    expect(pickedFirst.id).toBe(d2.id)
    expect(pickedFirst.attempt_count).toBe(1)

    const d1Attempt2 = expectDefined(expectOk(await sender.claim()).delivery)
    expect(d1Attempt2.id).toBe(d1.id)
    expect(d1Attempt2.attempt_count).toBe(2)

    // Complete D2, let D1 expire a second time -> unknown (max_attempts_exceeded).
    expectOk(
      await sender.report({
        delivery_id: d2.id,
        claim_id: pickedFirst.claim_id,
        outcome: "delivered",
        receipt: { ok: true },
      }),
    )
    await delay(350)

    const d1Read = expectOk(await deliveryGetViaMcp(client, d1.id))
    const d1Final = expectDeliveryStatus(d1Read.delivery, "unknown")
    expect(d1Final.finalized_by).toBe("lease_expired")
    if (d1Final.finalized_by !== "lease_expired") {
      throw new Error("Expected finalized_by to be lease_expired")
    }
    expect(d1Final.attempt_count).toBe(2)
    expect(d1Final.max_attempts).toBe(2)
    expect(d1Final.claim_id).toBe(d1Attempt2.claim_id)
    expect(d1Final.lease_expires_at).toBe(d1Attempt2.lease_expires_at)
    expect(d1Final.error?.code).toBe("max_attempts_exceeded")

    // Cannot be claimed again, and late report returns claim_not_active.
    expect(expectOk(await sender.claim())).toEqual({
      delivery: null,
      message: null,
    })
    expectErr(
      await sender.report({
        delivery_id: d1.id,
        claim_id: d1Attempt2.claim_id,
        outcome: "delivered",
        receipt: { late: true },
      }),
      "claim_not_active",
    )

    // Restart preserves state; manual re-delivery with new request_id creates fresh delivery.
    await client.close()
    await proc.stop()
    proc = await workspace.startHttpProcess()
    client = await PostPerchMcpClient.connectHttp(proc.url)

    const d1AfterRestart = expectOk(await deliveryGetViaMcp(client, d1.id))
    expect(d1AfterRestart.delivery).toEqual(d1Final)

    const d3 = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msg.id,
        target_id: "target-idempotent",
        request_id: "g5-d3-manual-retry",
      }),
    ).delivery
    expect(d3.id).not.toBe(d1.id)
    expect(d3.attempt_count).toBe(0)
    expect(d3.max_attempts).toBe(2)
  })

  it("Group 6: Outbox events, stateful HTTP SSE subscribe push, Next-Deadline Timer, event_list pagination, Origin & DELETE lifecycle", async () => {
    const { proc, client: writerClient } = await setupServer({
      ...DEFAULT_V2_CONFIG,
      lease_ttl: "250ms",
    })
    const subscriberClient = await PostPerchMcpClient.connectHttp(proc.url)
    cleanups.push(() => subscriberClient.close())

    const specialTargetId = "feishu/ops#1"
    const specialTargetUri = buildTargetPendingUri(specialTargetId)
    expect(specialTargetUri).toBe(
      "postperch://targets/feishu%2Fops%231/pending",
    )

    // Resource discovery & watermark reads.
    const resources = await subscriberClient.listResources()
    expect(resources).toEqual([
      RESOURCE_URI_EVENTS,
      RESOURCE_URI_INBOX,
      "postperch://targets/target-idempotent/pending",
      specialTargetUri,
      "postperch://targets/target-unknown/pending",
    ])
    const templates = await subscriberClient.listResourceTemplates()
    expect(templates).toEqual(["postperch://targets/{target_id}/pending"])

    expect(
      await subscriberClient.readResource<{ latest_seq: number }>(
        RESOURCE_URI_EVENTS,
      ),
    ).toEqual({ latest_seq: 0 })
    expect(
      await subscriberClient.readResource<{ latest_seq: number }>(
        RESOURCE_URI_INBOX,
      ),
    ).toEqual({ latest_seq: 0 })
    expect(
      await subscriberClient.readResource<{
        target_id: string
        latest_seq: number
      }>(specialTargetUri),
    ).toEqual({ target_id: specialTargetId, latest_seq: 0 })

    // Unconfigured target or unknown URI rejected.
    await expect(
      subscriberClient.subscribeResource("postperch://targets/missing/pending"),
    ).rejects.toThrow(/missing|target/i)
    await expect(
      subscriberClient.readResource("postperch://unknown"),
    ).rejects.toThrow(/unknown|resource/i)
    // Idempotent unsubscribe on never-subscribed URI succeeds.
    await subscriberClient.unsubscribeResource(RESOURCE_URI_INBOX)

    // Subscribe to all 3 resource URIs on subscriberClient (opens GET /mcp SSE).
    await subscriberClient.subscribeResource(RESOURCE_URI_INBOX)
    await subscriberClient.subscribeResource(RESOURCE_URI_EVENTS)
    await subscriberClient.subscribeResource(specialTargetUri)
    await delay(50)

    const source = new SimulatedSource(writerClient, "github-issues")
    const sender = new SimulatedSender(subscriberClient, specialTargetId)

    // 1. message_create pushes inbox + events; duplicate message_create pushes nothing.
    const waitInbox = subscriberClient.waitForResourceUpdate(RESOURCE_URI_INBOX)
    const msg = expectOk(
      await source.create({
        external_id: "g6-msg-1",
        kind: "issue",
        title: "Event Driven",
        content: "Push test",
        content_type: "text/plain",
      }),
    ).message
    await waitInbox

    const inboxCountAfterCreate = subscriberClient.resourceUpdates.filter(
      (u) => u === RESOURCE_URI_INBOX,
    ).length
    expectOk(
      await source.create({
        external_id: "g6-msg-1",
        kind: "issue",
        title: "Duplicate",
        content: "Ignored",
        content_type: "text/plain",
      }),
    )
    await delay(80)
    expect(
      subscriberClient.resourceUpdates.filter((u) => u === RESOURCE_URI_INBOX)
        .length,
    ).toBe(inboxCountAfterCreate)

    // 2. delivery_create pushes targets/{encoded}/pending; sender drains via delivery_claim.
    const waitPending1 =
      subscriberClient.waitForResourceUpdate(specialTargetUri)
    const d1 = expectOk(
      await deliveryCreateViaMcp(writerClient, {
        message_id: msg.id,
        target_id: specialTargetId,
        request_id: "g6-req-1",
      }),
    ).delivery
    await waitPending1

    const drained1 = await sender.drainClaims()
    expect(drained1).toHaveLength(1)
    expect(drained1[0]?.delivery.id).toBe(d1.id)

    // 3. Do NOT call any tool while lease expires: Next-Deadline Timer must settle & push pending automatically!
    const waitTimerRequeue = subscriberClient.waitForResourceUpdate(
      specialTargetUri,
      2000,
    )
    await waitTimerRequeue

    const drained2 = await sender.drainClaims()
    expect(drained2).toHaveLength(1)
    expect(drained2[0]?.delivery.attempt_count).toBe(2)

    // 4. Let 2nd attempt expire with NO tool calls: Next-Deadline Timer settles to unknown & pushes events URI.
    const waitTimerExhausted = subscriberClient.waitForResourceUpdate(
      RESOURCE_URI_EVENTS,
      2000,
    )
    await waitTimerExhausted

    const afterExhausted = expectDeliveryStatus(
      expectOk(await deliveryGetViaMcp(writerClient, d1.id)).delivery,
      "unknown",
    )
    expect(afterExhausted.error?.code).toBe("max_attempts_exceeded")

    // Verify watermark read reflects latest seq for specialTargetUri.
    const targetWatermark = await subscriberClient.readResource<{
      target_id: string
      latest_seq: number
    }>(specialTargetUri)
    expect(targetWatermark.target_id).toBe(specialTargetId)
    expect(targetWatermark.latest_seq).toBeGreaterThan(0)

    // 5. Filtered multi-page event_list catch-up via next_after_seq has zero missed events.
    const allDeliveryEvents = expectOk(
      await eventListViaMcp(writerClient, {
        types: ["delivery.pending", "delivery.claimed", "delivery.unknown"],
        source_id: "github-issues",
        limit: 100,
      }),
    ).events

    const pagedIds: number[] = []
    let afterSeq = 0
    for (;;) {
      const page = expectOk(
        await eventListViaMcp(writerClient, {
          after_seq: afterSeq,
          types: ["delivery.pending", "delivery.claimed", "delivery.unknown"],
          source_id: "github-issues",
          limit: 2,
        }),
      )
      for (const ev of page.events) {
        pagedIds.push(ev.seq)
      }
      afterSeq = page.next_after_seq
      if (!page.has_more) {
        break
      }
    }
    expect(pagedIds).toEqual(allDeliveryEvents.map((e) => e.seq))
    expect(
      allDeliveryEvents.every((e) => e.source_id === "github-issues"),
    ).toBe(true)

    // 6. Origin validation (non-loopback -> 403; loopback -> allowed) and DELETE /mcp session termination -> 404.
    const evilOriginRes = await fetch(proc.url, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "Origin": "https://evil.example",
      },
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "ping" }),
    })
    expect(evilOriginRes.status).toBe(403)

    const loopbackOriginRes = await fetch(proc.url, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
        "Origin": "http://127.0.0.1:9999",
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method: "initialize",
        params: {
          protocolVersion: "2025-03-26",
          capabilities: {},
          clientInfo: { name: "origin-check", version: "0.2" },
        },
      }),
    })
    expect(loopbackOriginRes.status).toBe(200)
    const tempSessionId = loopbackOriginRes.headers.get("mcp-session-id")
    if (tempSessionId) {
      await fetch(proc.url, {
        method: "DELETE",
        headers: { "Mcp-Session-Id": tempSessionId },
      })
    }

    const terminatedSessionId = expectDefined(subscriberClient.sessionId)
    await subscriberClient.terminateHttpSession()
    const updatesBefore = subscriberClient.resourceUpdates.length

    expectOk(
      await source.create({
        external_id: "g6-after-delete",
        kind: "issue",
        title: "After DELETE",
        content: "No push expected",
        content_type: "text/plain",
      }),
    )
    await delay(100)
    expect(subscriberClient.resourceUpdates.length).toBe(updatesBefore)

    // Reusing the terminated Mcp-Session-Id returns 404.
    const staleSessionRes = await fetch(proc.url, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
        "Mcp-Session-Id": terminatedSessionId,
      },
      body: JSON.stringify({ jsonrpc: "2.0", id: 2, method: "tools/list" }),
    })
    expect(staleSessionRes.status).toBe(404)

    // 7. Non-canonical percent-encoding subscription dedup & unsubscribe, plus 406/413 initialize guards.
    const altSubClient = await PostPerchMcpClient.connectHttp(proc.url)
    cleanups.push(() => altSubClient.close())
    const lowerUri = "postperch://targets/feishu%2fops%231/pending"
    const encodedCharUri = "postperch://targets/%66eishu%2Fops%231/pending"
    await altSubClient.subscribeResource(lowerUri)
    await altSubClient.subscribeResource(encodedCharUri)
    await delay(50)

    const waitAltPush = altSubClient.waitForResourceUpdate(encodedCharUri)
    expectOk(
      await deliveryCreateViaMcp(writerClient, {
        message_id: msg.id,
        target_id: specialTargetId,
        request_id: "g6-non-canonical-sub",
      }),
    )
    await waitAltPush
    await delay(60)
    // Both alternate encodings deduplicated into a single subscription -> exactly 1 notification.
    expect(altSubClient.resourceUpdates).toEqual([encodedCharUri])

    // Unsubscribing via canonical URI clears the deduplicated subscription.
    await altSubClient.unsubscribeResource(specialTargetUri)
    expectOk(
      await deliveryCreateViaMcp(writerClient, {
        message_id: msg.id,
        target_id: specialTargetId,
        request_id: "g6-after-canonical-unsub",
      }),
    )
    await delay(80)
    expect(altSubClient.resourceUpdates).toEqual([encodedCharUri])

    // Missing Accept header on initialize fails cleanly with 406; > 4 MiB body returns 413.
    const missingAcceptRes = await fetch(proc.url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 1,
        method: "initialize",
        params: {
          protocolVersion: "2025-03-26",
          capabilities: {},
          clientInfo: { name: "bad-accept", version: "0.2" },
        },
      }),
    })
    expect(missingAcceptRes.status).toBe(406)

    const oversizedRes = await fetch(proc.url, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream",
      },
      body: "x".repeat(4 * 1024 * 1024 + 128),
    })
    expect(oversizedRes.status).toBe(413)
  })
})
