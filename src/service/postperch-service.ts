import type { PostPerchConfig } from "../domain/config.js"
import type {
  ClaimDeliveryOutput,
  CreateDeliveryOutput,
  GetMessageOutput,
  ReportDeliveryOutput,
  RequestContext,
  SubmitMessageOutput,
} from "../domain/types.js"
import {
  validateClaimDeliveryInput,
  validateCreateDeliveryInput,
  validateGetMessageInput,
  validateReportDeliveryInput,
  validateSubmitMessageInput,
} from "../domain/validation.js"
import type { PostPerchStore } from "../store/interface.js"

export class PostPerchService {
  readonly config: PostPerchConfig
  private readonly store: PostPerchStore

  constructor(config: PostPerchConfig, store: PostPerchStore) {
    this.config = config
    this.store = store
  }

  recoverOnStartup(): number {
    return this.store.recoverExpiredLeases()
  }

  submitMessage(
    raw: unknown,
    context: RequestContext = {},
  ): SubmitMessageOutput {
    const input = validateSubmitMessageInput(raw, this.config, context)
    return this.store.submitMessage(input)
  }

  getMessage(raw: unknown): GetMessageOutput {
    const input = validateGetMessageInput(raw)
    return this.store.getMessage(input)
  }

  createDelivery(raw: unknown): CreateDeliveryOutput {
    const input = validateCreateDeliveryInput(raw, this.config)
    return this.store.createDelivery(input)
  }

  claimDelivery(raw: unknown): ClaimDeliveryOutput {
    const input = validateClaimDeliveryInput(raw, this.config)
    return this.store.claimDelivery(input)
  }

  reportDelivery(raw: unknown): ReportDeliveryOutput {
    const input = validateReportDeliveryInput(raw)
    return this.store.reportDelivery(input)
  }

  close(): void {
    this.store.close()
  }
}
