import { useCallback, useEffect, useRef, useState } from "preact/hooks"
import type { Delivery, Message, SseEvent } from "../shared/types.js"
import {
  fetchDeliveries,
  fetchDelivery,
  fetchHealth,
  fetchMessage,
  fetchMessages,
  fetchTargets,
} from "./api.js"
import {
  DeliveriesView,
  type DeliveryStatusFilter,
} from "./components/DeliveriesView.js"
import { InboxView } from "./components/InboxView.js"
import {
  type AppView,
  INBOX_GROUPS,
  type InboxGroupId,
  Rail,
} from "./components/Rail.js"
import {
  loadPendingDispatches,
  type PendingDispatchRecord,
  reconcilePendingDispatches,
} from "./pending-dispatches.js"
import { createRequestTracker } from "./request-guard.js"

const PAGE_SIZE = 30

export function App() {
  const [activeView, setActiveView] = useState<AppView>("inbox")
  const [activeGroup, setActiveGroup] = useState<InboxGroupId>("untriaged")
  const [mobileRailOpen, setMobileRailOpen] = useState(false)
  const [mobileShowDetail, setMobileShowDetail] = useState(false)

  const [gatewayConnected, setGatewayConnected] = useState(true)
  const [configuredTargets, setConfiguredTargets] = useState<string[]>([])
  const [seenSources, setSeenSources] = useState<string[]>([])
  const [seenTargets, setSeenTargets] = useState<string[]>([])

  // Inbox state
  const [unreadOnly, setUnreadOnly] = useState(false)
  const [sourceFilter, setSourceFilter] = useState("")
  const [labelFilter, setLabelFilter] = useState("")
  const [messages, setMessages] = useState<Message[]>([])
  const [messagesNextCursor, setMessagesNextCursor] = useState<string | null>(
    null,
  )
  const [loadingMessages, setLoadingMessages] = useState(false)
  const [loadingMoreMessages, setLoadingMoreMessages] = useState(false)
  const [messagesError, setMessagesError] = useState<string | null>(null)

  const [selectedMessageId, setSelectedMessageId] = useState<string | null>(
    null,
  )
  const [selectedMessage, setSelectedMessage] = useState<Message | null>(null)
  const [selectedDeliveries, setSelectedDeliveries] = useState<Delivery[]>([])
  const [loadingDetail, setLoadingDetail] = useState(false)

  // Deliveries state
  const [deliveryStatusFilter, setDeliveryStatusFilter] =
    useState<DeliveryStatusFilter>("unknown")
  const [deliveryTargetFilter, setDeliveryTargetFilter] = useState("")
  const [deliveries, setDeliveries] = useState<Delivery[]>([])
  const [deliveriesNextCursor, setDeliveriesNextCursor] = useState<
    string | null
  >(null)
  const [loadingDeliveries, setLoadingDeliveries] = useState(false)
  const [loadingMoreDeliveries, setLoadingMoreDeliveries] = useState(false)
  const [deliveriesError, setDeliveriesError] = useState<string | null>(null)
  const [selectedDeliveryId, setSelectedDeliveryId] = useState<string | null>(
    null,
  )
  const [selectedDelivery, setSelectedDelivery] = useState<Delivery | null>(
    null,
  )

  const [pendingDispatches, setPendingDispatches] = useState<
    PendingDispatchRecord[]
  >(() =>
    loadPendingDispatches(
      typeof window !== "undefined" ? window.localStorage : undefined,
    ),
  )

  // Monotonic request trackers prevent stale responses from overwriting newer views/selections.
  const messagesTrackerRef = useRef(createRequestTracker<string>())
  const messageDetailTrackerRef = useRef(createRequestTracker<string>())
  const deliveriesTrackerRef = useRef(createRequestTracker<string>())
  const deliveryDetailTrackerRef = useRef(createRequestTracker<string>())

  const inboxFilterKey = JSON.stringify({
    activeGroup,
    unreadOnly,
    sourceFilter: sourceFilter.trim(),
    labelFilter: labelFilter.trim(),
  })
  const deliveriesFilterKey = JSON.stringify({
    deliveryStatusFilter,
    deliveryTargetFilter: deliveryTargetFilter.trim(),
  })

  const inboxFilterKeyRef = useRef(inboxFilterKey)
  inboxFilterKeyRef.current = inboxFilterKey
  const deliveriesFilterKeyRef = useRef(deliveriesFilterKey)
  deliveriesFilterKeyRef.current = deliveriesFilterKey
  const selectedMessageIdRef = useRef(selectedMessageId)
  selectedMessageIdRef.current = selectedMessageId
  const selectedDeliveryIdRef = useRef(selectedDeliveryId)
  selectedDeliveryIdRef.current = selectedDeliveryId
  const gatewayConnectedRef = useRef<boolean | null>(null)

  const refreshPendingState = useCallback(() => {
    setPendingDispatches(
      loadPendingDispatches(
        typeof window !== "undefined" ? window.localStorage : undefined,
      ),
    )
  }, [])

  const recordSeenSources = useCallback((items: readonly Message[]) => {
    if (items.length === 0) {
      return
    }
    setSeenSources((prev) => {
      const next = new Set(prev)
      for (const item of items) {
        next.add(item.source_id)
      }
      return next.size === prev.length ? prev : [...next]
    })
  }, [])

  const recordSeenTargets = useCallback((items: readonly Delivery[]) => {
    if (items.length === 0) {
      return
    }
    setSeenTargets((prev) => {
      const next = new Set(prev)
      for (const item of items) {
        next.add(item.target_id)
      }
      return next.size === prev.length ? prev : [...next]
    })
  }, [])

  const loadTargets = useCallback(async () => {
    try {
      const res = await fetchTargets()
      setConfiguredTargets(res.targets)
      setGatewayConnected(true)
    } catch {
      setConfiguredTargets([])
    }
  }, [])

  const loadMessagesPage = useCallback(
    async (cursor?: string) => {
      const groupDef =
        INBOX_GROUPS.find((item) => item.id === activeGroup) ?? INBOX_GROUPS[0]
      const isMore = cursor !== undefined
      const token = messagesTrackerRef.current.begin(inboxFilterKey)

      if (isMore) {
        setLoadingMoreMessages(true)
      } else {
        setLoadingMessages(true)
        setMessagesError(null)
      }
      try {
        const res = await fetchMessages({
          ...(groupDef !== undefined
            ? { triage_status: groupDef.triageStatus }
            : {}),
          ...(groupDef?.triagedBy !== undefined
            ? { triaged_by: groupDef.triagedBy }
            : {}),
          ...(unreadOnly ? { read_status: "unread" } : {}),
          ...(sourceFilter.trim().length > 0
            ? { source_id: sourceFilter.trim() }
            : {}),
          ...(labelFilter.trim().length > 0
            ? { label: labelFilter.trim() }
            : {}),
          limit: PAGE_SIZE,
          ...(cursor !== undefined ? { cursor } : {}),
        })
        if (
          !messagesTrackerRef.current.isCurrent(
            token,
            inboxFilterKeyRef.current,
          )
        ) {
          return
        }
        recordSeenSources(res.messages)
        setMessages((prev) =>
          isMore ? [...prev, ...res.messages] : res.messages,
        )
        setMessagesNextCursor(res.next_cursor)
      } catch (error) {
        if (
          !messagesTrackerRef.current.isCurrent(
            token,
            inboxFilterKeyRef.current,
          )
        ) {
          return
        }
        setMessagesError(
          error instanceof Error ? error.message : "加载消息失败",
        )
      } finally {
        if (
          messagesTrackerRef.current.isCurrent(token, inboxFilterKeyRef.current)
        ) {
          setLoadingMessages(false)
          setLoadingMoreMessages(false)
        }
      }
    },
    [
      activeGroup,
      unreadOnly,
      sourceFilter,
      labelFilter,
      inboxFilterKey,
      recordSeenSources,
    ],
  )

  const loadMessageDetail = useCallback(
    async (messageId: string) => {
      const token = messageDetailTrackerRef.current.begin(messageId)
      setLoadingDetail(true)
      try {
        const res = await fetchMessage(messageId)
        if (
          !messageDetailTrackerRef.current.isCurrent(
            token,
            selectedMessageIdRef.current ?? "",
          )
        ) {
          return
        }
        setSelectedMessage(res.message)
        setSelectedDeliveries(res.deliveries)
        recordSeenSources([res.message])
        recordSeenTargets(res.deliveries)
        const storage =
          typeof window !== "undefined" ? window.localStorage : undefined
        const reconciled = reconcilePendingDispatches(
          storage,
          messageId,
          res.deliveries,
        )
        setPendingDispatches(reconciled.allRemaining)
      } catch {
        // Keep existing displayed data for the same message during transient disconnects.
      } finally {
        if (
          messageDetailTrackerRef.current.isCurrent(
            token,
            selectedMessageIdRef.current ?? "",
          )
        ) {
          setLoadingDetail(false)
        }
      }
    },
    [recordSeenSources, recordSeenTargets],
  )

  const loadDeliveriesPage = useCallback(
    async (cursor?: string) => {
      const isMore = cursor !== undefined
      const token = deliveriesTrackerRef.current.begin(deliveriesFilterKey)
      if (isMore) {
        setLoadingMoreDeliveries(true)
      } else {
        setLoadingDeliveries(true)
        setDeliveriesError(null)
      }
      try {
        const res = await fetchDeliveries({
          ...(deliveryStatusFilter !== "all"
            ? { status: deliveryStatusFilter }
            : {}),
          ...(deliveryTargetFilter.trim().length > 0
            ? { target_id: deliveryTargetFilter.trim() }
            : {}),
          limit: PAGE_SIZE,
          ...(cursor !== undefined ? { cursor } : {}),
        })
        if (
          !deliveriesTrackerRef.current.isCurrent(
            token,
            deliveriesFilterKeyRef.current,
          )
        ) {
          return
        }
        recordSeenTargets(res.deliveries)
        setDeliveries((prev) =>
          isMore ? [...prev, ...res.deliveries] : res.deliveries,
        )
        setDeliveriesNextCursor(res.next_cursor)
      } catch (error) {
        if (
          !deliveriesTrackerRef.current.isCurrent(
            token,
            deliveriesFilterKeyRef.current,
          )
        ) {
          return
        }
        setDeliveriesError(
          error instanceof Error ? error.message : "加载交付记录失败",
        )
      } finally {
        if (
          deliveriesTrackerRef.current.isCurrent(
            token,
            deliveriesFilterKeyRef.current,
          )
        ) {
          setLoadingDeliveries(false)
          setLoadingMoreDeliveries(false)
        }
      }
    },
    [
      deliveryStatusFilter,
      deliveryTargetFilter,
      deliveriesFilterKey,
      recordSeenTargets,
    ],
  )

  const loadDeliveryInspector = useCallback(
    async (deliveryId: string) => {
      const token = deliveryDetailTrackerRef.current.begin(deliveryId)
      try {
        const res = await fetchDelivery(deliveryId)
        if (
          !deliveryDetailTrackerRef.current.isCurrent(
            token,
            selectedDeliveryIdRef.current ?? "",
          )
        ) {
          return
        }
        setSelectedDelivery(res.delivery)
        recordSeenTargets([res.delivery])
      } catch {
        // Preserve current inspector data during transient disconnects.
      }
    },
    [recordSeenTargets],
  )

  // Reset cursor and reload when inbox filters change
  useEffect(() => {
    if (activeView === "inbox") {
      setMessagesNextCursor(null)
      void loadMessagesPage()
    } else {
      messagesTrackerRef.current.invalidate()
    }
  }, [activeView, loadMessagesPage])

  // Load selected message details and clear mismatched detail immediately to block stale writes
  useEffect(() => {
    if (selectedMessageId !== null) {
      setSelectedMessage((prev) =>
        prev !== null && prev.id === selectedMessageId ? prev : null,
      )
      setSelectedDeliveries((prev) =>
        prev.length > 0 && prev[0]?.message_id === selectedMessageId
          ? prev
          : [],
      )
      void loadMessageDetail(selectedMessageId)
    } else {
      messageDetailTrackerRef.current.invalidate()
      setSelectedMessage(null)
      setSelectedDeliveries([])
      setLoadingDetail(false)
    }
  }, [selectedMessageId, loadMessageDetail])

  // Reset cursor and reload when deliveries filters change
  useEffect(() => {
    if (activeView === "deliveries") {
      setDeliveriesNextCursor(null)
      void loadDeliveriesPage()
    } else {
      deliveriesTrackerRef.current.invalidate()
    }
  }, [activeView, loadDeliveriesPage])

  useEffect(() => {
    if (selectedDeliveryId !== null) {
      setSelectedDelivery((prev) =>
        prev !== null && prev.id === selectedDeliveryId ? prev : null,
      )
      void loadDeliveryInspector(selectedDeliveryId)
    } else {
      deliveryDetailTrackerRef.current.invalidate()
      setSelectedDelivery(null)
    }
  }, [selectedDeliveryId, loadDeliveryInspector])

  // Initial health & targets check
  useEffect(() => {
    void fetchHealth()
      .then((health) => {
        setGatewayConnected(health.gateway_connected)
        gatewayConnectedRef.current = health.gateway_connected
        if (health.gateway_connected) {
          void loadTargets()
        }
      })
      .catch(() => {
        setGatewayConnected(false)
        gatewayConnectedRef.current = false
      })
  }, [loadTargets])

  // Keep latest callbacks in refs for SSE + window focus listeners
  const refreshAllRef = useRef<() => void>(() => {})
  const refreshScopesRef = useRef<
    (scopes: readonly ("inbox" | "deliveries")[]) => void
  >(() => {})

  refreshAllRef.current = () => {
    void loadTargets()
    if (activeView === "inbox") {
      void loadMessagesPage()
      if (selectedMessageId !== null) {
        void loadMessageDetail(selectedMessageId)
      }
    } else {
      void loadDeliveriesPage()
      if (selectedDeliveryId !== null) {
        void loadDeliveryInspector(selectedDeliveryId)
      }
    }
  }

  refreshScopesRef.current = (scopes) => {
    if (scopes.includes("inbox")) {
      if (activeView === "inbox") {
        void loadMessagesPage()
      }
      if (selectedMessageId !== null) {
        void loadMessageDetail(selectedMessageId)
      }
    }
    if (scopes.includes("deliveries")) {
      if (activeView === "deliveries") {
        void loadDeliveriesPage()
      }
      if (selectedDeliveryId !== null) {
        void loadDeliveryInspector(selectedDeliveryId)
      }
    }
  }

  // Browser -> BFF SSE subscription & reconnect / focus refresh
  useEffect(() => {
    let sawFirstOpen = false
    const source = new EventSource("/api/events")

    source.onopen = () => {
      if (sawFirstOpen) {
        refreshAllRef.current()
      }
      sawFirstOpen = true
    }

    source.onmessage = (event) => {
      try {
        const parsed = JSON.parse(event.data) as SseEvent
        if (parsed.type === "status") {
          const prevConnected = gatewayConnectedRef.current
          gatewayConnectedRef.current = parsed.connected
          setGatewayConnected(parsed.connected)
          if (parsed.connected) {
            if (prevConnected === false) {
              // Transitioned from offline to online (including first connect after offline startup).
              refreshAllRef.current()
            } else {
              void loadTargets()
            }
          } else {
            setConfiguredTargets([])
          }
        } else if (parsed.type === "invalidate") {
          refreshScopesRef.current(parsed.scopes)
        }
      } catch {
        // Ignore malformed SSE payloads.
      }
    }

    const onFocus = () => {
      refreshAllRef.current()
    }
    window.addEventListener("focus", onFocus)

    return () => {
      source.close()
      window.removeEventListener("focus", onFocus)
    }
  }, [loadTargets])

  const handleMessageUpdated = useCallback(
    (updated: Message) => {
      if (selectedMessageIdRef.current === updated.id) {
        setSelectedMessage(updated)
      }
      setMessages((prev) =>
        prev.map((item) => (item.id === updated.id ? updated : item)),
      )
      // Re-fetch current filtered list so items that no longer match the group/filter leave cleanly.
      void loadMessagesPage()
    },
    [loadMessagesPage],
  )

  const handleInspectDelivery = useCallback((deliveryId: string) => {
    setActiveView("deliveries")
    setDeliveryStatusFilter("all")
    setDeliveryTargetFilter("")
    setSelectedDeliveryId(deliveryId)
    setMobileRailOpen(false)
  }, [])

  const handleOpenMessageFromDelivery = useCallback((messageId: string) => {
    setActiveView("inbox")
    setSelectedMessageId(messageId)
    setMobileShowDetail(true)
    setMobileRailOpen(false)
  }, [])

  const pendingForSelected =
    selectedMessageId === null
      ? []
      : pendingDispatches.filter((p) => p.message_id === selectedMessageId)

  return (
    <div class="app-root">
      {!gatewayConnected && (
        <div class="global-offline-bar" role="alert">
          <span>PostPerch 网关当前离线，正在自动重连，已展示数据已保留。</span>
          <button
            type="button"
            class="btn btn-sm"
            onClick={() => {
              refreshAllRef.current()
            }}
          >
            立即重试
          </button>
        </div>
      )}

      <div class="mobile-nav-bar">
        <button
          type="button"
          class="btn btn-sm"
          onClick={() => {
            setMobileRailOpen((open) => !open)
          }}
        >
          {mobileRailOpen ? "关闭菜单" : "导航"}
        </button>
        <span class="brand-mark">
          <span class="brand-dot" aria-hidden="true" />
          <span>PostPerch</span>
        </span>
        <span class="meta-text">{gatewayConnected ? "已连接" : "离线"}</span>
      </div>

      <main
        class={`app-shell ${
          activeView === "inbox" ? "inbox-grid" : "deliveries-grid"
        }`}
      >
        <Rail
          activeView={activeView}
          activeGroup={activeGroup}
          gatewayConnected={gatewayConnected}
          mobileOpen={mobileRailOpen}
          onSelectInboxGroup={(group) => {
            setActiveView("inbox")
            setActiveGroup(group)
            setMobileShowDetail(false)
            setMobileRailOpen(false)
          }}
          onSelectDeliveries={() => {
            setActiveView("deliveries")
            setMobileRailOpen(false)
          }}
        />

        {activeView === "inbox" ? (
          <InboxView
            activeGroup={activeGroup}
            unreadOnly={unreadOnly}
            sourceFilter={sourceFilter}
            labelFilter={labelFilter}
            seenSources={seenSources}
            messages={messages}
            nextCursor={messagesNextCursor}
            loadingList={loadingMessages}
            loadingMore={loadingMoreMessages}
            listError={messagesError}
            selectedMessageId={selectedMessageId}
            selectedMessage={selectedMessage}
            selectedDeliveries={selectedDeliveries}
            pendingDispatchesForSelected={pendingForSelected}
            configuredTargets={configuredTargets}
            gatewayConnected={gatewayConnected}
            loadingDetail={loadingDetail}
            mobileShowDetail={mobileShowDetail}
            onToggleUnreadOnly={() => {
              setUnreadOnly((v) => !v)
            }}
            onChangeSourceFilter={setSourceFilter}
            onChangeLabelFilter={setLabelFilter}
            onRefreshList={() => {
              void loadMessagesPage()
              if (selectedMessageId !== null) {
                void loadMessageDetail(selectedMessageId)
              }
            }}
            onLoadMore={() => {
              if (messagesNextCursor !== null) {
                void loadMessagesPage(messagesNextCursor)
              }
            }}
            onSelectMessage={(id) => {
              setSelectedMessageId(id)
              setMobileShowDetail(true)
            }}
            onRefreshMessage={loadMessageDetail}
            onMessageUpdated={handleMessageUpdated}
            onPendingChanged={refreshPendingState}
            onInspectDelivery={handleInspectDelivery}
            onBackMobile={() => {
              setMobileShowDetail(false)
            }}
          />
        ) : (
          <DeliveriesView
            statusFilter={deliveryStatusFilter}
            targetFilter={deliveryTargetFilter}
            configuredTargets={configuredTargets}
            seenTargets={seenTargets}
            deliveries={deliveries}
            nextCursor={deliveriesNextCursor}
            loadingList={loadingDeliveries}
            loadingMore={loadingMoreDeliveries}
            listError={deliveriesError}
            selectedDeliveryId={selectedDeliveryId}
            selectedDelivery={selectedDelivery}
            gatewayConnected={gatewayConnected}
            onChangeStatusFilter={setDeliveryStatusFilter}
            onChangeTargetFilter={setDeliveryTargetFilter}
            onRefresh={() => {
              void loadDeliveriesPage()
              if (selectedDeliveryId !== null) {
                void loadDeliveryInspector(selectedDeliveryId)
              }
            }}
            onLoadMore={() => {
              if (deliveriesNextCursor !== null) {
                void loadDeliveriesPage(deliveriesNextCursor)
              }
            }}
            onSelectDelivery={setSelectedDeliveryId}
            onOpenMessage={handleOpenMessageFromDelivery}
            onPendingChanged={refreshPendingState}
          />
        )}
      </main>
    </div>
  )
}
