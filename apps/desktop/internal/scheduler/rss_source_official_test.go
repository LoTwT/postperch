package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

func makeMockRSSResp(req *http.Request, status int, body []byte, headers map[string]string) *http.Response {
	h := make(http.Header)
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Request:    req,
	}
}

func encodeWithCharset(t *testing.T, enc encoding.Encoding, s string) []byte {
	t.Helper()
	out, _, err := transform.Bytes(enc.NewEncoder(), []byte(s))
	if err != nil {
		t.Fatalf("encodeWithCharset: %v", err)
	}
	return out
}

func installRealOfficialRSSSource(
	t *testing.T,
	transport http.RoundTripper,
	cfg map[string]any,
	instanceID string,
) (*testHarness, domain.PluginInstance) {
	t.Helper()
	h := newTestHarness(t, func(opts *ManagerOptions, _ *store.Options) {
		opts.CatalogRootDir = t.TempDir()
		opts.OfficialCatalog = official.OfficialCatalog()
		opts.BaseTransport = transport
	})
	inst := installOfficialRSSSourceOnHarness(t, h, cfg, instanceID, "")
	return h, inst
}

func installOfficialRSSSourceOnHarness(
	t *testing.T,
	h *testHarness,
	cfg map[string]any,
	instanceID string,
	restoreSourceKey string,
) domain.PluginInstance {
	t.Helper()
	ctx := context.Background()
	matPath, err := h.mgr.MaterializeOfficialPlugin("postperch.rss-source")
	if err != nil {
		t.Fatalf("MaterializeOfficialPlugin(postperch.rss-source): %v", err)
	}
	prev, err := h.mgr.PreviewArtifact(matPath, "")
	if err != nil {
		t.Fatalf("PreviewArtifact(rss-source.ts): %v", err)
	}
	inst, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
		InstanceID:             instanceID,
		DisplayName:            "Official RSS Source",
		ArtifactPath:           matPath,
		ExpectedArtifactSHA256: prev.ArtifactSHA256,
		ExpectedManifestHash:   prev.ManifestHash,
		Config:                 cfg,
		RestoreSourceKey:       restoreSourceKey,
		Enabled:                domain.Ptr(true),
	})
	if err != nil {
		t.Fatalf("InstallPlugin(postperch.rss-source): %v", err)
	}
	return inst
}

func buildRealOfficialRSSSandbox(
	t *testing.T,
	st *store.SQLiteStore,
	instanceID string,
	cfg map[string]any,
	transport http.RoundTripper,
	committer plugins.BatchCommitter,
	logSink func(plugins.LogEntry),
) *plugins.Sandbox {
	t.Helper()
	item, ok := official.OfficialCatalog().Get("postperch.rss-source")
	if !ok {
		t.Fatalf("official catalog missing postperch.rss-source")
	}
	approval, err := plugins.NewApprovalRecord(&item.Manifest, item.SourceBytes, cfg, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord(rss-source): %v", err)
	}
	if st != nil {
		if _, getErr := st.PluginInstanceGet(context.Background(), instanceID); domain.IsErrorCode(getErr, domain.ErrCodeNotFound) {
			manifestJSON, _ := json.Marshal(item.Manifest)
			approvalJSON, _ := json.Marshal(approval)
			cfgJSON, _ := json.Marshal(cfg)
			if _, createErr := st.PluginInstanceCreate(context.Background(), domain.PluginInstance{
				InstanceID:           instanceID,
				PluginID:             item.Manifest.ID,
				Kind:                 domain.PluginKindSource,
				DisplayName:          item.Manifest.Name,
				ArtifactPath:         "/test/" + item.Manifest.Entry,
				ApprovedSHA256:       approval.ArtifactHash,
				ApprovedManifestJSON: manifestJSON,
				ApprovalRecordJSON:   approvalJSON,
				ConfigJSON:           cfgJSON,
				Enabled:              true,
			}); createErr != nil {
				t.Fatalf("PluginInstanceCreate(%s): %v", instanceID, createErr)
			}
		}
	}
	sb, err := plugins.NewSandbox(plugins.SandboxOptions{
		InstanceID:     instanceID,
		Manifest:       &item.Manifest,
		Source:         item.SourceBytes,
		Approval:       approval,
		Config:         cfg,
		KVStore:        NewSQLiteKVStore(st),
		BatchCommitter: committer,
		EntityLookup:   NewSQLiteEntityLookupStore(st),
		BaseTransport:  transport,
		LogSink:        logSink,
	})
	if err != nil {
		t.Fatalf("NewSandbox(rss-source.ts): %v", err)
	}
	t.Cleanup(sb.Close)
	return sb
}

type rssCheckpointView struct {
	SchemaVersion       int      `json:"schema_version"`
	FeedHash            string   `json:"feed_hash"`
	ETag                *string  `json:"etag"`
	LastModified        *string  `json:"last_modified"`
	BaselineInitialized bool     `json:"baseline_initialized"`
	SuppressedKeys      []string `json:"suppressed_keys"`
	InitialScanCutoffMS *int64   `json:"initial_scan_cutoff_ms"`
	InitialScanEmitted  *int     `json:"initial_scan_emitted"`
	InitialPendingKeys  []string `json:"initial_pending_keys"`
}

func readRSSCheckpoint(t *testing.T, st *store.SQLiteStore, instanceID string) (rssCheckpointView, int64, bool) {
	t.Helper()
	cp, found, err := st.SourceCheckpointGet(context.Background(), instanceID)
	if err != nil {
		t.Fatalf("SourceCheckpointGet(%s): %v", instanceID, err)
	}
	if !found {
		return rssCheckpointView{}, 0, false
	}
	var view rssCheckpointView
	if err := json.Unmarshal(cp.CheckpointJSON, &view); err != nil {
		t.Fatalf("unmarshal rss checkpoint %q: %v", string(cp.CheckpointJSON), err)
	}
	return view, cp.Revision, true
}

func makeRSS2FeedXML(title string, itemsXML string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <channel>
    <title>` + title + `</title>
    <link>https://feeds.example.com/</link>
    <description>Test RSS 2.0 Feed</description>` + itemsXML + `
  </channel>
</rss>`
}

func makeAtom1FeedXML(title string, entriesXML string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>` + title + `</title>
  <id>urn:uuid:feed-atom-1</id>
  <updated>2026-12-17T12:00:00Z</updated>` + entriesXML + `
</feed>`
}

//  1. RSS 2.0 & Atom 1.0 (CDATA, named/numeric entities, Atom XHTML, relative URLs resolved against
//     final response URL, and HTML <script>/<style>/javascript: stripping).
func TestOfficialRSSSourceRSS2AndAtom1ParsingSanitizationAndRelativeLinks(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	pub1 := now.Add(-2 * time.Hour).Format(time.RFC1123Z)
	pub2 := now.Add(-1 * time.Hour).Format(time.RFC3339)

	t.Run("rss2_full_fields_cdata_entities_html_sanitization", func(t *testing.T) {
		rssXML := makeRSS2FeedXML("Engineering Blog", fmt.Sprintf(`
    <!-- Feed level comment -->
    <item>
      <guid isPermaLink="false">rss-guid-1</guid>
      <link>/posts/2026/hello.html?utm=1</link>
      <title>Go &amp; Rust &#8212; Release &#x1F680;</title>
      <description>Short fallback summary</description>
      <content:encoded><![CDATA[
        <!-- inline comment -->
        <h2>Overview</h2>
        <p>Hello <b>World</b> &amp; <a href="../docs/guide.html">Guide</a> and <a href="javascript:alert(1)">Unsafe</a></p>
        <script>window.pwned = true; alert("xss");</script>
        <style>body { display: none; }</style>
        <img src="https://tracker.example.com/pixel.png" alt="Architecture" />
        <ul><li>Alpha</li><li>Beta</li></ul>
      ]]></content:encoded>
      <pubDate>%s</pubDate>
      <dc:creator>Alice Chen</dc:creator>
      <category>Go</category>
      <category>go</category>
      <category>Desktop</category>
    </item>
    <item>
      <link>/posts/2026/dc-date.html</link>
      <title>Fallback Description Item</title>
      <description>&lt;p&gt;Entity &amp;amp; &lt;style&gt;.x{color:red}&lt;/style&gt;Text&lt;/p&gt;</description>
      <dc:date>%s</dc:date>
      <author>bob@example.com</author>
    </item>`, pub1, pub2))

		var gotAccept string
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotAccept = req.Header.Get("Accept")
			return makeMockRSSResp(req, 200, []byte(rssXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
				"ETag":         `"rss2-v1"`,
			}), nil
		})

		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://feeds.example.com/blog/rss.xml",
			"initial_lookback_hours": 168,
		}, "rss-parse-1")

		summary, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow(rss2): %v", err)
		}
		if summary.Committed != 2 {
			t.Fatalf("Committed = %d, want 2", summary.Committed)
		}
		if !strings.Contains(gotAccept, "application/rss+xml") || !strings.Contains(gotAccept, "application/atom+xml") {
			t.Fatalf("unexpected Accept header: %q", gotAccept)
		}

		ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
		if err != nil || len(ents.Entities) != 2 {
			t.Fatalf("EntityList: len=%d err=%v", len(ents.Entities), err)
		}
		for _, e := range ents.Entities {
			if !strings.HasPrefix(e.EntityKey, "rss:") || len(e.EntityKey) != 45 || len(e.EntityKey) > domain.MaxEntityKeyBytes {
				t.Fatalf("unexpected rss entity_key format/length: %q (len=%d)", e.EntityKey, len(e.EntityKey))
			}
		}

		byTitle := make(map[string]domain.EntityGetOutput, 2)
		for _, e := range ents.Entities {
			detail, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: e.ID})
			if err != nil {
				t.Fatalf("EntityGet(%s): %v", e.ID, err)
			}
			byTitle[detail.HeadMessage.Title] = detail
		}

		item1, ok := byTitle["Go & Rust — Release 🚀"]
		if !ok {
			t.Fatalf("expected decoded RSS item title, got keys: %v", byTitle)
		}
		if item1.HeadMessage.OriginalURL == nil || *item1.HeadMessage.OriginalURL != "https://feeds.example.com/posts/2026/hello.html?utm=1" {
			t.Fatalf("unexpected resolved RSS original_url: %v", item1.HeadMessage.OriginalURL)
		}
		content1 := item1.HeadMessage.Content
		if strings.Contains(content1, "pwned") || strings.Contains(content1, "display: none") || strings.Contains(content1, "javascript:") || strings.Contains(content1, "![") {
			t.Fatalf("sanitized RSS content leaked dangerous markup/tracker image: %q", content1)
		}
		if !strings.Contains(content1, "[Guide](https://feeds.example.com/docs/guide.html)") {
			t.Fatalf("expected resolved relative link in Markdown content, got: %q", content1)
		}
		if !strings.Contains(content1, "Unsafe") || !strings.Contains(content1, "- Alpha") || !strings.Contains(content1, "- Beta") {
			t.Fatalf("expected safe text & list items preserved, got: %q", content1)
		}
		if item1.HeadMessage.OccurredAt == nil || !strings.HasSuffix(*item1.HeadMessage.OccurredAt, ".000Z") {
			t.Fatalf("expected normalized UTC occurred_at, got: %v", item1.HeadMessage.OccurredAt)
		}
		var meta1 map[string]any
		if err := json.Unmarshal(item1.HeadMessage.Metadata, &meta1); err != nil {
			t.Fatalf("unmarshal meta1: %v", err)
		}
		if meta1["author"] != "Alice Chen" || meta1["feed_format"] != "rss2" {
			t.Fatalf("unexpected meta1: %+v", meta1)
		}
		cats, _ := meta1["categories"].([]any)
		if len(cats) != 2 || cats[0] != "Go" || cats[1] != "Desktop" {
			t.Fatalf("expected deduplicated categories [Go Desktop], got %v", meta1["categories"])
		}

		item2, ok := byTitle["Fallback Description Item"]
		if !ok {
			t.Fatalf("missing item2 in %v", byTitle)
		}
		if strings.Contains(item2.HeadMessage.Content, "color:red") || !strings.Contains(item2.HeadMessage.Content, "Entity &") {
			t.Fatalf("unexpected item2 sanitized description: %q", item2.HeadMessage.Content)
		}
		if item2.HeadMessage.OriginalURL == nil || *item2.HeadMessage.OriginalURL != "https://feeds.example.com/posts/2026/dc-date.html" {
			t.Fatalf("unexpected item2 original_url: %v", item2.HeadMessage.OriginalURL)
		}
	})

	t.Run("atom1_xhtml_alternate_links_and_relative_resolution_after_redirect", func(t *testing.T) {
		atomXML := makeAtom1FeedXML("Atom Dispatch", fmt.Sprintf(`
  <entry>
    <id>urn:uuid:atom-entry-1</id>
    <title type="html">Atom &amp;amp; &lt;b&gt;XHTML&lt;/b&gt; &#x2728;</title>
    <link rel="self" href="/ignored-self" />
    <link rel="enclosure" href="/ignored-audio.mp3" />
    <link rel="alternate" type="text/html" href="articles/atom-1.html" />
    <published>%s</published>
    <updated>%s</updated>
    <author><name>Carol</name></author>
    <category term="release" label="Release" />
    <summary>Brief summary</summary>
    <content type="xhtml">
      <div xmlns="http://www.w3.org/1999/xhtml">
        <p>Hello <em>XHTML</em> &amp; <a href="../spec/v1.html">Spec Link</a></p>
        <script>stealCookies()</script>
        <style>.evil { opacity: 0; }</style>
        <p><a href="javascript:evil()">Click</a></p>
      </div>
    </content>
  </entry>
  <entry>
    <id>urn:uuid:atom-entry-2</id>
    <title>Summary Only Entry</title>
    <link href="/top-level/note.html" />
    <updated>%s</updated>
    <summary type="text">Plain summary with literal 1 &lt; 2 &amp; 3 &gt; 2</summary>
  </entry>`, pub2, pub2, pub2))

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/old/feed" {
				return makeMockRSSResp(req, 301, nil, map[string]string{
					"Location": "https://feeds.example.com/v2/sub/atom.xml",
				}), nil
			}
			if req.URL.Path == "/v2/sub/atom.xml" {
				return makeMockRSSResp(req, 200, []byte(atomXML), map[string]string{
					"Content-Type": "application/atom+xml; charset=utf-8",
				}), nil
			}
			return makeMockRSSResp(req, 404, []byte("not found"), nil), nil
		})

		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://feeds.example.com/old/feed",
			"initial_lookback_hours": 168,
		}, "atom-parse-1")

		summary, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("SyncNow(atom1): %v", err)
		}
		if summary.Committed != 2 {
			t.Fatalf("Committed = %d, want 2", summary.Committed)
		}

		ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
		if err != nil || len(ents.Entities) != 2 {
			t.Fatalf("EntityList(atom1): len=%d err=%v", len(ents.Entities), err)
		}
		byKind := make(map[string]domain.EntityGetOutput)
		for _, e := range ents.Entities {
			detail, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: e.ID})
			if err != nil {
				t.Fatalf("EntityGet: %v", err)
			}
			byKind[detail.HeadMessage.Title] = detail
		}

		e1, ok := byKind["Atom & XHTML ✨"]
		if !ok {
			t.Fatalf("expected Atom entry 1 title, got: %v", byKind)
		}
		// Resolved against final redirected URL https://feeds.example.com/v2/sub/atom.xml
		if e1.HeadMessage.OriginalURL == nil || *e1.HeadMessage.OriginalURL != "https://feeds.example.com/v2/sub/articles/atom-1.html" {
			t.Fatalf("expected relative link resolved against final redirected URL, got: %v", e1.HeadMessage.OriginalURL)
		}
		if strings.Contains(e1.HeadMessage.Content, "stealCookies") || strings.Contains(e1.HeadMessage.Content, "opacity: 0") || strings.Contains(e1.HeadMessage.Content, "javascript:") {
			t.Fatalf("Atom XHTML leaked dangerous content: %q", e1.HeadMessage.Content)
		}
		if !strings.Contains(e1.HeadMessage.Content, "[Spec Link](https://feeds.example.com/v2/spec/v1.html)") {
			t.Fatalf("expected XHTML relative link resolved against final URL, got: %q", e1.HeadMessage.Content)
		}

		e2, ok := byKind["Summary Only Entry"]
		if !ok {
			t.Fatalf("missing Atom entry 2 in %v", byKind)
		}
		if e2.HeadMessage.OriginalURL == nil || *e2.HeadMessage.OriginalURL != "https://feeds.example.com/top-level/note.html" {
			t.Fatalf("unexpected entry 2 original_url: %v", e2.HeadMessage.OriginalURL)
		}
		if e2.HeadMessage.Content != "Plain summary with literal 1 < 2 & 3 > 2" {
			t.Fatalf("unexpected plain summary content: %q", e2.HeadMessage.Content)
		}
	})
}

// 2. Non-UTF-8 encoding transcoding via host.text.decode (UTF-8 BOM, GBK, GB18030, Shift_JIS, ISO-8859-1).
func TestOfficialRSSSourceMultibyteEncodingsTranscoding(t *testing.T) {
	ctx := context.Background()
	nowRFC3339 := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	cases := []struct {
		name        string
		contentType string
		rawBody     []byte
		wantTitle   string
		wantContent string
	}{
		{
			name:        "utf8_with_bom",
			contentType: "application/rss+xml",
			rawBody: append([]byte{0xEF, 0xBB, 0xBF}, []byte(makeRSS2FeedXML("UTF8 Feed", fmt.Sprintf(`
				<item><guid>u1</guid><title>中文 UTF-8 标题 🚀</title><description>带 BOM 的内容</description><dc:date>%s</dc:date></item>`, nowRFC3339)))...),
			wantTitle:   "中文 UTF-8 标题 🚀",
			wantContent: "带 BOM 的内容",
		},
		{
			name:        "gbk_from_http_header",
			contentType: "application/rss+xml; charset=GBK",
			rawBody: encodeWithCharset(t, simplifiedchinese.GBK, fmt.Sprintf(`<?xml version="1.0" encoding="GBK"?>
				<rss version="2.0"><channel><title>中文站点</title><item><guid>g1</guid><title>简体中文 GBK 订阅标题</title><description>通过宿主转码安全解析正文</description><pubDate>%s</pubDate></item></channel></rss>`, time.Now().UTC().Format(time.RFC1123Z))),
			wantTitle:   "简体中文 GBK 订阅标题",
			wantContent: "通过宿主转码安全解析正文",
		},
		{
			name:        "gb18030_from_xml_prolog",
			contentType: "application/xml",
			rawBody: encodeWithCharset(t, simplifiedchinese.GB18030, fmt.Sprintf(`<?xml version="1.0" encoding="GB18030"?>
				<rss version="2.0"><channel><title>国标站点</title><item><guid>g2</guid><title>GB18030 扩展汉字测试</title><description>无 HTTP charset 时按 XML 声明转码</description><pubDate>%s</pubDate></item></channel></rss>`, time.Now().UTC().Format(time.RFC1123Z))),
			wantTitle:   "GB18030 扩展汉字测试",
			wantContent: "无 HTTP charset 时按 XML 声明转码",
		},
		{
			name:        "shift_jis_from_xml_prolog",
			contentType: "text/xml",
			rawBody: encodeWithCharset(t, japanese.ShiftJIS, fmt.Sprintf(`<?xml version="1.0" encoding="Shift_JIS"?>
				<rss version="2.0"><channel><title>日本語フィード</title><item><guid>sj1</guid><title>日本語ニュース記事</title><description>シフトJIS本文のテスト</description><pubDate>%s</pubDate></item></channel></rss>`, time.Now().UTC().Format(time.RFC1123Z))),
			wantTitle:   "日本語ニュース記事",
			wantContent: "シフトJIS本文のテスト",
		},
		{
			name:        "iso_8859_1_from_http_header",
			contentType: "application/rss+xml; charset=ISO-8859-1",
			rawBody: encodeWithCharset(t, charmap.ISO8859_1, fmt.Sprintf(`<?xml version="1.0" encoding="ISO-8859-1"?>
				<rss version="2.0"><channel><title>Journal</title><item><guid>l1</guid><title>Café résumé naïve</title><description>Überstraße &amp; façade</description><pubDate>%s</pubDate></item></channel></rss>`, time.Now().UTC().Format(time.RFC1123Z))),
			wantTitle:   "Café résumé naïve",
			wantContent: "Überstraße & façade",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return makeMockRSSResp(req, 200, tc.rawBody, map[string]string{
					"Content-Type": tc.contentType,
				}), nil
			})
			h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
				"feed_url":               fmt.Sprintf("https://enc%d.example.com/feed.xml", i),
				"initial_lookback_hours": 168,
			}, fmt.Sprintf("rss-enc-%d", i))

			summary, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err != nil {
				t.Fatalf("SyncNow(%s): %v", tc.name, err)
			}
			if summary.Committed != 1 {
				t.Fatalf("Committed = %d, want 1", summary.Committed)
			}
			ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
			if err != nil || len(ents.Entities) != 1 {
				t.Fatalf("EntityList(%s): len=%d err=%v", tc.name, len(ents.Entities), err)
			}
			detail, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
			if err != nil {
				t.Fatalf("EntityGet: %v", err)
			}
			if detail.HeadMessage.Title != tc.wantTitle {
				t.Fatalf("Title = %q, want %q", detail.HeadMessage.Title, tc.wantTitle)
			}
			if detail.HeadMessage.Content != tc.wantContent {
				t.Fatalf("Content = %q, want %q", detail.HeadMessage.Content, tc.wantContent)
			}
		})
	}
}

// 3. Malformed XML, unclosed CDATA, DTD entity rejection (never advances checkpoint), and >500 items truncation diagnostics.
func TestOfficialRSSSourceMalformedXMLSecurityRejectionAndTruncationDiagnostics(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	t.Run("malformed_unclosed_cdata_and_dtd_never_advance_checkpoint", func(t *testing.T) {
		var (
			mu   sync.Mutex
			body = makeRSS2FeedXML("Healthy", fmt.Sprintf(`<item><guid>ok-1</guid><title>OK</title><description>Good</description><dc:date>%s</dc:date></item>`, nowStr))
			etag = `"etag-healthy-1"`
		)
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			b := body
			e := etag
			mu.Unlock()
			return makeMockRSSResp(req, 200, []byte(b), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
				"ETag":         e,
			}), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://safety.example.com/feed.xml",
			"initial_lookback_hours": 168,
		}, "rss-safety-1")

		if s1, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil || s1.Committed != 1 {
			t.Fatalf("initial healthy sync failed: s=%+v err=%v", s1, err)
		}
		cpBefore, revBefore, found := readRSSCheckpoint(t, h.store, inst.InstanceID)
		if !found || revBefore != 1 || cpBefore.ETag == nil || *cpBefore.ETag != `"etag-healthy-1"` {
			t.Fatalf("unexpected healthy checkpoint: cp=%+v rev=%d found=%v", cpBefore, revBefore, found)
		}

		badPayloads := []struct {
			name    string
			xml     string
			wantSub string
		}{
			{
				name:    "mismatched_tag",
				xml:     `<rss version="2.0"><channel><title>Bad</title><item><title>Oops</channel></rss>`,
				wantSub: "标签不匹配",
			},
			{
				name:    "unclosed_cdata",
				xml:     `<rss version="2.0"><channel><title>Bad</title><item><description><![CDATA[never closed</description></item></channel></rss>`,
				wantSub: "CDATA",
			},
			{
				name:    "dtd_entity_expansion",
				xml:     `<?xml version="1.0"?><!DOCTYPE lolz [<!ENTITY lol "lol">]><rss version="2.0"><channel><title>&lol;</title></channel></rss>`,
				wantSub: "DTD",
			},
		}

		for idx, bp := range badPayloads {
			mu.Lock()
			body = bp.xml
			etag = fmt.Sprintf(`"etag-bad-%d"`, idx)
			mu.Unlock()

			_, err := h.mgr.SyncNow(ctx, inst.InstanceID)
			if err == nil {
				t.Fatalf("%s: expected sync error, got nil", bp.name)
			}
			if !strings.Contains(err.Error(), bp.wantSub) {
				t.Fatalf("%s: error %q missing %q", bp.name, err.Error(), bp.wantSub)
			}
			cpAfter, revAfter, _ := readRSSCheckpoint(t, h.store, inst.InstanceID)
			if revAfter != revBefore || cpAfter.ETag == nil || *cpAfter.ETag != `"etag-healthy-1"` {
				t.Fatalf("%s: malformed XML must NEVER advance checkpoint: rev %d->%d cp=%+v", bp.name, revBefore, revAfter, cpAfter)
			}
		}
	})

	t.Run("over_500_items_explicit_truncation_diagnostics", func(t *testing.T) {
		var itemsBuf strings.Builder
		baseTime := time.Now().UTC().Truncate(time.Second)
		for i := 1; i <= 525; i++ {
			ts := baseTime.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
			fmt.Fprintf(&itemsBuf, `<item><guid>big-%04d</guid><title>Item %d</title><description>Body %d</description><dc:date>%s</dc:date></item>`, i, i, i, ts)
		}
		bigXML := makeRSS2FeedXML("Large Feed", itemsBuf.String())

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(bigXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
			}), nil
		})

		h := newTestHarness(t, nil)
		var (
			logMu sync.Mutex
			logs  []plugins.LogEntry
		)
		sb := buildRealOfficialRSSSandbox(t, h.store, "rss-trunc-1", map[string]any{
			"feed_url":               "https://large.example.com/feed.xml",
			"max_initial_items":      20,
			"initial_lookback_hours": 0,
		}, transport, NewSQLiteBatchCommitter(h.store), func(e plugins.LogEntry) {
			logMu.Lock()
			logs = append(logs, e)
			logMu.Unlock()
		})

		res, err := callOfficialSyncDirect(t, h.store, sb, "rss-trunc-1")
		if err != nil {
			t.Fatalf("SyncNow(>500 items): %v", err)
		}
		if int(extractNumber(res["committed"])) != 20 {
			t.Fatalf("committed = %v, want 20", res["committed"])
		}
		if res["truncated"] != true || int(extractNumber(res["total_items"])) != 525 || int(extractNumber(res["processed_items"])) != 500 || int(extractNumber(res["truncated_items"])) != 25 {
			t.Fatalf("expected explicit truncation diagnostics in sync result, got: %+v", res)
		}

		logMu.Lock()
		var sawWarn bool
		for _, l := range logs {
			if l.Level == "warn" && strings.Contains(l.Message, "525") && strings.Contains(l.Message, "truncated 25") {
				sawWarn = true
				break
			}
		}
		logMu.Unlock()
		if !sawWarn {
			t.Fatalf("expected explicit warn log recording truncation count (25 of 525), logs=%+v", logs)
		}
	})
}

// 4. Same-host http->https redirect succeeds, cross-host redirect blocked with actionable error, private/loopback SSRF blocked.
func TestOfficialRSSSourceRedirectBoundariesAndSSRFProtection(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	t.Run("same_host_http_to_https_redirect_succeeds", func(t *testing.T) {
		var hops []string
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			hops = append(hops, req.URL.String())
			if req.URL.Scheme == "http" && req.URL.Host == "example.com" && req.URL.Path == "/feed" {
				return makeMockRSSResp(req, 301, nil, map[string]string{
					"Location": "https://example.com/atom.xml",
				}), nil
			}
			if req.URL.Scheme == "https" && req.URL.Host == "example.com" && req.URL.Path == "/atom.xml" {
				xml := makeAtom1FeedXML("Same Host Redirected", fmt.Sprintf(`<entry><id>r1</id><title>Redirected OK</title><link href="/posts/r1"/><updated>%s</updated><summary>Body</summary></entry>`, nowStr))
				return makeMockRSSResp(req, 200, []byte(xml), map[string]string{
					"Content-Type": "application/atom+xml; charset=utf-8",
				}), nil
			}
			return makeMockRSSResp(req, 404, nil, nil), nil
		})

		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "http://example.com/feed",
			"initial_lookback_hours": 168,
		}, "rss-redir-same")

		summary, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("same-host http->https redirect should succeed: %v", err)
		}
		if summary.Committed != 1 || len(hops) != 2 {
			t.Fatalf("expected 1 committed & 2 hops, got summary=%+v hops=%v", summary, hops)
		}
		ents, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
		detail, _ := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
		if detail.HeadMessage.OriginalURL == nil || *detail.HeadMessage.OriginalURL != "https://example.com/posts/r1" {
			t.Fatalf("expected relative link resolved to https final URL, got %v", detail.HeadMessage.OriginalURL)
		}
	})

	t.Run("cross_host_redirect_denied_with_actionable_error", func(t *testing.T) {
		var wwwHits int
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "www.example.com" {
				wwwHits++
				return makeMockRSSResp(req, 200, []byte(makeRSS2FeedXML("Should Not Reach", "")), nil), nil
			}
			return makeMockRSSResp(req, 301, nil, map[string]string{
				"Location": "https://www.example.com/feed.xml",
			}), nil
		})

		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://example.com/feed.xml",
			"initial_lookback_hours": 168,
		}, "rss-redir-cross")

		_, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err == nil {
			t.Fatalf("cross-host redirect example.com -> www.example.com must fail")
		}
		if wwwHits != 0 {
			t.Fatalf("denied cross-host target www.example.com must receive 0 requests, got %d", wwwHits)
		}
		errStr := err.Error()
		if !strings.Contains(errStr, "domain_denied") || !strings.Contains(errStr, "www.example.com") || !strings.Contains(errStr, "feed_url") {
			t.Fatalf("expected actionable cross-host redirect error naming domain_denied, www.example.com, and feed_url; got: %q", errStr)
		}
	})

	t.Run("loopback_and_private_ip_ssrf_blocked", func(t *testing.T) {
		// 1. Loopback config rejected at install/approval (allow_loopback_config == false).
		h := newTestHarness(t, func(opts *ManagerOptions, _ *store.Options) {
			opts.CatalogRootDir = t.TempDir()
			opts.OfficialCatalog = official.OfficialCatalog()
		})
		matPath, err := h.mgr.MaterializeOfficialPlugin("postperch.rss-source")
		if err != nil {
			t.Fatalf("MaterializeOfficialPlugin: %v", err)
		}
		prev, err := h.mgr.PreviewArtifact(matPath, "")
		if err != nil {
			t.Fatalf("PreviewArtifact: %v", err)
		}
		for _, badURL := range []string{"http://127.0.0.1:8080/feed.xml", "http://localhost:8080/feed.xml"} {
			if _, err := h.mgr.InstallPlugin(ctx, InstallPluginInput{
				DisplayName:            "Bad Loopback RSS",
				ArtifactPath:           matPath,
				ExpectedArtifactSHA256: prev.ArtifactSHA256,
				ExpectedManifestHash:   prev.ManifestHash,
				Config:                 map[string]any{"feed_url": badURL},
				Enabled:                domain.Ptr(false),
			}); err == nil {
				t.Fatalf("expected loopback feed_url %q to be rejected at install/approval", badURL)
			}
		}

		// 2. Private / metadata IP blocked by real NetworkGuard SSRF dialer (no custom BaseTransport).
		hReal := newTestHarness(t, func(opts *ManagerOptions, _ *store.Options) {
			opts.CatalogRootDir = t.TempDir()
			opts.OfficialCatalog = official.OfficialCatalog()
		})
		instPriv := installOfficialRSSSourceOnHarness(t, hReal, map[string]any{
			"feed_url": "http://169.254.169.254/latest/meta-data",
		}, "rss-ssrf-meta", "")
		_, err = hReal.mgr.SyncNow(ctx, instPriv.InstanceID)
		if err == nil {
			t.Fatalf("expected metadata IP 169.254.169.254 to be blocked by SSRF guard")
		}
		if !strings.Contains(err.Error(), "ssrf_blocked") && !strings.Contains(err.Error(), "SSRF") {
			t.Fatalf("expected SSRF error, got: %v", err)
		}
	})
}

//  5. 200-item static feed initial 20 -> next round HTTP 200 zero backfill
//     (covering out-of-order dates, undated items, identical timestamps, duplicate GUIDs, and lookback window).
func TestOfficialRSSSourceInitialTruncationBaselineZeroBackfill(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("200_out_of_order_dates_zero_backfill_then_1_new", func(t *testing.T) {
		var itemsBuf strings.Builder
		// Interleave odd/even so dates are strictly out of order in the XML.
		for i := 1; i <= 200; i++ {
			var rank int
			if i%2 == 0 {
				rank = i / 2
			} else {
				rank = 100 + (i+1)/2
			}
			ts := now.Add(-time.Duration(rank) * time.Minute).Format(time.RFC3339)
			fmt.Fprintf(&itemsBuf, `<item><guid>oo-%03d</guid><title>Rank %03d</title><description>Body %d</description><dc:date>%s</dc:date></item>`, rank, rank, rank, ts)
		}
		baseXML := makeRSS2FeedXML("OutOfOrder 200", itemsBuf.String())
		extraItem := fmt.Sprintf(`<item><guid>oo-000-new</guid><title>Brand New 201</title><description>New post</description><dc:date>%s</dc:date></item>`, now.Format(time.RFC3339))
		xmlWithNew := makeRSS2FeedXML("OutOfOrder 200", extraItem+itemsBuf.String())

		var (
			mu    sync.Mutex
			round = 1
		)
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			r := round
			mu.Unlock()
			payload := baseXML
			if r >= 3 {
				payload = xmlWithNew
			}
			// Always return HTTP 200 (no 304) to prove suppressed_keys blocks backfill!
			return makeMockRSSResp(req, 200, []byte(payload), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
				"ETag":         fmt.Sprintf(`"v%d"`, r),
			}), nil
		})

		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://static200.example.com/rss.xml",
			"max_initial_items":      20,
			"initial_lookback_hours": 168,
		}, "rss-200-oo")

		// Round 1: exact 20 newest items imported, 180 suppressed.
		s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 1: %v", err)
		}
		if s1.Committed != 20 {
			t.Fatalf("Round 1 Committed = %d, want 20", s1.Committed)
		}
		cp1, _, found := readRSSCheckpoint(t, h.store, inst.InstanceID)
		if !found || !cp1.BaselineInitialized || len(cp1.SuppressedKeys) != 180 {
			t.Fatalf("Round 1 checkpoint expected baseline=true & 180 suppressed_keys, got baseline=%v len=%d", cp1.BaselineInitialized, len(cp1.SuppressedKeys))
		}
		// Verify the newest 20 (Rank 001..020) were selected, not just first 20 in XML order.
		ents1, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID, Limit: domain.Ptr(100)})
		if len(ents1.Entities) != 20 {
			t.Fatalf("expected 20 entities, got %d", len(ents1.Entities))
		}
		for _, e := range ents1.Entities {
			if e.HeadTitle > "Rank 020" {
				t.Fatalf("out-of-order initial scan imported older item %q outside newest 20", e.HeadTitle)
			}
		}

		// Round 2: HTTP 200 with exact same 200 items -> ZERO backfill, ZERO duplicates!
		mu.Lock()
		round = 2
		mu.Unlock()
		s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 2: %v", err)
		}
		if s2.Committed != 0 || s2.ObservedUpdated != 0 {
			t.Fatalf("Round 2 HTTP 200 must have ZERO backfill/duplicates, got %+v", s2)
		}
		ents2, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID, Limit: domain.Ptr(100)})
		if len(ents2.Entities) != 20 {
			t.Fatalf("after Round 2 expected 20 entities, got %d", len(ents2.Entities))
		}

		// Round 3: 1 brand-new item added -> exact 1 committed, total 21!
		mu.Lock()
		round = 3
		mu.Unlock()
		s3, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("Round 3: %v", err)
		}
		if s3.Committed != 1 {
			t.Fatalf("Round 3 expected 1 new item committed, got %+v", s3)
		}
		ents3, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID, Limit: domain.Ptr(100)})
		if len(ents3.Entities) != 21 {
			t.Fatalf("after Round 3 expected 21 entities, got %d", len(ents3.Entities))
		}
	})

	t.Run("200_undated_items_zero_backfill", func(t *testing.T) {
		var itemsBuf strings.Builder
		for i := 1; i <= 200; i++ {
			fmt.Fprintf(&itemsBuf, `<item><guid>nd-%03d</guid><title>NoDate %03d</title><description>Body %d</description></item>`, i, i, i)
		}
		xml := makeRSS2FeedXML("Undated 200", itemsBuf.String())
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(xml), map[string]string{"Content-Type": "application/rss+xml"}), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://nodate.example.com/rss.xml",
			"max_initial_items":      20,
			"initial_lookback_hours": 168,
		}, "rss-200-nodate")

		s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s1.Committed != 20 {
			t.Fatalf("Round 1 undated: s=%+v err=%v", s1, err)
		}
		s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s2.Committed != 0 || s2.ObservedUpdated != 0 {
			t.Fatalf("Round 2 undated HTTP 200 must have 0 backfill: s=%+v err=%v", s2, err)
		}
	})

	t.Run("200_identical_timestamps_and_duplicate_guids_zero_backfill", func(t *testing.T) {
		sameTS := now.Add(-1 * time.Hour).Format(time.RFC3339)
		var itemsBuf strings.Builder
		for i := 1; i <= 200; i++ {
			fmt.Fprintf(&itemsBuf, `<item><guid>same-%03d</guid><title>SameTS %03d</title><description>Body %d</description><dc:date>%s</dc:date></item>`, i, i, i, sameTS)
			if i <= 10 {
				// Inject intra-feed duplicate GUID entries!
				fmt.Fprintf(&itemsBuf, `<item><guid>same-%03d</guid><title>Duplicate %03d</title><description>Dup</description><dc:date>%s</dc:date></item>`, i, i, sameTS)
			}
		}
		xml := makeRSS2FeedXML("SameTS & DupGUID", itemsBuf.String())
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(xml), map[string]string{"Content-Type": "application/rss+xml"}), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://samets.example.com/rss.xml",
			"max_initial_items":      20,
			"initial_lookback_hours": 168,
		}, "rss-200-samets")

		s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s1.Committed != 20 {
			t.Fatalf("Round 1 same-ts/dup-guid: s=%+v err=%v", s1, err)
		}
		s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s2.Committed != 0 || s2.ObservedUpdated != 0 {
			t.Fatalf("Round 2 same-ts/dup-guid HTTP 200 must have 0 backfill: s=%+v err=%v", s2, err)
		}
	})

	t.Run("initial_lookback_hours_suppresses_old_items_zero_backfill", func(t *testing.T) {
		var itemsBuf strings.Builder
		for i := 1; i <= 10; i++ {
			ts := now.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339)
			fmt.Fprintf(&itemsBuf, `<item><guid>recent-%d</guid><title>Recent %d</title><description>New</description><dc:date>%s</dc:date></item>`, i, i, ts)
		}
		for i := 1; i <= 30; i++ {
			ts := now.Add(-time.Duration(48+i) * time.Hour).Format(time.RFC3339)
			fmt.Fprintf(&itemsBuf, `<item><guid>old-%d</guid><title>Old %d</title><description>Old</description><dc:date>%s</dc:date></item>`, i, i, ts)
		}
		xml := makeRSS2FeedXML("Lookback Feed", itemsBuf.String())
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(xml), map[string]string{"Content-Type": "application/rss+xml"}), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://lookback.example.com/rss.xml",
			"max_initial_items":      50,
			"initial_lookback_hours": 24,
		}, "rss-lookback")

		s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s1.Committed != 10 {
			t.Fatalf("Round 1 lookback expected 10 committed, got s=%+v err=%v", s1, err)
		}
		s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s2.Committed != 0 {
			t.Fatalf("Round 2 lookback HTTP 200 expected 0 backfill, got s=%+v err=%v", s2, err)
		}
	})
}

//  6. 100 items split into 2 batches (50 emits each); Batch 2 fails -> Batch 1 MUST NOT publish ETag;
//     recovery re-runs and fills remaining 50 with zero duplicates; final batch atomically publishes ETag;
//     subsequent 304 produces zero writes.
func TestOfficialRSSSourceMultiBatchAtomicFinalETagAnd304(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	var itemsBuf strings.Builder
	for i := 1; i <= 100; i++ {
		ts := now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
		fmt.Fprintf(&itemsBuf, `<item><guid>mb-%03d</guid><title>Batch Item %03d</title><description>Payload %d</description><dc:date>%s</dc:date></item>`, i, i, i, ts)
	}
	xml100 := makeRSS2FeedXML("MultiBatch 100", itemsBuf.String())
	const (
		feedETag    = `"etag-mb-100"`
		feedLastMod = "Wed, 17 Dec 2026 10:00:00 GMT"
	)

	var (
		reqMu     sync.Mutex
		ifNoneLog []string
		ifModLog  []string
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		inm := req.Header.Get("If-None-Match")
		ims := req.Header.Get("If-Modified-Since")
		reqMu.Lock()
		ifNoneLog = append(ifNoneLog, inm)
		ifModLog = append(ifModLog, ims)
		reqMu.Unlock()

		if inm == feedETag {
			return makeMockRSSResp(req, 304, nil, map[string]string{
				"ETag":          feedETag,
				"Last-Modified": feedLastMod,
			}), nil
		}
		return makeMockRSSResp(req, 200, []byte(xml100), map[string]string{
			"Content-Type":  "application/rss+xml; charset=utf-8",
			"ETag":          feedETag,
			"Last-Modified": feedLastMod,
		}), nil
	})

	h := newTestHarness(t, nil)
	obs := &observingFaultCommitter{
		inner: NewSQLiteBatchCommitter(h.store),
		beforeReq: func(callIndex int, req plugins.BatchCommitRequest) error {
			if callIndex == 2 {
				return errors.New("injected batch-2 persistence failure")
			}
			return nil
		},
	}

	const instID = "rss-multibatch-1"
	sb := buildRealOfficialRSSSandbox(t, h.store, instID, map[string]any{
		"feed_url":               "https://batch.example.com/rss.xml",
		"max_initial_items":      100,
		"initial_lookback_hours": 0,
	}, transport, obs, nil)

	// Round 1: Batch 1 (50 emits) commits, Batch 2 (50 emits) fails!
	_, err := callOfficialSyncDirect(t, h.store, sb, instID)
	if err == nil || !strings.Contains(err.Error(), "injected batch-2 persistence failure") {
		t.Fatalf("Round 1 expected injected batch-2 failure, got: %v", err)
	}

	callsAfterR1 := obs.snapshot()
	if len(callsAfterR1) != 2 || callsAfterR1[0].MsgCount != 50 || callsAfterR1[1].MsgCount != 50 {
		t.Fatalf("expected 2 commitBatch calls of 50 entries each, got: %+v", callsAfterR1)
	}

	// Verify Batch 1 did NOT prematurely write ETag, Last-Modified, or baseline_initialized=true!
	cpAfterFail, revAfterFail, found := readRSSCheckpoint(t, h.store, instID)
	if !found || revAfterFail != 1 {
		t.Fatalf("expected revision=1 after batch 1 succeeded, got found=%v rev=%d", found, revAfterFail)
	}
	if cpAfterFail.ETag != nil || cpAfterFail.LastModified != nil || cpAfterFail.BaselineInitialized {
		t.Fatalf("non-final batch MUST NOT publish ETag/Last-Modified/baseline_initialized=true, got: %+v", cpAfterFail)
	}
	entsAfterFail, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: domain.Ptr(instID), Limit: domain.Ptr(100)})
	if len(entsAfterFail.Entities) != 50 {
		t.Fatalf("expected 50 entities persisted after Batch 1, got %d", len(entsAfterFail.Entities))
	}

	// Round 2: Recover (clear fault injection) -> must NOT send If-None-Match, fills remaining 50 with 0 duplicates,
	// and atomically publishes ETag + Last-Modified + baseline_initialized=true!
	obs.mu.Lock()
	obs.beforeReq = nil
	obs.mu.Unlock()

	res2, err := callOfficialSyncDirect(t, h.store, sb, instID)
	if err != nil {
		t.Fatalf("Round 2 recovery failed: %v", err)
	}
	if int(extractNumber(res2["committed"])) != 50 || int(extractNumber(res2["deduplicated"])) != 0 {
		t.Fatalf("Round 2 recovery expected committed=50 deduplicated=0, got: %+v", res2)
	}

	entsAfterR2, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: domain.Ptr(instID), Limit: domain.Ptr(100)})
	if len(entsAfterR2.Entities) != 100 {
		t.Fatalf("expected exact 100 entities after recovery, got %d", len(entsAfterR2.Entities))
	}

	cpAfterR2, revAfterR2, found := readRSSCheckpoint(t, h.store, instID)
	if !found || revAfterR2 != 2 || !cpAfterR2.BaselineInitialized ||
		cpAfterR2.ETag == nil || *cpAfterR2.ETag != feedETag ||
		cpAfterR2.LastModified == nil || *cpAfterR2.LastModified != feedLastMod {
		t.Fatalf("final batch must atomically publish ETag/Last-Modified/baseline_initialized=true, got cp=%+v rev=%d", cpAfterR2, revAfterR2)
	}

	// Round 3: Sends If-None-Match + If-Modified-Since -> receives 304 -> zero commitBatch writes, zero watermark bump!
	wmBefore304, _ := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	callsBefore304 := len(obs.snapshot())

	res3, err := callOfficialSyncDirect(t, h.store, sb, instID)
	if err != nil {
		t.Fatalf("Round 3 (304) failed: %v", err)
	}
	if res3["not_modified"] != true || int(extractNumber(res3["committed"])) != 0 {
		t.Fatalf("Round 3 expected not_modified=true committed=0, got: %+v", res3)
	}
	if len(obs.snapshot()) != callsBefore304 {
		t.Fatalf("HTTP 304 must invoke 0 commitBatch writes, got %d -> %d", callsBefore304, len(obs.snapshot()))
	}
	wmAfter304, _ := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if wmAfter304 != wmBefore304 {
		t.Fatalf("HTTP 304 must not bump inbox watermark: %d -> %d", wmBefore304, wmAfter304)
	}

	reqMu.Lock()
	defer reqMu.Unlock()
	if len(ifNoneLog) != 3 || ifNoneLog[0] != "" || ifNoneLog[1] != "" || ifNoneLog[2] != feedETag {
		t.Fatalf("unexpected If-None-Match sequence across 3 rounds: %v", ifNoneLog)
	}
	if len(ifModLog) != 3 || ifModLog[2] != feedLastMod {
		t.Fatalf("unexpected If-Modified-Since sequence across 3 rounds: %v", ifModLog)
	}

	// Verify 1.5 MiB serialized batch byte cap splitting with large items containing Go-escaped chars (<, >, &).
	t.Run("byte_cap_1_5_mib_splitting", func(t *testing.T) {
		// 48 items (~9 KiB raw each, rich in literal '&', '<', '>' that expand 6x under Go json.Marshal to ~38 KiB/item,
		// totaling > 1.8 MiB serialized while keeping raw XML parsing fast under -race).
		heavyChunk := "PostPerch desktop RSS article paragraph content 中文正文内容与性能测试。" +
			strings.Repeat("&&& < > ", 1100)
		var bigBuf strings.Builder
		for i := 1; i <= 48; i++ {
			ts := now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
			fmt.Fprintf(&bigBuf, `<item><guid>cap-%03d</guid><title>Cap %03d</title><description><![CDATA[%s]]></description><dc:date>%s</dc:date></item>`, i, i, heavyChunk, ts)
		}
		xmlBig := makeRSS2FeedXML("ByteCap Feed", bigBuf.String())
		bigTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(xmlBig), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
				"ETag":         `"etag-cap-48"`,
			}), nil
		})
		hCap := newTestHarness(t, nil)
		obsCap := &observingFaultCommitter{inner: NewSQLiteBatchCommitter(hCap.store)}
		sbCap := buildRealOfficialRSSSandbox(t, hCap.store, "rss-bytecap-1", map[string]any{
			"feed_url":               "https://bytecap.example.com/rss.xml",
			"max_initial_items":      48,
			"initial_lookback_hours": 0,
		}, bigTransport, obsCap, nil)

		resCap, err := callOfficialSyncDirect(t, hCap.store, sbCap, "rss-bytecap-1")
		if err != nil {
			t.Fatalf("byte-cap sync failed: %v", err)
		}
		if int(extractNumber(resCap["committed"])) != 48 {
			t.Fatalf("expected 48 committed across byte-split batches, got %+v", resCap)
		}
		calls := obsCap.snapshot()
		if len(calls) < 2 {
			t.Fatalf("expected >= 2 batches split by 1.5 MiB serialized cap (for 48 items < 50 emit cap), got %d calls", len(calls))
		}
		totalSerialized := 0
		for _, c := range calls {
			totalSerialized += c.MessagesJSONSz
			if c.MessagesJSONSz > domain.MaxBatchSerializedBytes {
				t.Fatalf("batch %d exceeded 1.5 MiB limit: %d > %d", c.CallIndex, c.MessagesJSONSz, domain.MaxBatchSerializedBytes)
			}
		}
		if totalSerialized <= domain.MaxBatchSerializedBytes {
			t.Fatalf("expected total serialized payload > 1.5 MiB to prove byte-cap splitting, got %d <= %d", totalSerialized, domain.MaxBatchSerializedBytes)
		}
	})
}

//  7. Changing feed_url resets ETag/Last-Modified/suppressed baseline cleanly and avoids entity_key collision
//     even when Feed A and Feed B share identical GUIDs and identical ETags.
func TestOfficialRSSSourceFeedURLChangeResetsValidatorsAndNamespacesEntities(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	feedAXML := makeRSS2FeedXML("Feed A", fmt.Sprintf(`
		<item><guid>shared-guid-1</guid><title>Feed A Post 1</title><description>From A</description><dc:date>%s</dc:date></item>
		<item><guid>shared-guid-2</guid><title>Feed A Post 2</title><description>From A</description><dc:date>%s</dc:date></item>`, nowStr, nowStr))
	feedBXML := makeRSS2FeedXML("Feed B", fmt.Sprintf(`
		<item><guid>shared-guid-1</guid><title>Feed B Post 1</title><description>From B</description><dc:date>%s</dc:date></item>
		<item><guid>shared-guid-2</guid><title>Feed B Post 2</title><description>From B</description><dc:date>%s</dc:date></item>`, nowStr, nowStr))

	const sharedETag = `"identical-etag-999"`
	var (
		mu             sync.Mutex
		feedBIfNoneHit []string
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "feed-a.example.com":
			if req.Header.Get("If-None-Match") == sharedETag {
				return makeMockRSSResp(req, 304, nil, map[string]string{"ETag": sharedETag}), nil
			}
			return makeMockRSSResp(req, 200, []byte(feedAXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
				"ETag":         sharedETag,
			}), nil
		case "feed-b.example.com":
			inm := req.Header.Get("If-None-Match")
			mu.Lock()
			feedBIfNoneHit = append(feedBIfNoneHit, inm)
			mu.Unlock()
			if inm == sharedETag {
				return makeMockRSSResp(req, 304, nil, map[string]string{"ETag": sharedETag}), nil
			}
			return makeMockRSSResp(req, 200, []byte(feedBXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
				"ETag":         sharedETag,
			}), nil
		default:
			return makeMockRSSResp(req, 404, nil, nil), nil
		}
	})

	h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
		"feed_url":               "https://feed-a.example.com/rss.xml",
		"initial_lookback_hours": 168,
	}, "rss-switch-url")

	// Round 1: Sync Feed A -> 2 entities created, checkpoint has hashA + sharedETag.
	s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || s1.Committed != 2 {
		t.Fatalf("Feed A sync failed: s=%+v err=%v", s1, err)
	}
	cpA, _, found := readRSSCheckpoint(t, h.store, inst.InstanceID)
	if !found || cpA.ETag == nil || *cpA.ETag != sharedETag {
		t.Fatalf("unexpected Feed A checkpoint: %+v", cpA)
	}

	// Reconfigure feed_url to Feed B (approving newly derived host feed-b.example.com).
	feedBCfg := map[string]any{
		"feed_url":               "https://feed-b.example.com/rss.xml",
		"initial_lookback_hours": 168,
	}
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID:                 inst.InstanceID,
		Config:                     feedBCfg,
		ApproveDerivedHosts:        true,
		ExpectedDerivedFingerprint: mustDerivedFingerprint(t, h.mgr, inst.InstanceID, feedBCfg),
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(Feed B): %v", err)
	}

	// Round 2: Sync Feed B -> MUST NOT reuse Feed A's ETag (even though Feed B also returns sharedETag!),
	// and MUST create 2 distinct entities with zero collision with Feed A's identical GUIDs!
	s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Feed B sync failed: %v", err)
	}
	if s2.Committed != 2 {
		t.Fatalf("Feed B expected 2 distinct entities committed, got %+v", s2)
	}

	cpB, _, found := readRSSCheckpoint(t, h.store, inst.InstanceID)
	if !found || cpB.FeedHash == cpA.FeedHash || !cpB.BaselineInitialized {
		t.Fatalf("Feed B checkpoint must have distinct feed_hash: A=%q B=%q", cpA.FeedHash, cpB.FeedHash)
	}
	ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
	if err != nil || len(ents.Entities) != 4 {
		t.Fatalf("expected 4 non-colliding entities across Feed A and Feed B, got %d (err=%v)", len(ents.Entities), err)
	}

	// Round 3: Next sync on Feed B sends Feed B's ETag and hits 304.
	s3, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || s3.Committed != 0 {
		t.Fatalf("Feed B round 3 (304) failed: s=%+v err=%v", s3, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(feedBIfNoneHit) != 2 || feedBIfNoneHit[0] != "" || feedBIfNoneHit[1] != sharedETag {
		t.Fatalf("Feed B If-None-Match sequence = %v, want [\"\", %q]", feedBIfNoneHit, sharedETag)
	}
}

//  8. notify_on_content_updates forward-only semantics: off silences updates (observed_hash updated, 0 emits),
//     turning on does NOT replay historical changes, and emits change="update" only on subsequent new changes.
func TestOfficialRSSSourceNotifyOnContentUpdatesForwardOnly(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	var (
		mu      sync.Mutex
		version = "v1"
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		v := version
		mu.Unlock()
		xml := makeRSS2FeedXML("Updates Feed", fmt.Sprintf(`
			<item><guid>upd-1</guid><title>Mutable Article</title><description>Content %s</description><dc:date>%s</dc:date></item>`, v, nowStr))
		return makeMockRSSResp(req, 200, []byte(xml), map[string]string{
			"Content-Type": "application/rss+xml; charset=utf-8",
		}), nil
	})

	h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
		"feed_url":                  "https://updates.example.com/rss.xml",
		"initial_lookback_hours":    168,
		"notify_on_content_updates": false,
	}, "rss-updates-1")

	// Round 1: Created with v1 (observation_seq = 1).
	s1, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || s1.Committed != 1 {
		t.Fatalf("Round 1: s=%+v err=%v", s1, err)
	}
	ents1, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
	entID := ents1.Entities[0].ID
	hashV1 := ents1.Entities[0].ObservedHash
	wmBeforeSilent, _ := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)

	// Round 2 (notify=false): Content changes v1 -> v2 -> silent observed update (0 commits, 1 observed_updated, 0 watermark bump).
	mu.Lock()
	version = "v2"
	mu.Unlock()
	s2, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 2: %v", err)
	}
	if s2.Committed != 0 || s2.ObservedUpdated != 1 {
		t.Fatalf("Round 2 expected Committed=0 ObservedUpdated=1, got %+v", s2)
	}
	wmAfterSilent, _ := h.store.GetResourceWatermark(ctx, domain.ResourceURIInbox)
	if wmAfterSilent != wmBeforeSilent {
		t.Fatalf("silent update must not bump inbox watermark: %d -> %d", wmBeforeSilent, wmAfterSilent)
	}
	eg2, _ := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entID})
	if eg2.Entity.ObservationSeq != 1 || eg2.Entity.ObservedHash == hashV1 {
		t.Fatalf("silent update must advance observed_hash without bumping observation_seq: seq=%d hash=%q (v1=%q)", eg2.Entity.ObservationSeq, eg2.Entity.ObservedHash, hashV1)
	}

	// Enable notify_on_content_updates = true (forward-only).
	if _, err := h.mgr.UpdatePluginConfig(ctx, UpdatePluginConfigInput{
		InstanceID: inst.InstanceID,
		Config: map[string]any{
			"feed_url":                  "https://updates.example.com/rss.xml",
			"initial_lookback_hours":    168,
			"notify_on_content_updates": true,
		},
	}); err != nil {
		t.Fatalf("UpdatePluginConfig(notify=true): %v", err)
	}

	// Round 3 (notify=true, still v2): MUST NOT replay historical v1->v2 change!
	s3, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 3: %v", err)
	}
	if s3.Committed != 0 || s3.ObservedUpdated != 0 {
		t.Fatalf("turning on notify_on_content_updates must NOT replay historical change, got %+v", s3)
	}

	// Round 4 (notify=true, v2 -> v3): MUST emit change="update" (observation_seq = 2)!
	mu.Lock()
	version = "v3"
	mu.Unlock()
	s4, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("Round 4: %v", err)
	}
	if s4.Committed != 1 {
		t.Fatalf("Round 4 expected Committed=1, got %+v", s4)
	}
	eg4, _ := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entID})
	if eg4.Entity.ObservationSeq != 2 || eg4.HeadMessage.Change != domain.ObservationChangeUpdate || eg4.HeadMessage.Content != "Content v3" {
		t.Fatalf("Round 4 expected seq=2 change=update content='Content v3', got seq=%d change=%q content=%q",
			eg4.Entity.ObservationSeq, eg4.HeadMessage.Change, eg4.HeadMessage.Content)
	}
}

// 9. Uninstall -> RestoreSourceKey recovery with zero duplicates and preserved initial cap protection.
func TestOfficialRSSSourceUninstallAndRestoreSourceKeyZeroDuplicates(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	var baseItems strings.Builder
	for i := 1; i <= 30; i++ {
		ts := now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339)
		fmt.Fprintf(&baseItems, `<item><guid>rest-%03d</guid><title>Restore Item %03d</title><description>Body %d</description><dc:date>%s</dc:date></item>`, i, i, i, ts)
	}
	xml30 := makeRSS2FeedXML("Restore Feed", baseItems.String())
	newItems := fmt.Sprintf(`<item><guid>rest-new-1</guid><title>After Restore 1</title><description>New 1</description><dc:date>%s</dc:date></item>
		<item><guid>rest-new-2</guid><title>After Restore 2</title><description>New 2</description><dc:date>%s</dc:date></item>`,
		now.Add(1*time.Minute).Format(time.RFC3339), now.Add(2*time.Minute).Format(time.RFC3339))
	xml32 := makeRSS2FeedXML("Restore Feed", newItems+baseItems.String())

	var (
		mu      sync.Mutex
		payload = xml30
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		p := payload
		mu.Unlock()
		return makeMockRSSResp(req, 200, []byte(p), map[string]string{
			"Content-Type": "application/rss+xml; charset=utf-8",
		}), nil
	})

	h, inst1 := installRealOfficialRSSSource(t, transport, map[string]any{
		"feed_url":               "https://restore.example.com/rss.xml",
		"max_initial_items":      20,
		"initial_lookback_hours": 0,
	}, "rss-orig-1")

	// Round 1: Imports 20 items, suppresses bottom 10.
	s1, err := h.mgr.SyncNow(ctx, inst1.InstanceID)
	if err != nil || s1.Committed != 20 {
		t.Fatalf("Round 1: s=%+v err=%v", s1, err)
	}

	// Uninstall inst1 -> source becomes tombstoned, checkpoint deleted, 20 entities remain under source_key="rss-orig-1".
	if err := h.mgr.UninstallPlugin(ctx, inst1.InstanceID); err != nil {
		t.Fatalf("UninstallPlugin: %v", err)
	}

	// Reinstall as rss-restored-2 restoring source_key="rss-orig-1" (clean empty checkpoint).
	inst2 := installOfficialRSSSourceOnHarness(t, h, map[string]any{
		"feed_url":               "https://restore.example.com/rss.xml",
		"max_initial_items":      20,
		"initial_lookback_hours": 0,
	}, "rss-restored-2", inst1.InstanceID)

	// Sync after restore against same 30-item feed -> 0 duplicates, 0 flood!
	s2, err := h.mgr.SyncNow(ctx, inst2.InstanceID)
	if err != nil {
		t.Fatalf("Sync after restore failed: %v", err)
	}
	if s2.Committed != 0 || s2.ObservedUpdated != 0 {
		t.Fatalf("Sync after RestoreSourceKey must produce 0 duplicates, got %+v", s2)
	}
	entsAfterRestore, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst1.InstanceID, Limit: domain.Ptr(100)})
	if len(entsAfterRestore.Entities) != 20 {
		t.Fatalf("expected 20 preserved entities under restored source_key, got %d", len(entsAfterRestore.Entities))
	}

	// Add 2 genuinely new items -> next sync imports exact 2 new items (total 22).
	mu.Lock()
	payload = xml32
	mu.Unlock()
	s3, err := h.mgr.SyncNow(ctx, inst2.InstanceID)
	if err != nil || s3.Committed != 2 {
		t.Fatalf("Sync after new items post-restore expected Committed=2, got s=%+v err=%v", s3, err)
	}
	entsFinal, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst1.InstanceID, Limit: domain.Ptr(100)})
	if len(entsFinal.Entities) != 22 {
		t.Fatalf("expected 22 total entities under restored source_key, got %d", len(entsFinal.Entities))
	}
}

//  10. testConnection is strictly read-only: 200 valid RSS/Atom succeeds, non-200 / malformed XML throws Error,
//     and never calls host.entities.lookup or host.commitBatch (0 DB writes).
func TestOfficialRSSSourceTestConnectionReadOnly(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	var (
		mu       sync.Mutex
		status   = 200
		body     = makeRSS2FeedXML("TestConn RSS", fmt.Sprintf(`<item><guid>tc1</guid><title>One</title><description>D</description><dc:date>%s</dc:date></item>`, nowStr))
		headers  = map[string]string{"Content-Type": "application/rss+xml; charset=utf-8"}
		gotINM   string
		gotMeths []string
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		st := status
		b := body
		hdrs := headers
		gotINM = req.Header.Get("If-None-Match")
		gotMeths = append(gotMeths, req.Method)
		mu.Unlock()
		return makeMockRSSResp(req, st, []byte(b), hdrs), nil
	})

	h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
		"feed_url": "https://probe.example.com/feed.xml",
	}, "rss-probe-1")

	// 1. Valid RSS 2.0 HTTP 200 -> succeeds with structured fields, 0 DB writes.
	rawRes, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("TestPluginConnection(rss2 200): %v", err)
	}
	resMap, ok := rawRes.(map[string]any)
	if !ok || resMap["ok"] != true || resMap["format"] != "rss2" || resMap["feed_title"] != "TestConn RSS" || int(extractNumber(resMap["item_count"])) != 1 {
		t.Fatalf("unexpected testConnection(rss2) result: %#v", rawRes)
	}
	if gotINM != "" {
		t.Fatalf("testConnection must not send conditional If-None-Match, got %q", gotINM)
	}
	if ents, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID}); len(ents.Entities) != 0 {
		t.Fatalf("testConnection must create 0 entities, got %d", len(ents.Entities))
	}
	if _, _, found := readRSSCheckpoint(t, h.store, inst.InstanceID); found {
		t.Fatalf("testConnection must write 0 checkpoints")
	}

	// 2. Valid Atom 1.0 HTTP 200 -> succeeds with format="atom1".
	mu.Lock()
	status = 200
	body = makeAtom1FeedXML("TestConn Atom", fmt.Sprintf(`<entry><id>a1</id><title>A1</title><updated>%s</updated></entry><entry><id>a2</id><title>A2</title><updated>%s</updated></entry>`, nowStr, nowStr))
	headers = map[string]string{"Content-Type": "application/atom+xml; charset=utf-8"}
	mu.Unlock()
	rawAtom, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("TestPluginConnection(atom1 200): %v", err)
	}
	atomMap, _ := rawAtom.(map[string]any)
	if atomMap["ok"] != true || atomMap["format"] != "atom1" || atomMap["feed_title"] != "TestConn Atom" || int(extractNumber(atomMap["item_count"])) != 2 {
		t.Fatalf("unexpected testConnection(atom1) result: %#v", rawAtom)
	}

	// 3. Non-200 statuses (404, 500, 304) -> MUST fail with error.
	for _, badStatus := range []int{404, 500, 304} {
		mu.Lock()
		status = badStatus
		body = ""
		mu.Unlock()
		if _, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID); err == nil {
			t.Fatalf("TestPluginConnection(HTTP %d) expected error, got nil", badStatus)
		}
	}

	// 4. Malformed XML -> MUST fail with error.
	mu.Lock()
	status = 200
	body = `<rss><channel><item><title>Broken</rss>`
	mu.Unlock()
	if _, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID); err == nil {
		t.Fatalf("TestPluginConnection(malformed XML) expected error, got nil")
	}

	// Verify only GET requests were sent and still 0 entities/checkpoints exist.
	mu.Lock()
	for _, m := range gotMeths {
		if m != http.MethodGet {
			t.Fatalf("testConnection sent non-GET method %q", m)
		}
	}
	mu.Unlock()
	if ents, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID}); len(ents.Entities) != 0 {
		t.Fatalf("testConnection must remain strictly read-only, got %d entities", len(ents.Entities))
	}
}

// --- Round 1 Review Required Regression Tests (R1–R6) ---

// R1: 51 items with identical timestamp near the 1h lookback edge; Batch 1 commits 50, Batch 2 fails,
// wall clock advances past the original 1h lookback window -> retry MUST reuse locked initial_scan_cutoff_ms
// and initial_scan_emitted so the 51st item is committed (total 51, 0 dropped into suppressed_keys),
// and final batch clears the intermediate fields.
func TestOfficialRSSSourceR1InitialMultiBatchLookbackDriftRecovery(t *testing.T) {
	ctx := context.Background()
	// Place all 51 items 2 seconds inside the 1-hour lookback window so sleeping 3 seconds pushes them
	// past a freshly recomputed (Date.now() - 1h) cutoff, while staying >= the locked initial_scan_cutoff_ms.
	edgeTS := time.Now().UTC().Add(-1*time.Hour + 2*time.Second).Truncate(time.Second)
	edgeStr := edgeTS.Format(time.RFC3339)

	var itemsBuf strings.Builder
	for i := 1; i <= 51; i++ {
		fmt.Fprintf(
			&itemsBuf,
			`<item><guid>r1-edge-%02d</guid><title>Edge Item %02d</title><description>Body %d</description><dc:date>%s</dc:date></item>`,
			i, i, i, edgeStr,
		)
	}
	xml51 := makeRSS2FeedXML("R1 Edge 51", itemsBuf.String())
	const feedETag = `"r1-etag-51"`

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return makeMockRSSResp(req, 200, []byte(xml51), map[string]string{
			"Content-Type": "application/rss+xml; charset=utf-8",
			"ETag":         feedETag,
		}), nil
	})

	h := newTestHarness(t, nil)
	obs := &observingFaultCommitter{
		inner: NewSQLiteBatchCommitter(h.store),
		beforeReq: func(callIndex int, req plugins.BatchCommitRequest) error {
			if callIndex == 2 {
				return errors.New("injected r1 batch-2 failure")
			}
			return nil
		},
	}

	const instID = "rss-r1-lookback-drift"
	sb := buildRealOfficialRSSSandbox(t, h.store, instID, map[string]any{
		"feed_url":               "https://r1.example.com/feed.xml",
		"max_initial_items":      51,
		"initial_lookback_hours": 1,
	}, transport, obs, nil)

	// Round 1: Batch 1 commits 50 items, Batch 2 (1 item) fails.
	_, err := callOfficialSyncDirect(t, h.store, sb, instID)
	if err == nil || !strings.Contains(err.Error(), "injected r1 batch-2 failure") {
		t.Fatalf("Round 1 expected injected batch-2 failure, got: %v", err)
	}

	cpMid, revMid, found := readRSSCheckpoint(t, h.store, instID)
	if !found || revMid != 1 {
		t.Fatalf("expected revision=1 after batch 1, got found=%v rev=%d", found, revMid)
	}
	if cpMid.BaselineInitialized || cpMid.ETag != nil {
		t.Fatalf("intermediate checkpoint must keep baseline_initialized=false and etag=nil, got: %+v", cpMid)
	}
	if cpMid.InitialScanCutoffMS == nil || *cpMid.InitialScanCutoffMS <= 0 {
		t.Fatalf("intermediate checkpoint must persist locked initial_scan_cutoff_ms, got: %+v", cpMid)
	}
	if cpMid.InitialScanEmitted == nil || *cpMid.InitialScanEmitted != 50 {
		t.Fatalf("intermediate checkpoint must persist initial_scan_emitted=50, got: %+v", cpMid)
	}

	// Wait until real wall clock passes edgeTS + 1h so a naive Date.now()-1h cutoff would drop item #51!
	waitUntil := edgeTS.Add(1*time.Hour + 1200*time.Millisecond)
	if sleepDur := time.Until(waitUntil); sleepDur > 0 {
		time.Sleep(sleepDur)
	}
	if !time.Now().UTC().Add(-1 * time.Hour).After(edgeTS) {
		t.Fatalf("expected wall clock to advance past 1h lookback edge")
	}

	// Clear fault injection and retry Round 2.
	obs.mu.Lock()
	obs.beforeReq = nil
	obs.mu.Unlock()

	res2, err := callOfficialSyncDirect(t, h.store, sb, instID)
	if err != nil {
		t.Fatalf("Round 2 recovery failed: %v", err)
	}
	if int(extractNumber(res2["committed"])) != 1 {
		t.Fatalf("Round 2 recovery must commit the remaining 51st item (committed=1), got: %+v", res2)
	}

	ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: domain.Ptr(instID), Limit: domain.Ptr(100)})
	if err != nil || len(ents.Entities) != 51 {
		t.Fatalf("expected exact 51 entities after lookback-drift recovery, got %d (err=%v)", len(ents.Entities), err)
	}

	cpFinal, revFinal, found := readRSSCheckpoint(t, h.store, instID)
	if !found || revFinal != 2 || !cpFinal.BaselineInitialized || cpFinal.ETag == nil || *cpFinal.ETag != feedETag {
		t.Fatalf("unexpected final checkpoint after recovery: cp=%+v rev=%d", cpFinal, revFinal)
	}
	if cpFinal.InitialScanCutoffMS != nil || cpFinal.InitialScanEmitted != nil || len(cpFinal.InitialPendingKeys) != 0 {
		t.Fatalf("final checkpoint must clear initial_scan_cutoff_ms, initial_scan_emitted & initial_pending_keys, got: %+v", cpFinal)
	}
	if len(cpFinal.SuppressedKeys) != 0 {
		t.Fatalf("expected 0 suppressed_keys when all 51 items committed, got %d", len(cpFinal.SuppressedKeys))
	}
}

// R1 (Round 2): Dynamic feed prepends a brand-new newer item between Batch 1 success and Batch 2 retry
// -> original uncommitted pending item T0 MUST NOT be evicted into suppressed_keys, BOTH T0 and New
// MUST be committed (total 52, zero missed, zero duplicates), and older suppressed items stay suppressed.
func TestOfficialRSSSourceR1DynamicFeedNewItemDuringInterruptedInitialScan(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	sameTS := now.Add(-10 * time.Minute).Format(time.RFC3339)
	oldTS := now.Add(-30 * time.Minute).Format(time.RFC3339)
	newTS := now.Add(-1 * time.Minute).Format(time.RFC3339)

	var baseItems strings.Builder
	for i := 0; i <= 50; i++ {
		fmt.Fprintf(
			&baseItems,
			`<item><guid>dyn-t%d</guid><title>Item T%d</title><description>Body T%d</description><dc:date>%s</dc:date></item>`,
			i, i, i, sameTS,
		)
	}
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(
			&baseItems,
			`<item><guid>dyn-old-%d</guid><title>Old Suppressed %d</title><description>Old %d</description><dc:date>%s</dc:date></item>`,
			i, i, i, oldTS,
		)
	}
	xmlV1 := makeRSS2FeedXML("R1 Dynamic Feed", baseItems.String())
	newHeadItem := fmt.Sprintf(
		`<item><guid>dyn-new-head</guid><title>Brand New Head Item</title><description>Published during retry</description><dc:date>%s</dc:date></item>`,
		newTS,
	)
	xmlV2 := makeRSS2FeedXML("R1 Dynamic Feed", newHeadItem+baseItems.String())

	var (
		mu    sync.Mutex
		round = 1
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		r := round
		mu.Unlock()
		if r == 1 {
			return makeMockRSSResp(req, 200, []byte(xmlV1), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
				"ETag":         `"v1"`,
			}), nil
		}
		// Rounds 2 & 3 both return HTTP 200 with v2 payload (new ETag each time to verify zero duplicates/backfill).
		return makeMockRSSResp(req, 200, []byte(xmlV2), map[string]string{
			"Content-Type": "application/rss+xml; charset=utf-8",
			"ETag":         fmt.Sprintf(`"v%d"`, r),
		}), nil
	})

	h := newTestHarness(t, nil)
	obs := &observingFaultCommitter{
		inner: NewSQLiteBatchCommitter(h.store),
		beforeReq: func(callIndex int, req plugins.BatchCommitRequest) error {
			if callIndex == 2 {
				return errors.New("injected r1-dynamic batch-2 failure")
			}
			return nil
		},
	}

	const instID = "rss-r1-dynamic-new"
	sb := buildRealOfficialRSSSandbox(t, h.store, instID, map[string]any{
		"feed_url":               "https://r1dyn.example.com/feed.xml",
		"max_initial_items":      51,
		"initial_lookback_hours": 1,
	}, transport, obs, nil)

	// Round 1: Batch 1 commits 50 items (T50..T1), Batch 2 (T0) fails.
	_, err := callOfficialSyncDirect(t, h.store, sb, instID)
	if err == nil || !strings.Contains(err.Error(), "injected r1-dynamic batch-2 failure") {
		t.Fatalf("Round 1 expected injected batch-2 failure, got: %v", err)
	}
	cpMid, _, found := readRSSCheckpoint(t, h.store, instID)
	if !found || cpMid.BaselineInitialized || cpMid.ETag != nil {
		t.Fatalf("unexpected intermediate checkpoint: %+v", cpMid)
	}
	if len(cpMid.InitialPendingKeys) != 1 || len(cpMid.SuppressedKeys) != 5 {
		t.Fatalf("expected 1 initial_pending_key (T0) & 5 suppressed_keys, got pending=%d suppressed=%d",
			len(cpMid.InitialPendingKeys), len(cpMid.SuppressedKeys))
	}

	// Round 2: Feed now has newer 'New' prepended at head (ETag "v2"), fault cleared -> BOTH T0 and New committed!
	obs.mu.Lock()
	obs.beforeReq = nil
	obs.mu.Unlock()
	mu.Lock()
	round = 2
	mu.Unlock()

	res2, err := callOfficialSyncDirect(t, h.store, sb, instID)
	if err != nil {
		t.Fatalf("Round 2 dynamic recovery failed: %v", err)
	}
	if int(extractNumber(res2["committed"])) != 2 {
		t.Fatalf("Round 2 expected committed=2 (T0 + New), got: %+v", res2)
	}

	// Round 3: Another HTTP 200 with same v2 feed -> zero duplicates, zero backfill!
	mu.Lock()
	round = 3
	mu.Unlock()
	res3, err := callOfficialSyncDirect(t, h.store, sb, instID)
	if err != nil {
		t.Fatalf("Round 3 failed: %v", err)
	}
	if int(extractNumber(res3["committed"])) != 0 || int(extractNumber(res3["observed_updated"])) != 0 {
		t.Fatalf("Round 3 HTTP 200 must produce 0 commits & 0 observed_updated, got: %+v", res3)
	}

	ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: domain.Ptr(instID), Limit: domain.Ptr(100)})
	if err != nil || len(ents.Entities) != 52 {
		t.Fatalf("expected exact 52 entities (T0..T50 + New), got %d (err=%v)", len(ents.Entities), err)
	}
	titles := make(map[string]bool, len(ents.Entities))
	for _, e := range ents.Entities {
		titles[e.HeadTitle] = true
		if strings.HasPrefix(e.HeadTitle, "Old Suppressed") {
			t.Fatalf("historical suppressed item %q must NOT be imported", e.HeadTitle)
		}
	}
	if !titles["Item T0"] || !titles["Brand New Head Item"] {
		t.Fatalf("expected both 'Item T0' and 'Brand New Head Item' in committed entities; has T0=%v has New=%v",
			titles["Item T0"], titles["Brand New Head Item"])
	}

	cpFinal, _, found := readRSSCheckpoint(t, h.store, instID)
	if !found || !cpFinal.BaselineInitialized || cpFinal.ETag == nil || *cpFinal.ETag != `"v3"` {
		t.Fatalf("unexpected final checkpoint: %+v", cpFinal)
	}
	if cpFinal.InitialScanCutoffMS != nil || cpFinal.InitialScanEmitted != nil || len(cpFinal.InitialPendingKeys) != 0 {
		t.Fatalf("final checkpoint must clear all initial_scan_* recovery fields, got: %+v", cpFinal)
	}
	if len(cpFinal.SuppressedKeys) != 5 {
		t.Fatalf("expected 5 suppressed_keys retained, got %d", len(cpFinal.SuppressedKeys))
	}
}

// R2: Reject duplicate attributes (raw & namespace-expanded) and bare '<' inside attribute values
// both inside the first 500 items and inside the >500 skipped tail; testConnection fails and sync fails
// with zero checkpoint mutation.
func TestOfficialRSSSourceR2MalformedXMLDuplicateAttrAndBareLT(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	var valid500 strings.Builder
	for i := 1; i <= 502; i++ {
		fmt.Fprintf(&valid500, `<item><guid>v-%03d</guid><title>V %d</title><description>D</description><dc:date>%s</dc:date></item>`, i, i, nowStr)
	}

	healthyXML := makeRSS2FeedXML("R2 Healthy", fmt.Sprintf(
		`<item a="x&lt;y"><guid>r2-ok</guid><title>Escaped LT Allowed</title><description>OK</description><dc:date>%s</dc:date></item>`,
		nowStr,
	))

	var (
		mu   sync.Mutex
		body = healthyXML
		etag = `"r2-healthy-etag"`
	)
	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		b := body
		e := etag
		mu.Unlock()
		return makeMockRSSResp(req, 200, []byte(b), map[string]string{
			"Content-Type": "application/rss+xml; charset=utf-8",
			"ETag":         e,
		}), nil
	})

	h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
		"feed_url":               "https://r2.example.com/feed.xml",
		"initial_lookback_hours": 168,
	}, "rss-r2-attrs")

	// Seed healthy baseline (also confirms properly escaped &lt; in attribute value is accepted).
	if s1, err := h.mgr.SyncNow(ctx, inst.InstanceID); err != nil || s1.Committed != 1 {
		t.Fatalf("initial healthy sync failed: s=%+v err=%v", s1, err)
	}
	cpBefore, revBefore, found := readRSSCheckpoint(t, h.store, inst.InstanceID)
	if !found || revBefore != 1 || cpBefore.ETag == nil || *cpBefore.ETag != `"r2-healthy-etag"` {
		t.Fatalf("unexpected healthy baseline checkpoint: cp=%+v rev=%d", cpBefore, revBefore)
	}

	malformedCases := []struct {
		name string
		xml  string
	}{
		{
			name: "dup_raw_attr_within_500",
			xml:  makeRSS2FeedXML("Bad", `<item a="1" a="2"><guid>b1</guid><title>Bad</title></item>`),
		},
		{
			name: "dup_ns_expanded_attr_within_500",
			xml:  makeRSS2FeedXML("Bad", `<item xmlns:p="urn:dup" xmlns:q="urn:dup" p:id="1" q:id="2"><guid>b2</guid><title>Bad</title></item>`),
		},
		{
			name: "bare_lt_in_attr_within_500",
			xml:  makeRSS2FeedXML("Bad", `<item a="x<y"><guid>b3</guid><title>Bad</title></item>`),
		},
		{
			name: "dup_raw_attr_after_500_skipped",
			xml:  makeRSS2FeedXML("Bad500", valid500.String()+`<item a="1" a="2"><guid>b4</guid><title>Tail Bad</title></item>`),
		},
		{
			name: "dup_ns_expanded_attr_after_500_skipped",
			xml:  makeRSS2FeedXML("Bad500", valid500.String()+`<item xmlns:p="urn:dup" xmlns:q="urn:dup" p:id="1" q:id="2"><guid>b5</guid><title>Tail Bad</title></item>`),
		},
		{
			name: "bare_lt_in_attr_after_500_skipped",
			xml:  makeRSS2FeedXML("Bad500", valid500.String()+`<item a="x<y"><guid>b6</guid><title>Tail Bad</title></item>`),
		},
	}

	for idx, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			body = tc.xml
			etag = fmt.Sprintf(`"r2-bad-%d"`, idx)
			mu.Unlock()

			if _, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID); err == nil {
				t.Fatalf("%s: testConnection must fail on malformed XML", tc.name)
			}
			if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err == nil {
				t.Fatalf("%s: sync must fail on malformed XML", tc.name)
			}
			cpAfter, revAfter, _ := readRSSCheckpoint(t, h.store, inst.InstanceID)
			if revAfter != revBefore || cpAfter.ETag == nil || *cpAfter.ETag != `"r2-healthy-etag"` {
				t.Fatalf("%s: malformed XML must NOT mutate checkpoint: rev %d->%d cp=%+v", tc.name, revBefore, revAfter, cpAfter)
			}
		})
	}
}

// R3: XML namespace awareness — <media:content> must not shadow Atom <content>, prefixed <atom:feed>/<atom:content>
// must work seamlessly, non-Atom <feed xmlns="urn:inventory"> and undeclared prefixes must be rejected.
func TestOfficialRSSSourceR3XMLNamespacesMediaContentAtomAliasAndNonAtomRejection(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	t.Run("media_content_does_not_shadow_atom_content", func(t *testing.T) {
		atomXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:media="http://search.yahoo.com/mrss/">
  <title>Media + Atom Feed</title>
  <id>urn:uuid:r3-media</id>
  <updated>%s</updated>
  <entry>
    <id>urn:uuid:r3-entry-1</id>
    <title>Episode 1</title>
    <link rel="alternate" href="/episodes/1" />
    <updated>%s</updated>
    <media:content url="https://cdn.example.com/thumb.jpg" type="image/jpeg" />
    <content type="html">&lt;p&gt;Full Atom article body preserved intact.&lt;/p&gt;</content>
  </entry>
</feed>`, nowStr, nowStr)

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(atomXML), map[string]string{
				"Content-Type": "application/atom+xml; charset=utf-8",
			}), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://r3media.example.com/atom.xml",
			"initial_lookback_hours": 168,
		}, "rss-r3-media")

		s, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s.Committed != 1 {
			t.Fatalf("sync failed: s=%+v err=%v", s, err)
		}
		ents, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
		detail, _ := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
		if detail.HeadMessage.Content != "Full Atom article body preserved intact." {
			t.Fatalf("expected real Atom <content> body, got %q", detail.HeadMessage.Content)
		}
	})

	t.Run("prefixed_atom_alias_feed_and_content", func(t *testing.T) {
		prefixedAtomXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<atom:feed xmlns:atom="http://www.w3.org/2005/Atom" xmlns:media="http://search.yahoo.com/mrss/">
  <atom:title>Prefixed Atom Feed</atom:title>
  <atom:id>urn:uuid:r3-prefixed</atom:id>
  <atom:updated>%s</atom:updated>
  <atom:entry>
    <atom:id>urn:uuid:r3-prefixed-1</atom:id>
    <atom:title>Prefixed Entry Title</atom:title>
    <atom:link rel="alternate" href="/prefixed/1" />
    <atom:updated>%s</atom:updated>
    <atom:author><atom:name>Dana</atom:name></atom:author>
    <atom:category term="namespaces" />
    <media:content url="https://cdn.example.com/ignored.png" />
    <atom:content type="text">Prefixed Atom content body</atom:content>
  </atom:entry>
</atom:feed>`, nowStr, nowStr)

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(prefixedAtomXML), map[string]string{
				"Content-Type": "application/atom+xml; charset=utf-8",
			}), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://r3alias.example.com/atom.xml",
			"initial_lookback_hours": 168,
		}, "rss-r3-alias")

		tcRes, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("testConnection(prefixed atom): %v", err)
		}
		tcMap, _ := tcRes.(map[string]any)
		if tcMap["format"] != "atom1" || tcMap["feed_title"] != "Prefixed Atom Feed" {
			t.Fatalf("unexpected testConnection result: %#v", tcRes)
		}

		s, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s.Committed != 1 {
			t.Fatalf("sync(prefixed atom): s=%+v err=%v", s, err)
		}
		ents, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
		detail, _ := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
		if detail.HeadMessage.Title != "Prefixed Entry Title" || detail.HeadMessage.Content != "Prefixed Atom content body" {
			t.Fatalf("unexpected prefixed atom entry: title=%q content=%q", detail.HeadMessage.Title, detail.HeadMessage.Content)
		}
		if detail.HeadMessage.OriginalURL == nil || *detail.HeadMessage.OriginalURL != "https://r3alias.example.com/prefixed/1" {
			t.Fatalf("unexpected prefixed atom url: %v", detail.HeadMessage.OriginalURL)
		}
	})

	t.Run("non_atom_feed_namespace_and_undeclared_prefix_rejected", func(t *testing.T) {
		badDocs := []struct {
			name string
			xml  string
		}{
			{
				name: "urn_inventory_feed",
				xml:  `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="urn:inventory"><product id="1"/></feed>`,
			},
			{
				name: "empty_ns_feed",
				xml:  `<?xml version="1.0" encoding="UTF-8"?><feed><title>No NS</title></feed>`,
			},
			{
				name: "undeclared_element_prefix",
				xml:  `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>T</title><item><ghost:tag>1</ghost:tag></item></channel></rss>`,
			},
		}
		for idx, bd := range badDocs {
			t.Run(bd.name, func(t *testing.T) {
				transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					return makeMockRSSResp(req, 200, []byte(bd.xml), map[string]string{
						"Content-Type": "application/xml; charset=utf-8",
					}), nil
				})
				h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
					"feed_url": fmt.Sprintf("https://r3bad%d.example.com/feed.xml", idx),
				}, fmt.Sprintf("rss-r3-bad-%d", idx))

				if _, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID); err == nil {
					t.Fatalf("%s: testConnection must reject invalid namespace/prefix", bd.name)
				}
				if _, err := h.mgr.SyncNow(ctx, inst.InstanceID); err == nil {
					t.Fatalf("%s: sync must reject invalid namespace/prefix", bd.name)
				}
			})
		}
	})
}

// R4: Linear O(N) HTML sanitization under 16,000 <style>A</style> blocks and deeply nested <a> links.
func TestOfficialRSSSourceR4LinearHTMLSanitizationStyleFloodAndNestedLinks(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	styleFlood := "<p>Before</p>" + strings.Repeat("<style>A</style>", 16000) + "<p>After</p>"
	nestedLinks := "<p>" +
		strings.Repeat(`<a href="https://r4.example.com/outer">`, 500) +
		"DeepLink" +
		strings.Repeat("</a>", 500) +
		"</p>"

	rssXML := makeRSS2FeedXML("R4 Linear Sanitize", fmt.Sprintf(`
		<item><guid>r4-style</guid><title>Style Flood</title><description><![CDATA[%s]]></description><dc:date>%s</dc:date></item>
		<item><guid>r4-nested-a</guid><title>Nested Links</title><description><![CDATA[%s]]></description><dc:date>%s</dc:date></item>`,
		styleFlood, nowStr, nestedLinks, nowStr,
	))

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return makeMockRSSResp(req, 200, []byte(rssXML), map[string]string{
			"Content-Type": "application/rss+xml; charset=utf-8",
		}), nil
	})

	h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
		"feed_url":               "https://r4.example.com/feed.xml",
		"initial_lookback_hours": 168,
	}, "rss-r4-linear")

	s, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil || s.Committed != 2 {
		t.Fatalf("R4 linear HTML sanitization sync failed: s=%+v err=%v", s, err)
	}

	ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
	if err != nil || len(ents.Entities) != 2 {
		t.Fatalf("EntityList(R4): len=%d err=%v", len(ents.Entities), err)
	}
	byTitle := make(map[string]string, 2)
	for _, e := range ents.Entities {
		d, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: e.ID})
		if err != nil {
			t.Fatalf("EntityGet: %v", err)
		}
		byTitle[d.HeadMessage.Title] = d.HeadMessage.Content
	}
	if byTitle["Style Flood"] != "Before\n\nAfter" {
		t.Fatalf("Style Flood content = %q, want %q", byTitle["Style Flood"], "Before\n\nAfter")
	}
	if byTitle["Nested Links"] != "[DeepLink](https://r4.example.com/outer)" {
		t.Fatalf("Nested Links content = %q, want %q", byTitle["Nested Links"], "[DeepLink](https://r4.example.com/outer)")
	}
}

// R5: Fallback entity key must hash the FULL normalized title BEFORE 512B truncation so two items
// without GUID/link/date sharing a 512-byte prefix ending in X vs Y produce 2 independent entities.
func TestOfficialRSSSourceR5FallbackEntityKeyUsesFullTitleBeforeTruncation(t *testing.T) {
	ctx := context.Background()
	prefix512 := strings.Repeat("P", 512)
	titleX := prefix512 + "X"
	titleY := prefix512 + "Y"

	rssXML := makeRSS2FeedXML("R5 Long Prefix Titles", fmt.Sprintf(`
		<item><title>%s</title><description>Item X body</description></item>
		<item><title>%s</title><description>Item Y body</description></item>`,
		titleX, titleY,
	))

	transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return makeMockRSSResp(req, 200, []byte(rssXML), map[string]string{
			"Content-Type": "application/rss+xml; charset=utf-8",
		}), nil
	})

	h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
		"feed_url":               "https://r5.example.com/feed.xml",
		"initial_lookback_hours": 168,
	}, "rss-r5-fallback-key")

	s, err := h.mgr.SyncNow(ctx, inst.InstanceID)
	if err != nil {
		t.Fatalf("R5 sync failed: %v", err)
	}
	if s.Committed != 2 {
		t.Fatalf("R5 expected committed=2 independent entities, got %+v", s)
	}
	ents, err := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
	if err != nil || len(ents.Entities) != 2 {
		t.Fatalf("R5 expected 2 distinct entities in store, got %d (err=%v)", len(ents.Entities), err)
	}
	if ents.Entities[0].EntityKey == ents.Entities[1].EntityKey {
		t.Fatalf("R5 entities collided on entity_key %q", ents.Entities[0].EntityKey)
	}
	for _, e := range ents.Entities {
		if len(e.HeadTitle) > 512 {
			t.Fatalf("display title exceeded 512B cap: len=%d", len(e.HeadTitle))
		}
	}
}

// R6: Raw Markdown image syntax ![img](https://example.com/a.png) in HTML, Atom XHTML, <a> link text,
// and cross-element '!' + <a> must be safely escaped in text/markdown output.
func TestOfficialRSSSourceR6EscapeRawMarkdownImageSyntax(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	t.Run("rss_html_link_text_and_cross_element_bang", func(t *testing.T) {
		rssXML := makeRSS2FeedXML("R6 HTML Markdown Escape", fmt.Sprintf(`
			<item>
				<guid>r6-html-1</guid>
				<title>HTML Raw Image</title>
				<description><![CDATA[<p>Text ![img](https://example.com/a.png) end</p>]]></description>
				<dc:date>%s</dc:date>
			</item>
			<item>
				<guid>r6-link-1</guid>
				<title>Link Text Raw Image</title>
				<description><![CDATA[<p><a href="https://r6.example.com/post">![img](https://example.com/a.png)</a></p>]]></description>
				<dc:date>%s</dc:date>
			</item>
			<item>
				<guid>r6-cross-1</guid>
				<title>Cross Element Bang</title>
				<description><![CDATA[<p><span>!</span><a href="https://example.com/a.png">img</a></p>]]></description>
				<dc:date>%s</dc:date>
			</item>`, nowStr, nowStr, nowStr))

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(rssXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
			}), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://r6.example.com/rss.xml",
			"initial_lookback_hours": 168,
		}, "rss-r6-html")

		s, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s.Committed != 3 {
			t.Fatalf("R6 HTML sync failed: s=%+v err=%v", s, err)
		}
		ents, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
		byTitle := make(map[string]domain.Message, 3)
		for _, e := range ents.Entities {
			d, _ := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: e.ID})
			byTitle[d.HeadMessage.Title] = d.HeadMessage
		}

		for title, msg := range byTitle {
			if msg.ContentType != domain.ContentTypeMarkdown {
				t.Fatalf("%s: expected text/markdown, got %q", title, msg.ContentType)
			}
			// Check there is ZERO unescaped "![" anywhere in persisted Markdown content.
			for idx := 0; idx < len(msg.Content)-1; idx++ {
				if msg.Content[idx] == '!' && msg.Content[idx+1] == '[' {
					bs := 0
					for j := idx - 1; j >= 0 && msg.Content[j] == '\\'; j-- {
						bs++
					}
					if bs%2 == 0 {
						t.Fatalf("%s: found unescaped Markdown image syntax '![' in content: %q", title, msg.Content)
					}
				}
			}
		}
		if !strings.Contains(byTitle["HTML Raw Image"].Content, `\!\[img\](https://example.com/a.png)`) {
			t.Fatalf("unexpected HTML Raw Image escaped content: %q", byTitle["HTML Raw Image"].Content)
		}
		if byTitle["Link Text Raw Image"].Content != `[\!\[img\](https://example.com/a.png)](https://r6.example.com/post)` {
			t.Fatalf("unexpected Link Text Raw Image content: %q", byTitle["Link Text Raw Image"].Content)
		}
		if byTitle["Cross Element Bang"].Content != `\![img](https://example.com/a.png)` {
			t.Fatalf("unexpected Cross Element Bang content: %q", byTitle["Cross Element Bang"].Content)
		}
	})

	t.Run("atom_xhtml_raw_image_and_link_text_escaped", func(t *testing.T) {
		atomXML := makeAtom1FeedXML("R6 Atom XHTML Escape", fmt.Sprintf(`
			<entry>
				<id>urn:uuid:r6-xhtml-1</id>
				<title>Atom XHTML Raw Image</title>
				<updated>%s</updated>
				<content type="xhtml">
					<div xmlns="http://www.w3.org/1999/xhtml">
						<p>Inline ![img](https://example.com/a.png)</p>
						<p><a href="https://r6.example.com/item">![img](https://example.com/a.png)</a></p>
						<p><span>!</span><a href="https://example.com/a.png">img</a></p>
					</div>
				</content>
			</entry>`, nowStr))

		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(atomXML), map[string]string{
				"Content-Type": "application/atom+xml; charset=utf-8",
			}), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url":               "https://r6atom.example.com/atom.xml",
			"initial_lookback_hours": 168,
		}, "rss-r6-atom")

		s, err := h.mgr.SyncNow(ctx, inst.InstanceID)
		if err != nil || s.Committed != 1 {
			t.Fatalf("R6 Atom XHTML sync failed: s=%+v err=%v", s, err)
		}
		ents, _ := h.store.EntityList(ctx, domain.EntityListInput{SourceKey: &inst.InstanceID})
		d, _ := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: ents.Entities[0].ID})
		c := d.HeadMessage.Content
		if d.HeadMessage.ContentType != domain.ContentTypeMarkdown {
			t.Fatalf("expected text/markdown, got %q", d.HeadMessage.ContentType)
		}
		for idx := 0; idx < len(c)-1; idx++ {
			if c[idx] == '!' && c[idx+1] == '[' {
				bs := 0
				for j := idx - 1; j >= 0 && c[j] == '\\'; j-- {
					bs++
				}
				if bs%2 == 0 {
					t.Fatalf("Atom XHTML leaked unescaped '![' in content: %q", c)
				}
			}
		}
		if !strings.Contains(c, `Inline \!\[img\](https://example.com/a.png)`) ||
			!strings.Contains(c, `[\!\[img\](https://example.com/a.png)](https://r6.example.com/item)`) ||
			!strings.Contains(c, `\![img](https://example.com/a.png)`) {
			t.Fatalf("Atom XHTML escaped content mismatch: %q", c)
		}
	})

	// Helper verifying no unescaped '![' or '](javascript:' exists anywhere OUTSIDE properly fenced
	// CommonMark code blocks, including inside blockquotes ('> ') and list item continuations ('  ').
	assertNoUnescapedMarkdownImageOutsideFences := func(t *testing.T, label, md string) {
		t.Helper()
		lines := strings.Split(md, "\n")
		fenceLen := 0
		fenceQuoteDepth := 0
		fenceListIndent := 0
		stripQuotePrefix := func(line string) (int, string) {
			depth := 0
			rest := line
			for {
				trimmed := strings.TrimLeft(rest, " ")
				if strings.HasPrefix(trimmed, ">") {
					depth++
					rest = trimmed[1:]
					if strings.HasPrefix(rest, " ") {
						rest = rest[1:]
					}
					continue
				}
				break
			}
			return depth, rest
		}
		checkLineOutsideFence := func(line string) {
			for idx := 0; idx < len(line)-1; idx++ {
				if line[idx] == '!' && line[idx+1] == '[' {
					bs := 0
					for j := idx - 1; j >= 0 && line[j] == '\\'; j-- {
						bs++
					}
					if bs%2 == 0 {
						t.Fatalf("%s: found unescaped '![' outside fenced code block in line %q (full=%q)", label, line, md)
					}
				}
				if line[idx] == ']' && strings.HasPrefix(strings.ToLower(line[idx:]), "](javascript:") {
					bs := 0
					for j := idx - 1; j >= 0 && line[j] == '\\'; j-- {
						bs++
					}
					if bs%2 == 0 {
						t.Fatalf("%s: found unescaped javascript: link outside fenced code block in line %q (full=%q)", label, line, md)
					}
				}
			}
		}
		for _, line := range lines {
			qDepth, afterQuote := stripQuotePrefix(line)
			if fenceLen > 0 {
				// CommonMark: dropping blockquote depth or dedenting a non-blank line inside a list item terminates the fence!
				if qDepth < fenceQuoteDepth {
					fenceLen = 0
					fenceQuoteDepth = 0
					fenceListIndent = 0
				} else if fenceListIndent > 0 && strings.TrimSpace(afterQuote) != "" {
					leadingSpaces := len(afterQuote) - len(strings.TrimLeft(afterQuote, " "))
					if leadingSpaces < fenceListIndent {
						fenceLen = 0
						fenceQuoteDepth = 0
						fenceListIndent = 0
					}
				}
			}
			body := afterQuote
			if fenceLen > 0 {
				trimmed := strings.TrimLeft(body, " ")
				ticks := 0
				for ticks < len(trimmed) && trimmed[ticks] == '`' {
					ticks++
				}
				if ticks >= fenceLen && strings.TrimSpace(trimmed[ticks:]) == "" {
					fenceLen = 0
					fenceQuoteDepth = 0
					fenceListIndent = 0
				}
				continue
			}

			// Detect fence opening at top-level, inside blockquote, or inside a "- " list item.
			listIndent := 0
			cand := strings.TrimLeft(body, " ")
			if strings.HasPrefix(cand, "- ") {
				listIndent = 2
				cand = strings.TrimLeft(cand[2:], " ")
			}
			if strings.HasPrefix(cand, "```") {
				ticks := 0
				for ticks < len(cand) && cand[ticks] == '`' {
					ticks++
				}
				if ticks >= 3 {
					fenceLen = ticks
					fenceQuoteDepth = qDepth
					fenceListIndent = listIndent
					continue
				}
			}
			checkLineOutsideFence(line)
		}
		if fenceLen != 0 {
			t.Fatalf("%s: unclosed fenced code block (len=%d) in %q", label, fenceLen, md)
		}
	}

	t.Run("nested_xhtml_and_html_bang_before_link", func(t *testing.T) {
		atomXML := makeAtom1FeedXML("R6 Nested XHTML Bang", fmt.Sprintf(`
			<entry>
				<id>urn:uuid:r6-nested-xhtml</id>
				<title>Nested XHTML Bang</title>
				<updated>%s</updated>
				<content type="xhtml">
					<div xmlns="http://www.w3.org/1999/xhtml">
						<p>!<span><a href="https://example.com/a.png">img</a></span></p>
						<p>!<span><b><a href="https://example.com/b.png">img2</a></b></span></p>
					</div>
				</content>
			</entry>`, nowStr))
		rssXML := makeRSS2FeedXML("R6 Nested HTML Bang", fmt.Sprintf(`
			<item>
				<guid>r6-nested-html</guid>
				<title>Nested HTML Bang</title>
				<description><![CDATA[<p>!<span><b><a href="https://example.com/c.png">img3</a></b></span></p>]]></description>
				<dc:date>%s</dc:date>
			</item>`, nowStr))

		atomTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(atomXML), map[string]string{
				"Content-Type": "application/atom+xml; charset=utf-8",
			}), nil
		})
		hAtom, instAtom := installRealOfficialRSSSource(t, atomTransport, map[string]any{
			"feed_url":               "https://r6nestedatom.example.com/atom.xml",
			"initial_lookback_hours": 168,
		}, "rss-r6-nested-atom")
		if s, err := hAtom.mgr.SyncNow(ctx, instAtom.InstanceID); err != nil || s.Committed != 1 {
			t.Fatalf("nested XHTML sync failed: s=%+v err=%v", s, err)
		}
		entsA, _ := hAtom.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instAtom.InstanceID})
		dA, _ := hAtom.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entsA.Entities[0].ID})
		assertNoUnescapedMarkdownImageOutsideFences(t, "nested-xhtml", dA.HeadMessage.Content)
		if !strings.Contains(dA.HeadMessage.Content, `\![img](https://example.com/a.png)`) ||
			!strings.Contains(dA.HeadMessage.Content, `\![img2](https://example.com/b.png)`) {
			t.Fatalf("nested XHTML expected escaped links, got %q", dA.HeadMessage.Content)
		}

		rssTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(rssXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
			}), nil
		})
		hRSS, instRSS := installRealOfficialRSSSource(t, rssTransport, map[string]any{
			"feed_url":               "https://r6nestedrss.example.com/rss.xml",
			"initial_lookback_hours": 168,
		}, "rss-r6-nested-rss")
		if s, err := hRSS.mgr.SyncNow(ctx, instRSS.InstanceID); err != nil || s.Committed != 1 {
			t.Fatalf("nested HTML sync failed: s=%+v err=%v", s, err)
		}
		entsR, _ := hRSS.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instRSS.InstanceID})
		dR, _ := hRSS.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entsR.Entities[0].ID})
		assertNoUnescapedMarkdownImageOutsideFences(t, "nested-html", dR.HeadMessage.Content)
		if dR.HeadMessage.Content != `\![img3](https://example.com/c.png)` {
			t.Fatalf("nested HTML expected escaped link, got %q", dR.HeadMessage.Content)
		}
	})

	t.Run("dynamic_pre_code_fence_blocks_backtick_breakout", func(t *testing.T) {
		rssXML := makeRSS2FeedXML("R6 Dynamic Pre Fence HTML", fmt.Sprintf(`
			<item>
				<guid>r6-pre-html-3</guid>
				<title>HTML Pre 3 Ticks</title>
				<description><![CDATA[<pre><code>code line
`+"```"+`
![img](https://example.com/a.png)</code></pre>]]></description>
				<dc:date>%s</dc:date>
			</item>
			<item>
				<guid>r6-pre-html-4</guid>
				<title>HTML Pre 4 Ticks</title>
				<description><![CDATA[<pre>outer
`+"````"+`
![img](https://example.com/b.png)</pre>]]></description>
				<dc:date>%s</dc:date>
			</item>`, nowStr, nowStr))

		atomXML := makeAtom1FeedXML("R6 Dynamic Pre Fence XHTML", fmt.Sprintf(`
			<entry>
				<id>urn:uuid:r6-pre-xhtml</id>
				<title>XHTML Pre 3 Ticks</title>
				<updated>%s</updated>
				<content type="xhtml">
					<div xmlns="http://www.w3.org/1999/xhtml">
						<pre>xhtml code
`+"```"+`
![img](https://example.com/c.png)</pre>
					</div>
				</content>
			</entry>`, nowStr))

		rssTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(rssXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
			}), nil
		})
		hR, instR := installRealOfficialRSSSource(t, rssTransport, map[string]any{
			"feed_url":               "https://r6prehtml.example.com/rss.xml",
			"initial_lookback_hours": 168,
		}, "rss-r6-pre-html")
		if s, err := hR.mgr.SyncNow(ctx, instR.InstanceID); err != nil || s.Committed != 2 {
			t.Fatalf("HTML pre fence sync failed: s=%+v err=%v", s, err)
		}
		entsR, _ := hR.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instR.InstanceID})
		for _, e := range entsR.Entities {
			d, _ := hR.store.EntityGet(ctx, domain.EntityGetInput{EntityID: e.ID})
			assertNoUnescapedMarkdownImageOutsideFences(t, d.HeadMessage.Title, d.HeadMessage.Content)
			if d.HeadMessage.Title == "HTML Pre 3 Ticks" && !strings.HasPrefix(d.HeadMessage.Content, "````\n") {
				t.Fatalf("expected 4-backtick dynamic fence for 3-tick body, got %q", d.HeadMessage.Content)
			}
			if d.HeadMessage.Title == "HTML Pre 4 Ticks" && !strings.HasPrefix(d.HeadMessage.Content, "`````\n") {
				t.Fatalf("expected 5-backtick dynamic fence for 4-tick body, got %q", d.HeadMessage.Content)
			}
		}

		atomTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(atomXML), map[string]string{
				"Content-Type": "application/atom+xml; charset=utf-8",
			}), nil
		})
		hA, instA := installRealOfficialRSSSource(t, atomTransport, map[string]any{
			"feed_url":               "https://r6preatom.example.com/atom.xml",
			"initial_lookback_hours": 168,
		}, "rss-r6-pre-atom")
		if s, err := hA.mgr.SyncNow(ctx, instA.InstanceID); err != nil || s.Committed != 1 {
			t.Fatalf("XHTML pre fence sync failed: s=%+v err=%v", s, err)
		}
		entsA, _ := hA.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instA.InstanceID})
		dA, _ := hA.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entsA.Entities[0].ID})
		assertNoUnescapedMarkdownImageOutsideFences(t, "xhtml-pre-3-ticks", dA.HeadMessage.Content)
		if !strings.HasPrefix(dA.HeadMessage.Content, "````\n") {
			t.Fatalf("expected 4-backtick dynamic fence for XHTML 3-tick body, got %q", dA.HeadMessage.Content)
		}
	})

	// P0-4 & P0-5: Cross-node backslash injection, XHTML blockquote/li pre continuation, and HTML interleaved <a><pre>.
	t.Run("p04_p05_cross_node_backslash_xhtml_blockquote_li_and_interleaved_a_pre", func(t *testing.T) {
		atomXML := makeAtom1FeedXML("P04 P05 Atom", fmt.Sprintf(`
			<entry>
				<id>urn:uuid:p04-xhtml</id>
				<title>P04 Cross Node XHTML</title>
				<updated>%s</updated>
				<content type="xhtml">
					<div xmlns="http://www.w3.org/1999/xhtml">
						<p><span>\</span><span>!</span><a href="https://evil.test/track.png">img</a> and <span>\</span><span>[click\</span><span>](javascript:alert(1))</span></p>
					</div>
				</content>
			</entry>
			<entry>
				<id>urn:uuid:p05-xhtml-bq-li</id>
				<title>P05 XHTML BQ LI Pre</title>
				<updated>%s</updated>
				<content type="xhtml">
					<div xmlns="http://www.w3.org/1999/xhtml">
						<blockquote><pre>line1&#10;![evil](https://evil.test/bq.png)</pre></blockquote>
						<ul><li><pre>li1&#10;![evil](https://evil.test/li.png)</pre></li></ul>
						<p><a href="https://ok.test/page">hi<pre>](https://a) ![img](https://evil.test/xinter.png) [y</pre></a></p>
					</div>
				</content>
			</entry>`, nowStr, nowStr))
		rssXML := makeRSS2FeedXML("P04 P05 RSS", fmt.Sprintf(`
			<item>
				<guid>p04-p05-html</guid>
				<title>P04 P05 HTML</title>
				<description><![CDATA[<p><span>\</span><span>!</span><a href="https://evil.test/h.png">img</a> and <span>\</span><span>[click\</span><span>](javascript:alert(1))</span></p><p><a href="https://ok.test/page">hi<pre>](https://a) ![img](https://evil.test/inter.png) [y</a></pre></p>]]></description>
				<dc:date>%s</dc:date>
			</item>`, nowStr))

		atomTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(atomXML), map[string]string{
				"Content-Type": "application/atom+xml; charset=utf-8",
			}), nil
		})
		hA, instA := installRealOfficialRSSSource(t, atomTransport, map[string]any{
			"feed_url":               "https://p04atom.example.com/atom.xml",
			"initial_lookback_hours": 168,
		}, "rss-p04-p05-atom")
		if s, err := hA.mgr.SyncNow(ctx, instA.InstanceID); err != nil || s.Committed != 2 {
			t.Fatalf("P04/P05 Atom sync failed: s=%+v err=%v", s, err)
		}
		entsA, _ := hA.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instA.InstanceID})
		for _, e := range entsA.Entities {
			d, _ := hA.store.EntityGet(ctx, domain.EntityGetInput{EntityID: e.ID})
			assertNoUnescapedMarkdownImageOutsideFences(t, d.HeadMessage.Title, d.HeadMessage.Content)
		}

		rssTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(rssXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=utf-8",
			}), nil
		})
		hR, instR := installRealOfficialRSSSource(t, rssTransport, map[string]any{
			"feed_url":               "https://p04rss.example.com/rss.xml",
			"initial_lookback_hours": 168,
		}, "rss-p04-p05-rss")
		if s, err := hR.mgr.SyncNow(ctx, instR.InstanceID); err != nil || s.Committed != 1 {
			t.Fatalf("P04/P05 RSS sync failed: s=%+v err=%v", s, err)
		}
		entsR, _ := hR.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instR.InstanceID})
		dR, _ := hR.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entsR.Entities[0].ID})
		assertNoUnescapedMarkdownImageOutsideFences(t, dR.HeadMessage.Title, dR.HeadMessage.Content)
	})
}

func TestOfficialRSSSourceAuditUXAndToleranceFixes(t *testing.T) {
	ctx := context.Background()
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	t.Run("p12_testConnection_no_double_prefix_and_rich_message_and_429_retry_after", func(t *testing.T) {
		var (
			mu      sync.Mutex
			status  = 200
			body    = makeRSS2FeedXML("Tech Digest", fmt.Sprintf(`<item><guid>m1</guid><title>Hi</title><description>Body</description><dc:date>%s</dc:date></item>`, nowStr))
			headers = map[string]string{"Content-Type": "application/rss+xml; charset=utf-8"}
		)
		transport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			st, b, hdrs := status, body, headers
			mu.Unlock()
			return makeMockRSSResp(req, st, []byte(b), hdrs), nil
		})
		h, inst := installRealOfficialRSSSource(t, transport, map[string]any{
			"feed_url": "https://uxprobe.example.com/feed.xml",
		}, "rss-ux-probe")

		// 1. Success returns status + readable message with format, title, count.
		rawRes, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID)
		if err != nil {
			t.Fatalf("TestPluginConnection(200): %v", err)
		}
		resMap := rawRes.(map[string]any)
		msg, _ := resMap["message"].(string)
		if int(extractNumber(resMap["status"])) != 200 || !strings.Contains(msg, "RSS 2.0") || !strings.Contains(msg, "Tech Digest") || !strings.Contains(msg, "共 1 条") {
			t.Fatalf("expected rich status/message on RSS testConnection, got %#v", resMap)
		}

		// 2. HTTP 404 error must NOT include redundant "连接测试失败：" prefix.
		mu.Lock()
		status = 404
		body = ""
		mu.Unlock()
		_, err = h.mgr.TestPluginConnection(ctx, inst.InstanceID)
		if err == nil {
			t.Fatalf("expected error on HTTP 404")
		}
		if strings.Contains(err.Error(), "连接测试失败：") {
			t.Fatalf("rss-source error must not include redundant prefix, got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "HTTP 404") {
			t.Fatalf("expected HTTP 404 in error, got %q", err.Error())
		}

		// 3. HTTP 429 parses Retry-After header.
		mu.Lock()
		status = 429
		headers = map[string]string{"Retry-After": "45"}
		mu.Unlock()
		_, err = h.mgr.TestPluginConnection(ctx, inst.InstanceID)
		if err == nil || !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "45 秒") {
			t.Fatalf("expected HTTP 429 Retry-After hint, got %v", err)
		}

		// 4. Ordinary HTML webpage <!DOCTYPE html> gives webpage hint instead of DTD/XXE alarm.
		mu.Lock()
		status = 200
		headers = map[string]string{"Content-Type": "text/html; charset=utf-8"}
		body = `<!DOCTYPE html><html><head><title>Blog</title></head><body>Hello</body></html>`
		mu.Unlock()
		_, err = h.mgr.TestPluginConnection(ctx, inst.InstanceID)
		if err == nil || !strings.Contains(err.Error(), "普通 HTML 网页") || strings.Contains(err.Error(), "DTD") {
			t.Fatalf("ordinary HTML webpage should report HTML hint instead of DTD alarm, got %v", err)
		}

		// 5. Real XML DTD / XXE is still rejected with security DTD/ENTITY error.
		mu.Lock()
		status = 200
		headers = map[string]string{"Content-Type": "application/xml; charset=utf-8"}
		body = `<!DOCTYPE rss [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><rss version="2.0"><channel><title>&xxe;</title></channel></rss>`
		mu.Unlock()
		_, err = h.mgr.TestPluginConnection(ctx, inst.InstanceID)
		if err == nil || !strings.Contains(err.Error(), "DTD") {
			t.Fatalf("XXE DTD must still be rejected by security policy, got %v", err)
		}
	})

	t.Run("p120_xml_base_charset_fallback_rfc2822_colon_tz_and_plain_title", func(t *testing.T) {
		atomXML := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xml:base="https://feed-base.example.com/root/">
  <title>Element Base Atom</title>
  <entry xml:base="sub/">
    <id>urn:uuid:xmlbase-1</id>
    <title>XML Base Entry</title>
    <link rel="alternate" xml:base="links/" href="post-1.html"/>
    <updated>%s</updated>
    <content type="xhtml" xml:base="content/">
      <div xmlns="http://www.w3.org/1999/xhtml" xml:base="nested/">
        <p><a xml:base="deep/" href="doc.html">Read Doc</a></p>
      </div>
    </content>
  </entry>
</feed>`, nowStr)

		rssXML := `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xml:base="https://rss-base.example.com/a/">
  <channel xml:base="b/">
    <title>RSS Element Base &amp; Edge Cases</title>
    <item xml:base="c/">
      <guid isPermaLink="false">edge-1</guid>
      <link xml:base="d/">article.html</link>
      <title>a&lt;b and c&gt;d</title>
      <description xml:base="e/"><![CDATA[<p><a href="ref.html">Ref</a></p>]]></description>
      <pubDate>Mon, 15 Dec 2026 08:30:00 +08:00</pubDate>
    </item>
    <item>
      <guid isPermaLink="false">edge-2</guid>
      <title>&lt;b&gt;Bold&lt;/b&gt; Headline</title>
      <description>Plain body</description>
      <pubDate>Mon, 15 Dec 2026 08:30:00 +08:00</pubDate>
    </item>
  </channel>
</rss>`

		atomTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(atomXML), map[string]string{
				"Content-Type": "application/atom+xml; charset=bogus-invalid-charset",
			}), nil
		})
		hA, instA := installRealOfficialRSSSource(t, atomTransport, map[string]any{
			"feed_url":               "https://xmlbase.example.com/atom.xml",
			"initial_lookback_hours": 0,
		}, "rss-xmlbase-atom")
		if s, err := hA.mgr.SyncNow(ctx, instA.InstanceID); err != nil || s.Committed != 1 {
			t.Fatalf("Atom xml:base + bogus charset fallback failed: s=%+v err=%v", s, err)
		}
		entsA, _ := hA.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instA.InstanceID})
		dA, _ := hA.store.EntityGet(ctx, domain.EntityGetInput{EntityID: entsA.Entities[0].ID})
		if dA.HeadMessage.OriginalURL == nil || *dA.HeadMessage.OriginalURL != "https://feed-base.example.com/root/sub/links/post-1.html" {
			t.Fatalf("Atom <link xml:base> resolved to %v, want https://feed-base.example.com/root/sub/links/post-1.html", dA.HeadMessage.OriginalURL)
		}
		if !strings.Contains(dA.HeadMessage.Content, "(https://feed-base.example.com/root/sub/content/nested/deep/doc.html)") {
			t.Fatalf("Atom nested XHTML xml:base not resolved in content: %q", dA.HeadMessage.Content)
		}

		rssTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(rssXML), map[string]string{
				"Content-Type": "application/rss+xml; charset=nonexistent-enc-42",
			}), nil
		})
		hR, instR := installRealOfficialRSSSource(t, rssTransport, map[string]any{
			"feed_url":               "https://xmlbase-rss.example.com/rss.xml",
			"initial_lookback_hours": 0,
		}, "rss-xmlbase-rss")
		if s, err := hR.mgr.SyncNow(ctx, instR.InstanceID); err != nil || s.Committed != 2 {
			t.Fatalf("RSS xml:base + edge cases sync failed: s=%+v err=%v", s, err)
		}
		entsR, _ := hR.store.EntityList(ctx, domain.EntityListInput{SourceKey: &instR.InstanceID})
		seenPlainTitle := false
		seenHtmlTitle := false
		for _, e := range entsR.Entities {
			d, _ := hR.store.EntityGet(ctx, domain.EntityGetInput{EntityID: e.ID})
			switch d.HeadMessage.Title {
			case "a<b and c>d":
				seenPlainTitle = true
				if d.HeadMessage.OriginalURL == nil || *d.HeadMessage.OriginalURL != "https://rss-base.example.com/a/b/c/d/article.html" {
					t.Fatalf("RSS <link xml:base> resolved to %v", d.HeadMessage.OriginalURL)
				}
				if !strings.Contains(d.HeadMessage.Content, "(https://rss-base.example.com/a/b/c/e/ref.html)") {
					t.Fatalf("RSS <description xml:base> not resolved in content: %q", d.HeadMessage.Content)
				}
				if d.HeadMessage.OccurredAt == nil || *d.HeadMessage.OccurredAt != "2026-12-15T00:30:00.000Z" {
					t.Fatalf("RFC 2822 +08:00 date = %v, want 2026-12-15T00:30:00.000Z", d.HeadMessage.OccurredAt)
				}
			case "Bold Headline":
				seenHtmlTitle = true
			}
		}
		if !seenPlainTitle || !seenHtmlTitle {
			t.Fatalf("expected both plain title 'a<b and c>d' (seen=%v) and stripped HTML title 'Bold Headline' (seen=%v)", seenPlainTitle, seenHtmlTitle)
		}
	})

	t.Run("p214b_rejects_invalid_numeric_ipv4_hostname", func(t *testing.T) {
		rssTransport := schedulerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeMockRSSResp(req, 200, []byte(""), nil), nil
		})
		h, inst := installRealOfficialRSSSource(t, rssTransport, map[string]any{
			"feed_url": "https://1.2.3.999/feed.xml",
		}, "rss-bad-ip")
		if _, err := h.mgr.TestPluginConnection(ctx, inst.InstanceID); err == nil {
			t.Fatalf("expected feed_url with invalid IPv4 1.2.3.999 to be rejected")
		}
	})
}
