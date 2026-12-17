package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

type sequenceIDGen struct {
	ids []string
	idx int
}

func (g *sequenceIDGen) NextID() string {
	if g.idx < len(g.ids) {
		id := g.ids[g.idx]
		g.idx++
		return id
	}
	g.idx++
	return fmt.Sprintf("fallback-id-%06d", g.idx)
}

func seedActiveGitHubSourceInstance(t *testing.T, st *SQLiteStore, instanceID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           instanceID,
		PluginID:             githubSourcePluginID,
		Kind:                 domain.PluginKindSource,
		DisplayName:          "GitHub Test",
		ArtifactPath:         "/test/github-source.ts",
		ApprovedSHA256:       "sha-test",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.github-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		ConfigJSON:           json.RawMessage(`{"repos":["org/r1"]}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate(%s): %v", instanceID, err)
	}
}

func TestConsolidateLegacyGitHubEntitiesR1aTimelineOrderingDeterministic(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-20 * time.Minute)
	t3 := now.Add(-10 * time.Minute)
	const (
		instID = "inst-r1a"
		repoID = 90101
	)

	t.Run("reverse_fixed_ids_same_batch_shared_received_at", func(t *testing.T) {
		// IDs deliberately sort in REVERSE chronological order: zzz > mmm > aaa!
		// Legacy CommitSourceBatch creates message ID + entity ID pairs per message.
		idGen := &sequenceIDGen{
			ids: []string{
				"zzz-msg-open", "zzz-ent-open",
				"mmm-msg-closed", "mmm-ent-closed",
				"aaa-msg-reopen", "aaa-ent-reopen",
			},
		}
		st, err := Open(ctx, Options{
			DBPath:      filepath.Join(t.TempDir(), "r1a-reverse.sqlite"),
			IDGenerator: idGen,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		seedActiveGitHubSourceInstance(t, st, instID)

		if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
			InstanceID: instID,
			Messages: []domain.MessageCreateInput{
				{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:12:e1:u%d:k0:hashopen0001", repoID, t1.Unix()),
					Kind:        "github.issue",
					Title:       "Issue #12 Open",
					Content:     "open",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":12,"state":"open"}`),
				},
				{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:12:e1:u%d:k0:hashclos0002", repoID, t2.Unix()),
					Kind:        "github.issue",
					Title:       "Issue #12 Closed",
					Content:     "closed",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":12,"state":"closed","state_reason":"not_planned"}`),
				},
				{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:12:e1:u%d:k0:hashreop0003", repoID, t3.Unix()),
					Kind:        "github.issue",
					Title:       "Issue #12 Reopened",
					Content:     "reopened",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":12,"state":"open"}`),
				},
			},
		}); err != nil {
			t.Fatalf("CommitSourceBatch: %v", err)
		}

		if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
			t.Fatalf("ConsolidateLegacyGitHubEntities: %v", err)
		}

		ents, err := st.EntityList(ctx, domain.EntityListInput{SourceKey: ptrString(instID)})
		if err != nil || len(ents.Entities) != 1 {
			t.Fatalf("expected 1 consolidated entity, got %d err=%v", len(ents.Entities), err)
		}
		eg, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
		if err != nil {
			t.Fatalf("EntityGet: %v", err)
		}
		if eg.Entity.ObservedState != "open" || eg.Entity.ObservationSeq != 3 {
			t.Fatalf("unexpected entity state/seq: %+v", eg.Entity)
		}
		if eg.HeadMessage.Title != "Issue #12 Reopened" || eg.HeadMessage.Change != domain.ObservationChangeRevive {
			t.Fatalf("head message mismatch: title=%q change=%q", eg.HeadMessage.Title, eg.HeadMessage.Change)
		}
		if len(eg.Observations) != 3 ||
			eg.Observations[0].Change != domain.ObservationChangeRevive ||
			eg.Observations[1].Change != domain.ObservationChangeTerminal ||
			eg.Observations[2].Change != domain.ObservationChangeCreated {
			t.Fatalf("expected observations desc [revive, terminal, created], got %+v", eg.Observations)
		}
	})

	t.Run("production_random_uuid_20_rounds_zero_inversions", func(t *testing.T) {
		for round := 0; round < 20; round++ {
			st, err := Open(ctx, Options{
				DBPath: filepath.Join(t.TempDir(), fmt.Sprintf("r1a-rand-%02d.sqlite", round)),
			})
			if err != nil {
				t.Fatalf("round %d Open: %v", round, err)
			}
			seedActiveGitHubSourceInstance(t, st, instID)

			// Same batch -> identical received_at; open at t2, closed:not_planned at t3 > t2.
			if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
				InstanceID: instID,
				Messages: []domain.MessageCreateInput{
					{
						SourceID:    instID,
						ExternalID:  fmt.Sprintf("github:%d:issue:12:e1:u%d:k0:hashopen0001", repoID, t2.Unix()),
						Kind:        "github.issue",
						Title:       "Open #12",
						Content:     "open",
						ContentType: domain.ContentTypeMarkdown,
						Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":12,"state":"open"}`),
					},
					{
						SourceID:    instID,
						ExternalID:  fmt.Sprintf("github:%d:issue:12:e1:u%d:k0:hashclos0002", repoID, t3.Unix()),
						Kind:        "github.issue",
						Title:       "Closed #12",
						Content:     "closed",
						ContentType: domain.ContentTypeMarkdown,
						Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":12,"state":"closed","state_reason":"not_planned"}`),
					},
				},
			}); err != nil {
				_ = st.Close()
				t.Fatalf("round %d CommitSourceBatch: %v", round, err)
			}

			if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
				_ = st.Close()
				t.Fatalf("round %d ConsolidateLegacyGitHubEntities: %v", round, err)
			}
			ents, err := st.EntityList(ctx, domain.EntityListInput{SourceKey: ptrString(instID)})
			if err != nil || len(ents.Entities) != 1 {
				_ = st.Close()
				t.Fatalf("round %d expected 1 entity, got %d err=%v", round, len(ents.Entities), err)
			}
			eg, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
			_ = st.Close()
			if err != nil {
				t.Fatalf("round %d EntityGet: %v", round, err)
			}
			if eg.Entity.ObservedState != "closed:not_planned" ||
				eg.HeadMessage.Title != "Closed #12" ||
				eg.HeadMessage.Change != domain.ObservationChangeTerminal {
				t.Fatalf("round %d timeline inverted! state=%q headTitle=%q headChange=%q",
					round, eg.Entity.ObservedState, eg.HeadMessage.Title, eg.HeadMessage.Change)
			}
		}
	})

	t.Run("same_second_k0_k1_k2_with_reverse_ids", func(t *testing.T) {
		idGen := &sequenceIDGen{
			ids: []string{
				"zzz-k0-msg", "zzz-k0-ent",
				"mmm-k1-msg", "mmm-k1-ent",
				"aaa-k2-msg", "aaa-k2-ent",
			},
		}
		st, err := Open(ctx, Options{
			DBPath:      filepath.Join(t.TempDir(), "r1a-samesec.sqlite"),
			IDGenerator: idGen,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		seedActiveGitHubSourceInstance(t, st, instID)

		if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
			InstanceID: instID,
			Messages: []domain.MessageCreateInput{
				{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:77:e1:u%d:k0:h00000000000", repoID, t2.Unix()),
					Kind:        "github.issue",
					Title:       "SameSec k0 Open",
					Content:     "k0",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":77,"state":"open"}`),
				},
				{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:77:e1:u%d:k1:h11111111111", repoID, t2.Unix()),
					Kind:        "github.issue",
					Title:       "SameSec k1 Closed",
					Content:     "k1",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":77,"state":"closed","state_reason":"completed"}`),
				},
				{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:77:e1:u%d:k2:h22222222222", repoID, t2.Unix()),
					Kind:        "github.issue",
					Title:       "SameSec k2 Reopened",
					Content:     "k2",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":77,"state":"open"}`),
				},
			},
		}); err != nil {
			t.Fatalf("CommitSourceBatch: %v", err)
		}

		if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
			t.Fatalf("ConsolidateLegacyGitHubEntities: %v", err)
		}
		ents, _ := st.EntityList(ctx, domain.EntityListInput{SourceKey: ptrString(instID)})
		eg, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
		if err != nil {
			t.Fatalf("EntityGet: %v", err)
		}
		if eg.Entity.ObservedState != "open" || eg.HeadMessage.Title != "SameSec k2 Reopened" || eg.HeadMessage.Change != domain.ObservationChangeRevive {
			t.Fatalf("same-second k0/k1/k2 order failed: state=%q title=%q change=%q",
				eg.Entity.ObservedState, eg.HeadMessage.Title, eg.HeadMessage.Change)
		}
	})

	t.Run("canonical_plus_b1_msg_mixed_merge_reverse_ids", func(t *testing.T) {
		idGen := &sequenceIDGen{
			ids: []string{
				"zzz-canon-ent", "zzz-canon-msg",
				"mmm-b1-closed-msg", "mmm-b1-closed-ent",
				"aaa-b1-reopen-msg", "aaa-b1-reopen-ent",
			},
		}
		st, err := Open(ctx, Options{
			DBPath:      filepath.Join(t.TempDir(), "r1a-mixed.sqlite"),
			IDGenerator: idGen,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		seedActiveGitHubSourceInstance(t, st, instID)

		// Existing canonical entity at t1 (open).
		if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     instID,
			EntityKey:     fmt.Sprintf("github:%d:issue:10", repoID),
			ObservedState: "open",
			ObservedHash:  "hash0001",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:hash0001", repoID, t1.Unix()),
				Change:      domain.ObservationChangeCreated,
				Kind:        "github.issue",
				Title:       "Canon #10 Open",
				Content:     "open",
				ContentType: domain.ContentTypeMarkdown,
				Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":10,"state":"open"}`),
			},
		}); err != nil {
			t.Fatalf("seed canonical #10: %v", err)
		}

		// B1 legacy batch appends close (t2) and reopen (t3) with reverse IDs.
		if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
			InstanceID: instID,
			Messages: []domain.MessageCreateInput{
				{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:hash0002", repoID, t2.Unix()),
					Kind:        "github.issue",
					Title:       "B1 #10 Closed",
					Content:     "closed",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":10,"state":"closed","state_reason":"completed"}`),
				},
				{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:hash0003", repoID, t3.Unix()),
					Kind:        "github.issue",
					Title:       "B1 #10 Reopened",
					Content:     "reopened",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":90101,"stream":"issues","number":10,"state":"open"}`),
				},
			},
		}); err != nil {
			t.Fatalf("CommitSourceBatch B1 mixed: %v", err)
		}

		if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
			t.Fatalf("ConsolidateLegacyGitHubEntities: %v", err)
		}
		ents, err := st.EntityList(ctx, domain.EntityListInput{SourceKey: ptrString(instID)})
		if err != nil || len(ents.Entities) != 1 {
			t.Fatalf("expected 1 merged entity, got %d err=%v", len(ents.Entities), err)
		}
		eg, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
		if err != nil {
			t.Fatalf("EntityGet: %v", err)
		}
		if eg.Entity.ObservedState != "open" || eg.Entity.ObservationSeq != 3 ||
			eg.HeadMessage.Title != "B1 #10 Reopened" || eg.HeadMessage.Change != domain.ObservationChangeRevive {
			t.Fatalf("mixed canonical+B1 merge mismatch: state=%q seq=%d title=%q change=%q",
				eg.Entity.ObservedState, eg.Entity.ObservationSeq, eg.HeadMessage.Title, eg.HeadMessage.Change)
		}
	})
}

func TestConsolidateLegacyGitHubEntitiesR1bAntiRegressionGuardAndIdempotency(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-15 * time.Minute)
	t3 := now.Add(-5 * time.Minute)
	const (
		instID = "inst-r1b-guard"
		repoID = 90201
	)

	dbPath := filepath.Join(t.TempDir(), "r1b-guard.sqlite")
	st, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	seedActiveGitHubSourceInstance(t, st, instID)

	// Entity #20 already has a newer host-generated __obs__: observation at t3 (open),
	// while Entity #21 has an older legacy observation at t1 (open) and a newer silent close at t2 in v1 checkpoint.
	expRev0 := int64(0)
	if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:       instID,
		ExpectedRevision: &expRev0,
		Items: []domain.SourceBatchItem{
			{
				EntityEntry: &domain.EntityBatchEntry{
					EntityKey:     fmt.Sprintf("github:%d:issue:20", repoID),
					ObservedState: "open",
					ObservedHash:  "fresh-hash-t3",
					Emit: &domain.EntityObserveEmit{
						Change:      domain.ObservationChangeCreated,
						Kind:        "github.issue",
						Title:       "Newer Issue #20",
						Content:     "open at t3",
						ContentType: domain.ContentTypeMarkdown,
						OccurredAt:  ptrString(t3.Format(time.RFC3339)),
						Metadata:    json.RawMessage(`{"repo_id":90201,"stream":"issues","number":20,"state":"open"}`),
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("seed #20 via host __obs__: %v", err)
	}
	entsSeed, _ := st.EntityList(ctx, domain.EntityListInput{SourceKey: ptrString(instID)})
	if len(entsSeed.Entities) != 1 {
		t.Fatalf("expected 1 seeded entity #20, got %d", len(entsSeed.Entities))
	}
	ent20ID := entsSeed.Entities[0].ID
	ent21, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     instID,
		EntityKey:     fmt.Sprintf("github:%d:issue:21", repoID),
		ObservedState: "open",
		ObservedHash:  "old-hash-t1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  fmt.Sprintf("github:%d:issue:21:e1:u%d:k0:old-hash-t1", repoID, t1.Unix()),
			Change:      domain.ObservationChangeCreated,
			Kind:        "github.issue",
			Title:       "Silent Closed Issue #21",
			Content:     "open at t1",
			ContentType: domain.ContentTypeMarkdown,
			OccurredAt:  ptrString(t1.Format(time.RFC3339)),
			Metadata:    json.RawMessage(`{"repo_id":90201,"stream":"issues","number":21,"state":"open"}`),
		},
	})
	if err != nil {
		t.Fatalf("seed #21: %v", err)
	}

	// Seed legacy v1 checkpoint with:
	// - #20 stale closed snapshot at t2 (< t3!) -> MUST NOT overwrite #20!
	// - #21 newer silent close snapshot at t2 (> t1!) -> MUST update #21 to closed!
	cpV1, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"repos": map[string]any{
			"org/r1": map[string]any{
				"repo_id":   repoID,
				"full_name": "org/r1",
				"issues": map[string]any{
					"watermark": t2.Format(time.RFC3339),
					"items": map[string]any{
						"20": map[string]any{"h": "stale-closed-t2", "t": t2.UnixMilli(), "c": true, "ls": "c", "u": t2.Unix(), "k": 0},
						"21": map[string]any{"h": "silent-closed-t2", "t": t2.UnixMilli(), "c": true, "ls": "c", "u": t2.Unix(), "k": 0},
					},
				},
				"pulls":    map[string]any{"items": map[string]any{}},
				"releases": map[string]any{"items": map[string]any{}},
			},
		},
	})
	if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:     instID,
		CheckpointJSON: cpV1,
		HasCheckpoint:  true,
	}); err != nil {
		t.Fatalf("seed v1 checkpoint: %v", err)
	}

	// First consolidation (ZERO msg:% rows in DB!).
	if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
		t.Fatalf("ConsolidateLegacyGitHubEntities #1: %v", err)
	}

	got20, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ent20ID})
	if err != nil {
		t.Fatalf("EntityGet #20: %v", err)
	}
	if got20.Entity.ObservedState != "open" || got20.Entity.ObservedHash != "fresh-hash-t3" {
		t.Fatalf("anti-regression guard failed: stale v1 checkpoint overwrote newer #20: %+v", got20.Entity)
	}

	got21, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ent21.Entity.ID})
	if err != nil {
		t.Fatalf("EntityGet #21: %v", err)
	}
	if got21.Entity.ObservedState != "closed" || got21.Entity.ObservedHash != "silent-closed-t2" || got21.Entity.ObservationSeq != 1 {
		t.Fatalf("newer silent close snapshot failed to apply to #21: %+v", got21.Entity)
	}

	// Second consolidation MUST be strictly idempotent (zero field changes, same updated_at).
	if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
		t.Fatalf("ConsolidateLegacyGitHubEntities #2: %v", err)
	}
	got21Again, _ := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ent21.Entity.ID})
	if got21Again.Entity.UpdatedAt != got21.Entity.UpdatedAt || got21Again.Entity.ObservedState != "closed" {
		t.Fatalf("repeat consolidation was not idempotent: before=%+v after=%+v", got21.Entity, got21Again.Entity)
	}

	// Verify store.Open fast read probe ALSO detects legacy v1 checkpoints with ZERO msg:% rows!
	ent22, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     instID,
		EntityKey:     fmt.Sprintf("github:%d:issue:22", repoID),
		ObservedState: "open",
		ObservedHash:  "old-hash-22",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  fmt.Sprintf("github:%d:issue:22:e1:u%d:k0:old-hash-22", repoID, t1.Unix()),
			Change:      domain.ObservationChangeCreated,
			Kind:        "github.issue",
			Title:       "Open-Hook Silent Close #22",
			Content:     "open at t1",
			ContentType: domain.ContentTypeMarkdown,
			OccurredAt:  ptrString(t1.Format(time.RFC3339)),
			Metadata:    json.RawMessage(`{"repo_id":90201,"stream":"issues","number":22,"state":"open"}`),
		},
	})
	if err != nil {
		t.Fatalf("seed #22: %v", err)
	}
	cpV1With22, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"repos": map[string]any{
			"org/r1": map[string]any{
				"repo_id":   repoID,
				"full_name": "org/r1",
				"issues": map[string]any{
					"watermark": t2.Format(time.RFC3339),
					"items": map[string]any{
						"22": map[string]any{"h": "silent-closed-22", "t": t2.UnixMilli(), "c": true, "ls": "cn", "u": t2.Unix(), "k": 0},
					},
				},
				"pulls":    map[string]any{"items": map[string]any{}},
				"releases": map[string]any{"items": map[string]any{}},
			},
		},
	})
	if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID:     instID,
		CheckpointJSON: cpV1With22,
		HasCheckpoint:  true,
	}); err != nil {
		t.Fatalf("seed v1 checkpoint for #22: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close before store.Open check: %v", err)
	}
	stReopen, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open reopen: %v", err)
	}
	defer func() { _ = stReopen.Close() }()
	got22, err := stReopen.EntityGet(ctx, domain.EntityGetInput{EntityID: ent22.Entity.ID})
	if err != nil {
		t.Fatalf("EntityGet #22 after store.Open: %v", err)
	}
	if got22.Entity.ObservedState != "closed:not_planned" || got22.Entity.ObservedHash != "silent-closed-22" {
		t.Fatalf("store.Open failed to absorb v1 checkpoint silent close with zero msg: rows: %+v", got22.Entity)
	}
}

func TestConsolidateLegacyGitHubEntitiesR1cBumpsTriageRevisionInvalidatingStaleCAS(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-10 * time.Minute)
	const (
		instID = "inst-r1c"
		repoID = 90301
	)

	// Controlled clock so canonical triage happens at t1 and B1 triage happens strictly later at t2.
	clk := &mutableClock{now: t1}
	st, err := Open(ctx, Options{
		DBPath: filepath.Join(t.TempDir(), "r1c-cas.sqlite"),
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	seedActiveGitHubSourceInstance(t, st, instID)

	// 1. Canonical entity #10 triaged TWICE by human at t1 -> archived, triage_revision == 2!
	canonOut, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     instID,
		EntityKey:     fmt.Sprintf("github:%d:issue:10", repoID),
		ObservedState: "open",
		ObservedHash:  "h10-open",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:h10-open", repoID, t1.Unix()),
			Change:      domain.ObservationChangeCreated,
			Kind:        "github.issue",
			Title:       "Issue #10",
			Content:     "v1",
			ContentType: domain.ContentTypeMarkdown,
			Metadata:    json.RawMessage(`{"repo_id":90301,"stream":"issues","number":10,"state":"open"}`),
		},
	})
	if err != nil {
		t.Fatalf("seed canonical #10: %v", err)
	}
	tr1, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         canonOut.Entity.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("first note"),
	})
	if err != nil {
		t.Fatalf("EntityTriage #1: %v", err)
	}
	tr2, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         canonOut.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: tr1.TriageRevision,
		Summary:          domain.Set("older archived note"),
		Labels:           domain.Set([]string{"old-label"}),
	})
	if err != nil || tr2.TriageRevision != 2 {
		t.Fatalf("EntityTriage #2 expected rev=2, got rev=%d err=%v", tr2.TriageRevision, err)
	}

	// 2. Advance clock to t2; B1 legacy CommitSourceBatch creates a msg:<id> entity for #10,
	//    and human triages that B1 entity ONCE -> triaged, "newer b1 human summary", triage_revision == 1!
	clk.now = t2
	if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
		InstanceID: instID,
		Messages: []domain.MessageCreateInput{
			{
				SourceID:    instID,
				ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:h10-closed", repoID, t2.Unix()),
				Kind:        "github.issue",
				Title:       "Issue #10 Closed",
				Content:     "v2",
				ContentType: domain.ContentTypeMarkdown,
				Metadata:    json.RawMessage(`{"repo_id":90301,"stream":"issues","number":10,"state":"closed","state_reason":"completed"}`),
			},
		},
	}); err != nil {
		t.Fatalf("CommitSourceBatch B1 #10: %v", err)
	}

	entsPre, _ := st.EntityList(ctx, domain.EntityListInput{SourceKey: ptrString(instID)})
	var b1EntID string
	for _, e := range entsPre.Entities {
		if e.ID != canonOut.Entity.ID {
			b1EntID = e.ID
		}
	}
	if b1EntID == "" {
		t.Fatalf("expected B1 msg: entity for #10")
	}
	b1Tr, err := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         b1EntID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("newer b1 human summary"),
		Labels:           domain.Set([]string{"new-label"}),
	})
	if err != nil || b1Tr.TriageRevision != 1 {
		t.Fatalf("B1 EntityTriage expected rev=1, got rev=%d err=%v", b1Tr.TriageRevision, err)
	}

	// 3. Consolidate: B1 entity (triaged, rev=1, t2) beats canonical (archived, rev=2, t1) ->
	//    triage_revision MUST bump to max(2,1) + 1 = 3 so stale ExpectedRevision=2 fails CAS!
	if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
		t.Fatalf("ConsolidateLegacyGitHubEntities: %v", err)
	}
	merged, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: canonOut.Entity.ID})
	if err != nil {
		t.Fatalf("EntityGet merged: %v", err)
	}
	if merged.Entity.TriageStatus != domain.TriageStatusTriaged ||
		merged.Entity.Summary == nil || *merged.Entity.Summary != "newer b1 human summary" ||
		merged.Entity.TriageRevision != 3 {
		t.Fatalf("expected merged entity triaged with rev=3 and newer summary, got %+v", merged.Entity)
	}

	// 4. Stale pre-consolidation CAS (ExpectedRevision=2) MUST fail with triage_conflict (CurrentEntity.TriageRevision=3)!
	_, staleErr := st.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         canonOut.Entity.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 2,
		Summary:          domain.Set("stale overwrite attempt"),
	})
	var domErr *domain.Error
	if !errors.As(staleErr, &domErr) || domErr.Code != domain.ErrCodeTriageConflict ||
		domErr.CurrentEntity == nil || domErr.CurrentEntity.TriageRevision != 3 {
		t.Fatalf("expected triage_conflict with CurrentEntity.TriageRevision=3 for stale ExpectedRevision=2, got %v (domErr=%+v)", staleErr, domErr)
	}
	afterStale, _ := st.EntityGet(ctx, domain.EntityGetInput{EntityID: canonOut.Entity.ID})
	if afterStale.Entity.Summary == nil || *afterStale.Entity.Summary != "newer b1 human summary" || afterStale.Entity.TriageRevision != 3 {
		t.Fatalf("stale CAS corrupted newer human summary or revision: %+v", afterStale.Entity)
	}

	// 5. Repeating ConsolidateLegacyGitHubEntities MUST keep triage_revision == 3 (no spurious bump).
	if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
		t.Fatalf("second ConsolidateLegacyGitHubEntities: %v", err)
	}
	afterRepeat, _ := st.EntityGet(ctx, domain.EntityGetInput{EntityID: canonOut.Entity.ID})
	if afterRepeat.Entity.TriageRevision != 3 {
		t.Fatalf("repeat consolidation spuriously bumped triage_revision to %d", afterRepeat.Entity.TriageRevision)
	}
}

type mutableClock struct {
	now time.Time
}

func (c *mutableClock) Now() time.Time { return c.now }

func ptrString(s string) *string { return &s }

func TestConsolidateLegacyGitHubEntitiesR1b1SilentObservedGuardAndAutoCleanup(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-15 * time.Minute)
	t3 := now.Add(-5 * time.Minute)
	const (
		instID = "inst-r1b1"
		repoID = 90401
	)
	entityKey10 := fmt.Sprintf("github:%d:issue:10", repoID)
	guardSettingKey := legacyGitHubObsGuardKey(instID)

	assertGuardRow := func(t *testing.T, st *SQLiteStore, wantExists bool) {
		t.Helper()
		var val string
		err := st.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, guardSettingKey).Scan(&val)
		if wantExists {
			if err != nil {
				t.Fatalf("expected app_settings guard %q to exist, got err=%v", guardSettingKey, err)
			}
		} else {
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("expected app_settings guard %q to be deleted (sql.ErrNoRows), got val=%q err=%v", guardSettingKey, val, err)
			}
		}
	}

	makeV1ClosedCP := func(ts time.Time, hash string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{
			"schema_version": 1,
			"repos": map[string]any{
				"org/r1": map[string]any{
					"repo_id":   repoID,
					"full_name": "org/r1",
					"issues": map[string]any{
						"watermark": ts.Format(time.RFC3339),
						"items": map[string]any{
							"10": map[string]any{"h": hash, "t": ts.UnixMilli(), "c": true, "ls": "c", "u": ts.Unix(), "k": 0},
						},
					},
					"pulls":    map[string]any{"items": map[string]any{}},
					"releases": map[string]any{"items": map[string]any{}},
				},
			},
		})
		return b
	}

	t.Run("silent_observed_batch_omitting_checkpoint_not_overwritten_and_cleaned_on_v2", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "r1b1-silent-batch.sqlite")
		st, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		seedActiveGitHubSourceInstance(t, st, instID)

		// t1: Canonical entity #10 created as open.
		created, err := st.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     instID,
			EntityKey:     entityKey10,
			ObservedState: "open",
			ObservedHash:  "hash-open-t1",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:hash-open-t1", repoID, t1.Unix()),
				Change:      domain.ObservationChangeCreated,
				Kind:        "github.issue",
				Title:       "Issue #10",
				Content:     "open at t1",
				ContentType: domain.ContentTypeMarkdown,
				OccurredAt:  ptrString(t1.Format(time.RFC3339)),
				Metadata:    json.RawMessage(`{"repo_id":90401,"stream":"issues","number":10,"state":"open"}`),
			},
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("seed #10: %v", err)
		}

		// t2: Save legacy v1 checkpoint closing snapshot (ls="c", u=t2).
		cpOut, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
			InstanceID:     instID,
			CheckpointJSON: makeV1ClosedCP(t2, "hash-closed-t2"),
			HasCheckpoint:  true,
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("seed v1 checkpoint: %v", err)
		}

		// t3: Submit silent observed update via CommitSourceBatch OMITTING checkpoint (HasCheckpoint=false).
		expRev := cpOut.Revision
		silentOut, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
			InstanceID:       instID,
			ExpectedRevision: &expRev,
			HasCheckpoint:    false,
			Items: []domain.SourceBatchItem{
				{
					EntityEntry: &domain.EntityBatchEntry{
						EntityKey:     entityKey10,
						ObservedState: "open",
						ObservedHash:  "fresh-meta-t3",
					},
				},
			},
		})
		if err != nil || silentOut.ObservedUpdatedCount != 1 {
			_ = st.Close()
			t.Fatalf("silent CommitSourceBatch failed: out=%+v err=%v", silentOut, err)
		}
		assertGuardRow(t, st, true)

		// Repeating consolidation MUST NOT overwrite {open, fresh-meta-t3}.
		if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
			_ = st.Close()
			t.Fatalf("ConsolidateLegacyGitHubEntities: %v", err)
		}
		got, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: created.Entity.ID})
		if err != nil {
			_ = st.Close()
			t.Fatalf("EntityGet after consolidate: %v", err)
		}
		if got.Entity.ObservedState != "open" || got.Entity.ObservedHash != "fresh-meta-t3" || got.Entity.ObservationSeq != 1 {
			_ = st.Close()
			t.Fatalf("legacy v1 checkpoint overwrote newer silent observed update: %+v", got.Entity)
		}

		// Reopening via store.Open MUST also preserve {open, fresh-meta-t3}.
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		stReopen, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("reopen store.Open: %v", err)
		}
		defer func() { _ = stReopen.Close() }()

		gotReopen, err := stReopen.EntityGet(ctx, domain.EntityGetInput{EntityID: created.Entity.ID})
		if err != nil {
			t.Fatalf("EntityGet after reopen: %v", err)
		}
		if gotReopen.Entity.ObservedState != "open" || gotReopen.Entity.ObservedHash != "fresh-meta-t3" {
			t.Fatalf("store.Open overwrote newer silent observed update: %+v", gotReopen.Entity)
		}
		assertGuardRow(t, stReopen, true)

		// Persisting a clean schema_version=2 checkpoint MUST automatically delete the guard key!
		cleanV2CP, _ := json.Marshal(map[string]any{
			"schema_version": 2,
			"repos": map[string]any{
				"org/r1": map[string]any{
					"repo_id":   repoID,
					"full_name": "org/r1",
					"issues":    map[string]any{"watermark": t3.Format(time.RFC3339)},
					"pulls":     map[string]any{},
					"releases":  map[string]any{},
				},
			},
		})
		expRev2 := silentOut.Revision
		if _, err := stReopen.CommitSourceBatch(ctx, CommitSourceBatchInput{
			InstanceID:       instID,
			ExpectedRevision: &expRev2,
			CheckpointJSON:   cleanV2CP,
			HasCheckpoint:    true,
		}); err != nil {
			t.Fatalf("persist clean v2 checkpoint: %v", err)
		}
		assertGuardRow(t, stReopen, false)
	})

	t.Run("absorb_old_v1_then_silent_revert_never_replays_on_reopen", func(t *testing.T) {
		for _, viaDirectEntityObserve := range []bool{false, true} {
			t.Run(fmt.Sprintf("direct_entity_observe_%v", viaDirectEntityObserve), func(t *testing.T) {
				dbPath := filepath.Join(t.TempDir(), "r1b1-replay.sqlite")
				st, err := Open(ctx, Options{DBPath: dbPath})
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				seedActiveGitHubSourceInstance(t, st, instID)

				created, err := st.EntityObserve(ctx, domain.EntityObserveInput{
					SourceKey:     instID,
					EntityKey:     entityKey10,
					ObservedState: "open",
					ObservedHash:  "hash-open-t1",
					Emit: &domain.EntityObserveEmit{
						ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:hash-open-t1", repoID, t1.Unix()),
						Change:      domain.ObservationChangeCreated,
						Kind:        "github.issue",
						Title:       "Issue #10",
						Content:     "open at t1",
						ContentType: domain.ContentTypeMarkdown,
						OccurredAt:  ptrString(t1.Format(time.RFC3339)),
						Metadata:    json.RawMessage(`{"repo_id":90401,"stream":"issues","number":10,"state":"open"}`),
					},
				})
				if err != nil {
					_ = st.Close()
					t.Fatalf("seed #10: %v", err)
				}

				cpOut, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
					InstanceID:     instID,
					CheckpointJSON: makeV1ClosedCP(t2, "hash-closed-t2"),
					HasCheckpoint:  true,
				})
				if err != nil {
					_ = st.Close()
					t.Fatalf("seed v1 checkpoint: %v", err)
				}

				// Step 1: Absorb legacy v1 checkpoint -> entity becomes closed and records guard at cpRev.
				if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
					_ = st.Close()
					t.Fatalf("ConsolidateLegacyGitHubEntities: %v", err)
				}
				afterAbsorb, _ := st.EntityGet(ctx, domain.EntityGetInput{EntityID: created.Entity.ID})
				if afterAbsorb.Entity.ObservedState != "closed" {
					_ = st.Close()
					t.Fatalf("expected #10 absorbed to closed, got %+v", afterAbsorb.Entity)
				}
				assertGuardRow(t, st, true)

				// Step 2: Subsequent silent observed update reverts #10 back to open while legacy v1 checkpoint remains.
				if viaDirectEntityObserve {
					if _, err := st.EntityObserve(ctx, domain.EntityObserveInput{
						SourceKey:     instID,
						EntityKey:     entityKey10,
						ObservedState: "open",
						ObservedHash:  "reverted-open-t3",
					}); err != nil {
						_ = st.Close()
						t.Fatalf("direct silent EntityObserve: %v", err)
					}
				} else {
					expRev := cpOut.Revision
					if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
						InstanceID:       instID,
						ExpectedRevision: &expRev,
						HasCheckpoint:    false,
						Items: []domain.SourceBatchItem{{
							EntityEntry: &domain.EntityBatchEntry{
								EntityKey:     entityKey10,
								ObservedState: "open",
								ObservedHash:  "reverted-open-t3",
							},
						}},
					}); err != nil {
						_ = st.Close()
						t.Fatalf("batch silent observed revert: %v", err)
					}
				}

				// Step 3: Reopen DB via store.Open -> legacy v1 checkpoint MUST NOT replay closed!
				if err := st.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				stReopen, err := Open(ctx, Options{DBPath: dbPath})
				if err != nil {
					t.Fatalf("reopen store.Open: %v", err)
				}
				defer func() { _ = stReopen.Close() }()

				got, err := stReopen.EntityGet(ctx, domain.EntityGetInput{EntityID: created.Entity.ID})
				if err != nil {
					t.Fatalf("EntityGet after reopen: %v", err)
				}
				if got.Entity.ObservedState != "open" || got.Entity.ObservedHash != "reverted-open-t3" {
					t.Fatalf("old v1 checkpoint replayed after silent revert: %+v", got.Entity)
				}
			})
		}
	})

	t.Run("human_triage_does_not_block_b1_silent_close_absorption", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "r1b1-human-triage.sqlite")
		st, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		seedActiveGitHubSourceInstance(t, st, instID)

		created, err := st.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     instID,
			EntityKey:     entityKey10,
			ObservedState: "open",
			ObservedHash:  "hash-open-t1",
			Emit: &domain.EntityObserveEmit{
				ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:hash-open-t1", repoID, t1.Unix()),
				Change:      domain.ObservationChangeCreated,
				Kind:        "github.issue",
				Title:       "Issue #10",
				Content:     "open at t1",
				ContentType: domain.ContentTypeMarkdown,
				OccurredAt:  ptrString(t1.Format(time.RFC3339)),
				Metadata:    json.RawMessage(`{"repo_id":90401,"stream":"issues","number":10,"state":"open"}`),
			},
		})
		if err != nil {
			t.Fatalf("seed #10: %v", err)
		}

		// B1 silent close saved into legacy v1 checkpoint.
		if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
			InstanceID:     instID,
			CheckpointJSON: makeV1ClosedCP(t2, "hash-closed-t2"),
			HasCheckpoint:  true,
		}); err != nil {
			t.Fatalf("seed v1 checkpoint: %v", err)
		}

		// Human edits summary via EntityTriage AFTER B1 silent close — MUST NOT write observation guard!
		if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
			EntityID:         created.Entity.ID,
			TriageStatus:     domain.TriageStatusArchived,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			Summary:          domain.Set("human note edited after B1 silent close"),
		}); err != nil {
			t.Fatalf("EntityTriage: %v", err)
		}
		assertGuardRow(t, st, false)

		// Upgrade consolidation MUST still absorb B1 silent close while keeping human summary & triage!
		if err := st.ConsolidateLegacyGitHubEntities(ctx, instID); err != nil {
			t.Fatalf("ConsolidateLegacyGitHubEntities: %v", err)
		}
		got, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: created.Entity.ID})
		if err != nil {
			t.Fatalf("EntityGet: %v", err)
		}
		if got.Entity.ObservedState != "closed" || got.Entity.ObservedHash != "hash-closed-t2" {
			t.Fatalf("human triage wrongly blocked B1 silent close absorption: %+v", got.Entity)
		}
		if got.Entity.TriageStatus != domain.TriageStatusArchived || got.Entity.Summary == nil || *got.Entity.Summary != "human note edited after B1 silent close" {
			t.Fatalf("human triage metadata lost during absorption: %+v", got.Entity)
		}
	})
}

func TestConsolidateLegacyGitHubEntitiesR1b2TimestampUnitSeparationAndConservativeGuard(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t2 := now.Add(-20 * time.Minute)
	t3 := t2.Add(10 * time.Minute)
	const (
		instID = "inst-r1b2"
		repoID = 90501
	)
	entityKey10 := fmt.Sprintf("github:%d:issue:10", repoID)

	cases := []struct {
		name string
		item map[string]any
	}{
		{
			name: "explicit_u_unix_seconds",
			item: map[string]any{"h": "stale-closed-u", "t": t2.UnixMilli(), "c": true, "ls": "c", "u": t2.Unix(), "k": 0},
		},
		{
			name: "missing_u_with_ms_t_only",
			item: map[string]any{"h": "stale-closed-no-u", "t": t2.UnixMilli(), "c": true, "ls": "c"},
		},
		{
			name: "zero_u_with_ms_t",
			item: map[string]any{"h": "stale-closed-zero-u", "t": t2.UnixMilli(), "c": true, "ls": "c", "u": 0},
		},
		{
			name: "millisecond_u_normalized_to_seconds",
			item: map[string]any{"h": "stale-closed-ms-u", "t": t2.UnixMilli(), "c": true, "ls": "c", "u": t2.UnixMilli()},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), tc.name+".sqlite")
			clk := &mutableClock{now: t2}
			st, err := Open(ctx, Options{DBPath: dbPath, Clock: clk})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			seedActiveGitHubSourceInstance(t, st, instID)

			// Seed stale legacy v1 checkpoint at t2.
			cpV1, _ := json.Marshal(map[string]any{
				"schema_version": 1,
				"repos": map[string]any{
					"org/r1": map[string]any{
						"repo_id":   repoID,
						"full_name": "org/r1",
						"issues": map[string]any{
							"watermark": t2.Format(time.RFC3339),
							"items": map[string]any{
								"10": tc.item,
							},
						},
						"pulls":    map[string]any{"items": map[string]any{}},
						"releases": map[string]any{"items": map[string]any{}},
					},
				},
			})
			if _, err := st.CommitSourceBatch(ctx, CommitSourceBatchInput{
				InstanceID:     instID,
				CheckpointJSON: cpV1,
				HasCheckpoint:  true,
			}); err != nil {
				_ = st.Close()
				t.Fatalf("seed stale v1 checkpoint: %v", err)
			}

			// Advance clock 10 minutes to t3 and create a newer host observation (legacy-style external_id
			// AND clear any obs_guard row so this test specifically exercises R1-b-2 timestamp comparison!).
			clk.now = t3
			created, err := st.EntityObserve(ctx, domain.EntityObserveInput{
				SourceKey:     instID,
				EntityKey:     entityKey10,
				ObservedState: "open",
				ObservedHash:  "newer-open-t3",
				Emit: &domain.EntityObserveEmit{
					ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:newer-open-t3", repoID, t3.Unix()),
					Change:      domain.ObservationChangeCreated,
					Kind:        "github.issue",
					Title:       "Newer Issue #10 at t3",
					Content:     "open at t3",
					ContentType: domain.ContentTypeMarkdown,
					OccurredAt:  ptrString(t3.Format(time.RFC3339)),
					Metadata:    json.RawMessage(`{"repo_id":90501,"stream":"issues","number":10,"state":"open"}`),
				},
			})
			if err != nil {
				_ = st.Close()
				t.Fatalf("seed newer #10 at t3: %v", err)
			}

			// Deliberately remove the R1-b-1 guard key so reopen exercises R1-b-2 timestamp separation directly!
			if _, err := st.db.ExecContext(ctx, `DELETE FROM app_settings WHERE key = ?`, legacyGitHubObsGuardKey(instID)); err != nil {
				_ = st.Close()
				t.Fatalf("clear obs guard: %v", err)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			// Reopen DB via store.Open -> MUST preserve newer open (t3) and NEVER regress to stale closed (t2)!
			stReopen, err := Open(ctx, Options{DBPath: dbPath})
			if err != nil {
				t.Fatalf("reopen store.Open: %v", err)
			}
			defer func() { _ = stReopen.Close() }()

			got, err := stReopen.EntityGet(ctx, domain.EntityGetInput{EntityID: created.Entity.ID})
			if err != nil {
				t.Fatalf("EntityGet after reopen: %v", err)
			}
			if got.Entity.ObservedState != "open" || got.Entity.ObservedHash != "newer-open-t3" || got.Entity.ObservationSeq != 1 {
				t.Fatalf("R1-b-2 failed (%s): stale closed v1 checkpoint overwrote 10m-newer open entity: %+v", tc.name, got.Entity)
			}
		})
	}
}
