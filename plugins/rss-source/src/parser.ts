import { createHash } from "node:crypto"
import { type EntityDecoderOptions, XMLParser } from "fast-xml-parser"

export const DEFAULT_MAX_ITEMS = 20
export const DEFAULT_MAX_CONTENT_BYTES = 2048

const ATOM_NS = "http://www.w3.org/2005/Atom"
const RSS_CONTENT_NS = "http://purl.org/rss/1.0/modules/content/"
const DC_NS = "http://purl.org/dc/elements/1.1/"

const MAX_DOCTYPE_EXPANSIONS = 1_000
const MAX_DOCTYPE_EXPANDED_LENGTH = 100_000
const UNSAFE_DOCTYPE_ENTITY_RE =
  /<(?:script|style|iframe|object|embed)\b|(?:javascript|vbscript):/i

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

interface EntityContext {
  readonly docEntities: ReadonlyMap<string, string>
  expansions: number
  expandedLength: number
}

interface XmlElement {
  readonly tagName: string
  readonly prefix: string | undefined
  readonly localName: string
  readonly namespaceUri: string | undefined
  readonly rawAttrs: ReadonlyMap<string, string>
  readonly children: OrderedXmlNode[]
  readonly scope: NamespaceScope
}

const ROOT_NAMESPACE_SCOPE: NamespaceScope = {
  defaultNs: "",
  prefixes: new Map(),
}

// Capture validated internal DOCTYPE entities from fast-xml-parser's DocTypeReader
// while keeping raw XML text and attribute values untouched during parsing so text
// constructs and explicit identifiers can each decode in a single pass with exact
// distinction between raw numeric references (`&#65;`) and escaped literals (`&amp;#65;`).
const capturedDocEntities = new Map<string, string>()
const capturingEntityDecoder: EntityDecoderOptions = {
  reset() {
    capturedDocEntities.clear()
  },
  setExternalEntities() {},
  setXmlVersion() {},
  addInputEntities(entities: Record<string, string>) {
    for (const [name, value] of Object.entries(entities)) {
      if (!UNSAFE_DOCTYPE_ENTITY_RE.test(value)) {
        capturedDocEntities.set(name, value)
      }
    }
  },
  decode(text: string): string {
    return text
  },
}

const xmlParser = new XMLParser({
  preserveOrder: true,
  ignoreAttributes: false,
  attributeNamePrefix: "@_",
  textNodeName: "#text",
  cdataPropName: "#cdata",
  trimValues: false,
  processEntities: true,
  entityDecoder: capturingEntityDecoder,
  parseTagValue: false,
  parseAttributeValue: false,
})

function sha256Hex(input: string): string {
  return createHash("sha256").update(input, "utf8").digest("hex")
}

function decodeXmlEntities(
  input: string,
  entities: EntityContext,
  options: { decodeNumeric: boolean; includeNbsp: boolean },
): string {
  return input.replace(
    /&(?:([a-zA-Z_][\w.-]*)|#(\d+)|#[xX]([0-9a-fA-F]+));/g,
    (match, named?: string, dec?: string, hex?: string) => {
      if (named !== undefined) {
        switch (named) {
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
          default:
            break
        }
        if (options.includeNbsp && named.toLowerCase() === "nbsp") {
          return " "
        }
        const docValue = entities.docEntities.get(named)
        if (docValue !== undefined) {
          entities.expansions += 1
          entities.expandedLength += docValue.length
          if (entities.expansions > MAX_DOCTYPE_EXPANSIONS) {
            throw new Error(
              `Entity expansion count exceeded limit (${MAX_DOCTYPE_EXPANSIONS})`,
            )
          }
          if (entities.expandedLength > MAX_DOCTYPE_EXPANDED_LENGTH) {
            throw new Error(
              `Expanded entity length exceeded limit (${MAX_DOCTYPE_EXPANDED_LENGTH})`,
            )
          }
          return docValue
        }
        return match
      }
      if (!options.decodeNumeric) {
        return match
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

function decodeIdentifierEntities(
  input: string,
  entities: EntityContext,
): string {
  return decodeXmlEntities(input, entities, {
    decodeNumeric: false,
    includeNbsp: false,
  })
}

function decodeTextEntities(input: string, entities: EntityContext): string {
  return decodeXmlEntities(input, entities, {
    decodeNumeric: true,
    includeNbsp: false,
  })
}

function decodeXhtmlTextEntities(
  input: string,
  entities: EntityContext,
): string {
  return decodeXmlEntities(input, entities, {
    decodeNumeric: true,
    includeNbsp: true,
  })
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

function parseRawAttributes(rawAttrsObj: unknown): Map<string, string> {
  const attrs = new Map<string, string>()
  if (typeof rawAttrsObj !== "object" || rawAttrsObj === null) {
    return attrs
  }
  for (const [key, value] of Object.entries(
    rawAttrsObj as Record<string, unknown>,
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
  rawAttrs: ReadonlyMap<string, string>,
  entities: EntityContext,
): NamespaceScope {
  let defaultNs = parentScope.defaultNs
  let prefixes: Map<string, string> | undefined
  let changed = false

  for (const [key, rawValue] of rawAttrs) {
    if (key === "xmlns") {
      defaultNs = decodeIdentifierEntities(rawValue, entities).trim()
      changed = true
    } else if (key.startsWith("xmlns:") && key.length > 6) {
      prefixes ??= new Map(parentScope.prefixes)
      const prefix = key.slice(6)
      const uri = decodeIdentifierEntities(rawValue, entities).trim()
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
  entities: EntityContext,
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
    const rawAttrs = parseRawAttributes(node[":@"])
    const scope = extendNamespaceScope(parentScope, rawAttrs, entities)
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
      rawAttrs,
      children: value as OrderedXmlNode[],
      scope,
    }
  }
  return undefined
}

function getChildElements(
  el: XmlElement,
  entities: EntityContext,
): XmlElement[] {
  const result: XmlElement[] = []
  for (const node of el.children) {
    const child = toXmlElement(node, el.scope, entities)
    if (child !== undefined) {
      result.push(child)
    }
  }
  return result
}

function getAttr(
  el: XmlElement,
  name: string,
  entities: EntityContext,
): string | undefined {
  const raw = el.rawAttrs.get(name)
  if (raw === undefined) {
    return undefined
  }
  const trimmed = decodeIdentifierEntities(raw, entities).trim()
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

function extractTextAndCdata(
  nodes: OrderedXmlNode[],
  decodeText: (raw: string) => string,
): string {
  const parts: string[] = []
  for (const node of nodes) {
    if (typeof node["#text"] === "string") {
      parts.push(decodeText(node["#text"]))
    } else if (node["#cdata"] !== undefined) {
      parts.push(extractCdataText(node["#cdata"]))
    }
  }
  return parts.join("")
}

function extractIdentifierText(
  el: XmlElement | undefined,
  entities: EntityContext,
): string | undefined {
  if (el === undefined) {
    return undefined
  }
  const trimmed = extractTextAndCdata(el.children, (raw) =>
    decodeIdentifierEntities(raw, entities),
  ).trim()
  return trimmed.length > 0 ? trimmed : undefined
}

function extractPlainText(
  el: XmlElement | undefined,
  entities: EntityContext,
): string | undefined {
  if (el === undefined) {
    return undefined
  }
  const normalized = extractTextAndCdata(el.children, (raw) =>
    decodeTextEntities(raw, entities),
  )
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
  entities: EntityContext,
  parts: string[],
): void {
  for (const node of nodes) {
    if (typeof node["#text"] === "string") {
      parts.push(decodeXhtmlTextEntities(node["#text"], entities))
      continue
    }
    if (node["#cdata"] !== undefined) {
      parts.push(extractCdataText(node["#cdata"]))
      continue
    }
    const child = toXmlElement(node, scope, entities)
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
    collectXhtmlText(child.children, child.scope, entities, parts)
    if (isBlock) {
      parts.push(" ")
    }
  }
}

function extractXhtmlPlainText(
  el: XmlElement,
  entities: EntityContext,
): string | undefined {
  const parts: string[] = []
  collectXhtmlText(el.children, el.scope, entities, parts)
  const plain = parts.join("").replace(/\s+/g, " ").trim()
  return plain.length > 0 ? plain : undefined
}

function serializeOrderedXmlNodes(
  nodes: OrderedXmlNode[],
  scope: NamespaceScope,
  entities: EntityContext,
): string {
  const parts: string[] = []
  for (const node of nodes) {
    if (typeof node["#text"] === "string") {
      parts.push(escapeXmlText(decodeTextEntities(node["#text"], entities)))
      continue
    }
    if (node["#cdata"] !== undefined) {
      parts.push(`<![CDATA[${extractCdataText(node["#cdata"])}]]>`)
      continue
    }
    const child = toXmlElement(node, scope, entities)
    if (child === undefined) {
      continue
    }
    let attrStr = ""
    for (const [name, rawVal] of child.rawAttrs) {
      const decoded = decodeTextEntities(rawVal, entities)
      attrStr += ` ${name}="${escapeXmlAttr(decoded)}"`
    }
    if (child.children.length === 0) {
      parts.push(`<${child.tagName}${attrStr}/>`)
    } else {
      const inner = serializeOrderedXmlNodes(
        child.children,
        child.scope,
        entities,
      )
      parts.push(`<${child.tagName}${attrStr}>${inner}</${child.tagName}>`)
    }
  }
  return parts.join("")
}

function collectHtmlConstructNodes(
  nodes: OrderedXmlNode[],
  scope: NamespaceScope,
  entities: EntityContext,
  parts: string[],
): void {
  for (const node of nodes) {
    if (typeof node["#text"] === "string") {
      parts.push(stripHtmlMarkup(decodeTextEntities(node["#text"], entities)))
      continue
    }
    if (node["#cdata"] !== undefined) {
      parts.push(stripHtmlMarkup(extractCdataText(node["#cdata"])))
      continue
    }
    const child = toXmlElement(node, scope, entities)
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
    collectHtmlConstructNodes(child.children, child.scope, entities, parts)
    if (isBlock) {
      parts.push(" ")
    }
  }
}

function extractHtmlConstructText(
  el: XmlElement | undefined,
  entities: EntityContext,
): string | undefined {
  if (el === undefined) {
    return undefined
  }
  const hasChildElements = el.children.some(
    (node) => toXmlElement(node, el.scope, entities) !== undefined,
  )
  if (!hasChildElements) {
    // Stage 1: single-pass XML entity decoding (preserving CDATA); Stage 2: HTML stripping & HTML entity decoding.
    const xmlDecoded = extractTextAndCdata(el.children, (raw) =>
      decodeTextEntities(raw, entities),
    )
    const plain = stripHtmlToPlainText(xmlDecoded)
    return plain.length > 0 ? plain : undefined
  }
  const parts: string[] = []
  collectHtmlConstructNodes(el.children, el.scope, entities, parts)
  const plain = parts.join("").replace(/\s+/g, " ").trim()
  return plain.length > 0 ? plain : undefined
}

function extractAtomTextConstruct(
  el: XmlElement | undefined,
  entities: EntityContext,
): string | undefined {
  if (el === undefined) {
    return undefined
  }
  const mediaType = getAttr(el, "type", entities)
    ?.split(";")[0]
    ?.trim()
    .toLowerCase()
  if (mediaType === "xhtml" || mediaType === "application/xhtml+xml") {
    return extractXhtmlPlainText(el, entities)
  }
  if (mediaType === "html" || mediaType === "text/html") {
    return extractHtmlConstructText(el, entities)
  }
  const hasChildElements = el.children.some(
    (node) => toXmlElement(node, el.scope, entities) !== undefined,
  )
  if (hasChildElements) {
    const serialized = serializeOrderedXmlNodes(el.children, el.scope, entities)
      .replace(/\s+/g, " ")
      .trim()
    return serialized.length > 0 ? serialized : undefined
  }
  // Atom default type is "text" (plain text): decode XML entities / CDATA once without stripping `<...>`.
  return extractPlainText(el, entities)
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
  el: XmlElement,
  parentBase: string,
  entities: EntityContext,
): string {
  const xmlBase = getAttr(el, "xml:base", entities)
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
  entities: EntityContext,
): string | undefined {
  let fallback: string | undefined
  for (const linkEl of linkElements) {
    const linkBase = resolveXmlBase(linkEl, entryBaseUrl, entities)
    const rawHref =
      getAttr(linkEl, "href", entities) ??
      extractIdentifierText(linkEl, entities)
    const href = resolveHttpUrl(rawHref, linkBase)
    if (href === undefined) {
      continue
    }
    const rel = getAttr(linkEl, "rel", entities)
    if (rel === undefined || rel === "alternate") {
      return href
    }
    fallback ??= href
  }
  return fallback
}

function extractCategories(
  elements: XmlElement[],
  entities: EntityContext,
): string[] {
  const result: string[] = []
  const seen = new Set<string>()
  for (const el of elements) {
    const label =
      getAttr(el, "term", entities) ?? extractIdentifierText(el, entities)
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
  entities: EntityContext,
): string | undefined {
  for (const el of itemChildren) {
    if (!isRssElement(el, "author", rssDefaultNs)) {
      continue
    }
    const authorChildren = getChildElements(el, entities)
    const nameEl = authorChildren.find((child) =>
      isRssElement(child, "name", rssDefaultNs),
    )
    const emailEl = authorChildren.find((child) =>
      isRssElement(child, "email", rssDefaultNs),
    )
    const resolved =
      extractIdentifierText(nameEl, entities) ??
      extractIdentifierText(emailEl, entities) ??
      extractIdentifierText(el, entities)
    if (resolved !== undefined) {
      return resolved
    }
  }
  const dcCreator = itemChildren.find((el) =>
    isDublinCoreElement(el, "creator"),
  )
  return extractIdentifierText(dcCreator, entities)
}

function extractAtomAuthor(
  entryChildren: XmlElement[],
  allowUnnamespaced: boolean,
  entities: EntityContext,
): string | undefined {
  for (const el of entryChildren) {
    if (!isAtomElement(el, "author", allowUnnamespaced)) {
      continue
    }
    const authorChildren = getChildElements(el, entities)
    const nameEl = authorChildren.find((child) =>
      isAtomElement(child, "name", allowUnnamespaced),
    )
    const emailEl = authorChildren.find((child) =>
      isAtomElement(child, "email", allowUnnamespaced),
    )
    const resolved =
      extractIdentifierText(nameEl, entities) ??
      extractIdentifierText(emailEl, entities) ??
      extractIdentifierText(el, entities)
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

  let parsed: unknown
  let docEntities: Map<string, string>
  try {
    parsed = xmlParser.parse(xml)
    docEntities = new Map(capturedDocEntities)
  } finally {
    capturedDocEntities.clear()
  }
  if (!Array.isArray(parsed)) {
    throw new Error(`Feed "${options.feedUrl}" did not parse into XML object`)
  }
  const entities: EntityContext = {
    docEntities,
    expansions: 0,
    expandedLength: 0,
  }

  let rootEl: XmlElement | undefined
  for (const node of parsed) {
    if (typeof node === "object" && node !== null) {
      const candidate = toXmlElement(
        node as OrderedXmlNode,
        ROOT_NAMESPACE_SCOPE,
        entities,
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
    const rssBase = resolveXmlBase(rootEl, initialBaseUrl, entities)
    const channelEl = getChildElements(rootEl, entities).find((child) =>
      isRssElement(child, "channel", rssDefaultNs),
    )
    if (channelEl === undefined) {
      return []
    }
    const channelBase = resolveXmlBase(channelEl, rssBase, entities)
    const channelChildren = getChildElements(channelEl, entities)
    const feedTitleEl = channelChildren.find((child) =>
      isRssElement(child, "title", rssDefaultNs),
    )
    const feedTitle = extractPlainText(feedTitleEl, entities) ?? options.feedUrl
    const itemElements = channelChildren.filter((child) =>
      isRssElement(child, "item", rssDefaultNs),
    )
    const results: ParsedFeedMessage[] = []

    for (const itemEl of itemElements) {
      const itemBase = resolveXmlBase(itemEl, channelBase, entities)
      const itemChildren = getChildElements(itemEl, entities)
      const titleEl = itemChildren.find((child) =>
        isRssElement(child, "title", rssDefaultNs),
      )
      const title = extractPlainText(titleEl, entities) ?? "Untitled"
      const linkEl = itemChildren.find((child) =>
        isRssElement(child, "link", rssDefaultNs),
      )
      // Preserve main's RSS link resolution against itemBase so <link xml:base="...">
      // does not alter existing link-fallback external_id deduplication.
      const link = resolveHttpUrl(
        extractIdentifierText(linkEl, entities),
        itemBase,
      )
      const guidEl = itemChildren.find((child) =>
        isRssElement(child, "guid", rssDefaultNs),
      )
      const guid = extractIdentifierText(guidEl, entities)
      const pubDateRaw =
        extractIdentifierText(
          itemChildren.find((child) =>
            isRssElement(child, "pubDate", rssDefaultNs),
          ),
          entities,
        ) ??
        extractIdentifierText(
          itemChildren.find((child) => isDublinCoreElement(child, "date")),
          entities,
        )
      const occurredAt = toUtcRfc3339(pubDateRaw)
      const descriptionEl = itemChildren.find((child) =>
        isRssElement(child, "description", rssDefaultNs),
      )
      const contentEncodedEl = itemChildren.find((child) =>
        isContentEncodedElement(child),
      )
      const plainBody =
        extractHtmlConstructText(descriptionEl, entities) ??
        extractHtmlConstructText(contentEncodedEl, entities) ??
        ""
      const content = truncatePlainTextUtf8(plainBody, maxContentBytes)
      const author = extractRssAuthor(itemChildren, rssDefaultNs, entities)
      const categories = extractCategories(
        itemChildren.filter((child) =>
          isRssElement(child, "category", rssDefaultNs),
        ),
        entities,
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
    const feedBase = resolveXmlBase(rootEl, initialBaseUrl, entities)
    const feedChildren = getChildElements(rootEl, entities)
    const feedTitleEl = feedChildren.find((child) =>
      isAtomElement(child, "title", allowUnnamespaced),
    )
    const feedTitle =
      extractAtomTextConstruct(feedTitleEl, entities) ?? options.feedUrl
    const entryElements = feedChildren.filter((child) =>
      isAtomElement(child, "entry", allowUnnamespaced),
    )
    const results: ParsedFeedMessage[] = []

    for (const entryEl of entryElements) {
      const entryBase = resolveXmlBase(entryEl, feedBase, entities)
      const entryChildren = getChildElements(entryEl, entities)
      const titleEl = entryChildren.find((child) =>
        isAtomElement(child, "title", allowUnnamespaced),
      )
      const title = extractAtomTextConstruct(titleEl, entities) ?? "Untitled"
      const linkElements = entryChildren.filter((child) =>
        isAtomElement(child, "link", allowUnnamespaced),
      )
      const link = extractAtomLink(linkElements, entryBase, entities)
      const idEl = entryChildren.find((child) =>
        isAtomElement(child, "id", allowUnnamespaced),
      )
      const entryId = extractIdentifierText(idEl, entities)
      const publishedRaw =
        extractIdentifierText(
          entryChildren.find((child) =>
            isAtomElement(child, "published", allowUnnamespaced),
          ),
          entities,
        ) ??
        extractIdentifierText(
          entryChildren.find((child) =>
            isAtomElement(child, "updated", allowUnnamespaced),
          ),
          entities,
        )
      const occurredAt = toUtcRfc3339(publishedRaw)
      const summaryEl = entryChildren.find((child) =>
        isAtomElement(child, "summary", allowUnnamespaced),
      )
      const contentEl = entryChildren.find((child) =>
        isAtomElement(child, "content", allowUnnamespaced),
      )
      const plainBody =
        extractAtomTextConstruct(summaryEl, entities) ??
        extractAtomTextConstruct(contentEl, entities) ??
        ""
      const content = truncatePlainTextUtf8(plainBody, maxContentBytes)
      const author = extractAtomAuthor(
        entryChildren,
        allowUnnamespaced,
        entities,
      )
      const categories = extractCategories(
        entryChildren.filter((child) =>
          isAtomElement(child, "category", allowUnnamespaced),
        ),
        entities,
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
