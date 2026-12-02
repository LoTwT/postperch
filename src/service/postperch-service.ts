import { type Clock, systemClock } from "../domain/clock.js"
import type { PostPerchConfig } from "../domain/config.js"
import { invalidArgument } from "../domain/errors.js"
import {
  canonicalResourceUri,
  type ParsedResourceUri,
  parseResourceUri,
} from "../domain/events.js"
import type {
  DeliveryClaimOutput,
  DeliveryCreateOutput,
  DeliveryGetOutput,
  DeliveryListOutput,
  DeliveryReportOutput,
  EventListOutput,
  MessageCreateOutput,
  MessageGetOutput,
  MessageListOutput,
  MessageSetReadOutput,
  MessageTriageOutput,
  RequestContext,
} from "../domain/types.js"
import {
  validateDeliveryClaimInput,
  validateDeliveryCreateInput,
  validateDeliveryGetInput,
  validateDeliveryListInput,
  validateDeliveryReportInput,
  validateEventListInput,
  validateMessageCreateInput,
  validateMessageGetInput,
  validateMessageListInput,
  validateMessageSetReadInput,
  validateMessageTriageInput,
} from "../domain/validation.js"
import type { PostPerchStore, ResourceWatermark } from "../store/interface.js"
import { ResourceEventBus, type ResourceUpdateListener } from "./event-bus.js"
import { NextDeadlineTimer, type TimerScheduler } from "./lease-timer.js"

export interface PostPerchServiceOptions {
  clock?: Clock
  timerScheduler?: TimerScheduler
}

export class PostPerchService {
  readonly config: PostPerchConfig
  private readonly store: PostPerchStore
  private readonly clock: Clock
  private readonly timerScheduler: TimerScheduler | undefined
  private readonly eventBus = new ResourceEventBus()
  private leaseTimer: NextDeadlineTimer | undefined

  constructor(
    config: PostPerchConfig,
    store: PostPerchStore,
    options: PostPerchServiceOptions = {},
  ) {
    this.config = config
    this.store = store
    this.clock = options.clock ?? store.clock ?? systemClock
    this.timerScheduler = options.timerScheduler

    // Post-COMMIT side effects must never turn an already-committed write into a tool failure.
    this.store.setCommitListener((receipt) => {
      if (receipt.events.length > 0) {
        try {
          this.eventBus.publishEvents(receipt.events)
        } catch (error) {
          console.error("PostPerch post-commit event publish failed:", error)
        }
      }
      if (receipt.deliveryStateChanged) {
        try {
          this.leaseTimer?.reschedule()
        } catch (error) {
          console.error(
            "PostPerch post-commit lease timer reschedule failed:",
            error,
          )
        }
      }
    })
  }

  recoverOnStartup(): number {
    const count = this.store.recoverExpiredLeases()
    this.leaseTimer?.reschedule()
    return count
  }

  enableLeaseTimer(): void {
    if (this.leaseTimer !== undefined) {
      this.leaseTimer.reschedule()
      return
    }
    this.leaseTimer = new NextDeadlineTimer({
      getNextDeadlineMs: () => this.store.getNextLeaseExpirationMs(),
      onDeadlineReached: () => {
        this.store.recoverExpiredLeases()
      },
      clock: this.clock,
      ...(this.timerScheduler !== undefined
        ? { scheduler: this.timerScheduler }
        : {}),
    })
    this.leaseTimer.reschedule()
  }

  resolveResourceUri(uri: string): ParsedResourceUri {
    const parsed = parseResourceUri(uri)
    if (parsed === null) {
      throw invalidArgument(`Unknown resource URI: "${uri}"`)
    }
    if (
      parsed.kind === "target_pending" &&
      !this.config.targets.has(parsed.targetId)
    ) {
      throw invalidArgument(
        `Resource target_id "${parsed.targetId}" is not configured`,
      )
    }
    return parsed
  }

  readResource(uri: string): ResourceWatermark {
    const parsed = this.resolveResourceUri(uri)
    return this.store.getResourceWatermark(parsed)
  }

  subscribeResource(uri: string, listener: ResourceUpdateListener): () => void {
    const parsed = this.resolveResourceUri(uri)
    return this.eventBus.subscribe(canonicalResourceUri(parsed), listener)
  }

  messageCreate(
    raw: unknown,
    context: RequestContext = {},
  ): MessageCreateOutput {
    const input = validateMessageCreateInput(raw, this.config, context)
    return this.store.messageCreate(input)
  }

  messageGet(raw: unknown): MessageGetOutput {
    const input = validateMessageGetInput(raw)
    return this.store.messageGet(input)
  }

  messageList(raw: unknown): MessageListOutput {
    const input = validateMessageListInput(raw)
    return this.store.messageList(input)
  }

  messageSetRead(raw: unknown): MessageSetReadOutput {
    const input = validateMessageSetReadInput(raw)
    return this.store.messageSetRead(input)
  }

  messageTriage(raw: unknown): MessageTriageOutput {
    const input = validateMessageTriageInput(raw)
    return this.store.messageTriage(input)
  }

  deliveryCreate(raw: unknown): DeliveryCreateOutput {
    const input = validateDeliveryCreateInput(raw, this.config)
    return this.store.deliveryCreate(input)
  }

  deliveryGet(raw: unknown): DeliveryGetOutput {
    const input = validateDeliveryGetInput(raw)
    return this.store.deliveryGet(input)
  }

  deliveryList(raw: unknown): DeliveryListOutput {
    const input = validateDeliveryListInput(raw)
    return this.store.deliveryList(input)
  }

  deliveryClaim(raw: unknown): DeliveryClaimOutput {
    const input = validateDeliveryClaimInput(raw, this.config)
    return this.store.deliveryClaim(input)
  }

  deliveryReport(raw: unknown): DeliveryReportOutput {
    const input = validateDeliveryReportInput(raw)
    return this.store.deliveryReport(input)
  }

  eventList(raw: unknown): EventListOutput {
    const input = validateEventListInput(raw)
    return this.store.eventList(input)
  }

  close(): void {
    this.leaseTimer?.stop()
    this.leaseTimer = undefined
    this.store.setCommitListener(undefined)
    this.eventBus.clear()
    this.store.close()
  }
}
