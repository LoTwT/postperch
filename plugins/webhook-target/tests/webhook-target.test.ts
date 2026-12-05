import { type ChildProcess, spawn } from "node:child_process"
import { mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { createServer, type Server as HttpServer } from "node:http"
import { type AddressInfo, createServer as createTcpServer } from "node:net"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import {
  type ClaimedDelivery,
  type PostPerchMessage,
  TargetWorker,
} from "@postperch/target-worker"
import { afterEach, describe, expect, it } from "vitest"
import {
  buildWebhookRequest,
  classifyHttpResponse,
  classifyNetworkError,
  createWebhookDeliverHandler,
  encodeHeaderUtf8Rfc2047,
  parseHeaderSpecs,
  parseWebhookCliOptions,
  WEBHOOK_ENVELOPE_SCHEMA,
} from "../src/index.js"

const CORE_CLI = resolve(import.meta.dirname, "../../../dist/cli.js")
const WEBHOOK_CLI = resolve(import.meta.dirname, "../dist/cli.js")

function getFreePort(): Promise<number> {
  return new Promise((resolvePort, rejectPort) => {
    const server = createTcpServer()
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
  port = 0,
): Promise<{ url: string; stop(): Promise<void> }> {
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
          // Wait for complete JSON line.
        }
      }
    }
    child.stderr?.on("data", onData)
    child.once("exit", (code) => {
      if (!settled) {
        rejectReady(
          new Error(`Core gateway exited early (${String(code)}): ${stderr}`),
        )
      }
    })
  })
}

async function connectAdmin(url: string): Promise<{
  call<T>(name: string, args: Record<string, unknown>): Promise<T>
  close(): Promise<void>
}> {
  const client = new Client({ name: "webhook-test-admin", version: "0.3.0" })
  const transport = new StreamableHTTPClientTransport(new URL(url))
  await client.connect(transport)
  return {
    async call<T>(name: string, args: Record<string, unknown>): Promise<T> {
      const res = await client.callTool({ name, arguments: args })
      const content = Array.isArray(res.content) ? res.content : []
      const first = content[0] as { type?: string; text?: string } | undefined
      const parsed: unknown =
        res.structuredContent ??
        (first?.type === "text" && typeof first.text === "string"
          ? JSON.parse(first.text)
          : undefined)
      if (res.isError) {
        throw new Error(`Tool ${name} failed: ${JSON.stringify(parsed)}`)
      }
      return parsed as T
    },
    async close() {
      await client.close()
      await transport.close()
    },
  }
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

describe("@postperch/webhook-target unit behavior", () => {
  const sampleDelivery: ClaimedDelivery = {
    id: "del-1",
    message_id: "msg-1",
    target_id: "wh-1",
    request_id: "req-1",
    status: "claimed",
    attempt_count: 1,
    max_attempts: 3,
    created_at: "2026-12-05T00:00:00.000Z",
    updated_at: "2026-12-05T00:00:00.000Z",
    claim_id: "claim-1",
    lease_expires_at: "2026-12-05T00:00:30.000Z",
  }

  const sampleMessage: PostPerchMessage = {
    id: "msg-1",
    source_id: "rss-1",
    external_id: "ext-1",
    kind: "rss.item",
    title: "Release\nAnnouncement\u0000",
    content: "Full content",
    content_type: "text/plain",
    received_at: "2026-12-05T00:00:00.000Z",
    original_url: "https://example.com/post/1",
    read_status: "unread",
    triage_status: "triaged",
    labels: ["release", "important"],
    summary: "Short summary",
  }

  it("builds versioned envelope and UTF-8-safe ntfy requests, rejects reserved headers, and parses CLI options", () => {
    const envReq = buildWebhookRequest(
      sampleDelivery,
      sampleMessage,
      "envelope",
      { Authorization: "Bearer tok" },
    )
    expect(envReq.headers.get("X-PostPerch-Delivery-Id")).toBe("del-1")
    expect(envReq.headers.get("Authorization")).toBe("Bearer tok")
    const parsed = JSON.parse(envReq.body) as { schema: string }
    expect(parsed.schema).toBe(WEBHOOK_ENVELOPE_SCHEMA)

    const ntfyReq = buildWebhookRequest(sampleDelivery, sampleMessage, "ntfy")
    expect(ntfyReq.headers.get("Content-Type")).toBe(
      "text/plain; charset=utf-8",
    )
    expect(ntfyReq.headers.get("Title")).toBe("Release Announcement")
    expect(ntfyReq.headers.get("Tags")).toBe("release,important")
    expect(ntfyReq.headers.get("Click")).toBe("https://example.com/post/1")
    expect(ntfyReq.headers.get("X-PostPerch-Delivery-Id")).toBe("del-1")
    expect(ntfyReq.body).toBe("Short summary")

    // Chinese title and tags encode safely via RFC 2047 UTF-8 Base64 without throwing ByteString errors.
    const unicodeNtfy = buildWebhookRequest(
      sampleDelivery,
      {
        ...sampleMessage,
        title: "你好 PostPerch",
        labels: ["紧急", "ops"],
      },
      "ntfy",
    )
    expect(unicodeNtfy.headers.get("Title")).toBe(
      encodeHeaderUtf8Rfc2047("你好 PostPerch"),
    )
    expect(unicodeNtfy.headers.get("Title")).toMatch(/^=\?UTF-8\?B\?.+\?=$/)
    expect(unicodeNtfy.headers.get("Tags")).toBe(
      `${encodeHeaderUtf8Rfc2047("紧急")},ops`,
    )

    expect(parseHeaderSpecs(["X-Token: abc:123"])).toEqual({
      "X-Token": "abc:123",
    })
    expect(() => parseHeaderSpecs(["broken-header"])).toThrow(
      /expected "Key: Value"/,
    )
    expect(() => parseHeaderSpecs(["x-postperch-delivery-id: spoof"])).toThrow(
      /reserved/,
    )
    expect(() => parseHeaderSpecs(["content-type: text/csv"])).toThrow(
      /reserved/,
    )
    expect(() => parseHeaderSpecs(["title: custom"], "ntfy")).toThrow(
      /reserved/,
    )
    expect(() => parseHeaderSpecs(["X-Unicode: 中文"])).toThrow(
      /Invalid header/,
    )

    const cli = parseWebhookCliOptions([
      "--postperch-url",
      "http://127.0.0.1:3721/mcp",
      "--target-id",
      "wh-1",
      "--webhook-url",
      "http://127.0.0.1:9999/hook",
      "--lease-ttl",
      "20s",
      "--idempotency",
      "delivery_id",
      "--format",
      "ntfy",
    ])
    expect(cli.leaseTtlMs).toBe(20_000)
    expect(cli.sendTimeoutMs).toBe(8_000)
    expect(cli.idempotency).toBe("delivery_id")
    expect(cli.format).toBe("ntfy")
  })

  it("classifies HTTP and network outcomes differently for delivery_id vs unknown targets", () => {
    expect(classifyHttpResponse(201, "ok", null, "delivery_id").kind).toBe(
      "delivered",
    )
    expect(
      classifyHttpResponse(302, "", "https://other.example", "delivery_id"),
    ).toMatchObject({ kind: "failed", error: { code: "http_redirect" } })
    expect(classifyHttpResponse(400, "bad", null, "delivery_id").kind).toBe(
      "failed",
    )
    expect(classifyHttpResponse(429, "slow", null, "delivery_id").kind).toBe(
      "abandon",
    )
    expect(classifyHttpResponse(503, "down", null, "delivery_id").kind).toBe(
      "abandon",
    )

    expect(classifyHttpResponse(429, "slow", null, "unknown").kind).toBe(
      "failed",
    )
    expect(classifyHttpResponse(503, "down", null, "unknown")).toMatchObject({
      kind: "unknown",
      error: { code: "http_5xx" },
    })

    const refused = Object.assign(new TypeError("fetch failed"), {
      cause: Object.assign(new Error("connect ECONNREFUSED"), {
        code: "ECONNREFUSED",
      }),
    })
    expect(classifyNetworkError(refused, "unknown")).toMatchObject({
      kind: "failed",
      error: { code: "network_unreachable" },
    })
    expect(classifyNetworkError(refused, "delivery_id").kind).toBe("abandon")

    const connectTimeout = Object.assign(new TypeError("fetch failed"), {
      cause: Object.assign(new Error("connect timeout"), {
        code: "UND_ERR_CONNECT_TIMEOUT",
      }),
    })
    expect(classifyNetworkError(connectTimeout, "unknown")).toMatchObject({
      kind: "failed",
      error: { code: "network_unreachable" },
    })

    const reset = Object.assign(new TypeError("fetch failed"), {
      cause: Object.assign(new Error("read ECONNRESET"), {
        code: "ECONNRESET",
      }),
    })
    expect(classifyNetworkError(reset, "unknown")).toMatchObject({
      kind: "unknown",
      error: { code: "delivery_uncertain" },
    })

    // Embedded credentials in webhookUrl fail fast without leaking secrets, and network errors redact URL userinfo.
    expect(() =>
      createWebhookDeliverHandler({
        webhookUrl: "https://alice:s3cr3t@example.com/hook",
        idempotency: "unknown",
      }),
    ).toThrow(/embedded credentials/i)
    expect(() =>
      parseWebhookCliOptions([
        "--postperch-url",
        "http://127.0.0.1:3721/mcp",
        "--target-id",
        "wh-1",
        "--webhook-url",
        "https://alice:s3cr3t@example.com/hook",
      ]),
    ).toThrow(/embedded credentials/i)
    const redacted = classifyNetworkError(
      new Error("Request to https://alice:s3cr3t@example.com/hook failed"),
      "unknown",
    )
    expect(redacted).toMatchObject({
      kind: "unknown",
      error: {
        code: "delivery_uncertain",
        message:
          "Webhook delivery outcome uncertain: Request to https://***@example.com/hook failed",
      },
    })
  })
})

describe("@postperch/webhook-target integration against PostPerch HTTP gateway and sink", () => {
  const cleanups: Array<() => Promise<void>> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn) {
        await fn()
      }
    }
  })

  it("handles 2xx, 302 redirect:manual, 4xx, 5xx retry on delivery_id, Chinese ntfy headers, and 5xx/timeout/refused on unknown", async () => {
    const receivedRequests: Array<{
      method: string
      path: string
      deliveryId: string | undefined
      title: string | undefined
      body: string
    }> = []
    let retryFailOnce = true

    const sink: HttpServer = createServer((req, res) => {
      const chunks: Buffer[] = []
      req.on("data", (chunk: Buffer) => chunks.push(chunk))
      req.on("end", () => {
        const body = Buffer.concat(chunks).toString("utf8")
        const path = req.url ?? "/"
        receivedRequests.push({
          method: req.method ?? "GET",
          path,
          deliveryId:
            typeof req.headers["x-postperch-delivery-id"] === "string"
              ? req.headers["x-postperch-delivery-id"]
              : undefined,
          title:
            typeof req.headers.title === "string"
              ? req.headers.title
              : undefined,
          body,
        })
        if (path === "/redirect") {
          res.writeHead(302, { Location: "/redirected-get" })
          res.end("redirecting")
          return
        }
        if (path === "/bad-request") {
          res.writeHead(400)
          res.end("invalid payload")
          return
        }
        if (path === "/flaky") {
          if (retryFailOnce) {
            retryFailOnce = false
            res.writeHead(503)
            res.end("try again")
            return
          }
          res.writeHead(200)
          res.end("recovered")
          return
        }
        if (path === "/always-500") {
          res.writeHead(500)
          res.end("server boom")
          return
        }
        if (path === "/slow") {
          const timer = setTimeout(() => {
            if (!res.writableEnded) {
              res.writeHead(200)
              res.end("too late")
            }
          }, 500)
          res.once("close", () => clearTimeout(timer))
          return
        }
        res.writeHead(200)
        res.end("accepted")
      })
    })
    await new Promise<void>((resolveListen) =>
      sink.listen(0, "127.0.0.1", () => resolveListen()),
    )
    const sinkPort = (sink.address() as AddressInfo).port
    const sinkBase = `http://127.0.0.1:${sinkPort}`
    cleanups.push(
      () =>
        new Promise<void>((resolveClose) => {
          sink.close(() => resolveClose())
          sink.closeAllConnections()
        }),
    )

    const unusedServer = createServer()
    await new Promise<void>((r) =>
      unusedServer.listen(0, "127.0.0.1", () => r()),
    )
    const closedPort = (unusedServer.address() as AddressInfo).port
    await new Promise<void>((r) => unusedServer.close(() => r()))

    const dir = mkdtempSync(join(tmpdir(), "postperch-webhook-test-"))
    const dbPath = join(dir, "db.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "src" }],
        targets: [
          { target_id: "t-flaky", idempotency: "delivery_id", max_attempts: 2 },
          {
            target_id: "t-redirect",
            idempotency: "delivery_id",
            max_attempts: 2,
          },
          { target_id: "t-bad", idempotency: "delivery_id", max_attempts: 2 },
          { target_id: "t-ntfy-zh" },
          { target_id: "t-unk-500" },
          { target_id: "t-unk-slow" },
          { target_id: "t-unk-refused" },
        ],
        lease_ttl: "400ms",
      }),
    )

    const gateway = await startCoreGateway(configPath, dbPath)
    const admin = await connectAdmin(gateway.url)
    cleanups.push(async () => {
      await admin.close()
      await gateway.stop()
      rmSync(dir, { recursive: true, force: true })
    })

    const msg = (
      await admin.call<{ message: { id: string } }>("message_create", {
        source_id: "src",
        external_id: "wh-msg-1",
        kind: "rss.item",
        title: "中文安全通知 PostPerch",
        content: "Body",
        content_type: "text/plain",
      })
    ).message

    const startWorkerFor = async (
      targetId: string,
      webhookUrl: string,
      idempotency: "delivery_id" | "unknown",
      format: "envelope" | "ntfy" = "envelope",
    ) => {
      const worker = new TargetWorker({
        postperchUrl: gateway.url,
        targetId,
        leaseTtlMs: 400,
        sendTimeoutMs: 120,
        fallbackPollIntervalMs: 0,
        logger: () => {},
        deliver: createWebhookDeliverHandler({
          webhookUrl,
          idempotency,
          format,
        }),
      })
      cleanups.push(() => worker.stop())
      await worker.start()
    }

    await Promise.all([
      startWorkerFor("t-flaky", `${sinkBase}/flaky`, "delivery_id"),
      startWorkerFor("t-redirect", `${sinkBase}/redirect`, "delivery_id"),
      startWorkerFor("t-bad", `${sinkBase}/bad-request`, "delivery_id"),
      startWorkerFor("t-ntfy-zh", `${sinkBase}/ntfy-zh`, "unknown", "ntfy"),
      startWorkerFor("t-unk-500", `${sinkBase}/always-500`, "unknown"),
      startWorkerFor("t-unk-slow", `${sinkBase}/slow`, "unknown"),
      startWorkerFor(
        "t-unk-refused",
        `http://127.0.0.1:${closedPort}/nope`,
        "unknown",
      ),
    ])

    const createDel = async (targetId: string, reqId: string) =>
      (
        await admin.call<{ delivery: { id: string } }>("delivery_create", {
          message_id: msg.id,
          target_id: targetId,
          request_id: reqId,
        })
      ).delivery.id

    const [
      idFlaky,
      idRedirect,
      idBad,
      idNtfyZh,
      idUnk500,
      idUnkSlow,
      idUnkRefused,
    ] = await Promise.all([
      createDel("t-flaky", "r-flaky"),
      createDel("t-redirect", "r-redirect"),
      createDel("t-bad", "r-bad"),
      createDel("t-ntfy-zh", "r-ntfy-zh"),
      createDel("t-unk-500", "r-unk-500"),
      createDel("t-unk-slow", "r-unk-slow"),
      createDel("t-unk-refused", "r-unk-refused"),
    ])

    const getDel = (id: string) =>
      admin.call<{
        delivery: {
          status: string
          attempt_count: number
          error?: { code: string }
          receipt?: { status: number }
        }
      }>("delivery_get", { delivery_id: id })

    await waitFor(async () => {
      const results = await Promise.all([
        getDel(idFlaky),
        getDel(idRedirect),
        getDel(idBad),
        getDel(idNtfyZh),
        getDel(idUnk500),
        getDel(idUnkSlow),
        getDel(idUnkRefused),
      ])
      return results.every(
        (r) =>
          r.delivery.status === "delivered" ||
          r.delivery.status === "failed" ||
          r.delivery.status === "unknown",
      )
    })

    const flaky = (await getDel(idFlaky)).delivery
    expect(flaky.status).toBe("delivered")
    expect(flaky.attempt_count).toBe(2)
    expect(flaky.receipt?.status).toBe(200)

    const ntfyZh = (await getDel(idNtfyZh)).delivery
    expect(ntfyZh.status).toBe("delivered")
    const ntfyHit = receivedRequests.find((r) => r.path === "/ntfy-zh")
    expect(ntfyHit?.title).toBe(
      encodeHeaderUtf8Rfc2047("中文安全通知 PostPerch"),
    )

    const redirect = (await getDel(idRedirect)).delivery
    expect(redirect.status).toBe("failed")
    expect(redirect.error?.code).toBe("http_redirect")
    expect(receivedRequests.some((r) => r.path === "/redirected-get")).toBe(
      false,
    )

    const bad = (await getDel(idBad)).delivery
    expect(bad.status).toBe("failed")
    expect(bad.error?.code).toBe("http_4xx")

    const unk500 = (await getDel(idUnk500)).delivery
    expect(unk500.status).toBe("unknown")
    expect(unk500.error?.code).toBe("http_5xx")

    const unkSlow = (await getDel(idUnkSlow)).delivery
    expect(unkSlow.status).toBe("unknown")
    expect(unkSlow.error?.code).toBe("delivery_uncertain")

    const unkRefused = (await getDel(idUnkRefused)).delivery
    expect(unkRefused.status).toBe("failed")
    expect(unkRefused.error?.code).toBe("network_unreachable")
  })

  it("keeps standalone CLI process alive while waiting for gateway startup and delivers once connected", async () => {
    const hits: string[] = []
    const sink: HttpServer = createServer((req, res) => {
      req.resume()
      req.on("end", () => {
        if (typeof req.headers["x-postperch-delivery-id"] === "string") {
          hits.push(req.headers["x-postperch-delivery-id"])
        }
        res.writeHead(200)
        res.end("ok")
      })
    })
    await new Promise<void>((r) => sink.listen(0, "127.0.0.1", () => r()))
    const sinkPort = (sink.address() as AddressInfo).port
    cleanups.push(
      () =>
        new Promise<void>((r) => {
          sink.close(() => r())
          sink.closeAllConnections()
        }),
    )

    const dir = mkdtempSync(join(tmpdir(), "postperch-cli-keepalive-"))
    const dbPath = join(dir, "db.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "src" }],
        targets: [{ target_id: "wh-cli", idempotency: "delivery_id" }],
        lease_ttl: "2s",
      }),
    )
    cleanups.push(async () => {
      rmSync(dir, { recursive: true, force: true })
    })

    const gatewayPort = await getFreePort()
    const gatewayUrl = `http://127.0.0.1:${gatewayPort}/mcp`

    // Start standalone webhook-target CLI BEFORE the gateway is listening!
    const cliChild: ChildProcess = spawn(
      process.execPath,
      [
        WEBHOOK_CLI,
        "--postperch-url",
        gatewayUrl,
        "--target-id",
        "wh-cli",
        "--webhook-url",
        `http://127.0.0.1:${sinkPort}/hook`,
        "--idempotency",
        "delivery_id",
        "--lease-ttl",
        "2s",
        "--timeout",
        "500ms",
        "--fallback-poll",
        "0",
      ],
      { stdio: ["ignore", "pipe", "pipe"] },
    )
    let cliStderr = ""
    cliChild.stderr?.on("data", (c: Buffer) => {
      cliStderr += c.toString("utf8")
    })
    cleanups.push(
      () =>
        new Promise<void>((resolveStop) => {
          if (cliChild.exitCode !== null || cliChild.signalCode !== null) {
            resolveStop()
            return
          }
          cliChild.once("exit", () => resolveStop())
          cliChild.kill("SIGTERM")
        }),
    )

    // Wait until reconnect_scheduled is logged and verify CLI has NOT exited with code 0!
    await waitFor(() => cliStderr.includes("reconnect_scheduled"), 3000)
    await new Promise((r) => setTimeout(r, 150))
    expect(cliChild.exitCode).toBeNull()

    // Now start the gateway on that port -> CLI reconnects and delivers!
    const gateway = await startCoreGateway(configPath, dbPath, gatewayPort)
    const admin = await connectAdmin(gateway.url)
    cleanups.push(async () => {
      await admin.close()
      await gateway.stop()
    })

    await waitFor(() => cliStderr.includes("worker_connected"), 5000)

    const msg = (
      await admin.call<{ message: { id: string } }>("message_create", {
        source_id: "src",
        external_id: "ka-1",
        kind: "test",
        title: "Keepalive",
        content: "Works",
        content_type: "text/plain",
      })
    ).message
    const del = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "wh-cli",
        request_id: "ka-req-1",
      })
    ).delivery

    await waitFor(() => hits.includes(del.id), 5000)
    expect(hits).toEqual([del.id])
  })
})
