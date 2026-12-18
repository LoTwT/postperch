package ui

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
	mygoui "github.com/egoist/mygo/ui"
)

const (
	defaultInboxPageLimit          = 50
	defaultDetailObservationsLimit = 10
	defaultSearchDebounceDelay     = 200 * time.Millisecond
	eventBusRefreshTimeout         = 5 * time.Second
	defaultInboxRetryBackoff       = 250 * time.Millisecond
	defaultInboxMaxRetryBackoff    = 5 * time.Second
)

// ShellSection identifies the active top-level workspace section in the left rail.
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

// ShellContext exposes shell-level services to extension views plugged in by MainViewOptions.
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

// inboxViewHandle gives deterministic tests (waitForInboxIdle) safe access to the mounted
// inboxController lifecycle without exposing internal implementation details publicly.
type inboxViewHandle struct {
	mu   sync.Mutex
	ctrl *inboxController
}

func newInboxViewHandle() *inboxViewHandle {
	return &inboxViewHandle{}
}

func (h *inboxViewHandle) attach(ctrl *inboxController) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.ctrl = ctrl
	h.mu.Unlock()
}

func (h *inboxViewHandle) controller() *inboxController {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ctrl
}

func (h *inboxViewHandle) Close() {
	if ctrl := h.controller(); ctrl != nil {
		ctrl.Close()
	}
}

// Optional lifecycle hooks populated only by package tests (inbox_test_helpers_test.go).
var (
	onInboxControllerCreated func(*inboxController)
	onInboxControllerClosed  func(*inboxController)
)

// MainViewOptions configures NewMainViewWithOptions, including injectable external URL
// opening, custom page size for testing pagination, and extension slots.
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

	// Internal hooks used by startup timing, async single-flight, and fault-injection tests.
	viewHandle            *inboxViewHandle
	afterSubscribe        func()
	afterInitialLoad      func()
	listEntities          func(ctx context.Context, in domain.EntityListInput) (domain.EntityListOutput, error)
	getEntity             func(ctx context.Context, in domain.EntityGetInput) (domain.EntityGetOutput, error)
	getMessage            func(ctx context.Context, messageID string) (domain.MessageGetOutput, error)
	listPlugins           func(ctx context.Context, kind *domain.PluginKind) ([]domain.PluginInstance, error)
	listSources           func(ctx context.Context, in domain.SourceListInput) ([]domain.Source, error)
	listKindsBySource     func(ctx context.Context, sourceKey string) ([]string, error)
	searchDebounceDelay   time.Duration
	inboxRefreshTimeout   time.Duration
	inboxRetryBackoff     time.Duration
	inboxMaxRetryBackoff  time.Duration
	beforeDeliveryCreate  func(pd domain.PendingDispatch) error
	deletePendingDispatch func(ctx context.Context, requestID string) error
	runRetentionNow       func(ctx context.Context) (domain.RetentionRunSummary, error)
}

type sourceOption struct {
	ID          string // durable source_key
	DisplayName string
	FromPlugin  bool // active bound source plugin
	Tombstoned  bool // uninstalled plugin source (status=tombstoned && plugin_id!="")
}

type sourceDisplayInfo struct {
	DisplayName     string
	Status          domain.SourceStatus
	PluginID        string
	BoundInstanceID string
}

type kindFilterOption struct {
	Kind  string
	Label string
}

func (s sourceDisplayInfo) IsUninstalledPlugin() bool {
	return s.Status == domain.SourceStatusTombstoned && strings.TrimSpace(s.PluginID) != ""
}

type inboxListState struct {
	entities   []domain.EntityListItem
	nextCursor *string
	errMsg     string
}

type detailState struct {
	loaded              bool
	entity              domain.Entity
	headMessage         domain.Message
	viewingMessage      domain.Message
	observations        []domain.EntityObservationSummary
	hasMoreObservations bool
	nextBeforeSeq       *int64
	deliveries          []domain.Delivery
	sourceDisplayName   string
	sourceTombstoned    bool
	errMsg              string
}

func (d detailState) IsViewingHistorical() bool {
	return d.loaded &&
		d.viewingMessage.ID != "" &&
		d.entity.HeadMessageID != "" &&
		d.viewingMessage.ID != d.entity.HeadMessageID
}

type inboxFilterKey struct {
	group      InboxGroup
	unreadOnly bool
	sourceKey  string
	kind       string
	label      string
	query      string
}

// inboxController manages all reactive state and AppService interactions for the desktop shell.
// All signal mutations happen on the MyGo UI main thread (or are marshaled via uiCtx.Post).
type inboxController struct {
	svc       *application.AppService
	uiCtx     *mygoui.Context
	opts      MainViewOptions
	pageLimit int

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	closed                atomic.Bool
	pendingReload         atomic.Bool
	inboxReloadInFlight   atomic.Bool
	inboxReloadQueued     atomic.Bool
	asyncInFlight         atomic.Int32
	asyncWakeCh           chan struct{}
	pendingDeliveryReload atomic.Bool
	deliveryReloadQueued  atomic.Bool
	pendingPluginReload   atomic.Bool
	ready                 atomic.Bool
	initialInboxReadyOnce atomic.Bool

	// Monotonic generation counters (UI-thread owned) to discard out-of-order async responses.
	// detailReqGen tracks user-initiated entity/observation navigation; bgDetailReqGen tracks
	// passive background refreshes so background refreshes never cancel or supersede user navigation.
	listReqGen               uint64
	listResetGen             uint64
	listResetInFlight        bool
	activeFilterKey          inboxFilterKey
	detailReqGen             uint64
	earlierObsReqGen         uint64
	activeUserDetailGen      uint64
	userDetailInFlight       bool
	detailRefreshPending     atomic.Bool
	retentionPruneGen        atomic.Uint64
	appliedRetentionPruneGen uint64
	appliedListPruneGen      uint64
	bgDetailReqGen           uint64
	listCancel               context.CancelFunc
	detailCancel             context.CancelFunc
	kindsReqGen              uint64
	kindsCancel              context.CancelFunc
	kindsDirtyMu             sync.Mutex
	kindsDirtyAll            bool
	kindsDirtySources        map[string]struct{}
	kindsRefreshQueued       atomic.Bool

	inboxRetryMu       sync.Mutex
	inboxRetryCancel   func()
	inboxRetryAttempts int
	inboxRetryGen      uint64

	searchDebounceMu     sync.Mutex
	searchDebounceCancel func()
	searchDebounceGen    uint64

	// Outbound dispatch, cross-restart pending_dispatches recovery, and Deliveries view controller
	deliveries *deliveriesController

	// Plugins, External MCP, General Settings, and Runtime Diagnostics controllers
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
	sourceCatalog       *mygoui.Signal[map[string]sourceDisplayInfo]
	cachedPluginSources []sourceOption
	knownLabels         *mygoui.Signal[[]string]

	// Inbox filters & search
	activeGroup             *mygoui.Signal[InboxGroup]
	unreadOnly              *mygoui.Signal[bool]
	sourceFilter            *mygoui.Signal[string]
	kindFilter              *mygoui.Signal[string]
	activeKindFallbackLabel *mygoui.Signal[string]
	availableKinds          *mygoui.Signal[[]kindFilterOption]
	labelFilter             *mygoui.Signal[string]
	labelFilterInput        *mygoui.Signal[string]
	showLabelFilterUI       *mygoui.Signal[bool]
	searchInput             *mygoui.Signal[string]
	activeSearchQuery       *mygoui.Signal[string]
	searchDebouncePending   *mygoui.Signal[bool]

	// Human-only multi-select batch triage mode (never exposed to MCP)
	batchMode       *mygoui.Signal[bool]
	batchSelected   *mygoui.Signal[map[string]int64]
	batchSubmitting *mygoui.Signal[bool]
	batchFeedback   *mygoui.Signal[string]
	batchError      *mygoui.Signal[string]
	batchNotice     *mygoui.Signal[string]
	batchSessionGen uint64

	// List & keyset pagination
	listState            *mygoui.Signal[inboxListState]
	listItemsFilterKey   *mygoui.Signal[inboxFilterKey]
	listResetInFlightSig *mygoui.Signal[bool]
	loadedPages          int

	// Dual selection state (selectedEntityID + selectedMessageID) & reader.
	// bodyContent is kept in a dedicated string signal so background metadata refreshes
	// never disturb active text selection or scroll position (F1).
	selectedEntityID  *mygoui.Signal[string]
	selectedMessageID *mygoui.Signal[string]
	detail            *mygoui.Signal[detailState]
	bodyContent       *mygoui.Signal[string]
	serverLatest      *mygoui.Signal[*domain.Entity]
	timelineExpanded  *mygoui.Signal[bool]
	loadingMoreObs    *mygoui.Signal[bool]

	// Per-entity unsaved drafts (keyed by entity ID)
	drafts map[string]*TriageDraft

	// Active editor signals for the currently selected entity
	editorExpanded         *mygoui.Signal[bool]
	editorStatus           *mygoui.Signal[domain.TriageStatus]
	editorSummary          *mygoui.Signal[string]
	editorLabels           *mygoui.Signal[[]string]
	editorDirty            *mygoui.Signal[bool]
	editorSummaryDirty     *mygoui.Signal[bool]
	editorLabelsDirty      *mygoui.Signal[bool]
	newLabelInput          *mygoui.Signal[string]
	labelError             *mygoui.Signal[string]
	editingLabelIndex      *mygoui.Signal[int]
	editingLabelText       *mygoui.Signal[string]
	editingLabelOrphaned   *mygoui.Signal[bool]
	orphanedLabelOrig      *mygoui.Signal[string]
	orphanedLabelText      *mygoui.Signal[string]
	actionFeedback         *mygoui.Signal[string]
	actionError            *mygoui.Signal[string]
	serverUpdateNotice     *mygoui.Signal[string]
	staleObservationNotice *mygoui.Signal[string]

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
	bgCtx, bgCancel := context.WithCancel(context.Background())
	c := &inboxController{
		svc:         svc,
		uiCtx:       uiCtx,
		opts:        opts,
		pageLimit:   limit,
		bgCtx:       bgCtx,
		bgCancel:    bgCancel,
		asyncWakeCh: make(chan struct{}, 1),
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

func (c *inboxController) notifyAsyncWake() {
	select {
	case c.asyncWakeCh <- struct{}{}:
	default:
	}
}

func (c *inboxController) finishAsyncOp() {
	c.asyncInFlight.Add(-1)
	c.notifyAsyncWake()
}

func (c *inboxController) isIdle() bool {
	if c == nil || c.closed.Load() {
		return true
	}
	return !c.inboxReloadInFlight.Load() &&
		!c.inboxReloadQueued.Load() &&
		!c.detailRefreshPending.Load() &&
		!c.kindsRefreshQueued.Load() &&
		c.asyncInFlight.Load() == 0
}

// flushPendingDetailRefresh coalesces any skipped/superseded background detail refresh
// once user-initiated detail navigation finishes (success, error, or cancellation).
func (c *inboxController) flushPendingDetailRefresh() {
	if c.closed.Load() || !c.ready.Load() || c.userDetailInFlight {
		return
	}
	if !c.detailRefreshPending.Swap(false) {
		return
	}
	if c.selectedEntityID.Peek() == "" {
		return
	}
	c.scheduleInboxEventBusRefresh()
}

func (c *inboxController) refreshTimeout() time.Duration {
	if c.opts.inboxRefreshTimeout > 0 {
		return c.opts.inboxRefreshTimeout
	}
	return eventBusRefreshTimeout
}

func (c *inboxController) bumpListReqGen() uint64 {
	c.listReqGen++
	return c.listReqGen
}

func (c *inboxController) bumpKindsReqGen() uint64 {
	c.kindsReqGen++
	return c.kindsReqGen
}

func (c *inboxController) bumpDetailReqGen() uint64 {
	c.detailReqGen++
	c.bumpEarlierObsReqGen()
	return c.detailReqGen
}

func (c *inboxController) bumpEarlierObsReqGen() uint64 {
	c.earlierObsReqGen++
	if c.loadingMoreObs != nil {
		c.loadingMoreObs.Set(false)
	}
	return c.earlierObsReqGen
}

func (c *inboxController) setListResetInFlight(inFlight bool) {
	c.listResetInFlight = inFlight
	if c.listResetInFlightSig != nil {
		c.listResetInFlightSig.Set(inFlight)
	}
}

func (c *inboxController) bumpBgDetailReqGen() uint64 {
	c.bgDetailReqGen++
	return c.bgDetailReqGen
}

func (c *inboxController) currentFilterKey() inboxFilterKey {
	return inboxFilterKey{
		group:      c.activeGroup.Peek(),
		unreadOnly: c.unreadOnly.Peek(),
		sourceKey:  c.sourceFilter.Peek(),
		kind:       c.kindFilter.Peek(),
		label:      c.labelFilter.Peek(),
		query:      c.activeSearchQuery.Peek(),
	}
}

func (c *inboxController) currentFilterKeyReactive() inboxFilterKey {
	return inboxFilterKey{
		group:      c.activeGroup.Get(),
		unreadOnly: c.unreadOnly.Get(),
		sourceKey:  c.sourceFilter.Get(),
		kind:       c.kindFilter.Get(),
		label:      c.labelFilter.Get(),
		query:      c.activeSearchQuery.Get(),
	}
}

func (c *inboxController) isBatchSelectionBlocked() bool {
	if c.batchSubmitting.Get() || c.listResetInFlightSig.Get() || c.searchDebouncePending.Get() {
		return true
	}
	curKey := c.currentFilterKeyReactive()
	if strings.TrimSpace(c.searchInput.Get()) != curKey.query {
		return true
	}
	return c.listItemsFilterKey.Get() != curKey
}

func (c *inboxController) isBatchSelectionBlockedPeek() bool {
	if c.batchSubmitting.Peek() || c.listResetInFlight || c.searchDebouncePending.Peek() {
		return true
	}
	curKey := c.currentFilterKey()
	if strings.TrimSpace(c.searchInput.Peek()) != curKey.query {
		return true
	}
	return c.listItemsFilterKey.Peek() != curKey
}

func (c *inboxController) init() {
	if onInboxControllerCreated != nil {
		onInboxControllerCreated(c)
	}
	if c.opts.viewHandle != nil {
		c.opts.viewHandle.attach(c)
	}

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
		var changedKindSources map[string]struct{}
		for _, ev := range events {
			if domain.IsDeliveryEvent(ev.Type) {
				hasDelivery = true
			}
			if ev.Type == domain.EventMessageReceived ||
				ev.Type == domain.EventEntityObserved ||
				ev.Type == domain.EventEntityResurfaced {
				if ev.SourceID != "" {
					if changedKindSources == nil {
						changedKindSources = make(map[string]struct{})
					}
					changedKindSources[ev.SourceID] = struct{}{}
				}
			}
		}
		if len(changedKindSources) > 0 {
			c.markSourceKindsDirty(changedKindSources, false)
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
	unsubRetention := c.svc.OnRetentionPruned(func(summary domain.RetentionRunSummary) {
		if c.closed.Load() || (summary.EntitiesDeleted <= 0 && summary.MessagesDeleted <= 0) {
			return
		}
		c.retentionPruneGen.Add(1)
		c.markSourceKindsDirty(nil, true)
		if !c.ready.Load() {
			c.pendingReload.Store(true)
			c.pendingDeliveryReload.Store(true)
			if !c.ready.Load() {
				return
			}
			if c.pendingReload.Swap(false) {
				c.scheduleInboxEventBusRefresh()
			}
			if c.pendingDeliveryReload.Swap(false) {
				if c.deliveryReloadQueued.CompareAndSwap(false, true) {
					c.uiCtx.Post(c.handleDeliveryEventBusUpdate)
				}
			}
			return
		}
		c.scheduleInboxEventBusRefresh()
		if c.deliveryReloadQueued.CompareAndSwap(false, true) {
			c.uiCtx.Post(c.handleDeliveryEventBusUpdate)
		}
	})
	unsubShutdown := c.svc.RegisterShutdownHook(func(ctx context.Context) {
		c.Close()
		c.waitBackground(ctx)
	})
	mygoui.OnCleanup(func() {
		unsubShutdown()
		c.Close()
		unsubInbox()
		unsubDeliveryEvents()
		unsubMCP()
		unsubPluginState()
		unsubRetention()
	})

	if c.opts.afterSubscribe != nil {
		c.opts.afterSubscribe()
	}

	initialList := c.queryListPagesCtx(context.Background(), GroupUntriaged, false, "", "", "", "", 1)
	initialCat := c.loadSourcesAndPluginCountCtx(context.Background(), initialList.entities, "")
	c.cachedPluginSources = initialCat.pluginSources
	c.activeFilterKey = inboxFilterKey{group: GroupUntriaged}
	initialLabels := collectKnownLabels(initialList.entities, nil)

	if c.opts.afterInitialLoad != nil {
		c.opts.afterInitialLoad()
	}

	c.activeSection = mygoui.NewSignal(SectionInbox)
	c.mcpStatus = mygoui.NewSignalFunc(c.svc.MCPStatus(), mcpStatusEqual)
	c.pluginCount = mygoui.NewSignal(initialCat.pluginCount)
	c.sourcePluginCount = mygoui.NewSignal(initialCat.sourcePluginCount)
	c.reapprovalCount = mygoui.NewSignal(initialCat.reapprovalCount)
	c.sourceOptions = mygoui.NewSignalFunc(initialCat.options, slices.Equal)
	c.sourceCatalog = mygoui.NewSignalFunc(initialCat.catalog, maps.Equal)
	c.knownLabels = mygoui.NewSignalFunc(initialLabels, slices.Equal[[]string])

	c.activeGroup = mygoui.NewSignal(GroupUntriaged)
	c.unreadOnly = mygoui.NewSignal(false)
	c.sourceFilter = mygoui.NewSignal("")
	c.kindFilter = mygoui.NewSignal("")
	c.activeKindFallbackLabel = mygoui.NewSignal("")
	c.availableKinds = mygoui.NewSignalFunc([]kindFilterOption{}, slices.Equal)
	c.labelFilter = mygoui.NewSignal("")
	c.labelFilterInput = mygoui.NewSignal("")
	c.showLabelFilterUI = mygoui.NewSignal(false)
	c.searchInput = mygoui.NewSignal("")
	c.activeSearchQuery = mygoui.NewSignal("")
	c.searchDebouncePending = mygoui.NewSignal(false)

	c.batchMode = mygoui.NewSignal(false)
	c.batchSelected = mygoui.NewSignalFunc(map[string]int64{}, maps.Equal)
	c.batchSubmitting = mygoui.NewSignal(false)
	c.batchFeedback = mygoui.NewSignal("")
	c.batchError = mygoui.NewSignal("")
	c.batchNotice = mygoui.NewSignal("")

	c.listState = mygoui.NewSignalFunc(initialList, inboxListStateEqual)
	c.listItemsFilterKey = mygoui.NewSignal(inboxFilterKey{group: GroupUntriaged})
	c.listResetInFlightSig = mygoui.NewSignal(false)

	c.selectedEntityID = mygoui.NewSignal("")
	c.selectedMessageID = mygoui.NewSignal("")
	c.detail = mygoui.NewSignalFunc(detailState{}, detailStateEqual)
	c.bodyContent = mygoui.NewSignal("")
	c.serverLatest = mygoui.NewSignalFunc[*domain.Entity](nil, entityPtrEqual)
	c.timelineExpanded = mygoui.NewSignal(true)
	c.loadingMoreObs = mygoui.NewSignal(false)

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
	c.staleObservationNotice = mygoui.NewSignal("")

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
		c.generalSettings.RefreshRetentionSettings()
	}
	c.activeSection.Set(sec)
	switch sec {
	case SectionDeliveries:
		if c.deliveries != nil {
			c.deliveries.OnSectionEntered()
		}
	case SectionPlugins:
		if c.plugins != nil {
			c.plugins.Refresh(false)
		}
	case SectionGeneral:
		if c.generalSettings != nil {
			c.generalSettings.RefreshAutostartStatus(false)
			c.generalSettings.RefreshNetworkSettings()
			c.generalSettings.RefreshRetentionSettings()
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

func (c *inboxController) buildEntityListInput(group InboxGroup, unreadOnly bool, sourceKey, kind, label, query string, cursor *string) domain.EntityListInput {
	spec := groupSpecByID(group)
	in := domain.EntityListInput{
		TriageStatus: domain.Ptr(spec.TriageStatus),
		TriagedBy:    spec.TriagedBy,
		Query:        query,
		Limit:        domain.Ptr(c.pageLimit),
		Cursor:       cursor,
	}
	if unreadOnly {
		in.ReadStatus = domain.Ptr(domain.ReadStatusUnread)
	}
	if sourceKey != "" {
		in.SourceKey = domain.Ptr(sourceKey)
	}
	if kind != "" {
		in.Kind = domain.Ptr(kind)
	}
	if label != "" {
		// Exact lossless label filter — never trim.
		in.Label = domain.Ptr(label)
	}
	return in
}

func (c *inboxController) listEntitiesFn(ctx context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
	if c.opts.listEntities != nil {
		return c.opts.listEntities(ctx, in)
	}
	return c.svc.ListEntities(ctx, in)
}

func (c *inboxController) getEntityFn(ctx context.Context, in domain.EntityGetInput) (domain.EntityGetOutput, error) {
	if c.opts.getEntity != nil {
		return c.opts.getEntity(ctx, in)
	}
	return c.svc.GetEntity(ctx, in)
}

func (c *inboxController) getMessageFn(ctx context.Context, messageID string) (domain.MessageGetOutput, error) {
	if c.opts.getMessage != nil {
		return c.opts.getMessage(ctx, messageID)
	}
	return c.svc.GetMessage(ctx, messageID)
}

func (c *inboxController) listPluginsFn(ctx context.Context, kind *domain.PluginKind) ([]domain.PluginInstance, error) {
	if c.opts.listPlugins != nil {
		return c.opts.listPlugins(ctx, kind)
	}
	return c.svc.ListPlugins(ctx, kind)
}

func (c *inboxController) listSourcesFn(ctx context.Context, in domain.SourceListInput) ([]domain.Source, error) {
	if c.opts.listSources != nil {
		return c.opts.listSources(ctx, in)
	}
	return c.svc.ListSources(ctx, in)
}

func (c *inboxController) listKindsBySourceFn(ctx context.Context, sourceKey string) ([]string, error) {
	if c.opts.listKindsBySource != nil {
		return c.opts.listKindsBySource(ctx, sourceKey)
	}
	return c.svc.EntityListKindsBySource(ctx, sourceKey)
}

func (c *inboxController) queryListPagesCtx(ctx context.Context, group InboxGroup, unreadOnly bool, sourceKey, kind, label, query string, pages int) inboxListState {
	if pages < 1 {
		pages = 1
	}
	var (
		all        []domain.EntityListItem
		seen       = make(map[string]struct{})
		cursor     *string
		nextCursor *string
	)
	for page := 0; page < pages; page++ {
		out, err := c.listEntitiesFn(ctx, c.buildEntityListInput(group, unreadOnly, sourceKey, kind, label, query, cursor))
		if err != nil {
			return inboxListState{
				errMsg: "读取收件箱失败：" + sanitizeUserVisibleSummary(err.Error()),
			}
		}
		for _, item := range out.Entities {
			if _, ok := seen[item.ID]; !ok {
				seen[item.ID] = struct{}{}
				all = append(all, item)
			}
		}
		nextCursor = out.NextCursor
		if nextCursor == nil {
			break
		}
		cursor = nextCursor
	}
	return inboxListState{
		entities:   all,
		nextCursor: nextCursor,
	}
}

type sourceCatalogSnapshot struct {
	options           []sourceOption
	pluginSources     []sourceOption
	catalog           map[string]sourceDisplayInfo
	pluginCount       int
	sourcePluginCount int
	reapprovalCount   int
	pluginsOK         bool
	sourcesOK         bool
}

func (c *inboxController) loadSourcesAndPluginCountCtx(ctx context.Context, entities []domain.EntityListItem, activeFilter string) sourceCatalogSnapshot {
	catalog := make(map[string]sourceDisplayInfo)
	var pluginSources []sourceOption
	var pluginCount int
	var sourcePluginCount int
	var reapprovalCount int
	pluginsOK := false
	sourcesOK := false

	enabledInstances := make(map[string]bool)
	instanceDisplayNames := make(map[string]string)
	if allPlugins, err := c.listPluginsFn(ctx, nil); err == nil {
		pluginsOK = true
		pluginCount = len(allPlugins)
		for _, inst := range allPlugins {
			if inst.Status == domain.PluginStatusReapprovalRequired {
				reapprovalCount++
			}
			if inst.Kind == domain.PluginKindSource {
				sourcePluginCount++
				if inst.Enabled {
					enabledInstances[inst.InstanceID] = true
				}
				if strings.TrimSpace(inst.DisplayName) != "" {
					instanceDisplayNames[inst.InstanceID] = inst.DisplayName
				}
			}
		}
	}

	if allSources, err := c.listSourcesFn(ctx, domain.SourceListInput{}); err == nil {
		sourcesOK = true
		for _, src := range allSources {
			name := strings.TrimSpace(src.DisplayName)
			if name == "" && src.BoundInstanceID != nil {
				name = instanceDisplayNames[*src.BoundInstanceID]
			}
			if name == "" {
				name = src.SourceKey
			}
			boundInstanceID := ""
			if src.BoundInstanceID != nil {
				boundInstanceID = strings.TrimSpace(*src.BoundInstanceID)
			}
			info := sourceDisplayInfo{
				DisplayName:     name,
				Status:          src.Status,
				PluginID:        src.PluginID,
				BoundInstanceID: boundInstanceID,
			}
			catalog[src.SourceKey] = info

			if pluginsOK && src.Status == domain.SourceStatusActive && src.BoundInstanceID != nil && enabledInstances[*src.BoundInstanceID] {
				pluginSources = append(pluginSources, sourceOption{
					ID:          src.SourceKey,
					DisplayName: name,
					FromPlugin:  true,
					Tombstoned:  false,
				})
			}
		}
	}

	options := buildSourceOptions(pluginSources, catalog, entities, activeFilter)
	return sourceCatalogSnapshot{
		options:           options,
		pluginSources:     pluginSources,
		catalog:           catalog,
		pluginCount:       pluginCount,
		sourcePluginCount: sourcePluginCount,
		reapprovalCount:   reapprovalCount,
		pluginsOK:         pluginsOK,
		sourcesOK:         sourcesOK,
	}
}

func buildSourceOptions(
	pluginSources []sourceOption,
	catalog map[string]sourceDisplayInfo,
	entities []domain.EntityListItem,
	activeFilter string,
) []sourceOption {
	seen := make(map[string]sourceOption, len(pluginSources)+len(entities)+1)
	for _, opt := range pluginSources {
		seen[opt.ID] = opt
	}
	resolveOpt := func(sourceKey, fallbackName string) sourceOption {
		name := strings.TrimSpace(fallbackName)
		tombstoned := false
		if info, ok := catalog[sourceKey]; ok {
			if strings.TrimSpace(info.DisplayName) != "" {
				name = info.DisplayName
			}
			tombstoned = info.IsUninstalledPlugin()
		}
		if name == "" {
			name = sourceKey
		}
		return sourceOption{
			ID:          sourceKey,
			DisplayName: name,
			FromPlugin:  false,
			Tombstoned:  tombstoned,
		}
	}
	for _, ent := range entities {
		if ent.SourceKey == "" {
			continue
		}
		if _, ok := seen[ent.SourceKey]; !ok {
			seen[ent.SourceKey] = resolveOpt(ent.SourceKey, ent.SourceDisplayName)
		}
	}
	if activeFilter != "" {
		if _, ok := seen[activeFilter]; !ok {
			seen[activeFilter] = resolveOpt(activeFilter, "")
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
		if out[i].Tombstoned != out[j].Tombstoned {
			return !out[i].Tombstoned
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func resolveSourceDisplayFromCatalog(catalog map[string]sourceDisplayInfo, sourceKey, fallbackDisplayName string) (name string, tombstoned bool) {
	if info, ok := catalog[sourceKey]; ok {
		name = strings.TrimSpace(info.DisplayName)
		tombstoned = info.IsUninstalledPlugin()
	}
	if name == "" {
		name = strings.TrimSpace(fallbackDisplayName)
	}
	if name == "" {
		name = sourceKey
	}
	return name, tombstoned
}

func (c *inboxController) resolveSourceDisplayReactive(sourceKey, fallbackDisplayName string) (string, bool) {
	if c == nil || c.sourceCatalog == nil {
		if strings.TrimSpace(fallbackDisplayName) != "" {
			return fallbackDisplayName, false
		}
		return sourceKey, false
	}
	return resolveSourceDisplayFromCatalog(c.sourceCatalog.Get(), sourceKey, fallbackDisplayName)
}

func (c *inboxController) resolveSourceDisplayPeek(sourceKey, fallbackDisplayName string) (string, bool) {
	if c == nil || c.sourceCatalog == nil {
		if strings.TrimSpace(fallbackDisplayName) != "" {
			return fallbackDisplayName, false
		}
		return sourceKey, false
	}
	return resolveSourceDisplayFromCatalog(c.sourceCatalog.Peek(), sourceKey, fallbackDisplayName)
}

func (c *inboxController) applySourceCatalogSnapshot(snap sourceCatalogSnapshot, entities []domain.EntityListItem) {
	if snap.pluginsOK {
		c.pluginCount.Set(snap.pluginCount)
		c.sourcePluginCount.Set(snap.sourcePluginCount)
		c.reapprovalCount.Set(snap.reapprovalCount)
	}
	effectiveCatalog := c.sourceCatalog.Peek()
	if snap.sourcesOK {
		effectiveCatalog = snap.catalog
		c.sourceCatalog.Set(snap.catalog)
	}
	effectivePluginSources := c.cachedPluginSources
	if snap.pluginsOK && snap.sourcesOK {
		effectivePluginSources = snap.pluginSources
		c.cachedPluginSources = snap.pluginSources
	}
	c.sourceOptions.Set(buildSourceOptions(effectivePluginSources, effectiveCatalog, entities, c.sourceFilter.Peek()))

	var detailEnt *domain.Entity
	if det := c.detail.Peek(); det.loaded {
		e := det.entity
		detailEnt = &e
		// Refresh detail header display name / tombstoned status if the source catalog changed.
		dispName, tomb := resolveSourceDisplayFromCatalog(effectiveCatalog, det.entity.SourceKey, det.sourceDisplayName)
		if dispName != det.sourceDisplayName || tomb != det.sourceTombstoned {
			updatedDet := det
			updatedDet.sourceDisplayName = dispName
			updatedDet.sourceTombstoned = tomb
			c.detail.Set(updatedDet)
		}
	}
	c.knownLabels.Set(collectKnownLabels(entities, detailEnt))
}

func (c *inboxController) syncDerivedCatalogs(entities []domain.EntityListItem) {
	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	defer cancel()
	snap := c.loadSourcesAndPluginCountCtx(ctx, entities, c.sourceFilter.Peek())
	c.applySourceCatalogSnapshot(snap, entities)
}

// syncEntityDerivedCatalogs updates entity-derived source options and known labels using
// the cached plugin & source catalog without redundantly querying ListPlugins on inbox bursts.
func (c *inboxController) syncEntityDerivedCatalogs(entities []domain.EntityListItem, refreshedCatalog map[string]sourceDisplayInfo) {
	cat := c.sourceCatalog.Peek()
	if refreshedCatalog != nil {
		cat = refreshedCatalog
		c.sourceCatalog.Set(refreshedCatalog)
	}
	c.sourceOptions.Set(buildSourceOptions(c.cachedPluginSources, cat, entities, c.sourceFilter.Peek()))

	var detailEnt *domain.Entity
	if det := c.detail.Peek(); det.loaded {
		e := det.entity
		detailEnt = &e
	}
	c.knownLabels.Set(collectKnownLabels(entities, detailEnt))
}

func (c *inboxController) notifyInitialInboxReady(state inboxListState) {
	if c.opts.OnInitialInboxReady == nil || state.errMsg != "" {
		return
	}
	if !c.initialInboxReadyOnce.CompareAndSwap(false, true) {
		return
	}
	loadedCount := len(state.entities)
	cb := c.opts.OnInitialInboxReady
	c.uiCtx.Post(func() {
		if c.closed.Load() {
			return
		}
		cb(loadedCount)
	})
}

// Close marks the inbox controller closed, cancels background contexts and retry timers,
// and unregisters it from the active test controller set.
func (c *inboxController) Close() {
	if c.closed.Swap(true) {
		return
	}
	if onInboxControllerClosed != nil {
		onInboxControllerClosed(c)
	}
	if c.plugins != nil {
		c.plugins.Close()
	}
	c.bgCancel()
	c.stopInboxRetryTimer()
	c.stopSearchDebounceTimer()
	c.inboxReloadQueued.Store(false)
	c.inboxReloadInFlight.Store(false)
	c.detailRefreshPending.Store(false)
	c.kindsDirtyMu.Lock()
	c.kindsDirtyAll = false
	c.kindsDirtySources = nil
	c.kindsRefreshQueued.Store(false)
	c.kindsDirtyMu.Unlock()
	c.notifyAsyncWake()
}

const maxKindFilterLabelRunes = 48

func sanitizeKindLabelText(raw string, maxRunes int) string {
	// Strip every control character (including \x00-\x1f, \t, \r, \n, \x7f, and Unicode C1 controls)
	// after redaction; never fall back to unsanitized raw text.
	redacted := sanitizeUntrustedText(raw)
	var b strings.Builder
	b.Grow(len(redacted))
	for _, r := range redacted {
		if r == 0 || (r >= 0 && r < 0x20) || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	if clean == "" {
		return ""
	}
	return truncateForPill(clean, maxRunes)
}

func buildKindFilterOptions(kinds []string, kindLabels map[string]string) []kindFilterOption {
	if len(kinds) == 0 {
		return []kindFilterOption{}
	}
	seen := make(map[string]struct{}, len(kinds))
	sortedKinds := make([]string, 0, len(kinds))
	for _, k := range kinds {
		normalized, err := domain.ValidateEntityKind(k)
		if err != nil || normalized != k {
			// Skip malformed or unqueryable historical/third-party kinds so the UI never
			// renders a filter pill that would fail EntityList validation on click.
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		sortedKinds = append(sortedKinds, k)
	}
	sort.Strings(sortedKinds)

	out := make([]kindFilterOption, 0, len(sortedKinds))
	for _, k := range sortedKinds {
		label := ""
		if len(kindLabels) > 0 {
			if declared := strings.TrimSpace(kindLabels[k]); declared != "" {
				label = sanitizeKindLabelText(declared, maxKindFilterLabelRunes)
			}
		}
		if label == "" {
			label = sanitizeKindLabelText(k, maxKindFilterLabelRunes)
		}
		if label == "" {
			continue
		}
		out = append(out, kindFilterOption{
			Kind:  k,
			Label: label,
		})
	}
	return out
}

// resolveKindLabelsForSourceCtx builds the merged kind -> display label map for sourceKey
// without any hardcoded plugin literals:
//  1. Bound installed instance approved_manifest.kind_labels (highest priority)
//  2. Official catalog Manifest.KindLabels keyed by Source.PluginID (fallback for legacy/tombstoned sources)
//  3. Missing keys fall back to sanitized raw kind in buildKindFilterOptions.
func (c *inboxController) resolveKindLabelsForSourceCtx(
	ctx context.Context,
	sourceKey string,
	knownCatalog map[string]sourceDisplayInfo,
) map[string]string {
	var pluginID, boundInstanceID string
	if src, err := c.svc.GetSource(ctx, sourceKey); err == nil {
		pluginID = strings.TrimSpace(src.PluginID)
		if src.BoundInstanceID != nil {
			boundInstanceID = strings.TrimSpace(*src.BoundInstanceID)
		}
	} else if info, ok := knownCatalog[sourceKey]; ok {
		pluginID = strings.TrimSpace(info.PluginID)
		boundInstanceID = strings.TrimSpace(info.BoundInstanceID)
	}

	var instanceLabels map[string]string
	if boundInstanceID != "" {
		if inst, err := c.svc.GetPlugin(ctx, boundInstanceID); err == nil {
			if pluginID == "" {
				pluginID = strings.TrimSpace(inst.PluginID)
			}
			if manifest := decodePluginManifest(inst.ApprovedManifestJSON); manifest != nil && len(manifest.KindLabels) > 0 {
				instanceLabels = manifest.KindLabels
			}
		}
	}

	var catalogLabels map[string]string
	if pluginID != "" {
		foundInAppCatalog := false
		if c.svc != nil {
			for _, item := range c.svc.ListOfficialCatalog() {
				if item.ID == pluginID {
					if len(item.Manifest.KindLabels) > 0 {
						catalogLabels = item.Manifest.KindLabels
					}
					foundInAppCatalog = true
					break
				}
			}
		}
		if !foundInAppCatalog {
			if item, ok := official.OfficialCatalog().Get(pluginID); ok && len(item.Manifest.KindLabels) > 0 {
				catalogLabels = item.Manifest.KindLabels
			}
		}
	}

	if len(instanceLabels) == 0 && len(catalogLabels) == 0 {
		return nil
	}
	merged := make(map[string]string, len(catalogLabels)+len(instanceLabels))
	for k, v := range catalogLabels {
		if strings.TrimSpace(v) != "" {
			merged[k] = v
		}
	}
	for k, v := range instanceLabels {
		if strings.TrimSpace(v) != "" {
			merged[k] = v
		}
	}
	return merged
}

func (c *inboxController) effectiveKindFilterOptionsReactive() []kindFilterOption {
	avail := c.availableKinds.Get()
	activeKind := c.kindFilter.Get()
	if activeKind == "" {
		return avail
	}
	for _, opt := range avail {
		if opt.Kind == activeKind {
			return avail
		}
	}
	label := c.activeKindFallbackLabel.Get()
	if label == "" {
		label = sanitizeKindLabelText(activeKind, maxKindFilterLabelRunes)
	}
	if label == "" {
		label = "已选类型"
	}
	merged := make([]kindFilterOption, 0, len(avail)+1)
	merged = append(merged, avail...)
	merged = append(merged, kindFilterOption{
		Kind:  activeKind,
		Label: label,
	})
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].Kind < merged[j].Kind
	})
	return merged
}

func (c *inboxController) waitBackground(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		c.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// SelectEntity asynchronously loads the entity's latest head snapshot and observation timeline
// WITHOUT automatically marking it read. Switching entities preserves any unsaved draft for the
// previous entity and restores any existing unsaved draft for entityID.
func (c *inboxController) SelectEntity(entityID string) {
	c.SelectEntityObservation(entityID, "")
}

// SelectEntityObservation selects entityID and displays targetMessageID (or entity head when empty)
// asynchronously with detailReqGen out-of-order protection and strict cross-entity isolation.
func (c *inboxController) SelectEntityObservation(entityID, targetMessageID string) {
	if entityID == "" || c.closed.Load() {
		return
	}
	if activeKind := c.kindFilter.Peek(); activeKind != "" {
		// Reject clicks on stale rows from a previous kindFilter while reload is in flight.
		for _, item := range c.listState.Peek().entities {
			if item.ID == entityID {
				if item.HeadKind != activeKind {
					return
				}
				break
			}
		}
		if det := c.detail.Peek(); det.loaded && det.entity.ID == entityID && det.headMessage.Kind != activeKind {
			return
		}
	}
	prevEntityID := c.selectedEntityID.Peek()
	if !c.userDetailInFlight && prevEntityID == entityID {
		det := c.detail.Peek()
		wantMsg := targetMessageID
		if wantMsg == "" && det.loaded {
			wantMsg = det.entity.HeadMessageID
		}
		if det.loaded && det.errMsg == "" && wantMsg != "" && det.viewingMessage.ID == wantMsg && c.selectedMessageID.Peek() == wantMsg {
			return
		}
	}

	if c.detailCancel != nil {
		c.detailCancel()
		c.detailCancel = nil
	}
	gen := c.bumpDetailReqGen()
	c.userDetailInFlight = true
	c.activeUserDetailGen = gen

	c.selectedEntityID.Set(entityID)
	c.selectedMessageID.Set(targetMessageID)
	if prevEntityID != entityID {
		// Synchronously clear the previous entity's detail & body so background refreshes,
		// triage submissions, and manual dispatches can never target the old entity during load.
		c.detail.Set(detailState{loaded: false})
		c.bodyContent.Set("")
		c.serverLatest.Set(nil)
	}

	knownCatalog := maps.Clone(c.sourceCatalog.Peek())
	snapPruneGen := c.retentionPruneGen.Load()
	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	c.detailCancel = cancel

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()
		res := c.fetchDetailAsyncPayload(ctx, entityID, targetMessageID, defaultDetailObservationsLimit, targetMessageID == "", knownCatalog)
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if gen == c.activeUserDetailGen {
				c.userDetailInFlight = false
				defer c.flushPendingDetailRefresh()
			}
			if c.closed.Load() || gen != c.detailReqGen || c.selectedEntityID.Peek() != entityID {
				return
			}
			c.applySelectedEntityDetailResult(res, entityID, targetMessageID, snapPruneGen)
		})
		c.notifyAsyncWake()
	}()
}

func (c *inboxController) applySelectedEntityDetailResult(res asyncDetailResult, targetEntityID, targetMessageID string, snapPruneGen uint64) {
	if c.selectedEntityID.Peek() != targetEntityID {
		return
	}
	if res.err != nil {
		c.selectedEntityID.Set(res.entityID)
		c.detail.Set(detailState{
			loaded: false,
			errMsg: "加载事项详情失败：" + sanitizeUserVisibleSummary(res.err.Error()),
		})
		c.bodyContent.Set("")
		return
	}

	ent := res.entOut.Entity.Clone()
	headMsg := res.entOut.HeadMessage.Clone()
	viewMsg := res.msgOut.Message.Clone()

	// Hard invariant checks: discard any mismatched entity or observation snapshot.
	if ent.ID == "" || ent.ID != targetEntityID || viewMsg.EntityID != ent.ID {
		return
	}
	if targetMessageID != "" && !res.fellBackToHead && viewMsg.ID != targetMessageID {
		return
	}
	if activeKind := c.kindFilter.Peek(); activeKind != "" && headMsg.Kind != activeKind {
		c.clearDetailSelectionForFilterChange()
		return
	}

	obs := cloneObservations(res.entOut.Observations)

	dispName, tomb := c.resolveSourceDisplayPeek(ent.SourceKey, "")
	if res.sourceInfo != nil {
		dispName = res.sourceInfo.DisplayName
		tomb = res.sourceInfo.IsUninstalledPlugin()
	}

	c.actionFeedback.Set("")
	c.actionError.Set("")
	c.labelError.Set("")
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")
	if c.deliveries != nil {
		c.deliveries.dispatchFeedback.Set("")
		c.deliveries.dispatchError.Set("")
		c.deliveries.refreshTargetCatalog()
	}

	c.serverLatest.Set(&ent)
	c.selectedEntityID.Set(ent.ID)
	c.selectedMessageID.Set(viewMsg.ID)
	c.bodyContent.Set(viewMsg.Content)
	c.detail.Set(detailState{
		loaded:              true,
		entity:              ent,
		headMessage:         headMsg,
		viewingMessage:      viewMsg,
		observations:        obs,
		hasMoreObservations: res.entOut.HasMoreObservations,
		nextBeforeSeq:       clonePtr(res.entOut.NextBeforeSeq),
		deliveries:          res.msgOut.Deliveries,
		sourceDisplayName:   dispName,
		sourceTombstoned:    tomb,
	})
	if snapPruneGen > c.appliedRetentionPruneGen {
		c.appliedRetentionPruneGen = snapPruneGen
	}

	if draft, exists := c.drafts[ent.ID]; exists && draft.HasPendingEdits() {
		if !draft.IsDirty() && (ent.TriageRevision != draft.BaseRevision || ent.ObservationSeq != draft.BaseObservationSeq) {
			draft.RebaseFromServer(ent, true)
		}
		c.applyDraftToEditor(draft)
		if draft.IsDirty() && ent.ObservationSeq > draft.BaseObservationSeq {
			c.staleObservationNotice.Set(fmt.Sprintf(
				"该事项已有新观测（#%d），当前编辑基于快照 #%d，本地草稿已保留。",
				ent.ObservationSeq,
				draft.BaseObservationSeq,
			))
		}
		if draft.IsDirty() && ent.TriageRevision != draft.BaseRevision {
			c.serverUpdateNotice.Set(fmt.Sprintf(
				"此事项在服务端已更新至版本 #%d（%s · %s），已恢复你未保存的本地草稿。",
				ent.TriageRevision,
				formatTriageActorLabel(ent.TriagedBy),
				formatTriageStatusLabel(ent.TriageStatus),
			))
		}
	} else {
		delete(c.drafts, ent.ID)
		c.syncEditorFromEntity(ent)
	}
	c.syncEntityDerivedCatalogs(c.listState.Peek().entities, nil)
}

// SelectObservation switches the currently viewed immutable observation snapshot within the
// selected entity without losing any unsaved entity triage draft.
func (c *inboxController) SelectObservation(messageID string) {
	if messageID == "" || c.closed.Load() {
		return
	}
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	entityID := det.entity.ID
	if c.selectedEntityID.Peek() != entityID {
		return
	}
	if !c.userDetailInFlight && det.viewingMessage.ID == messageID && c.selectedMessageID.Peek() == messageID {
		return
	}

	if c.detailCancel != nil {
		c.detailCancel()
		c.detailCancel = nil
	}
	gen := c.bumpDetailReqGen()
	c.selectedMessageID.Set(messageID)

	// If the requested snapshot is already rendered (e.g. fast click #12 -> #10 -> #12 while #10 is in flight),
	// bumping detailReqGen & cancelling detailCancel guarantees the superseded request is discarded cleanly,
	// and any skipped background detail refresh is flushed immediately (R7).
	if det.viewingMessage.ID == messageID && det.viewingMessage.EntityID == entityID {
		c.userDetailInFlight = false
		c.activeUserDetailGen = gen
		c.flushPendingDetailRefresh()
		return
	}

	c.userDetailInFlight = true
	c.activeUserDetailGen = gen
	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	c.detailCancel = cancel

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()
		msgOut, err := c.getMessageFn(ctx, messageID)
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if gen == c.activeUserDetailGen {
				c.userDetailInFlight = false
				defer c.flushPendingDetailRefresh()
			}
			if c.closed.Load() || gen != c.detailReqGen || c.selectedEntityID.Peek() != entityID || c.selectedMessageID.Peek() != messageID {
				return
			}
			curDet := c.detail.Peek()
			if !curDet.loaded || curDet.entity.ID != entityID {
				return
			}
			if err != nil {
				if curDet.viewingMessage.ID != "" && curDet.viewingMessage.EntityID == entityID {
					c.selectedMessageID.Set(curDet.viewingMessage.ID)
				}
				c.actionError.Set("加载历史观测快照失败：" + sanitizeUntrustedText(err.Error()))
				return
			}
			viewMsg := msgOut.Message.Clone()
			if viewMsg.EntityID != entityID || viewMsg.ID != messageID {
				return
			}
			c.actionError.Set("")
			if c.deliveries != nil {
				c.deliveries.dispatchFeedback.Set("")
				c.deliveries.dispatchError.Set("")
			}
			c.selectedMessageID.Set(viewMsg.ID)
			c.bodyContent.Set(viewMsg.Content)
			nextDet := curDet
			nextDet.viewingMessage = viewMsg
			nextDet.deliveries = msgOut.Deliveries
			c.detail.Set(nextDet)
		})
		c.notifyAsyncWake()
	}()
}

// ReturnToLatestObservation jumps back to the selected entity's latest head observation.
func (c *inboxController) ReturnToLatestObservation() {
	det := c.detail.Peek()
	if !det.loaded || det.entity.HeadMessageID == "" {
		return
	}
	c.SelectObservation(det.entity.HeadMessageID)
}

// AdoptLatestObservationForDraft asynchronously loads the entity's latest observation snapshot and
// advances draft.BaseObservationSeq ONLY after the latest observation successfully loads into the detail view.
func (c *inboxController) AdoptLatestObservationForDraft() {
	if c.closed.Load() {
		return
	}
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	entityID := det.entity.ID
	if c.selectedEntityID.Peek() != entityID {
		return
	}
	obsLimit := defaultDetailObservationsLimit
	if len(det.observations) > obsLimit {
		obsLimit = len(det.observations)
	}

	if c.detailCancel != nil {
		c.detailCancel()
		c.detailCancel = nil
	}
	gen := c.bumpDetailReqGen()
	c.userDetailInFlight = true
	c.activeUserDetailGen = gen
	knownCatalog := maps.Clone(c.sourceCatalog.Peek())

	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	c.detailCancel = cancel

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()
		res := c.fetchDetailAsyncPayload(ctx, entityID, "", obsLimit, true, knownCatalog)
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if gen == c.activeUserDetailGen {
				c.userDetailInFlight = false
				defer c.flushPendingDetailRefresh()
			}
			if c.closed.Load() || gen != c.detailReqGen || c.selectedEntityID.Peek() != entityID {
				return
			}
			if res.err != nil {
				// Failure/timeout MUST preserve original BaseObservationSeq and staleObservationNotice.
				c.actionFeedback.Set("")
				c.actionError.Set("切换至最新快照失败：" + sanitizeUntrustedText(res.err.Error()))
				return
			}
			freshEnt := res.entOut.Entity.Clone()
			freshHead := res.entOut.HeadMessage.Clone()
			freshViewing := res.msgOut.Message.Clone()
			if freshEnt.ID != entityID || freshViewing.EntityID != entityID {
				return
			}

			dispName, tomb := c.resolveSourceDisplayPeek(freshEnt.SourceKey, "")
			if res.sourceInfo != nil {
				dispName = res.sourceInfo.DisplayName
				tomb = res.sourceInfo.IsUninstalledPlugin()
			}

			c.serverLatest.Set(&freshEnt)
			c.selectedMessageID.Set(freshViewing.ID)
			c.bodyContent.Set(freshViewing.Content)
			c.detail.Set(detailState{
				loaded:              true,
				entity:              freshEnt,
				headMessage:         freshHead,
				viewingMessage:      freshViewing,
				observations:        cloneObservations(res.entOut.Observations),
				hasMoreObservations: res.entOut.HasMoreObservations,
				nextBeforeSeq:       clonePtr(res.entOut.NextBeforeSeq),
				deliveries:          res.msgOut.Deliveries,
				sourceDisplayName:   dispName,
				sourceTombstoned:    tomb,
			})
			if d := c.drafts[entityID]; d != nil {
				d.BaseObservationSeq = freshEnt.ObservationSeq
			}
			c.staleObservationNotice.Set("")
			c.actionError.Set("")
			c.actionFeedback.Set(fmt.Sprintf("已切换至最新观测快照 #%d，本地草稿已保留", freshEnt.ObservationSeq))
		})
		c.notifyAsyncWake()
	}()
}

// LoadEarlierObservations pages earlier observations (before_observation_seq) into the timeline.
func (c *inboxController) LoadEarlierObservations() {
	if c.closed.Load() || c.loadingMoreObs.Peek() {
		return
	}
	det := c.detail.Peek()
	if !det.loaded || !det.hasMoreObservations || det.nextBeforeSeq == nil {
		return
	}
	entityID := det.entity.ID
	beforeSeq := *det.nextBeforeSeq
	gen := c.detailReqGen
	obsGen := c.bumpEarlierObsReqGen()
	c.loadingMoreObs.Set(true)

	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()
		out, err := c.getEntityFn(ctx, domain.EntityGetInput{
			EntityID:             entityID,
			ObservationsLimit:    domain.Ptr(defaultDetailObservationsLimit),
			BeforeObservationSeq: &beforeSeq,
		})
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if obsGen == c.earlierObsReqGen {
				c.loadingMoreObs.Set(false)
			}
			if c.closed.Load() || obsGen != c.earlierObsReqGen || gen != c.detailReqGen || c.selectedEntityID.Peek() != entityID {
				return
			}
			if err != nil {
				c.actionError.Set("加载更早观测失败：" + sanitizeUntrustedText(err.Error()))
				return
			}
			curDet := c.detail.Peek()
			if !curDet.loaded || curDet.entity.ID != entityID || !curDet.hasMoreObservations || curDet.nextBeforeSeq == nil || *curDet.nextBeforeSeq != beforeSeq {
				return
			}
			seen := make(map[string]struct{}, len(curDet.observations)+len(out.Observations))
			merged := make([]domain.EntityObservationSummary, 0, len(curDet.observations)+len(out.Observations))
			for _, o := range curDet.observations {
				seen[o.MessageID] = struct{}{}
				merged = append(merged, o)
			}
			for _, o := range out.Observations {
				if _, exists := seen[o.MessageID]; !exists {
					seen[o.MessageID] = struct{}{}
					merged = append(merged, o)
				}
			}
			nextDet := curDet
			nextDet.observations = merged
			nextDet.hasMoreObservations = out.HasMoreObservations
			nextDet.nextBeforeSeq = clonePtr(out.NextBeforeSeq)
			c.detail.Set(nextDet)
		})
		c.notifyAsyncWake()
	}()
}

// SelectAdjacentEntity moves selection down (+1) or up (-1) in the current entity list.
func (c *inboxController) SelectAdjacentEntity(delta int) {
	items := c.listState.Peek().entities
	if len(items) == 0 {
		return
	}
	curID := c.selectedEntityID.Peek()
	if curID == "" {
		if delta >= 0 {
			c.SelectEntity(items[0].ID)
		} else {
			c.SelectEntity(items[len(items)-1].ID)
		}
		return
	}
	idx := -1
	for i, item := range items {
		if item.ID == curID {
			idx = i
			break
		}
	}
	if idx < 0 {
		c.SelectEntity(items[0].ID)
		return
	}
	next := idx + delta
	if next < 0 {
		next = 0
	}
	if next >= len(items) {
		next = len(items) - 1
	}
	if next != idx {
		c.SelectEntity(items[next].ID)
	}
}

// ToggleSelectedRead explicitly toggles read/unread status for the selected entity via SetEntityRead.
func (c *inboxController) ToggleSelectedRead() {
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	if activeKind := c.kindFilter.Peek(); activeKind != "" && det.headMessage.Kind != activeKind {
		return
	}
	wantRead := det.entity.ReadStatus != domain.ReadStatusRead
	updated, err := c.svc.SetEntityRead(context.Background(), domain.EntitySetReadInput{
		EntityID: det.entity.ID,
		Read:     wantRead,
	})
	if err != nil {
		c.actionError.Set("更新已读状态失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	c.actionError.Set("")
	if wantRead {
		c.actionFeedback.Set("已标为已读")
	} else {
		c.actionFeedback.Set("已标为未读")
	}
	// Preserve any active triage draft and selected observation while reflecting the new read status.
	curDet := c.detail.Peek()
	mergedEnt := curDet.entity.Clone()
	mergedEnt.ReadStatus = updated.ReadStatus
	mergedEnt.ReadAt = clonePtr(updated.ReadAt)
	mergedView := curDet.viewingMessage.Clone()
	mergedView.ReadStatus = updated.ReadStatus
	mergedView.ReadAt = clonePtr(updated.ReadAt)
	nextDet := curDet
	nextDet.entity = mergedEnt
	nextDet.viewingMessage = mergedView
	c.detail.Set(nextDet)
	c.scheduleInboxEventBusRefresh()
}

func collectKnownLabels(entities []domain.EntityListItem, extra *domain.Entity) []string {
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
	for _, item := range entities {
		add(item.Labels)
	}
	if extra != nil {
		add(extra.Labels)
	}
	sort.Strings(out)
	return out
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func cloneObservations(in []domain.EntityObservationSummary) []domain.EntityObservationSummary {
	if len(in) == 0 {
		return []domain.EntityObservationSummary{}
	}
	out := make([]domain.EntityObservationSummary, len(in))
	for i, o := range in {
		out[i] = o.Clone()
	}
	return out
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
	case domain.TriageActorSystem:
		return "系统"
	default:
		return string(*actor)
	}
}

func formatObservationChangeLabel(ch domain.ObservationChange) string {
	switch ch {
	case domain.ObservationChangeCreated:
		return "首次创建"
	case domain.ObservationChangeTerminal:
		return "上游关闭"
	case domain.ObservationChangeRevive:
		return "重新打开"
	case domain.ObservationChangeLifecycleOther:
		return "状态变更"
	case domain.ObservationChangeUpdate:
		return "内容更新"
	default:
		if ch == "" {
			return "观测"
		}
		return sanitizeUntrustedText(string(ch))
	}
}

func isTerminalObservedState(state string) bool {
	low := strings.ToLower(strings.TrimSpace(state))
	if low == "" {
		return false
	}
	return low == "closed" ||
		strings.HasPrefix(low, "closed:") ||
		low == "merged" ||
		low == "terminal" ||
		low == "archived"
}

func formatObservedStateLabel(state string) string {
	trimmed := strings.TrimSpace(state)
	if trimmed == "" {
		return ""
	}
	low := strings.ToLower(trimmed)
	switch {
	case low == "open":
		return "开放中"
	case low == "draft":
		return "草稿"
	case low == "merged":
		return "已合并"
	case low == "closed" || strings.HasPrefix(low, "closed:"):
		return "已关闭"
	case low == "prerelease":
		return "预发布"
	case low == "published":
		return "已发布"
	case low == "archived":
		return "已归档"
	default:
		return sanitizeUntrustedText(trimmed)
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
		return fmt.Sprintf("已载入最近 %d+ 条", len(st.entities))
	}
	return fmt.Sprintf("已载入 %d 条", len(st.entities))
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

func inboxListStateEqual(a, b inboxListState) bool {
	if a.errMsg != b.errMsg || !equalPtr(a.nextCursor, b.nextCursor) {
		return false
	}
	return slices.EqualFunc(a.entities, b.entities, entityListItemEqual)
}

func detailStateEqual(a, b detailState) bool {
	if a.loaded != b.loaded ||
		a.errMsg != b.errMsg ||
		a.hasMoreObservations != b.hasMoreObservations ||
		a.sourceDisplayName != b.sourceDisplayName ||
		a.sourceTombstoned != b.sourceTombstoned ||
		!equalPtr(a.nextBeforeSeq, b.nextBeforeSeq) {
		return false
	}
	if !entityEqual(a.entity, b.entity) ||
		!messageEqual(a.headMessage, b.headMessage) ||
		!messageEqual(a.viewingMessage, b.viewingMessage) {
		return false
	}
	return slices.EqualFunc(a.observations, b.observations, observationSummaryEqual) &&
		slices.EqualFunc(a.deliveries, b.deliveries, deliveryEqual)
}

func entityPtrEqual(a, b *domain.Entity) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return entityEqual(*a, *b)
}

func entityEqual(a, b domain.Entity) bool {
	return a.ID == b.ID &&
		a.SourceKey == b.SourceKey &&
		a.EntityKey == b.EntityKey &&
		a.ObservedState == b.ObservedState &&
		a.ObservedHash == b.ObservedHash &&
		a.ObservationSeq == b.ObservationSeq &&
		a.HeadMessageID == b.HeadMessageID &&
		equalPtr(a.OriginalURL, b.OriginalURL) &&
		a.LastActivityAt == b.LastActivityAt &&
		a.ReadStatus == b.ReadStatus &&
		equalPtr(a.ReadAt, b.ReadAt) &&
		a.TriageStatus == b.TriageStatus &&
		equalPtr(a.TriagedBy, b.TriagedBy) &&
		equalPtr(a.TriagedAt, b.TriagedAt) &&
		a.HumanDismissProtected == b.HumanDismissProtected &&
		a.TriageRevision == b.TriageRevision &&
		equalPtr(a.Summary, b.Summary) &&
		slices.Equal(a.Labels, b.Labels)
}

func entityListItemEqual(a, b domain.EntityListItem) bool {
	return entityEqual(a.Entity, b.Entity) &&
		a.HeadTitle == b.HeadTitle &&
		a.HeadKind == b.HeadKind &&
		a.HeadContentType == b.HeadContentType &&
		a.HeadReceivedAt == b.HeadReceivedAt &&
		equalPtr(a.HeadOccurredAt, b.HeadOccurredAt) &&
		a.HeadChange == b.HeadChange &&
		a.SourceDisplayName == b.SourceDisplayName
}

func observationSummaryEqual(a, b domain.EntityObservationSummary) bool {
	return a.MessageID == b.MessageID &&
		a.ObservationSeq == b.ObservationSeq &&
		a.Change == b.Change &&
		a.Kind == b.Kind &&
		a.Title == b.Title &&
		a.ReceivedAt == b.ReceivedAt &&
		equalPtr(a.OccurredAt, b.OccurredAt) &&
		equalPtr(a.OriginalURL, b.OriginalURL)
}

func messageEqual(a, b domain.Message) bool {
	return a.ID == b.ID &&
		a.EntityID == b.EntityID &&
		a.SourceID == b.SourceID &&
		a.ExternalID == b.ExternalID &&
		a.ObservationSeq == b.ObservationSeq &&
		a.Change == b.Change &&
		a.Kind == b.Kind &&
		a.Title == b.Title &&
		a.Content == b.Content &&
		a.ContentType == b.ContentType &&
		a.ReceivedAt == b.ReceivedAt &&
		equalPtr(a.OccurredAt, b.OccurredAt) &&
		equalPtr(a.OriginalURL, b.OriginalURL) &&
		a.ReadStatus == b.ReadStatus &&
		equalPtr(a.ReadAt, b.ReadAt) &&
		a.TriageStatus == b.TriageStatus &&
		equalPtr(a.Summary, b.Summary) &&
		equalPtr(a.TriagedBy, b.TriagedBy) &&
		equalPtr(a.TriagedAt, b.TriagedAt) &&
		a.TriageRevision == b.TriageRevision &&
		slices.Equal(a.Labels, b.Labels)
}

func conflictStateEqual(a, b *TriageConflictState) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.EntityID == b.EntityID &&
		a.ConflictCount == b.ConflictCount &&
		a.ErrorHint == b.ErrorHint &&
		a.LocalStatus == b.LocalStatus &&
		a.LocalSummary == b.LocalSummary &&
		slices.Equal(a.LocalLabels, b.LocalLabels) &&
		entityEqual(a.ServerLatest, b.ServerLatest)
}
