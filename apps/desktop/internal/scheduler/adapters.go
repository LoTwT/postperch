package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

type storeAccessGate func(parent context.Context, timeout time.Duration) (context.Context, func(), bool)

// SQLiteKVStore backs plugins.KVStore with SQLiteStore's instance-isolated plugin_kv table
// while re-validating the active runCtx/runGen inside BEGIN IMMEDIATE write transactions (R1-b).
type SQLiteKVStore struct {
	store *store.SQLiteStore
	gate  storeAccessGate
}

func NewSQLiteKVStore(st *store.SQLiteStore) *SQLiteKVStore {
	return &SQLiteKVStore{store: st}
}

func (k *SQLiteKVStore) enter(ctx context.Context) (context.Context, func(), error) {
	if k.gate == nil {
		return ctx, func() {}, nil
	}
	gCtx, release, ok := k.gate(ctx, 0)
	if !ok {
		return nil, func() {}, plugins.ErrInstanceClosed
	}
	return gCtx, release, nil
}

func (k *SQLiteKVStore) Get(ctx context.Context, instanceID, key string) (string, bool, error) {
	if err := plugins.ValidateRunContext(ctx); err != nil {
		return "", false, err
	}
	gCtx, release, err := k.enter(ctx)
	if err != nil {
		return "", false, err
	}
	defer release()
	return k.store.PluginKVGet(gCtx, instanceID, key)
}

func (k *SQLiteKVStore) Set(ctx context.Context, instanceID, key, value string) error {
	gCtx, release, err := k.enter(ctx)
	if err != nil {
		return err
	}
	defer release()
	return k.store.PluginKVSetWithGuard(gCtx, instanceID, key, value, plugins.ValidateRunContext)
}

func (k *SQLiteKVStore) Delete(ctx context.Context, instanceID, key string) error {
	gCtx, release, err := k.enter(ctx)
	if err != nil {
		return err
	}
	defer release()
	return k.store.PluginKVDeleteWithGuard(gCtx, instanceID, key, plugins.ValidateRunContext)
}

// SQLiteEntityLookupStore backs plugins.EntityLookupStore with SQLiteStore's read-only WAL
// lookup bound strictly to the plugin instance's active source_key.
type SQLiteEntityLookupStore struct {
	store *store.SQLiteStore
	gate  storeAccessGate
}

func NewSQLiteEntityLookupStore(st *store.SQLiteStore) *SQLiteEntityLookupStore {
	return &SQLiteEntityLookupStore{store: st}
}

func (e *SQLiteEntityLookupStore) LookupEntities(
	ctx context.Context,
	instanceID string,
	keys []string,
) (map[string]domain.EntityLookupSnapshot, error) {
	if err := plugins.ValidateRunContext(ctx); err != nil {
		return nil, err
	}
	if e.gate != nil {
		gCtx, release, ok := e.gate(ctx, 0)
		if !ok {
			return nil, plugins.ErrInstanceClosed
		}
		defer release()
		ctx = gCtx
	}
	return e.store.LookupEntitiesByBoundInstance(ctx, instanceID, keys, plugins.ValidateRunContext)
}

// SQLiteBatchCommitter backs plugins.BatchCommitter with SQLiteStore.CommitSourceBatch (R4).
type SQLiteBatchCommitter struct {
	store *store.SQLiteStore
	gate  storeAccessGate
}

func NewSQLiteBatchCommitter(st *store.SQLiteStore) *SQLiteBatchCommitter {
	return &SQLiteBatchCommitter{store: st}
}

func (c *SQLiteBatchCommitter) CommitBatch(
	ctx context.Context,
	req plugins.BatchCommitRequest,
) (plugins.BatchCommitResult, error) {
	if err := plugins.ValidateRunContext(ctx); err != nil {
		return plugins.BatchCommitResult{}, err
	}
	if len(req.Messages) > domain.MaxBatchEntryCount {
		return plugins.BatchCommitResult{}, domain.InvalidArgument(
			fmt.Sprintf("batch contains %d entries, exceeding limit of %d", len(req.Messages), domain.MaxBatchEntryCount),
		)
	}
	if rawJSON, err := json.Marshal(req.Messages); err != nil {
		return plugins.BatchCommitResult{}, domain.InvalidArgument(fmt.Sprintf("marshal batch entries: %v", err))
	} else if len(rawJSON) > domain.MaxBatchSerializedBytes {
		return plugins.BatchCommitResult{}, domain.InvalidArgument(
			fmt.Sprintf("serialized batch %d bytes exceeds limit of %d bytes", len(rawJSON), domain.MaxBatchSerializedBytes),
		)
	}

	items := make([]domain.SourceBatchItem, 0, len(req.Messages))
	for i, raw := range req.Messages {
		converted, err := convertJSBatchItem(req.InstanceID, raw)
		if err != nil {
			return plugins.BatchCommitResult{}, fmt.Errorf("messages[%d]: %w", i, err)
		}
		items = append(items, converted)
	}

	in := store.CommitSourceBatchInput{
		InstanceID:       req.InstanceID,
		Items:            items,
		CheckpointJSON:   req.Checkpoint,
		HasCheckpoint:    req.HasCheckpoint || len(req.Checkpoint) > 0,
		CheckpointKVKey:  req.CheckpointKVKey,
		BeforeWriteGuard: plugins.ValidateRunContext,
	}
	if req.HasExpectedRev {
		rev := req.ExpectedRevision
		in.ExpectedRevision = &rev
	}
	if req.HasExpectedCP {
		cp := append(json.RawMessage(nil), req.ExpectedCheckpoint...)
		in.ExpectedCheckpoint = &cp
	}

	if c.gate != nil {
		gCtx, release, ok := c.gate(ctx, 0)
		if !ok {
			return plugins.BatchCommitResult{}, plugins.ErrInstanceClosed
		}
		defer release()
		ctx = gCtx
	}
	out, err := c.store.CommitSourceBatch(ctx, in)
	if err != nil {
		return plugins.BatchCommitResult{}, err
	}
	return plugins.BatchCommitResult{
		Committed:       out.InsertedCount,
		Deduplicated:    out.DeduplicatedCount,
		ObservedUpdated: out.ObservedUpdatedCount,
		Revision:        out.Revision,
	}, nil
}

func isEntityBatchKey(k string) bool {
	switch k {
	case "entity_key", "observed", "emit", "expect":
		return true
	default:
		return false
	}
}

func isLegacyMessageKey(k string) bool {
	switch k {
	case "external_id", "kind", "title", "content", "content_type", "occurred_at", "original_url", "metadata", "source_id":
		return true
	default:
		return false
	}
}

func isEntityEmitKey(k string) bool {
	switch k {
	case "external_id", "change", "kind", "title", "content", "content_type", "occurred_at", "original_url", "metadata":
		return true
	default:
		return false
	}
}

func convertJSBatchItem(instanceID string, m map[string]any) (domain.SourceBatchItem, error) {
	if len(m) == 0 {
		return domain.SourceBatchItem{}, domain.InvalidArgument("batch entry must be a non-empty object")
	}

	hasEntity := false
	hasLegacy := false
	for k := range m {
		switch {
		case isEntityBatchKey(k):
			hasEntity = true
		case isLegacyMessageKey(k):
			hasLegacy = true
		default:
			return domain.SourceBatchItem{}, domain.InvalidArgument(fmt.Sprintf("unknown field %q", k))
		}
	}
	if hasEntity && hasLegacy {
		return domain.SourceBatchItem{}, domain.InvalidArgument("cannot mix legacy message fields with entity entry fields")
	}
	if hasEntity {
		entry, err := convertJSEntityEntryMap(m)
		if err != nil {
			return domain.SourceBatchItem{}, err
		}
		return domain.SourceBatchItem{EntityEntry: &entry}, nil
	}

	msg, err := convertJSMessageMap(instanceID, m)
	if err != nil {
		return domain.SourceBatchItem{}, err
	}
	return domain.SourceBatchItem{LegacyMessage: &msg}, nil
}

func convertJSEntityEntryMap(m map[string]any) (domain.EntityBatchEntry, error) {
	rawKey, hasKey := m["entity_key"]
	if !hasKey || rawKey == nil {
		return domain.EntityBatchEntry{}, domain.InvalidArgument("entity_key is required")
	}
	entityKey, ok := rawKey.(string)
	if !ok {
		return domain.EntityBatchEntry{}, domain.InvalidArgument("entity_key must be a string")
	}
	if err := domain.ValidateEntityKey(entityKey); err != nil {
		return domain.EntityBatchEntry{}, err
	}

	rawObs, hasObs := m["observed"]
	if !hasObs || rawObs == nil {
		return domain.EntityBatchEntry{}, domain.InvalidArgument("observed is required")
	}
	obsMap, ok := rawObs.(map[string]any)
	if !ok || obsMap == nil {
		return domain.EntityBatchEntry{}, domain.InvalidArgument("observed must be an object")
	}
	for k := range obsMap {
		if k != "state" && k != "hash" {
			return domain.EntityBatchEntry{}, domain.InvalidArgument(fmt.Sprintf("observed: unknown field %q", k))
		}
	}
	rawState, hasState := obsMap["state"]
	if !hasState || rawState == nil {
		return domain.EntityBatchEntry{}, domain.InvalidArgument("observed.state is required")
	}
	obsState, ok := rawState.(string)
	if !ok {
		return domain.EntityBatchEntry{}, domain.InvalidArgument("observed.state must be a string")
	}
	rawHash, hasHash := obsMap["hash"]
	if !hasHash || rawHash == nil {
		return domain.EntityBatchEntry{}, domain.InvalidArgument("observed.hash is required")
	}
	obsHash, ok := rawHash.(string)
	if !ok {
		return domain.EntityBatchEntry{}, domain.InvalidArgument("observed.hash must be a string")
	}

	var expect *domain.EntityBatchExpect
	if rawExpect, hasExpect := m["expect"]; hasExpect {
		expMap, ok := rawExpect.(map[string]any)
		if !ok || expMap == nil {
			return domain.EntityBatchEntry{}, domain.InvalidArgument("expect must be a non-null object")
		}
		parsedExpect, err := convertJSEntityExpectMap(expMap)
		if err != nil {
			return domain.EntityBatchEntry{}, err
		}
		expect = parsedExpect
	}

	var emit *domain.EntityObserveEmit
	if rawEmit, hasEmit := m["emit"]; hasEmit {
		emitMap, ok := rawEmit.(map[string]any)
		if !ok || emitMap == nil {
			return domain.EntityBatchEntry{}, domain.InvalidArgument("emit must be a non-null object")
		}
		parsedEmit, err := convertJSEntityEmitMap(emitMap)
		if err != nil {
			return domain.EntityBatchEntry{}, err
		}
		emit = parsedEmit
	}

	return domain.EntityBatchEntry{
		EntityKey:     entityKey,
		ObservedState: obsState,
		ObservedHash:  obsHash,
		Emit:          emit,
		Expect:        expect,
	}, nil
}

func convertJSEntityExpectMap(m map[string]any) (*domain.EntityBatchExpect, error) {
	for k := range m {
		switch k {
		case "exists", "state", "hash", "seq":
		default:
			return nil, domain.InvalidArgument(fmt.Sprintf("expect: unknown field %q", k))
		}
	}

	var out domain.EntityBatchExpect
	if v, ok := m["exists"]; ok {
		b, isBool := v.(bool)
		if !isBool {
			return nil, domain.InvalidArgument("expect.exists must be a boolean")
		}
		out.Exists = &b
	}
	if v, ok := m["state"]; ok {
		s, isStr := v.(string)
		if !isStr {
			return nil, domain.InvalidArgument("expect.state must be a string")
		}
		out.State = &s
	}
	if v, ok := m["hash"]; ok {
		s, isStr := v.(string)
		if !isStr {
			return nil, domain.InvalidArgument("expect.hash must be a string")
		}
		out.Hash = &s
	}
	if v, ok := m["seq"]; ok {
		seq, err := parseStrictNonNegativeIntGo(v, "expect.seq")
		if err != nil {
			return nil, err
		}
		out.Seq = &seq
	}

	if err := domain.ValidateEntityBatchExpect(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func parseStrictNonNegativeIntGo(v any, fieldName string) (int64, error) {
	switch n := v.(type) {
	case int:
		if n < 0 {
			return 0, domain.InvalidArgument(fmt.Sprintf("%s must be a non-negative integer", fieldName))
		}
		return int64(n), nil
	case int64:
		if n < 0 {
			return 0, domain.InvalidArgument(fmt.Sprintf("%s must be a non-negative integer", fieldName))
		}
		return n, nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || math.Trunc(n) != n || n > 9007199254740991 {
			return 0, domain.InvalidArgument(fmt.Sprintf("%s must be a non-negative integer", fieldName))
		}
		return int64(n), nil
	default:
		return 0, domain.InvalidArgument(fmt.Sprintf("%s must be a non-negative integer", fieldName))
	}
}

func convertJSEntityEmitMap(m map[string]any) (*domain.EntityObserveEmit, error) {
	for k := range m {
		if !isEntityEmitKey(k) {
			return nil, domain.InvalidArgument(fmt.Sprintf("emit: unknown field %q", k))
		}
	}

	strField := func(key string) (string, bool, error) {
		v, ok := m[key]
		if !ok || v == nil {
			return "", false, nil
		}
		s, ok := v.(string)
		if !ok {
			return "", true, domain.InvalidArgument(fmt.Sprintf("emit.%s must be a string", key))
		}
		return s, true, nil
	}

	rawChange, hasChange := m["change"]
	if !hasChange || rawChange == nil {
		return nil, domain.InvalidArgument("emit.change is required")
	}
	changeStr, ok := rawChange.(string)
	if !ok {
		return nil, domain.InvalidArgument("emit.change must be a string")
	}
	change := domain.ObservationChange(changeStr)
	if !change.IsValid() {
		return nil, domain.InvalidArgument(`emit.change must be one of "created", "terminal", "revive", "lifecycle_other", or "update"`)
	}

	var externalID string
	if rawExt, hasExt := m["external_id"]; hasExt && rawExt != nil {
		s, ok := rawExt.(string)
		if !ok {
			return nil, domain.InvalidArgument("emit.external_id must be a string")
		}
		if strings.TrimSpace(s) == "" {
			return nil, domain.InvalidArgument("emit.external_id must not be empty when provided")
		}
		if strings.HasPrefix(s, domain.ReservedObservationExternalIDPrefix) {
			return nil, domain.InvalidArgument(fmt.Sprintf("emit.external_id must not use reserved prefix %q", domain.ReservedObservationExternalIDPrefix))
		}
		externalID = s
	}

	kind, hasKind, err := strField("kind")
	if err != nil {
		return nil, err
	}
	if !hasKind {
		kind = "item"
	}
	title, _, err := strField("title")
	if err != nil {
		return nil, err
	}
	content, _, err := strField("content")
	if err != nil {
		return nil, err
	}
	ctRaw, hasCT, err := strField("content_type")
	if err != nil {
		return nil, err
	}
	contentType := domain.ContentTypePlain
	if hasCT {
		contentType = domain.ContentType(ctRaw)
	}

	var occurredAt *string
	if v, ok, err := strField("occurred_at"); err != nil {
		return nil, err
	} else if ok && strings.TrimSpace(v) != "" {
		occurredAt = &v
	}

	var originalURL *string
	if v, ok, err := strField("original_url"); err != nil {
		return nil, err
	} else if ok && strings.TrimSpace(v) != "" {
		originalURL = &v
	}

	var metadata json.RawMessage
	if rawMeta, ok := m["metadata"]; ok && rawMeta != nil {
		b, err := json.Marshal(rawMeta)
		if err != nil {
			return nil, domain.InvalidArgument(fmt.Sprintf("emit.metadata: %v", err))
		}
		metadata = json.RawMessage(b)
	}

	return &domain.EntityObserveEmit{
		ExternalID:  externalID,
		Change:      change,
		Kind:        kind,
		Title:       title,
		Content:     content,
		ContentType: contentType,
		OccurredAt:  occurredAt,
		OriginalURL: originalURL,
		Metadata:    metadata,
	}, nil
}

func convertJSMessageMap(instanceID string, m map[string]any) (domain.MessageCreateInput, error) {
	if m == nil {
		return domain.MessageCreateInput{}, domain.InvalidArgument("message entry must be an object")
	}

	strField := func(key string) (string, bool, error) {
		v, ok := m[key]
		if !ok || v == nil {
			return "", false, nil
		}
		s, ok := v.(string)
		if !ok {
			return "", true, domain.InvalidArgument(fmt.Sprintf("%s must be a string", key))
		}
		return s, true, nil
	}

	externalID, _, err := strField("external_id")
	if err != nil {
		return domain.MessageCreateInput{}, err
	}
	kind, hasKind, err := strField("kind")
	if err != nil {
		return domain.MessageCreateInput{}, err
	}
	if !hasKind {
		kind = "item"
	}
	title, _, err := strField("title")
	if err != nil {
		return domain.MessageCreateInput{}, err
	}
	content, _, err := strField("content")
	if err != nil {
		return domain.MessageCreateInput{}, err
	}
	ctRaw, hasCT, err := strField("content_type")
	if err != nil {
		return domain.MessageCreateInput{}, err
	}
	contentType := domain.ContentTypePlain
	if hasCT {
		contentType = domain.ContentType(ctRaw)
	}

	var occurredAt *string
	if v, ok, err := strField("occurred_at"); err != nil {
		return domain.MessageCreateInput{}, err
	} else if ok && strings.TrimSpace(v) != "" {
		occurredAt = &v
	}

	var originalURL *string
	if v, ok, err := strField("original_url"); err != nil {
		return domain.MessageCreateInput{}, err
	} else if ok && strings.TrimSpace(v) != "" {
		originalURL = &v
	}

	var metadata json.RawMessage
	if rawMeta, ok := m["metadata"]; ok && rawMeta != nil {
		b, err := json.Marshal(rawMeta)
		if err != nil {
			return domain.MessageCreateInput{}, domain.InvalidArgument(fmt.Sprintf("invalid metadata: %v", err))
		}
		metadata = json.RawMessage(b)
	}

	// Hard-bind SourceID to instanceID regardless of any source_id field in JS payload.
	return domain.MessageCreateInput{
		SourceID:    instanceID,
		ExternalID:  externalID,
		Kind:        kind,
		Title:       title,
		Content:     content,
		ContentType: contentType,
		OccurredAt:  occurredAt,
		OriginalURL: originalURL,
		Metadata:    metadata,
	}, nil
}

// SecretsStoreProvider bridges secrets.SecretsStore to plugins.SecretProvider with per-instance
// namespaced keys so plugin instances cannot access each other's secrets.
type SecretsStoreProvider struct {
	secrets secrets.SecretsStore
}

func NewSecretsStoreProvider(sec secrets.SecretsStore) *SecretsStoreProvider {
	return &SecretsStoreProvider{secrets: sec}
}

// pluginSecretKey builds an injective, unambiguous length-prefixed storage key for
// (instanceID, secretRef) so values containing ':' or delimiter characters can never collide (R5).
func pluginSecretKey(instanceID, secretRef string) string {
	return fmt.Sprintf("plugin:%d:%s:%d:%s", len(instanceID), instanceID, len(secretRef), secretRef)
}

func (p *SecretsStoreProvider) GetSecret(_ context.Context, instanceID, secretRef string) (string, error) {
	if p == nil || p.secrets == nil {
		return "", fmt.Errorf("%w: secret store unavailable", plugins.ErrSecretNotAuthorized)
	}
	raw, err := p.secrets.Get(pluginSecretKey(instanceID, secretRef))
	if err != nil {
		if errors.Is(err, secrets.ErrSecretNotFound) {
			return "", fmt.Errorf("%w: %w: secret %q not configured", plugins.ErrSecretNotFound, secrets.ErrSecretNotFound, secretRef)
		}
		return "", err
	}
	return string(raw), nil
}

func (p *SecretsStoreProvider) SetSecret(instanceID, secretRef, value string) error {
	if p == nil || p.secrets == nil {
		return fmt.Errorf("%w: secret store unavailable", plugins.ErrSecretNotAuthorized)
	}
	return p.secrets.Set(pluginSecretKey(instanceID, secretRef), []byte(value))
}

func (p *SecretsStoreProvider) DeleteSecret(instanceID, secretRef string) error {
	if p == nil || p.secrets == nil {
		return nil
	}
	err := p.secrets.Delete(pluginSecretKey(instanceID, secretRef))
	if errors.Is(err, secrets.ErrSecretNotFound) {
		return nil
	}
	return err
}
