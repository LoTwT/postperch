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
	"unicode/utf8"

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
// rotate UIDVALIDITY without sleeping on Unix-second boundaries and optionally inject a
// one-shot slow Fetch delay to exercise the real 22s soft timeout.
type uidValidityOverrideSession struct {
	imapserver.Session
	offset          *atomic.Uint32
	slowFetchTarget *atomic.Int64
	slowFetchCount  *atomic.Int64
	slowFetchDelay  time.Duration
	loginErr        *atomic.Pointer[error]
	doneCh          <-chan struct{}
}

func (s *uidValidityOverrideSession) Login(username, password string) error {
	if s.loginErr != nil {
		if errPtr := s.loginErr.Load(); errPtr != nil && *errPtr != nil {
			return *errPtr
		}
	}
	return s.Session.Login(username, password)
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

func (s *uidValidityOverrideSession) Fetch(w *imapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	if s.slowFetchTarget != nil && s.slowFetchDelay > 0 {
		target := s.slowFetchTarget.Load()
		// Trigger only on Stage-2 body part fetches (options without BodyStructure).
		if target > 0 && options != nil && options.BodyStructure == nil && len(options.BodySection) > 0 {
			n := s.slowFetchCount.Add(1)
			if n == target {
				s.slowFetchTarget.Store(0) // one-shot
				timer := time.NewTimer(s.slowFetchDelay)
				select {
				case <-timer.C:
				case <-s.doneCh:
					timer.Stop()
					return context.Canceled
				}
			}
		}
	}
	return s.Session.Fetch(w, numSet, options)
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
	slowFetchTarget   atomic.Int64
	slowFetchCount    atomic.Int64
	slowFetchDelay    time.Duration
	doneCh            chan struct{}

	st         *store.SQLiteStore
	bus        *service.ResourceEventBus
	secStore   *memSecretsStore
	mgr        *Manager
	timers     *recordingTimerScheduler
	catalogDir string
	publicIP   string
	dialCount  atomic.Int64
	dialErr    atomic.Pointer[error]
	loginErr   atomic.Pointer[error]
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

	timers := &recordingTimerScheduler{}
	env := &officialIMAPTestEnv{
		t:        t,
		host:     host,
		username: username,
		password: password,
		cert:     cert,
		rootPool: &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12},
		memSrv:   memSrv,
		user:     u,
		doneCh:   make(chan struct{}),
		timers:   timers,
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
			delay := env.slowFetchDelay
			env.memMu.RUnlock()
			return &uidValidityOverrideSession{
				Session:         curMem.NewSession(),
				offset:          &env.uidValidityOffset,
				slowFetchTarget: &env.slowFetchTarget,
				slowFetchCount:  &env.slowFetchCount,
				slowFetchDelay:  delay,
				loginErr:        &env.loginErr,
				doneCh:          env.doneCh,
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

	catalogDir := filepath.Join(t.TempDir(), "official-catalog")
	env.catalogDir = catalogDir
	mgr := NewManager(ManagerOptions{
		Store:           st,
		EventBus:        bus,
		Secrets:         secStore,
		TimerScheduler:  timers,
		CatalogRootDir:  catalogDir,
		OfficialCatalog: official.OfficialCatalog(),
		TLSRootCAs:      pool,
		Resolver: staticIMAPResolver{
			strings.ToLower(host): {{IP: net.ParseIP(env.publicIP)}},
		},
		RawDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			env.dialCount.Add(1)
			if errPtr := env.dialErr.Load(); errPtr != nil && *errPtr != nil {
				return nil, *errPtr
			}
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
		close(env.doneCh)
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
		"Boss <boss@company.example>",
		"抄送",
		"Hello team",
		"Q2_Spec.pdf",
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

// TestOfficialIMAPSourceNarrowMarkdownEscapingP1_5 verifies P1-5:
// URLs, sender addresses, attachment filenames, '_', '~', '(', ')', standalone '!', and leading
// '-', '+', '=' remain verbatim for copy-paste readability, while Markdown image syntax and raw
// HTML tags (<img ...>) are completely neutralized with zero external image nodes.
func TestOfficialIMAPSourceNarrowMarkdownEscapingP1_5(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env := newOfficialIMAPTestEnv(t, "imap.p15-md.example", "bob@example.com", "pw-p15")

	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n1 0 obj<<>>endobj\n"))
	rawMail := strings.Join([]string{
		"Message-ID: <p15-narrow-md@example.com>",
		"From: Alice <alice_dev@example.com>",
		"To: Bob <bob@example.com>",
		"Subject: Verify your account",
		"Date: " + now.Add(-10*time.Minute).Format(time.RFC1123Z),
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="BOUND_P15"`,
		"",
		"--BOUND_P15",
		`Content-Type: text/plain; charset="utf-8"`,
		"",
		"Click to verify: https://example.com/verify_email?token=a_b!",
		"- first item",
		"+ second item",
		"= summary_line ~approx~ (ok)",
		`Unsafe markdown: ![tracker](https://evil.example/p.gif) and \![tracker2](https://evil.example/p2.gif)`,
		`Unsafe html: <img src="https://evil.example/pixel.gif" width="1"> and \<img src="https://evil.example/pixel2.gif">`,
		"--BOUND_P15",
		`Content-Type: application/pdf; name="invoice_2026 (1).pdf"`,
		`Content-Disposition: attachment; filename="invoice_2026 (1).pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		pdfB64,
		"--BOUND_P15--",
		"",
	}, "\r\n")
	env.appendMail("INBOX", rawMail, now.Add(-10*time.Minute))

	inst := env.installOfficialIMAP(map[string]any{
		"initial_lookback_days": 7,
		"thread_grouping":       "single",
	}, "")
	sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || sum.Committed != 1 {
		t.Fatalf("SyncNow: sum=%+v err=%v", sum, err)
	}

	msgs, err := env.st.MessageList(ctx, domain.MessageListInput{})
	if err != nil || len(msgs.Messages) != 1 {
		t.Fatalf("MessageList: len=%d err=%v", len(msgs.Messages), err)
	}
	content := msgs.Messages[0].Content

	// Must preserve copyable URL, address, attachment filename, and prose punctuation verbatim.
	for _, want := range []string{
		"https://example.com/verify_email?token=a_b!",
		"Alice <alice_dev@example.com>",
		"invoice_2026 (1).pdf",
		"- first item",
		"+ second item",
		"= summary_line ~approx~ (ok)",
		`\!\[tracker](https://evil.example/p.gif)`,
		`\\\!\[tracker2](https://evil.example/p2.gif)`,
		`\<img src="https://evil.example/pixel.gif" width="1">`,
		`\\\<img src="https://evil.example/pixel2.gif">`,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("P1-5 content missing expected %q:\n%s", want, content)
		}
	}

	// Must NOT contain over-escaped artifacts or unescaped image/HTML triggers.
	for _, forbidden := range []string{
		`verify\_email`,
		`token=a\_b\!`,
		`alice\_dev`,
		`invoice\_2026`,
		`\(1\)`,
		`![tracker](`,
		`![tracker2](`,
		` <img `,
	} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("P1-5 content contains forbidden %q:\n%s", forbidden, content)
		}
	}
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

	// Each body is ~20 KiB of characters (including 4-byte UTF-8 Emoji surrogate pairs) that expand
	// heavily under Markdown escaping (\ -> \\, < -> \<) AND Go encoding/json escaping
	// (" -> \", \ -> \\, < -> \u003c, > -> \u003e, & -> \u0026).
	bloatUnit := `"\\\<>&&🚀"\\\<>&&🎉`
	bloatBody := strings.Repeat(bloatUnit, 800) // ~20.8 KiB per email
	longTo := strings.Repeat("Recipient Name <r@example.com>, ", 20) + "Final <final@example.com>"
	for i := 1; i <= 50; i++ {
		raw := strings.Join([]string{
			fmt.Sprintf("Message-ID: <bloat-%02d@example.com>", i),
			fmt.Sprintf("From: Sender %02d <sender%02d@example.com>", i, i),
			"To: " + longTo,
			fmt.Sprintf("Subject: Extreme Escaping Bloat #%02d 🚀 %s", i, strings.Repeat(`"\\<&>`, 20)),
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
	maxBatchBytes := int(extractNumber(rawMap["max_batch_bytes"]))
	if maxBatchBytes <= 0 || maxBatchBytes >= domain.MaxBatchSerializedBytes {
		t.Fatalf("reported max_batch_bytes = %d, want 0 < bytes < %d", maxBatchBytes, domain.MaxBatchSerializedBytes)
	}
	cp := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
	if cp["last_uid"].(float64) != 50 {
		t.Fatalf("expected checkpoint last_uid=50, got %#v", cp)
	}

	// Verify UTF-8 validity (no split Emoji surrogate pairs / U+FFFD) across all 50 stored messages,
	// including actual Go json.Marshal size verification per message.
	allMsgs, err := env.st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(100)})
	if err != nil || len(allMsgs.Messages) != 50 {
		t.Fatalf("MessageList expected 50 messages, got %d (err=%v)", len(allMsgs.Messages), err)
	}
	for _, m := range allMsgs.Messages {
		if !utf8.ValidString(m.Title) || strings.ContainsRune(m.Title, '\uFFFD') {
			t.Fatalf("message %s has invalid UTF-8 or U+FFFD in title", m.ExternalID)
		}
		if !utf8.ValidString(m.Content) || strings.ContainsRune(m.Content, '\uFFFD') {
			t.Fatalf("message %s has invalid UTF-8 or U+FFFD in content", m.ExternalID)
		}
	}

	// F2: Verify actual Go encoding/json serialized batch byte size < 1.5 MiB using a recording BatchCommitter
	// directly against the real embedded imap-source.ts (including Emoji surrogate-pair safe title truncation).
	imapItem, ok := official.OfficialCatalog().Get("postperch.imap-source")
	if !ok {
		t.Fatal("postperch.imap-source missing from OfficialCatalog")
	}
	recCommitter := &recordingJSONBatchCommitter{}
	cfgMap := map[string]any{
		"imap_host":                        env.host,
		"imap_port":                        env.port,
		"username":                         env.username,
		"mailboxes":                        []string{"INBOX"},
		"max_initial_messages_per_mailbox": 50,
		"max_messages_per_run":             50,
		"initial_lookback_days":            7,
	}
	approval, err := plugins.NewApprovalRecord(&imapItem.Manifest, imapItem.SourceBytes, cfgMap, now)
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	approval.BindIMAPCredential(*approval.ApprovedIMAPEndpoint)
	sb, err := plugins.NewSandbox(plugins.SandboxOptions{
		InstanceID:     "rec-bloat-check",
		Manifest:       &imapItem.Manifest,
		Source:         imapItem.SourceBytes,
		Approval:       approval,
		Config:         cfgMap,
		SecretProvider: NewSecretsStoreProvider(env.secStore),
		BatchCommitter: recCommitter,
		EntityLookup:   &emptyEntityLookup{},
		TLSRootCAs:     env.rootPool.RootCAs,
		Resolver:       staticIMAPResolver{strings.ToLower(env.host): {{IP: net.ParseIP(env.publicIP)}}},
		RawDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, env.addr)
		},
		ProxyMode: domain.NetworkProxyModeDirect,
	})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer sb.Close()
	_ = env.secStore.Set(pluginSecretKey("rec-bloat-check", "imap_password"), []byte(env.password))

	// Append one extra message with an oversized Emoji-rich subject to exercise UTF-8 surrogate-pair truncation.
	env.appendMail("INBOX", makeRawRFC822(map[string]string{
		"Message-ID": "<emoji-trunc@example.com>",
		"From":       "emoji@example.com",
		"Subject":    strings.Repeat("🚀", 200), // 800 bytes -> must truncate cleanly at <= 512B without splitting surrogate pair
		"Date":       now.Format(time.RFC1123Z),
	}, strings.Repeat("🎉🚀<>\"\\", 500)), now)

	if _, err := sb.Call(ctx, "sync", map[string]any{"instance_id": "rec-bloat-check", "revision": 0}); err != nil {
		t.Fatalf("recording sandbox sync failed: %v", err)
	}
	if len(recCommitter.batchJSONSizes) < 2 {
		t.Fatalf("expected >= 2 recorded batches, got %d", len(recCommitter.batchJSONSizes))
	}
	for i, sz := range recCommitter.batchJSONSizes {
		if sz <= 0 || sz >= domain.MaxBatchSerializedBytes {
			t.Fatalf("batch[%d] actual Go json.Marshal size = %d bytes, MUST be strictly < %d (1.5 MiB)", i, sz, domain.MaxBatchSerializedBytes)
		}
	}
	if !recCommitter.sawTruncatedEmojiTitle {
		t.Fatal("expected emoji subject message to be committed and validated for clean UTF-8 truncation")
	}
}

type emptyEntityLookup struct{}

func (*emptyEntityLookup) LookupEntities(_ context.Context, _ string, _ []string) (map[string]domain.EntityLookupSnapshot, error) {
	return map[string]domain.EntityLookupSnapshot{}, nil
}

type recordingJSONBatchCommitter struct {
	rev                    int64
	batchJSONSizes         []int
	sawTruncatedEmojiTitle bool
}

func (r *recordingJSONBatchCommitter) CommitBatch(_ context.Context, req plugins.BatchCommitRequest) (plugins.BatchCommitResult, error) {
	raw, err := json.Marshal(req.Messages)
	if err != nil {
		return plugins.BatchCommitResult{}, err
	}
	r.batchJSONSizes = append(r.batchJSONSizes, len(raw))
	for _, m := range req.Messages {
		if emit, ok := m["emit"].(map[string]any); ok {
			title, _ := emit["title"].(string)
			content, _ := emit["content"].(string)
			if !utf8.ValidString(title) || strings.ContainsRune(title, '\uFFFD') {
				return plugins.BatchCommitResult{}, fmt.Errorf("invalid UTF-8/U+FFFD in title: %q", title)
			}
			if !utf8.ValidString(content) || strings.ContainsRune(content, '\uFFFD') {
				return plugins.BatchCommitResult{}, fmt.Errorf("invalid UTF-8/U+FFFD in content")
			}
			if strings.HasPrefix(title, "🚀🚀🚀") && len(title) <= 512 {
				r.sawTruncatedEmojiTitle = true
			}
		}
	}
	r.rev++
	return plugins.BatchCommitResult{
		Committed: len(req.Messages),
		Revision:  r.rev,
	}, nil
}

// TestOfficialIMAPSourceContinuationAndTestConnectionDiagnostics verifies:
//  1. Incremental truncation by max_messages_per_run returns next_delay_ms = 60000 and catches up cleanly;
//  2. Read-only testConnection(): healthy multi-mailbox summary, missing mailbox suggestions (<= 8),
//     AUTHENTICATIONFAILED Chinese guidance, and 0 messages written to inbox.
func TestOfficialIMAPSourceContinuationAndTestConnectionDiagnostics(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("continuation_next_delay_60s", func(t *testing.T) {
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
		if sum1.Committed != 3 || sum1.NextDelay != 60*time.Second {
			t.Fatalf("expected committed=3 nextDelay=60s, got committed=%d nextDelay=%v", sum1.Committed, sum1.NextDelay)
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
		// Create 13 additional mailboxes alongside INBOX -> 14 total available mailboxes (F2).
		for i := 1; i <= 13; i++ {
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

		// 2. Missing configured mailbox -> Chinese error listing EXACTLY 8 of 14 available mailboxes (F2)
		instMissing := env.installOfficialIMAP(map[string]any{
			"mailboxes": []string{"INBOX", "NoSuchBox"},
		}, "")
		_, err = env.mgr.TestPluginConnection(ctx, instMissing.InstanceID)
		if err == nil {
			t.Fatal("expected error for missing mailbox NoSuchBox")
		}
		errText := err.Error()
		if !strings.Contains(errText, "NoSuchBox") || !strings.Contains(errText, "服务端可用文件夹参考：") || !strings.Contains(errText, "等共 14 个") {
			t.Fatalf("expected missing mailbox Chinese suggestion error with 14 total folders, got: %v", err)
		}
		_, afterHint, _ := strings.Cut(errText, "服务端可用文件夹参考：")
		suggestedList, _, _ := strings.Cut(afterHint, " 等共 ")
		suggestedItems := strings.Split(suggestedList, "、")
		if len(suggestedItems) != 8 {
			t.Fatalf("expected suggestion list truncated to exact 8 folders, got %d (%v) in error: %s", len(suggestedItems), suggestedItems, errText)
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

// TestOfficialIMAPSourceMultiMailboxResumableInitR1 verifies that multi-mailbox initial sync
// never shrinks poll.limit by remainingRunBudget and never drops earlier UIDs in subsequent
// mailboxes when the first mailbox consumes most of max_messages_per_run (R1).
func TestOfficialIMAPSourceMultiMailboxResumableInitR1(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("default_budget_50_inbox49_other3", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.r1-50.example", "u@example.com", "pw-r1-50")
		env.createMailbox("Other")
		for i := 1; i <= 49; i++ {
			env.appendMail("INBOX", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<r1-inbox-%02d@example.com>", i),
				"From":       "inbox@example.com",
				"Subject":    fmt.Sprintf("INBOX #%02d", i),
				"Date":       now.Add(-time.Duration(60-i) * time.Minute).Format(time.RFC1123Z),
			}, "inbox body"), now.Add(-time.Duration(60-i)*time.Minute))
		}
		for i := 1; i <= 3; i++ {
			env.appendMail("Other", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<r1-other-%02d@example.com>", i),
				"From":       "other@example.com",
				"Subject":    fmt.Sprintf("Other #%02d", i),
				"Date":       now.Add(-time.Duration(10-i) * time.Minute).Format(time.RFC1123Z),
			}, "other body"), now.Add(-time.Duration(10-i)*time.Minute))
		}

		inst := env.installOfficialIMAP(map[string]any{
			"mailboxes":                        []string{"INBOX", "Other"},
			"max_initial_messages_per_mailbox": 50,
			"max_messages_per_run":             50,
			"initial_lookback_days":            7,
		}, "")

		sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow #1: %v", err)
		}
		if sum1.Committed != 50 || sum1.NextDelay != 60*time.Second {
			t.Fatalf("Run #1 expected committed=50 nextDelay=60s, got committed=%d nextDelay=%v", sum1.Committed, sum1.NextDelay)
		}
		boxes1 := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)
		otherCP1 := boxes1["Other"].(map[string]any)
		if otherCP1["initialized"] != false {
			t.Fatalf("Other must remain initialized=false with pending UIDs after Run #1, got %#v", otherCP1)
		}
		pending1, ok := otherCP1["init_pending_uids"].([]any)
		if !ok || len(pending1) != 2 || pending1[0].(float64) != 2 || pending1[1].(float64) != 3 {
			t.Fatalf("Other init_pending_uids = %#v, want [2, 3]", otherCP1["init_pending_uids"])
		}

		sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow #2: %v", err)
		}
		if sum2.Committed != 2 {
			t.Fatalf("Run #2 expected remaining 2 emails from Other committed, got %d", sum2.Committed)
		}
		otherCP2 := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["Other"].(map[string]any)
		if otherCP2["initialized"] != true || otherCP2["last_uid"].(float64) != 3 {
			t.Fatalf("Other final checkpoint = %#v, want initialized=true last_uid=3", otherCP2)
		}
		if _, hasPending := otherCP2["init_pending_uids"]; hasPending {
			t.Fatalf("init_pending_uids must be cleared once initialized=true: %#v", otherCP2)
		}
		allMsgs, err := env.st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(100)})
		if err != nil || len(allMsgs.Messages) != 52 {
			t.Fatalf("expected all 52 messages (49 INBOX + 3 Other, zero missed), got %d (err=%v)", len(allMsgs.Messages), err)
		}
	})

	t.Run("small_budget_3_inbox2_other3", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.r1-3.example", "u@example.com", "pw-r1-3")
		env.createMailbox("Other")
		for i := 1; i <= 2; i++ {
			env.appendMail("INBOX", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<r1s-inbox-%d@example.com>", i),
				"From":       "i@example.com",
				"Subject":    fmt.Sprintf("I%d", i),
				"Date":       now.Add(-time.Duration(10-i) * time.Minute).Format(time.RFC1123Z),
			}, "body"), now.Add(-time.Duration(10-i)*time.Minute))
		}
		for i := 1; i <= 3; i++ {
			env.appendMail("Other", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<r1s-other-%d@example.com>", i),
				"From":       "o@example.com",
				"Subject":    fmt.Sprintf("O%d", i),
				"Date":       now.Add(-time.Duration(10-i) * time.Minute).Format(time.RFC1123Z),
			}, "body"), now.Add(-time.Duration(10-i)*time.Minute))
		}

		inst := env.installOfficialIMAP(map[string]any{
			"mailboxes":                        []string{"INBOX", "Other"},
			"max_initial_messages_per_mailbox": 50,
			"max_messages_per_run":             3,
			"initial_lookback_days":            7,
		}, "")

		sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sum1.Committed != 3 || sum1.NextDelay != 60*time.Second {
			t.Fatalf("Run #1: sum=%+v err=%v", sum1, err)
		}
		sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || sum2.Committed != 2 {
			t.Fatalf("Run #2: sum=%+v err=%v", sum2, err)
		}
		allMsgs, err := env.st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(20)})
		if err != nil || len(allMsgs.Messages) != 5 {
			t.Fatalf("expected all 5 messages (2 INBOX + 3 Other), got %d (err=%v)", len(allMsgs.Messages), err)
		}
	})
}

// TestOfficialIMAPSourceRealSoftTimeoutResumableInitCutoffR2 verifies that hitting the real 22s
// soft time budget mid-initialization preserves initialized: false + init_pending_uids +
// locked init_cutoff_utc so the resumed run still filters out UID 51 (25h old, outside 1-day lookback)
// while importing UID 52 (1h old), resulting in exact 51 persisted messages (R2).
func TestOfficialIMAPSourceRealSoftTimeoutResumableInitCutoffR2(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env := newOfficialIMAPTestEnv(t, "imap.r2-soft.example", "u@example.com", "pw-r2")
	env.slowFetchDelay = 22200 * time.Millisecond
	env.slowFetchTarget.Store(2) // Stall 2nd Stage-2 FETCH chunk past the 22s soft budget (well under 30s hard timeout)

	for i := 1; i <= 50; i++ {
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": fmt.Sprintf("<r2-in-%02d@example.com>", i),
			"From":       "a@example.com",
			"Subject":    fmt.Sprintf("Inside Window UID%02d", i),
			"Date":       now.Add(-2 * time.Hour).Format(time.RFC1123Z),
		}, "within 1 day"), now.Add(-2*time.Hour))
	}
	// UID 51: 25 hours ago (outside 1-day exact cutoff, but matched by padded SINCE!)
	env.appendMail("INBOX", makeRawRFC822(map[string]string{
		"Message-ID": "<r2-out-51@example.com>",
		"From":       "a@example.com",
		"Subject":    "Outside 25h Cutoff UID51",
		"Date":       now.Add(-25 * time.Hour).Format(time.RFC1123Z),
	}, "must be filtered out on resumed init"), now.Add(-25*time.Hour))
	// UID 52: 1 hour ago (inside 1-day cutoff)
	env.appendMail("INBOX", makeRawRFC822(map[string]string{
		"Message-ID": "<r2-in-52@example.com>",
		"From":       "a@example.com",
		"Subject":    "Inside Window UID52",
		"Date":       now.Add(-1 * time.Hour).Format(time.RFC1123Z),
	}, "must be imported on resumed init"), now.Add(-1*time.Hour))

	inst := env.installOfficialIMAP(map[string]any{
		"mailboxes":                        []string{"INBOX"},
		"initial_lookback_days":            1,
		"max_initial_messages_per_mailbox": 60,
		"max_messages_per_run":             60,
	}, "")

	// Run #1: commits Chunk 1, hits real 22s soft timeout on Chunk 2, saves initialized: false + init_pending_uids + init_cutoff_utc
	sum1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow #1 (real 22s soft timeout): %v", err)
	}
	if sum1.Committed < 6 || sum1.Committed >= 51 || sum1.NextDelay != 60*time.Second {
		t.Fatalf("Run #1 expected partial commit (6..50) + 60s continuation, got committed=%d nextDelay=%v", sum1.Committed, sum1.NextDelay)
	}
	cp1 := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
	if cp1["initialized"] != false {
		t.Fatalf("after soft timeout mid-init, initialized MUST stay false, got %#v", cp1)
	}
	if cutoffStr, _ := cp1["init_cutoff_utc"].(string); cutoffStr == "" {
		t.Fatalf("expected locked init_cutoff_utc in resumable checkpoint, got %#v", cp1)
	}
	pending1, _ := cp1["init_pending_uids"].([]any)
	if len(pending1) == 0 {
		t.Fatalf("expected non-empty init_pending_uids after soft timeout, got %#v", cp1)
	}

	// Run #2 (fast, no delay): resumes init_pending_uids with locked init_cutoff_utc -> filters UID 51, imports UID 52!
	sum2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncNow #2 (resume init): %v", err)
	}
	if sum1.Committed+sum2.Committed != 51 {
		t.Fatalf("expected exact 51 total committed (UID 51 filtered, UID 52 imported), got %d + %d = %d",
			sum1.Committed, sum2.Committed, sum1.Committed+sum2.Committed)
	}
	cp2 := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
	if cp2["initialized"] != true || cp2["last_uid"].(float64) != 52 {
		t.Fatalf("final checkpoint after resumed init = %#v, want initialized=true last_uid=52", cp2)
	}
	if _, hasPending := cp2["init_pending_uids"]; hasPending {
		t.Fatalf("init_pending_uids must be cleared after completion: %#v", cp2)
	}
	allMsgs, err := env.st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(100)})
	if err != nil || len(allMsgs.Messages) != 51 {
		t.Fatalf("expected exact 51 persisted messages, got %d (err=%v)", len(allMsgs.Messages), err)
	}
	sawUID52 := false
	for _, m := range allMsgs.Messages {
		if m.Title == "Outside 25h Cutoff UID51" {
			t.Fatal("R2 violation: 25h-old UID 51 leaked into inbox after soft-timeout resumption!")
		}
		if m.Title == "Inside Window UID52" {
			sawUID52 = true
		}
	}
	if !sawUID52 {
		t.Fatal("expected UID 52 (1h old) to be imported on resumed init")
	}
}

// TestOfficialIMAPSourceLargeMessages6MiBContinuationR3 verifies that 16 emails each with a
// 450 KiB plain-text body (7.2 MiB total > 6 MiB host countingConn limit) make durable prefix
// progress via FETCH_CHUNK_SIZE=6 and continue smoothly across runs with zero stall (R3).
func TestOfficialIMAPSourceLargeMessages6MiBContinuationR3(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	body450KiB := strings.Repeat("LargeEmailBodyLine-0123456789ABCDEF\r\n", 12450) // ~460 KiB (< 512 KiB part cap)

	t.Run("incremental_16x450KiB_zero_stall", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.r3-inc.example", "u@example.com", "pw-r3-inc")
		inst := env.installOfficialIMAP(map[string]any{
			"mailboxes":            []string{"INBOX"},
			"max_messages_per_run": 50,
		}, "")
		// Empty init (last_uid = 0, initialized = true)
		if _, err := env.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
			t.Fatalf("empty init SyncNow: %v", err)
		}

		for i := 1; i <= 16; i++ {
			env.appendMail("INBOX", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<r3-inc-%02d@example.com>", i),
				"From":       "big@example.com",
				"Subject":    fmt.Sprintf("Big Incremental #%02d", i),
				"Date":       now.Add(-time.Duration(20-i) * time.Minute).Format(time.RFC1123Z),
			}, body450KiB), now.Add(-time.Duration(20-i)*time.Minute))
		}

		totalCommitted := 0
		rounds := 0
		for rounds < 5 {
			rounds++
			sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("round %d SyncNow failed (must continue smoothly on 6 MiB read limit): %v", rounds, err)
			}
			if sum.Committed <= 0 {
				t.Fatalf("round %d made zero progress (stalled!)", rounds)
			}
			totalCommitted += sum.Committed
			if rounds == 1 && sum.NextDelay != 60*time.Second {
				t.Fatalf("round 1 expected 60s continuation after 6 MiB limit, got %v", sum.NextDelay)
			}
			if totalCommitted >= 16 {
				break
			}
		}
		if totalCommitted != 16 || rounds < 2 {
			t.Fatalf("expected 16 committed across >= 2 continuation rounds, got committed=%d rounds=%d", totalCommitted, rounds)
		}
		cp := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
		if cp["last_uid"].(float64) != 16 || cp["initialized"] != true {
			t.Fatalf("final checkpoint = %#v, want last_uid=16 initialized=true", cp)
		}
	})

	t.Run("initial_sync_16x450KiB_zero_stall", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.r3-init.example", "u@example.com", "pw-r3-init")
		for i := 1; i <= 16; i++ {
			env.appendMail("INBOX", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<r3-init-%02d@example.com>", i),
				"From":       "big@example.com",
				"Subject":    fmt.Sprintf("Big Initial #%02d", i),
				"Date":       now.Add(-time.Duration(20-i) * time.Minute).Format(time.RFC1123Z),
			}, body450KiB), now.Add(-time.Duration(20-i)*time.Minute))
		}

		inst := env.installOfficialIMAP(map[string]any{
			"mailboxes":                        []string{"INBOX"},
			"max_initial_messages_per_mailbox": 50,
			"max_messages_per_run":             50,
			"initial_lookback_days":            7,
		}, "")

		totalCommitted := 0
		rounds := 0
		for rounds < 5 {
			rounds++
			sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("init round %d SyncNow failed: %v", rounds, err)
			}
			if sum.Committed <= 0 {
				t.Fatalf("init round %d made zero progress", rounds)
			}
			totalCommitted += sum.Committed
			if rounds == 1 {
				cp1 := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
				if cp1["initialized"] != false || sum.NextDelay != 60*time.Second {
					t.Fatalf("init round 1 expected initialized=false + 60s continuation, got cp=%#v nextDelay=%v", cp1, sum.NextDelay)
				}
			}
			if totalCommitted >= 16 {
				break
			}
		}
		if totalCommitted != 16 || rounds < 2 {
			t.Fatalf("expected 16 committed across >= 2 rounds on initial sync, got committed=%d rounds=%d", totalCommitted, rounds)
		}
		cp := env.readCheckpoint(inst.InstanceID)["mailboxes"].(map[string]any)["INBOX"].(map[string]any)
		if cp["last_uid"].(float64) != 16 || cp["initialized"] != true {
			t.Fatalf("final init checkpoint = %#v, want last_uid=16 initialized=true", cp)
		}
		if _, hasPending := cp["init_pending_uids"]; hasPending {
			t.Fatalf("init_pending_uids must be cleared after completion: %#v", cp)
		}
	})
}

// TestOfficialIMAPSourceMultiMailboxRoundRobinAntiStarvationF1 verifies that next_mailbox_index
// rotates fairly across mailboxes when max_messages_per_run = 1 and INBOX continuously receives
// new messages before every single sync round, preventing starvation of Other (F1).
func TestOfficialIMAPSourceMultiMailboxRoundRobinAntiStarvationF1(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	env := newOfficialIMAPTestEnv(t, "imap.f1-rr.example", "u@example.com", "pw-f1")
	env.createMailbox("Other")

	inst := env.installOfficialIMAP(map[string]any{
		"mailboxes":            []string{"INBOX", "Other"},
		"max_messages_per_run": 1,
	}, "")

	// Empty-init both mailboxes first
	if _, err := env.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
		t.Fatalf("empty init: %v", err)
	}

	// Seed 2 waiting messages in Other
	for i := 1; i <= 2; i++ {
		env.appendMail("Other", makeRawRFC822(map[string]string{
			"Message-ID": fmt.Sprintf("<f1-other-%d@example.com>", i),
			"From":       "other@example.com",
			"Subject":    fmt.Sprintf("Other Waiting #%d", i),
			"Date":       now.Add(-time.Duration(10-i) * time.Minute).Format(time.RFC1123Z),
		}, "other body"), now.Add(-time.Duration(10-i)*time.Minute))
	}

	// Before each of 4 rounds, a brand new email arrives in INBOX!
	for round := 1; round <= 4; round++ {
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": fmt.Sprintf("<f1-inbox-%d@example.com>", round),
			"From":       "inbox@example.com",
			"Subject":    fmt.Sprintf("INBOX Stream #%d", round),
			"Date":       now.Add(time.Duration(round) * time.Minute).Format(time.RFC1123Z),
		}, "inbox stream"), now.Add(time.Duration(round)*time.Minute))

		sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("round %d SyncNow: %v", round, err)
		}
		if sum.Committed != 1 {
			t.Fatalf("round %d expected 1 committed (budget=1), got %d", round, sum.Committed)
		}
	}

	allMsgs, err := env.st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(20)})
	if err != nil {
		t.Fatalf("MessageList: %v", err)
	}
	otherCount := 0
	inboxCount := 0
	for _, m := range allMsgs.Messages {
		if strings.HasPrefix(m.Title, "Other Waiting #") {
			otherCount++
		}
		if strings.HasPrefix(m.Title, "INBOX Stream #") {
			inboxCount++
		}
	}
	if otherCount != 2 || inboxCount != 2 {
		t.Fatalf("F1 round-robin starvation check failed: got inboxCount=%d otherCount=%d (want 2 and 2)", inboxCount, otherCount)
	}
}

// TestOfficialIMAPSourceConservativeDefaultsAndMinClamp verifies:
//  1. Default runtime configuration uses initial_lookback_days=3, max_initial_messages_per_mailbox=30,
//     max_messages_per_run=30, poll_interval_seconds=900, and continuation delay=60s;
//  2. Legacy saved poll_interval_seconds < 300 (e.g. 60, 120) is safely clamped to 300s at runtime.
func TestOfficialIMAPSourceConservativeDefaultsAndMinClamp(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("runtime_conservative_defaults", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.defaults.example", "u@example.com", "pw-defaults")
		// 1 email 5 days ago: outside new 3-day default lookback (would have been inside old 7-day default).
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<def-old-5d@example.com>",
			"From":       "old@example.com",
			"Subject":    "Old 5 Days Ago",
			"Date":       now.Add(-5 * 24 * time.Hour).Format(time.RFC1123Z),
		}, "too old for 3-day default"), now.Add(-5*24*time.Hour))

		// 35 recent emails within 2 hours -> default max_initial_messages_per_mailbox=30 picks newest 30.
		for i := 1; i <= 35; i++ {
			ts := now.Add(-time.Duration(40-i) * time.Minute)
			env.appendMail("INBOX", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<def-init-%02d@example.com>", i),
				"From":       "recent@example.com",
				"Subject":    fmt.Sprintf("Init #%02d", i),
				"Date":       ts.Format(time.RFC1123Z),
			}, "recent body"), ts)
		}

		// Install with zero optional overrides -> all defaults come from imap-source.ts runtime.
		inst := env.installOfficialIMAP(nil, "")

		sumInit, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("default init SyncNow: %v", err)
		}
		if sumInit.Committed != 30 {
			t.Fatalf("expected default max_initial_messages_per_mailbox=30 committed, got %d", sumInit.Committed)
		}
		if sumInit.NextDelay != 900*time.Second {
			t.Fatalf("expected default poll_interval_seconds=900s after complete init, got %v", sumInit.NextDelay)
		}
		msgs, err := env.st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(100)})
		if err != nil {
			t.Fatalf("MessageList: %v", err)
		}
		for _, m := range msgs.Messages {
			if m.Title == "Old 5 Days Ago" {
				t.Fatalf("5-day-old email must be filtered out by default initial_lookback_days=3")
			}
		}

		// Append 35 new incremental emails -> default max_messages_per_run=30 splits into 30 (60s) + 5 (900s).
		for i := 1; i <= 35; i++ {
			ts := now.Add(time.Duration(i) * time.Second)
			env.appendMail("INBOX", makeRawRFC822(map[string]string{
				"Message-ID": fmt.Sprintf("<def-inc-%02d@example.com>", i),
				"From":       "inc@example.com",
				"Subject":    fmt.Sprintf("Inc #%02d", i),
				"Date":       ts.Format(time.RFC1123Z),
			}, "incremental body"), ts)
		}

		sumInc1, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("default inc #1 SyncNow: %v", err)
		}
		if sumInc1.Committed != 30 || sumInc1.NextDelay != 60*time.Second {
			t.Fatalf("expected default max_messages_per_run=30 + 60s continuation, got committed=%d nextDelay=%v", sumInc1.Committed, sumInc1.NextDelay)
		}

		sumInc2, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("default inc #2 SyncNow: %v", err)
		}
		if sumInc2.Committed != 5 || sumInc2.NextDelay != 900*time.Second {
			t.Fatalf("expected remaining 5 committed + 900s default poll interval, got committed=%d nextDelay=%v", sumInc2.Committed, sumInc2.NextDelay)
		}
	})

	t.Run("runtime_default_3day_lookback_isolated", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.lookback3d.example", "u@example.com", "pw-lookback3d")
		// Only 2 total messages (< 30 cap): proves default initial_lookback_days=3 alone filters the 5-day-old email.
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<lb3-old-5d@example.com>",
			"From":       "old@example.com",
			"Subject":    "Isolated 5 Days Ago",
			"Date":       now.Add(-5 * 24 * time.Hour).Format(time.RFC1123Z),
		}, "outside 3-day default"), now.Add(-5*24*time.Hour))
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<lb3-recent-1h@example.com>",
			"From":       "recent@example.com",
			"Subject":    "Isolated 1 Hour Ago",
			"Date":       now.Add(-1 * time.Hour).Format(time.RFC1123Z),
		}, "inside 3-day default"), now.Add(-1*time.Hour))

		inst := env.installOfficialIMAP(nil, "")
		sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("isolated 3-day lookback SyncNow: %v", err)
		}
		if sum.Committed != 1 || sum.NextDelay != 900*time.Second {
			t.Fatalf("expected committed=1 nextDelay=900s, got committed=%d nextDelay=%v", sum.Committed, sum.NextDelay)
		}
		msgs, err := env.st.MessageList(ctx, domain.MessageListInput{Limit: domain.Ptr(10)})
		if err != nil || len(msgs.Messages) != 1 || msgs.Messages[0].Title != "Isolated 1 Hour Ago" {
			t.Fatalf("expected only 'Isolated 1 Hour Ago' persisted, got %+v (err=%v)", msgs.Messages, err)
		}
	})

	t.Run("legacy_poll_interval_below_300_clamped_to_300", func(t *testing.T) {
		for _, legacyVal := range []int{60, 120, 299} {
			env := newOfficialIMAPTestEnv(t, fmt.Sprintf("imap.clamp%d.example", legacyVal), "u@example.com", "pw-clamp")
			inst := env.installOfficialIMAP(map[string]any{
				"poll_interval_seconds": legacyVal,
			}, "")
			sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("legacy poll_interval_seconds=%d must clamp rather than fail, got err=%v", legacyVal, err)
			}
			if sum.NextDelay != 300*time.Second {
				t.Fatalf("legacy poll_interval_seconds=%d clamped NextDelay = %v, want 300s", legacyVal, sum.NextDelay)
			}
		}
	})
}

// TestOfficialIMAPSourceAuthFailureAntiRiskControlBackoff verifies end-to-end against a real
// offline TLS imapserver:
//  1. AUTHENTICATIONFAILED penetrates imap-source.ts sync() preserving errors.Is(err, plugins.ErrIMAPAuthFailed);
//  2. SourceScheduler enforces the exact 30m -> 6h -> 24h -> 24h anti-risk-control backoff ladder;
//  3. SetPluginSecrets with the correct password resets backoff immediately and next SyncNow succeeds;
//  4. ErrIMAPCredentialEndpointMismatch starts at 30m backoff with 0 network dials;
//  5. Non-auth transport errors do NOT match ErrIMAPAuthFailed and keep the normal 5s -> 10s -> 20s backoff.
func TestOfficialIMAPSourceAuthFailureAntiRiskControlBackoff(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("auth_failed_ladder_30m_6h_24h_and_secret_reset", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.authbackoff.example", "alice@example.com", "real-app-pass")
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<auth-recover-1@example.com>",
			"From":       "boss@example.com",
			"Subject":    "Recovered After Secret Fix",
			"Date":       now.Add(-5 * time.Minute).Format(time.RFC1123Z),
		}, "body after recovery"), now.Add(-5*time.Minute))

		// Install enabled & unpaused so SourceScheduler arms timers on every failure/recovery.
		artPath, err := env.mgr.MaterializeOfficialPlugin("postperch.imap-source")
		if err != nil {
			t.Fatalf("MaterializeOfficialPlugin: %v", err)
		}
		prev, err := env.mgr.PreviewArtifact(artPath, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}
		inst, err := env.mgr.InstallPlugin(ctx, InstallPluginInput{
			DisplayName:            "认证退避测试邮箱",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config: map[string]any{
				"imap_host": env.host,
				"imap_port": env.port,
				"username":  env.username,
			},
			Secrets: map[string]string{"imap_password": "wrong-initial-pass"},
			Enabled: domain.Ptr(true),
			Paused:  false,
		})
		if err != nil {
			t.Fatalf("InstallPlugin: %v", err)
		}

		wantLadder := []time.Duration{
			30 * time.Minute,
			6 * time.Hour,
			24 * time.Hour,
			24 * time.Hour,
		}
		for i, wantDelay := range wantLadder {
			beforeTimers := len(env.timers.snapshot())
			sum, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID)
			if syncErr == nil {
				t.Fatalf("attempt %d: expected auth error, got nil", i+1)
			}
			if !errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
				t.Fatalf("attempt %d: expected errors.Is(err, plugins.ErrIMAPAuthFailed), got %v", i+1, syncErr)
			}
			if sum.ConsecutiveErrors != i+1 {
				t.Fatalf("attempt %d: ConsecutiveErrors = %d, want %d", i+1, sum.ConsecutiveErrors, i+1)
			}
			if sum.NextDelay != wantDelay {
				t.Fatalf("attempt %d: NextDelay = %v, want %v", i+1, sum.NextDelay, wantDelay)
			}
			armed := env.timers.snapshot()[beforeTimers:]
			if len(armed) == 0 || armed[len(armed)-1] != wantDelay {
				t.Fatalf("attempt %d: armed timer = %v, want last delay %v", i+1, armed, wantDelay)
			}
		}

		// Update secret to another wrong password -> ResetErrorBackoff resets ladder back to 30m (not 24h).
		beforeWrongResetTimers := len(env.timers.snapshot())
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "still-wrong-pass"}); err != nil {
			t.Fatalf("SetPluginSecrets(still-wrong): %v", err)
		}
		resetTimers := env.timers.snapshot()[beforeWrongResetTimers:]
		if len(resetTimers) == 0 || resetTimers[len(resetTimers)-1] == 24*time.Hour {
			t.Fatalf("expected SetPluginSecrets to replace 24h backoff timer, got %v", resetTimers)
		}
		sumAfterWrongReset, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID)
		if !errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
			t.Fatalf("expected ErrIMAPAuthFailed after wrong secret update, got %v", syncErr)
		}
		if sumAfterWrongReset.ConsecutiveErrors != 1 || sumAfterWrongReset.NextDelay != 30*time.Minute {
			t.Fatalf("after SetPluginSecrets reset, expected consec=1 delay=30m, got consec=%d delay=%v",
				sumAfterWrongReset.ConsecutiveErrors, sumAfterWrongReset.NextDelay)
		}

		// Update secret to the real password -> backoff resets and SyncNow recovers immediately!
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "real-app-pass"}); err != nil {
			t.Fatalf("SetPluginSecrets(correct): %v", err)
		}
		sumOK, err := env.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow after fixing password failed: %v", err)
		}
		if sumOK.Committed != 1 || sumOK.ConsecutiveErrors != 0 || sumOK.NextDelay != 900*time.Second {
			t.Fatalf("unexpected recovery summary: %+v", sumOK)
		}
	})

	t.Run("credential_endpoint_mismatch_starts_at_30m_with_zero_dials", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.mismatch.example", "u@example.com", "pw-mismatch")
		inst := env.installOfficialIMAP(nil, "")
		imapItem, _ := official.OfficialCatalog().Get("postperch.imap-source")
		derivedNew, err := plugins.PreviewDerivedTargets(&imapItem.Manifest, map[string]any{
			"imap_host": "imap.changed-host.example",
			"imap_port": env.port,
			"username":  env.username,
		})
		if err != nil {
			t.Fatalf("PreviewDerivedTargets: %v", err)
		}
		if _, err := env.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
			InstanceID:                 inst.InstanceID,
			Config:                     map[string]any{"imap_host": "imap.changed-host.example", "imap_port": env.port, "username": env.username},
			ApproveDerivedHosts:        true,
			ExpectedDerivedFingerprint: derivedNew.Fingerprint,
		}); err != nil {
			t.Fatalf("UpdatePluginConfig: %v", err)
		}
		dialsBefore := env.dialCount.Load()
		sum1, err1 := env.mgr.SyncNow(ctx, inst.InstanceID)
		if !errors.Is(err1, plugins.ErrIMAPCredentialEndpointMismatch) {
			t.Fatalf("expected ErrIMAPCredentialEndpointMismatch, got %v", err1)
		}
		if sum1.NextDelay != 30*time.Minute {
			t.Fatalf("expected 30m starting backoff for credential endpoint mismatch, got %v", sum1.NextDelay)
		}
		if env.dialCount.Load() != dialsBefore {
			t.Fatalf("expected 0 dials on credential endpoint mismatch, got %d", env.dialCount.Load()-dialsBefore)
		}
	})

	t.Run("non_auth_network_error_keeps_standard_5s_10s_20s_backoff", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.neterr.example", "u@example.com", "pw-neterr")
		inst := env.installOfficialIMAP(nil, "")

		connErr := errors.New("simulated transient TCP dial reset")
		env.dialErr.Store(&connErr)

		wantStd := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}
		for i, wantDelay := range wantStd {
			sum, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID)
			if syncErr == nil {
				t.Fatalf("attempt %d: expected network error, got nil", i+1)
			}
			if errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
				t.Fatalf("attempt %d: transient network error must NOT match ErrIMAPAuthFailed: %v", i+1, syncErr)
			}
			if sum.ConsecutiveErrors != i+1 || sum.NextDelay != wantDelay {
				t.Fatalf("attempt %d: got consec=%d nextDelay=%v, want consec=%d nextDelay=%v",
					i+1, sum.ConsecutiveErrors, sum.NextDelay, i+1, wantDelay)
			}
		}
	})

	t.Run("on_resume_and_restart_preserve_unexpired_error_backoff", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.persistbackoff.example", "alice@example.com", "real-pw")
		env.appendMail("INBOX", makeRawRFC822(map[string]string{
			"Message-ID": "<r1-recover@example.com>",
			"From":       "a@example.com",
			"Subject":    "R1 Recovery Mail",
			"Date":       now.Add(-5 * time.Minute).Format(time.RFC1123Z),
		}, "body"), now.Add(-5*time.Minute))

		artPath, err := env.mgr.MaterializeOfficialPlugin("postperch.imap-source")
		if err != nil {
			t.Fatalf("MaterializeOfficialPlugin: %v", err)
		}
		prev, err := env.mgr.PreviewArtifact(artPath, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}
		inst, err := env.mgr.InstallPlugin(ctx, InstallPluginInput{
			DisplayName:            "R1 持久化退避邮箱",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config: map[string]any{
				"imap_host": env.host,
				"imap_port": env.port,
				"username":  env.username,
			},
			Secrets: map[string]string{"imap_password": "wrong-pw"},
			Enabled: domain.Ptr(true),
			Paused:  false,
		})
		if err != nil {
			t.Fatalf("InstallPlugin: %v", err)
		}

		// Trigger 2 consecutive auth failures -> persisted status=error, next_run_at ≈ +6h.
		for attempt := 1; attempt <= 2; attempt++ {
			if _, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID); !errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
				t.Fatalf("attempt %d expected ErrIMAPAuthFailed, got %v", attempt, syncErr)
			}
		}

		// 1. OnResume() MUST preserve remaining ~6h backoff (never shorten to <5s resume jitter).
		beforeResume := len(env.timers.snapshot())
		env.mgr.SourceScheduler().OnResume()
		resumeArmed := env.timers.snapshot()[beforeResume:]
		if len(resumeArmed) == 0 {
			t.Fatal("expected OnResume to arm timer for enabled instance")
		}
		if d := resumeArmed[len(resumeArmed)-1]; d < 5*time.Hour+55*time.Minute || d > 6*time.Hour {
			t.Fatalf("OnResume shortened unexpired 6h error backoff to %v", d)
		}

		// 2. Fresh Manager/SourceScheduler Start() (simulating app restart) MUST preserve remaining ~6h (never shorten to 5m).
		restartTimers := &recordingTimerScheduler{}
		mgr2 := NewManager(ManagerOptions{
			Store:           env.st,
			EventBus:        env.bus,
			Secrets:         env.secStore,
			TimerScheduler:  restartTimers,
			CatalogRootDir:  env.catalogDir,
			OfficialCatalog: official.OfficialCatalog(),
			TLSRootCAs:      env.rootPool.RootCAs,
			Resolver: staticIMAPResolver{
				strings.ToLower(env.host): {{IP: net.ParseIP(env.publicIP)}},
			},
			RawDialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, env.addr)
			},
			NetworkSettings: &domain.NetworkSettings{
				ProxyMode:      domain.NetworkProxyModeDirect,
				AllowTUNFakeIP: false,
			},
		})
		if err := mgr2.Start(ctx); err != nil {
			t.Fatalf("mgr2.Start: %v", err)
		}
		defer mgr2.Close(ctx)

		startArmed := restartTimers.snapshot()
		if len(startArmed) == 0 {
			t.Fatal("expected mgr2.Start to arm timer for enabled instance")
		}
		if d := startArmed[len(startArmed)-1]; d < 5*time.Hour+55*time.Minute || d > 6*time.Hour {
			t.Fatalf("restart Start() shortened unexpired 6h error backoff to %v", d)
		}

		// 3. Updating secret on restarted manager + manual SyncNow still breaks backoff immediately.
		if err := mgr2.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "real-pw"}); err != nil {
			t.Fatalf("mgr2.SetPluginSecrets: %v", err)
		}
		sum, err := mgr2.SyncNow(ctx, inst.InstanceID)
		if err != nil || sum.Committed != 1 || sum.NextDelay != 900*time.Second {
			t.Fatalf("post-restart recovery SyncNow failed: sum=%+v err=%v", sum, err)
		}
	})

	t.Run("reset_error_backoff_syncs_db_fail_closed_paused_disabled_and_empty_secrets", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.resetdb.example", "alice@example.com", "good-pw")
		artPath, err := env.mgr.MaterializeOfficialPlugin("postperch.imap-source")
		if err != nil {
			t.Fatalf("MaterializeOfficialPlugin: %v", err)
		}
		prev, err := env.mgr.PreviewArtifact(artPath, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}
		inst, err := env.mgr.InstallPlugin(ctx, InstallPluginInput{
			DisplayName:            "R2 状态同步测试邮箱",
			ArtifactPath:           prev.ArtifactPath,
			ExpectedArtifactSHA256: prev.ArtifactSHA256,
			ExpectedManifestHash:   prev.ManifestHash,
			Config: map[string]any{
				"imap_host": env.host,
				"imap_port": env.port,
				"username":  env.username,
			},
			Secrets: map[string]string{"imap_password": "bad-pw"},
			Enabled: domain.Ptr(true),
			Paused:  false,
		})
		if err != nil {
			t.Fatalf("InstallPlugin: %v", err)
		}

		// Reach 2nd consecutive auth failure -> status=error, last_error_summary != nil, next_run_at ≈ +6h.
		for attempt := 1; attempt <= 2; attempt++ {
			if _, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID); !errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
				t.Fatalf("attempt %d expected ErrIMAPAuthFailed, got %v", attempt, syncErr)
			}
		}
		errSnap, err := env.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil || errSnap.Status != domain.PluginStatusError || errSnap.LastErrorSummary == nil || errSnap.NextRunAt == nil {
			t.Fatalf("expected persisted error snapshot with next_run_at, got %+v (err=%v)", errSnap, err)
		}
		origNextRunAt := *errSnap.NextRunAt

		// F1: Empty / nil secretValues MUST NOT clear error backoff or arm timers.
		beforeEmptyTimers := len(env.timers.snapshot())
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, nil); err != nil {
			t.Fatalf("SetPluginSecrets(nil): %v", err)
		}
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{}); err != nil {
			t.Fatalf("SetPluginSecrets(empty): %v", err)
		}
		if len(env.timers.snapshot()) != beforeEmptyTimers {
			t.Fatalf("empty SetPluginSecrets armed unexpected timers: %v", env.timers.snapshot()[beforeEmptyTimers:])
		}
		afterEmpty, err := env.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil || afterEmpty.Status != domain.PluginStatusError || afterEmpty.LastErrorSummary == nil || afterEmpty.NextRunAt == nil || *afterEmpty.NextRunAt != origNextRunAt {
			t.Fatalf("F1 violation: empty SetPluginSecrets mutated error state: %+v (err=%v)", afterEmpty, err)
		}

		// R2 ②: Fail-closed when SQLite persistence fails -> DB state, memory counters, and timer all preserved.
		ss := env.mgr.SourceScheduler()
		failCtx, cancelFail := context.WithCancel(ctx)
		ss.beforeResetBackoffPersist = func(domain.PluginInstance) {
			cancelFail()
		}
		beforeFailTimers := len(env.timers.snapshot())
		if err := env.mgr.SetPluginSecrets(failCtx, inst.InstanceID, map[string]string{"imap_password": "good-pw"}); err == nil {
			t.Fatal("expected SetPluginSecrets to fail when DB backoff reset persistence fails")
		}
		ss.beforeResetBackoffPersist = nil
		if len(env.timers.snapshot()) != beforeFailTimers {
			t.Fatalf("fail-closed violation: DB persist failure still armed timer %v", env.timers.snapshot()[beforeFailTimers:])
		}
		afterFail, err := env.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil || afterFail.Status != domain.PluginStatusError || afterFail.LastErrorSummary == nil || afterFail.NextRunAt == nil || *afterFail.NextRunAt != origNextRunAt {
			t.Fatalf("fail-closed violation: DB state altered on persist failure: %+v (err=%v)", afterFail, err)
		}
		ss.mu.Lock()
		preservedConsec := ss.slots[inst.InstanceID].consecutiveErrors
		preservedClassErrs := ss.slots[inst.InstanceID].classErrors[sourceBackoffIMAPAuthFailed]
		ss.mu.Unlock()
		if preservedConsec != 2 || preservedClassErrs != 2 {
			t.Fatalf("fail-closed violation: in-memory backoff cleared on persist failure (consec=%d classErrs=%d)", preservedConsec, preservedClassErrs)
		}

		// R2 ①: Valid secret update succeeds -> SQLite status=idle, last_error_summary=nil, next_run_at≈+defaultPoll, timer=defaultPoll.
		beforeGoodTimers := len(env.timers.snapshot())
		nowBefore := time.Now().UTC()
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "good-pw"}); err != nil {
			t.Fatalf("SetPluginSecrets(good-pw): %v", err)
		}
		afterGood, err := env.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("GetPlugin after good secret: %v", err)
		}
		if afterGood.Status != domain.PluginStatusIdle || afterGood.LastErrorSummary != nil || afterGood.NextRunAt == nil {
			t.Fatalf("expected status=idle, last_error_summary=nil, next_run_at set; got %+v", afterGood)
		}
		parsedNext, parseErr := time.Parse(time.RFC3339Nano, *afterGood.NextRunAt)
		if parseErr != nil {
			t.Fatalf("parse updated next_run_at %q: %v", *afterGood.NextRunAt, parseErr)
		}
		delta := parsedNext.Sub(nowBefore)
		if delta < DefaultSourcePollInterval-5*time.Second || delta > DefaultSourcePollInterval+10*time.Second {
			t.Fatalf("updated next_run_at delta = %v, want ≈ %v", delta, DefaultSourcePollInterval)
		}
		goodArmed := env.timers.snapshot()[beforeGoodTimers:]
		if len(goodArmed) == 0 || goodArmed[len(goodArmed)-1] != DefaultSourcePollInterval {
			t.Fatalf("expected memory timer re-armed to %v, got %v", DefaultSourcePollInterval, goodArmed)
		}

		// R2 ③: Paused & Disabled instances with accumulated error counters -> SetPluginSecrets clears
		// in-memory backoff counters only, arms 0 timers, and leaves persisted status untouched.
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "bad-pw"}); err != nil {
			t.Fatalf("SetPluginSecrets(bad-pw before pause): %v", err)
		}
		if _, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID); !errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
			t.Fatalf("expected auth failure before pause, got %v", syncErr)
		}
		if _, err := env.mgr.SetPluginPaused(ctx, inst.InstanceID, true); err != nil {
			t.Fatalf("SetPluginPaused(true): %v", err)
		}
		beforePausedTimers := len(env.timers.snapshot())
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "good-pw-2"}); err != nil {
			t.Fatalf("SetPluginSecrets(paused): %v", err)
		}
		if len(env.timers.snapshot()) != beforePausedTimers {
			t.Fatalf("paused SetPluginSecrets armed unexpected timers: %v", env.timers.snapshot()[beforePausedTimers:])
		}
		afterPaused, err := env.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil || afterPaused.Status != domain.PluginStatusPaused {
			t.Fatalf("expected paused status preserved, got %+v (err=%v)", afterPaused, err)
		}
		ss.mu.Lock()
		pausedConsec := ss.slots[inst.InstanceID].consecutiveErrors
		pausedClassErrs := ss.slots[inst.InstanceID].classErrors[sourceBackoffIMAPAuthFailed]
		ss.mu.Unlock()
		if pausedConsec != 0 || pausedClassErrs != 0 {
			t.Fatalf("expected paused SetPluginSecrets to clear in-memory counters, got consec=%d classErrs=%d", pausedConsec, pausedClassErrs)
		}

		if _, err := env.mgr.SetPluginPaused(ctx, inst.InstanceID, false); err != nil {
			t.Fatalf("SetPluginPaused(false): %v", err)
		}
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "bad-pw"}); err != nil {
			t.Fatalf("SetPluginSecrets(bad-pw before disable): %v", err)
		}
		if _, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID); !errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
			t.Fatalf("expected auth failure before disable, got %v", syncErr)
		}
		if _, err := env.mgr.SetPluginEnabled(ctx, inst.InstanceID, false); err != nil {
			t.Fatalf("SetPluginEnabled(false): %v", err)
		}
		beforeDisabledTimers := len(env.timers.snapshot())
		if err := env.mgr.SetPluginSecrets(ctx, inst.InstanceID, map[string]string{"imap_password": "good-pw-3"}); err != nil {
			t.Fatalf("SetPluginSecrets(disabled): %v", err)
		}
		if len(env.timers.snapshot()) != beforeDisabledTimers {
			t.Fatalf("disabled SetPluginSecrets armed unexpected timers: %v", env.timers.snapshot()[beforeDisabledTimers:])
		}
		afterDisabled, err := env.mgr.GetPlugin(ctx, inst.InstanceID)
		if err != nil || afterDisabled.Status != domain.PluginStatusDisabled {
			t.Fatalf("expected disabled status preserved, got %+v (err=%v)", afterDisabled, err)
		}
		ss.mu.Lock()
		disabledConsec := ss.slots[inst.InstanceID].consecutiveErrors
		disabledClassErrs := ss.slots[inst.InstanceID].classErrors[sourceBackoffIMAPAuthFailed]
		ss.mu.Unlock()
		if disabledConsec != 0 || disabledClassErrs != 0 {
			t.Fatalf("expected disabled SetPluginSecrets to clear in-memory counters, got consec=%d classErrs=%d", disabledConsec, disabledClassErrs)
		}
	})

	t.Run("mixed_failure_classes_do_not_cross_contaminate_backoff", func(t *testing.T) {
		env := newOfficialIMAPTestEnv(t, "imap.mixed.example", "alice@example.com", "real-pw")
		inst := env.installOfficialIMAP(nil, "real-pw")

		eofErr := errors.New("simulated EOF")
		authErr := error(&imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAuthenticationFailed, Text: "Bad credentials"})

		runStep := func(step string, dialFail, loginFail error, wantAuth bool, wantDelay time.Duration, wantConsec int) {
			t.Helper()
			if dialFail != nil {
				env.dialErr.Store(&dialFail)
			} else {
				env.dialErr.Store(nil)
			}
			if loginFail != nil {
				env.loginErr.Store(&loginFail)
			} else {
				env.loginErr.Store(nil)
			}
			sum, err := env.mgr.SyncNow(ctx, inst.InstanceID)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", step)
			}
			if errors.Is(err, plugins.ErrIMAPAuthFailed) != wantAuth {
				t.Fatalf("%s: errors.Is(ErrIMAPAuthFailed)=%v, want %v (err=%v)", step, errors.Is(err, plugins.ErrIMAPAuthFailed), wantAuth, err)
			}
			if sum.NextDelay != wantDelay || sum.ConsecutiveErrors != wantConsec {
				t.Fatalf("%s: got nextDelay=%v consec=%d, want nextDelay=%v consec=%d",
					step, sum.NextDelay, sum.ConsecutiveErrors, wantDelay, wantConsec)
			}
		}
		resetBySuccess := func() {
			t.Helper()
			env.dialErr.Store(nil)
			env.loginErr.Store(nil)
			if _, err := env.mgr.SyncNow(ctx, inst.InstanceID); err != nil {
				t.Fatalf("resetBySuccess SyncNow: %v", err)
			}
		}

		// Sequence A: EOF -> EOF -> AuthFail = 5s -> 10s -> 30m
		runStep("A1_EOF", eofErr, nil, false, 5*time.Second, 1)
		runStep("A2_EOF", eofErr, nil, false, 10*time.Second, 2)
		runStep("A3_Auth", nil, authErr, true, 30*time.Minute, 3)

		resetBySuccess()

		// Sequence B: AuthFail(30m) -> AuthFail(6h) -> EOF (preserves unexpired ~6h auth backoff, NEVER shrinks to 5s) -> AuthFail(24h tier 3)
		runStep("B1_Auth", nil, authErr, true, 30*time.Minute, 1)
		runStep("B2_Auth", nil, authErr, true, 6*time.Hour, 2)
		env.dialErr.Store(&eofErr)
		env.loginErr.Store(nil)
		sumB3, errB3 := env.mgr.SyncNow(ctx, inst.InstanceID)
		if errB3 == nil || errors.Is(errB3, plugins.ErrIMAPAuthFailed) {
			t.Fatalf("B3_EOF: expected non-auth error, got %v", errB3)
		}
		if sumB3.ConsecutiveErrors != 3 || sumB3.NextDelay < 5*time.Hour+55*time.Minute || sumB3.NextDelay > 6*time.Hour {
			t.Fatalf("B3_EOF: expected unexpired ~6h auth backoff preserved, got nextDelay=%v consec=%d", sumB3.NextDelay, sumB3.ConsecutiveErrors)
		}
		runStep("B4_Auth", nil, authErr, true, 24*time.Hour, 4)

		resetBySuccess()

		// Sequence C: AuthFail(30m) -> EOF (preserves ~30m auth backoff) -> AuthFail(6h tier 2)
		runStep("C1_Auth", nil, authErr, true, 30*time.Minute, 1)
		env.dialErr.Store(&eofErr)
		env.loginErr.Store(nil)
		sumC2, errC2 := env.mgr.SyncNow(ctx, inst.InstanceID)
		if errC2 == nil || errors.Is(errC2, plugins.ErrIMAPAuthFailed) {
			t.Fatalf("C2_EOF: expected non-auth error, got %v", errC2)
		}
		if sumC2.ConsecutiveErrors != 2 || sumC2.NextDelay < 29*time.Minute || sumC2.NextDelay > 30*time.Minute {
			t.Fatalf("C2_EOF: expected unexpired ~30m auth backoff preserved, got nextDelay=%v consec=%d", sumC2.NextDelay, sumC2.ConsecutiveErrors)
		}
		runStep("C3_Auth", nil, authErr, true, 6*time.Hour, 3)
	})

	t.Run("wire_lowercase_unavailable_and_mixedcase_serverbug_use_standard_backoff", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code imap.ResponseCode
		}{
			{name: "lowercase_unavailable", code: imap.ResponseCode("unavailable")},
			{name: "mixedcase_ServerBug", code: imap.ResponseCode("ServerBug")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := newOfficialIMAPTestEnv(t, fmt.Sprintf("imap.r4-%s.example", strings.ReplaceAll(strings.ToLower(tc.name), "_", "-")), "u@example.com", "pw-r4")
				inst := env.installOfficialIMAP(nil, "pw-r4")

				transientErr := error(&imap.Error{
					Type: imap.StatusResponseTypeNo,
					Code: tc.code,
					Text: "Temporary backend error",
				})
				env.loginErr.Store(&transientErr)

				wantStd := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}
				for i, wantDelay := range wantStd {
					sum, syncErr := env.mgr.SyncNow(ctx, inst.InstanceID)
					if syncErr == nil {
						t.Fatalf("attempt %d: expected transient IMAP error, got nil", i+1)
					}
					if errors.Is(syncErr, plugins.ErrIMAPAuthFailed) {
						t.Fatalf("attempt %d: wire [%s] must NOT match ErrIMAPAuthFailed: %v", i+1, tc.code, syncErr)
					}
					if sum.ConsecutiveErrors != i+1 || sum.NextDelay != wantDelay {
						t.Fatalf("attempt %d: got consec=%d nextDelay=%v, want consec=%d nextDelay=%v",
							i+1, sum.ConsecutiveErrors, sum.NextDelay, i+1, wantDelay)
					}
				}
			})
		}
	})
}
