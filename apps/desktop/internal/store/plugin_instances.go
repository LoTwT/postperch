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

// PluginInstanceCreate persists a newly authorized plugin instance.
func (s *SQLiteStore) PluginInstanceCreate(
	ctx context.Context,
	inst domain.PluginInstance,
) (domain.PluginInstance, error) {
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
		return domain.PluginInstance{}, err
	}

	var created domain.PluginInstance
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		var existingID string
		err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT instance_id FROM plugin_instances WHERE instance_id = ?",
			inst.InstanceID,
		).Scan(&existingID)
		if err == nil {
			return domain.Conflict(fmt.Sprintf("plugin instance %q already exists", inst.InstanceID))
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check existing plugin instance %q: %w", inst.InstanceID, err)
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		enabledInt := boolToInt(inst.Enabled)
		pausedInt := boolToInt(inst.Paused)

		_, err = wtx.conn.ExecContext(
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

		created = inst.Clone()
		created.CreatedAt = nowISO
		created.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, err
	}
	return created, nil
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

// PluginInstanceList lists persisted plugin instances, optionally filtered by kind.
func (s *SQLiteStore) PluginInstanceList(
	ctx context.Context,
	kind *domain.PluginKind,
) ([]domain.PluginInstance, error) {
	query := "SELECT " + pluginInstanceSelectColumns + " FROM plugin_instances"
	var args []any
	if kind != nil {
		if !kind.IsValid() {
			return nil, domain.InvalidArgument(`kind must be "source" or "target"`)
		}
		query += " WHERE kind = ?"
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

// PluginInstanceUpdateApproval atomically replaces the approved SHA-256, manifest snapshot,
// approval record, optional display_name/artifact_path/config_json, and clears reapproval_required.
func (s *SQLiteStore) PluginInstanceUpdateApproval(
	ctx context.Context,
	instanceID string,
	approvedSHA256 string,
	approvedManifestJSON json.RawMessage,
	approvalRecordJSON json.RawMessage,
	configJSON json.RawMessage,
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
	if len(configJSON) > 0 {
		if err := domain.ValidateJSONObject(configJSON); err != nil {
			return domain.PluginInstance{}, domain.InvalidArgument("config_json must be a JSON object")
		}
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

		nextConfig := cur.ConfigJSON
		if len(configJSON) > 0 {
			nextConfig = append(json.RawMessage(nil), configJSON...)
		}
		nextStatus := derivePluginStatus(cur.Enabled, cur.Paused, domain.PluginStatusIdle)
		nowISO := domain.FormatUTC(s.clock.Now())

		_, err = wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET approved_sha256 = ?,
			     approved_manifest_json = ?,
			     approval_record_json = ?,
			     config_json = ?,
			     status = ?,
			     last_error_summary = NULL,
			     updated_at = ?
			 WHERE instance_id = ?`,
			approvedSHA256,
			string(approvedManifestJSON),
			string(approvalRecordJSON),
			string(nextConfig),
			string(nextStatus),
			nowISO,
			instanceID,
		)
		if err != nil {
			return fmt.Errorf("update plugin instance approval %q: %w", instanceID, err)
		}

		updated = cur.Clone()
		updated.ApprovedSHA256 = approvedSHA256
		updated.ApprovedManifestJSON = append(json.RawMessage(nil), approvedManifestJSON...)
		updated.ApprovalRecordJSON = append(json.RawMessage(nil), approvalRecordJSON...)
		updated.ConfigJSON = nextConfig
		updated.Status = nextStatus
		updated.LastErrorSummary = nil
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

		nextEnabled := cur.Enabled
		if enabled != nil {
			nextEnabled = *enabled
		}
		nextPaused := cur.Paused
		if paused != nil {
			nextPaused = *paused
		}
		nextStatus := cur.Status
		if cur.Status != domain.PluginStatusReapprovalRequired {
			nextStatus = derivePluginStatus(nextEnabled, nextPaused, domain.PluginStatusIdle)
		} else if !nextEnabled {
			nextStatus = domain.PluginStatusDisabled
		}
		var nextRunAt *string
		if nextEnabled && !nextPaused {
			nextRunAt = cur.NextRunAt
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

// PluginInstanceRecordRunState updates operational status, last_run_at, redacted last_error_summary,
// and next_run_at for a plugin instance.
func (s *SQLiteStore) PluginInstanceRecordRunState(
	ctx context.Context,
	instanceID string,
	status domain.PluginInstanceStatus,
	lastRunAt *string,
	lastErrorSummary *string,
	nextRunAt *string,
) (domain.PluginInstance, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.PluginInstance{}, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if !status.IsValid() {
		return domain.PluginInstance{}, domain.InvalidArgument(fmt.Sprintf("invalid plugin status %q", status))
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

		effectiveLastRunAt := cur.LastRunAt
		if lastRunAt != nil {
			v := *lastRunAt
			effectiveLastRunAt = &v
		}
		nowISO := domain.FormatUTC(s.clock.Now())

		_, err = wtx.conn.ExecContext(
			ctx,
			`UPDATE plugin_instances
			 SET status = ?, last_run_at = ?, last_error_summary = ?, next_run_at = ?, updated_at = ?
			 WHERE instance_id = ?`,
			string(status),
			nullableStringArg(effectiveLastRunAt),
			nullableStringArg(lastErrorSummary),
			nullableStringArg(nextRunAt),
			nowISO,
			instanceID,
		)
		if err != nil {
			return fmt.Errorf("update plugin instance run state %q: %w", instanceID, err)
		}

		updated = cur.Clone()
		updated.Status = status
		updated.LastRunAt = effectiveLastRunAt
		if lastErrorSummary != nil {
			v := *lastErrorSummary
			updated.LastErrorSummary = &v
		} else {
			updated.LastErrorSummary = nil
		}
		if nextRunAt != nil {
			v := *nextRunAt
			updated.NextRunAt = &v
		} else {
			updated.NextRunAt = nil
		}
		updated.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.PluginInstance{}, err
	}
	return updated, nil
}

// PluginInstanceDelete removes a plugin instance along with its isolated plugin_kv and source_checkpoints.
func (s *SQLiteStore) PluginInstanceDelete(ctx context.Context, instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return domain.InvalidArgument("instance_id must be a non-empty string")
	}

	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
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
		return nil
	})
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
