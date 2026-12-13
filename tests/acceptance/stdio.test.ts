import { readFileSync } from "node:fs"
import { afterEach, describe, expect, it } from "vitest"
import { RESOURCE_URI_INBOX } from "../../src/domain/events.js"
import {
  deliveryCreateViaMcp,
  expectDefined,
  expectErr,
  expectOk,
  messageGetViaMcp,
  PostPerchMcpClient,
  SimulatedSender,
  SimulatedTarget,
  TestWorkspace,
} from "../harness/simulators.js"

describe("PostPerch v0.2 stdio transport smoke, trusted source binding, and subscription", () => {
  const cleanups: Array<() => Promise<void>> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn) {
        await fn()
      }
    }
  })

  it("exposes all 11 tools, enforces bound source_id, pushes inbox updates, and runs full relay flow over stdio", async () => {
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

    const rootPkg = JSON.parse(
      readFileSync(new URL("../../package.json", import.meta.url), "utf8"),
    ) as { version: string }
    expect(client.serverVersion).toEqual({
      name: "postperch",
      version: rootPkg.version,
    })

    const tools = await client.listTools()
    expect(tools).toEqual([
      "message_create",
      "message_get",
      "message_list",
      "message_set_read",
      "message_triage",
      "delivery_create",
      "delivery_get",
      "delivery_list",
      "delivery_claim",
      "delivery_report",
      "event_list",
    ])

    await client.subscribeResource(RESOURCE_URI_INBOX)
    const inboxBefore = await client.readResource<{ latest_seq: number }>(
      RESOURCE_URI_INBOX,
    )
    expect(inboxBefore).toEqual({ latest_seq: 0 })

    const waitInboxPush = client.waitForResourceUpdate(RESOURCE_URI_INBOX)
    const submitted = expectOk(
      await client.callTool<{
        message: { id: string; source_id: string }
        deduplicated: boolean
      }>("message_create", {
        external_id: "stdio-1",
        kind: "issue",
        title: "Stdio end-to-end",
        content: "Hello via stdio",
        content_type: "text/plain",
      }),
    )
    expect(submitted.deduplicated).toBe(false)
    expect(submitted.message.source_id).toBe("github-issues")

    await waitInboxPush
    const inboxAfter = await client.readResource<{ latest_seq: number }>(
      RESOURCE_URI_INBOX,
    )
    expect(inboxAfter.latest_seq).toBeGreaterThan(0)

    expectErr(
      await client.callTool("message_create", {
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
      await deliveryCreateViaMcp(client, {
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
      await messageGetViaMcp(client, submitted.message.id),
    )
    expect(readback.deliveries).toHaveLength(1)
    expect(readback.deliveries[0]?.status).toBe("delivered")
  })
})
