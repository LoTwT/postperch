package ui

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/scheduler"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
)

func TestOfficialRSSSourceDesktopUIEndToEnd(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	pub1 := now.Add(-30 * time.Minute).Format(time.RFC1123Z)
	pub2 := now.Add(-15 * time.Minute).Format(time.RFC1123Z)

	feedURL := "https://feeds.example.com/tech.xml"
	rssXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>PostPerch 工程周报</title>
    <link>https://feeds.example.com/</link>
    <description>Official RSS UI E2E Feed</description>
    <item>
      <guid isPermaLink="false">rss-e2e-item-1</guid>
      <title>纯 Go 桌面端正式完成三插件闭环</title>
      <link>https://feeds.example.com/posts/pure-go-e2e</link>
      <pubDate>%s</pubDate>
      <author>editor@example.com</author>
      <category>desktop</category>
      <description><![CDATA[<p>RSS 官方插件已完成从官方目录审查导入、连接探测、同步入库到收件箱展示的完整 UI 闭环。</p><p><a href="/docs/rss">阅读说明</a></p>]]></description>
    </item>
    <item>
      <guid isPermaLink="false">rss-e2e-item-2</guid>
      <title>FTS5 检索与分拣工作流</title>
      <link>https://feeds.example.com/posts/fts5-triage</link>
      <pubDate>%s</pubDate>
      <description>支持本地关键词检索与零污染标签管理。</description>
    </item>
  </channel>
</rss>`, pub1, pub2)

	transport := uiRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != feedURL {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found",
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("not found")),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header: http.Header{
				"Content-Type": []string{"application/rss+xml; charset=utf-8"},
				"ETag":         []string{`"rss-ui-e2e-v1"`},
			},
			Body:    io.NopCloser(strings.NewReader(rssXML)),
			Request: req,
		}, nil
	})

	// 1. Fresh Desktop startup using real production OfficialCatalog() (zero preinstalled plugins).
	svc, err := application.NewAppService(ctx, application.Options{
		BuildInfo: &buildinfo.Info{
			ProductVersion: "0.0.1-dev.0",
			ShortVersion:   "0.0.1",
			CommitSHA:      "rss-e2e-sha",
			Injected:       true,
		},
		Paths:          application.PathOptions{DataDir: t.TempDir()},
		SecretsOptions: secrets.Options{Keychain: &stubKeychain{}},
		Power:          application.NoopPowerController{},
		Autostart:      &controllableAutostart{},
		PluginSchedulerOptions: &scheduler.ManagerOptions{
			BaseTransport: transport,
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

	// Fresh inbox displays empty guidance.
	if !tt.HasText("准备就绪，等待接入来源") {
		t.Fatalf("expected fresh empty inbox guidance, got texts: %v", tt.Texts())
	}

	// 2. Navigate to 插件管理 and verify official RSS source is listed in 「官方插件目录」.
	if err := tt.Click("nav-插件管理"); err != nil {
		t.Fatalf("click nav-插件管理: %v", err)
	}
	tt.Frame()
	if !tt.HasText("官方插件目录") || !tt.HasText("RSS / Atom 订阅来源") || !tt.HasText("审查并导入") {
		t.Fatalf("expected official catalog RSS / Atom 订阅来源 entry, got texts: %v", tt.Texts())
	}

	// 3. Click "审查并导入" -> verify zero-execution static review modal for postperch.rss-source.
	if err := tt.Click("official-catalog-import-postperch.rss-source"); err != nil {
		t.Fatalf("click official-catalog-import-postperch.rss-source: %v", err)
	}
	tt.Frame()

	modalTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"RSS / Atom 订阅来源 · v1.0.0",
		"零代码执行预审",
		"20 秒（默认 15 秒）",
		"实时解析的具体派生目标与凭据路径",
	} {
		if !strings.Contains(modalTexts, want) {
			t.Fatalf("RSS review modal missing %q;\ntexts:\n%s", want, modalTexts)
		}
	}

	// 4. Configure Feed URL and verify derived host appears live before authorization.
	scrollAreaDown(t, tt, "plugin-review-scroll", 360)
	if err := tt.Focus("review-cfg-feed_url"); err != nil {
		t.Fatalf("focus review-cfg-feed_url: %v", err)
	}
	tt.Type(feedURL)
	tt.Frame()

	liveTexts := strings.Join(tt.Texts(), "\n")
	if !strings.Contains(liveTexts, "feeds.example.com") {
		t.Fatalf("expected live derived host feeds.example.com in review modal;\ntexts:\n%s", liveTexts)
	}

	// 5. Confirm authorization and install.
	if err := tt.Click("确认授权并安装"); err != nil {
		t.Fatalf("click 确认授权并安装: %v", err)
	}
	waitForInboxIdle(t, tt, nil)

	installed, err := svc.ListPlugins(ctx, nil)
	if err != nil || len(installed) != 1 || installed[0].PluginID != "postperch.rss-source" {
		t.Fatalf("expected 1 installed postperch.rss-source instance, got %+v (err=%v)", installed, err)
	}
	inst := installed[0]

	// 6. Trigger TestConnection through the real UI button and verify rich summary feedback.
	if err := tt.Click("测试连接"); err != nil {
		t.Fatalf("click 测试连接: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var testConnFeedback string
	for time.Now().Before(deadline) {
		tt.Frame()
		joined := strings.Join(tt.Texts(), "\n")
		if strings.Contains(joined, "连接测试成功") {
			testConnFeedback = joined
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if testConnFeedback == "" {
		t.Fatalf("expected TestConnection success feedback in UI, got texts: %v", tt.Texts())
	}
	for _, want := range []string{"RSS 2.0", "PostPerch 工程周报", "共 2 条"} {
		if !strings.Contains(testConnFeedback, want) {
			t.Fatalf("TestConnection UI feedback missing %q;\ntexts:\n%s", want, testConnFeedback)
		}
	}

	// 7. Trigger SyncNow via AppService (real embedded rss-source.ts) and verify 2 items persisted.
	sum, err := svc.SyncPluginNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("SyncPluginNow(postperch.rss-source): %v", err)
	}
	if sum.Committed != 2 {
		t.Fatalf("expected 2 synced RSS items, got %d", sum.Committed)
	}

	listOut, err := svc.ListMessages(ctx, domain.MessageListInput{})
	if err != nil || len(listOut.Messages) != 2 {
		t.Fatalf("ListMessages expected 2 synced RSS messages, got %d (err=%v)", len(listOut.Messages), err)
	}
	var targetMsg domain.Message
	for _, m := range listOut.Messages {
		if len(m.Labels) != 0 {
			t.Fatalf("synced RSS message %s polluted PostPerch triage labels: %v", m.ExternalID, m.Labels)
		}
		if strings.Contains(m.Title, "纯 Go 桌面端正式完成三插件闭环") {
			targetMsg = m
		}
	}
	if targetMsg.ID == "" {
		t.Fatalf("expected synced RSS item '纯 Go 桌面端正式完成三插件闭环', got %+v", listOut.Messages)
	}

	// 8. Switch to Inbox ("nav-待分拣") and verify both items & selected detail render cleanly.
	if err := tt.Click("nav-待分拣"); err != nil {
		t.Fatalf("click nav-待分拣: %v", err)
	}
	waitForInboxIdle(t, tt, view)

	if err := tt.Click("msg-row-" + targetMsg.ID); err != nil {
		t.Fatalf("click msg-row-%s: %v", targetMsg.ID, err)
	}
	waitForInboxIdle(t, tt, view)

	inboxTexts := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{
		"纯 Go 桌面端正式完成三插件闭环",
		"FTS5 检索与分拣工作流",
		"https://feeds.example.com/docs/rss",
		"RSS 官方插件已完成从官方目录审查导入",
	} {
		if !strings.Contains(inboxTexts, want) {
			t.Fatalf("Inbox view missing %q;\ntexts:\n%s", want, inboxTexts)
		}
	}
}
