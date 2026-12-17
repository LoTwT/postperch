package official

import (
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

func TestDefaultProductionOfficialCatalogContainsGitHubSource(t *testing.T) {
	cat := OfficialCatalog()
	if cat == nil {
		t.Fatalf("OfficialCatalog() returned nil")
	}
	if cat.Len() != 1 {
		t.Fatalf("production catalog must contain 1 official entry (github-source), got %d", cat.Len())
	}
	list := cat.List()
	if len(list) != 1 {
		t.Fatalf("expected 1 catalog item in List(), got %d", len(list))
	}
	if _, ok := cat.Get("postperch.canary-source"); ok {
		t.Fatalf("production catalog must never contain Canary plugin")
	}

	item, ok := cat.Get("postperch.github-source")
	if !ok {
		t.Fatalf("expected postperch.github-source in OfficialCatalog()")
	}
	if item.Name != "GitHub 公开仓库来源" || item.Version != "1.2.0" || item.Role != plugins.RoleSource || item.EntryFilename != "github-source.ts" {
		t.Fatalf("unexpected github-source metadata: %+v", item)
	}
	if err := ValidateSHA256Hex(item.ArtifactSHA256); err != nil {
		t.Fatalf("invalid artifact sha256: %v", err)
	}
	if item.ManifestHash == "" {
		t.Fatalf("expected non-empty ManifestHash")
	}
	if item.Manifest.Limits.RunTimeoutMS != 30000 || item.Manifest.Limits.MaxResponseBytes != 5242880 {
		t.Fatalf("unexpected limits: %+v", item.Manifest.Limits)
	}
	if !slices.Equal(item.Manifest.Permissions.Network.Hosts, []string{"api.github.com"}) {
		t.Fatalf("unexpected allowed hosts: %v", item.Manifest.Permissions.Network.Hosts)
	}
	if !slices.Equal(item.Manifest.Permissions.Secrets, []string{"github_pat"}) {
		t.Fatalf("unexpected secrets: %v", item.Manifest.Permissions.Secrets)
	}
	if len(item.Manifest.Permissions.AuthBindings) != 1 {
		t.Fatalf("expected 1 unified auth_binding, got %d", len(item.Manifest.Permissions.AuthBindings))
	}
	b := item.Manifest.Permissions.AuthBindings[0]
	if b.SecretRef != "github_pat" || b.RepoConfigKey != "repos" || !b.Optional || !b.RequirePublicOnly ||
		!b.DisallowQueryExact || b.Scheme != "https" || b.Host != "api.github.com" || b.Port != "443" ||
		!slices.Equal(b.Methods, []string{"GET"}) || !slices.Equal(b.RepoStreams, []string{"issues", "pulls", "releases"}) ||
		b.HeaderName != "Authorization" || b.HeaderTemplate != "Bearer {{secret}}" {
		t.Fatalf("unexpected github-source auth_binding: %+v", b)
	}

	// Verify real moejs.CompileTS succeeds with zero module imports (pure type-stripping TS).
	if moejs.JITEnabled() {
		t.Fatalf("moejs JIT must be disabled")
	}
	mod, err := moejs.CompileTS(item.EntryFilename, string(item.SourceBytes))
	if err != nil {
		t.Fatalf("moejs.CompileTS(github-source.ts) failed: %v", err)
	}
	if reqs := mod.Requests(); len(reqs) != 0 {
		t.Fatalf("github-source.ts must have 0 module imports, got %v", reqs)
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
