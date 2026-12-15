package ui

import (
	"fmt"
	"log"
	"sync"
	"time"
)

// StartupMilestones captures the three independent startup latency milestones
// required by F15 (docs/specs/desktop.md §7.1 / docs/specs/moejs-plugins.md §6.2):
//   - CoreReady: SQLite store, EventBus, lease timer, and plugin scheduler initialized
//   - WindowReady: native window OnReadyToShow fired after drawing its first frame
//   - FirstInteractive: initial inbox list loaded and first interactive UI frame committed
type StartupMilestones struct {
	BootTime           time.Time
	CoreReady          time.Duration
	CoreReadySet       bool
	WindowReady        time.Duration
	WindowReadySet     bool
	FirstInteractive   time.Duration
	FirstInteractiveOK bool
	LoadedMessages     int
}

// StartupTracker records the three F15 startup milestones at most once each
// and emits structured, secret-free diagnostic log lines.
type StartupTracker struct {
	mu     sync.Mutex
	boot   time.Time
	logf   func(format string, args ...any)
	snap   StartupMilestones
	window bool
	view   bool
	loaded int
}

// NewStartupTracker creates a StartupTracker anchored at bootTime.
// When bootTime is zero, time.Now() is used.
func NewStartupTracker(bootTime time.Time, logf func(format string, args ...any)) *StartupTracker {
	if bootTime.IsZero() {
		bootTime = time.Now()
	}
	if logf == nil {
		logf = log.Printf
	}
	return &StartupTracker{
		boot: bootTime,
		logf: logf,
		snap: StartupMilestones{BootTime: bootTime},
	}
}

// MarkCoreReady records the core_ready milestone once.
func (t *StartupTracker) MarkCoreReady(at time.Time) time.Duration {
	if t == nil {
		return 0
	}
	if at.IsZero() {
		at = time.Now()
	}
	t.mu.Lock()
	if t.snap.CoreReadySet {
		d := t.snap.CoreReady
		t.mu.Unlock()
		return d
	}
	d := clampNonNegative(at.Sub(t.boot))
	t.snap.CoreReady = d
	t.snap.CoreReadySet = true
	logf := t.logf
	t.mu.Unlock()

	logf("postperch: startup milestone=core_ready elapsed_ms=%d", d.Milliseconds())
	return d
}

// MarkWindowReady records the window_ready (OnReadyToShow) milestone once.
func (t *StartupTracker) MarkWindowReady(at time.Time) time.Duration {
	if t == nil {
		return 0
	}
	if at.IsZero() {
		at = time.Now()
	}
	t.mu.Lock()
	if t.snap.WindowReadySet {
		d := t.snap.WindowReady
		t.mu.Unlock()
		return d
	}
	d := clampNonNegative(at.Sub(t.boot))
	if t.snap.CoreReadySet && d < t.snap.CoreReady {
		d = t.snap.CoreReady
	}
	t.snap.WindowReady = d
	t.snap.WindowReadySet = true
	t.window = true
	logf := t.logf
	t.mu.Unlock()

	logf("postperch: startup milestone=window_ready elapsed_ms=%d", d.Milliseconds())
	return d
}

// MarkFirstInteractive records the first_interactive milestone once the initial inbox
// list has rendered and the UI main thread has processed its first interactive turn.
func (t *StartupTracker) MarkFirstInteractive(at time.Time, loadedMessages int) time.Duration {
	if t == nil {
		return 0
	}
	if at.IsZero() {
		at = time.Now()
	}
	t.mu.Lock()
	if t.snap.FirstInteractiveOK {
		d := t.snap.FirstInteractive
		t.mu.Unlock()
		return d
	}
	d := clampNonNegative(at.Sub(t.boot))
	if t.snap.WindowReadySet && d < t.snap.WindowReady {
		d = t.snap.WindowReady
	}
	if t.snap.CoreReadySet && d < t.snap.CoreReady {
		d = t.snap.CoreReady
	}
	t.snap.FirstInteractive = d
	t.snap.FirstInteractiveOK = true
	t.snap.LoadedMessages = loadedMessages
	t.view = true
	t.loaded = loadedMessages
	logf := t.logf
	t.mu.Unlock()

	logf("postperch: startup milestone=first_interactive elapsed_ms=%d loaded_messages=%d", d.Milliseconds(), loadedMessages)
	return d
}

// Snapshot returns a copy of all recorded startup milestones.
func (t *StartupTracker) Snapshot() StartupMilestones {
	if t == nil {
		return StartupMilestones{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snap
}

// FormatSummary formats a compact, user-facing summary for the Diagnostics view.
func (m StartupMilestones) FormatSummary() string {
	if !m.CoreReadySet && !m.WindowReadySet && !m.FirstInteractiveOK {
		return ""
	}
	corePart := "--"
	if m.CoreReadySet {
		corePart = fmt.Sprintf("%d ms", m.CoreReady.Milliseconds())
	}
	winPart := "--"
	if m.WindowReadySet {
		winPart = fmt.Sprintf("%d ms", m.WindowReady.Milliseconds())
	}
	interPart := "--"
	if m.FirstInteractiveOK {
		interPart = fmt.Sprintf("%d ms", m.FirstInteractive.Milliseconds())
	}
	return fmt.Sprintf("核心 %s · 窗口 %s · 可交互 %s", corePart, winPart, interPart)
}

func clampNonNegative(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d
}

// StartupCoordinator coordinates OnReadyToShow (window_ready) and the first successful
// inbox list load (OnInitialInboxReady), posting MarkFirstInteractive onto the UI main
// thread exactly once after BOTH milestones have occurred regardless of arrival order (F15).
type StartupCoordinator struct {
	tracker *StartupTracker
	post    func(func())
	now     func() time.Time

	mu                     sync.Mutex
	windowReadySeen        bool
	initialViewReadySeen   bool
	initialLoadedMessages  int
	firstInteractivePosted bool
}

// NewStartupCoordinator creates a StartupCoordinator bound to tracker and UI-thread postFn.
func NewStartupCoordinator(tracker *StartupTracker, postFn func(func())) *StartupCoordinator {
	if postFn == nil {
		postFn = func(fn func()) { fn() }
	}
	return &StartupCoordinator{
		tracker: tracker,
		post:    postFn,
		now:     time.Now,
	}
}

// NotifyWindowReady records window_ready (idempotent) and advances first_interactive if inbox is already ready.
func (c *StartupCoordinator) NotifyWindowReady() {
	if c == nil || c.tracker == nil {
		return
	}
	c.tracker.MarkWindowReady(c.now())
	c.mu.Lock()
	c.windowReadySeen = true
	c.mu.Unlock()
	c.maybeEmitFirstInteractive()
}

// NotifyInboxReady records the first successful inbox list load (idempotent) and advances
// first_interactive if window_ready has already fired.
func (c *StartupCoordinator) NotifyInboxReady(loadedMessages int) {
	if c == nil || c.tracker == nil {
		return
	}
	c.mu.Lock()
	if !c.initialViewReadySeen {
		c.initialViewReadySeen = true
		c.initialLoadedMessages = loadedMessages
	}
	c.mu.Unlock()
	c.maybeEmitFirstInteractive()
}

func (c *StartupCoordinator) maybeEmitFirstInteractive() {
	c.mu.Lock()
	ready := c.windowReadySeen && c.initialViewReadySeen && !c.firstInteractivePosted
	loaded := c.initialLoadedMessages
	if ready {
		c.firstInteractivePosted = true
	}
	c.mu.Unlock()
	if !ready {
		return
	}
	c.post(func() {
		c.tracker.MarkFirstInteractive(c.now(), loaded)
	})
}
