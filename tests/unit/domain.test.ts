import { describe, expect, it } from "vitest"
import {
  compareRfc3339Instants,
  formatUtcRfc3339,
  isValidRfc3339WithTimezone,
  parseLowerBoundTimestampMs,
  parseTimestampMs,
} from "../../src/domain/clock.js"
import {
  DEFAULT_MAX_ATTEMPTS,
  parsePostPerchConfig,
  resolveTargetIdempotency,
  resolveTargetMaxAttempts,
  validateBoundSourceId,
} from "../../src/domain/config.js"
import {
  decodeKeysetCursor,
  encodeKeysetCursor,
} from "../../src/domain/cursor.js"
import { PostPerchError } from "../../src/domain/errors.js"
import {
  buildTargetPendingUri,
  canonicalResourceUri,
  parseResourceUri,
  RESOURCE_URI_EVENTS,
  RESOURCE_URI_INBOX,
} from "../../src/domain/events.js"
import { deepJsonEqual } from "../../src/domain/json.js"
import {
  evaluateDeliveryReport,
  isLeaseExpired,
  settleExpiredClaimedDelivery,
} from "../../src/domain/settlement.js"
import type {
  ClaimedDelivery,
  DeliveredDelivery,
} from "../../src/domain/types.js"
import {
  validateDeliveryReportInput,
  validateEventListInput,
  validateMessageCreateInput,
  validateMessageListInput,
  validateMessageSetReadInput,
  validateMessageTriageInput,
} from "../../src/domain/validation.js"

const baseConfig = parsePostPerchConfig({
  sources: [{ source_id: "github-issues" }],
  targets: [
    { target_id: "feishu-idem", idempotency: "delivery_id" },
    { target_id: "feishu-custom", idempotency: "delivery_id", max_attempts: 5 },
    { target_id: "webhook-default" },
    { target_id: "webhook-one", idempotency: "unknown", max_attempts: 1 },
  ],
  lease_ttl: "30s",
})

describe("domain config", () => {
  it("normalizes defaults and enforces max_attempts rules", () => {
    expect(baseConfig.leaseTtlMs).toBe(30_000)
    expect(baseConfig.defaultMaxAttempts).toBe(DEFAULT_MAX_ATTEMPTS)
    expect(resolveTargetIdempotency(baseConfig, "feishu-idem")).toBe(
      "delivery_id",
    )
    expect(resolveTargetMaxAttempts(baseConfig, "feishu-idem")).toBe(3)
    expect(resolveTargetMaxAttempts(baseConfig, "feishu-custom")).toBe(5)
    expect(resolveTargetIdempotency(baseConfig, "webhook-default")).toBe(
      "unknown",
    )
    expect(resolveTargetMaxAttempts(baseConfig, "webhook-default")).toBe(1)
    expect(resolveTargetIdempotency(baseConfig, "removed-target")).toBe(
      "unknown",
    )
    expect(resolveTargetMaxAttempts(baseConfig, "removed-target")).toBe(1)

    expect(() =>
      parsePostPerchConfig({ sources: [], targets: [], lease_ttl: 0 }),
    ).toThrow(/lease_ttl/)
    expect(() =>
      parsePostPerchConfig({
        sources: [],
        targets: [],
        lease_ttl: 1000,
        default_max_attempts: 0,
      }),
    ).toThrow(/default_max_attempts/)
    for (const badMax of [0, -1, 1.5, 2, "1"]) {
      expect(() =>
        parsePostPerchConfig({
          sources: [],
          targets: [{ target_id: "unk", max_attempts: badMax as number }],
          lease_ttl: 1000,
        }),
      ).toThrow(/unknown/)
    }
    expect(() => validateBoundSourceId(baseConfig, "unconfigured")).toThrow(
      /boundSourceId/,
    )
  })
})

describe("domain timestamps, cursor, resource URIs, and JSON equality", () => {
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

  it("encodes/decodes keyset cursors and rejects invalid/mismatched ones", () => {
    const cursor = encodeKeysetCursor(
      "message",
      "2026-12-01T08:00:00.000Z",
      "m1",
    )
    expect(decodeKeysetCursor("message", cursor)).toEqual({
      ts: "2026-12-01T08:00:00.000Z",
      id: "m1",
    })
    expect(() => decodeKeysetCursor("delivery", cursor)).toThrow(PostPerchError)
    expect(() => decodeKeysetCursor("message", "not-valid-cursor")).toThrow(
      PostPerchError,
    )
  })

  it("encodes and parses resource URIs with special characters in target_id", () => {
    expect(parseResourceUri(RESOURCE_URI_EVENTS)).toEqual({ kind: "events" })
    expect(parseResourceUri(RESOURCE_URI_INBOX)).toEqual({ kind: "inbox" })

    const specialTarget = "feishu/ops #1?x=1%20"
    const uri = buildTargetPendingUri(specialTarget)
    expect(parseResourceUri(uri)).toEqual({
      kind: "target_pending",
      targetId: specialTarget,
    })
    expect(parseResourceUri("postperch://targets/a/b/pending")).toBeNull()
    expect(parseResourceUri("postperch://unknown")).toBeNull()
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
  it("allows empty content, enforces trusted source binding, and rejects read/triage fields on message_create", () => {
    const validated = validateMessageCreateInput(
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

    for (const forbidden of [
      "id",
      "received_at",
      "read_status",
      "read_at",
      "triage_status",
      "labels",
      "summary",
      "triaged_by",
      "triaged_at",
    ]) {
      expect(() =>
        validateMessageCreateInput(
          {
            source_id: "github-issues",
            external_id: "ext-1",
            kind: "issue",
            title: "t",
            content: "",
            content_type: "text/plain",
            [forbidden]: "x",
          },
          baseConfig,
        ),
      ).toThrow(PostPerchError)
    }
  })

  it("validates message_list, message_set_read, message_triage, event_list, and delivery_report rules", () => {
    expect(() =>
      validateMessageListInput({
        received_after: "2026-12-01T10:00:00Z",
        received_before: "2026-12-01T09:00:00Z",
      }),
    ).toThrow(PostPerchError)

    expect(() =>
      validateMessageSetReadInput({ message_id: "m1", read: "true" }),
    ).toThrow(PostPerchError)

    const triage = validateMessageTriageInput({
      message_id: "m1",
      triage_status: "triaged",
      actor: "agent",
      labels: ["urgent", "work", "urgent"],
      summary: "Concise summary",
    })
    expect(triage.labels).toEqual(["urgent", "work"])
    expect(triage.summary).toEqual({ kind: "set", value: "Concise summary" })

    expect(
      validateMessageTriageInput({
        message_id: "m1",
        triage_status: "archived",
        actor: "human",
        summary: "",
      }).summary,
    ).toEqual({ kind: "clear" })

    expect(() =>
      validateMessageTriageInput({
        message_id: "m1",
        triage_status: "archived",
        actor: "human",
        summary: "   ",
      }),
    ).toThrow(PostPerchError)

    expect(() =>
      validateEventListInput({ types: ["not.a.real.event"] }),
    ).toThrow(PostPerchError)

    expect(() =>
      validateDeliveryReportInput({
        delivery_id: "d1",
        claim_id: "c1",
        outcome: "delivered",
        receipt: {},
      }),
    ).toThrow(/non-empty JSON object receipt/)
  })
})

describe("domain settlement and max_attempts state machine", () => {
  const claimed: ClaimedDelivery = {
    id: "del-1",
    message_id: "msg-1",
    target_id: "feishu-idem",
    request_id: "req-1",
    status: "claimed",
    attempt_count: 1,
    max_attempts: 2,
    created_at: "2026-11-30T08:00:00.000Z",
    updated_at: "2026-11-30T08:00:01.000Z",
    claim_id: "claim-1",
    lease_expires_at: "2026-11-30T08:00:10.000Z",
  }

  it("requeues delivery_id below max_attempts and settles to max_attempts_exceeded at ceiling", () => {
    const firstExpire = settleExpiredClaimedDelivery(
      claimed,
      "2026-11-30T08:00:10.000Z",
      "delivery_id",
    )
    expect(firstExpire.status).toBe("pending")
    expect(firstExpire.attempt_count).toBe(1)
    expect(firstExpire.max_attempts).toBe(2)

    const secondExpire = settleExpiredClaimedDelivery(
      { ...claimed, attempt_count: 2 },
      "2026-11-30T08:00:25.000Z",
      "delivery_id",
    )
    expect(secondExpire.status).toBe("unknown")
    if (secondExpire.status !== "unknown") {
      throw new Error(`Expected unknown, got ${secondExpire.status}`)
    }
    expect(secondExpire.finalized_by).toBe("lease_expired")
    expect(secondExpire.error.code).toBe("max_attempts_exceeded")
    expect(secondExpire.lease_expires_at).toBe("2026-11-30T08:00:10.000Z")
  })

  it("clears lease_expires_at on sender finalization and supports key-order-independent retry", () => {
    const finalize = evaluateDeliveryReport(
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

    const delivered: DeliveredDelivery = {
      id: "del-1",
      message_id: "msg-1",
      target_id: "feishu-idem",
      request_id: "req-1",
      status: "delivered",
      attempt_count: 1,
      max_attempts: 2,
      created_at: "2026-11-30T08:00:00.000Z",
      updated_at: "2026-11-30T08:00:05.000Z",
      claim_id: "claim-1",
      finalized_by: "sender",
      receipt: { a: 1, b: 2 },
    }
    expect(
      evaluateDeliveryReport(
        delivered,
        {
          delivery_id: "del-1",
          claim_id: "claim-1",
          outcome: "delivered",
          receipt: { b: 2, a: 1 },
        },
        new Date("2026-11-30T09:00:00.000Z"),
        "delivery_id",
      ).kind,
    ).toBe("idempotent")
  })

  it("canonicalizes percent-encoded resource URIs and compares sub-millisecond RFC 3339 bounds accurately", () => {
    const parsedLower = parseResourceUri(
      "postperch://targets/feishu%2fops%231/pending",
    )
    expect(parsedLower).toEqual({
      kind: "target_pending",
      targetId: "feishu/ops#1",
    })
    if (parsedLower === null) {
      throw new Error("Expected parsed resource URI")
    }
    expect(canonicalResourceUri(parsedLower)).toBe(
      "postperch://targets/feishu%2Fops%231/pending",
    )

    const baseMs = parseTimestampMs("2026-12-01T08:00:00.000Z")
    expect(parseLowerBoundTimestampMs("2026-12-01T08:00:00.000000Z")).toBe(
      baseMs,
    )
    expect(parseLowerBoundTimestampMs("2026-12-01T08:00:00.0009Z")).toBe(
      baseMs + 1,
    )
    expect(
      compareRfc3339Instants(
        "2026-12-01T08:00:00.0009Z",
        "2026-12-01T08:00:00.0001Z",
      ),
    ).toBeGreaterThan(0)
    expect(() =>
      validateMessageListInput({
        received_after: "2026-12-01T08:00:00.0009Z",
        received_before: "2026-12-01T08:00:00.0001Z",
      }),
    ).toThrow(PostPerchError)
  })
})
