import { describe, expect, it } from "vitest"
import {
  formatUtcRfc3339,
  isValidRfc3339WithTimezone,
  parseTimestampMs,
} from "../../src/domain/clock.js"
import {
  parsePostPerchConfig,
  resolveTargetIdempotency,
  validateBoundSourceId,
} from "../../src/domain/config.js"
import { PostPerchError } from "../../src/domain/errors.js"
import { deepJsonEqual } from "../../src/domain/json.js"
import {
  evaluateReportDelivery,
  isLeaseExpired,
  settleExpiredClaimedDelivery,
} from "../../src/domain/settlement.js"
import type {
  ClaimedDelivery,
  DeliveredDelivery,
} from "../../src/domain/types.js"
import {
  validateReportDeliveryInput,
  validateSubmitMessageInput,
} from "../../src/domain/validation.js"

const baseConfig = parsePostPerchConfig({
  sources: [{ source_id: "github-issues" }],
  targets: [
    { target_id: "feishu-idem", idempotency: "delivery_id" },
    { target_id: "webhook-default" },
  ],
  lease_ttl: "30s",
})

describe("domain config", () => {
  it("normalizes defaults and rejects invalid static configs", () => {
    expect(baseConfig.leaseTtlMs).toBe(30_000)
    expect(resolveTargetIdempotency(baseConfig, "feishu-idem")).toBe(
      "delivery_id",
    )
    expect(resolveTargetIdempotency(baseConfig, "webhook-default")).toBe(
      "unknown",
    )
    // Target removed from config falls back to "unknown".
    expect(resolveTargetIdempotency(baseConfig, "removed-target")).toBe(
      "unknown",
    )

    expect(() =>
      parsePostPerchConfig({ sources: [], targets: [], lease_ttl: 0 }),
    ).toThrow(/lease_ttl/)
    expect(() =>
      parsePostPerchConfig({
        sources: [{ source_id: "a" }, { source_id: "a" }],
        targets: [],
        lease_ttl: 1000,
      }),
    ).toThrow(/duplicate source_id/)
    expect(() =>
      parsePostPerchConfig({
        sources: [],
        targets: [{ target_id: "t", idempotency: "invalid" }],
        lease_ttl: 1000,
      }),
    ).toThrow(/idempotency/)
    expect(() => validateBoundSourceId(baseConfig, "unconfigured")).toThrow(
      /boundSourceId/,
    )
  })
})

describe("domain timestamps and JSON equality", () => {
  it("validates RFC 3339 timestamps and compares across timezone offsets", () => {
    expect(isValidRfc3339WithTimezone("2026-11-30T08:00:00Z")).toBe(true)
    expect(isValidRfc3339WithTimezone("2026-11-30T16:00:00+08:00")).toBe(true)
    expect(isValidRfc3339WithTimezone("2026-11-30T08:00:00")).toBe(false)
    expect(isValidRfc3339WithTimezone("2026-02-30T08:00:00Z")).toBe(false)

    const utcMs = parseTimestampMs("2026-11-30T08:00:00Z")
    expect(isLeaseExpired("2026-11-30T16:00:00+08:00", utcMs)).toBe(true)
    expect(isLeaseExpired("2026-11-30T16:00:01+08:00", utcMs)).toBe(false)
    expect(formatUtcRfc3339(new Date(utcMs))).toBe("2026-11-30T08:00:00.000Z")
  })

  it("compares JSON objects semantically independent of key order", () => {
    expect(
      deepJsonEqual(
        { a: 1, nested: { x: true, y: [1, 2] } },
        { nested: { y: [1, 2], x: true }, a: 1 },
      ),
    ).toBe(true)
    expect(deepJsonEqual({ a: 1 }, { a: 2 })).toBe(false)
  })
})

describe("domain validation", () => {
  it("allows empty content string and enforces trusted source binding", () => {
    const validated = validateSubmitMessageInput(
      {
        external_id: "ext-1",
        kind: "issue",
        title: "Empty body allowed",
        content: "",
        content_type: "text/markdown",
      },
      baseConfig,
      { boundSourceId: "github-issues" },
    )
    expect(validated.source_id).toBe("github-issues")
    expect(validated.content).toBe("")

    expect(() =>
      validateSubmitMessageInput(
        {
          source_id: "other-source",
          external_id: "ext-1",
          kind: "issue",
          title: "Conflict",
          content: "",
          content_type: "text/plain",
        },
        baseConfig,
        { boundSourceId: "github-issues" },
      ),
    ).toThrow(PostPerchError)
  })

  it("enforces report_delivery payload pairing and non-empty receipt object", () => {
    expect(() =>
      validateReportDeliveryInput({
        delivery_id: "d1",
        claim_id: "c1",
        outcome: "delivered",
        receipt: {},
      }),
    ).toThrow(/non-empty JSON object receipt/)

    expect(() =>
      validateReportDeliveryInput({
        delivery_id: "d1",
        claim_id: "c1",
        outcome: "delivered",
        receipt: { ok: true },
        error: { code: "e", message: "m" },
      }),
    ).toThrow(/must not include error/)

    expect(() =>
      validateReportDeliveryInput({
        delivery_id: "d1",
        claim_id: "c1",
        outcome: "failed",
        receipt: { ok: true },
        error: { code: "e", message: "m" },
      }),
    ).toThrow(/must not include receipt/)

    const unknownWithoutError = validateReportDeliveryInput({
      delivery_id: "d1",
      claim_id: "c1",
      outcome: "unknown",
    })
    expect(unknownWithoutError).toEqual({
      delivery_id: "d1",
      claim_id: "c1",
      outcome: "unknown",
    })
  })
})

describe("domain settlement and report state machine", () => {
  const claimed: ClaimedDelivery = {
    id: "del-1",
    message_id: "msg-1",
    target_id: "feishu-idem",
    request_id: "req-1",
    status: "claimed",
    created_at: "2026-11-30T08:00:00.000Z",
    updated_at: "2026-11-30T08:00:01.000Z",
    claim_id: "claim-1",
    lease_expires_at: "2026-11-30T08:00:10.000Z",
  }

  it("clears lease_expires_at on sender finalization and preserves it on lease_expired", () => {
    const finalize = evaluateReportDelivery(
      claimed,
      {
        delivery_id: "del-1",
        claim_id: "claim-1",
        outcome: "delivered",
        receipt: { ok: true, id: "r1" },
      },
      new Date("2026-11-30T08:00:05.000Z"),
      "delivery_id",
    )
    expect(finalize.kind).toBe("finalize")
    if (finalize.kind !== "finalize") {
      throw new Error(`Expected finalize, got ${finalize.kind}`)
    }
    expect("lease_expires_at" in finalize.delivery).toBe(false)
    expect(finalize.delivery.status).toBe("delivered")

    const expiredUnknown = settleExpiredClaimedDelivery(
      claimed,
      "2026-11-30T08:00:11.000Z",
      "unknown",
    )
    expect(expiredUnknown.status).toBe("unknown")
    if (expiredUnknown.status !== "unknown") {
      throw new Error(`Expected unknown, got ${expiredUnknown.status}`)
    }
    expect(expiredUnknown.finalized_by).toBe("lease_expired")
    expect(expiredUnknown.claim_id).toBe("claim-1")
    expect(expiredUnknown.lease_expires_at).toBe("2026-11-30T08:00:10.000Z")
    expect(expiredUnknown.error.code).toBe("lease_expired")
  })

  it("treats semantically identical receipt retries as idempotent even after expiry", () => {
    const delivered: DeliveredDelivery = {
      id: "del-1",
      message_id: "msg-1",
      target_id: "feishu-idem",
      request_id: "req-1",
      status: "delivered",
      created_at: "2026-11-30T08:00:00.000Z",
      updated_at: "2026-11-30T08:00:05.000Z",
      claim_id: "claim-1",
      finalized_by: "sender",
      receipt: { a: 1, b: 2 },
    }
    const decision = evaluateReportDelivery(
      delivered,
      {
        delivery_id: "del-1",
        claim_id: "claim-1",
        outcome: "delivered",
        receipt: { b: 2, a: 1 },
      },
      new Date("2026-11-30T09:00:00.000Z"),
      "delivery_id",
    )
    expect(decision.kind).toBe("idempotent")
  })
})
