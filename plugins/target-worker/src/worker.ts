import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import { ResourceUpdatedNotificationSchema } from "@modelcontextprotocol/sdk/types.js"
import {
  type ClaimedDelivery,
  defaultStderrLogger,
  type DeliverHandler,
  type DeliverOutcome,
  type DeliveryClaimResult,
  type PostPerchMessage,
  type TargetWorkerOptions,
  type WorkerLogger,
} from "./types.js"

const DEFAULT_FALLBACK_POLL_INTERVAL_MS = 60_000
const DEFAULT_RECONNECT_BASE_DELAY_MS = 500
const DEFAULT_RECONNECT_MAX_DELAY_MS = 30_000

interface NormalizedWorkerConfig {
  postperchUrl: URL
  targetId: string
  targetPendingUri: string
  leaseTtlMs: number
  sendTimeoutMs: number
  deliver: DeliverHandler
  clientName: string
  clientVersion: string
  fallbackPollIntervalMs: number
  reconnectBaseDelayMs: number
  reconnectMaxDelayMs: number
  shutdownGraceMs: number
  logger: WorkerLogger
}

interface ToolErrorPayload {
  error?: {
    code?: string
    message?: string
  }
}

type ToolCallResult<T> =
  | { ok: true; data: T }
  | { ok: false; code: string; message: string }

interface ActiveConnection {
  client: Client
  transport: StreamableHTTPClientTransport
  closed: boolean
}

export function buildTargetPendingUri(targetId: string): string {
  return `postperch://targets/${encodeURIComponent(targetId)}/pending`
}

export function validateTargetWorkerOptions(
  options: TargetWorkerOptions,
): NormalizedWorkerConfig {
  let postperchUrl: URL
  try {
    postperchUrl = new URL(options.postperchUrl)
  } catch {
    throw new Error(`Invalid postperchUrl "${options.postperchUrl}"`)
  }
  if (postperchUrl.protocol !== "http:" && postperchUrl.protocol !== "https:") {
    throw new Error(
      `Invalid postperchUrl "${options.postperchUrl}": expected http or https`,
    )
  }

  const targetId = options.targetId
  if (typeof targetId !== "string" || targetId.trim().length === 0) {
    throw new Error("Invalid targetId: must be a non-empty string")
  }

  if (
    typeof options.leaseTtlMs !== "number" ||
    !Number.isFinite(options.leaseTtlMs) ||
    options.leaseTtlMs <= 0
  ) {
    throw new Error("Invalid leaseTtlMs: must be a positive number")
  }

  if (
    typeof options.sendTimeoutMs !== "number" ||
    !Number.isFinite(options.sendTimeoutMs) ||
    options.sendTimeoutMs <= 0
  ) {
    throw new Error("Invalid sendTimeoutMs: must be a positive number")
  }

  // v0.2 has no lease renewal/release tool; require strict headroom below half the lease TTL.
  if (options.sendTimeoutMs >= options.leaseTtlMs * 0.5) {
    throw new Error(
      `Invalid sendTimeoutMs (${options.sendTimeoutMs}ms): must be strictly less than leaseTtlMs * 0.5 (${options.leaseTtlMs * 0.5}ms)`,
    )
  }

  const fallbackPollIntervalMs =
    options.fallbackPollIntervalMs ?? DEFAULT_FALLBACK_POLL_INTERVAL_MS
  if (!Number.isFinite(fallbackPollIntervalMs) || fallbackPollIntervalMs < 0) {
    throw new Error(
      "Invalid fallbackPollIntervalMs: must be a non-negative number",
    )
  }

  const reconnectBaseDelayMs =
    options.reconnectBaseDelayMs ?? DEFAULT_RECONNECT_BASE_DELAY_MS
  const reconnectMaxDelayMs =
    options.reconnectMaxDelayMs ?? DEFAULT_RECONNECT_MAX_DELAY_MS
  if (
    !Number.isFinite(reconnectBaseDelayMs) ||
    reconnectBaseDelayMs <= 0 ||
    !Number.isFinite(reconnectMaxDelayMs) ||
    reconnectMaxDelayMs < reconnectBaseDelayMs
  ) {
    throw new Error("Invalid reconnect backoff delays")
  }

  const shutdownGraceMs =
    options.shutdownGraceMs ??
    Math.min(options.leaseTtlMs, options.sendTimeoutMs + 5_000)
  if (!Number.isFinite(shutdownGraceMs) || shutdownGraceMs < 0) {
    throw new Error("Invalid shutdownGraceMs: must be a non-negative number")
  }

  return {
    postperchUrl,
    targetId,
    targetPendingUri: buildTargetPendingUri(targetId),
    leaseTtlMs: Math.round(options.leaseTtlMs),
    sendTimeoutMs: Math.round(options.sendTimeoutMs),
    deliver: options.deliver,
    clientName: options.clientName ?? "postperch-target-worker",
    clientVersion: options.clientVersion ?? "0.3.0",
    fallbackPollIntervalMs: Math.round(fallbackPollIntervalMs),
    reconnectBaseDelayMs: Math.round(reconnectBaseDelayMs),
    reconnectMaxDelayMs: Math.round(reconnectMaxDelayMs),
    shutdownGraceMs: Math.round(shutdownGraceMs),
    logger: options.logger ?? defaultStderrLogger,
  }
}

async function callMcpTool<T>(
  client: Client,
  name: string,
  args: Record<string, unknown>,
): Promise<ToolCallResult<T>> {
  const result = await client.callTool({ name, arguments: args })
  const contentList = Array.isArray(result.content) ? result.content : []
  const first = contentList[0] as { type?: string; text?: string } | undefined
  const parsed: unknown =
    result.structuredContent ??
    (first?.type === "text" && typeof first.text === "string"
      ? JSON.parse(first.text)
      : undefined)

  if (result.isError) {
    const payload = (parsed ?? {}) as ToolErrorPayload
    return {
      ok: false,
      code: payload.error?.code ?? "unknown_error",
      message: payload.error?.message ?? "MCP tool call returned an error",
    }
  }
  return { ok: true, data: parsed as T }
}

export class TargetWorker {
  private readonly cfg: NormalizedWorkerConfig
  private connection: ActiveConnection | undefined
  private started = false
  private stopping = false
  private draining = false
  private drainRequested = false
  private activeDrainPromise: Promise<void> | undefined
  private reconnectTimer: ReturnType<typeof setTimeout> | undefined
  private fallbackTimer: ReturnType<typeof setInterval> | undefined
  private reconnectAttempts = 0
  private connecting = false

  constructor(options: TargetWorkerOptions) {
    this.cfg = validateTargetWorkerOptions(options)
  }

  get targetId(): string {
    return this.cfg.targetId
  }

  get targetPendingUri(): string {
    return this.cfg.targetPendingUri
  }

  async start(): Promise<void> {
    if (this.started) {
      return
    }
    this.started = true
    this.stopping = false

    if (this.cfg.fallbackPollIntervalMs > 0) {
      this.fallbackTimer = setInterval(() => {
        if (this.stopping) {
          return
        }
        if (this.connection !== undefined && !this.connection.closed) {
          this.triggerDrain()
        } else if (!this.connecting && this.reconnectTimer === undefined) {
          this.scheduleReconnect("fallback_disconnected")
        }
      }, this.cfg.fallbackPollIntervalMs)
      this.fallbackTimer.unref()
    }

    await this.connectAndSubscribe()
  }

  async stop(): Promise<void> {
    if (this.stopping) {
      return
    }
    this.stopping = true
    this.clearTimers()

    if (this.activeDrainPromise !== undefined) {
      let graceTimer: ReturnType<typeof setTimeout> | undefined
      try {
        await Promise.race([
          this.activeDrainPromise,
          new Promise<void>((resolve) => {
            graceTimer = setTimeout(() => {
              this.cfg.logger({
                level: "warn",
                event: "shutdown_grace_elapsed",
                target_id: this.cfg.targetId,
                grace_ms: this.cfg.shutdownGraceMs,
              })
              resolve()
            }, this.cfg.shutdownGraceMs)
          }),
        ])
      } finally {
        if (graceTimer !== undefined) {
          clearTimeout(graceTimer)
        }
      }
    }

    await this.teardownConnection(this.connection, true)
    this.connection = undefined
    this.cfg.logger({
      level: "info",
      event: "worker_stopped",
      target_id: this.cfg.targetId,
    })
  }

  private clearTimers(): void {
    if (this.reconnectTimer !== undefined) {
      clearTimeout(this.reconnectTimer)
      this.reconnectTimer = undefined
    }
    if (this.fallbackTimer !== undefined) {
      clearInterval(this.fallbackTimer)
      this.fallbackTimer = undefined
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
      try {
        await conn.transport.terminateSession()
      } catch {
        // Best-effort session cleanup during shutdown.
      }
    }
    await Promise.allSettled([conn.client.close(), conn.transport.close()])
  }

  private async connectAndSubscribe(): Promise<void> {
    if (this.stopping || this.connecting) {
      return
    }
    this.connecting = true
    let candidate: ActiveConnection | undefined
    try {
      const client = new Client({
        name: this.cfg.clientName,
        version: this.cfg.clientVersion,
      })
      const transport = new StreamableHTTPClientTransport(this.cfg.postperchUrl)
      candidate = { client, transport, closed: false }
      const conn = candidate

      client.setNotificationHandler(
        ResourceUpdatedNotificationSchema,
        (notification) => {
          if (conn.closed || this.stopping) {
            return
          }
          if (notification.params.uri === this.cfg.targetPendingUri) {
            this.triggerDrain()
          }
        },
      )

      transport.onclose = () => {
        if (conn.closed || this.stopping) {
          return
        }
        void this.handleConnectionLost(conn, "transport_closed")
      }

      transport.onerror = (error) => {
        if (conn.closed || this.stopping) {
          return
        }
        this.cfg.logger({
          level: "warn",
          event: "transport_error",
          target_id: this.cfg.targetId,
          error: error instanceof Error ? error.message : String(error),
        })
        void this.handleConnectionLost(conn, "transport_error")
      }

      await client.connect(transport)
      await client.subscribeResource({ uri: this.cfg.targetPendingUri })

      if (this.stopping) {
        await this.teardownConnection(conn, true)
        return
      }

      this.connection = conn
      this.reconnectAttempts = 0
      this.cfg.logger({
        level: "info",
        event: "worker_connected",
        target_id: this.cfg.targetId,
        uri: this.cfg.targetPendingUri,
        session_id: transport.sessionId,
      })

      this.triggerDrain()
    } catch (error) {
      await this.teardownConnection(candidate, false)
      this.cfg.logger({
        level: "warn",
        event: "connect_failed",
        target_id: this.cfg.targetId,
        error: error instanceof Error ? error.message : String(error),
      })
      this.scheduleReconnect("connect_failed")
    } finally {
      this.connecting = false
    }
  }

  private async handleConnectionLost(
    conn: ActiveConnection,
    reason: string,
  ): Promise<void> {
    if (conn.closed || this.stopping) {
      return
    }
    this.cfg.logger({
      level: "warn",
      event: "connection_lost",
      target_id: this.cfg.targetId,
      reason,
    })
    await this.teardownConnection(conn, false)
    this.scheduleReconnect(reason)
  }

  private scheduleReconnect(reason: string): void {
    if (this.stopping || this.reconnectTimer !== undefined) {
      return
    }
    this.reconnectAttempts += 1
    const exponential = Math.min(
      this.cfg.reconnectBaseDelayMs * 2 ** (this.reconnectAttempts - 1),
      this.cfg.reconnectMaxDelayMs,
    )
    // Jitter in [0.75, 1.25] avoids synchronized thundering-herd reconnects.
    const delayMs = Math.max(
      1,
      Math.round(exponential * (0.75 + Math.random() * 0.5)),
    )
    this.cfg.logger({
      level: "info",
      event: "reconnect_scheduled",
      target_id: this.cfg.targetId,
      reason,
      attempt: this.reconnectAttempts,
      delay_ms: delayMs,
    })
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = undefined
      if (!this.stopping) {
        void this.connectAndSubscribe()
      }
    }, delayMs)
    this.reconnectTimer.unref()
  }

  private triggerDrain(): void {
    if (this.stopping) {
      return
    }
    if (this.draining) {
      this.drainRequested = true
      return
    }
    this.draining = true
    const promise = this.runDrainLoop().finally(() => {
      this.draining = false
      if (this.activeDrainPromise === promise) {
        this.activeDrainPromise = undefined
      }
      if (
        this.drainRequested &&
        !this.stopping &&
        this.connection !== undefined &&
        !this.connection.closed
      ) {
        this.drainRequested = false
        this.triggerDrain()
      }
    })
    this.activeDrainPromise = promise
  }

  private async runDrainLoop(): Promise<void> {
    while (!this.stopping) {
      this.drainRequested = false
      const conn = this.connection
      if (conn === undefined || conn.closed) {
        return
      }

      let claimRes: ToolCallResult<DeliveryClaimResult>
      try {
        claimRes = await callMcpTool<DeliveryClaimResult>(
          conn.client,
          "delivery_claim",
          { target_id: this.cfg.targetId },
        )
      } catch (error) {
        this.cfg.logger({
          level: "warn",
          event: "claim_transport_error",
          target_id: this.cfg.targetId,
          error: error instanceof Error ? error.message : String(error),
        })
        await this.handleConnectionLost(conn, "claim_transport_error")
        return
      }

      if (!claimRes.ok) {
        this.cfg.logger({
          level: "error",
          event: "claim_tool_error",
          target_id: this.cfg.targetId,
          code: claimRes.code,
          message: claimRes.message,
        })
        return
      }

      if (claimRes.data.delivery === null) {
        if (this.drainRequested) {
          continue
        }
        return
      }

      await this.processClaimedDelivery(
        conn,
        claimRes.data.delivery,
        claimRes.data.message,
      )
    }
  }

  private async processClaimedDelivery(
    conn: ActiveConnection,
    delivery: ClaimedDelivery,
    message: PostPerchMessage,
  ): Promise<void> {
    const controller = new AbortController()
    const timeoutId = setTimeout(() => {
      controller.abort()
    }, this.cfg.sendTimeoutMs)

    let outcome: DeliverOutcome
    try {
      outcome = await this.cfg.deliver(delivery, message, controller.signal)
    } catch (error) {
      this.cfg.logger({
        level: "error",
        event: "deliver_handler_threw",
        target_id: this.cfg.targetId,
        delivery_id: delivery.id,
        error: error instanceof Error ? error.message : String(error),
      })
      outcome = {
        kind: "abandon",
        reason: "unhandled_deliver_exception",
      }
    } finally {
      clearTimeout(timeoutId)
    }

    if (outcome.kind === "abandon") {
      this.cfg.logger({
        level: "warn",
        event: "delivery_abandoned_for_lease_expiry",
        target_id: this.cfg.targetId,
        delivery_id: delivery.id,
        claim_id: delivery.claim_id,
        attempt_count: delivery.attempt_count,
        max_attempts: delivery.max_attempts,
        reason: outcome.reason,
      })
      return
    }

    const reportArgs: Record<string, unknown> = {
      delivery_id: delivery.id,
      claim_id: delivery.claim_id,
      outcome: outcome.kind,
    }
    if (outcome.kind === "delivered") {
      reportArgs.receipt = outcome.receipt
    } else if (outcome.kind === "failed") {
      reportArgs.error = outcome.error
    } else if (outcome.error !== undefined) {
      reportArgs.error = outcome.error
    }

    try {
      const reportRes = await callMcpTool<Record<string, unknown>>(
        conn.client,
        "delivery_report",
        reportArgs,
      )
      if (!reportRes.ok) {
        if (reportRes.code === "claim_not_active") {
          this.cfg.logger({
            level: "warn",
            event: "late_report_claim_not_active",
            target_id: this.cfg.targetId,
            delivery_id: delivery.id,
            claim_id: delivery.claim_id,
            outcome: outcome.kind,
          })
          return
        }
        this.cfg.logger({
          level: "error",
          event: "report_tool_error",
          target_id: this.cfg.targetId,
          delivery_id: delivery.id,
          code: reportRes.code,
          message: reportRes.message,
        })
        return
      }
      this.cfg.logger({
        level: "info",
        event: "delivery_reported",
        target_id: this.cfg.targetId,
        delivery_id: delivery.id,
        outcome: outcome.kind,
        attempt_count: delivery.attempt_count,
      })
    } catch (error) {
      this.cfg.logger({
        level: "warn",
        event: "report_transport_error",
        target_id: this.cfg.targetId,
        delivery_id: delivery.id,
        error: error instanceof Error ? error.message : String(error),
      })
      await this.handleConnectionLost(conn, "report_transport_error")
    }
  }
}

export async function runTargetWorker(
  options: TargetWorkerOptions,
): Promise<TargetWorker> {
  const worker = new TargetWorker(options)
  const onSignal = () => {
    void worker.stop().finally(() => {
      process.exit(0)
    })
  }
  process.once("SIGINT", onSignal)
  process.once("SIGTERM", onSignal)
  await worker.start()
  return worker
}
