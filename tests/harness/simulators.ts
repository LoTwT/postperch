import { type ChildProcess, spawn } from "node:child_process"
import { mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StdioClientTransport } from "@modelcontextprotocol/sdk/client/stdio.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import { expect } from "vitest"
import type { RawPostPerchConfig } from "../../src/domain/config.js"
import type { ErrorCode } from "../../src/domain/errors.js"
import type {
  ClaimDeliveryOutput,
  CreateDeliveryOutput,
  Delivery,
  DeliveryError,
  GetMessageOutput,
  JsonObject,
  Message,
  ReportDeliveryOutput,
  ReportOutcome,
  SubmitMessageOutput,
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

  private constructor(
    client: Client,
    transport: StreamableHTTPClientTransport | StdioClientTransport,
  ) {
    this.client = client
    this.transport = transport
  }

  static async connectHttp(url: string): Promise<PostPerchMcpClient> {
    const client = new Client({ name: "postperch-test-client", version: "0.1" })
    const transport = new StreamableHTTPClientTransport(new URL(url))
    await client.connect(transport)
    return new PostPerchMcpClient(client, transport)
  }

  static async connectStdio(args: string[]): Promise<PostPerchMcpClient> {
    const client = new Client({ name: "postperch-test-client", version: "0.1" })
    const transport = new StdioClientTransport({
      command: process.execPath,
      args: [CLI_ENTRY, ...args],
      stderr: "pipe",
    })
    await client.connect(transport)
    return new PostPerchMcpClient(client, transport)
  }

  async listTools(): Promise<string[]> {
    const result = await this.client.listTools()
    return result.tools.map((tool) => tool.name)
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

  submit(
    args: Record<string, unknown>,
  ): Promise<ToolCallOutcome<SubmitMessageOutput>> {
    return this.client.callTool<SubmitMessageOutput>("submit_message", {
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

  claim(): Promise<ToolCallOutcome<ClaimDeliveryOutput>> {
    return this.client.callTool<ClaimDeliveryOutput>("claim_delivery", {
      target_id: this.targetId,
    })
  }

  report(args: {
    delivery_id: string
    claim_id: string
    outcome: ReportOutcome
    receipt?: JsonObject
    error?: DeliveryError
  }): Promise<ToolCallOutcome<ReportDeliveryOutput>> {
    return this.client.callTool<ReportDeliveryOutput>("report_delivery", args)
  }
}

export function createDeliveryViaMcp(
  client: PostPerchMcpClient,
  args: Record<string, unknown>,
): Promise<ToolCallOutcome<CreateDeliveryOutput>> {
  return client.callTool<CreateDeliveryOutput>("create_delivery", args)
}

export function getMessageViaMcp(
  client: PostPerchMcpClient,
  messageId: string,
): Promise<ToolCallOutcome<GetMessageOutput>> {
  return client.callTool<GetMessageOutput>("get_message", {
    message_id: messageId,
  })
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
