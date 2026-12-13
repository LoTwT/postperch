import { readFileSync } from "node:fs"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import {
  DEFAULT_MAX_CONTENT_BYTES,
  DEFAULT_MAX_ITEMS,
  parseFeedXml,
} from "./parser.js"

export const DEFAULT_MAX_RESPONSE_BYTES = 5 * 1024 * 1024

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

const RSS_SOURCE_VERSION = readPackageVersion()

export interface RssLogRecord {
  level: "info" | "warn" | "error"
  event: string
  [key: string]: unknown
}

export type RssLogger = (record: RssLogRecord) => void

export interface RssSyncerOptions {
  postperchUrl: string
  sourceId: string
  feeds: string[]
  maxItems?: number
  maxContentBytes?: number
  maxResponseBytes?: number
  fetchTimeoutMs?: number
  fetchImpl?: typeof fetch
  logger?: RssLogger
}

export interface RssSyncSummary {
  feedsChecked: number
  skippedNotModified: number
  created: number
  deduplicated: number
  errors: number
}

interface FeedHttpValidators {
  etag?: string
  lastModified?: string
}

function defaultLogger(record: RssLogRecord): void {
  console.error(JSON.stringify({ ts: new Date().toISOString(), ...record }))
}

function extractCharset(contentType: string | null): string {
  if (contentType === null) {
    return "utf-8"
  }
  const match = /charset\s*=\s*"?([a-zA-Z0-9._-]+)"?/i.exec(contentType)
  return match?.[1] ?? "utf-8"
}

function decodeTextWithCharset(bytes: Uint8Array, charset: string): string {
  try {
    return new TextDecoder(charset).decode(bytes)
  } catch {
    return new TextDecoder("utf-8").decode(bytes)
  }
}

async function readBoundedResponseText(
  response: Response,
  maxBytes: number,
): Promise<string> {
  const charset = extractCharset(response.headers.get("content-type"))
  if (response.body === null) {
    return ""
  }
  const reader = response.body.getReader()
  const chunks: Uint8Array[] = []
  let total = 0
  try {
    for (;;) {
      const { done, value } = await reader.read()
      if (done) {
        break
      }
      if (value !== undefined && value.byteLength > 0) {
        total += value.byteLength
        if (total > maxBytes) {
          throw new Error(
            `Feed response exceeded max size of ${maxBytes} bytes`,
          )
        }
        chunks.push(value)
      }
    }
  } finally {
    await reader.cancel().catch(() => {})
  }
  return decodeTextWithCharset(Buffer.concat(chunks), charset)
}

export class RssSourceSyncer {
  private readonly postperchUrl: URL
  private readonly sourceId: string
  private readonly feeds: string[]
  private readonly maxItems: number
  private readonly maxContentBytes: number
  private readonly maxResponseBytes: number
  private readonly fetchTimeoutMs: number
  private readonly fetchImpl: typeof fetch
  private readonly logger: RssLogger
  // Strictly in-memory conditional GET cache; core deduplication on (source_id, external_id) keeps restarts stateless.
  private readonly validators = new Map<string, FeedHttpValidators>()

  constructor(options: RssSyncerOptions) {
    let parsedUrl: URL
    try {
      parsedUrl = new URL(options.postperchUrl)
    } catch {
      throw new Error(`Invalid postperchUrl "${options.postperchUrl}"`)
    }
    if (parsedUrl.protocol !== "http:" && parsedUrl.protocol !== "https:") {
      throw new Error(
        `Invalid postperchUrl "${options.postperchUrl}": expected http or https`,
      )
    }
    if (options.sourceId.trim().length === 0) {
      throw new Error("Invalid sourceId: must be a non-empty string")
    }
    if (options.feeds.length === 0) {
      throw new Error("At least one --feed URL is required")
    }
    for (const feedUrl of options.feeds) {
      const parsedFeed = new URL(feedUrl)
      if (parsedFeed.protocol !== "http:" && parsedFeed.protocol !== "https:") {
        throw new Error(`Invalid feed URL "${feedUrl}": expected http or https`)
      }
    }

    this.postperchUrl = parsedUrl
    this.sourceId = options.sourceId
    this.feeds = [...options.feeds]
    this.maxItems = options.maxItems ?? DEFAULT_MAX_ITEMS
    this.maxContentBytes = options.maxContentBytes ?? DEFAULT_MAX_CONTENT_BYTES
    this.maxResponseBytes =
      options.maxResponseBytes ?? DEFAULT_MAX_RESPONSE_BYTES
    this.fetchTimeoutMs = options.fetchTimeoutMs ?? 15_000
    this.fetchImpl = options.fetchImpl ?? fetch
    this.logger = options.logger ?? defaultLogger
  }

  async syncOnce(signal?: AbortSignal): Promise<RssSyncSummary> {
    const summary: RssSyncSummary = {
      feedsChecked: this.feeds.length,
      skippedNotModified: 0,
      created: 0,
      deduplicated: 0,
      errors: 0,
    }

    if (signal?.aborted) {
      return summary
    }

    const client = new Client({
      name: "postperch-rss-source",
      version: RSS_SOURCE_VERSION,
    })
    const transport = new StreamableHTTPClientTransport(this.postperchUrl)

    try {
      try {
        await client.connect(transport)
      } catch (error) {
        summary.errors += 1
        this.logger({
          level: "error",
          event: "gateway_connect_error",
          source_id: this.sourceId,
          error: error instanceof Error ? error.message : String(error),
        })
        return summary
      }

      for (const feedUrl of this.feeds) {
        if (signal?.aborted) {
          break
        }
        try {
          const cached = this.validators.get(feedUrl)
          const headers: Record<string, string> = {
            "Accept":
              "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.1",
            "User-Agent": `PostPerch-RSS-Source/${RSS_SOURCE_VERSION}`,
          }
          if (cached?.etag !== undefined) {
            headers["If-None-Match"] = cached.etag
          }
          if (cached?.lastModified !== undefined) {
            headers["If-Modified-Since"] = cached.lastModified
          }

          const fetchSignal =
            signal !== undefined
              ? AbortSignal.any([
                  signal,
                  AbortSignal.timeout(this.fetchTimeoutMs),
                ])
              : AbortSignal.timeout(this.fetchTimeoutMs)

          const response = await this.fetchImpl(feedUrl, {
            method: "GET",
            headers,
            signal: fetchSignal,
          })

          if (response.status === 304) {
            summary.skippedNotModified += 1
            this.logger({
              level: "info",
              event: "feed_not_modified",
              source_id: this.sourceId,
              feed_url: feedUrl,
            })
            continue
          }

          if (!response.ok) {
            throw new Error(`HTTP ${response.status} fetching feed`)
          }

          const xml = await readBoundedResponseText(
            response,
            this.maxResponseBytes,
          )
          const documentBaseUrl =
            response.url.length > 0 ? response.url : feedUrl
          const items = parseFeedXml(xml, {
            feedUrl,
            documentBaseUrl,
            maxItems: this.maxItems,
            maxContentBytes: this.maxContentBytes,
          })

          let feedItemErrors = 0
          for (const item of items) {
            if (signal?.aborted) {
              feedItemErrors += 1
              break
            }
            const args: Record<string, unknown> = {
              source_id: this.sourceId,
              external_id: item.external_id,
              kind: item.kind,
              title: item.title,
              content: item.content,
              content_type: item.content_type,
              metadata: item.metadata,
            }
            if (item.occurred_at !== undefined) {
              args.occurred_at = item.occurred_at
            }
            if (item.original_url !== undefined) {
              args.original_url = item.original_url
            }

            try {
              const res = await client.callTool({
                name: "message_create",
                arguments: args,
              })
              const contentList = Array.isArray(res.content) ? res.content : []
              const first = contentList[0] as
                | { type?: string; text?: string }
                | undefined
              const payload: unknown =
                res.structuredContent ??
                (first?.type === "text" && typeof first.text === "string"
                  ? JSON.parse(first.text)
                  : undefined)

              if (res.isError) {
                throw new Error(
                  `message_create failed for "${item.external_id}": ${JSON.stringify(payload)}`,
                )
              }
              const parsed = payload as { deduplicated?: boolean }
              if (parsed.deduplicated) {
                summary.deduplicated += 1
              } else {
                summary.created += 1
              }
            } catch (itemError) {
              feedItemErrors += 1
              summary.errors += 1
              this.logger({
                level: "error",
                event: "item_ingest_error",
                source_id: this.sourceId,
                feed_url: feedUrl,
                external_id: item.external_id,
                error:
                  itemError instanceof Error
                    ? itemError.message
                    : String(itemError),
              })
            }
          }

          // Commit ETag/Last-Modified only after the entire feed parsed and ingested with zero errors.
          if (feedItemErrors === 0) {
            const nextValidators: FeedHttpValidators = {}
            const etag = response.headers.get("etag")
            const lastModified = response.headers.get("last-modified")
            if (etag !== null && etag.length > 0) {
              nextValidators.etag = etag
            }
            if (lastModified !== null && lastModified.length > 0) {
              nextValidators.lastModified = lastModified
            }
            if (
              nextValidators.etag !== undefined ||
              nextValidators.lastModified !== undefined
            ) {
              this.validators.set(feedUrl, nextValidators)
            } else {
              this.validators.delete(feedUrl)
            }
          }
        } catch (error) {
          summary.errors += 1
          this.logger({
            level: "error",
            event: "feed_sync_error",
            source_id: this.sourceId,
            feed_url: feedUrl,
            error: error instanceof Error ? error.message : String(error),
          })
        }
      }
    } finally {
      try {
        await transport.terminateSession()
      } catch {
        // Best-effort session cleanup.
      }
      await Promise.allSettled([client.close(), transport.close()])
    }

    this.logger({
      level: "info",
      event: "sync_completed",
      source_id: this.sourceId,
      ...summary,
    })
    return summary
  }
}
