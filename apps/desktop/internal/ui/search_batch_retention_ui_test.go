package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	mygoui "github.com/egoist/mygo/ui"
)

func TestInboxSearchDebounceEnterClearAndLoadMoreGuard(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	for i := 1; i <= 5; i++ {
		title := fmt.Sprintf("常规事项 #%d", i)
		if i == 2 {
			title = "代理设置专项排查"
		}
		if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-ui-search",
			ExternalID:  fmt.Sprintf("ui-search-%d", i),
			Kind:        "note",
			Title:       title,
			Content:     "测试正文内容",
			ContentType: domain.ContentTypePlain,
		}); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		PageLimit:           2,
		searchDebounceDelay: 120 * time.Millisecond,
	}, 1280, 800)
	ctrl := view.controller()

	if len(ctrl.listState.Peek().entities) != 2 || ctrl.listState.Peek().nextCursor == nil {
		t.Fatalf("initial paginated list = %d (cursor=%v), want 2 + cursor", len(ctrl.listState.Peek().entities), ctrl.listState.Peek().nextCursor)
	}

	// Simulate user typing into search input: during debounce window, LoadMore MUST be blocked so old pages cannot mix.
	ctrl.searchInput.Set("代理设置")
	ctrl.OnSearchInputChanged()
	ctrl.LoadMore()
	waitForInboxIdle(t, tt, view)
	if len(ctrl.listState.Peek().entities) != 2 {
		t.Fatalf("LoadMore during search debounce should be blocked; got %d entities", len(ctrl.listState.Peek().entities))
	}

	// Press Enter -> immediate search without waiting for debounce.
	ctrl.SubmitSearchQuery()
	waitForInboxIdle(t, tt, view)
	if got := ctrl.listState.Peek().entities; len(got) != 1 || got[0].HeadTitle != "代理设置专项排查" {
		t.Fatalf("immediate search result = %+v, want 代理设置专项排查", got)
	}

	// One-click clear resets searchInput, activeSearchQuery, and restores page 1.
	if err := tt.Click("inbox-search-clear-btn"); err != nil {
		t.Fatalf("click clear search: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if ctrl.searchInput.Peek() != "" || ctrl.activeSearchQuery.Peek() != "" || len(ctrl.listState.Peek().entities) != 2 {
		t.Fatalf("after clear search: input=%q active=%q count=%d", ctrl.searchInput.Peek(), ctrl.activeSearchQuery.Peek(), len(ctrl.listState.Peek().entities))
	}

	// Verify debounced search fires automatically after delay via deterministic Tester clock.
	ctrl.searchInput.Set("代理")
	ctrl.OnSearchInputChanged()
	tt.Advance(60 * time.Millisecond)
	if ctrl.activeSearchQuery.Peek() != "" {
		t.Fatalf("debounce fired prematurely at 60ms")
	}
	tt.Advance(100 * time.Millisecond)
	waitForInboxIdle(t, tt, view)
	if got := ctrl.listState.Peek().entities; len(got) != 1 || got[0].HeadTitle != "代理设置专项排查" {
		t.Fatalf("debounced search result = %+v, want 代理设置专项排查", got)
	}
}

func TestInboxBatchModeMutualExclusionLockedRevisionAndTruncate100(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	var entIDs []string
	for i := 1; i <= 3; i++ {
		out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-ui-batch",
			ExternalID:  fmt.Sprintf("ui-batch-%d", i),
			Kind:        "note",
			Title:       fmt.Sprintf("批量事项 #%d", i),
			Content:     "body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		entIDs = append(entIDs, out.Message.EntityID)
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 900, 600)
	ctrl := view.controller()

	// 1. Mutual exclusion between showLabelFilterUI and batchMode (900x600 height budget).
	if err := tt.Click("标签筛选开关"); err != nil {
		t.Fatalf("open label filter: %v", err)
	}
	tt.Frame()
	if !ctrl.showLabelFilterUI.Peek() || ctrl.batchMode.Peek() {
		t.Fatalf("expected label filter open and batch mode closed")
	}
	if err := tt.Click("batch-mode-toggle-btn"); err != nil {
		t.Fatalf("open batch mode: %v", err)
	}
	tt.Frame()
	if !ctrl.batchMode.Peek() || ctrl.showLabelFilterUI.Peek() {
		t.Fatalf("opening batch mode must collapse label filter panel")
	}

	// 2. Lock {entityID, selectedRevision}; background triage bump must NOT silently overwrite selectedRevision!
	if err := tt.Click("batch-check-" + entIDs[0]); err != nil {
		t.Fatalf("check ent0: %v", err)
	}
	if err := tt.Click("batch-check-" + entIDs[1]); err != nil {
		t.Fatalf("check ent1: %v", err)
	}
	tt.Frame()
	if len(ctrl.batchSelected.Peek()) != 2 {
		t.Fatalf("batchSelected = %v, want 2 items", ctrl.batchSelected.Peek())
	}

	// Simulate concurrent background modification on ent1 (bumping triage_revision 0 -> 1).
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         entIDs[1],
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
		Summary:          domain.Set("Agent 刚更新摘要"),
	}); err != nil {
		t.Fatalf("background agent update: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	// Locked revision for ent1 must STILL be 0!
	if rev := ctrl.batchSelected.Peek()[entIDs[1]]; rev != 0 {
		t.Fatalf("background refresh mutated locked revision for ent1 to %d, want 0", rev)
	}

	// Submit batch archive -> ent0 succeeds, ent1 fails with triage_conflict (and stays checked!).
	if err := tt.Click("batch-triage-archived-btn"); err != nil {
		t.Fatalf("click batch archive: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if !strings.Contains(ctrl.batchFeedback.Peek(), "已设为已归档 1 项") || !strings.Contains(ctrl.batchFeedback.Peek(), "1 项版本冲突") {
		t.Fatalf("unexpected batchFeedback = %q", ctrl.batchFeedback.Peek())
	}
	if _, stillChecked := ctrl.batchSelected.Peek()[entIDs[1]]; !stillChecked {
		t.Fatalf("conflicted item ent1 should remain checked for review")
	}
	if _, stillChecked := ctrl.batchSelected.Peek()[entIDs[0]]; stillChecked {
		t.Fatalf("succeeded item ent0 should be removed from selection")
	}

	// 3. Switching filters or opening label filter clears batch selection.
	if err := tt.Click("仅未读筛选"); err != nil {
		t.Fatalf("toggle unread: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if len(ctrl.batchSelected.Peek()) != 0 {
		t.Fatalf("switching unread filter must clear batch selection, got %v", ctrl.batchSelected.Peek())
	}

	// Opening label filter panel collapses batch mode.
	if err := tt.Click("标签筛选开关"); err != nil {
		t.Fatalf("re-open label filter: %v", err)
	}
	tt.Frame()
	if ctrl.batchMode.Peek() || !ctrl.showLabelFilterUI.Peek() {
		t.Fatalf("opening label filter must exit batch mode")
	}

	// 4. Select-all truncates at 100 items with explicit notice.
	fakeEntities := make([]domain.EntityListItem, 105)
	for i := range fakeEntities {
		fakeEntities[i] = domain.EntityListItem{
			Entity: domain.Entity{
				ID:             fmt.Sprintf("ent-cap-%03d", i),
				TriageRevision: int64(i % 3),
			},
		}
	}
	ctrl.ToggleBatchMode()
	ctrl.listState.Set(inboxListState{entities: fakeEntities})
	ctrl.BatchSelectAllLoaded()
	if len(ctrl.batchSelected.Peek()) != domain.MaxEntityBatchSize {
		t.Fatalf("select-all selected %d, want capped %d", len(ctrl.batchSelected.Peek()), domain.MaxEntityBatchSize)
	}
	if !strings.Contains(ctrl.batchNotice.Peek(), "100") {
		t.Fatalf("expected 100-item truncation notice, got %q", ctrl.batchNotice.Peek())
	}
}

func TestRetentionUIPrunesSelectedEntityAndClearsStaleDetail(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clk := newMutableTestClock(base)
	svc, err := application.NewAppService(ctx, application.Options{
		Paths:                application.PathOptions{DataDir: t.TempDir()},
		Clock:                clk,
		SecretsOptions:       secrets.Options{Keychain: &stubKeychain{}},
		Power:                application.NoopPowerController{},
		Autostart:            stubAutostart{},
		DisableKeepRunning:   true,
		DisableAutoRetention: true,
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-ui-ret",
		ExternalID:  "ui-ret-1",
		Kind:        "note",
		Title:       "将要被清理的旧归档事项",
		Content:     "旧内容",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         out.Message.EntityID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("TriageEntity: %v", err)
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
	ctrl := view.controller()

	// Switch to Archived group and select the entity so detail pane is populated.
	ctrl.SelectGroup(GroupArchived)
	waitForInboxIdle(t, tt, view)
	ctrl.SelectEntity(out.Message.EntityID)
	waitForInboxIdle(t, tt, view)
	if !ctrl.detail.Peek().loaded || ctrl.selectedEntityID.Peek() != out.Message.EntityID {
		t.Fatalf("expected archived entity selected in detail pane")
	}

	// Advance clock by 120 days, navigate to General Settings, enable archive retention, save, and click Run Now.
	clk.Set(base.Add(120 * 24 * time.Hour))
	ctrl.NavigateToSection(SectionGeneral)
	tt.Frame()
	ctrl.generalSettings.retentionArchiveEnabled.Set(true)
	ctrl.generalSettings.retentionArchiveDaysInput.Set("30")
	ctrl.generalSettings.SaveRetentionSettings()
	if ctrl.generalSettings.retentionError.Peek() != "" {
		t.Fatalf("SaveRetentionSettings error: %s", ctrl.generalSettings.retentionError.Peek())
	}

	if err := tt.Click("retention-run-now-btn"); err != nil {
		t.Fatalf("click retention-run-now-btn: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	if !strings.Contains(ctrl.generalSettings.retentionFeedback.Peek(), "1 项归档/忽略事项") {
		t.Fatalf("unexpected retention feedback: %q", ctrl.generalSettings.retentionFeedback.Peek())
	}
	// Background inbox refresh triggered by OnRetentionPruned hits not_found and MUST clear stale selected detail!
	if ctrl.selectedEntityID.Peek() != "" || ctrl.detail.Peek().loaded {
		t.Fatalf("stale pruned detail was not cleared: selected=%q loaded=%v", ctrl.selectedEntityID.Peek(), ctrl.detail.Peek().loaded)
	}
}

func TestPRB3FollowupsF1F2F3Regressions(t *testing.T) {
	// F1: Background observation merge continuity vs >50 burst gap reset.
	makeObs := func(fromSeq, toSeq int64) []domain.EntityObservationSummary {
		var out []domain.EntityObservationSummary
		for s := fromSeq; s >= toSeq; s-- {
			out = append(out, domain.EntityObservationSummary{
				MessageID:      fmt.Sprintf("m-%d", s),
				ObservationSeq: s,
				Title:          fmt.Sprintf("Obs #%d", s),
			})
		}
		return out
	}

	// Case F1-a: Contiguous (prev=60..11 with hasMore=true next=11, fresh=63..14 with hasMore=true next=14)
	// freshMinSeq (14) <= prevMaxSeq (60) + 1 -> merges to 63..11 (53 items) preserving old tail cursor!
	merged, hasMore, nextBefore := mergeBackgroundObservations(
		makeObs(60, 11),
		makeObs(63, 14),
		true, domain.Ptr(int64(11)),
		true, domain.Ptr(int64(14)),
	)
	if len(merged) != 53 || merged[0].ObservationSeq != 63 || merged[len(merged)-1].ObservationSeq != 11 {
		t.Fatalf("F1 contiguous merge got len=%d range=[%d..%d], want 53 [63..11]", len(merged), merged[0].ObservationSeq, merged[len(merged)-1].ObservationSeq)
	}
	if !hasMore || nextBefore == nil || *nextBefore != 11 {
		t.Fatalf("F1 contiguous cursor = (hasMore=%v, next=%v), want (true, 11)", hasMore, nextBefore)
	}

	// Case F1-b: Gap burst (>50 new observations arrived: prev=60..11, fresh=120..71).
	// freshMinSeq (71) > prevMaxSeq (60) + 1 -> discard stale tail, use fresh page & fresh cursor (71)!
	gapMerged, gapHasMore, gapNext := mergeBackgroundObservations(
		makeObs(60, 11),
		makeObs(120, 71),
		true, domain.Ptr(int64(11)),
		true, domain.Ptr(int64(71)),
	)
	if len(gapMerged) != 50 || gapMerged[0].ObservationSeq != 120 || gapMerged[len(gapMerged)-1].ObservationSeq != 71 {
		t.Fatalf("F1 gap reset got len=%d range=[%d..%d], want 50 [120..71]", len(gapMerged), gapMerged[0].ObservationSeq, gapMerged[len(gapMerged)-1].ObservationSeq)
	}
	if !gapHasMore || gapNext == nil || *gapNext != 71 {
		t.Fatalf("F1 gap cursor = (hasMore=%v, next=%v), want (true, 71)", gapHasMore, gapNext)
	}

	// F2: loadSourcesAndPluginCountCtx preserves last good cache on partial failure (never falls back to raw source_key).
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")
	if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-f2-uuid",
		ExternalID:  "f2-1",
		Kind:        "note",
		Title:       "F2 测试事项",
		Content:     "body",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("seed F2: %v", err)
	}

	var mu sync.Mutex
	failSources := false
	failPlugins := false
	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		listPlugins: func(ctx context.Context, kind *domain.PluginKind) ([]domain.PluginInstance, error) {
			mu.Lock()
			f := failPlugins
			mu.Unlock()
			if f {
				return nil, errors.New("simulated ListPlugins failure")
			}
			return []domain.PluginInstance{
				{InstanceID: "src-f2-uuid", PluginID: "postperch.github-source", Kind: domain.PluginKindSource, DisplayName: "我的 GitHub 订阅", Enabled: true},
			}, nil
		},
		listSources: func(ctx context.Context, in domain.SourceListInput) ([]domain.Source, error) {
			mu.Lock()
			f := failSources
			mu.Unlock()
			if f {
				return nil, errors.New("simulated ListSources failure")
			}
			return []domain.Source{
				{SourceKey: "src-f2-uuid", PluginID: "postperch.github-source", DisplayName: "我的 GitHub 订阅", Status: domain.SourceStatusActive, BoundInstanceID: domain.Ptr("src-f2-uuid")},
			}, nil
		},
	}, 1280, 800)
	ctrl := view.controller()

	if name, _ := ctrl.resolveSourceDisplayPeek("src-f2-uuid", ""); name != "我的 GitHub 订阅" {
		t.Fatalf("initial F2 source name = %q, want 我的 GitHub 订阅", name)
	}
	if ctrl.sourcePluginCount.Peek() != 1 {
		t.Fatalf("initial F2 sourcePluginCount = %d, want 1", ctrl.sourcePluginCount.Peek())
	}

	// Now fail ListSources only -> must retain cached "我的 GitHub 订阅", NOT fall back to raw "src-f2-uuid"!
	mu.Lock()
	failSources = true
	mu.Unlock()
	ctrl.syncDerivedCatalogs(ctrl.listState.Peek().entities)
	if name, _ := ctrl.resolveSourceDisplayPeek("src-f2-uuid", ""); name != "我的 GitHub 订阅" {
		t.Fatalf("after ListSources failure, source name fell back to %q", name)
	}

	// Now fail ListPlugins only -> must retain sourcePluginCount=1!
	mu.Lock()
	failSources = false
	failPlugins = true
	mu.Unlock()
	ctrl.syncDerivedCatalogs(ctrl.listState.Peek().entities)
	if ctrl.sourcePluginCount.Peek() != 1 {
		t.Fatalf("after ListPlugins failure, sourcePluginCount fell back to %d, want 1", ctrl.sourcePluginCount.Peek())
	}

	// F3: settings_mcp.go accurately documents optional query, mandatory expected_revision, optional based_on_seq.
	ctrl.NavigateToSection(SectionMCP)
	tt.Frame()
	if !tt.HasText("query") {
		t.Fatalf("MCP settings copy missing optional query documentation")
	}
	if !tt.HasText("expected_revision 乐观锁必填") || !tt.HasText("based_on_seq 观测序号校验可选") {
		t.Fatalf("MCP settings copy missing expected_revision mandatory / based_on_seq optional documentation")
	}
}

type mutableTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newMutableTestClock(t time.Time) *mutableTestClock { return &mutableTestClock{now: t} }

func (c *mutableTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableTestClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

// TestPRC1RenderScreenshots renders the 3 required PR-C1 visual verification screenshots
// when POSTPERCH_CAPTURE_SCREENSHOTS_DIR is set (skipped in normal go test runs).
func TestPRC1RenderScreenshots(t *testing.T) {
	outDir := strings.TrimSpace(os.Getenv("POSTPERCH_CAPTURE_SCREENSHOTS_DIR"))
	if outDir == "" {
		t.Skip("set POSTPERCH_CAPTURE_SCREENSHOTS_DIR to capture PR-C1 visual screenshots")
	}
	ctx := context.Background()

	buildInboxFixture := func(t *testing.T) (*application.AppService, []string) {
		t.Helper()
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		var ids []string
		items := []struct {
			title   string
			content string
			summary string
			labels  []string
		}{
			{
				title:   "代理配置排查：TUN Fake-IP 域名白名单与 DNS 校验",
				content: "验证 Clash / Mihomo TUN Fake-IP 场景下 HTTPS 白名单域名可正常连接，同时持续拦截明文 HTTP、原始 IP 与内网回环地址。\n\n全文搜索同时支持中文三元组（>=3 字符）与短词（如 代理 / Go / PR）。",
				summary: "已完成 FTS5 搜索与批量分拣联调，等待最终审查。",
				labels:  []string{"PR-C1", "网络代理"},
			},
			{
				title:   "代理设置优化：新增数据保留与存储清理微批策略",
				content: "默认保留 30 天事件日志（至少保留 5,000 条实际记录），超期归档/忽略事项老化清理默认关闭、由用户在通用设置按需开启。",
				summary: "循环外键安全破环删除，全程保持 foreign_keys = ON。",
				labels:  []string{"PR-C1", "存储清理"},
			},
			{
				title:   "代理诊断日志：收件箱人工多选批量分拣交互收口",
				content: "批量模式与标签筛选互斥收起，锁定选中时刻的 revision，确保 900×600 最小窗口无裁切无重叠。",
				summary: "仅限 UI 人工操作，MCP 维持严格 5 工具白名单。",
				labels:  []string{"PR-C1", "批量分拣"},
			},
		}
		for idx, item := range items {
			m, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
				SourceID:    "src-github-main",
				ExternalID:  fmt.Sprintf("prc1-shot-%d", idx+1),
				Kind:        "github.issue",
				Title:       item.title,
				Content:     item.content,
				ContentType: domain.ContentTypeMarkdown,
			})
			if err != nil {
				t.Fatalf("seed screenshot item %d: %v", idx, err)
			}
			if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
				EntityID:         m.Message.EntityID,
				TriageStatus:     domain.TriageStatusUntriaged,
				Actor:            domain.TriageActorHuman,
				ExpectedRevision: 0,
				Summary:          domain.Set(item.summary),
				Labels:           domain.Set(item.labels),
			}); err != nil {
				t.Fatalf("annotate screenshot item %d: %v", idx, err)
			}
			ids = append(ids, m.Message.EntityID)
		}
		return svc, ids
	}

	// Screenshot 1: inbox-search-batch-1280x800.png
	{
		svc, ids := buildInboxFixture(t)
		tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		ctrl := view.controller()
		ctrl.searchInput.Set("代理")
		ctrl.SubmitSearchQuery()
		waitForInboxIdle(t, tt, view)
		if err := tt.Click("batch-mode-toggle-btn"); err != nil {
			t.Fatalf("toggle batch mode (1280x800): %v", err)
		}
		tt.Frame()
		if err := tt.Click("batch-check-" + ids[0]); err != nil {
			t.Fatalf("check first item (1280x800): %v", err)
		}
		if err := tt.Click("batch-check-" + ids[1]); err != nil {
			t.Fatalf("check second item (1280x800): %v", err)
		}
		if err := tt.Click("entity-row-" + ids[0]); err != nil {
			t.Fatalf("select first entity (1280x800): %v", err)
		}
		waitForInboxIdle(t, tt, view)
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "inbox-search-batch-1280x800.png")
		assertNoForbiddenInternalCopy(t, tt)
		assertReactiveHygiene(t, tt)
	}

	// Screenshot 2: inbox-search-batch-900x600.png
	{
		svc, ids := buildInboxFixture(t)
		tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 900, 600)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		ctrl := view.controller()
		ctrl.searchInput.Set("代理")
		ctrl.SubmitSearchQuery()
		waitForInboxIdle(t, tt, view)
		if err := tt.Click("batch-mode-toggle-btn"); err != nil {
			t.Fatalf("toggle batch mode (900x600): %v", err)
		}
		tt.Frame()
		if err := tt.Click("batch-check-" + ids[0]); err != nil {
			t.Fatalf("check first item (900x600): %v", err)
		}
		if err := tt.Click("entity-row-" + ids[0]); err != nil {
			t.Fatalf("select first entity (900x600): %v", err)
		}
		waitForInboxIdle(t, tt, view)
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "inbox-search-batch-900x600.png")
		assertNoForbiddenInternalCopy(t, tt)
		assertReactiveHygiene(t, tt)
	}

	// Screenshot 3: settings-general-retention-1280x800.png
	{
		svc := newTestAppService(t, "0.0.1-dev.0")
		tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		ctrl := view.controller()
		ctrl.NavigateToSection(SectionGeneral)
		tt.Frame()
		// Scroll down so both Network & Proxy card and Data Retention & Storage Pruning card are cleanly framed.
		scrollAreaDown(t, tt, "general-settings-scroll", 570)
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "settings-general-retention-1280x800.png")
		assertNoForbiddenInternalCopy(t, tt)
		assertReactiveHygiene(t, tt)
	}
}
