package application

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/egoist/mygo"
)

// ErrAlreadyRunning indicates another PostPerch instance already owns the single-instance lock.
var ErrAlreadyRunning = errors.New("application: another PostPerch instance is already running")

// SecondInstanceHandler is invoked on the primary instance when a second launch forwards its args.
type SecondInstanceHandler func(args []string, workingDir string)

// SingleInstanceGuard enforces single-instance ownership of a Desktop data directory and
// forwards second-instance activation requests to the running primary instance.
type SingleInstanceGuard interface {
	Acquire() (bool, error)
	OnSecondInstance(fn SecondInstanceHandler) (unsubscribe func())
	Release() error
}

type secondInstanceEntry struct {
	id uint64
	fn SecondInstanceHandler
}

// FileSingleInstanceGuard enforces single-instance exclusion per DataDir via an OS file lock.
type FileSingleInstanceGuard struct {
	lockPath string

	mu       sync.Mutex
	lockFile *os.File

	handlerMu sync.RWMutex
	nextID    uint64
	handlers  []secondInstanceEntry
}

// NewFileSingleInstanceGuard creates a file-lock-backed SingleInstanceGuard at lockPath.
func NewFileSingleInstanceGuard(lockPath string) *FileSingleInstanceGuard {
	return &FileSingleInstanceGuard{lockPath: lockPath}
}

func (g *FileSingleInstanceGuard) Acquire() (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.lockFile != nil {
		return true, nil
	}
	dir := filepath.Dir(g.lockPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return false, fmt.Errorf("application: create lock directory: %w", err)
		}
	}
	f, err := os.OpenFile(g.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("application: open instance lock %q: %w", g.lockPath, err)
	}
	acquired, err := tryFlockExclusive(f)
	if err != nil {
		_ = f.Close()
		return false, fmt.Errorf("application: lock instance file %q: %w", g.lockPath, err)
	}
	if !acquired {
		_ = f.Close()
		return false, nil
	}
	g.lockFile = f
	return true, nil
}

func (g *FileSingleInstanceGuard) OnSecondInstance(fn SecondInstanceHandler) func() {
	if fn == nil {
		return func() {}
	}
	g.handlerMu.Lock()
	g.nextID++
	id := g.nextID
	g.handlers = append(g.handlers, secondInstanceEntry{id: id, fn: fn})
	g.handlerMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			g.handlerMu.Lock()
			defer g.handlerMu.Unlock()
			for i, entry := range g.handlers {
				if entry.id == id {
					g.handlers = append(g.handlers[:i], g.handlers[i+1:]...)
					break
				}
			}
		})
	}
}

// NotifySecondInstance invokes registered second-instance callbacks (useful in tests and forwarding).
func (g *FileSingleInstanceGuard) NotifySecondInstance(args []string, workingDir string) {
	g.handlerMu.RLock()
	snapshot := make([]SecondInstanceHandler, len(g.handlers))
	for i, entry := range g.handlers {
		snapshot[i] = entry.fn
	}
	g.handlerMu.RUnlock()

	for _, fn := range snapshot {
		invokeSafe(func() { fn(args, workingDir) })
	}
}

func (g *FileSingleInstanceGuard) Release() error {
	g.mu.Lock()
	f := g.lockFile
	g.lockFile = nil
	g.mu.Unlock()

	if f == nil {
		return nil
	}
	// Do not unlink the lock file; removing it would allow a concurrent instance to lock a different inode.
	unlockErr := unlockFlock(f)
	closeErr := f.Close()
	return errors.Join(unlockErr, closeErr)
}

// MyGoSingleInstanceGuard combines MyGo's desktop single-instance IPC (to focus the primary window
// on double launch) with a DataDir file lock to guarantee SQLite WAL exclusivity.
type MyGoSingleInstanceGuard struct {
	fileGuard *FileSingleInstanceGuard
}

// NewMyGoSingleInstanceGuard creates a production SingleInstanceGuard backed by mygo.App and flock.
func NewMyGoSingleInstanceGuard(lockPath string) *MyGoSingleInstanceGuard {
	return &MyGoSingleInstanceGuard{
		fileGuard: NewFileSingleInstanceGuard(lockPath),
	}
}

func (g *MyGoSingleInstanceGuard) Acquire() (bool, error) {
	if !mygo.App.RequestSingleInstanceLock() {
		return false, nil
	}
	return g.fileGuard.Acquire()
}

func (g *MyGoSingleInstanceGuard) OnSecondInstance(fn SecondInstanceHandler) func() {
	if fn == nil {
		return func() {}
	}
	unsubMyGo := mygo.App.OnSecondInstance(fn)
	unsubFile := g.fileGuard.OnSecondInstance(fn)
	var once sync.Once
	return func() {
		once.Do(func() {
			unsubMyGo()
			unsubFile()
		})
	}
}

func (g *MyGoSingleInstanceGuard) Release() error {
	return g.fileGuard.Release()
}
