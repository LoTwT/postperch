import { afterEach, describe, expect, it } from "vitest"
import type { RawPostPerchConfig } from "../../src/domain/config.js"
import {
  delay,
  deliveryCreateViaMcp,
  expectDefined,
  expectDeliveryStatus,
  expectErr,
  expectOk,
  messageGetViaMcp,
  PostPerchMcpClient,
  type RunningHttpProcess,
  SimulatedSender,
  SimulatedSource,
  SimulatedTarget,
  TestWorkspace,
} from "../harness/simulators.js"

const DEFAULT_CONFIG: RawPostPerchConfig = {
  sources: [{ source_id: "github-issues" }, { source_id: "feishu-inbox" }],
  targets: [
    { target_id: "target-idempotent", idempotency: "delivery_id" },
    { target_id: "target-unknown" },
  ],
  lease_ttl: "400ms",
}

describe("PostPerch v0.1 regression acceptance criteria (v0.2 HTTP MCP)", () => {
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
    config: RawPostPerchConfig = DEFAULT_CONFIG,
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

  it("Group 1: inbound submission, validation, and readback", async () => {
    const { client } = await setupServer()
    const source = new SimulatedSource(client, "github-issues")

    const submitted = expectOk(
      await source.create({
        external_id: "issue-42",
        kind: "github.issue",
        title: "Support lease expiry recovery",
        content: "Detailed issue body",
        content_type: "text/markdown",
        occurred_at: "2026-11-30T10:00:00+08:00",
        original_url: "https://github.com/LoTwT/postperch/issues/42",
        metadata: { repo: "LoTwT/postperch", labels: ["v0.1"] },
      }),
    )

    expect(submitted.deduplicated).toBe(false)
    expect(submitted.message.id).toBeTruthy()
    expect(submitted.message.received_at.endsWith("Z")).toBe(true)
    expect(submitted.message.read_status).toBe("unread")
    expect(submitted.message.triage_status).toBe("untriaged")
    expect(submitted.message.labels).toEqual([])

    const readback = expectOk(
      await messageGetViaMcp(client, submitted.message.id),
    )
    expect(readback.message).toEqual(submitted.message)
    expect(readback.deliveries).toEqual([])

    const invalidCases: Array<Record<string, unknown>> = [
      {
        source_id: "unconfigured-source",
        external_id: "bad-1",
        kind: "issue",
        title: "t",
        content: "c",
        content_type: "text/plain",
      },
      {
        source_id: "github-issues",
        external_id: "bad-2",
        kind: "issue",
        title: "t",
        content: "c",
        content_type: "application/json",
      },
      {
        source_id: "github-issues",
        external_id: "bad-3",
        kind: "issue",
        title: "t",
        content: "c",
        content_type: "text/plain",
        metadata: ["not-an-object"],
      },
      {
        source_id: "github-issues",
        external_id: "bad-4",
        kind: "issue",
        title: "t",
        content: "c",
        content_type: "text/plain",
        id: "client-supplied-id",
      },
      {
        source_id: "github-issues",
        external_id: "bad-5",
        kind: "issue",
        title: "t",
        content: "c",
        content_type: "text/plain",
        received_at: "2026-11-30T08:00:00Z",
      },
    ]

    for (const badPayload of invalidCases) {
      expectErr(
        await client.callTool("message_create", badPayload),
        "invalid_argument",
      )
    }

    expectErr(await messageGetViaMcp(client, "client-supplied-id"), "not_found")
  })

  it("Group 2: inbound idempotency (concurrent & modified payload) and source isolation", async () => {
    const { proc, client } = await setupServer()
    const client2 = await PostPerchMcpClient.connectHttp(proc.url)
    cleanups.push(() => client2.close())

    const sourceA1 = new SimulatedSource(client, "github-issues")
    const sourceA2 = new SimulatedSource(client2, "github-issues")
    const sourceB = new SimulatedSource(client, "feishu-inbox")

    const [r1, r2] = await Promise.all([
      sourceA1.create({
        external_id: "same-ext-id",
        kind: "issue",
        title: "Original Snapshot",
        content: "Original Content",
        content_type: "text/plain",
      }),
      sourceA2.create({
        external_id: "same-ext-id",
        kind: "issue",
        title: "Original Snapshot",
        content: "Original Content",
        content_type: "text/plain",
      }),
    ])
    const c1 = expectOk(r1)
    const c2 = expectOk(r2)

    expect(c1.message.id).toBe(c2.message.id)
    expect(
      [c1.deduplicated, c2.deduplicated].toSorted(
        (a, b) => Number(a) - Number(b),
      ),
    ).toEqual([false, true])

    const changedRetry = expectOk(
      await sourceA1.create({
        external_id: "same-ext-id",
        kind: "issue",
        title: "Mutated Title",
        content: "Mutated Content",
        content_type: "text/markdown",
      }),
    )
    expect(changedRetry.deduplicated).toBe(true)
    expect(changedRetry.message).toEqual(c1.message)

    const otherSource = expectOk(
      await sourceB.create({
        external_id: "same-ext-id",
        kind: "chat",
        title: "Feishu Message",
        content: "Independent body",
        content_type: "text/plain",
      }),
    )
    expect(otherSource.deduplicated).toBe(false)
    expect(otherSource.message.id).not.toBe(c1.message.id)
  })

  it("Group 3: explicit delivery, create idempotency/conflict, claim, and report idempotency/conflict", async () => {
    const { client } = await setupServer()
    const source = new SimulatedSource(client, "github-issues")
    const sender = new SimulatedSender(client, "target-idempotent")
    const target = new SimulatedTarget("target-idempotent", true)

    const m1 = expectOk(
      await source.create({
        external_id: "m-1",
        kind: "issue",
        title: "First",
        content: "Body 1",
        content_type: "text/plain",
      }),
    )
    const m2 = expectOk(
      await source.create({
        external_id: "m-2",
        kind: "issue",
        title: "Second",
        content: "Body 2",
        content_type: "text/plain",
      }),
    )

    expect(expectOk(await sender.claim())).toEqual({
      delivery: null,
      message: null,
    })

    expectErr(
      await deliveryCreateViaMcp(client, {
        message_id: m1.message.id,
        target_id: "missing-target",
        request_id: "req-bad",
      }),
      "invalid_argument",
    )
    expectErr(
      await client.callTool("delivery_claim", { target_id: "missing-target" }),
      "invalid_argument",
    )

    const d1 = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: m1.message.id,
        target_id: "target-idempotent",
        request_id: "req-1",
      }),
    )
    expect(d1.deduplicated).toBe(false)
    expect(d1.delivery.status).toBe("pending")
    expect(d1.delivery.attempt_count).toBe(0)
    expect(d1.delivery.max_attempts).toBe(3)

    const d1Retry = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: m1.message.id,
        target_id: "target-idempotent",
        request_id: "req-1",
      }),
    )
    expect(d1Retry.deduplicated).toBe(true)
    expect(d1Retry.delivery.id).toBe(d1.delivery.id)

    expectErr(
      await deliveryCreateViaMcp(client, {
        message_id: m2.message.id,
        target_id: "target-idempotent",
        request_id: "req-1",
      }),
      "conflict",
    )
    expectErr(
      await deliveryCreateViaMcp(client, {
        message_id: m1.message.id,
        target_id: "target-unknown",
        request_id: "req-1",
      }),
      "conflict",
    )

    const d2 = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: m1.message.id,
        target_id: "target-unknown",
        request_id: "req-2",
      }),
    )
    expect(d2.deduplicated).toBe(false)
    expect(d2.delivery.id).not.toBe(d1.delivery.id)
    expect(d2.delivery.max_attempts).toBe(1)

    const claimed = expectOk(await sender.claim())
    const claimedDelivery = expectDefined(claimed.delivery)
    expect(claimedDelivery.id).toBe(d1.delivery.id)
    expect(claimedDelivery.attempt_count).toBe(1)
    expect(claimed.message).toEqual(m1.message)

    const receipt = target.deliver(
      claimedDelivery.id,
      expectDefined(claimed.message),
    )
    expectOk(
      await sender.report({
        delivery_id: claimedDelivery.id,
        claim_id: claimedDelivery.claim_id,
        outcome: "delivered",
        receipt,
      }),
    )

    const readback = expectOk(await messageGetViaMcp(client, m1.message.id))
    const finalized = expectDeliveryStatus(
      readback.deliveries.find((item) => item.id === d1.delivery.id),
      "delivered",
    )
    expect(finalized.finalized_by).toBe("sender")
    expect(finalized.receipt).toEqual(receipt)
    expect("lease_expires_at" in finalized).toBe(false)

    await delay(500)
    const idempotentRetry = expectOk(
      await sender.report({
        delivery_id: claimedDelivery.id,
        claim_id: claimedDelivery.claim_id,
        outcome: "delivered",
        receipt: {
          delivery_id: receipt.delivery_id,
          accepted_seq: receipt.accepted_seq,
          target_id: receipt.target_id,
        },
      }),
    )
    expect(idempotentRetry.delivery).toEqual(finalized)

    expectErr(
      await sender.report({
        delivery_id: claimedDelivery.id,
        claim_id: claimedDelivery.claim_id,
        outcome: "failed",
        error: { code: "late_fail", message: "changed mind" },
      }),
      "conflict",
    )
    expectErr(
      await sender.report({
        delivery_id: claimedDelivery.id,
        claim_id: claimedDelivery.claim_id,
        outcome: "delivered",
        receipt: { ...receipt, extra: "mutated" },
      }),
      "conflict",
    )
  })

  it("Group 4: concurrent claim, lease expiry recovery, unknown target expiry, and late report rejection", async () => {
    const { proc, client } = await setupServer({
      ...DEFAULT_CONFIG,
      lease_ttl: "250ms",
    })
    const client2 = await PostPerchMcpClient.connectHttp(proc.url)
    cleanups.push(() => client2.close())

    const source = new SimulatedSource(client, "github-issues")
    const sender1 = new SimulatedSender(client, "target-idempotent")
    const sender2 = new SimulatedSender(client2, "target-idempotent")
    const unknownSender = new SimulatedSender(client, "target-unknown")
    const idempotentTarget = new SimulatedTarget("target-idempotent", true)

    const msg = expectOk(
      await source.create({
        external_id: "group-4-msg",
        kind: "issue",
        title: "Concurrency and leases",
        content: "Body",
        content_type: "text/plain",
      }),
    ).message

    expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msg.id,
        target_id: "target-idempotent",
        request_id: "g4-idem",
      }),
    )
    expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msg.id,
        target_id: "target-unknown",
        request_id: "g4-unk",
      }),
    )

    const [r1, r2] = await Promise.all([sender1.claim(), sender2.claim()])
    const claimedList = [expectOk(r1).delivery, expectOk(r2).delivery].filter(
      (item) => item !== null,
    )
    expect(claimedList).toHaveLength(1)
    const firstClaim = expectDefined(claimedList[0])

    const firstReceipt = idempotentTarget.deliver(firstClaim.id, msg)
    expect(idempotentTarget.accepted).toHaveLength(1)

    await delay(350)
    expectErr(
      await sender1.report({
        delivery_id: firstClaim.id,
        claim_id: firstClaim.claim_id,
        outcome: "delivered",
        receipt: firstReceipt,
      }),
      "claim_not_active",
    )

    const afterLate = expectOk(await messageGetViaMcp(client, msg.id))
    expectDeliveryStatus(
      afterLate.deliveries.find((item) => item.id === firstClaim.id),
      "pending",
    )

    const [re1, re2] = await Promise.all([sender1.claim(), sender2.claim()])
    const reclaimedList = [
      expectOk(re1).delivery,
      expectOk(re2).delivery,
    ].filter((item) => item !== null)
    expect(reclaimedList).toHaveLength(1)
    const secondClaim = expectDefined(reclaimedList[0])
    expect(secondClaim.claim_id).not.toBe(firstClaim.claim_id)
    expect(secondClaim.attempt_count).toBe(2)

    const secondReceipt = idempotentTarget.deliver(secondClaim.id, msg)
    expect(idempotentTarget.accepted).toHaveLength(1)

    expectOk(
      await sender2.report({
        delivery_id: secondClaim.id,
        claim_id: secondClaim.claim_id,
        outcome: "delivered",
        receipt: secondReceipt,
      }),
    )

    expectErr(
      await sender1.report({
        delivery_id: firstClaim.id,
        claim_id: firstClaim.claim_id,
        outcome: "failed",
        error: { code: "stale", message: "too late" },
      }),
      "claim_not_active",
    )

    const unkClaim = expectDefined(
      expectOk(await unknownSender.claim()).delivery,
    )
    await delay(350)

    const readExpiredUnk = expectOk(await messageGetViaMcp(client, msg.id))
    const settledUnk = expectDeliveryStatus(
      readExpiredUnk.deliveries.find((item) => item.id === unkClaim.id),
      "unknown",
    )
    expect(settledUnk.finalized_by).toBe("lease_expired")
    expect(settledUnk.claim_id).toBe(unkClaim.claim_id)
    expect(settledUnk.error?.code).toBe("lease_expired")

    expect(expectOk(await unknownSender.claim())).toEqual({
      delivery: null,
      message: null,
    })

    expectErr(
      await unknownSender.report({
        delivery_id: unkClaim.id,
        claim_id: unkClaim.claim_id,
        outcome: "unknown",
      }),
      "claim_not_active",
    )
  })

  it("Group 5: restart persistence, startup recovery, continuation, and terminal state distinction", async () => {
    const workspace = new TestWorkspace({
      ...DEFAULT_CONFIG,
      lease_ttl: "2000ms",
    })
    let proc = await workspace.startHttpProcess()
    let client = await PostPerchMcpClient.connectHttp(proc.url)
    cleanups.push(async () => {
      await client.close()
      await proc.stop()
      workspace.cleanup()
    })

    const source = new SimulatedSource(client, "github-issues")
    const idemSender = new SimulatedSender(client, "target-idempotent")
    const unkSender = new SimulatedSender(client, "target-unknown")

    const submitted = expectOk(
      await source.create({
        external_id: "restart-msg-1",
        kind: "issue",
        title: "Survives Restart",
        content: "Durable payload",
        content_type: "text/markdown",
      }),
    )
    const msgId = submitted.message.id

    expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msgId,
        target_id: "target-idempotent",
        request_id: "restart-exp-idem",
      }),
    )
    expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msgId,
        target_id: "target-unknown",
        request_id: "restart-exp-unk",
      }),
    )

    expectDefined(expectOk(await idemSender.claim()).delivery)
    expectDefined(expectOk(await unkSender.claim()).delivery)

    await delay(1200)
    expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msgId,
        target_id: "target-idempotent",
        request_id: "restart-valid",
      }),
    )
    const dPending = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msgId,
        target_id: "target-unknown",
        request_id: "restart-pending",
      }),
    )

    const validClaim = expectDefined(
      expectOk(await idemSender.claim()).delivery,
    )

    await client.close()
    await proc.stop()
    await delay(1000)

    proc = await workspace.startHttpProcess()
    client = await PostPerchMcpClient.connectHttp(proc.url)
    const sourceAfter = new SimulatedSource(client, "github-issues")
    const idemSenderAfter = new SimulatedSender(client, "target-idempotent")
    const unkSenderAfter = new SimulatedSender(client, "target-unknown")

    expectOk(
      await idemSenderAfter.report({
        delivery_id: validClaim.id,
        claim_id: validClaim.claim_id,
        outcome: "delivered",
        receipt: { ack: "after-restart" },
      }),
    )

    const afterRestart = expectOk(await messageGetViaMcp(client, msgId))
    expect(afterRestart.message).toEqual(submitted.message)

    const byReq = new Map(afterRestart.deliveries.map((d) => [d.request_id, d]))
    expectDeliveryStatus(byReq.get("restart-exp-idem"), "pending")
    const settledExpUnk = expectDeliveryStatus(
      byReq.get("restart-exp-unk"),
      "unknown",
    )
    expect(settledExpUnk.finalized_by).toBe("lease_expired")
    expectDeliveryStatus(byReq.get("restart-valid"), "delivered")
    expectDeliveryStatus(byReq.get("restart-pending"), "pending")

    const replayMsg = expectOk(
      await sourceAfter.create({
        external_id: "restart-msg-1",
        kind: "issue",
        title: "Different",
        content: "Different",
        content_type: "text/plain",
      }),
    )
    expect(replayMsg.deduplicated).toBe(true)
    expect(replayMsg.message.id).toBe(msgId)

    const replayDel = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msgId,
        target_id: "target-unknown",
        request_id: "restart-pending",
      }),
    )
    expect(replayDel.deduplicated).toBe(true)
    expect(replayDel.delivery.id).toBe(dPending.delivery.id)

    const pendingClaim = expectDefined(
      expectOk(await unkSenderAfter.claim()).delivery,
    )
    expect(pendingClaim.id).toBe(dPending.delivery.id)
    expectOk(
      await unkSenderAfter.report({
        delivery_id: pendingClaim.id,
        claim_id: pendingClaim.claim_id,
        outcome: "delivered",
        receipt: { completed: true },
      }),
    )

    expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msgId,
        target_id: "target-unknown",
        request_id: "term-failed",
      }),
    )
    expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: msgId,
        target_id: "target-unknown",
        request_id: "term-sender-unknown",
      }),
    )

    const cFail = expectDefined(expectOk(await unkSenderAfter.claim()).delivery)
    expectOk(
      await unkSenderAfter.report({
        delivery_id: cFail.id,
        claim_id: cFail.claim_id,
        outcome: "failed",
        error: { code: "downstream_400", message: "Rejected by target" },
      }),
    )

    const cSenderUnk = expectDefined(
      expectOk(await unkSenderAfter.claim()).delivery,
    )
    expectOk(
      await unkSenderAfter.report({
        delivery_id: cSenderUnk.id,
        claim_id: cSenderUnk.claim_id,
        outcome: "unknown",
        error: { code: "network_timeout", message: "Timed out awaiting ack" },
      }),
    )

    const finalRead = expectOk(await messageGetViaMcp(client, msgId))
    const finalByReq = new Map(
      finalRead.deliveries.map((d) => [d.request_id, d]),
    )

    const failRec = expectDeliveryStatus(
      finalByReq.get("term-failed"),
      "failed",
    )
    expect(failRec.finalized_by).toBe("sender")
    expect(failRec.error.code).toBe("downstream_400")
    expect("lease_expires_at" in failRec).toBe(false)

    const senderUnkRec = expectDeliveryStatus(
      finalByReq.get("term-sender-unknown"),
      "unknown",
    )
    expect(senderUnkRec.finalized_by).toBe("sender")
    expect(senderUnkRec.error?.code).toBe("network_timeout")
    expect("lease_expires_at" in senderUnkRec).toBe(false)

    const expiredUnkRec = expectDeliveryStatus(
      finalByReq.get("restart-exp-unk"),
      "unknown",
    )
    expect(expiredUnkRec.finalized_by).toBe("lease_expired")
    expect(expiredUnkRec.error?.code).toBe("lease_expired")
    expect("lease_expires_at" in expiredUnkRec).toBe(true)

    expect(expectOk(await unkSenderAfter.claim())).toEqual({
      delivery: null,
      message: null,
    })

    // Terminal states cannot be overwritten by conflicting or unrelated reports.
    expectErr(
      await unkSenderAfter.report({
        delivery_id: cFail.id,
        claim_id: cFail.claim_id,
        outcome: "delivered",
        receipt: { override: true },
      }),
      "conflict",
    )
    expectErr(
      await unkSenderAfter.report({
        delivery_id: cSenderUnk.id,
        claim_id: cSenderUnk.claim_id,
        outcome: "delivered",
        receipt: { override: true },
      }),
      "conflict",
    )
    expectErr(
      await unkSenderAfter.report({
        delivery_id: cFail.id,
        claim_id: "unrelated-claim-id",
        outcome: "delivered",
        receipt: { override: true },
      }),
      "claim_not_active",
    )
  })
})
