package scheduler

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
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
	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

type officialIMAPMemLiteral struct {
	r    *bytes.Reader
	size int64
}

func (m *officialIMAPMemLiteral) Read(p []byte) (int, error) { return m.r.Read(p) }
func (m *officialIMAPMemLiteral) Size() int64                { return m.size }

// uidValidityOverrideSession wraps an imapmemserver session so tests can deterministically
// rotate UIDVALIDITY without sleeping on Unix-second boundaries.
type uidValidityOverrideSession struct {
	imapserver.Session
	offset *atomic.Uint32
}

func (s *uidValidityOverrideSession) Select(mailbox string, options *imap.SelectOptions) (*imap.SelectData, error) {
	data, err := s.Session.Select(mailbox, options)
	if err != nil || data == nil {
		return data, err
	}
	cp := *data
	cp.UIDValidity += s.offset.Load()
	return &cp, nil
}

type officialIMAPTestEnv struct {
	t                 *testing.T
	host              string
	username          string
	password          string
	addr              string
	port              int
	cert              tls.Certificate
	rootPool          *tls.Config
	memMu             sync.RWMutex
	memSrv            *imapmemserver.Server
	user              *imapmemserver.User
	uidValidityOffset atomic.Uint32

	st        *store.SQLiteStore
	bus       *service.ResourceEventBus
	secStore  *memSecretsStore
	mgr       *Manager
	publicIP  string
	dialCount atomic.Int64
}

func newOfficialIMAPTestEnv(t *testing.T, host, username, password string) *officialIMAPTestEnv {
	t.Helper()
	cert, pool := newSchedulerTestCert(t, host)
	memSrv := imapmemserver.New()
	u := imapmemserver.NewUser(username, password)
	memSrv.AddUser(u)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatalf("create INBOX: %v", err)
	}

	env := &officialIMAPTestEnv{
		t:        t,
		host:     host,
		username: username,
		password: password,
		cert:     cert,
		rootPool: &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12},
		memSrv:   memSrv,
		user:     u,
		publicIP: "93.184.216.42",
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
			env.memMu.RLock()
			curMem := env.memSrv
			env.memMu.RUnlock()
			return &uidValidityOverrideSession{
				Session: curMem.NewSession(),
				offset:  &env.uidValidityOffset,
			}, nil, nil
		},
		Caps: imap.CapSet{
			imap.CapIMAP4rev1: {},
		},
		InsecureAuth: true,
	})
	env.addr = rawLn.Addr().String()
	env.port = rawLn.Addr().(*net.TCPAddr).Port
	go func() { _ = srv.Serve(tlsLn) }()

	st, err := store.Open(context.Background(), store.Options{
		DBPath:   filepath.Join(t.TempDir(), "desktop.sqlite"),
		LeaseTTL: 4 * time.Second,
	})
	if err != nil {
		_ = srv.Close()
		_ = tlsLn.Close()
		t.Fatalf("store.Open: %v", err)
	}
	bus := service.NewResourceEventBus()
	detach := bus.AttachStore(st)
	secStore := newMemSecretsStore()

	mgr := NewManager(ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         secStore,
		CatalogRootDir:  filepath.Join(t.TempDir(), "official-catalog"),
		OfficialCatalog: official.OfficialCatalog(),
		TLSRootCAs:      pool,
		Resolver: staticIMAPResolver{
			strings.ToLower(host): {{IP: net.ParseIP(env.publicIP)}},
		},
		RawDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			env.dialCount.Add(1)
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, env.addr)
		},
		NetworkSettings: &domain.NetworkSettings{
			ProxyMode:      domain.NetworkProxyModeDirect,
			AllowTUNFakeIP: false,
		},
	})
	if err := mgr.Start(context.Background()); err != nil {
		_ = st.Close()
		_ = srv.Close()
		_ = tlsLn.Close()
		t.Fatalf("mgr.Start: %v", err)
	}

	env.st = st
	env.bus = bus
	env.secStore = secStore
	env.mgr = mgr

	t.Cleanup(func() {
		mgr.Close(context.Background())
		detach()
		bus.Wait()
		_ = st.Close()
		_ = srv.Close()
		_ = tlsLn.Close()
	})
	return env
}

func (e *officialIMAPTestEnv) createMailbox(name string) {
	e.t.Helper()
	e.memMu.RLock()
	u := e.user
	e.memMu.RUnlock()
	if err := u.Create(name, nil); err != nil {
		e.t.Fatalf("create mailbox %q: %v", name, err)
	}
}

func (e *officialIMAPTestEnv) appendMail(mailbox string, raw string, internalDate time.Time) imap.UID {
	e.t.Helper()
	e.memMu.RLock()
	u := e.user
	e.memMu.RUnlock()
	res, err := u.Append(mailbox, &officialIMAPMemLiteral{
		r:    bytes.NewReader([]byte(raw)),
		size: int64(len(raw)),
	}, &imap.AppendOptions{
		Time: internalDate.UTC(),
	})
	if err != nil {
		e.t.Fatalf("append mail to %q: %v", mailbox, err)
	}
	return res.UID
}

func (e *officialIMAPTestEnv) resetServerWithNewUIDValidity(mailboxes ...string) {
	e.t.Helper()
	freshSrv := imapmemserver.New()
	freshUser := imapmemserver.NewUser(e.username, e.password)
	freshSrv.AddUser(freshUser)
	if len(mailboxes) == 0 {
		mailboxes = []string{"INBOX"}
	}
	for _, mb := range mailboxes {
		if err := freshUser.Create(mb, nil); err != nil {
			e.t.Fatalf("create mailbox %q on reset server: %v", mb, err)
		}
	}
	e.uidValidityOffset.Add(1000)
	e.memMu.Lock()
	e.memSrv = freshSrv
	e.user = freshUser
	e.memMu.Unlock()
}

func (e *officialIMAPTestEnv) installOfficialIMAP(cfgOverrides map[string]any, passwordOverride string) domain.PluginInstance {
	e.t.Helper()
	ctx := context.Background()
	artPath, err := e.mgr.MaterializeOfficialPlugin("postperch.imap-source")
	if err != nil {
		e.t.Fatalf("MaterializeOfficialPlugin(postperch.imap-source): %v", err)
	}
	prev, err := e.mgr.PreviewArtifact(artPath, "")
	if err != nil {
		e.t.Fatalf("PreviewArtifact(postperch.imap-source): %v", err)
	}
	cfg := map[string]any{
		"imap_host": e.host,
		"imap_port": e.port,
		"username":  e.username,
	}
	for k, v := range cfgOverrides {
		cfg[k] = v
	}
	pw := e.password
	if passwordOverride != "" {
		pw = passwordOverride
	}
	inst, err := e.mgr.InstallPlugin(ctx, InstallPluginInput{
		DisplayName:            "官方测试邮箱",
		ArtifactPath:           prev.ArtifactPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 cfg,
		Secrets:                map[string]string{"imap_password": pw},
		Enabled:                domain.Ptr(true),
		Paused:                 true,
	})
	if err != nil {
		e.t.Fatalf("InstallPlugin(postperch.imap-source): %v", err)
	}
	return inst
}

func (e *officialIMAPTestEnv) assertRemoteFlagsUnseen(mailbox string, expectedCount int) {
	e.t.Helper()
	rawConn, err := tls.Dial("tcp", e.addr, e.rootPool)
	if err != nil {
		e.t.Fatalf("dial verify imap: %v", err)
	}
	cli := imapclient.New(rawConn, nil)
	defer cli.Close()
	if err := cli.Login(e.username, e.password).Wait(); err != nil {
		e.t.Fatalf("verify login: %v", err)
	}
	sel, err := cli.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		e.t.Fatalf("verify examine %q: %v", mailbox, err)
	}
	if int(sel.NumMessages) != expectedCount {
		e.t.Fatalf("mailbox %q NumMessages = %d, want %d", mailbox, sel.NumMessages, expectedCount)
	}
	if expectedCount == 0 {
		return
	}
	var seqSet imap.SeqSet
	seqSet.AddRange(1, 0)
	msgs, err := cli.Fetch(seqSet, &imap.FetchOptions{Flags: true, UID: true}).Collect()
	if err != nil {
		e.t.Fatalf("verify fetch flags: %v", err)
	}
	for _, m := range msgs {
		if slices.Contains(m.Flags, imap.FlagSeen) {
			e.t.Fatalf("remote mailbox %q UID %d unexpectedly gained \\Seen flag: %v", mailbox, m.UID, m.Flags)
		}
	}
}

func (e *officialIMAPTestEnv) readCheckpoint(instanceID string) map[string]any {
	e.t.Helper()
	cp, found, err := e.st.SourceCheckpointGet(context.Background(), instanceID)
	if err != nil || !found {
		e.t.Fatalf("SourceCheckpointGet(%s): found=%v err=%v", instanceID, found, err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(cp.CheckpointJSON, &parsed); err != nil {
		e.t.Fatalf("unmarshal checkpoint: %v (raw=%s)", err, string(cp.CheckpointJSON))
	}
	return parsed
}

func makeRawRFC822(headers map[string]string, body string) string {
	var b strings.Builder
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s: %s\r\n", k, headers[k])
	}
	if _, hasCT := headers["Content-Type"]; !hasCT {
		b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	}
	b.WriteString("MIME-Version: 1.0\r\n\r\n")
	b.WriteString(body)
	return b.String()
}

// TestOfficialIMAPSourceEmptyInitAndFirstUID1NeverMissed verifies that initializing an empty
// mailbox records { initialized: true, last_uid: 0 } and the next sync explicitly passes
// after_uid: 0 so UID 1 is never missed (R1).
func TestOfficialIMAPSourceEmptyInitAndFirstUID1NeverMissed(t *testing.T) {
	ctx := context.Background()
	env := newOfficialIMAPTestEnv(t, "imap.empty-r1.example", "alice@example.com", "pw-empty-1")
	inst := env.installOfficialIMAP(map[string]any{
		"mailboxes":             []string{"INBOX"},
		"initial_lookback_days": 7,
	}, "")

	// 1. First sync on completely empty INBOX
	sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow #1 (empty inbox): %v", err)
	}
	if sum1.Committed != 0 {
		t.Fatalf("expected 0 committed on empty inbox, got %d", sum1.Committed)
	}
	cp1 := env.readCheckpoint(inst.InstanceID)
	boxes1 := cp1["mailboxes"].(map[string]any)
	inboxCP1 := boxes1["INBOX"].(map[string]any)
	if inboxCP1["initialized"] != true || inboxCP1["last_uid"].(float64) != 0 {
		t.Fatalf("empty inbox init checkpoint = %#v, want initialized=true last_uid=0", inboxCP1)
	}

	// 2. First ever message arrives at UID 1
	now := time.Now().UTC().Truncate(time.Second)
	uid1 := env.appendMail("INBOX", makeRawRFC822(map[string]string{
		"Message-ID": "<uid1-first@example.com>",
		"From":       "Bob <bob@example.com>",
		"To":         "Alice <alice@example.com>",
		"Subject":    "First UID 1 Arrival",
		"Date":       now.Format(time.RFC1123Z),
	}, "Hello UID 1!"), now)
	if uid1 != 1 {
		t.Fatalf("expected UID 1, got %d", uid1)
	}

	// 3. Second sync MUST pass explicit after_uid: 0 and capture UID 1
	sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow #2 (after UID 1): %v", err)
	}
	if sum2.Committed != 1 {
		t.Fatalf("expected UID 1 committed (1), got %d", sum2.Committed)
	}
	cp2 := env.readCheckpoint(inst.InstanceID)
	inboxCP2 := cp2["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
	if inboxCP2["last_uid"].(float64) != 1 || inboxCP2["initialized"] != true {
		t.Fatalf("checkpoint after UID 1 = %#v, want last_uid=1 initialized=true", inboxCP2)
	}
	listOut, err := env.st.MessageList(ctx, domain.MessageListInput{})
	if err != nil || len(listOut.Messages) != 1 || listOut.Messages[0].Title != "First UID 1 Arrival" {
		t.Fatalf("unexpected persisted messages: %+v (err=%v)", listOut.Messages, err)
	}
	env.assertRemoteFlagsUnseen("INBOX", 1)
}

// TestOfficialIMAPSourceLookbackWatermarkCutoffAndUIDValidityReset covers:
//  1. initial_lookback_days = 0 establishes watermark with zero historical backfill;
//  2. empty lookback window preserves baselineMaxUID watermark (never drops to 0);
//  3. internal_date exact UTC cutoff filters out messages slightly older than lookback;
//  4. UIDVALIDITY change resets mailbox checkpoint and deduplicates historical messages.
func TestOfficialIMAPSourceLookbackWatermarkCutoffAndUIDValidityReset(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("lookback_zero_watermark_only", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.lb0.example", "u@example.com", "pw-lb0")
		for i := 1; i <= 3; i++ {
			env.appendMail("INBOX", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<old-%d@example.com>", i),
				"From":       "old@example.com",
				"Subject":    fmt.Sprintf("Old #%d", i),
				"Date":       now.Add(-time.Duration(i) * time.Hour).Format(time.RFC1123Z),
			}, "old body"), now.Add(-time.Duration(i)*time.Hour))
		}
		inst := env.installOfficialIMAP(map[string]any{
			"initial_lookback_days": 0,
		}, "")

		sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow #1: %v", err)
		}
		if sum1.Committed != 0 {
			t.Fatalf("lookback=0 must commit 0 historical messages, got %d", sum1.Committed)
		}
		cp1 := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
		if cp1["initialized"] != true || cp1["last_uid"].(float64) != 3 {
			t.Fatalf("lookback=0 checkpoint = %#v, want initialized=true last_uid=3", cp1)
		}

		// New mail UID 4 arrives -> captured on next incremental sync
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<new-4@example.com>",
			"From":       "new@example.com",
			"Subject":    "Fresh #4",
			"Date":       now.Format(time.RFC1123Z),
		}, "fresh body"), now)
		sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow #2: %v", err)
		}
		if sum2.Committed != 1 {
			t.Fatalf("expected 1 new message after watermark, got %d", sum2.Committed)
		}
	})

	t.Run("empty_window_preserves_watermark_and_exact_utc_cutoff", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.cutoff.example", "u@example.com", "pw-cut")
		// Mailbox A: all emails outside 3-day lookback -> 0 committed, watermark still preserved at 2
		env.createMailbox("OldBox")
		env.appendMail("OldBox", makeRawRFC822(map[string]string{
			"Message-ID": "<very-old-1@example.com>",
			"From":       "a@example.com",
			"Subject":    "Very Old 1",
		}, "old"), now.Add(-15*24*time.Hour))
		env.appendMail("OldBox", makeRawRFC822(map[string]string{
			"Message-ID": "<very-old-2@example.com>",
			"From":       "a@example.com",
			"Subject":    "Very Old 2",
		}, "old"), now.Add(-10*24*time.Hour))

		// Mailbox INBOX: one email just BEFORE exact 3-day cutoff (3d + 2h ago, hit by padded SINCE),
		// and one email INSIDE 3-day cutoff (2h ago).
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<just-outside@example.com>",
			"From":       "a@example.com",
			"Subject":    "Outside Cutoff",
			"Date":       now.Add(-(3*24*time.Hour + 2*time.Hour)).Format(time.RFC1123Z),
		}, "outside"), now.Add(-(3*24*time.Hour + 2*time.Hour)))
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<inside-window@example.com>",
			"From":       "a@example.com",
			"Subject":    "Inside Cutoff",
			"Date":       now.Add(-2 * time.Hour).Format(time.RFC1123Z),
		}, "inside"), now.Add(-2*time.Hour))

		inst := env.installOfficialIMAP(map[string]any{
			"mailboxes":             []string{"OldBox", "INBOX"},
			"initial_lookback_days": 3,
		}, "")

		sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow: %v", err)
		}
		if sum.Committed != 1 {
			t.Fatalf("expected exactly 1 email passing UTC internal_date cutoff, got %d", sum.Committed)
		}
		msgs, err := env.st.MessageList(ctx, domain.MessageListInput{})
		if err != nil || len(msgs.Messages) != 1 || msgs.Messages[0].Title != "Inside Cutoff" {
			t.Fatalf("unexpected filtered messages: %+v (err=%v)", msgs.Messages, err)
		}
		boxes := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)
		oldBoxCP := boxes["OldBox"].(map[string]any)
		if oldBoxCP["initialized"] != true || oldBoxCP["last_uid"].(float64) != 2 {
			t.Fatalf("OldBox empty-window checkpoint lost watermark: %#v, want last_uid=2", oldBoxCP)
		}
	})

	t.Run("uidvalidity_reset_deduplicates_history", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.uvreset.example", "u@example.com", "pw-uv")
		tA := now.Add(-4 * time.Hour)
		rawA := makeRawRFC822(map[string]string{
			"Message-ID": "<hist-a@example.com>",
			"From":       "Alice <alice@example.com>",
			"Subject":    "Historical A",
			"Date":       tA.Format(time.RFC1123Z),
		}, "body A")
		env.appendMail("INBOX", rawA, tA)

		inst := env.installOfficialIMAP(map[string]any{
			"initial_lookback_days": 7,
		}, "")

		sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sum1.Committed != 1 {
			t.Fatalf("SyncNow #1: sum=%+v err=%v", sum1, err)
		}
		oldUV := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)["uid_validity"].(float64)

		// Rotate UIDVALIDITY on server: keep old A (now UID 1) + add new C (UID 2)
		env.resetServerWithNewUIDValidity("INBOX")
		env.appendMail("INBOX", rawA, tA)
		tC := now.Add(-1 * time.Hour)
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<fresh-c@example.com>",
			"From":       "Charlie <charlie@example.com>",
			"Subject":    "Fresh C After Reset",
			"Date":       tC.Format(time.RFC1123Z),
		}, "body C"), tC)

		sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow #2 after UIDVALIDITY rotation: %v", err)
		}
		if sum2.Committed != 1 {
			t.Fatalf("expected 1 new message (A deduplicated, C committed), got committed=%d", sum2.Committed)
		}
		newCP := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
		if newCP["uid_validity"].(float64) == oldUV || newCP["last_uid"].(float64) != 2 {
			t.Fatalf("expected updated uid_validity and last_uid=2, got %#v (oldUV=%v)", newCP, oldUV)
		}
		allMsgs, err := env.st.MessageList(ctx, domain.MessageListInput{})
		if err != nil || len(allMsgs.Messages) != 2 {
			t.Fatalf("expected 2 total messages after reset dedup, got %d (err=%v)", len(allMsgs.Messages), err)
		}
	})
}

// TestOfficialIMAPSourceSingleKindsAttachmentsHTMLSafetyAndAntiHijack covers:
//  1. 3 heuristic kinds (mail.direct / mail.newsletter / mail.automated);
//  2. HTML tracking-pixel stripping + Markdown injection escaping + attachment metadata list;
//  3. Multi-folder Gmail-style identical-email deduplication;
//  4. Spoofed Message-ID anti-hijack protection (different From/internal_date -> distinct external_id);
//  5. Zero \Seen mutations on remote IMAP server; zero triage label pollution.
func TestOfficialIMAPSourceSingleKindsAttachmentsHTMLSafetyAndAntiHijack(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env := newOfficialIMAPTestEnv(t, "imap.single.example", "alice@example.com", "pw-single")
	env.createMailbox("Work")

	// 1. Direct email with multipart HTML (tracking pixel + script + Markdown injection) + PDF attachment
	pdfBytes := bytes.Repeat([]byte("PDF-BINARY-DO-NOT-FETCH-"), 200)
	pdfB64 := base64.StdEncoding.EncodeToString(pdfBytes)
	rawDirect := strings.Join([]string{
		"Message-ID: <direct-1@example.com>",
		"From: Boss <boss@company.example>",
		"To: Alice <alice@example.com>",
		"Cc: Team <team@company.example>",
		"Subject: Q2 Architecture Review",
		"Date: " + now.Add(-3*time.Hour).Format(time.RFC1123Z),
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="BOUND_MIX"`,
		"",
		"--BOUND_MIX",
		`Content-Type: text/html; charset="utf-8"`,
		"",
		`<html><body><script>alert("xss")</script><p>Hello team, please review ![pixel](https://evil.test/md.png) today.</p><img src="https://tracker.evil/open.gif" width="1" height="1"/><p>Line two.</p></body></html>`,
		"--BOUND_MIX",
		`Content-Type: application/pdf; name="Q2_Spec.pdf"`,
		`Content-Disposition: attachment; filename="Q2_Spec.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		pdfB64,
		"--BOUND_MIX--",
		"",
	}, "\r\n")
	tDirect := now.Add(-3 * time.Hour)
	env.appendMail("INBOX", rawDirect, tDirect)
	// Gmail-style multi-label duplicate in Work folder (exact same email + internal_date)
	env.appendMail("Work", rawDirect, tDirect)

	// 2. Spoofed Message-ID attack: attacker reuses <direct-1@example.com> with different From/time
	env.appendMail("INBOX", makeRawRFC822(map[string]string{
		"Message-ID": "<direct-1@example.com>",
		"From":       "Attacker <spoof@evil.example>",
		"To":         "Alice <alice@example.com>",
		"Subject":    "Spoofed Collision Attempt",
		"Date":       now.Add(-2 * time.Hour).Format(time.RFC1123Z),
	}, "spoofed body"), now.Add(-2*time.Hour))

	// 3. Newsletter (List-Unsubscribe / List-Id)
	env.appendMail("INBOX", makeRawRFC822(map[string]string{
		"Message-ID":       "<news-1@example.com>",
		"From":             "Go Weekly <digest@golangweekly.example>",
		"Subject":          "Go Weekly #555",
		"List-Unsubscribe": "<mailto:unsub@golangweekly.example>",
		"Date":             now.Add(-90 * time.Minute).Format(time.RFC1123Z),
	}, "Top Go articles this week."), now.Add(-90*time.Minute))

	// 4. Automated notification (noreply@ + Auto-Submitted)
	env.appendMail("INBOX", makeRawRFC822(map[string]string{
		"Message-ID":     "<auto-1@example.com>",
		"From":           "Security Alerts <no-reply@accounts.example>",
		"Subject":        "New sign-in detected",
		"Auto-Submitted": "auto-generated",
		"Date":           now.Add(-30 * time.Minute).Format(time.RFC1123Z),
	}, "A new sign-in occurred."), now.Add(-30*time.Minute))

	inst := env.installOfficialIMAP(map[string]any{
		"mailboxes":             []string{"INBOX", "Work"},
		"initial_lookback_days": 7,
		"thread_grouping":       "single",
	}, "")

	sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	// 4 unique emails committed (Work duplicate of direct-1 was skipped/deduped; spoofed direct-1 preserved separately!)
	if sum.Committed != 4 {
		t.Fatalf("expected 4 unique messages committed, got committed=%d dedup=%d", sum.Committed, sum.Deduplicated)
	}

	msgs, err := env.st.MessageList(ctx, domain.MessageListInput{})
	if err != nil || len(msgs.Messages) != 4 {
		t.Fatalf("MessageList len=%d err=%v", len(msgs.Messages), err)
	}
	byTitle := make(map[string]domain.Message, len(msgs.Messages))
	for _, m := range msgs.Messages {
		if len(m.Labels) != 0 {
			t.Fatalf("message %q polluted triage labels: %v", m.Title, m.Labels)
		}
		if m.ContentType != domain.ContentTypeMarkdown {
			t.Fatalf("message %q content_type = %q, want text/markdown", m.Title, m.ContentType)
		}
		byTitle[m.Title] = m
	}

	directMsg, ok := byTitle["Q2 Architecture Review"]
	if !ok || directMsg.Kind != "mail.direct" {
		t.Fatalf("expected mail.direct for Q2 Architecture Review, got %+v", directMsg)
	}
	for _, wantSub := range []string{
		"发件人",
		"boss@company.example",
		"抄送",
		"Hello team",
		"Q2\\_Spec.pdf",
		"application/pdf",
		"PostPerch 仅同步附件清单，不自动下载邮件附件",
	} {
		if !strings.Contains(directMsg.Content, wantSub) {
			t.Fatalf("direct email content missing %q:\n%s", wantSub, directMsg.Content)
		}
	}
	for _, forbidden := range []string{"alert(", "tracker.evil/open.gif", "![pixel]("} {
		if strings.Contains(directMsg.Content, forbidden) {
			t.Fatalf("direct email content leaked unsafe substring %q:\n%s", forbidden, directMsg.Content)
		}
	}

	spoofMsg, ok := byTitle["Spoofed Collision Attempt"]
	if !ok || spoofMsg.ExternalID == directMsg.ExternalID {
		t.Fatalf("spoofed Message-ID must have distinct external_id from legitimate message: direct=%q spoof=%+v", directMsg.ExternalID, spoofMsg)
	}
	if byTitle["Go Weekly #555"].Kind != "mail.newsletter" {
		t.Fatalf("Go Weekly kind = %q, want mail.newsletter", byTitle["Go Weekly #555"].Kind)
	}
	if byTitle["New sign-in detected"].Kind != "mail.automated" {
		t.Fatalf("Security Alerts kind = %q, want mail.automated", byTitle["New sign-in detected"].Kind)
	}

	// Verify ZERO \Seen flags modified on either remote mailbox
	env.assertRemoteFlagsUnseen("INBOX", 4)
	env.assertRemoteFlagsUnseen("Work", 1)
}

// TestOfficialIMAPSourceThreadModeThreeScenariosR6 tests all 3 mandatory R6 thread scenarios:
//  1. Multiple emails in the same new thread within a single poll -> split per entity_key, 0 CAS rollback, seq=3;
//  2. Multiple new replies to an existing thread within a single poll -> split & lookup fresh, seq=3;
//  3. Thread already has historical A, B (seq=2); another folder in the SAME poll returns old A + new C ->
//     split before C, A deduplicated without advancing seq, next batch re-looks-up real seq=2 -> C appends to seq=3!
func TestOfficialIMAPSourceThreadModeThreeScenariosR6(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("scenario1_same_batch_new_thread_multi_emails", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.th1.example", "u@example.com", "pw-th1")
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<t1-root@example.com>",
			"From":       "a@example.com",
			"Subject":    "Thread 1 Root",
			"Date":       now.Add(-30 * time.Minute).Format(time.RFC1123Z),
		}, "root msg"), now.Add(-30*time.Minute))
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID":  "<t1-reply1@example.com>",
			"In-Reply-To": "<t1-root@example.com>",
			"References":  "<t1-root@example.com>",
			"From":        "b@example.com",
			"Subject":     "Re: Thread 1 Root",
			"Date":        now.Add(-20 * time.Minute).Format(time.RFC1123Z),
		}, "reply 1"), now.Add(-20*time.Minute))
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID":  "<t1-reply2@example.com>",
			"In-Reply-To": "<t1-reply1@example.com>",
			"References":  "<t1-root@example.com> <t1-reply1@example.com>",
			"From":        "c@example.com",
			"Subject":     "Re: Thread 1 Root",
			"Date":        now.Add(-10 * time.Minute).Format(time.RFC1123Z),
		}, "reply 2"), now.Add(-10*time.Minute))

		inst := env.installOfficialIMAP(map[string]any{
			"thread_grouping": "thread",
		}, "")
		sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow scenario1: %v", err)
		}
		if sum.Committed != 3 {
			t.Fatalf("expected 3 messages committed in thread, got %d", sum.Committed)
		}
		ents, err := env.st.EntityList(ctx, domain.EntityListInput{})
		if err != nil || len(ents.Entities) != 1 || ents.Entities[0].ObservationSeq != 3 {
			t.Fatalf("expected 1 thread entity with ObservationSeq=3, got %+v (err=%v)", ents.Entities, err)
		}
	})

	t.Run("scenario2_existing_thread_multi_replies_same_batch", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.th2.example", "u@example.com", "pw-th2")
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<t2-root@example.com>",
			"From":       "a@example.com",
			"Subject":    "Thread 2 Root",
			"Date":       now.Add(-40 * time.Minute).Format(time.RFC1123Z),
		}, "root"), now.Add(-40*time.Minute))

		inst := env.installOfficialIMAP(map[string]any{
			"thread_grouping": "thread",
		}, "")
		if sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID); err != nil || sum1.Committed != 1 {
			t.Fatalf("SyncNow #1: sum=%+v err=%v", sum1, err)
		}

		// Two new replies arrive before SyncNow #2
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID":  "<t2-r1@example.com>",
			"In-Reply-To": "<t2-root@example.com>",
			"References":  "<t2-root@example.com>",
			"From":        "b@example.com",
			"Subject":     "Re: Thread 2 Root",
			"Date":        now.Add(-20 * time.Minute).Format(time.RFC1123Z),
		}, "r1"), now.Add(-20*time.Minute))
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID":  "<t2-r2@example.com>",
			"In-Reply-To": "<t2-r1@example.com>",
			"References":  "<t2-root@example.com> <t2-r1@example.com>",
			"From":        "c@example.com",
			"Subject":     "Re: Thread 2 Root",
			"Date":        now.Add(-10 * time.Minute).Format(time.RFC1123Z),
		}, "r2"), now.Add(-10*time.Minute))

		sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sum2.Committed != 2 {
			t.Fatalf("SyncNow #2: sum=%+v err=%v", sum2, err)
		}
		ents, err := env.st.EntityList(ctx, domain.EntityListInput{})
		if err != nil || len(ents.Entities) != 1 || ents.Entities[0].ObservationSeq != 3 {
			t.Fatalf("expected 1 thread entity with ObservationSeq=3, got %+v (err=%v)", ents.Entities, err)
		}
	})

	t.Run("scenario3_cross_folder_replay_old_A_and_new_C_zero_cas_conflict", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.th3.example", "u@example.com", "pw-th3")
		env.createMailbox("Archive")

		tA := now.Add(-60 * time.Minute)
		tB := now.Add(-45 * time.Minute)
		tC := now.Add(-15 * time.Minute)

		rawA := makeRawRFC822(map[string]string{
			"Message-ID": "<t3-a@example.com>",
			"From":       "alice@example.com",
			"Subject":    "Project Launch",
			"Date":       tA.Format(time.RFC1123Z),
		}, "Initial proposal A")
		rawB := makeRawRFC822(map[string]string{
			"Message-ID":  "<t3-b@example.com>",
			"In-Reply-To": "<t3-a@example.com>",
			"References":  "<t3-a@example.com>",
			"From":        "bob@example.com",
			"Subject":     "Re: Project Launch",
			"Date":        tB.Format(time.RFC1123Z),
		}, "Reply B")
		rawC := makeRawRFC822(map[string]string{
			"Message-ID":  "<t3-c@example.com>",
			"In-Reply-To": "<t3-b@example.com>",
			"References":  "<t3-a@example.com> <t3-b@example.com>",
			"From":        "carol@example.com",
			"Subject":     "Re: Project Launch",
			"Date":        tC.Format(time.RFC1123Z),
		}, "New reply C")

		// Seed INBOX with A and B first -> thread reaches seq = 2 (observed_hash = extB)
		env.appendMail("INBOX", rawA, tA)
		env.appendMail("INBOX", rawB, tB)

		inst := env.installOfficialIMAP(map[string]any{
			"mailboxes":       []string{"INBOX", "Archive"},
			"thread_grouping": "thread",
		}, "")
		sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sum1.Committed != 2 {
			t.Fatalf("SyncNow #1 (seed A, B): sum=%+v err=%v", sum1, err)
		}
		ents1, _ := env.st.EntityList(ctx, domain.EntityListInput{})
		if len(ents1.Entities) != 1 || ents1.Entities[0].ObservationSeq != 2 {
			t.Fatalf("expected seeded thread seq=2, got %+v", ents1.Entities)
		}

		// Now Archive receives old A (UID 1) + new C (UID 2) in the SAME incremental poll!
		env.appendMail("Archive", rawA, tA)
		env.appendMail("Archive", rawC, tC)

		sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow #2 (Archive old A + new C) MUST succeed with 0 CAS rollback, got err: %v", err)
		}
		if sum2.Committed != 1 || sum2.Deduplicated != 1 {
			t.Fatalf("expected 1 committed (C) and 1 deduplicated (A), got committed=%d dedup=%d", sum2.Committed, sum2.Deduplicated)
		}
		ents2, err := env.st.EntityList(ctx, domain.EntityListInput{})
		if err != nil || len(ents2.Entities) != 1 || ents2.Entities[0].ObservationSeq != 3 {
			t.Fatalf("expected final thread entity with ObservationSeq=3, got %+v (err=%v)", ents2.Entities, err)
		}
		cp2 := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["Archive"].(map[string]any)
		if cp2["last_uid"].(float64) != 2 || cp2["initialized"] != true {
			t.Fatalf("Archive checkpoint = %#v, want last_uid=2 initialized=true", cp2)
		}
		detail, err := env.st.EntityGet(ctx, domain.EntityGetInput{
			EntityID:          ents2.Entities[0].ID,
			ObservationsLimit: domain.Ptr(10),
		})
		if err != nil || len(detail.Observations) != 3 {
			t.Fatalf("expected 3 total thread observations (A, B, C), got %d (err=%v)", len(detail.Observations), err)
		}
	})
}

// TestOfficialIMAPSourceExtremeJSONEscapingBloatDynamicSplitR4 verifies that 50 adversarial emails
// dense with quotes/backslashes/angle-brackets/ampersands + long headers + attachments dynamically
// split into multiple < 1.5 MiB batches inside the 32 MiB moejs limit with 0 OOM and 0 missed emails.
func TestOfficialIMAPSourceExtremeJSONEscapingBloatDynamicSplitR4(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env := newOfficialIMAPTestEnv(t, "imap.bloat.example", "u@example.com", "pw-bloat")

	// Each body is ~20 KiB of characters that expand heavily under Markdown escaping (\ -> \\, < -> \<)
	// AND Go encoding/json escaping (" -> \", \ -> \\, < -> \u003c, > -> \u003e, & -> \u0026).
	// 50 * 20 KiB = ~1 MiB raw text -> > 3 MiB serialized JSON total -> MUST split into multiple < 1.5 MiB batches.
	bloatUnit := `"\\\<>&&"\\\<>&&"\\\<>&&`
	bloatBody := strings.Repeat(bloatUnit, 850) // ~20.4 KiB per email
	longTo := strings.Repeat("Recipient Name <r@example.com>, ", 20) + "Final <final@example.com>"
	for i := 1; i <= 50; i++ {
		raw := strings.Join([]string{
			fmt.Sprintf("Message-ID: <bloat-%02d@example.com>", i),
			fmt.Sprintf("From: Sender %02d <sender%02d@example.com>", i, i),
			"To: " + longTo,
			fmt.Sprintf("Subject: Extreme Escaping Bloat #%02d %s", i, strings.Repeat(`"\\<&>`, 20)),
			"Date: " + now.Add(-time.Duration(60-i)*time.Minute).Format(time.RFC1123Z),
			"MIME-Version: 1.0",
			`Content-Type: multipart/mixed; boundary="BLT"`,
			"",
			"--BLT",
			`Content-Type: text/plain; charset="utf-8"`,
			"",
			bloatBody,
			"--BLT",
			fmt.Sprintf(`Content-Type: application/octet-stream; name="attach_%02d.bin"`, i),
			fmt.Sprintf(`Content-Disposition: attachment; filename="attach_%02d.bin"`, i),
			"Content-Transfer-Encoding: base64",
			"",
			base64.StdEncoding.EncodeToString([]byte("small-placeholder")),
			"--BLT--",
			"",
		}, "\r\n")
		env.appendMail("INBOX", raw, now.Add(-time.Duration(60-i)*time.Minute))
	}

	inst := env.installOfficialIMAP(map[string]any{
		"max_initial_messages_per_mailbox": 50,
		"max_messages_per_run":             50,
		"initial_lookback_days":            7,
	}, "")

	sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow on 50 extreme-escaping emails failed: %v", err)
	}
	if sum.Committed != 50 {
		t.Fatalf("expected all 50 emails committed (zero dropped), got %d", sum.Committed)
	}
	rawMap, ok := sum.RawResult.(map[string]any)
	if !ok {
		t.Fatalf("expected map RawResult, got %T", sum.RawResult)
	}
	batches := int(extractNumber(rawMap["batches"]))
	if batches < 2 {
		t.Fatalf("expected dynamic splitting into >= 2 batches (< 1.5 MiB each), got batches=%d", batches)
	}
	cp := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
	if cp["last_uid"].(float64) != 50 {
		t.Fatalf("expected checkpoint last_uid=50, got %#v", cp)
	}
}

// TestOfficialIMAPSourceContinuationAndTestConnectionDiagnostics verifies:
//  1. Incremental truncation by max_messages_per_run returns next_delay_ms = 10000 and catches up cleanly;
//  2. Read-only testConnection(): healthy multi-mailbox summary, missing mailbox suggestions (<= 8),
//     AUTHENTICATIONFAILED Chinese guidance, and 0 messages written to inbox.
func TestOfficialIMAPSourceContinuationAndTestConnectionDiagnostics(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("continuation_next_delay_10s", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.cont.example", "u@example.com", "pw-cont")
		inst := env.installOfficialIMAP(map[string]any{
			"max_messages_per_run":  3,
			"poll_interval_seconds": 600,
		}, "")
		// Empty init first
		if _, err := env.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
			t.Fatalf("init SyncNow: %v", err)
		}
		// Append 5 emails -> exceeds max_messages_per_run=3
		for i := 1; i <= 5; i++ {
			env.appendMail("INBOX", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<cont-%d@example.com>", i),
				"From":       "s@example.com",
				"Subject":    fmt.Sprintf("Cont #%d", i),
				"Date":       now.Add(-time.Duration(10-i) * time.Minute).Format(time.RFC1123Z),
			}, "body"), now.Add(-time.Duration(10-i)*time.Minute))
		}

		sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow #1: %v", err)
		}
		if sum1.Committed != 3 || sum1.NextDelay != 10*time.Second {
			t.Fatalf("expected committed=3 nextDelay=10s, got committed=%d nextDelay=%v", sum1.Committed, sum1.NextDelay)
		}

		sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow #2: %v", err)
		}
		if sum2.Committed != 2 || sum2.NextDelay != 600*time.Second {
			t.Fatalf("expected committed=2 nextDelay=600s, got committed=%d nextDelay=%v", sum2.Committed, sum2.NextDelay)
		}
	})

	t.Run("testConnection_ok_missing_mailbox_and_auth_fail_zero_writes", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.tc.example", "alice@example.com", "correct-app-pass")
		for i := 1; i <= 10; i++ {
			env.createMailbox(fmt.Sprintf("Folder%02d", i))
		}
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<tc-1@example.com>",
			"From":       "a@example.com",
			"Subject":    "Unread Mail",
		}, "do not ingest"), now)

		// 1. Healthy multi-mailbox testConnection
		instOK := env.installOfficialIMAP(map[string]any{
			"mailboxes": []string{"INBOX", "Folder01"},
		}, "")
		res, err := env.mgr.TestPluginConnection(ctx, instOK.InstanceID)
		if err != nil {
			t.Fatalf("TestPluginConnection(ok): %v", err)
		}
		resMap, ok := res.(map[string]any)
		if !ok || resMap["ok"] != true {
			t.Fatalf("unexpected testConnection result: %#v", res)
		}
		msgStr, _ := resMap["message"].(string)
		for _, want := range []string{"imap.tc.example", "INBOX", "Folder01", "只读 EXAMINE"} {
			if !strings.Contains(msgStr, want) {
				t.Fatalf("testConnection message missing %q: %s", want, msgStr)
			}
		}

		// 2. Missing configured mailbox -> Chinese error listing up to 8 server mailboxes
		instMissing := env.installOfficialIMAP(map[string]any{
			"mailboxes": []string{"INBOX", "NoSuchBox"},
		}, "")
		_, err = env.mgr.TestPluginConnection(ctx, instMissing.InstanceID)
		if err == nil {
			t.Fatal("expected error for missing mailbox NoSuchBox")
		}
		if !strings.Contains(err.Error(), "NoSuchBox") || !strings.Contains(err.Error(), "服务端可用文件夹参考") {
			t.Fatalf("expected missing mailbox Chinese suggestion error, got: %v", err)
		}

		// 3. Wrong password -> AUTHENTICATIONFAILED Chinese guidance
		instBadAuth := env.installOfficialIMAP(map[string]any{
			"mailboxes": []string{"INBOX"},
		}, "wrong-password-123")
		_, err = env.mgr.TestPluginConnection(ctx, instBadAuth.InstanceID)
		if err == nil {
			t.Fatal("expected auth failure for wrong password")
		}
		for _, want := range []string{"IMAP 登录认证失败", "Gmail", "两步验证", "应用专用密码", "授权码"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("auth failure error missing %q: %v", want, err)
			}
		}

		// 4. Verify 0 messages written to inbox and remote \Seen untouched!
		msgs, err := env.st.MessageList(ctx, domain.MessageListInput{})
		if err != nil || len(msgs.Messages) != 0 {
			t.Fatalf("testConnection must write 0 messages to inbox, got %d (err=%v)", len(msgs.Messages), err)
		}
		env.assertRemoteFlagsUnseen("INBOX", 1)

		// 5. Credential endpoint mismatch after host change -> blocked pre-dial with host Chinese message
		derivedNew, err := plugins.PreviewDerivedTargets(&official.OfficialCatalog().List()[1].Manifest, map[string]any{
			"imap_host": "imap.other-host.example",
			"imap_port": env.port,
			"username":  env.username,
		})
		if err != nil {
			t.Fatalf("PreviewDerivedTargets: %v", err)
		}
		if _, err := env.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
			InstanceID:                 instOK.InstanceID,
			Config:                     map[string]any{"imap_host": "imap.other-host.example", "imap_port": env.port, "username": env.username, "mailboxes": []string{"INBOX"}},
			ApproveDerivedHosts:        true,
			ExpectedDerivedFingerprint: derivedNew.Fingerprint,
		}); err != nil {
			t.Fatalf("UpdatePluginConfig: %v", err)
		}
		dialsBefore := env.dialCount.Load()
		_, err = env.mgr.TestPluginConnection(ctx, instOK.InstanceID)
		if err == nil || !errors.Is(err, plugins.ErrIMAPCredentialEndpointMismatch) {
			t.Fatalf("expected ErrIMAPCredentialEndpointMismatch, got %v", err)
		}
		if env.dialCount.Load() != dialsBefore {
			t.Fatalf("expected 0 dials on credential endpoint mismatch, got %d", env.dialCount.Load()-dialsBefore)
		}
	})
}
