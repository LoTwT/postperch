import { readFileSync } from "node:fs"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import {
  ErrorCode as McpErrorCode,
  McpError,
  ResourceUpdatedNotificationSchema,
} from "@modelcontextprotocol/sdk/types.js"
import type { EventListOutput, SseEvent, SseScope } from "../shared/types.js"
import { BffHttpError, mapCoreErrorToHttp } from "./errors.js"
import { extractConfiguredTargets } from "./targets.js"

export const RESOURCE_URI_EVENTS = "postperch://events"

function readPackageVersion(): string {
  const raw = readFileSync(
    new URL("../../package.json", import.meta.url),
    "utf8",
  )
  const parsed = JSON.parse(raw) as { version?: unknown }
  if (
    typeof parsed.version !== "string" ||
    parsed.version.trim().length === 0
  ) {
    throw new Error("Invalid package.json: missing non-empty version")
  }
  return parsed.version
}

const WEB_INBOX_VERSION = readPackageVersion()

const DEFAULT_REQUEST_TIMEOUT_MS = 15_000
const DEFAULT_DEBOUNCE_MS = 300
const DEFAULT_MAX_DEBOUNCE_DELAY_MS = 1_000
const DEFAULT_RECONNECT_BASE_DELAY_MS = 500
const DEFAULT_RECONNECT_MAX_DELAY_MS = 30_000
const DEFAULT_CATCHUP_RETRY_BASE_MS = 250
const DEFAULT_CATCHUP_RETRY_MAX_MS = 5_000
const BEST_EFFORT_TERMINATE_MS = 1_000

export type HubLogger = (entry: Record<string, unknown>) => void

export function defaultStderrLogger(entry: Record<string, unknown>): void {
  process.stderr.write(`${JSON.stringify(entry)}\n`)
}

export interface McpHubOptions {
  postperchUrl: URL
  onEvent: (event: SseEvent) => void
  logger?: HubLogger
  requestTimeoutMs?: number
  debounceMs?: number
  maxDebounceDelayMs?: number
  reconnectBaseDelayMs?: number
  reconnectMaxDelayMs?: number
  catchUpRetryBaseMs?: number
  /** Test hook invoked after initial watermark read and right before subscribeResource. */
  onBeforeSubscribe?: () => Promise<void>
  /** Test hook invoked before each event_list page fetch (0-based page index within a drain pass). */
  onBeforeEventListPage?: (pageIndex: number) => Promise<void> | void
}

interface ActiveConnection {
  client: Client
  transport: StreamableHTTPClientTransport
  closed: boolean
}

interface ToolErrorPayload {
  error?: {
    code?: unknown
    message?: unknown
  }
}

class RequestTimeoutError extends Error {
  constructor(ms: number) {
    super(`Upstream PostPerch gateway request timed out after ${ms}ms`)
    this.name = "RequestTimeoutError"
  }
}

function isSessionNotFoundError(error: unknown): boolean {
  const text = error instanceof Error ? error.message : String(error)
  return /\b404\b|session not found/i.test(text)
}

async function withTimeout<T>(
  promise: Promise<T>,
  timeoutMs: number,
): Promise<T> {
  if (timeoutMs <= 0) {
    return promise
  }
  let timer: ReturnType<typeof setTimeout> | undefined
  try {
    return await Promise.race([
      promise,
      new Promise<T>((_resolve, reject) => {
        timer = setTimeout(() => {
          reject(new RequestTimeoutError(timeoutMs))
        }, timeoutMs)
      }),
    ])
  } finally {
    if (timer !== undefined) {
      clearTimeout(timer)
    }
  }
}

function parseJsonObject(text: string): Record<string, unknown> {
  const parsed: unknown = JSON.parse(text)
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
    throw new Error("Expected JSON object")
  }
  return parsed as Record<string, unknown>
}

function parseWatermarkLatestSeq(
  result: Awaited<ReturnType<Client["readResource"]>>,
): number {
  const first = result.contents[0]
  if (
    first === undefined ||
    !("text" in first) ||
    typeof first.text !== "string"
  ) {
    throw new Error("Invalid postperch://events resource payload")
  }
  const parsed = parseJsonObject(first.text)
  const latestSeq = parsed.latest_seq
  if (
    typeof latestSeq !== "number" ||
    !Number.isInteger(latestSeq) ||
    latestSeq < 0
  ) {
    throw new Error("Invalid latest_seq in postperch://events watermark")
  }
  return latestSeq
}

export class McpHub {
  private readonly postperchUrl: URL
  private readonly onEvent: (event: SseEvent) => void
  private readonly logger: HubLogger
  private readonly requestTimeoutMs: number
  private readonly debounceMs: number
  private readonly maxDebounceDelayMs: number
  private readonly reconnectBaseDelayMs: number
  private readonly reconnectMaxDelayMs: number
  private readonly catchUpRetryBaseMs: number
  private readonly onBeforeSubscribe: (() => Promise<void>) | undefined
  private readonly onBeforeEventListPage:
    | ((pageIndex: number) => Promise<void> | void)
    | undefined

  private connection: ActiveConnection | undefined
  private connected = false
  private hasEverConnected = false
  private latestSeq = 0
  private stopping = false
  private connecting = false
  private reconnectAttempts = 0
  private reconnectTimer: ReturnType<typeof setTimeout> | undefined

  private catchUpRunning = false
  private catchUpPending = false
  private catchUpFailures = 0
  private catchUpRetryTimer: ReturnType<typeof setTimeout> | undefined
  private activeCatchUpPromise: Promise<void> | undefined

  private readonly pendingScopes = new Set<SseScope>()
  private debounceTimer: ReturnType<typeof setTimeout> | undefined
  private maxDelayTimer: ReturnType<typeof setTimeout> | undefined

  constructor(options: McpHubOptions) {
    this.postperchUrl = options.postperchUrl
    this.onEvent = options.onEvent
    this.logger = options.logger ?? defaultStderrLogger
    this.requestTimeoutMs =
      options.requestTimeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS
    this.debounceMs = options.debounceMs ?? DEFAULT_DEBOUNCE_MS
    this.maxDebounceDelayMs =
      options.maxDebounceDelayMs ?? DEFAULT_MAX_DEBOUNCE_DELAY_MS
    this.reconnectBaseDelayMs =
      options.reconnectBaseDelayMs ?? DEFAULT_RECONNECT_BASE_DELAY_MS
    this.reconnectMaxDelayMs =
      options.reconnectMaxDelayMs ?? DEFAULT_RECONNECT_MAX_DELAY_MS
    this.catchUpRetryBaseMs =
      options.catchUpRetryBaseMs ?? DEFAULT_CATCHUP_RETRY_BASE_MS
    this.onBeforeSubscribe = options.onBeforeSubscribe
    this.onBeforeEventListPage = options.onBeforeEventListPage
  }

  get isConnected(): boolean {
    return (
      this.connected && this.connection !== undefined && !this.connection.closed
    )
  }

  get currentLatestSeq(): number {
    return this.latestSeq
  }

  async start(): Promise<void> {
    this.stopping = false
    await this.connectAndSubscribe()
  }

  async stop(): Promise<void> {
    if (this.stopping) {
      return
    }
    this.stopping = true
    this.clearReconnectTimer()
    this.clearCatchUpRetryTimer()
    this.clearDebounceTimers()
    const conn = this.connection
    this.connected = false
    await this.teardownConnection(conn, true)
    if (this.activeCatchUpPromise !== undefined) {
      await Promise.allSettled([this.activeCatchUpPromise])
    }
  }

  async listTargets(): Promise<string[]> {
    const conn = this.requireActiveConnection()
    try {
      const result = await withTimeout(
        conn.client.listResources(),
        this.requestTimeoutMs,
      )
      return extractConfiguredTargets(result.resources)
    } catch (error) {
      throw this.handleRpcException(conn, error)
    }
  }

  async callTool<T>(name: string, args: Record<string, unknown>): Promise<T> {
    const conn = this.requireActiveConnection()
    let result: Awaited<ReturnType<Client["callTool"]>>
    try {
      result = await withTimeout(
        conn.client.callTool({ name, arguments: args }),
        this.requestTimeoutMs,
      )
    } catch (error) {
      throw this.handleRpcException(conn, error)
    }

    const parsed = this.parseToolResult(result)
    if (result.isError) {
      const payload = parsed as ToolErrorPayload
      const code =
        typeof payload.error?.code === "string"
          ? payload.error.code
          : "unknown_error"
      const message =
        typeof payload.error?.message === "string"
          ? payload.error.message
          : "Upstream MCP tool returned an error"
      throw mapCoreErrorToHttp(code, message)
    }
    return parsed as T
  }

  private requireActiveConnection(): ActiveConnection {
    if (!this.isConnected || this.connection === undefined) {
      throw new BffHttpError(
        503,
        "gateway_unavailable",
        "PostPerch gateway is currently disconnected",
      )
    }
    return this.connection
  }

  private parseToolResult(
    result: Awaited<ReturnType<Client["callTool"]>>,
  ): unknown {
    if (result.structuredContent !== undefined) {
      return result.structuredContent
    }
    const contentList = Array.isArray(result.content) ? result.content : []
    const first = contentList[0] as { type?: string; text?: string } | undefined
    if (first?.type === "text" && typeof first.text === "string") {
      try {
        return JSON.parse(first.text) as unknown
      } catch {
        throw new BffHttpError(
          502,
          "bad_gateway",
          "Upstream MCP tool returned invalid JSON",
        )
      }
    }
    throw new BffHttpError(
      502,
      "bad_gateway",
      "Upstream MCP tool returned an empty or unreadable response",
    )
  }

  private handleRpcException(
    conn: ActiveConnection,
    error: unknown,
  ): BffHttpError {
    if (error instanceof BffHttpError) {
      return error
    }
    if (error instanceof RequestTimeoutError) {
      return new BffHttpError(504, "gateway_timeout", error.message)
    }
    if (
      error instanceof McpError &&
      error.code === McpErrorCode.InvalidParams
    ) {
      return new BffHttpError(400, "invalid_argument", error.message)
    }

    const sessionLost = isSessionNotFoundError(error)
    void this.handleConnectionLost(conn, "rpc_error", !sessionLost)
    return new BffHttpError(
      503,
      "gateway_unavailable",
      error instanceof Error
        ? `PostPerch gateway unavailable: ${error.message}`
        : "PostPerch gateway unavailable",
    )
  }

  private async connectAndSubscribe(): Promise<void> {
    if (
      this.stopping ||
      this.connecting ||
      (this.connection !== undefined && !this.connection.closed)
    ) {
      return
    }
    this.connecting = true
    let candidate: ActiveConnection | undefined
    const isReconnect = this.hasEverConnected

    try {
      const client = new Client({
        name: "postperch-web-inbox",
        version: WEB_INBOX_VERSION,
      })
      const transport = new StreamableHTTPClientTransport(this.postperchUrl)
      candidate = { client, transport, closed: false }
      const conn = candidate

      client.setNotificationHandler(
        ResourceUpdatedNotificationSchema,
        (notification) => {
          if (conn.closed || this.stopping) {
            return
          }
          if (notification.params.uri === RESOURCE_URI_EVENTS) {
            this.triggerCatchUp()
          }
        },
      )

      transport.onclose = () => {
        if (conn.closed || this.stopping) {
          return
        }
        void this.handleConnectionLost(conn, "transport_closed", false)
      }

      transport.onerror = (error) => {
        if (conn.closed || this.stopping) {
          return
        }
        this.logger({
          level: "warn",
          event: "gateway_transport_error",
          error: error instanceof Error ? error.message : String(error),
        })
        void this.handleConnectionLost(
          conn,
          "transport_error",
          !isSessionNotFoundError(error),
        )
      }

      await withTimeout(client.connect(transport), this.requestTimeoutMs)
      const watermarkRes = await withTimeout(
        client.readResource({ uri: RESOURCE_URI_EVENTS }),
        this.requestTimeoutMs,
      )
      const watermarkSeq = parseWatermarkLatestSeq(watermarkRes)

      if (this.onBeforeSubscribe !== undefined) {
        await this.onBeforeSubscribe()
      }

      await withTimeout(
        client.subscribeResource({ uri: RESOURCE_URI_EVENTS }),
        this.requestTimeoutMs,
      )

      if (this.stopping || conn.closed) {
        await this.teardownConnection(conn, true)
        return
      }

      this.connection = conn
      this.latestSeq = watermarkSeq
      this.connected = true
      this.hasEverConnected = true
      this.reconnectAttempts = 0

      this.logger({
        level: "info",
        event: isReconnect ? "gateway_reconnected" : "gateway_connected",
        latest_seq: this.latestSeq,
      })

      this.onEvent({ type: "status", connected: true })
      // Broadcast full invalidation on every ready connection (including initial
      // recovery after offline startup) so pages displaying pre-connection errors reload cleanly.
      this.onEvent({
        type: "invalidate",
        scopes: ["inbox", "deliveries"],
        seq: this.latestSeq,
      })

      // Immediately catch up any events committed between readResource and subscribeResource.
      this.triggerCatchUp()
    } catch (error) {
      if (candidate !== undefined) {
        await this.teardownConnection(candidate, false)
      }
      if (!this.stopping) {
        this.logger({
          level: "warn",
          event: "gateway_connect_failed",
          error: error instanceof Error ? error.message : String(error),
        })
        this.scheduleReconnect()
      }
    } finally {
      this.connecting = false
    }
  }

  private async handleConnectionLost(
    conn: ActiveConnection,
    reason: string,
    terminateSession: boolean,
  ): Promise<void> {
    if (conn.closed) {
      return
    }
    const wasConnected = this.connected && this.connection === conn
    this.clearCatchUpRetryTimer()
    this.clearDebounceTimers()
    await this.teardownConnection(conn, terminateSession)

    if (wasConnected) {
      this.connected = false
      this.logger({
        level: "warn",
        event: "gateway_disconnected",
        reason,
      })
      this.onEvent({ type: "status", connected: false })
    }

    if (!this.stopping) {
      this.scheduleReconnect()
    }
  }

  private async teardownConnection(
    conn: ActiveConnection | undefined,
    terminateSession: boolean,
  ): Promise<void> {
    if (conn === undefined || conn.closed) {
      return
    }
    conn.closed = true
    if (this.connection === conn) {
      this.connection = undefined
    }
    if (terminateSession) {
      await Promise.race([
        conn.transport.terminateSession().catch(() => {}),
        new Promise<void>((resolve) => {
          setTimeout(resolve, BEST_EFFORT_TERMINATE_MS)
        }),
      ])
    }
    await Promise.allSettled([conn.client.close(), conn.transport.close()])
  }

  private scheduleReconnect(): void {
    if (this.stopping || this.reconnectTimer !== undefined) {
      return
    }
    const exponent = Math.min(this.reconnectAttempts, 10)
    const rawDelay = Math.min(
      this.reconnectMaxDelayMs,
      this.reconnectBaseDelayMs * 2 ** exponent,
    )
    const jitter = Math.floor(Math.random() * Math.max(50, rawDelay * 0.25))
    const delayMs = Math.min(this.reconnectMaxDelayMs, rawDelay + jitter)
    this.reconnectAttempts += 1

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = undefined
      void this.connectAndSubscribe()
    }, delayMs)
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== undefined) {
      clearTimeout(this.reconnectTimer)
      this.reconnectTimer = undefined
    }
  }

  private clearCatchUpRetryTimer(): void {
    if (this.catchUpRetryTimer !== undefined) {
      clearTimeout(this.catchUpRetryTimer)
      this.catchUpRetryTimer = undefined
    }
    this.catchUpFailures = 0
  }

  private scheduleCatchUpRetry(): void {
    if (
      this.stopping ||
      !this.isConnected ||
      this.catchUpRetryTimer !== undefined
    ) {
      return
    }
    const exponent = Math.min(this.catchUpFailures, 6)
    const delayMs = Math.min(
      DEFAULT_CATCHUP_RETRY_MAX_MS,
      this.catchUpRetryBaseMs * 2 ** exponent,
    )
    this.catchUpFailures += 1
    this.catchUpRetryTimer = setTimeout(() => {
      this.catchUpRetryTimer = undefined
      this.triggerCatchUp()
    }, delayMs)
  }

  private triggerCatchUp(): void {
    if (this.stopping || !this.isConnected) {
      return
    }
    this.catchUpPending = true
    if (this.catchUpRunning) {
      return
    }
    this.catchUpRunning = true
    this.activeCatchUpPromise = this.runCatchUpLoop().finally(() => {
      this.catchUpRunning = false
      this.activeCatchUpPromise = undefined
    })
  }

  private async runCatchUpLoop(): Promise<void> {
    while (this.catchUpPending && !this.stopping && this.isConnected) {
      this.catchUpPending = false
      const conn = this.connection
      if (conn === undefined || conn.closed) {
        return
      }
      try {
        await this.drainEventsFrom(conn)
        this.catchUpFailures = 0
      } catch (error) {
        if (error instanceof BffHttpError && error.status === 503) {
          return
        }
        this.logger({
          level: "warn",
          event: "event_catchup_failed",
          error: error instanceof Error ? error.message : String(error),
        })
        this.scheduleCatchUpRetry()
        return
      }
    }
  }

  private async drainEventsFrom(conn: ActiveConnection): Promise<void> {
    let pageIndex = 0

    while (!this.stopping && !conn.closed) {
      if (this.onBeforeEventListPage !== undefined) {
        await this.onBeforeEventListPage(pageIndex)
      }
      const page = await this.callToolOn<EventListOutput>(conn, "event_list", {
        after_seq: this.latestSeq,
        limit: 100,
      })
      pageIndex += 1

      const pageScopes = new Set<SseScope>()

      // Core DB replaced/rebuilt: latest_seq dropped below our local cursor.
      if (page.latest_seq < this.latestSeq) {
        this.latestSeq = page.latest_seq
        pageScopes.add("inbox")
        pageScopes.add("deliveries")
        this.queueInvalidate(pageScopes)
        break
      }

      for (const event of page.events) {
        if (event.type.startsWith("message.")) {
          pageScopes.add("inbox")
        } else if (event.type.startsWith("delivery.")) {
          pageScopes.add("deliveries")
          pageScopes.add("inbox")
        }
      }

      if (page.next_after_seq > this.latestSeq) {
        this.latestSeq = page.next_after_seq
      }

      // Queue scopes immediately after each successful page so a later page error
      // never loses invalidation signals for already-consumed events.
      if (pageScopes.size > 0 && !this.stopping && !conn.closed) {
        this.queueInvalidate(pageScopes)
      }

      if (!page.has_more) {
        break
      }
    }
  }

  private async callToolOn<T>(
    conn: ActiveConnection,
    name: string,
    args: Record<string, unknown>,
  ): Promise<T> {
    let result: Awaited<ReturnType<Client["callTool"]>>
    try {
      result = await withTimeout(
        conn.client.callTool({ name, arguments: args }),
        this.requestTimeoutMs,
      )
    } catch (error) {
      throw this.handleRpcException(conn, error)
    }
    const parsed = this.parseToolResult(result)
    if (result.isError) {
      const payload = parsed as ToolErrorPayload
      const code =
        typeof payload.error?.code === "string"
          ? payload.error.code
          : "unknown_error"
      const message =
        typeof payload.error?.message === "string"
          ? payload.error.message
          : "Upstream MCP tool returned an error"
      throw mapCoreErrorToHttp(code, message)
    }
    return parsed as T
  }

  private queueInvalidate(scopes: ReadonlySet<SseScope>): void {
    for (const scope of scopes) {
      this.pendingScopes.add(scope)
    }
    if (this.debounceTimer !== undefined) {
      clearTimeout(this.debounceTimer)
    }
    this.debounceTimer = setTimeout(() => {
      this.flushInvalidate()
    }, this.debounceMs)

    if (this.maxDelayTimer === undefined) {
      this.maxDelayTimer = setTimeout(() => {
        this.flushInvalidate()
      }, this.maxDebounceDelayMs)
    }
  }

  private flushInvalidate(): void {
    if (this.debounceTimer !== undefined) {
      clearTimeout(this.debounceTimer)
      this.debounceTimer = undefined
    }
    if (this.maxDelayTimer !== undefined) {
      clearTimeout(this.maxDelayTimer)
      this.maxDelayTimer = undefined
    }
    if (this.pendingScopes.size === 0 || this.stopping) {
      return
    }
    const scopes: SseScope[] = []
    if (this.pendingScopes.has("inbox")) {
      scopes.push("inbox")
    }
    if (this.pendingScopes.has("deliveries")) {
      scopes.push("deliveries")
    }
    this.pendingScopes.clear()
    this.onEvent({
      type: "invalidate",
      scopes,
      seq: this.latestSeq,
    })
  }

  private clearDebounceTimers(): void {
    if (this.debounceTimer !== undefined) {
      clearTimeout(this.debounceTimer)
      this.debounceTimer = undefined
    }
    if (this.maxDelayTimer !== undefined) {
      clearTimeout(this.maxDelayTimer)
      this.maxDelayTimer = undefined
    }
    this.pendingScopes.clear()
  }
}
