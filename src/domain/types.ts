export type ContentType = "text/plain" | "text/markdown" | "text/html"

export type ReadStatus = "unread" | "read"

export type TriageStatus = "untriaged" | "triaged" | "archived" | "dismissed"

export type TriageActor = "human" | "agent"

export type TargetIdempotency = "delivery_id" | "unknown"

export type DeliveryStatus =
  | "pending"
  | "claimed"
  | "delivered"
  | "failed"
  | "unknown"

export type ReportOutcome = "delivered" | "failed" | "unknown"

export type FinalizedBy = "sender" | "lease_expired"

export type PendingReason = "created" | "lease_expired"

export type EventType =
  | "message.received"
  | "message.read_changed"
  | "message.triaged"
  | "delivery.pending"
  | "delivery.claimed"
  | "delivery.delivered"
  | "delivery.failed"
  | "delivery.unknown"

export type JsonObject = Record<string, unknown>

export interface DeliveryError {
  code: string
  message: string
  details?: unknown
  [key: string]: unknown
}

export interface Message {
  id: string
  source_id: string
  external_id: string
  kind: string
  title: string
  content: string
  content_type: ContentType
  received_at: string
  occurred_at?: string
  original_url?: string
  metadata?: JsonObject
  read_status: ReadStatus
  read_at?: string
  triage_status: TriageStatus
  labels: string[]
  summary?: string
  triaged_by?: TriageActor
  triaged_at?: string
}

interface DeliveryBase {
  id: string
  message_id: string
  target_id: string
  request_id: string
  attempt_count: number
  max_attempts: number
  created_at: string
  updated_at: string
}

export interface PendingDelivery extends DeliveryBase {
  status: "pending"
}

export interface ClaimedDelivery extends DeliveryBase {
  status: "claimed"
  claim_id: string
  lease_expires_at: string
}

export interface DeliveredDelivery extends DeliveryBase {
  status: "delivered"
  claim_id: string
  finalized_by: "sender"
  receipt: JsonObject
}

export interface FailedDelivery extends DeliveryBase {
  status: "failed"
  claim_id: string
  finalized_by: "sender"
  error: DeliveryError
}

export interface SenderUnknownDelivery extends DeliveryBase {
  status: "unknown"
  claim_id: string
  finalized_by: "sender"
  error?: DeliveryError
}

export interface LeaseExpiredUnknownDelivery extends DeliveryBase {
  status: "unknown"
  claim_id: string
  lease_expires_at: string
  finalized_by: "lease_expired"
  error: DeliveryError
}

export type TerminalDelivery =
  | DeliveredDelivery
  | FailedDelivery
  | SenderUnknownDelivery
  | LeaseExpiredUnknownDelivery

export type Delivery = PendingDelivery | ClaimedDelivery | TerminalDelivery

export interface DomainEvent {
  seq: number
  type: EventType
  recorded_at: string
  entity_id: string
  source_id: string
  target_id?: string
  payload: JsonObject
}

export type NewDomainEvent = Omit<DomainEvent, "seq">

export interface KeysetCursor {
  ts: string
  id: string
}

export interface MessageCreateInput {
  source_id: string
  external_id: string
  kind: string
  title: string
  content: string
  content_type: ContentType
  occurred_at?: string
  original_url?: string
  metadata?: JsonObject
}

export interface MessageCreateOutput {
  message: Message
  deduplicated: boolean
}

export interface MessageGetInput {
  message_id: string
}

export interface MessageGetOutput {
  message: Message
  deliveries: Delivery[]
}

export interface MessageListInput {
  source_id?: string
  kind?: string
  read_status?: ReadStatus
  triage_status?: TriageStatus
  triaged_by?: TriageActor
  label?: string
  received_after?: string
  received_before?: string
  limit: number
  cursor?: KeysetCursor
}

export interface MessageListOutput {
  messages: Message[]
  next_cursor: string | null
}

export interface MessageSetReadInput {
  message_id: string
  read: boolean
}

export interface MessageSetReadOutput {
  message: Message
}

export type SummaryUpdate =
  | { kind: "preserve" }
  | { kind: "clear" }
  | { kind: "set"; value: string }

export interface MessageTriageInput {
  message_id: string
  triage_status: TriageStatus
  actor: TriageActor
  summary: SummaryUpdate
  labels?: string[]
  override_human: boolean
}

export interface MessageTriageOutput {
  message: Message
}

export interface DeliveryCreateInput {
  message_id: string
  target_id: string
  request_id: string
}

export interface DeliveryCreateOutput {
  delivery: Delivery
  deduplicated: boolean
}

export interface DeliveryGetInput {
  delivery_id: string
}

export interface DeliveryGetOutput {
  delivery: Delivery
}

export interface DeliveryListInput {
  message_id?: string
  target_id?: string
  status?: DeliveryStatus
  finalized_by?: FinalizedBy
  limit: number
  cursor?: KeysetCursor
}

export interface DeliveryListOutput {
  deliveries: Delivery[]
  next_cursor: string | null
}

export interface DeliveryClaimInput {
  target_id: string
}

export type DeliveryClaimOutput =
  | { delivery: ClaimedDelivery; message: Message }
  | { delivery: null; message: null }

export type DeliveryReportInput =
  | {
      delivery_id: string
      claim_id: string
      outcome: "delivered"
      receipt: JsonObject
    }
  | {
      delivery_id: string
      claim_id: string
      outcome: "failed"
      error: DeliveryError
    }
  | {
      delivery_id: string
      claim_id: string
      outcome: "unknown"
      error?: DeliveryError
    }

export interface DeliveryReportOutput {
  delivery: Delivery
}

export interface EventListInput {
  after_seq: number
  types?: EventType[]
  source_id?: string
  target_id?: string
  limit: number
}

export interface EventListOutput {
  events: DomainEvent[]
  next_after_seq: number
  has_more: boolean
  latest_seq: number
}

export interface RequestContext {
  boundSourceId?: string
}
