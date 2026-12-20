package service

import (
	"sync"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

// ResourceUpdateListener receives deduplicated resource URI notifications after a store
// transaction commits and releases its write lock.
type ResourceUpdateListener func(uri string)

// ResourceBatchUpdateListener receives a resource URI notification along with the committed
// event batch that triggered it, or nil when triggered via non-persisted NotifyResourceURIs.
type ResourceBatchUpdateListener func(uri string, events []domain.DomainEvent)

// DomainEventListener receives a cloned batch of committed domain events after write lock release.
type DomainEventListener func(events []domain.DomainEvent)

// PanicHandler receives recovered panic values from failing listeners.
type PanicHandler func(uri string, recovered any)

// EventBusOption configures a ResourceEventBus.
type EventBusOption func(*ResourceEventBus)

// WithPanicHandler registers a diagnostic callback invoked when a listener panics.
// Panics raised by the diagnostic callback itself are also isolated.
func WithPanicHandler(handler PanicHandler) EventBusOption {
	return func(b *ResourceEventBus) {
		b.onPanic = handler
	}
}

type resourceListenerEntry struct {
	id            uint64
	async         bool
	listener      ResourceUpdateListener
	batchListener ResourceBatchUpdateListener
}

type eventListenerEntry struct {
	id       uint64
	async    bool
	listener DomainEventListener
}

// ResourceEventBus fans out post-commit resource URI notifications and domain events to
// synchronous and asynchronous subscribers with strict per-listener panic isolation (F9).
type ResourceEventBus struct {
	mu             sync.RWMutex
	closed         bool
	nextID         uint64
	uriListeners   map[string][]resourceListenerEntry
	eventListeners []eventListenerEntry
	onPanic        PanicHandler

	asyncMu       sync.Mutex
	asyncCond     *sync.Cond
	asyncInFlight int
}

// NewResourceEventBus constructs a post-commit ResourceEventBus.
func NewResourceEventBus(opts ...EventBusOption) *ResourceEventBus {
	b := &ResourceEventBus{
		uriListeners: make(map[string][]resourceListenerEntry),
	}
	b.asyncCond = sync.NewCond(&b.asyncMu)
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// AttachStore connects the bus to st's post-commit hook (invoked after COMMIT and writeMu release).
func (b *ResourceEventBus) AttachStore(st *store.SQLiteStore) func() {
	if st == nil {
		return func() {}
	}
	return st.RegisterCommitHook(b.PublishEvents)
}

// Subscribe registers a synchronous listener for a specific resource URI.
func (b *ResourceEventBus) Subscribe(uri string, listener ResourceUpdateListener) func() {
	return b.subscribeURI(uri, listener, nil, false)
}

// SubscribeAsync registers an asynchronous listener for a specific resource URI.
// Each notification runs in its own goroutine with independent recover() isolation.
func (b *ResourceEventBus) SubscribeAsync(uri string, listener ResourceUpdateListener) func() {
	return b.subscribeURI(uri, listener, nil, true)
}

// SubscribeBatchAsync registers an asynchronous listener for a specific resource URI that
// receives the committed event batch (or nil for explicit NotifyResourceURIs notifications).
func (b *ResourceEventBus) SubscribeBatchAsync(uri string, listener ResourceBatchUpdateListener) func() {
	return b.subscribeURI(uri, nil, listener, true)
}

func (b *ResourceEventBus) subscribeURI(
	uri string,
	listener ResourceUpdateListener,
	batchListener ResourceBatchUpdateListener,
	async bool,
) func() {
	if uri == "" || (listener == nil && batchListener == nil) {
		return func() {}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return func() {}
	}
	b.nextID++
	id := b.nextID
	b.uriListeners[uri] = append(b.uriListeners[uri], resourceListenerEntry{
		id:            id,
		async:         async,
		listener:      listener,
		batchListener: batchListener,
	})
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			entries := b.uriListeners[uri]
			for i, entry := range entries {
				if entry.id == id {
					entries = append(entries[:i], entries[i+1:]...)
					break
				}
			}
			if len(entries) == 0 {
				delete(b.uriListeners, uri)
			} else {
				b.uriListeners[uri] = entries
			}
		})
	}
}

// SubscribeEvents registers a synchronous listener for raw committed event batches.
func (b *ResourceEventBus) SubscribeEvents(listener DomainEventListener) func() {
	return b.subscribeEvents(listener, false)
}

// SubscribeEventsAsync registers an asynchronous listener for raw committed event batches.
func (b *ResourceEventBus) SubscribeEventsAsync(listener DomainEventListener) func() {
	return b.subscribeEvents(listener, true)
}

func (b *ResourceEventBus) subscribeEvents(listener DomainEventListener, async bool) func() {
	if listener == nil {
		return func() {}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return func() {}
	}
	b.nextID++
	id := b.nextID
	b.eventListeners = append(b.eventListeners, eventListenerEntry{
		id:       id,
		async:    async,
		listener: listener,
	})
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			for i, entry := range b.eventListeners {
				if entry.id == id {
					b.eventListeners = append(b.eventListeners[:i], b.eventListeners[i+1:]...)
					break
				}
			}
		})
	}
}

// PublishEvents deduplicates affected resource URIs for the committed batch and dispatches
// to all matching subscribers outside b.mu with per-listener panic isolation.
func (b *ResourceEventBus) PublishEvents(events []domain.DomainEvent) {
	if len(events) == 0 {
		return
	}

	affectedURIs := domain.AffectedResourceURIs(events)

	type uriDispatch struct {
		uri     string
		entries []resourceListenerEntry
	}

	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return
	}
	onPanic := b.onPanic
	var dispatches []uriDispatch
	var asyncCount int
	for _, uri := range affectedURIs {
		if entries := b.uriListeners[uri]; len(entries) > 0 {
			copied := make([]resourceListenerEntry, len(entries))
			copy(copied, entries)
			for _, e := range copied {
				if e.async {
					asyncCount++
				}
			}
			dispatches = append(dispatches, uriDispatch{uri: uri, entries: copied})
		}
	}
	var evListeners []eventListenerEntry
	if len(b.eventListeners) > 0 {
		evListeners = make([]eventListenerEntry, len(b.eventListeners))
		copy(evListeners, b.eventListeners)
		for _, e := range evListeners {
			if e.async {
				asyncCount++
			}
		}
	}
	if asyncCount > 0 {
		b.addAsyncInFlight(asyncCount)
	}
	b.mu.RUnlock()

	for _, d := range dispatches {
		for _, entry := range d.entries {
			if entry.batchListener != nil {
				cloned := cloneEvents(events)
				if entry.async {
					go func(fn ResourceBatchUpdateListener, targetURI string, batch []domain.DomainEvent, panicFn PanicHandler) {
						defer b.doneAsyncInFlight()
						invokeResourceBatchListenerSafe(fn, targetURI, batch, panicFn)
					}(entry.batchListener, d.uri, cloned, onPanic)
				} else {
					invokeResourceBatchListenerSafe(entry.batchListener, d.uri, cloned, onPanic)
				}
				continue
			}
			if entry.async {
				go func(fn ResourceUpdateListener, targetURI string, panicFn PanicHandler) {
					defer b.doneAsyncInFlight()
					invokeResourceListenerSafe(fn, targetURI, panicFn)
				}(entry.listener, d.uri, onPanic)
			} else {
				invokeResourceListenerSafe(entry.listener, d.uri, onPanic)
			}
		}
	}

	for _, entry := range evListeners {
		cloned := cloneEvents(events)
		if entry.async {
			go func(fn DomainEventListener, batch []domain.DomainEvent, panicFn PanicHandler) {
				defer b.doneAsyncInFlight()
				invokeEventListenerSafe(fn, batch, panicFn)
			}(entry.listener, cloned, onPanic)
		} else {
			invokeEventListenerSafe(entry.listener, cloned, onPanic)
		}
	}
}

// NotifyResourceURIs fans out non-persisted resource update notifications (e.g. after entity
// retention pruning) to matching URI subscribers without writing domain events or moving watermarks.
func (b *ResourceEventBus) NotifyResourceURIs(uris ...string) {
	if len(uris) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(uris))
	deduped := make([]string, 0, len(uris))
	for _, uri := range uris {
		if uri == "" {
			continue
		}
		if _, ok := seen[uri]; ok {
			continue
		}
		seen[uri] = struct{}{}
		deduped = append(deduped, uri)
	}
	if len(deduped) == 0 {
		return
	}

	type uriDispatch struct {
		uri     string
		entries []resourceListenerEntry
	}

	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return
	}
	onPanic := b.onPanic
	var dispatches []uriDispatch
	var asyncCount int
	for _, uri := range deduped {
		if entries := b.uriListeners[uri]; len(entries) > 0 {
			copied := make([]resourceListenerEntry, len(entries))
			copy(copied, entries)
			for _, e := range copied {
				if e.async {
					asyncCount++
				}
			}
			dispatches = append(dispatches, uriDispatch{uri: uri, entries: copied})
		}
	}
	if asyncCount > 0 {
		b.addAsyncInFlight(asyncCount)
	}
	b.mu.RUnlock()

	for _, d := range dispatches {
		for _, entry := range d.entries {
			if entry.batchListener != nil {
				if entry.async {
					go func(fn ResourceBatchUpdateListener, targetURI string, panicFn PanicHandler) {
						defer b.doneAsyncInFlight()
						invokeResourceBatchListenerSafe(fn, targetURI, nil, panicFn)
					}(entry.batchListener, d.uri, onPanic)
				} else {
					invokeResourceBatchListenerSafe(entry.batchListener, d.uri, nil, onPanic)
				}
				continue
			}
			if entry.async {
				go func(fn ResourceUpdateListener, targetURI string, panicFn PanicHandler) {
					defer b.doneAsyncInFlight()
					invokeResourceListenerSafe(fn, targetURI, panicFn)
				}(entry.listener, d.uri, onPanic)
			} else {
				invokeResourceListenerSafe(entry.listener, d.uri, onPanic)
			}
		}
	}
}

func (b *ResourceEventBus) addAsyncInFlight(delta int) {
	b.asyncMu.Lock()
	b.asyncInFlight += delta
	b.asyncMu.Unlock()
}

func (b *ResourceEventBus) doneAsyncInFlight() {
	b.asyncMu.Lock()
	b.asyncInFlight--
	if b.asyncInFlight == 0 && b.asyncCond != nil {
		b.asyncCond.Broadcast()
	}
	b.asyncMu.Unlock()
}

// Wait blocks until all currently in-flight asynchronous listener goroutines finish.
// Safe to call concurrently with PublishEvents or NotifyResourceURIs.
func (b *ResourceEventBus) Wait() {
	b.asyncMu.Lock()
	for b.asyncInFlight > 0 {
		if b.asyncCond == nil {
			b.asyncCond = sync.NewCond(&b.asyncMu)
		}
		b.asyncCond.Wait()
	}
	b.asyncMu.Unlock()
}

// Close marks the bus closed so no further notifications or async listener goroutines start,
// clears all registered listeners, and waits for all in-flight async listeners to complete.
func (b *ResourceEventBus) Close() {
	b.mu.Lock()
	b.closed = true
	b.uriListeners = make(map[string][]resourceListenerEntry)
	b.eventListeners = nil
	b.mu.Unlock()
	b.Wait()
}

// Clear removes all registered listeners.
func (b *ResourceEventBus) Clear() {
	b.mu.Lock()
	b.uriListeners = make(map[string][]resourceListenerEntry)
	b.eventListeners = nil
	b.mu.Unlock()
}

// SubscriptionCount returns the total number of currently registered URI and event listeners.
func (b *ResourceEventBus) SubscriptionCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	total := len(b.eventListeners)
	for _, entries := range b.uriListeners {
		total += len(entries)
	}
	return total
}

func cloneEvents(events []domain.DomainEvent) []domain.DomainEvent {
	out := make([]domain.DomainEvent, len(events))
	for i, ev := range events {
		out[i] = ev.Clone()
	}
	return out
}

// invokeResourceListenerSafe isolates panics inside an independent function scope in the
// actual executing goroutine (sync or async) per F9.
func invokeResourceListenerSafe(listener ResourceUpdateListener, uri string, onPanic PanicHandler) {
	defer func() {
		if r := recover(); r != nil {
			invokePanicHandlerSafe(onPanic, uri, r)
		}
	}()
	listener(uri)
}

func invokeResourceBatchListenerSafe(listener ResourceBatchUpdateListener, uri string, events []domain.DomainEvent, onPanic PanicHandler) {
	defer func() {
		if r := recover(); r != nil {
			invokePanicHandlerSafe(onPanic, uri, r)
		}
	}()
	listener(uri, events)
}

func invokeEventListenerSafe(listener DomainEventListener, events []domain.DomainEvent, onPanic PanicHandler) {
	defer func() {
		if r := recover(); r != nil {
			invokePanicHandlerSafe(onPanic, domain.ResourceURIEvents, r)
		}
	}()
	listener(events)
}

func invokePanicHandlerSafe(onPanic PanicHandler, uri string, recovered any) {
	if onPanic == nil {
		return
	}
	defer func() {
		if secondary := recover(); secondary != nil {
			_ = secondary
		}
	}()
	onPanic(uri, recovered)
}
