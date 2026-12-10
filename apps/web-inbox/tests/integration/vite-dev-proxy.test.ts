import { type ChildProcess, spawn } from "node:child_process"
import { mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { request as httpRequest } from "node:http"
import { createServer as createNetServer } from "node:net"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import { createServer as createViteServer } from "vite"
import { afterEach, describe, expect, it } from "vitest"
import { startWebInboxServer } from "../../src/server/index.js"
import type { Message } from "../../src/shared/types.js"
import { createWebInboxViteConfig } from "../../vite.config.js"

const CORE_CLI = resolve(import.meta.dirname, "../../../../dist/cli.js")
const APP_ROOT = resolve(import.meta.dirname, "../..")
const PUBLIC_DIR = resolve(APP_ROOT, "dist/public")

function getFreePort(): Promise<number> {
  return new Promise((resolvePort, rejectPort) => {
    const server = createNetServer()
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
          // Wait for complete line.
        }
      }
    }
    child.stderr?.on("data", onData)
    child.once("exit", (code) => {
      if (!settled) {
        rejectReady(new Error(`Core gateway exited early (${String(code)})`))
      }
    })
  })
}

function rawHttp(options: {
  port: number
  method: string
  path: string
  headers?: Record<string, string>
  body?: string
}): Promise<{ status: number; body: string }> {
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

describe("Vite dev proxy security and same-origin POST forwarding", () => {
  const cleanups: Array<() => Promise<void> | void> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn !== undefined) {
        await fn()
      }
    }
  })

  it("allows same-origin dev POST to BFF and blocks cross-origin / missing-origin POST with 403", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-web-vite-"))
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

    const gwPort = await getFreePort()
    const gateway = await startCoreGateway(configPath, dbPath, gwPort)
    cleanups.push(() => gateway.stop())

    const client = new Client({ name: "vite-test-client", version: "0.4.0" })
    const transport = new StreamableHTTPClientTransport(new URL(gateway.url))
    await client.connect(transport)
    cleanups.push(async () => {
      await transport.terminateSession().catch(() => {})
      await Promise.allSettled([client.close(), transport.close()])
    })

    const created = await client.callTool({
      name: "message_create",
      arguments: {
        source_id: "rss-demo",
        external_id: "vite-msg-1",
        kind: "article",
        title: "Vite Proxy Message",
        content: "Body",
        content_type: "text/plain",
      },
    })
    const msg = (created.structuredContent as { message: Message }).message

    const bff = await startWebInboxServer({
      postperchUrl: gateway.url,
      host: "127.0.0.1",
      port: 0,
      publicDir: PUBLIC_DIR,
      logger: () => {},
    })
    cleanups.push(() => bff.close())

    const vitePort = await getFreePort()
    const viteServer = await createViteServer({
      ...createWebInboxViteConfig({
        devHost: "127.0.0.1",
        devPort: vitePort,
        bffOrigin: bff.url,
      }),
      root: APP_ROOT,
      configFile: false,
      logLevel: "silent",
    })
    await viteServer.listen()
    cleanups.push(() => viteServer.close())

    // 1. Valid same-origin POST via Vite dev proxy succeeds
    const okPost = await rawHttp({
      port: vitePort,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg.id)}/read`,
      headers: {
        "host": `127.0.0.1:${vitePort}`,
        "origin": `http://127.0.0.1:${vitePort}`,
        "content-type": "application/json",
      },
      body: JSON.stringify({ read: true }),
    })
    expect(okPost.status).toBe(200)
    expect(JSON.parse(okPost.body).message.read_status).toBe("read")

    // 2. Cross-origin POST via Vite dev proxy is blocked with 403 (never unconditionally rewritten)
    const crossOriginPost = await rawHttp({
      port: vitePort,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg.id)}/read`,
      headers: {
        "host": `127.0.0.1:${vitePort}`,
        "origin": "http://evil.example:9999",
        "content-type": "application/json",
      },
      body: JSON.stringify({ read: false }),
    })
    expect(crossOriginPost.status).toBe(403)
    expect(JSON.parse(crossOriginPost.body).error.code).toBe("forbidden_origin")

    // 3. Missing Origin POST via Vite dev proxy is blocked with 403
    const missingOriginPost = await rawHttp({
      port: vitePort,
      method: "POST",
      path: `/api/messages/${encodeURIComponent(msg.id)}/read`,
      headers: {
        "host": `127.0.0.1:${vitePort}`,
        "content-type": "application/json",
      },
      body: JSON.stringify({ read: false }),
    })
    expect(missingOriginPost.status).toBe(403)
  })
})
