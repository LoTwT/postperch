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
		var (
			latestSeq        int64
			globalPrunedSeq  int64
			prunedThroughSeq int64
			gapDetected      bool
			err              error
		)
		hasExcluded := len(validated.ExcludeSourceIDs) > 0
		if hasExcluded {
			latestSeq, err = readSnapshotVisibleLatestEventsSeq(ctx, conn, validated.ExcludeSourceIDs)
			if err != nil {
				return err
			}
		} else {
			latestSeq, err = readSnapshotLatestEventsSeq(ctx, conn)
			if err != nil {
				return err
			}
		}
		globalPrunedSeq, err = readSnapshotEventsPrunedThroughSeq(ctx, conn)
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
		if hasExcluded {
			placeholders := make([]string, len(validated.ExcludeSourceIDs))
			for i, srcID := range validated.ExcludeSourceIDs {
				placeholders[i] = "?"
				args = append(args, srcID)
			}
			conditions = append(conditions, "(source_id IS NULL OR source_id NOT IN ("+strings.Join(placeholders, ", ")+"))")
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

		if hasExcluded {
			if latestSeq > 0 {
				prunedThroughSeq = min(globalPrunedSeq, latestSeq)
				gapDetected = validated.AfterSeq > 0 && validated.AfterSeq < prunedThroughSeq
			} else {
				// Complete 3-branch visible_latest_seq == 0 semantics (desktop.md §5.4):
				// - after_seq == 0 -> pruned=0, gap=false
				// - 0 < after_seq < globalPrunedSeq -> pruned=globalPrunedSeq, gap=true
				// - after_seq > 0 && after_seq >= globalPrunedSeq -> pruned=0, gap=false
				if validated.AfterSeq > 0 && validated.AfterSeq < globalPrunedSeq {
					prunedThroughSeq = globalPrunedSeq
					gapDetected = true
				} else {
					prunedThroughSeq = 0
					gapDetected = false
				}
			}
		} else {
			prunedThroughSeq = globalPrunedSeq
			gapDetected = validated.AfterSeq > 0 && validated.AfterSeq < prunedThroughSeq
		}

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

func readSnapshotVisibleLatestEventsSeq(ctx context.Context, conn *sql.Conn, excludedSourceIDs []string) (int64, error) {
	placeholders := make([]string, len(excludedSourceIDs))
	args := make([]any, len(excludedSourceIDs))
	for i, srcID := range excludedSourceIDs {
		placeholders[i] = "?"
		args[i] = srcID
	}
	query := "SELECT COALESCE(MAX(seq), 0) FROM events WHERE (source_id IS NULL OR source_id NOT IN (" +
		strings.Join(placeholders, ", ") + "))"
	var maxSeq int64
	if err := conn.QueryRowContext(ctx, query, args...).Scan(&maxSeq); err != nil {
		return 0, fmt.Errorf("read visible max event seq in snapshot: %w", err)
	}
	return maxSeq, nil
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

// GetMCPVisibleResourceWatermark returns the latest visible event sequence number for an
// external MCP resource URI (postperch://events or postperch://inbox) inside a single read-only
// snapshot transaction. When mcp_excluded_source_keys is empty it takes the resource_watermarks
// fast path; otherwise it computes COALESCE(MAX(seq), 0) over non-excluded sources (and, for
// postperch://inbox, restricted to domain.InboxEventTypes()).
func (s *SQLiteStore) GetMCPVisibleResourceWatermark(ctx context.Context, resourceKey string) (int64, error) {
	if resourceKey != domain.ResourceURIEvents && resourceKey != domain.ResourceURIInbox {
		return 0, domain.InvalidArgument(fmt.Sprintf("unsupported MCP resource_key %q", resourceKey))
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var latestSeq int64
	err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		excluded, err := readMCPExcludedSourceKeysTx(ctx, conn)
		if err != nil {
			return err
		}
		if len(excluded) == 0 {
			var watermark int64
			err := conn.QueryRowContext(
				ctx,
				"SELECT latest_seq FROM resource_watermarks WHERE resource_key = ?",
				resourceKey,
			).Scan(&watermark)
			if errors.Is(err, sql.ErrNoRows) {
				latestSeq = 0
				return nil
			}
			if err != nil {
				return fmt.Errorf("read resource watermark %q: %w", resourceKey, err)
			}
			latestSeq = watermark
			return nil
		}

		if resourceKey == domain.ResourceURIEvents {
			seq, err := readSnapshotVisibleLatestEventsSeq(ctx, conn, excluded)
			if err != nil {
				return err
			}
			latestSeq = seq
			return nil
		}

		inboxTypes := domain.InboxEventTypes()
		srcPlaceholders := make([]string, len(excluded))
		args := make([]any, 0, len(excluded)+len(inboxTypes))
		for i, srcID := range excluded {
			srcPlaceholders[i] = "?"
			args = append(args, srcID)
		}
		typePlaceholders := make([]string, len(inboxTypes))
		for i, evType := range inboxTypes {
			typePlaceholders[i] = "?"
			args = append(args, string(evType))
		}
		query := "SELECT COALESCE(MAX(seq), 0) FROM events WHERE (source_id IS NULL OR source_id NOT IN (" +
			strings.Join(srcPlaceholders, ", ") + ")) AND type IN (" +
			strings.Join(typePlaceholders, ", ") + ")"
		if err := conn.QueryRowContext(ctx, query, args...).Scan(&latestSeq); err != nil {
			return fmt.Errorf("read visible max inbox event seq in snapshot: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return latestSeq, nil
}
