package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

// SupportedSchemaVersion is the current independent Desktop SQLite schema version.
// Desktop intentionally does not migrate or import legacy TypeScript v1 databases.
// Baseline Desktop v1/v2/v3/v4 databases (with DesktopApplicationID) upgrade transactionally to v5.
const SupportedSchemaVersion = 5

// DesktopApplicationID identifies SQLite files created by PostPerch Desktop ("PPD1" in ASCII).
// Together with SupportedSchemaVersion and schema verification, this prevents opening legacy
// TypeScript v1 databases (which also use user_version=1 with application_id=0).
const DesktopApplicationID int32 = 0x50504431

const githubSourcePluginID = "postperch.github-source"

var githubExternalIDPattern = regexp.MustCompile(`^github:(\d+):(issue|pr|release):(\d+):`)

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

CREATE INDEX idx_pending_dispatches_message_id
  ON pending_dispatches (message_id);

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

const desktopSchemaV3ToV4DDL = `
CREATE TABLE sources (
  source_key TEXT PRIMARY KEY,
  plugin_id TEXT NOT NULL DEFAULT '',
  display_name TEXT NOT NULL,
  status TEXT NOT NULL CHECK(status IN ('active', 'tombstoned')),
  bound_instance_id TEXT REFERENCES plugin_instances(instance_id),
  auto_archive_on_terminal INTEGER NOT NULL DEFAULT 0 CHECK(auto_archive_on_terminal IN (0, 1)),
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  CHECK(
    (status = 'active' AND bound_instance_id IS NOT NULL) OR
    (status = 'tombstoned' AND bound_instance_id IS NULL)
  )
);

CREATE UNIQUE INDEX idx_sources_active_instance
  ON sources (bound_instance_id)
  WHERE status = 'active';

CREATE TABLE entities (
  id TEXT PRIMARY KEY,
  source_key TEXT NOT NULL REFERENCES sources(source_key),
  entity_key TEXT NOT NULL,
  observed_state TEXT NOT NULL DEFAULT '',
  observed_hash TEXT NOT NULL DEFAULT '',
  observation_seq INTEGER NOT NULL DEFAULT 1,
  head_message_id TEXT NOT NULL REFERENCES messages(id),
  original_url TEXT,
  last_activity_at TEXT NOT NULL,
  read_status TEXT NOT NULL DEFAULT 'unread' CHECK(read_status IN ('unread', 'read')),
  read_at TEXT,
  triage_status TEXT NOT NULL DEFAULT 'untriaged' CHECK(triage_status IN ('untriaged', 'triaged', 'archived', 'dismissed')),
  triaged_by TEXT CHECK(triaged_by IS NULL OR triaged_by IN ('human', 'agent', 'system')),
  triaged_at TEXT,
  last_human_status TEXT CHECK(last_human_status IS NULL OR last_human_status IN ('untriaged', 'triaged', 'archived', 'dismissed')),
  human_dismiss_protected INTEGER NOT NULL DEFAULT 0 CHECK(human_dismiss_protected IN (0, 1)),
  triage_revision INTEGER NOT NULL DEFAULT 0,
  labels_json TEXT NOT NULL DEFAULT '[]',
  summary TEXT,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  UNIQUE(source_key, entity_key)
);

CREATE INDEX idx_entities_triage_activity
  ON entities (triage_status, last_activity_at DESC, id DESC);

CREATE INDEX idx_entities_activity
  ON entities (last_activity_at DESC, id DESC);

CREATE INDEX idx_entities_source_activity
  ON entities (source_key, last_activity_at DESC, id DESC);

CREATE INDEX idx_entities_original_url
  ON entities (original_url)
  WHERE original_url IS NOT NULL;

CREATE INDEX idx_entities_head_message_id
  ON entities (head_message_id);

ALTER TABLE messages ADD COLUMN entity_id TEXT REFERENCES entities(id);
ALTER TABLE messages ADD COLUMN change TEXT NOT NULL DEFAULT 'created';
ALTER TABLE messages ADD COLUMN observation_seq INTEGER NOT NULL DEFAULT 1;

CREATE TABLE used_instance_ids (
  instance_id TEXT PRIMARY KEY,
  created_at TEXT NOT NULL
);
`

const desktopSchemaV4PostBackfillSQL = `
CREATE UNIQUE INDEX idx_messages_entity_observation_seq
  ON messages (entity_id, observation_seq);
`

const desktopSchemaV4ToV5DDL = `
CREATE TABLE entity_search_docs (
  doc_id INTEGER PRIMARY KEY AUTOINCREMENT,
  entity_id TEXT NOT NULL UNIQUE REFERENCES entities(id),
  labels_text TEXT NOT NULL DEFAULT ''
);

CREATE VIRTUAL TABLE entity_search_fts USING fts5(
  title,
  content,
  summary,
  labels_text,
  tokenize = 'trigram'
);
`

const desktopSchemaV5FKIndexesSQL = `
CREATE INDEX IF NOT EXISTS idx_entities_head_message_id
  ON entities (head_message_id);

CREATE INDEX IF NOT EXISTS idx_pending_dispatches_message_id
  ON pending_dispatches (message_id);
`

var desktopSchemaV5RequiredIndexes = []string{
	"idx_entities_head_message_id",
	"idx_pending_dispatches_message_id",
}

const v4ToV5SearchBackfillBatchSize = 500

type schemaMigration struct {
	fromVersion int
	toVersion   int
	verifyFrom  func(ctx context.Context, conn *sql.Conn) error
	apply       func(ctx context.Context, s *SQLiteStore, conn *sql.Conn) error
	verifyTo    func(ctx context.Context, conn *sql.Conn) error
}

var desktopSchemaMigrations = []schemaMigration{
	{
		fromVersion: 1,
		toVersion:   2,
		verifyFrom:  verifyDesktopSchemaV1,
		apply: func(ctx context.Context, _ *SQLiteStore, conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, desktopSchemaV1ToV2SQL); err != nil {
				return fmt.Errorf("upgrade desktop schema v1 -> v2: %w", err)
			}
			return nil
		},
		verifyTo: verifyDesktopSchemaV2,
	},
	{
		fromVersion: 2,
		toVersion:   3,
		verifyFrom:  verifyDesktopSchemaV2,
		apply: func(ctx context.Context, _ *SQLiteStore, conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, desktopSchemaV2ToV3SQL); err != nil {
				return fmt.Errorf("upgrade desktop schema v2 -> v3: %w", err)
			}
			return nil
		},
		verifyTo: verifyDesktopSchemaV3,
	},
	{
		fromVersion: 3,
		toVersion:   4,
		verifyFrom:  verifyDesktopSchemaV3,
		apply:       applyDesktopSchemaV3ToV4,
		verifyTo:    verifyDesktopSchemaV4,
	},
	{
		fromVersion: 4,
		toVersion:   5,
		verifyFrom:  verifyDesktopSchemaV4,
		apply:       applyDesktopSchemaV4ToV5,
		verifyTo:    verifyDesktopSchemaV5,
	},
}

func (s *SQLiteStore) initSchema(ctx context.Context) error {
	// Fast read-only startup path: when the database is already at SupportedSchemaVersion with all
	// required structural tables/columns/indexes intact, skip BEGIN IMMEDIATE, PRAGMA foreign_key_check,
	// and full FTS5 table scans. Full row-level integrity verification still runs after every schema
	// migration and on explicit VerifyIntegrity calls.
	var needsWriteInit bool
	if err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var version int
		if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return fmt.Errorf("read PRAGMA user_version: %w", err)
		}

		var appID int32
		if err := conn.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
			return fmt.Errorf("read PRAGMA application_id: %w", err)
		}

		if version > SupportedSchemaVersion || version < 0 {
			return domain.UnsupportedSchemaVersion(version, SupportedSchemaVersion)
		}

		if version != SupportedSchemaVersion {
			needsWriteInit = true
			return nil
		}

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
		if err := verifyDesktopSchemaV5Structure(ctx, conn); err != nil {
			return err
		}
		hasIndexes, err := hasRequiredIndexes(ctx, conn, desktopSchemaV5RequiredIndexes)
		if err != nil {
			return err
		}
		if !hasIndexes {
			needsWriteInit = true
		}
		return nil
	}); err != nil {
		return err
	}
	if !needsWriteInit {
		return nil
	}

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

		if version >= 1 && version < SupportedSchemaVersion {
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
			if err := s.runOrderedMigrationsTx(ctx, wtx.conn, version); err != nil {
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
			if err := verifyDesktopSchemaV5Structure(ctx, wtx.conn); err != nil {
				return err
			}
			if _, err := wtx.conn.ExecContext(ctx, desktopSchemaV5FKIndexesSQL); err != nil {
				return fmt.Errorf("ensure desktop schema v5 FK indexes: %w", err)
			}
			return verifyRequiredIndexes(ctx, wtx.conn, desktopSchemaV5RequiredIndexes)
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
		if err := s.runOrderedMigrationsTx(ctx, wtx.conn, 1); err != nil {
			return err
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

func (s *SQLiteStore) runOrderedMigrationsTx(ctx context.Context, conn *sql.Conn, startVersion int) error {
	cur := startVersion
	for _, mig := range desktopSchemaMigrations {
		if mig.toVersion <= cur {
			continue
		}
		if mig.fromVersion != cur {
			return fmt.Errorf("non-contiguous schema migration chain: at v%d, next requires v%d", cur, mig.fromVersion)
		}
		if mig.verifyFrom != nil {
			if err := mig.verifyFrom(ctx, conn); err != nil {
				return err
			}
		}
		if err := mig.apply(ctx, s, conn); err != nil {
			return err
		}
		if mig.verifyTo != nil {
			if err := mig.verifyTo(ctx, conn); err != nil {
				return err
			}
		}
		cur = mig.toVersion
	}
	if cur != SupportedSchemaVersion {
		return fmt.Errorf("schema migrations ended at v%d, expected v%d", cur, SupportedSchemaVersion)
	}
	return nil
}

func applyDesktopSchemaV3ToV4(ctx context.Context, s *SQLiteStore, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, desktopSchemaV3ToV4DDL); err != nil {
		return fmt.Errorf("upgrade desktop schema v3 -> v4 DDL: %w", err)
	}

	nowISO := domain.FormatUTC(s.clock.Now())

	// Step 1: Backfill active sources from active source plugin_instances
	// (excluding Target instances and unpublished Phase-1 install reservation placeholders).
	if _, err := conn.ExecContext(
		ctx,
		`INSERT INTO sources (
			source_key, plugin_id, display_name, status, bound_instance_id,
			auto_archive_on_terminal, created_at, updated_at
		)
		SELECT
			pi.instance_id,
			pi.plugin_id,
			pi.display_name,
			'active',
			pi.instance_id,
			0,
			pi.created_at,
			pi.updated_at
		FROM plugin_instances pi
		WHERE pi.kind = 'source'
		  AND NOT EXISTS (
			SELECT 1 FROM plugin_kv kv
			WHERE kv.instance_id = pi.instance_id
			  AND kv.key = ?
		  )`,
		installReservationKVKey,
	); err != nil {
		return fmt.Errorf("v3->v4 backfill active sources: %w", err)
	}

	// Step 2: Backfill orphan message sources as non-restorable tombstones (plugin_id = '').
	if _, err := conn.ExecContext(
		ctx,
		`INSERT INTO sources (
			source_key, plugin_id, display_name, status, bound_instance_id,
			auto_archive_on_terminal, created_at, updated_at
		)
		SELECT DISTINCT
			m.source_id,
			'',
			m.source_id,
			'tombstoned',
			NULL,
			0,
			?,
			?
		FROM messages m
		WHERE m.source_id NOT IN (SELECT source_key FROM sources)`,
		nowISO,
		nowISO,
	); err != nil {
		return fmt.Errorf("v3->v4 backfill orphan tombstoned sources: %w", err)
	}

	// Step 3: Permanently record all previously-seen instance_ids and source keys so uninstalled
	// instance_ids can never be reused for new installs (preventing secret namespace collisions).
	if _, err := conn.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO used_instance_ids (instance_id, created_at)
		 SELECT instance_id, created_at FROM plugin_instances`,
	); err != nil {
		return fmt.Errorf("v3->v4 backfill used_instance_ids from plugin_instances: %w", err)
	}
	if _, err := conn.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO used_instance_ids (instance_id, created_at)
		 SELECT source_key, created_at FROM sources`,
	); err != nil {
		return fmt.Errorf("v3->v4 backfill used_instance_ids from sources: %w", err)
	}
	if _, err := conn.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO used_instance_ids (instance_id, created_at)
		 SELECT DISTINCT source_id, ? FROM messages`,
		nowISO,
	); err != nil {
		return fmt.Errorf("v3->v4 backfill used_instance_ids from messages: %w", err)
	}
	if _, err := conn.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO used_instance_ids (instance_id, created_at)
		 SELECT DISTINCT plugin_instance_id, ? FROM target_configs
		 WHERE plugin_instance_id IS NOT NULL AND TRIM(plugin_instance_id) != ''`,
		nowISO,
	); err != nil {
		return fmt.Errorf("v3->v4 backfill used_instance_ids from target_configs: %w", err)
	}

	if err := backfillEntitiesV3ToV4(ctx, s, conn); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, desktopSchemaV4PostBackfillSQL); err != nil {
		return fmt.Errorf("v3->v4 create post-backfill indexes: %w", err)
	}

	if err := verifyDesktopSchemaV4Integrity(ctx, conn); err != nil {
		return err
	}

	return nil
}

func applyDesktopSchemaV4ToV5(ctx context.Context, _ *SQLiteStore, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, desktopSchemaV4ToV5DDL); err != nil {
		return fmt.Errorf("upgrade desktop schema v4 -> v5 DDL: %w", err)
	}
	if _, err := conn.ExecContext(ctx, desktopSchemaV5FKIndexesSQL); err != nil {
		return fmt.Errorf("upgrade desktop schema v4 -> v5 FK indexes: %w", err)
	}

	type searchBackfillRow struct {
		entityID   string
		title      string
		content    string
		summary    string
		labelsJSON string
	}

	insertDocStmt, err := conn.PrepareContext(
		ctx,
		"INSERT INTO entity_search_docs (entity_id, labels_text) VALUES (?, ?)",
	)
	if err != nil {
		return fmt.Errorf("v4->v5 prepare entity_search_docs insert: %w", err)
	}
	defer func() {
		_ = insertDocStmt.Close()
	}()

	insertFTSStmt, err := conn.PrepareContext(
		ctx,
		"INSERT INTO entity_search_fts (rowid, title, content, summary, labels_text) VALUES (?, ?, ?, ?, ?)",
	)
	if err != nil {
		return fmt.Errorf("v4->v5 prepare entity_search_fts insert: %w", err)
	}
	defer func() {
		_ = insertFTSStmt.Close()
	}()

	batch := make([]searchBackfillRow, 0, v4ToV5SearchBackfillBatchSize)
	lastEntityID := ""
	firstBatch := true
	for {
		batch = batch[:0]
		var (
			rows *sql.Rows
			qErr error
		)
		if firstBatch {
			rows, qErr = conn.QueryContext(
				ctx,
				`SELECT e.id, m.title, m.content, COALESCE(e.summary, ''), e.labels_json
				 FROM entities e
				 JOIN messages m ON m.id = e.head_message_id
				 ORDER BY e.id ASC
				 LIMIT ?`,
				v4ToV5SearchBackfillBatchSize,
			)
		} else {
			rows, qErr = conn.QueryContext(
				ctx,
				`SELECT e.id, m.title, m.content, COALESCE(e.summary, ''), e.labels_json
				 FROM entities e
				 JOIN messages m ON m.id = e.head_message_id
				 WHERE e.id > ?
				 ORDER BY e.id ASC
				 LIMIT ?`,
				lastEntityID,
				v4ToV5SearchBackfillBatchSize,
			)
		}
		if qErr != nil {
			return fmt.Errorf("v4->v5 load entities batch for FTS5 backfill: %w", qErr)
		}
		for rows.Next() {
			var r searchBackfillRow
			if err := rows.Scan(&r.entityID, &r.title, &r.content, &r.summary, &r.labelsJSON); err != nil {
				_ = rows.Close()
				return fmt.Errorf("v4->v5 scan entity search row: %w", err)
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("v4->v5 iterate entity search rows: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("v4->v5 close entity search rows: %w", err)
		}
		if len(batch) == 0 {
			break
		}

		for _, r := range batch {
			labelsText := formatLabelsTextForSearch(decodeLabelsForSearch(r.labelsJSON))
			res, insErr := insertDocStmt.ExecContext(ctx, r.entityID, labelsText)
			if insErr != nil {
				return fmt.Errorf("v4->v5 insert entity_search_docs for %q: %w", r.entityID, insErr)
			}
			docID, idErr := res.LastInsertId()
			if idErr != nil {
				return fmt.Errorf("v4->v5 read doc_id for %q: %w", r.entityID, idErr)
			}
			if _, ftsErr := insertFTSStmt.ExecContext(ctx, docID, r.title, r.content, r.summary, labelsText); ftsErr != nil {
				return fmt.Errorf("v4->v5 insert entity_search_fts for %q (doc_id=%d): %w", r.entityID, docID, ftsErr)
			}
		}

		lastEntityID = batch[len(batch)-1].entityID
		firstBatch = false
		if len(batch) < v4ToV5SearchBackfillBatchSize {
			break
		}
	}
	return nil
}

type legacyV3MessageRow struct {
	id             string
	sourceID       string
	externalID     string
	kind           string
	receivedAt     string
	originalURL    sql.NullString
	metadataJSON   sql.NullString
	readStatus     string
	readAt         sql.NullString
	triageStatus   string
	labelsJSON     string
	summary        sql.NullString
	triagedBy      sql.NullString
	triagedAt      sql.NullString
	triageRevision int64
}

type githubCheckpointSnapshot struct {
	observedState string
	observedHash  string
	eventTS       int64
	observedTS    int64
	seqK          int64
	hasValidLS    bool
	repoKey       string
}

type entityGroupKey struct {
	sourceKey string
	entityKey string
}

func backfillEntitiesV3ToV4(ctx context.Context, s *SQLiteStore, conn *sql.Conn) error {
	// Load source metadata (plugin_id and active bound_instance_id).
	sourcePluginByKey := make(map[string]string)
	activeGitHubSources := make(map[string]string) // source_key -> bound_instance_id
	srcRows, err := conn.QueryContext(ctx, "SELECT source_key, plugin_id, bound_instance_id FROM sources")
	if err != nil {
		return fmt.Errorf("v3->v4 load sources: %w", err)
	}
	for srcRows.Next() {
		var (
			sourceKey string
			pluginID  string
			boundInst sql.NullString
		)
		if err := srcRows.Scan(&sourceKey, &pluginID, &boundInst); err != nil {
			_ = srcRows.Close()
			return fmt.Errorf("v3->v4 scan source: %w", err)
		}
		sourcePluginByKey[sourceKey] = pluginID
		if pluginID == githubSourcePluginID && boundInst.Valid && boundInst.String != "" {
			activeGitHubSources[sourceKey] = boundInst.String
		}
	}
	if err := srcRows.Err(); err != nil {
		_ = srcRows.Close()
		return fmt.Errorf("v3->v4 iterate sources: %w", err)
	}
	if err := srcRows.Close(); err != nil {
		return fmt.Errorf("v3->v4 close sources: %w", err)
	}

	// Absorb silent/latest observed_state & observed_hash from active github-source checkpoints.
	cpSnapshots := make(map[entityGroupKey]githubCheckpointSnapshot)
	for sourceKey, instID := range activeGitHubSources {
		var cpJSON sql.NullString
		err := conn.QueryRowContext(
			ctx,
			"SELECT checkpoint_json FROM source_checkpoints WHERE instance_id = ?",
			instID,
		).Scan(&cpJSON)
		if errors.Is(err, sql.ErrNoRows) || !cpJSON.Valid || strings.TrimSpace(cpJSON.String) == "" {
			continue
		}
		if err != nil {
			return fmt.Errorf("v3->v4 read github checkpoint for %q: %w", instID, err)
		}
		extractGitHubCheckpointSnapshots(sourceKey, cpJSON.String, cpSnapshots)
	}

	// Load all legacy messages in deterministic chronological order.
	msgRows, err := conn.QueryContext(
		ctx,
		`SELECT
			id, source_id, external_id, kind, received_at, original_url, metadata_json,
			read_status, read_at, triage_status, labels_json, summary,
			triaged_by, triaged_at, triage_revision
		 FROM messages
		 ORDER BY received_at ASC, id ASC`,
	)
	if err != nil {
		return fmt.Errorf("v3->v4 load messages: %w", err)
	}
	var allMsgs []legacyV3MessageRow
	for msgRows.Next() {
		var row legacyV3MessageRow
		if err := msgRows.Scan(
			&row.id,
			&row.sourceID,
			&row.externalID,
			&row.kind,
			&row.receivedAt,
			&row.originalURL,
			&row.metadataJSON,
			&row.readStatus,
			&row.readAt,
			&row.triageStatus,
			&row.labelsJSON,
			&row.summary,
			&row.triagedBy,
			&row.triagedAt,
			&row.triageRevision,
		); err != nil {
			_ = msgRows.Close()
			return fmt.Errorf("v3->v4 scan message: %w", err)
		}
		allMsgs = append(allMsgs, row)
	}
	if err := msgRows.Err(); err != nil {
		_ = msgRows.Close()
		return fmt.Errorf("v3->v4 iterate messages: %w", err)
	}
	if err := msgRows.Close(); err != nil {
		return fmt.Errorf("v3->v4 close messages: %w", err)
	}

	// Group messages deterministically by (source_key, entity_key).
	groupOrder := make([]entityGroupKey, 0, len(allMsgs))
	groups := make(map[entityGroupKey][]legacyV3MessageRow, len(allMsgs))
	for _, msg := range allMsgs {
		isGitHubSource := sourcePluginByKey[msg.sourceID] == githubSourcePluginID
		entityKey := deriveBackfillEntityKey(msg, isGitHubSource)
		gk := entityGroupKey{sourceKey: msg.sourceID, entityKey: entityKey}
		if _, exists := groups[gk]; !exists {
			groupOrder = append(groupOrder, gk)
		}
		groups[gk] = append(groups[gk], msg)
	}

	for _, gk := range groupOrder {
		msgs := groups[gk]
		first := msgs[0]
		head := msgs[len(msgs)-1]
		entityID := s.idGen.NextID()

		// Choose inherited triage state: latest human decision > latest agent decision > head message.
		chosen := chooseInheritedTriageMessage(msgs)
		var maxRevision int64
		for _, m := range msgs {
			if m.triageRevision > maxRevision {
				maxRevision = m.triageRevision
			}
		}

		// Validate triage_status before deriving last_human_status / human_dismiss_protected so
		// corrupt v3 rows with triaged_by='human' and an invalid status never fail the v4 CHECK.
		triageStatus := chosen.triageStatus
		if !domain.TriageStatus(triageStatus).IsValid() {
			triageStatus = string(domain.TriageStatusUntriaged)
		}

		// Determine human_dismiss_protected & last_human_status from the latest valid human decision.
		var (
			lastHumanStatus       any
			humanDismissProtected int
		)
		if chosen.triagedBy.Valid &&
			chosen.triagedBy.String == string(domain.TriageActorHuman) &&
			triageStatus != string(domain.TriageStatusUntriaged) {
			lastHumanStatus = triageStatus
			humanDismissProtected = 1
		}

		// Original URL: head's URL or most recent non-empty URL in group.
		var originalURL any
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].originalURL.Valid && strings.TrimSpace(msgs[i].originalURL.String) != "" {
				originalURL = msgs[i].originalURL.String
				break
			}
		}

		// Read status comes from the latest observation (head).
		readStatus := head.readStatus
		if readStatus != string(domain.ReadStatusRead) {
			readStatus = string(domain.ReadStatusUnread)
		}
		var readAt any
		if readStatus == string(domain.ReadStatusRead) && head.readAt.Valid {
			readAt = head.readAt.String
		}

		// Observed state & hash: prefer active github checkpoint, else derive from head metadata/external_id.
		observedState := ""
		observedHash := ""
		if snap, ok := cpSnapshots[gk]; ok {
			observedState = snap.observedState
			observedHash = snap.observedHash
		} else if strings.HasPrefix(gk.entityKey, "github:") {
			observedState = deriveGitHubObservedStateFromMetadata(gk.entityKey, head.metadataJSON)
			observedHash = deriveGitHubObservedHashFromExternalID(head.externalID)
		}

		// Validate and normalize legacy labels_json into a valid JSON string array
		// without mutating immutable legacy messages.labels_json rows.
		labelsJSON := normalizeLegacyLabelsJSON(chosen.labelsJSON)

		var triagedByArg any
		if chosen.triagedBy.Valid && domain.TriageActor(chosen.triagedBy.String).IsValid() {
			triagedByArg = chosen.triagedBy.String
		}
		var triagedAtArg any
		if chosen.triagedAt.Valid {
			triagedAtArg = chosen.triagedAt.String
		}
		var summaryArg any
		if chosen.summary.Valid {
			summaryArg = chosen.summary.String
		}

		updatedAt := head.receivedAt
		if chosen.triagedAt.Valid && chosen.triagedAt.String > updatedAt {
			updatedAt = chosen.triagedAt.String
		}
		if head.readAt.Valid && head.readAt.String > updatedAt {
			updatedAt = head.readAt.String
		}

		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO entities (
				id, source_key, entity_key, observed_state, observed_hash,
				observation_seq, head_message_id, original_url, last_activity_at,
				read_status, read_at, triage_status, triaged_by, triaged_at,
				last_human_status, human_dismiss_protected, triage_revision,
				labels_json, summary, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			entityID,
			gk.sourceKey,
			gk.entityKey,
			observedState,
			observedHash,
			int64(len(msgs)),
			head.id,
			originalURL,
			head.receivedAt,
			readStatus,
			readAt,
			triageStatus,
			triagedByArg,
			triagedAtArg,
			lastHumanStatus,
			humanDismissProtected,
			maxRevision,
			labelsJSON,
			summaryArg,
			first.receivedAt,
			updatedAt,
		); err != nil {
			return fmt.Errorf("v3->v4 insert entity (%q, %q): %w", gk.sourceKey, gk.entityKey, err)
		}

		// Update each message row with entity_id, 1..N observation_seq, and inferred change.
		prevState := ""
		for idx, m := range msgs {
			seq := int64(idx + 1)
			change := domain.ObservationChangeCreated
			curState := ""
			if strings.HasPrefix(gk.entityKey, "github:") {
				curState = deriveGitHubObservedStateFromMetadata(gk.entityKey, m.metadataJSON)
			}
			if idx > 0 {
				change = inferBackfillChange(gk.entityKey, prevState, curState)
			}
			prevState = curState

			if _, err := conn.ExecContext(
				ctx,
				`UPDATE messages
				 SET entity_id = ?, observation_seq = ?, change = ?
				 WHERE id = ?`,
				entityID,
				seq,
				string(change),
				m.id,
			); err != nil {
				return fmt.Errorf("v3->v4 update message %q entity link: %w", m.id, err)
			}
		}
	}

	return nil
}

func deriveBackfillEntityKey(msg legacyV3MessageRow, isGitHubSource bool) string {
	if m := githubExternalIDPattern.FindStringSubmatch(msg.externalID); m != nil {
		return fmt.Sprintf("github:%s:%s:%s", m[1], m[2], m[3])
	}
	if isGitHubSource {
		if key := deriveGitHubEntityKeyFromMetadata(msg.metadataJSON); key != "" {
			return key
		}
	}
	return "msg:" + msg.id
}

func deriveGitHubEntityKeyFromMetadata(raw sql.NullString) string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return ""
	}
	var meta struct {
		RepoID    int64  `json:"repo_id"`
		Stream    string `json:"stream"`
		Number    int64  `json:"number"`
		ReleaseID int64  `json:"release_id"`
	}
	if err := json.Unmarshal([]byte(raw.String), &meta); err != nil || meta.RepoID <= 0 {
		return ""
	}
	switch meta.Stream {
	case "issues":
		if meta.Number > 0 {
			return fmt.Sprintf("github:%d:issue:%d", meta.RepoID, meta.Number)
		}
	case "pulls":
		if meta.Number > 0 {
			return fmt.Sprintf("github:%d:pr:%d", meta.RepoID, meta.Number)
		}
	case "releases":
		if meta.ReleaseID > 0 {
			return fmt.Sprintf("github:%d:release:%d", meta.RepoID, meta.ReleaseID)
		}
	}
	return ""
}

func chooseInheritedTriageMessage(msgs []legacyV3MessageRow) legacyV3MessageRow {
	bestIdx := -1
	bestTime := ""
	// Priority 1: latest human decision.
	for i, m := range msgs {
		if !m.triagedBy.Valid || m.triagedBy.String != string(domain.TriageActorHuman) {
			continue
		}
		ts := m.triagedAt.String
		if bestIdx == -1 || ts > bestTime || (ts == bestTime && i > bestIdx) {
			bestIdx = i
			bestTime = ts
		}
	}
	if bestIdx >= 0 {
		return msgs[bestIdx]
	}

	// Priority 2: latest agent decision.
	for i, m := range msgs {
		if !m.triagedBy.Valid || m.triagedBy.String != string(domain.TriageActorAgent) {
			continue
		}
		ts := m.triagedAt.String
		if bestIdx == -1 || ts > bestTime || (ts == bestTime && i > bestIdx) {
			bestIdx = i
			bestTime = ts
		}
	}
	if bestIdx >= 0 {
		return msgs[bestIdx]
	}

	// Priority 3: latest (head) message state.
	return msgs[len(msgs)-1]
}

func normalizeLegacyLabelsJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "[]"
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawItems); err != nil || rawItems == nil {
		return "[]"
	}
	labels := make([]string, 0, len(rawItems))
	for _, item := range rawItems {
		if strings.TrimSpace(string(item)) == "null" {
			return "[]"
		}
		var s string
		if err := json.Unmarshal(item, &s); err != nil {
			return "[]"
		}
		labels = append(labels, s)
	}
	encoded, err := json.Marshal(labels)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

type legacyGitHubCheckpointEnvelope struct {
	Repos map[string]json.RawMessage `json:"repos"`
}

type legacyGitHubRepoCheckpointRaw struct {
	RepoID   *int64          `json:"repo_id"`
	Issues   json.RawMessage `json:"issues"`
	Pulls    json.RawMessage `json:"pulls"`
	Releases json.RawMessage `json:"releases"`
}

type legacyGitHubStreamCheckpointRaw struct {
	BaselineEpoch float64                    `json:"baseline_epoch"`
	Items         map[string]json.RawMessage `json:"items"`
}

type legacyGitHubItemFingerprint struct {
	H         string  `json:"h"`
	C         *bool   `json:"c"`
	LS        *string `json:"ls"`
	U         float64 `json:"u"`
	T         float64 `json:"t"`
	K         float64 `json:"k"`
	TS        float64 `json:"ts"`
	E         float64 `json:"e"`
	UpdatedAt string  `json:"updated_at"`
}

func extractGitHubCheckpointSnapshots(
	sourceKey string,
	rawJSON string,
	out map[entityGroupKey]githubCheckpointSnapshot,
) {
	var env legacyGitHubCheckpointEnvelope
	if err := json.Unmarshal([]byte(rawJSON), &env); err != nil || len(env.Repos) == 0 {
		return
	}
	repoKeys := make([]string, 0, len(env.Repos))
	for rk := range env.Repos {
		repoKeys = append(repoKeys, rk)
	}
	sort.Strings(repoKeys)

	for _, repoKey := range repoKeys {
		trimmedRepo := bytes.TrimSpace(env.Repos[repoKey])
		if len(trimmedRepo) == 0 || trimmedRepo[0] != '{' {
			continue
		}
		var repo legacyGitHubRepoCheckpointRaw
		if err := json.Unmarshal(trimmedRepo, &repo); err != nil {
			continue
		}
		if repo.RepoID == nil || *repo.RepoID <= 0 {
			continue
		}
		repoID := *repo.RepoID
		extractGitHubStreamSnapshots(sourceKey, repoKey, repoID, "issue", repo.Issues, out)
		extractGitHubStreamSnapshots(sourceKey, repoKey, repoID, "pr", repo.Pulls, out)
		extractGitHubStreamSnapshots(sourceKey, repoKey, repoID, "release", repo.Releases, out)
	}
}

func extractGitHubStreamSnapshots(
	sourceKey string,
	repoKey string,
	repoID int64,
	kind string,
	streamRaw json.RawMessage,
	out map[entityGroupKey]githubCheckpointSnapshot,
) {
	trimmedStream := bytes.TrimSpace(streamRaw)
	if len(trimmedStream) == 0 || trimmedStream[0] != '{' {
		return
	}
	var stream legacyGitHubStreamCheckpointRaw
	if err := json.Unmarshal(trimmedStream, &stream); err != nil || len(stream.Items) == 0 {
		return
	}
	itemKeys := make([]string, 0, len(stream.Items))
	for itemID := range stream.Items {
		itemKeys = append(itemKeys, itemID)
	}
	sort.Strings(itemKeys)

	baselineEpoch := int64(stream.BaselineEpoch)
	for _, itemID := range itemKeys {
		if strings.TrimSpace(itemID) == "" {
			continue
		}
		trimmedItem := bytes.TrimSpace(stream.Items[itemID])
		if len(trimmedItem) == 0 || trimmedItem[0] != '{' {
			continue
		}
		var fp legacyGitHubItemFingerprint
		if err := json.Unmarshal(trimmedItem, &fp); err != nil {
			continue
		}
		var (
			observedState string
			hasValidLS    bool
			ok            bool
		)
		switch kind {
		case "issue":
			observedState, hasValidLS, ok = mapGitHubIssueLS(fp.LS, fp.C)
		case "pr":
			observedState, hasValidLS, ok = mapGitHubPRLS(fp.LS, fp.C)
		case "release":
			observedState, hasValidLS, ok = mapGitHubReleaseLS(fp.LS, fp.C)
		default:
			continue
		}
		if !ok {
			continue
		}
		eventTS, observedTS := extractGitHubFingerprintTimestamps(fp, baselineEpoch)
		cand := githubCheckpointSnapshot{
			observedState: observedState,
			observedHash:  fp.H,
			eventTS:       eventTS,
			observedTS:    observedTS,
			seqK:          int64(fp.K),
			hasValidLS:    hasValidLS,
			repoKey:       repoKey,
		}
		gk := entityGroupKey{
			sourceKey: sourceKey,
			entityKey: fmt.Sprintf("github:%d:%s:%s", repoID, kind, itemID),
		}
		if existing, exists := out[gk]; !exists || githubCheckpointSnapshotBetter(cand, existing) {
			out[gk] = cand
		}
	}
}

func normalizeUnixSeconds(v int64) int64 {
	if v <= 0 {
		return 0
	}
	if v >= 1_000_000_000_000 {
		return v / 1000
	}
	return v
}

func extractGitHubFingerprintTimestamps(fp legacyGitHubItemFingerprint, baselineEpoch int64) (int64, int64) {
	observedTS := normalizeUnixSeconds(int64(fp.T))
	if observedTS <= 0 && baselineEpoch > 0 {
		observedTS = normalizeUnixSeconds(baselineEpoch)
	}
	if fp.U > 0 {
		return normalizeUnixSeconds(int64(fp.U)), observedTS
	}
	if fp.TS > 0 {
		return normalizeUnixSeconds(int64(fp.TS)), observedTS
	}
	if fp.E > 0 {
		return normalizeUnixSeconds(int64(fp.E)), observedTS
	}
	if ts := strings.TrimSpace(fp.UpdatedAt); ts != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return normalizeUnixSeconds(parsed.Unix()), observedTS
		}
		if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
			return normalizeUnixSeconds(parsed.Unix()), observedTS
		}
	}
	return 0, observedTS
}

func githubCheckpointSnapshotBetter(a, b githubCheckpointSnapshot) bool {
	if a.eventTS != b.eventTS {
		return a.eventTS > b.eventTS
	}
	if a.observedTS != b.observedTS {
		return a.observedTS > b.observedTS
	}
	if a.seqK != b.seqK {
		return a.seqK > b.seqK
	}
	if a.hasValidLS != b.hasValidLS {
		return a.hasValidLS
	}
	if a.repoKey != b.repoKey {
		return a.repoKey < b.repoKey
	}
	if a.observedState != b.observedState {
		return a.observedState < b.observedState
	}
	return a.observedHash < b.observedHash
}

func mapGitHubIssueLS(ls *string, closed *bool) (string, bool, bool) {
	if ls != nil {
		switch *ls {
		case "o":
			return "open", true, true
		case "cn":
			return "closed:not_planned", true, true
		case "cd":
			return "closed:duplicate", true, true
		case "c":
			return "closed", true, true
		}
		if strings.HasPrefix(*ls, "c:") && len(*ls) > 2 {
			return "closed:" + strings.TrimPrefix(*ls, "c:"), true, true
		}
	}
	if closed != nil {
		if *closed {
			return "closed", false, true
		}
		return "open", false, true
	}
	return "", false, false
}

func mapGitHubPRLS(ls *string, closed *bool) (string, bool, bool) {
	if ls != nil {
		switch *ls {
		case "m":
			return "merged", true, true
		case "c":
			return "closed", true, true
		case "d":
			return "draft", true, true
		case "o":
			return "open", true, true
		}
	}
	if closed != nil {
		if *closed {
			return "closed", false, true
		}
		return "open", false, true
	}
	return "", false, false
}

func mapGitHubReleaseLS(ls *string, closed *bool) (string, bool, bool) {
	if ls != nil {
		switch *ls {
		case "p":
			return "prerelease", true, true
		case "s":
			return "published", true, true
		}
	}
	if closed != nil {
		if *closed {
			return "published", false, true
		}
		return "prerelease", false, true
	}
	return "", false, false
}

func deriveGitHubObservedStateFromMetadata(entityKey string, raw sql.NullString) string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return ""
	}
	var meta struct {
		Stream          string `json:"stream"`
		State           string `json:"state"`
		StateReason     string `json:"state_reason"`
		EffectiveStatus string `json:"effective_status"`
		Draft           bool   `json:"draft"`
		Merged          bool   `json:"merged"`
		Prerelease      bool   `json:"prerelease"`
	}
	if err := json.Unmarshal([]byte(raw.String), &meta); err != nil {
		return ""
	}
	switch {
	case strings.Contains(entityKey, ":issue:") || meta.Stream == "issues":
		if strings.EqualFold(meta.State, "closed") {
			reason := strings.TrimSpace(strings.ToLower(meta.StateReason))
			if reason != "" && reason != "completed" {
				return "closed:" + reason
			}
			return "closed"
		}
		return "open"
	case strings.Contains(entityKey, ":pr:") || meta.Stream == "pulls":
		if meta.Merged || strings.EqualFold(meta.EffectiveStatus, "merged") {
			return "merged"
		}
		if strings.EqualFold(meta.State, "closed") || strings.EqualFold(meta.EffectiveStatus, "closed") {
			return "closed"
		}
		if meta.Draft || strings.EqualFold(meta.EffectiveStatus, "draft") {
			return "draft"
		}
		return "open"
	case strings.Contains(entityKey, ":release:") || meta.Stream == "releases":
		if meta.Prerelease {
			return "prerelease"
		}
		return "published"
	default:
		return ""
	}
}

func deriveGitHubObservedHashFromExternalID(externalID string) string {
	idx := strings.LastIndex(externalID, ":")
	if idx < 0 || idx+1 >= len(externalID) {
		return ""
	}
	return externalID[idx+1:]
}

func isGitHubTerminalState(state string) bool {
	return state == "closed" || state == "merged" || strings.HasPrefix(state, "closed:")
}

func inferBackfillChange(entityKey, prevState, curState string) domain.ObservationChange {
	if !strings.HasPrefix(entityKey, "github:") || prevState == "" || curState == "" || prevState == curState {
		return domain.ObservationChangeUpdate
	}
	if strings.Contains(entityKey, ":release:") {
		if prevState != curState {
			return domain.ObservationChangeLifecycleOther
		}
		return domain.ObservationChangeUpdate
	}
	prevTerm := isGitHubTerminalState(prevState)
	curTerm := isGitHubTerminalState(curState)
	if !prevTerm && curTerm {
		return domain.ObservationChangeTerminal
	}
	if prevTerm && !curTerm {
		return domain.ObservationChangeRevive
	}
	return domain.ObservationChangeLifecycleOther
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
	return verifyTableHasColumns(ctx, conn, "messages", []string{"triage_revision"})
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

// VerifyIntegrity runs full structural, FK, and FTS5 row-level data integrity checks on demand
// inside a read-only WAL snapshot (used by explicit diagnostics and post-migration tests).
func (s *SQLiteStore) VerifyIntegrity(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		return verifyDesktopSchemaV5(ctx, conn)
	})
}

func verifyDesktopSchemaV4Structure(ctx context.Context, conn *sql.Conn) error {
	if err := verifyDesktopSchemaV3(ctx, conn); err != nil {
		return err
	}
	if err := verifyRequiredTables(ctx, conn, []string{"sources", "entities", "used_instance_ids"}); err != nil {
		return err
	}
	if err := verifyTableHasColumns(ctx, conn, "used_instance_ids", []string{"instance_id", "created_at"}); err != nil {
		return err
	}
	if err := verifyTableHasColumns(ctx, conn, "messages", []string{"entity_id", "change", "observation_seq"}); err != nil {
		return err
	}
	if err := verifyTableHasColumns(ctx, conn, "sources", []string{
		"source_key", "plugin_id", "display_name", "status", "bound_instance_id", "auto_archive_on_terminal",
	}); err != nil {
		return err
	}
	return verifyTableHasColumns(ctx, conn, "entities", []string{
		"id", "source_key", "entity_key", "observed_state", "observed_hash", "observation_seq",
		"head_message_id", "original_url", "last_activity_at", "read_status", "read_at",
		"triage_status", "triaged_by", "triaged_at", "last_human_status", "human_dismiss_protected",
		"triage_revision", "labels_json", "summary",
	})
}

func verifyDesktopSchemaV4(ctx context.Context, conn *sql.Conn) error {
	if err := verifyDesktopSchemaV4Structure(ctx, conn); err != nil {
		return err
	}
	return verifyDesktopSchemaV4Integrity(ctx, conn)
}

func verifyDesktopSchemaV5Structure(ctx context.Context, conn *sql.Conn) error {
	if err := verifyDesktopSchemaV4Structure(ctx, conn); err != nil {
		return err
	}
	if err := verifyRequiredTables(ctx, conn, []string{"entity_search_docs", "entity_search_fts"}); err != nil {
		return err
	}
	if err := verifyTableHasColumns(ctx, conn, "entity_search_docs", []string{"doc_id", "entity_id", "labels_text"}); err != nil {
		return err
	}
	if err := verifyTableHasColumns(ctx, conn, "entity_search_fts", []string{"title", "content", "summary", "labels_text"}); err != nil {
		return err
	}

	var ftsDDL sql.NullString
	if err := conn.QueryRowContext(
		ctx,
		"SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'entity_search_fts'",
	).Scan(&ftsDDL); err != nil {
		return fmt.Errorf("inspect entity_search_fts definition: %w", err)
	}
	lowerDDL := strings.ToLower(ftsDDL.String)
	if !strings.Contains(lowerDDL, "fts5") || !strings.Contains(lowerDDL, "trigram") {
		return domain.UnsupportedSchema("desktop schema v5 entity_search_fts must use fts5 with trigram tokenizer")
	}

	// Verify entity_search_docs.doc_id is a single-column INTEGER PRIMARY KEY.
	if err := verifyTableHasSingleIntegerPrimaryKey(ctx, conn, "entity_search_docs", "doc_id"); err != nil {
		return err
	}

	// Verify entity_search_docs enforces UNIQUE(entity_id).
	hasUniqueEntityID, err := verifyTableHasUniqueSingleColumnIndex(ctx, conn, "entity_search_docs", "entity_id")
	if err != nil {
		return err
	}
	if !hasUniqueEntityID {
		return domain.UnsupportedSchema("desktop schema v5 entity_search_docs missing UNIQUE constraint on entity_id")
	}
	return nil
}

func verifyDesktopSchemaV5(ctx context.Context, conn *sql.Conn) error {
	if err := verifyDesktopSchemaV5Structure(ctx, conn); err != nil {
		return err
	}
	if err := verifyRequiredIndexes(ctx, conn, desktopSchemaV5RequiredIndexes); err != nil {
		return err
	}
	if err := verifyDesktopSchemaV4Integrity(ctx, conn); err != nil {
		return err
	}
	return verifyDesktopSchemaV5Integrity(ctx, conn)
}

func hasRequiredIndexes(ctx context.Context, conn *sql.Conn, requiredIndexes []string) (bool, error) {
	for _, idx := range requiredIndexes {
		var name string
		err := conn.QueryRowContext(
			ctx,
			"SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?",
			idx,
		).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("verify desktop index %q: %w", idx, err)
		}
	}
	return true, nil
}

func verifyRequiredIndexes(ctx context.Context, conn *sql.Conn, requiredIndexes []string) error {
	for _, idx := range requiredIndexes {
		var name string
		err := conn.QueryRowContext(
			ctx,
			"SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?",
			idx,
		).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.UnsupportedSchema(fmt.Sprintf("desktop schema missing required index %q", idx))
		}
		if err != nil {
			return fmt.Errorf("verify desktop index %q: %w", idx, err)
		}
	}
	return nil
}

func verifyTableHasSingleIntegerPrimaryKey(ctx context.Context, conn *sql.Conn, table, column string) error {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("inspect %s primary key: %w", table, err)
	}
	defer func() {
		_ = rows.Close()
	}()

	foundTargetPK := false
	pkCount := 0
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
			return fmt.Errorf("scan %s table_info for primary key: %w", table, err)
		}
		if pk > 0 {
			pkCount++
			if name == column && pk == 1 && strings.EqualFold(strings.TrimSpace(colType), "INTEGER") {
				foundTargetPK = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate %s table_info for primary key: %w", table, err)
	}
	if !foundTargetPK || pkCount != 1 {
		return domain.UnsupportedSchema(
			fmt.Sprintf("desktop schema v5 %s.%s must be a single-column INTEGER PRIMARY KEY", table, column),
		)
	}
	return nil
}

func verifyTableHasUniqueSingleColumnIndex(ctx context.Context, conn *sql.Conn, table, column string) (bool, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf("PRAGMA index_list(%s)", table))
	if err != nil {
		return false, fmt.Errorf("inspect %s index_list: %w", table, err)
	}
	var uniqueIndexes []string
	for rows.Next() {
		var (
			seq     int
			name    string
			unique  int
			origin  string
			partial int
		)
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan %s index_list: %w", table, err)
		}
		if unique == 1 && partial == 0 {
			uniqueIndexes = append(uniqueIndexes, name)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate %s index_list: %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close %s index_list: %w", table, err)
	}

	for _, idxName := range uniqueIndexes {
		infoRows, err := conn.QueryContext(ctx, fmt.Sprintf("PRAGMA index_info(%q)", idxName))
		if err != nil {
			return false, fmt.Errorf("inspect index_info(%q): %w", idxName, err)
		}
		var cols []string
		for infoRows.Next() {
			var (
				seqno int
				cid   int
				cname sql.NullString
			)
			if err := infoRows.Scan(&seqno, &cid, &cname); err != nil {
				_ = infoRows.Close()
				return false, fmt.Errorf("scan index_info(%q): %w", idxName, err)
			}
			if cname.Valid {
				cols = append(cols, cname.String)
			}
		}
		if err := infoRows.Err(); err != nil {
			_ = infoRows.Close()
			return false, fmt.Errorf("iterate index_info(%q): %w", idxName, err)
		}
		if err := infoRows.Close(); err != nil {
			return false, fmt.Errorf("close index_info(%q): %w", idxName, err)
		}
		if len(cols) == 1 && cols[0] == column {
			return true, nil
		}
	}
	return false, nil
}

func verifyDesktopSchemaV5Integrity(ctx context.Context, conn *sql.Conn) error {
	var (
		totalDocs    int
		distinctDocs int
		nullDocIDs   int
		totalFTS     int
	)
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*), COUNT(DISTINCT doc_id), COALESCE(SUM(CASE WHEN doc_id IS NULL THEN 1 ELSE 0 END), 0)
		 FROM entity_search_docs`,
	).Scan(&totalDocs, &distinctDocs, &nullDocIDs); err != nil {
		return fmt.Errorf("verify entity_search_docs doc_id uniqueness: %w", err)
	}
	if nullDocIDs > 0 || totalDocs != distinctDocs {
		return domain.UnsupportedSchema(
			fmt.Sprintf("desktop schema v5 integrity error: entity_search_docs doc_id not unique/non-null (total=%d distinct=%d null=%d)", totalDocs, distinctDocs, nullDocIDs),
		)
	}
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM entity_search_fts").Scan(&totalFTS); err != nil {
		return fmt.Errorf("verify entity_search_fts count: %w", err)
	}
	if totalFTS != totalDocs {
		return domain.UnsupportedSchema(
			fmt.Sprintf("desktop schema v5 integrity error: entity_search_docs count (%d) != entity_search_fts count (%d)", totalDocs, totalFTS),
		)
	}

	var missingDocCount int
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM entities e
		 LEFT JOIN entity_search_docs d ON d.entity_id = e.id
		 WHERE d.entity_id IS NULL`,
	).Scan(&missingDocCount); err != nil {
		return fmt.Errorf("verify entities -> entity_search_docs completeness: %w", err)
	}
	if missingDocCount > 0 {
		return domain.UnsupportedSchema(fmt.Sprintf("desktop schema v5 integrity error: %d entities missing entity_search_docs row", missingDocCount))
	}

	var orphanDocCount int
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM entity_search_docs d
		 LEFT JOIN entities e ON e.id = d.entity_id
		 WHERE e.id IS NULL`,
	).Scan(&orphanDocCount); err != nil {
		return fmt.Errorf("verify entity_search_docs -> entities completeness: %w", err)
	}
	if orphanDocCount > 0 {
		return domain.UnsupportedSchema(fmt.Sprintf("desktop schema v5 integrity error: %d orphan entity_search_docs rows", orphanDocCount))
	}

	var missingFTSCount int
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM entity_search_docs d
		 LEFT JOIN entity_search_fts f ON f.rowid = d.doc_id
		 WHERE f.rowid IS NULL`,
	).Scan(&missingFTSCount); err != nil {
		return fmt.Errorf("verify entity_search_docs -> entity_search_fts completeness: %w", err)
	}
	if missingFTSCount > 0 {
		return domain.UnsupportedSchema(fmt.Sprintf("desktop schema v5 integrity error: %d entity_search_docs rows missing FTS entry", missingFTSCount))
	}

	var orphanFTSCount int
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM entity_search_fts f
		 LEFT JOIN entity_search_docs d ON d.doc_id = f.rowid
		 WHERE d.doc_id IS NULL`,
	).Scan(&orphanFTSCount); err != nil {
		return fmt.Errorf("verify entity_search_fts -> entity_search_docs completeness: %w", err)
	}
	if orphanFTSCount > 0 {
		return domain.UnsupportedSchema(fmt.Sprintf("desktop schema v5 integrity error: %d orphan entity_search_fts rows", orphanFTSCount))
	}

	return nil
}

func verifyDesktopSchemaV4Integrity(ctx context.Context, conn *sql.Conn) error {
	var nullEntityCount int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages WHERE entity_id IS NULL").Scan(&nullEntityCount); err != nil {
		return fmt.Errorf("verify messages.entity_id not null: %w", err)
	}
	if nullEntityCount > 0 {
		return domain.UnsupportedSchema(fmt.Sprintf("desktop schema v4 integrity error: %d messages have NULL entity_id", nullEntityCount))
	}

	var headMismatchCount int
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM entities e
		 JOIN messages m ON m.id = e.head_message_id
		 WHERE m.entity_id != e.id`,
	).Scan(&headMismatchCount); err != nil {
		return fmt.Errorf("verify entities.head_message_id ownership: %w", err)
	}
	if headMismatchCount > 0 {
		return domain.UnsupportedSchema(fmt.Sprintf("desktop schema v4 integrity error: %d entities have mismatched head_message_id", headMismatchCount))
	}

	var sourceMismatchCount int
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM messages m
		 JOIN entities e ON e.id = m.entity_id
		 WHERE m.source_id != e.source_key`,
	).Scan(&sourceMismatchCount); err != nil {
		return fmt.Errorf("verify messages.source_id == entities.source_key: %w", err)
	}
	if sourceMismatchCount > 0 {
		return domain.UnsupportedSchema(fmt.Sprintf("desktop schema v4 integrity error: %d messages have source_id != entities.source_key", sourceMismatchCount))
	}

	rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("run PRAGMA foreign_key_check: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()
	if rows.Next() {
		var (
			table  string
			rowid  sql.NullInt64
			parent string
			fkid   int
		)
		_ = rows.Scan(&table, &rowid, &parent, &fkid)
		return domain.UnsupportedSchema(
			fmt.Sprintf("desktop schema v4 foreign_key_check failed on table %q (parent %q)", table, parent),
		)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate PRAGMA foreign_key_check: %w", err)
	}
	return nil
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

func verifyTableHasColumns(ctx context.Context, conn *sql.Conn, table string, required []string) error {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer func() {
		_ = rows.Close()
	}()

	present := make(map[string]struct{})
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
			return fmt.Errorf("scan %s table_info: %w", table, err)
		}
		present[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate %s table_info: %w", table, err)
	}
	for _, col := range required {
		if _, ok := present[col]; !ok {
			return domain.UnsupportedSchema(fmt.Sprintf("desktop schema missing required column %q.%q", table, col))
		}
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
