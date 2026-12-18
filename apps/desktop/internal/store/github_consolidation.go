package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

var (
	githubExternalIDEventTSPattern  = regexp.MustCompile(`:u(\d+):`)
	githubExternalIDSameSecKPattern = regexp.MustCompile(`:k(\d+)(?::|$)`)
)

func extractGitHubExternalIDEventTS(externalID string) int64 {
	m := githubExternalIDEventTSPattern.FindStringSubmatch(externalID)
	if m == nil {
		return 0
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return normalizeUnixSeconds(v)
}

func extractGitHubExternalIDSameSecK(externalID string) (int64, bool) {
	m := githubExternalIDSameSecKPattern.FindStringSubmatch(externalID)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func parseRFC3339UnixSec(raw string) int64 {
	ts := strings.TrimSpace(raw)
	if ts == "" {
		return 0
	}
	if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return parsed.Unix()
	}
	if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
		return parsed.Unix()
	}
	return 0
}

func extractMetadataEventTS(raw sql.NullString) int64 {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return 0
	}
	var meta struct {
		UpdatedAt   string `json:"updated_at"`
		PublishedAt string `json:"published_at"`
		CreatedAt   string `json:"created_at"`
	}
	if err := json.Unmarshal([]byte(raw.String), &meta); err != nil {
		return 0
	}
	if ts := parseRFC3339UnixSec(meta.UpdatedAt); ts > 0 {
		return ts
	}
	if ts := parseRFC3339UnixSec(meta.PublishedAt); ts > 0 {
		return ts
	}
	return parseRFC3339UnixSec(meta.CreatedAt)
}

func resolveMessageEventTS(externalID string, occurredAt, metadataJSON sql.NullString, receivedAt string) int64 {
	if ts := extractGitHubExternalIDEventTS(externalID); ts > 0 {
		return ts
	}
	if occurredAt.Valid {
		if ts := parseRFC3339UnixSec(occurredAt.String); ts > 0 {
			return ts
		}
	}
	if ts := extractMetadataEventTS(metadataJSON); ts > 0 {
		return ts
	}
	return parseRFC3339UnixSec(receivedAt)
}

// isLegacyGitHubCheckpointJSON reports whether a raw github-source checkpoint JSON is still in
// legacy pre-v2 format (schema_version != 2, or containing legacy items / baseline_epoch fields).
func isLegacyGitHubCheckpointJSON(raw string) bool {
	trimmed := bytes.TrimSpace([]byte(raw))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var header struct {
		SchemaVersion *float64 `json:"schema_version"`
	}
	if err := json.Unmarshal(trimmed, &header); err != nil {
		return false
	}
	if header.SchemaVersion == nil || int(*header.SchemaVersion) != 2 {
		return true
	}
	// Fast path for clean v2 checkpoints: skip deep repos/streams map unmarshaling unless
	// legacy keys ("items" / "baseline_epoch") or unicode escapes appear in the payload.
	if !bytes.Contains(trimmed, []byte(`"items"`)) &&
		!bytes.Contains(trimmed, []byte(`"baseline_epoch"`)) &&
		!bytes.Contains(trimmed, []byte(`\u`)) {
		return false
	}
	var env struct {
		Repos map[string]json.RawMessage `json:"repos"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return false
	}
	for _, repoRaw := range env.Repos {
		rt := bytes.TrimSpace(repoRaw)
		if len(rt) == 0 || rt[0] != '{' {
			continue
		}
		var repoMap map[string]json.RawMessage
		if err := json.Unmarshal(rt, &repoMap); err != nil {
			continue
		}
		if _, hasEpoch := repoMap["baseline_epoch"]; hasEpoch {
			return true
		}
		for _, streamName := range []string{"issues", "pulls", "releases"} {
			stRaw, ok := repoMap[streamName]
			if !ok {
				continue
			}
			stTrim := bytes.TrimSpace(stRaw)
			if len(stTrim) == 0 || stTrim[0] != '{' {
				continue
			}
			var stMap map[string]json.RawMessage
			if err := json.Unmarshal(stTrim, &stMap); err != nil {
				continue
			}
			if _, hasItems := stMap["items"]; hasItems {
				return true
			}
			if _, hasEpoch := stMap["baseline_epoch"]; hasEpoch {
				return true
			}
		}
	}
	return false
}

type consolidationEntityRow struct {
	id                    string
	entityKey             string
	observedState         string
	observedHash          string
	observationSeq        int64
	headMessageID         string
	originalURL           sql.NullString
	lastActivityAt        string
	readStatus            string
	readAt                sql.NullString
	triageStatus          string
	triagedBy             sql.NullString
	triagedAt             sql.NullString
	lastHumanStatus       sql.NullString
	humanDismissProtected int
	triageRevision        int64
	labelsJSON            string
	summary               sql.NullString
	createdAt             string
	updatedAt             string
	isCanonical           bool
}

type consolidationMessageRow struct {
	rowid              int64
	id                 string
	entityID           string
	externalID         string
	occurredAt         sql.NullString
	metadataJSON       sql.NullString
	receivedAt         string
	originalURL        sql.NullString
	change             string
	origObservationSeq int64
	fromCanonical      bool
	eventTS            int64
	sameSecK           int64
	hasK               bool
}

func sortConsolidationMessages(msgs []consolidationMessageRow) {
	// Precompute business timeline fields and check per-second whether all items carry :k<seq>:.
	allHaveKBySec := make(map[int64]bool, len(msgs))
	for i := range msgs {
		msgs[i].eventTS = resolveMessageEventTS(msgs[i].externalID, msgs[i].occurredAt, msgs[i].metadataJSON, msgs[i].receivedAt)
		msgs[i].sameSecK, msgs[i].hasK = extractGitHubExternalIDSameSecK(msgs[i].externalID)
		sec := msgs[i].eventTS
		if prev, seen := allHaveKBySec[sec]; !seen {
			allHaveKBySec[sec] = msgs[i].hasK
		} else {
			allHaveKBySec[sec] = prev && msgs[i].hasK
		}
	}

	sort.Slice(msgs, func(i, j int) bool {
		a, b := msgs[i], msgs[j]
		if a.eventTS != b.eventTS {
			return a.eventTS < b.eventTS
		}
		if allHaveKBySec[a.eventTS] && a.sameSecK != b.sameSecK {
			return a.sameSecK < b.sameSecK
		}
		if a.receivedAt != b.receivedAt {
			return a.receivedAt < b.receivedAt
		}
		// Within the same received_at (e.g. same Legacy CommitSourceBatch), preserve SQLite insertion order
		// (rowid) and canonical observation_seq relative order — never let random UUIDs invert timeline order.
		if a.fromCanonical && b.fromCanonical && a.origObservationSeq != b.origObservationSeq {
			return a.origObservationSeq < b.origObservationSeq
		}
		if a.rowid != b.rowid {
			return a.rowid < b.rowid
		}
		return a.id < b.id
	})
}

func nullStringEqualToArg(ns sql.NullString, arg any) bool {
	if arg == nil {
		return !ns.Valid
	}
	s, ok := arg.(string)
	if !ok {
		return false
	}
	return ns.Valid && ns.String == s
}

func survivorTriageFieldsChanged(
	before consolidationEntityRow,
	triageStatus string,
	triagedByArg any,
	triagedAtArg any,
	lastHumanStatus any,
	humanDismissProtected int,
	labelsJSON string,
	summaryArg any,
) bool {
	if triageStatus != before.triageStatus {
		return true
	}
	if !nullStringEqualToArg(before.triagedBy, triagedByArg) {
		return true
	}
	if !nullStringEqualToArg(before.triagedAt, triagedAtArg) {
		return true
	}
	if !nullStringEqualToArg(before.lastHumanStatus, lastHumanStatus) {
		return true
	}
	if humanDismissProtected != before.humanDismissProtected {
		return true
	}
	if labelsJSON != normalizeLegacyLabelsJSON(before.labelsJSON) {
		return true
	}
	if !nullStringEqualToArg(before.summary, summaryArg) {
		return true
	}
	return false
}

// consolidateLegacyGitHubEntities idempotently merges any B1-era transition GitHub entities
// (entity_key LIKE 'msg:%' whose messages carry legacy github:<repo_id>:<kind>:<num>: external IDs)
// and absorbs any newer silent-close state from legacy v1 checkpoints into canonical
// github:<repo_id>:<kind>:<num> entities without emitting domain events or advancing watermarks.
func (s *SQLiteStore) consolidateLegacyGitHubEntities(ctx context.Context, sourceKey string) error {
	trimmed := strings.TrimSpace(sourceKey)
	if trimmed == "" {
		return domain.InvalidArgument("source_key must be a non-empty string")
	}
	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		return s.consolidateLegacyGitHubEntitiesTx(ctx, wtx.conn, trimmed)
	})
}

// consolidateAllLegacyGitHubSourcesOnOpen performs a lightweight read check when opening a v4
// database and idempotently consolidates any postperch.github-source sources that still contain
// B1-era legacy msg:% transition entities OR legacy v1 checkpoints (schema_version != 2 or items).
// Zero write transactions are opened once all github-source checkpoints are clean schema_version=2
// and no msg:% transition rows remain.
func (s *SQLiteStore) consolidateAllLegacyGitHubSourcesOnOpen(ctx context.Context) error {
	sourceSet := make(map[string]struct{})
	if err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT s.source_key
			 FROM sources s
			 WHERE s.plugin_id = ?
			   AND EXISTS (
			     SELECT 1 FROM entities e
			     WHERE e.source_key = s.source_key
			       AND e.entity_key >= 'msg:'
			       AND e.entity_key < 'msg;'
			   )`,
			githubSourcePluginID,
		)
		if err != nil {
			return fmt.Errorf("scan legacy github msg entities: %w", err)
		}
		for rows.Next() {
			var sk string
			if err := rows.Scan(&sk); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy github source_key: %w", err)
			}
			sourceSet[sk] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		cpRows, err := conn.QueryContext(
			ctx,
			`SELECT s.source_key, sc.checkpoint_json
			 FROM sources s
			 JOIN source_checkpoints sc ON sc.instance_id = s.bound_instance_id
			 WHERE s.plugin_id = ? AND s.status = 'active'
			   AND sc.checkpoint_json IS NOT NULL AND sc.checkpoint_json != ''`,
			githubSourcePluginID,
		)
		if err != nil {
			return fmt.Errorf("scan legacy github checkpoints: %w", err)
		}
		defer func() { _ = cpRows.Close() }()
		for cpRows.Next() {
			var sk, rawCP string
			if err := cpRows.Scan(&sk, &rawCP); err != nil {
				return fmt.Errorf("scan legacy github checkpoint row: %w", err)
			}
			if isLegacyGitHubCheckpointJSON(rawCP) {
				sourceSet[sk] = struct{}{}
			}
		}
		return cpRows.Err()
	}); err != nil {
		return err
	}
	if len(sourceSet) == 0 {
		return nil
	}
	sourceKeys := make([]string, 0, len(sourceSet))
	for sk := range sourceSet {
		sourceKeys = append(sourceKeys, sk)
	}
	sort.Strings(sourceKeys)
	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		for _, sk := range sourceKeys {
			if err := s.consolidateLegacyGitHubEntitiesTx(ctx, wtx.conn, sk); err != nil {
				return err
			}
		}
		return nil
	})
}

const legacyGitHubObsGuardKeyPrefix = "legacy_github_obs_guard:"

type legacyGitHubObsGuard struct {
	InstanceID string           `json:"instance_id"`
	Entities   map[string]int64 `json:"entities"`
}

func legacyGitHubObsGuardKey(sourceKey string) string {
	return legacyGitHubObsGuardKeyPrefix + sourceKey
}

func loadLegacyGitHubObsGuardTx(
	ctx context.Context,
	conn *sql.Conn,
	sourceKey string,
	boundInstanceID string,
) (legacyGitHubObsGuard, error) {
	guard := legacyGitHubObsGuard{
		InstanceID: boundInstanceID,
		Entities:   make(map[string]int64),
	}
	var raw string
	err := conn.QueryRowContext(
		ctx,
		`SELECT value FROM app_settings WHERE key = ?`,
		legacyGitHubObsGuardKey(sourceKey),
	).Scan(&raw)
	if err == sql.ErrNoRows {
		return guard, nil
	}
	if err != nil {
		return guard, fmt.Errorf("load legacy github observation guard (%q): %w", sourceKey, err)
	}
	var parsed legacyGitHubObsGuard
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return guard, nil
	}
	if parsed.InstanceID != boundInstanceID {
		return guard, nil
	}
	if parsed.Entities != nil {
		guard.Entities = parsed.Entities
	}
	return guard, nil
}

func saveLegacyGitHubObsGuardTx(
	ctx context.Context,
	conn *sql.Conn,
	sourceKey string,
	guard legacyGitHubObsGuard,
	nowISO string,
) error {
	if len(guard.Entities) == 0 {
		return deleteLegacyGitHubObsGuardTx(ctx, conn, sourceKey)
	}
	encoded, err := json.Marshal(guard)
	if err != nil {
		return fmt.Errorf("marshal legacy github observation guard (%q): %w", sourceKey, err)
	}
	if _, err := conn.ExecContext(
		ctx,
		`INSERT INTO app_settings (key, value, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET
		   value = excluded.value,
		   updated_at = excluded.updated_at`,
		legacyGitHubObsGuardKey(sourceKey),
		string(encoded),
		nowISO,
	); err != nil {
		return fmt.Errorf("save legacy github observation guard (%q): %w", sourceKey, err)
	}
	return nil
}

func deleteLegacyGitHubObsGuardTx(
	ctx context.Context,
	conn *sql.Conn,
	sourceKey string,
) error {
	if _, err := conn.ExecContext(
		ctx,
		`DELETE FROM app_settings WHERE key = ?`,
		legacyGitHubObsGuardKey(sourceKey),
	); err != nil {
		return fmt.Errorf("delete legacy github observation guard (%q): %w", sourceKey, err)
	}
	return nil
}

func recordLegacyGitHubObsGuardIfLegacyTx(
	ctx context.Context,
	conn *sql.Conn,
	sourceKey string,
	boundInstanceID string,
	entityKeys []string,
	nowISO string,
) error {
	trimmedInst := strings.TrimSpace(boundInstanceID)
	if trimmedInst == "" || len(entityKeys) == 0 {
		return nil
	}
	var (
		cpRev int64
		rawCP sql.NullString
	)
	err := conn.QueryRowContext(
		ctx,
		`SELECT revision, checkpoint_json FROM source_checkpoints WHERE instance_id = ?`,
		trimmedInst,
	).Scan(&cpRev, &rawCP)
	if err == sql.ErrNoRows || !rawCP.Valid || !isLegacyGitHubCheckpointJSON(rawCP.String) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check legacy github checkpoint for observation guard (%q): %w", trimmedInst, err)
	}

	guard, err := loadLegacyGitHubObsGuardTx(ctx, conn, sourceKey, trimmedInst)
	if err != nil {
		return err
	}
	changed := false
	for _, ek := range entityKeys {
		if ek == "" {
			continue
		}
		if prev, ok := guard.Entities[ek]; !ok || prev < cpRev {
			guard.Entities[ek] = cpRev
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return saveLegacyGitHubObsGuardTx(ctx, conn, sourceKey, guard, nowISO)
}

func (s *SQLiteStore) consolidateLegacyGitHubEntitiesTx(
	ctx context.Context,
	conn *sql.Conn,
	sourceKey string,
) error {
	var (
		pluginID        string
		boundInstanceID sql.NullString
	)
	err := conn.QueryRowContext(
		ctx,
		`SELECT plugin_id, bound_instance_id FROM sources WHERE source_key = ?`,
		sourceKey,
	).Scan(&pluginID, &boundInstanceID)
	if err == sql.ErrNoRows || pluginID != githubSourcePluginID {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load source %q for github consolidation: %w", sourceKey, err)
	}

	// Load legacy checkpoint snapshots (if the bound instance still holds a pre-v2 checkpoint).
	cpSnapshots := make(map[entityGroupKey]githubCheckpointSnapshot)
	var (
		cpRev       int64
		hasLegacyCP bool
		boundInstID string
	)
	if boundInstanceID.Valid && strings.TrimSpace(boundInstanceID.String) != "" {
		boundInstID = strings.TrimSpace(boundInstanceID.String)
		var rawCP sql.NullString
		cpErr := conn.QueryRowContext(
			ctx,
			`SELECT revision, checkpoint_json FROM source_checkpoints WHERE instance_id = ?`,
			boundInstID,
		).Scan(&cpRev, &rawCP)
		if cpErr != nil && cpErr != sql.ErrNoRows {
			return fmt.Errorf("load checkpoint for github consolidation (%q): %w", boundInstID, cpErr)
		}
		if rawCP.Valid && isLegacyGitHubCheckpointJSON(rawCP.String) {
			hasLegacyCP = true
			extractGitHubCheckpointSnapshots(sourceKey, rawCP.String, cpSnapshots)
		}
	}

	var (
		obsGuard   legacyGitHubObsGuard
		guardDirty bool
	)
	if hasLegacyCP && len(cpSnapshots) > 0 {
		loadedGuard, err := loadLegacyGitHubObsGuardTx(ctx, conn, sourceKey, boundInstID)
		if err != nil {
			return err
		}
		obsGuard = loadedGuard
	}

	// Load all msg:% transition entities and their messages for this source.
	rows, err := conn.QueryContext(
		ctx,
		`SELECT e.id, e.entity_key, e.observed_state, e.observed_hash, e.observation_seq,
		        e.head_message_id, e.original_url, e.last_activity_at,
		        e.read_status, e.read_at, e.triage_status, e.triaged_by, e.triaged_at,
		        e.last_human_status, e.human_dismiss_protected, e.triage_revision,
		        e.labels_json, e.summary, e.created_at, e.updated_at,
		        m.rowid, m.id, m.external_id, m.occurred_at, m.metadata_json, m.received_at,
		        m.original_url, m.change, m.observation_seq
		 FROM entities e
		 JOIN messages m ON m.entity_id = e.id
		 WHERE e.source_key = ? AND e.entity_key >= 'msg:' AND e.entity_key < 'msg;'
		 ORDER BY m.rowid ASC`,
		sourceKey,
	)
	if err != nil {
		return fmt.Errorf("query legacy github msg entities for %q: %w", sourceKey, err)
	}
	defer func() { _ = rows.Close() }()

	legacyEntsByID := make(map[string]consolidationEntityRow)
	legacyMsgsByEntID := make(map[string][]consolidationMessageRow)
	legacyTargetKeyByEntID := make(map[string]string)
	ineligibleEntID := make(map[string]bool)

	for rows.Next() {
		var (
			ent consolidationEntityRow
			msg consolidationMessageRow
		)
		if err := rows.Scan(
			&ent.id,
			&ent.entityKey,
			&ent.observedState,
			&ent.observedHash,
			&ent.observationSeq,
			&ent.headMessageID,
			&ent.originalURL,
			&ent.lastActivityAt,
			&ent.readStatus,
			&ent.readAt,
			&ent.triageStatus,
			&ent.triagedBy,
			&ent.triagedAt,
			&ent.lastHumanStatus,
			&ent.humanDismissProtected,
			&ent.triageRevision,
			&ent.labelsJSON,
			&ent.summary,
			&ent.createdAt,
			&ent.updatedAt,
			&msg.rowid,
			&msg.id,
			&msg.externalID,
			&msg.occurredAt,
			&msg.metadataJSON,
			&msg.receivedAt,
			&msg.originalURL,
			&msg.change,
			&msg.origObservationSeq,
		); err != nil {
			return fmt.Errorf("scan legacy github entity row: %w", err)
		}
		msg.entityID = ent.id
		legacyEntsByID[ent.id] = ent
		legacyMsgsByEntID[ent.id] = append(legacyMsgsByEntID[ent.id], msg)

		match := githubExternalIDPattern.FindStringSubmatch(msg.externalID)
		if match == nil {
			ineligibleEntID[ent.id] = true
			continue
		}
		targetKey := fmt.Sprintf("github:%s:%s:%s", match[1], match[2], match[3])
		if prevKey, exists := legacyTargetKeyByEntID[ent.id]; exists && prevKey != targetKey {
			ineligibleEntID[ent.id] = true
			continue
		}
		legacyTargetKeyByEntID[ent.id] = targetKey
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate legacy github entity rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy github entity rows: %w", err)
	}

	// Group eligible legacy entities by canonical target entity_key.
	type legacyGroup struct {
		targetKey string
		ents      []consolidationEntityRow
		msgs      []consolidationMessageRow
	}
	groupsByKey := make(map[string]*legacyGroup)
	for entID, targetKey := range legacyTargetKeyByEntID {
		if ineligibleEntID[entID] {
			continue
		}
		g := groupsByKey[targetKey]
		if g == nil {
			g = &legacyGroup{targetKey: targetKey}
			groupsByKey[targetKey] = g
		}
		g.ents = append(g.ents, legacyEntsByID[entID])
		g.msgs = append(g.msgs, legacyMsgsByEntID[entID]...)
	}

	targetKeys := make([]string, 0, len(groupsByKey))
	for tk := range groupsByKey {
		targetKeys = append(targetKeys, tk)
	}
	sort.Strings(targetKeys)

	consolidatedKeys := make(map[string]bool, len(targetKeys))
	for _, targetKey := range targetKeys {
		consolidatedKeys[targetKey] = true
		g := groupsByKey[targetKey]
		sort.Slice(g.ents, func(i, j int) bool {
			if g.ents[i].createdAt != g.ents[j].createdAt {
				return g.ents[i].createdAt < g.ents[j].createdAt
			}
			return g.ents[i].id < g.ents[j].id
		})

		// Check whether a canonical entity already exists for (source_key, targetKey).
		var canonEnt consolidationEntityRow
		hasCanon := false
		err := conn.QueryRowContext(
			ctx,
			`SELECT id, entity_key, observed_state, observed_hash, observation_seq,
			        head_message_id, original_url, last_activity_at,
			        read_status, read_at, triage_status, triaged_by, triaged_at,
			        last_human_status, human_dismiss_protected, triage_revision,
			        labels_json, summary, created_at, updated_at
			 FROM entities
			 WHERE source_key = ? AND entity_key = ?`,
			sourceKey,
			targetKey,
		).Scan(
			&canonEnt.id,
			&canonEnt.entityKey,
			&canonEnt.observedState,
			&canonEnt.observedHash,
			&canonEnt.observationSeq,
			&canonEnt.headMessageID,
			&canonEnt.originalURL,
			&canonEnt.lastActivityAt,
			&canonEnt.readStatus,
			&canonEnt.readAt,
			&canonEnt.triageStatus,
			&canonEnt.triagedBy,
			&canonEnt.triagedAt,
			&canonEnt.lastHumanStatus,
			&canonEnt.humanDismissProtected,
			&canonEnt.triageRevision,
			&canonEnt.labelsJSON,
			&canonEnt.summary,
			&canonEnt.createdAt,
			&canonEnt.updatedAt,
		)
		if err == nil {
			canonEnt.isCanonical = true
			hasCanon = true
		} else if err != sql.ErrNoRows {
			return fmt.Errorf("lookup canonical github entity (%q, %q): %w", sourceKey, targetKey, err)
		}

		allMsgs := make([]consolidationMessageRow, 0, len(g.msgs)+4)
		allEnts := make([]consolidationEntityRow, 0, len(g.ents)+1)
		entByID := make(map[string]consolidationEntityRow, len(g.ents)+1)

		var (
			survivorID      string
			survivorBefore  consolidationEntityRow
			deleteEntityIDs []string
		)

		if hasCanon {
			survivorID = canonEnt.id
			survivorBefore = canonEnt
			allEnts = append(allEnts, canonEnt)
			entByID[canonEnt.id] = canonEnt
			for _, le := range g.ents {
				allEnts = append(allEnts, le)
				entByID[le.id] = le
				deleteEntityIDs = append(deleteEntityIDs, le.id)
			}

			cRows, err := conn.QueryContext(
				ctx,
				`SELECT rowid, id, entity_id, external_id, occurred_at, metadata_json,
				        received_at, original_url, change, observation_seq
				 FROM messages
				 WHERE entity_id = ?
				 ORDER BY observation_seq ASC, rowid ASC`,
				canonEnt.id,
			)
			if err != nil {
				return fmt.Errorf("load canonical entity messages %q: %w", canonEnt.id, err)
			}
			for cRows.Next() {
				var m consolidationMessageRow
				if err := cRows.Scan(
					&m.rowid,
					&m.id,
					&m.entityID,
					&m.externalID,
					&m.occurredAt,
					&m.metadataJSON,
					&m.receivedAt,
					&m.originalURL,
					&m.change,
					&m.origObservationSeq,
				); err != nil {
					_ = cRows.Close()
					return fmt.Errorf("scan canonical entity message: %w", err)
				}
				m.fromCanonical = true
				allMsgs = append(allMsgs, m)
			}
			if err := cRows.Err(); err != nil {
				_ = cRows.Close()
				return fmt.Errorf("iterate canonical entity messages: %w", err)
			}
			if err := cRows.Close(); err != nil {
				return fmt.Errorf("close canonical entity messages: %w", err)
			}
		} else {
			survivorID = g.ents[0].id
			survivorBefore = g.ents[0]
			for idx, le := range g.ents {
				allEnts = append(allEnts, le)
				entByID[le.id] = le
				if idx > 0 {
					deleteEntityIDs = append(deleteEntityIDs, le.id)
				}
			}
		}

		allMsgs = append(allMsgs, g.msgs...)
		sortConsolidationMessages(allMsgs)
		headMsg := allMsgs[len(allMsgs)-1]

		// Determine winning triage state (Human > Agent > System/Canonical/Latest) and monotonic protection.
		chosen := chooseConsolidatedTriageEntity(allEnts, headMsg.entityID)
		var maxRevision int64
		humanDismissProtected := 0
		var lastHumanStatus any
		bestHumanTS := ""
		for _, e := range allEnts {
			if e.triageRevision > maxRevision {
				maxRevision = e.triageRevision
			}
			if e.humanDismissProtected != 0 {
				humanDismissProtected = 1
			}
			if e.lastHumanStatus.Valid && strings.TrimSpace(e.lastHumanStatus.String) != "" {
				ts := e.triagedAt.String
				if ts == "" {
					ts = e.updatedAt
				}
				if lastHumanStatus == nil || ts > bestHumanTS || (ts == bestHumanTS && e.isCanonical) {
					lastHumanStatus = e.lastHumanStatus.String
					bestHumanTS = ts
				}
			}
			if e.triagedBy.Valid &&
				e.triagedBy.String == string(domain.TriageActorHuman) &&
				e.triageStatus != string(domain.TriageStatusUntriaged) {
				humanDismissProtected = 1
				ts := e.triagedAt.String
				if ts == "" {
					ts = e.updatedAt
				}
				if lastHumanStatus == nil || ts >= bestHumanTS {
					lastHumanStatus = e.triageStatus
					bestHumanTS = ts
				}
			}
		}

		// Read status comes from the entity owning the latest observation (headMsg).
		headOwner := entByID[headMsg.entityID]
		readStatus := headOwner.readStatus
		if readStatus != string(domain.ReadStatusRead) {
			readStatus = string(domain.ReadStatusUnread)
		}
		var readAt any
		if readStatus == string(domain.ReadStatusRead) && headOwner.readAt.Valid {
			readAt = headOwner.readAt.String
		}

		// Original URL: latest non-empty URL across messages, falling back to canonical entity.
		var originalURL any
		for i := len(allMsgs) - 1; i >= 0; i-- {
			if allMsgs[i].originalURL.Valid && strings.TrimSpace(allMsgs[i].originalURL.String) != "" {
				originalURL = allMsgs[i].originalURL.String
				break
			}
		}
		if originalURL == nil && hasCanon && canonEnt.originalURL.Valid && strings.TrimSpace(canonEnt.originalURL.String) != "" {
			originalURL = canonEnt.originalURL.String
		}

		// Observed state & hash:
		// Respect freshness when comparing legacy v1 checkpoint snapshot against headMsg so stale
		// checkpoints never overwrite newer observations while newer silent closes are absorbed.
		gk := entityGroupKey{sourceKey: sourceKey, entityKey: targetKey}
		observedState := ""
		observedHash := ""
		snap, hasSnap := cpSnapshots[gk]
		baseState := deriveGitHubObservedStateFromMetadata(targetKey, headMsg.metadataJSON)
		baseHash := deriveGitHubObservedHashFromExternalID(headMsg.externalID)
		if hasCanon && headMsg.id == canonEnt.headMessageID && canonEnt.observedState != "" {
			observedState = canonEnt.observedState
			observedHash = canonEnt.observedHash
		} else {
			observedState = baseState
			observedHash = baseHash
		}
		guardedRev, guarded := obsGuard.Entities[targetKey]
		if hasSnap && (!guarded || guardedRev < cpRev) && shouldApplyLegacyCheckpointSnapshot(observedState, observedHash, headMsg, snap) {
			observedState = snap.observedState
			if snap.observedHash != "" {
				observedHash = snap.observedHash
			}
			if hasLegacyCP {
				obsGuard.Entities[targetKey] = cpRev
				guardDirty = true
			}
		}

		labelsJSON := normalizeLegacyLabelsJSON(chosen.labelsJSON)
		triageStatus := chosen.triageStatus
		if !domain.TriageStatus(triageStatus).IsValid() {
			triageStatus = string(domain.TriageStatusUntriaged)
		}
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

		// R1-c: If consolidation alters ANY triage field on the surviving entity row, bump
		// triage_revision past maxRevision so all pre-consolidation CAS tokens are invalidated.
		mergedRevision := maxRevision
		if survivorTriageFieldsChanged(
			survivorBefore,
			triageStatus,
			triagedByArg,
			triagedAtArg,
			lastHumanStatus,
			humanDismissProtected,
			labelsJSON,
			summaryArg,
		) {
			mergedRevision = maxRevision + 1
		}

		createdAt := allMsgs[0].receivedAt
		lastActivityAt := headMsg.receivedAt
		updatedAt := headMsg.receivedAt
		for _, e := range allEnts {
			if e.createdAt != "" && e.createdAt < createdAt {
				createdAt = e.createdAt
			}
			if e.lastActivityAt > lastActivityAt {
				lastActivityAt = e.lastActivityAt
			}
			if e.updatedAt > updatedAt {
				updatedAt = e.updatedAt
			}
		}

		// Phase 1: Detach all messages in the group onto survivorID with negative temp observation_seq
		// to guarantee zero UNIQUE(entity_id, observation_seq) collisions and zero FK references to deleted rows.
		for idx, m := range allMsgs {
			if _, err := conn.ExecContext(
				ctx,
				`UPDATE messages SET entity_id = ?, observation_seq = ? WHERE id = ?`,
				survivorID,
				-int64(idx+1),
				m.id,
			); err != nil {
				return fmt.Errorf("stage consolidated message %q -> %q: %w", m.id, survivorID, err)
			}
		}

		// Phase 2: Update survivor entity row with canonical entity_key and consolidated fields.
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE entities
			 SET entity_key = ?,
			     observed_state = ?,
			     observed_hash = ?,
			     observation_seq = ?,
			     head_message_id = ?,
			     original_url = ?,
			     last_activity_at = ?,
			     read_status = ?,
			     read_at = ?,
			     triage_status = ?,
			     triaged_by = ?,
			     triaged_at = ?,
			     last_human_status = ?,
			     human_dismiss_protected = ?,
			     triage_revision = ?,
			     labels_json = ?,
			     summary = ?,
			     created_at = ?,
			     updated_at = ?
			 WHERE id = ?`,
			targetKey,
			observedState,
			observedHash,
			int64(len(allMsgs)),
			headMsg.id,
			originalURL,
			lastActivityAt,
			readStatus,
			readAt,
			triageStatus,
			triagedByArg,
			triagedAtArg,
			lastHumanStatus,
			humanDismissProtected,
			mergedRevision,
			labelsJSON,
			summaryArg,
			createdAt,
			updatedAt,
			survivorID,
		); err != nil {
			return fmt.Errorf("update consolidated github entity %q (%q): %w", survivorID, targetKey, err)
		}

		// Phase 3: Delete search index entries and now-empty transition msg:% entity rows.
		if err := deleteEntitySearchIndexBatchTx(ctx, conn, deleteEntityIDs); err != nil {
			return fmt.Errorf("delete search index for consolidated transition entities: %w", err)
		}
		for _, delID := range deleteEntityIDs {
			if _, err := conn.ExecContext(ctx, `DELETE FROM entities WHERE id = ?`, delID); err != nil {
				return fmt.Errorf("delete consolidated transition entity %q: %w", delID, err)
			}
		}

		// Phase 4: Assign final contiguous observation_seq = 1..N and timeline-consistent change values.
		prevState := ""
		for idx, m := range allMsgs {
			seq := int64(idx + 1)
			curState := deriveGitHubObservedStateFromMetadata(targetKey, m.metadataJSON)
			changeVal := m.change
			if !m.fromCanonical || m.origObservationSeq != seq {
				if idx == 0 {
					changeVal = string(domain.ObservationChangeCreated)
				} else {
					changeVal = string(inferBackfillChange(targetKey, prevState, curState))
				}
			}
			prevState = curState

			if _, err := conn.ExecContext(
				ctx,
				`UPDATE messages SET observation_seq = ?, change = ? WHERE id = ?`,
				seq,
				changeVal,
				m.id,
			); err != nil {
				return fmt.Errorf("finalize consolidated message %q seq=%d: %w", m.id, seq, err)
			}
		}

		// Phase 5: Rebuild the FTS5 search index entry for the surviving consolidated entity.
		var headTitle, headContent string
		if err := conn.QueryRowContext(
			ctx,
			`SELECT title, content FROM messages WHERE id = ?`,
			headMsg.id,
		).Scan(&headTitle, &headContent); err != nil {
			return fmt.Errorf("load head message %q for consolidated search index: %w", headMsg.id, err)
		}
		summaryStr := ""
		if sVal, ok := summaryArg.(string); ok {
			summaryStr = sVal
		}
		if err := upsertEntitySearchIndexTx(
			ctx,
			conn,
			survivorID,
			headTitle,
			headContent,
			summaryStr,
			decodeLabelsForSearch(labelsJSON),
		); err != nil {
			return fmt.Errorf("rebuild search index for consolidated entity %q: %w", survivorID, err)
		}
	}

	// R1-b: Absorb newer silent-close (or silent metadata) state from legacy v1 checkpoint snapshots
	// onto existing canonical entities that had ZERO msg:% transition rows during B1!
	if len(cpSnapshots) > 0 {
		snapKeys := make([]entityGroupKey, 0, len(cpSnapshots))
		for gk := range cpSnapshots {
			if !consolidatedKeys[gk.entityKey] {
				snapKeys = append(snapKeys, gk)
			}
		}
		sort.Slice(snapKeys, func(i, j int) bool {
			return snapKeys[i].entityKey < snapKeys[j].entityKey
		})

		for _, gk := range snapKeys {
			if guardedRev, guarded := obsGuard.Entities[gk.entityKey]; guarded && guardedRev >= cpRev {
				continue
			}
			snap := cpSnapshots[gk]
			if snap.observedState == "" {
				continue
			}
			var (
				entID      string
				curState   string
				curHash    string
				curUpdated string
				headMsg    consolidationMessageRow
			)
			err := conn.QueryRowContext(
				ctx,
				`SELECT e.id, e.observed_state, e.observed_hash, e.updated_at,
				        m.rowid, m.id, m.external_id, m.occurred_at, m.metadata_json, m.received_at
				 FROM entities e
				 JOIN messages m ON m.id = e.head_message_id
				 WHERE e.source_key = ? AND e.entity_key = ?`,
				sourceKey,
				gk.entityKey,
			).Scan(
				&entID,
				&curState,
				&curHash,
				&curUpdated,
				&headMsg.rowid,
				&headMsg.id,
				&headMsg.externalID,
				&headMsg.occurredAt,
				&headMsg.metadataJSON,
				&headMsg.receivedAt,
			)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return fmt.Errorf("load canonical entity for silent checkpoint check (%q, %q): %w", sourceKey, gk.entityKey, err)
			}
			headMsg.eventTS = resolveMessageEventTS(headMsg.externalID, headMsg.occurredAt, headMsg.metadataJSON, headMsg.receivedAt)
			headMsg.sameSecK, headMsg.hasK = extractGitHubExternalIDSameSecK(headMsg.externalID)

			if !shouldApplyLegacyCheckpointSnapshot(curState, curHash, headMsg, snap) {
				continue
			}
			nextState := snap.observedState
			nextHash := curHash
			if snap.observedHash != "" {
				nextHash = snap.observedHash
			}
			if nextState == curState && nextHash == curHash {
				continue
			}
			nextUpdated := curUpdated
			if snap.observedTS > 0 {
				snapISO := domain.FormatUTC(time.Unix(snap.observedTS, 0).UTC())
				if snapISO > nextUpdated {
					nextUpdated = snapISO
				}
			} else if snap.eventTS > 0 {
				snapISO := domain.FormatUTC(time.Unix(snap.eventTS, 0).UTC())
				if snapISO > nextUpdated {
					nextUpdated = snapISO
				}
			}
			if _, err := conn.ExecContext(
				ctx,
				`UPDATE entities
				 SET observed_state = ?, observed_hash = ?, updated_at = ?
				 WHERE id = ?`,
				nextState,
				nextHash,
				nextUpdated,
				entID,
			); err != nil {
				return fmt.Errorf("apply silent legacy checkpoint snapshot to entity %q (%q): %w", entID, gk.entityKey, err)
			}
			if hasLegacyCP {
				obsGuard.Entities[gk.entityKey] = cpRev
				guardDirty = true
			}
		}
	}

	if guardDirty {
		if err := saveLegacyGitHubObsGuardTx(ctx, conn, sourceKey, obsGuard, domain.FormatUTC(s.clock.Now())); err != nil {
			return err
		}
	}

	return nil
}

// shouldApplyLegacyCheckpointSnapshot decides whether a legacy v1 checkpoint snapshot is strictly
// valid and at least as fresh as headMsg (preventing stale v1 checkpoints from overwriting newer
// host observations while faithfully absorbing B1 silent-close transitions).
func shouldApplyLegacyCheckpointSnapshot(
	curState string,
	curHash string,
	headMsg consolidationMessageRow,
	snap githubCheckpointSnapshot,
) bool {
	if snap.observedState == "" {
		return false
	}
	if snap.observedState == curState && (snap.observedHash == "" || snap.observedHash == curHash) {
		return false
	}

	isV12Obs := strings.HasPrefix(headMsg.externalID, domain.ReservedObservationExternalIDPrefix)
	headTS := normalizeUnixSeconds(headMsg.eventTS)
	snapTS := normalizeUnixSeconds(snap.eventTS)

	// Case 1: Snapshot lacks an explicit business event timestamp (u/ts/e/updated_at missing or <= 0).
	// Conservatively refuse to overwrite any populated entity whose head message has a valid timestamp,
	// and never overwrite a v1.2.0 __obs__: observation.
	if snapTS <= 0 {
		if isV12Obs {
			return false
		}
		return curState == "" || headTS <= 0
	}

	// Case 2: Both snapshot and head message carry normalized Unix-second business timestamps.
	if headTS > 0 {
		if snapTS < headTS {
			// Stale checkpoint snapshot — never regress a newer host observation!
			return false
		}
		if snapTS == headTS {
			if isV12Obs {
				// v1.2.0 host observation at the same second takes precedence over legacy v1 checkpoint.
				return false
			}
			if headMsg.hasK && snap.seqK < headMsg.sameSecK {
				return false
			}
		}
		return true
	}

	// Case 3: Snapshot carries a valid business timestamp while head message has none.
	return true
}

func chooseConsolidatedTriageEntity(
	ents []consolidationEntityRow,
	headOwnerID string,
) consolidationEntityRow {
	triageTS := func(e consolidationEntityRow) string {
		if e.triagedAt.Valid && e.triagedAt.String != "" {
			return e.triagedAt.String
		}
		return e.updatedAt
	}

	// Priority 1: latest human triage decision.
	bestIdx := -1
	bestTS := ""
	for i, e := range ents {
		isHuman := e.triagedBy.Valid && e.triagedBy.String == string(domain.TriageActorHuman)
		if !isHuman {
			continue
		}
		ts := triageTS(e)
		if bestIdx == -1 || ts > bestTS || (ts == bestTS && e.isCanonical) {
			bestIdx = i
			bestTS = ts
		}
	}
	if bestIdx >= 0 {
		return ents[bestIdx]
	}

	// Priority 1b: any entity carrying human_dismiss_protected / last_human_status (e.g. protected canonical entity).
	for i, e := range ents {
		if e.humanDismissProtected == 0 && (!e.lastHumanStatus.Valid || e.lastHumanStatus.String == "") {
			continue
		}
		ts := triageTS(e)
		if bestIdx == -1 || ts > bestTS || (ts == bestTS && e.isCanonical) {
			bestIdx = i
			bestTS = ts
		}
	}
	if bestIdx >= 0 {
		return ents[bestIdx]
	}

	// Priority 2: latest agent triage decision.
	for i, e := range ents {
		if !e.triagedBy.Valid || e.triagedBy.String != string(domain.TriageActorAgent) {
			continue
		}
		ts := triageTS(e)
		if bestIdx == -1 || ts > bestTS || (ts == bestTS && e.isCanonical) {
			bestIdx = i
			bestTS = ts
		}
	}
	if bestIdx >= 0 {
		return ents[bestIdx]
	}

	// Priority 3: canonical entity if present, else entity owning latest message.
	for _, e := range ents {
		if e.isCanonical {
			return e
		}
	}
	for _, e := range ents {
		if e.id == headOwnerID {
			return e
		}
	}
	return ents[len(ents)-1]
}
