package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

// TestOfficialGitHubSourceV120N2SilentCloseThenReopenRevives verifies N2 root-cause fix:
//   - tracked_close_action="ignore" submits a silent observed Entry on close (0 messages,
//     0 events, 0 inbox watermark bump, observed_updated=1, entity observed_state="closed:completed")
//   - Even if human archives the entity, subsequent reopen accurately detects transition from
//     "closed:completed" -> "open", emits change="revive", resurfaces entity to untriaged,
//     and advances the inbox watermark.
func TestOfficialGitHubSourceV120N2SilentCloseThenReopenRevives(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute).Format(time.RFC3339)
	t2 := now.Add(-15 * time.Minute).Format(time.RFC3339)
	t3 := now.Add(-2 * time.Minute).Format(time.RFC3339)

	var (
		mu    sync.Mutex
		round = 1
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		mu.Lock()
		r := round
		mu.Unlock()
		switch req.URL.Path {
		case "/repos/org/n2repo":
			return makeMockGHResp(req, 200, `{"id":82001,"full_name":"org/n2repo","private":false}`, hdrs), nil
		case "/repos/org/n2repo/issues":
			state, reason, ts := "open", any(nil), t1
			if r == 2 {
				state, reason, ts = "closed", "completed", t2
			} else if r == 3 {
				state, reason, ts = "open", "reopened", t3
			}
			body, _ := json.Marshal([]map[string]any{{
				"number":       10,
				"state":        state,
				"state_reason": reason,
				"title":        "N2 Silent Close Issue",
				"updated_at":   ts,
				"html_url":     "https://github.com/org/n2repo/issues/10",
				"user":         map[string]any{"login": "alice", "type": "User"},
			}})
			return makeMockGHResp(req, 200, string(body), hdrs), nil
		default:
			return makeMockGHResp(req, 200, `[]`, hdrs), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":                 []string{"org/n2repo"},
		"include_issues":        true,
		"include_pull_requests": false,
		"include_releases":      false,
		"tracked_close_action":  "ignore",
	}, nil)

	// Round 1: Open issue ingested (seq=1).
	s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || s1.Committed != 1 {
		t.Fatalf("Round 1 failed: s=%+v err=%v", s1, err)
	}
	ents1, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
	if err != nil || len(ents1.Entities) != 1 {
		t.Fatalf("EntityList Round 1: len=%d err=%v", len(ents1.Entities), err)
	}
	entID := ents1.Entities[0].ID

	// Human archives the entity before close.
	if _, err := h.store.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         entID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: ents1.Entities[0].TriageRevision,
		Summary:          domain.Set("Handled before close"),
		Labels:           domain.Set([]string{"triaged-v1"}),
	}); err != nil {
		t.Fatalf("EntityTriage(archived): %v", err)
	}

	evLimit := 100
	wmBeforeClose, err := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark before close: %v", err)
	}
	evBeforeClose, err := h.store.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})
	if err != nil {
		t.Fatalf("EventList before close: %v", err)
	}

	// Round 2: Issue closes -> tracked_close_action=ignore -> silent observed Entry!
	mu.Lock()
	round = 2
	mu.Unlock()
	s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 2 silent close failed: %v", err)
	}
	if s2.Committed != 0 || s2.ObservedUpdated != 1 {
		t.Fatalf("Round 2 silent close expected Committed=0 ObservedUpdated=1, got %+v", s2)
	}
	wmAfterClose, err := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark after close: %v", err)
	}
	evAfterClose, err := h.store.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})
	if err != nil {
		t.Fatalf("EventList after close: %v", err)
	}
	if wmAfterClose != wmBeforeClose || len(evAfterClose.Events) != len(evBeforeClose.Events) {
		t.Fatalf("silent close must produce 0 events and 0 watermark bumps: wm %d->%d ev %d->%d",
			wmBeforeClose, wmAfterClose, len(evBeforeClose.Events), len(evAfterClose.Events))
	}
	egAfterClose, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entID})
	if err != nil {
		t.Fatalf("EntityGet after silent close: %v", err)
	}
	if egAfterClose.Entity.ObservedState != "closed:completed" || egAfterClose.Entity.ObservationSeq != 1 || len(egAfterClose.Observations) != 1 {
		t.Fatalf("silent close entity state unexpected: ent=%+v obs=%d", egAfterClose.Entity, len(egAfterClose.Observations))
	}

	// Round 3: Issue reopens -> MUST emit change="revive", resurface archived entity to untriaged, preserve human labels/summary!
	mu.Lock()
	round = 3
	mu.Unlock()
	s3, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || s3.Committed != 1 {
		t.Fatalf("Round 3 reopen failed: s=%+v err=%v", s3, err)
	}
	egAfterReopen, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entID})
	if err != nil {
		t.Fatalf("EntityGet after reopen: %v", err)
	}
	if egAfterReopen.Entity.ObservedState != "open" || egAfterReopen.Entity.ObservationSeq != 2 {
		t.Fatalf("reopen entity state unexpected: %+v", egAfterReopen.Entity)
	}
	if egAfterReopen.HeadMessage.Change != domain.ObservationChangeRevive {
		t.Fatalf("expected reopen change=revive, got %q", egAfterReopen.HeadMessage.Change)
	}
	if egAfterReopen.Entity.TriageStatus != domain.TriageStatusUntriaged {
		t.Fatalf("reopen (revive) must resurface archived entity to untriaged, got %q", egAfterReopen.Entity.TriageStatus)
	}
	if egAfterReopen.Entity.Summary == nil || *egAfterReopen.Entity.Summary != "Handled before close" {
		t.Fatalf("reopen must preserve human summary, got %v", egAfterReopen.Entity.Summary)
	}
	wmAfterReopen, _ := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if wmAfterReopen <= wmAfterClose {
		t.Fatalf("reopen must advance inbox watermark: close=%d reopen=%d", wmAfterClose, wmAfterReopen)
	}
}

// TestOfficialGitHubSourceV120N3ScalePast300And3000NeverDropsCloseSignal verifies N3 root-cause fix:
//   - Single stream > 300 entities (350 open issues) -> closing earliest #1 accurately emits terminal!
//   - Multi-repo/multi-stream > 3,000 entities (3,120 entities across 4 repos x 3 streams) -> closing
//     earliest #1 in repo 1 accurately emits terminal, while checkpoint contains ZERO items cache!
func TestOfficialGitHubSourceV120N3ScalePast300And3000NeverDropsCloseSignal(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("single_stream_350_entities_close_earliest_1", func(t *testing.T) {
		const (
			repoName = "org/n3single"
			repoID   = 83001
			total    = 350
		)
		phase := "seed"
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
			switch req.URL.Path {
			case "/repos/" + repoName:
				return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"%s","private":false}`, repoID, repoName), hdrs), nil
			case "/repos/" + repoName + "/issues", fmt.Sprintf("/repositories/%d/issues", repoID):
				if phase == "seed" {
					return makeMockGHResp(req, 200, `[]`, hdrs), nil
				}
				if phase == "close_1" {
					body, _ := json.Marshal([]map[string]any{{
						"number":       1,
						"state":        "closed",
						"state_reason": "completed",
						"title":        "Issue #1",
						"updated_at":   now.Format(time.RFC3339),
						"html_url":     fmt.Sprintf("https://github.com/%s/issues/1", repoName),
					}})
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}
				page := 1
				if p := req.URL.Query().Get("page"); p != "" {
					page, _ = strconv.Atoi(p)
				}
				start := (page - 1) * 100
				if start >= total {
					return makeMockGHResp(req, 200, `[]`, hdrs), nil
				}
				end := start + 100
				if end > total {
					end = total
				}
				if end < total {
					sinceVal := req.URL.Query().Get("since")
					hdrs["Link"] = fmt.Sprintf(
						`<https://api.github.com/repositories/%d/issues?state=all&sort=updated&direction=asc&per_page=100&since=%s&page=%d>; rel="next"`,
						repoID, sinceVal, page+1,
					)
				}
				items := make([]map[string]any, 0, end-start)
				for idx := start; idx < end; idx++ {
					num := idx + 1
					items = append(items, map[string]any{
						"number":     num,
						"state":      "open",
						"title":      fmt.Sprintf("Issue #%d", num),
						"updated_at": now.Add(-10*time.Minute + time.Duration(num)*time.Second).Format(time.RFC3339),
						"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", repoName, num),
					})
				}
				body, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			default:
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                 []string{repoName},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
		}, nil)

		// Seed watermark, then ingest 350 issues (> old 300 cap).
		if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
			t.Fatalf("seed sync: %v", err)
		}
		phase = "bulk"
		sBulk, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sBulk.Committed != total {
			t.Fatalf("bulk 350 sync failed: s=%+v err=%v", sBulk, err)
		}

		cp, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		if strings.Contains(string(cp.CheckpointJSON), `"items"`) {
			t.Fatalf("v1.2.0 checkpoint must NOT contain items cache: %s", string(cp.CheckpointJSON))
		}
		if len(cp.CheckpointJSON) > 4096 {
			t.Fatalf("v1.2.0 checkpoint should stay tiny without items cache, got %d bytes", len(cp.CheckpointJSON))
		}

		// Close earliest Issue #1 -> MUST accurately emit change=terminal (seq=2)!
		phase = "close_1"
		sClose, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sClose.Committed != 1 {
			t.Fatalf("closing earliest #1 after 350 entities failed: s=%+v err=%v", sClose, err)
		}
		snap1, err := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{fmt.Sprintf("github:%d:issue:1", repoID)}, nil)
		if err != nil || snap1[fmt.Sprintf("github:%d:issue:1", repoID)].State != "closed:completed" || snap1[fmt.Sprintf("github:%d:issue:1", repoID)].Seq != 2 {
			t.Fatalf("earliest #1 close did not advance entity to seq=2 closed:completed: %+v err=%v", snap1, err)
		}
	})

	t.Run("multi_repo_3120_entities_close_earliest_1", func(t *testing.T) {
		repos := []string{"org/n3m1", "org/n3m2", "org/n3m3", "org/n3m4"}
		phase := "seed"
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4800"}
			for rIdx, r := range repos {
				repoID := 83100 + rIdx
				if req.URL.Path == "/repos/"+r {
					return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":%q,"private":false}`, repoID, r), hdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/issues" || req.URL.Path == fmt.Sprintf("/repositories/%d/issues", repoID) {
					if phase == "seed" {
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					if phase == "close_1" {
						if rIdx == 0 {
							b, _ := json.Marshal([]map[string]any{{
								"number": 1, "state": "closed", "state_reason": "not_planned", "title": "Issue 1",
								"updated_at": now.Format(time.RFC3339), "html_url": "https://github.com/" + r + "/issues/1",
							}})
							return makeMockGHResp(req, 200, string(b), hdrs), nil
						}
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					items := make([]map[string]any, 260)
					for i := 0; i < 260; i++ {
						items[i] = map[string]any{
							"number": i + 1, "state": "open", "title": fmt.Sprintf("Issue %d", i+1),
							"updated_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", r, i+1),
						}
					}
					b, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/pulls" || req.URL.Path == fmt.Sprintf("/repositories/%d/pulls", repoID) {
					if phase != "bulk" {
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					items := make([]map[string]any, 260)
					for i := 0; i < 260; i++ {
						items[i] = map[string]any{
							"number": i + 1, "state": "open", "draft": false, "title": fmt.Sprintf("PR %d", i+1),
							"updated_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":   fmt.Sprintf("https://github.com/%s/pull/%d", r, i+1),
						}
					}
					b, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/releases" || req.URL.Path == fmt.Sprintf("/repositories/%d/releases", repoID) {
					if phase != "bulk" {
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					items := make([]map[string]any, 260)
					for i := 0; i < 260; i++ {
						relID := repoID*1000 + i + 1
						items[i] = map[string]any{
							"id": relID, "tag_name": fmt.Sprintf("v1.0.%d", i+1), "name": fmt.Sprintf("v1.0.%d", i+1),
							"draft": false, "prerelease": false,
							"published_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"created_at":   now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":     fmt.Sprintf("https://github.com/%s/releases/tag/v1.0.%d", r, i+1),
						}
					}
					b, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
			}
			return makeMockGHResp(req, 404, `{}`, hdrs), nil
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":               repos,
			"issue_state":         "open",
			"include_prereleases": true,
		}, nil)

		if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
			t.Fatalf("seed multi-repo: %v", err)
		}
		phase = "bulk"
		totalCommitted := 0
		for round := 0; round < 5; round++ {
			s, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("bulk round %d failed: %v", round+1, err)
			}
			totalCommitted += s.Committed
			if s.NextDelay == 300*time.Second {
				break
			}
		}
		if totalCommitted != 3120 {
			t.Fatalf("expected 3120 ingested entities across 4x3 streams, got %d", totalCommitted)
		}

		cp, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		if strings.Contains(string(cp.CheckpointJSON), `"items"`) {
			t.Fatalf("multi-repo v1.2.0 checkpoint must NOT contain items cache")
		}

		// Close Issue #1 in org/n3m1 -> MUST accurately emit terminal even past 3,120 tracked entities!
		phase = "close_1"
		sClose, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sClose.Committed != 1 {
			t.Fatalf("closing org/n3m1 #1 after 3,120 entities failed: s=%+v err=%v", sClose, err)
		}
		snap, err := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{"github:83100:issue:1"}, nil)
		if err != nil || snap["github:83100:issue:1"].State != "closed:not_planned" || snap["github:83100:issue:1"].Seq != 2 {
			t.Fatalf("org/n3m1 #1 close failed to update entity: %+v err=%v", snap, err)
		}
	})
}

const authenticV3SchemaSQL = `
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
CREATE UNIQUE INDEX idx_target_configs_active_target_id ON target_configs (target_id) WHERE deleted_at IS NULL;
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
CREATE INDEX idx_messages_received_order ON messages (received_at DESC, id DESC);
CREATE INDEX idx_deliveries_message_order ON deliveries (message_id, created_at ASC, id ASC);
CREATE INDEX idx_deliveries_created_desc ON deliveries (created_at DESC, id DESC);
CREATE INDEX idx_deliveries_target_status_order ON deliveries (target_id, status, updated_at ASC, created_at ASC, id ASC);
CREATE INDEX idx_deliveries_claimed_expiry ON deliveries (status, lease_expires_at);
CREATE INDEX idx_events_type_seq ON events (type, seq ASC);
CREATE INDEX idx_events_source_seq ON events (source_id, seq ASC);
CREATE INDEX idx_events_target_seq ON events (target_id, seq ASC);
CREATE TABLE plugin_instances (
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
CREATE INDEX idx_plugin_instances_kind_enabled ON plugin_instances (kind, enabled, paused, instance_id);
CREATE TABLE app_settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
`

// TestOfficialGitHubSourceV110ToV120AuthenticV3MigrationUpgradeContinuity verifies:
//   - Real Desktop Schema v3 SQLite DB containing v1.1.0 github-source instance with
//     tracked_close_action="notify", v1.1.0 messages, and v1.1.0 checkpoint (with items)
//   - Opening with store.Open runs real v3->v4 migration backfilling sources + entities
//   - Upgrading plugin artifact via ReauthorizePlugin to official v1.2.0
//   - Round 1 sync on unchanged items produces 0 duplicates and upgrades checkpoint to v2 (no items)
//   - Round 2 close with legacy tracked_close_action="notify" STILL in stored config emits terminal
//     (proving runtime "notify" -> "update_entity" compatibility without resaving config!)
//   - Round 3 reopen accurately emits revive.
func TestOfficialGitHubSourceV110ToV120AuthenticV3MigrationUpgradeContinuity(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-10 * time.Minute)
	t3 := now.Add(-2 * time.Minute)
	t1ISO := t1.Format(time.RFC3339)
	t2ISO := t2.Format(time.RFC3339)
	t3ISO := t3.Format(time.RFC3339)

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "desktop-v3-gh110.sqlite")
	catalogRoot := filepath.Join(tmpDir, "catalog")
	v110Dir := filepath.Join(catalogRoot, "postperch.github-source", "v110-old")
	if err := os.MkdirAll(v110Dir, 0o700); err != nil {
		t.Fatalf("mkdir v110Dir: %v", err)
	}
	v110Path := filepath.Join(v110Dir, "github-source.ts")
	v110Src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.github-source",
  "name": "GitHub 公开仓库来源",
  "version": "1.1.0",
  "role": "source",
  "entry": "github-source.ts",
  "entry_lang": "ts",
  "exports": ["sync", "testConnection"],
  "permissions": {
    "network": { "hosts": ["api.github.com"], "allow_public_redirects": false },
    "secrets": ["github_pat"],
    "auth_bindings": [{
      "secret_ref": "github_pat", "repo_config_key": "repos", "repo_streams": ["issues", "pulls", "releases"],
      "optional": true, "require_public_only": true, "scheme": "https", "host": "api.github.com", "methods": ["GET"],
      "disallow_query_on_exact": true,
      "allowed_query_params": ["state","sort","direction","per_page","since","page","after","before","cursor"],
      "header_name": "Authorization", "header_template": "Bearer {{secret}}"
    }]
  },
  "limits": { "run_timeout_ms": 30000, "max_response_bytes": 5242880 },
  "config_schema": { "type": "object", "required": ["repos"], "properties": { "repos": { "type": "array", "items": { "type": "string" } } } }
}
*/
export async function sync() { return { committed: 0, next_delay_ms: 300000 }; }
export async function testConnection() { return { ok: true }; }
`
	if err := os.WriteFile(v110Path, []byte(v110Src), 0o600); err != nil {
		t.Fatalf("write v110 artifact: %v", err)
	}
	v110Manifest, err := plugins.ParseEmbeddedManifest([]byte(v110Src))
	if err != nil {
		t.Fatalf("parse v110 manifest: %v", err)
	}
	v110Cfg := map[string]any{
		"repos":                 []string{"org/v3mig"},
		"include_issues":        true,
		"include_pull_requests": false,
		"include_releases":      false,
		"tracked_close_action":  "notify", // Legacy v1.1.0 enum value!
	}
	v110Approval, err := plugins.NewApprovalRecord(v110Manifest, []byte(v110Src), v110Cfg, t1)
	if err != nil {
		t.Fatalf("NewApprovalRecord v110: %v", err)
	}
	v110ManifestJSON, _ := json.Marshal(v110Manifest)
	v110ApprovalJSON, _ := json.Marshal(v110Approval)
	v110CfgJSON, _ := json.Marshal(v110Cfg)

	// 1. Seed authentic Schema v3 SQLite DB.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open raw v3: %v", err)
	}
	for _, stmt := range []string{
		"PRAGMA foreign_keys = ON",
		authenticV3SchemaSQL,
		fmt.Sprintf("PRAGMA application_id = %d", store.DesktopApplicationID),
		"PRAGMA user_version = 3",
	} {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("init v3 schema: %v", err)
		}
	}

	const instID = "inst-gh-v110"
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO plugin_instances (
			instance_id, plugin_id, kind, display_name, artifact_path,
			approved_sha256, approved_manifest_json, approval_record_json,
			config_json, enabled, paused, status, created_at, updated_at
		) VALUES (?, 'postperch.github-source', 'source', 'GitHub v1.1.0', ?, ?, ?, ?, ?, 1, 1, 'idle', ?, ?)
	`, instID, v110Path, v110Approval.ArtifactHash, string(v110ManifestJSON), string(v110ApprovalJSON), string(v110CfgJSON), t1ISO, t1ISO); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 plugin_instance: %v", err)
	}

	v110IssueHash := sha256Hex12(`{"k":"issue","s":"open","r":""}`)
	v110ClosedHash := sha256Hex12(`{"k":"issue","s":"closed","r":"completed"}`)
	v110CP, _ := json.Marshal(map[string]any{
		"schema_version":     1,
		"next_repo_index":    0,
		"sweep_remaining":    0,
		"sweep_pending":      []string{},
		"sweep_done_streams": map[string]any{},
		"sweep_failed_all":   false,
		"repos": map[string]any{
			"org/v3mig": map[string]any{
				"repo_id":              88001,
				"full_name":            "org/v3mig",
				"baseline_epoch":       1,
				"backoff_until":        0,
				"consecutive_failures": 0,
				"issues": map[string]any{
					"watermark":     t1ISO,
					"resume":        nil,
					"history_floor": now.Add(-24 * time.Hour).Format(time.RFC3339),
					"scan_anchor":   t1ISO,
					"items": map[string]any{
						"10": map[string]any{"h": v110IssueHash, "t": t1.UnixMilli(), "c": false, "ls": "o", "u": t1.Unix(), "k": 0},
						"11": map[string]any{"h": v110ClosedHash, "t": t1.UnixMilli(), "c": true, "ls": "c", "u": t1.Unix(), "k": 0},
					},
				},
				"pulls":    map[string]any{"watermark": t1ISO, "resume": nil, "items": map[string]any{}},
				"releases": map[string]any{"watermark": t1ISO, "resume": nil, "items": map[string]any{}},
			},
		},
	})
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO source_checkpoints (instance_id, revision, checkpoint_json, updated_at)
		VALUES (?, 3, ?, ?)
	`, instID, string(v110CP), t1ISO); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 checkpoint: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO messages (
			id, source_id, external_id, kind, title, content, content_type,
			received_at, original_url, metadata_json,
			read_status, triage_status, labels_json, summary, triaged_by, triaged_at, triage_revision
		) VALUES
			('m-v3-10', ?, ?, 'github_issue', 'Migrated Issue #10', 'body 10', 'text/markdown',
			 ?, 'https://github.com/org/v3mig/issues/10', '{"repo_id":88001,"stream":"issues","number":10,"state":"open"}',
			 'read', 'triaged', '["keep-me"]', 'Human v3 note', 'human', ?, 1),
			('m-v3-11', ?, ?, 'github_issue', 'Migrated Closed Issue #11', 'body 11', 'text/markdown',
			 ?, 'https://github.com/org/v3mig/issues/11', '{"repo_id":88001,"stream":"issues","number":11,"state":"closed","state_reason":"completed"}',
			 'read', 'archived', '[]', NULL, 'human', ?, 1)
	`,
		instID, fmt.Sprintf("github:88001:issue:10:e1:u%d:k0:%s", t1.Unix(), v110IssueHash), t1ISO, t1ISO,
		instID, fmt.Sprintf("github:88001:issue:11:e1:u%d:k0:%s", t1.Unix(), v110ClosedHash), t1ISO, t1ISO,
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 messages: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v3 DB: %v", err)
	}

	// 2. Open with real store.Open -> triggers v3->v4 migration!
	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open(v3->v4): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		mu    sync.Mutex
		round = 1
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		mu.Lock()
		r := round
		mu.Unlock()
		switch req.URL.Path {
		case "/repos/org/v3mig":
			return makeMockGHResp(req, 200, `{"id":88001,"full_name":"org/v3mig","private":false}`, hdrs), nil
		case "/repos/org/v3mig/issues":
			state10, reason10, ts10 := "open", any(nil), t1ISO
			if r == 2 {
				state10, reason10, ts10 = "closed", "completed", t2ISO
			} else if r == 3 {
				state10, reason10, ts10 = "open", "reopened", t3ISO
			}
			body, _ := json.Marshal([]map[string]any{
				{
					"number": 10, "state": state10, "state_reason": reason10, "title": "Migrated Issue #10",
					"updated_at": ts10, "html_url": "https://github.com/org/v3mig/issues/10",
					"user": map[string]any{"login": "alice", "type": "User"},
				},
				{
					"number": 11, "state": "closed", "state_reason": "completed", "title": "Migrated Closed Issue #11",
					"updated_at": t1ISO, "html_url": "https://github.com/org/v3mig/issues/11",
					"user": map[string]any{"login": "alice", "type": "User"},
				},
			})
			return makeMockGHResp(req, 200, string(body), hdrs), nil
		default:
			return makeMockGHResp(req, 200, `[]`, hdrs), nil
		}
	})

	mgr := NewManager(ManagerOptions{
		Store:           st,
		Secrets:         newMemSecretsStore(),
		BaseTransport:   transport,
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: official.OfficialCatalog(),
	})
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mgr.Close(closeCtx)
	})

	// 3. Upgrade plugin instance v1.1.0 -> real v1.2.0 WITHOUT re-saving config (tracked_close_action stays "notify"!).
	v120Path, err := mgr.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin: %v", err)
	}
	v120Preview, err := mgr.PreviewArtifact(v120Path, "")
	if err != nil {
		t.Fatalf("PreviewArtifact v1.2.0: %v", err)
	}
	if _, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instID,
		NewArtifactPath:        v120Path,
		ExpectedArtifactSHA256: v120Preview.ArtifactSHA256,
		ExpectedManifestHash:   v120Preview.ManifestHash,
	}); err != nil {
		t.Fatalf("ReauthorizePlugin v1.1.0->v1.2.0: %v", err)
	}

	// Round 1: Unchanged migrated items -> 0 duplicates, checkpoint upgraded to v2 without items!
	s1, err := mgr.SyncNow(ctx, instID)
	if err != nil {
		t.Fatalf("Round 1 post-v3-migration sync failed: %v", err)
	}
	if s1.Committed != 0 {
		t.Fatalf("Round 1 unchanged migrated items MUST commit 0 duplicates, got %+v", s1)
	}
	cp1, _, _ := st.SourceCheckpointGet(ctx, instID)
	if strings.Contains(string(cp1.CheckpointJSON), `"items"`) {
		t.Fatalf("upgraded checkpoint must drop legacy items map: %s", string(cp1.CheckpointJSON))
	}

	// Round 2: Issue #10 closes with legacy tracked_close_action="notify" still in config -> MUST emit terminal (seq=2)!
	mu.Lock()
	round = 2
	mu.Unlock()
	s2, err := mgr.SyncNow(ctx, instID)
	if err != nil || s2.Committed != 1 {
		t.Fatalf("Round 2 close with legacy notify alias expected Committed=1, got s=%+v err=%v", s2, err)
	}

	// Round 3: Issue #10 reopens -> MUST emit revive (seq=3) and preserve migrated human note & labels!
	mu.Lock()
	round = 3
	mu.Unlock()
	s3, err := mgr.SyncNow(ctx, instID)
	if err != nil || s3.Committed != 1 {
		t.Fatalf("Round 3 reopen expected Committed=1, got s=%+v err=%v", s3, err)
	}

	ents, err := st.EntityList(ctx, domain.EntityListInput{SourceKey: strPtr(instID)})
	if err != nil || len(ents.Entities) != 2 {
		t.Fatalf("expected 2 entities (10 & 11), got %d err=%v", len(ents.Entities), err)
	}
	var ent10 domain.EntityListItem
	for _, e := range ents.Entities {
		if e.EntityKey == "github:88001:issue:10" {
			ent10 = e
		}
	}
	if ent10.ObservationSeq != 3 || ent10.ObservedState != "open" {
		t.Fatalf("expected Issue #10 at seq=3 open, got %+v", ent10)
	}
	if ent10.Summary == nil || *ent10.Summary != "Human v3 note" || len(ent10.Labels) != 1 || ent10.Labels[0] != "keep-me" {
		t.Fatalf("v3 human triage metadata lost across migration+upgrade: summary=%v labels=%v", ent10.Summary, ent10.Labels)
	}
}

// TestOfficialGitHubSourceV120UninstallAndRestoreSourceZeroDuplicates verifies:
//   - Install & sync github-source v1.2.0 (issues #10, #11 ingested; human triages #10)
//   - Uninstall plugin (source tombstoned, checkpoint & KV cleared, entities preserved)
//   - Reinstall with brand-new instance_id + RestoreSourceKey pointing to the tombstoned source
//   - First sync without checkpoint:
//   - Existing unchanged #10 & #11 produce ZERO duplicate messages
//   - Existing entities do NOT consume max_initial_items_per_stream=2 quota, so new #12 & #13
//     are ingested (while #14 is capped by max_initial_items_per_stream=2)
//   - Subsequent close & reopen on #10 attach to the ORIGINAL entity (seq=2, seq=3) preserving
//     human labels & summary.
func TestOfficialGitHubSourceV120UninstallAndRestoreSourceZeroDuplicates(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-40 * time.Minute).Format(time.RFC3339)
	t2 := now.Add(-20 * time.Minute).Format(time.RFC3339)
	t3 := now.Add(-10 * time.Minute).Format(time.RFC3339)
	t4 := now.Add(-2 * time.Minute).Format(time.RFC3339)

	var (
		mu    sync.Mutex
		phase = "initial"
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		mu.Lock()
		p := phase
		mu.Unlock()
		switch req.URL.Path {
		case "/repos/org/restore":
			return makeMockGHResp(req, 200, `{"id":89001,"full_name":"org/restore","private":false}`, hdrs), nil
		case "/repos/org/restore/issues":
			switch p {
			case "initial":
				body, _ := json.Marshal([]map[string]any{
					{"number": 11, "state": "open", "title": "Issue 11", "updated_at": t1, "html_url": "https://github.com/org/restore/issues/11"},
					{"number": 10, "state": "open", "title": "Issue 10", "updated_at": t1, "html_url": "https://github.com/org/restore/issues/10"},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			case "after_restore":
				// Newest-first (desc): #14, #13, #12 (all new) plus already-existing unchanged #11, #10!
				body, _ := json.Marshal([]map[string]any{
					{"number": 11, "state": "open", "title": "Issue 11", "updated_at": t2, "html_url": "https://github.com/org/restore/issues/11"},
					{"number": 10, "state": "open", "title": "Issue 10", "updated_at": t2, "html_url": "https://github.com/org/restore/issues/10"},
					{"number": 14, "state": "open", "title": "Issue 14", "updated_at": t2, "html_url": "https://github.com/org/restore/issues/14"},
					{"number": 13, "state": "open", "title": "Issue 13", "updated_at": t2, "html_url": "https://github.com/org/restore/issues/13"},
					{"number": 12, "state": "open", "title": "Issue 12", "updated_at": t2, "html_url": "https://github.com/org/restore/issues/12"},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			case "close_10":
				body, _ := json.Marshal([]map[string]any{
					{"number": 10, "state": "closed", "state_reason": "completed", "title": "Issue 10", "updated_at": t3, "html_url": "https://github.com/org/restore/issues/10"},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			default: // reopen_10
				body, _ := json.Marshal([]map[string]any{
					{"number": 10, "state": "open", "state_reason": "reopened", "title": "Issue 10", "updated_at": t4, "html_url": "https://github.com/org/restore/issues/10"},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			}
		default:
			return makeMockGHResp(req, 200, `[]`, hdrs), nil
		}
	})

	cfg := map[string]any{
		"repos":                        []string{"org/restore"},
		"include_issues":               true,
		"include_pull_requests":        false,
		"include_releases":             false,
		"max_initial_items_per_stream": 2,
	}
	h, inst1 := installRealOfficialGitHubSource(t, transport, cfg, nil)

	// 1. Initial sync -> #10 & #11 ingested.
	s1, err := h.mgr.SyncNow(ctx, inst1.InstanceID)
	if err != nil || s1.Committed != 2 {
		t.Fatalf("initial sync failed: s=%+v err=%v", s1, err)
	}

	// Human triages Issue #10 with custom labels & summary.
	entsBefore, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst1.InstanceID})
	if err != nil || len(entsBefore.Entities) != 2 {
		t.Fatalf("EntityList before uninstall: len=%d err=%v", len(entsBefore.Entities), err)
	}
	var origEnt10ID string
	for _, e := range entsBefore.Entities {
		if e.EntityKey == "github:89001:issue:10" {
			origEnt10ID = e.ID
			if _, err := h.store.EntityTriage(ctx, domain.EntityTriageInput{
				EntityID:         e.ID,
				TriageStatus:     domain.TriageStatusTriaged,
				Actor:            domain.TriageActorHuman,
				ExpectedRevision: e.TriageRevision,
				Summary:          domain.Set("Persists across reinstall"),
				Labels:           domain.Set([]string{"long-lived"}),
			}); err != nil {
				t.Fatalf("EntityTriage(#10): %v", err)
			}
		}
	}

	// 2. Uninstall inst1 -> source tombstoned, checkpoint & KV cleared!
	if err := h.mgr.UninstallPlugin(ctx, inst1.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin(inst1): %v", err)
	}
	if _, found, err := h.store.SourceCheckpointGet(ctx, inst1.InstanceID); err != nil || found {
		t.Fatalf("checkpoint should be cleared on uninstall: found=%v err=%v", found, err)
	}

	// 3. Reinstall with NEW instance_id and RestoreSourceKey=inst1.InstanceID!
	artPath, err := h.mgr.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin: %v", err)
	}
	preview, err := h.mgr.PreviewArtifact(artPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst2, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		DisplayName:            "Restored GitHub Source",
		ArtifactPath:           artPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 cfg,
		Paused:                 true,
		RestoreSourceKey:       inst1.InstanceID,
	})
	if err != nil {
		t.Fatalf("InstallPlugin(RestoreSourceKey): %v", err)
	}
	if inst2.InstanceID == inst1.InstanceID {
		t.Fatalf("expected brand-new instance_id on reinstall, got same %q", inst2.InstanceID)
	}

	// 4. First sync after restore (NO checkpoint!) ->
	//    - #10 & #11 already exist and unchanged -> 0 duplicates AND do NOT consume max_initial_items_per_stream=2!
	//    - #14 & #13 are truly new -> 2 committed (#12 capped by max_initial_items_per_stream=2)!
	mu.Lock()
	phase = "after_restore"
	mu.Unlock()
	sRestore, err := h.mgr.SyncNow(ctx, inst2.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow after restore failed: %v", err)
	}
	if sRestore.Committed != 2 {
		t.Fatalf("restore sync expected Committed=2 (only new #14,#13; zero dupes for #10,#11), got %+v", sRestore)
	}
	snapRestore, err := h.store.LookupEntitiesByBoundInstance(ctx, inst2.InstanceID, []string{
		"github:89001:issue:10",
		"github:89001:issue:11",
		"github:89001:issue:12",
		"github:89001:issue:13",
		"github:89001:issue:14",
	}, nil)
	if err != nil {
		t.Fatalf("LookupEntitiesByBoundInstance after restore: %v", err)
	}
	if snapRestore["github:89001:issue:10"].Seq != 1 || snapRestore["github:89001:issue:11"].Seq != 1 {
		t.Fatalf("#10 and #11 must NOT duplicate (seq must stay 1): %+v", snapRestore)
	}
	if snapRestore["github:89001:issue:14"].Seq != 1 || snapRestore["github:89001:issue:13"].Seq != 1 {
		t.Fatalf("new #14 and #13 should both be ingested since existing entities must not consume initial cap: %+v", snapRestore)
	}
	if _, has12 := snapRestore["github:89001:issue:12"]; has12 {
		t.Fatalf("#12 should have been capped by max_initial_items_per_stream=2: %+v", snapRestore)
	}

	// 5. Close and reopen #10 under inst2 -> attaches to ORIGINAL entity ID with seq=2 -> seq=3 and preserves human triage!
	mu.Lock()
	phase = "close_10"
	mu.Unlock()
	sClose, err := h.mgr.SyncNow(ctx, inst2.InstanceID)
	if err != nil || sClose.Committed != 1 {
		t.Fatalf("close #10 after restore failed: s=%+v err=%v", sClose, err)
	}
	mu.Lock()
	phase = "reopen_10"
	mu.Unlock()
	sReopen, err := h.mgr.SyncNow(ctx, inst2.InstanceID)
	if err != nil || sReopen.Committed != 1 {
		t.Fatalf("reopen #10 after restore failed: s=%+v err=%v", sReopen, err)
	}

	eg10, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: origEnt10ID})
	if err != nil {
		t.Fatalf("EntityGet(origEnt10ID): %v", err)
	}
	if eg10.Entity.ObservationSeq != 3 || eg10.Entity.ObservedState != "open" || len(eg10.Observations) != 3 {
		t.Fatalf("expected original entity #10 at seq=3 open (3 obs), got ent=%+v obs=%d", eg10.Entity, len(eg10.Observations))
	}
	if eg10.Entity.Summary == nil || *eg10.Entity.Summary != "Persists across reinstall" || len(eg10.Entity.Labels) != 1 || eg10.Entity.Labels[0] != "long-lived" {
		t.Fatalf("human labels/summary lost after restore+reopen: summary=%v labels=%v", eg10.Entity.Summary, eg10.Entity.Labels)
	}
}

func strPtr(s string) *string { return &s }
