package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

const pluginInstanceSelectColumns = `
	instance_id, plugin_id, kind, display_name, artifact_path,
	approved_sha256, approved_manifest_json, approval_record_json,
	config_json, enabled, paused, status,
	last_run_at, last_error_summary, next_run_at,
	created_at, updated_at
`

func scanPluginInstance(scanner rowScanner) (domain.PluginInstance, error) {
	var (
		inst                 domain.PluginInstance
		kind                 string
		approvedManifestJSON string
		approvalRecordJSON   string
		configJSON           string
		enabled              int
		paused               int
		status               string
		lastRunAt            sql.NullString
		lastErrorSummary     sql.NullString
		nextRunAt            sql.NullString
	)
	if err := scanner.Scan(
		&inst.InstanceID,
		&inst.PluginID,
		&kind,
		&inst.DisplayName,
		&inst.ArtifactPath,
		&inst.ApprovedSHA256,
		&approvedManifestJSON,
		&approvalRecordJSON,
		&configJSON,
		&enabled,
		&paused,
		&status,
		&lastRunAt,
		&lastErrorSummary,
		&nextRunAt,
		&inst.CreatedAt,
		&inst.UpdatedAt,
	); err != nil {
		return domain.PluginInstance{}, err
	}
	inst.Kind = domain.PluginKind(kind)
	inst.ApprovedManifestJSON = json.RawMessage(approvedManifestJSON)
	inst.ApprovalRecordJSON = json.RawMessage(approvalRecordJSON)
	inst.ConfigJSON = json.RawMessage(configJSON)
	inst.Enabled = enabled != 0
	inst.Paused = paused != 0
	inst.Status = domain.PluginInstanceStatus(status)
	inst.LastRunAt = scanNullableString(lastRunAt)
	inst.LastErrorSummary = scanNullableString(lastErrorSummary)
	inst.NextRunAt = scanNullableString(nextRunAt)
	return inst, nil
}

const installReservationKVKey = "__postperch_install_reservation__"

// PluginInstanceReserveInstall executes Phase 1 of two-phase plugin installation (R5):
// atomically reserves instance_id as an unpublished disabled placeholder row in plugin_instances
// bound to a unique non-reusable reservationToken WITHOUT creating any active target_configs row,
// so concurrent callers cannot enqueue deliveries against an unfinished install and a failed
// install's rollback can never clobber a newer installation of the same instance_id.
func (s *SQLiteStore) PluginInstanceReserveInstall(
	ctx context.Context,
	inst domain.PluginInstance,
	targetIn *domain.TargetConfigCreateInput,
) (domain.PluginInstance, string, error) {
	if inst.InstanceID == "" {
		inst.InstanceID = s.idGen.NextID()
	}
	if len(inst.ConfigJSON) == 0 {
		inst.ConfigJSON = json.RawMessage(`{}`)
	}
	placeholder := inst.Clone()
	placeholder.Enabled = false
	placeholder.Paused = false
	placeholder.Status = domain.PluginStatusDisabled
	if err := domain.ValidatePluginInstance(placeholder); err != nil {
		return domain.PluginInstance{}, "", err
	}

	var validatedTarget *domain.ValidatedTargetConfigCreateInput
	if targetIn != nil {
		cp := *targetIn
		cp.PluginInstanceID = placeholder.InstanceID
		vt, err := domain.ValidateTargetConfigCreateInput(cp)
		if err != nil {
			return domain.PluginInstance{}, "", err
		}
		validatedTarget = &vt
	}

	reservationToken := s.idGen.NextID()
	var reserved domain.PluginInstance
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		nowISO := domain.FormatUTC(s.clock.Now())
		if err := checkAndReserveInstanceIDTx(ctx, wtx.conn, placeholder.InstanceID, nowISO); err != nil {
			return err
		}
		if validatedTarget != nil {
			if existing, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, validatedTarget.TargetID); err != nil {
				return err
			} else if found {
				return domain.Conflict(fmt.Sprintf("active target_id %q already exists (instance %q)", existing.TargetID, existing.InstanceID))
			}
		}

		_, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO plugin_instances (
				instance_id, plugin_id, kind, display_name, artifact_path,
				approved_sha256, approved_manifest_json, approval_record_json,
				config_json, enabled, paused, status,
				last_run_at, last_error_summary, next_run_at,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, NULL, NULL, NULL, ?, ?)`,
			placeholder.InstanceID,
			placeholder.PluginID,
			string(placeholder.Kind),
			placeholder.DisplayName,
			placeholder.ArtifactPath,
			placeholder.ApprovedSHA256,
			string(placeholder.ApprovedManifestJSON),
			string(placeholder.ApprovalRecordJSON),
			string(placeholder.ConfigJSON),
			string(domain.PluginStatusDisabled),
			nowISO,
			nowISO,
		)
		if err != nil {
			return fmt.Errorf("reserve plugin instance %q: %w", placeholder.InstanceID, err)
		}
		if err := s.upsertPluginKVTx(ctx, wtx.conn, placeholder.InstanceID, installReservationKVKey, reservationToken, nowISO); err != nil {
			return fmt.Errorf("record install reservation token for %q: %w", placeholder.InstanceID, err)
		}

		reserved = placeholder.Clone()
		reserved.CreatedAt = nowISO
		reserved.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, "", err
	}
	return reserved, reservationToken, nil
}

// PluginInstanceActivateWithSourceAndTarget executes Phase 2 of two-phase plugin installation (R5):
// verifies ownership via reservationToken, removes the temporary reservation marker, atomically
// creates or restores the bound sources row (for kind=="source") or publishes target_configs
// (for kind=="target"), and activates plugin_instances in ONE BEGIN IMMEDIATE transaction.
func (s *SQLiteStore) PluginInstanceActivateWithSourceAndTarget(
	ctx context.Context,
	instanceID string,
	reservationToken string,
	enabled bool,
	paused bool,
	restoreSourceKey string,
	targetIn *domain.TargetConfigCreateInput,
) (domain.PluginInstance, *domain.TargetConfig, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.PluginInstance{}, nil, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if strings.TrimSpace(reservationToken) == "" {
		return domain.PluginInstance{}, nil, domain.InvalidArgument("reservation_token must be a non-empty string")
	}
	trimmedRestoreKey := strings.TrimSpace(restoreSourceKey)
	if restoreSourceKey != "" && trimmedRestoreKey == "" {
		return domain.PluginInstance{}, nil, domain.InvalidArgument("restore_source_key must not be whitespace-only")
	}

	var validatedTarget *domain.ValidatedTargetConfigCreateInput
	if targetIn != nil {
		cp := *targetIn
		cp.PluginInstanceID = instanceID
		vt, err := domain.ValidateTargetConfigCreateInput(cp)
		if err != nil {
			return domain.PluginInstance{}, nil, err
		}
		validatedTarget = &vt
	}

	var (
		activated     domain.PluginInstance
		createdTarget *domain.TargetConfig
	)
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanPluginInstance(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
				instanceID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("plugin instance %q not found", instanceID))
		}
		if err != nil {
			return fmt.Errorf("load reserved plugin instance %q: %w", instanceID, err)
		}
		if err := verifyInstallReservationTokenTx(ctx, wtx.conn, instanceID, reservationToken); err != nil {
			return err
		}
		if trimmedRestoreKey != "" && cur.Kind != domain.PluginKindSource {
			return domain.InvalidArgument("restore_source_key is only allowed for source plugins")
		}

		nowISO := domain.FormatUTC(s.clock.Now())

		if _, err := wtx.conn.ExecContext(
			ctx,
			"DELETE FROM plugin_kv WHERE instance_id = ? AND key = ?",
			instanceID,
			installReservationKVKey,
		); err != nil {
			return fmt.Errorf("clear install reservation token for %q: %w", instanceID, err)
		}

		if cur.Kind == domain.PluginKindSource {
			if trimmedRestoreKey != "" {
				res, err := wtx.conn.ExecContext(
					ctx,
					`UPDATE sources
					 SET status = 'active',
					     bound_instance_id = ?,
					     display_name = ?,
					     updated_at = ?
					 WHERE source_key = ?
					   AND plugin_id = ?
					   AND status = 'tombstoned'
					   AND bound_instance_id IS NULL`,
					cur.InstanceID,
					cur.DisplayName,
					nowISO,
					trimmedRestoreKey,
					cur.PluginID,
				)
				if err != nil {
					return fmt.Errorf("restore tombstoned source %q: %w", trimmedRestoreKey, err)
				}
				affected, err := res.RowsAffected()
				if err != nil {
					return fmt.Errorf("check restored source %q rows affected: %w", trimmedRestoreKey, err)
				}
				if affected != 1 {
					return domain.Conflict(
						fmt.Sprintf(
							"tombstoned source %q for plugin %q is unavailable or already restored",
							trimmedRestoreKey,
							cur.PluginID,
						),
					)
				}
				if manifestDeclaresIMAP(cur.ApprovedManifestJSON) {
					if err := addMCPExcludedSourceKeyTx(ctx, wtx.conn, trimmedRestoreKey, nowISO); err != nil {
						return fmt.Errorf("exclude restored imap source %q from mcp: %w", trimmedRestoreKey, err)
					}
				}
			} else {
				if _, err := wtx.conn.ExecContext(
					ctx,
					`INSERT INTO sources (
						source_key, plugin_id, display_name, status, bound_instance_id,
						auto_archive_on_terminal, created_at, updated_at
					) VALUES (?, ?, ?, 'active', ?, 0, ?, ?)`,
					cur.InstanceID,
					cur.PluginID,
					cur.DisplayName,
					cur.InstanceID,
					nowISO,
					nowISO,
				); err != nil {
					return fmt.Errorf("create active source for instance %q: %w", cur.InstanceID, err)
				}
				if manifestDeclaresIMAP(cur.ApprovedManifestJSON) {
					if err := addMCPExcludedSourceKeyTx(ctx, wtx.conn, cur.InstanceID, nowISO); err != nil {
						return fmt.Errorf("exclude new imap source %q from mcp: %w", cur.InstanceID, err)
					}
				}
			}
		}

		if validatedTarget != nil {
			if existing, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, validatedTarget.TargetID); err != nil {
				return err
			} else if found {
				return domain.Conflict(fmt.Sprintf("active target_id %q already exists (instance %q)", existing.TargetID, existing.InstanceID))
			}

			targetInstID := s.idGen.NextID()
			if existingInst, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, targetInstID); err != nil {
				return err
			} else if existingInst != nil {
				return domain.Conflict(fmt.Sprintf("target instance_id %q cannot be reused", targetInstID))
			}

			const initialRevision int64 = 1
			if _, err := wtx.conn.ExecContext(
				ctx,
				`INSERT INTO target_configs (
					instance_id, target_id, plugin_instance_id, destination_meta_json,
					idempotency, max_attempts, config_revision, deleted_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
				targetInstID,
				validatedTarget.TargetID,
				validatedTarget.PluginInstanceID,
				string(validatedTarget.DestinationMetaJSON),
				string(validatedTarget.Idempotency),
				validatedTarget.MaxAttempts,
				initialRevision,
				nowISO,
			); err != nil {
				return fmt.Errorf("insert target config %q: %w", validatedTarget.TargetID, err)
			}

			createdTarget = &domain.TargetConfig{
				InstanceID:          targetInstID,
				TargetID:            validatedTarget.TargetID,
				PluginInstanceID:    validatedTarget.PluginInstanceID,
				DestinationMetaJSON: append(json.RawMessage(nil), validatedTarget.DestinationMetaJSON...),
				Idempotency:         validatedTarget.Idempotency,
				MaxAttempts:         validatedTarget.MaxAttempts,
				ConfigRevision:      initialRevision,
				UpdatedAt:           nowISO,
			}
		}

		nextStatus := derivePluginStatus(enabled, paused, domain.PluginStatusIdle)
		if _, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET enabled = ?, paused = ?, status = ?, updated_at = ?
			 WHERE instance_id = ?`,
			boolToInt(enabled),
			boolToInt(paused),
			string(nextStatus),
			nowISO,
			instanceID,
		); err != nil {
			return fmt.Errorf("activate plugin instance %q: %w", instanceID, err)
		}

		activated = cur.Clone()
		activated.Enabled = enabled
		activated.Paused = paused
		activated.Status = nextStatus
		activated.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, nil, err
	}
	return activated, createdTarget, nil
}

// PluginInstanceRollbackReserved removes ONLY the exact placeholder plugin_instances row owned by
// reservationToken (R5). If the placeholder was already uninstalled or replaced by a newer install,
// returns domain.ErrCodeConflict without modifying or deleting the current row.
func (s *SQLiteStore) PluginInstanceRollbackReserved(
	ctx context.Context,
	instanceID string,
	reservationToken string,
) error {
	if strings.TrimSpace(instanceID) == "" {
		return domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if strings.TrimSpace(reservationToken) == "" {
		return domain.InvalidArgument("reservation_token must be a non-empty string")
	}
	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		if err := verifyInstallReservationTokenTx(ctx, wtx.conn, instanceID, reservationToken); err != nil {
			return err
		}
		if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM plugin_instances WHERE instance_id = ?", instanceID); err != nil {
			return fmt.Errorf("rollback reserved plugin instance %q: %w", instanceID, err)
		}
		if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM plugin_kv WHERE instance_id = ?", instanceID); err != nil {
			return fmt.Errorf("rollback reserved plugin_kv %q: %w", instanceID, err)
		}
		if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM source_checkpoints WHERE instance_id = ?", instanceID); err != nil {
			return fmt.Errorf("rollback reserved source_checkpoints %q: %w", instanceID, err)
		}
		return nil
	})
}

func checkAndReserveInstanceIDTx(ctx context.Context, conn *sql.Conn, instanceID, nowISO string) error {
	var existingID string
	err := conn.QueryRowContext(
		ctx,
		"SELECT instance_id FROM plugin_instances WHERE instance_id = ?",
		instanceID,
	).Scan(&existingID)
	if err == nil {
		return domain.Conflict(fmt.Sprintf("plugin instance %q already exists", instanceID))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check existing plugin instance %q: %w", instanceID, err)
	}

	err = conn.QueryRowContext(
		ctx,
		"SELECT instance_id FROM used_instance_ids WHERE instance_id = ?",
		instanceID,
	).Scan(&existingID)
	if err == nil {
		return domain.Conflict(fmt.Sprintf("plugin instance_id %q was previously used and cannot be reused", instanceID))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check used_instance_ids for %q: %w", instanceID, err)
	}

	err = conn.QueryRowContext(
		ctx,
		"SELECT source_key FROM sources WHERE source_key = ?",
		instanceID,
	).Scan(&existingID)
	if err == nil {
		return domain.Conflict(fmt.Sprintf("plugin instance_id %q conflicts with existing source_key and cannot be reused", instanceID))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check sources.source_key for %q: %w", instanceID, err)
	}

	if _, err := conn.ExecContext(
		ctx,
		"INSERT INTO used_instance_ids (instance_id, created_at) VALUES (?, ?)",
		instanceID,
		nowISO,
	); err != nil {
		return fmt.Errorf("record used_instance_id %q: %w", instanceID, err)
	}
	return nil
}

func isInstallReservedTx(ctx context.Context, conn *sql.Conn, instanceID string) (bool, error) {
	var dummy int
	err := conn.QueryRowContext(
		ctx,
		"SELECT 1 FROM plugin_kv WHERE instance_id = ? AND key = ? LIMIT 1",
		instanceID,
		installReservationKVKey,
	).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check install reservation for %q: %w", instanceID, err)
	}
	return true, nil
}

// PluginInstanceCleanupOrphanReservations removes any unfinalized Phase-1 install reservation
// placeholders left behind by a crash between ReserveInstall and ActivateWithSourceAndTarget.
// Preserves used_instance_ids so crashed instance IDs are never reused.
func (s *SQLiteStore) PluginInstanceCleanupOrphanReservations(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var cleaned int
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		rows, err := wtx.conn.QueryContext(
			ctx,
			"SELECT DISTINCT instance_id FROM plugin_kv WHERE key = ?",
			installReservationKVKey,
		)
		if err != nil {
			return fmt.Errorf("query orphan install reservations: %w", err)
		}
		var orphanIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan orphan install reservation id: %w", err)
			}
			orphanIDs = append(orphanIDs, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate orphan install reservations: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close orphan install reservations: %w", err)
		}
		if len(orphanIDs) == 0 {
			return nil
		}

		for _, id := range orphanIDs {
			if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM target_configs WHERE plugin_instance_id = ?", id); err != nil {
				return fmt.Errorf("cleanup orphan reservation target_configs %q: %w", id, err)
			}
			if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM sources WHERE bound_instance_id = ?", id); err != nil {
				return fmt.Errorf("cleanup orphan reservation sources %q: %w", id, err)
			}
			if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM plugin_instances WHERE instance_id = ?", id); err != nil {
				return fmt.Errorf("cleanup orphan reservation plugin_instance %q: %w", id, err)
			}
			if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM plugin_kv WHERE instance_id = ?", id); err != nil {
				return fmt.Errorf("cleanup orphan reservation plugin_kv %q: %w", id, err)
			}
			if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM source_checkpoints WHERE instance_id = ?", id); err != nil {
				return fmt.Errorf("cleanup orphan reservation source_checkpoints %q: %w", id, err)
			}
			cleaned++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return cleaned, nil
}

func verifyInstallReservationTokenTx(ctx context.Context, conn *sql.Conn, instanceID, reservationToken string) error {
	var storedToken string
	err := conn.QueryRowContext(
		ctx,
		"SELECT value FROM plugin_kv WHERE instance_id = ? AND key = ?",
		instanceID,
		installReservationKVKey,
	).Scan(&storedToken)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Conflict(fmt.Sprintf("install reservation for %q no longer exists or was superseded", instanceID))
	}
	if err != nil {
		return fmt.Errorf("verify install reservation token for %q: %w", instanceID, err)
	}
	if storedToken != reservationToken {
		return domain.Conflict(fmt.Sprintf("install reservation token mismatch for %q", instanceID))
	}
	return nil
}

// PluginInstanceCreate persists a newly authorized plugin instance.
func (s *SQLiteStore) PluginInstanceCreate(
	ctx context.Context,
	inst domain.PluginInstance,
) (domain.PluginInstance, error) {
	created, _, err := s.PluginInstanceCreateWithTarget(ctx, inst, nil)
	return created, err
}

// PluginInstanceCreateWithTarget atomically persists a plugin instance and, when targetIn is
// non-nil, its bound target_configs row inside a single BEGIN IMMEDIATE transaction (R5).
func (s *SQLiteStore) PluginInstanceCreateWithTarget(
	ctx context.Context,
	inst domain.PluginInstance,
	targetIn *domain.TargetConfigCreateInput,
) (domain.PluginInstance, *domain.TargetConfig, error) {
	if inst.InstanceID == "" {
		inst.InstanceID = s.idGen.NextID()
	}
	if len(inst.ConfigJSON) == 0 {
		inst.ConfigJSON = json.RawMessage(`{}`)
	}
	if inst.Status == "" {
		inst.Status = derivePluginStatus(inst.Enabled, inst.Paused, domain.PluginStatusIdle)
	}
	if err := domain.ValidatePluginInstance(inst); err != nil {
		return domain.PluginInstance{}, nil, err
	}

	var validatedTarget *domain.ValidatedTargetConfigCreateInput
	if targetIn != nil {
		cp := *targetIn
		cp.PluginInstanceID = inst.InstanceID
		vt, err := domain.ValidateTargetConfigCreateInput(cp)
		if err != nil {
			return domain.PluginInstance{}, nil, err
		}
		validatedTarget = &vt
	}

	var (
		created       domain.PluginInstance
		createdTarget *domain.TargetConfig
	)
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		nowISO := domain.FormatUTC(s.clock.Now())
		if err := checkAndReserveInstanceIDTx(ctx, wtx.conn, inst.InstanceID, nowISO); err != nil {
			return err
		}

		enabledInt := boolToInt(inst.Enabled)
		pausedInt := boolToInt(inst.Paused)

		_, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO plugin_instances (
				instance_id, plugin_id, kind, display_name, artifact_path,
				approved_sha256, approved_manifest_json, approval_record_json,
				config_json, enabled, paused, status,
				last_run_at, last_error_summary, next_run_at,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			inst.InstanceID,
			inst.PluginID,
			string(inst.Kind),
			inst.DisplayName,
			inst.ArtifactPath,
			inst.ApprovedSHA256,
			string(inst.ApprovedManifestJSON),
			string(inst.ApprovalRecordJSON),
			string(inst.ConfigJSON),
			enabledInt,
			pausedInt,
			string(inst.Status),
			nullableStringArg(inst.LastRunAt),
			nullableStringArg(inst.LastErrorSummary),
			nullableStringArg(inst.NextRunAt),
			nowISO,
			nowISO,
		)
		if err != nil {
			return fmt.Errorf("insert plugin instance %q: %w", inst.InstanceID, err)
		}

		if inst.Kind == domain.PluginKindSource {
			if _, err := wtx.conn.ExecContext(
				ctx,
				`INSERT INTO sources (
					source_key, plugin_id, display_name, status, bound_instance_id,
					auto_archive_on_terminal, created_at, updated_at
				) VALUES (?, ?, ?, 'active', ?, 0, ?, ?)`,
				inst.InstanceID,
				inst.PluginID,
				inst.DisplayName,
				inst.InstanceID,
				nowISO,
				nowISO,
			); err != nil {
				return fmt.Errorf("create active source for plugin instance %q: %w", inst.InstanceID, err)
			}
			if manifestDeclaresIMAP(inst.ApprovedManifestJSON) {
				if err := addMCPExcludedSourceKeyTx(ctx, wtx.conn, inst.InstanceID, nowISO); err != nil {
					return fmt.Errorf("exclude new imap source %q from mcp: %w", inst.InstanceID, err)
				}
			}
		}

		if validatedTarget != nil {
			if existing, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, validatedTarget.TargetID); err != nil {
				return err
			} else if found {
				return domain.Conflict(fmt.Sprintf("active target_id %q already exists (instance %q)", existing.TargetID, existing.InstanceID))
			}

			targetInstID := s.idGen.NextID()
			if existingInst, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, targetInstID); err != nil {
				return err
			} else if existingInst != nil {
				return domain.Conflict(fmt.Sprintf("target instance_id %q cannot be reused", targetInstID))
			}

			const initialRevision int64 = 1
			if _, err := wtx.conn.ExecContext(
				ctx,
				`INSERT INTO target_configs (
					instance_id, target_id, plugin_instance_id, destination_meta_json,
					idempotency, max_attempts, config_revision, deleted_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
				targetInstID,
				validatedTarget.TargetID,
				validatedTarget.PluginInstanceID,
				string(validatedTarget.DestinationMetaJSON),
				string(validatedTarget.Idempotency),
				validatedTarget.MaxAttempts,
				initialRevision,
				nowISO,
			); err != nil {
				return fmt.Errorf("insert target config %q: %w", validatedTarget.TargetID, err)
			}

			createdTarget = &domain.TargetConfig{
				InstanceID:          targetInstID,
				TargetID:            validatedTarget.TargetID,
				PluginInstanceID:    validatedTarget.PluginInstanceID,
				DestinationMetaJSON: append(json.RawMessage(nil), validatedTarget.DestinationMetaJSON...),
				Idempotency:         validatedTarget.Idempotency,
				MaxAttempts:         validatedTarget.MaxAttempts,
				ConfigRevision:      initialRevision,
				UpdatedAt:           nowISO,
			}
		}

		created = inst.Clone()
		created.CreatedAt = nowISO
		created.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, nil, err
	}
	return created, createdTarget, nil
}

// PluginInstanceGet fetches a single plugin instance by instance_id.
func (s *SQLiteStore) PluginInstanceGet(
	ctx context.Context,
	instanceID string,
) (domain.PluginInstance, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("instance_id must be a non-empty string")
	}

	inst, err := scanPluginInstance(
		s.db.QueryRowContext(
			ctx,
			"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
			instanceID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PluginInstance{}, domain.NotFound(fmt.Sprintf("plugin instance %q not found", instanceID))
	}
	if err != nil {
		return domain.PluginInstance{}, fmt.Errorf("query plugin instance %q: %w", instanceID, err)
	}
	return inst, nil
}

// PluginInstanceList lists persisted finalized plugin instances, optionally filtered by kind.
// Unfinalized Phase-1 install reservation placeholders (bearing __postperch_install_reservation__)
// are excluded so crash leftovers never leak to callers or schedulers.
func (s *SQLiteStore) PluginInstanceList(
	ctx context.Context,
	kind *domain.PluginKind,
) ([]domain.PluginInstance, error) {
	query := "SELECT " + pluginInstanceSelectColumns +
		" FROM plugin_instances WHERE NOT EXISTS (" +
		"SELECT 1 FROM plugin_kv kv WHERE kv.instance_id = plugin_instances.instance_id AND kv.key = ?" +
		")"
	args := []any{installReservationKVKey}
	if kind != nil {
		if !kind.IsValid() {
			return nil, domain.InvalidArgument(`kind must be "source" or "target"`)
		}
		query += " AND kind = ?"
		args = append(args, string(*kind))
	}
	query += " ORDER BY created_at ASC, instance_id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list plugin instances: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	instances := []domain.PluginInstance{}
	for rows.Next() {
		inst, err := scanPluginInstance(rows)
		if err != nil {
			return nil, fmt.Errorf("scan plugin instance row: %w", err)
		}
		instances = append(instances, inst)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate plugin instance rows: %w", err)
	}
	return instances, nil
}

// PluginInstanceConfigUpdateInput updates a plugin instance's config/approval and atomically
// advances config_revision on all bound active target_configs rows in the same transaction (R1).
type PluginInstanceConfigUpdateInput struct {
	InstanceID           string
	ApprovedSHA256       string
	ApprovedManifestJSON json.RawMessage
	ApprovalRecordJSON   json.RawMessage
	ConfigJSON           json.RawMessage
	DestinationMetaJSON  json.RawMessage
	TargetIdempotency    *domain.TargetIdempotency
	TargetMaxAttempts    *int
}

// PluginInstanceUpdateConfigAndTargets atomically validates and updates plugin_instances and
// every active target_configs row referencing that plugin instance inside ONE BEGIN IMMEDIATE
// transaction (R1). Any validation failure rolls back both tables completely.
func (s *SQLiteStore) PluginInstanceUpdateConfigAndTargets(
	ctx context.Context,
	in PluginInstanceConfigUpdateInput,
) (domain.PluginInstance, []string, error) {
	if strings.TrimSpace(in.InstanceID) == "" {
		return domain.PluginInstance{}, nil, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if strings.TrimSpace(in.ApprovedSHA256) == "" {
		return domain.PluginInstance{}, nil, domain.InvalidArgument("approved_sha256 must be a non-empty string")
	}
	if len(in.ApprovedManifestJSON) == 0 || !json.Valid(in.ApprovedManifestJSON) {
		return domain.PluginInstance{}, nil, domain.InvalidArgument("approved_manifest_json must be valid JSON")
	}
	if len(in.ApprovalRecordJSON) == 0 || !json.Valid(in.ApprovalRecordJSON) {
		return domain.PluginInstance{}, nil, domain.InvalidArgument("approval_record_json must be valid JSON")
	}
	if len(in.ConfigJSON) > 0 {
		if err := domain.ValidateJSONObject(in.ConfigJSON); err != nil {
			return domain.PluginInstance{}, nil, domain.InvalidArgument("config_json must be a JSON object")
		}
	}
	if len(in.DestinationMetaJSON) > 0 {
		if err := domain.ValidateJSONObject(in.DestinationMetaJSON); err != nil {
			return domain.PluginInstance{}, nil, domain.InvalidArgument("destination_meta_json must be a JSON object")
		}
	}
	if in.TargetIdempotency != nil && !in.TargetIdempotency.IsValid() {
		return domain.PluginInstance{}, nil, domain.InvalidArgument(`idempotency must be "delivery_id" or "unknown"`)
	}
	if in.TargetMaxAttempts != nil && *in.TargetMaxAttempts < 1 {
		return domain.PluginInstance{}, nil, domain.InvalidArgument("max_attempts must be a positive integer (>= 1)")
	}

	var (
		updated        domain.PluginInstance
		updatedTargets []string
	)
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanPluginInstance(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
				in.InstanceID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("plugin instance %q not found", in.InstanceID))
		}
		if err != nil {
			return fmt.Errorf("load plugin instance %q: %w", in.InstanceID, err)
		}
		if reserved, err := isInstallReservedTx(ctx, wtx.conn, in.InstanceID); err != nil {
			return err
		} else if reserved {
			return domain.Conflict(fmt.Sprintf("plugin instance %q installation is not finalized", in.InstanceID))
		}

		nowISO := domain.FormatUTC(s.clock.Now())

		// If Target plugin, atomically validate & advance config_revision on all bound active targets
		// inside the SAME BEGIN IMMEDIATE transaction so config_json and config_revision never split.
		if cur.Kind == domain.PluginKindTarget {
			rows, err := wtx.conn.QueryContext(
				ctx,
				"SELECT "+targetConfigSelectColumns+
					" FROM target_configs WHERE plugin_instance_id = ? AND deleted_at IS NULL ORDER BY target_id ASC, instance_id ASC",
				cur.InstanceID,
			)
			if err != nil {
				return fmt.Errorf("query bound target configs for %q: %w", cur.InstanceID, err)
			}
			var targets []domain.TargetConfig
			for rows.Next() {
				tc, scanErr := scanTargetConfig(rows)
				if scanErr != nil {
					_ = rows.Close()
					return fmt.Errorf("scan bound target config for %q: %w", cur.InstanceID, scanErr)
				}
				targets = append(targets, tc)
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate bound target configs for %q: %w", cur.InstanceID, rowsErr)
			}
			if closeErr := rows.Close(); closeErr != nil {
				return fmt.Errorf("close bound target configs for %q: %w", cur.InstanceID, closeErr)
			}

			for _, tc := range targets {
				if tc.ConfigRevision == math.MaxInt64 {
					return domain.Conflict(fmt.Sprintf("target %q config_revision reached maximum int64 value", tc.TargetID))
				}
				nextRevision := tc.ConfigRevision + 1

				nextDestMeta := append(json.RawMessage(nil), tc.DestinationMetaJSON...)
				if len(in.DestinationMetaJSON) > 0 {
					nextDestMeta = append(json.RawMessage(nil), in.DestinationMetaJSON...)
				}
				nextIdempotency := tc.Idempotency
				if in.TargetIdempotency != nil {
					nextIdempotency = *in.TargetIdempotency
				}
				nextMaxAttempts := tc.MaxAttempts
				if in.TargetMaxAttempts != nil {
					nextMaxAttempts = *in.TargetMaxAttempts
				} else if nextIdempotency == domain.TargetIdempotencyUnknown {
					nextMaxAttempts = 1
				}
				if nextIdempotency == domain.TargetIdempotencyUnknown && nextMaxAttempts != 1 {
					return domain.InvalidArgument(`target with idempotency "unknown" only allows max_attempts to be 1`)
				}

				res, err := wtx.conn.ExecContext(
					ctx,
					`UPDATE target_configs
					 SET destination_meta_json = ?,
					     idempotency = ?,
					     max_attempts = ?,
					     config_revision = ?,
					     updated_at = ?
					 WHERE instance_id = ? AND config_revision = ? AND deleted_at IS NULL`,
					string(nextDestMeta),
					string(nextIdempotency),
					nextMaxAttempts,
					nextRevision,
					nowISO,
					tc.InstanceID,
					tc.ConfigRevision,
				)
				if err != nil {
					return fmt.Errorf("update bound target config %q: %w", tc.TargetID, err)
				}
				affected, err := res.RowsAffected()
				if err != nil {
					return fmt.Errorf("check bound target config rows affected: %w", err)
				}
				if affected != 1 {
					return domain.Conflict(fmt.Sprintf("target %q config_revision changed concurrently", tc.TargetID))
				}
				updatedTargets = append(updatedTargets, tc.TargetID)
			}
		}

		nextConfig := cur.ConfigJSON
		if len(in.ConfigJSON) > 0 {
			nextConfig = append(json.RawMessage(nil), in.ConfigJSON...)
		}
		nextStatus := derivePluginStatus(cur.Enabled, cur.Paused, domain.PluginStatusIdle)
		var nextErrorSummary *string
		// Preserve reapproval_required and its redacted error summary across ordinary config
		// updates; only explicit re-authorization (PluginInstanceUpdateApproval) may clear it.
		if cur.Status == domain.PluginStatusReapprovalRequired {
			nextStatus = domain.PluginStatusReapprovalRequired
			if cur.LastErrorSummary != nil {
				s := *cur.LastErrorSummary
				nextErrorSummary = &s
			}
		}

		_, err = wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET approved_sha256 = ?,
			     approved_manifest_json = ?,
			     approval_record_json = ?,
			     config_json = ?,
			     status = ?,
			     last_error_summary = ?,
			     next_run_at = NULL,
			     updated_at = ?
			 WHERE instance_id = ?`,
			in.ApprovedSHA256,
			string(in.ApprovedManifestJSON),
			string(in.ApprovalRecordJSON),
			string(nextConfig),
			string(nextStatus),
			nullableStringArg(nextErrorSummary),
			nowISO,
			in.InstanceID,
		)
		if err != nil {
			return fmt.Errorf("update plugin instance %q: %w", in.InstanceID, err)
		}

		updated = cur.Clone()
		updated.ApprovedSHA256 = in.ApprovedSHA256
		updated.ApprovedManifestJSON = append(json.RawMessage(nil), in.ApprovedManifestJSON...)
		updated.ApprovalRecordJSON = append(json.RawMessage(nil), in.ApprovalRecordJSON...)
		updated.ConfigJSON = nextConfig
		updated.Status = nextStatus
		updated.LastErrorSummary = nextErrorSummary
		updated.NextRunAt = nil
		updated.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, nil, err
	}
	return updated, updatedTargets, nil
}

// PluginInstanceUpdateApproval atomically replaces the approved SHA-256, manifest snapshot,
// approval record, optional newArtifactPath (when non-empty), and clears reapproval_required
// inside one BEGIN IMMEDIATE transaction without mutating config_json.
func (s *SQLiteStore) PluginInstanceUpdateApproval(
	ctx context.Context,
	instanceID string,
	approvedSHA256 string,
	approvedManifestJSON json.RawMessage,
	approvalRecordJSON json.RawMessage,
	newArtifactPath string,
) (domain.PluginInstance, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if strings.TrimSpace(approvedSHA256) == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("approved_sha256 must be a non-empty string")
	}
	if len(approvedManifestJSON) == 0 || !json.Valid(approvedManifestJSON) {
		return domain.PluginInstance{}, domain.InvalidArgument("approved_manifest_json must be valid JSON")
	}
	if len(approvalRecordJSON) == 0 || !json.Valid(approvalRecordJSON) {
		return domain.PluginInstance{}, domain.InvalidArgument("approval_record_json must be valid JSON")
	}
	trimmedArtifactPath := strings.TrimSpace(newArtifactPath)
	if trimmedArtifactPath != "" && strings.ContainsRune(trimmedArtifactPath, 0) {
		return domain.PluginInstance{}, domain.InvalidArgument("artifact_path must not contain NUL")
	}

	var updated domain.PluginInstance
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanPluginInstance(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
				instanceID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("plugin instance %q not found", instanceID))
		}
		if err != nil {
			return fmt.Errorf("load plugin instance %q: %w", instanceID, err)
		}
		if reserved, err := isInstallReservedTx(ctx, wtx.conn, instanceID); err != nil {
			return err
		} else if reserved {
			return domain.Conflict(fmt.Sprintf("plugin instance %q installation is not finalized", instanceID))
		}

		nextArtifactPath := cur.ArtifactPath
		if trimmedArtifactPath != "" {
			nextArtifactPath = trimmedArtifactPath
		}
		nextStatus := derivePluginStatus(cur.Enabled, cur.Paused, domain.PluginStatusIdle)
		nowISO := domain.FormatUTC(s.clock.Now())

		_, err = wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET artifact_path = ?,
			     approved_sha256 = ?,
			     approved_manifest_json = ?,
			     approval_record_json = ?,
			     status = ?,
			     last_error_summary = NULL,
			     next_run_at = NULL,
			     updated_at = ?
			 WHERE instance_id = ?`,
			nextArtifactPath,
			approvedSHA256,
			string(approvedManifestJSON),
			string(approvalRecordJSON),
			string(nextStatus),
			nowISO,
			instanceID,
		)
		if err != nil {
			return fmt.Errorf("update plugin instance approval %q: %w", instanceID, err)
		}

		// When a source plugin upgrade/reauthorization newly introduces permissions.imap,
		// default its bound active source_key to hidden from external MCP in the same tx.
		// Preserve user preferences if the previously approved manifest already declared IMAP.
		if cur.Kind == domain.PluginKindSource &&
			!manifestDeclaresIMAP(cur.ApprovedManifestJSON) &&
			manifestDeclaresIMAP(approvedManifestJSON) {
			var boundSourceKey string
			srcErr := wtx.conn.QueryRowContext(
				ctx,
				`SELECT source_key FROM sources WHERE bound_instance_id = ? AND status = 'active'`,
				instanceID,
			).Scan(&boundSourceKey)
			if srcErr != nil && !errors.Is(srcErr, sql.ErrNoRows) {
				return fmt.Errorf("resolve active source for imap mcp exclusion %q: %w", instanceID, srcErr)
			}
			if srcErr == nil && boundSourceKey != "" {
				if err := addMCPExcludedSourceKeyTx(ctx, wtx.conn, boundSourceKey, nowISO); err != nil {
					return fmt.Errorf("exclude newly imap-enabled source %q from mcp: %w", boundSourceKey, err)
				}
			}
		}

		// Atomically consolidate any B1-era legacy msg:% transition entities for github-source
		// within the same upgrade/reauthorization transaction (zero events, zero watermark bumps).
		if cur.PluginID == githubSourcePluginID && cur.Kind == domain.PluginKindSource {
			var boundSourceKey string
			srcErr := wtx.conn.QueryRowContext(
				ctx,
				`SELECT source_key FROM sources WHERE bound_instance_id = ? AND status = 'active'`,
				instanceID,
			).Scan(&boundSourceKey)
			if srcErr != nil && !errors.Is(srcErr, sql.ErrNoRows) {
				return fmt.Errorf("resolve active source for github consolidation %q: %w", instanceID, srcErr)
			}
			if srcErr == nil && boundSourceKey != "" {
				if err := s.consolidateLegacyGitHubEntitiesTx(ctx, wtx.conn, boundSourceKey); err != nil {
					return err
				}
			}
		}

		updated = cur.Clone()
		updated.ArtifactPath = nextArtifactPath
		updated.ApprovedSHA256 = approvedSHA256
		updated.ApprovedManifestJSON = append(json.RawMessage(nil), approvedManifestJSON...)
		updated.ApprovalRecordJSON = append(json.RawMessage(nil), approvalRecordJSON...)
		updated.Status = nextStatus
		updated.LastErrorSummary = nil
		updated.NextRunAt = nil
		updated.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, err
	}
	return updated, nil
}

// PluginInstanceSetEnabledPaused updates enabled/paused flags and derives the matching status.
func (s *SQLiteStore) PluginInstanceSetEnabledPaused(
	ctx context.Context,
	instanceID string,
	enabled *bool,
	paused *bool,
) (domain.PluginInstance, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("instance_id must be a non-empty string")
	}

	var updated domain.PluginInstance
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanPluginInstance(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
				instanceID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("plugin instance %q not found", instanceID))
		}
		if err != nil {
			return fmt.Errorf("load plugin instance %q: %w", instanceID, err)
		}
		if reserved, err := isInstallReservedTx(ctx, wtx.conn, instanceID); err != nil {
			return err
		} else if reserved {
			return domain.Conflict(fmt.Sprintf("plugin instance %q installation is not finalized", instanceID))
		}

		nextEnabled := cur.Enabled
		if enabled != nil {
			nextEnabled = *enabled
		}
		nextPaused := cur.Paused
		if paused != nil {
			nextPaused = *paused
		}
		nextStatus := cur.Status
		var nextRunAt *string
		if cur.Status == domain.PluginStatusReapprovalRequired {
			// R1 / F7: Disabling, re-enabling, pausing, or resuming MUST NEVER clear
			// reapproval_required or its redacted error summary. Only explicit
			// PluginInstanceUpdateApproval (ReauthorizePlugin) may clear it.
			nextStatus = domain.PluginStatusReapprovalRequired
			nextRunAt = nil
		} else {
			nextStatus = derivePluginStatus(nextEnabled, nextPaused, domain.PluginStatusIdle)
			if nextEnabled && !nextPaused {
				nextRunAt = cur.NextRunAt
			}
		}
		nowISO := domain.FormatUTC(s.clock.Now())

		_, err = wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET enabled = ?, paused = ?, status = ?, next_run_at = ?, updated_at = ?
			 WHERE instance_id = ?`,
			boolToInt(nextEnabled),
			boolToInt(nextPaused),
			string(nextStatus),
			nullableStringArg(nextRunAt),
			nowISO,
			instanceID,
		)
		if err != nil {
			return fmt.Errorf("update plugin instance state %q: %w", instanceID, err)
		}

		updated = cur.Clone()
		updated.Enabled = nextEnabled
		updated.Paused = nextPaused
		updated.Status = nextStatus
		updated.NextRunAt = nextRunAt
		updated.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, err
	}
	return updated, nil
}

// PluginApprovalExpectation identifies the exact approved artifact & approval snapshot that a
// verification run inspected, preventing stale pre-upgrade runs from marking an upgraded instance
// reapproval_required (R2).
type PluginApprovalExpectation struct {
	ArtifactPath       string
	ApprovedSHA256     string
	ApprovalRecordJSON json.RawMessage
}

// PluginInstanceMarkReapprovalIfMatching atomically marks an instance reapproval_required inside
// a single BEGIN IMMEDIATE transaction ONLY IF the persisted row still matches expect
// (artifact_path, approved_sha256, and approval_record_json). If the instance was concurrently
// upgraded, re-authorized, or uninstalled, returns (false, nil) without modifying the row.
func (s *SQLiteStore) PluginInstanceMarkReapprovalIfMatching(
	ctx context.Context,
	instanceID string,
	expect PluginApprovalExpectation,
	lastRunAt *string,
	lastErrorSummary *string,
) (bool, error) {
	if strings.TrimSpace(instanceID) == "" {
		return false, domain.InvalidArgument("instance_id must be a non-empty string")
	}

	var marked bool
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanPluginInstance(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
				instanceID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			marked = false
			return nil
		}
		if err != nil {
			return fmt.Errorf("load plugin instance %q for conditional reapproval: %w", instanceID, err)
		}

		if cur.ArtifactPath != expect.ArtifactPath ||
			!strings.EqualFold(cur.ApprovedSHA256, expect.ApprovedSHA256) ||
			string(cur.ApprovalRecordJSON) != string(expect.ApprovalRecordJSON) {
			marked = false
			return nil
		}

		effectiveLastRunAt := cur.LastRunAt
		if lastRunAt != nil {
			v := *lastRunAt
			effectiveLastRunAt = &v
		}
		nowISO := domain.FormatUTC(s.clock.Now())

		_, err = wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET status = ?, last_run_at = ?, last_error_summary = ?, next_run_at = NULL, updated_at = ?
			 WHERE instance_id = ?`,
			string(domain.PluginStatusReapprovalRequired),
			nullableStringArg(effectiveLastRunAt),
			nullableStringArg(lastErrorSummary),
			nowISO,
			instanceID,
		)
		if err != nil {
			return fmt.Errorf("mark plugin instance %q reapproval_required: %w", instanceID, err)
		}
		marked = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return marked, nil
}

// PluginInstanceRecordRunStateIfMatching atomically updates operational status, last_run_at,
// redacted last_error_summary, and next_run_at ONLY IF the persisted row still matches expect
// (artifact_path, approved_sha256, approval_record_json). If the instance was concurrently
// upgraded, re-authorized, or uninstalled, returns (cur, false, nil) without mutating the row (R2-a/R2-b).
func (s *SQLiteStore) PluginInstanceRecordRunStateIfMatching(
	ctx context.Context,
	instanceID string,
	expect PluginApprovalExpectation,
	status domain.PluginInstanceStatus,
	lastRunAt *string,
	lastErrorSummary *string,
	nextRunAt *string,
) (domain.PluginInstance, bool, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.PluginInstance{}, false, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if !status.IsValid() {
		return domain.PluginInstance{}, false, domain.InvalidArgument(fmt.Sprintf("invalid plugin status %q", status))
	}

	var (
		updated domain.PluginInstance
		matched bool
	)
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanPluginInstance(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
				instanceID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			matched = false
			return nil
		}
		if err != nil {
			return fmt.Errorf("load plugin instance %q for conditional run state: %w", instanceID, err)
		}

		if cur.ArtifactPath != expect.ArtifactPath ||
			!strings.EqualFold(cur.ApprovedSHA256, expect.ApprovedSHA256) ||
			string(cur.ApprovalRecordJSON) != string(expect.ApprovalRecordJSON) {
			updated = cur
			matched = false
			return nil
		}

		effectiveLastRunAt := cur.LastRunAt
		if lastRunAt != nil {
			v := *lastRunAt
			effectiveLastRunAt = &v
		}
		effectiveStatus := status
		effectiveErrorSummary := lastErrorSummary
		effectiveNextRunAt := nextRunAt
		if cur.Status == domain.PluginStatusReapprovalRequired &&
			status != domain.PluginStatusReapprovalRequired {
			effectiveStatus = domain.PluginStatusReapprovalRequired
			effectiveErrorSummary = cur.LastErrorSummary
			effectiveNextRunAt = nil
		}
		nowISO := domain.FormatUTC(s.clock.Now())

		_, err = wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET status = ?, last_run_at = ?, last_error_summary = ?, next_run_at = ?, updated_at = ?
			 WHERE instance_id = ?`,
			string(effectiveStatus),
			nullableStringArg(effectiveLastRunAt),
			nullableStringArg(effectiveErrorSummary),
			nullableStringArg(effectiveNextRunAt),
			nowISO,
			instanceID,
		)
		if err != nil {
			return fmt.Errorf("update plugin instance run state %q: %w", instanceID, err)
		}

		updated = cur.Clone()
		updated.Status = effectiveStatus
		updated.LastRunAt = effectiveLastRunAt
		if effectiveErrorSummary != nil {
			v := *effectiveErrorSummary
			updated.LastErrorSummary = &v
		} else {
			updated.LastErrorSummary = nil
		}
		if effectiveNextRunAt != nil {
			v := *effectiveNextRunAt
			updated.NextRunAt = &v
		} else {
			updated.NextRunAt = nil
		}
		updated.UpdatedAt = nowISO
		matched = true
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, false, err
	}
	return updated, matched, nil
}

// PluginInstanceClearRunningIfMatching clears status from "running" back to its derived idle
// state ONLY IF the persisted row still matches expect (artifact_path, approved_sha256,
// approval_record_json) AND its current persisted status is strictly "running".
// It NEVER modifies last_error_summary, last_run_at, next_run_at, or non-running states
// (paused, disabled, reapproval_required, error, idle) (R2-a).
func (s *SQLiteStore) PluginInstanceClearRunningIfMatching(
	ctx context.Context,
	instanceID string,
	expect PluginApprovalExpectation,
) (bool, error) {
	if strings.TrimSpace(instanceID) == "" {
		return false, domain.InvalidArgument("instance_id must be a non-empty string")
	}

	var cleared bool
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanPluginInstance(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
				instanceID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			cleared = false
			return nil
		}
		if err != nil {
			return fmt.Errorf("load plugin instance %q for conditional clear running: %w", instanceID, err)
		}

		if cur.Status != domain.PluginStatusRunning {
			cleared = false
			return nil
		}
		if cur.ArtifactPath != expect.ArtifactPath ||
			!strings.EqualFold(cur.ApprovedSHA256, expect.ApprovedSHA256) ||
			string(cur.ApprovalRecordJSON) != string(expect.ApprovalRecordJSON) {
			cleared = false
			return nil
		}

		nextStatus := derivePluginStatus(cur.Enabled, cur.Paused, domain.PluginStatusIdle)
		nowISO := domain.FormatUTC(s.clock.Now())
		_, err = wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET status = ?, updated_at = ?
			 WHERE instance_id = ?`,
			string(nextStatus),
			nowISO,
			instanceID,
		)
		if err != nil {
			return fmt.Errorf("clear running status for plugin instance %q: %w", instanceID, err)
		}
		cleared = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return cleared, nil
}

// PluginInstanceDelete tombstones any active bound source row (preserving display_name, entities,
// and historical messages) and removes the plugin instance along with its isolated plugin_kv and
// source_checkpoints inside ONE BEGIN IMMEDIATE transaction.
func (s *SQLiteStore) PluginInstanceDelete(ctx context.Context, instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return domain.InvalidArgument("instance_id must be a non-empty string")
	}

	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		nowISO := domain.FormatUTC(s.clock.Now())

		// Capture any active bound source_key before tombstoning so we can also purge any
		// legacy_github_obs_guard:<source_key> entry in app_settings within the same tx.
		var boundSourceKey string
		srcErr := wtx.conn.QueryRowContext(
			ctx,
			"SELECT source_key FROM sources WHERE bound_instance_id = ? AND status = 'active'",
			instanceID,
		).Scan(&boundSourceKey)
		if srcErr != nil && !errors.Is(srcErr, sql.ErrNoRows) {
			return fmt.Errorf("lookup bound source for delete %q: %w", instanceID, srcErr)
		}

		// Tombstone active bound source BEFORE deleting plugin_instances to satisfy FK constraint.
		if _, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE sources
			 SET status = 'tombstoned', bound_instance_id = NULL, updated_at = ?
			 WHERE bound_instance_id = ? AND status = 'active'`,
			nowISO,
			instanceID,
		); err != nil {
			return fmt.Errorf("tombstone bound source for %q: %w", instanceID, err)
		}

		res, err := wtx.conn.ExecContext(
			ctx,
			"DELETE FROM plugin_instances WHERE instance_id = ?",
			instanceID,
		)
		if err != nil {
			return fmt.Errorf("delete plugin instance %q: %w", instanceID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("check deleted plugin instance rows: %w", err)
		}
		if affected == 0 {
			return domain.NotFound(fmt.Sprintf("plugin instance %q not found", instanceID))
		}
		if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM plugin_kv WHERE instance_id = ?", instanceID); err != nil {
			return fmt.Errorf("delete plugin_kv for %q: %w", instanceID, err)
		}
		if _, err := wtx.conn.ExecContext(ctx, "DELETE FROM source_checkpoints WHERE instance_id = ?", instanceID); err != nil {
			return fmt.Errorf("delete source_checkpoints for %q: %w", instanceID, err)
		}
		if boundSourceKey != "" {
			if err := deleteLegacyGitHubObsGuardTx(ctx, wtx.conn, boundSourceKey); err != nil {
				return err
			}
		}
		return nil
	})
}

// PluginInstanceUpdateApprovalRecord atomically updates only approval_record_json on a finalized
// plugin instance without clearing reapproval_required or mutating config_json (used when binding
// or clearing IMAP credential-endpoint metadata after Keychain operations succeed).
func (s *SQLiteStore) PluginInstanceUpdateApprovalRecord(
	ctx context.Context,
	instanceID string,
	approvalRecordJSON json.RawMessage,
) (domain.PluginInstance, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if len(approvalRecordJSON) == 0 || !json.Valid(approvalRecordJSON) {
		return domain.PluginInstance{}, domain.InvalidArgument("approval_record_json must be valid JSON")
	}

	var updated domain.PluginInstance
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanPluginInstance(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+pluginInstanceSelectColumns+" FROM plugin_instances WHERE instance_id = ?",
				instanceID,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("plugin instance %q not found", instanceID))
		}
		if err != nil {
			return fmt.Errorf("load plugin instance %q: %w", instanceID, err)
		}
		if reserved, err := isInstallReservedTx(ctx, wtx.conn, instanceID); err != nil {
			return err
		} else if reserved {
			return domain.Conflict(fmt.Sprintf("plugin instance %q installation is not finalized", instanceID))
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		if _, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET approval_record_json = ?, updated_at = ?
			 WHERE instance_id = ?`,
			string(approvalRecordJSON),
			nowISO,
			instanceID,
		); err != nil {
			return fmt.Errorf("update plugin instance approval record %q: %w", instanceID, err)
		}

		updated = cur.Clone()
		updated.ApprovalRecordJSON = append(json.RawMessage(nil), approvalRecordJSON...)
		updated.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, err
	}
	return updated, nil
}

// PluginInstanceUpdateReservedApprovalRecord atomically updates approval_record_json on an
// unfinalized Phase-1 reserved plugin instance after verifying ownership via reservationToken.
func (s *SQLiteStore) PluginInstanceUpdateReservedApprovalRecord(
	ctx context.Context,
	instanceID string,
	reservationToken string,
	approvalRecordJSON json.RawMessage,
) error {
	if strings.TrimSpace(instanceID) == "" {
		return domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if strings.TrimSpace(reservationToken) == "" {
		return domain.InvalidArgument("reservation_token must be a non-empty string")
	}
	if len(approvalRecordJSON) == 0 || !json.Valid(approvalRecordJSON) {
		return domain.InvalidArgument("approval_record_json must be valid JSON")
	}

	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		if err := verifyInstallReservationTokenTx(ctx, wtx.conn, instanceID, reservationToken); err != nil {
			return err
		}
		nowISO := domain.FormatUTC(s.clock.Now())
		if _, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET approval_record_json = ?, updated_at = ?
			 WHERE instance_id = ?`,
			string(approvalRecordJSON),
			nowISO,
			instanceID,
		); err != nil {
			return fmt.Errorf("update reserved approval record %q: %w", instanceID, err)
		}
		return nil
	})
}

func manifestDeclaresIMAP(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var probe struct {
		Permissions struct {
			IMAP json.RawMessage `json:"imap"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	trimmed := strings.TrimSpace(string(probe.Permissions.IMAP))
	return trimmed != "" && trimmed != "null"
}

func derivePluginStatus(enabled, paused bool, fallback domain.PluginInstanceStatus) domain.PluginInstanceStatus {
	if !enabled {
		return domain.PluginStatusDisabled
	}
	if paused {
		return domain.PluginStatusPaused
	}
	return fallback
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func nullableStringArg(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}
