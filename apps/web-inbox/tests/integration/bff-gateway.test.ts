import { type ChildProcess, spawn } from "node:child_process"
import { mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { request as httpRequest } from "node:http"
import { createServer } from "node:net"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import { afterEach, describe, expect, it } from "vitest"
import {
  BffHttpError,
  PRODUCTION_CSP,
  type RunningWebInboxServer,
  startWebInboxServer,
} from "../../src/server/index.js"
import type {
  ApiErrorResponse,
  DeliveryCreateResponse,
  DeliveryListResponse,
  HealthResponse,
  Message,
  MessageGetResponse,
  MessageListResponse,
  MessageTriageResponse,
  SseEvent,
  TargetsResponse,
} from "../../src/shared/types.js"

const CORE_CLI = resolve(import.meta.dirname, "../../../../dist/cli.js")
const PUBLIC_DIR = resolve(import.meta.dirname, "../../dist/public")

interface GatewayHandle {
  url: string
  port: number
  stop(): Promise<void>
}

function getFreePort(): Promise<number> {
  return new Promise((resolvePort, rejectPort) => {
    const server = createServer()
    server.once("error", rejectPort)
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address()
      const port = typeof addr === "object" && addr !== null ? addr.port : 0
      server.close(() => resolvePort(port))
    })
  })
}

function startCoreGateway(
  configPath: string,
  dbPath: string,
  port: number,
): Promise<GatewayHandle> {
  return new Promise((resolveReady, rejectReady) => {
    const child: ChildProcess = spawn(
      process.execPath,
      [
        CORE_CLI,
        "--config",
        configPath,
        "--db",
        dbPath,
        "--transport",
        "http",
        "--host",
        "127.0.0.1",
        "--port",
        String(port),
      ],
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
          const parsed = JSON.parse(line) as { event?: string; url?: string }
          if (parsed.event === "postperch_ready" && parsed.url) {
            settled = true
            child.stderr?.off("data", onData)
            resolveReady({
              url: parsed.url,
              port,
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
          // Wait for complete line.
        }
      }
    }
    child.stderr?.on("data", onData)
    child.once("exit", (code) => {
      if (!settled) {
        rejectReady(
          new Error(
            `Core gateway exited early (code=${String(code)}): ${stderr}`,
          ),
        )
      }
    })
  })
}

async function connectCoreClient(gatewayUrl: string): Promise<{
  client: Client
  callTool<T>(name: string, args: Record<string, unknown>): Promise<T>
  close(): Promise<void>
}> {
  const client = new Client({ name: "test-helper", version: "0.4.0" })
  const transport = new StreamableHTTPClientTransport(new URL(gatewayUrl))
  await client.connect(transport)
  return {
    client,
    async callTool<T>(name: string, args: Record<string, unknown>): Promise<T> {
      const res = await client.callTool({ name, arguments: args })
      const content = Array.isArray(res.content) ? res.content : []
      const first = content[0] as { type?: string; text?: string } | undefined
      const payload =
        res.structuredContent ??
        (first?.type === "text" && typeof first.text === "string"
          ? (JSON.parse(first.text) as unknown)
          : undefined)
      if (res.isError) {
        throw new Error(`Core tool error: ${JSON.stringify(payload)}`)
      }
      return payload as T
    },
    async close() {
      await transport.terminateSession().catch(() => {})
      await Promise.allSettled([client.close(), transport.close()])
    },
  }
}

function rawHttpCall(options: {
  port: number
  method: string
  path: string
  headers?: Record<string, string>
  body?: string
}): Promise<{
  status: number
  headers: Record<string, string | string[] | undefined>
  body: string
}> {
  return new Promise((resolveRes, rejectRes) => {
    const req = httpRequest(
      {
        hostname: "127.0.0.1",
        port: options.port,
        method: options.method,
        path: options.path,
        headers: options.headers,
      },
      (res) => {
        const chunks: Buffer[] = []
        res.on("data", (c: Buffer) => chunks.push(c))
        res.on("end", () => {
          resolveRes({
            status: res.statusCode ?? 0,
            headers: res.headers,
            body: Buffer.concat(chunks).toString("utf8"),
          })
        })
      },
    )
    req.on("error", rejectRes)
    if (options.body !== undefined) {
      req.write(options.body)
    }
    req.end()
  })
}

interface SseStreamCollector {
  events: SseEvent[]
  waitFor(
    predicate: (event: SseEvent) => boolean,
    timeoutMs?: number,
  ): Promise<SseEvent>
  close(): void
}

async function openSseCollector(
  hostHeader: string,
): Promise<SseStreamCollector> {
  const events: SseEvent[] = []
  const waiters: Array<{
    predicate: (e: SseEvent) => boolean
    resolve: (e: SseEvent) => void
  }> = []

  const controller = new AbortController()
  const response = await fetch(`http://${hostHeader}/api/events`, {
    signal: controller.signal,
  })
  if (!response.ok || response.body === null) {
    throw new Error(`Failed to open SSE stream: ${response.status}`)
  }

  const reader = response.body.getReader()
  const decoder = new TextDecoder()
  let buffer = ""

  void (async () => {
    try {
      while (true) {
        const { done, value } = await reader.read()
        if (done) {
          break
        }
        buffer += decoder.decode(value, { stream: true })
        const frames = buffer.split("\n\n")
        buffer = frames.pop() ?? ""
        for (const frame of frames) {
          for (const line of frame.split("\n")) {
            if (!line.startsWith("data: ")) {
              continue
            }
            const parsed = JSON.parse(line.slice(6)) as SseEvent
            events.push(parsed)
            for (let i = waiters.length - 1; i >= 0; i -= 1) {
              const w = waiters[i]
              if (w !== undefined && w.predicate(parsed)) {
                waiters.splice(i, 1)
                w.resolve(parsed)
              }
            }
          }
        }
      }
    } catch {
      // Closed by AbortController or server shutdown.
    }
  })()

  return {
    events,
    waitFor(predicate, timeoutMs = 5_000) {
      const existing = events.find(predicate)
      if (existing !== undefined) {
        return Promise.resolve(existing)
      }
      return new Promise<SseEvent>((resolveEvent, rejectEvent) => {
        const timer = setTimeout(() => {
          rejectEvent(
            new Error(
              `Timed out waiting for SSE event. Received so far: ${JSON.stringify(events)}`,
            ),
          )
        }, timeoutMs)
        waiters.push({
          predicate,
          resolve: (ev) => {
            clearTimeout(timer)
            resolveEvent(ev)
          },
        })
      })
    },
    close() {
      controller.abort()
    },
  }
}

async function waitForCondition(
  predicate: () => Promise<boolean>,
  timeoutMs = 5_000,
): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (Date.now() < deadline) {
    if (await predicate()) {
      return
    }
    await new Promise((r) => setTimeout(r, 40))
  }
  throw new Error("Timed out waiting for condition")
}

describe("Web Inbox BFF real PostPerch HTTP gateway integration", () => {
  const cleanups: Array<() => Promise<void> | void> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn !== undefined) {
        await fn()
      }
    }
  })

  it("handles full inbox/triage/conflict/delivery/security lifecycle against real gateway", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-web-inbox-"))
    cleanups.push(() => rmSync(dir, { recursive: true, force: true }))

    const dbPath = join(dir, "postperch.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "rss-demo" }],
        targets: [
          {
            target_id: "webhook-local",
            idempotency: "delivery_id",
            max_attempts: 3,
          },
          { target_id: "team/ops alert%1" },
        ],
        lease_ttl: "30s",
      }),
    )

    const gwPort = await getFreePort()
    const gateway = await startCoreGateway(configPath, dbPath, gwPort)
    cleanups.push(() => gateway.stop())

    const core = await connectCoreClient(gateway.url)
    cleanups.push(() => core.close())

    const bff: RunningWebInboxServer = await startWebInboxServer({
      postperchUrl: `${gateway.url}?token=hidden#frag`,
      host: "127.0.0.1",
      port: 0,
      publicDir: PUBLIC_DIR,
      debounceMs: 80,
      maxDebounceDelayMs: 300,
      logger: () => {},
    })
    cleanups.push(() => bff.close())

    const hostHeader = `127.0.0.1:${bff.port}`
    const originHeader = `http://${hostHeader}`

    // 1. Health strips query/fragment and reports connected
    const healthRes = await fetch(`${bff.url}/api/health`)
    expect(healthRes.status).toBe(200)
    expect(healthRes.headers.get("access-control-allow-origin")).toBeNull()
    const health = (await healthRes.json()) as HealthResponse
    expect(health.ok).toBe(true)
    expect(health.gateway_connected).toBe(true)
    expect(health.postperch_url).toBe(gateway.url)

    // 2. Targets decode encoded target_id exactly once
    const targetsRes = await fetch(`${bff.url}/api/targets`)
    expect(targetsRes.status).toBe(200)
    const targets = (await targetsRes.json()) as TargetsResponse
    expect(targets.targets).toEqual(["webhook-local", "team/ops alert%1"])

    // 3. Ingest two messages via core MCP client
    const { message: msg1 } = await core.callTool<{ message: Message }>(
      "message_create",
      {
        source_id: "rss-demo",
        external_id: "ext-1",
        kind: "article",
        title: "First Message",
        content: "<script>alert(1)</script>Hello",
        content_type: "text/html",
        original_url: "https://example.com/a",
      },
    )
    const { message: msg2 } = await core.callTool<{ message: Message }>(
      "message_create",
      {
        source_id: "rss-demo",
        external_id: "ext-2",
        kind: "article",
        title: "Noise Message",
        content: "Promo spam",
        content_type: "text/plain",
      },
    )

    // Agent dismisses msg2 -> shows in Agent 忽略
    await core.callTool("message_triage", {
      message_id: msg2.id,
      actor: "agent",
      triage_status: "dismissed",
      labels: ["noise"],
      summary: "Promo",
    })

    const agentDismissedRes = await fetch(
      `${bff.url}/api/messages?triage_status=dismissed&triaged_by=agent`,
    )
    const agentDismissed =
      (await agentDismissedRes.json()) as MessageListResponse
    expect(agentDismissed.messages.map((m) => m.id)).toEqual([msg2.id])

    // 4. Mark read via BFF POST
    const readRes = await fetch(
      `${bff.url}/api/messages/${encodeURIComponent(msg1.id)}/read`,
      {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "origin": originHeader,
        },
        body: JSON.stringify({ read: true }),
      },
    )
    expect(readRes.status).toBe(200)
    const readData = (await readRes.json()) as { message: Message }
    expect(readData.message.read_status).toBe("read")

    // 5. Missing expected without force returns 400
    const missingExpectedRes = await fetch(
      `${bff.url}/api/messages/${encodeURIComponent(msg1.id)}/triage`,
      {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "origin": originHeader,
        },
        body: JSON.stringify({ triage_status: "triaged" }),
      },
    )
    expect(missingExpectedRes.status).toBe(400)

    // 6. First-triage conflict: Agent triages msg1 BEFORE human's untriaged save -> 409 triage_stale
    await core.callTool("message_triage", {
      message_id: msg1.id,
      actor: "agent",
      triage_status: "dismissed",
      summary: "Agent triaged first",
    })

    const staleFirstRes = await fetch(
      `${bff.url}/api/messages/${encodeURIComponent(msg1.id)}/triage`,
      {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "origin": originHeader,
        },
        body: JSON.stringify({
          triage_status: "triaged",
          summary: "Human draft",
          labels: ["important"],
          expected: { triaged_at: null, triaged_by: null },
        }),
      },
    )
    expect(staleFirstRes.status).toBe(409)
    const staleBody = (await staleFirstRes.json()) as ApiErrorResponse
    expect(staleBody.error.code).toBe("triage_stale")
    expect(staleBody.error.current_message?.triaged_by).toBe("agent")
    expect(staleBody.error.current_message?.triage_status).toBe("dismissed")

    // 7. Force overwrite succeeds and ALWAYS sets actor: "human" even if client sends actor: "agent"
    const forceRes = await fetch(
      `${bff.url}/api/messages/${encodeURIComponent(msg1.id)}/triage`,
      {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "origin": originHeader,
        },
        body: JSON.stringify({
          triage_status: "triaged",
          actor: "agent",
          summary: "Human override",
          labels: ["important"],
          force: true,
        }),
      },
    )
    expect(forceRes.status).toBe(200)
    const forceData = (await forceRes.json()) as MessageTriageResponse
    expect(forceData.message.triaged_by).toBe("human")
    expect(forceData.message.triage_status).toBe("triaged")
    expect(forceData.message.summary).toBe("Human override")

    // 8. Dispatch idempotency with same request_id + unconfigured target rejection
    const badTargetRes = await fetch(`${bff.url}/api/deliveries`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "origin": originHeader,
      },
      body: JSON.stringify({
        message_id: msg1.id,
        target_id: "nonexistent-target",
        request_id: "req-bad-1",
      }),
    })
    expect(badTargetRes.status).toBe(400)
    const badTargetErr = (await badTargetRes.json()) as ApiErrorResponse
    expect(badTargetErr.error.code).toBe("target_not_configured")

    const del1Res = await fetch(`${bff.url}/api/deliveries`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "origin": originHeader,
      },
      body: JSON.stringify({
        message_id: msg1.id,
        target_id: "webhook-local",
        request_id: "req-idem-1",
      }),
    })
    expect(del1Res.status).toBe(200)
    const del1 = (await del1Res.json()) as DeliveryCreateResponse
    expect(del1.deduplicated).toBe(false)

    const del1DupRes = await fetch(`${bff.url}/api/deliveries`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "origin": originHeader,
      },
      body: JSON.stringify({
        message_id: msg1.id,
        target_id: "webhook-local",
        request_id: "req-idem-1",
      }),
    })
    expect(del1DupRes.status).toBe(200)
    const del1Dup = (await del1DupRes.json()) as DeliveryCreateResponse
    expect(del1Dup.deduplicated).toBe(true)
    expect(del1Dup.delivery.id).toBe(del1.delivery.id)

    // 9. Business 404 does NOT drop upstream gateway session
    const missingMsgRes = await fetch(`${bff.url}/api/messages/no-such-msg`)
    expect(missingMsgRes.status).toBe(404)
    expect(bff.hub.isConnected).toBe(true)

    // 10. Security checks via raw HTTP
    const badHost = await rawHttpCall({
      port: bff.port,
      method: "GET",
      path: "/api/health",
      headers: { host: `evil.example:${bff.port}` },
    })
    expect(badHost.status).toBe(403)
    expect(JSON.parse(badHost.body).error.code).toBe("forbidden_host")

    const wrongPortHost = await rawHttpCall({
      port: bff.port,
      method: "GET",
      path: "/api/health",
      headers: { host: `127.0.0.1:${bff.port + 1}` },
    })
    expect(wrongPortHost.status).toBe(403)

    const missingOrigin = await rawHttpCall({
      port: bff.port,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg1.id)}/read`,
      headers: {
        "host": hostHeader,
        "content-type": "application/json",
      },
      body: JSON.stringify({ read: false }),
    })
    expect(missingOrigin.status).toBe(403)
    expect(JSON.parse(missingOrigin.body).error.code).toBe("forbidden_origin")

    const nullOrigin = await rawHttpCall({
      port: bff.port,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg1.id)}/read`,
      headers: {
        "host": hostHeader,
        "origin": "null",
        "content-type": "application/json",
      },
      body: JSON.stringify({ read: false }),
    })
    expect(nullOrigin.status).toBe(403)

    const crossPortOrigin = await rawHttpCall({
      port: bff.port,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg1.id)}/read`,
      headers: {
        "host": hostHeader,
        "origin": "http://127.0.0.1:5173",
        "content-type": "application/json",
      },
      body: JSON.stringify({ read: false }),
    })
    expect(crossPortOrigin.status).toBe(403)

    const crossLoopbackOrigin = await rawHttpCall({
      port: bff.port,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg1.id)}/read`,
      headers: {
        "host": hostHeader,
        "origin": `http://localhost:${bff.port}`,
        "content-type": "application/json",
      },
      body: JSON.stringify({ read: false }),
    })
    expect(crossLoopbackOrigin.status).toBe(403)

    const badContentType = await rawHttpCall({
      port: bff.port,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg1.id)}/read`,
      headers: {
        "host": hostHeader,
        "origin": originHeader,
        "content-type": "text/plain",
      },
      body: JSON.stringify({ read: false }),
    })
    expect(badContentType.status).toBe(415)
    expect(JSON.parse(badContentType.body).error.code).toBe(
      "unsupported_media_type",
    )

    const oversizedBody = await rawHttpCall({
      port: bff.port,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg1.id)}/read`,
      headers: {
        "host": hostHeader,
        "origin": originHeader,
        "content-type": "application/json",
      },
      body: JSON.stringify({ read: true, pad: "x".repeat(70_000) }),
    })
    expect(oversizedBody.status).toBe(413)
    expect(JSON.parse(oversizedBody.body).error.code).toBe("payload_too_large")

    // Static HTML carries strict CSP & nosniff & no CORS
    const htmlRes = await fetch(`${bff.url}/`)
    expect(htmlRes.status).toBe(200)
    expect(htmlRes.headers.get("content-security-policy")).toBe(PRODUCTION_CSP)
    expect(htmlRes.headers.get("x-content-type-options")).toBe("nosniff")
    expect(htmlRes.headers.get("access-control-allow-origin")).toBeNull()
  })

  it("coalesces burst events, avoids lazy-settlement refresh loop, and catches subscribe-gap events", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-web-sse-"))
    cleanups.push(() => rmSync(dir, { recursive: true, force: true }))

    const dbPath = join(dir, "postperch.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "rss-demo" }],
        targets: [{ target_id: "short-lease", idempotency: "unknown" }],
        lease_ttl: "150ms",
      }),
    )

    const gwPort = await getFreePort()
    const gateway = await startCoreGateway(configPath, dbPath, gwPort)
    cleanups.push(() => gateway.stop())

    const core = await connectCoreClient(gateway.url)
    cleanups.push(() => core.close())

    let injectedGap = false
    const bff = await startWebInboxServer({
      postperchUrl: gateway.url,
      host: "127.0.0.1",
      port: 0,
      publicDir: PUBLIC_DIR,
      debounceMs: 120,
      maxDebounceDelayMs: 400,
      logger: () => {},
      // Inject a message RIGHT between resources/read and resources/subscribe
      onBeforeSubscribe: async () => {
        if (!injectedGap) {
          injectedGap = true
          await core.callTool("message_create", {
            source_id: "rss-demo",
            external_id: "gap-event-1",
            kind: "article",
            title: "Gap Event",
            content: "Committed between watermark read and subscribe",
            content_type: "text/plain",
          })
        }
      },
    })
    cleanups.push(() => bff.close())

    // Wait for initial catch-up to advance latest_seq past the gap event
    await waitForCondition(async () => bff.hub.currentLatestSeq >= 1)

    const sse = await openSseCollector(`127.0.0.1:${bff.port}`)
    cleanups.push(() => sse.close())

    const initStatus = await sse.waitFor((e) => e.type === "status")
    expect(initStatus).toEqual({ type: "status", connected: true })

    // Wait for any initial debounce to flush before testing burst coalescing
    await new Promise((r) => setTimeout(r, 200))
    const beforeBurstCount = sse.events.filter(
      (e) => e.type === "invalidate",
    ).length

    // Rapidly inject 4 messages -> should coalesce into 1 invalidate event
    for (let i = 0; i < 4; i += 1) {
      await core.callTool("message_create", {
        source_id: "rss-demo",
        external_id: `burst-${i}`,
        kind: "article",
        title: `Burst ${i}`,
        content: `Body ${i}`,
        content_type: "text/plain",
      })
    }

    await sse.waitFor(
      (e) =>
        e.type === "invalidate" &&
        sse.events.filter((x) => x.type === "invalidate").length >
          beforeBurstCount,
    )
    await new Promise((r) => setTimeout(r, 220))
    const burstInvalidates = sse.events
      .filter((e) => e.type === "invalidate")
      .slice(beforeBurstCount)
    expect(burstInvalidates.length).toBe(1)
    expect(burstInvalidates[0]?.type).toBe("invalidate")

    // Lazy settlement test: create + claim delivery, let 150ms lease expire,
    // read via GET /api/deliveries -> settles to unknown once, second read produces 0 extra invalidates.
    const listRes = await fetch(`${bff.url}/api/messages`)
    const listData = (await listRes.json()) as MessageListResponse
    const msgId = listData.messages[0]?.id
    expect(msgId).toBeDefined()

    const createdDel = await core.callTool<DeliveryCreateResponse>(
      "delivery_create",
      {
        message_id: msgId,
        target_id: "short-lease",
        request_id: "req-lease-1",
      },
    )
    await core.callTool("delivery_claim", { target_id: "short-lease" })
    await new Promise((r) => setTimeout(r, 250))

    // Wait for any delivery.pending/claimed/lease-timer invalidates to settle
    await new Promise((r) => setTimeout(r, 250))
    const settledBeforeRead = sse.events.filter(
      (e) => e.type === "invalidate",
    ).length

    const delList1 = (await (
      await fetch(`${bff.url}/api/deliveries?status=unknown`)
    ).json()) as DeliveryListResponse
    expect(
      delList1.deliveries.some((d) => d.id === createdDel.delivery.id),
    ).toBe(true)

    await new Promise((r) => setTimeout(r, 250))
    const afterFirstRead = sse.events.filter(
      (e) => e.type === "invalidate",
    ).length
    expect(afterFirstRead - settledBeforeRead).toBeLessThanOrEqual(1)

    // Second read must produce 0 invalidates (no infinite refresh loop)
    await fetch(`${bff.url}/api/deliveries?status=unknown`)
    await new Promise((r) => setTimeout(r, 250))
    const afterSecondRead = sse.events.filter(
      (e) => e.type === "invalidate",
    ).length
    expect(afterSecondRead).toBe(afterFirstRead)
  })

  it("handles offline startup, gateway restart with removed target, and automatic SSE reconnection", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-web-reconnect-"))
    cleanups.push(() => rmSync(dir, { recursive: true, force: true }))

    const dbPath = join(dir, "postperch.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "rss-demo" }],
        targets: [{ target_id: "target-keep" }, { target_id: "target-remove" }],
        lease_ttl: "30s",
      }),
    )

    const gwPort = await getFreePort()
    const gwUrl = `http://127.0.0.1:${gwPort}/mcp`

    // Start BFF BEFORE gateway is online -> must still become ready and serve offline status
    const bff = await startWebInboxServer({
      postperchUrl: gwUrl,
      host: "127.0.0.1",
      port: 0,
      publicDir: PUBLIC_DIR,
      reconnectBaseDelayMs: 100,
      reconnectMaxDelayMs: 300,
      debounceMs: 50,
      logger: () => {},
    })
    cleanups.push(() => bff.close())

    const offlineHealth = (await (
      await fetch(`${bff.url}/api/health`)
    ).json()) as HealthResponse
    expect(offlineHealth.ok).toBe(true)
    expect(offlineHealth.gateway_connected).toBe(false)

    // Offline /api/targets must return 503 (never stale cache)
    const offlineTargets = await fetch(`${bff.url}/api/targets`)
    expect(offlineTargets.status).toBe(503)

    // New SSE client opened while gateway is offline immediately receives connected: false
    const sse = await openSseCollector(`127.0.0.1:${bff.port}`)
    cleanups.push(() => sse.close())
    const initialOffline = await sse.waitFor(
      (e) => e.type === "status" && !e.connected,
    )
    expect(initialOffline).toEqual({ type: "status", connected: false })

    // Now start gateway #1 -> BFF auto-connects
    let gateway: GatewayHandle | undefined = await startCoreGateway(
      configPath,
      dbPath,
      gwPort,
    )
    cleanups.push(async () => {
      if (gateway !== undefined) {
        await gateway.stop()
      }
    })

    await sse.waitFor((e) => e.type === "status" && e.connected, 5_000)

    // Create message + delivery to target-remove
    const core1 = await connectCoreClient(gateway.url)
    const { message } = await core1.callTool<{ message: Message }>(
      "message_create",
      {
        source_id: "rss-demo",
        external_id: "m-remove-target",
        kind: "article",
        title: "Keep History",
        content: "Body",
        content_type: "text/plain",
      },
    )
    const { delivery } = await core1.callTool<DeliveryCreateResponse>(
      "delivery_create",
      {
        message_id: message.id,
        target_id: "target-remove",
        request_id: "req-history-1",
      },
    )
    await core1.close()

    // Stop gateway #1, update config removing target-remove, restart gateway #2 on same port
    await gateway.stop()
    gateway = undefined

    // Wait for BFF to notice disconnection (either via stream close or RPC)
    await sse.waitFor(
      (e) =>
        e.type === "status" &&
        !e.connected &&
        sse.events.filter((x) => x.type === "status").length >= 3,
      5_000,
    )

    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "rss-demo" }],
        targets: [{ target_id: "target-keep" }],
        lease_ttl: "30s",
      }),
    )

    gateway = await startCoreGateway(configPath, dbPath, gwPort)

    // BFF must reconnect and emit connected: true + full invalidate
    await sse.waitFor(
      (e) =>
        e.type === "invalidate" &&
        e.scopes.includes("inbox") &&
        e.scopes.includes("deliveries"),
      6_000,
    )

    await waitForCondition(async () => bff.hub.isConnected)

    // Targets updated to only target-keep
    const updatedTargets = (await (
      await fetch(`${bff.url}/api/targets`)
    ).json()) as TargetsResponse
    expect(updatedTargets.targets).toEqual(["target-keep"])

    // Historical delivery for removed target is STILL queryable
    const histRes = await fetch(
      `${bff.url}/api/deliveries?target_id=target-remove`,
    )
    expect(histRes.status).toBe(200)
    const hist = (await histRes.json()) as DeliveryListResponse
    expect(hist.deliveries.map((d) => d.id)).toEqual([delivery.id])

    // Dispatching to removed target now returns 400 target_not_configured
    const sendRemovedRes = await fetch(`${bff.url}/api/deliveries`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "origin": `http://127.0.0.1:${bff.port}`,
      },
      body: JSON.stringify({
        message_id: message.id,
        target_id: "target-remove",
        request_id: "req-removed-new",
      }),
    })
    expect(sendRemovedRes.status).toBe(400)
    const sendRemovedErr = (await sendRemovedRes.json()) as ApiErrorResponse
    expect(sendRemovedErr.error.code).toBe("target_not_configured")

    // Verify message_get also includes historical delivery
    const msgDetail = (await (
      await fetch(`${bff.url}/api/messages/${encodeURIComponent(message.id)}`)
    ).json()) as MessageGetResponse
    expect(msgDetail.deliveries.map((d) => d.id)).toEqual([delivery.id])
  })

  it("broadcasts full invalidate on first connect after offline startup with pre-seeded DB, and retries mid-pagination catch-up failures over >100 events", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-web-pagination-"))
    cleanups.push(() => rmSync(dir, { recursive: true, force: true }))

    const dbPath = join(dir, "postperch.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "rss-demo" }],
        targets: [{ target_id: "webhook-local" }],
        lease_ttl: "30s",
      }),
    )

    // Pre-seed DB while BFF is not running yet
    const gwPort = await getFreePort()
    let gateway: GatewayHandle | undefined = await startCoreGateway(
      configPath,
      dbPath,
      gwPort,
    )
    const seeder = await connectCoreClient(gateway.url)
    await seeder.callTool("message_create", {
      source_id: "rss-demo",
      external_id: "preseeded-1",
      kind: "article",
      title: "Pre-seeded Before BFF",
      content: "Exists before BFF connects",
      content_type: "text/plain",
    })
    await seeder.close()
    await gateway.stop()
    gateway = undefined

    // Start BFF while gateway is OFFLINE; once gateway comes up, commit 105 events
    // before subscribeResource so a single drain pass deterministically spans 2 pages (>100),
    // and inject a transient 504 timeout on page 2 (pageIndex === 1) once.
    let injectedBulk = false
    let injectedPage2Failure = false
    const bff = await startWebInboxServer({
      postperchUrl: `http://127.0.0.1:${gwPort}/mcp`,
      host: "127.0.0.1",
      port: 0,
      publicDir: PUBLIC_DIR,
      reconnectBaseDelayMs: 100,
      reconnectMaxDelayMs: 300,
      debounceMs: 60,
      maxDebounceDelayMs: 250,
      catchUpRetryBaseMs: 80,
      logger: () => {},
      onBeforeSubscribe: async () => {
        if (!injectedBulk) {
          injectedBulk = true
          const bulkClient = await connectCoreClient(
            `http://127.0.0.1:${gwPort}/mcp`,
          )
          try {
            for (let i = 0; i < 105; i += 1) {
              await bulkClient.callTool("message_create", {
                source_id: "rss-demo",
                external_id: `bulk-${i}`,
                kind: "article",
                title: `Bulk ${i}`,
                content: "Body",
                content_type: "text/plain",
              })
            }
          } finally {
            await bulkClient.close()
          }
        }
      },
      onBeforeEventListPage: (pageIndex) => {
        if (pageIndex === 1 && !injectedPage2Failure) {
          injectedPage2Failure = true
          throw new BffHttpError(
            504,
            "gateway_timeout",
            "Simulated transient page-2 timeout",
          )
        }
      },
    })
    cleanups.push(() => bff.close())

    const sse = await openSseCollector(`127.0.0.1:${bff.port}`)
    cleanups.push(() => sse.close())
    await sse.waitFor((e) => e.type === "status" && !e.connected)

    // Bring gateway online -> BFF emits connected: true + full invalidate on first connect,
    // then drains page 1 (100 events), hits simulated 504 on page 2, preserves page-1 invalidate,
    // and retries page 2 to reach seq >= 106.
    gateway = await startCoreGateway(configPath, dbPath, gwPort)
    cleanups.push(async () => {
      if (gateway !== undefined) {
        await gateway.stop()
      }
    })

    await sse.waitFor((e) => e.type === "status" && e.connected, 5_000)
    const firstConnectInvalidate = await sse.waitFor(
      (e) =>
        e.type === "invalidate" &&
        e.scopes.includes("inbox") &&
        e.scopes.includes("deliveries"),
      5_000,
    )
    expect(firstConnectInvalidate.type).toBe("invalidate")

    // Both page 1 scopes (seq >= 101) and retried page 2 (seq >= 106) must complete
    await waitForCondition(async () => bff.hub.currentLatestSeq >= 106, 8_000)
    expect(injectedPage2Failure).toBe(true)
    const finalInvalidate = await sse.waitFor(
      (e) => e.type === "invalidate" && e.seq >= 106,
      5_000,
    )
    expect(finalInvalidate.type).toBe("invalidate")
  })
})
