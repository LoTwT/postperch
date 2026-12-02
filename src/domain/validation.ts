import { isValidRfc3339WithTimezone, parseTimestampMs } from "./clock.js"
import type { PostPerchConfig } from "./config.js"
import { decodeKeysetCursor } from "./cursor.js"
import { invalidArgument } from "./errors.js"
import { VALID_EVENT_TYPES } from "./events.js"
import { isNonEmptyJsonObject, isPlainJsonObject } from "./json.js"
import type {
  ContentType,
  DeliveryClaimInput,
  DeliveryCreateInput,
  DeliveryError,
  DeliveryGetInput,
  DeliveryListInput,
  DeliveryReportInput,
  DeliveryStatus,
  EventListInput,
  EventType,
  FinalizedBy,
  MessageCreateInput,
  MessageGetInput,
  MessageListInput,
  MessageSetReadInput,
  MessageTriageInput,
  ReadStatus,
  ReportOutcome,
  RequestContext,
  SummaryUpdate,
  TriageActor,
  TriageStatus,
} from "./types.js"

const VALID_CONTENT_TYPES = new Set<ContentType>([
  "text/plain",
  "text/markdown",
  "text/html",
])

const VALID_READ_STATUSES = new Set<ReadStatus>(["unread", "read"])

const VALID_TRIAGE_STATUSES = new Set<TriageStatus>([
  "untriaged",
  "triaged",
  "archived",
  "dismissed",
])

const VALID_TRIAGE_ACTORS = new Set<TriageActor>(["human", "agent"])

const VALID_DELIVERY_STATUSES = new Set<DeliveryStatus>([
  "pending",
  "claimed",
  "delivered",
  "failed",
  "unknown",
])

const VALID_FINALIZED_BY = new Set<FinalizedBy>(["sender", "lease_expired"])

const VALID_OUTCOMES = new Set<ReportOutcome>([
  "delivered",
  "failed",
  "unknown",
])

const FORBIDDEN_MESSAGE_CREATE_FIELDS = [
  "id",
  "received_at",
  "read_status",
  "read_at",
  "triage_status",
  "labels",
  "summary",
  "triaged_by",
  "triaged_at",
] as const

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

function parseLimit(
  obj: Record<string, unknown>,
  defaultLimit: number,
): number {
  if (!hasField(obj, "limit")) {
    return defaultLimit
  }
  const value = obj.limit
  if (
    typeof value !== "number" ||
    !Number.isInteger(value) ||
    value < 1 ||
    value > 100
  ) {
    throw invalidArgument("limit must be an integer between 1 and 100")
  }
  return value
}

function validateDeliveryError(value: unknown): DeliveryError {
  if (!isPlainJsonObject(value)) {
    throw invalidArgument("error must be a JSON object")
  }
  const code = requireNonEmptyString(value, "code")
  const message = requireNonEmptyString(value, "message")
  return { ...value, code, message }
}

export function validateMessageCreateInput(
  raw: unknown,
  config: PostPerchConfig,
  context: RequestContext = {},
): MessageCreateInput {
  const obj = requireObject(raw)

  for (const field of FORBIDDEN_MESSAGE_CREATE_FIELDS) {
    if (Object.hasOwn(obj, field)) {
      throw invalidArgument(`Read-only field "${field}" must not be provided`)
    }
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

  const result: MessageCreateInput = {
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

export function validateMessageGetInput(raw: unknown): MessageGetInput {
  const obj = requireObject(raw)
  return {
    message_id: requireNonEmptyString(obj, "message_id"),
  }
}

export function validateMessageListInput(raw: unknown): MessageListInput {
  const obj = requireObject(raw)
  const result: MessageListInput = {
    limit: parseLimit(obj, 20),
  }

  if (hasField(obj, "source_id")) {
    result.source_id = requireNonEmptyString(obj, "source_id")
  }
  if (hasField(obj, "kind")) {
    result.kind = requireNonEmptyString(obj, "kind")
  }
  if (hasField(obj, "read_status")) {
    if (
      typeof obj.read_status !== "string" ||
      !VALID_READ_STATUSES.has(obj.read_status as ReadStatus)
    ) {
      throw invalidArgument('read_status must be "unread" or "read"')
    }
    result.read_status = obj.read_status as ReadStatus
  }
  if (hasField(obj, "triage_status")) {
    if (
      typeof obj.triage_status !== "string" ||
      !VALID_TRIAGE_STATUSES.has(obj.triage_status as TriageStatus)
    ) {
      throw invalidArgument(
        'triage_status must be "untriaged", "triaged", "archived", or "dismissed"',
      )
    }
    result.triage_status = obj.triage_status as TriageStatus
  }
  if (hasField(obj, "triaged_by")) {
    if (
      typeof obj.triaged_by !== "string" ||
      !VALID_TRIAGE_ACTORS.has(obj.triaged_by as TriageActor)
    ) {
      throw invalidArgument('triaged_by must be "human" or "agent"')
    }
    result.triaged_by = obj.triaged_by as TriageActor
  }
  if (hasField(obj, "label")) {
    result.label = requireNonEmptyString(obj, "label")
  }
  if (hasField(obj, "received_after")) {
    if (
      typeof obj.received_after !== "string" ||
      !isValidRfc3339WithTimezone(obj.received_after)
    ) {
      throw invalidArgument(
        "received_after must be an RFC 3339 timestamp with timezone",
      )
    }
    result.received_after = obj.received_after
  }
  if (hasField(obj, "received_before")) {
    if (
      typeof obj.received_before !== "string" ||
      !isValidRfc3339WithTimezone(obj.received_before)
    ) {
      throw invalidArgument(
        "received_before must be an RFC 3339 timestamp with timezone",
      )
    }
    result.received_before = obj.received_before
  }
  if (
    result.received_after !== undefined &&
    result.received_before !== undefined &&
    parseTimestampMs(result.received_after) >
      parseTimestampMs(result.received_before)
  ) {
    throw invalidArgument("received_after must not be after received_before")
  }
  if (hasField(obj, "cursor")) {
    if (typeof obj.cursor !== "string") {
      throw invalidArgument("cursor must be a string")
    }
    result.cursor = decodeKeysetCursor("message", obj.cursor)
  }

  return result
}

export function validateMessageSetReadInput(raw: unknown): MessageSetReadInput {
  const obj = requireObject(raw)
  const messageId = requireNonEmptyString(obj, "message_id")
  if (typeof obj.read !== "boolean") {
    throw invalidArgument("read must be a boolean")
  }
  return {
    message_id: messageId,
    read: obj.read,
  }
}

export function validateMessageTriageInput(raw: unknown): MessageTriageInput {
  const obj = requireObject(raw)
  const messageId = requireNonEmptyString(obj, "message_id")

  if (
    typeof obj.triage_status !== "string" ||
    !VALID_TRIAGE_STATUSES.has(obj.triage_status as TriageStatus)
  ) {
    throw invalidArgument(
      'triage_status must be "untriaged", "triaged", "archived", or "dismissed"',
    )
  }
  const triageStatus = obj.triage_status as TriageStatus

  if (
    typeof obj.actor !== "string" ||
    !VALID_TRIAGE_ACTORS.has(obj.actor as TriageActor)
  ) {
    throw invalidArgument('actor must be "human" or "agent"')
  }
  const actor = obj.actor as TriageActor

  let summary: SummaryUpdate = { kind: "preserve" }
  if (hasField(obj, "summary")) {
    if (obj.summary === null || obj.summary === "") {
      summary = { kind: "clear" }
    } else if (typeof obj.summary === "string") {
      if (obj.summary.trim().length === 0) {
        throw invalidArgument(
          'summary must be a non-empty string, "", or null (whitespace-only is invalid)',
        )
      }
      summary = { kind: "set", value: obj.summary }
    } else {
      throw invalidArgument("summary must be a string or null")
    }
  }

  let labels: string[] | undefined
  if (hasField(obj, "labels")) {
    if (!Array.isArray(obj.labels)) {
      throw invalidArgument("labels must be an array of non-empty strings")
    }
    const deduped: string[] = []
    const seen = new Set<string>()
    for (const item of obj.labels) {
      if (typeof item !== "string" || item.trim().length === 0) {
        throw invalidArgument("each label must be a non-empty string")
      }
      if (!seen.has(item)) {
        seen.add(item)
        deduped.push(item)
      }
    }
    labels = deduped
  }

  let overrideHuman = false
  if (hasField(obj, "override_human")) {
    if (typeof obj.override_human !== "boolean") {
      throw invalidArgument("override_human must be a boolean")
    }
    overrideHuman = obj.override_human
  }

  const result: MessageTriageInput = {
    message_id: messageId,
    triage_status: triageStatus,
    actor,
    summary,
    override_human: overrideHuman,
  }
  if (labels !== undefined) {
    result.labels = labels
  }
  return result
}

export function validateDeliveryCreateInput(
  raw: unknown,
  config: PostPerchConfig,
): DeliveryCreateInput {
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

export function validateDeliveryGetInput(raw: unknown): DeliveryGetInput {
  const obj = requireObject(raw)
  return {
    delivery_id: requireNonEmptyString(obj, "delivery_id"),
  }
}

export function validateDeliveryListInput(raw: unknown): DeliveryListInput {
  const obj = requireObject(raw)
  const result: DeliveryListInput = {
    limit: parseLimit(obj, 20),
  }

  if (hasField(obj, "message_id")) {
    result.message_id = requireNonEmptyString(obj, "message_id")
  }
  if (hasField(obj, "target_id")) {
    result.target_id = requireNonEmptyString(obj, "target_id")
  }
  if (hasField(obj, "status")) {
    if (
      typeof obj.status !== "string" ||
      !VALID_DELIVERY_STATUSES.has(obj.status as DeliveryStatus)
    ) {
      throw invalidArgument(
        'status must be "pending", "claimed", "delivered", "failed", or "unknown"',
      )
    }
    result.status = obj.status as DeliveryStatus
  }
  if (hasField(obj, "finalized_by")) {
    if (
      typeof obj.finalized_by !== "string" ||
      !VALID_FINALIZED_BY.has(obj.finalized_by as FinalizedBy)
    ) {
      throw invalidArgument('finalized_by must be "sender" or "lease_expired"')
    }
    result.finalized_by = obj.finalized_by as FinalizedBy
  }
  if (hasField(obj, "cursor")) {
    if (typeof obj.cursor !== "string") {
      throw invalidArgument("cursor must be a string")
    }
    result.cursor = decodeKeysetCursor("delivery", obj.cursor)
  }

  return result
}

export function validateDeliveryClaimInput(
  raw: unknown,
  config: PostPerchConfig,
): DeliveryClaimInput {
  const obj = requireObject(raw)
  const targetId = requireNonEmptyString(obj, "target_id")

  if (!config.targets.has(targetId)) {
    throw invalidArgument(`target_id "${targetId}" is not configured`)
  }

  return {
    target_id: targetId,
  }
}

export function validateDeliveryReportInput(raw: unknown): DeliveryReportInput {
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
  const result: DeliveryReportInput = {
    delivery_id: deliveryId,
    claim_id: claimId,
    outcome,
  }
  if (hasError) {
    result.error = validateDeliveryError(obj.error)
  }
  return result
}

export function validateEventListInput(raw: unknown): EventListInput {
  const obj = requireObject(raw)
  let afterSeq = 0
  if (hasField(obj, "after_seq")) {
    if (
      typeof obj.after_seq !== "number" ||
      !Number.isInteger(obj.after_seq) ||
      obj.after_seq < 0
    ) {
      throw invalidArgument("after_seq must be a non-negative integer")
    }
    afterSeq = obj.after_seq
  }

  const result: EventListInput = {
    after_seq: afterSeq,
    limit: parseLimit(obj, 50),
  }

  if (hasField(obj, "types")) {
    if (!Array.isArray(obj.types) || obj.types.length === 0) {
      throw invalidArgument("types must be a non-empty array of event names")
    }
    const deduped: EventType[] = []
    const seen = new Set<EventType>()
    for (const item of obj.types) {
      if (
        typeof item !== "string" ||
        !VALID_EVENT_TYPES.has(item as EventType)
      ) {
        throw invalidArgument(`Unknown event type ${JSON.stringify(item)}`)
      }
      const typed = item as EventType
      if (!seen.has(typed)) {
        seen.add(typed)
        deduped.push(typed)
      }
    }
    result.types = deduped
  }

  if (hasField(obj, "source_id")) {
    result.source_id = requireNonEmptyString(obj, "source_id")
  }
  if (hasField(obj, "target_id")) {
    result.target_id = requireNonEmptyString(obj, "target_id")
  }

  return result
}
