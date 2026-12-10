import type { Delivery, Message } from "../../shared/types.js"
import { formatTimestamp } from "../format.js"
import type { PendingDispatchRecord } from "../pending-dispatches.js"
import { MessageDetail } from "./MessageDetail.js"
import { INBOX_GROUPS, type InboxGroupId } from "./Rail.js"

export interface InboxViewProps {
  activeGroup: InboxGroupId
  unreadOnly: boolean
  sourceFilter: string
  labelFilter: string
  seenSources: readonly string[]
  messages: readonly Message[]
  nextCursor: string | null
  loadingList: boolean
  loadingMore: boolean
  listError: string | null
  selectedMessageId: string | null
  selectedMessage: Message | null
  selectedDeliveries: readonly Delivery[]
  pendingDispatchesForSelected: readonly PendingDispatchRecord[]
  configuredTargets: readonly string[]
  gatewayConnected: boolean
  loadingDetail: boolean
  mobileShowDetail: boolean
  onToggleUnreadOnly: () => void
  onChangeSourceFilter: (value: string) => void
  onChangeLabelFilter: (value: string) => void
  onRefreshList: () => void
  onLoadMore: () => void
  onSelectMessage: (messageId: string) => void
  onRefreshMessage: (messageId: string) => Promise<void>
  onMessageUpdated: (updated: Message) => void
  onPendingChanged: () => void
  onInspectDelivery: (deliveryId: string) => void
  onBackMobile: () => void
}

export function InboxView({
  activeGroup,
  unreadOnly,
  sourceFilter,
  labelFilter,
  seenSources,
  messages,
  nextCursor,
  loadingList,
  loadingMore,
  listError,
  selectedMessageId,
  selectedMessage,
  selectedDeliveries,
  pendingDispatchesForSelected,
  configuredTargets,
  gatewayConnected,
  loadingDetail,
  mobileShowDetail,
  onToggleUnreadOnly,
  onChangeSourceFilter,
  onChangeLabelFilter,
  onRefreshList,
  onLoadMore,
  onSelectMessage,
  onRefreshMessage,
  onMessageUpdated,
  onPendingChanged,
  onInspectDelivery,
  onBackMobile,
}: InboxViewProps) {
  const groupDef =
    INBOX_GROUPS.find((item) => item.id === activeGroup) ?? INBOX_GROUPS[0]

  return (
    <>
      <section
        class={`list-pane${mobileShowDetail ? " mobile-hidden" : ""}`}
        aria-label="消息列表"
      >
        <div class="list-header">
          <div class="list-header-top">
            <h1 class="pane-heading">{groupDef?.label ?? "收件箱"}</h1>
            <div class="detail-actions">
              <button
                type="button"
                class={`btn btn-sm${unreadOnly ? " btn-active" : ""}`}
                aria-pressed={unreadOnly}
                onClick={onToggleUnreadOnly}
              >
                仅未读
              </button>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                disabled={loadingList}
                onClick={onRefreshList}
              >
                刷新
              </button>
            </div>
          </div>

          <div class="filter-row">
            <input
              class="input input-compact"
              type="text"
              list="seen-sources-datalist"
              placeholder="来源 source_id"
              aria-label="按来源筛选"
              value={sourceFilter}
              onInput={(event) => {
                onChangeSourceFilter(
                  (event.currentTarget as HTMLInputElement).value,
                )
              }}
            />
            <datalist id="seen-sources-datalist">
              {seenSources.map((src) => (
                <option key={src} value={src} />
              ))}
            </datalist>

            <input
              class="input input-compact"
              type="text"
              placeholder="标签 label"
              aria-label="按标签筛选"
              value={labelFilter}
              onInput={(event) => {
                onChangeLabelFilter(
                  (event.currentTarget as HTMLInputElement).value,
                )
              }}
            />
          </div>
        </div>

        {listError !== null && (
          <div class="list-error-wrap">
            <div class="notice notice-danger">{listError}</div>
          </div>
        )}

        <div class="msg-list" role="list">
          {loadingList && messages.length === 0 ? (
            <div class="empty-state">加载中...</div>
          ) : messages.length === 0 ? (
            <div class="empty-state">当前分组暂无消息</div>
          ) : (
            messages.map((msg) => {
              const isSelected = msg.id === selectedMessageId
              const isRead = msg.read_status === "read"
              const preview = msg.summary ?? msg.content.slice(0, 120)
              return (
                <button
                  key={msg.id}
                  type="button"
                  role="listitem"
                  class={`msg-row${isSelected ? " selected" : ""}${isRead ? " read" : ""}`}
                  onClick={() => {
                    onSelectMessage(msg.id)
                  }}
                >
                  <div class="msg-head">
                    {isRead ? (
                      <span class="read-spacer" aria-hidden="true" />
                    ) : (
                      <span class="unread-dot" aria-label="未读" />
                    )}
                    <span class="msg-title">{msg.title}</span>
                    <span class="msg-time num">
                      {formatTimestamp(msg.received_at)}
                    </span>
                  </div>
                  <div class="msg-summary">{preview}</div>
                  <div class="msg-meta">
                    <span class="meta-text mono">{msg.source_id}</span>
                    {msg.triaged_by === "agent" && (
                      <span class="chip chip-agent">Agent</span>
                    )}
                    {msg.triaged_by === "human" && (
                      <span class="chip chip-human">人工</span>
                    )}
                    {msg.labels.slice(0, 2).map((lbl) => (
                      <span key={lbl} class="chip">
                        {lbl}
                      </span>
                    ))}
                  </div>
                </button>
              )
            })
          )}
        </div>

        <footer class="list-footer">
          <span class="meta-text num">已载入 {messages.length} 条</span>
          {nextCursor !== null && (
            <button
              type="button"
              class="btn btn-sm"
              disabled={loadingMore}
              onClick={onLoadMore}
            >
              {loadingMore ? "加载中..." : "加载更多"}
            </button>
          )}
        </footer>
      </section>

      <MessageDetail
        expectedMessageId={selectedMessageId}
        message={selectedMessage}
        deliveries={selectedDeliveries}
        pendingDispatches={pendingDispatchesForSelected}
        configuredTargets={configuredTargets}
        gatewayConnected={gatewayConnected}
        loading={loadingDetail}
        mobileHidden={!mobileShowDetail}
        onRefreshMessage={onRefreshMessage}
        onMessageUpdated={onMessageUpdated}
        onPendingChanged={onPendingChanged}
        onInspectDelivery={onInspectDelivery}
        onBackMobile={onBackMobile}
      />
    </>
  )
}
