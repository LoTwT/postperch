package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeTimerHandle struct {
	mu      sync.Mutex
	stopped bool
}

func (h *fakeTimerHandle) Stop() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return false
	}
	h.stopped = true
	return true
}

type fakeScheduler struct {
	mu      sync.Mutex
	armed   int
	handles []*fakeTimerHandle
}

func (s *fakeScheduler) AfterFunc(_ time.Duration, _ func()) service.TimerHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed++
	h := &fakeTimerHandle{}
	s.handles = append(s.handles, h)
	return h
}

func (s *fakeScheduler) allStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range s.handles {
		h.mu.Lock()
		stopped := h.stopped
		h.mu.Unlock()
		if !stopped {
			return false
		}
	}
	return true
}

type fakePower struct {
	mu                sync.Mutex
	resumeListeners   []func()
	keepRunningCount  int
	keepRunningActive int
	lastReason        string
	onRelease         func()
}

func (p *fakePower) OnResume(fn func()) func() {
	p.mu.Lock()
	idx := len(p.resumeListeners)
	p.resumeListeners = append(p.resumeListeners, fn)
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		if idx < len(p.resumeListeners) {
			p.resumeListeners[idx] = nil
		}
		p.mu.Unlock()
	}
}

func (p *fakePower) TriggerResume() {
	p.mu.Lock()
	fns := append([]func(){}, p.resumeListeners...)
	p.mu.Unlock()
	for _, fn := range fns {
		if fn != nil {
			fn()
		}
	}
}

func (p *fakePower) KeepRunning(reason string) func() {
	p.mu.Lock()
	p.keepRunningCount++
	p.keepRunningActive++
	p.lastReason = reason
	p.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.keepRunningActive--
			cb := p.onRelease
			p.mu.Unlock()
			if cb != nil {
				cb()
			}
		})
	}
}

type fakeAutostart struct {
	enabled       bool
	openedAtLogin bool
}

func (a *fakeAutostart) IsEnabled() (bool, error) { return a.enabled, nil }
func (a *fakeAutostart) SetEnabled(v bool) error  { a.enabled = v; return nil }
func (a *fakeAutostart) WasOpenedAtLogin() bool   { return a.openedAtLogin }

type memKeychain struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *memKeychain) Get(key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[key]
	if !ok {
		return nil, secrets.ErrSecretNotFound
	}
	return append([]byte(nil), v...), nil
}

func (m *memKeychain) Set(key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[key] = append([]byte(nil), value...)
	return nil
}

func (m *memKeychain) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

func TestResolveDataPathsIsolatesProdAndDev(t *testing.T) {
	base := t.TempDir()
	prodFlag := false
	devFlag := true

	prodPaths, err := ResolveDataPaths(PathOptions{
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		IsPackaged: func() bool { return false },
		AppDataDir: func() (string, error) { return base, nil },
	})
	if err != nil {
		t.Fatalf("ResolveDataPaths prod: %v", err)
	}
	devPaths, err := ResolveDataPaths(PathOptions{
		IsDev:      &devFlag,
		IsDevBuild: &prodFlag,
		IsPackaged: func() bool { return false },
		AppDataDir: func() (string, error) { return base, nil },
	})
	if err != nil {
		t.Fatalf("ResolveDataPaths dev: %v", err)
	}

	if prodPaths.DataDir == devPaths.DataDir {
		t.Fatalf("prod and dev data dirs must differ: both %q", prodPaths.DataDir)
	}
	if filepath.Base(prodPaths.DataDir) != buildinfo.ProductionAppName {
		t.Fatalf("prod dir base = %q, want %q", filepath.Base(prodPaths.DataDir), buildinfo.ProductionAppName)
	}
	if filepath.Base(devPaths.DataDir) != buildinfo.DevAppName {
		t.Fatalf("dev dir base = %q, want %q", filepath.Base(devPaths.DataDir), buildinfo.DevAppName)
	}

	packagedProdDir := filepath.Join(base, buildinfo.ProductionAppName)
	pkgProdPaths, err := ResolveDataPaths(PathOptions{
		IsDev:       &prodFlag,
		IsDevBuild:  &prodFlag,
		IsPackaged:  func() bool { return true },
		UserDataDir: func() (string, error) { return packagedProdDir, nil },
	})
	if err != nil {
		t.Fatalf("ResolveDataPaths packaged prod: %v", err)
	}
	if pkgProdPaths.DataDir != packagedProdDir {
		t.Fatalf("packaged prod DataDir = %q, want %q", pkgProdPaths.DataDir, packagedProdDir)
	}

	// R1: A packaged `-tags postperch_dev` build whose bundle still reports the production
	// UserDataDir MUST be isolated away from the production data directory.
	pkgDevBuildPaths, err := ResolveDataPaths(PathOptions{
		IsDev:       &prodFlag, // simulates mygo.IsDev() == false in `mygo build`
		IsDevBuild:  &devFlag,  // simulates `-tags postperch_dev`
		IsPackaged:  func() bool { return true },
		UserDataDir: func() (string, error) { return packagedProdDir, nil },
	})
	if err != nil {
		t.Fatalf("ResolveDataPaths packaged dev build: %v", err)
	}
	if pkgDevBuildPaths.DataDir == packagedProdDir {
		t.Fatalf("packaged postperch_dev build must not reuse production DataDir %q", packagedProdDir)
	}
	if filepath.Base(pkgDevBuildPaths.DataDir) != buildinfo.DevAppName {
		t.Fatalf("packaged postperch_dev DataDir base = %q, want %q", filepath.Base(pkgDevBuildPaths.DataDir), buildinfo.DevAppName)
	}
	if !pkgDevBuildPaths.IsDev {
		t.Fatalf("expected IsDev=true for packaged postperch_dev build")
	}

	// `mygo dev` already appends " Dev" to PathUserData; keep it without doubling the suffix.
	packagedMyGoDevDir := filepath.Join(base, buildinfo.DevAppName)
	pkgMyGoDevPaths, err := ResolveDataPaths(PathOptions{
		IsDev:       &devFlag,
		IsDevBuild:  &prodFlag,
		IsPackaged:  func() bool { return true },
		UserDataDir: func() (string, error) { return packagedMyGoDevDir, nil },
	})
	if err != nil {
		t.Fatalf("ResolveDataPaths packaged mygo dev: %v", err)
	}
	if pkgMyGoDevPaths.DataDir != packagedMyGoDevDir {
		t.Fatalf("packaged mygo dev DataDir = %q, want %q", pkgMyGoDevPaths.DataDir, packagedMyGoDevDir)
	}
}

type strictSMAppServiceBackend struct {
	enabled          bool
	requiresApproval bool
	openedAtLogin    bool
	registerCalls    int
	unregisterCalls  int
	nextErr          error
}

// OpenAtLogin matches macOS SMAppService semantics: true only when enabled, false for both
// unregistered and RequiresApproval pending states.
func (b *strictSMAppServiceBackend) OpenAtLogin() bool      { return b.enabled }
func (b *strictSMAppServiceBackend) WasOpenedAtLogin() bool { return b.openedAtLogin }
func (b *strictSMAppServiceBackend) SetOpenAtLogin(open bool) error {
	if open {
		b.registerCalls++
	} else {
		b.unregisterCalls++
	}
	if b.nextErr != nil {
		err := b.nextErr
		b.nextErr = nil
		return err
	}
	if open {
		if b.enabled {
			return errors.New("kSMErrorAlreadyRegistered")
		}
		b.enabled = true
		b.requiresApproval = false
		return nil
	}
	// Matches MyGo's darwin unregister behavior: clears both enabled and RequiresApproval
	// registrations and is idempotent when already unregistered.
	b.enabled = false
	b.requiresApproval = false
	return nil
}

func TestMyGoAutostartManagerIdempotencyAndErrorPropagation(t *testing.T) {
	backend := &strictSMAppServiceBackend{openedAtLogin: true}
	mgr := NewAutostartManager(backend)

	if !mgr.WasOpenedAtLogin() {
		t.Fatalf("expected WasOpenedAtLogin=true")
	}

	// Repeated disable while already unregistered succeeds idempotently.
	if err := mgr.SetEnabled(false); err != nil {
		t.Fatalf("initial SetEnabled(false) failed: %v", err)
	}
	if err := mgr.SetEnabled(false); err != nil {
		t.Fatalf("repeated SetEnabled(false) failed: %v", err)
	}
	if backend.unregisterCalls != 2 {
		t.Fatalf("expected disable to always delegate to backend, got %d calls", backend.unregisterCalls)
	}

	// First enable registers once; second enable is idempotent and avoids kSMErrorAlreadyRegistered.
	if err := mgr.SetEnabled(true); err != nil {
		t.Fatalf("first SetEnabled(true) failed: %v", err)
	}
	if err := mgr.SetEnabled(true); err != nil {
		t.Fatalf("repeated SetEnabled(true) must be idempotent, got: %v", err)
	}
	if backend.registerCalls != 1 {
		t.Fatalf("expected 1 backend register call across repeated enable, got %d", backend.registerCalls)
	}
	if enabled, err := mgr.IsEnabled(); err != nil || !enabled {
		t.Fatalf("IsEnabled = (%v, %v), want (true, nil)", enabled, err)
	}

	// Disable clears enabled registration.
	if err := mgr.SetEnabled(false); err != nil {
		t.Fatalf("SetEnabled(false) failed: %v", err)
	}
	if enabled, err := mgr.IsEnabled(); err != nil || enabled {
		t.Fatalf("IsEnabled after disable = (%v, %v), want (false, nil)", enabled, err)
	}

	// R3: When SMAppService is in RequiresApproval (OpenAtLogin() == false, pending registration
	// present), SetEnabled(false) MUST still call backend.SetOpenAtLogin(false) to clear it.
	backend.requiresApproval = true
	prevUnregisters := backend.unregisterCalls
	if enabled, err := mgr.IsEnabled(); err != nil || enabled {
		t.Fatalf("RequiresApproval state should report OpenAtLogin=false, got (%v, %v)", enabled, err)
	}
	if err := mgr.SetEnabled(false); err != nil {
		t.Fatalf("SetEnabled(false) in RequiresApproval state failed: %v", err)
	}
	if backend.unregisterCalls != prevUnregisters+1 {
		t.Fatalf("expected SetEnabled(false) in RequiresApproval state to invoke backend unregister")
	}
	if backend.requiresApproval {
		t.Fatalf("expected pending RequiresApproval registration to be cleared")
	}

	// Real OS errors (e.g. requires user approval in System Settings) must propagate verbatim.
	wantApprovalErr := errors.New("login item requires user approval in System Settings")
	backend.nextErr = wantApprovalErr
	if err := mgr.SetEnabled(true); !errors.Is(err, wantApprovalErr) {
		t.Fatalf("SetEnabled(true) err = %v, want %v", err, wantApprovalErr)
	}
	if enabled, err := mgr.IsEnabled(); err != nil || enabled {
		t.Fatalf("IsEnabled after failed registration = (%v, %v), want (false, nil)", enabled, err)
	}
}

func TestAppServiceSingleInstanceProtectsWALAndForwardsActivation(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	guard1 := NewFileSingleInstanceGuard(filepath.Join(dataDir, lockFileName))
	power1 := &fakePower{}
	autostart1 := &fakeAutostart{}

	svc1, err := NewAppService(ctx, Options{
		Paths:          PathOptions{DataDir: dataDir},
		SingleInstance: guard1,
		SecretsOptions: secrets.Options{Keychain: &memKeychain{}},
		Power:          power1,
		Autostart:      autostart1,
		TimerScheduler: &fakeScheduler{},
	})
	if err != nil {
		t.Fatalf("NewAppService first instance failed: %v", err)
	}

	var activatedArgs []string
	var activatedDir string
	svc1.OnSecondInstance(func(args []string, workingDir string) {
		activatedArgs = append([]string(nil), args...)
		activatedDir = workingDir
	})

	// Seed a message in SQLite WAL before second launch attempt.
	created, err := svc1.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-1",
		ExternalID:  "item-1",
		Kind:        "article",
		Title:       "First Instance Message",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage on instance 1: %v", err)
	}

	// Second instance targeting the same DataDir must fail with ErrAlreadyRunning before touching SQLite.
	_, err = NewAppService(ctx, Options{
		Paths:          PathOptions{DataDir: dataDir},
		SecretsOptions: secrets.Options{Keychain: &memKeychain{}},
		Power:          &fakePower{},
		Autostart:      &fakeAutostart{},
		TimerScheduler: &fakeScheduler{},
	})
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second instance error = %v, want ErrAlreadyRunning", err)
	}

	// Forwarding second-instance signal triggers registered activation callback.
	guard1.NotifySecondInstance([]string{"--focus"}, "/tmp")
	if len(activatedArgs) != 1 || activatedArgs[0] != "--focus" || activatedDir != "/tmp" {
		t.Fatalf("unexpected second-instance activation payload: args=%v dir=%q", activatedArgs, activatedDir)
	}

	// Verify instance 1's SQLite WAL remains intact and writable.
	if _, err := svc1.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-1",
		ExternalID:  "item-2",
		Kind:        "article",
		Title:       "Second Message After Rejected Launch",
		Content:     "Still healthy",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("instance 1 write after second-instance rejection failed: %v", err)
	}

	// Autostart manager pass-through.
	if err := svc1.Autostart().SetEnabled(true); err != nil {
		t.Fatalf("Autostart.SetEnabled: %v", err)
	}
	if enabled, err := svc1.Autostart().IsEnabled(); err != nil || !enabled {
		t.Fatalf("Autostart.IsEnabled = (%v, %v), want (true, nil)", enabled, err)
	}

	if err := svc1.Close(); err != nil {
		t.Fatalf("svc1.Close: %v", err)
	}

	// After clean Close(), a subsequent instance can acquire the lock and read persisted messages.
	svc2, err := NewAppService(ctx, Options{
		Paths:          PathOptions{DataDir: dataDir},
		SecretsOptions: secrets.Options{Keychain: &memKeychain{}},
		Power:          &fakePower{},
		Autostart:      &fakeAutostart{},
		TimerScheduler: &fakeScheduler{},
	})
	if err != nil {
		t.Fatalf("NewAppService after Close failed: %v", err)
	}
	defer func() { _ = svc2.Close() }()

	list, err := svc2.ListMessages(ctx, domain.MessageListInput{})
	if err != nil {
		t.Fatalf("ListMessages after reopen: %v", err)
	}
	if len(list.Messages) != 2 {
		t.Fatalf("expected 2 persisted messages after reopen, got %d", len(list.Messages))
	}
	if _, err := svc2.GetMessage(ctx, created.Message.ID); err != nil {
		t.Fatalf("GetMessage(%q) after reopen: %v", created.Message.ID, err)
	}
}

func TestAppServiceStartupLeaseRecoveryPowerResumeKeepRunningAndGracefulClose(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, databaseFileName)
	clock := newFakeClock(time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC))

	// Pre-seed SQLite with a claimed delivery whose lease will be expired on AppService startup.
	seedStore, err := store.Open(ctx, store.Options{
		DBPath:   dbPath,
		Clock:    clock,
		LeaseTTL: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("seed store.Open: %v", err)
	}
	msgOut, err := seedStore.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-1",
		ExternalID:  "ext-1",
		Kind:        "event",
		Title:       "Lease Recovery Test",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("seed MessageCreate: %v", err)
	}
	if _, err := seedStore.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:            "webhook-1",
		PluginInstanceID:    "plugin-1",
		DestinationMetaJSON: json.RawMessage(`{}`),
		Idempotency:         domain.TargetIdempotencyDeliveryID,
		MaxAttempts:         3,
	}); err != nil {
		t.Fatalf("seed TargetConfigCreate: %v", err)
	}
	delOut, err := seedStore.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  "webhook-1",
		RequestID: "req-startup-1",
	})
	if err != nil {
		t.Fatalf("seed DeliveryCreate: %v", err)
	}
	claimed, err := seedStore.DeliveryClaim(ctx, domain.DeliveryClaimInput{
		TargetID: "webhook-1",
		LeaseTTL: 10 * time.Second,
	})
	if err != nil || claimed.Delivery == nil {
		t.Fatalf("seed DeliveryClaim: %v", err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatalf("seed store.Close: %v", err)
	}

	// Advance clock past lease expiry before AppService boots.
	clock.Advance(15 * time.Second)

	power := &fakePower{}
	sched := &fakeScheduler{}
	var order []string
	var orderMu sync.Mutex
	record := func(step string) {
		orderMu.Lock()
		order = append(order, step)
		orderMu.Unlock()
	}
	power.onRelease = func() { record("keep_running_released") }

	svc, err := NewAppService(ctx, Options{
		Paths:          PathOptions{DataDir: dataDir},
		Clock:          clock,
		LeaseTTL:       10 * time.Second,
		TimerScheduler: sched,
		SecretsOptions: secrets.Options{Keychain: &memKeychain{}},
		Power:          power,
		Autostart:      &fakeAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}

	// 1. Verify KeepRunning acquired on startup.
	if power.keepRunningCount != 1 || power.keepRunningActive != 1 {
		t.Fatalf("expected active KeepRunning=1, got count=%d active=%d", power.keepRunningCount, power.keepRunningActive)
	}

	// 2. Verify startup immediately recovered the expired delivery back to pending (delivery_id, attempt 1 < 3).
	d1, err := svc.Store().DeliveryGet(ctx, delOut.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet after startup recovery: %v", err)
	}
	if d1.Status != domain.DeliveryStatusPending {
		t.Fatalf("status after startup recovery = %q, want %q", d1.Status, domain.DeliveryStatusPending)
	}

	// 3. Re-claim the delivery, advance clock past its new lease, register resume hooks (one panicking, one healthy),
	//    and simulate Power.OnResume.
	claimed2, err := svc.Store().DeliveryClaim(ctx, domain.DeliveryClaimInput{
		TargetID: "webhook-1",
		LeaseTTL: 10 * time.Second,
	})
	if err != nil || claimed2.Delivery == nil {
		t.Fatalf("second DeliveryClaim: %v", err)
	}
	var extraResumeCalls atomic.Int32
	svc.RegisterResumeHook(func() { panic("boom in plugin resume hook") })
	svc.RegisterResumeHook(func() { extraResumeCalls.Add(1) })

	clock.Advance(12 * time.Second)
	power.TriggerResume()

	resumeDeadline := time.Now().Add(2 * time.Second)
	for extraResumeCalls.Load() != 1 && time.Now().Before(resumeDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if extraResumeCalls.Load() != 1 {
		t.Fatalf("expected healthy resume hook to run once despite panicking peer, got %d", extraResumeCalls.Load())
	}
	d2, err := svc.Store().DeliveryGet(ctx, delOut.Delivery.ID)
	if err != nil {
		t.Fatalf("DeliveryGet after OnResume: %v", err)
	}
	if d2.Status != domain.DeliveryStatusPending || d2.AttemptCount != 2 {
		t.Fatalf("after OnResume delivery = (status=%q, attempts=%d), want (pending, 2)", d2.Status, d2.AttemptCount)
	}

	// 4. Register LIFO shutdown hooks and an async event listener to verify graceful teardown order and idempotency.
	svc.RegisterShutdownHook(func(context.Context) { record("shutdown_1") })
	svc.RegisterShutdownHook(func(context.Context) { record("shutdown_2") })

	if err := svc.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	// Second Close is a safe no-op.
	if err := svc.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if power.keepRunningActive != 0 {
		t.Fatalf("KeepRunning was not released on Close (active=%d)", power.keepRunningActive)
	}
	if !sched.allStopped() {
		t.Fatalf("expected all armed lease timers to be stopped on Close")
	}
	wantOrder := []string{"shutdown_2", "shutdown_1", "keep_running_released"}
	if len(order) != len(wantOrder) {
		t.Fatalf("shutdown order = %v, want %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("shutdown order[%d] = %q, want %q (full=%v)", i, order[i], wantOrder[i], order)
		}
	}

	// Triggering resume after Close must not panic or touch closed store.
	power.TriggerResume()
}

func TestAppServiceMCPLifecycleDefaultDisabledAndGracefulClose(t *testing.T) {
	ctx := context.Background()
	svc, err := NewAppService(ctx, Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "test",
			Injected:       true,
		},
		Paths:          PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &memKeychain{}},
		Power:          NoopPowerController{},
		Autostart:      &fakeAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}

	// Default disabled: zero TCP port bound, core inbox still works.
	if st := svc.MCPStatus(); st.Enabled || st.Endpoint != "" || st.Port != 0 {
		t.Fatalf("expected MCP disabled by default, got %+v", st)
	}
	if svc.MCPEndpoint() != "" {
		t.Fatalf("expected empty MCPEndpoint by default")
	}

	var statusHistory []bool
	var historyMu sync.Mutex
	unsubStatus := svc.OnMCPStatusChange(func(s mcpserver.Status) {
		historyMu.Lock()
		statusHistory = append(statusHistory, s.Enabled)
		historyMu.Unlock()
	})
	defer unsubStatus()

	enabledStatus, err := svc.EnableMCP(ctx, mcpserver.EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("EnableMCP: %v", err)
	}
	if !enabledStatus.Enabled || enabledStatus.Port <= 0 || svc.MCPEndpoint() != enabledStatus.Endpoint {
		t.Fatalf("unexpected enabled MCP status: %+v", enabledStatus)
	}

	tok1, err := svc.MCP().Token()
	if err != nil || tok1 == "" {
		t.Fatalf("expected persisted token on EnableMCP: err=%v", err)
	}
	tok2, err := svc.RotateMCPToken(ctx)
	if err != nil || tok2 == "" || tok2 == tok1 {
		t.Fatalf("RotateMCPToken failed: err=%v", err)
	}

	baseBusSubs := svc.EventBus().SubscriptionCount()

	// Open an MCP session & resource subscription before closing AppService.
	initReq, _ := http.NewRequest(http.MethodPost, enabledStatus.Endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"app-test","version":"1.0"}}}`))
	initReq.Header.Set("Authorization", "Bearer "+tok2)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	initResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(initReq)
	if err != nil || initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize MCP via AppService failed: resp=%v err=%v", initResp, err)
	}
	sid := initResp.Header.Get("Mcp-Session-Id")
	_ = initResp.Body.Close()

	subReq, _ := http.NewRequest(http.MethodPost, enabledStatus.Endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"postperch://inbox"}}`))
	subReq.Header.Set("Authorization", "Bearer "+tok2)
	subReq.Header.Set("Mcp-Session-Id", sid)
	subReq.Header.Set("Content-Type", "application/json")
	subReq.Header.Set("Accept", "application/json, text/event-stream")
	subResp, err := (&http.Client{Timeout: 5 * time.Second}).Do(subReq)
	if err != nil || subResp.StatusCode != http.StatusOK {
		t.Fatalf("subscribe MCP via AppService failed: resp=%v err=%v", subResp, err)
	}
	_ = subResp.Body.Close()

	if svc.MCP().ActiveSubscriptions() != 1 || svc.EventBus().SubscriptionCount() != baseBusSubs+1 {
		t.Fatalf("expected 1 MCP subscription (+%d baseline bus subs) before AppService.Close, got mcp=%d bus=%d", baseBusSubs, svc.MCP().ActiveSubscriptions(), svc.EventBus().SubscriptionCount())
	}

	boundAddr := fmt.Sprintf("127.0.0.1:%d", enabledStatus.Port)
	if err := svc.Close(); err != nil {
		t.Fatalf("AppService.Close: %v", err)
	}

	if svc.MCPStatus().Enabled {
		t.Fatalf("expected MCP disabled after AppService.Close")
	}
	if svc.MCP().ActiveSubscriptions() != 0 || svc.EventBus().SubscriptionCount() != 0 {
		t.Fatalf("expected zero subscriptions after AppService.Close")
	}
	if conn, dialErr := net.DialTimeout("tcp", boundAddr, 200*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatalf("expected TCP listener closed after AppService.Close")
	}

	historyMu.Lock()
	defer historyMu.Unlock()
	if len(statusHistory) < 2 || !statusHistory[0] || statusHistory[len(statusHistory)-1] {
		t.Fatalf("expected MCP status transitions true -> ... -> false, got %v", statusHistory)
	}
}

func TestAppServicePendingDispatchesAndTargetLookup(t *testing.T) {
	ctx := context.Background()
	svc, err := NewAppService(ctx, Options{
		Paths:          PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &memKeychain{}},
		Power:          &fakePower{},
		Autostart:      &fakeAutostart{},
		TimerScheduler: &fakeScheduler{},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	req1 := svc.NextRequestID()
	req2 := svc.NextRequestID()
	if req1 == "" || req2 == "" || req1 == req2 {
		t.Fatalf("NextRequestID must generate distinct non-empty IDs: req1=%q req2=%q", req1, req2)
	}

	targetCfg, err := svc.Store().TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "webhook-app-test",
		PluginInstanceID: "plugin-app-test",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
		MaxAttempts:      3,
	})
	if err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}
	fetchedTarget, err := svc.GetTargetConfigByInstanceID(ctx, targetCfg.InstanceID)
	if err != nil || fetchedTarget.TargetID != targetCfg.TargetID {
		t.Fatalf("GetTargetConfigByInstanceID = (%+v, %v)", fetchedTarget, err)
	}

	msgOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-app",
		ExternalID:  "app-1",
		Kind:        "article",
		Title:       "AppService Pending Dispatch Test",
		Content:     "Body",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	if _, err := svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID:        req1,
		MessageID:        msgOut.Message.ID,
		TargetID:         targetCfg.TargetID,
		TargetInstanceID: targetCfg.InstanceID,
	}); err != nil {
		t.Fatalf("CreatePendingDispatch req1: %v", err)
	}
	if _, err := svc.CreatePendingDispatch(ctx, domain.PendingDispatchCreateInput{
		RequestID:        req2,
		MessageID:        msgOut.Message.ID,
		TargetID:         targetCfg.TargetID,
		TargetInstanceID: targetCfg.InstanceID,
	}); err != nil {
		t.Fatalf("CreatePendingDispatch req2: %v", err)
	}

	listed, err := svc.ListPendingDispatches(ctx, domain.PendingDispatchListInput{MessageID: domain.Ptr(msgOut.Message.ID)})
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListPendingDispatches = (%+v, %v), want 2", listed, err)
	}

	if _, err := svc.CreateDelivery(ctx, domain.DeliveryCreateInput{
		MessageID: msgOut.Message.ID,
		TargetID:  targetCfg.TargetID,
		RequestID: req1,
	}); err != nil {
		t.Fatalf("CreateDelivery req1: %v", err)
	}

	rec1, err := svc.ReconcilePendingDispatch(ctx, req1)
	if err != nil || !rec1.Found || rec1.Delivery == nil {
		t.Fatalf("ReconcilePendingDispatch(req1) = (%+v, %v), want found", rec1, err)
	}
	rec2, err := svc.ReconcilePendingDispatch(ctx, req2)
	if err != nil || rec2.Found || rec2.Delivery != nil {
		t.Fatalf("ReconcilePendingDispatch(req2) = (%+v, %v), want not found", rec2, err)
	}

	if err := svc.DeletePendingDispatch(ctx, req1); err != nil {
		t.Fatalf("DeletePendingDispatch(req1): %v", err)
	}
	if got, err := svc.GetPendingDispatch(ctx, req2); err != nil || got.RequestID != req2 {
		t.Fatalf("GetPendingDispatch(req2) = (%+v, %v)", got, err)
	}
}

func TestCustomDataDirValidationIsolationKeychainAndSingleInstanceR1(t *testing.T) {
	base := t.TempDir()
	appDataRoot := filepath.Join(base, "AppSupport")
	if err := os.MkdirAll(appDataRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll appDataRoot: %v", err)
	}
	prodFlag := false
	devFlag := true
	appDataFn := func() (string, error) { return appDataRoot, nil }

	// 1. Reject relative path.
	if _, err := ResolveDataPaths(PathOptions{
		DataDir:    "relative/postperch-data",
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		AppDataDir: appDataFn,
	}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir for relative path, got %v", err)
	}

	// 2. Reject symlink target directory AND symlink existing parent directory.
	realTarget := filepath.Join(base, "real-dir")
	if err := os.MkdirAll(realTarget, 0o700); err != nil {
		t.Fatalf("MkdirAll realTarget: %v", err)
	}
	symlinkDir := filepath.Join(base, "sym-dir")
	if err := os.Symlink(realTarget, symlinkDir); err != nil {
		t.Fatalf("Symlink target: %v", err)
	}
	if _, err := ResolveDataPaths(PathOptions{
		DataDir:    symlinkDir,
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		AppDataDir: appDataFn,
	}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir for symlink target dir, got %v", err)
	}
	if _, err := ResolveDataPaths(PathOptions{
		DataDir:    filepath.Join(symlinkDir, "nested-child"),
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		AppDataDir: appDataFn,
	}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir for symlink parent dir, got %v", err)
	}

	// 3. Reject existing directory with group/world writable permissions (mode & 0o022 != 0).
	looseDir := filepath.Join(base, "loose-dir")
	if err := os.MkdirAll(looseDir, 0o700); err != nil {
		t.Fatalf("MkdirAll looseDir: %v", err)
	}
	if err := os.Chmod(looseDir, 0o775); err != nil {
		t.Fatalf("Chmod 0775: %v", err)
	}
	if _, err := ResolveDataPaths(PathOptions{
		DataDir:    looseDir,
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		AppDataDir: appDataFn,
	}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir for group-writable dir (0775), got %v", err)
	}
	if err := os.Chmod(looseDir, 0o707); err != nil {
		t.Fatalf("Chmod 0707: %v", err)
	}
	if _, err := ResolveDataPaths(PathOptions{
		DataDir:    looseDir,
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		AppDataDir: appDataFn,
	}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir for world-writable dir (0707), got %v", err)
	}

	// 4. Reject dev <-> prod default data directory cross-reuse (both exact and subpath).
	defaultProdDir := filepath.Join(appDataRoot, buildinfo.ProductionAppName)
	defaultDevDir := filepath.Join(appDataRoot, buildinfo.DevAppName)

	if _, err := ResolveDataPaths(PathOptions{
		DataDir:    defaultProdDir,
		IsDev:      &devFlag,
		IsDevBuild: &devFlag,
		AppDataDir: appDataFn,
	}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir when dev build targets default prod dir, got %v", err)
	}
	if _, err := ResolveDataPaths(PathOptions{
		DataDir:    filepath.Join(defaultProdDir, "sub"),
		IsDev:      &devFlag,
		IsDevBuild: &devFlag,
		AppDataDir: appDataFn,
	}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir when dev build targets subpath of default prod dir, got %v", err)
	}
	if _, err := ResolveDataPaths(PathOptions{
		DataDir:    defaultDevDir,
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		AppDataDir: appDataFn,
	}); !errors.Is(err, ErrInvalidDataDir) {
		t.Fatalf("expected ErrInvalidDataDir when prod build targets default dev dir, got %v", err)
	}

	// 5. Valid custom isolated dirs derive distinct Keychain service namespaces and single-instance names,
	//    and their AppService instances / file locks do not interfere with each other or defaults.
	isoDirA := filepath.Join(base, "isolated-a")
	isoDirB := filepath.Join(base, "isolated-b")

	pathsA, err := ResolveDataPaths(PathOptions{
		DataDir:    isoDirA,
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		AppDataDir: appDataFn,
	})
	if err != nil {
		t.Fatalf("ResolveDataPaths(isoDirA): %v", err)
	}
	pathsB, err := ResolveDataPaths(PathOptions{
		DataDir:    isoDirB,
		IsDev:      &prodFlag,
		IsDevBuild: &prodFlag,
		AppDataDir: appDataFn,
	})
	if err != nil {
		t.Fatalf("ResolveDataPaths(isoDirB): %v", err)
	}
	if !pathsA.IsIsolated || !pathsB.IsIsolated {
		t.Fatalf("expected IsIsolated=true for custom dirs, got A=%v B=%v", pathsA.IsIsolated, pathsB.IsIsolated)
	}
	if !strings.HasPrefix(pathsA.KeychainService, buildinfo.ProductionBundleID+".isolated.") {
		t.Fatalf("unexpected isolated KeychainService A: %q", pathsA.KeychainService)
	}
	if pathsA.KeychainService == pathsB.KeychainService {
		t.Fatalf("distinct isolated dirs must derive distinct KeychainService namespaces: %q", pathsA.KeychainService)
	}
	if pathsA.SingleInstanceAppName == "" || pathsA.SingleInstanceAppName == buildinfo.ProductionAppName || pathsA.SingleInstanceAppName == pathsB.SingleInstanceAppName {
		t.Fatalf("isolated single-instance app names must be distinct and non-default: A=%q B=%q", pathsA.SingleInstanceAppName, pathsB.SingleInstanceAppName)
	}

	// Verify NewAppService automatically binds the derived KeychainService when using an isolated DataDir
	// (without touching the default production Keychain namespace), and independent single-instance locks coexist.
	svcA, err := NewAppService(context.Background(), Options{
		Paths: PathOptions{
			DataDir:    isoDirA,
			IsDev:      &prodFlag,
			IsDevBuild: &prodFlag,
			AppDataDir: appDataFn,
		},
		Power:     NoopPowerController{},
		Autostart: &fakeAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService(isoDirA): %v", err)
	}
	defer func() { _ = svcA.Close() }()

	if !buildinfo.IsDevBuild() {
		if gotSvc := secrets.KeychainService(svcA.Secrets()); gotSvc != pathsA.KeychainService {
			t.Fatalf("AppService KeychainService = %q, want %q", gotSvc, pathsA.KeychainService)
		}
	}

	// Second isolated instance at isoDirB acquires its own independent single-instance lock simultaneously.
	svcB, err := NewAppService(context.Background(), Options{
		Paths: PathOptions{
			DataDir:    isoDirB,
			IsDev:      &prodFlag,
			IsDevBuild: &prodFlag,
			AppDataDir: appDataFn,
		},
		Power:     NoopPowerController{},
		Autostart: &fakeAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService(isoDirB) should not collide with isoDirA lock: %v", err)
	}
	defer func() { _ = svcB.Close() }()

	// A duplicate instance pointing at the SAME isoDirA MUST be rejected by its file lock.
	if _, err := NewAppService(context.Background(), Options{
		Paths: PathOptions{
			DataDir:    isoDirA,
			IsDev:      &prodFlag,
			IsDevBuild: &prodFlag,
			AppDataDir: appDataFn,
		},
		Power:     NoopPowerController{},
		Autostart: &fakeAutostart{},
	}); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("expected ErrAlreadyRunning for duplicate instance at isoDirA, got %v", err)
	}

	// 6. R1 Fix Round 2: /tmp, /var, and /private/tmp themselves MUST all be rejected as targets,
	//    while isolated 0700 or not-yet-created subdirectories under /tmp/<subdir> MUST succeed.
	if runtime.GOOS == "darwin" {
		for _, forbidden := range []string{"/tmp", "/var", "/private/tmp"} {
			if _, err := ResolveDataPaths(PathOptions{
				DataDir:    forbidden,
				IsDev:      &prodFlag,
				IsDevBuild: &prodFlag,
				AppDataDir: appDataFn,
			}); !errors.Is(err, ErrInvalidDataDir) {
				t.Fatalf("expected ErrInvalidDataDir for forbidden root dir %q, got %v", forbidden, err)
			}
		}

		tmpParent, err := os.MkdirTemp("/private/tmp", "postperch-r1-test-*")
		if err != nil {
			t.Fatalf("MkdirTemp under /private/tmp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmpParent) })
		if err := os.Chmod(tmpParent, 0o700); err != nil {
			t.Fatalf("Chmod 0700 tmpParent: %v", err)
		}

		// Access both an existing 0700 dir and a not-yet-created subdir via /tmp/<...> symlink ancestor.
		viaTmpExisting := filepath.Join("/tmp", filepath.Base(tmpParent))
		gotExisting, err := ResolveDataPaths(PathOptions{
			DataDir:    viaTmpExisting,
			IsDev:      &prodFlag,
			IsDevBuild: &prodFlag,
			AppDataDir: appDataFn,
		})
		if err != nil {
			t.Fatalf("expected existing 0700 subdir via /tmp (%q) to succeed, got %v", viaTmpExisting, err)
		}
		if gotExisting.DataDir != tmpParent || !gotExisting.IsIsolated {
			t.Fatalf("unexpected resolved existing /tmp subdir: %+v (want DataDir=%q IsIsolated=true)", gotExisting, tmpParent)
		}

		viaTmpNew := filepath.Join("/tmp", filepath.Base(tmpParent), "fresh-child")
		gotNew, err := ResolveDataPaths(PathOptions{
			DataDir:    viaTmpNew,
			IsDev:      &prodFlag,
			IsDevBuild: &prodFlag,
			AppDataDir: appDataFn,
		})
		if err != nil {
			t.Fatalf("expected not-yet-created subdir via /tmp (%q) to succeed, got %v", viaTmpNew, err)
		}
		wantNew := filepath.Join(tmpParent, "fresh-child")
		if gotNew.DataDir != wantNew || !gotNew.IsIsolated {
			t.Fatalf("unexpected resolved new /tmp subdir: %+v (want DataDir=%q IsIsolated=true)", gotNew, wantNew)
		}
	}
}
