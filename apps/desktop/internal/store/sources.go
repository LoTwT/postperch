package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

const sourceSelectColumns = `
	source_key, plugin_id, display_name, status, bound_instance_id,
	auto_archive_on_terminal, created_at, updated_at
`

func scanSource(scanner rowScanner) (domain.Source, error) {
	var (
		src         domain.Source
		status      string
		boundInst   sql.NullString
		autoArchive int
	)
	if err := scanner.Scan(
		&src.SourceKey,
		&src.PluginID,
		&src.DisplayName,
		&status,
		&boundInst,
		&autoArchive,
		&src.CreatedAt,
		&src.UpdatedAt,
	); err != nil {
		return domain.Source{}, err
	}
	src.Status = domain.SourceStatus(status)
	src.BoundInstanceID = scanNullableString(boundInst)
	src.AutoArchiveOnTerminal = autoArchive != 0
	return src, nil
}

// ensureOrphanTombstoneSourceTx creates a non-restorable tombstoned sources row (plugin_id = ”)
// if sourceKey does not yet exist, preserving FK integrity for direct MessageCreate callers.
func ensureOrphanTombstoneSourceTx(ctx context.Context, conn *sql.Conn, sourceKey, nowISO string) error {
	_, err := conn.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO sources (
			source_key, plugin_id, display_name, status, bound_instance_id,
			auto_archive_on_terminal, created_at, updated_at
		) VALUES (?, '', ?, 'tombstoned', NULL, 0, ?, ?)`,
		sourceKey,
		sourceKey,
		nowISO,
		nowISO,
	)
	if err != nil {
		return fmt.Errorf("ensure orphan tombstone source %q: %w", sourceKey, err)
	}
	return nil
}

// resolveActiveSourceKeyTx resolves the active source_key bound to a source plugin instance.
func resolveActiveSourceKeyTx(ctx context.Context, conn *sql.Conn, instanceID string) (string, error) {
	sourceKey, _, err := resolveActiveSourceMetaTx(ctx, conn, instanceID)
	return sourceKey, err
}

func resolveActiveSourceMetaTx(ctx context.Context, conn *sql.Conn, instanceID string) (string, string, error) {
	var (
		sourceKey string
		pluginID  string
	)
	err := conn.QueryRowContext(
		ctx,
		`SELECT source_key, plugin_id FROM sources WHERE bound_instance_id = ? AND status = 'active'`,
		instanceID,
	).Scan(&sourceKey, &pluginID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", domain.Conflict(fmt.Sprintf("source plugin instance %q has no active bound source", instanceID))
	}
	if err != nil {
		return "", "", fmt.Errorf("resolve active source for instance %q: %w", instanceID, err)
	}
	return sourceKey, pluginID, nil
}

// SourceGet fetches a single source by source_key.
func (s *SQLiteStore) SourceGet(ctx context.Context, sourceKey string) (domain.Source, error) {
	if strings.TrimSpace(sourceKey) == "" {
		return domain.Source{}, domain.InvalidArgument("source_key must be a non-empty string")
	}
	src, err := scanSource(
		s.db.QueryRowContext(
			ctx,
			"SELECT "+sourceSelectColumns+" FROM sources WHERE source_key = ?",
			sourceKey,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Source{}, domain.NotFound(fmt.Sprintf("source %q not found", sourceKey))
	}
	if err != nil {
		return domain.Source{}, fmt.Errorf("query source %q: %w", sourceKey, err)
	}
	return src, nil
}

// SourceGetByBoundInstance fetches the active source bound to a source plugin instance.
func (s *SQLiteStore) SourceGetByBoundInstance(ctx context.Context, instanceID string) (domain.Source, error) {
	if strings.TrimSpace(instanceID) == "" {
		return domain.Source{}, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	src, err := scanSource(
		s.db.QueryRowContext(
			ctx,
			"SELECT "+sourceSelectColumns+" FROM sources WHERE bound_instance_id = ? AND status = 'active'",
			instanceID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Source{}, domain.NotFound(fmt.Sprintf("active source for instance %q not found", instanceID))
	}
	if err != nil {
		return domain.Source{}, fmt.Errorf("query source by bound instance %q: %w", instanceID, err)
	}
	return src, nil
}

// ListSources lists persisted sources with optional status and plugin_id filters.
func (s *SQLiteStore) ListSources(ctx context.Context, in domain.SourceListInput) ([]domain.Source, error) {
	var conditions []string
	var args []any
	if in.Status != nil {
		if !in.Status.IsValid() {
			return nil, domain.InvalidArgument(`status must be "active" or "tombstoned"`)
		}
		conditions = append(conditions, "status = ?")
		args = append(args, string(*in.Status))
	}
	if in.PluginID != nil {
		conditions = append(conditions, "plugin_id = ?")
		args = append(args, *in.PluginID)
	}

	query := "SELECT " + sourceSelectColumns + " FROM sources"
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY created_at ASC, source_key ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	out := []domain.Source{}
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, fmt.Errorf("scan source row: %w", err)
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source rows: %w", err)
	}
	return out, nil
}

// ListTombstonedSources lists restorable tombstoned sources (excluding unknown plugin_id=” orphans).
// If pluginID is non-empty, only tombstones belonging to that exact plugin_id are returned.
func (s *SQLiteStore) ListTombstonedSources(ctx context.Context, pluginID string) ([]domain.Source, error) {
	query := "SELECT " + sourceSelectColumns +
		" FROM sources WHERE status = 'tombstoned' AND bound_instance_id IS NULL AND plugin_id != ''"
	var args []any
	if trimmed := strings.TrimSpace(pluginID); trimmed != "" {
		query += " AND plugin_id = ?"
		args = append(args, trimmed)
	}
	query += " ORDER BY updated_at DESC, source_key ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list tombstoned sources: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	out := []domain.Source{}
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, fmt.Errorf("scan tombstoned source row: %w", err)
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tombstoned source rows: %w", err)
	}
	return out, nil
}

// SetSourceAutoArchiveOnTerminal updates a source's opt-in auto_archive_on_terminal flag.
func (s *SQLiteStore) SetSourceAutoArchiveOnTerminal(
	ctx context.Context,
	sourceKey string,
	enabled bool,
) (domain.Source, error) {
	if strings.TrimSpace(sourceKey) == "" {
		return domain.Source{}, domain.InvalidArgument("source_key must be a non-empty string")
	}

	var updated domain.Source
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := scanSource(
			wtx.conn.QueryRowContext(
				ctx,
				"SELECT "+sourceSelectColumns+" FROM sources WHERE source_key = ?",
				sourceKey,
			),
		)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NotFound(fmt.Sprintf("source %q not found", sourceKey))
		}
		if err != nil {
			return fmt.Errorf("load source %q: %w", sourceKey, err)
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		if _, err := wtx.conn.ExecContext(
			ctx,
			`UPDATE sources SET auto_archive_on_terminal = ?, updated_at = ? WHERE source_key = ?`,
			boolToInt(enabled),
			nowISO,
			sourceKey,
		); err != nil {
			return fmt.Errorf("update source %q auto_archive_on_terminal: %w", sourceKey, err)
		}

		updated = cur.Clone()
		updated.AutoArchiveOnTerminal = enabled
		updated.UpdatedAt = nowISO
		return nil
	})
	if err != nil {
		return domain.Source{}, err
	}
	return updated, nil
}
