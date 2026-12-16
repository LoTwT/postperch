package store

import (
	"context"
	"database/sql"
	"path/filepath"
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
