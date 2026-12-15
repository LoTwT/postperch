package application

import (
	"sync"

	"github.com/egoist/mygo"
)

// PowerController abstracts system sleep/resume events and App Nap keep-running assertions.
type PowerController interface {
	OnResume(fn func()) (unsubscribe func())
	KeepRunning(reason string) (release func())
}

// MyGoPowerController connects PowerController to mygo.Power.
type MyGoPowerController struct{}

// NewMyGoPowerController returns a PowerController backed by mygo.Power.
func NewMyGoPowerController() *MyGoPowerController {
	return &MyGoPowerController{}
}

func (*MyGoPowerController) OnResume(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	return mygo.Power.OnResume(fn)
}

// KeepRunning acquires a mygo.Power.KeepRunning assertion to prevent macOS App Nap throttling.
// If called before mygo.App is ready, acquisition is deferred to App.WhenReady and safely skipped
// if the returned release function is invoked beforehand.
func (*MyGoPowerController) KeepRunning(reason string) func() {
	if mygo.App.IsReady() {
		return mygo.Power.KeepRunning(reason)
	}

	var (
		mu       sync.Mutex
		released bool
		inner    func()
	)
	mygo.App.WhenReady(func() {
		mu.Lock()
		if released {
			mu.Unlock()
			return
		}
		mu.Unlock()

		r := mygo.Power.KeepRunning(reason)

		mu.Lock()
		if released {
			mu.Unlock()
			if r != nil {
				r()
			}
			return
		}
		inner = r
		mu.Unlock()
	})

	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			released = true
			r := inner
			inner = nil
			mu.Unlock()
			if r != nil {
				r()
			}
		})
	}
}

// NoopPowerController is a no-op PowerController for isolated tests.
type NoopPowerController struct{}

func (NoopPowerController) OnResume(func()) func()    { return func() {} }
func (NoopPowerController) KeepRunning(string) func() { return func() {} }
