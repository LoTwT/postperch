package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	mygoui "github.com/egoist/mygo/ui"
)

func TestPRB3AsyncSingleFlightMaxConcurrencyOneAndOutOfOrderGenDiscard(t *testing.T) {
	ctx := context.Background()

	t.Run("single_flight_covers_background_query_and_post_lifecycle", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-sf",
			ExternalID:  "sf-init",
			Kind:        "article",
			Title:       "Single-Flight Initial",
			Content:     "Init body",
			ContentType: domain.ContentTypePlain,
		}); err != nil {
			t.Fatalf("CreateMessage init: %v", err)
		}

		var (
			gateActive    atomic.Bool
			inFlightNow   atomic.Int32
			maxConcurrent atomic.Int32
			listCalls     atomic.Int32
			enteredFirst  = make(chan struct{}, 1)
			releaseFirst  = make(chan struct{})
			firstBlocked  atomic.Bool
		)

		opts := MainViewOptions{
			listEntities: func(callCtx context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
				if gateActive.Load() {
					cur := inFlightNow.Add(1)
					for {
						prev := maxConcurrent.Load()
						if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer inFlightNow.Add(-1)
					listCalls.Add(1)
					if firstBlocked.CompareAndSwap(false, true) {
						enteredFirst <- struct{}{}
						select {
						case <-releaseFirst:
						case <-callCtx.Done():
							return domain.EntityListOutput{}, callCtx.Err()
						}
					}
				}
				return svc.ListEntities(callCtx, in)
			},
		}

		tt, view := mountObservableMainView(t, svc, opts, 1280, 800)

		// Trigger first burst of 5 events -> starts single-flight goroutine #1 and blocks inside SQLite query.
		gateActive.Store(true)
		for i := 1; i <= 5; i++ {
			if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
				SourceID:    "src-sf",
				ExternalID:  fmt.Sprintf("sf-b1-%d", i),
				Kind:        "article",
				Title:       fmt.Sprintf("Burst One %02d", i),
				Content:     "b1",
				ContentType: domain.ContentTypePlain,
			}); err != nil {
				t.Fatalf("CreateMessage b1 %d: %v", i, err)
			}
		}

		// Kick off UI thread so startSingleFlightInboxRefresh spawns the single background goroutine.
		tt.Frame()
		select {
		case <-enteredFirst:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for first single-flight query to enter")
		}

		// While goroutine #1 is STILL IN FLIGHT, fire 10 more events!
		// None of them may spawn a concurrent goroutine; they must coalesce into inboxReloadQueued=true.
		for i := 1; i <= 10; i++ {
			if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
				SourceID:    "src-sf",
				ExternalID:  fmt.Sprintf("sf-b2-%d", i),
				Kind:        "article",
				Title:       fmt.Sprintf("Burst Two %02d", i),
				Content:     "b2",
				ContentType: domain.ContentTypePlain,
			}); err != nil {
				t.Fatalf("CreateMessage b2 %d: %v", i, err)
			}
		}
		tt.Frame() // Pump frame while goroutine #1 is blocked -> still MUST NOT start goroutine #2!

		if got := maxConcurrent.Load(); got != 1 {
			t.Fatalf("single-flight violated: max concurrent ListEntities = %d, want 1", got)
		}
		if got := listCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 in-flight ListEntities call while blocked, got %d", got)
		}

		// Release goroutine #1 -> it commits on UI thread, then runs exactly ONE coalesced follow-up pass.
		close(releaseFirst)
		waitForInboxIdle(t, tt, view)

		if got := maxConcurrent.Load(); got != 1 {
			t.Fatalf("single-flight violated after release: max concurrent ListEntities = %d, want 1", got)
		}
		if got := listCalls.Load(); got != 2 {
			t.Fatalf("expected exactly 2 single-flight ListEntities passes for 15 burst events, got %d", got)
		}
		for _, want := range []string{"Burst One 01", "Burst Two 01", "Burst Two 10"} {
			if !tt.HasText(want) {
				t.Fatalf("missing final item %q after coalesced single-flight", want)
			}
		}
		assertReactiveHygiene(t, tt)
	})

	t.Run("listReqGen_and_detailReqGen_discard_out_of_order_stale_responses", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		mTriaged, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-gen",
			ExternalID:  "gen-triaged",
			Kind:        "article",
			Title:       "Stale Group Triaged Item",
			Content:     "Triaged body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage triaged: %v", err)
		}
		if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
			EntityID:         mTriaged.Message.EntityID,
			TriageStatus:     domain.TriageStatusTriaged,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
		}); err != nil {
			t.Fatalf("TriageEntity triaged: %v", err)
		}

		mArchived, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-gen",
			ExternalID:  "gen-archived",
			Kind:        "article",
			Title:       "Fresh Group Archived Item",
			Content:     "Archived body",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage archived: %v", err)
		}
		if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
			EntityID:         mArchived.Message.EntityID,
			TriageStatus:     domain.TriageStatusArchived,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
		}); err != nil {
			t.Fatalf("TriageEntity archived: %v", err)
		}

		mA, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-gen",
			ExternalID:  "gen-a",
			Kind:        "article",
			Title:       "Slow Detail Entity A",
			Content:     "STALE_DETAIL_BODY_A",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage A: %v", err)
		}
		mB, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-gen",
			ExternalID:  "gen-b",
			Kind:        "article",
			Title:       "Fast Detail Entity B",
			Content:     "FRESH_DETAIL_BODY_B",
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage B: %v", err)
		}

		slowListStarted := make(chan struct{}, 1)
		releaseSlowList := make(chan struct{})
		slowDetailStarted := make(chan struct{}, 1)
		releaseSlowDetail := make(chan struct{})

		opts := MainViewOptions{
			listEntities: func(callCtx context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
				if in.TriageStatus != nil && *in.TriageStatus == domain.TriageStatusTriaged {
					// Intentionally ignore callCtx cancellation to simulate a response arriving late out-of-order!
					out, err := svc.ListEntities(context.Background(), in)
					select {
					case slowListStarted <- struct{}{}:
					default:
					}
					<-releaseSlowList
					return out, err
				}
				return svc.ListEntities(callCtx, in)
			},
			getEntity: func(callCtx context.Context, in domain.EntityGetInput) (domain.EntityGetOutput, error) {
				if in.EntityID == mA.Message.EntityID {
					out, err := svc.GetEntity(context.Background(), in)
					select {
					case slowDetailStarted <- struct{}{}:
					default:
					}
					<-releaseSlowDetail
					return out, err
				}
				return svc.GetEntity(callCtx, in)
			},
		}

		tt, view := mountObservableMainView(t, svc, opts, 1280, 800)

		// 1. Test detailReqGen out-of-order discard: click slow Entity A, then click fast Entity B.
		if err := tt.Click("entity-row-" + mA.Message.EntityID); err != nil {
			t.Fatalf("click slow Entity A: %v", err)
		}
		select {
		case <-slowDetailStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for slow Entity A detail fetch")
		}
		if err := tt.Click("entity-row-" + mB.Message.EntityID); err != nil {
			t.Fatalf("click fast Entity B: %v", err)
		}
		// Release slow Entity A AFTER Entity B was clicked; wait until all async ops finish.
		close(releaseSlowDetail)
		waitForInboxIdle(t, tt, view)

		if !tt.HasText("FRESH_DETAIL_BODY_B") {
			t.Fatalf("expected fast Entity B body to win, got texts: %v", tt.Texts())
		}
		if tt.HasText("STALE_DETAIL_BODY_A") {
			t.Fatalf("detailReqGen failed: stale Entity A detail overwrote newer Entity B")
		}

		// 2. Test listReqGen out-of-order discard: click slow 跟进中, then click fast 已归档.
		if err := tt.Click("nav-跟进中"); err != nil {
			t.Fatalf("click nav-跟进中: %v", err)
		}
		select {
		case <-slowListStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for slow 跟进中 list fetch")
		}
		if err := tt.Click("nav-已归档"); err != nil {
			t.Fatalf("click nav-已归档: %v", err)
		}
		close(releaseSlowList)
		waitForInboxIdle(t, tt, view)

		if !tt.HasText("Fresh Group Archived Item") {
			t.Fatalf("expected 已归档 group item to win, got texts: %v", tt.Texts())
		}
		if tt.HasText("Stale Group Triaged Item") {
			t.Fatalf("listReqGen failed: stale 跟进中 list response overwrote newer 已归档 list")
		}
		assertReactiveHygiene(t, tt)
	})

	t.Run("destroy_cancels_in_flight_context_cleanly", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-cancel",
			ExternalID:  "c-1",
			Kind:        "article",
			Title:       "Cancel Target",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		}); err != nil {
			t.Fatalf("CreateMessage: %v", err)
		}

		var (
			blockNext  atomic.Bool
			startedCh  = make(chan struct{}, 1)
			canceledCh = make(chan struct{}, 1)
		)
		view := newInboxViewHandle()
		mounted := mygoui.NewSignal(true)
		opts := MainViewOptions{
			viewHandle: view,
			listEntities: func(callCtx context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
				if blockNext.Load() {
					select {
					case startedCh <- struct{}{}:
					default:
					}
					<-callCtx.Done()
					select {
					case canceledCh <- struct{}{}:
					default:
					}
					return domain.EntityListOutput{}, callCtx.Err()
				}
				return svc.ListEntities(callCtx, in)
			},
		}

		tt := mygoui.NewTester(func() {
			mygoui.Show(mounted.Get, NewMainViewWithOptions(svc, opts))
		}, 1280, 800)
		waitForInboxIdle(t, tt, view)

		blockNext.Store(true)
		if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-cancel",
			ExternalID:  "c-2",
			Kind:        "article",
			Title:       "Trigger In-Flight",
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		}); err != nil {
			t.Fatalf("CreateMessage trigger: %v", err)
		}
		tt.Frame()
		select {
		case <-startedCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for in-flight query to start")
		}

		// Unmount view -> Close() must immediately cancel bgCtx so the in-flight query exits cleanly.
		mounted.Set(false)
		tt.Frame()
		select {
		case <-canceledCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected in-flight list query context to be cancelled on view destroy")
		}
	})
}

func TestPRB3MultiObservationEntityCardTimelineDualSelectionStaleNoticeAndHistoricalDispatch(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	// Install a real Source plugin (readable display_name) and a Target plugin for historical dispatch verification.
	sourceArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	srcPrev, err := svc.PreviewPlugin(sourceArtifact, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(canary-source): %v", err)
	}
	if _, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "inst-gh-00112233",
		DisplayName:            "GitHub · PostPerch 公开仓",
		ArtifactPath:           srcPrev.ArtifactPath,
		ExpectedArtifactSHA256: srcPrev.ArtifactSHA256,
		ExpectedManifestHash:   srcPrev.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:49301/feed.json"},
		Enabled:                domain.Ptr(false),
	}); err != nil {
		t.Fatalf("InstallPlugin source: %v", err)
	}

	targetArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	tgtPrev, err := svc.PreviewPlugin(targetArtifact, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(canary-target): %v", err)
	}
	if _, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "inst-tgt-00112233",
		DisplayName:            "团队通知 Webhook",
		ArtifactPath:           tgtPrev.ArtifactPath,
		ExpectedArtifactSHA256: tgtPrev.ArtifactSHA256,
		ExpectedManifestHash:   tgtPrev.ManifestHash,
		Config:                 map[string]any{"webhook_url": "http://127.0.0.1:49302/hook"},
		Enabled:                domain.Ptr(false),
		TargetID:               "team-webhook",
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      3,
	}); err != nil {
		t.Fatalf("InstallPlugin target: %v", err)
	}

	// 1. Seed a 12-observation entity to test timeline pagination (default 10 + LoadEarlierObservations),
	//    dual selection, historical snapshot dispatch, NavigateToMessage, and BaseObservationSeq notice.
	issueURL := "https://github.com/LoTwT/PostPerch/issues/42"
	var obsMsgIDs []string
	var mainEntityID string
	changes := []struct {
		change domain.ObservationChange
		state  string
		title  string
		body   string
	}{
		{domain.ObservationChangeCreated, "open", "Issue #42：首次提交观察", "OBS_1_IMMUTABLE_SNAPSHOT_BODY"},
		{domain.ObservationChangeUpdate, "open", "Issue #42：补充复现步骤", "OBS_2_IMMUTABLE_SNAPSHOT_BODY"},
		{domain.ObservationChangeLifecycleOther, "open", "Issue #42：状态标签变动", "OBS_3_BODY"},
		{domain.ObservationChangeUpdate, "open", "Issue #42：讨论方案 A", "OBS_4_BODY"},
		{domain.ObservationChangeUpdate, "open", "Issue #42：讨论方案 B", "OBS_5_BODY"},
		{domain.ObservationChangeTerminal, "closed", "Issue #42：上游首次关闭", "OBS_6_BODY"},
		{domain.ObservationChangeRevive, "open", "Issue #42：发现回归重新打开", "OBS_7_BODY"},
		{domain.ObservationChangeUpdate, "open", "Issue #42：补充诊断日志", "OBS_8_BODY"},
		{domain.ObservationChangeUpdate, "open", "Issue #42：确认根因", "OBS_9_BODY"},
		{domain.ObservationChangeLifecycleOther, "draft", "Issue #42：关联草稿修复 PR", "OBS_10_BODY"},
		{domain.ObservationChangeUpdate, "open", "Issue #42：修复进入评审", "OBS_11_BODY"},
		{domain.ObservationChangeRevive, "open", "Issue #42：最新开放观测 #12", "OBS_12_LATEST_HEAD_BODY"},
	}
	for i, step := range changes {
		out, oErr := svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-gh-00112233",
			EntityKey:     "github:99:issue:42",
			ObservedState: step.state,
			ObservedHash:  fmt.Sprintf("hash-%d", i+1),
			Emit: &domain.EntityObserveEmit{
				ExternalID:  fmt.Sprintf("gh:99:42:%d", i+1),
				Change:      step.change,
				Kind:        "github.issue",
				Title:       step.title,
				Content:     step.body,
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: &issueURL,
			},
		})
		if oErr != nil {
			t.Fatalf("ObserveEntity step %d: %v", i+1, oErr)
		}
		mainEntityID = out.Entity.ID
		obsMsgIDs = append(obsMsgIDs, out.Message.ID)
	}

	// 2. Seed a triaged entity whose upstream is closed -> card must highlight "上游已结束"!
	triagedClosed, err := svc.ObserveEntity(ctx, domain.EntityObserveInput{
		SourceKey:     "inst-gh-00112233",
		EntityKey:     "github:99:pr:77",
		ObservedState: "open",
		ObservedHash:  "pr77-1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "gh:99:pr:77:1",
			Change:      domain.ObservationChangeCreated,
			Kind:        "github.pull_request",
			Title:       "PR #77：跟进中但上游已合并",
			Content:     "Initial PR body",
			ContentType: domain.ContentTypePlain,
		},
	})
	if err != nil {
		t.Fatalf("ObserveEntity pr77 #1: %v", err)
	}
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         triagedClosed.Entity.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("TriageEntity pr77: %v", err)
	}
	if _, err := svc.ObserveEntity(ctx, domain.EntityObserveInput{
		SourceKey:     "inst-gh-00112233",
		EntityKey:     "github:99:pr:77",
		ObservedState: "merged",
		ObservedHash:  "pr77-2",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "gh:99:pr:77:2",
			Change:      domain.ObservationChangeTerminal,
			Kind:        "github.pull_request",
			Title:       "PR #77：跟进中但上游已合并",
			Content:     "Merged upstream",
			ContentType: domain.ContentTypePlain,
		},
	}); err != nil {
		t.Fatalf("ObserveEntity pr77 #2: %v", err)
	}

	// Mount at 1280x800.
	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)

	// Verify middle entity card shows readable source display_name, observation count, and observed_state (never raw UUID).
	for _, want := range []string{"GitHub · PostPerch 公开仓", "12 条观测", "开放中", "Issue #42：最新开放观测 #12"} {
		if !tt.HasText(want) {
			t.Fatalf("entity card missing %q; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("inst-gh-00112233") {
		t.Fatalf("UI leaked raw source_key/instance_id 'inst-gh-00112233'")
	}

	// Check "跟进中" group highlights "上游已结束" + "已合并" + "2 条观测"!
	if err := tt.Click("nav-跟进中"); err != nil {
		t.Fatalf("click nav-跟进中: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	for _, want := range []string{"PR #77：跟进中但上游已合并", "上游已结束", "已合并", "2 条观测"} {
		if !tt.HasText(want) {
			t.Fatalf("triaged terminal card missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Switch back to 待分拣 and select Issue #42.
	if err := tt.Click("nav-待分拣"); err != nil {
		t.Fatalf("click nav-待分拣: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if err := tt.Click("entity-row-" + mainEntityID); err != nil {
		t.Fatalf("select Issue #42: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// Verify latest observation #12 is shown and timeline shows bounded 10 entries + "加载更早观测".
	for _, want := range []string{"OBS_12_LATEST_HEAD_BODY", "观测时间线", "共 12 条（已载入 10 条）", "加载更早观测", "重新打开", "快照 #12"} {
		if !tt.HasText(want) {
			t.Fatalf("detail missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Click "加载更早观测" -> loads observations #2 and #1!
	if err := tt.Click("加载更早观测"); err != nil {
		t.Fatalf("click 加载更早观测: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if !tt.HasText("共 12 条（已载入 12 条）") {
		t.Fatalf("expected 12 loaded observations after paging earlier, got texts: %v", tt.Texts())
	}

	// Scroll timeline to bottom and click historical observation #1!
	scrollAreaDown(t, tt, "observation-timeline-scroll", 600)
	tt.Frame()
	if err := tt.Click("obs-row-" + obsMsgIDs[0]); err != nil {
		t.Fatalf("click historical observation #1: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// Verify dual selection: viewing immutable #1 snapshot with historical banner & dispatch badge "历史快照 #1".
	for _, want := range []string{"OBS_1_IMMUTABLE_SNAPSHOT_BODY", "正在查看历史观测快照 #1", "返回最新观测", "历史快照 #1"} {
		if !tt.HasText(want) {
			t.Fatalf("historical snapshot view missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Dispatch while viewing historical snapshot #1 -> Delivery MUST reference obsMsgIDs[0] (NOT head #12)!
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("dispatch historical snapshot #1: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	delsHist, err := svc.ListDeliveries(ctx, domain.DeliveryListInput{MessageID: domain.Ptr(obsMsgIDs[0])})
	if err != nil || len(delsHist.Deliveries) != 1 {
		t.Fatalf("expected 1 delivery targeting historical observation #1 (%s), got %d (err=%v)", obsMsgIDs[0], len(delsHist.Deliveries), err)
	}
	histDeliveryID := delsHist.Deliveries[0].ID

	// Return to latest observation #12 -> dispatch targets obsMsgIDs[11]!
	if err := tt.Click("返回最新观测"); err != nil {
		t.Fatalf("click 返回最新观测: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if !tt.HasText("OBS_12_LATEST_HEAD_BODY") {
		t.Fatalf("expected latest head #12 body after returning")
	}
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("dispatch latest head #12: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	delsHead, err := svc.ListDeliveries(ctx, domain.DeliveryListInput{MessageID: domain.Ptr(obsMsgIDs[11])})
	if err != nil || len(delsHead.Deliveries) != 1 {
		t.Fatalf("expected 1 delivery targeting head observation #12 (%s), got %d (err=%v)", obsMsgIDs[11], len(delsHead.Deliveries), err)
	}

	// NavigateToMessage from Deliveries view for histDeliveryID -> MUST jump precisely to historical snapshot #1!
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()
	if err := tt.Click("状态筛选-all"); err != nil {
		t.Fatalf("click 状态筛选-all: %v", err)
	}
	tt.Frame()
	if err := tt.Click("delivery-row-" + histDeliveryID); err != nil {
		t.Fatalf("select historical delivery row: %v", err)
	}
	tt.Frame()
	if err := tt.Click("查看原消息"); err != nil {
		t.Fatalf("click 查看原消息 from historical delivery: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if !tt.HasText("OBS_1_IMMUTABLE_SNAPSHOT_BODY") || !tt.HasText("正在查看历史观测快照 #1") {
		t.Fatalf("NavigateToMessage failed to open exact historical observation #1; texts=%v", tt.Texts())
	}

	// Return to latest #12, start editing a draft summary, then ingest observation #13 -> verify BaseObservationSeq soft notice!
	if err := tt.Click("返回最新观测"); err != nil {
		t.Fatalf("return to #12: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if err := tt.Click("分拣摘要输入"); err != nil {
		t.Fatalf("focus summary: %v", err)
	}
	tt.Type("我的未保存草稿备注")

	if _, err := svc.ObserveEntity(ctx, domain.EntityObserveInput{
		SourceKey:     "inst-gh-00112233",
		EntityKey:     "github:99:issue:42",
		ObservedState: "open",
		ObservedHash:  "hash-13",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "gh:99:42:13",
			Change:      domain.ObservationChangeUpdate,
			Kind:        "github.issue",
			Title:       "Issue #42：编辑期间到达的新观测 #13",
			Content:     "OBS_13_NEWEST_BODY",
			ContentType: domain.ContentTypeMarkdown,
			OriginalURL: &issueURL,
		},
	}); err != nil {
		t.Fatalf("ObserveEntity #13: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// Soft notice appears and local draft is untouched!
	if _, ok := tt.Find("stale-observation-banner"); !ok {
		t.Fatalf("expected stale-observation-banner when #13 arrived while editing draft based on #12")
	}
	if !tt.HasText("该事项已有新观测（#13），当前编辑基于快照 #12") {
		t.Fatalf("expected BaseObservationSeq soft notice copy, got texts: %v", tt.Texts())
	}

	// Clicking "保存分拣" BEFORE switching to #13 hits stale_observation cleanly without losing the draft!
	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("click 保存分拣 on stale seq: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if err := tt.Focus("分拣摘要输入"); err != nil {
		t.Fatalf("refocus summary after stale_observation: %v", err)
	}
	if tt.TextInputState().Text != "我的未保存草稿备注" {
		t.Fatalf("stale_observation destroyed unsaved draft: got %q", tt.TextInputState().Text)
	}

	// Click "切换至最新快照" -> adopts #13 while keeping draft -> "保存分拣" now succeeds!
	if err := tt.Click("切换至最新快照"); err != nil {
		t.Fatalf("click 切换至最新快照: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if !tt.HasText("OBS_13_NEWEST_BODY") {
		t.Fatalf("expected body switched to #13 after 切换至最新快照")
	}
	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("click 保存分拣 after adopting #13: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	savedEnt, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: mainEntityID})
	if err != nil {
		t.Fatalf("GetEntity after save: %v", err)
	}
	if stringPtrValue(savedEnt.Entity.Summary) != "我的未保存草稿备注" {
		t.Fatalf("expected saved summary '我的未保存草稿备注', got %q", stringPtrValue(savedEnt.Entity.Summary))
	}

	// Strict 900x600 narrow window layout verification with multi-observation timeline + URL + dispatch + triage!
	tt.Resize(900, 600)
	tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
	tt.Frame()

	headerRect, okH := tt.Find("detail-header")
	timelineRect, okTL := tt.Find("observation-timeline")
	bodyRect, okB := tt.Find("message-body-scroll")
	triageRect, okT := tt.Find("triage-editor-panel")
	if !okH || !okTL || !okB || !okT {
		t.Fatalf("900x600 missing detail sections: header=%v timeline=%v body=%v triage=%v", okH, okTL, okB, okT)
	}
	if timelineRect.H < 40 || timelineRect.H > 110 {
		t.Fatalf("900x600 observation-timeline height out of compact budget: %+v", timelineRect)
	}
	if bodyRect.H < 120 {
		t.Fatalf("900x600 body height crushed below 120px with timeline open: body=%+v header=%+v timeline=%+v triage=%+v",
			bodyRect, headerRect, timelineRect, triageRect)
	}
	if timelineRect.Y < headerRect.Y+headerRect.H-0.5 {
		t.Fatalf("900x600 timeline overlaps header: header=%+v timeline=%+v", headerRect, timelineRect)
	}
	if bodyRect.Y < timelineRect.Y+timelineRect.H-0.5 {
		t.Fatalf("900x600 body overlaps timeline: timeline=%+v body=%+v", timelineRect, bodyRect)
	}
	if bodyRect.Y+bodyRect.H > triageRect.Y+0.5 {
		t.Fatalf("900x600 body overlaps triage panel: body=%+v triage=%+v", bodyRect, triageRect)
	}
	if triageRect.Y+triageRect.H > 600.5 {
		t.Fatalf("900x600 triage panel overflows 600px bottom edge: triage=%+v", triageRect)
	}
	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)
}

func TestPRB3SourcesDisplayNameUnifiedAcrossActiveAndTombstoned(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	sourceArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	preview, err := svc.PreviewPlugin(sourceArtifact, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	rawUUID := "inst-uuid-8f42c19a-9b0d"
	if _, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             rawUUID,
		DisplayName:            "团队核心动态订阅",
		ArtifactPath:           preview.ArtifactPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:49311/feed.json"},
		Enabled:                domain.Ptr(true),
	}); err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	obsOut, err := svc.ObserveEntity(ctx, domain.EntityObserveInput{
		SourceKey:     rawUUID,
		EntityKey:     "item:unified-name-1",
		ObservedState: "open",
		ObservedHash:  "h1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "ext-unified-1",
			Change:      domain.ObservationChangeCreated,
			Kind:        "article",
			Title:       "统一来源显示名测试条目",
			Content:     "Body content",
			ContentType: domain.ContentTypePlain,
		},
	})
	if err != nil {
		t.Fatalf("ObserveEntity: %v", err)
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)

	// 1. Active source: sidebar, entity card, active source filter chip, and detail header ALL show DisplayName (never raw UUID).
	if err := tt.Click("nav-团队核心动态订阅"); err != nil {
		t.Fatalf("click quick source display name: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if err := tt.Click("entity-row-" + obsOut.Entity.ID); err != nil {
		t.Fatalf("select entity: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	if !tt.HasText("来源：团队核心动态订阅") {
		t.Fatalf("expected active source filter chip with DisplayName, got texts: %v", tt.Texts())
	}
	if !tt.HasExactText("团队核心动态订阅") {
		t.Fatalf("expected readable DisplayName in card/detail, got texts: %v", tt.Texts())
	}
	if tt.HasText(rawUUID) {
		t.Fatalf("active source leaked raw UUID %q in UI", rawUUID)
	}

	// 2. Uninstall plugin -> source becomes tombstoned, yet UI STILL displays original DisplayName + uninstalled status hint (never raw UUID)!
	if err := svc.UninstallPlugin(ctx, rawUUID); err != nil {
		t.Fatalf("UninstallPlugin: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	if !tt.HasText("团队核心动态订阅") {
		t.Fatalf("tombstoned source lost readable DisplayName, got texts: %v", tt.Texts())
	}
	if !tt.HasText("已卸载") {
		t.Fatalf("expected tombstoned source status hint '已卸载', got texts: %v", tt.Texts())
	}
	if tt.HasText(rawUUID) {
		t.Fatalf("tombstoned source fell back to raw UUID %q in UI", rawUUID)
	}
	assertReactiveHygiene(t, tt)
}

func TestPRB3ReinstallSourceRestoreDialogAndAutoArchiveToggle(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	sourceArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	preview, err := svc.PreviewPlugin(sourceArtifact, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}

	// Seed an unknown plugin_id="" orphan source via CreateMessage -> MUST be excluded from restorable tombstones.
	if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "orphan-unknown-source",
		ExternalID:  "orphan-1",
		Kind:        "article",
		Title:       "Orphan Message",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("CreateMessage orphan: %v", err)
	}

	// Install Source plugin v1, observe an entity, then uninstall it so its source becomes restorable tombstoned.
	v1Inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "canary-hist-source-1",
		DisplayName:            "我的 Canary 历史订阅",
		ArtifactPath:           preview.ArtifactPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:49321/feed.json"},
		Enabled:                domain.Ptr(false),
	})
	if err != nil {
		t.Fatalf("InstallPlugin v1: %v", err)
	}
	if _, err := svc.ObserveEntity(ctx, domain.EntityObserveInput{
		SourceKey:     v1Inst.InstanceID,
		EntityKey:     "canary:item:1",
		ObservedState: "open",
		ObservedHash:  "h1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "canary:ext:1",
			Change:      domain.ObservationChangeCreated,
			Kind:        "article",
			Title:       "历史来源既有实体",
			Content:     "Existing entity before uninstall",
			ContentType: domain.ContentTypePlain,
		},
	}); err != nil {
		t.Fatalf("ObserveEntity v1: %v", err)
	}
	if err := svc.UninstallPlugin(ctx, v1Inst.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin v1: %v", err)
	}

	// Mount Desktop UI and open Plugins -> pick the same Source plugin artifact to trigger Restore Source choice dialog!
	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		PickPluginFile: func() (string, error) {
			return sourceArtifact, nil
		},
	}, 1280, 800)

	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if err := tt.Click("选择本地插件文件"); err != nil {
		t.Fatalf("click 选择本地插件文件: %v", err)
	}
	tt.Frame()

	// Verify restore choice section exists, defaults to "new", and excludes unknown orphan source.
	if _, ok := tt.Find("review-source-restore-section"); !ok {
		t.Fatalf("expected review-source-restore-section in Source reinstall dialog")
	}
	if !tt.HasText("新建独立来源（默认）") || !tt.HasText("恢复历史来源") {
		t.Fatalf("missing explicit new/restore choice buttons, got texts: %v", tt.Texts())
	}

	// Scroll to and click "恢复历史来源" -> verify tombstone picker & both mandatory notices!
	scrollAreaDown(t, tt, "plugin-review-scroll", 260)
	tt.Frame()
	if err := tt.Click("restore-mode-restore"); err != nil {
		t.Fatalf("click restore-mode-restore: %v", err)
	}
	tt.Frame()
	scrollAreaDown(t, tt, "plugin-review-scroll", 160)
	tt.Frame()

	dialogTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"我的 Canary 历史订阅",
		"新制品将接入该历史来源的既有观测与分拣记录，绝不继承旧授权或旧凭据",
		"恢复后首扫仍受回看窗口与首扫上限约束，停机超过回看窗口的极旧状态变更不自动回溯",
	} {
		if !strings.Contains(dialogTexts, want) {
			t.Fatalf("restore source dialog missing %q;\ntexts:\n%s", want, dialogTexts)
		}
	}
	if _, foundOrphan := tt.Find("restore-source-opt-orphan-unknown-source"); foundOrphan {
		t.Fatalf("restore dialog must exclude unknown plugin_id='' orphan source")
	}

	// Fill feed_url, confirm loopback checkbox, and install with RestoreSourceKey!
	scrollAreaDown(t, tt, "plugin-review-scroll", 300)
	tt.Frame()
	if err := tt.Focus("review-cfg-feed_url"); err != nil {
		t.Fatalf("focus review-cfg-feed_url: %v", err)
	}
	tt.Type("http://127.0.0.1:49321/feed.json")
	if err := tt.Click("确认本机回环风险勾选框"); err != nil {
		t.Fatalf("check loopback confirmation: %v", err)
	}
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("confirm install restoring historical source: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	// Verify backend restored the exact historical source_key onto a brand-new instance_id!
	restoredSrc, err := svc.GetSource(ctx, v1Inst.InstanceID)
	if err != nil {
		t.Fatalf("GetSource restored: %v", err)
	}
	if restoredSrc.Status != domain.SourceStatusActive || restoredSrc.BoundInstanceID == nil || *restoredSrc.BoundInstanceID == v1Inst.InstanceID {
		t.Fatalf("expected restored source active with NEW instance_id, got %+v", restoredSrc)
	}
	if restoredSrc.AutoArchiveOnTerminal {
		t.Fatalf("expected auto_archive_on_terminal default false, got true")
	}

	// Toggle auto_archive_on_terminal checkbox in the active Source plugin detail view and verify persistence!
	scrollAreaDown(t, tt, "plugin-detail-scroll", 160)
	tt.Frame()
	if err := tt.Click("source-auto-archive-checkbox"); err != nil {
		t.Fatalf("click source-auto-archive-checkbox (enable): %v", err)
	}
	tt.Frame()
	afterEnable, err := svc.GetSource(ctx, v1Inst.InstanceID)
	if err != nil || !afterEnable.AutoArchiveOnTerminal {
		t.Fatalf("expected auto_archive_on_terminal=true after checkbox click, got %+v (err=%v)", afterEnable, err)
	}

	if err := tt.Click("source-auto-archive-checkbox"); err != nil {
		t.Fatalf("click source-auto-archive-checkbox (disable): %v", err)
	}
	tt.Frame()
	afterDisable, err := svc.GetSource(ctx, v1Inst.InstanceID)
	if err != nil || afterDisable.AutoArchiveOnTerminal {
		t.Fatalf("expected auto_archive_on_terminal=false after second checkbox click, got %+v (err=%v)", afterDisable, err)
	}

	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)
}

func TestPRB3MCPSettingsDisplaysExactFiveToolsWithoutLegacyNames(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	tt, _ := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)

	if err := tt.Click("nav-MCP 接入"); err != nil {
		t.Fatalf("click nav-MCP 接入: %v", err)
	}
	tt.Frame()

	allText := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"最小权限白名单 · 5 工具",
		"entity_list",
		"entity_get",
		"entity_triage",
		"message_get",
		"event_list",
	} {
		if !strings.Contains(allText, want) {
			t.Fatalf("MCP settings view missing stage-B tool copy %q;\ntexts:\n%s", want, allText)
		}
	}
	for _, obsolete := range []string{"message_list", "message_triage"} {
		if strings.Contains(allText, obsolete) {
			t.Fatalf("MCP settings view still contains deleted legacy tool name %q", obsolete)
		}
	}
	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)
}

func TestPRB3RenderScreenshots(t *testing.T) {
	ctx := context.Background()
	outDir := strings.TrimSpace(os.Getenv("POSTPERCH_PRB3_SCREENSHOT_DIR"))
	restoreLoc := setUIDisplayLocationForTest(time.FixedZone("CST", 8*3600))
	defer restoreLoc()

	sourceArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))

	// Shared fixture builder for Screenshots #1 (1280x800) & #2 (900x600):
	// Entity Inbox + Multi-Observation Timeline + Readable Source Display Names + Upstream State Badges.
	buildInboxScenario := func(t *testing.T) (*application.AppService, string, string) {
		t.Helper()
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		prev, err := svc.PreviewPlugin(sourceArtifact, "")
		if err != nil {
			t.Fatalf("PreviewPlugin: %v", err)
		}
		if _, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
			InstanceID:             "inst-gh-postperch-uuid",
			DisplayName:            "GitHub · PostPerch 公开仓",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config:                 map[string]any{"feed_url": "http://127.0.0.1:49350/feed.json"},
			Enabled:                domain.Ptr(true),
		}); err != nil {
			t.Fatalf("InstallPlugin gh: %v", err)
		}
		if _, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
			InstanceID:             "inst-rss-weekly-uuid",
			DisplayName:            "Go 工程架构周刊",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config:                 map[string]any{"feed_url": "http://127.0.0.1:49351/feed.json"},
			Enabled:                domain.Ptr(true),
		}); err != nil {
			t.Fatalf("InstallPlugin rss: %v", err)
		}

		// Entity 1: Triaged + Upstream Closed (visible when viewing 跟进中, and let's also seed untriaged items)
		issueURL := "https://github.com/LoTwT/PostPerch/issues/318"
		e1, err := svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-gh-postperch-uuid",
			EntityKey:     "github:100:issue:318",
			ObservedState: "open",
			ObservedHash:  "h1",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "gh:100:318:1",
				Change:      domain.ObservationChangeCreated,
				Kind:        "github.issue",
				Title:       "LoTwT/PostPerch#318 异步单飞收件箱与观测时间线联动验收",
				Content:     "初始观测：提出将桌面端收件箱升级为一等事项实体与不可变观测时间线模型。",
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: &issueURL,
			},
		})
		if err != nil {
			t.Fatalf("ObserveEntity #1: %v", err)
		}
		_, err = svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-gh-postperch-uuid",
			EntityKey:     "github:100:issue:318",
			ObservedState: "closed",
			ObservedHash:  "h2",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "gh:100:318:2",
				Change:      domain.ObservationChangeTerminal,
				Kind:        "github.issue",
				Title:       "LoTwT/PostPerch#318 阶段 B 核心后端已合并关闭",
				Content:     "阶段 B 后端 Schema v4 与 github-source v1.2.0 合并后上游暂时关闭该 Issue。",
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: &issueURL,
			},
		})
		if err != nil {
			t.Fatalf("ObserveEntity #2: %v", err)
		}
		e3, err := svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-gh-postperch-uuid",
			EntityKey:     "github:100:issue:318",
			ObservedState: "open",
			ObservedHash:  "h3",
			Emit: &domain.EntityObserveEmit{
				ExternalID: "gh:100:318:3",
				Change:     domain.ObservationChangeRevive,
				Kind:       "github.issue",
				Title:      "LoTwT/PostPerch#318 异步单飞收件箱与观测时间线 UI 验收",
				Content: "## 阶段 B 收口验收要点\n\n" +
					"1. 列表、详情、已读切换与分拣保存全面切换至一等实体接口，并采用完整生命周期异步单飞刷新；\n" +
					"2. 右侧详情支持双选中态与紧凑观测时间线，在 900×600 最小窗口下保持正文与分拣区清晰可操作；\n" +
					"3. 全界面统一展示可读来源名称，重装来源插件时支持显式选择「新建独立来源」或「恢复历史来源」。",
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: &issueURL,
			},
		})
		if err != nil {
			t.Fatalf("ObserveEntity #3: %v", err)
		}

		// Entity 2: Multi-observation PR (draft -> open)
		prURL := "https://github.com/LoTwT/PostPerch/pull/34"
		_, _ = svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-gh-postperch-uuid",
			EntityKey:     "github:100:pr:34",
			ObservedState: "draft",
			ObservedHash:  "pr1",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "gh:100:pr:34:1",
				Change:      domain.ObservationChangeCreated,
				Kind:        "github.pull_request",
				Title:       "PR #34：实现桌面端观测时间线与来源恢复弹窗",
				Content:     "Draft PR body",
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: &prURL,
			},
		})
		_, _ = svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-gh-postperch-uuid",
			EntityKey:     "github:100:pr:34",
			ObservedState: "open",
			ObservedHash:  "pr2",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "gh:100:pr:34:2",
				Change:      domain.ObservationChangeLifecycleOther,
				Kind:        "github.pull_request",
				Title:       "PR #34：实现桌面端观测时间线与来源恢复弹窗",
				Content:     "Ready for review PR body",
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: &prURL,
			},
		})

		// Entity 3: Single-observation article from Go weekly source (read)
		eArt, _ := svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-rss-weekly-uuid",
			EntityKey:     "rss:go-weekly:2026-50",
			ObservedState: "published",
			ObservedHash:  "art1",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "rss:2026-50",
				Change:      domain.ObservationChangeCreated,
				Kind:        "article",
				Title:       "SQLite WAL 模式在单进程桌面应用中的连接池调优",
				Content:     "探讨只读快照事务与单飞刷新如何避免突发事件挤爆 SQLite 读连接池。",
				ContentType: domain.ContentTypePlain,
			},
		})
		_, _ = svc.SetEntityRead(ctx, domain.EntitySetReadInput{EntityID: eArt.Entity.ID, Read: true})

		// Entity 4: Triaged + Upstream Merged (so when user views 跟进中 or in same list we verify terminal badge)
		eTriaged, _ := svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-gh-postperch-uuid",
			EntityKey:     "github:100:pr:33",
			ObservedState: "open",
			ObservedHash:  "pr33-1",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "gh:100:pr:33:1",
				Change:      domain.ObservationChangeCreated,
				Kind:        "github.pull_request",
				Title:       "PR #33：升级 github-source v1.2.0 移除有界指纹缓存",
				Content:     "PR #33 initial",
				ContentType: domain.ContentTypePlain,
			},
		})
		_, _ = svc.TriageEntity(ctx, domain.EntityTriageInput{
			EntityID:         eTriaged.Entity.ID,
			TriageStatus:     domain.TriageStatusTriaged,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			Summary:          domain.Set("重点跟踪上游合并状态"),
			Labels:           domain.Set([]string{"阶段 B", "核心架构"}),
		})
		_, _ = svc.ObserveEntity(ctx, domain.EntityObserveInput{
			SourceKey:     "inst-gh-postperch-uuid",
			EntityKey:     "github:100:pr:33",
			ObservedState: "merged",
			ObservedHash:  "pr33-2",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "gh:100:pr:33:2",
				Change:      domain.ObservationChangeTerminal,
				Kind:        "github.pull_request",
				Title:       "PR #33：升级 github-source v1.2.0 移除有界指纹缓存",
				Content:     "PR #33 merged upstream.",
				ContentType: domain.ContentTypePlain,
			},
		})

		// Add human summary & labels on e3 so triage editor looks rich and realistic.
		_, _ = svc.TriageEntity(ctx, domain.EntityTriageInput{
			EntityID:         e1.Entity.ID,
			TriageStatus:     domain.TriageStatusUntriaged,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			Summary:          domain.Set("核心 UI 收口任务：核验 900×600 紧凑时间线、双选中态与来源显示名统一"),
			Labels:           domain.Set([]string{"PR-B3", "桌面端 UI"}),
		})

		return svc, e1.Entity.ID, e3.Message.ID
	}

	// Screenshot #1: 1280x800 Inbox Entity List + Multi-Observation Timeline Detail
	{
		svc, entID, _ := buildInboxScenario(t)
		tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		if err := tt.Click("entity-row-" + entID); err != nil {
			t.Fatalf("select entity for 1280x800 screenshot: %v", err)
		}
		waitForInboxIdle(t, tt, view)
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "inbox-entity-timeline-1280x800.png")
		assertNoForbiddenInternalCopy(t, tt)
		assertReactiveHygiene(t, tt)
	}

	// Screenshot #2: 900x600 Minimum Window Height Budget with Compact Observation Timeline
	{
		svc, entID, _ := buildInboxScenario(t)
		tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 900, 600)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		if err := tt.Click("entity-row-" + entID); err != nil {
			t.Fatalf("select entity for 900x600 screenshot: %v", err)
		}
		waitForInboxIdle(t, tt, view)
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "inbox-entity-timeline-900x600.png")
		assertNoForbiddenInternalCopy(t, tt)
		assertReactiveHygiene(t, tt)
	}

	// Screenshot #3: 1280x800 Reinstall Source Plugin Restore-vs-New Dialog with Security & Lookback Notices
	{
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		prev, err := svc.PreviewPlugin(sourceArtifact, "")
		if err != nil {
			t.Fatalf("PreviewPlugin: %v", err)
		}
		inst1, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
			InstanceID:             "src-hist-alpha",
			DisplayName:            "团队内部 Canary 订阅（生产）",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config:                 map[string]any{"feed_url": "http://127.0.0.1:49360/feed.json"},
			Enabled:                domain.Ptr(false),
		})
		if err != nil {
			t.Fatalf("InstallPlugin hist1: %v", err)
		}
		inst2, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
			InstanceID:             "src-hist-beta",
			DisplayName:            "发布监控告警源（备选）",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config:                 map[string]any{"feed_url": "http://127.0.0.1:49361/feed.json"},
			Enabled:                domain.Ptr(false),
		})
		if err != nil {
			t.Fatalf("InstallPlugin hist2: %v", err)
		}
		_ = svc.UninstallPlugin(ctx, inst1.InstanceID)
		_ = svc.UninstallPlugin(ctx, inst2.InstanceID)

		tt, _ := mountObservableMainView(t, svc, MainViewOptions{
			PickPluginFile: func() (string, error) {
				return sourceArtifact, nil
			},
		}, 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})

		if err := tt.Click("nav-插件管理"); err != nil {
			t.Fatalf("click nav-插件管理: %v", err)
		}
		tt.Frame()
		if err := tt.Click("选择本地插件文件"); err != nil {
			t.Fatalf("click 选择本地插件文件: %v", err)
		}
		tt.Frame()
		scrollAreaDown(t, tt, "plugin-review-scroll", 300)
		tt.Frame()
		if err := tt.Click("restore-mode-restore"); err != nil {
			t.Fatalf("click restore-mode-restore: %v", err)
		}
		tt.Frame()
		// Scroll cleanly so the restore-vs-new cards, historical source list, and both notices are framed cleanly.
		scrollAreaDown(t, tt, "plugin-review-scroll", 210)
		tt.Frame()

		assertElementFitsWithinViewport(t, tt, "plugin-review-dialog", 1280, 800)
		assertElementFitsWithinViewport(t, tt, "plugin-review-footer", 1280, 800)
		saveTesterPNG(t, tt, outDir, "plugin-restore-source-dialog-1280x800.png")
		assertNoForbiddenInternalCopy(t, tt)
		assertReactiveHygiene(t, tt)
	}
}

// --- Round 1 Astra Review Regression Tests (R1–R6) ---

func observeTestEntity(
	t *testing.T,
	svc *application.AppService,
	sourceKey, entityKey, state, hash, extID string,
	change domain.ObservationChange,
	title, content string,
	originalURL *string,
) domain.EntityObserveOutput {
	t.Helper()
	ctx := context.Background()
	if _, err := svc.GetSource(ctx, sourceKey); err != nil {
		sourceArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
		prev, pErr := svc.PreviewPlugin(sourceArtifact, "")
		if pErr != nil {
			t.Fatalf("PreviewPlugin(canary-source): %v", pErr)
		}
		if _, iErr := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
			InstanceID:             sourceKey,
			DisplayName:            "来源 " + sourceKey,
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config:                 map[string]any{"feed_url": "http://127.0.0.1:49390/feed.json"},
			Enabled:                domain.Ptr(false),
		}); iErr != nil {
			t.Fatalf("InstallPlugin source %s: %v", sourceKey, iErr)
		}
	}
	out, err := svc.ObserveEntity(ctx, domain.EntityObserveInput{
		SourceKey:     sourceKey,
		EntityKey:     entityKey,
		ObservedState: state,
		ObservedHash:  hash,
		Emit: &domain.EntityObserveEmit{
			ExternalID:  extID,
			Change:      change,
			Kind:        "issue",
			Title:       title,
			Content:     content,
			ContentType: domain.ContentTypePlain,
			OriginalURL: originalURL,
		},
	})
	if err != nil {
		t.Fatalf("ObserveEntity(%s/%s): %v", sourceKey, entityKey, err)
	}
	return out
}

func installTestTargetPlugin(t *testing.T, svc *application.AppService, targetID, displayName string) {
	t.Helper()
	targetArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	tgtPrev, err := svc.PreviewPlugin(targetArtifact, "")
	if err != nil {
		t.Fatalf("PreviewPlugin(canary-target): %v", err)
	}
	if _, err := svc.InstallPlugin(context.Background(), scheduler.InstallPluginInput{
		InstanceID:             "inst-" + targetID,
		DisplayName:            displayName,
		ArtifactPath:           tgtPrev.ArtifactPath,
		ExpectedArtifactSHA256: tgtPrev.ArtifactSHA256,
		ExpectedManifestHash:   tgtPrev.ManifestHash,
		Config:                 map[string]any{"webhook_url": "http://127.0.0.1:49399/hook"},
		Enabled:                domain.Ptr(false),
		TargetID:               targetID,
		TargetIdempotency:      domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts:      3,
	}); err != nil {
		t.Fatalf("InstallPlugin target %s: %v", targetID, err)
	}
}

func TestPRB3R1BackgroundListReloadConcurrentSetSourceFilterNoDataRace(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	for _, sk := range []string{"src-race-a", "src-race-b", "src-race-c"} {
		observeTestEntity(t, svc, sk, sk+"#1", "open", "h1", sk+":1", domain.ObservationChangeCreated, "Race Entity "+sk, "Body "+sk, nil)
	}

	var gateActive atomic.Bool
	entered := make(chan struct{}, 16)
	release := make(chan struct{})

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		listEntities: func(c context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
			if gateActive.Load() {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-c.Done():
				}
			}
			return svc.ListEntities(c, in)
		},
	}, 1280, 800)

	ctrl := view.controller()
	gateActive.Store(true)

	// Start an async list reload (which runs loadSourcesAndPluginCountCtx in a background goroutine),
	// then release it while rapidly mutating sourceFilter on the UI thread to exercise -race.
	ctrl.SetSourceFilter("src-race-a")
	<-entered
	close(release)
	for i := 0; i < 20; i++ {
		switch i % 4 {
		case 0:
			ctrl.SetSourceFilter("src-race-b")
		case 1:
			ctrl.SetSourceFilter("src-race-c")
		case 2:
			ctrl.SetSourceFilter("")
		case 3:
			ctrl.SetSourceFilter("src-race-a")
		}
		tt.Frame()
	}
	gateActive.Store(false)
	waitForInboxIdle(t, tt, view)

	if ctrl.sourceFilter.Peek() != "src-race-a" {
		t.Fatalf("expected final sourceFilter src-race-a, got %q", ctrl.sourceFilter.Peek())
	}
	entities := ctrl.listState.Peek().entities
	if len(entities) != 1 || entities[0].SourceKey != "src-race-a" {
		t.Fatalf("expected only src-race-a entity after concurrent filter switches, got %+v", entities)
	}
}

func TestPRB3R2SwitchEntityDuringBackgroundRefreshNoCrossEntityMismatchOrDispatch(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	installTestTargetPlugin(t, svc, "tg-r2", "R2 目标")

	obsA1 := observeTestEntity(t, svc, "src-r2", "ent-A", "open", "a1", "a:1", domain.ObservationChangeCreated, "Entity A #1", "ENTITY_A_OBS_1_BODY", nil)
	observeTestEntity(t, svc, "src-r2", "ent-A", "closed", "a2", "a:2", domain.ObservationChangeTerminal, "Entity A #2", "ENTITY_A_OBS_2_BODY", nil)
	obsB1 := observeTestEntity(t, svc, "src-r2", "ent-B", "open", "b1", "b:1", domain.ObservationChangeCreated, "Entity B #1", "ENTITY_B_OBS_1_BODY", nil)

	var gateB atomic.Bool
	enteredB := make(chan struct{}, 4)
	releaseB := make(chan struct{})

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		getEntity: func(c context.Context, in domain.EntityGetInput) (domain.EntityGetOutput, error) {
			if gateB.Load() && in.EntityID == obsB1.Entity.ID {
				select {
				case enteredB <- struct{}{}:
				default:
				}
				select {
				case <-releaseB:
				case <-c.Done():
					return domain.EntityGetOutput{}, c.Err()
				}
			}
			return svc.GetEntity(c, in)
		},
	}, 1280, 800)

	ctrl := view.controller()
	// Select Entity A and switch to historical snapshot #1.
	if err := tt.Click("entity-row-" + obsA1.Entity.ID); err != nil {
		t.Fatalf("click entity A: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if err := tt.Click("obs-row-" + obsA1.Message.ID); err != nil {
		t.Fatalf("click entity A obs #1: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if ctrl.selectedMessageID.Peek() != obsA1.Message.ID {
		t.Fatalf("expected viewing A#1, got %q", ctrl.selectedMessageID.Peek())
	}

	// Gate Entity B's detail load, switch to Entity B, and simultaneously trigger a background refresh.
	gateB.Store(true)
	ctrl.SelectEntity(obsB1.Entity.ID)
	<-enteredB

	// While B is loading, old A's detail must be cleared so manual dispatch cannot fire on A.
	if ctrl.detail.Peek().loaded {
		t.Fatalf("expected detail cleared while switching to entity B")
	}
	ctrl.deliveries.DispatchSelectedMessage()
	delsDuringLoad, err := svc.ListDeliveries(ctx, domain.DeliveryListInput{Limit: domain.Ptr(20)})
	if err != nil {
		t.Fatalf("ListDeliveries during load: %v", err)
	}
	if len(delsDuringLoad.Deliveries) != 0 {
		t.Fatalf("expected zero deliveries while switching entity, got %+v", delsDuringLoad.Deliveries)
	}

	// Trigger background EventBus refresh while B's user navigation is still in flight.
	ctrl.scheduleInboxEventBusRefresh()
	tt.Frame()

	// Release B's load and wait for everything to settle.
	close(releaseB)
	gateB.Store(false)
	waitForInboxIdle(t, tt, view)

	det := ctrl.detail.Peek()
	if !det.loaded || det.entity.ID != obsB1.Entity.ID {
		t.Fatalf("expected detail entity B (%s), got loaded=%v entity=%s", obsB1.Entity.ID, det.loaded, det.entity.ID)
	}
	if det.viewingMessage.EntityID != obsB1.Entity.ID || det.viewingMessage.ID != obsB1.Message.ID {
		t.Fatalf("cross-entity viewingMessage mismatch: ent=%s viewMsg=%s (viewMsg.EntityID=%s)",
			det.entity.ID, det.viewingMessage.ID, det.viewingMessage.EntityID)
	}
	if !tt.HasText("ENTITY_B_OBS_1_BODY") || tt.HasText("ENTITY_A_OBS_1_BODY") {
		t.Fatalf("expected entity B body without entity A leak")
	}

	// Manual dispatch now must strictly target entity B's message ID.
	ctrl.deliveries.DispatchSelectedMessage()
	waitForInboxIdle(t, tt, view)
	delsAfter, err := svc.ListDeliveries(ctx, domain.DeliveryListInput{Limit: domain.Ptr(20)})
	if err != nil {
		t.Fatalf("ListDeliveries after switch: %v", err)
	}
	if len(delsAfter.Deliveries) != 1 || delsAfter.Deliveries[0].MessageID != obsB1.Message.ID {
		t.Fatalf("expected single delivery targeting entity B message %s, got %+v", obsB1.Message.ID, delsAfter.Deliveries)
	}
}

func TestPRB3R2BackgroundRefreshInterleavedWithNavigateToMessageStaysOnHistorical(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	var entityID, msg1ID, msg12ID string
	for seq := 1; seq <= 12; seq++ {
		ch := domain.ObservationChangeUpdate
		if seq == 1 {
			ch = domain.ObservationChangeCreated
		}
		out := observeTestEntity(t, svc, "src-r2-nav", "ent-nav-1", "open", fmt.Sprintf("nav-%d", seq), fmt.Sprintf("nav:%d", seq),
			ch, fmt.Sprintf("Nav Obs #%d", seq), fmt.Sprintf("NAV_OBS_%d_BODY", seq), nil)
		entityID = out.Entity.ID
		if seq == 1 {
			msg1ID = out.Message.ID
		}
		if seq == 12 {
			msg12ID = out.Message.ID
		}
	}

	var gateBgList atomic.Bool
	bgEntered := make(chan struct{}, 4)
	bgRelease := make(chan struct{})

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		listEntities: func(c context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
			if gateBgList.CompareAndSwap(true, false) {
				bgEntered <- struct{}{}
				<-bgRelease
			}
			return svc.ListEntities(c, in)
		},
	}, 1280, 800)

	ctrl := view.controller()
	if err := tt.Click("entity-row-" + entityID); err != nil {
		t.Fatalf("click entity: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if ctrl.selectedMessageID.Peek() != msg12ID {
		t.Fatalf("expected initial head #12, got %q", ctrl.selectedMessageID.Peek())
	}

	// Start a background single-flight refresh (gated), then invoke NavigateToMessage(#1) while it's in flight.
	gateBgList.Store(true)
	ctrl.scheduleInboxEventBusRefresh()
	tt.Frame()
	<-bgEntered

	ctrl.NavigateToMessage(msg1ID)
	close(bgRelease)
	waitForInboxIdle(t, tt, view)

	// Trigger one more background refresh after navigation completes; it must STILL stay on #1.
	ctrl.scheduleInboxEventBusRefresh()
	waitForInboxIdle(t, tt, view)

	det := ctrl.detail.Peek()
	if !det.loaded || det.entity.ID != entityID || det.viewingMessage.ID != msg1ID || ctrl.selectedMessageID.Peek() != msg1ID {
		t.Fatalf("expected stable historical #1 (%s), got viewing=%s selectedMsg=%s",
			msg1ID, det.viewingMessage.ID, ctrl.selectedMessageID.Peek())
	}
	if !tt.HasText("NAV_OBS_1_BODY") || tt.HasText("NAV_OBS_12_BODY") {
		t.Fatalf("expected NAV_OBS_1_BODY after NavigateToMessage interleaved with background refresh")
	}
}

func TestPRB3R2FastClickObservation12To10BackTo12DiscardsLate10(t *testing.T) {
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	var entityID, msg10ID, msg12ID string
	for seq := 1; seq <= 12; seq++ {
		ch := domain.ObservationChangeUpdate
		if seq == 1 {
			ch = domain.ObservationChangeCreated
		}
		out := observeTestEntity(t, svc, "src-r2-fast", "ent-fast-1", "open", fmt.Sprintf("fast-%d", seq), fmt.Sprintf("fast:%d", seq),
			ch, fmt.Sprintf("Fast Obs #%d", seq), fmt.Sprintf("FAST_OBS_%d_BODY", seq), nil)
		entityID = out.Entity.ID
		if seq == 10 {
			msg10ID = out.Message.ID
		}
		if seq == 12 {
			msg12ID = out.Message.ID
		}
	}

	var gate10 atomic.Bool
	entered10 := make(chan struct{}, 4)
	release10 := make(chan struct{})

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		getMessage: func(c context.Context, id string) (domain.MessageGetOutput, error) {
			if gate10.Load() && id == msg10ID {
				select {
				case entered10 <- struct{}{}:
				default:
				}
				// Intentionally wait even if c is canceled so we simulate a late response arriving after #12 click.
				<-release10
			}
			return svc.GetMessage(c, id)
		},
	}, 1280, 800)

	ctrl := view.controller()
	if err := tt.Click("entity-row-" + entityID); err != nil {
		t.Fatalf("click entity: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if !tt.HasText("FAST_OBS_12_BODY") {
		t.Fatalf("expected #12 initially")
	}

	// Gate #10, click #10, wait until #10 is in flight, then click back to #12 BEFORE #10 returns.
	gate10.Store(true)
	ctrl.SelectObservation(msg10ID)
	<-entered10

	ctrl.SelectObservation(msg12ID)
	tt.Frame()

	// Release late #10 response and wait for all async ops to drain.
	close(release10)
	gate10.Store(false)
	waitForInboxIdle(t, tt, view)

	det := ctrl.detail.Peek()
	if det.viewingMessage.ID != msg12ID || ctrl.selectedMessageID.Peek() != msg12ID {
		t.Fatalf("late #10 overwrote #12: viewing=%s selectedMsg=%s (want %s)",
			det.viewingMessage.ID, ctrl.selectedMessageID.Peek(), msg12ID)
	}
	if !tt.HasText("FAST_OBS_12_BODY") || tt.HasText("FAST_OBS_10_BODY") {
		t.Fatalf("expected body to remain FAST_OBS_12_BODY after late #10 response")
	}
}

func TestPRB3R3SwitchFilterThenImmediateLoadMoreNoOldGroupMixing(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	for i := 1; i <= 2; i++ {
		observeTestEntity(t, svc, "src-r3", fmt.Sprintf("untriaged-%d", i), "open", fmt.Sprintf("u-%d", i), fmt.Sprintf("u:%d", i),
			domain.ObservationChangeCreated, fmt.Sprintf("Untriaged Item %d", i), "untriaged body", nil)
	}
	for i := 1; i <= 2; i++ {
		out := observeTestEntity(t, svc, "src-r3", fmt.Sprintf("triaged-%d", i), "open", fmt.Sprintf("t-%d", i), fmt.Sprintf("t:%d", i),
			domain.ObservationChangeCreated, fmt.Sprintf("Triaged Item %d", i), "triaged body", nil)
		if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
			EntityID:         out.Entity.ID,
			TriageStatus:     domain.TriageStatusTriaged,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			ExplicitStatus:   true,
		}); err != nil {
			t.Fatalf("TriageEntity %d: %v", i, err)
		}
	}

	var gateTriaged atomic.Bool
	enteredTriaged := make(chan struct{}, 4)
	releaseTriaged := make(chan struct{})

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		PageLimit: 1,
		listEntities: func(c context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
			if gateTriaged.Load() && in.TriageStatus != nil && *in.TriageStatus == domain.TriageStatusTriaged && in.Cursor == nil {
				select {
				case enteredTriaged <- struct{}{}:
				default:
				}
				select {
				case <-releaseTriaged:
				case <-c.Done():
					return domain.EntityListOutput{}, c.Err()
				}
			}
			return svc.ListEntities(c, in)
		},
	}, 1280, 800)

	ctrl := view.controller()
	// Initially on untriaged with PageLimit=1 -> nextCursor != nil.
	if ctrl.listState.Peek().nextCursor == nil {
		t.Fatalf("expected untriaged page 1 to have nextCursor != nil")
	}

	// Gate triaged page 1, switch to GroupTriaged, and IMMEDIATELY call LoadMore() while reset is in flight.
	gateTriaged.Store(true)
	ctrl.SelectGroup(GroupTriaged)
	<-enteredTriaged

	if ctrl.listState.Peek().nextCursor != nil {
		t.Fatalf("expected nextCursor cleared synchronously on filter switch")
	}
	ctrl.LoadMore()
	tt.Frame()

	// Release triaged page 1 and wait for idle.
	close(releaseTriaged)
	gateTriaged.Store(false)
	waitForInboxIdle(t, tt, view)

	items := ctrl.listState.Peek().entities
	if len(items) != 1 {
		t.Fatalf("expected 1 triaged item after page 1 reset, got %d (%+v)", len(items), items)
	}
	for _, it := range items {
		if it.TriageStatus != domain.TriageStatusTriaged {
			t.Fatalf("old group leaked into triaged list: %+v", it)
		}
	}

	// Now call LoadMore() cleanly after page 1 landed -> should load page 2 of triaged only.
	ctrl.LoadMore()
	waitForInboxIdle(t, tt, view)
	items = ctrl.listState.Peek().entities
	if len(items) != 2 {
		t.Fatalf("expected 2 triaged items after valid LoadMore, got %d", len(items))
	}
	for _, it := range items {
		if it.TriageStatus != domain.TriageStatusTriaged {
			t.Fatalf("non-triaged item mixed after LoadMore: %+v", it)
		}
	}
}

func TestPRB3R4ConflictModalObservationUpdateNoInfiniteLoop(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	var entityID string
	for seq := 1; seq <= 13; seq++ {
		ch := domain.ObservationChangeUpdate
		if seq == 1 {
			ch = domain.ObservationChangeCreated
		}
		out := observeTestEntity(t, svc, "src-r4-conflict", "ent-r4-1", "open", fmt.Sprintf("conf-%d", seq), fmt.Sprintf("conf:%d", seq),
			ch, fmt.Sprintf("Conflict Entity #%d", seq), fmt.Sprintf("CONFLICT_OBS_%d", seq), nil)
		entityID = out.Entity.ID
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)
	ctrl := view.controller()
	if err := tt.Click("entity-row-" + entityID); err != nil {
		t.Fatalf("click entity: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// User creates local draft based on rev=0, seq=13.
	ctrl.editorSummary.Set("人工冲突覆盖草稿")
	ctrl.OnSummaryInputChanged()
	tt.Frame()

	// Agent concurrently updates triage to rev=1 (still at seq=13).
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         entityID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
		Summary:          domain.Set("Agent 并发摘要"),
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("agent triage: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// User submits -> conflict dialog opens showing rev=1, seq=13.
	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("click 保存分拣: %v", err)
	}
	tt.Frame()
	if !ctrl.conflictOpen.Peek() {
		t.Fatalf("expected conflict dialog open")
	}
	if cs := ctrl.conflictState.Peek(); cs == nil || cs.ServerLatest.TriageRevision != 1 || cs.ServerLatest.ObservationSeq != 13 {
		t.Fatalf("unexpected initial conflict state: %+v", cs)
	}

	// While conflict dialog is open, new observation #14 arrives (TriageRevision stays 1!).
	observeTestEntity(t, svc, "src-r4-conflict", "ent-r4-1", "open", "conf-14", "conf:14",
		domain.ObservationChangeUpdate, "Conflict Entity #14", "CONFLICT_OBS_14", nil)

	// Immediately click overwrite (before background refresh completes): BasedOnSeq=13 hits stale_observation,
	// conflict modal MUST advance its ServerLatest.ObservationSeq to 14 instead of looping forever.
	if err := tt.Click("确认以我的草稿覆盖"); err != nil {
		t.Fatalf("click overwrite #1: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	if ctrl.conflictOpen.Peek() {
		cs := ctrl.conflictState.Peek()
		if cs == nil || cs.ServerLatest.ObservationSeq != 14 {
			t.Fatalf("conflict modal did not advance ObservationSeq to 14 (infinite loop risk): %+v", cs)
		}
		if !tt.HasText("观测 #14") {
			t.Fatalf("expected conflict dialog header to display 观测 #14")
		}
		// Second confirm after reviewing #14 must succeed and close modal!
		if err := tt.Click("确认以我的草稿覆盖"); err != nil {
			t.Fatalf("click overwrite #2: %v", err)
		}
		waitForInboxIdle(t, tt, view)
	}

	if ctrl.conflictOpen.Peek() {
		t.Fatalf("expected conflict dialog closed after confirming overwrite against #14")
	}
	finalEnt, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: entityID})
	if err != nil {
		t.Fatalf("GetEntity final: %v", err)
	}
	if stringPtrValue(finalEnt.Entity.Summary) != "人工冲突覆盖草稿" || finalEnt.Entity.ObservationSeq != 14 {
		t.Fatalf("unexpected final entity after conflict recovery: summary=%q seq=%d",
			stringPtrValue(finalEnt.Entity.Summary), finalEnt.Entity.ObservationSeq)
	}
}

func TestPRB3R4AdoptLatestObservationFailurePreservesBaseSeqAndStaleNotice(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	var entityID string
	for seq := 1; seq <= 12; seq++ {
		ch := domain.ObservationChangeUpdate
		if seq == 1 {
			ch = domain.ObservationChangeCreated
		}
		out := observeTestEntity(t, svc, "src-r4-adopt", "ent-r4-adopt", "open", fmt.Sprintf("adp-%d", seq), fmt.Sprintf("adp:%d", seq),
			ch, fmt.Sprintf("Adopt Entity #%d", seq), fmt.Sprintf("ADOPT_OBS_%d_BODY", seq), nil)
		entityID = out.Entity.ID
	}

	var failGetEntity atomic.Bool
	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		inboxRetryBackoff:    20 * time.Millisecond,
		inboxMaxRetryBackoff: 40 * time.Millisecond,
		getEntity: func(c context.Context, in domain.EntityGetInput) (domain.EntityGetOutput, error) {
			if failGetEntity.Load() {
				return domain.EntityGetOutput{}, errors.New("simulated sqlite timeout")
			}
			return svc.GetEntity(c, in)
		},
	}, 1280, 800)

	ctrl := view.controller()
	if err := tt.Click("entity-row-" + entityID); err != nil {
		t.Fatalf("click entity: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// Edit local draft based on #12.
	ctrl.editorSummary.Set("基于12号的本地草稿")
	ctrl.OnSummaryInputChanged()
	tt.Frame()

	// New observation #13 arrives.
	observeTestEntity(t, svc, "src-r4-adopt", "ent-r4-adopt", "closed", "adp-13", "adp:13",
		domain.ObservationChangeTerminal, "Adopt Entity #13", "ADOPT_OBS_13_BODY", nil)
	waitForInboxIdle(t, tt, view)
	if _, ok := tt.Find("stale-observation-banner"); !ok {
		t.Fatalf("expected stale-observation-banner visible")
	}

	// Simulate failure when clicking "切换至最新快照".
	failGetEntity.Store(true)
	if err := tt.Click("切换至最新快照"); err != nil {
		t.Fatalf("click 切换至最新快照: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// BaseObservationSeq MUST still be 12, stale banner MUST remain, body MUST still be #12, error MUST be shown!
	if d := ctrl.drafts[entityID]; d == nil || d.BaseObservationSeq != 12 {
		t.Fatalf("expected draft.BaseObservationSeq preserved at 12 after failed adopt, got %+v", d)
	}
	if _, ok := tt.Find("stale-observation-banner"); !ok {
		t.Fatalf("expected stale-observation-banner preserved after failed adopt")
	}
	if !strings.Contains(ctrl.actionError.Peek(), "切换至最新快照失败") {
		t.Fatalf("expected actionError to report adopt failure, got %q", ctrl.actionError.Peek())
	}
	if !tt.HasText("ADOPT_OBS_12_BODY") || tt.HasText("ADOPT_OBS_13_BODY") {
		t.Fatalf("expected UI to remain on #12 after failed adopt")
	}

	// Saving now MUST still fail stale_observation (cannot bypass with premature #13 baseline).
	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("click 保存分拣 after failed adopt: %v", err)
	}
	tt.Frame()
	entCheck, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: entityID})
	if err != nil {
		t.Fatalf("GetEntity check: %v", err)
	}
	if stringPtrValue(entCheck.Entity.Summary) == "基于12号的本地草稿" {
		t.Fatalf("save bypassed stale_observation guard after failed adopt!")
	}

	// Now recover GetEntity, click "切换至最新快照" -> succeeds, advances to #13, and save succeeds.
	failGetEntity.Store(false)
	if err := tt.Click("切换至最新快照"); err != nil {
		t.Fatalf("click 切换至最新快照 recovery: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if d := ctrl.drafts[entityID]; d == nil || d.BaseObservationSeq != 13 {
		t.Fatalf("expected draft.BaseObservationSeq advanced to 13 after successful adopt, got %+v", d)
	}
	if !tt.HasText("ADOPT_OBS_13_BODY") {
		t.Fatalf("expected #13 body loaded after successful adopt")
	}
	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("click 保存分拣 after successful adopt: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	entSaved, err := svc.GetEntity(ctx, domain.EntityGetInput{EntityID: entityID})
	if err != nil {
		t.Fatalf("GetEntity saved: %v", err)
	}
	if stringPtrValue(entSaved.Entity.Summary) != "基于12号的本地草稿" {
		t.Fatalf("expected draft saved after successful adopt, got %q", stringPtrValue(entSaved.Entity.Summary))
	}
}

func TestPRB3R5WorstCase900x600StackedBannersDispatchAndTimelineKeepsSaveButtonInBounds(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	installTestTargetPlugin(t, svc, "tg-r5", "R5 活跃外发目标")

	issueURL := "https://github.com/org/repo/issues/900"
	var entityID, obs1MsgID string
	for seq := 1; seq <= 3; seq++ {
		ch := domain.ObservationChangeUpdate
		if seq == 1 {
			ch = domain.ObservationChangeCreated
		}
		out := observeTestEntity(t, svc, "src-r5-layout", "ent-r5-1", "open", fmt.Sprintf("r5-%d", seq), fmt.Sprintf("r5:%d", seq),
			ch, fmt.Sprintf("900x600 极端堆叠验收事项 #%d", seq),
			strings.Repeat(fmt.Sprintf("极端堆叠正文内容行 #%d。\n", seq), 12), &issueURL)
		entityID = out.Entity.ID
		if seq == 1 {
			obs1MsgID = out.Message.ID
		}
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 900, 600)
	tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
	ctrl := view.controller()

	if err := tt.Click("entity-row-" + entityID); err != nil {
		t.Fatalf("click entity: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// Stack ALL worst-case elements simultaneously at 900x600:
	// 1. Expanded timeline (default true)
	// 2. Active Target dispatch strip (visible because target is installed)
	// 3. Historical snapshot banner (switch to #1)
	if err := tt.Click("obs-row-" + obs1MsgID); err != nil {
		t.Fatalf("click historical #1: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	// 4. Local unsaved draft ("未保存草稿" + "放弃草稿")
	ctrl.editorSummary.Set("900x600 极端堆叠下的本地草稿")
	ctrl.OnSummaryInputChanged()
	tt.Frame()

	// 5. Concurrent Agent triage update -> triggers server-update-banner
	if _, err := svc.TriageEntity(ctx, domain.EntityTriageInput{
		EntityID:         entityID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
		Summary:          domain.Set("Agent 并发摘要更新"),
		ExplicitStatus:   true,
	}); err != nil {
		t.Fatalf("agent triage: %v", err)
	}
	// 6. New observation #4 -> triggers stale-observation-banner
	observeTestEntity(t, svc, "src-r5-layout", "ent-r5-1", "closed", "r5-4", "r5:4",
		domain.ObservationChangeTerminal, "900x600 极端堆叠验收事项 #4", "OBS_4_BODY", &issueURL)
	waitForInboxIdle(t, tt, view)

	// Confirm all worst-case sections are present simultaneously.
	headerRect, okH := tt.Find("detail-header")
	timelineRect, okTL := tt.Find("observation-timeline")
	bodyRect, okB := tt.Find("message-body-scroll")
	dispatchRect, okD := tt.Find("detail-dispatch-section")
	triageRect, okT := tt.Find("triage-editor-panel")
	edScrollRect, okEd := tt.Find("triage-editor-scroll")
	saveBtnRect, okSave := tt.Find("保存分拣")
	if !okH || !okTL || !okB || !okD || !okT || !okEd || !okSave {
		t.Fatalf("missing worst-case 900x600 elements: header=%v timeline=%v body=%v dispatch=%v triage=%v edScroll=%v saveBtn=%v",
			okH, okTL, okB, okD, okT, okEd, okSave)
	}
	if _, ok := tt.Find("historical-snapshot-banner"); !ok {
		t.Fatalf("expected historical-snapshot-banner present")
	}
	if _, ok := tt.Find("stale-observation-banner"); !ok {
		t.Fatalf("expected stale-observation-banner present")
	}
	if _, ok := tt.Find("server-update-banner"); !ok {
		t.Fatalf("expected server-update-banner present")
	}

	// Assert strict 900x600 vertical invariants: zero clipping, zero overlap, save button completely in bounds!
	if bodyRect.H < 120 {
		t.Fatalf("900x600 worst-case body height=%v < 120 (header=%+v timeline=%+v body=%+v triage=%+v)",
			bodyRect.H, headerRect, timelineRect, bodyRect, triageRect)
	}
	if edScrollRect.H < 72 {
		t.Fatalf("900x600 worst-case triage-editor-scroll height=%v < 72 (edScroll=%+v triage=%+v dispatch=%+v)",
			edScrollRect.H, edScrollRect, triageRect, dispatchRect)
	}
	if timelineRect.Y < headerRect.Y+headerRect.H-0.5 {
		t.Fatalf("900x600 worst-case timeline overlaps header: header=%+v timeline=%+v", headerRect, timelineRect)
	}
	if bodyRect.Y < timelineRect.Y+timelineRect.H-0.5 {
		t.Fatalf("900x600 worst-case body overlaps timeline: timeline=%+v body=%+v", timelineRect, bodyRect)
	}
	if bodyRect.Y+bodyRect.H > triageRect.Y+0.5 {
		t.Fatalf("900x600 worst-case body overlaps triage panel: body=%+v triage=%+v", bodyRect, triageRect)
	}
	if triageRect.Y+triageRect.H > 600.5 {
		t.Fatalf("900x600 worst-case triage panel overflows bottom: triage=%+v", triageRect)
	}
	if edScrollRect.Y+edScrollRect.H > 600.5 {
		t.Fatalf("900x600 worst-case triage-editor-scroll overflows bottom: edScroll=%+v", edScrollRect)
	}
	if saveBtnRect.Y < 0 || saveBtnRect.Y+saveBtnRect.H > 600.0 {
		t.Fatalf("900x600 worst-case 保存分拣 button out of window bounds: saveBtn=%+v edScroll=%+v triage=%+v",
			saveBtnRect, edScrollRect, triageRect)
	}
	if saveBtnRect.Y < edScrollRect.Y-0.5 || saveBtnRect.Y+saveBtnRect.H > edScrollRect.Y+edScrollRect.H+0.5 {
		t.Fatalf("900x600 worst-case 保存分拣 button clipped outside triage-editor-scroll: saveBtn=%+v edScroll=%+v",
			saveBtnRect, edScrollRect)
	}
	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)
}

func TestPRB3R6RestoreSwitchBackToNewAndCancelCleanup(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
	sourceArtifact := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))

	preview, err := svc.PreviewPlugin(sourceArtifact, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	defaultManifestName := preview.Manifest.Name
	inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "r6-hist-src",
		DisplayName:            "历史归档仓库",
		ArtifactPath:           preview.ArtifactPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:49370/feed.json"},
		Enabled:                domain.Ptr(false),
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}
	if err := svc.UninstallPlugin(ctx, inst.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin: %v", err)
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{
		PickPluginFile: func() (string, error) {
			return sourceArtifact, nil
		},
	}, 1280, 800)
	pc := view.controller().plugins

	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if err := tt.Click("选择本地插件文件"); err != nil {
		t.Fatalf("click 选择本地插件文件: %v", err)
	}
	tt.Frame()

	// Case 1: Default name -> switch to restore -> switch back to new restores manifest default name.
	if pc.reviewDisplayName.Peek() != defaultManifestName {
		t.Fatalf("expected initial reviewDisplayName %q, got %q", defaultManifestName, pc.reviewDisplayName.Peek())
	}
	pc.SelectReviewRestoreMode("restore")
	tt.Frame()
	if pc.reviewDisplayName.Peek() != "历史归档仓库" || pc.reviewRestoreSourceKey.Peek() != "r6-hist-src" {
		t.Fatalf("expected restore display name '历史归档仓库' & key 'r6-hist-src', got name=%q key=%q",
			pc.reviewDisplayName.Peek(), pc.reviewRestoreSourceKey.Peek())
	}
	pc.SelectReviewRestoreMode("new")
	tt.Frame()
	if pc.reviewDisplayName.Peek() != defaultManifestName {
		t.Fatalf("switching back to new retained historical name: got %q, want %q", pc.reviewDisplayName.Peek(), defaultManifestName)
	}
	if pc.reviewRestoreMode.Peek() != "new" || pc.reviewRestoreSourceKey.Peek() != "" {
		t.Fatalf("expected clean new mode, got mode=%q key=%q", pc.reviewRestoreMode.Peek(), pc.reviewRestoreSourceKey.Peek())
	}

	// Case 2: Custom name in new mode -> switch to restore -> switch back to new preserves custom name.
	pc.reviewDisplayName.Set("我的自定义新来源")
	tt.Frame()
	pc.SelectReviewRestoreSource("r6-hist-src")
	tt.Frame()
	if pc.reviewDisplayName.Peek() != "历史归档仓库" {
		t.Fatalf("expected restore display name '历史归档仓库', got %q", pc.reviewDisplayName.Peek())
	}
	pc.SelectReviewRestoreMode("new")
	tt.Frame()
	if pc.reviewDisplayName.Peek() != "我的自定义新来源" {
		t.Fatalf("expected custom new-mode display name '我的自定义新来源' preserved, got %q", pc.reviewDisplayName.Peek())
	}

	// Case 3: Switch to restore, then cancel review dialog -> ALL internal restore & display state cleared.
	pc.SelectReviewRestoreMode("restore")
	tt.Frame()
	pc.CancelReview()
	tt.Frame()

	if pc.reviewOpen.Peek() {
		t.Fatalf("expected review dialog closed after CancelReview")
	}
	if pc.reviewRestoreMode.Peek() != "new" {
		t.Fatalf("expected reviewRestoreMode reset to 'new' after cancel, got %q", pc.reviewRestoreMode.Peek())
	}
	if pc.reviewRestoreSourceKey.Peek() != "" {
		t.Fatalf("expected reviewRestoreSourceKey cleared after cancel, got %q", pc.reviewRestoreSourceKey.Peek())
	}
	if pc.reviewState.Peek() != nil {
		t.Fatalf("expected reviewState cleared after cancel")
	}
	if pc.reviewDisplayName.Peek() != "" || pc.reviewNewDisplayName != "" {
		t.Fatalf("expected review display names cleared after cancel, got sig=%q new=%q",
			pc.reviewDisplayName.Peek(), pc.reviewNewDisplayName)
	}
}

func TestPRB3R7DetailRefreshPendingCatchUpAcrossSuccessErrorAndCancel(t *testing.T) {
	seed12 := func(t *testing.T, svc *application.AppService, sourceKey, entityKey string) (entityID, msg10ID, msg12ID string) {
		t.Helper()
		for seq := 1; seq <= 12; seq++ {
			ch := domain.ObservationChangeUpdate
			if seq == 1 {
				ch = domain.ObservationChangeCreated
			}
			out := observeTestEntity(t, svc, sourceKey, entityKey, "open",
				fmt.Sprintf("r7-%s-%d", entityKey, seq),
				fmt.Sprintf("r7:%s:%d", entityKey, seq),
				ch,
				fmt.Sprintf("R7 Obs #%d", seq),
				fmt.Sprintf("R7_OBS_%d_BODY", seq),
				nil,
			)
			entityID = out.Entity.ID
			if seq == 10 {
				msg10ID = out.Message.ID
			}
			if seq == 12 {
				msg12ID = out.Message.ID
			}
		}
		return entityID, msg10ID, msg12ID
	}

	waitForEventBusPassToSkipDetail := func(t *testing.T, tt *mygoui.Tester, ctrl *inboxController) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			tt.Frame()
			if ctrl.detailRefreshPending.Load() && !ctrl.inboxReloadInFlight.Load() {
				return
			}
			select {
			case <-ctrl.asyncWakeCh:
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatalf("timed out waiting for EventBus refresh to finish list pass with detailRefreshPending=true (pending=%v inFlight=%v)",
			ctrl.detailRefreshPending.Load(), ctrl.inboxReloadInFlight.Load())
	}

	t.Run("success_preserves_historical_10_draft_and_catches_up_to_13", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		entityID, msg10ID, _ := seed12(t, svc, "src-r7-ok", "ent-r7-ok")

		var gate10 atomic.Bool
		entered10 := make(chan struct{}, 4)
		release10 := make(chan struct{})

		tt, view := mountObservableMainView(t, svc, MainViewOptions{
			getMessage: func(c context.Context, id string) (domain.MessageGetOutput, error) {
				if gate10.CompareAndSwap(true, false) && id == msg10ID {
					entered10 <- struct{}{}
					<-release10
				}
				return svc.GetMessage(c, id)
			},
		}, 1280, 800)
		ctrl := view.controller()

		if err := tt.Click("entity-row-" + entityID); err != nil {
			t.Fatalf("click entity: %v", err)
		}
		waitForInboxIdle(t, tt, view)

		// User types unsaved local summary draft while viewing #12.
		ctrl.editorSummary.Set("基于12号的本地未保存草稿")
		ctrl.OnSummaryInputChanged()
		tt.Frame()

		// Pause #10 query and click historical observation #10.
		gate10.Store(true)
		if err := tt.Click("obs-row-" + msg10ID); err != nil {
			t.Fatalf("click obs #10: %v", err)
		}
		<-entered10

		// While #10 navigation is in flight, server writes #13 -> triggers real EventBus refresh.
		obs13 := observeTestEntity(t, svc, "src-r7-ok", "ent-r7-ok", "closed", "r7-ok-13", "r7:ok:13",
			domain.ObservationChangeTerminal, "R7 Obs #13", "R7_OBS_13_BODY", nil)
		waitForEventBusPassToSkipDetail(t, tt, ctrl)

		// Release #10 query and wait until catch-up refresh completes cleanly.
		close(release10)
		waitForInboxIdle(t, tt, view)

		// Verify list updated to #13.
		listItems := ctrl.listState.Peek().entities
		if len(listItems) != 1 || listItems[0].ObservationSeq != 13 {
			t.Fatalf("expected list updated to #13, got %+v", listItems)
		}
		// Verify detail entity updated to #13 while viewing snapshot remains #10 and draft stays based on #12!
		det := ctrl.detail.Peek()
		if !det.loaded || det.entity.ObservationSeq != 13 || det.entity.HeadMessageID != obs13.Message.ID {
			t.Fatalf("expected detail entity caught up to #13 (%s), got seq=%d head=%s",
				obs13.Message.ID, det.entity.ObservationSeq, det.entity.HeadMessageID)
		}
		if det.viewingMessage.ID != msg10ID || ctrl.selectedMessageID.Peek() != msg10ID {
			t.Fatalf("expected viewing snapshot preserved on #10 (%s), got viewing=%s selected=%s",
				msg10ID, det.viewingMessage.ID, ctrl.selectedMessageID.Peek())
		}
		if !tt.HasText("R7_OBS_10_BODY") {
			t.Fatalf("expected body still displaying R7_OBS_10_BODY")
		}
		d := ctrl.drafts[entityID]
		if d == nil || d.BaseObservationSeq != 12 || d.SummaryText != "基于12号的本地未保存草稿" {
			t.Fatalf("expected local draft preserved with BaseObservationSeq=12, got %+v", d)
		}
		notice := ctrl.staleObservationNotice.Peek()
		if !strings.Contains(notice, "#13") || !strings.Contains(notice, "#12") {
			t.Fatalf("expected stale observation soft notice mentioning #13 and #12, got %q", notice)
		}
		if _, ok := tt.Find("stale-observation-banner"); !ok {
			t.Fatalf("expected stale-observation-banner visible")
		}

		// Click "返回最新观测" -> must jump precisely to #13 (NOT #12)!
		if err := tt.Click("返回最新观测"); err != nil {
			t.Fatalf("click 返回最新观测: %v", err)
		}
		waitForInboxIdle(t, tt, view)
		detAfterReturn := ctrl.detail.Peek()
		if detAfterReturn.viewingMessage.ID != obs13.Message.ID || ctrl.selectedMessageID.Peek() != obs13.Message.ID {
			t.Fatalf("expected 返回最新观测 to jump to #13 (%s), got viewing=%s selected=%s",
				obs13.Message.ID, detAfterReturn.viewingMessage.ID, ctrl.selectedMessageID.Peek())
		}
		if !tt.HasText("R7_OBS_13_BODY") {
			t.Fatalf("expected R7_OBS_13_BODY after 返回最新观测")
		}
	})

	t.Run("error_path_still_flushes_pending_refresh_to_13", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		entityID, msg10ID, msg12ID := seed12(t, svc, "src-r7-err", "ent-r7-err")

		var gate10Err atomic.Bool
		entered10 := make(chan struct{}, 4)
		release10 := make(chan struct{})

		tt, view := mountObservableMainView(t, svc, MainViewOptions{
			getMessage: func(c context.Context, id string) (domain.MessageGetOutput, error) {
				if gate10Err.CompareAndSwap(true, false) && id == msg10ID {
					entered10 <- struct{}{}
					<-release10
					return domain.MessageGetOutput{}, errors.New("simulated obs10 timeout")
				}
				return svc.GetMessage(c, id)
			},
		}, 1280, 800)
		ctrl := view.controller()

		if err := tt.Click("entity-row-" + entityID); err != nil {
			t.Fatalf("click entity: %v", err)
		}
		waitForInboxIdle(t, tt, view)

		ctrl.editorSummary.Set("失败路径保留草稿")
		ctrl.OnSummaryInputChanged()
		tt.Frame()

		gate10Err.Store(true)
		if err := tt.Click("obs-row-" + msg10ID); err != nil {
			t.Fatalf("click obs #10: %v", err)
		}
		<-entered10

		obs13 := observeTestEntity(t, svc, "src-r7-err", "ent-r7-err", "closed", "r7-err-13", "r7:err:13",
			domain.ObservationChangeTerminal, "R7 Err Obs #13", "R7_ERR_OBS_13_BODY", nil)
		waitForEventBusPassToSkipDetail(t, tt, ctrl)

		close(release10)
		waitForInboxIdle(t, tt, view)

		det := ctrl.detail.Peek()
		if !det.loaded || det.entity.ObservationSeq != 13 || det.entity.HeadMessageID != obs13.Message.ID {
			t.Fatalf("expected detail entity caught up to #13 after failed obs #10 switch, got seq=%d head=%s",
				det.entity.ObservationSeq, det.entity.HeadMessageID)
		}
		if det.viewingMessage.ID != msg12ID || ctrl.selectedMessageID.Peek() != msg12ID {
			t.Fatalf("expected viewing snapshot restored to #12 after #10 error, got viewing=%s selected=%s",
				det.viewingMessage.ID, ctrl.selectedMessageID.Peek())
		}
		if !strings.Contains(ctrl.actionError.Peek(), "加载历史观测快照失败") {
			t.Fatalf("expected actionError to surface #10 failure, got %q", ctrl.actionError.Peek())
		}
		if !strings.Contains(ctrl.staleObservationNotice.Peek(), "#13") {
			t.Fatalf("expected staleObservationNotice mentioning #13 after error catch-up, got %q", ctrl.staleObservationNotice.Peek())
		}
	})

	t.Run("cancel_path_12_to_10_to_12_flushes_pending_refresh_to_13", func(t *testing.T) {
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		entityID, msg10ID, msg12ID := seed12(t, svc, "src-r7-cancel", "ent-r7-cancel")

		var gate10 atomic.Bool
		entered10 := make(chan struct{}, 4)
		release10 := make(chan struct{})

		tt, view := mountObservableMainView(t, svc, MainViewOptions{
			getMessage: func(c context.Context, id string) (domain.MessageGetOutput, error) {
				if gate10.CompareAndSwap(true, false) && id == msg10ID {
					entered10 <- struct{}{}
					<-release10
				}
				return svc.GetMessage(c, id)
			},
		}, 1280, 800)
		ctrl := view.controller()

		if err := tt.Click("entity-row-" + entityID); err != nil {
			t.Fatalf("click entity: %v", err)
		}
		waitForInboxIdle(t, tt, view)

		ctrl.editorSummary.Set("取消路径保留草稿")
		ctrl.OnSummaryInputChanged()
		tt.Frame()

		gate10.Store(true)
		ctrl.SelectObservation(msg10ID)
		<-entered10

		obs13 := observeTestEntity(t, svc, "src-r7-cancel", "ent-r7-cancel", "closed", "r7-cancel-13", "r7:cancel:13",
			domain.ObservationChangeTerminal, "R7 Cancel Obs #13", "R7_CANCEL_OBS_13_BODY", nil)
		waitForEventBusPassToSkipDetail(t, tt, ctrl)

		// Cancel in-flight #10 by clicking back to already-rendered #12 -> must flush pending catch-up to #13!
		ctrl.SelectObservation(msg12ID)
		close(release10)
		waitForInboxIdle(t, tt, view)

		det := ctrl.detail.Peek()
		if !det.loaded || det.entity.ObservationSeq != 13 || det.entity.HeadMessageID != obs13.Message.ID {
			t.Fatalf("expected detail entity caught up to #13 after cancel #12->#10->#12, got seq=%d head=%s",
				det.entity.ObservationSeq, det.entity.HeadMessageID)
		}
		if det.viewingMessage.ID != msg12ID || ctrl.selectedMessageID.Peek() != msg12ID {
			t.Fatalf("expected viewing snapshot to remain #12 (not late #10), got viewing=%s selected=%s",
				det.viewingMessage.ID, ctrl.selectedMessageID.Peek())
		}
		if !strings.Contains(ctrl.staleObservationNotice.Peek(), "#13") {
			t.Fatalf("expected staleObservationNotice mentioning #13 after cancel catch-up, got %q", ctrl.staleObservationNotice.Peek())
		}
		if d := ctrl.drafts[entityID]; d == nil || d.BaseObservationSeq != 12 || d.SummaryText != "取消路径保留草稿" {
			t.Fatalf("expected draft preserved on cancel catch-up, got %+v", d)
		}
	})
}
