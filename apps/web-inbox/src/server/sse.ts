import type { IncomingMessage, ServerResponse } from "node:http"
import type { SseEvent } from "../shared/types.js"

const DEFAULT_HEARTBEAT_MS = 20_000
const DEFAULT_RETRY_MS = 2_000

export interface SseHubOptions {
  heartbeatMs?: number
  retryMs?: number
}

export class SseHub {
  private readonly clients = new Set<ServerResponse>()
  private readonly heartbeatMs: number
  private readonly retryMs: number
  private heartbeatTimer: ReturnType<typeof setInterval> | undefined

  constructor(options: SseHubOptions = {}) {
    this.heartbeatMs = options.heartbeatMs ?? DEFAULT_HEARTBEAT_MS
    this.retryMs = options.retryMs ?? DEFAULT_RETRY_MS
  }

  get clientCount(): number {
    return this.clients.size
  }

  attach(
    req: IncomingMessage,
    res: ServerResponse,
    currentConnected: boolean,
  ): void {
    res.writeHead(200, {
      "content-type": "text/event-stream; charset=utf-8",
      "cache-control": "no-cache",
      "connection": "keep-alive",
      "x-content-type-options": "nosniff",
    })
    res.write(`retry: ${this.retryMs}\n\n`)

    this.clients.add(res)
    this.ensureHeartbeat()
    this.writeEvent(res, { type: "status", connected: currentConnected })

    const cleanup = () => {
      this.removeClient(res)
    }
    req.on("close", cleanup)
    res.on("close", cleanup)
    res.on("error", cleanup)
  }

  broadcast(event: SseEvent): void {
    for (const client of this.clients) {
      this.writeEvent(client, event)
    }
  }

  closeAll(): void {
    if (this.heartbeatTimer !== undefined) {
      clearInterval(this.heartbeatTimer)
      this.heartbeatTimer = undefined
    }
    for (const client of this.clients) {
      this.clients.delete(client)
      try {
        client.end()
      } catch {
        // Ignore write errors during shutdown.
      }
    }
  }

  private ensureHeartbeat(): void {
    if (this.heartbeatTimer !== undefined || this.heartbeatMs <= 0) {
      return
    }
    this.heartbeatTimer = setInterval(() => {
      for (const client of this.clients) {
        try {
          client.write(": keepalive\n\n")
        } catch {
          this.removeClient(client)
        }
      }
    }, this.heartbeatMs)
    this.heartbeatTimer.unref()
  }

  private removeClient(res: ServerResponse): void {
    this.clients.delete(res)
    if (this.clients.size === 0 && this.heartbeatTimer !== undefined) {
      clearInterval(this.heartbeatTimer)
      this.heartbeatTimer = undefined
    }
  }

  private writeEvent(res: ServerResponse, event: SseEvent): void {
    try {
      res.write(`data: ${JSON.stringify(event)}\n\n`)
    } catch {
      this.removeClient(res)
    }
  }
}
