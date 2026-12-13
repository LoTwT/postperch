// @vitest-environment happy-dom

import { render } from "preact"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { App } from "../../src/client/app.js"
import type {
  Delivery,
  Message,
  MessageReadRequest,
  MessageTriageRequest,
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

function findTriageStatusRadio(
  root: ParentNode,
  label: string,
): HTMLButtonElement | null {
  const buttons = [
    ...root.querySelectorAll(
      '[role="radiogroup"][aria-label="分拣状态"] button[role="radio"]',
    ),
  ]
  for (const button of buttons) {
    if (button.textContent?.trim() === label) {
      return button as HTMLButtonElement
    }
  }
  return null
}

function setControlValue(
  el: HTMLInputElement | HTMLTextAreaElement,
  value: string,
): void {
  el.value = value
  el.dispatchEvent(new Event("input", { bubbles: true }))
}

function makeMessage(id: string, overrides: Partial<Message> = {}): Message {
  return {
    id,
    source_id: "rss-demo",
    external_id: `ext-${id}`,
    kind: "article",
    title: overrides.title ?? `消息 ${id}`,
    content: "正文内容",
    content_type: "text/plain",
    received_at: "2026-12-10T00:00:00Z",
    read_status: "unread",
    triage_status: "untriaged",
    labels: [],
    ...overrides,
  }
}

interface RecordedTriageCall {
  messageId: string
  payload: MessageTriageRequest
}

type PostTriageHandler = (
  messageId: string,
  payload: MessageTriageRequest,
  helpers: {
    applyTriage: (messageId: string, payload: MessageTriageRequest) => Response
  },
) => Promise<Response> | Response

type GetMessageHandler = (
  messageId: string,
  helpers: {
    getDefaultResponse: (messageId: string) => Response
  },
) => Promise<Response> | Response

type PostReadHandler = (
  messageId: string,
  payload: MessageReadRequest,
  helpers: {
    applyRead: (messageId: string, payload: MessageReadRequest) => Response
  },
) => Promise<Response> | Response

interface TriageMockBackend {
  messages: Map<string, Message>
  deliveries: Delivery[]
  triageCalls: RecordedTriageCall[]
  setTriageHandler: (handler: PostTriageHandler) => void
  setReadHandler: (handler: PostReadHandler) => void
  setGetMessageHandler: (handler: GetMessageHandler) => void
  setPostDeliveryHandler: (
    handler: (payload: Record<string, unknown>) => Promise<Response> | Response,
  ) => void
  applyTriage: (messageId: string, payload: MessageTriageRequest) => Response
  applyRead: (messageId: string, payload: MessageReadRequest) => Response
}

function createTriageMockBackend(
  initialMessages: Message[],
): TriageMockBackend {
  const messages = new Map(initialMessages.map((msg) => [msg.id, msg]))
  const deliveries: Delivery[] = []
  const triageCalls: RecordedTriageCall[] = []
  let triageSeq = 0
  let readSeq = 0

  const applyTriage = (
    messageId: string,
    payload: MessageTriageRequest,
  ): Response => {
    const current = messages.get(messageId)
    if (current === undefined) {
      return jsonResponse(
        { error: { code: "not_found", message: "Message not found" } },
        404,
      )
    }
    if (payload.force !== true) {
      const expectedAt = payload.expected?.triaged_at ?? null
      const expectedBy = payload.expected?.triaged_by ?? null
      const actualAt = current.triaged_at ?? null
      const actualBy = current.triaged_by ?? null
      if (expectedAt !== actualAt || expectedBy !== actualBy) {
        return jsonResponse(
          {
            error: {
              code: "triage_stale",
              message: "Message triage state changed before saving",
              current_message: current,
            },
          },
          409,
        )
      }
    }
    triageSeq += 1
    const nextSummary =
      payload.summary === undefined
        ? current.summary
        : payload.summary === null
          ? undefined
          : payload.summary
    const nextMessage: Message = {
      ...current,
      triage_status: payload.triage_status,
      labels:
        payload.labels !== undefined
          ? [...payload.labels]
          : [...current.labels],
      triaged_by: "human",
      triaged_at: `2026-12-10T00:00:${String(triageSeq).padStart(2, "0")}Z`,
    }
    if (nextSummary === undefined) {
      delete nextMessage.summary
    } else {
      nextMessage.summary = nextSummary
    }
    messages.set(messageId, nextMessage)
    return jsonResponse({ message: nextMessage }, 200)
  }

  const applyRead = (
    messageId: string,
    payload: MessageReadRequest,
  ): Response => {
    const current = messages.get(messageId)
    if (current === undefined) {
      return jsonResponse(
        { error: { code: "not_found", message: "Message not found" } },
        404,
      )
    }
    readSeq += 1
    const nextMessage: Message = {
      ...current,
      read_status: payload.read ? "read" : "unread",
    }
    if (payload.read) {
      nextMessage.read_at = `2026-12-10T00:01:${String(readSeq).padStart(2, "0")}Z`
    } else {
      delete nextMessage.read_at
    }
    messages.set(messageId, nextMessage)
    return jsonResponse({ message: nextMessage }, 200)
  }

  let triageHandler: PostTriageHandler = (messageId, payload, helpers) =>
    helpers.applyTriage(messageId, payload)

  let readHandler: PostReadHandler = (messageId, payload, helpers) =>
    helpers.applyRead(messageId, payload)

  const getDefaultResponse = (messageId: string): Response => {
    const message = messages.get(messageId)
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

  let getMessageHandler: GetMessageHandler = (messageId, helpers) =>
    helpers.getDefaultResponse(messageId)

  let postDeliveryHandler: (
    payload: Record<string, unknown>,
  ) => Promise<Response> | Response = () =>
    jsonResponse(
      { error: { code: "not_found", message: "Unhandled /api/deliveries" } },
      404,
    )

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
        return jsonResponse({ targets: ["webhook-local"] })
      }

      if (url.pathname === "/api/deliveries" && method === "GET") {
        return jsonResponse({ deliveries, next_cursor: null })
      }

      if (url.pathname === "/api/deliveries" && method === "POST") {
        const payload = JSON.parse(
          typeof init?.body === "string" ? init.body : "{}",
        ) as Record<string, unknown>
        return await postDeliveryHandler(payload)
      }

      if (url.pathname === "/api/messages" && method === "GET") {
        const triageStatus = url.searchParams.get("triage_status")
        const list = [...messages.values()].filter((msg) =>
          triageStatus === null ? true : msg.triage_status === triageStatus,
        )
        return jsonResponse({ messages: list, next_cursor: null })
      }

      const readMatch = /^\/api\/messages\/([^/]+)\/read$/.exec(url.pathname)
      if (readMatch?.[1] !== undefined && method === "POST") {
        const messageId = decodeURIComponent(readMatch[1])
        const payload = JSON.parse(
          typeof init?.body === "string" ? init.body : "{}",
        ) as MessageReadRequest
        return await readHandler(messageId, payload, { applyRead })
      }

      const triageMatch = /^\/api\/messages\/([^/]+)\/triage$/.exec(
        url.pathname,
      )
      if (triageMatch?.[1] !== undefined && method === "POST") {
        const messageId = decodeURIComponent(triageMatch[1])
        const payload = JSON.parse(
          typeof init?.body === "string" ? init.body : "{}",
        ) as MessageTriageRequest
        triageCalls.push({ messageId, payload })
        return await triageHandler(messageId, payload, { applyTriage })
      }

      const msgMatch = /^\/api\/messages\/([^/]+)$/.exec(url.pathname)
      if (msgMatch?.[1] !== undefined && method === "GET") {
        const messageId = decodeURIComponent(msgMatch[1])
        return await getMessageHandler(messageId, { getDefaultResponse })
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
    triageCalls,
    setTriageHandler(handler) {
      triageHandler = handler
    },
    setReadHandler(handler) {
      readHandler = handler
    },
    setGetMessageHandler(handler) {
      getMessageHandler = handler
    },
    setPostDeliveryHandler(handler) {
      postDeliveryHandler = handler
    },
    applyTriage,
    applyRead,
  }
}

describe("Web Inbox triage form draft protection and lossless labels (component regression)", () => {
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

  it("preserves in-flight summary edits across a 350ms save, updates baseline, and sends updated expected on next submit", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-1", { title: "摘要保护测试" }),
    ])
    const firstSaveDeferred = createDeferred<Response>()
    let attempt = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      attempt += 1
      const response = helpers.applyTriage(messageId, payload)
      if (attempt === 1) {
        return await firstSaveDeferred.promise.then(() => response)
      }
      return response
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /摘要保护测试/) !== null,
    )
    findButtonByText(container, /摘要保护测试/)?.click()

    await waitForCondition(
      () => container.querySelector("#triage-summary") !== null,
    )
    const summaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement

    setControlValue(summaryEl, "first")
    await waitForCondition(
      () => container.textContent?.includes("有未保存更改") === true,
    )

    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 1)
    expect(backend.triageCalls[0]?.payload).toEqual({
      triage_status: "untriaged",
      summary: "first",
      expected: { triaged_at: null, triaged_by: null },
    })

    // Continue typing before the delayed 350ms response resolves
    setControlValue(summaryEl, "second")
    await new Promise((resolve) => setTimeout(resolve, 350))
    firstSaveDeferred.resolve(new Response(null, { status: 200 }))

    await waitForCondition(
      () =>
        findButtonByText(container, "保存分拣")?.disabled === false &&
        container.textContent?.includes(
          "先前提交已保存，当前仍有未保存更改",
        ) === true,
    )

    // In-flight edit "second" and dirty indicator remain intact; feedback does not claim fully saved
    expect(summaryEl.value).toBe("second")
    expect(container.textContent).toContain("有未保存更改")
    expect(container.textContent).not.toContain("分拣已保存")

    // Next save must use the updated server baseline for expected
    const savedAfterFirst = backend.messages.get("msg-1")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload).toEqual({
      triage_status: "untriaged",
      summary: "second",
      expected: {
        triaged_at: savedAfterFirst?.triaged_at ?? null,
        triaged_by: "human",
      },
    })
    expect(summaryEl.value).toBe("second")
    expect(container.textContent).not.toContain("有未保存更改")
  })

  it("protects in-flight label and triage_status edits with non-misleading feedback", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-1", { title: "状态与标签保护" }),
    ])
    const firstSaveDeferred = createDeferred<Response>()
    let attempt = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      attempt += 1
      const response = helpers.applyTriage(messageId, payload)
      if (attempt === 1) {
        return await firstSaveDeferred.promise.then(() => response)
      }
      return response
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /状态与标签保护/) !== null,
    )
    findButtonByText(container, /状态与标签保护/)?.click()

    await waitForCondition(
      () => container.querySelector("#triage-labels") !== null,
    )
    const labelsEl = container.querySelector(
      "#triage-labels",
    ) as HTMLTextAreaElement

    findTriageStatusRadio(container, "跟进中")?.click()
    setControlValue(labelsEl, "alpha")
    await waitForCondition(
      () => findButtonByText(container, "添加")?.disabled === false,
    )
    findButtonByText(container, "添加")?.click()
    await waitForCondition(
      () =>
        container
          .querySelector(".label-chip-list")
          ?.textContent?.includes("alpha") === true,
    )

    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 1)
    expect(backend.triageCalls[0]?.payload).toEqual({
      triage_status: "triaged",
      labels: ["alpha"],
      expected: { triaged_at: null, triaged_by: null },
    })

    // Edit both triage_status and labels while first save is still in flight
    findTriageStatusRadio(container, "已归档")?.click()
    setControlValue(labelsEl, "beta")

    firstSaveDeferred.resolve(new Response(null, { status: 200 }))
    await waitForCondition(
      () =>
        findButtonByText(container, "保存分拣")?.disabled === false &&
        container.textContent?.includes(
          "先前提交已保存，当前仍有未保存更改",
        ) === true,
    )

    const archivedRadio = findTriageStatusRadio(container, "已归档")
    expect(archivedRadio?.getAttribute("aria-checked")).toBe("true")
    expect(labelsEl.value).toBe("beta")
    expect(container.textContent).toContain("有未保存更改")

    const savedAfterFirst = backend.messages.get("msg-1")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload).toEqual({
      triage_status: "archived",
      labels: ["alpha", "beta"],
      expected: {
        triaged_at: savedAfterFirst?.triaged_at ?? null,
        triaged_by: "human",
      },
    })
    expect(labelsEl.value).toBe("")
    expect(container.textContent).not.toContain("有未保存更改")
  })

  it("keeps unsaved summary and label edits intact when clicking 退回待分拣", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-triaged", {
        title: "已跟进消息",
        triage_status: "triaged",
        summary: "server-summary",
        labels: ["a,b"],
        triaged_by: "human",
        triaged_at: "2026-12-10T00:00:00Z",
      }),
    ])

    render(<App />, container)
    await waitForCondition(() => findButtonByText(container, "跟进中") !== null)
    findButtonByText(container, "跟进中")?.click()
    await waitForCondition(
      () => findButtonByText(container, /已跟进消息/) !== null,
    )
    findButtonByText(container, /已跟进消息/)?.click()

    await waitForCondition(
      () => findButtonByText(container, "退回待分拣") !== null,
    )
    const summaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement
    const labelsEl = container.querySelector(
      "#triage-labels",
    ) as HTMLTextAreaElement

    setControlValue(summaryEl, "unsaved-summary")
    setControlValue(labelsEl, "draft-tag")
    await waitForCondition(
      () => container.textContent?.includes("有未保存更改") === true,
    )

    findButtonByText(container, "退回待分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 1 &&
        container.textContent?.includes(
          "已退回待分拣，未保存的草稿更改已保留",
        ) === true,
    )

    // Return-to-untriaged submits only triage_status and preserves local summary & labels drafts
    expect(backend.triageCalls[0]?.payload).toEqual({
      triage_status: "untriaged",
      expected: {
        triaged_at: "2026-12-10T00:00:00Z",
        triaged_by: "human",
      },
    })
    expect(summaryEl.value).toBe("unsaved-summary")
    expect(labelsEl.value).toBe("draft-tag")
    expect(container.textContent).toContain("a,b")
    expect(container.textContent).toContain("有未保存更改")
    expect(findButtonByText(container, "退回待分拣")).toBeNull()

    // Subsequent save submits preserved summary + lossless labels with the new expected baseline
    const afterReturn = backend.messages.get("msg-triaged")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload).toEqual({
      triage_status: "untriaged",
      summary: "unsaved-summary",
      labels: ["a,b", "draft-tag"],
      expected: {
        triaged_at: afterReturn?.triaged_at ?? null,
        triaged_by: "human",
      },
    })
  })

  it("handles message switching with stale responses, SSE/focus updates, and 409 conflicts without regression", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-1", { title: "第一条消息", summary: "s1" }),
      makeMessage("msg-2", { title: "第二条消息", summary: "s2" }),
    ])

    const staleSaveDeferred = createDeferred<Response>()
    let msg1Attempt = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      if (messageId === "msg-1") {
        msg1Attempt += 1
        if (msg1Attempt === 1) {
          return await staleSaveDeferred.promise
        }
      }
      return helpers.applyTriage(messageId, payload)
    })

    render(<App />, container)
    await waitForCondition(
      () =>
        findButtonByText(container, /第一条消息/) !== null &&
        findButtonByText(container, /第二条消息/) !== null,
    )

    // 1. Start saving msg-1, switch to msg-2 before msg-1 responds
    findButtonByText(container, /第一条消息/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "s1",
    )
    setControlValue(
      container.querySelector("#triage-summary") as HTMLTextAreaElement,
      "s1-edited",
    )
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 1)

    findButtonByText(container, /第二条消息/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "s2",
    )
    // msg-2 save button must NOT be stuck disabled by msg-1's in-flight save
    expect(findButtonByText(container, "保存分拣")?.disabled).toBe(false)

    // Stale 409 response for msg-1 arrives while viewing msg-2 -> must NOT open conflict modal or touch msg-2
    staleSaveDeferred.resolve(
      jsonResponse(
        {
          error: {
            code: "triage_stale",
            message: "stale",
            current_message: makeMessage("msg-1", {
              title: "第一条消息",
              summary: "ext-s1",
              triaged_by: "agent",
              triaged_at: "2026-12-10T00:05:00Z",
            }),
          },
        },
        409,
      ),
    )
    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(container.querySelector('[role="dialog"]')).toBeNull()
    expect(
      (container.querySelector("#triage-summary") as HTMLTextAreaElement).value,
    ).toBe("s2")

    // 2. SSE + focus while msg-2 has an unsaved draft: same baseline does NOT warn, external triage DOES warn without clobbering
    const msg2SummaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement
    setControlValue(msg2SummaryEl, "s2-local-draft")

    window.dispatchEvent(new Event("focus"))
    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(msg2SummaryEl.value).toBe("s2-local-draft")
    expect(container.textContent).not.toContain("此消息已有外部更新")

    backend.messages.set(
      "msg-2",
      makeMessage("msg-2", {
        title: "第二条消息",
        summary: "s2-from-agent",
        labels: ["a,b"],
        triage_status: "untriaged",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:06:00Z",
      }),
    )
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox"],
      seq: 2,
    })
    await waitForCondition(
      () => container.textContent?.includes("此消息已有外部更新") === true,
    )
    expect(msg2SummaryEl.value).toBe("s2-local-draft")

    // 3. Saving msg-2 hits 409 triage_stale -> cancel preserves draft, force overwrite succeeds cleanly
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') !== null,
    )
    expect(container.querySelector('[role="dialog"]')?.textContent).toContain(
      "a,b",
    )

    findButtonByText(container, "返回编辑")?.click()
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') === null,
    )
    expect(msg2SummaryEl.value).toBe("s2-local-draft")

    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') !== null,
    )
    findButtonByText(container, "强制覆盖保存")?.click()
    await waitForCondition(
      () =>
        container.querySelector('[role="dialog"]') === null &&
        container.textContent?.includes("分拣已保存") === true,
    )
    const lastCall = backend.triageCalls.at(-1)
    expect(lastCall?.payload).toEqual({
      triage_status: "untriaged",
      summary: "s2-local-draft",
      expected: {
        triaged_at: "2026-12-10T00:06:00Z",
        triaged_by: "agent",
      },
    })
    expect(backend.messages.get("msg-2")?.labels).toEqual(["a,b"])
  })

  it("preserves core-valid special labels losslessly without false dirty, avoids splitting on summary-only edits, and keeps multi-label input", async () => {
    const specialLabels = ["a,b", "a，b", " a ", "a\nb", "remove-me"]
    const backend = createTriageMockBackend([
      makeMessage("msg-special", {
        title: "特殊标签消息",
        summary: "initial",
        labels: specialLabels,
      }),
    ])

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /特殊标签消息/) !== null,
    )
    findButtonByText(container, /特殊标签消息/)?.click()

    await waitForCondition(
      () => container.querySelector("#triage-summary") !== null,
    )

    // Unedited special labels must NOT trigger false dirty state
    expect(container.textContent).not.toContain("有未保存更改")
    const renderedChips = [
      ...container.querySelectorAll(".label-chip-list .label-chip-text"),
    ].map((el) => el.textContent)
    expect(renderedChips).toEqual(specialLabels)

    // Editing summary alone must NOT submit or split labels
    const summaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement
    setControlValue(summaryEl, "updated summary only")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 1 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[0]?.payload).toEqual({
      triage_status: "untriaged",
      summary: "updated summary only",
      expected: { triaged_at: null, triaged_by: null },
    })
    expect("labels" in (backend.triageCalls[0]?.payload ?? {})).toBe(false)
    expect(backend.messages.get("msg-special")?.labels).toEqual(specialLabels)

    // Removing one label and adding multiple labels via comma/Chinese-comma input preserves existing special labels verbatim
    const removeBtn = container.querySelector(
      'button[aria-label="移除标签 remove-me"]',
    ) as HTMLButtonElement | null
    expect(removeBtn).not.toBeNull()
    removeBtn?.click()

    const labelsEl = container.querySelector(
      "#triage-labels",
    ) as HTMLTextAreaElement
    setControlValue(labelsEl, "release, priority，ops")
    await waitForCondition(
      () => findButtonByText(container, "添加")?.disabled === false,
    )
    // IME composition Enter must NOT commit prematurely (wait for render before asserting text & chip list)
    labelsEl.dispatchEvent(
      new KeyboardEvent("keydown", {
        key: "Enter",
        isComposing: true,
        bubbles: true,
      }),
    )
    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(labelsEl.value).toBe("release, priority，ops")
    expect(
      [...container.querySelectorAll(".label-chip-list .label-chip-text")].map(
        (el) => el.textContent,
      ),
    ).toEqual(["a,b", "a，b", " a ", "a\nb"])

    labelsEl.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Enter", bubbles: true }),
    )
    await waitForCondition(() => labelsEl.value === "")

    // Multi-line pasted labels split cleanly on LF and CRLF without stripping newlines
    setControlValue(labelsEl, "line1\nline2\r\nline3")
    expect(labelsEl.value).toBe("line1\nline2\r\nline3")
    labelsEl.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Enter", bubbles: true }),
    )
    await waitForCondition(() => labelsEl.value === "")

    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload.labels).toEqual([
      "a,b",
      "a，b",
      " a ",
      "a\nb",
      "release",
      "priority",
      "ops",
      "line1",
      "line2",
      "line3",
    ])
    expect(backend.messages.get("msg-special")?.labels).toEqual([
      "a,b",
      "a，b",
      " a ",
      "a\nb",
      "release",
      "priority",
      "ops",
      "line1",
      "line2",
      "line3",
    ])
  })

  it("protects edits reverted to old baseline during in-flight focus refresh across summary, labels, and status", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-revert", {
        title: "聚焦交错测试",
        triage_status: "untriaged",
        summary: "orig",
        labels: ["keep"],
      }),
    ])
    const firstSaveDeferred = createDeferred<Response>()
    let attempt = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      attempt += 1
      const response = helpers.applyTriage(messageId, payload)
      if (attempt === 1) {
        return await firstSaveDeferred.promise.then(() => response)
      }
      return response
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /聚焦交错测试/) !== null,
    )
    findButtonByText(container, /聚焦交错测试/)?.click()
    await waitForCondition(
      () => container.querySelector("#triage-summary") !== null,
    )

    const summaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement
    const labelsEl = container.querySelector(
      "#triage-labels",
    ) as HTMLTextAreaElement

    // Edit summary/labels/status to new values and submit
    findTriageStatusRadio(container, "跟进中")?.click()
    setControlValue(summaryEl, "first")
    setControlValue(labelsEl, "added")
    labelsEl.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Enter", bubbles: true }),
    )
    await waitForCondition(() => labelsEl.value === "")

    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 1)

    // Before response arrives, revert all three fields back to old baseline values
    findTriageStatusRadio(container, "待分拣")?.click()
    setControlValue(summaryEl, "orig")
    const removeAddedBtn = container.querySelector(
      'button[aria-label="移除标签 added"]',
    ) as HTMLButtonElement | null
    removeAddedBtn?.click()
    await waitForCondition(
      () =>
        summaryEl.value === "orig" &&
        container.querySelector('button[aria-label="移除标签 added"]') === null,
    )

    // Focus refresh runs while first save is still in flight and sees server's committed "first"
    window.dispatchEvent(new Event("focus"))
    await new Promise((resolve) => setTimeout(resolve, 30))

    // Draft MUST NOT be overwritten by focus refresh
    expect(summaryEl.value).toBe("orig")
    expect(
      findTriageStatusRadio(container, "待分拣")?.getAttribute("aria-checked"),
    ).toBe("true")
    expect(
      [...container.querySelectorAll(".label-chip-list .label-chip-text")].map(
        (el) => el.textContent,
      ),
    ).toEqual(["keep"])

    // First save HTTP response finally resolves
    firstSaveDeferred.resolve(new Response(null, { status: 200 }))
    await waitForCondition(
      () =>
        findButtonByText(container, "保存分拣")?.disabled === false &&
        container.textContent?.includes(
          "先前提交已保存，当前仍有未保存更改",
        ) === true,
    )

    expect(summaryEl.value).toBe("orig")
    expect(
      findTriageStatusRadio(container, "待分拣")?.getAttribute("aria-checked"),
    ).toBe("true")
    expect(
      [...container.querySelectorAll(".label-chip-list .label-chip-text")].map(
        (el) => el.textContent,
      ),
    ).toEqual(["keep"])
    expect(container.textContent).toContain("有未保存更改")
    expect(container.textContent).not.toContain("此消息已有外部更新")

    // Next submit sends the reverted values against the updated baseline expected
    const afterFirst = backend.messages.get("msg-revert")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload).toEqual({
      triage_status: "untriaged",
      summary: "orig",
      labels: ["keep"],
      expected: {
        triaged_at: afterFirst?.triaged_at ?? null,
        triaged_by: "human",
      },
    })
  })

  it("clears superseded external update notice after 409 force overwrite while keeping genuinely newer updates, and clears stale partial-save warning when edits are undone", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-conflict", {
        title: "覆盖与撤销测试",
        summary: "orig",
      }),
    ])
    const firstSaveDeferred = createDeferred<Response>()
    const secondForceDeferred = createDeferred<Response>()
    let callNum = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      callNum += 1
      if (callNum === 1) {
        return await firstSaveDeferred.promise.then(() =>
          helpers.applyTriage(messageId, payload),
        )
      }
      if (callNum === 3) {
        const res = helpers.applyTriage(messageId, payload)
        return await secondForceDeferred.promise.then(() => res)
      }
      return helpers.applyTriage(messageId, payload)
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /覆盖与撤销测试/) !== null,
    )
    findButtonByText(container, /覆盖与撤销测试/)?.click()
    await waitForCondition(
      () => container.querySelector("#triage-summary") !== null,
    )

    const summaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement

    // 1. User drafts "first", external agent updates server -> external update notice appears
    setControlValue(summaryEl, "first")
    backend.messages.set(
      "msg-conflict",
      makeMessage("msg-conflict", {
        title: "覆盖与撤销测试",
        summary: "agent",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:00:00Z",
      }),
    )
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox"],
      seq: 2,
    })
    await waitForCondition(
      () => container.textContent?.includes("此消息已有外部更新") === true,
    )

    // Save "first", type "second" while in flight, then receive 409
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 1)
    setControlValue(summaryEl, "second")
    firstSaveDeferred.resolve(new Response(null, { status: 200 }))
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') !== null,
    )

    // Force overwrite succeeds -> stale pre-overwrite "agent" notice MUST be cleared, "second" preserved
    findButtonByText(container, "强制覆盖保存")?.click()
    await waitForCondition(
      () =>
        container.querySelector('[role="dialog"]') === null &&
        container.textContent?.includes(
          "先前提交已保存，当前仍有未保存更改",
        ) === true,
    )
    expect(summaryEl.value).toBe("second")
    expect(container.textContent).toContain("有未保存更改")
    expect(container.textContent).not.toContain("此消息已有外部更新")

    // 2. Undoing "second" back to saved "first" clears both dirty indicator AND stale warning feedback
    setControlValue(summaryEl, "first")
    await waitForCondition(
      () => container.textContent?.includes("有未保存更改") === false,
    )
    expect(container.textContent).not.toContain(
      "先前提交已保存，当前仍有未保存更改",
    )

    // 3. A genuinely newer external update arriving DURING a save IS still preserved after save completes
    setControlValue(summaryEl, "third")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 3)

    // Server already committed "third" at 00:00:02Z; another actor writes "agent-newer" at 00:05:00Z via SSE
    backend.messages.set(
      "msg-conflict",
      makeMessage("msg-conflict", {
        title: "覆盖与撤销测试",
        summary: "agent-newer",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:05:00Z",
      }),
    )
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox"],
      seq: 3,
    })
    await waitForCondition(
      () => container.textContent?.includes("此消息已有外部更新") === true,
    )

    secondForceDeferred.resolve(new Response(null, { status: 200 }))
    await waitForCondition(
      () => findButtonByText(container, "保存分拣")?.disabled === false,
    )
    expect(container.textContent).toContain("此消息已有外部更新")
    findButtonByText(container, "载入最新")?.click()
    await waitForCondition(() => summaryEl.value === "agent-newer")
    expect(container.textContent).not.toContain("此消息已有外部更新")
  })

  it("drops stale pre-write detail reads arriving after force overwrite (with and without in-flight edits) while preserving delivery refreshes, genuine updates, and accurate 409 copy", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-dirty", { title: "脏草稿晚到旧读", summary: "orig" }),
      makeMessage("msg-clean", { title: "干净草稿晚到旧读", summary: "orig" }),
    ])

    let delayedDirtyGet: Deferred<Response> | null = null
    let delayedCleanGet: Deferred<Response> | null = null
    let delayedNormalGet: Deferred<Response> | null = null
    let delayedNewerGet: Deferred<Response> | null = null
    let dirtyGetCount = 0
    let cleanGetCount = 0

    backend.setGetMessageHandler(async (messageId, helpers) => {
      if (messageId === "msg-dirty") {
        dirtyGetCount += 1
        // Capture pre-overwrite agent snapshot + fresh delivery on focus read #2, delay until after overwrite
        if (dirtyGetCount === 2) {
          const snapshot = helpers.getDefaultResponse(messageId)
          delayedDirtyGet = createDeferred<Response>()
          return await delayedDirtyGet.promise.then(() => snapshot)
        }
      }
      if (messageId === "msg-clean") {
        cleanGetCount += 1
        if (cleanGetCount === 2) {
          const snapshot = helpers.getDefaultResponse(messageId)
          delayedCleanGet = createDeferred<Response>()
          return await delayedCleanGet.promise.then(() => snapshot)
        }
        if (cleanGetCount === 3) {
          const snapshot = helpers.getDefaultResponse(messageId)
          delayedNormalGet = createDeferred<Response>()
          return await delayedNormalGet.promise.then(() => snapshot)
        }
        if (cleanGetCount === 4) {
          delayedNewerGet = createDeferred<Response>()
          return await delayedNewerGet.promise
        }
      }
      return helpers.getDefaultResponse(messageId)
    })

    const firstDirtySave = createDeferred<Response>()
    let dirtySaveAttempt = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      if (messageId === "msg-dirty") {
        dirtySaveAttempt += 1
        if (dirtySaveAttempt === 1) {
          return await firstDirtySave.promise.then(() =>
            helpers.applyTriage(messageId, payload),
          )
        }
      }
      return helpers.applyTriage(messageId, payload)
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /脏草稿晚到旧读/) !== null,
    )

    // --- Part 1: 409 force overwrite WITH in-flight edit "second" + late pre-overwrite detail read + delivery refresh ---
    findButtonByText(container, /脏草稿晚到旧读/)?.click()
    await waitForCondition(
      () => container.querySelector("#triage-summary") !== null,
    )
    const dirtySummaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement

    // External agent updates server before save
    backend.messages.set(
      "msg-dirty",
      makeMessage("msg-dirty", {
        title: "脏草稿晚到旧读",
        summary: "agent",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:00:00Z",
      }),
    )

    // Submit "first", continue typing "second", then receive 409
    setControlValue(dirtySummaryEl, "first")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 1)
    setControlValue(dirtySummaryEl, "second")
    firstDirtySave.resolve(new Response(null, { status: 200 }))
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') !== null,
    )

    // Modal copy MUST accurately describe retrying the previous submission and keeping later edits unsaved
    const modalText =
      container.querySelector('[role="dialog"]')?.textContent ?? ""
    expect(modalText).toContain("上次提交")
    expect(modalText).toContain("之后的编辑仍需另行保存")
    expect(modalText).not.toContain("用当前草稿强制覆盖")

    // Trigger focus refresh while 409 modal is open (reads pre-overwrite agent + new delivery, delayed)
    backend.deliveries.push({
      id: "del-focus-1",
      message_id: "msg-dirty",
      target_id: "webhook-local",
      request_id: "req-focus-1",
      status: "delivered",
      claim_id: "claim-1",
      finalized_by: "sender",
      receipt: { ok: true },
      attempt_count: 1,
      max_attempts: 3,
      created_at: "2026-12-10T00:00:00Z",
      updated_at: "2026-12-10T00:00:00Z",
    })
    window.dispatchEvent(new Event("focus"))
    await waitForCondition(() => delayedDirtyGet !== null)

    // Force overwrite commits "first"
    findButtonByText(container, "强制覆盖保存")?.click()
    await waitForCondition(
      () =>
        container.querySelector('[role="dialog"]') === null &&
        container.textContent?.includes(
          "先前提交已保存，当前仍有未保存更改",
        ) === true,
    )
    expect(backend.messages.get("msg-dirty")?.summary).toBe("first")
    expect(dirtySummaryEl.value).toBe("second")

    // Release delayed pre-overwrite GET: delivery refresh MUST appear, stale "agent" MUST NOT resurface
    ;(delayedDirtyGet as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await waitForCondition(
      () => container.textContent?.includes("已送达") === true,
    )
    expect(dirtySummaryEl.value).toBe("second")
    expect(container.textContent).not.toContain("此消息已有外部更新")
    expect(container.textContent).toContain("有未保存更改")

    // --- Part 2: 409 force overwrite & normal save WITHOUT in-flight edits + late pre-write reads & genuine newer update ---
    findButtonByText(container, /干净草稿晚到旧读/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "orig",
    )
    const cleanSummaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement

    backend.messages.set(
      "msg-clean",
      makeMessage("msg-clean", {
        title: "干净草稿晚到旧读",
        summary: "agent",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:00:00Z",
      }),
    )

    setControlValue(cleanSummaryEl, "first")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') !== null,
    )

    // Focus query starts while 409 modal is open (captures stale "agent")
    window.dispatchEvent(new Event("focus"))
    await waitForCondition(() => delayedCleanGet !== null)

    // Force overwrite commits "first" (clean draft, no in-flight edit)
    findButtonByText(container, "强制覆盖保存")?.click()
    await waitForCondition(
      () =>
        container.querySelector('[role="dialog"]') === null &&
        container.textContent?.includes("分拣已保存") === true,
    )

    // Release delayed pre-overwrite GET: clean form MUST stay "first" (NOT roll back to "agent")
    ;(delayedCleanGet as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(cleanSummaryEl.value).toBe("first")
    expect(container.textContent).toContain("分拣已保存")
    expect(container.textContent).not.toContain("此消息已有外部更新")

    // Normal save also drops a late pre-write detail read ("first") after committing "normal-saved"
    window.dispatchEvent(new Event("focus"))
    await waitForCondition(() => delayedNormalGet !== null)
    setControlValue(cleanSummaryEl, "normal-saved")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () => container.textContent?.includes("分拣已保存") === true,
    )
    ;(delayedNormalGet as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(cleanSummaryEl.value).toBe("normal-saved")

    // A crossed read that observed a genuinely newer post-write update still triggers authoritative refresh
    window.dispatchEvent(new Event("focus"))
    await waitForCondition(() => delayedNewerGet !== null)
    setControlValue(cleanSummaryEl, "normal-2")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () => container.textContent?.includes("分拣已保存") === true,
    )
    const newerServerMsg = makeMessage("msg-clean", {
      title: "干净草稿晚到旧读",
      summary: "agent-after-save",
      triaged_by: "agent",
      triaged_at: "2026-12-10T00:09:00Z",
    })
    backend.messages.set("msg-clean", newerServerMsg)
    ;(delayedNewerGet as Deferred<Response> | null)?.resolve(
      jsonResponse({ message: newerServerMsg, deliveries: [] }),
    )
    await waitForCondition(() => cleanSummaryEl.value === "agent-after-save")
  })

  it("isolates read and triage responses across both completion orders and preserves external read changes across triage saves", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-rt", {
        title: "已读分拣交错测试",
        summary: "orig",
        read_status: "unread",
      }),
    ])

    let delayedRead1: Deferred<Response> | null = null
    let delayedRead2: Deferred<Response> | null = null
    let readAttempt = 0
    backend.setReadHandler(async (messageId, payload, helpers) => {
      readAttempt += 1
      const response = helpers.applyRead(messageId, payload)
      if (readAttempt === 1) {
        delayedRead1 = createDeferred<Response>()
        return await delayedRead1.promise.then(() => response)
      }
      if (readAttempt === 2) {
        delayedRead2 = createDeferred<Response>()
        return await delayedRead2.promise.then(() => response)
      }
      return response
    })

    let delayedTriage4: Deferred<Response> | null = null
    let delayedTriage5: Deferred<Response> | null = null
    let triageAttempt = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      triageAttempt += 1
      const response = helpers.applyTriage(messageId, payload)
      if (triageAttempt === 4) {
        delayedTriage4 = createDeferred<Response>()
        return await delayedTriage4.promise.then(() => response)
      }
      if (triageAttempt === 5) {
        delayedTriage5 = createDeferred<Response>()
        return await delayedTriage5.promise.then(() => response)
      }
      return response
    })

    let delayedCrossReadGet: Deferred<Response> | null = null
    let captureNextGet = false
    backend.setGetMessageHandler(async (messageId, helpers) => {
      if (captureNextGet) {
        captureNextGet = false
        const snapshot = helpers.getDefaultResponse(messageId)
        delayedCrossReadGet = createDeferred<Response>()
        return await delayedCrossReadGet.promise.then(() => snapshot)
      }
      return helpers.getDefaultResponse(messageId)
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /已读分拣交错测试/) !== null,
    )
    findButtonByText(container, /已读分拣交错测试/)?.click()
    await waitForCondition(
      () => container.querySelector("#triage-summary") !== null,
    )
    const summaryEl = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement

    // 1. Clean draft: start "标为已读" (captures stale orig), save "first", then release delayed read response
    findButtonByText(container, "标为已读")?.click()
    await waitForCondition(() => delayedRead1 !== null)

    setControlValue(summaryEl, "first")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 1 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    const afterFirst = backend.messages.get("msg-rt")

    ;(delayedRead1 as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await waitForCondition(
      () => findButtonByText(container, "标为未读") !== null,
    )
    // Triage baseline and clean draft MUST stay "first"; next save uses updated expected (no 409)
    expect(summaryEl.value).toBe("first")
    expect(container.textContent).not.toContain("此消息已有外部更新")

    setControlValue(summaryEl, "third")
    await waitForCondition(
      () => container.textContent?.includes("有未保存更改") === true,
    )
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        findButtonByText(container, "保存分拣")?.disabled === false &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload.expected).toEqual({
      triaged_at: afterFirst?.triaged_at ?? null,
      triaged_by: "human",
    })
    expect(container.querySelector('[role="dialog"]')).toBeNull()

    // 2. Dirty draft: start "标为未读" (clears read_at, stale triage "third"), save "fourth", type "second", release read
    findButtonByText(container, "标为未读")?.click()
    await waitForCondition(() => delayedRead2 !== null)

    setControlValue(summaryEl, "fourth")
    await waitForCondition(
      () => container.textContent?.includes("有未保存更改") === true,
    )
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 3 &&
        findButtonByText(container, "保存分拣")?.disabled === false &&
        container.textContent?.includes("分拣已保存") === true,
    )
    setControlValue(summaryEl, "second")
    await waitForCondition(
      () => container.textContent?.includes("有未保存更改") === true,
    )

    ;(delayedRead2 as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await waitForCondition(
      () => findButtonByText(container, "标为已读") !== null,
    )
    // Dirty draft "second" MUST survive without false external-update notice
    expect(summaryEl.value).toBe("second")
    expect(container.textContent).not.toContain("此消息已有外部更新")
    expect(container.textContent).toContain("有未保存更改")

    // 3. Reverse order: start triage save "fifth" while unread, mark read (completes first), then release triage
    // First mark read so we can test clearing read_at via "标为未读" while triage is in flight
    findButtonByText(container, "标为已读")?.click()
    await waitForCondition(
      () => findButtonByText(container, "标为未读") !== null,
    )

    setControlValue(summaryEl, "fifth")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => delayedTriage4 !== null)

    // Toggle unread while triage "fifth" is in flight -> completes immediately and clears read_at
    findButtonByText(container, "标为未读")?.click()
    await waitForCondition(
      () => findButtonByText(container, "标为已读") !== null,
    )

    // Delayed triage "fifth" response (which saw old read_status: "read" + read_at) finishes -> MUST NOT roll back unread
    ;(delayedTriage4 as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await waitForCondition(
      () =>
        findButtonByText(container, "保存分拣")?.disabled === false &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(summaryEl.value).toBe("fifth")
    expect(findButtonByText(container, "标为已读")).not.toBeNull()

    // 4. Detail query crossing a triage save sees an external read_status change AND delivery refresh
    setControlValue(summaryEl, "sixth")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => delayedTriage5 !== null)

    // External actor marks message read and adds a delivery after triage committed on server
    const serverMsg = backend.messages.get("msg-rt")
    expect(serverMsg).toBeDefined()
    if (serverMsg !== undefined) {
      backend.messages.set("msg-rt", {
        ...serverMsg,
        read_status: "read",
        read_at: "2026-12-10T00:05:00Z",
      })
    }
    backend.deliveries.push({
      id: "del-cross-read-1",
      message_id: "msg-rt",
      target_id: "webhook-local",
      request_id: "req-cross-read-1",
      status: "delivered",
      claim_id: "claim-1",
      finalized_by: "sender",
      receipt: { ok: true },
      attempt_count: 1,
      max_attempts: 3,
      created_at: "2026-12-10T00:05:00Z",
      updated_at: "2026-12-10T00:05:00Z",
    })

    // Focus query captures { summary: "sixth", read_status: "read" } + delivery before triage HTTP response returns
    captureNextGet = true
    window.dispatchEvent(new Event("focus"))
    await waitForCondition(() => delayedCrossReadGet !== null)

    // Release triage HTTP response first (still carries read_status: "unread")
    ;(delayedTriage5 as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await waitForCondition(
      () =>
        findButtonByText(container, "保存分拣")?.disabled === false &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(findButtonByText(container, "标为已读")).not.toBeNull()

    // Release delayed focus query -> MUST apply external read_status: "read" and delivery refresh
    ;(delayedCrossReadGet as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await waitForCondition(
      () =>
        findButtonByText(container, "标为未读") !== null &&
        container.textContent?.includes("已送达") === true,
    )
    expect(summaryEl.value).toBe("sixth")
  })

  it("preserves latest read/unread state when adopting external triage snapshots via notice or 409 modal", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-p1", {
        title: "路径1本地标已读后载入",
        summary: "orig-1",
        read_status: "unread",
      }),
      makeMessage("msg-p2", {
        title: "路径2外部标已读后载入",
        summary: "orig-2",
        read_status: "unread",
      }),
      makeMessage("msg-p3", {
        title: "路径3冲突后采用最新",
        summary: "orig-3",
        read_status: "unread",
      }),
    ])

    render(<App />, container)
    await waitForCondition(
      () =>
        findButtonByText(container, /路径1本地标已读后载入/) !== null &&
        findButtonByText(container, /路径2外部标已读后载入/) !== null &&
        findButtonByText(container, /路径3冲突后采用最新/) !== null,
    )

    // Path 1: local draft + external update notice -> local "标为已读" -> "载入最新"
    findButtonByText(container, /路径1本地标已读后载入/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "orig-1",
    )
    const p1Summary = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement
    setControlValue(p1Summary, "draft-1")

    backend.messages.set(
      "msg-p1",
      makeMessage("msg-p1", {
        title: "路径1本地标已读后载入",
        summary: "agent-1",
        read_status: "unread",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:02:01Z",
      }),
    )
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox"],
      seq: 2,
    })
    await waitForCondition(
      () => container.textContent?.includes("此消息已有外部更新") === true,
    )

    findButtonByText(container, "标为已读")?.click()
    await waitForCondition(
      () => findButtonByText(container, "标为未读") !== null,
    )

    findButtonByText(container, "载入最新")?.click()
    await waitForCondition(
      () =>
        p1Summary.value === "agent-1" &&
        container.textContent?.includes("此消息已有外部更新") === false,
    )
    expect(findButtonByText(container, "标为未读")).not.toBeNull()

    setControlValue(p1Summary, "after-p1")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 1 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[0]?.payload.expected).toEqual({
      triaged_at: "2026-12-10T00:02:01Z",
      triaged_by: "agent",
    })
    expect(findButtonByText(container, "标为未读")).not.toBeNull()

    // Path 2: external update notice -> external client marks read + focus refresh -> "载入最新"
    findButtonByText(container, /路径2外部标已读后载入/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "orig-2",
    )
    const p2Summary = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement
    setControlValue(p2Summary, "draft-2")

    backend.messages.set(
      "msg-p2",
      makeMessage("msg-p2", {
        title: "路径2外部标已读后载入",
        summary: "agent-2",
        read_status: "unread",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:02:02Z",
      }),
    )
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox"],
      seq: 3,
    })
    await waitForCondition(
      () => container.textContent?.includes("此消息已有外部更新") === true,
    )

    backend.messages.set(
      "msg-p2",
      makeMessage("msg-p2", {
        title: "路径2外部标已读后载入",
        summary: "agent-2",
        read_status: "read",
        read_at: "2026-12-10T00:02:05Z",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:02:02Z",
      }),
    )
    window.dispatchEvent(new Event("focus"))
    await waitForCondition(
      () => findButtonByText(container, "标为未读") !== null,
    )

    findButtonByText(container, "载入最新")?.click()
    await waitForCondition(
      () =>
        p2Summary.value === "agent-2" &&
        container.textContent?.includes("此消息已有外部更新") === false,
    )
    expect(findButtonByText(container, "标为未读")).not.toBeNull()

    setControlValue(p2Summary, "after-p2")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload.expected).toEqual({
      triaged_at: "2026-12-10T00:02:02Z",
      triaged_by: "agent",
    })
    expect(findButtonByText(container, "标为未读")).not.toBeNull()

    // Path 3: 409 conflict modal -> external client marks read + focus refresh -> "采用服务端最新"
    findButtonByText(container, /路径3冲突后采用最新/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "orig-3",
    )
    const p3Summary = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement
    setControlValue(p3Summary, "draft-3")

    backend.messages.set(
      "msg-p3",
      makeMessage("msg-p3", {
        title: "路径3冲突后采用最新",
        summary: "agent-3",
        read_status: "unread",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:02:03Z",
      }),
    )
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') !== null,
    )

    backend.messages.set(
      "msg-p3",
      makeMessage("msg-p3", {
        title: "路径3冲突后采用最新",
        summary: "agent-3",
        read_status: "read",
        read_at: "2026-12-10T00:02:06Z",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:02:03Z",
      }),
    )
    window.dispatchEvent(new Event("focus"))
    await waitForCondition(
      () => findButtonByText(container, "标为未读") !== null,
    )

    findButtonByText(container, "采用服务端最新")?.click()
    await waitForCondition(
      () =>
        container.querySelector('[role="dialog"]') === null &&
        p3Summary.value === "agent-3",
    )
    expect(findButtonByText(container, "标为未读")).not.toBeNull()

    setControlValue(p3Summary, "after-p3")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 4 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[3]?.payload.expected).toEqual({
      triaged_at: "2026-12-10T00:02:03Z",
      triaged_by: "agent",
    })
    expect(findButtonByText(container, "标为未读")).not.toBeNull()
  })

  it("synchronizes open 409 modal with newer v2 snapshots, requires re-confirmation, blocks blind overwrite of unseen v2, drops stale reads, and preserves in-flight edits and read state", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-c1", {
        title: "冲突采用最新v2",
        summary: "orig-1",
        read_status: "unread",
      }),
      makeMessage("msg-c2", {
        title: "冲突重试防覆盖未展示v2",
        summary: "orig-2",
        read_status: "unread",
      }),
    ])

    let delayedStaleV0Get: Deferred<Response> | null = null
    let captureNextC1Get = false
    backend.setGetMessageHandler(async (messageId, helpers) => {
      if (messageId === "msg-c1" && captureNextC1Get) {
        captureNextC1Get = false
        const snapshot = helpers.getDefaultResponse(messageId)
        delayedStaleV0Get = createDeferred<Response>()
        return await delayedStaleV0Get.promise.then(() => snapshot)
      }
      return helpers.getDefaultResponse(messageId)
    })

    const firstC2SaveDeferred = createDeferred<Response>()
    let c2TriageAttempt = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      if (messageId === "msg-c2") {
        c2TriageAttempt += 1
        if (c2TriageAttempt === 1) {
          return await firstC2SaveDeferred.promise.then(() =>
            helpers.applyTriage(messageId, payload),
          )
        }
      }
      return helpers.applyTriage(messageId, payload)
    })

    render(<App />, container)
    await waitForCondition(
      () =>
        findButtonByText(container, /冲突采用最新v2/) !== null &&
        findButtonByText(container, /冲突重试防覆盖未展示v2/) !== null,
    )

    // --- Path A: 409 shows v1 -> stale v0 GET dropped -> SSE ["inbox","deliveries"] brings v2 + read -> modal refreshes & requires reconfirm -> adopt adopts v2 ---
    findButtonByText(container, /冲突采用最新v2/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "orig-1",
    )
    const c1Summary = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement

    // Start a slow pre-conflict focus GET that captures v0
    captureNextC1Get = true
    window.dispatchEvent(new Event("focus"))
    await waitForCondition(() => delayedStaleV0Get !== null)

    // External writes v1; user saves local draft -> 409 opens showing v1
    backend.messages.set(
      "msg-c1",
      makeMessage("msg-c1", {
        title: "冲突采用最新v2",
        summary: "agent-v1",
        read_status: "unread",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:03:01Z",
      }),
    )
    setControlValue(c1Summary, "draft-1")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        container
          .querySelector('[role="dialog"]')
          ?.textContent?.includes("agent-v1") === true,
    )
    expect(findButtonByText(container, "强制覆盖保存")?.disabled).toBe(false)

    // Stale pre-conflict v0 GET arrives -> must NOT roll back modal or trigger reconfirm
    ;(delayedStaleV0Get as Deferred<Response> | null)?.resolve(
      new Response(null, { status: 200 }),
    )
    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(container.querySelector('[role="dialog"]')?.textContent).toContain(
      "agent-v1",
    )
    expect(
      container.querySelector('[role="dialog"]')?.textContent,
    ).not.toContain("服务端分拣状态已再次更新")

    // Server advances to v2 (with external read_status: "read"); delivery+inbox SSE refreshes detail
    backend.messages.set(
      "msg-c1",
      makeMessage("msg-c1", {
        title: "冲突采用最新v2",
        summary: "agent-v2",
        read_status: "read",
        read_at: "2026-12-10T00:03:05Z",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:03:02Z",
      }),
    )
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox", "deliveries"],
      seq: 2,
    })
    await waitForCondition(
      () =>
        container
          .querySelector('[role="dialog"]')
          ?.textContent?.includes("agent-v2") === true,
    )
    expect(container.querySelector('[role="dialog"]')?.textContent).toContain(
      "服务端分拣状态已再次更新",
    )
    expect(findButtonByText(container, "强制覆盖保存")?.disabled).toBe(true)

    // Adopting latest adopts v2 (NOT v1), preserves read state, and updates expected to v2
    findButtonByText(container, "采用服务端最新")?.click()
    await waitForCondition(
      () =>
        container.querySelector('[role="dialog"]') === null &&
        c1Summary.value === "agent-v2",
    )
    expect(findButtonByText(container, "标为未读")).not.toBeNull()

    setControlValue(c1Summary, "after-adopt-v2")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload.expected).toEqual({
      triaged_at: "2026-12-10T00:03:02Z",
      triaged_by: "agent",
    })

    // --- Path B: 409 shows v1 with in-flight "second" -> server moves to v2 before SSE -> overwrite is rejected with 409 v2 -> reconfirm overwrites v2 with original "first", keeping "second" & read state ---
    findButtonByText(container, /冲突重试防覆盖未展示v2/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "orig-2",
    )
    const c2Summary = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement

    findButtonByText(container, "标为已读")?.click()
    await waitForCondition(
      () => findButtonByText(container, "标为未读") !== null,
    )

    backend.messages.set(
      "msg-c2",
      makeMessage("msg-c2", {
        title: "冲突重试防覆盖未展示v2",
        summary: "agent-v1",
        read_status: "read",
        read_at: "2026-12-10T00:01:01Z",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:04:01Z",
      }),
    )
    setControlValue(c2Summary, "first")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 3)
    setControlValue(c2Summary, "second")
    firstC2SaveDeferred.resolve(new Response(null, { status: 200 }))
    await waitForCondition(
      () =>
        container
          .querySelector('[role="dialog"]')
          ?.textContent?.includes("agent-v1") === true,
    )

    // Server advances to v2 before SSE/focus reaches client
    backend.messages.set(
      "msg-c2",
      makeMessage("msg-c2", {
        title: "冲突重试防覆盖未展示v2",
        summary: "agent-v2",
        read_status: "read",
        read_at: "2026-12-10T00:01:01Z",
        triaged_by: "agent",
        triaged_at: "2026-12-10T00:04:02Z",
      }),
    )

    // Clicking overwrite sends expected=v1 -> BFF rejects with 409 v2; unseen v2 MUST NOT be overwritten
    findButtonByText(container, "强制覆盖保存")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 4 &&
        container
          .querySelector('[role="dialog"]')
          ?.textContent?.includes("agent-v2") === true,
    )
    expect(backend.triageCalls[3]?.payload).toEqual({
      triage_status: "untriaged",
      summary: "first",
      expected: {
        triaged_at: "2026-12-10T00:04:01Z",
        triaged_by: "agent",
      },
    })
    expect(backend.messages.get("msg-c2")?.summary).toBe("agent-v2")
    expect(container.querySelector('[role="dialog"]')?.textContent).toContain(
      "服务端分拣状态已再次更新",
    )
    expect(findButtonByText(container, "强制覆盖保存")?.disabled).toBe(true)

    // User re-confirms v2 and overwrites with original "first"; in-flight "second" & read state survive
    const reconfirmBox = container.querySelector(
      '[role="dialog"] input[type="checkbox"]',
    ) as HTMLInputElement | null
    expect(reconfirmBox).not.toBeNull()
    reconfirmBox?.click()
    await waitForCondition(
      () => findButtonByText(container, "强制覆盖保存")?.disabled === false,
    )
    findButtonByText(container, "强制覆盖保存")?.click()
    await waitForCondition(
      () =>
        container.querySelector('[role="dialog"]') === null &&
        container.textContent?.includes(
          "先前提交已保存，当前仍有未保存更改",
        ) === true,
    )
    expect(backend.triageCalls[4]?.payload).toEqual({
      triage_status: "untriaged",
      summary: "first",
      expected: {
        triaged_at: "2026-12-10T00:04:02Z",
        triaged_by: "agent",
      },
    })
    expect(backend.messages.get("msg-c2")?.summary).toBe("first")
    expect(c2Summary.value).toBe("second")
    expect(findButtonByText(container, "标为未读")).not.toBeNull()

    // Saving preserved "second" uses the new baseline expected without 409
    const afterOverwrite = backend.messages.get("msg-c2")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 6 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[5]?.payload).toEqual({
      triage_status: "untriaged",
      summary: "second",
      expected: {
        triaged_at: afterOverwrite?.triaged_at ?? null,
        triaged_by: "human",
      },
    })
    expect(findButtonByText(container, "标为未读")).not.toBeNull()
  })

  it("recovers cleanly from initial and refresh detail GET 503 failures, supports re-clicking same item and retry, preserves drafts across delivery+inbox SSE, and prevents request races", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-e1", { title: "首载失败恢复", summary: "s-e1" }),
      makeMessage("msg-e2", { title: "竞态与草稿保留", summary: "s-e2" }),
    ])

    let e1GetCalls = 0
    let failE1 = true
    let e2Mode: "delay-503" | "fail-503" | "ok" = "delay-503"
    let delayedE2Error: Deferred<Response> | null = null
    let delayedE2RetryError: Deferred<Response> | null = null

    backend.setGetMessageHandler(async (messageId, helpers) => {
      if (messageId === "msg-e1") {
        e1GetCalls += 1
        if (failE1) {
          return jsonResponse(
            {
              error: {
                code: "gateway_unavailable",
                message: "PostPerch gateway is currently disconnected",
              },
            },
            503,
          )
        }
        return helpers.getDefaultResponse(messageId)
      }
      if (messageId === "msg-e2") {
        if (e2Mode === "delay-503") {
          const d = createDeferred<Response>()
          if (delayedE2Error === null) {
            delayedE2Error = d
          } else {
            delayedE2RetryError = d
          }
          return await d.promise
        }
        if (e2Mode === "fail-503") {
          return jsonResponse(
            {
              error: {
                code: "gateway_unavailable",
                message: "PostPerch gateway is currently disconnected",
              },
            },
            503,
          )
        }
      }
      return helpers.getDefaultResponse(messageId)
    })

    render(<App />, container)
    await waitForCondition(
      () =>
        findButtonByText(container, /首载失败恢复/) !== null &&
        findButtonByText(container, /竞态与草稿保留/) !== null,
    )

    // 1. Initial detail GET 503 -> shows clear error & retry (NOT stuck on 正在加载消息...)
    findButtonByText(container, /首载失败恢复/)?.click()
    await waitForCondition(
      () =>
        container.textContent?.includes("加载消息详情失败") === true &&
        findButtonByText(container, "重试") !== null,
    )
    expect(container.textContent).not.toContain("正在加载消息...")
    expect(e1GetCalls).toBe(1)

    // 2. Clicking the SAME failed list item fires a new GET and recovers when gateway returns
    failE1 = false
    findButtonByText(container, /首载失败恢复/)?.click()
    await waitForCondition(
      () =>
        e1GetCalls === 2 &&
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "s-e1",
    )
    expect(container.textContent).not.toContain("加载消息详情失败")

    // 3. Stale 503 from msg-e2 after switching back to msg-e1 MUST NOT overwrite msg-e1
    findButtonByText(container, /竞态与草稿保留/)?.click()
    await waitForCondition(() => delayedE2Error !== null)
    findButtonByText(container, /首载失败恢复/)?.click()
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "s-e1",
    )
    ;(delayedE2Error as Deferred<Response> | null)?.resolve(
      jsonResponse(
        { error: { code: "gateway_unavailable", message: "stale 503" } },
        503,
      ),
    )
    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(container.textContent).not.toContain("stale 503")
    expect(
      (container.querySelector("#triage-summary") as HTMLTextAreaElement).value,
    ).toBe("s-e1")

    // 4. Initial 503 on msg-e2 -> click 重试 (delayed 503) -> production delivery SSE ["inbox","deliveries"] succeeds first -> late 503 dropped
    e2Mode = "fail-503"
    findButtonByText(container, /竞态与草稿保留/)?.click()
    await waitForCondition(
      () =>
        container.textContent?.includes("加载消息详情失败") === true &&
        findButtonByText(container, "重试") !== null,
    )
    e2Mode = "delay-503"
    findButtonByText(container, "重试")?.click()
    await waitForCondition(() => delayedE2RetryError !== null)

    e2Mode = "ok"
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox", "deliveries"],
      seq: 5,
    })
    await waitForCondition(
      () =>
        (
          container.querySelector(
            "#triage-summary",
          ) as HTMLTextAreaElement | null
        )?.value === "s-e2",
    )
    ;(delayedE2RetryError as Deferred<Response> | null)?.resolve(
      jsonResponse(
        { error: { code: "gateway_unavailable", message: "late retry 503" } },
        503,
      ),
    )
    await new Promise((resolve) => setTimeout(resolve, 30))
    expect(container.textContent).not.toContain("late retry 503")
    expect(
      (container.querySelector("#triage-summary") as HTMLTextAreaElement).value,
    ).toBe("s-e2")

    // 5. Refresh 503 triggered by production delivery+inbox SSE preserves existing detail & unsaved draft, and retry recovers cleanly
    const e2Summary = container.querySelector(
      "#triage-summary",
    ) as HTMLTextAreaElement
    setControlValue(e2Summary, "unsaved-local-draft")
    await waitForCondition(
      () => container.textContent?.includes("有未保存更改") === true,
    )

    e2Mode = "fail-503"
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox", "deliveries"],
      seq: 6,
    })
    await waitForCondition(
      () =>
        container.textContent?.includes("刷新消息详情失败") === true &&
        findButtonByText(container, "重试") !== null,
    )
    expect(e2Summary.value).toBe("unsaved-local-draft")
    expect(container.textContent).toContain("有未保存更改")

    e2Mode = "ok"
    backend.deliveries.push({
      id: "del-e2-1",
      message_id: "msg-e2",
      target_id: "webhook-local",
      request_id: "req-e2-1",
      status: "delivered",
      claim_id: "claim-1",
      finalized_by: "sender",
      receipt: { ok: true },
      attempt_count: 1,
      max_attempts: 3,
      created_at: "2026-12-10T00:05:00Z",
      updated_at: "2026-12-10T00:05:00Z",
    })
    findButtonByText(container, "重试")?.click()
    await waitForCondition(
      () =>
        container.textContent?.includes("刷新消息详情失败") === false &&
        container.textContent?.includes("已送达") === true,
    )
    expect(e2Summary.value).toBe("unsaved-local-draft")
    expect(container.textContent).toContain("有未保存更改")
  })

  it("ignores stale dispatch refresh callbacks from an earlier unmounted message so current failed detail never gets stuck loading", async () => {
    const backend = createTriageMockBackend([
      makeMessage("msg-a", { title: "消息甲" }),
      makeMessage("msg-b", { title: "消息乙" }),
    ])
    const gets: string[] = []
    let failB = true
    backend.setGetMessageHandler((messageId, helpers) => {
      gets.push(messageId)
      if (messageId === "msg-b" && failB) {
        return jsonResponse(
          {
            error: {
              code: "gateway_unavailable",
              message: "PostPerch gateway is currently disconnected",
            },
          },
          503,
        )
      }
      return helpers.getDefaultResponse(messageId)
    })

    const delayedDispatch = createDeferred<Response>()
    let dispatchPosted = false
    backend.setPostDeliveryHandler(async () => {
      dispatchPosted = true
      return await delayedDispatch.promise
    })

    render(<App />, container)
    await waitForCondition(
      () =>
        findButtonByText(container, /消息甲/) !== null &&
        findButtonByText(container, /消息乙/) !== null,
    )

    // 1. Dispatch on msg-a (response delayed), navigate away to Deliveries (unmounts MessageDetail), return to Inbox
    findButtonByText(container, /消息甲/)?.click()
    await waitForCondition(
      () => findButtonByText(container, "分发到已选（1）") !== null,
    )
    findButtonByText(container, "分发到已选（1）")?.click()
    await waitForCondition(() => dispatchPosted)

    findButtonByText(container, /交付记录/)?.click()
    await waitForCondition(
      () => container.querySelector("#triage-summary") === null,
    )
    findButtonByText(container, "待分拣")?.click()
    await waitForCondition(() => findButtonByText(container, /消息乙/) !== null)

    // 2. Select msg-b (503), then receive ["inbox","deliveries"] SSE (503 again) -> still recoverable
    findButtonByText(container, /消息乙/)?.click()
    await waitForCondition(
      () =>
        gets.filter((id) => id === "msg-b").length === 1 &&
        findButtonByText(container, "重试") !== null,
    )
    MockEventSource.instances[0]?.emitEvent({
      type: "invalidate",
      scopes: ["inbox", "deliveries"],
      seq: 2,
    })
    await waitForCondition(
      () =>
        gets.filter((id) => id === "msg-b").length === 2 &&
        findButtonByText(container, "重试") !== null,
    )

    // 3. Stale dispatch success for msg-a arrives after msg-a's detail component unmounted
    delayedDispatch.resolve(
      jsonResponse({
        delivery: {
          id: "del-late-a",
          message_id: "msg-a",
          target_id: "webhook-local",
          request_id: "req-late-a",
          status: "pending",
          attempt_count: 0,
          max_attempts: 3,
          created_at: "2026-12-10T00:01:00Z",
          updated_at: "2026-12-10T00:01:00Z",
        },
        deduplicated: false,
      }),
    )
    await new Promise((resolve) => setTimeout(resolve, 40))

    // msg-b MUST remain in recoverable error state (NOT stuck on 正在加载消息...) and NOT trigger msg-a detail refresh
    expect(container.querySelector(".detail-pane")?.textContent).not.toContain(
      "正在加载消息...",
    )
    expect(findButtonByText(container, "重试")).not.toBeNull()

    // 4. Re-clicking msg-b fires the 3rd GET for msg-b and recovers cleanly
    failB = false
    findButtonByText(container, /消息乙/)?.click()
    await waitForCondition(
      () =>
        gets.filter((id) => id === "msg-b").length === 3 &&
        container.querySelector("#triage-summary") !== null,
    )
    expect(gets.filter((id) => id === "msg-b")).toHaveLength(3)
  })

  it("preserves in-flight edits when adopting latest from 409 modal across consecutive v2/v3 updates while adopting unedited fields and latest read state", async () => {
    const version = (n: number, overrides: Partial<Message> = {}): Message =>
      makeMessage("msg-adopt", {
        title: "连续更新采用保留在途编辑",
        triage_status: n === 0 ? "untriaged" : "triaged",
        summary: `server-${n}`,
        labels: n === 0 ? [] : [`tag-${n}`],
        triaged_by: "agent",
        triaged_at: `2026-12-10T00:03:0${n}Z`,
        ...overrides,
      })

    const backend = createTriageMockBackend([version(0)])
    const firstSaveDeferred = createDeferred<Response>()
    let attempt = 0
    backend.setTriageHandler(async (messageId, payload, helpers) => {
      attempt += 1
      if (attempt === 1) {
        return await firstSaveDeferred.promise.then(() =>
          helpers.applyTriage(messageId, payload),
        )
      }
      return helpers.applyTriage(messageId, payload)
    })

    render(<App />, container)
    await waitForCondition(
      () => findButtonByText(container, /连续更新采用保留在途编辑/) !== null,
    )
    findButtonByText(container, /连续更新采用保留在途编辑/)?.click()
    const summaryEl = () =>
      container.querySelector("#triage-summary") as HTMLTextAreaElement | null
    await waitForCondition(() => summaryEl()?.value === "server-0")
    const summaryInput = summaryEl()
    expect(summaryInput).not.toBeNull()
    if (summaryInput === null) {
      throw new Error("Expected summary textarea")
    }

    // Submit "first", edit summary in flight to "second" (leave status & labels unedited)
    setControlValue(summaryInput, "first")
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(() => backend.triageCalls.length === 1)
    setControlValue(summaryInput, "second")

    backend.messages.set("msg-adopt", version(1))
    firstSaveDeferred.resolve(new Response(null, { status: 200 }))
    await waitForCondition(
      () =>
        container
          .querySelector('[role="dialog"]')
          ?.textContent?.includes("server-1") === true,
    )

    // Consecutive v2 and v3 focus refreshes each require re-confirmation (checkbox resets)
    const reconfirmBox = () =>
      container.querySelector(
        '[role="dialog"] input[type="checkbox"]',
      ) as HTMLInputElement | null
    for (const n of [2, 3]) {
      backend.messages.set(
        "msg-adopt",
        version(
          n,
          n === 3
            ? { read_status: "read", read_at: "2026-12-10T00:03:09Z" }
            : {},
        ),
      )
      window.dispatchEvent(new Event("focus"))
      await waitForCondition(
        () =>
          container
            .querySelector('[role="dialog"]')
            ?.textContent?.includes(`server-${n}`) === true,
      )
      expect(reconfirmBox()?.checked).toBe(false)
      expect(findButtonByText(container, "强制覆盖保存")?.disabled).toBe(true)
      reconfirmBox()?.click()
      await waitForCondition(
        () => findButtonByText(container, "强制覆盖保存")?.disabled === false,
      )
    }

    // Adopt v3: preserves in-flight "second", adopts unedited status & labels & latest read state
    expect(summaryEl()?.value).toBe("second")
    findButtonByText(container, "采用服务端最新")?.click()
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') === null,
    )
    expect(summaryEl()?.value).toBe("second")
    expect(
      findTriageStatusRadio(container, "跟进中")?.getAttribute("aria-checked"),
    ).toBe("true")
    expect(
      [...container.querySelectorAll(".label-chip-list .label-chip-text")].map(
        (el) => el.textContent,
      ),
    ).toEqual(["tag-3"])
    expect(findButtonByText(container, "标为未读")).not.toBeNull()
    expect(container.textContent).toContain("有未保存更改")
    expect(container.textContent).toContain(
      "已采用服务端最新基线，未保存的本地更改已保留",
    )

    // Next save submits preserved "second" against v3's expected baseline without 409
    findButtonByText(container, "保存分拣")?.click()
    await waitForCondition(
      () =>
        backend.triageCalls.length === 2 &&
        container.textContent?.includes("分拣已保存") === true,
    )
    expect(backend.triageCalls[1]?.payload).toEqual({
      triage_status: "triaged",
      summary: "second",
      expected: {
        triaged_at: "2026-12-10T00:03:03Z",
        triaged_by: "agent",
      },
    })
    expect(backend.messages.get("msg-adopt")?.labels).toEqual(["tag-3"])
    expect(findButtonByText(container, "标为未读")).not.toBeNull()

    // Return-to-untriaged conflict with pre-existing unsaved draft (no post-submit edits) uses accurate copy
    const beforeReturnMsg = backend.messages.get("msg-adopt")
    expect(beforeReturnMsg).toBeDefined()
    if (beforeReturnMsg === undefined) {
      throw new Error("Expected saved triaged message")
    }
    setControlValue(summaryInput, "before-return")
    await waitForCondition(
      () => container.textContent?.includes("有未保存更改") === true,
    )
    backend.messages.set("msg-adopt", {
      ...beforeReturnMsg,
      summary: "server-4",
      triaged_by: "agent",
      triaged_at: "2026-12-10T00:03:04Z",
    })
    findButtonByText(container, "退回待分拣")?.click()
    await waitForCondition(
      () =>
        container
          .querySelector('[role="dialog"]')
          ?.textContent?.includes("server-4") === true,
    )
    findButtonByText(container, "采用服务端最新")?.click()
    await waitForCondition(
      () => container.querySelector('[role="dialog"]') === null,
    )
    expect(summaryEl()?.value).toBe("before-return")
    expect(container.textContent).toContain(
      "已采用服务端最新基线，未保存的本地更改已保留",
    )
    expect(container.textContent).not.toContain("原提交之后的本地编辑已保留")
  })
})
