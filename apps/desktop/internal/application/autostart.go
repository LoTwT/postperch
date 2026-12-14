package application

import "github.com/egoist/mygo"

// AutostartManager controls whether PostPerch Desktop launches automatically at user login.
// Consumed by the PR-4c General Settings UI and startup visibility logic.
type AutostartManager interface {
	IsEnabled() (bool, error)
	SetEnabled(enabled bool) error
	WasOpenedAtLogin() bool
}

// MyGoAutostartManager connects AutostartManager to MyGo's native login-item APIs.
type MyGoAutostartManager struct{}

// NewMyGoAutostartManager returns an AutostartManager backed by mygo.App.
func NewMyGoAutostartManager() *MyGoAutostartManager {
	return &MyGoAutostartManager{}
}

func (*MyGoAutostartManager) IsEnabled() (bool, error) {
	return mygo.App.OpenAtLogin(), nil
}

func (*MyGoAutostartManager) SetEnabled(enabled bool) error {
	return mygo.App.SetOpenAtLogin(enabled)
}

func (*MyGoAutostartManager) WasOpenedAtLogin() bool {
	return mygo.App.WasOpenedAtLogin()
}
