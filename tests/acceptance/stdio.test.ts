import { afterEach, describe, expect, it } from "vitest"
import {
  createDeliveryViaMcp,
  expectDefined,
  expectErr,
  expectOk,
  getMessageViaMcp,
  PostPerchMcpClient,
  SimulatedSender,
  SimulatedTarget,
  TestWorkspace,
} from "../harness/simulators.js"

describe("PostPerch v0.1 stdio transport smoke & trusted source binding", () => {
  const cleanups: Array<() => Promise<void>> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn) {
        await fn()
      }
    }
  })

  it("exposes all 5 tools, enforces bound source_id, and runs full relay flow over stdio", async () => {
    const workspace = new TestWorkspace({
      sources: [{ source_id: "github-issues" }, { source_id: "feishu-inbox" }],
      targets: [{ target_id: "target-idem", idempotency: "delivery_id" }],
      lease_ttl: "5s",
    })
    const client = await PostPerchMcpClient.connectStdio([
      "--config",
      workspace.configPath,
      "--db",
      workspace.dbPath,
      "--transport",
      "stdio",
      "--bound-source",
      "github-issues",
    ])
    cleanups.push(async () => {
      await client.close()
      workspace.cleanup()
    })

    const tools = await client.listTools()
    expect(tools).toEqual([
      "submit_message",
      "get_message",
      "create_delivery",
      "claim_delivery",
      "report_delivery",
    ])

    const submitted = expectOk(
      await client.callTool<{
        message: { id: string; source_id: string }
        deduplicated: boolean
      }>("submit_message", {
        external_id: "stdio-1",
        kind: "issue",
        title: "Stdio end-to-end",
        content: "Hello via stdio",
        content_type: "text/plain",
      }),
    )
    expect(submitted.deduplicated).toBe(false)
    expect(submitted.message.source_id).toBe("github-issues")

    expectErr(
      await client.callTool("submit_message", {
        source_id: "feishu-inbox",
        external_id: "stdio-2",
        kind: "issue",
        title: "Conflict",
        content: "Body",
        content_type: "text/plain",
      }),
      "invalid_argument",
    )

    expectOk(
      await createDeliveryViaMcp(client, {
        message_id: submitted.message.id,
        target_id: "target-idem",
        request_id: "stdio-req-1",
      }),
    )

    const sender = new SimulatedSender(client, "target-idem")
    const target = new SimulatedTarget("target-idem", true)
    const claimed = expectOk(await sender.claim())
    const claimedDelivery = expectDefined(claimed.delivery)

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

    const readback = expectOk(
      await getMessageViaMcp(client, submitted.message.id),
    )
    expect(readback.deliveries).toHaveLength(1)
    expect(readback.deliveries[0]?.status).toBe("delivered")
  })
})
