package scheduler

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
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
	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

type staticIMAPResolver map[string][]net.IPAddr

func (r staticIMAPResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := r[strings.ToLower(host)]; ok {
		return ips, nil
	}
	return nil, fmt.Errorf("unknown host %s", host)
}

func newSchedulerTestCert(t *testing.T, dnsNames ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: dnsNames[0]},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: cert}, pool
}

func startSchedulerIMAPServer(t *testing.T, cert tls.Certificate, user, pass string) (addr string, port int) {
	t.Helper()
	memSrv := imapmemserver.New()
	u := imapmemserver.NewUser(user, pass)
	memSrv.AddUser(u)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatalf("create INBOX: %v", err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memSrv.NewSession(), nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}},
		InsecureAuth: true,
	})
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = tlsLn.Close()
	})
	return rawLn.Addr().String(), rawLn.Addr().(*net.TCPAddr).Port
}

func writeIMAPTestArtifact(t *testing.T, dir, fileName, secretRef, jsBody string) string {
	t.Helper()
	manifest := fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "test.imap.binding",
  "name": "IMAP Binding Test",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "exports": ["testConnection", "sync"],
  "permissions": {
    "secrets": [%q],
    "imap": {
      "from_config_host_key": "imap_host",
      "from_config_port_key": "imap_port",
      "from_config_username_key": "imap_username",
      "secret_ref": %q,
      "require_tls": true
    }
  }
}
*/
%s
`, secretRef, secretRef, jsBody)
	p := filepath.Join(dir, fileName)
	if err := os.WriteFile(p, []byte(manifest), 0o600); err != nil {
		t.Fatalf("write artifact: %v", err)
	}
	return p
}

// TestIMAPCredentialEndpointStrongBindingAndKeychainFailure (Gate 6):
//  1. Install with password -> bound to hostA:portA -> TestPluginConnection succeeds.
//  2. Change host/port via UpdatePluginConfig without re-saving password -> blocked PRE-DIAL (0 dials to hostB) with Chinese hint.
//  3. Keychain SetSecret fails -> returns error and PRESERVES old binding (still blocked pre-dial!).
//  4. Keychain SetSecret succeeds -> refreshes binding -> TestPluginConnection succeeds against hostB!
//  5. ReauthorizePlugin changes secret_ref (SecretRef drift) -> blocked pre-dial until new secret saved.
func TestIMAPCredentialEndpointStrongBindingAndKeychainFailure(t *testing.T) {
	hostA := "imap.alpha.local"
	hostB := "imap.beta.local"
	cert, pool := newSchedulerTestCert(t, hostA, hostB)
	addrA, portA := startSchedulerIMAPServer(t, cert, "alice@alpha.local", "pw-alpha")
	addrB, portB := startSchedulerIMAPServer(t, cert, "alice@alpha.local", "pw-beta")

	var dialsToB atomic.Int64
	secStore := &toggleFailSecretsStore{base: newMemSecretsStore()}

	st, err := store.Open(context.Background(), store.Options{
		DBPath:   filepath.Join(t.TempDir(), "desktop.sqlite"),
		LeaseTTL: 4 * time.Second,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)

	mgr := NewManager(ManagerOptions{
		Store:      st,
		EventBus:   bus,
		Secrets:    secStore,
		TLSRootCAs: pool,
		Resolver: staticIMAPResolver{
			hostA: {{IP: net.ParseIP("93.184.216.34")}},
			hostB: {{IP: net.ParseIP("93.184.216.35")}},
		},
		RawDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "93.184.216.35:") {
				dialsToB.Add(1)
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addrB)
			}
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addrA)
		},
		NetworkSettings: &domain.NetworkSettings{
			ProxyMode:      domain.NetworkProxyModeDirect,
			AllowTUNFakeIP: false,
		},
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() {
		mgr.Close(context.Background())
		detach()
		bus.Wait()
		_ = st.Close()
	})

	dir := t.TempDir()
	artPath := writeIMAPTestArtifact(t, dir, "imap.js", "imap_password", `
export function testConnection() {
	const p = host.imap.poll({ mailbox: "INBOX" });
	return { ok: true, uid_validity: p.uid_validity };
}
export function sync() {
	const p = host.imap.poll({ mailbox: "INBOX" });
	return { ok: true, watermark_uid: p.watermark_uid };
}
`)
	prev, err := mgr.PreviewArtifact(artPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact: %v", err)
	}

	// 1. Install with password -> bound to hostA:portA + auto-excluded from MCP
	inst, err := mgr.InstallPlugin(context.Background(), InstallPluginInput{
		DisplayName:            "Alpha Mail",
		ArtifactPath:           prev.ArtifactPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config: map[string]any{
			"imap_host":     hostA,
			"imap_port":     portA,
			"imap_username": "alice@alpha.local",
		},
		Secrets: map[string]string{
			"imap_password": "pw-alpha",
		},
		Enabled: domain.Ptr(true),
		Paused:  true,
	})
	if err != nil {
		t.Fatalf("InstallPlugin: %v", err)
	}

	var app1 plugins.ApprovalRecord
	if err := json.Unmarshal(inst.ApprovalRecordJSON, &app1); err != nil {
		t.Fatalf("unmarshal approval: %v", err)
	}
	if !app1.IsIMAPCredentialBound() || app1.IMAPCredentialBoundEndpoint != fmt.Sprintf("%s:%d", hostA, portA) {
		t.Fatalf("expected initial credential binding to %s:%d, got %+v", hostA, portA, app1)
	}
	if _, err := mgr.TestPluginConnection(context.Background(), inst.InstanceID); err != nil {
		t.Fatalf("initial TestPluginConnection on hostA failed: %v", err)
	}

	// 2. Change host & port to hostB:portB WITHOUT re-saving password -> blocked PRE-DIAL!
	cfgB := map[string]any{
		"imap_host":     hostB,
		"imap_port":     portB,
		"imap_username": "alice@alpha.local",
	}
	derivedB, err := plugins.PreviewDerivedTargets(&prev.Manifest, cfgB)
	if err != nil {
		t.Fatalf("PreviewDerivedTargets B: %v", err)
	}
	updatedB, err := mgr.UpdatePluginConfig(context.Background(), UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     cfgB,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: derivedB.Fingerprint,
	})
	if err != nil {
		t.Fatalf("UpdatePluginConfig to hostB failed: %v", err)
	}
	var appB plugins.ApprovalRecord
	_ = json.Unmarshal(updatedB.ApprovalRecordJSON, &appB)
	if appB.IMAPCredentialBoundEndpoint != fmt.Sprintf("%s:%d", hostA, portA) {
		t.Fatalf("expected old binding preserved after config change, got %q", appB.IMAPCredentialBoundEndpoint)
	}
	if _, err := mgr.TestPluginConnection(context.Background(), inst.InstanceID); err == nil || !errors.Is(err, plugins.ErrIMAPCredentialEndpointMismatch) {
		t.Fatalf("expected ErrIMAPCredentialEndpointMismatch pre-dial, got %v", err)
	}
	if dialsToB.Load() != 0 {
		t.Fatalf("expected 0 TCP dials to hostB when credential binding mismatched, got %d", dialsToB.Load())
	}

	// 3. Keychain SetSecret fails -> MUST NOT update IMAPCredentialBoundEndpoint!
	secStore.failSet.Store(true)
	if err := mgr.SetPluginSecrets(context.Background(), inst.InstanceID, map[string]string{"imap_password": "pw-beta"}); err == nil {
		t.Fatal("expected SetPluginSecrets to fail when Keychain write fails")
	}
	secStore.failSet.Store(false)
	afterFail, _ := mgr.GetPlugin(context.Background(), inst.InstanceID)
	var appAfterFail plugins.ApprovalRecord
	_ = json.Unmarshal(afterFail.ApprovalRecordJSON, &appAfterFail)
	if appAfterFail.IMAPCredentialBoundEndpoint != fmt.Sprintf("%s:%d", hostA, portA) {
		t.Fatalf("Keychain failure MUST preserve old binding, got %q", appAfterFail.IMAPCredentialBoundEndpoint)
	}
	if _, err := mgr.TestPluginConnection(context.Background(), inst.InstanceID); !errors.Is(err, plugins.ErrIMAPCredentialEndpointMismatch) {
		t.Fatalf("expected still blocked after failed Keychain write, got %v", err)
	}
	if dialsToB.Load() != 0 {
		t.Fatalf("expected still 0 dials to hostB after failed Keychain write, got %d", dialsToB.Load())
	}

	// 4. Keychain SetSecret succeeds -> binding refreshes -> TestPluginConnection succeeds on hostB!
	if err := mgr.SetPluginSecrets(context.Background(), inst.InstanceID, map[string]string{"imap_password": "pw-beta"}); err != nil {
		t.Fatalf("SetPluginSecrets to hostB failed: %v", err)
	}
	if _, err := mgr.TestPluginConnection(context.Background(), inst.InstanceID); err != nil {
		t.Fatalf("TestPluginConnection after rebinding secret failed: %v", err)
	}
	if dialsToB.Load() == 0 {
		t.Fatal("expected real dial to hostB after rebinding secret")
	}

	// 5. SecretRef drift across ReauthorizePlugin -> old IMAPCredentialBoundSecretRef mismatches -> blocked pre-dial!
	dialsBeforeDrift := dialsToB.Load()
	artPath2 := writeIMAPTestArtifact(t, dir, "imap-v2.js", "imap_app_token", `
export function testConnection() {
	const p = host.imap.poll({ mailbox: "INBOX" });
	return { ok: true, uid_validity: p.uid_validity };
}
export function sync() { return { ok: true }; }
`)
	prev2, err := mgr.PreviewArtifact(artPath2, "")
	if err != nil {
		t.Fatalf("PreviewArtifact v2: %v", err)
	}
	if _, err := mgr.ReauthorizePlugin(context.Background(), ReauthorizePluginInput{
		InstanceID:             inst.InstanceID,
		NewArtifactPath:        prev2.ArtifactPath,
		ExpectedArtifactSHA256: prev2.ArtifactSHA256,
		ExpectedManifestHash:   prev2.ManifestHash,
	}); err != nil {
		t.Fatalf("ReauthorizePlugin v2: %v", err)
	}
	// Even if someone sets the secret directly in raw store without going through SetPluginSecrets,
	// approval's IMAPCredentialBoundSecretRef is still "imap_password" != "imap_app_token" -> blocked pre-dial!
	_ = secStore.Set(pluginSecretKey(inst.InstanceID, "imap_app_token"), []byte("pw-beta"))
	if _, err := mgr.TestPluginConnection(context.Background(), inst.InstanceID); !errors.Is(err, plugins.ErrIMAPCredentialEndpointMismatch) {
		t.Fatalf("expected SecretRef drift to fail pre-dial with ErrIMAPCredentialEndpointMismatch, got %v", err)
	}
	if dialsToB.Load() != dialsBeforeDrift {
		t.Fatalf("expected 0 new dials on SecretRef drift, got %d", dialsToB.Load()-dialsBeforeDrift)
	}
}

// TestIMAPDisableAndManagerCloseStalledDisconnectZeroTeardownWrites (Gate 3 via Manager):
// Verifies SetPluginEnabled(false) and Manager.Close abort a stalled IMAP read in <= 1s with 0 teardown bytes written.
func TestIMAPDisableAndManagerCloseStalledDisconnectZeroTeardownWrites(t *testing.T) {
	for _, action := range []string{"disable", "close"} {
		t.Run(action, func(t *testing.T) {
			host := "imap.stall-mgr.local"
			cert, pool := newSchedulerTestCert(t, host)

			inStall := make(chan struct{})
			var teardownPhase atomic.Bool
			var bytesAfterCancel atomic.Int64

			rawLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			t.Cleanup(func() { _ = rawLn.Close() })

			go func() {
				rawConn, aErr := rawLn.Accept()
				if aErr != nil {
					return
				}
				defer rawConn.Close()
				counted := &schedAfterFlagConn{Conn: rawConn, flag: &teardownPhase, afterBytes: &bytesAfterCancel}
				tlsConn := tls.Server(counted, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				_, _ = tlsConn.Write([]byte("* OK ready\r\n"))
				br := bufio.NewReader(tlsConn)
				for {
					line, rErr := br.ReadString('\n')
					if rErr != nil {
						return
					}
					parts := strings.SplitN(strings.TrimSpace(line), " ", 2)
					if len(parts) < 2 {
						continue
					}
					tag, cmd := parts[0], strings.ToUpper(parts[1])
					switch {
					case strings.HasPrefix(cmd, "CAPABILITY"):
						_, _ = tlsConn.Write([]byte("* CAPABILITY IMAP4rev1\r\n" + tag + " OK CAPABILITY\r\n"))
					case strings.HasPrefix(cmd, "LOGIN "):
						_, _ = tlsConn.Write([]byte(tag + " OK LOGIN\r\n"))
					case strings.HasPrefix(cmd, "EXAMINE "):
						close(inStall)
						buf := make([]byte, 512)
						for {
							if _, err := tlsConn.Read(buf); err != nil {
								return
							}
						}
					}
				}
			}()

			st, err := store.Open(context.Background(), store.Options{DBPath: filepath.Join(t.TempDir(), "desktop.sqlite")})
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			bus := service.NewResourceEventBus()
			detach := bus.AttachStore(st)
			mgr := NewManager(ManagerOptions{
				Store:      st,
				EventBus:   bus,
				Secrets:    newMemSecretsStore(),
				TLSRootCAs: pool,
				Resolver:   staticIMAPResolver{host: {{IP: net.ParseIP("93.184.216.34")}}},
				RawDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, rawLn.Addr().String())
				},
				NetworkSettings: &domain.NetworkSettings{ProxyMode: domain.NetworkProxyModeDirect},
			})
			_ = mgr.Start(context.Background())
			t.Cleanup(func() {
				mgr.Close(context.Background())
				detach()
				bus.Wait()
				_ = st.Close()
			})

			artPath := writeIMAPTestArtifact(t, t.TempDir(), "stall.js", "imap_password", `
export function testConnection() { return host.imap.poll({ mailbox: "INBOX" }); }
export function sync() { return host.imap.poll({ mailbox: "INBOX" }); }
`)
			prev, err := mgr.PreviewArtifact(artPath, "")
			if err != nil {
				t.Fatalf("PreviewArtifact: %v", err)
			}
			inst, err := mgr.InstallPlugin(context.Background(), InstallPluginInput{
				ArtifactPath:           prev.ArtifactPath,
				ExpectedArtifactSHA256: prev.ArtifactSHA256,
				ExpectedManifestHash:   prev.ManifestHash,
				Config:                 map[string]any{"imap_host": host, "imap_port": 993, "imap_username": "u@test.com"},
				Secrets:                map[string]string{"imap_password": "pw"},
				Enabled:                domain.Ptr(true),
				Paused:                 true,
			})
			if err != nil {
				t.Fatalf("InstallPlugin: %v", err)
			}

			doneCh := make(chan error, 1)
			go func() {
				_, runErr := mgr.TestPluginConnection(context.Background(), inst.InstanceID)
				doneCh <- runErr
			}()

			select {
			case <-inStall:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for stalled EXAMINE")
			}

			teardownPhase.Store(true)
			start := time.Now()
			if action == "disable" {
				if _, err := mgr.SetPluginEnabled(context.Background(), inst.InstanceID, false); err != nil {
					t.Fatalf("SetPluginEnabled(false): %v", err)
				}
			} else {
				mgr.Close(context.Background())
			}

			select {
			case runErr := <-doneCh:
				if runErr == nil {
					t.Fatal("expected error when aborted")
				}
				if time.Since(start) > time.Second {
					t.Fatalf("expected disconnect in <= 1s, took %v", time.Since(start))
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s did not abort stalled IMAP call within 3s", action)
			}

			time.Sleep(50 * time.Millisecond)
			if got := bytesAfterCancel.Load(); got != 0 {
				t.Fatalf("R01 violation on %s: expected 0 bytes written in teardown, got %d", action, got)
			}
		})
	}
}

type schedAfterFlagConn struct {
	net.Conn
	flag       *atomic.Bool
	afterBytes *atomic.Int64
}

func (c *schedAfterFlagConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.flag.Load() {
		c.afterBytes.Add(int64(n))
	}
	return n, err
}
