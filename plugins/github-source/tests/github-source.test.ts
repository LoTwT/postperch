import { type ChildProcess, spawn } from "node:child_process"
import {
  mkdtempSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
} from "node:fs"
import { hostname, tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import { afterEach, describe, expect, it } from "vitest"
import {
  buildStableExternalId,
  CheckpointLockError,
  CheckpointStore,
  formatGitHubMessage,
  type GitHubLogRecord,
  GitHubRequestError,
  GitHubSourceSyncer,
  parseGitHubCliOptions,
  parseIssueItem,
  parseNextLinkUrl,
  parsePullRequestItem,
  parseRepoSpec,
  validateGitHubApiUrl,
} from "../src/index.js"

const CORE_CLI = resolve(import.meta.dirname, "../../../dist/cli.js")

interface StoredMessage {
  id: string
  source_id: string
  external_id: string
  kind: string
  title: string
  content: string
  content_type: string
  original_url?: string
  triage_status: string
  triaged_by?: string | null
  summary?: string | null
  metadata?: Record<string, unknown>
}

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

async function withMcpClient<T>(
  gatewayUrl: string,
  fn: (client: Client) => Promise<T>,
): Promise<T> {
  const client = new Client({ name: "gh-test-inspector", version: "0.0.1" })
  const transport = new StreamableHTTPClientTransport(new URL(gatewayUrl))
  await client.connect(transport)
  try {
    return await fn(client)
  } finally {
    await transport.terminateSession().catch(() => {})
    await Promise.allSettled([client.close(), transport.close()])
  }
}

async function listAllMessages(
  gatewayUrl: string,
  sourceId: string,
): Promise<StoredMessage[]> {
  return withMcpClient(gatewayUrl, async (client) => {
    const res = await client.callTool({
      name: "message_list",
      arguments: { source_id: sourceId, limit: 100 },
    })
    const payload = res.structuredContent as { messages: StoredMessage[] }
    return payload.messages
  })
}

async function triageMessage(
  gatewayUrl: string,
  messageId: string,
  status: "triaged" | "archived" | "dismissed",
  summary: string,
): Promise<void> {
  await withMcpClient(gatewayUrl, async (client) => {
    const res = await client.callTool({
      name: "message_triage",
      arguments: {
        message_id: messageId,
        actor: "human",
        triage_status: status,
        summary,
      },
    })
    if (res.isError) {
      throw new Error(`message_triage failed: ${JSON.stringify(res)}`)
    }
  })
}

function fetchInputToUrlString(input: string | URL | Request): string {
  if (typeof input === "string") {
    return input
  }
  if (input instanceof URL) {
    return input.href
  }
  return input.url
}

function jsonResponse(
  body: unknown,
  init: { status?: number; headers?: Record<string, string> } = {},
): Response {
  return new Response(JSON.stringify(body), {
    status: init.status ?? 200,
    headers: {
      "content-type": "application/json; charset=utf-8",
      ...init.headers,
    },
  })
}

function makeIssue(
  number: number,
  overrides: Record<string, unknown> = {},
): Record<string, unknown> {
  return {
    number,
    state: "open",
    state_reason: null,
    title: `Issue ${String(number)}`,
    body: `Body for issue ${String(number)}`,
    user: { login: "alice" },
    created_at: "2026-12-14T00:00:00Z",
    updated_at: "2026-12-14T01:00:00Z",
    html_url: `https://github.com/acme/app/issues/${String(number)}`,
    ...overrides,
  }
}

function makePr(
  number: number,
  overrides: Record<string, unknown> = {},
): Record<string, unknown> {
  return {
    number,
    state: "open",
    draft: false,
    merged_at: null,
    title: `PR ${String(number)}`,
    body: `Body for PR ${String(number)}`,
    user: { login: "bob" },
    requested_reviewers: [],
    requested_teams: [],
    created_at: "2026-12-14T00:00:00Z",
    updated_at: "2026-12-14T01:00:00Z",
    html_url: `https://github.com/acme/app/pull/${String(number)}`,
    ...overrides,
  }
}

describe("@postperch/github-source security, CLI, formatting, and checkpoint invariants", () => {
  const tempDirs: string[] = []

  afterEach(() => {
    while (tempDirs.length > 0) {
      const dir = tempDirs.pop()
      if (dir !== undefined) {
        rmSync(dir, { recursive: true, force: true })
      }
    }
  })

  it("validates CLI options, forbids --token CLI arg, and requires token when --allow-private is enabled", () => {
    expect(() =>
      parseGitHubCliOptions([
        "--postperch-url",
        "http://127.0.0.1:3721/mcp",
        "--source-id",
        "gh-main",
        "--repo",
        "acme/app",
        "--state-file",
        "/tmp/state.json",
        "--token",
        "ghp_should_be_rejected",
      ]),
    ).toThrow(/forbidden/i)

    expect(() =>
      parseGitHubCliOptions(
        [
          "--postperch-url",
          "http://127.0.0.1:3721/mcp",
          "--source-id",
          "gh-priv",
          "--repo",
          "acme/secret",
          "--state-file",
          "/tmp/state.json",
          "--allow-private",
        ],
        {},
      ),
    ).toThrow(/requires a non-empty GitHub token/i)

    expect(() =>
      parseGitHubCliOptions([
        "--postperch-url",
        "http://127.0.0.1:3721/mcp",
        "--source-id",
        "gh-main",
        "--repo",
        "acme/app",
        "--state-file",
        "/tmp/state.json",
        "--once",
        "--poll",
        "1m",
      ]),
    ).toThrow(/Cannot combine --once and --poll/)

    expect(() =>
      parseGitHubCliOptions([
        "--postperch-url",
        "http://127.0.0.1:3721/mcp",
        "--source-id",
        "gh-main",
        "--repo",
        "https://github.com/acme/app",
        "--state-file",
        "/tmp/state.json",
      ]),
    ).toThrow(/Invalid repository/)

    const parsed = parseGitHubCliOptions(
      [
        "--postperch-url",
        "http://127.0.0.1:3721/mcp",
        "--source-id",
        "gh-priv",
        "--repo",
        "Acme/Secret",
        "--repo",
        "acme/secret",
        "--state-file",
        "/tmp/gh-priv.json",
        "--token-env",
        "CUSTOM_GH_TOKEN",
        "--allow-private",
        "--initial-lookback",
        "7d",
        "--overlap",
        "30s",
        "--per-page",
        "50",
        "--max-pages-per-stream",
        "3",
      ],
      { CUSTOM_GH_TOKEN: "github_pat_example_value" },
    )
    expect(parsed.repos).toEqual(["Acme/Secret"])
    expect(parsed.token).toBe("github_pat_example_value")
    expect(parsed.allowPrivate).toBe(true)
    expect(parsed.initialLookbackMs).toBe(7 * 86_400_000)
    expect(parsed.overlapMs).toBe(30_000)
    expect(parsed.perPage).toBe(50)
    expect(parsed.maxPagesPerStream).toBe(3)
  })

  it("validates api.github.com URLs and Link pagination targets strictly", () => {
    const spec = parseRepoSpec("Acme/App")
    const currentUrl =
      "https://api.github.com/repos/Acme/App/issues?state=all&sort=updated&direction=asc&per_page=2&page=1"

    expect(
      parseNextLinkUrl(
        `<https://api.github.com/repos/Acme/App/issues?page=2>; rel="next", <https://api.github.com/repos/Acme/App/issues?page=5>; rel="last"`,
        currentUrl,
        { spec, repoId: 9001, stream: "issues" },
      ),
    ).toBe("https://api.github.com/repos/Acme/App/issues?page=2")

    expect(
      parseNextLinkUrl(
        `<https://api.github.com/repositories/9001/issues?page=2>; rel="next"`,
        currentUrl,
        { spec, repoId: 9001, stream: "issues" },
      ),
    ).toBe("https://api.github.com/repositories/9001/issues?page=2")

    const badUrls = [
      "http://api.github.com/repos/Acme/App/issues?page=2",
      "https://evil.example/repos/Acme/App/issues?page=2",
      "https://api.github.com:8443/repos/Acme/App/issues?page=2",
      "https://user:pass@api.github.com/repos/Acme/App/issues?page=2",
      "https://api.github.com/repos/other/repo/issues?page=2",
      "https://api.github.com/repositories/9999/issues?page=2",
      "https://api.github.com/repos/Acme/App/pulls?page=2",
      "https://api.github.com/repos/Acme/App/issues/../pulls?page=2",
      "https://api.github.com/repos/Acme/App/issues/%2e%2e/pulls?page=2",
      currentUrl,
    ]
    for (const bad of badUrls) {
      expect(() =>
        parseNextLinkUrl(`<${bad}>; rel="next"`, currentUrl, {
          spec,
          repoId: 9001,
          stream: "issues",
        }),
      ).toThrow(GitHubRequestError)
    }

    expect(() =>
      validateGitHubApiUrl(
        "https://api.github.com/repos/Acme/App/issues#frag",
        { spec, repoId: 9001, stream: "issues" },
      ),
    ).toThrow(GitHubRequestError)
  })

  it("formats title and plain-text first line with private badge, repo#num, type, status, author, change, and safe URL", () => {
    const spec = parseRepoSpec("Acme/Secret")
    const pr = parsePullRequestItem(
      makePr(18, {
        draft: true,
        title: "Harden\nparser\tlogic",
        user: { login: "alice" },
        requested_reviewers: [{ login: "Carol" }, { login: "bob" }],
        requested_teams: [{ slug: "Security" }],
        // Malicious html_url must be discarded and replaced by canonical safe github.com URL.
        html_url: "javascript:alert(1)",
        body: "Line one\r\n" + "X".repeat(600),
      }),
    )

    const msg = formatGitHubMessage({
      spec,
      canonicalFullName: "Acme/Secret",
      isPrivate: true,
      item: pr,
      prevSnapshot: undefined,
      seq: 1,
      maxContentBytes: 512,
    })

    expect(msg.kind).toBe("github.pull_request")
    expect(msg.content_type).toBe("text/plain")
    expect(msg.original_url).toBe("https://github.com/Acme/Secret/pull/18")
    expect(msg.title).toContain("[私有]")
    expect(msg.title).toContain("Acme/Secret#18")
    expect(msg.title).toContain("[PR/draft]")
    expect(msg.title).toContain("@bob")
    expect(msg.title).toContain("@carol")
    expect(msg.title).toContain("team:security")

    const firstLine = msg.content.split("\n")[0] ?? ""
    expect(firstLine).toContain("[私有仓库]")
    expect(firstLine).toContain("Acme/Secret#18")
    expect(firstLine).toContain("PR")
    expect(firstLine).toContain("状态: draft")
    expect(firstLine).toContain("作者: @alice")
    expect(firstLine).toContain("变化:")
    expect(firstLine).toContain("链接: https://github.com/Acme/Secret/pull/18")
    expect(Buffer.byteLength(msg.content, "utf8")).toBeLessThanOrEqual(512)

    // Stable external_id ignores reviewer list order and casing.
    const prReordered = parsePullRequestItem(
      makePr(18, {
        draft: true,
        requested_reviewers: [{ login: "bob" }, { login: "CAROL" }],
        requested_teams: [{ slug: "security" }],
      }),
    )
    expect(buildStableExternalId(spec.key, "pr", 18, 1, pr.snapshot)).toBe(
      buildStableExternalId(spec.key, "pr", 18, 1, prReordered.snapshot),
    )

    // Issue transitions render reopen clearly.
    const closedIssue = parseIssueItem(
      makeIssue(7, { state: "closed", state_reason: "completed" }),
    )
    const reopenedIssue = parseIssueItem(
      makeIssue(7, { state: "open", state_reason: "reopened" }),
    )
    const reopenedMsg = formatGitHubMessage({
      spec,
      canonicalFullName: "Acme/Secret",
      isPrivate: false,
      item: reopenedIssue,
      prevSnapshot: closedIssue.snapshot,
      seq: 3,
    })
    expect(reopenedMsg.title).not.toContain("[私有]")
    expect(reopenedMsg.title).toContain("已重新打开")
    expect(reopenedMsg.content.split("\n")[0]).toContain("[公开仓库]")
  })

  it("enforces 0600 permissions, exclusive single-writer lock, stale dead-PID lock recovery, atomic save, and source_id binding", () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-gh-state-"))
    tempDirs.push(dir)
    const stateFile = join(dir, "nested", "state.json")

    const store = new CheckpointStore(stateFile, "gh-instance-1")
    const lock1 = store.acquireLock()
    try {
      // Concurrent writer in same process must be rejected immediately.
      expect(() => store.acquireLock()).toThrow(CheckpointLockError)

      const state = store.load()
      state.repos["acme/app"] = {
        issues: {
          watermark: "2026-12-14T01:00:00.000Z",
          consecutive_errors: 0,
        },
        pulls: { consecutive_errors: 0 },
        items: {},
      }
      store.saveAtomic(state)

      const fileMode = statSync(stateFile).mode & 0o777
      const lockMode = statSync(store.lockFilePath).mode & 0o777
      expect(fileMode).toBe(0o600)
      expect(lockMode).toBe(0o600)
    } finally {
      lock1.release()
    }

    // Wrong source_id pointing at same state file must fail fast.
    const wrongSourceStore = new CheckpointStore(stateFile, "gh-instance-2")
    const lock2 = wrongSourceStore.acquireLock()
    try {
      expect(() => wrongSourceStore.load()).toThrow(/belongs to source_id/)
    } finally {
      lock2.release()
    }

    // Stale lock left by a confirmed dead PID on the same host is reclaimed safely.
    writeFileSync(
      store.lockFilePath,
      JSON.stringify({
        pid: 999_999,
        hostname: hostname(),
        lock_id: "dead-lock",
        source_id: "gh-instance-1",
        acquired_at: "2026-12-14T00:00:00.000Z",
      }),
      { mode: 0o600 },
    )
    const reclaimedLock = store.acquireLock()
    reclaimedLock.release()
  })
})

describe("@postperch/github-source integration against real PostPerch HTTP gateway", () => {
  const tempDirs: string[] = []
  let stopGateway: (() => Promise<void>) | undefined

  afterEach(async () => {
    if (stopGateway !== undefined) {
      await stopGateway()
      stopGateway = undefined
    }
    while (tempDirs.length > 0) {
      const dir = tempDirs.pop()
      if (dir !== undefined) {
        rmSync(dir, { recursive: true, force: true })
      }
    }
  })

  async function setupGateway(sourceIds: string[]): Promise<{
    dir: string
    gatewayUrl: string
  }> {
    const dir = mkdtempSync(join(tmpdir(), "postperch-gh-int-"))
    tempDirs.push(dir)
    const configPath = join(dir, "config.json")
    const dbPath = join(dir, "postperch.sqlite")
    writeFileSync(
      configPath,
      JSON.stringify({
        sources: sourceIds.map((source_id) => ({ source_id })),
        targets: [],
        lease_ttl: "30s",
      }),
      "utf8",
    )
    const gw = await startCoreGateway(configPath, dbPath)
    stopGateway = () => gw.stop()
    return { dir, gatewayUrl: gw.url }
  }

  it("syncs issues/PRs with PR exclusion, ignores comment jitter, handles A->B->A preserving old triage, and isolates private repos without token leakage", async () => {
    const { dir, gatewayUrl } = await setupGateway(["gh-pub", "gh-priv"])
    const secretToken = "github_pat_SUPER_SECRET_TOKEN_12345"
    const logs: GitHubLogRecord[] = []
    const requestsSeen: Array<{
      url: string
      method: string
      redirect?: string
      auth?: string
      userAgent?: string
    }> = []

    let phase = 1
    let currentNow = new Date("2026-12-14T02:00:00Z")

    const mockFetch: typeof fetch = async (input, init) => {
      const url = fetchInputToUrlString(input)
      const headers = new Headers(init?.headers)
      requestsSeen.push({
        url,
        method: init?.method ?? "GET",
        ...(init?.redirect !== undefined ? { redirect: init.redirect } : {}),
        ...(headers.get("authorization") !== null
          ? { auth: headers.get("authorization") ?? undefined }
          : {}),
        ...(headers.get("user-agent") !== null
          ? { userAgent: headers.get("user-agent") ?? undefined }
          : {}),
      })

      const parsed = new URL(url)
      if (parsed.pathname === "/repos/acme/secret") {
        return jsonResponse({
          id: 501,
          full_name: "acme/secret",
          private: true,
        })
      }
      if (parsed.pathname === "/repos/acme/secret/issues") {
        if (phase === 1) {
          return jsonResponse([
            // PR returned on /issues must be excluded.
            makeIssue(100, {
              title: "PR disguised as issue",
              pull_request: {
                url: "https://api.github.com/repos/acme/secret/pulls/100",
              },
              updated_at: "2026-12-14T01:10:00Z",
            }),
            makeIssue(1, {
              state: "open",
              title: "Login fails",
              updated_at: "2026-12-14T01:20:00Z",
              html_url: "https://github.com/acme/secret/issues/1",
            }),
          ])
        }
        if (phase === 2) {
          // Pure comment jitter: updated_at advances, comments change, snapshot unchanged.
          return jsonResponse([
            makeIssue(1, {
              state: "open",
              title: "Login fails",
              comments: 5,
              body: "Edited body",
              updated_at: "2026-12-14T01:30:00Z",
              html_url: "https://github.com/acme/secret/issues/1",
            }),
          ])
        }
        if (phase === 3) {
          // A -> B: Issue #1 closed.
          return jsonResponse([
            makeIssue(1, {
              state: "closed",
              state_reason: "completed",
              title: "Login fails",
              updated_at: "2026-12-14T01:40:00Z",
              html_url: "https://github.com/acme/secret/issues/1",
            }),
          ])
        }
        // B -> A: Issue #1 reopened.
        return jsonResponse([
          makeIssue(1, {
            state: "open",
            state_reason: "reopened",
            title: "Login fails",
            updated_at: "2026-12-14T01:50:00Z",
            html_url: "https://github.com/acme/secret/issues/1",
          }),
        ])
      }
      if (parsed.pathname === "/repos/acme/secret/pulls") {
        if (phase === 1) {
          return jsonResponse([
            makePr(10, {
              draft: true,
              requested_reviewers: [{ login: "Alice" }],
              requested_teams: [{ slug: "Core" }],
              updated_at: "2026-12-14T01:25:00Z",
              html_url: "https://github.com/acme/secret/pull/10",
            }),
            // Old PR outside initial 24h lookback must be ignored even in later cycles.
            makePr(2, {
              state: "closed",
              merged_at: "2026-12-01T00:00:00Z",
              updated_at: "2026-12-01T00:00:00Z",
              html_url: "https://github.com/acme/secret/pull/2",
            }),
          ])
        }
        if (phase === 2) {
          // Pure comment/order jitter on PR #10: no new message.
          return jsonResponse([
            makePr(10, {
              draft: true,
              requested_reviewers: [{ login: "alice" }],
              requested_teams: [{ slug: "core" }],
              updated_at: "2026-12-14T01:35:00Z",
              html_url: "https://github.com/acme/secret/pull/10",
            }),
          ])
        }
        if (phase === 3) {
          // Ready for review + reviewer changed.
          return jsonResponse([
            makePr(10, {
              draft: false,
              requested_reviewers: [{ login: "bob" }],
              requested_teams: [{ slug: "core" }, { slug: "sec" }],
              updated_at: "2026-12-14T01:45:00Z",
              html_url: "https://github.com/acme/secret/pull/10",
            }),
          ])
        }
        // Merged!
        return jsonResponse([
          makePr(10, {
            state: "closed",
            draft: false,
            merged_at: "2026-12-14T01:55:00Z",
            requested_reviewers: [],
            requested_teams: [],
            updated_at: "2026-12-14T01:55:00Z",
            html_url: "https://github.com/acme/secret/pull/10",
          }),
        ])
      }
      return jsonResponse({ message: "Not Found" }, { status: 404 })
    }

    // 1. Default allowPrivate=false MUST refuse private repository before hitting issues/pulls.
    const publicOnlyState = join(dir, "pub.json")
    const refusedSyncer = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-pub",
      repos: ["acme/secret"],
      stateFilePath: publicOnlyState,
      token: secretToken,
      allowPrivate: false,
      fetchImpl: mockFetch,
      logger: (r) => logs.push(r),
      now: () => currentNow,
    })
    const refusedSummary = await refusedSyncer.syncOnce()
    expect(refusedSummary.errors).toBe(1)
    expect(refusedSummary.created).toBe(0)
    expect(
      requestsSeen.some(
        (r) => r.url.includes("/issues") || r.url.includes("/pulls"),
      ),
    ).toBe(false)
    expect(logs.some((l) => l.event === "repo_private_not_allowed")).toBe(true)

    // 2. Explicit allowPrivate=true syncs Issue #1 and PR #10 across phases 1..4.
    const privState = join(dir, "priv.json")
    const privSyncer = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-priv",
      repos: ["acme/secret"],
      stateFilePath: privState,
      token: secretToken,
      allowPrivate: true,
      fetchImpl: mockFetch,
      logger: (r) => logs.push(r),
      now: () => currentNow,
    })

    const s1 = await privSyncer.syncOnce()
    expect(s1.errors).toBe(0)
    expect(s1.created).toBe(2) // Issue #1 + PR #10 (PR #100 excluded, old PR #2 excluded)

    const afterPhase1 = await listAllMessages(gatewayUrl, "gh-priv")
    expect(afterPhase1).toHaveLength(2)
    const issueMsg1 = afterPhase1.find((m) => m.kind === "github.issue")
    const prMsg1 = afterPhase1.find((m) => m.kind === "github.pull_request")
    expect(issueMsg1?.title).toContain("[私有] acme/secret#1")
    expect(prMsg1?.title).toContain("[私有] acme/secret#10")
    expect(prMsg1?.content.split("\n")[0]).toContain("[私有仓库]")

    // Human triages Phase 1 Issue message; later state changes must preserve this triage!
    await triageMessage(
      gatewayUrl,
      issueMsg1?.id ?? "",
      "archived",
      "Triaged initial open snapshot",
    )

    // Phase 2: Pure comment/order jitter -> 0 created, 2 unchangedSkipped.
    phase = 2
    currentNow = new Date("2026-12-14T02:05:00Z")
    const s2 = await privSyncer.syncOnce()
    expect(s2.errors).toBe(0)
    expect(s2.created).toBe(0)
    expect(s2.unchangedSkipped).toBe(2)

    // Phase 3: Issue #1 closed (B), PR #10 ready + reviewers changed.
    phase = 3
    currentNow = new Date("2026-12-14T02:10:00Z")
    const s3 = await privSyncer.syncOnce()
    expect(s3.errors).toBe(0)
    expect(s3.created).toBe(2)

    // Phase 4: Issue #1 reopened (A -> B -> A!), PR #10 merged.
    phase = 4
    currentNow = new Date("2026-12-14T02:15:00Z")
    const s4 = await privSyncer.syncOnce()
    expect(s4.errors).toBe(0)
    expect(s4.created).toBe(2)

    const allMsgs = await listAllMessages(gatewayUrl, "gh-priv")
    expect(allMsgs).toHaveLength(6)
    const issueMsgs = allMsgs.filter((m) => m.kind === "github.issue")
    expect(issueMsgs).toHaveLength(3)
    // Original Issue #1 message preserved its human archived triage!
    const preserved = issueMsgs.find((m) => m.id === issueMsg1?.id)
    expect(preserved?.triage_status).toBe("archived")
    expect(preserved?.summary).toBe("Triaged initial open snapshot")
    // Newer transition messages are distinct untriaged entries.
    expect(
      issueMsgs
        .filter((m) => m.id !== issueMsg1?.id)
        .every((m) => m.triage_status === "untriaged"),
    ).toBe(true)

    const prMsgs = allMsgs.filter((m) => m.kind === "github.pull_request")
    expect(prMsgs).toHaveLength(3)
    expect(prMsgs.some((m) => m.title.includes("已合并"))).toBe(true)
    expect(prMsgs.some((m) => m.title.includes("草稿转为就绪"))).toBe(true)

    // Every GitHub fetch used GET + redirect: "manual" + fixed https://api.github.com + derived User-Agent.
    const pkg = JSON.parse(
      readFileSync(new URL("../package.json", import.meta.url), "utf8"),
    ) as { version: string }
    for (const req of requestsSeen) {
      expect(req.method).toBe("GET")
      expect(req.redirect).toBe("manual")
      expect(req.url.startsWith("https://api.github.com/")).toBe(true)
      expect(req.userAgent).toBe(`PostPerch-GitHub-Source/${pkg.version}`)
    }

    // Secret token must NEVER appear in logs, state files, or stored PostPerch messages.
    expect(JSON.stringify(logs)).not.toContain(secretToken)
    expect(readFileSync(privState, "utf8")).not.toContain(secretToken)
    expect(readFileSync(publicOnlyState, "utf8")).not.toContain(secretToken)
    expect(JSON.stringify(allMsgs)).not.toContain(secretToken)
  })

  it("handles same-second cross-page items and over-budget resume without gaps across both issues and pulls", async () => {
    const { dir, gatewayUrl } = await setupGateway(["gh-page"])
    const stateFile = join(dir, "page.json")
    const now = new Date("2026-12-14T10:10:00Z")

    const mockFetch: typeof fetch = async (input) => {
      const url = new URL(fetchInputToUrlString(input))
      if (url.pathname === "/repos/acme/app") {
        return jsonResponse({ id: 777, full_name: "acme/app", private: false })
      }
      if (
        url.pathname === "/repos/acme/app/issues" ||
        url.pathname === "/repositories/777/issues"
      ) {
        const page = url.searchParams.get("page") ?? "1"
        if (page === "1") {
          return jsonResponse(
            [
              makeIssue(1, { updated_at: "2026-12-14T10:00:05Z" }),
              makeIssue(2, { updated_at: "2026-12-14T10:00:05Z" }),
            ],
            {
              headers: {
                link: `<https://api.github.com/repositories/777/issues?state=all&sort=updated&direction=asc&per_page=2&page=2>; rel="next"`,
              },
            },
          )
        }
        return jsonResponse([
          // Same second as Page 1!
          makeIssue(3, { updated_at: "2026-12-14T10:00:05Z" }),
          makeIssue(4, { updated_at: "2026-12-14T10:00:06Z" }),
        ])
      }
      if (
        url.pathname === "/repos/acme/app/pulls" ||
        url.pathname === "/repositories/777/pulls"
      ) {
        const page = url.searchParams.get("page") ?? "1"
        if (page === "1") {
          return jsonResponse(
            [
              makePr(20, { updated_at: "2026-12-14T10:05:00Z" }),
              makePr(19, { updated_at: "2026-12-14T10:00:05Z" }),
            ],
            {
              headers: {
                link: `<https://api.github.com/repositories/777/pulls?state=all&sort=updated&direction=desc&per_page=2&page=2>; rel="next"`,
              },
            },
          )
        }
        return jsonResponse([
          // Same second on Page 2, followed by older item below history_floor (10:00:00Z)!
          makePr(18, { updated_at: "2026-12-14T10:00:05Z" }),
          makePr(17, { updated_at: "2026-12-14T09:59:59Z" }),
        ])
      }
      return jsonResponse({ message: "Not Found" }, { status: 404 })
    }

    // maxPagesPerStream=1 forces pause after Page 1 on BOTH streams!
    const createSyncer = () =>
      new GitHubSourceSyncer({
        postperchUrl: gatewayUrl,
        sourceId: "gh-page",
        repos: ["acme/app"],
        stateFilePath: stateFile,
        initialLookbackMs: 10 * 60 * 1000, // floor = 10:00:00Z
        overlapMs: 0,
        perPage: 2,
        maxPagesPerStream: 1,
        fetchImpl: mockFetch,
        logger: () => {},
        now: () => now,
      })

    // Cycle 1: processes Page 1 of issues (#1,#2) and Page 1 of pulls (#20,#19).
    const c1 = await createSyncer().syncOnce()
    expect(c1.errors).toBe(0)
    expect(c1.created).toBe(4)

    // Verify watermarks have NOT jumped ahead while resume pointers are pending!
    const midState = JSON.parse(readFileSync(stateFile, "utf8")) as {
      repos: Record<
        string,
        {
          issues: { watermark?: string; resume?: { next_url: string } }
          pulls: { watermark?: string; resume?: { next_url: string } }
        }
      >
    }
    expect(midState.repos["acme/app"]?.issues.watermark).toBeUndefined()
    expect(midState.repos["acme/app"]?.issues.resume?.next_url).toContain(
      "page=2",
    )
    expect(midState.repos["acme/app"]?.pulls.watermark).toBeUndefined()
    expect(midState.repos["acme/app"]?.pulls.resume?.next_url).toContain(
      "page=2",
    )

    // Cycle 2 (fresh instance after restart): resumes Page 2 of both streams, gets #3,#4 and #18 (stops before #17).
    const c2 = await createSyncer().syncOnce()
    expect(c2.errors).toBe(0)
    expect(c2.created).toBe(3)

    const doneState = JSON.parse(readFileSync(stateFile, "utf8")) as {
      repos: Record<
        string,
        {
          issues: { watermark?: string; resume?: unknown }
          pulls: { watermark?: string; resume?: unknown }
        }
      >
    }
    expect(doneState.repos["acme/app"]?.issues.watermark).toBe(
      "2026-12-14T10:00:06.000Z",
    )
    expect(doneState.repos["acme/app"]?.issues.resume).toBeUndefined()
    expect(doneState.repos["acme/app"]?.pulls.watermark).toBe(
      "2026-12-14T10:05:00.000Z",
    )
    expect(doneState.repos["acme/app"]?.pulls.resume).toBeUndefined()

    const msgs = await listAllMessages(gatewayUrl, "gh-page")
    expect(msgs).toHaveLength(7)
    expect(msgs.some((m) => m.title.includes("#17"))).toBe(false)
  })

  it("replays the same external_id on ingest retry/crash recovery and advances checkpoint only after confirmed core idempotency", async () => {
    const { dir, gatewayUrl } = await setupGateway(["gh-retry"])
    const stateFile = join(dir, "retry.json")
    const now = new Date("2026-12-14T12:00:00Z")

    const mockFetch: typeof fetch = async (input) => {
      const url = new URL(fetchInputToUrlString(input))
      if (url.pathname === "/repos/acme/app") {
        return jsonResponse({ id: 888, full_name: "acme/app", private: false })
      }
      if (url.pathname === "/repos/acme/app/issues") {
        return jsonResponse([
          makeIssue(42, { updated_at: "2026-12-14T11:30:00Z" }),
        ])
      }
      return jsonResponse([])
    }

    // Pre-insert the exact message into real PostPerch core to simulate a crash AFTER core committed
    // message_create but BEFORE the plugin persisted its local checkpoint!
    const spec = parseRepoSpec("acme/app")
    const issue42 = parseIssueItem(
      makeIssue(42, { updated_at: "2026-12-14T11:30:00Z" }),
    )
    const expectedMsg = formatGitHubMessage({
      spec,
      canonicalFullName: "acme/app",
      isPrivate: false,
      item: issue42,
      prevSnapshot: undefined,
      seq: 1,
    })

    await withMcpClient(gatewayUrl, async (client) => {
      await client.callTool({
        name: "message_create",
        arguments: {
          source_id: "gh-retry",
          external_id: expectedMsg.external_id,
          kind: expectedMsg.kind,
          title: expectedMsg.title,
          content: expectedMsg.content,
          content_type: expectedMsg.content_type,
          occurred_at: expectedMsg.occurred_at,
          original_url: expectedMsg.original_url,
          metadata: expectedMsg.metadata,
        },
      })
    })

    // Plugin runs with empty checkpoint -> sends exact same external_id -> core returns deduplicated: true -> checkpoint commits!
    const syncer = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-retry",
      repos: ["acme/app"],
      stateFilePath: stateFile,
      fetchImpl: mockFetch,
      logger: () => {},
      now: () => now,
    })

    const res = await syncer.syncOnce()
    expect(res.errors).toBe(0)
    expect(res.created).toBe(0)
    expect(res.deduplicated).toBe(1)

    const msgs = await listAllMessages(gatewayUrl, "gh-retry")
    expect(msgs).toHaveLength(1)
    expect(msgs[0]?.external_id).toBe(expectedMsg.external_id)

    const saved = JSON.parse(readFileSync(stateFile, "utf8")) as {
      repos: Record<string, { items: Record<string, { seq: number }> }>
    }
    expect(saved.repos["acme/app"]?.items["issue:42"]?.seq).toBe(1)
  })

  it("rejects redirects, timeouts, and oversized bodies, classifies 401/403/404/429 backoff, persists across restart, and isolates repo/stream errors", async () => {
    const { dir, gatewayUrl } = await setupGateway([
      "gh-err",
      "gh-401",
      "gh-rl",
      "gh-rl-403",
    ])
    const currentNow = new Date("2026-12-14T15:00:00Z")

    // 1. Isolation: repo-redirect (301), repo-404 (404), repo-mixed (issues 403 forbidden, pulls OK), repo-big (response too large), repo-slow (timeout)
    const errState = join(dir, "err.json")
    const errFetch: typeof fetch = async (input, init) => {
      const url = new URL(fetchInputToUrlString(input))
      if (url.pathname === "/repos/acme/redirected") {
        return new Response(null, {
          status: 301,
          headers: { location: "https://evil.example/steal" },
        })
      }
      if (url.pathname === "/repos/acme/missing") {
        return jsonResponse({ message: "Not Found" }, { status: 404 })
      }
      if (url.pathname === "/repos/acme/slow") {
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener(
            "abort",
            () => reject(init.signal?.reason ?? new Error("aborted")),
            { once: true },
          )
        })
      }
      if (url.pathname === "/repos/acme/mixed") {
        return jsonResponse({
          id: 300,
          full_name: "acme/mixed",
          private: false,
        })
      }
      if (url.pathname === "/repos/acme/mixed/issues") {
        return jsonResponse(
          { message: "Resource not accessible by personal access token" },
          { status: 403 },
        )
      }
      if (url.pathname === "/repos/acme/mixed/pulls") {
        return jsonResponse([
          makePr(5, {
            updated_at: "2026-12-14T14:30:00Z",
            html_url: "https://github.com/acme/mixed/pull/5",
          }),
        ])
      }
      if (url.pathname === "/repos/acme/big") {
        return jsonResponse({ id: 301, full_name: "acme/big", private: false })
      }
      if (url.pathname === "/repos/acme/big/issues") {
        return new Response("x".repeat(4096), { status: 200 })
      }
      if (url.pathname === "/repos/acme/big/pulls") {
        return jsonResponse([])
      }
      return jsonResponse({ message: "Not Found" }, { status: 404 })
    }

    const errLogs: GitHubLogRecord[] = []
    const errSyncer = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-err",
      repos: [
        "acme/redirected",
        "acme/missing",
        "acme/slow",
        "acme/mixed",
        "acme/big",
      ],
      stateFilePath: errState,
      maxResponseBytes: 1024,
      fetchTimeoutMs: 50,
      fetchImpl: errFetch,
      logger: (r) => errLogs.push(r),
      now: () => currentNow,
    })

    const errSummary = await errSyncer.syncOnce()
    // 5 errors: redirected (meta 301), missing (meta 404), slow (timeout), mixed/issues (403 forbidden), big/issues (too large)
    expect(errSummary.errors).toBe(5)
    // mixed/pulls still succeeded despite all other failures!
    expect(errSummary.created).toBe(1)
    expect(errLogs.some((l) => l.event === "github_redirect_rejected")).toBe(
      true,
    )
    expect(errLogs.some((l) => l.event === "github_not_found")).toBe(true)
    expect(errLogs.some((l) => l.event === "github_transient_error")).toBe(true)
    expect(errLogs.some((l) => l.event === "github_forbidden")).toBe(true)
    expect(errLogs.some((l) => l.event === "github_response_too_large")).toBe(
      true,
    )

    // 2. 401 Unauthorized aborts cycle immediately & persists auth backoff across restart.
    const authState = join(dir, "auth.json")
    let authCalls = 0
    const authFetch: typeof fetch = async () => {
      authCalls += 1
      return jsonResponse({ message: "Bad credentials" }, { status: 401 })
    }
    const authSyncer1 = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-401",
      repos: ["acme/a", "acme/b"],
      stateFilePath: authState,
      token: "github_pat_bad",
      fetchImpl: authFetch,
      logger: () => {},
      now: () => currentNow,
    })
    const a1 = await authSyncer1.syncOnce()
    expect(a1.errors).toBe(1)
    expect(authCalls).toBe(1) // Stopped before acme/b!

    // Fresh instance after restart during backoff skips GitHub completely!
    const authSyncer2 = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-401",
      repos: ["acme/a", "acme/b"],
      stateFilePath: authState,
      token: "github_pat_bad",
      fetchImpl: authFetch,
      logger: () => {},
      now: () => new Date(currentNow.getTime() + 60_000),
    })
    const a2 = await authSyncer2.syncOnce()
    expect(a2.backoffSkipped).toBe(2)
    expect(authCalls).toBe(1)

    // 3. 429 / 403 rate limit honors Retry-After and persists across restart.
    const rlState = join(dir, "rl.json")
    let rlCalls = 0
    const rlFetch: typeof fetch = async () => {
      rlCalls += 1
      return jsonResponse(
        { message: "You have exceeded a secondary rate limit" },
        { status: 429, headers: { "retry-after": "120" } },
      )
    }
    const rlSyncer1 = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-rl",
      repos: ["acme/a", "acme/b"],
      stateFilePath: rlState,
      fetchImpl: rlFetch,
      logger: () => {},
      now: () => currentNow,
    })
    const r1 = await rlSyncer1.syncOnce()
    expect(r1.errors).toBe(1)
    expect(rlCalls).toBe(1)

    // Still inside 120s Retry-After window -> skipped on restarted instance!
    const rlSyncer2 = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-rl",
      repos: ["acme/a", "acme/b"],
      stateFilePath: rlState,
      fetchImpl: rlFetch,
      logger: () => {},
      now: () => new Date(currentNow.getTime() + 60_000),
    })
    const r2 = await rlSyncer2.syncOnce()
    expect(r2.backoffSkipped).toBe(2)
    expect(rlCalls).toBe(1)

    // 4. Primary rate limit via 403 + x-ratelimit-remaining: 0 + x-ratelimit-reset persists across restart.
    const rl403State = join(dir, "rl403.json")
    let rl403Calls = 0
    const resetEpochSec = Math.floor(currentNow.getTime() / 1000) + 180
    const rl403Fetch: typeof fetch = async () => {
      rl403Calls += 1
      return jsonResponse(
        { message: "API rate limit exceeded" },
        {
          status: 403,
          headers: {
            "x-ratelimit-remaining": "0",
            "x-ratelimit-reset": String(resetEpochSec),
          },
        },
      )
    }
    const rl403Syncer1 = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-rl-403",
      repos: ["acme/a", "acme/b"],
      stateFilePath: rl403State,
      fetchImpl: rl403Fetch,
      logger: () => {},
      now: () => currentNow,
    })
    const p1 = await rl403Syncer1.syncOnce()
    expect(p1.errors).toBe(1)
    expect(rl403Calls).toBe(1)

    const rl403Syncer2 = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-rl-403",
      repos: ["acme/a", "acme/b"],
      stateFilePath: rl403State,
      fetchImpl: rl403Fetch,
      logger: () => {},
      now: () => new Date(currentNow.getTime() + 120_000),
    })
    const p2 = await rl403Syncer2.syncOnce()
    expect(p2.backoffSkipped).toBe(2)
    expect(rl403Calls).toBe(1)
  })
})
