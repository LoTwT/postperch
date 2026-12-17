package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func scanEvent(scanner rowScanner) (domain.DomainEvent, error) {
	var (
		ev          domain.DomainEvent
		evType      string
		targetID    sql.NullString
		payloadJSON string
	)
	if err := scanner.Scan(
		&ev.Seq,
		&evType,
		&ev.RecordedAt,
		&ev.EntityID,
		&ev.SourceID,
		&targetID,
		&payloadJSON,
	); err != nil {
		return domain.DomainEvent{}, err
	}
	ev.Type = domain.EventType(evType)
	ev.TargetID = scanNullableString(targetID)
	ev.Payload = json.RawMessage(payloadJSON)
	return ev, nil
}

// EventList queries outbox events inside a single BEGIN read-only snapshot transaction so the
// returned event page and latest_seq reflect the exact same database snapshot.
func (s *SQLiteStore) EventList(
	ctx context.Context,
	input domain.EventListInput,
) (domain.EventListOutput, error) {
	validated, err := domain.ValidateEventListInput(input)
	if err != nil {
		return domain.EventListOutput{}, err
	}

	var output domain.EventListOutput
	err = s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		latestSeq, err := readSnapshotLatestEventsSeq(ctx, conn)
		if err != nil {
			return err
		}
		prunedThroughSeq, err := readSnapshotEventsPrunedThroughSeq(ctx, conn)
		if err != nil {
			return err
		}

		if s.beforeEventListQueryHook != nil {
			s.beforeEventListQueryHook()
		}

		conditions := []string{"seq > ?"}
		args := []any{validated.AfterSeq}

		if len(validated.Types) > 0 {
			placeholders := make([]string, len(validated.Types))
			for i, evType := range validated.Types {
				placeholders[i] = "?"
				args = append(args, string(evType))
			}
			conditions = append(conditions, "type IN ("+strings.Join(placeholders, ", ")+")")
		}
		if validated.SourceID != nil {
			conditions = append(conditions, "source_id = ?")
			args = append(args, *validated.SourceID)
		}
		if validated.TargetID != nil {
			conditions = append(conditions, "target_id = ?")
			args = append(args, *validated.TargetID)
		}

		query := "SELECT seq, type, recorded_at, entity_id, source_id, target_id, payload_json FROM events WHERE " +
			strings.Join(conditions, " AND ") + " ORDER BY seq ASC LIMIT ?"
		args = append(args, validated.Limit+1)

		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("list events: %w", err)
		}
		defer func() {
			_ = rows.Close()
		}()

		events := make([]domain.DomainEvent, 0, validated.Limit)
		hasMore := false
		for rows.Next() {
			ev, err := scanEvent(rows)
			if err != nil {
				return fmt.Errorf("scan event row: %w", err)
			}
			if len(events) == validated.Limit {
				hasMore = true
				break
			}
			events = append(events, ev)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate event rows: %w", err)
		}

		var nextAfterSeq int64
		if hasMore && len(events) > 0 {
			nextAfterSeq = events[len(events)-1].Seq
		} else {
			nextAfterSeq = max(validated.AfterSeq, latestSeq)
		}

		gapDetected := validated.AfterSeq > 0 && validated.AfterSeq < prunedThroughSeq

		output = domain.EventListOutput{
			Events:           events,
			NextAfterSeq:     nextAfterSeq,
			HasMore:          hasMore,
			LatestSeq:        latestSeq,
			PrunedThroughSeq: prunedThroughSeq,
			GapDetected:      gapDetected,
		}
		return nil
	})
	if err != nil {
		return domain.EventListOutput{}, err
	}
	return output, nil
}

func readSnapshotLatestEventsSeq(ctx context.Context, conn *sql.Conn) (int64, error) {
	var watermark int64
	err := conn.QueryRowContext(
		ctx,
		"SELECT latest_seq FROM resource_watermarks WHERE resource_key = ?",
		domain.ResourceURIEvents,
	).Scan(&watermark)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read events watermark in snapshot: %w", err)
	}

	var maxSeq int64
	if err := conn.QueryRowContext(
		ctx,
		"SELECT COALESCE(MAX(seq), 0) FROM events",
	).Scan(&maxSeq); err != nil {
		return 0, fmt.Errorf("read max event seq in snapshot: %w", err)
	}
	return max(watermark, maxSeq), nil
}

func readSnapshotEventsPrunedThroughSeq(ctx context.Context, conn *sql.Conn) (int64, error) {
	var raw string
	err := conn.QueryRowContext(
		ctx,
		"SELECT value FROM app_settings WHERE key = ?",
		domain.SettingKeyEventsPrunedThroughSeq,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read events_pruned_through_seq in snapshot: %w", err)
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || parsed < 0 {
		return 0, nil
	}
	return parsed, nil
}

// GetResourceWatermark returns the persisted monotonic high-water mark for resourceKey
// directly from resource_watermarks (never COUNT(*) or bare MAX(seq)).
func (s *SQLiteStore) GetResourceWatermark(ctx context.Context, resourceKey string) (int64, error) {
	if strings.TrimSpace(resourceKey) == "" {
		return 0, domain.InvalidArgument("resource_key must be a non-empty string")
	}

	var latestSeq int64
	err := s.db.QueryRowContext(
		ctx,
		"SELECT latest_seq FROM resource_watermarks WHERE resource_key = ?",
		resourceKey,
	).Scan(&latestSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read resource watermark %q: %w", resourceKey, err)
	}
	return latestSeq, nil
}
