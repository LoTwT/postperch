import {
  createServer,
  type IncomingMessage,
  type Server as HttpServer,
  type ServerResponse,
} from "node:http"
import type { AddressInfo } from "node:net"
import { StreamableHTTPServerTransport } from "@modelcontextprotocol/sdk/server/streamableHttp.js"
import type { RequestContext } from "../domain/types.js"
import type { PostPerchService } from "../service/postperch-service.js"
import { createMcpServer } from "./server.js"

export interface HttpServerOptions {
  host?: string
  port?: number
  path?: string
  context?: RequestContext
}

export interface HttpServerHandle {
  host: string
  port: number
  path: string
  url: string
  server: HttpServer
  close(): Promise<void>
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

async function handleMcpPost(
  req: IncomingMessage,
  res: ServerResponse,
  service: PostPerchService,
  context: RequestContext,
): Promise<void> {
  const mcpServer = createMcpServer(service, context)
  const transport = new StreamableHTTPServerTransport({
    sessionIdGenerator: undefined,
    enableJsonResponse: true,
  })

  res.on("close", () => {
    void transport.close()
    void mcpServer.close()
  })

  await mcpServer.connect(transport)
  await transport.handleRequest(req, res)
}

export async function startHttpServer(
  service: PostPerchService,
  options: HttpServerOptions = {},
): Promise<HttpServerHandle> {
  const host = options.host ?? "127.0.0.1"
  const port = options.port ?? 3721
  const mcpPath = options.path ?? "/mcp"
  const context = options.context ?? {}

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

    if (req.method !== "POST") {
      sendJson(res, 405, {
        jsonrpc: "2.0",
        error: { code: -32000, message: "Method not allowed" },
        id: null,
      })
      return
    }

    void handleMcpPost(req, res, service, context).catch((error: unknown) => {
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
    close() {
      return new Promise<void>((resolve, reject) => {
        httpServer.close((error) => {
          if (error) {
            reject(error)
            return
          }
          resolve()
        })
        httpServer.closeIdleConnections()
      })
    },
  }
}
