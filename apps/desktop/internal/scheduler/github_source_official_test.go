package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

func makeMockGHResp(req *http.Request, status int, body string, headers map[string]string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func installRealOfficialGitHubSource(
	t *testing.T,
	transport http.RoundTripper,
	cfg map[string]any,
	secMap map[string]string,
) (*testHarness, domain.PluginInstance) {
	t.Helper()
	h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
		mOpts.BaseTransport = transport
		mOpts.CatalogRootDir = t.TempDir()
		mOpts.OfficialCatalog = official.OfficialCatalog()
	})
	matPath, err := h.mgr.MaterializeOfficialPlugin("postperch.github-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin(postperch.github-source): %v", err)
	}
	preview, err := h.mgr.PreviewArtifact(matPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst, err := h.mgr.InstallPlugin(context.Background(), InstallPluginInput{
		DisplayName:            "GitHub Official Test",
		ArtifactPath:           matPath,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 cfg,
		Secrets:                secMap,
		Paused:                 true,
	})
	if err != nil {
		t.Fatalf("InstallPlugin(postperch.github-source): %v", err)
	}
	return h, inst
}

func listAllSourceMessages(t *testing.T, st *store.SQLiteStore, sourceID string) []domain.Message {
	t.Helper()
	var out []domain.Message
	var cursor *string
	limit := 100
	for {
		page, err := st.MessageList(context.Background(), domain.MessageListInput{
			SourceID: &sourceID,
			Limit:    &limit,
			Cursor:   cursor,
		})
		if err != nil {
			t.Fatalf("MessageList: %v", err)
		}
		out = append(out, page.Messages...)
		if page.NextCursor == nil {
			break
		}
		cursor = page.NextCursor
	}
	return out
}

func TestOfficialGitHubSourceThreeStreamsAndFormatting(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-2 * time.Hour).Format(time.RFC3339)
	t2 := now.Add(-90 * time.Minute).Format(time.RFC3339)
	t3 := now.Add(-60 * time.Minute).Format(time.RFC3339)
	t4 := now.Add(-30 * time.Minute).Format(time.RFC3339)
	t5 := now.Add(-15 * time.Minute).Format(time.RFC3339)

	// Long multi-byte UTF-8 body (CJK + 4-byte emoji surrogate pairs) to test exact UTF-8 truncation <= 1024 B.
	longEmojiBody := strings.Repeat("中文测试内容🚀🎉✨", 80)

	var (
		mu              sync.Mutex
		round           = 1
		sawCondHeader   bool
		metaHits        int
		includePrerel   = false
		releaseTag      = "v1.0.0-rc.1"
		releaseIsPrerel = true
	)

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		r := round
		relTag := releaseTag
		relPre := releaseIsPrerel
		if req.URL.Path == "/repos/lotwt/postperch" {
			metaHits++
			if req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" {
				sawCondHeader = true
			}
		}
		mu.Unlock()

		hdrs := map[string]string{
			"X-RateLimit-Limit":     "5000",
			"X-RateLimit-Remaining": "4990",
		}
		switch req.URL.Path {
		case "/repos/lotwt/postperch":
			return makeMockGHResp(req, 200, `{"id":10001,"full_name":"LoTwT/PostPerch","private":false}`, hdrs), nil

		case "/repos/lotwt/postperch/issues":
			switch r {
			case 1:
				// Issue #10 (with CJK/emoji long body + GitHub labels + unsafe html_url), plus PR #11 (must be filtered!).
				items := []map[string]any{
					{
						"number":       10,
						"state":        "open",
						"state_reason": nil,
						"title":        "支持 GitHub Releases 增量同步",
						"body":         longEmojiBody,
						"updated_at":   t1,
						"html_url":     "javascript:alert(1)", // unsafe -> must fall back to canonical https://github.com/LoTwT/PostPerch/issues/10
						"user":         map[string]any{"login": "alice"},
						"labels":       []map[string]any{{"name": "bug"}, {"name": "priority/high"}},
					},
					{
						"number":       11,
						"state":        "open",
						"title":        "PR returned by /issues must be ignored",
						"updated_at":   t1,
						"html_url":     "https://github.com/LoTwT/PostPerch/pull/11",
						"pull_request": map[string]any{"url": "https://api.github.com/repos/LoTwT/PostPerch/pulls/11"},
					},
				}
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			case 2:
				// Issue #10 comment-only updated_at bump (same state -> must NOT emit message!), then closed in round 3.
				items := []map[string]any{
					{
						"number":       10,
						"state":        "open",
						"state_reason": nil,
						"title":        "支持 GitHub Releases 增量同步",
						"body":         "edited body only",
						"updated_at":   t2,
						"html_url":     "https://github.com/LoTwT/PostPerch/issues/10",
						"user":         map[string]any{"login": "alice"},
						"labels":       []map[string]any{{"name": "bug"}},
					},
				}
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			case 3:
				// Issue #10 closed (completed).
				items := []map[string]any{
					{
						"number":       10,
						"state":        "closed",
						"state_reason": "completed",
						"title":        "支持 GitHub Releases 增量同步",
						"body":         "Done",
						"updated_at":   t3,
						"html_url":     "https://github.com/LoTwT/PostPerch/issues/10",
						"user":         map[string]any{"login": "alice"},
						"labels":       []map[string]any{{"name": "bug"}},
					},
				}
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			default:
				// Round 4: Issue #10 reopened (A -> B -> A must create a new message with seq=3!).
				items := []map[string]any{
					{
						"number":       10,
						"state":        "open",
						"state_reason": "reopened",
						"title":        "支持 GitHub Releases 增量同步",
						"body":         "Reopened for edge case",
						"updated_at":   t4,
						"html_url":     "https://github.com/LoTwT/PostPerch/issues/10",
						"user":         map[string]any{"login": "alice"},
						"labels":       []map[string]any{{"name": "bug"}},
					},
				}
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}

		case "/repos/lotwt/postperch/pulls":
			switch r {
			case 1:
				items := []map[string]any{
					{
						"number":              20,
						"state":               "open",
						"draft":               true,
						"merged_at":           nil,
						"title":               "feat: desktop official github source",
						"body":                "PR body markdown",
						"updated_at":          t1,
						"html_url":            "https://github.com/LoTwT/PostPerch/pull/20",
						"user":                map[string]any{"login": "bob"},
						"labels":              []map[string]any{{"name": "enhancement"}},
						"requested_reviewers": []map[string]any{{"login": "carol"}},
						"requested_teams":     []map[string]any{{"slug": "core-reviewers"}},
					},
				}
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			case 2:
				// Same PR, reviewer order flipped only -> NO noise message!
				items := []map[string]any{
					{
						"number":              20,
						"state":               "open",
						"draft":               true,
						"merged_at":           nil,
						"title":               "feat: desktop official github source",
						"body":                "PR body markdown",
						"updated_at":          t2,
						"html_url":            "https://github.com/LoTwT/PostPerch/pull/20",
						"user":                map[string]any{"login": "bob"},
						"requested_reviewers": []map[string]any{{"login": "Carol"}},
						"requested_teams":     []map[string]any{{"slug": "core-reviewers"}},
					},
				}
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			default:
				// Merged PR
				items := []map[string]any{
					{
						"number":              20,
						"state":               "closed",
						"draft":               false,
						"merged_at":           t3,
						"title":               "feat: desktop official github source",
						"body":                "Merged!",
						"updated_at":          t3,
						"html_url":            "https://github.com/LoTwT/PostPerch/pull/20",
						"user":                map[string]any{"login": "bob"},
						"requested_reviewers": []map[string]any{},
						"requested_teams":     []map[string]any{},
					},
				}
				b, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(b), hdrs), nil
			}

		case "/repos/lotwt/postperch/releases":
			items := []map[string]any{
				{
					// Draft release -> always filtered
					"id":           9001,
					"tag_name":     "v0.0.1-draft",
					"name":         "Draft Release",
					"draft":        true,
					"prerelease":   false,
					"published_at": t1,
					"created_at":   t1,
					"html_url":     "https://github.com/LoTwT/PostPerch/releases/tag/v0.0.1-draft",
					"body":         "draft",
				},
				{
					// Stable release whose name == tag_name (must NOT duplicate v0.9.0 in title!)
					"id":           9002,
					"tag_name":     "v0.9.0",
					"name":         "v0.9.0",
					"draft":        false,
					"prerelease":   false,
					"published_at": t1,
					"created_at":   t1,
					"html_url":     "https://github.com/LoTwT/PostPerch/releases/tag/v0.9.0",
					"author":       map[string]any{"login": "release-bot"},
					"body":         "Stable release notes",
				},
				{
					// Prerelease (filtered when include_prereleases=false; promoted to stable in round 4)
					"id":           9003,
					"tag_name":     relTag,
					"name":         "Release Candidate 1",
					"draft":        false,
					"prerelease":   relPre,
					"published_at": t5,
					"created_at":   t1,
					"html_url":     "https://github.com/LoTwT/PostPerch/releases/tag/" + relTag,
					"author":       map[string]any{"login": "release-bot"},
					"body":         "RC notes",
				},
			}
			b, _ := json.Marshal(items)
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		default:
			return makeMockGHResp(req, 404, `{"message":"not found"}`, hdrs), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":                 []string{"LoTwT/PostPerch"},
		"include_issues":        true,
		"include_pull_requests": true,
		"include_releases":      true,
		"include_prereleases":   includePrerel,
		"max_content_bytes":     1024,
	}, nil)

	// Round 1: expects 3 messages (Issue #10, PR #20, Stable Release 9002). Draft 9001, Prerelease 9003, and PR #11 in /issues filtered.
	sum1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 1 SyncNow: %v", err)
	}
	if sum1.Committed != 3 {
		t.Fatalf("Round 1 committed = %d, want 3", sum1.Committed)
	}
	mu.Lock()
	if sawCondHeader {
		t.Fatalf("metadata preflight MUST NEVER send If-None-Match or If-Modified-Since")
	}
	mu.Unlock()

	msgs1 := listAllSourceMessages(t, h.store, inst.InstanceID)
	if len(msgs1) != 3 {
		t.Fatalf("expected 3 messages after Round 1, got %d", len(msgs1))
	}

	var issueMsg, prMsg, relMsg *domain.Message
	for i := range msgs1 {
		m := &msgs1[i]
		// Zero PostPerch triage label pollution!
		if len(m.Labels) != 0 {
			t.Fatalf("message %s polluted PostPerch triage labels: %v", m.ExternalID, m.Labels)
		}
		if len(m.Content) > 1024 {
			t.Fatalf("message %s content exceeded max_content_bytes=1024: got %d bytes", m.ExternalID, len(m.Content))
		}
		if !utf8.ValidString(m.Content) {
			t.Fatalf("message %s content contains invalid UTF-8 after truncation", m.ExternalID)
		}
		switch m.Kind {
		case "github.issue":
			issueMsg = m
		case "github.pull_request":
			prMsg = m
		case "github.release":
			relMsg = m
		}
	}
	if issueMsg == nil || prMsg == nil || relMsg == nil {
		t.Fatalf("expected issue, pr, and release messages, got issue=%v pr=%v rel=%v", issueMsg != nil, prMsg != nil, relMsg != nil)
	}
	// Verify unsafe html_url fell back to canonical https://github.com/LoTwT/PostPerch/issues/10
	if issueMsg.OriginalURL == nil || *issueMsg.OriginalURL != "https://github.com/LoTwT/PostPerch/issues/10" {
		t.Fatalf("unsafe html_url did not fall back safely: %v", issueMsg.OriginalURL)
	}
	if !strings.Contains(issueMsg.Content, "GitHub 原仓标签: bug, priority/high") {
		t.Fatalf("issue content missing GitHub repo labels in structured header:\n%s", issueMsg.Content)
	}
	if !strings.Contains(prMsg.Content, "评审人: @carol, team:core-reviewers") {
		t.Fatalf("PR content missing reviewers in structured header:\n%s", prMsg.Content)
	}
	// Verify release title does NOT repeat tag_name when name == tag_name
	if strings.Contains(relMsg.Title, "v0.9.0 — v0.9.0") || !strings.Contains(relMsg.Title, "v0.9.0") {
		t.Fatalf("release title duplicated or lost tag_name: %q", relMsg.Title)
	}
	if !strings.HasPrefix(relMsg.ExternalID, "github:10001:release:9002:e1:s1:") {
		t.Fatalf("release external_id not bound to numeric release.id: %q", relMsg.ExternalID)
	}

	// Verify checkpoint does NOT store plaintext reviewers or body text!
	cp, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
	if err != nil || !found {
		t.Fatalf("SourceCheckpointGet: found=%v err=%v", found, err)
	}
	cpStr := string(cp.CheckpointJSON)
	for _, forbidden := range []string{"carol", "core-reviewers", "中文测试内容", "PR body markdown"} {
		if strings.Contains(cpStr, forbidden) {
			t.Fatalf("compact checkpoint leaked body/reviewer string %q: %s", forbidden, cpStr)
		}
	}

	// Round 2: comment-only / order-only bumps -> 0 new messages!
	mu.Lock()
	round = 2
	mu.Unlock()
	sum2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 2 SyncNow: %v", err)
	}
	if sum2.Committed != 0 {
		t.Fatalf("Round 2 noise bumps should commit 0 messages, got %d", sum2.Committed)
	}

	// Round 3: enable include_prereleases=true, Issue #10 closed, PR #20 merged -> 3 new messages!
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config: map[string]any{
			"repos":                 []string{"LoTwT/PostPerch"},
			"include_issues":        true,
			"include_pull_requests": true,
			"include_releases":      true,
			"include_prereleases":   true,
			"max_content_bytes":     1024,
		},
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(include_prereleases=true): %v", err)
	}
	mu.Lock()
	round = 3
	mu.Unlock()
	sum3, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 3 SyncNow: %v", err)
	}
	if sum3.Committed != 3 {
		t.Fatalf("Round 3 committed = %d, want 3 (issue closed, pr merged, prerelease 9003)", sum3.Committed)
	}

	// Round 4: Issue #10 reopened (A->B->A, seq=3) AND Release 9003 promoted to stable with updated tag v1.0.0 (same release.id=9003 -> seq=2!)
	mu.Lock()
	round = 4
	releaseIsPrerel = false
	releaseTag = "v1.0.0"
	mu.Unlock()
	sum4, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 4 SyncNow: %v", err)
	}
	if sum4.Committed != 2 {
		t.Fatalf("Round 4 committed = %d, want 2 (issue reopened + release promoted)", sum4.Committed)
	}

	allMsgs := listAllSourceMessages(t, h.store, inst.InstanceID)
	if len(allMsgs) != 8 {
		t.Fatalf("expected 8 total messages across 4 rounds, got %d", len(allMsgs))
	}
	var foundReopened, foundPromoted bool
	for _, m := range allMsgs {
		if strings.HasPrefix(m.ExternalID, "github:10001:issue:10:e1:s3:") {
			foundReopened = true
		}
		if strings.HasPrefix(m.ExternalID, "github:10001:release:9003:e1:s2:") && strings.Contains(m.Content, "预发布转为正式版") {
			foundPromoted = true
		}
	}
	if !foundReopened {
		t.Fatalf("missing A->B->A reopened issue message with seq=3")
	}
	if !foundPromoted {
		t.Fatalf("missing promoted release message bound to release.id=9003 seq=2")
	}
	mu.Lock()
	if metaHits != 4 {
		t.Fatalf("expected full metadata preflight on every round (4), got %d", metaHits)
	}
	mu.Unlock()
}

func TestOfficialGitHubSourceStateMachinesAndDerivedPagination(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	anchorSec := now.Add(-2 * time.Hour).Format(time.RFC3339)
	laterSec := now.Add(-1 * time.Hour).Format(time.RFC3339)
	oldRelSec := now.Add(-72 * time.Hour).Format(time.RFC3339)
	recentRelSec := now.Add(-30 * time.Minute).Format(time.RFC3339)

	var (
		mu                sync.Mutex
		issueSinceQueries []string
		derivedPathsHit   []string
	)

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{
			"X-RateLimit-Limit":     "5000",
			"X-RateLimit-Remaining": "4950",
		}
		path := req.URL.Path
		q := req.URL.Query()
		if strings.HasPrefix(path, "/repositories/20002/") {
			mu.Lock()
			derivedPathsHit = append(derivedPathsHit, path+"?"+req.URL.RawQuery)
			mu.Unlock()
		}

		switch path {
		case "/repos/octo/state-test":
			return makeMockGHResp(req, 200, `{"id":20002,"full_name":"octo/state-test","private":false}`, hdrs), nil

		case "/repos/octo/state-test/issues", "/repositories/20002/issues":
			page := q.Get("page")
			if page == "" || page == "1" {
				sinceVal := q.Get("since")
				mu.Lock()
				issueSinceQueries = append(issueSinceQueries, sinceVal)
				mu.Unlock()
				// If re-anchored past anchorSec, return only later issue #3 on single page.
				if parsed, err := time.Parse(time.RFC3339, sinceVal); err == nil && !parsed.Before(now.Add(-2*time.Hour)) {
					body, _ := json.Marshal([]map[string]any{
						{"number": 3, "state": "open", "title": "Later Issue", "updated_at": laterSec, "html_url": "https://github.com/octo/state-test/issues/3"},
					})
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}
				// Multi-page same-second burst: page 1 has issue #1 at anchorSec, Link -> /repositories/20002/issues?page=2
				hdrs["Link"] = `<https://api.github.com/repositories/20002/issues?state=all&sort=updated&direction=asc&per_page=100&page=2>; rel="next"`
				body, _ := json.Marshal([]map[string]any{
					{"number": 1, "state": "open", "title": "Same-sec #1", "updated_at": anchorSec, "html_url": "https://github.com/octo/state-test/issues/1"},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			}
			// Page 2 has issue #2 at same anchorSec plus later issue #3.
			body, _ := json.Marshal([]map[string]any{
				{"number": 2, "state": "open", "title": "Same-sec #2", "updated_at": anchorSec, "html_url": "https://github.com/octo/state-test/issues/2"},
				{"number": 3, "state": "open", "title": "Later Issue", "updated_at": laterSec, "html_url": "https://github.com/octo/state-test/issues/3"},
			})
			return makeMockGHResp(req, 200, string(body), hdrs), nil

		case "/repos/octo/state-test/pulls", "/repositories/20002/pulls":
			// 7 pages of descending PRs (> MAX_PAGES_PER_STREAM = 5) so Run 1 must stop at page 5 with resume != nil & watermark == nil!
			pageNum := 1
			if p := q.Get("page"); p != "" {
				pageNum, _ = strconv.Atoi(p)
			}
			prNum := 100 - pageNum
			var prUpdated string
			if pageNum <= 6 {
				prUpdated = now.Add(-time.Duration(pageNum*10) * time.Minute).Format(time.RFC3339)
				hdrs["Link"] = fmt.Sprintf(`<https://api.github.com/repositories/20002/pulls?state=all&sort=updated&direction=desc&per_page=100&page=%d>; rel="next"`, pageNum+1)
			} else {
				// Page 7 is strictly older than 24h history_floor -> triggers stop_before termination!
				prUpdated = now.Add(-48 * time.Hour).Format(time.RFC3339)
			}
			body, _ := json.Marshal([]map[string]any{
				{
					"number":     prNum,
					"state":      "open",
					"draft":      false,
					"title":      fmt.Sprintf("PR page %d", pageNum),
					"updated_at": prUpdated,
					"html_url":   fmt.Sprintf("https://github.com/octo/state-test/pull/%d", prNum),
				},
			})
			return makeMockGHResp(req, 200, string(body), hdrs), nil

		case "/repos/octo/state-test/releases", "/repositories/20002/releases":
			page := q.Get("page")
			if page == "" || page == "1" {
				// Non-monotonic page 1: first item is OLD (< stop_before), second item is RECENT (>= stop_before)!
				// Must NOT stop on first old item; must ingest second item and follow Link to page 2!
				hdrs["Link"] = `<https://api.github.com/repositories/20002/releases?per_page=100&page=2>; rel="next"`
				body, _ := json.Marshal([]map[string]any{
					{
						"id":           501,
						"tag_name":     "v0.1.0-old",
						"name":         "Old Backport",
						"draft":        false,
						"prerelease":   false,
						"published_at": oldRelSec,
						"created_at":   oldRelSec,
						"html_url":     "https://github.com/octo/state-test/releases/tag/v0.1.0-old",
					},
					{
						"id":           502,
						"tag_name":     "v2.0.0",
						"name":         "Recent Major",
						"draft":        false,
						"prerelease":   false,
						"published_at": recentRelSec,
						"created_at":   recentRelSec,
						"html_url":     "https://github.com/octo/state-test/releases/tag/v2.0.0",
					},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			}
			// Page 2: ALL valid releases are older than stop_before -> MUST stop here without requesting page 3!
			hdrs["Link"] = `<https://api.github.com/repositories/20002/releases?per_page=100&page=3>; rel="next"`
			body, _ := json.Marshal([]map[string]any{
				{
					"id":           500,
					"tag_name":     "v0.0.9",
					"name":         "Ancient",
					"draft":        false,
					"prerelease":   false,
					"published_at": oldRelSec,
					"created_at":   oldRelSec,
					"html_url":     "https://github.com/octo/state-test/releases/tag/v0.0.9",
				},
			})
			return makeMockGHResp(req, 200, string(body), hdrs), nil

		default:
			return makeMockGHResp(req, 404, `{"message":"not found"}`, hdrs), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos":                  []string{"octo/state-test"},
		"initial_lookback_hours": 24,
	}, nil)

	// Run 1: Issues completes via derived /repositories/20002/issues, Releases completes via non-monotonic page 1 + whole-page-old page 2,
	// while PRs hits MAX_PAGES_PER_STREAM=5 and leaves resume != nil with watermark == nil!
	sum1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Run 1 SyncNow: %v", err)
	}
	if sum1.NextDelay != 10*time.Second {
		t.Fatalf("expected short resume delay 10s when page budget hit, got %v", sum1.NextDelay)
	}

	cp1, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
	if err != nil || !found {
		t.Fatalf("SourceCheckpointGet after Run 1: found=%v err=%v", found, err)
	}
	var parsed1 map[string]any
	if err := json.Unmarshal(cp1.CheckpointJSON, &parsed1); err != nil {
		t.Fatalf("unmarshal cp1: %v", err)
	}
	repo1 := parsed1["repos"].(map[string]any)["octo/state-test"].(map[string]any)
	pulls1 := repo1["pulls"].(map[string]any)
	if pulls1["watermark"] != nil {
		t.Fatalf("pulls watermark must NOT advance while resume is active, got %v", pulls1["watermark"])
	}
	if pulls1["resume"] == nil {
		t.Fatalf("pulls resume must be persisted when hitting page budget")
	}
	if pulls1["candidate_watermark"] == nil {
		t.Fatalf("pulls candidate_watermark must be persisted from page 1")
	}
	candWM := pulls1["candidate_watermark"].(string)

	// Verify page 3 of releases was NEVER requested (stopped on whole-page-old page 2).
	mu.Lock()
	for _, dp := range derivedPathsHit {
		if strings.Contains(dp, "/releases") && strings.Contains(dp, "page=3") {
			t.Fatalf("releases should have stopped after whole-page-old page 2, but requested %s", dp)
		}
	}
	if len(issueSinceQueries) == 0 {
		t.Fatalf("expected issues since queries recorded")
	}
	// Verify initial since = history_floor - 1s!
	issues1 := repo1["issues"].(map[string]any)
	histFloor, _ := time.Parse(time.RFC3339, issues1["history_floor"].(string))
	firstSince, _ := time.Parse(time.RFC3339, issueSinceQueries[0])
	if histFloor.Sub(firstSince) != time.Second {
		t.Fatalf("expected first issues since (%s) = history_floor (%s) - 1s", firstSince, histFloor)
	}
	mu.Unlock()

	// Run 2: PRs resumes from page 6 -> page 7 (< stop_before) -> advances watermark to candWM & clears resume!
	sum2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Run 2 SyncNow: %v", err)
	}
	if sum2.Committed != 1 {
		t.Fatalf("Run 2 should commit remaining 1 PR from page 6, got %d", sum2.Committed)
	}
	if sum2.NextDelay != 300*time.Second {
		t.Fatalf("Run 2 complete should return poll_interval_seconds 300s, got %v", sum2.NextDelay)
	}

	cp2, _, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SourceCheckpointGet after Run 2: %v", err)
	}
	var parsed2 map[string]any
	_ = json.Unmarshal(cp2.CheckpointJSON, &parsed2)
	pulls2 := parsed2["repos"].(map[string]any)["octo/state-test"].(map[string]any)["pulls"].(map[string]any)
	if pulls2["resume"] != nil {
		t.Fatalf("pulls resume should be cleared after completion, got %v", pulls2["resume"])
	}
	if pulls2["watermark"] != candWM {
		t.Fatalf("pulls watermark = %v, want candidate_watermark %q", pulls2["watermark"], candWM)
	}

	// Verify all 3 issues (1,2,3), 6 recent PRs (99..94), and 1 recent release (502) were ingested.
	allMsgs := listAllSourceMessages(t, h.store, inst.InstanceID)
	counts := map[string]int{}
	for _, m := range allMsgs {
		counts[m.Kind]++
	}
	if counts["github.issue"] != 3 || counts["github.pull_request"] != 6 || counts["github.release"] != 1 {
		t.Fatalf("unexpected ingested counts across streams: %v", counts)
	}
}

func TestOfficialGitHubSourcePublicRepoGateRedirectsAndTransitions(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	var (
		mu            sync.Mutex
		mode          = "public" // "public" | "private" | "redirect"
		streamHits    int
		redirectedHit int
	)

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		m := mode
		mu.Unlock()
		if req.URL.Path == "/evil/redirect-target" {
			mu.Lock()
			redirectedHit++
			mu.Unlock()
			return makeMockGHResp(req, 200, `{}`, nil), nil
		}
		if req.URL.Path == "/repos/octo/gate" {
			switch m {
			case "private":
				return makeMockGHResp(req, 200, `{"id":30003,"full_name":"octo/gate","private":true}`, nil), nil
			case "redirect":
				return makeMockGHResp(req, 302, ``, map[string]string{"Location": "https://api.github.com/evil/redirect-target"}), nil
			default:
				return makeMockGHResp(req, 200, `{"id":30003,"full_name":"octo/gate","private":false}`, nil), nil
			}
		}
		mu.Lock()
		streamHits++
		mu.Unlock()
		if strings.HasSuffix(req.URL.Path, "/issues") {
			body, _ := json.Marshal([]map[string]any{
				{"number": 1, "state": "open", "title": "Public issue", "updated_at": now, "html_url": "https://github.com/octo/gate/issues/1"},
			})
			return makeMockGHResp(req, 200, string(body), nil), nil
		}
		return makeMockGHResp(req, 200, `[]`, nil), nil
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos": []string{"octo/gate"},
	}, nil)

	// 1. Public -> succeeds
	sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || sum.Committed != 1 {
		t.Fatalf("public sync failed: sum=%+v err=%v", sum, err)
	}

	// 2. Public -> Private: immediately rejected with ErrRepoPrivateForbidden and 0 stream hits!
	mu.Lock()
	mode = "private"
	streamHits = 0
	mu.Unlock()
	_, err = h.mgr.SyncNow(ctx, inst.InstanceID)
	if !errors.Is(err, plugins.ErrRepoPrivateForbidden) {
		t.Fatalf("public->private transition must fail with ErrRepoPrivateForbidden, got %v", err)
	}
	mu.Lock()
	if streamHits != 0 {
		t.Fatalf("private repo must have 0 stream hits, got %d", streamHits)
	}
	mu.Unlock()

	// 3. 3xx redirect blocked with ErrRedirectBlocked and 0 redirect-target hits!
	mu.Lock()
	mode = "redirect"
	streamHits = 0
	redirectedHit = 0
	mu.Unlock()
	_, err = h.mgr.SyncNow(ctx, inst.InstanceID)
	if !errors.Is(err, plugins.ErrRedirectBlocked) {
		t.Fatalf("3xx redirect must fail with ErrRedirectBlocked, got %v", err)
	}
	mu.Lock()
	if streamHits != 0 || redirectedHit != 0 {
		t.Fatalf("redirect must produce 0 stream/redirect hits, got stream=%d redir=%d", streamHits, redirectedHit)
	}
	mu.Unlock()

	// 4. Private -> Public recovery on next run succeeds!
	mu.Lock()
	mode = "public"
	streamHits = 0
	mu.Unlock()
	if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
		t.Fatalf("private->public recovery failed: %v", err)
	}
	mu.Lock()
	if streamHits != 3 {
		t.Fatalf("expected 3 stream hits after private->public recovery, got %d", streamHits)
	}
	mu.Unlock()
}

func TestOfficialGitHubSourceRateLimitsPrimaryAndSecondary(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	nowISO := now.Format(time.RFC3339)

	t.Run("primary_403_preserves_committed_segment_and_returns_normally", func(t *testing.T) {
		resetAt := time.Now().Add(95 * time.Second).Unix()
		var afterLimitHits int
		var hitLimit bool

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if hitLimit {
				afterLimitHits++
			}
			switch req.URL.Path {
			case "/repos/org/repo-a":
				return makeMockGHResp(req, 200, `{"id":4001,"full_name":"org/repo-a","private":false}`, nil), nil
			case "/repos/org/repo-a/issues":
				body, _ := json.Marshal([]map[string]any{
					{"number": 1, "state": "open", "title": "Saved before rate limit", "updated_at": nowISO, "html_url": "https://github.com/org/repo-a/issues/1"},
				})
				return makeMockGHResp(req, 200, string(body), nil), nil
			case "/repos/org/repo-a/pulls":
				hitLimit = true
				return makeMockGHResp(req, 403, `{"message":"API rate limit exceeded"}`, map[string]string{
					"X-RateLimit-Remaining": "0",
					"X-RateLimit-Reset":     strconv.FormatInt(resetAt, 10),
				}), nil
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos": []string{"org/repo-a", "org/repo-b"},
		}, nil)

		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("primary rate limit must return normally (no throw), got err: %v", err)
		}
		if sum.Committed != 1 {
			t.Fatalf("expected 1 committed message preserved before rate limit, got %d", sum.Committed)
		}
		if sum.NextDelay < 80*time.Second || sum.NextDelay > 120*time.Second {
			t.Fatalf("expected NextDelay ~95s from X-RateLimit-Reset, got %v", sum.NextDelay)
		}
		if afterLimitHits != 0 {
			t.Fatalf("expected 0 requests after hitting rate limit, got %d", afterLimitHits)
		}
	})

	t.Run("secondary_429_retry_after_and_403_body_default_60s", func(t *testing.T) {
		var mode string
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/repos/org/rl" {
				if mode == "429" {
					return makeMockGHResp(req, 429, `{"message":"Too many requests"}`, map[string]string{
						"Retry-After": "120",
					}), nil
				}
				return makeMockGHResp(req, 403, `{"message":"You have exceeded a secondary rate limit"}`, nil), nil
			}
			return makeMockGHResp(req, 200, `[]`, nil), nil
		})
		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos": []string{"org/rl"},
		}, nil)

		mode = "429"
		sum429, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("429 must return normally, got %v", err)
		}
		if sum429.NextDelay != 120*time.Second {
			t.Fatalf("expected 120s Retry-After delay, got %v", sum429.NextDelay)
		}

		mode = "403-body"
		sum403, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("403 secondary body must return normally, got %v", err)
		}
		if sum403.NextDelay != 60*time.Second {
			t.Fatalf("expected default 60s delay when Retry-After missing, got %v", sum403.NextDelay)
		}
	})
}

func TestOfficialGitHubSourceMultiRepoFairRotationAndFailureIsolation(t *testing.T) {
	ctx := context.Background()
	nowISO := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	t.Run("anonymous_budget_fair_round_robin_no_starvation", func(t *testing.T) {
		repos := []string{"org/r1", "org/r2", "org/r3", "org/r4", "org/r5", "org/r6"}
		var (
			mu         sync.Mutex
			syncedMeta = map[string]int{}
		)
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			anonHdrs := map[string]string{
				"X-RateLimit-Limit":     "60",
				"X-RateLimit-Remaining": "40",
			}
			for i, r := range repos {
				if req.URL.Path == "/repos/"+r {
					mu.Lock()
					syncedMeta[r]++
					mu.Unlock()
					return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":%q,"private":false}`, 5000+i, r), anonHdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/issues" {
					body, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "open", "title": "Issue in " + r, "updated_at": nowISO, "html_url": "https://github.com/" + r + "/issues/1"},
					})
					return makeMockGHResp(req, 200, string(body), anonHdrs), nil
				}
			}
			return makeMockGHResp(req, 200, `[]`, anonHdrs), nil
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{"repos": repos}, nil)

		// Each repo uses 4 requests (meta + 3 streams); anon budget = 16 -> Run 1 covers 4 repos, yields with short 10s delay.
		sum1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 1 SyncNow: %v", err)
		}
		if sum1.Committed != 4 {
			t.Fatalf("Round 1 under anon budget expected 4 repos committed, got %d", sum1.Committed)
		}
		if sum1.NextDelay != 10*time.Second {
			t.Fatalf("Round 1 budget yield expected 10s short delay, got %v", sum1.NextDelay)
		}

		// Run 2 picks up from next_repo_index=4 and syncs r5 & r6 cleanly (zero starvation!).
		sum2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 2 SyncNow: %v", err)
		}
		if sum2.Committed != 2 {
			t.Fatalf("Round 2 should commit remaining 2 tail repos (r5, r6), got %d", sum2.Committed)
		}
		mu.Lock()
		for _, r := range repos {
			if syncedMeta[r] == 0 {
				t.Fatalf("repo %s was starved and never synced", r)
			}
		}
		mu.Unlock()
	})

	t.Run("partial_failure_isolation_and_all_fail_401_throws", func(t *testing.T) {
		var mode = "partial"
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if mode == "401" {
				return makeMockGHResp(req, 401, `{"message":"Bad credentials"}`, nil), nil
			}
			switch req.URL.Path {
			case "/repos/org/bad404":
				return makeMockGHResp(req, 404, `{"message":"Not Found"}`, nil), nil
			case "/repos/org/bad500":
				return makeMockGHResp(req, 500, `{"message":"Server Error"}`, nil), nil
			case "/repos/org/good":
				return makeMockGHResp(req, 200, `{"id":6001,"full_name":"org/good","private":false}`, nil), nil
			case "/repos/org/good/issues":
				body, _ := json.Marshal([]map[string]any{
					{"number": 7, "state": "open", "title": "Healthy repo issue", "updated_at": nowISO, "html_url": "https://github.com/org/good/issues/7"},
				})
				return makeMockGHResp(req, 200, string(body), nil), nil
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})
		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos": []string{"org/bad404", "org/bad500", "org/good"},
		}, nil)

		// Partial failure: healthy repo succeeds -> returns normally with committed=1.
		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("partial failure should not throw when healthy repo succeeded: %v", err)
		}
		if sum.Committed != 1 {
			t.Fatalf("expected 1 committed message from healthy repo, got %d", sum.Committed)
		}

		// All repos fail with 401 -> MUST throw so UI marks instance error!
		mode = "401"
		if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err == nil {
			t.Fatalf("401 auth failure across all repos MUST throw error")
		}
	})
}

func TestOfficialGitHubSourceSegmentedCommitCASEvictionAndPATZeroLeak(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	nowISO := now.Format(time.RFC3339)

	var patBytes [12]byte
	_, _ = rand.Read(patBytes[:])
	secretPAT := "ghp_e2e_redaction_" + hex.EncodeToString(patBytes[:])

	t.Run("segmented_batch_over_50_and_pat_zero_leak", func(t *testing.T) {
		// 65 issues on 1 page -> must commit in 2 segments (50 + 15), revision advances from 0 -> 2+ (and 0 KV rows!).
		// Echo secretPAT in title, body, and response header -> must be completely redacted everywhere!
		issues := make([]map[string]any, 65)
		for i := 0; i < 65; i++ {
			issues[i] = map[string]any{
				"number":     i + 1,
				"state":      "open",
				"title":      fmt.Sprintf("Batch issue #%d echo=%s", i+1, secretPAT),
				"body":       fmt.Sprintf("Body carrying echoed token %s and markdown", secretPAT),
				"updated_at": nowISO,
				"html_url":   fmt.Sprintf("https://github.com/org/batch/issues/%d", i+1),
			}
		}
		issuesJSON, _ := json.Marshal(issues)

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Authorization") != "Bearer "+secretPAT {
				return makeMockGHResp(req, 401, `{"message":"missing PAT"}`, nil), nil
			}
			hdrs := map[string]string{
				"X-RateLimit-Limit":     "5000",
				"X-RateLimit-Remaining": "4900",
				"X-Echo-Header":         secretPAT,
			}
			switch req.URL.Path {
			case "/repos/org/batch":
				return makeMockGHResp(req, 200, `{"id":7001,"full_name":"org/batch","private":false}`, hdrs), nil
			case "/repos/org/batch/issues":
				return makeMockGHResp(req, 200, string(issuesJSON), hdrs), nil
			default:
				return makeMockGHResp(req, 200, `[]`, hdrs), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                 []string{"org/batch"},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
		}, map[string]string{"github_pat": secretPAT})

		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("segmented sync failed: %v", err)
		}
		if sum.Committed != 65 {
			t.Fatalf("expected 65 committed messages, got %d", sum.Committed)
		}
		if sum.Revision < 2 {
			t.Fatalf("expected >= 2 segmented commitBatch calls (50 + 15), got revision %d", sum.Revision)
		}

		// Verify plugin_kv was NEVER used (no checkpoint_kv_key).
		if _, found, err := h.store.PluginKVGet(ctx, inst.InstanceID, "checkpoint"); err != nil || found {
			t.Fatalf("plugin_kv should not be used for checkpoint, found=%v err=%v", found, err)
		}

		// PAT zero-leak audit across messages, checkpoint, and diagnostics!
		msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
		if len(msgs) != 65 {
			t.Fatalf("expected 65 stored messages, got %d", len(msgs))
		}
		for _, m := range msgs {
			if strings.Contains(m.Title, secretPAT) || strings.Contains(m.Content, secretPAT) || strings.Contains(string(m.Metadata), secretPAT) {
				t.Fatalf("PAT leaked into stored message %s", m.ID)
			}
		}
		cp, found, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		if !found || strings.Contains(string(cp.CheckpointJSON), secretPAT) {
			t.Fatalf("PAT leaked into source_checkpoints")
		}
		diag := h.mgr.GetDiagnostics(inst.InstanceID)
		diagBytes, _ := json.Marshal(diag)
		if strings.Contains(string(diagBytes), secretPAT) {
			t.Fatalf("PAT leaked into diagnostics")
		}
	})

	t.Run("segmented_batch_large_bytes_over_1_5_mib", func(t *testing.T) {
		// 36 issues (< 50 count cap!) each with ~52 KiB body -> ~1.87 MiB total > 1.5 MiB byte cap -> must split into >= 2 commitBatch calls!
		bigBody := strings.Repeat("A", 52*1024)
		issues := make([]map[string]any, 36)
		for i := 0; i < 36; i++ {
			issues[i] = map[string]any{
				"number":     i + 1,
				"state":      "open",
				"title":      fmt.Sprintf("Large body issue #%d", i+1),
				"body":       bigBody,
				"updated_at": nowISO,
				"html_url":   fmt.Sprintf("https://github.com/org/bigbytes/issues/%d", i+1),
			}
		}
		issuesJSON, _ := json.Marshal(issues)

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/org/bigbytes":
				return makeMockGHResp(req, 200, `{"id":7004,"full_name":"org/bigbytes","private":false}`, nil), nil
			case "/repos/org/bigbytes/issues":
				return makeMockGHResp(req, 200, string(issuesJSON), nil), nil
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                 []string{"org/bigbytes"},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
			"max_content_bytes":     65536,
		}, nil)

		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("large-bytes segmented sync failed: %v", err)
		}
		if sum.Committed != 36 {
			t.Fatalf("expected 36 committed messages, got %d", sum.Committed)
		}
		if sum.Revision < 2 {
			t.Fatalf("expected >= 2 byte-bounded commitBatch segments for ~1.87 MiB payload, got revision %d", sum.Revision)
		}
	})

	t.Run("cas_revision_conflict_aborts_immediately", func(t *testing.T) {
		var (
			hPtr      *testHarness
			instID    string
			page3Hits int
		)
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/org/cas":
				return makeMockGHResp(req, 200, `{"id":7002,"full_name":"org/cas","private":false}`, nil), nil
			case "/repos/org/cas/issues", "/repositories/7002/issues":
				page := req.URL.Query().Get("page")
				if page == "" || page == "1" {
					hdrs := map[string]string{
						"Link": `<https://api.github.com/repositories/7002/issues?state=all&sort=updated&direction=asc&per_page=100&page=2>; rel="next"`,
					}
					body, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "open", "title": "Page 1", "updated_at": nowISO, "html_url": "https://github.com/org/cas/issues/1"},
					})
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}
				if page == "2" {
					// Simulate concurrent revision bump in SQLite BEFORE page 2 commits!
					_, bumpErr := hPtr.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
						InstanceID:     instID,
						CheckpointJSON: json.RawMessage(`{"schema_version":1,"next_repo_index":0,"repos":{}}`),
						HasCheckpoint:  true,
					})
					if bumpErr != nil {
						return nil, bumpErr
					}
					hdrs := map[string]string{
						"Link": `<https://api.github.com/repositories/7002/issues?state=all&sort=updated&direction=asc&per_page=100&page=3>; rel="next"`,
					}
					body, _ := json.Marshal([]map[string]any{
						{"number": 2, "state": "open", "title": "Page 2", "updated_at": nowISO, "html_url": "https://github.com/org/cas/issues/2"},
					})
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}
				page3Hits++
				return makeMockGHResp(req, 200, `[]`, nil), nil
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                 []string{"org/cas"},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
		}, nil)
		hPtr = h
		instID = inst.InstanceID

		_, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if !domain.IsErrorCode(err, domain.ErrCodeConflict) {
			t.Fatalf("expected CAS conflict error (ErrCodeConflict), got %v", err)
		}
		if page3Hits != 0 {
			t.Fatalf("CAS conflict must abort immediately without requesting page 3, got %d hits", page3Hits)
		}
		// Page 1 message was already committed atomically before conflict!
		msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
		if len(msgs) != 1 {
			t.Fatalf("expected 1 message preserved from page 1 before CAS abort, got %d", len(msgs))
		}
	})

	t.Run("evicted_closed_item_reopened_not_swallowed_by_sqlite", func(t *testing.T) {
		// Pre-insert closed issue #1 at seq=1, then fill >300 closed items so issue #1 is evicted from checkpoint.
		// Then reopen issue #1 -> seq restarts at s1, BUT snapHash12 differs (open != closed) -> distinct external_id -> NOT swallowed!
		var round = 1
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/org/evict":
				return makeMockGHResp(req, 200, `{"id":7003,"full_name":"org/evict","private":false}`, nil), nil
			case "/repos/org/evict/issues":
				if round == 1 {
					// Initial closed issue #1.
					body, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "closed", "state_reason": "completed", "title": "Old closed #1", "updated_at": now.Add(-10 * time.Minute).Format(time.RFC3339), "html_url": "https://github.com/org/evict/issues/1"},
					})
					return makeMockGHResp(req, 200, string(body), nil), nil
				}
				// Round 2: issue #1 reopened after eviction!
				body, _ := json.Marshal([]map[string]any{
					{"number": 1, "state": "open", "state_reason": "reopened", "title": "Old closed #1", "updated_at": now.Add(-1 * time.Minute).Format(time.RFC3339), "html_url": "https://github.com/org/evict/issues/1"},
				})
				return makeMockGHResp(req, 200, string(body), nil), nil
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                 []string{"org/evict"},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
		}, nil)

		// Round 1 ingests closed #1 with e1:s1:<closedHash>
		sum1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sum1.Committed != 1 {
			t.Fatalf("round 1 failed: sum=%+v err=%v", sum1, err)
		}

		// Simulate checkpoint with 305 closed items where item #1 has the oldest t=1 so cap eviction drops #1.
		cp, _, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SourceCheckpointGet: %v", err)
		}
		var doc map[string]any
		_ = json.Unmarshal(cp.CheckpointJSON, &doc)
		itemsMap := doc["repos"].(map[string]any)["org/evict"].(map[string]any)["issues"].(map[string]any)["items"].(map[string]any)
		// Age #1 to oldest t=1 and insert 305 newer closed items (2..306)
		itemsMap["1"].(map[string]any)["t"] = float64(1)
		for n := 2; n <= 306; n++ {
			itemsMap[strconv.Itoa(n)] = map[string]any{
				"s": 1,
				"h": "aaaaaaaaaaaa",
				"t": float64(1000 + n),
				"c": true,
			}
		}
		// Delete #1 directly as if evicted in previous pass, leaving 300 items (7..306)
		delete(itemsMap, "1")
		patchedCP, _ := json.Marshal(doc)
		if _, err := h.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
			InstanceID:     inst.InstanceID,
			CheckpointJSON: patchedCP,
			HasCheckpoint:  true,
		}); err != nil {
			t.Fatalf("seed evicted checkpoint: %v", err)
		}

		// Round 2: issue #1 reopens -> seq restarts at s1, but external_id has open hash -> MUST insert as new message (committed=1, deduplicated=0)!
		round = 2
		sum2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("round 2 reopen failed: %v", err)
		}
		if sum2.Committed != 1 || sum2.Deduplicated != 0 {
			t.Fatalf("reopened evicted issue MUST NOT be swallowed by SQLite: committed=%d deduplicated=%d", sum2.Committed, sum2.Deduplicated)
		}

		msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
		if len(msgs) != 2 {
			t.Fatalf("expected 2 distinct messages (closed + reopened), got %d", len(msgs))
		}
		if msgs[0].ExternalID == msgs[1].ExternalID {
			t.Fatalf("external_ids collided: %s", msgs[0].ExternalID)
		}
		// Verify cap stays <= 300 items after commit!
		cpAfter, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		var docAfter map[string]any
		_ = json.Unmarshal(cpAfter.CheckpointJSON, &docAfter)
		afterItems := docAfter["repos"].(map[string]any)["org/evict"].(map[string]any)["issues"].(map[string]any)["items"].(map[string]any)
		if len(afterItems) > 300 {
			t.Fatalf("checkpoint items exceeded per-stream cap 300: got %d", len(afterItems))
		}
	})
}

func TestOfficialGitHubSourceTestConnectionReadOnly(t *testing.T) {
	ctx := context.Background()
	pat := "ghp_testconn_secret_readonly_999"

	var (
		mu       sync.Mutex
		hitPaths []string
		hitAuths []string
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		hitPaths = append(hitPaths, req.URL.Path)
		auth := req.Header.Get("Authorization")
		hitAuths = append(hitAuths, auth)
		mu.Unlock()

		limit := "60"
		rem := "58"
		if auth != "" {
			limit = "5000"
			rem = "4995"
		}
		repoName := strings.TrimPrefix(req.URL.Path, "/repos/")
		return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":8001,"full_name":%q,"private":false}`, repoName), map[string]string{
			"X-RateLimit-Limit":     limit,
			"X-RateLimit-Remaining": rem,
		}), nil
	})

	sixRepos := []string{"org/a", "org/b", "org/c", "org/d", "org/e", "org/f"}
	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{"repos": sixRepos}, nil)

	// 1. Anonymous mode: probes at most 5 repos, zero DB/KV/checkpoint writes.
	resAnon, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("TestPluginConnection(anon): %v", err)
	}
	mAnon := resAnon.(map[string]any)
	if mAnon["ok"] != true || mAnon["auth_mode"] != "anonymous" || int(extractNumber(mAnon["verified_count"])) != 5 || int(extractNumber(mAnon["checked_count"])) != 5 || int(extractNumber(mAnon["total_configured"])) != 6 {
		t.Fatalf("unexpected anon testConnection result: %#v", mAnon)
	}
	mu.Lock()
	if len(hitPaths) != 5 {
		t.Fatalf("testConnection must probe at most 5 repos, got %d (%v)", len(hitPaths), hitPaths)
	}
	for _, a := range hitAuths {
		if a != "" {
			t.Fatalf("anonymous testConnection sent Authorization: %q", a)
		}
	}
	hitPaths = nil
	hitAuths = nil
	mu.Unlock()

	// Verify zero messages and zero checkpoints written.
	if msgs := listAllSourceMessages(t, h.store, inst.InstanceID); len(msgs) != 0 {
		t.Fatalf("testConnection must write 0 messages, got %d", len(msgs))
	}
	if _, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID); err != nil || found {
		t.Fatalf("testConnection must write 0 checkpoints, found=%v err=%v", found, err)
	}

	// 2. PAT mode: injects Bearer PAT, reports auth_mode="pat", never leaks PAT.
	if err := h.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"github_pat": pat}); err != nil {
		t.Fatalf("SetPluginSecrets: %v", err)
	}
	resPAT, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("TestPluginConnection(pat): %v", err)
	}
	mPAT := resPAT.(map[string]any)
	if mPAT["ok"] != true || mPAT["auth_mode"] != "pat" || mPAT["rate_limit_remaining"] != "4995" {
		t.Fatalf("unexpected PAT testConnection result: %#v", mPAT)
	}
	rawPATRes, _ := json.Marshal(mPAT)
	if strings.Contains(string(rawPATRes), pat) {
		t.Fatalf("testConnection result leaked PAT: %s", string(rawPATRes))
	}
	mu.Lock()
	if len(hitAuths) != 5 || hitAuths[0] != "Bearer "+pat {
		t.Fatalf("expected 5 PAT-authenticated probes, got %v", hitAuths)
	}
	mu.Unlock()
}
