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
	t.Parallel()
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
		const totalPerStream = 260
		const pageSize = 100
		pageBounds := func(req *http.Request) (int, int, int) {
			page := 1
			if rawPage := req.URL.Query().Get("page"); rawPage != "" {
				if parsed, err := strconv.Atoi(rawPage); err == nil && parsed > 0 {
					page = parsed
				}
			}
			start := (page - 1) * pageSize
			if start > totalPerStream {
				start = totalPerStream
			}
			end := start + pageSize
			if end > totalPerStream {
				end = totalPerStream
			}
			return page, start, end
		}
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4800"}
			if phase == "bulk" {
				// Use realistic anonymous-mode rate-limit header (requestBudget=16) with per_page=100 pagination
				// so each SyncNow yields cleanly between pages well within the 30s manifest timeout even under -race on slow CI runners.
				hdrs = map[string]string{"X-RateLimit-Limit": "60", "X-RateLimit-Remaining": "50"}
			}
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
					page, start, end := pageBounds(req)
					items := make([]map[string]any, 0, end-start)
					for i := start; i < end; i++ {
						items = append(items, map[string]any{
							"number": i + 1, "state": "open", "title": fmt.Sprintf("Issue %d", i+1),
							"updated_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", r, i+1),
						})
					}
					if end < totalPerStream {
						nextQ := req.URL.Query()
						nextQ.Set("page", strconv.Itoa(page+1))
						hdrs["Link"] = fmt.Sprintf(`<https://api.github.com/repositories/%d/issues?%s>; rel="next"`, repoID, nextQ.Encode())
					}
					b, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/pulls" || req.URL.Path == fmt.Sprintf("/repositories/%d/pulls", repoID) {
					if phase != "bulk" {
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					page, start, end := pageBounds(req)
					items := make([]map[string]any, 0, end-start)
					for i := start; i < end; i++ {
						items = append(items, map[string]any{
							"number": i + 1, "state": "open", "draft": false, "title": fmt.Sprintf("PR %d", i+1),
							"updated_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":   fmt.Sprintf("https://github.com/%s/pull/%d", r, i+1),
						})
					}
					if end < totalPerStream {
						nextQ := req.URL.Query()
						nextQ.Set("page", strconv.Itoa(page+1))
						hdrs["Link"] = fmt.Sprintf(`<https://api.github.com/repositories/%d/pulls?%s>; rel="next"`, repoID, nextQ.Encode())
					}
					b, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/releases" || req.URL.Path == fmt.Sprintf("/repositories/%d/releases", repoID) {
					if phase != "bulk" {
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					page, start, end := pageBounds(req)
					items := make([]map[string]any, 0, end-start)
					for i := start; i < end; i++ {
						relID := repoID*1000 + i + 1
						items = append(items, map[string]any{
							"id": relID, "tag_name": fmt.Sprintf("v1.0.%d", i+1), "name": fmt.Sprintf("v1.0.%d", i+1),
							"draft": false, "prerelease": false,
							"published_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"created_at":   now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":     fmt.Sprintf("https://github.com/%s/releases/tag/v1.0.%d", r, i+1),
						})
					}
					if end < totalPerStream {
						nextQ := req.URL.Query()
						nextQ.Set("page", strconv.Itoa(page+1))
						hdrs["Link"] = fmt.Sprintf(`<https://api.github.com/repositories/%d/releases?%s>; rel="next"`, repoID, nextQ.Encode())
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
		for round := 0; round < 10; round++ {
			s, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("bulk round %d failed: %v", round+1, err)
			}
			totalCommitted += s.Committed
			if s.NextDelay == 3600*time.Second {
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

// TestOfficialGitHubSourceV120R1B1TransitionalMsgEntitiesConsolidation verifies R1:
//   - On a real v3->v4 migrated database, before upgrading to v1.2.0, simulate B1-era v1.1.0 Legacy
//     CommitSourceBatch writes (which create msg:<id> transition entities):
//   - Scenario A: Brand-new B1-era Issue #12 (2 observations + human triage/labels/summary)
//   - Scenario B: Existing v3-migrated Issue #10 (with human_dismiss_protected=1) receives a B1-era
//     legacy update message as msg:<id>
//   - ReauthorizePlugin upgrading postperch.github-source to v1.2.0 atomically consolidates both
//     Scenario A and Scenario B with ZERO new events, ZERO watermark bump, clean PRAGMA foreign_key_check,
//     exact idempotency on repeat call, and ZERO duplicate entities/messages on subsequent unchanged sync.
//   - Also verifies store.Open idempotently consolidates any remaining msg:% GitHub transition entities.
func TestOfficialGitHubSourceV120R1B1TransitionalMsgEntitiesConsolidation(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-40 * time.Minute)
	t2 := now.Add(-20 * time.Minute)
	t3 := now.Add(-10 * time.Minute)
	t1ISO := t1.Format(time.RFC3339)
	t2ISO := t2.Format(time.RFC3339)
	t3ISO := t3.Format(time.RFC3339)

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "desktop-r1-b1-transition.sqlite")
	catalogRoot := filepath.Join(tmpDir, "catalog")
	v110Dir := filepath.Join(catalogRoot, "postperch.github-source", "v110-r1")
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
		t.Fatalf("write v110Src: %v", err)
	}
	v110Manifest, err := plugins.ParseEmbeddedManifest([]byte(v110Src))
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	v110Cfg := map[string]any{
		"repos":                 []string{"org/r1mig"},
		"include_issues":        true,
		"include_pull_requests": false,
		"include_releases":      false,
		"tracked_close_action":  "notify",
	}
	v110Approval, err := plugins.NewApprovalRecord(v110Manifest, []byte(v110Src), v110Cfg, t1)
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	v110ManifestJSON, _ := json.Marshal(v110Manifest)
	v110ApprovalJSON, _ := json.Marshal(v110Approval)
	v110CfgJSON, _ := json.Marshal(v110Cfg)

	const (
		instID = "inst-gh-r1"
		repoID = 88101
	)
	h10Open := sha256Hex12(`{"k":"issue","s":"open","r":"","ti":"V3 Issue #10","lb":[]}`)
	h10Closed := sha256Hex12(`{"k":"issue","s":"closed","r":"completed","ti":"V3 Issue #10","lb":[]}`)
	h12Open := sha256Hex12(`{"k":"issue","s":"open","r":"","ti":"B1 Issue #12","lb":["bug"]}`)
	h12Closed := sha256Hex12(`{"k":"issue","s":"closed","r":"not_planned","ti":"B1 Issue #12","lb":["bug"]}`)
	h13Open := sha256Hex12(`{"k":"issue","s":"open","r":"","ti":"Open-Hook Issue #13","lb":[]}`)

	// 1. Seed authentic v3 DB with Issue #10 (human-archived + protected).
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
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO plugin_instances (
			instance_id, plugin_id, kind, display_name, artifact_path,
			approved_sha256, approved_manifest_json, approval_record_json,
			config_json, enabled, paused, status, created_at, updated_at
		) VALUES (?, 'postperch.github-source', 'source', 'GitHub B1 Transition', ?, ?, ?, ?, ?, 1, 1, 'idle', ?, ?)
	`, instID, v110Path, v110Approval.ArtifactHash, string(v110ManifestJSON), string(v110ApprovalJSON), string(v110CfgJSON), t1ISO, t1ISO); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 instance: %v", err)
	}
	cpV110, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"repos": map[string]any{
			"org/r1mig": map[string]any{
				"repo_id":   repoID,
				"full_name": "org/r1mig",
				"issues": map[string]any{
					"watermark":     t1ISO,
					"history_floor": now.Add(-24 * time.Hour).Format(time.RFC3339),
					"scan_anchor":   t1ISO,
					"items": map[string]any{
						"10": map[string]any{"h": h10Open, "t": t1.UnixMilli(), "c": false, "ls": "o", "u": t1.Unix(), "k": 0},
					},
				},
				"pulls":    map[string]any{"watermark": t1ISO, "items": map[string]any{}},
				"releases": map[string]any{"watermark": t1ISO, "items": map[string]any{}},
			},
		},
	})
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO source_checkpoints (instance_id, revision, checkpoint_json, updated_at)
		VALUES (?, 1, ?, ?)
	`, instID, string(cpV110), t1ISO); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 checkpoint: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO messages (
			id, source_id, external_id, kind, title, content, content_type,
			received_at, original_url, metadata_json,
			read_status, triage_status, labels_json, summary, triaged_by, triaged_at, triage_revision
		) VALUES (
			'm-v3-10', ?, ?, 'github.issue', 'V3 Issue #10', 'body 10', 'text/markdown',
			?, 'https://github.com/org/r1mig/issues/10', '{"repo_id":88101,"stream":"issues","number":10,"state":"open"}',
			'read', 'archived', '["v3-human"]', 'v3 human note', 'human', ?, 2
		)
	`, instID, fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:%s", repoID, t1.Unix(), h10Open), t1ISO, t1ISO); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 msg #10: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v3 DB: %v", err)
	}

	// 2. Open with store.Open -> real v3->v4 migration runs (Issue #10 becomes canonical github:88101:issue:10).
	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open(v3->v4): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 3. Simulate B1-era Legacy CommitSourceBatch writes BEFORE upgrading to v1.2.0:
	//    - Scenario A: brand-new Issue #12 (2 observations: open at t2, closed:not_planned at t3) -> creates msg:<id> entities
	//    - Scenario B: existing Issue #10 receives a B1-era close update at t2 -> creates msg:<id> alongside github:88101:issue:10!
	cpB1, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"repos": map[string]any{
			"org/r1mig": map[string]any{
				"repo_id":   repoID,
				"full_name": "org/r1mig",
				"issues": map[string]any{
					"watermark":     t3ISO,
					"history_floor": now.Add(-24 * time.Hour).Format(time.RFC3339),
					"scan_anchor":   t3ISO,
					"items": map[string]any{
						"10": map[string]any{"h": h10Closed, "t": t2.UnixMilli(), "c": true, "ls": "c", "u": t2.Unix(), "k": 0},
						"12": map[string]any{"h": h12Closed, "t": t3.UnixMilli(), "c": true, "ls": "cn", "u": t3.Unix(), "k": 0},
					},
				},
				"pulls":    map[string]any{"watermark": t3ISO, "items": map[string]any{}},
				"releases": map[string]any{"watermark": t3ISO, "items": map[string]any{}},
			},
		},
	})
	expRev1 := int64(1)
	if _, err := st.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID: instID,
		Messages: []domain.MessageCreateInput{
			{
				SourceID:    instID,
				ExternalID:  fmt.Sprintf("github:%d:issue:12:e1:u%d:k0:%s", repoID, t2.Unix(), h12Open),
				Kind:        "github.issue",
				Title:       "B1 Issue #12",
				Content:     "b1 open",
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: strPtr("https://github.com/org/r1mig/issues/12"),
				Metadata:    json.RawMessage(`{"repo_id":88101,"stream":"issues","number":12,"state":"open"}`),
			},
			{
				SourceID:    instID,
				ExternalID:  fmt.Sprintf("github:%d:issue:12:e1:u%d:k0:%s", repoID, t3.Unix(), h12Closed),
				Kind:        "github.issue",
				Title:       "B1 Issue #12",
				Content:     "b1 closed",
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: strPtr("https://github.com/org/r1mig/issues/12"),
				Metadata:    json.RawMessage(`{"repo_id":88101,"stream":"issues","number":12,"state":"closed","state_reason":"not_planned"}`),
			},
			{
				SourceID:    instID,
				ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:%s", repoID, t2.Unix(), h10Closed),
				Kind:        "github.issue",
				Title:       "V3 Issue #10",
				Content:     "b1 closed update for #10",
				ContentType: domain.ContentTypeMarkdown,
				OriginalURL: strPtr("https://github.com/org/r1mig/issues/10"),
				Metadata:    json.RawMessage(`{"repo_id":88101,"stream":"issues","number":10,"state":"closed","state_reason":"completed"}`),
			},
		},
		CheckpointJSON:   cpB1,
		HasCheckpoint:    true,
		ExpectedRevision: &expRev1,
	}); err != nil {
		t.Fatalf("Legacy CommitSourceBatch B1 writes: %v", err)
	}

	// Human triages one of the B1-era msg:<id> entities for Issue #12 to verify human triage preservation.
	entsPreUpgrade, err := st.EntityList(ctx, domain.EntityListInput{SourceKey: strPtr(instID)})
	if err != nil {
		t.Fatalf("EntityList pre-upgrade: %v", err)
	}
	if len(entsPreUpgrade.Entities) != 4 {
		t.Fatalf("expected 4 entities pre-upgrade (1 canonical #10 + 3 legacy msg: rows), got %d", len(entsPreUpgrade.Entities))
	}
	var triagedB1Entity bool
	for _, e := range entsPreUpgrade.Entities {
		if strings.HasPrefix(e.EntityKey, "msg:") && e.HeadTitle == "B1 Issue #12" && !triagedB1Entity {
			if _, err := st.EntityTriage(ctx, domain.EntityTriageInput{
				EntityID:         e.ID,
				TriageStatus:     domain.TriageStatusTriaged,
				Actor:            domain.TriageActorHuman,
				ExpectedRevision: e.TriageRevision,
				Summary:          domain.Set("b1 human note"),
				Labels:           domain.Set([]string{"b1-human"}),
			}); err != nil {
				t.Fatalf("EntityTriage B1 #12: %v", err)
			}
			triagedB1Entity = true
		}
	}
	if !triagedB1Entity {
		t.Fatalf("failed to find B1 msg: entity for Issue #12 to triage")
	}

	// Record event count and inbox watermark right before ReauthorizePlugin upgrade.
	evLimit := 100
	wmBeforeUpgrade, err := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if err != nil {
		t.Fatalf("GetResourceWatermark pre-upgrade: %v", err)
	}
	evBeforeUpgrade, err := st.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})
	if err != nil {
		t.Fatalf("EventList pre-upgrade: %v", err)
	}

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		switch req.URL.Path {
		case "/repos/org/r1mig":
			return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"org/r1mig","private":false}`, repoID), hdrs), nil
		case "/repos/org/r1mig/issues":
			// Upstream matches the exact post-B1 states of #10 (closed:completed) and #12 (closed:not_planned)!
			body, _ := json.Marshal([]map[string]any{
				{
					"number": 10, "state": "closed", "state_reason": "completed", "title": "V3 Issue #10",
					"updated_at": t2ISO, "html_url": "https://github.com/org/r1mig/issues/10",
					"labels": []map[string]any{}, "user": map[string]any{"login": "alice", "type": "User"},
				},
				{
					"number": 12, "state": "closed", "state_reason": "not_planned", "title": "B1 Issue #12",
					"updated_at": t3ISO, "html_url": "https://github.com/org/r1mig/issues/12",
					"labels": []map[string]any{{"name": "bug"}}, "user": map[string]any{"login": "alice", "type": "User"},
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

	// 4. Upgrade v1.1.0 -> v1.2.0 via ReauthorizePlugin -> MUST atomically consolidate all B1 msg: entities!
	v120Path, err := mgr.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin: %v", err)
	}
	v120Preview, err := mgr.PreviewArtifact(v120Path, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	if _, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instID,
		NewArtifactPath:        v120Path,
		ExpectedArtifactSHA256: v120Preview.ArtifactSHA256,
		ExpectedManifestHash:   v120Preview.ManifestHash,
	}); err != nil {
		t.Fatalf("ReauthorizePlugin: %v", err)
	}

	// Verify ZERO events and ZERO watermark bump during upgrade consolidation!
	wmAfterUpgrade, _ := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	evAfterUpgrade, _ := st.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})
	if wmAfterUpgrade != wmBeforeUpgrade || len(evAfterUpgrade.Events) != len(evBeforeUpgrade.Events) {
		t.Fatalf("upgrade consolidation must NOT emit events or advance watermark: wm %d->%d ev %d->%d",
			wmBeforeUpgrade, wmAfterUpgrade, len(evBeforeUpgrade.Events), len(evAfterUpgrade.Events))
	}

	// Verify ONLY 2 canonical entities exist (zero residual msg: rows) and human triage + protection preserved!
	entsPostUpgrade, err := st.EntityList(ctx, domain.EntityListInput{SourceKey: strPtr(instID)})
	if err != nil {
		t.Fatalf("EntityList post-upgrade: %v", err)
	}
	if len(entsPostUpgrade.Entities) != 2 {
		t.Fatalf("expected exactly 2 consolidated canonical entities (#10 and #12), got %d: %+v", len(entsPostUpgrade.Entities), entsPostUpgrade.Entities)
	}
	byKey := map[string]domain.EntityListItem{}
	for _, e := range entsPostUpgrade.Entities {
		if strings.HasPrefix(e.EntityKey, "msg:") {
			t.Fatalf("found unconsolidated legacy msg: entity after upgrade: %+v", e)
		}
		byKey[e.EntityKey] = e
	}
	ent10, ok10 := byKey[fmt.Sprintf("github:%d:issue:10", repoID)]
	ent12, ok12 := byKey[fmt.Sprintf("github:%d:issue:12", repoID)]
	if !ok10 || !ok12 {
		t.Fatalf("missing canonical entities after consolidation: keys=%+v", byKey)
	}
	if ent10.ObservationSeq != 2 || !ent10.HumanDismissProtected || ent10.TriageStatus != domain.TriageStatusArchived ||
		ent10.Summary == nil || *ent10.Summary != "v3 human note" || len(ent10.Labels) != 1 || ent10.Labels[0] != "v3-human" {
		t.Fatalf("Scenario B (#10) consolidation corrupted state/human protection: %+v", ent10)
	}
	if ent12.ObservationSeq != 2 || !ent12.HumanDismissProtected || ent12.TriageStatus != domain.TriageStatusTriaged ||
		ent12.Summary == nil || *ent12.Summary != "b1 human note" || len(ent12.Labels) != 1 || ent12.Labels[0] != "b1-human" {
		t.Fatalf("Scenario A (#12) consolidation corrupted state/human triage: %+v", ent12)
	}
	eg10, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ent10.ID})
	if err != nil || len(eg10.Observations) != 2 {
		t.Fatalf("EntityGet(#10): obs=%d err=%v", len(eg10.Observations), err)
	}
	eg12, err := st.EntityGet(ctx, domain.EntityGetInput{EntityID: ent12.ID})
	if err != nil || len(eg12.Observations) != 2 {
		t.Fatalf("EntityGet(#12): obs=%d err=%v", len(eg12.Observations), err)
	}

	// Verify strict idempotency: reopening via store.Open is a zero-change no-op!
	stIdem, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("idempotency store.Open failed: %v", err)
	}
	if err := stIdem.Close(); err != nil {
		t.Fatalf("idempotency store.Close failed: %v", err)
	}

	// Verify PRAGMA foreign_key_check reports 0 violations!
	verifyDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open fk check: %v", err)
	}
	fkRows, err := verifyDB.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		_ = verifyDB.Close()
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	if fkRows.Next() {
		_ = fkRows.Close()
		_ = verifyDB.Close()
		t.Fatalf("PRAGMA foreign_key_check found foreign key violation after consolidation!")
	}
	_ = fkRows.Close()
	_ = verifyDB.Close()

	// 5. Run first v1.2.0 sync on unchanged upstream -> MUST produce ZERO duplicate messages & ZERO new entities!
	s1, err := mgr.SyncNow(ctx, instID)
	if err != nil {
		t.Fatalf("v1.2.0 SyncNow after consolidation failed: %v", err)
	}
	if s1.Committed != 0 {
		t.Fatalf("v1.2.0 SyncNow on unchanged consolidated entities expected Committed=0, got %+v", s1)
	}
	entsPostSync, err := st.EntityList(ctx, domain.EntityListInput{SourceKey: strPtr(instID)})
	if err != nil || len(entsPostSync.Entities) != 2 {
		t.Fatalf("expected still exactly 2 entities after unchanged sync, got %d err=%v", len(entsPostSync.Entities), err)
	}

	// 6. Also verify store.Open idempotently consolidates any remaining msg:% GitHub transition entity on open.
	if _, err := st.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID: instID,
		Messages: []domain.MessageCreateInput{
			{
				SourceID:    instID,
				ExternalID:  fmt.Sprintf("github:%d:issue:13:e1:u%d:k0:%s", repoID, t3.Unix(), h13Open),
				Kind:        "github.issue",
				Title:       "Open-Hook Issue #13",
				Content:     "open hook body",
				ContentType: domain.ContentTypeMarkdown,
				Metadata:    json.RawMessage(`{"repo_id":88101,"stream":"issues","number":13,"state":"open"}`),
			},
		},
	}); err != nil {
		t.Fatalf("seed legacy msg: for store.Open check: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close before reopen: %v", err)
	}
	stReopen, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open reopen: %v", err)
	}
	t.Cleanup(func() { _ = stReopen.Close() })
	snap13, err := stReopen.LookupEntitiesByBoundInstance(ctx, instID, []string{fmt.Sprintf("github:%d:issue:13", repoID)}, nil)
	if err != nil || snap13[fmt.Sprintf("github:%d:issue:13", repoID)].Seq != 1 || snap13[fmt.Sprintf("github:%d:issue:13", repoID)].State != "open" {
		t.Fatalf("store.Open failed to consolidate legacy msg: entity #13: snap=%+v err=%v", snap13, err)
	}
}

// TestOfficialGitHubSourceV120R2RestoreCapDoesNotTruncateTrackedEntitiesCrossPage verifies R2:
//   - RestoreSourceKey reinstall (no checkpoint) with max_initial_items_per_stream=2 across ALL 3 streams
//     (Issues, PRs, Releases)
//   - Page 1 has 3 brand-new items (filling cap=2 on Page 1 and skipping the 3rd new item) + Link -> Page 2
//   - Page 2 (still inside lookback window) has a 4th new item (skipped!) PLUS previously tracked entities
//     whose states changed (Issue #10 closed, PR #20 merged, Release 3001 promoted from prerelease -> published)
//   - Verifies: strictly 2 new entities per stream created AND all 3 Page-2 tracked entities accurately emit
//     seq=2 updates (terminal / lifecycle_other) with ZERO dropped signals, and subsequent incremental sync
//     does NOT backfill the capped new items!
func TestOfficialGitHubSourceV120R2RestoreCapDoesNotTruncateTrackedEntitiesCrossPage(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-40 * time.Minute).Format(time.RFC3339)
	t2a := now.Add(-10 * time.Minute).Format(time.RFC3339)
	t2b := now.Add(-11 * time.Minute).Format(time.RFC3339)
	t2c := now.Add(-12 * time.Minute).Format(time.RFC3339)
	t2d := now.Add(-13 * time.Minute).Format(time.RFC3339)
	t2e := now.Add(-14 * time.Minute).Format(time.RFC3339)

	const (
		repoName = "org/r2restore"
		repoID   = 89201
	)
	var (
		mu    sync.Mutex
		phase = "initial"
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		mu.Lock()
		p := phase
		mu.Unlock()
		page := req.URL.Query().Get("page")

		switch req.URL.Path {
		case "/repos/" + repoName:
			return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"%s","private":false}`, repoID, repoName), hdrs), nil

		case "/repos/" + repoName + "/issues", fmt.Sprintf("/repositories/%d/issues", repoID):
			if p == "initial" {
				b, _ := json.Marshal([]map[string]any{
					{"number": 10, "state": "open", "title": "Tracked Issue #10", "updated_at": t1, "html_url": "https://github.com/org/r2restore/issues/10"},
				})
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}
			if p == "restore" {
				if page == "" || page == "1" {
					sinceVal := req.URL.Query().Get("since")
					hdrs["Link"] = fmt.Sprintf(
						`<https://api.github.com/repositories/%d/issues?state=all&sort=updated&direction=desc&per_page=100&since=%s&page=2>; rel="next"`,
						repoID, sinceVal,
					)
					b, _ := json.Marshal([]map[string]any{
						{"number": 104, "state": "open", "title": "New Issue #104", "updated_at": t2a, "html_url": "https://github.com/org/r2restore/issues/104"},
						{"number": 103, "state": "open", "title": "New Issue #103", "updated_at": t2b, "html_url": "https://github.com/org/r2restore/issues/103"},
						{"number": 102, "state": "open", "title": "Capped New Issue #102", "updated_at": t2c, "html_url": "https://github.com/org/r2restore/issues/102"},
					})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				// Page 2: another capped new item #101 + tracked Issue #10 now CLOSED!
				b, _ := json.Marshal([]map[string]any{
					{"number": 101, "state": "open", "title": "Capped New Issue #101", "updated_at": t2d, "html_url": "https://github.com/org/r2restore/issues/101"},
					{"number": 10, "state": "closed", "state_reason": "completed", "title": "Tracked Issue #10", "updated_at": t2e, "html_url": "https://github.com/org/r2restore/issues/10"},
				})
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}
			// Incremental check: server returns capped #102/#101 too -> must NOT backfill!
			b, _ := json.Marshal([]map[string]any{
				{"number": 101, "state": "open", "title": "Capped New Issue #101", "updated_at": t2d, "html_url": "https://github.com/org/r2restore/issues/101"},
				{"number": 102, "state": "open", "title": "Capped New Issue #102", "updated_at": t2c, "html_url": "https://github.com/org/r2restore/issues/102"},
				{"number": 103, "state": "open", "title": "New Issue #103", "updated_at": t2b, "html_url": "https://github.com/org/r2restore/issues/103"},
				{"number": 104, "state": "open", "title": "New Issue #104", "updated_at": t2a, "html_url": "https://github.com/org/r2restore/issues/104"},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil

		case "/repos/" + repoName + "/pulls", fmt.Sprintf("/repositories/%d/pulls", repoID):
			if p == "initial" {
				b, _ := json.Marshal([]map[string]any{
					{"number": 20, "state": "open", "draft": false, "title": "Tracked PR #20", "updated_at": t1, "html_url": "https://github.com/org/r2restore/pull/20"},
				})
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}
			if p == "restore" {
				if page == "" || page == "1" {
					hdrs["Link"] = fmt.Sprintf(
						`<https://api.github.com/repositories/%d/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2>; rel="next"`,
						repoID,
					)
					b, _ := json.Marshal([]map[string]any{
						{"number": 204, "state": "open", "draft": false, "title": "New PR #204", "updated_at": t2a, "html_url": "https://github.com/org/r2restore/pull/204"},
						{"number": 203, "state": "open", "draft": false, "title": "New PR #203", "updated_at": t2b, "html_url": "https://github.com/org/r2restore/pull/203"},
						{"number": 202, "state": "open", "draft": false, "title": "Capped PR #202", "updated_at": t2c, "html_url": "https://github.com/org/r2restore/pull/202"},
					})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				b, _ := json.Marshal([]map[string]any{
					{"number": 201, "state": "open", "draft": false, "title": "Capped PR #201", "updated_at": t2d, "html_url": "https://github.com/org/r2restore/pull/201"},
					{"number": 20, "state": "closed", "draft": false, "merged_at": t2e, "title": "Tracked PR #20", "updated_at": t2e, "html_url": "https://github.com/org/r2restore/pull/20"},
				})
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}
			return makeMockGHResp(req, 200, `[]`, hdrs), nil

		case "/repos/" + repoName + "/releases", fmt.Sprintf("/repositories/%d/releases", repoID):
			if p == "initial" {
				b, _ := json.Marshal([]map[string]any{
					{"id": 3001, "tag_name": "v1.0.0-rc.1", "name": "v1.0.0-rc.1", "draft": false, "prerelease": true, "published_at": t1, "created_at": t1, "html_url": "https://github.com/org/r2restore/releases/tag/v1.0.0-rc.1"},
				})
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}
			if p == "restore" {
				if page == "" || page == "1" {
					hdrs["Link"] = fmt.Sprintf(
						`<https://api.github.com/repositories/%d/releases?per_page=100&page=2>; rel="next"`,
						repoID,
					)
					b, _ := json.Marshal([]map[string]any{
						{"id": 3005, "tag_name": "v1.4.0", "name": "v1.4.0", "draft": false, "prerelease": false, "published_at": t2a, "created_at": t2a, "html_url": "https://github.com/org/r2restore/releases/tag/v1.4.0"},
						{"id": 3004, "tag_name": "v1.3.0", "name": "v1.3.0", "draft": false, "prerelease": false, "published_at": t2b, "created_at": t2b, "html_url": "https://github.com/org/r2restore/releases/tag/v1.3.0"},
						{"id": 3003, "tag_name": "v1.2.0", "name": "v1.2.0", "draft": false, "prerelease": false, "published_at": t2c, "created_at": t2c, "html_url": "https://github.com/org/r2restore/releases/tag/v1.2.0"},
					})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				b, _ := json.Marshal([]map[string]any{
					{"id": 3002, "tag_name": "v1.1.0", "name": "v1.1.0", "draft": false, "prerelease": false, "published_at": t2d, "created_at": t2d, "html_url": "https://github.com/org/r2restore/releases/tag/v1.1.0"},
					{"id": 3001, "tag_name": "v1.0.0", "name": "v1.0.0", "draft": false, "prerelease": false, "published_at": t2e, "created_at": t2e, "html_url": "https://github.com/org/r2restore/releases/tag/v1.0.0"},
				})
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}
			return makeMockGHResp(req, 200, `[]`, hdrs), nil

		default:
			return makeMockGHResp(req, 404, `{}`, hdrs), nil
		}
	})

	cfg := map[string]any{
		"repos":                        []string{repoName},
		"include_issues":               true,
		"include_pull_requests":        true,
		"include_releases":             true,
		"include_prereleases":          true,
		"max_initial_items_per_stream": 2,
	}
	h, inst1 := installRealOfficialGitHubSource(t, transport, cfg, nil)

	// 1. Seed 1 tracked entity in each stream (#10, #20, release 3001).
	s1, err := h.mgr.SyncNow(ctx, inst1.InstanceID)
	if err != nil || s1.Committed != 3 {
		t.Fatalf("initial seed failed: s=%+v err=%v", s1, err)
	}

	// 2. Uninstall & reinstall with RestoreSourceKey.
	if err := h.mgr.UninstallPlugin(ctx, inst1.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin: %v", err)
	}
	artPath, err := h.mgr.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin: %v", err)
	}
	preview, err := h.mgr.PreviewArtifact(artPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst2, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		DisplayName:            "Restored R2 Multi-Stream",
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

	// 3. Restored first sync -> MUST emit 2 new + 1 tracked transition per stream = 9 total!
	mu.Lock()
	phase = "restore"
	mu.Unlock()
	sRestore, err := h.mgr.SyncNow(ctx, inst2.InstanceID)
	if err != nil {
		t.Fatalf("restore SyncNow failed: %v", err)
	}
	if sRestore.Committed != 9 {
		t.Fatalf("expected 9 committed (6 capped new + 3 Page-2 tracked transitions), got %+v", sRestore)
	}

	snap, err := h.store.LookupEntitiesByBoundInstance(ctx, inst2.InstanceID, []string{
		fmt.Sprintf("github:%d:issue:10", repoID),
		fmt.Sprintf("github:%d:issue:104", repoID),
		fmt.Sprintf("github:%d:issue:103", repoID),
		fmt.Sprintf("github:%d:issue:102", repoID),
		fmt.Sprintf("github:%d:issue:101", repoID),
		fmt.Sprintf("github:%d:pr:20", repoID),
		fmt.Sprintf("github:%d:pr:204", repoID),
		fmt.Sprintf("github:%d:pr:203", repoID),
		fmt.Sprintf("github:%d:pr:202", repoID),
		fmt.Sprintf("github:%d:pr:201", repoID),
		fmt.Sprintf("github:%d:release:3001", repoID),
		fmt.Sprintf("github:%d:release:3005", repoID),
		fmt.Sprintf("github:%d:release:3004", repoID),
		fmt.Sprintf("github:%d:release:3003", repoID),
		fmt.Sprintf("github:%d:release:3002", repoID),
	}, nil)
	if err != nil {
		t.Fatalf("LookupEntitiesByBoundInstance: %v", err)
	}

	// Verify Page-2 tracked transitions were ALL captured (seq=2)!
	if snap[fmt.Sprintf("github:%d:issue:10", repoID)].State != "closed:completed" || snap[fmt.Sprintf("github:%d:issue:10", repoID)].Seq != 2 {
		t.Fatalf("Page-2 tracked Issue #10 close was truncated! got %+v", snap[fmt.Sprintf("github:%d:issue:10", repoID)])
	}
	if snap[fmt.Sprintf("github:%d:pr:20", repoID)].State != "merged" || snap[fmt.Sprintf("github:%d:pr:20", repoID)].Seq != 2 {
		t.Fatalf("Page-2 tracked PR #20 merge was truncated! got %+v", snap[fmt.Sprintf("github:%d:pr:20", repoID)])
	}
	if snap[fmt.Sprintf("github:%d:release:3001", repoID)].State != "published" || snap[fmt.Sprintf("github:%d:release:3001", repoID)].Seq != 2 {
		t.Fatalf("Page-2 tracked Release 3001 promotion was truncated! got %+v", snap[fmt.Sprintf("github:%d:release:3001", repoID)])
	}
	// Verify capped new items (#102, #101, #202, #201, 3003, 3002) were NOT created!
	for _, skippedKey := range []string{
		fmt.Sprintf("github:%d:issue:102", repoID),
		fmt.Sprintf("github:%d:issue:101", repoID),
		fmt.Sprintf("github:%d:pr:202", repoID),
		fmt.Sprintf("github:%d:pr:201", repoID),
		fmt.Sprintf("github:%d:release:3003", repoID),
		fmt.Sprintf("github:%d:release:3002", repoID),
	} {
		if _, leaked := snap[skippedKey]; leaked {
			t.Fatalf("capped new item %q should NOT have been created!", skippedKey)
		}
	}

	// 4. Subsequent incremental sync must NOT backfill capped issues #102/#101!
	mu.Lock()
	phase = "incremental"
	mu.Unlock()
	sInc, err := h.mgr.SyncNow(ctx, inst2.InstanceID)
	if err != nil || sInc.Committed != 0 {
		t.Fatalf("incremental sync after capped restore must not backfill, got s=%+v err=%v", sInc, err)
	}
}

// TestOfficialGitHubSourceV120R3ReleaseMetadataChangesRespectsSwitch verifies R3:
//   - Release lifecycle unchanged (published -> published) with tag_name metadata edit:
//   - notify_on_metadata_changes=false -> silent observed Entry (Committed=0, ObservedUpdated=1, Seq unchanged)
//   - notify_on_metadata_changes=true  -> emits change="update" (Committed=1, Seq=2)
func TestOfficialGitHubSourceV120R3ReleaseMetadataChangesRespectsSwitch(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-20 * time.Minute).Format(time.RFC3339)
	t2 := now.Add(-5 * time.Minute).Format(time.RFC3339)

	for _, notifyMeta := range []bool{false, true} {
		t.Run(fmt.Sprintf("notify_on_metadata_changes_%v", notifyMeta), func(t *testing.T) {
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
				case "/repos/org/r3rel":
					return makeMockGHResp(req, 200, `{"id":89301,"full_name":"org/r3rel","private":false}`, hdrs), nil
				case "/repos/org/r3rel/releases":
					tag := "v1.0.0"
					ts := t1
					if r == 2 {
						tag = "v1.0.0-renamed"
						ts = t2
					}
					b, _ := json.Marshal([]map[string]any{{
						"id": 4001, "tag_name": tag, "name": tag, "draft": false, "prerelease": false,
						"published_at": ts, "created_at": ts,
						"html_url": "https://github.com/org/r3rel/releases/tag/" + tag,
					}})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				default:
					return makeMockGHResp(req, 200, `[]`, hdrs), nil
				}
			})

			h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
				"repos":                      []string{"org/r3rel"},
				"include_issues":             false,
				"include_pull_requests":      false,
				"include_releases":           true,
				"notify_on_metadata_changes": notifyMeta,
			}, nil)

			s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil || s1.Committed != 1 {
				t.Fatalf("Round 1 failed: s=%+v err=%v", s1, err)
			}
			snap1, _ := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{"github:89301:release:4001"}, nil)
			hash1 := snap1["github:89301:release:4001"].Hash

			mu.Lock()
			round = 2
			mu.Unlock()
			s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("Round 2 failed: %v", err)
			}
			snap2, _ := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{"github:89301:release:4001"}, nil)
			ent2 := snap2["github:89301:release:4001"]

			if !notifyMeta {
				if s2.Committed != 0 || s2.ObservedUpdated != 1 || ent2.Seq != 1 || ent2.Hash == hash1 {
					t.Fatalf("notify_on_metadata_changes=false expected silent observed update (Committed=0, ObservedUpdated=1, Seq=1, new hash): s2=%+v ent2=%+v oldHash=%q", s2, ent2, hash1)
				}
			} else {
				if s2.Committed != 1 || ent2.Seq != 2 || ent2.Hash == hash1 {
					t.Fatalf("notify_on_metadata_changes=true expected emitted update (Committed=1, Seq=2): s2=%+v ent2=%+v", s2, ent2)
				}
				msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
				if len(msgs) != 1 || msgs[0].Change != domain.ObservationChangeUpdate {
					t.Fatalf("expected head message change=update, got %+v", msgs)
				}
			}
		})
	}
}

// TestOfficialGitHubSourceV120R4UnchangedSyncPersistsCheckpointSchemaV2 verifies R4:
//   - Authentic v3->v4 migrated DB with v1.1.0 full title+labels hash and ls="cn" (schema_version=1 + items)
//   - After upgrading to v1.2.0, first sync with 100% unchanged upstream data produces ZERO messages
//     and ZERO entity updates, YET STILL persists clean schema_version=2 checkpoint (clearing items) via CAS!
func TestOfficialGitHubSourceV120R4UnchangedSyncPersistsCheckpointSchemaV2(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute)
	t1ISO := t1.Format(time.RFC3339)

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "desktop-r4-cpv2.sqlite")
	catalogRoot := filepath.Join(tmpDir, "catalog")
	v110Dir := filepath.Join(catalogRoot, "postperch.github-source", "v110-r4")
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
		t.Fatalf("write v110Src: %v", err)
	}
	v110Manifest, err := plugins.ParseEmbeddedManifest([]byte(v110Src))
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	v110Cfg := map[string]any{
		"repos":                 []string{"org/r4cp"},
		"include_issues":        true,
		"include_pull_requests": false,
		"include_releases":      false,
		"tracked_close_action":  "notify",
	}
	v110Approval, err := plugins.NewApprovalRecord(v110Manifest, []byte(v110Src), v110Cfg, t1)
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	v110ManifestJSON, _ := json.Marshal(v110Manifest)
	v110ApprovalJSON, _ := json.Marshal(v110Approval)
	v110CfgJSON, _ := json.Marshal(v110Cfg)

	const (
		instID = "inst-gh-r4"
		repoID = 89401
	)
	// Exact v1.1.0 full title + sorted labels fingerprint with ls="cn" (closed:not_planned).
	fullV110Hash := sha256Hex12(`{"k":"issue","s":"closed","r":"not_planned","ti":"Unchanged v1.1.0 Issue","lb":["bug","wontfix"]}`)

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
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO plugin_instances (
			instance_id, plugin_id, kind, display_name, artifact_path,
			approved_sha256, approved_manifest_json, approval_record_json,
			config_json, enabled, paused, status, created_at, updated_at
		) VALUES (?, 'postperch.github-source', 'source', 'GitHub R4 CP', ?, ?, ?, ?, ?, 1, 1, 'idle', ?, ?)
	`, instID, v110Path, v110Approval.ArtifactHash, string(v110ManifestJSON), string(v110ApprovalJSON), string(v110CfgJSON), t1ISO, t1ISO); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 instance: %v", err)
	}
	legacyCPBytes, _ := json.Marshal(map[string]any{
		"schema_version":     1,
		"next_repo_index":    0,
		"sweep_remaining":    0,
		"sweep_pending":      []string{},
		"sweep_done_streams": map[string]any{},
		"sweep_failed_all":   false,
		"repos": map[string]any{
			"org/r4cp": map[string]any{
				"repo_id":              repoID,
				"full_name":            "org/r4cp",
				"baseline_epoch":       1,
				"backoff_until":        0,
				"consecutive_failures": 0,
				"issues": map[string]any{
					"watermark":     t1ISO,
					"resume":        nil,
					"history_floor": now.Add(-24 * time.Hour).Format(time.RFC3339),
					"scan_anchor":   t1ISO,
					"items": map[string]any{
						"10": map[string]any{"h": fullV110Hash, "t": t1.UnixMilli(), "c": true, "ls": "cn", "u": t1.Unix(), "k": 0},
					},
				},
				"pulls":    map[string]any{"watermark": t1ISO, "resume": nil, "items": map[string]any{}},
				"releases": map[string]any{"watermark": t1ISO, "resume": nil, "items": map[string]any{}},
			},
		},
	})
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO source_checkpoints (instance_id, revision, checkpoint_json, updated_at)
		VALUES (?, 4, ?, ?)
	`, instID, string(legacyCPBytes), t1ISO); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 checkpoint: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO messages (
			id, source_id, external_id, kind, title, content, content_type,
			received_at, original_url, metadata_json,
			read_status, triage_status, labels_json, summary, triaged_by, triaged_at, triage_revision
		) VALUES (
			'm-r4-10', ?, ?, 'github.issue', 'Unchanged v1.1.0 Issue', 'body', 'text/markdown',
			?, 'https://github.com/org/r4cp/issues/10', '{"repo_id":89401,"stream":"issues","number":10,"state":"closed","state_reason":"not_planned"}',
			'read', 'archived', '[]', NULL, 'human', ?, 1
		)
	`, instID, fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:%s", repoID, t1.Unix(), fullV110Hash), t1ISO, t1ISO); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 message: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v3 DB: %v", err)
	}

	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open(v3->v4): %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		switch req.URL.Path {
		case "/repos/org/r4cp":
			return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"org/r4cp","private":false}`, repoID), hdrs), nil
		case "/repos/org/r4cp/issues":
			// 100% identical to migrated v1.1.0 entity (state="closed:not_planned", hash=fullV110Hash, watermark=t1ISO)!
			b, _ := json.Marshal([]map[string]any{{
				"number": 10, "state": "closed", "state_reason": "not_planned",
				"title": "Unchanged v1.1.0 Issue", "updated_at": t1ISO,
				"html_url": "https://github.com/org/r4cp/issues/10",
				"labels":   []map[string]any{{"name": "wontfix"}, {"name": "Bug"}},
				"user":     map[string]any{"login": "alice", "type": "User"},
			}})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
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

	v120Path, err := mgr.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin: %v", err)
	}
	v120Preview, err := mgr.PreviewArtifact(v120Path, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	if _, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instID,
		NewArtifactPath:        v120Path,
		ExpectedArtifactSHA256: v120Preview.ArtifactSHA256,
		ExpectedManifestHash:   v120Preview.ManifestHash,
	}); err != nil {
		t.Fatalf("ReauthorizePlugin: %v", err)
	}

	// Run 1: upstream completely unchanged -> 0 committed, 0 observed_updated, YET checkpoint MUST persist schema_version=2!
	s1, err := mgr.SyncNow(ctx, instID)
	if err != nil {
		t.Fatalf("SyncNow R4 failed: %v", err)
	}
	if s1.Committed != 0 || s1.ObservedUpdated != 0 {
		t.Fatalf("unchanged v1.1.0->v1.2.0 sync expected Committed=0 ObservedUpdated=0, got %+v", s1)
	}

	cpAfter, found, err := st.SourceCheckpointGet(ctx, instID)
	if err != nil || !found {
		t.Fatalf("SourceCheckpointGet after R4 sync: found=%v err=%v", found, err)
	}
	if cpAfter.Revision != 5 {
		t.Fatalf("expected checkpoint CAS revision 4->5 on v1->v2 persistence, got %d", cpAfter.Revision)
	}
	var doc map[string]any
	if err := json.Unmarshal(cpAfter.CheckpointJSON, &doc); err != nil {
		t.Fatalf("unmarshal persisted checkpoint: %v", err)
	}
	if ver, _ := doc["schema_version"].(float64); int(ver) != 2 {
		t.Fatalf("expected persisted checkpoint schema_version=2, got %v (raw=%s)", doc["schema_version"], string(cpAfter.CheckpointJSON))
	}
	if strings.Contains(string(cpAfter.CheckpointJSON), `"items"`) || strings.Contains(string(cpAfter.CheckpointJSON), `"baseline_epoch"`) {
		t.Fatalf("persisted v2 checkpoint still contains legacy items/baseline_epoch: %s", string(cpAfter.CheckpointJSON))
	}

	// Run 2 (now already v2, unchanged) -> MUST NOT bump revision unnecessarily (revision stays 5)!
	s2, err := mgr.SyncNow(ctx, instID)
	if err != nil || s2.Committed != 0 || s2.ObservedUpdated != 0 {
		t.Fatalf("second unchanged sync failed: s2=%+v err=%v", s2, err)
	}
	cpAfter2, _, _ := st.SourceCheckpointGet(ctx, instID)
	if cpAfter2.Revision != 5 {
		t.Fatalf("already-upgraded v2 checkpoint on no-op sync should remain revision=5, got %d", cpAfter2.Revision)
	}
}

// TestOfficialGitHubSourceV120R1bSilentCloseCheckpointAbsorptionAndReopen verifies R1-b end-to-end:
//   - Both WITH zero msg:% rows AND WITH a sibling msg:% row:
//   - v3->v4 canonical Issue #10 (open, human-archived) receives a B1-era silent close ONLY in v1
//     checkpoint (ls="c", zero new messages for #10)
//   - ReauthorizePlugin upgrade to v1.2.0 (and store.Open on reopen) absorbs #10.ObservedState="closed"
//     with ZERO events, ZERO watermark bump, and preserving human archived triage
//   - Subsequent upstream reopen emits change="revive" (seq=2) and resurfaces #10 from archived -> untriaged!
func TestOfficialGitHubSourceV120R1bSilentCloseCheckpointAbsorptionAndReopen(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-40 * time.Minute)
	t2 := now.Add(-20 * time.Minute)
	t3 := now.Add(-2 * time.Minute)
	t1ISO := t1.Format(time.RFC3339)
	t2ISO := t2.Format(time.RFC3339)
	t3ISO := t3.Format(time.RFC3339)

	for _, withSiblingMsg := range []bool{false, true} {
		t.Run(fmt.Sprintf("with_sibling_msg_%v", withSiblingMsg), func(t *testing.T) {
			tmpDir := t.TempDir()
			dbPath := filepath.Join(tmpDir, "desktop-r1b.sqlite")
			catalogRoot := filepath.Join(tmpDir, "catalog")
			v110Dir := filepath.Join(catalogRoot, "postperch.github-source", "v110-r1b")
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
				t.Fatalf("write v110Src: %v", err)
			}
			v110Manifest, err := plugins.ParseEmbeddedManifest([]byte(v110Src))
			if err != nil {
				t.Fatalf("ParseEmbeddedManifest: %v", err)
			}
			v110Cfg := map[string]any{
				"repos":                 []string{"org/r1bsilent"},
				"include_issues":        true,
				"include_pull_requests": false,
				"include_releases":      false,
				"tracked_close_action":  "ignore",
			}
			v110Approval, err := plugins.NewApprovalRecord(v110Manifest, []byte(v110Src), v110Cfg, t1)
			if err != nil {
				t.Fatalf("NewApprovalRecord: %v", err)
			}
			v110ManifestJSON, _ := json.Marshal(v110Manifest)
			v110ApprovalJSON, _ := json.Marshal(v110Approval)
			v110CfgJSON, _ := json.Marshal(v110Cfg)

			const (
				instID = "inst-gh-r1b"
				repoID = 89501
			)
			h10Open := sha256Hex12(`{"k":"issue","s":"open","r":"","ti":"Silent Close #10","lb":[]}`)
			h10Closed := sha256Hex12(`{"k":"issue","s":"closed","r":"completed","ti":"Silent Close #10","lb":[]}`)
			h12Open := sha256Hex12(`{"k":"issue","s":"open","r":"","ti":"Sibling #12","lb":[]}`)

			// 1. Seed authentic v3 DB with Issue #10 OPEN and human-archived.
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
			if _, err := rawDB.ExecContext(ctx, `
				INSERT INTO plugin_instances (
					instance_id, plugin_id, kind, display_name, artifact_path,
					approved_sha256, approved_manifest_json, approval_record_json,
					config_json, enabled, paused, status, created_at, updated_at
				) VALUES (?, 'postperch.github-source', 'source', 'GitHub R1-b', ?, ?, ?, ?, ?, 1, 1, 'idle', ?, ?)
			`, instID, v110Path, v110Approval.ArtifactHash, string(v110ManifestJSON), string(v110ApprovalJSON), string(v110CfgJSON), t1ISO, t1ISO); err != nil {
				_ = rawDB.Close()
				t.Fatalf("seed v3 instance: %v", err)
			}
			cpOpenV1, _ := json.Marshal(map[string]any{
				"schema_version": 1,
				"repos": map[string]any{
					"org/r1bsilent": map[string]any{
						"repo_id":   repoID,
						"full_name": "org/r1bsilent",
						"issues": map[string]any{
							"watermark":     t1ISO,
							"history_floor": now.Add(-24 * time.Hour).Format(time.RFC3339),
							"scan_anchor":   t1ISO,
							"items": map[string]any{
								"10": map[string]any{"h": h10Open, "t": t1.UnixMilli(), "c": false, "ls": "o", "u": t1.Unix(), "k": 0},
							},
						},
						"pulls":    map[string]any{"watermark": t1ISO, "items": map[string]any{}},
						"releases": map[string]any{"watermark": t1ISO, "items": map[string]any{}},
					},
				},
			})
			if _, err := rawDB.ExecContext(ctx, `
				INSERT INTO source_checkpoints (instance_id, revision, checkpoint_json, updated_at)
				VALUES (?, 1, ?, ?)
			`, instID, string(cpOpenV1), t1ISO); err != nil {
				_ = rawDB.Close()
				t.Fatalf("seed v3 checkpoint: %v", err)
			}
			if _, err := rawDB.ExecContext(ctx, `
				INSERT INTO messages (
					id, source_id, external_id, kind, title, content, content_type,
					received_at, original_url, metadata_json,
					read_status, triage_status, labels_json, summary, triaged_by, triaged_at, triage_revision
				) VALUES (
					'm-r1b-10', ?, ?, 'github.issue', 'Silent Close #10', 'body 10', 'text/markdown',
					?, 'https://github.com/org/r1bsilent/issues/10', '{"repo_id":89501,"stream":"issues","number":10,"state":"open"}',
					'read', 'archived', '["v3-archived"]', 'archived before silent close', 'human', ?, 1
				)
			`, instID, fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:%s", repoID, t1.Unix(), h10Open), t1ISO, t1ISO); err != nil {
				_ = rawDB.Close()
				t.Fatalf("seed v3 message: %v", err)
			}
			if err := rawDB.Close(); err != nil {
				t.Fatalf("close raw v3 DB: %v", err)
			}

			// 2. Open with store.Open -> real v3->v4 migration (#10 is canonical, observed_state="open", archived).
			st, err := store.Open(ctx, store.Options{DBPath: dbPath})
			if err != nil {
				t.Fatalf("store.Open(v3->v4): %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			// 3. During B1, v1.1.0 sees #10 closed with tracked_close_action="ignore":
			//    ONLY updates v1 checkpoint (ls="c" at t2), ZERO new messages for #10!
			//    (Optionally also writes a sibling B1 msg: for #12 when withSiblingMsg==true.)
			cpSilentClosedV1, _ := json.Marshal(map[string]any{
				"schema_version": 1,
				"repos": map[string]any{
					"org/r1bsilent": map[string]any{
						"repo_id":   repoID,
						"full_name": "org/r1bsilent",
						"issues": map[string]any{
							"watermark":     t2ISO,
							"history_floor": now.Add(-24 * time.Hour).Format(time.RFC3339),
							"scan_anchor":   t2ISO,
							"items": map[string]any{
								"10": map[string]any{"h": h10Closed, "t": t2.UnixMilli(), "c": true, "ls": "c", "u": t2.Unix(), "k": 0},
								"12": map[string]any{"h": h12Open, "t": t2.UnixMilli(), "c": false, "ls": "o", "u": t2.Unix(), "k": 0},
							},
						},
						"pulls":    map[string]any{"watermark": t2ISO, "items": map[string]any{}},
						"releases": map[string]any{"watermark": t2ISO, "items": map[string]any{}},
					},
				},
			})
			batchIn := store.CommitSourceBatchInput{
				InstanceID:     instID,
				CheckpointJSON: cpSilentClosedV1,
				HasCheckpoint:  true,
			}
			if withSiblingMsg {
				batchIn.Messages = []domain.MessageCreateInput{{
					SourceID:    instID,
					ExternalID:  fmt.Sprintf("github:%d:issue:12:e1:u%d:k0:%s", repoID, t2.Unix(), h12Open),
					Kind:        "github.issue",
					Title:       "Sibling #12",
					Content:     "sibling body",
					ContentType: domain.ContentTypeMarkdown,
					Metadata:    json.RawMessage(`{"repo_id":89501,"stream":"issues","number":12,"state":"open"}`),
				}}
			}
			if _, err := st.CommitSourceBatch(ctx, batchIn); err != nil {
				t.Fatalf("simulate B1 silent close checkpoint update: %v", err)
			}

			evLimit := 100
			wmBefore, _ := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
			evBefore, _ := st.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})

			transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
				switch req.URL.Path {
				case "/repos/org/r1bsilent":
					return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"org/r1bsilent","private":false}`, repoID), hdrs), nil
				case "/repos/org/r1bsilent/issues":
					// Issue #10 REOPENS at t3!
					b, _ := json.Marshal([]map[string]any{{
						"number": 10, "state": "open", "state_reason": "reopened",
						"title": "Silent Close #10", "updated_at": t3ISO,
						"html_url": "https://github.com/org/r1bsilent/issues/10",
						"user":     map[string]any{"login": "alice", "type": "User"},
					}})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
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

			// 4. Upgrade v1.1.0 -> v1.2.0 via ReauthorizePlugin -> MUST absorb #10 silent close into entities!
			v120Path, err := mgr.MaterializeOfficialPlugin("postperch.github-source")
			if err != nil {
				t.Fatalf("MaterializeOfficialPlugin: %v", err)
			}
			v120Preview, err := mgr.PreviewArtifact(v120Path, "")
			if err != nil {
				t.Fatalf("PreviewArtifact: %v", err)
			}
			if _, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
				InstanceID:             instID,
				NewArtifactPath:        v120Path,
				ExpectedArtifactSHA256: v120Preview.ArtifactSHA256,
				ExpectedManifestHash:   v120Preview.ManifestHash,
			}); err != nil {
				t.Fatalf("ReauthorizePlugin: %v", err)
			}

			// Verify zero events / zero watermark advance during absorption.
			wmAfterUpgrade, _ := st.GetResourceWatermark(ctx, domain.ResourceURIInbox)
			evAfterUpgrade, _ := st.EventList(ctx, domain.EventListInput{AfterSeq: 0, Limit: &evLimit})
			if wmAfterUpgrade != wmBefore || len(evAfterUpgrade.Events) != len(evBefore.Events) {
				t.Fatalf("silent close absorption must emit 0 events and 0 watermark bumps: wm %d->%d ev %d->%d",
					wmBefore, wmAfterUpgrade, len(evBefore.Events), len(evAfterUpgrade.Events))
			}

			snapAfterUpgrade, err := st.LookupEntitiesByBoundInstance(ctx, instID, []string{fmt.Sprintf("github:%d:issue:10", repoID)}, nil)
			if err != nil || snapAfterUpgrade[fmt.Sprintf("github:%d:issue:10", repoID)].State != "closed" || snapAfterUpgrade[fmt.Sprintf("github:%d:issue:10", repoID)].Seq != 1 {
				t.Fatalf("upgrade failed to absorb B1 silent close on #10: snap=%+v err=%v", snapAfterUpgrade, err)
			}

			// 5. Upstream reopens #10 -> v1.2.0 sync MUST emit revive (seq=2) and resurface from archived -> untriaged!
			sReopen, err := mgr.SyncNow(ctx, instID)
			if err != nil || sReopen.Committed != 1 {
				t.Fatalf("reopen sync after silent-close absorption failed: s=%+v err=%v", sReopen, err)
			}
			entsFinal, _ := st.EntityList(ctx, domain.EntityListInput{SourceKey: strPtr(instID)})
			var ent10 domain.EntityListItem
			for _, e := range entsFinal.Entities {
				if e.EntityKey == fmt.Sprintf("github:%d:issue:10", repoID) {
					ent10 = e
				}
			}
			if ent10.ObservationSeq != 2 || ent10.ObservedState != "open" || ent10.HeadChange != domain.ObservationChangeRevive {
				t.Fatalf("expected #10 revived at seq=2 open, got %+v", ent10)
			}
			if ent10.TriageStatus != domain.TriageStatusUntriaged {
				t.Fatalf("revive must resurface archived #10 to untriaged, got %q", ent10.TriageStatus)
			}
			if ent10.Summary == nil || *ent10.Summary != "archived before silent close" || len(ent10.Labels) != 1 || ent10.Labels[0] != "v3-archived" {
				t.Fatalf("revive must preserve human summary & labels: summary=%v labels=%v", ent10.Summary, ent10.Labels)
			}
		})
	}
}

// TestOfficialGitHubSourceV120R1b1SilentObservedProtectedAcrossReopenAndUnchangedSync verifies the
// full R1-b-1 end-to-end probe:
//   - t1 canonical entity #10 (open) -> t2 legacy v1 checkpoint closed snapshot -> t3 CommitSourceBatch
//     (omitting checkpoint) silent observed update to {open, freshHash}
//   - Repeating consolidation + store.Open reopen MUST preserve {open, freshHash}
//   - Subsequent official v1.2.0 sync with unchanged upstream MUST produce Committed=0, ObservedUpdated=0
//     (never emitting a spurious revive!) and auto-clean legacy_github_obs_guard:<source_key>.
func TestOfficialGitHubSourceV120R1b1SilentObservedProtectedAcrossReopenAndUnchangedSync(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-15 * time.Minute)
	t3 := now.Add(-5 * time.Minute)
	t1ISO := t1.Format(time.RFC3339)
	t2ISO := t2.Format(time.RFC3339)
	t3ISO := t3.Format(time.RFC3339)

	const (
		instID = "inst-gh-r1b1-e2e"
		repoID = 89601
	)
	entityKey10 := fmt.Sprintf("github:%d:issue:10", repoID)
	h10Fresh := sha256Hex12(`{"k":"issue","s":"open","r":"","ti":"Fresh Meta #10","lb":[]}`)
	h10Closed := sha256Hex12(`{"k":"issue","s":"closed","r":"completed","ti":"Old #10","lb":[]}`)

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "desktop-r1b1-e2e.sqlite")
	catalogRoot := filepath.Join(tmpDir, "catalog")

	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		switch req.URL.Path {
		case "/repos/org/r1b1e2e":
			return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"org/r1b1e2e","private":false}`, repoID), hdrs), nil
		case "/repos/org/r1b1e2e/issues":
			b, _ := json.Marshal([]map[string]any{{
				"number": 10, "state": "open", "state_reason": nil,
				"title": "Fresh Meta #10", "updated_at": t3ISO,
				"html_url": "https://github.com/org/r1b1e2e/issues/10",
				"user":     map[string]any{"login": "alice", "type": "User"},
			}})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		default:
			return makeMockGHResp(req, 200, `[]`, hdrs), nil
		}
	})

	mgr1 := NewManager(ManagerOptions{
		Store:           st,
		Secrets:         newMemSecretsStore(),
		BaseTransport:   transport,
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: official.OfficialCatalog(),
	})
	v120Path, err := mgr1.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		_ = st.Close()
		t.Fatalf("MaterializeOfficialPlugin: %v", err)
	}
	v120Preview, err := mgr1.PreviewArtifact(v120Path, "")
	if err != nil {
		_ = st.Close()
		t.Fatalf("PreviewArtifact: %v", err)
	}
	if _, err := mgr1.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             instID,
		DisplayName:            "GitHub R1-b-1 E2E",
		ArtifactPath:           v120Path,
		ExpectedArtifactSHA256: v120Preview.ArtifactSHA256,
		ExpectedManifestHash:   v120Preview.ManifestHash,
		Config: map[string]any{
			"repos":                 []string{"org/r1b1e2e"},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
		},
		Paused: true,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("InstallPlugin: %v", err)
	}
	closeCtx1, cancel1 := context.WithTimeout(context.Background(), 3*time.Second)
	mgr1.Close(closeCtx1)
	cancel1()

	// 1. t1: Seed canonical #10 open.
	created, err := st.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     instID,
		EntityKey:     entityKey10,
		ObservedState: "open",
		ObservedHash:  "old-hash-t1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  fmt.Sprintf("github:%d:issue:10:e1:u%d:k0:old-hash-t1", repoID, t1.Unix()),
			Change:      domain.ObservationChangeCreated,
			Kind:        "github.issue",
			Title:       "Old #10",
			Content:     "open at t1",
			ContentType: domain.ContentTypeMarkdown,
			OccurredAt:  strPtr(t1ISO),
			Metadata:    json.RawMessage(`{"repo_id":89601,"stream":"issues","number":10,"state":"open"}`),
		},
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("seed canonical #10: %v", err)
	}

	// 2. t2: Save legacy v1 checkpoint with closed snapshot for #10.
	cpV1, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"repos": map[string]any{
			"org/r1b1e2e": map[string]any{
				"repo_id":   repoID,
				"full_name": "org/r1b1e2e",
				"issues": map[string]any{
					"watermark":     t2ISO,
					"history_floor": now.Add(-24 * time.Hour).Format(time.RFC3339),
					"scan_anchor":   t2ISO,
					"items": map[string]any{
						"10": map[string]any{"h": h10Closed, "t": t2.UnixMilli(), "c": true, "ls": "c", "u": t2.Unix(), "k": 0},
					},
				},
				"pulls":    map[string]any{"watermark": t2ISO, "items": map[string]any{}},
				"releases": map[string]any{"watermark": t2ISO, "items": map[string]any{}},
			},
		},
	})
	cpOut, err := st.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID:     instID,
		CheckpointJSON: cpV1,
		HasCheckpoint:  true,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("seed v1 checkpoint: %v", err)
	}

	// 3. t3: Commit silent observed update {open, h10Fresh} OMITTING checkpoint.
	expRev := cpOut.Revision
	if _, err := st.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID:       instID,
		ExpectedRevision: &expRev,
		HasCheckpoint:    false,
		Items: []domain.SourceBatchItem{{
			EntityEntry: &domain.EntityBatchEntry{
				EntityKey:     entityKey10,
				ObservedState: "open",
				ObservedHash:  h10Fresh,
			},
		}},
	}); err != nil {
		_ = st.Close()
		t.Fatalf("silent CommitSourceBatch: %v", err)
	}

	// 4. Reopen DB via store.Open (triggers consolidation check) -> MUST preserve {open, h10Fresh}.
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	st2, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("reopen store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })

	gotAfterReopen, err := st2.EntityGet(ctx, domain.EntityGetInput{EntityID: created.Entity.ID})
	if err != nil {
		t.Fatalf("EntityGet after reopen: %v", err)
	}
	if gotAfterReopen.Entity.ObservedState != "open" || gotAfterReopen.Entity.ObservedHash != h10Fresh {
		t.Fatalf("reopen overwrote silent observed update: %+v", gotAfterReopen.Entity)
	}

	// 5. Run official v1.2.0 sync with unchanged upstream -> MUST produce Committed=0, ObservedUpdated=0 (zero spurious revive!)
	//    AND auto-clean legacy_github_obs_guard:<source_key> once schema_version=2 checkpoint is persisted!
	mgr2 := NewManager(ManagerOptions{
		Store:           st2,
		Secrets:         newMemSecretsStore(),
		BaseTransport:   transport,
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: official.OfficialCatalog(),
	})
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mgr2.Close(closeCtx)
	})
	syncRes, err := mgr2.SyncNow(ctx, instID)
	if err != nil {
		t.Fatalf("SyncNow after reopen: %v", err)
	}
	if syncRes.Committed != 0 || syncRes.ObservedUpdated != 0 {
		t.Fatalf("expected unchanged sync Committed=0 ObservedUpdated=0 (zero spurious revive), got %+v", syncRes)
	}

	// Verify checkpoint upgraded to v2 and app_settings guard key auto-cleaned!
	rawCheckDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open check DB: %v", err)
	}
	defer func() { _ = rawCheckDB.Close() }()
	var guardVal string
	err = rawCheckDB.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, "legacy_github_obs_guard:"+instID).Scan(&guardVal)
	if err != sql.ErrNoRows {
		t.Fatalf("expected legacy_github_obs_guard key to be auto-cleaned after v2 checkpoint persist, got val=%q err=%v", guardVal, err)
	}
}
