package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	mygoui "github.com/egoist/mygo/ui"
)

type uiRoundTripFunc func(*http.Request) (*http.Response, error)

func (f uiRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeUIMockGHResp(req *http.Request, status int, body string, headers map[string]string) *http.Response {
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

func TestOfficialGitHubSourceDesktopUIEndToEnd(t *testing.T) {
	ctx := context.Background()
	scratchDir := strings.TrimSpace(os.Getenv("POSTPERCH_RENDER_SCRATCH_DIR"))
	now := time.Now().UTC().Truncate(time.Second)
	issueTS := now.Add(-20 * time.Minute).Format(time.RFC3339)
	prTS := now.Add(-15 * time.Minute).Format(time.RFC3339)
	relTS := now.Add(-10 * time.Minute).Format(time.RFC3339)

	transport := uiRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdrs := map[string]string{
			"X-RateLimit-Limit":     "60",
			"X-RateLimit-Remaining": "55",
		}
		switch req.URL.Path {
		case "/repos/lotwt/postperch":
			return makeUIMockGHResp(req, 200, `{"id":99001,"full_name":"LoTwT/PostPerch","private":false}`, hdrs), nil
		case "/repos/lotwt/postperch/issues":
			body, _ := json.Marshal([]map[string]any{
				{
					"number":       128,
					"state":        "open",
					"state_reason": nil,
					"title":        "官方 GitHub 公开仓插件支持三流增量同步",
					"body":         "## 变更说明\n\n本次更新正式提供官方只读 `postperch.github-source` 插件，支持 Issues、Pull Requests 与 Releases 三流同步。\n\n- 严格仅限公开仓库，每轮执行元数据预检\n- 支持可选 Fine-grained PAT 提额至 5,000 次/小时\n- GitHub 原仓标签仅展示在正文摘要中，绝不污染 PostPerch 分拣标签 🚀",
					"updated_at":   issueTS,
					"html_url":     "https://github.com/LoTwT/PostPerch/issues/128",
					"user":         map[string]any{"login": "octocat"},
					"labels":       []map[string]any{{"name": "enhancement"}, {"name": "desktop"}},
				},
			})
			return makeUIMockGHResp(req, 200, string(body), hdrs), nil
		case "/repos/lotwt/postperch/pulls":
			body, _ := json.Marshal([]map[string]any{
				{
					"number":              129,
					"state":               "open",
					"draft":               false,
					"merged_at":           nil,
					"title":               "feat(desktop): register official github-source plugin",
					"body":                "Add embedded `github-source.ts` and full E2E verification suite.",
					"updated_at":          prTS,
					"html_url":            "https://github.com/LoTwT/PostPerch/pull/129",
					"user":                map[string]any{"login": "eruoos"},
					"labels":              []map[string]any{{"name": "area/plugins"}},
					"requested_reviewers": []map[string]any{{"login": "astra"}},
					"requested_teams":     []map[string]any{{"slug": "maintainers"}},
				},
			})
			return makeUIMockGHResp(req, 200, string(body), hdrs), nil
		case "/repos/lotwt/postperch/releases":
			body, _ := json.Marshal([]map[string]any{
				{
					"id":           778899,
					"tag_name":     "v0.2.0",
					"name":         "Desktop Official Catalog Preview",
					"draft":        false,
					"prerelease":   false,
					"published_at": relTS,
					"created_at":   relTS,
					"html_url":     "https://github.com/LoTwT/PostPerch/releases/tag/v0.2.0",
					"author":       map[string]any{"login": "lotwt"},
					"body":         "### 发布亮点\n\n- 官方插件目录一键静态审查导入\n- 支持 GitHub Issues / PRs / Releases 公开仓同步",
				},
			})
			return makeUIMockGHResp(req, 200, string(body), hdrs), nil
		default:
			return makeUIMockGHResp(req, 404, `{"message":"Not Found"}`, hdrs), nil
		}
	})

	// 1. Fresh Desktop startup using real default production OfficialCatalog() (zero preinstalled plugins!).
	svc, err := application.NewAppService(ctx, application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "e2e-sha",
			Injected:       true,
		},
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      &controllableAutostart{},
		PluginSchedulerOptions: &scheduler.ManagerOptions{
			BaseTransport: transport,
		},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if initialPlugins, err := svc.ListPlugins(ctx, nil); err != nil || len(initialPlugins) != 0 {
		t.Fatalf("fresh Desktop startup MUST have 0 preinstalled plugins, got %d (err=%v)", len(initialPlugins), err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	tt.Frame()

	// Fresh inbox shows empty guidance ("准备就绪，等待接入来源").
	if !tt.HasText("准备就绪，等待接入来源") {
		t.Fatalf("expected fresh empty inbox guidance, got texts: %v", tt.Texts())
	}

	// 2. Navigate to 插件管理 -> verify 「官方插件目录」 lists GitHub 公开仓库来源.
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if !tt.HasText("官方插件目录") || !tt.HasText("GitHub 公开仓库来源") || !tt.HasText("审查并导入") {
		t.Fatalf("expected real official catalog GitHub 公开仓库来源 entry, got texts: %v", tt.Texts())
	}

	// 3. Click "审查并导入" -> verify zero-execution static review modal & non-default 30s/5 MiB budgets.
	if err := tt.Click("official-catalog-import-postperch.github-source"); err != nil {
		t.Fatalf("click official-catalog-import-postperch.github-source: %v", err)
	}
	tt.Frame()

	modalTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"GitHub 公开仓库来源 · v1.2.0",
		"零代码执行预审",
		"非默认运行预算",
		"30 秒（默认 15 秒）",
		"5 MiB（默认 4 MiB）",
		"实时解析的具体派生目标与凭据路径",
		"仅开放 (open)",
		"全部状态 (all)",
		"更新实体状态（推送时间线）",
		"静默忽略关闭",
	} {
		if !strings.Contains(modalTexts, want) {
			t.Fatalf("review modal missing %q;\ntexts:\n%s", want, modalTexts)
		}
	}

	// 4. Enter public repo LoTwT/PostPerch -> verify live derived paths for all 3 streams appear immediately.
	scrollAreaDown(t, tt, "plugin-review-scroll", 460)
	if err := tt.Focus("review-cfg-repos"); err != nil {
		t.Fatalf("focus review-cfg-repos: %v", err)
	}
	tt.Type("LoTwT/PostPerch")
	tt.Frame()

	liveTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"/repos/lotwt/postperch",
		"/repos/lotwt/postperch/issues",
		"/repos/lotwt/postperch/pulls",
		"/repos/lotwt/postperch/releases",
		"仅限公开仓库",
	} {
		if !strings.Contains(liveTexts, want) {
			t.Fatalf("live derived preview missing %q;\ntexts:\n%s", want, liveTexts)
		}
	}

	// Frame both non-default runtime budget AND live derived 5-tuple paths nicely for Screenshot #1 (1280x800).
	scrollAreaDown(t, tt, "plugin-review-scroll", -180)
	assertElementFitsWithinViewport(t, tt, "plugin-review-dialog", 1280, 800)
	assertElementFitsWithinViewport(t, tt, "plugin-review-footer", 1280, 800)
	if scratchDir != "" {
		savePNG(t, filepath.Join(scratchDir, "github-source-catalog-review-1280x800.png"), tt.Image())
	}

	// 5. Explicitly authorize and install.
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	installed, err := svc.ListPlugins(ctx, nil)
	if err != nil || len(installed) != 1 || installed[0].PluginID != "postperch.github-source" {
		t.Fatalf("expected 1 installed postperch.github-source instance, got %+v (err=%v)", installed, err)
	}
	inst := installed[0]

	// 6. Trigger sync through mock GitHub BaseTransport (real embedded github-source.ts).
	sum, err := svc.SyncPluginNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncPluginNow(postperch.github-source): %v", err)
	}
	if sum.Committed != 3 {
		t.Fatalf("expected 3 synced messages (Issue + PR + Release), got %d", sum.Committed)
	}
	if sum.NextDelay != 3600*time.Second {
		t.Fatalf("expected default poll_interval_seconds 3600s, got %v", sum.NextDelay)
	}

	// Verify stored messages have zero PostPerch triage label pollution & valid safe URLs.
	listOut, err := svc.ListMessages(ctx, domain.MessageListInput{})
	if err != nil || len(listOut.Messages) != 3 {
		t.Fatalf("ListMessages expected 3 synced messages, got %d (err=%v)", len(listOut.Messages), err)
	}
	var issueMsg domain.Message
	var foundIssue, foundPR, foundRelease bool
	for _, m := range listOut.Messages {
		if len(m.Labels) != 0 {
			t.Fatalf("synced GitHub message %s polluted PostPerch triage labels: %v", m.ExternalID, m.Labels)
		}
		switch m.Kind {
		case "github.issue":
			issueMsg = m
			foundIssue = true
		case "github.pull_request":
			foundPR = true
		case "github.release":
			foundRelease = true
		}
	}
	if !foundIssue || !foundPR || !foundRelease {
		t.Fatalf("expected issue, PR, and release in inbox; got issue=%v pr=%v release=%v", foundIssue, foundPR, foundRelease)
	}

	// 7. Switch to Inbox ("nav-待分拣") and open the synced GitHub Issue detail!
	if err := tt.Click("nav-待分拣"); err != nil {
		t.Fatalf("click nav-待分拣: %v", err)
	}
	waitForInboxIdle(t, tt, nil)
	if err := tt.Click("msg-row-" + issueMsg.ID); err != nil {
		t.Fatalf("click synced GitHub issue row msg-row-%s: %v", issueMsg.ID, err)
	}
	waitForInboxIdle(t, tt, nil)

	detailTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"LoTwT/PostPerch#128 [Issue/open] 官方 GitHub 公开仓插件支持三流增量同步",
		"Markdown（纯文本安全视图）",
		"打开原文",
		"https://github.com/LoTwT/PostPerch/issues/128",
		"仓库: LoTwT/PostPerch（公开）",
		"GitHub 原仓标签: enhancement, desktop",
		"严格仅限公开仓库，每轮执行元数据预检",
	} {
		if !strings.Contains(detailTexts, want) {
			t.Fatalf("inbox detail pane missing %q;\ntexts:\n%s", want, detailTexts)
		}
	}

	// Capture Screenshot #2 (1280x800): Inbox reading synced GitHub Issue detail.
	if scratchDir != "" {
		savePNG(t, filepath.Join(scratchDir, "github-source-inbox-detail-1280x800.png"), tt.Image())
	}

	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)
}
