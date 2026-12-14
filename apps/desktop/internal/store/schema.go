package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

// SupportedSchemaVersion is the current independent Desktop SQLite schema version.
// Desktop intentionally does not migrate or import legacy TypeScript v1 databases.
const SupportedSchemaVersion = 1

const desktopSchemaV1SQL = `
CREATE TABLE messages (
  id TEXT PRIMARY KEY,
  source_id TEXT NOT NULL,
  external_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  title TEXT NOT NULL,
  content TEXT NOT NULL,
  content_type TEXT NOT NULL,
  received_at TEXT NOT NULL,
  occurred_at TEXT,
  original_url TEXT,
  metadata_json TEXT,
  read_status TEXT NOT NULL DEFAULT 'unread',
  read_at TEXT,
  triage_status TEXT NOT NULL DEFAULT 'untriaged',
  labels_json TEXT NOT NULL DEFAULT '[]',
  summary TEXT,
  triaged_by TEXT,
  triaged_at TEXT,
  triage_revision INTEGER NOT NULL DEFAULT 0,
  UNIQUE(source_id, external_id)
);

CREATE TABLE target_configs (
  instance_id TEXT PRIMARY KEY,
  target_id TEXT NOT NULL,
  plugin_instance_id TEXT NOT NULL,
  destination_meta_json TEXT NOT NULL DEFAULT '{}',
  idempotency TEXT NOT NULL,
  max_attempts INTEGER NOT NULL DEFAULT 1,
  config_revision INTEGER NOT NULL DEFAULT 1,
  deleted_at TEXT,
  updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX idx_target_configs_active_target_id
  ON target_configs (target_id)
  WHERE deleted_at IS NULL;

CREATE TABLE deliveries (
  id TEXT PRIMARY KEY,
  message_id TEXT NOT NULL REFERENCES messages(id),
  target_id TEXT NOT NULL,
  target_instance_id TEXT NOT NULL REFERENCES target_configs(instance_id),
  config_revision INTEGER NOT NULL,
  target_idempotency TEXT NOT NULL,
  request_id TEXT NOT NULL UNIQUE,
  status TEXT NOT NULL,
  attempt_count INTEGER NOT NULL DEFAULT 0,
  max_attempts INTEGER NOT NULL DEFAULT 1,
  send_attempted INTEGER NOT NULL DEFAULT 0,
  claim_id TEXT,
  lease_expires_at TEXT,
  finalized_by TEXT,
  receipt_json TEXT,
  error_json TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  type TEXT NOT NULL,
  recorded_at TEXT NOT NULL,
  entity_id TEXT NOT NULL,
  source_id TEXT NOT NULL,
  target_id TEXT,
  payload_json TEXT NOT NULL
);

CREATE TABLE resource_watermarks (
  resource_key TEXT PRIMARY KEY,
  latest_seq INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL
);

CREATE TABLE source_checkpoints (
  instance_id TEXT PRIMARY KEY,
  revision INTEGER NOT NULL DEFAULT 0,
  checkpoint_json TEXT,
  updated_at TEXT NOT NULL
);

CREATE TABLE plugin_kv (
  instance_id TEXT NOT NULL,
  key TEXT NOT NULL,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (instance_id, key)
);

CREATE TABLE pending_dispatches (
  request_id TEXT PRIMARY KEY,
  message_id TEXT NOT NULL REFERENCES messages(id),
  target_id TEXT NOT NULL,
  target_instance_id TEXT NOT NULL REFERENCES target_configs(instance_id),
  created_at TEXT NOT NULL,
  status TEXT NOT NULL
);

CREATE INDEX idx_messages_received_order
  ON messages (received_at DESC, id DESC);

CREATE INDEX idx_deliveries_message_order
  ON deliveries (message_id, created_at ASC, id ASC);

CREATE INDEX idx_deliveries_created_desc
  ON deliveries (created_at DESC, id DESC);

CREATE INDEX idx_deliveries_target_status_order
  ON deliveries (target_id, status, updated_at ASC, created_at ASC, id ASC);

CREATE INDEX idx_deliveries_claimed_expiry
  ON deliveries (status, lease_expires_at);

CREATE INDEX idx_events_type_seq
  ON events (type, seq ASC);

CREATE INDEX idx_events_source_seq
  ON events (source_id, seq ASC);

CREATE INDEX idx_events_target_seq
  ON events (target_id, seq ASC);
`

func (s *SQLiteStore) initSchema(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		var version int
		if err := wtx.conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return fmt.Errorf("read PRAGMA user_version: %w", err)
		}

		if version > SupportedSchemaVersion || version < 0 {
			return domain.UnsupportedSchemaVersion(version, SupportedSchemaVersion)
		}

		if version == SupportedSchemaVersion {
			return nil
		}

		// Reject unversioned pre-existing databases (e.g. legacy TS SQLite files) rather than
		// silently migrating or partially creating tables.
		var existingTables int
		if err := wtx.conn.QueryRowContext(
			ctx,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'",
		).Scan(&existingTables); err != nil {
			return fmt.Errorf("inspect existing tables: %w", err)
		}
		if existingTables > 0 {
			return domain.UnsupportedSchemaVersion(version, SupportedSchemaVersion)
		}

		if _, err := wtx.conn.ExecContext(ctx, desktopSchemaV1SQL); err != nil {
			return fmt.Errorf("apply desktop schema v1: %w", err)
		}

		nowISO := domain.FormatUTC(s.clock.Now())
		for _, key := range []string{domain.ResourceURIEvents, domain.ResourceURIInbox} {
			if _, err := wtx.conn.ExecContext(
				ctx,
				"INSERT INTO resource_watermarks (resource_key, latest_seq, updated_at) VALUES (?, 0, ?)",
				key,
				nowISO,
			); err != nil {
				return fmt.Errorf("seed resource watermark %q: %w", key, err)
			}
		}

		if _, err := wtx.conn.ExecContext(
			ctx,
			fmt.Sprintf("PRAGMA user_version = %d", SupportedSchemaVersion),
		); err != nil {
			return fmt.Errorf("set PRAGMA user_version: %w", err)
		}

		return nil
	})
}

func scanNullableString(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}
