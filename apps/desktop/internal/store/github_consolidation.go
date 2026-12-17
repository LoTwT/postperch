package store

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

var githubExternalIDEventTSPattern = regexp.MustCompile(`:u(\d+):`)

func extractGitHubExternalIDEventTS(externalID string) int64 {
	m := githubExternalIDEventTSPattern.FindStringSubmatch(externalID)
	if m == nil {
		return 0
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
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
	id            string
	entityID      string
	externalID    string
	metadataJSON  sql.NullString
	receivedAt    string
	originalURL   sql.NullString
	change        string
	fromCanonical bool
}

// ConsolidateLegacyGitHubEntities idempotently merges any B1-era transition GitHub entities
// (entity_key LIKE 'msg:%' whose messages carry legacy github:<repo_id>:<kind>:<num>: external IDs)
// for sourceKey into their canonical github:<repo_id>:<kind>:<num> entities without emitting
// domain events or advancing resource watermarks.
func (s *SQLiteStore) ConsolidateLegacyGitHubEntities(ctx context.Context, sourceKey string) error {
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
// B1-era legacy msg:% transition entities. Zero write transactions are opened when none exist.
func (s *SQLiteStore) consolidateAllLegacyGitHubSourcesOnOpen(ctx context.Context) error {
	var sourceKeys []string
	if err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT DISTINCT e.source_key
			 FROM entities e
			 JOIN sources s ON s.source_key = e.source_key
			 WHERE s.plugin_id = ? AND e.entity_key LIKE 'msg:%'
			 ORDER BY e.source_key ASC`,
			githubSourcePluginID,
		)
		if err != nil {
			return fmt.Errorf("scan legacy github msg entities: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var sk string
			if err := rows.Scan(&sk); err != nil {
				return fmt.Errorf("scan legacy github source_key: %w", err)
			}
			sourceKeys = append(sourceKeys, sk)
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	if len(sourceKeys) == 0 {
		return nil
	}
	return s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		for _, sk := range sourceKeys {
			if err := s.consolidateLegacyGitHubEntitiesTx(ctx, wtx.conn, sk); err != nil {
				return err
			}
		}
		return nil
	})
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

	// Load all msg:% transition entities and their messages for this source.
	rows, err := conn.QueryContext(
		ctx,
		`SELECT e.id, e.entity_key, e.observed_state, e.observed_hash, e.observation_seq,
		        e.head_message_id, e.original_url, e.last_activity_at,
		        e.read_status, e.read_at, e.triage_status, e.triaged_by, e.triaged_at,
		        e.last_human_status, e.human_dismiss_protected, e.triage_revision,
		        e.labels_json, e.summary, e.created_at, e.updated_at,
		        m.id, m.external_id, m.metadata_json, m.received_at, m.original_url, m.change
		 FROM entities e
		 JOIN messages m ON m.entity_id = e.id
		 WHERE e.source_key = ? AND e.entity_key LIKE 'msg:%'
		 ORDER BY m.received_at ASC, m.id ASC`,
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
			&msg.id,
			&msg.externalID,
			&msg.metadataJSON,
			&msg.receivedAt,
			&msg.originalURL,
			&msg.change,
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
	if len(groupsByKey) == 0 {
		return nil
	}

	// Absorb any silent-closed snapshots from the bound instance's checkpoint (if still legacy).
	cpSnapshots := make(map[entityGroupKey]githubCheckpointSnapshot)
	if boundInstanceID.Valid && strings.TrimSpace(boundInstanceID.String) != "" {
		var rawCP sql.NullString
		cpErr := conn.QueryRowContext(
			ctx,
			`SELECT checkpoint_json FROM source_checkpoints WHERE instance_id = ?`,
			boundInstanceID.String,
		).Scan(&rawCP)
		if cpErr != nil && cpErr != sql.ErrNoRows {
			return fmt.Errorf("load checkpoint for github consolidation (%q): %w", boundInstanceID.String, cpErr)
		}
		if rawCP.Valid && strings.TrimSpace(rawCP.String) != "" {
			extractGitHubCheckpointSnapshots(sourceKey, rawCP.String, cpSnapshots)
		}
	}

	targetKeys := make([]string, 0, len(groupsByKey))
	for tk := range groupsByKey {
		targetKeys = append(targetKeys, tk)
	}
	sort.Strings(targetKeys)

	for _, targetKey := range targetKeys {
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

		var survivorID string
		var deleteEntityIDs []string

		if hasCanon {
			survivorID = canonEnt.id
			allEnts = append(allEnts, canonEnt)
			entByID[canonEnt.id] = canonEnt
			for _, le := range g.ents {
				allEnts = append(allEnts, le)
				entByID[le.id] = le
				deleteEntityIDs = append(deleteEntityIDs, le.id)
			}

			cRows, err := conn.QueryContext(
				ctx,
				`SELECT id, entity_id, external_id, metadata_json, received_at, original_url, change
				 FROM messages
				 WHERE entity_id = ?
				 ORDER BY observation_seq ASC, received_at ASC, id ASC`,
				canonEnt.id,
			)
			if err != nil {
				return fmt.Errorf("load canonical entity messages %q: %w", canonEnt.id, err)
			}
			for cRows.Next() {
				var m consolidationMessageRow
				if err := cRows.Scan(
					&m.id,
					&m.entityID,
					&m.externalID,
					&m.metadataJSON,
					&m.receivedAt,
					&m.originalURL,
					&m.change,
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
			for idx, le := range g.ents {
				allEnts = append(allEnts, le)
				entByID[le.id] = le
				if idx > 0 {
					deleteEntityIDs = append(deleteEntityIDs, le.id)
				}
			}
		}

		allMsgs = append(allMsgs, g.msgs...)
		sort.Slice(allMsgs, func(i, j int) bool {
			if allMsgs[i].receivedAt != allMsgs[j].receivedAt {
				return allMsgs[i].receivedAt < allMsgs[j].receivedAt
			}
			return allMsgs[i].id < allMsgs[j].id
		})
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
		// - If existing canonical entity already owns the latest message and has observed state, preserve it
		//   unless checkpoint provides a snapshot when canonical observed_state is empty.
		// - Otherwise (new canonical entity or newer legacy msg), prefer checkpoint snapshot (captures silent
		//   closes from tracked_close_action=ignore), else derive from headMsg metadata & external_id.
		gk := entityGroupKey{sourceKey: sourceKey, entityKey: targetKey}
		observedState := ""
		observedHash := ""
		headEventTS := extractGitHubExternalIDEventTS(headMsg.externalID)
		snap, hasSnap := cpSnapshots[gk]
		useSnap := hasSnap && (headEventTS == 0 || snap.eventTS >= headEventTS)
		if hasCanon && headMsg.id == canonEnt.headMessageID && canonEnt.observedState != "" {
			observedState = canonEnt.observedState
			observedHash = canonEnt.observedHash
			if useSnap && snap.observedState != "" {
				observedState = snap.observedState
				if snap.observedHash != "" {
					observedHash = snap.observedHash
				}
			}
		} else if useSnap {
			observedState = snap.observedState
			observedHash = snap.observedHash
		} else {
			observedState = deriveGitHubObservedStateFromMetadata(targetKey, headMsg.metadataJSON)
			observedHash = deriveGitHubObservedHashFromExternalID(headMsg.externalID)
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
			maxRevision,
			labelsJSON,
			summaryArg,
			createdAt,
			updatedAt,
			survivorID,
		); err != nil {
			return fmt.Errorf("update consolidated github entity %q (%q): %w", survivorID, targetKey, err)
		}

		// Phase 3: Delete now-empty transition msg:% entity rows.
		for _, delID := range deleteEntityIDs {
			if _, err := conn.ExecContext(ctx, `DELETE FROM entities WHERE id = ?`, delID); err != nil {
				return fmt.Errorf("delete consolidated transition entity %q: %w", delID, err)
			}
		}

		// Phase 4: Assign final contiguous observation_seq = 1..N and inferred change for merged legacy messages.
		prevState := ""
		for idx, m := range allMsgs {
			seq := int64(idx + 1)
			curState := deriveGitHubObservedStateFromMetadata(targetKey, m.metadataJSON)
			changeVal := m.change
			if !m.fromCanonical {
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
	}

	return nil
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
