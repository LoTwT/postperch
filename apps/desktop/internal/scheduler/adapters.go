package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

// SQLiteKVStore backs plugins.KVStore with SQLiteStore's instance-isolated plugin_kv table
// while re-validating the active runCtx/runGen inside BEGIN IMMEDIATE write transactions (R1-b).
type SQLiteKVStore struct {
	store *store.SQLiteStore
}

func NewSQLiteKVStore(st *store.SQLiteStore) *SQLiteKVStore {
	return &SQLiteKVStore{store: st}
}

func (k *SQLiteKVStore) Get(ctx context.Context, instanceID, key string) (string, bool, error) {
	if err := plugins.ValidateRunContext(ctx); err != nil {
		return "", false, err
	}
	return k.store.PluginKVGet(ctx, instanceID, key)
}

func (k *SQLiteKVStore) Set(ctx context.Context, instanceID, key, value string) error {
	return k.store.PluginKVSetWithGuard(ctx, instanceID, key, value, plugins.ValidateRunContext)
}

func (k *SQLiteKVStore) Delete(ctx context.Context, instanceID, key string) error {
	return k.store.PluginKVDeleteWithGuard(ctx, instanceID, key, plugins.ValidateRunContext)
}

// SQLiteBatchCommitter backs plugins.BatchCommitter with SQLiteStore.CommitSourceBatch (R4).
type SQLiteBatchCommitter struct {
	store *store.SQLiteStore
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

	msgs := make([]domain.MessageCreateInput, 0, len(req.Messages))
	for i, raw := range req.Messages {
		converted, err := convertJSMessageMap(req.InstanceID, raw)
		if err != nil {
			return plugins.BatchCommitResult{}, fmt.Errorf("messages[%d]: %w", i, err)
		}
		msgs = append(msgs, converted)
	}

	in := store.CommitSourceBatchInput{
		InstanceID:       req.InstanceID,
		Messages:         msgs,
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

	out, err := c.store.CommitSourceBatch(ctx, in)
	if err != nil {
		return plugins.BatchCommitResult{}, err
	}
	return plugins.BatchCommitResult{
		Committed:    out.InsertedCount,
		Deduplicated: out.DeduplicatedCount,
		Revision:     out.Revision,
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
			return "", fmt.Errorf("%w: %w: %w: secret %q not configured", plugins.ErrSecretNotAuthorized, plugins.ErrSecretNotFound, secrets.ErrSecretNotFound, secretRef)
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
