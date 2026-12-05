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

// Keep stopNodes on body fields so XHTML and mixed text+CDATA preserve exact document order.
const xmlParser = new XMLParser({
  ignoreAttributes: false,
  attributeNamePrefix: "@_",
  textNodeName: "#text",
  trimValues: false,
  processEntities: true,
  parseTagValue: false,
  parseAttributeValue: false,
  stopNodes: [
    "rss.channel.item.description",
    "rss.channel.item.content:encoded",
    "feed.entry.summary",
    "feed.entry.content",
  ],
})

const BLOCK_ELEMENT_NAMES = new Set([
  "p",
  "div",
  "br",
  "li",
  "ul",
  "ol",
  "tr",
  "td",
  "th",
  "h1",
  "h2",
  "h3",
  "h4",
  "h5",
  "h6",
  "blockquote",
  "section",
  "article",
  "header",
  "footer",
  "hr",
  "pre",
])

function sha256Hex(input: string): string {
  return createHash("sha256").update(input, "utf8").digest("hex")
}

function asArray<T>(value: T | T[] | undefined): T[] {
  if (value === undefined) {
    return []
  }
  return Array.isArray(value) ? value : [value]
}

function extractInlineText(value: unknown): string | undefined {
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

function collectXhtmlText(node: unknown, parts: string[]): void {
  if (node === undefined || node === null) {
    return
  }
  if (typeof node === "string") {
    parts.push(node)
    return
  }
  if (typeof node === "number" || typeof node === "boolean") {
    parts.push(String(node))
    return
  }
  if (Array.isArray(node)) {
    for (const item of node) {
      collectXhtmlText(item, parts)
    }
    return
  }
  if (typeof node === "object") {
    const rec = node as Record<string, unknown>
    for (const [key, val] of Object.entries(rec)) {
      if (key.startsWith("@_")) {
        continue
      }
      if (key === "#text") {
        collectXhtmlText(val, parts)
        continue
      }
      const lowerKey = key.toLowerCase()
      if (lowerKey === "script" || lowerKey === "style") {
        continue
      }
      const isBlock = BLOCK_ELEMENT_NAMES.has(lowerKey)
      if (isBlock) {
        parts.push(" ")
      }
      collectXhtmlText(val, parts)
      if (isBlock) {
        parts.push(" ")
      }
    }
  }
}

function unwrapStopNodeRawXml(raw: string): string {
  // Inside fast-xml-parser stopNodes, CDATA markers and XML entities remain raw.
  // Unwrap CDATA verbatim and decode XML entities in non-CDATA segments to preserve exact order.
  const parts: string[] = []
  const cdataRe = /<!\[CDATA\[([\s\S]*?)\]\]>/g
  let lastIndex = 0
  let match: RegExpExecArray | null
  while ((match = cdataRe.exec(raw)) !== null) {
    if (match.index > lastIndex) {
      parts.push(decodeHtmlEntities(raw.slice(lastIndex, match.index)))
    }
    parts.push(match[1] ?? "")
    lastIndex = match.index + match[0].length
  }
  if (lastIndex < raw.length) {
    parts.push(decodeHtmlEntities(raw.slice(lastIndex)))
  }
  return parts.join("")
}

function extractBodyText(value: unknown): string | undefined {
  if (value === undefined || value === null) {
    return undefined
  }
  if (typeof value === "string") {
    return unwrapStopNodeRawXml(value)
  }
  if (typeof value === "object") {
    const rec = value as Record<string, unknown>
    if (typeof rec["#text"] === "string") {
      return unwrapStopNodeRawXml(rec["#text"])
    }
    const parts: string[] = []
    collectXhtmlText(rec, parts)
    const joined = parts.join("")
    return joined.trim().length > 0 ? joined : undefined
  }
  return extractInlineText(value)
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

function resolveHttpUrl(
  raw: string | undefined,
  baseUrl: string,
): string | undefined {
  if (raw === undefined || raw.trim().length === 0) {
    return undefined
  }
  try {
    const parsed = new URL(raw.trim(), baseUrl)
    if (parsed.protocol === "http:" || parsed.protocol === "https:") {
      return parsed.toString()
    }
    return undefined
  } catch {
    return undefined
  }
}

function resolveXmlBase(
  node: Record<string, unknown>,
  parentBase: string,
): string {
  const xmlBase = extractInlineText(node["@_xml:base"])
  if (xmlBase === undefined) {
    return parentBase
  }
  return resolveHttpUrl(xmlBase, parentBase) ?? parentBase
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

function extractAtomLink(
  linksValue: unknown,
  entryBaseUrl: string,
): string | undefined {
  const links = asArray(linksValue)
  let fallback: string | undefined
  for (const link of links) {
    if (typeof link === "string") {
      const url = resolveHttpUrl(link, entryBaseUrl)
      if (url !== undefined) {
        return url
      }
      continue
    }
    if (typeof link === "object" && link !== null) {
      const rec = link as Record<string, unknown>
      const linkBase = resolveXmlBase(rec, entryBaseUrl)
      const href = resolveHttpUrl(extractInlineText(rec["@_href"]), linkBase)
      if (href === undefined) {
        continue
      }
      const rel = extractInlineText(rec["@_rel"])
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
      label =
        extractInlineText(rec["@_term"]) ?? extractInlineText(rec["#text"])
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
    return extractInlineText(rec.name) ?? extractInlineText(rec.email)
  }
  return undefined
}

function selectNewestItems(
  items: ParsedFeedMessage[],
  maxItems: number,
): ParsedFeedMessage[] {
  if (items.length <= maxItems) {
    return items
  }
  const hasAnyDate = items.some((item) => item.occurred_at !== undefined)
  if (!hasAnyDate) {
    return items.slice(0, maxItems)
  }
  // Stable sort newest-first so oldest-first feeds still surface the latest items.
  const indexed = items.map((item, idx) => ({
    item,
    idx,
    ms: item.occurred_at !== undefined ? Date.parse(item.occurred_at) : null,
  }))
  indexed.sort((a, b) => {
    if (a.ms !== null && b.ms !== null && a.ms !== b.ms) {
      return b.ms - a.ms
    }
    if (a.ms !== null && b.ms === null) {
      return -1
    }
    if (a.ms === null && b.ms !== null) {
      return 1
    }
    return a.idx - b.idx
  })
  return indexed.slice(0, maxItems).map((entry) => entry.item)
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
    const rssBase = resolveXmlBase(rss, options.feedUrl)
    const channel =
      typeof rss.channel === "object" && rss.channel !== null
        ? (rss.channel as Record<string, unknown>)
        : undefined
    if (channel === undefined) {
      return []
    }
    const channelBase = resolveXmlBase(channel, rssBase)
    const feedTitle = extractInlineText(channel.title) ?? options.feedUrl
    const items = asArray(channel.item)
    const results: ParsedFeedMessage[] = []

    for (const rawItem of items) {
      if (typeof rawItem !== "object" || rawItem === null) {
        continue
      }
      const item = rawItem as Record<string, unknown>
      const itemBase = resolveXmlBase(item, channelBase)
      const rawTitle = extractBodyText(item.title) ?? "Untitled"
      const title = stripHtmlToPlainText(rawTitle) || "Untitled"
      const link = resolveHttpUrl(extractInlineText(item.link), itemBase)
      const guid = extractInlineText(item.guid)
      const pubDateRaw =
        extractInlineText(item.pubDate) ?? extractInlineText(item["dc:date"])
      const occurredAt = toUtcRfc3339(pubDateRaw)
      const rawBody =
        extractBodyText(item.description) ??
        extractBodyText(item["content:encoded"]) ??
        ""
      const content = truncatePlainTextUtf8(
        stripHtmlToPlainText(rawBody),
        maxContentBytes,
      )
      const author =
        extractAuthor(item.author) ?? extractInlineText(item["dc:creator"])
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
    return selectNewestItems(results, maxItems)
  }

  // Atom 1.0: <feed><entry>...
  if (typeof root.feed === "object" && root.feed !== null) {
    const feed = root.feed as Record<string, unknown>
    const feedBase = resolveXmlBase(feed, options.feedUrl)
    const feedTitle =
      stripHtmlToPlainText(extractBodyText(feed.title) ?? "") || options.feedUrl
    const entries = asArray(feed.entry)
    const results: ParsedFeedMessage[] = []

    for (const rawEntry of entries) {
      if (typeof rawEntry !== "object" || rawEntry === null) {
        continue
      }
      const entry = rawEntry as Record<string, unknown>
      const entryBase = resolveXmlBase(entry, feedBase)
      const rawTitle = extractBodyText(entry.title) ?? "Untitled"
      const title = stripHtmlToPlainText(rawTitle) || "Untitled"
      const link = extractAtomLink(entry.link, entryBase)
      const entryId = extractInlineText(entry.id)
      const publishedRaw =
        extractInlineText(entry.published) ?? extractInlineText(entry.updated)
      const occurredAt = toUtcRfc3339(publishedRaw)
      const rawBody =
        extractBodyText(entry.summary) ?? extractBodyText(entry.content) ?? ""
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
    return selectNewestItems(results, maxItems)
  }

  throw new Error(
    `Unsupported feed XML format from "${options.feedUrl}": expected RSS 2.0 <rss> or Atom 1.0 <feed>`,
  )
}
