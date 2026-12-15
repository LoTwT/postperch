package application

import (
	"errors"
	"strings"
	"sync"

	"github.com/egoist/mygo"
)

// ErrAutostartRequiresApproval indicates that macOS registered the login item in SMAppService
// RequiresApproval state and the user must approve it in System Settings > General > Login Items.
var ErrAutostartRequiresApproval = errors.New("autostart requires approval in System Settings > General > Login Items")

// IsAutostartRequiresApproval reports whether err represents a macOS SMAppService RequiresApproval
// pending state (either our typed sentinel or MyGo's darwin SMAppService approval message).
func IsAutostartRequiresApproval(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrAutostartRequiresApproval) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "login items") ||
		strings.Contains(lower, "requiresapproval") ||
		strings.Contains(lower, "requires approval")
}

// AutostartManager controls whether PostPerch Desktop launches automatically at user login.
// Consumed by the PR-4c General Settings UI and startup visibility logic.
type AutostartManager interface {
	IsEnabled() (bool, error)
	SetEnabled(enabled bool) error
	WasOpenedAtLogin() bool
}

// AutostartBackend abstracts the underlying platform login-item API (mygo.App in production).
type AutostartBackend interface {
	OpenAtLogin() bool
	SetOpenAtLogin(open bool) error
	WasOpenedAtLogin() bool
}

type mygoAutostartBackend struct{}

func (mygoAutostartBackend) OpenAtLogin() bool              { return mygo.App.OpenAtLogin() }
func (mygoAutostartBackend) SetOpenAtLogin(open bool) error { return mygo.App.SetOpenAtLogin(open) }
func (mygoAutostartBackend) WasOpenedAtLogin() bool         { return mygo.App.WasOpenedAtLogin() }

// MyGoAutostartManager provides idempotent login-item management on top of mygo.App,
// avoiding macOS SMAppService duplicate-registration errors (e.g. kSMErrorAlreadyRegistered)
// while preserving real platform errors.
type MyGoAutostartManager struct {
	mu      sync.Mutex
	backend AutostartBackend
}

// NewMyGoAutostartManager returns an AutostartManager backed by mygo.App.
func NewMyGoAutostartManager() *MyGoAutostartManager {
	return NewAutostartManager(mygoAutostartBackend{})
}

// NewAutostartManager constructs a MyGoAutostartManager with a custom AutostartBackend.
func NewAutostartManager(backend AutostartBackend) *MyGoAutostartManager {
	if backend == nil {
		backend = mygoAutostartBackend{}
	}
	return &MyGoAutostartManager{backend: backend}
}

func (m *MyGoAutostartManager) resolveBackend() AutostartBackend {
	if m.backend == nil {
		return mygoAutostartBackend{}
	}
	return m.backend
}

func (m *MyGoAutostartManager) IsEnabled() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveBackend().OpenAtLogin(), nil
}

func (m *MyGoAutostartManager) SetEnabled(enabled bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	backend := m.resolveBackend()
	// Short-circuit repeated enable to avoid macOS SMAppService kSMErrorAlreadyRegistered.
	// Disable always delegates to the backend so pending RequiresApproval registrations
	// (where OpenAtLogin reports false) are cleanly unregistered.
	if enabled && backend.OpenAtLogin() {
		return nil
	}
	return backend.SetOpenAtLogin(enabled)
}

func (m *MyGoAutostartManager) WasOpenedAtLogin() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveBackend().WasOpenedAtLogin()
}
