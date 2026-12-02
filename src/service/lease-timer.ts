import { type Clock, systemClock } from "../domain/clock.js"

// Node.js timers cap setTimeout delay at 2^31 - 1 ms (~24.85 days); larger values wrap to 1ms.
export const MAX_TIMEOUT_DELAY_MS = 2_147_483_647
export const DEFAULT_RETRY_BACKOFF_MS = 1_000
export const MAX_RETRY_BACKOFF_MS = 30_000

export interface TimerScheduler {
  setTimeout(callback: () => void, delayMs: number): unknown
  clearTimeout(handle: unknown): void
}

const defaultScheduler: TimerScheduler = {
  setTimeout(callback, delayMs) {
    const timer = globalThis.setTimeout(callback, delayMs)
    if (typeof timer === "object" && "unref" in timer) {
      timer.unref()
    }
    return timer
  },
  clearTimeout(handle) {
    globalThis.clearTimeout(handle as ReturnType<typeof globalThis.setTimeout>)
  },
}

export interface NextDeadlineTimerOptions {
  getNextDeadlineMs: () => number | null
  onDeadlineReached: () => void
  clock?: Clock
  scheduler?: TimerScheduler
  retryBackoffMs?: number
  maxRetryBackoffMs?: number
}

export class NextDeadlineTimer {
  private readonly getNextDeadlineMs: () => number | null
  private readonly onDeadlineReached: () => void
  private readonly clock: Clock
  private readonly scheduler: TimerScheduler
  private readonly retryBackoffMs: number
  private readonly maxRetryBackoffMs: number
  private handle: unknown = undefined
  private stopped = false
  private consecutiveErrors = 0

  constructor(options: NextDeadlineTimerOptions) {
    this.getNextDeadlineMs = options.getNextDeadlineMs
    this.onDeadlineReached = options.onDeadlineReached
    this.clock = options.clock ?? systemClock
    this.scheduler = options.scheduler ?? defaultScheduler
    this.retryBackoffMs = Math.max(
      1,
      Math.trunc(options.retryBackoffMs ?? DEFAULT_RETRY_BACKOFF_MS),
    )
    this.maxRetryBackoffMs = Math.max(
      this.retryBackoffMs,
      Math.trunc(options.maxRetryBackoffMs ?? MAX_RETRY_BACKOFF_MS),
    )
  }

  reschedule(): void {
    this.rescheduleInternal(false)
  }

  private rescheduleInternal(runIfDue: boolean): void {
    if (this.stopped) {
      return
    }
    this.clearCurrent()

    let deadlineMs: number | null
    try {
      deadlineMs = this.getNextDeadlineMs()
    } catch (error) {
      console.error("PostPerch lease timer deadline lookup failed:", error)
      this.scheduleBackoff()
      return
    }

    if (deadlineMs === null) {
      this.consecutiveErrors = 0
      return
    }

    const remainingMs = deadlineMs - this.clock.now().getTime()
    if (runIfDue && remainingMs <= 0) {
      this.executeSettlement()
      return
    }

    // Clamp to [1, 2^31 - 1] so early ~1ms wakes and >24.85-day leases never spin or overflow.
    const delayMs = Math.min(Math.max(remainingMs, 1), MAX_TIMEOUT_DELAY_MS)

    this.handle = this.scheduler.setTimeout(() => {
      this.handle = undefined
      if (this.stopped) {
        return
      }
      if (this.clock.now().getTime() < deadlineMs) {
        this.rescheduleInternal(false)
        return
      }
      this.executeSettlement()
    }, delayMs)
  }

  private executeSettlement(): void {
    try {
      this.onDeadlineReached()
      this.consecutiveErrors = 0
    } catch (error) {
      console.error("PostPerch lease timer settlement failed:", error)
      this.scheduleBackoff()
      return
    }

    // Only reschedule if onDeadlineReached's post-commit hook did not already arm the next timer.
    if (this.handle === undefined && !this.stopped) {
      this.rescheduleInternal(false)
    }
  }

  private scheduleBackoff(): void {
    if (this.stopped) {
      return
    }
    this.clearCurrent()
    this.consecutiveErrors += 1
    const delayMs = Math.min(
      this.retryBackoffMs * 2 ** (this.consecutiveErrors - 1),
      this.maxRetryBackoffMs,
    )
    this.handle = this.scheduler.setTimeout(() => {
      this.handle = undefined
      if (this.stopped) {
        return
      }
      this.rescheduleInternal(true)
    }, delayMs)
  }

  stop(): void {
    this.stopped = true
    this.clearCurrent()
  }

  private clearCurrent(): void {
    if (this.handle !== undefined) {
      this.scheduler.clearTimeout(this.handle)
      this.handle = undefined
    }
  }
}
