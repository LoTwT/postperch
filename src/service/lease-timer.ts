import { type Clock, systemClock } from "../domain/clock.js"

// Node.js timers cap setTimeout delay at 2^31 - 1 ms (~24.85 days); larger values wrap to 1ms.
export const MAX_TIMEOUT_DELAY_MS = 2_147_483_647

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
}

export class NextDeadlineTimer {
  private readonly getNextDeadlineMs: () => number | null
  private readonly onDeadlineReached: () => void
  private readonly clock: Clock
  private readonly scheduler: TimerScheduler
  private handle: unknown = undefined
  private stopped = false

  constructor(options: NextDeadlineTimerOptions) {
    this.getNextDeadlineMs = options.getNextDeadlineMs
    this.onDeadlineReached = options.onDeadlineReached
    this.clock = options.clock ?? systemClock
    this.scheduler = options.scheduler ?? defaultScheduler
  }

  reschedule(): void {
    if (this.stopped) {
      return
    }
    this.clearCurrent()

    const deadlineMs = this.getNextDeadlineMs()
    if (deadlineMs === null) {
      return
    }

    const remainingMs = deadlineMs - this.clock.now().getTime()
    // Clamp to [1, 2^31 - 1] so early ~1ms wakes and >24.85-day leases never spin or overflow.
    const delayMs = Math.min(Math.max(remainingMs, 1), MAX_TIMEOUT_DELAY_MS)

    this.handle = this.scheduler.setTimeout(() => {
      this.handle = undefined
      if (this.stopped) {
        return
      }
      if (this.clock.now().getTime() < deadlineMs) {
        this.reschedule()
        return
      }
      try {
        this.onDeadlineReached()
      } catch (error) {
        console.error("PostPerch lease timer settlement failed:", error)
      } finally {
        this.reschedule()
      }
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
