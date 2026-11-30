import { isValidRfc3339WithTimezone } from "./clock.js"
import type { PostPerchConfig } from "./config.js"
import { invalidArgument } from "./errors.js"
import { isNonEmptyJsonObject, isPlainJsonObject } from "./json.js"
import type {
  ClaimDeliveryInput,
  ContentType,
  CreateDeliveryInput,
  DeliveryError,
  GetMessageInput,
  ReportDeliveryInput,
  ReportOutcome,
  RequestContext,
  SubmitMessageInput,
} from "./types.js"

const VALID_CONTENT_TYPES = new Set<ContentType>([
  "text/plain",
  "text/markdown",
  "text/html",
])

const VALID_OUTCOMES = new Set<ReportOutcome>([
  "delivered",
  "failed",
  "unknown",
])

function requireObject(raw: unknown): Record<string, unknown> {
  if (!isPlainJsonObject(raw)) {
    throw invalidArgument("Arguments must be a JSON object")
  }
  return raw
}

function requireNonEmptyString(
  obj: Record<string, unknown>,
  field: string,
): string {
  const value = obj[field]
  if (typeof value !== "string" || value.trim().length === 0) {
    throw invalidArgument(`${field} must be a non-empty string`)
  }
  return value
}

function hasField(obj: Record<string, unknown>, field: string): boolean {
  return Object.hasOwn(obj, field) && obj[field] !== undefined
}

function validateDeliveryError(value: unknown): DeliveryError {
  if (!isPlainJsonObject(value)) {
    throw invalidArgument("error must be a JSON object")
  }
  const code = requireNonEmptyString(value, "code")
  const message = requireNonEmptyString(value, "message")
  const result: DeliveryError = { ...value, code, message }
  return result
}

export function validateSubmitMessageInput(
  raw: unknown,
  config: PostPerchConfig,
  context: RequestContext = {},
): SubmitMessageInput {
  const obj = requireObject(raw)

  if (Object.hasOwn(obj, "id") || Object.hasOwn(obj, "received_at")) {
    throw invalidArgument(
      "Read-only fields id and received_at must not be provided",
    )
  }

  let sourceId: string
  if (context.boundSourceId !== undefined) {
    if (context.boundSourceId.trim().length === 0) {
      throw invalidArgument("boundSourceId must be a non-empty string")
    }
    if (hasField(obj, "source_id")) {
      const explicitSource = requireNonEmptyString(obj, "source_id")
      if (explicitSource !== context.boundSourceId) {
        throw invalidArgument(
          `source_id "${explicitSource}" conflicts with trusted source binding`,
        )
      }
    }
    sourceId = context.boundSourceId
  } else {
    sourceId = requireNonEmptyString(obj, "source_id")
  }

  if (!config.sources.has(sourceId)) {
    throw invalidArgument(`source_id "${sourceId}" is not configured`)
  }

  const externalId = requireNonEmptyString(obj, "external_id")
  const kind = requireNonEmptyString(obj, "kind")
  const title = requireNonEmptyString(obj, "title")

  if (typeof obj.content !== "string") {
    throw invalidArgument("content must be a string")
  }
  const content = obj.content

  if (
    typeof obj.content_type !== "string" ||
    !VALID_CONTENT_TYPES.has(obj.content_type as ContentType)
  ) {
    throw invalidArgument(
      'content_type must be one of "text/plain", "text/markdown", or "text/html"',
    )
  }
  const contentType = obj.content_type as ContentType

  const result: SubmitMessageInput = {
    source_id: sourceId,
    external_id: externalId,
    kind,
    title,
    content,
    content_type: contentType,
  }

  if (hasField(obj, "occurred_at")) {
    if (
      typeof obj.occurred_at !== "string" ||
      !isValidRfc3339WithTimezone(obj.occurred_at)
    ) {
      throw invalidArgument(
        "occurred_at must be an RFC 3339 timestamp with timezone",
      )
    }
    result.occurred_at = obj.occurred_at
  }

  if (hasField(obj, "original_url")) {
    if (
      typeof obj.original_url !== "string" ||
      obj.original_url.trim().length === 0
    ) {
      throw invalidArgument("original_url must be a non-empty URL string")
    }
    try {
      new URL(obj.original_url)
    } catch {
      throw invalidArgument("original_url must be a valid URL string")
    }
    result.original_url = obj.original_url
  }

  if (hasField(obj, "metadata")) {
    if (!isPlainJsonObject(obj.metadata)) {
      throw invalidArgument("metadata must be a JSON object")
    }
    result.metadata = obj.metadata
  }

  return result
}

export function validateGetMessageInput(raw: unknown): GetMessageInput {
  const obj = requireObject(raw)
  return {
    message_id: requireNonEmptyString(obj, "message_id"),
  }
}

export function validateCreateDeliveryInput(
  raw: unknown,
  config: PostPerchConfig,
): CreateDeliveryInput {
  const obj = requireObject(raw)
  const messageId = requireNonEmptyString(obj, "message_id")
  const targetId = requireNonEmptyString(obj, "target_id")
  const requestId = requireNonEmptyString(obj, "request_id")

  if (!config.targets.has(targetId)) {
    throw invalidArgument(`target_id "${targetId}" is not configured`)
  }

  return {
    message_id: messageId,
    target_id: targetId,
    request_id: requestId,
  }
}

export function validateClaimDeliveryInput(
  raw: unknown,
  config: PostPerchConfig,
): ClaimDeliveryInput {
  const obj = requireObject(raw)
  const targetId = requireNonEmptyString(obj, "target_id")

  if (!config.targets.has(targetId)) {
    throw invalidArgument(`target_id "${targetId}" is not configured`)
  }

  return {
    target_id: targetId,
  }
}

export function validateReportDeliveryInput(raw: unknown): ReportDeliveryInput {
  const obj = requireObject(raw)
  const deliveryId = requireNonEmptyString(obj, "delivery_id")
  const claimId = requireNonEmptyString(obj, "claim_id")

  if (
    typeof obj.outcome !== "string" ||
    !VALID_OUTCOMES.has(obj.outcome as ReportOutcome)
  ) {
    throw invalidArgument(
      'outcome must be one of "delivered", "failed", or "unknown"',
    )
  }
  const outcome = obj.outcome as ReportOutcome

  const hasReceipt = hasField(obj, "receipt")
  const hasError = hasField(obj, "error")

  if (outcome === "delivered") {
    if (!hasReceipt || !isNonEmptyJsonObject(obj.receipt)) {
      throw invalidArgument(
        'outcome "delivered" requires a non-empty JSON object receipt',
      )
    }
    if (hasError) {
      throw invalidArgument('outcome "delivered" must not include error')
    }
    return {
      delivery_id: deliveryId,
      claim_id: claimId,
      outcome,
      receipt: obj.receipt,
    }
  }

  if (outcome === "failed") {
    if (!hasError) {
      throw invalidArgument('outcome "failed" requires error')
    }
    if (hasReceipt) {
      throw invalidArgument('outcome "failed" must not include receipt')
    }
    return {
      delivery_id: deliveryId,
      claim_id: claimId,
      outcome,
      error: validateDeliveryError(obj.error),
    }
  }

  if (hasReceipt) {
    throw invalidArgument('outcome "unknown" must not include receipt')
  }
  const result: ReportDeliveryInput = {
    delivery_id: deliveryId,
    claim_id: claimId,
    outcome,
  }
  if (hasError) {
    result.error = validateDeliveryError(obj.error)
  }
  return result
}
