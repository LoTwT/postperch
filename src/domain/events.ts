import type {
  ClaimedDelivery,
  DeliveredDelivery,
  DomainEvent,
  EventType,
  FailedDelivery,
  JsonObject,
  LeaseExpiredUnknownDelivery,
  Message,
  NewDomainEvent,
  PendingDelivery,
  PendingReason,
  SenderUnknownDelivery,
} from "./types.js"

export const ALL_EVENT_TYPES: readonly EventType[] = [
  "message.received",
  "message.read_changed",
  "message.triaged",
  "delivery.pending",
  "delivery.claimed",
  "delivery.delivered",
  "delivery.failed",
  "delivery.unknown",
] as const

export const VALID_EVENT_TYPES = new Set<EventType>(ALL_EVENT_TYPES)

export const RESOURCE_URI_EVENTS = "postperch://events"
export const RESOURCE_URI_INBOX = "postperch://inbox"
export const RESOURCE_TEMPLATE_TARGET_PENDING =
  "postperch://targets/{target_id}/pending"

const TARGET_PENDING_URI_PREFIX = "postperch://targets/"
const TARGET_PENDING_URI_SUFFIX = "/pending"

export function buildTargetPendingUri(targetId: string): string {
  return `${TARGET_PENDING_URI_PREFIX}${encodeURIComponent(targetId)}${TARGET_PENDING_URI_SUFFIX}`
}

export type ParsedResourceUri =
  | { kind: "events" }
  | { kind: "inbox" }
  | { kind: "target_pending"; targetId: string }

export function canonicalResourceUri(parsed: ParsedResourceUri): string {
  if (parsed.kind === "events") {
    return RESOURCE_URI_EVENTS
  }
  if (parsed.kind === "inbox") {
    return RESOURCE_URI_INBOX
  }
  return buildTargetPendingUri(parsed.targetId)
}

export function parseResourceUri(uri: string): ParsedResourceUri | null {
  if (uri === RESOURCE_URI_EVENTS) {
    return { kind: "events" }
  }
  if (uri === RESOURCE_URI_INBOX) {
    return { kind: "inbox" }
  }
  if (
    uri.startsWith(TARGET_PENDING_URI_PREFIX) &&
    uri.endsWith(TARGET_PENDING_URI_SUFFIX)
  ) {
    const encoded = uri.slice(
      TARGET_PENDING_URI_PREFIX.length,
      uri.length - TARGET_PENDING_URI_SUFFIX.length,
    )
    if (encoded.length === 0 || encoded.includes("/")) {
      return null
    }
    try {
      const targetId = decodeURIComponent(encoded)
      if (targetId.trim().length === 0) {
        return null
      }
      return { kind: "target_pending", targetId }
    } catch {
      return null
    }
  }
  return null
}

export function affectedResourceUrisForEvents(
  events: readonly DomainEvent[],
): string[] {
  if (events.length === 0) {
    return []
  }
  const uris = new Set<string>([RESOURCE_URI_EVENTS])
  for (const event of events) {
    if (event.type.startsWith("message.")) {
      uris.add(RESOURCE_URI_INBOX)
    } else if (
      event.type === "delivery.pending" &&
      event.target_id !== undefined
    ) {
      uris.add(buildTargetPendingUri(event.target_id))
    }
  }
  return [...uris]
}

export function makeMessageReceivedEvent(message: Message): NewDomainEvent {
  return {
    type: "message.received",
    recorded_at: message.received_at,
    entity_id: message.id,
    source_id: message.source_id,
    payload: {
      message_id: message.id,
      source_id: message.source_id,
      external_id: message.external_id,
      kind: message.kind,
      received_at: message.received_at,
    },
  }
}

export function makeMessageReadChangedEvent(
  message: Message,
  recordedAt: string,
): NewDomainEvent {
  const payload: JsonObject = {
    message_id: message.id,
    read_status: message.read_status,
  }
  if (message.read_at !== undefined) {
    payload.read_at = message.read_at
  }
  return {
    type: "message.read_changed",
    recorded_at: recordedAt,
    entity_id: message.id,
    source_id: message.source_id,
    payload,
  }
}

export function makeMessageTriagedEvent(
  message: Message,
  recordedAt: string,
): NewDomainEvent {
  const payload: JsonObject = {
    message_id: message.id,
    triage_status: message.triage_status,
    triaged_by: message.triaged_by,
    labels: message.labels,
    triaged_at: message.triaged_at,
  }
  if (message.summary !== undefined) {
    payload.summary = message.summary
  }
  return {
    type: "message.triaged",
    recorded_at: recordedAt,
    entity_id: message.id,
    source_id: message.source_id,
    payload,
  }
}

export function makeDeliveryPendingEvent(
  delivery: PendingDelivery,
  sourceId: string,
  reason: PendingReason,
  recordedAt: string,
): NewDomainEvent {
  return {
    type: "delivery.pending",
    recorded_at: recordedAt,
    entity_id: delivery.id,
    source_id: sourceId,
    target_id: delivery.target_id,
    payload: {
      delivery_id: delivery.id,
      message_id: delivery.message_id,
      target_id: delivery.target_id,
      reason,
      attempt_count: delivery.attempt_count,
      max_attempts: delivery.max_attempts,
    },
  }
}

export function makeDeliveryClaimedEvent(
  delivery: ClaimedDelivery,
  sourceId: string,
  recordedAt: string,
): NewDomainEvent {
  return {
    type: "delivery.claimed",
    recorded_at: recordedAt,
    entity_id: delivery.id,
    source_id: sourceId,
    target_id: delivery.target_id,
    payload: {
      delivery_id: delivery.id,
      message_id: delivery.message_id,
      target_id: delivery.target_id,
      claim_id: delivery.claim_id,
      attempt_count: delivery.attempt_count,
      max_attempts: delivery.max_attempts,
      lease_expires_at: delivery.lease_expires_at,
    },
  }
}

export function makeDeliveryDeliveredEvent(
  delivery: DeliveredDelivery,
  sourceId: string,
  recordedAt: string,
): NewDomainEvent {
  return {
    type: "delivery.delivered",
    recorded_at: recordedAt,
    entity_id: delivery.id,
    source_id: sourceId,
    target_id: delivery.target_id,
    payload: {
      delivery_id: delivery.id,
      message_id: delivery.message_id,
      target_id: delivery.target_id,
      claim_id: delivery.claim_id,
      receipt: delivery.receipt,
    },
  }
}

export function makeDeliveryFailedEvent(
  delivery: FailedDelivery,
  sourceId: string,
  recordedAt: string,
): NewDomainEvent {
  return {
    type: "delivery.failed",
    recorded_at: recordedAt,
    entity_id: delivery.id,
    source_id: sourceId,
    target_id: delivery.target_id,
    payload: {
      delivery_id: delivery.id,
      message_id: delivery.message_id,
      target_id: delivery.target_id,
      claim_id: delivery.claim_id,
      error: delivery.error,
    },
  }
}

export function makeDeliveryUnknownEvent(
  delivery: SenderUnknownDelivery | LeaseExpiredUnknownDelivery,
  sourceId: string,
  recordedAt: string,
): NewDomainEvent {
  const payload: JsonObject = {
    delivery_id: delivery.id,
    message_id: delivery.message_id,
    target_id: delivery.target_id,
    claim_id: delivery.claim_id,
    finalized_by: delivery.finalized_by,
    attempt_count: delivery.attempt_count,
    max_attempts: delivery.max_attempts,
  }
  if (delivery.error !== undefined) {
    payload.error = delivery.error
  }
  return {
    type: "delivery.unknown",
    recorded_at: recordedAt,
    entity_id: delivery.id,
    source_id: sourceId,
    target_id: delivery.target_id,
    payload,
  }
}
