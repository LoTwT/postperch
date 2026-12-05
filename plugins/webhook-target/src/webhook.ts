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
])

export function truncateUtf8(input: string, maxBytes: number): string {
  const buf = Buffer.from(input, "utf8")
  if (buf.byteLength <= maxBytes) {
    return input
  }
  // Slice byte buffer and decode; replace any trailing incomplete surrogate/replacement char.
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

function sanitizeHeaderValue(value: string): string {
  return value.replace(/[\r\n]+/g, " ").trim()
}

export function buildWebhookRequest(
  delivery: ClaimedDelivery,
  message: PostPerchMessage,
  format: WebhookFormat,
  extraHeaders: Record<string, string> = {},
): { headers: Record<string, string>; body: string } {
  const headers: Record<string, string> = { ...extraHeaders }

  if (format === "ntfy") {
    headers["Content-Type"] = "text/plain; charset=utf-8"
    headers["Title"] = sanitizeHeaderValue(message.title)
    if (message.labels.length > 0) {
      headers["Tags"] = sanitizeHeaderValue(message.labels.join(","))
    }
    if (message.original_url !== undefined) {
      headers["Click"] = sanitizeHeaderValue(message.original_url)
    }
    headers["X-PostPerch-Delivery-Id"] = delivery.id
    return {
      headers,
      body: message.summary ?? message.content,
    }
  }

  headers["Content-Type"] = "application/json; charset=utf-8"
  headers["X-PostPerch-Delivery-Id"] = delivery.id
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

export function classifyNetworkError(
  error: unknown,
  idempotency: TargetIdempotency,
): DeliverOutcome {
  const code = extractErrnoCode(error)
  const message = error instanceof Error ? error.message : String(error)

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

export function parseHeaderSpecs(
  rawHeaders: readonly string[],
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
  return result
}

export function createWebhookDeliverHandler(
  options: WebhookTargetHandlerOptions,
): DeliverHandler {
  const parsedUrl = new URL(options.webhookUrl)
  if (parsedUrl.protocol !== "http:" && parsedUrl.protocol !== "https:") {
    throw new Error(
      `Invalid webhookUrl "${options.webhookUrl}": expected http or https`,
    )
  }
  const format: WebhookFormat = options.format ?? "envelope"
  const extraHeaders = options.headers ?? {}
  const fetchFn = options.fetchImpl ?? fetch

  return async (delivery, message, signal) => {
    const req = buildWebhookRequest(delivery, message, format, extraHeaders)
    try {
      const response = await fetchFn(parsedUrl, {
        method: "POST",
        headers: req.headers,
        body: req.body,
        redirect: "manual",
        signal,
      })
      const bodyText = await response.text().catch(() => "")
      return classifyHttpResponse(
        response.status,
        bodyText,
        response.headers.get("location"),
        options.idempotency,
      )
    } catch (error) {
      return classifyNetworkError(error, options.idempotency)
    }
  }
}
