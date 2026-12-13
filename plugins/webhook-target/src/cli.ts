#!/usr/bin/env node
import { readFileSync, realpathSync } from "node:fs"
import { pathToFileURL } from "node:url"
import { parseArgs } from "node:util"
import {
  parseDurationMs,
  runTargetWorker,
  type TargetIdempotency,
} from "@postperch/target-worker"
import {
  createWebhookDeliverHandler,
  parseHeaderSpecs,
  validateWebhookUrl,
  type WebhookFormat,
} from "./webhook.js"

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

const WEBHOOK_TARGET_VERSION = readPackageVersion()

export interface WebhookCliOptions {
  postperchUrl: string
  targetId: string
  webhookUrl: string
  leaseTtlMs: number
  sendTimeoutMs: number
  idempotency: TargetIdempotency
  format: WebhookFormat
  headers: Record<string, string>
  fallbackPollIntervalMs: number
}

export function parseWebhookCliOptions(
  argv: string[],
  env: NodeJS.ProcessEnv = process.env,
): WebhookCliOptions {
  const { values } = parseArgs({
    args: argv,
    strict: true,
    options: {
      "postperch-url": { type: "string" },
      "target-id": { type: "string" },
      "webhook-url": { type: "string" },
      "lease-ttl": { type: "string" },
      "timeout": { type: "string" },
      "idempotency": { type: "string" },
      "format": { type: "string" },
      "header": { type: "string", multiple: true },
      "fallback-poll": { type: "string" },
    },
  })

  const postperchUrl = values["postperch-url"] ?? env.POSTPERCH_URL
  if (!postperchUrl || postperchUrl.trim().length === 0) {
    throw new Error("Missing required --postperch-url <url> (or POSTPERCH_URL)")
  }

  const targetId = values["target-id"] ?? env.POSTPERCH_TARGET_ID
  if (!targetId || targetId.trim().length === 0) {
    throw new Error(
      "Missing required --target-id <id> (or POSTPERCH_TARGET_ID)",
    )
  }

  const webhookUrl = values["webhook-url"] ?? env.WEBHOOK_URL
  if (!webhookUrl || webhookUrl.trim().length === 0) {
    throw new Error("Missing required --webhook-url <url> (or WEBHOOK_URL)")
  }
  validateWebhookUrl(webhookUrl)

  const rawLeaseTtl = values["lease-ttl"] ?? env.POSTPERCH_LEASE_TTL ?? "30s"
  const leaseTtlMs = parseDurationMs(rawLeaseTtl, "lease-ttl")

  const defaultTimeoutMs = Math.max(
    1,
    Math.min(10_000, Math.floor(leaseTtlMs * 0.4)),
  )
  const rawTimeout = values.timeout ?? env.WEBHOOK_TIMEOUT
  const sendTimeoutMs =
    rawTimeout !== undefined
      ? parseDurationMs(rawTimeout, "timeout")
      : defaultTimeoutMs

  const rawIdempotency =
    values.idempotency ?? env.POSTPERCH_TARGET_IDEMPOTENCY ?? "unknown"
  if (rawIdempotency !== "delivery_id" && rawIdempotency !== "unknown") {
    throw new Error(
      `Invalid --idempotency "${rawIdempotency}": expected "delivery_id" or "unknown"`,
    )
  }

  const rawFormat = values.format ?? env.WEBHOOK_FORMAT ?? "envelope"
  if (rawFormat !== "envelope" && rawFormat !== "ntfy") {
    throw new Error(
      `Invalid --format "${rawFormat}": expected "envelope" or "ntfy"`,
    )
  }

  const headers = parseHeaderSpecs(values.header ?? [], rawFormat)
  const rawFallback = values["fallback-poll"] ?? "60s"
  const fallbackPollIntervalMs = parseDurationMs(
    rawFallback,
    "fallback-poll",
    true,
  )

  return {
    postperchUrl,
    targetId,
    webhookUrl,
    leaseTtlMs,
    sendTimeoutMs,
    idempotency: rawIdempotency,
    format: rawFormat,
    headers,
    fallbackPollIntervalMs,
  }
}

async function main(): Promise<void> {
  const options = parseWebhookCliOptions(process.argv.slice(2))
  const deliver = createWebhookDeliverHandler({
    webhookUrl: options.webhookUrl,
    idempotency: options.idempotency,
    format: options.format,
    headers: options.headers,
  })
  await runTargetWorker({
    postperchUrl: options.postperchUrl,
    targetId: options.targetId,
    leaseTtlMs: options.leaseTtlMs,
    sendTimeoutMs: options.sendTimeoutMs,
    fallbackPollIntervalMs: options.fallbackPollIntervalMs,
    clientName: "postperch-webhook-target",
    clientVersion: WEBHOOK_TARGET_VERSION,
    deliver,
  })
}

function isDirectEntrypoint(): boolean {
  const entry = process.argv[1]
  if (entry === undefined || entry.length === 0) {
    return false
  }
  try {
    return pathToFileURL(realpathSync(entry)).href === import.meta.url
  } catch {
    return false
  }
}

if (isDirectEntrypoint()) {
  main().catch((error: unknown) => {
    console.error(error instanceof Error ? error.message : String(error))
    process.exit(1)
  })
}
