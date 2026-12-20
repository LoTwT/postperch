/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.webhook-target",
  "name": "通用 Webhook / ntfy 外发目标",
  "version": "1.0.0",
  "role": "target",
  "entry": "webhook-target.ts",
  "entry_lang": "ts",
  "exports": ["deliver", "testConnection"],
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["webhook_url"],
      "allow_public_redirects": false,
      "allow_loopback_config": false
    },
    "secrets": ["auth_secret", "hmac_secret"],
    "optional_secrets": ["auth_secret", "hmac_secret"],
    "auth_bindings": [
      {
        "secret_ref": "auth_secret",
        "optional": true,
        "from_config_key": "webhook_url",
        "methods": ["POST", "HEAD"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ],
    "crypto_hmac_secrets": ["hmac_secret"]
  },
  "limits": {
    "run_timeout_ms": 12000,
    "max_response_bytes": 1048576
  },
  "config_schema": {
    "type": "object",
    "required": ["webhook_url"],
    "properties": {
      "webhook_url": {
        "x-order": 1,
        "type": "string",
        "format": "uri",
        "title": "目标 Webhook 地址",
        "description": "接收外发通知的公网 HTTP/HTTPS 端点（如通用 Webhook 或 ntfy 主题地址 https://ntfy.sh/my-topic）；严禁使用内网/回环地址，禁止 3xx 重定向"
      },
      "format": {
        "x-order": 2,
        "type": "string",
        "title": "投递载荷格式",
        "description": "标准 JSON 信封（envelope）适用于通用 Webhook；ntfy 文本推送（ntfy）适用于 ntfy.sh 或自托管 ntfy 服务",
        "enum": ["envelope", "ntfy"],
        "x-enum-labels": {
          "envelope": "标准 JSON 信封 (envelope)",
          "ntfy": "ntfy 文本推送 (ntfy)"
        },
        "default": "envelope"
      },
      "ntfy_priority": {
        "x-order": 3,
        "type": "string",
        "title": "ntfy 推送优先级",
        "description": "仅在投递格式为 ntfy 时生效；选择默认 (default) 时不附加 Priority 请求头",
        "enum": ["default", "min", "low", "high", "urgent"],
        "x-enum-labels": {
          "default": "默认 (default)",
          "min": "最低 (min)",
          "low": "较低 (low)",
          "high": "较高 (high)",
          "urgent": "紧急 (urgent)"
        },
        "default": "default"
      },
      "custom_headers": {
        "x-order": 4,
        "type": "array",
        "title": "自定义请求头（可选，每行一条 Key: Value）",
        "description": "最多 20 条，仅用于非敏感路由/标识头（严禁在此存放凭据，请使用下方 auth_secret / hmac_secret 凭据槽位）；将自动屏蔽保留头与 ntfy 协议头",
        "maxItems": 20,
        "items": { "type": "string" }
      }
    }
  }
}
*/

interface DeliveryPayload {
  delivery_id: string;
  message_id: string;
  target_id: string;
  target_instance_id: string;
  config_revision: number;
  target_idempotency: string;
  request_id: string;
  attempt_count: number;
  max_attempts: number;
  created_at: string;
}

interface MessagePayload {
  id: string;
  source_id: string;
  external_id: string;
  kind: string;
  title: string;
  content: string;
  content_type: string;
  received_at: string;
  occurred_at?: string | null;
  original_url?: string | null;
  labels?: string[] | null;
  summary?: string | null;
}

interface ParsedConfig {
  webhookUrl: string;
  format: "envelope" | "ntfy";
  ntfyPriority: "default" | "min" | "low" | "high" | "urgent";
  customHeaders: Record<string, string>;
}

const MAX_CUSTOM_HEADERS = 20;
const MAX_HEADER_NAME_LEN = 128;
const MAX_HEADER_VALUE_BYTES = 2048;
const MAX_NTFY_BODY_BYTES = 4000;
const MAX_NTFY_TITLE_BYTES = 256;
const MAX_NTFY_TAGS = 20;
const MAX_NTFY_TAG_BYTES = 64;
const MAX_NTFY_TAGS_HEADER_BYTES = 512;
const MAX_CLICK_URL_BYTES = 2048;
const MAX_RECEIPT_BYTES = 512;
const MIN_RETRY_AFTER_MS = 100;
const MAX_RETRY_AFTER_MS = 300000;
const RFC2047_MAX_CHUNK_BYTES = 45;

const HTTP_TOKEN_RE = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;
const PRINTABLE_ASCII_RE = /^[\x20-\x7e]+$/;
const HOST_LABEL_RE = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$/;
const DIGITS_ONLY_RE = /^\d+$/;
const HEX_GROUP_RE = /^[0-9A-Fa-f]{1,4}$/;

const RESERVED_HEADERS: Record<string, boolean> = {
  authorization: true,
  "proxy-authorization": true,
  host: true,
  "content-length": true,
  "content-type": true,
  "accept-encoding": true,
  "transfer-encoding": true,
  connection: true,
  expect: true,
  "x-postperch-delivery-id": true,
  "x-postperch-signature-256": true,
};

const NTFY_RESERVED_HEADERS: Record<string, boolean> = {
  title: true,
  tags: true,
  click: true,
  priority: true,
  "x-title": true,
  "x-tags": true,
  "x-click": true,
  "x-priority": true,
  t: true,
  ta: true,
  p: true,
};

const VALID_NTFY_PRIORITIES: Record<string, boolean> = {
  default: true,
  min: true,
  low: true,
  high: true,
  urgent: true,
};

const BASE64_ALPHABET =
  "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

function codePointUTF8Len(cp: number): number {
  if (cp <= 0x7f) return 1;
  if (cp <= 0x7ff) return 2;
  if (cp <= 0xffff) return 3;
  return 4;
}

function utf8ByteLength(str: string): number {
  let total = 0;
  for (let i = 0; i < str.length; ) {
    const cp = str.codePointAt(i) as number;
    const step = cp > 0xffff ? 2 : 1;
    const safe = cp >= 0xd800 && cp <= 0xdfff ? 0xfffd : cp;
    total += codePointUTF8Len(safe);
    i += step;
  }
  return total;
}

function utf8Encode(str: string): number[] {
  const out: number[] = [];
  for (let i = 0; i < str.length; ) {
    const cp = str.codePointAt(i) as number;
    const step = cp > 0xffff ? 2 : 1;
    const safe = cp >= 0xd800 && cp <= 0xdfff ? 0xfffd : cp;
    if (safe <= 0x7f) {
      out.push(safe);
    } else if (safe <= 0x7ff) {
      out.push(0xc0 | (safe >> 6), 0x80 | (safe & 0x3f));
    } else if (safe <= 0xffff) {
      out.push(
        0xe0 | (safe >> 12),
        0x80 | ((safe >> 6) & 0x3f),
        0x80 | (safe & 0x3f)
      );
    } else {
      out.push(
        0xf0 | (safe >> 18),
        0x80 | ((safe >> 12) & 0x3f),
        0x80 | ((safe >> 6) & 0x3f),
        0x80 | (safe & 0x3f)
      );
    }
    i += step;
  }
  return out;
}

function truncateUTF8Bytes(
  str: string,
  maxBytes: number,
  ellipsis: string
): string {
  if (maxBytes <= 0) {
    return "";
  }
  if (utf8ByteLength(str) <= maxBytes) {
    return str;
  }
  const ellLen = utf8ByteLength(ellipsis);
  const useEllipsis = ellLen > 0 && maxBytes > ellLen;
  const budget = useEllipsis ? maxBytes - ellLen : maxBytes;
  let used = 0;
  let endIdx = 0;
  for (let i = 0; i < str.length; ) {
    const cp = str.codePointAt(i) as number;
    const step = cp > 0xffff ? 2 : 1;
    const safe = cp >= 0xd800 && cp <= 0xdfff ? 0xfffd : cp;
    const cLen = codePointUTF8Len(safe);
    if (used + cLen > budget) {
      break;
    }
    used += cLen;
    endIdx = i + step;
    i += step;
  }
  return str.slice(0, endIdx) + (useEllipsis ? ellipsis : "");
}

function base64Encode(bytes: number[]): string {
  let out = "";
  for (let i = 0; i < bytes.length; i += 3) {
    const b0 = bytes[i];
    const has1 = i + 1 < bytes.length;
    const has2 = i + 2 < bytes.length;
    const b1 = has1 ? bytes[i + 1] : 0;
    const b2 = has2 ? bytes[i + 2] : 0;
    const triple = (b0 << 16) | (b1 << 8) | b2;
    out += BASE64_ALPHABET[(triple >> 18) & 0x3f];
    out += BASE64_ALPHABET[(triple >> 12) & 0x3f];
    out += has1 ? BASE64_ALPHABET[(triple >> 6) & 0x3f] : "=";
    out += has2 ? BASE64_ALPHABET[triple & 0x3f] : "=";
  }
  return out;
}

function encodeRFC2047UTF8Base64(str: string): string {
  const words: string[] = [];
  let chunkStart = 0;
  let chunkBytes = 0;
  for (let i = 0; i < str.length; ) {
    const cp = str.codePointAt(i) as number;
    const step = cp > 0xffff ? 2 : 1;
    const safe = cp >= 0xd800 && cp <= 0xdfff ? 0xfffd : cp;
    const cLen = codePointUTF8Len(safe);
    if (chunkBytes > 0 && chunkBytes + cLen > RFC2047_MAX_CHUNK_BYTES) {
      const part = str.slice(chunkStart, i);
      words.push("=?UTF-8?B?" + base64Encode(utf8Encode(part)) + "?=");
      chunkStart = i;
      chunkBytes = 0;
    }
    chunkBytes += cLen;
    i += step;
  }
  if (chunkStart < str.length) {
    const part = str.slice(chunkStart);
    words.push("=?UTF-8?B?" + base64Encode(utf8Encode(part)) + "?=");
  }
  return words.join(" ");
}

function sanitizeControlChars(raw: string): string {
  return raw
    .replace(/[\r\n\t]+/g, " ")
    .replace(/[\x00-\x1f\x7f]+/g, "")
    .replace(/\s+/g, " ")
    .trim();
}

function hasControlChar(raw: string): boolean {
  return /[\x00-\x1f\x7f]/.test(raw);
}

function isValidIPv4(host: string): boolean {
  const parts = host.split(".");
  if (parts.length !== 4) {
    return false;
  }
  for (let i = 0; i < 4; i++) {
    const p = parts[i];
    if (!p || p.length > 3 || !DIGITS_ONLY_RE.test(p)) {
      return false;
    }
    if (p.length > 1 && p[0] === "0") {
      return false;
    }
    const n = Number(p);
    if (!Number.isFinite(n) || n < 0 || n > 255) {
      return false;
    }
  }
  return true;
}

function isValidIPv6(addr: string): boolean {
  if (!addr || addr.indexOf(":") < 0) {
    return false;
  }
  const doubleColonIdx = addr.indexOf("::");
  if (doubleColonIdx >= 0 && addr.indexOf("::", doubleColonIdx + 2) >= 0) {
    return false;
  }
  const hasCompression = doubleColonIdx >= 0;
  const halves = hasCompression ? [addr.slice(0, doubleColonIdx), addr.slice(doubleColonIdx + 2)] : [addr];
  let groups = 0;

  for (let h = 0; h < halves.length; h++) {
    const half = halves[h];
    if (half === "") {
      continue;
    }
    const parts = half.split(":");
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      if (!part) {
        return false;
      }
      const isLast = h === halves.length - 1 && i === parts.length - 1;
      if (part.indexOf(".") >= 0) {
        if (!isLast || !isValidIPv4(part)) {
          return false;
        }
        groups += 2;
      } else {
        if (!HEX_GROUP_RE.test(part)) {
          return false;
        }
        groups += 1;
      }
    }
  }
  return hasCompression ? groups < 8 : groups === 8;
}

function isValidHostname(host: string): boolean {
  if (!host || host.length > 253) {
    return false;
  }
  const normalized = host.endsWith(".") ? host.slice(0, -1) : host;
  if (!normalized) {
    return false;
  }
  if (/^\d+(?:\.\d+)*$/.test(normalized)) {
    return isValidIPv4(normalized);
  }
  const labels = normalized.split(".");
  for (let i = 0; i < labels.length; i++) {
    if (!HOST_LABEL_RE.test(labels[i])) {
      return false;
    }
  }
  return true;
}

function isValidPort(portStr: string): boolean {
  if (!portStr || portStr.length > 5 || !DIGITS_ONLY_RE.test(portStr)) {
    return false;
  }
  const port = Number(portStr);
  return Number.isFinite(port) && port >= 1 && port <= 65535;
}

function isValidHTTPURL(raw: string, maxBytes: number): boolean {
  if (!raw || hasControlChar(raw) || /\s/.test(raw)) {
    return false;
  }
  if (utf8ByteLength(raw) > maxBytes) {
    return false;
  }
  const lower = raw.toLowerCase();
  let schemeLen = 0;
  if (lower.startsWith("https://")) {
    schemeLen = 8;
  } else if (lower.startsWith("http://")) {
    schemeLen = 7;
  } else {
    return false;
  }

  const rest = raw.slice(schemeLen);
  let authEnd = rest.length;
  for (let i = 0; i < rest.length; i++) {
    const ch = rest[i];
    if (ch === "/" || ch === "?" || ch === "#") {
      authEnd = i;
      break;
    }
  }
  const authority = rest.slice(0, authEnd);
  if (!authority || authority.indexOf("@") >= 0 || authority.indexOf("\\") >= 0) {
    return false;
  }

  if (authority.startsWith("[")) {
    const closeIdx = authority.indexOf("]");
    if (closeIdx <= 1) {
      return false;
    }
    const ipv6 = authority.slice(1, closeIdx);
    if (!isValidIPv6(ipv6)) {
      return false;
    }
    const tail = authority.slice(closeIdx + 1);
    if (tail === "") {
      return true;
    }
    if (!tail.startsWith(":")) {
      return false;
    }
    return isValidPort(tail.slice(1));
  }

  if (authority.indexOf("[") >= 0 || authority.indexOf("]") >= 0) {
    return false;
  }
  const colonIdx = authority.indexOf(":");
  if (colonIdx >= 0) {
    if (authority.indexOf(":", colonIdx + 1) >= 0) {
      return false;
    }
    const host = authority.slice(0, colonIdx);
    const portStr = authority.slice(colonIdx + 1);
    return isValidHostname(host) && isValidPort(portStr);
  }
  return isValidHostname(authority);
}

function parseAndValidateConfig(): ParsedConfig {
  const rawUrl = host.config.get("webhook_url");
  if (typeof rawUrl !== "string" || rawUrl === "") {
    throw new Error("webhook_url 配置为必填项");
  }
  if (rawUrl !== rawUrl.trim() || !isValidHTTPURL(rawUrl, MAX_CLICK_URL_BYTES)) {
    throw new Error("webhook_url 必须为合法且无空白/控制字符的 http:// 或 https:// 地址");
  }

  const rawFormat = host.config.get("format");
  let format: "envelope" | "ntfy" = "envelope";
  if (rawFormat !== undefined && rawFormat !== null && rawFormat !== "") {
    if (rawFormat !== "envelope" && rawFormat !== "ntfy") {
      throw new Error("format 必须为 envelope 或 ntfy");
    }
    format = rawFormat;
  }

  const rawPriority = host.config.get("ntfy_priority");
  let ntfyPriority: "default" | "min" | "low" | "high" | "urgent" = "default";
  if (rawPriority !== undefined && rawPriority !== null && rawPriority !== "") {
    if (typeof rawPriority !== "string" || !VALID_NTFY_PRIORITIES[rawPriority]) {
      throw new Error("ntfy_priority 必须为 default / min / low / high / urgent 之一");
    }
    ntfyPriority = rawPriority as "default" | "min" | "low" | "high" | "urgent";
  }

  const customHeaders = parseCustomHeaders(host.config.get("custom_headers"), format);

  return {
    webhookUrl: rawUrl,
    format,
    ntfyPriority,
    customHeaders,
  };
}

function parseCustomHeaders(
  raw: unknown,
  format: "envelope" | "ntfy"
): Record<string, string> {
  if (raw === undefined || raw === null) {
    return {};
  }
  if (!Array.isArray(raw)) {
    throw new Error("custom_headers 必须为字符串数组");
  }
  if (raw.length > MAX_CUSTOM_HEADERS) {
    throw new Error("custom_headers 最多允许 " + MAX_CUSTOM_HEADERS + " 条");
  }

  const order: string[] = [];
  const byLower: Record<string, { name: string; value: string }> = Object.create(null);

  for (let i = 0; i < raw.length; i++) {
    const line = raw[i];
    if (typeof line !== "string") {
      throw new Error("custom_headers[" + i + "] 必须为字符串");
    }
    if (line.trim() === "") {
      continue;
    }
    // Reject CRLF / NUL header injection attempts before any outbound request.
    if (/[\r\n\x00]/.test(line)) {
      throw new Error("custom_headers[" + i + "] 不允许包含换行或空字节控制字符");
    }
    const colon = line.indexOf(":");
    if (colon <= 0) {
      throw new Error("custom_headers[" + i + "] 格式必须为 Key: Value");
    }
    const name = line.slice(0, colon).trim();
    const rawVal = line.slice(colon + 1);
    if (!name || name.length > MAX_HEADER_NAME_LEN || !HTTP_TOKEN_RE.test(name)) {
      throw new Error("custom_headers[" + i + "] 包含非法 HTTP 请求头名: " + name);
    }

    const lower = name.toLowerCase();
    if (RESERVED_HEADERS[lower]) {
      throw new Error("custom_headers 禁止覆盖保留请求头: " + name);
    }
    if (format === "ntfy" && NTFY_RESERVED_HEADERS[lower]) {
      throw new Error("ntfy 模式下 custom_headers 禁止覆盖协议头或别名头: " + name);
    }

    const cleanedVal = rawVal.replace(/[\x00-\x1f\x7f]+/g, " ").trim();
    if (utf8ByteLength(cleanedVal) > MAX_HEADER_VALUE_BYTES) {
      throw new Error("custom_headers[" + i + "] 头值长度超出限制");
    }

    if (!byLower[lower]) {
      order.push(lower);
    }
    byLower[lower] = { name, value: cleanedVal };
  }

  const out: Record<string, string> = {};
  for (let i = 0; i < order.length; i++) {
    const entry = byLower[order[i]];
    out[entry.name] = entry.value;
  }
  return out;
}

function buildEnvelopeBody(
  delivery: DeliveryPayload,
  message: MessagePayload
): string {
  const payload = {
    schema: "postperch.delivery.v1",
    delivery: {
      id: delivery.delivery_id,
      message_id: delivery.message_id,
      target_id: delivery.target_id,
      request_id: delivery.request_id,
      attempt_count: delivery.attempt_count,
      max_attempts: delivery.max_attempts,
    },
    message: {
      id: message.id,
      source_id: message.source_id,
      external_id: message.external_id,
      kind: message.kind,
      title: message.title,
      content: message.content,
      content_type: message.content_type,
      received_at: message.received_at,
      occurred_at: message.occurred_at ?? null,
      original_url: message.original_url ?? null,
      labels: Array.isArray(message.labels) ? message.labels : [],
      summary: message.summary ?? null,
    },
  };
  return JSON.stringify(payload);
}

function formatNtfyTitle(rawTitle: unknown): string {
  if (typeof rawTitle !== "string") {
    return "";
  }
  const cleaned = sanitizeControlChars(rawTitle);
  if (!cleaned) {
    return "";
  }
  const truncated = truncateUTF8Bytes(cleaned, MAX_NTFY_TITLE_BYTES, "...");
  if (PRINTABLE_ASCII_RE.test(truncated) && truncated.indexOf("=?") < 0) {
    return truncated;
  }
  return encodeRFC2047UTF8Base64(truncated);
}

function formatNtfyTags(rawLabels: unknown): string {
  if (!Array.isArray(rawLabels) || rawLabels.length === 0) {
    return "";
  }
  const tags: string[] = [];
  const seen: Record<string, boolean> = Object.create(null);
  let totalBytes = 0;

  for (let i = 0; i < rawLabels.length && tags.length < MAX_NTFY_TAGS; i++) {
    const item = rawLabels[i];
    if (typeof item !== "string") {
      continue;
    }
    const cleaned = item
      .replace(/[\x00-\x1f\x7f]+/g, "")
      .replace(/,/g, "")
      .trim();
    if (!cleaned) {
      continue;
    }
    const bounded = truncateUTF8Bytes(cleaned, MAX_NTFY_TAG_BYTES, "");
    if (!bounded) {
      continue;
    }
    const key = bounded.toLowerCase();
    if (seen[key]) {
      continue;
    }
    const addBytes = utf8ByteLength(bounded) + (tags.length > 0 ? 1 : 0);
    if (totalBytes + addBytes > MAX_NTFY_TAGS_HEADER_BYTES) {
      break;
    }
    seen[key] = true;
    tags.push(bounded);
    totalBytes += addBytes;
  }
  const joined = tags.join(",");
  if (!joined) {
    return "";
  }
  if (PRINTABLE_ASCII_RE.test(joined) && joined.indexOf("=?") < 0) {
    return joined;
  }
  return encodeRFC2047UTF8Base64(joined);
}

function formatNtfyClickHeader(rawUrl: unknown): string {
  if (typeof rawUrl !== "string" || !isValidHTTPURL(rawUrl, MAX_CLICK_URL_BYTES)) {
    return "";
  }
  if (PRINTABLE_ASCII_RE.test(rawUrl)) {
    return rawUrl;
  }
  let encoded = "";
  for (let i = 0; i < rawUrl.length; ) {
    const cp = rawUrl.codePointAt(i) as number;
    const step = cp > 0xffff ? 2 : 1;
    if (cp >= 0x21 && cp <= 0x7e) {
      encoded += rawUrl.slice(i, i + step);
    } else {
      const bytes = utf8Encode(rawUrl.slice(i, i + step));
      for (let b = 0; b < bytes.length; b++) {
        const hex = bytes[b].toString(16).toUpperCase();
        encoded += "%" + (hex.length < 2 ? "0" + hex : hex);
      }
    }
    i += step;
  }
  if (!encoded || utf8ByteLength(encoded) > MAX_CLICK_URL_BYTES || !PRINTABLE_ASCII_RE.test(encoded)) {
    return "";
  }
  return encoded;
}

function buildNtfyBody(message: MessagePayload): string {
  const raw =
    typeof message.content === "string" && message.content !== ""
      ? message.content
      : typeof message.summary === "string" && message.summary !== ""
      ? message.summary
      : typeof message.title === "string"
      ? message.title
      : "";
  return truncateUTF8Bytes(raw, MAX_NTFY_BODY_BYTES, "...");
}

// Exact byte length contributed by one Unicode code point inside a Go encoding/json string
// (with default EscapeHTML=true: <, >, &, U+2028, U+2029, and control chars other than \n/\r/\t
// are escaped as 6-byte \uXXXX sequences).
function goJSONCodePointBytes(cp: number): number {
  if (cp >= 0xd800 && cp <= 0xdfff) {
    return 6;
  }
  if (
    cp === 0x22 || // "
    cp === 0x5c || // \
    cp === 0x0a || // \n
    cp === 0x0d || // \r
    cp === 0x09 // \t
  ) {
    return 2;
  }
  if (
    cp < 0x20 ||
    cp === 0x3c || // <
    cp === 0x3e || // >
    cp === 0x26 || // &
    cp === 0x2028 || // Line Separator
    cp === 0x2029 // Paragraph Separator
  ) {
    return 6;
  }
  return codePointUTF8Len(cp);
}

function goJSONStringInnerBytes(str: string): number {
  let total = 0;
  for (let i = 0; i < str.length; ) {
    const cp = str.codePointAt(i) as number;
    const step = cp > 0xffff ? 2 : 1;
    total += goJSONCodePointBytes(cp);
    i += step;
  }
  return total;
}

function truncateByGoJSONBytes(
  str: string,
  maxBytes: number,
  ellipsis: string
): string {
  if (maxBytes <= 0) {
    return "";
  }
  if (goJSONStringInnerBytes(str) <= maxBytes) {
    return str;
  }
  const ellBytes = goJSONStringInnerBytes(ellipsis);
  const useEllipsis = ellBytes > 0 && maxBytes > ellBytes;
  const budget = useEllipsis ? maxBytes - ellBytes : maxBytes;
  let used = 0;
  let endIdx = 0;
  for (let i = 0; i < str.length; ) {
    const cp = str.codePointAt(i) as number;
    const step = cp > 0xffff ? 2 : 1;
    const cBytes = goJSONCodePointBytes(cp);
    if (used + cBytes > budget) {
      break;
    }
    used += cBytes;
    endIdx = i + step;
    i += step;
  }
  return str.slice(0, endIdx) + (useEllipsis ? ellipsis : "");
}

function buildBoundedReceipt(
  status: number,
  format: string,
  deliveryId: string,
  rawBody: string
): Record<string, unknown> {
  const base: Record<string, unknown> = {
    status,
    format,
    delivery_id: deliveryId,
  };
  const trimmed = typeof rawBody === "string" ? rawBody.trim() : "";
  if (!trimmed) {
    return base;
  }

  const fixedTemplateBytes = utf8ByteLength(
    '{"body_preview":"","delivery_id":"","format":"","status":}'
  );
  const overhead =
    fixedTemplateBytes +
    goJSONStringInnerBytes(deliveryId) +
    goJSONStringInnerBytes(format) +
    String(status).length;
  const budget = MAX_RECEIPT_BYTES - overhead;
  if (budget <= 0) {
    return base;
  }

  const preview = truncateByGoJSONBytes(trimmed, budget, "...");
  if (!preview) {
    return base;
  }
  return {
    status,
    format,
    delivery_id: deliveryId,
    body_preview: preview,
  };
}

function parseRetryAfterMs(raw: unknown): number {
  if (typeof raw !== "string") {
    return 0;
  }
  const trimmed = raw.trim();
  if (!trimmed) {
    return 0;
  }
  let ms = 0;
  if (/^\d+$/.test(trimmed)) {
    const secs = Number(trimmed);
    if (Number.isFinite(secs) && secs > 0) {
      ms = secs * 1000;
    }
  } else {
    const targetMs = Date.parse(trimmed);
    if (Number.isFinite(targetMs)) {
      const delta = targetMs - Date.now();
      if (delta > 0) {
        ms = delta;
      }
    }
  }
  if (ms <= 0) {
    return 0;
  }
  if (ms < MIN_RETRY_AFTER_MS) {
    return MIN_RETRY_AFTER_MS;
  }
  if (ms > MAX_RETRY_AFTER_MS) {
    return MAX_RETRY_AFTER_MS;
  }
  return Math.floor(ms);
}

function formatWebhookProbeNetworkError(err: any): Error {
  const phase = String((err && err.error_phase) || "");
  const msg = String((err && err.message) || err);
  switch (phase) {
    case "ssrf_blocked":
      return new Error("目标地址被 SSRF 安全策略拦截（禁止访问未授权的私网、回环或元数据地址）：" + msg);
    case "domain_denied":
      return new Error("目标域名被安全策略拒绝（domain_denied）：" + msg);
    case "redirect_blocked":
      return new Error("目标端点触发了重定向，外发 Webhook 禁止自动重定向：" + msg);
    case "dns":
      return new Error("目标域名 DNS 解析失败：" + msg);
    case "connect_refused":
      return new Error("无法连接到目标端点（连接被拒绝）：" + msg);
    case "tls_error":
      return new Error("目标端点 TLS 证书或握手校验失败：" + msg);
    case "timeout":
      return new Error("连接目标端点超时：" + msg);
    default:
      return new Error("连接目标端点失败：" + msg);
  }
}

export async function testConnection(
  _ctx: { instance_id: string }
): Promise<Record<string, unknown>> {
  const cfg = parseAndValidateConfig();
  // Verify optional HMAC Keychain readability early so a locked/corrupted Keychain fails fast.
  const hmacConfigured = host.crypto.hasHmacSecret("hmac_secret");

  const headers: Record<string, string> = {};
  const keys = Object.keys(cfg.customHeaders);
  for (let i = 0; i < keys.length; i++) {
    headers[keys[i]] = cfg.customHeaders[keys[i]];
  }

  let resp: HttpResponse;
  try {
    resp = host.http.request({
      url: cfg.webhookUrl,
      method: "HEAD",
      headers,
    });
  } catch (err: any) {
    throw formatWebhookProbeNetworkError(err);
  }

  host.log(
    "info",
    "webhook-target testConnection HEAD status=" +
      resp.status +
      " format=" +
      cfg.format +
      " hmac=" +
      String(hmacConfigured)
  );

  if (resp.status >= 200 && resp.status < 300) {
    return {
      ok: true,
      status: resp.status,
      hmac_configured: hmacConfigured,
      note: "端点可达（HEAD 成功）",
    };
  }
  if (resp.status === 405) {
    return {
      ok: true,
      status: resp.status,
      hmac_configured: hmacConfigured,
      note: "端点可达（上游不支持 HEAD，未验证 POST 投递能力）",
    };
  }
  if (resp.status === 401 || resp.status === 403) {
    throw new Error(
      "端点鉴权失败（HTTP " + resp.status + "），请检查 auth_secret 凭据配置"
    );
  }
  throw new Error("端点探测失败（HTTP " + resp.status + "）");
}

export async function deliver(
  delivery: DeliveryPayload,
  message: MessagePayload
): Promise<Record<string, unknown>> {
  let cfg: ParsedConfig;
  try {
    cfg = parseAndValidateConfig();
  } catch (err: any) {
    return {
      outcome: "failed",
      error: {
        code: "invalid_config",
        message: String((err && err.message) || err),
      },
    };
  }

  const headers: Record<string, string> = {};
  const customKeys = Object.keys(cfg.customHeaders);
  for (let i = 0; i < customKeys.length; i++) {
    headers[customKeys[i]] = cfg.customHeaders[customKeys[i]];
  }

  let bodyStr: string;
  if (cfg.format === "ntfy") {
    headers["Content-Type"] = "text/plain; charset=utf-8";
    const titleHeader = formatNtfyTitle(message.title);
    if (titleHeader) {
      headers["Title"] = titleHeader;
    }
    const tagsHeader = formatNtfyTags(message.labels);
    if (tagsHeader) {
      headers["Tags"] = tagsHeader;
    }
    const clickHeader = formatNtfyClickHeader(message.original_url);
    if (clickHeader) {
      headers["Click"] = clickHeader;
    }
    if (cfg.ntfyPriority !== "default") {
      headers["Priority"] = cfg.ntfyPriority;
    }
    bodyStr = buildNtfyBody(message);
  } else {
    headers["Content-Type"] = "application/json; charset=utf-8";
    bodyStr = buildEnvelopeBody(delivery, message);
  }

  headers["X-PostPerch-Delivery-Id"] = delivery.delivery_id;

  // Optional HMAC-SHA256 signing over exact outbound UTF-8 body bytes.
  // Backend/Keychain errors intentionally propagate to block sending (never silently skip signing).
  if (host.crypto.hasHmacSecret("hmac_secret")) {
    const signature = host.crypto.hmacSha256("hmac_secret", bodyStr);
    headers["X-PostPerch-Signature-256"] = "sha256=" + signature;
  }

  try {
    const resp = host.http.request({
      url: cfg.webhookUrl,
      method: "POST",
      headers,
      body: bodyStr,
    });

    if (resp.status >= 200 && resp.status < 300) {
      host.log(
        "info",
        "webhook-target delivered format=" +
          cfg.format +
          " status=" +
          resp.status +
          " delivery_id=" +
          delivery.delivery_id
      );
      return {
        outcome: "delivered",
        receipt: buildBoundedReceipt(
          resp.status,
          cfg.format,
          delivery.delivery_id,
          typeof resp.body === "string" ? resp.body : ""
        ),
      };
    }

    if (resp.status === 408 || resp.status === 429 || resp.status >= 500) {
      const errObj = {
        code: "http_" + resp.status,
        message: "upstream temporary error HTTP " + resp.status,
      };
      if (delivery.target_idempotency === "delivery_id") {
        const out: Record<string, unknown> = {
          outcome: "abandon",
          error: errObj,
        };
        const retryMs = parseRetryAfterMs(resp.headers && resp.headers["retry-after"]);
        if (retryMs > 0) {
          out["retry_after_ms"] = retryMs;
        }
        return out;
      }
      return {
        outcome: "unknown",
        error: errObj,
      };
    }

    return {
      outcome: "failed",
      error: {
        code: "http_" + resp.status,
        message: "upstream rejected delivery with HTTP " + resp.status,
      },
    };
  } catch (err: any) {
    const phase = String((err && err.error_phase) || "network_error");
    const mayHaveSent = Boolean(err && err.may_have_sent);
    const errObj = {
      code: phase,
      message: String((err && err.message) || err),
    };

    if (phase === "response_too_large" || phase === "unsupported_encoding") {
      return { outcome: "unknown", error: errObj };
    }

    if (
      phase === "ssrf_blocked" ||
      phase === "domain_denied" ||
      phase === "tls_error" ||
      phase === "redirect_blocked"
    ) {
      if (mayHaveSent) {
        return { outcome: "unknown", error: errObj };
      }
      return { outcome: "failed", error: errObj };
    }

    if (!mayHaveSent && (phase === "dns" || phase === "connect_refused")) {
      if (delivery.target_idempotency === "delivery_id") {
        return { outcome: "abandon", error: errObj };
      }
      return { outcome: "failed", error: errObj };
    }

    if (delivery.target_idempotency === "delivery_id") {
      return { outcome: "abandon", error: errObj };
    }
    return { outcome: "unknown", error: errObj };
  }
}
