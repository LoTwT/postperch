import { createHash } from "node:crypto"
import { XMLParser } from "fast-xml-parser"

export const DEFAULT_MAX_ITEMS = 20
export const DEFAULT_MAX_CONTENT_BYTES = 2048

const ATOM_NS = "http://www.w3.org/2005/Atom"
const RSS_CONTENT_NS = "http://purl.org/rss/1.0/modules/content/"
const DC_NS = "http://purl.org/dc/elements/1.1/"

const XHTML_SKIP_TAGS = new Set(["script", "style"])
const XHTML_BLOCK_TAGS = new Set([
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
  documentBaseUrl?: string
  maxItems?: number
  maxContentBytes?: number
}

type OrderedXmlNode = Record<string, unknown>

interface NamespaceScope {
  readonly defaultNs: string
  readonly prefixes: ReadonlyMap<string, string>
}

interface XmlElement {
  readonly tagName: string
  readonly prefix: string | undefined
  readonly localName: string
  readonly namespaceUri: string | undefined
  readonly attrs: ReadonlyMap<string, string>
  readonly children: OrderedXmlNode[]
  readonly scope: NamespaceScope
}

const ROOT_NAMESPACE_SCOPE: NamespaceScope = {
  defaultNs: "",
  prefixes: new Map(),
}

// Parse in document order with fast-xml-parser's native entity processing
// (including bounded internal DOCTYPE entities) and intact CDATA so XML
// namespace scoping, XHTML/XML subtrees, single-pass entity decoding, and
// legacy explicit-ID deduplication work without global prefix stripping.
const xmlParser = new XMLParser({
  preserveOrder: true,
  ignoreAttributes: false,
  attributeNamePrefix: "@_",
  textNodeName: "#text",
  cdataPropName: "#cdata",
  trimValues: false,
  processEntities: true,
  parseTagValue: false,
  parseAttributeValue: false,
})

function sha256Hex(input: string): string {
  return createHash("sha256").update(input, "utf8").digest("hex")
}

function decodeHtmlEntities(input: string): string {
  return input.replace(
    /&(?:(nbsp|amp|lt|gt|quot|apos)|#(\d+)|#x([0-9a-f]+));/gi,
    (match, named?: string, dec?: string, hex?: string) => {
      if (named !== undefined) {
        switch (named.toLowerCase()) {
          case "amp":
            return "&"
          case "lt":
            return "<"
          case "gt":
            return ">"
          case "quot":
            return '"'
          case "apos":
            return "'"
          case "nbsp":
            return " "
          default:
            return match
        }
      }
      if (dec !== undefined) {
        const code = Number(dec)
        return Number.isInteger(code) && code >= 0 && code <= 0x10ffff
          ? String.fromCodePoint(code)
          : ""
      }
      if (hex !== undefined) {
        const code = Number.parseInt(hex, 16)
        return Number.isInteger(code) && code >= 0 && code <= 0x10ffff
          ? String.fromCodePoint(code)
          : ""
      }
      return match
    },
  )
}

function escapeXmlText(value: string): string {
  return value
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
}

function escapeXmlAttr(value: string): string {
  return escapeXmlText(value).replace(/"/g, "&quot;")
}

function parseAttributes(rawAttrs: unknown): Map<string, string> {
  const attrs = new Map<string, string>()
  if (typeof rawAttrs !== "object" || rawAttrs === null) {
    return attrs
  }
  for (const [key, value] of Object.entries(
    rawAttrs as Record<string, unknown>,
  )) {
    if (!key.startsWith("@_")) {
      continue
    }
    if (typeof value === "string") {
      attrs.set(key.slice(2), value)
    }
  }
  return attrs
}

function extendNamespaceScope(
  parentScope: NamespaceScope,
  attrs: ReadonlyMap<string, string>,
): NamespaceScope {
  let defaultNs = parentScope.defaultNs
  let prefixes: Map<string, string> | undefined
  let changed = false

  for (const [key, rawValue] of attrs) {
    if (key === "xmlns") {
      defaultNs = rawValue.trim()
      changed = true
    } else if (key.startsWith("xmlns:") && key.length > 6) {
      prefixes ??= new Map(parentScope.prefixes)
      const prefix = key.slice(6)
      const uri = rawValue.trim()
      if (uri.length > 0) {
        prefixes.set(prefix, uri)
      } else {
        prefixes.delete(prefix)
      }
      changed = true
    }
  }

  if (!changed) {
    return parentScope
  }
  return {
    defaultNs,
    prefixes: prefixes ?? parentScope.prefixes,
  }
}

function toXmlElement(
  node: OrderedXmlNode,
  parentScope: NamespaceScope,
): XmlElement | undefined {
  for (const [key, value] of Object.entries(node)) {
    if (
      key === ":@" ||
      key === "#text" ||
      key === "#cdata" ||
      key === "#comment" ||
      key.startsWith("?") ||
      key.startsWith("!")
    ) {
      continue
    }
    if (!Array.isArray(value)) {
      continue
    }
    const attrs = parseAttributes(node[":@"])
    const scope = extendNamespaceScope(parentScope, attrs)
    const colonIdx = key.indexOf(":")
    let prefix: string | undefined
    let localName: string
    let namespaceUri: string | undefined
    if (colonIdx > 0) {
      prefix = key.slice(0, colonIdx)
      localName = key.slice(colonIdx + 1)
      namespaceUri = scope.prefixes.get(prefix)
    } else {
      prefix = undefined
      localName = key
      namespaceUri = scope.defaultNs
    }
    return {
      tagName: key,
      prefix,
      localName,
      namespaceUri,
      attrs,
      children: value as OrderedXmlNode[],
      scope,
    }
  }
  return undefined
}

function getChildElements(el: XmlElement): XmlElement[] {
  const result: XmlElement[] = []
  for (const node of el.children) {
    const child = toXmlElement(node, el.scope)
    if (child !== undefined) {
      result.push(child)
    }
  }
  return result
}

function getAttr(el: XmlElement, name: string): string | undefined {
  const value = el.attrs.get(name)
  if (value === undefined) {
    return undefined
  }
  const trimmed = value.trim()
  return trimmed.length > 0 ? trimmed : undefined
}

function isRssElement(
  el: XmlElement,
  localName: string,
  rssDefaultNs = "",
): boolean {
  return (
    el.prefix === undefined &&
    el.localName === localName &&
    el.namespaceUri === rssDefaultNs
  )
}

function isContentEncodedElement(el: XmlElement): boolean {
  return (
    (el.namespaceUri === RSS_CONTENT_NS && el.localName === "encoded") ||
    el.tagName === "content:encoded"
  )
}

function isDublinCoreElement(el: XmlElement, localName: string): boolean {
  return (
    (el.namespaceUri === DC_NS && el.localName === localName) ||
    el.tagName === `dc:${localName}`
  )
}

function isAtomElement(
  el: XmlElement,
  localName: string,
  allowUnnamespaced: boolean,
): boolean {
  if (el.localName !== localName) {
    return false
  }
  if (el.namespaceUri === ATOM_NS) {
    return true
  }
  return allowUnnamespaced && el.prefix === undefined && el.namespaceUri === ""
}

function extractCdataText(cdataNodes: unknown): string {
  if (!Array.isArray(cdataNodes)) {
    return ""
  }
  const parts: string[] = []
  for (const node of cdataNodes) {
    if (
      typeof node === "object" &&
      node !== null &&
      typeof (node as OrderedXmlNode)["#text"] === "string"
    ) {
      parts.push((node as OrderedXmlNode)["#text"] as string)
    }
  }
  return parts.join("")
}

function extractTextAndCdata(nodes: OrderedXmlNode[]): string {
  const parts: string[] = []
  for (const node of nodes) {
    if (typeof node["#text"] === "string") {
      parts.push(node["#text"])
    } else if (node["#cdata"] !== undefined) {
      parts.push(extractCdataText(node["#cdata"]))
    }
  }
  return parts.join("")
}

function extractTrimmedText(el: XmlElement | undefined): string | undefined {
  if (el === undefined) {
    return undefined
  }
  const trimmed = extractTextAndCdata(el.children).trim()
  return trimmed.length > 0 ? trimmed : undefined
}

function extractPlainText(el: XmlElement | undefined): string | undefined {
  if (el === undefined) {
    return undefined
  }
  const normalized = extractTextAndCdata(el.children)
    .replace(/\s+/g, " ")
    .trim()
  return normalized.length > 0 ? normalized : undefined
}

function stripHtmlMarkup(raw: string): string {
  const withoutScripts = raw
    .replace(/<((?:[a-zA-Z_][\w.-]*:)?script)\b[^>]*>[\s\S]*?<\/\1\s*>/gi, " ")
    .replace(/<((?:[a-zA-Z_][\w.-]*:)?style)\b[^>]*>[\s\S]*?<\/\1\s*>/gi, " ")
  const withBlockSpaces = withoutScripts.replace(
    /<\/?(?:[a-zA-Z_][\w.-]*:)?(?:p|div|br|li|ul|ol|tr|td|th|h[1-6]|blockquote|section|article|header|footer|hr|pre)\b[^>]*>/gi,
    " ",
  )
  const withoutTags = withBlockSpaces.replace(/<[^>]+>/g, "")
  return decodeHtmlEntities(withoutTags)
}

export function stripHtmlToPlainText(raw: string): string {
  return stripHtmlMarkup(raw).replace(/\s+/g, " ").trim()
}

function collectXhtmlText(
  nodes: OrderedXmlNode[],
  scope: NamespaceScope,
  parts: string[],
): void {
  for (const node of nodes) {
    if (typeof node["#text"] === "string") {
      parts.push(node["#text"])
      continue
    }
    if (node["#cdata"] !== undefined) {
      parts.push(extractCdataText(node["#cdata"]))
      continue
    }
    const child = toXmlElement(node, scope)
    if (child === undefined) {
      continue
    }
    const localLower = child.localName.toLowerCase()
    if (XHTML_SKIP_TAGS.has(localLower)) {
      parts.push(" ")
      continue
    }
    const isBlock = XHTML_BLOCK_TAGS.has(localLower)
    if (isBlock) {
      parts.push(" ")
    }
    collectXhtmlText(child.children, child.scope, parts)
    if (isBlock) {
      parts.push(" ")
    }
  }
}

function extractXhtmlPlainText(el: XmlElement): string | undefined {
  const parts: string[] = []
  collectXhtmlText(el.children, el.scope, parts)
  const plain = parts.join("").replace(/\s+/g, " ").trim()
  return plain.length > 0 ? plain : undefined
}

function serializeOrderedXmlNodes(
  nodes: OrderedXmlNode[],
  scope: NamespaceScope,
): string {
  const parts: string[] = []
  for (const node of nodes) {
    if (typeof node["#text"] === "string") {
      parts.push(escapeXmlText(node["#text"]))
      continue
    }
    if (node["#cdata"] !== undefined) {
      parts.push(`<![CDATA[${extractCdataText(node["#cdata"])}]]>`)
      continue
    }
    const child = toXmlElement(node, scope)
    if (child === undefined) {
      continue
    }
    let attrStr = ""
    for (const [name, value] of child.attrs) {
      attrStr += ` ${name}="${escapeXmlAttr(value)}"`
    }
    if (child.children.length === 0) {
      parts.push(`<${child.tagName}${attrStr}/>`)
    } else {
      const inner = serializeOrderedXmlNodes(child.children, child.scope)
      parts.push(`<${child.tagName}${attrStr}>${inner}</${child.tagName}>`)
    }
  }
  return parts.join("")
}

function collectHtmlConstructNodes(
  nodes: OrderedXmlNode[],
  scope: NamespaceScope,
  parts: string[],
): void {
  for (const node of nodes) {
    if (typeof node["#text"] === "string") {
      parts.push(stripHtmlMarkup(node["#text"]))
      continue
    }
    if (node["#cdata"] !== undefined) {
      parts.push(stripHtmlMarkup(extractCdataText(node["#cdata"])))
      continue
    }
    const child = toXmlElement(node, scope)
    if (child === undefined) {
      continue
    }
    const localLower = child.localName.toLowerCase()
    if (XHTML_SKIP_TAGS.has(localLower)) {
      parts.push(" ")
      continue
    }
    const isBlock = XHTML_BLOCK_TAGS.has(localLower)
    if (isBlock) {
      parts.push(" ")
    }
    collectHtmlConstructNodes(child.children, child.scope, parts)
    if (isBlock) {
      parts.push(" ")
    }
  }
}

function extractHtmlConstructText(
  el: XmlElement | undefined,
): string | undefined {
  if (el === undefined) {
    return undefined
  }
  const hasChildElements = el.children.some(
    (node) => toXmlElement(node, el.scope) !== undefined,
  )
  if (!hasChildElements) {
    const plain = stripHtmlToPlainText(extractTextAndCdata(el.children))
    return plain.length > 0 ? plain : undefined
  }
  const parts: string[] = []
  collectHtmlConstructNodes(el.children, el.scope, parts)
  const plain = parts.join("").replace(/\s+/g, " ").trim()
  return plain.length > 0 ? plain : undefined
}

function extractAtomTextConstruct(
  el: XmlElement | undefined,
): string | undefined {
  if (el === undefined) {
    return undefined
  }
  const mediaType = getAttr(el, "type")?.split(";")[0]?.trim().toLowerCase()
  if (mediaType === "xhtml" || mediaType === "application/xhtml+xml") {
    return extractXhtmlPlainText(el)
  }
  if (mediaType === "html" || mediaType === "text/html") {
    return extractHtmlConstructText(el)
  }
  const hasChildElements = el.children.some(
    (node) => toXmlElement(node, el.scope) !== undefined,
  )
  if (hasChildElements) {
    const serialized = serializeOrderedXmlNodes(el.children, el.scope)
      .replace(/\s+/g, " ")
      .trim()
    return serialized.length > 0 ? serialized : undefined
  }
  // Atom default type is "text" (plain text): preserve XML-decoded text / CDATA without stripping `<...>`.
  return extractPlainText(el)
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

function resolveXmlBase(el: XmlElement, parentBase: string): string {
  const xmlBase = getAttr(el, "xml:base")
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
  linkElements: XmlElement[],
  entryBaseUrl: string,
): string | undefined {
  let fallback: string | undefined
  for (const linkEl of linkElements) {
    const linkBase = resolveXmlBase(linkEl, entryBaseUrl)
    const rawHref = getAttr(linkEl, "href") ?? extractTrimmedText(linkEl)
    const href = resolveHttpUrl(rawHref, linkBase)
    if (href === undefined) {
      continue
    }
    const rel = getAttr(linkEl, "rel")
    if (rel === undefined || rel === "alternate") {
      return href
    }
    fallback ??= href
  }
  return fallback
}

function extractCategories(elements: XmlElement[]): string[] {
  const result: string[] = []
  const seen = new Set<string>()
  for (const el of elements) {
    const label = getAttr(el, "term") ?? extractTrimmedText(el)
    if (label !== undefined && label.length > 0 && !seen.has(label)) {
      seen.add(label)
      result.push(label)
    }
  }
  return result
}

function extractRssAuthor(
  itemChildren: XmlElement[],
  rssDefaultNs: string,
): string | undefined {
  for (const el of itemChildren) {
    if (!isRssElement(el, "author", rssDefaultNs)) {
      continue
    }
    const authorChildren = getChildElements(el)
    const nameEl = authorChildren.find((child) =>
      isRssElement(child, "name", rssDefaultNs),
    )
    const emailEl = authorChildren.find((child) =>
      isRssElement(child, "email", rssDefaultNs),
    )
    const resolved =
      extractTrimmedText(nameEl) ??
      extractTrimmedText(emailEl) ??
      extractTrimmedText(el)
    if (resolved !== undefined) {
      return resolved
    }
  }
  const dcCreator = itemChildren.find((el) =>
    isDublinCoreElement(el, "creator"),
  )
  return extractTrimmedText(dcCreator)
}

function extractAtomAuthor(
  entryChildren: XmlElement[],
  allowUnnamespaced: boolean,
): string | undefined {
  for (const el of entryChildren) {
    if (!isAtomElement(el, "author", allowUnnamespaced)) {
      continue
    }
    const authorChildren = getChildElements(el)
    const nameEl = authorChildren.find((child) =>
      isAtomElement(child, "name", allowUnnamespaced),
    )
    const emailEl = authorChildren.find((child) =>
      isAtomElement(child, "email", allowUnnamespaced),
    )
    const resolved =
      extractTrimmedText(nameEl) ??
      extractTrimmedText(emailEl) ??
      extractTrimmedText(el)
    if (resolved !== undefined) {
      return resolved
    }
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
  const initialBaseUrl = options.documentBaseUrl ?? options.feedUrl

  const parsed: unknown = xmlParser.parse(xml)
  if (!Array.isArray(parsed)) {
    throw new Error(`Feed "${options.feedUrl}" did not parse into XML object`)
  }

  let rootEl: XmlElement | undefined
  for (const node of parsed) {
    if (typeof node === "object" && node !== null) {
      const candidate = toXmlElement(
        node as OrderedXmlNode,
        ROOT_NAMESPACE_SCOPE,
      )
      if (candidate !== undefined) {
        rootEl = candidate
        break
      }
    }
  }

  // RSS 2.0: <rss><channel><item>...
  if (
    rootEl !== undefined &&
    rootEl.prefix === undefined &&
    rootEl.localName === "rss"
  ) {
    const rssDefaultNs = rootEl.namespaceUri ?? ""
    const rssBase = resolveXmlBase(rootEl, initialBaseUrl)
    const channelEl = getChildElements(rootEl).find((child) =>
      isRssElement(child, "channel", rssDefaultNs),
    )
    if (channelEl === undefined) {
      return []
    }
    const channelBase = resolveXmlBase(channelEl, rssBase)
    const channelChildren = getChildElements(channelEl)
    const feedTitleEl = channelChildren.find((child) =>
      isRssElement(child, "title", rssDefaultNs),
    )
    const feedTitle = extractPlainText(feedTitleEl) ?? options.feedUrl
    const itemElements = channelChildren.filter((child) =>
      isRssElement(child, "item", rssDefaultNs),
    )
    const results: ParsedFeedMessage[] = []

    for (const itemEl of itemElements) {
      const itemBase = resolveXmlBase(itemEl, channelBase)
      const itemChildren = getChildElements(itemEl)
      const titleEl = itemChildren.find((child) =>
        isRssElement(child, "title", rssDefaultNs),
      )
      const title = extractPlainText(titleEl) ?? "Untitled"
      const linkEl = itemChildren.find((child) =>
        isRssElement(child, "link", rssDefaultNs),
      )
      const linkBase =
        linkEl !== undefined ? resolveXmlBase(linkEl, itemBase) : itemBase
      const link = resolveHttpUrl(extractTrimmedText(linkEl), linkBase)
      const guidEl = itemChildren.find((child) =>
        isRssElement(child, "guid", rssDefaultNs),
      )
      const guid = extractTrimmedText(guidEl)
      const pubDateRaw =
        extractTrimmedText(
          itemChildren.find((child) =>
            isRssElement(child, "pubDate", rssDefaultNs),
          ),
        ) ??
        extractTrimmedText(
          itemChildren.find((child) => isDublinCoreElement(child, "date")),
        )
      const occurredAt = toUtcRfc3339(pubDateRaw)
      const descriptionEl = itemChildren.find((child) =>
        isRssElement(child, "description", rssDefaultNs),
      )
      const contentEncodedEl = itemChildren.find((child) =>
        isContentEncodedElement(child),
      )
      const plainBody =
        extractHtmlConstructText(descriptionEl) ??
        extractHtmlConstructText(contentEncodedEl) ??
        ""
      const content = truncatePlainTextUtf8(plainBody, maxContentBytes)
      const author = extractRssAuthor(itemChildren, rssDefaultNs)
      const categories = extractCategories(
        itemChildren.filter((child) =>
          isRssElement(child, "category", rssDefaultNs),
        ),
      )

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

  // Atom 1.0: <feed><entry>... (default or arbitrary explicit Atom namespace prefix)
  if (
    rootEl !== undefined &&
    rootEl.localName === "feed" &&
    (rootEl.namespaceUri === ATOM_NS ||
      (rootEl.prefix === undefined && rootEl.namespaceUri === ""))
  ) {
    const allowUnnamespaced = rootEl.namespaceUri !== ATOM_NS
    const feedBase = resolveXmlBase(rootEl, initialBaseUrl)
    const feedChildren = getChildElements(rootEl)
    const feedTitleEl = feedChildren.find((child) =>
      isAtomElement(child, "title", allowUnnamespaced),
    )
    const feedTitle = extractAtomTextConstruct(feedTitleEl) ?? options.feedUrl
    const entryElements = feedChildren.filter((child) =>
      isAtomElement(child, "entry", allowUnnamespaced),
    )
    const results: ParsedFeedMessage[] = []

    for (const entryEl of entryElements) {
      const entryBase = resolveXmlBase(entryEl, feedBase)
      const entryChildren = getChildElements(entryEl)
      const titleEl = entryChildren.find((child) =>
        isAtomElement(child, "title", allowUnnamespaced),
      )
      const title = extractAtomTextConstruct(titleEl) ?? "Untitled"
      const linkElements = entryChildren.filter((child) =>
        isAtomElement(child, "link", allowUnnamespaced),
      )
      const link = extractAtomLink(linkElements, entryBase)
      const idEl = entryChildren.find((child) =>
        isAtomElement(child, "id", allowUnnamespaced),
      )
      const entryId = extractTrimmedText(idEl)
      const publishedRaw =
        extractTrimmedText(
          entryChildren.find((child) =>
            isAtomElement(child, "published", allowUnnamespaced),
          ),
        ) ??
        extractTrimmedText(
          entryChildren.find((child) =>
            isAtomElement(child, "updated", allowUnnamespaced),
          ),
        )
      const occurredAt = toUtcRfc3339(publishedRaw)
      const summaryEl = entryChildren.find((child) =>
        isAtomElement(child, "summary", allowUnnamespaced),
      )
      const contentEl = entryChildren.find((child) =>
        isAtomElement(child, "content", allowUnnamespaced),
      )
      const plainBody =
        extractAtomTextConstruct(summaryEl) ??
        extractAtomTextConstruct(contentEl) ??
        ""
      const content = truncatePlainTextUtf8(plainBody, maxContentBytes)
      const author = extractAtomAuthor(entryChildren, allowUnnamespaced)
      const categories = extractCategories(
        entryChildren.filter((child) =>
          isAtomElement(child, "category", allowUnnamespaced),
        ),
      )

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
