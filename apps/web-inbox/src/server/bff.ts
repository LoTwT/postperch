import { readFile, stat } from "node:fs/promises"
import {
  createServer,
  type IncomingMessage,
  type Server,
  type ServerResponse,
} from "node:http"
import type { AddressInfo } from "node:net"
import path from "node:path"
import { fileURLToPath } from "node:url"
import type {
  DeliveryCreateResponse,
  DeliveryGetResponse,
  DeliveryListResponse,
  DeliveryStatus,
  ExpectedTriageBaseline,
  FinalizedBy,
  HealthResponse,
  MessageGetResponse,
  MessageListResponse,
  MessageReadResponse,
  MessageTriageResponse,
  ReadStatus,
  TargetsResponse,
  TriageActor,
  TriageStatus,
} from "../shared/types.js"
import {
  formatListenUrl,
  type NormalizedWebInboxConfig,
  validateWebInboxConfig,
  type WebInboxCliOptions,
} from "./config.js"
import { BffHttpError } from "./errors.js"
import { defaultStderrLogger, type HubLogger, McpHub } from "./mcp-hub.js"
import {
  applySecurityHeaders,
  readJsonBody,
  validateHostHeader,
  validateJsonContentType,
  validateWriteOrigin,
} from "./security.js"
import { SseHub } from "./sse.js"

const READ_STATUSES = new Set<ReadStatus>(["unread", "read"])
const TRIAGE_STATUSES = new Set<TriageStatus>([
  "untriaged",
  "triaged",
  "archived",
  "dismissed",
])
const TRIAGE_ACTORS = new Set<TriageActor>(["human", "agent"])
const DELIVERY_STATUSES = new Set<DeliveryStatus>([
  "pending",
  "claimed",
  "delivered",
  "failed",
  "unknown",
])
const FINALIZED_BY_VALUES = new Set<FinalizedBy>(["sender", "lease_expired"])

const CONTENT_TYPES: Readonly<Record<string, string>> = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".ico": "image/x-icon",
  ".woff2": "font/woff2",
  ".txt": "text/plain; charset=utf-8",
}

const DEFAULT_PUBLIC_DIR = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "../public",
)

export interface WebInboxServerOptions extends Partial<WebInboxCliOptions> {
  publicDir?: string
  logger?: HubLogger
  requestTimeoutMs?: number
  debounceMs?: number
  maxDebounceDelayMs?: number
  reconnectBaseDelayMs?: number
  reconnectMaxDelayMs?: number
  catchUpRetryBaseMs?: number
  sseHeartbeatMs?: number
  onBeforeSubscribe?: () => Promise<void>
  onBeforeEventListPage?: (pageIndex: number) => Promise<void> | void
}

export interface RunningWebInboxServer {
  url: string
  host: string
  port: number
  hub: McpHub
  sse: SseHub
  close: () => Promise<void>
}

function sendJson(res: ServerResponse, status: number, body: unknown): void {
  res.statusCode = status
  res.setHeader("content-type", "application/json; charset=utf-8")
  res.setHeader("cache-control", "no-store")
  applySecurityHeaders(res, false)
  res.end(JSON.stringify(body))
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function requireNonEmptyString(value: unknown, field: string): string {
  if (typeof value !== "string" || value.trim().length === 0) {
    throw new BffHttpError(
      400,
      "invalid_argument",
      `Field "${field}" must be a non-empty string`,
    )
  }
  return value
}

function decodePathParamOnce(rawSegment: string, name: string): string {
  let decoded: string
  try {
    decoded = decodeURIComponent(rawSegment)
  } catch {
    throw new BffHttpError(
      400,
      "invalid_argument",
      `Invalid percent-encoding in path parameter "${name}"`,
    )
  }
  if (decoded.trim().length === 0) {
    throw new BffHttpError(
      400,
      "invalid_argument",
      `Path parameter "${name}" must not be empty`,
    )
  }
  return decoded
}

function parseOptionalLimit(raw: string | null): number | undefined {
  if (raw === null || raw.length === 0) {
    return undefined
  }
  if (!/^\d+$/.test(raw)) {
    throw new BffHttpError(
      400,
      "invalid_argument",
      `Invalid limit "${raw}": expected an integer between 1 and 100`,
    )
  }
  const value = Number.parseInt(raw, 10)
  if (value < 1 || value > 100) {
    throw new BffHttpError(
      400,
      "invalid_argument",
      `Invalid limit ${value}: must be between 1 and 100`,
    )
  }
  return value
}

function parseOptionalEnum<T extends string>(
  raw: string | null,
  allowed: ReadonlySet<T>,
  field: string,
): T | undefined {
  if (raw === null || raw.length === 0) {
    return undefined
  }
  if (!allowed.has(raw as T)) {
    throw new BffHttpError(400, "invalid_argument", `Invalid ${field} "${raw}"`)
  }
  return raw as T
}

function parseExpectedBaseline(value: unknown): ExpectedTriageBaseline {
  if (!isPlainObject(value)) {
    throw new BffHttpError(
      400,
      "invalid_argument",
      'Field "expected" is required unless force is true',
    )
  }
  if (!("triaged_at" in value) || !("triaged_by" in value)) {
    throw new BffHttpError(
      400,
      "invalid_argument",
      'Field "expected" must include "triaged_at" and "triaged_by" (use null when untriaged)',
    )
  }
  const triagedAt = value.triaged_at
  if (triagedAt !== null && typeof triagedAt !== "string") {
    throw new BffHttpError(
      400,
      "invalid_argument",
      'Field "expected.triaged_at" must be a string or null',
    )
  }
  const triagedBy = value.triaged_by
  if (
    triagedBy !== null &&
    (typeof triagedBy !== "string" ||
      !TRIAGE_ACTORS.has(triagedBy as TriageActor))
  ) {
    throw new BffHttpError(
      400,
      "invalid_argument",
      'Field "expected.triaged_by" must be "human", "agent", or null',
    )
  }
  return {
    triaged_at: triagedAt,
    triaged_by: triagedBy as TriageActor | null,
  }
}

async function serveStaticFile(
  publicDir: string,
  pathname: string,
  method: string,
  res: ServerResponse,
): Promise<void> {
  let decodedPath: string
  try {
    decodedPath = decodeURIComponent(pathname)
  } catch {
    throw new BffHttpError(400, "invalid_argument", "Invalid URL path")
  }

  const normalizedRoot = path.resolve(publicDir)
  const relative =
    decodedPath === "/" ? "index.html" : decodedPath.replace(/^\/+/, "")
  const candidate = path.resolve(normalizedRoot, relative)

  if (
    candidate !== normalizedRoot &&
    !candidate.startsWith(`${normalizedRoot}${path.sep}`)
  ) {
    throw new BffHttpError(404, "not_found", "Not found")
  }

  let filePath = candidate
  let exists = false
  try {
    const info = await stat(filePath)
    if (info.isFile()) {
      exists = true
    } else if (info.isDirectory()) {
      const indexInDir = path.join(filePath, "index.html")
      const indexInfo = await stat(indexInDir)
      if (indexInfo.isFile()) {
        filePath = indexInDir
        exists = true
      }
    }
  } catch {
    exists = false
  }

  // SPA fallback for extensionless non-API routes (e.g. /deliveries)
  if (!exists && !path.extname(relative)) {
    const fallback = path.join(normalizedRoot, "index.html")
    try {
      const fallbackInfo = await stat(fallback)
      if (fallbackInfo.isFile()) {
        filePath = fallback
        exists = true
      }
    } catch {
      exists = false
    }
  }

  if (!exists) {
    throw new BffHttpError(404, "not_found", "Static asset not found")
  }

  const ext = path.extname(filePath).toLowerCase()
  const contentType = CONTENT_TYPES[ext] ?? "application/octet-stream"
  const isHtml = ext === ".html"
  const data = await readFile(filePath)

  res.statusCode = 200
  res.setHeader("content-type", contentType)
  res.setHeader(
    "cache-control",
    isHtml ? "no-cache" : "public, max-age=31536000, immutable",
  )
  applySecurityHeaders(res, isHtml)
  res.end(method === "HEAD" ? undefined : data)
}

export async function startWebInboxServer(
  options: WebInboxServerOptions = {},
): Promise<RunningWebInboxServer> {
  const config: NormalizedWebInboxConfig = validateWebInboxConfig(options)
  const logger = options.logger ?? defaultStderrLogger
  const publicDir = options.publicDir ?? DEFAULT_PUBLIC_DIR

  const sse = new SseHub(
    options.sseHeartbeatMs !== undefined
      ? { heartbeatMs: options.sseHeartbeatMs }
      : {},
  )

  const hub = new McpHub({
    postperchUrl: config.postperchUrl,
    onEvent: (event) => {
      sse.broadcast(event)
    },
    logger,
    ...(options.requestTimeoutMs !== undefined
      ? { requestTimeoutMs: options.requestTimeoutMs }
      : {}),
    ...(options.debounceMs !== undefined
      ? { debounceMs: options.debounceMs }
      : {}),
    ...(options.maxDebounceDelayMs !== undefined
      ? { maxDebounceDelayMs: options.maxDebounceDelayMs }
      : {}),
    ...(options.reconnectBaseDelayMs !== undefined
      ? { reconnectBaseDelayMs: options.reconnectBaseDelayMs }
      : {}),
    ...(options.reconnectMaxDelayMs !== undefined
      ? { reconnectMaxDelayMs: options.reconnectMaxDelayMs }
      : {}),
    ...(options.catchUpRetryBaseMs !== undefined
      ? { catchUpRetryBaseMs: options.catchUpRetryBaseMs }
      : {}),
    ...(options.onBeforeSubscribe !== undefined
      ? { onBeforeSubscribe: options.onBeforeSubscribe }
      : {}),
    ...(options.onBeforeEventListPage !== undefined
      ? { onBeforeEventListPage: options.onBeforeEventListPage }
      : {}),
  })

  let actualPort = config.port

  const handleRequest = async (
    req: IncomingMessage,
    res: ServerResponse,
  ): Promise<void> => {
    const validatedHost = validateHostHeader(req.headers.host, actualPort)
    const method = (req.method ?? "GET").toUpperCase()
    const rawUrl = req.url ?? "/"

    let url: URL
    try {
      url = new URL(rawUrl, `http://${validatedHost}`)
    } catch {
      throw new BffHttpError(400, "invalid_argument", "Malformed request URL")
    }

    const pathname = url.pathname

    if (pathname.startsWith("/api/") || pathname === "/api") {
      if (method === "POST") {
        validateWriteOrigin(req.headers.origin, validatedHost)
        validateJsonContentType(req.headers["content-type"])
      } else if (method !== "GET") {
        throw new BffHttpError(
          405,
          "method_not_allowed",
          `Method ${method} is not allowed on ${pathname}`,
        )
      }

      if (pathname === "/api/health") {
        if (method !== "GET") {
          throw new BffHttpError(
            405,
            "method_not_allowed",
            "Method not allowed",
          )
        }
        const body: HealthResponse = {
          ok: true,
          gateway_connected: hub.isConnected,
          latest_seq: hub.currentLatestSeq,
          postperch_url: config.sanitizedPostperchUrl,
        }
        sendJson(res, 200, body)
        return
      }

      if (pathname === "/api/events") {
        if (method !== "GET") {
          throw new BffHttpError(
            405,
            "method_not_allowed",
            "Method not allowed",
          )
        }
        sse.attach(req, res, hub.isConnected)
        return
      }

      if (pathname === "/api/targets") {
        if (method !== "GET") {
          throw new BffHttpError(
            405,
            "method_not_allowed",
            "Method not allowed",
          )
        }
        const targets = await hub.listTargets()
        const body: TargetsResponse = { targets }
        sendJson(res, 200, body)
        return
      }

      if (pathname === "/api/messages") {
        if (method !== "GET") {
          throw new BffHttpError(
            405,
            "method_not_allowed",
            "Method not allowed",
          )
        }
        const params = url.searchParams
        const args: Record<string, unknown> = {}
        const sourceId = params.get("source_id")
        if (sourceId !== null && sourceId.length > 0) {
          args.source_id = sourceId
        }
        const kind = params.get("kind")
        if (kind !== null && kind.length > 0) {
          args.kind = kind
        }
        const readStatus = parseOptionalEnum(
          params.get("read_status"),
          READ_STATUSES,
          "read_status",
        )
        if (readStatus !== undefined) {
          args.read_status = readStatus
        }
        const triageStatus = parseOptionalEnum(
          params.get("triage_status"),
          TRIAGE_STATUSES,
          "triage_status",
        )
        if (triageStatus !== undefined) {
          args.triage_status = triageStatus
        }
        const triagedBy = parseOptionalEnum(
          params.get("triaged_by"),
          TRIAGE_ACTORS,
          "triaged_by",
        )
        if (triagedBy !== undefined) {
          args.triaged_by = triagedBy
        }
        const label = params.get("label")
        if (label !== null && label.length > 0) {
          args.label = label
        }
        const receivedAfter = params.get("received_after")
        if (receivedAfter !== null && receivedAfter.length > 0) {
          args.received_after = receivedAfter
        }
        const receivedBefore = params.get("received_before")
        if (receivedBefore !== null && receivedBefore.length > 0) {
          args.received_before = receivedBefore
        }
        const limit = parseOptionalLimit(params.get("limit"))
        if (limit !== undefined) {
          args.limit = limit
        }
        const cursor = params.get("cursor")
        if (cursor !== null && cursor.length > 0) {
          args.cursor = cursor
        }

        const data = await hub.callTool<MessageListResponse>(
          "message_list",
          args,
        )
        sendJson(res, 200, data)
        return
      }

      const msgReadMatch = /^\/api\/messages\/([^/]+)\/read$/.exec(pathname)
      if (msgReadMatch?.[1] !== undefined) {
        if (method !== "POST") {
          throw new BffHttpError(
            405,
            "method_not_allowed",
            "Method not allowed",
          )
        }
        const messageId = decodePathParamOnce(msgReadMatch[1], "id")
        const rawBody = await readJsonBody(req)
        if (!isPlainObject(rawBody) || typeof rawBody.read !== "boolean") {
          throw new BffHttpError(
            400,
            "invalid_argument",
            'Field "read" must be a boolean',
          )
        }
        const data = await hub.callTool<MessageReadResponse>(
          "message_set_read",
          {
            message_id: messageId,
            read: rawBody.read,
          },
        )
        sendJson(res, 200, data)
        return
      }

      const msgTriageMatch = /^\/api\/messages\/([^/]+)\/triage$/.exec(pathname)
      if (msgTriageMatch?.[1] !== undefined) {
        if (method !== "POST") {
          throw new BffHttpError(
            405,
            "method_not_allowed",
            "Method not allowed",
          )
        }
        const messageId = decodePathParamOnce(msgTriageMatch[1], "id")
        const rawBody = await readJsonBody(req)
        if (!isPlainObject(rawBody)) {
          throw new BffHttpError(
            400,
            "invalid_argument",
            "Request body must be a JSON object",
          )
        }

        const triageStatus = rawBody.triage_status
        if (
          typeof triageStatus !== "string" ||
          !TRIAGE_STATUSES.has(triageStatus as TriageStatus)
        ) {
          throw new BffHttpError(
            400,
            "invalid_argument",
            'Field "triage_status" must be one of untriaged, triaged, archived, dismissed',
          )
        }

        if (
          "summary" in rawBody &&
          rawBody.summary !== undefined &&
          rawBody.summary !== null &&
          typeof rawBody.summary !== "string"
        ) {
          throw new BffHttpError(
            400,
            "invalid_argument",
            'Field "summary" must be a string or null',
          )
        }

        let labels: string[] | undefined
        if ("labels" in rawBody && rawBody.labels !== undefined) {
          if (
            !Array.isArray(rawBody.labels) ||
            !rawBody.labels.every((item) => typeof item === "string")
          ) {
            throw new BffHttpError(
              400,
              "invalid_argument",
              'Field "labels" must be an array of strings',
            )
          }
          labels = rawBody.labels
        }

        if (
          "force" in rawBody &&
          rawBody.force !== undefined &&
          typeof rawBody.force !== "boolean"
        ) {
          throw new BffHttpError(
            400,
            "invalid_argument",
            'Field "force" must be a boolean',
          )
        }
        const force = rawBody.force === true

        if (!force) {
          const expected = parseExpectedBaseline(rawBody.expected)
          const current = await hub.callTool<MessageGetResponse>(
            "message_get",
            {
              message_id: messageId,
            },
          )
          const currentTriagedAt = current.message.triaged_at ?? null
          const currentTriagedBy = current.message.triaged_by ?? null
          if (
            currentTriagedAt !== expected.triaged_at ||
            currentTriagedBy !== expected.triaged_by
          ) {
            throw new BffHttpError(
              409,
              "triage_stale",
              "Message triage state changed before saving",
              { current_message: current.message },
            )
          }
        }

        const upstreamArgs: Record<string, unknown> = {
          message_id: messageId,
          triage_status: triageStatus,
          actor: "human",
        }
        if ("summary" in rawBody && rawBody.summary !== undefined) {
          upstreamArgs.summary = rawBody.summary
        }
        if (labels !== undefined) {
          upstreamArgs.labels = labels
        }

        const data = await hub.callTool<MessageTriageResponse>(
          "message_triage",
          upstreamArgs,
        )
        sendJson(res, 200, data)
        return
      }

      const msgGetMatch = /^\/api\/messages\/([^/]+)$/.exec(pathname)
      if (msgGetMatch?.[1] !== undefined) {
        if (method !== "GET") {
          throw new BffHttpError(
            405,
            "method_not_allowed",
            "Method not allowed",
          )
        }
        const messageId = decodePathParamOnce(msgGetMatch[1], "id")
        const data = await hub.callTool<MessageGetResponse>("message_get", {
          message_id: messageId,
        })
        sendJson(res, 200, data)
        return
      }

      if (pathname === "/api/deliveries") {
        if (method === "GET") {
          const params = url.searchParams
          const args: Record<string, unknown> = {}
          const messageId = params.get("message_id")
          if (messageId !== null && messageId.length > 0) {
            args.message_id = messageId
          }
          const targetId = params.get("target_id")
          if (targetId !== null && targetId.length > 0) {
            args.target_id = targetId
          }
          const status = parseOptionalEnum(
            params.get("status"),
            DELIVERY_STATUSES,
            "status",
          )
          if (status !== undefined) {
            args.status = status
          }
          const finalizedBy = parseOptionalEnum(
            params.get("finalized_by"),
            FINALIZED_BY_VALUES,
            "finalized_by",
          )
          if (finalizedBy !== undefined) {
            args.finalized_by = finalizedBy
          }
          const limit = parseOptionalLimit(params.get("limit"))
          if (limit !== undefined) {
            args.limit = limit
          }
          const cursor = params.get("cursor")
          if (cursor !== null && cursor.length > 0) {
            args.cursor = cursor
          }

          const data = await hub.callTool<DeliveryListResponse>(
            "delivery_list",
            args,
          )
          sendJson(res, 200, data)
          return
        }

        if (method === "POST") {
          const rawBody = await readJsonBody(req)
          if (!isPlainObject(rawBody)) {
            throw new BffHttpError(
              400,
              "invalid_argument",
              "Request body must be a JSON object",
            )
          }
          const messageId = requireNonEmptyString(
            rawBody.message_id,
            "message_id",
          )
          const targetId = requireNonEmptyString(rawBody.target_id, "target_id")
          const requestId = requireNonEmptyString(
            rawBody.request_id,
            "request_id",
          )

          const configuredTargets = await hub.listTargets()
          if (!configuredTargets.includes(targetId)) {
            throw new BffHttpError(
              400,
              "target_not_configured",
              `Target "${targetId}" is not currently configured`,
            )
          }

          const data = await hub.callTool<DeliveryCreateResponse>(
            "delivery_create",
            {
              message_id: messageId,
              target_id: targetId,
              request_id: requestId,
            },
          )
          sendJson(res, 200, data)
          return
        }

        throw new BffHttpError(405, "method_not_allowed", "Method not allowed")
      }

      const deliveryGetMatch = /^\/api\/deliveries\/([^/]+)$/.exec(pathname)
      if (deliveryGetMatch?.[1] !== undefined) {
        if (method !== "GET") {
          throw new BffHttpError(
            405,
            "method_not_allowed",
            "Method not allowed",
          )
        }
        const deliveryId = decodePathParamOnce(deliveryGetMatch[1], "id")
        const data = await hub.callTool<DeliveryGetResponse>("delivery_get", {
          delivery_id: deliveryId,
        })
        sendJson(res, 200, data)
        return
      }

      throw new BffHttpError(404, "not_found", `Unknown API route: ${pathname}`)
    }

    if (method !== "GET" && method !== "HEAD") {
      throw new BffHttpError(405, "method_not_allowed", "Method not allowed")
    }
    await serveStaticFile(publicDir, pathname, method, res)
  }

  const server: Server = createServer((req, res) => {
    void handleRequest(req, res).catch((error: unknown) => {
      if (res.headersSent) {
        if (!res.writableEnded) {
          res.end()
        }
        return
      }
      if (error instanceof BffHttpError) {
        sendJson(res, error.status, error.toResponseBody())
        return
      }
      logger({
        level: "error",
        event: "unhandled_http_error",
        error: error instanceof Error ? error.message : String(error),
      })
      sendJson(res, 500, {
        error: {
          code: "internal_error",
          message: "Internal server error",
        },
      })
    })
  })

  await new Promise<void>((resolve, reject) => {
    const onError = (err: Error) => {
      server.off("listening", onListening)
      reject(err)
    }
    const onListening = () => {
      server.off("error", onError)
      resolve()
    }
    server.once("error", onError)
    server.once("listening", onListening)
    server.listen(config.port, config.host)
  })

  const address = server.address() as AddressInfo | null
  if (address === null) {
    throw new Error("Failed to determine listening address")
  }
  actualPort = address.port
  const url = formatListenUrl(config.host, actualPort)

  // Attempt initial MCP connection (never blocks readiness when gateway is offline).
  await hub.start()

  let closed = false
  const close = async (): Promise<void> => {
    if (closed) {
      return
    }
    closed = true
    sse.closeAll()
    await hub.stop()
    await new Promise<void>((resolve) => {
      server.close(() => {
        resolve()
      })
    })
  }

  return {
    url,
    host: config.host,
    port: actualPort,
    hub,
    sse,
    close,
  }
}
