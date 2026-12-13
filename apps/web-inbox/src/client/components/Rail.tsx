export type InboxGroupId =
  | "untriaged"
  | "triaged"
  | "archived"
  | "dismissed"
  | "agent_dismissed"

export type AppView = "inbox" | "deliveries"

export interface InboxGroupDef {
  id: InboxGroupId
  label: string
  triageStatus: "untriaged" | "triaged" | "archived" | "dismissed"
  triagedBy?: "agent"
}

export const INBOX_GROUPS: readonly InboxGroupDef[] = [
  { id: "untriaged", label: "待分拣", triageStatus: "untriaged" },
  { id: "triaged", label: "跟进中", triageStatus: "triaged" },
  { id: "archived", label: "已归档", triageStatus: "archived" },
  { id: "dismissed", label: "已忽略", triageStatus: "dismissed" },
  {
    id: "agent_dismissed",
    label: "Agent 忽略",
    triageStatus: "dismissed",
    triagedBy: "agent",
  },
] as const

export interface RailProps {
  activeView: AppView
  activeGroup: InboxGroupId
  gatewayConnected: boolean
  pendingDispatchCount?: number
  mobileOpen: boolean
  onSelectInboxGroup: (group: InboxGroupId) => void
  onSelectDeliveries: () => void
}

export function Rail({
  activeView,
  activeGroup,
  gatewayConnected,
  pendingDispatchCount = 0,
  mobileOpen,
  onSelectInboxGroup,
  onSelectDeliveries,
}: RailProps) {
  return (
    <aside
      class={`rail${mobileOpen ? " mobile-open" : ""}`}
      aria-label="主导航"
    >
      <div class="brand-mark">
        <span class="brand-dot" aria-hidden="true" />
        <span>PostPerch</span>
      </div>

      <nav class="rail-group" aria-label="收件箱分组">
        <div class="rail-label">收件箱</div>
        {INBOX_GROUPS.map((group) => {
          const isActive = activeView === "inbox" && activeGroup === group.id
          return (
            <button
              key={group.id}
              type="button"
              class={`rail-item${isActive ? " active" : ""}`}
              aria-current={isActive ? "page" : undefined}
              onClick={() => {
                onSelectInboxGroup(group.id)
              }}
            >
              <span>{group.label}</span>
            </button>
          )
        })}
      </nav>

      <nav class="rail-group" aria-label="交付">
        <div class="rail-label">交付</div>
        <button
          type="button"
          class={`rail-item${activeView === "deliveries" ? " active" : ""}`}
          aria-current={activeView === "deliveries" ? "page" : undefined}
          onClick={onSelectDeliveries}
        >
          <span>交付记录</span>
          {pendingDispatchCount > 0 && (
            <span
              class="chip chip-warn num"
              aria-label={`${pendingDispatchCount} 条待核对外发`}
            >
              {pendingDispatchCount}
            </span>
          )}
        </button>
      </nav>

      <div class="rail-footer">
        <span
          class={`status-dot${gatewayConnected ? "" : " danger"}`}
          aria-hidden="true"
        />
        <span>{gatewayConnected ? "网关已连接" : "网关离线"}</span>
      </div>
    </aside>
  )
}
