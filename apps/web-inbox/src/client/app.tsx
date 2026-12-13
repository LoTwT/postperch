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
  type DeliveryIntent,
  type DispatchOutcome,
  executeDeliveryIntent,
  getBrowserStorage,
  type ReconcileAllResult,
  type ReconcileMessageResult,
  type RecoveredDeliveryRef,
} from "./dispatch.js"
import {
  hasReadFieldsChanged,
  hasTriageBaselineChanged,
  type MessageUpdateScope,
  mergeReadFields,
  mergeTriageFields,
} from "./format.js"
import {
  loadPendingDispatches,
  PENDING_DISPATCH_KEY_PREFIX,
  type PendingDispatchRecord,
  reconcilePendingDispatches,
  reconcilePendingDispatchesFromDeliveries,
} from "./pending-dispatches.js"
import { createRequestTracker } from "./request-guard.js"
import { isStrictlyOlderTriageSnapshot } from "./triage-draft.js"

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
  const [detailError, setDetailError] = useState<string | null>(null)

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
  const [recoveredDeliveries, setRecoveredDeliveries] = useState<
    RecoveredDeliveryRef[]
  >([])
  const [inFlightRequestIds, setInFlightRequestIds] = useState<
    ReadonlySet<string>
  >(() => new Set())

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
  const activeViewRef = useRef(activeView)
  activeViewRef.current = activeView
  const selectedMessageIdRef = useRef(selectedMessageId)
  selectedMessageIdRef.current = selectedMessageId
  const selectedMessageRef = useRef<Message | null>(selectedMessage)
  selectedMessageRef.current = selectedMessage
  const loadingDetailRef = useRef(loadingDetail)
  loadingDetailRef.current = loadingDetail
  const detailErrorRef = useRef<string | null>(detailError)
  detailErrorRef.current = detailError
  const triageWriteEpochRef = useRef(0)
  const readWriteEpochRef = useRef(0)
  const selectedDeliveryIdRef = useRef(selectedDeliveryId)
  selectedDeliveryIdRef.current = selectedDeliveryId
  const gatewayConnectedRef = useRef<boolean | null>(null)
  const reconcilingMessagesRef = useRef<Set<string>>(new Set())
  const inFlightRequestIdsRef = useRef<Set<string>>(new Set())

  const refreshPendingState = useCallback(() => {
    setPendingDispatches(loadPendingDispatches(getBrowserStorage()))
  }, [])

  const recordRecoveredDeliveries = useCallback(
    (matched: readonly Delivery[]) => {
      if (matched.length === 0) {
        return
      }
      setRecoveredDeliveries((prev) => {
        const byId = new Map(prev.map((d) => [d.id, d]))
        for (const item of matched) {
          byId.set(item.id, {
            id: item.id,
            message_id: item.message_id,
            target_id: item.target_id,
          })
        }
        return [...byId.values()]
      })
    },
    [],
  )

  const dismissRecoveredDelivery = useCallback((deliveryId: string) => {
    setRecoveredDeliveries((prev) => prev.filter((d) => d.id !== deliveryId))
  }, [])

  const executeTrackedDeliveryIntent = useCallback(
    async (
      intent: DeliveryIntent,
      options?: { createdAt?: string },
    ): Promise<DispatchOutcome> => {
      if (inFlightRequestIdsRef.current.has(intent.request_id)) {
        return { ok: false, duplicateInFlight: true }
      }
      inFlightRequestIdsRef.current.add(intent.request_id)
      setInFlightRequestIds(new Set(inFlightRequestIdsRef.current))
      try {
        return await executeDeliveryIntent(intent, {
          ...(options?.createdAt !== undefined
            ? { createdAt: options.createdAt }
            : {}),
          onPendingChanged: refreshPendingState,
        })
      } finally {
        inFlightRequestIdsRef.current.delete(intent.request_id)
        setInFlightRequestIds(new Set(inFlightRequestIdsRef.current))
      }
    },
    [refreshPendingState],
  )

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

  const applyDetailMessageFromRead = useCallback(
    (
      targetId: string,
      incoming: Message,
      startTriageEpoch: number,
      startReadEpoch: number,
      triggerPostWriteRefetch: () => void,
    ) => {
      const triageCrossed = startTriageEpoch !== triageWriteEpochRef.current
      const readCrossed = startReadEpoch !== readWriteEpochRef.current

      if (!triageCrossed && !readCrossed) {
        selectedMessageRef.current = incoming
        setSelectedMessage(incoming)
        return
      }

      const current = selectedMessageRef.current
      if (current === null || current.id !== targetId) {
        return
      }

      let nextSelected = current
      if (!triageCrossed && hasTriageBaselineChanged(nextSelected, incoming)) {
        nextSelected = mergeTriageFields(nextSelected, incoming)
      }
      if (!readCrossed && hasReadFieldsChanged(nextSelected, incoming)) {
        nextSelected = mergeReadFields(nextSelected, incoming)
      }
      if (nextSelected !== current) {
        selectedMessageRef.current = nextSelected
        setSelectedMessage(nextSelected)
      }

      const needsTriageRefetch =
        triageCrossed &&
        hasTriageBaselineChanged(nextSelected, incoming) &&
        !isStrictlyOlderTriageSnapshot(incoming, nextSelected)
      const needsReadRefetch =
        readCrossed && hasReadFieldsChanged(nextSelected, incoming)

      if (needsTriageRefetch || needsReadRefetch) {
        triggerPostWriteRefetch()
      }
    },
    [],
  )

  const updateLoadingDetail = useCallback((next: boolean) => {
    loadingDetailRef.current = next
    setLoadingDetail(next)
  }, [])

  const updateDetailError = useCallback((next: string | null) => {
    detailErrorRef.current = next
    setDetailError(next)
  }, [])

  const loadMessageDetail = useCallback(
    async (messageId: string) => {
      const runFetch = async (targetId: string): Promise<void> => {
        // Ignore stale refresh requests from unmounted detail components or earlier selections
        // before mutating the shared detail tracker, loading flag, or error state.
        if (selectedMessageIdRef.current !== targetId) {
          return
        }
        const token = messageDetailTrackerRef.current.begin(targetId)
        const startTriageEpoch = triageWriteEpochRef.current
        const startReadEpoch = readWriteEpochRef.current
        updateLoadingDetail(true)
        updateDetailError(null)
        try {
          const res = await fetchMessage(targetId)
          if (
            !messageDetailTrackerRef.current.isCurrent(
              token,
              selectedMessageIdRef.current ?? "",
            )
          ) {
            return
          }
          updateDetailError(null)
          setSelectedDeliveries(res.deliveries)
          recordSeenSources([res.message])
          recordSeenTargets(res.deliveries)
          const storage =
            typeof window !== "undefined" ? window.localStorage : undefined
          const reconciled = reconcilePendingDispatches(
            storage,
            targetId,
            res.deliveries,
          )
          setPendingDispatches(reconciled.allRemaining)
          recordRecoveredDeliveries(reconciled.matchedDeliveries)

          applyDetailMessageFromRead(
            targetId,
            res.message,
            startTriageEpoch,
            startReadEpoch,
            () => {
              void runFetch(targetId)
            },
          )
        } catch (error) {
          if (
            !messageDetailTrackerRef.current.isCurrent(
              token,
              selectedMessageIdRef.current ?? "",
            )
          ) {
            return
          }
          // Keep existing displayed data & drafts for the same message while surfacing a recoverable error.
          updateDetailError(
            error instanceof Error ? error.message : "加载消息详情失败",
          )
        } finally {
          if (
            messageDetailTrackerRef.current.isCurrent(
              token,
              selectedMessageIdRef.current ?? "",
            )
          ) {
            updateLoadingDetail(false)
          }
        }
      }

      await runFetch(messageId)
    },
    [
      applyDetailMessageFromRead,
      recordRecoveredDeliveries,
      recordSeenSources,
      recordSeenTargets,
      updateDetailError,
      updateLoadingDetail,
    ],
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
        const reconciled = reconcilePendingDispatchesFromDeliveries(
          getBrowserStorage(),
          res.deliveries,
        )
        if (reconciled.matchedRequestIds.length > 0) {
          setPendingDispatches(reconciled.allRemaining)
          recordRecoveredDeliveries(reconciled.matchedDeliveries)
        }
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
      recordRecoveredDeliveries,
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
        const reconciled = reconcilePendingDispatchesFromDeliveries(
          getBrowserStorage(),
          [res.delivery],
        )
        if (reconciled.matchedRequestIds.length > 0) {
          setPendingDispatches(reconciled.allRemaining)
          recordRecoveredDeliveries(reconciled.matchedDeliveries)
        }
      } catch {
        // Preserve current inspector data during transient disconnects.
      }
    },
    [recordRecoveredDeliveries, recordSeenTargets],
  )

  const reconcilePendingMessage = useCallback(
    async (messageId: string): Promise<ReconcileMessageResult> => {
      const detailToken =
        selectedMessageIdRef.current === messageId
          ? messageDetailTrackerRef.current.begin(messageId)
          : null
      const startTriageEpoch = triageWriteEpochRef.current
      const startReadEpoch = readWriteEpochRef.current
      try {
        const res = await fetchMessage(messageId)
        recordSeenSources([res.message])
        recordSeenTargets(res.deliveries)
        const reconciled = reconcilePendingDispatches(
          getBrowserStorage(),
          messageId,
          res.deliveries,
        )
        setPendingDispatches(reconciled.allRemaining)
        recordRecoveredDeliveries(reconciled.matchedDeliveries)

        if (
          detailToken !== null &&
          messageDetailTrackerRef.current.isCurrent(
            detailToken,
            selectedMessageIdRef.current ?? "",
          )
        ) {
          updateDetailError(null)
          setSelectedDeliveries(res.deliveries)
          applyDetailMessageFromRead(
            messageId,
            res.message,
            startTriageEpoch,
            startReadEpoch,
            () => {
              void loadMessageDetail(messageId)
            },
          )
        }

        if (
          reconciled.matchedRequestIds.length > 0 &&
          activeViewRef.current === "deliveries"
        ) {
          void loadDeliveriesPage()
          if (selectedDeliveryIdRef.current !== null) {
            void loadDeliveryInspector(selectedDeliveryIdRef.current)
          }
        }

        return {
          ok: true,
          matchedCount: reconciled.matchedRequestIds.length,
          matchedDeliveries: reconciled.matchedDeliveries,
        }
      } catch (error) {
        if (
          detailToken !== null &&
          messageDetailTrackerRef.current.isCurrent(
            detailToken,
            selectedMessageIdRef.current ?? "",
          )
        ) {
          updateDetailError(
            error instanceof Error ? error.message : "加载消息详情失败",
          )
        }
        return {
          ok: false,
          matchedCount: 0,
          matchedDeliveries: [],
          errorText: error instanceof Error ? error.message : "核对状态失败",
        }
      } finally {
        if (
          detailToken !== null &&
          messageDetailTrackerRef.current.isCurrent(
            detailToken,
            selectedMessageIdRef.current ?? "",
          )
        ) {
          updateLoadingDetail(false)
        }
      }
    },
    [
      applyDetailMessageFromRead,
      loadDeliveriesPage,
      loadDeliveryInspector,
      loadMessageDetail,
      recordRecoveredDeliveries,
      recordSeenSources,
      recordSeenTargets,
      updateDetailError,
      updateLoadingDetail,
    ],
  )

  const reconcileAllPendingMessages = useCallback(
    async (options?: {
      skipMessageId?: string | null
    }): Promise<ReconcileAllResult> => {
      const pending = loadPendingDispatches(getBrowserStorage())
      const uniqueMessageIds = [
        ...new Set(
          pending
            .map((record) => record.message_id)
            .filter(
              (id) =>
                id !== options?.skipMessageId &&
                !reconcilingMessagesRef.current.has(id),
            ),
        ),
      ]
      if (uniqueMessageIds.length === 0) {
        return {
          ok: true,
          matchedCount: 0,
          matchedDeliveries: [],
          failedCount: 0,
        }
      }

      let matchedCount = 0
      const matchedDeliveries: Delivery[] = []
      let failedCount = 0
      await Promise.all(
        uniqueMessageIds.map(async (messageId) => {
          reconcilingMessagesRef.current.add(messageId)
          try {
            const result = await reconcilePendingMessage(messageId)
            if (result.ok) {
              matchedCount += result.matchedCount
              matchedDeliveries.push(...result.matchedDeliveries)
            } else {
              failedCount += 1
            }
          } finally {
            reconcilingMessagesRef.current.delete(messageId)
          }
        }),
      )

      return {
        ok: failedCount === 0,
        matchedCount,
        matchedDeliveries,
        failedCount,
      }
    },
    [reconcilePendingMessage],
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
      if (
        selectedMessageRef.current !== null &&
        selectedMessageRef.current.id !== selectedMessageId
      ) {
        selectedMessageRef.current = null
      }
      setSelectedMessage((prev) =>
        prev !== null && prev.id === selectedMessageId ? prev : null,
      )
      setSelectedDeliveries((prev) =>
        prev.length > 0 && prev[0]?.message_id === selectedMessageId
          ? prev
          : [],
      )
      updateDetailError(null)
      void loadMessageDetail(selectedMessageId)
    } else {
      messageDetailTrackerRef.current.invalidate()
      selectedMessageRef.current = null
      setSelectedMessage(null)
      setSelectedDeliveries([])
      updateDetailError(null)
      updateLoadingDetail(false)
    }
  }, [
    selectedMessageId,
    loadMessageDetail,
    updateDetailError,
    updateLoadingDetail,
  ])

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
          void reconcileAllPendingMessages({
            skipMessageId: selectedMessageIdRef.current,
          })
        }
      })
      .catch(() => {
        setGatewayConnected(false)
        gatewayConnectedRef.current = false
      })
  }, [loadTargets, reconcileAllPendingMessages])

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
      void reconcileAllPendingMessages({ skipMessageId: selectedMessageId })
    } else {
      void loadDeliveriesPage()
      if (selectedDeliveryId !== null) {
        void loadDeliveryInspector(selectedDeliveryId)
      }
      void reconcileAllPendingMessages()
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
      void reconcileAllPendingMessages({
        skipMessageId: scopes.includes("inbox") ? selectedMessageId : null,
      })
    }
  }

  // Browser -> BFF SSE subscription & reconnect / focus / storage listeners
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
    const onStorage = (event: StorageEvent) => {
      if (
        event.key === null ||
        event.key.startsWith(PENDING_DISPATCH_KEY_PREFIX)
      ) {
        refreshPendingState()
      }
    }
    window.addEventListener("focus", onFocus)
    window.addEventListener("storage", onStorage)

    return () => {
      source.close()
      window.removeEventListener("focus", onFocus)
      window.removeEventListener("storage", onStorage)
    }
  }, [loadTargets, refreshPendingState])

  const handleMessageUpdated = useCallback(
    (updated: Message, scope: MessageUpdateScope = "full") => {
      const mergeForScope = (existing: Message): Message => {
        if (scope === "read") {
          return hasTriageBaselineChanged(existing, updated)
            ? mergeReadFields(existing, updated)
            : updated
        }
        if (scope === "triage") {
          return hasReadFieldsChanged(existing, updated)
            ? mergeTriageFields(existing, updated)
            : updated
        }
        return updated
      }

      if (selectedMessageIdRef.current === updated.id) {
        if (scope === "read") {
          readWriteEpochRef.current += 1
        } else if (scope === "triage") {
          triageWriteEpochRef.current += 1
        } else {
          readWriteEpochRef.current += 1
          triageWriteEpochRef.current += 1
        }
        const currentSelected = selectedMessageRef.current
        const nextSelected =
          currentSelected !== null && currentSelected.id === updated.id
            ? mergeForScope(currentSelected)
            : updated
        selectedMessageRef.current = nextSelected
        setSelectedMessage(nextSelected)
      }
      setMessages((prev) =>
        prev.map((item) =>
          item.id === updated.id ? mergeForScope(item) : item,
        ),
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

  const selectInboxMessage = useCallback(
    (messageId: string) => {
      setMobileShowDetail(true)
      if (selectedMessageIdRef.current === messageId) {
        if (
          !loadingDetailRef.current &&
          (selectedMessageRef.current?.id !== messageId ||
            detailErrorRef.current !== null)
        ) {
          void loadMessageDetail(messageId)
        }
        return
      }
      updateDetailError(null)
      setSelectedMessageId(messageId)
    },
    [loadMessageDetail, updateDetailError],
  )

  const handleOpenMessageFromDelivery = useCallback(
    (messageId: string) => {
      setActiveView("inbox")
      setMobileRailOpen(false)
      selectInboxMessage(messageId)
    },
    [selectInboxMessage],
  )

  const pendingForSelected =
    selectedMessageId === null
      ? []
      : pendingDispatches.filter((p) => p.message_id === selectedMessageId)

  const pendingForOtherMessages =
    selectedMessageId === null
      ? pendingDispatches
      : pendingDispatches.filter((p) => p.message_id !== selectedMessageId)

  const recoveredForSelected =
    selectedMessageId === null
      ? []
      : recoveredDeliveries.filter((d) => d.message_id === selectedMessageId)

  const recoveredForOtherMessages =
    selectedMessageId === null
      ? recoveredDeliveries
      : recoveredDeliveries.filter((d) => d.message_id !== selectedMessageId)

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
          pendingDispatchCount={pendingDispatches.length}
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
            otherPendingDispatches={pendingForOtherMessages}
            recoveredDeliveriesForSelected={recoveredForSelected}
            otherRecoveredDeliveries={recoveredForOtherMessages}
            inFlightRequestIds={inFlightRequestIds}
            configuredTargets={configuredTargets}
            gatewayConnected={gatewayConnected}
            loadingDetail={loadingDetail}
            detailError={detailError}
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
              void reconcileAllPendingMessages({
                skipMessageId: selectedMessageId,
              })
            }}
            onLoadMore={() => {
              if (messagesNextCursor !== null) {
                void loadMessagesPage(messagesNextCursor)
              }
            }}
            onSelectMessage={selectInboxMessage}
            onRefreshMessage={loadMessageDetail}
            onReconcilePendingMessage={reconcilePendingMessage}
            onReconcileAllPending={() =>
              reconcileAllPendingMessages({ skipMessageId: selectedMessageId })
            }
            onExecuteDeliveryIntent={executeTrackedDeliveryIntent}
            onDismissRecoveredDelivery={dismissRecoveredDelivery}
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
            pendingDispatches={pendingDispatches}
            recoveredDeliveries={recoveredDeliveries}
            inFlightRequestIds={inFlightRequestIds}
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
              void reconcileAllPendingMessages()
            }}
            onLoadMore={() => {
              if (deliveriesNextCursor !== null) {
                void loadDeliveriesPage(deliveriesNextCursor)
              }
            }}
            onSelectDelivery={setSelectedDeliveryId}
            onInspectDelivery={handleInspectDelivery}
            onOpenMessage={handleOpenMessageFromDelivery}
            onReconcilePendingMessage={reconcilePendingMessage}
            onReconcileAllPending={() => reconcileAllPendingMessages()}
            onExecuteDeliveryIntent={executeTrackedDeliveryIntent}
            onDismissRecoveredDelivery={dismissRecoveredDelivery}
            onPendingChanged={refreshPendingState}
          />
        )}
      </main>
    </div>
  )
}
