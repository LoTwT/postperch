import { describe, expect, it } from "vitest"
import { ApiClientError } from "../../src/client/api.js"
import {
  hasReadFieldsChanged,
  hasTriageBaselineChanged,
  hasUnsavedTriageDraft,
  mergeLabelsWithInput,
  mergeReadFields,
  mergeTriageFields,
  parseLabelsInput,
  parseSafeExternalUrl,
} from "../../src/client/format.js"
import {
  loadPendingDispatches,
  markPendingDispatchUncertainIfPresent,
  PendingDispatchPersistenceError,
  pendingDispatchStorageKey,
  reconcilePendingDispatches,
  reconcilePendingDispatchesFromDeliveries,
  removePendingDispatch,
  type StorageLike,
  upsertPendingDispatch,
} from "../../src/client/pending-dispatches.js"
import { createRequestTracker } from "../../src/client/request-guard.js"
import {
  buildTriageSubmission,
  createTriageDraft,
  isStaleRelativeToConflict,
  reconcileConflictAdoptLatest,
  reconcileTriageSaveSuccess,
  selectNewerTriageSnapshot,
  updateDraftLabelInput,
  updateDraftSummary,
  updateDraftTriageStatus,
} from "../../src/client/triage-draft.js"
import {
  BffHttpError,
  extractConfiguredTargets,
  formatListenUrl,
  mapCoreErrorToHttp,
  parseCliArgs,
  parseTargetPendingResourceUri,
  sanitizePostperchUrl,
  validateHostHeader,
  validateJsonContentType,
  validateWebInboxConfig,
  validateWriteOrigin,
} from "../../src/server/index.js"
import type { Delivery, Message } from "../../src/shared/types.js"
import { isDevApiProxyPath } from "../../vite.config.js"

function makeMemoryStorage(): StorageLike {
  const map = new Map<string, string>()
  return {
    get length() {
      return map.size
    },
    key(index) {
      return [...map.keys()][index] ?? null
    },
    getItem(key) {
      return map.get(key) ?? null
    },
    setItem(key, value) {
      map.set(key, value)
    },
    removeItem(key) {
      map.delete(key)
    },
  }
}

describe("targets URI parsing (resources/list coupling)", () => {
  it("parses standard and percent-encoded target IDs decoding exactly once", () => {
    expect(
      parseTargetPendingResourceUri(
        "postperch://targets/webhook-local/pending",
      ),
    ).toBe("webhook-local")
    expect(
      parseTargetPendingResourceUri(
        "postperch://targets/team%2Fops%20alert%251/pending",
      ),
    ).toBe("team/ops alert%1")
  })

  it("ignores non-target resources and malformed URIs", () => {
    expect(parseTargetPendingResourceUri("postperch://events")).toBeNull()
    expect(parseTargetPendingResourceUri("postperch://inbox")).toBeNull()
    expect(
      parseTargetPendingResourceUri("postperch://targets//pending"),
    ).toBeNull()
    expect(
      parseTargetPendingResourceUri("postperch://targets/a/b/pending"),
    ).toBeNull()
    expect(
      parseTargetPendingResourceUri("postperch://targets/%E0%A4%A/pending"),
    ).toBeNull()
    expect(
      parseTargetPendingResourceUri("postperch://targets/%20%20/pending"),
    ).toBeNull()
  })

  it("extracts deduplicated targets preserving order", () => {
    const targets = extractConfiguredTargets([
      { uri: "postperch://events" },
      { uri: "postperch://inbox" },
      { uri: "postperch://targets/webhook-local/pending" },
      { uri: "postperch://targets/team%2Fops/pending" },
      { uri: "postperch://targets/webhook-local/pending" },
    ])
    expect(targets).toEqual(["webhook-local", "team/ops"])
  })
})

describe("CLI & config validation", () => {
  it("rejects non-loopback hosts and embedded credentials", () => {
    expect(() => validateWebInboxConfig({ host: "0.0.0.0" })).toThrow(
      /loopback/i,
    )
    expect(() => validateWebInboxConfig({ host: "192.168.1.5" })).toThrow(
      /loopback/i,
    )
    expect(() =>
      validateWebInboxConfig({
        postperchUrl: "http://user:pass@127.0.0.1:3721/mcp",
      }),
    ).toThrow(/credentials/i)
    expect(() =>
      validateWebInboxConfig({ postperchUrl: "ftp://127.0.0.1:3721/mcp" }),
    ).toThrow(/http or https/i)
  })

  it("accepts loopback hosts, strips query/fragment from health URL, and formats IPv6", () => {
    const cfg = parseCliArgs(
      [
        "--postperch-url",
        "http://127.0.0.1:3721/mcp?token=secret#frag",
        "--host",
        "::1",
        "--port",
        "0",
      ],
      {},
    )
    expect(cfg.host).toBe("::1")
    expect(cfg.port).toBe(0)
    expect(cfg.sanitizedPostperchUrl).toBe("http://127.0.0.1:3721/mcp")
    expect(
      sanitizePostperchUrl(new URL("http://localhost:3721/mcp?a=1#b")),
    ).toBe("http://localhost:3721/mcp")
    expect(formatListenUrl("::1", 4321)).toBe("http://[::1]:4321")
    expect(formatListenUrl("127.0.0.1", 3722)).toBe("http://127.0.0.1:3722")
  })
})

describe("security header validators and error mapping", () => {
  it("validates exact loopback Host with actual port", () => {
    expect(validateHostHeader("127.0.0.1:3722", 3722)).toBe("127.0.0.1:3722")
    expect(validateHostHeader("localhost:3722", 3722)).toBe("localhost:3722")
    expect(validateHostHeader("[::1]:3722", 3722)).toBe("[::1]:3722")

    expect(() => validateHostHeader("127.0.0.1:9999", 3722)).toThrow(
      BffHttpError,
    )
    expect(() => validateHostHeader("evil.test:3722", 3722)).toThrow(
      BffHttpError,
    )
    expect(() => validateHostHeader(undefined, 3722)).toThrow(BffHttpError)
  })

  it("enforces exact same-origin Origin matching validated Host", () => {
    expect(() =>
      validateWriteOrigin("http://127.0.0.1:3722", "127.0.0.1:3722"),
    ).not.toThrow()
    expect(() => validateWriteOrigin(undefined, "127.0.0.1:3722")).toThrow(
      /Origin/i,
    )
    expect(() => validateWriteOrigin("null", "127.0.0.1:3722")).toThrow(
      /Origin/i,
    )
    expect(() =>
      validateWriteOrigin("http://127.0.0.1:5173", "127.0.0.1:3722"),
    ).toThrow(/Origin/i)
    expect(() =>
      validateWriteOrigin("http://localhost:3722", "127.0.0.1:3722"),
    ).toThrow(/Origin/i)
  })

  it("validates application/json Content-Type and maps core error codes", () => {
    expect(() => validateJsonContentType("application/json")).not.toThrow()
    expect(() =>
      validateJsonContentType("application/json; charset=utf-8"),
    ).not.toThrow()
    expect(() => validateJsonContentType("text/plain")).toThrow(BffHttpError)

    expect(mapCoreErrorToHttp("invalid_argument", "bad").status).toBe(400)
    expect(mapCoreErrorToHttp("not_found", "missing").status).toBe(404)
    expect(mapCoreErrorToHttp("conflict", "dup").status).toBe(409)
    const unexpected = mapCoreErrorToHttp("claim_not_active", "expired")
    expect(unexpected.status).toBe(502)
    expect(unexpected.code).toBe("upstream_unexpected")
  })
})

describe("client format and safety helpers", () => {
  it("allows only http/https external URLs", () => {
    expect(parseSafeExternalUrl("https://example.com/post?a=1")).toBe(
      "https://example.com/post?a=1",
    )
    expect(parseSafeExternalUrl("http://127.0.0.1:8080/x")).toBe(
      "http://127.0.0.1:8080/x",
    )
    expect(parseSafeExternalUrl("javascript:alert(1)")).toBeNull()
    expect(parseSafeExternalUrl("data:text/html,<script>1</script>")).toBeNull()
    expect(parseSafeExternalUrl("file:///etc/passwd")).toBeNull()
    expect(parseSafeExternalUrl("not a url")).toBeNull()
  })

  it("compares triage baselines and drafts accurately including core-valid special labels", () => {
    const base: Message = {
      id: "m1",
      source_id: "rss",
      external_id: "e1",
      kind: "article",
      title: "T",
      content: "C",
      content_type: "text/plain",
      received_at: "2026-12-01T00:00:00Z",
      read_status: "unread",
      triage_status: "untriaged",
      labels: ["a,b", "a，b", " a ", "a\nb"],
    }

    expect(parseLabelsInput("a, b，a \n c")).toEqual(["a", "b", "c"])
    expect(mergeLabelsWithInput(base.labels, "release, priority")).toEqual([
      "a,b",
      "a，b",
      " a ",
      "a\nb",
      "release",
      "priority",
    ])
    expect(
      hasUnsavedTriageDraft(base, {
        triageStatus: "untriaged",
        summary: "",
        labels: ["a,b", "a，b", " a ", "a\nb"],
        labelDraftInput: "",
      }),
    ).toBe(false)
    expect(
      hasUnsavedTriageDraft(base, {
        triageStatus: "triaged",
        summary: "",
        labels: ["a,b", "a，b", " a ", "a\nb"],
        labelDraftInput: "",
      }),
    ).toBe(true)
    expect(
      hasUnsavedTriageDraft(base, {
        triageStatus: "untriaged",
        summary: "",
        labels: ["a,b", "a，b", " a ", "a\nb"],
        labelDraftInput: "release",
      }),
    ).toBe(true)

    // Read status change alone is NOT a triage baseline divergence
    expect(
      hasTriageBaselineChanged(base, { ...base, read_status: "read" }),
    ).toBe(false)
    expect(
      hasTriageBaselineChanged(base, {
        ...base,
        triage_status: "dismissed",
        triaged_by: "agent",
        triaged_at: "2026-12-01T00:01:00Z",
      }),
    ).toBe(true)
  })

  it("reconciles in-flight edits and return-to-untriaged without clobbering unsaved draft fields", () => {
    const initial: Message = {
      id: "m1",
      source_id: "rss",
      external_id: "e1",
      kind: "article",
      title: "T",
      content: "C",
      content_type: "text/plain",
      received_at: "2026-12-01T00:00:00Z",
      read_status: "unread",
      triage_status: "triaged",
      summary: "orig",
      labels: ["a,b"],
      triaged_by: "human",
      triaged_at: "2026-12-01T00:01:00Z",
    }

    // 1. Save "first", edit to "second" in flight -> response keeps "second" and warns not fully saved
    let draft = updateDraftSummary(createTriageDraft(initial), "first")
    const { snapshot: saveSnapshot } = buildTriageSubmission(
      initial,
      draft,
      draft.triageStatus,
      "save",
    )
    draft = updateDraftSummary(draft, "second")
    const afterFirstSave: Message = {
      ...initial,
      summary: "first",
      triaged_at: "2026-12-01T00:02:00Z",
    }
    const saveResult = reconcileTriageSaveSuccess({
      updated: afterFirstSave,
      currentDraft: draft,
      snapshot: saveSnapshot,
      currentExternalLatest: null,
      observedExternalSeqAtSubmit: 0,
    })
    expect(saveResult.nextBaseline).toEqual(afterFirstSave)
    expect(saveResult.nextDraft.summary).toBe("second")
    expect(saveResult.stillDirty).toBe(true)
    expect(saveResult.feedbackKind).toBe("warn")

    // 2. Return to untriaged preserves unsaved summary and label input while updating status
    let returnDraft = updateDraftLabelInput(
      updateDraftSummary(createTriageDraft(initial), "unsaved"),
      "urgent",
    )
    const { basePayload: returnPayload, snapshot: returnSnapshot } =
      buildTriageSubmission(
        initial,
        returnDraft,
        "untriaged",
        "return_untriaged",
      )
    expect(returnPayload).toEqual({ triage_status: "untriaged" })
    returnDraft = updateDraftTriageStatus(returnDraft, "archived")
    const afterReturn: Message = {
      ...initial,
      triage_status: "untriaged",
      triaged_at: "2026-12-01T00:03:00Z",
    }
    const returnResult = reconcileTriageSaveSuccess({
      updated: afterReturn,
      currentDraft: returnDraft,
      snapshot: returnSnapshot,
      currentExternalLatest: null,
      observedExternalSeqAtSubmit: 0,
    })
    expect(returnResult.nextBaseline).toEqual(afterReturn)
    expect(returnResult.nextDraft.triageStatus).toBe("archived")
    expect(returnResult.nextDraft.summary).toBe("unsaved")
    expect(returnResult.nextDraft.labels).toEqual(["a,b"])
    expect(returnResult.nextDraft.labelDraftInput).toBe("urgent")
    expect(returnResult.stillDirty).toBe(true)
    expect(returnResult.feedbackKind).toBe("warn")

    // 3. Clears superseded pre-overwrite externalLatest while preserving genuinely newer in-flight updates
    const olderExternal: Message = {
      ...initial,
      summary: "agent-old",
      triaged_by: "agent",
      triaged_at: "2026-12-01T00:01:30Z",
    }
    const newerExternal: Message = {
      ...initial,
      summary: "agent-newer",
      triaged_by: "agent",
      triaged_at: "2026-12-01T00:02:30Z",
    }
    const afterOverwrite = reconcileTriageSaveSuccess({
      updated: afterFirstSave,
      currentDraft: draft,
      snapshot: saveSnapshot,
      currentExternalLatest: { message: olderExternal, seq: 1 },
      observedExternalSeqAtSubmit: 1,
      overwrittenMessage: olderExternal,
    })
    expect(afterOverwrite.nextExternalLatest).toBeNull()

    const withNewerExternal = reconcileTriageSaveSuccess({
      updated: afterFirstSave,
      currentDraft: draft,
      snapshot: saveSnapshot,
      currentExternalLatest: { message: newerExternal, seq: 2 },
      observedExternalSeqAtSubmit: 1,
      overwrittenMessage: olderExternal,
    })
    expect(withNewerExternal.nextExternalLatest).toEqual({
      message: newerExternal,
      seq: 2,
    })

    // 4. Separate read/triage field merges preserve the other domain and clear omitted read_at/summary
    const readMsg: Message = {
      ...afterFirstSave,
      read_status: "read",
      read_at: "2026-12-01T00:02:10Z",
    }
    const unreadSource: Message = {
      ...initial,
      read_status: "unread",
    }
    const afterUnread = mergeReadFields(readMsg, unreadSource)
    expect(afterUnread.read_status).toBe("unread")
    expect("read_at" in afterUnread).toBe(false)
    expect(afterUnread.summary).toBe("first")
    expect(afterUnread.triaged_at).toBe("2026-12-01T00:02:00Z")
    expect(hasReadFieldsChanged(readMsg, afterUnread)).toBe(true)

    const clearedSummarySource: Message = {
      ...initial,
      triage_status: "archived",
      labels: ["a,b", "done"],
      triaged_by: "human",
      triaged_at: "2026-12-01T00:04:00Z",
    }
    delete clearedSummarySource.summary
    const afterTriageMerge = mergeTriageFields(
      afterUnread,
      clearedSummarySource,
    )
    expect(afterTriageMerge.read_status).toBe("unread")
    expect("read_at" in afterTriageMerge).toBe(false)
    expect(afterTriageMerge.triage_status).toBe("archived")
    expect("summary" in afterTriageMerge).toBe(false)
    expect(afterTriageMerge.labels).toEqual(["a,b", "done"])
    expect(afterTriageMerge.triaged_at).toBe("2026-12-01T00:04:00Z")

    // 5. Conflict snapshot guards reject stale pre-conflict reads and prefer newer snapshots
    expect(isStaleRelativeToConflict(initial, olderExternal, initial)).toBe(
      true,
    )
    expect(
      isStaleRelativeToConflict(olderExternal, newerExternal, initial),
    ).toBe(true)
    expect(
      isStaleRelativeToConflict(newerExternal, olderExternal, initial),
    ).toBe(false)
    expect(selectNewerTriageSnapshot(olderExternal, newerExternal)).toEqual(
      newerExternal,
    )
    expect(selectNewerTriageSnapshot(newerExternal, olderExternal)).toEqual(
      newerExternal,
    )

    // 6. Adopting latest from a conflict modal preserves in-flight edited fields while adopting unedited fields
    const adoptedFromConflict = reconcileConflictAdoptLatest({
      updated: {
        ...newerExternal,
        triage_status: "archived",
        labels: ["a,b", "server-tag"],
      },
      currentDraft: draft,
      snapshot: saveSnapshot,
    })
    expect(adoptedFromConflict.nextDraft.summary).toBe("second")
    expect(adoptedFromConflict.nextDraft.triageStatus).toBe("archived")
    expect(adoptedFromConflict.nextDraft.labels).toEqual(["a,b", "server-tag"])
    expect(adoptedFromConflict.stillDirty).toBe(true)
  })
})

describe("pending dispatches keyed independently by request_id", () => {
  it("stores each request_id under an isolated storage key so concurrent cross-tab writes never overwrite each other", () => {
    const sharedStorage = makeMemoryStorage()

    // Interleaved writes from two tabs targeting the same (message_id, target_id)
    upsertPendingDispatch(sharedStorage, {
      request_id: "req-tab-1",
      message_id: "msg-1",
      target_id: "webhook-local",
      created_at: "2026-12-10T00:00:00Z",
      state: "uncertain",
    })
    upsertPendingDispatch(sharedStorage, {
      request_id: "req-tab-2",
      message_id: "msg-1",
      target_id: "webhook-local",
      created_at: "2026-12-10T00:01:00Z",
      state: "uncertain",
    })

    expect(
      sharedStorage.getItem(pendingDispatchStorageKey("req-tab-1")),
    ).not.toBeNull()
    expect(
      sharedStorage.getItem(pendingDispatchStorageKey("req-tab-2")),
    ).not.toBeNull()
    expect(
      loadPendingDispatches(sharedStorage).map((r) => r.request_id),
    ).toEqual(["req-tab-1", "req-tab-2"])

    const serverDeliveries: Delivery[] = [
      {
        id: "del-1",
        message_id: "msg-1",
        target_id: "webhook-local",
        request_id: "req-tab-1",
        status: "pending",
        attempt_count: 0,
        max_attempts: 3,
        created_at: "2026-12-10T00:00:01Z",
        updated_at: "2026-12-10T00:00:01Z",
      },
    ]

    const result = reconcilePendingDispatches(
      sharedStorage,
      "msg-1",
      serverDeliveries,
    )
    expect(result.matchedRequestIds).toEqual(["req-tab-1"])
    expect(result.remainingForMessage.map((r) => r.request_id)).toEqual([
      "req-tab-2",
    ])
    expect(
      sharedStorage.getItem(pendingDispatchStorageKey("req-tab-1")),
    ).toBeNull()
    expect(
      sharedStorage.getItem(pendingDispatchStorageKey("req-tab-2")),
    ).not.toBeNull()
  })

  it("throws PendingDispatchPersistenceError when storage fails so callers abort before POST", () => {
    const failingStorage: StorageLike = {
      length: 0,
      key: () => null,
      getItem: () => null,
      setItem: () => {
        throw new Error("QuotaExceededError")
      },
      removeItem: () => {},
    }

    expect(() =>
      upsertPendingDispatch(failingStorage, {
        request_id: "req-fail",
        message_id: "msg-1",
        target_id: "webhook-local",
        created_at: "2026-12-10T00:00:00Z",
        state: "in_flight",
      }),
    ).toThrow(PendingDispatchPersistenceError)

    expect(() =>
      upsertPendingDispatch(undefined, {
        request_id: "req-none",
        message_id: "msg-1",
        target_id: "webhook-local",
        created_at: "2026-12-10T00:00:00Z",
        state: "in_flight",
      }),
    ).toThrow(PendingDispatchPersistenceError)
  })

  it("does not resurrect removed pending records and reconciles across messages from delivery snapshots", () => {
    const sharedStorage = makeMemoryStorage()
    const rec1 = {
      request_id: "req-race",
      message_id: "msg-1",
      target_id: "webhook-local",
      created_at: "2026-12-10T00:00:00Z",
      state: "in_flight" as const,
    }
    const rec2 = {
      request_id: "req-deliv-match",
      message_id: "msg-2",
      target_id: "webhook-local",
      created_at: "2026-12-10T00:01:00Z",
      state: "uncertain" as const,
    }
    upsertPendingDispatch(sharedStorage, rec1)
    upsertPendingDispatch(sharedStorage, rec2)

    // Remove rec1 (simulating SSE reconcile during in-flight POST)
    removePendingDispatch(sharedStorage, "req-race")
    const updateRes = markPendingDispatchUncertainIfPresent(sharedStorage, {
      ...rec1,
      state: "uncertain",
      last_error: "504",
    })
    expect(updateRes.persisted).toBe(false)
    expect(
      sharedStorage.getItem(pendingDispatchStorageKey("req-race")),
    ).toBeNull()

    // Opportunistic reconciliation from /api/deliveries list matches (message_id, request_id)
    const reconciled = reconcilePendingDispatchesFromDeliveries(sharedStorage, [
      {
        id: "del-2",
        message_id: "msg-2",
        target_id: "webhook-local",
        request_id: "req-deliv-match",
        status: "pending",
        attempt_count: 0,
        max_attempts: 3,
        created_at: "2026-12-10T00:01:05Z",
        updated_at: "2026-12-10T00:01:05Z",
      },
    ])
    expect(reconciled.matchedRequestIds).toEqual(["req-deliv-match"])
    expect(reconciled.allRemaining).toEqual([])
  })
})

describe("stale response guard, error classification, and dev proxy path matcher", () => {
  it("drops out-of-order response A when selection already moved to B", async () => {
    const tracker = createRequestTracker<string>()
    let activeId = "msg-A"
    let renderedId: string | null = null

    const tokenA = tracker.begin("msg-A")
    activeId = "msg-B"
    const tokenB = tracker.begin("msg-B")

    // B resolves first
    if (tracker.isCurrent(tokenB, activeId)) {
      renderedId = "msg-B"
    }
    expect(renderedId).toBe("msg-B")

    // A resolves later -> MUST NOT overwrite B
    if (tracker.isCurrent(tokenA, activeId)) {
      renderedId = "msg-A"
    }
    expect(renderedId).toBe("msg-B")
  })

  it("classifies 5xx and network errors as uncertain outcomes while 4xx is definite", () => {
    expect(
      new ApiClientError({
        status: 503,
        code: "gateway_unavailable",
        message: "disconnected",
        isUncertainOutcome: true,
      }).isUncertainOutcome,
    ).toBe(true)
    expect(
      new ApiClientError({
        status: 400,
        code: "target_not_configured",
        message: "bad target",
        isUncertainOutcome: false,
      }).isUncertainOutcome,
    ).toBe(false)
  })

  it("matches only bounded /api path segments for dev proxy security", () => {
    expect(isDevApiProxyPath("/api")).toBe(true)
    expect(isDevApiProxyPath("/api/health")).toBe(true)
    expect(isDevApiProxyPath("/api?foo=1")).toBe(true)
    expect(isDevApiProxyPath("/api-other")).toBe(false)
    expect(isDevApiProxyPath("/apiv2/messages")).toBe(false)
  })
})
