import { type ChildProcess, spawn } from "node:child_process"
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs"
import { createServer } from "node:net"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import { afterEach, describe, expect, it } from "vitest"
import {
  buildTargetPendingUri,
  parseDurationMs,
  TargetWorker,
  validateTargetWorkerOptions,
  type WorkerLogRecord,
} from "../src/index.js"

const CORE_CLI = resolve(import.meta.dirname, "../../../dist/cli.js")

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
            const readyUrl = parsed.url
            resolveReady({
              url: readyUrl,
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
          // Wait for complete JSON line.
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

async function connectClient(url: string): Promise<{
  call<T>(name: string, args: Record<string, unknown>): Promise<T>
  close(): Promise<void>
}> {
  const client = new Client({ name: "worker-test-helper", version: "0.3.0" })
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
        throw new Error(`MCP tool ${name} failed: ${JSON.stringify(parsed)}`)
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

describe("@postperch/target-worker validation", () => {
  it("enforces integer timeouts strictly below leaseTtlMs * 0.5 and parses durations", () => {
    expect(parseDurationMs("30s")).toBe(30_000)
    expect(parseDurationMs("500ms")).toBe(500)
    expect(parseDurationMs("5000")).toBe(5000)
    expect(parseDurationMs("0", "poll", true)).toBe(0)
    expect(buildTargetPendingUri("feishu/ops#1")).toBe(
      "postperch://targets/feishu%2Fops%231/pending",
    )

    expect(() =>
      validateTargetWorkerOptions({
        postperchUrl: "http://127.0.0.1:3721/mcp",
        targetId: "t1",
        leaseTtlMs: 1000,
        sendTimeoutMs: 500,
        deliver: () =>
          Promise.resolve({ kind: "delivered", receipt: { ok: true } }),
      }),
    ).toThrow(/strictly less than leaseTtlMs \* 0\.5/)

    expect(() =>
      validateTargetWorkerOptions({
        postperchUrl: "http://127.0.0.1:3721/mcp",
        targetId: "t1",
        leaseTtlMs: 10,
        sendTimeoutMs: 4.9,
        deliver: () =>
          Promise.resolve({ kind: "delivered", receipt: { ok: true } }),
      }),
    ).toThrow(/positive integer/)

    expect(() =>
      validateTargetWorkerOptions({
        postperchUrl: "ftp://invalid",
        targetId: "t1",
        leaseTtlMs: 1000,
        sendTimeoutMs: 200,
        deliver: () =>
          Promise.resolve({ kind: "delivered", receipt: { ok: true } }),
      }),
    ).toThrow(/http or https/)

    const pkg = JSON.parse(
      readFileSync(new URL("../package.json", import.meta.url), "utf8"),
    ) as { version: string }
    const defaultCfg = validateTargetWorkerOptions({
      postperchUrl: "http://127.0.0.1:3721/mcp",
      targetId: "t1",
      leaseTtlMs: 1000,
      sendTimeoutMs: 200,
      deliver: () =>
        Promise.resolve({ kind: "delivered", receipt: { ok: true } }),
    })
    expect(defaultCfg.clientVersion).toBe(pkg.version)

    const customCfg = validateTargetWorkerOptions({
      postperchUrl: "http://127.0.0.1:3721/mcp",
      targetId: "t1",
      leaseTtlMs: 1000,
      sendTimeoutMs: 200,
      clientVersion: "9.9.9-custom",
      deliver: () =>
        Promise.resolve({ kind: "delivered", receipt: { ok: true } }),
    })
    expect(customCfg.clientVersion).toBe("9.9.9-custom")
  })
})

describe("@postperch/target-worker integration against PostPerch HTTP gateway", () => {
  const cleanups: Array<() => Promise<void>> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn) {
        await fn()
      }
    }
  })

  it("fails fast when target_id is not configured on the gateway", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-worker-invalid-"))
    const dbPath = join(dir, "db.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "src-1" }],
        targets: [{ target_id: "configured-only" }],
        lease_ttl: "2s",
      }),
    )

    const port = await getFreePort()
    const gateway = await startCoreGateway(configPath, dbPath, port)
    cleanups.push(async () => {
      await gateway.stop()
      rmSync(dir, { recursive: true, force: true })
    })

    const worker = new TargetWorker({
      postperchUrl: gateway.url,
      targetId: "missing-target",
      leaseTtlMs: 2000,
      sendTimeoutMs: 500,
      fallbackPollIntervalMs: 0,
      logger: () => {},
      deliver: () =>
        Promise.resolve({ kind: "delivered", receipt: { ok: true } }),
    })

    await expect(worker.start()).rejects.toThrow(/missing-target|configured/i)
  })

  it("drains startup backlog, handles SSE push (with fallback disabled), abandon-and-retry, and late claim_not_active", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-worker-core-"))
    const dbPath = join(dir, "db.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "src-1" }],
        targets: [
          { target_id: "t-idem", idempotency: "delivery_id", max_attempts: 2 },
        ],
        lease_ttl: "400ms",
      }),
    )

    const port = await getFreePort()
    const gateway = await startCoreGateway(configPath, dbPath, port)
    const admin = await connectClient(gateway.url)
    cleanups.push(async () => {
      await admin.close().catch(() => {})
      await gateway.stop()
      rmSync(dir, { recursive: true, force: true })
    })

    const msg = (
      await admin.call<{ message: { id: string } }>("message_create", {
        source_id: "src-1",
        external_id: "m-1",
        kind: "test",
        title: "Worker core test",
        content: "Hello",
        content_type: "text/plain",
      })
    ).message

    const dStartup = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-idem",
        request_id: "req-startup",
      })
    ).delivery

    const logs: WorkerLogRecord[] = []
    const worker = new TargetWorker({
      postperchUrl: gateway.url,
      targetId: "t-idem",
      // Intentionally slightly larger than server lease_ttl (400ms) so req-late finishes
      // before sendTimeoutMs (450ms) and exercises real claim_not_active handling.
      leaseTtlMs: 1000,
      sendTimeoutMs: 490,
      // Disable fallback polling so SSE push wakeup is exercised directly.
      fallbackPollIntervalMs: 0,
      logger: (rec) => logs.push(rec),
      deliver: async (delivery) => {
        if (
          delivery.request_id === "req-abandon" &&
          delivery.attempt_count === 1
        ) {
          return { kind: "abandon", reason: "simulated_transient_503" }
        }
        if (
          delivery.request_id === "req-late" &&
          delivery.attempt_count === 1
        ) {
          await new Promise((r) => setTimeout(r, 440))
          return { kind: "delivered", receipt: { late: true } }
        }
        return {
          kind: "delivered",
          receipt: {
            req: delivery.request_id,
            attempt: delivery.attempt_count,
          },
        }
      },
    })
    cleanups.push(() => worker.stop())

    await worker.start()

    // Startup backlog drained immediately.
    await waitFor(async () => {
      const res = await admin.call<{ delivery: { status: string } }>(
        "delivery_get",
        { delivery_id: dStartup.id },
      )
      return res.delivery.status === "delivered"
    })
    const startupFinal = await admin.call<{ delivery: { status: string } }>(
      "delivery_get",
      { delivery_id: dStartup.id },
    )
    expect(startupFinal.delivery.status).toBe("delivered")

    // Abandon attempt 1 -> Next-Deadline Timer settles expired lease -> SSE push wakes worker for attempt 2 -> delivered!
    const dAbandon = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-idem",
        request_id: "req-abandon",
      })
    ).delivery
    await waitFor(async () => {
      const res = await admin.call<{
        delivery: { status: string; attempt_count: number }
      }>("delivery_get", { delivery_id: dAbandon.id })
      return (
        res.delivery.status === "delivered" && res.delivery.attempt_count === 2
      )
    })
    const abandonFinal = await admin.call<{
      delivery: { status: string; attempt_count: number }
    }>("delivery_get", { delivery_id: dAbandon.id })
    expect(abandonFinal.delivery).toMatchObject({
      status: "delivered",
      attempt_count: 2,
    })

    // Late report receives claim_not_active, logs warning, and worker cleanly handles attempt 2.
    const dLate = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-idem",
        request_id: "req-late",
      })
    ).delivery
    await waitFor(async () => {
      const res = await admin.call<{
        delivery: { status: string; attempt_count: number }
      }>("delivery_get", { delivery_id: dLate.id })
      return (
        res.delivery.status === "delivered" && res.delivery.attempt_count === 2
      )
    })
    expect(logs.some((l) => l.event === "late_report_claim_not_active")).toBe(
      true,
    )
  })

  it("recovers from live 404 session invalidation, retries in-flight report across reconnect, and drains gracefully on stop", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-worker-reconnect-"))
    const dbPath = join(dir, "db.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "src-1" }],
        targets: [{ target_id: "t-unk", idempotency: "unknown" }],
        lease_ttl: "2s",
      }),
    )

    const port = await getFreePort()
    let gateway = await startCoreGateway(configPath, dbPath, port)
    let admin = await connectClient(gateway.url)
    cleanups.push(async () => {
      await admin.close().catch(() => {})
      await gateway.stop()
      rmSync(dir, { recursive: true, force: true })
    })

    const msg = (
      await admin.call<{ message: { id: string } }>("message_create", {
        source_id: "src-1",
        external_id: "m-rec",
        kind: "test",
        title: "Reconnect test",
        content: "Body",
        content_type: "text/plain",
      })
    ).message

    let releaseGracefulGate: (() => void) | undefined
    let gracefulStartedResolve: (() => void) | undefined
    const gracefulStarted = new Promise<void>((r) => {
      gracefulStartedResolve = r
    })

    const worker = new TargetWorker({
      postperchUrl: gateway.url,
      targetId: "t-unk",
      leaseTtlMs: 2000,
      sendTimeoutMs: 800,
      fallbackPollIntervalMs: 150,
      reconnectBaseDelayMs: 50,
      reconnectMaxDelayMs: 200,
      logger: () => {},
      deliver: async (delivery) => {
        if (delivery.request_id === "req-inflight-404") {
          // Invalidate the worker's live HTTP session while deliver() is in flight!
          const sid = worker.activeSessionId
          if (sid !== undefined) {
            await fetch(gateway.url, {
              method: "DELETE",
              headers: { "Mcp-Session-Id": sid },
            })
          }
          return { kind: "delivered", receipt: { survived_404: true } }
        }
        if (delivery.request_id === "req-graceful") {
          gracefulStartedResolve?.()
          await new Promise<void>((resolveGate) => {
            releaseGracefulGate = resolveGate
          })
          return { kind: "delivered", receipt: { graceful: true } }
        }
        return { kind: "delivered", receipt: { req: delivery.request_id } }
      },
    })
    cleanups.push(() => worker.stop())

    await worker.start()

    // 1. Session deleted via DELETE /mcp during in-flight unknown delivery:
    //    worker MUST rebuild session and retry delivery_report so it lands as delivered (NOT lease_expired unknown!).
    const dInflight = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-unk",
        request_id: "req-inflight-404",
      })
    ).delivery
    await waitFor(async () => {
      const res = await admin.call<{ delivery: { status: string } }>(
        "delivery_get",
        { delivery_id: dInflight.id },
      )
      return res.delivery.status === "delivered"
    })

    // 2. Gateway restart invalidates session -> worker reconnects and processes new delivery.
    await admin.close()
    await gateway.stop()
    gateway = await startCoreGateway(configPath, dbPath, port)
    admin = await connectClient(gateway.url)

    const dAfterRestart = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-unk",
        request_id: "req-after-restart",
      })
    ).delivery
    await waitFor(async () => {
      const res = await admin.call<{ delivery: { status: string } }>(
        "delivery_get",
        { delivery_id: dAfterRestart.id },
      )
      return res.delivery.status === "delivered"
    })

    // 3. Graceful stop waits for in-flight delivery and does not claim new items.
    const dGraceful = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-unk",
        request_id: "req-graceful",
      })
    ).delivery
    await gracefulStarted
    const stopPromise = worker.stop()
    const dNotClaimed = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-unk",
        request_id: "req-while-stopping",
      })
    ).delivery
    releaseGracefulGate?.()
    await stopPromise

    const gracefulRead = await admin.call<{ delivery: { status: string } }>(
      "delivery_get",
      { delivery_id: dGraceful.id },
    )
    expect(gracefulRead.delivery.status).toBe("delivered")

    const notClaimedRead = await admin.call<{ delivery: { status: string } }>(
      "delivery_get",
      { delivery_id: dNotClaimed.id },
    )
    expect(notClaimedRead.delivery.status).toBe("pending")
  })

  it("still reports in-flight outcome via report-only reconnect when stop() overlaps with 404 session loss", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-worker-stop-404-"))
    const dbPath = join(dir, "db.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "src-1" }],
        targets: [{ target_id: "t-unk", idempotency: "unknown" }],
        lease_ttl: "3s",
      }),
    )

    const port = await getFreePort()
    const gateway = await startCoreGateway(configPath, dbPath, port)
    const admin = await connectClient(gateway.url)
    cleanups.push(async () => {
      await admin.close().catch(() => {})
      await gateway.stop()
      rmSync(dir, { recursive: true, force: true })
    })

    const msg = (
      await admin.call<{ message: { id: string } }>("message_create", {
        source_id: "src-1",
        external_id: "m-stop-404",
        kind: "test",
        title: "Stop+404 overlap",
        content: "Body",
        content_type: "text/plain",
      })
    ).message

    let releaseDeliver: (() => void) | undefined
    let deliverStartedResolve: (() => void) | undefined
    const deliverStarted = new Promise<void>((r) => {
      deliverStartedResolve = r
    })

    const worker = new TargetWorker({
      postperchUrl: gateway.url,
      targetId: "t-unk",
      leaseTtlMs: 3000,
      sendTimeoutMs: 1200,
      fallbackPollIntervalMs: 0,
      shutdownGraceMs: 2500,
      logger: () => {},
      deliver: async () => {
        deliverStartedResolve?.()
        await new Promise<void>((resolveGate) => {
          releaseDeliver = resolveGate
        })
        return { kind: "delivered", receipt: { survived_stop_404: true } }
      },
    })
    cleanups.push(() => worker.stop())
    await worker.start()

    const dOverlap = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-unk",
        request_id: "req-stop-404",
      })
    ).delivery
    await deliverStarted

    // Delete the worker's live MCP session (simulating 404 session loss) AND trigger stop() simultaneously.
    const sid = worker.activeSessionId
    expect(sid).toBeDefined()
    if (sid !== undefined) {
      await fetch(gateway.url, {
        method: "DELETE",
        headers: { "Mcp-Session-Id": sid },
      })
    }
    const stopPromise = worker.stop()

    // Enqueue a second delivery while stopping: the report-only reconnect MUST NOT claim it!
    const dPending = (
      await admin.call<{ delivery: { id: string } }>("delivery_create", {
        message_id: msg.id,
        target_id: "t-unk",
        request_id: "req-must-stay-pending",
      })
    ).delivery

    releaseDeliver?.()
    await stopPromise

    const overlapFinal = await admin.call<{
      delivery: { status: string; receipt?: { survived_stop_404?: boolean } }
    }>("delivery_get", { delivery_id: dOverlap.id })
    expect(overlapFinal.delivery).toMatchObject({
      status: "delivered",
      receipt: { survived_stop_404: true },
    })

    const pendingFinal = await admin.call<{ delivery: { status: string } }>(
      "delivery_get",
      { delivery_id: dPending.id },
    )
    expect(pendingFinal.delivery.status).toBe("pending")
  })
})
