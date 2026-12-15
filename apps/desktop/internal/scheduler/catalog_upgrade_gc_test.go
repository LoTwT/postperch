package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/service"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

func buildOfficialSourceScript(id, name, version, tag string, extraBody string) []byte {
	return []byte(fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": %q,
  "name": %q,
  "version": %q,
  "role": "source",
  "entry": "official-source.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "hosts": ["api.catalog-test.example"],
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    },
    "secrets": ["api_token"],
    "auth_bindings": [
      {
        "secret_ref": "api_token",
        "from_config_key": "feed_url",
        "methods": ["GET"],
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
export async function sync(ctx) {
  const feedUrl = host.config.get("feed_url");
  const res = host.http.request({ url: feedUrl, method: "GET" });
  const data = JSON.parse(res.body);
  const committed = host.commitBatch([{
    external_id: %q + "-" + data.seq,
    kind: "article",
    title: "Version " + %q + " item " + data.seq,
    content: "ok",
    content_type: "text/plain"
  }], { seq: data.seq }, { expected_revision: ctx.revision });
  return { committed: committed.committed, deduplicated: committed.deduplicated, revision: committed.revision, next_delay_ms: 60000 };
}
%s
`, id, name, version, tag, version, extraBody))
}

func TestCatalogStoreMaterializeSecurityAtomicAndImmutable(t *testing.T) {
	baseDir := t.TempDir()
	catalogRoot := filepath.Join(baseDir, "plugins", "catalog")
	cs := NewCatalogStore(catalogRoot)

	src := buildOfficialSourceScript("postperch.test-catalog", "Test Catalog", "1.0.0", "v1", "")
	item, err := official.NewCatalogItem("Test summary", "official-source.ts", src)
	if err != nil {
		t.Fatalf("NewCatalogItem: %v", err)
	}

	// 1. Atomic write to <catalog_root>/<plugin_id>/<full_sha256>/<entry_filename> with 0700/0600 perms.
	path1, err := cs.Materialize(item)
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	wantSuffix := filepath.Join("plugins", "catalog", item.ID, item.ArtifactSHA256, item.EntryFilename)
	if !strings.HasSuffix(path1, wantSuffix) {
		t.Fatalf("materialized path %q does not end with %q", path1, wantSuffix)
	}

	fileInfo, err := os.Lstat(path1)
	if err != nil {
		t.Fatalf("Lstat materialized file: %v", err)
	}
	if !isRegularNonSymlinkFile(fileInfo) {
		t.Fatalf("expected regular non-symlink file, got mode %v", fileInfo.Mode())
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("file perm = %04o, want 0600", perm)
	}
	verDirInfo, err := os.Lstat(filepath.Dir(path1))
	if err != nil {
		t.Fatalf("Lstat version dir: %v", err)
	}
	if perm := verDirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("version dir perm = %04o, want 0700", perm)
	}

	// 2. Repeated Materialize reuses exact existing file without overwriting (same ModTime).
	modTime1 := fileInfo.ModTime()
	time.Sleep(15 * time.Millisecond)
	path2, err := cs.Materialize(item)
	if err != nil {
		t.Fatalf("second Materialize: %v", err)
	}
	if path2 != path1 {
		t.Fatalf("second path %q != first %q", path2, path1)
	}
	fileInfo2, err := os.Lstat(path2)
	if err != nil {
		t.Fatalf("Lstat second: %v", err)
	}
	if !fileInfo2.ModTime().Equal(modTime1) {
		t.Fatalf("expected existing published artifact to be reused without overwriting: modtime changed %v -> %v", modTime1, fileInfo2.ModTime())
	}

	// 3. Corrupted existing artifact MUST fail closed and NEVER be overwritten in place.
	if err := os.WriteFile(path1, []byte("corrupted bytes"), 0o600); err != nil {
		t.Fatalf("tamper file: %v", err)
	}
	if _, err := cs.Materialize(item); !errors.Is(err, ErrCatalogArtifactCorrupted) {
		t.Fatalf("expected ErrCatalogArtifactCorrupted on tampered published file, got %v", err)
	}
	afterTamper, _ := os.ReadFile(path1)
	if string(afterTamper) != "corrupted bytes" {
		t.Fatalf("Materialize must never overwrite an already published file in place")
	}

	// 4. Reject traversal components.
	badCases := []official.CatalogItem{
		{ID: "../escape", ArtifactSHA256: item.ArtifactSHA256, EntryFilename: "a.ts", SourceBytes: src},
		{ID: item.ID, ArtifactSHA256: "../" + strings.Repeat("a", 61), EntryFilename: "a.ts", SourceBytes: src},
		{ID: item.ID, ArtifactSHA256: item.ArtifactSHA256, EntryFilename: "../a.ts", SourceBytes: src},
	}
	for i, bad := range badCases {
		if _, err := cs.Materialize(bad); !errors.Is(err, ErrCatalogPathUnsafe) {
			t.Errorf("case %d: expected ErrCatalogPathUnsafe, got %v", i, err)
		}
	}

	// 5. Reject symlink in catalog root, plugin dir, version dir, or target file.
	outsideDir := t.TempDir()
	symlinkRoot := filepath.Join(t.TempDir(), "catalog-link")
	if err := os.Symlink(outsideDir, symlinkRoot); err != nil {
		t.Fatalf("symlink root: %v", err)
	}
	if _, err := NewCatalogStore(symlinkRoot).Materialize(item); !errors.Is(err, ErrCatalogPathUnsafe) {
		t.Fatalf("expected ErrCatalogPathUnsafe for symlink catalog root, got %v", err)
	}

	rootWithPluginLink := filepath.Join(t.TempDir(), "catalog")
	if err := os.MkdirAll(rootWithPluginLink, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(rootWithPluginLink, item.ID)); err != nil {
		t.Fatalf("symlink plugin dir: %v", err)
	}
	if _, err := NewCatalogStore(rootWithPluginLink).Materialize(item); !errors.Is(err, ErrCatalogPathUnsafe) {
		t.Fatalf("expected ErrCatalogPathUnsafe for symlink plugin dir, got %v", err)
	}

	rootWithFileLink := filepath.Join(t.TempDir(), "catalog")
	verDir := filepath.Join(rootWithFileLink, item.ID, item.ArtifactSHA256)
	if err := os.MkdirAll(verDir, 0o700); err != nil {
		t.Fatalf("mkdir verDir: %v", err)
	}
	outsideFile := filepath.Join(outsideDir, "outside.ts")
	if err := os.WriteFile(outsideFile, src, 0o600); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(verDir, item.EntryFilename)); err != nil {
		t.Fatalf("symlink target file: %v", err)
	}
	if _, err := NewCatalogStore(rootWithFileLink).Materialize(item); !errors.Is(err, ErrCatalogPathUnsafe) {
		t.Fatalf("expected ErrCatalogPathUnsafe for symlink target file, got %v", err)
	}
}

func TestMultiInstanceSharedCatalogUpgradeAndRefCountedGC(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "postperch.sqlite")
	catalogRoot := filepath.Join(dataDir, "plugins", "catalog")

	var seq atomic.Int32
	var seenAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		n := seq.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"seq":%d}`, n)
	}))
	defer srv.Close()

	srcV1 := buildOfficialSourceScript("postperch.shared-source", "Shared Source", "1.0.0", "v1", "")
	srcV2 := buildOfficialSourceScript("postperch.shared-source", "Shared Source", "2.0.0", "v2", "// upgraded v2")

	catV1, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "v1",
		EntryFilename: "official-source.ts",
		SourceBytes:   srcV1,
	})
	if err != nil {
		t.Fatalf("catV1: %v", err)
	}
	catV2, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "v2",
		EntryFilename: "official-source.ts",
		SourceBytes:   srcV2,
	})
	if err != nil {
		t.Fatalf("catV2: %v", err)
	}
	itemV1, _ := catV1.Get("postperch.shared-source")
	itemV2, _ := catV2.Get("postperch.shared-source")

	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	secStore := newMemSecretsStore()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	// Phase 1: Start Manager with catalog v1; install instances A and B sharing the exact same v1 file.
	mgrV1 := NewManager(ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         secStore,
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: catV1,
	})
	if err := mgrV1.Start(ctx); err != nil {
		t.Fatalf("mgrV1.Start: %v", err)
	}

	v1Path, err := mgrV1.MaterializeOfficialPlugin("postperch.shared-source")
	if err != nil {
		t.Fatalf("Materialize v1: %v", err)
	}
	prevV1, err := mgrV1.PreviewArtifact(v1Path, "")
	if err != nil {
		t.Fatalf("Preview v1: %v", err)
	}

	instA, err := mgrV1.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-a",
		DisplayName:            "Instance A",
		ArtifactPath:           v1Path,
		ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
		ExpectedManifestHash:   prevV1.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/a"},
		Secrets:                map[string]string{"api_token": "tok-a-secret"},
		Paused:                 true, // verify paused state is preserved across upgrade
	})
	if err != nil {
		t.Fatalf("Install inst-a: %v", err)
	}
	instB, err := mgrV1.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "inst-b",
		DisplayName:            "Instance B",
		ArtifactPath:           v1Path,
		ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
		ExpectedManifestHash:   prevV1.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/b"},
		Secrets:                map[string]string{"api_token": "tok-b-secret"},
	})
	if err != nil {
		t.Fatalf("Install inst-b: %v", err)
	}
	if instA.ArtifactPath != instB.ArtifactPath || instA.ArtifactPath != v1Path {
		t.Fatalf("expected shared v1 artifact path, got A=%q B=%q", instA.ArtifactPath, instB.ArtifactPath)
	}
	mgrV1.Close(ctx)

	// Phase 2: Restart Manager with catalog v2 -> startup GC MUST keep v1 because A & B still reference it.
	mgrV2 := NewManager(ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         secStore,
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: catV2,
	})
	if err := mgrV2.Start(ctx); err != nil {
		t.Fatalf("mgrV2.Start: %v", err)
	}
	defer mgrV2.Close(ctx)

	if _, err := os.Stat(v1Path); err != nil {
		t.Fatalf("startup GC must keep in-use v1 artifact: %v", err)
	}
	upItem, hasUpgrade := mgrV2.AvailableOfficialUpgrade(instA)
	if !hasUpgrade || upItem.Version != "2.0.0" || upItem.ArtifactSHA256 != itemV2.ArtifactSHA256 {
		t.Fatalf("expected upgrade to v2.0.0, got ok=%v item=%+v", hasUpgrade, upItem)
	}

	// Materialize v2 and upgrade ONLY instance A; preserve paused, config, and secrets.
	v2Path, err := mgrV2.MaterializeOfficialPlugin("postperch.shared-source")
	if err != nil {
		t.Fatalf("Materialize v2: %v", err)
	}
	prevV2, err := mgrV2.PreviewArtifact(v2Path, "")
	if err != nil {
		t.Fatalf("Preview v2: %v", err)
	}
	upgradedA, err := mgrV2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instA.InstanceID,
		NewArtifactPath:        v2Path,
		ExpectedArtifactSHA256: prevV2.ArtifactSHA256,
		ExpectedManifestHash:   prevV2.ManifestHash,
	})
	if err != nil {
		t.Fatalf("ReauthorizePlugin upgrade A: %v", err)
	}
	if upgradedA.ArtifactPath != v2Path || upgradedA.ApprovedSHA256 != itemV2.ArtifactSHA256 {
		t.Fatalf("A was not atomically upgraded to v2: %+v", upgradedA)
	}
	if !upgradedA.Paused || !upgradedA.Enabled || upgradedA.Status != domain.PluginStatusPaused {
		t.Fatalf("upgrade must preserve paused/enabled state, got enabled=%v paused=%v status=%s", upgradedA.Enabled, upgradedA.Paused, upgradedA.Status)
	}
	if string(upgradedA.ConfigJSON) != string(instA.ConfigJSON) {
		t.Fatalf("upgrade must preserve config_json: got %s want %s", upgradedA.ConfigJSON, instA.ConfigJSON)
	}
	if _, stillHasUpgrade := mgrV2.AvailableOfficialUpgrade(upgradedA); stillHasUpgrade {
		t.Fatalf("upgraded instance A should no longer report available upgrade")
	}

	// Unpause A and run SyncNow to confirm secret & v2 code work cleanly.
	if _, err := mgrV2.SetPluginPaused(ctx, upgradedA.InstanceID, false); err != nil {
		t.Fatalf("unpause A: %v", err)
	}
	sumA, err := mgrV2.SyncNow(ctx, upgradedA.InstanceID)
	if err != nil || sumA.Committed != 1 {
		t.Fatalf("SyncNow upgraded A failed: sum=%+v err=%v", sumA, err)
	}
	if gotAuth, _ := seenAuth.Load().(string); gotAuth != "Bearer tok-a-secret" {
		t.Fatalf("upgraded A secret was not preserved: auth=%q", gotAuth)
	}

	// Instance B MUST still run v1 cleanly because v1 was NOT deleted when A upgraded.
	if _, err := os.Stat(v1Path); err != nil {
		t.Fatalf("v1 artifact must remain while instance B uses it: %v", err)
	}
	sumB1, err := mgrV2.SyncNow(ctx, instB.InstanceID)
	if err != nil || sumB1.Committed != 1 {
		t.Fatalf("SyncNow instance B (still on v1) failed: sum=%+v err=%v", sumB1, err)
	}
	if gotAuth, _ := seenAuth.Load().(string); gotAuth != "Bearer tok-b-secret" {
		t.Fatalf("instance B auth = %q, want Bearer tok-b-secret", gotAuth)
	}

	// Uninstall A -> v2 MUST stay (equals latest catalog SHA), v1 MUST stay (B still references v1).
	if err := mgrV2.UninstallPlugin(ctx, instA.InstanceID); err != nil {
		t.Fatalf("Uninstall A: %v", err)
	}
	if _, err := os.Stat(v1Path); err != nil {
		t.Fatalf("uninstalling A must NOT delete v1 while B uses it: %v", err)
	}
	if _, err := os.Stat(v2Path); err != nil {
		t.Fatalf("uninstalling A must NOT delete latest catalog version v2: %v", err)
	}
	if sumB2, err := mgrV2.SyncNow(ctx, instB.InstanceID); err != nil || sumB2.Committed != 1 {
		t.Fatalf("instance B must continue running v1 after A uninstalled: sum=%+v err=%v", sumB2, err)
	}

	// Uninstall B -> now v1 has 0 references and != latest catalog SHA (v2), so GC MUST reclaim v1 dir!
	v1VersionDir := filepath.Dir(v1Path)
	if err := mgrV2.UninstallPlugin(ctx, instB.InstanceID); err != nil {
		t.Fatalf("Uninstall B: %v", err)
	}
	if _, err := os.Stat(v1VersionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected GC to remove unreferenced obsolete v1 dir %q, stat err=%v", v1VersionDir, err)
	}
	// Latest catalog version v2 stays available.
	if _, err := os.Stat(v2Path); err != nil {
		t.Fatalf("latest catalog version v2 %q must remain after B uninstall: %v", v2Path, err)
	}
	_ = itemV1
}

func TestReauthorizeUpgradeRejectsIdentityMismatchAndRollsBackOnFailure(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "postperch.sqlite")
	catalogRoot := filepath.Join(dataDir, "plugins", "catalog")

	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	secStore := newMemSecretsStore()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	mgr := NewManager(ManagerOptions{
		Store:          st,
		EventBus:       bus,
		Secrets:        secStore,
		CatalogRootDir: catalogRoot,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	tmpDir := t.TempDir()
	origPath := filepath.Join(tmpDir, "orig.ts")
	origSrc := buildOfficialSourceScript("postperch.alpha", "Alpha Source", "1.0.0", "v1", "")
	if err := os.WriteFile(origPath, origSrc, 0o600); err != nil {
		t.Fatalf("write orig: %v", err)
	}
	prevOrig, err := mgr.PreviewArtifact(origPath, "")
	if err != nil {
		t.Fatalf("Preview orig: %v", err)
	}

	inst, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "alpha-1",
		DisplayName:            "Alpha 1",
		ArtifactPath:           origPath,
		ExpectedArtifactSHA256: prevOrig.ArtifactSHA256,
		ExpectedManifestHash:   prevOrig.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:18080/feed"},
		Secrets:                map[string]string{"api_token": "alpha-secret"},
		Paused:                 true,
	})
	if err != nil {
		t.Fatalf("Install alpha-1: %v", err)
	}

	// Put instance into reapproval_required to ensure failed upgrades NEVER clear the redline.
	errSum := "simulated hash mismatch"
	nowISO := domain.FormatUTC(time.Now().UTC())
	if _, err := st.PluginInstanceRecordRunState(ctx, inst.InstanceID, domain.PluginStatusReapprovalRequired, &nowISO, &errSum, nil); err != nil {
		t.Fatalf("mark reapproval_required: %v", err)
	}

	// Case 1: Different manifest.ID must be rejected.
	otherIDPath := filepath.Join(tmpDir, "beta.ts")
	otherIDSrc := buildOfficialSourceScript("postperch.beta", "Beta Source", "2.0.0", "v2", "")
	if err := os.WriteFile(otherIDPath, otherIDSrc, 0o600); err != nil {
		t.Fatalf("write beta: %v", err)
	}
	prevOtherID, err := mgr.PreviewArtifact(otherIDPath, "")
	if err != nil {
		t.Fatalf("Preview beta: %v", err)
	}
	if _, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		NewArtifactPath:        otherIDPath,
		ExpectedArtifactSHA256: prevOtherID.ArtifactSHA256,
		ExpectedManifestHash:   prevOtherID.ManifestHash,
	}); !errors.Is(err, plugins.ErrPermissionExpanded) {
		t.Fatalf("expected ErrPermissionExpanded on plugin ID swap, got %v", err)
	}

	// Case 2: Same ID but different Role ("target" instead of "source") must be rejected.
	wrongRolePath := filepath.Join(tmpDir, "alpha-target.ts")
	wrongRoleSrc := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.alpha",
  "name": "Alpha Target",
  "version": "2.0.0",
  "role": "target",
  "entry": "alpha-target.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": { "hosts": ["api.catalog-test.example"] }
  }
}
*/
export async function deliver() { return { outcome: "delivered" }; }
`)
	if err := os.WriteFile(wrongRolePath, wrongRoleSrc, 0o600); err != nil {
		t.Fatalf("write wrongRole: %v", err)
	}
	prevWrongRole, err := mgr.PreviewArtifact(wrongRolePath, "")
	if err != nil {
		t.Fatalf("Preview wrongRole: %v", err)
	}
	if _, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		NewArtifactPath:        wrongRolePath,
		ExpectedArtifactSHA256: prevWrongRole.ArtifactSHA256,
		ExpectedManifestHash:   prevWrongRole.ManifestHash,
	}); !errors.Is(err, plugins.ErrPermissionExpanded) {
		t.Fatalf("expected ErrPermissionExpanded on role swap, got %v", err)
	}

	// Case 3: Broken JS/TS syntax fails compilation -> rolled back completely.
	brokenPath := filepath.Join(tmpDir, "alpha-broken.ts")
	brokenSrc := buildOfficialSourceScript("postperch.alpha", "Alpha Source", "2.0.0", "v2", "export const broken = {{{;")
	if err := os.WriteFile(brokenPath, brokenSrc, 0o600); err != nil {
		t.Fatalf("write broken: %v", err)
	}
	prevBroken, err := mgr.PreviewArtifact(brokenPath, "")
	if err != nil {
		t.Fatalf("Preview broken: %v", err)
	}
	if _, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		NewArtifactPath:        brokenPath,
		ExpectedArtifactSHA256: prevBroken.ArtifactSHA256,
		ExpectedManifestHash:   prevBroken.ManifestHash,
	}); err == nil {
		t.Fatalf("expected compile error on broken upgrade artifact")
	}

	// Verify original instance row is 100% intact and still in reapproval_required.
	afterFail, err := mgr.GetPlugin(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin after failed upgrades: %v", err)
	}
	if afterFail.ArtifactPath != origPath ||
		afterFail.ApprovedSHA256 != prevOrig.ArtifactSHA256 ||
		afterFail.Status != domain.PluginStatusReapprovalRequired ||
		!afterFail.Paused ||
		string(afterFail.ConfigJSON) != string(inst.ConfigJSON) {
		t.Fatalf("failed upgrade mutated original instance state: %+v", afterFail)
	}
	secStatus, err := mgr.PluginSecretStatus(ctx, inst.InstanceID)
	if err != nil || !secStatus["api_token"] {
		t.Fatalf("failed upgrade affected stored secrets: status=%v err=%v", secStatus, err)
	}
}

func TestR1ConcurrentInstallPinnedAgainstUpgradeGC(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "postperch.sqlite")
	catalogRoot := filepath.Join(dataDir, "plugins", "catalog")

	var seq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := seq.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"seq":%d}`, n)
	}))
	defer srv.Close()

	srcV1 := buildOfficialSourceScript("postperch.r1-source", "R1 Source", "1.0.0", "v1", "")
	srcV2 := buildOfficialSourceScript("postperch.r1-source", "R1 Source", "2.0.0", "v2", "// v2")

	catV1, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "v1",
		EntryFilename: "official-source.ts",
		SourceBytes:   srcV1,
	})
	if err != nil {
		t.Fatalf("catV1: %v", err)
	}
	catV2, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "v2",
		EntryFilename: "official-source.ts",
		SourceBytes:   srcV2,
	})
	if err != nil {
		t.Fatalf("catV2: %v", err)
	}

	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	secStore := newMemSecretsStore()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	// Seed instance A on v1 using catalog v1.
	mgrV1 := NewManager(ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         secStore,
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: catV1,
	})
	if err := mgrV1.Start(ctx); err != nil {
		t.Fatalf("mgrV1.Start: %v", err)
	}
	v1Path, err := mgrV1.MaterializeOfficialPlugin("postperch.r1-source")
	if err != nil {
		t.Fatalf("Materialize v1: %v", err)
	}
	prevV1, err := mgrV1.PreviewArtifact(v1Path, "")
	if err != nil {
		t.Fatalf("Preview v1: %v", err)
	}
	instA, err := mgrV1.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "r1-inst-a",
		DisplayName:            "R1 Instance A",
		ArtifactPath:           v1Path,
		ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
		ExpectedManifestHash:   prevV1.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/a"},
		Secrets:                map[string]string{"api_token": "tok-a"},
		Paused:                 true,
	})
	if err != nil {
		t.Fatalf("Install A: %v", err)
	}
	mgrV1.Close(ctx)

	// Reopen Manager with catalog v2. Pause B after read+validation, before DB reservation.
	bPaused := make(chan struct{})
	resumeB := make(chan struct{})
	var hooked atomic.Bool

	mgrV2 := NewManager(ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         secStore,
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: catV2,
	})
	mgrV2.beforeInstallReserve = func(artifactPath string) {
		if artifactPath == v1Path && hooked.CompareAndSwap(false, true) {
			close(bPaused)
			<-resumeB
		}
	}
	if err := mgrV2.Start(ctx); err != nil {
		t.Fatalf("mgrV2.Start: %v", err)
	}
	defer mgrV2.Close(ctx)

	type installRes struct {
		inst domain.PluginInstance
		err  error
	}
	bDone := make(chan installRes, 1)
	go func() {
		inst, installErr := mgrV2.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             "r1-inst-b",
			DisplayName:            "R1 Instance B",
			ArtifactPath:           v1Path,
			ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
			ExpectedManifestHash:   prevV1.ManifestHash,
			Config:                 map[string]any{"feed_url": srv.URL + "/b"},
			Secrets:                map[string]string{"api_token": "tok-b"},
		})
		bDone <- installRes{inst: inst, err: installErr}
	}()

	select {
	case <-bPaused:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for B to pause before DB reservation")
	}

	// While B is paused after validating v1 and before writing DB row, upgrade A to v2 and run GC.
	v2Path, err := mgrV2.MaterializeOfficialPlugin("postperch.r1-source")
	if err != nil {
		t.Fatalf("Materialize v2: %v", err)
	}
	prevV2, err := mgrV2.PreviewArtifact(v2Path, "")
	if err != nil {
		t.Fatalf("Preview v2: %v", err)
	}
	if _, err := mgrV2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instA.InstanceID,
		NewArtifactPath:        v2Path,
		ExpectedArtifactSHA256: prevV2.ArtifactSHA256,
		ExpectedManifestHash:   prevV2.ManifestHash,
	}); err != nil {
		t.Fatalf("upgrade A to v2: %v", err)
	}
	if _, err := mgrV2.GCCatalogArtifacts(ctx); err != nil {
		t.Fatalf("explicit GC while B pinned: %v", err)
	}

	// v1 MUST still exist on disk because B holds an active pin.
	if _, err := os.Stat(v1Path); err != nil {
		t.Fatalf("GC deleted pinned v1 artifact %q while B install was in flight: %v", v1Path, err)
	}

	// Resume B -> completes install and runs SyncNow cleanly against v1.
	close(resumeB)
	resB := <-bDone
	if resB.err != nil {
		t.Fatalf("B InstallPlugin failed: %v", resB.err)
	}
	if resB.inst.Status != domain.PluginStatusIdle || resB.inst.ArtifactPath != v1Path {
		t.Fatalf("unexpected B state: %+v", resB.inst)
	}
	if _, err := os.Stat(v1Path); err != nil {
		t.Fatalf("v1 artifact missing after B completed install: %v", err)
	}
	if sumB, err := mgrV2.SyncNow(ctx, resB.inst.InstanceID); err != nil || sumB.Committed != 1 {
		t.Fatalf("SyncNow B after concurrent upgrade+GC failed: sum=%+v err=%v", sumB, err)
	}

	// Uninstall A -> v1 still referenced by B.
	if err := mgrV2.UninstallPlugin(ctx, instA.InstanceID); err != nil {
		t.Fatalf("Uninstall A: %v", err)
	}
	if _, err := os.Stat(v1Path); err != nil {
		t.Fatalf("v1 deleted while B still installed: %v", err)
	}

	// Uninstall B -> all DB refs and pins released -> GC MUST reclaim v1 version dir.
	v1Dir := filepath.Dir(v1Path)
	if err := mgrV2.UninstallPlugin(ctx, resB.inst.InstanceID); err != nil {
		t.Fatalf("Uninstall B: %v", err)
	}
	if _, err := os.Stat(v1Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected GC to reclaim unreferenced v1 dir %q after B uninstall, stat err=%v", v1Dir, err)
	}
	if _, err := os.Stat(v2Path); err != nil {
		t.Fatalf("latest catalog v2 artifact must remain: %v", err)
	}
}

func TestR2StalePreUpgradeVerificationDoesNotPolluteUpgradedInstance(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "postperch.sqlite")
	catalogRoot := filepath.Join(dataDir, "plugins", "catalog")

	var seq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := seq.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"seq":%d}`, n)
	}))
	defer srv.Close()

	srcV1 := buildOfficialSourceScript("postperch.r2-source", "R2 Source", "1.0.0", "v1", "")
	srcV2 := buildOfficialSourceScript("postperch.r2-source", "R2 Source", "2.0.0", "v2", "// v2")

	catV1, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "v1",
		EntryFilename: "official-source.ts",
		SourceBytes:   srcV1,
	})
	if err != nil {
		t.Fatalf("catV1: %v", err)
	}
	catV2, err := official.NewCatalogFromSources(official.SourceDef{
		Summary:       "v2",
		EntryFilename: "official-source.ts",
		SourceBytes:   srcV2,
	})
	if err != nil {
		t.Fatalf("catV2: %v", err)
	}
	itemV2, _ := catV2.Get("postperch.r2-source")

	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	secStore := newMemSecretsStore()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	// Seed instance A on v1.
	mgrV1 := NewManager(ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         secStore,
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: catV1,
	})
	if err := mgrV1.Start(ctx); err != nil {
		t.Fatalf("mgrV1.Start: %v", err)
	}
	v1Path, err := mgrV1.MaterializeOfficialPlugin("postperch.r2-source")
	if err != nil {
		t.Fatalf("Materialize v1: %v", err)
	}
	prevV1, err := mgrV1.PreviewArtifact(v1Path, "")
	if err != nil {
		t.Fatalf("Preview v1: %v", err)
	}
	instA, err := mgrV1.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "r2-inst-a",
		DisplayName:            "R2 Instance A",
		ArtifactPath:           v1Path,
		ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
		ExpectedManifestHash:   prevV1.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/a"},
		Secrets:                map[string]string{"api_token": "tok-r2"},
	})
	if err != nil {
		t.Fatalf("Install A: %v", err)
	}
	mgrV1.Close(ctx)

	// Reopen with catalog v2 and long poll interval so manual SyncNow deterministically hits the hook.
	stalePaused := make(chan struct{})
	resumeStale := make(chan struct{})
	var hooked atomic.Bool

	mgrV2 := NewManager(ManagerOptions{
		Store:               st,
		EventBus:            bus,
		Secrets:             secStore,
		CatalogRootDir:      catalogRoot,
		OfficialCatalog:     catV2,
		DefaultPollInterval: time.Hour,
		MinPollDelay:        time.Second,
	})
	mgrV2.beforeVerifyReadArtifact = func(inst domain.PluginInstance) {
		if inst.InstanceID == instA.InstanceID && inst.ArtifactPath == v1Path && hooked.CompareAndSwap(false, true) {
			close(stalePaused)
			<-resumeStale
		}
	}
	if err := mgrV2.Start(ctx); err != nil {
		t.Fatalf("mgrV2.Start: %v", err)
	}
	defer mgrV2.Close(ctx)

	// Launch stale v1 SyncNow; it pauses after loading v1 snapshot and BEFORE os.ReadFile(v1Path).
	staleDone := make(chan error, 1)
	go func() {
		_, syncErr := mgrV2.SyncNow(ctx, instA.InstanceID)
		staleDone <- syncErr
	}()

	select {
	case <-stalePaused:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for stale SyncNow to pause before os.ReadFile")
	}

	// Concurrently upgrade A to v2 -> automatic GC deletes now-unreferenced v1 artifact.
	v2Path, err := mgrV2.MaterializeOfficialPlugin("postperch.r2-source")
	if err != nil {
		t.Fatalf("Materialize v2: %v", err)
	}
	prevV2, err := mgrV2.PreviewArtifact(v2Path, "")
	if err != nil {
		t.Fatalf("Preview v2: %v", err)
	}
	if _, err := mgrV2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instA.InstanceID,
		NewArtifactPath:        v2Path,
		ExpectedArtifactSHA256: prevV2.ArtifactSHA256,
		ExpectedManifestHash:   prevV2.ManifestHash,
	}); err != nil {
		t.Fatalf("upgrade A to v2: %v", err)
	}

	// Confirm GC actually removed v1 so the resumed stale SyncNow definitely hits ENOENT on v1Path.
	if _, err := os.Stat(v1Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected GC to have removed obsolete v1 artifact %q, stat err=%v", v1Path, err)
	}

	// Resume stale v1 SyncNow -> must exit as ErrRunExpired without polluting v2 state or schedule.
	close(resumeStale)
	staleErr := <-staleDone
	if !errors.Is(staleErr, plugins.ErrRunExpired) {
		t.Fatalf("stale pre-upgrade SyncNow error = %v, want plugins.ErrRunExpired", staleErr)
	}

	afterInst, err := mgrV2.GetPlugin(ctx, instA.InstanceID)
	if err != nil {
		t.Fatalf("GetPlugin after stale SyncNow: %v", err)
	}
	if afterInst.Status == domain.PluginStatusReapprovalRequired {
		t.Fatalf("stale v1 verification polluted upgraded v2 instance into reapproval_required: %+v", afterInst)
	}
	if afterInst.ApprovedSHA256 != itemV2.ArtifactSHA256 || afterInst.ArtifactPath != v2Path {
		t.Fatalf("upgraded v2 instance metadata altered: %+v", afterInst)
	}
	if afterInst.LastErrorSummary != nil {
		t.Fatalf("stale v1 verification polluted last_error_summary: %q", *afterInst.LastErrorSummary)
	}

	// Confirm SourceScheduler kept instance A scheduled for automatic polling.
	ss := mgrV2.SourceScheduler()
	ss.mu.Lock()
	slot := ss.slots[instA.InstanceID]
	scheduled := slot != nil && slot.scheduled
	ss.mu.Unlock()
	if !scheduled {
		t.Fatalf("stale v1 verification unscheduled upgraded v2 instance")
	}

	// Verify v2 SyncNow executes cleanly and commits a v2 message.
	sumV2, err := mgrV2.SyncNow(ctx, instA.InstanceID)
	if err != nil || sumV2.Committed != 1 {
		t.Fatalf("v2 SyncNow after stale run failed: sum=%+v err=%v", sumV2, err)
	}
	msgs, err := st.MessageList(ctx, domain.MessageListInput{})
	if err != nil || len(msgs.Messages) == 0 {
		t.Fatalf("expected committed v2 message, got len=%d err=%v", len(msgs.Messages), err)
	}
	if !strings.HasPrefix(msgs.Messages[0].ExternalID, "v2-") {
		t.Fatalf("expected v2 external_id, got %q", msgs.Messages[0].ExternalID)
	}
}
