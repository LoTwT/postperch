package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

// CommitSourceBatchInput defines an atomic source ingestion batch with optional revision and
// checkpoint value CAS, forced source_id binding, and write-point runGen verification (R4 / R1-b).
// Callers may populate either legacy Messages or ordered Items (legacy messages and/or entity entries),
// but not both. Whenever Items contains any EntityEntry, ExpectedRevision is mandatory.
type CommitSourceBatchInput struct {
	InstanceID         string
	Messages           []domain.MessageCreateInput
	Items              []domain.SourceBatchItem
	CheckpointJSON     json.RawMessage
	HasCheckpoint      bool
	ExpectedRevision   *int64
	ExpectedCheckpoint *json.RawMessage
	CheckpointKVKey    string
	BeforeWriteGuard   func(ctx context.Context) error
}

// CommitSourceBatchOutput reports the outcome of CommitSourceBatch.
type CommitSourceBatchOutput struct {
	InsertedCount        int
	DeduplicatedCount    int
	ObservedUpdatedCount int
	Revision             int64
	Messages             []domain.Message
}

// SourceCheckpointGet reads the current persisted source checkpoint for instanceID.
func (s *SQLiteStore) SourceCheckpointGet(
	ctx context.Context,
	instanceID string,
) (domain.SourceCheckpoint, bool, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.SourceCheckpoint{}, false, domain.InvalidArgument("instance_id must be a non-empty string")
	}

	var (
		cp     domain.SourceCheckpoint
		cpJSON sql.NullString
	)
	err := s.db.QueryRowContext(
		ctx,
		"SELECT instance_id, revision, checkpoint_json, updated_at FROM source_checkpoints WHERE instance_id = ?",
		instanceID,
	).Scan(&cp.InstanceID, &cp.Revision, &cpJSON, &cp.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.SourceCheckpoint{}, false, nil
	}
	if err != nil {
		return domain.SourceCheckpoint{}, false, fmt.Errorf("read source checkpoint %q: %w", instanceID, err)
	}
	if cpJSON.Valid {
		cp.CheckpointJSON = json.RawMessage(cpJSON.String)
	}
	return cp, true, nil
}

// CommitSourceBatch atomically ingests a batch of source messages, appends outbox events,
// advances monotonic resource watermarks (events + inbox), and updates the instance's
// checkpoint (and optional isolated KV checkpoint key) inside a single BEGIN IMMEDIATE tx (R4).
func (s *SQLiteStore) CommitSourceBatch(
	ctx context.Context,
	input CommitSourceBatchInput,
) (CommitSourceBatchOutput, error) {
	if strings.TrimSpace(input.InstanceID) == "" {
		return CommitSourceBatchOutput{}, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if input.ExpectedRevision != nil && *input.ExpectedRevision < 0 {
		return CommitSourceBatchOutput{}, domain.InvalidArgument("expected_revision must be a non-negative integer")
	}
	if input.HasCheckpoint && len(bytes.TrimSpace(input.CheckpointJSON)) > 0 && !json.Valid(input.CheckpointJSON) {
		return CommitSourceBatchOutput{}, domain.InvalidArgument("checkpoint must be valid JSON")
	}
	if input.ExpectedCheckpoint != nil && len(bytes.TrimSpace(*input.ExpectedCheckpoint)) > 0 && !json.Valid(*input.ExpectedCheckpoint) {
		return CommitSourceBatchOutput{}, domain.InvalidArgument("expected_checkpoint must be valid JSON")
	}
	if len(input.Messages) > 0 && len(input.Items) > 0 {
		return CommitSourceBatchOutput{}, domain.InvalidArgument("cannot specify both Messages and Items in CommitSourceBatchInput")
	}

	items := input.Items
	if len(items) == 0 && len(input.Messages) > 0 {
		items = make([]domain.SourceBatchItem, len(input.Messages))
		for i := range input.Messages {
			msgCopy := input.Messages[i]
			items[i] = domain.SourceBatchItem{LegacyMessage: &msgCopy}
		}
	}

	if len(items) > domain.MaxBatchEntryCount {
		return CommitSourceBatchOutput{}, domain.InvalidArgument(
			fmt.Sprintf("batch contains %d entries, exceeding limit of %d", len(items), domain.MaxBatchEntryCount),
		)
	}
	hasEntityEntry := false
	emitCount := 0
	for i, item := range items {
		hasLegacy := item.LegacyMessage != nil
		hasEntity := item.EntityEntry != nil
		if hasLegacy == hasEntity {
			return CommitSourceBatchOutput{}, domain.InvalidArgument(
				fmt.Sprintf("messages[%d]: item must contain exactly one of legacy message or entity entry", i),
			)
		}
		if hasEntity {
			hasEntityEntry = true
			if item.EntityEntry.Emit != nil {
				emitCount++
			}
		} else {
			emitCount++
		}
	}
	if emitCount > domain.MaxBatchEmitCount {
		return CommitSourceBatchOutput{}, domain.InvalidArgument(
			fmt.Sprintf("batch emits %d messages, exceeding limit of %d", emitCount, domain.MaxBatchEmitCount),
		)
	}
	if hasEntityEntry && input.ExpectedRevision == nil {
		return CommitSourceBatchOutput{}, domain.InvalidArgument("expected_revision is required when committing entity entries")
	}

	var output CommitSourceBatchOutput
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		// 1. Re-verify runGen / cancellation inside BEGIN IMMEDIATE after acquiring writeMu (R1-b).
		if input.BeforeWriteGuard != nil {
			if err := input.BeforeWriteGuard(ctx); err != nil {
				return err
			}
		}

		// 1.5 Resolve active source_key bound to input.InstanceID (refuse unbound/tombstoned instances).
		sourceKey, sourcePluginID, err := resolveActiveSourceMetaTx(ctx, wtx.conn, input.InstanceID)
		if err != nil {
			return err
		}

		// 2. Read current checkpoint revision & payload.
		var (
			currentRev    int64
			currentCPNull sql.NullString
		)
		err = wtx.conn.QueryRowContext(
			ctx,
			"SELECT revision, checkpoint_json FROM source_checkpoints WHERE instance_id = ?",
			input.InstanceID,
		).Scan(&currentRev, &currentCPNull)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read source checkpoint %q: %w", input.InstanceID, err)
		}
		var currentCP json.RawMessage
		if currentCPNull.Valid {
			currentCP = json.RawMessage(currentCPNull.String)
		}

		// 3. Revision CAS check.
		if input.ExpectedRevision != nil && *input.ExpectedRevision != currentRev {
			return domain.Conflict(
				fmt.Sprintf(
					"source %q checkpoint revision mismatch: expected %d, actual %d",
					input.InstanceID,
					*input.ExpectedRevision,
					currentRev,
				),
			)
		}

		// 4. Optional expected_checkpoint value CAS check (against plugin_kv key when specified,
		//    or source_checkpoints.checkpoint_json otherwise).
		if input.ExpectedCheckpoint != nil {
			var actualCP json.RawMessage
			if input.CheckpointKVKey != "" {
				var kvVal string
				kvErr := wtx.conn.QueryRowContext(
					ctx,
					"SELECT value FROM plugin_kv WHERE instance_id = ? AND key = ?",
					input.InstanceID,
					input.CheckpointKVKey,
				).Scan(&kvVal)
				if kvErr == nil {
					actualCP = json.RawMessage(kvVal)
				} else if !errors.Is(kvErr, sql.ErrNoRows) {
					return fmt.Errorf("read plugin_kv checkpoint (%q, %q): %w", input.InstanceID, input.CheckpointKVKey, kvErr)
				}
			} else {
				actualCP = currentCP
			}
			matches, matchErr := checkpointsEqual(*input.ExpectedCheckpoint, actualCP)
			if matchErr != nil {
				return fmt.Errorf("compare expected checkpoint for %q: %w", input.InstanceID, matchErr)
			}
			if !matches {
				return domain.Conflict(fmt.Sprintf("source %q checkpoint CAS mismatch", input.InstanceID))
			}
		}

		// 5. Apply all legacy messages and entity entries sequentially with source_id hard-bound
		//    to resolved active source_key so plugins can never forge another source.
		nowISO := domain.FormatUTC(s.clock.Now())
		outMessages := make([]domain.Message, 0, emitCount)
		insertedCount := 0
		dedupCount := 0
		observedUpdatedCount := 0
		var observedEntityKeys []string

		for idx, item := range items {
			if item.EntityEntry != nil {
				entry := *item.EntityEntry
				if err := domain.ValidateEntityBatchEntry(sourceKey, entry); err != nil {
					return fmt.Errorf("messages[%d]: %w", idx, err)
				}
				obsOut, err := s.observeEntityTx(
					ctx,
					wtx,
					domain.EntityObserveInput{
						SourceKey:     sourceKey,
						EntityKey:     entry.EntityKey,
						ObservedState: entry.ObservedState,
						ObservedHash:  entry.ObservedHash,
						Emit:          entry.Emit,
					},
					entry.Expect,
					true,
					false,
				)
				if err != nil {
					return fmt.Errorf("messages[%d]: %w", idx, err)
				}
				if entry.Emit == nil {
					observedUpdatedCount++
					observedEntityKeys = append(observedEntityKeys, entry.EntityKey)
				} else if obsOut.Deduplicated {
					dedupCount++
					if obsOut.Message != nil {
						outMessages = append(outMessages, *obsOut.Message)
					}
				} else {
					insertedCount++
					observedEntityKeys = append(observedEntityKeys, entry.EntityKey)
					if obsOut.Message != nil {
						outMessages = append(outMessages, *obsOut.Message)
					}
				}
				continue
			}

			msgInput := *item.LegacyMessage
			// Hard-bind source_id = resolved active source_key so plugins can never forge another source.
			msgInput.SourceID = sourceKey
			if err := domain.ValidateMessageCreateInput(msgInput); err != nil {
				return fmt.Errorf("messages[%d]: %w", idx, err)
			}

			var normalizedOccurredAt *string
			if msgInput.OccurredAt != nil {
				norm, normErr := domain.NormalizeRFC3339UTC(*msgInput.OccurredAt)
				if normErr != nil {
					return fmt.Errorf("messages[%d]: %w", idx, normErr)
				}
				normalizedOccurredAt = &norm
			}

			existing, lookupErr := scanProjectedMessage(
				wtx.conn.QueryRowContext(
					ctx,
					"SELECT "+projectedMessageSelectColumns+
						" FROM messages m JOIN entities e ON e.id = m.entity_id WHERE m.source_id = ? AND m.external_id = ?",
					msgInput.SourceID,
					msgInput.ExternalID,
				),
			)
			if lookupErr == nil {
				dedupCount++
				outMessages = append(outMessages, existing)
				continue
			}
			if !errors.Is(lookupErr, sql.ErrNoRows) {
				return fmt.Errorf("lookup message (%q, %q): %w", msgInput.SourceID, msgInput.ExternalID, lookupErr)
			}

			msgID := s.idGen.NextID()
			entityID := s.idGen.NextID()
			var occurredAtArg any
			if normalizedOccurredAt != nil {
				occurredAtArg = *normalizedOccurredAt
			}
			var originalURLArg any
			if msgInput.OriginalURL != nil {
				originalURLArg = *msgInput.OriginalURL
			}
			var metadataArg any
			var metadataCopy json.RawMessage
			if len(msgInput.Metadata) > 0 {
				metadataArg = string(msgInput.Metadata)
				metadataCopy = append(json.RawMessage(nil), msgInput.Metadata...)
			}

			_, err := wtx.conn.ExecContext(
				ctx,
				`INSERT INTO messages (
					id, entity_id, source_id, external_id, observation_seq, change,
					kind, title, content, content_type,
					received_at, occurred_at, original_url, metadata_json,
					read_status, read_at, triage_status, labels_json,
					summary, triaged_by, triaged_at, triage_revision
				) VALUES (?, NULL, ?, ?, 1, 'created', ?, ?, ?, ?, ?, ?, ?, ?, 'unread', NULL, 'untriaged', '[]', NULL, NULL, NULL, 0)`,
				msgID,
				msgInput.SourceID,
				msgInput.ExternalID,
				msgInput.Kind,
				msgInput.Title,
				msgInput.Content,
				string(msgInput.ContentType),
				nowISO,
				occurredAtArg,
				originalURLArg,
				metadataArg,
			)
			if err != nil {
				return fmt.Errorf("insert batch message[%d]: %w", idx, err)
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
				sourceKey,
				"msg:"+msgID,
				msgID,
				originalURLArg,
				nowISO,
				nowISO,
				nowISO,
			); err != nil {
				return fmt.Errorf("insert 1:1 entity for batch message[%d]: %w", idx, err)
			}

			if _, err := wtx.conn.ExecContext(
				ctx,
				"UPDATE messages SET entity_id = ? WHERE id = ?",
				entityID,
				msgID,
			); err != nil {
				return fmt.Errorf("link batch message[%d] to entity %q: %w", idx, entityID, err)
			}

			if err := upsertEntitySearchIndexTx(ctx, wtx.conn, entityID, msgInput.Title, msgInput.Content, "", nil); err != nil {
				return err
			}

			persisted := domain.Message{
				ID:             msgID,
				EntityID:       entityID,
				SourceID:       msgInput.SourceID,
				ExternalID:     msgInput.ExternalID,
				ObservationSeq: 1,
				Change:         domain.ObservationChangeCreated,
				Kind:           msgInput.Kind,
				Title:          msgInput.Title,
				Content:        msgInput.Content,
				ContentType:    msgInput.ContentType,
				ReceivedAt:     nowISO,
				ReadStatus:     domain.ReadStatusUnread,
				TriageStatus:   domain.TriageStatusUntriaged,
				Labels:         []string{},
				Metadata:       metadataCopy,
				TriageRevision: 0,
			}
			if normalizedOccurredAt != nil {
				v := *normalizedOccurredAt
				persisted.OccurredAt = &v
			}
			if msgInput.OriginalURL != nil {
				v := *msgInput.OriginalURL
				persisted.OriginalURL = &v
			}

			ev, err := domain.NewMessageReceivedEvent(persisted)
			if err != nil {
				return fmt.Errorf("build message.received event: %w", err)
			}
			if _, err := wtx.appendEvent(ctx, ev); err != nil {
				return err
			}

			insertedCount++
			outMessages = append(outMessages, persisted)
		}

		// 6. Atomically advance checkpoint revision and persist checkpoint payload in the same tx.
		nextRev := currentRev + 1
		nextCP := currentCP
		if input.HasCheckpoint {
			trimmed := bytes.TrimSpace(input.CheckpointJSON)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				nextCP = nil
			} else {
				nextCP = append(json.RawMessage(nil), trimmed...)
			}
		}

		var cpArg any
		if len(nextCP) > 0 {
			cpArg = string(nextCP)
		}
		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO source_checkpoints (instance_id, revision, checkpoint_json, updated_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(instance_id) DO UPDATE SET
			   revision = excluded.revision,
			   checkpoint_json = excluded.checkpoint_json,
			   updated_at = excluded.updated_at`,
			input.InstanceID,
			nextRev,
			cpArg,
			nowISO,
		); err != nil {
			return fmt.Errorf("upsert source checkpoint %q: %w", input.InstanceID, err)
		}

		if input.CheckpointKVKey != "" && input.HasCheckpoint {
			if len(nextCP) == 0 {
				if _, err := wtx.conn.ExecContext(
					ctx,
					"DELETE FROM plugin_kv WHERE instance_id = ? AND key = ?",
					input.InstanceID,
					input.CheckpointKVKey,
				); err != nil {
					return fmt.Errorf("clear plugin_kv checkpoint (%q, %q): %w", input.InstanceID, input.CheckpointKVKey, err)
				}
			} else {
				if err := s.upsertPluginKVTx(ctx, wtx.conn, input.InstanceID, input.CheckpointKVKey, string(nextCP), nowISO); err != nil {
					return err
				}
			}
		}

		// 7. Maintain legacy GitHub checkpoint observation guard ONLY while a legacy v1 checkpoint exists,
		//    and automatically delete it whenever the resulting checkpoint is not a legacy v1 payload.
		if sourcePluginID == githubSourcePluginID {
			nextIsLegacyCP := len(nextCP) > 0 && isLegacyGitHubCheckpointJSON(string(nextCP))
			if !nextIsLegacyCP {
				if err := deleteLegacyGitHubObsGuardTx(ctx, wtx.conn, sourceKey); err != nil {
					return err
				}
			} else {
				guard, err := loadLegacyGitHubObsGuardTx(ctx, wtx.conn, sourceKey, input.InstanceID)
				if err != nil {
					return err
				}
				changed := false
				carryForward := !input.HasCheckpoint
				if !carryForward {
					sameCP, eqErr := checkpointsEqual(currentCP, nextCP)
					if eqErr != nil {
						return fmt.Errorf("compare legacy github checkpoints: %w", eqErr)
					}
					carryForward = sameCP
				}
				if carryForward {
					// Checkpoint payload is unchanged while revision advanced currentRev -> nextRev;
					// carry forward already-guarded entities so unrelated silent batches or identical
					// v1 checkpoint re-saves never unguard them.
					for k, v := range guard.Entities {
						if v >= currentRev && v < nextRev {
							guard.Entities[k] = nextRev
							changed = true
						}
					}
				}
				for _, ek := range observedEntityKeys {
					if ek == "" {
						continue
					}
					if prev, ok := guard.Entities[ek]; !ok || prev < nextRev {
						guard.Entities[ek] = nextRev
						changed = true
					}
				}
				if changed {
					if err := saveLegacyGitHubObsGuardTx(ctx, wtx.conn, sourceKey, guard, nowISO); err != nil {
						return err
					}
				}
			}
		}

		output = CommitSourceBatchOutput{
			InsertedCount:        insertedCount,
			DeduplicatedCount:    dedupCount,
			ObservedUpdatedCount: observedUpdatedCount,
			Revision:             nextRev,
			Messages:             outMessages,
		}
		return nil
	})
	if err != nil {
		return CommitSourceBatchOutput{}, err
	}
	return output, nil
}

func checkpointsEqual(expected, actual json.RawMessage) (bool, error) {
	expTrim := bytes.TrimSpace(expected)
	actTrim := bytes.TrimSpace(actual)

	expNull := len(expTrim) == 0 || bytes.Equal(expTrim, []byte("null"))
	actNull := len(actTrim) == 0 || bytes.Equal(actTrim, []byte("null"))
	if expNull || actNull {
		return expNull && actNull, nil
	}
	if json.Valid(expTrim) && json.Valid(actTrim) {
		return domain.DeepJSONEqual(expTrim, actTrim)
	}
	return bytes.Equal(expTrim, actTrim), nil
}
