import { randomUUID } from "node:crypto"
import {
  createServer,
  type IncomingMessage,
  type Server as HttpServer,
  type ServerResponse,
} from "node:http"
import type { AddressInfo } from "node:net"
import type { Server as McpServer } from "@modelcontextprotocol/sdk/server/index.js"
import { StreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/streamableHttp.js"
import { isInitializeRequest } from "@modelcontextprotocol/sdk/types.js"
import type { RequestContext } from "../domain/types.js"
import type { PostPerchService } from "../service/postperch-service.js"
import { createMcpServer } from "./server.js"

const DEFAULT_IDLE_SESSION_TIMEOUT_MS = 30 * 60_000
const MAX_INIT_BODY_BYTES = 4 * 1024 * 1024
const LOOPBACK_HOSTS = new Set(["localhost", "127.0.0.1", "::1", "[::1]"])

class PayloadTooLargeError extends Error {
  constructor() {
    super(`Request body exceeds maximum size of ${MAX_INIT_BODY_BYTES} bytes`)
    this.name = "PayloadTooLargeError"
  }
}

export interface HttpServerOptions {
  host?: string
  port?: number
  path?: string
  context?: RequestContext
  idleSessionTimeoutMs?: number
}

export interface HttpServerHandle {
  host: string
  port: number
  path: string
  url: string
  server: HttpServer
  close(): Promise<void>
}

interface SessionEntry {
  sessionId: string
  server: McpServer
  transport: StreamableHTTPServerTransport
  activeSseCount: number
  lastActivityMs: number
}

function sendJson(
  res: ServerResponse,
  statusCode: number,
  body: Record<string, unknown>,
): void {
  const payload = JSON.stringify(body)
  res.writeHead(statusCode, {
    "content-type": "application/json; charset=utf-8",
    "content-length": Buffer.byteLength(payload),
  })
  res.end(payload)
}

function isAllowedOrigin(origin: string | undefined): boolean {
  if (origin === undefined) {
    return true
  }
  try {
    const parsed = new URL(origin)
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
      return false
    }
    return LOOPBACK_HOSTS.has(parsed.hostname)
  } catch {
    return false
  }
}

function getSessionIdHeader(req: IncomingMessage): string | undefined {
  const raw = req.headers["mcp-session-id"]
  if (typeof raw === "string" && raw.length > 0) {
    return raw
  }
  if (Array.isArray(raw) && raw.length > 0 && raw[0] !== undefined) {
    return raw[0]
  }
  return undefined
}

async function readJsonBody(
  req: IncomingMessage,
  maxBytes = MAX_INIT_BODY_BYTES,
): Promise<unknown> {
  const chunks: Buffer[] = []
  let totalBytes = 0
  for await (const chunk of req) {
    const buf = typeof chunk === "string" ? Buffer.from(chunk) : chunk
    totalBytes += buf.byteLength
    if (totalBytes > maxBytes) {
      throw new PayloadTooLargeError()
    }
    chunks.push(buf)
  }
  const text = Buffer.concat(chunks).toString("utf8")
  return JSON.parse(text)
}

export async function startHttpServer(
  service: PostPerchService,
  options: HttpServerOptions = {},
): Promise<HttpServerHandle> {
  const host = options.host ?? "127.0.0.1"
  const port = options.port ?? 3721
  const mcpPath = options.path ?? "/mcp"
  const context = options.context ?? {}
  const idleSessionTimeoutMs =
    options.idleSessionTimeoutMs ?? DEFAULT_IDLE_SESSION_TIMEOUT_MS

  const sessions = new Map<string, SessionEntry>()

  const cleanupSession = (sessionId: string) => {
    const entry = sessions.get(sessionId)
    if (entry === undefined) {
      return
    }
    sessions.delete(sessionId)
    void entry.server.close()
  }

  const reaperIntervalMs = Math.max(
    50,
    Math.min(Math.floor(idleSessionTimeoutMs / 2), 60_000),
  )
  const reaperTimer = setInterval(() => {
    const now = Date.now()
    for (const [sessionId, entry] of sessions) {
      if (
        entry.activeSseCount === 0 &&
        now - entry.lastActivityMs >= idleSessionTimeoutMs
      ) {
        sessions.delete(sessionId)
        void entry.transport.close()
        void entry.server.close()
      }
    }
  }, reaperIntervalMs)
  reaperTimer.unref()

  async function handleMcpRequest(
    req: IncomingMessage,
    res: ServerResponse,
  ): Promise<void> {
    if (!isAllowedOrigin(req.headers.origin)) {
      sendJson(res, 403, {
        jsonrpc: "2.0",
        error: { code: -32000, message: "Forbidden origin" },
        id: null,
      })
      return
    }

    const sessionId = getSessionIdHeader(req)

    if (req.method === "POST") {
      if (sessionId !== undefined) {
        const existing = sessions.get(sessionId)
        if (existing === undefined) {
          sendJson(res, 404, {
            jsonrpc: "2.0",
            error: { code: -32001, message: "Session not found" },
            id: null,
          })
          return
        }
        existing.lastActivityMs = Date.now()
        await existing.transport.handleRequest(req, res)
        return
      }

      let parsedBody: unknown
      try {
        parsedBody = await readJsonBody(req)
      } catch (error) {
        if (error instanceof PayloadTooLargeError) {
          sendJson(res, 413, {
            jsonrpc: "2.0",
            error: { code: -32000, message: error.message },
            id: null,
          })
          return
        }
        sendJson(res, 400, {
          jsonrpc: "2.0",
          error: { code: -32700, message: "Parse error: invalid JSON body" },
          id: null,
        })
        return
      }

      if (!isInitializeRequest(parsedBody)) {
        sendJson(res, 400, {
          jsonrpc: "2.0",
          error: {
            code: -32000,
            message:
              "Bad Request: missing Mcp-Session-Id for non-initialize request",
          },
          id: null,
        })
        return
      }

      const mcpServer = createMcpServer(service, { context })
      let assignedSessionId: string | undefined
      const transport = new StreamableHTTPServerTransport({
        sessionIdGenerator: () => randomUUID(),
        enableJsonResponse: true,
        onsessioninitialized: (sid) => {
          assignedSessionId = sid
          sessions.set(sid, {
            sessionId: sid,
            server: mcpServer,
            transport,
            activeSseCount: 0,
            lastActivityMs: Date.now(),
          })
        },
        onsessionclosed: (sid) => {
          cleanupSession(sid)
        },
      })

      transport.onclose = () => {
        if (assignedSessionId !== undefined) {
          cleanupSession(assignedSessionId)
        } else {
          void mcpServer.close()
        }
      }

      try {
        await mcpServer.connect(transport)
        await transport.handleRequest(req, res, parsedBody)
      } finally {
        if (assignedSessionId === undefined) {
          await transport.close().catch(() => {})
        }
      }
      return
    }

    if (req.method === "GET") {
      if (sessionId === undefined) {
        sendJson(res, 400, {
          jsonrpc: "2.0",
          error: { code: -32000, message: "Missing Mcp-Session-Id header" },
          id: null,
        })
        return
      }
      const existing = sessions.get(sessionId)
      if (existing === undefined) {
        sendJson(res, 404, {
          jsonrpc: "2.0",
          error: { code: -32001, message: "Session not found" },
          id: null,
        })
        return
      }
      existing.activeSseCount += 1
      existing.lastActivityMs = Date.now()
      res.once("close", () => {
        existing.activeSseCount = Math.max(0, existing.activeSseCount - 1)
        existing.lastActivityMs = Date.now()
      })
      await existing.transport.handleRequest(req, res)
      return
    }

    if (req.method === "DELETE") {
      if (sessionId === undefined) {
        sendJson(res, 400, {
          jsonrpc: "2.0",
          error: { code: -32000, message: "Missing Mcp-Session-Id header" },
          id: null,
        })
        return
      }
      const existing = sessions.get(sessionId)
      if (existing === undefined) {
        sendJson(res, 404, {
          jsonrpc: "2.0",
          error: { code: -32001, message: "Session not found" },
          id: null,
        })
        return
      }
      await existing.transport.handleRequest(req, res)
      cleanupSession(sessionId)
      return
    }

    sendJson(res, 405, {
      jsonrpc: "2.0",
      error: { code: -32000, message: "Method not allowed" },
      id: null,
    })
  }

  const httpServer = createServer((req, res) => {
    let requestUrl: URL
    try {
      requestUrl = new URL(req.url ?? "/", "http://localhost")
    } catch {
      sendJson(res, 400, {
        error: { code: "invalid_argument", message: "Malformed request URL" },
      })
      return
    }

    if (requestUrl.pathname === "/health" && req.method === "GET") {
      sendJson(res, 200, { status: "ok" })
      return
    }

    if (requestUrl.pathname !== mcpPath) {
      sendJson(res, 404, {
        error: { code: "not_found", message: "Endpoint not found" },
      })
      return
    }

    void handleMcpRequest(req, res).catch((error: unknown) => {
      console.error("PostPerch HTTP MCP request failed:", error)
      if (!res.headersSent) {
        sendJson(res, 500, {
          jsonrpc: "2.0",
          error: { code: -32603, message: "Internal server error" },
          id: null,
        })
      }
    })
  })

  await new Promise<void>((resolve, reject) => {
    const onError = (error: Error) => {
      httpServer.off("listening", onListening)
      reject(error)
    }
    const onListening = () => {
      httpServer.off("error", onError)
      resolve()
    }
    httpServer.once("error", onError)
    httpServer.once("listening", onListening)
    httpServer.listen(port, host)
  })

  const address = httpServer.address() as AddressInfo
  const boundPort = address.port
  const urlHost =
    host.includes(":") && !host.startsWith("[") ? `[${host}]` : host
  const url = `http://${urlHost}:${boundPort}${mcpPath}`

  return {
    host,
    port: boundPort,
    path: mcpPath,
    url,
    server: httpServer,
    async close() {
      clearInterval(reaperTimer)
      const activeEntries = [...sessions.values()]
      sessions.clear()
      await Promise.allSettled(
        activeEntries.map(async (entry) => {
          await Promise.allSettled([
            entry.transport.close(),
            entry.server.close(),
          ])
        }),
      )
      await new Promise<void>((resolve, reject) => {
        httpServer.close((error) => {
          if (error) {
            reject(error)
            return
          }
          resolve()
        })
        httpServer.closeAllConnections()
      })
    },
  }
}
