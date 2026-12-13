import { type ChildProcess, spawn } from "node:child_process"
import { mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StdioClientTransport } from "@modelcontextprotocol/sdk/client/stdio.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import { ResourceUpdatedNotificationSchema } from "@modelcontextprotocol/sdk/types.js"
import { expect } from "vitest"
import type { RawPostPerchConfig } from "../../src/domain/config.js"
import type { ErrorCode } from "../../src/domain/errors.js"
import type {
  ClaimedDelivery,
  Delivery,
  DeliveryClaimOutput,
  DeliveryCreateOutput,
  DeliveryError,
  DeliveryGetOutput,
  DeliveryListOutput,
  DeliveryReportOutput,
  EventListOutput,
  JsonObject,
  Message,
  MessageCreateOutput,
  MessageGetOutput,
  MessageListOutput,
  MessageSetReadOutput,
  MessageTriageOutput,
  ReportOutcome,
} from "../../src/domain/types.js"

export const CLI_ENTRY = resolve("dist/cli.js")

export interface ToolErrorPayload {
  error: {
    code: ErrorCode
    message: string
  }
}

export type ToolCallOutcome<T> =
  | { ok: true; data: T }
  | { ok: false; code: ErrorCode; message: string }

export function expectOk<T>(outcome: ToolCallOutcome<T>): T {
  expect(outcome.ok).toBe(true)
  if (!outcome.ok) {
    throw new Error(
      `Expected ok tool outcome, got error ${outcome.code}: ${outcome.message}`,
    )
  }
  return outcome.data
}

export function expectErr(
  outcome: ToolCallOutcome<unknown>,
  expectedCode: ErrorCode,
): void {
  expect(outcome.ok).toBe(false)
  if (outcome.ok) {
    throw new Error(
      `Expected error ${expectedCode}, got ok: ${JSON.stringify(outcome.data)}`,
    )
  }
  expect(outcome.code).toBe(expectedCode)
}

export function expectDefined<T>(value: T | null | undefined): T {
  expect(value).toBeDefined()
  expect(value).not.toBeNull()
  if (value === null || value === undefined) {
    throw new Error("Expected value to be defined")
  }
  return value
}

export function expectDeliveryStatus<S extends Delivery["status"]>(
  delivery: Delivery | undefined,
  status: S,
): Extract<Delivery, { status: S }> {
  const rec = expectDefined(delivery)
  expect(rec.status).toBe(status)
  if (rec.status !== status) {
    throw new Error(`Expected delivery status ${status}, got ${rec.status}`)
  }
  return rec as Extract<Delivery, { status: S }>
}

export class PostPerchMcpClient {
  private readonly client: Client
  private readonly transport:
    | StreamableHTTPClientTransport
    | StdioClientTransport
  readonly resourceUpdates: string[] = []
  private readonly updateWaiters: Array<{
    uri: string
    resolve: () => void
  }> = []

  private constructor(
    client: Client,
    transport: StreamableHTTPClientTransport | StdioClientTransport,
  ) {
    this.client = client
    this.transport = transport
    this.client.setNotificationHandler(
      ResourceUpdatedNotificationSchema,
      (notification) => {
        const uri = notification.params.uri
        this.resourceUpdates.push(uri)
        for (let i = this.updateWaiters.length - 1; i >= 0; i -= 1) {
          const waiter = this.updateWaiters[i]
          if (waiter !== undefined && waiter.uri === uri) {
            this.updateWaiters.splice(i, 1)
            waiter.resolve()
          }
        }
      },
    )
  }

  static async connectHttp(url: string): Promise<PostPerchMcpClient> {
    const client = new Client({ name: "postperch-test-client", version: "0.2" })
    const transport = new StreamableHTTPClientTransport(new URL(url))
    await client.connect(transport)
    return new PostPerchMcpClient(client, transport)
  }

  static async connectStdio(args: string[]): Promise<PostPerchMcpClient> {
    const client = new Client({ name: "postperch-test-client", version: "0.2" })
    const transport = new StdioClientTransport({
      command: process.execPath,
      args: [CLI_ENTRY, ...args],
      stderr: "pipe",
    })
    await client.connect(transport)
    return new PostPerchMcpClient(client, transport)
  }

  get sessionId(): string | undefined {
    return this.transport instanceof StreamableHTTPClientTransport
      ? this.transport.sessionId
      : undefined
  }

  get serverVersion(): { name: string; version: string } | undefined {
    return this.client.getServerVersion()
  }

  async terminateHttpSession(): Promise<void> {
    if (this.transport instanceof StreamableHTTPClientTransport) {
      await this.transport.terminateSession()
    }
  }

  async listTools(): Promise<string[]> {
    const result = await this.client.listTools()
    return result.tools.map((tool) => tool.name)
  }

  async listResources(): Promise<string[]> {
    const result = await this.client.listResources()
    return result.resources.map((r) => r.uri)
  }

  async listResourceTemplates(): Promise<string[]> {
    const result = await this.client.listResourceTemplates()
    return result.resourceTemplates.map((t) => t.uriTemplate)
  }

  async readResource<T>(uri: string): Promise<T> {
    const result = await this.client.readResource({ uri })
    const first = result.contents[0]
    if (first === undefined || !("text" in first)) {
      throw new Error(`Expected text resource content for ${uri}`)
    }
    return JSON.parse(first.text) as T
  }

  async subscribeResource(uri: string): Promise<void> {
    await this.client.subscribeResource({ uri })
  }

  async unsubscribeResource(uri: string): Promise<void> {
    await this.client.unsubscribeResource({ uri })
  }

  waitForResourceUpdate(uri: string, timeoutMs = 3000): Promise<void> {
    return new Promise((resolveWait, rejectWait) => {
      const timer = setTimeout(() => {
        const idx = this.updateWaiters.findIndex((w) => w.resolve === onHit)
        if (idx >= 0) {
          this.updateWaiters.splice(idx, 1)
        }
        rejectWait(
          new Error(
            `Timed out after ${timeoutMs}ms waiting for resource update "${uri}" (seen: ${JSON.stringify(this.resourceUpdates)})`,
          ),
        )
      }, timeoutMs)

      const onHit = () => {
        clearTimeout(timer)
        resolveWait()
      }
      this.updateWaiters.push({ uri, resolve: onHit })
    })
  }

  async callTool<T>(
    name: string,
    args: Record<string, unknown>,
  ): Promise<ToolCallOutcome<T>> {
    const result = await this.client.callTool({ name, arguments: args })
    const contentList = Array.isArray(result.content) ? result.content : []
    const first = contentList[0] as { type?: string; text?: string } | undefined
    const parsed: unknown =
      result.structuredContent ??
      (first?.type === "text" && typeof first.text === "string"
        ? JSON.parse(first.text)
        : undefined)

    if (result.isError) {
      const payload = parsed as ToolErrorPayload
      return {
        ok: false,
        code: payload.error.code,
        message: payload.error.message,
      }
    }
    return {
      ok: true,
      data: parsed as T,
    }
  }

  async close(): Promise<void> {
    await this.client.close()
    await this.transport.close()
  }
}

export class SimulatedTarget {
  readonly targetId: string
  readonly deduplicateByDeliveryId: boolean
  readonly accepted: Array<{ deliveryId: string; message: Message }> = []
  private readonly receipts = new Map<string, JsonObject>()
  private acceptCounter = 0

  constructor(targetId: string, deduplicateByDeliveryId: boolean) {
    this.targetId = targetId
    this.deduplicateByDeliveryId = deduplicateByDeliveryId
  }

  deliver(deliveryId: string, message: Message): JsonObject {
    if (this.deduplicateByDeliveryId) {
      const existing = this.receipts.get(deliveryId)
      if (existing !== undefined) {
        return existing
      }
    }
    this.acceptCounter += 1
    this.accepted.push({ deliveryId, message })
    const receipt: JsonObject = {
      target_id: this.targetId,
      accepted_seq: this.acceptCounter,
      delivery_id: deliveryId,
    }
    this.receipts.set(deliveryId, receipt)
    return receipt
  }
}

export class SimulatedSource {
  private readonly client: PostPerchMcpClient
  readonly sourceId: string

  constructor(client: PostPerchMcpClient, sourceId: string) {
    this.client = client
    this.sourceId = sourceId
  }

  create(
    args: Record<string, unknown>,
  ): Promise<ToolCallOutcome<MessageCreateOutput>> {
    return this.client.callTool<MessageCreateOutput>("message_create", {
      source_id: this.sourceId,
      ...args,
    })
  }
}

export class SimulatedSender {
  private readonly client: PostPerchMcpClient
  readonly targetId: string

  constructor(client: PostPerchMcpClient, targetId: string) {
    this.client = client
    this.targetId = targetId
  }

  claim(): Promise<ToolCallOutcome<DeliveryClaimOutput>> {
    return this.client.callTool<DeliveryClaimOutput>("delivery_claim", {
      target_id: this.targetId,
    })
  }

  async drainClaims(): Promise<
    Array<{ delivery: ClaimedDelivery; message: Message }>
  > {
    const claimed: Array<{ delivery: ClaimedDelivery; message: Message }> = []
    for (;;) {
      const res = expectOk(await this.claim())
      if (res.delivery === null) {
        break
      }
      claimed.push(res)
    }
    return claimed
  }

  report(args: {
    delivery_id: string
    claim_id: string
    outcome: ReportOutcome
    receipt?: JsonObject
    error?: DeliveryError
  }): Promise<ToolCallOutcome<DeliveryReportOutput>> {
    return this.client.callTool<DeliveryReportOutput>("delivery_report", args)
  }
}

export function messageGetViaMcp(
  client: PostPerchMcpClient,
  messageId: string,
): Promise<ToolCallOutcome<MessageGetOutput>> {
  return client.callTool<MessageGetOutput>("message_get", {
    message_id: messageId,
  })
}

export function messageListViaMcp(
  client: PostPerchMcpClient,
  args: Record<string, unknown> = {},
): Promise<ToolCallOutcome<MessageListOutput>> {
  return client.callTool<MessageListOutput>("message_list", args)
}

export function messageSetReadViaMcp(
  client: PostPerchMcpClient,
  args: Record<string, unknown>,
): Promise<ToolCallOutcome<MessageSetReadOutput>> {
  return client.callTool<MessageSetReadOutput>("message_set_read", args)
}

export function messageTriageViaMcp(
  client: PostPerchMcpClient,
  args: Record<string, unknown>,
): Promise<ToolCallOutcome<MessageTriageOutput>> {
  return client.callTool<MessageTriageOutput>("message_triage", args)
}

export function deliveryCreateViaMcp(
  client: PostPerchMcpClient,
  args: Record<string, unknown>,
): Promise<ToolCallOutcome<DeliveryCreateOutput>> {
  return client.callTool<DeliveryCreateOutput>("delivery_create", args)
}

export function deliveryGetViaMcp(
  client: PostPerchMcpClient,
  deliveryId: string,
): Promise<ToolCallOutcome<DeliveryGetOutput>> {
  return client.callTool<DeliveryGetOutput>("delivery_get", {
    delivery_id: deliveryId,
  })
}

export function deliveryListViaMcp(
  client: PostPerchMcpClient,
  args: Record<string, unknown> = {},
): Promise<ToolCallOutcome<DeliveryListOutput>> {
  return client.callTool<DeliveryListOutput>("delivery_list", args)
}

export function eventListViaMcp(
  client: PostPerchMcpClient,
  args: Record<string, unknown> = {},
): Promise<ToolCallOutcome<EventListOutput>> {
  return client.callTool<EventListOutput>("event_list", args)
}

export interface RunningHttpProcess {
  url: string
  stop(): Promise<void>
}

export class TestWorkspace {
  readonly dir: string
  readonly dbPath: string
  readonly configPath: string

  constructor(config: RawPostPerchConfig) {
    this.dir = mkdtempSync(join(tmpdir(), "postperch-test-"))
    this.dbPath = join(this.dir, "postperch.sqlite")
    this.configPath = join(this.dir, "config.json")
    this.writeConfig(config)
  }

  writeConfig(config: RawPostPerchConfig): void {
    writeFileSync(this.configPath, JSON.stringify(config, null, 2), "utf8")
  }

  startHttpProcess(extraArgs: string[] = []): Promise<RunningHttpProcess> {
    return new Promise((resolveReady, rejectReady) => {
      const child: ChildProcess = spawn(
        process.execPath,
        [
          CLI_ENTRY,
          "--config",
          this.configPath,
          "--db",
          this.dbPath,
          "--transport",
          "http",
          "--host",
          "127.0.0.1",
          "--port",
          "0",
          ...extraArgs,
        ],
        {
          stdio: ["ignore", "pipe", "pipe"],
        },
      )

      let stderrBuffer = ""
      let settled = false

      const onStderr = (chunk: Buffer) => {
        stderrBuffer += chunk.toString("utf8")
        const lines = stderrBuffer.split("\n")
        for (const line of lines) {
          if (!line.trim().startsWith("{")) {
            continue
          }
          try {
            const parsed = JSON.parse(line) as {
              event?: string
              url?: string
            }
            if (parsed.event === "postperch_ready" && parsed.url) {
              settled = true
              child.stderr?.off("data", onStderr)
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

      child.stderr?.on("data", onStderr)
      child.once("exit", (code, signal) => {
        if (!settled) {
          rejectReady(
            new Error(
              `PostPerch HTTP process exited early (code=${String(code)}, signal=${String(signal)}): ${stderrBuffer}`,
            ),
          )
        }
      })
    })
  }

  cleanup(): void {
    rmSync(this.dir, { recursive: true, force: true })
  }
}

export function delay(ms: number): Promise<void> {
  return new Promise((resolveDelay) => {
    setTimeout(resolveDelay, ms)
  })
}
