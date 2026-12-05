import { createHash } from "node:crypto"
import { XMLParser } from "fast-xml-parser"

export const DEFAULT_MAX_ITEMS = 20
export const DEFAULT_MAX_CONTENT_BYTES = 2048

export interface ParsedFeedMessage {
  external_id: string
  kind: "rss.item" | "atom.entry"
  title: string
  content: string
  content_type: "text/plain"
  occurred_at?: string
  original_url?: string
  metadata: Record<string, unknown>
}

export interface ParseFeedOptions {
  feedUrl: string
  maxItems?: number
  maxContentBytes?: number
}

const xmlParser = new XMLParser({
  ignoreAttributes: false,
  attributeNamePrefix: "@_",
  textNodeName: "#text",
  trimValues: true,
  processEntities: true,
  parseTagValue: false,
  parseAttributeValue: false,
})

function sha256Hex(input: string): string {
  return createHash("sha256").update(input, "utf8").digest("hex")
}

function asArray<T>(value: T | T[] | undefined): T[] {
  if (value === undefined) {
    return []
  }
  return Array.isArray(value) ? value : [value]
}

function extractText(value: unknown): string | undefined {
  if (typeof value === "string") {
    const trimmed = value.trim()
    return trimmed.length > 0 ? trimmed : undefined
  }
  if (typeof value === "number" || typeof value === "boolean") {
    return String(value)
  }
  if (typeof value === "object" && value !== null) {
    const rec = value as Record<string, unknown>
    if (typeof rec["#text"] === "string") {
      const trimmed = rec["#text"].trim()
      return trimmed.length > 0 ? trimmed : undefined
    }
  }
  return undefined
}

function decodeHtmlEntities(input: string): string {
  return input
    .replace(/&nbsp;/gi, " ")
    .replace(/&amp;/gi, "&")
    .replace(/&lt;/gi, "<")
    .replace(/&gt;/gi, ">")
    .replace(/&quot;/gi, '"')
    .replace(/&#39;|&apos;/gi, "'")
    .replace(/&#(\d+);/g, (_m, dec: string) => {
      const code = Number(dec)
      return Number.isInteger(code) && code >= 0 && code <= 0x10ffff
        ? String.fromCodePoint(code)
        : ""
    })
    .replace(/&#x([0-9a-f]+);/gi, (_m, hex: string) => {
      const code = Number.parseInt(hex, 16)
      return Number.isInteger(code) && code >= 0 && code <= 0x10ffff
        ? String.fromCodePoint(code)
        : ""
    })
}

export function stripHtmlToPlainText(raw: string): string {
  const withoutScripts = raw
    .replace(/<script\b[^>]*>[\s\S]*?<\/script>/gi, " ")
    .replace(/<style\b[^>]*>[\s\S]*?<\/style>/gi, " ")
  const withBlockSpaces = withoutScripts.replace(
    /<\/?(?:p|div|br|li|ul|ol|tr|td|th|h[1-6]|blockquote|section|article|header|footer|hr|pre)\b[^>]*>/gi,
    " ",
  )
  const withoutTags = withBlockSpaces.replace(/<[^>]+>/g, "")
  return decodeHtmlEntities(withoutTags).replace(/\s+/g, " ").trim()
}

export function truncatePlainTextUtf8(input: string, maxBytes: number): string {
  const buf = Buffer.from(input, "utf8")
  if (buf.byteLength <= maxBytes) {
    return input
  }
  const suffix = "..."
  const suffixBytes = Buffer.byteLength(suffix, "utf8")
  if (maxBytes <= suffixBytes) {
    return suffix.slice(0, maxBytes)
  }
  const sliced = buf
    .subarray(0, maxBytes - suffixBytes)
    .toString("utf8")
    .replace(/\uFFFD+$/, "")
    .trimEnd()
  return `${sliced}${suffix}`
}

function toHttpUrl(raw: string | undefined): string | undefined {
  if (raw === undefined) {
    return undefined
  }
  try {
    const parsed = new URL(raw)
    if (parsed.protocol === "http:" || parsed.protocol === "https:") {
      return parsed.toString()
    }
    return undefined
  } catch {
    return undefined
  }
}

function toUtcRfc3339(raw: string | undefined): string | undefined {
  if (raw === undefined) {
    return undefined
  }
  const ms = Date.parse(raw)
  if (Number.isNaN(ms)) {
    return undefined
  }
  return new Date(ms).toISOString()
}

export function buildNamespacedExternalId(
  feedUrl: string,
  candidateId: string | undefined,
  fallbackTitle: string,
  fallbackPublished: string | undefined,
): string {
  const namespace = sha256Hex(feedUrl).slice(0, 12)
  const localId =
    candidateId !== undefined && candidateId.trim().length > 0
      ? candidateId.trim()
      : sha256Hex(`${fallbackTitle}|${fallbackPublished ?? ""}`).slice(0, 16)
  return `${namespace}:${localId}`
}

function extractAtomLink(linksValue: unknown): string | undefined {
  const links = asArray(linksValue)
  let fallback: string | undefined
  for (const link of links) {
    if (typeof link === "string") {
      const url = toHttpUrl(link)
      if (url !== undefined) {
        return url
      }
      continue
    }
    if (typeof link === "object" && link !== null) {
      const rec = link as Record<string, unknown>
      const href = toHttpUrl(extractText(rec["@_href"]))
      if (href === undefined) {
        continue
      }
      const rel = extractText(rec["@_rel"])
      if (rel === undefined || rel === "alternate") {
        return href
      }
      fallback ??= href
    }
  }
  return fallback
}

function extractCategories(value: unknown): string[] {
  const result: string[] = []
  const seen = new Set<string>()
  for (const item of asArray(value)) {
    let label: string | undefined
    if (typeof item === "string") {
      label = item.trim()
    } else if (typeof item === "object" && item !== null) {
      const rec = item as Record<string, unknown>
      label = extractText(rec["@_term"]) ?? extractText(rec["#text"])
    }
    if (label !== undefined && label.length > 0 && !seen.has(label)) {
      seen.add(label)
      result.push(label)
    }
  }
  return result
}

function extractAuthor(value: unknown): string | undefined {
  const first = asArray(value)[0]
  if (first === undefined) {
    return undefined
  }
  if (typeof first === "string") {
    return first.trim() || undefined
  }
  if (typeof first === "object" && first !== null) {
    const rec = first as Record<string, unknown>
    return extractText(rec.name) ?? extractText(rec.email)
  }
  return undefined
}

export function parseFeedXml(
  xml: string,
  options: ParseFeedOptions,
): ParsedFeedMessage[] {
  const maxItems = options.maxItems ?? DEFAULT_MAX_ITEMS
  const maxContentBytes = options.maxContentBytes ?? DEFAULT_MAX_CONTENT_BYTES

  const parsed: unknown = xmlParser.parse(xml)
  if (typeof parsed !== "object" || parsed === null) {
    throw new Error(`Feed "${options.feedUrl}" did not parse into XML object`)
  }
  const root = parsed as Record<string, unknown>

  // RSS 2.0: <rss><channel><item>...
  if (typeof root.rss === "object" && root.rss !== null) {
    const rss = root.rss as Record<string, unknown>
    const channel =
      typeof rss.channel === "object" && rss.channel !== null
        ? (rss.channel as Record<string, unknown>)
        : undefined
    if (channel === undefined) {
      return []
    }
    const feedTitle = extractText(channel.title) ?? options.feedUrl
    const items = asArray(channel.item).slice(0, maxItems)
    const results: ParsedFeedMessage[] = []

    for (const rawItem of items) {
      if (typeof rawItem !== "object" || rawItem === null) {
        continue
      }
      const item = rawItem as Record<string, unknown>
      const rawTitle = extractText(item.title) ?? "Untitled"
      const title = stripHtmlToPlainText(rawTitle) || "Untitled"
      const link = toHttpUrl(extractText(item.link))
      const guid = extractText(item.guid)
      const pubDateRaw =
        extractText(item.pubDate) ?? extractText(item["dc:date"])
      const occurredAt = toUtcRfc3339(pubDateRaw)
      const rawBody =
        extractText(item.description) ??
        extractText(item["content:encoded"]) ??
        ""
      const content = truncatePlainTextUtf8(
        stripHtmlToPlainText(rawBody),
        maxContentBytes,
      )
      const author =
        extractAuthor(item.author) ?? extractText(item["dc:creator"])
      const categories = extractCategories(item.category)

      const metadata: Record<string, unknown> = {
        feed_url: options.feedUrl,
        feed_title: feedTitle,
      }
      if (author !== undefined) {
        metadata.author = author
      }
      if (categories.length > 0) {
        metadata.categories = categories
      }

      const msg: ParsedFeedMessage = {
        external_id: buildNamespacedExternalId(
          options.feedUrl,
          guid ?? link,
          title,
          pubDateRaw,
        ),
        kind: "rss.item",
        title,
        content,
        content_type: "text/plain",
        metadata,
      }
      if (occurredAt !== undefined) {
        msg.occurred_at = occurredAt
      }
      if (link !== undefined) {
        msg.original_url = link
      }
      results.push(msg)
    }
    return results
  }

  // Atom 1.0: <feed><entry>...
  if (typeof root.feed === "object" && root.feed !== null) {
    const feed = root.feed as Record<string, unknown>
    const feedTitle = extractText(feed.title) ?? options.feedUrl
    const entries = asArray(feed.entry).slice(0, maxItems)
    const results: ParsedFeedMessage[] = []

    for (const rawEntry of entries) {
      if (typeof rawEntry !== "object" || rawEntry === null) {
        continue
      }
      const entry = rawEntry as Record<string, unknown>
      const rawTitle = extractText(entry.title) ?? "Untitled"
      const title = stripHtmlToPlainText(rawTitle) || "Untitled"
      const link = extractAtomLink(entry.link)
      const entryId = extractText(entry.id)
      const publishedRaw =
        extractText(entry.published) ?? extractText(entry.updated)
      const occurredAt = toUtcRfc3339(publishedRaw)
      const rawBody =
        extractText(entry.summary) ?? extractText(entry.content) ?? ""
      const content = truncatePlainTextUtf8(
        stripHtmlToPlainText(rawBody),
        maxContentBytes,
      )
      const author = extractAuthor(entry.author)
      const categories = extractCategories(entry.category)

      const metadata: Record<string, unknown> = {
        feed_url: options.feedUrl,
        feed_title: feedTitle,
      }
      if (author !== undefined) {
        metadata.author = author
      }
      if (categories.length > 0) {
        metadata.categories = categories
      }

      const msg: ParsedFeedMessage = {
        external_id: buildNamespacedExternalId(
          options.feedUrl,
          entryId ?? link,
          title,
          publishedRaw,
        ),
        kind: "atom.entry",
        title,
        content,
        content_type: "text/plain",
        metadata,
      }
      if (occurredAt !== undefined) {
        msg.occurred_at = occurredAt
      }
      if (link !== undefined) {
        msg.original_url = link
      }
      results.push(msg)
    }
    return results
  }

  throw new Error(
    `Unsupported feed XML format from "${options.feedUrl}": expected RSS 2.0 <rss> or Atom 1.0 <feed>`,
  )
}
