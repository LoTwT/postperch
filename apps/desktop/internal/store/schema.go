package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

// SupportedSchemaVersion is the current independent Desktop SQLite schema version.
// Desktop intentionally does not migrate or import legacy TypeScript v1 databases.
// Baseline Desktop v1/v2 databases (with DesktopApplicationID) upgrade transactionally to v3.
const SupportedSchemaVersion = 3

// DesktopApplicationID identifies SQLite files created by PostPerch Desktop ("PPD1" in ASCII).
// Together with SupportedSchemaVersion and schema verification, this prevents opening legacy
// TypeScript v1 databases (which also use user_version=1 with application_id=0).
const DesktopApplicationID int32 = 0x50504431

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

const desktopSchemaV1ToV2SQL = `
CREATE TABLE IF NOT EXISTS plugin_instances (
  instance_id TEXT PRIMARY KEY,
  plugin_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  display_name TEXT NOT NULL,
  artifact_path TEXT NOT NULL,
  approved_sha256 TEXT NOT NULL,
  approved_manifest_json TEXT NOT NULL,
  approval_record_json TEXT NOT NULL,
  config_json TEXT NOT NULL DEFAULT '{}',
  enabled INTEGER NOT NULL DEFAULT 1,
  paused INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'idle',
  last_run_at TEXT,
  last_error_summary TEXT,
  next_run_at TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_plugin_instances_kind_enabled
  ON plugin_instances (kind, enabled, paused, instance_id);
`

const desktopSchemaV2ToV3SQL = `
CREATE TABLE IF NOT EXISTS app_settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
`

func (s *SQLiteStore) initSchema(ctx context.Context) error {
	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		var version int
		if err := wtx.conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return fmt.Errorf("read PRAGMA user_version: %w", err)
		}

		var appID int32
		if err := wtx.conn.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
			return fmt.Errorf("read PRAGMA application_id: %w", err)
		}

		if version > SupportedSchemaVersion || version < 0 {
			return domain.UnsupportedSchemaVersion(version, SupportedSchemaVersion)
		}

		if version == 1 || version == 2 {
			if appID != DesktopApplicationID {
				return domain.UnsupportedSchema(
					fmt.Sprintf(
						"database user_version=%d has non-desktop application_id=0x%08x (expected 0x%08x)",
						version,
						uint32(appID),
						uint32(DesktopApplicationID),
					),
				)
			}
			if version == 1 {
				if err := verifyDesktopSchemaV1(ctx, wtx.conn); err != nil {
					return err
				}
				if _, err := wtx.conn.ExecContext(ctx, desktopSchemaV1ToV2SQL); err != nil {
					return fmt.Errorf("upgrade desktop schema v1 -> v2: %w", err)
				}
			}
			if err := verifyDesktopSchemaV2(ctx, wtx.conn); err != nil {
				return err
			}
			if _, err := wtx.conn.ExecContext(ctx, desktopSchemaV2ToV3SQL); err != nil {
				return fmt.Errorf("upgrade desktop schema v2 -> v3: %w", err)
			}
			if err := verifyDesktopSchemaV3(ctx, wtx.conn); err != nil {
				return err
			}
			if _, err := wtx.conn.ExecContext(
				ctx,
				fmt.Sprintf("PRAGMA user_version = %d", SupportedSchemaVersion),
			); err != nil {
				return fmt.Errorf("set upgraded PRAGMA user_version: %w", err)
			}
			return nil
		}

		if version == SupportedSchemaVersion {
			if appID != DesktopApplicationID {
				return domain.UnsupportedSchema(
					fmt.Sprintf(
						"database user_version=%d has non-desktop application_id=0x%08x (expected 0x%08x)",
						version,
						uint32(appID),
						uint32(DesktopApplicationID),
					),
				)
			}
			if err := verifyDesktopSchemaV3(ctx, wtx.conn); err != nil {
				return err
			}
			return nil
		}

		// version == 0: reject non-desktop application_id or any pre-existing user schema object
		// (table, view, index, trigger). Escape '_' literally so objects like "sqliteX" are not
		// misclassified as SQLite internals.
		if appID != 0 {
			return domain.UnsupportedSchema(
				fmt.Sprintf("unversioned database has unexpected application_id=0x%08x", uint32(appID)),
			)
		}

		var existingObjects int
		if err := wtx.conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE name NOT LIKE 'sqlite\_%' ESCAPE '\'`,
		).Scan(&existingObjects); err != nil {
			return fmt.Errorf("inspect existing schema objects: %w", err)
		}
		if existingObjects > 0 {
			return domain.UnsupportedSchema("unversioned database already contains existing schema objects")
		}

		if _, err := wtx.conn.ExecContext(ctx, desktopSchemaV1SQL); err != nil {
			return fmt.Errorf("apply desktop schema v1: %w", err)
		}
		if _, err := wtx.conn.ExecContext(ctx, desktopSchemaV1ToV2SQL); err != nil {
			return fmt.Errorf("apply desktop schema v2 tables: %w", err)
		}
		if _, err := wtx.conn.ExecContext(ctx, desktopSchemaV2ToV3SQL); err != nil {
			return fmt.Errorf("apply desktop schema v3 tables: %w", err)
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
			fmt.Sprintf("PRAGMA application_id = %d", DesktopApplicationID),
		); err != nil {
			return fmt.Errorf("set PRAGMA application_id: %w", err)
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

func verifyDesktopSchemaV1(ctx context.Context, conn *sql.Conn) error {
	requiredTables := []string{
		"messages",
		"target_configs",
		"deliveries",
		"events",
		"resource_watermarks",
		"source_checkpoints",
		"plugin_kv",
		"pending_dispatches",
	}
	if err := verifyRequiredTables(ctx, conn, requiredTables); err != nil {
		return err
	}
	return verifyMessagesTriageRevisionColumn(ctx, conn)
}

func verifyDesktopSchemaV2(ctx context.Context, conn *sql.Conn) error {
	if err := verifyDesktopSchemaV1(ctx, conn); err != nil {
		return err
	}
	return verifyRequiredTables(ctx, conn, []string{"plugin_instances"})
}

func verifyDesktopSchemaV3(ctx context.Context, conn *sql.Conn) error {
	if err := verifyDesktopSchemaV2(ctx, conn); err != nil {
		return err
	}
	return verifyRequiredTables(ctx, conn, []string{"app_settings"})
}

func verifyRequiredTables(ctx context.Context, conn *sql.Conn, requiredTables []string) error {
	for _, table := range requiredTables {
		var name string
		err := conn.QueryRowContext(
			ctx,
			"SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?",
			table,
		).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.UnsupportedSchema(fmt.Sprintf("desktop schema missing required table %q", table))
		}
		if err != nil {
			return fmt.Errorf("verify desktop table %q: %w", table, err)
		}
	}
	return nil
}

func verifyMessagesTriageRevisionColumn(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, "PRAGMA table_info(messages)")
	if err != nil {
		return fmt.Errorf("inspect messages columns: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	hasTriageRevision := false
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); err != nil {
			return fmt.Errorf("scan messages table_info: %w", err)
		}
		if name == "triage_revision" {
			hasTriageRevision = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate messages table_info: %w", err)
	}
	if !hasTriageRevision {
		return domain.UnsupportedSchema(`desktop schema missing required column "messages.triage_revision"`)
	}
	return nil
}

func scanNullableString(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}
