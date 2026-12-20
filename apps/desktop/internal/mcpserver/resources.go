package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type resourceWatermarkPayload struct {
	URI       string `json:"uri"`
	LatestSeq int64  `json:"latest_seq"`
}

func isWhitelistedResourceURI(uri string) bool {
	return uri == domain.ResourceURIEvents || uri == domain.ResourceURIInbox
}

func registerWhitelistedResources(server *mcp.Server, st *store.SQLiteStore, logger *slog.Logger) {
	readWatermark := func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		uri := req.Params.URI
		if !isWhitelistedResourceURI(uri) {
			return nil, mcp.ResourceNotFoundError(uri)
		}
		latestSeq, err := st.GetMCPVisibleResourceWatermark(ctx, uri)
		if err != nil {
			var domErr *domain.Error
			if errors.As(err, &domErr) {
				if domErr.Code == domain.ErrCodeNotFound {
					return nil, mcp.ResourceNotFoundError(uri)
				}
				return nil, domErr
			}
			if logger != nil {
				logger.Error("mcpserver resource read internal error", "uri", uri, "error", err)
			}
			return nil, errors.New("internal_error")
		}
		encoded, err := json.Marshal(resourceWatermarkPayload{
			URI:       uri,
			LatestSeq: latestSeq,
		})
		if err != nil {
			if logger != nil {
				logger.Error("mcpserver resource marshal internal error", "uri", uri, "error", err)
			}
			return nil, errors.New("internal_error")
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      uri,
					MIMEType: "application/json",
					Text:     string(encoded),
				},
			},
		}, nil
	}

	server.AddResource(&mcp.Resource{
		URI:         domain.ResourceURIEvents,
		Name:        "events",
		Description: "Global PostPerch event watermark.",
		MIMEType:    "application/json",
	}, readWatermark)

	server.AddResource(&mcp.Resource{
		URI:         domain.ResourceURIInbox,
		Name:        "inbox",
		Description: "Inbox event watermark (message.* and entity.*).",
		MIMEType:    "application/json",
	}, readWatermark)
}

// subscriptionRegistry tracks per-session resource subscriptions and maintains ref-counted
// subscriptions on ResourceEventBus so that:
//   - Only whitelisted URIs can be subscribed.
//   - Multiple sessions subscribed to the same URI share one EventBus handle (no duplicate notifies).
//   - Unsubscribing, closing a session, abnormal SSE disconnect, token rotation, or server disable
//     immediately releases all unused EventBus handles with zero leaks.
type subscriptionRegistry struct {
	mu             sync.Mutex
	closed         bool
	eventBus       *service.ResourceEventBus
	notifyCtx      context.Context
	excludedLookup func(context.Context) ([]string, error)
	logger         *slog.Logger
	onUpdate       func(uri string)
	sessionSubs    map[string]map[string]struct{} // sessionID -> set[uri]
	uriSessions    map[string]map[string]struct{} // uri -> set[sessionID]
	uriUnsubs      map[string]func()              // uri -> ResourceEventBus unsubscribe
}

func newSubscriptionRegistry(
	eventBus *service.ResourceEventBus,
	notifyCtx context.Context,
	excludedLookup func(context.Context) ([]string, error),
	logger *slog.Logger,
	onUpdate func(uri string),
) *subscriptionRegistry {
	if notifyCtx == nil {
		notifyCtx = context.Background()
	}
	return &subscriptionRegistry{
		eventBus:       eventBus,
		notifyCtx:      notifyCtx,
		excludedLookup: excludedLookup,
		logger:         logger,
		onUpdate:       onUpdate,
		sessionSubs:    make(map[string]map[string]struct{}),
		uriSessions:    make(map[string]map[string]struct{}),
		uriUnsubs:      make(map[string]func()),
	}
}

func (r *subscriptionRegistry) handleBusUpdate(uri string, events []domain.DomainEvent) {
	if r.onUpdate == nil || r.notifyCtx.Err() != nil {
		return
	}
	// Non-persisted NotifyResourceURIs explicit refresh passes nil/empty events.
	if len(events) == 0 {
		r.onUpdate(uri)
		return
	}
	if r.excludedLookup == nil {
		// Fail-closed when exclusion lookup is unavailable.
		return
	}
	lookupCtx, cancel := context.WithTimeout(r.notifyCtx, defaultNotifyTimeout)
	excluded, err := r.excludedLookup(lookupCtx)
	cancel()
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("mcpserver resource update suppressed: failed to read excluded sources", "uri", uri, "error", err)
		}
		return
	}
	if !hasVisibleEventForResource(uri, events, excluded) {
		return
	}
	r.onUpdate(uri)
}

func hasVisibleEventForResource(uri string, events []domain.DomainEvent, excludedSourceKeys []string) bool {
	var excludedSet map[string]struct{}
	if len(excludedSourceKeys) > 0 {
		excludedSet = make(map[string]struct{}, len(excludedSourceKeys))
		for _, k := range excludedSourceKeys {
			excludedSet[k] = struct{}{}
		}
	}
	for _, ev := range events {
		if excludedSet != nil && ev.SourceID != "" {
			if _, hidden := excludedSet[ev.SourceID]; hidden {
				continue
			}
		}
		switch uri {
		case domain.ResourceURIInbox:
			if domain.IsInboxEvent(ev.Type) {
				return true
			}
		case domain.ResourceURIEvents:
			return true
		}
	}
	return false
}

func (r *subscriptionRegistry) Subscribe(sessionID, uri string) error {
	if !isWhitelistedResourceURI(uri) {
		return mcp.ResourceNotFoundError(uri)
	}
	if sessionID == "" {
		return mcp.ErrSessionMissing
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return mcp.ErrConnectionClosed
	}

	uris := r.sessionSubs[sessionID]
	if uris == nil {
		uris = make(map[string]struct{})
		r.sessionSubs[sessionID] = uris
	}
	if _, already := uris[uri]; already {
		return nil
	}
	uris[uri] = struct{}{}

	sessions := r.uriSessions[uri]
	if sessions == nil {
		sessions = make(map[string]struct{})
		r.uriSessions[uri] = sessions
	}
	sessions[sessionID] = struct{}{}

	if _, attached := r.uriUnsubs[uri]; !attached && r.eventBus != nil {
		r.uriUnsubs[uri] = r.eventBus.SubscribeBatchAsync(uri, r.handleBusUpdate)
	}
	return nil
}

func (r *subscriptionRegistry) Unsubscribe(sessionID, uri string) error {
	if !isWhitelistedResourceURI(uri) {
		return mcp.ResourceNotFoundError(uri)
	}
	if sessionID == "" {
		return mcp.ErrSessionMissing
	}

	var unsub func()
	r.mu.Lock()
	if uris, ok := r.sessionSubs[sessionID]; ok {
		delete(uris, uri)
		if len(uris) == 0 {
			delete(r.sessionSubs, sessionID)
		}
	}
	if sessions, ok := r.uriSessions[uri]; ok {
		delete(sessions, sessionID)
		if len(sessions) == 0 {
			delete(r.uriSessions, uri)
			unsub = r.uriUnsubs[uri]
			delete(r.uriUnsubs, uri)
		}
	}
	r.mu.Unlock()

	if unsub != nil {
		unsub()
	}
	return nil
}

func (r *subscriptionRegistry) CleanupSession(sessionID string) {
	if sessionID == "" {
		return
	}

	var toUnsub []func()
	r.mu.Lock()
	uris, ok := r.sessionSubs[sessionID]
	if ok {
		delete(r.sessionSubs, sessionID)
		for uri := range uris {
			sessions := r.uriSessions[uri]
			delete(sessions, sessionID)
			if len(sessions) == 0 {
				delete(r.uriSessions, uri)
				if fn := r.uriUnsubs[uri]; fn != nil {
					toUnsub = append(toUnsub, fn)
					delete(r.uriUnsubs, uri)
				}
			}
		}
	}
	r.mu.Unlock()

	for _, fn := range toUnsub {
		fn()
	}
}

func (r *subscriptionRegistry) ClearAll() {
	var toUnsub []func()
	r.mu.Lock()
	r.closed = true
	for uri, fn := range r.uriUnsubs {
		if fn != nil {
			toUnsub = append(toUnsub, fn)
		}
		delete(r.uriUnsubs, uri)
	}
	r.sessionSubs = make(map[string]map[string]struct{})
	r.uriSessions = make(map[string]map[string]struct{})
	r.mu.Unlock()

	for _, fn := range toUnsub {
		fn()
	}
}

// ActiveSubscriptions returns the total number of active (session, uri) subscriptions.
func (r *subscriptionRegistry) ActiveSubscriptions() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, uris := range r.sessionSubs {
		total += len(uris)
	}
	return total
}

// BusSubscriptionCount returns the number of active ResourceEventBus handles held.
func (r *subscriptionRegistry) BusSubscriptionCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.uriUnsubs)
}
