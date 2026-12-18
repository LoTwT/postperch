/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.rss-source",
  "name": "RSS / Atom 订阅来源",
  "version": "1.0.0",
  "role": "source",
  "entry": "rss-source.ts",
  "entry_lang": "ts",
  "exports": ["sync", "testConnection"],
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_public_redirects": true,
      "allow_loopback_config": false
    }
  },
  "limits": {
    "run_timeout_ms": 20000,
    "max_response_bytes": 4194304
  },
  "config_schema": {
    "type": "object",
    "required": ["feed_url"],
    "properties": {
      "feed_url": {
        "x-order": 1,
        "type": "string",
        "format": "uri",
        "title": "订阅源地址（Feed URL）",
        "description": "公网 RSS 2.0 或 Atom 1.0 订阅地址（http:// 或 https://，派生访问域名；允许同主机有限重定向，如遇跨主机跳转请改为最终规范主机 URL）"
      },
      "max_initial_items": {
        "x-order": 2,
        "type": "integer",
        "title": "首次扫描最多导入条数",
        "description": "首次建立基线时最多导入的条目数（1–100，默认 20）；超出部分记入首次抑制基线，后续轮询不再补发",
        "default": 20,
        "minimum": 1,
        "maximum": 100
      },
      "initial_lookback_hours": {
        "x-order": 3,
        "type": "integer",
        "title": "首次扫描回看窗口（小时）",
        "description": "首次扫描仅导入该窗口内发布的条目（0–8760 小时，默认 168 小时 / 7 天；填 0 表示不按时间截断，仅按条数截断）",
        "default": 168,
        "minimum": 0,
        "maximum": 8760
      },
      "notify_on_content_updates": {
        "x-order": 4,
        "type": "boolean",
        "title": "内容更新时推送新观测",
        "description": "默认关闭（条目内容变更时静默更新观察哈希，不产生新提醒）；开启后仅对后续新变更推送 update 观测，不重放关闭期间的历史变更",
        "default": false
      }
    }
  }
}
*/

interface SyncContext {
  instance_id?: string;
  checkpoint?: unknown;
  revision?: number;
  trigger?: string;
}

interface HttpBytesResponse {
  status: number;
  status_text?: string;
  ok: boolean;
  url: string;
  redirected?: boolean;
  headers: Record<string, string>;
  body: Uint8Array;
  body_bytes?: Uint8Array;
}

interface CommitBatchResult {
  committed: number;
  deduplicated: number;
  observed_updated?: number;
  revision: number;
}

type ObservationChange = "created" | "terminal" | "revive" | "lifecycle_other" | "update";

interface EntityLookupSnapshot {
  state: string;
  hash: string;
  seq: number;
}

interface EntityObservedPayload {
  state: string;
  hash: string;
}

interface EntityExpectPayload {
  exists?: boolean;
  state?: string;
  hash?: string;
  seq?: number;
}

interface EntityEmitPayload {
  change: ObservationChange;
  kind: string;
  title: string;
  content: string;
  content_type: string;
  occurred_at?: string;
  original_url?: string;
  metadata: Record<string, unknown>;
}

interface EntityBatchEntry {
  entity_key: string;
  observed: EntityObservedPayload;
  expect?: EntityExpectPayload;
  emit?: EntityEmitPayload;
}

interface PluginConfig {
  feed_url: string;
  canonical_feed_url: string;
  feed_host: string;
  feed_hash: string;
  max_initial_items: number;
  initial_lookback_hours: number;
  notify_on_content_updates: boolean;
}

interface RssCheckpoint {
  schema_version: 1;
  feed_hash: string;
  etag: string | null;
  last_modified: string | null;
  baseline_initialized: boolean;
  suppressed_keys: string[];
  initial_scan_cutoff_ms?: number | null;
  initial_scan_emitted?: number;
  initial_pending_keys?: string[];
}

interface ParsedUrl {
  scheme: string;
  host: string;
  port: string;
  path: string;
  query: string;
  fragment: string;
}

interface XmlNode {
  rawName: string;
  localName: string;
  prefix: string;
  nsUri: string;
  attrs: Record<string, string>;
  xmlBase: string;
  children: Array<XmlNode | string>;
}

interface ParsedXmlDoc {
  root: XmlNode;
  truncatedItemsCount: number;
}

interface ParsedFeedItem {
  feedIndex: number;
  guid: string;
  link: string;
  normalizedLink: string;
  title: string;
  content: string;
  contentType: "text/plain" | "text/markdown";
  publishedAt: string | null;
  publishedMs: number | null;
  updatedAt: string | null;
  updatedMs: number | null;
  occurredAt: string | null;
  effectiveMs: number | null;
  author: string;
  categories: string[];
  entityKey: string;
  observedHash: string;
}

interface ParsedFeed {
  format: "rss2" | "atom1";
  title: string;
  items: ParsedFeedItem[];
  totalItemCount: number;
  truncatedCount: number;
  duplicateGuidCount: number;
}

const DEFAULT_MAX_INITIAL_ITEMS = 20;
const MIN_MAX_INITIAL_ITEMS = 1;
const MAX_MAX_INITIAL_ITEMS = 100;

const DEFAULT_INITIAL_LOOKBACK_HOURS = 168;
const MIN_INITIAL_LOOKBACK_HOURS = 0;
const MAX_INITIAL_LOOKBACK_HOURS = 8760;

const MAX_FEED_ITEMS = 500;
const MAX_SUPPRESSED_KEYS = 2000;

const MAX_XML_DEPTH = 64;
const MAX_XML_NODES = 30000;
const MAX_XML_TAGS_SCANNED = 250000;
const MAX_ATTRS_PER_TAG = 64;
const MAX_TAG_NAME_LEN = 256;

const MAX_TITLE_BYTES = 512;
const MAX_CONTENT_BYTES = 32768;
const MAX_AUTHOR_BYTES = 256;
const MAX_CATEGORIES = 32;
const MAX_CATEGORY_BYTES = 128;
const MAX_URL_BYTES = 2048;

const MAX_LOOKUP_KEYS = 100;
const MAX_LOOKUP_CHUNK_BYTES = 60000;
const MAX_BATCH_ENTRY_COUNT = 100;
const MAX_BATCH_EMIT_COUNT = 50;
const MAX_BATCH_BYTES = 1572864; // 1.5 MiB

const OBSERVED_STATE_PUBLISHED = "published";
const FEED_ACCEPT_HEADER =
  "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.8";
const FEED_USER_AGENT = "PostPerch-RSS-Source/1.0.0";

const NS_XML = "http://www.w3.org/XML/1998/namespace";
const NS_XMLNS = "http://www.w3.org/2000/xmlns/";
const NS_ATOM = "http://www.w3.org/2005/Atom";
const NS_RSS_CONTENT = "http://purl.org/rss/1.0/modules/content/";
const NS_DC = "http://purl.org/dc/elements/1.1/";

const HOST_LABEL_RE = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$/;
const DIGITS_ONLY_RE = /^\d+$/;
const HEX_GROUP_RE = /^[0-9A-Fa-f]{1,4}$/;

const HTML_NAMED_ENTITIES: Record<string, string> = {
  amp: "&",
  lt: "<",
  gt: ">",
  quot: '"',
  apos: "'",
  nbsp: " ",
  ensp: " ",
  emsp: " ",
  thinsp: " ",
  ndash: "\u2013",
  mdash: "\u2014",
  hellip: "\u2026",
  lsquo: "\u2018",
  rsquo: "\u2019",
  ldquo: "\u201c",
  rdquo: "\u201d",
  laquo: "\u00ab",
  raquo: "\u00bb",
  bull: "\u2022",
  middot: "\u00b7",
  copy: "\u00a9",
  reg: "\u00ae",
  trade: "\u2122",
  times: "\u00d7",
  divide: "\u00f7",
  plusmn: "\u00b1",
  deg: "\u00b0",
  euro: "\u20ac",
  pound: "\u00a3",
  yen: "\u00a5",
  cent: "\u00a2",
  sect: "\u00a7",
  para: "\u00b6",
  zwj: "",
  zwnj: "",
};

const DROP_HTML_BLOCKS: Record<string, boolean> = {
  script: true,
  style: true,
  noscript: true,
  iframe: true,
  object: true,
  embed: true,
  template: true,
  head: true,
  svg: true,
};

const VOID_HTML_TAGS: Record<string, boolean> = {
  area: true,
  base: true,
  br: true,
  col: true,
  embed: true,
  hr: true,
  img: true,
  input: true,
  link: true,
  meta: true,
  param: true,
  source: true,
  track: true,
  wbr: true,
};

const MONTH_MAP: Record<string, number> = {
  jan: 0,
  feb: 1,
  mar: 2,
  apr: 3,
  may: 4,
  jun: 5,
  jul: 6,
  aug: 7,
  sep: 8,
  oct: 9,
  nov: 10,
  dec: 11,
};

const TZ_OFFSET_MINUTES: Record<string, number> = {
  gmt: 0,
  utc: 0,
  ut: 0,
  z: 0,
  est: -300,
  edt: -240,
  cst: -360,
  cdt: -300,
  mst: -420,
  mdt: -360,
  pst: -480,
  pdt: -420,
  cet: 60,
  cest: 120,
  jst: 540,
};

// --- Null-prototype Map & UTF-8 / JSON Helpers ---

function newNullProtoMap<T>(): Record<string, T> {
  return Object.create(null) as Record<string, T>;
}

function hasOwn(obj: Record<string, unknown>, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(obj, key);
}

function utf8ByteLength(str: string): number {
  let total = 0;
  const len = str.length;
  for (let i = 0; i < len; i++) {
    const c = str.charCodeAt(i);
    if (c <= 0x7f) {
      total += 1;
    } else if (c <= 0x7ff) {
      total += 2;
    } else if (c >= 0xd800 && c <= 0xdbff && i + 1 < len) {
      const next = str.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) {
        total += 4;
        i += 1;
      } else {
        total += 3;
      }
    } else {
      total += 3;
    }
  }
  return total;
}

function truncateUTF8Bytes(str: string, maxBytes: number, ellipsis: string): string {
  if (maxBytes <= 0) return "";
  // Fast path: UTF-8 length is at most 3 * str.length (4 bytes per 2 UTF-16 code units = 2 bytes/unit).
  if (str.length * 3 <= maxBytes) return str;
  if (utf8ByteLength(str) <= maxBytes) return str;
  const ellLen = utf8ByteLength(ellipsis);
  const useEllipsis = ellLen > 0 && maxBytes > ellLen;
  const budget = useEllipsis ? maxBytes - ellLen : maxBytes;
  let used = 0;
  let endIdx = 0;
  const len = str.length;
  for (let i = 0; i < len; i++) {
    const c = str.charCodeAt(i);
    let cLen = 1;
    let step = 1;
    if (c <= 0x7f) {
      cLen = 1;
    } else if (c <= 0x7ff) {
      cLen = 2;
    } else if (c >= 0xd800 && c <= 0xdbff && i + 1 < len) {
      const next = str.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) {
        cLen = 4;
        step = 2;
      } else {
        cLen = 3;
      }
    } else {
      cLen = 3;
    }
    if (used + cLen > budget) break;
    used += cLen;
    endIdx = i + step;
    if (step === 2) i += 1;
  }
  return str.slice(0, endIdx) + (useEllipsis ? ellipsis : "");
}

function serializedEntryBytes(entry: EntityBatchEntry): number {
  const jsonStr = JSON.stringify(entry);
  let total = 0;
  const len = jsonStr.length;
  for (let i = 0; i < len; i++) {
    const c = jsonStr.charCodeAt(i);
    if (c <= 0x7f) {
      if (c === 0x3c || c === 0x3e || c === 0x26) {
        total += 6; // \u003c, \u003e, \u0026 in Go encoding/json
      } else {
        total += 1;
      }
    } else if (c <= 0x7ff) {
      total += 2;
    } else if (c === 0x2028 || c === 0x2029) {
      total += 6; // \u2028, \u2029 in Go encoding/json
    } else if (c >= 0xd800 && c <= 0xdbff && i + 1 < len) {
      const next = jsonStr.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) {
        total += 4;
        i += 1;
      } else {
        total += 3;
      }
    } else {
      total += 3;
    }
  }
  return total;
}

function cleanSingleLine(raw: string): string {
  const len = raw.length;
  const parts: string[] = [];
  let segStart = -1;
  let needSpace = false;
  for (let i = 0; i < len; i++) {
    const c = raw.charCodeAt(i);
    if (c === 0x09 || c === 0x0a || c === 0x0d || c === 0x20 || c === 0xa0) {
      if (segStart !== -1) {
        parts.push(raw.slice(segStart, i));
        segStart = -1;
      }
      if (parts.length > 0) {
        needSpace = true;
      }
    } else if (c < 0x20 || c === 0x7f) {
      if (segStart !== -1) {
        parts.push(raw.slice(segStart, i));
        segStart = -1;
      }
    } else {
      if (needSpace) {
        parts.push(" ");
        needSpace = false;
      }
      if (segStart === -1) {
        segStart = i;
      }
    }
  }
  if (segStart !== -1) {
    parts.push(raw.slice(segStart, len));
  }
  return parts.join("");
}

function stripControlCharsPreserveNewlines(raw: string): string {
  const len = raw.length;
  let parts: string[] | null = null;
  let segStart = 0;
  for (let i = 0; i < len; i++) {
    const c = raw.charCodeAt(i);
    if (c === 0x0d) {
      if (!parts) parts = [];
      if (i > segStart) parts.push(raw.slice(segStart, i));
      parts.push("\n");
      if (i + 1 < len && raw.charCodeAt(i + 1) === 0x0a) {
        i += 1;
      }
      segStart = i + 1;
    } else if (c < 0x20 && c !== 0x0a && c !== 0x09) {
      if (!parts) parts = [];
      if (i > segStart) parts.push(raw.slice(segStart, i));
      segStart = i + 1;
    } else if (c === 0x7f) {
      if (!parts) parts = [];
      if (i > segStart) parts.push(raw.slice(segStart, i));
      segStart = i + 1;
    }
  }
  if (!parts) return raw;
  if (segStart < len) parts.push(raw.slice(segStart, len));
  return parts.join("");
}

function getHeaderCI(headers: Record<string, string> | undefined, name: string): string {
  if (!headers) return "";
  const lower = name.toLowerCase();
  if (typeof headers[lower] === "string") return headers[lower];
  const keys = Object.keys(headers);
  for (let i = 0; i < keys.length; i++) {
    if (keys[i].toLowerCase() === lower) {
      return headers[keys[i]] || "";
    }
  }
  return "";
}

// --- Pure RFC 3986 URL Parsing, Validation & Relative Resolution ---

function hasAsciiControlOrSpace(str: string): boolean {
  for (let i = 0; i < str.length; i++) {
    const c = str.charCodeAt(i);
    if (c <= 0x20 || c === 0x7f) return true;
  }
  return false;
}

function isValidIPv4(host: string): boolean {
  const parts = host.split(".");
  if (parts.length !== 4) return false;
  for (let i = 0; i < 4; i++) {
    const p = parts[i];
    if (!DIGITS_ONLY_RE.test(p) || (p.length > 1 && p.charCodeAt(0) === 0x30)) {
      return false;
    }
    const n = Number(p);
    if (n < 0 || n > 255) return false;
  }
  return true;
}

function isValidIPv6(inner: string): boolean {
  if (!inner || inner.indexOf(":::") !== -1) return false;
  const halves = inner.split("::");
  if (halves.length > 2) return false;
  const checkGroups = (part: string): number => {
    if (part === "") return 0;
    const gs = part.split(":");
    for (let i = 0; i < gs.length; i++) {
      if (i === gs.length - 1 && gs[i].indexOf(".") !== -1) {
        if (!isValidIPv4(gs[i])) return -1;
        return gs.length + 1;
      }
      if (!HEX_GROUP_RE.test(gs[i])) return -1;
    }
    return gs.length;
  };
  const left = checkGroups(halves[0]);
  if (left < 0) return false;
  if (halves.length === 1) return left === 8;
  const right = checkGroups(halves[1]);
  if (right < 0) return false;
  return left + right < 8;
}

function isValidHostname(host: string): boolean {
  if (!host || host.length > 253) return false;
  if (host.startsWith("[") && host.endsWith("]")) {
    return isValidIPv6(host.slice(1, host.length - 1));
  }
  if (isValidIPv4(host)) return true;
  const trimmed = host.endsWith(".") ? host.slice(0, host.length - 1) : host;
  if (!trimmed) return false;
  if (/^\d+(?:\.\d+)*$/.test(trimmed)) return false;
  const labels = trimmed.split(".");
  for (let i = 0; i < labels.length; i++) {
    if (!HOST_LABEL_RE.test(labels[i])) return false;
  }
  return true;
}

function parseHttpUrl(raw: string): ParsedUrl | null {
  const s = raw.trim();
  if (!s || utf8ByteLength(s) > MAX_URL_BYTES || hasAsciiControlOrSpace(s)) {
    return null;
  }
  const schemeIdx = s.indexOf("://");
  if (schemeIdx <= 0) return null;
  const scheme = s.slice(0, schemeIdx).toLowerCase();
  if (scheme !== "http" && scheme !== "https") return null;

  const rest = s.slice(schemeIdx + 3);
  let authEnd = rest.length;
  for (let i = 0; i < rest.length; i++) {
    const ch = rest.charCodeAt(i);
    if (ch === 0x2f || ch === 0x3f || ch === 0x23) {
      authEnd = i;
      break;
    }
  }
  const authority = rest.slice(0, authEnd);
  if (!authority || authority.indexOf("@") !== -1) {
    return null;
  }

  let host = "";
  let port = "";
  if (authority.startsWith("[")) {
    const closeIdx = authority.indexOf("]");
    if (closeIdx < 0) return null;
    host = authority.slice(0, closeIdx + 1).toLowerCase();
    const afterBracket = authority.slice(closeIdx + 1);
    if (afterBracket.length > 0) {
      if (!afterBracket.startsWith(":")) return null;
      port = afterBracket.slice(1);
    }
  } else {
    const colonIdx = authority.indexOf(":");
    if (colonIdx >= 0) {
      host = authority.slice(0, colonIdx).toLowerCase();
      port = authority.slice(colonIdx + 1);
    } else {
      host = authority.toLowerCase();
    }
  }
  if (!isValidHostname(host)) return null;
  if (port !== "") {
    if (!DIGITS_ONLY_RE.test(port)) return null;
    const pNum = Number(port);
    if (!Number.isInteger(pNum) || pNum < 1 || pNum > 65535) return null;
    port = String(pNum);
  }

  let tail = rest.slice(authEnd);
  let fragment = "";
  const hashIdx = tail.indexOf("#");
  if (hashIdx >= 0) {
    fragment = tail.slice(hashIdx);
    tail = tail.slice(0, hashIdx);
  }
  let query = "";
  const qIdx = tail.indexOf("?");
  if (qIdx >= 0) {
    query = tail.slice(qIdx);
    tail = tail.slice(0, qIdx);
  }
  const path = tail === "" ? "/" : tail;

  return { scheme, host, port, path, query, fragment };
}

function formatCanonicalHttpUrl(u: ParsedUrl, keepFragment: boolean): string {
  const defaultPort = u.scheme === "https" ? "443" : "80";
  const hostPort = u.port && u.port !== defaultPort ? u.host + ":" + u.port : u.host;
  const path = u.path && u.path.startsWith("/") ? u.path : "/" + u.path;
  return u.scheme + "://" + hostPort + path + u.query + (keepFragment ? u.fragment : "");
}

function removeDotSegments(path: string): string {
  const isAbs = path.startsWith("/");
  const trailingSlash = path.endsWith("/") || path.endsWith("/.") || path.endsWith("/..");
  const segs = path.split("/");
  const stack: string[] = [];
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    if (seg === "" || seg === ".") {
      continue;
    }
    if (seg === "..") {
      if (stack.length > 0) {
        stack.pop();
      }
      continue;
    }
    stack.push(seg);
  }
  let out = (isAbs ? "/" : "") + stack.join("/");
  if (trailingSlash && !out.endsWith("/")) {
    out += "/";
  }
  if (out === "") return "/";
  return out;
}

function resolveRelativeHttpUrl(rawRef: string, baseUrlStr: string): string {
  const ref = rawRef.trim();
  if (!ref || utf8ByteLength(ref) > MAX_URL_BYTES || hasAsciiControlOrSpace(ref)) {
    return "";
  }

  // Check if ref has an explicit scheme (RFC 3986 scheme = ALPHA *( ALPHA / DIGIT / "+" / "-" / "." ))
  const colonIdx = ref.indexOf(":");
  if (colonIdx > 0) {
    let validScheme = true;
    const c0 = ref.charCodeAt(0);
    if (!((c0 >= 0x41 && c0 <= 0x5a) || (c0 >= 0x61 && c0 <= 0x7a))) {
      validScheme = false;
    }
    for (let i = 1; i < colonIdx && validScheme; i++) {
      const c = ref.charCodeAt(i);
      const ok =
        (c >= 0x41 && c <= 0x5a) ||
        (c >= 0x61 && c <= 0x7a) ||
        (c >= 0x30 && c <= 0x39) ||
        c === 0x2b ||
        c === 0x2d ||
        c === 0x2e;
      if (!ok) validScheme = false;
    }
    if (validScheme) {
      const parsedAbs = parseHttpUrl(ref);
      return parsedAbs ? formatCanonicalHttpUrl(parsedAbs, true) : "";
    }
  }

  const base = parseHttpUrl(baseUrlStr);
  if (!base) return "";

  if (ref.startsWith("//")) {
    const parsedProtoRel = parseHttpUrl(base.scheme + ":" + ref);
    return parsedProtoRel ? formatCanonicalHttpUrl(parsedProtoRel, true) : "";
  }

  let tail = ref;
  let fragment = "";
  const hashIdx = tail.indexOf("#");
  if (hashIdx >= 0) {
    fragment = tail.slice(hashIdx);
    tail = tail.slice(0, hashIdx);
  }
  let query = "";
  const qIdx = tail.indexOf("?");
  if (qIdx >= 0) {
    query = tail.slice(qIdx);
    tail = tail.slice(0, qIdx);
  }

  let resolvedPath = base.path;
  let resolvedQuery = query;
  if (tail === "") {
    resolvedPath = base.path;
    if (query === "") {
      resolvedQuery = base.query;
    }
  } else if (tail.startsWith("/")) {
    resolvedPath = removeDotSegments(tail);
  } else {
    const lastSlash = base.path.lastIndexOf("/");
    const baseDir = lastSlash >= 0 ? base.path.slice(0, lastSlash + 1) : "/";
    resolvedPath = removeDotSegments(baseDir + tail);
  }

  const resolved: ParsedUrl = {
    scheme: base.scheme,
    host: base.host,
    port: base.port,
    path: resolvedPath,
    query: resolvedQuery,
    fragment,
  };
  return formatCanonicalHttpUrl(resolved, true);
}

function normalizeUrlForKey(urlStr: string): string {
  const parsed = parseHttpUrl(urlStr);
  if (!parsed) return urlStr.trim();
  return formatCanonicalHttpUrl(parsed, false);
}

// --- Configuration Parsing ---

function parseStrictIntConfig(
  raw: unknown,
  fieldName: string,
  defaultVal: number,
  minVal: number,
  maxVal: number
): number {
  if (raw === undefined || raw === null || raw === "") {
    return defaultVal;
  }
  let num: number;
  if (typeof raw === "number") {
    num = raw;
  } else if (typeof raw === "string" && /^-?\d+$/.test(raw.trim())) {
    num = Number(raw.trim());
  } else {
    throw new Error("配置项 " + fieldName + " 必须为整数");
  }
  if (!Number.isFinite(num) || Math.floor(num) !== num || num < minVal || num > maxVal) {
    throw new Error(
      "配置项 " + fieldName + " 超出有效范围（允许 " + minVal + ".." + maxVal + "）"
    );
  }
  return num;
}

function loadConfig(): PluginConfig {
  const rawFeedUrl = host.config.get("feed_url");
  if (typeof rawFeedUrl !== "string" || rawFeedUrl.trim() === "") {
    throw new Error("配置项 feed_url 不能为空，请填写有效的 http:// 或 https:// 订阅源地址");
  }
  const feedUrl = rawFeedUrl.trim();
  const parsed = parseHttpUrl(feedUrl);
  if (!parsed) {
    throw new Error("配置项 feed_url 不是合法的 http:// 或 https:// URL：" + feedUrl);
  }
  const canonicalFeedUrl = formatCanonicalHttpUrl(parsed, false);
  const feedHash = host.crypto.sha256(canonicalFeedUrl).slice(0, 16);

  const maxInitialItems = parseStrictIntConfig(
    host.config.get("max_initial_items"),
    "max_initial_items",
    DEFAULT_MAX_INITIAL_ITEMS,
    MIN_MAX_INITIAL_ITEMS,
    MAX_MAX_INITIAL_ITEMS
  );
  const initialLookbackHours = parseStrictIntConfig(
    host.config.get("initial_lookback_hours"),
    "initial_lookback_hours",
    DEFAULT_INITIAL_LOOKBACK_HOURS,
    MIN_INITIAL_LOOKBACK_HOURS,
    MAX_INITIAL_LOOKBACK_HOURS
  );

  const rawNotify = host.config.get("notify_on_content_updates");
  let notifyOnUpdates = false;
  if (rawNotify === undefined || rawNotify === null) {
    notifyOnUpdates = false;
  } else if (typeof rawNotify === "boolean") {
    notifyOnUpdates = rawNotify;
  } else {
    throw new Error("配置项 notify_on_content_updates 必须为布尔值");
  }

  return {
    feed_url: feedUrl,
    canonical_feed_url: canonicalFeedUrl,
    feed_host: parsed.host,
    feed_hash: feedHash,
    max_initial_items: maxInitialItems,
    initial_lookback_hours: initialLookbackHours,
    notify_on_content_updates: notifyOnUpdates,
  };
}

// --- Encoding Detection & Host Transcoding ---

function parseContentTypeCharset(contentTypeHeader: string): string | null {
  if (!contentTypeHeader) return null;
  const parts = contentTypeHeader.split(";");
  for (let i = 1; i < parts.length; i++) {
    const part = parts[i].trim();
    const eqIdx = part.indexOf("=");
    if (eqIdx <= 0) continue;
    const key = part.slice(0, eqIdx).trim().toLowerCase();
    if (key !== "charset") continue;
    let val = part.slice(eqIdx + 1).trim();
    if (
      (val.startsWith('"') && val.endsWith('"') && val.length >= 2) ||
      (val.startsWith("'") && val.endsWith("'") && val.length >= 2)
    ) {
      val = val.slice(1, val.length - 1).trim();
    }
    if (val) return val;
  }
  return null;
}

function detectBomEncoding(bytes: Uint8Array): string | null {
  if (bytes.length >= 3 && bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf) {
    return "utf-8";
  }
  if (bytes.length >= 2 && bytes[0] === 0xfe && bytes[1] === 0xff) {
    return "utf-16be";
  }
  if (bytes.length >= 2 && bytes[0] === 0xff && bytes[1] === 0xfe) {
    return "utf-16le";
  }
  return null;
}

function sniffXmlPrologEncoding(bytes: Uint8Array): string | null {
  const maxScan = Math.min(bytes.length, 512);
  let i = 0;
  if (bytes.length >= 3 && bytes[0] === 0xef && bytes[1] === 0xbb && bytes[2] === 0xbf) {
    i = 3;
  }
  while (i < maxScan && (bytes[i] === 0x20 || bytes[i] === 0x09 || bytes[i] === 0x0a || bytes[i] === 0x0d)) {
    i += 1;
  }
  // Check for "<?xml"
  if (
    i + 5 > maxScan ||
    bytes[i] !== 0x3c ||
    bytes[i + 1] !== 0x3f ||
    bytes[i + 2] !== 0x78 ||
    bytes[i + 3] !== 0x6d ||
    bytes[i + 4] !== 0x6c
  ) {
    return null;
  }
  let prolog = "";
  for (let p = i; p < maxScan; p++) {
    const b = bytes[p];
    if (b === 0) return null;
    prolog += String.fromCharCode(b);
    if (prolog.endsWith("?>")) {
      break;
    }
  }
  if (!prolog.endsWith("?>")) return null;

  // Linearly scan prolog attributes for encoding="..." or encoding='...'
  let pos = 5;
  const end = prolog.length - 2;
  while (pos < end) {
    while (pos < end && isXmlSpace(prolog.charCodeAt(pos))) pos += 1;
    const nameStart = pos;
    while (pos < end && isAsciiAlphaNumOrDash(prolog.charCodeAt(pos))) pos += 1;
    const attrName = prolog.slice(nameStart, pos).toLowerCase();
    while (pos < end && isXmlSpace(prolog.charCodeAt(pos))) pos += 1;
    if (pos >= end || prolog.charCodeAt(pos) !== 0x3d) {
      pos += 1;
      continue;
    }
    pos += 1; // skip '='
    while (pos < end && isXmlSpace(prolog.charCodeAt(pos))) pos += 1;
    if (pos >= end) break;
    const quote = prolog.charCodeAt(pos);
    if (quote !== 0x22 && quote !== 0x27) {
      break;
    }
    pos += 1;
    const valStart = pos;
    while (pos < end && prolog.charCodeAt(pos) !== quote) pos += 1;
    const val = prolog.slice(valStart, pos).trim();
    pos += 1;
    if (attrName === "encoding" && val !== "") {
      return val;
    }
  }
  return null;
}

function decodeFeedBytes(rawBytes: Uint8Array, contentTypeHeader: string): { text: string; encoding: string } {
  if (!rawBytes || rawBytes.length === 0) {
    throw new Error("Feed 响应内容为空，无法解析 XML");
  }
  const bomEnc = detectBomEncoding(rawBytes);
  const headerEnc = parseContentTypeCharset(contentTypeHeader);
  const prologEnc = sniffXmlPrologEncoding(rawBytes);

  const candidates: string[] = [];
  if (bomEnc) candidates.push(bomEnc);
  if (headerEnc && candidates.indexOf(headerEnc) === -1) candidates.push(headerEnc);
  if (prologEnc && candidates.indexOf(prologEnc) === -1) candidates.push(prologEnc);
  if (candidates.indexOf("utf-8") === -1) candidates.push("utf-8");

  let chosen = "utf-8";
  let decoded = "";
  let lastErr: unknown = null;
  for (let i = 0; i < candidates.length; i++) {
    const cand = candidates[i];
    try {
      decoded = host.text.decode(rawBytes, cand) as string;
      chosen = cand;
      lastErr = null;
      break;
    } catch (err) {
      lastErr = err;
      const msg = extractErrorMessage(err).toLowerCase();
      if (msg.indexOf("unsupported") === -1 && msg.indexOf("encoding") === -1) {
        throw err;
      }
      host.log("warn", 'rss-source: unsupported charset "' + cand + '", falling back to next encoding');
    }
  }
  if (lastErr !== null) {
    throw lastErr;
  }
  if (decoded.length > 0 && decoded.charCodeAt(0) === 0xfeff) {
    decoded = decoded.slice(1);
  }
  return { text: decoded, encoding: chosen };
}

// --- Linear Entity Decoding & XML Parser (Zero Backtracking, Anti-DTD/XXE) ---

function isXmlSpace(c: number): boolean {
  return c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d;
}

function isAsciiAlphaNumOrDash(c: number): boolean {
  return (
    (c >= 0x41 && c <= 0x5a) ||
    (c >= 0x61 && c <= 0x7a) ||
    (c >= 0x30 && c <= 0x39) ||
    c === 0x5f ||
    c === 0x2d ||
    c === 0x2e ||
    c === 0x3a
  );
}

function isXmlNameStart(c: number): boolean {
  return (
    (c >= 0x41 && c <= 0x5a) ||
    (c >= 0x61 && c <= 0x7a) ||
    c === 0x5f ||
    c === 0x3a ||
    c >= 0xc0
  );
}

function isXmlNameChar(c: number): boolean {
  return (
    isXmlNameStart(c) ||
    (c >= 0x30 && c <= 0x39) ||
    c === 0x2d ||
    c === 0x2e ||
    c === 0xb7
  );
}

function decodeNumericEntity(body: string): string | null {
  if (!body || body.length > 10) return null;
  let cp = -1;
  if (body.charCodeAt(0) === 0x78 || body.charCodeAt(0) === 0x58) {
    const hex = body.slice(1);
    if (!hex || hex.length > 6) return null;
    for (let i = 0; i < hex.length; i++) {
      const c = hex.charCodeAt(i);
      const isHex =
        (c >= 0x30 && c <= 0x39) ||
        (c >= 0x41 && c <= 0x46) ||
        (c >= 0x61 && c <= 0x66);
      if (!isHex) return null;
    }
    cp = parseInt(hex, 16);
  } else {
    if (body.length > 7) return null;
    for (let i = 0; i < body.length; i++) {
      const c = body.charCodeAt(i);
      if (c < 0x30 || c > 0x39) return null;
    }
    cp = parseInt(body, 10);
  }
  if (!Number.isFinite(cp) || cp <= 0 || cp > 0x10ffff || (cp >= 0xd800 && cp <= 0xdfff)) {
    return null;
  }
  if (cp < 0x20 && cp !== 0x09 && cp !== 0x0a && cp !== 0x0d) {
    return "";
  }
  return String.fromCodePoint(cp);
}

function decodeEntitiesLinear(input: string, allowHtmlNamed: boolean): string {
  if (input.indexOf("&") === -1) return input;
  const parts: string[] = [];
  let i = 0;
  const len = input.length;
  while (i < len) {
    const amp = input.indexOf("&", i);
    if (amp === -1) {
      parts.push(input.slice(i));
      break;
    }
    if (amp > i) {
      parts.push(input.slice(i, amp));
    }
    const semi = input.indexOf(";", amp + 1);
    if (semi === -1 || semi - amp > 16) {
      parts.push("&");
      i = amp + 1;
      continue;
    }
    const ref = input.slice(amp + 1, semi);
    let decoded: string | null = null;
    if (ref.startsWith("#")) {
      decoded = decodeNumericEntity(ref.slice(1));
    } else if (ref === "amp") {
      decoded = "&";
    } else if (ref === "lt") {
      decoded = "<";
    } else if (ref === "gt") {
      decoded = ">";
    } else if (ref === "quot") {
      decoded = '"';
    } else if (ref === "apos") {
      decoded = "'";
    } else if (allowHtmlNamed) {
      const lowerRef = ref.toLowerCase();
      if (hasOwn(HTML_NAMED_ENTITIES, lowerRef)) {
        decoded = HTML_NAMED_ENTITIES[lowerRef];
      }
    }
    if (decoded !== null) {
      parts.push(decoded);
      i = semi + 1;
    } else {
      parts.push("&");
      i = amp + 1;
    }
  }
  return parts.join("");
}

function splitQNameStrict(rawName: string, kindLabel: string): { prefix: string; localExact: string; localLower: string } {
  const firstColon = rawName.indexOf(":");
  if (firstColon === -1) {
    return { prefix: "", localExact: rawName, localLower: rawName.toLowerCase() };
  }
  const lastColon = rawName.lastIndexOf(":");
  if (firstColon === 0 || firstColon === rawName.length - 1 || firstColon !== lastColon) {
    throw new Error("XML 解析失败：" + kindLabel + " \"" + rawName + "\" 的命名空间前缀格式非法");
  }
  const prefix = rawName.slice(0, firstColon);
  const localExact = rawName.slice(firstColon + 1);
  return {
    prefix,
    localExact,
    localLower: localExact.toLowerCase(),
  };
}

function cloneNsScope(parent: Record<string, string>): Record<string, string> {
  const next = newNullProtoMap<string>();
  const keys = Object.keys(parent);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    next[k] = parent[k];
  }
  return next;
}

function parseXmlDocument(xml: string): ParsedXmlDoc {
  const len = xml.length;
  let pos = 0;
  let root: XmlNode | null = null;
  const stack: XmlNode[] = [];
  const rootNs = newNullProtoMap<string>();
  rootNs[""] = "";
  rootNs["xml"] = NS_XML;
  rootNs["xmlns"] = NS_XMLNS;
  const nsStack: Array<Record<string, string>> = [rootNs];
  let nodeCount = 0;
  let tagsScanned = 0;

  // Track feed item limit so feeds with > 500 items are validated cleanly and report exact truncation count.
  let rootKind: "" | "rss" | "feed" = "";
  let parsedItemCount = 0;
  let truncatedItemsCount = 0;
  let skipDepth = 0;

  const isTopLevelFeedItem = (parent: XmlNode, childNsUri: string, childLocal: string): boolean => {
    if (
      rootKind === "rss" &&
      parent.nsUri === "" &&
      parent.localName === "channel" &&
      childNsUri === "" &&
      childLocal === "item" &&
      stack.length === 2
    ) {
      return true;
    }
    if (
      rootKind === "feed" &&
      parent.nsUri === NS_ATOM &&
      parent.localName === "feed" &&
      childNsUri === NS_ATOM &&
      childLocal === "entry" &&
      stack.length === 1
    ) {
      return true;
    }
    return false;
  };

  while (pos < len) {
    const lt = xml.indexOf("<", pos);
    if (lt === -1) {
      const trailing = xml.slice(pos);
      if (stack.length === 0) {
        if (trailing.trim() !== "") {
          throw new Error("XML 解析失败：根元素之外存在非法文本内容");
        }
      } else if (skipDepth === 0) {
        stack[stack.length - 1].children.push(decodeEntitiesLinear(trailing, false));
      }
      break;
    }

    if (lt > pos) {
      const textChunk = xml.slice(pos, lt);
      if (stack.length === 0) {
        if (textChunk.trim() !== "") {
          throw new Error("XML 解析失败：根元素之外存在非法文本内容");
        }
      } else if (skipDepth === 0) {
        stack[stack.length - 1].children.push(decodeEntitiesLinear(textChunk, false));
      }
    }

    pos = lt;
    tagsScanned += 1;
    if (tagsScanned > MAX_XML_TAGS_SCANNED) {
      throw new Error("XML 解析失败：标签数量超过安全上限（" + MAX_XML_TAGS_SCANNED + "）");
    }

    if (pos + 1 >= len) {
      throw new Error("XML 解析失败：文档末尾存在未闭合的 '<'");
    }

    const next = xml.charCodeAt(pos + 1);

    // 1. Processing Instruction <? ... ?>
    if (next === 0x3f) {
      const endPi = xml.indexOf("?>", pos + 2);
      if (endPi === -1) {
        throw new Error("XML 解析失败：处理指令 <?...?> 未闭合");
      }
      pos = endPi + 2;
      continue;
    }

    // 2. Comment, CDATA, or Forbidden DTD/ENTITY (<!...)
    if (next === 0x21) {
      if (xml.startsWith("<!--", pos)) {
        const endComment = xml.indexOf("-->", pos + 4);
        if (endComment === -1) {
          throw new Error("XML 解析失败：XML 注释 <!-- 未闭合");
        }
        pos = endComment + 3;
        continue;
      }
      if (xml.startsWith("<![CDATA[", pos)) {
        const endCdata = xml.indexOf("]]>", pos + 9);
        if (endCdata === -1) {
          throw new Error("XML 解析失败：CDATA 区块 <![CDATA[ 未闭合");
        }
        if (stack.length === 0) {
          throw new Error("XML 解析失败：CDATA 区块不允许出现在根元素之外");
        }
        if (skipDepth === 0) {
          stack[stack.length - 1].children.push(xml.slice(pos + 9, endCdata));
        }
        pos = endCdata + 3;
        continue;
      }
      const headUpper = xml.slice(pos, Math.min(len, pos + 16)).toUpperCase();
      if (headUpper.startsWith("<!DOCTYPE") || headUpper.startsWith("<!ENTITY")) {
        if (headUpper.startsWith("<!DOCTYPE")) {
          const declEnd = xml.indexOf(">", pos + 9);
          const declSlice = xml.slice(
            pos,
            declEnd === -1 ? Math.min(len, pos + 256) : Math.min(declEnd + 1, pos + 256)
          );
          if (
            /^<!DOCTYPE\s+html(?:\s+PUBLIC\s+"-\/\/W3C\/\/DTD\s+(?:X?HTML)[^"]*"(?:\s+"[^"]*")?)?\s*>$/i.test(
              declSlice.trim()
            )
          ) {
            throw new Error(
              "目标地址返回的是普通 HTML 网页而非 RSS/Atom XML 订阅源，请填写正确的 RSS/Atom Feed URL"
            );
          }
        }
        throw new Error("安全策略拒绝包含 DTD 或实体扩展声明（<!DOCTYPE / <!ENTITY>）的 XML Feed");
      }
      throw new Error("XML 解析失败：不支持或非法的声明结构");
    }

    // 3. Closing tag </name>
    if (next === 0x2f) {
      pos += 2;
      const nameStart = pos;
      while (pos < len && isXmlNameChar(xml.charCodeAt(pos))) {
        pos += 1;
        if (pos - nameStart > MAX_TAG_NAME_LEN) {
          throw new Error("XML 解析失败：关闭标签名超过长度上限");
        }
      }
      const closeName = xml.slice(nameStart, pos);
      if (!closeName) {
        throw new Error("XML 解析失败：关闭标签缺少元素名");
      }
      while (pos < len && isXmlSpace(xml.charCodeAt(pos))) pos += 1;
      if (pos >= len || xml.charCodeAt(pos) !== 0x3e) {
        throw new Error("XML 解析失败：关闭标签 </" + closeName + "> 格式非法");
      }
      pos += 1;

      if (stack.length === 0) {
        throw new Error("XML 解析失败：多余的关闭标签 </" + closeName + ">");
      }
      const top = stack[stack.length - 1];
      if (top.rawName !== closeName) {
        throw new Error(
          "XML 解析失败：标签不匹配，期望 </" + top.rawName + "> 实际为 </" + closeName + ">"
        );
      }
      stack.pop();
      nsStack.pop();
      if (skipDepth > 0) {
        skipDepth -= 1;
      }
      continue;
    }

    // 4. Opening or self-closing tag <name attr="val" ...>
    pos += 1;
    if (pos >= len || !isXmlNameStart(xml.charCodeAt(pos))) {
      throw new Error("XML 解析失败：开始标签名非法");
    }
    const nameStart = pos;
    pos += 1;
    while (pos < len && isXmlNameChar(xml.charCodeAt(pos))) {
      pos += 1;
      if (pos - nameStart > MAX_TAG_NAME_LEN) {
        throw new Error("XML 解析失败：开始标签名超过长度上限");
      }
    }
    const rawName = xml.slice(nameStart, pos);

    const seenRawAttrs = newNullProtoMap<boolean>();
    const rawAttrsList: Array<{ rawName: string; value: string }> = [];
    let attrCount = 0;
    let selfClosing = false;
    let hasNsDecl = false;

    while (pos < len) {
      const beforeWs = pos;
      while (pos < len && isXmlSpace(xml.charCodeAt(pos))) pos += 1;
      if (pos >= len) {
        throw new Error("XML 解析失败：标签 <" + rawName + "> 未闭合");
      }
      const ch = xml.charCodeAt(pos);
      if (ch === 0x3e) {
        pos += 1;
        break;
      }
      if (ch === 0x2f) {
        if (pos + 1 < len && xml.charCodeAt(pos + 1) === 0x3e) {
          selfClosing = true;
          pos += 2;
          break;
        }
        throw new Error("XML 解析失败：自闭合标签 <" + rawName + "/> 格式非法");
      }
      if (pos === beforeWs) {
        throw new Error("XML 解析失败：标签 <" + rawName + "> 属性间缺少空白分隔符");
      }
      if (!isXmlNameStart(ch)) {
        throw new Error("XML 解析失败：标签 <" + rawName + "> 属性名非法");
      }
      const attrNameStart = pos;
      pos += 1;
      while (pos < len && isXmlNameChar(xml.charCodeAt(pos))) {
        pos += 1;
        if (pos - attrNameStart > MAX_TAG_NAME_LEN) {
          throw new Error("XML 解析失败：属性名超过长度上限");
        }
      }
      const rawAttrName = xml.slice(attrNameStart, pos);
      while (pos < len && isXmlSpace(xml.charCodeAt(pos))) pos += 1;
      if (pos >= len || xml.charCodeAt(pos) !== 0x3d) {
        throw new Error("XML 解析失败：属性 " + rawAttrName + " 缺少 '='");
      }
      pos += 1;
      while (pos < len && isXmlSpace(xml.charCodeAt(pos))) pos += 1;
      if (pos >= len) {
        throw new Error("XML 解析失败：属性 " + rawAttrName + " 缺少属性值");
      }
      const quote = xml.charCodeAt(pos);
      if (quote !== 0x22 && quote !== 0x27) {
        throw new Error("XML 解析失败：属性 " + rawAttrName + " 值必须使用引号包裹");
      }
      pos += 1;
      const valEnd = xml.indexOf(String.fromCharCode(quote), pos);
      if (valEnd === -1) {
        throw new Error("XML 解析失败：属性 " + rawAttrName + " 引号未闭合");
      }
      attrCount += 1;
      if (attrCount > MAX_ATTRS_PER_TAG) {
        throw new Error("XML 解析失败：单个标签属性数超过上限（" + MAX_ATTRS_PER_TAG + "）");
      }
      // Strict XML 1.0 well-formedness checks (applied to ALL elements including >500 skipped items):
      // 1) Duplicate raw attribute name forbidden.
      if (hasOwn(seenRawAttrs, rawAttrName)) {
        throw new Error("XML 解析失败：标签 <" + rawName + "> 包含重复属性 " + rawAttrName);
      }
      seenRawAttrs[rawAttrName] = true;
      // 2) Bare '<' inside attribute value forbidden (XML 1.0 §3.1 AttValue).
      const rawAttrVal = xml.slice(pos, valEnd);
      if (rawAttrVal.indexOf("<") !== -1) {
        throw new Error("XML 解析失败：属性 " + rawAttrName + " 的值中包含非法的裸 '<'");
      }
      const decodedVal = decodeEntitiesLinear(rawAttrVal, false);
      if (rawAttrName === "xmlns" || rawAttrName.startsWith("xmlns:")) {
        hasNsDecl = true;
      }
      rawAttrsList.push({ rawName: rawAttrName, value: decodedVal });
      pos = valEnd + 1;
    }

    if (stack.length >= MAX_XML_DEPTH) {
      throw new Error("XML 解析失败：嵌套深度超过安全上限（" + MAX_XML_DEPTH + "）");
    }

    // Resolve XML namespace scope for this element (applied to ALL elements including >500 skipped items).
    const parentNs = nsStack[nsStack.length - 1];
    const curNs = hasNsDecl ? cloneNsScope(parentNs) : parentNs;
    if (hasNsDecl) {
      for (let a = 0; a < rawAttrsList.length; a++) {
        const ra = rawAttrsList[a];
        if (ra.rawName === "xmlns") {
          curNs[""] = ra.value.trim();
        } else if (ra.rawName.startsWith("xmlns:")) {
          const declPrefix = ra.rawName.slice(6);
          if (!declPrefix || declPrefix.indexOf(":") !== -1) {
            throw new Error("XML 解析失败：非法的命名空间声明属性 " + ra.rawName);
          }
          if (declPrefix === "xmlns") {
            throw new Error("XML 解析失败：禁止重新声明保留命名空间前缀 xmlns");
          }
          if (declPrefix === "xml" && ra.value !== NS_XML) {
            throw new Error("XML 解析失败：保留前缀 xml 必须绑定到 " + NS_XML);
          }
          if (ra.value === "") {
            throw new Error("XML 解析失败：XML Namespaces 1.0 禁止将前缀 " + declPrefix + " 绑定为空 URI");
          }
          curNs[declPrefix] = ra.value;
        }
      }
    }

    // Resolve element QName against active namespace scope.
    const parts = splitQNameStrict(rawName, "元素");
    let elNsUri = "";
    if (parts.prefix !== "") {
      if (!hasOwn(curNs, parts.prefix)) {
        throw new Error(
          "XML 解析失败：元素 <" + rawName + "> 使用了未声明的命名空间前缀 \"" + parts.prefix + "\""
        );
      }
      elNsUri = curNs[parts.prefix];
    } else {
      elNsUri = curNs[""] || "";
    }

    // Validate expanded attribute names (nsURI, localName) uniqueness & undeclared attribute prefixes.
    const attrs = newNullProtoMap<string>();
    const seenExpandedAttrs = newNullProtoMap<boolean>();
    let xmlBase = "";
    for (let a = 0; a < rawAttrsList.length; a++) {
      const ra = rawAttrsList[a];
      if (ra.rawName === "xmlns" || ra.rawName.startsWith("xmlns:")) {
        continue;
      }
      const ap = splitQNameStrict(ra.rawName, "属性");
      let attrNsUri = "";
      if (ap.prefix !== "") {
        if (!hasOwn(curNs, ap.prefix)) {
          throw new Error(
            "XML 解析失败：属性 " + ra.rawName + " 使用了未声明的命名空间前缀 \"" + ap.prefix + "\""
          );
        }
        attrNsUri = curNs[ap.prefix];
      }
      const expKey = attrNsUri + "\0" + ap.localExact;
      if (hasOwn(seenExpandedAttrs, expKey)) {
        throw new Error(
          "XML 解析失败：标签 <" + rawName + "> 存在命名空间展开后重复的属性 " + ra.rawName
        );
      }
      seenExpandedAttrs[expKey] = true;
      if (skipDepth === 0) {
        if (attrNsUri === NS_XML && ap.localExact === "base") {
          xmlBase = ra.value;
        } else if (attrNsUri === "") {
          attrs[ap.localLower] = ra.value;
        } else {
          attrs[ap.prefix.toLowerCase() + ":" + ap.localLower] = ra.value;
        }
      }
    }

    const parent = stack.length > 0 ? stack[stack.length - 1] : null;

    if (parent === null) {
      if (root !== null) {
        throw new Error("XML 解析失败：文档包含多个根元素");
      }
      if (parts.localLower === "rss" && elNsUri === "") {
        rootKind = "rss";
      } else if (parts.localLower === "feed" && elNsUri === NS_ATOM) {
        rootKind = "feed";
      }
    }

    let enteringTruncatedItem = false;
    if (skipDepth === 0 && parent !== null && isTopLevelFeedItem(parent, elNsUri, parts.localLower)) {
      if (parsedItemCount >= MAX_FEED_ITEMS) {
        truncatedItemsCount += 1;
        enteringTruncatedItem = true;
      } else {
        parsedItemCount += 1;
      }
    }

    if (skipDepth > 0 || enteringTruncatedItem) {
      if (!selfClosing) {
        const placeholder: XmlNode = {
          rawName,
          localName: parts.localLower,
          prefix: parts.prefix.toLowerCase(),
          nsUri: elNsUri,
          attrs: newNullProtoMap<string>(),
          xmlBase: "",
          children: [],
        };
        stack.push(placeholder);
        nsStack.push(curNs);
        skipDepth += 1;
      }
      continue;
    }

    nodeCount += 1;
    if (nodeCount > MAX_XML_NODES) {
      throw new Error("XML 解析失败：节点总数超过安全上限（" + MAX_XML_NODES + "）");
    }

    const node: XmlNode = {
      rawName,
      localName: parts.localLower,
      prefix: parts.prefix.toLowerCase(),
      nsUri: elNsUri,
      attrs,
      xmlBase,
      children: [],
    };
    if (parent === null) {
      root = node;
    } else {
      parent.children.push(node);
    }
    if (!selfClosing) {
      stack.push(node);
      nsStack.push(curNs);
    }
  }

  if (stack.length > 0) {
    throw new Error("XML 解析失败：标签 <" + stack[stack.length - 1].rawName + "> 未闭合");
  }
  if (!root) {
    throw new Error("XML 解析失败：未找到有效的根元素");
  }
  return { root, truncatedItemsCount };
}

// --- XML Tree Helpers (Namespace-Aware) ---

function findFirstChildNS(node: XmlNode, nsUri: string, localName: string): XmlNode | null {
  for (let i = 0; i < node.children.length; i++) {
    const c = node.children[i];
    if (typeof c === "string") continue;
    if (c.nsUri === nsUri && c.localName === localName) {
      return c;
    }
  }
  return null;
}

function findAllChildrenNS(node: XmlNode, nsUri: string, localName: string): XmlNode[] {
  const out: XmlNode[] = [];
  for (let i = 0; i < node.children.length; i++) {
    const c = node.children[i];
    if (typeof c !== "string" && c.nsUri === nsUri && c.localName === localName) {
      out.push(c);
    }
  }
  return out;
}

function collectRawText(node: XmlNode): string {
  let out = "";
  for (let i = 0; i < node.children.length; i++) {
    const c = node.children[i];
    if (typeof c === "string") {
      out += c;
    } else {
      out += collectRawText(c);
    }
  }
  return out;
}

// --- Safe Linear HTML / XHTML to Markdown & Plain-Text Extraction ---

function normalizeMarkdownWhitespace(raw: string): string {
  const cleaned = stripControlCharsPreserveNewlines(raw);
  const lines = cleaned.split("\n");
  const outLines: string[] = [];
  let blankRun = 0;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].replace(/[ \t]+$/g, "");
    if (line.trim() === "") {
      if (outLines.length > 0 && blankRun === 0) {
        outLines.push("");
        blankRun = 1;
      }
    } else {
      outLines.push(line);
      blankRun = 0;
    }
  }
  while (outLines.length > 0 && outLines[outLines.length - 1] === "") {
    outLines.pop();
  }
  return outLines.join("\n").trim();
}

function collapseInlineSpaces(text: string): string {
  const len = text.length;
  let parts: string[] | null = null;
  let segStart = 0;
  let inSpace = false;
  for (let i = 0; i < len; i++) {
    const c = text.charCodeAt(i);
    if (c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d || c === 0xa0) {
      if (c === 0x20 && !inSpace) {
        inSpace = true;
      } else {
        if (!parts) parts = [];
        if (i > segStart) parts.push(text.slice(segStart, i));
        if (!inSpace) {
          parts.push(" ");
          inSpace = true;
        }
        segStart = i + 1;
      }
    } else if (c < 0x20 || c === 0x7f) {
      if (!parts) parts = [];
      if (i > segStart) parts.push(text.slice(segStart, i));
      segStart = i + 1;
    } else {
      inSpace = false;
    }
  }
  if (!parts) return text;
  if (segStart < len) parts.push(text.slice(segStart, len));
  return parts.join("");
}

function parseHtmlTagAttributes(attrStr: string): Record<string, string> {
  const attrs = newNullProtoMap<string>();
  const len = attrStr.length;
  let pos = 0;
  let count = 0;
  while (pos < len && count < MAX_ATTRS_PER_TAG) {
    while (pos < len && isXmlSpace(attrStr.charCodeAt(pos))) pos += 1;
    if (pos >= len) break;
    const nameStart = pos;
    while (pos < len) {
      const c = attrStr.charCodeAt(pos);
      if (isXmlSpace(c) || c === 0x3d || c === 0x2f || c === 0x3e) break;
      pos += 1;
    }
    const name = attrStr.slice(nameStart, pos).toLowerCase();
    if (!name) {
      pos += 1;
      continue;
    }
    while (pos < len && isXmlSpace(attrStr.charCodeAt(pos))) pos += 1;
    let val = "";
    if (pos < len && attrStr.charCodeAt(pos) === 0x3d) {
      pos += 1;
      while (pos < len && isXmlSpace(attrStr.charCodeAt(pos))) pos += 1;
      if (pos < len) {
        const q = attrStr.charCodeAt(pos);
        if (q === 0x22 || q === 0x27) {
          pos += 1;
          const endQ = attrStr.indexOf(String.fromCharCode(q), pos);
          if (endQ === -1) {
            val = attrStr.slice(pos);
            pos = len;
          } else {
            val = attrStr.slice(pos, endQ);
            pos = endQ + 1;
          }
        } else {
          const valStart = pos;
          while (pos < len && !isXmlSpace(attrStr.charCodeAt(pos))) pos += 1;
          val = attrStr.slice(valStart, pos);
        }
      }
    }
    attrs[name] = decodeEntitiesLinear(val, true);
    count += 1;
  }
  return attrs;
}

function looksLikeHtmlTagStart(html: string, ltIdx: number): boolean {
  if (ltIdx + 1 >= html.length) return false;
  const c = html.charCodeAt(ltIdx + 1);
  return (
    (c >= 0x41 && c <= 0x5a) ||
    (c >= 0x61 && c <= 0x7a) ||
    c === 0x2f ||
    c === 0x21 ||
    c === 0x3f
  );
}

function findHtmlTagEnd(html: string, start: number): number {
  let quote = 0;
  for (let i = start; i < html.length; i++) {
    const c = html.charCodeAt(i);
    if (quote !== 0) {
      if (c === quote) quote = 0;
      continue;
    }
    if (c === 0x22 || c === 0x27) {
      quote = c;
    } else if (c === 0x3e) {
      return i;
    }
  }
  return -1;
}

// Linear O(N) in-place ASCII case-insensitive closing tag scan (zero full-string toLowerCase allocation).
function findDropBlockEnd(html: string, fromIdx: number, tagName: string): number {
  const len = html.length;
  const tagLen = tagName.length;
  let search = fromIdx;
  while (search < len) {
    const idx = html.indexOf("</", search);
    if (idx === -1) return len;
    const nameStart = idx + 2;
    const afterName = nameStart + tagLen;
    if (afterName >= len) return len;
    let matched = true;
    for (let k = 0; k < tagLen; k++) {
      let c = html.charCodeAt(nameStart + k);
      if (c >= 0x41 && c <= 0x5a) c += 32;
      if (c !== tagName.charCodeAt(k)) {
        matched = false;
        break;
      }
    }
    if (matched) {
      const nextCh = html.charCodeAt(afterName);
      if (nextCh === 0x3e || isXmlSpace(nextCh) || nextCh === 0x2f) {
        const gt = html.indexOf(">", afterName);
        return gt === -1 ? len : gt + 1;
      }
    }
    search = nameStart;
  }
  return len;
}

// Linear O(N) Markdown escaping for untrusted raw feed text emitted as text/markdown.
// Neutralizes any raw Markdown image/link brackets (![...](...), [...], and backslash escapes)
// while leaving normal prose (including ordinary '!' followed by space/punctuation) untouched.
function escapeRawMarkdownText(text: string): string {
  const len = text.length;
  let parts: string[] | null = null;
  let segStart = 0;
  for (let i = 0; i < len; i++) {
    const c = text.charCodeAt(i);
    if (c === 0x5b || c === 0x5d) {
      // '[' or ']' -> '\[' or '\]'
      if (!parts) parts = [];
      if (i > segStart) parts.push(text.slice(segStart, i));
      parts.push(c === 0x5b ? "\\[" : "\\]");
      segStart = i + 1;
    } else if (c === 0x21) {
      // '!' followed by '[' -> '\!' (cross-element '!' + '<a>' is guarded by guardTrailingBangBeforeLink)
      if (i + 1 < len && text.charCodeAt(i + 1) === 0x5b) {
        if (!parts) parts = [];
        if (i > segStart) parts.push(text.slice(segStart, i));
        parts.push("\\!");
        segStart = i + 1;
      }
    } else if (c === 0x5c) {
      // Unconditionally escape every '\' to '\\' so cross-node boundaries can never unescape subsequent tokens.
      if (!parts) parts = [];
      if (i > segStart) parts.push(text.slice(segStart, i));
      parts.push("\\\\");
      segStart = i + 1;
    }
  }
  if (!parts) return text;
  if (segStart < len) parts.push(text.slice(segStart, len));
  return parts.join("");
}

function guardTrailingBangBeforeLink(parts: string[]): void {
  for (let i = parts.length - 1; i >= 0; i--) {
    const p = parts[i];
    if (p.length === 0) continue;
    if (p.charCodeAt(p.length - 1) === 0x21) {
      let bs = 0;
      let idx = i;
      let pos = p.length - 2;
      while (idx >= 0) {
        const cur = parts[idx];
        let stopped = false;
        while (pos >= 0) {
          if (cur.charCodeAt(pos) === 0x5c) {
            bs += 1;
            pos -= 1;
          } else {
            stopped = true;
            break;
          }
        }
        if (stopped) break;
        idx -= 1;
        if (idx >= 0) {
          pos = parts[idx].length - 1;
        }
      }
      if (bs % 2 === 0) {
        parts[i] = p.slice(0, p.length - 1) + "\\!";
      }
    }
    break;
  }
}

function computeCodeFence(codeBody: string): string {
  let maxTicks = 0;
  let curTicks = 0;
  const len = codeBody.length;
  for (let i = 0; i < len; i++) {
    if (codeBody.charCodeAt(i) === 0x60) {
      curTicks += 1;
      if (curTicks > maxTicks) {
        maxTicks = curTicks;
      }
    } else {
      curTicks = 0;
    }
  }
  return "`".repeat(Math.max(3, maxTicks + 1));
}

function htmlToSafeMarkdown(html: string, baseUrl: string, escapeMarkdown: boolean): string {
  if (!html) return "";
  const len = html.length;
  let pos = 0;
  const parts: string[] = [];
  let inPre = 0;
  let preStartIdx = 0;
  let linkDepth = 0;
  let activeLinkHref = "";
  let activeLinkStartIdx = 0;

  const closeActivePre = (): void => {
    const preBody = parts.slice(preStartIdx).join("");
    parts.length = preStartIdx;
    const fence = computeCodeFence(preBody);
    parts.push("\n\n" + fence + "\n" + preBody + "\n" + fence + "\n\n");
    inPre = 0;
  };

  const pushRawText = (decoded: string): void => {
    if (inPre > 0 && linkDepth === 0) {
      parts.push(stripControlCharsPreserveNewlines(decoded));
    } else {
      const collapsed = collapseInlineSpaces(decoded);
      parts.push(escapeMarkdown ? escapeRawMarkdownText(collapsed) : collapsed);
    }
  };

  while (pos < len) {
    const lt = html.indexOf("<", pos);
    if (lt === -1) {
      pushRawText(decodeEntitiesLinear(html.slice(pos), true));
      break;
    }
    if (lt > pos) {
      pushRawText(decodeEntitiesLinear(html.slice(pos, lt), true));
    }

    if (!looksLikeHtmlTagStart(html, lt)) {
      parts.push("<");
      pos = lt + 1;
      continue;
    }

    // HTML comment <!-- ... -->
    if (html.startsWith("<!--", lt)) {
      const endC = html.indexOf("-->", lt + 4);
      pos = endC === -1 ? len : endC + 3;
      continue;
    }

    const gt = findHtmlTagEnd(html, lt + 1);
    if (gt === -1) {
      // Unclosed tag fragment at EOF: ignore safely rather than emitting broken markup
      break;
    }

    const inner = html.slice(lt + 1, gt).trim();
    pos = gt + 1;
    if (!inner || inner.startsWith("!") || inner.startsWith("?")) {
      continue;
    }

    const isClosing = inner.startsWith("/");
    let nameStart = isClosing ? 1 : 0;
    while (nameStart < inner.length && isXmlSpace(inner.charCodeAt(nameStart))) nameStart += 1;
    let nameEnd = nameStart;
    while (nameEnd < inner.length) {
      const c = inner.charCodeAt(nameEnd);
      if (isXmlSpace(c) || c === 0x2f) break;
      nameEnd += 1;
    }
    const tag = inner.slice(nameStart, nameEnd).toLowerCase();
    const selfClosing = !isClosing && (inner.endsWith("/") || hasOwn(VOID_HTML_TAGS, tag));
    const attrSlice = isClosing ? "" : inner.slice(nameEnd, inner.endsWith("/") ? inner.length - 1 : inner.length);

    if (!isClosing && hasOwn(DROP_HTML_BLOCKS, tag)) {
      if (!selfClosing) {
        pos = findDropBlockEnd(html, pos, tag);
      }
      continue;
    }

    if (tag === "br") {
      parts.push("\n");
      continue;
    }
    if (tag === "hr") {
      parts.push("\n\n---\n\n");
      continue;
    }
    if (tag === "img") {
      // Never emit external Markdown images ![](url) per Desktop no-auto-fetch policy; keep escaped alt text only.
      const attrs = parseHtmlTagAttributes(attrSlice);
      const alt = cleanSingleLine(attrs["alt"] || "");
      if (alt) {
        const safeAlt = escapeMarkdown ? escapeRawMarkdownText(alt) : alt;
        parts.push(escapeMarkdown ? " \\[" + safeAlt + "\\] " : " [" + safeAlt + "] ");
      }
      continue;
    }
    if (tag === "a") {
      if (!isClosing && !selfClosing) {
        // Inside an active <pre> block, keep link contents as literal code text rather than opening a link.
        if (inPre > 0) {
          continue;
        }
        if (linkDepth === 0) {
          const attrs = parseHtmlTagAttributes(attrSlice);
          activeLinkHref = attrs["href"] ? resolveRelativeHttpUrl(attrs["href"], baseUrl) : "";
          activeLinkStartIdx = parts.length;
        }
        linkDepth += 1;
      } else if (isClosing && linkDepth > 0) {
        linkDepth -= 1;
        if (linkDepth === 0) {
          if (inPre > 0) {
            inPre = 0;
          }
          if (activeLinkHref) {
            const linkText = cleanSingleLine(parts.slice(activeLinkStartIdx).join(""));
            parts.length = activeLinkStartIdx;
            if (escapeMarkdown) {
              guardTrailingBangBeforeLink(parts);
            }
            if (linkText && linkText !== activeLinkHref) {
              parts.push(escapeMarkdown ? "[" + linkText + "](" + activeLinkHref + ")" : linkText);
            } else if (!linkText) {
              parts.push(activeLinkHref);
            } else {
              parts.push(linkText);
            }
            activeLinkHref = "";
          }
        }
      }
      continue;
    }
    if (tag === "pre") {
      if (!isClosing && !selfClosing) {
        // Never enter raw-unescaped <pre> mode while inside an inline <a> link.
        if (linkDepth > 0) {
          continue;
        }
        if (inPre === 0) {
          preStartIdx = parts.length;
        }
        inPre += 1;
      } else if (isClosing && inPre > 0) {
        inPre -= 1;
        if (inPre === 0) {
          closeActivePre();
        }
      }
      continue;
    }
    if (tag === "code") {
      if (inPre === 0) {
        parts.push("`");
      }
      continue;
    }
    if (tag === "li") {
      if (!isClosing) {
        parts.push("\n- ");
      } else {
        parts.push("\n");
      }
      continue;
    }
    if (tag === "blockquote") {
      if (!isClosing) {
        parts.push("\n\n> ");
      } else {
        parts.push("\n\n");
      }
      continue;
    }
    if (tag === "h1" || tag === "h2" || tag === "h3" || tag === "h4" || tag === "h5" || tag === "h6") {
      if (!isClosing) {
        const level = Number(tag.charAt(1));
        parts.push("\n\n" + "#".repeat(Math.min(6, Math.max(1, level))) + " ");
      } else {
        parts.push("\n\n");
      }
      continue;
    }
    if (
      tag === "p" ||
      tag === "div" ||
      tag === "section" ||
      tag === "article" ||
      tag === "ul" ||
      tag === "ol" ||
      tag === "table" ||
      tag === "tr" ||
      tag === "dl" ||
      tag === "dt" ||
      tag === "dd"
    ) {
      parts.push("\n\n");
      continue;
    }
    if (tag === "td" || tag === "th") {
      parts.push(" ");
      continue;
    }
  }

  if (inPre > 0) {
    closeActivePre();
  }

  return normalizeMarkdownWhitespace(parts.join(""));
}

function resolveElementBase(node: XmlNode | null, parentBaseUrl: string): string {
  if (!node) return parentBaseUrl;
  const attr = node.xmlBase.trim();
  if (!attr) return parentBaseUrl;
  return resolveRelativeHttpUrl(attr, parentBaseUrl) || parentBaseUrl;
}

// Single shared output buffer across recursive XHTML traversal guarantees cross-node
// trailing '!' guards work at arbitrary inline nesting depth (e.g. !<span><b><a>img</a></b></span>).
function appendXhtmlNodeToSafeMarkdown(
  node: XmlNode,
  baseUrl: string,
  inPre: boolean,
  inLink: boolean,
  escapeMarkdown: boolean,
  outParts: string[]
): void {
  for (let i = 0; i < node.children.length; i++) {
    const child = node.children[i];
    if (typeof child === "string") {
      if (inPre && !inLink) {
        outParts.push(stripControlCharsPreserveNewlines(child));
      } else {
        const collapsed = collapseInlineSpaces(child);
        outParts.push(escapeMarkdown ? escapeRawMarkdownText(collapsed) : collapsed);
      }
      continue;
    }
    const tag = child.localName;
    const childBaseUrl = resolveElementBase(child, baseUrl);
    if (hasOwn(DROP_HTML_BLOCKS, tag)) {
      continue;
    }
    if (tag === "br") {
      outParts.push("\n");
      continue;
    }
    if (tag === "hr") {
      outParts.push("\n\n---\n\n");
      continue;
    }
    if (tag === "img") {
      const alt = cleanSingleLine(child.attrs["alt"] || "");
      if (alt) {
        const safeAlt = escapeMarkdown ? escapeRawMarkdownText(alt) : alt;
        outParts.push(escapeMarkdown ? " \\[" + safeAlt + "\\] " : " [" + safeAlt + "] ");
      }
      continue;
    }
    if (tag === "a") {
      if (inPre) {
        appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, true, false, escapeMarkdown, outParts);
        continue;
      }
      if (inLink) {
        appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, false, true, escapeMarkdown, outParts);
        continue;
      }
      const safeHref = child.attrs["href"] ? resolveRelativeHttpUrl(child.attrs["href"], childBaseUrl) : "";
      const linkParts: string[] = [];
      appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, false, true, escapeMarkdown, linkParts);
      const linkText = cleanSingleLine(linkParts.join(""));
      if (escapeMarkdown) {
        guardTrailingBangBeforeLink(outParts);
      }
      if (safeHref && linkText && linkText !== safeHref) {
        outParts.push(escapeMarkdown ? "[" + linkText + "](" + safeHref + ")" : linkText);
      } else if (linkText) {
        outParts.push(linkText);
      } else if (safeHref) {
        outParts.push(safeHref);
      }
      continue;
    }
    if (tag === "pre") {
      if (inLink) {
        // Inline Markdown links cannot contain fenced code blocks; render escaped inline text instead.
        appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, false, true, escapeMarkdown, outParts);
      } else if (inPre) {
        appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, true, false, escapeMarkdown, outParts);
      } else {
        const preParts: string[] = [];
        appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, true, false, escapeMarkdown, preParts);
        const preBody = preParts.join("");
        const fence = computeCodeFence(preBody);
        outParts.push("\n\n" + fence + "\n" + preBody + "\n" + fence + "\n\n");
      }
      continue;
    }
    if (tag === "code") {
      if (inPre && !inLink) {
        appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, true, false, escapeMarkdown, outParts);
      } else {
        outParts.push("`");
        appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, false, inLink, escapeMarkdown, outParts);
        outParts.push("`");
      }
      continue;
    }
    if (tag === "li") {
      const liParts: string[] = [];
      appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, inPre, inLink, escapeMarkdown, liParts);
      const liText = normalizeMarkdownWhitespace(liParts.join(""));
      if (liText) {
        const indented = liText
          .split("\n")
          .map((line, idx) => (idx === 0 ? line : line.length > 0 ? "  " + line : ""))
          .join("\n");
        outParts.push("\n- " + indented + "\n");
      }
      continue;
    }
    if (tag === "blockquote") {
      const bqParts: string[] = [];
      appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, inPre, inLink, escapeMarkdown, bqParts);
      const bqText = normalizeMarkdownWhitespace(bqParts.join(""));
      if (bqText) {
        const quoted = bqText
          .split("\n")
          .map((line) => (line.length > 0 ? "> " + line : ">"))
          .join("\n");
        outParts.push("\n\n" + quoted + "\n\n");
      }
      continue;
    }
    if (tag === "h1" || tag === "h2" || tag === "h3" || tag === "h4" || tag === "h5" || tag === "h6") {
      const level = Number(tag.charAt(1));
      const hParts: string[] = [];
      appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, false, inLink, escapeMarkdown, hParts);
      outParts.push("\n\n" + "#".repeat(Math.min(6, Math.max(1, level))) + " " + cleanSingleLine(hParts.join("")) + "\n\n");
      continue;
    }
    if (
      tag === "p" ||
      tag === "div" ||
      tag === "section" ||
      tag === "article" ||
      tag === "ul" ||
      tag === "ol" ||
      tag === "table" ||
      tag === "tr" ||
      tag === "dl" ||
      tag === "dt" ||
      tag === "dd"
    ) {
      outParts.push("\n\n");
      appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, inPre, inLink, escapeMarkdown, outParts);
      outParts.push("\n\n");
      continue;
    }
    if (tag === "td" || tag === "th") {
      appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, inPre, inLink, escapeMarkdown, outParts);
      outParts.push(" ");
      continue;
    }
    appendXhtmlNodeToSafeMarkdown(child, childBaseUrl, inPre, inLink, escapeMarkdown, outParts);
  }
}

function xhtmlNodeToSafeMarkdown(
  node: XmlNode,
  baseUrl: string,
  inPre: boolean,
  inLink: boolean,
  escapeMarkdown: boolean
): string {
  const outParts: string[] = [];
  appendXhtmlNodeToSafeMarkdown(node, baseUrl, inPre, inLink, escapeMarkdown, outParts);
  return outParts.join("");
}

// --- Deterministic RFC 3339 / ISO 8601 & RFC 2822 / RFC 822 Date Parser ---

function pad2(n: number): string {
  return n < 10 ? "0" + n : String(n);
}

function pad3(n: number): string {
  if (n < 10) return "00" + n;
  if (n < 100) return "0" + n;
  return String(n);
}

function pad4(n: number): string {
  const s = String(n);
  return s.length >= 4 ? s : "0".repeat(4 - s.length) + s;
}

function formatUtcMillis(ms: number): string | null {
  if (!Number.isFinite(ms)) return null;
  const d = new Date(ms);
  const year = d.getUTCFullYear();
  if (!Number.isFinite(year) || year < 0 || year > 9999) return null;
  return (
    pad4(year) +
    "-" +
    pad2(d.getUTCMonth() + 1) +
    "-" +
    pad2(d.getUTCDate()) +
    "T" +
    pad2(d.getUTCHours()) +
    ":" +
    pad2(d.getUTCMinutes()) +
    ":" +
    pad2(d.getUTCSeconds()) +
    "." +
    pad3(d.getUTCMilliseconds()) +
    "Z"
  );
}

function parseIso8601Date(raw: string): number | null {
  // YYYY-MM-DD[T| ]HH:MM[:SS[.fff]][Z|+HH:MM|-HH:MM|+HHMM|-HHMM]
  const m =
    /^(\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{1,9}))?)?(Z|z|[+-]\d{2}:?\d{2})?)?$/.exec(
      raw
    );
  if (!m) return null;
  const year = Number(m[1]);
  const month = Number(m[2]);
  const day = Number(m[3]);
  const hour = m[4] ? Number(m[4]) : 0;
  const min = m[5] ? Number(m[5]) : 0;
  const sec = m[6] ? Number(m[6]) : 0;
  const frac = m[7] ? Number((m[7] + "000").slice(0, 3)) : 0;
  if (month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || min > 59 || sec > 60) {
    return null;
  }
  let offsetMin = 0;
  if (m[8] && m[8].toLowerCase() !== "z") {
    const tz = m[8];
    const sign = tz.charAt(0) === "-" ? -1 : 1;
    const digits = tz.slice(1).replace(":", "");
    const tzh = Number(digits.slice(0, 2));
    const tzm = Number(digits.slice(2, 4));
    if (tzh > 23 || tzm > 59) return null;
    offsetMin = sign * (tzh * 60 + tzm);
  }
  const utcMs = Date.UTC(year, month - 1, day, hour, min, Math.min(59, sec), frac) - offsetMin * 60000;
  return Number.isFinite(utcMs) ? utcMs : null;
}

function parseRfc2822Date(raw: string): number | null {
  // Optional weekday: "Mon, "
  let s = cleanSingleLine(raw);
  const comma = s.indexOf(",");
  if (comma >= 0 && comma <= 10) {
    s = s.slice(comma + 1).trim();
  }
  const tokens = s.split(" ");
  if (tokens.length < 4) return null;

  const day = Number(tokens[0]);
  const monKey = tokens[1].slice(0, 3).toLowerCase();
  const yearRaw = tokens[2];
  if (!DIGITS_ONLY_RE.test(tokens[0]) || !hasOwn(MONTH_MAP, monKey) || !DIGITS_ONLY_RE.test(yearRaw)) {
    return null;
  }
  let year = Number(yearRaw);
  if (yearRaw.length === 2) {
    year += year >= 70 ? 1900 : 2000;
  }
  const month = MONTH_MAP[monKey];
  if (day < 1 || day > 31 || year < 0 || year > 9999) return null;

  const timeParts = tokens[3].split(":");
  if (timeParts.length < 2 || timeParts.length > 3) return null;
  const hour = Number(timeParts[0]);
  const min = Number(timeParts[1]);
  const sec = timeParts.length === 3 ? Number(timeParts[2]) : 0;
  if (
    !Number.isInteger(hour) ||
    !Number.isInteger(min) ||
    !Number.isInteger(sec) ||
    hour < 0 ||
    hour > 23 ||
    min < 0 ||
    min > 59 ||
    sec < 0 ||
    sec > 60
  ) {
    return null;
  }

  let offsetMin = 0;
  if (tokens.length >= 5) {
    const tzTok = tokens[4].trim();
    const tzLower = tzTok.toLowerCase();
    if (hasOwn(TZ_OFFSET_MINUTES, tzLower)) {
      offsetMin = TZ_OFFSET_MINUTES[tzLower];
    } else if (/^[+-]\d{4}$/.test(tzTok)) {
      const sign = tzTok.charAt(0) === "-" ? -1 : 1;
      const tzh = Number(tzTok.slice(1, 3));
      const tzm = Number(tzTok.slice(3, 5));
      if (tzh <= 23 && tzm <= 59) {
        offsetMin = sign * (tzh * 60 + tzm);
      }
    } else if (/^[+-]\d{2}:\d{2}$/.test(tzTok)) {
      const sign = tzTok.charAt(0) === "-" ? -1 : 1;
      const tzh = Number(tzTok.slice(1, 3));
      const tzm = Number(tzTok.slice(4, 6));
      if (tzh <= 23 && tzm <= 59) {
        offsetMin = sign * (tzh * 60 + tzm);
      }
    }
  }
  const utcMs = Date.UTC(year, month, day, hour, min, Math.min(59, sec), 0) - offsetMin * 60000;
  return Number.isFinite(utcMs) ? utcMs : null;
}

function parseFeedDate(raw: string): { iso: string; ms: number } | null {
  const trimmed = cleanSingleLine(raw);
  if (!trimmed) return null;
  let ms = parseIso8601Date(trimmed);
  if (ms === null) {
    ms = parseRfc2822Date(trimmed);
  }
  if (ms === null) {
    const fallback = Date.parse(trimmed);
    if (Number.isFinite(fallback)) {
      ms = fallback;
    }
  }
  if (ms === null) return null;
  const iso = formatUtcMillis(ms);
  if (!iso) return null;
  return { iso, ms };
}

// --- RSS 2.0 & Atom 1.0 Feed Extraction ---

const KNOWN_TITLE_HTML_TAGS: Record<string, boolean> = {
  a: true,
  abbr: true,
  b: true,
  cite: true,
  code: true,
  del: true,
  div: true,
  em: true,
  font: true,
  i: true,
  ins: true,
  mark: true,
  p: true,
  q: true,
  s: true,
  script: true,
  small: true,
  span: true,
  strong: true,
  style: true,
  sub: true,
  sup: true,
  u: true,
};

function containsLikelyHtmlMarkup(raw: string): boolean {
  if (raw.indexOf("<") === -1) return false;
  const lower = raw.toLowerCase();
  let pos = 0;
  while (pos < lower.length) {
    const lt = lower.indexOf("<", pos);
    if (lt === -1) break;
    const gt = findHtmlTagEnd(lower, lt + 1);
    if (gt === -1) break;
    const inner = lower.slice(lt + 1, gt).trim();
    pos = gt + 1;
    if (!inner || inner.startsWith("/") || inner.startsWith("!") || inner.startsWith("?")) {
      continue;
    }
    let nameEnd = 0;
    while (nameEnd < inner.length) {
      const c = inner.charCodeAt(nameEnd);
      if (isXmlSpace(c) || c === 0x2f) break;
      nameEnd += 1;
    }
    const tag = inner.slice(0, nameEnd);
    if (tag === "br" || tag === "hr" || tag === "img") {
      return true;
    }
    if (hasOwn(KNOWN_TITLE_HTML_TAGS, tag)) {
      if (lower.indexOf("</" + tag, gt + 1) !== -1) {
        return true;
      }
    }
  }
  return false;
}

function extractAtomTextNode(
  node: XmlNode | null,
  parentBaseUrl: string,
  allowMarkdown: boolean
): { text: string; isMarkdown: boolean } {
  if (!node) return { text: "", isMarkdown: false };
  const baseUrl = resolveElementBase(node, parentBaseUrl);
  const rawType = (node.attrs["type"] || "text").trim().toLowerCase();
  if (rawType === "xhtml" || rawType === "application/xhtml+xml") {
    const md = normalizeMarkdownWhitespace(
      xhtmlNodeToSafeMarkdown(node, baseUrl, false, false, allowMarkdown)
    );
    return {
      text: allowMarkdown ? md : cleanSingleLine(md),
      isMarkdown: allowMarkdown,
    };
  }
  if (rawType === "html" || rawType === "text/html") {
    const md = htmlToSafeMarkdown(collectRawText(node), baseUrl, allowMarkdown);
    return {
      text: allowMarkdown ? md : cleanSingleLine(md),
      isMarkdown: allowMarkdown,
    };
  }
  const plain = collectRawText(node);
  return {
    text: allowMarkdown ? normalizeMarkdownWhitespace(plain) : cleanSingleLine(plain),
    isMarkdown: false,
  };
}

function buildCanonicalItemKey(
  guid: string,
  normalizedLink: string,
  fullNormalizedTitle: string,
  publishedAt: string | null
): string {
  if (guid) {
    return "guid:" + guid;
  }
  if (normalizedLink) {
    return "link:" + normalizedLink;
  }
  return "fallback:" + fullNormalizedTitle + "\n" + (publishedAt || "");
}

function finalizeParsedItem(
  feedHash: string,
  feedIndex: number,
  guid: string,
  resolvedLink: string,
  rawTitle: string,
  rawContent: string,
  contentType: "text/plain" | "text/markdown",
  published: { iso: string; ms: number } | null,
  updated: { iso: string; ms: number } | null,
  rawAuthor: string,
  rawCategories: string[]
): ParsedFeedItem {
  // Compute fallback key from FULL (pre-truncation) normalized title so long shared-prefix titles
  // never collide, while display title is truncated safely to MAX_TITLE_BYTES.
  const fullNormalizedTitle = cleanSingleLine(rawTitle);
  const safeTitle = truncateUTF8Bytes(
    fullNormalizedTitle || resolvedLink || guid || "（无标题）",
    MAX_TITLE_BYTES,
    "…"
  );
  const safeContent = truncateUTF8Bytes(
    rawContent,
    MAX_CONTENT_BYTES,
    "\n\n…（内容过长已截断）"
  );
  const safeAuthor = truncateUTF8Bytes(cleanSingleLine(rawAuthor), MAX_AUTHOR_BYTES, "…");
  const normalizedLink = resolvedLink ? normalizeUrlForKey(resolvedLink) : "";

  const catSeen = newNullProtoMap<boolean>();
  const categories: string[] = [];
  for (let i = 0; i < rawCategories.length && categories.length < MAX_CATEGORIES; i++) {
    const c = truncateUTF8Bytes(cleanSingleLine(rawCategories[i]), MAX_CATEGORY_BYTES, "…");
    if (!c) continue;
    const key = c.toLowerCase();
    if (hasOwn(catSeen, key)) continue;
    catSeen[key] = true;
    categories.push(c);
  }

  const publishedAt = published ? published.iso : null;
  const publishedMs = published ? published.ms : null;
  const updatedAt = updated ? updated.iso : null;
  const updatedMs = updated ? updated.ms : null;
  const occurredAt = updatedAt || publishedAt;
  const effectiveMs = publishedMs !== null ? publishedMs : updatedMs;

  const canonicalItemKey = buildCanonicalItemKey(
    guid,
    normalizedLink,
    fullNormalizedTitle || "（无标题）",
    publishedAt || updatedAt
  );
  const itemHash = host.crypto.sha256(canonicalItemKey).slice(0, 24);
  const entityKey = "rss:" + feedHash + ":" + itemHash;

  const observedHash = host.crypto.sha256(
    JSON.stringify({
      title: safeTitle,
      content: safeContent,
      link: normalizedLink,
      author: safeAuthor,
      categories,
    })
  );

  return {
    feedIndex,
    guid,
    link: resolvedLink,
    normalizedLink,
    title: safeTitle,
    content: safeContent,
    contentType,
    publishedAt,
    publishedMs,
    updatedAt,
    updatedMs,
    occurredAt,
    effectiveMs,
    author: safeAuthor,
    categories,
    entityKey,
    observedHash,
  };
}

function parseRss2Feed(
  root: XmlNode,
  truncatedItemsCount: number,
  finalRespUrl: string,
  cfg: PluginConfig
): ParsedFeed {
  const rssBaseUrl = resolveElementBase(root, finalRespUrl);
  const channel = findFirstChildNS(root, "", "channel");
  if (!channel) {
    throw new Error("RSS 2.0 解析失败：缺少 <channel> 元素");
  }
  const channelBaseUrl = resolveElementBase(channel, rssBaseUrl);
  const titleNode = findFirstChildNS(channel, "", "title");
  const feedTitle = cleanSingleLine(titleNode ? collectRawText(titleNode) : "") || cfg.feed_url;

  const itemNodes = findAllChildrenNS(channel, "", "item");
  const seenKeys = newNullProtoMap<boolean>();
  const items: ParsedFeedItem[] = [];
  let duplicateGuidCount = 0;

  for (let i = 0; i < itemNodes.length; i++) {
    const itemNode = itemNodes[i];
    const itemBaseUrl = resolveElementBase(itemNode, channelBaseUrl);
    const guidNode = findFirstChildNS(itemNode, "", "guid");
    const guid = cleanSingleLine(guidNode ? collectRawText(guidNode) : "");
    const guidIsPermaLink = guidNode ? (guidNode.attrs["ispermalink"] || "true").toLowerCase() !== "false" : false;

    const linkNode = findFirstChildNS(itemNode, "", "link");
    let rawLink = cleanSingleLine(linkNode ? collectRawText(linkNode) : "");
    let linkBaseUrl = resolveElementBase(linkNode, itemBaseUrl);
    if (!rawLink && guid && guidIsPermaLink) {
      rawLink = guid;
      linkBaseUrl = resolveElementBase(guidNode, itemBaseUrl);
    }
    const resolvedLink = rawLink ? resolveRelativeHttpUrl(rawLink, linkBaseUrl) : "";

    const itemTitleNode = findFirstChildNS(itemNode, "", "title");
    const titleBaseUrl = resolveElementBase(itemTitleNode, itemBaseUrl);
    const rawTitleText = itemTitleNode ? collectRawText(itemTitleNode) : "";
    const cleanTitle = containsLikelyHtmlMarkup(rawTitleText)
      ? cleanSingleLine(htmlToSafeMarkdown(rawTitleText, titleBaseUrl, false))
      : rawTitleText;

    const encodedNode = findFirstChildNS(itemNode, NS_RSS_CONTENT, "encoded");
    const descNode = findFirstChildNS(itemNode, "", "description");
    const encodedRaw = encodedNode ? collectRawText(encodedNode).trim() : "";
    const descRaw = descNode ? collectRawText(descNode).trim() : "";
    const chosenBody = encodedRaw || descRaw;
    const bodyBaseUrl = resolveElementBase(encodedRaw ? encodedNode : descNode, itemBaseUrl);
    const isMarkdownBody = Boolean(chosenBody && chosenBody.indexOf("<") !== -1);
    const contentType: "text/plain" | "text/markdown" = isMarkdownBody ? "text/markdown" : "text/plain";
    const content = chosenBody ? htmlToSafeMarkdown(chosenBody, bodyBaseUrl, isMarkdownBody) : "";

    const pubDateNode = findFirstChildNS(itemNode, "", "pubdate");
    const dcDateNode = findFirstChildNS(itemNode, NS_DC, "date");
    const atomUpdatedNode = findFirstChildNS(itemNode, NS_ATOM, "updated");
    const published =
      (pubDateNode ? parseFeedDate(collectRawText(pubDateNode)) : null) ||
      (dcDateNode ? parseFeedDate(collectRawText(dcDateNode)) : null);
    const updated = atomUpdatedNode ? parseFeedDate(collectRawText(atomUpdatedNode)) : published;

    const authorNode = findFirstChildNS(itemNode, "", "author");
    const creatorNode = findFirstChildNS(itemNode, NS_DC, "creator");
    const rawAuthor = (creatorNode ? collectRawText(creatorNode) : "") || (authorNode ? collectRawText(authorNode) : "");

    const catNodes = findAllChildrenNS(itemNode, "", "category");
    const cats: string[] = [];
    for (let c = 0; c < catNodes.length; c++) {
      cats.push(collectRawText(catNodes[c]));
    }

    const parsedItem = finalizeParsedItem(
      cfg.feed_hash,
      i,
      guid,
      resolvedLink,
      cleanTitle,
      content,
      contentType,
      published,
      updated,
      rawAuthor,
      cats
    );

    if (hasOwn(seenKeys, parsedItem.entityKey)) {
      duplicateGuidCount += 1;
      continue;
    }
    seenKeys[parsedItem.entityKey] = true;
    items.push(parsedItem);
  }

  return {
    format: "rss2",
    title: feedTitle,
    items,
    totalItemCount: itemNodes.length + truncatedItemsCount,
    truncatedCount: truncatedItemsCount,
    duplicateGuidCount,
  };
}

function selectAtomAlternateLinkNode(entryNode: XmlNode): XmlNode | null {
  const linkNodes = findAllChildrenNS(entryNode, NS_ATOM, "link");
  let fallbackNode: XmlNode | null = null;
  let firstAlternateNode: XmlNode | null = null;
  for (let i = 0; i < linkNodes.length; i++) {
    const ln = linkNodes[i];
    const href = (ln.attrs["href"] || "").trim();
    if (!href) continue;
    const rel = (ln.attrs["rel"] || "alternate").trim().toLowerCase();
    const mime = (ln.attrs["type"] || "").trim().toLowerCase();
    if (rel === "alternate" || rel === "") {
      if (mime === "" || mime === "text/html" || mime === "application/xhtml+xml") {
        return ln;
      }
      if (!firstAlternateNode) {
        firstAlternateNode = ln;
      }
    } else if (!fallbackNode && rel !== "self" && rel !== "enclosure" && rel !== "replies") {
      fallbackNode = ln;
    }
  }
  return firstAlternateNode || fallbackNode;
}

function extractAtomAuthorName(container: XmlNode): string {
  const authorNode = findFirstChildNS(container, NS_ATOM, "author");
  if (!authorNode) return "";
  const nameNode = findFirstChildNS(authorNode, NS_ATOM, "name");
  if (nameNode) {
    return cleanSingleLine(collectRawText(nameNode));
  }
  return cleanSingleLine(collectRawText(authorNode));
}

function parseAtom1Feed(
  root: XmlNode,
  truncatedItemsCount: number,
  finalRespUrl: string,
  cfg: PluginConfig
): ParsedFeed {
  const feedBaseUrl = resolveElementBase(root, finalRespUrl);

  const feedTitleRes = extractAtomTextNode(findFirstChildNS(root, NS_ATOM, "title"), feedBaseUrl, false);
  const feedTitle = feedTitleRes.text || cfg.feed_url;
  const feedAuthor = extractAtomAuthorName(root);

  const entryNodes = findAllChildrenNS(root, NS_ATOM, "entry");
  const seenKeys = newNullProtoMap<boolean>();
  const items: ParsedFeedItem[] = [];
  let duplicateGuidCount = 0;

  for (let i = 0; i < entryNodes.length; i++) {
    const entry = entryNodes[i];
    const entryBaseUrl = resolveElementBase(entry, feedBaseUrl);

    const idNode = findFirstChildNS(entry, NS_ATOM, "id");
    const entryId = cleanSingleLine(idNode ? collectRawText(idNode) : "");

    const linkNode = selectAtomAlternateLinkNode(entry);
    const rawHref = linkNode ? (linkNode.attrs["href"] || "").trim() : "";
    const linkBaseUrl = resolveElementBase(linkNode, entryBaseUrl);
    const resolvedLink = rawHref ? resolveRelativeHttpUrl(rawHref, linkBaseUrl) : "";

    const titleRes = extractAtomTextNode(findFirstChildNS(entry, NS_ATOM, "title"), entryBaseUrl, false);

    const contentNode = findFirstChildNS(entry, NS_ATOM, "content");
    const summaryNode = findFirstChildNS(entry, NS_ATOM, "summary");
    const contentRes = extractAtomTextNode(contentNode, entryBaseUrl, true);
    const summaryRes = extractAtomTextNode(summaryNode, entryBaseUrl, true);
    const chosenBody = contentRes.text ? contentRes : summaryRes;

    const publishedNode = findFirstChildNS(entry, NS_ATOM, "published");
    const updatedNode = findFirstChildNS(entry, NS_ATOM, "updated");
    const published = publishedNode ? parseFeedDate(collectRawText(publishedNode)) : null;
    const updated = updatedNode ? parseFeedDate(collectRawText(updatedNode)) : null;

    const author = extractAtomAuthorName(entry) || feedAuthor;

    const catNodes = findAllChildrenNS(entry, NS_ATOM, "category");
    const cats: string[] = [];
    for (let c = 0; c < catNodes.length; c++) {
      const term = (catNodes[c].attrs["term"] || "").trim();
      const label = (catNodes[c].attrs["label"] || "").trim();
      const fallbackText = collectRawText(catNodes[c]).trim();
      if (term) {
        cats.push(term);
      } else if (label) {
        cats.push(label);
      } else if (fallbackText) {
        cats.push(fallbackText);
      }
    }

    const parsedItem = finalizeParsedItem(
      cfg.feed_hash,
      i,
      entryId,
      resolvedLink,
      titleRes.text,
      chosenBody.text,
      chosenBody.isMarkdown ? "text/markdown" : "text/plain",
      published,
      updated,
      author,
      cats
    );

    if (hasOwn(seenKeys, parsedItem.entityKey)) {
      duplicateGuidCount += 1;
      continue;
    }
    seenKeys[parsedItem.entityKey] = true;
    items.push(parsedItem);
  }

  return {
    format: "atom1",
    title: feedTitle,
    items,
    totalItemCount: entryNodes.length + truncatedItemsCount,
    truncatedCount: truncatedItemsCount,
    duplicateGuidCount,
  };
}

function parseFeedXml(xmlText: string, finalRespUrl: string, cfg: PluginConfig): ParsedFeed {
  const doc = parseXmlDocument(xmlText);
  if (doc.root.localName === "rss" && doc.root.nsUri === "") {
    return parseRss2Feed(doc.root, doc.truncatedItemsCount, finalRespUrl, cfg);
  }
  if (doc.root.localName === "feed" && doc.root.nsUri === NS_ATOM) {
    return parseAtom1Feed(doc.root, doc.truncatedItemsCount, finalRespUrl, cfg);
  }
  if (doc.root.localName === "feed") {
    throw new Error(
      "不支持的 Feed 格式：根元素 <" +
        doc.root.rawName +
        "> 的命名空间 \"" +
        doc.root.nsUri +
        "\" 不是 Atom 1.0（期望 " +
        NS_ATOM +
        "）"
    );
  }
  throw new Error(
    "不支持的 Feed 格式：根元素 <" +
      doc.root.rawName +
      "> 不是 RSS 2.0 (<rss>) 或 Atom 1.0 (<feed xmlns=\"" +
      NS_ATOM +
      "\">)"
  );
}

// --- HTTP Fetch with Actionable Redirect/Security Error Diagnostics ---

function extractErrorPhase(err: unknown): string {
  if (!err || typeof err !== "object") return "";
  const obj = err as { error_phase?: unknown; code?: unknown };
  if (typeof obj.error_phase === "string" && obj.error_phase) return obj.error_phase;
  if (typeof obj.code === "string" && obj.code) return obj.code;
  return "";
}

function extractErrorMessage(err: unknown): string {
  if (err && typeof err === "object" && typeof (err as { message?: unknown }).message === "string") {
    return (err as { message: string }).message;
  }
  return String(err);
}

function extractDeniedHostFromMessage(msg: string): string {
  const m = /host "([^"]+)" is not allowed/i.exec(msg);
  return m && m[1] ? m[1] : "";
}

function fetchFeedBytes(
  cfg: PluginConfig,
  conditional: { etag: string | null; lastModified: string | null } | null
): HttpBytesResponse {
  const headers: Record<string, string> = {
    Accept: FEED_ACCEPT_HEADER,
    "User-Agent": FEED_USER_AGENT,
  };
  if (conditional) {
    if (conditional.etag) {
      headers["If-None-Match"] = conditional.etag;
    }
    if (conditional.lastModified) {
      headers["If-Modified-Since"] = conditional.lastModified;
    }
  }

  try {
    return host.http.request({
      url: cfg.feed_url,
      method: "GET",
      asBytes: true,
      headers,
    }) as HttpBytesResponse;
  } catch (err) {
    const phase = extractErrorPhase(err);
    const msg = extractErrorMessage(err);
    if (phase === "domain_denied" || msg.indexOf("domain_denied") !== -1) {
      const deniedHost = extractDeniedHostFromMessage(msg);
      if (deniedHost && deniedHost.toLowerCase() !== cfg.feed_host.toLowerCase()) {
        throw new Error(
          "跨主机重定向被安全策略拒绝（domain_denied：跳转目标主机 " +
            deniedHost +
            " 不在已授权域名 " +
            cfg.feed_host +
            " 内）。请将配置项 feed_url 更新为最终规范主机 URL 后重试。"
        );
      }
      throw new Error(
        "订阅源域名被安全策略拒绝（domain_denied）：" +
          msg +
          "。请确认 feed_url 已指向最终规范主机 URL 并重新授权。"
      );
    }
    if (phase === "ssrf_blocked" || msg.indexOf("ssrf_blocked") !== -1) {
      throw new Error("订阅源地址被 SSRF 安全策略拦截（禁止访问私网、回环或元数据地址）：" + msg);
    }
    if (phase === "redirect_blocked" || msg.indexOf("redirect_blocked") !== -1) {
      throw new Error("订阅源重定向被拦截（可能超出最大跳转次数或策略受限）：" + msg);
    }
    throw err;
  }
}

// --- Checkpoint Parsing & Bounded Suppressed Keys ---

function parseCheckpoint(raw: unknown, currentFeedHash: string): {
  cp: RssCheckpoint;
  feedChanged: boolean;
} {
  const fresh: RssCheckpoint = {
    schema_version: 1,
    feed_hash: currentFeedHash,
    etag: null,
    last_modified: null,
    baseline_initialized: false,
    suppressed_keys: [],
  };
  if (!raw || typeof raw !== "object") {
    return { cp: fresh, feedChanged: false };
  }
  const obj = raw as Record<string, unknown>;
  const savedHash = typeof obj["feed_hash"] === "string" ? obj["feed_hash"] : "";
  if (!savedHash || savedHash !== currentFeedHash) {
    return { cp: fresh, feedChanged: savedHash !== "" };
  }
  const etag = typeof obj["etag"] === "string" && obj["etag"].trim() !== "" ? obj["etag"].trim() : null;
  const lastModified =
    typeof obj["last_modified"] === "string" && obj["last_modified"].trim() !== ""
      ? obj["last_modified"].trim()
      : null;
  const baselineInit = obj["baseline_initialized"] === true;

  const suppressed: string[] = [];
  const seen = newNullProtoMap<boolean>();
  if (Array.isArray(obj["suppressed_keys"])) {
    const rawKeys = obj["suppressed_keys"] as unknown[];
    for (let i = 0; i < rawKeys.length; i++) {
      const k = rawKeys[i];
      if (typeof k !== "string" || !k || hasOwn(seen, k)) continue;
      seen[k] = true;
      suppressed.push(k);
    }
  }
  const boundedSuppressed =
    suppressed.length > MAX_SUPPRESSED_KEYS
      ? suppressed.slice(suppressed.length - MAX_SUPPRESSED_KEYS)
      : suppressed;

  const cpOut: RssCheckpoint = {
    schema_version: 1,
    feed_hash: currentFeedHash,
    etag,
    last_modified: lastModified,
    baseline_initialized: baselineInit,
    suppressed_keys: boundedSuppressed,
  };
  if (!baselineInit) {
    const rawCutoff = obj["initial_scan_cutoff_ms"];
    if (typeof rawCutoff === "number" && Number.isFinite(rawCutoff) && rawCutoff >= 0) {
      cpOut.initial_scan_cutoff_ms = Math.floor(rawCutoff);
    } else if (rawCutoff === null) {
      cpOut.initial_scan_cutoff_ms = null;
    }
    const rawEmitted = obj["initial_scan_emitted"];
    if (typeof rawEmitted === "number" && Number.isFinite(rawEmitted) && rawEmitted >= 0) {
      cpOut.initial_scan_emitted = Math.floor(rawEmitted);
    }
    if (Array.isArray(obj["initial_pending_keys"])) {
      const pendingOut: string[] = [];
      const pSeen = newNullProtoMap<boolean>();
      const rawPending = obj["initial_pending_keys"] as unknown[];
      for (let i = 0; i < rawPending.length && pendingOut.length < MAX_FEED_ITEMS; i++) {
        const k = rawPending[i];
        if (typeof k !== "string" || !k || hasOwn(pSeen, k)) continue;
        pSeen[k] = true;
        pendingOut.push(k);
      }
      cpOut.initial_pending_keys = pendingOut;
    }
  }

  return {
    cp: cpOut,
    feedChanged: false,
  };
}

function mergeSuppressedKeysLRU(existing: string[], touchedOrAdded: string[]): string[] {
  if (touchedOrAdded.length === 0) {
    return existing.length > MAX_SUPPRESSED_KEYS
      ? existing.slice(existing.length - MAX_SUPPRESSED_KEYS)
      : existing.slice();
  }
  const existingSet = newNullProtoMap<boolean>();
  for (let i = 0; i < existing.length; i++) {
    existingSet[existing[i]] = true;
  }
  let hasNew = false;
  for (let i = 0; i < touchedOrAdded.length; i++) {
    const k = touchedOrAdded[i];
    if (k && !hasOwn(existingSet, k)) {
      hasNew = true;
      break;
    }
  }
  // Avoid unnecessary checkpoint rewrites when all touched keys are already tracked well below capacity.
  if (!hasNew && existing.length < MAX_SUPPRESSED_KEYS) {
    return existing.slice();
  }

  const touchedSet = newNullProtoMap<boolean>();
  const touchedDedup: string[] = [];
  for (let i = 0; i < touchedOrAdded.length; i++) {
    const k = touchedOrAdded[i];
    if (!k || hasOwn(touchedSet, k)) continue;
    touchedSet[k] = true;
    touchedDedup.push(k);
  }
  const out: string[] = [];
  for (let i = 0; i < existing.length; i++) {
    const k = existing[i];
    if (!k || hasOwn(touchedSet, k)) continue;
    out.push(k);
  }
  for (let i = 0; i < touchedDedup.length; i++) {
    out.push(touchedDedup[i]);
  }
  if (out.length > MAX_SUPPRESSED_KEYS) {
    return out.slice(out.length - MAX_SUPPRESSED_KEYS);
  }
  return out;
}

function checkpointsEqual(a: RssCheckpoint, b: RssCheckpoint): boolean {
  const aPend = a.initial_pending_keys || [];
  const bPend = b.initial_pending_keys || [];
  if (
    a.schema_version !== b.schema_version ||
    a.feed_hash !== b.feed_hash ||
    a.etag !== b.etag ||
    a.last_modified !== b.last_modified ||
    a.baseline_initialized !== b.baseline_initialized ||
    a.initial_scan_cutoff_ms !== b.initial_scan_cutoff_ms ||
    a.initial_scan_emitted !== b.initial_scan_emitted ||
    aPend.length !== bPend.length ||
    a.suppressed_keys.length !== b.suppressed_keys.length
  ) {
    return false;
  }
  for (let i = 0; i < aPend.length; i++) {
    if (aPend[i] !== bPend[i]) return false;
  }
  for (let i = 0; i < a.suppressed_keys.length; i++) {
    if (a.suppressed_keys[i] !== b.suppressed_keys[i]) return false;
  }
  return true;
}

// --- Entity Lookup & Multi-Batch Atomic Final-ETag Commit ---

function lookupEntitiesBatched(keys: string[]): Record<string, EntityLookupSnapshot> {
  const out = newNullProtoMap<EntityLookupSnapshot>();
  const seen = newNullProtoMap<boolean>();
  const unique: string[] = [];
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    if (!k || hasOwn(seen, k)) continue;
    seen[k] = true;
    unique.push(k);
  }
  let idx = 0;
  while (idx < unique.length) {
    const chunk: string[] = [];
    let chunkBytes = 0;
    while (idx < unique.length && chunk.length < MAX_LOOKUP_KEYS) {
      const k = unique[idx];
      const kb = utf8ByteLength(k);
      if (chunk.length > 0 && chunkBytes + kb > MAX_LOOKUP_CHUNK_BYTES) {
        break;
      }
      chunk.push(k);
      chunkBytes += kb;
      idx += 1;
    }
    const found = host.entities.lookup(chunk) as Record<string, EntityLookupSnapshot> | null;
    if (found && typeof found === "object") {
      const fKeys = Object.keys(found);
      for (let j = 0; j < fKeys.length; j++) {
        const fk = fKeys[j];
        const snap = found[fk];
        if (snap && typeof snap === "object") {
          out[fk] = {
            state: typeof snap.state === "string" ? snap.state : "",
            hash: typeof snap.hash === "string" ? snap.hash : "",
            seq: typeof snap.seq === "number" && Number.isFinite(snap.seq) ? Math.floor(snap.seq) : 0,
          };
        }
      }
    }
  }
  return out;
}

function buildEmitPayload(
  feed: ParsedFeed,
  cfg: PluginConfig,
  item: ParsedFeedItem,
  change: ObservationChange
): EntityEmitPayload {
  const metadata: Record<string, unknown> = {
    provider: "rss",
    feed_format: feed.format,
    feed_title: feed.title,
    feed_url: cfg.feed_url,
    feed_hash: cfg.feed_hash,
  };
  if (item.author) metadata["author"] = item.author;
  if (item.categories.length > 0) metadata["categories"] = item.categories;
  if (item.guid) metadata["guid"] = item.guid;
  if (item.publishedAt) metadata["published_at"] = item.publishedAt;
  if (item.updatedAt) metadata["updated_at"] = item.updatedAt;

  const emit: EntityEmitPayload = {
    change,
    kind: feed.format === "atom1" ? "atom.entry" : "rss.item",
    title: item.title,
    content: item.content,
    content_type: item.contentType,
    metadata,
  };
  if (item.occurredAt) {
    emit.occurred_at = item.occurredAt;
  }
  if (item.link) {
    emit.original_url = item.link;
  }
  return emit;
}

function ensureEntryFitsSingleBatch(entry: EntityBatchEntry): EntityBatchEntry {
  const singleCap = MAX_BATCH_BYTES - 2;
  if (serializedEntryBytes(entry) <= singleCap || !entry.emit) {
    return entry;
  }
  const reducedMeta: Record<string, unknown> = {
    provider: "rss",
    feed_hash: entry.emit.metadata["feed_hash"],
  };
  const reducedEmit: EntityEmitPayload = {
    change: entry.emit.change,
    kind: entry.emit.kind,
    title: truncateUTF8Bytes(entry.emit.title, MAX_TITLE_BYTES, "…"),
    content: truncateUTF8Bytes(entry.emit.content, 16384, "\n\n…（内容过长已截断）"),
    content_type: entry.emit.content_type,
    metadata: reducedMeta,
  };
  if (entry.emit.occurred_at) {
    reducedEmit.occurred_at = entry.emit.occurred_at;
  }
  if (entry.emit.original_url) {
    reducedEmit.original_url = entry.emit.original_url;
  }
  const reduced: EntityBatchEntry = {
    entity_key: entry.entity_key,
    observed: entry.observed,
    emit: reducedEmit,
  };
  if (entry.expect) {
    reduced.expect = entry.expect;
  }
  return reduced;
}

function splitEntriesIntoBatches(entries: EntityBatchEntry[]): EntityBatchEntry[][] {
  const batches: EntityBatchEntry[][] = [];
  let cur: EntityBatchEntry[] = [];
  let curEmitCount = 0;
  let curBytes = 2; // "[]"

  for (let i = 0; i < entries.length; i++) {
    const safeEntry = ensureEntryFitsSingleBatch(entries[i]);
    const hasEmit = safeEntry.emit != null;
    const entryBytes = serializedEntryBytes(safeEntry);
    const addedBytes = (cur.length === 0 ? 0 : 1) + entryBytes;

    if (
      cur.length > 0 &&
      (cur.length >= MAX_BATCH_ENTRY_COUNT ||
        (hasEmit && curEmitCount >= MAX_BATCH_EMIT_COUNT) ||
        curBytes + addedBytes > MAX_BATCH_BYTES)
    ) {
      batches.push(cur);
      cur = [];
      curEmitCount = 0;
      curBytes = 2;
    }

    cur.push(safeEntry);
    if (hasEmit) curEmitCount += 1;
    curBytes += (cur.length === 1 ? 0 : 1) + entryBytes;
  }
  if (cur.length > 0) {
    batches.push(cur);
  }
  return batches;
}

// --- Exported Hooks: testConnection & sync ---

function formatRssNon200Error(
  status: number,
  headers: Record<string, string> | undefined,
  suffix: string
): string {
  if (status === 429) {
    const ra = getHeaderCI(headers, "retry-after").trim();
    let waitHint = "";
    if (ra !== "") {
      if (/^\d+$/.test(ra)) {
        const secs = Number(ra);
        if (Number.isFinite(secs) && secs > 0) {
          waitHint = "，建议约 " + Math.ceil(secs) + " 秒后重试";
        }
      } else {
        const targetMs = Date.parse(ra);
        if (Number.isFinite(targetMs)) {
          const deltaSec = Math.ceil((targetMs - Date.now()) / 1000);
          if (deltaSec > 0) {
            waitHint = "，建议约 " + deltaSec + " 秒后重试";
          }
        }
      }
    }
    return "订阅源触发限流（HTTP 429）" + (waitHint || "，请稍后重试") + suffix;
  }
  return "订阅源返回 HTTP " + status + suffix;
}

export async function testConnection(): Promise<Record<string, unknown>> {
  const cfg = loadConfig();
  // Read-only GET without conditional headers; never calls host.entities.lookup or host.commitBatch.
  const resp = fetchFeedBytes(cfg, null);
  if (resp.status !== 200) {
    throw new Error(formatRssNon200Error(resp.status, resp.headers, resp.status === 429 ? "" : "（期望 HTTP 200）"));
  }
  const contentType = getHeaderCI(resp.headers, "content-type");
  const rawBytes = resp.body_bytes || resp.body;
  const decoded = decodeFeedBytes(rawBytes, contentType);
  const finalUrl = resp.url || cfg.feed_url;
  const parsed = parseFeedXml(decoded.text, finalUrl, cfg);

  const formatLabel = parsed.format === "atom1" ? "Atom 1.0" : "RSS 2.0";
  let summary =
    "格式: " +
    formatLabel +
    " · 标题: " +
    parsed.title +
    " · 共 " +
    parsed.totalItemCount +
    " 条";
  if (parsed.truncatedCount > 0) {
    summary += "（已截断 " + parsed.truncatedCount + " 条）";
  }

  const out: Record<string, unknown> = {
    ok: true,
    status: resp.status,
    format: parsed.format,
    feed_title: parsed.title,
    item_count: parsed.totalItemCount,
    message: summary,
  };
  if (parsed.truncatedCount > 0) {
    out["processed_items"] = parsed.items.length;
    out["truncated_items"] = parsed.truncatedCount;
  }
  return out;
}

export async function sync(ctx?: SyncContext): Promise<Record<string, unknown>> {
  const cfg = loadConfig();
  let currentRev =
    ctx && typeof ctx.revision === "number" && Number.isFinite(ctx.revision) && ctx.revision >= 0
      ? Math.floor(ctx.revision)
      : 0;

  const { cp: prevCP, feedChanged } = parseCheckpoint(ctx ? ctx.checkpoint : null, cfg.feed_hash);
  if (feedChanged) {
    host.log(
      "info",
      "rss-source: feed_url changed (new feed_hash=" +
        cfg.feed_hash +
        "); discarding previous ETag/Last-Modified and baseline suppression state"
    );
  }

  // Only send conditional validators when feed_hash matches AND baseline was previously finalized.
  const conditional =
    prevCP.baseline_initialized && (prevCP.etag || prevCP.last_modified)
      ? { etag: prevCP.etag, lastModified: prevCP.last_modified }
      : null;

  const resp = fetchFeedBytes(cfg, conditional);

  // 304 Not Modified: zero parsing, zero lookup, zero commitBatch writes.
  if (resp.status === 304) {
    host.log("info", "rss-source: HTTP 304 Not Modified for feed_hash=" + cfg.feed_hash);
    return {
      committed: 0,
      deduplicated: 0,
      observed_updated: 0,
      revision: currentRev,
      not_modified: true,
    };
  }
  if (resp.status !== 200) {
    throw new Error(formatRssNon200Error(resp.status, resp.headers, "（未推进 checkpoint）"));
  }

  const contentType = getHeaderCI(resp.headers, "content-type");
  const rawBytes = resp.body_bytes || resp.body;
  const decoded = decodeFeedBytes(rawBytes, contentType);
  const finalUrl = resp.url || cfg.feed_url;
  const parsed = parseFeedXml(decoded.text, finalUrl, cfg);

  if (parsed.truncatedCount > 0) {
    host.log(
      "warn",
      "rss-source: feed exceeded max item limit (" +
        MAX_FEED_ITEMS +
        "); processed " +
        (parsed.totalItemCount - parsed.truncatedCount) +
        " of " +
        parsed.totalItemCount +
        " items (truncated " +
        parsed.truncatedCount +
        " items)"
    );
  }

  const nextEtagRaw = getHeaderCI(resp.headers, "etag").trim();
  const nextLastModRaw = getHeaderCI(resp.headers, "last-modified").trim();
  const nextEtag = nextEtagRaw !== "" ? nextEtagRaw : null;
  const nextLastModified = nextLastModRaw !== "" ? nextLastModRaw : null;

  // Lookup all candidate entity keys in <= 100 chunks.
  const allKeys: string[] = [];
  for (let i = 0; i < parsed.items.length; i++) {
    allKeys.push(parsed.items[i].entityKey);
  }
  const existingMap = lookupEntitiesBatched(allKeys);

  const entries: EntityBatchEntry[] = [];
  const touchedOrAddedSuppressed: string[] = [];
  let suppressedCountThisRun = 0;

  let lockedInitialCutoffMs: number | null = null;
  let priorInitialEmitted = 0;

  if (!prevCP.baseline_initialized) {
    // Initial scan: sort newest-first (items with valid timestamp ordered descending, tie-breaking by
    // feed order; undated items follow dated items in feed order) so max_initial_items and
    // initial_lookback_hours deterministically pick the newest items and suppress the rest.
    const sorted = parsed.items.slice();
    sorted.sort((a, b) => {
      const aHas = a.effectiveMs !== null;
      const bHas = b.effectiveMs !== null;
      if (aHas && bHas) {
        if ((b.effectiveMs as number) !== (a.effectiveMs as number)) {
          return (b.effectiveMs as number) - (a.effectiveMs as number);
        }
        return a.feedIndex - b.feedIndex;
      }
      if (aHas !== bHas) {
        return aHas ? -1 : 1;
      }
      return a.feedIndex - b.feedIndex;
    });

    // Reuse locked initial scan cutoff & emitted count across interrupted multi-batch retries
    // so clock drift past the lookback boundary never drops remaining items into suppressed_keys.
    if (cfg.initial_lookback_hours > 0) {
      if (
        typeof prevCP.initial_scan_cutoff_ms === "number" &&
        Number.isFinite(prevCP.initial_scan_cutoff_ms)
      ) {
        lockedInitialCutoffMs = prevCP.initial_scan_cutoff_ms;
      } else {
        lockedInitialCutoffMs = Date.now() - cfg.initial_lookback_hours * 3600000;
      }
    } else {
      lockedInitialCutoffMs = null;
    }
    priorInitialEmitted =
      typeof prevCP.initial_scan_emitted === "number" &&
      Number.isFinite(prevCP.initial_scan_emitted) &&
      prevCP.initial_scan_emitted > 0
        ? Math.floor(prevCP.initial_scan_emitted)
        : 0;

    const resumingInitialScan =
      Array.isArray(prevCP.initial_pending_keys) || priorInitialEmitted > 0;
    const selectedOrder: ParsedFeedItem[] = [];

    if (resumingInitialScan) {
      // Resuming an interrupted multi-batch initial scan:
      // 1) All originally-selected uncommitted initial_pending_keys MUST be emitted (never evicted by
      //    newly published items or clock drift past the lookback edge).
      // 2) Previously suppressed historical keys remain suppressed (zero backfill).
      // 3) Genuinely new items published after the initial scan began (not in existing, pending, or
      //    suppressed, and within the locked lookback window) are also emitted so nothing is dropped.
      const prevPendingSet = newNullProtoMap<boolean>();
      const prevPendArr = prevCP.initial_pending_keys || [];
      for (let i = 0; i < prevPendArr.length; i++) {
        prevPendingSet[prevPendArr[i]] = true;
      }
      const prevSuppressedSet = newNullProtoMap<boolean>();
      for (let i = 0; i < prevCP.suppressed_keys.length; i++) {
        prevSuppressedSet[prevCP.suppressed_keys[i]] = true;
      }

      for (let i = 0; i < sorted.length; i++) {
        const item = sorted[i];
        const existing = hasOwn(existingMap, item.entityKey) ? existingMap[item.entityKey] : null;
        if (existing) {
          selectedOrder.push(item);
          continue;
        }
        if (hasOwn(prevPendingSet, item.entityKey)) {
          selectedOrder.push(item);
          continue;
        }
        if (hasOwn(prevSuppressedSet, item.entityKey)) {
          touchedOrAddedSuppressed.push(item.entityKey);
          suppressedCountThisRun += 1;
          continue;
        }
        const withinLookback =
          lockedInitialCutoffMs === null ||
          item.effectiveMs === null ||
          item.effectiveMs >= lockedInitialCutoffMs;
        if (withinLookback) {
          selectedOrder.push(item);
        } else {
          touchedOrAddedSuppressed.push(item.entityKey);
          suppressedCountThisRun += 1;
        }
      }
    } else {
      let selectedCount = 0;
      for (let i = 0; i < sorted.length; i++) {
        const item = sorted[i];
        const existing = hasOwn(existingMap, item.entityKey) ? existingMap[item.entityKey] : null;
        const withinLookback =
          lockedInitialCutoffMs === null ||
          item.effectiveMs === null ||
          item.effectiveMs >= lockedInitialCutoffMs;

        if (existing) {
          // Already tracked in DB (e.g. from RestoreSourceKey): never suppress.
          if (withinLookback && selectedCount < cfg.max_initial_items) {
            selectedCount += 1;
          }
          selectedOrder.push(item);
        } else if (withinLookback && selectedCount < cfg.max_initial_items) {
          selectedCount += 1;
          selectedOrder.push(item);
        } else {
          touchedOrAddedSuppressed.push(item.entityKey);
          suppressedCountThisRun += 1;
        }
      }
    }

    // Commit selected items oldest-to-newest (or reverse selectedOrder) so newest items have latest received_at.
    for (let i = selectedOrder.length - 1; i >= 0; i--) {
      const item = selectedOrder[i];
      const existing = hasOwn(existingMap, item.entityKey) ? existingMap[item.entityKey] : null;
      if (!existing) {
        entries.push({
          entity_key: item.entityKey,
          observed: { state: OBSERVED_STATE_PUBLISHED, hash: item.observedHash },
          expect: { exists: false },
          emit: buildEmitPayload(parsed, cfg, item, "created"),
        });
      } else if (existing.hash !== item.observedHash) {
        if (cfg.notify_on_content_updates) {
          entries.push({
            entity_key: item.entityKey,
            observed: { state: OBSERVED_STATE_PUBLISHED, hash: item.observedHash },
            expect: {
              exists: true,
              state: existing.state,
              hash: existing.hash,
              seq: existing.seq,
            },
            emit: buildEmitPayload(parsed, cfg, item, "update"),
          });
        } else {
          entries.push({
            entity_key: item.entityKey,
            observed: { state: OBSERVED_STATE_PUBLISHED, hash: item.observedHash },
            expect: {
              exists: true,
              state: existing.state,
              hash: existing.hash,
              seq: existing.seq,
            },
          });
        }
      }
    }
  } else {
    // Subsequent scan: baseline already initialized.
    const suppressedSet = newNullProtoMap<boolean>();
    for (let i = 0; i < prevCP.suppressed_keys.length; i++) {
      suppressedSet[prevCP.suppressed_keys[i]] = true;
    }

    for (let i = parsed.items.length - 1; i >= 0; i--) {
      const item = parsed.items[i];
      const existing = hasOwn(existingMap, item.entityKey) ? existingMap[item.entityKey] : null;
      if (existing) {
        if (existing.hash !== item.observedHash) {
          if (cfg.notify_on_content_updates) {
            entries.push({
              entity_key: item.entityKey,
              observed: { state: OBSERVED_STATE_PUBLISHED, hash: item.observedHash },
              expect: {
                exists: true,
                state: existing.state,
                hash: existing.hash,
                seq: existing.seq,
              },
              emit: buildEmitPayload(parsed, cfg, item, "update"),
            });
          } else {
            entries.push({
              entity_key: item.entityKey,
              observed: { state: OBSERVED_STATE_PUBLISHED, hash: item.observedHash },
              expect: {
                exists: true,
                state: existing.state,
                hash: existing.hash,
                seq: existing.seq,
              },
            });
          }
        }
        continue;
      }

      if (hasOwn(suppressedSet, item.entityKey)) {
        // Refresh hit suppressed key in LRU window and skip re-ingestion.
        touchedOrAddedSuppressed.push(item.entityKey);
        suppressedCountThisRun += 1;
        continue;
      }

      // Genuinely new item published after baseline.
      entries.push({
        entity_key: item.entityKey,
        observed: { state: OBSERVED_STATE_PUBLISHED, hash: item.observedHash },
        expect: { exists: false },
        emit: buildEmitPayload(parsed, cfg, item, "created"),
      });
    }
  }

  const nextSuppressedKeys = mergeSuppressedKeysLRU(
    prevCP.suppressed_keys,
    touchedOrAddedSuppressed
  );

  // Final checkpoint atomically published ONLY on the final batch commit
  // (clears intermediate initial_scan_cutoff_ms / initial_scan_emitted fields).
  const finalCP: RssCheckpoint = {
    schema_version: 1,
    feed_hash: cfg.feed_hash,
    etag: nextEtag,
    last_modified: nextLastModified,
    baseline_initialized: true,
    suppressed_keys: nextSuppressedKeys,
  };

  const batches = splitEntriesIntoBatches(entries);
  let totalCommitted = 0;
  let totalDeduplicated = 0;
  let totalObservedUpdated = 0;
  let cumulativeInitialEmitted = priorInitialEmitted;

  if (batches.length === 0) {
    if (feedChanged || !checkpointsEqual(prevCP, finalCP)) {
      const res = host.commitBatch([], finalCP, {
        expected_revision: currentRev,
      }) as CommitBatchResult;
      currentRev = res.revision;
    }
  } else {
    for (let b = 0; b < batches.length; b++) {
      const isFinal = b === batches.length - 1;
      let batchCreatedCount = 0;
      if (!isFinal && !prevCP.baseline_initialized) {
        const curBatch = batches[b];
        for (let k = 0; k < curBatch.length; k++) {
          const em = curBatch[k].emit;
          if (em && em.change === "created") {
            batchCreatedCount += 1;
          }
        }
      }
      // Intermediate checkpoint for non-final batches: NEVER publishes new ETag, new Last-Modified,
      // or baseline_initialized: true. During an incomplete initial baseline, persists the locked
      // initial_scan_cutoff_ms, cumulative initial_scan_emitted, remaining initial_pending_keys, and
      // initial suppressed_keys so dynamic feed updates during retry never evict pending items.
      let cpToWrite: RssCheckpoint;
      if (isFinal) {
        cpToWrite = finalCP;
      } else {
        const nextMidEmitted = cumulativeInitialEmitted + batchCreatedCount;
        const midCP: RssCheckpoint = {
          schema_version: 1,
          feed_hash: cfg.feed_hash,
          etag: prevCP.etag,
          last_modified: prevCP.last_modified,
          baseline_initialized: prevCP.baseline_initialized,
          suppressed_keys: prevCP.baseline_initialized
            ? prevCP.suppressed_keys.slice()
            : nextSuppressedKeys.slice(),
        };
        if (!prevCP.baseline_initialized) {
          const remainingPendingKeys: string[] = [];
          for (let remB = b + 1; remB < batches.length; remB++) {
            const remBatch = batches[remB];
            for (let k = 0; k < remBatch.length; k++) {
              const remEmit = remBatch[k].emit;
              if (remEmit && remEmit.change === "created") {
                remainingPendingKeys.push(remBatch[k].entity_key);
              }
            }
          }
          midCP.initial_scan_cutoff_ms = lockedInitialCutoffMs;
          midCP.initial_scan_emitted = nextMidEmitted;
          midCP.initial_pending_keys = remainingPendingKeys;
        }
        cpToWrite = midCP;
      }

      const res = host.commitBatch(batches[b], cpToWrite, {
        expected_revision: currentRev,
      }) as CommitBatchResult;
      currentRev = res.revision;
      totalCommitted += res.committed;
      totalDeduplicated += res.deduplicated || 0;
      totalObservedUpdated += res.observed_updated || 0;
      if (!isFinal && !prevCP.baseline_initialized) {
        cumulativeInitialEmitted += batchCreatedCount;
      }
    }
  }

  host.log(
    "info",
    "rss-source: sync complete format=" +
      parsed.format +
      " encoding=" +
      decoded.encoding +
      " total_items=" +
      parsed.totalItemCount +
      " truncated=" +
      parsed.truncatedCount +
      " suppressed=" +
      suppressedCountThisRun +
      " committed=" +
      totalCommitted +
      " observed_updated=" +
      totalObservedUpdated +
      " batches=" +
      batches.length +
      " rev=" +
      currentRev
  );

  const out: Record<string, unknown> = {
    committed: totalCommitted,
    deduplicated: totalDeduplicated,
    observed_updated: totalObservedUpdated,
    revision: currentRev,
    format: parsed.format,
    feed_title: parsed.title,
    encoding: decoded.encoding,
    total_items: parsed.totalItemCount,
    processed_items: parsed.items.length,
    truncated_items: parsed.truncatedCount,
    suppressed_items: suppressedCountThisRun,
    truncated: parsed.truncatedCount > 0,
  };
  return out;
}
