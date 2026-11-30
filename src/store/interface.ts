import type {
  ClaimDeliveryInput,
  ClaimDeliveryOutput,
  CreateDeliveryInput,
  CreateDeliveryOutput,
  GetMessageInput,
  GetMessageOutput,
  ReportDeliveryInput,
  ReportDeliveryOutput,
  SubmitMessageInput,
  SubmitMessageOutput,
} from "../domain/types.js"

export interface PostPerchStore {
  recoverExpiredLeases(): number
  submitMessage(input: SubmitMessageInput): SubmitMessageOutput
  getMessage(input: GetMessageInput): GetMessageOutput
  createDelivery(input: CreateDeliveryInput): CreateDeliveryOutput
  claimDelivery(input: ClaimDeliveryInput): ClaimDeliveryOutput
  reportDelivery(input: ReportDeliveryInput): ReportDeliveryOutput
  close(): void
}
