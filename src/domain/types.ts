export type ContentType = "text/plain" | "text/markdown" | "text/html"

export type TargetIdempotency = "delivery_id" | "unknown"

export type DeliveryStatus =
  | "pending"
  | "claimed"
  | "delivered"
  | "failed"
  | "unknown"

export type ReportOutcome = "delivered" | "failed" | "unknown"

export type FinalizedBy = "sender" | "lease_expired"

export type JsonObject = Record<string, unknown>

export interface DeliveryError {
  code: string
  message: string
  details?: unknown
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
}

interface DeliveryBase {
  id: string
  message_id: string
  target_id: string
  request_id: string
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

export interface SubmitMessageInput {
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

export interface SubmitMessageOutput {
  message: Message
  deduplicated: boolean
}

export interface GetMessageInput {
  message_id: string
}

export interface GetMessageOutput {
  message: Message
  deliveries: Delivery[]
}

export interface CreateDeliveryInput {
  message_id: string
  target_id: string
  request_id: string
}

export interface CreateDeliveryOutput {
  delivery: Delivery
  deduplicated: boolean
}

export interface ClaimDeliveryInput {
  target_id: string
}

export type ClaimDeliveryOutput =
  | { delivery: ClaimedDelivery; message: Message }
  | { delivery: null; message: null }

export type ReportDeliveryInput =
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

export interface ReportDeliveryOutput {
  delivery: Delivery
}

export interface RequestContext {
  boundSourceId?: string
}
