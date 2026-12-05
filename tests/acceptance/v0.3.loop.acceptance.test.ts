import { type ChildProcess, spawn } from "node:child_process"
import { createServer, type Server as HttpServer } from "node:http"
import type { AddressInfo } from "node:net"
import { resolve } from "node:path"
import { afterEach, describe, expect, it } from "vitest"
import {
  deliveryCreateViaMcp,
  deliveryGetViaMcp,
  expectDeliveryStatus,
  expectOk,
  messageListViaMcp,
  messageTriageViaMcp,
  PostPerchMcpClient,
  TestWorkspace,
} from "../harness/simulators.js"

const RSS_SOURCE_CLI = resolve("plugins/rss-source/dist/cli.js")
const WEBHOOK_TARGET_CLI = resolve("plugins/webhook-target/dist/cli.js")

const LOOP_RSS_FIXTURE = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>PostPerch Loop Fixture</title>
    <item>
      <guid>cve-2026-9999</guid>
      <title>紧急告警：Security Advisory CVE-2026-9999</title>
      <link>/advisories/cve-2026-9999</link>
      <pubDate>Sat, 05 Dec 2026 06:00:00 GMT</pubDate>
      <description><![CDATA[<p>Upgrade <strong>immediately</strong> to patch remote code execution.</p>]]></description>
      <category>security</category>
    </item>
    <item>
      <guid>newsletter-42</guid>
      <title>Weekly Marketing Newsletter #42</title>
      <link>https://marketing.example/news/42</link>
      <pubDate>Sat, 05 Dec 2026 05:00:00 GMT</pubDate>
      <description><![CDATA[<p>Check out our latest promos and webinars.</p>]]></description>
      <category>promo</category>
    </item>
  </channel>
</rss>`

function runCliOnce(
  entry: string,
  args: string[],
): Promise<{ code: number; stderr: string }> {
  return new Promise((resolveRun, rejectRun) => {
    const child = spawn(process.execPath, [entry, ...args], {
      stdio: ["ignore", "pipe", "pipe"],
    })
    let stderr = ""
    child.stderr?.on("data", (chunk: Buffer) => {
      stderr += chunk.toString("utf8")
    })
    child.once("error", rejectRun)
    child.once("exit", (code) => {
      resolveRun({ code: code ?? 1, stderr })
    })
  })
}

function startWebhookPluginProcess(
  args: string[],
): Promise<{ stop(): Promise<void> }> {
  return new Promise((resolveReady, rejectReady) => {
    const child: ChildProcess = spawn(
      process.execPath,
      [WEBHOOK_TARGET_CLI, ...args],
      { stdio: ["ignore", "pipe", "pipe"] },
    )
    let stderr = ""
    let settled = false
    const onData = (chunk: Buffer) => {
      stderr += chunk.toString("utf8")
      for (const line of stderr.split("\n")) {
        if (!line.trim().startsWith("{")) {
          continue
        }
        try {
          const parsed = JSON.parse(line) as { event?: string }
          if (parsed.event === "worker_connected") {
            settled = true
            child.stderr?.off("data", onData)
            resolveReady({
              stop() {
                return new Promise<void>((resolveStop) => {
                  if (child.exitCode !== null || child.signalCode !== null) {
                    resolveStop()
                    return
                  }
                  child.once("exit", () => resolveStop())
                  child.kill("SIGTERM")
                })
              },
            })
            return
          }
        } catch {
          // Wait for full JSON line.
        }
      }
    }
    child.stderr?.on("data", onData)
    child.once("exit", (code) => {
      if (!settled) {
        rejectReady(
          new Error(
            `webhook-target exited early (code=${String(code)}): ${stderr}`,
          ),
        )
      }
    })
  })
}

async function waitFor(
  predicate: () => Promise<boolean> | boolean,
  timeoutMs = 5000,
): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (Date.now() < deadline) {
    if (await predicate()) {
      return
    }
    await new Promise((r) => setTimeout(r, 25))
  }
  throw new Error(`Timed out after ${timeoutMs}ms waiting for condition`)
}

describe("PostPerch v0.3 deterministic E2E closed loop (no LLM)", () => {
  const cleanups: Array<() => Promise<void>> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn) {
        await fn()
      }
    }
  })

  it("runs local RSS fixture -> rss-source CLI -> deterministic triage -> webhook-target CLI (pure SSE push, envelope & UTF-8 ntfy) -> local sink", async () => {
    const sinkHits: Array<{
      path: string
      headers: Record<string, string | string[] | undefined>
      body: string
    }> = []

    const httpFixture: HttpServer = createServer((req, res) => {
      const chunks: Buffer[] = []
      req.on("data", (chunk: Buffer) => chunks.push(chunk))
      req.on("end", () => {
        const path = req.url ?? "/"
        if (req.method === "GET" && path === "/feed.xml") {
          res.writeHead(200, {
            "Content-Type": "application/rss+xml; charset=utf-8",
          })
          res.end(LOOP_RSS_FIXTURE)
          return
        }
        if (req.method === "POST" && (path === "/sink" || path === "/ntfy")) {
          sinkHits.push({
            path,
            headers: req.headers,
            body: Buffer.concat(chunks).toString("utf8"),
          })
          res.writeHead(200, { "Content-Type": "application/json" })
          res.end(JSON.stringify({ accepted: true }))
          return
        }
        res.writeHead(404)
        res.end("not found")
      })
    })
    await new Promise<void>((r) =>
      httpFixture.listen(0, "127.0.0.1", () => r()),
    )
    const fixturePort = (httpFixture.address() as AddressInfo).port
    const baseUrl = `http://127.0.0.1:${fixturePort}`
    cleanups.push(
      () =>
        new Promise<void>((r) => {
          httpFixture.close(() => r())
          httpFixture.closeAllConnections()
        }),
    )

    const workspace = new TestWorkspace({
      sources: [{ source_id: "rss-inbox" }],
      targets: [
        {
          target_id: "webhook-alerts",
          idempotency: "delivery_id",
          max_attempts: 2,
        },
        { target_id: "ntfy-alerts" },
      ],
      lease_ttl: "2s",
    })
    cleanups.push(async () => {
      workspace.cleanup()
    })
    const gateway = await workspace.startHttpProcess()
    cleanups.push(() => gateway.stop())
    const client = await PostPerchMcpClient.connectHttp(gateway.url)
    cleanups.push(() => client.close())

    // Disable fallback polling (--fallback-poll 0) so delivery proves pure SSE push wakeup.
    const envelopePlugin = await startWebhookPluginProcess([
      "--postperch-url",
      gateway.url,
      "--target-id",
      "webhook-alerts",
      "--webhook-url",
      `${baseUrl}/sink`,
      "--idempotency",
      "delivery_id",
      "--lease-ttl",
      "2s",
      "--timeout",
      "600ms",
      "--fallback-poll",
      "0",
    ])
    cleanups.push(() => envelopePlugin.stop())

    const ntfyPlugin = await startWebhookPluginProcess([
      "--postperch-url",
      gateway.url,
      "--target-id",
      "ntfy-alerts",
      "--webhook-url",
      `${baseUrl}/ntfy`,
      "--idempotency",
      "unknown",
      "--format",
      "ntfy",
      "--lease-ttl",
      "2s",
      "--timeout",
      "600ms",
      "--fallback-poll",
      "0",
    ])
    cleanups.push(() => ntfyPlugin.stop())

    // 1. Ingest via real rss-source CLI (--once).
    const rssRun1 = await runCliOnce(RSS_SOURCE_CLI, [
      "--postperch-url",
      gateway.url,
      "--source-id",
      "rss-inbox",
      "--feed",
      `${baseUrl}/feed.xml`,
      "--once",
    ])
    expect(rssRun1.code).toBe(0)

    // 2. Deterministic middle layer: list untriaged messages, dismiss noise, triage & deliver signal.
    const inbox = expectOk(
      await messageListViaMcp(client, {
        source_id: "rss-inbox",
        triage_status: "untriaged",
      }),
    )
    expect(inbox.messages).toHaveLength(2)

    const securityMsg = inbox.messages.find((m) => m.title.includes("CVE-2026"))
    const noiseMsg = inbox.messages.find((m) => m.title.includes("Newsletter"))
    if (securityMsg === undefined || noiseMsg === undefined) {
      throw new Error("Expected both security and noise messages in inbox")
    }
    expect(securityMsg.original_url).toBe(`${baseUrl}/advisories/cve-2026-9999`)

    expectOk(
      await messageTriageViaMcp(client, {
        message_id: noiseMsg.id,
        actor: "agent",
        triage_status: "dismissed",
        labels: ["noise"],
        summary: "Marketing digest ignored.",
      }),
    )

    expectOk(
      await messageTriageViaMcp(client, {
        message_id: securityMsg.id,
        actor: "agent",
        triage_status: "triaged",
        labels: ["严重", "urgent"],
        summary: "Patch CVE-2026-9999 immediately.",
      }),
    )

    const dEnvelope = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: securityMsg.id,
        target_id: "webhook-alerts",
        request_id: "loop-envelope-1",
      }),
    ).delivery
    const dNtfy = expectOk(
      await deliveryCreateViaMcp(client, {
        message_id: securityMsg.id,
        target_id: "ntfy-alerts",
        request_id: "loop-ntfy-1",
      }),
    ).delivery

    // 3. Wait for both plugin processes to claim (pure SSE push), deliver, and report delivered.
    await waitFor(async () => {
      const r1 = expectOk(await deliveryGetViaMcp(client, dEnvelope.id))
      const r2 = expectOk(await deliveryGetViaMcp(client, dNtfy.id))
      return (
        r1.delivery.status === "delivered" && r2.delivery.status === "delivered"
      )
    })

    const finalEnvelope = expectDeliveryStatus(
      expectOk(await deliveryGetViaMcp(client, dEnvelope.id)).delivery,
      "delivered",
    )
    expect(finalEnvelope.attempt_count).toBe(1)
    expect(finalEnvelope.receipt).toMatchObject({ status: 200 })

    const envHit = sinkHits.find((h) => h.path === "/sink")
    const ntfyHit = sinkHits.find((h) => h.path === "/ntfy")
    expect(sinkHits).toHaveLength(2)
    expect(envHit?.headers["x-postperch-delivery-id"]).toBe(dEnvelope.id)
    const envBody = JSON.parse(envHit?.body ?? "{}") as {
      schema: string
      delivery: { id: string; target_id: string }
      message: {
        id: string
        triage_status: string
        summary: string
        labels: string[]
      }
    }
    expect(envBody).toMatchObject({
      schema: "postperch.delivery.v1",
      delivery: { id: dEnvelope.id, target_id: "webhook-alerts" },
      message: {
        id: securityMsg.id,
        triage_status: "triaged",
        summary: "Patch CVE-2026-9999 immediately.",
        labels: ["严重", "urgent"],
      },
    })

    expect(ntfyHit?.headers["x-postperch-delivery-id"]).toBe(dNtfy.id)
    expect(String(ntfyHit?.headers.title)).toMatch(/^=\?UTF-8\?B\?.+\?=$/)
    expect(String(ntfyHit?.headers.tags)).toMatch(/^=\?UTF-8\?B\?.+\?=,urgent$/)
    expect(ntfyHit?.headers.click).toBe(`${baseUrl}/advisories/cve-2026-9999`)
    expect(ntfyHit?.body).toBe("Patch CVE-2026-9999 immediately.")

    // 4. Re-running rss-source --once deduplicates cleanly without altering triage states.
    const rssRun2 = await runCliOnce(RSS_SOURCE_CLI, [
      "--postperch-url",
      gateway.url,
      "--source-id",
      "rss-inbox",
      "--feed",
      `${baseUrl}/feed.xml`,
      "--once",
    ])
    expect(rssRun2.code).toBe(0)

    const afterDedup = expectOk(
      await messageListViaMcp(client, { source_id: "rss-inbox" }),
    )
    expect(afterDedup.messages).toHaveLength(2)
    expect(
      afterDedup.messages.find((m) => m.id === securityMsg.id)?.triage_status,
    ).toBe("triaged")
    expect(
      afterDedup.messages.find((m) => m.id === noiseMsg.id)?.triage_status,
    ).toBe("dismissed")
  })
})
