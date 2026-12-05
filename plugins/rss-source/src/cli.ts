#!/usr/bin/env node
import { realpathSync } from "node:fs"
import { pathToFileURL } from "node:url"
import { parseArgs } from "node:util"
import { DEFAULT_MAX_CONTENT_BYTES, DEFAULT_MAX_ITEMS } from "./parser.js"
import { RssSourceSyncer } from "./sync.js"

const DURATION_PATTERN = /^(\d+(?:\.\d+)?)(ms|s|m|h)$/
const DURATION_MULTIPLIERS: Record<string, number> = {
  ms: 1,
  s: 1000,
  m: 60_000,
  h: 3_600_000,
}

function parseDurationMs(raw: string, fieldName: string): number {
  const match = DURATION_PATTERN.exec(raw.trim())
  if (!match) {
    throw new Error(
      `Invalid ${fieldName} "${raw}": expected duration like "5m" or "15s"`,
    )
  }
  const amount = Number(match[1])
  const unit = match[2]
  const mult = unit === undefined ? undefined : DURATION_MULTIPLIERS[unit]
  if (!Number.isFinite(amount) || amount <= 0 || mult === undefined) {
    throw new Error(`Invalid ${fieldName} "${raw}"`)
  }
  const ms = Math.round(amount * mult)
  if (ms <= 0) {
    throw new Error(`Invalid ${fieldName} "${raw}" rounds to 0ms`)
  }
  return ms
}

export interface RssCliOptions {
  postperchUrl: string
  sourceId: string
  feeds: string[]
  pollIntervalMs?: number
  maxItems: number
  maxContentBytes: number
  fetchTimeoutMs: number
}

export function parseRssCliOptions(
  argv: string[],
  env: NodeJS.ProcessEnv = process.env,
): RssCliOptions {
  const { values } = parseArgs({
    args: argv,
    strict: true,
    options: {
      "postperch-url": { type: "string" },
      "source-id": { type: "string" },
      "feed": { type: "string", multiple: true },
      "once": { type: "boolean", default: false },
      "poll": { type: "string" },
      "max-items": { type: "string" },
      "max-content-bytes": { type: "string" },
      "timeout": { type: "string" },
    },
  })

  if (values.once && values.poll !== undefined) {
    throw new Error("Cannot combine --once and --poll")
  }

  const postperchUrl = values["postperch-url"] ?? env.POSTPERCH_URL
  if (!postperchUrl || postperchUrl.trim().length === 0) {
    throw new Error("Missing required --postperch-url <url> (or POSTPERCH_URL)")
  }

  const sourceId = values["source-id"] ?? env.POSTPERCH_SOURCE_ID
  if (!sourceId || sourceId.trim().length === 0) {
    throw new Error(
      "Missing required --source-id <id> (or POSTPERCH_SOURCE_ID)",
    )
  }

  const envFeeds =
    env.RSS_FEEDS !== undefined
      ? env.RSS_FEEDS.split(",")
          .map((s) => s.trim())
          .filter((s) => s.length > 0)
      : []
  const feeds =
    values.feed !== undefined && values.feed.length > 0 ? values.feed : envFeeds
  if (feeds.length === 0) {
    throw new Error("Missing required --feed <url> (or RSS_FEEDS)")
  }

  const maxItems =
    values["max-items"] !== undefined
      ? Number(values["max-items"])
      : DEFAULT_MAX_ITEMS
  if (!Number.isInteger(maxItems) || maxItems < 1 || maxItems > 200) {
    throw new Error("Invalid --max-items: must be an integer between 1 and 200")
  }

  const maxContentBytes =
    values["max-content-bytes"] !== undefined
      ? Number(values["max-content-bytes"])
      : DEFAULT_MAX_CONTENT_BYTES
  if (!Number.isInteger(maxContentBytes) || maxContentBytes < 64) {
    throw new Error(
      "Invalid --max-content-bytes: must be an integer >= 64 bytes",
    )
  }

  const fetchTimeoutMs = parseDurationMs(values.timeout ?? "15s", "timeout")

  const result: RssCliOptions = {
    postperchUrl,
    sourceId,
    feeds,
    maxItems,
    maxContentBytes,
    fetchTimeoutMs,
  }
  if (values.poll !== undefined) {
    result.pollIntervalMs = parseDurationMs(values.poll, "poll")
  }
  return result
}

async function main(): Promise<void> {
  const options = parseRssCliOptions(process.argv.slice(2))
  const syncer = new RssSourceSyncer({
    postperchUrl: options.postperchUrl,
    sourceId: options.sourceId,
    feeds: options.feeds,
    maxItems: options.maxItems,
    maxContentBytes: options.maxContentBytes,
    fetchTimeoutMs: options.fetchTimeoutMs,
  })

  const stopController = new AbortController()
  let timer: ReturnType<typeof setTimeout> | undefined
  const onSignal = () => {
    stopController.abort()
    if (timer !== undefined) {
      clearTimeout(timer)
      timer = undefined
    }
  }
  process.once("SIGINT", onSignal)
  process.once("SIGTERM", onSignal)

  if (options.pollIntervalMs === undefined) {
    const summary = await syncer.syncOnce(stopController.signal)
    if (summary.errors > 0) {
      process.exitCode = 1
    }
    return
  }

  while (!stopController.signal.aborted) {
    try {
      await syncer.syncOnce(stopController.signal)
    } catch (error) {
      console.error(
        JSON.stringify({
          ts: new Date().toISOString(),
          level: "error",
          event: "poll_cycle_failed",
          source_id: options.sourceId,
          error: error instanceof Error ? error.message : String(error),
        }),
      )
    }
    if (stopController.signal.aborted) {
      break
    }
    await new Promise<void>((resolveWait) => {
      const onAbort = () => {
        if (timer !== undefined) {
          clearTimeout(timer)
          timer = undefined
        }
        resolveWait()
      }
      stopController.signal.addEventListener("abort", onAbort, { once: true })
      timer = setTimeout(() => {
        timer = undefined
        stopController.signal.removeEventListener("abort", onAbort)
        resolveWait()
      }, options.pollIntervalMs)
    })
  }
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
