package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

const (
	DefaultRetentionEntityBatchLimit  = 200
	DefaultRetentionMessageBatchLimit = 1000
	DefaultRetentionEventBatchLimit   = 500
)

// RetentionEntityBatchResult reports the counts deleted by a single entity pruning micro-batch.
type RetentionEntityBatchResult struct {
	EntitiesDeleted   int64
	MessagesDeleted   int64
	DeliveriesDeleted int64
}

// RetentionEventBatchResult reports the counts deleted and new monotonic pruned_through_seq
// from a single event prefix pruning micro-batch.
type RetentionEventBatchResult struct {
	EventsDeleted    int64
	PrunedThroughSeq int64
}

// GetRetentionSettings reads persisted retention_settings from app_settings,
// falling back to domain.DefaultRetentionSettings() if unset or malformed.
func (s *SQLiteStore) GetRetentionSettings(ctx context.Context) (domain.RetentionSettings, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	defaults := domain.DefaultRetentionSettings()
	var raw string
	err := s.db.QueryRowContext(
		ctx,
		"SELECT value FROM app_settings WHERE key = ?",
		domain.SettingKeyRetentionSettings,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return defaults, nil
	}
	if err != nil {
		return defaults, fmt.Errorf("read retention_settings: %w", err)
	}

	parsed := defaults
	if unmarshalErr := json.Unmarshal([]byte(raw), &parsed); unmarshalErr != nil {
		return defaults, nil
	}
	validated, valErr := domain.ValidateRetentionSettings(parsed)
	if valErr != nil {
		return defaults, nil
	}
	return validated, nil
}

// SetRetentionSettings validates and atomically persists retention_settings in app_settings.
func (s *SQLiteStore) SetRetentionSettings(
	ctx context.Context,
	in domain.RetentionSettings,
) (domain.RetentionSettings, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	validated, err := domain.ValidateRetentionSettings(in)
	if err != nil {
		return domain.RetentionSettings{}, err
	}
	encoded, err := json.Marshal(validated)
	if err != nil {
		return domain.RetentionSettings{}, fmt.Errorf("marshal retention_settings: %w", err)
	}

	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		nowISO := domain.FormatUTC(s.clock.Now())
		_, execErr := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO app_settings (key, value, updated_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET
			   value = excluded.value,
			   updated_at = excluded.updated_at`,
			domain.SettingKeyRetentionSettings,
			string(encoded),
			nowISO,
		)
		if execErr != nil {
			return fmt.Errorf("upsert retention_settings: %w", execErr)
		}
		return nil
	})
	if err != nil {
		return domain.RetentionSettings{}, err
	}
	return validated, nil
}

// GetEventsPrunedThroughSeq returns the persisted monotonic event prune watermark (0 if never pruned).
func (s *SQLiteStore) GetEventsPrunedThroughSeq(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var seq int64
	err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		v, err := readSnapshotEventsPrunedThroughSeq(ctx, conn)
		if err != nil {
			return err
		}
		seq = v
		return nil
	})
	if err != nil {
		return 0, err
	}
	return seq, nil
}

// PruneExpiredEntitiesBatch executes one foreign-key-safe BEGIN IMMEDIATE micro-batch deleting
// expired archived/dismissed entities and their associated messages/FTS/terminal deliveries
// without EVER disabling PRAGMA foreign_keys. Never deletes sources or used_instance_ids, and
// never emits synthetic domain events.
func (s *SQLiteStore) PruneExpiredEntitiesBatch(
	ctx context.Context,
	cutoffISO string,
	maxEntities int,
	maxMessages int,
) (RetentionEntityBatchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cutoffTime, err := domain.ParseUTC(cutoffISO)
	if err != nil {
		return RetentionEntityBatchResult{}, domain.InvalidArgument(fmt.Sprintf("invalid cutoff timestamp %q: %v", cutoffISO, err))
	}
	cutoffISO = domain.FormatUTC(cutoffTime)
	if maxEntities <= 0 {
		maxEntities = DefaultRetentionEntityBatchLimit
	}
	if maxMessages <= 0 {
		maxMessages = DefaultRetentionMessageBatchLimit
	}

	var result RetentionEntityBatchResult
	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		// Step 1: Re-verify eligibility inside the BEGIN IMMEDIATE write transaction:
		//   - triage_status IN ('archived', 'dismissed')
		//   - all three timestamps older than cutoff (last_activity_at, updated_at, triaged_at if non-null)
		//   - zero pending_dispatches rows across all messages of the entity
		//   - zero non-terminal deliveries (strict terminal allowlist: delivered, failed)
		type candidateEntity struct {
			id            string
			headMessageID string
		}
		candRows, err := wtx.conn.QueryContext(
			ctx,
			`SELECT e.id, e.head_message_id
			 FROM entities e
			 WHERE e.triage_status IN ('archived', 'dismissed')
			   AND e.last_activity_at < ?
			   AND e.updated_at < ?
			   AND (e.triaged_at IS NULL OR e.triaged_at < ?)
			   AND NOT EXISTS (
			     SELECT 1 FROM messages m
			     JOIN pending_dispatches pd ON pd.message_id = m.id
			     WHERE m.entity_id = e.id
			   )
			   AND NOT EXISTS (
			     SELECT 1 FROM messages m
			     JOIN deliveries d ON d.message_id = m.id
			     WHERE m.entity_id = e.id
			       AND d.status NOT IN ('delivered', 'failed')
			   )
			 ORDER BY e.last_activity_at ASC, e.id ASC
			 LIMIT ?`,
			cutoffISO,
			cutoffISO,
			cutoffISO,
			maxEntities,
		)
		if err != nil {
			return fmt.Errorf("retention query candidate entities: %w", err)
		}
		var candidates []candidateEntity
		for candRows.Next() {
			var c candidateEntity
			if err := candRows.Scan(&c.id, &c.headMessageID); err != nil {
				_ = candRows.Close()
				return fmt.Errorf("retention scan candidate entity: %w", err)
			}
			candidates = append(candidates, c)
		}
		if err := candRows.Err(); err != nil {
			_ = candRows.Close()
			return fmt.Errorf("retention iterate candidate entities: %w", err)
		}
		if err := candRows.Close(); err != nil {
			return fmt.Errorf("retention close candidate entities: %w", err)
		}
		if len(candidates) == 0 {
			return nil
		}

		// Step 2: Strictly enforce the per-micro-batch maxMessages budget without ever building
		// unbounded SQL IN (...) parameter lists. If the first eligible entity has more than
		// maxMessages observations, trim only up to maxMessages non-head historical observations
		// in this micro-batch (keeping head_message_id, foreign keys, and FTS5 completely valid)
		// until its remaining observations fit within maxMessages on a subsequent micro-batch.
		entityIDs := make([]string, 0, len(candidates))
		messageIDs := make([]string, 0, min(maxMessages, len(candidates)*4))
		for _, cand := range candidates {
			var msgCount int
			if err := wtx.conn.QueryRowContext(
				ctx,
				"SELECT COUNT(*) FROM messages WHERE entity_id = ?",
				cand.id,
			).Scan(&msgCount); err != nil {
				return fmt.Errorf("retention count messages for entity %q: %w", cand.id, err)
			}

			if msgCount > maxMessages {
				if len(entityIDs) > 0 {
					// Already have eligible whole entities within budget; handle oversized entity next batch.
					break
				}
				// Trim up to maxMessages non-head historical messages from this oversized entity.
				nonHeadRows, err := wtx.conn.QueryContext(
					ctx,
					`SELECT id FROM messages
					 WHERE entity_id = ? AND id != ?
					 ORDER BY observation_seq ASC, id ASC
					 LIMIT ?`,
					cand.id,
					cand.headMessageID,
					maxMessages,
				)
				if err != nil {
					return fmt.Errorf("retention query non-head history for oversized entity %q: %w", cand.id, err)
				}
				trimIDs := make([]string, 0, maxMessages)
				for nonHeadRows.Next() {
					var mid string
					if err := nonHeadRows.Scan(&mid); err != nil {
						_ = nonHeadRows.Close()
						return fmt.Errorf("retention scan non-head message for entity %q: %w", cand.id, err)
					}
					trimIDs = append(trimIDs, mid)
				}
				if err := nonHeadRows.Err(); err != nil {
					_ = nonHeadRows.Close()
					return fmt.Errorf("retention iterate non-head messages for entity %q: %w", cand.id, err)
				}
				if err := nonHeadRows.Close(); err != nil {
					return fmt.Errorf("retention close non-head messages for entity %q: %w", cand.id, err)
				}
				if len(trimIDs) == 0 {
					return nil
				}

				if err := s.runRetentionStepHook("delete_deliveries"); err != nil {
					return err
				}
				deliveriesDeleted, err := deleteTerminalDeliveriesChunkedTx(ctx, wtx.conn, trimIDs)
				if err != nil {
					return fmt.Errorf("retention delete terminal deliveries for oversized entity %q: %w", cand.id, err)
				}

				if err := s.runRetentionStepHook("delete_messages"); err != nil {
					return err
				}
				messagesDeleted, err := deleteMessagesChunkedTx(ctx, wtx.conn, trimIDs)
				if err != nil {
					return fmt.Errorf("retention delete non-head messages for oversized entity %q: %w", cand.id, err)
				}

				result = RetentionEntityBatchResult{
					EntitiesDeleted:   0,
					MessagesDeleted:   messagesDeleted,
					DeliveriesDeleted: deliveriesDeleted,
				}
				return nil
			}

			if len(messageIDs)+msgCount > maxMessages {
				break
			}

			mRows, err := wtx.conn.QueryContext(
				ctx,
				"SELECT id FROM messages WHERE entity_id = ?",
				cand.id,
			)
			if err != nil {
				return fmt.Errorf("retention query messages for entity %q: %w", cand.id, err)
			}
			for mRows.Next() {
				var mid string
				if err := mRows.Scan(&mid); err != nil {
					_ = mRows.Close()
					return fmt.Errorf("retention scan message id for entity %q: %w", cand.id, err)
				}
				messageIDs = append(messageIDs, mid)
			}
			if err := mRows.Err(); err != nil {
				_ = mRows.Close()
				return fmt.Errorf("retention iterate messages for entity %q: %w", cand.id, err)
			}
			if err := mRows.Close(); err != nil {
				return fmt.Errorf("retention close messages for entity %q: %w", cand.id, err)
			}
			entityIDs = append(entityIDs, cand.id)
		}
		if len(entityIDs) == 0 {
			return nil
		}

		// Step 3: Remove FTS5 index and doc mapping rows (chunked <= 500 vars).
		if err := s.runRetentionStepHook("delete_search_index"); err != nil {
			return err
		}
		if err := deleteEntitySearchIndexBatchTx(ctx, wtx.conn, entityIDs); err != nil {
			return fmt.Errorf("retention delete entity search index: %w", err)
		}

		// Step 4: Remove terminal deliveries attached to messageIDs (chunked <= 500 vars).
		var deliveriesDeleted int64
		if len(messageIDs) > 0 {
			if err := s.runRetentionStepHook("delete_deliveries"); err != nil {
				return err
			}
			deliveriesDeleted, err = deleteTerminalDeliveriesChunkedTx(ctx, wtx.conn, messageIDs)
			if err != nil {
				return fmt.Errorf("retention delete terminal deliveries: %w", err)
			}

			// Step 5: Break the cyclic FK messages.entity_id -> entities.id safely (chunked <= 500 vars).
			if err := s.runRetentionStepHook("detach_messages"); err != nil {
				return err
			}
			for start := 0; start < len(entityIDs); start += maxSQLiteInChunkSize {
				end := min(start+maxSQLiteInChunkSize, len(entityIDs))
				entPlaceholders, entArgs := buildInPlaceholders(entityIDs[start:end])
				if _, err := wtx.conn.ExecContext(
					ctx,
					"UPDATE messages SET entity_id = NULL WHERE entity_id IN ("+entPlaceholders+")",
					entArgs...,
				); err != nil {
					return fmt.Errorf("retention detach messages.entity_id: %w", err)
				}
			}
		}

		// Step 6: Delete entities (messages.entity_id is now NULL, entity_search_docs already gone).
		if err := s.runRetentionStepHook("delete_entities"); err != nil {
			return err
		}
		var entitiesDeleted int64
		for start := 0; start < len(entityIDs); start += maxSQLiteInChunkSize {
			end := min(start+maxSQLiteInChunkSize, len(entityIDs))
			entPlaceholders, entArgs := buildInPlaceholders(entityIDs[start:end])
			entRes, err := wtx.conn.ExecContext(
				ctx,
				"DELETE FROM entities WHERE id IN ("+entPlaceholders+")",
				entArgs...,
			)
			if err != nil {
				return fmt.Errorf("retention delete entities: %w", err)
			}
			if n, nErr := entRes.RowsAffected(); nErr == nil {
				entitiesDeleted += n
			}
		}

		// Step 7: Delete all associated messages (chunked <= 500 vars; zero entity_id IS NULL rows remain).
		var messagesDeleted int64
		if len(messageIDs) > 0 {
			if err := s.runRetentionStepHook("delete_messages"); err != nil {
				return err
			}
			messagesDeleted, err = deleteMessagesChunkedTx(ctx, wtx.conn, messageIDs)
			if err != nil {
				return fmt.Errorf("retention delete messages: %w", err)
			}
		}

		result = RetentionEntityBatchResult{
			EntitiesDeleted:   entitiesDeleted,
			MessagesDeleted:   messagesDeleted,
			DeliveriesDeleted: deliveriesDeleted,
		}
		return nil
	})
	if err != nil {
		return RetentionEntityBatchResult{}, err
	}
	return result, nil
}

func deleteTerminalDeliveriesChunkedTx(ctx context.Context, conn *sql.Conn, messageIDs []string) (int64, error) {
	var total int64
	for start := 0; start < len(messageIDs); start += maxSQLiteInChunkSize {
		end := min(start+maxSQLiteInChunkSize, len(messageIDs))
		placeholders, args := buildInPlaceholders(messageIDs[start:end])
		res, err := conn.ExecContext(
			ctx,
			"DELETE FROM deliveries WHERE message_id IN ("+placeholders+") AND status IN ('delivered', 'failed')",
			args...,
		)
		if err != nil {
			return 0, err
		}
		if n, nErr := res.RowsAffected(); nErr == nil {
			total += n
		}
	}
	return total, nil
}

func deleteMessagesChunkedTx(ctx context.Context, conn *sql.Conn, messageIDs []string) (int64, error) {
	var total int64
	for start := 0; start < len(messageIDs); start += maxSQLiteInChunkSize {
		end := min(start+maxSQLiteInChunkSize, len(messageIDs))
		placeholders, args := buildInPlaceholders(messageIDs[start:end])
		res, err := conn.ExecContext(
			ctx,
			"DELETE FROM messages WHERE id IN ("+placeholders+")",
			args...,
		)
		if err != nil {
			return 0, err
		}
		if n, nErr := res.RowsAffected(); nErr == nil {
			total += n
		}
	}
	return total, nil
}

// PruneExpiredEventsBatch deletes a contiguous historical prefix of expired events inside one
// BEGIN IMMEDIATE micro-batch, respecting the actual-row minimum keep floor (EventMinKeepCount)
// and advancing app_settings[events_pruned_through_seq] monotonically without touching
// resource_watermarks or emitting any new domain events.
func (s *SQLiteStore) PruneExpiredEventsBatch(
	ctx context.Context,
	cutoffISO string,
	minKeepCount int,
	maxEvents int,
) (RetentionEventBatchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cutoffTime, err := domain.ParseUTC(cutoffISO)
	if err != nil {
		return RetentionEventBatchResult{}, domain.InvalidArgument(fmt.Sprintf("invalid cutoff timestamp %q: %v", cutoffISO, err))
	}
	cutoffISO = domain.FormatUTC(cutoffTime)
	if minKeepCount < 1 {
		minKeepCount = domain.DefaultEventMinKeepCount
	}
	if maxEvents <= 0 {
		maxEvents = DefaultRetentionEventBatchLimit
	}

	var result RetentionEventBatchResult
	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		curPruned, err := readSnapshotEventsPrunedThroughSeq(ctx, wtx.conn)
		if err != nil {
			return err
		}
		result.PrunedThroughSeq = curPruned

		// Determine the actual-row keep floor using OFFSET (minKeepCount - 1) so AUTOINCREMENT gaps
		// can never cause fewer than minKeepCount actual rows to be retained.
		var keepFromSeq int64
		err = wtx.conn.QueryRowContext(
			ctx,
			"SELECT seq FROM events ORDER BY seq DESC LIMIT 1 OFFSET ?",
			minKeepCount-1,
		).Scan(&keepFromSeq)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("retention compute event keepFromSeq: %w", err)
		}

		// Scan oldest events strictly below keepFromSeq and stop at the first non-expired row
		// so only a strictly contiguous historical prefix is pruned.
		rows, err := wtx.conn.QueryContext(
			ctx,
			"SELECT seq, recorded_at FROM events WHERE seq < ? ORDER BY seq ASC LIMIT ?",
			keepFromSeq,
			maxEvents,
		)
		if err != nil {
			return fmt.Errorf("retention scan event prefix: %w", err)
		}
		var (
			deleteCount   int64
			maxDeletedSeq int64
		)
		for rows.Next() {
			var (
				seq        int64
				recordedAt string
			)
			if err := rows.Scan(&seq, &recordedAt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("retention scan event row: %w", err)
			}
			if recordedAt >= cutoffISO {
				break
			}
			deleteCount++
			maxDeletedSeq = seq
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("retention iterate event prefix: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("retention close event prefix: %w", err)
		}
		if deleteCount == 0 {
			return nil
		}

		if err := s.runRetentionStepHook("delete_events"); err != nil {
			return err
		}
		delRes, err := wtx.conn.ExecContext(
			ctx,
			"DELETE FROM events WHERE seq <= ?",
			maxDeletedSeq,
		)
		if err != nil {
			return fmt.Errorf("retention delete event prefix through seq %d: %w", maxDeletedSeq, err)
		}
		affected, _ := delRes.RowsAffected()

		nextPruned := max(curPruned, maxDeletedSeq)
		nowISO := domain.FormatUTC(s.clock.Now())
		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO app_settings (key, value, updated_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET
			   value = excluded.value,
			   updated_at = excluded.updated_at`,
			domain.SettingKeyEventsPrunedThroughSeq,
			strconv.FormatInt(nextPruned, 10),
			nowISO,
		); err != nil {
			return fmt.Errorf("retention update events_pruned_through_seq: %w", err)
		}

		result = RetentionEventBatchResult{
			EventsDeleted:    affected,
			PrunedThroughSeq: nextPruned,
		}
		return nil
	})
	if err != nil {
		return RetentionEventBatchResult{}, err
	}
	return result, nil
}

// RunPostRetentionMaintenance runs lightweight SQLite maintenance
// (PRAGMA wal_checkpoint(PASSIVE) followed by writeMu-serialized PRAGMA analysis_limit + PRAGMA optimize)
// after a retention cycle finishes.
func (s *SQLiteStore) RunPostRetentionMaintenance(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := func() error {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			return fmt.Errorf("retention maintenance acquire conn: %w", err)
		}
		defer func() {
			_ = conn.Close()
		}()
		var busy, logFrames, checkpointed int
		if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
			return fmt.Errorf("retention PRAGMA wal_checkpoint(PASSIVE): %w", err)
		}
		return nil
	}(); err != nil {
		return err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("retention optimize acquire conn: %w", err)
	}
	defer func() {
		_ = conn.Close()
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA analysis_limit = 400"); err != nil {
		return fmt.Errorf("retention PRAGMA analysis_limit: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA optimize"); err != nil {
		return fmt.Errorf("retention PRAGMA optimize: %w", err)
	}
	return nil
}

func (s *SQLiteStore) runRetentionStepHook(step string) error {
	if s.beforeRetentionStepHook != nil {
		return s.beforeRetentionStepHook(step)
	}
	return nil
}
