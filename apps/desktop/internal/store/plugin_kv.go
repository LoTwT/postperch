package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

// Default per-key and per-instance isolated KV capacity ceilings.
const (
	DefaultMaxPluginKVKeyBytes         = 256
	DefaultMaxPluginKVValueBytes       = 64 << 10 // 64 KiB
	DefaultMaxPluginKVKeysPerInstance  = 256
	DefaultMaxPluginKVBytesPerInstance = 1 << 20 // 1 MiB
)

// PluginKVLimits configures per-key and per-instance storage limits for plugin_kv.
type PluginKVLimits struct {
	MaxKeyBytes         int
	MaxValueBytes       int
	MaxKeysPerInstance  int
	MaxBytesPerInstance int
}

func resolvePluginKVLimits(in PluginKVLimits) PluginKVLimits {
	out := in
	if out.MaxKeyBytes <= 0 {
		out.MaxKeyBytes = DefaultMaxPluginKVKeyBytes
	}
	if out.MaxValueBytes <= 0 {
		out.MaxValueBytes = DefaultMaxPluginKVValueBytes
	}
	if out.MaxKeysPerInstance <= 0 {
		out.MaxKeysPerInstance = DefaultMaxPluginKVKeysPerInstance
	}
	if out.MaxBytesPerInstance <= 0 {
		out.MaxBytesPerInstance = DefaultMaxPluginKVBytesPerInstance
	}
	return out
}

// PluginKVGet reads a single key scoped strictly to instanceID.
func (s *SQLiteStore) PluginKVGet(ctx context.Context, instanceID, key string) (string, bool, error) {
	if strings.TrimSpace(instanceID) == "" {
		return "", false, domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if key == "" {
		return "", false, domain.InvalidArgument("key must be a non-empty string")
	}

	var value string
	err := s.db.QueryRowContext(
		ctx,
		"SELECT value FROM plugin_kv WHERE instance_id = ? AND key = ?",
		instanceID,
		key,
	).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read plugin_kv (%q, %q): %w", instanceID, key, err)
	}
	return value, true, nil
}

// PluginKVSet writes a key-value entry strictly scoped to instanceID under BEGIN IMMEDIATE.
func (s *SQLiteStore) PluginKVSet(ctx context.Context, instanceID, key, value string) error {
	return s.PluginKVSetWithGuard(ctx, instanceID, key, value, nil)
}

// PluginKVSetWithGuard writes a key-value entry scoped to instanceID, re-validating guard(ctx)
// inside the BEGIN IMMEDIATE transaction after acquiring writeMu (R1-b).
func (s *SQLiteStore) PluginKVSetWithGuard(
	ctx context.Context,
	instanceID, key, value string,
	guard func(context.Context) error,
) error {
	if err := s.validatePluginKVWrite(instanceID, key, value); err != nil {
		return err
	}

	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		if guard != nil {
			if err := guard(ctx); err != nil {
				return err
			}
		}
		nowISO := domain.FormatUTC(s.clock.Now())
		return s.upsertPluginKVTx(ctx, wtx.conn, instanceID, key, value, nowISO)
	})
}

// PluginKVDelete deletes a key scoped strictly to instanceID under BEGIN IMMEDIATE.
func (s *SQLiteStore) PluginKVDelete(ctx context.Context, instanceID, key string) error {
	return s.PluginKVDeleteWithGuard(ctx, instanceID, key, nil)
}

// PluginKVDeleteWithGuard deletes a key scoped to instanceID, re-validating guard(ctx)
// inside the BEGIN IMMEDIATE transaction after acquiring writeMu (R1-b).
func (s *SQLiteStore) PluginKVDeleteWithGuard(
	ctx context.Context,
	instanceID, key string,
	guard func(context.Context) error,
) error {
	if strings.TrimSpace(instanceID) == "" {
		return domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if key == "" {
		return domain.InvalidArgument("key must be a non-empty string")
	}

	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		if guard != nil {
			if err := guard(ctx); err != nil {
				return err
			}
		}
		if _, err := wtx.conn.ExecContext(
			ctx,
			"DELETE FROM plugin_kv WHERE instance_id = ? AND key = ?",
			instanceID,
			key,
		); err != nil {
			return fmt.Errorf("delete plugin_kv (%q, %q): %w", instanceID, key, err)
		}
		return nil
	})
}

func (s *SQLiteStore) validatePluginKVWrite(instanceID, key, value string) error {
	if strings.TrimSpace(instanceID) == "" {
		return domain.InvalidArgument("instance_id must be a non-empty string")
	}
	if key == "" {
		return domain.InvalidArgument("key must be a non-empty string")
	}
	if len(key) > s.kvLimits.MaxKeyBytes {
		return domain.InvalidArgument(fmt.Sprintf("plugin_kv key length %d exceeds limit %d bytes", len(key), s.kvLimits.MaxKeyBytes))
	}
	if len(value) > s.kvLimits.MaxValueBytes {
		return domain.InvalidArgument(fmt.Sprintf("plugin_kv value length %d exceeds limit %d bytes", len(value), s.kvLimits.MaxValueBytes))
	}
	return nil
}

func (s *SQLiteStore) upsertPluginKVTx(
	ctx context.Context,
	conn *sql.Conn,
	instanceID, key, value, nowISO string,
) error {
	if err := s.validatePluginKVWrite(instanceID, key, value); err != nil {
		return err
	}

	var (
		otherKeyCount  int
		otherByteTotal int
	)
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(key AS BLOB)) + LENGTH(CAST(value AS BLOB))), 0)
		 FROM plugin_kv
		 WHERE instance_id = ? AND key != ?`,
		instanceID,
		key,
	).Scan(&otherKeyCount, &otherByteTotal); err != nil {
		return fmt.Errorf("check plugin_kv quota for %q: %w", instanceID, err)
	}

	if otherKeyCount+1 > s.kvLimits.MaxKeysPerInstance {
		return domain.InvalidArgument(
			fmt.Sprintf("plugin_kv instance %q exceeds max keys limit %d", instanceID, s.kvLimits.MaxKeysPerInstance),
		)
	}
	newTotalBytes := otherByteTotal + len(key) + len(value)
	if newTotalBytes > s.kvLimits.MaxBytesPerInstance {
		return domain.InvalidArgument(
			fmt.Sprintf("plugin_kv instance %q exceeds max bytes limit %d", instanceID, s.kvLimits.MaxBytesPerInstance),
		)
	}

	if _, err := conn.ExecContext(
		ctx,
		`INSERT INTO plugin_kv (instance_id, key, value, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(instance_id, key) DO UPDATE SET
		   value = excluded.value,
		   updated_at = excluded.updated_at`,
		instanceID,
		key,
		value,
		nowISO,
	); err != nil {
		return fmt.Errorf("upsert plugin_kv (%q, %q): %w", instanceID, key, err)
	}
	return nil
}
