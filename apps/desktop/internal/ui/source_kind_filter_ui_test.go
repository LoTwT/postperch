package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	mygoui "github.com/egoist/mygo/ui"
)

func installOfficialTestSourcePlugin(
	t *testing.T,
	svc *application.AppService,
	pluginID string,
	instanceID string,
	displayName string,
	cfg map[string]any,
) {
	t.Helper()
	ctx := context.Background()
	artifactPath, err := svc.MaterializeOfficialPlugin(pluginID)
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin(%s): %v", pluginID, err)
	}
	prev, err := svc.PreviewPlugin(artifactPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(%s): %v", pluginID, err)
	}
	if _, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             instanceID,
		DisplayName:            displayName,
		ArtifactPath:           prev.ArtifactPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 cfg,
		Enabled:                domain.Ptr(true),
	}); err != nil {
		t.Fatalf("InstallPlugin(%s/%s): %v", pluginID, instanceID, err)
	}
}

func observeKindTestEntity(
	t *testing.T,
	svc *application.AppService,
	sourceKey, entityKey, kind, state, title, content string,
) domain.EntityObserveOutput {
	t.Helper()
	out, err := svc.ObserveEntity(context.Background(), domain.EntityObserveInput{
		SourceKey:     sourceKey,
		EntityKey:     entityKey,
		ObservedState: state,
		ObservedHash:  "hash:" + entityKey + ":" + kind,
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "ext:" + entityKey + ":" + kind,
			Change:      domain.ObservationChangeCreated,
			Kind:        kind,
			Title:       title,
			Content:     content,
			ContentType: domain.ContentTypePlain,
		},
	})
	if err != nil {
		t.Fatalf("ObserveEntity(%s/%s/%s): %v", sourceKey, entityKey, kind, err)
	}
	return out
}

func TestSourceKindFilterVisibilityClickSwitchAndNavigateToMessage(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	// Install real official GitHub and RSS sources from OfficialCatalog().
	installOfficialTestSourcePlugin(t, svc, "postperch.github-source", "src-gh", "GitHub 核心仓", map[string]any{
		"repos": []string{"LoTwT/postperch"},
	})
	installOfficialTestSourcePlugin(t, svc, "postperch.rss-source", "src-rss", "Go 官方博客", map[string]any{
		"feed_url": "https://go.dev/blog/feed.atom",
	})

	// Seed GitHub entities across 3 distinct kinds and RSS across 1 kind.
	issueEnt := observeKindTestEntity(t, svc, "src-gh", "github:1:issue:101", "github.issue", "open", "Issue #101: 改进筛选栏", "issue body")
	prEnt := observeKindTestEntity(t, svc, "src-gh", "github:1:pr:202", "github.pull_request", "open", "PR #202: 新增来源子类型筛选", "pr body")
	relEnt := observeKindTestEntity(t, svc, "src-gh", "github:1:release:303", "github.release", "published", "Release v1.2.0", "release body")
	rssEnt := observeKindTestEntity(t, svc, "src-rss", "rss:post:1", "rss.item", "published", "RSS 文章 1", "rss body")

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 900, 600)
	ctrl := view.controller()

	// 1. All sources (sourceFilter == ""): kind filter bar must be hidden.
	if _, ok := tt.Find("kind-filter-bar"); ok {
		t.Fatalf("kind-filter-bar must be hidden when sourceFilter is empty")
	}

	// 2. Single-kind source (RSS with only rss.item): kind filter bar must stay hidden.
	ctrl.SetSourceFilter("src-rss")
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if _, ok := tt.Find("kind-filter-bar"); ok {
		t.Fatalf("kind-filter-bar must be hidden for single-kind source (rss.item)")
	}
	if ents := ctrl.listState.Peek().entities; len(ents) != 1 || ents[0].ID != rssEnt.Entity.ID {
		t.Fatalf("expected only RSS entity under src-rss, got %+v", ents)
	}

	// 3. Multi-kind GitHub source: kind filter bar appears with deterministic labels 全部 / Issue / PR / Release.
	ctrl.SetSourceFilter("src-gh")
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	if _, ok := tt.Find("kind-filter-bar"); !ok {
		t.Fatalf("expected kind-filter-bar visible for multi-kind GitHub source")
	}
	wantOpts := []kindFilterOption{
		{Kind: "github.issue", Label: "Issue"},
		{Kind: "github.pull_request", Label: "PR"},
		{Kind: "github.release", Label: "Release"},
	}
	if got := ctrl.availableKinds.Peek(); !slices.Equal(got, wantOpts) {
		t.Fatalf("availableKinds = %#v, want %#v", got, wantOpts)
	}

	// Verify 900x600 single-row layout without clipping or horizontal overlap inside list-pane.
	listPaneRect, ok := tt.Find("list-pane")
	if !ok {
		t.Fatalf("list-pane not found")
	}
	pillLabels := []string{
		"kind-filter-all",
		"kind-filter-github.issue",
		"kind-filter-github.pull_request",
		"kind-filter-github.release",
	}
	var prevRight float32
	var baseY float32
	for i, lbl := range pillLabels {
		r, found := tt.Find(lbl)
		if !found {
			t.Fatalf("expected pill %q rendered", lbl)
		}
		if r.W <= 0 || r.H <= 0 {
			t.Fatalf("pill %q has invalid rect %+v", lbl, r)
		}
		if r.X < listPaneRect.X || r.X+r.W > listPaneRect.X+listPaneRect.W+0.5 {
			t.Fatalf("pill %q rect %+v overflows list-pane %+v at 900x600", lbl, r, listPaneRect)
		}
		if i == 0 {
			baseY = r.Y
		} else {
			if r.Y < baseY-2 || r.Y > baseY+2 {
				t.Fatalf("pill %q wrapped onto another line (y=%v vs baseY=%v)", lbl, r.Y, baseY)
			}
			if r.X < prevRight-0.5 {
				t.Fatalf("pill %q overlaps previous pill (x=%v < prevRight=%v)", lbl, r.X, prevRight)
			}
		}
		prevRight = r.X + r.W
	}

	// 4. Click "PR" pill -> filters to PR only; click "全部" -> restores all 3 GitHub entities.
	if err := tt.Click("kind-filter-github.pull_request"); err != nil {
		t.Fatalf("click PR pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if ctrl.kindFilter.Peek() != "github.pull_request" {
		t.Fatalf("kindFilter = %q, want github.pull_request", ctrl.kindFilter.Peek())
	}
	if ents := ctrl.listState.Peek().entities; len(ents) != 1 || ents[0].ID != prEnt.Entity.ID {
		t.Fatalf("PR filter entities = %+v, want [%s]", ents, prEnt.Entity.ID)
	}

	if err := tt.Click("kind-filter-all"); err != nil {
		t.Fatalf("click 全部 pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if ctrl.kindFilter.Peek() != "" || len(ctrl.listState.Peek().entities) != 3 {
		t.Fatalf("after 全部 click: kindFilter=%q len=%d, want \"\" and 3", ctrl.kindFilter.Peek(), len(ctrl.listState.Peek().entities))
	}

	// 5. Switching to another source or "" immediately clears kindFilter & availableKinds.
	if err := tt.Click("kind-filter-github.release"); err != nil {
		t.Fatalf("click Release pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if ctrl.kindFilter.Peek() != "github.release" {
		t.Fatalf("kindFilter = %q, want github.release", ctrl.kindFilter.Peek())
	}

	ctrl.SetSourceFilter("src-rss")
	if ctrl.kindFilter.Peek() != "" {
		t.Fatalf("SetSourceFilter must synchronously clear kindFilter, got %q", ctrl.kindFilter.Peek())
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if ents := ctrl.listState.Peek().entities; len(ents) != 1 || ents[0].ID != rssEnt.Entity.ID {
		t.Fatalf("after switching to src-rss, expected RSS entity, got %+v", ents)
	}

	// 6. NavigateToMessage clears kindFilter so target entity is never hidden by stale kind filter.
	ctrl.SetSourceFilter("src-gh")
	waitForInboxIdle(t, tt, view)
	if err := tt.Click("kind-filter-github.issue"); err != nil {
		t.Fatalf("click Issue pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if ents := ctrl.listState.Peek().entities; len(ents) != 1 || ents[0].ID != issueEnt.Entity.ID {
		t.Fatalf("Issue filter entities = %+v, want [%s]", ents, issueEnt.Entity.ID)
	}

	ctrl.NavigateToMessage(relEnt.Message.ID)
	if ctrl.kindFilter.Peek() != "" || ctrl.sourceFilter.Peek() != "" {
		t.Fatalf("NavigateToMessage must clear kindFilter & sourceFilter immediately, got kind=%q source=%q",
			ctrl.kindFilter.Peek(), ctrl.sourceFilter.Peek())
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if ctrl.selectedEntityID.Peek() != relEnt.Entity.ID {
		t.Fatalf("selectedEntityID = %q, want %q", ctrl.selectedEntityID.Peek(), relEnt.Entity.ID)
	}
	foundRel := false
	for _, ent := range ctrl.listState.Peek().entities {
		if ent.ID == relEnt.Entity.ID {
			foundRel = true
			break
		}
	}
	if !foundRel {
		t.Fatalf("target entity %q must be visible in list after NavigateToMessage", relEnt.Entity.ID)
	}
	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)
}

func TestSourceKindFilterTombstonedLegacyAndThirdPartyFallback(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	ctx := context.Background()

	// 1. Tombstoned GitHub source (uninstalled plugin: BoundInstanceID == nil, PluginID == postperch.github-source).
	installOfficialTestSourcePlugin(t, svc, "postperch.github-source", "src-gh-tomb", "已卸载 GitHub 源", map[string]any{
		"repos": []string{"LoTwT/postperch"},
	})
	observeKindTestEntity(t, svc, "src-gh-tomb", "gh:tomb:issue:1", "github.issue", "open", "Tomb Issue", "body")
	tombPR := observeKindTestEntity(t, svc, "src-gh-tomb", "gh:tomb:pr:2", "github.pull_request", "open", "Tomb PR", "body")
	if err := svc.UninstallPlugin(ctx, "src-gh-tomb"); err != nil {
		t.Fatalf("UninstallPlugin(src-gh-tomb): %v", err)
	}

	// 2. Legacy installed GitHub v1.2.0 instance whose approved_manifest_json lacks kind_labels.
	if _, err := svc.Store().PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-gh-legacy",
		PluginID:             "postperch.github-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "旧版 GitHub v1.2.0",
		ArtifactPath:         "/legacy/github-source.ts",
		ApprovedSHA256:       strings.Repeat("a", 64),
		ApprovedManifestJSON: json.RawMessage(`{"schema_version":1,"id":"postperch.github-source","name":"GitHub 公开仓库来源","version":"1.2.0","role":"source","permissions":{"network":{"hosts":["api.github.com"]}}}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		ConfigJSON:           json.RawMessage(`{"repos":["LoTwT/postperch"]}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate(src-gh-legacy): %v", err)
	}
	observeKindTestEntity(t, svc, "src-gh-legacy", "gh:legacy:issue:1", "github.issue", "open", "Legacy Issue", "body")
	legacyPR := observeKindTestEntity(t, svc, "src-gh-legacy", "gh:legacy:pr:2", "github.pull_request", "open", "Legacy PR", "body")

	// 3. Third-party plugin with custom kind_labels + undeclared sensitive/long kind + 8 total kinds for 900x600 overflow safety.
	if _, err := svc.Store().PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-thirdparty",
		PluginID:             "vendor.custom-monitor",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "第三方监控源",
		ArtifactPath:         "/thirdparty/monitor.ts",
		ApprovedSHA256:       strings.Repeat("b", 64),
		ApprovedManifestJSON: json.RawMessage(`{"schema_version":1,"id":"vendor.custom-monitor","name":"Monitor","version":"1.0.0","role":"source","kind_labels":{"custom.alert":"告警"},"permissions":{"network":{"hosts":["monitor.example.com"]}}}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		ConfigJSON:           json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate(src-thirdparty): %v", err)
	}
	observeKindTestEntity(t, svc, "src-thirdparty", "tp:1", "custom.alert", "open", "Alert 1", "body")
	rawLongKind := "custom.Bearer secret-value-999-" + strings.Repeat("z", 60)
	observeKindTestEntity(t, svc, "src-thirdparty", "tp:2", rawLongKind, "open", "Long Kind", "body")
	for i := 3; i <= 8; i++ {
		observeKindTestEntity(t, svc, "src-thirdparty", fmt.Sprintf("tp:%d", i), fmt.Sprintf("custom.type_%02d", i), "open", fmt.Sprintf("Item %d", i), "body")
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 900, 600)
	ctrl := view.controller()

	// Verify tombstoned GitHub source resolves Issue / PR via OfficialCatalog fallback and filters cleanly.
	ctrl.SetSourceFilter("src-gh-tomb")
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	wantPair := []kindFilterOption{
		{Kind: "github.issue", Label: "Issue"},
		{Kind: "github.pull_request", Label: "PR"},
	}
	if got := ctrl.availableKinds.Peek(); !slices.Equal(got, wantPair) {
		t.Fatalf("tombstoned GitHub availableKinds = %#v, want %#v", got, wantPair)
	}
	if err := tt.Click("kind-filter-github.pull_request"); err != nil {
		t.Fatalf("click tombstoned PR pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if ents := ctrl.listState.Peek().entities; len(ents) != 1 || ents[0].ID != tombPR.Entity.ID {
		t.Fatalf("tombstoned PR filter entities = %+v, want [%s]", ents, tombPR.Entity.ID)
	}

	// Verify legacy GitHub instance without manifest kind_labels resolves Issue / PR via OfficialCatalog fallback.
	ctrl.SetSourceFilter("src-gh-legacy")
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if got := ctrl.availableKinds.Peek(); !slices.Equal(got, wantPair) {
		t.Fatalf("legacy GitHub availableKinds = %#v, want %#v", got, wantPair)
	}
	if err := tt.Click("kind-filter-github.pull_request"); err != nil {
		t.Fatalf("click legacy PR pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if ents := ctrl.listState.Peek().entities; len(ents) != 1 || ents[0].ID != legacyPR.Entity.ID {
		t.Fatalf("legacy PR filter entities = %+v, want [%s]", ents, legacyPR.Entity.ID)
	}

	// Verify third-party custom label, sanitized/truncated fallback, and bounded width at 900x600.
	ctrl.SetSourceFilter("src-thirdparty")
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	tpOpts := ctrl.availableKinds.Peek()
	var alertLabel, longLabel string
	for _, opt := range tpOpts {
		if opt.Kind == "custom.alert" {
			alertLabel = opt.Label
		}
		if opt.Kind == rawLongKind {
			longLabel = opt.Label
		}
	}
	if alertLabel != "告警" {
		t.Fatalf("third-party declared kind label = %q, want 告警", alertLabel)
	}
	if strings.Contains(longLabel, "secret-value-999") {
		t.Fatalf("undeclared fallback label leaked secret text: %q", longLabel)
	}
	if len([]rune(longLabel)) > maxKindFilterLabelRunes+1 {
		t.Fatalf("undeclared fallback label exceeded 48-rune cap: len=%d (%q)", len([]rune(longLabel)), longLabel)
	}
	listPaneRect, okPane := tt.Find("list-pane")
	barRect, okBar := tt.Find("kind-filter-bar")
	if !okPane || !okBar {
		t.Fatalf("expected list-pane and kind-filter-bar present for third-party multi-kind source")
	}
	if barRect.W > listPaneRect.W+0.5 {
		t.Fatalf("kind-filter-bar width %v exceeded list-pane width %v at 900x600", barRect.W, listPaneRect.W)
	}
}

func TestSourceKindFilterAsyncStaleResponseDropAndRefreshRestraint(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	installOfficialTestSourcePlugin(t, svc, "postperch.github-source", "src-a", "GitHub A", map[string]any{
		"repos": []string{"LoTwT/postperch"},
	})
	installOfficialTestSourcePlugin(t, svc, "postperch.github-source", "src-b", "GitHub B", map[string]any{
		"repos": []string{"LoTwT/postperch"},
	})

	// Seed 4 items in src-a so PageLimit=2 triggers LoadMore pagination.
	observeKindTestEntity(t, svc, "src-a", "a:1", "github.issue", "open", "A Issue 1", "body")
	entA2 := observeKindTestEntity(t, svc, "src-a", "a:2", "github.pull_request", "open", "A PR 2", "body")
	observeKindTestEntity(t, svc, "src-a", "a:3", "github.issue", "open", "A Issue 3", "body")
	observeKindTestEntity(t, svc, "src-a", "a:4", "github.pull_request", "open", "A PR 4", "body")
	observeKindTestEntity(t, svc, "src-b", "b:1", "github.release", "published", "B Rel 1", "body")
	observeKindTestEntity(t, svc, "src-b", "b:2", "github.issue", "open", "B Issue 2", "body")

	// Part A: Out-of-order stale response must be dropped by kindsReqGen.
	t.Run("stale_async_response_dropped", func(t *testing.T) {
		blockA := make(chan struct{})
		startedA := make(chan struct{})
		var onceStartA sync.Once

		tt, view := mountObservableMainView(t, svc, MainViewOptions{
			listKindsBySource: func(ctx context.Context, sourceKey string) ([]string, error) {
				if sourceKey == "src-a" {
					onceStartA.Do(func() { close(startedA) })
					<-blockA
					// Return intentionally late response ignoring ctx cancellation to verify kindsReqGen drop.
					return []string{"github.issue", "github.pull_request"}, nil
				}
				return svc.EntityListKindsBySource(ctx, sourceKey)
			},
		}, 900, 600)
		ctrl := view.controller()

		ctrl.SetSourceFilter("src-a")
		select {
		case <-startedA:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for src-a listKindsBySource start")
		}

		// Rapidly switch to src-b before src-a finishes.
		ctrl.SetSourceFilter("src-b")
		// Now release stale src-a response and wait for everything to settle.
		close(blockA)
		waitForInboxIdle(t, tt, view)
		tt.Frame()

		wantB := []kindFilterOption{
			{Kind: "github.issue", Label: "Issue"},
			{Kind: "github.release", Label: "Release"},
		}
		if got := ctrl.availableKinds.Peek(); !slices.Equal(got, wantB) {
			t.Fatalf("stale src-a response polluted src-b availableKinds: got %#v, want %#v", got, wantB)
		}
	})

	// Part B: Refresh restraint — query ONLY on source switch, active-source data change, and retention prune.
	t.Run("refresh_restraint_and_triggers", func(t *testing.T) {
		var calls atomic.Int32
		tt, view := mountObservableMainView(t, svc, MainViewOptions{
			PageLimit: 2,
			listKindsBySource: func(ctx context.Context, sourceKey string) ([]string, error) {
				calls.Add(1)
				return svc.EntityListKindsBySource(ctx, sourceKey)
			},
		}, 900, 600)
		ctrl := view.controller()

		if calls.Load() != 0 {
			t.Fatalf("initial mount with sourceFilter=\"\" should make 0 kind queries, got %d", calls.Load())
		}

		// 1. Switch to src-a -> +1 query.
		ctrl.SetSourceFilter("src-a")
		waitForInboxIdle(t, tt, view)
		if calls.Load() != 1 {
			t.Fatalf("after SetSourceFilter(src-a): calls = %d, want 1", calls.Load())
		}

		// 2. LoadMore -> 0 additional queries.
		ctrl.LoadMore()
		waitForInboxIdle(t, tt, view)
		if calls.Load() != 1 {
			t.Fatalf("LoadMore must not re-query kinds: calls = %d, want 1", calls.Load())
		}

		// 3. Batch mode toggle + checkbox selection -> 0 additional queries.
		ctrl.ToggleBatchMode()
		tt.Frame()
		ctrl.ToggleBatchSelectEntity(entA2.Entity.ID, entA2.Entity.TriageRevision)
		tt.Frame()
		ctrl.ToggleBatchMode()
		tt.Frame()
		if calls.Load() != 1 {
			t.Fatalf("batch checkbox toggle must not re-query kinds: calls = %d, want 1", calls.Load())
		}

		// 4. Single-item SelectEntity + ToggleSelectedRead -> 0 additional queries.
		ctrl.SelectEntity(entA2.Entity.ID)
		waitForInboxIdle(t, tt, view)
		ctrl.ToggleSelectedRead()
		waitForInboxIdle(t, tt, view)
		if calls.Load() != 1 {
			t.Fatalf("ToggleSelectedRead must not re-query kinds: calls = %d, want 1", calls.Load())
		}

		// 5. Clicking a kind pill -> 0 additional kind-list queries.
		ctrl.SetKindFilter("github.pull_request")
		waitForInboxIdle(t, tt, view)
		if calls.Load() != 1 {
			t.Fatalf("SetKindFilter must not re-query kinds: calls = %d, want 1", calls.Load())
		}

		// 6. Data change on an unrelated source (src-b) -> 0 additional queries.
		observeKindTestEntity(t, svc, "src-b", "b:3", "github.pull_request", "open", "B PR 3", "body")
		waitForInboxIdle(t, tt, view)
		if calls.Load() != 1 {
			t.Fatalf("unrelated source event must not re-query kinds for src-a: calls = %d, want 1", calls.Load())
		}

		// 7. Data change on active source (src-a) introducing github.release -> +1 query and pill appears!
		observeKindTestEntity(t, svc, "src-a", "a:5", "github.release", "published", "A Release 5", "body")
		waitForInboxIdle(t, tt, view)
		tt.Frame()
		if calls.Load() != 2 {
			t.Fatalf("active source data event should refresh kinds: calls = %d, want 2", calls.Load())
		}
		if len(ctrl.availableKinds.Peek()) != 3 {
			t.Fatalf("expected 3 kinds after new Release observed on src-a, got %#v", ctrl.availableKinds.Peek())
		}
	})

	// Part C: Retention prune deleting entities -> refreshes kinds via real svc.RunRetentionNow().
	t.Run("retention_prune_end_to_end", func(t *testing.T) {
		clk := newStepClock()
		retSvc := newTestAppServiceWithClock(t, "0.0.1-dev.0", clk)
		ctx := context.Background()
		installOfficialTestSourcePlugin(t, retSvc, "postperch.github-source", "src-ret", "GitHub Ret", map[string]any{
			"repos": []string{"LoTwT/postperch"},
		})
		observeKindTestEntity(t, retSvc, "src-ret", "ret:1", "github.issue", "open", "Keep Issue", "body")
		prOld := observeKindTestEntity(t, retSvc, "src-ret", "ret:2", "github.pull_request", "open", "Old PR", "body")
		if _, err := retSvc.TriageEntity(ctx, domain.EntityTriageInput{
			EntityID:         prOld.Entity.ID,
			TriageStatus:     domain.TriageStatusArchived,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: prOld.Entity.TriageRevision,
			ExplicitStatus:   true,
		}); err != nil {
			t.Fatalf("archive prOld: %v", err)
		}
		retSettings := domain.DefaultRetentionSettings()
		retSettings.EntityArchiveRetentionEnabled = true
		retSettings.EntityArchiveRetentionDays = 7
		if _, err := retSvc.UpdateRetentionSettings(ctx, retSettings); err != nil {
			t.Fatalf("UpdateRetentionSettings: %v", err)
		}

		var calls atomic.Int32
		tt, view := mountObservableMainView(t, retSvc, MainViewOptions{
			listKindsBySource: func(ctx context.Context, sourceKey string) ([]string, error) {
				calls.Add(1)
				return retSvc.EntityListKindsBySource(ctx, sourceKey)
			},
		}, 900, 600)
		ctrl := view.controller()
		ctrl.SetSourceFilter("src-ret")
		waitForInboxIdle(t, tt, view)
		if calls.Load() != 1 || len(ctrl.availableKinds.Peek()) != 2 {
			t.Fatalf("initial src-ret: calls=%d kinds=%#v", calls.Load(), ctrl.availableKinds.Peek())
		}

		// Select PR filter before pruning PR so we also verify escapable kind bar after prune.
		ctrl.SetKindFilter("github.pull_request")
		waitForInboxIdle(t, tt, view)

		// Advance clock past 7-day archived retention and run real retention pruning.
		clk.mu.Lock()
		clk.cur = clk.cur.Add(30 * 24 * time.Hour)
		clk.mu.Unlock()
		summary, err := retSvc.RunRetentionNow(ctx)
		if err != nil || summary.EntitiesDeleted != 1 {
			t.Fatalf("RunRetentionNow = (%+v, %v), want EntitiesDeleted=1", summary, err)
		}
		waitForInboxIdle(t, tt, view)
		tt.Frame()
		if calls.Load() != 2 {
			t.Fatalf("real RunRetentionNow must refresh availableKinds: calls=%d, want 2", calls.Load())
		}
		if len(ctrl.availableKinds.Peek()) != 1 || ctrl.availableKinds.Peek()[0].Kind != "github.issue" {
			t.Fatalf("after pruning only PR, availableKinds = %#v, want [github.issue]", ctrl.availableKinds.Peek())
		}
		// Because kindFilter is still "github.pull_request", kind-filter-bar stays visible so user can click 全部!
		_, okBar := tt.Find("kind-filter-bar")
		_, okAll := tt.Find("kind-filter-all")
		if !okBar || !okAll {
			t.Fatalf("kind-filter-bar must remain visible while kindFilter is non-empty so user can escape to 全部")
		}
		if err := tt.Click("kind-filter-all"); err != nil {
			t.Fatalf("click 全部 to escape pruned kind: %v", err)
		}
		waitForInboxIdle(t, tt, view)
		tt.Frame()
		// Once cleared to 全部 and only 1 kind remains, bar hides cleanly.
		if _, ok := tt.Find("kind-filter-bar"); ok {
			t.Fatalf("kind-filter-bar should hide once kindFilter cleared and <2 kinds remain")
		}
	})
}

// TestSourceKindFilterCapture900x600Screenshot renders a 900x600 screenshot with GitHub source
// and PR kind selected when POSTPERCH_CAPTURE_KIND_FILTER_SCREENSHOT_DIR is set.
func TestSourceKindFilterCapture900x600Screenshot(t *testing.T) {
	outDir := strings.TrimSpace(os.Getenv("POSTPERCH_CAPTURE_KIND_FILTER_SCREENSHOT_DIR"))
	if outDir == "" {
		t.Skip("set POSTPERCH_CAPTURE_KIND_FILTER_SCREENSHOT_DIR to capture 900x600 visual screenshot")
	}

	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	installOfficialTestSourcePlugin(t, svc, "postperch.github-source", "src-gh", "GitHub · PostPerch", map[string]any{
		"repos": []string{"LoTwT/postperch"},
	})
	installOfficialTestSourcePlugin(t, svc, "postperch.rss-source", "src-rss", "Go 官方博客", map[string]any{
		"feed_url": "https://go.dev/blog/feed.atom",
	})

	observeKindTestEntity(t, svc, "src-gh", "gh:issue:41", "github.issue", "open", "Issue #41: 来源子类型筛选设计讨论", "Issue 正文内容")
	pr1 := observeKindTestEntity(t, svc, "src-gh", "gh:pr:42", "github.pull_request", "open", "PR #42: 通用来源子类型快捷筛选与 Manifest kind_labels", "本 PR 为收件箱来源视图增加通用子类型快捷筛选条（全部 / Issue / PR / Release），严格保持零 Schema 迁移与零宿主硬编码。")
	observeKindTestEntity(t, svc, "src-gh", "gh:pr:43", "github.pull_request", "merged", "PR #43: 收件箱异步刷新竞态加固", "已合并 PR 正文")
	observeKindTestEntity(t, svc, "src-gh", "gh:release:120", "github.release", "published", "Release v1.2.0: 宿主持久化实体跟踪", "Release 说明")
	observeKindTestEntity(t, svc, "src-rss", "rss:1", "rss.item", "published", "Go 1.26 发布说明", "RSS 正文")

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 900, 600)
	tt.SetScale(2)
	tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
	ctrl := view.controller()

	ctrl.SetSourceFilter("src-gh")
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	if err := tt.Click("kind-filter-github.pull_request"); err != nil {
		t.Fatalf("click PR pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if err := tt.Click("entity-row-" + pr1.Entity.ID); err != nil {
		t.Fatalf("click PR entity row: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	saveTesterPNG(t, tt, outDir, "source-kind-filter-github-pr-900x600.png")
	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)
}

func TestSourceKindFilterR1SwitchKindClearsIncompatibleDetailAndBlocksStaleReadToggle(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	ctx := context.Background()

	installOfficialTestSourcePlugin(t, svc, "postperch.github-source", "src-r1", "GitHub R1", map[string]any{
		"repos": []string{"LoTwT/postperch"},
	})
	chosenEnt := observeKindTestEntity(t, svc, "src-r1", "r1:issue:1", "github.issue", "open", "Chosen Issue", "issue body")
	otherEnt := observeKindTestEntity(t, svc, "src-r1", "r1:pr:2", "github.pull_request", "open", "Other PR", "pr body")

	// Gate the list reload for github.pull_request so we can test ToggleSelectedRead BOTH
	// during the in-flight reload window AND after reload settles.
	blockOtherList := make(chan struct{})
	otherListStarted := make(chan struct{})
	var startOnce sync.Once

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		listEntities: func(c context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
			if in.Kind != nil && *in.Kind == "github.pull_request" {
				startOnce.Do(func() { close(otherListStarted) })
				<-blockOtherList
			}
			return svc.ListEntities(c, in)
		},
	}, 900, 600)
	ctrl := view.controller()

	ctrl.SetSourceFilter("src-r1")
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	// Filter to Issue ("chosen"), open it, and mark it read.
	if err := tt.Click("kind-filter-github.issue"); err != nil {
		t.Fatalf("click Issue pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if err := tt.Click("entity-row-" + chosenEnt.Entity.ID); err != nil {
		t.Fatalf("select chosen Issue: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	ctrl.ToggleSelectedRead()
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	gotBefore, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: chosenEnt.Entity.ID})
	if err != nil || gotBefore.Entity.ReadStatus != domain.ReadStatusRead {
		t.Fatalf("expected chosen entity read before switch, got (%+v, %v)", gotBefore.Entity.ReadStatus, err)
	}

	// Switch from Issue ("chosen") to PR ("other") while reload is still in flight.
	ctrl.SetKindFilter("github.pull_request")
	select {
	case <-otherListStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for PR reload start")
	}

	// Synchronously cleared even during reload: ToggleSelectedRead must NOT mutate chosen entity!
	if ctrl.selectedEntityID.Peek() != "" || ctrl.detail.Peek().loaded {
		t.Fatalf("SetKindFilter to incompatible kind must clear detail synchronously (sel=%q loaded=%v)",
			ctrl.selectedEntityID.Peek(), ctrl.detail.Peek().loaded)
	}
	ctrl.ToggleSelectedRead()
	gotMid, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: chosenEnt.Entity.ID})
	if err != nil || gotMid.Entity.ReadStatus != domain.ReadStatusRead {
		close(blockOtherList)
		t.Fatalf("ToggleSelectedRead during kind switch mutated out-of-scope chosen entity: status=%q err=%v",
			gotMid.Entity.ReadStatus, err)
	}

	// Release reload and verify after reload settles as well.
	close(blockOtherList)
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	ctrl.ToggleSelectedRead()
	gotAfter, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: chosenEnt.Entity.ID})
	if err != nil || gotAfter.Entity.ReadStatus != domain.ReadStatusRead {
		t.Fatalf("ToggleSelectedRead after kind switch mutated out-of-scope chosen entity: status=%q err=%v",
			gotAfter.Entity.ReadStatus, err)
	}

	// Selecting a matching PR entity under PR filter and toggling read works normally.
	if err := tt.Click("entity-row-" + otherEnt.Entity.ID); err != nil {
		t.Fatalf("select PR entity: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	ctrl.ToggleSelectedRead()
	waitForInboxIdle(t, tt, view)
	gotPR, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: otherEnt.Entity.ID})
	if err != nil || gotPR.Entity.ReadStatus != domain.ReadStatusRead {
		t.Fatalf("expected PR entity marked read, got (%q, %v)", gotPR.Entity.ReadStatus, err)
	}

	// Switching from 全部 to PR while the PR entity is already open preserves compatible detail selection.
	ctrl.SetKindFilter("")
	waitForInboxIdle(t, tt, view)
	ctrl.SetKindFilter("github.pull_request")
	waitForInboxIdle(t, tt, view)
	if ctrl.selectedEntityID.Peek() != otherEnt.Entity.ID || !ctrl.detail.Peek().loaded {
		t.Fatalf("switching to compatible kind should preserve open PR detail, got sel=%q loaded=%v",
			ctrl.selectedEntityID.Peek(), ctrl.detail.Peek().loaded)
	}
}

func TestSourceKindFilterR2MalformedThirdPartyKindsSkippedAndSanitizeNoControlFallback(t *testing.T) {
	// 1. Unit check sanitizeKindLabelText strips all control chars and never falls back to raw control text.
	if got := sanitizeKindLabelText("\x01", 48); got != "" {
		t.Fatalf("sanitizeKindLabelText(\"\\x01\") = %q, want \"\"", got)
	}
	if got := sanitizeKindLabelText("\t\r\n\x00\x1b\x7f", 48); got != "" {
		t.Fatalf("sanitizeKindLabelText(controls) = %q, want \"\"", got)
	}
	if got := sanitizeKindLabelText("  foo\x01\tbar\nbaz\x7f  ", 48); got != "foobarbaz" {
		t.Fatalf("sanitizeKindLabelText(mixed) = %q, want %q", got, "foobarbaz")
	}

	// 2. End-to-end UI test: write malformed kinds via real ObserveEntity alongside valid kinds.
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	ctx := context.Background()

	if _, err := svc.Store().PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-malformed",
		PluginID:             "vendor.malformed-kinds",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "异常类型来源",
		ArtifactPath:         "/thirdparty/malformed.ts",
		ApprovedSHA256:       strings.Repeat("c", 64),
		ApprovedManifestJSON: json.RawMessage(`{"schema_version":1,"id":"vendor.malformed-kinds","name":"Malformed","version":"1.0.0","role":"source","kind_labels":{"custom.alpha":"\u0001\u0002","custom.beta":"Beta"},"permissions":{"network":{"hosts":["example.com"]}}}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		ConfigJSON:           json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate(src-malformed): %v", err)
	}

	overlongKind := strings.Repeat("k", domain.MaxEntityKindRunes+1)
	observeKindTestEntity(t, svc, "src-malformed", "m:ctrl", "\x01", "open", "Ctrl Kind", "body")
	observeKindTestEntity(t, svc, "src-malformed", "m:tab", "a\tb", "open", "Tab Kind", "body")
	observeKindTestEntity(t, svc, "src-malformed", "m:long", overlongKind, "open", "Long Kind", "body")
	observeKindTestEntity(t, svc, "src-malformed", "m:padded", " padded ", "open", "Padded Kind", "body")
	alphaEnt := observeKindTestEntity(t, svc, "src-malformed", "m:alpha", "custom.alpha", "open", "Alpha Item", "body")
	betaEnt := observeKindTestEntity(t, svc, "src-malformed", "m:beta", "custom.beta", "open", "Beta Item", "body")

	// Confirm the malformed kinds truly exist in SQLite storage (historical write compatibility preserved).
	rawKinds, err := svc.EntityListKindsBySource(ctx, "src-malformed")
	if err != nil {
		t.Fatalf("EntityListKindsBySource(src-malformed): %v", err)
	}
	if len(rawKinds) != 6 {
		t.Fatalf("expected all 6 raw kinds persisted in store, got %d (%#v)", len(rawKinds), rawKinds)
	}

	// Mount UI and select src-malformed: only valid queryable kinds are rendered, and control-only label falls back safely.
	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 900, 600)
	ctrl := view.controller()
	ctrl.SetSourceFilter("src-malformed")
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	wantOpts := []kindFilterOption{
		{Kind: "custom.alpha", Label: "custom.alpha"},
		{Kind: "custom.beta", Label: "Beta"},
	}
	if got := ctrl.availableKinds.Peek(); !slices.Equal(got, wantOpts) {
		t.Fatalf("availableKinds = %#v, want %#v (malformed kinds must be skipped)", got, wantOpts)
	}
	for _, bad := range []string{"\x01", "a\tb", overlongKind, " padded "} {
		if _, found := tt.Find("kind-filter-" + bad); found {
			t.Fatalf("malformed kind %q must not render a filter button", bad)
		}
	}

	// Clicking every rendered kind pill succeeds with zero list error and exact filtered results.
	if err := tt.Click("kind-filter-custom.alpha"); err != nil {
		t.Fatalf("click custom.alpha pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if st := ctrl.listState.Peek(); st.errMsg != "" || len(st.entities) != 1 || st.entities[0].ID != alphaEnt.Entity.ID {
		t.Fatalf("custom.alpha filter result = %+v, want [%s] without error", st, alphaEnt.Entity.ID)
	}

	if err := tt.Click("kind-filter-custom.beta"); err != nil {
		t.Fatalf("click custom.beta pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if st := ctrl.listState.Peek(); st.errMsg != "" || len(st.entities) != 1 || st.entities[0].ID != betaEnt.Entity.ID {
		t.Fatalf("custom.beta filter result = %+v, want [%s] without error", st, betaEnt.Entity.ID)
	}
}

func TestSourceKindFilterR1ClickStaleRowDuringKindReloadBlocksSelectAndQuickTriage(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	ctx := context.Background()

	if _, err := svc.Store().PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-r1-stale",
		PluginID:             "vendor.two-kinds",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "两类型源",
		ArtifactPath:         "/thirdparty/two-kinds.ts",
		ApprovedSHA256:       strings.Repeat("d", 64),
		ApprovedManifestJSON: json.RawMessage(`{"schema_version":1,"id":"vendor.two-kinds","name":"Two Kinds","version":"1.0.0","role":"source","kind_labels":{"article":"文章","other":"其他"},"permissions":{"network":{"hosts":["example.com"]}}}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		ConfigJSON:           json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate(src-r1-stale): %v", err)
	}

	articleEnt := observeKindTestEntity(t, svc, "src-r1-stale", "k:article:1", "article", "open", "Article One", "article body")
	articleOffListEnt := observeKindTestEntity(t, svc, "src-r1-stale", "k:article:2", "article", "open", "Article Two", "article body 2")
	otherEnt := observeKindTestEntity(t, svc, "src-r1-stale", "k:other:1", "other", "open", "Other One", "other body")

	blockOtherList := make(chan struct{})
	otherListStarted := make(chan struct{})
	var startOnce sync.Once

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		PageLimit: 1,
		listEntities: func(c context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
			if in.Kind != nil && *in.Kind == "other" {
				startOnce.Do(func() { close(otherListStarted) })
				<-blockOtherList
			}
			return svc.ListEntities(c, in)
		},
	}, 900, 600)
	ctrl := view.controller()

	ctrl.SetSourceFilter("src-r1-stale")
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	// 1. Filter to "article" and open the visible article entity.
	if err := tt.Click("kind-filter-article"); err != nil {
		t.Fatalf("click article pill: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	visibleArticleID := ctrl.listState.Peek().entities[0].ID
	offListArticleID := articleEnt.Entity.ID
	if visibleArticleID == offListArticleID {
		offListArticleID = articleOffListEnt.Entity.ID
	}
	if err := tt.Click("entity-row-" + visibleArticleID); err != nil {
		t.Fatalf("select visible article row: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if ctrl.selectedEntityID.Peek() != visibleArticleID || !ctrl.detail.Peek().loaded {
		t.Fatalf("expected visible article selected before switching kind")
	}

	// 2. Switch to "other" while the "other" list request is blocked in flight.
	if err := tt.Click("kind-filter-other"); err != nil {
		t.Fatalf("click other pill: %v", err)
	}
	select {
	case <-otherListStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for other list reload to start")
	}
	tt.Frame()

	// 3. Click the stale "article" row still rendered in the list during reload.
	if err := tt.Click("entity-row-" + visibleArticleID); err != nil {
		t.Fatalf("click stale article row during reload: %v", err)
	}
	tt.Frame()
	if ctrl.selectedEntityID.Peek() != "" || ctrl.detail.Peek().loaded {
		close(blockOtherList)
		t.Fatalf("clicking stale article row during other reload must be ignored (sel=%q loaded=%v)",
			ctrl.selectedEntityID.Peek(), ctrl.detail.Peek().loaded)
	}

	// 4. Release the "other" list reload and wait for idle.
	close(blockOtherList)
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	if ctrl.selectedEntityID.Peek() != "" || ctrl.detail.Peek().loaded {
		t.Fatalf("detail must not retain stale article after reload completes (sel=%q loaded=%v)",
			ctrl.selectedEntityID.Peek(), ctrl.detail.Peek().loaded)
	}

	// 5. Even if SelectEntity is invoked with an off-list article ID, async EntityGet response
	//    must be rejected by applySelectedEntityDetailResult on kind mismatch.
	ctrl.SelectEntity(offListArticleID)
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if ctrl.selectedEntityID.Peek() != "" || ctrl.detail.Peek().loaded {
		t.Fatalf("off-list article EntityGet must be discarded under kindFilter=other (sel=%q loaded=%v)",
			ctrl.selectedEntityID.Peek(), ctrl.detail.Peek().loaded)
	}

	// 6. QuickTriage & SubmitDraft must not archive either article entity.
	ctrl.QuickTriage(domain.TriageStatusArchived)
	ctrl.SubmitDraft()
	for _, id := range []string{articleEnt.Entity.ID, articleOffListEnt.Entity.ID} {
		got, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: id})
		if err != nil {
			t.Fatalf("GetEntity(%s): %v", id, err)
		}
		if got.Entity.TriageStatus != domain.TriageStatusUntriaged {
			t.Fatalf("article entity %s was mutated to %q across kind switch", id, got.Entity.TriageStatus)
		}
	}

	// 7. Selecting the matching "other" entity and archiving it via QuickTriage works cleanly.
	if err := tt.Click("entity-row-" + otherEnt.Entity.ID); err != nil {
		t.Fatalf("select other entity: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	ctrl.QuickTriage(domain.TriageStatusArchived)
	waitForInboxIdle(t, tt, view)
	gotOther, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: otherEnt.Entity.ID})
	if err != nil || gotOther.Entity.TriageStatus != domain.TriageStatusArchived {
		t.Fatalf("expected matching other entity archived, got (%q, %v)", gotOther.Entity.TriageStatus, err)
	}
}
