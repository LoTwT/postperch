package ui

import (
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	mygoui "github.com/egoist/mygo/ui"
)

var (
	activeInboxControllersMu sync.Mutex
	activeInboxControllers   = make(map[*inboxController]struct{})
)

func init() {
	onInboxControllerCreated = func(c *inboxController) {
		activeInboxControllersMu.Lock()
		activeInboxControllers[c] = struct{}{}
		activeInboxControllersMu.Unlock()
	}
	onInboxControllerClosed = func(c *inboxController) {
		activeInboxControllersMu.Lock()
		delete(activeInboxControllers, c)
		activeInboxControllersMu.Unlock()
	}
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

// mountObservableMainView mounts NewMainViewWithOptions with an attached inboxViewHandle
// and guarantees clean controller shutdown before AppService.Close() under -race.
func mountObservableMainView(
	t *testing.T,
	svc *application.AppService,
	opts MainViewOptions,
	w, h float32,
) (*mygoui.Tester, *inboxViewHandle) {
	t.Helper()
	view := newInboxViewHandle()
	opts.viewHandle = view
	tt := mygoui.NewTester(NewMainViewWithOptions(svc, opts), w, h)
	t.Cleanup(func() {
		view.Close()
	})
	waitForInboxIdle(t, tt, view)
	return tt, view
}

// waitForInboxIdle deterministically drains all in-flight async single-flight inbox refreshes,
// async list/detail loads, and queued UI-thread Post callbacks without polling time.Sleep.
// Passing view == nil waits for all currently active non-closed inboxController instances.
func waitForInboxIdle(t *testing.T, tt *mygoui.Tester, view *inboxViewHandle) {
	t.Helper()
	const maxWait = 5 * time.Second
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()

	getTargets := func() []*inboxController {
		if view != nil {
			if c := view.controller(); c != nil {
				return []*inboxController{c}
			}
			return nil
		}
		return snapshotActiveInboxControllers()
	}

	for {
		// Pump the MyGo tester frame so any posted UI-thread callbacks run.
		tt.Frame()

		targets := getTargets()
		var busy *inboxController
		for _, c := range targets {
			if !c.isIdle() {
				busy = c
				break
			}
		}
		if busy == nil {
			// Run one more frame to ensure no newly queued follow-up refresh started on the last frame.
			tt.Frame()
			allIdle := true
			for _, c := range getTargets() {
				if !c.isIdle() {
					busy = c
					allIdle = false
					break
				}
			}
			if allIdle {
				return
			}
		}

		// Wait deterministically on the busy controller's wakeup channel (signaled immediately
		// when background goroutines finish and post back to uiCtx).
		select {
		case <-busy.asyncWakeCh:
		case <-deadline.C:
			t.Fatalf(
				"waitForInboxIdle timed out after %v (inFlight=%v queued=%v asyncInFlight=%d)",
				maxWait,
				busy.inboxReloadInFlight.Load(),
				busy.inboxReloadQueued.Load(),
				busy.asyncInFlight.Load(),
			)
		}
	}
}

// waitForSingleFlightAttemptDone drains an in-flight async single-flight attempt (including
// transient failure paths that leave inboxReloadQueued=true while arming a retry backoff timer).
func waitForSingleFlightAttemptDone(t *testing.T, tt *mygoui.Tester, view *inboxViewHandle) {
	t.Helper()
	const maxWait = 5 * time.Second
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()

	c := view.controller()
	if c == nil {
		t.Fatalf("waitForSingleFlightAttemptDone: controller not attached")
	}
	for {
		tt.Frame()
		if !c.inboxReloadInFlight.Load() && c.asyncInFlight.Load() == 0 {
			return
		}
		select {
		case <-c.asyncWakeCh:
		case <-deadline.C:
			t.Fatalf(
				"waitForSingleFlightAttemptDone timed out after %v (inFlight=%v asyncInFlight=%d)",
				maxWait,
				c.inboxReloadInFlight.Load(),
				c.asyncInFlight.Load(),
			)
		}
	}
}
