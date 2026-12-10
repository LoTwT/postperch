import type { IncomingMessage, ServerResponse } from "node:http"
import { BffHttpError } from "./errors.js"

export const MAX_JSON_BODY_BYTES = 64 * 1024

export const PRODUCTION_CSP =
  "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

const ALLOWED_LOOPBACK_HOSTS = new Set(["127.0.0.1", "localhost", "[::1]"])

export function validateHostHeader(
  hostHeader: string | undefined,
  actualPort: number,
): string {
  if (typeof hostHeader !== "string" || hostHeader.length === 0) {
    throw new BffHttpError(403, "forbidden_host", "Missing Host header")
  }
  const normalized = hostHeader.trim().toLowerCase()
  for (const host of ALLOWED_LOOPBACK_HOSTS) {
    if (normalized === `${host}:${actualPort}`) {
      return normalized
    }
  }
  throw new BffHttpError(
    403,
    "forbidden_host",
    `Host "${hostHeader}" is not allowed for this loopback server`,
  )
}

export function validateWriteOrigin(
  originHeader: string | undefined,
  validatedHost: string,
): void {
  if (typeof originHeader !== "string" || originHeader.trim().length === 0) {
    throw new BffHttpError(
      403,
      "forbidden_origin",
      "Missing Origin header on write request",
    )
  }
  const expected = `http://${validatedHost}`
  if (originHeader.trim().toLowerCase() !== expected) {
    throw new BffHttpError(
      403,
      "forbidden_origin",
      `Origin "${originHeader}" does not match expected same-origin "${expected}"`,
    )
  }
}

export function validateJsonContentType(
  contentTypeHeader: string | undefined,
): void {
  if (typeof contentTypeHeader !== "string") {
    throw new BffHttpError(
      415,
      "unsupported_media_type",
      "Content-Type must be application/json",
    )
  }
  const mediaType = contentTypeHeader.split(";")[0]?.trim().toLowerCase() ?? ""
  if (mediaType !== "application/json") {
    throw new BffHttpError(
      415,
      "unsupported_media_type",
      `Unsupported Content-Type "${contentTypeHeader}"; expected application/json`,
    )
  }
}

export async function readJsonBody(
  req: IncomingMessage,
  maxBytes = MAX_JSON_BODY_BYTES,
): Promise<unknown> {
  const chunks: Buffer[] = []
  let totalBytes = 0

  for await (const rawChunk of req) {
    const chunk = Buffer.isBuffer(rawChunk)
      ? rawChunk
      : Buffer.from(String(rawChunk))
    totalBytes += chunk.byteLength
    if (totalBytes > maxBytes) {
      throw new BffHttpError(
        413,
        "payload_too_large",
        `Request body exceeds ${maxBytes} byte limit`,
      )
    }
    chunks.push(chunk)
  }

  const rawText = Buffer.concat(chunks).toString("utf8")
  if (rawText.trim().length === 0) {
    throw new BffHttpError(400, "invalid_argument", "Request body is empty")
  }
  try {
    return JSON.parse(rawText) as unknown
  } catch {
    throw new BffHttpError(
      400,
      "invalid_argument",
      "Request body is not valid JSON",
    )
  }
}

export function applySecurityHeaders(
  res: ServerResponse,
  isHtml: boolean,
): void {
  res.setHeader("x-content-type-options", "nosniff")
  if (isHtml) {
    res.setHeader("content-security-policy", PRODUCTION_CSP)
  }
}
