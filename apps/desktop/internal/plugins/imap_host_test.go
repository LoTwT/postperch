package plugins

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// newTestIMAPCert generates an ephemeral self-signed TLS certificate valid for the given DNS hostnames.
// Tests inject rootPool via SandboxOptions.TLSRootCAs / NetworkPolicy.TLSRootCAs so TLS verification
// stays strictly enabled (never InsecureSkipVerify).
func newTestIMAPCert(t *testing.T, dnsNames ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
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
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        cert,
	}, pool
}

type imapMemHarness struct {
	memSrv       *imapmemserver.Server
	user         *imapmemserver.User
	imapSrv      *imapserver.Server
	listener     net.Listener
	addr         string
	host         string
	port         int
	rootPool     *x509.CertPool
	transcriptMu sync.Mutex
	transcript   []string
}

func startIMAPMemHarness(t *testing.T, host, username, password string) *imapMemHarness {
	t.Helper()
	cert, pool := newTestIMAPCert(t, host)
	memSrv := imapmemserver.New()
	user := imapmemserver.NewUser(username, password)
	memSrv.AddUser(user)
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatalf("create INBOX: %v", err)
	}

	h := &imapMemHarness{
		memSrv:   memSrv,
		user:     user,
		host:     host,
		rootPool: pool,
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
	recLn := &recordingListener{
		Listener: tlsLn,
		onLine: func(line string) {
			h.transcriptMu.Lock()
			h.transcript = append(h.transcript, line)
			h.transcriptMu.Unlock()
		},
	}

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memSrv.NewSession(), nil, nil
		},
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
		},
		// The underlying listener is tls.NewListener (wrapped by recordingListener for transcript capture),
		// so TLS 1.2+ is strictly enforced on the wire even though recordingConn hides *tls.Conn from imapserver.
		InsecureAuth: true,
	})
	h.imapSrv = srv
	h.listener = recLn
	h.addr = rawLn.Addr().String()
	h.port = rawLn.Addr().(*net.TCPAddr).Port

	go func() {
		_ = srv.Serve(recLn)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = recLn.Close()
	})
	return h
}

func (h *imapMemHarness) appendMessage(t *testing.T, mailbox string, raw string, date time.Time) imap.UID {
	t.Helper()
	data, err := h.user.Append(mailbox, &memLiteralReader{r: bytes.NewReader([]byte(raw)), size: int64(len(raw))}, &imap.AppendOptions{
		Time: date,
	})
	if err != nil {
		t.Fatalf("append message to %s: %v", mailbox, err)
	}
	return data.UID
}

func (h *imapMemHarness) getTranscript() []string {
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	out := make([]string, len(h.transcript))
	copy(out, h.transcript)
	return out
}

func (h *imapMemHarness) resetTranscript() {
	h.transcriptMu.Lock()
	h.transcript = nil
	h.transcriptMu.Unlock()
}

type memLiteralReader struct {
	r    *bytes.Reader
	size int64
}

func (m *memLiteralReader) Read(p []byte) (int, error) { return m.r.Read(p) }
func (m *memLiteralReader) Size() int64                { return m.size }

type recordingListener struct {
	net.Listener
	onLine func(string)
}

func (l *recordingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &recordingConn{Conn: conn, onLine: l.onLine}, nil
}

type recordingConn struct {
	net.Conn
	onLine func(string)
	mu     sync.Mutex
	buf    bytes.Buffer
}

func (c *recordingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.onLine != nil {
		c.mu.Lock()
		c.buf.Write(p[:n])
		for {
			b := c.buf.Bytes()
			idx := bytes.IndexByte(b, '\n')
			if idx < 0 {
				break
			}
			line := strings.TrimRight(string(b[:idx]), "\r\n")
			c.buf.Next(idx + 1)
			c.onLine(line)
		}
		c.mu.Unlock()
	}
	return n, err
}

func newTestIMAPManifest() *Manifest {
	return &Manifest{
		SchemaVersion: 1,
		ID:            "official.imap-test",
		Name:          "IMAP Test Source",
		Version:       "1.0.0",
		Role:          RoleSource,
		EntryLang:     "js",
		Exports:       []string{"testConnection", "sync"},
		Permissions: ManifestPermissions{
			Secrets: []string{"imap_password"},
			IMAP: &IMAPPermissions{
				FromConfigHostKey:     "imap_host",
				FromConfigPortKey:     "imap_port",
				FromConfigUsernameKey: "imap_username",
				SecretRef:             "imap_password",
				RequireTLS:            true,
			},
		},
	}
}

func buildTestIMAPSandbox(
	t *testing.T,
	jsSource string,
	host string,
	port int,
	username string,
	password string,
	rootPool *x509.CertPool,
	rawAddr string,
	extraOpts func(*SandboxOptions),
) *Sandbox {
	t.Helper()
	m := newTestIMAPManifest()
	cfg := map[string]any{
		"imap_host":     host,
		"imap_port":     port,
		"imap_username": username,
	}
	srcBytes := []byte(jsSource)
	approval, err := NewApprovalRecord(m, srcBytes, cfg, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	approval.BindIMAPCredential(*approval.ApprovedIMAPEndpoint)

	sec := newStaticSecretProvider(map[string]string{
		"imap_password": password,
	})
	opts := SandboxOptions{
		InstanceID:     "imap-inst-1",
		Manifest:       m,
		Source:         srcBytes,
		Approval:       approval,
		Config:         cfg,
		SecretProvider: sec,
		Resolver: staticResolver{
			host: {{IP: net.ParseIP("93.184.216.34")}},
		},
		TLSRootCAs: rootPool,
		RawDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, rawAddr)
		},
		ProxyMode: domain.NetworkProxyModeDirect,
	}
	if extraOpts != nil {
		extraOpts(&opts)
	}
	sb, err := NewSandbox(opts)
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	t.Cleanup(func() { sb.Close() })
	return sb
}

type staticSecretProvider struct {
	vals map[string]string
}

func newStaticSecretProvider(m map[string]string) *staticSecretProvider {
	return &staticSecretProvider{vals: m}
}

func (p *staticSecretProvider) GetSecret(_ context.Context, _, ref string) (string, error) {
	v, ok := p.vals[ref]
	if !ok {
		return "", ErrSecretNotFound
	}
	return v, nil
}

// --- Manifest & Backend Config Validation Tests ---

func TestIMAPManifestAndConfigValidation(t *testing.T) {
	// 1. RoleTarget cannot declare permissions.imap
	targetManifest := newTestIMAPManifest()
	targetManifest.Role = RoleTarget
	targetManifest.Exports = []string{"deliver"}
	if err := targetManifest.Validate(); err == nil {
		t.Fatal("expected RoleTarget with permissions.imap to be rejected")
	}

	// 2. require_tls must be true
	noTLS := newTestIMAPManifest()
	noTLS.Permissions.IMAP.RequireTLS = false
	if err := noTLS.Validate(); err == nil {
		t.Fatal("expected require_tls=false to be rejected")
	}

	// 3. secret_ref must be in secrets and NOT in optional_secrets
	missingSecret := newTestIMAPManifest()
	missingSecret.Permissions.Secrets = nil
	if err := missingSecret.Validate(); err == nil {
		t.Fatal("expected undeclared secret_ref to be rejected")
	}

	optSecret := newTestIMAPManifest()
	optSecret.Permissions.OptionalSecrets = []string{"imap_password"}
	if err := optSecret.Validate(); err == nil {
		t.Fatal("expected secret_ref in optional_secrets to be rejected")
	}

	// 4. Unknown fields allow_starttls / allow_loopback_config must be rejected by strict JSON parser
	badJSONs := []string{
		`{"id":"x","name":"x","version":"1.0.0","role":"source","exports":["sync"],"permissions":{"secrets":["p"],"imap":{"from_config_host_key":"h","from_config_port_key":"pt","from_config_username_key":"u","secret_ref":"p","require_tls":true,"allow_starttls":true}}}`,
		`{"id":"x","name":"x","version":"1.0.0","role":"source","exports":["sync"],"permissions":{"secrets":["p"],"imap":{"from_config_host_key":"h","from_config_port_key":"pt","from_config_username_key":"u","secret_ref":"p","require_tls":true,"allow_loopback_config":true}}}`,
	}
	for _, raw := range badJSONs {
		if _, err := ParseManifestJSON([]byte(raw)); err == nil {
			t.Fatalf("expected strict manifest parser to reject forbidden field in %s", raw)
		}
	}

	// 5. Backend config validation: host, port, username
	badHosts := []string{"", "   ", "imaps://mail.example.com", "mail.example.com:993", "mail.example.com/inbox", "127.0.0.1", "198.18.0.1", "[::1]", "1.1.1.1", "bad\r\nhost.com"}
	for _, h := range badHosts {
		if _, err := ValidateIMAPHost(h); err == nil {
			t.Fatalf("expected invalid IMAP host %q to be rejected", h)
		}
	}
	if got, err := ValidateIMAPHost("  IMAP.Example.COM. "); err != nil || got != "imap.example.com" {
		t.Fatalf("expected normalized imap.example.com, got (%q, %v)", got, err)
	}

	for _, p := range []any{0, -1, 65536, 993.5, "993", true} {
		if _, err := ValidateIMAPPort(p); err == nil {
			t.Fatalf("expected invalid IMAP port %#v to be rejected", p)
		}
	}
	if _, err := ValidateIMAPPort(nil); err == nil {
		t.Fatal("expected nil port rejected by ValidateIMAPPort")
	}
	if got, err := ValidateIMAPPort(float64(1993)); err != nil || got != 1993 {
		t.Fatalf("expected port 1993, got (%d, %v)", got, err)
	}
	if ep, _, err := ResolveIMAPConfig(newTestIMAPManifest(), map[string]any{
		"imap_host":     "imap.example.com",
		"imap_username": "alice@example.com",
	}); err != nil || ep.Port != DefaultIMAPPort {
		t.Fatalf("expected default port 993 when omitted in config, got (%+v, %v)", ep, err)
	}

	for _, u := range []string{"", "   ", "a\rb", "a\nb", "a\x00b", strings.Repeat("x", 257)} {
		if _, err := ValidateIMAPUsername(u); err == nil {
			t.Fatalf("expected invalid IMAP username %q to be rejected", u)
		}
	}

	// 6. Derived fingerprint changes when host or port changes, and UpdateApprovalDerivedTargets preserves credential binding
	m := newTestIMAPManifest()
	src := []byte(`export function sync(){}`)
	cfg1 := map[string]any{"imap_host": "imap.alpha.test", "imap_port": 993, "imap_username": "alice@alpha.test"}
	cfg2 := map[string]any{"imap_host": "imap.beta.test", "imap_port": 993, "imap_username": "alice@alpha.test"}
	p1, err := PreviewDerivedTargets(m, cfg1)
	if err != nil {
		t.Fatalf("PreviewDerivedTargets 1: %v", err)
	}
	p2, err := PreviewDerivedTargets(m, cfg2)
	if err != nil {
		t.Fatalf("PreviewDerivedTargets 2: %v", err)
	}
	if p1.Fingerprint == p2.Fingerprint {
		t.Fatal("expected derived fingerprint to change when IMAP host changes")
	}
	app1, err := NewApprovalRecord(m, src, cfg1, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	app1.BindIMAPCredential(*app1.ApprovedIMAPEndpoint)
	if err := VerifyApproval(m, src, cfg2, app1); !errors.Is(err, ErrDerivedHostNotAuthorized) {
		t.Fatalf("expected ErrDerivedHostNotAuthorized when host changed without approval, got %v", err)
	}
	app2, err := UpdateApprovalDerivedTargets(m, src, cfg2, app1, time.Now().UTC())
	if err != nil {
		t.Fatalf("UpdateApprovalDerivedTargets: %v", err)
	}
	if app2.IMAPCredentialBoundEndpoint != "imap.alpha.test:993" {
		t.Fatalf("expected old credential binding preserved, got %q", app2.IMAPCredentialBoundEndpoint)
	}
	if app2.IsIMAPCredentialBound() {
		t.Fatal("expected IsIMAPCredentialBound == false after host changed without re-saving password")
	}
}

// --- Gate 1: Watermark Init & Incremental Poll 6 Scenarios + Surface Visibility ---

func TestIMAPPollScenariosAndExposureLevels(t *testing.T) {
	host := "imap.gate1.test"
	h := startIMAPMemHarness(t, host, "alice@gate1.test", "s3cr3t-pass!")

	// Also create an extra non-ASCII mailbox to verify Modified UTF-7 decoding in listMailboxes.
	if err := h.user.Create("工作邮件", nil); err != nil {
		t.Fatalf("create unicode mailbox: %v", err)
	}

	js := `
	export function testConnection() {
		const hasList = typeof host.imap.listMailboxes === "function";
		const hasPoll = typeof host.imap.poll === "function";
		const hasFetch = typeof host.imap.fetchMessages === "function";
		const boxes = host.imap.listMailboxes();
		const p = host.imap.poll({ mailbox: "INBOX" });
		return { hasList, hasPoll, hasFetch, boxes, poll: p };
	}
	export function sync(ctx) {
		const hasList = typeof host.imap.listMailboxes === "function";
		const hasPoll = typeof host.imap.poll === "function";
		const hasFetch = typeof host.imap.fetchMessages === "function";
		const p = host.imap.poll(ctx.pollOpts || { mailbox: "INBOX" });
		return { hasList, hasPoll, hasFetch, poll: p };
	}
	`
	sb := buildTestIMAPSandbox(t, js, host, h.port, "alice@gate1.test", "s3cr3t-pass!", h.rootPool, h.addr, nil)

	// Exposure check + Scenario 1a: Empty mailbox init -> uids:[], watermark_uid: 0
	tcResRaw, err := sb.Call(context.Background(), "testConnection", map[string]any{})
	if err != nil {
		t.Fatalf("testConnection failed: %v", err)
	}
	tcRes := mustJSONMap(t, tcResRaw)
	if tcRes["hasList"] != true || tcRes["hasPoll"] != true || tcRes["hasFetch"] != false {
		t.Fatalf("unexpected testConnection exposure: %#v", tcRes)
	}
	boxes := tcRes["boxes"].([]any)
	foundUnicode := false
	for _, b := range boxes {
		if b.(map[string]any)["name"] == "工作邮件" {
			foundUnicode = true
		}
	}
	if !foundUnicode {
		t.Fatalf("expected Modified UTF-7 decoded mailbox 工作邮件 in %#v", boxes)
	}
	pollEmpty := tcRes["poll"].(map[string]any)
	if len(pollEmpty["uids"].([]any)) != 0 || toInt64(pollEmpty["watermark_uid"]) != 0 {
		t.Fatalf("Scenario 1a empty init mismatch: %#v", pollEmpty)
	}

	// Scenario 1a continued: UID 1 arrives after empty init (last_uid=0); explicit after_uid:0 MUST NOT miss UID 1!
	uid1 := h.appendMessage(t, "INBOX", "From: a@test.com\r\nSubject: First\r\nDate: Mon, 01 Jan 2026 10:00:00 +0000\r\n\r\nHello 1", time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC))
	if uid1 != 1 {
		t.Fatalf("expected first UID to be 1, got %d", uid1)
	}
	sync1Raw, err := sb.Call(context.Background(), "sync", map[string]any{
		"pollOpts": map[string]any{"mailbox": "INBOX", "after_uid": 0, "limit": 50},
	})
	if err != nil {
		t.Fatalf("sync after_uid=0 failed: %v", err)
	}
	sync1 := mustJSONMap(t, sync1Raw)
	if sync1["hasList"] != false || sync1["hasPoll"] != true || sync1["hasFetch"] != true {
		t.Fatalf("unexpected sync exposure: %#v", sync1)
	}
	p1 := sync1["poll"].(map[string]any)
	uids1 := p1["uids"].([]any)
	if len(uids1) != 1 || toInt64(uids1[0]) != 1 || toInt64(p1["watermark_uid"]) != 1 {
		t.Fatalf("Scenario 1a incremental after_uid=0 missed UID 1: %#v", p1)
	}

	// Add UID 2 & UID 3 (older & newer dates)
	h.appendMessage(t, "INBOX", "From: b@test.com\r\nSubject: Second\r\n\r\nHello 2", time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC))
	h.appendMessage(t, "INBOX", "From: c@test.com\r\nSubject: Third\r\n\r\nHello 3", time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC))

	// Scenario 1b: initial_lookback_days=0 (init mode, since_date omitted) -> uids:[], watermark_uid == 3
	sync2Raw, err := sb.Call(context.Background(), "sync", map[string]any{
		"pollOpts": map[string]any{"mailbox": "INBOX"},
	})
	if err != nil {
		t.Fatalf("Scenario 1b failed: %v", err)
	}
	p2 := mustJSONMap(t, sync2Raw)["poll"].(map[string]any)
	if len(p2["uids"].([]any)) != 0 || toInt64(p2["watermark_uid"]) != 3 {
		t.Fatalf("Scenario 1b mismatch: %#v", p2)
	}

	// Scenario 1c: init mode with since_date far in future -> empty search window MUST STILL return watermark_uid == 3!
	sync3Raw, err := sb.Call(context.Background(), "sync", map[string]any{
		"pollOpts": map[string]any{"mailbox": "INBOX", "since_date": "2030-01-01"},
	})
	if err != nil {
		t.Fatalf("Scenario 1c failed: %v", err)
	}
	p3 := mustJSONMap(t, sync3Raw)["poll"].(map[string]any)
	if len(p3["uids"].([]any)) != 0 || toInt64(p3["watermark_uid"]) != 3 {
		t.Fatalf("Scenario 1c empty lookback window must preserve baselineMaxUID=3, got %#v", p3)
	}

	// Scenario 1d: incremental after_uid=3 (no new messages; server UID SEARCH 4:* returns 3 per RFC 3501) -> filtered to []!
	sync4Raw, err := sb.Call(context.Background(), "sync", map[string]any{
		"pollOpts": map[string]any{"mailbox": "INBOX", "after_uid": 3},
	})
	if err != nil {
		t.Fatalf("Scenario 1d failed: %v", err)
	}
	p4 := mustJSONMap(t, sync4Raw)["poll"].(map[string]any)
	if len(p4["uids"].([]any)) != 0 || toInt64(p4["watermark_uid"]) != 3 {
		t.Fatalf("Scenario 1d RFC3501 n:* filter failed: %#v", p4)
	}
}

func TestIMAPPollMissingUIDNextAndMissingUIDValidity(t *testing.T) {
	host := "imap.scripted.test"
	cert, pool := newTestIMAPCert(t, host)

	// Scenario 1e: Server omits UIDNEXT in EXAMINE, host falls back to UID SEARCH ALL;
	// also test RFC 3501 n:* returning existing max UID 42 on incremental after_uid=42.
	t.Run("MissingUIDNextAndQuirkMaxUID", func(t *testing.T) {
		addr, transcript := startScriptedTLSIMAPServer(t, cert, func(tag, cmd string, send func(string)) bool {
			up := strings.ToUpper(cmd)
			switch {
			case strings.HasPrefix(up, "CAPABILITY"):
				send("* CAPABILITY IMAP4rev1 AUTH=PLAIN ID")
				send(tag + " OK CAPABILITY completed")
			case strings.HasPrefix(up, "LOGIN ") || strings.HasPrefix(up, "AUTHENTICATE "):
				send(tag + " OK logged in")
			case strings.HasPrefix(up, "ID "):
				send(`* ID ("name" "FakeIMAP")`)
				send(tag + " OK ID completed")
			case strings.HasPrefix(up, "EXAMINE "):
				send("* 3 EXISTS")
				send("* OK [UIDVALIDITY 777] UIDs valid")
				// Intentionally OMIT UIDNEXT!
				send(tag + " OK [READ-ONLY] EXAMINE completed")
			case strings.HasPrefix(up, "UID SEARCH ALL"):
				send("* SEARCH 10 25 42")
				send(tag + " OK SEARCH completed")
			case strings.HasPrefix(up, "UID SEARCH UID 43:*"):
				// RFC 3501 n:* quirk: returns highest existing UID 42!
				send("* SEARCH 42")
				send(tag + " OK SEARCH completed")
			case strings.HasPrefix(up, "LOGOUT"):
				send("* BYE logging out")
				send(tag + " OK LOGOUT completed")
				return true
			default:
				send(tag + " BAD unexpected command: " + cmd)
			}
			return false
		})

		js := `
		export function sync(ctx) {
			return host.imap.poll(ctx.opts);
		}
		`
		sb := buildTestIMAPSandbox(t, js, host, 993, "bob@scripted.test", "pw123", pool, addr, nil)
		// Init mode without UIDNEXT -> must find baselineMaxUID=42 via UID SEARCH ALL
		res1Raw, err := sb.Call(context.Background(), "sync", map[string]any{
			"opts": map[string]any{"mailbox": "INBOX"},
		})
		if err != nil {
			t.Fatalf("missing UIDNEXT poll failed: %v", err)
		}
		res1 := mustJSONMap(t, res1Raw)
		if toInt64(res1["uid_validity"]) != 777 || toInt64(res1["watermark_uid"]) != 42 || len(res1["uids"].([]any)) != 0 {
			t.Fatalf("unexpected missing UIDNEXT result: %#v", res1)
		}

		// Verify RFC 2971 ID command was sent after auth and before EXAMINE with buildinfo version!
		lines := transcript()
		idIdx, examineIdx := -1, -1
		expectedVer := buildinfo.Current().ProductVersion
		for i, line := range lines {
			if strings.Contains(line, `ID ("name" "PostPerch"`) {
				idIdx = i
				if expectedVer != "" && !strings.Contains(line, expectedVer) {
					t.Fatalf("expected ID command to contain buildinfo version %q, got %q", expectedVer, line)
				}
			}
			if strings.Contains(strings.ToUpper(line), "EXAMINE ") && examineIdx < 0 {
				examineIdx = i
			}
		}
		if idIdx < 0 || examineIdx < 0 || idIdx > examineIdx {
			t.Fatalf("expected RFC 2971 ID sent before EXAMINE, transcript=%v", lines)
		}

		// Incremental after_uid=42 -> server returns 42, host filters strictly > 42 -> uids:[]
		res2Raw, err := sb.Call(context.Background(), "sync", map[string]any{
			"opts": map[string]any{"mailbox": "INBOX", "after_uid": 42},
		})
		if err != nil {
			t.Fatalf("incremental n:* poll failed: %v", err)
		}
		res2 := mustJSONMap(t, res2Raw)
		if len(res2["uids"].([]any)) != 0 || toInt64(res2["watermark_uid"]) != 42 {
			t.Fatalf("expected filtered empty uids and watermark 42, got %#v", res2)
		}
	})

	// Scenario 1f: Missing / zero UIDVALIDITY must return an explicit error!
	t.Run("MissingUIDValidityRejected", func(t *testing.T) {
		addr, _ := startScriptedTLSIMAPServer(t, cert, func(tag, cmd string, send func(string)) bool {
			up := strings.ToUpper(cmd)
			switch {
			case strings.HasPrefix(up, "CAPABILITY"):
				send("* CAPABILITY IMAP4rev1")
				send(tag + " OK CAPABILITY completed")
			case strings.HasPrefix(up, "LOGIN "):
				send(tag + " OK logged in")
			case strings.HasPrefix(up, "EXAMINE "):
				send("* 1 EXISTS")
				send("* OK [UIDNEXT 2] Predicted next UID")
				// Intentionally OMIT UIDVALIDITY!
				send(tag + " OK [READ-ONLY] EXAMINE completed")
			case strings.HasPrefix(up, "LOGOUT"):
				send("* BYE")
				send(tag + " OK LOGOUT")
				return true
			default:
				send(tag + " BAD unexpected")
			}
			return false
		})

		js := `export function sync() { return host.imap.poll({ mailbox: "INBOX" }); }`
		sb := buildTestIMAPSandbox(t, js, host, 993, "bob@scripted.test", "pw123", pool, addr, nil)
		if _, err := sb.Call(context.Background(), "sync", map[string]any{}); err == nil || !strings.Contains(err.Error(), "UIDVALIDITY") {
			t.Fatalf("expected explicit UIDVALIDITY error, got %v", err)
		}
	})
}

// --- Gate 2: imaps TUN Fake-IP, Proxy CONNECT 16384B, 403/405/407, SOCKS5 & ProxyForTCP ---

func TestIMAPNetworkGuardFakeIPAndProxies(t *testing.T) {
	host := "imap.netguard.test"
	h := startIMAPMemHarness(t, host, "alice@netguard.test", "pw-netguard")

	// 2a: imaps TUN Fake-IP (198.18.0.10) allowed ONLY for approvedIMAP.Host when AllowTUNFakeIP=true
	t.Run("TUNFakeIPScopeAndIsolation", func(t *testing.T) {
		pol := NetworkPolicy{
			ApprovedIMAPEndpoint:         &ApprovedIMAPEndpoint{Host: host, Port: h.port, SecretRef: "imap_password"},
			IMAPCredentialBoundEndpoint:  fmt.Sprintf("%s:%d", host, h.port),
			IMAPCredentialBoundSecretRef: "imap_password",
			ProxyMode:                    domain.NetworkProxyModeDirect,
			AllowTUNFakeIP:               true,
			TLSRootCAs:                   h.rootPool,
			Resolver: staticResolver{
				host:                  {{IP: net.ParseIP("198.18.0.10")}},
				"unapproved.evil.com": {{IP: net.ParseIP("198.18.0.11")}},
			},
			RawDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, h.addr)
			},
		}
		ng, err := NewNetworkGuard(pol)
		if err != nil {
			t.Fatalf("NewNetworkGuard: %v", err)
		}

		// Approved host + AllowTUNFakeIP=true -> succeeds
		conn, err := ng.DialGuardedTLS(context.Background(), *pol.ApprovedIMAPEndpoint)
		if err != nil {
			t.Fatalf("expected TUN Fake-IP allowed for approved IMAP host, got %v", err)
		}
		_ = conn.Close()

		// HTTP guard MUST NOT allow the IMAP host (not polluted into network.hosts!)
		if ng.isHostAllowed(host) {
			t.Fatal("approved IMAP host must NOT be added to HTTP network.hosts allowlist")
		}

		// Unapproved host -> rejected
		if _, err := ng.DialGuardedTLS(context.Background(), ApprovedIMAPEndpoint{Host: "unapproved.evil.com", Port: 993, SecretRef: "imap_password"}); !errors.Is(err, ErrDomainDenied) {
			t.Fatalf("expected ErrDomainDenied for unapproved host, got %v", err)
		}

		// AllowTUNFakeIP=false -> Fake-IP blocked!
		_ = ng.UpdateNetworkConfig(domain.NetworkProxyModeDirect, "", false)
		if _, err := ng.DialGuardedTLS(context.Background(), *pol.ApprovedIMAPEndpoint); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked when AllowTUNFakeIP=false, got %v", err)
		}

		// Private/loopback IP literal in policy -> blocked!
		polPriv := pol
		polPriv.AllowTUNFakeIP = true
		polPriv.Resolver = staticResolver{
			host: {{IP: net.ParseIP("127.0.0.1")}},
		}
		ngPriv, _ := NewNetworkGuard(polPriv)
		if _, err := ngPriv.DialGuardedTLS(context.Background(), *polPriv.ApprovedIMAPEndpoint); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked for private IP 127.0.0.1, got %v", err)
		}

		// Raw IP literal endpoint -> blocked even in proxy mode!
		polIP := pol
		polIP.ProxyMode = domain.NetworkProxyModeManual
		polIP.ProxyURL = "http://127.0.0.1:7890"
		ngIP, _ := NewNetworkGuard(polIP)
		if _, err := ngIP.DialGuardedTLS(context.Background(), ApprovedIMAPEndpoint{Host: "127.0.0.1", Port: 993, SecretRef: "imap_password"}); err == nil {
			t.Fatal("expected IP literal endpoint rejected even in proxy mode")
		}
	})

	// 2b: HTTP & HTTPS CONNECT exact 16384B pass, 16385B reject, 403/405/407 diagnostics
	for _, useTLSProxy := range []bool{false, true} {
		modeName := "HTTPConnect"
		if useTLSProxy {
			modeName = "HTTPSConnectTLSOverTLS"
		}
		t.Run(modeName, func(t *testing.T) {
			proxyHost := "proxy.local.test"
			proxyCert, proxyPool := newTestIMAPCert(t, proxyHost)
			combinedPool := x509.NewCertPool()
			combinedPool.AddCert(proxyCert.Leaf)
			// Also add IMAP server cert
			imapCert, _ := newTestIMAPCert(t, host)
			_ = imapCert

			// Merge pools by issuing a single cert valid for both proxyHost and host
			sharedCert, sharedPool := newTestIMAPCert(t, host, proxyHost)
			rawIMAPLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen imap: %v", err)
			}
			tlsIMAPLn := tls.NewListener(rawIMAPLn, &tls.Config{
				Certificates: []tls.Certificate{sharedCert},
				MinVersion:   tls.VersionTLS12,
			})
			go func() {
				for {
					c, err := tlsIMAPLn.Accept()
					if err != nil {
						return
					}
					go func(conn net.Conn) {
						defer conn.Close()
						_, _ = conn.Write([]byte("* OK IMAP4rev1 ready\r\n"))
					}(c)
				}
			}()
			t.Cleanup(func() { _ = tlsIMAPLn.Close() })
			targetPort := rawIMAPLn.Addr().(*net.TCPAddr).Port

			startConnectProxy := func(t *testing.T, respBytes []byte, tunnelOnOK bool) string {
				t.Helper()
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("listen proxy: %v", err)
				}
				var srvLn net.Listener = ln
				if useTLSProxy {
					srvLn = tls.NewListener(ln, &tls.Config{
						Certificates: []tls.Certificate{sharedCert},
						MinVersion:   tls.VersionTLS12,
					})
				}
				go func() {
					for {
						c, err := srvLn.Accept()
						if err != nil {
							return
						}
						go func(client net.Conn) {
							defer client.Close()
							br := bufio.NewReader(client)
							for {
								line, rErr := br.ReadString('\n')
								if rErr != nil {
									return
								}
								if line == "\r\n" || line == "\n" {
									break
								}
							}
							_, _ = client.Write(respBytes)
							if !tunnelOnOK {
								return
							}
							up, uErr := net.Dial("tcp", rawIMAPLn.Addr().String())
							if uErr != nil {
								return
							}
							defer up.Close()
							done := make(chan struct{}, 2)
							go func() { _, _ = io.Copy(up, br); done <- struct{}{} }()
							go func() { _, _ = io.Copy(client, up); done <- struct{}{} }()
							<-done
						}(c)
					}
				}()
				t.Cleanup(func() { _ = srvLn.Close() })
				scheme := "http"
				if useTLSProxy {
					scheme = "https"
				}
				return fmt.Sprintf("%s://127.0.0.1:%d", scheme, ln.Addr().(*net.TCPAddr).Port)
			}

			makeGuard := func(proxyURL string) *NetworkGuard {
				ng, err := NewNetworkGuard(NetworkPolicy{
					ApprovedIMAPEndpoint:         &ApprovedIMAPEndpoint{Host: host, Port: targetPort, SecretRef: "imap_password"},
					IMAPCredentialBoundEndpoint:  fmt.Sprintf("%s:%d", host, targetPort),
					IMAPCredentialBoundSecretRef: "imap_password",
					ProxyMode:                    domain.NetworkProxyModeManual,
					ProxyURL:                     proxyURL,
					TLSRootCAs:                   sharedPool,
				})
				if err != nil {
					t.Fatalf("NewNetworkGuard: %v", err)
				}
				return ng
			}

			// Exact 16384 bytes CONNECT response header -> MUST PASS!
			prefix := "HTTP/1.1 200 Connection Established\r\nX-Pad: "
			suffix := "\r\n\r\n"
			exactResp := []byte(prefix + strings.Repeat("a", MaxProxyConnectHeaderBytes-len(prefix)-len(suffix)) + suffix)
			if len(exactResp) != MaxProxyConnectHeaderBytes {
				t.Fatalf("expected exact 16384 bytes, got %d", len(exactResp))
			}
			ngExact := makeGuard(startConnectProxy(t, exactResp, true))
			conn, err := ngExact.DialGuardedTLS(context.Background(), ApprovedIMAPEndpoint{Host: host, Port: targetPort, SecretRef: "imap_password"})
			if err != nil {
				t.Fatalf("exact 16384B CONNECT response should pass, got: %v", err)
			}
			buf := make([]byte, 64)
			n, rErr := conn.Read(buf)
			_ = conn.Close()
			if rErr != nil || !strings.Contains(string(buf[:n]), "IMAP4rev1 ready") {
				t.Fatalf("expected IMAP greeting over tunnel, got (%q, %v)", string(buf[:n]), rErr)
			}

			// 16385 bytes CONNECT response header -> MUST REJECT!
			overResp := []byte(prefix + strings.Repeat("a", MaxProxyConnectHeaderBytes-len(prefix)-len(suffix)+1) + suffix)
			if len(overResp) != MaxProxyConnectHeaderBytes+1 {
				t.Fatalf("expected 16385 bytes, got %d", len(overResp))
			}
			ngOver := makeGuard(startConnectProxy(t, overResp, true))
			if _, err := ngOver.DialGuardedTLS(context.Background(), ApprovedIMAPEndpoint{Host: host, Port: targetPort, SecretRef: "imap_password"}); err == nil {
				t.Fatal("expected 16385B CONNECT response to be rejected")
			}

			// 407 Proxy Authentication Required -> clear Chinese guidance
			ng407 := makeGuard(startConnectProxy(t, []byte("HTTP/1.1 407 Proxy Authentication Required\r\n\r\n"), false))
			if _, err := ng407.DialGuardedTLS(context.Background(), ApprovedIMAPEndpoint{Host: host, Port: targetPort, SecretRef: "imap_password"}); err == nil || !strings.Contains(err.Error(), "407") {
				t.Fatalf("expected 407 diagnostic error, got %v", err)
			}

			// 403 / 405 on port 993 -> clear Chinese SOCKS5/TUN guidance
			for _, code := range []int{403, 405} {
				resp := fmt.Sprintf("HTTP/1.1 %d Forbidden\r\n\r\n", code)
				ngDenied := makeGuard(startConnectProxy(t, []byte(resp), false))
				_, err := ngDenied.DialGuardedTLS(context.Background(), ApprovedIMAPEndpoint{Host: host, Port: targetPort, SecretRef: "imap_password"})
				if err == nil || !strings.Contains(err.Error(), "SOCKS5") {
					t.Fatalf("expected SOCKS5/TUN guidance for %d, got %v", code, err)
				}
			}
			_ = proxyPool
		})
	}

	// 2c: SOCKS5 tunnel + SystemProxyDetector.ProxyForTCP SOCKS priority & ExceptionsList
	t.Run("SOCKS5TunnelAndProxyForTCPPriority", func(t *testing.T) {
		// Start minimal no-auth SOCKS5 proxy forwarding to h.addr
		socksLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen socks5: %v", err)
		}
		go func() {
			for {
				c, err := socksLn.Accept()
				if err != nil {
					return
				}
				go func(client net.Conn) {
					defer client.Close()
					hdr := make([]byte, 2)
					if _, err := io.ReadFull(client, hdr); err != nil {
						return
					}
					methods := make([]byte, hdr[1])
					if _, err := io.ReadFull(client, methods); err != nil {
						return
					}
					_, _ = client.Write([]byte{0x05, 0x00}) // no auth
					req := make([]byte, 4)
					if _, err := io.ReadFull(client, req); err != nil {
						return
					}
					switch req[3] {
					case 0x01:
						_, _ = io.ReadFull(client, make([]byte, 4+2))
					case 0x03:
						ln := make([]byte, 1)
						_, _ = io.ReadFull(client, ln)
						_, _ = io.ReadFull(client, make([]byte, int(ln[0])+2))
					case 0x04:
						_, _ = io.ReadFull(client, make([]byte, 16+2))
					}
					reply := []byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}
					binary.BigEndian.PutUint16(reply[8:10], uint16(h.port))
					_, _ = client.Write(reply)
					up, uErr := net.Dial("tcp", h.addr)
					if uErr != nil {
						return
					}
					defer up.Close()
					done := make(chan struct{}, 2)
					go func() { _, _ = io.Copy(up, client); done <- struct{}{} }()
					go func() { _, _ = io.Copy(client, up); done <- struct{}{} }()
					<-done
				}(c)
			}
		}()
		t.Cleanup(func() { _ = socksLn.Close() })

		ng, err := NewNetworkGuard(NetworkPolicy{
			ApprovedIMAPEndpoint:         &ApprovedIMAPEndpoint{Host: host, Port: h.port, SecretRef: "imap_password"},
			IMAPCredentialBoundEndpoint:  fmt.Sprintf("%s:%d", host, h.port),
			IMAPCredentialBoundSecretRef: "imap_password",
			ProxyMode:                    domain.NetworkProxyModeManual,
			ProxyURL:                     "socks5h://" + socksLn.Addr().String(),
			TLSRootCAs:                   h.rootPool,
		})
		if err != nil {
			t.Fatalf("NewNetworkGuard socks5: %v", err)
		}
		conn, err := ng.DialGuardedTLS(context.Background(), ApprovedIMAPEndpoint{Host: host, Port: h.port, SecretRef: "imap_password"})
		if err != nil {
			t.Fatalf("DialGuardedTLS via SOCKS5h failed: %v", err)
		}
		_ = conn.Close()

		// ProxyForTCP prefers SOCKSProxy over HTTPSProxy & honors ExceptionsList
		isDarwin := true
		det := NewSystemProxyDetector(SystemProxyDetectorOptions{
			IsDarwin: &isDarwin,
			ReadScutil: func(context.Context) ([]byte, error) {
				return []byte(`<dictionary> {
  ExceptionsList : <array> {
    0 : *.internal.corp
  }
  HTTPSEnable : 1
  HTTPSPort : 7890
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 7891
  SOCKSProxy : 127.0.0.1
}`), nil
			},
			EnvLookup: func(string) string { return "" },
		})
		u, err := det.ProxyForTCP(context.Background(), "imap.gmail.com", 993)
		if err != nil || u == nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Host != "127.0.0.1:7891" {
			t.Fatalf("expected SOCKSProxy preferred over HTTPSProxy, got (%v, %v)", u, err)
		}
		bypassU, err := det.ProxyForTCP(context.Background(), "mail.internal.corp", 993)
		if err != nil || bypassU != nil {
			t.Fatalf("expected ExceptionsList bypass -> nil, got (%v, %v)", bypassU, err)
		}
	})
}

// --- Gate 3: Mid-Read Stall Cancellation (<=1s) & R01 Zero-Write-Byte Teardown ---

func TestIMAPMidReadCancelAndZeroTeardownWrites(t *testing.T) {
	host := "imap.stall.test"
	cert, pool := newTestIMAPCert(t, host)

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
		// Wrap raw TCP socket BEFORE TLS to observe EVERY raw wire byte (including any TLS close_notify!).
		countedRaw := &afterFlagReadCountingConn{
			Conn:       rawConn,
			flag:       &teardownPhase,
			afterBytes: &bytesAfterCancel,
		}
		tlsConn := tls.Server(countedRaw, &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		})
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		_, _ = tlsConn.Write([]byte("* OK IMAP4rev1 ready\r\n"))
		br := bufio.NewReader(tlsConn)
		for {
			line, rErr := br.ReadString('\n')
			if rErr != nil {
				return
			}
			line = strings.TrimSpace(line)
			parts := strings.SplitN(line, " ", 2)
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
				_, _ = tlsConn.Write([]byte("* 1 EXISTS\r\n* OK [UIDVALIDITY 100] ok\r\n* OK [UIDNEXT 2] ok\r\n" + tag + " OK [READ-ONLY] EXAMINE\r\n"))
			case strings.HasPrefix(cmd, "UID FETCH "):
				// Stall indefinitely mid-read!
				close(inStall)
				buf := make([]byte, 1024)
				for {
					if _, err := tlsConn.Read(buf); err != nil {
						return
					}
				}
			}
		}
	}()

	js := `
	export function sync() {
		return host.imap.fetchMessages({ mailbox: "INBOX", uids: [1] });
	}
	`
	sb := buildTestIMAPSandbox(t, js, host, 993, "alice@stall.test", "pw", pool, rawLn.Addr().String(), nil)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, callErr := sb.Call(ctx, "sync", map[string]any{})
		errCh <- callErr
	}()

	select {
	case <-inStall:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server to reach FETCH stall")
	}

	// Mark teardown phase on raw TCP listener BEFORE triggering cancellation, so any byte written
	// by context.AfterFunc or defer teardown (including TLS close_notify!) is caught.
	teardownPhase.Store(true)
	cancelStart := time.Now()
	cancel()

	select {
	case callErr := <-errCh:
		elapsed := time.Since(cancelStart)
		if callErr == nil {
			t.Fatal("expected cancellation error")
		}
		if elapsed > time.Second {
			t.Fatalf("expected cancellation disconnect in <= 1s, took %v", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stalled IMAP read did not abort within 3s")
	}

	// Give the server reader a tiny moment to observe EOF, then assert strictly 0 wire bytes written!
	time.Sleep(50 * time.Millisecond)
	if got := bytesAfterCancel.Load(); got != 0 {
		t.Fatalf("R01 violation: expected 0 raw wire bytes written during teardown, got %d bytes", got)
	}
}

type afterFlagReadCountingConn struct {
	net.Conn
	flag       *atomic.Bool
	afterBytes *atomic.Int64
}

func (c *afterFlagReadCountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.flag.Load() {
		c.afterBytes.Add(int64(n))
	}
	return n, err
}

// --- Gate 4: Two-Phase Command Transcript Whitelist ---

func TestIMAPTwoPhaseCommandTranscriptWhitelist(t *testing.T) {
	host := "imap.transcript.test"
	h := startIMAPMemHarness(t, host, "alice@transcript.test", "secret-tx")
	h.appendMessage(t, "INBOX", "From: sender@example.com\r\nTo: alice@transcript.test\r\nSubject: Hello\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nPlain body text", time.Now().UTC())
	h.resetTranscript()

	js := `
	export function testConnection() {
		const boxes = host.imap.listMailboxes();
		const p = host.imap.poll({ mailbox: "INBOX" });
		return { boxes, p };
	}
	export function sync() {
		const p = host.imap.poll({ mailbox: "INBOX", after_uid: 0 });
		const msgs = host.imap.fetchMessages({ mailbox: "INBOX", uids: p.uids });
		return { p, msgs };
	}
	`
	sb := buildTestIMAPSandbox(t, js, host, h.port, "alice@transcript.test", "secret-tx", h.rootPool, h.addr, nil)
	if _, err := sb.Call(context.Background(), "testConnection", map[string]any{}); err != nil {
		t.Fatalf("testConnection failed: %v", err)
	}
	if _, err := sb.Call(context.Background(), "sync", map[string]any{}); err != nil {
		t.Fatalf("sync failed: %v", err)
	}

	lines := h.getTranscript()
	if len(lines) == 0 {
		t.Fatal("expected non-empty IMAP command transcript")
	}

	forbiddenVerbs := []string{
		"SELECT", "STORE", "COPY", "MOVE", "EXPUNGE", "APPEND",
		"CREATE", "DELETE", "RENAME", "SUBSCRIBE", "UNSUBSCRIBE", "SETFLAGS", "CLOSE",
	}
	allowedPrefixes := []string{
		"CAPABILITY", "LOGIN ", "AUTHENTICATE ", "ID ",
		"LIST ", "EXAMINE ", "UID SEARCH ", "UID FETCH ", "LOGOUT",
	}

	sawExamine := false
	sawUIDFetch := false
	for _, rawLine := range lines {
		parts := strings.SplitN(strings.TrimSpace(rawLine), " ", 2)
		if len(parts) < 2 {
			continue
		}
		cmd := strings.ToUpper(strings.TrimSpace(parts[1]))
		for _, bad := range forbiddenVerbs {
			if cmd == bad || strings.HasPrefix(cmd, bad+" ") || strings.HasPrefix(cmd, "UID "+bad+" ") {
				t.Fatalf("forbidden write/mutating IMAP command observed: %q", rawLine)
			}
		}
		matched := false
		for _, okPrefix := range allowedPrefixes {
			if cmd == strings.TrimSpace(okPrefix) || strings.HasPrefix(cmd, okPrefix) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("non-whitelisted IMAP command observed: %q", rawLine)
		}
		if strings.HasPrefix(cmd, "EXAMINE ") {
			sawExamine = true
		}
		if strings.HasPrefix(cmd, "UID FETCH ") {
			sawUIDFetch = true
			// Must NEVER contain non-PEEK BODY[
			if strings.Contains(cmd, "BODY[") {
				t.Fatalf("non-PEEK BODY[ fetch observed (would mark \\Seen): %q", rawLine)
			}
			// Must NEVER fetch whole message BODY.PEEK[]
			if strings.Contains(cmd, "BODY.PEEK[]") {
				t.Fatalf("whole-message BODY.PEEK[] observed (must never download attachments): %q", rawLine)
			}
		}
	}
	if !sawExamine || !sawUIDFetch {
		t.Fatalf("expected both EXAMINE and UID FETCH in transcript, got %v", lines)
	}
}

// --- Gate 5: Zero Attachment Transfer, Missing BODYSTRUCTURE Degradation, Bombs, 6 MiB & 1 MiB & Metadata Caps ---

func TestIMAPZeroAttachmentTransferHTMLAndMetadataBudgets(t *testing.T) {
	host := "imap.fetch.test"
	h := startIMAPMemHarness(t, host, "alice@fetch.test", "pw-fetch")

	// 1. Multipart email with text/plain + large 2 MiB PDF attachment
	largeAttach := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("A"), 2*1024*1024))
	rawWithAttach := "From: =?UTF-8?B?5byg5LiJ?= <sender@example.com>\r\n" +
		"To: alice@fetch.test\r\n" +
		"Subject: " + strings.Repeat("S", 2048) + "\r\n" +
		"Message-ID: <msg-attach-1@example.com>\r\n" +
		"In-Reply-To: <parent-1@example.com>\r\n" +
		"References: <root-1@example.com> <parent-1@example.com>\r\n" +
		"Date: Tue, 06 Jan 2026 08:30:00 +0000\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"bnd1\"\r\n\r\n" +
		"--bnd1\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Hello from plain body!\r\n" +
		"--bnd1\r\n" +
		"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
		"Content-Disposition: attachment; filename*=UTF-8''%E6%8A%A5%E5%91%8A.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		largeAttach + "\r\n" +
		"--bnd1--\r\n"
	uid1 := h.appendMessage(t, "INBOX", rawWithAttach, time.Date(2026, 1, 6, 8, 30, 0, 0, time.UTC))

	// 2. HTML-only email with <script>, <style>, and tracking pixel <img>
	rawHTML := "From: promo@example.com\r\n" +
		"To: alice@fetch.test\r\n" +
		"Subject: HTML Newsletter\r\n" +
		"Message-ID: <msg-html-2@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<html><head><style>body{color:red}</style><script>alert('xss')</script></head>" +
		"<body><h1>Weekly Update</h1><p>First line</p><img src=\"https://tracker.evil/pixel.gif\" width=\"1\" height=\"1\" alt=\"track\"/><div>Second line</div></body></html>\r\n"
	uid2 := h.appendMessage(t, "INBOX", rawHTML, time.Date(2026, 1, 6, 9, 0, 0, 0, time.UTC))

	h.resetTranscript()
	js := `
	export function sync(ctx) {
		return host.imap.fetchMessages({ mailbox: "INBOX", uids: ctx.uids, max_body_bytes: 32768 });
	}
	`
	sb := buildTestIMAPSandbox(t, js, host, h.port, "alice@fetch.test", "pw-fetch", h.rootPool, h.addr, nil)
	resRaw, err := sb.Call(context.Background(), "sync", map[string]any{
		"uids": []int{int(uid1), int(uid2)},
	})
	if err != nil {
		t.Fatalf("fetchMessages failed: %v", err)
	}
	resObj := mustJSONMap(t, resRaw)
	msgs := resObj["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}

	m1 := msgs[0].(map[string]any)
	if m1["body_source"] != "plain" || !strings.Contains(m1["body_text"].(string), "Hello from plain body!") {
		t.Fatalf("unexpected m1 body: %#v", m1)
	}
	if len(m1["subject"].(string)) > MaxIMAPSubjectBytes {
		t.Fatalf("subject exceeded %d byte cap: len=%d", MaxIMAPSubjectBytes, len(m1["subject"].(string)))
	}
	atts := m1["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("expected 1 attachment metadata entry, got %#v", atts)
	}
	att0 := atts[0].(map[string]any)
	if att0["filename"] != "报告.pdf" || att0["content_type"] != "application/pdf" {
		t.Fatalf("unexpected decoded attachment metadata: %#v", att0)
	}
	// Verify server NEVER received a FETCH for part 2 (the 2 MiB PDF attachment) or whole BODY.PEEK[]!
	for _, line := range h.getTranscript() {
		up := strings.ToUpper(line)
		if strings.Contains(up, "BODY.PEEK[2]") || strings.Contains(up, "BODY.PEEK[]") {
			t.Fatalf("attachment or whole-message fetch occurred: %q", line)
		}
	}

	m2 := msgs[1].(map[string]any)
	if m2["body_source"] != "html" {
		t.Fatalf("expected html body_source, got %#v", m2["body_source"])
	}
	body2 := m2["body_text"].(string)
	if !strings.Contains(body2, "Weekly Update") || !strings.Contains(body2, "First line") || !strings.Contains(body2, "Second line") {
		t.Fatalf("expected extracted HTML text, got %q", body2)
	}
	if strings.Contains(body2, "alert") || strings.Contains(body2, "color:red") || strings.Contains(body2, "tracker.evil") || strings.Contains(body2, "<p>") {
		t.Fatalf("HTML sanitization leaked script/style/tracker/tag: %q", body2)
	}
}

func TestIMAPMissingBodyStructureDegradesWithoutWholeMessageFetch(t *testing.T) {
	host := "imap.nobodystruct.test"
	cert, pool := newTestIMAPCert(t, host)

	addr, transcript := startScriptedTLSIMAPServer(t, cert, func(tag, cmd string, send func(string)) bool {
		up := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(up, "CAPABILITY"):
			send("* CAPABILITY IMAP4rev1")
			send(tag + " OK CAPABILITY")
		case strings.HasPrefix(up, "LOGIN "):
			send(tag + " OK LOGIN")
		case strings.HasPrefix(up, "EXAMINE "):
			send("* 1 EXISTS")
			send("* OK [UIDVALIDITY 555] ok")
			send("* OK [UIDNEXT 2] ok")
			send(tag + " OK [READ-ONLY] EXAMINE")
		case strings.HasPrefix(up, "UID FETCH ") && strings.Contains(up, "BODYSTRUCTURE"):
			// Return UID + header + envelope WITHOUT BODYSTRUCTURE!
			hdr := "Subject: Secret Attachment Mail\r\nMessage-ID: <no-bs@test>\r\n\r\n"
			send(fmt.Sprintf("* 1 FETCH (UID 1 RFC822.SIZE 4096 BODY[HEADER.FIELDS (MESSAGE-ID IN-REPLY-TO REFERENCES DATE SUBJECT FROM TO CC)] {%d}", len(hdr)))
			send(hdr + ")")
			send(tag + " OK FETCH completed")
		case strings.HasPrefix(up, "LOGOUT"):
			send("* BYE")
			send(tag + " OK LOGOUT")
			return true
		default:
			send(tag + " BAD unexpected: " + cmd)
		}
		return false
	})

	js := `export function sync() { return host.imap.fetchMessages({ mailbox: "INBOX", uids: [1] }); }`
	sb := buildTestIMAPSandbox(t, js, host, 993, "alice@nobodystruct.test", "pw", pool, addr, nil)
	resRaw, err := sb.Call(context.Background(), "sync", map[string]any{})
	if err != nil {
		t.Fatalf("fetchMessages with missing BODYSTRUCTURE should degrade safely, got err: %v", err)
	}
	resObj := mustJSONMap(t, resRaw)
	msgs := resObj["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 degraded message, got %d", len(msgs))
	}
	msg := msgs[0].(map[string]any)
	if msg["body_text"] != "" || msg["body_source"] != "none" || msg["body_truncated"] != true {
		t.Fatalf("expected safe degradation (empty body, none, truncated=true), got %#v", msg)
	}
	for _, line := range transcript() {
		if strings.Contains(strings.ToUpper(line), "BODY.PEEK[]") {
			t.Fatalf("forbidden BODY.PEEK[] fallback observed: %q", line)
		}
	}
}

func TestIMAPBodyStructureDepthAndPartCountBombs(t *testing.T) {
	// Depth bomb: 30 nested multiparts (> maxIMAPBodyStructDepth=16)
	var deep imap.BodyStructure = &imap.BodyStructureSinglePart{
		Type:    "text",
		Subtype: "plain",
		Size:    100,
	}
	for i := 0; i < 30; i++ {
		deep = &imap.BodyStructureMultiPart{
			Children: []imap.BodyStructure{deep},
			Subtype:  "mixed",
		}
	}
	resDeep := inspectBodyStructure(deep)
	if !resDeep.degraded || resDeep.preferredTextPart() != nil {
		t.Fatalf("expected depth > 16 bomb to flag degraded and refuse selection, got %#v", resDeep)
	}

	// Part count bomb: 300 sibling parts (> MaxIMAPBodyStructureParts=256)
	children := make([]imap.BodyStructure, 300)
	for i := range children {
		children[i] = &imap.BodyStructureSinglePart{
			Type:    "text",
			Subtype: "plain",
			Size:    10,
		}
	}
	wide := &imap.BodyStructureMultiPart{
		Children: children,
		Subtype:  "mixed",
	}
	resWide := inspectBodyStructure(wide)
	if !resWide.degraded {
		t.Fatalf("expected part count > 256 bomb to flag degraded, got %#v", resWide)
	}
}

func TestIMAPCountingConn6MiBAndAggregate1MiBBudget(t *testing.T) {
	// 1. countingConn 6 MiB read limit test
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	budget := &imapReadBudget{limit: MaxIMAPCallReadBytes}
	cc := &countingConn{Conn: clientConn, rawConn: clientConn, budget: budget}

	go func() {
		chunk := bytes.Repeat([]byte("X"), 64*1024)
		for i := 0; i < 100; i++ { // 6.4 MiB > 6 MiB
			if _, err := serverConn.Write(chunk); err != nil {
				return
			}
		}
	}()

	buf := make([]byte, 32*1024)
	var hitErr error
	for {
		_, err := cc.Read(buf)
		if err != nil {
			hitErr = err
			break
		}
	}
	if !errors.Is(hitErr, ErrIMAPReadLimitExceeded) {
		t.Fatalf("expected ErrIMAPReadLimitExceeded at 6 MiB, got %v", hitErr)
	}

	// 2. Aggregate 1 MiB body budget across multiple messages in a single fetchMessages call
	host := "imap.budget.test"
	h := startIMAPMemHarness(t, host, "alice@budget.test", "pw-budget")
	body60K := strings.Repeat("M", 60*1024)
	uids := make([]int, 0, 20)
	for i := 0; i < 20; i++ { // 20 * 60 KiB = 1200 KiB > 1024 KiB (1 MiB)
		raw := fmt.Sprintf("From: s@budget.test\r\nSubject: Msg %d\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n", i, body60K)
		u := h.appendMessage(t, "INBOX", raw, time.Now().UTC())
		uids = append(uids, int(u))
	}
	js := `export function sync(ctx) { return host.imap.fetchMessages({ mailbox: "INBOX", uids: ctx.uids, max_body_bytes: 65536 }); }`
	sb := buildTestIMAPSandbox(t, js, host, h.port, "alice@budget.test", "pw-budget", h.rootPool, h.addr, nil)
	resRaw, err := sb.Call(context.Background(), "sync", map[string]any{"uids": uids})
	if err != nil {
		t.Fatalf("fetchMessages aggregate budget test failed: %v", err)
	}
	resObj := mustJSONMap(t, resRaw)
	msgs := resObj["messages"].([]any)
	totalBodyBytes := 0
	truncatedCount := 0
	for _, rawM := range msgs {
		m := rawM.(map[string]any)
		totalBodyBytes += len(m["body_text"].(string))
		if m["body_truncated"] == true {
			truncatedCount++
		}
	}
	if totalBodyBytes > MaxIMAPFetchTotalBodyBytes {
		t.Fatalf("aggregate body bytes %d exceeded 1 MiB limit %d", totalBodyBytes, MaxIMAPFetchTotalBodyBytes)
	}
	if truncatedCount == 0 {
		t.Fatal("expected trailing messages past 1 MiB budget to have body_truncated=true")
	}
}

// --- Gate 7: Redactor IMAP Coverage (raw, base64, LOGIN quoted-string, SASL PLAIN padded & unpadded) ---

func TestRedactorIMAPVariants(t *testing.T) {
	r := NewRedactor()
	user := "alice@example.com"
	pass := `p@ss"word\secret`
	r.AddIMAPCredentials(user, pass)

	quotedEscaped := escapeIMAPQuotedString(pass)
	saslPayload := "\x00" + user + "\x00" + pass
	saslPadded := base64.StdEncoding.EncodeToString([]byte(saslPayload))
	saslUnpadded := base64.RawStdEncoding.EncodeToString([]byte(saslPayload))
	rawB64 := base64.StdEncoding.EncodeToString([]byte(pass))

	sample := fmt.Sprintf("user=%s raw=%s b64=%s login=\"%s\" sasl1=%s sasl2=%s",
		user, pass, rawB64, quotedEscaped, saslPadded, saslUnpadded)
	redacted := r.RedactString(sample)

	for name, leak := range map[string]string{
		"raw":           pass,
		"base64":        rawB64,
		"quoted":        quotedEscaped,
		"sasl_padded":   saslPadded,
		"sasl_unpadded": saslUnpadded,
	} {
		if strings.Contains(redacted, leak) {
			t.Fatalf("Redactor leaked %s variant (%q) in output: %q", name, leak, redacted)
		}
	}
	// Bare username MUST NOT be redacted (avoid mangling normal diagnostics).
	if !strings.Contains(redacted, "user="+user) {
		t.Fatalf("expected bare username preserved, got %q", redacted)
	}
}

// --- Round 1 Review Regressions (R1 & R2) ---

func TestIMAPHTMLExtractionNoDoubleUnescape(t *testing.T) {
	cases := []struct {
		name string
		html string
		want string
	}{
		{
			name: "NestedAmpLtPreserved",
			html: `<p>Write &amp;lt; for less than</p>`,
			want: `Write &lt; for less than`,
		},
		{
			name: "NestedAmpAmpPreserved",
			html: `<div>Use &amp;amp; for literal ampersand</div>`,
			want: `Use &amp; for literal ampersand`,
		},
		{
			name: "PlainEntityAndChinese",
			html: `<p>中文正文：1 &lt; 2 &amp; 3 &gt; 0，转义写法 &amp;lt;tag&amp;gt;</p>`,
			want: `中文正文：1 < 2 & 3 > 0，转义写法 &lt;tag&gt;`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPlainTextFromHTML(tc.html)
			if got != tc.want {
				t.Fatalf("extractPlainTextFromHTML(%q)\n got: %q\nwant: %q", tc.html, got, tc.want)
			}
		})
	}
}

func TestIMAPRFC2231MixedContinuationDecoding(t *testing.T) {
	// 1. UTF-8 extended segment + plain segment with literal "%20": cross-check with stdlib mime.ParseMediaType.
	headerUTF8 := `attachment; filename*0*=utf-8''%E6%8A%A5; filename*1="100%20.txt"`
	_, stdParams, err := mime.ParseMediaType(headerUTF8)
	if err != nil {
		t.Fatalf("mime.ParseMediaType(%q): %v", headerUTF8, err)
	}
	gotUTF8 := extractParamRFC2231(map[string]string{
		"filename*0*": "utf-8''%E6%8A%A5",
		"filename*1":  "100%20.txt",
	}, "filename")
	const wantUTF8 = "报100%20.txt"
	if gotUTF8 != wantUTF8 {
		t.Fatalf("UTF-8 mixed continuation: got %q, want %q", gotUTF8, wantUTF8)
	}
	if stdParams["filename"] != gotUTF8 {
		t.Fatalf("mismatch vs mime.ParseMediaType: got %q, stdlib=%q", gotUTF8, stdParams["filename"])
	}

	// 2. ISO-8859-1 extended segment + plain segment with literal "%25".
	gotLatin1 := extractParamRFC2231(map[string]string{
		"filename*0*": "iso-8859-1''caf%E9_",
		"filename*1":  "50%25.txt",
	}, "filename")
	const wantLatin1 = "café_50%25.txt"
	if gotLatin1 != wantLatin1 {
		t.Fatalf("ISO-8859-1 mixed continuation: got %q, want %q", gotLatin1, wantLatin1)
	}

	// 3. Non-UTF-8 GBK extended segment (%B1%A8 = "报") + plain segment ("100%20.txt") + extended segment (%B8%E6 = "告")
	gotGBK := extractParamRFC2231(map[string]string{
		"filename*0*": "gbk''%B1%A8",
		"filename*1":  "100%20_",
		"filename*2*": "%B8%E6.txt",
	}, "filename")
	const wantGBK = "报100%20_告.txt"
	if gotGBK != wantGBK {
		t.Fatalf("GBK mixed continuation: got %q, want %q", gotGBK, wantGBK)
	}
}

// --- Scripted TLS IMAP Server Helper ---

func startScriptedTLSIMAPServer(
	t *testing.T,
	cert tls.Certificate,
	handler func(tag, cmd string, send func(string)) (closeConn bool),
) (string, func() []string) {
	t.Helper()
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tlsLn := tls.NewListener(rawLn, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
	var mu sync.Mutex
	var lines []string
	go func() {
		for {
			c, aErr := tlsLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = conn.Write([]byte("* OK IMAP4rev1 scripted server ready\r\n"))
				br := bufio.NewReader(conn)
				send := func(line string) {
					_, _ = conn.Write([]byte(line + "\r\n"))
				}
				for {
					rawLine, rErr := br.ReadString('\n')
					if rErr != nil {
						return
					}
					trimmed := strings.TrimRight(rawLine, "\r\n")
					mu.Lock()
					lines = append(lines, trimmed)
					mu.Unlock()
					parts := strings.SplitN(trimmed, " ", 2)
					if len(parts) < 2 {
						continue
					}
					if handler(parts[0], parts[1], send) {
						return
					}
				}
			}(c)
		}
	}()
	t.Cleanup(func() { _ = tlsLn.Close() })
	return rawLn.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(lines))
		copy(out, lines)
		return out
	}
}

func mustJSONMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal(%T): %v", v, err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	return out
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	default:
		return -1
	}
}

func TestIMAPAuthRejectionClassification(t *testing.T) {
	authCases := []struct {
		name string
		err  error
	}{
		{
			name: "NO_AUTHENTICATIONFAILED",
			err:  &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAuthenticationFailed, Text: "Invalid credentials"},
		},
		{
			name: "NO_AUTHORIZATIONFAILED",
			err:  &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAuthorizationFailed, Text: "Not authorized"},
		},
		{
			name: "NO_EXPIRED",
			err:  &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeExpired, Text: "App password expired"},
		},
		{
			name: "NO_empty_code_login_failed",
			err:  &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Login failed"},
		},
		{
			name: "NO_ALERT_app_password_required",
			err:  &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAlert, Text: "Application-specific password required"},
		},
		{
			name: "BAD_invalid_auth",
			err:  &imap.Error{Type: imap.StatusResponseTypeBad, Text: "Invalid LOGIN arguments"},
		},
	}
	for _, tc := range authCases {
		t.Run("auth_"+tc.name, func(t *testing.T) {
			wrapped := wrapIMAPAuthError("IMAP LOGIN", tc.err)
			if !errors.Is(wrapped, ErrIMAPAuthFailed) {
				t.Fatalf("expected ErrIMAPAuthFailed for %s, got %v", tc.name, wrapped)
			}
			var gotIMAP *imap.Error
			if !errors.As(wrapped, &gotIMAP) {
				t.Fatalf("expected wrapped error to preserve *imap.Error, got %v", wrapped)
			}
		})
	}

	nonAuthCases := []struct {
		name string
		err  error
	}{
		{name: "EOF", err: io.EOF},
		{name: "UnexpectedEOF", err: io.ErrUnexpectedEOF},
		{name: "DeadlineExceeded", err: context.DeadlineExceeded},
		{name: "DNSError", err: &net.DNSError{Err: "no such host", Name: "imap.example.com"}},
		{name: "NO_UNAVAILABLE", err: &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeUnavailable, Text: "Temporary System Error"}},
		{name: "NO_lowercase_unavailable", err: &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCode("unavailable"), Text: "Temporary System Error"}},
		{name: "NO_SERVERBUG", err: &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeServerBug, Text: "Internal error"}},
		{name: "NO_mixedcase_ServerBug", err: &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCode("ServerBug"), Text: "Internal error"}},
		{name: "NO_mixedcase_TryCreate", err: &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCode("TryCreate"), Text: "Try again"}},
		{name: "BYE_disconnect", err: &imap.Error{Type: imap.StatusResponseTypeBye, Text: "Server shutting down"}},
	}
	for _, tc := range nonAuthCases {
		t.Run("non_auth_"+tc.name, func(t *testing.T) {
			wrapped := wrapIMAPAuthError("IMAP LOGIN", tc.err)
			if errors.Is(wrapped, ErrIMAPAuthFailed) {
				t.Fatalf("must NOT classify %s as ErrIMAPAuthFailed: %v", tc.name, wrapped)
			}
		})
	}
}

func TestIMAPAuthWireLowercaseAndMixedCaseTransientCodesNotAuthFailed(t *testing.T) {
	cases := []struct {
		name     string
		wireCode string
	}{
		{name: "lowercase_unavailable", wireCode: "unavailable"},
		{name: "mixedcase_ServerBug", wireCode: "ServerBug"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := fmt.Sprintf("imap.%s.test", strings.ReplaceAll(strings.ToLower(tc.name), "_", "-"))
			cert, pool := newTestIMAPCert(t, host)
			addr, _ := startScriptedTLSIMAPServer(t, cert, func(tag, cmd string, send func(string)) bool {
				upper := strings.ToUpper(cmd)
				switch {
				case strings.HasPrefix(upper, "CAPABILITY"):
					send("* CAPABILITY IMAP4rev1")
					send(tag + " OK CAPABILITY completed")
					return false
				case strings.HasPrefix(upper, "LOGIN "):
					send(fmt.Sprintf("%s NO [%s] Temporary server issue", tag, tc.wireCode))
					return true
				default:
					send(tag + " OK done")
					return false
				}
			})
			_, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				t.Fatalf("SplitHostPort(%q): %v", addr, err)
			}
			var port int
			if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
				t.Fatalf("parse port %q: %v", portStr, err)
			}
			js := `export function sync() { return host.imap.poll({ mailbox: "INBOX" }); }`
			sb := buildTestIMAPSandbox(t, js, host, port, "alice@example.com", "secret-pw", pool, addr, nil)
			_, callErr := sb.Call(context.Background(), "sync", map[string]any{})
			if callErr == nil {
				t.Fatalf("expected error for wire [%s], got nil", tc.wireCode)
			}
			if errors.Is(callErr, ErrIMAPAuthFailed) {
				t.Fatalf("wire [%s] must NOT be classified as ErrIMAPAuthFailed: %v", tc.wireCode, callErr)
			}
			var imapErr *imap.Error
			if !errors.As(callErr, &imapErr) || !strings.EqualFold(string(imapErr.Code), tc.wireCode) {
				t.Fatalf("expected parsed *imap.Error with code %q, got imapErr=%+v (err=%v)", tc.wireCode, imapErr, callErr)
			}
		})
	}
}

// --- PR-B Hardening Regressions (P0-4 & P1-4) ---

func TestIMAPP04_MIMECorruptTailUnpaddedBase64AndQP(t *testing.T) {
	// 1. Unit tests for decodeContentTransferEncoding:
	plainText := "Verification code: 842910 — please confirm your email at https://example.com/verify_ok"
	unpaddedB64 := base64.RawStdEncoding.EncodeToString([]byte(plainText))
	if strings.HasSuffix(unpaddedB64, "=") {
		t.Fatalf("expected RawStdEncoding without '=' padding, got %q", unpaddedB64)
	}
	gotB64, truncB64 := decodeContentTransferEncoding([]byte(unpaddedB64), "base64", MaxIMAPTextPartBytes)
	if string(gotB64) != plainText || truncB64 {
		t.Fatalf("unpadded base64 got (%q, trunc=%v), want (%q, false)", string(gotB64), truncB64, plainText)
	}

	// Base64 with trailing corrupt byte must keep decoded readable prefix (never dump raw base64).
	corruptTailB64 := base64.StdEncoding.EncodeToString([]byte(plainText)) + "!!!"
	gotCorruptB64, _ := decodeContentTransferEncoding([]byte(corruptTailB64), "base64", MaxIMAPTextPartBytes)
	if !strings.Contains(string(gotCorruptB64), "Verification code: 842910") || strings.Contains(string(gotCorruptB64), unpaddedB64[:16]) {
		t.Fatalf("corrupt-tail base64 leaked raw base64 or lost prefix: %q", string(gotCorruptB64))
	}

	// Quoted-printable with trailing dangling '=' flaw must keep decoded readable prefix.
	qpWithTailFlaw := "Hello =E4=B8=AD=E6=96=87 body line=\r\ncontinued text="
	gotQP, _ := decodeContentTransferEncoding([]byte(qpWithTailFlaw), "quoted-printable", MaxIMAPTextPartBytes)
	if !strings.Contains(string(gotQP), "Hello 中文 body linecontinued text") {
		t.Fatalf("QP with trailing '=' lost decoded prefix: %q", string(gotQP))
	}

	// Zero-byte fallback on completely invalid base64 still strictly bounds output to maxBytes.
	bogus := bytes.Repeat([]byte("!"), 1024)
	gotFallback, truncFallback := decodeContentTransferEncoding(bogus, "base64", 64)
	if len(gotFallback) != 64 || !truncFallback {
		t.Fatalf("zero-byte fallback must truncate to maxBytes=64, got len=%d trunc=%v", len(gotFallback), truncFallback)
	}

	// 2. End-to-end IMAP fetchMessages with unpadded Base64 and flawed-tail QP messages.
	host := "imap.p04-mime.test"
	h := startIMAPMemHarness(t, host, "alice@p04.test", "pw-p04")

	rawB64Mail := "From: notify@example.com\r\n" +
		"To: alice@p04.test\r\n" +
		"Subject: Unpadded Base64 Mail\r\n" +
		"Message-ID: <p04-b64@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		unpaddedB64 + "\r\n"
	uid1 := h.appendMessage(t, "INBOX", rawB64Mail, time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC))

	rawQPMail := "From: notify@example.com\r\n" +
		"To: alice@p04.test\r\n" +
		"Subject: Flawed Tail QP Mail\r\n" +
		"Message-ID: <p04-qp@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n\r\n" +
		"Order =E7=A1=AE=E8=AE=A4=E7=A0=81 998877="
	uid2 := h.appendMessage(t, "INBOX", rawQPMail, time.Date(2026, 2, 1, 10, 5, 0, 0, time.UTC))

	js := `export function sync(ctx) { return host.imap.fetchMessages({ mailbox: "INBOX", uids: ctx.uids, max_body_bytes: 32768 }); }`
	sb := buildTestIMAPSandbox(t, js, host, h.port, "alice@p04.test", "pw-p04", h.rootPool, h.addr, nil)
	resRaw, err := sb.Call(context.Background(), "sync", map[string]any{"uids": []int{int(uid1), int(uid2)}})
	if err != nil {
		t.Fatalf("fetchMessages failed: %v", err)
	}
	msgs := mustJSONMap(t, resRaw)["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	b1 := msgs[0].(map[string]any)["body_text"].(string)
	if b1 != plainText || strings.Contains(b1, unpaddedB64[:16]) {
		t.Fatalf("m1 body = %q, want %q", b1, plainText)
	}
	b2 := msgs[1].(map[string]any)["body_text"].(string)
	if !strings.Contains(b2, "Order 确认码 998877") {
		t.Fatalf("m2 body = %q, want decoded Chinese QP text", b2)
	}
}

func TestIMAPP04_Large400KiBGBKMailDecodesWithoutMojibake(t *testing.T) {
	// Construct a ~400 KiB GBK payload (~204,800 Hanzi -> ~614 KiB UTF-8, > 512 KiB).
	phraseUTF8 := "邮件通知正文测试" // 8 Hanzi = 16 GBK bytes, 24 UTF-8 bytes
	phraseGBK, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(phraseUTF8))
	if err != nil {
		t.Fatalf("encode GBK phrase: %v", err)
	}
	repeatCount := (400 * 1024) / len(phraseGBK)
	gbkBody := bytes.Repeat(phraseGBK, repeatCount)
	if len(gbkBody) < 390*1024 || len(gbkBody) > MaxIMAPTextPartBytes {
		t.Fatalf("unexpected gbkBody size %d", len(gbkBody))
	}

	// Direct decodeBodyCharset check (no U+FFFD mojibake).
	decoded := decodeBodyCharset(gbkBody, "GBK", MaxIMAPTextPartBytes*4)
	if strings.ContainsRune(decoded, '\uFFFD') {
		t.Fatalf("decodeBodyCharset produced U+FFFD mojibake for 400 KiB GBK body")
	}
	if !strings.HasPrefix(decoded, phraseUTF8) {
		t.Fatalf("decodeBodyCharset prefix mismatch: got %q", decoded[:min(len(decoded), 64)])
	}

	// End-to-end IMAP fetchMessages with 400 KiB 8bit GBK email.
	host := "imap.p04-gbk.test"
	h := startIMAPMemHarness(t, host, "alice@gbk.test", "pw-gbk")
	var rawBuf bytes.Buffer
	rawBuf.WriteString("From: billing@example.cn\r\n")
	rawBuf.WriteString("To: alice@gbk.test\r\n")
	rawBuf.WriteString("Subject: Large GBK Mail\r\n")
	rawBuf.WriteString("Message-ID: <p04-gbk-400k@example.cn>\r\n")
	rawBuf.WriteString("MIME-Version: 1.0\r\n")
	rawBuf.WriteString("Content-Type: text/plain; charset=gbk\r\n")
	rawBuf.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
	rawBuf.Write(gbkBody)
	rawBuf.WriteString("\r\n")

	uid := h.appendMessage(t, "INBOX", rawBuf.String(), time.Date(2026, 2, 1, 11, 0, 0, 0, time.UTC))

	js := `export function sync(ctx) { return host.imap.fetchMessages({ mailbox: "INBOX", uids: ctx.uids, max_body_bytes: 4096 }); }`
	sb := buildTestIMAPSandbox(t, js, host, h.port, "alice@gbk.test", "pw-gbk", h.rootPool, h.addr, nil)
	resRaw, err := sb.Call(context.Background(), "sync", map[string]any{"uids": []int{int(uid)}})
	if err != nil {
		t.Fatalf("fetchMessages 400 KiB GBK failed: %v", err)
	}
	msgs := mustJSONMap(t, resRaw)["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	m := msgs[0].(map[string]any)
	body := m["body_text"].(string)
	if strings.ContainsRune(body, '\uFFFD') {
		t.Fatalf("400 KiB GBK mail body contains U+FFFD mojibake: %q", body[:min(len(body), 120)])
	}
	if !strings.HasPrefix(body, phraseUTF8) {
		t.Fatalf("400 KiB GBK mail body missing Chinese content: %q", body[:min(len(body), 120)])
	}
	if len(body) > 4096 || m["body_truncated"] != true {
		t.Fatalf("expected truncated <= 4096 bytes, got len=%d truncated=%v", len(body), m["body_truncated"])
	}
}

func TestIMAPP04_RFC2047LanguageTagAndSplitGBKHeader(t *testing.T) {
	// Encode "中文系统账单通知" in GBK, then intentionally split in the middle of a 2-byte GBK Hanzi!
	wantSubject := "中文系统账单通知"
	gbkBytes, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(wantSubject))
	if err != nil {
		t.Fatalf("encode GBK subject: %v", err)
	}
	// Split at odd byte boundary (3 bytes + rest) so the 2nd Hanzi ("文") is split across words!
	part1 := gbkBytes[:3]
	part2 := gbkBytes[3:]

	splitB64Header := fmt.Sprintf("=?GBK*zh-CN?B?%s?= \r\n\t=?GBK*zh-CN?B?%s?=",
		base64.StdEncoding.EncodeToString(part1),
		base64.StdEncoding.EncodeToString(part2),
	)
	dec := hostMIMEWordDecoder()
	if got := decodeRFC2047Header(dec, splitB64Header); got != wantSubject {
		t.Fatalf("split GBK*zh-CN B header = %q, want %q", got, wantSubject)
	}

	// Also verify Q-encoded split GBK Hanzi with RFC 2231 language suffix.
	var q1, q2 strings.Builder
	for _, b := range part1 {
		fmt.Fprintf(&q1, "=%02X", b)
	}
	for _, b := range part2 {
		fmt.Fprintf(&q2, "=%02X", b)
	}
	splitQHeader := fmt.Sprintf("=?gbk*zh-CN?Q?%s?= =?GBK*zh-CN?q?%s?=", q1.String(), q2.String())
	if got := decodeRFC2047Header(dec, splitQHeader); got != wantSubject {
		t.Fatalf("split GBK*zh-CN Q header = %q, want %q", got, wantSubject)
	}

	// End-to-end fetchMessages verification for RFC 2047 Subject & From display name.
	host := "imap.p04-rfc2047.test"
	h := startIMAPMemHarness(t, host, "alice@rfc2047.test", "pw-2047")
	rawMail := fmt.Sprintf(
		"From: %s <notify@example.cn>\r\n"+
			"To: alice@rfc2047.test\r\n"+
			"Subject: %s\r\n"+
			"Message-ID: <p04-2047@example.cn>\r\n"+
			"Content-Type: text/plain; charset=utf-8\r\n\r\n"+
			"ok\r\n",
		splitB64Header,
		splitB64Header,
	)
	uid := h.appendMessage(t, "INBOX", rawMail, time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC))

	js := `export function sync(ctx) { return host.imap.fetchMessages({ mailbox: "INBOX", uids: ctx.uids }); }`
	sb := buildTestIMAPSandbox(t, js, host, h.port, "alice@rfc2047.test", "pw-2047", h.rootPool, h.addr, nil)
	resRaw, err := sb.Call(context.Background(), "sync", map[string]any{"uids": []int{int(uid)}})
	if err != nil {
		t.Fatalf("fetchMessages RFC 2047 failed: %v", err)
	}
	m := mustJSONMap(t, resRaw)["messages"].([]any)[0].(map[string]any)
	if m["subject"] != wantSubject {
		t.Fatalf("decoded Subject = %q, want %q", m["subject"], wantSubject)
	}
	fromList := m["from"].([]any)
	if len(fromList) != 1 || fromList[0].(string) != wantSubject+" <notify@example.cn>" {
		t.Fatalf("decoded From = %#v, want [%q]", fromList, wantSubject+" <notify@example.cn>")
	}
}

type oneByteReadConn struct {
	net.Conn
}

func (c *oneByteReadConn) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return c.Conn.Read(p)
}

func TestIMAPP14_UntaggedIDLineStateMachineMergedFragmentedAndLiteral(t *testing.T) {
	cases := []struct {
		name           string
		fragmentOneBy1 bool
		idWirePayload  func(tag string) string
	}{
		{
			name: "merged_capability_and_id_in_single_packet",
			idWirePayload: func(tag string) string {
				return "* CAPABILITY IMAP4rev1 ID\r\n* ID (\"name\" \"Coremail\" \"version\" \"1.0\")\r\n" + tag + " OK ID completed\r\n"
			},
		},
		{
			name:           "one_byte_fragmented_with_escaped_quotes_and_parens",
			fragmentOneBy1: true,
			idWirePayload: func(tag string) string {
				return "* CAPABILITY IMAP4rev1 ID\r\n* ID (\"name\" \"Core\\\"mail (v2)\" \"vendor\" \"Net)Ease\")\r\n" + tag + " OK ID completed\r\n"
			},
		},
		{
			name:           "rfc3501_literal_containing_closing_paren_and_crlf",
			fragmentOneBy1: true,
			idWirePayload: func(tag string) string {
				lit := "Net)\r\nEase"
				return fmt.Sprintf("* ID (\"name\" {%d}\r\n%s \"version\" \"2.0\")\r\n%s OK ID completed\r\n", len(lit), lit, tag)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := fmt.Sprintf("imap.%s.test", strings.ReplaceAll(tc.name, "_", "-"))
			cert, pool := newTestIMAPCert(t, host)

			rawLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			tlsLn := tls.NewListener(rawLn, &tls.Config{
				Certificates: []tls.Certificate{cert},
				MinVersion:   tls.VersionTLS12,
			})
			t.Cleanup(func() { _ = tlsLn.Close() })

			go func() {
				for {
					c, aErr := tlsLn.Accept()
					if aErr != nil {
						return
					}
					go func(conn net.Conn) {
						defer conn.Close()
						_, _ = conn.Write([]byte("* OK IMAP4rev1 ready\r\n"))
						br := bufio.NewReader(conn)
						for {
							rawLine, rErr := br.ReadString('\n')
							if rErr != nil {
								return
							}
							trimmed := strings.TrimRight(rawLine, "\r\n")
							parts := strings.SplitN(trimmed, " ", 2)
							if len(parts) < 2 {
								continue
							}
							tag, cmd := parts[0], parts[1]
							up := strings.ToUpper(cmd)
							switch {
							case strings.HasPrefix(up, "CAPABILITY"):
								_, _ = conn.Write([]byte("* CAPABILITY IMAP4rev1 ID\r\n" + tag + " OK CAPABILITY\r\n"))
							case strings.HasPrefix(up, "LOGIN "):
								_, _ = conn.Write([]byte(tag + " OK LOGIN\r\n"))
							case strings.HasPrefix(up, "ID "):
								// Write the entire response in a single write (merged packet) or let client read 1-byte chunks.
								_, _ = conn.Write([]byte(tc.idWirePayload(tag)))
							case strings.HasPrefix(up, "EXAMINE "):
								_, _ = conn.Write([]byte("* 0 EXISTS\r\n* OK [UIDVALIDITY 777] ok\r\n* OK [UIDNEXT 1] ok\r\n" + tag + " OK [READ-ONLY] EXAMINE\r\n"))
							case strings.HasPrefix(up, "LOGOUT"):
								_, _ = conn.Write([]byte("* BYE\r\n" + tag + " OK LOGOUT\r\n"))
								return
							default:
								_, _ = conn.Write([]byte(tag + " BAD unexpected: " + cmd + "\r\n"))
							}
						}
					}(c)
				}
			}()

			addr := rawLn.Addr().String()
			_, portStr, _ := net.SplitHostPort(addr)
			var port int
			_, _ = fmt.Sscanf(portStr, "%d", &port)

			js := `export function sync() { return host.imap.poll({ mailbox: "INBOX" }); }`
			sb := buildTestIMAPSandbox(t, js, host, port, "alice@example.com", "pw-id", pool, addr, func(o *SandboxOptions) {
				if tc.fragmentOneBy1 {
					origDial := o.RawDialContext
					o.RawDialContext = func(ctx context.Context, network, a string) (net.Conn, error) {
						c, dErr := origDial(ctx, network, a)
						if dErr != nil {
							return nil, dErr
						}
						return &oneByteReadConn{Conn: c}, nil
					}
				}
			})

			resRaw, callErr := sb.Call(context.Background(), "sync", map[string]any{})
			if callErr != nil {
				t.Fatalf("IMAP poll with %s failed: %v", tc.name, callErr)
			}
			resObj := mustJSONMap(t, resRaw)
			if toInt64(resObj["uid_validity"]) != 777 {
				t.Fatalf("expected uid_validity=777, got %#v", resObj)
			}
		})
	}
}

func TestIMAPP14_SOCKS5HandshakeCancelWithinOneSecond(t *testing.T) {
	// Local TCP proxy that accepts TCP connections and hangs forever during SOCKS5 handshake.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen stalled socks5 proxy: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan struct{}, 2)
	var acceptedConns sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			acceptedConns.Lock()
			conns = append(conns, c)
			acceptedConns.Unlock()
			select {
			case accepted <- struct{}{}:
			default:
			}
			// Intentionally never reply to SOCKS5 greeting -> simulate stalled proxy.
		}
	}()
	t.Cleanup(func() {
		acceptedConns.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		acceptedConns.Unlock()
	})

	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			ep := &ApprovedIMAPEndpoint{
				Host:      "imap.stalled-socks.example",
				Port:      993,
				SecretRef: "imap_password",
			}
			ng, err := NewNetworkGuard(NetworkPolicy{
				InstanceID:                   "inst-stalled-socks",
				ApprovedIMAPEndpoint:         ep,
				IMAPCredentialBoundEndpoint:  ep.EndpointKey(),
				IMAPCredentialBoundSecretRef: ep.SecretRef,
				ProxyMode:                    domain.NetworkProxyModeManual,
				ProxyURL:                     fmt.Sprintf("%s://%s", scheme, ln.Addr().String()),
			})
			if err != nil {
				t.Fatalf("NewNetworkGuard: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				_, dErr := ng.DialGuardedTLS(ctx, *ep)
				errCh <- dErr
			}()

			select {
			case <-accepted:
			case <-time.After(2 * time.Second):
				cancel()
				t.Fatal("timed out waiting for proxy TCP accept")
			}

			cancelAt := time.Now()
			cancel()
			select {
			case dialErr := <-errCh:
				elapsed := time.Since(cancelAt)
				if dialErr == nil {
					t.Fatal("expected DialGuardedTLS to fail on canceled stalled SOCKS5 handshake")
				}
				if elapsed > time.Second {
					t.Fatalf("SOCKS5 handshake cancel took %v (> 1s)", elapsed)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("DialGuardedTLS remained blocked > 2s after context cancellation during SOCKS5 handshake")
			}
		})
	}
}
