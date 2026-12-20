package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

const entitySelectColumns = `
	e.id, e.source_key, e.entity_key, e.observed_state, e.observed_hash,
	e.observation_seq, e.head_message_id, e.original_url, e.last_activity_at,
	e.read_status, e.read_at, e.triage_status, e.triaged_by, e.triaged_at,
	e.last_human_status, e.human_dismiss_protected, e.triage_revision,
	e.labels_json, e.summary, e.created_at, e.updated_at
`

const entityListItemSelectColumns = entitySelectColumns + `,
	m.title, m.kind, m.content_type, m.received_at, m.occurred_at, m.change,
	COALESCE(s.display_name, e.source_key)
`

func scanEntity(scanner rowScanner) (domain.Entity, error) {
	var (
		ent                   domain.Entity
		originalURL           sql.NullString
		readStatus            string
		readAt                sql.NullString
		triageStatus          string
		triagedBy             sql.NullString
		triagedAt             sql.NullString
		lastHumanStatus       sql.NullString
		humanDismissProtected int
		labelsJSON            string
		summary               sql.NullString
	)
	if err := scanner.Scan(
		&ent.ID,
		&ent.SourceKey,
		&ent.EntityKey,
		&ent.ObservedState,
		&ent.ObservedHash,
		&ent.ObservationSeq,
		&ent.HeadMessageID,
		&originalURL,
		&ent.LastActivityAt,
		&readStatus,
		&readAt,
		&triageStatus,
		&triagedBy,
		&triagedAt,
		&lastHumanStatus,
		&humanDismissProtected,
		&ent.TriageRevision,
		&labelsJSON,
		&summary,
		&ent.CreatedAt,
		&ent.UpdatedAt,
	); err != nil {
		return domain.Entity{}, err
	}

	ent.OriginalURL = scanNullableString(originalURL)
	ent.ReadStatus = domain.ReadStatus(readStatus)
	ent.ReadAt = scanNullableString(readAt)
	ent.TriageStatus = domain.TriageStatus(triageStatus)
	if triagedBy.Valid {
		actor := domain.TriageActor(triagedBy.String)
		ent.TriagedBy = &actor
	}
	ent.TriagedAt = scanNullableString(triagedAt)
	if lastHumanStatus.Valid {
		st := domain.TriageStatus(lastHumanStatus.String)
		ent.LastHumanStatus = &st
	}
	ent.HumanDismissProtected = humanDismissProtected != 0
	ent.Summary = scanNullableString(summary)

	var labels []string
	if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
		return domain.Entity{}, fmt.Errorf("corrupt labels_json for entity %q: %w", ent.ID, err)
	}
	if labels == nil {
		labels = []string{}
	}
	ent.Labels = labels

	return ent, nil
}

func scanEntityListItem(scanner rowScanner) (domain.EntityListItem, error) {
	var (
		item                  domain.EntityListItem
		originalURL           sql.NullString
		readStatus            string
		readAt                sql.NullString
		triageStatus          string
		triagedBy             sql.NullString
		triagedAt             sql.NullString
		lastHumanStatus       sql.NullString
		humanDismissProtected int
		labelsJSON            string
		summary               sql.NullString
		headContentType       string
		headOccurredAt        sql.NullString
		headChange            string
	)
	if err := scanner.Scan(
		&item.ID,
		&item.SourceKey,
		&item.EntityKey,
		&item.ObservedState,
		&item.ObservedHash,
		&item.ObservationSeq,
		&item.HeadMessageID,
		&originalURL,
		&item.LastActivityAt,
		&readStatus,
		&readAt,
		&triageStatus,
		&triagedBy,
		&triagedAt,
		&lastHumanStatus,
		&humanDismissProtected,
		&item.TriageRevision,
		&labelsJSON,
		&summary,
		&item.CreatedAt,
		&item.UpdatedAt,
		&item.HeadTitle,
		&item.HeadKind,
		&headContentType,
		&item.HeadReceivedAt,
		&headOccurredAt,
		&headChange,
		&item.SourceDisplayName,
	); err != nil {
		return domain.EntityListItem{}, err
	}

	item.OriginalURL = scanNullableString(originalURL)
	item.ReadStatus = domain.ReadStatus(readStatus)
	item.ReadAt = scanNullableString(readAt)
	item.TriageStatus = domain.TriageStatus(triageStatus)
	if triagedBy.Valid {
		actor := domain.TriageActor(triagedBy.String)
		item.TriagedBy = &actor
	}
	item.TriagedAt = scanNullableString(triagedAt)
	if lastHumanStatus.Valid {
		st := domain.TriageStatus(lastHumanStatus.String)
		item.LastHumanStatus = &st
	}
	item.HumanDismissProtected = humanDismissProtected != 0
	item.Summary = scanNullableString(summary)
	item.HeadContentType = domain.ContentType(headContentType)
	item.HeadOccurredAt = scanNullableString(headOccurredAt)
	item.HeadChange = domain.ObservationChange(headChange)

	var labels []string
	if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
		return domain.EntityListItem{}, fmt.Errorf("corrupt labels_json for entity %q: %w", item.ID, err)
	}
	if labels == nil {
		labels = []string{}
	}
	item.Labels = labels

	return item, nil
}

// EntityList queries entities with optional filters and stable (last_activity_at DESC, id DESC)
// keyset pagination on a pure read-only WAL snapshot path.
func (s *SQLiteStore) EntityList(
	ctx context.Context,
	input domain.EntityListInput,
) (domain.EntityListOutput, error) {
	validated, err := domain.ValidateEntityListInput(input)
	if err != nil {
		return domain.EntityListOutput{}, err
	}

	var output domain.EntityListOutput
	err = s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var conditions []string
		var args []any

		if validated.SourceKey != nil {
			conditions = append(conditions, "e.source_key = ?")
			args = append(args, *validated.SourceKey)
		}
		if len(validated.ExcludeSourceKeys) > 0 {
			placeholders := make([]string, len(validated.ExcludeSourceKeys))
			for i, key := range validated.ExcludeSourceKeys {
				placeholders[i] = "?"
				args = append(args, key)
			}
			conditions = append(conditions, "e.source_key NOT IN ("+strings.Join(placeholders, ", ")+")")
		}
		if validated.Kind != nil {
			conditions = append(conditions, "m.kind = ?")
			args = append(args, *validated.Kind)
		}
		if validated.ReadStatus != nil {
			conditions = append(conditions, "e.read_status = ?")
			args = append(args, string(*validated.ReadStatus))
		}
		if validated.TriageStatus != nil {
			conditions = append(conditions, "e.triage_status = ?")
			args = append(args, string(*validated.TriageStatus))
		}
		if validated.TriagedBy != nil {
			conditions = append(conditions, "e.triaged_by = ?")
			args = append(args, string(*validated.TriagedBy))
		}
		if validated.Label != nil {
			conditions = append(
				conditions,
				"EXISTS (SELECT 1 FROM json_each(e.labels_json) WHERE json_each.value = ?)",
			)
			args = append(args, *validated.Label)
		}
		if len(validated.FTSTerms) > 0 {
			matchExpr := buildFTS5PhraseMatchExpr(validated.FTSTerms)
			conditions = append(
				conditions,
				"e.id IN (SELECT d.entity_id FROM entity_search_fts f JOIN entity_search_docs d ON d.doc_id = f.rowid WHERE entity_search_fts MATCH ?)",
			)
			args = append(args, matchExpr)
		}
		joinSearchDocs := ""
		if len(validated.ShortTerms) > 0 {
			joinSearchDocs = " JOIN entity_search_docs d ON d.entity_id = e.id"
			for _, term := range validated.ShortTerms {
				conditions = append(
					conditions,
					"(INSTR(LOWER(m.title), LOWER(?)) > 0 OR INSTR(LOWER(m.content), LOWER(?)) > 0 OR INSTR(LOWER(COALESCE(e.summary, '')), LOWER(?)) > 0 OR INSTR(LOWER(d.labels_text), LOWER(?)) > 0)",
				)
				args = append(args, term, term, term, term)
			}
		}
		if validated.Cursor != nil {
			conditions = append(conditions, "(e.last_activity_at < ? OR (e.last_activity_at = ? AND e.id < ?))")
			args = append(args, validated.CursorTSUTC, validated.CursorTSUTC, validated.Cursor.ID)
		}

		whereClause := ""
		if len(conditions) > 0 {
			whereClause = " WHERE " + strings.Join(conditions, " AND ")
		}

		query := "SELECT " + entityListItemSelectColumns +
			" FROM entities e" +
			" JOIN messages m ON m.id = e.head_message_id" +
			joinSearchDocs +
			" LEFT JOIN sources s ON s.source_key = e.source_key" +
			whereClause +
			" ORDER BY e.last_activity_at DESC, e.id DESC LIMIT ?"
		args = append(args, validated.Limit+1)

		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("list entities: %w", err)
		}
		defer func() {
			_ = rows.Close()
		}()

		items := make([]domain.EntityListItem, 0, validated.Limit)
		hasMore := false
		for rows.Next() {
			item, err := scanEntityListItem(rows)
			if err != nil {
				return fmt.Errorf("scan entity row: %w", err)
			}
			if len(items) == validated.Limit {
				hasMore = true
				break
			}
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate entity rows: %w", err)
		}

		var nextCursor *string
		if hasMore && len(items) > 0 {
			last := items[len(items)-1]
			encoded := domain.EncodeKeysetCursor(domain.CursorKindEntity, last.LastActivityAt, last.ID)
			nextCursor = &encoded
		}

		output = domain.EntityListOutput{
			Entities:   items,
			NextCursor: nextCursor,
		}
		return nil
	})
	if err != nil {
		return domain.EntityListOutput{}, err
	}
	return output, nil
}

// EntityListKindsBySource returns the distinct non-empty head message kinds for a source_key,
// ordered ascending on a pure read-only WAL snapshot path (never acquiring writeMu).
func (s *SQLiteStore) EntityListKindsBySource(ctx context.Context, sourceKey string) ([]string, error) {
	if strings.TrimSpace(sourceKey) == "" {
		return nil, domain.InvalidArgument("source_key must be a non-empty string")
	}

	kinds := []string{}
	err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT DISTINCT m.kind
			 FROM entities e
			 JOIN messages m ON m.id = e.head_message_id
			 WHERE e.source_key = ? AND m.kind <> ''
			 ORDER BY m.kind ASC`,
			sourceKey,
		)
		if err != nil {
			return fmt.Errorf("list entity kinds for source %q: %w", sourceKey, err)
		}
		defer func() {
			_ = rows.Close()
		}()

		for rows.Next() {
			var kind string
			if err := rows.Scan(&kind); err != nil {
				return fmt.Errorf("scan entity kind for source %q: %w", sourceKey, err)
			}
			kinds = append(kinds, kind)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate entity kinds for source %q: %w", sourceKey, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return kinds, nil
}

// EntityGet fetches an entity, its head message snapshot, and bounded recent observation summaries
// ordered by observation_seq DESC on a pure read-only WAL snapshot path (zero side effects).
func (s *SQLiteStore) EntityGet(
	ctx context.Context,
	input domain.EntityGetInput,
) (domain.EntityGetOutput, error) {
	validated, err := domain.ValidateEntityGetInput(input)
	if err != nil {
		return domain.EntityGetOutput{}, err
	}

	var output domain.EntityGetOutput
	err = s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		ent, err := scanEntity(
			conn.QueryRowContext(
				ctx,
				"SELECT "+entitySelectColumns+" FROM entities e WHERE e.id = ?",
				validated.EntityID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("entity %q not found", validated.EntityID))
		}
		if err != nil {
			return fmt.Errorf("query entity %q: %w", validated.EntityID, err)
		}

		headMsg, err := scanProjectedMessage(
			conn.QueryRowContext(
				ctx,
				"SELECT "+projectedMessageSelectColumns+
					" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.id = ?",
				ent.HeadMessageID,
			),
		)
		if err != nil {
			return fmt.Errorf("query head message %q for entity %q: %w", ent.HeadMessageID, ent.ID, err)
		}

		obsQuery := `SELECT id, observation_seq, change, kind, title, received_at, occurred_at, original_url
			FROM messages
			WHERE entity_id = ?`
		obsArgs := []any{ent.ID}
		if validated.BeforeObservationSeq != nil {
			obsQuery += " AND observation_seq < ?"
			obsArgs = append(obsArgs, *validated.BeforeObservationSeq)
		}
		obsQuery += " ORDER BY observation_seq DESC LIMIT ?"
		obsArgs = append(obsArgs, validated.ObservationsLimit+1)

		rows, err := conn.QueryContext(ctx, obsQuery, obsArgs...)
		if err != nil {
			return fmt.Errorf("query observations for entity %q: %w", ent.ID, err)
		}
		defer func() {
			_ = rows.Close()
		}()

		observations := make([]domain.EntityObservationSummary, 0, validated.ObservationsLimit)
		hasMore := false
		for rows.Next() {
			var (
				obs         domain.EntityObservationSummary
				change      string
				occurredAt  sql.NullString
				originalURL sql.NullString
			)
			if err := rows.Scan(
				&obs.MessageID,
				&obs.ObservationSeq,
				&change,
				&obs.Kind,
				&obs.Title,
				&obs.ReceivedAt,
				&occurredAt,
				&originalURL,
			); err != nil {
				return fmt.Errorf("scan observation for entity %q: %w", ent.ID, err)
			}
			obs.Change = domain.ObservationChange(change)
			obs.OccurredAt = scanNullableString(occurredAt)
			obs.OriginalURL = scanNullableString(originalURL)

			if len(observations) == validated.ObservationsLimit {
				hasMore = true
				break
			}
			observations = append(observations, obs)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate observations for entity %q: %w", ent.ID, err)
		}

		var nextBeforeSeq *int64
		if hasMore && len(observations) > 0 {
			seq := observations[len(observations)-1].ObservationSeq
			nextBeforeSeq = &seq
		}

		output = domain.EntityGetOutput{
			Entity:              ent,
			HeadMessage:         headMsg,
			Observations:        observations,
			HasMoreObservations: hasMore,
			NextBeforeSeq:       nextBeforeSeq,
		}
		return nil
	})
	if err != nil {
		return domain.EntityGetOutput{}, err
	}
	return output, nil
}

// EntitySetRead toggles read/unread status on entities (the single source of truth),
// remaining a zero-event no-op when unchanged and never modifying human_dismiss_protected.
func (s *SQLiteStore) EntitySetRead(
	ctx context.Context,
	input domain.EntitySetReadInput,
) (domain.Entity, error) {
	if err := domain.ValidateEntitySetReadInput(input); err != nil {
		return domain.Entity{}, err
	}

	var result domain.Entity
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		updated, _, err := s.entitySetReadTx(ctx, wtx, input.EntityID, input.Read)
		if err != nil {
			return err
		}
		result = updated
		return nil
	})
	if err != nil {
		return domain.Entity{}, err
	}
	return result, nil
}

func (s *SQLiteStore) entitySetReadTx(
	ctx context.Context,
	wtx *writeTx,
	entityID string,
	read bool,
) (domain.Entity, bool, error) {
	current, err := scanEntity(
		wtx.conn.QueryRowContext(
			ctx,
			"SELECT "+entitySelectColumns+" FROM entities e WHERE e.id = ?",
			entityID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Entity{}, false, domain.NotFound(fmt.Sprintf("entity %q not found", entityID))
	}
	if err != nil {
		return domain.Entity{}, false, fmt.Errorf("query entity %q: %w", entityID, err)
	}

	targetStatus := domain.ReadStatusUnread
	if read {
		targetStatus = domain.ReadStatusRead
	}
	if current.ReadStatus == targetStatus {
		return current, false, nil
	}

	nowISO := domain.FormatUTC(s.clock.Now())
	var nextReadAt any
	var readAtPtr *string
	if targetStatus == domain.ReadStatusRead {
		nextReadAt = nowISO
		ts := nowISO
		readAtPtr = &ts
	}

	if _, err := wtx.conn.ExecContext(
		ctx,
		"UPDATE entities SET read_status = ?, read_at = ?, updated_at = ? WHERE id = ?",
		string(targetStatus),
		nextReadAt,
		nowISO,
		current.ID,
	); err != nil {
		return domain.Entity{}, false, fmt.Errorf("update entity read status: %w", err)
	}

	updated := current.Clone()
	updated.ReadStatus = targetStatus
	updated.ReadAt = readAtPtr
	updated.UpdatedAt = nowISO

	ev, err := domain.NewEntityReadChangedEvent(updated, nowISO)
	if err != nil {
		return domain.Entity{}, false, fmt.Errorf("build entity.read_changed event: %w", err)
	}
	if _, err := wtx.appendEvent(ctx, ev); err != nil {
		return domain.Entity{}, false, err
	}

	return updated, true, nil
}

// EntityBatchSetRead applies a human-only multi-select read/unread update inside a single
// BEGIN IMMEDIATE transaction. Recoverable per-item not_found errors are recorded in Failed
// while any SQL/event/context error aborts and rolls back the entire batch.
func (s *SQLiteStore) EntityBatchSetRead(
	ctx context.Context,
	input domain.EntityBatchSetReadInput,
) (domain.EntityBatchResult, error) {
	validated, err := domain.ValidateEntityBatchSetReadInput(input)
	if err != nil {
		return domain.EntityBatchResult{}, err
	}

	result := domain.EntityBatchResult{
		SucceededIDs:   []string{},
		SkippedNoOpIDs: []string{},
		Failed:         []domain.EntityBatchFailure{},
	}
	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		for i, entityID := range validated.EntityIDs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.beforeBatchItemHook != nil {
				if err := s.beforeBatchItemHook(i, entityID); err != nil {
					return err
				}
			}
			_, changed, itemErr := s.entitySetReadTx(ctx, wtx, entityID, validated.Read)
			if itemErr != nil {
				if domErr := asRecoverableBatchError(itemErr); domErr != nil {
					result.Failed = append(result.Failed, domain.EntityBatchFailure{
						EntityID: entityID,
						Code:     domErr.Code,
						Message:  domErr.Message,
					})
					continue
				}
				return itemErr
			}
			if changed {
				result.SucceededIDs = append(result.SucceededIDs, entityID)
			} else {
				result.SkippedNoOpIDs = append(result.SkippedNoOpIDs, entityID)
			}
		}
		return nil
	})
	if err != nil {
		return domain.EntityBatchResult{}, err
	}
	return result, nil
}

// EntityTriage enforces the fixed 7-step transaction order (§2.2):
//  1. Input validation & external actor check (human | agent only; rejects system)
//  2. Entity existence
//  3. Human triage protection (including human_dismiss_protected multi-step bypass prevention)
//  4. expected_revision CAS (returns triage_conflict with CurrentEntity)
//  5. Optional based_on_seq check (< current -> stale_observation; > current -> invalid_argument)
//  6. Tri-state FieldPatch, human_dismiss_protected lifecycle, and idempotent no-op
//  7. Atomic persist, triage_revision increment, and entity.triaged outbox event
func (s *SQLiteStore) EntityTriage(
	ctx context.Context,
	input domain.EntityTriageInput,
) (domain.Entity, error) {
	// Step 1: Input legality and caller identity.
	validated, err := domain.ValidateEntityTriageInput(input)
	if err != nil {
		return domain.Entity{}, err
	}

	var result domain.Entity
	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		updated, _, err := s.entityTriageTx(ctx, wtx, validated)
		if err != nil {
			return err
		}
		result = updated
		return nil
	})
	if err != nil {
		return domain.Entity{}, err
	}
	return result, nil
}

// EntityBatchTriage applies a human-only multi-select triage status update inside a single
// BEGIN IMMEDIATE transaction using per-item expected_revision CAS and ExplicitStatus=true.
// Only side-effect-free recoverable errors (triage_conflict / not_found) are recorded in Failed;
// any SQL/FTS/event/context error rolls back the entire batch atomically.
func (s *SQLiteStore) EntityBatchTriage(
	ctx context.Context,
	input domain.EntityBatchTriageInput,
) (domain.EntityBatchResult, error) {
	validated, err := domain.ValidateEntityBatchTriageInput(input)
	if err != nil {
		return domain.EntityBatchResult{}, err
	}

	result := domain.EntityBatchResult{
		SucceededIDs:   []string{},
		SkippedNoOpIDs: []string{},
		Failed:         []domain.EntityBatchFailure{},
	}
	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		for i, item := range validated.Items {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.beforeBatchItemHook != nil {
				if err := s.beforeBatchItemHook(i, item.EntityID); err != nil {
					return err
				}
			}
			itemIn := domain.ValidatedEntityTriageInput{
				EntityID:         item.EntityID,
				TriageStatus:     validated.TriageStatus,
				Actor:            domain.TriageActorHuman,
				ExpectedRevision: item.ExpectedRevision,
				Summary:          domain.Preserve[string](),
				Labels:           domain.Preserve[[]string](),
				ExplicitStatus:   true,
			}
			_, changed, itemErr := s.entityTriageTx(ctx, wtx, itemIn)
			if itemErr != nil {
				if domErr := asRecoverableBatchError(itemErr); domErr != nil {
					result.Failed = append(result.Failed, domain.EntityBatchFailure{
						EntityID: item.EntityID,
						Code:     domErr.Code,
						Message:  domErr.Message,
					})
					continue
				}
				return itemErr
			}
			if changed {
				result.SucceededIDs = append(result.SucceededIDs, item.EntityID)
			} else {
				result.SkippedNoOpIDs = append(result.SkippedNoOpIDs, item.EntityID)
			}
		}
		return nil
	})
	if err != nil {
		return domain.EntityBatchResult{}, err
	}
	return result, nil
}

func asRecoverableBatchError(err error) *domain.Error {
	var domErr *domain.Error
	if !errors.As(err, &domErr) {
		return nil
	}
	switch domErr.Code {
	case domain.ErrCodeNotFound, domain.ErrCodeTriageConflict:
		return domErr
	default:
		return nil
	}
}

func (s *SQLiteStore) entityTriageTx(
	ctx context.Context,
	wtx *writeTx,
	validated domain.ValidatedEntityTriageInput,
) (domain.Entity, bool, error) {
	// Step 2: Entity existence.
	current, err := scanEntity(
		wtx.conn.QueryRowContext(
			ctx,
			"SELECT "+entitySelectColumns+" FROM entities e WHERE e.id = ?",
			validated.EntityID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Entity{}, false, domain.NotFound(fmt.Sprintf("entity %q not found", validated.EntityID))
	}
	if err != nil {
		return domain.Entity{}, false, fmt.Errorf("query entity %q: %w", validated.EntityID, err)
	}

	// Step 2b: Source-level MCP visibility enforcement inside the write transaction BEFORE
	// human-protection, CAS, or based_on_seq checks so excluded sources return indistinguishable
	// not_found with zero side effects or metadata leakage.
	if len(validated.ExcludeSourceKeys) > 0 && slices.Contains(validated.ExcludeSourceKeys, current.SourceKey) {
		return domain.Entity{}, false, domain.NotFound(fmt.Sprintf("entity %q not found", validated.EntityID))
	}
	if validated.EnforceMCPExclusion {
		excludedKeys, exErr := readMCPExcludedSourceKeysTx(ctx, wtx.conn)
		if exErr != nil {
			return domain.Entity{}, false, exErr
		}
		if slices.Contains(excludedKeys, current.SourceKey) {
			return domain.Entity{}, false, domain.NotFound(fmt.Sprintf("entity %q not found", validated.EntityID))
		}
	}

	// Step 3: Double human protection BEFORE expected_revision CAS and based_on_seq.
	if validated.Actor == domain.TriageActorAgent {
		// Rule 1: Direct human decision protection.
		if current.TriagedBy != nil &&
			*current.TriagedBy == domain.TriageActorHuman &&
			current.TriageStatus != domain.TriageStatusUntriaged {
			return domain.Entity{}, false, domain.EntityHumanTriageProtected(
				fmt.Sprintf("entity %q was already triaged by human", current.ID),
				&current,
			)
		}
		// Rule 2: Multi-step bypass protection via human_dismiss_protected.
		if current.HumanDismissProtected && validated.TriageStatus == domain.TriageStatusDismissed {
			return domain.Entity{}, false, domain.EntityHumanTriageProtected(
				fmt.Sprintf("entity %q has human_dismiss_protected active; agent cannot dismiss it", current.ID),
				&current,
			)
		}
	}

	// Step 4: expected_revision CAS.
	if validated.ExpectedRevision != current.TriageRevision {
		return domain.Entity{}, false, domain.EntityTriageConflict(
			fmt.Sprintf(
				"entity %q triage_revision mismatch: expected %d, actual %d",
				current.ID,
				validated.ExpectedRevision,
				current.TriageRevision,
			),
			current,
		)
	}

	// Step 5: Optional based_on_seq staleness check.
	if validated.BasedOnSeq != nil {
		if *validated.BasedOnSeq < current.ObservationSeq {
			return domain.Entity{}, false, domain.StaleObservation(
				fmt.Sprintf(
					"entity %q has newer observations: based_on_seq %d < current observation_seq %d",
					current.ID,
					*validated.BasedOnSeq,
					current.ObservationSeq,
				),
				current,
			)
		}
		if *validated.BasedOnSeq > current.ObservationSeq {
			return domain.Entity{}, false, domain.InvalidArgument(
				fmt.Sprintf(
					"based_on_seq %d exceeds current entity observation_seq %d",
					*validated.BasedOnSeq,
					current.ObservationSeq,
				),
			)
		}
	}

	// Step 6: Tri-state FieldPatch, human_dismiss_protected lifecycle, and idempotent no-op.
	var nextSummary *string
	switch validated.Summary.Op {
	case domain.PatchPreserve:
		if current.Summary != nil {
			v := *current.Summary
			nextSummary = &v
		}
	case domain.PatchClear:
		nextSummary = nil
	case domain.PatchSet:
		v := validated.Summary.Value
		nextSummary = &v
	}

	var nextLabels []string
	switch validated.Labels.Op {
	case domain.PatchPreserve:
		nextLabels = append([]string{}, current.Labels...)
	case domain.PatchClear:
		nextLabels = []string{}
	case domain.PatchSet:
		nextLabels = append([]string{}, validated.Labels.Value...)
	}

	summaryChanged := !equalStringPtr(current.Summary, nextSummary)
	labelsChanged := !slices.Equal(current.Labels, nextLabels)

	nowISO := domain.FormatUTC(s.clock.Now())

	nextTriagedBy := cloneActorPtr(current.TriagedBy)
	nextTriagedAt := cloneOptionalString(current.TriagedAt)
	nextHumanDismissProtected := current.HumanDismissProtected
	nextLastHumanStatus := cloneTriageStatusPtr(current.LastHumanStatus)

	if validated.Actor == domain.TriageActorHuman {
		if validated.TriageStatus == current.TriageStatus && !validated.ExplicitStatus {
			// Non-status-changing human operation (metadata edit or repeated save):
			// preserve triage_status, triaged_by, triaged_at, last_human_status, and
			// human_dismiss_protected verbatim.
			if !summaryChanged && !labelsChanged {
				return current, false, nil
			}
		} else {
			actor := domain.TriageActorHuman
			nextTriagedBy = &actor
			triagedAt := nowISO
			nextTriagedAt = &triagedAt
			if validated.TriageStatus == domain.TriageStatusUntriaged {
				nextHumanDismissProtected = false
				nextLastHumanStatus = nil
			} else {
				st := validated.TriageStatus
				nextLastHumanStatus = &st
				nextHumanDismissProtected = true
			}
		}
	} else {
		if validated.TriageStatus == current.TriageStatus {
			if !summaryChanged && !labelsChanged {
				return current, false, nil
			}
			// Preserve human ownership when the human explicitly returned the entity to untriaged
			// and the agent only enriches summary/labels without changing triage_status, so
			// auto_archive_on_terminal continues to respect human protection.
			if current.TriagedBy == nil || *current.TriagedBy != domain.TriageActorHuman {
				actor := validated.Actor
				nextTriagedBy = &actor
				triagedAt := nowISO
				nextTriagedAt = &triagedAt
			}
		} else {
			actor := validated.Actor
			nextTriagedBy = &actor
			triagedAt := nowISO
			nextTriagedAt = &triagedAt
		}
	}

	if current.TriageStatus == validated.TriageStatus &&
		equalTriageActorPtr(current.TriagedBy, nextTriagedBy) &&
		!summaryChanged &&
		!labelsChanged &&
		current.HumanDismissProtected == nextHumanDismissProtected &&
		equalTriageStatusPtr(current.LastHumanStatus, nextLastHumanStatus) {
		return current, false, nil
	}

	// Step 7: Persist, increment triage_revision, maintain FTS5 when summary/labels changed, emit event.
	labelsJSON, err := json.Marshal(nextLabels)
	if err != nil {
		return domain.Entity{}, false, fmt.Errorf("marshal entity triage labels: %w", err)
	}

	nextRevision := current.TriageRevision + 1

	var summaryArg any
	if nextSummary != nil {
		summaryArg = *nextSummary
	}
	var triagedByArg any
	if nextTriagedBy != nil {
		triagedByArg = string(*nextTriagedBy)
	}
	var triagedAtArg any
	if nextTriagedAt != nil {
		triagedAtArg = *nextTriagedAt
	}
	var lastHumanStatusArg any
	if nextLastHumanStatus != nil {
		lastHumanStatusArg = string(*nextLastHumanStatus)
	}

	res, err := wtx.conn.ExecContext(
		ctx,
		`UPDATE entities
		 SET triage_status = ?,
		     labels_json = ?,
		     summary = ?,
		     triaged_by = ?,
		     triaged_at = ?,
		     last_human_status = ?,
		     human_dismiss_protected = ?,
		     triage_revision = ?,
		     updated_at = ?
		 WHERE id = ? AND triage_revision = ?`,
		string(validated.TriageStatus),
		string(labelsJSON),
		summaryArg,
		triagedByArg,
		triagedAtArg,
		lastHumanStatusArg,
		boolToInt(nextHumanDismissProtected),
		nextRevision,
		nowISO,
		current.ID,
		current.TriageRevision,
	)
	if err != nil {
		return domain.Entity{}, false, fmt.Errorf("update entity triage: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return domain.Entity{}, false, fmt.Errorf("check entity triage rows affected: %w", err)
	}
	if affected != 1 {
		return domain.Entity{}, false, domain.EntityTriageConflict(
			fmt.Sprintf("entity %q triage_revision changed concurrently", current.ID),
			current,
		)
	}

	if summaryChanged || labelsChanged {
		var headTitle, headContent string
		if err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT title, content FROM messages WHERE id = ?",
			current.HeadMessageID,
		).Scan(&headTitle, &headContent); err != nil {
			return domain.Entity{}, false, fmt.Errorf("load head message %q for FTS update: %w", current.HeadMessageID, err)
		}
		summaryStr := ""
		if nextSummary != nil {
			summaryStr = *nextSummary
		}
		if err := upsertEntitySearchIndexTx(ctx, wtx.conn, current.ID, headTitle, headContent, summaryStr, nextLabels); err != nil {
			return domain.Entity{}, false, err
		}
	}

	updated := current.Clone()
	updated.TriageStatus = validated.TriageStatus
	updated.Labels = nextLabels
	updated.Summary = nextSummary
	updated.TriagedBy = nextTriagedBy
	updated.TriagedAt = nextTriagedAt
	updated.LastHumanStatus = nextLastHumanStatus
	updated.HumanDismissProtected = nextHumanDismissProtected
	updated.TriageRevision = nextRevision
	updated.UpdatedAt = nowISO

	ev, err := domain.NewEntityTriagedEvent(updated, validated.Actor, "", nowISO)
	if err != nil {
		return domain.Entity{}, false, fmt.Errorf("build entity.triaged event: %w", err)
	}
	if _, err := wtx.appendEvent(ctx, ev); err != nil {
		return domain.Entity{}, false, err
	}

	return updated, true, nil
}

// LookupEntitiesByBoundInstance resolves the active source bound to instanceID and returns
// minimal read-only {state, hash, seq} snapshots for existing entities matching keys on a pure
// read-only WAL snapshot path. Non-existent keys are omitted; content, labels, summary, and
// triage state are never exposed.
func (s *SQLiteStore) LookupEntitiesByBoundInstance(
	ctx context.Context,
	instanceID string,
	keys []string,
	beforeReadGuard func(ctx context.Context) error,
) (map[string]domain.EntityLookupSnapshot, error) {
	if strings.TrimSpace(instanceID) == "" {
		return nil, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if err := domain.ValidateEntityLookupKeys(keys); err != nil {
		return nil, err
	}

	result := make(map[string]domain.EntityLookupSnapshot)
	err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		if beforeReadGuard != nil {
			if err := beforeReadGuard(ctx); err != nil {
				return err
			}
		}

		sourceKey, err := resolveActiveSourceKeyTx(ctx, conn, instanceID)
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			return nil
		}

		uniqueKeys := make([]string, 0, len(keys))
		seen := make(map[string]struct{}, len(keys))
		for _, k := range keys {
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			uniqueKeys = append(uniqueKeys, k)
		}

		placeholders := make([]string, len(uniqueKeys))
		args := make([]any, 0, len(uniqueKeys)+1)
		args = append(args, sourceKey)
		for i, k := range uniqueKeys {
			placeholders[i] = "?"
			args = append(args, k)
		}

		query := "SELECT entity_key, observed_state, observed_hash, observation_seq" +
			" FROM entities WHERE source_key = ? AND entity_key IN (" + strings.Join(placeholders, ", ") + ")"
		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("lookup entities for source %q: %w", sourceKey, err)
		}
		defer func() {
			_ = rows.Close()
		}()

		for rows.Next() {
			var (
				entityKey string
				snap      domain.EntityLookupSnapshot
			)
			if err := rows.Scan(&entityKey, &snap.State, &snap.Hash, &snap.Seq); err != nil {
				return fmt.Errorf("scan entity lookup row: %w", err)
			}
			result[entityKey] = snap
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate entity lookup rows: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// EntityObserve applies either a silent observed_state/observed_hash update (Emit == nil, zero
// side effects and zero events) or appends a new immutable observation snapshot implementing the
// complete 7x4 triage linkage matrix (§2.1) inside a single BEGIN IMMEDIATE transaction.
func (s *SQLiteStore) EntityObserve(
	ctx context.Context,
	input domain.EntityObserveInput,
) (domain.EntityObserveOutput, error) {
	if err := domain.ValidateEntityObserveInput(input); err != nil {
		return domain.EntityObserveOutput{}, err
	}

	var output domain.EntityObserveOutput
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		out, err := s.observeEntityTx(ctx, wtx, input, nil, false, true)
		if err != nil {
			return err
		}
		output = out
		return nil
	})
	if err != nil {
		return domain.EntityObserveOutput{}, err
	}
	return output, nil
}

func (s *SQLiteStore) observeEntityTx(
	ctx context.Context,
	wtx *writeTx,
	input domain.EntityObserveInput,
	expect *domain.EntityBatchExpect,
	allowGeneratedExternalID bool,
	recordObsGuard bool,
) (domain.EntityObserveOutput, error) {
	src, err := scanSource(
		wtx.conn.QueryRowContext(
			ctx,
			"SELECT "+sourceSelectColumns+" FROM sources WHERE source_key = ?",
			input.SourceKey,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.EntityObserveOutput{}, domain.NotFound(fmt.Sprintf("source %q not found", input.SourceKey))
	}
	if err != nil {
		return domain.EntityObserveOutput{}, fmt.Errorf("load source %q: %w", input.SourceKey, err)
	}

	existing, entityErr := scanEntity(
		wtx.conn.QueryRowContext(
			ctx,
			"SELECT "+entitySelectColumns+" FROM entities e WHERE e.source_key = ? AND e.entity_key = ?",
			input.SourceKey,
			input.EntityKey,
		),
	)
	entityExists := entityErr == nil
	if entityErr != nil && !errors.Is(entityErr, sql.ErrNoRows) {
		return domain.EntityObserveOutput{}, fmt.Errorf("lookup entity (%q, %q): %w", input.SourceKey, input.EntityKey, entityErr)
	}

	if expect != nil {
		if err := verifyEntityBatchExpect(input.SourceKey, input.EntityKey, entityExists, existing, expect); err != nil {
			return domain.EntityObserveOutput{}, err
		}
	}

	nowISO := domain.FormatUTC(s.clock.Now())

	// Silent observed snapshot: strictly updates observed_state/observed_hash/updated_at only.
	if input.Emit == nil {
		if !entityExists {
			return domain.EntityObserveOutput{}, domain.NotFound(
				fmt.Sprintf("entity (%q, %q) not found for silent observed update", input.SourceKey, input.EntityKey),
			)
		}
		if _, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE entities
			 SET observed_state = ?, observed_hash = ?, updated_at = ?
			 WHERE id = ?`,
			input.ObservedState,
			input.ObservedHash,
			nowISO,
			existing.ID,
		); err != nil {
			return domain.EntityObserveOutput{}, fmt.Errorf("silent update entity (%q, %q): %w", input.SourceKey, input.EntityKey, err)
		}
		if recordObsGuard && src.PluginID == githubSourcePluginID && src.BoundInstanceID != nil {
			if err := recordLegacyGitHubObsGuardIfLegacyTx(ctx, wtx.conn, input.SourceKey, *src.BoundInstanceID, []string{input.EntityKey}, nowISO); err != nil {
				return domain.EntityObserveOutput{}, err
			}
		}
		updated := existing.Clone()
		updated.ObservedState = input.ObservedState
		updated.ObservedHash = input.ObservedHash
		updated.UpdatedAt = nowISO
		return domain.EntityObserveOutput{
			Entity: updated,
		}, nil
	}

	emit := *input.Emit
	generatedExternalID := false
	if emit.ExternalID == "" {
		if !allowGeneratedExternalID {
			return domain.EntityObserveOutput{}, domain.InvalidArgument("external_id must be a non-empty string")
		}
		nextSeq := int64(1)
		if entityExists {
			nextSeq = existing.ObservationSeq + 1
		}
		emit.ExternalID = fmt.Sprintf("%s%s#%d", domain.ReservedObservationExternalIDPrefix, input.EntityKey, nextSeq)
		generatedExternalID = true
	}

	// Deduplicate on (source_id, external_id) before mutating entity state.
	// Generated __obs__: IDs must never collide; any collision fails with conflict.
	existingMsg, msgLookupErr := scanProjectedMessage(
		wtx.conn.QueryRowContext(
			ctx,
			"SELECT "+projectedMessageSelectColumns+
				" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.source_id = ? AND m.external_id = ?",
			input.SourceKey,
			emit.ExternalID,
		),
	)
	if msgLookupErr == nil {
		if generatedExternalID {
			return domain.EntityObserveOutput{}, domain.Conflict(
				fmt.Sprintf("generated observation external_id %q already exists for source %q", emit.ExternalID, input.SourceKey),
			)
		}
		ent, err := scanEntity(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+entitySelectColumns+" FROM entities e WHERE e.id = ?",
				existingMsg.EntityID,
			),
		)
		if err != nil {
			return domain.EntityObserveOutput{}, fmt.Errorf("load deduplicated entity %q: %w", existingMsg.EntityID, err)
		}
		return domain.EntityObserveOutput{
			Entity:       ent,
			Message:      &existingMsg,
			Deduplicated: true,
		}, nil
	}
	if !errors.Is(msgLookupErr, sql.ErrNoRows) {
		return domain.EntityObserveOutput{}, fmt.Errorf("lookup message (%q, %q): %w", input.SourceKey, emit.ExternalID, msgLookupErr)
	}

	var normalizedOccurredAt *string
	if emit.OccurredAt != nil {
		norm, err := domain.NormalizeRFC3339UTC(*emit.OccurredAt)
		if err != nil {
			return domain.EntityObserveOutput{}, err
		}
		normalizedOccurredAt = &norm
	}
	var occurredAtArg any
	if normalizedOccurredAt != nil {
		occurredAtArg = *normalizedOccurredAt
	}
	var originalURLArg any
	if emit.OriginalURL != nil {
		originalURLArg = *emit.OriginalURL
	}
	var metadataArg any
	var metadataCopy json.RawMessage
	if len(emit.Metadata) > 0 {
		metadataArg = string(emit.Metadata)
		metadataCopy = append(json.RawMessage(nil), emit.Metadata...)
	}

	// Subcase A: First creation of entity.
	if !entityExists {
		if emit.Change != domain.ObservationChangeCreated {
			return domain.EntityObserveOutput{}, domain.InvalidArgument(
				fmt.Sprintf("change %q is invalid for a new entity; only \"created\" is allowed", emit.Change),
			)
		}

		msgID := s.idGen.NextID()
		entityID := s.idGen.NextID()

		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO messages (
				id, entity_id, source_id, external_id, observation_seq, change,
				kind, title, content, content_type,
				received_at, occurred_at, original_url, metadata_json,
				read_status, read_at, triage_status, labels_json,
				summary, triaged_by, triaged_at, triage_revision
			) VALUES (?, NULL, ?, ?, 1, 'created', ?, ?, ?, ?, ?, ?, ?, ?, 'unread', NULL, 'untriaged', '[]', NULL, NULL, NULL, 0)`,
			msgID,
			input.SourceKey,
			emit.ExternalID,
			emit.Kind,
			emit.Title,
			emit.Content,
			string(emit.ContentType),
			nowISO,
			occurredAtArg,
			originalURLArg,
			metadataArg,
		); err != nil {
			return domain.EntityObserveOutput{}, fmt.Errorf("insert initial entity message: %w", err)
		}

		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO entities (
				id, source_key, entity_key, observed_state, observed_hash,
				observation_seq, head_message_id, original_url, last_activity_at,
				read_status, read_at, triage_status, triaged_by, triaged_at,
				last_human_status, human_dismiss_protected, triage_revision,
				labels_json, summary, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, 'unread', NULL, 'untriaged', NULL, NULL, NULL, 0, 0, '[]', NULL, ?, ?)`,
			entityID,
			input.SourceKey,
			input.EntityKey,
			input.ObservedState,
			input.ObservedHash,
			msgID,
			originalURLArg,
			nowISO,
			nowISO,
			nowISO,
		); err != nil {
			return domain.EntityObserveOutput{}, fmt.Errorf("insert entity (%q, %q): %w", input.SourceKey, input.EntityKey, err)
		}

		if _, err := wtx.conn.ExecContext(
			ctx,
			"UPDATE messages SET entity_id = ? WHERE id = ?",
			entityID,
			msgID,
		); err != nil {
			return domain.EntityObserveOutput{}, fmt.Errorf("link initial message %q to entity %q: %w", msgID, entityID, err)
		}

		if err := upsertEntitySearchIndexTx(ctx, wtx.conn, entityID, emit.Title, emit.Content, "", nil); err != nil {
			return domain.EntityObserveOutput{}, err
		}

		ent := domain.Entity{
			ID:             entityID,
			SourceKey:      input.SourceKey,
			EntityKey:      input.EntityKey,
			ObservedState:  input.ObservedState,
			ObservedHash:   input.ObservedHash,
			ObservationSeq: 1,
			HeadMessageID:  msgID,
			OriginalURL:    cloneOptionalString(emit.OriginalURL),
			LastActivityAt: nowISO,
			ReadStatus:     domain.ReadStatusUnread,
			TriageStatus:   domain.TriageStatusUntriaged,
			TriageRevision: 0,
			Labels:         []string{},
			CreatedAt:      nowISO,
			UpdatedAt:      nowISO,
		}
		msg := domain.Message{
			ID:             msgID,
			EntityID:       entityID,
			SourceID:       input.SourceKey,
			ExternalID:     emit.ExternalID,
			ObservationSeq: 1,
			Change:         domain.ObservationChangeCreated,
			Kind:           emit.Kind,
			Title:          emit.Title,
			Content:        emit.Content,
			ContentType:    emit.ContentType,
			ReceivedAt:     nowISO,
			OccurredAt:     cloneOptionalString(normalizedOccurredAt),
			OriginalURL:    cloneOptionalString(emit.OriginalURL),
			Metadata:       metadataCopy,
			ReadStatus:     domain.ReadStatusUnread,
			TriageStatus:   domain.TriageStatusUntriaged,
			Labels:         []string{},
			TriageRevision: 0,
		}

		ev, err := domain.NewEntityObservedEvent(ent, msgID, domain.ObservationChangeCreated, nowISO)
		if err != nil {
			return domain.EntityObserveOutput{}, fmt.Errorf("build entity.observed event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, ev); err != nil {
			return domain.EntityObserveOutput{}, err
		}
		if recordObsGuard && src.PluginID == githubSourcePluginID && src.BoundInstanceID != nil {
			if err := recordLegacyGitHubObsGuardIfLegacyTx(ctx, wtx.conn, input.SourceKey, *src.BoundInstanceID, []string{input.EntityKey}, nowISO); err != nil {
				return domain.EntityObserveOutput{}, err
			}
		}

		return domain.EntityObserveOutput{
			Entity:  ent,
			Message: &msg,
			Created: true,
		}, nil
	}

	// Subcase B: Appending observation to existing entity via the 7x4 linkage matrix.
	if emit.Change == domain.ObservationChangeCreated {
		return domain.EntityObserveOutput{}, domain.InvalidArgument(
			fmt.Sprintf("change \"created\" is only allowed on initial creation of entity (%q, %q)", input.SourceKey, input.EntityKey),
		)
	}

	nextSeq := existing.ObservationSeq + 1
	msgID := s.idGen.NextID()

	if _, err := wtx.conn.ExecContext(
		ctx,
		`INSERT INTO messages (
			id, entity_id, source_id, external_id, observation_seq, change,
			kind, title, content, content_type,
			received_at, occurred_at, original_url, metadata_json,
			read_status, read_at, triage_status, labels_json,
			summary, triaged_by, triaged_at, triage_revision
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'unread', NULL, 'untriaged', '[]', NULL, NULL, NULL, 0)`,
		msgID,
		existing.ID,
		input.SourceKey,
		emit.ExternalID,
		nextSeq,
		string(emit.Change),
		emit.Kind,
		emit.Title,
		emit.Content,
		string(emit.ContentType),
		nowISO,
		occurredAtArg,
		originalURLArg,
		metadataArg,
	); err != nil {
		return domain.EntityObserveOutput{}, fmt.Errorf("insert observation message: %w", err)
	}

	nextReadStatus := existing.ReadStatus
	nextReadAt := cloneOptionalString(existing.ReadAt)
	nextTriageStatus := existing.TriageStatus
	nextTriagedBy := cloneActorPtr(existing.TriagedBy)
	nextTriagedAt := cloneOptionalString(existing.TriagedAt)
	nextTriageRevision := existing.TriageRevision
	resurfaced := false
	autoArchived := false

	switch existing.TriageStatus {
	case domain.TriageStatusUntriaged:
		nextReadStatus = domain.ReadStatusUnread
		nextReadAt = nil
		if emit.Change == domain.ObservationChangeTerminal &&
			src.AutoArchiveOnTerminal &&
			!existing.HumanDismissProtected &&
			(existing.TriagedBy == nil ||
				*existing.TriagedBy == domain.TriageActorSystem ||
				*existing.TriagedBy == domain.TriageActorAgent) {
			nextTriageStatus = domain.TriageStatusArchived
			sys := domain.TriageActorSystem
			nextTriagedBy = &sys
			ts := nowISO
			nextTriagedAt = &ts
			nextTriageRevision = existing.TriageRevision + 1
			autoArchived = true
		}

	case domain.TriageStatusTriaged:
		// Keep triaged (NEVER auto-archive); mark unread so user sees the update.
		nextReadStatus = domain.ReadStatusUnread
		nextReadAt = nil

	case domain.TriageStatusArchived:
		// Human, agent, or system archived: revive resurfaces via system; other changes append timeline only.
		if emit.Change == domain.ObservationChangeRevive {
			nextTriageStatus = domain.TriageStatusUntriaged
			sys := domain.TriageActorSystem
			nextTriagedBy = &sys
			ts := nowISO
			nextTriagedAt = &ts
			nextTriageRevision = existing.TriageRevision + 1
			nextReadStatus = domain.ReadStatusUnread
			nextReadAt = nil
			resurfaced = true
		}

	case domain.TriageStatusDismissed:
		isHumanDismissed := existing.TriagedBy != nil && *existing.TriagedBy == domain.TriageActorHuman
		// Human dismissed: NEVER auto-resurface and NEVER mark unread.
		// Agent (or system) dismissed: revive resurfaces via system; other changes append timeline only.
		if !isHumanDismissed && emit.Change == domain.ObservationChangeRevive {
			nextTriageStatus = domain.TriageStatusUntriaged
			sys := domain.TriageActorSystem
			nextTriagedBy = &sys
			ts := nowISO
			nextTriagedAt = &ts
			nextTriageRevision = existing.TriageRevision + 1
			nextReadStatus = domain.ReadStatusUnread
			nextReadAt = nil
			resurfaced = true
		}
	}

	nextOriginalURL := cloneOptionalString(existing.OriginalURL)
	if emit.OriginalURL != nil {
		nextOriginalURL = cloneOptionalString(emit.OriginalURL)
	}

	var nextTriagedByArg any
	if nextTriagedBy != nil {
		nextTriagedByArg = string(*nextTriagedBy)
	}

	if _, err := wtx.conn.ExecContext(
		ctx,
		`UPDATE entities
		 SET observed_state = ?,
		     observed_hash = ?,
		     observation_seq = ?,
		     head_message_id = ?,
		     original_url = ?,
		     last_activity_at = ?,
		     read_status = ?,
		     read_at = ?,
		     triage_status = ?,
		     triaged_by = ?,
		     triaged_at = ?,
		     triage_revision = ?,
		     updated_at = ?
		 WHERE id = ?`,
		input.ObservedState,
		input.ObservedHash,
		nextSeq,
		msgID,
		nullableStringArg(nextOriginalURL),
		nowISO,
		string(nextReadStatus),
		nullableStringArg(nextReadAt),
		string(nextTriageStatus),
		nextTriagedByArg,
		nullableStringArg(nextTriagedAt),
		nextTriageRevision,
		nowISO,
		existing.ID,
	); err != nil {
		return domain.EntityObserveOutput{}, fmt.Errorf("update entity %q after observation: %w", existing.ID, err)
	}

	summaryStr := ""
	if existing.Summary != nil {
		summaryStr = *existing.Summary
	}
	if err := upsertEntitySearchIndexTx(ctx, wtx.conn, existing.ID, emit.Title, emit.Content, summaryStr, existing.Labels); err != nil {
		return domain.EntityObserveOutput{}, err
	}

	updated := existing.Clone()
	updated.ObservedState = input.ObservedState
	updated.ObservedHash = input.ObservedHash
	updated.ObservationSeq = nextSeq
	updated.HeadMessageID = msgID
	updated.OriginalURL = nextOriginalURL
	updated.LastActivityAt = nowISO
	updated.ReadStatus = nextReadStatus
	updated.ReadAt = nextReadAt
	updated.TriageStatus = nextTriageStatus
	updated.TriagedBy = nextTriagedBy
	updated.TriagedAt = nextTriagedAt
	updated.TriageRevision = nextTriageRevision
	updated.UpdatedAt = nowISO

	msg := domain.Message{
		ID:             msgID,
		EntityID:       updated.ID,
		SourceID:       input.SourceKey,
		ExternalID:     emit.ExternalID,
		ObservationSeq: nextSeq,
		Change:         emit.Change,
		Kind:           emit.Kind,
		Title:          emit.Title,
		Content:        emit.Content,
		ContentType:    emit.ContentType,
		ReceivedAt:     nowISO,
		OccurredAt:     cloneOptionalString(normalizedOccurredAt),
		OriginalURL:    cloneOptionalString(emit.OriginalURL),
		Metadata:       metadataCopy,
		ReadStatus:     updated.ReadStatus,
		ReadAt:         cloneOptionalString(updated.ReadAt),
		TriageStatus:   updated.TriageStatus,
		Labels:         append([]string{}, updated.Labels...),
		Summary:        cloneOptionalString(updated.Summary),
		TriagedBy:      cloneActorPtr(updated.TriagedBy),
		TriagedAt:      cloneOptionalString(updated.TriagedAt),
		TriageRevision: updated.TriageRevision,
	}

	obsEv, err := domain.NewEntityObservedEvent(updated, msgID, emit.Change, nowISO)
	if err != nil {
		return domain.EntityObserveOutput{}, fmt.Errorf("build entity.observed event: %w", err)
	}
	if _, err := wtx.appendEvent(ctx, obsEv); err != nil {
		return domain.EntityObserveOutput{}, err
	}

	if resurfaced {
		resEv, err := domain.NewEntityResurfacedEvent(updated, msgID, existing.TriageStatus, string(emit.Change), nowISO)
		if err != nil {
			return domain.EntityObserveOutput{}, fmt.Errorf("build entity.resurfaced event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, resEv); err != nil {
			return domain.EntityObserveOutput{}, err
		}
	}

	if autoArchived {
		triEv, err := domain.NewEntityTriagedEvent(updated, domain.TriageActorSystem, "auto_archive_on_terminal", nowISO)
		if err != nil {
			return domain.EntityObserveOutput{}, fmt.Errorf("build entity.triaged auto-archive event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, triEv); err != nil {
			return domain.EntityObserveOutput{}, err
		}
	}
	if recordObsGuard && src.PluginID == githubSourcePluginID && src.BoundInstanceID != nil {
		if err := recordLegacyGitHubObsGuardIfLegacyTx(ctx, wtx.conn, input.SourceKey, *src.BoundInstanceID, []string{input.EntityKey}, nowISO); err != nil {
			return domain.EntityObserveOutput{}, err
		}
	}

	return domain.EntityObserveOutput{
		Entity:       updated,
		Message:      &msg,
		Created:      false,
		Deduplicated: false,
		Resurfaced:   resurfaced,
		AutoArchived: autoArchived,
	}, nil
}

func verifyEntityBatchExpect(
	sourceKey, entityKey string,
	exists bool,
	current domain.Entity,
	expect *domain.EntityBatchExpect,
) error {
	if expect == nil {
		return nil
	}
	if expect.Exists != nil && *expect.Exists != exists {
		return domain.Conflict(
			fmt.Sprintf("entity (%q, %q) expect.exists mismatch: expected %v, actual %v", sourceKey, entityKey, *expect.Exists, exists),
		)
	}
	if expect.State != nil {
		if !exists || current.ObservedState != *expect.State {
			actual := "<missing>"
			if exists {
				actual = current.ObservedState
			}
			return domain.Conflict(
				fmt.Sprintf("entity (%q, %q) expect.state mismatch: expected %q, actual %q", sourceKey, entityKey, *expect.State, actual),
			)
		}
	}
	if expect.Hash != nil {
		if !exists || current.ObservedHash != *expect.Hash {
			actual := "<missing>"
			if exists {
				actual = current.ObservedHash
			}
			return domain.Conflict(
				fmt.Sprintf("entity (%q, %q) expect.hash mismatch: expected %q, actual %q", sourceKey, entityKey, *expect.Hash, actual),
			)
		}
	}
	if expect.Seq != nil {
		if !exists || current.ObservationSeq != *expect.Seq {
			actual := int64(0)
			if exists {
				actual = current.ObservationSeq
			}
			return domain.Conflict(
				fmt.Sprintf("entity (%q, %q) expect.seq mismatch: expected %d, actual %d", sourceKey, entityKey, *expect.Seq, actual),
			)
		}
	}
	return nil
}

func cloneOptionalString(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneActorPtr(p *domain.TriageActor) *domain.TriageActor {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTriageStatusPtr(p *domain.TriageStatus) *domain.TriageStatus {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func equalTriageStatusPtr(a, b *domain.TriageStatus) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalTriageActorPtr(a, b *domain.TriageActor) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
