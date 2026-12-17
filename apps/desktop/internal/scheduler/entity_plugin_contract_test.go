package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func installInlineSourcePlugin(
	t *testing.T,
	h *testHarness,
	pluginID string,
	displayName string,
	bodyJS string,
	cfg map[string]any,
) domain.PluginInstance {
	t.Helper()
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "` + pluginID + `",
  "name": "` + displayName + `",
  "version": "1.0.0",
  "role": "source",
  "entry": "source.js",
  "entry_lang": "js",
  "exports": ["sync", "testConnection"],
  "permissions": {
    "network": { "hosts": [] }
  },
  "limits": {
    "run_timeout_ms": 15000
  }
}
*/
` + bodyJS

	dir := t.TempDir()
	artPath := filepath.Join(dir, "source.js")
	if err := os.WriteFile(artPath, []byte(src), 0o600); err != nil {
		t.Fatalf("write inline source plugin: %v", err)
	}
	preview, err := h.mgr.PreviewArtifact(artPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(%s): %v", pluginID, err)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	inst, err := h.mgr.InstallPlugin(context.Background(), InstallPluginInput{
		DisplayName:            displayName,
		ArtifactPath:           artPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 cfg,
		Paused:                 true,
	})
	if err != nil {
		t.Fatalf("InstallPlugin(%s): %v", pluginID, err)
	}
	return inst
}

func TestHostEntitiesLookupCrossSourceIsolationAndUnboundRejection(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, nil)

	srcCode := `
export async function sync(input) {
  const rev = typeof input.revision === "number" ? input.revision : 0;
  const mode = host.kv.get("mode") || "write";
  if (mode === "write") {
    const res = host.commitBatch([{
      entity_key: "shared:item:1",
      observed: { state: host.kv.get("state") || "open", hash: host.kv.get("hash") || "h-a" },
      expect: { exists: false },
      emit: {
        change: "created",
        kind: "test_item",
        title: "Item 1",
        content: "Secret body content",
        content_type: "text/plain"
      }
    }], { step: 1 }, rev);
    return { committed: res.committed, deduplicated: res.deduplicated, observed_updated: res.observed_updated };
  }
  const snap = host.entities.lookup(["shared:item:1", "only-b:item:2"]);
  host.kv.set("lookup_result", JSON.stringify(snap));
  return { committed: 0, deduplicated: 0 };
}
export async function testConnection() {
  return { ok: typeof host.entities === "undefined" };
}
`

	instA := installInlineSourcePlugin(t, h, "postperch.iso-a", "Iso A", srcCode, nil)
	instB := installInlineSourcePlugin(t, h, "postperch.iso-b", "Iso B", srcCode, nil)

	// Instance A writes shared:item:1 (state="open-a", hash="hash-a").
	_ = h.store.PluginKVSet(ctx, instA.InstanceID, "mode", "write")
	_ = h.store.PluginKVSet(ctx, instA.InstanceID, "state", "open-a")
	_ = h.store.PluginKVSet(ctx, instA.InstanceID, "hash", "hash-a")
	if _, err := h.mgr.SyncNow(ctx, instA.InstanceID); err != nil {
		t.Fatalf("SyncNow(A write): %v", err)
	}

	// Instance B writes shared:item:1 (state="open-b", hash="hash-b") AND only-b:item:2 directly.
	_ = h.store.PluginKVSet(ctx, instB.InstanceID, "mode", "write")
	_ = h.store.PluginKVSet(ctx, instB.InstanceID, "state", "open-b")
	_ = h.store.PluginKVSet(ctx, instB.InstanceID, "hash", "hash-b")
	if _, err := h.mgr.SyncNow(ctx, instB.InstanceID); err != nil {
		t.Fatalf("SyncNow(B write): %v", err)
	}
	if _, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     instB.InstanceID,
		EntityKey:     "only-b:item:2",
		ObservedState: "open",
		ObservedHash:  "hb2",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "b-only-ext-2",
			Change:      domain.ObservationChangeCreated,
			Kind:        "test_item",
			Title:       "B only",
			Content:     "B only content",
			ContentType: domain.ContentTypePlain,
		},
	}); err != nil {
		t.Fatalf("seed B-only entity: %v", err)
	}

	// Human triages A's entity with labels + summary to prove lookup NEVER leaks human triage fields.
	entsA, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instA.InstanceID})
	if err != nil || len(entsA.Entities) != 1 {
		t.Fatalf("EntityList(A): len=%d err=%v", len(entsA.Entities), err)
	}
	if _, err := h.store.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         entsA.Entities[0].ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: entsA.Entities[0].TriageRevision,
		Summary:          domain.Set("private human summary"),
		Labels:           domain.Set([]string{"sensitive-label"}),
	}); err != nil {
		t.Fatalf("EntityTriage(A): %v", err)
	}

	// Instance A runs lookup -> sees ONLY its own shared:item:1 {state:"open-a", hash:"hash-a", seq:1}, NEVER B's!
	_ = h.store.PluginKVSet(ctx, instA.InstanceID, "mode", "lookup")
	if _, err := h.mgr.SyncNow(ctx, instA.InstanceID); err != nil {
		t.Fatalf("SyncNow(A lookup): %v", err)
	}
	rawSnapA, found, err := h.store.PluginKVGet(ctx, instA.InstanceID, "lookup_result")
	if err != nil || !found {
		t.Fatalf("PluginKVGet(A lookup_result): found=%v err=%v", found, err)
	}
	var snapA map[string]map[string]any
	if err := json.Unmarshal([]byte(rawSnapA), &snapA); err != nil {
		t.Fatalf("unmarshal snapA: %v", err)
	}
	if len(snapA) != 1 || snapA["shared:item:1"]["state"] != "open-a" || snapA["shared:item:1"]["hash"] != "hash-a" || snapA["shared:item:1"]["seq"] != float64(1) {
		t.Fatalf("Instance A lookup breached isolation or returned wrong data: %+v", snapA)
	}
	if _, leakedB := snapA["only-b:item:2"]; leakedB {
		t.Fatalf("Instance A saw Instance B's entity!")
	}
	if strings.Contains(rawSnapA, "private human summary") || strings.Contains(rawSnapA, "sensitive-label") || strings.Contains(rawSnapA, "Secret body content") {
		t.Fatalf("lookup leaked content/labels/summary: %s", rawSnapA)
	}

	// Unbound / tombstoned instance MUST be rejected by LookupEntitiesByBoundInstance.
	if err := h.mgr.UninstallPlugin(ctx, instB.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin(B): %v", err)
	}
	if _, err := h.store.LookupEntitiesByBoundInstance(ctx, instB.InstanceID, []string{"shared:item:1"}, nil); err == nil {
		t.Fatalf("expected LookupEntitiesByBoundInstance to reject uninstalled/tombstoned instance")
	}
	if _, err := h.store.LookupEntitiesByBoundInstance(ctx, "never-existed-instance", []string{"shared:item:1"}, nil); err == nil {
		t.Fatalf("expected LookupEntitiesByBoundInstance to reject unbound instance")
	}
}

func TestHostCommitBatchStrictEntryShapesCASAndReservedNamespace(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, nil)

	srcCode := `
export async function sync(input) {
  const payload = JSON.parse(host.kv.get("batch_payload"));
  let opts = undefined;
  if (Object.prototype.hasOwnProperty.call(payload, "opts")) {
    opts = payload.opts;
  } else if (Object.prototype.hasOwnProperty.call(payload, "expected_revision")) {
    opts = payload.expected_revision;
  }
  const hasCP = Object.prototype.hasOwnProperty.call(payload, "checkpoint");
  const res = hasCP
    ? host.commitBatch(payload.messages, payload.checkpoint, opts)
    : host.commitBatch(payload.messages, undefined, opts);
  host.kv.set("last_res", JSON.stringify(res));
  return {
    committed: res.committed,
    deduplicated: res.deduplicated,
    observed_updated: res.observed_updated || 0,
  };
}
export async function testConnection() { return { ok: true }; }
`
	inst := installInlineSourcePlugin(t, h, "postperch.commit-contract", "Commit Contract", srcCode, nil)

	runBatch := func(payload map[string]any) (SourceRunSummary, error) {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		if err := h.store.PluginKVSet(ctx, inst.InstanceID, "batch_payload", string(raw)); err != nil {
			t.Fatalf("PluginKVSet: %v", err)
		}
		return h.mgr.SyncNow(ctx, inst.InstanceID)
	}

	// 1. All illegal Entry & Legacy shapes MUST be rejected with zero side effects.
	invalidBatches := []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "empty_object_entry",
			payload: map[string]any{"messages": []any{map[string]any{}}, "expected_revision": 0},
		},
		{
			name: "unknown_field_on_legacy",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"external_id": "leg-1", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain",
					"bogus_field": true,
				}},
			},
		},
		{
			name: "mixed_legacy_and_entity_fields",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"title":      "mixed legacy field",
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "expect_only_without_entity_key_or_observed",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"expect": map[string]any{"exists": false},
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "entity_key_without_observed",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"emit":       map[string]any{"change": "created", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain"},
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "observed_unknown_field",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1", "extra": 1},
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "emit_null_explicit",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"emit":       nil,
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "expect_null_explicit",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"expect":     nil,
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "expect_wrong_type_seq_string",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"expect":     map[string]any{"seq": "1"},
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "expect_fractional_seq",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"expect":     map[string]any{"seq": 1.5},
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "expect_unknown_field",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"expect":     map[string]any{"exists": false, "rogue": 1},
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "missing_expected_revision_for_entity_emit",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"emit":       map[string]any{"change": "created", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain"},
				}},
			},
		},
		{
			name: "null_expected_revision_for_entity_emit",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"emit":       map[string]any{"change": "created", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain"},
				}},
				"expected_revision": nil,
			},
		},
		{
			name: "negative_expected_revision",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"emit":       map[string]any{"change": "created", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain"},
				}},
				"expected_revision": -1,
			},
		},
		{
			name: "legacy_message_using_reserved_obs_prefix",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"external_id": "__obs__:k:1#1", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain",
				}},
			},
		},
		{
			name: "entity_emit_explicit_reserved_obs_prefix",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "k:1",
					"observed":   map[string]any{"state": "open", "hash": "h1"},
					"emit": map[string]any{
						"external_id": "__obs__:k:1#1",
						"change":      "created", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain",
					},
				}},
				"expected_revision": 0,
			},
		},
		{
			name: "silent_observed_ghost_entity_forbidden",
			payload: map[string]any{
				"messages": []any{map[string]any{
					"entity_key": "ghost:1",
					"observed":   map[string]any{"state": "closed", "hash": "hg"},
				}},
				"expected_revision": 0,
			},
		},
	}

	for _, tc := range invalidBatches {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			_, err := runBatch(tc.payload)
			if err == nil {
				t.Fatalf("case %s expected error, got nil", tc.name)
			}
			if strings.Contains(err.Error(), "messages must be an array") {
				t.Fatalf("case %s hit wrong error (bad test invocation): %v", tc.name, err)
			}
		})
	}

	// Verify 0 entities and 0 checkpoint rows exist after all rejected batches.
	if ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID}); err != nil || len(ents.Entities) != 0 {
		t.Fatalf("expected 0 entities after rejected batches, got len=%d err=%v", len(ents.Entities), err)
	}
	if _, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID); err != nil || found {
		t.Fatalf("expected no checkpoint after rejected batches, found=%v err=%v", found, err)
	}

	// 2. Same (source_key, entity_key) multi-entry sequential application in ONE batch:
	//    Entry 1: create (seq=1, open)
	//    Entry 2: silent observed (expect seq=1, state=open -> update to closed, seq stays 1)
	//    Entry 3: emit revive (expect seq=1, state=closed -> emit seq=2, open, host generates __obs__:seq:1#2)
	sum1, err := runBatch(map[string]any{
		"messages": []any{
			map[string]any{
				"entity_key": "seq:1",
				"observed":   map[string]any{"state": "open", "hash": "h1"},
				"expect":     map[string]any{"exists": false},
				"emit": map[string]any{
					"change": "created", "kind": "k", "title": "Obs 1", "content": "Body 1", "content_type": "text/plain",
				},
			},
			map[string]any{
				"entity_key": "seq:1",
				"observed":   map[string]any{"state": "closed", "hash": "h2"},
				"expect":     map[string]any{"exists": true, "seq": 1, "state": "open", "hash": "h1"},
			},
			map[string]any{
				"entity_key": "seq:1",
				"observed":   map[string]any{"state": "open", "hash": "h3"},
				"expect":     map[string]any{"exists": true, "seq": 1, "state": "closed", "hash": "h2"},
				"emit": map[string]any{
					"change": "revive", "kind": "k", "title": "Obs 2", "content": "Body 2", "content_type": "text/plain",
				},
			},
		},
		"checkpoint":        map[string]any{"phase": "after_seq"},
		"expected_revision": 0,
	})
	if err != nil {
		t.Fatalf("multi-entry sequential batch failed: %v", err)
	}
	if sum1.Committed != 2 || sum1.ObservedUpdated != 1 {
		t.Fatalf("expected Committed=2 ObservedUpdated=1, got %+v", sum1)
	}

	cp1, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
	if err != nil || !found || cp1.Revision != 1 {
		t.Fatalf("expected checkpoint revision=1, got found=%v rev=%d err=%v", found, cp1.Revision, err)
	}
	ents1, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
	if err != nil || len(ents1.Entities) != 1 {
		t.Fatalf("expected 1 entity seq:1, got %+v err=%v", ents1, err)
	}
	eg1, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: ents1.Entities[0].ID})
	if err != nil {
		t.Fatalf("EntityGet(seq:1): %v", err)
	}
	if eg1.Entity.ObservationSeq != 2 || eg1.Entity.ObservedState != "open" || eg1.Entity.ObservedHash != "h3" {
		t.Fatalf("unexpected entity state after sequential batch: %+v", eg1.Entity)
	}
	if eg1.HeadMessage.ExternalID != "__obs__:seq:1#2" || len(eg1.Observations) != 2 {
		t.Fatalf("expected host-generated __obs__:seq:1#2 with 2 observations, got head=%q obs=%d", eg1.HeadMessage.ExternalID, len(eg1.Observations))
	}

	// 3. Lost-response retry with STALE expected_revision=0 MUST fail with CAS conflict (NO duplicate seq=3!).
	if _, err := runBatch(map[string]any{
		"messages": []any{
			map[string]any{
				"entity_key": "seq:1",
				"observed":   map[string]any{"state": "closed", "hash": "h4"},
				"emit": map[string]any{
					"change": "terminal", "kind": "k", "title": "Dup Retry", "content": "Should not commit", "content_type": "text/plain",
				},
			},
		},
		"checkpoint":        map[string]any{"phase": "stale_retry"},
		"expected_revision": 0, // STALE! Current revision is 1.
	}); err == nil {
		t.Fatalf("stale expected_revision retry MUST fail CAS conflict")
	}
	egAfterStale, _ := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: ents1.Entities[0].ID})
	if egAfterStale.Entity.ObservationSeq != 2 {
		t.Fatalf("stale CAS retry must NOT increment observation_seq, got %d", egAfterStale.Entity.ObservationSeq)
	}

	// 4. Mid-batch expect failure MUST atomically roll back messages, entities, checkpoint, KV, events & watermarks!
	evLimit := 100
	wmBefore, err := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark before rollback: %v", err)
	}
	evBefore, err := h.store.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})
	if err != nil {
		t.Fatalf("EventList before rollback: %v", err)
	}

	if _, err := runBatch(map[string]any{
		"messages": []any{
			// Entry 1 succeeds within tx (creates new entity rollback:1)
			map[string]any{
				"entity_key": "rollback:1",
				"observed":   map[string]any{"state": "open", "hash": "hr1"},
				"expect":     map[string]any{"exists": false},
				"emit": map[string]any{
					"change": "created", "kind": "k", "title": "Will Rollback", "content": "Body", "content_type": "text/plain",
				},
			},
			// Entry 2 fails expect (wrong seq=99 for seq:1) -> MUST roll back Entry 1 + checkpoint + KV + events + watermark!
			map[string]any{
				"entity_key": "seq:1",
				"observed":   map[string]any{"state": "closed", "hash": "h5"},
				"expect":     map[string]any{"exists": true, "seq": 99},
			},
		},
		"checkpoint": map[string]any{"phase": "rolled_back"},
		"opts": map[string]any{
			"expected_revision": 1,
			"checkpoint_kv_key": "should_not_persist",
		},
	}); err == nil {
		t.Fatalf("mid-batch expect mismatch MUST fail and roll back")
	}

	// Verify ZERO leakage of entity, checkpoint, KV, events, or watermark!
	snapRB, err := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{"rollback:1"}, nil)
	if err != nil || len(snapRB) != 0 {
		t.Fatalf("rollback:1 leaked after mid-batch expect failure: %+v err=%v", snapRB, err)
	}
	cpAfterRB, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
	if cpAfterRB.Revision != 1 || strings.Contains(string(cpAfterRB.CheckpointJSON), "rolled_back") {
		t.Fatalf("checkpoint leaked after mid-batch expect failure: rev=%d json=%s", cpAfterRB.Revision, string(cpAfterRB.CheckpointJSON))
	}
	if _, kvFound, _ := h.store.PluginKVGet(ctx, inst.InstanceID, "should_not_persist"); kvFound {
		t.Fatalf("kv_set leaked after mid-batch expect failure")
	}
	wmAfterRB, _ := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if wmAfterRB != wmBefore {
		t.Fatalf("inbox watermark advanced on rolled-back batch: before=%d after=%d", wmBefore, wmAfterRB)
	}
	evAfterRB, _ := h.store.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})
	if len(evAfterRB.Events) != len(evBefore.Events) {
		t.Fatalf("events leaked on rolled-back batch: before=%d after=%d", len(evBefore.Events), len(evAfterRB.Events))
	}

	// 5. Silent observed Entry on existing entity -> observed_updated=1, ZERO messages, ZERO events, ZERO watermark bump!
	sumSilent, err := runBatch(map[string]any{
		"messages": []any{
			map[string]any{
				"entity_key": "seq:1",
				"observed":   map[string]any{"state": "closed:completed", "hash": "h-silent"},
				"expect":     map[string]any{"exists": true, "seq": 2, "state": "open"},
			},
		},
		"checkpoint":        map[string]any{"phase": "after_silent"},
		"expected_revision": 1,
	})
	if err != nil {
		t.Fatalf("silent observed batch failed: %v", err)
	}
	if sumSilent.Committed != 0 || sumSilent.ObservedUpdated != 1 {
		t.Fatalf("silent observed expected Committed=0 ObservedUpdated=1, got %+v", sumSilent)
	}
	// Missing expected_revision for silent-only Entry MUST also be rejected!
	if _, err := runBatch(map[string]any{
		"messages": []any{
			map[string]any{
				"entity_key": "seq:1",
				"observed":   map[string]any{"state": "closed:not_planned", "hash": "h-silent-2"},
			},
		},
	}); err == nil {
		t.Fatalf("silent observed without expected_revision MUST be rejected")
	}
	wmAfterSilent, _ := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	evAfterSilent, _ := h.store.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})
	if wmAfterSilent != wmBefore || len(evAfterSilent.Events) != len(evBefore.Events) {
		t.Fatalf("silent observed MUST emit 0 events and 0 watermark bumps: wm %d->%d events %d->%d",
			wmBefore, wmAfterSilent, len(evBefore.Events), len(evAfterSilent.Events))
	}
	snapSilent, _ := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{"seq:1"}, nil)
	if snapSilent["seq:1"].State != "closed:completed" || snapSilent["seq:1"].Hash != "h-silent" || snapSilent["seq:1"].Seq != 2 {
		t.Fatalf("silent observed did not persist new state/hash: %+v", snapSilent["seq:1"])
	}
}

func TestHostCommitBatchBudgetsAndEntityEmitTargetDispatch(t *testing.T) {
	ctx := context.Background()
	var (
		mu             sync.Mutex
		receivedBodies []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		receivedBodies = append(receivedBodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"remote_id":"rem-entity-1"}`))
	}))
	defer srv.Close()

	h := newTestHarness(t, nil)

	srcCode := `
export async function sync() {
  const payload = JSON.parse(host.kv.get("batch_payload"));
  const res = host.commitBatch(payload.messages, undefined, payload.expected_revision);
  return {
    committed: res.committed,
    deduplicated: res.deduplicated,
    observed_updated: res.observed_updated || 0,
  };
}
export async function testConnection() { return { ok: true }; }
`
	inst := installInlineSourcePlugin(t, h, "postperch.budget-src", "Budget Src", srcCode, nil)

	runBatch := func(payload map[string]any) (SourceRunSummary, error) {
		raw, _ := json.Marshal(payload)
		_ = h.store.PluginKVSet(ctx, inst.InstanceID, "batch_payload", string(raw))
		return h.mgr.SyncNow(ctx, inst.InstanceID)
	}

	// 1. 51 emit entries MUST be rejected (> MaxBatchEmitCount=50).
	emits51 := make([]any, 51)
	for i := 0; i < 51; i++ {
		emits51[i] = map[string]any{
			"entity_key": "cap:e:" + string(rune('a'+i/26)) + string(rune('a'+i%26)),
			"observed":   map[string]any{"state": "open", "hash": "h"},
			"emit":       map[string]any{"change": "created", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain"},
		}
	}
	if _, err := runBatch(map[string]any{"messages": emits51, "expected_revision": 0}); err == nil {
		t.Fatalf("51 emit entries MUST be rejected")
	}

	// 2. 50 emit entries succeed (rev 0 -> 1), then 50 new emit + 50 silent observed = 100 total entries SUCCEEDS (rev 1 -> 2),
	//    and 101 total entries (50 emit + 51 silent observed) MUST be rejected (> MaxBatchEntryCount=100)!
	emits50 := emits51[:50]
	sum50, err := runBatch(map[string]any{"messages": emits50, "expected_revision": 0})
	if err != nil || sum50.Committed != 50 {
		t.Fatalf("50 emits failed: sum=%+v err=%v", sum50, err)
	}

	mixed100 := make([]any, 0, 100)
	for i := 0; i < 50; i++ {
		mixed100 = append(mixed100, map[string]any{
			"entity_key": "cap:e:" + string(rune('a'+i/26)) + string(rune('a'+i%26)),
			"observed":   map[string]any{"state": "closed", "hash": "h2"},
		})
	}
	for i := 50; i < 100; i++ {
		mixed100 = append(mixed100, map[string]any{
			"entity_key": "cap:n:" + string(rune('a'+i/26)) + string(rune('a'+i%26)),
			"observed":   map[string]any{"state": "open", "hash": "h1"},
			"emit":       map[string]any{"change": "created", "kind": "k", "title": "t", "content": "c", "content_type": "text/plain"},
		})
	}
	sum100, err := runBatch(map[string]any{"messages": mixed100, "expected_revision": 1})
	if err != nil || sum100.Committed != 50 || sum100.ObservedUpdated != 50 {
		t.Fatalf("50 emit + 50 silent observed (100 total) failed: sum=%+v err=%v", sum100, err)
	}

	entries101 := make([]any, 0, 101)
	for i := 0; i < 101; i++ {
		idx := i % 50
		entries101 = append(entries101, map[string]any{
			"entity_key": "cap:e:" + string(rune('a'+idx/26)) + string(rune('a'+idx%26)),
			"observed":   map[string]any{"state": "closed", "hash": "h3"},
		})
	}
	if _, err := runBatch(map[string]any{"messages": entries101, "expected_revision": 2}); err == nil {
		t.Fatalf("101 entries (even silent observed) MUST be rejected")
	}

	// 3. Exact 1.5 MiB (1572864 bytes) serialized JSON cap MUST count silent observed entries too!
	//    Build 4 entries with ~400 KiB state/hash (or emit content) totaling > 1.5 MiB.
	bigContent := strings.Repeat("A", 400*1024)
	overBudget := []any{
		map[string]any{
			"entity_key": "cap:e:aa",
			"observed":   map[string]any{"state": "open", "hash": "h-big-1"},
			"emit":       map[string]any{"change": "revive", "kind": "k", "title": "big1", "content": bigContent, "content_type": "text/plain"},
		},
		map[string]any{
			"entity_key": "cap:e:ab",
			"observed":   map[string]any{"state": "open", "hash": "h-big-2"},
			"emit":       map[string]any{"change": "revive", "kind": "k", "title": "big2", "content": bigContent, "content_type": "text/plain"},
		},
		map[string]any{
			"entity_key": "cap:e:ac",
			"observed":   map[string]any{"state": "open", "hash": "h-big-3"},
			"emit":       map[string]any{"change": "revive", "kind": "k", "title": "big3", "content": bigContent, "content_type": "text/plain"},
		},
		map[string]any{
			"entity_key": "cap:e:ad",
			"observed":   map[string]any{"state": "open", "hash": "h-big-4"},
			"emit":       map[string]any{"change": "revive", "kind": "k", "title": "big4", "content": bigContent, "content_type": "text/plain"},
		},
	}
	if _, err := runBatch(map[string]any{"messages": overBudget, "expected_revision": 2}); err == nil {
		t.Fatalf("batch exceeding 1.5 MiB serialized JSON MUST be rejected")
	}

	// 4. End-to-end Entity emit -> human triage projection -> PendingDispatchCreate + DeliveryCreate + TargetRunner delivery!
	mustPreviewAndInstall(t, h.mgr, InstallPluginInput{
		DisplayName:       "Entity Dispatch Target",
		ArtifactPath:      canaryPath(t, "canary-target.ts"),
		Config:            map[string]any{"webhook_url": srv.URL + "/hook"},
		Secrets:           map[string]string{"webhook_token": "tok-ent", "hmac_secret": "hmac-ent"},
		TargetID:          "entity-target",
		TargetIdempotency: domain.TargetIdempotencyDeliveryID,
		TargetMaxAttempts: 1,
	})

	entList, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
	if err != nil || len(entList.Entities) == 0 {
		t.Fatalf("EntityList: len=%d err=%v", len(entList.Entities), err)
	}
	targetEnt := entList.Entities[0]
	if _, err := h.store.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         targetEnt.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: targetEnt.TriageRevision,
		Summary:          domain.Set("Triaged entity summary"),
		Labels:           domain.Set([]string{"priority-1"}),
	}); err != nil {
		t.Fatalf("EntityTriage: %v", err)
	}

	// Verify UI outbound intent (pending_dispatches) + DeliveryCreate + TargetRunner deliver cleanly.
	if _, err := h.store.PendingDispatchCreate(ctx, domain.PendingDispatchCreateInput{
		RequestID: "req-ent-dispatch-1",
		MessageID: targetEnt.HeadMessageID,
		TargetID:  "entity-target",
	}); err != nil {
		t.Fatalf("PendingDispatchCreate: %v", err)
	}
	delOut, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: targetEnt.HeadMessageID,
		TargetID:  "entity-target",
		RequestID: "req-ent-dispatch-1",
	})
	if err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}
	done := waitForDeliveryStatus(t, h.store, delOut.Delivery.ID, domain.DeliveryStatusDelivered)
	if done.Status != domain.DeliveryStatusDelivered {
		t.Fatalf("expected delivered status, got %+v", done)
	}
	mu.Lock()
	if len(receivedBodies) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 webhook delivery for entity emit message, got %d", len(receivedBodies))
	}
	msgObj, _ := receivedBodies[0]["message"].(map[string]any)
	mu.Unlock()
	if msgObj["id"] != targetEnt.HeadMessageID || !strings.HasPrefix(fmt.Sprint(msgObj["external_id"]), domain.ReservedObservationExternalIDPrefix) {
		t.Fatalf("delivered entity message snapshot unexpected: %+v", msgObj)
	}
	mgOut, err := h.store.MessageGet(ctx, targetEnt.HeadMessageID)
	if err != nil {
		t.Fatalf("MessageGet(targetEnt.HeadMessageID): %v", err)
	}
	if mgOut.Message.Summary == nil || *mgOut.Message.Summary != "Triaged entity summary" || len(mgOut.Deliveries) != 1 || mgOut.Deliveries[0].Status != domain.DeliveryStatusDelivered {
		t.Fatalf("MessageGet did not project live entity summary + delivery: msg=%+v dels=%+v", mgOut.Message, mgOut.Deliveries)
	}
}
