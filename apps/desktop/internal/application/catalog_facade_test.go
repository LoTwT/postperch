package application

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

const testOfficialSourceV1 = `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.facade-source",
  "name": "Facade Official Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "facade-source.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": { "hosts": ["api.github.com"] }
  }
}
*/
export async function sync() { return { committed: 0 }; }
`

const testOfficialSourceV2 = `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.facade-source",
  "name": "Facade Official Source",
  "version": "1.2.0",
  "role": "source",
  "entry": "facade-source.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": { "hosts": ["api.github.com"] }
  }
}
*/
export async function sync() { return { committed: 0, next_delay_ms: 60000 }; }
`

func TestAppServiceOfficialCatalogFacade(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	keychain := &memKeychain{}

	// 1. Default production AppService exposes official github-source, imap-source, rss-source & webhook-target in catalog AND has zero preinstalled plugins.
	defaultSvc, err := NewAppService(ctx, Options{
		Paths:          PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &memKeychain{}},
		Power:          NoopPowerController{},
		Autostart:      &fakeAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService default: %v", err)
	}
	defaultCatalog := defaultSvc.ListOfficialCatalog()
	gotIDs := make([]string, 0, len(defaultCatalog))
	for _, it := range defaultCatalog {
		gotIDs = append(gotIDs, it.ID)
	}
	wantIDs := []string{"postperch.github-source", "postperch.imap-source", "postperch.rss-source", "postperch.webhook-target"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("default production catalog IDs = %v, want %v", gotIDs, wantIDs)
	}
	installedOnFresh, err := defaultSvc.ListPlugins(ctx, nil)
	if err != nil || len(installedOnFresh) != 0 {
		t.Fatalf("fresh default AppService must have 0 preinstalled plugins, got %d (err=%v)", len(installedOnFresh), err)
	}
	_ = defaultSvc.Close()

	// 2. Custom catalog injected via WithOfficialCatalog.
	catV1, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "Facade v1",
		EntryFilename: "facade-source.ts",
		SourceBytes:   []byte(testOfficialSourceV1),
	})
	if err != nil {
		t.Fatalf("catV1: %v", err)
	}
	catV2, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "Facade v2",
		EntryFilename: "facade-source.ts",
		SourceBytes:   []byte(testOfficialSourceV2),
	})
	if err != nil {
		t.Fatalf("catV2: %v", err)
	}

	svc1, err := NewAppService(ctx, Options{
		Paths:          PathOptions{DataDir: dataDir},
		SecretsOptions: secrets.Options{Keychain: keychain},
		Power:          NoopPowerController{},
		Autostart:      &fakeAutostart{},
	}, WithOfficialCatalog(catV1))
	if err != nil {
		t.Fatalf("NewAppService v1: %v", err)
	}

	items := svc1.ListOfficialCatalog()
	if len(items) != 1 || items[0].ID != "postperch.facade-source" || items[0].Version != "1.0.0" {
		t.Fatalf("unexpected ListOfficialCatalog(): %+v", items)
	}
	matPath, err := svc1.MaterializeOfficialPlugin("postperch.facade-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin: %v", err)
	}
	if !strings.HasSuffix(matPath, filepath.Join("plugins", "catalog", "postperch.facade-source", items[0].ArtifactSHA256, "facade-source.ts")) {
		t.Fatalf("unexpected materialized path: %q", matPath)
	}
	prev, err := svc1.PreviewPlugin(matPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	inst, err := svc1.InstallPlugin(ctx, scheduler.InstallPluginInput{
		DisplayName:            "Facade Instance",
		ArtifactPath:           matPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}
	if _, ok := svc1.AvailableOfficialUpgrade(inst); ok {
		t.Fatalf("installed latest version should not report available upgrade")
	}
	if err := svc1.Close(); err != nil {
		t.Fatalf("svc1.Close: %v", err)
	}

	// 3. Reopen same DataDir with v2 catalog -> AvailableOfficialUpgrade detects v1.2.0.
	svc2, err := NewAppService(ctx, Options{
		Paths:          PathOptions{DataDir: dataDir},
		SecretsOptions: secrets.Options{Keychain: keychain},
		Power:          NoopPowerController{},
		Autostart:      &fakeAutostart{},
	}, WithOfficialCatalog(catV2))
	if err != nil {
		t.Fatalf("NewAppService v2: %v", err)
	}
	defer func() { _ = svc2.Close() }()

	up, ok := svc2.AvailableOfficialUpgrade(inst)
	if !ok || up.Version != "1.2.0" {
		t.Fatalf("expected upgrade to v1.2.0, got ok=%v item=%+v", ok, up)
	}
}
