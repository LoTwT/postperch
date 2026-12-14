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

const messageSelectColumns = `
	id, source_id, external_id, kind, title, content, content_type,
	received_at, occurred_at, original_url, metadata_json,
	read_status, read_at, triage_status, labels_json,
	summary, triaged_by, triaged_at, triage_revision
`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMessage(scanner rowScanner) (domain.Message, error) {
	var (
		msg          domain.Message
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
		&msg.SourceID,
		&msg.ExternalID,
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

// MessageCreate inserts a new message or deduplicates directly on (source_id, external_id)
// without comparing payload content, emitting message.received only on first insert.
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
		existing, err := scanMessage(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+messageSelectColumns+" FROM messages WHERE source_id = ? AND external_id = ?",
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

		id := s.idGen.NextID()
		receivedAt := domain.FormatUTC(s.clock.Now())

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
				id, source_id, external_id, kind, title, content, content_type,
				received_at, occurred_at, original_url, metadata_json,
				read_status, read_at, triage_status, labels_json,
				summary, triaged_by, triaged_at, triage_revision
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'unread', NULL, 'untriaged', '[]', NULL, NULL, NULL, 0)`,
			id,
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

		msg := domain.Message{
			ID:             id,
			SourceID:       input.SourceID,
			ExternalID:     input.ExternalID,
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

// MessageGet fetches a single message directly by primary key ID together with its associated
// deliveries (ordered by created_at ASC, id ASC) inside a serialized BEGIN IMMEDIATE transaction,
// lazily settling any expired claimed deliveries for that message first.
func (s *SQLiteStore) MessageGet(ctx context.Context, messageID string) (domain.MessageGetOutput, error) {
	if strings.TrimSpace(messageID) == "" {
		return domain.MessageGetOutput{}, domain.InvalidArgument("message_id must be a non-empty string")
	}

	var output domain.MessageGetOutput
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		found, err := scanMessage(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+messageSelectColumns+" FROM messages WHERE id = ?",
				messageID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", messageID))
		}
		if err != nil {
			return fmt.Errorf("query message %q: %w", messageID, err)
		}

		// Lazily settle any expired claimed deliveries associated with this message.
		if _, _, err := s.settleClaimedDeliveriesTx(
			ctx,
			wtx,
			"SELECT "+deliverySelectColumns+" FROM deliveries WHERE message_id = ? AND status = 'claimed'",
			[]any{messageID},
			s.clock.Now(),
		); err != nil {
			return err
		}

		rows, err := wtx.conn.QueryContext(
			ctx,
			"SELECT "+deliverySelectColumns+" FROM deliveries WHERE message_id = ? ORDER BY created_at ASC, id ASC",
			messageID,
		)
		if err != nil {
			return fmt.Errorf("query deliveries for message %q: %w", messageID, err)
		}
		defer func() {
			_ = rows.Close()
		}()

		deliveries := []domain.Delivery{}
		for rows.Next() {
			del, err := scanDelivery(rows)
			if err != nil {
				return fmt.Errorf("scan delivery for message %q: %w", messageID, err)
			}
			deliveries = append(deliveries, del)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate deliveries for message %q: %w", messageID, err)
		}

		output = domain.MessageGetOutput{
			Message:    found,
			Deliveries: deliveries,
		}
		return nil
	})
	if err != nil {
		return domain.MessageGetOutput{}, err
	}
	return output, nil
}

// MessageList queries messages with filters and stable (received_at DESC, id DESC) keyset pagination.
func (s *SQLiteStore) MessageList(
	ctx context.Context,
	input domain.MessageListInput,
) (domain.MessageListOutput, error) {
	validated, err := domain.ValidateMessageListInput(input)
	if err != nil {
		return domain.MessageListOutput{}, err
	}

	var conditions []string
	var args []any

	if validated.SourceID != nil {
		conditions = append(conditions, "source_id = ?")
		args = append(args, *validated.SourceID)
	}
	if validated.Kind != nil {
		conditions = append(conditions, "kind = ?")
		args = append(args, *validated.Kind)
	}
	if validated.ReadStatus != nil {
		conditions = append(conditions, "read_status = ?")
		args = append(args, string(*validated.ReadStatus))
	}
	if validated.TriageStatus != nil {
		conditions = append(conditions, "triage_status = ?")
		args = append(args, string(*validated.TriageStatus))
	}
	if validated.TriagedBy != nil {
		conditions = append(conditions, "triaged_by = ?")
		args = append(args, string(*validated.TriagedBy))
	}
	if validated.Label != nil {
		conditions = append(
			conditions,
			"EXISTS (SELECT 1 FROM json_each(messages.labels_json) WHERE json_each.value = ?)",
		)
		args = append(args, *validated.Label)
	}
	if validated.ReceivedAfterUTC != nil {
		conditions = append(conditions, "received_at >= ?")
		args = append(args, *validated.ReceivedAfterUTC)
	}
	if validated.ReceivedBeforeUTC != nil {
		conditions = append(conditions, "received_at <= ?")
		args = append(args, *validated.ReceivedBeforeUTC)
	}
	if validated.Cursor != nil {
		conditions = append(conditions, "(received_at < ? OR (received_at = ? AND id < ?))")
		args = append(args, validated.CursorTSUTC, validated.CursorTSUTC, validated.Cursor.ID)
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = " WHERE " + strings.Join(conditions, " AND ")
	}
	query := "SELECT " + messageSelectColumns + " FROM messages" + whereClause +
		" ORDER BY received_at DESC, id DESC LIMIT ?"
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
		msg, err := scanMessage(rows)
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

// MessageSetRead toggles read/unread status, remaining a zero-event no-op when status is unchanged.
func (s *SQLiteStore) MessageSetRead(
	ctx context.Context,
	input domain.MessageSetReadInput,
) (domain.Message, error) {
	if err := domain.ValidateMessageSetReadInput(input); err != nil {
		return domain.Message{}, err
	}

	var result domain.Message
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		current, err := scanMessage(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+messageSelectColumns+" FROM messages WHERE id = ?",
				input.MessageID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", input.MessageID))
		}
		if err != nil {
			return fmt.Errorf("query message %q: %w", input.MessageID, err)
		}

		targetStatus := domain.ReadStatusUnread
		if input.Read {
			targetStatus = domain.ReadStatusRead
		}
		if current.ReadStatus == targetStatus {
			result = current
			return nil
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
			"UPDATE messages SET read_status = ?, read_at = ? WHERE id = ?",
			string(targetStatus),
			nextReadAt,
			current.ID,
		); err != nil {
			return fmt.Errorf("update message read status: %w", err)
		}

		updated := current.Clone()
		updated.ReadStatus = targetStatus
		updated.ReadAt = readAtPtr

		ev, err := domain.NewMessageReadChangedEvent(updated, nowISO)
		if err != nil {
			return fmt.Errorf("build message.read_changed event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, ev); err != nil {
			return err
		}

		result = updated
		return nil
	})
	if err != nil {
		return domain.Message{}, err
	}
	return result, nil
}

// MessageTriage atomically enforces:
//  1. Human triage protection (before revision CAS)
//  2. Optimistic concurrency control on triage_revision (returning latest Message on conflict)
//  3. Tri-state FieldPatch updates for summary and lossless labels
//  4. Zero-event idempotent no-op when effective state is unchanged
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
		current, err := scanMessage(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+messageSelectColumns+" FROM messages WHERE id = ?",
				validated.MessageID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("message %q not found", validated.MessageID))
		}
		if err != nil {
			return fmt.Errorf("query message %q: %w", validated.MessageID, err)
		}

		// 1. Human triage protection runs BEFORE revision CAS.
		if current.TriagedBy != nil &&
			*current.TriagedBy == domain.TriageActorHuman &&
			current.TriageStatus != domain.TriageStatusUntriaged &&
			validated.Actor == domain.TriageActorAgent {
			return domain.HumanTriageProtected(
				fmt.Sprintf("message %q was already triaged by human", current.ID),
				&current,
			)
		}

		// 2. Optimistic lock CAS on triage_revision.
		if validated.ExpectedRevision != current.TriageRevision {
			return domain.TriageConflict(
				fmt.Sprintf(
					"message %q triage_revision mismatch: expected %d, actual %d",
					current.ID,
					validated.ExpectedRevision,
					current.TriageRevision,
				),
				current,
			)
		}

		// 3. Apply tri-state FieldPatch updates.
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

		// 4. Idempotent no-op: do not bump triage_revision, refresh triaged_at, or emit events.
		if current.TriageStatus == validated.TriageStatus &&
			current.TriagedBy != nil &&
			*current.TriagedBy == validated.Actor &&
			equalStringPtr(current.Summary, nextSummary) &&
			slices.Equal(current.Labels, nextLabels) {
			result = current
			return nil
		}

		labelsJSON, err := json.Marshal(nextLabels)
		if err != nil {
			return fmt.Errorf("marshal triage labels: %w", err)
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		nextRevision := current.TriageRevision + 1

		var summaryArg any
		if nextSummary != nil {
			summaryArg = *nextSummary
		}

		res, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE messages
			 SET triage_status = ?,
			     labels_json = ?,
			     summary = ?,
			     triaged_by = ?,
			     triaged_at = ?,
			     triage_revision = ?
			 WHERE id = ? AND triage_revision = ?`,
			string(validated.TriageStatus),
			string(labelsJSON),
			summaryArg,
			string(validated.Actor),
			nowISO,
			nextRevision,
			current.ID,
			current.TriageRevision,
		)
		if err != nil {
			return fmt.Errorf("update message triage: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("check triage update rows affected: %w", err)
		}
		if affected != 1 {
			return domain.TriageConflict(
				fmt.Sprintf("message %q triage_revision changed concurrently", current.ID),
				current,
			)
		}

		updated := current.Clone()
		updated.TriageStatus = validated.TriageStatus
		updated.Labels = nextLabels
		updated.Summary = nextSummary
		actor := validated.Actor
		updated.TriagedBy = &actor
		triagedAt := nowISO
		updated.TriagedAt = &triagedAt
		updated.TriageRevision = nextRevision

		ev, err := domain.NewMessageTriagedEvent(updated, nowISO)
		if err != nil {
			return fmt.Errorf("build message.triaged event: %w", err)
		}
		if _, err := wtx.appendEvent(ctx, ev); err != nil {
			return err
		}

		result = updated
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
