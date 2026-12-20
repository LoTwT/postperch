package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	_ "modernc.org/sqlite"
)

func TestNetworkSettingsPersistenceValidationAndSchemaV2Upgrade(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Fresh DB returns defaults and persists validated updates across reopen.
	dbPath := filepath.Join(t.TempDir(), "settings.sqlite")
	st, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open fresh: %v", err)
	}

	got, err := st.GetNetworkSettings(ctx)
	if err != nil {
		t.Fatalf("GetNetworkSettings(default): %v", err)
	}
	if got.ProxyMode != domain.NetworkProxyModeSystem || got.ProxyURL != "" || !got.AllowTUNFakeIP {
		t.Fatalf("unexpected default network settings: %+v", got)
	}

	// Reject invalid manual proxy URLs (including user:pass@, whitespace, missing port, invalid scheme).
	badInputs := []domain.NetworkSettings{
		{ProxyMode: "invalid", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: "", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: "http://user:pass@127.0.0.1:7890", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: "socks5://alice@127.0.0.1:7891", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeDirect, ProxyURL: "http://user:secret@127.0.0.1:7890", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: "http://127.0.0.1:7890\n", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: " http://127.0.0.1:7890", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: "ftp://127.0.0.1:7890", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: "http://127.0.0.1", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: "http://127.0.0.1:99999", AllowTUNFakeIP: true},
		{ProxyMode: domain.NetworkProxyModeManual, ProxyURL: "http://127.0.0.1:7890/path?token=1", AllowTUNFakeIP: true},
	}
	for _, in := range badInputs {
		if _, err := st.SetNetworkSettings(ctx, in); err == nil {
			t.Errorf("SetNetworkSettings(%+v) succeeded, want validation error", in)
		}
	}

	// Save valid manual socks5h settings.
	saved, err := st.SetNetworkSettings(ctx, domain.NetworkSettings{
		ProxyMode:      domain.NetworkProxyModeManual,
		ProxyURL:       "SOCKS5H://127.0.0.1:7891",
		AllowTUNFakeIP: false,
	})
	if err != nil {
		t.Fatalf("SetNetworkSettings(valid): %v", err)
	}
	if saved.ProxyMode != domain.NetworkProxyModeManual || saved.ProxyURL != "socks5h://127.0.0.1:7891" || saved.AllowTUNFakeIP {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify persistence.
	st2, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	reloaded, err := st2.GetNetworkSettings(ctx)
	if err != nil {
		t.Fatalf("GetNetworkSettings(reloaded): %v", err)
	}
	if reloaded != saved {
		t.Fatalf("reloaded = %+v, want %+v", reloaded, saved)
	}

	// 2. Transactional upgrade from Desktop v2 -> v3 creates app_settings cleanly.
	v2Path := filepath.Join(t.TempDir(), "v2.sqlite")
	rawDB, err := sql.Open("sqlite", v2Path)
	if err != nil {
		t.Fatalf("sql.Open v2: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, desktopSchemaV1SQL+desktopSchemaV1ToV2SQL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v2 schema: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, "PRAGMA application_id = 1347437617; PRAGMA user_version = 2;"); err != nil {
		_ = rawDB.Close()
		t.Fatalf("set v2 pragmas: %v", err)
	}
	_ = rawDB.Close()

	upgraded, err := Open(ctx, Options{DBPath: v2Path})
	if err != nil {
		t.Fatalf("Open v2 upgrade: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	var ver int
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil {
		t.Fatalf("read upgraded user_version: %v", err)
	}
	if ver != SupportedSchemaVersion {
		t.Fatalf("upgraded user_version = %d, want %d", ver, SupportedSchemaVersion)
	}
	def, err := upgraded.GetNetworkSettings(ctx)
	if err != nil || def != domain.DefaultNetworkSettings() {
		t.Fatalf("upgraded default network settings = (%+v, %v)", def, err)
	}
}

func TestValidateManualProxyURLIncompleteInputsNoPanic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st, err := Open(ctx, Options{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	incompleteInputs := []string{
		"http:",
		"http:/",
		"https:",
		"https:/",
		"socks5:",
		"socks5:/",
		"socks5h:",
		"socks5h:/",
		"://",
		"http://",
		"HTTP:/127.0.0.1:7890",
	}
	for _, raw := range incompleteInputs {
		if _, err := domain.ValidateManualProxyURL(raw); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Errorf("ValidateManualProxyURL(%q) = %v, want ErrCodeInvalidArgument", raw, err)
		}
		if _, err := st.SetNetworkSettings(ctx, domain.NetworkSettings{
			ProxyMode:      domain.NetworkProxyModeManual,
			ProxyURL:       raw,
			AllowTUNFakeIP: true,
		}); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Errorf("SetNetworkSettings(%q) = %v, want ErrCodeInvalidArgument", raw, err)
		}
	}
}

// TestIMAPRestoreAndUpgradeReauthDefaultMCPExclusion (P1-2):
//  1. Restoring a tombstoned IMAP source that had MCP explicitly enabled before uninstall
//     MUST atomically restore it to default hidden in mcp_excluded_source_keys.
//  2. Upgrading/reauthorizing a non-IMAP source plugin to newly declare permissions.imap
//     MUST atomically add its bound active source_key to mcp_excluded_source_keys.
//  3. Ordinary upgrade/reauthorization of an already-IMAP source plugin MUST NOT overwrite
//     a user's explicit opt-in MCP visibility preference.
func TestIMAPRestoreAndUpgradeReauthDefaultMCPExclusion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	st, err := Open(ctx, Options{DBPath: filepath.Join(t.TempDir(), "p1_2.sqlite")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	imapManifestV1 := json.RawMessage(`{"schema_version":1,"id":"official.imap","name":"IMAP","version":"1.0.0","role":"source","entry_lang":"ts","exports":["sync"],"permissions":{"secrets":["imap_password"],"imap":{"from_config_host_key":"imap_host","from_config_port_key":"imap_port","from_config_username_key":"imap_username","secret_ref":"imap_password","require_tls":true}}}`)
	imapManifestV2 := json.RawMessage(`{"schema_version":1,"id":"official.imap","name":"IMAP","version":"1.1.0","role":"source","entry_lang":"ts","exports":["sync"],"permissions":{"secrets":["imap_password"],"imap":{"from_config_host_key":"imap_host","from_config_port_key":"imap_port","from_config_username_key":"imap_username","secret_ref":"imap_password","require_tls":true}}}`)
	nonIMAPManifest := json.RawMessage(`{"schema_version":1,"id":"custom.hybrid","name":"Hybrid","version":"1.0.0","role":"source","entry_lang":"ts","exports":["sync"],"permissions":{"network":{"hosts":["feeds.example.com"]}}}`)
	hybridIMAPManifest := json.RawMessage(`{"schema_version":1,"id":"custom.hybrid","name":"Hybrid","version":"2.0.0","role":"source","entry_lang":"ts","exports":["sync"],"permissions":{"network":{"hosts":["feeds.example.com"]},"secrets":["imap_password"],"imap":{"from_config_host_key":"imap_host","from_config_port_key":"imap_port","from_config_username_key":"imap_username","secret_ref":"imap_password","require_tls":true}}}`)
	dummyApproval := json.RawMessage(`{"artifact_hash":"aaa","manifest_hash":"bbb"}`)

	// Scenario 1: IMAP source enable MCP -> uninstall (tombstoned) -> reinstall restoring source_key -> hidden again!
	_, tok1, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "imap-inst-1",
		PluginID:             "official.imap",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Work Inbox",
		ArtifactPath:         "/tmp/imap.ts",
		ApprovedSHA256:       "sha-v1",
		ApprovedManifestJSON: imapManifestV1,
		ApprovalRecordJSON:   dummyApproval,
	}, nil)
	if err != nil {
		t.Fatalf("ReserveInstall imap-inst-1: %v", err)
	}
	if _, _, err := st.PluginInstanceActivateWithSourceAndTarget(ctx, "imap-inst-1", tok1, true, false, "", nil); err != nil {
		t.Fatalf("Activate imap-inst-1: %v", err)
	}
	excluded, err := st.GetMCPExcludedSourceKeys(ctx)
	if err != nil || !slices.Contains(excluded, "imap-inst-1") {
		t.Fatalf("expected new imap-inst-1 excluded, got %v (err=%v)", excluded, err)
	}

	// User explicitly exposes imap-inst-1 to MCP, then uninstalls it.
	if _, err := st.SetSourceMCPExcluded(ctx, "imap-inst-1", false); err != nil {
		t.Fatalf("SetSourceMCPExcluded(false): %v", err)
	}
	if err := st.PluginInstanceDelete(ctx, "imap-inst-1"); err != nil {
		t.Fatalf("PluginInstanceDelete(imap-inst-1): %v", err)
	}

	// Reinstall as imap-inst-2 restoring tombstoned source_key "imap-inst-1".
	_, tok2, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "imap-inst-2",
		PluginID:             "official.imap",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Work Inbox Restored",
		ArtifactPath:         "/tmp/imap.ts",
		ApprovedSHA256:       "sha-v1",
		ApprovedManifestJSON: imapManifestV1,
		ApprovalRecordJSON:   dummyApproval,
	}, nil)
	if err != nil {
		t.Fatalf("ReserveInstall imap-inst-2: %v", err)
	}
	if _, _, err := st.PluginInstanceActivateWithSourceAndTarget(ctx, "imap-inst-2", tok2, true, false, "imap-inst-1", nil); err != nil {
		t.Fatalf("Activate restore imap-inst-1: %v", err)
	}
	excluded, err = st.GetMCPExcludedSourceKeys(ctx)
	if err != nil || !slices.Contains(excluded, "imap-inst-1") {
		t.Fatalf("restoring tombstoned IMAP source must re-exclude source_key imap-inst-1, got %v (err=%v)", excluded, err)
	}

	// Scenario 3: Already-IMAP source explicitly allowed by user -> ordinary IMAP upgrade MUST preserve preference.
	if _, err := st.SetSourceMCPExcluded(ctx, "imap-inst-1", false); err != nil {
		t.Fatalf("SetSourceMCPExcluded(imap-inst-1, false): %v", err)
	}
	if _, err := st.PluginInstanceUpdateApproval(ctx, "imap-inst-2", "sha-v2", imapManifestV2, dummyApproval, ""); err != nil {
		t.Fatalf("PluginInstanceUpdateApproval ordinary IMAP upgrade: %v", err)
	}
	excluded, err = st.GetMCPExcludedSourceKeys(ctx)
	if err != nil || slices.Contains(excluded, "imap-inst-1") {
		t.Fatalf("ordinary IMAP upgrade must NOT overwrite user's explicit MCP visibility opt-in, got %v (err=%v)", excluded, err)
	}

	// Scenario 2: Non-IMAP source (visible by default) -> upgrade reauth adding permissions.imap -> auto-excluded!
	_, tokH, err := st.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "hybrid-inst-1",
		PluginID:             "custom.hybrid",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Hybrid Source",
		ArtifactPath:         "/tmp/hybrid.ts",
		ApprovedSHA256:       "sha-h1",
		ApprovedManifestJSON: nonIMAPManifest,
		ApprovalRecordJSON:   dummyApproval,
	}, nil)
	if err != nil {
		t.Fatalf("ReserveInstall hybrid-inst-1: %v", err)
	}
	if _, _, err := st.PluginInstanceActivateWithSourceAndTarget(ctx, "hybrid-inst-1", tokH, true, false, "", nil); err != nil {
		t.Fatalf("Activate hybrid-inst-1: %v", err)
	}
	excluded, err = st.GetMCPExcludedSourceKeys(ctx)
	if err != nil || slices.Contains(excluded, "hybrid-inst-1") {
		t.Fatalf("non-IMAP source should be visible initially, got %v (err=%v)", excluded, err)
	}

	if _, err := st.PluginInstanceUpdateApproval(ctx, "hybrid-inst-1", "sha-h2", hybridIMAPManifest, dummyApproval, ""); err != nil {
		t.Fatalf("PluginInstanceUpdateApproval adding permissions.imap: %v", err)
	}
	excluded, err = st.GetMCPExcludedSourceKeys(ctx)
	if err != nil || !slices.Contains(excluded, "hybrid-inst-1") {
		t.Fatalf("upgrade reauth introducing permissions.imap must auto-exclude hybrid-inst-1, got %v (err=%v)", excluded, err)
	}
}
