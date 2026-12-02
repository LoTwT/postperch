import type { Clock } from "../domain/clock.js"
import type { ParsedResourceUri } from "../domain/events.js"
import type {
  DeliveryClaimInput,
  DeliveryClaimOutput,
  DeliveryCreateInput,
  DeliveryCreateOutput,
  DeliveryGetInput,
  DeliveryGetOutput,
  DeliveryListInput,
  DeliveryListOutput,
  DeliveryReportInput,
  DeliveryReportOutput,
  DomainEvent,
  EventListInput,
  EventListOutput,
  MessageCreateInput,
  MessageCreateOutput,
  MessageGetInput,
  MessageGetOutput,
  MessageListInput,
  MessageListOutput,
  MessageSetReadInput,
  MessageSetReadOutput,
  MessageTriageInput,
  MessageTriageOutput,
} from "../domain/types.js"

export interface StoreCommitReceipt {
  events: DomainEvent[]
  deliveryStateChanged: boolean
}

export type StoreCommitListener = (receipt: StoreCommitReceipt) => void

export type ResourceWatermark =
  | { latest_seq: number }
  | { target_id: string; latest_seq: number }

export interface PostPerchStore {
  readonly clock?: Clock
  setCommitListener(listener: StoreCommitListener | undefined): void
  recoverExpiredLeases(): number
  getNextLeaseExpirationMs(): number | null
  getResourceWatermark(resource: ParsedResourceUri): ResourceWatermark

  messageCreate(input: MessageCreateInput): MessageCreateOutput
  messageGet(input: MessageGetInput): MessageGetOutput
  messageList(input: MessageListInput): MessageListOutput
  messageSetRead(input: MessageSetReadInput): MessageSetReadOutput
  messageTriage(input: MessageTriageInput): MessageTriageOutput

  deliveryCreate(input: DeliveryCreateInput): DeliveryCreateOutput
  deliveryGet(input: DeliveryGetInput): DeliveryGetOutput
  deliveryList(input: DeliveryListInput): DeliveryListOutput
  deliveryClaim(input: DeliveryClaimInput): DeliveryClaimOutput
  deliveryReport(input: DeliveryReportInput): DeliveryReportOutput

  eventList(input: EventListInput): EventListOutput
  close(): void
}
