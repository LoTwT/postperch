package ui

import (
	"context"
	"fmt"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	s "github.com/egoist/mygo/style"
	mygoui "github.com/egoist/mygo/ui"
)

type stepClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newStepClock() *stepClock {
	return &stepClock{cur: time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cur = c.cur.Add(time.Second)
	return c.cur
}

func newTestAppServiceWithClock(t *testing.T, rootVersion string, clk domain.Clock) *application.AppService {
	t.Helper()
	svc, err := application.NewAppService(context.Background(), application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: rootVersion,
			ShortVersion:   "0.0.1",
			CommitSHA:      "test-sha",
			Injected:       true,
		},
		Clock:          clk,
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      stubAutostart{},
	})
	if err != nil {
		t.Fatalf("NewAppService: %v", err)
	}
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Errorf("svc.Close: %v", err)
		}
	})
	return svc
}

func rgbHueAndSat(c s.Color) (hue, sat float64) {
	r := float64(c.R)
	g := float64(c.G)
	b := float64(c.B)
	maxC := math.Max(r, math.Max(g, b))
	minC := math.Min(r, math.Min(g, b))
	delta := maxC - minC
	if maxC == 0 || delta < 1e-6 {
		return 0, 0
	}
	sat = delta / maxC
	switch maxC {
	case r:
		hue = 60 * math.Mod((g-b)/delta, 6)
	case g:
		hue = 60 * ((b-r)/delta + 2)
	default:
		hue = 60 * ((r-g)/delta + 4)
	}
	if hue < 0 {
		hue += 360
	}
	return hue, sat
}

func assertNotPurple(t *testing.T, name string, c s.Color) {
	t.Helper()
	hue, sat := rgbHueAndSat(c)
	// Purple / violet hues live roughly in [250°, 320°].
	if sat > 0.12 && hue >= 250 && hue <= 320 {
		t.Errorf("color %s has forbidden purple hue %.1f° (sat=%.2f, rgb=%d,%d,%d)", name, hue, sat, c.R, c.G, c.B)
	}
}

func TestPaperSkyTokensAndThemeContract(t *testing.T) {
	tok := DefaultPaperSkyTokens()
	theme := NewPaperSkyTheme()
	defaultLight := mygoui.LightTheme()

	// Must match docs/specs/desktop.md §6.1 color values exactly.
	checks := []struct {
		name string
		got  s.Color
		want s.Color
	}{
		{"SurfaceCanvas", tok.SurfaceCanvas, s.Hex("#f8f8f7")},
		{"SurfacePanel", tok.SurfacePanel, s.Hex("#f3f2f1")},
		{"SurfaceElevated", tok.SurfaceElevated, s.Hex("#fdfcfb")},
		{"SurfaceSubtle", tok.SurfaceSubtle, s.Hex("#eeeeed")},
		{"TextPrimary", tok.TextPrimary, s.Hex("#161615")},
		{"TextSecondary", tok.TextSecondary, s.Hex("#4e4d4b")},
		{"TextMuted", tok.TextMuted, s.Hex("#646361")},
		{"BorderSubtle", tok.BorderSubtle, s.RGBA(22, 22, 21, 0.10)},
		{"BorderDefault", tok.BorderDefault, s.RGBA(22, 22, 21, 0.16)},
		{"BorderStrong", tok.BorderStrong, s.Hex("#85837f")},
		{"AccentPrimary", tok.AccentPrimary, s.Hex("#1d65bd")},
		{"AccentHover", tok.AccentHover, s.Hex("#19519a")},
		{"AccentContrast", tok.AccentContrast, s.Hex("#fdfcfb")},
		{"AccentSoft", tok.AccentSoft, s.Hex("#ddecff")},
		{"TextAccent", tok.TextAccent, s.Hex("#19519a")},
		{"AgentBg", tok.AgentBg, s.Hex("#e9ecef")},
		{"AgentFg", tok.AgentFg, s.Hex("#303642")},
		{"SuccessFg", tok.SuccessFg, s.Hex("#16764f")},
		{"SuccessBg", tok.SuccessBg, s.Hex("#edfdf4")},
		{"WarningFg", tok.WarningFg, s.Hex("#a76107")},
		{"WarningBg", tok.WarningBg, s.Hex("#fff8e8")},
		{"DangerFg", tok.DangerFg, s.Hex("#9f2443")},
		{"DangerBg", tok.DangerBg, s.Hex("#fff0f3")},
	}
	for _, ch := range checks {
		if ch.got != ch.want {
			t.Errorf("%s = %+v, want %+v", ch.name, ch.got, ch.want)
		}
		assertNotPurple(t, ch.name, ch.got)
	}

	// Verify standalone *ui.Theme independence from MyGo LightTheme.
	if theme.Dark {
		t.Fatalf("PaperSkyTheme must be light-only (Dark=false)")
	}
	if theme.Background == defaultLight.Background || theme.Accent == defaultLight.Accent {
		t.Fatalf("PaperSkyTheme must not inherit MyGo LightTheme background/accent")
	}
	if theme.Background != tok.SurfaceCanvas || theme.Accent != tok.AccentPrimary || theme.Text != tok.TextPrimary {
		t.Fatalf("PaperSkyTheme fields must be wired from PaperSkyTokens")
	}
	if theme.Spacing != 4 || theme.Radius != 8 || theme.FontSize != 14 {
		t.Fatalf("unexpected PaperSkyTheme metrics: spacing=%v radius=%v fontSize=%v", theme.Spacing, theme.Radius, theme.FontSize)
	}
	for name, c := range map[string]s.Color{
		"Theme.Background":     theme.Background,
		"Theme.Surface":        theme.Surface,
		"Theme.SurfaceHover":   theme.SurfaceHover,
		"Theme.SurfacePressed": theme.SurfacePressed,
		"Theme.Accent":         theme.Accent,
		"Theme.AccentHover":    theme.AccentHover,
		"Theme.AccentPressed":  theme.AccentPressed,
		"Theme.Selection":      theme.Selection,
		"Theme.Focus":          theme.Focus,
		"Theme.Danger":         theme.Danger,
		"Theme.Warning":        theme.Warning,
		"Theme.Success":        theme.Success,
	} {
		assertNotPurple(t, name, c)
	}
}

func TestThreePaneLayoutNarrow900AndDefault1280Bounds(t *testing.T) {
	// Pure width math verification.
	w900 := computeThreePaneWidths(900)
	if w900.Nav < 216 || w900.Nav > 224 {
		t.Fatalf("900px nav=%v outside [216,224]", w900.Nav)
	}
	if w900.List < 300 || w900.List > 320 {
		t.Fatalf("900px list=%v outside [300,320]", w900.List)
	}
	if w900.Detail < 350 {
		t.Fatalf("900px detail=%v < 350", w900.Detail)
	}
	if w900.Nav+w900.List+w900.Detail+2 != 900 {
		t.Fatalf("900px widths + 2px dividers = %v, want 900", w900.Nav+w900.List+w900.Detail+2)
	}

	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")
	if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-news",
		ExternalID:  "layout-1",
		Kind:        "article",
		Title:       "Three-pane layout verification item",
		Content:     "Body content for narrow and default viewport layout assertions.",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}

	for _, tc := range []struct {
		name string
		w, h float32
	}{
		{"default-1280x800", 1280, 800},
		{"narrow-900x600", 900, 600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tt := mygoui.NewTester(NewMainView(svc), tc.w, tc.h)
			nav, okNav := tt.Find("nav-pane")
			list, okList := tt.Find("list-pane")
			detail, okDetail := tt.Find("detail-pane")
			if !okNav || !okList || !okDetail {
				t.Fatalf("missing pane bounds: nav=%v list=%v detail=%v", okNav, okList, okDetail)
			}
			if nav.W < 216 || nav.W > 224 {
				t.Errorf("%s nav width = %v, want [216,224]", tc.name, nav.W)
			}
			if list.W < 300 {
				t.Errorf("%s list width = %v, want >= 300", tc.name, list.W)
			}
			if detail.W < 350 {
				t.Errorf("%s detail width = %v, want >= 350", tc.name, detail.W)
			}
			if nav.X+nav.W > list.X+0.5 || list.X+list.W > detail.X+0.5 {
				t.Errorf("%s panes overlap: nav=%+v list=%+v detail=%+v", tc.name, nav, list, detail)
			}
			if detail.X+detail.W > tc.w+0.5 {
				t.Errorf("%s horizontal overflow: detail right=%v > %v", tc.name, detail.X+detail.W, tc.w)
			}
			assertReactiveHygiene(t, tt)
		})
	}
}

func TestInboxFiveGroupsOverlayFiltersAndKeysetPagination(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	mustCreate := func(src, ext, title string) domain.Message {
		t.Helper()
		out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    src,
			ExternalID:  ext,
			Kind:        "article",
			Title:       title,
			Content:     "Body of " + title,
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage %s: %v", ext, err)
		}
		return out.Message
	}

	// 5 untriaged messages (to test pagination with PageLimit=2, unread & source filters)
	u1 := mustCreate("src-alpha", "u-1", "Untriaged One")
	u2 := mustCreate("src-beta", "u-2", "Untriaged Two")
	u3 := mustCreate("src-alpha", "u-3", "Untriaged Three")
	u4 := mustCreate("src-alpha", "u-4", "Untriaged Four")
	u5 := mustCreate("src-beta", "u-5", "Untriaged Five")
	// Mark u5 as read so "仅未读" excludes it.
	if _, err := svc.SetMessageRead(ctx, domain.MessageSetReadInput{MessageID: u5.ID, Read: true}); err != nil {
		t.Fatalf("SetMessageRead u5: %v", err)
	}
	// Give u4 a lossless label containing comma and spaces.
	specialLabel := "  priority, urgent  "
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        u4.ID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Labels:           domain.Set([]string{specialLabel}),
	}); err != nil {
		t.Fatalf("TriageMessage u4 label: %v", err)
	}

	// Messages in the other 4 groups:
	triagedMsg := mustCreate("src-alpha", "t-1", "Triaged Followup Item")
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        triagedMsg.ID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("triage triagedMsg: %v", err)
	}

	archivedMsg := mustCreate("src-alpha", "a-1", "Archived Done Item")
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        archivedMsg.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("triage archivedMsg: %v", err)
	}

	humanDismissed := mustCreate("src-beta", "hd-1", "Human Dismissed Item")
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        humanDismissed.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("triage humanDismissed: %v", err)
	}

	agentDismissed := mustCreate("src-beta", "ad-1", "Agent Dismissed Audit Item")
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        agentDismissed.ID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
	}); err != nil {
		t.Fatalf("triage agentDismissed: %v", err)
	}
	_ = u1
	_ = u2
	_ = u3

	tt := mygoui.NewTester(NewMainViewWithOptions(svc, MainViewOptions{PageLimit: 2}), 1280, 800)

	// Default group is 待分拣 (untriaged): page 1 loads 2 items + "加载更多".
	if !tt.HasExactText("已载入最近 2+ 条") {
		t.Fatalf("expected truncated count '已载入最近 2+ 条', got texts: %v", tt.Texts())
	}
	if !tt.HasText("加载更多") {
		t.Fatalf("expected '加载更多' button on paginated list")
	}

	// Select u5 and edit a draft summary, then click "加载更多" and verify neither selection nor draft is lost.
	if err := tt.Click("msg-row-" + u5.ID); err != nil {
		t.Fatalf("click u5: %v", err)
	}
	if err := tt.Click("分拣摘要输入"); err != nil {
		t.Fatalf("click summary: %v", err)
	}
	tt.Type("draft kept across pagination")
	if err := tt.Click("加载更多消息"); err != nil {
		t.Fatalf("click load more: %v", err)
	}
	if !tt.HasExactText("已载入最近 4+ 条") {
		t.Fatalf("expected 4+ loaded after LoadMore, got texts: %v", tt.Texts())
	}
	if err := tt.Focus("分拣摘要输入"); err != nil {
		t.Fatalf("refocus summary after LoadMore: %v", err)
	}
	if !strings.Contains(tt.TextInputState().Text, "draft kept across pagination") {
		t.Fatalf("LoadMore must preserve active draft, got input=%q", tt.TextInputState().Text)
	}

	// Overlay "仅未读" filter: u5 (read) must disappear from list!
	if err := tt.Click("仅未读筛选"); err != nil {
		t.Fatalf("click unread filter: %v", err)
	}
	if tt.HasText("Untriaged Five") {
		// Note: u5 may still be displayed as detail title on right, check list row specifically.
		if _, found := tt.Find("msg-row-" + u5.ID); found {
			t.Fatalf("read message u5 must be filtered out when 仅未读 is active")
		}
	}

	// Overlay source filter "src-alpha" + lossless label filter "  priority, urgent  ".
	if err := tt.Click("nav-src-alpha"); err != nil {
		t.Fatalf("click src-alpha filter: %v", err)
	}
	if err := tt.Click("标签筛选开关"); err != nil {
		t.Fatalf("open label filter: %v", err)
	}
	if err := tt.Click("标签筛选输入"); err != nil {
		t.Fatalf("focus label filter input: %v", err)
	}
	tt.Type(specialLabel)
	if err := tt.Click("应用"); err != nil {
		t.Fatalf("apply label filter: %v", err)
	}
	if !tt.HasExactText("已载入 1 条") {
		t.Fatalf("expected exact 1 match for unread + src-alpha + lossless label, got texts: %v", tt.Texts())
	}
	if _, found := tt.Find("msg-row-" + u4.ID); !found {
		t.Fatalf("expected u4 in filtered results")
	}

	// Clear filters and verify all 5 inbox groups.
	if err := tt.Click("清除筛选"); err != nil {
		t.Fatalf("clear filters: %v", err)
	}
	if err := tt.Click("nav-跟进中"); err != nil {
		t.Fatalf("click 跟进中: %v", err)
	}
	if !tt.HasText("Triaged Followup Item") || !tt.HasExactText("已载入 1 条") {
		t.Fatalf("expected triaged group to show Triaged Followup Item, got texts: %v", tt.Texts())
	}

	if err := tt.Click("nav-已归档"); err != nil {
		t.Fatalf("click 已归档: %v", err)
	}
	if !tt.HasText("Archived Done Item") || !tt.HasExactText("已载入 1 条") {
		t.Fatalf("expected archived group to show Archived Done Item, got texts: %v", tt.Texts())
	}

	if err := tt.Click("nav-已忽略"); err != nil {
		t.Fatalf("click 已忽略: %v", err)
	}
	if !tt.HasText("Human Dismissed Item") || !tt.HasText("Agent Dismissed Audit Item") || !tt.HasExactText("已载入 2 条") {
		t.Fatalf("expected dismissed group to show both human and agent dismissed items, got texts: %v", tt.Texts())
	}

	if err := tt.Click("nav-Agent 忽略"); err != nil {
		t.Fatalf("click Agent 忽略: %v", err)
	}
	if !tt.HasText("Agent Dismissed Audit Item") || !tt.HasExactText("已载入 1 条") {
		t.Fatalf("expected Agent 忽略 to show only agent-dismissed item, got texts: %v", tt.Texts())
	}
	if _, found := tt.Find("msg-row-" + humanDismissed.ID); found {
		t.Fatalf("Agent 忽略 must exclude human-dismissed items")
	}

	assertReactiveHygiene(t, tt)
}

func TestOpenMessageNeverAutoMarksReadAndExplicitToggleWorks(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-tech",
		ExternalID:  "read-inv-1",
		Kind:        "article",
		Title:       "Unread Invariant Verification",
		Content:     "Opening this message must never automatically mark it read.",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := out.Message.ID

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	// Enable "仅未读" filter first to verify opening does not cause the row to vanish.
	if err := tt.Click("仅未读筛选"); err != nil {
		t.Fatalf("click unread filter: %v", err)
	}
	if err := tt.Click("msg-row-" + msgID); err != nil {
		t.Fatalf("open message: %v", err)
	}

	// Verify in SQLite: STILL unread!
	got, err := svc.GetMessage(ctx, msgID)
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if got.Message.ReadStatus != domain.ReadStatusUnread {
		t.Fatalf("opening message auto-marked read! status=%s", got.Message.ReadStatus)
	}
	if _, found := tt.Find("msg-row-" + msgID); !found {
		t.Fatalf("message vanished from 仅未读 list on open")
	}

	// Explicitly click "标为已读" -> now SQLite becomes read.
	if err := tt.Click("标为已读"); err != nil {
		t.Fatalf("click mark read: %v", err)
	}
	tt.Frame()
	got, err = svc.GetMessage(ctx, msgID)
	if err != nil {
		t.Fatalf("GetMessage after mark read: %v", err)
	}
	if got.Message.ReadStatus != domain.ReadStatusRead {
		t.Fatalf("expected ReadStatusRead after explicit toggle, got %s", got.Message.ReadStatus)
	}
	if !tt.HasText("标为未读") {
		t.Fatalf("expected button label to flip to '标为未读'")
	}

	// Explicitly toggle back to unread.
	if err := tt.Click("标为未读"); err != nil {
		t.Fatalf("click mark unread: %v", err)
	}
	tt.Frame()
	got, err = svc.GetMessage(ctx, msgID)
	if err != nil {
		t.Fatalf("GetMessage after mark unread: %v", err)
	}
	if got.Message.ReadStatus != domain.ReadStatusUnread {
		t.Fatalf("expected ReadStatusUnread after explicit toggle back, got %s", got.Message.ReadStatus)
	}
	assertReactiveHygiene(t, tt)
}

func TestAgentDismissedAuditClosureAndReturnToUntriaged(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-daily",
		ExternalID:  "audit-1",
		Kind:        "article",
		Title:       "Important Release Mistakenly Dismissed by Agent",
		Content:     "Full release notes body.",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := out.Message.ID

	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        msgID,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
		Summary:          domain.Set("Agent judged as newsletter noise"),
	}); err != nil {
		t.Fatalf("agent triage: %v", err)
	}

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
	if err := tt.Click("nav-Agent 忽略"); err != nil {
		t.Fatalf("open Agent 忽略: %v", err)
	}
	if _, found := tt.Find("msg-row-" + msgID); !found {
		t.Fatalf("expected agent-dismissed message in Agent 忽略")
	}

	// Open and human-triage to "跟进中" (triaged) -> must force actor="human" and remove from Agent 忽略!
	if err := tt.Click("msg-row-" + msgID); err != nil {
		t.Fatalf("select message: %v", err)
	}
	if err := tt.Click("快捷分拣-跟进中"); err != nil {
		t.Fatalf("click quick triage 跟进中: %v", err)
	}
	tt.Frame()

	got, err := svc.GetMessage(ctx, msgID)
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if got.Message.TriageStatus != domain.TriageStatusTriaged {
		t.Fatalf("triage_status = %s, want triaged", got.Message.TriageStatus)
	}
	if got.Message.TriagedBy == nil || *got.Message.TriagedBy != domain.TriageActorHuman {
		t.Fatalf("triaged_by = %v, want human", got.Message.TriagedBy)
	}
	if _, found := tt.Find("msg-row-" + msgID); found {
		t.Fatalf("human-triaged message must automatically leave Agent 忽略 group")
	}

	// Now click "退回待分拣" -> triage_status returns to untriaged so Agent can re-triage it.
	if err := tt.Click("快捷分拣-退回待分拣"); err != nil {
		t.Fatalf("click 退回待分拣: %v", err)
	}
	tt.Frame()

	got, err = svc.GetMessage(ctx, msgID)
	if err != nil {
		t.Fatalf("GetMessage after return: %v", err)
	}
	if got.Message.TriageStatus != domain.TriageStatusUntriaged {
		t.Fatalf("triage_status = %s, want untriaged", got.Message.TriageStatus)
	}

	// Confirm an external Agent is allowed to re-triage the returned message.
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        msgID,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: got.Message.TriageRevision,
	}); err != nil {
		t.Fatalf("Agent should be able to re-triage message returned to untriaged: %v", err)
	}
	assertReactiveHygiene(t, tt)
}

func TestLongBody50KBScrollSelectionPreservedAcrossEventBusRefreshAndSafeLinks(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	// Trap HTTP server to prove markdown external images are NEVER fetched automatically.
	var imgFetches atomic.Int32
	imgTrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imgFetches.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer imgTrap.Close()

	// Build >= 55 KB continuous Markdown document including remote image syntax.
	var bodyBuilder strings.Builder
	bodyBuilder.WriteString("LONG_DOC_START_MARKER: PostPerch Desktop Long Reading Verification\n")
	bodyBuilder.WriteString(fmt.Sprintf("![remote-image-must-not-load](%s/pixel.png)\n\n", imgTrap.URL))
	for i := 0; i < 650; i++ {
		fmt.Fprintf(&bodyBuilder, "Paragraph %04d: Continuous selectable reading body without virtualization fragmentation for PostPerch Desktop verification.\n", i)
	}
	bodyBuilder.WriteString("LONG_DOC_END_MARKER: Fin.")
	longBody := bodyBuilder.String()
	if len(longBody) < 55*1024 {
		t.Fatalf("longBody size %d < 55KB", len(longBody))
	}

	validURL := "https://example.com/articles/postperch?ref=desktop"
	longOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-long",
		ExternalID:  "long-55kb",
		Kind:        "article",
		Title:       "55KB Long Markdown Article",
		Content:     longBody,
		ContentType: domain.ContentTypeMarkdown,
		OriginalURL: &validURL,
	})
	if err != nil {
		t.Fatalf("CreateMessage long: %v", err)
	}

	jsURL := "javascript:alert(1)"
	unsafeOut, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-html",
		ExternalID:  "unsafe-html",
		Kind:        "article",
		Title:       "<script>alert('xss')</script> Untrusted HTML",
		Content:     "<h1>Raw HTML</h1><script>evil()</script>",
		ContentType: domain.ContentTypeHTML,
		OriginalURL: &jsURL,
	})
	if err != nil {
		t.Fatalf("CreateMessage unsafe: %v", err)
	}

	// Unit-test URL validation across all forbidden schemes.
	for _, bad := range []string{
		"",
		"   ",
		"javascript:alert(1)",
		"JAVASCRIPT:alert(1)",
		"file:///etc/passwd",
		"data:text/html,<script>alert(1)</script>",
		"mailto:test@example.com",
		"vbscript:msgbox(1)",
		"https://example.com/\r\ninjected",
		"/relative/path",
	} {
		if _, ok := ValidateSafeExternalURL(bad); ok {
			t.Errorf("ValidateSafeExternalURL(%q) = ok, want rejected", bad)
		}
		called := false
		if err := OpenSafeExternalURL(bad, func(string) error { called = true; return nil }); err == nil || called {
			t.Errorf("OpenSafeExternalURL(%q) must fail without invoking opener (called=%v, err=%v)", bad, called, err)
		}
	}

	var openedURLs []string
	tt := mygoui.NewTester(
		NewMainViewWithOptions(svc, MainViewOptions{
			OpenURL: func(rawURL string) error {
				openedURLs = append(openedURLs, rawURL)
				return nil
			},
		}),
		1280,
		800,
	)

	// Open 55KB markdown message.
	if err := tt.Click("msg-row-" + longOut.Message.ID); err != nil {
		t.Fatalf("click long message: %v", err)
	}

	// Zero remote image fetches for text/markdown!
	if imgFetches.Load() != 0 {
		t.Fatalf("markdown rendering must NEVER auto-fetch remote images, got %d requests", imgFetches.Load())
	}

	// Safe https link opens via injected opener.
	if err := tt.Click("打开原文链接"); err != nil {
		t.Fatalf("click safe external link: %v", err)
	}
	if !slices.Equal(openedURLs, []string{validURL}) {
		t.Fatalf("openedURLs = %v, want [%s]", openedURLs, validURL)
	}

	// F1: Real cross-viewport drag-scroll selection inside message-body-scroll!
	scrollRect, okScroll := tt.Find("message-body-scroll")
	if !okScroll {
		t.Fatalf("message-body-scroll not found")
	}
	if scrollRect.H < 150 {
		t.Fatalf("expected substantial message-body-scroll viewport height, got %+v", scrollRect)
	}
	startPt := mygoui.Point{X: scrollRect.X + 20, Y: scrollRect.Y + 20}
	nearBottomPt := mygoui.Point{X: scrollRect.X + 180, Y: scrollRect.Y + scrollRect.H - 4}

	tt.PressButton(startPt, 0, 1)
	tt.MoveTo(nearBottomPt)
	for range 45 {
		tt.Advance(16 * time.Millisecond)
	}
	tt.ReleaseButton(nearBottomPt, 0)
	tt.Frame()

	tt.SetClipboard("")
	tt.Key(mygoui.Cmd, mygoui.KeyC)
	dragSelected := tt.Clipboard()
	if !strings.Contains(dragSelected, "LONG_DOC_START_MARKER") {
		t.Fatalf("cross-viewport drag selection missing start marker; scrollRect=%+v got len=%d prefix=%q", scrollRect, len(dragSelected), dragSelected[:min(80, len(dragSelected))])
	}
	if !strings.Contains(dragSelected, "Paragraph 0020:") {
		t.Fatalf("cross-viewport drag selection did not scroll past initial viewport; scrollRect=%+v got len=%d tail=%q", scrollRect, len(dragSelected), dragSelected[max(0, len(dragSelected)-120):])
	}
	if !strings.Contains(longBody, dragSelected) {
		t.Fatalf("copied cross-viewport text is not an exact substring of longBody")
	}

	// Fire background EventBus refresh (both a new message arrival AND a concurrent
	// Agent triage update on the SAME 55KB message) and verify selection remains 100% intact!
	if _, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "rss-bg",
		ExternalID:  "bg-arrive-1",
		Kind:        "article",
		Title:       "Background Arriving Item",
		Content:     "Arrived while user was selecting long body.",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("CreateMessage bg: %v", err)
	}
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        longOut.Message.ID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
		Summary:          domain.Set("Agent background summary update"),
	}); err != nil {
		t.Fatalf("Agent update on same 55KB message: %v", err)
	}
	tt.Frame()

	tt.SetClipboard("sentinel")
	tt.Key(mygoui.Cmd, mygoui.KeyC)
	afterRefreshSelected := tt.Clipboard()
	if afterRefreshSelected != dragSelected {
		t.Fatalf("background EventBus refresh altered/cleared active selection: before len=%d, after len=%d", len(dragSelected), len(afterRefreshSelected))
	}

	// Verify Cmd+A / Cmd+C copies the ENTIRE >= 55KB body byte-for-byte.
	tt.SetClipboard("")
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Key(mygoui.Cmd, mygoui.KeyC)
	if tt.Clipboard() != longBody {
		t.Fatalf("Cmd+A/Cmd+C copied %d bytes, want exact %d bytes", len(tt.Clipboard()), len(longBody))
	}

	// F4: Without scrolling to bottom of the 55KB body, quick triage button in pinned header works!
	if err := tt.Click("快捷分拣-跟进中"); err != nil {
		t.Fatalf("quick triage on 55KB article failed: %v", err)
	}
	tt.Frame()
	triagedLong, err := svc.GetMessage(ctx, longOut.Message.ID)
	if err != nil || triagedLong.Message.TriageStatus != domain.TriageStatusTriaged {
		t.Fatalf("expected 55KB article triaged via pinned F4 bar, got status=%v err=%v", triagedLong.Message.TriageStatus, err)
	}

	// Switch to unsafe HTML message -> old body selection MUST be cleared, and javascript: link blocked!
	if err := tt.Click("msg-row-" + unsafeOut.Message.ID); err != nil {
		t.Fatalf("click unsafe message: %v", err)
	}
	tt.Frame()
	tt.SetClipboard("cleared-check")
	tt.Key(mygoui.Cmd, mygoui.KeyC)
	if tt.Clipboard() != "cleared-check" {
		t.Fatalf("switching messages must clear previous body selection, got %q", tt.Clipboard())
	}
	if !tt.HasText("原文链接协议不受支持，已阻止打开") {
		t.Fatalf("expected blocked unsafe link notice for javascript: URL")
	}
	if _, found := tt.Find("打开原文链接"); found {
		t.Fatalf("javascript: URL must NOT render clickable open button")
	}
	if len(openedURLs) != 1 {
		t.Fatalf("unsafe link must never invoke opener, openedURLs=%v", openedURLs)
	}
	assertReactiveHygiene(t, tt)
}

func TestDraftProtectionPerMessageIsolationAndAtomicThreeWayCASConflict(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	outA, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-draft",
		ExternalID:  "draft-a",
		Kind:        "article",
		Title:       "Draft Message Alpha",
		Content:     "Body Alpha",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage A: %v", err)
	}
	outB, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-draft",
		ExternalID:  "draft-b",
		Kind:        "article",
		Title:       "Draft Message Beta",
		Content:     "Body Beta",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage B: %v", err)
	}
	idA := outA.Message.ID
	idB := outB.Message.ID

	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	// Open A and write unsaved draft summary & label.
	if err := tt.Click("msg-row-" + idA); err != nil {
		t.Fatalf("select A: %v", err)
	}
	if err := tt.Click("草稿状态-跟进中"); err != nil {
		t.Fatalf("set draft status A: %v", err)
	}
	if err := tt.Click("分拣摘要输入"); err != nil {
		t.Fatalf("focus summary A: %v", err)
	}
	tt.Type("Human draft for Alpha")
	if err := tt.Click("新增标签输入"); err != nil {
		t.Fatalf("focus new label A: %v", err)
	}
	tt.Type("human-tag-a")
	if err := tt.Click("添加标签"); err != nil {
		t.Fatalf("add label A: %v", err)
	}

	// Background external Agent updates A (rev 0 -> rev 1) while human draft is unsaved!
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        idA,
		TriageStatus:     domain.TriageStatusDismissed,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
		Summary:          domain.Set("Agent rev 1 summary"),
		Labels:           domain.Set([]string{"agent-v1"}),
	}); err != nil {
		t.Fatalf("external agent update rev 1: %v", err)
	}
	tt.Frame()

	// Draft MUST NOT be overwritten, and update notice appears!
	if err := tt.Focus("分拣摘要输入"); err != nil {
		t.Fatalf("focus summary A check: %v", err)
	}
	if tt.TextInputState().Text != "Human draft for Alpha" || !tt.HasText("human-tag-a") {
		t.Fatalf("background EventBus refresh overwrote unsaved draft for A: summary=%q", tt.TextInputState().Text)
	}
	if !tt.HasText("此消息在后台已更新至版本 #1") {
		t.Fatalf("expected non-destructive background update notice, got texts: %v", tt.Texts())
	}

	// Switch to B and write a separate draft -> verify zero cross-contamination!
	if err := tt.Click("msg-row-" + idB); err != nil {
		t.Fatalf("select B: %v", err)
	}
	if err := tt.Click("分拣摘要输入"); err != nil {
		t.Fatalf("focus summary B: %v", err)
	}
	if tt.TextInputState().Text != "" {
		t.Fatalf("draft from A leaked into B: got %q", tt.TextInputState().Text)
	}
	tt.Type("Human draft for Beta")

	// Switch back to A -> A's unsaved draft is restored!
	if err := tt.Click("nav-已忽略"); err != nil {
		t.Fatalf("switch to 已忽略 where A moved: %v", err)
	}
	if err := tt.Click("msg-row-" + idA); err != nil {
		t.Fatalf("re-select A: %v", err)
	}
	if err := tt.Focus("分拣摘要输入"); err != nil {
		t.Fatalf("focus summary A restored check: %v", err)
	}
	if tt.TextInputState().Text != "Human draft for Alpha" || !tt.HasText("human-tag-a") {
		t.Fatalf("unsaved draft for A was not preserved across message switch: summary=%q", tt.TextInputState().Text)
	}

	// Submit A's draft (ExpectedRevision=0 vs server rev 1) -> MUST open atomic CAS conflict modal!
	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("click save A: %v", err)
	}
	tt.Frame()
	if !tt.HasText("分拣冲突确认") || !tt.HasText("服务端版本 #1") || !tt.HasText("Agent rev 1 summary") {
		t.Fatalf("expected triage_conflict modal showing rev #1, got texts: %v", tt.Texts())
	}

	// CRITICAL 3RD-UPDATE TEST: While modal is open at rev #1, another update advances A to rev #2!
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        idA,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 1,
		Summary:          domain.Set("Agent rev 2 summary"),
		Labels:           domain.Set([]string{"agent-v2"}),
	}); err != nil {
		t.Fatalf("external agent update rev 2: %v", err)
	}
	// Do NOT call tt.Frame() yet so the modal still holds rev #1 when user clicks overwrite,
	// testing the hard database CAS gate!
	if err := tt.Click("确认以我的草稿覆盖"); err != nil {
		t.Fatalf("click overwrite during 3rd update: %v", err)
	}
	tt.Frame()

	// Must RE-INTERCEPT conflict (rev 1 != 2), keep modal open, update to rev #2, and NEVER overwrite!
	if !tt.HasText("分拣冲突确认") || !tt.HasText("服务端版本 #2") || !tt.HasText("Agent rev 2 summary") {
		t.Fatalf("3rd concurrent update must re-trigger CAS conflict modal at rev #2, got texts: %v", tt.Texts())
	}
	afterBlocked, err := svc.GetMessage(ctx, idA)
	if err != nil {
		t.Fatalf("GetMessage A after blocked 3rd-update overwrite: %v", err)
	}
	if afterBlocked.Message.TriageRevision != 2 || stringPtrValue(afterBlocked.Message.Summary) != "Agent rev 2 summary" {
		t.Fatalf("unconditional overwrite happened despite 3rd update! got rev=%d summary=%q",
			afterBlocked.Message.TriageRevision, stringPtrValue(afterBlocked.Message.Summary))
	}

	// Now user re-confirms against rev #2 -> CAS succeeds (rev 2 -> rev 3)!
	if err := tt.Click("确认以我的草稿覆盖"); err != nil {
		t.Fatalf("click overwrite against rev #2: %v", err)
	}
	tt.Frame()

	if tt.HasText("分拣冲突确认") {
		t.Fatalf("conflict modal should close after successful CAS overwrite")
	}
	finalA, err := svc.GetMessage(ctx, idA)
	if err != nil {
		t.Fatalf("GetMessage A final: %v", err)
	}
	if finalA.Message.TriageRevision != 3 ||
		finalA.Message.TriageStatus != domain.TriageStatusTriaged ||
		finalA.Message.TriagedBy == nil || *finalA.Message.TriagedBy != domain.TriageActorHuman ||
		stringPtrValue(finalA.Message.Summary) != "Human draft for Alpha" ||
		!slices.Equal(finalA.Message.Labels, []string{"human-tag-a"}) {
		t.Fatalf("unexpected final A after CAS overwrite: %+v", finalA.Message)
	}

	// Test "放弃草稿并加载最新" path on Message B!
	if err := tt.Click("nav-待分拣"); err != nil {
		t.Fatalf("switch back to 待分拣: %v", err)
	}
	if err := tt.Click("msg-row-" + idB); err != nil {
		t.Fatalf("select B again: %v", err)
	}
	// External update advances B rev 0 -> rev 1.
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        idB,
		TriageStatus:     domain.TriageStatusTriaged,
		Actor:            domain.TriageActorAgent,
		ExpectedRevision: 0,
		Summary:          domain.Set("Server wins for Beta"),
	}); err != nil {
		t.Fatalf("external update B: %v", err)
	}
	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("save B to trigger conflict: %v", err)
	}
	tt.Frame()
	if !tt.HasText("分拣冲突确认") {
		t.Fatalf("expected conflict modal for B")
	}
	if err := tt.Click("放弃草稿并加载最新"); err != nil {
		t.Fatalf("click discard draft: %v", err)
	}
	tt.Frame()
	if tt.HasText("分拣冲突确认") {
		t.Fatalf("conflict modal should close after discard")
	}
	if err := tt.Focus("分拣摘要输入"); err != nil {
		t.Fatalf("focus summary B after discard: %v", err)
	}
	if tt.TextInputState().Text != "Server wins for Beta" {
		t.Fatalf("discard should replace draft with server latest, got %q", tt.TextInputState().Text)
	}
	assertReactiveHygiene(t, tt)
}

func TestLosslessLabelEditorSpecialCharsLongLabelAndNarrow900(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppService(t, "0.0.1-dev.0")

	out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
		SourceID:    "src-labels",
		ExternalID:  "lbl-1",
		Kind:        "article",
		Title:       "Lossless Label Edge Cases",
		Content:     "Testing commas, fullwidth commas, newlines, spaces, literal arrows, and long labels.",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	msgID := out.Message.ID

	longLabel := "ultra-long-single-label-without-breaks-" + strings.Repeat("abcdefghij0123456789", 5)
	initialLabels := []string{
		"alpha, beta，gamma",
		"  leading and trailing  ",
		"first line\nsecond line",
		"literal↵arrow",
		longLabel,
	}
	if _, err := svc.TriageMessage(ctx, domain.MessageTriageInput{
		MessageID:        msgID,
		TriageStatus:     domain.TriageStatusUntriaged,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Labels:           domain.Set(initialLabels),
	}); err != nil {
		t.Fatalf("seed lossless labels: %v", err)
	}

	// Verify inspection accurately distinguishes real '\n' from literal '↵'.
	nlInfo := inspectLosslessLabel("first line\nsecond line")
	litInfo := inspectLosslessLabel("literal↵arrow")
	if nlInfo.NewlineCount != 1 {
		t.Fatalf("expected NewlineCount=1 for real newline, got %d", nlInfo.NewlineCount)
	}
	if litInfo.NewlineCount != 0 {
		t.Fatalf("literal '↵' must NOT be reported as a newline, got %d", litInfo.NewlineCount)
	}
	padInfo := inspectLosslessLabel("  leading and trailing  ")
	if padInfo.LeadingSpaces != 2 || padInfo.TrailingSpaces != 2 {
		t.Fatalf("expected LeadingSpaces=2 TrailingSpaces=2, got %+v", padInfo)
	}

	// Mount at 900x600 narrow window to verify zero overflow / overlap in lossless label editor!
	tt := mygoui.NewTester(NewMainView(svc), 900, 600)
	if err := tt.Click("msg-row-" + msgID); err != nil {
		t.Fatalf("select message: %v", err)
	}

	// Verify 900px pane bounds remain intact with ultra-long label displayed.
	nav, _ := tt.Find("nav-pane")
	list, _ := tt.Find("list-pane")
	detail, _ := tt.Find("detail-pane")
	if detail.W < 350 || detail.X+detail.W > 900.5 || nav.X+nav.W > list.X+0.5 || list.X+list.W > detail.X+0.5 {
		t.Fatalf("900px narrow layout broken with ultra-long label: nav=%+v list=%+v detail=%+v", nav, list, detail)
	}
	if !tt.HasText("前空×2") || !tt.HasText("尾空×2") || !tt.HasText("换行") {
		t.Fatalf("expected explicit whitespace and newline visual badges, got texts: %v", tt.Texts())
	}

	// Edit ONLY summary and save -> all 5 lossless labels MUST remain 100% untouched!
	if err := tt.Click("分拣摘要输入"); err != nil {
		t.Fatalf("focus summary: %v", err)
	}
	tt.Type("Summary-only edit must preserve all special labels")
	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("save summary-only edit: %v", err)
	}
	tt.Frame()

	got, err := svc.GetMessage(ctx, msgID)
	if err != nil {
		t.Fatalf("GetMessage after summary-only edit: %v", err)
	}
	if stringPtrValue(got.Message.Summary) != "Summary-only edit must preserve all special labels" {
		t.Fatalf("summary not saved: %q", stringPtrValue(got.Message.Summary))
	}
	if !slices.Equal(got.Message.Labels, initialLabels) {
		t.Fatalf("summary-only edit damaged labels!\ngot:  %#v\nwant: %#v", got.Message.Labels, initialLabels)
	}

	// Scroll triage editor down slightly at 900x600 so label rows are in viewport, then add/edit/delete.
	edScroll, okEd := tt.Find("triage-editor-scroll")
	if !okEd {
		t.Fatalf("triage-editor-scroll not found")
	}
	edMid := mygoui.Point{X: edScroll.X + edScroll.W/2, Y: edScroll.Y + edScroll.H/2}
	tt.Scroll(edMid, 0, 120)
	tt.Frame()

	// Add a brand-new label containing comma, fullwidth comma, newline, and leading/trailing spaces!
	if err := tt.Click("新增标签输入"); err != nil {
		t.Fatalf("focus new label input: %v", err)
	}
	tt.Type(" new, 标签，line1")
	tt.Key(0, mygoui.KeyEnter)
	tt.Type("line2 ")
	if err := tt.Click("添加标签"); err != nil {
		t.Fatalf("click add label: %v", err)
	}

	// Label #0 is already visible in viewport after the initial scroll; edit it inline.
	if err := tt.Click("编辑标签 0"); err != nil {
		t.Fatalf("click edit label 0: %v", err)
	}
	tt.Scroll(edMid, 0, 80)
	tt.Frame()
	if err := tt.Click("编辑标签-0"); err != nil {
		t.Fatalf("focus edit label 0 textarea: %v", err)
	}
	tt.Key(mygoui.Cmd, mygoui.KeyA)
	tt.Type(" edited, 标签，preserved ")
	if err := tt.Click("保存标签"); err != nil {
		t.Fatalf("save edited label 0: %v", err)
	}
	tt.Scroll(edMid, 0, 180)
	tt.Frame()
	if err := tt.Click("删除标签 3"); err != nil {
		t.Fatalf("delete label 3: %v", err)
	}
	// Scroll back to top of editor to click "保存分拣".
	tt.Scroll(edMid, 0, -500)
	tt.Frame()

	if err := tt.Click("保存分拣"); err != nil {
		t.Fatalf("save modified labels: %v", err)
	}
	tt.Frame()

	got, err = svc.GetMessage(ctx, msgID)
	if err != nil {
		t.Fatalf("GetMessage after label edits: %v", err)
	}
	wantLabels := []string{
		" edited, 标签，preserved ",
		"  leading and trailing  ",
		"first line\nsecond line",
		longLabel,
		" new, 标签，line1\nline2 ",
	}
	if !slices.Equal(got.Message.Labels, wantLabels) {
		t.Fatalf("lossless label round-trip mismatch!\ngot:  %#v\nwant: %#v", got.Message.Labels, wantLabels)
	}
	assertReactiveHygiene(t, tt)
}

func TestKeyboardNavigationFocusTakesTextAndIMEIsolation(t *testing.T) {
	ctx := context.Background()
	svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())

	var ids []string
	for i := 1; i <= 3; i++ {
		out, err := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "src-kb",
			ExternalID:  fmt.Sprintf("kb-%d", i),
			Kind:        "article",
			Title:       fmt.Sprintf("Keyboard Nav Item %d", i),
			Content:     fmt.Sprintf("Body %d", i),
			ContentType: domain.ContentTypePlain,
		})
		if err != nil {
			t.Fatalf("CreateMessage %d: %v", i, err)
		}
		ids = append(ids, out.Message.ID)
	}
	// List is ordered newest first (ids[2], ids[1], ids[0]).
	tt := mygoui.NewTester(NewMainView(svc), 1280, 800)

	// No text input focused -> j selects first item (ids[2]), second j moves to ids[1], k returns to ids[2].
	tt.Key(0, mygoui.KeyJ)
	tt.Frame()
	if !tt.HasExactText("Body 3") {
		t.Fatalf("first 'j' should select newest item (Body 3), got texts: %v", tt.Texts())
	}
	tt.Key(0, mygoui.KeyJ)
	tt.Frame()
	if !tt.HasExactText("Body 2") {
		t.Fatalf("second 'j' should select Body 2, got texts: %v", tt.Texts())
	}
	tt.Key(0, mygoui.KeyK)
	tt.Frame()
	if !tt.HasExactText("Body 3") {
		t.Fatalf("'k' should navigate back to Body 3, got texts: %v", tt.Texts())
	}

	// 'm' toggles read status when not in text input.
	tt.Key(0, mygoui.KeyM)
	tt.Frame()
	got3, err := svc.GetMessage(ctx, ids[2])
	if err != nil || got3.Message.ReadStatus != domain.ReadStatusRead {
		t.Fatalf("'m' shortcut should mark Body 3 read, got status=%v err=%v", got3.Message.ReadStatus, err)
	}

	// 'e' focuses summary TextArea (F4).
	tt.Key(0, mygoui.KeyE)
	tt.Frame()
	if active, _ := tt.TextInputActive(); !active {
		t.Fatalf("'e' shortcut should focus summary TextArea (TextInputActive=true)")
	}

	// While summary TextArea has focus (FocusTakesText == true), single-key shortcuts MUST NOT fire!
	tt.Type("jkme1230")
	tt.Key(0, mygoui.KeyJ)
	tt.Key(0, mygoui.KeyK)
	tt.Key(0, mygoui.KeyM)
	tt.Key(0, mygoui.Key1)
	tt.Key(0, mygoui.KeyEscape)
	tt.Frame()

	// Still showing Body 3, still Read, still Untriaged, and typed text is intact!
	if !tt.HasExactText("Body 3") {
		t.Fatalf("shortcuts fired while TextArea was focused; selection jumped away from Body 3")
	}
	got3, err = svc.GetMessage(ctx, ids[2])
	if err != nil {
		t.Fatalf("GetMessage ids[2]: %v", err)
	}
	if got3.Message.ReadStatus != domain.ReadStatusRead || got3.Message.TriageStatus != domain.TriageStatusUntriaged {
		t.Fatalf("shortcuts mutated message state during text focus: read=%s triage=%s", got3.Message.ReadStatus, got3.Message.TriageStatus)
	}
	if !strings.Contains(tt.TextInputState().Text, "jkme1230") {
		t.Fatalf("typed characters were intercepted while TextArea was focused; text=%q", tt.TextInputState().Text)
	}

	// Chinese IME composition state: Compose -> press shortcut keys -> commit Chinese text.
	tt.Compose("zhongwen", 8)
	tt.Key(0, mygoui.KeyJ)
	tt.Key(0, mygoui.KeyK)
	tt.Key(0, mygoui.KeyM)
	tt.Key(0, mygoui.KeyE)
	tt.Type("中文摘要")
	tt.Frame()

	if !tt.HasExactText("Body 3") {
		t.Fatalf("shortcuts intercepted during Chinese IME composition")
	}
	if !strings.Contains(tt.TextInputState().Text, "中文摘要") {
		t.Fatalf("committed Chinese IME text missing from summary input; text=%q", tt.TextInputState().Text)
	}

	// Also verify FocusTakesText & IME isolation in the lossless label input.
	if err := tt.Click("新增标签输入"); err != nil {
		t.Fatalf("focus new label input for IME test: %v", err)
	}
	tt.Compose("biaoqian", 8)
	tt.Key(0, mygoui.KeyJ)
	tt.Key(0, mygoui.KeyK)
	tt.Key(0, mygoui.KeyEscape)
	tt.Type("中文标签")
	tt.Frame()
	if !tt.HasExactText("Body 3") {
		t.Fatalf("shortcuts intercepted during label input IME composition")
	}
	if !strings.Contains(tt.TextInputState().Text, "中文标签") {
		t.Fatalf("committed Chinese IME text missing from label input; text=%q", tt.TextInputState().Text)
	}
	assertReactiveHygiene(t, tt)
}

func saveTesterPNG(t *testing.T, tt *mygoui.Tester, dir, name string) {
	t.Helper()
	img := tt.Image()
	if img == nil || img.Bounds().Empty() {
		t.Fatalf("rendered empty image for %s", name)
	}
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	outPath := filepath.Join(dir, name)
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatalf("create %s: %v", outPath, err)
	}
	defer func() { _ = f.Close() }()
	if err := png.Encode(f, img); err != nil {
		t.Fatalf("encode png %s: %v", outPath, err)
	}
}

func TestRenderPaperSkyScreenshots(t *testing.T) {
	outDir := os.Getenv("POSTPERCH_SCREENSHOT_DIR")
	ctx := context.Background()

	// 1. 1280x800 Default Inbox Three-Pane Reading View
	{
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		origURL := "https://go.dev/blog/postperch-desktop-notes"
		_, _ = svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "github-releases",
			ExternalID:  "rel-1",
			Kind:        "release",
			Title:       "Go 1.27.3 发布说明与纯 Go 桌面性能优化",
			Content:     "Go 1.27.3 包含编译器内联改进、纯 Go SQLite 事务稳定性增强以及 macOS 原生界面渲染优化。",
			ContentType: domain.ContentTypePlain,
		})
		m2, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:   "rss-engineering",
			ExternalID: "art-2",
			Kind:       "article",
			Title:      "PostPerch Desktop 架构手记：单一权威核心与 Paper · Sky 原生收件箱",
			Content: "在 PostPerch Desktop 中，收件箱、插件调度器与本地回环 MCP 服务共享单一纯 Go SQLite 核心。\n\n" +
				"核心设计不变量包括：\n" +
				"1. 打开消息绝不自动标为已读，避免在「仅未读」筛选下列表跳动；\n" +
				"2. 正文采用单个连续可滚动文本容器，支持跨视口自由拖选与整篇精确复制；\n" +
				"3. 所有人工分拣均采用乐观锁版本校验（CAS），并发修改时弹出完整对比窗口保护草稿；\n" +
				"4. 外部 HTML 与 Markdown 内容严格按不可信纯文本展示，不执行脚本，不自动联网加载图片。\n\n" +
				"通过左侧 5 个收件箱分组与「Agent 忽略」查漏闭环，人类可以在安静的 Paper · Sky 亮色界面中高效复核与决策。",
			ContentType: domain.ContentTypeMarkdown,
			OriginalURL: &origURL,
		})
		_, _ = svc.TriageMessage(ctx, domain.MessageTriageInput{
			MessageID:        m2.Message.ID,
			TriageStatus:     domain.TriageStatusUntriaged,
			Actor:            domain.TriageActorAgent,
			ExpectedRevision: 0,
			Summary:          domain.Set("总结桌面端单一核心、连续阅读选区与原子分拣冲突保护设计"),
			Labels:           domain.Set([]string{"架构设计", "桌面端, 必读"}),
		})
		m3, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "rss-security",
			ExternalID:  "sec-3",
			Kind:        "advisory",
			Title:       "本地代理与 SSRF 防护实践 checklist",
			Content:     "确保所有外链仅允许 http/https 协议并通过宿主系统浏览器打开。",
			ContentType: domain.ContentTypePlain,
		})
		_, _ = svc.SetMessageRead(ctx, domain.MessageSetReadInput{MessageID: m3.Message.ID, Read: true})

		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		if err := tt.Click("msg-row-" + m2.Message.ID); err != nil {
			t.Fatalf("select m2: %v", err)
		}
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "01_inbox_1280x800.png")
		assertReactiveHygiene(t, tt)
	}

	// 2. 900x600 Narrow Window Three-Pane Protection + Lossless Label Editor (long + space/newline labels)
	{
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		longLbl := "super-long-unbroken-lossless-label-" + strings.Repeat("postperch123", 6)
		m, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "rss-design",
			ExternalID:  "narrow-1",
			Kind:        "article",
			Title:       "窄窗三栏保护与无损标签编辑验收",
			Content:     "在 900×600 最小窗口下，左侧导航、中间列表与右侧详情应保持清晰可读，无横向溢出或遮挡。",
			ContentType: domain.ContentTypePlain,
		})
		_, _ = svc.TriageMessage(ctx, domain.MessageTriageInput{
			MessageID:        m.Message.ID,
			TriageStatus:     domain.TriageStatusUntriaged,
			Actor:            domain.TriageActorHuman,
			ExpectedRevision: 0,
			Summary:          domain.Set("验证含前导/尾随空格、逗号、换行与超长单标签的无损展示"),
			Labels: domain.Set([]string{
				"  前导与尾随空格  ",
				"第一行\n第二行",
				longLbl,
				"含英文逗号, 与中文逗号，",
			}),
		})

		tt := mygoui.NewTester(NewMainView(svc), 900, 600)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		if err := tt.Click("msg-row-" + m.Message.ID); err != nil {
			t.Fatalf("select narrow m: %v", err)
		}
		// Scroll triage editor to showcase space, newline, and ultra-long unbroken labels clearly in 900x600.
		if edRect, ok := tt.Find("triage-editor-scroll"); ok {
			tt.Scroll(mygoui.Point{X: edRect.X + edRect.W/2, Y: edRect.Y + edRect.H/2}, 0, 175)
		}
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "02_narrow_900x600_lossless_labels.png")
		assertReactiveHygiene(t, tt)
	}

	// 3. 1280x800 Atomic triage_conflict Comparison Modal
	{
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		m, _ := svc.CreateMessage(ctx, domain.MessageCreateInput{
			SourceID:    "github-issues",
			ExternalID:  "conflict-1",
			Kind:        "issue",
			Title:       "核心调度器并发修改时的原子分拣冲突处理",
			Content:     "当用户编辑草稿期间外部 Agent 更新了分拣状态，提交将触发 CAS 冲突对比弹窗。",
			ContentType: domain.ContentTypePlain,
		})

		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		if err := tt.Click("msg-row-" + m.Message.ID); err != nil {
			t.Fatalf("select conflict m: %v", err)
		}
		if err := tt.Click("草稿状态-跟进中"); err != nil {
			t.Fatalf("set draft status: %v", err)
		}
		if err := tt.Click("分拣摘要输入"); err != nil {
			t.Fatalf("focus summary: %v", err)
		}
		tt.Type("人工本地草稿：需要安排下周排查并保留原始上下文")
		if err := tt.Click("新增标签输入"); err != nil {
			t.Fatalf("focus label: %v", err)
		}
		tt.Type("人工复核, 优先")
		if err := tt.Click("添加标签"); err != nil {
			t.Fatalf("add label: %v", err)
		}

		// Simulate concurrent Agent triage updating revision 0 -> 1.
		_, _ = svc.TriageMessage(ctx, domain.MessageTriageInput{
			MessageID:        m.Message.ID,
			TriageStatus:     domain.TriageStatusDismissed,
			Actor:            domain.TriageActorAgent,
			ExpectedRevision: 0,
			Summary:          domain.Set("Agent 判定为低优先级通知并标记忽略"),
			Labels:           domain.Set([]string{"自动分类", "低优先级"}),
		})

		if err := tt.Click("保存分拣"); err != nil {
			t.Fatalf("trigger conflict modal: %v", err)
		}
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "03_triage_conflict_modal_1280x800.png")
		assertReactiveHygiene(t, tt)
	}

	// 4. 1280x800 First-Run Empty Guidance State
	{
		svc := newTestAppServiceWithClock(t, "0.0.1-dev.0", newStepClock())
		tt := mygoui.NewTester(NewMainView(svc), 1280, 800)
		tt.SetScale(2)
		tt.SetTitleBar(mygoui.TitleBar{Height: 38, Left: 76, Bottom: 32})
		tt.Frame()
		saveTesterPNG(t, tt, outDir, "04_empty_onboarding_1280x800.png")
		assertReactiveHygiene(t, tt)
	}
}
