package application

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
)

type fakeResolverMap map[string][]net.IPAddr

func (f fakeResolverMap) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := f[host]; ok {
		return ips, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func TestAppServiceNetworkSettingsHotReloadAppliesImmediately(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"via":"manual-proxy"}`))
	}))
	defer proxySrv.Close()

	pluginSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "test.hot-proxy",
  "name": "Hot Proxy Probe",
  "version": "1.0.0",
  "role": "source",
  "entry": "hot-proxy.js",
  "entry_lang": "js",
  "permissions": {
    "network": { "hosts": ["probe.example.test"] }
  }
}
*/
export async function testConnection() {
  const resp = host.http.request({ url: "http://probe.example.test/ping" });
  return { ok: resp.ok, status: resp.status, body: resp.body };
}
export async function sync() {
  const resp = host.http.request({ url: "http://probe.example.test/sync" });
  if (!resp.ok) throw new Error("unexpected status " + resp.status);
  return { committed: 0, deduplicated: 0 };
}
`
	pluginPath := filepath.Join(t.TempDir(), "hot-proxy.js")
	if err := os.WriteFile(pluginPath, []byte(pluginSrc), 0o600); err != nil {
		t.Fatalf("write plugin: %v", err)
	}

	svc, err := NewAppService(ctx, Options{
		Paths:              PathOptions{DataDir: t.TempDir()},
		SecretsOptions:     secrets.Options{Keychain: &memKeychain{data: map[string][]byte{}}},
		Power:              NoopPowerController{},
		Autostart:          &fakeAutostart{},
		DisableKeepRunning: true,
		PluginResolver: fakeResolverMap{
			"probe.example.test": {{IP: net.ParseIP("198.18.0.81")}},
		},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Start in direct mode with Fake-IP disabled so probe fails with ErrSSRFBlocked.
	if _, err := svc.UpdateNetworkSettings(ctx, domain.NetworkSettings{
		ProxyMode:      domain.NetworkProxyModeDirect,
		ProxyURL:       "",
		AllowTUNFakeIP: false,
	}); err != nil {
		t.Fatalf("UpdateNetworkSettings(direct): %v", err)
	}

	prev, err := svc.PreviewPlugin(pluginPath, "")
	if err != nil {
		t.Fatalf("PreviewPlugin: %v", err)
	}
	inst, err := svc.InstallPlugin(ctx, scheduler.InstallPluginInput{
		InstanceID:             "hot-proxy-1",
		DisplayName:            "Hot Proxy Probe",
		ArtifactPath:           pluginPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Paused:                 true, // keep manual-only during test
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	// 1. Direct mode -> blocked with ErrSSRFBlocked, 0 proxy hits (populates cached sandbox on SyncPluginNow).
	if _, err := svc.SyncPluginNow(ctx, inst.InstanceID); !errors.Is(err, plugins.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked in direct mode, got %v", err)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("expected 0 proxy hits in direct mode, got %d", proxyHits.Load())
	}

	// 2. Switch to manual local HTTP proxy via AppService WITHOUT restarting app -> immediate hot-reload!
	saved, err := svc.UpdateNetworkSettings(ctx, domain.NetworkSettings{
		ProxyMode:      domain.NetworkProxyModeManual,
		ProxyURL:       proxySrv.URL,
		AllowTUNFakeIP: true,
	})
	if err != nil {
		t.Fatalf("UpdateNetworkSettings(manual): %v", err)
	}
	if saved.ProxyMode != domain.NetworkProxyModeManual || saved.ProxyURL != proxySrv.URL {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}

	if _, err := svc.TestPluginConnection(ctx, inst.InstanceID); err != nil {
		t.Fatalf("TestPluginConnection after hot-reload failed: %v", err)
	}
	if _, err := svc.SyncPluginNow(ctx, inst.InstanceID); err != nil {
		t.Fatalf("SyncPluginNow after hot-reload failed: %v", err)
	}
	if proxyHits.Load() != 2 {
		t.Fatalf("expected 2 proxy hits after hot-reload (testConnection + sync), got %d", proxyHits.Load())
	}
}
