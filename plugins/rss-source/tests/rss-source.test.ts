import { type ChildProcess, spawn } from "node:child_process"
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs"
import { createServer, type Server as HttpServer } from "node:http"
import type { AddressInfo } from "node:net"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import { afterEach, describe, expect, it } from "vitest"
import {
  buildNamespacedExternalId,
  parseFeedXml,
  parseRssCliOptions,
  RssSourceSyncer,
  stripHtmlToPlainText,
  truncatePlainTextUtf8,
} from "../src/index.js"

const CORE_CLI = resolve(import.meta.dirname, "../../../dist/cli.js")

const SAMPLE_RSS_XML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <title>Example Tech Feed</title>
    <item>
      <guid isPermaLink="false">item-1</guid>
      <title>PostPerch &amp; RSS</title>
      <link>/articles/1</link>
      <pubDate>Fri, 05 Dec 2026 08:00:00 GMT</pubDate>
      <description>pre <![CDATA[<p>Hello <b>world</b>!<script>alert(1)</script></p><p>Second line.</p>]]> post</description>
      <category>engineering</category>
      <category>rss</category>
    </item>
    <item>
      <guid>item-2</guid>
      <title>Long Content Item</title>
      <link>https://example.com/articles/2</link>
      <pubDate>Fri, 05 Dec 2026 07:00:00 GMT</pubDate>
      <description>${"A".repeat(300)}</description>
    </item>
    <item>
      <guid>item-3</guid>
      <title>Oldest Capped Out Item</title>
      <link>https://example.com/articles/3</link>
      <pubDate>Thu, 04 Dec 2026 01:00:00 GMT</pubDate>
      <description>Should be omitted when maxItems=2</description>
    </item>
  </channel>
</rss>`

const OLDEST_FIRST_RSS_XML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Oldest First Feed</title>
    <item>
      <guid>old-1</guid>
      <title>Old 1</title>
      <pubDate>Mon, 01 Dec 2025 00:00:00 GMT</pubDate>
      <description>oldest</description>
    </item>
    <item>
      <guid>mid-2</guid>
      <title>Mid 2</title>
      <pubDate>Thu, 04 Dec 2026 00:00:00 GMT</pubDate>
      <description>middle</description>
    </item>
    <item>
      <guid>new-3</guid>
      <title>New 3</title>
      <pubDate>Fri, 05 Dec 2026 12:00:00 GMT</pubDate>
      <description>newest</description>
    </item>
  </channel>
</rss>`

const SAMPLE_ATOM_XML = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xml:base="https://atom-base.example/blog/">
  <title>Example Atom Releases</title>
  <entry>
    <id>item-1</id>
    <title>Release v1.0.0</title>
    <link rel="alternate" href="releases/v1.0.0" />
    <published>2026-12-05T09:30:00Z</published>
    <author><name>Alice</name></author>
    <summary />
    <content type="xhtml">
      <div xmlns="http://www.w3.org/1999/xhtml"><p>Important <em>security</em> patch: use &lt;b&gt; for bold</p><p>Upgrade now.</p></div>
    </content>
    <category term="release" />
  </entry>
</feed>`

const ATOM_TEXT_AND_REDIRECT_XML = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Text &amp; Redirect Feed</title>
  <entry>
    <id>text-1</id>
    <title>Condition: if a &lt; b and c &gt; d</title>
    <link rel="alternate" href="posts/1" />
    <published>2026-12-05T10:00:00Z</published>
    <summary type="text">if a &lt; b and c &gt; d then ok</summary>
  </entry>
</feed>`

function startCoreGateway(
  configPath: string,
  dbPath: string,
): Promise<{ url: string; stop(): Promise<void> }> {
  return new Promise((resolveReady, rejectReady) => {
    const child: ChildProcess = spawn(
      process.execPath,
      [
        CORE_CLI,
        "--config",
        configPath,
        "--db",
        dbPath,
        "--transport",
        "http",
        "--host",
        "127.0.0.1",
        "--port",
        "0",
      ],
      { stdio: ["ignore", "pipe", "pipe"] },
    )
    let stderr = ""
    let settled = false
    const onData = (chunk: Buffer) => {
      stderr += chunk.toString("utf8")
      for (const line of stderr.split("\n")) {
        if (!line.trim().startsWith("{")) {
          continue
        }
        try {
          const parsed = JSON.parse(line) as { event?: string; url?: string }
          if (parsed.event === "postperch_ready" && parsed.url) {
            settled = true
            child.stderr?.off("data", onData)
            resolveReady({
              url: parsed.url,
              stop() {
                return new Promise<void>((resolveStop) => {
                  if (child.exitCode !== null || child.signalCode !== null) {
                    resolveStop()
                    return
                  }
                  child.once("exit", () => resolveStop())
                  child.kill("SIGTERM")
                })
              },
            })
            return
          }
        } catch {
          // Wait for complete JSON line.
        }
      }
    }
    child.stderr?.on("data", onData)
    child.once("exit", (code) => {
      if (!settled) {
        rejectReady(
          new Error(`Core gateway exited early (${String(code)}): ${stderr}`),
        )
      }
    })
  })
}

describe("@postperch/rss-source parser and CLI", () => {
  it("parses RSS 2.0 and Atom 1.0 with relative links, XHTML content, mixed CDATA spacing, namespaced IDs, and newest-first capping", () => {
    const rssItems = parseFeedXml(SAMPLE_RSS_XML, {
      feedUrl: "https://feed-a.example/sub/rss.xml",
      maxItems: 2,
      maxContentBytes: 100,
    })
    expect(rssItems).toHaveLength(2)
    expect(rssItems[0]).toMatchObject({
      kind: "rss.item",
      title: "PostPerch & RSS",
      content: "pre Hello world! Second line. post",
      content_type: "text/plain",
      occurred_at: "2026-12-05T08:00:00.000Z",
      original_url: "https://feed-a.example/articles/1",
      metadata: {
        feed_url: "https://feed-a.example/sub/rss.xml",
        feed_title: "Example Tech Feed",
        categories: ["engineering", "rss"],
      },
    })
    expect(rssItems[1]?.content.endsWith("...")).toBe(true)
    expect(
      Buffer.byteLength(rssItems[1]?.content ?? "", "utf8"),
    ).toBeLessThanOrEqual(100)

    // Oldest-first feed selects the 2 newest entries when maxItems=2.
    const newestTwo = parseFeedXml(OLDEST_FIRST_RSS_XML, {
      feedUrl: "https://oldest.example/rss.xml",
      maxItems: 2,
    })
    expect(newestTwo.map((i) => i.title)).toEqual(["New 3", "Mid 2"])

    // Atom xml:base relative link, empty <summary/> fallback to <content>, and type="xhtml" preserving &lt;b&gt;.
    const atomItems = parseFeedXml(SAMPLE_ATOM_XML, {
      feedUrl: "https://feed-b.example/atom.xml",
    })
    expect(atomItems).toHaveLength(1)
    expect(atomItems[0]).toMatchObject({
      kind: "atom.entry",
      title: "Release v1.0.0",
      content: "Important security patch: use <b> for bold Upgrade now.",
      content_type: "text/plain",
      occurred_at: "2026-12-05T09:30:00.000Z",
      original_url: "https://atom-base.example/blog/releases/v1.0.0",
      metadata: {
        feed_url: "https://feed-b.example/atom.xml",
        feed_title: "Example Atom Releases",
        author: "Alice",
        categories: ["release"],
      },
    })

    // Atom type="text" preserves literal `<...>` and documentBaseUrl resolves relative links after HTTP redirects
    // while keeping external_id and metadata.feed_url anchored to the configured feedUrl.
    const redirectedAtom = parseFeedXml(ATOM_TEXT_AND_REDIRECT_XML, {
      feedUrl: "https://short.example/feed",
      documentBaseUrl: "https://canonical.example/news/atom.xml",
    })
    expect(redirectedAtom).toHaveLength(1)
    expect(redirectedAtom[0]).toMatchObject({
      external_id: buildNamespacedExternalId(
        "https://short.example/feed",
        "text-1",
        "Condition: if a < b and c > d",
        "2026-12-05T10:00:00Z",
      ),
      title: "Condition: if a < b and c > d",
      content: "if a < b and c > d then ok",
      original_url: "https://canonical.example/news/posts/1",
      metadata: {
        feed_url: "https://short.example/feed",
      },
    })

    // Same local guid ("item-1") across two different feed URLs must produce distinct namespaced external_ids.
    expect(rssItems[0]?.external_id).not.toBe(atomItems[0]?.external_id)
    expect(
      buildNamespacedExternalId("https://a.example", "1", "T", undefined),
    ).not.toBe(
      buildNamespacedExternalId("https://b.example", "1", "T", undefined),
    )

    expect(
      stripHtmlToPlainText("<style>.x{}</style><p>Hi &quot;there&quot;</p>"),
    ).toBe('Hi "there"')
    expect(truncatePlainTextUtf8("hello world", 8)).toBe("hello...")

    const cli = parseRssCliOptions([
      "--postperch-url",
      "http://127.0.0.1:3721/mcp",
      "--source-id",
      "rss-main",
      "--feed",
      "https://example.com/rss.xml",
      "--max-items",
      "10",
    ])
    expect(cli.maxItems).toBe(10)
    expect(cli.pollIntervalMs).toBeUndefined()
    expect(() =>
      parseRssCliOptions([
        "--postperch-url",
        "http://127.0.0.1:3721/mcp",
        "--source-id",
        "rss-main",
        "--feed",
        "https://example.com/rss.xml",
        "--once",
        "--poll",
        "1m",
      ]),
    ).toThrow(/Cannot combine --once and --poll/)
  })

  it("decodes RSS titles once while preserving angle brackets, literal &amp;, CDATA, RSS extensions, and dedup IDs", () => {
    const rssWithEntitiesAndExtensions = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"
     xmlns:content="http://purl.org/rss/1.0/modules/content/"
     xmlns:dc="http://purl.org/dc/elements/1.1/"
     xmlns:media="http://search.yahoo.com/mrss/"
     xmlns:atom="http://www.w3.org/2005/Atom">
  <channel>
    <title>C++ &lt;Templates&gt; &amp;amp; RSS</title>
    <atom:link href="https://ext.example/rss.xml" rel="self" type="application/rss+xml" />
    <item>
      <guid isPermaLink="false">rss-ext-1</guid>
      <media:title>Thumbnail Title Must Not Override</media:title>
      <title>Fix &lt;T&gt; and C++ &lt;vector&gt; &amp;amp; a &lt; b &gt; c</title>
      <atom:link rel="enclosure" href="https://cdn.example/preview.png" />
      <link>/posts/1?a=1&amp;b=2</link>
      <pubDate />
      <dc:date>2026-12-05T11:00:00Z</dc:date>
      <dc:creator>Bob &amp; Carol</dc:creator>
      <media:description>Media description ignored</media:description>
      <description />
      <content:encoded><![CDATA[<p>Encoded <b>HTML</b> &amp; body</p>]]></content:encoded>
    </item>
    <item>
      <guid isPermaLink="false">rss-ext-2</guid>
      <title>pre <![CDATA[Fix <T> &amp; &#65;]]> &#38;amp; &#x3C;U&#x3E; &amp;#65;</title>
      <link>https://ext.example/posts/2</link>
      <pubDate>Fri, 05 Dec 2026 10:00:00 GMT</pubDate>
      <description>&lt;p&gt;Escaped &lt;em&gt;summary&lt;/em&gt;&lt;/p&gt;</description>
    </item>
  </channel>
</rss>`

    const feedUrl = "https://ext.example/rss.xml"
    const items = parseFeedXml(rssWithEntitiesAndExtensions, { feedUrl })
    expect(items).toHaveLength(2)
    expect(items[0]).toEqual({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "rss-ext-1",
        "Fix <T> and C++ <vector> &amp; a < b > c",
        "2026-12-05T11:00:00Z",
      ),
      kind: "rss.item",
      title: "Fix <T> and C++ <vector> &amp; a < b > c",
      content: "Encoded HTML & body",
      content_type: "text/plain",
      occurred_at: "2026-12-05T11:00:00.000Z",
      original_url: "https://ext.example/posts/1?a=1&b=2",
      metadata: {
        feed_url: feedUrl,
        feed_title: "C++ <Templates> &amp; RSS",
        author: "Bob & Carol",
      },
    })
    expect(items[1]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "rss-ext-2",
        "pre Fix <T> &amp; &#65; &amp; <U> &#65;",
        "Fri, 05 Dec 2026 10:00:00 GMT",
      ),
      title: "pre Fix <T> &amp; &#65; &amp; <U> &#65;",
      content: "Escaped summary",
      original_url: "https://ext.example/posts/2",
    })
  })

  it("parses default and arbitrary explicit namespace-prefixed Atom 1.0 feeds identically across XHTML/CDATA, links, and xml:base", () => {
    const buildAtomFeed = (prefix?: string): string => {
      const p = prefix ? `${prefix}:` : ""
      const atomXmlns = prefix
        ? `xmlns:${prefix}="http://www.w3.org/2005/Atom"`
        : `xmlns="http://www.w3.org/2005/Atom"`
      const xhtmlDivOpen = prefix
        ? `<xhtml:div xmlns:xhtml="http://www.w3.org/1999/xhtml"><xhtml:script>alert(1)</xhtml:script><xhtml:p>&#20013; &#x1F600; &amp;#65; &nbsp; &amp;nbsp; Important <xhtml:em>security</xhtml:em> patch: use &lt;b&gt; &amp;amp; <![CDATA[<raw> &amp; &#65;]]></xhtml:p><xhtml:p>Upgrade now.</xhtml:p></xhtml:div>`
        : `<div xmlns="http://www.w3.org/1999/xhtml"><script>alert(1)</script><p>&#20013; &#x1F600; &amp;#65; &nbsp; &amp;nbsp; Important <em>security</em> patch: use &lt;b&gt; &amp;amp; <![CDATA[<raw> &amp; &#65;]]></p><p>Upgrade now.</p></div>`

      return `<?xml version="1.0" encoding="UTF-8"?>
<${p}feed ${atomXmlns} xmlns:media="http://search.yahoo.com/mrss/" xml:base="https://atom-base.example/blog/">
  <${p}title>Atom &lt;Releases&gt; &amp;amp; Notes</${p}title>
  <${p}entry xml:base="2026/">
    <${p}id>urn:entry:1</${p}id>
    <media:title>Media Title Ignored</media:title>
    <${p}title type="text">Fix &lt;T&gt; &amp;amp; <![CDATA[<vector> &amp;]]></${p}title>
    <${p}link rel="self" href="self/1" />
    <${p}link rel="alternate" xml:base="releases/" href="v1.0.0?ref=feed&amp;lang=en" />
    <${p}published>2026-12-05T09:30:00Z</${p}published>
    <${p}author><${p}name>Alice</${p}name></${p}author>
    <${p}summary />
    <${p}content type="xhtml">${xhtmlDivOpen}</${p}content>
    <${p}category term="release" />
  </${p}entry>
  <${p}entry>
    <${p}id>urn:entry:2</${p}id>
    <${p}title>HTML Summary Entry</${p}title>
    <${p}link href="posts/2" />
    <${p}updated>2026-12-05T08:00:00Z</${p}updated>
    <${p}author><${p}email>bob@example.com</${p}email></${p}author>
    <${p}summary type="html">pre <![CDATA[<p>Hello <b>Atom</b> &amp; world</p>]]> &lt;p&gt;post&lt;/p&gt;</${p}summary>
  </${p}entry>
  <${p}entry>
    <${p}id>urn:entry:&#45;3</${p}id>
    <${p}title>&#20013; &#x1F600; &amp;#65;</${p}title>
    <${p}link href="reports/3" />
    <${p}published>2026-12-05T07:00:00Z</${p}published>
    <${p}content type="application/xml"><report xmlns="urn:reports"><name>&#20013;</name></report></${p}content>
  </${p}entry>
  <${p}entry>
    <${p}id>urn:entry:4</${p}id>
    <${p}title>Numeric Text &amp; HTML</${p}title>
    <${p}link href="posts/4" />
    <${p}published>2026-12-05T06:00:00Z</${p}published>
    <${p}summary type="text">&#20013; &#x1F600; &amp;#65;</${p}summary>
  </${p}entry>
  <${p}entry>
    <${p}id>urn:entry:5</${p}id>
    <${p}title>Numeric HTML Tags</${p}title>
    <${p}link href="posts/5" />
    <${p}published>2026-12-05T05:00:00Z</${p}published>
    <${p}summary type="html">&#60;b&#62;hello&#60;/b&#62;</${p}summary>
  </${p}entry>
</${p}feed>`
    }

    const feedUrl = "https://feeds.example/atom.xml"
    const defaultParsed = parseFeedXml(buildAtomFeed(), { feedUrl })
    const atomPrefixed = parseFeedXml(buildAtomFeed("atom"), { feedUrl })
    const arbitraryPrefixed = parseFeedXml(buildAtomFeed("custom_ns"), {
      feedUrl,
    })

    expect(defaultParsed).toHaveLength(5)
    expect(defaultParsed[0]).toEqual({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "urn:entry:1",
        "Fix <T> &amp; <vector> &amp;",
        "2026-12-05T09:30:00Z",
      ),
      kind: "atom.entry",
      title: "Fix <T> &amp; <vector> &amp;",
      content:
        "中 😀 &#65; &nbsp; Important security patch: use <b> &amp; <raw> &amp; &#65; Upgrade now.",
      content_type: "text/plain",
      occurred_at: "2026-12-05T09:30:00.000Z",
      original_url:
        "https://atom-base.example/blog/2026/releases/v1.0.0?ref=feed&lang=en",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Atom <Releases> &amp; Notes",
        author: "Alice",
        categories: ["release"],
      },
    })
    expect(defaultParsed[1]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "urn:entry:2",
        "HTML Summary Entry",
        "2026-12-05T08:00:00Z",
      ),
      title: "HTML Summary Entry",
      content: "pre Hello Atom & world post",
      occurred_at: "2026-12-05T08:00:00.000Z",
      original_url: "https://atom-base.example/blog/posts/2",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Atom <Releases> &amp; Notes",
        author: "bob@example.com",
      },
    })
    expect(defaultParsed[2]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "urn:entry:&#45;3",
        "中 😀 &#65;",
        "2026-12-05T07:00:00Z",
      ),
      title: "中 😀 &#65;",
      content: '<report xmlns="urn:reports"><name>中</name></report>',
      occurred_at: "2026-12-05T07:00:00.000Z",
      original_url: "https://atom-base.example/blog/reports/3",
    })
    expect(defaultParsed[3]).toMatchObject({
      title: "Numeric Text & HTML",
      content: "中 😀 &#65;",
    })
    expect(defaultParsed[4]).toMatchObject({
      title: "Numeric HTML Tags",
      content: "hello",
    })

    expect(atomPrefixed).toEqual(defaultParsed)
    expect(arbitraryPrefixed).toEqual(defaultParsed)

    // Non-Atom namespace bound to a prefixed <feed> must be rejected.
    expect(() =>
      parseFeedXml(
        `<x:feed xmlns:x="http://example.com/not-atom"><x:entry><x:title>Nope</x:title></x:entry></x:feed>`,
        { feedUrl },
      ),
    ).toThrow(/Unsupported feed XML format/)
  })

  it("expands Unicode entity names in both titles and stable RSS identifiers", () => {
    const feedUrl = "https://example.org/rss"
    const [item] = parseFeedXml(
      `<!DOCTYPE rss [<!ENTITY 中文 "Post"><!ENTITY café "Perch">]>
      <rss version="2.0"><channel><item><guid>&中文;&café;-1</guid>
      <title>&中文;&café;</title></item></channel></rss>`,
      { feedUrl },
    )
    expect(item).toMatchObject({
      title: "PostPerch",
      external_id: buildNamespacedExternalId(
        feedUrl,
        "PostPerch-1",
        "PostPerch",
        undefined,
      ),
    })
  })

  it.each([
    [501, 1],
    [500, 101],
  ])("budgets only growth for %i items with entity size %i", (count, size) => {
    const value = "x".repeat(size)
    const items = Array.from(
      { length: count },
      (_, i) => `<item><guid>&demo;-${i}</guid><title>&demo;</title></item>`,
    ).join("")
    const feed = `<!DOCTYPE rss [<!ENTITY demo "${value}">]>
    <rss version="2.0"><channel>${items}</channel></rss>`
    const parsed = parseFeedXml(feed, {
      feedUrl: "https://example.org/rss",
      maxItems: count,
    })
    expect(parsed).toHaveLength(count)
    expect(parsed.at(-1)?.title).toBe(value)
  })

  it("derives repeatable fallback IDs from distinct corrected titles on the same date", () => {
    const items = ["T", "U"]
      .map(
        (name) =>
          `<item><title>Fix &lt;${name}&gt;</title><pubDate>Sun, 13 Dec 2026 00:00:00 GMT</pubDate></item>`,
      )
      .join("")
    const feed = `<rss version="2.0"><channel>${items}</channel></rss>`
    const ids = () =>
      parseFeedXml(feed, { feedUrl: "https://example.org/rss" }).map(
        (item) => item.external_id,
      )
    const first = ids()
    expect(new Set(first).size).toBe(2)
    expect(ids()).toEqual(first)
  })

  it("preserves legacy explicit-ID deduplication and bounded DOCTYPE internal entities", () => {
    const feedUrl = "https://doctype.example/rss.xml"
    const rssWithDoctypeAndLegacyIds = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE rss [<!ENTITY demo "PostPerch">]>
<rss version="2.0">
  <channel>
    <title>&demo; Feed</title>
    <item>
      <guid>abc&#45;1</guid>
      <title>&demo;</title>
      <link>https://doctype.example/items/1</link>
      <description>&lt;p&gt;&demo; body&lt;/p&gt;</description>
    </item>
    <item>
      <guid>&demo;-2</guid>
      <title>&demo; <![CDATA[&demo;]]></title>
      <link>https://doctype.example/items/2</link>
      <description>plain</description>
    </item>
    <item>
      <title>Link fallback ID</title>
      <link>https://doctype.example/a&#45;3</link>
      <description>no guid</description>
    </item>
  </channel>
</rss>`

    const items = parseFeedXml(rssWithDoctypeAndLegacyIds, { feedUrl })
    expect(items).toHaveLength(3)
    expect(items[0]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "abc&#45;1",
        "PostPerch",
        undefined,
      ),
      title: "PostPerch",
      content: "PostPerch body",
      metadata: {
        feed_url: feedUrl,
        feed_title: "PostPerch Feed",
      },
    })
    expect(items[1]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "PostPerch-2",
        "PostPerch &demo;",
        undefined,
      ),
      title: "PostPerch &demo;",
    })
    expect(items[2]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "https://doctype.example/a&#45;3",
        "Link fallback ID",
        undefined,
      ),
      original_url: "https://doctype.example/a-3",
    })

    // Built-in fast-xml-parser entity size limit and expanded-length budget must stay enforced.
    const oversizedEntityRss = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE rss [<!ENTITY bomb "${"x".repeat(20_000)}">]>
<rss version="2.0"><channel><item><title>&bomb;</title></item></channel></rss>`
    expect(() => parseFeedXml(oversizedEntityRss, { feedUrl })).toThrow(
      /exceeds maximum allowed size/i,
    )

    const expandedBombRss = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE rss [<!ENTITY chunk "${"x".repeat(5_000)}">]>
<rss version="2.0"><channel><item><title>${"&chunk;".repeat(25)}</title></item></channel></rss>`
    expect(() => parseFeedXml(expandedBombRss, { feedUrl })).toThrow(
      /Expanded entity length exceeded limit/i,
    )

    // RSS <link> must keep resolving against itemBase (ignoring xml:base on <link>) to preserve dedup keys.
    const rssLinkXmlBaseFeedUrl = "https://e.org/rss"
    const rssLinkXmlBaseItems = parseFeedXml(
      `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>RSS Base Compat</title>
    <item>
      <title>Link Base Item</title>
      <link xml:base="https://other.org/">article</link>
      <description>body</description>
    </item>
  </channel>
</rss>`,
      { feedUrl: rssLinkXmlBaseFeedUrl },
    )
    expect(rssLinkXmlBaseItems).toHaveLength(1)
    expect(rssLinkXmlBaseItems[0]).toMatchObject({
      external_id: buildNamespacedExternalId(
        rssLinkXmlBaseFeedUrl,
        "https://e.org/article",
        "Link Base Item",
        undefined,
      ),
      original_url: "https://e.org/article",
    })
  })

  it("decodes numeric character references in RSS URLs, xml:base, and metadata while preserving legacy external_id keys", () => {
    const feedUrl = "https://example.org/rss.xml"
    const rssXml = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <channel xml:base="https://rss-base.example/feed&#45;root/">
    <title>Numeric RSS Feed</title>
    <item>
      <guid>rss&#45;id&#45;1</guid>
      <title>Guid Item</title>
      <link>https://example.org/a&#45;3</link>
      <pubDate>Fri, 05 Dec 2026 08&#58;00&#58;00 GMT</pubDate>
      <author>Ren&#233;</author>
      <category>C&#43;&#43;</category>
      <description>body 1</description>
    </item>
    <item xml:base="dir&#45;1/">
      <title>Link Fallback With Base</title>
      <link>post&#45;2?a=1&#38;b=2</link>
      <dc:date>2026&#45;12&#45;05T11&#58;00&#58;00Z</dc:date>
      <dc:creator>&#20013;&#25991;</dc:creator>
      <category>C&#x2B;&#x2b;</category>
      <description>body 2</description>
    </item>
    <item>
      <title>Title Date Fallback</title>
      <pubDate>Fri, 05 Dec 2026 07&#58;00&#58;00 GMT</pubDate>
      <description>body 3</description>
    </item>
    <item>
      <guid>rss-escaped-4</guid>
      <title>Escaped And CDATA</title>
      <link>https://example.org/a&amp;#45;4</link>
      <author><![CDATA[Ren&#233;]]></author>
      <category>C&amp;#43;&#43;</category>
      <description>body 4</description>
    </item>
    <item>
      <guid>rss-unsafe-5</guid>
      <title>Numeric Unsafe Scheme</title>
      <link>&#106;avascript:alert(1)</link>
      <description>body 5</description>
    </item>
  </channel>
</rss>`

    const items = parseFeedXml(rssXml, { feedUrl })
    expect(items).toHaveLength(5)

    const byTitle = new Map(items.map((item) => [item.title, item]))
    expect(byTitle.get("Guid Item")).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "rss&#45;id&#45;1",
        "Guid Item",
        "Fri, 05 Dec 2026 08&#58;00&#58;00 GMT",
      ),
      original_url: "https://example.org/a-3",
      occurred_at: "2026-12-05T08:00:00.000Z",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Numeric RSS Feed",
        author: "René",
        categories: ["C++"],
      },
    })

    expect(byTitle.get("Link Fallback With Base")).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "https://rss-base.example/post&#45;2?a=1&#38;b=2",
        "Link Fallback With Base",
        "2026&#45;12&#45;05T11&#58;00&#58;00Z",
      ),
      original_url: "https://rss-base.example/feed-root/dir-1/post-2?a=1&b=2",
      occurred_at: "2026-12-05T11:00:00.000Z",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Numeric RSS Feed",
        author: "中文",
        categories: ["C++"],
      },
    })

    expect(byTitle.get("Title Date Fallback")).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        undefined,
        "Title Date Fallback",
        "Fri, 05 Dec 2026 07&#58;00&#58;00 GMT",
      ),
      occurred_at: "2026-12-05T07:00:00.000Z",
    })

    expect(byTitle.get("Escaped And CDATA")).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "rss-escaped-4",
        "Escaped And CDATA",
        undefined,
      ),
      original_url: "https://example.org/a&#45;4",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Numeric RSS Feed",
        author: "Ren&#233;",
        categories: ["C&#43;+"],
      },
    })

    expect(byTitle.get("Numeric Unsafe Scheme")?.original_url).toBeUndefined()
  })

  it("decodes numeric character references in Atom attributes, xml:base, metadata, and namespaces while preserving legacy external_id keys", () => {
    const buildNumericAtom = (prefix?: string, numericNs = false): string => {
      const p = prefix ? `${prefix}:` : ""
      const atomUri = numericNs
        ? "http://www.w3.org/2005/&#65;tom"
        : "http://www.w3.org/2005/Atom"
      const atomXmlns = prefix
        ? `xmlns:${prefix}="${atomUri}"`
        : `xmlns="${atomUri}"`

      return `<?xml version="1.0" encoding="UTF-8"?>
<${p}feed ${atomXmlns} xml:base="https://atom-base.example/blog&#45;1/">
  <${p}title>Numeric Atom Feed</${p}title>
  <${p}entry xml:base="2026&#45;12/">
    <${p}id>urn:entry:&#45;1</${p}id>
    <${p}title>Atom Id Entry</${p}title>
    <${p}link rel="self" href="self/1" />
    <${p}link rel="altern&#97;te" xml:base="posts&#45;dir/" href="item&#45;1?a=1&#38;b=2" />
    <${p}published>2026&#45;12&#45;05T09&#58;30&#58;00Z</${p}published>
    <${p}author><${p}name>Ren&#233;</${p}name></${p}author>
    <${p}category term="C&#43;&#43;" />
    <${p}summary type="&#104;tml">&lt;p&gt;Body &lt;b&gt;bold&lt;/b&gt;&lt;/p&gt;</${p}summary>
  </${p}entry>
  <${p}entry>
    <${p}title>Atom Link Fallback</${p}title>
    <${p}link rel="enclosure" href="https://cdn.example/file.bin" />
    <${p}link rel="altern&#97;te" href="https://example.org/post&#45;2?a=1&#38;b=2" />
    <${p}updated>2026&#45;12&#45;05T08&#58;00&#58;00Z</${p}updated>
    <${p}author><${p}email>&#20013;&#25991;@example.org</${p}email></${p}author>
    <${p}category>C&#43;&#43;</${p}category>
  </${p}entry>
  <${p}entry>
    <${p}title type="&#104;tml">&lt;b&gt;Title&lt;/b&gt;</${p}title>
    <${p}published>2026&#45;12&#45;05T07&#58;00&#58;00Z</${p}published>
  </${p}entry>
  <${p}entry>
    <${p}title>Port Numeric Fallback</${p}title>
    <${p}link href="https://example.org:&#56;080/p" />
    <${p}published>2026&#45;12&#45;05T06&#58;00&#58;00Z</${p}published>
  </${p}entry>
</${p}feed>`
    }

    const feedUrl = "https://feeds.example/numeric-atom.xml"
    const defaultParsed = parseFeedXml(buildNumericAtom(), { feedUrl })
    const prefixedNumericNs = parseFeedXml(buildNumericAtom("atom", true), {
      feedUrl,
    })

    expect(defaultParsed).toHaveLength(4)
    expect(defaultParsed[0]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "urn:entry:&#45;1",
        "Atom Id Entry",
        "2026&#45;12&#45;05T09&#58;30&#58;00Z",
      ),
      title: "Atom Id Entry",
      content: "Body bold",
      occurred_at: "2026-12-05T09:30:00.000Z",
      original_url:
        "https://atom-base.example/blog-1/2026-12/posts-dir/item-1?a=1&b=2",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Numeric Atom Feed",
        author: "René",
        categories: ["C++"],
      },
    })
    expect(defaultParsed[1]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        "https://cdn.example/file.bin",
        "Atom Link Fallback",
        "2026&#45;12&#45;05T08&#58;00&#58;00Z",
      ),
      occurred_at: "2026-12-05T08:00:00.000Z",
      original_url: "https://example.org/post-2?a=1&b=2",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Numeric Atom Feed",
        author: "中文@example.org",
        categories: ["C++"],
      },
    })
    expect(defaultParsed[2]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        undefined,
        "<b>Title</b>",
        "2026&#45;12&#45;05T07&#58;00&#58;00Z",
      ),
      title: "Title",
      occurred_at: "2026-12-05T07:00:00.000Z",
    })
    expect(defaultParsed[3]).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        undefined,
        "Port Numeric Fallback",
        "2026&#45;12&#45;05T06&#58;00&#58;00Z",
      ),
      original_url: "https://example.org:8080/p",
      occurred_at: "2026-12-05T06:00:00.000Z",
    })

    expect(prefixedNumericNs).toEqual(defaultParsed)

    // Escaped literal in xmlns must not be double-decoded into the Atom namespace.
    expect(() =>
      parseFeedXml(
        `<x:feed xmlns:x="http://www.w3.org/2005/&amp;#65;tom"><x:entry><x:title>Nope</x:title></x:entry></x:feed>`,
        { feedUrl },
      ),
    ).toThrow(/Unsupported feed XML format/)
  })

  it("preserves legacy external_id selection under mixed numeric-reference namespaces while decoding visible fields and newly recognized entries", () => {
    const feedUrl = "https://example.org/feed"

    const mixedAtomXml = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:a="http://www.w3.org/2005/&#65;tom">
  <title>Mixed Atom</title>
  <entry>
    <a:id>urn:post:1</a:id>
    <title>T</title>
    <link href="/p" />
    <a:published>2026&#45;12&#45;05T09&#58;30&#58;00Z</a:published>
    <a:author><a:name>Ren&#233;</a:name></a:author>
    <a:category term="C&#43;&#43;" />
  </entry>
  <entry>
    <title>Mixed Link Selection</title>
    <a:link rel="alternate" href="/alt&#45;1" />
    <link href="/legacy" />
  </entry>
  <entry>
    <a:title>Prefixed Only Title</a:title>
    <a:published>2026-12-05T10:00:00Z</a:published>
  </entry>
  <a:entry>
    <a:id>urn:post:2</a:id>
    <a:title>Newly Recognized Entry</a:title>
    <a:link href="/new&#45;2" />
    <a:published>2026-12-05T08:00:00Z</a:published>
  </a:entry>
</feed>`

    const atomItems = parseFeedXml(mixedAtomXml, { feedUrl })
    expect(atomItems).toHaveLength(4)
    const atomByTitle = new Map(atomItems.map((item) => [item.title, item]))
    expect(atomByTitle.get("T")).toMatchObject({
      external_id: "09157359a856:https://example.org/p",
      original_url: "https://example.org/p",
      occurred_at: "2026-12-05T09:30:00.000Z",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Mixed Atom",
        author: "René",
        categories: ["C++"],
      },
    })
    expect(atomByTitle.get("Mixed Link Selection")).toMatchObject({
      external_id: "09157359a856:https://example.org/legacy",
      original_url: "https://example.org/alt-1",
    })
    expect(atomByTitle.get("Prefixed Only Title")).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        undefined,
        "Untitled",
        undefined,
      ),
      occurred_at: "2026-12-05T10:00:00.000Z",
    })
    expect(atomByTitle.get("Newly Recognized Entry")).toMatchObject({
      external_id: "09157359a856:urn:post:2",
      original_url: "https://example.org/new-2",
      occurred_at: "2026-12-05T08:00:00.000Z",
    })

    const mixedRssXml = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:d="http://purl.org/dc/elements/1.&#49;/" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <channel>
    <title>Mixed RSS</title>
    <item>
      <title>T</title>
      <d:date>2026-12-05T00:00:00Z</d:date>
      <d:creator>Ren&#233;</d:creator>
    </item>
    <item>
      <title>Both Dates</title>
      <d:date>2026-12-05T12:00:00Z</d:date>
      <dc:date>2026-12-05T00:00:00Z</dc:date>
    </item>
  </channel>
</rss>`

    const rssItems = parseFeedXml(mixedRssXml, { feedUrl })
    expect(rssItems).toHaveLength(2)
    const rssByTitle = new Map(rssItems.map((item) => [item.title, item]))
    expect(rssByTitle.get("T")).toMatchObject({
      external_id: "09157359a856:0ab55563687761cd",
      occurred_at: "2026-12-05T00:00:00.000Z",
      metadata: {
        feed_url: feedUrl,
        feed_title: "Mixed RSS",
        author: "René",
      },
    })
    expect(rssByTitle.get("Both Dates")).toMatchObject({
      external_id: buildNamespacedExternalId(
        feedUrl,
        undefined,
        "Both Dates",
        "2026-12-05T00:00:00Z",
      ),
      occurred_at: "2026-12-05T12:00:00.000Z",
    })
  })

  it("charges DOCTYPE expansion growth once on dual-decoded links and still enforces the expansion cap", () => {
    const feedUrl = "https://budget.example/rss.xml"
    const chunk = "x".repeat(5_000)
    const buildFeed = (count: number): string => {
      const items = Array.from(
        { length: count },
        (_, i) =>
          `<item><title>Item ${i}</title><link>https://budget.example/&chunk;/${i}</link></item>`,
      ).join("")
      return `<!DOCTYPE rss [<!ENTITY chunk "${chunk}">]><rss version="2.0"><channel>${items}</channel></rss>`
    }

    // 20 * (5000 - 7) = 99,860 <= 100,000 must succeed without double-counting dual decoding.
    const withinBudget = parseFeedXml(buildFeed(20), { feedUrl, maxItems: 20 })
    expect(withinBudget).toHaveLength(20)
    expect(withinBudget[0]?.original_url).toBe(
      `https://budget.example/${chunk}/0`,
    )

    // 21 * (5000 - 7) = 104,853 > 100,000 must still fail.
    expect(() =>
      parseFeedXml(buildFeed(21), { feedUrl, maxItems: 21 }),
    ).toThrow(/Expanded entity length exceeded limit/i)
  })
})

describe("@postperch/rss-source integration against PostPerch HTTP gateway", () => {
  const cleanups: Array<() => Promise<void>> = []

  afterEach(async () => {
    while (cleanups.length > 0) {
      const fn = cleanups.pop()
      if (fn) {
        await fn()
      }
    }
  })

  it("ingests RSS + Atom, skips on 304 after full success, does not cache ETag on failure, and tolerates transient gateway outage", async () => {
    let rssHits = 0
    const seenUserAgents = new Set<string>()
    const feedServer: HttpServer = createServer((req, res) => {
      if (typeof req.headers["user-agent"] === "string") {
        seenUserAgents.add(req.headers["user-agent"])
      }
      if (req.url === "/rss.xml") {
        rssHits += 1
        if (req.headers["if-none-match"] === '"rss-etag-v1"') {
          res.writeHead(304)
          res.end()
          return
        }
        res.writeHead(200, {
          "Content-Type": "application/rss+xml; charset=utf-8",
          "ETag": '"rss-etag-v1"',
        })
        res.end(SAMPLE_RSS_XML)
        return
      }
      if (req.url === "/atom.xml") {
        res.writeHead(200, {
          "Content-Type": "application/atom+xml; charset=utf-8",
        })
        res.end(SAMPLE_ATOM_XML)
        return
      }
      if (req.url === "/redirect-feed") {
        res.writeHead(302, { Location: "/nested/atom-text.xml" })
        res.end()
        return
      }
      if (req.url === "/nested/atom-text.xml") {
        res.writeHead(200, {
          "Content-Type": "application/atom+xml; charset=utf-8",
        })
        res.end(ATOM_TEXT_AND_REDIRECT_XML)
        return
      }
      res.writeHead(404)
      res.end("not found")
    })
    await new Promise<void>((resolveListen) =>
      feedServer.listen(0, "127.0.0.1", () => resolveListen()),
    )
    const feedPort = (feedServer.address() as AddressInfo).port
    const rssUrl = `http://127.0.0.1:${feedPort}/rss.xml`
    const atomUrl = `http://127.0.0.1:${feedPort}/atom.xml`
    cleanups.push(
      () =>
        new Promise<void>((resolveClose) => {
          feedServer.close(() => resolveClose())
          feedServer.closeAllConnections()
        }),
    )

    const dir = mkdtempSync(join(tmpdir(), "postperch-rss-test-"))
    const dbPath = join(dir, "db.sqlite")
    const configPath = join(dir, "config.json")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: [{ source_id: "rss-feeds" }],
        targets: [],
        lease_ttl: "10s",
      }),
    )

    const gateway = await startCoreGateway(configPath, dbPath)
    cleanups.push(async () => {
      await gateway.stop()
      rmSync(dir, { recursive: true, force: true })
    })

    // 1. Failing ingest (unconfigured source_id) MUST NOT cache ETag!
    const failingSyncer = new RssSourceSyncer({
      postperchUrl: gateway.url,
      sourceId: "not-configured",
      feeds: [rssUrl],
      maxItems: 2,
      logger: () => {},
    })
    const failRun1 = await failingSyncer.syncOnce()
    expect(failRun1.errors).toBe(2)
    expect(failRun1.skippedNotModified).toBe(0)
    const failRun2 = await failingSyncer.syncOnce()
    // If ETag had been cached prematurely, run 2 would have gotten 304 and errors=0!
    expect(failRun2.skippedNotModified).toBe(0)
    expect(failRun2.errors).toBe(2)

    // 2. Valid syncer ingests 2 RSS + 1 Atom = 3 messages, then gets 304 on 2nd run.
    rssHits = 0
    const syncer = new RssSourceSyncer({
      postperchUrl: gateway.url,
      sourceId: "rss-feeds",
      feeds: [rssUrl, atomUrl],
      maxItems: 2,
      logger: () => {},
    })

    const first = await syncer.syncOnce()
    expect(first).toEqual({
      feedsChecked: 2,
      skippedNotModified: 0,
      created: 3,
      deduplicated: 0,
      errors: 0,
    })

    const second = await syncer.syncOnce()
    expect(second).toEqual({
      feedsChecked: 2,
      skippedNotModified: 1,
      created: 0,
      deduplicated: 1,
      errors: 0,
    })
    expect(rssHits).toBe(2)
    const pkg = JSON.parse(
      readFileSync(new URL("../package.json", import.meta.url), "utf8"),
    ) as { version: string }
    expect([...seenUserAgents]).toEqual([`PostPerch-RSS-Source/${pkg.version}`])

    // 3. Fresh stateless syncer deduplicates all 3 cleanly.
    const restartedSyncer = new RssSourceSyncer({
      postperchUrl: gateway.url,
      sourceId: "rss-feeds",
      feeds: [rssUrl, atomUrl],
      maxItems: 2,
      logger: () => {},
    })
    const third = await restartedSyncer.syncOnce()
    expect(third).toEqual({
      feedsChecked: 2,
      skippedNotModified: 0,
      created: 0,
      deduplicated: 3,
      errors: 0,
    })

    // 4. Transient gateway outage returns errors > 0 without throwing (so --poll stays alive).
    const downSyncer = new RssSourceSyncer({
      postperchUrl: "http://127.0.0.1:1/mcp",
      sourceId: "rss-feeds",
      feeds: [rssUrl],
      logger: () => {},
    })
    const downSummary = await downSyncer.syncOnce()
    expect(downSummary.errors).toBeGreaterThan(0)

    // 5. Redirected feed resolves relative links against final response.url while preserving configured feedUrl namespace.
    const redirectUrl = `http://127.0.0.1:${feedPort}/redirect-feed`
    const redirectSyncer = new RssSourceSyncer({
      postperchUrl: gateway.url,
      sourceId: "rss-feeds",
      feeds: [redirectUrl],
      logger: () => {},
    })
    const redirectSummary = await redirectSyncer.syncOnce()
    expect(redirectSummary).toEqual({
      feedsChecked: 1,
      skippedNotModified: 0,
      created: 1,
      deduplicated: 0,
      errors: 0,
    })

    const client = new Client({ name: "rss-verify", version: "0.3.0" })
    const transport = new StreamableHTTPClientTransport(new URL(gateway.url))
    await client.connect(transport)
    cleanups.push(async () => {
      await client.close()
      await transport.close()
    })
    const listRes = await client.callTool({
      name: "message_list",
      arguments: { source_id: "rss-feeds", limit: 20 },
    })
    const parsed = listRes.structuredContent as {
      messages: Array<{
        id: string
        title: string
        original_url?: string
        metadata?: { feed_url?: string }
      }>
    }
    expect(parsed.messages).toHaveLength(4)
    const redirectedMsg = parsed.messages.find(
      (m) => m.title === "Condition: if a < b and c > d",
    )
    expect(redirectedMsg).toMatchObject({
      original_url: `http://127.0.0.1:${feedPort}/nested/posts/1`,
      metadata: { feed_url: redirectUrl },
    })
  })
})
