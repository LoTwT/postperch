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
	"net/url"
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

const exactMaxBatchJSONBytes = 1572864 // 1.5 MiB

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

type observedCommit struct {
	CallIndex      int
	MsgCount       int
	MessagesJSONSz int
	CheckpointJSON json.RawMessage
	Result         plugins.BatchCommitResult
	Err            error
}

// observingFaultCommitter wraps the real SQLiteBatchCommitter to inspect every commitBatch call's
// exact message count, real json.Marshal byte size, and checkpoint payload, and optionally inject
// deterministic persistence failures without altering production code.
type observingFaultCommitter struct {
	inner     *SQLiteBatchCommitter
	mu        sync.Mutex
	calls     []observedCommit
	beforeReq func(callIndex int, req plugins.BatchCommitRequest) error
}

func (c *observingFaultCommitter) CommitBatch(ctx context.Context, req plugins.BatchCommitRequest) (plugins.BatchCommitResult, error) {
	rawMsgs, marshalErr := json.Marshal(req.Messages)
	if marshalErr != nil {
		return plugins.BatchCommitResult{}, marshalErr
	}
	c.mu.Lock()
	idx := len(c.calls) + 1
	hook := c.beforeReq
	c.mu.Unlock()

	var err error
	var res plugins.BatchCommitResult
	if hook != nil {
		err = hook(idx, req)
	}
	if err == nil {
		res, err = c.inner.CommitBatch(ctx, req)
	}

	c.mu.Lock()
	c.calls = append(c.calls, observedCommit{
		CallIndex:      idx,
		MsgCount:       len(req.Messages),
		MessagesJSONSz: len(rawMsgs),
		CheckpointJSON: append(json.RawMessage(nil), req.Checkpoint...),
		Result:         res,
		Err:            err,
	})
	c.mu.Unlock()
	return res, err
}

func (c *observingFaultCommitter) snapshot() []observedCommit {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]observedCommit, len(c.calls))
	copy(out, c.calls)
	return out
}

func buildRealOfficialGitHubSandbox(
	t *testing.T,
	st *store.SQLiteStore,
	instanceID string,
	cfg map[string]any,
	secMap map[string]string,
	transport http.RoundTripper,
	committer plugins.BatchCommitter,
) *plugins.Sandbox {
	t.Helper()
	item, ok := official.OfficialCatalog().Get("postperch.github-source")
	if !ok {
		t.Fatalf("official catalog missing postperch.github-source")
	}
	approval, err := plugins.NewApprovalRecord(&item.Manifest, item.SourceBytes, cfg, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	var secProv plugins.SecretProvider = plugins.MapSecretProvider{}
	if len(secMap) > 0 {
		secProv = plugins.MapSecretProvider(secMap)
	}
	sb, err := plugins.NewSandbox(plugins.SandboxOptions{
		InstanceID:     instanceID,
		Manifest:       &item.Manifest,
		Source:         item.SourceBytes,
		Approval:       approval,
		Config:         cfg,
		KVStore:        NewSQLiteKVStore(st),
		BatchCommitter: committer,
		SecretProvider: secProv,
		BaseTransport:  transport,
	})
	if err != nil {
		t.Fatalf("NewSandbox(github-source.ts): %v", err)
	}
	t.Cleanup(sb.Close)
	return sb
}

func callOfficialSyncDirect(
	t *testing.T,
	st *store.SQLiteStore,
	sb *plugins.Sandbox,
	instanceID string,
) (map[string]any, error) {
	t.Helper()
	var cpVal any
	var cpRev int64
	if cp, found, err := st.SourceCheckpointGet(context.Background(), instanceID); err != nil {
		t.Fatalf("SourceCheckpointGet: %v", err)
	} else if found {
		cpRev = cp.Revision
		if len(cp.CheckpointJSON) > 0 {
			_ = json.Unmarshal(cp.CheckpointJSON, &cpVal)
		}
	}
	raw, err := sb.Call(context.Background(), "sync", map[string]any{
		"instance_id": instanceID,
		"checkpoint":  cpVal,
		"revision":    cpRev,
		"trigger":     "manual",
	})
	if err != nil {
		return nil, err
	}
	m, _ := raw.(map[string]any)
	return m, nil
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
				items := []map[string]any{
					{
						"number":       10,
						"state":        "open",
						"state_reason": nil,
						"title":        "支持 GitHub Releases 增量同步",
						"body":         longEmojiBody,
						"updated_at":   t1,
						"html_url":     "javascript:alert(1)",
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
	if issueMsg.OriginalURL == nil || *issueMsg.OriginalURL != "https://github.com/LoTwT/PostPerch/issues/10" {
		t.Fatalf("unsafe html_url did not fall back safely: %v", issueMsg.OriginalURL)
	}
	if !strings.Contains(issueMsg.Content, "GitHub 原仓标签: bug, priority/high") {
		t.Fatalf("issue content missing GitHub repo labels in structured header:\n%s", issueMsg.Content)
	}
	if !strings.Contains(prMsg.Content, "评审人: @carol, team:core-reviewers") {
		t.Fatalf("PR content missing reviewers in structured header:\n%s", prMsg.Content)
	}
	if strings.Contains(relMsg.Title, "v0.9.0 — v0.9.0") || !strings.Contains(relMsg.Title, "v0.9.0") {
		t.Fatalf("release title duplicated or lost tag_name: %q", relMsg.Title)
	}
	if !strings.HasPrefix(relMsg.ExternalID, "github:10001:release:9002:e1:g0:s1:") {
		t.Fatalf("release external_id not bound to numeric release.id + evict_gen: %q", relMsg.ExternalID)
	}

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
		t.Fatalf("Round 3 committed = %d, want 3", sum3.Committed)
	}

	// Round 4: Issue #10 reopened (A->B->A, g0:s3) AND Release 9003 promoted to stable (g0:s2)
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
		t.Fatalf("Round 4 committed = %d, want 2", sum4.Committed)
	}

	allMsgs := listAllSourceMessages(t, h.store, inst.InstanceID)
	if len(allMsgs) != 8 {
		t.Fatalf("expected 8 total messages across 4 rounds, got %d", len(allMsgs))
	}
	var foundReopened, foundPromoted bool
	for _, m := range allMsgs {
		if strings.HasPrefix(m.ExternalID, "github:10001:issue:10:e1:g0:s3:") {
			foundReopened = true
		}
		if strings.HasPrefix(m.ExternalID, "github:10001:release:9003:e1:g0:s2:") && strings.Contains(m.Content, "预发布转为正式版") {
			foundPromoted = true
		}
	}
	if !foundReopened {
		t.Fatalf("missing A->B->A reopened issue message with g0:s3")
	}
	if !foundPromoted {
		t.Fatalf("missing promoted release message bound to release.id=9003 g0:s2")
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
	laterSec := now.Add(-1 * time.Hour).Format(time.RFC3339)
	oldRelSec := now.Add(-72 * time.Hour).Format(time.RFC3339)
	recentRelSec := now.Add(-30 * time.Minute).Format(time.RFC3339)

	var (
		mu                sync.Mutex
		firstAnchorSince  string
		anchorPassCount   int
		reanchorPassCount int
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
			sinceVal := q.Get("since")
			mu.Lock()
			if firstAnchorSince == "" && sinceVal != "" {
				firstAnchorSince = sinceVal
			}
			anchorSince := firstAnchorSince
			mu.Unlock()

			// Place same-second anchor items EXACTLY at logical_since (= anchorSince + 1s = history_floor!)
			// so updatedMs <= logicalSinceMs genuinely spans 2 pages and exercises the real 2-pass anchor dedup!
			anchorSinceTime, _ := time.Parse(time.RFC3339, anchorSince)
			logicalAnchorTime := anchorSinceTime.Add(time.Second)
			logicalAnchorISO := logicalAnchorTime.Format(time.RFC3339)

			if page == "" || page == "1" {
				mu.Lock()
				issueSinceQueries = append(issueSinceQueries, sinceVal)
				if sinceVal == anchorSince {
					anchorPassCount++
				} else {
					reanchorPassCount++
				}
				mu.Unlock()

				// Re-anchored pass (since >= logicalAnchorTime): return only later issue #3 on single page.
				if parsed, err := time.Parse(time.RFC3339, sinceVal); err == nil && !parsed.Before(logicalAnchorTime) {
					body, _ := json.Marshal([]map[string]any{
						{"number": 3, "state": "open", "title": "Later Issue", "updated_at": laterSec, "html_url": "https://github.com/octo/state-test/issues/3"},
					})
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}

				// Multi-page same-second anchor burst with matching since param in Link header (R6).
				hdrs["Link"] = fmt.Sprintf(
					`<https://api.github.com/repositories/20002/issues?state=all&sort=updated&direction=asc&per_page=100&since=%s&page=2>; rel="next"`,
					url.QueryEscape(sinceVal),
				)
				body, _ := json.Marshal([]map[string]any{
					{"number": 1, "state": "open", "title": "Same-sec #1", "updated_at": logicalAnchorISO, "html_url": "https://github.com/octo/state-test/issues/1"},
				})
				return makeMockGHResp(req, 200, string(body), hdrs), nil
			}
			// Page 2: second item at the exact same logical_since second + later item #3.
			body, _ := json.Marshal([]map[string]any{
				{"number": 2, "state": "open", "title": "Same-sec #2", "updated_at": logicalAnchorISO, "html_url": "https://github.com/octo/state-test/issues/2"},
				{"number": 3, "state": "open", "title": "Later Issue", "updated_at": laterSec, "html_url": "https://github.com/octo/state-test/issues/3"},
			})
			return makeMockGHResp(req, 200, string(body), hdrs), nil

		case "/repos/octo/state-test/pulls", "/repositories/20002/pulls":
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

	// Run 1: Issues runs 2 anchor passes (2+2=4 pages) + re-anchor pass (1 page = 5 pages total!) and completes;
	// PRs hits MAX_PAGES_PER_STREAM=5 with resume != nil & watermark == nil; Releases completes via whole-page-old page 2.
	sum1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Run 1 SyncNow: %v", err)
	}
	if sum1.NextDelay != 10*time.Second {
		t.Fatalf("expected short resume delay 10s when PR page budget hit, got %v", sum1.NextDelay)
	}

	mu.Lock()
	if anchorPassCount != 2 {
		t.Fatalf("expected true 2-pass same-second anchor verification (anchorPassCount=2), got %d", anchorPassCount)
	}
	if reanchorPassCount < 1 {
		t.Fatalf("expected re-anchor (+1s) pass after anchor convergence, got %d", reanchorPassCount)
	}
	for _, dp := range derivedPathsHit {
		if strings.Contains(dp, "/releases") && strings.Contains(dp, "page=3") {
			t.Fatalf("releases should have stopped after whole-page-old page 2, but requested %s", dp)
		}
	}
	mu.Unlock()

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
	if pulls1["resume"] == nil || pulls1["candidate_watermark"] == nil {
		t.Fatalf("pulls resume and candidate_watermark must be persisted when hitting page budget")
	}
	candWM := pulls1["candidate_watermark"].(string)

	// Verify initial issues since = history_floor - 1s!
	issues1 := repo1["issues"].(map[string]any)
	histFloor, _ := time.Parse(time.RFC3339, issues1["history_floor"].(string))
	mu.Lock()
	firstSince, _ := time.Parse(time.RFC3339, issueSinceQueries[0])
	mu.Unlock()
	if histFloor.Sub(firstSince) != time.Second {
		t.Fatalf("expected first issues since (%s) = history_floor (%s) - 1s", firstSince, histFloor)
	}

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

	allMsgs := listAllSourceMessages(t, h.store, inst.InstanceID)
	counts := map[string]int{}
	for _, m := range allMsgs {
		counts[m.Kind]++
	}
	if counts["github.issue"] != 3 || counts["github.pull_request"] != 6 || counts["github.release"] != 1 {
		t.Fatalf("unexpected ingested counts across streams: %v", counts)
	}
}

func TestOfficialGitHubSourcePassIDsCap2000(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, nil)
	obs := &observingFaultCommitter{inner: NewSQLiteBatchCommitter(h.store)}

	// Serve 2100 PR-flagged items at <= logical_since across 3 pages (700/page) so pass_ids hits the
	// 2000 hard cap cleanly without triggering 2100 issue inserts; verify pass_ids never exceeds 2000
	// and overflow protection finishes cleanly without looping.
	var anchorSince string
	var mu sync.Mutex
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/octo/passcap":
			return makeMockGHResp(req, 200, `{"id":20999,"full_name":"octo/passcap","private":false}`, nil), nil
		case "/repos/octo/passcap/issues", "/repositories/20999/issues":
			q := req.URL.Query()
			sinceVal := q.Get("since")
			mu.Lock()
			if anchorSince == "" {
				anchorSince = sinceVal
			}
			as := anchorSince
			mu.Unlock()
			anchorTime, _ := time.Parse(time.RFC3339, as)
			itemISO := anchorTime.Add(time.Second).Format(time.RFC3339)

			pageNum := 1
			if p := q.Get("page"); p != "" {
				pageNum, _ = strconv.Atoi(p)
			}
			hdrs := map[string]string{}
			if pageNum < 4 {
				hdrs["Link"] = fmt.Sprintf(
					`<https://api.github.com/repositories/20999/issues?state=all&sort=updated&direction=asc&per_page=100&since=%s&page=%d>; rel="next"`,
					url.QueryEscape(sinceVal),
					pageNum+1,
				)
			}
			items := make([]map[string]any, 700)
			base := (pageNum - 1) * 700
			for i := 0; i < 700; i++ {
				items[i] = map[string]any{
					"number":       base + i + 1,
					"state":        "open",
					"title":        "PR slot for pass_ids cap",
					"updated_at":   itemISO,
					"pull_request": map[string]any{"url": "https://api.github.com/repos/octo/passcap/pulls/1"},
				}
			}
			b, _ := json.Marshal(items)
			return makeMockGHResp(req, 200, string(b), hdrs), nil
		default:
			return makeMockGHResp(req, 200, `[]`, nil), nil
		}
	})

	cfg := map[string]any{
		"repos":                 []string{"octo/passcap"},
		"include_issues":        true,
		"include_pull_requests": false,
		"include_releases":      false,
	}
	sb := buildRealOfficialGitHubSandbox(t, h.store, "inst-passcap", cfg, nil, transport, obs)
	res, err := callOfficialSyncDirect(t, h.store, sb, "inst-passcap")
	if err != nil {
		t.Fatalf("pass_ids cap sync failed: %v", err)
	}
	if int(extractNumber(res["next_delay_ms"])) != 300000 {
		t.Fatalf("expected scan to complete cleanly after overflow protection, got res=%+v", res)
	}

	var sawMax2000, sawOverflow bool
	for _, c := range obs.snapshot() {
		var doc map[string]any
		if err := json.Unmarshal(c.CheckpointJSON, &doc); err != nil {
			continue
		}
		reposMap, _ := doc["repos"].(map[string]any)
		if reposMap == nil {
			continue
		}
		rMap, _ := reposMap["octo/passcap"].(map[string]any)
		if rMap == nil {
			continue
		}
		issMap, _ := rMap["issues"].(map[string]any)
		if issMap == nil {
			continue
		}
		if resObj, ok := issMap["resume"].(map[string]any); ok && resObj != nil {
			if pids, ok := resObj["pass_ids"].([]any); ok {
				if len(pids) > 2000 {
					t.Fatalf("pass_ids exceeded 2000 cap: got %d", len(pids))
				}
				if len(pids) == 2000 {
					sawMax2000 = true
				}
			}
			if ov, ok := resObj["pass_ids_overflow"].(bool); ok && ov {
				sawOverflow = true
			}
		}
	}
	if !sawMax2000 || !sawOverflow {
		t.Fatalf("expected persisted resume to hit exact 2000 cap with pass_ids_overflow=true, got sawMax2000=%v sawOverflow=%v", sawMax2000, sawOverflow)
	}
	cp, found, err := h.store.SourceCheckpointGet(ctx, "inst-passcap")
	if err != nil || !found {
		t.Fatalf("expected checkpoint after pass_ids cap test, found=%v err=%v", found, err)
	}
	var finalDoc map[string]any
	_ = json.Unmarshal(cp.CheckpointJSON, &finalDoc)
	issFinal := finalDoc["repos"].(map[string]any)["octo/passcap"].(map[string]any)["issues"].(map[string]any)
	if issFinal["resume"] != nil || issFinal["watermark"] == nil {
		t.Fatalf("expected issues stream to finish cleanly after pass_ids overflow cap, got %+v", issFinal)
	}
}

func TestOfficialGitHubSourcePublicRepoGateRedirectsAndTransitions(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	var (
		mu            sync.Mutex
		mode          = "public" // "public" | "private" | "redirect" | "uncond304"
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
			case "uncond304":
				return makeMockGHResp(req, 304, ``, nil), nil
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

	// 4. Unconditional 304 on public-only metadata preflight MUST be rejected with 0 stream hits (R7)!
	mu.Lock()
	mode = "uncond304"
	streamHits = 0
	mu.Unlock()
	_, err = h.mgr.SyncNow(ctx, inst.InstanceID)
	if !errors.Is(err, plugins.ErrRedirectBlocked) {
		t.Fatalf("unconditional 304 on public metadata must fail with ErrRedirectBlocked, got %v", err)
	}
	mu.Lock()
	if streamHits != 0 {
		t.Fatalf("unconditional 304 must produce 0 stream hits, got %d", streamHits)
	}
	mu.Unlock()

	// 5. Private -> Public recovery on next run succeeds!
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

	// R5 Scenario C: 6 healthy anonymous repos finish full logical sweep in 2 runs and RESTORE 300s poll interval!
	t.Run("scenario_c_anonymous_6_repos_completes_logical_sweep_and_restores_300s", func(t *testing.T) {
		repos := []string{"org/r1", "org/r2", "org/r3", "org/r4", "org/r5", "org/r6"}
		var (
			mu          sync.Mutex
			run2HitList []string
			inRun2      bool
			syncedMeta  = map[string]int{}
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
					if inRun2 {
						run2HitList = append(run2HitList, r)
					}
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

		// Run 1: covers r1..r4 (16 reqs), persists next_repo_index=4 & sweep_remaining=2, returns short 10s delay.
		sum1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 1 SyncNow: %v", err)
		}
		if sum1.Committed != 4 || sum1.NextDelay != 10*time.Second {
			t.Fatalf("Round 1 expected committed=4 next_delay=10s, got committed=%d delay=%v", sum1.Committed, sum1.NextDelay)
		}

		// Run 2: scans ONLY remaining r5 & r6 (does NOT re-scan r1..r4!) and restores configured 300s poll interval!
		mu.Lock()
		inRun2 = true
		mu.Unlock()
		sum2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 2 SyncNow: %v", err)
		}
		if sum2.Committed != 2 {
			t.Fatalf("Round 2 should commit remaining 2 tail repos (r5, r6), got %d", sum2.Committed)
		}
		if sum2.NextDelay != 300*time.Second {
			t.Fatalf("Round 2 finishing logical sweep MUST restore 300s poll interval, got %v", sum2.NextDelay)
		}
		mu.Lock()
		if len(run2HitList) != 2 || run2HitList[0] != "org/r5" || run2HitList[1] != "org/r6" {
			t.Fatalf("Round 2 must scan ONLY [org/r5, org/r6], got %v", run2HitList)
		}
		for _, r := range repos {
			if syncedMeta[r] != 1 {
				t.Fatalf("repo %s expected exactly 1 metadata hit across 2-run sweep, got %d", r, syncedMeta[r])
			}
		}
		mu.Unlock()
	})

	// R5 Scenario A: 17 repos under anonymous budget (16 reqs/run) where first 16 return 404 and 17th is healthy ->
	// Run 1 MUST persist next_repo_index=16, sweep_remaining=1 and return 10s (NOT throw & starve repo 17!);
	// Run 2 MUST sync repo 17 cleanly!
	t.Run("scenario_a_16_failed_repos_exhaust_budget_without_starving_17th_healthy_repo", func(t *testing.T) {
		repos := make([]string, 17)
		for i := 0; i < 17; i++ {
			repos[i] = fmt.Sprintf("org/repo-%02d", i+1)
		}
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			anonHdrs := map[string]string{
				"X-RateLimit-Limit":     "60",
				"X-RateLimit-Remaining": "40",
			}
			if req.URL.Path == "/repos/org/repo-17" {
				return makeMockGHResp(req, 200, `{"id":5170,"full_name":"org/repo-17","private":false}`, anonHdrs), nil
			}
			if req.URL.Path == "/repos/org/repo-17/issues" {
				body, _ := json.Marshal([]map[string]any{
					{"number": 17, "state": "open", "title": "Healthy 17th repo issue", "updated_at": nowISO, "html_url": "https://github.com/org/repo-17/issues/17"},
				})
				return makeMockGHResp(req, 200, string(body), anonHdrs), nil
			}
			if strings.HasPrefix(req.URL.Path, "/repos/org/repo-17/") {
				return makeMockGHResp(req, 200, `[]`, anonHdrs), nil
			}
			return makeMockGHResp(req, 404, `{"message":"Not Found"}`, anonHdrs), nil
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{"repos": repos}, nil)

		sum1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Run 1 with unattempted 17th repo remaining must yield cleanly instead of throwing/starving, got err: %v", err)
		}
		if sum1.NextDelay != 10*time.Second {
			t.Fatalf("Run 1 expected 10s short resume delay to probe 17th repo, got %v", sum1.NextDelay)
		}

		sum2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Run 2 syncing healthy 17th repo failed: %v", err)
		}
		if sum2.Committed != 1 {
			t.Fatalf("Run 2 expected 1 committed message from healthy 17th repo, got %d", sum2.Committed)
		}
		if sum2.NextDelay != 300*time.Second {
			t.Fatalf("Run 2 finishing logical sweep expected 300s poll delay, got %v", sum2.NextDelay)
		}
	})

	// R5 Scenario B: First repo returns 401, second repo is healthy -> MUST NOT short-circuit!
	// Only when ALL configured repos fail (including all 401) should sync throw.
	t.Run("scenario_b_single_repo_401_does_not_block_healthy_repo_all_401_throws", func(t *testing.T) {
		mode := "first401"
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if mode == "all401" {
				return makeMockGHResp(req, 401, `{"message":"Bad credentials"}`, nil), nil
			}
			switch req.URL.Path {
			case "/repos/org/bad401":
				return makeMockGHResp(req, 401, `{"message":"Bad credentials"}`, nil), nil
			case "/repos/org/healthy":
				return makeMockGHResp(req, 200, `{"id":6002,"full_name":"org/healthy","private":false}`, nil), nil
			case "/repos/org/healthy/issues":
				body, _ := json.Marshal([]map[string]any{
					{"number": 42, "state": "open", "title": "Healthy repo after 401", "updated_at": nowISO, "html_url": "https://github.com/org/healthy/issues/42"},
				})
				return makeMockGHResp(req, 200, string(body), nil), nil
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})
		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos": []string{"org/bad401", "org/healthy"},
		}, nil)

		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("single-repo 401 must NOT short-circuit healthy second repo, got err: %v", err)
		}
		if sum.Committed != 1 {
			t.Fatalf("expected 1 committed message from healthy repo, got %d", sum.Committed)
		}

		mode = "all401"
		if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err == nil {
			t.Fatalf("all-repo 401 failure MUST throw error")
		}
	})

	t.Run("partial_failure_isolation_404_500_healthy", func(t *testing.T) {
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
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

		sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("partial failure should not throw when healthy repo succeeded: %v", err)
		}
		if sum.Committed != 1 {
			t.Fatalf("expected 1 committed message from healthy repo, got %d", sum.Committed)
		}
	})
}

// R1 · P0 regression: Page 2 has 51 PRs (splits into 50 + 1) and Link -> Page 3.
// Inject persistence failure on Page 2's 2nd sub-batch (item #51) AFTER sub-batch 1 (50 items) committed!
// Next run MUST resume Page 2 (NOT skip to Page 3!), ingest item #51 with zero loss, then finish Page 3.
func TestOfficialGitHubSourceR1MidPageSplitFailureNoDataLoss(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	h := newTestHarness(t, nil)

	var (
		mu          sync.Mutex
		injectFault = true
	)
	obs := &observingFaultCommitter{
		inner: NewSQLiteBatchCommitter(h.store),
		beforeReq: func(callIndex int, req plugins.BatchCommitRequest) error {
			mu.Lock()
			fail := injectFault && callIndex == 3 // Call 1 = Page 1 (1 PR), Call 2 = Page 2 sub-batch 1 (50 PRs), Call 3 = Page 2 sub-batch 2 (1 PR)
			mu.Unlock()
			if fail {
				return errors.New("simulated mid-page tail sub-batch failure")
			}
			return nil
		},
	}

	page2URL := "https://api.github.com/repositories/7101/pulls?state=all&sort=updated&direction=desc&per_page=100&page=2"
	page3URL := "https://api.github.com/repositories/7101/pulls?state=all&sort=updated&direction=desc&per_page=100&page=3"

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/org/r1split":
			return makeMockGHResp(req, 200, `{"id":7101,"full_name":"org/r1split","private":false}`, nil), nil
		case "/repos/org/r1split/pulls", "/repositories/7101/pulls":
			page := req.URL.Query().Get("page")
			switch page {
			case "", "1":
				body, _ := json.Marshal([]map[string]any{
					{"number": 200, "state": "open", "draft": false, "title": "Page 1 PR", "updated_at": now.Add(-1 * time.Minute).Format(time.RFC3339), "html_url": "https://github.com/org/r1split/pull/200"},
				})
				return makeMockGHResp(req, 200, string(body), map[string]string{
					"Link": fmt.Sprintf(`<%s>; rel="next"`, page2URL),
				}), nil
			case "2":
				// 51 PRs on Page 2 (numbers 199..149) -> splits into sub-batch 1 (50) + sub-batch 2 (1)!
				items := make([]map[string]any, 51)
				for i := 0; i < 51; i++ {
					num := 199 - i
					items[i] = map[string]any{
						"number":     num,
						"state":      "open",
						"draft":      false,
						"title":      fmt.Sprintf("Page 2 PR #%d", num),
						"updated_at": now.Add(-2 * time.Minute).Format(time.RFC3339),
						"html_url":   fmt.Sprintf("https://github.com/org/r1split/pull/%d", num),
					}
				}
				body, _ := json.Marshal(items)
				return makeMockGHResp(req, 200, string(body), map[string]string{
					"Link": fmt.Sprintf(`<%s>; rel="next"`, page3URL),
				}), nil
			default:
				// Page 3 has 1 PR (#148)
				body, _ := json.Marshal([]map[string]any{
					{"number": 148, "state": "open", "draft": false, "title": "Page 3 PR", "updated_at": now.Add(-3 * time.Minute).Format(time.RFC3339), "html_url": "https://github.com/org/r1split/pull/148"},
				})
				return makeMockGHResp(req, 200, string(body), nil), nil
			}
		default:
			return makeMockGHResp(req, 200, `[]`, nil), nil
		}
	})

	cfg := map[string]any{
		"repos":                 []string{"org/r1split"},
		"include_issues":        false,
		"include_pull_requests": true,
		"include_releases":      false,
	}
	sb := buildRealOfficialGitHubSandbox(t, h.store, "inst-r1", cfg, nil, transport, obs)

	// Run 1: fails on Call #3 (Page 2 tail sub-batch).
	if _, err := callOfficialSyncDirect(t, h.store, sb, "inst-r1"); err == nil {
		t.Fatalf("Run 1 expected injected mid-page sub-batch failure, got nil")
	}

	// Verify persisted checkpoint after Run 1 STILL points resume.next_url to Page 2 (NOT Page 3!) & watermark == nil!
	cpMid, found, err := h.store.SourceCheckpointGet(ctx, "inst-r1")
	if err != nil || !found {
		t.Fatalf("SourceCheckpointGet after Run 1: found=%v err=%v", found, err)
	}
	var docMid map[string]any
	_ = json.Unmarshal(cpMid.CheckpointJSON, &docMid)
	pullsMid := docMid["repos"].(map[string]any)["org/r1split"].(map[string]any)["pulls"].(map[string]any)
	if pullsMid["watermark"] != nil {
		t.Fatalf("watermark must NOT advance after mid-page failure, got %v", pullsMid["watermark"])
	}
	resMid := pullsMid["resume"].(map[string]any)
	if resMid["next_url"] != page2URL {
		t.Fatalf("mid-page sub-batch checkpoint MUST stay on Page 2 (%q), got %q", page2URL, resMid["next_url"])
	}
	msgsAfterRun1 := listAllSourceMessages(t, h.store, "inst-r1")
	if len(msgsAfterRun1) != 51 { // 1 from Page 1 + 50 from Page 2 sub-batch 1
		t.Fatalf("expected 51 messages committed before failure, got %d", len(msgsAfterRun1))
	}

	// Run 2: clear fault -> resumes Page 2, ingests missing PR #149 (51st item on Page 2), then ingests Page 3 PR #148!
	mu.Lock()
	injectFault = false
	mu.Unlock()
	res2, err := callOfficialSyncDirect(t, h.store, sb, "inst-r1")
	if err != nil {
		t.Fatalf("Run 2 recovery failed: %v", err)
	}
	if int(extractNumber(res2["committed"])) != 2 {
		t.Fatalf("Run 2 expected 2 remaining messages (#149 from Page 2 + #148 from Page 3), got %+v", res2)
	}

	allMsgs := listAllSourceMessages(t, h.store, "inst-r1")
	if len(allMsgs) != 53 {
		t.Fatalf("expected all 53 PRs (200..148) with zero loss, got %d", len(allMsgs))
	}
	found149 := false
	for _, m := range allMsgs {
		if strings.Contains(m.ExternalID, ":pr:149:") {
			found149 = true
			break
		}
	}
	if !found149 {
		t.Fatalf("Page 2 tail PR #149 was permanently lost!")
	}
}

// R2 · P0 regression: Ordinary commitBatch persistence failure must immediately abort the run
// without leaking uncommitted fingerprints or watermark via another stream or trailing control commit.
func TestOfficialGitHubSourceR2CommitFailureDoesNotLeakUncommittedState(t *testing.T) {
	ctx := context.Background()
	nowISO := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	h := newTestHarness(t, nil)

	var (
		mu          sync.Mutex
		failCommits = true
		pullsHit    int
	)
	obs := &observingFaultCommitter{
		inner: NewSQLiteBatchCommitter(h.store),
		beforeReq: func(_ int, _ plugins.BatchCommitRequest) error {
			mu.Lock()
			fail := failCommits
			mu.Unlock()
			if fail {
				return errors.New("sqlite persistence write failed (simulated)")
			}
			return nil
		},
	}

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/org/r2commit":
			return makeMockGHResp(req, 200, `{"id":7201,"full_name":"org/r2commit","private":false}`, nil), nil
		case "/repos/org/r2commit/issues":
			body, _ := json.Marshal([]map[string]any{
				{"number": 1, "state": "open", "title": "Issue 1", "updated_at": nowISO, "html_url": "https://github.com/org/r2commit/issues/1"},
				{"number": 2, "state": "open", "title": "Issue 2", "updated_at": nowISO, "html_url": "https://github.com/org/r2commit/issues/2"},
			})
			return makeMockGHResp(req, 200, string(body), nil), nil
		case "/repos/org/r2commit/pulls":
			mu.Lock()
			pullsHit++
			mu.Unlock()
			body, _ := json.Marshal([]map[string]any{
				{"number": 9, "state": "open", "draft": false, "title": "PR 9", "updated_at": nowISO, "html_url": "https://github.com/org/r2commit/pull/9"},
			})
			return makeMockGHResp(req, 200, string(body), nil), nil
		default:
			return makeMockGHResp(req, 200, `[]`, nil), nil
		}
	})

	cfg := map[string]any{
		"repos":                 []string{"org/r2commit"},
		"include_issues":        true,
		"include_pull_requests": true,
		"include_releases":      false,
	}
	sb := buildRealOfficialGitHubSandbox(t, h.store, "inst-r2", cfg, nil, transport, obs)

	// Run 1: Issues commitBatch fails -> MUST abort immediately (0 hits to pulls, 0 commits persisted!).
	if _, err := callOfficialSyncDirect(t, h.store, sb, "inst-r2"); err == nil {
		t.Fatalf("Run 1 expected persistence error, got nil")
	}
	mu.Lock()
	if pullsHit != 0 {
		t.Fatalf("commitBatch failure must abort immediately without running subsequent streams, got pullsHit=%d", pullsHit)
	}
	mu.Unlock()
	if len(obs.snapshot()) != 1 {
		t.Fatalf("expected exactly 1 failed commitBatch attempt (no trailing empty commit!), got %d", len(obs.snapshot()))
	}
	if _, found, err := h.store.SourceCheckpointGet(ctx, "inst-r2"); err != nil || found {
		t.Fatalf("failed commitBatch must leave 0 checkpoint rows, found=%v err=%v", found, err)
	}
	if msgs := listAllSourceMessages(t, h.store, "inst-r2"); len(msgs) != 0 {
		t.Fatalf("failed commitBatch must leave 0 messages, got %d", len(msgs))
	}

	// Run 2: clear persistence failure -> all 3 messages (2 issues + 1 PR) ingest cleanly!
	mu.Lock()
	failCommits = false
	mu.Unlock()
	res2, err := callOfficialSyncDirect(t, h.store, sb, "inst-r2")
	if err != nil {
		t.Fatalf("Run 2 recovery failed: %v", err)
	}
	if int(extractNumber(res2["committed"])) != 3 {
		t.Fatalf("Run 2 expected 3 committed messages (zero lost), got %+v", res2)
	}
}

// R3 · P0 regression: Natural eviction (ZERO manual checkpoint tampering!) for BOTH
// single-stream 300 cap (PR #1 open -> closed -> evicted by 300 open PRs -> reopened) AND
// global 3000 cap across multiple repos/streams.
func TestOfficialGitHubSourceR3NaturalEvictionAndGlobal3000Cap(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("natural_single_stream_300_cap_open_close_evict_reopen", func(t *testing.T) {
		round := 1
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/org/natevict":
				return makeMockGHResp(req, 200, `{"id":7301,"full_name":"org/natevict","private":false}`, nil), nil
			case "/repos/org/natevict/pulls", "/repositories/7301/pulls":
				switch round {
				case 1:
					// Round 1: PR #1 open
					body, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "open", "draft": false, "title": "PR #1", "updated_at": now.Add(-30 * time.Minute).Format(time.RFC3339), "html_url": "https://github.com/org/natevict/pull/1"},
					})
					return makeMockGHResp(req, 200, string(body), nil), nil
				case 2:
					// Round 2: PR #1 closed
					body, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "closed", "draft": false, "title": "PR #1", "updated_at": now.Add(-20 * time.Minute).Format(time.RFC3339), "html_url": "https://github.com/org/natevict/pull/1"},
					})
					return makeMockGHResp(req, 200, string(body), nil), nil
				case 3:
					// Round 3: 300 other OPEN PRs (#2..#301) across 3 pages (100/page) -> naturally evicts closed PR #1!
					pageNum := 1
					if p := req.URL.Query().Get("page"); p != "" {
						pageNum, _ = strconv.Atoi(p)
					}
					hdrs := map[string]string{}
					if pageNum < 3 {
						hdrs["Link"] = fmt.Sprintf(`<https://api.github.com/repositories/7301/pulls?state=all&sort=updated&direction=desc&per_page=100&page=%d>; rel="next"`, pageNum+1)
					}
					items := make([]map[string]any, 100)
					startNum := 301 - (pageNum-1)*100
					for i := 0; i < 100; i++ {
						num := startNum - i
						items[i] = map[string]any{
							"number":     num,
							"state":      "open",
							"draft":      false,
							"title":      fmt.Sprintf("Open PR #%d", num),
							"updated_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":   fmt.Sprintf("https://github.com/org/natevict/pull/%d", num),
						}
					}
					body, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				default:
					// Round 4: PR #1 REOPENED with IDENTICAL state snapshot as Round 1!
					body, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "open", "draft": false, "title": "PR #1", "updated_at": now.Add(-1 * time.Minute).Format(time.RFC3339), "html_url": "https://github.com/org/natevict/pull/1"},
					})
					return makeMockGHResp(req, 200, string(body), nil), nil
				}
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":                 []string{"org/natevict"},
			"include_issues":        false,
			"include_pull_requests": true,
			"include_releases":      false,
		}, nil)

		// Round 1: PR #1 open
		s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s1.Committed != 1 {
			t.Fatalf("Round 1 failed: s=%+v err=%v", s1, err)
		}
		// Round 2: PR #1 closed
		round = 2
		s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s2.Committed != 1 {
			t.Fatalf("Round 2 failed: s=%+v err=%v", s2, err)
		}
		// Round 3: 300 other open PRs naturally evict closed PR #1 and bump evict_gen > 0!
		round = 3
		s3, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s3.Committed != 300 {
			t.Fatalf("Round 3 failed: s=%+v err=%v", s3, err)
		}
		cp3, _, _ := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		var doc3 map[string]any
		_ = json.Unmarshal(cp3.CheckpointJSON, &doc3)
		pulls3 := doc3["repos"].(map[string]any)["org/natevict"].(map[string]any)["pulls"].(map[string]any)
		if int(extractNumber(pulls3["evict_gen"])) < 1 {
			t.Fatalf("expected pulls.evict_gen >= 1 after natural eviction, got %v", pulls3["evict_gen"])
		}
		items3 := pulls3["items"].(map[string]any)
		if len(items3) != 300 {
			t.Fatalf("expected exactly 300 items after cap enforcement, got %d", len(items3))
		}
		if _, stillThere := items3["1"]; stillThere {
			t.Fatalf("closed PR #1 should have been naturally evicted by 300 open PRs")
		}

		// Round 4: PR #1 reopened (identical open snapshot hash to Round 1!) -> MUST commit (g1 != g0), zero silent dedup!
		round = 4
		s4, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 4 reopen failed: %v", err)
		}
		if s4.Committed != 1 || s4.Deduplicated != 0 {
			t.Fatalf("Round 4 naturally-evicted PR reopen MUST NOT be swallowed: committed=%d deduplicated=%d", s4.Committed, s4.Deduplicated)
		}
	})

	t.Run("natural_global_3000_cap_across_repos_and_streams", func(t *testing.T) {
		// 4 repos x 3 streams = 12 streams; each stream receives 260 items (total 3120 > 3000 global cap,
		// while every individual stream stays <= 300!) -> triggers global 3000 cap eviction and bumps evict_gen!
		repos := []string{"org/g1", "org/g2", "org/g3", "org/g4"}
		reopenFirst := false
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hdrs := map[string]string{"X-RateLimit-Limit": "5000", "X-RateLimit-Remaining": "4800"}
			for rIdx, r := range repos {
				repoID := 7400 + rIdx
				if req.URL.Path == "/repos/"+r {
					return makeMockGHResp(req, 200, fmt.Sprintf(`{"id":%d,"full_name":%q,"private":false}`, repoID, r), hdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/issues" || req.URL.Path == fmt.Sprintf("/repositories/%d/issues", repoID) {
					if reopenFirst {
						if rIdx == 0 {
							body, _ := json.Marshal([]map[string]any{
								{"number": 1, "state": "open", "title": "Reopened after global eviction", "updated_at": now.Format(time.RFC3339), "html_url": "https://github.com/" + r + "/issues/1"},
							})
							return makeMockGHResp(req, 200, string(body), hdrs), nil
						}
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					items := make([]map[string]any, 260)
					state := "open"
					if rIdx == 0 {
						state = "closed" // repo g1 issues are closed -> evicted first when global 3000 cap hits!
					}
					for i := 0; i < 260; i++ {
						items[i] = map[string]any{
							"number":     i + 1,
							"state":      state,
							"title":      fmt.Sprintf("Issue %d", i+1),
							"updated_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":   fmt.Sprintf("https://github.com/%s/issues/%d", r, i+1),
						}
					}
					body, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/pulls" || req.URL.Path == fmt.Sprintf("/repositories/%d/pulls", repoID) {
					if reopenFirst {
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					items := make([]map[string]any, 260)
					for i := 0; i < 260; i++ {
						items[i] = map[string]any{
							"number":     i + 1,
							"state":      "open",
							"draft":      false,
							"title":      fmt.Sprintf("PR %d", i+1),
							"updated_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":   fmt.Sprintf("https://github.com/%s/pull/%d", r, i+1),
						}
					}
					body, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}
				if req.URL.Path == "/repos/"+r+"/releases" || req.URL.Path == fmt.Sprintf("/repositories/%d/releases", repoID) {
					if reopenFirst {
						return makeMockGHResp(req, 200, `[]`, hdrs), nil
					}
					items := make([]map[string]any, 260)
					for i := 0; i < 260; i++ {
						items[i] = map[string]any{
							"id":           rIdx*10000 + i + 1,
							"tag_name":     fmt.Sprintf("v0.%d.%d", rIdx, i+1),
							"name":         fmt.Sprintf("v0.%d.%d", rIdx, i+1),
							"draft":        false,
							"prerelease":   true, // prerelease => c=false (lower eviction priority than closed g1 issues)
							"published_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
							"created_at":   now.Add(-10 * time.Minute).Format(time.RFC3339),
							"html_url":     fmt.Sprintf("https://github.com/%s/releases/tag/v0.%d.%d", r, rIdx, i+1),
						}
					}
					body, _ := json.Marshal(items)
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}
			}
			return makeMockGHResp(req, 404, `{}`, hdrs), nil
		})

		h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
			"repos":               repos,
			"include_prereleases": true,
		}, nil)

		totalCommitted := 0
		for round := 0; round < 5; round++ {
			sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("global 3000 cap run %d failed: %v", round+1, err)
			}
			totalCommitted += sum.Committed
			if sum.NextDelay == 300*time.Second {
				break
			}
		}
		if totalCommitted != 3120 {
			t.Fatalf("expected 3120 ingested items across 4x3 streams, got %d", totalCommitted)
		}

		cp, _, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SourceCheckpointGet: %v", err)
		}
		var doc map[string]any
		_ = json.Unmarshal(cp.CheckpointJSON, &doc)
		reposMap := doc["repos"].(map[string]any)
		totalKept := 0
		for _, r := range repos {
			rm := reposMap[r].(map[string]any)
			for _, sn := range []string{"issues", "pulls", "releases"} {
				totalKept += len(rm[sn].(map[string]any)["items"].(map[string]any))
			}
		}
		if totalKept > 3000 {
			t.Fatalf("global checkpoint items exceeded 3000 cap: got %d", totalKept)
		}
		g1Issues := reposMap["org/g1"].(map[string]any)["issues"].(map[string]any)
		if int(extractNumber(g1Issues["evict_gen"])) < 1 {
			t.Fatalf("expected org/g1 issues evict_gen >= 1 after global eviction, got %v", g1Issues["evict_gen"])
		}

		// Reopen evicted issue #1 in org/g1 -> must commit cleanly!
		reopenFirst = true
		sum2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sum2.Committed != 1 || sum2.Deduplicated != 0 {
			t.Fatalf("reopening globally evicted item failed: sum=%+v err=%v", sum2, err)
		}
	})
}

// R4 · P1 regression: Verify EVERY real commitBatch call's exact msg count (<=50) and exact
// json.Marshal byte length (<= 1.5 MiB), including heavy quote/HTML escaping and huge untrusted Release name!
func TestOfficialGitHubSourceR4ExactJSONBatchCapAndUntrustedBounds(t *testing.T) {
	ctx := context.Background()
	nowISO := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	var patBytes [12]byte
	_, _ = rand.Read(patBytes[:])
	secretPAT := "ghp_e2e_redaction_" + hex.EncodeToString(patBytes[:])

	t.Run("segmented_batch_over_50_and_pat_zero_leak_real_batch_audit", func(t *testing.T) {
		h := newTestHarness(t, nil)
		obs := &observingFaultCommitter{inner: NewSQLiteBatchCommitter(h.store)}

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

		cfg := map[string]any{
			"repos":                 []string{"org/batch"},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
		}
		sb := buildRealOfficialGitHubSandbox(t, h.store, "inst-batch50", cfg, map[string]string{"github_pat": secretPAT}, transport, obs)
		res, err := callOfficialSyncDirect(t, h.store, sb, "inst-batch50")
		if err != nil {
			t.Fatalf("segmented sync failed: %v", err)
		}
		if int(extractNumber(res["committed"])) != 65 {
			t.Fatalf("expected 65 committed messages, got %+v", res)
		}

		// Inspect EVERY actual commitBatch call: must be [50, 15] (plus optional control commit of 0).
		var msgBatchCounts []int
		for _, c := range obs.snapshot() {
			if c.MsgCount > 50 {
				t.Fatalf("commitBatch #%d exceeded 50 message cap: got %d", c.CallIndex, c.MsgCount)
			}
			if c.MessagesJSONSz > exactMaxBatchJSONBytes {
				t.Fatalf("commitBatch #%d exceeded 1.5 MiB JSON cap: got %d bytes", c.CallIndex, c.MessagesJSONSz)
			}
			if c.MsgCount > 0 {
				msgBatchCounts = append(msgBatchCounts, c.MsgCount)
			}
		}
		if len(msgBatchCounts) != 2 || msgBatchCounts[0] != 50 || msgBatchCounts[1] != 15 {
			t.Fatalf("expected exact split [50, 15], got %v", msgBatchCounts)
		}

		if _, found, err := h.store.PluginKVGet(ctx, "inst-batch50", "checkpoint"); err != nil || found {
			t.Fatalf("plugin_kv should not be used for checkpoint, found=%v err=%v", found, err)
		}
		msgs := listAllSourceMessages(t, h.store, "inst-batch50")
		for _, m := range msgs {
			if strings.Contains(m.Title, secretPAT) || strings.Contains(m.Content, secretPAT) || strings.Contains(string(m.Metadata), secretPAT) {
				t.Fatalf("PAT leaked into stored message %s", m.ID)
			}
		}
		cp, found, _ := h.store.SourceCheckpointGet(ctx, "inst-batch50")
		if !found || strings.Contains(string(cp.CheckpointJSON), secretPAT) {
			t.Fatalf("PAT leaked into source_checkpoints")
		}
		for _, entry := range sb.Logs().Snapshot() {
			if strings.Contains(entry.Message, secretPAT) {
				t.Fatalf("PAT leaked into sandbox logs")
			}
		}
	})

	t.Run("heavy_quote_and_html_escaping_stays_strictly_under_1_5_mib_real_json", func(t *testing.T) {
		h := newTestHarness(t, nil)
		obs := &observingFaultCommitter{inner: NewSQLiteBatchCommitter(h.store)}

		// 24 issues (< 50 count cap!) each with 40 KiB of `"` & `<` -> JS/Go JSON escaping expands
		// `"` to `\"` (2x) and `<` to `\u003c` (6x), exceeding 1.5 MiB unless exact JSON sizing is enforced!
		escapedBody := strings.Repeat(`"<>&`, 10*1024) // 40 KiB raw -> ~160 KiB Go JSON each!
		issues := make([]map[string]any, 24)
		for i := 0; i < 24; i++ {
			issues[i] = map[string]any{
				"number":     i + 1,
				"state":      "open",
				"title":      fmt.Sprintf("Escaped issue #%d", i+1),
				"body":       escapedBody,
				"updated_at": nowISO,
				"html_url":   fmt.Sprintf("https://github.com/org/esc/issues/%d", i+1),
			}
		}
		issuesJSON, _ := json.Marshal(issues)

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/org/esc":
				return makeMockGHResp(req, 200, `{"id":7005,"full_name":"org/esc","private":false}`, nil), nil
			case "/repos/org/esc/issues":
				return makeMockGHResp(req, 200, string(issuesJSON), nil), nil
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})

		cfg := map[string]any{
			"repos":                 []string{"org/esc"},
			"include_issues":        true,
			"include_pull_requests": false,
			"include_releases":      false,
			"max_content_bytes":     65536,
		}
		sb := buildRealOfficialGitHubSandbox(t, h.store, "inst-esc", cfg, nil, transport, obs)
		res, err := callOfficialSyncDirect(t, h.store, sb, "inst-esc")
		if err != nil {
			t.Fatalf("heavy-escaping sync failed: %v", err)
		}
		if int(extractNumber(res["committed"])) != 24 {
			t.Fatalf("expected 24 committed messages, got %+v", res)
		}

		nonEmptyBatches := 0
		for _, c := range obs.snapshot() {
			if c.MessagesJSONSz > exactMaxBatchJSONBytes {
				t.Fatalf("commitBatch #%d real json.Marshal size %d exceeded 1.5 MiB (%d)", c.CallIndex, c.MessagesJSONSz, exactMaxBatchJSONBytes)
			}
			if c.MsgCount > 0 {
				nonEmptyBatches++
			}
		}
		if nonEmptyBatches < 2 {
			t.Fatalf("expected >= 2 byte-bounded batches for escaped payload, got %d", nonEmptyBatches)
		}
	})

	t.Run("huge_2mib_untrusted_release_name_bounded_strictly_under_1_5_mib", func(t *testing.T) {
		h := newTestHarness(t, nil)
		obs := &observingFaultCommitter{inner: NewSQLiteBatchCommitter(h.store)}

		hugeName := strings.Repeat("ReleaseName", 200*1024) // ~2.2 MiB untrusted name!
		rels, _ := json.Marshal([]map[string]any{
			{
				"id":           88801,
				"tag_name":     "v9.9.9",
				"name":         hugeName,
				"draft":        false,
				"prerelease":   false,
				"published_at": nowISO,
				"created_at":   nowISO,
				"html_url":     "https://github.com/org/hugerel/releases/tag/v9.9.9",
				"body":         "Normal notes",
			},
		})

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/org/hugerel":
				return makeMockGHResp(req, 200, `{"id":7006,"full_name":"org/hugerel","private":false}`, nil), nil
			case "/repos/org/hugerel/releases":
				return makeMockGHResp(req, 200, string(rels), nil), nil
			default:
				return makeMockGHResp(req, 200, `[]`, nil), nil
			}
		})

		cfg := map[string]any{
			"repos":                 []string{"org/hugerel"},
			"include_issues":        false,
			"include_pull_requests": false,
			"include_releases":      true,
		}
		sb := buildRealOfficialGitHubSandbox(t, h.store, "inst-hugerel", cfg, nil, transport, obs)
		res, err := callOfficialSyncDirect(t, h.store, sb, "inst-hugerel")
		if err != nil {
			t.Fatalf("huge release name sync failed: %v", err)
		}
		if int(extractNumber(res["committed"])) != 1 {
			t.Fatalf("expected 1 committed release, got %+v", res)
		}
		for _, c := range obs.snapshot() {
			if c.MessagesJSONSz > exactMaxBatchJSONBytes {
				t.Fatalf("huge release name batch size %d exceeded 1.5 MiB", c.MessagesJSONSz)
			}
		}
		msgs := listAllSourceMessages(t, h.store, "inst-hugerel")
		if len(msgs) != 1 || len(msgs[0].Metadata) > 4096 {
			t.Fatalf("expected release metadata cleanly bounded, got len=%d", len(msgs[0].Metadata))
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
				q := req.URL.Query()
				sinceVal := q.Get("since")
				page := q.Get("page")
				if page == "" || page == "1" {
					hdrs := map[string]string{
						"Link": fmt.Sprintf(
							`<https://api.github.com/repositories/7002/issues?state=all&sort=updated&direction=asc&per_page=100&since=%s&page=2>; rel="next"`,
							url.QueryEscape(sinceVal),
						),
					}
					body, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "open", "title": "Page 1", "updated_at": nowISO, "html_url": "https://github.com/org/cas/issues/1"},
					})
					return makeMockGHResp(req, 200, string(body), hdrs), nil
				}
				if page == "2" {
					_, bumpErr := hPtr.store.CommitSourceBatch(ctx, store.CommitSourceBatchInput{
						InstanceID:     instID,
						CheckpointJSON: json.RawMessage(`{"schema_version":1,"next_repo_index":0,"repos":{}}`),
						HasCheckpoint:  true,
					})
					if bumpErr != nil {
						return nil, bumpErr
					}
					hdrs := map[string]string{
						"Link": fmt.Sprintf(
							`<https://api.github.com/repositories/7002/issues?state=all&sort=updated&direction=asc&per_page=100&since=%s&page=3>; rel="next"`,
							url.QueryEscape(sinceVal),
						),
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
		msgs := listAllSourceMessages(t, h.store, inst.InstanceID)
		if len(msgs) != 1 {
			t.Fatalf("expected 1 message preserved from page 1 before CAS abort, got %d", len(msgs))
		}
	})
}

// R6 · P1 regression: Invalid, disallowed, or semantically drifted Link: rel="next" MUST NOT be
// treated as end-of-pagination or advance watermark, and MUST make 0 requests to the bad URL.
func TestOfficialGitHubSourceR6InvalidPaginationLinkDoesNotAdvanceWatermark(t *testing.T) {
	ctx := context.Background()
	nowISO := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	badLinks := []struct {
		name string
		link string
	}{
		{
			name: "cross_repo_path",
			link: `<https://api.github.com/repos/evil/other/issues?state=all&sort=updated&direction=asc&per_page=100&since=2026-12-15T00:00:00Z&page=2>; rel="next"`,
		},
		{
			name: "disallowed_query_param",
			link: `<https://api.github.com/repos/org/badlink/issues?state=all&sort=updated&direction=asc&per_page=100&since=2026-12-15T00:00:00Z&page=2&filter=all>; rel="next"`,
		},
		{
			name: "semantic_drift_direction_desc",
			link: `<https://api.github.com/repos/org/badlink/issues?state=all&sort=updated&direction=desc&per_page=100&since=2026-12-15T00:00:00Z&page=2>; rel="next"`,
		},
		{
			name: "issues_missing_since",
			link: `<https://api.github.com/repos/org/badlink/issues?state=all&sort=updated&direction=asc&per_page=100&page=2>; rel="next"`,
		},
		{
			name: "missing_pagination_cursor_or_page",
			link: `<https://api.github.com/repos/org/badlink/issues?state=all&sort=updated&direction=asc&per_page=100&since=2026-12-15T00:00:00Z>; rel="next"`,
		},
	}

	for _, tc := range badLinks {
		t.Run(tc.name, func(t *testing.T) {
			var page2OrBadHits int
			transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/repos/org/badlink" {
					return makeMockGHResp(req, 200, `{"id":7601,"full_name":"org/badlink","private":false}`, nil), nil
				}
				if req.URL.Path == "/repos/org/badlink/issues" && req.URL.Query().Get("page") == "" {
					body, _ := json.Marshal([]map[string]any{
						{"number": 1, "state": "open", "title": "Issue 1", "updated_at": nowISO, "html_url": "https://github.com/org/badlink/issues/1"},
					})
					return makeMockGHResp(req, 200, string(body), map[string]string{
						"Link": tc.link,
					}), nil
				}
				page2OrBadHits++
				return makeMockGHResp(req, 200, `[]`, nil), nil
			})

			h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
				"repos":                 []string{"org/badlink"},
				"include_issues":        true,
				"include_pull_requests": false,
				"include_releases":      false,
			}, nil)

			if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err == nil {
				t.Fatalf("%s: invalid rel=next link MUST fail the stream instead of succeeding", tc.name)
			}
			if page2OrBadHits != 0 {
				t.Fatalf("%s: expected 0 requests to bad Link URL, got %d", tc.name, page2OrBadHits)
			}
			if cp, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID); err == nil && found {
				var doc map[string]any
				_ = json.Unmarshal(cp.CheckpointJSON, &doc)
				if repos, ok := doc["repos"].(map[string]any); ok {
					if r, ok := repos["org/badlink"].(map[string]any); ok {
						if iss, ok := r["issues"].(map[string]any); ok && iss["watermark"] != nil {
							t.Fatalf("%s: watermark MUST NOT advance on invalid rel=next link, got %v", tc.name, iss["watermark"])
						}
					}
				}
			}
		})
	}
}

// R7 · P1 regression: Real 22-second soft timeout smooth yield, persisting resume/next_repo_index
// and returning short 10s delay well before the 30s hard sandbox timeout.
func TestOfficialGitHubSourceR7SoftTimeout22sSmoothYield(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	nowISO := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	var (
		mu       sync.Mutex
		repo2Hit int
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		// 4 requests for repo-1 x 5.6s = 22.4s (> 22s soft timeout, < 30s hard sandbox timeout) ->
		// must yield smoothly BEFORE starting repo-2!
		select {
		case <-time.After(5600 * time.Millisecond):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		switch req.URL.Path {
		case "/repos/org/slow1":
			return makeMockGHResp(req, 200, `{"id":7701,"full_name":"org/slow1","private":false}`, nil), nil
		case "/repos/org/slow1/issues":
			body, _ := json.Marshal([]map[string]any{
				{"number": 1, "state": "open", "title": "Slow repo 1 issue", "updated_at": nowISO, "html_url": "https://github.com/org/slow1/issues/1"},
			})
			return makeMockGHResp(req, 200, string(body), nil), nil
		case "/repos/org/slow2":
			mu.Lock()
			repo2Hit++
			mu.Unlock()
			return makeMockGHResp(req, 200, `{"id":7702,"full_name":"org/slow2","private":false}`, nil), nil
		default:
			return makeMockGHResp(req, 200, `[]`, nil), nil
		}
	})

	h, inst := installRealOfficialGitHubSource(t, transport, map[string]any{
		"repos": []string{"org/slow1", "org/slow2"},
	}, nil)

	sum, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("22s soft timeout must yield smoothly without hitting 30s hard timeout, got err: %v", err)
	}
	if sum.Committed != 1 {
		t.Fatalf("expected repo-1's 1 message committed before soft timeout yield, got %d", sum.Committed)
	}
	if sum.NextDelay != 10*time.Second {
		t.Fatalf("expected 10s short resume delay after 22s soft timeout yield, got %v", sum.NextDelay)
	}
	mu.Lock()
	if repo2Hit != 0 {
		t.Fatalf("expected soft timeout yield before starting repo-2, got repo2Hit=%d", repo2Hit)
	}
	mu.Unlock()

	cp, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID)
	if err != nil || !found {
		t.Fatalf("expected persisted checkpoint after soft timeout yield, found=%v err=%v", found, err)
	}
	var doc map[string]any
	_ = json.Unmarshal(cp.CheckpointJSON, &doc)
	if int(extractNumber(doc["next_repo_index"])) != 1 || int(extractNumber(doc["sweep_remaining"])) != 1 {
		t.Fatalf("expected next_repo_index=1 sweep_remaining=1 after soft timeout yield, got %+v", doc)
	}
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

	if msgs := listAllSourceMessages(t, h.store, inst.InstanceID); len(msgs) != 0 {
		t.Fatalf("testConnection must write 0 messages, got %d", len(msgs))
	}
	if _, found, err := h.store.SourceCheckpointGet(ctx, inst.InstanceID); err != nil || found {
		t.Fatalf("testConnection must write 0 checkpoints, found=%v err=%v", found, err)
	}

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
