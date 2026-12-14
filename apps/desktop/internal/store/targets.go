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

const targetConfigSelectColumns = `
	instance_id, target_id, plugin_instance_id, destination_meta_json,
	idempotency, max_attempts, config_revision, deleted_at, updated_at
`

func scanTargetConfig(scanner rowScanner) (domain.TargetConfig, error) {
	var (
		cfg         domain.TargetConfig
		destMeta    string
		idempotency string
		deletedAt   sql.NullString
	)
	if err := scanner.Scan(
		&cfg.InstanceID,
		&cfg.TargetID,
		&cfg.PluginInstanceID,
		&destMeta,
		&idempotency,
		&cfg.MaxAttempts,
		&cfg.ConfigRevision,
		&deletedAt,
		&cfg.UpdatedAt,
	); err != nil {
		return domain.TargetConfig{}, err
	}
	cfg.DestinationMetaJSON = json.RawMessage(destMeta)
	cfg.Idempotency = domain.TargetIdempotency(idempotency)
	cfg.DeletedAt = scanNullableString(deletedAt)
	return cfg, nil
}

func queryActiveTargetConfigTx(
	ctx context.Context,
	conn *sql.Conn,
	targetID string,
) (domain.TargetConfig, bool, error) {
	cfg, err := scanTargetConfig(
		conn.QueryRowContext(
			ctx,
			"SELECT "+targetConfigSelectColumns+" FROM target_configs WHERE target_id = ? AND deleted_at IS NULL",
			targetID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TargetConfig{}, false, nil
	}
	if err != nil {
		return domain.TargetConfig{}, false, fmt.Errorf("query active target config %q: %w", targetID, err)
	}
	return cfg, true, nil
}

func queryTargetConfigByInstanceTx(
	ctx context.Context,
	conn *sql.Conn,
	instanceID string,
) (*domain.TargetConfig, error) {
	cfg, err := scanTargetConfig(
		conn.QueryRowContext(
			ctx,
			"SELECT "+targetConfigSelectColumns+" FROM target_configs WHERE instance_id = ?",
			instanceID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query target config instance %q: %w", instanceID, err)
	}
	return &cfg, nil
}

// TargetConfigCreate creates a new active delivery target configuration with a fresh,
// globally non-reusable instance_id and initial config_revision = 1 (R5-a).
func (s *SQLiteStore) TargetConfigCreate(
	ctx context.Context,
	input domain.TargetConfigCreateInput,
) (domain.TargetConfig, error) {
	validated, err := domain.ValidateTargetConfigCreateInput(input)
	if err != nil {
		return domain.TargetConfig{}, err
	}

	var created domain.TargetConfig
	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		if existing, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, validated.TargetID); err != nil {
			return err
		} else if found {
			return domain.Conflict(fmt.Sprintf("active target_id %q already exists (instance %q)", existing.TargetID, existing.InstanceID))
		}

		instanceID := s.idGen.NextID()
		if existingInst, err := queryTargetConfigByInstanceTx(ctx, wtx.conn, instanceID); err != nil {
			return err
		} else if existingInst != nil {
			return domain.Conflict(fmt.Sprintf("target instance_id %q cannot be reused", instanceID))
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		const initialRevision int64 = 1

		if _, err := wtx.conn.ExecContext(
			ctx,
			`INSERT INTO target_configs (
				instance_id, target_id, plugin_instance_id, destination_meta_json,
				idempotency, max_attempts, config_revision, deleted_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
			instanceID,
			validated.TargetID,
			validated.PluginInstanceID,
			string(validated.DestinationMetaJSON),
			string(validated.Idempotency),
			validated.MaxAttempts,
			initialRevision,
			nowISO,
		); err != nil {
			return fmt.Errorf("insert target config %q: %w", validated.TargetID, err)
		}

		created = domain.TargetConfig{
			InstanceID:          instanceID,
			TargetID:            validated.TargetID,
			PluginInstanceID:    validated.PluginInstanceID,
			DestinationMetaJSON: append(json.RawMessage(nil), validated.DestinationMetaJSON...),
			Idempotency:         validated.Idempotency,
			MaxAttempts:         validated.MaxAttempts,
			ConfigRevision:      initialRevision,
			UpdatedAt:           nowISO,
		}
		return nil
	})
	if err != nil {
		return domain.TargetConfig{}, err
	}
	return created, nil
}

// TargetConfigUpdate atomically updates an active target configuration with strict CAS on
// expected_revision and monotonic config_revision advancement (rejecting revision reuse,
// non-positive values, or regression) per R5-a.
func (s *SQLiteStore) TargetConfigUpdate(
	ctx context.Context,
	input domain.TargetConfigUpdateInput,
) (domain.TargetConfig, error) {
	if err := domain.ValidateTargetConfigUpdateInput(input); err != nil {
		return domain.TargetConfig{}, err
	}

	var updated domain.TargetConfig
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		current, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, input.TargetID)
		if err != nil {
			return err
		}
		if !found {
			return domain.NotFound(fmt.Sprintf("active target %q not found", input.TargetID))
		}
		if input.InstanceID != "" && current.InstanceID != input.InstanceID {
			return domain.Conflict(
				fmt.Sprintf("target %q active instance_id is %q, not %q", input.TargetID, current.InstanceID, input.InstanceID),
			)
		}
		if input.ExpectedRevision != current.ConfigRevision {
			return domain.Conflict(
				fmt.Sprintf(
					"target %q config_revision mismatch: expected %d, actual %d",
					current.TargetID,
					input.ExpectedRevision,
					current.ConfigRevision,
				),
			)
		}

		var nextRevision int64
		if input.NewRevision != nil {
			if *input.NewRevision <= current.ConfigRevision {
				return domain.Conflict(
					fmt.Sprintf(
						"target %q config_revision %d must be strictly greater than current revision %d",
						current.TargetID,
						*input.NewRevision,
						current.ConfigRevision,
					),
				)
			}
			nextRevision = *input.NewRevision
		} else {
			if current.ConfigRevision == math.MaxInt64 {
				return domain.Conflict(
					fmt.Sprintf("target %q config_revision reached maximum int64 value", current.TargetID),
				)
			}
			nextRevision = current.ConfigRevision + 1
		}

		nextPluginInstanceID := current.PluginInstanceID
		if input.PluginInstanceID != nil {
			nextPluginInstanceID = *input.PluginInstanceID
		}
		nextDestMeta := append(json.RawMessage(nil), current.DestinationMetaJSON...)
		if len(input.DestinationMetaJSON) > 0 {
			nextDestMeta = append(json.RawMessage(nil), input.DestinationMetaJSON...)
		}
		nextIdempotency := current.Idempotency
		if input.Idempotency != nil {
			nextIdempotency = *input.Idempotency
		}
		nextMaxAttempts := current.MaxAttempts
		if input.MaxAttempts != nil {
			nextMaxAttempts = *input.MaxAttempts
		} else if nextIdempotency == domain.TargetIdempotencyUnknown {
			nextMaxAttempts = 1
		}
		if nextIdempotency == domain.TargetIdempotencyUnknown && nextMaxAttempts != 1 {
			return domain.InvalidArgument(`target with idempotency "unknown" only allows max_attempts to be 1`)
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		res, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE target_configs
			 SET plugin_instance_id = ?,
			     destination_meta_json = ?,
			     idempotency = ?,
			     max_attempts = ?,
			     config_revision = ?,
			     updated_at = ?
			 WHERE instance_id = ? AND config_revision = ? AND deleted_at IS NULL`,
			nextPluginInstanceID,
			string(nextDestMeta),
			string(nextIdempotency),
			nextMaxAttempts,
			nextRevision,
			nowISO,
			current.InstanceID,
			current.ConfigRevision,
		)
		if err != nil {
			return fmt.Errorf("update target config %q: %w", current.TargetID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("check target config update rows affected: %w", err)
		}
		if affected != 1 {
			return domain.Conflict(fmt.Sprintf("target %q config_revision changed concurrently", current.TargetID))
		}

		updated = current.Clone()
		updated.PluginInstanceID = nextPluginInstanceID
		updated.DestinationMetaJSON = nextDestMeta
		updated.Idempotency = nextIdempotency
		updated.MaxAttempts = nextMaxAttempts
		updated.ConfigRevision = nextRevision
		updated.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.TargetConfig{}, err
	}
	return updated, nil
}

// TargetConfigDelete soft-deletes an active target configuration by writing a tombstone
// deleted_at timestamp while preserving instance_id and config_revision for historical FK
// integrity and R5-a mismatch detection.
func (s *SQLiteStore) TargetConfigDelete(ctx context.Context, targetID string) (domain.TargetConfig, error) {
	if strings.TrimSpace(targetID) == "" {
		return domain.TargetConfig{}, domain.InvalidArgument("target_id must be a non-empty string")
	}

	var deleted domain.TargetConfig
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		current, found, err := queryActiveTargetConfigTx(ctx, wtx.conn, targetID)
		if err != nil {
			return err
		}
		if !found {
			return domain.NotFound(fmt.Sprintf("active target %q not found", targetID))
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		res, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE target_configs
			 SET deleted_at = ?, updated_at = ?
			 WHERE instance_id = ? AND deleted_at IS NULL`,
			nowISO,
			nowISO,
			current.InstanceID,
		)
		if err != nil {
			return fmt.Errorf("soft-delete target config %q: %w", targetID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("check target config soft-delete rows affected: %w", err)
		}
		if affected != 1 {
			return domain.NotFound(fmt.Sprintf("active target %q not found", targetID))
		}

		deleted = current.Clone()
		deleted.DeletedAt = domain.Ptr(nowISO)
		deleted.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.TargetConfig{}, err
	}
	return deleted, nil
}

// TargetConfigGet returns the active (non-deleted) target configuration for targetID.
func (s *SQLiteStore) TargetConfigGet(ctx context.Context, targetID string) (domain.TargetConfig, error) {
	if strings.TrimSpace(targetID) == "" {
		return domain.TargetConfig{}, domain.InvalidArgument("target_id must be a non-empty string")
	}

	cfg, err := scanTargetConfig(
		s.db.QueryRowContext(
			ctx,
			"SELECT "+targetConfigSelectColumns+" FROM target_configs WHERE target_id = ? AND deleted_at IS NULL",
			targetID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TargetConfig{}, domain.NotFound(fmt.Sprintf("active target %q not found", targetID))
	}
	if err != nil {
		return domain.TargetConfig{}, fmt.Errorf("query target config %q: %w", targetID, err)
	}
	return cfg, nil
}

// TargetConfigGetByInstanceID returns a target configuration by its immutable instance_id,
// including tombstone-deleted rows for audit and historical delivery resolution.
func (s *SQLiteStore) TargetConfigGetByInstanceID(
	ctx context.Context,
	instanceID string,
) (domain.TargetConfig, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.TargetConfig{}, domain.InvalidArgument("instance_id must be a non-empty string")
	}

	cfg, err := scanTargetConfig(
		s.db.QueryRowContext(
			ctx,
			"SELECT "+targetConfigSelectColumns+" FROM target_configs WHERE instance_id = ?",
			instanceID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TargetConfig{}, domain.NotFound(fmt.Sprintf("target instance %q not found", instanceID))
	}
	if err != nil {
		return domain.TargetConfig{}, fmt.Errorf("query target instance %q: %w", instanceID, err)
	}
	return cfg, nil
}

// TargetConfigList lists active target configurations, or all rows including tombstones when
// includeDeleted is true.
func (s *SQLiteStore) TargetConfigList(ctx context.Context, includeDeleted bool) ([]domain.TargetConfig, error) {
	query := "SELECT " + targetConfigSelectColumns + " FROM target_configs"
	if !includeDeleted {
		query += " WHERE deleted_at IS NULL"
	}
	query += " ORDER BY target_id ASC, instance_id ASC"

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list target configs: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	configs := []domain.TargetConfig{}
	for rows.Next() {
		cfg, err := scanTargetConfig(rows)
		if err != nil {
			return nil, fmt.Errorf("scan target config row: %w", err)
		}
		configs = append(configs, cfg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate target config rows: %w", err)
	}
	return configs, nil
}
