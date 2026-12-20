package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

// controllableTimerScheduler captures armed timers and lets tests fire them deterministically.
type controllableTimerScheduler struct {
	mu      sync.Mutex
	entries []*controllableTimerEntry
}

type controllableTimerEntry struct {
	sched   *controllableTimerScheduler
	delay   time.Duration
	fn      func()
	stopped atomic.Bool
	fired   atomic.Bool
}

func (e *controllableTimerEntry) Stop() bool {
	if e.fired.Load() {
		return false
	}
	return !e.stopped.Swap(true)
}

func (s *controllableTimerScheduler) AfterFunc(d time.Duration, fn func()) service.TimerHandle {
	entry := &controllableTimerEntry{sched: s, delay: d, fn: fn}
	s.mu.Lock()
	s.entries = append(s.entries, entry)
	s.mu.Unlock()
	return entry
}

func (s *controllableTimerScheduler) activeEntries() []*controllableTimerEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*controllableTimerEntry
	for _, e := range s.entries {
		if !e.stopped.Load() && !e.fired.Load() {
			out = append(out, e)
		}
	}
	return out
}

func (s *controllableTimerScheduler) fireLatest(t *testing.T) time.Duration {
	t.Helper()
	active := s.activeEntries()
	if len(active) == 0 {
		t.Fatal("expected at least one active armed timer, found 0")
	}
	entry := active[len(active)-1]
	if entry.stopped.Load() || !entry.fired.CompareAndSwap(false, true) {
		t.Fatal("latest timer already stopped or fired")
	}
	entry.fn()
	return entry.delay
}

// TestHardeningPRB_P0_3_PrecheckTransientRedactionErrorRearmsAndRecovers verifies P0-3:
// When acquireVerifiedSandboxWithMeta returns transient ErrRedactionUnavailable (e.g. Keychain
// locked after wake) on BOTH scheduled timer trigger and concurrent manual SyncNow racing with
// onTimerFired, the scheduler records diagnostics, re-arms a backoff timer (never dangling at
// slot.scheduled == true && slot.timer == nil), and auto-recovers once Keychain unlocks.
func TestHardeningPRB_P0_3_PrecheckTransientRedactionErrorRearmsAndRecovers(t *testing.T) {
	ctx := context.Background()
	var syncHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := syncHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"n":%d}`, n)
	}))
	defer srv.Close()

	secStore := &faultSecretsStore{base: newMemSecretsStore()}
	timers := &controllableTimerScheduler{}

	st, err := store.Open(ctx, store.Options{
		DBPath:   t.TempDir() + "/p03.sqlite",
		LeaseTTL: 4 * time.Second,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detachBus := bus.AttachStore(st)
	mgr := NewManager(ManagerOptions{
		Store:               st,
		EventBus:            bus,
		Secrets:             secStore,
		TimerScheduler:      timers,
		InitialBackoff:      5 * time.Second,
		MaxBackoff:          30 * time.Minute,
		DefaultPollInterval: 5 * time.Minute,
		MinPollDelay:        1 * time.Second,
		MaxPollDelay:        24 * time.Hour,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() {
		mgr.Close(ctx)
		detachBus()
		bus.Wait()
		_ = st.Close()
	})
	h := &testHarness{store: st, bus: bus, mgr: mgr}

	srcPath := writeAuditPluginFile(t, "p03-secret-src.ts", `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.p03-src",
  "name": "P0-3 Secret Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "p03-secret-src.ts",
  "permissions": {
    "secrets": ["api_token"],
    "network": {
      "allow_loopback_config": true,
      "derive_hosts_from_config": ["feed_url"]
    }
  },
  "config_schema": {
    "type": "object",
    "properties": { "feed_url": { "type": "string" } },
    "required": ["feed_url"]
  }
}
*/
export async function sync() {
  const resp = await host.http.request({ method: "GET", url: host.config.get("feed_url") });
  if (resp.status !== 200) throw new Error("status " + resp.status);
  return { committed: 0, next_delay_ms: 300000 };
}
`)
	prev, err := h.mgr.PreviewArtifact(srcPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		DisplayName:            "P0-3 Keychain Locked Source",
		ArtifactPath:           prev.ArtifactPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/poll"},
		Secrets:                map[string]string{"api_token": "tok-secret-p03"},
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	// 1. Lock Keychain -> fire scheduled timer -> must record diagnostic AND re-arm 5s backoff timer.
	secStore.SetFailErr(errors.New("macOS Keychain locked after wake"))
	timers.fireLatest(t)

	ss := h.mgr.SourceScheduler()
	ss.mu.Lock()
	slot := ss.slots[inst.InstanceID]
	hasTimer1 := slot != nil && slot.scheduled && slot.timer != nil
	consec1 := slot.consecutiveErrors
	ss.mu.Unlock()
	if !hasTimer1 || consec1 != 1 {
		t.Fatalf("P0-3 scheduled transient failure left dangling timer: hasTimer=%v consec=%d", hasTimer1, consec1)
	}
	active1 := timers.activeEntries()
	if len(active1) != 1 || active1[0].delay != 5*time.Second {
		t.Fatalf("expected 5s backoff timer re-armed after scheduled ErrRedactionUnavailable, got %+v", active1)
	}
	diags1 := h.mgr.GetDiagnostics(inst.InstanceID)
	if len(diags1.Runs) == 0 || diags1.Runs[len(diags1.Runs)-1].Success || !strings.Contains(diags1.Runs[len(diags1.Runs)-1].ErrorSummary, "secret backend unavailable") {
		t.Fatalf("expected redacted precheck RunRecord diagnostic, got %+v", diags1.Runs)
	}

	// 2. Concurrent race: manual SyncNow holds slot.runMu and enters acquireVerifiedSandboxWithMeta;
	// while it is inside verifyInstanceArtifactForGen, the scheduled timer fires (clearing slot.timer=nil
	// and returning because TryLock fails). Manual SyncNow then fails with ErrRedactionUnavailable
	// and MUST still re-arm the backoff timer (10s) so the active slot never dangles at timer==nil!
	enteredVerify := make(chan struct{}, 1)
	releaseVerify := make(chan struct{})
	h.mgr.beforeVerifyReadArtifact = func(domain.PluginInstance) {
		select {
		case enteredVerify <- struct{}{}:
		default:
		}
		<-releaseVerify
	}

	manualErrCh := make(chan error, 1)
	go func() {
		_, mErr := h.mgr.SyncNow(ctx, inst.InstanceID)
		manualErrCh <- mErr
	}()

	select {
	case <-enteredVerify:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for manual SyncNow to enter verifyInstanceArtifactForGen")
	}

	// Fire the armed timer while manual SyncNow holds runMu: onTimerFired clears slot.timer=nil and exits.
	timers.fireLatest(t)
	h.mgr.beforeVerifyReadArtifact = nil
	close(releaseVerify)

	select {
	case mErr := <-manualErrCh:
		if !errors.Is(mErr, plugins.ErrRedactionUnavailable) {
			t.Fatalf("expected ErrRedactionUnavailable from manual SyncNow, got %v", mErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for manual SyncNow to return")
	}

	ss.mu.Lock()
	hasTimer2 := slot.scheduled && slot.timer != nil
	consec2 := slot.consecutiveErrors
	ss.mu.Unlock()
	if !hasTimer2 || consec2 != 2 {
		t.Fatalf("P0-3 manual/timer race left dangling timer: hasTimer=%v consec=%d", hasTimer2, consec2)
	}
	active2 := timers.activeEntries()
	if len(active2) != 1 || active2[0].delay != 10*time.Second {
		t.Fatalf("expected 10s backoff timer re-armed after race, got %+v", active2)
	}

	// 3. Unlock Keychain -> next scheduled tick fires -> automatic recovery succeeds!
	secStore.SetFailErr(nil)
	timers.fireLatest(t)

	if syncHits.Load() != 1 {
		t.Fatalf("expected automatic recovery sync after Keychain unlock, got syncHits=%d", syncHits.Load())
	}
	gotInst, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil || gotInst.Status != domain.PluginStatusIdle {
		t.Fatalf("expected idle status after recovery, got %+v (err=%v)", gotInst, err)
	}
	active3 := timers.activeEntries()
	if len(active3) != 1 || active3[0].delay != 5*time.Minute {
		t.Fatalf("expected normal 5m timer re-armed after recovery, got %+v", active3)
	}
}

// TestHardeningPRB_P1_3_BackoffCrossClassUpdateConfigAndResumeRateLimit verifies all 3 parts of P1-3:
//  1. Auth x2 (6h) -> EOF does NOT shrink backoff to 5s, and next Auth continues to 3rd tier (24h).
//  2. Fixing config via UpdatePluginConfig refreshes both SQLite next_run_at and memory timer immediately.
//  3. Graceful rate_limited (retry_after_ms=1h) is respected by OnResume(), while SetPluginSecrets breaks it immediately.
func TestHardeningPRB_P1_3_BackoffCrossClassUpdateConfigAndResumeRateLimit(t *testing.T) {
	ctx := context.Background()

	// Part 1 & 2: UpdatePluginConfig breaks 6h error backoff (both SQLite next_run_at and memory timer).
	t.Run("update_plugin_config_breaks_6h_backoff_in_db_and_memory", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.p13-cfg.example", "alice@example.com", "good-pw")
		artPath, err := env.mgr.MaterializeOfficialPlugin("postperch.imap-source")
		if err != nil {
			t.Fatalf("MaterializeOfficialPlugin: %v", err)
		}
		prev, err := env.mgr.PreviewArtifact(artPath, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}
		// Install with typo username so LOGIN fails with ErrIMAPAuthFailed (host/port stay valid & bound).
		inst, err := env.mgr.InstallPlugin(ctx, InstallPluginInput{
			DisplayName:            "P1-3 Config Fix Mail",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config: map[string]any{
				"imap_host": env.host,
				"imap_port": env.port,
				"username":  "typo-alice@example.com",
			},
			Secrets: map[string]string{"imap_password": "good-pw"},
			Enabled: domain.Ptr(true),
			Paused:  false,
		})
		if err != nil {
			t.Fatalf("InstallPlugin: %v", err)
		}

		// Reach 2nd auth failure -> 6h backoff in both SQLite and memory.
		for attempt := 1; attempt <= 2; attempt++ {
			if _, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID); !errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
				t.Fatalf("attempt %d expected ErrIMAPAuthFailed, got %v", attempt, syncErr)
			}
		}

		// Fix username via UpdatePluginConfig (same host/port -> credential binding still valid).
		beforeTimers := len(env.timers.snapshot())
		nowBefore := time.Now().UTC()
		updated, err := env.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
			InstanceID: inst.InstanceID,
			Config: map[string]any{
				"imap_host": env.host,
				"imap_port": env.port,
				"username":  env.username,
			},
		})
		if err != nil {
			t.Fatalf("UpdatePluginConfig: %v", err)
		}
		if updated.Status != domain.PluginStatusIdle || updated.LastErrorSummary != nil || updated.NextRunAt == nil {
			t.Fatalf("expected idle status and refreshed next_run_at after UpdatePluginConfig, got %+v", updated)
		}
		parsedNext, parseErr := time.Parse(time.RFC3339Nano, *updated.NextRunAt)
		if parseErr != nil {
			t.Fatalf("parse next_run_at: %v", parseErr)
		}
		if delta := parsedNext.Sub(nowBefore); delta < DefaultSourcePollInterval-5*time.Second || delta > DefaultSourcePollInterval+15*time.Second {
			t.Fatalf("SQLite next_run_at delta = %v, want ≈ %v (must break 6h backoff)", delta, DefaultSourcePollInterval)
		}
		armed := env.timers.snapshot()[beforeTimers:]
		if len(armed) == 0 || armed[len(armed)-1] != DefaultSourcePollInterval {
			t.Fatalf("expected memory timer refreshed to %v, got %v", DefaultSourcePollInterval, armed)
		}

		// Subsequent SyncNow succeeds cleanly!
		if _, err := env.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
			t.Fatalf("SyncNow after username fix failed: %v", err)
		}
	})

	// Part 3: Graceful rate_limited (retry_after_ms=1h) preserved by OnResume(), broken by SetPluginSecrets.
	t.Run("on_resume_preserves_rate_limit_and_set_secrets_breaks_it", func(t *testing.T) {
		timers := &recordingTimerScheduler{}
		h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
			mOpts.TimerScheduler = timers
			mOpts.DefaultPollInterval = 5 * time.Minute
			mOpts.MinPollDelay = 1 * time.Second
			mOpts.MaxPollDelay = 24 * time.Hour
			mOpts.ResumeJitterMax = 2 * time.Second
		})

		srcPath := writeAuditPluginFile(t, "p13-ratelimit-src.ts", `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.p13-ratelimit",
  "name": "P1-3 Rate Limit Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "p13-ratelimit-src.ts",
  "permissions": {
    "secrets": ["github_pat"]
  },
  "config_schema": { "type": "object", "properties": {} }
}
*/
export async function sync() {
  return { committed: 0, rate_limited: true, retry_after_ms: 3600000 };
}
`)
		inst := installAuditPlugin(t, h.mgr, srcPath, map[string]any{}, "")

		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow rate-limited failed: %v", err)
		}
		if !sum.RateLimited || sum.NextDelay != time.Hour {
			t.Fatalf("expected RateLimited=true NextDelay=1h, got %+v", sum)
		}
		persisted, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil || persisted.Status != domain.PluginStatusIdle || persisted.NextRunAt == nil {
			t.Fatalf("expected idle + next_run_at≈+1h, got %+v (err=%v)", persisted, err)
		}

		// 1. OnResume() MUST preserve the remaining ~1h rate-limit wait (never shorten to <5s jitter).
		beforeResume := len(timers.snapshot())
		h.mgr.OnResume()
		resumeArmed := timers.snapshot()[beforeResume:]
		if len(resumeArmed) == 0 {
			t.Fatal("expected OnResume to arm timer")
		}
		if d := resumeArmed[len(resumeArmed)-1]; d < 59*time.Minute || d > time.Hour {
			t.Fatalf("P1-3: OnResume shortened 1h rate-limit wait to %v", d)
		}

		// 2. Adding PAT via SetPluginSecrets MUST immediately break the 1h rate-limit wait!
		beforeSec := len(timers.snapshot())
		nowBefore := time.Now().UTC()
		if err := h.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"github_pat": "ghp_fresh_pat_123"}); err != nil {
			t.Fatalf("SetPluginSecrets: %v", err)
		}
		secArmed := timers.snapshot()[beforeSec:]
		if len(secArmed) == 0 || secArmed[len(secArmed)-1] != 5*time.Minute {
			t.Fatalf("P1-3: SetPluginSecrets did not break 1h rate-limit wait; armed=%v", secArmed)
		}
		afterSec, err := h.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil || afterSec.NextRunAt == nil {
			t.Fatalf("GetPlugin after SetPluginSecrets: %+v (err=%v)", afterSec, err)
		}
		parsedNext, err := time.Parse(time.RFC3339Nano, *afterSec.NextRunAt)
		if err != nil {
			t.Fatalf("parse next_run_at: %v", err)
		}
		if delta := parsedNext.Sub(nowBefore); delta > 6*time.Minute {
			t.Fatalf("P1-3: SQLite next_run_at still stuck at stale 1h rate-limit (%v)", delta)
		}
	})
}

// TestHardeningPRB_P1_6_SyncAllNowIndependentPerSourceTimeout verifies P1-6:
// When source 1 hangs past its per-source timeout, source 2 still receives a full independent
// timeout and succeeds cleanly (never cascading DeadlineExceeded / status=error); explicit
// parent context.Canceled immediately aborts the loop.
func TestHardeningPRB_P1_6_SyncAllNowIndependentPerSourceTimeout(t *testing.T) {
	ctx := context.Background()
	var healthyHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hang":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			w.WriteHeader(http.StatusOK)
		case "/fast":
			healthyHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
		mOpts.SyncAllPerSourceTimeout = 250 * time.Millisecond
		mOpts.DefaultPollInterval = 1 * time.Hour
	})

	srcCode := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.p16-syncall",
  "name": "P1-6 SyncAll Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "p16-syncall.ts",
  "permissions": {
    "network": {
      "allow_loopback_config": true,
      "derive_hosts_from_config": ["feed_url"]
    }
  },
  "config_schema": {
    "type": "object",
    "properties": { "feed_url": { "type": "string" } },
    "required": ["feed_url"]
  }
}
*/
export async function sync() {
  const r = await host.http.request({ method: "GET", url: host.config.get("feed_url") });
  if (r.status !== 200) throw new Error("http " + r.status);
  return { committed: 0, next_delay_ms: 600000 };
}
`
	srcPath := writeAuditPluginFile(t, "p16-syncall.ts", srcCode)
	prev, err := h.mgr.PreviewArtifact(srcPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst1, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "p16-src-1-slow",
		DisplayName:            "Slow Source",
		ArtifactPath:           prev.ArtifactPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/hang"},
	})
	if err != nil {
		t.Fatalf("InstallPlugin 1: %v", err)
	}
	inst2, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "p16-src-2-healthy",
		DisplayName:            "Healthy Source",
		ArtifactPath:           prev.ArtifactPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/fast"},
	})
	if err != nil {
		t.Fatalf("InstallPlugin 2: %v", err)
	}

	// Pass an outer context with a short deadline (150ms) to prove SyncAllNow grants each
	// instance its OWN independent per-source timeout and does NOT cascade DeadlineExceeded!
	outerCtx, cancelOuter := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancelOuter()
	errs := h.mgr.SyncAllEnabledSources(outerCtx)

	if errs[inst1.InstanceID] == nil {
		t.Fatalf("expected slow source %q to fail with timeout, got errs=%v", inst1.InstanceID, errs)
	}
	if errs[inst2.InstanceID] != nil {
		t.Fatalf("P1-6: healthy source %q was cascaded into error by slow source: %v", inst2.InstanceID, errs[inst2.InstanceID])
	}
	if healthyHits.Load() != 1 {
		t.Fatalf("expected healthy source hit once, got %d", healthyHits.Load())
	}
	got2, err := h.mgr.GetPlugin(ctx, inst2.InstanceID)
	if err != nil || got2.Status != domain.PluginStatusIdle {
		t.Fatalf("expected healthy source status=idle, got %+v (err=%v)", got2, err)
	}

	// Verify explicit parent context.Canceled aborts loop immediately without running healthy source again.
	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_ = h.mgr.SyncAllEnabledSources(cancelCtx)
	if healthyHits.Load() != 1 {
		t.Fatalf("expected canceled parent ctx to abort SyncAllNow before running source 2, got healthyHits=%d", healthyHits.Load())
	}
}

// TestHardeningPRB_P1_7_GitHub600HistoricalPrereleasesConverge verifies P1-7 ①:
// A GitHub repository with 600 historical prereleases and include_prereleases=false MUST
// converge cleanly (stopReached=true) and return poll_interval_seconds (3600s) without looping at 10s.
func TestHardeningPRB_P1_7_GitHub600HistoricalPrereleasesConverge(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	const totalPrereleases = 600
	const perPage = 100
	var releaseRequests atomic.Int32

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		switch req.URL.Path {
		case "/repos/org/preonly":
			return makeMockGHResp(req, 200, `{"id":8801,"full_name":"org/preonly","private":false}`, hdrs), nil
		case "/repos/org/preonly/issues", "/repositories/8801/issues",
			"/repos/org/preonly/pulls", "/repositories/8801/pulls":
			return makeMockGHResp(req, 200, `[]`, hdrs), nil
		case "/repos/org/preonly/releases", "/repositories/8801/releases":
			releaseRequests.Add(1)
			page := 1
			if raw := req.URL.Query().Get("page"); raw != "" {
				if p, err := strconv.Atoi(raw); err == nil && p > 0 {
					page = p
				}
			}
			start := (page - 1) * perPage
			end := start + perPage
			if end > totalPrereleases {
				end = totalPrereleases
			}
			items := make([]map[string]any, 0, max(0, end-start))
			for i := start; i < end; i++ {
				// All 600 prereleases are historical (30+ days old, strictly older than 7-day lookback floor).
				ts := now.Add(-time.Duration(30+i) * 24 * time.Hour).Format(time.RFC3339)
				items = append(items, map[string]any{
					"id":           900000 - i,
					"tag_name":     fmt.Sprintf("v0.0.%d-alpha.1", 600-i),
					"name":         fmt.Sprintf("Pre %d", 600-i),
					"draft":        false,
					"prerelease":   true,
					"published_at": ts,
					"created_at":   ts,
					"html_url":     fmt.Sprintf("https://github.com/org/preonly/releases/tag/v0.0.%d-alpha.1", 600-i),
				})
			}
			if end < totalPrereleases {
				nextQ := req.URL.Query()
				nextQ.Set("page", strconv.Itoa(page+1))
				hdrs["Link"] = fmt.Sprintf(`<https://api.github.com/repositories/8801/releases?%s>; rel="next"`, nextQ.Encode())
			}
			body, _ := json.Marshal(items)
			return makeMockGHResp(req, 200, string(body), hdrs), nil
		default:
			return makeMockGHResp(req, 404, `{}`, hdrs), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":                 []string{"org/preonly"},
		"include_prereleases":   false,
		"poll_interval_seconds": 3600,
	}, nil)

	sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow failed: %v", err)
	}
	if sum.Committed != 0 {
		t.Fatalf("expected 0 committed for prereleases with include_prereleases=false, got %d", sum.Committed)
	}
	if sum.NextDelay != 3600*time.Second {
		t.Fatalf("P1-7: expected converged poll interval 3600s, got %v (releaseRequests=%d)", sum.NextDelay, releaseRequests.Load())
	}
	if releaseRequests.Load() != 1 {
		t.Fatalf("P1-7: expected page 1 of historical prereleases to trigger stopReached immediately, got %d requests", releaseRequests.Load())
	}
}

// TestHardeningPRB_P1_7_WebhookReservedHeadersAndTargetSettlement verifies P1-7 ②:
//  1. webhook-target rejects Accept-Encoding, Transfer-Encoding, Connection, and Expect in custom_headers.
//  2. TargetRunner settles provably pre-send (!mayHaveSent) network/timeout errors as failed (not unknown).
//  3. TargetRunner encountering ErrRedactionUnavailable before invoking sandbox releases the unsent claim
//     back to pending (not unknown/failed) so it retries cleanly when Keychain unlocks.
func TestHardeningPRB_P1_7_WebhookReservedHeadersAndTargetSettlement(t *testing.T) {
	ctx := context.Background()

	// 1. Reserved headers rejected by official webhook-target.
	t.Run("webhook_rejects_transport_reserved_headers", func(t *testing.T) {
		var hits atomic.Int32
		h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
			mOpts.CatalogRootDir = t.TempDir()
			mOpts.BaseTransport = whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				hits.Add(1)
				return makeWHResp(req, 200, `{"ok":true}`, nil), nil
			})
		})
		artPath := materializeOfficialWebhookTarget(t, h.mgr)
		prev, err := h.mgr.PreviewArtifact(artPath, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}

		for _, headerLine := range []string{
			"Accept-Encoding: br",
			"Transfer-Encoding: chunked",
			"Connection: keep-alive",
			"Expect: 100-continue",
		} {
			inst, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
				DisplayName:            "WH Reserved " + headerLine,
				ArtifactPath:           prev.ArtifactPath,
				ExpectedArtifactSHA256: prev.ArtifactSHA256,
				ExpectedManifestHash:   prev.ManifestHash,
				Config: map[string]any{
					"webhook_url":    "https://hooks.example.com/p17",
					"format":         "envelope",
					"custom_headers": []string{headerLine},
				},
				TargetIdempotency: domain.TargetIdempotencyUnknown,
				TargetMaxAttempts: 1,
				Paused:            true,
			})
			if err != nil {
				t.Fatalf("InstallPlugin(%s): %v", headerLine, err)
			}
			_, testErr := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
			if testErr == nil {
				t.Fatalf("P1-7: expected webhook-target to reject reserved header %q, but TestPluginConnection succeeded", headerLine)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 outbound HTTP hits for rejected reserved headers, got %d", hits.Load())
		}
	})

	// 2. Provably !mayHaveSent terminal network/timeout error settles as failed (not unknown).
	t.Run("pre_send_not_may_have_sent_timeout_settles_failed", func(t *testing.T) {
		h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
			mOpts.BaseTransport = whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, &plugins.NetworkError{
					Phase:       plugins.PhaseTimeout,
					MayHaveSent: false,
					Err:         context.DeadlineExceeded,
				}
			})
		})
		tgtSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.p17-presend-timeout",
  "name": "P1-7 PreSend Timeout Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "p17-timeout.ts",
  "permissions": {
    "network": { "hosts": ["hooks.example.com"] }
  },
  "config_schema": { "type": "object", "properties": {} }
}
*/
export async function deliver(delivery) {
  await host.http.request({ method: "POST", url: "https://hooks.example.com/send", body: delivery.delivery_id });
  return { outcome: "delivered" };
}
`
		tgtPath := writeAuditPluginFile(t, "p17-timeout.ts", tgtSrc)
		inst := installAuditPlugin(t, h.mgr, tgtPath, map[string]any{}, "tgt-p17-timeout")
		if _, err := h.mgr.SetPluginPaused(ctx, inst.InstanceID, true); err != nil {
			t.Fatalf("SetPluginPaused: %v", err)
		}

		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "src-p17", ExternalID: "ext-p17-to", Kind: "note",
			Title: "Timeout", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID, TargetID: "tgt-p17-timeout", RequestID: "req-p17-to",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		claimOut, err := h.store.DeliveryClaim(ctx, domain.DeliveryClaimInput{
			TargetID: "tgt-p17-timeout", LeaseTTL: 30 * time.Second,
		})
		if err != nil || claimOut.Delivery == nil {
			t.Fatalf("DeliveryClaim: (%+v, %v)", claimOut, err)
		}

		// Resume just before direct call so pre-send check passes.
		if _, err := h.mgr.SetPluginPaused(ctx, inst.InstanceID, false); err != nil {
			t.Fatalf("SetPluginPaused(false): %v", err)
		}
		h.mgr.TargetRunner().processClaimedDelivery(*claimOut.Delivery, *claimOut.Message, inst.InstanceID, 2*time.Second)

		got, err := h.store.DeliveryGet(ctx, delOut.Delivery.ID)
		if err != nil {
			t.Fatalf("DeliveryGet: %v", err)
		}
		if got.Status != domain.DeliveryStatusFailed {
			t.Fatalf("P1-7: !mayHaveSent timeout settled as %q, want %q", got.Status, domain.DeliveryStatusFailed)
		}
	})

	// 3. Pre-send ErrRedactionUnavailable releases unsent claim back to pending (not unknown/failed).
	t.Run("pre_send_redaction_unavailable_releases_unsent_claim", func(t *testing.T) {
		secStore := &faultSecretsStore{base: newMemSecretsStore()}
		st, err := store.Open(ctx, store.Options{
			DBPath:   t.TempDir() + "/p17r.sqlite",
			LeaseTTL: 4 * time.Second,
		})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		bus := service.NewResourceEventBus()
		detachBus := bus.AttachStore(st)
		mgr := NewManager(ManagerOptions{
			Store:            st,
			EventBus:         bus,
			Secrets:          secStore,
			LeaseTTL:         4 * time.Second,
			TargetRetryDelay: 20 * time.Millisecond,
			BaseTransport: whRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return makeWHResp(req, 200, `{"ok":true}`, nil), nil
			}),
		})
		if err := mgr.Start(ctx); err != nil {
			t.Fatalf("mgr.Start: %v", err)
		}
		t.Cleanup(func() {
			mgr.Close(ctx)
			detachBus()
			bus.Wait()
			_ = st.Close()
		})
		h := &testHarness{store: st, bus: bus, mgr: mgr}
		tgtSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.p17-redaction-target",
  "name": "P1-7 Redaction Target",
  "version": "1.0.0",
  "role": "target",
  "entry": "p17-redaction.ts",
  "permissions": {
    "secrets": ["bearer_token"],
    "network": { "hosts": ["hooks.example.com"] }
  },
  "config_schema": { "type": "object", "properties": {} }
}
*/
export async function deliver(delivery) {
  await host.http.request({ method: "POST", url: "https://hooks.example.com/send", body: delivery.delivery_id });
  return { outcome: "delivered" };
}
`
		tgtPath := writeAuditPluginFile(t, "p17-redaction.ts", tgtSrc)
		prev, err := h.mgr.PreviewArtifact(tgtPath, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}
		inst, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
			DisplayName:            "P1-7 Redaction Target",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Secrets:                map[string]string{"bearer_token": "tok-p17"},
			TargetID:               "tgt-p17-redaction",
			TargetIdempotency:      domain.TargetIdempotencyUnknown,
			TargetMaxAttempts:      1,
			Paused:                 true,
		})
		if err != nil {
			t.Fatalf("InstallPlugin: %v", err)
		}
		msgOut, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID: "src-p17r", ExternalID: "ext-p17r", Kind: "note",
			Title: "Redaction", Content: "Body", ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("MessageCreate: %v", err)
		}
		delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: msgOut.Message.ID, TargetID: "tgt-p17-redaction", RequestID: "req-p17r",
		})
		if err != nil {
			t.Fatalf("DeliveryCreate: %v", err)
		}
		claimOut, err := h.store.DeliveryClaim(ctx, domain.DeliveryClaimInput{
			TargetID: "tgt-p17-redaction", LeaseTTL: 30 * time.Second,
		})
		if err != nil || claimOut.Delivery == nil {
			t.Fatalf("DeliveryClaim: (%+v, %v)", claimOut, err)
		}

		// Lock Keychain -> acquireVerifiedSandboxWithMeta returns ErrRedactionUnavailable.
		secStore.SetFailErr(errors.New("keychain temporarily locked"))
		retryDelay := h.mgr.TargetRunner().processClaimedDelivery(*claimOut.Delivery, *claimOut.Message, inst.InstanceID, 2*time.Second)
		if retryDelay <= 0 {
			t.Fatalf("expected positive retry delay on ErrRedactionUnavailable, got %v", retryDelay)
		}

		got, err := h.store.DeliveryGet(ctx, delOut.Delivery.ID)
		if err != nil {
			t.Fatalf("DeliveryGet: %v", err)
		}
		if got.Status != domain.DeliveryStatusPending || got.AttemptCount != 0 {
			t.Fatalf("P1-7: ErrRedactionUnavailable must release unsent lease back to pending with 0 attempts, got status=%q attempts=%d", got.Status, got.AttemptCount)
		}
	})
}

// TestHardeningPRB_P1_7_RSSUnclosedTitleTagsLinearPerformance verifies P1-7 ③:
// A feed title containing thousands of unclosed &lt;b&gt; tags finishes in milliseconds (O(N), not O(N^2)).
func TestHardeningPRB_P1_7_RSSUnclosedTitleTagsLinearPerformance(t *testing.T) {
	ctx := context.Background()
	// 4,000 unclosed <b> tags in title (would perform ~16M char scans under O(N^2), <10ms under O(N)).
	unclosed := strings.Repeat("&lt;b&gt;", 4000) + "Fast Linear Title"
	feedXML := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <title>Linear Perf Feed</title>
  <link>https://feeds.example.com</link>
  <item>
    <guid>perf-1</guid>
    <title>` + unclosed + `</title>
    <link>https://feeds.example.com/1</link>
    <description>Plain body</description>
  </item>
</channel></rss>`

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return makeMockGHResp(req, 200, feedXML, map[string]string{"Content-Type": "application/rss+xml"}), nil
	})
	h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
		"feed_url": "https://feeds.example.com/perf.xml",
	}, "")

	start := time.Now()
	sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	elapsed := time.Since(start)
	if err != nil || sum.Committed != 1 {
		t.Fatalf("RSS sync failed: sum=%+v err=%v", sum, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("P1-7: RSS unclosed <b> title took %v (expected linear milliseconds)", elapsed)
	}
}

// TestHardeningPRB_PR_A_F2_SafeRedactErrorPreservesManifestHashMismatch verifies PR-A F2:
// safeRedactError retains plugins.ErrManifestHashMismatch when secret backend is unavailable.
func TestHardeningPRB_PR_A_F2_SafeRedactErrorPreservesManifestHashMismatch(t *testing.T) {
	orig := fmt.Errorf("%w: %w: secret-should-never-appear", plugins.ErrApprovalRequired, plugins.ErrManifestHashMismatch)
	redacted := safeRedactError(nil, ErrRedactionUnavailable, orig)
	if !errors.Is(redacted, ErrRedactionUnavailable) ||
		!errors.Is(redacted, plugins.ErrApprovalRequired) ||
		!errors.Is(redacted, plugins.ErrManifestHashMismatch) {
		t.Fatalf("expected safeRedactError to preserve ErrRedactionUnavailable + ErrApprovalRequired + ErrManifestHashMismatch, got %v", redacted)
	}
	if strings.Contains(redacted.Error(), "secret-should-never-appear") {
		t.Fatalf("safeRedactError leaked untrusted error text: %q", redacted.Error())
	}
}
