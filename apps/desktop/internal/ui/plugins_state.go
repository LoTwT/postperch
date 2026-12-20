package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
	"github.com/egoist/mygo"
	mygoui "github.com/egoist/mygo/ui"
)

const manualSyncTimeout = 65 * time.Second

type pluginReviewMode string

const (
	reviewModeInstall     pluginReviewMode = "install"
	reviewModeReauthorize pluginReviewMode = "reauthorize"
)

type reviewDerivedPreviewState struct {
	Hosts        []string
	Loopbacks    []string
	AuthBindings []plugins.AuthBinding
	IMAPEndpoint *plugins.ApprovedIMAPEndpoint
	IMAPUsername string
	Error        string
	Fingerprint  string
}

type pluginReviewState struct {
	Mode                 pluginReviewMode
	TargetInstanceID     string
	NewArtifactPath      string
	IsUpgrade            bool
	UpgradeFromVersion   string
	Preview              *scheduler.PluginPreview
	OldApprovedSHA256    string
	OldManifestHash      string
	OldManifest          *plugins.Manifest
	ConfigSpecs          []configFieldSpec
	PermissionDiffs      []string
	ResolvedDerivedHosts []string
	ResolvedLoopbacks    []string
	ResolvedDerivedAuth  []plugins.AuthBinding
	ResolvedIMAPEndpoint *plugins.ApprovedIMAPEndpoint
	ResolvedIMAPUsername string
	TombstonedSources    []domain.Source
	Generation           int
}

type pluginDetailEditState struct {
	InstanceID       string
	RevisionKey      string
	Manifest         *plugins.Manifest
	Approval         *plugins.ApprovalRecord
	BaseConfig       map[string]any
	ConfigSpecs      []configFieldSpec
	BoundSource      *domain.Source
	SourceMCPAllowed bool
	SourceMCPLoadErr string
	TargetConfig     *domain.TargetConfig
	InFlightCount    int
	SecretPresence   map[string]bool
	DerivedDiff      derivedTargetsDiff
}

type pluginsController struct {
	svc    *application.AppService
	parent *inboxController
	opts   MainViewOptions

	closed       atomic.Bool
	reloadQueued atomic.Bool
	reloadDirty  atomic.Bool
	opCtx        context.Context
	opCancel     context.CancelFunc

	// Inventory & selection
	instances       *mygoui.Signal[[]domain.PluginInstance]
	officialCatalog *mygoui.Signal[[]official.CatalogItem]
	selectedID      *mygoui.Signal[string]
	editState       *mygoui.Signal[*pluginDetailEditState]

	// Dynamic config editor signals for selected instance (keyed by schema property key)
	cfgStrSignals              map[string]*mygoui.Signal[string]
	cfgBoolSignals             map[string]*mygoui.Signal[bool]
	cfgDirty                   *mygoui.Signal[bool]
	approveDerived             *mygoui.Signal[bool]
	approvedDerivedFingerprint *mygoui.Signal[string]
	derivedDiff                *mygoui.Signal[derivedTargetsDiff]

	// Source inbox linkage & MCP visibility toggle signals for selected active source instance
	sourceAutoArchive *mygoui.Signal[bool]
	sourceMCPAllowed  *mygoui.Signal[bool]
	sourceMCPLoadErr  *mygoui.Signal[string]

	// Target delivery strategy signals for selected target instance
	targetIdemSig        *mygoui.Signal[string]
	targetMaxAttemptsSig *mygoui.Signal[string]

	// Write-only secret inputs strictly isolated by (instanceID, secretRef) and wiped on switch/install/uninstall (R4)
	secretInputs map[string]map[string]*mygoui.Signal[string]

	// Async per-instance in-flight operation flags (R6)
	syncingInstances *mygoui.Signal[map[string]bool]
	testingInstances *mygoui.Signal[map[string]bool]

	// Import path bar (alongside native file picker)
	showImportBar   *mygoui.Signal[bool]
	importPathInput *mygoui.Signal[string]

	// Feedback / error / test connection banners
	feedbackMsg       *mygoui.Signal[string]
	errorMsg          *mygoui.Signal[string]
	testConnResultMsg *mygoui.Signal[string]
	testConnResultOK  *mygoui.Signal[bool]

	// Static Manifest Permission Review modal (Install & Reauthorize)
	reviewOpen              *mygoui.Signal[bool]
	reviewState             *mygoui.Signal[*pluginReviewState]
	reviewDisplayName       *mygoui.Signal[string]
	reviewNewDisplayName    string                 // preserves default or user-edited display name for "new" mode
	reviewRestoreMode       *mygoui.Signal[string] // "new" (default) | "restore"
	reviewRestoreSourceKey  *mygoui.Signal[string]
	reviewTargetID          *mygoui.Signal[string]
	reviewTargetIdem        *mygoui.Signal[string]
	reviewTargetMaxAttempts *mygoui.Signal[string]
	reviewLoopbackConfirmed *mygoui.Signal[bool]
	reviewError             *mygoui.Signal[string]
	reviewDerivedPreview    *mygoui.Signal[reviewDerivedPreviewState]
	reviewCfgStrSignals     map[string]*mygoui.Signal[string]
	reviewCfgBoolSignals    map[string]*mygoui.Signal[bool]
	reviewSecretInputs      map[string]*mygoui.Signal[string]
	reviewGen               int
	reviewBusy              *mygoui.Signal[bool]
	reviewSubmitting        atomic.Bool

	// Uninstall secondary confirmation modal
	uninstallOpen   *mygoui.Signal[bool]
	uninstallTarget *mygoui.Signal[*domain.PluginInstance]
}

func newPluginsController(svc *application.AppService, parent *inboxController, opts MainViewOptions) *pluginsController {
	baseCtx := context.Background()
	if parent != nil && parent.bgCtx != nil {
		baseCtx = parent.bgCtx
	}
	opCtx, opCancel := context.WithCancel(baseCtx)
	return &pluginsController{
		svc:                  svc,
		parent:               parent,
		opts:                 opts,
		opCtx:                opCtx,
		opCancel:             opCancel,
		cfgStrSignals:        make(map[string]*mygoui.Signal[string]),
		cfgBoolSignals:       make(map[string]*mygoui.Signal[bool]),
		secretInputs:         make(map[string]map[string]*mygoui.Signal[string]),
		reviewCfgStrSignals:  make(map[string]*mygoui.Signal[string]),
		reviewCfgBoolSignals: make(map[string]*mygoui.Signal[bool]),
		reviewSecretInputs:   make(map[string]*mygoui.Signal[string]),
	}
}

func (p *pluginsController) init() {
	// Load initial snapshot BEFORE constructing signals so init() never triggers owned signal writes.
	initList, initErr := p.svc.ListPlugins(context.Background(), nil)
	initErrMsg := ""
	if initErr != nil {
		initErrMsg = "读取插件列表失败：" + sanitizeUserVisibleSummary(initErr.Error())
		initList = []domain.PluginInstance{}
	}
	initSelID := ""
	var initEdit *pluginDetailEditState
	initSourceAutoArchive := false
	initSourceMCPAllowed := false
	initSourceMCPLoadErr := ""
	initTargetIdem := string(domain.TargetIdempotencyUnknown)
	initTargetMaxAttempts := "1"
	if len(initList) > 0 {
		first := initList[0].Clone()
		initSelID = first.InstanceID
		initEdit = p.buildInitialEditState(first)
		if initEdit != nil && initEdit.BoundSource != nil {
			initSourceAutoArchive = initEdit.BoundSource.AutoArchiveOnTerminal
			initSourceMCPAllowed = initEdit.SourceMCPAllowed
			initSourceMCPLoadErr = initEdit.SourceMCPLoadErr
		}
		if initEdit != nil && initEdit.TargetConfig != nil {
			initTargetIdem = string(initEdit.TargetConfig.Idempotency)
			initTargetMaxAttempts = strconv.Itoa(initEdit.TargetConfig.MaxAttempts)
		}
	}

	p.instances = mygoui.NewSignalFunc(initList, pluginInstancesEqual)
	p.officialCatalog = mygoui.NewSignalFunc(p.svc.ListOfficialCatalog(), catalogItemsEqual)
	p.selectedID = mygoui.NewSignal(initSelID)
	p.editState = mygoui.NewSignal[*pluginDetailEditState](initEdit)

	p.cfgDirty = mygoui.NewSignal(false)
	p.approveDerived = mygoui.NewSignal(false)
	p.approvedDerivedFingerprint = mygoui.NewSignal("")
	p.derivedDiff = mygoui.NewSignalFunc(derivedTargetsDiff{}, derivedTargetsDiffEqual)
	p.syncingInstances = mygoui.NewSignalFunc(map[string]bool{}, maps.Equal)
	p.testingInstances = mygoui.NewSignalFunc(map[string]bool{}, maps.Equal)

	p.sourceAutoArchive = mygoui.NewSignal(initSourceAutoArchive)
	p.sourceMCPAllowed = mygoui.NewSignal(initSourceMCPAllowed)
	p.sourceMCPLoadErr = mygoui.NewSignal(initSourceMCPLoadErr)
	p.targetIdemSig = mygoui.NewSignal(initTargetIdem)
	p.targetMaxAttemptsSig = mygoui.NewSignal(initTargetMaxAttempts)

	p.showImportBar = mygoui.NewSignal(false)
	p.importPathInput = mygoui.NewSignal("")

	p.feedbackMsg = mygoui.NewSignal("")
	p.errorMsg = mygoui.NewSignal(initErrMsg)
	p.testConnResultMsg = mygoui.NewSignal("")
	p.testConnResultOK = mygoui.NewSignal(false)

	p.reviewOpen = mygoui.NewSignal(false)
	p.reviewState = mygoui.NewSignal[*pluginReviewState](nil)
	p.reviewDisplayName = mygoui.NewSignal("")
	p.reviewRestoreMode = mygoui.NewSignal("new")
	p.reviewRestoreSourceKey = mygoui.NewSignal("")
	p.reviewTargetID = mygoui.NewSignal("")
	p.reviewTargetIdem = mygoui.NewSignal(string(domain.TargetIdempotencyDeliveryID))
	p.reviewTargetMaxAttempts = mygoui.NewSignal("3")
	p.reviewLoopbackConfirmed = mygoui.NewSignal(false)
	p.reviewError = mygoui.NewSignal("")
	p.reviewDerivedPreview = mygoui.NewSignalFunc(reviewDerivedPreviewState{}, reviewDerivedPreviewEqual)
	p.reviewBusy = mygoui.NewSignal(false)

	p.uninstallOpen = mygoui.NewSignal(false)
	p.uninstallTarget = mygoui.NewSignal[*domain.PluginInstance](nil)

	// OnPluginStateChange is subscribed early in inboxController.init() BEFORE initial reads
	// so plugins installed/updated during startup initialization are never missed (R3).
	mygoui.OnCleanup(func() {
		p.Close()
	})
}

func (p *pluginsController) Close() {
	if p == nil {
		return
	}
	if p.closed.Swap(true) {
		return
	}
	if p.opCancel != nil {
		p.opCancel()
	}
}

func (p *pluginsController) scheduleRefreshFromEvent() {
	if p.closed.Load() {
		return
	}
	p.reloadDirty.Store(true)
	if p.reloadQueued.CompareAndSwap(false, true) {
		p.parent.uiCtx.Post(p.drainRefreshFromEvent)
	}
}

func (p *pluginsController) drainRefreshFromEvent() {
	if p.closed.Load() {
		p.reloadQueued.Store(false)
		p.reloadDirty.Store(false)
		return
	}
	p.reloadDirty.Store(false)
	if p.parent != nil && p.parent.activeSection.Peek() != SectionPlugins {
		// P2-15: Keep sidebar/inbox/deliveries catalogs synchronized while deferring the heavy
		// Plugins page edit-form/Keychain reload until the user navigates to SectionPlugins.
		if p.parent.ready.Load() {
			p.parent.syncDerivedCatalogs(p.parent.listState.Peek().entities)
			if p.parent.deliveries != nil {
				p.parent.deliveries.refreshTargetCatalog()
			}
		}
	} else {
		p.Refresh(false)
	}
	p.reloadQueued.Store(false)
	if !p.closed.Load() && p.reloadDirty.Load() {
		if p.reloadQueued.CompareAndSwap(false, true) {
			p.parent.uiCtx.Post(p.drainRefreshFromEvent)
		}
	}
}

func (p *pluginsController) loadPluginEditSnapshot(inst domain.PluginInstance) *pluginDetailEditState {
	manifest := decodePluginManifest(inst.ApprovedManifestJSON)
	approval := decodeApprovalRecord(inst.ApprovalRecordJSON)
	baseCfg := decodePluginConfigMap(inst.ConfigJSON)

	var specs []configFieldSpec
	if manifest != nil {
		specs = parseConfigSchemaForManifest(manifest)
	}

	var boundSource *domain.Source
	sourceMCPAllowed := false
	sourceMCPLoadErr := ""
	if inst.Kind == domain.PluginKindSource {
		boundSource = p.loadBoundSourceForInstance(inst.InstanceID)
		if boundSource != nil {
			excluded, exErr := p.svc.GetMCPExcludedSourceKeys(context.Background())
			if exErr != nil {
				sourceMCPLoadErr = "读取本地 MCP 可见性设置失败：" + sanitizeUserVisibleSummary(exErr.Error())
				// Fail closed on first load or source switch (false); across consecutive
				// read failures on the same source, keep the last known state from prevES.
				if p.editState != nil {
					if prevES := p.editState.Peek(); prevES != nil && prevES.BoundSource != nil &&
						prevES.BoundSource.SourceKey == boundSource.SourceKey {
						sourceMCPAllowed = prevES.SourceMCPAllowed
					}
				}
			} else {
				sourceMCPAllowed = !slices.Contains(excluded, boundSource.SourceKey)
			}
		}
	}

	var boundTC *domain.TargetConfig
	var inFlight int
	if inst.Kind == domain.PluginKindTarget {
		if tcs, err := p.svc.ListTargetConfigs(context.Background(), false); err == nil {
			for i := range tcs {
				if tcs[i].PluginInstanceID == inst.InstanceID {
					tc := tcs[i]
					boundTC = &tc
					break
				}
			}
		}
		if boundTC != nil {
			inFlight = p.countInFlightDeliveries(boundTC.TargetID)
		}
	}

	secretPresence, err := p.svc.PluginSecretStatus(context.Background(), inst.InstanceID)
	if err != nil {
		secretPresence = make(map[string]bool)
	}

	var targetRev int64
	if boundTC != nil {
		targetRev = boundTC.ConfigRevision
	}
	sourceKeyPart := ""
	if boundSource != nil {
		sourceKeyPart = fmt.Sprintf("%s:%t:%t:%s", boundSource.SourceKey, boundSource.AutoArchiveOnTerminal, sourceMCPAllowed, sourceMCPLoadErr)
	}
	imapBindPart := ""
	if approval != nil {
		if approval.ApprovedIMAPEndpoint != nil {
			imapBindPart = approval.ApprovedIMAPEndpoint.EndpointKey() + "|" + approval.ApprovedIMAPEndpoint.SecretRef
		}
		imapBindPart += "|" + approval.IMAPCredentialBoundEndpoint + "|" + approval.IMAPCredentialBoundSecretRef
	}
	return &pluginDetailEditState{
		InstanceID:       inst.InstanceID,
		RevisionKey:      fmt.Sprintf("%s|%s|%s|%d|%d|%s|%s|%s", inst.InstanceID, inst.ApprovedSHA256, inst.UpdatedAt, targetRev, inFlight, sourceKeyPart, imapBindPart, formatSecretPresenceKey(secretPresence)),
		Manifest:         manifest,
		Approval:         approval,
		BaseConfig:       baseCfg,
		ConfigSpecs:      specs,
		BoundSource:      boundSource,
		SourceMCPAllowed: sourceMCPAllowed,
		SourceMCPLoadErr: sourceMCPLoadErr,
		TargetConfig:     boundTC,
		InFlightCount:    inFlight,
		SecretPresence:   secretPresence,
	}
}

func (p *pluginsController) buildInitialEditState(inst domain.PluginInstance) *pluginDetailEditState {
	snap := p.loadPluginEditSnapshot(inst)
	strVals, boolVals := configValuesToDraft(snap.ConfigSpecs, snap.BaseConfig)
	for _, sp := range snap.ConfigSpecs {
		if sp.Type == configFieldBoolean {
			p.cfgBoolSignals[sp.Key] = mygoui.NewSignal(boolVals[sp.Key])
		} else {
			p.cfgStrSignals[sp.Key] = mygoui.NewSignal(strVals[sp.Key])
		}
	}
	if snap.Manifest != nil {
		for _, ref := range snap.Manifest.Permissions.Secrets {
			_ = p.getOrCreateSecretInput(inst.InstanceID, ref)
		}
	}
	return snap
}

func formatSecretPresenceKey(presence map[string]bool) string {
	if len(presence) == 0 {
		return ""
	}
	keys := make([]string, 0, len(presence))
	for k := range presence {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		if presence[k] {
			b.WriteString("=1;")
		} else {
			b.WriteString("=0;")
		}
	}
	return b.String()
}

// Refresh reloads installed plugin instances from SQLite and updates parent inbox/deliveries catalogs.
// When preserveDraft is false (background event), unsaved config edits and write-only secret inputs
// for the currently selected instance are strictly preserved.
func (p *pluginsController) Refresh(forceReloadDraft bool) {
	list, err := p.svc.ListPlugins(context.Background(), nil)
	if err != nil {
		p.errorMsg.Set("读取插件列表失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	p.instances.Set(list)
	p.officialCatalog.Set(p.svc.ListOfficialCatalog())

	// Keep parent sidebar/inbox/deliveries catalogs synchronized.
	if p.parent != nil && p.parent.ready.Load() {
		p.parent.syncDerivedCatalogs(p.parent.listState.Peek().entities)
		if p.parent.deliveries != nil {
			p.parent.deliveries.refreshTargetCatalog()
		}
	}

	curSel := p.selectedID.Peek()
	var selected *domain.PluginInstance
	for i := range list {
		if list[i].InstanceID == curSel {
			cp := list[i].Clone()
			selected = &cp
			break
		}
	}
	if selected == nil && len(list) > 0 {
		cp := list[0].Clone()
		selected = &cp
		p.clearAllSecretInputs()
		p.selectedID.Set(cp.InstanceID)
		p.resetDerivedApproval()
		forceReloadDraft = true
	} else if selected == nil {
		p.clearAllSecretInputs()
		p.selectedID.Set("")
		p.editState.Set(nil)
		p.cfgDirty.Set(false)
		p.resetDerivedApproval()
		return
	}

	p.loadEditState(*selected, forceReloadDraft || !p.cfgDirty.Peek())
}

// switchSelectedInstance is the single unified selection-transition entry point across
// sidebar/list selection, post-install activation, re-authorization, and uninstall (R4).
func (p *pluginsController) switchSelectedInstance(instanceID string, clearFeedback bool) {
	p.clearAllSecretInputs()
	p.selectedID.Set(instanceID)
	p.resetDerivedApproval()
	p.cfgDirty.Set(false)
	p.testConnResultMsg.Set("")
	if clearFeedback {
		p.feedbackMsg.Set("")
		p.errorMsg.Set("")
	}
}

func (p *pluginsController) SelectInstance(instanceID string) {
	if p.selectedID.Peek() == instanceID {
		return
	}
	p.switchSelectedInstance(instanceID, true)

	for _, inst := range p.instances.Peek() {
		if inst.InstanceID == instanceID {
			p.loadEditState(inst.Clone(), true)
			return
		}
	}
}

func (p *pluginsController) SelectedInstance() *domain.PluginInstance {
	selID := p.selectedID.Get()
	for _, inst := range p.instances.Get() {
		if inst.InstanceID == selID {
			cp := inst.Clone()
			return &cp
		}
	}
	return nil
}

func (p *pluginsController) SelectedInstancePeek() *domain.PluginInstance {
	selID := p.selectedID.Peek()
	for _, inst := range p.instances.Peek() {
		if inst.InstanceID == selID {
			cp := inst.Clone()
			return &cp
		}
	}
	return nil
}

func (p *pluginsController) loadEditState(inst domain.PluginInstance, resetForm bool) {
	snap := p.loadPluginEditSnapshot(inst)

	if snap.BoundSource != nil {
		p.sourceAutoArchive.Set(snap.BoundSource.AutoArchiveOnTerminal)
		p.sourceMCPAllowed.Set(snap.SourceMCPAllowed)
		p.sourceMCPLoadErr.Set(snap.SourceMCPLoadErr)
	} else {
		p.sourceAutoArchive.Set(false)
		p.sourceMCPAllowed.Set(false)
		p.sourceMCPLoadErr.Set("")
	}

	if resetForm {
		strVals, boolVals := configValuesToDraft(snap.ConfigSpecs, snap.BaseConfig)
		for _, sp := range snap.ConfigSpecs {
			if sp.Type == configFieldBoolean {
				p.getOrCreateCfgBoolSignal(sp.Key).Set(boolVals[sp.Key])
			} else {
				p.getOrCreateCfgStrSignal(sp.Key).Set(strVals[sp.Key])
			}
		}
		if snap.TargetConfig != nil {
			p.targetIdemSig.Set(string(snap.TargetConfig.Idempotency))
			p.targetMaxAttemptsSig.Set(strconv.Itoa(snap.TargetConfig.MaxAttempts))
		}
		p.cfgDirty.Set(false)
		p.resetDerivedApproval()
		p.derivedDiff.Set(derivedTargetsDiff{})
	} else {
		p.recomputeDerivedDiff(snap.Manifest, snap.Approval, snap.ConfigSpecs, snap.BaseConfig)
	}

	// Ensure write-only secret input signals exist for THIS instance only (R4).
	if snap.Manifest != nil {
		for _, ref := range snap.Manifest.Permissions.Secrets {
			_ = p.getOrCreateSecretInput(inst.InstanceID, ref)
		}
	}

	snap.DerivedDiff = p.derivedDiff.Peek()
	p.editState.Set(snap)
}

func (p *pluginsController) countInFlightDeliveries(targetID string) int {
	ctx := context.Background()
	limit := domain.MaxListLimit
	total := 0
	for _, st := range []domain.DeliveryStatus{domain.DeliveryStatusPending, domain.DeliveryStatusClaimed} {
		out, err := p.svc.ListDeliveries(ctx, domain.DeliveryListInput{
			TargetID: domain.Ptr(targetID),
			Status:   domain.Ptr(st),
			Limit:    &limit,
		})
		if err == nil {
			total += len(out.Deliveries)
		}
	}
	return total
}

func (p *pluginsController) getOrCreateCfgStrSignal(key string) *mygoui.Signal[string] {
	if sig, ok := p.cfgStrSignals[key]; ok {
		return sig
	}
	sig := mygoui.NewSignal("")
	p.cfgStrSignals[key] = sig
	return sig
}

func (p *pluginsController) getOrCreateCfgBoolSignal(key string) *mygoui.Signal[bool] {
	if sig, ok := p.cfgBoolSignals[key]; ok {
		return sig
	}
	sig := mygoui.NewSignal(false)
	p.cfgBoolSignals[key] = sig
	return sig
}

func (p *pluginsController) getOrCreateSecretInput(instanceID, ref string) *mygoui.Signal[string] {
	instMap, ok := p.secretInputs[instanceID]
	if !ok {
		instMap = make(map[string]*mygoui.Signal[string])
		p.secretInputs[instanceID] = instMap
	}
	if sig, ok := instMap[ref]; ok {
		return sig
	}
	sig := mygoui.NewSignal("")
	instMap[ref] = sig
	return sig
}

func (p *pluginsController) clearAllSecretInputs() {
	for _, instMap := range p.secretInputs {
		for _, sig := range instMap {
			sig.Set("")
		}
	}
}

func (p *pluginsController) resetDerivedApproval() {
	p.approveDerived.Set(false)
	p.approvedDerivedFingerprint.Set("")
}

func (p *pluginsController) syncApprovedDerivedFingerprint() {
	if p.approveDerived.Peek() {
		diff := p.derivedDiff.Peek()
		if diff.NeedsApproval {
			p.approvedDerivedFingerprint.Set(diff.Fingerprint())
			return
		}
	}
	p.approvedDerivedFingerprint.Set("")
}

func (p *pluginsController) isDerivedApprovalValid(diff derivedTargetsDiff) bool {
	if !diff.NeedsApproval {
		return true
	}
	fp := diff.Fingerprint()
	return fp != "" && p.approveDerived.Peek() && p.approvedDerivedFingerprint.Peek() == fp
}

func (p *pluginsController) isDerivedApprovalValidReactive() bool {
	diff := p.derivedDiff.Get()
	if !diff.NeedsApproval {
		return true
	}
	fp := diff.Fingerprint()
	return fp != "" && p.approveDerived.Get() && p.approvedDerivedFingerprint.Get() == fp
}

func (p *pluginsController) onConfigFieldChanged() {
	p.cfgDirty.Set(true)
	p.feedbackMsg.Set("")
	p.errorMsg.Set("")
	es := p.editState.Peek()
	if es == nil {
		return
	}
	p.recomputeDerivedDiff(es.Manifest, es.Approval, es.ConfigSpecs, es.BaseConfig)
}

func (p *pluginsController) recomputeDerivedDiff(
	manifest *plugins.Manifest,
	approval *plugins.ApprovalRecord,
	specs []configFieldSpec,
	baseCfg map[string]any,
) {
	if manifest == nil || approval == nil {
		p.derivedDiff.Set(derivedTargetsDiff{})
		p.resetDerivedApproval()
		return
	}
	strVals := make(map[string]string, len(specs))
	boolVals := make(map[string]bool, len(specs))
	for _, sp := range specs {
		if sp.Type == configFieldBoolean {
			boolVals[sp.Key] = p.getOrCreateCfgBoolSignal(sp.Key).Peek()
		} else {
			strVals[sp.Key] = p.getOrCreateCfgStrSignal(sp.Key).Peek()
		}
	}
	cfgMap, err := parseDraftToConfigMap(specs, strVals, boolVals, baseCfg)
	if err != nil {
		// Config is mid-edit / invalid URL: invalidate any previously checked derived approval (R3).
		p.resetDerivedApproval()
		return
	}
	diff, err := computeDerivedTargetsDiff(manifest, approval, cfgMap)
	if err != nil {
		p.resetDerivedApproval()
		return
	}
	p.derivedDiff.Set(diff)
	// R3: Any change to the exact derived-targets fingerprint immediately invalidates prior approval.
	if !diff.NeedsApproval || p.approvedDerivedFingerprint.Peek() != diff.Fingerprint() {
		p.resetDerivedApproval()
	}
}

// PickAndPreviewPlugin opens the native file dialog (or injectable PickPluginFile hook in tests)
// and immediately runs zero-execution PreviewArtifact to show the Static Permission Review dialog.
func (p *pluginsController) PickAndPreviewPlugin() {
	if p.reviewSubmitting.Load() {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	if p.opts.PickPluginFile != nil {
		path, err := p.opts.PickPluginFile()
		if err != nil {
			if errors.Is(err, mygo.ErrCanceled) {
				return
			}
			p.errorMsg.Set("选择插件文件失败：" + sanitizeUserVisibleSummary(err.Error()))
			return
		}
		if strings.TrimSpace(path) == "" {
			return
		}
		p.importPathInput.Set(path)
		p.OpenInstallPreview(path)
		return
	}

	// Native file picker runs off the UI thread so window rendering stays responsive.
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Title:       "选择本地单文件插件",
			ButtonLabel: "审查权限",
			Message:     "请选择单文件 ESM 插件（.ts / .js），宿主将在零代码执行下静态预审权限声明。",
			Filters: []mygo.FileFilter{
				{
					Name:       "PostPerch 插件脚本",
					Extensions: []string{"ts", "js", "mts", "mjs"},
				},
			},
		})
		p.parent.uiCtx.Post(func() {
			if p.closed.Load() {
				return
			}
			if err != nil {
				if errors.Is(err, mygo.ErrCanceled) {
					return
				}
				p.errorMsg.Set("打开文件选择器失败：" + sanitizeUserVisibleSummary(err.Error()))
				return
			}
			if len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
				return
			}
			p.importPathInput.Set(paths[0])
			p.OpenInstallPreview(paths[0])
		})
	}()
}

// OpenOfficialCatalogImport materializes an official catalog plugin into the immutable
// content-addressed catalog store and opens the exact same zero-privilege static permission
// review modal as local single-file imports.
func (p *pluginsController) OpenOfficialCatalogImport(pluginID string) {
	if p.reviewSubmitting.Load() {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")

	artifactPath, err := p.svc.MaterializeOfficialPlugin(pluginID)
	if err != nil {
		p.errorMsg.Set("准备官方插件制品失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	p.OpenInstallPreview(artifactPath)
}

// OpenOfficialUpgradePreview materializes the latest official catalog version for an installed
// instance and opens the full old-vs-new permission diff & upgrade review modal.
func (p *pluginsController) OpenOfficialUpgradePreview(inst domain.PluginInstance) {
	if p.reviewSubmitting.Load() {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")

	newPath, err := p.svc.MaterializeOfficialPlugin(inst.PluginID)
	if err != nil {
		p.errorMsg.Set("准备官方插件升级制品失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	p.OpenReauthorizePreview(inst.InstanceID, newPath)
}

// OpenInstallPreview runs zero-execution static PreviewArtifact and opens the permission review modal.
func (p *pluginsController) OpenInstallPreview(artifactPath string) {
	if p.reviewSubmitting.Load() {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	trimmed := strings.TrimSpace(artifactPath)
	if trimmed == "" {
		p.errorMsg.Set("请先选择或输入本地单文件插件路径")
		return
	}

	preview, err := p.svc.PreviewPlugin(trimmed, "")
	if err != nil {
		p.errorMsg.Set("静态权限预审失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	specs := parseConfigSchemaForManifest(&preview.Manifest)
	strVals, boolVals := configValuesToDraft(specs, nil)

	p.reviewCfgStrSignals = make(map[string]*mygoui.Signal[string], len(specs))
	p.reviewCfgBoolSignals = make(map[string]*mygoui.Signal[bool], len(specs))
	for _, sp := range specs {
		if sp.Type == configFieldBoolean {
			p.reviewCfgBoolSignals[sp.Key] = mygoui.NewSignal(boolVals[sp.Key])
		} else {
			p.reviewCfgStrSignals[sp.Key] = mygoui.NewSignal(strVals[sp.Key])
		}
	}

	p.reviewSecretInputs = make(map[string]*mygoui.Signal[string], len(preview.Manifest.Permissions.Secrets))
	for _, ref := range preview.Manifest.Permissions.Secrets {
		p.reviewSecretInputs[ref] = mygoui.NewSignal("")
	}

	var tombstoned []domain.Source
	if preview.Manifest.Role == plugins.RoleSource {
		if ts, tErr := p.svc.ListTombstonedSources(context.Background(), preview.Manifest.ID); tErr == nil {
			tombstoned = ts
		}
	}

	p.reviewNewDisplayName = preview.Manifest.Name
	p.reviewDisplayName.Set(preview.Manifest.Name)
	p.reviewRestoreMode.Set("new")
	p.reviewRestoreSourceKey.Set("")
	p.reviewTargetID.Set(defaultTargetIDFromManifest(preview.Manifest))
	p.reviewTargetIdem.Set(string(domain.TargetIdempotencyDeliveryID))
	p.reviewTargetMaxAttempts.Set("3")
	p.reviewLoopbackConfirmed.Set(false)
	p.reviewError.Set("")

	p.reviewGen++
	p.reviewState.Set(&pluginReviewState{
		Mode:              reviewModeInstall,
		Preview:           preview,
		ConfigSpecs:       specs,
		TombstonedSources: tombstoned,
		Generation:        p.reviewGen,
	})
	p.recomputeReviewDerivedTargets()
	p.reviewOpen.Set(true)
}

func (p *pluginsController) loadBoundSourceForInstance(instanceID string) *domain.Source {
	if strings.TrimSpace(instanceID) == "" {
		return nil
	}
	sources, err := p.svc.ListSources(context.Background(), domain.SourceListInput{
		Status: domain.Ptr(domain.SourceStatusActive),
	})
	if err != nil {
		return nil
	}
	for i := range sources {
		if sources[i].BoundInstanceID != nil && *sources[i].BoundInstanceID == instanceID {
			cp := sources[i].Clone()
			return &cp
		}
	}
	return nil
}

// OnSourceAutoArchiveChanged persists the opt-in auto_archive_on_terminal setting for the
// selected active source plugin instance via AppService.SetSourceAutoArchiveOnTerminal.
func (p *pluginsController) OnSourceAutoArchiveChanged() {
	es := p.editState.Peek()
	if es == nil || es.BoundSource == nil {
		return
	}
	want := p.sourceAutoArchive.Peek()
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	updated, err := p.svc.SetSourceAutoArchiveOnTerminal(context.Background(), es.BoundSource.SourceKey, want)
	if err != nil {
		p.sourceAutoArchive.Set(es.BoundSource.AutoArchiveOnTerminal)
		p.errorMsg.Set("更新上游终态自动归档设置失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	p.sourceAutoArchive.Set(updated.AutoArchiveOnTerminal)
	if updated.AutoArchiveOnTerminal {
		p.feedbackMsg.Set("已开启上游关闭/合并时自动归档待分拣事项（不影响跟进中与人工决定）。")
	} else {
		p.feedbackMsg.Set("已关闭上游终态自动归档。")
	}
	p.Refresh(false)
}

// OnSourceMCPAllowedChanged persists the source-level MCP visibility setting for the selected
// active source plugin instance via AppService.SetSourceMCPExcluded.
func (p *pluginsController) OnSourceMCPAllowedChanged() {
	es := p.editState.Peek()
	if es == nil || es.BoundSource == nil {
		return
	}
	if es.SourceMCPLoadErr != "" {
		p.sourceMCPAllowed.Set(es.SourceMCPAllowed)
		p.errorMsg.Set(es.SourceMCPLoadErr)
		return
	}
	wantAllowed := p.sourceMCPAllowed.Peek()
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	if _, err := p.svc.SetSourceMCPExcluded(context.Background(), es.BoundSource.SourceKey, !wantAllowed); err != nil {
		p.sourceMCPAllowed.Set(es.SourceMCPAllowed)
		p.errorMsg.Set("更新本地 MCP 可见性设置失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	p.sourceMCPAllowed.Set(wantAllowed)
	if wantAllowed {
		p.feedbackMsg.Set("已允许本地 MCP（AI 客户端）检索此来源内容。")
	} else {
		p.feedbackMsg.Set("已对本地 MCP（AI 客户端）隐藏此来源内容。")
	}
	p.Refresh(false)
}

// SelectReviewRestoreMode switches the Source install dialog between "new" (新建独立来源)
// and "restore" (恢复历史来源), preserving the "new" mode's default or user-edited display name.
func (p *pluginsController) SelectReviewRestoreMode(mode string) {
	prevMode := p.reviewRestoreMode.Peek()
	if mode != "restore" {
		if prevMode == "restore" {
			restoreName := p.reviewNewDisplayName
			if restoreName == "" {
				if rs := p.reviewState.Peek(); rs != nil && rs.Preview != nil {
					restoreName = rs.Preview.Manifest.Name
				}
			}
			p.reviewDisplayName.Set(restoreName)
		}
		p.reviewRestoreMode.Set("new")
		p.reviewRestoreSourceKey.Set("")
		p.reviewError.Set("")
		return
	}
	rs := p.reviewState.Peek()
	if rs == nil || len(rs.TombstonedSources) == 0 {
		p.reviewRestoreMode.Set("new")
		p.reviewRestoreSourceKey.Set("")
		return
	}
	if prevMode != "restore" {
		p.reviewNewDisplayName = p.reviewDisplayName.Peek()
	}
	p.reviewRestoreMode.Set("restore")
	p.reviewError.Set("")
	if p.reviewRestoreSourceKey.Peek() == "" {
		first := rs.TombstonedSources[0]
		p.reviewRestoreSourceKey.Set(first.SourceKey)
		if strings.TrimSpace(first.DisplayName) != "" {
			p.reviewDisplayName.Set(first.DisplayName)
		}
	}
}

// SelectReviewRestoreSource selects a specific tombstoned historical source to restore on install.
func (p *pluginsController) SelectReviewRestoreSource(sourceKey string) {
	rs := p.reviewState.Peek()
	if rs == nil {
		return
	}
	if p.reviewRestoreMode.Peek() != "restore" {
		p.reviewNewDisplayName = p.reviewDisplayName.Peek()
	}
	p.reviewRestoreMode.Set("restore")
	p.reviewRestoreSourceKey.Set(sourceKey)
	p.reviewError.Set("")
	for _, src := range rs.TombstonedSources {
		if src.SourceKey == sourceKey && strings.TrimSpace(src.DisplayName) != "" {
			p.reviewDisplayName.Set(src.DisplayName)
			break
		}
	}
}

// recomputeReviewDerivedTargets dynamically resolves concrete derived hosts, loopback targets,
// and 5-tuple auth bindings as the user edits config fields in the initial install modal.
func (p *pluginsController) recomputeReviewDerivedTargets() {
	rs := p.reviewState.Peek()
	if rs == nil || rs.Preview == nil || rs.Mode != reviewModeInstall {
		p.reviewDerivedPreview.Set(reviewDerivedPreviewState{})
		return
	}
	m := &rs.Preview.Manifest
	if len(m.Permissions.Network.DeriveHostsFromConfig) == 0 && len(collectAuthDerivedConfigKeys(m)) == 0 && m.Permissions.IMAP == nil {
		p.reviewDerivedPreview.Set(reviewDerivedPreviewState{})
		return
	}

	strVals := make(map[string]string, len(rs.ConfigSpecs))
	boolVals := make(map[string]bool, len(rs.ConfigSpecs))
	for _, sp := range rs.ConfigSpecs {
		if sp.Type == configFieldBoolean {
			if sig, ok := p.reviewCfgBoolSignals[sp.Key]; ok {
				boolVals[sp.Key] = sig.Peek()
			}
		} else {
			if sig, ok := p.reviewCfgStrSignals[sp.Key]; ok {
				strVals[sp.Key] = sig.Peek()
			}
		}
	}

	draftCfg := buildDraftConfigForDerivedPreview(rs.ConfigSpecs, strVals, boolVals)
	var imapUser string
	if m.Permissions.IMAP != nil {
		imapUser = strings.TrimSpace(strVals[m.Permissions.IMAP.FromConfigUsernameKey])
	}
	preview, err := plugins.PreviewDerivedTargets(m, draftCfg)
	if err != nil {
		errMsg := sanitizeUserVisibleSummary(err.Error())
		p.reviewDerivedPreview.Set(reviewDerivedPreviewState{
			IMAPUsername: imapUser,
			Error:        errMsg,
			Fingerprint:  "err:" + errMsg + "|u:" + imapUser,
		})
		return
	}
	p.reviewDerivedPreview.Set(reviewDerivedPreviewState{
		Hosts:        preview.Hosts,
		Loopbacks:    preview.Loopbacks,
		AuthBindings: preview.AuthBindings,
		IMAPEndpoint: preview.IMAPEndpoint,
		IMAPUsername: imapUser,
		Fingerprint:  preview.Fingerprint + "|u:" + imapUser,
	})
}

// OpenReauthorizePreview re-runs zero-execution static PreviewArtifact for a reapproval_required
// instance (or against an optional newArtifactPath for official catalog upgrades), computes
// permission/hash/limit diffs, and opens the re-authorization modal.
func (p *pluginsController) OpenReauthorizePreview(instanceID string, newArtifactPath ...string) {
	if p.reviewSubmitting.Load() {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")

	inst, err := p.svc.GetPlugin(context.Background(), instanceID)
	if err != nil {
		p.errorMsg.Set("读取插件实例失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	previewPath := inst.ArtifactPath
	isUpgrade := false
	if len(newArtifactPath) > 0 && strings.TrimSpace(newArtifactPath[0]) != "" {
		previewPath = strings.TrimSpace(newArtifactPath[0])
		isUpgrade = true
	}

	preview, err := p.svc.PreviewPlugin(previewPath, "")
	if err != nil {
		p.errorMsg.Set("重新静态预审失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}

	oldManifest := decodePluginManifest(inst.ApprovedManifestJSON)
	oldApproval := decodeApprovalRecord(inst.ApprovalRecordJSON)
	curCfg := decodePluginConfigMap(inst.ConfigJSON)
	oldManifestHash := ""
	if oldApproval != nil {
		oldManifestHash = oldApproval.ManifestHash
	}
	oldVersion := ""
	if oldManifest != nil {
		oldVersion = oldManifest.Version
	}

	resolvedPreview, _ := plugins.PreviewDerivedTargets(&preview.Manifest, curCfg)
	resolvedHosts := resolvedPreview.Hosts
	resolvedLoopbacks := resolvedPreview.Loopbacks
	resolvedDerivedAuth := resolvedPreview.AuthBindings
	resolvedIMAPEndpoint := resolvedPreview.IMAPEndpoint
	resolvedIMAPUsername := ""
	if preview.Manifest.Permissions.IMAP != nil {
		if rawUser, ok := curCfg[preview.Manifest.Permissions.IMAP.FromConfigUsernameKey]; ok {
			if sUser, isStr := rawUser.(string); isStr {
				resolvedIMAPUsername = strings.TrimSpace(sUser)
			}
		}
	}
	diffs := buildManifestPermissionDiffs(
		oldManifest,
		&preview.Manifest,
		oldApproval,
		curCfg,
		inst.ApprovedSHA256,
		preview.ArtifactSHA256,
	)

	newPathForReauth := ""
	if isUpgrade {
		newPathForReauth = preview.ArtifactPath
	}

	p.reviewRestoreMode.Set("new")
	p.reviewRestoreSourceKey.Set("")
	p.reviewDisplayName.Set("")
	p.reviewNewDisplayName = ""
	p.reviewLoopbackConfirmed.Set(false)
	p.reviewError.Set("")
	p.reviewDerivedPreview.Set(reviewDerivedPreviewState{})
	p.reviewGen++
	p.reviewState.Set(&pluginReviewState{
		Mode:                 reviewModeReauthorize,
		TargetInstanceID:     inst.InstanceID,
		NewArtifactPath:      newPathForReauth,
		IsUpgrade:            isUpgrade,
		UpgradeFromVersion:   oldVersion,
		Preview:              preview,
		OldApprovedSHA256:    inst.ApprovedSHA256,
		OldManifestHash:      oldManifestHash,
		OldManifest:          oldManifest,
		PermissionDiffs:      diffs,
		ResolvedDerivedHosts: resolvedHosts,
		ResolvedLoopbacks:    resolvedLoopbacks,
		ResolvedDerivedAuth:  resolvedDerivedAuth,
		ResolvedIMAPEndpoint: resolvedIMAPEndpoint,
		ResolvedIMAPUsername: resolvedIMAPUsername,
		Generation:           p.reviewGen,
	})
	p.reviewOpen.Set(true)
}

func (p *pluginsController) clearReviewTransientState() {
	p.reviewOpen.Set(false)
	p.reviewState.Set(nil)
	p.reviewRestoreMode.Set("new")
	p.reviewRestoreSourceKey.Set("")
	p.reviewDisplayName.Set("")
	p.reviewNewDisplayName = ""
	p.reviewLoopbackConfirmed.Set(false)
	p.reviewError.Set("")
	p.reviewDerivedPreview.Set(reviewDerivedPreviewState{})
	for _, sig := range p.reviewSecretInputs {
		sig.Set("")
	}
}

func (p *pluginsController) CancelReview() {
	if p.reviewSubmitting.Load() {
		return
	}
	p.clearReviewTransientState()
}

func (p *pluginsController) ConfirmReview() {
	if p.closed.Load() || p.parent == nil || p.parent.closed.Load() {
		return
	}
	rs := p.reviewState.Peek()
	if rs == nil || rs.Preview == nil {
		return
	}
	preview := rs.Preview
	if preview.Manifest.Permissions.Network.AllowLoopbackConfig && !p.reviewLoopbackConfirmed.Peek() {
		p.reviewError.Set("请先勾选确认本机回环地址访问风险")
		return
	}
	if !p.reviewSubmitting.CompareAndSwap(false, true) {
		return
	}
	p.reviewError.Set("")

	if rs.Mode == reviewModeReauthorize {
		// Strictly bind re-authorization / upgrade to exact previewed SHA-256 and Manifest Hash (R7).
		reauthIn := scheduler.ReauthorizePluginInput{
			InstanceID:             rs.TargetInstanceID,
			NewArtifactPath:        rs.NewArtifactPath,
			ExpectedArtifactSHA256: preview.ArtifactSHA256,
			ExpectedManifestHash:   preview.ManifestHash,
		}
		isUpgrade := rs.IsUpgrade
		newVersion := preview.Manifest.Version
		p.reviewBusy.Set(true)
		p.parent.asyncInFlight.Add(1)
		p.parent.bgWG.Add(1)
		go func() {
			defer p.parent.bgWG.Done()
			ctx, cancel := context.WithTimeout(p.opCtx, manualSyncTimeout)
			defer cancel()
			updated, err := p.svc.ReauthorizePlugin(ctx, reauthIn)
			if p.closed.Load() || p.parent.closed.Load() {
				p.reviewSubmitting.Store(false)
				p.parent.finishAsyncOp()
				return
			}
			p.parent.uiCtx.Post(func() {
				defer p.parent.finishAsyncOp()
				p.reviewSubmitting.Store(false)
				if p.closed.Load() || p.parent.closed.Load() {
					return
				}
				p.reviewBusy.Set(false)
				if err != nil {
					if p.reviewState.Peek() != nil && !p.reviewOpen.Peek() {
						p.reviewOpen.Set(true)
					}
					if isUpgrade {
						p.reviewError.Set("升级授权失败：" + sanitizeUserVisibleSummary(err.Error()))
					} else {
						p.reviewError.Set("重新授权失败：" + sanitizeUserVisibleSummary(err.Error()))
					}
					return
				}
				p.clearReviewTransientState()
				p.switchSelectedInstance(updated.InstanceID, true)
				if isUpgrade {
					p.feedbackMsg.Set(fmt.Sprintf("已将「%s」原子升级至 v%s 并完成授权，原有配置、凭据与运行状态已保留。", updated.DisplayName, newVersion))
				} else {
					p.feedbackMsg.Set(fmt.Sprintf("已重新授权「%s」，制品校验已恢复正常。", updated.DisplayName))
				}
				p.Refresh(true)
			})
			p.parent.notifyAsyncWake()
		}()
		return
	}

	// Install mode: validate all form inputs synchronously on the UI thread before spawning background I/O.
	strVals := make(map[string]string, len(rs.ConfigSpecs))
	boolVals := make(map[string]bool, len(rs.ConfigSpecs))
	for _, sp := range rs.ConfigSpecs {
		if sp.Type == configFieldBoolean {
			if sig, ok := p.reviewCfgBoolSignals[sp.Key]; ok {
				boolVals[sp.Key] = sig.Peek()
			}
		} else {
			if sig, ok := p.reviewCfgStrSignals[sp.Key]; ok {
				strVals[sp.Key] = sig.Peek()
			}
		}
	}
	cfgMap, err := parseDraftToConfigMap(rs.ConfigSpecs, strVals, boolVals, nil)
	if err != nil {
		p.reviewSubmitting.Store(false)
		p.reviewError.Set(err.Error())
		return
	}

	secretsMap := make(map[string]string)
	for _, ref := range preview.Manifest.Permissions.Secrets {
		if sig, ok := p.reviewSecretInputs[ref]; ok {
			if val := sig.Peek(); val != "" {
				secretsMap[ref] = val
			}
		}
	}

	displayName := strings.TrimSpace(p.reviewDisplayName.Peek())
	if displayName == "" {
		displayName = preview.Manifest.Name
	}

	in := scheduler.InstallPluginInput{
		DisplayName:            displayName,
		ArtifactPath:           preview.ArtifactPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 cfgMap,
		Secrets:                secretsMap,
	}

	if preview.Manifest.Role == plugins.RoleSource && p.reviewRestoreMode.Peek() == "restore" {
		restoreKey := strings.TrimSpace(p.reviewRestoreSourceKey.Peek())
		if restoreKey == "" {
			p.reviewSubmitting.Store(false)
			p.reviewError.Set("请选择要恢复的历史来源")
			return
		}
		in.RestoreSourceKey = restoreKey
	}

	if preview.Manifest.Role == plugins.RoleTarget {
		idem := domain.TargetIdempotency(strings.TrimSpace(p.reviewTargetIdem.Peek()))
		if !idem.IsValid() {
			idem = domain.TargetIdempotencyUnknown
		}
		maxAttempts := 1
		if idem == domain.TargetIdempotencyDeliveryID {
			rawAttempts := strings.TrimSpace(p.reviewTargetMaxAttempts.Peek())
			parsed, convErr := strconv.Atoi(rawAttempts)
			if convErr != nil || parsed < 1 {
				p.reviewSubmitting.Store(false)
				p.reviewError.Set("最大尝试次数必须为大于等于 1 的整数")
				return
			}
			maxAttempts = parsed
		}
		metaBytes, _ := json.Marshal(map[string]string{"display_name": displayName})
		in.TargetID = strings.TrimSpace(p.reviewTargetID.Peek())
		in.TargetIdempotency = idem
		in.TargetMaxAttempts = maxAttempts
		in.DestinationMetaJSON = metaBytes
	}

	p.reviewBusy.Set(true)
	p.parent.asyncInFlight.Add(1)
	p.parent.bgWG.Add(1)
	go func() {
		defer p.parent.bgWG.Done()
		ctx, cancel := context.WithTimeout(p.opCtx, manualSyncTimeout)
		defer cancel()
		inst, installErr := p.svc.InstallPlugin(ctx, in)
		if p.closed.Load() || p.parent.closed.Load() {
			p.reviewSubmitting.Store(false)
			p.parent.finishAsyncOp()
			return
		}
		p.parent.uiCtx.Post(func() {
			defer p.parent.finishAsyncOp()
			p.reviewSubmitting.Store(false)
			if p.closed.Load() || p.parent.closed.Load() {
				return
			}
			p.reviewBusy.Set(false)
			if installErr != nil {
				if p.reviewState.Peek() != nil && !p.reviewOpen.Peek() {
					p.reviewOpen.Set(true)
				}
				p.reviewError.Set("安装插件失败：" + sanitizeUserVisibleSummary(installErr.Error()))
				return
			}

			// Immediately wipe write-only secret inputs and transient restore/review state (R4 / R6).
			p.clearReviewTransientState()
			p.showImportBar.Set(false)
			p.importPathInput.Set("")
			p.switchSelectedInstance(inst.InstanceID, true)
			if in.RestoreSourceKey != "" {
				p.feedbackMsg.Set(fmt.Sprintf("已授权安装插件「%s」并恢复历史来源。", inst.DisplayName))
			} else {
				p.feedbackMsg.Set(fmt.Sprintf("已授权并安装插件「%s」。", inst.DisplayName))
			}
			p.Refresh(true)
		})
		p.parent.notifyAsyncWake()
	}()
}

func (p *pluginsController) SaveSelectedConfig() {
	es := p.editState.Peek()
	if es == nil {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")

	strVals := make(map[string]string, len(es.ConfigSpecs))
	boolVals := make(map[string]bool, len(es.ConfigSpecs))
	for _, sp := range es.ConfigSpecs {
		if sp.Type == configFieldBoolean {
			boolVals[sp.Key] = p.getOrCreateCfgBoolSignal(sp.Key).Peek()
		} else {
			strVals[sp.Key] = p.getOrCreateCfgStrSignal(sp.Key).Peek()
		}
	}
	cfgMap, err := parseDraftToConfigMap(es.ConfigSpecs, strVals, boolVals, es.BaseConfig)
	if err != nil {
		p.errorMsg.Set(err.Error())
		return
	}

	diff, err := computeDerivedTargetsDiff(es.Manifest, es.Approval, cfgMap)
	if err != nil {
		p.resetDerivedApproval()
		p.errorMsg.Set("派生访问地址校验失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	p.derivedDiff.Set(diff)
	if !p.isDerivedApprovalValid(diff) {
		p.resetDerivedApproval()
		p.errorMsg.Set("配置派生出了新的访问地址，请先勾选下方确认框授权当前派生地址后再保存。")
		return
	}

	approveDerived := diff.NeedsApproval && p.isDerivedApprovalValid(diff)
	expectedDerivedFP := ""
	if approveDerived {
		expectedDerivedFP = p.approvedDerivedFingerprint.Peek()
	}
	in := scheduler.UpdatePluginConfigInput{
		InstanceID:                 es.InstanceID,
		Config:                     cfgMap,
		ApproveDerivedHosts:        approveDerived,
		ExpectedDerivedFingerprint: expectedDerivedFP,
	}
	if es.TargetConfig != nil {
		idem := domain.TargetIdempotency(strings.TrimSpace(p.targetIdemSig.Peek()))
		if !idem.IsValid() {
			p.errorMsg.Set("请选择有效的目标幂等策略")
			return
		}
		maxAttempts := 1
		if idem == domain.TargetIdempotencyDeliveryID {
			n, convErr := strconv.Atoi(strings.TrimSpace(p.targetMaxAttemptsSig.Peek()))
			if convErr != nil || n < 1 {
				p.errorMsg.Set("最大尝试次数必须为大于等于 1 的整数")
				return
			}
			maxAttempts = n
		}
		in.TargetIdempotency = &idem
		in.TargetMaxAttempts = &maxAttempts
	}

	updated, err := p.svc.UpdatePluginConfig(context.Background(), in)
	if err != nil {
		p.errorMsg.Set("保存配置失败：" + sanitizeUserVisibleSummary(err.Error()))
		p.Refresh(false)
		return
	}

	p.cfgDirty.Set(false)
	p.resetDerivedApproval()
	p.derivedDiff.Set(derivedTargetsDiff{})
	if es.TargetConfig != nil {
		p.feedbackMsg.Set(fmt.Sprintf("已保存配置并升级目标配置版本（v%d → v%d），既有在途交付保持原版本绑定。", es.TargetConfig.ConfigRevision, es.TargetConfig.ConfigRevision+1))
	} else if diff.NewIMAPEndpoint != "" {
		secretName := diff.IMAPSecretRef
		if secretName == "" {
			secretName = "imap_password"
		}
		p.feedbackMsg.Set(fmt.Sprintf("已保存「%s」新 IMAP 服务器配置（%s）。请在下方「凭据管理」重新输入并保存「%s」以刷新端点绑定后再测试连接或同步。", updated.DisplayName, diff.NewIMAPEndpoint, secretName))
	} else {
		p.feedbackMsg.Set(fmt.Sprintf("已保存「%s」配置。", updated.DisplayName))
	}
	p.Refresh(true)
}

func (p *pluginsController) SaveSelectedSecret(secretRef string) {
	es := p.editState.Peek()
	if es == nil {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	sig := p.getOrCreateSecretInput(es.InstanceID, secretRef)
	val := sig.Peek()
	if val == "" {
		p.errorMsg.Set(fmt.Sprintf("请输入「%s」的新凭据值", secretRef))
		return
	}
	if err := p.svc.SetPluginSecrets(context.Background(), es.InstanceID, map[string]string{secretRef: val}); err != nil {
		p.errorMsg.Set("保存凭据失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	// Write-only invariant: immediately clear plaintext input after persisting.
	sig.Set("")
	p.feedbackMsg.Set(fmt.Sprintf("已安全更新凭据「%s」（只写不回显）。", secretRef))
	p.Refresh(false)
}

func (p *pluginsController) ClearSelectedSecret(secretRef string) {
	es := p.editState.Peek()
	if es == nil {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	if err := p.svc.DeletePluginSecret(context.Background(), es.InstanceID, secretRef); err != nil {
		p.errorMsg.Set("清空凭据失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	p.getOrCreateSecretInput(es.InstanceID, secretRef).Set("")
	p.feedbackMsg.Set(fmt.Sprintf("已清空凭据「%s」。", secretRef))
	p.Refresh(false)
}

func (p *pluginsController) ToggleEnabled(inst domain.PluginInstance) {
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	updated, err := p.svc.SetPluginEnabled(context.Background(), inst.InstanceID, !inst.Enabled)
	if err != nil {
		p.errorMsg.Set("切换启停状态失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	if updated.Enabled {
		p.feedbackMsg.Set(fmt.Sprintf("已启用「%s」。", updated.DisplayName))
	} else {
		p.feedbackMsg.Set(fmt.Sprintf("已禁用「%s」。", updated.DisplayName))
	}
	p.Refresh(false)
}

func (p *pluginsController) TogglePaused(inst domain.PluginInstance) {
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	updated, err := p.svc.SetPluginPaused(context.Background(), inst.InstanceID, !inst.Paused)
	if err != nil {
		p.errorMsg.Set("切换暂停状态失败：" + sanitizeUserVisibleSummary(err.Error()))
		return
	}
	if updated.Paused {
		p.feedbackMsg.Set(fmt.Sprintf("已暂停「%s」。", updated.DisplayName))
	} else {
		p.feedbackMsg.Set(fmt.Sprintf("已恢复「%s」。", updated.DisplayName))
	}
	p.Refresh(false)
}

func (p *pluginsController) isSyncing(instanceID string) bool {
	return p.syncingInstances.Get()[instanceID]
}

func (p *pluginsController) isTesting(instanceID string) bool {
	return p.testingInstances.Get()[instanceID]
}

func setFlagInMapSignal(sig *mygoui.Signal[map[string]bool], key string, val bool) {
	cur := sig.Peek()
	next := make(map[string]bool, len(cur)+1)
	for k, v := range cur {
		next[k] = v
	}
	if val {
		next[key] = true
	} else {
		delete(next, key)
	}
	sig.Set(next)
}

// SyncNow triggers Source sync asynchronously off the UI thread with view-lifecycle cancellation
// and per-instance duplicate-click protection (R6).
func (p *pluginsController) SyncNow(inst domain.PluginInstance) {
	if p.closed.Load() || (p.parent != nil && p.parent.closed.Load()) {
		return
	}
	instID := inst.InstanceID
	if p.syncingInstances.Peek()[instID] {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	setFlagInMapSignal(p.syncingInstances, instID, true)

	p.parent.asyncInFlight.Add(1)
	p.parent.bgWG.Add(1)
	go func() {
		defer p.parent.bgWG.Done()
		ctx, cancel := context.WithTimeout(p.opCtx, manualSyncTimeout)
		defer cancel()
		summary, err := p.svc.SyncPluginNow(ctx, instID)
		if p.closed.Load() || p.parent.closed.Load() {
			p.parent.finishAsyncOp()
			return
		}
		p.parent.uiCtx.Post(func() {
			defer p.parent.finishAsyncOp()
			if p.closed.Load() || p.parent.closed.Load() {
				return
			}
			setFlagInMapSignal(p.syncingInstances, instID, false)
			if p.selectedID.Peek() == instID {
				if err != nil {
					p.errorMsg.Set("立即同步失败：" + sanitizeUserVisibleSummary(err.Error()))
				} else {
					p.feedbackMsg.Set(fmt.Sprintf("同步完成：新增 %d 条，去重 %d 条。", summary.Committed, summary.Deduplicated))
				}
			}
			p.Refresh(false)
		})
		p.parent.notifyAsyncWake()
	}()
}

// TestConnection triggers TestPluginConnection asynchronously off the UI thread with view-lifecycle
// cancellation and per-instance duplicate-click protection (R6).
func (p *pluginsController) TestConnection(inst domain.PluginInstance) {
	if p.closed.Load() || (p.parent != nil && p.parent.closed.Load()) {
		return
	}
	instID := inst.InstanceID
	if p.testingInstances.Peek()[instID] {
		return
	}
	p.errorMsg.Set("")
	p.feedbackMsg.Set("")
	setFlagInMapSignal(p.testingInstances, instID, true)

	p.parent.asyncInFlight.Add(1)
	p.parent.bgWG.Add(1)
	go func() {
		defer p.parent.bgWG.Done()
		ctx, cancel := context.WithTimeout(p.opCtx, manualSyncTimeout)
		defer cancel()
		res, err := p.svc.TestPluginConnection(ctx, instID)
		if p.closed.Load() || p.parent.closed.Load() {
			p.parent.finishAsyncOp()
			return
		}
		p.parent.uiCtx.Post(func() {
			defer p.parent.finishAsyncOp()
			if p.closed.Load() || p.parent.closed.Load() {
				return
			}
			setFlagInMapSignal(p.testingInstances, instID, false)
			if p.selectedID.Peek() == instID {
				if err != nil {
					p.testConnResultOK.Set(false)
					p.testConnResultMsg.Set("连接测试失败：" + sanitizeUserVisibleSummary(err.Error()))
				} else if !testConnectionResultOK(res) {
					p.testConnResultOK.Set(false)
					p.testConnResultMsg.Set("连接测试失败：" + formatRedactedTestResult(res))
				} else {
					p.testConnResultOK.Set(true)
					p.testConnResultMsg.Set("连接测试成功：" + formatRedactedTestResult(res))
				}
			}
			p.Refresh(false)
		})
		p.parent.notifyAsyncWake()
	}()
}

func (p *pluginsController) RequestUninstall(inst domain.PluginInstance) {
	cp := inst.Clone()
	p.uninstallTarget.Set(&cp)
	p.uninstallOpen.Set(true)
}

func (p *pluginsController) CancelUninstall() {
	p.uninstallOpen.Set(false)
	p.uninstallTarget.Set(nil)
}

func (p *pluginsController) ConfirmUninstall() {
	target := p.uninstallTarget.Peek()
	if target == nil {
		return
	}
	name := target.DisplayName
	if err := p.svc.UninstallPlugin(context.Background(), target.InstanceID); err != nil {
		p.errorMsg.Set("卸载插件失败：" + sanitizeUserVisibleSummary(err.Error()))
		p.uninstallOpen.Set(false)
		return
	}
	p.uninstallOpen.Set(false)
	p.uninstallTarget.Set(nil)
	delete(p.secretInputs, target.InstanceID)
	p.clearAllSecretInputs()
	p.resetDerivedApproval()
	p.testConnResultMsg.Set("")
	p.feedbackMsg.Set(fmt.Sprintf("已卸载插件「%s」并清理相关凭据与调度任务。", name))
	p.Refresh(true)
}

func testConnectionResultOK(res any) bool {
	if m, ok := res.(map[string]any); ok {
		if okVal, exists := m["ok"]; exists {
			if b, isBool := okVal.(bool); isBool {
				return b
			}
		}
	}
	return true
}

func formatRedactedTestResult(res any) string {
	if res == nil {
		return "目标可达"
	}
	if m, ok := res.(map[string]any); ok {
		parts := make([]string, 0, len(m))
		if okVal, exists := m["ok"]; exists {
			parts = append(parts, fmt.Sprintf("状态=%v", okVal))
		}
		if st, exists := m["status"]; exists {
			parts = append(parts, fmt.Sprintf("HTTP %v", st))
		}
		if msg, exists := m["message"]; exists && fmt.Sprint(msg) != "" {
			parts = append(parts, sanitizeUserVisibleSummary(fmt.Sprint(msg)))
		}
		if note, exists := m["note"]; exists && fmt.Sprint(note) != "" {
			parts = append(parts, sanitizeUserVisibleSummary(fmt.Sprint(note)))
		}
		if len(parts) > 0 {
			return strings.Join(parts, " · ")
		}
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return sanitizeUserVisibleSummary(fmt.Sprint(res))
	}
	return sanitizeUserVisibleSummary(string(raw))
}

func defaultTargetIDFromManifest(m plugins.Manifest) string {
	base := strings.TrimSpace(m.ID)
	if idx := strings.LastIndex(base, "."); idx >= 0 && idx+1 < len(base) {
		base = base[idx+1:]
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return "target-default"
	}
	return base
}

func buildManifestPermissionDiffs(
	oldM, newM *plugins.Manifest,
	oldApproval *plugins.ApprovalRecord,
	curCfg map[string]any,
	oldSHA, newSHA string,
) []string {
	var diffs []string
	if !strings.EqualFold(oldSHA, newSHA) {
		diffs = append(diffs, fmt.Sprintf("代码制品内容已变化（SHA-256：%s → %s）", shortDigest(oldSHA), shortDigest(newSHA)))
	}
	if oldM == nil || newM == nil {
		return diffs
	}
	if oldM.Version != newM.Version {
		diffs = append(diffs, fmt.Sprintf("插件版本变更：%s → %s", oldM.Version, newM.Version))
	}
	for _, h := range newM.Permissions.Network.Hosts {
		if !slices.Contains(oldM.Permissions.Network.Hosts, h) {
			diffs = append(diffs, "新增静态访问域名："+h)
		}
	}
	for _, h := range oldM.Permissions.Network.Hosts {
		if !slices.Contains(newM.Permissions.Network.Hosts, h) {
			diffs = append(diffs, "移除静态访问域名："+h)
		}
	}
	for _, k := range newM.Permissions.Network.DeriveHostsFromConfig {
		if !slices.Contains(oldM.Permissions.Network.DeriveHostsFromConfig, k) {
			diffs = append(diffs, "新增配置派生域名字段："+k)
		}
	}
	for _, k := range oldM.Permissions.Network.DeriveHostsFromConfig {
		if !slices.Contains(newM.Permissions.Network.DeriveHostsFromConfig, k) {
			diffs = append(diffs, "移除配置派生域名字段："+k)
		}
	}
	if !oldM.Permissions.Network.AllowPublicRedirects && newM.Permissions.Network.AllowPublicRedirects {
		diffs = append(diffs, "新增公开重定向权限（允许跟随有限跳数重定向）")
	} else if oldM.Permissions.Network.AllowPublicRedirects && !newM.Permissions.Network.AllowPublicRedirects {
		diffs = append(diffs, "关闭公开重定向权限")
	} else if oldM.Permissions.Network.MaxRedirects != newM.Permissions.Network.MaxRedirects {
		diffs = append(diffs, fmt.Sprintf("重定向跳数上限变更：%d → %d", oldM.Permissions.Network.MaxRedirects, newM.Permissions.Network.MaxRedirects))
	}
	if !oldM.Permissions.Network.AllowLoopbackConfig && newM.Permissions.Network.AllowLoopbackConfig {
		diffs = append(diffs, "新增本机回环地址访问权限声明")
	} else if oldM.Permissions.Network.AllowLoopbackConfig && !newM.Permissions.Network.AllowLoopbackConfig {
		diffs = append(diffs, "移除本机回环地址访问权限声明")
	}
	for _, sec := range newM.Permissions.Secrets {
		if !slices.Contains(oldM.Permissions.Secrets, sec) {
			diffs = append(diffs, "新增声明凭据项："+sec)
		}
	}
	for _, sec := range oldM.Permissions.Secrets {
		if !slices.Contains(newM.Permissions.Secrets, sec) {
			diffs = append(diffs, "移除声明凭据项："+sec)
		}
	}
	for _, hmacSec := range newM.Permissions.CryptoHMACSecrets {
		if !slices.Contains(oldM.Permissions.CryptoHMACSecrets, hmacSec) {
			diffs = append(diffs, "新增 HMAC 签名凭据引用："+hmacSec)
		}
	}
	for _, hmacSec := range oldM.Permissions.CryptoHMACSecrets {
		if !slices.Contains(newM.Permissions.CryptoHMACSecrets, hmacSec) {
			diffs = append(diffs, "移除 HMAC 签名凭据引用："+hmacSec)
		}
	}

	// Compare effective runtime budget limits (PR-M6-1a F2).
	oldTimeout, oldResp, oldMem, oldRet := effectiveManifestLimits(oldM.Limits)
	newTimeout, newResp, newMem, newRet := effectiveManifestLimits(newM.Limits)
	if oldTimeout != newTimeout {
		diffs = append(diffs, fmt.Sprintf("单次运行超时预算变更：%s → %s", formatLimitDuration(oldTimeout), formatLimitDuration(newTimeout)))
	}
	if oldResp != newResp {
		diffs = append(diffs, fmt.Sprintf("单次响应体上限变更：%s → %s", formatLimitBytes(oldResp), formatLimitBytes(newResp)))
	}
	if oldMem != newMem {
		diffs = append(diffs, fmt.Sprintf("沙箱内存上限变更：%s → %s", formatLimitBytes(oldMem), formatLimitBytes(newMem)))
	}
	if oldRet != newRet {
		diffs = append(diffs, fmt.Sprintf("单次返回值上限变更：%s → %s", formatLimitBytes(int64(oldRet)), formatLimitBytes(int64(newRet))))
	}

	// R2: Strictly compare every normalized 5-tuple AuthBinding (paths, methods, query rules, scheme/host/port, header).
	oldBindings := make(map[string]plugins.AuthBinding, len(oldM.Permissions.AuthBindings))
	for _, b := range oldM.Permissions.AuthBindings {
		oldBindings[canonicalAuthBindingKey(b)] = b
	}
	newBindings := make(map[string]plugins.AuthBinding, len(newM.Permissions.AuthBindings))
	for _, b := range newM.Permissions.AuthBindings {
		newBindings[canonicalAuthBindingKey(b)] = b
	}
	for _, b := range newM.Permissions.AuthBindings {
		if _, ok := oldBindings[canonicalAuthBindingKey(b)]; !ok {
			diffs = append(diffs, "新增凭据注入规则："+formatAuthBindingDetail(b))
		}
	}
	for _, b := range oldM.Permissions.AuthBindings {
		if _, ok := newBindings[canonicalAuthBindingKey(b)]; !ok {
			diffs = append(diffs, "移除凭据注入规则："+formatAuthBindingDetail(b))
		}
	}

	// Compare IMAP permission declarations.
	switch {
	case oldM.Permissions.IMAP == nil && newM.Permissions.IMAP != nil:
		diffs = append(diffs, fmt.Sprintf("新增只读 IMAP 邮箱接入权限（凭据槽位=%s，强制 Implicit TLS）", newM.Permissions.IMAP.SecretRef))
	case oldM.Permissions.IMAP != nil && newM.Permissions.IMAP == nil:
		diffs = append(diffs, "移除只读 IMAP 邮箱接入权限")
	case oldM.Permissions.IMAP != nil && newM.Permissions.IMAP != nil:
		if *oldM.Permissions.IMAP != *newM.Permissions.IMAP {
			diffs = append(diffs, fmt.Sprintf("只读 IMAP 邮箱接入声明变更（主机键=%s、端口键=%s、账号键=%s、凭据槽位=%s）",
				newM.Permissions.IMAP.FromConfigHostKey,
				newM.Permissions.IMAP.FromConfigPortKey,
				newM.Permissions.IMAP.FromConfigUsernameKey,
				newM.Permissions.IMAP.SecretRef,
			))
		}
	}

	// R2: Compare concrete config-derived targets resolved from current configuration against oldApproval.
	if oldApproval != nil && len(curCfg) > 0 {
		if derivedDiff, err := computeDerivedTargetsDiff(newM, oldApproval, curCfg); err == nil && derivedDiff.NeedsApproval {
			if len(derivedDiff.NewHosts) > 0 {
				diffs = append(diffs, "当前配置新派生域名："+strings.Join(derivedDiff.NewHosts, "、"))
			}
			if len(derivedDiff.NewLoopbackAddrs) > 0 {
				diffs = append(diffs, "当前配置新派生回环地址："+strings.Join(derivedDiff.NewLoopbackAddrs, "、"))
			}
			if len(derivedDiff.NewAuthEndpoints) > 0 {
				diffs = append(diffs, "当前配置新派生凭据端点："+strings.Join(derivedDiff.NewAuthEndpoints, "、"))
			}
			if derivedDiff.NewIMAPEndpoint != "" {
				diffs = append(diffs, "当前配置新派生只读 IMAP 端点："+derivedDiff.NewIMAPEndpoint)
			}
		}
	}

	if len(diffs) == 0 {
		diffs = append(diffs, "静态权限范围未扩大，需人工显式确认后解除待重授状态。")
	}
	return diffs
}

func formatPluginRoleLabel(kind domain.PluginKind) string {
	switch kind {
	case domain.PluginKindSource:
		return "来源"
	case domain.PluginKindTarget:
		return "目标"
	default:
		return string(kind)
	}
}

func formatPluginStatusLabel(inst domain.PluginInstance) string {
	switch inst.Status {
	case domain.PluginStatusReapprovalRequired:
		return "待重新授权"
	case domain.PluginStatusError:
		return "存在异常"
	case domain.PluginStatusRunning:
		if inst.Kind == domain.PluginKindSource {
			return "同步中"
		}
		return "运行中"
	case domain.PluginStatusPaused:
		return "已暂停"
	case domain.PluginStatusDisabled:
		return "已禁用"
	case domain.PluginStatusIdle:
		if !inst.Enabled {
			return "已禁用"
		}
		if inst.Paused {
			return "已暂停"
		}
		return "正常"
	default:
		return "正常"
	}
}

func pluginInstancesEqual(a, b []domain.PluginInstance) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].InstanceID != b[i].InstanceID ||
			a[i].DisplayName != b[i].DisplayName ||
			a[i].Enabled != b[i].Enabled ||
			a[i].Paused != b[i].Paused ||
			a[i].Status != b[i].Status ||
			a[i].ApprovedSHA256 != b[i].ApprovedSHA256 ||
			a[i].UpdatedAt != b[i].UpdatedAt ||
			!equalPtr(a[i].LastRunAt, b[i].LastRunAt) ||
			!equalPtr(a[i].LastErrorSummary, b[i].LastErrorSummary) ||
			!equalPtr(a[i].NextRunAt, b[i].NextRunAt) ||
			string(a[i].ConfigJSON) != string(b[i].ConfigJSON) ||
			string(a[i].ApprovalRecordJSON) != string(b[i].ApprovalRecordJSON) {
			return false
		}
	}
	return true
}

func derivedTargetsDiffEqual(a, b derivedTargetsDiff) bool {
	return a.NeedsApproval == b.NeedsApproval &&
		a.DerivedFingerprint == b.DerivedFingerprint &&
		a.NewIMAPEndpoint == b.NewIMAPEndpoint &&
		a.IMAPSecretRef == b.IMAPSecretRef &&
		slices.Equal(a.NewHosts, b.NewHosts) &&
		slices.Equal(a.NewLoopbackAddrs, b.NewLoopbackAddrs) &&
		slices.Equal(a.NewAuthEndpoints, b.NewAuthEndpoints) &&
		slices.Equal(a.NewAuthBindingKeys, b.NewAuthBindingKeys)
}

func catalogItemsEqual(a, b []official.CatalogItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].Name != b[i].Name ||
			a[i].Version != b[i].Version ||
			a[i].Role != b[i].Role ||
			a[i].Summary != b[i].Summary ||
			a[i].ArtifactSHA256 != b[i].ArtifactSHA256 ||
			a[i].ManifestHash != b[i].ManifestHash {
			return false
		}
	}
	return true
}

func reviewDerivedPreviewEqual(a, b reviewDerivedPreviewState) bool {
	return a.Fingerprint == b.Fingerprint && a.Error == b.Error
}

func formatArtifactBasename(p string) string {
	if strings.TrimSpace(p) == "" {
		return "未知文件"
	}
	return filepath.Base(p)
}
