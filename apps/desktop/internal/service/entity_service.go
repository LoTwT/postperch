package service

import (
	"context"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

// EntityService exposes the unified entity and source lifecycle facade backed by SQLiteStore.
type EntityService struct {
	store *store.SQLiteStore
}

// NewEntityService constructs an EntityService over st.
func NewEntityService(st *store.SQLiteStore) *EntityService {
	return &EntityService{store: st}
}

func (s *EntityService) GetSource(ctx context.Context, sourceKey string) (domain.Source, error) {
	return s.store.SourceGet(ctx, sourceKey)
}

func (s *EntityService) ListSources(ctx context.Context, in domain.SourceListInput) ([]domain.Source, error) {
	return s.store.ListSources(ctx, in)
}

func (s *EntityService) ListTombstonedSources(ctx context.Context, pluginID string) ([]domain.Source, error) {
	return s.store.ListTombstonedSources(ctx, pluginID)
}

func (s *EntityService) SetSourceAutoArchiveOnTerminal(ctx context.Context, sourceKey string, enabled bool) (domain.Source, error) {
	return s.store.SetSourceAutoArchiveOnTerminal(ctx, sourceKey, enabled)
}

func (s *EntityService) ListEntities(ctx context.Context, in domain.EntityListInput) (domain.EntityListOutput, error) {
	return s.store.EntityList(ctx, in)
}

func (s *EntityService) GetEntity(ctx context.Context, in domain.EntityGetInput) (domain.EntityGetOutput, error) {
	return s.store.EntityGet(ctx, in)
}

func (s *EntityService) SetEntityRead(ctx context.Context, in domain.EntitySetReadInput) (domain.Entity, error) {
	return s.store.EntitySetRead(ctx, in)
}

func (s *EntityService) TriageEntity(ctx context.Context, in domain.EntityTriageInput) (domain.Entity, error) {
	return s.store.EntityTriage(ctx, in)
}

func (s *EntityService) BatchTriageEntities(ctx context.Context, in domain.EntityBatchTriageInput) (domain.EntityBatchResult, error) {
	return s.store.EntityBatchTriage(ctx, in)
}

func (s *EntityService) BatchSetEntitiesRead(ctx context.Context, in domain.EntityBatchSetReadInput) (domain.EntityBatchResult, error) {
	return s.store.EntityBatchSetRead(ctx, in)
}

func (s *EntityService) ObserveEntity(ctx context.Context, in domain.EntityObserveInput) (domain.EntityObserveOutput, error) {
	return s.store.EntityObserve(ctx, in)
}
