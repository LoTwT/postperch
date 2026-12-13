import { readFileSync } from "node:fs"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import {
  ErrorCode as McpErrorCode,
  McpError,
  ResourceUpdatedNotificationSchema,
} from "@modelcontextprotocol/sdk/types.js"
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
const BEST_EFFORT_TERMINATE_MS = 1_000

function readPackageVersion(): string {
  const raw = readFileSync(new URL("../package.json", import.meta.url), "utf8")
  const parsed = JSON.parse(raw) as { version?: unknown }
  if (
    typeof parsed.version !== "string" ||
    parsed.version.trim().length === 0
  ) {
    throw new Error("Invalid package.json: missing non-empty version")
  }
  return parsed.version
}

const DEFAULT_CLIENT_VERSION = readPackageVersion()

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
  onFatalError?: (error: Error) => void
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
    !Number.isInteger(options.leaseTtlMs) ||
    options.leaseTtlMs <= 0
  ) {
    throw new Error("Invalid leaseTtlMs: must be a positive integer")
  }

  if (
    typeof options.sendTimeoutMs !== "number" ||
    !Number.isInteger(options.sendTimeoutMs) ||
    options.sendTimeoutMs <= 0
  ) {
    throw new Error("Invalid sendTimeoutMs: must be a positive integer")
  }

  // v0.2 has no lease renewal/release tool; require strict headroom below half the lease TTL.
  if (options.sendTimeoutMs >= options.leaseTtlMs * 0.5) {
    throw new Error(
      `Invalid sendTimeoutMs (${options.sendTimeoutMs}ms): must be strictly less than leaseTtlMs * 0.5 (${options.leaseTtlMs * 0.5}ms)`,
    )
  }

  const fallbackPollIntervalMs =
    options.fallbackPollIntervalMs ?? DEFAULT_FALLBACK_POLL_INTERVAL_MS
  if (!Number.isInteger(fallbackPollIntervalMs) || fallbackPollIntervalMs < 0) {
    throw new Error(
      "Invalid fallbackPollIntervalMs: must be a non-negative integer",
    )
  }

  const reconnectBaseDelayMs =
    options.reconnectBaseDelayMs ?? DEFAULT_RECONNECT_BASE_DELAY_MS
  const reconnectMaxDelayMs =
    options.reconnectMaxDelayMs ?? DEFAULT_RECONNECT_MAX_DELAY_MS
  if (
    !Number.isInteger(reconnectBaseDelayMs) ||
    reconnectBaseDelayMs <= 0 ||
    !Number.isInteger(reconnectMaxDelayMs) ||
    reconnectMaxDelayMs < reconnectBaseDelayMs
  ) {
    throw new Error("Invalid reconnect backoff delays")
  }

  const shutdownGraceMs =
    options.shutdownGraceMs ??
    Math.min(options.leaseTtlMs, options.sendTimeoutMs + 5_000)
  if (!Number.isInteger(shutdownGraceMs) || shutdownGraceMs < 0) {
    throw new Error("Invalid shutdownGraceMs: must be a non-negative integer")
  }

  const cfg: NormalizedWorkerConfig = {
    postperchUrl,
    targetId,
    targetPendingUri: buildTargetPendingUri(targetId),
    leaseTtlMs: options.leaseTtlMs,
    sendTimeoutMs: options.sendTimeoutMs,
    deliver: options.deliver,
    clientName: options.clientName ?? "postperch-target-worker",
    clientVersion: options.clientVersion ?? DEFAULT_CLIENT_VERSION,
    fallbackPollIntervalMs,
    reconnectBaseDelayMs,
    reconnectMaxDelayMs,
    shutdownGraceMs,
    logger: options.logger ?? defaultStderrLogger,
  }
  if (options.onFatalError !== undefined) {
    cfg.onFatalError = options.onFatalError
  }
  return cfg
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

function isFatalInvalidParamsError(error: unknown): boolean {
  if (error instanceof McpError && error.code === McpErrorCode.InvalidParams) {
    return true
  }
  if (typeof error === "object" && error !== null && "code" in error) {
    return (error as { code?: unknown }).code === McpErrorCode.InvalidParams
  }
  return false
}

function isSessionNotFoundError(error: unknown): boolean {
  const text = error instanceof Error ? error.message : String(error)
  return /\b404\b|session not found/i.test(text)
}

async function raceWithTimeout<T>(
  promise: Promise<T>,
  timeoutMs: number,
  onTimeout: () => T,
): Promise<T> {
  if (timeoutMs <= 0) {
    return onTimeout()
  }
  let timer: ReturnType<typeof setTimeout> | undefined
  try {
    return await Promise.race([
      promise,
      new Promise<T>((resolve) => {
        timer = setTimeout(() => {
          resolve(onTimeout())
        }, timeoutMs)
      }),
    ])
  } finally {
    if (timer !== undefined) {
      clearTimeout(timer)
    }
  }
}

export class TargetWorker {
  private readonly cfg: NormalizedWorkerConfig
  private connection: ActiveConnection | undefined
  private started = false
  private stopping = false
  private stopDeadlineMs: number | undefined
  private draining = false
  private drainRequested = false
  private activeDrainPromise: Promise<void> | undefined
  private reconnectTimer: ReturnType<typeof setTimeout> | undefined
  private fallbackTimer: ReturnType<typeof setInterval> | undefined
  private reconnectAttempts = 0
  private connecting = false
  private connectWaiters: Array<() => void> = []
  private wedgedDeliverPromise: Promise<unknown> | undefined

  constructor(options: TargetWorkerOptions) {
    this.cfg = validateTargetWorkerOptions(options)
  }

  get targetId(): string {
    return this.cfg.targetId
  }

  get targetPendingUri(): string {
    return this.cfg.targetPendingUri
  }

  get activeSessionId(): string | undefined {
    return this.connection?.closed === false
      ? this.connection.transport.sessionId
      : undefined
  }

  async start(): Promise<void> {
    if (this.started) {
      return
    }
    this.started = true
    this.stopping = false
    this.stopDeadlineMs = undefined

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
    }

    await this.connectAndSubscribe(true)
  }

  async stop(): Promise<void> {
    if (this.stopping) {
      return
    }
    this.stopping = true
    const deadlineMs = Date.now() + this.cfg.shutdownGraceMs
    this.stopDeadlineMs = deadlineMs
    this.clearTimers()
    this.notifyConnectWaiters()

    if (this.activeDrainPromise !== undefined) {
      const remaining = Math.max(0, deadlineMs - Date.now())
      await raceWithTimeout(this.activeDrainPromise, remaining, () => {
        this.cfg.logger({
          level: "warn",
          event: "shutdown_grace_elapsed",
          target_id: this.cfg.targetId,
          grace_ms: this.cfg.shutdownGraceMs,
        })
      })
    }

    const terminateBudget = Math.max(0, deadlineMs - Date.now())
    await this.teardownConnection(this.connection, true, terminateBudget)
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

  private notifyConnectWaiters(): void {
    const waiters = this.connectWaiters
    this.connectWaiters = []
    for (const resolve of waiters) {
      resolve()
    }
  }

  private waitForConnectionUntil(deadlineMs: number): Promise<boolean> {
    if (this.connection !== undefined && !this.connection.closed) {
      return Promise.resolve(true)
    }
    const remaining = deadlineMs - Date.now()
    if (remaining <= 0 || this.stopping) {
      return Promise.resolve(false)
    }
    return new Promise<boolean>((resolve) => {
      const timer = setTimeout(() => {
        const idx = this.connectWaiters.indexOf(onChange)
        if (idx >= 0) {
          this.connectWaiters.splice(idx, 1)
        }
        resolve(this.connection !== undefined && !this.connection.closed)
      }, remaining)
      const onChange = () => {
        clearTimeout(timer)
        resolve(this.connection !== undefined && !this.connection.closed)
      }
      this.connectWaiters.push(onChange)
    })
  }

  private async teardownConnection(
    conn: ActiveConnection | undefined,
    terminateSession: boolean,
    terminateTimeoutMs = BEST_EFFORT_TERMINATE_MS,
  ): Promise<void> {
    if (conn === undefined || conn.closed) {
      return
    }
    conn.closed = true
    if (this.connection === conn) {
      this.connection = undefined
    }
    if (terminateSession && terminateTimeoutMs > 0) {
      await raceWithTimeout(
        conn.transport.terminateSession().catch(() => {}),
        terminateTimeoutMs,
        () => undefined,
      )
    }
    await Promise.allSettled([conn.client.close(), conn.transport.close()])
  }

  private async connectAndSubscribe(isInitialConnect = false): Promise<void> {
    if (
      this.stopping ||
      this.connecting ||
      (this.connection !== undefined && !this.connection.closed)
    ) {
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
        void this.handleConnectionLost(conn, "transport_closed", false)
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
        void this.handleConnectionLost(
          conn,
          "transport_error",
          !isSessionNotFoundError(error),
        )
      }

      await client.connect(transport)
      await client.subscribeResource({ uri: this.cfg.targetPendingUri })

      if (this.stopping) {
        await this.teardownConnection(conn, true)
        return
      }

      this.connection = conn
      this.notifyConnectWaiters()
      this.cfg.logger({
        level: "info",
        event: "worker_connected",
        target_id: this.cfg.targetId,
        uri: this.cfg.targetPendingUri,
        session_id: transport.sessionId,
      })

      this.triggerDrain()
    } catch (error) {
      const shouldTerminate =
        candidate?.transport.sessionId !== undefined &&
        !isSessionNotFoundError(error)
      await this.teardownConnection(candidate, shouldTerminate)

      if (isFatalInvalidParamsError(error)) {
        const fatal = error instanceof Error ? error : new Error(String(error))
        this.cfg.logger({
          level: "error",
          event: "fatal_configuration_error",
          target_id: this.cfg.targetId,
          error: fatal.message,
        })
        this.stopping = true
        this.clearTimers()
        this.notifyConnectWaiters()
        if (isInitialConnect) {
          throw fatal
        }
        this.cfg.onFatalError?.(fatal)
        return
      }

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
    tryTerminateSession: boolean,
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
    await this.teardownConnection(conn, tryTerminateSession)
    if (this.connection === undefined || this.connection.closed) {
      this.scheduleReconnect(reason)
    }
  }

  private scheduleReconnect(reason: string): void {
    if (
      this.stopping ||
      this.reconnectTimer !== undefined ||
      (this.connection !== undefined && !this.connection.closed)
    ) {
      return
    }
    this.reconnectAttempts += 1
    const exponential = Math.min(
      this.cfg.reconnectBaseDelayMs * 2 ** (this.reconnectAttempts - 1),
      this.cfg.reconnectMaxDelayMs,
    )
    // Jitter in [0.75, 1.25], strictly capped at reconnectMaxDelayMs.
    const delayMs = Math.min(
      this.cfg.reconnectMaxDelayMs,
      Math.max(1, Math.round(exponential * (0.75 + Math.random() * 0.5))),
    )
    this.cfg.logger({
      level: "info",
      event: "reconnect_scheduled",
      target_id: this.cfg.targetId,
      reason,
      attempt: this.reconnectAttempts,
      delay_ms: delayMs,
    })
    // Do NOT unref() so standalone CLI workers stay alive while waiting to reconnect.
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = undefined
      if (!this.stopping) {
        void this.connectAndSubscribe(false)
      }
    }, delayMs)
  }

  private triggerDrain(): void {
    if (this.stopping || this.wedgedDeliverPromise !== undefined) {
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
        this.wedgedDeliverPromise === undefined &&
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
    while (!this.stopping && this.wedgedDeliverPromise === undefined) {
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
        await this.handleConnectionLost(
          conn,
          "claim_transport_error",
          !isSessionNotFoundError(error),
        )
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

      this.reconnectAttempts = 0

      if (claimRes.data.delivery === null) {
        if (this.drainRequested) {
          continue
        }
        return
      }

      await this.processClaimedDelivery(
        claimRes.data.delivery,
        claimRes.data.message,
      )
    }
  }

  private async processClaimedDelivery(
    delivery: ClaimedDelivery,
    message: PostPerchMessage,
  ): Promise<void> {
    const controller = new AbortController()
    const abortTimer = setTimeout(() => {
      controller.abort()
    }, this.cfg.sendTimeoutMs)
    let hardTimedOut = false

    const deliverPromise = (async (): Promise<DeliverOutcome> => {
      try {
        return await this.cfg.deliver(delivery, message, controller.signal)
      } catch (error) {
        this.cfg.logger({
          level: "error",
          event: "deliver_handler_threw",
          target_id: this.cfg.targetId,
          delivery_id: delivery.id,
          error: error instanceof Error ? error.message : String(error),
        })
        return {
          kind: "abandon",
          reason: "unhandled_deliver_exception",
        }
      }
    })()

    // Soft abort fires at sendTimeoutMs; hard deadline gives well-behaved handlers a brief
    // window to classify AbortError while still preventing a wedged handler from blocking drainLoop.
    const hardGraceMs = Math.max(
      50,
      Math.min(500, Math.floor(this.cfg.leaseTtlMs * 0.1)),
    )
    let outcome: DeliverOutcome
    try {
      outcome = await raceWithTimeout(
        deliverPromise,
        this.cfg.sendTimeoutMs + hardGraceMs,
        () => {
          hardTimedOut = true
          controller.abort()
          return {
            kind: "abandon" as const,
            reason: "deliver_hard_timeout",
          }
        },
      )
    } finally {
      clearTimeout(abortTimer)
    }

    if (hardTimedOut) {
      // Do not claim further deliveries until the wedged handler finishes so concurrency=1 holds.
      const tracked = deliverPromise.finally(() => {
        if (this.wedgedDeliverPromise === tracked) {
          this.wedgedDeliverPromise = undefined
          if (!this.stopping) {
            this.triggerDrain()
          }
        }
      })
      this.wedgedDeliverPromise = tracked
      this.cfg.logger({
        level: "warn",
        event: "deliver_hard_timeout",
        target_id: this.cfg.targetId,
        delivery_id: delivery.id,
        send_timeout_ms: this.cfg.sendTimeoutMs,
      })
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

    await this.reportWithReconnectRetry(delivery, outcome)
  }

  private async reportWithReconnectRetry(
    delivery: ClaimedDelivery,
    outcome: Exclude<DeliverOutcome, { kind: "abandon" }>,
  ): Promise<void> {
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

    const leaseDeadlineMs = Date.parse(delivery.lease_expires_at)
    const fallbackDeadlineMs = Date.now() + this.cfg.leaseTtlMs
    const baseDeadlineMs = Number.isNaN(leaseDeadlineMs)
      ? fallbackDeadlineMs
      : leaseDeadlineMs

    for (;;) {
      const effectiveDeadlineMs =
        this.stopDeadlineMs !== undefined
          ? Math.min(baseDeadlineMs, this.stopDeadlineMs)
          : baseDeadlineMs

      let conn = this.connection
      if (conn === undefined || conn.closed) {
        if (Date.now() >= effectiveDeadlineMs) {
          this.cfg.logger({
            level: "warn",
            event: "report_abandoned_no_connection",
            target_id: this.cfg.targetId,
            delivery_id: delivery.id,
            claim_id: delivery.claim_id,
            outcome: outcome.kind,
          })
          return
        }
        if (this.stopping) {
          await this.reportViaEphemeralConnection(
            delivery,
            outcome,
            reportArgs,
            effectiveDeadlineMs,
          )
          return
        }
        if (!this.connecting && this.reconnectTimer === undefined) {
          this.scheduleReconnect("report_needs_connection")
        }
        const reconnected =
          await this.waitForConnectionUntil(effectiveDeadlineMs)
        if (!reconnected) {
          if (this.stopping && Date.now() < effectiveDeadlineMs) {
            await this.reportViaEphemeralConnection(
              delivery,
              outcome,
              reportArgs,
              effectiveDeadlineMs,
            )
            return
          }
          this.cfg.logger({
            level: "warn",
            event: "report_retry_deadline_exceeded",
            target_id: this.cfg.targetId,
            delivery_id: delivery.id,
            claim_id: delivery.claim_id,
            outcome: outcome.kind,
          })
          return
        }
        conn = this.connection
        if (conn === undefined || conn.closed) {
          continue
        }
      }

      try {
        const reportRes = await callMcpTool<Record<string, unknown>>(
          conn.client,
          "delivery_report",
          reportArgs,
        )
        this.handleReportToolResult(delivery, outcome, reportRes)
        return
      } catch (error) {
        this.cfg.logger({
          level: "warn",
          event: "report_transport_error",
          target_id: this.cfg.targetId,
          delivery_id: delivery.id,
          error: error instanceof Error ? error.message : String(error),
        })
        if (this.stopping) {
          const remaining = Math.max(0, effectiveDeadlineMs - Date.now())
          await this.teardownConnection(
            conn,
            !isSessionNotFoundError(error),
            Math.min(BEST_EFFORT_TERMINATE_MS, remaining),
          )
          if (Date.now() < effectiveDeadlineMs) {
            await this.reportViaEphemeralConnection(
              delivery,
              outcome,
              reportArgs,
              effectiveDeadlineMs,
            )
          }
          return
        }
        await this.handleConnectionLost(
          conn,
          "report_transport_error",
          !isSessionNotFoundError(error),
        )
        if (Date.now() >= effectiveDeadlineMs) {
          return
        }
      }
    }
  }

  private handleReportToolResult(
    delivery: ClaimedDelivery,
    outcome: Exclude<DeliverOutcome, { kind: "abandon" }>,
    reportRes: ToolCallResult<Record<string, unknown>>,
  ): void {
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
  }

  private async reportViaEphemeralConnection(
    delivery: ClaimedDelivery,
    outcome: Exclude<DeliverOutcome, { kind: "abandon" }>,
    reportArgs: Record<string, unknown>,
    deadlineMs: number,
  ): Promise<void> {
    // Report-only one-shot session used during graceful shutdown when the main session died
    // (e.g., SIGTERM + 404 overlap): never subscribes and never triggers new claims.
    const TIMED_OUT = Symbol("ephemeral_report_timeout")
    while (Date.now() < deadlineMs) {
      const client = new Client({
        name: this.cfg.clientName,
        version: this.cfg.clientVersion,
      })
      const transport = new StreamableHTTPClientTransport(this.cfg.postperchUrl)
      try {
        const remaining = deadlineMs - Date.now()
        if (remaining <= 0) {
          break
        }
        const result = await raceWithTimeout<
          ToolCallResult<Record<string, unknown>> | typeof TIMED_OUT
        >(
          (async () => {
            await client.connect(transport)
            return callMcpTool<Record<string, unknown>>(
              client,
              "delivery_report",
              reportArgs,
            )
          })(),
          remaining,
          () => TIMED_OUT,
        )
        if (result === TIMED_OUT) {
          break
        }
        this.handleReportToolResult(delivery, outcome, result)
        return
      } catch (error) {
        this.cfg.logger({
          level: "warn",
          event: "shutdown_report_retry_error",
          target_id: this.cfg.targetId,
          delivery_id: delivery.id,
          error: error instanceof Error ? error.message : String(error),
        })
      } finally {
        const cleanupBudget = Math.min(
          BEST_EFFORT_TERMINATE_MS,
          Math.max(0, deadlineMs - Date.now()),
        )
        if (transport.sessionId !== undefined && cleanupBudget > 0) {
          await raceWithTimeout(
            transport.terminateSession().catch(() => {}),
            cleanupBudget,
            () => undefined,
          )
        }
        await Promise.allSettled([client.close(), transport.close()])
      }

      const retryDelay = Math.min(200, Math.max(0, deadlineMs - Date.now()))
      if (retryDelay <= 0) {
        break
      }
      await new Promise((r) => setTimeout(r, retryDelay))
    }

    this.cfg.logger({
      level: "warn",
      event: "report_retry_deadline_exceeded",
      target_id: this.cfg.targetId,
      delivery_id: delivery.id,
      claim_id: delivery.claim_id,
      outcome: outcome.kind,
    })
  }
}

export async function runTargetWorker(
  options: TargetWorkerOptions,
): Promise<TargetWorker> {
  const worker = new TargetWorker({
    ...options,
    onFatalError: (error) => {
      options.onFatalError?.(error)
      process.exit(1)
    },
  })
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
