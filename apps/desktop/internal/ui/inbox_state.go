package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	mygoui "github.com/egoist/mygo/ui"
)

const (
	defaultInboxPageLimit       = 50
	eventBusRefreshTimeout      = 5 * time.Second
	defaultInboxRetryBackoff    = 250 * time.Millisecond
	defaultInboxMaxRetryBackoff = 5 * time.Second
)

// ShellSection identifies the active top-level workspace section in the left rail.
// PR-4a owns SectionInbox; SectionDeliveries (PR-4b) and Settings sections (PR-4c)
// expose clean extension slots on MainViewOptions so subsequent PRs integrate cleanly.
type ShellSection string

const (
	SectionInbox       ShellSection = "inbox"
	SectionDeliveries  ShellSection = "deliveries"
	SectionPlugins     ShellSection = "plugins"
	SectionMCP         ShellSection = "mcp"
	SectionGeneral     ShellSection = "general"
	SectionDiagnostics ShellSection = "diagnostics"
)

// InboxGroup maps the 5 inbox navigation groups defined in docs/specs/desktop.md §6.2.
type InboxGroup string

const (
	GroupUntriaged      InboxGroup = "untriaged"
	GroupTriaged        InboxGroup = "triaged"
	GroupArchived       InboxGroup = "archived"
	GroupDismissed      InboxGroup = "dismissed"
	GroupAgentDismissed InboxGroup = "agent_dismissed"
)

type inboxGroupSpec struct {
	ID           InboxGroup
	Title        string
	TriageStatus domain.TriageStatus
	TriagedBy    *domain.TriageActor
}

var inboxGroupSpecs = []inboxGroupSpec{
	{
		ID:           GroupUntriaged,
		Title:        "待分拣",
		TriageStatus: domain.TriageStatusUntriaged,
	},
	{
		ID:           GroupTriaged,
		Title:        "跟进中",
		TriageStatus: domain.TriageStatusTriaged,
	},
	{
		ID:           GroupArchived,
		Title:        "已归档",
		TriageStatus: domain.TriageStatusArchived,
	},
	{
		ID:           GroupDismissed,
		Title:        "已忽略",
		TriageStatus: domain.TriageStatusDismissed,
	},
	{
		ID:           GroupAgentDismissed,
		Title:        "Agent 忽略",
		TriageStatus: domain.TriageStatusDismissed,
		TriagedBy:    domain.Ptr(domain.TriageActorAgent),
	},
}

func groupSpecByID(id InboxGroup) inboxGroupSpec {
	for _, g := range inboxGroupSpecs {
		if g.ID == id {
			return g
		}
	}
	return inboxGroupSpecs[0]
}

// ShellContext exposes shell-level services to extension views plugged in by PR-4b / PR-4c.
type ShellContext struct {
	AppService    *application.AppService
	ActiveSection *mygoui.Signal[ShellSection]
	MCPStatus     *mygoui.Signal[mcpserver.Status]
	Navigate      func(ShellSection)
}

// ShellNavigator bridges external native host actions (such as macOS menu bar tray clicks
// and main-thread tray menu rebuilds) to the active MyGo UI context safely across goroutines.
type ShellNavigator struct {
	mu          sync.Mutex
	pending     *ShellSection
	pendingPost []func()
	navigate    func(ShellSection)
	post        func(func())
}

func NewShellNavigator() *ShellNavigator {
	return &ShellNavigator{}
}

func (n *ShellNavigator) Navigate(sec ShellSection) {
	if n == nil {
		return
	}
	n.mu.Lock()
	fn := n.navigate
	if fn == nil {
		cp := sec
		n.pending = &cp
		n.mu.Unlock()
		return
	}
	n.mu.Unlock()
	fn(sec)
}

// Post schedules fn onto the attached MyGo UI main thread (or queues it until attach).
func (n *ShellNavigator) Post(fn func()) {
	if n == nil || fn == nil {
		return
	}
	n.mu.Lock()
	postFn := n.post
	if postFn == nil {
		n.pendingPost = append(n.pendingPost, fn)
		n.mu.Unlock()
		return
	}
	n.mu.Unlock()
	postFn(fn)
}

func (n *ShellNavigator) attach(postFn func(func()), navFn func(ShellSection)) func() {
	if n == nil || navFn == nil {
		return func() {}
	}
	n.mu.Lock()
	n.post = postFn
	n.navigate = navFn
	pending := n.pending
	n.pending = nil
	queued := n.pendingPost
	n.pendingPost = nil
	n.mu.Unlock()

	if postFn != nil {
		for _, fn := range queued {
			postFn(fn)
		}
	}
	if pending != nil {
		navFn(*pending)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			n.mu.Lock()
			n.navigate = nil
			n.post = nil
			n.pendingPost = nil
			n.mu.Unlock()
		})
	}
}

// MainViewOptions configures NewMainViewWithOptions, including injectable external URL
// opening, custom page size for testing pagination, and extension slots for PR-4b / PR-4c.
type MainViewOptions struct {
	OpenURL             func(rawURL string) error
	PickPluginFile      func() (string, error)
	WriteClipboard      func(text string) error
	Navigator           *ShellNavigator
	Startup             *StartupTracker
	OnInitialInboxReady func(loadedMessages int)
	PageLimit           int
	DeliveryPageLimit   int
	DeliveriesView      func(ctx *ShellContext)
	PluginsView         func(ctx *ShellContext)
	MCPSettingsView     func(ctx *ShellContext)
	GeneralSettingsView func(ctx *ShellContext)
	DiagnosticsView     func(ctx *ShellContext)

	// Internal hooks used by startup timing, dispatch persistence ordering, and fault-injection tests.
	afterSubscribe        func()
	afterInitialLoad      func()
	listMessages          func(ctx context.Context, in domain.MessageListInput) (domain.MessageListOutput, error)
	getMessage            func(ctx context.Context, messageID string) (domain.MessageGetOutput, error)
	inboxRefreshTimeout   time.Duration
	inboxRetryBackoff     time.Duration
	inboxMaxRetryBackoff  time.Duration
	beforeDeliveryCreate  func(pd domain.PendingDispatch) error
	deletePendingDispatch func(ctx context.Context, requestID string) error
}

type sourceOption struct {
	ID          string
	DisplayName string
	FromPlugin  bool
}

type inboxListState struct {
	messages   []domain.Message
	nextCursor *string
	errMsg     string
}

// TriageDraft holds unsaved per-message edits, isolated by message ID so switching
// messages or receiving background refreshes never loses or cross-contaminates drafts.
type TriageDraft struct {
	MessageID    string
	BaseRevision int64
	BaseStatus   domain.TriageStatus
	BaseSummary  *string
	BaseLabels   []string

	Status         domain.TriageStatus
	StatusDirty    bool
	StatusExplicit bool
	SummaryText    string
	SummaryDirty   bool
	Labels         []string
	LabelsDirty    bool

	// In-flight label editor inputs (R2: isolated per message & immune to background refreshes)
	NewLabelInput        string
	EditingLabelIndex    int
	EditingLabelOrig     string
	EditingLabelText     string
	EditingLabelOrphaned bool
	OrphanedLabelOrig    string
	OrphanedLabelText    string
}

func (d *TriageDraft) IsDirty() bool {
	if d == nil {
		return false
	}
	return d.StatusDirty || d.StatusExplicit || d.SummaryDirty || d.LabelsDirty
}

func (d *TriageDraft) HasInFlightLabelInput() bool {
	if d == nil {
		return false
	}
	return d.NewLabelInput != "" || d.EditingLabelIndex >= 0 || d.EditingLabelOrphaned
}

func (d *TriageDraft) HasPendingEdits() bool {
	if d == nil {
		return false
	}
	return d.IsDirty() || d.HasInFlightLabelInput()
}

// RebaseFromServer updates this draft's server baseline from fresh while preserving
// any fields the user actually dirtied and any in-flight label editor inputs (R1 / R2).
// Non-dirty fields synchronize to fresh so subsequent edits never resurrect stale values.
func (d *TriageDraft) RebaseFromServer(fresh domain.Message, adoptStatus bool) {
	if d == nil {
		return
	}
	d.BaseRevision = fresh.TriageRevision
	d.BaseStatus = fresh.TriageStatus
	d.BaseSummary = cloneStringPtr(fresh.Summary)
	d.BaseLabels = cloneStringSlice(fresh.Labels)

	if adoptStatus || (!d.StatusDirty && !d.StatusExplicit) {
		d.Status = fresh.TriageStatus
	}
	if adoptStatus {
		d.StatusExplicit = false
	}
	d.StatusDirty = (d.Status != d.BaseStatus)

	if !d.SummaryDirty {
		d.SummaryText = stringPtrValue(fresh.Summary)
	}
	d.SummaryDirty = (d.SummaryText != stringPtrValue(d.BaseSummary))

	if !d.LabelsDirty {
		d.Labels = cloneStringSlice(fresh.Labels)
		if d.EditingLabelIndex >= 0 {
			if d.EditingLabelIndex < len(d.Labels) && d.Labels[d.EditingLabelIndex] == d.EditingLabelOrig {
				// Target label stayed at the same index; keep inline editor open.
			} else if newIdx := slices.Index(d.Labels, d.EditingLabelOrig); newIdx >= 0 {
				// Target label moved to a new index; follow its identity safely.
				d.EditingLabelIndex = newIdx
			} else {
				// Server removed the exact label being edited: preserve the user's in-flight edit
				// in dedicated orphaned-label recovery state without EVER touching NewLabelInput (R2).
				d.EditingLabelOrphaned = true
				d.OrphanedLabelOrig = d.EditingLabelOrig
				d.OrphanedLabelText = d.EditingLabelText
				d.EditingLabelIndex = -1
				d.EditingLabelOrig = ""
				d.EditingLabelText = ""
			}
		}
	}
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
}

func (d *TriageDraft) Clone() *TriageDraft {
	if d == nil {
		return nil
	}
	cp := *d
	if d.BaseSummary != nil {
		v := *d.BaseSummary
		cp.BaseSummary = &v
	}
	cp.BaseLabels = cloneStringSlice(d.BaseLabels)
	cp.Labels = cloneStringSlice(d.Labels)
	return &cp
}

// TriageConflictState captures an atomic CAS triage_conflict response so the user can
// compare server-latest state against their local draft and either discard or retry
// using the displayed server revision (never unconditional overwrite).
type TriageConflictState struct {
	MessageID           string
	MessageTitle        string
	AttemptedInput      domain.MessageTriageInput
	QuickStatusOnly     bool
	ServerLatest        domain.Message
	LocalStatus         domain.TriageStatus
	LocalSummary        string
	LocalSummaryChanged bool
	LocalLabels         []string
	LocalLabelsChanged  bool
	ConflictCount       int
	ErrorHint           string
}

type detailState struct {
	loaded     bool
	message    domain.Message
	deliveries []domain.Delivery
	errMsg     string
}

// inboxController manages all reactive state and AppService interactions for the desktop shell.
// All mutations happen on the MyGo UI main thread (or are marshaled via uiCtx.Post).
type inboxController struct {
	svc       *application.AppService
	uiCtx     *mygoui.Context
	opts      MainViewOptions
	pageLimit int

	closed                atomic.Bool
	pendingReload         atomic.Bool
	inboxReloadQueued     atomic.Bool
	inboxReloadDirty      atomic.Bool
	pendingDeliveryReload atomic.Bool
	deliveryReloadQueued  atomic.Bool
	pendingPluginReload   atomic.Bool
	ready                 atomic.Bool
	initialInboxReadyOnce atomic.Bool

	inboxRetryMu       sync.Mutex
	inboxRetryCancel   func()
	inboxRetryAttempts int
	inboxRetryGen      uint64

	// Outbound dispatch, cross-restart pending_dispatches recovery, and Deliveries view controller
	deliveries *deliveriesController

	// PR-4c Plugins, External MCP, General Settings, and Runtime Diagnostics controllers
	plugins         *pluginsController
	mcpSettings     *mcpSettingsController
	generalSettings *generalSettingsController
	diagnostics     *diagnosticsController

	// Navigation & global status
	activeSection       *mygoui.Signal[ShellSection]
	mcpStatus           *mygoui.Signal[mcpserver.Status]
	pluginCount         *mygoui.Signal[int]
	sourcePluginCount   *mygoui.Signal[int]
	reapprovalCount     *mygoui.Signal[int]
	sourceOptions       *mygoui.Signal[[]sourceOption]
	cachedPluginSources []sourceOption
	knownLabels         *mygoui.Signal[[]string]

	// Inbox filters
	activeGroup       *mygoui.Signal[InboxGroup]
	unreadOnly        *mygoui.Signal[bool]
	sourceFilter      *mygoui.Signal[string]
	labelFilter       *mygoui.Signal[string]
	labelFilterInput  *mygoui.Signal[string]
	showLabelFilterUI *mygoui.Signal[bool]

	// List & keyset pagination
	listState   *mygoui.Signal[inboxListState]
	loadedPages int

	// Selected message & reader (bodyContent is kept in a dedicated string signal
	// so background metadata refreshes never disturb text selection or scroll position)
	selectedID   *mygoui.Signal[string]
	detail       *mygoui.Signal[detailState]
	bodyContent  *mygoui.Signal[string]
	serverLatest *mygoui.Signal[*domain.Message]

	// Per-message unsaved drafts (keyed by message ID)
	drafts map[string]*TriageDraft

	// Active editor signals for the currently selected message
	editorExpanded       *mygoui.Signal[bool]
	editorStatus         *mygoui.Signal[domain.TriageStatus]
	editorSummary        *mygoui.Signal[string]
	editorLabels         *mygoui.Signal[[]string]
	editorDirty          *mygoui.Signal[bool]
	editorSummaryDirty   *mygoui.Signal[bool]
	editorLabelsDirty    *mygoui.Signal[bool]
	newLabelInput        *mygoui.Signal[string]
	labelError           *mygoui.Signal[string]
	editingLabelIndex    *mygoui.Signal[int]
	editingLabelText     *mygoui.Signal[string]
	editingLabelOrphaned *mygoui.Signal[bool]
	orphanedLabelOrig    *mygoui.Signal[string]
	orphanedLabelText    *mygoui.Signal[string]
	actionFeedback       *mygoui.Signal[string]
	actionError          *mygoui.Signal[string]
	serverUpdateNotice   *mygoui.Signal[string]

	// Atomic CAS conflict modal
	conflictOpen  *mygoui.Signal[bool]
	conflictState *mygoui.Signal[*TriageConflictState]

	// Element references & scroll tracking (F1 / F4 / R5)
	summaryFieldRef     mygoui.Element
	pendingSummaryFocus bool
	bodyScroll          *mygoui.ScrollState
	triageScroll        *mygoui.ScrollState
}

func newInboxController(svc *application.AppService, uiCtx *mygoui.Context, opts MainViewOptions) *inboxController {
	limit := opts.PageLimit
	if limit < domain.MinListLimit || limit > domain.MaxListLimit {
		limit = defaultInboxPageLimit
	}
	c := &inboxController{
		svc:         svc,
		uiCtx:       uiCtx,
		opts:        opts,
		pageLimit:   limit,
		loadedPages: 1,
		drafts:      make(map[string]*TriageDraft),
	}
	c.deliveries = newDeliveriesController(svc, c, opts)
	c.plugins = newPluginsController(svc, c, opts)
	c.mcpSettings = newMCPSettingsController(svc, c, opts)
	c.generalSettings = newGeneralSettingsController(svc, c)
	c.diagnostics = newDiagnosticsController(svc, c)
	return c
}

func (c *inboxController) init() {
	// Subscribe BEFORE initial SQLite query so no post-commit event in the gap is lost.
	unsubInbox := c.svc.EventBus().Subscribe(domain.ResourceURIInbox, func(_ string) {
		if c.closed.Load() {
			return
		}
		if !c.ready.Load() {
			c.pendingReload.Store(true)
			if !c.ready.Load() {
				return
			}
			if !c.pendingReload.Swap(false) {
				return
			}
		}
		c.scheduleInboxEventBusRefresh()
	})
	unsubDeliveryEvents := c.svc.EventBus().SubscribeEvents(func(events []domain.DomainEvent) {
		if c.closed.Load() {
			return
		}
		hasDelivery := false
		for _, ev := range events {
			if domain.IsDeliveryEvent(ev.Type) {
				hasDelivery = true
				break
			}
		}
		if !hasDelivery {
			return
		}
		if !c.ready.Load() {
			c.pendingDeliveryReload.Store(true)
			if !c.ready.Load() {
				return
			}
			if !c.pendingDeliveryReload.Swap(false) {
				return
			}
		}
		if c.deliveryReloadQueued.CompareAndSwap(false, true) {
			c.uiCtx.Post(c.handleDeliveryEventBusUpdate)
		}
	})
	unsubMCP := c.svc.OnMCPStatusChange(func(_ mcpserver.Status) {
		if c.closed.Load() {
			return
		}
		c.uiCtx.Post(func() {
			if c.closed.Load() || !c.ready.Load() {
				return
			}
			// R7: Read authoritative latest MCPStatus on the UI thread rather than writing
			// an asynchronously captured snapshot that may arrive out-of-order under concurrency.
			latest := c.svc.MCPStatus()
			c.mcpStatus.Set(latest)
		})
	})
	unsubPluginState := c.svc.OnPluginStateChange(func() {
		if c.closed.Load() {
			return
		}
		if !c.ready.Load() {
			c.pendingPluginReload.Store(true)
			if !c.ready.Load() {
				return
			}
			if !c.pendingPluginReload.Swap(false) {
				return
			}
		}
		if c.plugins != nil {
			c.plugins.scheduleRefreshFromEvent()
		}
	})
	mygoui.OnCleanup(func() {
		c.Close()
		unsubInbox()
		unsubDeliveryEvents()
		unsubMCP()
		unsubPluginState()
	})

	if c.opts.afterSubscribe != nil {
		c.opts.afterSubscribe()
	}

	initialList := c.queryListPages(GroupUntriaged, false, "", "", 1)
	initialSources, initialPluginSources, initialPluginCount, initialSourceCount, initialReapprovalCount := c.loadSourcesAndPluginCountCtx(context.Background(), initialList.messages)
	c.cachedPluginSources = initialPluginSources
	initialLabels := collectKnownLabels(initialList.messages, nil)

	if c.opts.afterInitialLoad != nil {
		c.opts.afterInitialLoad()
	}

	c.activeSection = mygoui.NewSignal(SectionInbox)
	c.mcpStatus = mygoui.NewSignalFunc(c.svc.MCPStatus(), mcpStatusEqual)
	c.pluginCount = mygoui.NewSignal(initialPluginCount)
	c.sourcePluginCount = mygoui.NewSignal(initialSourceCount)
	c.reapprovalCount = mygoui.NewSignal(initialReapprovalCount)
	c.sourceOptions = mygoui.NewSignalFunc(initialSources, sourceOptionsEqual)
	c.knownLabels = mygoui.NewSignalFunc(initialLabels, slices.Equal[[]string])

	c.activeGroup = mygoui.NewSignal(GroupUntriaged)
	c.unreadOnly = mygoui.NewSignal(false)
	c.sourceFilter = mygoui.NewSignal("")
	c.labelFilter = mygoui.NewSignal("")
	c.labelFilterInput = mygoui.NewSignal("")
	c.showLabelFilterUI = mygoui.NewSignal(false)

	c.listState = mygoui.NewSignalFunc(initialList, inboxListStateEqual)

	c.selectedID = mygoui.NewSignal("")
	c.detail = mygoui.NewSignalFunc(detailState{}, detailStateEqual)
	c.bodyContent = mygoui.NewSignal("")
	c.serverLatest = mygoui.NewSignalFunc[*domain.Message](nil, messagePtrEqual)

	c.editorExpanded = mygoui.NewSignal(true)
	c.editorStatus = mygoui.NewSignal(domain.TriageStatusUntriaged)
	c.editorSummary = mygoui.NewSignal("")
	c.editorLabels = mygoui.NewSignalFunc([]string{}, slices.Equal[[]string])
	c.editorDirty = mygoui.NewSignal(false)
	c.editorSummaryDirty = mygoui.NewSignal(false)
	c.editorLabelsDirty = mygoui.NewSignal(false)
	c.newLabelInput = mygoui.NewSignal("")
	c.labelError = mygoui.NewSignal("")
	c.editingLabelIndex = mygoui.NewSignal(-1)
	c.editingLabelText = mygoui.NewSignal("")
	c.editingLabelOrphaned = mygoui.NewSignal(false)
	c.orphanedLabelOrig = mygoui.NewSignal("")
	c.orphanedLabelText = mygoui.NewSignal("")
	c.actionFeedback = mygoui.NewSignal("")
	c.actionError = mygoui.NewSignal("")
	c.serverUpdateNotice = mygoui.NewSignal("")

	c.conflictOpen = mygoui.NewSignal(false)
	c.conflictState = mygoui.NewSignalFunc[*TriageConflictState](nil, conflictStateEqual)
	c.bodyScroll = mygoui.NewScrollState()
	c.triageScroll = mygoui.NewScrollState()

	c.deliveries.init()
	c.plugins.init()
	c.mcpSettings.init()
	c.generalSettings.init()
	c.diagnostics.init()

	if c.opts.Navigator != nil {
		detachNav := c.opts.Navigator.attach(
			func(fn func()) {
				if c.closed.Load() || fn == nil {
					return
				}
				c.uiCtx.Post(func() {
					if c.closed.Load() {
						return
					}
					fn()
				})
			},
			func(sec ShellSection) {
				if c.closed.Load() {
					return
				}
				c.uiCtx.Post(func() {
					if c.closed.Load() {
						return
					}
					c.NavigateToSection(sec)
				})
			},
		)
		mygoui.OnCleanup(detachNav)
	}

	c.ready.Store(true)
	c.notifyInitialInboxReady(initialList)
	if c.pendingReload.Swap(false) {
		c.scheduleInboxEventBusRefresh()
	}
	if c.pendingPluginReload.Swap(false) && c.plugins != nil {
		c.plugins.scheduleRefreshFromEvent()
	}
	if c.pendingDeliveryReload.Swap(false) {
		if c.deliveryReloadQueued.CompareAndSwap(false, true) {
			c.uiCtx.Post(c.handleDeliveryEventBusUpdate)
		}
	}
}

func (c *inboxController) shellContext() *ShellContext {
	return &ShellContext{
		AppService:    c.svc,
		ActiveSection: c.activeSection,
		MCPStatus:     c.mcpStatus,
		Navigate:      c.NavigateToSection,
	}
}

func (c *inboxController) showDeliveriesUI() bool {
	if c.opts.DeliveriesView != nil {
		return true
	}
	return c.deliveries != nil && c.deliveries.showDeliveriesUI != nil && c.deliveries.showDeliveriesUI.Get()
}

func (c *inboxController) showDeliveriesUIPeek() bool {
	if c.opts.DeliveriesView != nil {
		return true
	}
	return c.deliveries != nil && c.deliveries.showDeliveriesUI != nil && c.deliveries.showDeliveriesUI.Peek()
}

func (c *inboxController) NavigateToSection(sec ShellSection) {
	if sec == SectionDeliveries && c.opts.DeliveriesView == nil {
		if c.deliveries != nil {
			c.deliveries.refreshTargetCatalog()
		}
		if !c.showDeliveriesUIPeek() {
			sec = SectionInbox
		}
	}
	prev := c.activeSection.Peek()
	if c.mcpSettings != nil && sec != SectionMCP {
		c.mcpSettings.HideToken()
	}
	if c.generalSettings != nil && prev == SectionGeneral && sec != SectionGeneral {
		c.generalSettings.RefreshNetworkSettings()
	}
	c.activeSection.Set(sec)
	switch sec {
	case SectionDeliveries:
		if c.deliveries != nil {
			c.deliveries.ReconcilePendingDispatches()
		}
	case SectionPlugins:
		if c.plugins != nil {
			c.plugins.Refresh(false)
		}
	case SectionGeneral:
		if c.generalSettings != nil {
			c.generalSettings.RefreshAutostartStatus(false)
			c.generalSettings.RefreshNetworkSettings()
		}
	case SectionDiagnostics:
		if c.diagnostics != nil {
			c.diagnostics.Refresh()
		}
	}
}

func (c *inboxController) writeClipboardText(text string) error {
	if c.opts.WriteClipboard != nil {
		return c.opts.WriteClipboard(text)
	}
	c.uiCtx.Clipboard().SetText(text)
	return nil
}

func (c *inboxController) buildListInput(group InboxGroup, unreadOnly bool, sourceID, label string, cursor *string) domain.MessageListInput {
	spec := groupSpecByID(group)
	in := domain.MessageListInput{
		TriageStatus: domain.Ptr(spec.TriageStatus),
		TriagedBy:    spec.TriagedBy,
		Limit:        domain.Ptr(c.pageLimit),
		Cursor:       cursor,
	}
	if unreadOnly {
		in.ReadStatus = domain.Ptr(domain.ReadStatusUnread)
	}
	if sourceID != "" {
		in.SourceID = domain.Ptr(sourceID)
	}
	if label != "" {
		// Exact lossless label filter — never trim.
		in.Label = domain.Ptr(label)
	}
	return in
}

func (c *inboxController) queryListPages(group InboxGroup, unreadOnly bool, sourceID, label string, pages int) inboxListState {
	return c.queryListPagesCtx(context.Background(), group, unreadOnly, sourceID, label, pages)
}

func (c *inboxController) queryListPagesCtx(ctx context.Context, group InboxGroup, unreadOnly bool, sourceID, label string, pages int) inboxListState {
	if pages < 1 {
		pages = 1
	}
	var (
		all        []domain.Message
		seen       = make(map[string]struct{})
		cursor     *string
		nextCursor *string
	)
	listFn := c.svc.ListMessages
	if c.opts.listMessages != nil {
		listFn = c.opts.listMessages
	}
	for page := 0; page < pages; page++ {
		out, err := listFn(ctx, c.buildListInput(group, unreadOnly, sourceID, label, cursor))
		if err != nil {
			return inboxListState{
				errMsg: "读取收件箱失败：" + err.Error(),
			}
		}
		for _, m := range out.Messages {
			if _, ok := seen[m.ID]; !ok {
				seen[m.ID] = struct{}{}
				all = append(all, m)
			}
		}
		nextCursor = out.NextCursor
		if nextCursor == nil {
			break
		}
		cursor = nextCursor
	}
	return inboxListState{
		messages:   all,
		nextCursor: nextCursor,
	}
}

func (c *inboxController) loadSourcesAndPluginCountCtx(ctx context.Context, msgs []domain.Message) ([]sourceOption, []sourceOption, int, int, int) {
	var pluginSources []sourceOption
	var pluginCount int
	var sourcePluginCount int
	var reapprovalCount int
	if allPlugins, err := c.svc.ListPlugins(ctx, nil); err == nil {
		pluginCount = len(allPlugins)
		for _, inst := range allPlugins {
			if inst.Status == domain.PluginStatusReapprovalRequired {
				reapprovalCount++
			}
			if inst.Kind == domain.PluginKindSource {
				sourcePluginCount++
			}
			if inst.Kind == domain.PluginKindSource && inst.Enabled {
				name := inst.DisplayName
				if strings.TrimSpace(name) == "" {
					name = inst.InstanceID
				}
				pluginSources = append(pluginSources, sourceOption{
					ID:          inst.InstanceID,
					DisplayName: name,
					FromPlugin:  true,
				})
			}
		}
	}
	return c.buildSourceOptions(pluginSources, msgs), pluginSources, pluginCount, sourcePluginCount, reapprovalCount
}

func (c *inboxController) buildSourceOptions(pluginSources []sourceOption, msgs []domain.Message) []sourceOption {
	seen := make(map[string]sourceOption, len(pluginSources)+len(msgs)+1)
	for _, opt := range pluginSources {
		seen[opt.ID] = opt
	}
	for _, m := range msgs {
		if m.SourceID == "" {
			continue
		}
		if _, ok := seen[m.SourceID]; !ok {
			seen[m.SourceID] = sourceOption{
				ID:          m.SourceID,
				DisplayName: m.SourceID,
				FromPlugin:  false,
			}
		}
	}
	if cur := c.sourceFilter; cur != nil {
		if active := cur.Peek(); active != "" {
			if _, ok := seen[active]; !ok {
				seen[active] = sourceOption{
					ID:          active,
					DisplayName: active,
				}
			}
		}
	}
	out := make([]sourceOption, 0, len(seen))
	for _, opt := range seen {
		out = append(out, opt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FromPlugin != out[j].FromPlugin {
			return out[i].FromPlugin
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (c *inboxController) notifyInitialInboxReady(state inboxListState) {
	if c.opts.OnInitialInboxReady == nil || state.errMsg != "" {
		return
	}
	if !c.initialInboxReadyOnce.CompareAndSwap(false, true) {
		return
	}
	loadedCount := len(state.messages)
	cb := c.opts.OnInitialInboxReady
	c.uiCtx.Post(func() {
		if c.closed.Load() {
			return
		}
		cb(loadedCount)
	})
}

func (c *inboxController) reloadListResetPagination() {
	c.loadedPages = 1
	next := c.queryListPages(
		c.activeGroup.Peek(),
		c.unreadOnly.Peek(),
		c.sourceFilter.Peek(),
		c.labelFilter.Peek(),
		1,
	)
	c.listState.Set(next)
	c.syncDerivedCatalogs(next.messages)
	c.notifyInitialInboxReady(next)
}

func (c *inboxController) syncDerivedCatalogs(msgs []domain.Message) {
	ctx, cancel := context.WithTimeout(context.Background(), eventBusRefreshTimeout)
	defer cancel()
	sources, pluginSources, pCount, srcCount, reappCount := c.loadSourcesAndPluginCountCtx(ctx, msgs)
	c.cachedPluginSources = pluginSources
	c.pluginCount.Set(pCount)
	c.sourcePluginCount.Set(srcCount)
	c.reapprovalCount.Set(reappCount)
	c.sourceOptions.Set(sources)

	var detailMsg *domain.Message
	if det := c.detail.Peek(); det.loaded {
		m := det.message
		detailMsg = &m
	}
	c.knownLabels.Set(collectKnownLabels(msgs, detailMsg))
}

// syncMessageDerivedCatalogs updates message-derived source options and known labels using
// the cached plugin source catalog without redundantly querying ListPlugins on inbox bursts.
func (c *inboxController) syncMessageDerivedCatalogs(msgs []domain.Message) {
	c.sourceOptions.Set(c.buildSourceOptions(c.cachedPluginSources, msgs))

	var detailMsg *domain.Message
	if det := c.detail.Peek(); det.loaded {
		m := det.message
		detailMsg = &m
	}
	c.knownLabels.Set(collectKnownLabels(msgs, detailMsg))
}

// Close marks the inbox controller closed and cancels any pending background retry timer.
func (c *inboxController) Close() {
	c.closed.Store(true)
	c.stopInboxRetryTimer()
}

func (c *inboxController) stopInboxRetryTimer() {
	c.inboxRetryMu.Lock()
	cancel := c.inboxRetryCancel
	c.inboxRetryCancel = nil
	c.inboxRetryAttempts = 0
	c.inboxRetryGen++
	c.inboxRetryMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *inboxController) computeInboxRetryDelay(attempt int) time.Duration {
	base := c.opts.inboxRetryBackoff
	if base <= 0 {
		base = defaultInboxRetryBackoff
	}
	maxDelay := c.opts.inboxMaxRetryBackoff
	if maxDelay <= 0 {
		maxDelay = defaultInboxMaxRetryBackoff
	}
	if maxDelay < base {
		maxDelay = base
	}
	delay := base
	for i := 1; i < attempt; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

func (c *inboxController) scheduleInboxRetryTimer() {
	c.inboxRetryMu.Lock()
	prevCancel := c.inboxRetryCancel
	c.inboxRetryCancel = nil
	if c.closed.Load() {
		c.inboxRetryGen++
		c.inboxRetryMu.Unlock()
		if prevCancel != nil {
			prevCancel()
		}
		return
	}
	c.inboxRetryAttempts++
	c.inboxRetryGen++
	gen := c.inboxRetryGen
	delay := c.computeInboxRetryDelay(c.inboxRetryAttempts)
	cancelFn := c.uiCtx.After(delay, func() {
		c.inboxRetryMu.Lock()
		if c.closed.Load() || c.inboxRetryGen != gen {
			c.inboxRetryMu.Unlock()
			return
		}
		c.inboxRetryCancel = nil
		c.inboxRetryMu.Unlock()
		c.scheduleInboxEventBusRefresh()
	})
	c.inboxRetryCancel = cancelFn
	c.inboxRetryMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

// scheduleInboxEventBusRefresh coalesces bursty postperch://inbox notifications onto the UI
// thread using an atomic dirty + queued CAS handoff so bursts collapse into minimal refreshes
// while strictly guaranteeing the last-arriving committed state is never missed.
func (c *inboxController) scheduleInboxEventBusRefresh() {
	if c.closed.Load() {
		return
	}
	c.inboxReloadDirty.Store(true)
	if c.inboxReloadQueued.CompareAndSwap(false, true) {
		c.uiCtx.Post(c.drainInboxEventBusRefresh)
	}
}

func (c *inboxController) drainInboxEventBusRefresh() {
	if c.closed.Load() || !c.ready.Load() {
		c.inboxReloadQueued.Store(false)
		c.inboxReloadDirty.Store(false)
		c.stopInboxRetryTimer()
		return
	}
	c.inboxReloadDirty.Store(false)
	listOK, detailOK := c.refreshFromEventBus()

	if listOK && detailOK {
		c.stopInboxRetryTimer()
		c.inboxReloadQueued.Store(false)
		if !c.closed.Load() && c.inboxReloadDirty.Load() {
			if c.inboxReloadQueued.CompareAndSwap(false, true) {
				c.uiCtx.Post(c.drainInboxEventBusRefresh)
			}
		}
		return
	}

	// Transient failure (e.g. timeout): keep dirty set and schedule bounded backoff retry
	// without overwriting previously loaded good UI state or tight-looping uiCtx.Post.
	c.inboxReloadDirty.Store(true)
	c.inboxReloadQueued.Store(false)
	if !c.closed.Load() {
		c.scheduleInboxRetryTimer()
	}
}

func (c *inboxController) refreshFromEventBusWithRetry() {
	listOK, detailOK := c.refreshFromEventBus()
	if listOK && detailOK {
		c.stopInboxRetryTimer()
		return
	}
	if !c.closed.Load() {
		c.inboxReloadDirty.Store(true)
		c.scheduleInboxRetryTimer()
	}
}

// refreshFromEventBus refreshes the list and active message metadata without disturbing
// unsaved drafts, text selection, or scroll position. It reports (listOK, detailOK) so
// transient timeouts/errors preserve prior UI state and trigger bounded backoff retries.
func (c *inboxController) refreshFromEventBus() (listOK bool, detailOK bool) {
	if c.closed.Load() || !c.ready.Load() {
		return true, true
	}
	timeout := c.opts.inboxRefreshTimeout
	if timeout <= 0 {
		timeout = eventBusRefreshTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	next := c.queryListPagesCtx(
		ctx,
		c.activeGroup.Peek(),
		c.unreadOnly.Peek(),
		c.sourceFilter.Peek(),
		c.labelFilter.Peek(),
		c.loadedPages,
	)
	if next.errMsg != "" {
		// Preserve previously loaded good list instead of overwriting UI with a transient error.
		if prev := c.listState.Peek(); prev.errMsg != "" {
			c.listState.Set(next)
		}
		listOK = false
	} else {
		c.listState.Set(next)
		c.syncMessageDerivedCatalogs(next.messages)
		c.notifyInitialInboxReady(next)
		listOK = true
	}

	selID := c.selectedID.Peek()
	if selID == "" {
		return listOK, true
	}
	if ctx.Err() != nil {
		return listOK, false
	}
	getFn := c.svc.GetMessage
	if c.opts.getMessage != nil {
		getFn = c.opts.getMessage
	}
	out, err := getFn(ctx, selID)
	if err != nil {
		// Preserve existing detail and draft if background refresh encounters a transient error.
		if domain.IsErrorCode(err, domain.ErrCodeNotFound) {
			return listOK, true
		}
		return listOK, false
	}
	fresh := out.Message.Clone()
	c.serverLatest.Set(&fresh)
	c.bodyContent.Set(fresh.Content) // No-op when content is unchanged; keeps selection intact!

	draft := c.drafts[selID]
	if draft != nil && draft.IsDirty() {
		// Never overwrite unsaved draft or in-flight label inputs!
		// Only refresh non-draft display metadata (read status, deliveries).
		prevDetail := c.detail.Peek()
		merged := prevDetail.message.Clone()
		if !prevDetail.loaded {
			merged = fresh.Clone()
		} else {
			merged.ReadStatus = fresh.ReadStatus
			merged.ReadAt = cloneStringPtr(fresh.ReadAt)
		}
		c.detail.Set(detailState{
			loaded:     true,
			message:    merged,
			deliveries: out.Deliveries,
		})
		if fresh.TriageRevision != draft.BaseRevision {
			c.serverUpdateNotice.Set(fmt.Sprintf(
				"此消息在后台已更新至版本 #%d（%s · %s），本地草稿已保留。",
				fresh.TriageRevision,
				formatTriageActorLabel(fresh.TriagedBy),
				formatTriageStatusLabel(fresh.TriageStatus),
			))
		}
		// If the conflict modal is already open for this message, keep it in sync with the latest server snapshot.
		if c.conflictOpen.Peek() {
			if cs := c.conflictState.Peek(); cs != nil && cs.MessageID == selID && fresh.TriageRevision > cs.ServerLatest.TriageRevision {
				updatedCS := *cs
				updatedCS.ServerLatest = fresh.Clone()
				updatedCS.ErrorHint = fmt.Sprintf(
					"服务端已更新至版本 #%d，请重新核对后再确认覆盖。",
					fresh.TriageRevision,
				)
				c.conflictState.Set(&updatedCS)
			}
		}
		return listOK, true
	}

	if draft != nil && draft.HasInFlightLabelInput() {
		// User has an in-flight inline label edit or new-label draft (R2):
		// update server metadata without closing/clearing the active label input.
		prevDetail := c.detail.Peek()
		c.detail.Set(detailState{
			loaded:     true,
			message:    fresh,
			deliveries: out.Deliveries,
		})
		if !prevDetail.loaded || !messageEqual(prevDetail.message, fresh) {
			draft.RebaseFromServer(fresh, true)
			c.applyDraftToEditor(draft)
			c.commitDraftDirtyState(draft)
		}
		c.serverUpdateNotice.Set("")
		return listOK, true
	}

	// Clean state (no unsaved draft or in-flight label edits): safely sync detail and editor.
	prevDetail := c.detail.Peek()
	c.detail.Set(detailState{
		loaded:     true,
		message:    fresh,
		deliveries: out.Deliveries,
	})
	if !prevDetail.loaded || !messageEqual(prevDetail.message, fresh) {
		c.syncEditorFromMessage(fresh)
	}
	c.serverUpdateNotice.Set("")
	return listOK, true
}

// LoadMore appends the next keyset page without altering selection, drafts, or scroll position.
func (c *inboxController) LoadMore() {
	cur := c.listState.Peek()
	if cur.nextCursor == nil || cur.errMsg != "" {
		return
	}
	out, err := c.svc.ListMessages(context.Background(), c.buildListInput(
		c.activeGroup.Peek(),
		c.unreadOnly.Peek(),
		c.sourceFilter.Peek(),
		c.labelFilter.Peek(),
		cur.nextCursor,
	))
	if err != nil {
		c.actionError.Set("加载更多消息失败：" + err.Error())
		return
	}
	seen := make(map[string]struct{}, len(cur.messages)+len(out.Messages))
	merged := make([]domain.Message, 0, len(cur.messages)+len(out.Messages))
	for _, m := range cur.messages {
		seen[m.ID] = struct{}{}
		merged = append(merged, m)
	}
	for _, m := range out.Messages {
		if _, exists := seen[m.ID]; !exists {
			seen[m.ID] = struct{}{}
			merged = append(merged, m)
		}
	}
	c.loadedPages++
	c.listState.Set(inboxListState{
		messages:   merged,
		nextCursor: out.NextCursor,
	})
	c.syncDerivedCatalogs(merged)
}

// SelectGroup switches the active inbox group and resets pagination.
func (c *inboxController) SelectGroup(group InboxGroup) {
	c.NavigateToSection(SectionInbox)
	if c.activeGroup.Peek() == group {
		return
	}
	c.activeGroup.Set(group)
	c.reloadListResetPagination()
}

// ToggleUnreadOnly overlays or clears read_status=unread on the active group.
func (c *inboxController) ToggleUnreadOnly() {
	c.unreadOnly.Set(!c.unreadOnly.Peek())
	c.reloadListResetPagination()
}

// SetSourceFilter sets or clears the source_id overlay filter.
func (c *inboxController) SetSourceFilter(sourceID string) {
	c.NavigateToSection(SectionInbox)
	if c.sourceFilter.Peek() == sourceID {
		return
	}
	c.sourceFilter.Set(sourceID)
	c.reloadListResetPagination()
}

// ApplyLabelFilter applies an exact (untrimmed) label filter.
func (c *inboxController) ApplyLabelFilter(label string) {
	if label == "" {
		c.ClearLabelFilter()
		return
	}
	if strings.TrimSpace(label) == "" {
		c.actionError.Set("标签筛选条件不能全为空白字符")
		return
	}
	c.actionError.Set("")
	c.labelFilter.Set(label)
	c.labelFilterInput.Set(label)
	c.reloadListResetPagination()
}

// ClearLabelFilter removes any active label filter.
func (c *inboxController) ClearLabelFilter() {
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.reloadListResetPagination()
}

// ClearAllOverlayFilters resets unread, source, and label filters.
func (c *inboxController) ClearAllOverlayFilters() {
	c.unreadOnly.Set(false)
	c.sourceFilter.Set("")
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.reloadListResetPagination()
}

// SelectMessage loads the full detail for messageID WITHOUT automatically marking it read.
// Switching messages preserves any unsaved draft for the previous message and restores
// any existing unsaved draft for messageID.
func (c *inboxController) SelectMessage(messageID string) {
	if messageID == "" {
		return
	}
	if c.selectedID.Peek() == messageID {
		det := c.detail.Peek()
		if det.loaded && det.errMsg == "" {
			return
		}
	}

	out, err := c.svc.GetMessage(context.Background(), messageID)
	if err != nil {
		c.selectedID.Set(messageID)
		c.detail.Set(detailState{
			loaded: false,
			errMsg: "加载消息详情失败：" + err.Error(),
		})
		c.bodyContent.Set("")
		return
	}

	msg := out.Message.Clone()
	c.actionFeedback.Set("")
	c.actionError.Set("")
	c.labelError.Set("")
	c.serverUpdateNotice.Set("")
	if c.deliveries != nil {
		c.deliveries.dispatchFeedback.Set("")
		c.deliveries.dispatchError.Set("")
		c.deliveries.refreshTargetCatalog()
	}

	c.serverLatest.Set(&msg)
	c.bodyContent.Set(msg.Content)
	c.detail.Set(detailState{
		loaded:     true,
		message:    msg,
		deliveries: out.Deliveries,
	})
	c.selectedID.Set(messageID)

	if draft, exists := c.drafts[messageID]; exists && draft.HasPendingEdits() {
		if !draft.IsDirty() && msg.TriageRevision != draft.BaseRevision {
			draft.RebaseFromServer(msg, true)
		}
		c.applyDraftToEditor(draft)
		if draft.IsDirty() && msg.TriageRevision != draft.BaseRevision {
			c.serverUpdateNotice.Set(fmt.Sprintf(
				"此消息在服务端已更新至版本 #%d（%s · %s），已恢复你未保存的本地草稿。",
				msg.TriageRevision,
				formatTriageActorLabel(msg.TriagedBy),
				formatTriageStatusLabel(msg.TriageStatus),
			))
		}
	} else {
		delete(c.drafts, messageID)
		c.syncEditorFromMessage(msg)
	}
	c.syncMessageDerivedCatalogs(c.listState.Peek().messages)
}

// SelectAdjacentMessage moves selection down (+1) or up (-1) in the current list.
func (c *inboxController) SelectAdjacentMessage(delta int) {
	msgs := c.listState.Peek().messages
	if len(msgs) == 0 {
		return
	}
	curID := c.selectedID.Peek()
	if curID == "" {
		if delta >= 0 {
			c.SelectMessage(msgs[0].ID)
		} else {
			c.SelectMessage(msgs[len(msgs)-1].ID)
		}
		return
	}
	idx := -1
	for i, m := range msgs {
		if m.ID == curID {
			idx = i
			break
		}
	}
	if idx < 0 {
		c.SelectMessage(msgs[0].ID)
		return
	}
	next := idx + delta
	if next < 0 {
		next = 0
	}
	if next >= len(msgs) {
		next = len(msgs) - 1
	}
	if next != idx {
		c.SelectMessage(msgs[next].ID)
	}
}

// ToggleSelectedRead explicitly toggles read/unread status for the selected message.
func (c *inboxController) ToggleSelectedRead() {
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	wantRead := det.message.ReadStatus != domain.ReadStatusRead
	updated, err := c.svc.SetMessageRead(context.Background(), domain.MessageSetReadInput{
		MessageID: det.message.ID,
		Read:      wantRead,
	})
	if err != nil {
		c.actionError.Set("更新已读状态失败：" + err.Error())
		return
	}
	c.actionError.Set("")
	if wantRead {
		c.actionFeedback.Set("已标为已读")
	} else {
		c.actionFeedback.Set("已标为未读")
	}
	// Preserve any active triage draft while reflecting the new read status.
	curDet := c.detail.Peek()
	merged := curDet.message.Clone()
	merged.ReadStatus = updated.ReadStatus
	merged.ReadAt = cloneStringPtr(updated.ReadAt)
	c.detail.Set(detailState{
		loaded:     true,
		message:    merged,
		deliveries: curDet.deliveries,
	})
	c.refreshFromEventBusWithRetry()
}

// FocusTriageEditor expands the triage editor panel, scrolls it to the summary input,
// and immediately focuses the summary TextArea even when transitioning from collapsed (F4 / R5).
func (c *inboxController) FocusTriageEditor() {
	if !c.detail.Peek().loaded {
		return
	}
	c.pendingSummaryFocus = true
	if !c.editorExpanded.Peek() {
		c.editorExpanded.Set(true)
		// Flush immediately mounts the Show branch so summaryFieldRef becomes valid in this handler.
		mygoui.Flush()
	}
	if c.consumePendingSummaryFocus() {
		return
	}
	c.uiCtx.Post(func() {
		c.consumePendingSummaryFocus()
	})
}

func (c *inboxController) consumePendingSummaryFocus() bool {
	if !c.pendingSummaryFocus {
		return true
	}
	if !c.summaryFieldRef.Valid() {
		return false
	}
	c.pendingSummaryFocus = false
	if c.triageScroll != nil {
		c.triageScroll.ScrollTo(0, 0)
	}
	c.summaryFieldRef.Focus()
	return true
}

func (c *inboxController) ensureDraftForSelected() *TriageDraft {
	det := c.detail.Peek()
	if !det.loaded {
		return nil
	}
	id := det.message.ID
	if d, ok := c.drafts[id]; ok {
		return d
	}
	base := det.message
	d := &TriageDraft{
		MessageID:         id,
		BaseRevision:      base.TriageRevision,
		BaseStatus:        base.TriageStatus,
		BaseSummary:       cloneStringPtr(base.Summary),
		BaseLabels:        cloneStringSlice(base.Labels),
		Status:            base.TriageStatus,
		SummaryText:       stringPtrValue(base.Summary),
		Labels:            cloneStringSlice(base.Labels),
		EditingLabelIndex: -1,
	}
	c.drafts[id] = d
	return d
}

func (c *inboxController) syncEditorFromMessage(msg domain.Message) {
	c.editorStatus.Set(msg.TriageStatus)
	c.editorSummary.Set(stringPtrValue(msg.Summary))
	c.editorLabels.Set(cloneStringSlice(msg.Labels))
	c.editorDirty.Set(false)
	c.editorSummaryDirty.Set(false)
	c.editorLabelsDirty.Set(false)
	c.newLabelInput.Set("")
	c.editingLabelIndex.Set(-1)
	c.editingLabelText.Set("")
	c.editingLabelOrphaned.Set(false)
	c.orphanedLabelOrig.Set("")
	c.orphanedLabelText.Set("")
	c.labelError.Set("")
}

func (c *inboxController) applyDraftToEditor(d *TriageDraft) {
	c.editorStatus.Set(d.Status)
	c.editorSummary.Set(d.SummaryText)
	c.editorLabels.Set(cloneStringSlice(d.Labels))
	c.editorDirty.Set(d.IsDirty())
	c.editorSummaryDirty.Set(d.SummaryDirty)
	c.editorLabelsDirty.Set(d.LabelsDirty)
	c.newLabelInput.Set(d.NewLabelInput)
	c.editingLabelIndex.Set(d.EditingLabelIndex)
	c.editingLabelText.Set(d.EditingLabelText)
	c.editingLabelOrphaned.Set(d.EditingLabelOrphaned)
	c.orphanedLabelOrig.Set(d.OrphanedLabelOrig)
	c.orphanedLabelText.Set(d.OrphanedLabelText)
}

func (c *inboxController) commitDraftDirtyState(d *TriageDraft) {
	dirty := d.IsDirty()
	c.editorDirty.Set(dirty)
	c.editorSummaryDirty.Set(d.SummaryDirty)
	c.editorLabelsDirty.Set(d.LabelsDirty)
	if !d.HasPendingEdits() {
		if latest := c.serverLatest.Peek(); latest == nil || latest.TriageRevision == d.BaseRevision {
			delete(c.drafts, d.MessageID)
		}
	}
}

// SetDraftStatus updates the selected message's draft triage_status without altering summary or labels.
func (c *inboxController) SetDraftStatus(st domain.TriageStatus) {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.Status = st
	d.StatusDirty = (st != d.BaseStatus)
	d.StatusExplicit = true
	c.editorStatus.Set(st)
	c.commitDraftDirtyState(d)
}

// OnSummaryInputChanged records summary text edits without touching LabelsDirty.
func (c *inboxController) OnSummaryInputChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	val := c.editorSummary.Peek()
	d.SummaryText = val
	d.SummaryDirty = (val != stringPtrValue(d.BaseSummary))
	c.commitDraftDirtyState(d)
}

// OnNewLabelInputChanged persists in-flight new-label input per message (R2).
func (c *inboxController) OnNewLabelInputChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.NewLabelInput = c.newLabelInput.Peek()
	c.commitDraftDirtyState(d)
}

// OnEditingLabelTextChanged persists in-flight inline label edit text per message (R2).
func (c *inboxController) OnEditingLabelTextChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.EditingLabelText = c.editingLabelText.Peek()
	c.commitDraftDirtyState(d)
}

// OnOrphanedLabelTextChanged persists edits to a label whose original value was removed
// concurrently on the server, without touching NewLabelInput (R2).
func (c *inboxController) OnOrphanedLabelTextChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.OrphanedLabelText = c.orphanedLabelText.Peek()
	c.commitDraftDirtyState(d)
}

// SaveOrphanedLabelAsNew appends the preserved orphaned label edit as a new lossless label
// without altering existing server labels or NewLabelInput (R2).
func (c *inboxController) SaveOrphanedLabelAsNew() bool {
	d := c.ensureDraftForSelected()
	if d == nil || !d.EditingLabelOrphaned {
		return false
	}
	raw := c.orphanedLabelText.Peek()
	if strings.TrimSpace(raw) == "" {
		c.labelError.Set("标签不能全为空白字符")
		return false
	}
	if slices.Contains(d.Labels, raw) {
		c.labelError.Set("已存在完全相同的标签")
		return false
	}
	c.labelError.Set("")
	d.Labels = append(cloneStringSlice(d.Labels), raw)
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
	d.EditingLabelOrphaned = false
	d.OrphanedLabelOrig = ""
	d.OrphanedLabelText = ""
	c.editorLabels.Set(cloneStringSlice(d.Labels))
	c.editingLabelOrphaned.Set(false)
	c.orphanedLabelOrig.Set("")
	c.orphanedLabelText.Set("")
	c.commitDraftDirtyState(d)
	return true
}

// DiscardOrphanedLabelEdit dismisses the orphaned label recovery card without touching NewLabelInput (R2).
func (c *inboxController) DiscardOrphanedLabelEdit() {
	if selID := c.selectedID.Peek(); selID != "" {
		if d := c.drafts[selID]; d != nil {
			d.EditingLabelOrphaned = false
			d.OrphanedLabelOrig = ""
			d.OrphanedLabelText = ""
			c.commitDraftDirtyState(d)
		}
	}
	c.editingLabelOrphaned.Set(false)
	c.orphanedLabelOrig.Set("")
	c.orphanedLabelText.Set("")
	c.labelError.Set("")
}

// AddDraftLabel appends an exact lossless label (preserving commas, newlines, leading/trailing spaces).
func (c *inboxController) AddDraftLabel(raw string) bool {
	d := c.ensureDraftForSelected()
	if d == nil {
		return false
	}
	if strings.TrimSpace(raw) == "" {
		c.labelError.Set("标签不能全为空白字符")
		return false
	}
	if slices.Contains(d.Labels, raw) {
		c.labelError.Set("已存在完全相同的标签")
		return false
	}
	c.labelError.Set("")
	d.Labels = append(cloneStringSlice(d.Labels), raw)
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
	d.NewLabelInput = ""
	c.editorLabels.Set(cloneStringSlice(d.Labels))
	c.newLabelInput.Set("")
	c.commitDraftDirtyState(d)
	return true
}

// StartEditLabel opens inline raw-value editing for label at idx and persists the state in draft (R2).
func (c *inboxController) StartEditLabel(idx int) {
	d := c.ensureDraftForSelected()
	if d == nil || idx < 0 || idx >= len(d.Labels) {
		return
	}
	c.labelError.Set("")
	d.EditingLabelIndex = idx
	d.EditingLabelOrig = d.Labels[idx]
	d.EditingLabelText = d.Labels[idx]
	c.editingLabelIndex.Set(idx)
	c.editingLabelText.Set(d.Labels[idx])
	c.commitDraftDirtyState(d)
}

// CancelEditLabel closes inline raw-value label editing without changing the label.
func (c *inboxController) CancelEditLabel() {
	if selID := c.selectedID.Peek(); selID != "" {
		if d := c.drafts[selID]; d != nil {
			d.EditingLabelIndex = -1
			d.EditingLabelOrig = ""
			d.EditingLabelText = ""
			c.commitDraftDirtyState(d)
		}
	}
	c.editingLabelIndex.Set(-1)
	c.editingLabelText.Set("")
	c.labelError.Set("")
}

// SaveEditLabel replaces label at idx with the exact raw text (never trimmed or split).
func (c *inboxController) SaveEditLabel(idx int, raw string) bool {
	d := c.ensureDraftForSelected()
	if d == nil || idx < 0 || idx >= len(d.Labels) {
		return false
	}
	if strings.TrimSpace(raw) == "" {
		c.labelError.Set("标签不能全为空白字符")
		return false
	}
	for i, existing := range d.Labels {
		if i != idx && existing == raw {
			c.labelError.Set("与其他标签完全重复")
			return false
		}
	}
	c.labelError.Set("")
	next := cloneStringSlice(d.Labels)
	next[idx] = raw
	d.Labels = next
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
	d.EditingLabelIndex = -1
	d.EditingLabelOrig = ""
	d.EditingLabelText = ""
	c.editorLabels.Set(cloneStringSlice(d.Labels))
	c.editingLabelIndex.Set(-1)
	c.editingLabelText.Set("")
	c.commitDraftDirtyState(d)
	return true
}

// RemoveDraftLabel deletes the label at idx losslessly.
func (c *inboxController) RemoveDraftLabel(idx int) {
	d := c.ensureDraftForSelected()
	if d == nil || idx < 0 || idx >= len(d.Labels) {
		return
	}
	next := make([]string, 0, len(d.Labels)-1)
	next = append(next, d.Labels[:idx]...)
	next = append(next, d.Labels[idx+1:]...)
	d.Labels = next
	d.LabelsDirty = !slices.Equal(d.Labels, d.BaseLabels)
	c.editorLabels.Set(cloneStringSlice(d.Labels))
	if d.EditingLabelIndex == idx {
		d.EditingLabelIndex = -1
		d.EditingLabelOrig = ""
		d.EditingLabelText = ""
	} else if d.EditingLabelIndex > idx {
		d.EditingLabelIndex--
	}
	c.editingLabelIndex.Set(d.EditingLabelIndex)
	c.editingLabelText.Set(d.EditingLabelText)
	c.labelError.Set("")
	c.commitDraftDirtyState(d)
}

// DiscardDraftAndReloadLatest discards unsaved edits for the selected message and loads
// the freshest server snapshot.
func (c *inboxController) DiscardDraftAndReloadLatest() {
	selID := c.selectedID.Peek()
	if selID == "" {
		return
	}
	delete(c.drafts, selID)
	c.serverUpdateNotice.Set("")
	c.actionError.Set("")
	c.actionFeedback.Set("已加载最新状态")

	out, err := c.svc.GetMessage(context.Background(), selID)
	if err != nil {
		c.actionError.Set("加载最新消息失败：" + err.Error())
		return
	}
	fresh := out.Message.Clone()
	c.serverLatest.Set(&fresh)
	c.bodyContent.Set(fresh.Content)
	c.detail.Set(detailState{
		loaded:     true,
		message:    fresh,
		deliveries: out.Deliveries,
	})
	c.syncEditorFromMessage(fresh)
	c.refreshFromEventBusWithRetry()
}

// QuickTriage submits an atomic human status transition (including "退回待分拣" -> untriaged)
// using PatchPreserve for summary and labels so unsaved text/label drafts are never clobbered.
func (c *inboxController) QuickTriage(targetStatus domain.TriageStatus) {
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	id := det.message.ID
	expectedRev := det.message.TriageRevision
	if d := c.drafts[id]; d != nil {
		expectedRev = d.BaseRevision
	}

	input := domain.MessageTriageInput{
		MessageID:        id,
		TriageStatus:     targetStatus,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: expectedRev,
		Summary:          domain.Preserve[string](),
		Labels:           domain.Preserve[[]string](),
		ExplicitStatus:   true,
	}
	c.executeTriage(input, true)
}

// SubmitDraft saves the user's draft triage edits with strict tri-state FieldPatch and CAS.
// Editing summary alone sends Labels=PatchPreserve; editing labels alone sends Summary=PatchPreserve.
func (c *inboxController) SubmitDraft() {
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	id := det.message.ID
	d := c.drafts[id]

	expectedRev := det.message.TriageRevision
	targetStatus := c.editorStatus.Peek()
	summaryPatch := domain.Preserve[string]()
	labelsPatch := domain.Preserve[[]string]()
	explicitStatus := false

	if d != nil {
		expectedRev = d.BaseRevision
		targetStatus = d.Status
		explicitStatus = d.StatusDirty || d.StatusExplicit
		if d.SummaryDirty {
			if strings.TrimSpace(d.SummaryText) == "" {
				summaryPatch = domain.Clear[string]()
			} else {
				summaryPatch = domain.Set(d.SummaryText)
			}
		}
		if d.LabelsDirty {
			if len(d.Labels) == 0 {
				labelsPatch = domain.Clear[[]string]()
			} else {
				labelsPatch = domain.Set(cloneStringSlice(d.Labels))
			}
		}
	}

	input := domain.MessageTriageInput{
		MessageID:        id,
		TriageStatus:     targetStatus,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: expectedRev,
		Summary:          summaryPatch,
		Labels:           labelsPatch,
		ExplicitStatus:   explicitStatus,
	}
	c.executeTriage(input, false)
}

func (c *inboxController) executeTriage(input domain.MessageTriageInput, quickStatusOnly bool) {
	updated, err := c.svc.TriageMessage(context.Background(), input)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) && domErr.Code == domain.ErrCodeTriageConflict {
			c.openOrUpdateConflictDialog(input, quickStatusOnly, domErr)
			return
		}
		c.actionError.Set("保存分拣失败：" + err.Error())
		return
	}

	c.applySuccessfulTriage(updated, quickStatusOnly)
}

func (c *inboxController) applySuccessfulTriage(updated domain.Message, quickStatusOnly bool) {
	c.conflictOpen.Set(false)
	c.conflictState.Set(nil)
	c.actionError.Set("")
	c.serverUpdateNotice.Set("")

	id := updated.ID
	fresh := updated.Clone()
	c.serverLatest.Set(&fresh)

	curDet := c.detail.Peek()
	c.detail.Set(detailState{
		loaded:     true,
		message:    fresh,
		deliveries: curDet.deliveries,
	})

	if quickStatusOnly {
		if d := c.drafts[id]; d != nil && d.HasPendingEdits() {
			// R1 & R2: rebuild draft baseline from the returned server snapshot,
			// preserving truly modified fields and in-flight label inputs while
			// syncing non-dirty fields (e.g. server-updated labels) so subsequent
			// saves never resurrect stale values.
			d.RebaseFromServer(fresh, true)
			c.applyDraftToEditor(d)
			c.commitDraftDirtyState(d)
		} else {
			delete(c.drafts, id)
			c.syncEditorFromMessage(fresh)
		}
		if fresh.TriageStatus == domain.TriageStatusUntriaged {
			c.actionFeedback.Set("已退回待分拣")
		} else {
			c.actionFeedback.Set("已更新状态：" + formatTriageStatusLabel(fresh.TriageStatus))
		}
	} else {
		if d := c.drafts[id]; d != nil && d.HasInFlightLabelInput() {
			// Preserve any in-flight label typing across full draft save while rebasing committed fields.
			d.StatusDirty = false
			d.StatusExplicit = false
			d.SummaryDirty = false
			d.LabelsDirty = false
			d.RebaseFromServer(fresh, true)
			c.applyDraftToEditor(d)
			c.commitDraftDirtyState(d)
		} else {
			delete(c.drafts, id)
			c.syncEditorFromMessage(fresh)
		}
		c.actionFeedback.Set("已保存分拣")
	}

	c.refreshFromEventBusWithRetry()
}

func (c *inboxController) openOrUpdateConflictDialog(
	input domain.MessageTriageInput,
	quickStatusOnly bool,
	domErr *domain.Error,
) {
	var serverSnap domain.Message
	if domErr.Current != nil {
		serverSnap = domErr.Current.Clone()
	} else if out, err := c.svc.GetMessage(context.Background(), input.MessageID); err == nil {
		serverSnap = out.Message.Clone()
	} else {
		c.actionError.Set("检测到并发更新，但无法读取最新消息：" + err.Error())
		return
	}

	c.serverLatest.Set(&serverSnap)

	localSummary := c.editorSummary.Peek()
	localLabels := cloneStringSlice(c.editorLabels.Peek())
	localSummaryChanged := input.Summary.Op != domain.PatchPreserve
	localLabelsChanged := input.Labels.Op != domain.PatchPreserve

	prev := c.conflictState.Peek()
	conflictCount := 1
	hint := "你编辑期间该消息已被其他操作更新。请对比服务端最新状态与本地草稿后决定。"
	if prev != nil && prev.MessageID == input.MessageID && c.conflictOpen.Peek() {
		conflictCount = prev.ConflictCount + 1
		hint = fmt.Sprintf(
			"确认覆盖期间服务端再次发生更新（最新版本 #%d），已阻止无条件覆盖，请重新核对。",
			serverSnap.TriageRevision,
		)
	}

	cs := &TriageConflictState{
		MessageID:           input.MessageID,
		MessageTitle:        serverSnap.Title,
		AttemptedInput:      input,
		QuickStatusOnly:     quickStatusOnly,
		ServerLatest:        serverSnap,
		LocalStatus:         input.TriageStatus,
		LocalSummary:        localSummary,
		LocalSummaryChanged: localSummaryChanged,
		LocalLabels:         localLabels,
		LocalLabelsChanged:  localLabelsChanged,
		ConflictCount:       conflictCount,
		ErrorHint:           hint,
	}
	c.conflictState.Set(cs)
	c.conflictOpen.Set(true)
}

// ResolveConflictDiscard closes the conflict modal, discards local draft, and loads server latest.
func (c *inboxController) ResolveConflictDiscard() {
	cs := c.conflictState.Peek()
	c.conflictOpen.Set(false)
	c.conflictState.Set(nil)
	if cs == nil {
		return
	}
	delete(c.drafts, cs.MessageID)
	c.serverUpdateNotice.Set("")
	c.actionError.Set("")
	c.actionFeedback.Set("已放弃本地草稿并加载服务端最新状态")

	out, err := c.svc.GetMessage(context.Background(), cs.MessageID)
	if err == nil {
		fresh := out.Message.Clone()
		c.serverLatest.Set(&fresh)
		c.detail.Set(detailState{
			loaded:     true,
			message:    fresh,
			deliveries: out.Deliveries,
		})
		c.syncEditorFromMessage(fresh)
	} else {
		fresh := cs.ServerLatest.Clone()
		c.detail.Set(detailState{
			loaded:  true,
			message: fresh,
		})
		c.syncEditorFromMessage(fresh)
	}
	c.refreshFromEventBusWithRetry()
}

// ResolveConflictOverwrite retries the human triage mutation using CAS against the exact
// ServerLatest.TriageRevision shown in the modal. If a 3rd concurrent update occurs while
// the modal is open, CAS rejects it again and refreshes the modal without losing the draft.
func (c *inboxController) ResolveConflictOverwrite() {
	cs := c.conflictState.Peek()
	if cs == nil {
		return
	}
	retryInput := cs.AttemptedInput
	retryInput.Actor = domain.TriageActorHuman
	retryInput.ExpectedRevision = cs.ServerLatest.TriageRevision
	c.executeTriage(retryInput, cs.QuickStatusOnly)
}

// handleDeliveryEventBusUpdate coalesces committed delivery.% EventBus notifications
// onto the UI thread, updating both the Deliveries workspace and the selected inbox
// message's delivery summary without disturbing text selection or unsaved triage drafts.
func (c *inboxController) handleDeliveryEventBusUpdate() {
	c.deliveryReloadQueued.Store(false)
	if c.closed.Load() || !c.ready.Load() {
		return
	}
	c.refreshSelectedMessageDeliveries()
	if c.deliveries != nil {
		c.deliveries.refreshDeliveriesFromEventBus()
	}
}

// refreshSelectedMessageDeliveries refreshes only the deliveries slice of the currently
// selected inbox message, preserving body selection and any unsaved triage draft.
func (c *inboxController) refreshSelectedMessageDeliveries() {
	selID := c.selectedID.Peek()
	if selID == "" {
		return
	}
	prev := c.detail.Peek()
	if !prev.loaded || prev.message.ID != selID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), eventBusRefreshTimeout)
	defer cancel()
	out, err := c.svc.GetMessage(ctx, selID)
	if err != nil {
		return
	}
	c.detail.Set(detailState{
		loaded:     true,
		message:    prev.message,
		deliveries: out.Deliveries,
	})
}

// NavigateToMessage jumps from the Deliveries view straight to the original message in
// Inbox, aligning the inbox group and clearing blocking overlay filters without marking read.
func (c *inboxController) NavigateToMessage(messageID string) {
	if messageID == "" {
		return
	}
	out, err := c.svc.GetMessage(context.Background(), messageID)
	if err != nil {
		c.actionError.Set("定位原消息失败：" + sanitizeUntrustedText(err.Error()))
		return
	}

	targetGroup := GroupUntriaged
	switch out.Message.TriageStatus {
	case domain.TriageStatusTriaged:
		targetGroup = GroupTriaged
	case domain.TriageStatusArchived:
		targetGroup = GroupArchived
	case domain.TriageStatusDismissed:
		targetGroup = GroupDismissed
	default:
		targetGroup = GroupUntriaged
	}

	c.unreadOnly.Set(false)
	c.sourceFilter.Set("")
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.activeGroup.Set(targetGroup)
	c.reloadListResetPagination()
	c.SelectMessage(messageID)
	c.activeSection.Set(SectionInbox)
}

// OpenExternalURL validates rawURL against http/https and invokes the host/injected opener.
func (c *inboxController) OpenExternalURL(rawURL string) {
	opener := c.opts.OpenURL
	if opener == nil {
		opener = func(u string) error {
			c.uiCtx.OpenURL(u)
			return nil
		}
	}
	if err := OpenSafeExternalURL(rawURL, opener); err != nil {
		c.actionError.Set("已阻止打开不受支持的外部链接")
		return
	}
	c.actionError.Set("")
}

func collectKnownLabels(msgs []domain.Message, extra *domain.Message) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(labels []string) {
		for _, l := range labels {
			if _, ok := seen[l]; !ok {
				seen[l] = struct{}{}
				out = append(out, l)
			}
		}
	}
	for _, m := range msgs {
		add(m.Labels)
	}
	if extra != nil {
		add(extra.Labels)
	}
	sort.Strings(out)
	return out
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func stringPtrValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func formatTriageStatusLabel(st domain.TriageStatus) string {
	switch st {
	case domain.TriageStatusUntriaged:
		return "待分拣"
	case domain.TriageStatusTriaged:
		return "跟进中"
	case domain.TriageStatusArchived:
		return "已归档"
	case domain.TriageStatusDismissed:
		return "已忽略"
	default:
		return string(st)
	}
}

func formatTriageActorLabel(actor *domain.TriageActor) string {
	if actor == nil {
		return "未分拣"
	}
	switch *actor {
	case domain.TriageActorAgent:
		return "Agent"
	case domain.TriageActorHuman:
		return "人工"
	default:
		return string(*actor)
	}
}

func formatContentTypeBadge(ct domain.ContentType) string {
	switch ct {
	case domain.ContentTypeMarkdown:
		return "Markdown（纯文本安全视图）"
	case domain.ContentTypeHTML:
		return "HTML 原文（纯文本安全视图）"
	default:
		return "纯文本"
	}
}

func formatLoadedStatus(st inboxListState) string {
	if st.errMsg != "" {
		return "读取失败"
	}
	if st.nextCursor != nil {
		return fmt.Sprintf("已载入最近 %d+ 条", len(st.messages))
	}
	return fmt.Sprintf("已载入 %d 条", len(st.messages))
}

func formatMCPStatusBadge(status mcpserver.Status) string {
	if status.Enabled {
		return "外部 MCP：已开启"
	}
	return "外部 MCP：已关闭"
}

func mcpStatusEqual(a, b mcpserver.Status) bool {
	return a.Enabled == b.Enabled &&
		a.Endpoint == b.Endpoint &&
		a.Host == b.Host &&
		a.Port == b.Port &&
		a.ActiveSessions == b.ActiveSessions &&
		a.ActiveSubscriptions == b.ActiveSubscriptions &&
		a.HasToken == b.HasToken
}

func sourceOptionsEqual(a, b []sourceOption) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func inboxListStateEqual(a, b inboxListState) bool {
	if a.errMsg != b.errMsg {
		return false
	}
	if (a.nextCursor == nil) != (b.nextCursor == nil) {
		return false
	}
	if a.nextCursor != nil && b.nextCursor != nil && *a.nextCursor != *b.nextCursor {
		return false
	}
	return messageSlicesEqual(a.messages, b.messages)
}

func detailStateEqual(a, b detailState) bool {
	if a.loaded != b.loaded || a.errMsg != b.errMsg {
		return false
	}
	if !messageEqual(a.message, b.message) {
		return false
	}
	if len(a.deliveries) != len(b.deliveries) {
		return false
	}
	for i := range a.deliveries {
		if !deliveryEqual(a.deliveries[i], b.deliveries[i]) {
			return false
		}
	}
	return true
}

func messagePtrEqual(a, b *domain.Message) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return messageEqual(*a, *b)
}

func messageEqual(a, b domain.Message) bool {
	return a.ID == b.ID &&
		a.SourceID == b.SourceID &&
		a.ExternalID == b.ExternalID &&
		a.Kind == b.Kind &&
		a.Title == b.Title &&
		a.Content == b.Content &&
		a.ContentType == b.ContentType &&
		a.ReceivedAt == b.ReceivedAt &&
		equalOptString(a.OccurredAt, b.OccurredAt) &&
		equalOptString(a.OriginalURL, b.OriginalURL) &&
		a.ReadStatus == b.ReadStatus &&
		equalOptString(a.ReadAt, b.ReadAt) &&
		a.TriageStatus == b.TriageStatus &&
		equalOptString(a.Summary, b.Summary) &&
		equalOptActor(a.TriagedBy, b.TriagedBy) &&
		equalOptString(a.TriagedAt, b.TriagedAt) &&
		a.TriageRevision == b.TriageRevision &&
		slices.Equal(a.Labels, b.Labels)
}

func messageSlicesEqual(a, b []domain.Message) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !messageEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func conflictStateEqual(a, b *TriageConflictState) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.MessageID == b.MessageID &&
		a.ConflictCount == b.ConflictCount &&
		a.ErrorHint == b.ErrorHint &&
		a.LocalStatus == b.LocalStatus &&
		a.LocalSummary == b.LocalSummary &&
		slices.Equal(a.LocalLabels, b.LocalLabels) &&
		messageEqual(a.ServerLatest, b.ServerLatest)
}

func equalOptString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalOptActor(a, b *domain.TriageActor) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
