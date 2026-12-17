package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

const projectedMessageSelectColumns = `
	m.id, m.entity_id, m.source_id, m.external_id, m.observation_seq, m.change,
	m.kind, m.title, m.content, m.content_type,
	m.received_at, m.occurred_at, m.original_url, m.metadata_json,
	e.read_status, e.read_at, e.triage_status, e.labels_json,
	e.summary, e.triaged_by, e.triaged_at, e.triage_revision
`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanProjectedMessage(scanner rowScanner) (domain.Message, error) {
	var (
		msg          domain.Message
		entityID     sql.NullString
		change       string
		contentType  string
		occurredAt   sql.NullString
		originalURL  sql.NullString
		metadataJSON sql.NullString
		readStatus   string
		readAt       sql.NullString
		triageStatus string
		labelsJSON   string
		summary      sql.NullString
		triagedBy    sql.NullString
		triagedAt    sql.NullString
	)

	err := scanner.Scan(
		&msg.ID,
		&entityID,
		&msg.SourceID,
		&msg.ExternalID,
		&msg.ObservationSeq,
		&change,
		&msg.Kind,
		&msg.Title,
		&msg.Content,
		&contentType,
		&msg.ReceivedAt,
		&occurredAt,
		&originalURL,
		&metadataJSON,
		&readStatus,
		&readAt,
		&triageStatus,
		&labelsJSON,
		&summary,
		&triagedBy,
		&triagedAt,
		&msg.TriageRevision,
	)
	if err != nil {
		return domain.Message{}, err
	}

	if entityID.Valid {
		msg.EntityID = entityID.String
	}
	msg.Change = domain.ObservationChange(change)
	msg.ContentType = domain.ContentType(contentType)
	msg.ReadStatus = domain.ReadStatus(readStatus)
	msg.TriageStatus = domain.TriageStatus(triageStatus)
	msg.OccurredAt = scanNullableString(occurredAt)
	msg.OriginalURL = scanNullableString(originalURL)
	msg.ReadAt = scanNullableString(readAt)
	msg.Summary = scanNullableString(summary)
	msg.TriagedAt = scanNullableString(triagedAt)

	if metadataJSON.Valid {
		msg.Metadata = json.RawMessage(metadataJSON.String)
	}
	if triagedBy.Valid {
		actor := domain.TriageActor(triagedBy.String)
		msg.TriagedBy = &actor
	}

	var labels []string
	if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
		return domain.Message{}, fmt.Errorf("corrupt labels_json for message %q: %w", msg.ID, err)
	}
	if labels == nil {
		labels = []string{}
	}
	msg.Labels = labels

	return msg, nil
}

// MessageCreate inserts a new message (ensuring its source row and 1:1 entity row in the same
// BEGIN IMMEDIATE transaction) or deduplicates directly on (source_id, external_id) without
// comparing payload content, emitting message.received only on first insert.
func (s *SQLiteStore) MessageCreate(
	ctx context.Context,
	input domain.MessageCreateInput,
) (domain.MessageCreateOutput, error) {
	if err := domain.ValidateMessageCreateInput(input); err != nil {
		return domain.MessageCreateOutput{}, err
	}

	var normalizedOccurredAt *string
	if input.OccurredAt != nil {
		norm, err := domain.NormalizeRFC3339UTC(*input.OccurredAt)
		if err != nil {
			return domain.MessageCreateOutput{}, err
		}
		normalizedOccurredAt = &norm
	}

	var output domain.MessageCreateOutput
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		existing, err := scanProjectedMessage(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+projectedMessageSelectColumns+
					" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.source_id = ? AND m.external_id = ?",
				input.SourceID,
				input.ExternalID,
			),
		)
		if err == nil {
			output = domain.MessageCreateOutput{
				Message:      existing,
				Deduplicated: true,
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("lookup message by source_id and external_id: %w", err)
		}

		msgID := s.idGen.NextID()
		entityID := s.idGen.NextID()
		receivedAt := domain.FormatUTC(s.clock.Now())

		if err := ensureOrphanTombstoneSourceTx(ctx, wtx.conn, input.SourceID, receivedAt); err != nil {
			return err
		}

		var occurredAt any
		if normalizedOccurredAt != nil {
			occurredAt = *normalizedOccurredAt
		}
		var originalURL any
		if input.OriginalURL != nil {
			originalURL = *input.OriginalURL
		}
		var metadataJSON any
		var metadataCopy json.RawMessage
		if len(input.Metadata) > 0 {
			metadataJSON = string(input.Metadata)
			metadataCopy = append(json.RawMessage(nil), input.Metadata...)
		}

		_, err = wtx.conn.ExecContext(
			ctx,
			`INSERT INTO messages (
				id, entity_id, source_id, external_id, observation_seq, change,
				kind, title, content, content_type,
				received_at, occurred_at, original_url, metadata_json,
				read_status, read_at, triage_status, labels_json,
				summary, triaged_by, triaged_at, triage_revision
			) VALUES (?, NULL, ?, ?, 1, 'created', ?, ?, ?, ?, ?, ?, ?, ?, 'unread', NULL, 'untriaged', '[]', NULL, NULL, NULL, 0)`,
			msgID,
			input.SourceID,
			input.ExternalID,
			input.Kind,
			input.Title,
			input.Content,
			string(input.ContentType),
			receivedAt,
			occurredAt,
			originalURL,
			metadataJSON,
		)
		if err != nil {
			return fmt.Errorf("insert message: %w", err)
		}

		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO entities (
				id, source_key, entity_key, observed_state, observed_hash,
				observation_seq, head_message_id, original_url, last_activity_at,
				read_status, read_at, triage_status, triaged_by, triaged_at,
				last_human_status, human_dismiss_protected, triage_revision,
				labels_json, summary, created_at, updated_at
			) VALUES (?, ?, ?, '', '', 1, ?, ?, ?, 'unread', NULL, 'untriaged', NULL, NULL, NULL, 0, 0, '[]', NULL, ?, ?)`,
			entityID,
			input.SourceID,
			"msg:"+msgID,
			msgID,
			originalURL,
			receivedAt,
			receivedAt,
			receivedAt,
		); err != nil {
			return fmt.Errorf("insert 1:1 entity for message %q: %w", msgID, err)
		}

		if _, err := wtx.conn.ExecContext(
			ctx,
			"UPDATE messages SET entity_id = ? WHERE id = ?",
			entityID,
			msgID,
		); err != nil {
			return fmt.Errorf("link message %q to entity %q: %w", msgID, entityID, err)
		}

		if err := upsertEntitySearchIndexTx(ctx, wtx.conn, entityID, input.Title, input.Content, "", nil); err != nil {
			return err
		}

		msg := domain.Message{
			ID:             msgID,
			EntityID:       entityID,
			SourceID:       input.SourceID,
			ExternalID:     input.ExternalID,
			ObservationSeq: 1,
			Change:         domain.ObservationChangeCreated,
			Kind:           input.Kind,
			Title:          input.Title,
			Content:        input.Content,
			ContentType:    input.ContentType,
			ReceivedAt:     receivedAt,
			ReadStatus:     domain.ReadStatusUnread,
			TriageStatus:   domain.TriageStatusUntriaged,
			Labels:         []string{},
			Metadata:       metadataCopy,
			TriageRevision: 0,
		}
		if normalizedOccurredAt != nil {
			v := *normalizedOccurredAt
			msg.OccurredAt = &v
		}
		if input.OriginalURL != nil {
			v := *input.OriginalURL
			msg.OriginalURL = &v
		}

		ev, err := domain.NewMessageReceivedEvent(msg)
		if err != nil {
			return fmt.Errorf("build message.received event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, ev); err != nil {
			return err
		}

		output = domain.MessageCreateOutput{
			Message:      msg,
			Deduplicated: false,
		}
		return nil
	})
	if err != nil {
		return domain.MessageCreateOutput{}, err
	}
	return output, nil
}

// MessageGet fetches a single immutable message snapshot projected with live entity state
// together with its associated deliveries (ordered by created_at ASC, id ASC) on a pure
// read-only WAL snapshot path without acquiring writeMu or opening BEGIN IMMEDIATE.
func (s *SQLiteStore) MessageGet(ctx context.Context, messageID string) (domain.MessageGetOutput, error) {
	return s.messageGetWithDeliveryLimit(ctx, messageID, 0)
}

// MessageGetBoundedDeliveries fetches a single immutable message snapshot projected with live
// entity state together with at most maxDeliveries delivery records plus has_more indicator,
// strictly on a pure read-only WAL snapshot path with zero side effects.
func (s *SQLiteStore) MessageGetBoundedDeliveries(
	ctx context.Context,
	messageID string,
	maxDeliveries int,
) (domain.MessageGetOutput, error) {
	if maxDeliveries < 1 {
		return domain.MessageGetOutput{}, domain.InvalidArgument("max_deliveries must be a positive integer")
	}
	return s.messageGetWithDeliveryLimit(ctx, messageID, maxDeliveries)
}

func (s *SQLiteStore) messageGetWithDeliveryLimit(
	ctx context.Context,
	messageID string,
	maxDeliveries int,
) (domain.MessageGetOutput, error) {
	if strings.TrimSpace(messageID) == "" {
		return domain.MessageGetOutput{}, domain.InvalidArgument("message_id must be a non-empty string")
	}

	var output domain.MessageGetOutput
	err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		found, err := scanProjectedMessage(
			conn.QueryRowContext(
				ctx,
				"SELECT "+projectedMessageSelectColumns+
					" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.id = ?",
				messageID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", messageID))
		}
		if err != nil {
			return fmt.Errorf("query message %q: %w", messageID, err)
		}

		delQuery := "SELECT " + deliverySelectColumns + " FROM deliveries WHERE message_id = ? ORDER BY created_at ASC, id ASC"
		delArgs := []any{messageID}
		if maxDeliveries > 0 {
			delQuery += " LIMIT ?"
			delArgs = append(delArgs, maxDeliveries+1)
		}

		rows, err := conn.QueryContext(ctx, delQuery, delArgs...)
		if err != nil {
			return fmt.Errorf("query deliveries for message %q: %w", messageID, err)
		}
		defer func() {
			_ = rows.Close()
		}()

		deliveries := []domain.Delivery{}
		hasMore := false
		for rows.Next() {
			del, err := scanDelivery(rows)
			if err != nil {
				return fmt.Errorf("scan delivery for message %q: %w", messageID, err)
			}
			if maxDeliveries > 0 && len(deliveries) == maxDeliveries {
				hasMore = true
				break
			}
			deliveries = append(deliveries, del)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate deliveries for message %q: %w", messageID, err)
		}

		output = domain.MessageGetOutput{
			Message:           found,
			Deliveries:        deliveries,
			DeliveriesHasMore: hasMore,
		}
		return nil
	})
	if err != nil {
		return domain.MessageGetOutput{}, err
	}
	return output, nil
}

// MessageList queries head messages projected with live entity triage/read state and stable
// (received_at DESC, id DESC) keyset pagination. Only head messages (m.id = e.head_message_id)
// are returned so multi-observation entities never stack duplicates in transitional legacy views.
func (s *SQLiteStore) MessageList(
	ctx context.Context,
	input domain.MessageListInput,
) (domain.MessageListOutput, error) {
	validated, err := domain.ValidateMessageListInput(input)
	if err != nil {
		return domain.MessageListOutput{}, err
	}

	conditions := []string{"m.id = e.head_message_id"}
	var args []any

	if validated.SourceID != nil {
		conditions = append(conditions, "m.source_id = ?")
		args = append(args, *validated.SourceID)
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
	if validated.ReceivedAfterUTC != nil {
		conditions = append(conditions, "m.received_at >= ?")
		args = append(args, *validated.ReceivedAfterUTC)
	}
	if validated.ReceivedBeforeUTC != nil {
		conditions = append(conditions, "m.received_at <= ?")
		args = append(args, *validated.ReceivedBeforeUTC)
	}
	if validated.Cursor != nil {
		conditions = append(conditions, "(m.received_at < ? OR (m.received_at = ? AND m.id < ?))")
		args = append(args, validated.CursorTSUTC, validated.CursorTSUTC, validated.Cursor.ID)
	}

	whereClause := " WHERE " + strings.Join(conditions, " AND ")
	query := "SELECT " + projectedMessageSelectColumns +
		" FROM messages m JOIN entities e ON e.id = m.entity_id" +
		whereClause +
		" ORDER BY m.received_at DESC, m.id DESC LIMIT ?"
	args = append(args, validated.Limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return domain.MessageListOutput{}, fmt.Errorf("list messages: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	messages := make([]domain.Message, 0, validated.Limit)
	hasMore := false
	for rows.Next() {
		msg, err := scanProjectedMessage(rows)
		if err != nil {
			return domain.MessageListOutput{}, fmt.Errorf("scan message row: %w", err)
		}
		if len(messages) == validated.Limit {
			hasMore = true
			break
		}
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		return domain.MessageListOutput{}, fmt.Errorf("iterate message rows: %w", err)
	}

	var nextCursor *string
	if hasMore && len(messages) > 0 {
		last := messages[len(messages)-1]
		encoded := domain.EncodeKeysetCursor(domain.CursorKindMessage, last.ReceivedAt, last.ID)
		nextCursor = &encoded
	}

	return domain.MessageListOutput{
		Messages:   messages,
		NextCursor: nextCursor,
	}, nil
}

// MessageSetRead delegates directly to EntitySetRead via messages.entity_id and NEVER writes
// deprecated read columns on messages.
func (s *SQLiteStore) MessageSetRead(
	ctx context.Context,
	input domain.MessageSetReadInput,
) (domain.Message, error) {
	if err := domain.ValidateMessageSetReadInput(input); err != nil {
		return domain.Message{}, err
	}

	var result domain.Message
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		var entityID sql.NullString
		err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT entity_id FROM messages WHERE id = ?",
			input.MessageID,
		).Scan(&entityID)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", input.MessageID))
		}
		if err != nil {
			return fmt.Errorf("lookup entity_id for message %q: %w", input.MessageID, err)
		}
		if !entityID.Valid || entityID.String == "" {
			return fmt.Errorf("message %q missing entity_id", input.MessageID)
		}

		if _, _, err := s.entitySetReadTx(ctx, wtx, entityID.String, input.Read); err != nil {
			return err
		}

		projected, err := scanProjectedMessage(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+projectedMessageSelectColumns+
					" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.id = ?",
				input.MessageID,
			),
		)
		if err != nil {
			return fmt.Errorf("reload projected message %q: %w", input.MessageID, err)
		}
		result = projected
		return nil
	})
	if err != nil {
		return domain.Message{}, err
	}
	return result, nil
}

// MessageTriage delegates directly to EntityTriage via messages.entity_id and NEVER writes
// deprecated triage columns on messages. On conflict/human protection, both CurrentEntity and
// projected Current message snapshots are populated for transitional callers.
func (s *SQLiteStore) MessageTriage(
	ctx context.Context,
	input domain.MessageTriageInput,
) (domain.Message, error) {
	validated, err := domain.ValidateMessageTriageInput(input)
	if err != nil {
		return domain.Message{}, err
	}

	var result domain.Message
	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		var entityID sql.NullString
		err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT entity_id FROM messages WHERE id = ?",
			validated.MessageID,
		).Scan(&entityID)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", validated.MessageID))
		}
		if err != nil {
			return fmt.Errorf("lookup entity_id for message %q: %w", validated.MessageID, err)
		}
		if !entityID.Valid || entityID.String == "" {
			return fmt.Errorf("message %q missing entity_id", validated.MessageID)
		}

		entIn := domain.ValidatedEntityTriageInput{
			EntityID:         entityID.String,
			TriageStatus:     validated.TriageStatus,
			Actor:            validated.Actor,
			ExpectedRevision: validated.ExpectedRevision,
			Summary:          validated.Summary,
			Labels:           validated.Labels,
			ExplicitStatus:   validated.ExplicitStatus,
		}
		if _, _, triageErr := s.entityTriageTx(ctx, wtx, entIn); triageErr != nil {
			var domErr *domain.Error
			if errors.As(triageErr, &domErr) && domErr.CurrentEntity != nil {
				projected, projErr := scanProjectedMessage(
					wtx.conn.QueryRowContext(
						ctx,
						"SELECT "+projectedMessageSelectColumns+
							" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.id = ?",
						validated.MessageID,
					),
				)
				if projErr == nil {
					snap := projected.Clone()
					domErr.Current = &snap
				}
			}
			return triageErr
		}

		projected, err := scanProjectedMessage(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+projectedMessageSelectColumns+
					" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.id = ?",
				validated.MessageID,
			),
		)
		if err != nil {
			return fmt.Errorf("reload projected message %q: %w", validated.MessageID, err)
		}
		result = projected
		return nil
	})
	if err != nil {
		return domain.Message{}, err
	}
	return result, nil
}

func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
