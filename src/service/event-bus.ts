import { affectedResourceUrisForEvents } from "../domain/events.js"
import type { DomainEvent } from "../domain/types.js"

export type ResourceUpdateListener = (uri: string) => void

export class ResourceEventBus {
  private readonly listeners = new Map<string, Set<ResourceUpdateListener>>()

  subscribe(uri: string, listener: ResourceUpdateListener): () => void {
    let bucket = this.listeners.get(uri)
    if (bucket === undefined) {
      bucket = new Set<ResourceUpdateListener>()
      this.listeners.set(uri, bucket)
    }
    bucket.add(listener)

    return () => {
      const current = this.listeners.get(uri)
      if (current === undefined) {
        return
      }
      current.delete(listener)
      if (current.size === 0) {
        this.listeners.delete(uri)
      }
    }
  }

  publishEvents(events: readonly DomainEvent[]): void {
    const affectedUris = affectedResourceUrisForEvents(events)
    for (const uri of affectedUris) {
      const bucket = this.listeners.get(uri)
      if (bucket === undefined) {
        continue
      }
      for (const listener of Array.from(bucket)) {
        try {
          listener(uri)
        } catch (error) {
          console.error(`Resource update listener failed for "${uri}":`, error)
        }
      }
    }
  }

  clear(): void {
    this.listeners.clear()
  }
}
