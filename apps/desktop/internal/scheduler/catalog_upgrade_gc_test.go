package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
	if _, matched, err := st.PluginInstanceRecordRunStateIfMatching(ctx, inst.InstanceID, approvalExpectationFromInstance(inst), domain.PluginStatusReapprovalRequired, &nowISO, &errSum, nil); err != nil || !matched {
		t.Fatalf("mark reapproval_required: matched=%v err=%v", matched, err)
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

func TestR1aExternalSymlinkAliasIntoCatalogRejectedAndDarwinCanonicalPathsWork(t *testing.T) {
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

	srcV1 := buildOfficialSourceScript("postperch.r1a-source", "R1a Source", "1.0.0", "v1", "")
	srcV2 := buildOfficialSourceScript("postperch.r1a-source", "R1a Source", "2.0.0", "v2", "// v2")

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
	v1Path, err := mgrV1.MaterializeOfficialPlugin("postperch.r1a-source")
	if err != nil {
		t.Fatalf("Materialize v1: %v", err)
	}
	prevV1, err := mgrV1.PreviewArtifact(v1Path, "")
	if err != nil {
		t.Fatalf("Preview v1: %v", err)
	}
	instA, err := mgrV1.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "r1a-inst-a",
		DisplayName:            "R1a A",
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

	// Reopen with catalog v2.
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

	// 1. External file symlink alias pointing into managed catalogDir MUST be rejected.
	aliasDir := t.TempDir()
	fileAlias := filepath.Join(aliasDir, "alias-v1.ts")
	if err := os.Symlink(v1Path, fileAlias); err != nil {
		t.Fatalf("symlink file alias: %v", err)
	}
	if _, err := mgrV2.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "r1a-alias-file",
		ArtifactPath:           fileAlias,
		ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
		ExpectedManifestHash:   prevV1.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/alias"},
	}); !errors.Is(err, ErrCatalogPathUnsafe) {
		t.Fatalf("expected ErrCatalogPathUnsafe for external file symlink alias into catalog, got %v", err)
	}

	// 2. External directory symlink alias pointing into managed catalogDir MUST be rejected.
	dirAlias := filepath.Join(aliasDir, "ver-link")
	if err := os.Symlink(filepath.Dir(v1Path), dirAlias); err != nil {
		t.Fatalf("symlink dir alias: %v", err)
	}
	if _, err := mgrV2.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "r1a-alias-dir",
		ArtifactPath:           filepath.Join(dirAlias, filepath.Base(v1Path)),
		ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
		ExpectedManifestHash:   prevV1.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/dir-alias"},
	}); !errors.Is(err, ErrCatalogPathUnsafe) {
		t.Fatalf("expected ErrCatalogPathUnsafe for external dir symlink alias into catalog, got %v", err)
	}

	// 3. ReauthorizePlugin via external symlink alias into catalogDir MUST also be rejected.
	v2Path, err := mgrV2.MaterializeOfficialPlugin("postperch.r1a-source")
	if err != nil {
		t.Fatalf("Materialize v2: %v", err)
	}
	prevV2, err := mgrV2.PreviewArtifact(v2Path, "")
	if err != nil {
		t.Fatalf("Preview v2: %v", err)
	}
	v2Alias := filepath.Join(aliasDir, "alias-v2.ts")
	if err := os.Symlink(v2Path, v2Alias); err != nil {
		t.Fatalf("symlink v2 alias: %v", err)
	}
	if _, err := mgrV2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instA.InstanceID,
		NewArtifactPath:        v2Alias,
		ExpectedArtifactSHA256: prevV2.ArtifactSHA256,
		ExpectedManifestHash:   prevV2.ManifestHash,
	}); !errors.Is(err, ErrCatalogPathUnsafe) {
		t.Fatalf("expected ErrCatalogPathUnsafe for ReauthorizePlugin via external symlink alias, got %v", err)
	}

	// 4. Legitimate catalog path (including macOS /var <-> /private/var form) pins & survives concurrent A upgrade+GC.
	catalogV1InputPath := v1Path
	if runtime.GOOS == "darwin" && strings.HasPrefix(v1Path, "/private/var/") {
		catalogV1InputPath = strings.TrimPrefix(v1Path, "/private")
	}
	bPaused := make(chan struct{})
	resumeB := make(chan struct{})
	var hooked atomic.Bool
	mgrV2.beforeInstallReserve = func(artifactPath string) {
		if hooked.CompareAndSwap(false, true) {
			close(bPaused)
			<-resumeB
		}
	}
	type instResult struct {
		inst domain.PluginInstance
		err  error
	}
	bCh := make(chan instResult, 1)
	go func() {
		inst, installErr := mgrV2.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             "r1a-inst-b",
			ArtifactPath:           catalogV1InputPath,
			ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
			ExpectedManifestHash:   prevV1.ManifestHash,
			Config:                 map[string]any{"feed_url": srv.URL + "/b"},
			Secrets:                map[string]string{"api_token": "tok-b"},
		})
		bCh <- instResult{inst: inst, err: installErr}
	}()
	select {
	case <-bPaused:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for B install pause")
	}
	if _, err := mgrV2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
		InstanceID:             instA.InstanceID,
		NewArtifactPath:        v2Path,
		ExpectedArtifactSHA256: prevV2.ArtifactSHA256,
		ExpectedManifestHash:   prevV2.ManifestHash,
	}); err != nil {
		t.Fatalf("upgrade A to v2: %v", err)
	}
	if _, err := os.Stat(v1Path); err != nil {
		t.Fatalf("v1 deleted while B pinned via %q: %v", catalogV1InputPath, err)
	}
	close(resumeB)
	resB := <-bCh
	if resB.err != nil {
		t.Fatalf("Install B via %q failed: %v", catalogV1InputPath, resB.err)
	}
	if resB.inst.ArtifactPath != v1Path {
		t.Fatalf("expected canonicalized ArtifactPath %q, got %q", v1Path, resB.inst.ArtifactPath)
	}
	if sumB, err := mgrV2.SyncNow(ctx, resB.inst.InstanceID); err != nil || sumB.Committed != 1 {
		t.Fatalf("SyncNow B failed: sum=%+v err=%v", sumB, err)
	}

	// 5. Regular non-catalog local plugin (and symlink to non-catalog local plugin) still installs cleanly.
	localDir := t.TempDir()
	localReal := filepath.Join(localDir, "local-source.ts")
	localSrc := buildOfficialSourceScript("postperch.local-only", "Local Only", "1.0.0", "loc", "")
	if err := os.WriteFile(localReal, localSrc, 0o600); err != nil {
		t.Fatalf("write localReal: %v", err)
	}
	localLink := filepath.Join(localDir, "local-link.ts")
	if err := os.Symlink(localReal, localLink); err != nil {
		t.Fatalf("symlink localLink: %v", err)
	}
	prevLocal, err := mgrV2.PreviewArtifact(localLink, "")
	if err != nil {
		t.Fatalf("Preview localLink: %v", err)
	}
	if _, err := mgrV2.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "r1a-local-link",
		ArtifactPath:           localLink,
		ExpectedArtifactSHA256: prevLocal.ArtifactSHA256,
		ExpectedManifestHash:   prevLocal.ManifestHash,
		Config:                 map[string]any{"feed_url": srv.URL + "/local"},
		Secrets:                map[string]string{"api_token": "tok-loc"},
	}); err != nil {
		t.Fatalf("non-catalog local symlink must not be rejected: %v", err)
	}
}

type recordingTimerScheduler struct {
	mu     sync.Mutex
	delays []time.Duration
}

type noopTimerHandle struct{}

func (noopTimerHandle) Stop() bool { return true }

func (r *recordingTimerScheduler) AfterFunc(d time.Duration, _ func()) service.TimerHandle {
	r.mu.Lock()
	r.delays = append(r.delays, d)
	r.mu.Unlock()
	return noopTimerHandle{}
}

func (r *recordingTimerScheduler) snapshot() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]time.Duration, len(r.delays))
	copy(out, r.delays)
	return out
}

func TestR2aSourceStalePostVerifyAndPostCallDoNotOverwriteUpgradedV2(t *testing.T) {
	ctx := context.Background()

	buildSourceWithDelay := func(id, version, tag string, delayMS int) []byte {
		return []byte(fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": %q,
  "name": "R2a Source",
  "version": %q,
  "role": "source",
  "entry": "r2a-source.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    }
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
  return { committed: committed.committed, deduplicated: committed.deduplicated, revision: committed.revision, next_delay_ms: %d };
}
`, id, version, tag, version, delayMS))
	}

	// Scene A: v1 obtains verified sandbox, pauses BEFORE marking "running" -> upgrade to v2 ->
	// stale v1 resumes -> MUST exit ErrRunExpired without overwriting v2 status to "running".
	t.Run("scene_a_stale_before_mark_running", func(t *testing.T) {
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

		srcV1 := buildSourceWithDelay("postperch.r2a-scene-a", "1.0.0", "v1", 60000)
		srcV2 := buildSourceWithDelay("postperch.r2a-scene-a", "2.0.0", "v2", 30000)
		catV1, _ := official.NewCatalogFromSources(official.SourceDef{EntryFilename: "r2a-source.ts", SourceBytes: srcV1})
		catV2, _ := official.NewCatalogFromSources(official.SourceDef{EntryFilename: "r2a-source.ts", SourceBytes: srcV2})
		itemV2, _ := catV2.Get("postperch.r2a-scene-a")

		st, err := store.Open(ctx, store.Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		bus := service.NewResourceEventBus()
		detach := bus.AttachStore(st)
		defer detach()

		mgrV1 := NewManager(ManagerOptions{
			Store: st, EventBus: bus, Secrets: newMemSecretsStore(),
			CatalogRootDir: catalogRoot, OfficialCatalog: catV1,
			TimerScheduler: &recordingTimerScheduler{},
		})
		_ = mgrV1.Start(ctx)
		v1Path, _ := mgrV1.MaterializeOfficialPlugin("postperch.r2a-scene-a")
		prevV1, _ := mgrV1.PreviewArtifact(v1Path, "")
		instA, err := mgrV1.InstallPlugin(ctx, InstallPluginInput{
			InstanceID: "r2a-a", ArtifactPath: v1Path,
			ExpectedArtifactSHA256: prevV1.ArtifactSHA256, ExpectedManifestHash: prevV1.ManifestHash,
			Config: map[string]any{"feed_url": srv.URL + "/a"},
		})
		if err != nil {
			t.Fatalf("Install A: %v", err)
		}
		mgrV1.Close(ctx)

		paused := make(chan struct{})
		resume := make(chan struct{})
		var hooked atomic.Bool
		timers := &recordingTimerScheduler{}
		mgrV2 := NewManager(ManagerOptions{
			Store: st, EventBus: bus, Secrets: newMemSecretsStore(),
			CatalogRootDir: catalogRoot, OfficialCatalog: catV2,
			TimerScheduler: timers, DefaultPollInterval: 30 * time.Second,
		})
		mgrV2.SourceScheduler().beforeMarkRunning = func(inst domain.PluginInstance) {
			if inst.InstanceID == instA.InstanceID && hooked.CompareAndSwap(false, true) {
				close(paused)
				<-resume
			}
		}
		if err := mgrV2.Start(ctx); err != nil {
			t.Fatalf("mgrV2.Start: %v", err)
		}
		defer mgrV2.Close(ctx)

		staleErrCh := make(chan error, 1)
		go func() {
			_, syncErr := mgrV2.SyncNow(ctx, instA.InstanceID)
			staleErrCh <- syncErr
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for beforeMarkRunning")
		}

		v2Path, _ := mgrV2.MaterializeOfficialPlugin("postperch.r2a-scene-a")
		prevV2, _ := mgrV2.PreviewArtifact(v2Path, "")
		if _, err := mgrV2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
			InstanceID: instA.InstanceID, NewArtifactPath: v2Path,
			ExpectedArtifactSHA256: prevV2.ArtifactSHA256, ExpectedManifestHash: prevV2.ManifestHash,
		}); err != nil {
			t.Fatalf("upgrade to v2: %v", err)
		}

		close(resume)
		if err := <-staleErrCh; !errors.Is(err, plugins.ErrRunExpired) {
			t.Fatalf("stale Scene A SyncNow err = %v, want ErrRunExpired", err)
		}

		got, err := mgrV2.GetPlugin(ctx, instA.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin: %v", err)
		}
		if got.Status != domain.PluginStatusIdle || got.ApprovedSHA256 != itemV2.ArtifactSHA256 {
			t.Fatalf("Scene A polluted v2 status (must stay idle, not stuck in running): %+v", got)
		}
		if sum, err := mgrV2.SyncNow(ctx, instA.InstanceID); err != nil || sum.Committed != 1 {
			t.Fatalf("v2 SyncNow failed after Scene A: sum=%+v err=%v", sum, err)
		}
	})

	// Scene B: v1 sb.Call succeeds returning next_delay_ms=240000, pauses BEFORE writing completion
	// & re-arming timer -> upgrade to v2 (arms 30s timer) -> stale v1 resumes -> MUST exit ErrRunExpired
	// without overwriting v2 status or replacing v2's 30s timer with v1's 240s delay.
	t.Run("scene_b_stale_after_call_before_commit_and_rearm", func(t *testing.T) {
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

		srcV1 := buildSourceWithDelay("postperch.r2a-scene-b", "1.0.0", "v1", 240000)
		srcV2 := buildSourceWithDelay("postperch.r2a-scene-b", "2.0.0", "v2", 30000)
		catV1, _ := official.NewCatalogFromSources(official.SourceDef{EntryFilename: "r2a-source.ts", SourceBytes: srcV1})
		catV2, _ := official.NewCatalogFromSources(official.SourceDef{EntryFilename: "r2a-source.ts", SourceBytes: srcV2})
		itemV2, _ := catV2.Get("postperch.r2a-scene-b")

		st, err := store.Open(ctx, store.Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		bus := service.NewResourceEventBus()
		detach := bus.AttachStore(st)
		defer detach()

		mgrV1 := NewManager(ManagerOptions{
			Store: st, EventBus: bus, Secrets: newMemSecretsStore(),
			CatalogRootDir: catalogRoot, OfficialCatalog: catV1,
			TimerScheduler: &recordingTimerScheduler{},
		})
		_ = mgrV1.Start(ctx)
		v1Path, _ := mgrV1.MaterializeOfficialPlugin("postperch.r2a-scene-b")
		prevV1, _ := mgrV1.PreviewArtifact(v1Path, "")
		instB, err := mgrV1.InstallPlugin(ctx, InstallPluginInput{
			InstanceID: "r2a-b", ArtifactPath: v1Path,
			ExpectedArtifactSHA256: prevV1.ArtifactSHA256, ExpectedManifestHash: prevV1.ManifestHash,
			Config: map[string]any{"feed_url": srv.URL + "/b"},
		})
		if err != nil {
			t.Fatalf("Install B: %v", err)
		}
		mgrV1.Close(ctx)

		paused := make(chan struct{})
		resume := make(chan struct{})
		var hooked atomic.Bool
		timers := &recordingTimerScheduler{}
		mgrV2 := NewManager(ManagerOptions{
			Store: st, EventBus: bus, Secrets: newMemSecretsStore(),
			CatalogRootDir: catalogRoot, OfficialCatalog: catV2,
			TimerScheduler: timers, DefaultPollInterval: 30 * time.Second,
		})
		mgrV2.SourceScheduler().beforeCommitSuccess = func(inst domain.PluginInstance, _ SourceRunSummary) {
			if inst.InstanceID == instB.InstanceID && hooked.CompareAndSwap(false, true) {
				close(paused)
				<-resume
			}
		}
		if err := mgrV2.Start(ctx); err != nil {
			t.Fatalf("mgrV2.Start: %v", err)
		}
		defer mgrV2.Close(ctx)

		staleErrCh := make(chan error, 1)
		go func() {
			_, syncErr := mgrV2.SyncNow(ctx, instB.InstanceID)
			staleErrCh <- syncErr
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for beforeCommitSuccess")
		}

		v2Path, _ := mgrV2.MaterializeOfficialPlugin("postperch.r2a-scene-b")
		prevV2, _ := mgrV2.PreviewArtifact(v2Path, "")
		if _, err := mgrV2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
			InstanceID: instB.InstanceID, NewArtifactPath: v2Path,
			ExpectedArtifactSHA256: prevV2.ArtifactSHA256, ExpectedManifestHash: prevV2.ManifestHash,
		}); err != nil {
			t.Fatalf("upgrade to v2: %v", err)
		}

		ss := mgrV2.SourceScheduler()
		ss.mu.Lock()
		v2TimerGen := ss.slots[instB.InstanceID].timerGen
		ss.mu.Unlock()
		delaysBeforeResume := len(timers.snapshot())

		close(resume)
		if err := <-staleErrCh; !errors.Is(err, plugins.ErrRunExpired) {
			t.Fatalf("stale Scene B SyncNow err = %v, want ErrRunExpired", err)
		}

		ss.mu.Lock()
		afterTimerGen := ss.slots[instB.InstanceID].timerGen
		afterScheduled := ss.slots[instB.InstanceID].scheduled
		ss.mu.Unlock()
		if !afterScheduled || afterTimerGen != v2TimerGen {
			t.Fatalf("stale v1 completion replaced v2 timer: scheduled=%v timerGen %d -> %d", afterScheduled, v2TimerGen, afterTimerGen)
		}
		for _, d := range timers.snapshot()[delaysBeforeResume:] {
			if d == 240*time.Second {
				t.Fatalf("stale v1 armed 240s delay over v2 scheduler")
			}
		}

		got, err := mgrV2.GetPlugin(ctx, instB.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin: %v", err)
		}
		if got.Status != domain.PluginStatusIdle || got.ApprovedSHA256 != itemV2.ArtifactSHA256 || got.NextRunAt != nil {
			t.Fatalf("Scene B polluted v2 DB state: %+v", got)
		}
		if sum, err := mgrV2.SyncNow(ctx, instB.InstanceID); err != nil || sum.Committed != 1 {
			t.Fatalf("v2 SyncNow failed after Scene B: sum=%+v err=%v", sum, err)
		}
	})
}

func TestR2bTargetUpgradeBeforeMarkSendAttemptedReleasesClaimAndV2Delivers(t *testing.T) {
	ctx := context.Background()

	buildTargetScript := func(id, version, tag string) []byte {
		return []byte(fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": %q,
  "name": "R2b Target",
  "version": %q,
  "role": "target",
  "entry": "r2b-target.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["webhook_url"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function deliver(delivery, message) {
  const url = host.config.get("webhook_url");
  const resp = host.http.request({
    url: url + "?ver=" + %q,
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ delivery_id: delivery.delivery_id, version: %q, title: message.title })
  });
  if (!resp.ok) {
    return { outcome: "failed", error: { code: "http_" + resp.status, message: "bad status" } };
  }
  return { outcome: "delivered", receipt: { version: %q, status: resp.status } };
}
`, id, version, tag, tag, tag))
	}

	cases := []struct {
		name        string
		idempotency domain.TargetIdempotency
		maxAttempts int
	}{
		{name: "idempotent_delivery_id", idempotency: domain.TargetIdempotencyDeliveryID, maxAttempts: 3},
		{name: "non_idempotent_unknown_max1", idempotency: domain.TargetIdempotencyUnknown, maxAttempts: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			dbPath := filepath.Join(dataDir, "postperch.sqlite")
			catalogRoot := filepath.Join(dataDir, "plugins", "catalog")

			var v1Hits, v2Hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("ver") {
				case "v1":
					v1Hits.Add(1)
				case "v2":
					v2Hits.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer srv.Close()

			srcV1 := buildTargetScript("postperch.r2b-target", "1.0.0", "v1")
			srcV2 := buildTargetScript("postperch.r2b-target", "2.0.0", "v2")
			catV1, _ := official.NewCatalogFromSources(official.SourceDef{EntryFilename: "r2b-target.ts", SourceBytes: srcV1})
			catV2, _ := official.NewCatalogFromSources(official.SourceDef{EntryFilename: "r2b-target.ts", SourceBytes: srcV2})
			itemV2, _ := catV2.Get("postperch.r2b-target")

			st, err := store.Open(ctx, store.Options{DBPath: dbPath})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			bus := service.NewResourceEventBus()
			detach := bus.AttachStore(st)
			defer detach()

			// Install v1 paused so no worker claims until mgrV2 starts with BeforeMarkSendAttempted hook.
			mgrV1 := NewManager(ManagerOptions{
				Store: st, EventBus: bus, Secrets: newMemSecretsStore(),
				CatalogRootDir: catalogRoot, OfficialCatalog: catV1,
			})
			_ = mgrV1.Start(ctx)
			v1Path, _ := mgrV1.MaterializeOfficialPlugin("postperch.r2b-target")
			prevV1, _ := mgrV1.PreviewArtifact(v1Path, "")
			inst, err := mgrV1.InstallPlugin(ctx, InstallPluginInput{
				InstanceID:             "r2b-tgt-inst",
				ArtifactPath:           v1Path,
				ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
				ExpectedManifestHash:   prevV1.ManifestHash,
				Config:                 map[string]any{"webhook_url": srv.URL + "/hook"},
				Paused:                 true,
				TargetID:               "r2b-target",
				TargetIdempotency:      tc.idempotency,
				TargetMaxAttempts:      tc.maxAttempts,
			})
			if err != nil {
				t.Fatalf("Install target v1: %v", err)
			}
			msgOut, err := st.MessageCreate(ctx, domain.MessageCreateInput{
				SourceID: "s1", ExternalID: "r2b-msg-1", Kind: "article",
				Title: "R2b Delivery", Content: "Body", ContentType: domain.ContentTypePlain,
			})
			if err != nil {
				t.Fatalf("MessageCreate: %v", err)
			}
			delOut, err := st.DeliveryCreate(ctx, domain.DeliveryCreateInput{
				MessageID: msgOut.Message.ID,
				TargetID:  "r2b-target",
				RequestID: "r2b-req-1",
			})
			if err != nil {
				t.Fatalf("DeliveryCreate: %v", err)
			}
			mgrV1.Close(ctx)

			paused := make(chan struct{})
			resume := make(chan struct{})
			var hooked atomic.Bool
			mgrV2 := NewManager(ManagerOptions{
				Store: st, EventBus: bus, Secrets: newMemSecretsStore(),
				CatalogRootDir: catalogRoot, OfficialCatalog: catV2,
				beforeMarkSendAttempted: func(del domain.Delivery) {
					if del.ID == delOut.Delivery.ID && hooked.CompareAndSwap(false, true) {
						close(paused)
						<-resume
					}
				},
			})
			if err := mgrV2.Start(ctx); err != nil {
				t.Fatalf("mgrV2.Start: %v", err)
			}
			defer mgrV2.Close(ctx)

			// Unpause target so v1 claims the delivery and pauses at BeforeMarkSendAttempted.
			if _, err := mgrV2.SetPluginPaused(ctx, inst.InstanceID, false); err != nil {
				t.Fatalf("unpause target: %v", err)
			}
			select {
			case <-paused:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for v1 target claim to pause at BeforeMarkSendAttempted")
			}

			// Upgrade target to v2 while v1 is paused right before MarkDeliverySendAttempted.
			v2Path, _ := mgrV2.MaterializeOfficialPlugin("postperch.r2b-target")
			prevV2, _ := mgrV2.PreviewArtifact(v2Path, "")
			if _, err := mgrV2.ReauthorizePlugin(ctx, ReauthorizePluginInput{
				InstanceID:             inst.InstanceID,
				NewArtifactPath:        v2Path,
				ExpectedArtifactSHA256: prevV2.ArtifactSHA256,
				ExpectedManifestHash:   prevV2.ManifestHash,
			}); err != nil {
				t.Fatalf("upgrade target to v2: %v", err)
			}

			// Resume stale v1 runner -> must release unsent claim without MarkDeliverySendAttempted,
			// never settle to unknown, never pollute v2 last_error, and let v2 deliver cleanly.
			close(resume)

			deadline := time.Now().Add(5 * time.Second)
			var finalDel domain.Delivery
			for time.Now().Before(deadline) {
				gotDel, getErr := st.DeliveryGet(ctx, delOut.Delivery.ID)
				if getErr == nil {
					finalDel = gotDel
					if gotDel.Status == domain.DeliveryStatusDelivered || gotDel.Status == domain.DeliveryStatusUnknown || gotDel.Status == domain.DeliveryStatusFailed {
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
			}

			if finalDel.Status != domain.DeliveryStatusDelivered || finalDel.AttemptCount != 1 {
				t.Fatalf("expected delivery delivered by v2 on attempt 1 (v1 never marked send_attempted), got status=%q attempts=%d send_attempted=%v err=%s",
					finalDel.Status, finalDel.AttemptCount, finalDel.SendAttempted, string(finalDel.ErrorJSON))
			}
			if !strings.Contains(string(finalDel.ReceiptJSON), `"v2"`) {
				t.Fatalf("expected delivery receipt from v2, got %s", string(finalDel.ReceiptJSON))
			}
			if v1Hits.Load() != 0 || v2Hits.Load() != 1 {
				t.Fatalf("expected v1Hits=0 v2Hits=1, got v1=%d v2=%d", v1Hits.Load(), v2Hits.Load())
			}

			finalInst, err := mgrV2.GetPlugin(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("GetPlugin: %v", err)
			}
			if finalInst.ApprovedSHA256 != itemV2.ArtifactSHA256 || finalInst.Status != domain.PluginStatusIdle || finalInst.LastErrorSummary != nil {
				t.Fatalf("v2 target instance polluted after stale v1 abort: %+v", finalInst)
			}
		})
	}
}

func isCaseInsensitiveVolume(t *testing.T, dir string) bool {
	t.Helper()
	lower := filepath.Join(dir, "caseprobe")
	upper := filepath.Join(dir, "CASEPROBE")
	if err := os.Mkdir(lower, 0o700); err != nil {
		t.Fatalf("mkdir caseprobe: %v", err)
	}
	defer func() { _ = os.Remove(lower) }()
	li, err := os.Stat(lower)
	if err != nil {
		t.Fatalf("stat lower: %v", err)
	}
	ui, err := os.Stat(upper)
	if err != nil {
		return false
	}
	return os.SameFile(li, ui)
}

func TestR1aCaseInsensitiveVolumeCatalogAliasesRejected(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	if !isCaseInsensitiveVolume(t, dataDir) {
		t.Skip("skipping case-insensitive alias test on case-sensitive filesystem")
	}

	dbPath := filepath.Join(dataDir, "postperch.sqlite")
	catalogRoot := filepath.Join(dataDir, "plugins", "catalog")

	srcV1 := buildOfficialSourceScript("postperch.round", "Round Source", "1.0.0", "v1", "")
	srcV2 := buildOfficialSourceScript("postperch.round", "Round Source", "2.0.0", "v2", "// v2")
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
	itemV1, _ := catV1.Get("postperch.round")
	itemV2, _ := catV2.Get("postperch.round")

	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	defer detach()

	mgr := NewManager(ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         newMemSecretsStore(),
		CatalogRootDir:  catalogRoot,
		OfficialCatalog: catV1,
	})
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	defer mgr.Close(ctx)

	v1Path, err := mgr.MaterializeOfficialPlugin("postperch.round")
	if err != nil {
		t.Fatalf("Materialize v1: %v", err)
	}
	prevV1, err := mgr.PreviewArtifact(v1Path, "")
	if err != nil {
		t.Fatalf("Preview v1: %v", err)
	}

	// Seed a valid canonical instance A for testing ReauthorizePlugin against case-variant aliases.
	instA, err := mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             "ci-inst-a",
		ArtifactPath:           v1Path,
		ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
		ExpectedManifestHash:   prevV1.ManifestHash,
		Config:                 map[string]any{"feed_url": "http://127.0.0.1:18080/a"},
		Paused:                 true,
	})
	if err != nil {
		t.Fatalf("Install canonical A: %v", err)
	}

	// Materialize v2 into the same catalog store so we can test ReauthorizePlugin aliases too.
	v2Path, err := NewCatalogStore(catalogRoot).Materialize(itemV2)
	if err != nil {
		t.Fatalf("Materialize v2: %v", err)
	}
	prevV2, err := mgr.PreviewArtifact(v2Path, "")
	if err != nil {
		t.Fatalf("Preview v2: %v", err)
	}

	// Construct all 3 Astra-reproduced case-variant aliases + SHA/filename case variants.
	pluginsDir := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(v1Path)))) // <data_dir>/plugins
	v1CatalogUpper := filepath.Join(pluginsDir, "Catalog", itemV1.ID, itemV1.ArtifactSHA256, itemV1.EntryFilename)
	v1PluginUpper := filepath.Join(pluginsDir, "catalog", "PostPerch.round", itemV1.ArtifactSHA256, itemV1.EntryFilename)
	v1SHAUpper := filepath.Join(pluginsDir, "catalog", itemV1.ID, strings.ToUpper(itemV1.ArtifactSHA256), itemV1.EntryFilename)
	v1FileUpper := filepath.Join(pluginsDir, "catalog", itemV1.ID, itemV1.ArtifactSHA256, "Official-Source.ts")

	aliasDir := t.TempDir()
	extSymlinkToCatalogUpper := filepath.Join(aliasDir, "alias-catalog-upper.ts")
	if err := os.Symlink(v1CatalogUpper, extSymlinkToCatalogUpper); err != nil {
		t.Fatalf("symlink v1CatalogUpper: %v", err)
	}

	v2CatalogUpper := filepath.Join(pluginsDir, "Catalog", itemV2.ID, itemV2.ArtifactSHA256, itemV2.EntryFilename)
	v2PluginUpper := filepath.Join(pluginsDir, "catalog", "PostPerch.round", itemV2.ArtifactSHA256, itemV2.EntryFilename)
	extSymlinkV2CatalogUpper := filepath.Join(aliasDir, "alias-v2-catalog-upper.ts")
	if err := os.Symlink(v2CatalogUpper, extSymlinkV2CatalogUpper); err != nil {
		t.Fatalf("symlink v2CatalogUpper: %v", err)
	}

	installAliases := []struct {
		name string
		path string
	}{
		{name: "catalog_dir_uppercase", path: v1CatalogUpper},
		{name: "plugin_id_mixed_case", path: v1PluginUpper},
		{name: "external_symlink_to_Catalog_upper", path: extSymlinkToCatalogUpper},
		{name: "sha256_dir_uppercase", path: v1SHAUpper},
		{name: "entry_filename_mixed_case", path: v1FileUpper},
	}
	for _, tc := range installAliases {
		t.Run("install_"+tc.name, func(t *testing.T) {
			if _, err := mgr.InstallPlugin(ctx, InstallPluginInput{
				InstanceID:             "ci-bad-" + tc.name,
				ArtifactPath:           tc.path,
				ExpectedArtifactSHA256: prevV1.ArtifactSHA256,
				ExpectedManifestHash:   prevV1.ManifestHash,
				Config:                 map[string]any{"feed_url": "http://127.0.0.1:18080/x"},
			}); !errors.Is(err, ErrCatalogPathUnsafe) {
				t.Fatalf("InstallPlugin(%q) err = %v, want ErrCatalogPathUnsafe", tc.path, err)
			}
		})
	}

	reauthAliases := []struct {
		name string
		path string
	}{
		{name: "catalog_dir_uppercase", path: v2CatalogUpper},
		{name: "plugin_id_mixed_case", path: v2PluginUpper},
		{name: "external_symlink_to_Catalog_upper", path: extSymlinkV2CatalogUpper},
	}
	for _, tc := range reauthAliases {
		t.Run("reauthorize_"+tc.name, func(t *testing.T) {
			if _, err := mgr.ReauthorizePlugin(ctx, ReauthorizePluginInput{
				InstanceID:             instA.InstanceID,
				NewArtifactPath:        tc.path,
				ExpectedArtifactSHA256: prevV2.ArtifactSHA256,
				ExpectedManifestHash:   prevV2.ManifestHash,
			}); !errors.Is(err, ErrCatalogPathUnsafe) {
				t.Fatalf("ReauthorizePlugin(%q) err = %v, want ErrCatalogPathUnsafe", tc.path, err)
			}
		})
	}
}

func TestR2aSecretMutationBeforeCommitClearsRunningAndPreservesNewerRun(t *testing.T) {
	ctx := context.Background()

	buildSecretSource := func(id string, delayMS int) []byte {
		return []byte(fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": %q,
  "name": "R2a Secret Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "secret-source.ts",
  "entry_lang": "ts",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_loopback_config": true
    },
    "secrets": ["api_token"],
    "auth_bindings": [
      {
        "secret_ref": "api_token",
        "optional": true,
        "from_config_key": "feed_url",
        "methods": ["GET"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  }
}
*/
export async function sync(ctx) {
  const feedUrl = host.config.get("feed_url");
  const res = host.http.request({ url: feedUrl, method: "GET" });
  const data = JSON.parse(res.body);
  const committed = host.commitBatch([{
    external_id: "sec-" + data.seq,
    kind: "article",
    title: "Item " + data.seq,
    content: "ok",
    content_type: "text/plain"
  }], { seq: data.seq }, { expected_revision: ctx.revision });
  return { committed: committed.committed, deduplicated: committed.deduplicated, revision: committed.revision, next_delay_ms: %d };
}
`, id, delayMS))
	}

	// 1. SetPluginSecrets called after sb.Call succeeds and before completion write-back:
	//    stale sync MUST exit ErrRunExpired AND clear "running" back to "idle" without arming 240s delay.
	t.Run("set_secrets_before_commit_restores_idle_and_keeps_timer", func(t *testing.T) {
		dataDir := t.TempDir()
		dbPath := filepath.Join(dataDir, "postperch.sqlite")

		var seq atomic.Int32
		var lastAuth atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lastAuth.Store(r.Header.Get("Authorization"))
			n := seq.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"seq":%d}`, n)
		}))
		defer srv.Close()

		srcPath := filepath.Join(t.TempDir(), "secret-source.ts")
		if err := os.WriteFile(srcPath, buildSecretSource("postperch.r2a-sec-set", 240000), 0o600); err != nil {
			t.Fatalf("write src: %v", err)
		}

		st, err := store.Open(ctx, store.Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		bus := service.NewResourceEventBus()
		detach := bus.AttachStore(st)
		defer detach()

		timers := &recordingTimerScheduler{}
		mgr := NewManager(ManagerOptions{
			Store:               st,
			EventBus:            bus,
			Secrets:             newMemSecretsStore(),
			TimerScheduler:      timers,
			DefaultPollInterval: 30 * time.Second,
		})
		if err := mgr.Start(ctx); err != nil {
			t.Fatalf("mgr.Start: %v", err)
		}
		defer mgr.Close(ctx)

		prev, err := mgr.PreviewArtifact(srcPath, "")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		inst, err := mgr.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             "r2a-sec-set-inst",
			ArtifactPath:           srcPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config:                 map[string]any{"feed_url": srv.URL + "/feed"},
			Secrets:                map[string]string{"api_token": "tok-old"},
		})
		if err != nil {
			t.Fatalf("Install: %v", err)
		}

		paused := make(chan struct{})
		resume := make(chan struct{})
		var hooked atomic.Bool
		mgr.SourceScheduler().beforeCommitSuccess = func(cur domain.PluginInstance, _ SourceRunSummary) {
			if cur.InstanceID == inst.InstanceID && hooked.CompareAndSwap(false, true) {
				close(paused)
				<-resume
			}
		}

		syncErrCh := make(chan error, 1)
		go func() {
			_, syncErr := mgr.SyncNow(ctx, inst.InstanceID)
			syncErrCh <- syncErr
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for beforeCommitSuccess")
		}

		// Confirm DB is currently "running" before SetPluginSecrets.
		mid, err := mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil || mid.Status != domain.PluginStatusRunning {
			t.Fatalf("expected running mid-sync, got status=%q err=%v", mid.Status, err)
		}

		if err := mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"api_token": "tok-new"}); err != nil {
			t.Fatalf("SetPluginSecrets: %v", err)
		}
		delaysBeforeResume := len(timers.snapshot())

		close(resume)
		if err := <-syncErrCh; !errors.Is(err, plugins.ErrRunExpired) {
			t.Fatalf("stale sync err = %v, want ErrRunExpired", err)
		}

		after, err := mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin after SetPluginSecrets: %v", err)
		}
		if after.Status != domain.PluginStatusIdle || after.LastErrorSummary != nil {
			t.Fatalf("instance stuck or polluted after SetPluginSecrets: status=%q err=%v", after.Status, after.LastErrorSummary)
		}
		for _, d := range timers.snapshot()[delaysBeforeResume:] {
			if d == 240*time.Second {
				t.Fatalf("stale sync armed 240s timer after SetPluginSecrets")
			}
		}
		ss := mgr.SourceScheduler()
		ss.mu.Lock()
		slot := ss.slots[inst.InstanceID]
		scheduled := slot != nil && slot.scheduled && slot.timer != nil
		ss.mu.Unlock()
		if !scheduled {
			t.Fatalf("expected scheduler timer to remain intact after SetPluginSecrets")
		}

		// Subsequent SyncNow runs cleanly with the rotated secret.
		if sum, err := mgr.SyncNow(ctx, inst.InstanceID); err != nil || sum.Committed != 1 {
			t.Fatalf("post-rotation SyncNow failed: sum=%+v err=%v", sum, err)
		}
		if got, _ := lastAuth.Load().(string); got != "Bearer tok-new" {
			t.Fatalf("expected rotated secret header, got %q", got)
		}
	})

	// 2. DeletePluginSecret before commit restores idle, AND never overwrites paused/disabled/reapproval_required.
	t.Run("delete_secret_before_commit_restores_idle_and_preserves_governance_states", func(t *testing.T) {
		for _, afterState := range []string{"idle", "paused", "disabled", "reapproval_required"} {
			t.Run(afterState, func(t *testing.T) {
				dataDir := t.TempDir()
				dbPath := filepath.Join(dataDir, "postperch.sqlite")

				var seq atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := seq.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"seq":%d}`, n)
				}))
				defer srv.Close()

				srcPath := filepath.Join(t.TempDir(), "secret-source.ts")
				if err := os.WriteFile(srcPath, buildSecretSource("postperch.r2a-sec-del", 240000), 0o600); err != nil {
					t.Fatalf("write src: %v", err)
				}

				st, err := store.Open(ctx, store.Options{DBPath: dbPath})
				if err != nil {
					t.Fatalf("store.Open: %v", err)
				}
				defer func() { _ = st.Close() }()
				bus := service.NewResourceEventBus()
				detach := bus.AttachStore(st)
				defer detach()

				mgr := NewManager(ManagerOptions{
					Store:               st,
					EventBus:            bus,
					Secrets:             newMemSecretsStore(),
					TimerScheduler:      &recordingTimerScheduler{},
					DefaultPollInterval: 30 * time.Second,
				})
				if err := mgr.Start(ctx); err != nil {
					t.Fatalf("mgr.Start: %v", err)
				}
				defer mgr.Close(ctx)

				prev, _ := mgr.PreviewArtifact(srcPath, "")
				inst, err := mgr.InstallPlugin(ctx, InstallPluginInput{
					InstanceID:             "r2a-sec-del-" + afterState,
					ArtifactPath:           srcPath,
					ExpectedArtifactSHA256: prev.ArtifactSHA256,
					ExpectedManifestHash:   prev.ManifestHash,
					Config:                 map[string]any{"feed_url": srv.URL + "/feed"},
					Secrets:                map[string]string{"api_token": "tok-old"},
				})
				if err != nil {
					t.Fatalf("Install: %v", err)
				}

				paused := make(chan struct{})
				resume := make(chan struct{})
				var hooked atomic.Bool
				mgr.SourceScheduler().beforeCommitSuccess = func(cur domain.PluginInstance, _ SourceRunSummary) {
					if cur.InstanceID == inst.InstanceID && hooked.CompareAndSwap(false, true) {
						close(paused)
						<-resume
					}
				}

				syncErrCh := make(chan error, 1)
				go func() {
					_, syncErr := mgr.SyncNow(ctx, inst.InstanceID)
					syncErrCh <- syncErr
				}()

				select {
				case <-paused:
				case <-time.After(5 * time.Second):
					t.Fatalf("timed out waiting for beforeCommitSuccess")
				}

				if err := mgr.DeletePluginSecret(ctx, inst.InstanceID, "api_token"); err != nil {
					t.Fatalf("DeletePluginSecret: %v", err)
				}

				wantStatus := domain.PluginStatusIdle
				switch afterState {
				case "paused":
					if _, err := mgr.SetPluginPaused(ctx, inst.InstanceID, true); err != nil {
						t.Fatalf("SetPluginPaused: %v", err)
					}
					wantStatus = domain.PluginStatusPaused
				case "disabled":
					if _, err := mgr.SetPluginEnabled(ctx, inst.InstanceID, false); err != nil {
						t.Fatalf("SetPluginEnabled: %v", err)
					}
					wantStatus = domain.PluginStatusDisabled
				case "reapproval_required":
					nowISO := domain.FormatUTC(time.Now().UTC())
					errSum := "tampered"
					if _, matched, err := st.PluginInstanceRecordRunStateIfMatching(ctx, inst.InstanceID, approvalExpectationFromInstance(inst), domain.PluginStatusReapprovalRequired, &nowISO, &errSum, nil); err != nil || !matched {
						t.Fatalf("mark reapproval_required: matched=%v err=%v", matched, err)
					}
					wantStatus = domain.PluginStatusReapprovalRequired
				}

				close(resume)
				if err := <-syncErrCh; !errors.Is(err, plugins.ErrRunExpired) {
					t.Fatalf("stale sync err = %v, want ErrRunExpired", err)
				}

				after, err := mgr.GetPlugin(ctx, inst.InstanceID)
				if err != nil {
					t.Fatalf("GetPlugin: %v", err)
				}
				if after.Status != wantStatus {
					t.Fatalf("after DeletePluginSecret + %s: status = %q, want %q", afterState, after.Status, wantStatus)
				}
			})
		}
	})

	// 3. If a newer generation sync takes over runningToken before the stale sync executes
	//    releaseRunningIfTokenOwner, the stale exit MUST NOT clear the newer sync's "running" status.
	t.Run("newer_sync_owning_running_token_not_cleared_by_stale_exit", func(t *testing.T) {
		dataDir := t.TempDir()
		dbPath := filepath.Join(dataDir, "postperch.sqlite")

		var seq atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := seq.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"seq":%d}`, n)
		}))
		defer srv.Close()

		srcPath := filepath.Join(t.TempDir(), "secret-source.ts")
		if err := os.WriteFile(srcPath, buildSecretSource("postperch.r2a-sec-takeover", 240000), 0o600); err != nil {
			t.Fatalf("write src: %v", err)
		}

		st, err := store.Open(ctx, store.Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()
		bus := service.NewResourceEventBus()
		detach := bus.AttachStore(st)
		defer detach()

		mgr := NewManager(ManagerOptions{
			Store:               st,
			EventBus:            bus,
			Secrets:             newMemSecretsStore(),
			TimerScheduler:      &recordingTimerScheduler{},
			DefaultPollInterval: 30 * time.Second,
		})
		if err := mgr.Start(ctx); err != nil {
			t.Fatalf("mgr.Start: %v", err)
		}
		defer mgr.Close(ctx)

		prev, _ := mgr.PreviewArtifact(srcPath, "")
		inst, err := mgr.InstallPlugin(ctx, InstallPluginInput{
			InstanceID:             "r2a-sec-takeover-inst",
			ArtifactPath:           srcPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config:                 map[string]any{"feed_url": srv.URL + "/feed"},
			Secrets:                map[string]string{"api_token": "tok-old"},
		})
		if err != nil {
			t.Fatalf("Install: %v", err)
		}

		paused := make(chan struct{})
		resume := make(chan struct{})
		var hookedCommit atomic.Bool
		var newToken uint64
		ss := mgr.SourceScheduler()
		ss.beforeCommitSuccess = func(cur domain.PluginInstance, _ SourceRunSummary) {
			if cur.InstanceID == inst.InstanceID && hookedCommit.CompareAndSwap(false, true) {
				close(paused)
				<-resume
			}
		}
		ss.beforeReleaseExpiredRunning = func(cur domain.PluginInstance, oldToken uint64) {
			// Simulate a newer-generation sync entering "running" and claiming runningToken
			// right before the stale sync attempts to release its old token.
			curGen := mgr.currentInstanceGen(cur.InstanceID)
			tok, ok := ss.markSourceRunningIfCurrent(context.Background(), cur.InstanceID, curGen, approvalExpectationFromInstance(cur))
			if !ok || tok == 0 || tok == oldToken {
				t.Errorf("expected newer sync to acquire distinct runningToken: ok=%v old=%d new=%d", ok, oldToken, tok)
			}
			newToken = tok
		}

		syncErrCh := make(chan error, 1)
		go func() {
			_, syncErr := mgr.SyncNow(ctx, inst.InstanceID)
			syncErrCh <- syncErr
		}()

		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for beforeCommitSuccess")
		}

		if err := mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"api_token": "tok-v2"}); err != nil {
			t.Fatalf("SetPluginSecrets: %v", err)
		}

		close(resume)
		if err := <-syncErrCh; !errors.Is(err, plugins.ErrRunExpired) {
			t.Fatalf("stale sync err = %v, want ErrRunExpired", err)
		}

		// Newer sync's "running" status and active token MUST remain untouched!
		after, err := mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin: %v", err)
		}
		if after.Status != domain.PluginStatusRunning {
			t.Fatalf("stale sync wrongly cleared newer sync's running status: got %q, want running", after.Status)
		}
		ss.mu.Lock()
		activeTok := ss.runningTokens[inst.InstanceID]
		ss.mu.Unlock()
		if activeTok == 0 || activeTok != newToken {
			t.Fatalf("stale sync clobbered newer runningToken: got %d, want %d", activeTok, newToken)
		}
	})
}
