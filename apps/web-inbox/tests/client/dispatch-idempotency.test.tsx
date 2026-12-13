// @vitest-environment happy-dom

import { render } from "preact"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { App } from "../../src/client/app.js"
import {
  loadPendingDispatches,
  pendingDispatchStorageKey,
  upsertPendingDispatch,
} from "../../src/client/pending-dispatches.js"
import type {
  Delivery,
  DeliveryCreateRequest,
  Message,
  SseEvent,
} from "../../src/shared/types.js"

class MockEventSource {
  static instances: MockEventSource[] = []
  readonly url: string
  onopen: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent<string>) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  closed = false

  constructor(url: string) {
    this.url = url
    MockEventSource.instances.push(this)
  }

  emitOpen(): void {
    this.onopen?.(new Event("open"))
  }

  emitEvent(payload: SseEvent): void {
    this.onmessage?.(
      new MessageEvent("message", { data: JSON.stringify(payload) }),
    )
  }

  close(): void {
    this.closed = true
  }
}

interface Deferred<T> {
  promise: Promise<T>
  resolve: (value: T) => void
  reject: (reason?: unknown) => void
}

function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json; charset=utf-8" },
  })
}

async function waitForCondition(
  predicate: () => boolean,
  timeoutMs = 2000,
): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (Date.now() < deadline) {
    if (predicate()) {
      return
    }
    await new Promise((resolve) => setTimeout(resolve, 10))
  }
  throw new Error("Timed out waiting for condition")
}

function findButtonByText(
  root: ParentNode,
  matcher: string | RegExp,
): HTMLButtonElement | null {
  const buttons = [...root.querySelectorAll("button")]
  for (const button of buttons) {
    const text = button.textContent?.trim() ?? ""
    if (typeof matcher === "string" ? text === matcher : matcher.test(text)) {
      return button
    }
  }
  return null
}

function makeMessage(id: string, title = "测试消息"): Message {
  return {
    id,
    source_id: "rss-demo",
    external_id: `ext-${id}`,
    kind: "article",
    title,
    content: "正文内容",
    content_type: "text/plain",
    received_at: "2026-12-10T00:00:00Z",
    read_status: "unread",
    triage_status: "untriaged",
    labels: [],
  }
}

function makeDelivery(
  overrides: Partial<Delivery> & {
    id: string
    message_id: string
    target_id: string
    request_id: string
  },
): Delivery {
  const status = overrides.status ?? "pending"
  const base = {
    id: overrides.id,
    message_id: overrides.message_id,
    target_id: overrides.target_id,
    request_id: overrides.request_id,
    attempt_count: overrides.attempt_count ?? 0,
    max_attempts: overrides.max_attempts ?? 3,
    created_at: overrides.created_at ?? "2026-12-10T00:01:00Z",
    updated_at: overrides.updated_at ?? "2026-12-10T00:01:00Z",
  }
  if (status === "unknown") {
    return {
      ...base,
      status: "unknown",
      claim_id: "claim-1",
      finalized_by: "sender",
      error: { code: "downstream_timeout", message: "timeout" },
    }
  }
  if (status === "failed") {
    return {
      ...base,
      status: "failed",
      claim_id: "claim-1",
      finalized_by: "sender",
      error: { code: "http_500", message: "upstream failed" },
    }
  }
  return {
    ...base,
    status: "pending",
  }
}

type PostDeliveryHandler = (
  payload: DeliveryCreateRequest,
  helpers: {
    persistDelivery: (payload: DeliveryCreateRequest) => {
      delivery: Delivery
      deduplicated: boolean
    }
  },
) => Promise<Response> | Response

interface MockBackend {
  messages: Message[]
  deliveries: Delivery[]
  targets: string[]
  postedPayloads: DeliveryCreateRequest[]
  setPostDeliveryHandler: (handler: PostDeliveryHandler) => void
  persistDelivery: (payload: DeliveryCreateRequest) => {
    delivery: Delivery
    deduplicated: boolean
  }
}

function createMockBackend(initial?: {
  messages?: Message[]
  deliveries?: Delivery[]
  targets?: string[]
}): MockBackend {
  const messages = initial?.messages ?? [makeMessage("msg-1", "重要通知")]
  const deliveries = initial?.deliveries ?? []
  const targets = initial?.targets ?? ["webhook-local"]
  const postedPayloads: DeliveryCreateRequest[] = []
  let deliverySeq = deliveries.length

  const persistDelivery = (payload: DeliveryCreateRequest) => {
    const existing = deliveries.find(
      (d) =>
        d.message_id === payload.message_id &&
        d.request_id === payload.request_id,
    )
    if (existing !== undefined) {
      return { delivery: existing, deduplicated: true }
    }
    deliverySeq += 1
    const created = makeDelivery({
      id: `del-created-${deliverySeq}`,
      message_id: payload.message_id,
      target_id: payload.target_id,
      request_id: payload.request_id,
      status: "pending",
    })
    deliveries.push(created)
    return { delivery: created, deduplicated: false }
  }

  let postDeliveryHandler: PostDeliveryHandler = (payload, helpers) =>
    jsonResponse(helpers.persistDelivery(payload), 200)

  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string | URL | Request, init?: RequestInit) => {
      const rawUrl =
        typeof input === "string"
          ? input
          : input instanceof URL
            ? input.toString()
            : input.url
      const url = new URL(rawUrl, "http://127.0.0.1:3722")
      const method = (init?.method ?? "GET").toUpperCase()

      if (url.pathname === "/api/health") {
        return jsonResponse({
          ok: true,
          gateway_connected: true,
          latest_seq: 1,
          postperch_url: "http://127.0.0.1:3721/mcp",
        })
      }

      if (url.pathname === "/api/targets") {
        return jsonResponse({ targets })
      }

      if (url.pathname === "/api/messages" && method === "GET") {
        return jsonResponse({ messages, next_cursor: null })
      }

      const msgMatch = /^\/api\/messages\/([^/]+)$/.exec(url.pathname)
      if (msgMatch?.[1] !== undefined && method === "GET") {
        const messageId = decodeURIComponent(msgMatch[1])
        const message = messages.find((m) => m.id === messageId)
        if (message === undefined) {
          return jsonResponse(
            { error: { code: "not_found", message: "Message not found" } },
            404,
          )
        }
        return jsonResponse({
          message,
          deliveries: deliveries.filter((d) => d.message_id === messageId),
        })
      }

      if (url.pathname === "/api/deliveries" && method === "GET") {
        const status = url.searchParams.get("status")
        const targetId = url.searchParams.get("target_id")
        const filtered = deliveries.filter((d) => {
          if (status !== null && d.status !== status) return false
          if (targetId !== null && d.target_id !== targetId) return false
          return true
        })
        return jsonResponse({ deliveries: filtered, next_cursor: null })
      }

      const delMatch = /^\/api\/deliveries\/([^/]+)$/.exec(url.pathname)
      if (delMatch?.[1] !== undefined && method === "GET") {
        const deliveryId = decodeURIComponent(delMatch[1])
        const delivery = deliveries.find((d) => d.id === deliveryId)
        if (delivery === undefined) {
          return jsonResponse(
            { error: { code: "not_found", message: "Delivery not found" } },
            404,
          )
        }
        return jsonResponse({ delivery })
      }

      if (url.pathname === "/api/deliveries" && method === "POST") {
        const payload = JSON.parse(
          typeof init?.body === "string" ? init.body : "{}",
        ) as DeliveryCreateRequest
        postedPayloads.push(payload)
        return await postDeliveryHandler(payload, { persistDelivery })
      }

      return jsonResponse(
        { error: { code: "not_found", message: `Unhandled ${url.pathname}` } },
        404,
      )
    }),
  )

  return {
    messages,
    deliveries,
    targets,
    postedPayloads,
    setPostDeliveryHandler(handler) {
      postDeliveryHandler = handler
    },
    persistDelivery,
  }
}

describe("Web Inbox dispatch idempotency and pending recovery (component regression)", () => {
  let container: HTMLDivElement

  beforeEach(() => {
    MockEventSource.instances = []
    window.localStorage.clear()
    vi.stubGlobal("EventSource", MockEventSource)
    container = document.createElement("div")
    document.body.appendChild(container)
  })

  afterEach(() => {
    render(null, container)
    container.remove()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
    window.localStorage.clear()
  })

  it("blocks same-intent double-click and produces A/A/B across lost response -> same-ID retry -> explicit new dispatch", async () => {
    const backend = createMockBackend()
    const firstDeferred = createDeferred<Response>()
    let postAttempt = 0
    backend.setPostDeliveryHandler(async (payload, helpers) => {
      postAttempt += 1
      if (postAttempt === 1) {
        // Server created the delivery, then the response timed out on the wire.
        helpers.persistDelivery(payload)
        return await firstDeferred.promise
      }
      return jsonResponse(helpers.persistDelivery(payload), 200)
    })

    render(<App />, container)

    await waitForCondition(
      () => findButtonByText(container, /重要通知/) !== null,
    )
    findButtonByText(container, /重要通知/)?.click()

    await waitForCondition(
      () => findButtonByText(container, "分发到已选（1）") !== null,
    )
    const dispatchBtn = findButtonByText(container, "分发到已选（1）")
    expect(dispatchBtn).not.toBeNull()

    // Synchronous double-click before Preact flushes disabled state must fire only ONE POST.
    dispatchBtn?.click()
    dispatchBtn?.click()
    await waitForCondition(() => backend.postedPayloads.length === 1)
    expect(backend.postedPayloads).toHaveLength(1)
    const firstRequestId = backend.postedPayloads[0]?.request_id ?? ""
    expect(firstRequestId.length).toBeGreaterThan(0)

    // While the initial POST is still in-flight, the pending row must lock retry (no concurrent duplicate POST).
    await waitForCondition(
      () => container.textContent?.includes(firstRequestId) === true,
    )
    const inFlightRetryBtn = container.querySelector(
      '[aria-label="待核对的外发请求"] button.btn-warn',
    ) as HTMLButtonElement | null
    expect(inFlightRetryBtn?.disabled).toBe(true)
    inFlightRetryBtn?.click()
    expect(backend.postedPayloads).toHaveLength(1)

    // First request loses response (504 timeout).
    firstDeferred.resolve(
      jsonResponse(
        { error: { code: "gateway_timeout", message: "timeout" } },
        504,
      ),
    )

    await waitForCondition(
      () => findButtonByText(container, "复用原 ID 重试") !== null,
    )
    expect(
      window.localStorage.getItem(pendingDispatchStorageKey(firstRequestId)),
    ).not.toBeNull()

    // Retry with original ID (also double-clicked synchronously -> only 1 retry POST).
    const retryBtn = findButtonByText(container, "复用原 ID 重试")
    retryBtn?.click()
    retryBtn?.click()

    await waitForCondition(
      () =>
        backend.postedPayloads.length === 2 &&
        loadPendingDispatches(window.localStorage).length === 0 &&
        container.textContent?.includes("已复用原交付") === true,
    )
    const secondRequestId = backend.postedPayloads[1]?.request_id ?? ""
    expect(secondRequestId).toBe(firstRequestId)
    expect(findButtonByText(container, "复用原 ID 重试")).toBeNull()

    // Explicit new dispatch MUST use a brand new UUID B (A/A/B, no stale draft UUID).
    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(() => backend.postedPayloads.length === 3)
    const thirdRequestId = backend.postedPayloads[2]?.request_id ?? ""
    expect(thirdRequestId).not.toBe(firstRequestId)
    expect(backend.deliveries).toHaveLength(2)
  })

  it("evicts draft UUID after SSE reconcile, focus reconcile, manual reconcile, and manual discard", async () => {
    const backend = createMockBackend()
    backend.setPostDeliveryHandler((payload, helpers) => {
      // Simulate server creating delivery for SSE/focus/manual-reconcile scenarios, then losing response.
      if (backend.postedPayloads.length <= 3) {
        helpers.persistDelivery(payload)
      }
      return jsonResponse(
        { error: { code: "gateway_timeout", message: "lost response" } },
        504,
      )
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /重要通知/) !== null,
    )
    findButtonByText(container, /重要通知/)?.click()
    await waitForCondition(
      () => findButtonByText(container, "分发到已选（1）") !== null,
    )

    // 1. SSE invalidate auto-reconciles request A -> next click must generate B !== A.
    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(
      () => findButtonByText(container, "复用原 ID 重试") !== null,
    )
    const reqA = backend.postedPayloads[0]?.request_id ?? ""
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["deliveries", "inbox"],
      seq: 2,
    })
    await waitForCondition(
      () =>
        loadPendingDispatches(window.localStorage).length === 0 &&
        findButtonByText(container, "复用原 ID 重试") === null,
    )
    // Stale uncertain feedback must be evicted once SSE auto-reconciles the pending record.
    expect(container.textContent).not.toContain("提交结果待核对，已保留请求 ID")

    // Subsequent status transition to "failed" must update the live delivery row without leaving stale "待领" in the recovery notice.
    const firstDelivery = backend.deliveries[0]
    expect(firstDelivery).toBeDefined()
    if (firstDelivery !== undefined) {
      backend.deliveries[0] = makeDelivery({
        id: firstDelivery.id,
        message_id: firstDelivery.message_id,
        target_id: firstDelivery.target_id,
        request_id: firstDelivery.request_id,
        status: "failed",
      })
    }
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["deliveries", "inbox"],
      seq: 3,
    })
    await waitForCondition(
      () => findButtonByText(container, "新建发送") !== null,
    )
    const recoveredNoticeText =
      container.querySelector(".recovered-ledger")?.textContent ?? ""
    expect(recoveredNoticeText).toContain("已核对建单")
    expect(recoveredNoticeText).toContain(firstDelivery?.id ?? "")
    expect(recoveredNoticeText).toContain("webhook-local")
    expect(recoveredNoticeText).not.toContain("待领")
    expect(container.textContent).toContain("失败")

    // 2. Window focus auto-reconciles request B -> next click must generate C !== B.
    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(
      () =>
        backend.postedPayloads.length === 2 &&
        findButtonByText(container, "复用原 ID 重试") !== null,
    )
    const reqB = backend.postedPayloads[1]?.request_id ?? ""
    expect(reqB).not.toBe(reqA)

    window.dispatchEvent(new Event("focus"))
    await waitForCondition(
      () =>
        loadPendingDispatches(window.localStorage).length === 0 &&
        findButtonByText(container, "复用原 ID 重试") === null,
    )
    expect(container.textContent).not.toContain("提交结果待核对，已保留请求 ID")

    // 3. Manual "核对状态" reconciles request C -> next click must generate D !== C.
    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(
      () =>
        backend.postedPayloads.length === 3 &&
        findButtonByText(container, "核对状态")?.disabled === false,
    )
    const reqC = backend.postedPayloads[2]?.request_id ?? ""
    expect(reqC).not.toBe(reqB)

    findButtonByText(container, "核对状态")?.click()
    await waitForCondition(
      () =>
        loadPendingDispatches(window.localStorage).length === 0 &&
        findButtonByText(container, "核对状态") === null,
    )

    // 4. Re-clicking "分发到已选（1）" while request D is still uncertain reuses D; manual discard ("清除记录") evicts D -> next click generates E !== D.
    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(
      () =>
        backend.postedPayloads.length === 4 &&
        findButtonByText(container, "清除记录")?.disabled === false,
    )
    const reqD = backend.postedPayloads[3]?.request_id ?? ""
    expect(reqD).not.toBe(reqC)

    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(
      () =>
        backend.postedPayloads.length === 5 &&
        loadPendingDispatches(window.localStorage)[0]?.state === "uncertain" &&
        findButtonByText(container, "清除记录")?.disabled === false,
    )
    expect(backend.postedPayloads[4]?.request_id).toBe(reqD)

    findButtonByText(container, "清除记录")?.click()
    await waitForCondition(
      () =>
        loadPendingDispatches(window.localStorage).length === 0 &&
        findButtonByText(container, "清除记录") === null,
    )
    expect(container.textContent).not.toContain("提交结果待核对，已保留请求 ID")

    // Next dispatch succeeds and MUST use a brand new UUID E.
    backend.setPostDeliveryHandler((payload, helpers) =>
      jsonResponse(helpers.persistDelivery(payload), 200),
    )
    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(() => backend.postedPayloads.length === 6)
    const reqE = backend.postedPayloads[5]?.request_id ?? ""
    expect(reqE).not.toBe(reqD)
    expect(new Set([reqA, reqB, reqC, reqD, reqE]).size).toBe(5)
  })

  it("does not resurrect a pending record if SSE reconciles it before an in-flight POST times out", async () => {
    const backend = createMockBackend()
    const hungPost = createDeferred<Response>()
    let attempt = 0
    backend.setPostDeliveryHandler(async (payload, helpers) => {
      attempt += 1
      if (attempt === 1) {
        helpers.persistDelivery(payload)
        return await hungPost.promise
      }
      return jsonResponse(helpers.persistDelivery(payload), 200)
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /重要通知/) !== null,
    )
    findButtonByText(container, /重要通知/)?.click()
    await waitForCondition(
      () => findButtonByText(container, "分发到已选（1）") !== null,
    )

    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(() => backend.postedPayloads.length === 1)
    const reqA = backend.postedPayloads[0]?.request_id ?? ""

    // SSE reconciles reqA while the POST response is still hung.
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["deliveries", "inbox"],
      seq: 2,
    })
    await waitForCondition(
      () => loadPendingDispatches(window.localStorage).length === 0,
    )

    // Now the hung POST finally fails with 504 -> must NOT resurrect reqA.
    hungPost.resolve(
      jsonResponse({ error: { code: "gateway_timeout", message: "504" } }, 504),
    )
    await waitForCondition(
      () => findButtonByText(container, "分发到已选（1）")?.disabled === false,
    )
    expect(loadPendingDispatches(window.localStorage)).toEqual([])
    expect(findButtonByText(container, "复用原 ID 重试")).toBeNull()

    // Explicit new dispatch must use fresh UUID B !== A.
    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(() => backend.postedPayloads.length === 2)
    expect(backend.postedPayloads[1]?.request_id).not.toBe(reqA)
  })

  it("persists multiple independent intents for the same (message_id, target_id) and recovers them across reload", async () => {
    const backend = createMockBackend()
    // Seed two independent uncertain intents for the exact same (msg-1, webhook-local).
    upsertPendingDispatch(window.localStorage, {
      request_id: "req-intent-1",
      message_id: "msg-1",
      target_id: "webhook-local",
      created_at: "2026-12-10T00:01:00Z",
      state: "uncertain",
    })
    upsertPendingDispatch(window.localStorage, {
      request_id: "req-intent-2",
      message_id: "msg-1",
      target_id: "webhook-local",
      created_at: "2026-12-10T00:02:00Z",
      state: "uncertain",
    })

    // Simulate page load (selectedMessageId starts as null): BOTH must be immediately discoverable on Inbox!
    render(<App />, container)
    await waitForCondition(
      () =>
        container.textContent?.includes("req-intent-1") === true &&
        container.textContent?.includes("req-intent-2") === true,
    )
    expect(
      container.querySelector('[aria-label="2 条待核对外发"]')?.textContent,
    ).toBe("2")

    // Server creates ONLY req-intent-1; clicking "核对状态" removes only req-intent-1 while keeping req-intent-2!
    backend.persistDelivery({
      message_id: "msg-1",
      target_id: "webhook-local",
      request_id: "req-intent-1",
    })
    const reconcileBtn = findButtonByText(container, "核对状态")
    reconcileBtn?.click()

    await waitForCondition(
      () =>
        loadPendingDispatches(window.localStorage).map((r) => r.request_id)
          .length === 1,
    )
    expect(
      loadPendingDispatches(window.localStorage).map((r) => r.request_id),
    ).toEqual(["req-intent-2"])
    expect(container.textContent).not.toContain("req-intent-1")
    expect(container.textContent).toContain("req-intent-2")

    // Simulate a second reload: req-intent-2 survives and can be retried with its original ID.
    render(null, container)
    render(<App />, container)
    await waitForCondition(
      () =>
        container.textContent?.includes("req-intent-2") === true &&
        findButtonByText(container, "复用原 ID 重试") !== null,
    )
    findButtonByText(container, "复用原 ID 重试")?.click()
    await waitForCondition(
      () =>
        backend.postedPayloads.length === 1 &&
        loadPendingDispatches(window.localStorage).length === 0,
    )
    expect(backend.postedPayloads[0]?.request_id).toBe("req-intent-2")
  })

  it("surfaces pending dispatches on Deliveries page for discovery, reconcile, same-ID retry, and preserves unknown confirmation", async () => {
    const unknownDelivery = makeDelivery({
      id: "del-unknown-1",
      message_id: "msg-1",
      target_id: "webhook-local",
      request_id: "req-orig-unknown",
      status: "unknown",
    })
    const failedDelivery = makeDelivery({
      id: "del-failed-1",
      message_id: "msg-1",
      target_id: "webhook-local",
      request_id: "req-orig-failed",
      status: "failed",
    })
    const backend = createMockBackend({
      deliveries: [unknownDelivery, failedDelivery],
    })

    // First unknown send loses response without creating on server.
    const firstUnknownDeferred = createDeferred<Response>()
    let postCount = 0
    backend.setPostDeliveryHandler(async (payload, helpers) => {
      postCount += 1
      if (postCount === 1) {
        return await firstUnknownDeferred.promise
      }
      return jsonResponse(helpers.persistDelivery(payload), 200)
    })

    render(<App />, container)

    // Switch to Deliveries page (default filter: unknown).
    await waitForCondition(
      () => findButtonByText(container, /交付记录/) !== null,
    )
    findButtonByText(container, /交付记录/)?.click()

    await waitForCondition(() => container.querySelector("tbody tr") !== null)
    ;(
      container.querySelector("tbody tr") as HTMLTableRowElement | null
    )?.click()

    await waitForCondition(
      () => findButtonByText(container, "新建发送") !== null,
    )
    findButtonByText(container, "新建发送")?.click()

    // Unknown secondary confirmation modal MUST require explicit checkbox before enabling confirm.
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') !== null,
    )
    const confirmBtn = findButtonByText(container, "确认新建发送")
    expect(confirmBtn?.disabled).toBe(true)

    const checkbox = container.querySelector(
      '[role="dialog"] input[type="checkbox"]',
    ) as HTMLInputElement | null
    expect(checkbox).not.toBeNull()
    checkbox?.click()
    await waitForCondition(
      () => findButtonByText(container, "确认新建发送")?.disabled === false,
    )

    // Synchronous double-click on confirm sends ONLY ONE POST.
    const enabledConfirmBtn = findButtonByText(container, "确认新建发送")
    enabledConfirmBtn?.click()
    enabledConfirmBtn?.click()
    await waitForCondition(() => backend.postedPayloads.length === 1)
    const reqU1 = backend.postedPayloads[0]?.request_id ?? ""

    // Lose response -> close modal -> pending record MUST be visible on Deliveries page + inspector warning.
    firstUnknownDeferred.resolve(
      jsonResponse(
        { error: { code: "gateway_timeout", message: "timeout" } },
        504,
      ),
    )
    await waitForCondition(
      () => findButtonByText(container, "取消")?.disabled === false,
    )
    findButtonByText(container, "取消")?.click()

    await waitForCondition(
      () =>
        container.textContent?.includes("待核对的外发请求（1）") === true &&
        container.textContent?.includes(reqU1) === true &&
        container.textContent?.includes("避免重复建单") === true,
    )

    // Simulate reload and return to Deliveries page: pending record survives and is discoverable.
    render(null, container)
    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /交付记录/) !== null,
    )
    findButtonByText(container, /交付记录/)?.click()
    await waitForCondition(
      () =>
        container.textContent?.includes("待核对的外发请求（1）") === true &&
        container.textContent?.includes(reqU1) === true,
    )

    // Manual reconcile when not found on server keeps record and informs user clearly.
    findButtonByText(container, "核对状态")?.click()
    await waitForCondition(
      () => container.textContent?.includes("暂未查到对应交付记录") === true,
    )
    expect(loadPendingDispatches(window.localStorage)).toHaveLength(1)

    // Same-ID retry succeeds with exact reqU1 and removes the pending record.
    findButtonByText(container, "复用原 ID 重试")?.click()
    await waitForCondition(
      () =>
        backend.postedPayloads.length === 2 &&
        loadPendingDispatches(window.localStorage).length === 0,
    )
    expect(backend.postedPayloads[1]?.request_id).toBe(reqU1)

    // Selecting unknown delivery again still enforces secondary confirmation with a fresh request_id U2.
    ;(
      container.querySelector("tbody tr") as HTMLTableRowElement | null
    )?.click()
    await waitForCondition(
      () => findButtonByText(container, "新建发送") !== null,
    )
    findButtonByText(container, "新建发送")?.click()
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') !== null,
    )
    expect(findButtonByText(container, "确认新建发送")?.disabled).toBe(true)
    expect(
      container.querySelector('[role="dialog"]')?.textContent,
    ).not.toContain(reqU1)
    findButtonByText(container, "取消")?.click()

    // Failed delivery resend on Deliveries page: double-click safe + A/A/B after lost response -> retry -> new send.
    findButtonByText(container, "失败")?.click()
    await waitForCondition(
      () =>
        container.querySelector("tbody tr")?.textContent?.includes("失败") ===
        true,
    )
    ;(
      container.querySelector("tbody tr") as HTMLTableRowElement | null
    )?.click()
    await waitForCondition(
      () =>
        container.textContent?.includes("del-failed-1") === true &&
        findButtonByText(container, "新建发送") !== null,
    )

    const failedDeferred = createDeferred<Response>()
    let failedPostStep = 0
    backend.setPostDeliveryHandler(async (payload, helpers) => {
      failedPostStep += 1
      if (failedPostStep === 1) {
        return await failedDeferred.promise
      }
      return jsonResponse(helpers.persistDelivery(payload), 200)
    })

    const failedResendBtn = findButtonByText(container, "新建发送")
    failedResendBtn?.click()
    failedResendBtn?.click()
    await waitForCondition(() => backend.postedPayloads.length === 3)
    const reqF1 = backend.postedPayloads[2]?.request_id ?? ""

    failedDeferred.resolve(
      jsonResponse({ error: { code: "gateway_timeout", message: "504" } }, 504),
    )
    await waitForCondition(
      () => findButtonByText(container, "复用原 ID 重试") !== null,
    )

    // Retry via pending list -> reuses reqF1 and clears stale inspector uncertain notice.
    findButtonByText(container, "复用原 ID 重试")?.click()
    await waitForCondition(
      () =>
        backend.postedPayloads.length === 4 &&
        loadPendingDispatches(window.localStorage).length === 0 &&
        container.textContent?.includes("已创建交付") === true,
    )
    expect(backend.postedPayloads[3]?.request_id).toBe(reqF1)
    expect(container.textContent).not.toContain("提交结果待核对，已保留请求 ID")

    // Explicit new resend on failed delivery -> generates brand new reqF2 !== reqF1.
    findButtonByText(container, "新建发送")?.click()
    await waitForCondition(() => backend.postedPayloads.length === 5)
    expect(backend.postedPayloads[4]?.request_id).not.toBe(reqF1)
  })

  it("shows concrete recovered deliveries with inspect entry on reload without interrupting selection, and keeps pre-reload in_flight records retryable", async () => {
    const backend = createMockBackend()
    const createdBeforeReload = backend.persistDelivery({
      message_id: "msg-1",
      target_id: "webhook-local",
      request_id: "req-already-created",
    })
    // One record was already created on server before reload; another was left in_flight when the tab reloaded.
    upsertPendingDispatch(window.localStorage, {
      request_id: "req-already-created",
      message_id: "msg-1",
      target_id: "webhook-local",
      created_at: "2026-12-10T00:01:00Z",
      state: "uncertain",
    })
    upsertPendingDispatch(window.localStorage, {
      request_id: "req-stale-in-flight",
      message_id: "msg-1",
      target_id: "webhook-local",
      created_at: "2026-12-10T00:02:00Z",
      state: "in_flight",
    })

    render(<App />, container)

    // Auto-reconcile clears only req-already-created, surfaces its concrete delivery ID, and preserves unselected Inbox state.
    await waitForCondition(
      () =>
        loadPendingDispatches(window.localStorage).length === 1 &&
        container.textContent?.includes(createdBeforeReload.delivery.id) ===
          true,
    )
    expect(container.textContent).not.toContain("req-already-created")
    expect(container.textContent).toContain("已核对建单")
    expect(container.textContent).toContain("从左侧选择一条消息")
    expect(container.textContent).toContain("req-stale-in-flight")

    // Pre-reload in_flight record is not locked in the new page and can be retried with its original ID.
    const retryBtn = findButtonByText(container, "复用原 ID 重试")
    expect(retryBtn?.disabled).toBe(false)

    // Clicking "查看交付" opens the recovered delivery directly in the Deliveries inspector.
    findButtonByText(container, "查看交付")?.click()
    await waitForCondition(
      () =>
        container.textContent?.includes("交付详情") === true &&
        container.textContent?.includes(createdBeforeReload.delivery.id) ===
          true,
    )

    // Retrying the pre-reload in_flight record from Deliveries page works cleanly with the exact original request_id.
    findButtonByText(container, "复用原 ID 重试")?.click()
    await waitForCondition(
      () =>
        backend.postedPayloads.length === 1 &&
        loadPendingDispatches(window.localStorage).length === 0,
    )
    expect(backend.postedPayloads[0]?.request_id).toBe("req-stale-in-flight")
  })
})
