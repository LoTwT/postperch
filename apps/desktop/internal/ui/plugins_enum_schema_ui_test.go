package ui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
	mygoui "github.com/egoist/mygo/ui"
)

const legacyGitHubSourceV100Stub = `/* @postperch-manifest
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
        "allowed_query_params": ["state", "sort", "direction", "per_page", "since", "page", "after", "before", "cursor"],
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
    "required": ["repos"],
    "properties": {
      "repos": {
        "x-order": 1,
        "type": "array",
        "title": "公开仓库列表（owner/repo）",
        "minItems": 1,
        "maxItems": 20,
        "items": { "type": "string" }
      },
      "include_issues": {
        "x-order": 2,
        "type": "boolean",
        "title": "同步 Issues",
        "default": true
      },
      "include_pull_requests": {
        "x-order": 3,
        "type": "boolean",
        "title": "同步 Pull Requests",
        "default": true
      },
      "include_releases": {
        "x-order": 4,
        "type": "boolean",
        "title": "同步 Releases",
        "default": true
      },
      "include_prereleases": {
        "x-order": 5,
        "type": "boolean",
        "title": "包含预发布版本（Prerelease）",
        "default": false
      },
      "initial_lookback_hours": {
        "x-order": 6,
        "type": "integer",
        "title": "首次同步回看窗口（小时）",
        "default": 24,
        "minimum": 1,
        "maximum": 168
      },
      "poll_interval_seconds": {
        "x-order": 7,
        "type": "integer",
        "title": "轮询间隔（秒）",
        "default": 300,
        "minimum": 60,
        "maximum": 86400
      },
      "max_content_bytes": {
        "x-order": 8,
        "type": "integer",
        "title": "正文最大字节数（UTF-8）",
        "default": 16384,
        "minimum": 1024,
        "maximum": 65536
      }
    }
  }
}
*/
export async function sync() { return { committed: 0, next_delay_ms: 300000 }; }
export async function testConnection() { return { ok: true, message: "v1.0.0 stub ok" }; }
`

func TestPluginSchemaEnumLabelsInvalidValueAndMalformedXOrderTolerance(t *testing.T) {
	t.Parallel()

	// 1. Malformed x-order (string, float, object) and malformed x-enum-labels MUST NOT break form parsing.
	rawSchema := json.RawMessage(`{
		"type": "object",
		"required": ["mode"],
		"properties": {
			"mode": {
				"x-order": 1,
				"type": "string",
				"title": "状态范围",
				"enum": ["open", "all"],
				"x-enum-labels": {
					"open": "仅开放 (open)",
					"all": "全部状态 (all)"
				},
				"default": "open"
			},
			"partial_labels": {
				"x-order": "not-an-int",
				"type": "string",
				"title": "部分标签枚举",
				"enum": ["notify", "ignore"],
				"x-enum-labels": {
					"notify": "推送通知",
					"ignore": 12345
				},
				"default": "notify"
			},
			"bad_labels_type": {
				"x-order": 2.5,
				"type": "string",
				"title": "无标签回落枚举",
				"enum": ["fast", "safe"],
				"x-enum-labels": "invalid-not-object",
				"default": "safe"
			},
			"ordered_second": {
				"x-order": 2,
				"type": "string",
				"title": "明确第二项"
			}
		}
	}`)

	specs := parseConfigSchema(rawSchema, nil)
	if len(specs) != 4 {
		t.Fatalf("malformed x-order/x-enum-labels dropped fields: got %d specs, want 4", len(specs))
	}

	gotOrder := []string{specs[0].Key, specs[1].Key, specs[2].Key, specs[3].Key}
	wantOrder := []string{"mode", "ordered_second", "bad_labels_type", "partial_labels"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("schema field order with malformed x-order = %v, want %v", gotOrder, wantOrder)
	}

	byKey := make(map[string]configFieldSpec, len(specs))
	for _, sp := range specs {
		byKey[sp.Key] = sp
	}

	if byKey["mode"].Type != configFieldEnum || byKey["mode"].EnumOptionLabel("open") != "仅开放 (open)" || byKey["mode"].EnumOptionLabel("all") != "全部状态 (all)" {
		t.Fatalf("unexpected mode enum spec: %+v", byKey["mode"])
	}
	if byKey["partial_labels"].EnumOptionLabel("notify") != "推送通知" || byKey["partial_labels"].EnumOptionLabel("ignore") != "ignore" {
		t.Fatalf("partial x-enum-labels should keep valid strings and fallback invalid entries, got %+v", byKey["partial_labels"].EnumLabels)
	}
	if byKey["bad_labels_type"].EnumOptionLabel("fast") != "fast" || byKey["bad_labels_type"].EnumOptionLabel("safe") != "safe" {
		t.Fatalf("non-object x-enum-labels should fallback to raw enum values, got %+v", byKey["bad_labels_type"].EnumLabels)
	}

	// 2. Missing enum value backfills from schema default; invalid enum value is strictly rejected.
	cfgDefaulted, err := parseDraftToConfigMap(specs, map[string]string{
		"mode":            "",
		"partial_labels":  "",
		"bad_labels_type": "",
	}, nil, nil)
	if err != nil {
		t.Fatalf("expected missing enum values to backfill defaults, got err: %v", err)
	}
	if cfgDefaulted["mode"] != "open" || cfgDefaulted["partial_labels"] != "notify" || cfgDefaulted["bad_labels_type"] != "safe" {
		t.Fatalf("unexpected backfilled enum defaults: %+v", cfgDefaulted)
	}

	if _, err := parseDraftToConfigMap(specs, map[string]string{
		"mode": "closed_invalid",
	}, nil, nil); err == nil || !strings.Contains(err.Error(), "不在允许枚举范围内") {
		t.Fatalf("expected invalid enum value rejection, got %v", err)
	}

	// 3. Loading a v1.0.0 legacy config against official github-source v1.1.0 schema auto-fills all new defaults.
	item, ok := official.OfficialCatalog().Get("postperch.github-source")
	if !ok {
		t.Fatalf("postperch.github-source missing from OfficialCatalog")
	}
	v110Specs := parseConfigSchemaForManifest(&item.Manifest)
	legacyV100Cfg := map[string]any{
		"repos":                  []any{"LoTwT/PostPerch"},
		"include_issues":         true,
		"include_pull_requests":  true,
		"include_releases":       true,
		"include_prereleases":    false,
		"initial_lookback_hours": float64(48),
		"poll_interval_seconds":  float64(600),
		"max_content_bytes":      float64(8192),
	}
	strVals, boolVals := configValuesToDraft(v110Specs, legacyV100Cfg)
	if strVals["issue_state"] != "open" || strVals["pr_state"] != "open" || strVals["tracked_close_action"] != "notify" {
		t.Fatalf("v1.0.0->v1.1.0 enum defaults mismatch: issue_state=%q pr_state=%q tracked_close_action=%q",
			strVals["issue_state"], strVals["pr_state"], strVals["tracked_close_action"])
	}
	if boolVals["include_draft_prs"] != false || boolVals["notify_on_metadata_changes"] != false || boolVals["ignore_bots"] != true {
		t.Fatalf("v1.0.0->v1.1.0 bool defaults mismatch: draft=%v meta=%v bots=%v",
			boolVals["include_draft_prs"], boolVals["notify_on_metadata_changes"], boolVals["ignore_bots"])
	}
	if strVals["max_initial_items_per_stream"] != "20" || strVals["include_labels"] != "" || strVals["exclude_labels"] != "" {
		t.Fatalf("v1.0.0->v1.1.0 remaining defaults mismatch: max_init=%q inc=%q exc=%q",
			strVals["max_initial_items_per_stream"], strVals["include_labels"], strVals["exclude_labels"])
	}
	// Preserved v1.0.0 custom values stay intact.
	if strVals["initial_lookback_hours"] != "48" || strVals["poll_interval_seconds"] != "600" || strVals["max_content_bytes"] != "8192" {
		t.Fatalf("v1.0.0 custom values not preserved: lookback=%q poll=%q maxbytes=%q",
			strVals["initial_lookback_hours"], strVals["poll_interval_seconds"], strVals["max_content_bytes"])
	}
}

func TestPluginEnumSegmentedSelectorInstallDetailUpgradeAndViewportFit(t *testing.T) {
	ctx := context.Background()
	scratchDir := strings.TrimSpace(os.Getenv("POSTPERCH_RENDER_SCRATCH_DIR"))

	// --- Part 1: Fresh install review modal & instance detail config editor on real v1.1.0 (1280x800 + 900x600) ---
	dataDir := t.TempDir()
	svc := newCatalogUITestAppService(t, dataDir, nil, nil)

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()

	if err := tt.Click("official-catalog-import-postperch.github-source"); err != nil {
		t.Fatalf("click official-catalog-import-postperch.github-source: %v", err)
	}
	tt.Frame()

	// Enter a repo and scroll the install review modal so enum segmented selectors & presets are clearly visible.
	scrollAreaDown(t, tt, "plugin-review-scroll", 460)
	if err := tt.Focus("review-cfg-repos"); err != nil {
		t.Fatalf("focus review-cfg-repos: %v", err)
	}
	tt.Type("LoTwT/PostPerch")
	tt.Frame()

	scrollAreaDown(t, tt, "plugin-review-scroll", 160)
	assertElementFitsWithinViewport(t, tt, "plugin-review-dialog", 1280, 800)
	assertElementFitsWithinViewport(t, tt, "plugin-review-footer", 1280, 800)
	assertElementFitsWithinViewport(t, tt, "review-cfg-issue_state", 1280, 800)
	assertElementFitsWithinViewport(t, tt, "review-cfg-pr_state", 1280, 800)

	// Screenshot 1 (1280x800): GitHub source v1.1.0 first-install static review & config modal with enum selectors.
	if scratchDir != "" {
		savePNG(t, filepath.Join(scratchDir, "github-source-v1.1-install-modal-1280x800.png"), tt.Image())
	}

	// Click enum segmented buttons inside the install modal to verify interactive draft switching.
	if err := tt.Click("review-cfg-issue_state-all"); err != nil {
		t.Fatalf("click review-cfg-issue_state-all: %v", err)
	}
	scrollAreaDown(t, tt, "plugin-review-scroll", 240)
	if err := tt.Click("review-cfg-tracked_close_action-ignore"); err != nil {
		t.Fatalf("click review-cfg-tracked_close_action-ignore: %v", err)
	}
	tt.Frame()

	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	tt.Frame()

	list, err := svc.ListPlugins(ctx, nil)
	if err != nil || len(list) != 1 {
		t.Fatalf("expected 1 installed plugin, got %d (err=%v)", len(list), err)
	}
	cfgInstalled := decodePluginConfigMap(list[0].ConfigJSON)
	if cfgInstalled["issue_state"] != "all" || cfgInstalled["pr_state"] != "open" || cfgInstalled["tracked_close_action"] != "ignore" {
		t.Fatalf("installed enum config mismatch: %+v", cfgInstalled)
	}
	if cfgInstalled["ignore_bots"] != true || cfgInstalled["include_draft_prs"] != false || cfgInstalled["notify_on_metadata_changes"] != false {
		t.Fatalf("installed default bool presets mismatch: %+v", cfgInstalled)
	}

	// Now verify instance detail config editor: switch enum buttons, fill labels, save, and capture Screenshot 2.
	scrollAreaDown(t, tt, "plugin-detail-scroll", 460)
	if err := tt.Click("cfg-field-issue_state-open"); err != nil {
		t.Fatalf("click cfg-field-issue_state-open: %v", err)
	}
	scrollAreaDown(t, tt, "plugin-detail-scroll", 220)
	if err := tt.Click("cfg-field-tracked_close_action-notify"); err != nil {
		t.Fatalf("click cfg-field-tracked_close_action-notify: %v", err)
	}
	scrollAreaDown(t, tt, "plugin-detail-scroll", 180)
	if err := tt.Focus("cfg-field-include_labels"); err != nil {
		t.Fatalf("focus cfg-field-include_labels: %v", err)
	}
	tt.Type("bug\nenhancement")
	if err := tt.Focus("cfg-field-exclude_labels"); err != nil {
		t.Fatalf("focus cfg-field-exclude_labels: %v", err)
	}
	tt.Type("wontfix\nduplicate")
	tt.Frame()

	// Scroll slightly up so filters, segmented selectors, switches, and multi-line label editors are nicely framed.
	scrollAreaDown(t, tt, "plugin-detail-scroll", -220)
	assertElementFitsWithinViewport(t, tt, "cfg-field-tracked_close_action", 1280, 800)
	if scratchDir != "" {
		savePNG(t, filepath.Join(scratchDir, "github-source-v1.1-detail-config-1280x800.png"), tt.Image())
	}

	// Scroll to bottom and save updated configuration.
	scrollAreaDown(t, tt, "plugin-detail-scroll", 700)
	if err := tt.Click("plugin-save-config"); err != nil {
		t.Fatalf("click plugin-save-config: %v", err)
	}
	tt.Frame()

	updatedInst, err := svc.GetPlugin(ctx, list[0].InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin after save: %v", err)
	}
	cfgUpdated := decodePluginConfigMap(updatedInst.ConfigJSON)
	if cfgUpdated["issue_state"] != "open" || cfgUpdated["tracked_close_action"] != "notify" {
		t.Fatalf("updated enum values mismatch: %+v", cfgUpdated)
	}
	incRaw, _ := cfgUpdated["include_labels"].([]any)
	excRaw, _ := cfgUpdated["exclude_labels"].([]any)
	if len(incRaw) != 2 || incRaw[0] != "bug" || incRaw[1] != "enhancement" || len(excRaw) != 2 || excRaw[0] != "wontfix" || excRaw[1] != "duplicate" {
		t.Fatalf("updated labels mismatch: include=%#v exclude=%#v", cfgUpdated["include_labels"], cfgUpdated["exclude_labels"])
	}

	assertNoForbiddenInternalCopy(t, tt)
	assertReactiveHygiene(t, tt)

	// Narrow 900x600 viewport fit check on detail pane & install modal.
	ttNarrow := mygoui.NewTester(NewMainView(svc), 900, 600)
	if err := ttNarrow.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理 at 900x600: %v", err)
	}
	ttNarrow.Frame()
	scrollAreaDown(t, ttNarrow, "plugin-detail-scroll", 460)
	assertElementFitsWithinViewport(t, ttNarrow, "cfg-field-issue_state", 900, 600)
	assertElementFitsWithinViewport(t, ttNarrow, "cfg-field-pr_state", 900, 600)
	assertReactiveHygiene(t, ttNarrow)
	if err := svc.Close(); err != nil {
		t.Fatalf("svc.Close: %v", err)
	}

	// --- Part 2: v1.0.0 -> v1.1.0 official catalog upgrade auto-populates missing v1.1.0 schema defaults in UI ---
	upgradeDir := t.TempDir()
	keychain := &stubKeychain{}
	catV100, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "GitHub 公开仓库来源 v1.0.0",
		EntryFilename: "github-source.ts",
		SourceBytes:   []byte(legacyGitHubSourceV100Stub),
	})
	if err != nil {
		t.Fatalf("NewCatalogFromSources v1.0.0: %v", err)
	}
	svcOld := newCatalogUITestAppService(t, upgradeDir, keychain, catV100)
	ttOld := mygoui.NewTester(NewMainView(svcOld), 1280, 800)
	if err := ttOld.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理 (v1.0.0): %v", err)
	}
	ttOld.Frame()
	if err := ttOld.Click("official-catalog-import-postperch.github-source"); err != nil {
		t.Fatalf("click import v1.0.0: %v", err)
	}
	ttOld.Frame()
	scrollAreaDown(t, ttOld, "plugin-review-scroll", 420)
	if err := ttOld.Focus("review-cfg-repos"); err != nil {
		t.Fatalf("focus review-cfg-repos v1.0.0: %v", err)
	}
	ttOld.Type("LoTwT/PostPerch")
	ttOld.Frame()
	if err := ttOld.Click("确认授权并安装"); err != nil {
		t.Fatalf("confirm install v1.0.0: %v", err)
	}
	ttOld.Frame()
	if err := svcOld.Close(); err != nil {
		t.Fatalf("svcOld.Close: %v", err)
	}

	// Reopen same DataDir with real production OfficialCatalog() (v1.1.0).
	svcNew := newCatalogUITestAppService(t, upgradeDir, keychain, nil)
	defer func() { _ = svcNew.Close() }()
	ttNew := mygoui.NewTester(NewMainView(svcNew), 1280, 800)
	if err := ttNew.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理 (v1.1.0): %v", err)
	}
	ttNew.Frame()
	if !ttNew.HasText("官方目录有更新版本") || !ttNew.HasText("审阅升级") {
		t.Fatalf("expected upgrade banner for v1.0.0 -> v1.1.0, texts: %v", ttNew.Texts())
	}
	if err := ttNew.Click("plugin-official-upgrade-btn"); err != nil {
		t.Fatalf("click plugin-official-upgrade-btn: %v", err)
	}
	ttNew.Frame()
	upgradeModalTexts := strings.Join(ttNew.Texts(), "\n")
	if !strings.Contains(upgradeModalTexts, "v1.0.0 → v1.1.0") {
		t.Fatalf("upgrade modal missing v1.0.0 → v1.1.0, texts:\n%s", upgradeModalTexts)
	}
	if err := ttNew.Click("确认升级并授权"); err != nil {
		t.Fatalf("click 确认升级并授权: %v", err)
	}
	ttNew.Frame()

	// After upgrade, detail form MUST display v1.1.0 enum labels & saving without editing persists schema defaults.
	detailTexts := strings.Join(ttNew.Texts(), "\n")
	for _, want := range []string{"v1.1.0", "仅开放 (open)", "全部状态 (all)", "推送关闭/合并更新", "静默忽略关闭", "忽略机器人账号（Bot）", "首次扫描每流最多条数"} {
		if !strings.Contains(detailTexts, want) {
			t.Fatalf("upgraded v1.1.0 detail form missing %q; texts:\n%s", want, detailTexts)
		}
	}
	scrollAreaDown(t, ttNew, "plugin-detail-scroll", 1200)
	if err := ttNew.Click("plugin-save-config"); err != nil {
		t.Fatalf("click plugin-save-config after v1.0.0->v1.1.0 upgrade: %v", err)
	}
	ttNew.Frame()

	afterList, err := svcNew.ListPlugins(ctx, nil)
	if err != nil || len(afterList) != 1 {
		t.Fatalf("ListPlugins after upgrade save: len=%d err=%v", len(afterList), err)
	}
	afterCfg := decodePluginConfigMap(afterList[0].ConfigJSON)
	if afterCfg["issue_state"] != "open" || afterCfg["pr_state"] != "open" || afterCfg["tracked_close_action"] != "notify" ||
		afterCfg["ignore_bots"] != true || afterCfg["include_draft_prs"] != false || afterCfg["notify_on_metadata_changes"] != false ||
		afterCfg["max_initial_items_per_stream"] != float64(20) {
		t.Fatalf("upgraded v1.1.0 default config values not persisted cleanly: %+v", afterCfg)
	}
	assertNoForbiddenInternalCopy(t, ttNew)
	assertReactiveHygiene(t, ttNew)
}

// R5 regression: JSON Schema string enum MUST strictly accept only JSON string tokens (discarding
// null/numbers/bools/objects/arrays while preserving explicitly declared ""), and MUST mark an
// enum array with zero valid string options ([] or [null, 123]) as invalid instead of degrading
// into an unrestricted text field.
func TestPluginSchemaEnumNullAndEmptyOptionWhitelistR5(t *testing.T) {
	t.Parallel()

	// 1. [null, "open"]: null MUST NOT decode into "" to bypass required whitelist!
	schemaNullAndOpen := json.RawMessage(`{
		"type": "object",
		"required": ["state"],
		"properties": {
			"state": {
				"type": "string",
				"title": "状态",
				"enum": [null, "open"]
			}
		}
	}`)
	specsNull := parseConfigSchema(schemaNullAndOpen, nil)
	if len(specsNull) != 1 || specsNull[0].Type != configFieldEnum || specsNull[0].InvalidEnum || !slices.Equal(specsNull[0].Enum, []string{"open"}) {
		t.Fatalf("[null, \"open\"] parsed unexpectedly: %+v", specsNull)
	}
	if _, err := parseDraftToConfigMap(specsNull, map[string]string{"state": ""}, nil, nil); err == nil {
		t.Fatalf("[null, \"open\"] must reject empty string \"\" on required field")
	}
	if _, err := parseDraftToConfigMap(specsNull, map[string]string{"state": "closed"}, nil, nil); err == nil {
		t.Fatalf("[null, \"open\"] must reject non-whitelisted value \"closed\"")
	}
	cfgOpen, err := parseDraftToConfigMap(specsNull, map[string]string{"state": "open"}, nil, nil)
	if err != nil || cfgOpen["state"] != "open" {
		t.Fatalf("[null, \"open\"] should accept \"open\", got cfg=%+v err=%v", cfgOpen, err)
	}

	// 2. ["", "open"]: explicitly declared "" MUST remain valid!
	schemaExplicitEmpty := json.RawMessage(`{
		"type": "object",
		"required": ["state"],
		"properties": {
			"state": {
				"type": "string",
				"title": "允许空值状态",
				"enum": ["", "open"],
				"default": "open"
			}
		}
	}`)
	specsEmpty := parseConfigSchema(schemaExplicitEmpty, nil)
	if len(specsEmpty) != 1 || specsEmpty[0].Type != configFieldEnum || specsEmpty[0].InvalidEnum || !slices.Equal(specsEmpty[0].Enum, []string{"", "open"}) {
		t.Fatalf("[\"\", \"open\"] parsed unexpectedly: %+v", specsEmpty)
	}
	cfgEmptyVal, err := parseDraftToConfigMap(specsEmpty, map[string]string{"state": ""}, nil, nil)
	if err != nil {
		t.Fatalf("[\"\", \"open\"] must accept explicit empty string \"\", got err: %v", err)
	}
	if val, exists := cfgEmptyVal["state"]; !exists || val != "" {
		t.Fatalf("[\"\", \"open\"] should persist explicit empty string \"\", got exists=%v val=%#v", exists, val)
	}
	if _, err := parseDraftToConfigMap(specsEmpty, map[string]string{"state": "bad"}, nil, nil); err == nil {
		t.Fatalf("[\"\", \"open\"] must still reject non-whitelisted value \"bad\"")
	}

	// 3. [null, 123] and []: zero valid string options -> MUST be marked InvalidEnum & reject submission (never degrade to text input)!
	for _, tc := range []struct {
		name    string
		enumRaw string
	}{
		{name: "null_and_number", enumRaw: `[null, 123]`},
		{name: "empty_array", enumRaw: `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{
				"type": "object",
				"properties": {
					"broken_enum": {
						"type": "string",
						"title": "无效枚举",
						"enum": ` + tc.enumRaw + `
					}
				}
			}`)
			specs := parseConfigSchema(raw, nil)
			if len(specs) != 1 {
				t.Fatalf("%s: expected 1 spec, got %d", tc.name, len(specs))
			}
			sp := specs[0]
			if sp.Type != configFieldEnum || !sp.InvalidEnum || len(sp.Enum) != 0 {
				t.Fatalf("%s: expected configFieldEnum with InvalidEnum=true & 0 options, got %+v", tc.name, sp)
			}
			for _, candidate := range []string{"", "open", "anything"} {
				if _, err := parseDraftToConfigMap(specs, map[string]string{"broken_enum": candidate}, nil, nil); err == nil || !strings.Contains(err.Error(), "枚举配置无效") {
					t.Fatalf("%s: submitting %q must fail with invalid-enum error, got %v", tc.name, candidate, err)
				}
			}
		})
	}
}
