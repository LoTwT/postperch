package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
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

func sha256Hex12(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

// TestOfficialGitHubSourceV110DefaultPresetsAndNoiseReduction verifies the v1.1.0 default config:
//   - issue_state="open" & pr_state="open" skip historical closed/merged items without consuming items budget
//   - include_draft_prs=false skips draft PRs (not stored in items) and discovers them when marked Ready
//   - ignore_bots=true skips user.type=="Bot" and *[bot] (case-insensitive) across Issues, PRs, Releases
//   - notify_on_metadata_changes=false suppresses title/label/reviewer churn and silently refreshes h so
//     later toggling notify_on_metadata_changes=true does NOT replay old historical edits
func TestOfficialGitHubSourceV110DefaultPresetsAndNoiseReduction(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-60 * time.Minute).Format(time.RFC3339)
	t2 := now.Add(-40 * time.Minute).Format(time.RFC3339)
	t3 := now.Add(-20 * time.Minute).Format(time.RFC3339)
	t4 := now.Add(-5 * time.Minute).Format(time.RFC3339)

	var (
		mu           sync.Mutex
		round        = 1
		issueQueries []string
		pullsQueries []string
	)

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		r := round
		if req.URL.Path == "/repos/org/noise/issues" {
			issueQueries = append(issueQueries, req.URL.RawQuery)
		}
		if req.URL.Path == "/repos/org/noise/pulls" {
			pullsQueries = append(pullsQueries, req.URL.RawQuery)
		}
		mu.Unlock()

		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		switch req.URL.Path {
		case "/repos/org/noise":
			return makeMockGHResp(req, 200, `{"id":91001,"full_name":"org/noise","private":false}`, hdrs), nil

		case "/repos/org/noise/issues":
			switch r {
			case 1:
				// Mix of open human issue, historical closed issue, type=Bot issue, and *[bot] issue.
				body, _ := json.Marshal([]map[string]any{
					{
						"number": 10, "state": "open", "title": "Human Open Issue", "updated_at": t1,
						"html_url": "https://github.com/org/noise/issues/10",
						"user":     map[string]any{"login": "alice", "type": "User"},
						"labels":   []map[string]any{{"name": "bug"}},
					},
					{
						"number": 11, "state": "closed", "state_reason": "completed", "title": "Old Closed Issue", "updated_at": t1,
						"html_url": "https://github.com/org/noise/issues/11",
						"user":     map[string]any{"login": "alice", "type": "User"},
					},
					{
						"number": 12, "state": "open", "title": "Bot Type Issue", "updated_at": t1,
						"html_url": "https://github.com/org/noise/issues/12",
						"user":     map[string]any{"login": "ci-helper", "type": "Bot"},
					},
					{
						"number": 13, "state": "open", "title": "Dependabot Suffix Issue", "updated_at": t1,
						"html_url": "https://github.com/org/noise/issues/13",
						"user":     map[string]any{"login": "Renovate[BOT]", "type": "User"},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			case 2:
				// Metadata-only edits on tracked open Issue #10 (title + labels changed) while notify_on_metadata_changes=false.
				body, _ := json.Marshal([]map[string]any{
					{
						"number": 10, "state": "open", "title": "Human Open Issue (edited title)", "updated_at": t2,
						"html_url": "https://github.com/org/noise/issues/10",
						"user":     map[string]any{"login": "alice", "type": "User"},
						"labels":   []map[string]any{{"name": "bug"}, {"name": "triage"}},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			case 3:
				// Same state as Round 2 after user enables notify_on_metadata_changes=true -> MUST NOT replay Round 2 edit!
				body, _ := json.Marshal([]map[string]any{
					{
						"number": 10, "state": "open", "title": "Human Open Issue (edited title)", "updated_at": t2,
						"html_url": "https://github.com/org/noise/issues/10",
						"user":     map[string]any{"login": "alice", "type": "User"},
						"labels":   []map[string]any{{"name": "bug"}, {"name": "triage"}},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			default:
				// Round 4: New title edit while notify_on_metadata_changes=true -> MUST notify!
				body, _ := json.Marshal([]map[string]any{
					{
						"number": 10, "state": "open", "title": "Human Open Issue (v3 title)", "updated_at": t4,
						"html_url": "https://github.com/org/noise/issues/10",
						"user":     map[string]any{"login": "alice", "type": "User"},
						"labels":   []map[string]any{{"name": "bug"}, {"name": "triage"}},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			}

		case "/repos/org/noise/pulls":
			switch r {
			case 1:
				body, _ := json.Marshal([]map[string]any{
					{
						"number": 20, "state": "open", "draft": false, "merged_at": nil, "title": "Open Human PR", "updated_at": t1,
						"html_url":            "https://github.com/org/noise/pull/20",
						"user":                map[string]any{"login": "bob", "type": "User"},
						"labels":              []map[string]any{{"name": "feat"}},
						"requested_reviewers": []map[string]any{{"login": "carol"}},
					},
					{
						"number": 21, "state": "open", "draft": true, "merged_at": nil, "title": "Draft PR", "updated_at": t1,
						"html_url": "https://github.com/org/noise/pull/21",
						"user":     map[string]any{"login": "bob", "type": "User"},
					},
					{
						"number": 22, "state": "closed", "draft": false, "merged_at": t1, "title": "Merged PR", "updated_at": t1,
						"html_url": "https://github.com/org/noise/pull/22",
						"user":     map[string]any{"login": "bob", "type": "User"},
					},
					{
						"number": 23, "state": "closed", "draft": false, "merged_at": nil, "title": "Closed PR", "updated_at": t1,
						"html_url": "https://github.com/org/noise/pull/23",
						"user":     map[string]any{"login": "bob", "type": "User"},
					},
					{
						"number": 24, "state": "open", "draft": false, "merged_at": nil, "title": "Bot PR", "updated_at": t1,
						"html_url": "https://github.com/org/noise/pull/24",
						"user":     map[string]any{"login": "dependabot[bot]", "type": "Bot"},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			case 2:
				// PR #20 changes title + labels + reviewers (suppressed when notify_on_metadata_changes=false).
				// PR #21 transitions Draft -> Ready for Review -> MUST be discovered as new open PR!
				body, _ := json.Marshal([]map[string]any{
					{
						"number": 21, "state": "open", "draft": false, "merged_at": nil, "title": "Draft PR", "updated_at": t2,
						"html_url": "https://github.com/org/noise/pull/21",
						"user":     map[string]any{"login": "bob", "type": "User"},
					},
					{
						"number": 20, "state": "open", "draft": false, "merged_at": nil, "title": "Open Human PR (renamed)", "updated_at": t2,
						"html_url":            "https://github.com/org/noise/pull/20",
						"user":                map[string]any{"login": "bob", "type": "User"},
						"labels":              []map[string]any{{"name": "feat"}, {"name": "ready"}},
						"requested_reviewers": []map[string]any{{"login": "carol"}, {"login": "dave"}},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			case 3:
				// Unchanged from Round 2 after notify_on_metadata_changes=true -> 0 replays!
				body, _ := json.Marshal([]map[string]any{
					{
						"number": 20, "state": "open", "draft": false, "merged_at": nil, "title": "Open Human PR (renamed)", "updated_at": t2,
						"html_url":            "https://github.com/org/noise/pull/20",
						"user":                map[string]any{"login": "bob", "type": "User"},
						"labels":              []map[string]any{{"name": "feat"}, {"name": "ready"}},
						"requested_reviewers": []map[string]any{{"login": "carol"}, {"login": "dave"}},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			default:
				// Round 4: PR #20 adds reviewer @erin while notify_on_metadata_changes=true -> MUST notify!
				body, _ := json.Marshal([]map[string]any{
					{
						"number": 20, "state": "open", "draft": false, "merged_at": nil, "title": "Open Human PR (renamed)", "updated_at": t4,
						"html_url":            "https://github.com/org/noise/pull/20",
						"user":                map[string]any{"login": "bob", "type": "User"},
						"labels":              []map[string]any{{"name": "feat"}, {"name": "ready"}},
						"requested_reviewers": []map[string]any{{"login": "carol"}, {"login": "dave"}, {"login": "erin"}},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			}

		case "/repos/org/noise/releases":
			if r == 1 {
				body, _ := json.Marshal([]map[string]any{
					{
						"id": 801, "tag_name": "v1.0.0", "name": "v1.0.0", "draft": false, "prerelease": false,
						"published_at": t1, "created_at": t1,
						"html_url": "https://github.com/org/noise/releases/tag/v1.0.0",
						"author":   map[string]any{"login": "release-mgr", "type": "User"},
					},
					{
						"id": 802, "tag_name": "v1.0.1", "name": "Bot Release", "draft": false, "prerelease": false,
						"published_at": t1, "created_at": t1,
						"html_url": "https://github.com/org/noise/releases/tag/v1.0.1",
						"author":   map[string]any{"login": "github-actions[bot]", "type": "Bot"},
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			}
			_ = t3
			return makeMockGHResp(req, 200, `[]`, hdrs), nil

		default:
			return makeMockGHResp(req, 404, `{}`, hdrs), nil
		}
	})

	// Use minimal default v1.1.0 config (ONLY repos specified).
	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos": []string{"org/noise"},
	}, nil)

	// Round 1: Only Issue #10, PR #20, Release #801 should pass (total 3)!
	s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 1 failed: %v", err)
	}
	if s1.Committed != 3 {
		t.Fatalf("Round 1 default presets expected 3 messages (Issue #10, PR #20, Release #801), got %d", s1.Committed)
	}

	// Verify GitHub API was STILL queried with state=all (so tracked closes work even when issue_state/pr_state=open).
	mu.Lock()
	if len(issueQueries) == 0 || !strings.Contains(issueQueries[0], "state=all") {
		t.Fatalf("issues API query must retain state=all, got %v", issueQueries)
	}
	if len(pullsQueries) == 0 || !strings.Contains(pullsQueries[0], "state=all") {
		t.Fatalf("pulls API query must retain state=all, got %v", pullsQueries)
	}
	mu.Unlock()

	// Verify v1.2.0 checkpoint drops legacy items maps and filtered-out items
	// (#11 closed, #12/#13 bots, #21 draft, #22 merged, #23 closed, #24 bot, #802 bot release)
	// did NOT create host entities!
	cp1, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
	if err != nil || !found {
		t.Fatalf("SourceCheckpointGet Round 1: found=%v err=%v", found, err)
	}
	var doc1 map[string]any
	_ = json.Unmarshal(cp1.CheckpointJSON, &doc1)
	repoDoc1 := doc1["repos"].(map[string]any)["org/noise"].(map[string]any)
	for _, sn := range []string{"issues", "pulls", "releases"} {
		if _, hasItems := repoDoc1[sn].(map[string]any)["items"]; hasItems {
			t.Fatalf("v1.2.0 checkpoint %s must NOT contain legacy items map", sn)
		}
	}
	entSnap1, err := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{
		"github:91001:issue:10", "github:91001:issue:11", "github:91001:issue:12", "github:91001:issue:13",
		"github:91001:pr:20", "github:91001:pr:21", "github:91001:pr:22", "github:91001:pr:23", "github:91001:pr:24",
		"github:91001:release:801", "github:91001:release:802",
	}, nil)
	if err != nil {
		t.Fatalf("LookupEntitiesByBoundInstance Round 1: %v", err)
	}
	if len(entSnap1) != 3 || entSnap1["github:91001:issue:10"].Seq != 1 ||
		entSnap1["github:91001:pr:20"].Seq != 1 || entSnap1["github:91001:release:801"].Seq != 1 {
		t.Fatalf("filtered items must not create host entities; got %+v", entSnap1)
	}

	// Round 2: Issue #10 & PR #20 metadata edits suppressed (0 noise); Draft PR #21 turns Ready -> 1 new PR!
	mu.Lock()
	round = 2
	mu.Unlock()
	s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 2 failed: %v", err)
	}
	if s2.Committed != 1 {
		t.Fatalf("Round 2 expected 1 message (PR #21 ready) and 0 metadata noise, got %d", s2.Committed)
	}
	msgsAfterR2 := listAllSourceMessages(t, h.store, inst.InstanceID)
	var foundPR21 bool
	for _, m := range msgsAfterR2 {
		if githubEntityKeyFromMessage(m) == "github:91001:pr:21" {
			foundPR21 = true
		}
	}
	if !foundPR21 {
		t.Fatalf("Draft PR #21 becoming Ready for Review was not discovered as a new open PR")
	}

	// Round 3: Enable notify_on_metadata_changes=true -> MUST NOT replay Round 2's silently-refreshed edits!
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config: map[string]any{
			"repos":                      []string{"org/noise"},
			"notify_on_metadata_changes": true,
		},
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(notify_on_metadata_changes=true): %v", err)
	}
	mu.Lock()
	round = 3
	mu.Unlock()
	s3, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 3 failed: %v", err)
	}
	if s3.Committed != 0 {
		t.Fatalf("toggling notify_on_metadata_changes=true must NOT replay past edits, got committed=%d", s3.Committed)
	}

	// Round 4: New title/reviewer changes while notify_on_metadata_changes=true -> MUST push 2 updates!
	mu.Lock()
	round = 4
	mu.Unlock()
	s4, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 4 failed: %v", err)
	}
	if s4.Committed != 2 {
		t.Fatalf("Round 4 with notify_on_metadata_changes=true expected 2 metadata updates (Issue #10 + PR #20), got %d", s4.Committed)
	}
}

// TestOfficialGitHubSourceV110InitialCap20DescNewestFirstAndNoBackfill verifies:
//   - Initial Issues scan uses direction=desc and ingests newest 20 matching items (skipping filtered items),
//     stopping pagination immediately on cap without fetching extra pages
//   - Initial PRs & Releases scans also stop at 20 matching items
//   - Subsequent incremental run switches Issues back to direction=asc and NEVER backfills skipped older items
//   - All-filtered (0-matched) initial scan still advances watermark cleanly
//   - Same-second 25-item initial cap also does NOT backfill remaining 5 items on Round 2
//   - Invalid direction drift in Link header is rejected in both initial (desc) and incremental (asc) modes
func TestOfficialGitHubSourceV110InitialCap20DescNewestFirstAndNoBackfill(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("newest_20_across_pages_and_no_backfill_on_incremental", func(t *testing.T) {
		var (
			mu         sync.Mutex
			round      = 1
			issueDirs  []string
			issuePages []int
			prPages    []int
			relPages   []int
		)

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
			q := req.URL.Query()
			mu.Lock()
			r := round
			mu.Unlock()

			switch req.URL.Path {
			case "/repos/org/cap20":
				return makeMockGHResp(req, 200, `{"id":92001,"full_name":"org/cap20","private":false}`, hdrs), nil

			case "/repos/org/cap20/issues", "/repositories/92001/issues":
				dir := q.Get("direction")
				pageNum := 1
				if p := q.Get("page"); p != "" {
					pageNum, _ = strconv.Atoi(p)
				}
				mu.Lock()
				issueDirs = append(issueDirs, dir)
				issuePages = append(issuePages, pageNum)
				mu.Unlock()

				if r == 1 {
					// Initial scan MUST request direction=desc!
					// Page 1: 5 closed (filtered) + 12 newest open (#30..#19) -> total 12 matched, Link -> Page 2.
					// Page 2: 18 open (#18..#1) + Link -> Page 3 -> should take #18..#11 (8 more = 20 total) and STOP before Page 3!
					sinceVal := q.Get("since")
					if pageNum == 1 {
						hdrs["Link"] = fmt.Sprintf(
							`<https://api.github.com/repositories/92001/issues?state=all&sort=updated&direction=desc&per_page=100&since=%s&page=2>; rel="next"`,
							url.QueryEscape(sinceVal),
						)
						var items []map[string]any
						for i := 0; i < 5; i++ {
							items = append(items, map[string]any{
								"number": 900 + i, "state": "closed", "title": "Filtered closed",
								"updated_at": now.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339),
								"html_url":   fmt.Sprintf("https://github.com/org/cap20/issues/%d", 900+i),
							})
						}
						for num := 30; num >= 19; num-- {
							items = append(items, map[string]any{
								"number": num, "state": "open", "title": fmt.Sprintf("Issue #%d", num),
								"updated_at": now.Add(-time.Duration(40-num) * time.Minute).Format(time.RFC3339),
								"html_url":   fmt.Sprintf("https://github.com/org/cap20/issues/%d", num),
							})
						}
						b, _ := json.Marshal(items)
						return makeMockGHResp(req, 200, string(b), hdrs), nil
					}
					if pageNum == 2 {
						hdrs["Link"] = fmt.Sprintf(
							`<https://api.github.com/repositories/92001/issues?state=all&sort=updated&direction=desc&per_page=100&since=%s&page=3>; rel="next"`,
							url.QueryEscape(sinceVal),
						)
						var items []map[string]any
						for num := 18; num >= 1; num-- {
							items = append(items, map[string]any{
								"number": num, "state": "open", "title": fmt.Sprintf("Issue #%d", num),
								"updated_at": now.Add(-time.Duration(40-num) * time.Minute).Format(time.RFC3339),
								"html_url":   fmt.Sprintf("https://github.com/org/cap20/issues/%d", num),
							})
						}
						b, _ := json.Marshal(items)
						return makeMockGHResp(req, 200, string(b), hdrs), nil
					}
					return makeMockGHResp(req, 200, `[]`, hdrs), nil
				}

				// Round 2 (incremental asc): return ALL issues #1..#31 (including older #1..#10, tracked #25 closed, and new #31).
				// Client MUST filter < history_floor so #1..#10 are NOT backfilled!
				var items []map[string]any
				for num := 1; num <= 30; num++ {
					state := "open"
					upd := now.Add(-time.Duration(40-num) * time.Minute).Format(time.RFC3339)
					if num == 25 {
						state = "closed"
						upd = now.Format(time.RFC3339)
					}
					items = append(items, map[string]any{
						"number": num, "state": state, "title": fmt.Sprintf("Issue #%d", num),
						"updated_at": upd,
						"html_url":   fmt.Sprintf("https://github.com/org/cap20/issues/%d", num),
					})
				}
				items = append(items, map[string]any{
					"number": 31, "state": "open", "title": "Brand New Issue #31",
					"updated_at": now.Format(time.RFC3339),
					"html_url":   "https://github.com/org/cap20/issues/31",
				})
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil

			case "/repos/org/cap20/pulls", "/repositories/92001/pulls":
				pageNum := 1
				if p := q.Get("page"); p != "" {
					pageNum, _ = strconv.Atoi(p)
				}
				mu.Lock()
				prPages = append(prPages, pageNum)
				mu.Unlock()
				if r == 1 {
					hdrs["Link"] = `<https://api.github.com/repositories/92001/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2>; rel="next"`
					var items []map[string]any
					for num := 25; num >= 1; num-- {
						items = append(items, map[string]any{
							"number": num, "state": "open", "draft": false, "title": fmt.Sprintf("PR #%d", num),
							"updated_at": now.Add(-time.Duration(30-num) * time.Minute).Format(time.RFC3339),
							"html_url":   fmt.Sprintf("https://github.com/org/cap20/pull/%d", num),
						})
					}
					b, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				return makeMockGHResp(req, 200, `[]`, hdrs), nil

			case "/repos/org/cap20/releases", "/repositories/92001/releases":
				pageNum := 1
				if p := q.Get("page"); p != "" {
					pageNum, _ = strconv.Atoi(p)
				}
				mu.Lock()
				relPages = append(relPages, pageNum)
				mu.Unlock()
				if r == 1 {
					hdrs["Link"] = `<https://api.github.com/repositories/92001/releases?per_page=100&page=2>; rel="next"`
					var items []map[string]any
					for num := 25; num >= 1; num-- {
						ts := now.Add(-time.Duration(30-num) * time.Minute).Format(time.RFC3339)
						items = append(items, map[string]any{
							"id": 5000 + num, "tag_name": fmt.Sprintf("v1.0.%d", num), "name": fmt.Sprintf("v1.0.%d", num),
							"draft": false, "prerelease": false, "published_at": ts, "created_at": ts,
							"html_url": fmt.Sprintf("https://github.com/org/cap20/releases/tag/v1.0.%d", num),
						})
					}
					b, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				return makeMockGHResp(req, 200, `[]`, hdrs), nil

			default:
				return makeMockGHResp(req, 404, `{}`, hdrs), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos": []string{"org/cap20"},
		}, nil)

		// Round 1: strictly 20 issues + 20 PRs + 20 releases = 60 committed!
		s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 1 failed: %v", err)
		}
		if s1.Committed != 60 {
			t.Fatalf("Round 1 expected 60 committed (20 per stream), got %d", s1.Committed)
		}

		mu.Lock()
		if !slices.Equal(issueDirs, []string{"desc", "desc"}) {
			t.Fatalf("Round 1 initial issues scan must use direction=desc across 2 pages, got dirs=%v pages=%v", issueDirs, issuePages)
		}
		if slices.Contains(issuePages, 3) || slices.Contains(prPages, 2) || slices.Contains(relPages, 2) {
			t.Fatalf("initial cap=20 must stop pagination without extra pages: issuePages=%v prPages=%v relPages=%v", issuePages, prPages, relPages)
		}
		mu.Unlock()

		// Verify Issues ingested are strictly newest #30..#11 (NOT oldest #1..#10!).
		msgs1 := listAllSourceMessages(t, h.store, inst.InstanceID)
		var issueNums []int
		for _, m := range msgs1 {
			if m.Kind == "github.issue" {
				var meta map[string]any
				_ = json.Unmarshal(m.Metadata, &meta)
				issueNums = append(issueNums, int(extractNumber(meta["number"])))
			}
		}
		slices.Sort(issueNums)
		if len(issueNums) != 20 || issueNums[0] != 11 || issueNums[19] != 30 {
			t.Fatalf("expected newest 20 issues [11..30], got %v", issueNums)
		}

		// Round 2: Incremental mode switches Issues to direction=asc, ingests ONLY #25 close + #31 new (2 total), 0 backfill of #1..#10!
		mu.Lock()
		round = 2
		issueDirs = nil
		mu.Unlock()
		s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 2 failed: %v", err)
		}
		if s2.Committed != 2 {
			t.Fatalf("Round 2 expected 2 committed (tracked #25 close + new #31, 0 backfill), got %d", s2.Committed)
		}
		mu.Lock()
		if len(issueDirs) == 0 || issueDirs[0] != "asc" {
			t.Fatalf("Round 2 incremental issues scan must restore direction=asc, got %v", issueDirs)
		}
		mu.Unlock()
	})

	t.Run("all_filtered_zero_matches_advances_watermark_and_same_second_cap_no_backfill", func(t *testing.T) {
		sameSecISO := now.Add(-10 * time.Minute).Format(time.RFC3339)
		var (
			mu        sync.Mutex
			round     = 1
			issueDirs []string
		)
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
			mu.Lock()
			r := round
			if req.URL.Path == "/repos/org/zero"+"/issues" {
				issueDirs = append(issueDirs, req.URL.Query().Get("direction"))
			}
			mu.Unlock()

			switch req.URL.Path {
			case "/repos/org/zero":
				return makeMockGHResp(req, 200, `{"id":92002,"full_name":"org/zero","private":false}`, hdrs), nil
			case "/repos/org/zero/issues":
				// All closed issues -> 0 matches on initial scan, MUST still advance watermark!
				body, _ := json.Marshal([]map[string]any{
					{"number": 1, "state": "closed", "title": "Closed 1", "updated_at": sameSecISO, "html_url": "https://github.com/org/zero/issues/1"},
					{"number": 2, "state": "closed", "title": "Closed 2", "updated_at": sameSecISO, "html_url": "https://github.com/org/zero/issues/2"},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			case "/repos/org/zero/pulls":
				// 25 open PRs all at the EXACT SAME timestamp -> Round 1 ingests 20, Round 2 MUST commit 0 (no backfill)!
				var items []map[string]any
				for num := 25; num >= 1; num-- {
					items = append(items, map[string]any{
						"number": num, "state": "open", "draft": false, "title": fmt.Sprintf("SameSec PR #%d", num),
						"updated_at": sameSecISO,
						"html_url":   fmt.Sprintf("https://github.com/org/zero/pull/%d", num),
					})
				}
				_ = r
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			default:
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos": []string{"org/zero"},
		}, nil)

		s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 1 failed: %v", err)
		}
		if s1.Committed != 20 {
			t.Fatalf("Round 1 expected 0 issues + 20 same-second PRs = 20, got %d", s1.Committed)
		}

		// Verify issues watermark advanced even with 0 matched items!
		cp1, found, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		if !found {
			t.Fatalf("expected checkpoint after Round 1")
		}
		var doc1 map[string]any
		_ = json.Unmarshal(cp1.CheckpointJSON, &doc1)
		iss1 := doc1["repos"].(map[string]any)["org/zero"].(map[string]any)["issues"].(map[string]any)
		if iss1["watermark"] == nil || iss1["watermark"] == "" {
			t.Fatalf("0-matched initial scan must advance watermark, got %+v", iss1)
		}

		mu.Lock()
		round = 2
		mu.Unlock()
		s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 2 failed: %v", err)
		}
		if s2.Committed != 0 {
			t.Fatalf("Round 2 must NOT backfill remaining 5 same-second PRs, got committed=%d", s2.Committed)
		}
		mu.Lock()
		if !slices.Equal(issueDirs, []string{"desc", "asc"}) {
			t.Fatalf("expected issues direction transition [desc -> asc] after 0-match initial scan, got %v", issueDirs)
		}
		mu.Unlock()
	})

	t.Run("r6_direction_drift_rejected_in_both_initial_desc_and_incremental_asc", func(t *testing.T) {
		var (
			mu   sync.Mutex
			mode = "initial_bad_asc"
		)
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
			if req.URL.Path == "/repos/org/dirdrift" {
				return makeMockGHResp(req, 200, `{"id":92003,"full_name":"org/dirdrift","private":false}`, hdrs), nil
			}
			if req.URL.Path == "/repos/org/dirdrift/issues" {
				mu.Lock()
				m := mode
				mu.Unlock()
				sinceVal := req.URL.Query().Get("since")
				if m == "seed_empty" {
					return makeMockGHResp(req, 200, `[]`, hdrs), nil
				}
				badDir := "asc" // initial expects desc, so asc is drift
				if m == "incremental_bad_desc" {
					badDir = "desc" // incremental expects asc, so desc is drift
				}
				hdrs["Link"] = fmt.Sprintf(
					`<https://api.github.com/repositories/92003/issues?state=all&sort=updated&direction=%s&per_page=100&since=%s&page=2>; rel="next"`,
					badDir,
					url.QueryEscape(sinceVal),
				)
				body, _ := json.Marshal([]map[string]any{
					{"number": 1, "state": "open", "title": "Drift Issue", "updated_at": now.Format(time.RFC3339), "html_url": "https://github.com/org/dirdrift/issues/1"},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			}
			return makeMockGHResp(req, 200, `[]`, hdrs), nil
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                 []string{"org/dirdrift"},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
		}, nil)

		if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err == nil {
			t.Fatalf("initial desc scan must reject Link header drifted to direction=asc")
		}

		mu.Lock()
		mode = "seed_empty"
		mu.Unlock()
		if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
			t.Fatalf("seed_empty failed: %v", err)
		}

		mu.Lock()
		mode = "incremental_bad_desc"
		mu.Unlock()
		if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err == nil {
			t.Fatalf("incremental asc scan must reject Link header drifted to direction=desc")
		}
	})
}

// TestOfficialGitHubSourceV110TrackedCloseActionNotifyVsIgnoreAndReopen verifies:
//   - tracked_close_action="notify": tracked open Issue/PR close & merge push updates even when issue_state/pr_state="open"
//   - tracked_close_action="ignore": tracked open Issue/PR close & merge silently update c=true/ls without emitting messages,
//     AND subsequent reopen IS still detected and pushed!
func TestOfficialGitHubSourceV110TrackedCloseActionNotifyVsIgnoreAndReopen(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-40 * time.Minute).Format(time.RFC3339)
	t2 := now.Add(-20 * time.Minute).Format(time.RFC3339)
	t3 := now.Add(-5 * time.Minute).Format(time.RFC3339)

	for _, action := range []string{"update_entity", "notify", "ignore"} {
		t.Run("tracked_close_action_"+action, func(t *testing.T) {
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
				case "/repos/org/closeact":
					return makeMockGHResp(req, 200, `{"id":93001,"full_name":"org/closeact","private":false}`, hdrs), nil
				case "/repos/org/closeact/issues":
					state, reason, ts := "open", any(nil), t1
					if r == 2 {
						state, reason, ts = "closed", "completed", t2
					} else if r == 3 {
						state, reason, ts = "open", "reopened", t3
					}
					b, _ := json.Marshal([]map[string]any{
						{
							"number": 10, "state": state, "state_reason": reason, "title": "Tracked Issue",
							"updated_at": ts, "html_url": "https://github.com/org/closeact/issues/10",
							"user": map[string]any{"login": "alice", "type": "User"},
						},
					})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				case "/repos/org/closeact/pulls":
					state, mergedAt, ts := "open", any(nil), t1
					if r == 2 {
						state, mergedAt, ts = "closed", t2, t2
						if action == "ignore" {
							mergedAt = nil // close without merge so Round 3 can reopen cleanly
						}
					} else if r == 3 {
						state, mergedAt, ts = "open", nil, t3
					}
					b, _ := json.Marshal([]map[string]any{
						{
							"number": 20, "state": state, "draft": false, "merged_at": mergedAt, "title": "Tracked PR",
							"updated_at": ts, "html_url": "https://github.com/org/closeact/pull/20",
							"user": map[string]any{"login": "bob", "type": "User"},
						},
					})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				default:
					return makeMockGHResp(req, 200, `[]`, hdrs), nil
				}
			})

			h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
				"repos":                []string{"org/closeact"},
				"issue_state":          "open",
				"pr_state":             "open",
				"tracked_close_action": action,
				"include_releases":     false,
			}, nil)

			// Round 1: Both open -> 2 messages.
			s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil || s1.Committed != 2 {
				t.Fatalf("Round 1 (%s) expected 2 committed, got s=%+v err=%v", action, s1, err)
			}

			// Round 2: Both closed/merged.
			mu.Lock()
			round = 2
			mu.Unlock()
			s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("Round 2 (%s) failed: %v", action, err)
			}
			wantR2 := 2
			if action == "ignore" {
				wantR2 = 0
			}
			if s2.Committed != wantR2 {
				t.Fatalf("Round 2 (%s) expected committed=%d, got %d", action, wantR2, s2.Committed)
			}

			// Verify host entity observed_state recorded closed even when action="ignore" (via silent observed Entry).
			entSnap2, err := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{
				"github:93001:issue:10",
				"github:93001:pr:20",
			}, nil)
			if err != nil {
				t.Fatalf("Round 2 (%s) LookupEntitiesByBoundInstance: %v", action, err)
			}
			if entSnap2["github:93001:issue:10"].State != "closed:completed" {
				t.Fatalf("Round 2 (%s) issue entity observed_state must be closed:completed, got %+v", action, entSnap2["github:93001:issue:10"])
			}
			if action == "ignore" {
				if s2.ObservedUpdated != 2 {
					t.Fatalf("Round 2 (ignore) expected ObservedUpdated=2, got %+v", s2)
				}
				if entSnap2["github:93001:pr:20"].State != "closed" {
					t.Fatalf("Round 2 (ignore) PR entity observed_state must be closed, got %+v", entSnap2["github:93001:pr:20"])
				}
			} else if entSnap2["github:93001:pr:20"].State != "merged" {
				t.Fatalf("Round 2 (%s) PR entity observed_state must be merged, got %+v", action, entSnap2["github:93001:pr:20"])
			}

			// Round 3: Both reopened -> MUST push 2 reopen notifications in BOTH notify and ignore modes!
			mu.Lock()
			round = 3
			mu.Unlock()
			s3, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil || s3.Committed != 2 {
				t.Fatalf("Round 3 (%s) reopen expected 2 committed, got s=%+v err=%v", action, s3, err)
			}
		})
	}
}

// TestOfficialGitHubSourceV110LabelFiltersCaseInsensitiveAndExcludePrecedence verifies:
//   - include_labels & exclude_labels are case-insensitive
//   - exclude_labels strictly takes precedence over include_labels
//   - Releases (no labels field) are unaffected by include_labels/exclude_labels
func TestOfficialGitHubSourceV110LabelFiltersCaseInsensitiveAndExcludePrecedence(t *testing.T) {
	ctx := context.Background()
	nowISO := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute).Format(time.RFC3339)

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		switch req.URL.Path {
		case "/repos/org/lbls":
			return makeMockGHResp(req, 200, `{"id":94001,"full_name":"org/lbls","private":false}`, hdrs), nil
		case "/repos/org/lbls/issues":
			b, _ := json.Marshal([]map[string]any{
				{
					"number": 1, "state": "open", "title": "Match BUG uppercase", "updated_at": nowISO,
					"html_url": "https://github.com/org/lbls/issues/1",
					"labels":   []map[string]any{{"name": "BUG"}},
				},
				{
					"number": 2, "state": "open", "title": "Both include and exclude -> excluded wins", "updated_at": nowISO,
					"html_url": "https://github.com/org/lbls/issues/2",
					"labels":   []map[string]any{{"name": "security"}, {"name": "WontFix"}},
				},
				{
					"number": 3, "state": "open", "title": "No matching include label", "updated_at": nowISO,
					"html_url": "https://github.com/org/lbls/issues/3",
					"labels":   []map[string]any{{"name": "docs"}},
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		case "/repos/org/lbls/pulls":
			b, _ := json.Marshal([]map[string]any{
				{
					"number": 10, "state": "open", "draft": false, "title": "Security PR", "updated_at": nowISO,
					"html_url": "https://github.com/org/lbls/pull/10",
					"labels":   []map[string]any{{"name": "SECURITY"}},
				},
				{
					"number": 11, "state": "open", "draft": false, "title": "Excluded Noise PR", "updated_at": nowISO,
					"html_url": "https://github.com/org/lbls/pull/11",
					"labels":   []map[string]any{{"name": "bug"}, {"name": "noise"}},
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		case "/repos/org/lbls/releases":
			b, _ := json.Marshal([]map[string]any{
				{
					"id": 9901, "tag_name": "v2.0.0", "name": "v2.0.0", "draft": false, "prerelease": false,
					"published_at": nowISO, "created_at": nowISO,
					"html_url": "https://github.com/org/lbls/releases/tag/v2.0.0",
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		default:
			return makeMockGHResp(req, 404, `{}`, hdrs), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":          []string{"org/lbls"},
		"include_labels": []string{"Bug", "Security"},
		"exclude_labels": []string{"wontfix", "NOISE"},
	}, nil)

	sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow label filter test failed: %v", err)
	}
	if sum.Committed != 3 {
		t.Fatalf("expected 3 committed (Issue #1, PR #10, Release #9901), got %d", sum.Committed)
	}

	msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
	var keys []string
	for _, m := range msgs {
		keys = append(keys, githubEntityKeyFromMessage(m))
	}
	joined := strings.Join(keys, "\n")
	for _, want := range []string{"github:94001:issue:1", "github:94001:pr:10", "github:94001:release:9901"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected item %q in:\n%s", want, joined)
		}
	}
	for _, forbidden := range []string{"github:94001:issue:2", "github:94001:issue:3", "github:94001:pr:11"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("filtered item %q should NOT have been ingested:\n%s", forbidden, joined)
		}
	}
}

// TestOfficialGitHubSourceV100ToV110LegacyCheckpointCompatAndCatalogUpgrade verifies:
//   - Official catalog upgrade v1.0.0 -> v1.1.0 via ReauthorizePlugin preserves config, secrets, paused state & cleans old dir
//   - Legacy v1.0.0 checkpoint fingerprints (without `ls` field) do NOT cause false-positive updates on first v1.1.0 sync
//   - Subsequent real lifecycle transitions (open->closed, closed->reopened, draft->ready) on legacy-tracked items fire cleanly
func TestOfficialGitHubSourceV100ToV110LegacyCheckpointCompatAndCatalogUpgrade(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-30 * time.Minute)
	t2 := now.Add(-5 * time.Minute)
	t1ISO := t1.Format(time.RFC3339)
	t2ISO := t2.Format(time.RFC3339)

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
		case "/repos/org/upgrade":
			return makeMockGHResp(req, 200, `{"id":95001,"full_name":"org/upgrade","private":false}`, hdrs), nil
		case "/repos/org/upgrade/issues":
			if r == 1 {
				// Completely unchanged from v1.0.0 checkpoint!
				b, _ := json.Marshal([]map[string]any{
					{
						"number": 10, "state": "open", "state_reason": nil, "title": "Legacy Open Issue",
						"updated_at": t1ISO, "html_url": "https://github.com/org/upgrade/issues/10",
						"user": map[string]any{"login": "alice", "type": "User"},
					},
					{
						"number": 11, "state": "closed", "state_reason": "completed", "title": "Legacy Closed Issue",
						"updated_at": t1ISO, "html_url": "https://github.com/org/upgrade/issues/11",
						"user": map[string]any{"login": "alice", "type": "User"},
					},
				})
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}
			// Round 2: Issue #10 closes, Issue #11 reopens!
			b, _ := json.Marshal([]map[string]any{
				{
					"number": 10, "state": "closed", "state_reason": "completed", "title": "Legacy Open Issue",
					"updated_at": t2ISO, "html_url": "https://github.com/org/upgrade/issues/10",
					"user": map[string]any{"login": "alice", "type": "User"},
				},
				{
					"number": 11, "state": "open", "state_reason": "reopened", "title": "Legacy Closed Issue",
					"updated_at": t2ISO, "html_url": "https://github.com/org/upgrade/issues/11",
					"user": map[string]any{"login": "alice", "type": "User"},
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		case "/repos/org/upgrade/pulls":
			if r == 1 {
				// PR #20 unchanged open, PR #21 unchanged draft from v1.0.0!
				b, _ := json.Marshal([]map[string]any{
					{
						"number": 20, "state": "open", "draft": false, "merged_at": nil, "title": "Legacy Open PR",
						"updated_at": t1ISO, "html_url": "https://github.com/org/upgrade/pull/20",
						"user": map[string]any{"login": "bob", "type": "User"},
					},
					{
						"number": 21, "state": "open", "draft": true, "merged_at": nil, "title": "Legacy Draft PR",
						"updated_at": t1ISO, "html_url": "https://github.com/org/upgrade/pull/21",
						"user": map[string]any{"login": "bob", "type": "User"},
					},
				})
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}
			// Round 2: Legacy Draft PR #21 transitions to Ready for Review!
			b, _ := json.Marshal([]map[string]any{
				{
					"number": 21, "state": "open", "draft": false, "merged_at": nil, "title": "Legacy Draft PR",
					"updated_at": t2ISO, "html_url": "https://github.com/org/upgrade/pull/21",
					"user": map[string]any{"login": "bob", "type": "User"},
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		case "/repos/org/upgrade/releases":
			b, _ := json.Marshal([]map[string]any{
				{
					"id": 7001, "tag_name": "v1.0.0", "name": "v1.0.0", "draft": false, "prerelease": false,
					"published_at": t1ISO, "created_at": t1ISO,
					"html_url": "https://github.com/org/upgrade/releases/tag/v1.0.0",
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		default:
			return makeMockGHResp(req, 404, `{}`, hdrs), nil
		}
	})

	// 1. Install a v1.0.0 postperch.github-source stub into content-addressed catalog store.
	v100Src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.github-source",
  "name": "GitHub 公开仓库来源",
  "version": "1.0.0",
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
`
	catV100, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "v1.0.0",
		EntryFilename: "github-source.ts",
		SourceBytes:   []byte(v100Src),
	})
	if err != nil {
		t.Fatalf("catV100: %v", err)
	}
	catalogRoot := t.TempDir()
	h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
		mOpts.BaseTransport = transport
		mOpts.CatalogRootDir = catalogRoot
		mOpts.OfficialCatalog = catV100
	})

	v100Path, err := h.mgr.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin v1.0.0: %v", err)
	}
	v100Preview, err := h.mgr.PreviewArtifact(v100Path, "")
	if err != nil {
		t.Fatalf("PreviewArtifact v1.0.0: %v", err)
	}
	instV100, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		DisplayName:            "GitHub Legacy Upgrade",
		ArtifactPath:           v100Path,
		ExpectedArtifactSHA256: v100Preview.ArtifactSHA256,
		ExpectedManifestHash:   v100Preview.ManifestHash,
		Config: map[string]any{
			"repos": []string{"org/upgrade"},
		},
		Paused: true,
	})
	if err != nil {
		t.Fatalf("InstallPlugin v1.0.0: %v", err)
	}
	v100Dir := filepath.Dir(instV100.ArtifactPath)

	// 2. Seed a genuine v1.0.0 checkpoint (NO `ls` fields, exact v1.0.0 canonicalSnap hashes).
	legacyCP := map[string]any{
		"schema_version":     1,
		"next_repo_index":    0,
		"sweep_remaining":    0,
		"sweep_pending":      []string{},
		"sweep_done_streams": map[string]any{},
		"sweep_failed_all":   false,
		"repos": map[string]any{
			"org/upgrade": map[string]any{
				"repo_id":              95001,
				"full_name":            "org/upgrade",
				"baseline_epoch":       1,
				"backoff_until":        0,
				"consecutive_failures": 0,
				"issues": map[string]any{
					"watermark":           t1ISO,
					"candidate_watermark": nil,
					"resume":              nil,
					"history_floor":       now.Add(-24 * time.Hour).Format(time.RFC3339),
					"scan_anchor":         t1ISO,
					"baseline_epoch":      1,
					"items": map[string]any{
						"10": map[string]any{"h": sha256Hex12(`{"k":"issue","s":"open","r":""}`), "t": t1.UnixMilli(), "c": false, "u": t1.Unix(), "k": 0},
						"11": map[string]any{"h": sha256Hex12(`{"k":"issue","s":"closed","r":"completed"}`), "t": t1.UnixMilli(), "c": true, "u": t1.Unix(), "k": 0},
					},
				},
				"pulls": map[string]any{
					"watermark":           t1ISO,
					"candidate_watermark": nil,
					"resume":              nil,
					"history_floor":       now.Add(-24 * time.Hour).Format(time.RFC3339),
					"scan_anchor":         t1ISO,
					"baseline_epoch":      1,
					"items": map[string]any{
						"20": map[string]any{"h": sha256Hex12(`{"k":"pr","s":"open","d":false,"m":false,"r":[],"t":[]}`), "t": t1.UnixMilli(), "c": false, "u": t1.Unix(), "k": 0},
						"21": map[string]any{"h": sha256Hex12(`{"k":"pr","s":"open","d":true,"m":false,"r":[],"t":[]}`), "t": t1.UnixMilli(), "c": false, "u": t1.Unix(), "k": 0},
					},
				},
				"releases": map[string]any{
					"watermark":           t1ISO,
					"candidate_watermark": nil,
					"resume":              nil,
					"history_floor":       now.Add(-24 * time.Hour).Format(time.RFC3339),
					"scan_anchor":         t1ISO,
					"baseline_epoch":      1,
					"items": map[string]any{
						"7001": map[string]any{"h": sha256Hex12(`{"k":"release","p":false,"t":"v1.0.0"}`), "t": t1.UnixMilli(), "c": true, "u": t1.Unix(), "k": 0},
					},
				},
			},
		},
	}
	legacyCPBytes, _ := json.Marshal(legacyCP)
	if _, err := h.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID:     instV100.InstanceID,
		CheckpointJSON: legacyCPBytes,
		HasCheckpoint:  true,
	}); err != nil {
		t.Fatalf("seed legacy v1.0.0 checkpoint: %v", err)
	}

	// 2b. Seed the corresponding host entities (matching what v1.0.0 committed + v3->v4 migration backfilled).
	seedUpgradeEntity := func(entityKey, obsState, obsHash, title string) {
		if _, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     instV100.InstanceID,
			EntityKey:     entityKey,
			ObservedState: obsState,
			ObservedHash:  obsHash,
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "legacy:" + entityKey + ":v100",
				Change:      domain.ObservationChangeCreated,
				Kind:        "github_item",
				Title:       title,
				Content:     title,
				ContentType: domain.ContentTypeMarkdown,
			},
		}); err != nil {
			t.Fatalf("seedUpgradeEntity(%s): %v", entityKey, err)
		}
	}
	seedUpgradeEntity("github:95001:issue:10", "open", sha256Hex12(`{"k":"issue","s":"open","r":""}`), "Legacy Open Issue")
	seedUpgradeEntity("github:95001:issue:11", "closed", sha256Hex12(`{"k":"issue","s":"closed","r":"completed"}`), "Legacy Closed Issue")
	seedUpgradeEntity("github:95001:pr:20", "open", sha256Hex12(`{"k":"pr","s":"open","d":false,"m":false,"r":[],"t":[]}`), "Legacy Open PR")
	seedUpgradeEntity("github:95001:pr:21", "draft", sha256Hex12(`{"k":"pr","s":"open","d":true,"m":false,"r":[],"t":[]}`), "Legacy Draft PR")
	seedUpgradeEntity("github:95001:release:7001", "published", sha256Hex12(`{"k":"release","p":false,"t":"v1.0.0"}`), "v1.0.0")

	// 3. Switch Manager to real production OfficialCatalog() (v1.2.0), verify upgrade detected, and upgrade atomically!
	h.mgr.officialCatalog = official.OfficialCatalog()
	avail, ok := h.mgr.AvailableOfficialUpgrade(instV100)
	if !ok || avail.Version != "1.2.0" {
		t.Fatalf("expected AvailableOfficialUpgrade v1.2.0, got ok=%v item=%+v", ok, avail)
	}
	v110Path, err := h.mgr.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin v1.2.0: %v", err)
	}
	v110Preview, err := h.mgr.PreviewArtifact(v110Path, "")
	if err != nil {
		t.Fatalf("PreviewArtifact v1.2.0: %v", err)
	}
	upgraded, err := h.mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instV100.InstanceID,
		NewArtifactPath:        v110Path,
		ExpectedArtifactSHA256: v110Preview.ArtifactSHA256,
		ExpectedManifestHash:   v110Preview.ManifestHash,
	})
	if err != nil {
		t.Fatalf("ReauthorizePlugin v1.0.0->v1.2.0: %v", err)
	}
	if !upgraded.Paused {
		t.Fatalf("upgrade must preserve paused=true")
	}
	if _, statErr := os.Stat(v100Dir); !os.IsNotExist(statErr) {
		t.Fatalf("obsolete v1.0.0 dir should be reclaimed by GC, statErr=%v", statErr)
	}

	// 4. First v1.2.0 sync on unchanged items MUST commit 0 spurious messages & drop legacy checkpoint items!
	s1, err := h.mgr.SyncNow(ctx, upgraded.InstanceID)
	if err != nil {
		t.Fatalf("Round 1 post-upgrade sync failed: %v", err)
	}
	if s1.Committed != 0 {
		t.Fatalf("legacy v1.0.0 checkpoint on unchanged items must commit 0 spurious messages, got %d", s1.Committed)
	}

	cpAfterR1, _, _ := h.store.SourceCheckpointGet(ctx, upgraded.InstanceID)
	var docAfterR1 map[string]any
	_ = json.Unmarshal(cpAfterR1.CheckpointJSON, &docAfterR1)
	if gotVer, _ := docAfterR1["schema_version"].(float64); int(gotVer) != 2 {
		t.Fatalf("expected upgraded checkpoint schema_version=2, got %v", docAfterR1["schema_version"])
	}
	repoR1 := docAfterR1["repos"].(map[string]any)["org/upgrade"].(map[string]any)
	for _, sn := range []string{"issues", "pulls", "releases"} {
		if _, hasItems := repoR1[sn].(map[string]any)["items"]; hasItems {
			t.Fatalf("upgraded v1.2.0 checkpoint %s must drop legacy items map", sn)
		}
	}

	// 5. Round 2: Real lifecycle transitions (Issue #10 closed, Issue #11 reopened, Draft PR #21 Ready) -> 3 messages!
	mu.Lock()
	round = 2
	mu.Unlock()
	s2, err := h.mgr.SyncNow(ctx, upgraded.InstanceID)
	if err != nil {
		t.Fatalf("Round 2 post-upgrade sync failed: %v", err)
	}
	if s2.Committed != 3 {
		t.Fatalf("Round 2 post-upgrade expected 3 lifecycle updates (close #10, reopen #11, ready PR #21), got %d", s2.Committed)
	}
}

// R1 regression: After initial scan hits max_initial_items_per_stream=1 at timestamp T1,
// same-second lifecycle transitions on already-tracked items (Issue close, PR close, Release
// prerelease->stable with unchanged published_at=T1) MUST all be detected (3 messages) while
// untracked same-second historical items remain excluded (0 backfill).
func TestOfficialGitHubSourceV110R1SameSecondLifecycleAfterInitialCap(t *testing.T) {
	ctx := context.Background()
	t1 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	t1ISO := t1.Format(time.RFC3339)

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
		case "/repos/org/r1samesec":
			return makeMockGHResp(req, 200, `{"id":96001,"full_name":"org/r1samesec","private":false}`, hdrs), nil

		case "/repos/org/r1samesec/issues":
			state10 := "open"
			reason10 := any(nil)
			if r == 2 {
				state10 = "closed"
				reason10 = "completed"
			}
			// Round 1 (desc) returns #10 first, #9 second (both at T1).
			// Round 2 (asc) returns #9, #10 (both at exact same T1).
			items := []map[string]any{
				{
					"number": 10, "state": state10, "state_reason": reason10, "title": "Tracked Issue #10",
					"updated_at": t1ISO, "html_url": "https://github.com/org/r1samesec/issues/10",
					"user": map[string]any{"login": "alice", "type": "User"},
				},
				{
					"number": 9, "state": "open", "state_reason": nil, "title": "Untracked Older Same-Sec Issue #9",
					"updated_at": t1ISO, "html_url": "https://github.com/org/r1samesec/issues/9",
					"user": map[string]any{"login": "alice", "type": "User"},
				},
			}
			if r == 2 {
				items[0], items[1] = items[1], items[0]
			}
			b, _ := json.Marshal(items)
			return makeMockGHResp(req, 200, string(b), hdrs), nil

		case "/repos/org/r1samesec/pulls":
			state20 := "open"
			if r == 2 {
				state20 = "closed"
			}
			b, _ := json.Marshal([]map[string]any{
				{
					"number": 20, "state": state20, "draft": false, "merged_at": nil, "title": "Tracked PR #20",
					"updated_at": t1ISO, "html_url": "https://github.com/org/r1samesec/pull/20",
					"user": map[string]any{"login": "bob", "type": "User"},
				},
				{
					"number": 19, "state": "open", "draft": false, "merged_at": nil, "title": "Untracked Same-Sec PR #19",
					"updated_at": t1ISO, "html_url": "https://github.com/org/r1samesec/pull/19",
					"user": map[string]any{"login": "bob", "type": "User"},
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil

		case "/repos/org/r1samesec/releases":
			isPre30 := r == 1
			tag30 := "v1.0.0-rc.1"
			if r == 2 {
				tag30 = "v1.0.0"
			}
			b, _ := json.Marshal([]map[string]any{
				{
					"id": 30, "tag_name": tag30, "name": tag30, "draft": false, "prerelease": isPre30,
					"published_at": t1ISO, "created_at": t1ISO,
					"html_url": "https://github.com/org/r1samesec/releases/tag/" + tag30,
				},
				{
					"id": 29, "tag_name": "v0.9.9", "name": "v0.9.9", "draft": false, "prerelease": false,
					"published_at": t1ISO, "created_at": t1ISO,
					"html_url": "https://github.com/org/r1samesec/releases/tag/v0.9.9",
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil

		default:
			return makeMockGHResp(req, 404, `{}`, hdrs), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":                        []string{"org/r1samesec"},
		"include_issues":               true,
		"include_pull_requests":        true,
		"include_releases":             true,
		"include_prereleases":          true,
		"max_initial_items_per_stream": 1,
	}, nil)

	// Round 1: ingests exactly 1 per stream (#10, #20, rel 30).
	s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || s1.Committed != 3 {
		t.Fatalf("Round 1 expected 3 committed (1 per stream), got s=%+v err=%v", s1, err)
	}

	// Round 2: same-second Issue #10 close, PR #20 close, Release 30 promotion -> MUST commit exactly 3 (0 backfills!).
	mu.Lock()
	round = 2
	mu.Unlock()
	s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 2 failed: %v", err)
	}
	if s2.Committed != 3 {
		t.Fatalf("Round 2 expected 3 same-second lifecycle updates (and 0 backfills), got %d", s2.Committed)
	}

	msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
	// MessageList returns 1 head message per entity (3 entities), while EntityHistory has 2 observations per entity (6 total).
	if len(msgs) != 3 {
		t.Fatalf("expected 3 head messages (1 per entity), got %d", len(msgs))
	}
	var totalObs int
	for _, m := range msgs {
		eg, egErr := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: m.EntityID})
		if egErr != nil {
			t.Fatalf("EntityGet(%s): %v", m.EntityID, egErr)
		}
		totalObs += len(eg.Observations)
	}
	if totalObs != 6 {
		t.Fatalf("expected 6 total observations (3 initial + 3 same-second transitions), got %d", totalObs)
	}
	var ids []string
	for _, m := range msgs {
		ids = append(ids, m.ExternalID)
	}
	joined := strings.Join(ids, "\n")
	for _, forbidden := range []string{":issue:9#", ":pr:19#", ":release:29#"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("untracked same-second historical item %q was backfilled:\n%s", forbidden, joined)
		}
	}
	for _, want := range []string{
		"__obs__:github:96001:issue:10#2",
		"__obs__:github:96001:pr:20#2",
		"__obs__:github:96001:release:30#2",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected same-second transition %q in:\n%s", want, joined)
		}
	}
}

// R2 regression: A v1.0.0 checkpoint with watermark==null and an incomplete asc issues resume
// (missing direction field, next_url pointing to asc page 2, plus previously committed items)
// MUST reset to a clean v1.1.0 direction=desc baseline scan on upgrade so the newest item (#102)
// is ingested without missing it or duplicating already-committed older items (#100).
func TestOfficialGitHubSourceV110R2LegacyIncompleteAscIssuesResumeResetsToDesc(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-40 * time.Minute)
	t1 := now.Add(-20 * time.Minute)
	t2 := now.Add(-5 * time.Minute)
	t0ISO := t0.Format(time.RFC3339)
	t1ISO := t1.Format(time.RFC3339)
	t2ISO := t2.Format(time.RFC3339)

	var (
		mu      sync.Mutex
		reqURLs []string
		reqDirs []string
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		switch req.URL.Path {
		case "/repos/org/r2legacy":
			return makeMockGHResp(req, 200, `{"id":96002,"full_name":"org/r2legacy","private":false}`, hdrs), nil
		case "/repos/org/r2legacy/issues":
			mu.Lock()
			reqURLs = append(reqURLs, req.URL.String())
			reqDirs = append(reqDirs, req.URL.Query().Get("direction"))
			mu.Unlock()
			// Newest-first (desc): #102 (t2), #101 (t1), #100 (t0, already in legacy items).
			b, _ := json.Marshal([]map[string]any{
				{"number": 102, "state": "open", "title": "Newest #102", "updated_at": t2ISO, "html_url": "https://github.com/org/r2legacy/issues/102"},
				{"number": 101, "state": "open", "title": "Older #101", "updated_at": t1ISO, "html_url": "https://github.com/org/r2legacy/issues/101"},
				{"number": 100, "state": "open", "title": "Already Committed #100", "updated_at": t0ISO, "html_url": "https://github.com/org/r2legacy/issues/100"},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		default:
			return makeMockGHResp(req, 200, `[]`, hdrs), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":                        []string{"org/r2legacy"},
		"include_issues":               true,
		"include_pull_requests":        false,
		"include_releases":             false,
		"max_initial_items_per_stream": 1,
	}, nil)

	// Inject v1.0.0 checkpoint: watermark=null, legacy asc resume (no direction field, page=2), items={"100": ...}.
	floorISO := now.Add(-24 * time.Hour).Format(time.RFC3339)
	sinceISO := now.Add(-24*time.Hour - time.Second).Format(time.RFC3339)
	legacyCP := map[string]any{
		"schema_version":     1,
		"next_repo_index":    0,
		"sweep_remaining":    0,
		"sweep_pending":      []string{},
		"sweep_done_streams": map[string]any{},
		"sweep_failed_all":   false,
		"repos": map[string]any{
			"org/r2legacy": map[string]any{
				"repo_id":              96002,
				"full_name":            "org/r2legacy",
				"baseline_epoch":       1,
				"backoff_until":        0,
				"consecutive_failures": 0,
				"issues": map[string]any{
					"watermark":           nil,
					"candidate_watermark": t0ISO,
					"resume": map[string]any{
						"kind":              "issues",
						"logical_since":     floorISO,
						"next_url":          fmt.Sprintf("https://api.github.com/repositories/96002/issues?state=all&sort=updated&direction=asc&per_page=100&since=%s&page=2", url.QueryEscape(sinceISO)),
						"page_count":        1,
						"anchor_pages":      0,
						"pass_ids":          []int{},
						"pass_ids_overflow": false,
						"prev_pass_ids":     nil,
						"has_later":         true,
						"max_updated_at":    t0ISO,
					},
					"history_floor":  floorISO,
					"scan_anchor":    floorISO,
					"baseline_epoch": 1,
					"items": map[string]any{
						"100": map[string]any{
							"h": sha256Hex12(`{"k":"issue","s":"open","r":""}`),
							"t": t0.UnixMilli(),
							"c": false,
							"u": t0.Unix(),
							"k": 0,
						},
					},
				},
				"pulls":    map[string]any{"watermark": nil, "resume": nil, "baseline_epoch": 1, "items": map[string]any{}},
				"releases": map[string]any{"watermark": nil, "resume": nil, "baseline_epoch": 1, "items": map[string]any{}},
			},
		},
	}
	rawCP, _ := json.Marshal(legacyCP)
	if _, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     inst.InstanceID,
		EntityKey:     "github:96002:issue:100",
		ObservedState: "open",
		ObservedHash:  sha256Hex12(`{"k":"issue","s":"open","r":""}`),
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "legacy:github:96002:issue:100:v100",
			Change:      domain.ObservationChangeCreated,
			Kind:        "github_issue",
			Title:       "Already Committed #100",
			Content:     "Already Committed #100",
			ContentType: domain.ContentTypeMarkdown,
		},
	}); err != nil {
		t.Fatalf("seed already committed entity #100: %v", err)
	}
	if _, err := h.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID:     inst.InstanceID,
		CheckpointJSON: rawCP,
		HasCheckpoint:  true,
	}); err != nil {
		t.Fatalf("seed legacy asc resume checkpoint: %v", err)
	}

	s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow after legacy asc resume failed: %v", err)
	}
	if s1.Committed != 1 {
		t.Fatalf("expected exactly 1 newly ingested newest issue (#102), got %d", s1.Committed)
	}

	mu.Lock()
	if len(reqDirs) != 1 || reqDirs[0] != "desc" || strings.Contains(reqURLs[0], "page=2") {
		t.Fatalf("expected clean reset to page-1 direction=desc baseline scan, got dirs=%v urls=%v", reqDirs, reqURLs)
	}
	mu.Unlock()

	msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
	if len(msgs) != 2 {
		t.Fatalf("expected seeded #100 + newly ingested #102 (2 messages), got %+v", msgs)
	}
	entSnapAfter, err := h.store.LookupEntitiesByBoundInstance(ctx, inst.InstanceID, []string{
		"github:96002:issue:100",
		"github:96002:issue:101",
		"github:96002:issue:102",
	}, nil)
	if err != nil {
		t.Fatalf("LookupEntitiesByBoundInstance after legacy asc resume: %v", err)
	}
	if len(entSnapAfter) != 2 || entSnapAfter["github:96002:issue:100"].Seq != 1 || entSnapAfter["github:96002:issue:102"].Seq != 1 {
		t.Fatalf("expected preserved #100 and newly ingested #102 in host entities (without #101), got %+v", entSnapAfter)
	}

	cpAfter, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
	var docAfter map[string]any
	_ = json.Unmarshal(cpAfter.CheckpointJSON, &docAfter)
	issAfter := docAfter["repos"].(map[string]any)["org/r2legacy"].(map[string]any)["issues"].(map[string]any)
	if issAfter["resume"] != nil {
		t.Fatalf("expected resume cleared after desc baseline completion, got %+v", issAfter["resume"])
	}
	if issAfter["watermark"] != t2ISO {
		t.Fatalf("expected watermark advanced to newest #102 timestamp %q, got %v", t2ISO, issAfter["watermark"])
	}
	if _, hasItems := issAfter["items"]; hasItems {
		t.Fatalf("v1.2.0 checkpoint must drop legacy items map, got %+v", issAfter["items"])
	}
}

// R3 regression: Hitting max_initial_items_per_stream=1 MUST STILL validate Link: rel="next"
// across all three streams (Issues, PRs, Releases); an invalid/drifted Link header MUST abort
// the stream with Committed=0 and MUST NOT advance watermark.
func TestOfficialGitHubSourceV110R3InitialCapStillRejectsInvalidNextLinkAllStreams(t *testing.T) {
	ctx := context.Background()
	nowISO := time.Now().UTC().Truncate(time.Second).Add(-5 * time.Minute).Format(time.RFC3339)

	cases := []struct {
		name      string
		stream    string
		badLinkFn func(sinceVal string) string
		cfg       map[string]any
	}{
		{
			name:   "issues_initial_cap_rejects_drifted_asc_link",
			stream: "issues",
			badLinkFn: func(sinceVal string) string {
				return fmt.Sprintf(
					`<https://api.github.com/repositories/96003/issues?state=all&sort=updated&direction=asc&per_page=100&since=%s&page=2>; rel="next"`,
					url.QueryEscape(sinceVal),
				)
			},
			cfg: map[string]any{
				"repos":                        []string{"org/r3link"},
				"include_issues":               true,
				"include_pull_requests":        false,
				"include_releases":             false,
				"max_initial_items_per_stream": 1,
			},
		},
		{
			name:   "pulls_initial_cap_rejects_drifted_asc_link",
			stream: "pulls",
			badLinkFn: func(_ string) string {
				return `<https://api.github.com/repositories/96003/pulls?state=all&sort=updated&direction=asc&per_page=100&page=2>; rel="next"`
			},
			cfg: map[string]any{
				"repos":                        []string{"org/r3link"},
				"include_issues":               false,
				"include_pull_requests":        true,
				"include_releases":             false,
				"max_initial_items_per_stream": 1,
			},
		},
		{
			name:   "releases_initial_cap_rejects_unexpected_filter_param_link",
			stream: "releases",
			badLinkFn: func(_ string) string {
				return `<https://api.github.com/repositories/96003/releases?per_page=100&state=all&page=2>; rel="next"`
			},
			cfg: map[string]any{
				"repos":                        []string{"org/r3link"},
				"include_issues":               false,
				"include_pull_requests":        false,
				"include_releases":             true,
				"max_initial_items_per_stream": 1,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
				switch req.URL.Path {
				case "/repos/org/r3link":
					return makeMockGHResp(req, 200, `{"id":96003,"full_name":"org/r3link","private":false}`, hdrs), nil
				case "/repos/org/r3link/issues":
					hdrs["Link"] = tc.badLinkFn(req.URL.Query().Get("since"))
					b, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "open", "title": "Issue 1", "updated_at": nowISO, "html_url": "https://github.com/org/r3link/issues/1"},
					})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				case "/repos/org/r3link/pulls":
					hdrs["Link"] = tc.badLinkFn("")
					b, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "open", "draft": false, "title": "PR 1", "updated_at": nowISO, "html_url": "https://github.com/org/r3link/pull/1"},
					})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				case "/repos/org/r3link/releases":
					hdrs["Link"] = tc.badLinkFn("")
					b, _ := json.Marshal([]map[string]any{
						{"id": 101, "tag_name": "v1.0.0", "name": "v1.0.0", "draft": false, "prerelease": false, "published_at": nowISO, "created_at": nowISO, "html_url": "https://github.com/org/r3link/releases/tag/v1.0.0"},
					})
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				default:
					return makeMockGHResp(req, 404, `{}`, hdrs), nil
				}
			})

			h, inst := installRealOfficialGitHubSource(t, transport, tc.cfg, nil)
			if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err == nil {
				t.Fatalf("%s: expected invalid pagination link rejection even when initial cap reached", tc.name)
			}
			if msgs := listAllSourceMessages(t, h.store, inst.InstanceID); len(msgs) != 0 {
				t.Fatalf("%s: expected 0 committed messages on invalid Link, got %d", tc.name, len(msgs))
			}
			if cp, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID); err == nil && found {
				var doc map[string]any
				_ = json.Unmarshal(cp.CheckpointJSON, &doc)
				if repos, ok := doc["repos"].(map[string]any); ok {
					if r, ok := repos["org/r3link"].(map[string]any); ok {
						if st, ok := r[tc.stream].(map[string]any); ok && st["watermark"] != nil {
							t.Fatalf("%s: watermark MUST NOT advance on invalid Link, got %v", tc.name, st["watermark"])
						}
					}
				}
			}
		})
	}
}

// R4 regression: Valid GitHub label names colliding with Object.prototype keys
// ("constructor", "__proto__", "toString", "hasOwnProperty") MUST work accurately
// in both include_labels and exclude_labels without false matches or dropped filters.
func TestOfficialGitHubSourceV110R4ObjectPrototypeLabelNamesSafe(t *testing.T) {
	ctx := context.Background()
	nowISO := time.Now().UTC().Truncate(time.Second).Add(-5 * time.Minute).Format(time.RFC3339)

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
		switch req.URL.Path {
		case "/repos/org/protolbl":
			return makeMockGHResp(req, 200, `{"id":96004,"full_name":"org/protolbl","private":false}`, hdrs), nil
		case "/repos/org/protolbl/issues":
			b, _ := json.Marshal([]map[string]any{
				{
					"number": 1, "state": "open", "title": "Unlabeled issue MUST NOT pass include_labels",
					"updated_at": nowISO, "html_url": "https://github.com/org/protolbl/issues/1",
					"labels": []map[string]any{},
				},
				{
					"number": 2, "state": "open", "title": "Has constructor label",
					"updated_at": nowISO, "html_url": "https://github.com/org/protolbl/issues/2",
					"labels": []map[string]any{{"name": "constructor"}},
				},
				{
					"number": 3, "state": "open", "title": "Has toString label",
					"updated_at": nowISO, "html_url": "https://github.com/org/protolbl/issues/3",
					"labels": []map[string]any{{"name": "toString"}},
				},
				{
					"number": 4, "state": "open", "title": "Has hasOwnProperty label",
					"updated_at": nowISO, "html_url": "https://github.com/org/protolbl/issues/4",
					"labels": []map[string]any{{"name": "hasOwnProperty"}},
				},
				{
					"number": 5, "state": "open", "title": "Has constructor + __proto__ -> excluded wins",
					"updated_at": nowISO, "html_url": "https://github.com/org/protolbl/issues/5",
					"labels": []map[string]any{{"name": "constructor"}, {"name": "__proto__"}},
				},
				{
					"number": 6, "state": "open", "title": "Has constructor + valueOf -> excluded wins",
					"updated_at": nowISO, "html_url": "https://github.com/org/protolbl/issues/6",
					"labels": []map[string]any{{"name": "constructor"}, {"name": "valueOf"}},
				},
			})
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		default:
			return makeMockGHResp(req, 200, `[]`, hdrs), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":                 []string{"org/protolbl"},
		"include_issues":        true,
		"include_pull_requests": false,
		"include_releases":      false,
		"include_labels":        []string{"constructor", "toString", "hasOwnProperty"},
		"exclude_labels":        []string{"__proto__", "valueOf"},
	}, nil)

	sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow proto labels failed: %v", err)
	}
	if sum.Committed != 3 {
		t.Fatalf("expected 3 committed (#2 constructor, #3 toString, #4 hasOwnProperty), got %d", sum.Committed)
	}

	msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
	var keys []string
	for _, m := range msgs {
		keys = append(keys, githubEntityKeyFromMessage(m))
	}
	joined := strings.Join(keys, "\n")
	for _, want := range []string{":issue:2", ":issue:3", ":issue:4"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected prototype-named label issue %q in:\n%s", want, joined)
		}
	}
	for _, forbidden := range []string{":issue:1", ":issue:5", ":issue:6"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("filtered issue %q should NOT have passed:\n%s", forbidden, joined)
		}
	}

	// Verify __proto__ also works cleanly as an include_labels entry (not just exclude_labels).
	h2, inst2 := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":                 []string{"org/protolbl"},
		"include_issues":        true,
		"include_pull_requests": false,
		"include_releases":      false,
		"include_labels":        []string{"__proto__"},
	}, nil)
	sum2, err := h2.mgr.SyncNow(ctx, inst2.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow include_labels=[__proto__] failed: %v", err)
	}
	if sum2.Committed != 1 {
		t.Fatalf("expected 1 committed (#5 with __proto__ label), got %d", sum2.Committed)
	}
	msgs2 := listAllSourceMessages(t, h2.store, inst2.InstanceID)
	if len(msgs2) != 1 || !strings.HasSuffix(githubEntityKeyFromMessage(msgs2[0]), ":issue:5") {
		t.Fatalf("expected ONLY #5 for include_labels=[__proto__], got %+v", msgs2)
	}
}

func seedLegacyAscResumeWith300OldFingerprints(
	t *testing.T,
	st *store.SQLiteStore,
	instanceID string,
	repoFullName string,
	repoID int64,
	now time.Time,
) {
	t.Helper()
	ctx := context.Background()
	oldBase := now.Add(-12 * time.Hour)
	floorISO := now.Add(-24 * time.Hour).Format(time.RFC3339)
	sinceISO := now.Add(-24*time.Hour - time.Second).Format(time.RFC3339)
	oldHash := sha256Hex12(`{"k":"issue","s":"open","r":""}`)

	oldItems := make(map[string]any, 300)
	for num := 1; num <= 300; num++ {
		ts := oldBase.Add(time.Duration(num) * time.Second)
		oldItems[strconv.Itoa(num)] = map[string]any{
			"h": oldHash,
			"t": ts.UnixMilli(),
			"c": false,
			"u": ts.Unix(),
			"k": 0,
		}
	}
	maxOldISO := oldBase.Add(300 * time.Second).Format(time.RFC3339)
	legacyCP := map[string]any{
		"schema_version":     1,
		"next_repo_index":    0,
		"sweep_remaining":    0,
		"sweep_pending":      []string{},
		"sweep_done_streams": map[string]any{},
		"sweep_failed_all":   false,
		"repos": map[string]any{
			repoFullName: map[string]any{
				"repo_id":              repoID,
				"full_name":            repoFullName,
				"baseline_epoch":       1,
				"backoff_until":        0,
				"consecutive_failures": 0,
				"issues": map[string]any{
					"watermark":           nil,
					"candidate_watermark": maxOldISO,
					"resume": map[string]any{
						"kind":              "issues",
						"logical_since":     floorISO,
						"next_url":          fmt.Sprintf("https://api.github.com/repositories/%d/issues?state=all&sort=updated&direction=asc&per_page=100&since=%s&page=2", repoID, url.QueryEscape(sinceISO)),
						"page_count":        1,
						"anchor_pages":      0,
						"pass_ids":          []int{},
						"pass_ids_overflow": false,
						"prev_pass_ids":     nil,
						"has_later":         true,
						"max_updated_at":    maxOldISO,
					},
					"history_floor":  floorISO,
					"scan_anchor":    floorISO,
					"baseline_epoch": 1,
					"items":          oldItems,
				},
				"pulls":    map[string]any{"watermark": nil, "resume": nil, "baseline_epoch": 1, "items": map[string]any{}},
				"releases": map[string]any{"watermark": nil, "resume": nil, "baseline_epoch": 1, "items": map[string]any{}},
			},
		},
	}
	rawCP, err := json.Marshal(legacyCP)
	if err != nil {
		t.Fatalf("marshal legacy 300-item checkpoint: %v", err)
	}
	if _, err := st.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
		InstanceID:     instanceID,
		CheckpointJSON: rawCP,
		HasCheckpoint:  true,
	}); err != nil {
		t.Fatalf("seed legacy 300-item checkpoint: %v", err)
	}
}

// R2 Round 2 regression: When a v1.0.0 incomplete asc checkpoint already holds the full 300-item
// per-stream fingerprint capacity, eviction keeps Object.keys(items).length at 300 across pages.
// Explicit persisted resume.initial_emitted MUST enforce exact max_initial_items_per_stream caps:
//   - Scenario A: 300 old fingerprints + default cap 20 (Page 1: 90 closed + 10 open; Page 2: 100 open) -> exact 20
//   - Scenario B: 300 old fingerprints + cap 101 (Page 1: 100 open; Page 2: 100 open) -> exact 101,
//     both continuously AND across mid-page sub-batch commit failure + cross-page resume.
func TestOfficialGitHubSourceV110R2Full300OldFingerprintsInitialCapExact(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("scenario_a_300_old_cap_20_across_2_pages", func(t *testing.T) {
		const (
			repoName = "org/r2cap20"
			repoID   = int64(96201)
		)
		baseNewest := now.Add(-1 * time.Minute)
		var page1 []map[string]any
		// 90 closed (#590..#501) + 10 open (#500..#491) in desc order.
		for idx := 0; idx < 100; idx++ {
			num := 590 - idx
			state := "closed"
			if idx >= 90 {
				state = "open"
			}
			ts := baseNewest.Add(-time.Duration(idx) * time.Second).Format(time.RFC3339)
			page1 = append(page1, map[string]any{
				"number":     num,
				"state":      state,
				"title":      fmt.Sprintf("Issue #%d", num),
				"updated_at": ts,
				"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", repoName, num),
			})
		}
		var page2 []map[string]any
		// 100 open (#490..#391) in desc order.
		for idx := 0; idx < 100; idx++ {
			num := 490 - idx
			ts := baseNewest.Add(-time.Duration(100+idx) * time.Second).Format(time.RFC3339)
			page2 = append(page2, map[string]any{
				"number":     num,
				"state":      "open",
				"title":      fmt.Sprintf("Issue #%d", num),
				"updated_at": ts,
				"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", repoName, num),
			})
		}

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
			switch req.URL.Path {
			case "/repos/" + repoName:
				return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"%s","private":false}`, repoID, repoName), hdrs), nil
			case "/repos/" + repoName + "/issues", fmt.Sprintf("/repositories/%d/issues", repoID):
				if req.URL.Query().Get("direction") != "desc" {
					t.Errorf("expected direction=desc after legacy asc reset, got %s", req.URL.String())
				}
				page := req.URL.Query().Get("page")
				if page == "" || page == "1" {
					sinceVal := req.URL.Query().Get("since")
					hdrs["Link"] = fmt.Sprintf(
						`<https://api.github.com/repositories/%d/issues?state=all&sort=updated&direction=desc&per_page=100&since=%s&page=2>; rel="next"`,
						repoID, url.QueryEscape(sinceVal),
					)
					b, _ := json.Marshal(page1)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				if page == "2" {
					b, _ := json.Marshal(page2)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			default:
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                 []string{repoName},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
			// Uses default max_initial_items_per_stream = 20.
		}, nil)
		seedLegacyAscResumeWith300OldFingerprints(t, h.store, inst.InstanceID, repoName, repoID, now)

		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Scenario A SyncNow failed: %v", err)
		}
		if sum.Committed != 20 {
			t.Fatalf("Scenario A expected EXACT 20 committed messages, got %d", sum.Committed)
		}

		msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
		if len(msgs) != 20 {
			t.Fatalf("Scenario A expected EXACT 20 stored messages, got %d", len(msgs))
		}
		gotNums := make(map[int]bool, len(msgs))
		for _, m := range msgs {
			ek := githubEntityKeyFromMessage(m)
			parts := strings.Split(ek, ":")
			if len(parts) < 4 {
				t.Fatalf("unexpected entity_key %q", ek)
			}
			n, convErr := strconv.Atoi(parts[3])
			if convErr != nil {
				t.Fatalf("parse issue number from %q: %v", ek, convErr)
			}
			gotNums[n] = true
		}
		for want := 481; want <= 500; want++ {
			if !gotNums[want] {
				t.Fatalf("Scenario A missing expected issue #%d (got %d unique items)", want, len(gotNums))
			}
		}

		cpAfter, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		if err != nil || !found {
			t.Fatalf("Scenario A checkpoint missing: found=%v err=%v", found, err)
		}
		var doc map[string]any
		_ = json.Unmarshal(cpAfter.CheckpointJSON, &doc)
		iss := doc["repos"].(map[string]any)[repoName].(map[string]any)["issues"].(map[string]any)
		if iss["resume"] != nil {
			t.Fatalf("Scenario A expected resume cleared, got %+v", iss["resume"])
		}
		if iss["watermark"] != baseNewest.Format(time.RFC3339) {
			t.Fatalf("Scenario A expected watermark=%s, got %v", baseNewest.Format(time.RFC3339), iss["watermark"])
		}
	})

	t.Run("scenario_b_300_old_cap_101_continuous", func(t *testing.T) {
		const (
			repoName = "org/r2cap101"
			repoID   = int64(96202)
		)
		baseNewest := now.Add(-1 * time.Minute)
		var page1, page2 []map[string]any
		for idx := 0; idx < 100; idx++ {
			num := 600 - idx
			ts := baseNewest.Add(-time.Duration(idx) * time.Second).Format(time.RFC3339)
			page1 = append(page1, map[string]any{
				"number":     num,
				"state":      "open",
				"title":      fmt.Sprintf("Issue #%d", num),
				"updated_at": ts,
				"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", repoName, num),
			})
		}
		for idx := 0; idx < 100; idx++ {
			num := 500 - idx
			ts := baseNewest.Add(-time.Duration(100+idx) * time.Second).Format(time.RFC3339)
			page2 = append(page2, map[string]any{
				"number":     num,
				"state":      "open",
				"title":      fmt.Sprintf("Issue #%d", num),
				"updated_at": ts,
				"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", repoName, num),
			})
		}

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
			switch req.URL.Path {
			case "/repos/" + repoName:
				return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"%s","private":false}`, repoID, repoName), hdrs), nil
			case "/repos/" + repoName + "/issues", fmt.Sprintf("/repositories/%d/issues", repoID):
				page := req.URL.Query().Get("page")
				if page == "" || page == "1" {
					sinceVal := req.URL.Query().Get("since")
					hdrs["Link"] = fmt.Sprintf(
						`<https://api.github.com/repositories/%d/issues?state=all&sort=updated&direction=desc&per_page=100&since=%s&page=2>; rel="next"`,
						repoID, url.QueryEscape(sinceVal),
					)
					b, _ := json.Marshal(page1)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				if page == "2" {
					b, _ := json.Marshal(page2)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			default:
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                        []string{repoName},
			"include_issues":               true,
			"include_pull_requests":        false,
			"include_releases":             false,
			"max_initial_items_per_stream": 101,
		}, nil)
		seedLegacyAscResumeWith300OldFingerprints(t, h.store, inst.InstanceID, repoName, repoID, now)

		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Scenario B continuous SyncNow failed: %v", err)
		}
		if sum.Committed != 101 {
			t.Fatalf("Scenario B continuous expected EXACT 101 committed messages, got %d", sum.Committed)
		}
		msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
		if len(msgs) != 101 {
			t.Fatalf("Scenario B continuous expected EXACT 101 stored messages, got %d", len(msgs))
		}
		gotNums := make(map[int]bool, len(msgs))
		for _, m := range msgs {
			parts := strings.Split(githubEntityKeyFromMessage(m), ":")
			n, _ := strconv.Atoi(parts[3])
			gotNums[n] = true
		}
		for want := 500; want <= 600; want++ {
			if !gotNums[want] {
				t.Fatalf("Scenario B continuous missing expected issue #%d", want)
			}
		}
	})

	t.Run("scenario_b_300_old_cap_101_midpage_split_and_cross_page_resume", func(t *testing.T) {
		const (
			repoName = "org/r2cap101resume"
			repoID   = int64(96203)
		)
		baseNewest := now.Add(-1 * time.Minute)
		var page1, page2 []map[string]any
		for idx := 0; idx < 100; idx++ {
			num := 600 - idx
			ts := baseNewest.Add(-time.Duration(idx) * time.Second).Format(time.RFC3339)
			page1 = append(page1, map[string]any{
				"number":     num,
				"state":      "open",
				"title":      fmt.Sprintf("Issue #%d", num),
				"updated_at": ts,
				"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", repoName, num),
			})
		}
		for idx := 0; idx < 100; idx++ {
			num := 500 - idx
			ts := baseNewest.Add(-time.Duration(100+idx) * time.Second).Format(time.RFC3339)
			page2 = append(page2, map[string]any{
				"number":     num,
				"state":      "open",
				"title":      fmt.Sprintf("Issue #%d", num),
				"updated_at": ts,
				"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", repoName, num),
			})
		}

		var (
			mu         sync.Mutex
			failPage2  = true
			page2Calls = 0
		)
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4900"}
			switch req.URL.Path {
			case "/repos/" + repoName:
				return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":"%s","private":false}`, repoID, repoName), hdrs), nil
			case "/repos/" + repoName + "/issues", fmt.Sprintf("/repositories/%d/issues", repoID):
				page := req.URL.Query().Get("page")
				if page == "" || page == "1" {
					sinceVal := req.URL.Query().Get("since")
					hdrs["Link"] = fmt.Sprintf(
						`<https://api.github.com/repositories/%d/issues?state=all&sort=updated&direction=desc&per_page=100&since=%s&page=2>; rel="next"`,
						repoID, url.QueryEscape(sinceVal),
					)
					b, _ := json.Marshal(page1)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				if page == "2" {
					mu.Lock()
					page2Calls++
					shouldFail := failPage2
					mu.Unlock()
					if shouldFail {
						return makeMockGHResp(req, 503, `{"message":"transient upstream 503"}`, hdrs), nil
					}
					b, _ := json.Marshal(page2)
					return makeMockGHResp(req, 200, string(b), hdrs), nil
				}
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			default:
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			}
		})

		cfg := map[string]any{
			"repos":                        []string{repoName},
			"include_issues":               true,
			"include_pull_requests":        false,
			"include_releases":             false,
			"max_initial_items_per_stream": 101,
		}
		h, inst := installRealOfficialGitHubSource(t, transport, cfg, nil)
		seedLegacyAscResumeWith300OldFingerprints(t, h.store, inst.InstanceID, repoName, repoID, now)

		// Fault 1: Fail Page 1's 2nd sub-batch commit (callIndex == 2) right after first 50 items commit.
		obs := &observingFaultCommitter{
			inner: NewSQLiteBatchCommitter(h.store),
			beforeReq: func(callIndex int, _ plugins.BatchCommitRequest) error {
				if callIndex == 2 {
					return errors.New("injected mid-page sub-batch commit failure")
				}
				return nil
			},
		}
		sb := buildRealOfficialGitHubSandbox(t, h.store, inst.InstanceID, cfg, nil, transport, obs)

		// Run 1: Commits sub-batch 1 (50 items), fails on sub-batch 2 -> rollback leaves initial_emitted=50 on Page 1.
		if _, err := callOfficialSyncDirect(t, h.store, sb, inst.InstanceID); err == nil {
			t.Fatalf("Run 1 expected injected mid-page sub-batch failure, got nil")
		}
		if msgs := listAllSourceMessages(t, h.store, inst.InstanceID); len(msgs) != 50 {
			t.Fatalf("Run 1 expected 50 committed messages before mid-page failure, got %d", len(msgs))
		}
		cp1, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		var doc1 map[string]any
		_ = json.Unmarshal(cp1.CheckpointJSON, &doc1)
		res1 := doc1["repos"].(map[string]any)[repoName].(map[string]any)["issues"].(map[string]any)["resume"].(map[string]any)
		if got, ok := res1["initial_emitted"].(float64); !ok || int(got) != 50 {
			t.Fatalf("Run 1 expected persisted resume.initial_emitted=50, got %+v", res1)
		}
		if strings.Contains(fmt.Sprint(res1["next_url"]), "page=2") {
			t.Fatalf("Run 1 mid-page failure MUST keep resume.next_url on Page 1, got %v", res1["next_url"])
		}

		// Run 2: Clear commit fault; completes remaining 50 items of Page 1 (initial_emitted=100, next_url=Page 2),
		// then hits transient 503 on Page 2.
		obs.mu.Lock()
		obs.beforeReq = nil
		obs.mu.Unlock()
		if _, err := callOfficialSyncDirect(t, h.store, sb, inst.InstanceID); err != nil {
			// Single repo transient HTTP failure is handled internally via backoff/partial failure and returns summary;
			// either error or non-error is fine as long as Page 1 committed cleanly and Page 2 stayed resumable.
			t.Logf("Run 2 returned err=%v (expected transient 503)", err)
		}
		if msgs := listAllSourceMessages(t, h.store, inst.InstanceID); len(msgs) != 100 {
			t.Fatalf("Run 2 expected exactly 100 cumulative committed messages after Page 1 completion, got %d", len(msgs))
		}
		cp2, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		var doc2 map[string]any
		_ = json.Unmarshal(cp2.CheckpointJSON, &doc2)
		repo2 := doc2["repos"].(map[string]any)[repoName].(map[string]any)
		res2 := repo2["issues"].(map[string]any)["resume"].(map[string]any)
		if got, ok := res2["initial_emitted"].(float64); !ok || int(got) != 100 {
			t.Fatalf("Run 2 expected persisted resume.initial_emitted=100, got %+v", res2)
		}
		if !strings.Contains(fmt.Sprint(res2["next_url"]), "page=2") {
			t.Fatalf("Run 2 expected resume.next_url advanced to Page 2, got %v", res2["next_url"])
		}

		// Clear repo backoff_until so Run 3 can resume Page 2 immediately without sleeping.
		repo2["backoff_until"] = 0
		cp2Cleared, _ := json.Marshal(doc2)
		if _, err := h.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
			InstanceID:     inst.InstanceID,
			CheckpointJSON: cp2Cleared,
			HasCheckpoint:  true,
		}); err != nil {
			t.Fatalf("clear backoff_until before Run 3: %v", err)
		}

		// Run 3: Page 2 succeeds -> MUST commit ONLY 1 remaining item (#500) to reach exact 101!
		mu.Lock()
		failPage2 = false
		mu.Unlock()
		if _, err := callOfficialSyncDirect(t, h.store, sb, inst.InstanceID); err != nil {
			t.Fatalf("Run 3 failed: %v", err)
		}
		msgs3 := listAllSourceMessages(t, h.store, inst.InstanceID)
		if len(msgs3) != 101 {
			t.Fatalf("Run 3 expected EXACT 101 cumulative committed messages, got %d", len(msgs3))
		}
		gotNums := make(map[int]bool, len(msgs3))
		for _, m := range msgs3 {
			parts := strings.Split(githubEntityKeyFromMessage(m), ":")
			n, _ := strconv.Atoi(parts[3])
			gotNums[n] = true
		}
		for want := 500; want <= 600; want++ {
			if !gotNums[want] {
				t.Fatalf("Run 3 missing expected issue #%d", want)
			}
		}

		cp3, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		var doc3 map[string]any
		_ = json.Unmarshal(cp3.CheckpointJSON, &doc3)
		iss3 := doc3["repos"].(map[string]any)[repoName].(map[string]any)["issues"].(map[string]any)
		if iss3["resume"] != nil {
			t.Fatalf("Run 3 expected resume cleared after reaching cap 101, got %+v", iss3["resume"])
		}
		if iss3["watermark"] != baseNewest.Format(time.RFC3339) {
			t.Fatalf("Run 3 expected watermark=%s, got %v", baseNewest.Format(time.RFC3339), iss3["watermark"])
		}
		mu.Lock()
		if page2Calls < 2 {
			t.Fatalf("expected Page 2 to be requested at least twice (503 then 200), got %d", page2Calls)
		}
		mu.Unlock()
	})
}
