package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
)

type schedulerRoundTripFunc func(*http.Request) (*http.Response, error)

func (f schedulerRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeSchedulerJSONResp(req *http.Request, status int, body string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestDefaultSourceMaxDelayIs24Hours(t *testing.T) {
	if DefaultSourceMaxDelay != 24*time.Hour {
		t.Fatalf("DefaultSourceMaxDelay = %v, want 24h", DefaultSourceMaxDelay)
	}

	h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
		mOpts.MaxPollDelay = 0 // use DefaultSourceMaxDelay
	})

	pluginFile := filepath.Join(t.TempDir(), "delay-source.js")
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.delay-probe",
  "name": "Delay Probe",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": { "network": {} }
}
*/
export function sync() {
  const mode = host.config.get("mode") || "24h";
  if (mode === "48h") {
    return { committed: 0, retry_after_ms: 48 * 3600 * 1000 };
  }
  return { committed: 0, next_delay_ms: 24 * 3600 * 1000 };
}
`
	if err := os.WriteFile(pluginFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write plugin: %v", err)
	}
	preview, err := h.mgr.PreviewArtifact(pluginFile, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst, err := h.mgr.InstallPlugin(context.Background(), InstallPluginInput{
		InstanceID:             "delay-inst",
		ArtifactPath:           pluginFile,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"mode": "24h"},
		Paused:                 true,
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	// 24h poll delay is honored without being clipped to 1h.
	summary, err := h.mgr.SyncNow(context.Background(), inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow(24h): %v", err)
	}
	if summary.NextDelay != 24*time.Hour {
		t.Fatalf("expected NextDelay=24h, got %v", summary.NextDelay)
	}

	// 48h retry_after_ms is clamped to DefaultSourceMaxDelay (24h).
	if _, err := h.mgr.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config:     map[string]any{"mode": "48h"},
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(48h): %v", err)
	}
	summary, err = h.mgr.SyncNow(context.Background(), inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow(48h): %v", err)
	}
	if summary.NextDelay != 24*time.Hour {
		t.Fatalf("expected clamped NextDelay=24h, got %v", summary.NextDelay)
	}
}

func TestManagerBaseTransportEndToEndGitHubPublicRepoFlow(t *testing.T) {
	pat := "ghp_manager_e2e_secret_1234567890"
	var (
		mu          sync.Mutex
		seenPaths   []string
		seenAuths   []string
		repoPrivate bool
	)

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		seenPaths = append(seenPaths, req.URL.Path)
		seenAuths = append(seenAuths, req.Header.Get("Authorization"))
		isPrivate := repoPrivate
		mu.Unlock()

		switch strings.ToLower(req.URL.Path) {
		case "/repos/lotwt/postperch":
			return makeSchedulerJSONResp(req, http.StatusOK, fmt.Sprintf(`{"id":8888,"full_name":"LoTwT/PostPerch","private":%v}`, isPrivate)), nil
		case "/repositories/8888/issues":
			return makeSchedulerJSONResp(req, http.StatusOK, fmt.Sprintf(`[{"number":7,"title":"Issue with echo %s"}]`, req.Header.Get("Authorization"))), nil
		default:
			return makeSchedulerJSONResp(req, http.StatusNotFound, `{"message":"Not Found"}`), nil
		}
	})

	h := newTestHarness(t, func(mOpts *ManagerOptions, _ *store.Options) {
		mOpts.BaseTransport = transport
	})

	pluginFile := filepath.Join(t.TempDir(), "github-e2e-source.js")
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.github-e2e",
  "name": "GitHub E2E",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "hosts": ["api.github.com"],
      "allow_public_redirects": false
    },
    "secrets": ["github_pat"],
    "auth_bindings": [
      {
        "secret_ref": "github_pat",
        "repo_config_key": "repos",
        "repo_streams": ["issues", "pulls", "releases"],
        "optional": true,
        "require_public_only": true,
        "scheme": "https",
        "host": "api.github.com",
        "methods": ["GET"],
        "disallow_query_on_exact": true,
        "allowed_query_params": ["state", "per_page", "page"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  },
  "limits": {
    "run_timeout_ms": 30000,
    "max_response_bytes": 5242880
  }
}
*/
export function testConnection() {
  const r = host.http.request({ url: "https://api.github.com/repos/LoTwT/PostPerch" });
  const meta = JSON.parse(r.body);
  return { ok: true, id: meta.id, full_name: meta.full_name };
}

export function sync(ctx) {
  const skipTarget = host.kv.get("skip_preflight_target");
  if (skipTarget) {
    host.http.request({ url: skipTarget });
    return { committed: 0, deduplicated: 0, revision: ctx.revision };
  }
  const metaResp = host.http.request({ url: "https://api.github.com/repos/LoTwT/PostPerch" });
  if (metaResp.status !== 200) {
    throw new Error("meta failed: " + metaResp.status);
  }
  const issuesResp = host.http.request({ url: "https://api.github.com/repositories/8888/issues?state=all&per_page=10" });
  const items = JSON.parse(issuesResp.body);
  const tag = host.config.get("run_tag") || "anon";
  const res = host.commitBatch([
    {
      external_id: "gh:8888:issue:7:" + tag,
      kind: "github.issue",
      title: items[0].title,
      content: "issue body",
      content_type: "text/plain"
    }
  ], { last_tag: tag }, { expected_revision: ctx.revision });
  return { committed: res.committed, deduplicated: res.deduplicated, revision: res.revision };
}
`
	if err := os.WriteFile(pluginFile, []byte(src), 0o600); err != nil {
		t.Fatalf("write plugin: %v", err)
	}

	preview, err := h.mgr.PreviewArtifact(pluginFile, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}
	inst, err := h.mgr.InstallPlugin(context.Background(), InstallPluginInput{
		InstanceID:             "gh-e2e-1",
		ArtifactPath:           pluginFile,
		ExpectedArtifactSHA256: preview.ArtifactSHA256,
		ExpectedManifestHash:   preview.ManifestHash,
		Config:                 map[string]any{"repos": []string{"LoTwT/PostPerch"}, "run_tag": "anon"},
		Paused:                 true,
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	// 1. Anonymous testConnection + SyncNow work without PAT configured (Optional: true).
	probeRes, err := h.mgr.TestPluginConnection(context.Background(), inst.InstanceID)
	if err != nil {
		t.Fatalf("TestPluginConnection(anon): %v", err)
	}
	if probeMap := probeRes.(map[string]any); probeMap["full_name"] != "LoTwT/PostPerch" {
		t.Fatalf("unexpected probe result: %#v", probeRes)
	}

	summary, err := h.mgr.SyncNow(context.Background(), inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow(anon): %v", err)
	}
	if summary.Committed != 1 {
		t.Fatalf("expected 1 committed message in anonymous mode, got %+v", summary)
	}
	mu.Lock()
	for i, auth := range seenAuths {
		if auth != "" {
			t.Fatalf("anonymous call[%d] unexpectedly sent Authorization=%q", i, auth)
		}
	}
	seenPaths = nil
	seenAuths = nil
	mu.Unlock()

	// 2. Configure PAT via SetPluginSecrets -> next SyncNow injects Authorization and redacts PAT.
	if err := h.mgr.SetPluginSecrets(context.Background(), inst.InstanceID, map[string]string{
		"github_pat": pat,
	}); err != nil {
		t.Fatalf("SetPluginSecrets: %v", err)
	}
	if _, err := h.mgr.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config:     map[string]any{"repos": []string{"LoTwT/PostPerch"}, "run_tag": "authed"},
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(run_tag): %v", err)
	}
	summary, err = h.mgr.SyncNow(context.Background(), inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow(authed): %v", err)
	}
	if summary.Committed != 1 {
		t.Fatalf("expected 1 committed message in authed mode, got %+v", summary)
	}
	mu.Lock()
	if len(seenAuths) != 2 || seenAuths[0] != "Bearer "+pat || seenAuths[1] != "Bearer "+pat {
		t.Fatalf("expected Bearer PAT on both metadata & derived /repositories/8888/issues, got paths=%v auths=%v", seenPaths, seenAuths)
	}
	seenPaths = nil
	seenAuths = nil
	mu.Unlock()

	// Verify stored messages never contain plaintext PAT.
	srcID := inst.InstanceID
	page, err := h.store.MessageList(context.Background(), domain.MessageListInput{SourceID: &srcID})
	if err != nil {
		t.Fatalf("MessageList: %v", err)
	}
	if len(page.Messages) != 2 {
		t.Fatalf("expected 2 stored messages, got %d", len(page.Messages))
	}
	for _, msg := range page.Messages {
		if strings.Contains(msg.Title, pat) || strings.Contains(msg.Content, pat) {
			t.Fatalf("stored message leaked PAT: title=%q content=%q", msg.Title, msg.Content)
		}
	}

	// 3. Without touching config or secrets (so the exact same cached *plugins.Sandbox is reused),
	// skipping metadata preflight on subsequent SyncNow rounds MUST fail pre-send with
	// ErrRepoNotVerifiedPublic (MayHaveSent=false, 0 upstream hits) for both repo-name and numeric-ID paths.
	h.mgr.mu.Lock()
	cachedBefore := h.mgr.sandboxes[inst.InstanceID]
	h.mgr.mu.Unlock()
	if cachedBefore == nil {
		t.Fatalf("expected cached *plugins.Sandbox after SyncNow(authed)")
	}

	skipTargets := []string{
		"https://api.github.com/repos/LoTwT/PostPerch/issues?state=all&per_page=10",
		"https://api.github.com/repositories/8888/issues?state=all&per_page=10",
	}
	for _, target := range skipTargets {
		if err := h.store.PluginKVSet(context.Background(), inst.InstanceID, "skip_preflight_target", target); err != nil {
			t.Fatalf("PluginKVSet(skip_preflight_target=%s): %v", target, err)
		}
		_, err := h.mgr.SyncNow(context.Background(), inst.InstanceID)
		if !errors.Is(err, plugins.ErrRepoNotVerifiedPublic) {
			t.Fatalf("cached sandbox skip preflight (%s): expected ErrRepoNotVerifiedPublic, got %v", target, err)
		}
		phase, mayHaveSent := plugins.ClassifyNetworkError(err)
		if phase != plugins.PhaseDomainDenied || mayHaveSent {
			t.Fatalf("cached sandbox skip preflight (%s): expected phase=%s mayHaveSent=false, got phase=%s mayHaveSent=%v", target, plugins.PhaseDomainDenied, phase, mayHaveSent)
		}
		mu.Lock()
		if len(seenPaths) != 0 {
			t.Fatalf("cached sandbox skip preflight (%s): expected 0 upstream hits, got %v", target, seenPaths)
		}
		mu.Unlock()

		h.mgr.mu.Lock()
		cachedAfter := h.mgr.sandboxes[inst.InstanceID]
		h.mgr.mu.Unlock()
		if cachedAfter != cachedBefore {
			t.Fatalf("expected SyncNow to reuse the exact same cached *plugins.Sandbox (%p vs %p)", cachedBefore, cachedAfter)
		}
	}
	if err := h.store.PluginKVDelete(context.Background(), inst.InstanceID, "skip_preflight_target"); err != nil {
		t.Fatalf("PluginKVDelete(skip_preflight_target): %v", err)
	}

	// 4. Adding a new repo without ApproveDerivedHosts fails with ErrDerivedHostNotAuthorized;
	// approving it succeeds; removing it revokes it.
	_, err = h.mgr.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
		InstanceID:          inst.InstanceID,
		Config:              map[string]any{"repos": []string{"LoTwT/PostPerch", "octo/newrepo"}},
		ApproveDerivedHosts: false,
	})
	if !errors.Is(err, plugins.ErrDerivedHostNotAuthorized) || !errors.Is(err, plugins.ErrApprovalRequired) {
		t.Fatalf("adding unapproved repo must fail with ErrDerivedHostNotAuthorized, got %v", err)
	}
	addRepoCfg := map[string]any{"repos": []string{"LoTwT/PostPerch", "octo/newrepo"}}
	if _, err := h.mgr.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     addRepoCfg,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: mustDerivedFingerprint(t, h.mgr, inst.InstanceID, addRepoCfg),
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(ApproveDerivedHosts=true): %v", err)
	}
	// Remove octo/newrepo and verify re-adding it without approval fails again.
	removeRepoCfg := map[string]any{"repos": []string{"LoTwT/PostPerch"}}
	if _, err := h.mgr.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     removeRepoCfg,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: mustDerivedFingerprint(t, h.mgr, inst.InstanceID, removeRepoCfg),
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(remove repo): %v", err)
	}
	if _, err := h.mgr.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
		InstanceID:          inst.InstanceID,
		Config:              map[string]any{"repos": []string{"LoTwT/PostPerch", "octo/newrepo"}},
		ApproveDerivedHosts: false,
	}); !errors.Is(err, plugins.ErrDerivedHostNotAuthorized) {
		t.Fatalf("re-adding removed repo without approval must fail, got %v", err)
	}

	// 5. Repo turns private -> SyncNow fails with ErrRepoPrivateForbidden and 0 stream hits!
	mu.Lock()
	repoPrivate = true
	seenPaths = nil
	mu.Unlock()
	if _, err := h.mgr.SyncNow(context.Background(), inst.InstanceID); !errors.Is(err, plugins.ErrRepoPrivateForbidden) {
		t.Fatalf("private repo must fail with ErrRepoPrivateForbidden, got %v", err)
	}
	mu.Lock()
	if len(seenPaths) != 1 || strings.ToLower(seenPaths[0]) != "/repos/lotwt/postperch" {
		t.Fatalf("expected only metadata request and 0 stream hits for private repo, got %v", seenPaths)
	}
	mu.Unlock()
}
