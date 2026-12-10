export type ContentType = "text/plain" | "text/markdown" | "text/html"

export type ReadStatus = "unread" | "read"

export type TriageStatus = "untriaged" | "triaged" | "archived" | "dismissed"

export type TriageActor = "human" | "agent"

export type DeliveryStatus =
  | "pending"
  | "claimed"
  | "delivered"
  | "failed"
  | "unknown"

export type FinalizedBy = "sender" | "lease_expired"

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

export type Delivery =
  | PendingDelivery
  | ClaimedDelivery
  | DeliveredDelivery
  | FailedDelivery
  | SenderUnknownDelivery
  | LeaseExpiredUnknownDelivery

export interface DomainEvent {
  seq: number
  type: EventType
  recorded_at: string
  entity_id: string
  source_id: string
  target_id?: string
  payload: JsonObject
}

export interface EventListOutput {
  events: DomainEvent[]
  next_after_seq: number
  has_more: boolean
  latest_seq: number
}

export interface HealthResponse {
  ok: boolean
  gateway_connected: boolean
  latest_seq: number
  postperch_url: string
}

export interface TargetsResponse {
  targets: string[]
}

export interface MessageListResponse {
  messages: Message[]
  next_cursor: string | null
}

export interface MessageGetResponse {
  message: Message
  deliveries: Delivery[]
}

export interface MessageReadRequest {
  read: boolean
}

export interface MessageReadResponse {
  message: Message
}

export interface ExpectedTriageBaseline {
  triaged_at: string | null
  triaged_by: TriageActor | null
}

export interface MessageTriageRequest {
  triage_status: TriageStatus
  summary?: string | null
  labels?: string[]
  expected?: ExpectedTriageBaseline
  force?: boolean
}

export interface MessageTriageResponse {
  message: Message
}

export interface DeliveryCreateRequest {
  message_id: string
  target_id: string
  request_id: string
}

export interface DeliveryCreateResponse {
  delivery: Delivery
  deduplicated: boolean
}

export interface DeliveryListResponse {
  deliveries: Delivery[]
  next_cursor: string | null
}

export interface DeliveryGetResponse {
  delivery: Delivery
}

export type SseScope = "inbox" | "deliveries"

export type SseEvent =
  | { type: "status"; connected: boolean }
  | { type: "invalidate"; scopes: SseScope[]; seq: number }

export interface ApiErrorDetail {
  code: string
  message: string
  current_message?: Message
}

export interface ApiErrorResponse {
  error: ApiErrorDetail
}
