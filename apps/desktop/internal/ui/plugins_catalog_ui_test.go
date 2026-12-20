package ui

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
	mygoui "github.com/egoist/mygo/ui"
)

const mockGitHubOfficialV1 = `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.mock-github-source",
  "name": "GitHub 公开仓库来源（模拟目录）",
  "version": "1.0.0",
  "role": "source",
  "entry": "mock-github-source.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "hosts": ["api.github.com"]
    },
    "secrets": ["github_pat"],
    "auth_bindings": [
      {
        "secret_ref": "github_pat",
        "repo_config_key": "repos",
        "repo_streams": ["issues", "pulls"],
        "optional": true,
        "require_public_only": true,
        "scheme": "https",
        "host": "api.github.com",
        "methods": ["GET"],
        "disallow_query_on_exact": true,
        "allowed_query_params": ["state", "sort", "direction", "per_page", "since", "page"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  },
  "limits": {
    "run_timeout_ms": 30000,
    "max_response_bytes": 5242880
  },
  "config_schema": {
    "type": "object",
    "required": ["repos", "poll_interval_seconds"],
    "properties": {
      "repos": {
        "type": "array",
        "title": "公开仓库列表（owner/repo）",
        "description": "每行填写一个公开 GitHub 仓库，最多 20 个",
        "minItems": 1,
        "maxItems": 20,
        "items": { "type": "string" }
      },
      "poll_interval_seconds": {
        "type": "integer",
        "title": "轮询间隔（秒）",
        "description": "取值范围 60..86400 秒",
        "default": 300,
        "minimum": 60,
        "maximum": 86400
      }
    }
  }
}
*/
export async function sync() { return { committed: 0, next_delay_ms: 300000 }; }
export async function testConnection() { return { ok: true, message: "mock v1 ok" }; }
`

const mockGitHubOfficialV2 = `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.mock-github-source",
  "name": "GitHub 公开仓库来源（模拟目录）",
  "version": "1.1.0",
  "role": "source",
  "entry": "mock-github-source.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "hosts": ["api.github.com"]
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
        "allowed_query_params": ["state", "sort", "direction", "per_page", "since", "page"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  },
  "limits": {
    "run_timeout_ms": 45000,
    "max_response_bytes": 8388608
  },
  "config_schema": {
    "type": "object",
    "required": ["repos", "poll_interval_seconds"],
    "properties": {
      "repos": {
        "type": "array",
        "title": "公开仓库列表（owner/repo）",
        "description": "每行填写一个公开 GitHub 仓库，最多 20 个",
        "minItems": 1,
        "maxItems": 20,
        "items": { "type": "string" }
      },
      "poll_interval_seconds": {
        "type": "integer",
        "title": "轮询间隔（秒）",
        "description": "取值范围 60..86400 秒",
        "default": 300,
        "minimum": 60,
        "maximum": 86400
      }
    }
  }
}
*/
export async function sync() { return { committed: 0, next_delay_ms: 300000 }; }
export async function testConnection() { return { ok: true, message: "mock v2 ok" }; }
`

func newCatalogUITestAppService(
	t *testing.T,
	dataDir string,
	keychain *stubKeychain,
	cat *official.Catalog,
) *application.AppService {
	t.Helper()
	if keychain == nil {
		keychain = &stubKeychain{}
	}
	svc, err := application.NewAppService(
		context.Background(),
		application.Options{
			BuildInfo: &buildinfo.Info{
				ProductVersion: "0.0.1-dev.0",
				ShortVersion:   "0.0.1",
				CommitSHA:      "test-sha",
				Injected:       true,
			},
			Paths:          application.PathOptions{DataDir: dataDir},
			SecretsOptions: secrets.Options{Keychain: keychain},
			Power:          application.NoopPowerController{},
			Autostart:      &controllableAutostart{},
		},
		application.WithOfficialCatalog(cat),
	)
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	t.Cleanup(func() {
		_ = svc.Close()
	})
	return svc
}

func TestManualSyncTimeoutExceedsHostCeilingF2(t *testing.T) {
	if manualSyncTimeout != 65*time.Second {
		t.Fatalf("manualSyncTimeout = %v, want 65s", manualSyncTimeout)
	}
	if manualSyncTimeout <= plugins.MaxRunTimeout {
		t.Fatalf("manualSyncTimeout (%v) must exceed host MaxRunTimeout (%v)", manualSyncTimeout, plugins.MaxRunTimeout)
	}
}

func TestSchemaBoundsTrimSpaceAndDerivedFingerprintNoCollision(t *testing.T) {
	rawSchema := json.RawMessage(`{
		"type": "object",
		"required": ["repos", "interval"],
		"properties": {
			"repos": {
				"type": "array",
				"title": "仓库列表",
				"minItems": 1,
				"maxItems": 2,
				"items": { "type": "string" }
			},
			"interval": {
				"type": "integer",
				"title": "轮询间隔",
				"minimum": 60,
				"maximum": 3600
			},
			"ratio": {
				"type": "number",
				"title": "比例",
				"minimum": 0.5,
				"maximum": 2.5
			}
		}
	}`)

	specs := parseConfigSchema(rawSchema, nil)
	if len(specs) != 3 {
		t.Fatalf("expected 3 specs, got %d", len(specs))
	}

	// TrimSpace & blank lines skipped for string_array; valid bounds pass.
	cfg, err := parseDraftToConfigMap(specs, map[string]string{
		"repos":    "  LoTwT/PostPerch  \n\n   \n\tMoeForge/moejs \r\n",
		"interval": "300",
		"ratio":    "1.25",
	}, nil, nil)
	if err != nil {
		t.Fatalf("expected valid config, got err: %v", err)
	}
	repos, ok := cfg["repos"].([]string)
	if !ok || len(repos) != 2 || repos[0] != "LoTwT/PostPerch" || repos[1] != "MoeForge/moejs" {
		t.Fatalf("unexpected trimmed repos: %#v", cfg["repos"])
	}

	// Below minimum rejected.
	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"repos":    "a/b",
		"interval": "30",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "不能小于 60") {
		t.Fatalf("expected minimum error, got %v", err)
	}

	// Above maximum rejected.
	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"repos":    "a/b",
		"interval": "4000",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "不能大于 3600") {
		t.Fatalf("expected maximum error, got %v", err)
	}

	// Number minimum/maximum rejected.
	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"repos":    "a/b",
		"interval": "120",
		"ratio":    "3.0",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "不能大于 2.5") {
		t.Fatalf("expected number maximum error, got %v", err)
	}

	// Below minItems (blank lines only) rejected.
	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"repos":    "   \n\t\n",
		"interval": "120",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "至少需要填写 1 项") {
		t.Fatalf("expected minItems error, got %v", err)
	}

	// Above maxItems rejected.
	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"repos":    "a/1\na/2\na/3",
		"interval": "120",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "最多允许填写 2 项") {
		t.Fatalf("expected maxItems error, got %v", err)
	}

	// Verify RepoConfigKey/RepoStreams/Optional/RequirePublicOnly formatting & Fingerprint collision safety.
	mV1, err := plugins.ParseEmbeddedManifest([]byte(mockGitHubOfficialV1))
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest v1: %v", err)
	}
	mV2, err := plugins.ParseEmbeddedManifest([]byte(mockGitHubOfficialV2))
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest v2: %v", err)
	}

	detailV1 := formatAuthBindingDetail(mV1.Permissions.AuthBindings[0])
	for _, want := range []string{"github_pat（可选", "仓库配置派生：repos", "仓库流白名单=issues, pulls", "仅限公开仓库"} {
		if !strings.Contains(detailV1, want) {
			t.Errorf("formatAuthBindingDetail missing %q in %q", want, detailV1)
		}
	}

	approvalV1, err := plugins.NewApprovalRecord(mV1, []byte(mockGitHubOfficialV1), map[string]any{
		"repos":                 []string{"lotwt/postperch"},
		"poll_interval_seconds": 300,
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord v1: %v", err)
	}

	// Same repo list, but v2 adds "releases" stream -> MUST detect diff & produce non-empty fingerprint!
	diffStreamExpanded, err := computeDerivedTargetsDiff(mV2, approvalV1, map[string]any{
		"repos":                 []string{"lotwt/postperch"},
		"poll_interval_seconds": 300,
	})
	if err != nil {
		t.Fatalf("computeDerivedTargetsDiff v2 streams: %v", err)
	}
	if !diffStreamExpanded.NeedsApproval {
		t.Fatalf("expected NeedsApproval=true when repo_streams expands to include releases")
	}
	if len(diffStreamExpanded.NewAuthEndpoints) != 1 || !strings.Contains(diffStreamExpanded.NewAuthEndpoints[0], "/repos/lotwt/postperch/releases") {
		t.Fatalf("expected NewAuthEndpoints to include /repos/lotwt/postperch/releases, got %v", diffStreamExpanded.NewAuthEndpoints)
	}

	// Compare fingerprint when adding a second repo vs stream expansion only -> MUST NOT collide.
	diffTwoRepos, err := computeDerivedTargetsDiff(mV1, approvalV1, map[string]any{
		"repos":                 []string{"lotwt/postperch", "moeforge/moejs"},
		"poll_interval_seconds": 300,
	})
	if err != nil {
		t.Fatalf("computeDerivedTargetsDiff two repos: %v", err)
	}
	if diffStreamExpanded.Fingerprint() == diffTwoRepos.Fingerprint() {
		t.Fatalf("fingerprints collided across different derived bindings: %q", diffStreamExpanded.Fingerprint())
	}

	// Non-default runtime limits formatting.
	limits := formatNonDefaultRuntimeLimits(mV1.Limits)
	if len(limits) != 2 {
		t.Fatalf("expected 2 non-default limits (30s, 5 MiB), got %+v", limits)
	}
}

func TestOptionalStringArrayMinMaxItemsSemanticsR4(t *testing.T) {
	rawSchema := json.RawMessage(`{
		"type": "object",
		"required": ["req_list"],
		"properties": {
			"req_list": {
				"type": "array",
				"title": "必填列表",
				"minItems": 1,
				"items": { "type": "string" }
			},
			"opt_list": {
				"type": "array",
				"title": "可选列表",
				"minItems": 2,
				"maxItems": 4,
				"items": { "type": "string" }
			}
		}
	}`)
	specs := parseConfigSchema(rawSchema, nil)

	// 1. Optional string_array left empty (or blank lines only) MUST be allowed and omitted.
	for _, blank := range []string{"", "   \n\t\r\n  "} {
		cfg, err := parseDraftToConfigMap(specs, map[string]string{
			"req_list": "item-1",
			"opt_list": blank,
		}, nil, nil)
		if err != nil {
			t.Fatalf("optional string_array with %q must pass, got err: %v", blank, err)
		}
		if _, exists := cfg["opt_list"]; exists {
			t.Fatalf("optional empty string_array should be omitted from config map, got %#v", cfg["opt_list"])
		}
	}

	// 2. Clearing a previously populated optional string_array back to empty MUST pass and delete the key.
	cfgCleared, err := parseDraftToConfigMap(specs, map[string]string{
		"req_list": "item-1",
		"opt_list": "  \n ",
	}, nil, map[string]any{
		"req_list": []string{"item-1"},
		"opt_list": []string{"old-a", "old-b"},
	})
	if err != nil {
		t.Fatalf("clearing optional string_array must pass, got err: %v", err)
	}
	if _, exists := cfgCleared["opt_list"]; exists {
		t.Fatalf("cleared optional string_array must delete key from base config, got %#v", cfgCleared["opt_list"])
	}

	// 3. Optional string_array with non-empty input below minItems (1 < 2) MUST error.
	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"req_list": "item-1",
		"opt_list": "only-one",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "至少需要填写 2 项") {
		t.Fatalf("expected minItems=2 error for non-empty optional array with 1 item, got %v", err)
	}

	// 4. Optional string_array exceeding maxItems (5 > 4) MUST error.
	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"req_list": "item-1",
		"opt_list": "a\nb\nc\nd\ne",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "最多允许填写 4 项") {
		t.Fatalf("expected maxItems=4 error for optional array with 5 items, got %v", err)
	}

	// 5. Required string_array left empty MUST error.
	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"req_list": "  \n  ",
		"opt_list": "",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "至少需要填写 1 项") {
		t.Fatalf("expected minItems=1 error for required empty array, got %v", err)
	}
}

func TestOfficialCatalogUIImportLiveDerivedPreviewAndUpgradeFlow(t *testing.T) {
	ctx := context.Background()
	scratchDir := strings.TrimSpace(os.Getenv("POSTPERCH_RENDER_SCRATCH_DIR"))

	// 1. Verify an explicit empty catalog displays honest empty notice, and production default
	//    exposes official github-source with zero preinstalled plugins on fresh startup.
	emptyCat, err := official.NewCatalog()
	if err != nil {
		t.Fatalf("NewCatalog empty: %v", err)
	}
	emptySvc := newCatalogUITestAppService(t, t.TempDir(), nil, emptyCat)
	defer func() { _ = emptySvc.Close() }()
	ttEmpty := mygoui.NewTester(NewMainView(emptySvc), 1280, 800)
	if err := ttEmpty.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理 on empty svc: %v", err)
	}
	ttEmpty.Frame()
	if !ttEmpty.HasText("官方插件目录") || !ttEmpty.HasText("当前版本官方插件目录暂无可导入条目") {
		t.Fatalf("expected honest empty official catalog notice, got texts: %v", ttEmpty.Texts())
	}
	assertNoForbiddenInternalCopy(t, ttEmpty)
	assertReactiveHygiene(t, ttEmpty)

	defaultProdSvc := newCatalogUITestAppService(t, t.TempDir(), nil, nil)
	if installed, err := defaultProdSvc.ListPlugins(ctx, nil); err != nil || len(installed) != 0 {
		t.Fatalf("production default fresh startup must have 0 preinstalled plugins, got %d (err=%v)", len(installed), err)
	}
	_ = defaultProdSvc.Close()

	// 2. Build mock official catalog v1 and v2 sharing one DataDir & Keychain.
	dataDir := t.TempDir()
	keychain := &stubKeychain{}

	catV1, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "只读公开 GitHub 仓库 Issues 与 Pull Requests 增量同步（可选 PAT，仅限公开仓）。",
		EntryFilename: "mock-github-source.ts",
		SourceBytes:   []byte(mockGitHubOfficialV1),
	})
	if err != nil {
		t.Fatalf("catV1: %v", err)
	}
	catV2, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "新增 GitHub Releases 流支持并提升响应体与运行超时预算。",
		EntryFilename: "mock-github-source.ts",
		SourceBytes:   []byte(mockGitHubOfficialV2),
	})
	if err != nil {
		t.Fatalf("catV2: %v", err)
	}
	itemV1, _ := catV1.Get("postperch.mock-github-source")
	itemV2, _ := catV2.Get("postperch.mock-github-source")

	svcV1 := newCatalogUITestAppService(t, dataDir, keychain, catV1)
	tt1 := mygoui.NewTester(NewMainView(svcV1), 1280, 800)
	if err := tt1.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt1.Frame()

	// Official catalog card is rendered with version, role, summary, and "审查并导入".
	if !tt1.HasText("官方插件目录") || !tt1.HasText("GitHub 公开仓库来源（模拟目录）") || !tt1.HasText("审查并导入") {
		t.Fatalf("expected official catalog entry in plugins view, got texts: %v", tt1.Texts())
	}

	// Click "审查并导入" -> materializes v1 and opens zero-privilege static review modal.
	if err := tt1.Click("official-catalog-import-postperch.mock-github-source"); err != nil {
		t.Fatalf("click official-catalog-import: %v", err)
	}
	tt1.Frame()

	// Verify non-default runtime budget (30s, 5 MiB) is prominently displayed.
	allTexts := strings.Join(tt1.Texts(), "\n")
	for _, want := range []string{"非默认运行预算", "30 秒（默认 15 秒）", "5 MiB（默认 4 MiB）", "实时解析的具体派生目标与凭据路径"} {
		if !strings.Contains(allTexts, want) {
			t.Fatalf("install review modal missing %q; texts:\n%s", want, allTexts)
		}
	}

	// Scroll to repos input and type two public repos with extra whitespace & blank lines -> live 5-tuple preview updates!
	scrollAreaDown(t, tt1, "plugin-review-scroll", 420)
	if err := tt1.Focus("review-cfg-repos"); err != nil {
		t.Fatalf("focus review-cfg-repos: %v", err)
	}
	tt1.Type("  LoTwT/PostPerch  \n\n  MoeForge/moejs  ")
	tt1.Frame()

	liveTexts := strings.Join(tt1.Texts(), "\n")
	for _, want := range []string{
		"/repos/lotwt/postperch",
		"/repos/lotwt/postperch/issues",
		"/repos/lotwt/postperch/pulls",
		"/repos/moeforge/moejs",
		"仅限公开仓库",
	} {
		if !strings.Contains(liveTexts, want) {
			t.Fatalf("live install derived preview missing %q; texts:\n%s", want, liveTexts)
		}
	}

	// Scroll back up slightly so both non-default limits AND live resolved /repos/<o>/<r> 5-tuples are cleanly framed for screenshot #1.
	scrollAreaDown(t, tt1, "plugin-review-scroll", -220)
	assertElementFitsWithinViewport(t, tt1, "plugin-review-dialog", 1280, 800)
	assertElementFitsWithinViewport(t, tt1, "plugin-review-footer", 1280, 800)
	if scratchDir != "" {
		savePNG(t, filepath.Join(scratchDir, "catalog-install-preview-1280x800.png"), tt1.Image())
	}

	// Test JSON Schema minimum validation in modal (poll_interval_seconds = 10 < 60 -> rejected).
	scrollAreaDown(t, tt1, "plugin-review-scroll", 480)
	if err := tt1.Focus("review-cfg-poll_interval_seconds"); err != nil {
		t.Fatalf("focus poll_interval_seconds: %v", err)
	}
	tt1.Key(mygoui.Cmd, mygoui.KeyA)
	tt1.Type("10")
	tt1.Frame()
	if err := tt1.Click("确认授权并安装"); err != nil {
		t.Fatalf("click confirm with invalid minimum: %v", err)
	}
	tt1.Frame()
	if !tt1.HasText("不能小于 60") {
		t.Fatalf("expected minimum validation error banner, got texts: %v", tt1.Texts())
	}

	// Fix poll_interval_seconds to valid 300 and set an optional write-only PAT, then install.
	if err := tt1.Focus("review-cfg-poll_interval_seconds"); err != nil {
		t.Fatalf("refocus poll_interval_seconds: %v", err)
	}
	tt1.Key(mygoui.Cmd, mygoui.KeyA)
	tt1.Type("300")
	scrollAreaDown(t, tt1, "plugin-review-scroll", 240)
	secretPAT := randomTestSecret(t, "ghp_catalog_test")
	if err := tt1.Focus("review-secret-github_pat"); err != nil {
		t.Fatalf("focus review-secret-github_pat: %v", err)
	}
	tt1.Type(secretPAT)
	tt1.Frame()

	if err := tt1.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	waitForInboxIdle(t, tt1, nil)

	listV1, err := svcV1.ListPlugins(ctx, nil)
	if err != nil || len(listV1) != 1 {
		t.Fatalf("expected 1 installed plugin after official catalog install, got %d (err=%v)", len(listV1), err)
	}
	instV1 := listV1[0]
	if instV1.ApprovedSHA256 != itemV1.ArtifactSHA256 {
		t.Fatalf("installed sha256 = %s, want %s", instV1.ApprovedSHA256, itemV1.ArtifactSHA256)
	}
	v1VersionDir := filepath.Dir(instV1.ArtifactPath)

	// Verify trimmed string_array persisted cleanly.
	cfgV1 := decodePluginConfigMap(instV1.ConfigJSON)
	reposRaw, ok := cfgV1["repos"].([]any)
	if !ok || len(reposRaw) != 2 || reposRaw[0] != "LoTwT/PostPerch" || reposRaw[1] != "MoeForge/moejs" {
		t.Fatalf("persisted repos not trimmed properly: %#v", cfgV1["repos"])
	}

	// R3: Instance detail summary MUST display non-default runtime limits for installed v1.
	detailV1Texts := strings.Join(tt1.Texts(), "\n")
	for _, want := range []string{"非默认运行预算", "30 秒（默认 15 秒）", "5 MiB（默认 4 MiB）"} {
		if !strings.Contains(detailV1Texts, want) {
			t.Fatalf("installed v1 instance detail missing non-default budget %q; texts:\n%s", want, detailV1Texts)
		}
	}

	// Pause the instance before upgrading to verify paused state is preserved across upgrade.
	if _, err := svcV1.SetPluginPaused(ctx, instV1.InstanceID, true); err != nil {
		t.Fatalf("SetPluginPaused: %v", err)
	}
	assertNoForbiddenInternalCopy(t, tt1, secretPAT)
	assertReactiveHygiene(t, tt1)
	if err := svcV1.Close(); err != nil {
		t.Fatalf("svcV1.Close: %v", err)
	}

	// 3. Reopen same DataDir with catalog v2 at narrow 900x600 viewport -> upgrade banner + diff modal!
	svcV2 := newCatalogUITestAppService(t, dataDir, keychain, catV2)
	defer func() { _ = svcV2.Close() }()

	tt2 := mygoui.NewTester(NewMainView(svcV2), 900, 600)
	if err := tt2.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理 in v2: %v", err)
	}
	tt2.Frame()

	if !tt2.HasText("官方目录有更新版本") || !tt2.HasText("审阅升级") {
		t.Fatalf("expected official upgrade banner and button in v2 view, got texts: %v", tt2.Texts())
	}

	if err := tt2.Click("plugin-official-upgrade-btn"); err != nil {
		t.Fatalf("click plugin-official-upgrade-btn: %v", err)
	}
	tt2.Frame()

	upgradeTexts := strings.Join(tt2.Texts(), "\n")
	for _, want := range []string{
		"审阅官方插件升级与权限差异",
		"v1.0.0 → v1.1.0",
		"releases",
		"单次运行超时预算变更：30 秒 → 45 秒",
		"单次响应体上限变更：5 MiB → 8 MiB",
		"确认升级并授权",
	} {
		if !strings.Contains(upgradeTexts, want) {
			t.Fatalf("upgrade diff modal missing %q; texts:\n%s", want, upgradeTexts)
		}
	}

	// Verify narrow 900x600 viewport fit and capture screenshot #2.
	assertElementFitsWithinViewport(t, tt2, "plugin-review-dialog", 900, 600)
	assertElementFitsWithinViewport(t, tt2, "plugin-review-footer", 900, 600)
	if scratchDir != "" {
		savePNG(t, filepath.Join(scratchDir, "catalog-upgrade-diff-900x600.png"), tt2.Image())
	}

	// Confirm atomic upgrade.
	if err := tt2.Click("确认升级并授权"); err != nil {
		t.Fatalf("click 确认升级并授权: %v", err)
	}
	waitForInboxIdle(t, tt2, nil)

	upgradedInst, err := svcV2.GetPlugin(ctx, instV1.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin after upgrade: %v", err)
	}
	if upgradedInst.ApprovedSHA256 != itemV2.ArtifactSHA256 {
		t.Fatalf("upgraded sha256 = %s, want %s", upgradedInst.ApprovedSHA256, itemV2.ArtifactSHA256)
	}
	if !strings.Contains(upgradedInst.ArtifactPath, itemV2.ArtifactSHA256) {
		t.Fatalf("upgraded ArtifactPath %q does not point to v2 sha %s", upgradedInst.ArtifactPath, itemV2.ArtifactSHA256)
	}
	if !upgradedInst.Paused || !upgradedInst.Enabled {
		t.Fatalf("upgrade must preserve paused=true enabled=true, got paused=%v enabled=%v", upgradedInst.Paused, upgradedInst.Enabled)
	}
	if string(upgradedInst.ConfigJSON) != string(instV1.ConfigJSON) {
		t.Fatalf("upgrade must preserve config_json: got %s want %s", upgradedInst.ConfigJSON, instV1.ConfigJSON)
	}
	secPresence, err := svcV2.PluginSecretStatus(ctx, upgradedInst.InstanceID)
	if err != nil || !secPresence["github_pat"] {
		t.Fatalf("upgrade must preserve stored PAT secret, status=%v err=%v", secPresence, err)
	}
	if tt2.HasText("官方目录有更新版本") {
		t.Fatalf("upgrade banner should disappear after upgrading to latest catalog version")
	}

	// R3: Instance detail summary MUST refresh to v2 non-default runtime limits (45s, 8 MiB).
	detailV2Texts := strings.Join(tt2.Texts(), "\n")
	for _, want := range []string{"非默认运行预算", "45 秒（默认 15 秒）", "8 MiB（默认 4 MiB）"} {
		if !strings.Contains(detailV2Texts, want) {
			t.Fatalf("upgraded v2 instance detail missing updated budget %q; texts:\n%s", want, detailV2Texts)
		}
	}
	for _, stale := range []string{"30 秒（默认 15 秒）", "5 MiB（默认 4 MiB）"} {
		if strings.Contains(detailV2Texts, stale) {
			t.Fatalf("upgraded v2 instance detail still shows stale v1 budget %q; texts:\n%s", stale, detailV2Texts)
		}
	}

	// GC must have reclaimed obsolete unreferenced v1 version directory.
	if _, err := os.Stat(v1VersionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected obsolete v1 dir %q reclaimed by GC after upgrade, stat err=%v", v1VersionDir, err)
	}

	assertNoForbiddenInternalCopy(t, tt2, secretPAT)
	assertReactiveHygiene(t, tt2)
}
