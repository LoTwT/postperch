package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	_ "modernc.org/sqlite"
)

const (
	defaultBusyTimeout     = 5 * time.Second
	defaultRollbackTimeout = 2 * time.Second
	defaultLeaseTTL        = 30 * time.Second
	defaultFileMaxConns    = 4
)

// CommitHook is invoked after a write transaction commits and the store's write mutex is released.
type CommitHook func(events []domain.DomainEvent)

// Options configures SQLiteStore initialization.
type Options struct {
	DBPath          string
	Clock           domain.Clock
	IDGenerator     domain.IDGenerator
	BusyTimeout     time.Duration
	RollbackTimeout time.Duration
	LeaseTTL        time.Duration
	MaxOpenConns    int
	PluginKVLimits  PluginKVLimits
	OnHookPanic     func(recovered any)
}

type hookEntry struct {
	id   uint64
	hook CommitHook
}

// SQLiteStore owns the PostPerch Desktop SQLite database, single-writer serialization,
// transactional outbox events, monotonic resource watermarks, and post-commit hook dispatch.
type SQLiteStore struct {
	db              *sql.DB
	clock           domain.Clock
	idGen           domain.IDGenerator
	rollbackTimeout time.Duration
	leaseTTL        time.Duration
	kvLimits        PluginKVLimits
	onHookPanic     func(recovered any)

	writeMu sync.Mutex

	hookMu     sync.RWMutex
	nextHookID uint64
	hooks      []hookEntry

	// Test-only hooks for verifying R1-a rollback behavior, EventList snapshot isolation,
	// batch rollback atomicity, and retention foreign-key step rollback.
	rollbackFunc             func(ctx context.Context, conn *sql.Conn) error
	onRollbackFailure        func(err error)
	beforeEventListQueryHook func()
	beforeBatchItemHook      func(index int, entityID string) error
	beforeRetentionStepHook  func(step string) error
}

// Open opens (and initializes if new) the independent Desktop SQLite database.
func Open(ctx context.Context, opts Options) (*SQLiteStore, error) {
	if strings.TrimSpace(opts.DBPath) == "" {
		return nil, domain.InvalidArgument("db_path must be a non-empty string")
	}

	isMemory := opts.DBPath == ":memory:"
	if isMemory && opts.MaxOpenConns > 1 {
		return nil, domain.InvalidArgument("in-memory sqlite database does not support MaxOpenConns > 1")
	}
	if !isMemory {
		dir := filepath.Dir(opts.DBPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create database directory: %w", err)
			}
		}
	}

	busyTimeout := opts.BusyTimeout
	if busyTimeout <= 0 {
		busyTimeout = defaultBusyTimeout
	}
	rollbackTimeout := opts.RollbackTimeout
	if rollbackTimeout <= 0 {
		rollbackTimeout = defaultRollbackTimeout
	}
	if opts.LeaseTTL < 0 || (opts.LeaseTTL > 0 && opts.LeaseTTL < time.Millisecond) {
		return nil, domain.InvalidArgument("lease_ttl must be 0 (default) or at least 1ms")
	}
	leaseTTL := opts.LeaseTTL
	if leaseTTL == 0 {
		leaseTTL = defaultLeaseTTL
	}

	clock := opts.Clock
	if clock == nil {
		clock = domain.SystemClock{}
	}
	idGen := opts.IDGenerator
	if idGen == nil {
		idGen = domain.RandomIDGenerator{}
	}

	dsn, err := buildSQLiteDSN(opts.DBPath, busyTimeout)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	maxConns := opts.MaxOpenConns
	if maxConns <= 0 {
		if isMemory {
			maxConns = 1
		} else {
			maxConns = defaultFileMaxConns
		}
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	if isMemory {
		db.SetConnMaxIdleTime(0)
		db.SetConnMaxLifetime(0)
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite database: %w", err)
	}

	store := &SQLiteStore{
		db:              db,
		clock:           clock,
		idGen:           idGen,
		rollbackTimeout: rollbackTimeout,
		leaseTTL:        leaseTTL,
		kvLimits:        resolvePluginKVLimits(opts.PluginKVLimits),
		onHookPanic:     opts.OnHookPanic,
	}

	if err := store.initSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := store.consolidateAllLegacyGitHubSourcesOnOpen(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}

	return store, nil
}

// buildSQLiteDSN applies all required per-connection PRAGMAs via DSN query parameters so every
// connection opened by database/sql inherits busy_timeout, WAL, FULL sync, and foreign_keys.
func buildSQLiteDSN(dbPath string, busyTimeout time.Duration) (string, error) {
	busyMs := busyTimeout.Milliseconds()
	if busyMs <= 0 {
		busyMs = defaultBusyTimeout.Milliseconds()
	}

	// Keep busy_timeout first so journal_mode(WAL) also benefits from busy retry.
	pragmaQuery := fmt.Sprintf(
		"_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)",
		busyMs,
	)

	if dbPath == ":memory:" {
		return "file::memory:?" + pragmaQuery, nil
	}

	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("resolve database path: %w", err)
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: pragmaQuery,
	}
	return u.String(), nil
}

// Close closes the underlying SQLite connection pool.
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// RegisterCommitHook registers a callback invoked after every committed write transaction that
// emits at least one event. Returns an unsubscribe function.
func (s *SQLiteStore) RegisterCommitHook(hook CommitHook) func() {
	if hook == nil {
		return func() {}
	}
	s.hookMu.Lock()
	s.nextHookID++
	id := s.nextHookID
	s.hooks = append(s.hooks, hookEntry{id: id, hook: hook})
	s.hookMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.hookMu.Lock()
			defer s.hookMu.Unlock()
			for i, entry := range s.hooks {
				if entry.id == id {
					s.hooks = append(s.hooks[:i], s.hooks[i+1:]...)
					break
				}
			}
		})
	}
}

func (s *SQLiteStore) dispatchCommitHooks(events []domain.DomainEvent) {
	s.hookMu.RLock()
	if len(s.hooks) == 0 {
		s.hookMu.RUnlock()
		return
	}
	hooks := make([]CommitHook, len(s.hooks))
	for i, entry := range s.hooks {
		hooks[i] = entry.hook
	}
	s.hookMu.RUnlock()

	for _, hook := range hooks {
		cloned := make([]domain.DomainEvent, len(events))
		for i, ev := range events {
			cloned[i] = ev.Clone()
		}
		invokeCommitHookSafe(hook, cloned, s.onHookPanic)
	}
}

// invokeCommitHookSafe isolates panics per listener inside an independent function scope
// so a failing listener (or failing diagnostic callback) cannot crash the process or prevent
// subsequent listeners from running.
func invokeCommitHookSafe(hook CommitHook, events []domain.DomainEvent, onPanic func(any)) {
	defer func() {
		if recovered := recover(); recovered != nil {
			invokeCommitHookPanicHandlerSafe(onPanic, recovered)
		}
	}()
	hook(events)
}

func invokeCommitHookPanicHandlerSafe(onPanic func(any), recovered any) {
	if onPanic == nil {
		return
	}
	defer func() {
		if secondary := recover(); secondary != nil {
			_ = secondary
		}
	}()
	onPanic(recovered)
}
