import { mkdtempSync, rmSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { describe, expect, it } from "vitest"
import type { Clock } from "../../src/domain/clock.js"
import { parsePostPerchConfig } from "../../src/domain/config.js"
import { PostPerchService } from "../../src/service/postperch-service.js"
import { SqliteStore } from "../../src/store/sqlite-store.js"

function createControllableClock(initialIso: string): {
  clock: Clock
  advanceMs: (ms: number) => void
} {
  let currentMs = Date.parse(initialIso)
  return {
    clock: {
      now: () => new Date(currentMs),
    },
    advanceMs: (ms: number) => {
      currentMs += ms
    },
  }
}

describe("SqliteStore edge invariants", () => {
  it("settles expired claimed deliveries on create_delivery idempotent hit", () => {
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [
        { target_id: "t-idem", idempotency: "delivery_id" },
        { target_id: "t-unk", idempotency: "unknown" },
      ],
      lease_ttl: "10s",
    })
    const { clock, advanceMs } = createControllableClock("2026-11-30T08:00:00Z")
    const store = new SqliteStore({ dbPath: ":memory:", config, clock })
    const service = new PostPerchService(config, store)

    try {
      const { message } = service.submitMessage({
        source_id: "src",
        external_id: "e1",
        kind: "issue",
        title: "Test",
        content: "Body",
        content_type: "text/plain",
      })
      service.createDelivery({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "req-idem",
      })
      service.createDelivery({
        message_id: message.id,
        target_id: "t-unk",
        request_id: "req-unk",
      })

      service.claimDelivery({ target_id: "t-idem" })
      service.claimDelivery({ target_id: "t-unk" })

      advanceMs(10_000)

      const idemHit = service.createDelivery({
        message_id: message.id,
        target_id: "t-idem",
        request_id: "req-idem",
      })
      expect(idemHit.deduplicated).toBe(true)
      expect(idemHit.delivery.status).toBe("pending")

      const unkHit = service.createDelivery({
        message_id: message.id,
        target_id: "t-unk",
        request_id: "req-unk",
      })
      expect(unkHit.deduplicated).toBe(true)
      expect(unkHit.delivery.status).toBe("unknown")
      if (unkHit.delivery.status !== "unknown") {
        throw new Error(`Expected unknown, got ${unkHit.delivery.status}`)
      }
      expect(unkHit.delivery.finalized_by).toBe("lease_expired")
    } finally {
      service.close()
    }
  })

  it("treats a target removed from config as idempotency=unknown during recovery", () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-removed-target-"))
    const dbPath = join(dir, "db.sqlite")
    const { clock, advanceMs } = createControllableClock("2026-11-30T08:00:00Z")

    try {
      const initialConfig = parsePostPerchConfig({
        sources: [{ source_id: "src" }],
        targets: [{ target_id: "t-removed", idempotency: "delivery_id" }],
        lease_ttl: "10s",
      })
      const service1 = new PostPerchService(
        initialConfig,
        new SqliteStore({ dbPath, config: initialConfig, clock }),
      )
      const { message } = service1.submitMessage({
        source_id: "src",
        external_id: "e1",
        kind: "issue",
        title: "Removed target",
        content: "Body",
        content_type: "text/plain",
      })
      service1.createDelivery({
        message_id: message.id,
        target_id: "t-removed",
        request_id: "req-1",
      })
      service1.claimDelivery({ target_id: "t-removed" })
      service1.close()

      advanceMs(15_000)

      // Restart with t-removed removed from static config.
      const updatedConfig = parsePostPerchConfig({
        sources: [{ source_id: "src" }],
        targets: [],
        lease_ttl: "10s",
      })
      const service2 = new PostPerchService(
        updatedConfig,
        new SqliteStore({ dbPath, config: updatedConfig, clock }),
      )
      try {
        expect(service2.recoverOnStartup()).toBe(1)
        const { deliveries } = service2.getMessage({ message_id: message.id })
        expect(deliveries).toHaveLength(1)
        const rec = deliveries[0]
        if (!rec || rec.status !== "unknown") {
          throw new Error(`Expected unknown, got ${String(rec?.status)}`)
        }
        expect(rec.finalized_by).toBe("lease_expired")
      } finally {
        service2.close()
      }
    } finally {
      rmSync(dir, { recursive: true, force: true })
    }
  })

  it("preserves custom fields on error objects for idempotency and conflict checks", () => {
    const config = parsePostPerchConfig({
      sources: [{ source_id: "src" }],
      targets: [{ target_id: "t", idempotency: "delivery_id" }],
      lease_ttl: "10s",
    })
    const { clock } = createControllableClock("2026-11-30T08:00:00Z")
    const service = new PostPerchService(
      config,
      new SqliteStore({ dbPath: ":memory:", config, clock }),
    )
    try {
      const { message } = service.submitMessage({
        source_id: "src",
        external_id: "e1",
        kind: "issue",
        title: "Error fields",
        content: "Body",
        content_type: "text/plain",
      })
      service.createDelivery({
        message_id: message.id,
        target_id: "t",
        request_id: "req-err",
      })
      const claimed = service.claimDelivery({ target_id: "t" })
      if (!claimed.delivery) {
        throw new Error("Expected delivery to be claimed")
      }
      service.reportDelivery({
        delivery_id: claimed.delivery.id,
        claim_id: claimed.delivery.claim_id,
        outcome: "failed",
        error: { code: "e", message: "m", retryable: false },
      })

      expect(() =>
        service.reportDelivery({
          delivery_id: claimed.delivery.id,
          claim_id: claimed.delivery.claim_id,
          outcome: "failed",
          error: { code: "e", message: "m", retryable: true },
        }),
      ).toThrow(/conflicts/)
    } finally {
      service.close()
    }
  })
})
