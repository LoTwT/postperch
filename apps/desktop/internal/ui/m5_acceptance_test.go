package ui

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/MoeForge/moejs"
	mygoui "github.com/egoist/mygo/ui"
)

func TestM5StartupMilestonesF15(t *testing.T) {
	var (
		logMu sync.Mutex
		logs  []string
	)
	boot := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	tracker := NewStartupTracker(boot, func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	})

	dCore := tracker.MarkCoreReady(boot.Add(18 * time.Millisecond))
	dCoreRepeat := tracker.MarkCoreReady(boot.Add(99 * time.Millisecond))
	if dCore != 18*time.Millisecond || dCoreRepeat != dCore {
		t.Fatalf("core_ready expected idempotent 18ms, got first=%v repeat=%v", dCore, dCoreRepeat)
	}

	dWin := tracker.MarkWindowReady(boot.Add(420 * time.Millisecond))
	if dWin != 420*time.Millisecond {
		t.Fatalf("window_ready = %v, want 420ms", dWin)
	}

	svc := newPR4cTestAppService(t, nil)
	readyCh := make(chan int, 1)
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		Startup: tracker,
		OnInitialInboxReady: func(loadedMessages int) {
			tracker.MarkFirstInteractive(boot.Add(510*time.Millisecond), loadedMessages)
			readyCh <- loadedMessages
		},
	}), 1280, 800)
	tt.Frame()

	select {
	case loaded := <-readyCh:
		if loaded != 0 {
			t.Fatalf("expected 0 initial messages on fresh DB, got %d", loaded)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for OnInitialInboxReady callback")
	}

	snap := tracker.Snapshot()
	if !snap.CoreReadySet || !snap.WindowReadySet || !snap.FirstInteractiveOK {
		t.Fatalf("expected all 3 F15 milestones recorded, got %+v", snap)
	}
	if !(snap.CoreReady <= snap.WindowReady && snap.WindowReady <= snap.FirstInteractive) {
		t.Fatalf("expected core_ready <= window_ready <= first_interactive, got %+v", snap)
	}

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	for _, want := range []string{
		"milestone=core_ready elapsed_ms=18",
		"milestone=window_ready elapsed_ms=420",
		"milestone=first_interactive elapsed_ms=510 loaded_messages=0",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected F15 log containing %q, got:\n%s", want, joined)
		}
	}

	// Verify Diagnostics view surfaces startup summary cleanly without leaking internal terms.
	if err := tt.Click("nav-运行诊断"); err != nil {
		t.Fatalf("click nav-运行诊断: %v", err)
	}
	tt.Frame()
	if !tt.HasText("启动里程碑") || !tt.HasText("核心 18 ms · 窗口 420 ms · 可交互 510 ms") {
		t.Fatalf("expected startup milestone summary in diagnostics view, got texts: %v", tt.Texts())
	}
	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)
}

func TestM5StartupFirstInteractiveErrorGatingAndOrderR3(t *testing.T) {
	ctx := context.Background()

	// 1. Initial ListMessages fails -> first_interactive MUST NOT fire even after window_ready.
	//    When subsequent retry refresh succeeds -> first_interactive fires ONCE with exact loaded count.
	svc := newPR4cTestAppService(t, nil)
	for i := 1; i <= 2; i++ {
		if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "r3-src",
			ExternalID:  fmt.Sprintf("r3-msg-%d", i),
			Kind:        "article",
			Title:       fmt.Sprintf("R3 Message %d", i),
			Content:     "Body",
			ContentType: domain.ContentTypePlain,
		}); err != nil {
			t.Fatalf("CreateMessage(%d): %v", i, err)
		}
	}

	var (
		logMu     sync.Mutex
		logs      []string
		failFirst atomic.Bool
	)
	failFirst.Store(true)

	boot := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	tracker := NewStartupTracker(boot, func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	})
	tracker.MarkCoreReady(boot.Add(15 * time.Millisecond))

	coord := NewStartupCoordinator(tracker, func(fn func()) { fn() })
	var fakeNowMu sync.Mutex
	fakeNow := boot.Add(200 * time.Millisecond)
	coord.now = func() time.Time {
		fakeNowMu.Lock()
		defer fakeNowMu.Unlock()
		return fakeNow
	}

	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		Startup:             tracker,
		OnInitialInboxReady: coord.NotifyInboxReady,
		listEntities: func(c context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
			if failFirst.Load() {
				return domain.EntityListOutput{}, errors.New("simulated sqlite busy")
			}
			return svc.ListEntities(c, in)
		},
	}), 1280, 800)
	tt.Frame()

	// window_ready arrives while initial inbox query is in error state -> MUST NOT fire first_interactive.
	coord.NotifyWindowReady()
	tt.Frame()
	if snap := tracker.Snapshot(); !snap.WindowReadySet || snap.FirstInteractiveOK {
		t.Fatalf("first_interactive must NOT fire while initial inbox query failed, got %+v", snap)
	}
	if !tt.HasText("读取收件箱失败") {
		t.Fatalf("expected inbox error view on failed initial query, texts: %v", tt.Texts())
	}

	// Clear injected error and click "重试" -> first successful query fires first_interactive ONCE with loaded=2.
	failFirst.Store(false)
	fakeNowMu.Lock()
	fakeNow = boot.Add(340 * time.Millisecond)
	fakeNowMu.Unlock()
	if err := tt.Click("重试"); err != nil {
		t.Fatalf("click 重试: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	snap := tracker.Snapshot()
	if !snap.FirstInteractiveOK || snap.LoadedMessages != 2 || snap.FirstInteractive != 340*time.Millisecond {
		t.Fatalf("expected first_interactive=340ms loaded=2 after recovery refresh, got %+v", snap)
	}

	// Duplicate callbacks & subsequent refreshes must remain strictly idempotent (never overwrite).
	fakeNowMu.Lock()
	fakeNow = boot.Add(999 * time.Millisecond)
	fakeNowMu.Unlock()
	coord.NotifyWindowReady()
	coord.NotifyInboxReady(99)
	tracker.MarkFirstInteractive(boot.Add(999*time.Millisecond), 99)

	snapAfter := tracker.Snapshot()
	if snapAfter.FirstInteractive != 340*time.Millisecond || snapAfter.LoadedMessages != 2 || snapAfter.WindowReady != 200*time.Millisecond {
		t.Fatalf("duplicate callbacks overwrote F15 milestones: before=%+v after=%+v", snap, snapAfter)
	}
	logMu.Lock()
	firstInteractiveLogs := 0
	for _, line := range logs {
		if strings.Contains(line, "milestone=first_interactive") {
			firstInteractiveLogs++
		}
	}
	logMu.Unlock()
	if firstInteractiveLogs != 1 {
		t.Fatalf("expected exactly 1 first_interactive log line, got %d (%v)", firstInteractiveLogs, logs)
	}

	// 2. Non-empty initial list succeeds immediately & test BOTH coordination orders:
	//    Order A: window_ready before inbox_ready; Order B: inbox_ready before window_ready.
	for _, order := range []string{"window_then_inbox", "inbox_then_window"} {
		t.Run(order, func(t *testing.T) {
			var lines []string
			tr := NewStartupTracker(boot, func(format string, args ...any) {
				lines = append(lines, fmt.Sprintf(format, args...))
			})
			tr.MarkCoreReady(boot.Add(10 * time.Millisecond))

			c := NewStartupCoordinator(tr, func(fn func()) { fn() })
			curTime := boot.Add(100 * time.Millisecond)
			c.now = func() time.Time { return curTime }

			if order == "window_then_inbox" {
				c.NotifyWindowReady()
				if tr.Snapshot().FirstInteractiveOK {
					t.Fatalf("first_interactive must wait for inbox_ready")
				}
				curTime = boot.Add(150 * time.Millisecond)
				c.NotifyInboxReady(5)
			} else {
				c.NotifyInboxReady(5)
				if tr.Snapshot().FirstInteractiveOK || tr.Snapshot().WindowReadySet {
					t.Fatalf("first_interactive must wait for window_ready")
				}
				curTime = boot.Add(150 * time.Millisecond)
				c.NotifyWindowReady()
			}

			s := tr.Snapshot()
			if !s.WindowReadySet || !s.FirstInteractiveOK || s.LoadedMessages != 5 {
				t.Fatalf("order=%s unexpected snapshot: %+v", order, s)
			}
			if !(s.CoreReady <= s.WindowReady && s.WindowReady <= s.FirstInteractive) {
				t.Fatalf("order=%s non-monotonic milestones: %+v", order, s)
			}
			// Idempotency check
			curTime = boot.Add(500 * time.Millisecond)
			c.NotifyWindowReady()
			c.NotifyInboxReady(77)
			if s2 := tr.Snapshot(); s2 != s {
				t.Fatalf("order=%s duplicate notifications mutated snapshot: %+v vs %+v", order, s, s2)
			}
		})
	}
}

func resolveM5TSInteropDepsWith(
	desktopDir string,
	getenv func(string) string,
	lookPath func(string) (string, error),
) (nodeBin, sdkBase string, checked []string, err error) {
	nodeBin, err = lookPath("node")
	if err != nil {
		return "", "", nil, fmt.Errorf("node binary not found in PATH: %w", err)
	}

	var candidates []string
	if envDir := strings.TrimSpace(getenv("POSTPERCH_MCP_SDK_DIR")); envDir != "" {
		cleanEnv := filepath.Clean(envDir)
		candidates = append(candidates,
			filepath.Join(cleanEnv, "dist", "esm"),
			cleanEnv,
			filepath.Join(cleanEnv, "@modelcontextprotocol", "sdk", "dist", "esm"),
		)
	}
	candidates = append(candidates,
		filepath.Join(desktopDir, "testdata", "ts-interop", "node_modules", "@modelcontextprotocol", "sdk", "dist", "esm"),
	)

	for _, cand := range candidates {
		clean := filepath.Clean(cand)
		checked = append(checked, clean)
		if _, statErr := os.Stat(filepath.Join(clean, "client", "streamableHttp.js")); statErr == nil {
			if _, idxErr := os.Stat(filepath.Join(clean, "client", "index.js")); idxErr == nil {
				if _, typesErr := os.Stat(filepath.Join(clean, "types.js")); typesErr == nil {
					return nodeBin, clean, checked, nil
				}
			}
		}
	}
	return "", "", checked, fmt.Errorf("@modelcontextprotocol/sdk not found (checked: %s)", strings.Join(checked, ", "))
}

func resolveM5TSInteropDeps(t *testing.T, desktopDir string) (nodeBin, sdkBase string, ok bool) {
	t.Helper()
	requireInterop := strings.TrimSpace(os.Getenv("POSTPERCH_REQUIRE_TS_INTEROP")) == "1"

	nodeBin, sdkBase, _, err := resolveM5TSInteropDepsWith(desktopDir, os.Getenv, exec.LookPath)
	if err == nil {
		return nodeBin, sdkBase, true
	}

	if requireInterop {
		t.Fatalf("POSTPERCH_REQUIRE_TS_INTEROP=1: %v (run \"pnpm install --frozen-lockfile\" in apps/desktop/testdata/ts-interop or set POSTPERCH_MCP_SDK_DIR)", err)
	}
	t.Skipf("skipping M5 real TS MCP client interop subtest: %v (set POSTPERCH_MCP_SDK_DIR or run \"pnpm install --frozen-lockfile\" in apps/desktop/testdata/ts-interop; set POSTPERCH_REQUIRE_TS_INTEROP=1 to fail instead of skip)", err)
	return "", "", false
}

func TestResolveM5TSInteropDepsPriorityAndNoRootFallback(t *testing.T) {
	t.Parallel()

	mkSDK := func(t *testing.T, esmDir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(esmDir, "client"), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", esmDir, err)
		}
		for _, rel := range []string{
			filepath.Join("client", "streamableHttp.js"),
			filepath.Join("client", "index.js"),
			"types.js",
		} {
			if err := os.WriteFile(filepath.Join(esmDir, rel), []byte("export {}\n"), 0o600); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}
	}

	repoDir := t.TempDir()
	desktopDir := filepath.Join(repoDir, "apps", "desktop")
	if err := os.MkdirAll(desktopDir, 0o755); err != nil {
		t.Fatalf("mkdir desktopDir: %v", err)
	}

	fakeLookPath := func(name string) (string, error) { return "/usr/local/bin/" + name, nil }
	missingNode := func(string) (string, error) { return "", exec.ErrNotFound }

	if _, _, _, err := resolveM5TSInteropDepsWith(desktopDir, func(string) string { return "" }, missingNode); err == nil {
		t.Fatalf("expected error when node is missing")
	}

	// Legacy repo root node_modules must NOT be used as a fallback.
	rootESM := filepath.Join(repoDir, "node_modules", "@modelcontextprotocol", "sdk", "dist", "esm")
	mkSDK(t, rootESM)
	if _, got, _, err := resolveM5TSInteropDepsWith(desktopDir, func(string) string { return "" }, fakeLookPath); err == nil {
		t.Fatalf("legacy repo root node_modules must not be used as fallback, got %q", got)
	}

	// Standalone apps/desktop/testdata/ts-interop/node_modules resolves cleanly.
	testdataESM := filepath.Join(desktopDir, "testdata", "ts-interop", "node_modules", "@modelcontextprotocol", "sdk", "dist", "esm")
	mkSDK(t, testdataESM)
	_, got, _, err := resolveM5TSInteropDepsWith(desktopDir, func(string) string { return "" }, fakeLookPath)
	if err != nil || got != testdataESM {
		t.Fatalf("testdata priority: got (%q, %v), want (%q, nil)", got, err, testdataESM)
	}

	// POSTPERCH_MCP_SDK_DIR overrides testdata/ts-interop/node_modules.
	envPkgDir := filepath.Join(t.TempDir(), "custom-sdk")
	envESM := filepath.Join(envPkgDir, "dist", "esm")
	mkSDK(t, envESM)
	_, got, _, err = resolveM5TSInteropDepsWith(desktopDir, func(k string) string {
		if k == "POSTPERCH_MCP_SDK_DIR" {
			return envPkgDir
		}
		return ""
	}, fakeLookPath)
	if err != nil || got != envESM {
		t.Fatalf("env priority: got (%q, %v), want (%q, nil)", got, err, envESM)
	}
}

func TestM5FullBaseEndToEndAcceptance(t *testing.T) {
	if moejs.JITEnabled() {
		t.Fatalf("moejs JIT must be disabled (pure Go interpreter invariant)")
	}

	desktopDir := filepath.Clean(filepath.Join("..", ".."))
	desktopVersion, err := buildinfo.ReadDesktopVersion(desktopDir)
	if err != nil {
		t.Fatalf("ReadDesktopVersion: %v", err)
	}
	shortVersion, err := buildinfo.ShortBundleVersion(desktopVersion)
	if err != nil {
		t.Fatalf("ShortBundleVersion(%q): %v", desktopVersion, err)
	}

	ctx := context.Background()
	dataDir := t.TempDir()
	sharedKeychain := newMemKeychain()

	// 1. Mock local feed for external Canary Source (supports multiple batches for live push).
	var feedStage atomic.Int32
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("probe") == "1" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		if feedStage.Load() == 0 {
			_, _ = w.Write([]byte(`{
				"items": [
					{
						"external_id": "m5-agent-target",
						"kind": "article",
						"title": "M5 Agent Triage Candidate",
						"content": "Ingested via real UI canary-source import for MCP Agent triage and webhook delivery.",
						"content_type": "text/plain"
					},
					{
						"external_id": "m5-human-protected",
						"kind": "alert",
						"title": "M5 Human Protected Item",
						"content": "Triaged by human; external MCP Agent must not overwrite.",
						"content_type": "text/plain"
					}
				],
				"next_cursor": "m5-cursor-1",
				"next_delay_ms": 3600000
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"items": [
				{
					"external_id": "m5-live-push-item",
					"kind": "note",
					"title": "M5 Live SSE Push Item",
					"content": "Triggers real-time postperch://inbox resources/updated to TS MCP client.",
					"content_type": "text/plain"
				}
			],
			"next_cursor": "m5-cursor-2",
			"next_delay_ms": 3600000
		}`))
	}))
	defer feedSrv.Close()

	// 2. Mock local webhook for external Canary Target (validates F19 snake_case delivery_id, HMAC, Bearer).
	webhookToken := randomTestSecret(t, "m5_tok")
	hmacSecret := randomTestSecret(t, "m5_hmac")

	type webhookCapture struct {
		authHeader     string
		sigHeader      string
		deliveryHeader string
		body           []byte
	}
	captureCh := make(chan webhookCapture, 8)
	var webhookPostHits atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		rawBody, _ := io.ReadAll(r.Body)
		webhookPostHits.Add(1)
		captureCh <- webhookCapture{
			authHeader:     r.Header.Get("Authorization"),
			sigHeader:      r.Header.Get("X-PostPerch-Signature-256"),
			deliveryHeader: r.Header.Get("X-PostPerch-Delivery-Id"),
			body:           rawBody,
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":true}`))
	}))
	defer webhookSrv.Close()

	newSvc := func() *application.AppService {
		t.Helper()
		svc, err := application.NewAppService(ctx, application.Options{
			BuildInfo: &buildinfo.Info{
				ProductVersion: desktopVersion,
				ShortVersion:   shortVersion,
				CommitSHA:      "m5-e2e-test",
				Injected:       true,
			},
			Paths:          application.PathOptions{DataDir: dataDir},
			SecretsOptions: secrets.Options{Keychain: sharedKeychain},
			Power:          application.NoopPowerController{},
			Autostart:      &controllableAutostart{},
			LeaseTTL:       4 * time.Second,
			PluginSchedulerOptions: &scheduler.ManagerOptions{
				DefaultPollInterval: 1 * time.Hour,
				MinPollDelay:        15 * time.Millisecond,
				MaxPollDelay:        5 * time.Minute,
				ResumeJitterMax:     20 * time.Millisecond,
			},
		})
		if err != nil {
			t.Fatalf("NewAppService: %v", err)
		}
		return svc
	}

	svc := newSvc()
	closedFirst := false
	t.Cleanup(func() {
		if !closedFirst {
			_ = svc.Close()
		}
	})

	// Step A: Fresh empty DB + zero built-in Canary plugins (§5.3).
	initialPlugins, err := svc.ListPlugins(ctx, nil)
	if err != nil {
		t.Fatalf("ListPlugins(fresh): %v", err)
	}
	if len(initialPlugins) != 0 {
		t.Fatalf("fresh production DB must have 0 built-in plugins, got %d", len(initialPlugins))
	}
	initialMsgs, err := svc.ListMessages(ctx, domain.MessageListInput{})
	if err != nil {
		t.Fatalf("ListMessages(fresh): %v", err)
	}
	if len(initialMsgs.Messages) != 0 {
		t.Fatalf("fresh DB must have 0 messages, got %d", len(initialMsgs.Messages))
	}

	canarySourcePath := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	canaryTargetPath := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-target.ts"))
	pickedPath := canarySourcePath

	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{
		PickPluginFile: func() (string, error) { return pickedPath, nil },
	}), 1280, 800)

	if !tt.HasText("尚未安装来源插件") {
		t.Fatalf("expected honest onboarding empty state, got texts: %v", tt.Texts())
	}

	// Step B: Import external canary-source.ts via real Plugins Management UI -> Approve -> SyncNow -> Inbox refresh.
	if err := tt.Click("empty-goto-plugins-btn"); err != nil {
		t.Fatalf("click empty-goto-plugins-btn: %v", err)
	}
	tt.Frame()
	if !tt.HasText("尚未安装任何插件") {
		t.Fatalf("expected empty plugins view, got texts: %v", tt.Texts())
	}

	if err := tt.Click("选择本地插件文件"); err != nil {
		t.Fatalf("click 选择本地插件文件: %v", err)
	}
	tt.Frame()
	if !tt.HasText("静态权限审查与授权确认") || !tt.HasText("Canary Source") {
		t.Fatalf("expected static permission review dialog for Canary Source, got texts: %v", tt.Texts())
	}
	if err := tt.Focus("review-cfg-feed_url"); err != nil {
		t.Fatalf("focus review-cfg-feed_url: %v", err)
	}
	tt.Type(feedSrv.URL + "/feed")
	if err := tt.Click("确认本机回环风险勾选框"); err != nil {
		t.Fatalf("click loopback risk checkbox: %v", err)
	}
	tt.Frame()
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装(source): %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	if err := tt.Click("plugin-sync-now"); err != nil {
		t.Fatalf("click plugin-sync-now: %v", err)
	}
	tt.Frame()

	// Wait for 2 messages committed in SQLite.
	deadline := time.Now().Add(4 * time.Second)
	var msgs []domain.Message
	for time.Now().Before(deadline) {
		out, err := svc.ListMessages(ctx, domain.MessageListInput{})
		if err != nil {
			t.Fatalf("ListMessages after SyncNow: %v", err)
		}
		if len(out.Messages) == 2 {
			msgs = out.Messages
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages ingested from canary-source SyncNow, got %d", len(msgs))
	}

	var agentMsg, humanMsg domain.Message
	for _, m := range msgs {
		switch m.ExternalID {
		case "m5-agent-target":
			agentMsg = m
		case "m5-human-protected":
			humanMsg = m
		}
	}
	if agentMsg.ID == "" || humanMsg.ID == "" {
		t.Fatalf("expected both m5-agent-target and m5-human-protected messages, got %+v", msgs)
	}

	// Verify Inbox refreshed automatically.
	if err := tt.Click("nav-待分拣"); err != nil {
		t.Fatalf("click nav-待分拣: %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	if !tt.HasText("M5 Agent Triage Candidate") || !tt.HasText("M5 Human Protected Item") {
		t.Fatalf("expected ingested Canary messages in Inbox UI, got texts: %v", tt.Texts())
	}

	// Mark humanMsg as triaged by human so external MCP Agent protection is exercised end-to-end.
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        humanMsg.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("human archived"),
	}); err != nil {
		t.Fatalf("human TriageMessage: %v", err)
	}

	// Step C: Enable External MCP via real MCP Settings UI -> Real TS @modelcontextprotocol/sdk Client interop -> Rotate Token via UI.
	if err := tt.Click("nav-MCP 接入"); err != nil {
		t.Fatalf("click nav-MCP 接入: %v", err)
	}
	tt.Frame()
	if err := tt.Click("mcp-toggle-btn"); err != nil {
		t.Fatalf("click mcp-toggle-btn: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	mcpStatus := svc.MCPStatus()
	if !mcpStatus.Enabled || mcpStatus.Endpoint == "" {
		t.Fatalf("expected external MCP enabled via UI, got %+v", mcpStatus)
	}
	token1, err := svc.MCP().Token()
	if err != nil || token1 == "" {
		t.Fatalf("read initial MCP token: %v", err)
	}

	// External TS @modelcontextprotocol/sdk Client interop is gated into a dedicated subtest
	// so all pure-Go M5 acceptance steps (A, B, MCP UI enable/rotate, D, E) still execute in
	// pure-Go environments without node_modules, while POSTPERCH_REQUIRE_TS_INTEROP=1 enforces it.
	tsInteropRan := false
	t.Run("ExternalTypeScriptMCPClientInterop", func(t *testing.T) {
		nodeBin, sdkBase, ok := resolveM5TSInteropDeps(t, desktopDir)
		if !ok {
			return
		}

		// Coordinate UI-triggered token rotation cleanly on the test main goroutine (F18).
		rotateReqCh := make(chan chan string, 1)
		srcInstances, err := svc.ListPlugins(ctx, domain.Ptr(domain.PluginKindSource))
		if err != nil || len(srcInstances) != 1 {
			t.Fatalf("ListPlugins(source): len=%d err=%v", len(srcInstances), err)
		}
		srcInstID := srcInstances[0].InstanceID

		controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/trigger-live-sync":
				feedStage.Store(1)
				if _, err := svc.SyncPluginNow(r.Context(), srcInstID); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			case "/rotate-via-ui":
				replyCh := make(chan string, 1)
				rotateReqCh <- replyCh
				select {
				case newTok := <-replyCh:
					_ = json.NewEncoder(w).Encode(map[string]string{"token": newTok})
				case <-r.Context().Done():
					http.Error(w, "rotate timeout", http.StatusGatewayTimeout)
				}
			case "/mcp-state":
				st := svc.MCPStatus()
				_ = json.NewEncoder(w).Encode(map[string]int{
					"active_sessions":      st.ActiveSessions,
					"active_subscriptions": st.ActiveSubscriptions,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer controlSrv.Close()

		scriptPath := filepath.Join(t.TempDir(), "m5-ts-mcp-acceptance.mjs")
		if err := os.WriteFile(scriptPath, []byte(m5TSMCPClientScript), 0o600); err != nil {
			t.Fatalf("write m5 TS MCP script: %v", err)
		}

		nodeCtx, nodeCancel := context.WithTimeout(ctx, 20*time.Second)
		defer nodeCancel()
		cmd := exec.CommandContext(nodeCtx, nodeBin, scriptPath)
		cmd.Env = append(os.Environ(),
			"SDK_BASE="+sdkBase,
			"MCP_ENDPOINT="+mcpStatus.Endpoint,
			"MCP_TOKEN="+token1,
			"CONTROL_URL="+controlSrv.URL,
			"AGENT_MSG_ID="+agentMsg.ID,
			"AGENT_ENTITY_ID="+agentMsg.EntityID,
			"HUMAN_MSG_ID="+humanMsg.ID,
			"HUMAN_ENTITY_ID="+humanMsg.EntityID,
			"EXPECTED_VERSION="+desktopVersion,
		)

		type cmdRes struct {
			out []byte
			err error
		}
		nodeDoneCh := make(chan cmdRes, 1)
		go func() {
			out, err := cmd.CombinedOutput()
			nodeDoneCh <- cmdRes{out: out, err: err}
		}()

		// Handle UI token rotation request on the main test goroutine until Node finishes (F18).
		var nodeResult cmdRes
		uiRotated := false
		for {
			select {
			case replyCh := <-rotateReqCh:
				if err := tt.Click("mcp-rotate-token-btn"); err != nil {
					t.Fatalf("click mcp-rotate-token-btn: %v", err)
				}
				tt.Frame()
				if err := tt.Click("确认轮换令牌"); err != nil {
					t.Fatalf("click 确认轮换令牌: %v", err)
				}
				if !waitForUIText(tt, "令牌已轮换", 3*time.Second) {
					t.Fatalf("timed out waiting for async MCP token rotation; texts=%v", tt.Texts())
				}
				tok2, err := svc.MCP().Token()
				if err != nil || tok2 == "" || tok2 == token1 {
					t.Fatalf("expected distinct rotated MCP token, err=%v", err)
				}
				uiRotated = true
				replyCh <- tok2
			case nodeResult = <-nodeDoneCh:
				goto nodeFinished
			case <-time.After(22 * time.Second):
				t.Fatalf("F18: timed out waiting for real TS MCP client acceptance script")
			}
		}
	nodeFinished:
		if nodeResult.err != nil {
			t.Fatalf("real TS MCP client M5 acceptance failed: %v\noutput:\n%s", nodeResult.err, string(nodeResult.out))
		}
		if !uiRotated {
			t.Fatalf("expected MCP token rotation to be triggered through real UI")
		}
		if !strings.Contains(string(nodeResult.out), "M5_TS_MCP_OK") {
			t.Fatalf("missing M5_TS_MCP_OK marker in TS client output:\n%s", string(nodeResult.out))
		}
		tsInteropRan = true
	})
	if t.Failed() {
		return
	}

	if !tsInteropRan {
		// Pure-Go fallback when external TS SDK subtest was skipped: still verify UI token rotation
		// and triage agentMsg so Steps D & E execute completely in pure-Go environments.
		if err := tt.Click("mcp-rotate-token-btn"); err != nil {
			t.Fatalf("click mcp-rotate-token-btn (pure-Go): %v", err)
		}
		tt.Frame()
		if err := tt.Click("确认轮换令牌"); err != nil {
			t.Fatalf("click 确认轮换令牌 (pure-Go): %v", err)
		}
		if !waitForUIText(tt, "令牌已轮换", 3*time.Second) {
			t.Fatalf("timed out waiting for async MCP token rotation (pure-Go); texts=%v", tt.Texts())
		}
		tok2, err := svc.MCP().Token()
		if err != nil || tok2 == "" || tok2 == token1 {
			t.Fatalf("expected distinct rotated MCP token (pure-Go), err=%v", err)
		}
		if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
			MessageID:        agentMsg.ID,
			TriageStatus:     domain.TriageStatusTriaged,
			Actor:            domain.TriageActorAgent,
			ExpectedRevision: 0,
			Summary:          domain.Set("M5 pure-Go agent triaged for delivery"),
			Labels:           domain.Set([]string{"m5-agent", "ready"}),
		}); err != nil {
			t.Fatalf("pure-Go agent TriageMessage: %v", err)
		}
	}

	// Verify agentMsg was triaged by agent to "triaged" (triage_revision=1).
	triagedDetail, err := svc.GetMessage(ctx, agentMsg.ID)
	if err != nil {
		t.Fatalf("GetMessage(agentMsg): %v", err)
	}
	if triagedDetail.Message.TriageStatus != domain.TriageStatusTriaged ||
		triagedDetail.Message.TriagedBy == nil ||
		*triagedDetail.Message.TriagedBy != domain.TriageActorAgent {
		t.Fatalf("expected agentMsg triaged by agent, got %+v", triagedDetail.Message)
	}

	// Step D: Import external canary-target.ts via real Plugins UI -> Approve -> Dispatch from Inbox Detail UI -> Deliveries View.
	pickedPath = canaryTargetPath
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if err := tt.Click("导入插件"); err != nil {
		t.Fatalf("click 导入插件(target): %v", err)
	}
	tt.Frame()
	if !tt.HasText("Canary Target") || !tt.HasText("本机回环地址访问风险提示") {
		t.Fatalf("expected static review modal for Canary Target, got texts: %v", tt.Texts())
	}
	if err := tt.Focus("review-cfg-webhook_url"); err != nil {
		t.Fatalf("focus review-cfg-webhook_url: %v", err)
	}
	tt.Type(webhookSrv.URL + "/hook")
	if err := tt.Focus("review-secret-webhook_token"); err != nil {
		t.Fatalf("focus review-secret-webhook_token: %v", err)
	}
	tt.Type(webhookToken)
	if err := tt.Focus("review-secret-hmac_secret"); err != nil {
		t.Fatalf("focus review-secret-hmac_secret: %v", err)
	}
	tt.Type(hmacSecret)
	if err := tt.Click("确认本机回环风险勾选框"); err != nil {
		t.Fatalf("click loopback risk checkbox(target): %v", err)
	}
	tt.Frame()
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装(target): %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	assertNoForbiddenInternalCopy(t, tt, webhookToken, hmacSecret)

	// Navigate to "跟进中" (Agent-triaged message), open it, and dispatch via real Inbox Detail UI.
	if err := tt.Click("nav-跟进中"); err != nil {
		t.Fatalf("click nav-跟进中: %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	if err := tt.Click("M5 Agent Triage Candidate"); err != nil {
		t.Fatalf("select M5 Agent Triage Candidate: %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	if err := tt.Click("发起外发"); err != nil {
		t.Fatalf("click 发起外发: %v", err)
	}
	tt.Frame()

	// Wait for webhook capture with bounded timeout (F18) and verify F19 snake_case delivery_id, HMAC, Bearer.
	var cap webhookCapture
	select {
	case cap = <-captureCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("F18: timed out waiting for Canary Target webhook request")
	}

	if cap.authHeader != "Bearer "+webhookToken {
		t.Fatalf("5-tuple Bearer injection mismatch: got %q", cap.authHeader)
	}
	if cap.deliveryHeader == "" {
		t.Fatalf("missing X-PostPerch-Delivery-Id header")
	}
	var payload map[string]any
	if err := json.Unmarshal(cap.body, &payload); err != nil {
		t.Fatalf("unmarshal webhook JSON body: %v", err)
	}
	if payload["delivery_id"] != cap.deliveryHeader {
		t.Fatalf("F19: snake_case delivery_id=%v != header %q", payload["delivery_id"], cap.deliveryHeader)
	}
	if _, hasCamel := payload["deliveryId"]; hasCamel {
		t.Fatalf("F19: webhook payload must not contain camelCase deliveryId")
	}
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac.Write(cap.body)
	wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if cap.sigHeader != wantSig {
		t.Fatalf("HMAC-SHA256 mismatch: got %q, want %q", cap.sigHeader, wantSig)
	}

	// Verify SQLite delivery reaches delivered state.
	delDeadline := time.Now().Add(5 * time.Second)
	var finalDel domain.Delivery
	for time.Now().Before(delDeadline) {
		finalDel, err = svc.GetDelivery(ctx, cap.deliveryHeader)
		if err != nil {
			t.Fatalf("GetDelivery(%s): %v", cap.deliveryHeader, err)
		}
		if finalDel.Status == domain.DeliveryStatusDelivered {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalDel.Status != domain.DeliveryStatusDelivered {
		t.Fatalf("expected delivery %s status=delivered, got %q", finalDel.ID, finalDel.Status)
	}

	// Verify Deliveries view shows the delivered record under "状态筛选-delivered".
	if err := tt.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录: %v", err)
	}
	tt.Frame()
	if err := tt.Click("状态筛选-delivered"); err != nil {
		t.Fatalf("click 状态筛选-delivered: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("delivery-row-" + finalDel.ID); !ok {
		t.Fatalf("expected delivery row %q in Deliveries view", "delivery-row-"+finalDel.ID)
	}

	// Step E: Cross-restart unresolved pending_dispatches recovery MUST perform ZERO silent replay.
	activeTargets, err := svc.ListTargetConfigs(ctx, false)
	if err != nil || len(activeTargets) != 1 {
		t.Fatalf("ListTargetConfigs: len=%d err=%v", len(activeTargets), err)
	}
	unresolvedReqID := "req-m5-restart-unresolved-1"
	if _, err := svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID:        unresolvedReqID,
		MessageID:        agentMsg.ID,
		TargetID:         activeTargets[0].TargetID,
		TargetInstanceID: activeTargets[0].InstanceID,
	}); err != nil {
		t.Fatalf("CreatePendingDispatch: %v", err)
	}

	hitsBeforeRestart := webhookPostHits.Load()
	if err := svc.Close(); err != nil {
		t.Fatalf("svc.Close before restart: %v", err)
	}
	closedFirst = true

	restartedSvc := newSvc()
	defer func() {
		if err := restartedSvc.Close(); err != nil {
			t.Errorf("restartedSvc.Close: %v", err)
		}
	}()

	tt2 := mygoui.NewTester(NewMainView(restartedSvc), 1280, 800)
	tt2.Frame()
	time.Sleep(250 * time.Millisecond)
	if webhookPostHits.Load() != hitsBeforeRestart {
		t.Fatalf("restart must NEVER silently replay unresolved pending_dispatches: hits before=%d after=%d", hitsBeforeRestart, webhookPostHits.Load())
	}

	if err := tt2.Click("nav-交付记录"); err != nil {
		t.Fatalf("click nav-交付记录 after restart: %v", err)
	}
	tt2.Frame()
	if _, ok := tt2.Find("pending-dispatch-recovery-panel"); !ok {
		t.Fatalf("expected unresolved pending_dispatches recovery panel after restart, texts: %v", tt2.Texts())
	}
	if _, ok := tt2.Find("pending-recovery-row-" + unresolvedReqID); !ok {
		t.Fatalf("expected unresolved intent row %q in recovery panel", unresolvedReqID)
	}
	assertNoForbiddenInternalCopy(t, tt2, webhookToken, hmacSecret)
	assertReactiveHygiene(t, tt2)
}

func TestM5MultiRoundMoeJSSQLiteStressF6F14(t *testing.T) {
	if moejs.JITEnabled() {
		t.Fatalf("moejs JIT must be disabled (pure Go interpreter invariant)")
	}

	const (
		warmupRounds = 2
		totalRounds  = 200
	)
	ctx := context.Background()

	var currentRound atomic.Int32
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round := currentRound.Load()
		extPrefix := "stress-round"
		displayRound := round
		if round < 0 {
			extPrefix = "stress-warmup"
			displayRound = -round
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"items": [{
				"external_id": "%s-%04d",
				"kind": "article",
				"title": "Stress Round %d",
				"content": "Deterministic moejs + SQLite stress payload for round %d",
				"content_type": "text/plain"
			}],
			"next_cursor": "cursor-%s-%04d",
			"next_delay_ms": 3600000
		}`, extPrefix, displayRound, displayRound, displayRound, extPrefix, displayRound)
	}))
	defer feedSrv.Close()

	svc, err := application.NewAppService(ctx, application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "m5-stress",
			Injected:       true,
		},
		Paths:                application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions:       secrets.Options{Keychain: newMemKeychain()},
		Power:                application.NoopPowerController{},
		Autostart:            &controllableAutostart{},
		DisableAutoRetention: true,
		LeaseTTL:             5 * time.Second,
		PluginSchedulerOptions: &scheduler.ManagerOptions{
			DefaultPollInterval: 1 * time.Hour,
			MinPollDelay:        15 * time.Millisecond,
			MaxPollDelay:        5 * time.Minute,
			ResumeJitterMax:     20 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewAppService(stress): %v", err)
	}

	canarySourcePath := filepath.Clean(filepath.Join("..", "..", "testdata", "canary", "canary-source.ts"))
	preview, err := svc.PreviewPlugin(canarySourcePath, "")
	if err != nil {
		_ = svc.Close()
		t.Fatalf("PreviewPlugin(canary-source): %v", err)
	}
	inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "stress-canary-src",
		ArtifactPath:           canarySourcePath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"feed_url": feedSrv.URL + "/stress-feed"},
	})
	if err != nil {
		_ = svc.Close()
		t.Fatalf("InstallPlugin(stress): %v", err)
	}

	type stressSample struct {
		Round          int     `json:"round"`
		DurationMS     float64 `json:"duration_ms"`
		HeapAllocBytes uint64  `json:"heap_alloc_bytes"`
		NumGoroutine   int     `json:"num_goroutine"`
		Committed      int     `json:"committed"`
		EventLatestSeq int64   `json:"event_latest_seq"`
	}

	var logFile *os.File
	if logPath := strings.TrimSpace(os.Getenv("POSTPERCH_STRESS_LOG_PATH")); logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			_ = svc.Close()
			t.Fatalf("MkdirAll(%s): %v", logPath, err)
		}
		f, err := os.Create(logPath)
		if err != nil {
			_ = svc.Close()
			t.Fatalf("Create(%s): %v", logPath, err)
		}
		logFile = f
		defer func() {
			if cerr := logFile.Close(); cerr != nil {
				t.Errorf("close stress log file: %v", cerr)
			}
		}()
	}

	type roundOutcome struct {
		summary scheduler.SourceRunSummary
		err     error
	}
	runSyncRound := func(label string) roundOutcome {
		resCh := make(chan roundOutcome, 1)
		roundCtx, roundCancel := context.WithTimeout(ctx, 5*time.Second)
		var roundWG sync.WaitGroup
		roundWG.Add(1)
		go func() {
			defer roundWG.Done()
			sum, runErr := svc.SyncPluginNow(roundCtx, inst.InstanceID)
			resCh <- roundOutcome{summary: sum, err: runErr}
		}()

		var outcome roundOutcome
		select {
		case outcome = <-resCh:
		case <-time.After(6 * time.Second):
			roundCancel()
			_ = svc.Close()
			t.Fatalf("F18: %s timed out waiting for SyncPluginNow", label)
		}
		roundCancel()
		roundWG.Wait()
		return outcome
	}

	var prevSeq int64
	// Warm up HTTP transport / SQLite pools / moejs runtime before sampling baseline goroutines.
	for w := 1; w <= warmupRounds; w++ {
		currentRound.Store(int32(-w))
		outcome := runSyncRound(fmt.Sprintf("warmup %d", w))
		if outcome.err != nil {
			_ = svc.Close()
			t.Fatalf("F14: warmup %d SyncPluginNow error: %v", w, outcome.err)
		}
		if outcome.summary.Committed != 1 || outcome.summary.Revision != int64(w) {
			_ = svc.Close()
			t.Fatalf("warmup %d unexpected sync summary: %+v", w, outcome.summary)
		}
		evOut, err := svc.Store().EventList(ctx, domain.EventListInput{
			AfterSeq: prevSeq,
			Limit:    domain.Ptr(10),
		})
		if err != nil {
			_ = svc.Close()
			t.Fatalf("F14: warmup %d EventList SQLite error: %v", w, err)
		}
		prevSeq = evOut.LatestSeq
		svc.EventBus().Wait()
	}

	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	samples := make([]stressSample, 0, totalRounds)

	for round := 1; round <= totalRounds; round++ {
		currentRound.Store(int32(round))
		roundStart := time.Now()

		// F18: Execute each round via buffered result channel + bounded select timeout in main test goroutine.
		outcome := runSyncRound(fmt.Sprintf("round %d", round))

		if outcome.err != nil {
			_ = svc.Close()
			t.Fatalf("F14: round %d SyncPluginNow error (zero ignored errors): %v", round, outcome.err)
		}
		if outcome.summary.Committed != 1 || outcome.summary.Revision != int64(warmupRounds+round) {
			_ = svc.Close()
			t.Fatalf("round %d unexpected sync summary: %+v", round, outcome.summary)
		}

		// Explicit SQLite read verification — NEVER ignore any SQLite query error (F14/F10).
		evOut, err := svc.Store().EventList(ctx, domain.EventListInput{
			AfterSeq: prevSeq,
			Limit:    domain.Ptr(10),
		})
		if err != nil {
			_ = svc.Close()
			t.Fatalf("F14: round %d EventList SQLite error: %v", round, err)
		}
		if len(evOut.Events) == 0 || evOut.LatestSeq <= prevSeq {
			_ = svc.Close()
			t.Fatalf("round %d expected monotonic event seq > %d, got latest=%d events=%d", round, prevSeq, evOut.LatestSeq, len(evOut.Events))
		}
		var createdMsgID string
		for _, ev := range evOut.Events {
			if ev.Type == domain.EventMessageReceived {
				createdMsgID = ev.EntityID
				break
			}
		}
		if createdMsgID == "" {
			_ = svc.Close()
			t.Fatalf("round %d missing message.created event in %+v", round, evOut.Events)
		}
		prevSeq = evOut.LatestSeq

		wantExt := fmt.Sprintf("stress-round-%04d", round)
		detail, err := svc.GetMessage(ctx, createdMsgID)
		if err != nil {
			_ = svc.Close()
			t.Fatalf("F14: round %d GetMessage(%s) SQLite error: %v", round, createdMsgID, err)
		}
		if detail.Message.ExternalID != wantExt {
			_ = svc.Close()
			t.Fatalf("round %d message external_id=%q, want %q", round, detail.Message.ExternalID, wantExt)
		}

		listOut, err := svc.ListMessages(ctx, domain.MessageListInput{
			SourceID: domain.Ptr(inst.InstanceID),
			Limit:    domain.Ptr(10),
		})
		if err != nil {
			_ = svc.Close()
			t.Fatalf("F14: round %d ListMessages SQLite error: %v", round, err)
		}
		if len(listOut.Messages) == 0 {
			_ = svc.Close()
			t.Fatalf("round %d expected non-empty ListMessages result", round)
		}

		// R4: Align forced runtime.GC() strictly on every 25th round (including all 4 segment
		// endpoints: rounds 50, 100, 150, 200) so post-GC heap comparisons share an identical basis.
		svc.EventBus().Wait()
		if round == 1 || round%25 == 0 {
			runtime.GC()
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		samp := stressSample{
			Round:          round,
			DurationMS:     float64(time.Since(roundStart).Microseconds()) / 1000.0,
			HeapAllocBytes: ms.HeapAlloc,
			NumGoroutine:   runtime.NumGoroutine(),
			Committed:      outcome.summary.Committed,
			EventLatestSeq: evOut.LatestSeq,
		}
		samples = append(samples, samp)

		if logFile != nil {
			raw, err := json.Marshal(samp)
			if err != nil {
				_ = svc.Close()
				t.Fatalf("marshal stress sample: %v", err)
			}
			if _, err := logFile.Write(append(raw, '\n')); err != nil {
				_ = svc.Close()
				t.Fatalf("write stress sample: %v", err)
			}
		}
	}

	// Verify total committed rows in SQLite strictly without ignoring errors.
	var totalStored int
	var cursor *string
	for {
		page, err := svc.ListMessages(ctx, domain.MessageListInput{
			SourceID: domain.Ptr(inst.InstanceID),
			Limit:    domain.Ptr(domain.MaxListLimit),
			Cursor:   cursor,
		})
		if err != nil {
			_ = svc.Close()
			t.Fatalf("F14: final paginated ListMessages error: %v", err)
		}
		totalStored += len(page.Messages)
		if page.NextCursor == nil {
			break
		}
		cursor = page.NextCursor
	}
	if totalStored != warmupRounds+totalRounds {
		_ = svc.Close()
		t.Fatalf("expected %d total messages in SQLite after stress test, got %d", warmupRounds+totalRounds, totalStored)
	}

	// Multi-segment trend analysis across 4 x 50-round segments (F6 / F14 / R4).
	calcSeg := func(startIdx, endIdx int) stressSegment {
		var sumG int
		var maxG int
		var sumDur float64
		for i := startIdx; i < endIdx; i++ {
			g := samples[i].NumGoroutine
			sumG += g
			if g > maxG {
				maxG = g
			}
			sumDur += samples[i].DurationMS
		}
		n := float64(endIdx - startIdx)
		return stressSegment{
			AvgGoroutines: float64(sumG) / n,
			MaxGoroutines: maxG,
			EndHeapBytes:  samples[endIdx-1].HeapAllocBytes,
			AvgDurationMS: sumDur / n,
		}
	}
	segments := []stressSegment{
		calcSeg(0, 50),
		calcSeg(50, 100),
		calcSeg(100, 150),
		calcSeg(150, 200),
	}

	t.Logf("M5 200-round stress segments (baseGoroutines=%d, post-GC aligned at rounds 50/100/150/200):", baseGoroutines)
	for i, seg := range segments {
		t.Logf("  seg%d [%d..%d]: avgG=%.2f maxG=%d endHeap=%.2fMiB avgDur=%.2fms",
			i+1, i*50+1, (i+1)*50, seg.AvgGoroutines, seg.MaxGoroutines, float64(seg.EndHeapBytes)/(1024*1024), seg.AvgDurationMS)
	}

	if err := EvaluateStressTrend(segments); err != nil {
		_ = svc.Close()
		t.Fatalf("F6/F14: %v", err)
	}

	if err := svc.Close(); err != nil {
		t.Fatalf("svc.Close(stress): %v", err)
	}

	// Verify goroutines settle cleanly after AppService.Close().
	settleDeadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseGoroutines+4 && time.Now().Before(settleDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if afterClose := runtime.NumGoroutine(); afterClose > baseGoroutines+4 {
		t.Fatalf("F6: goroutines did not settle after Close: before=%d after=%d", baseGoroutines, afterClose)
	}
}

type stressSegment struct {
	AvgGoroutines float64
	MaxGoroutines int
	EndHeapBytes  uint64
	AvgDurationMS float64
}

// EvaluateStressTrend validates multi-segment post-GC stress samples (F6 / R4).
// It rejects sustained monotonic goroutine growth or sustained monotonic post-GC heap
// growth across >=3 consecutive segments while tolerating normal bounded steady-state noise.
func EvaluateStressTrend(segments []stressSegment) error {
	if len(segments) < 3 {
		return fmt.Errorf("stress trend requires at least 3 segments, got %d", len(segments))
	}

	const (
		minMonotonicGoroutineStep   = 0.5
		minMonotonicGoroutineDelta  = 2.0
		maxTotalGoroutineDelta      = 6.0
		minMonotonicHeapStepBytes   = 2 * 1024 * 1024  // 2 MiB sustained step per segment
		maxTotalWarmHeapGrowthBytes = 32 * 1024 * 1024 // 32 MiB absolute headroom
	)

	first := segments[0]
	last := segments[len(segments)-1]
	if last.AvgGoroutines > first.AvgGoroutines+maxTotalGoroutineDelta {
		return fmt.Errorf("sustained goroutine growth: first=%.2f last=%.2f", first.AvgGoroutines, last.AvgGoroutines)
	}

	for i := 0; i+2 < len(segments); i++ {
		a, b, c := segments[i], segments[i+1], segments[i+2]
		if (b.AvgGoroutines-a.AvgGoroutines) >= minMonotonicGoroutineStep &&
			(c.AvgGoroutines-b.AvgGoroutines) >= minMonotonicGoroutineStep &&
			(c.AvgGoroutines-a.AvgGoroutines) >= minMonotonicGoroutineDelta {
			return fmt.Errorf(
				"monotonic goroutine leak across segments %d..%d: %.2f -> %.2f -> %.2f",
				i+1, i+3, a.AvgGoroutines, b.AvgGoroutines, c.AvgGoroutines,
			)
		}
		if b.EndHeapBytes > a.EndHeapBytes && c.EndHeapBytes > b.EndHeapBytes &&
			(b.EndHeapBytes-a.EndHeapBytes) >= minMonotonicHeapStepBytes &&
			(c.EndHeapBytes-b.EndHeapBytes) >= minMonotonicHeapStepBytes {
			return fmt.Errorf(
				"monotonic post-GC heap leak across segments %d..%d: %.2fMiB -> %.2fMiB -> %.2fMiB",
				i+1, i+3,
				float64(a.EndHeapBytes)/(1024*1024),
				float64(b.EndHeapBytes)/(1024*1024),
				float64(c.EndHeapBytes)/(1024*1024),
			)
		}
	}

	warmBase := segments[0].EndHeapBytes
	if len(segments) >= 4 {
		warmBase = segments[1].EndHeapBytes
	}
	if last.EndHeapBytes > warmBase+maxTotalWarmHeapGrowthBytes {
		return fmt.Errorf(
			"excessive post-GC heap growth: warmBase=%.2fMiB last=%.2fMiB",
			float64(warmBase)/(1024*1024),
			float64(last.EndHeapBytes)/(1024*1024),
		)
	}
	return nil
}

func TestM5StressTrendEvaluatorR4(t *testing.T) {
	const mib = 1024 * 1024

	// Negative counterexample 1: sustained goroutine leak 7 -> 9 -> 11 -> 13 MUST be rejected.
	goroutineLeak := []stressSegment{
		{AvgGoroutines: 7, EndHeapBytes: 2 * mib},
		{AvgGoroutines: 9, EndHeapBytes: 2 * mib},
		{AvgGoroutines: 11, EndHeapBytes: 2 * mib},
		{AvgGoroutines: 13, EndHeapBytes: 2 * mib},
	}
	if err := EvaluateStressTrend(goroutineLeak); err == nil {
		t.Fatalf("expected EvaluateStressTrend to reject goroutine leak 7->9->11->13")
	}

	// Negative counterexample 2: sustained post-GC heap leak 2 -> 12 -> 22 MiB MUST be rejected.
	heapLeak3 := []stressSegment{
		{AvgGoroutines: 7, EndHeapBytes: 2 * mib},
		{AvgGoroutines: 7, EndHeapBytes: 12 * mib},
		{AvgGoroutines: 7, EndHeapBytes: 22 * mib},
	}
	if err := EvaluateStressTrend(heapLeak3); err == nil {
		t.Fatalf("expected EvaluateStressTrend to reject post-GC heap leak 2->12->22 MiB")
	}

	heapLeak4 := []stressSegment{
		{AvgGoroutines: 7, EndHeapBytes: 2 * mib},
		{AvgGoroutines: 7, EndHeapBytes: 12 * mib},
		{AvgGoroutines: 7, EndHeapBytes: 22 * mib},
		{AvgGoroutines: 7, EndHeapBytes: 32 * mib},
	}
	if err := EvaluateStressTrend(heapLeak4); err == nil {
		t.Fatalf("expected EvaluateStressTrend to reject post-GC heap leak 2->12->22->32 MiB")
	}

	// Positive steady-state sequences (flat or minor bounded GC jitter) MUST pass.
	const kib = 1024
	steady := []stressSegment{
		{AvgGoroutines: 7.0, EndHeapBytes: 1515 * kib},
		{AvgGoroutines: 7.0, EndHeapBytes: 1556 * kib},
		{AvgGoroutines: 7.1, EndHeapBytes: 1495 * kib},
		{AvgGoroutines: 7.0, EndHeapBytes: 1536 * kib},
	}
	if err := EvaluateStressTrend(steady); err != nil {
		t.Fatalf("expected steady-state stress segments to pass, got error: %v", err)
	}

	// Single tiny scheduling blip (7.00 -> 7.02 -> 9.00) must NOT false-positive as monotonic leak.
	minorBlip := []stressSegment{
		{AvgGoroutines: 7.00, EndHeapBytes: 1515 * kib},
		{AvgGoroutines: 7.02, EndHeapBytes: 1530 * kib},
		{AvgGoroutines: 9.00, EndHeapBytes: 1510 * kib},
		{AvgGoroutines: 9.00, EndHeapBytes: 1520 * kib},
	}
	if err := EvaluateStressTrend(minorBlip); err != nil {
		t.Fatalf("expected single minor scheduling blip to pass, got error: %v", err)
	}

	// Real steady monotonic goroutine leak (+1.0 per segment) MUST still be rejected.
	steadyLeak := []stressSegment{
		{AvgGoroutines: 7.0, EndHeapBytes: 2 * mib},
		{AvgGoroutines: 8.0, EndHeapBytes: 2 * mib},
		{AvgGoroutines: 9.0, EndHeapBytes: 2 * mib},
		{AvgGoroutines: 10.0, EndHeapBytes: 2 * mib},
	}
	if err := EvaluateStressTrend(steadyLeak); err == nil {
		t.Fatalf("expected EvaluateStressTrend to reject real monotonic leak 7->8->9->10")
	}
}

const m5TSMCPClientScript = `
import assert from "node:assert/strict"
import path from "node:path"
import { pathToFileURL } from "node:url"

const sdkBase = process.env.SDK_BASE
const endpoint = process.env.MCP_ENDPOINT
const token1 = process.env.MCP_TOKEN
const controlUrl = process.env.CONTROL_URL
const agentMsgId = process.env.AGENT_MSG_ID
const agentEntityId = process.env.AGENT_ENTITY_ID
const humanMsgId = process.env.HUMAN_MSG_ID
const humanEntityId = process.env.HUMAN_ENTITY_ID
const expectedVersion = process.env.EXPECTED_VERSION

const { Client } = await import(pathToFileURL(path.join(sdkBase, "client/index.js")).href)
const { StreamableHTTPClientTransport } = await import(pathToFileURL(path.join(sdkBase, "client/streamableHttp.js")).href)
const { ResourceUpdatedNotificationSchema } = await import(pathToFileURL(path.join(sdkBase, "types.js")).href)

function parseToolText(result) {
  assert.ok(Array.isArray(result.content) && result.content.length > 0, "expected tool content")
  return JSON.parse(result.content[0].text)
}

const notifications = []
const waiters = []
function pushNotification(uri) {
  notifications.push(uri)
  for (let i = waiters.length - 1; i >= 0; i--) {
    const w = waiters[i]
    if (w.check()) {
      waiters.splice(i, 1)
      w.resolve()
    }
  }
}
function waitForNotifications(check, timeoutMs = 4000) {
  if (check()) return Promise.resolve()
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      reject(new Error("timed out waiting for notifications; received=" + JSON.stringify(notifications)))
    }, timeoutMs)
    waiters.push({
      check,
      resolve: () => {
        clearTimeout(timer)
        resolve()
      },
    })
  })
}

const transport1 = new StreamableHTTPClientTransport(new URL(endpoint), {
  requestInit: {
    headers: { Authorization: "Bearer " + token1 },
  },
  reconnectionOptions: {
    maxRetries: 0,
    initialReconnectionDelay: 50,
    maxReconnectionDelay: 100,
    reconnectionDelayGrowFactor: 1,
  },
})

const client1 = new Client({ name: "postperch-m5-acceptance", version: "1.0.0" })
client1.setNotificationHandler(ResourceUpdatedNotificationSchema, (notif) => {
  pushNotification(notif.params.uri)
})

await client1.connect(transport1)

const serverInfo = client1.getServerVersion()
assert.equal(serverInfo?.name, "postperch")
assert.equal(serverInfo?.version, expectedVersion)
const oldSessionId = transport1.sessionId
assert.ok(oldSessionId && oldSessionId.length > 0, "expected Mcp-Session-Id")

const toolsResp = await client1.listTools()
assert.deepEqual(toolsResp.tools.map((t) => t.name).sort(), [
  "entity_get",
  "entity_list",
  "entity_triage",
  "event_list",
  "message_get",
])

const resourcesResp = await client1.listResources()
assert.deepEqual(resourcesResp.resources.map((r) => r.uri).sort(), [
  "postperch://events",
  "postperch://inbox",
])

// Agent triage of untriaged Canary entity
const triageRes = await client1.callTool({
  name: "entity_triage",
  arguments: {
    entity_id: agentEntityId,
    triage_status: "triaged",
    expected_revision: 0,
    based_on_seq: 1,
    summary: "M5 agent triaged for delivery",
    labels: ["m5-agent", "ready"],
  },
})
assert.ok(!triageRes.isError)
const triaged = parseToolText(triageRes)
assert.equal(triaged.entity.triaged_by, "agent")
assert.equal(triaged.entity.triage_revision, 1)

// Human triage protection MUST block external Agent
const protectedRes = await client1.callTool({
  name: "entity_triage",
  arguments: {
    entity_id: humanEntityId,
    triage_status: "dismissed",
    expected_revision: 1,
  },
})
assert.equal(protectedRes.isError, true)
assert.equal(parseToolText(protectedRes).error.code, "human_triage_protected")

// Disallowed override_human field MUST return invalid_argument
const overrideRes = await client1.callTool({
  name: "entity_triage",
  arguments: {
    entity_id: humanEntityId,
    triage_status: "dismissed",
    expected_revision: 1,
    override_human: true,
  },
})
assert.equal(overrideRes.isError, true)
assert.equal(parseToolText(overrideRes).error.code, "invalid_argument")

// Subscribe to postperch://inbox and verify live resources/updated triggered by Canary Source sync
await client1.subscribeResource({ uri: "postperch://inbox" })
const syncResp = await fetch(controlUrl + "/trigger-live-sync", { method: "POST" })
assert.equal(syncResp.status, 200)
await waitForNotifications(() => notifications.includes("postperch://inbox"))

// Trigger token rotation through real Desktop MCP Settings UI
const rotResp = await fetch(controlUrl + "/rotate-via-ui", { method: "POST" })
assert.equal(rotResp.status, 200)
const { token: token2 } = await rotResp.json()
assert.ok(token2 && token2 !== token1)

// Old token -> 401
const oldTokResp = await fetch(endpoint, {
  method: "POST",
  headers: {
    Authorization: "Bearer " + token1,
    "Mcp-Session-Id": oldSessionId,
    "Content-Type": "application/json",
    Accept: "application/json, text/event-stream",
  },
  body: JSON.stringify({ jsonrpc: "2.0", id: 101, method: "tools/list" }),
})
assert.equal(oldTokResp.status, 401)

// New token + OLD session ID -> 401
const oldSessResp = await fetch(endpoint, {
  method: "POST",
  headers: {
    Authorization: "Bearer " + token2,
    "Mcp-Session-Id": oldSessionId,
    "Content-Type": "application/json",
    Accept: "application/json, text/event-stream",
  },
  body: JSON.stringify({ jsonrpc: "2.0", id: 102, method: "tools/list" }),
})
assert.equal(oldSessResp.status, 401)

await assert.rejects(() => client1.listTools())
await client1.close()

// Verify fresh TS client with rotated token2 succeeds
const transport2 = new StreamableHTTPClientTransport(new URL(endpoint), {
  requestInit: {
    headers: { Authorization: "Bearer " + token2 },
  },
  reconnectionOptions: {
    maxRetries: 0,
    initialReconnectionDelay: 50,
    maxReconnectionDelay: 100,
    reconnectionDelayGrowFactor: 1,
  },
})
const client2 = new Client({ name: "postperch-m5-acceptance-2", version: "1.0.0" })
await client2.connect(transport2)
const toolsAfter = await client2.listTools()
assert.equal(toolsAfter.tools.length, 5)
await transport2.terminateSession()
await client2.close()

console.log("M5_TS_MCP_OK")
`
