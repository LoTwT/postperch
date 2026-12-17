package ui

import (
	"context"
	"database/sql"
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
	merged, hasMore, nextBefore, gapReset := mergeBackgroundObservations(
		makeObs(60, 11),
		makeObs(63, 14),
		true, domain.Ptr(int64(11)),
		true, domain.Ptr(int64(14)),
	)
	if gapReset {
		t.Fatalf("F1 contiguous merge unexpectedly reported gapReset=true")
	}
	if len(merged) != 53 || merged[0].ObservationSeq != 63 || merged[len(merged)-1].ObservationSeq != 11 {
		t.Fatalf("F1 contiguous merge got len=%d range=[%d..%d], want 53 [63..11]", len(merged), merged[0].ObservationSeq, merged[len(merged)-1].ObservationSeq)
	}
	if !hasMore || nextBefore == nil || *nextBefore != 11 {
		t.Fatalf("F1 contiguous cursor = (hasMore=%v, next=%v), want (true, 11)", hasMore, nextBefore)
	}

	// Case F1-b: Gap burst (>50 new observations arrived: prev=60..11, fresh=120..71).
	// freshMinSeq (71) > prevMaxSeq (60) + 1 -> discard stale tail, use fresh page & fresh cursor (71)!
	gapMerged, gapHasMore, gapNext, didGapReset := mergeBackgroundObservations(
		makeObs(60, 11),
		makeObs(120, 71),
		true, domain.Ptr(int64(11)),
		true, domain.Ptr(int64(71)),
	)
	if !didGapReset {
		t.Fatalf("F1 gap reset expected gapReset=true")
	}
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

func TestR1RetentionUnsavedPolicyGuard(t *testing.T) {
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

	// Seed an archived entity at base time and persist archive retention ENABLED (7 days).
	m, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-r1",
		ExternalID:  "r1-arch-1",
		Kind:        "note",
		Title:       "R1 Expired Archived Entity",
		Content:     "body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         m.Message.EntityID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("TriageEntity: %v", err)
	}

	persisted := domain.DefaultRetentionSettings()
	persisted.EntityArchiveRetentionEnabled = true
	persisted.EntityArchiveRetentionDays = 7
	if _, err := svc.UpdateRetentionSettings(ctx, persisted); err != nil {
		t.Fatalf("UpdateRetentionSettings: %v", err)
	}
	clk.Set(base.Add(30 * 24 * time.Hour))

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
	ctrl := view.controller()
	ctrl.NavigateToSection(SectionGeneral)
	tt.Frame()

	// Initial state: persisted policy is enabled, badge reflects persisted policy, no unsaved indicator.
	if !tt.HasText("事件 + 归档老化清理已开启") {
		t.Fatalf("expected persisted status badge 事件 + 归档老化清理已开启")
	}
	if tt.HasText("有未保存更改") {
		t.Fatalf("unexpected unsaved changes badge before editing draft")
	}

	// Case 1: User unchecks archive retention WITHOUT saving -> badge MUST still reflect persisted ENABLED,
	// unsaved badge MUST appear, and RunRetentionNow MUST be blocked with zero DB deletions!
	ctrl.generalSettings.retentionArchiveEnabled.Set(false)
	tt.Frame()
	if !tt.HasText("事件 + 归档老化清理已开启") {
		t.Fatalf("status badge leaked unsaved draft instead of persisted policy")
	}
	if !tt.HasText("有未保存更改") {
		t.Fatalf("expected unsaved changes badge after unchecking draft")
	}
	ctrl.generalSettings.RunRetentionNow()
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if !strings.Contains(ctrl.generalSettings.retentionError.Peek(), "保存清理策略") {
		t.Fatalf("RunRetentionNow with unsaved uncheck error = %q, want save reminder", ctrl.generalSettings.retentionError.Peek())
	}
	if _, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: m.Message.EntityID}); err != nil {
		t.Fatalf("archived entity was deleted despite unsaved draft guard: %v", err)
	}

	// Case 2: Re-check archive retention but change days without saving -> still blocked with zero deletions.
	ctrl.generalSettings.retentionArchiveEnabled.Set(true)
	ctrl.generalSettings.retentionArchiveDaysInput.Set("60")
	tt.Frame()
	if !tt.HasText("有未保存更改") {
		t.Fatalf("expected unsaved changes badge after changing retention days")
	}
	ctrl.generalSettings.RunRetentionNow()
	waitForInboxIdle(t, tt, view)
	if !strings.Contains(ctrl.generalSettings.retentionError.Peek(), "保存清理策略") {
		t.Fatalf("RunRetentionNow with unsaved days error = %q, want save reminder", ctrl.generalSettings.retentionError.Peek())
	}
	if _, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: m.Message.EntityID}); err != nil {
		t.Fatalf("archived entity was deleted despite unsaved days guard: %v", err)
	}

	// Case 3: Save archive retention DISABLED -> badge updates to 仅清理超期事件（归档清理关闭）; then check ENABLED without saving ->
	// badge STILL shows 仅清理超期事件（归档清理关闭） and RunRetentionNow is blocked.
	ctrl.generalSettings.retentionArchiveEnabled.Set(false)
	ctrl.generalSettings.retentionArchiveDaysInput.Set("7")
	ctrl.generalSettings.SaveRetentionSettings()
	tt.Frame()
	if !tt.HasText("仅清理超期事件（归档清理关闭）") {
		t.Fatalf("after saving disabled policy, expected badge 仅清理超期事件（归档清理关闭）")
	}
	if tt.HasText("有未保存更改") {
		t.Fatalf("after saving disabled policy, unsaved badge should disappear")
	}
	ctrl.generalSettings.retentionArchiveEnabled.Set(true)
	tt.Frame()
	if !tt.HasText("仅清理超期事件（归档清理关闭）") {
		t.Fatalf("after checking draft enabled without saving, badge must stay 仅清理超期事件（归档清理关闭）")
	}
	ctrl.generalSettings.RunRetentionNow()
	waitForInboxIdle(t, tt, view)
	if !strings.Contains(ctrl.generalSettings.retentionError.Peek(), "保存清理策略") {
		t.Fatalf("RunRetentionNow with unsaved enable error = %q, want save reminder", ctrl.generalSettings.retentionError.Peek())
	}
	if _, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: m.Message.EntityID}); err != nil {
		t.Fatalf("archived entity was deleted despite unsaved enable guard: %v", err)
	}

	// Case 4: Save archive retention ENABLED (7 days) -> RunRetentionNow succeeds and prunes the archived entity.
	ctrl.generalSettings.SaveRetentionSettings()
	tt.Frame()
	if !tt.HasText("事件 + 归档老化清理已开启") || tt.HasText("有未保存更改") {
		t.Fatalf("after saving enabled policy, badge/unsaved state invalid")
	}
	ctrl.generalSettings.RunRetentionNow()
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if ctrl.generalSettings.retentionError.Peek() != "" {
		t.Fatalf("RunRetentionNow after saving failed: %q", ctrl.generalSettings.retentionError.Peek())
	}
	if _, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: m.Message.EntityID}); !domain.IsErrorCode(err, domain.ErrCodeNotFound) {
		t.Fatalf("expected archived entity to be pruned after saving policy, got err=%v", err)
	}
}

func TestR2BatchSelectionBlockedDuringFilterResetAndSearchDebounce(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	var untriagedIDs []string
	for i := 1; i <= 3; i++ {
		m, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-r2",
			ExternalID:  fmt.Sprintf("r2-%d", i),
			Kind:        "note",
			Title:       fmt.Sprintf("R2 Untriaged #%d", i),
			Content:     "untriaged body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("seed r2 %d: %v", i, err)
		}
		untriagedIDs = append(untriagedIDs, m.Message.EntityID)
	}

	archivedQueryStarted := make(chan struct{}, 1)
	releaseArchivedQuery := make(chan struct{})

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		searchDebounceDelay: 200 * time.Millisecond,
		listEntities: func(ctx context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
			if in.TriageStatus != nil && *in.TriageStatus == domain.TriageStatusArchived {
				select {
				case archivedQueryStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseArchivedQuery:
				case <-ctx.Done():
					return domain.EntityListOutput{}, ctx.Err()
				}
			}
			return svc.ListEntities(ctx, in)
		},
	}, 1280, 800)
	ctrl := view.controller()
	waitForInboxIdle(t, tt, view)

	// Enter batch mode while viewing untriaged group (3 items).
	ctrl.ToggleBatchMode()
	tt.Frame()

	// Case A: Switch to empty GroupArchived while its reload is still in flight -> old 3 untriaged items
	// are still transiently displayed, so SelectAll / ToggleBatchSelect / BatchTriage MUST all be blocked!
	ctrl.SelectGroup(GroupArchived)
	select {
	case <-archivedQueryStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for archived query to start")
	}
	tt.Frame()

	ctrl.BatchSelectAllLoaded()
	ctrl.ToggleBatchSelectEntity(untriagedIDs[0], 0)
	ctrl.BatchTriage(domain.TriageStatusDismissed)
	tt.Frame()

	if len(ctrl.batchSelected.Peek()) != 0 {
		t.Fatalf("batchSelected during group switch = %v, want empty", ctrl.batchSelected.Peek())
	}

	// Release the archived query and verify archived list is empty and all 3 untriaged entities are intact.
	close(releaseArchivedQuery)
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if len(ctrl.listState.Peek().entities) != 0 {
		t.Fatalf("archived group entities = %d, want 0", len(ctrl.listState.Peek().entities))
	}
	for _, id := range untriagedIDs {
		got, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: id})
		if err != nil || got.Entity.TriageStatus != domain.TriageStatusUntriaged {
			t.Fatalf("entity %s was unexpectedly mutated during group switch: status=%v err=%v", id, got.Entity.TriageStatus, err)
		}
	}

	// Case B: Switch back to GroupUntriaged, start typing a search query (200ms debounce pending),
	// and immediately attempt SelectAll + BatchTriage -> MUST be blocked with zero DB mutations!
	ctrl.SelectGroup(GroupUntriaged)
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if len(ctrl.listState.Peek().entities) != 3 {
		t.Fatalf("untriaged group entities = %d, want 3", len(ctrl.listState.Peek().entities))
	}

	ctrl.searchInput.Set("完全不存在的搜索词")
	ctrl.OnSearchInputChanged()
	tt.Frame()

	ctrl.BatchSelectAllLoaded()
	ctrl.ToggleBatchSelectEntity(untriagedIDs[0], 0)
	ctrl.BatchTriage(domain.TriageStatusDismissed)
	tt.Frame()

	if len(ctrl.batchSelected.Peek()) != 0 {
		t.Fatalf("batchSelected during search debounce = %v, want empty", ctrl.batchSelected.Peek())
	}

	// Advance debounce timer past 200ms and wait idle -> search results empty, all 3 untriaged entities intact!
	tt.Advance(250 * time.Millisecond)
	waitForInboxIdle(t, tt, view)
	tt.Frame()
	if len(ctrl.listState.Peek().entities) != 0 {
		t.Fatalf("empty-match search entities = %d, want 0", len(ctrl.listState.Peek().entities))
	}
	for _, id := range untriagedIDs {
		got, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: id})
		if err != nil || got.Entity.TriageStatus != domain.TriageStatusUntriaged {
			t.Fatalf("entity %s was unexpectedly mutated during search debounce: status=%v err=%v", id, got.Entity.TriageStatus, err)
		}
	}
}

func TestR4LateEarlierObservationsDiscardedAfterBackgroundGapReset(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	m, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-r4",
		ExternalID:  "r4-entity",
		Kind:        "note",
		Title:       "R4 Gap Race Entity",
		Content:     "head body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	entityID := m.Message.EntityID
	headMsg := m.Message

	makeObs := func(fromSeq, toSeq int64) []domain.EntityObservationSummary {
		out := make([]domain.EntityObservationSummary, 0, fromSeq-toSeq+1)
		for s := fromSeq; s >= toSeq; s-- {
			out = append(out, domain.EntityObservationSummary{
				MessageID:      fmt.Sprintf("r4-obs-%d", s),
				ObservationSeq: s,
				Title:          fmt.Sprintf("Obs #%d", s),
			})
		}
		return out
	}

	var mu sync.Mutex
	headFetchCount := 0
	earlierStarted := make(chan struct{}, 1)
	releaseEarlier := make(chan struct{})

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		getEntity: func(ctx context.Context, in domain.EntityGetInput) (domain.EntityGetOutput, error) {
			if in.EntityID != entityID {
				return svc.GetEntity(ctx, in)
			}
			// Paged request before_seq=11 -> block until background gap reset finishes.
			if in.BeforeObservationSeq != nil && *in.BeforeObservationSeq == 11 {
				select {
				case earlierStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseEarlier:
				case <-ctx.Done():
					return domain.EntityGetOutput{}, ctx.Err()
				}
				return domain.EntityGetOutput{
					Entity:              domain.Entity{ID: entityID, SourceKey: "src-r4", HeadMessageID: headMsg.ID, ObservationSeq: 60},
					HeadMessage:         headMsg,
					Observations:        makeObs(10, 1),
					HasMoreObservations: false,
					NextBeforeSeq:       nil,
				}, nil
			}
			mu.Lock()
			headFetchCount++
			callNum := headFetchCount
			mu.Unlock()
			if callNum == 1 {
				// Initial load: observations 60..11, cursor=11.
				return domain.EntityGetOutput{
					Entity:              domain.Entity{ID: entityID, SourceKey: "src-r4", HeadMessageID: headMsg.ID, ObservationSeq: 60},
					HeadMessage:         headMsg,
					Observations:        makeObs(60, 11),
					HasMoreObservations: true,
					NextBeforeSeq:       domain.Ptr(int64(11)),
				}, nil
			}
			// Background refresh after burst: observations 120..71, cursor=71 (gap: 71 > 60+1).
			return domain.EntityGetOutput{
				Entity:              domain.Entity{ID: entityID, SourceKey: "src-r4", HeadMessageID: headMsg.ID, ObservationSeq: 120},
				HeadMessage:         headMsg,
				Observations:        makeObs(120, 71),
				HasMoreObservations: true,
				NextBeforeSeq:       domain.Ptr(int64(71)),
			}, nil
		},
	}, 1280, 800)
	ctrl := view.controller()
	waitForInboxIdle(t, tt, view)

	// 1. Select entity -> loads 60..11 with nextBeforeSeq=11.
	ctrl.SelectEntity(entityID)
	waitForInboxIdle(t, tt, view)
	det1 := ctrl.detail.Peek()
	if len(det1.observations) != 50 || det1.observations[0].ObservationSeq != 60 || det1.nextBeforeSeq == nil || *det1.nextBeforeSeq != 11 {
		t.Fatalf("initial detail observations invalid: len=%d next=%v", len(det1.observations), det1.nextBeforeSeq)
	}

	// 2. Start LoadEarlierObservations (before_seq=11) and wait until it blocks in flight.
	ctrl.LoadEarlierObservations()
	select {
	case <-earlierStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for LoadEarlierObservations(before_seq=11)")
	}

	// 3. Trigger background refresh returning 120..71 (gap reset -> nextBeforeSeq=71).
	ctrl.scheduleInboxEventBusRefresh()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		d := ctrl.detail.Peek()
		if len(d.observations) > 0 && d.observations[0].ObservationSeq == 120 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	detAfterGap := ctrl.detail.Peek()
	if len(detAfterGap.observations) != 50 || detAfterGap.observations[0].ObservationSeq != 120 || detAfterGap.nextBeforeSeq == nil || *detAfterGap.nextBeforeSeq != 71 {
		t.Fatalf("after gap reset got len=%d top=%d next=%v, want len=50 top=120 next=71",
			len(detAfterGap.observations), detAfterGap.observations[0].ObservationSeq, detAfterGap.nextBeforeSeq)
	}

	// 4. Release the late before_seq=11 (10..1) response and drain all async work.
	close(releaseEarlier)
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	// 5. Late 10..1 response MUST be discarded: observations stay 120..71, cursor stays 71, hasMore=true!
	finalDet := ctrl.detail.Peek()
	if len(finalDet.observations) != 50 {
		t.Fatalf("late before_seq=11 polluted observations: len=%d, want 50 (120..71)", len(finalDet.observations))
	}
	if finalDet.observations[0].ObservationSeq != 120 || finalDet.observations[49].ObservationSeq != 71 {
		t.Fatalf("final observations range = [%d..%d], want [120..71]",
			finalDet.observations[0].ObservationSeq, finalDet.observations[49].ObservationSeq)
	}
	if !finalDet.hasMoreObservations || finalDet.nextBeforeSeq == nil || *finalDet.nextBeforeSeq != 71 {
		t.Fatalf("final pagination cursor = (hasMore=%v, next=%v), want (true, 71)",
			finalDet.hasMoreObservations, finalDet.nextBeforeSeq)
	}
	if ctrl.loadingMoreObs.Peek() {
		t.Fatalf("loadingMoreObs stuck true after gap reset + late response")
	}
}

func TestR5RetentionUIPartialCompletionErrorCopy(t *testing.T) {
	svc := newTestAppService(t, "0.0.1-dev.0")
	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		runRetentionNow: func(ctx context.Context) (domain.RetentionRunSummary, error) {
			return domain.RetentionRunSummary{
				EventsDeleted:     4,
				EntitiesDeleted:   2,
				MessagesDeleted:   5,
				DeliveriesDeleted: 1,
			}, context.Canceled
		},
	}, 1280, 800)
	ctrl := view.controller()
	ctrl.NavigateToSection(SectionGeneral)
	tt.Frame()

	ctrl.generalSettings.RunRetentionNow()
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	errMsg := ctrl.generalSettings.retentionError.Peek()
	if !strings.Contains(errMsg, "部分清理已完成") ||
		!strings.Contains(errMsg, "4 条事件") ||
		!strings.Contains(errMsg, "2 项归档/忽略事项") ||
		!strings.Contains(errMsg, "5 条历史快照") {
		t.Fatalf("partial retention error copy = %q, want partial completion counts", errMsg)
	}
}

func TestR7UIResetsPrunedObservationHistoryFallsBackToHeadAndPreservesDraft(t *testing.T) {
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

	const nonHeadCount = 20004 // total = 20005 observations; 20 micro-batches prune oldest 20000 -> leaves 5 (20005..20001)
	const headSeq = nonHeadCount + 1
	const headBody = "R7 最新 head 正文内容"

	m, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-r7-ui",
		ExternalID:  "r7-ui-head",
		Kind:        "note",
		Title:       "R7 超大归档事项",
		Content:     headBody,
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	entityID := m.Message.EntityID
	headMsgID := m.Message.ID
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         entityID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("TriageEntity archived: %v", err)
	}

	// Bulk-seed 20,004 non-head historical observations (seq 1..20004) with head at seq 20005.
	oldTS := domain.FormatUTC(base)
	var targetPrunedHistID string
	raw, err := sql.Open("sqlite", svc.Paths().DBPath)
	if err != nil {
		t.Fatalf("sql.Open app db: %v", err)
	}
	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		_ = raw.Close()
		t.Fatalf("begin seed tx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE messages SET observation_seq = ? WHERE id = ?", headSeq, headMsgID); err != nil {
		_ = tx.Rollback()
		_ = raw.Close()
		t.Fatalf("update head observation_seq: %v", err)
	}
	stmt, err := tx.PrepareContext(
		ctx,
		`INSERT INTO messages (
			id, entity_id, source_id, external_id, kind, title, content, content_type,
			received_at, read_status, triage_status, triage_revision, labels_json,
			observation_seq, change, metadata_json
		) VALUES (?, ?, 'src-r7-ui', ?, 'note', ?, ?, 'plain', ?, 'read', 'archived', 1, '[]', ?, 'updated', '{}')`,
	)
	if err != nil {
		_ = tx.Rollback()
		_ = raw.Close()
		t.Fatalf("prepare hist insert: %v", err)
	}
	for seq := 1; seq <= nonHeadCount; seq++ {
		id := fmt.Sprintf("r7-ui-hist-%06d", seq)
		ext := fmt.Sprintf("r7-ui-ext-%06d", seq)
		if seq == 19990 {
			targetPrunedHistID = id
		}
		if _, err := stmt.ExecContext(ctx, id, entityID, ext, fmt.Sprintf("历史快照 #%d", seq), fmt.Sprintf("历史正文 #%d", seq), oldTS, seq); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			_ = raw.Close()
			t.Fatalf("insert hist %d: %v", seq, err)
		}
	}
	_ = stmt.Close()
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE entities SET observation_seq = ?, last_activity_at = ?, updated_at = ?, triaged_at = ? WHERE id = ?`,
		headSeq, oldTS, oldTS, oldTS, entityID,
	); err != nil {
		_ = tx.Rollback()
		_ = raw.Close()
		t.Fatalf("update entity timestamps: %v", err)
	}
	if err := tx.Commit(); err != nil {
		_ = raw.Close()
		t.Fatalf("commit seed tx: %v", err)
	}
	_ = raw.Close()

	settings := domain.DefaultRetentionSettings()
	settings.EntityArchiveRetentionEnabled = true
	settings.EntityArchiveRetentionDays = 7
	if _, err := svc.UpdateRetentionSettings(ctx, settings); err != nil {
		t.Fatalf("UpdateRetentionSettings: %v", err)
	}
	clk.Set(base.Add(30 * 24 * time.Hour))

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
	ctrl := view.controller()
	ctrl.SelectGroup(GroupArchived)
	waitForInboxIdle(t, tt, view)

	// Select the oversized archived entity and page earlier observations (now 20 loaded: 20005..19986).
	ctrl.SelectEntity(entityID)
	waitForInboxIdle(t, tt, view)
	ctrl.LoadEarlierObservations()
	waitForInboxIdle(t, tt, view)
	detBefore := ctrl.detail.Peek()
	if len(detBefore.observations) != 20 || !detBefore.hasMoreObservations {
		t.Fatalf("before retention got len=%d hasMore=%v, want 20 true", len(detBefore.observations), detBefore.hasMoreObservations)
	}

	// View historical observation #19990 (which WILL be deleted by the 20-batch retention trim)
	// and write an unsaved local triage draft.
	ctrl.SelectObservation(targetPrunedHistID)
	waitForInboxIdle(t, tt, view)
	if ctrl.selectedMessageID.Peek() != targetPrunedHistID || !ctrl.detail.Peek().IsViewingHistorical() {
		t.Fatalf("expected viewing historical %q, got selected=%q", targetPrunedHistID, ctrl.selectedMessageID.Peek())
	}

	const unsavedSummary = "本地未保存草稿摘要必须保留"
	ctrl.editorSummary.Set(unsavedSummary)
	ctrl.OnSummaryInputChanged()
	tt.Frame()
	if !ctrl.editorDirty.Peek() {
		t.Fatalf("expected editorDirty=true before retention")
	}

	// Run retention: hits 20-batch cap with EntitiesDeleted=0 && MessagesDeleted=20000 (deletes obs 1..20000).
	summary, err := svc.RunRetentionNow(ctx)
	if err != nil {
		t.Fatalf("RunRetentionNow: %v", err)
	}
	if summary.EntitiesDeleted != 0 || summary.MessagesDeleted != 20000 || !summary.ReachedBatchCap {
		t.Fatalf("retention summary = %+v, want EntitiesDeleted=0 MessagesDeleted=20000 ReachedBatchCap=true", summary)
	}

	// Wait for OnRetentionPruned -> UI single-flight refresh to finish.
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	// 1. Deleted historical observation MUST safely fall back to head snapshot.
	detAfter := ctrl.detail.Peek()
	if !detAfter.loaded || detAfter.entity.ID != entityID {
		t.Fatalf("detail unexpectedly lost entity after non-head trim: loaded=%v id=%q", detAfter.loaded, detAfter.entity.ID)
	}
	if ctrl.selectedMessageID.Peek() != headMsgID || detAfter.viewingMessage.ID != headMsgID || detAfter.IsViewingHistorical() {
		t.Fatalf("deleted historical snapshot did not fall back to head: selected=%q viewing=%q head=%q",
			ctrl.selectedMessageID.Peek(), detAfter.viewingMessage.ID, headMsgID)
	}
	if ctrl.bodyContent.Peek() != headBody {
		t.Fatalf("bodyContent = %q, want head body %q", ctrl.bodyContent.Peek(), headBody)
	}

	// 2. Timeline observations & hasMoreObservations MUST match DB exactly (5 observations 20005..20001, hasMore=false, nextBefore=nil).
	if len(detAfter.observations) != 5 {
		t.Fatalf("timeline retained deleted observations: len=%d, want 5", len(detAfter.observations))
	}
	if detAfter.observations[0].ObservationSeq != 20005 || detAfter.observations[4].ObservationSeq != 20001 {
		t.Fatalf("timeline range = [%d..%d], want [20005..20001]",
			detAfter.observations[0].ObservationSeq, detAfter.observations[4].ObservationSeq)
	}
	if detAfter.hasMoreObservations || detAfter.nextBeforeSeq != nil {
		t.Fatalf("pagination cursor = (hasMore=%v, next=%v), want (false, nil)",
			detAfter.hasMoreObservations, detAfter.nextBeforeSeq)
	}

	// 3. Unsaved local triage draft MUST be preserved intact.
	if !ctrl.editorDirty.Peek() || ctrl.editorSummary.Peek() != unsavedSummary {
		t.Fatalf("unsaved draft lost after head fallback: dirty=%v summary=%q",
			ctrl.editorDirty.Peek(), ctrl.editorSummary.Peek())
	}
	if d := ctrl.drafts[entityID]; d == nil || d.SummaryText != unsavedSummary {
		t.Fatalf("draft map entry corrupted: %+v", d)
	}
}
