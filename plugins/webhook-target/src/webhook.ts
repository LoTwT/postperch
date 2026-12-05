import type {
  ClaimedDelivery,
  DeliverHandler,
  DeliverOutcome,
  PostPerchMessage,
  TargetIdempotency,
} from "@postperch/target-worker"

export const WEBHOOK_ENVELOPE_SCHEMA = "postperch.delivery.v1" as const
export const MAX_RECEIPT_BODY_PREVIEW_BYTES = 512

export type WebhookFormat = "envelope" | "ntfy"

export interface WebhookEnvelope {
  schema: typeof WEBHOOK_ENVELOPE_SCHEMA
  delivery: {
    id: string
    message_id: string
    target_id: string
    request_id: string
    attempt_count: number
    max_attempts: number
  }
  message: PostPerchMessage
}

export interface WebhookTargetHandlerOptions {
  webhookUrl: string
  idempotency: TargetIdempotency
  format?: WebhookFormat
  headers?: Record<string, string>
  fetchImpl?: typeof fetch
}

const DEFINITE_NOT_SENT_ERRNO = new Set([
  "ENOTFOUND",
  "EAI_AGAIN",
  "ECONNREFUSED",
  "EHOSTUNREACH",
  "ENETUNREACH",
  "UND_ERR_CONNECT_TIMEOUT",
])

const RESERVED_HEADERS_COMMON = new Set([
  "x-postperch-delivery-id",
  "content-type",
])

const RESERVED_HEADERS_NTFY = new Set(["title", "tags", "click"])

function stripControlChars(value: string): string {
  // Strip all ASCII control characters (0x00-0x1F and 0x7F) to keep HTTP headers valid.
  let out = ""
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i)
    if (code <= 0x1f || code === 0x7f) {
      out += " "
    } else {
      out += value[i]
    }
  }
  return out.replace(/\s+/g, " ").trim()
}

function isPurePrintableAscii(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i)
    if (code < 0x20 || code > 0x7e) {
      return false
    }
  }
  return true
}

export function encodeHeaderUtf8Rfc2047(value: string): string {
  const cleaned = stripControlChars(value)
  if (cleaned.length === 0 || isPurePrintableAscii(cleaned)) {
    return cleaned
  }
  return `=?UTF-8?B?${Buffer.from(cleaned, "utf8").toString("base64")}?=`
}

export function truncateUtf8(input: string, maxBytes: number): string {
  const buf = Buffer.from(input, "utf8")
  if (buf.byteLength <= maxBytes) {
    return input
  }
  return buf
    .subarray(0, maxBytes)
    .toString("utf8")
    .replace(/\uFFFD+$/, "")
}

export function buildWebhookEnvelope(
  delivery: ClaimedDelivery,
  message: PostPerchMessage,
): WebhookEnvelope {
  return {
    schema: WEBHOOK_ENVELOPE_SCHEMA,
    delivery: {
      id: delivery.id,
      message_id: delivery.message_id,
      target_id: delivery.target_id,
      request_id: delivery.request_id,
      attempt_count: delivery.attempt_count,
      max_attempts: delivery.max_attempts,
    },
    message,
  }
}

export function validateCustomHeaders(
  headers: Record<string, string>,
  format: WebhookFormat = "envelope",
): Record<string, string> {
  const probe = new Headers()
  const validated: Record<string, string> = {}
  for (const [key, value] of Object.entries(headers)) {
    const lower = key.toLowerCase()
    if (
      RESERVED_HEADERS_COMMON.has(lower) ||
      (format === "ntfy" && RESERVED_HEADERS_NTFY.has(lower))
    ) {
      throw new Error(
        `Header "${key}" is reserved by webhook-target and cannot be overridden`,
      )
    }
    try {
      probe.set(key, value)
    } catch (error) {
      throw new Error(
        `Invalid header "${key}": ${error instanceof Error ? error.message : String(error)}`,
        { cause: error },
      )
    }
    validated[key] = value
  }
  return validated
}

export function parseHeaderSpecs(
  rawHeaders: readonly string[],
  format: WebhookFormat = "envelope",
): Record<string, string> {
  const result: Record<string, string> = {}
  for (const raw of rawHeaders) {
    const idx = raw.indexOf(":")
    if (idx <= 0) {
      throw new Error(`Invalid header "${raw}": expected "Key: Value"`)
    }
    const key = raw.slice(0, idx).trim()
    const value = raw.slice(idx + 1).trim()
    if (key.length === 0) {
      throw new Error(`Invalid header "${raw}": empty header name`)
    }
    result[key] = value
  }
  return validateCustomHeaders(result, format)
}

export function buildWebhookRequest(
  delivery: ClaimedDelivery,
  message: PostPerchMessage,
  format: WebhookFormat,
  extraHeaders: Record<string, string> = {},
): { headers: Headers; body: string } {
  const headers = new Headers()
  for (const [key, value] of Object.entries(extraHeaders)) {
    headers.set(key, value)
  }

  if (format === "ntfy") {
    headers.set("Content-Type", "text/plain; charset=utf-8")
    headers.set("Title", encodeHeaderUtf8Rfc2047(message.title))
    if (message.labels.length > 0) {
      const encodedTags = message.labels
        .map((label) => encodeHeaderUtf8Rfc2047(label))
        .filter((tag) => tag.length > 0)
        .join(",")
      if (encodedTags.length > 0) {
        headers.set("Tags", encodedTags)
      }
    }
    if (message.original_url !== undefined) {
      try {
        headers.set("Click", new URL(message.original_url).toString())
      } catch {
        headers.set("Click", encodeHeaderUtf8Rfc2047(message.original_url))
      }
    }
    headers.set("X-PostPerch-Delivery-Id", delivery.id)
    return {
      headers,
      body: message.summary ?? message.content,
    }
  }

  headers.set("Content-Type", "application/json; charset=utf-8")
  headers.set("X-PostPerch-Delivery-Id", delivery.id)
  return {
    headers,
    body: JSON.stringify(buildWebhookEnvelope(delivery, message)),
  }
}

export function classifyHttpResponse(
  status: number,
  bodyText: string,
  location: string | null,
  idempotency: TargetIdempotency,
): DeliverOutcome {
  const bodyPreview = truncateUtf8(bodyText, MAX_RECEIPT_BODY_PREVIEW_BYTES)

  if (status >= 200 && status < 300) {
    return {
      kind: "delivered",
      receipt: {
        status,
        body_preview: bodyPreview,
      },
    }
  }

  if (status >= 300 && status < 400) {
    return {
      kind: "failed",
      error: {
        code: "http_redirect",
        message: `Webhook target responded with redirect HTTP ${status}`,
        details: {
          status,
          ...(location !== null ? { location } : {}),
        },
      },
    }
  }

  if (status >= 400 && status < 500) {
    if (idempotency === "delivery_id" && (status === 408 || status === 429)) {
      return {
        kind: "abandon",
        reason: `retryable_http_${status}`,
      }
    }
    return {
      kind: "failed",
      error: {
        code: "http_4xx",
        message: `Webhook target rejected request with HTTP ${status}`,
        details: { status, body_preview: bodyPreview },
      },
    }
  }

  if (idempotency === "delivery_id") {
    return {
      kind: "abandon",
      reason: `retryable_http_${status}`,
    }
  }

  return {
    kind: "unknown",
    error: {
      code: "http_5xx",
      message: `Webhook target returned HTTP ${status}; delivery state uncertain`,
      details: { status, body_preview: bodyPreview },
    },
  }
}

function extractErrnoCode(error: unknown): string | undefined {
  let current: unknown = error
  for (
    let depth = 0;
    depth < 4 && current !== undefined && current !== null;
    depth += 1
  ) {
    if (typeof current === "object") {
      const rec = current as { code?: unknown; cause?: unknown }
      if (typeof rec.code === "string" && rec.code.length > 0) {
        return rec.code
      }
      current = rec.cause
    } else {
      break
    }
  }
  return undefined
}

export function redactUrlCredentials(text: string): string {
  return text.replace(/([a-zA-Z][a-zA-Z0-9+.-]*:\/\/)([^/\s@]+)@/g, "$1***@")
}

export function validateWebhookUrl(rawUrl: string): URL {
  let parsedUrl: URL
  try {
    parsedUrl = new URL(rawUrl)
  } catch {
    throw new Error(`Invalid webhookUrl "${redactUrlCredentials(rawUrl)}"`)
  }
  if (parsedUrl.protocol !== "http:" && parsedUrl.protocol !== "https:") {
    throw new Error(
      `Invalid webhookUrl "${redactUrlCredentials(rawUrl)}": expected http or https`,
    )
  }
  if (parsedUrl.username.length > 0 || parsedUrl.password.length > 0) {
    throw new Error(
      "Invalid webhookUrl: embedded credentials in URL are not supported; pass credentials via --header Authorization",
    )
  }
  return parsedUrl
}

export function classifyNetworkError(
  error: unknown,
  idempotency: TargetIdempotency,
): DeliverOutcome {
  const code = extractErrnoCode(error)
  const rawMessage = error instanceof Error ? error.message : String(error)
  const message = redactUrlCredentials(rawMessage)

  if (idempotency === "delivery_id") {
    return {
      kind: "abandon",
      reason: code ? `network_${code}` : "network_or_timeout_error",
    }
  }

  if (code !== undefined && DEFINITE_NOT_SENT_ERRNO.has(code)) {
    return {
      kind: "failed",
      error: {
        code: "network_unreachable",
        message: `Webhook target unreachable before dispatch (${code}): ${message}`,
        details: { errno: code },
      },
    }
  }

  return {
    kind: "unknown",
    error: {
      code: "delivery_uncertain",
      message: `Webhook delivery outcome uncertain: ${message}`,
      ...(code !== undefined ? { details: { errno: code } } : {}),
    },
  }
}

async function readResponsePreview(
  response: Response,
  maxBytes: number,
): Promise<string> {
  if (response.body === null) {
    return ""
  }
  const reader = response.body.getReader()
  const chunks: Uint8Array[] = []
  let collected = 0
  try {
    while (collected < maxBytes) {
      const { done, value } = await reader.read()
      if (done) {
        break
      }
      if (value !== undefined && value.byteLength > 0) {
        const remaining = maxBytes - collected
        const slice =
          value.byteLength > remaining ? value.subarray(0, remaining) : value
        chunks.push(slice)
        collected += slice.byteLength
      }
    }
  } catch {
    // Ignore body read failures after headers were already received.
  } finally {
    await reader.cancel().catch(() => {})
  }
  return Buffer.concat(chunks)
    .toString("utf8")
    .replace(/\uFFFD+$/, "")
}

export function createWebhookDeliverHandler(
  options: WebhookTargetHandlerOptions,
): DeliverHandler {
  const parsedUrl = validateWebhookUrl(options.webhookUrl)
  const format: WebhookFormat = options.format ?? "envelope"
  const extraHeaders = validateCustomHeaders(options.headers ?? {}, format)
  const fetchFn = options.fetchImpl ?? fetch

  return async (delivery, message, signal) => {
    let req: { headers: Headers; body: string }
    try {
      req = buildWebhookRequest(delivery, message, format, extraHeaders)
    } catch (error) {
      return {
        kind: "failed",
        error: {
          code: "invalid_request",
          message: `Failed to construct webhook request: ${error instanceof Error ? error.message : String(error)}`,
        },
      }
    }

    try {
      const response = await fetchFn(parsedUrl, {
        method: "POST",
        headers: req.headers,
        body: req.body,
        redirect: "manual",
        signal,
      })
      const bodyPreview = await readResponsePreview(
        response,
        MAX_RECEIPT_BODY_PREVIEW_BYTES,
      )
      return classifyHttpResponse(
        response.status,
        bodyPreview,
        response.headers.get("location"),
        options.idempotency,
      )
    } catch (error) {
      return classifyNetworkError(error, options.idempotency)
    }
  }
}
