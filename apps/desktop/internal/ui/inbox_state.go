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

var (
	activeInboxControllersMu sync.Mutex
	activeInboxControllers   = make(map[*inboxController]struct{})
)

func registerActiveInboxController(c *inboxController) {
	activeInboxControllersMu.Lock()
	activeInboxControllers[c] = struct{}{}
	activeInboxControllersMu.Unlock()
}

func unregisterActiveInboxController(c *inboxController) {
	activeInboxControllersMu.Lock()
	delete(activeInboxControllers, c)
	activeInboxControllersMu.Unlock()
}

func snapshotActiveInboxControllers() []*inboxController {
	activeInboxControllersMu.Lock()
	out := make([]*inboxController, 0, len(activeInboxControllers))
	for c := range activeInboxControllers {
		if !c.closed.Load() {
			out = append(out, c)
		}
	}
	activeInboxControllersMu.Unlock()
	return out
}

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
	DisplayName string
	Status      domain.SourceStatus
	PluginID    string
}

func (s sourceDisplayInfo) IsUninstalledPlugin() bool {
	return s.Status == domain.SourceStatusTombstoned && strings.TrimSpace(s.PluginID) != ""
}

type inboxListState struct {
	entities   []domain.EntityListItem
	nextCursor *string
	errMsg     string
}

// TriageDraft holds unsaved per-entity edits, isolated by entity ID so switching
// entities, inspecting historical observations, or receiving background refreshes
// never loses or cross-contaminates drafts.
type TriageDraft struct {
	EntityID           string
	BaseRevision       int64
	BaseObservationSeq int64
	BaseStatus         domain.TriageStatus
	BaseSummary        *string
	BaseLabels         []string

	Status         domain.TriageStatus
	StatusDirty    bool
	StatusExplicit bool
	SummaryText    string
	SummaryDirty   bool
	Labels         []string
	LabelsDirty    bool

	// In-flight label editor inputs (R2: isolated per entity & immune to background refreshes)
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
func (d *TriageDraft) RebaseFromServer(fresh domain.Entity, adoptStatus bool) {
	if d == nil {
		return
	}
	d.BaseRevision = fresh.TriageRevision
	d.BaseObservationSeq = fresh.ObservationSeq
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
// compare server-latest entity state against their local draft and either discard or retry
// using the displayed server revision (never unconditional overwrite).
type TriageConflictState struct {
	EntityID            string
	EntityTitle         string
	AttemptedInput      domain.EntityTriageInput
	QuickStatusOnly     bool
	ServerLatest        domain.Entity
	LocalStatus         domain.TriageStatus
	LocalSummary        string
	LocalSummaryChanged bool
	LocalLabels         []string
	LocalLabelsChanged  bool
	ConflictCount       int
	ErrorHint           string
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
	activeGroup           *mygoui.Signal[InboxGroup]
	unreadOnly            *mygoui.Signal[bool]
	sourceFilter          *mygoui.Signal[string]
	labelFilter           *mygoui.Signal[string]
	labelFilterInput      *mygoui.Signal[string]
	showLabelFilterUI     *mygoui.Signal[bool]
	searchInput           *mygoui.Signal[string]
	activeSearchQuery     *mygoui.Signal[string]
	searchDebouncePending *mygoui.Signal[bool]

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
		label:      c.labelFilter.Peek(),
		query:      c.activeSearchQuery.Peek(),
	}
}

func (c *inboxController) currentFilterKeyReactive() inboxFilterKey {
	return inboxFilterKey{
		group:      c.activeGroup.Get(),
		unreadOnly: c.unreadOnly.Get(),
		sourceKey:  c.sourceFilter.Get(),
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
	registerActiveInboxController(c)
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
	unsubRetention := c.svc.OnRetentionPruned(func(summary domain.RetentionRunSummary) {
		if c.closed.Load() || (summary.EntitiesDeleted <= 0 && summary.MessagesDeleted <= 0) {
			return
		}
		c.retentionPruneGen.Add(1)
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

	initialList := c.queryListPagesCtx(context.Background(), GroupUntriaged, false, "", "", "", 1)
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
	c.sourceOptions = mygoui.NewSignalFunc(initialCat.options, sourceOptionsEqual)
	c.sourceCatalog = mygoui.NewSignalFunc(initialCat.catalog, sourceCatalogEqual)
	c.knownLabels = mygoui.NewSignalFunc(initialLabels, slices.Equal[[]string])

	c.activeGroup = mygoui.NewSignal(GroupUntriaged)
	c.unreadOnly = mygoui.NewSignal(false)
	c.sourceFilter = mygoui.NewSignal("")
	c.labelFilter = mygoui.NewSignal("")
	c.labelFilterInput = mygoui.NewSignal("")
	c.showLabelFilterUI = mygoui.NewSignal(false)
	c.searchInput = mygoui.NewSignal("")
	c.activeSearchQuery = mygoui.NewSignal("")
	c.searchDebouncePending = mygoui.NewSignal(false)

	c.batchMode = mygoui.NewSignal(false)
	c.batchSelected = mygoui.NewSignalFunc(map[string]int64{}, batchSelectedEqual)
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

func (c *inboxController) buildEntityListInput(group InboxGroup, unreadOnly bool, sourceKey, label, query string, cursor *string) domain.EntityListInput {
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

func (c *inboxController) queryListPagesCtx(ctx context.Context, group InboxGroup, unreadOnly bool, sourceKey, label, query string, pages int) inboxListState {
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
		out, err := c.listEntitiesFn(ctx, c.buildEntityListInput(group, unreadOnly, sourceKey, label, query, cursor))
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
			info := sourceDisplayInfo{
				DisplayName: name,
				Status:      src.Status,
				PluginID:    src.PluginID,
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
	unregisterActiveInboxController(c)
	if c.plugins != nil {
		c.plugins.Close()
	}
	c.bgCancel()
	c.stopInboxRetryTimer()
	c.stopSearchDebounceTimer()
	c.inboxReloadQueued.Store(false)
	c.inboxReloadInFlight.Store(false)
	c.detailRefreshPending.Store(false)
	c.notifyAsyncWake()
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

// scheduleInboxEventBusRefresh coalesces bursty postperch://inbox notifications into an
// async single-flight refresh cycle. inboxReloadInFlight remains true across the ENTIRE
// lifecycle (UI snapshot -> background SQLite goroutine -> uiCtx.Post UI state commit),
// ensuring bursts never stack concurrent SQLite queries against the 4-connection pool.
func (c *inboxController) scheduleInboxEventBusRefresh() {
	if c.closed.Load() {
		return
	}
	c.inboxReloadQueued.Store(true)
	if c.inboxReloadInFlight.CompareAndSwap(false, true) {
		c.asyncInFlight.Add(1)
		c.uiCtx.Post(c.startSingleFlightInboxRefresh)
		c.notifyAsyncWake()
	}
}

type asyncDetailResult struct {
	entityID       string
	requestedMsgID string
	fellBackToHead bool
	entOut         domain.EntityGetOutput
	msgOut         domain.MessageGetOutput
	sourceInfo     *sourceDisplayInfo
	notFound       bool
	err            error
}

func (c *inboxController) fetchDetailAsyncPayload(
	ctx context.Context,
	entityID string,
	requestedMsgID string,
	obsLimit int,
	followLatest bool,
	knownCatalog map[string]sourceDisplayInfo,
) asyncDetailResult {
	if obsLimit < defaultDetailObservationsLimit {
		obsLimit = defaultDetailObservationsLimit
	}
	if obsLimit > domain.MaxEntityObservationLimit {
		obsLimit = domain.MaxEntityObservationLimit
	}
	entOut, err := c.getEntityFn(ctx, domain.EntityGetInput{
		EntityID:          entityID,
		ObservationsLimit: domain.Ptr(obsLimit),
	})
	if err != nil {
		return asyncDetailResult{
			entityID:       entityID,
			requestedMsgID: requestedMsgID,
			notFound:       domain.IsErrorCode(err, domain.ErrCodeNotFound),
			err:            err,
		}
	}

	targetMsgID := requestedMsgID
	if targetMsgID == "" || followLatest {
		targetMsgID = entOut.Entity.HeadMessageID
	}

	fellBackToHead := false
	msgOut, err := c.getMessageFn(ctx, targetMsgID)
	if err != nil {
		// If a requested historical message disappeared, fall back cleanly to head; otherwise surface transient error.
		if domain.IsErrorCode(err, domain.ErrCodeNotFound) && targetMsgID != entOut.Entity.HeadMessageID {
			fellBackToHead = true
			targetMsgID = entOut.Entity.HeadMessageID
			msgOut, err = c.getMessageFn(ctx, targetMsgID)
		}
		if err != nil {
			return asyncDetailResult{
				entityID:       entityID,
				requestedMsgID: targetMsgID,
				notFound:       domain.IsErrorCode(err, domain.ErrCodeNotFound),
				err:            err,
			}
		}
	}
	if msgOut.Message.EntityID != entOut.Entity.ID {
		return asyncDetailResult{
			entityID:       entityID,
			requestedMsgID: targetMsgID,
			err:            fmt.Errorf("message %s belongs to entity %s, expected %s", msgOut.Message.ID, msgOut.Message.EntityID, entOut.Entity.ID),
		}
	}

	var srcInfo *sourceDisplayInfo
	if info, ok := knownCatalog[entOut.Entity.SourceKey]; ok {
		cp := info
		srcInfo = &cp
	} else if src, sErr := c.svc.GetSource(ctx, entOut.Entity.SourceKey); sErr == nil {
		name := strings.TrimSpace(src.DisplayName)
		if name == "" {
			name = src.SourceKey
		}
		srcInfo = &sourceDisplayInfo{
			DisplayName: name,
			Status:      src.Status,
			PluginID:    src.PluginID,
		}
	}

	return asyncDetailResult{
		entityID:       entityID,
		requestedMsgID: targetMsgID,
		fellBackToHead: fellBackToHead,
		entOut:         entOut,
		msgOut:         msgOut,
		sourceInfo:     srcInfo,
	}
}

func (c *inboxController) startSingleFlightInboxRefresh() {
	if c.closed.Load() || !c.ready.Load() {
		c.inboxReloadQueued.Store(false)
		c.inboxReloadInFlight.Store(false)
		c.stopInboxRetryTimer()
		c.finishAsyncOp()
		return
	}
	c.inboxReloadQueued.Store(false)

	fk := c.currentFilterKey()
	group := fk.group
	unreadOnly := fk.unreadOnly
	sourceFilter := fk.sourceKey
	labelFilter := fk.label
	searchQuery := fk.query
	pages := c.loadedPages
	selEntityID := c.selectedEntityID.Peek()
	selMsgID := c.selectedMessageID.Peek()
	prevDetail := c.detail.Peek()
	draft := c.drafts[selEntityID]

	obsLimit := defaultDetailObservationsLimit
	if prevDetail.loaded && prevDetail.entity.ID == selEntityID && len(prevDetail.observations) > obsLimit {
		obsLimit = len(prevDetail.observations)
	}
	// Follow latest head automatically ONLY when no explicit historical snapshot is targeted
	// and the user was already viewing head for this entity with no dirty draft.
	followLatest := selMsgID == "" ||
		(prevDetail.loaded && prevDetail.entity.ID == selEntityID && !prevDetail.IsViewingHistorical() && (draft == nil || !draft.IsDirty()))

	listGen := c.bumpListReqGen()
	if c.listResetInFlight {
		if c.listCancel != nil {
			c.listCancel()
			c.listCancel = nil
		}
		c.listResetGen = listGen
	}

	// Never bump detailReqGen or hijack an in-flight user-initiated entity/observation navigation.
	// If user navigation is in flight, record detailRefreshPending so a coalesced catch-up runs
	// once userDetailInFlight settles without spinning during navigation (R7).
	shouldFetchDetail := selEntityID != "" && !c.userDetailInFlight
	if selEntityID != "" && c.userDetailInFlight {
		c.detailRefreshPending.Store(true)
	}
	snapPruneGen := c.retentionPruneGen.Load()
	var snapDetailGen uint64
	var bgDetailGen uint64
	resetObsHistory := false
	if shouldFetchDetail {
		snapDetailGen = c.detailReqGen
		bgDetailGen = c.bumpBgDetailReqGen()
		resetObsHistory = snapPruneGen > c.appliedRetentionPruneGen
		if resetObsHistory {
			c.bumpEarlierObsReqGen()
		}
	} else if selEntityID == "" && snapPruneGen > c.appliedRetentionPruneGen {
		c.appliedRetentionPruneGen = snapPruneGen
	}

	knownCatalog := cloneSourceCatalog(c.sourceCatalog.Peek())
	timeout := c.refreshTimeout()

	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		ctx, cancel := context.WithTimeout(c.bgCtx, timeout)
		defer cancel()

		nextList := c.queryListPagesCtx(ctx, group, unreadOnly, sourceFilter, labelFilter, searchQuery, pages)

		// Refresh source catalog only if any returned entity references an unknown source_key.
		var refreshedCatalog map[string]sourceDisplayInfo
		if nextList.errMsg == "" {
			needsSourceRefresh := false
			for _, ent := range nextList.entities {
				if _, ok := knownCatalog[ent.SourceKey]; !ok {
					needsSourceRefresh = true
					break
				}
			}
			if needsSourceRefresh && ctx.Err() == nil {
				if allSources, sErr := c.listSourcesFn(ctx, domain.SourceListInput{}); sErr == nil {
					refreshedCatalog = make(map[string]sourceDisplayInfo, len(allSources))
					for _, src := range allSources {
						name := strings.TrimSpace(src.DisplayName)
						if name == "" {
							name = src.SourceKey
						}
						refreshedCatalog[src.SourceKey] = sourceDisplayInfo{
							DisplayName: name,
							Status:      src.Status,
							PluginID:    src.PluginID,
						}
					}
					knownCatalog = refreshedCatalog
				}
			}
		}

		var detRes *asyncDetailResult
		if shouldFetchDetail {
			if ctx.Err() != nil {
				detRes = &asyncDetailResult{entityID: selEntityID, requestedMsgID: selMsgID, err: ctx.Err()}
			} else {
				res := c.fetchDetailAsyncPayload(ctx, selEntityID, selMsgID, obsLimit, followLatest, knownCatalog)
				detRes = &res
			}
		}

		if c.closed.Load() {
			c.inboxReloadInFlight.Store(false)
			c.finishAsyncOp()
			return
		}

		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if c.closed.Load() || !c.ready.Load() {
				c.inboxReloadInFlight.Store(false)
				return
			}

			if listGen == c.listResetGen {
				c.setListResetInFlight(false)
			}

			listOK := true
			if listGen == c.listReqGen && fk == c.currentFilterKey() {
				if nextList.errMsg != "" {
					// Preserve previously loaded good list instead of overwriting UI with a transient error.
					if prev := c.listState.Peek(); prev.errMsg != "" {
						c.listState.Set(nextList)
					}
					listOK = false
				} else {
					prevItemsFK := c.listItemsFilterKey.Peek()
					c.activeFilterKey = fk
					c.listItemsFilterKey.Set(fk)
					if prevItemsFK != fk {
						c.clearBatchSelection()
					} else {
						c.pruneBatchSelectionAgainstLoaded(nextList.entities)
					}
					c.listState.Set(nextList)
					if snapPruneGen > c.appliedListPruneGen {
						c.appliedListPruneGen = snapPruneGen
					}
					c.syncEntityDerivedCatalogs(nextList.entities, refreshedCatalog)
					c.notifyInitialInboxReady(nextList)
				}
			} else if fk == c.currentFilterKey() && !c.listResetInFlight {
				// A concurrent LoadMore() bumped listReqGen while this refresh was in flight;
				// queue one catch-up refresh so retention deletions or fresh events are never dropped (P1-17).
				c.inboxReloadQueued.Store(true)
			}

			detailOK := true
			if detRes != nil {
				if bgDetailGen == c.bgDetailReqGen &&
					snapDetailGen == c.detailReqGen &&
					!c.userDetailInFlight &&
					c.selectedEntityID.Peek() == detRes.entityID {
					detailOK = c.applyBackgroundDetailResult(*detRes, selEntityID, selMsgID, followLatest, resetObsHistory)
					if detailOK && snapPruneGen > c.appliedRetentionPruneGen {
						c.appliedRetentionPruneGen = snapPruneGen
					}
				} else if c.selectedEntityID.Peek() != "" && (c.userDetailInFlight || snapDetailGen != c.detailReqGen) {
					if c.userDetailInFlight {
						c.detailRefreshPending.Store(true)
					} else if c.selectedEntityID.Peek() == detRes.entityID {
						c.detailRefreshPending.Store(true)
						c.flushPendingDetailRefresh()
					}
				}
			}

			if listOK && detailOK {
				c.stopInboxRetryTimer()
				c.inboxReloadInFlight.Store(false)
				if !c.closed.Load() && c.inboxReloadQueued.Load() {
					if c.inboxReloadInFlight.CompareAndSwap(false, true) {
						c.asyncInFlight.Add(1)
						c.uiCtx.Post(c.startSingleFlightInboxRefresh)
						c.notifyAsyncWake()
					}
				}
				return
			}

			// Transient failure (e.g. timeout): preserve prior UI state and schedule bounded backoff retry.
			c.inboxReloadQueued.Store(true)
			c.inboxReloadInFlight.Store(false)
			if !c.closed.Load() {
				c.scheduleInboxRetryTimer()
			}
		})
		c.notifyAsyncWake()
	}()
}

func (c *inboxController) applyBackgroundDetailResult(
	res asyncDetailResult,
	targetEntityID string,
	targetMessageID string,
	followLatest bool,
	resetObsHistory bool,
) bool {
	if res.err != nil {
		if res.notFound {
			if c.selectedEntityID.Peek() == targetEntityID {
				c.bumpEarlierObsReqGen()
				c.selectedEntityID.Set("")
				c.selectedMessageID.Set("")
				c.detail.Set(detailState{loaded: false})
				c.bodyContent.Set("")
				c.serverLatest.Set(nil)
				c.serverUpdateNotice.Set("")
				c.staleObservationNotice.Set("")
				delete(c.drafts, targetEntityID)
				c.resetEditorSignals()
				if c.conflictOpen.Peek() {
					if cs := c.conflictState.Peek(); cs != nil && cs.EntityID == targetEntityID {
						c.conflictOpen.Set(false)
						c.conflictState.Set(nil)
					}
				}
			}
			return true
		}
		return false
	}

	freshEnt := res.entOut.Entity.Clone()
	freshHead := res.entOut.HeadMessage.Clone()
	freshViewing := res.msgOut.Message.Clone()

	// Hard invariant checks: never apply a mismatched entity or cross-entity message snapshot.
	if freshEnt.ID == "" || freshEnt.ID != targetEntityID || c.selectedEntityID.Peek() != freshEnt.ID {
		return true
	}
	if freshViewing.EntityID != freshEnt.ID {
		return true
	}
	if !followLatest && targetMessageID != "" {
		if c.selectedMessageID.Peek() != targetMessageID {
			return true
		}
		if !res.fellBackToHead && freshViewing.ID != targetMessageID {
			return true
		}
	}

	prevDetail := c.detail.Peek()
	obs := cloneObservations(res.entOut.Observations)
	hasMoreObs := res.entOut.HasMoreObservations
	nextBeforeSeq := cloneInt64Ptr(res.entOut.NextBeforeSeq)
	gapReset := false
	if !resetObsHistory && prevDetail.loaded && prevDetail.entity.ID == freshEnt.ID {
		obs, hasMoreObs, nextBeforeSeq, gapReset = mergeBackgroundObservations(
			prevDetail.observations,
			obs,
			prevDetail.hasMoreObservations,
			prevDetail.nextBeforeSeq,
			hasMoreObs,
			nextBeforeSeq,
		)
	}
	if resetObsHistory || gapReset || !equalOptInt64(prevDetail.nextBeforeSeq, nextBeforeSeq) {
		c.bumpEarlierObsReqGen()
	}

	dispName, tomb := c.resolveSourceDisplayPeek(freshEnt.SourceKey, "")
	if res.sourceInfo != nil {
		dispName = res.sourceInfo.DisplayName
		tomb = res.sourceInfo.IsUninstalledPlugin()
	}

	c.serverLatest.Set(&freshEnt)

	draft := c.drafts[freshEnt.ID]
	if draft != nil && draft.IsDirty() {
		// Never overwrite unsaved draft, active text selection, or in-flight label inputs!
		// Refresh read status, timeline observations, head pointer, observed_state, and deliveries.
		// If the currently viewed historical observation was pruned (fellBackToHead), safely fall
		// back to head while keeping the unsaved triage draft intact.
		mergedEnt := prevDetail.entity.Clone()
		viewingMsg := prevDetail.viewingMessage.Clone()
		if !prevDetail.loaded || prevDetail.entity.ID != freshEnt.ID || viewingMsg.EntityID != freshEnt.ID {
			mergedEnt = freshEnt.Clone()
			viewingMsg = freshViewing.Clone()
			if res.fellBackToHead {
				c.selectedMessageID.Set(freshViewing.ID)
				c.bodyContent.Set(freshViewing.Content)
			}
		} else {
			mergedEnt.ReadStatus = freshEnt.ReadStatus
			mergedEnt.ReadAt = cloneStringPtr(freshEnt.ReadAt)
			mergedEnt.ObservedState = freshEnt.ObservedState
			mergedEnt.ObservedHash = freshEnt.ObservedHash
			mergedEnt.ObservationSeq = freshEnt.ObservationSeq
			mergedEnt.HeadMessageID = freshEnt.HeadMessageID
			mergedEnt.LastActivityAt = freshEnt.LastActivityAt
			if res.fellBackToHead {
				viewingMsg = freshViewing.Clone()
				c.selectedMessageID.Set(freshViewing.ID)
				c.bodyContent.Set(freshViewing.Content)
			} else {
				viewingMsg.ReadStatus = freshEnt.ReadStatus
				viewingMsg.ReadAt = cloneStringPtr(freshEnt.ReadAt)
			}
		}
		c.detail.Set(detailState{
			loaded:              true,
			entity:              mergedEnt,
			headMessage:         freshHead,
			viewingMessage:      viewingMsg,
			observations:        obs,
			hasMoreObservations: hasMoreObs,
			nextBeforeSeq:       nextBeforeSeq,
			deliveries:          res.msgOut.Deliveries,
			sourceDisplayName:   dispName,
			sourceTombstoned:    tomb,
		})
		if freshEnt.ObservationSeq > draft.BaseObservationSeq {
			c.staleObservationNotice.Set(fmt.Sprintf(
				"该事项已有新观测（#%d），当前编辑基于快照 #%d，本地草稿已保留。",
				freshEnt.ObservationSeq,
				draft.BaseObservationSeq,
			))
		} else {
			c.staleObservationNotice.Set("")
		}
		if freshEnt.TriageRevision != draft.BaseRevision {
			c.serverUpdateNotice.Set(fmt.Sprintf(
				"此事项在后台已更新至版本 #%d（%s · %s），本地草稿已保留。",
				freshEnt.TriageRevision,
				formatTriageActorLabel(freshEnt.TriagedBy),
				formatTriageStatusLabel(freshEnt.TriageStatus),
			))
		}
		// Keep conflict modal synchronized if open for this entity (track both TriageRevision AND ObservationSeq).
		if c.conflictOpen.Peek() {
			if cs := c.conflictState.Peek(); cs != nil && cs.EntityID == freshEnt.ID &&
				(freshEnt.TriageRevision > cs.ServerLatest.TriageRevision || freshEnt.ObservationSeq > cs.ServerLatest.ObservationSeq) {
				updatedCS := *cs
				updatedCS.ServerLatest = freshEnt.Clone()
				if freshHead.Title != "" {
					updatedCS.EntityTitle = freshHead.Title
				}
				if freshEnt.ObservationSeq > cs.ServerLatest.ObservationSeq && freshEnt.TriageRevision == cs.ServerLatest.TriageRevision {
					updatedCS.ErrorHint = fmt.Sprintf(
						"服务端已收到新观测（观测 #%d · 版本 #%d），请重新核对后再确认覆盖。",
						freshEnt.ObservationSeq,
						freshEnt.TriageRevision,
					)
				} else {
					updatedCS.ErrorHint = fmt.Sprintf(
						"服务端已更新至版本 #%d（观测 #%d），请重新核对后再确认覆盖。",
						freshEnt.TriageRevision,
						freshEnt.ObservationSeq,
					)
				}
				c.conflictState.Set(&updatedCS)
			}
		}
		return true
	}

	// Update selectedMessageID & bodyContent only when viewing snapshot actually changed;
	// identical content is a signal no-op and preserves active text selection & scroll (F1).
	c.selectedMessageID.Set(freshViewing.ID)
	c.bodyContent.Set(freshViewing.Content)

	if draft != nil && draft.HasInFlightLabelInput() {
		c.detail.Set(detailState{
			loaded:              true,
			entity:              freshEnt,
			headMessage:         freshHead,
			viewingMessage:      freshViewing,
			observations:        obs,
			hasMoreObservations: hasMoreObs,
			nextBeforeSeq:       nextBeforeSeq,
			deliveries:          res.msgOut.Deliveries,
			sourceDisplayName:   dispName,
			sourceTombstoned:    tomb,
		})
		if !prevDetail.loaded || !entityEqual(prevDetail.entity, freshEnt) {
			draft.RebaseFromServer(freshEnt, true)
			c.applyDraftToEditor(draft)
			c.commitDraftDirtyState(draft)
		}
		c.serverUpdateNotice.Set("")
		c.staleObservationNotice.Set("")
		return true
	}

	// Clean state (no unsaved draft or in-flight label edits).
	c.detail.Set(detailState{
		loaded:              true,
		entity:              freshEnt,
		headMessage:         freshHead,
		viewingMessage:      freshViewing,
		observations:        obs,
		hasMoreObservations: hasMoreObs,
		nextBeforeSeq:       nextBeforeSeq,
		deliveries:          res.msgOut.Deliveries,
		sourceDisplayName:   dispName,
		sourceTombstoned:    tomb,
	})
	if !prevDetail.loaded || !entityEqual(prevDetail.entity, freshEnt) {
		c.syncEditorFromEntity(freshEnt)
	}
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")
	return true
}

// mergeBackgroundObservations merges the latest background observation page with previously
// paginated history when sequence continuity holds (freshMinSeq <= prevMaxSeq + 1).
// When a large burst creates a sequence gap (freshMinSeq > prevMaxSeq + 1), stale tail pages
// are discarded in favor of fresh pagination cursors so intermediate observations remain reachable,
// and gapReset is reported as true so in-flight earlier-observation pages are invalidated.
func mergeBackgroundObservations(
	prevObs []domain.EntityObservationSummary,
	freshObs []domain.EntityObservationSummary,
	prevHasMore bool,
	prevNextBefore *int64,
	freshHasMore bool,
	freshNextBefore *int64,
) ([]domain.EntityObservationSummary, bool, *int64, bool) {
	if len(prevObs) == 0 || len(freshObs) == 0 {
		return cloneObservations(freshObs), freshHasMore, cloneInt64Ptr(freshNextBefore), false
	}
	prevMaxSeq := prevObs[0].ObservationSeq
	for _, o := range prevObs[1:] {
		if o.ObservationSeq > prevMaxSeq {
			prevMaxSeq = o.ObservationSeq
		}
	}
	freshMinSeq := freshObs[len(freshObs)-1].ObservationSeq
	for _, o := range freshObs {
		if o.ObservationSeq < freshMinSeq {
			freshMinSeq = o.ObservationSeq
		}
	}
	if freshMinSeq > prevMaxSeq+1 {
		return cloneObservations(freshObs), freshHasMore, cloneInt64Ptr(freshNextBefore), true
	}

	seen := make(map[int64]struct{}, len(freshObs)+len(prevObs))
	merged := make([]domain.EntityObservationSummary, 0, len(freshObs)+len(prevObs))
	for _, o := range freshObs {
		if _, ok := seen[o.ObservationSeq]; !ok {
			seen[o.ObservationSeq] = struct{}{}
			merged = append(merged, o.Clone())
		}
	}
	keptOlderHistory := false
	for _, o := range prevObs {
		if _, ok := seen[o.ObservationSeq]; ok {
			continue
		}
		seen[o.ObservationSeq] = struct{}{}
		merged = append(merged, o.Clone())
		if o.ObservationSeq < freshMinSeq {
			keptOlderHistory = true
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].ObservationSeq > merged[j].ObservationSeq
	})
	if keptOlderHistory {
		return merged, prevHasMore, cloneInt64Ptr(prevNextBefore), false
	}
	return merged, freshHasMore, cloneInt64Ptr(freshNextBefore), false
}

// reloadListResetPagination asynchronously reloads page 1 for the active filters,
// clearing pagination state immediately on the UI thread, cancelling any superseded list request,
// and discarding stale out-of-order responses via listReqGen + activeFilterKey.
func (c *inboxController) reloadListResetPagination() {
	if c.closed.Load() {
		return
	}
	if c.listCancel != nil {
		c.listCancel()
		c.listCancel = nil
	}
	c.loadedPages = 1
	fk := c.currentFilterKey()
	c.activeFilterKey = fk
	gen := c.bumpListReqGen()
	c.setListResetInFlight(true)
	c.listResetGen = gen

	// Immediately clear stale nextCursor on the UI thread so LoadMore cannot run against old filter pages.
	if prev := c.listState.Peek(); prev.nextCursor != nil {
		prev.nextCursor = nil
		c.listState.Set(prev)
	}

	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	c.listCancel = cancel

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()
		next := c.queryListPagesCtx(ctx, fk.group, fk.unreadOnly, fk.sourceKey, fk.label, fk.query, 1)
		var catSnap *sourceCatalogSnapshot
		if next.errMsg == "" && ctx.Err() == nil {
			s := c.loadSourcesAndPluginCountCtx(ctx, next.entities, fk.sourceKey)
			catSnap = &s
		}

		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if gen == c.listResetGen {
				c.setListResetInFlight(false)
			}
			if c.closed.Load() || gen != c.listReqGen || fk != c.currentFilterKey() {
				return
			}
			c.activeFilterKey = fk
			if next.errMsg == "" {
				prevItemsFK := c.listItemsFilterKey.Peek()
				c.listItemsFilterKey.Set(fk)
				if prevItemsFK != fk {
					c.clearBatchSelection()
				}
			}
			c.listState.Set(next)
			if catSnap != nil {
				c.applySourceCatalogSnapshot(*catSnap, next.entities)
			}
			c.notifyInitialInboxReady(next)
		})
		c.notifyAsyncWake()
	}()
}

// LoadMore asynchronously appends the next keyset page without altering selection, drafts, or scroll position.
func (c *inboxController) LoadMore() {
	if c.closed.Load() || c.listResetInFlight {
		return
	}
	cur := c.listState.Peek()
	if cur.nextCursor == nil || cur.errMsg != "" {
		return
	}
	fk := c.currentFilterKey()
	if fk != c.activeFilterKey || fk != c.listItemsFilterKey.Peek() || strings.TrimSpace(c.searchInput.Peek()) != fk.query {
		return
	}
	cursorVal := *cur.nextCursor
	snapPruneGen := c.retentionPruneGen.Load()
	gen := c.bumpListReqGen()

	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	if c.listCancel != nil {
		c.listCancel()
	}
	c.listCancel = cancel

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		defer cancel()
		out, err := c.listEntitiesFn(ctx, c.buildEntityListInput(fk.group, fk.unreadOnly, fk.sourceKey, fk.label, fk.query, &cursorVal))
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			if c.closed.Load() || c.listResetInFlight || gen != c.listReqGen || fk != c.currentFilterKey() || fk != c.activeFilterKey || fk != c.listItemsFilterKey.Peek() || strings.TrimSpace(c.searchInput.Peek()) != fk.query {
				return
			}
			if c.retentionPruneGen.Load() != snapPruneGen {
				c.scheduleInboxEventBusRefresh()
				return
			}
			if err != nil {
				c.actionError.Set("加载更多事项失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			latestCur := c.listState.Peek()
			seen := make(map[string]struct{}, len(latestCur.entities)+len(out.Entities))
			merged := make([]domain.EntityListItem, 0, len(latestCur.entities)+len(out.Entities))
			for _, item := range latestCur.entities {
				seen[item.ID] = struct{}{}
				merged = append(merged, item)
			}
			for _, item := range out.Entities {
				if _, exists := seen[item.ID]; !exists {
					seen[item.ID] = struct{}{}
					merged = append(merged, item)
				}
			}
			c.loadedPages++
			c.listState.Set(inboxListState{
				entities:   merged,
				nextCursor: out.NextCursor,
			})
			c.syncDerivedCatalogs(merged)
		})
		c.notifyAsyncWake()
	}()
}

// SelectGroup switches the active inbox group and resets pagination.
func (c *inboxController) SelectGroup(group InboxGroup) {
	c.NavigateToSection(SectionInbox)
	if c.activeGroup.Peek() == group {
		return
	}
	c.clearBatchSelection()
	c.activeGroup.Set(group)
	c.reloadListResetPagination()
}

// ToggleUnreadOnly overlays or clears read_status=unread on the active group.
func (c *inboxController) ToggleUnreadOnly() {
	c.clearBatchSelection()
	c.unreadOnly.Set(!c.unreadOnly.Peek())
	c.reloadListResetPagination()
}

// SetSourceFilter sets or clears the source_key overlay filter.
func (c *inboxController) SetSourceFilter(sourceKey string) {
	c.NavigateToSection(SectionInbox)
	if c.sourceFilter.Peek() == sourceKey {
		return
	}
	c.clearBatchSelection()
	c.sourceFilter.Set(sourceKey)
	c.reloadListResetPagination()
}

// ToggleLabelFilterUI toggles the exact label filter panel and collapses batch mode
// mutually exclusively so 900x600 height budget is preserved.
func (c *inboxController) ToggleLabelFilterUI() {
	next := !c.showLabelFilterUI.Peek()
	if next && c.batchMode.Peek() {
		c.exitBatchMode()
	}
	c.showLabelFilterUI.Set(next)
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
	c.clearBatchSelection()
	c.actionError.Set("")
	c.labelFilter.Set(label)
	c.labelFilterInput.Set(label)
	c.reloadListResetPagination()
}

// ClearLabelFilter removes any active label filter.
func (c *inboxController) ClearLabelFilter() {
	c.clearBatchSelection()
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.reloadListResetPagination()
}

// ClearAllOverlayFilters resets unread, source, label, and search query filters.
func (c *inboxController) ClearAllOverlayFilters() {
	c.cancelSearchDebounceUI()
	c.clearBatchSelection()
	c.unreadOnly.Set(false)
	c.sourceFilter.Set("")
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.searchInput.Set("")
	c.activeSearchQuery.Set("")
	c.reloadListResetPagination()
}

func (c *inboxController) searchDebounceDelay() time.Duration {
	if c.opts.searchDebounceDelay > 0 {
		return c.opts.searchDebounceDelay
	}
	return defaultSearchDebounceDelay
}

func (c *inboxController) stopSearchDebounceTimer() {
	c.searchDebounceMu.Lock()
	cancel := c.searchDebounceCancel
	c.searchDebounceCancel = nil
	c.searchDebounceGen++
	c.searchDebounceMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *inboxController) cancelSearchDebounceUI() {
	c.stopSearchDebounceTimer()
	if c.searchDebouncePending != nil {
		c.searchDebouncePending.Set(false)
	}
}

// OnSearchInputChanged schedules a 200ms debounced search refresh when the user edits the query box.
func (c *inboxController) OnSearchInputChanged() {
	if c.closed.Load() {
		return
	}
	c.searchDebounceMu.Lock()
	prevCancel := c.searchDebounceCancel
	c.searchDebounceCancel = nil
	c.searchDebounceGen++
	gen := c.searchDebounceGen
	delay := c.searchDebounceDelay()
	if c.searchDebouncePending != nil {
		c.searchDebouncePending.Set(true)
	}
	cancelFn := c.uiCtx.After(delay, func() {
		c.searchDebounceMu.Lock()
		if c.closed.Load() || c.searchDebounceGen != gen {
			c.searchDebounceMu.Unlock()
			return
		}
		c.searchDebounceCancel = nil
		c.searchDebounceMu.Unlock()
		if c.searchDebouncePending != nil {
			c.searchDebouncePending.Set(false)
		}
		c.applySearchQuery(c.searchInput.Peek())
	})
	c.searchDebounceCancel = cancelFn
	c.searchDebounceMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

// SubmitSearchQuery cancels any pending debounce timer and queries immediately on Enter.
func (c *inboxController) SubmitSearchQuery() {
	c.cancelSearchDebounceUI()
	c.applySearchQuery(c.searchInput.Peek())
}

// ClearSearchQuery cancels debounce, clears the search box, and reloads the active group.
func (c *inboxController) ClearSearchQuery() {
	c.cancelSearchDebounceUI()
	wasNonEmpty := c.searchInput.Peek() != "" || c.activeSearchQuery.Peek() != ""
	c.searchInput.Set("")
	if !wasNonEmpty {
		return
	}
	c.applySearchQuery("")
}

func (c *inboxController) applySearchQuery(raw string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == c.activeSearchQuery.Peek() {
		return
	}
	c.clearBatchSelection()
	c.activeSearchQuery.Set(trimmed)
	c.reloadListResetPagination()
}

// ToggleBatchMode enters or exits human-only multi-select batch mode, collapsing the label
// filter panel mutually exclusively to preserve the 900x600 height budget.
func (c *inboxController) ToggleBatchMode() {
	if c.batchMode.Peek() {
		c.exitBatchMode()
		return
	}
	c.showLabelFilterUI.Set(false)
	c.batchMode.Set(true)
	c.batchFeedback.Set("")
	c.batchError.Set("")
	c.batchNotice.Set("")
}

func (c *inboxController) exitBatchMode() {
	c.batchMode.Set(false)
	c.clearBatchSelection()
	c.batchFeedback.Set("")
	c.batchError.Set("")
}

func (c *inboxController) clearBatchSelection() {
	c.batchSessionGen++
	if c.batchSelected != nil && len(c.batchSelected.Peek()) > 0 {
		c.batchSelected.Set(map[string]int64{})
	}
	if c.batchNotice != nil {
		c.batchNotice.Set("")
	}
}

// ToggleBatchSelectEntity locks {entityID, selectedRevision} at click time so background refreshes
// never silently swap the selected revision behind the user's back.
func (c *inboxController) ToggleBatchSelectEntity(entityID string, revision int64) {
	if entityID == "" || c.isBatchSelectionBlockedPeek() {
		return
	}
	cur := c.batchSelected.Peek()
	next := cloneBatchSelected(cur)
	if _, exists := next[entityID]; exists {
		delete(next, entityID)
		c.batchNotice.Set("")
	} else {
		if len(next) >= domain.MaxEntityBatchSize {
			c.batchNotice.Set(fmt.Sprintf("单次批量操作最多选择 %d 项。", domain.MaxEntityBatchSize))
			return
		}
		next[entityID] = revision
		c.batchNotice.Set("")
	}
	c.batchSelected.Set(next)
	c.batchFeedback.Set("")
	c.batchError.Set("")
}

// BatchSelectAllLoaded selects up to MaxEntityBatchSize (100) currently loaded entities (locking
// each item's current triage_revision), or clears selection when all target items are already selected.
func (c *inboxController) BatchSelectAllLoaded() {
	if c.isBatchSelectionBlockedPeek() {
		return
	}
	entities := c.listState.Peek().entities
	if len(entities) == 0 {
		return
	}
	targetCount := len(entities)
	truncated := false
	if targetCount > domain.MaxEntityBatchSize {
		targetCount = domain.MaxEntityBatchSize
		truncated = true
	}

	cur := c.batchSelected.Peek()
	allAlreadySelected := len(cur) == targetCount
	if allAlreadySelected {
		for i := 0; i < targetCount; i++ {
			if _, ok := cur[entities[i].ID]; !ok {
				allAlreadySelected = false
				break
			}
		}
	}
	if allAlreadySelected {
		c.batchSelected.Set(map[string]int64{})
		c.batchNotice.Set("")
		return
	}

	next := make(map[string]int64, targetCount)
	for i := 0; i < targetCount; i++ {
		id := entities[i].ID
		if lockedRev, alreadyLocked := cur[id]; alreadyLocked {
			// P1-17: Preserve already-locked CAS revision so "Select All" never overwrites it.
			next[id] = lockedRev
		} else {
			next[id] = entities[i].TriageRevision
		}
	}
	c.batchSelected.Set(next)
	c.batchFeedback.Set("")
	c.batchError.Set("")
	if truncated {
		c.batchNotice.Set(fmt.Sprintf("单次批量操作最多支持 %d 项，已选中当前列表前 %d 项。", domain.MaxEntityBatchSize, domain.MaxEntityBatchSize))
	} else {
		c.batchNotice.Set("")
	}
}

// BatchClearSelection empties the active multi-select set without leaving batch mode.
func (c *inboxController) BatchClearSelection() {
	if c.batchSubmitting.Peek() {
		return
	}
	c.clearBatchSelection()
	c.batchFeedback.Set("")
	c.batchError.Set("")
}

// BatchTriage submits a human-only batch triage status update under single-flight locking,
// freezing the locked {entity_id, selected_revision} snapshot and guarding callbacks against
// concurrent filter/mode transitions.
func (c *inboxController) BatchTriage(targetStatus domain.TriageStatus) {
	if c.closed.Load() || c.isBatchSelectionBlockedPeek() {
		return
	}
	sel := c.batchSelected.Peek()
	if len(sel) == 0 {
		c.batchError.Set("请先勾选至少一条事项")
		return
	}

	// Deterministic order matching current list order (with fallback sort for off-page items).
	items := make([]domain.EntityBatchTriageItem, 0, len(sel))
	added := make(map[string]struct{}, len(sel))
	for _, ent := range c.listState.Peek().entities {
		if rev, ok := sel[ent.ID]; ok {
			items = append(items, domain.EntityBatchTriageItem{
				EntityID:         ent.ID,
				ExpectedRevision: rev,
			})
			added[ent.ID] = struct{}{}
		}
	}
	var remaining []string
	for id := range sel {
		if _, ok := added[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	sort.Strings(remaining)
	for _, id := range remaining {
		items = append(items, domain.EntityBatchTriageItem{
			EntityID:         id,
			ExpectedRevision: sel[id],
		})
	}

	submitSessionGen := c.batchSessionGen
	c.batchSubmitting.Set(true)
	c.batchFeedback.Set("")
	c.batchError.Set("")
	c.batchNotice.Set("")

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
		defer cancel()

		res, err := c.svc.BatchTriageEntities(ctx, domain.EntityBatchTriageInput{
			Items:        items,
			TriageStatus: targetStatus,
			Actor:        domain.TriageActorHuman,
		})
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			c.batchSubmitting.Set(false)
			if c.closed.Load() {
				return
			}
			if err != nil {
				c.batchError.Set("批量分拣失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			if submitSessionGen == c.batchSessionGen {
				c.pruneCompletedBatchSelection(res)
			}
			c.batchFeedback.Set(formatBatchResultSummary("设为"+formatTriageStatusLabel(targetStatus), res))
			c.scheduleInboxEventBusRefresh()
		})
		c.notifyAsyncWake()
	}()
}

// BatchSetRead submits a human-only batch read/unread update under single-flight locking.
func (c *inboxController) BatchSetRead(read bool) {
	if c.closed.Load() || c.isBatchSelectionBlockedPeek() {
		return
	}
	sel := c.batchSelected.Peek()
	if len(sel) == 0 {
		c.batchError.Set("请先勾选至少一条事项")
		return
	}

	entityIDs := make([]string, 0, len(sel))
	added := make(map[string]struct{}, len(sel))
	for _, ent := range c.listState.Peek().entities {
		if _, ok := sel[ent.ID]; ok {
			entityIDs = append(entityIDs, ent.ID)
			added[ent.ID] = struct{}{}
		}
	}
	var remaining []string
	for id := range sel {
		if _, ok := added[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	sort.Strings(remaining)
	entityIDs = append(entityIDs, remaining...)

	submitSessionGen := c.batchSessionGen
	c.batchSubmitting.Set(true)
	c.batchFeedback.Set("")
	c.batchError.Set("")
	c.batchNotice.Set("")

	actionLabel := "标为未读"
	if read {
		actionLabel = "标为已读"
	}

	c.asyncInFlight.Add(1)
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
		defer cancel()

		res, err := c.svc.BatchSetEntitiesRead(ctx, domain.EntityBatchSetReadInput{
			EntityIDs: entityIDs,
			Read:      read,
			Actor:     domain.TriageActorHuman,
		})
		if c.closed.Load() {
			c.finishAsyncOp()
			return
		}
		c.uiCtx.Post(func() {
			defer c.finishAsyncOp()
			c.batchSubmitting.Set(false)
			if c.closed.Load() {
				return
			}
			if err != nil {
				c.batchError.Set("批量更新已读状态失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			if submitSessionGen == c.batchSessionGen {
				c.pruneCompletedBatchSelection(res)
			}
			c.batchFeedback.Set(formatBatchResultSummary(actionLabel, res))
			c.scheduleInboxEventBusRefresh()
		})
		c.notifyAsyncWake()
	}()
}

func (c *inboxController) pruneCompletedBatchSelection(res domain.EntityBatchResult) {
	next := cloneBatchSelected(c.batchSelected.Peek())
	for _, id := range res.SucceededIDs {
		delete(next, id)
	}
	for _, id := range res.SkippedNoOpIDs {
		delete(next, id)
	}
	c.batchSelected.Set(next)
}

func formatBatchResultSummary(actionLabel string, res domain.EntityBatchResult) string {
	var parts []string
	if len(res.SucceededIDs) > 0 {
		parts = append(parts, fmt.Sprintf("已%s %d 项", actionLabel, len(res.SucceededIDs)))
	}
	if len(res.SkippedNoOpIDs) > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d 项（无变更）", len(res.SkippedNoOpIDs)))
	}
	if len(res.Failed) > 0 {
		conflictCount := 0
		notFoundCount := 0
		for _, f := range res.Failed {
			switch f.Code {
			case domain.ErrCodeTriageConflict:
				conflictCount++
			case domain.ErrCodeNotFound:
				notFoundCount++
			}
		}
		if conflictCount > 0 && notFoundCount == 0 {
			parts = append(parts, fmt.Sprintf("%d 项版本冲突已跳过（已保留勾选）", conflictCount))
		} else if notFoundCount > 0 && conflictCount == 0 {
			parts = append(parts, fmt.Sprintf("%d 项已不存在", notFoundCount))
		} else {
			parts = append(parts, fmt.Sprintf("%d 项未完成", len(res.Failed)))
		}
	}
	if len(parts) == 0 {
		return "未产生变更"
	}
	return strings.Join(parts, "，")
}

func cloneBatchSelected(in map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func batchSelectedEqual(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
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

	knownCatalog := cloneSourceCatalog(c.sourceCatalog.Peek())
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
		nextBeforeSeq:       cloneInt64Ptr(res.entOut.NextBeforeSeq),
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
	knownCatalog := cloneSourceCatalog(c.sourceCatalog.Peek())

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
				nextBeforeSeq:       cloneInt64Ptr(res.entOut.NextBeforeSeq),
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
			nextDet.nextBeforeSeq = cloneInt64Ptr(out.NextBeforeSeq)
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
	mergedEnt.ReadAt = cloneStringPtr(updated.ReadAt)
	mergedView := curDet.viewingMessage.Clone()
	mergedView.ReadStatus = updated.ReadStatus
	mergedView.ReadAt = cloneStringPtr(updated.ReadAt)
	nextDet := curDet
	nextDet.entity = mergedEnt
	nextDet.viewingMessage = mergedView
	c.detail.Set(nextDet)
	c.scheduleInboxEventBusRefresh()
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
	id := det.entity.ID
	if d, ok := c.drafts[id]; ok {
		return d
	}
	base := det.entity
	baseSeq := base.ObservationSeq
	if det.viewingMessage.ObservationSeq > 0 {
		baseSeq = det.viewingMessage.ObservationSeq
	}
	d := &TriageDraft{
		EntityID:           id,
		BaseRevision:       base.TriageRevision,
		BaseObservationSeq: baseSeq,
		BaseStatus:         base.TriageStatus,
		BaseSummary:        cloneStringPtr(base.Summary),
		BaseLabels:         cloneStringSlice(base.Labels),
		Status:             base.TriageStatus,
		SummaryText:        stringPtrValue(base.Summary),
		Labels:             cloneStringSlice(base.Labels),
		EditingLabelIndex:  -1,
	}
	c.drafts[id] = d
	return d
}

func (c *inboxController) resetEditorSignals() {
	c.editorStatus.Set(domain.TriageStatusUntriaged)
	c.editorSummary.Set("")
	c.editorLabels.Set([]string{})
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

func (c *inboxController) pruneBatchSelectionAgainstLoaded(entities []domain.EntityListItem) {
	if c.batchSelected == nil {
		return
	}
	cur := c.batchSelected.Peek()
	if len(cur) == 0 {
		return
	}
	loadedSet := make(map[string]struct{}, len(entities))
	for _, ent := range entities {
		loadedSet[ent.ID] = struct{}{}
	}
	changed := false
	for id := range cur {
		if _, exists := loadedSet[id]; !exists {
			changed = true
			break
		}
	}
	if !changed {
		return
	}
	next := make(map[string]int64, len(cur))
	for id, rev := range cur {
		if _, exists := loadedSet[id]; exists {
			next[id] = rev
		}
	}
	c.batchSelected.Set(next)
}

func (c *inboxController) syncEditorFromEntity(ent domain.Entity) {
	c.editorStatus.Set(ent.TriageStatus)
	c.editorSummary.Set(stringPtrValue(ent.Summary))
	c.editorLabels.Set(cloneStringSlice(ent.Labels))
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
		if latest := c.serverLatest.Peek(); latest == nil || (latest.TriageRevision == d.BaseRevision && latest.ObservationSeq == d.BaseObservationSeq) {
			delete(c.drafts, d.EntityID)
		}
	}
}

// SetDraftStatus updates the selected entity's draft triage_status without altering summary or labels.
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

// OnNewLabelInputChanged persists in-flight new-label input per entity (R2).
func (c *inboxController) OnNewLabelInputChanged() {
	d := c.ensureDraftForSelected()
	if d == nil {
		return
	}
	d.NewLabelInput = c.newLabelInput.Peek()
	c.commitDraftDirtyState(d)
}

// OnEditingLabelTextChanged persists in-flight inline label edit text per entity (R2).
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
	if selID := c.selectedEntityID.Peek(); selID != "" {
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
	if selID := c.selectedEntityID.Peek(); selID != "" {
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

// DiscardDraftAndReloadLatest discards unsaved edits for the selected entity and loads
// the freshest server snapshot and latest observation head.
func (c *inboxController) DiscardDraftAndReloadLatest() {
	selID := c.selectedEntityID.Peek()
	if selID == "" {
		return
	}
	delete(c.drafts, selID)
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")
	c.actionError.Set("")
	c.actionFeedback.Set("已加载最新状态")

	if c.detailCancel != nil {
		c.detailCancel()
		c.detailCancel = nil
	}
	c.bumpDetailReqGen()
	c.userDetailInFlight = false
	c.detailRefreshPending.Store(false)

	ctx := context.Background()
	knownCatalog := cloneSourceCatalog(c.sourceCatalog.Peek())
	res := c.fetchDetailAsyncPayload(ctx, selID, "", defaultDetailObservationsLimit, true, knownCatalog)
	if res.err != nil {
		c.actionError.Set("加载最新事项失败：" + sanitizeUserVisibleSummary(res.err.Error()))
		return
	}
	ent := res.entOut.Entity.Clone()
	headMsg := res.entOut.HeadMessage.Clone()
	viewMsg := res.msgOut.Message.Clone()
	dispName, tomb := c.resolveSourceDisplayPeek(ent.SourceKey, "")
	if res.sourceInfo != nil {
		dispName = res.sourceInfo.DisplayName
		tomb = res.sourceInfo.IsUninstalledPlugin()
	}

	c.serverLatest.Set(&ent)
	c.selectedMessageID.Set(viewMsg.ID)
	c.bodyContent.Set(viewMsg.Content)
	c.detail.Set(detailState{
		loaded:              true,
		entity:              ent,
		headMessage:         headMsg,
		viewingMessage:      viewMsg,
		observations:        cloneObservations(res.entOut.Observations),
		hasMoreObservations: res.entOut.HasMoreObservations,
		nextBeforeSeq:       cloneInt64Ptr(res.entOut.NextBeforeSeq),
		deliveries:          res.msgOut.Deliveries,
		sourceDisplayName:   dispName,
		sourceTombstoned:    tomb,
	})
	c.syncEditorFromEntity(ent)
	c.scheduleInboxEventBusRefresh()
}

// QuickTriage submits an atomic human status transition (including "退回待分拣" -> untriaged)
// using PatchPreserve for summary and labels so unsaved text/label drafts are never clobbered.
func (c *inboxController) QuickTriage(targetStatus domain.TriageStatus) {
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	id := det.entity.ID
	expectedRev := det.entity.TriageRevision
	basedOnSeq := det.entity.ObservationSeq
	if d := c.drafts[id]; d != nil {
		expectedRev = d.BaseRevision
		basedOnSeq = d.BaseObservationSeq
	}

	input := domain.EntityTriageInput{
		EntityID:         id,
		TriageStatus:     targetStatus,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: expectedRev,
		BasedOnSeq:       domain.Ptr(basedOnSeq),
		Summary:          domain.Preserve[string](),
		Labels:           domain.Preserve[[]string](),
		ExplicitStatus:   true,
	}
	c.executeTriage(input, true)
}

// SubmitDraft saves the user's draft triage edits with strict tri-state FieldPatch, CAS,
// BasedOnSeq staleness check, and R1 ExplicitStatus preservation.
func (c *inboxController) SubmitDraft() {
	det := c.detail.Peek()
	if !det.loaded {
		return
	}
	id := det.entity.ID
	d := c.drafts[id]

	expectedRev := det.entity.TriageRevision
	basedOnSeq := det.entity.ObservationSeq
	targetStatus := c.editorStatus.Peek()
	summaryPatch := domain.Preserve[string]()
	labelsPatch := domain.Preserve[[]string]()
	explicitStatus := false

	if d != nil {
		expectedRev = d.BaseRevision
		basedOnSeq = d.BaseObservationSeq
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

	input := domain.EntityTriageInput{
		EntityID:         id,
		TriageStatus:     targetStatus,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: expectedRev,
		BasedOnSeq:       domain.Ptr(basedOnSeq),
		Summary:          summaryPatch,
		Labels:           labelsPatch,
		ExplicitStatus:   explicitStatus,
	}
	c.executeTriage(input, false)
}

func (c *inboxController) executeTriage(input domain.EntityTriageInput, quickStatusOnly bool) {
	updated, err := c.svc.TriageEntity(context.Background(), input)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) {
			switch domErr.Code {
			case domain.ErrCodeTriageConflict:
				c.openOrUpdateConflictDialog(input, quickStatusOnly, domErr)
				return
			case domain.ErrCodeStaleObservation:
				c.handleStaleObservationError(input, domErr)
				return
			}
		}
		c.actionError.Set("保存分拣失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	c.applySuccessfulTriage(updated, quickStatusOnly)
}

func (c *inboxController) handleStaleObservationError(input domain.EntityTriageInput, domErr *domain.Error) {
	// If the conflict confirmation dialog is already open for this entity, advance its
	// ServerLatest (including ObservationSeq) so the user can review and confirm without looping.
	if c.conflictOpen.Peek() {
		if cs := c.conflictState.Peek(); cs != nil && cs.EntityID == input.EntityID {
			c.openOrUpdateConflictDialog(input, cs.QuickStatusOnly, domErr)
			c.scheduleInboxEventBusRefresh()
			return
		}
	}

	var latestSeq int64
	if domErr.CurrentEntity != nil {
		cp := domErr.CurrentEntity.Clone()
		latestSeq = cp.ObservationSeq
		c.serverLatest.Set(&cp)
	}
	baseSeq := int64(0)
	if input.BasedOnSeq != nil {
		baseSeq = *input.BasedOnSeq
	}
	if latestSeq > 0 && baseSeq > 0 {
		c.staleObservationNotice.Set(fmt.Sprintf(
			"该事项已有新观测（#%d），当前编辑基于快照 #%d，本地草稿已保留。请点击「切换至最新快照」核对后再保存。",
			latestSeq,
			baseSeq,
		))
	} else {
		c.staleObservationNotice.Set("该事项已有更新的观测快照，本地草稿已保留。请切换至最新快照核对后再保存。")
	}
	c.actionError.Set("")
	// Trigger an async single-flight refresh so the latest observation appears in the timeline immediately.
	c.scheduleInboxEventBusRefresh()
}

func (c *inboxController) applySuccessfulTriage(updated domain.Entity, quickStatusOnly bool) {
	c.conflictOpen.Set(false)
	c.conflictState.Set(nil)
	c.actionError.Set("")
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")

	id := updated.ID
	fresh := updated.Clone()
	c.serverLatest.Set(&fresh)

	curDet := c.detail.Peek()
	nextDet := curDet
	nextDet.loaded = true
	nextDet.entity = fresh
	nextDet.viewingMessage.TriageStatus = fresh.TriageStatus
	nextDet.viewingMessage.TriagedBy = cloneActorPtr(fresh.TriagedBy)
	nextDet.viewingMessage.TriagedAt = cloneStringPtr(fresh.TriagedAt)
	nextDet.viewingMessage.TriageRevision = fresh.TriageRevision
	nextDet.viewingMessage.Summary = cloneStringPtr(fresh.Summary)
	nextDet.viewingMessage.Labels = cloneStringSlice(fresh.Labels)
	c.detail.Set(nextDet)

	if quickStatusOnly {
		if d := c.drafts[id]; d != nil && d.HasPendingEdits() {
			// R1 & R2: rebuild draft baseline from the returned server snapshot,
			// preserving truly modified fields and in-flight label inputs while
			// syncing non-dirty fields so subsequent saves never resurrect stale values.
			d.RebaseFromServer(fresh, true)
			c.applyDraftToEditor(d)
			c.commitDraftDirtyState(d)
		} else {
			delete(c.drafts, id)
			c.syncEditorFromEntity(fresh)
		}
		if fresh.TriageStatus == domain.TriageStatusUntriaged {
			c.actionFeedback.Set("已退回待分拣")
		} else {
			c.actionFeedback.Set("已更新状态：" + formatTriageStatusLabel(fresh.TriageStatus))
		}
	} else {
		if d := c.drafts[id]; d != nil && d.HasInFlightLabelInput() {
			d.StatusDirty = false
			d.StatusExplicit = false
			d.SummaryDirty = false
			d.LabelsDirty = false
			d.RebaseFromServer(fresh, true)
			c.applyDraftToEditor(d)
			c.commitDraftDirtyState(d)
		} else {
			delete(c.drafts, id)
			c.syncEditorFromEntity(fresh)
		}
		c.actionFeedback.Set("已保存分拣")
	}

	c.scheduleInboxEventBusRefresh()
}

func (c *inboxController) openOrUpdateConflictDialog(
	input domain.EntityTriageInput,
	quickStatusOnly bool,
	domErr *domain.Error,
) {
	var serverSnap domain.Entity
	entityTitle := c.detail.Peek().headMessage.Title
	if domErr.CurrentEntity != nil {
		serverSnap = domErr.CurrentEntity.Clone()
	} else if out, err := c.getEntityFn(context.Background(), domain.EntityGetInput{EntityID: input.EntityID}); err == nil {
		serverSnap = out.Entity.Clone()
		if out.HeadMessage.Title != "" {
			entityTitle = out.HeadMessage.Title
		}
	} else {
		c.actionError.Set("检测到并发更新，但无法读取最新事项：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	c.serverLatest.Set(&serverSnap)

	localSummary := c.editorSummary.Peek()
	localLabels := cloneStringSlice(c.editorLabels.Peek())
	localSummaryChanged := input.Summary.Op != domain.PatchPreserve
	localLabelsChanged := input.Labels.Op != domain.PatchPreserve

	prev := c.conflictState.Peek()
	conflictCount := 1
	hint := "你编辑期间该事项已被其他操作更新。请对比服务端最新状态与本地草稿后决定。"
	if prev != nil && prev.EntityID == input.EntityID && c.conflictOpen.Peek() {
		conflictCount = prev.ConflictCount + 1
		if domErr.Code == domain.ErrCodeStaleObservation ||
			(serverSnap.ObservationSeq > prev.ServerLatest.ObservationSeq && serverSnap.TriageRevision == prev.ServerLatest.TriageRevision) {
			hint = fmt.Sprintf(
				"确认覆盖期间服务端收到新观测（观测 #%d · 版本 #%d），已阻止无条件覆盖，请重新核对。",
				serverSnap.ObservationSeq,
				serverSnap.TriageRevision,
			)
		} else {
			hint = fmt.Sprintf(
				"确认覆盖期间服务端再次发生更新（最新版本 #%d · 观测 #%d），已阻止无条件覆盖，请重新核对。",
				serverSnap.TriageRevision,
				serverSnap.ObservationSeq,
			)
		}
	}

	cs := &TriageConflictState{
		EntityID:            input.EntityID,
		EntityTitle:         entityTitle,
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
	delete(c.drafts, cs.EntityID)
	c.serverUpdateNotice.Set("")
	c.staleObservationNotice.Set("")
	c.actionError.Set("")
	c.actionFeedback.Set("已放弃本地草稿并加载服务端最新状态")

	if c.detailCancel != nil {
		c.detailCancel()
		c.detailCancel = nil
	}
	c.bumpDetailReqGen()
	c.userDetailInFlight = false
	c.detailRefreshPending.Store(false)

	ctx := context.Background()
	knownCatalog := cloneSourceCatalog(c.sourceCatalog.Peek())
	res := c.fetchDetailAsyncPayload(ctx, cs.EntityID, "", defaultDetailObservationsLimit, true, knownCatalog)
	if res.err == nil {
		ent := res.entOut.Entity.Clone()
		headMsg := res.entOut.HeadMessage.Clone()
		viewMsg := res.msgOut.Message.Clone()
		dispName, tomb := c.resolveSourceDisplayPeek(ent.SourceKey, "")
		if res.sourceInfo != nil {
			dispName = res.sourceInfo.DisplayName
			tomb = res.sourceInfo.IsUninstalledPlugin()
		}
		c.serverLatest.Set(&ent)
		c.selectedMessageID.Set(viewMsg.ID)
		c.bodyContent.Set(viewMsg.Content)
		c.detail.Set(detailState{
			loaded:              true,
			entity:              ent,
			headMessage:         headMsg,
			viewingMessage:      viewMsg,
			observations:        cloneObservations(res.entOut.Observations),
			hasMoreObservations: res.entOut.HasMoreObservations,
			nextBeforeSeq:       cloneInt64Ptr(res.entOut.NextBeforeSeq),
			deliveries:          res.msgOut.Deliveries,
			sourceDisplayName:   dispName,
			sourceTombstoned:    tomb,
		})
		c.syncEditorFromEntity(ent)
	} else {
		fresh := cs.ServerLatest.Clone()
		curDet := c.detail.Peek()
		curDet.loaded = true
		curDet.entity = fresh
		c.detail.Set(curDet)
		c.syncEditorFromEntity(fresh)
	}
	c.scheduleInboxEventBusRefresh()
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
	retryInput.BasedOnSeq = domain.Ptr(cs.ServerLatest.ObservationSeq)
	c.executeTriage(retryInput, cs.QuickStatusOnly)
}

// handleDeliveryEventBusUpdate coalesces committed delivery.% EventBus notifications
// onto the UI thread, updating both the Deliveries workspace and the selected observation
// snapshot's delivery summary without disturbing text selection or unsaved triage drafts.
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
// viewed observation snapshot (selectedMessageID), preserving body selection and triage drafts.
func (c *inboxController) refreshSelectedMessageDeliveries() {
	selMsgID := c.selectedMessageID.Peek()
	if selMsgID == "" {
		return
	}
	prev := c.detail.Peek()
	if !prev.loaded || prev.viewingMessage.ID != selMsgID {
		return
	}
	ctx, cancel := context.WithTimeout(c.bgCtx, c.refreshTimeout())
	defer cancel()
	out, err := c.getMessageFn(ctx, selMsgID)
	if err != nil {
		return
	}
	if c.selectedMessageID.Peek() != selMsgID {
		return
	}
	nextDet := prev
	nextDet.deliveries = out.Deliveries
	c.detail.Set(nextDet)
}

// NavigateToMessage jumps from Deliveries or Diagnostics straight to the exact historical
// observation snapshot messageID inside its owning entity, aligning the inbox group and
// clearing blocking overlay filters without marking the entity read.
func (c *inboxController) NavigateToMessage(messageID string) {
	if messageID == "" || c.closed.Load() {
		return
	}
	out, err := c.getMessageFn(context.Background(), messageID)
	if err != nil {
		c.actionError.Set("定位原消息失败：" + sanitizeUntrustedText(err.Error()))
		return
	}
	entityID := out.Message.EntityID
	if entityID == "" {
		c.actionError.Set("定位原消息失败：消息未关联事项")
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

	c.clearBatchSelection()
	c.cancelSearchDebounceUI()
	c.searchInput.Set("")
	c.activeSearchQuery.Set("")
	c.unreadOnly.Set(false)
	c.sourceFilter.Set("")
	c.labelFilter.Set("")
	c.labelFilterInput.Set("")
	c.showLabelFilterUI.Set(false)
	c.activeGroup.Set(targetGroup)
	c.NavigateToSection(SectionInbox)
	c.reloadListResetPagination()
	c.SelectEntityObservation(entityID, messageID)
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

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneActorPtr(p *domain.TriageActor) *domain.TriageActor {
	if p == nil {
		return nil
	}
	v := *p
	return &v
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

func cloneSourceCatalog(in map[string]sourceDisplayInfo) map[string]sourceDisplayInfo {
	out := make(map[string]sourceDisplayInfo, len(in))
	for k, v := range in {
		out[k] = v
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

func sourceCatalogEqual(a, b map[string]sourceDisplayInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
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
	return entityListItemSlicesEqual(a.entities, b.entities)
}

func detailStateEqual(a, b detailState) bool {
	if a.loaded != b.loaded ||
		a.errMsg != b.errMsg ||
		a.hasMoreObservations != b.hasMoreObservations ||
		a.sourceDisplayName != b.sourceDisplayName ||
		a.sourceTombstoned != b.sourceTombstoned ||
		!equalOptInt64(a.nextBeforeSeq, b.nextBeforeSeq) {
		return false
	}
	if !entityEqual(a.entity, b.entity) ||
		!messageEqual(a.headMessage, b.headMessage) ||
		!messageEqual(a.viewingMessage, b.viewingMessage) {
		return false
	}
	if len(a.observations) != len(b.observations) {
		return false
	}
	for i := range a.observations {
		if !observationSummaryEqual(a.observations[i], b.observations[i]) {
			return false
		}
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
		equalOptString(a.OriginalURL, b.OriginalURL) &&
		a.LastActivityAt == b.LastActivityAt &&
		a.ReadStatus == b.ReadStatus &&
		equalOptString(a.ReadAt, b.ReadAt) &&
		a.TriageStatus == b.TriageStatus &&
		equalOptActor(a.TriagedBy, b.TriagedBy) &&
		equalOptString(a.TriagedAt, b.TriagedAt) &&
		a.HumanDismissProtected == b.HumanDismissProtected &&
		a.TriageRevision == b.TriageRevision &&
		equalOptString(a.Summary, b.Summary) &&
		slices.Equal(a.Labels, b.Labels)
}

func entityListItemEqual(a, b domain.EntityListItem) bool {
	return entityEqual(a.Entity, b.Entity) &&
		a.HeadTitle == b.HeadTitle &&
		a.HeadKind == b.HeadKind &&
		a.HeadContentType == b.HeadContentType &&
		a.HeadReceivedAt == b.HeadReceivedAt &&
		equalOptString(a.HeadOccurredAt, b.HeadOccurredAt) &&
		a.HeadChange == b.HeadChange &&
		a.SourceDisplayName == b.SourceDisplayName
}

func entityListItemSlicesEqual(a, b []domain.EntityListItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !entityListItemEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func observationSummaryEqual(a, b domain.EntityObservationSummary) bool {
	return a.MessageID == b.MessageID &&
		a.ObservationSeq == b.ObservationSeq &&
		a.Change == b.Change &&
		a.Kind == b.Kind &&
		a.Title == b.Title &&
		a.ReceivedAt == b.ReceivedAt &&
		equalOptString(a.OccurredAt, b.OccurredAt) &&
		equalOptString(a.OriginalURL, b.OriginalURL)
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

func equalOptString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalOptInt64(a, b *int64) bool {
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
