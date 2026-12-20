package official

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/MoeForge/moejs"
)

const sampleCatalogSourceV1 = `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.sample-source",
  "name": "Sample Official Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "sample-source.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "hosts": ["api.example.com"]
    }
  }
}
*/
export async function sync() { return { committed: 0 }; }
`

func TestDefaultProductionOfficialCatalogContainsOfficialPlugins(t *testing.T) {
	cat := OfficialCatalog()
	if cat == nil {
		t.Fatalf("OfficialCatalog() returned nil")
	}
	wantIDs := []string{"postperch.github-source", "postperch.imap-source", "postperch.rss-source", "postperch.webhook-target"}
	if cat.Len() != len(wantIDs) {
		t.Fatalf("production catalog must contain %d official entries (%v), got %d", len(wantIDs), wantIDs, cat.Len())
	}
	list := cat.List()
	gotIDs := make([]string, 0, len(list))
	for _, it := range list {
		gotIDs = append(gotIDs, it.ID)
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("production catalog IDs = %v, want %v", gotIDs, wantIDs)
	}
	if _, ok := cat.Get("postperch.canary-source"); ok {
		t.Fatalf("production catalog must never contain Canary plugin")
	}
	if _, ok := cat.Get("postperch.canary-target"); ok {
		t.Fatalf("production catalog must never contain Canary target plugin")
	}

	if moejs.JITEnabled() {
		t.Fatalf("moejs JIT must be disabled")
	}

	// 1. Validate postperch.github-source v1.2.0
	ghItem, ok := cat.Get("postperch.github-source")
	if !ok {
		t.Fatalf("expected postperch.github-source in OfficialCatalog()")
	}
	if ghItem.Name != "GitHub 公开仓库来源" || ghItem.Version != "1.2.0" || ghItem.Role != plugins.RoleSource || ghItem.EntryFilename != "github-source.ts" {
		t.Fatalf("unexpected github-source metadata: %+v", ghItem)
	}
	if err := ValidateSHA256Hex(ghItem.ArtifactSHA256); err != nil {
		t.Fatalf("invalid github-source artifact sha256: %v", err)
	}
	if ghItem.ManifestHash == "" {
		t.Fatalf("expected non-empty github-source ManifestHash")
	}
	if ghItem.Manifest.Limits.RunTimeoutMS != 30000 || ghItem.Manifest.Limits.MaxResponseBytes != 5242880 {
		t.Fatalf("unexpected github-source limits: %+v", ghItem.Manifest.Limits)
	}
	wantKindLabels := map[string]string{
		"github.issue":        "Issue",
		"github.pull_request": "PR",
		"github.release":      "Release",
	}
	if len(ghItem.Manifest.KindLabels) != len(wantKindLabels) {
		t.Fatalf("github-source KindLabels = %#v, want %#v", ghItem.Manifest.KindLabels, wantKindLabels)
	}
	for k, want := range wantKindLabels {
		if got := ghItem.Manifest.KindLabels[k]; got != want {
			t.Fatalf("github-source KindLabels[%q] = %q, want %q", k, got, want)
		}
	}
	// Mutating returned KindLabels must not affect the immutable catalog.
	ghItem.Manifest.KindLabels["github.issue"] = "mutated"
	ghAgain, _ := cat.Get("postperch.github-source")
	if ghAgain.Manifest.KindLabels["github.issue"] != "Issue" {
		t.Fatalf("OfficialCatalog KindLabels mutated via returned clone: %#v", ghAgain.Manifest.KindLabels)
	}
	if !slices.Equal(ghItem.Manifest.Permissions.Network.Hosts, []string{"api.github.com"}) {
		t.Fatalf("unexpected github-source allowed hosts: %v", ghItem.Manifest.Permissions.Network.Hosts)
	}
	if !slices.Equal(ghItem.Manifest.Permissions.Secrets, []string{"github_pat"}) {
		t.Fatalf("unexpected github-source secrets: %v", ghItem.Manifest.Permissions.Secrets)
	}
	if len(ghItem.Manifest.Permissions.AuthBindings) != 1 {
		t.Fatalf("expected 1 unified github-source auth_binding, got %d", len(ghItem.Manifest.Permissions.AuthBindings))
	}
	ghB := ghItem.Manifest.Permissions.AuthBindings[0]
	if ghB.SecretRef != "github_pat" || ghB.RepoConfigKey != "repos" || !ghB.Optional || !ghB.RequirePublicOnly ||
		!ghB.DisallowQueryExact || ghB.Scheme != "https" || ghB.Host != "api.github.com" || ghB.Port != "443" ||
		!slices.Equal(ghB.Methods, []string{"GET"}) || !slices.Equal(ghB.RepoStreams, []string{"issues", "pulls", "releases"}) ||
		ghB.HeaderName != "Authorization" || ghB.HeaderTemplate != "Bearer {{secret}}" {
		t.Fatalf("unexpected github-source auth_binding: %+v", ghB)
	}
	ghMod, err := moejs.CompileTS(ghItem.EntryFilename, string(ghItem.SourceBytes))
	if err != nil {
		t.Fatalf("moejs.CompileTS(github-source.ts) failed: %v", err)
	}
	if reqs := ghMod.Requests(); len(reqs) != 0 {
		t.Fatalf("github-source.ts must have 0 module imports, got %v", reqs)
	}

	// 2. Validate postperch.webhook-target v1.0.0
	whItem, ok := cat.Get("postperch.webhook-target")
	if !ok {
		t.Fatalf("expected postperch.webhook-target in OfficialCatalog()")
	}
	if whItem.Version != "1.0.0" || whItem.Role != plugins.RoleTarget || whItem.EntryFilename != "webhook-target.ts" {
		t.Fatalf("unexpected webhook-target metadata: %+v", whItem)
	}
	if err := ValidateSHA256Hex(whItem.ArtifactSHA256); err != nil {
		t.Fatalf("invalid webhook-target artifact sha256: %v", err)
	}
	if whItem.ManifestHash == "" {
		t.Fatalf("expected non-empty webhook-target ManifestHash")
	}
	if !slices.Equal(whItem.Manifest.Exports, []string{"deliver", "testConnection"}) {
		t.Fatalf("unexpected webhook-target exports: %v", whItem.Manifest.Exports)
	}
	netPerm := whItem.Manifest.Permissions.Network
	if !slices.Equal(netPerm.DeriveHostsFromConfig, []string{"webhook_url"}) || netPerm.AllowPublicRedirects || netPerm.AllowLoopbackConfig || len(netPerm.Hosts) != 0 {
		t.Fatalf("unexpected webhook-target network permissions: %+v", netPerm)
	}
	if !slices.Equal(whItem.Manifest.Permissions.Secrets, []string{"auth_secret", "hmac_secret"}) {
		t.Fatalf("unexpected webhook-target secrets: %v", whItem.Manifest.Permissions.Secrets)
	}
	if !slices.Equal(whItem.Manifest.Permissions.OptionalSecrets, []string{"auth_secret", "hmac_secret"}) {
		t.Fatalf("unexpected webhook-target optional_secrets: %v", whItem.Manifest.Permissions.OptionalSecrets)
	}
	if !slices.Equal(whItem.Manifest.Permissions.CryptoHMACSecrets, []string{"hmac_secret"}) {
		t.Fatalf("unexpected webhook-target crypto_hmac_secrets: %v", whItem.Manifest.Permissions.CryptoHMACSecrets)
	}
	if len(whItem.Manifest.Permissions.AuthBindings) != 1 {
		t.Fatalf("expected 1 webhook-target auth_binding, got %d", len(whItem.Manifest.Permissions.AuthBindings))
	}
	whB := whItem.Manifest.Permissions.AuthBindings[0]
	if whB.SecretRef != "auth_secret" || !whB.Optional || whB.FromConfigKey != "webhook_url" ||
		!slices.Equal(whB.Methods, []string{"HEAD", "POST"}) ||
		whB.HeaderName != "Authorization" || whB.HeaderTemplate != "Bearer {{secret}}" {
		t.Fatalf("unexpected webhook-target auth_binding: %+v", whB)
	}
	if strings.Contains(string(whItem.Manifest.ConfigSchema), `"idempotency"`) {
		t.Fatalf("webhook-target config_schema must NOT declare duplicate idempotency field")
	}
	whMod, err := moejs.CompileTS(whItem.EntryFilename, string(whItem.SourceBytes))
	if err != nil {
		t.Fatalf("moejs.CompileTS(webhook-target.ts) failed: %v", err)
	}
	if reqs := whMod.Requests(); len(reqs) != 0 {
		t.Fatalf("webhook-target.ts must have 0 module imports, got %v", reqs)
	}

	// 3. Validate postperch.rss-source v1.0.0
	rssItem, ok := cat.Get("postperch.rss-source")
	if !ok {
		t.Fatalf("expected postperch.rss-source in OfficialCatalog()")
	}
	if rssItem.Version != "1.0.0" || rssItem.Role != plugins.RoleSource || rssItem.EntryFilename != "rss-source.ts" {
		t.Fatalf("unexpected rss-source metadata: %+v", rssItem)
	}
	if err := ValidateSHA256Hex(rssItem.ArtifactSHA256); err != nil {
		t.Fatalf("invalid rss-source artifact sha256: %v", err)
	}
	if rssItem.ManifestHash == "" {
		t.Fatalf("expected non-empty rss-source ManifestHash")
	}
	if !slices.Equal(rssItem.Manifest.Exports, []string{"sync", "testConnection"}) {
		t.Fatalf("unexpected rss-source exports: %v", rssItem.Manifest.Exports)
	}
	if rssItem.Manifest.Limits.RunTimeoutMS != 20000 || rssItem.Manifest.Limits.MaxResponseBytes != 4194304 {
		t.Fatalf("unexpected rss-source limits: %+v", rssItem.Manifest.Limits)
	}
	rssNet := rssItem.Manifest.Permissions.Network
	if !slices.Equal(rssNet.DeriveHostsFromConfig, []string{"feed_url"}) ||
		!rssNet.AllowPublicRedirects ||
		rssNet.AllowLoopbackConfig ||
		len(rssNet.Hosts) != 0 {
		t.Fatalf("unexpected rss-source network permissions: %+v", rssNet)
	}
	if len(rssItem.Manifest.Permissions.Secrets) != 0 ||
		len(rssItem.Manifest.Permissions.OptionalSecrets) != 0 ||
		len(rssItem.Manifest.Permissions.AuthBindings) != 0 ||
		len(rssItem.Manifest.Permissions.CryptoHMACSecrets) != 0 {
		t.Fatalf("rss-source must declare zero secrets/auth_bindings/hmac_secrets, got %+v", rssItem.Manifest.Permissions)
	}
	for _, field := range []string{`"feed_url"`, `"max_initial_items"`, `"initial_lookback_hours"`, `"notify_on_content_updates"`} {
		if !strings.Contains(string(rssItem.Manifest.ConfigSchema), field) {
			t.Fatalf("rss-source config_schema missing field %s", field)
		}
	}
	rssMod, err := moejs.CompileTS(rssItem.EntryFilename, string(rssItem.SourceBytes))
	if err != nil {
		t.Fatalf("moejs.CompileTS(rss-source.ts) failed: %v", err)
	}
	if reqs := rssMod.Requests(); len(reqs) != 0 {
		t.Fatalf("rss-source.ts must have 0 module imports, got %v", reqs)
	}

	// 4. Validate postperch.imap-source v1.0.0
	imapItem, ok := cat.Get("postperch.imap-source")
	if !ok {
		t.Fatalf("expected postperch.imap-source in OfficialCatalog()")
	}
	if imapItem.Name != "IMAP 只读邮箱来源" || imapItem.Version != "1.0.0" || imapItem.Role != plugins.RoleSource || imapItem.EntryFilename != "imap-source.ts" {
		t.Fatalf("unexpected imap-source metadata: %+v", imapItem)
	}
	if err := ValidateSHA256Hex(imapItem.ArtifactSHA256); err != nil {
		t.Fatalf("invalid imap-source artifact sha256: %v", err)
	}
	if imapItem.ManifestHash == "" {
		t.Fatalf("expected non-empty imap-source ManifestHash")
	}
	if !slices.Equal(imapItem.Manifest.Exports, []string{"sync", "testConnection"}) {
		t.Fatalf("unexpected imap-source exports: %v", imapItem.Manifest.Exports)
	}
	if imapItem.Manifest.Limits.RunTimeoutMS != 30000 {
		t.Fatalf("unexpected imap-source limits: %+v", imapItem.Manifest.Limits)
	}
	wantIMAPKindLabels := map[string]string{
		"mail.direct":     "直达邮件",
		"mail.newsletter": "订阅通讯",
		"mail.automated":  "自动通知",
	}
	if len(imapItem.Manifest.KindLabels) != len(wantIMAPKindLabels) {
		t.Fatalf("imap-source KindLabels = %#v, want %#v", imapItem.Manifest.KindLabels, wantIMAPKindLabels)
	}
	for k, want := range wantIMAPKindLabels {
		if got := imapItem.Manifest.KindLabels[k]; got != want {
			t.Fatalf("imap-source KindLabels[%q] = %q, want %q", k, got, want)
		}
	}
	imapNet := imapItem.Manifest.Permissions.Network
	if len(imapNet.Hosts) != 0 || len(imapNet.DeriveHostsFromConfig) != 0 || imapNet.AllowPublicRedirects || imapNet.AllowLoopbackConfig {
		t.Fatalf("imap-source network permissions must remain empty/disabled, got %+v", imapNet)
	}
	if !slices.Equal(imapItem.Manifest.Permissions.Secrets, []string{"imap_password"}) ||
		len(imapItem.Manifest.Permissions.OptionalSecrets) != 0 ||
		len(imapItem.Manifest.Permissions.AuthBindings) != 0 ||
		len(imapItem.Manifest.Permissions.CryptoHMACSecrets) != 0 {
		t.Fatalf("unexpected imap-source secret/auth permissions: %+v", imapItem.Manifest.Permissions)
	}
	imapPerm := imapItem.Manifest.Permissions.IMAP
	if imapPerm == nil ||
		imapPerm.FromConfigHostKey != "imap_host" ||
		imapPerm.FromConfigPortKey != "imap_port" ||
		imapPerm.FromConfigUsernameKey != "username" ||
		imapPerm.SecretRef != "imap_password" ||
		!imapPerm.RequireTLS {
		t.Fatalf("unexpected imap-source permissions.imap: %+v", imapPerm)
	}
	// Mutating returned IMAP permission clone must not mutate immutable catalog.
	imapItem.Manifest.Permissions.IMAP.FromConfigHostKey = "mutated"
	imapAgain, _ := cat.Get("postperch.imap-source")
	if imapAgain.Manifest.Permissions.IMAP.FromConfigHostKey != "imap_host" {
		t.Fatalf("OfficialCatalog Permissions.IMAP mutated via returned clone: %+v", imapAgain.Manifest.Permissions.IMAP)
	}
	for _, field := range []string{
		`"imap_host"`,
		`"imap_port"`,
		`"username"`,
		`"mailboxes"`,
		`"initial_lookback_days"`,
		`"max_initial_messages_per_mailbox"`,
		`"max_messages_per_run"`,
		`"thread_grouping"`,
		`"poll_interval_seconds"`,
	} {
		if !strings.Contains(string(imapItem.Manifest.ConfigSchema), field) {
			t.Fatalf("imap-source config_schema missing field %s", field)
		}
	}
	var imapSchema struct {
		Properties map[string]struct {
			Default     any    `json:"default"`
			Minimum     *int   `json:"minimum"`
			Maximum     *int   `json:"maximum"`
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(imapItem.Manifest.ConfigSchema, &imapSchema); err != nil {
		t.Fatalf("unmarshal imap-source config_schema: %v", err)
	}
	checkIntProp := func(name string, wantDefault float64, wantMin, wantMax int) {
		t.Helper()
		prop, ok := imapSchema.Properties[name]
		if !ok {
			t.Fatalf("imap-source config_schema missing property %q", name)
		}
		if got, ok := prop.Default.(float64); !ok || got != wantDefault {
			t.Fatalf("imap-source %s default = %#v, want %.0f", name, prop.Default, wantDefault)
		}
		if prop.Minimum == nil || *prop.Minimum != wantMin {
			t.Fatalf("imap-source %s minimum = %v, want %d", name, prop.Minimum, wantMin)
		}
		if prop.Maximum == nil || *prop.Maximum != wantMax {
			t.Fatalf("imap-source %s maximum = %v, want %d", name, prop.Maximum, wantMax)
		}
	}
	checkIntProp("poll_interval_seconds", 900, 300, 86400)
	checkIntProp("initial_lookback_days", 3, 0, 30)
	checkIntProp("max_initial_messages_per_mailbox", 30, 1, 100)
	checkIntProp("max_messages_per_run", 30, 1, 100)
	for _, want := range []string{"900 秒", "Gmail", "iCloud", "QQ", "163"} {
		if !strings.Contains(imapSchema.Properties["poll_interval_seconds"].Description, want) {
			t.Fatalf("poll_interval_seconds description missing %q: %s", want, imapSchema.Properties["poll_interval_seconds"].Description)
		}
	}
	if !strings.Contains(imapSchema.Properties["max_messages_per_run"].Description, "60 秒") {
		t.Fatalf("max_messages_per_run description missing 60 秒 continuation note: %s", imapSchema.Properties["max_messages_per_run"].Description)
	}
	imapMod, err := moejs.CompileTS(imapItem.EntryFilename, string(imapItem.SourceBytes))
	if err != nil {
		t.Fatalf("moejs.CompileTS(imap-source.ts) failed: %v", err)
	}
	if reqs := imapMod.Requests(); len(reqs) != 0 {
		t.Fatalf("imap-source.ts must have 0 module imports, got %v", reqs)
	}
}

func TestCatalogConstructionCloningAndValidation(t *testing.T) {
	cat, err := NewCatalogFromSources(SourceDef{
		Summary:       "Official sample source for catalog tests",
		EntryFilename: "sample-source.ts",
		SourceBytes:   []byte(sampleCatalogSourceV1),
	})
	if err != nil {
		t.Fatalf("NewCatalogFromSources: %v", err)
	}
	if cat.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", cat.Len())
	}

	item, ok := cat.Get("postperch.sample-source")
	if !ok {
		t.Fatalf("expected postperch.sample-source in catalog")
	}
	if item.Name != "Sample Official Source" || item.Version != "1.0.0" || item.Role != plugins.RoleSource {
		t.Fatalf("unexpected catalog item metadata: %+v", item)
	}
	if item.EntryFilename != "sample-source.ts" || item.Summary != "Official sample source for catalog tests" {
		t.Fatalf("unexpected entry/summary: %+v", item)
	}
	if err := ValidateSHA256Hex(item.ArtifactSHA256); err != nil {
		t.Fatalf("invalid artifact sha256 %q: %v", item.ArtifactSHA256, err)
	}
	if item.ManifestHash == "" {
		t.Fatalf("expected non-empty ManifestHash")
	}

	// Mutating returned bytes must never corrupt the immutable catalog.
	item.SourceBytes[0] = 'X'
	fresh, _ := cat.Get("postperch.sample-source")
	if fresh.SourceBytes[0] == 'X' {
		t.Fatalf("catalog item bytes were not cloned defensively")
	}

	// Duplicate ID rejected.
	if _, err := NewCatalog(fresh, fresh); !errors.Is(err, ErrCatalogItemInvalid) {
		t.Fatalf("expected ErrCatalogItemInvalid for duplicate id, got %v", err)
	}

	// Mismatched declared SHA-256 rejected.
	tampered := fresh.Clone()
	tampered.ArtifactSHA256 = strings.Repeat("0", 64)
	if _, err := NewCatalog(tampered); !errors.Is(err, ErrCatalogItemInvalid) {
		t.Fatalf("expected ErrCatalogItemInvalid for mismatched sha256, got %v", err)
	}

	// P2-14(a): EntryFilename must match Manifest.Entry in both NewCatalogFromSources and NewCatalog.
	if _, err := NewCatalogFromSources(SourceDef{
		Summary:       "Mismatched entry",
		EntryFilename: "other-name.ts",
		SourceBytes:   []byte(sampleCatalogSourceV1),
	}); !errors.Is(err, ErrCatalogItemInvalid) {
		t.Fatalf("expected ErrCatalogItemInvalid for mismatched EntryFilename vs Manifest.Entry, got %v", err)
	}
	badEntry := fresh.Clone()
	badEntry.EntryFilename = "other-name.ts"
	if _, err := NewCatalog(badEntry); !errors.Is(err, ErrCatalogItemInvalid) {
		t.Fatalf("expected ErrCatalogItemInvalid for mismatched EntryFilename in NewCatalog, got %v", err)
	}

	// P2-14(a): Declared Name and Version must match embedded manifest.
	badName := fresh.Clone()
	badName.Name = "Different Name"
	if _, err := NewCatalog(badName); !errors.Is(err, ErrCatalogItemInvalid) {
		t.Fatalf("expected ErrCatalogItemInvalid for mismatched Name, got %v", err)
	}
	badVersion := fresh.Clone()
	badVersion.Version = "9.9.9"
	if _, err := NewCatalog(badVersion); !errors.Is(err, ErrCatalogItemInvalid) {
		t.Fatalf("expected ErrCatalogItemInvalid for mismatched Version, got %v", err)
	}

	// Duplicate ID rejected in NewCatalogFromSources as well.
	if _, err := NewCatalogFromSources(
		SourceDef{Summary: "First", EntryFilename: "sample-source.ts", SourceBytes: []byte(sampleCatalogSourceV1)},
		SourceDef{Summary: "Second", EntryFilename: "sample-source.ts", SourceBytes: []byte(sampleCatalogSourceV1)},
	); !errors.Is(err, ErrCatalogItemInvalid) {
		t.Fatalf("expected ErrCatalogItemInvalid for duplicate id in NewCatalogFromSources, got %v", err)
	}
}

func TestCatalogPathComponentValidation(t *testing.T) {
	badIDs := []string{
		"",
		".",
		"..",
		"../evil",
		"a/b",
		`a\b`,
		".hidden",
		"trailing.",
		"has space",
		"null\x00byte",
		strings.Repeat("a", 129),
	}
	for _, id := range badIDs {
		if err := ValidatePluginID(id); err == nil {
			t.Errorf("ValidatePluginID(%q) succeeded, want error", id)
		}
	}

	badSHAs := []string{
		"",
		"abc",
		strings.Repeat("A", 64), // uppercase rejected
		strings.Repeat("g", 64),
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
	}
	for _, sha := range badSHAs {
		if err := ValidateSHA256Hex(sha); err == nil {
			t.Errorf("ValidateSHA256Hex(%q) succeeded, want error", sha)
		}
	}

	badFiles := []string{
		"",
		".",
		"..",
		"../x.ts",
		"sub/x.ts",
		`sub\x.ts`,
		".hidden.ts",
		"plugin.sh",
		"plugin.json",
		"bad name.ts",
	}
	for _, f := range badFiles {
		if err := ValidateEntryFilename(f); err == nil {
			t.Errorf("ValidateEntryFilename(%q) succeeded, want error", f)
		}
	}
}
