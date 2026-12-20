package ui

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/mcpserver"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type uiStaticIMAPResolver map[string][]net.IPAddr

func (r uiStaticIMAPResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := r[strings.ToLower(host)]; ok {
		return ips, nil
	}
	return nil, fmt.Errorf("unknown host %s", host)
}

type uiIMAPLiteral struct {
	r    *bytes.Reader
	size int64
}

func (m *uiIMAPLiteral) Read(p []byte) (int, error) { return m.r.Read(p) }
func (m *uiIMAPLiteral) Size() int64                { return m.size }

func newUIIMAPTestCert(t *testing.T, dnsNames ...string) (tls.Certificate, *x509.CertPool) {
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

func startUIIMAPMemServer(t *testing.T, cert tls.Certificate, user, pass string) (*imapmemserver.User, string, int) {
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
	return u, rawLn.Addr().String(), rawLn.Addr().(*net.TCPAddr).Port
}

func appendUIMail(t *testing.T, u *imapmemserver.User, mailbox, raw string, date time.Time) {
	t.Helper()
	if _, err := u.Append(mailbox, &uiIMAPLiteral{
		r:    bytes.NewReader([]byte(raw)),
		size: int64(len(raw)),
	}, &imap.AppendOptions{Time: date.UTC()}); err != nil {
		t.Fatalf("append mail to %s: %v", mailbox, err)
	}
}

func extractMCPText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("empty MCP CallToolResult: %+v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

// TestOfficialIMAPSourceDesktopUIEndToEnd covers the complete PR-2 Desktop UI E2E flow:
//  1. Official catalog preview & install of postperch.imap-source v1.0.0 (0 preinstalled on fresh start),
//     verifying the dedicated "只读 IMAP 邮箱接入" permission preview & privacy notices;
//  2. Read-only TestConnection via UI button + SyncNow ingesting 3 email kinds;
//  3. Default MCP hiding across ALL 5 MCP tools (entity_list, entity_get, entity_triage, message_get, event_list),
//     then toggling "允许本地 MCP（AI 客户端）检索此来源内容" ON in UI and verifying all 5 tools expose emails;
//  4. Inbox source quick filter bar rendering 全部 · 直达邮件 · 订阅通讯 · 自动通知 and accurately filtering each kind;
//  5. Modifying imap_host triggers derived target approval UI + imap-credential-rebind-notice until password re-saved.
func TestOfficialIMAPSourceDesktopUIEndToEnd(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	imapHost := "imap.e2e.example"
	rebindHost := "imap.rebind-e2e.example"
	username := "alice@e2e.example"
	password := "e2e-imap-app-pass-1"

	cert, pool := newUIIMAPTestCert(t, imapHost, rebindHost)
	imapUser, imapAddr, imapPort := startUIIMAPMemServer(t, cert, username, password)

	// Seed 3 emails covering all 3 mail kinds: mail.direct, mail.newsletter, mail.automated
	appendUIMail(t, imapUser, "INBOX", strings.Join([]string{
		"Message-ID: <ui-e2e-direct@e2e.example>",
		"From: Bob <bob@e2e.example>",
		"To: Alice <alice@e2e.example>",
		"Subject: 直达邮件：下周发布评审",
		"Date: " + now.Add(-30*time.Minute).Format(time.RFC1123Z),
		"Content-Type: text/plain; charset=utf-8",
		"MIME-Version: 1.0",
		"",
		"请确认下周二上午十点的发布评审议程。",
	}, "\r\n"), now.Add(-30*time.Minute))

	appendUIMail(t, imapUser, "INBOX", strings.Join([]string{
		"Message-ID: <ui-e2e-news@e2e.example>",
		"From: Weekly Digest <digest@news.example>",
		"To: Alice <alice@e2e.example>",
		"Subject: 订阅通讯：Go 架构周报第 99 期",
		"List-Unsubscribe: <mailto:unsub@news.example>",
		"Date: " + now.Add(-20*time.Minute).Format(time.RFC1123Z),
		"Content-Type: text/plain; charset=utf-8",
		"MIME-Version: 1.0",
		"",
		"本期精选纯 Go 原生桌面应用实践。",
	}, "\r\n"), now.Add(-20*time.Minute))

	appendUIMail(t, imapUser, "INBOX", strings.Join([]string{
		"Message-ID: <ui-e2e-auto@e2e.example>",
		"From: System <no-reply@alerts.example>",
		"To: Alice <alice@e2e.example>",
		"Subject: 自动通知：夜间构建已完成",
		"Auto-Submitted: auto-generated",
		"Date: " + now.Add(-10*time.Minute).Format(time.RFC1123Z),
		"Content-Type: text/plain; charset=utf-8",
		"MIME-Version: 1.0",
		"",
		"流水线 #1024 已构建成功。",
	}, "\r\n"), now.Add(-10*time.Minute))

	// 1. Fresh Desktop startup using real production OfficialCatalog() (zero preinstalled plugins).
	svc, err := application.NewAppService(ctx, application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "imap-ui-e2e-sha",
			Injected:       true,
		},
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      &controllableAutostart{},
		PluginSchedulerOptions: &scheduler.ManagerOptions{
			TLSRootCAs: pool,
			Resolver: uiStaticIMAPResolver{
				imapHost:   {{IP: net.ParseIP("93.184.216.51")}},
				rebindHost: {{IP: net.ParseIP("93.184.216.52")}},
			},
			RawDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, imapAddr)
			},
			NetworkSettings: &domain.NetworkSettings{
				ProxyMode:      domain.NetworkProxyModeDirect,
				AllowTUNFakeIP: false,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if initialPlugins, err := svc.ListPlugins(ctx, nil); err != nil || len(initialPlugins) != 0 {
		t.Fatalf("fresh Desktop startup MUST have 0 preinstalled plugins, got %d (err=%v)", len(initialPlugins), err)
	}

	tt, view := mountObservableMainView(t, svc, MainViewOptions{}, 1280, 800)

	// 2. Navigate to 插件管理 and verify postperch.imap-source appears in 「官方插件目录」.
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if !tt.HasText("官方插件目录") || !tt.HasText("IMAP 只读邮箱来源") {
		t.Fatalf("expected official catalog entry 'IMAP 只读邮箱来源', got texts: %v", tt.Texts())
	}

	// 3. Open static zero-execution permission preview for postperch.imap-source.
	if err := tt.Click("official-catalog-import-postperch.imap-source"); err != nil {
		t.Fatalf("click official-catalog-import-postperch.imap-source: %v", err)
	}
	tt.Frame()

	if _, ok := tt.Find("review-imap-permissions"); !ok {
		t.Fatalf("expected review-imap-permissions block in install review dialog, texts=%v", tt.Texts())
	}
	modalTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"IMAP 只读邮箱来源 · v1.0.0",
		"零代码执行预审",
		"只读 IMAP 邮箱接入",
		"imap_password",
		"Implicit TLS",
		"SQLite",
		"MCP",
		"30 秒（默认 15 秒）",
	} {
		if !strings.Contains(modalTexts, want) {
			t.Fatalf("IMAP review modal missing %q;\ntexts:\n%s", want, modalTexts)
		}
	}

	// 4. Fill IMAP config + write-only secret in review modal and install.
	scrollAreaDown(t, tt, "plugin-review-scroll", 480)
	if err := tt.Focus("review-cfg-imap_host"); err != nil {
		t.Fatalf("focus review-cfg-imap_host: %v", err)
	}
	tt.Type(imapHost)
	if err := tt.Focus("review-cfg-imap_port"); err != nil {
		t.Fatalf("focus review-cfg-imap_port: %v", err)
	}
	// Replace default "993" with ephemeral local TLS test server port
	view.controller().plugins.reviewCfgStrSignals["imap_port"].Set(fmt.Sprintf("%d", imapPort))
	view.controller().plugins.recomputeReviewDerivedTargets()
	if err := tt.Focus("review-cfg-username"); err != nil {
		t.Fatalf("focus review-cfg-username: %v", err)
	}
	tt.Type(username)
	scrollAreaDown(t, tt, "plugin-review-scroll", 600)
	if err := tt.Focus("review-secret-imap_password"); err != nil {
		t.Fatalf("focus review-secret-imap_password: %v", err)
	}
	tt.Type(password)
	tt.Frame()

	// Verify live derived IMAP endpoint is displayed before confirmation
	liveModalText := strings.Join(tt.Texts(), "\n")
	wantEndpoint := fmt.Sprintf("imaps://%s:%d", imapHost, imapPort)
	if !strings.Contains(liveModalText, wantEndpoint) {
		t.Fatalf("expected live derived IMAP endpoint %q in review modal;\ntexts:\n%s", wantEndpoint, liveModalText)
	}

	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	installed, err := svc.ListPlugins(ctx, nil)
	if err != nil || len(installed) != 1 || installed[0].PluginID != "postperch.imap-source" {
		t.Fatalf("expected 1 installed postperch.imap-source instance, got %+v (err=%v)", installed, err)
	}
	inst := installed[0]
	assertNoForbiddenInternalCopy(t, tt, password)

	// 5. Trigger read-only TestConnection via UI button and confirm Chinese summary feedback.
	if err := tt.Click("测试连接"); err != nil {
		t.Fatalf("click 测试连接: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var tcFeedback string
	for time.Now().Before(deadline) {
		tt.Frame()
		joined := strings.Join(tt.Texts(), "\n")
		if strings.Contains(joined, "连接测试成功") {
			tcFeedback = joined
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if tcFeedback == "" || !strings.Contains(tcFeedback, "INBOX") {
		t.Fatalf("expected TestConnection success with INBOX summary, got:\n%s", tcFeedback)
	}

	// 6. Trigger SyncNow -> ingests all 3 email kinds with default 900s conservative poll interval.
	sum, err := svc.SyncPluginNow(ctx, inst.InstanceID)
	if err != nil || sum.Committed != 3 {
		t.Fatalf("SyncPluginNow(postperch.imap-source): sum=%+v err=%v", sum, err)
	}
	if sum.NextDelay != 900*time.Second {
		t.Fatalf("expected default poll_interval_seconds 900s, got %v", sum.NextDelay)
	}

	allEnts, err := svc.ListEntities(ctx, domain.EntityListInput{})
	if err != nil || len(allEnts.Entities) != 3 {
		t.Fatalf("ListEntities expected 3 IMAP entities, got %d (err=%v)", len(allEnts.Entities), err)
	}
	byKind := make(map[string]domain.EntityListItem, 3)
	for _, ent := range allEnts.Entities {
		byKind[ent.HeadKind] = ent
	}
	directEnt, okDirect := byKind["mail.direct"]
	newsEnt, okNews := byKind["mail.newsletter"]
	autoEnt, okAuto := byKind["mail.automated"]
	if !okDirect || !okNews || !okAuto {
		t.Fatalf("expected all 3 mail kinds synced, got keys: %#v", byKind)
	}

	// 7. Enable local MCP server and verify ALL 5 MCP tools hide IMAP emails by default!
	mcpStatus, err := svc.EnableMCP(ctx, mcpserver.EnableOptions{})
	if err != nil {
		t.Fatalf("EnableMCP: %v", err)
	}
	mcpToken, err := svc.MCP().Token()
	if err != nil || mcpToken == "" {
		t.Fatalf("MCP Token: %v", err)
	}
	httpClient := &http.Client{Transport: &r7AuthRoundTripper{token: mcpToken}}
	defer httpClient.CloseIdleConnections()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "imap-ui-e2e-mcp", Version: "1.0.0"}, nil)
	connCtx, cancelConn := context.WithTimeout(ctx, 5*time.Second)
	defer cancelConn()
	mcpSess, err := mcpClient.Connect(connCtx, &mcp.StreamableClientTransport{
		Endpoint:   mcpStatus.Endpoint,
		HTTPClient: httpClient,
		MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("mcpClient.Connect: %v", err)
	}
	defer func() { _ = mcpSess.Close() }()

	// 7a. Default hidden checks across all 5 MCP tools
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEntityList, Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("entity_list (hidden): err=%v res=%+v", err, res)
	} else {
		var out domain.EntityListOutput
		if uErr := json.Unmarshal([]byte(extractMCPText(t, res)), &out); uErr != nil || len(out.Entities) != 0 {
			t.Fatalf("default hidden IMAP emails MUST NOT appear in entity_list, got %d (err=%v)", len(out.Entities), uErr)
		}
	}
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEntityGet, Arguments: map[string]any{"entity_id": directEnt.ID}}); err != nil || !res.IsError || !strings.Contains(extractMCPText(t, res), "not_found") {
		t.Fatalf("default hidden IMAP entity_get MUST return not_found, got err=%v res=%+v", err, res)
	}
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEntityTriage, Arguments: map[string]any{
		"entity_id":         directEnt.ID,
		"expected_revision": directEnt.TriageRevision,
		"based_on_seq":      directEnt.ObservationSeq,
		"triage_status":     "triaged",
	}}); err != nil || !res.IsError || !strings.Contains(extractMCPText(t, res), "not_found") {
		t.Fatalf("default hidden IMAP entity_triage MUST return not_found, got err=%v res=%+v", err, res)
	}
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolMessageGet, Arguments: map[string]any{"message_id": directEnt.HeadMessageID}}); err != nil || !res.IsError || !strings.Contains(extractMCPText(t, res), "not_found") {
		t.Fatalf("default hidden IMAP message_get MUST return not_found, got err=%v res=%+v", err, res)
	}
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEventList, Arguments: map[string]any{"after_seq": 0}}); err != nil || res.IsError {
		t.Fatalf("event_list (hidden): err=%v res=%+v", err, res)
	} else {
		var evOut domain.EventListOutput
		if uErr := json.Unmarshal([]byte(extractMCPText(t, res)), &evOut); uErr != nil || len(evOut.Events) != 0 || evOut.LatestSeq != 0 {
			t.Fatalf("default hidden IMAP emails MUST NOT leak via event_list, got %+v (err=%v)", evOut, uErr)
		}
	}

	// 8. Switch to Inbox (nav-待分拣) and verify source quick filter bar renders
	//    全部 · 直达邮件 · 订阅通讯 · 自动通知 and accurately filters each kind!
	if err := tt.Click("nav-待分拣"); err != nil {
		t.Fatalf("click nav-待分拣: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	ctrl := view.controller()
	ctrl.SetSourceFilter(inst.InstanceID)
	waitForInboxIdle(t, tt, view)
	tt.Frame()

	if _, ok := tt.Find("kind-filter-bar"); !ok {
		t.Fatalf("expected kind-filter-bar visible for 3-kind IMAP source, texts=%v", tt.Texts())
	}
	gotKinds := ctrl.availableKinds.Peek()
	gotLabels := make([]string, 0, len(gotKinds))
	for _, opt := range gotKinds {
		gotLabels = append(gotLabels, opt.Label)
	}
	for _, wantLbl := range []string{"直达邮件", "订阅通讯", "自动通知"} {
		if !slices.Contains(gotLabels, wantLbl) {
			t.Fatalf("availableKinds missing label %q, got %#v", wantLbl, gotKinds)
		}
	}
	for _, pill := range []string{
		"kind-filter-all",
		"kind-filter-mail.direct",
		"kind-filter-mail.newsletter",
		"kind-filter-mail.automated",
	} {
		if _, found := tt.Find(pill); !found {
			t.Fatalf("expected kind filter pill %q rendered", pill)
		}
	}

	// Click each kind pill and verify exact filtering
	kindExpect := []struct {
		pill     string
		wantID   string
		wantKind string
	}{
		{"kind-filter-mail.direct", directEnt.ID, "mail.direct"},
		{"kind-filter-mail.newsletter", newsEnt.ID, "mail.newsletter"},
		{"kind-filter-mail.automated", autoEnt.ID, "mail.automated"},
	}
	for _, tc := range kindExpect {
		if err := tt.Click(tc.pill); err != nil {
			t.Fatalf("click %s: %v", tc.pill, err)
		}
		waitForInboxIdle(t, tt, view)
		tt.Frame()
		ents := ctrl.listState.Peek().entities
		if len(ents) != 1 || ents[0].ID != tc.wantID || ents[0].HeadKind != tc.wantKind {
			t.Fatalf("pill %s filtered entities = %+v, want single %s (%s)", tc.pill, ents, tc.wantID, tc.wantKind)
		}
	}
	if err := tt.Click("kind-filter-all"); err != nil {
		t.Fatalf("click kind-filter-all: %v", err)
	}
	waitForInboxIdle(t, tt, view)
	if len(ctrl.listState.Peek().entities) != 3 {
		t.Fatalf("expected 3 entities under kind-filter-all, got %d", len(ctrl.listState.Peek().entities))
	}

	// 9. Navigate back to Plugins Management, toggle "允许本地 MCP（AI 客户端）检索此来源内容" ON,
	//    and verify all 5 MCP tools now expose IMAP emails!
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("source-mcp-visible-checkbox"); !ok {
		scrollAreaDown(t, tt, "plugin-detail-scroll", 250)
	}
	if err := tt.Click("source-mcp-visible-checkbox"); err != nil {
		t.Fatalf("click source-mcp-visible-checkbox ON: %v", err)
	}
	tt.Frame()

	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEntityList, Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("entity_list (visible): err=%v res=%+v", err, res)
	} else {
		var out domain.EntityListOutput
		if uErr := json.Unmarshal([]byte(extractMCPText(t, res)), &out); uErr != nil || len(out.Entities) != 3 {
			t.Fatalf("visible IMAP source MUST expose 3 entities in entity_list, got %d (err=%v)", len(out.Entities), uErr)
		}
	}
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEntityGet, Arguments: map[string]any{"entity_id": directEnt.ID}}); err != nil || res.IsError {
		t.Fatalf("visible IMAP entity_get failed: err=%v res=%+v", err, res)
	}
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolMessageGet, Arguments: map[string]any{"message_id": directEnt.HeadMessageID}}); err != nil || res.IsError {
		t.Fatalf("visible IMAP message_get failed: err=%v res=%+v", err, res)
	}
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEventList, Arguments: map[string]any{"after_seq": 0}}); err != nil || res.IsError {
		t.Fatalf("visible IMAP event_list failed: err=%v res=%+v", err, res)
	} else {
		var evOut domain.EventListOutput
		if uErr := json.Unmarshal([]byte(extractMCPText(t, res)), &evOut); uErr != nil || len(evOut.Events) == 0 {
			t.Fatalf("visible IMAP source MUST expose events via event_list, got %+v (err=%v)", evOut, uErr)
		}
	}
	if res, err := mcpSess.CallTool(ctx, &mcp.CallToolParams{Name: mcpserver.ToolEntityTriage, Arguments: map[string]any{
		"entity_id":         autoEnt.ID,
		"expected_revision": autoEnt.TriageRevision,
		"based_on_seq":      autoEnt.ObservationSeq,
		"triage_status":     "dismissed",
		"summary":           "自动构建通知已阅",
	}}); err != nil || res.IsError {
		t.Fatalf("visible IMAP entity_triage failed: err=%v res=%+v", err, res)
	}

	// 10. Modify imap_host in UI -> verify derived-hosts-approval-box appears with IMAP rebind guidance,
	//     approve & save WITHOUT re-saving password -> verify imap-credential-rebind-notice appears!
	pc := view.controller().plugins
	pc.cfgStrSignals["imap_host"].Set(rebindHost)
	es := pc.editState.Peek()
	pc.recomputeDerivedDiff(es.Manifest, es.Approval, es.ConfigSpecs, es.BaseConfig)
	tt.Frame()

	scrollAreaDown(t, tt, "plugin-detail-scroll", 900)
	if _, ok := tt.Find("derived-hosts-approval-box"); !ok {
		t.Fatalf("expected derived-hosts-approval-box after editing imap_host, texts=%v", tt.Texts())
	}
	detailTexts := strings.Join(tt.Texts(), "\n")
	wantNewEndpoint := fmt.Sprintf("imaps://%s:%d", rebindHost, imapPort)
	if !strings.Contains(detailTexts, wantNewEndpoint) || !strings.Contains(detailTexts, "既有密码不会自动发往新服务器") {
		t.Fatalf("derived approval box missing endpoint %q or rebind warning;\ntexts:\n%s", wantNewEndpoint, detailTexts)
	}

	scrollAreaDown(t, tt, "plugin-detail-scroll", 400)
	if err := tt.Click("确认授权派生地址"); err != nil {
		t.Fatalf("click 确认授权派生地址: %v", err)
	}
	tt.Frame()
	if err := tt.Click("plugin-save-config"); err != nil {
		t.Fatalf("click plugin-save-config: %v", err)
	}
	tt.Frame()

	// Scroll back to top of detail pane to verify imap-credential-rebind-notice banner
	scrollAreaDown(t, tt, "plugin-detail-scroll", -1400)
	if _, ok := tt.Find("imap-credential-rebind-notice"); !ok {
		t.Fatalf("expected imap-credential-rebind-notice banner after changing imap_host without re-saving password, texts=%v", tt.Texts())
	}

	// Re-save password -> banner clears cleanly and secret never leaks
	if err := svc.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "e2e-imap-app-pass-2"}); err != nil {
		t.Fatalf("SetPluginSecrets rebind: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("imap-credential-rebind-notice"); ok {
		t.Fatal("expected imap-credential-rebind-notice cleared after re-saving imap_password")
	}
	assertNoForbiddenInternalCopy(t, tt, password, "e2e-imap-app-pass-2")
	assertReactiveHygiene(t, tt)
}
