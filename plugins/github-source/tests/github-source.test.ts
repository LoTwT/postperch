import { type ChildProcess, spawn } from "node:child_process"
import {
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
} from "node:fs"
import { createServer } from "node:http"
import type { AddressInfo } from "node:net"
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
  MIN_MAX_CONTENT_BYTES,
  parseGitHubCliOptions,
  parseNextLinkUrl,
  parsePullRequestItem,
  parseRepoSpec,
  validateGitHubApiUrl,
  validateLocalPostPerchUrl,
} from "../src/index.js"

const CORE_CLI = resolve(import.meta.dirname, "../../../dist/cli.js")
const PLUGIN_DIST_INDEX = resolve(import.meta.dirname, "../dist/index.js")
const PLUGIN_DIST_CLI = resolve(import.meta.dirname, "../dist/cli.js")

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

function fetchInputToUrlString(input: string | URL | Request): string {
  if (typeof input === "string") {
    return input
  }
  if (input instanceof URL) {
    return input.href
  }
  return input.url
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

  it("validates CLI options, enforces loopback-only PostPerch URLs, forbids --token, and enforces min content bytes", () => {
    // R3: Reject remote IPv4, non-127.0.0.1 loopback-range, remote IPv6, remote domains, and credentials.
    const badMcpUrls = [
      "https://remote.invalid/mcp",
      "http://192.168.1.10:3721/mcp",
      "http://127.0.0.2:3721/mcp",
      "http://[2001:db8::1]:3721/mcp",
      "http://localhost.evil.com:3721/mcp",
      "http://user:pass@127.0.0.1:3721/mcp",
      "http://127.0.0.1:3721/mcp#frag",
    ]
    for (const badUrl of badMcpUrls) {
      expect(() => validateLocalPostPerchUrl(badUrl)).toThrow(
        /Invalid postperchUrl/,
      )
      expect(() =>
        parseGitHubCliOptions([
          "--postperch-url",
          badUrl,
          "--source-id",
          "gh-main",
          "--repo",
          "acme/app",
          "--state-file",
          "/tmp/state.json",
        ]),
      ).toThrow(/Invalid postperchUrl/)
    }
    expect(
      validateLocalPostPerchUrl("http://127.0.0.1:3721/mcp").hostname,
    ).toBe("127.0.0.1")
    expect(validateLocalPostPerchUrl("http://[::1]:3721/mcp").hostname).toBe(
      "[::1]",
    )
    expect(
      validateLocalPostPerchUrl("http://localhost:3721/mcp").hostname,
    ).toBe("localhost")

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
        "--max-content-bytes",
        "256",
      ]),
    ).toThrow(new RegExp(String(MIN_MAX_CONTENT_BYTES)))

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
  })

  it("validates api.github.com URLs, Link pagination targets, query allowlist, and rejects PAT in query params", () => {
    const spec = parseRepoSpec("Acme/App")
    const token = "github_pat_QUERY_LEAK_TEST_999"
    const currentUrl =
      "https://api.github.com/repos/Acme/App/issues?state=all&sort=updated&direction=asc&per_page=2&page=1"

    expect(
      parseNextLinkUrl(
        `<https://api.github.com/repos/Acme/App/issues?state=all&sort=updated&direction=asc&per_page=2&page=2>; rel="next"`,
        currentUrl,
        { spec, repoId: 9001, stream: "issues" },
        token,
      ),
    ).toBe(
      "https://api.github.com/repos/Acme/App/issues?state=all&sort=updated&direction=asc&per_page=2&page=2",
    )

    expect(
      parseNextLinkUrl(
        `<https://api.github.com/repositories/9001/issues?page=2>; rel="next"`,
        currentUrl,
        { spec, repoId: 9001, stream: "issues" },
        token,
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
      // R4: disallowed query param or PAT echoed in cursor param
      `https://api.github.com/repos/Acme/App/issues?page=2&access_token=${token}`,
      `https://api.github.com/repos/Acme/App/issues?page=2&cursor=${token}`,
      "https://api.github.com/repos/Acme/App/issues?page=2&direction=desc",
      currentUrl,
    ]
    for (const bad of badUrls) {
      expect(() =>
        parseNextLinkUrl(
          `<${bad}>; rel="next"`,
          currentUrl,
          { spec, repoId: 9001, stream: "issues" },
          token,
        ),
      ).toThrow(GitHubRequestError)
    }

    expect(() =>
      validateGitHubApiUrl(
        "https://api.github.com/repos/Acme/App/issues#frag",
        { spec, repoId: 9001, stream: "issues" },
      ),
    ).toThrow(GitHubRequestError)
  })

  it("preserves mandatory plain-text first line and complete safe URL even at MIN_MAX_CONTENT_BYTES with max-length repo and many reviewers (R8)", () => {
    const maxOwner = "a".repeat(39)
    const maxRepo = "r".repeat(100)
    const fullName = `${maxOwner}/${maxRepo}`
    const spec = parseRepoSpec(fullName)
    const reviewers = Array.from({ length: 15 }, (_, i) => ({
      login: `reviewer-long-name-${String(i)}`,
    }))
    const teams = Array.from({ length: 8 }, (_, i) => ({
      slug: `platform-security-team-${String(i)}`,
    }))
    const pr = parsePullRequestItem(
      makePr(123456, {
        draft: true,
        title: "Long title " + "T".repeat(150),
        user: { login: "u".repeat(39) },
        requested_reviewers: reviewers,
        requested_teams: teams,
        html_url: "javascript:alert(1)",
        body: "Untrusted body " + "X".repeat(1000),
      }),
    )

    const msg = formatGitHubMessage({
      spec,
      repoId: 4242,
      baselineEpoch: 1,
      canonicalFullName: fullName,
      isPrivate: true,
      item: pr,
      prevSnapshot: undefined,
      seq: 1,
      maxContentBytes: MIN_MAX_CONTENT_BYTES,
    })

    const expectedSafeUrl = `https://github.com/${fullName}/pull/123456`
    expect(msg.original_url).toBe(expectedSafeUrl)
    expect(Buffer.byteLength(msg.content, "utf8")).toBeLessThanOrEqual(
      MIN_MAX_CONTENT_BYTES,
    )

    const firstLine = msg.content.split("\n")[0] ?? ""
    expect(firstLine).toContain("[私有仓库]")
    expect(firstLine).toContain(`${fullName}#123456`)
    expect(firstLine).toContain("| PR |")
    expect(firstLine).toContain("状态: draft")
    expect(firstLine).toContain(`作者: @${"u".repeat(39)}`)
    expect(firstLine).toContain("变化:")
    expect(firstLine).toContain(`链接: ${expectedSafeUrl}`)

    // Rejects budgets below MIN_MAX_CONTENT_BYTES.
    expect(() =>
      formatGitHubMessage({
        spec,
        repoId: 4242,
        baselineEpoch: 1,
        canonicalFullName: fullName,
        isPrivate: false,
        item: pr,
        prevSnapshot: undefined,
        seq: 1,
        maxContentBytes: 256,
      }),
    ).toThrow(new RegExp(String(MIN_MAX_CONTENT_BYTES)))

    // R7: external_id isolates repoId and baselineEpoch.
    const idRepoA = buildStableExternalId({
      repoId: 100,
      baselineEpoch: 1,
      repoKey: spec.key,
      kind: "pr",
      number: 1,
      seq: 1,
      snapshot: pr.snapshot,
    })
    const idRepoB = buildStableExternalId({
      repoId: 200,
      baselineEpoch: 1,
      repoKey: spec.key,
      kind: "pr",
      number: 1,
      seq: 1,
      snapshot: pr.snapshot,
    })
    const idEpoch2 = buildStableExternalId({
      repoId: 100,
      baselineEpoch: 2,
      repoKey: spec.key,
      kind: "pr",
      number: 1,
      seq: 1,
      snapshot: pr.snapshot,
    })
    expect(idRepoA).not.toBe(idRepoB)
    expect(idRepoA).not.toBe(idEpoch2)
  })

  it("enforces atomic mutex on concurrent multi-process stale-lock reclaim, rejects forged/released handles, and enforces 0600 permissions (R5)", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-gh-state-"))
    tempDirs.push(dir)
    const stateFile = join(dir, "nested", "state.json")

    const store = new CheckpointStore(stateFile, "gh-instance-1", {
      secretToken: "github_pat_FORBIDDEN_IN_STATE",
    })
    const lock1 = store.acquireLock()
    try {
      expect(() => store.acquireLock()).toThrow(CheckpointLockError)

      // Forged handle and foreign-store handle must be rejected!
      const forgedHandle = { lockPath: store.lockFilePath, release: () => {} }
      expect(() => store.load(forgedHandle)).toThrow(CheckpointLockError)

      const otherStore = new CheckpointStore(
        join(dir, "other.json"),
        "gh-instance-1",
      )
      const otherLock = otherStore.acquireLock()
      try {
        expect(() => store.load(otherLock)).toThrow(CheckpointLockError)
      } finally {
        otherLock.release()
      }

      const state = store.load(lock1)
      state.repos["acme/app"] = {
        issues: {
          watermark: "2026-12-14T01:00:00.000Z",
          consecutive_errors: 0,
        },
        pulls: { consecutive_errors: 0 },
        items: {},
      }
      store.saveAtomic(state, lock1)

      expect(statSync(stateFile).mode & 0o777).toBe(0o600)
      expect(statSync(store.lockFilePath).mode & 0o777).toBe(0o700)
      const ownerFiles = readdirSync(store.lockFilePath)
      expect(ownerFiles).toHaveLength(1)
      expect(
        statSync(join(store.lockFilePath, ownerFiles[0] ?? "")).mode & 0o777,
      ).toBe(0o600)

      // Secret guard refuses persisting state containing active PAT (raw OR partial percent-encoded).
      const leakedState = store.load(lock1)
      leakedState.repos["acme/app"] = {
        canonical_name: "github_pat_FORBIDDEN_IN_STATE",
        issues: { consecutive_errors: 0 },
        pulls: { consecutive_errors: 0 },
        items: {},
      }
      expect(() => store.saveAtomic(leakedState, lock1)).toThrow(
        /detected secret token/,
      )
      leakedState.repos["acme/app"].canonical_name =
        "github%5Fpat%5fFORBIDDEN_IN_STATE"
      expect(() => store.saveAtomic(leakedState, lock1)).toThrow(
        /detected secret token/,
      )
    } finally {
      lock1.release()
    }

    // Released handle cannot be reused.
    expect(() => store.load(lock1)).toThrow(CheckpointLockError)

    // Wrong source_id pointing at same state file fails fast.
    const wrongSourceStore = new CheckpointStore(stateFile, "gh-instance-2")
    const lock2 = wrongSourceStore.acquireLock()
    try {
      expect(() => wrongSourceStore.load(lock2)).toThrow(/belongs to source_id/)
    } finally {
      lock2.release()
    }

    // Real multi-process race on the SAME dead-PID stale lock directory:
    // Exactly ONE child process must win and hold the lock while the other fails with CheckpointLockError.
    const deadLockId = "deadbeef0011223344556677"
    mkdirSync(store.lockFilePath, { mode: 0o700 })
    writeFileSync(
      join(store.lockFilePath, `owner.${deadLockId}.json`),
      JSON.stringify({
        pid: 999_999,
        hostname: hostname(),
        lock_id: deadLockId,
        source_id: "gh-instance-1",
        acquired_at: "2026-12-14T00:00:00.000Z",
      }),
      { mode: 0o600 },
    )

    const workerScript = join(dir, "race-worker.mjs")
    writeFileSync(
      workerScript,
      `
import { CheckpointStore } from ${JSON.stringify(PLUGIN_DIST_INDEX)};
const store = new CheckpointStore(process.argv[2], "gh-instance-1");
try {
  const lock = store.acquireLock();
  // Hold lock long enough for the rival process to attempt acquisition concurrently.
  setTimeout(() => {
    try {
      store.assertLockValid(lock);
      process.stdout.write("WON\\n");
    } catch (e) {
      process.stdout.write("STOLEN:" + e.message + "\\n");
    } finally {
      lock.release();
      process.exit(0);
    }
  }, 250);
} catch (err) {
  process.stdout.write("LOCKED:" + err.name + "\\n");
  process.exit(0);
}
`,
      "utf8",
    )

    const runWorker = () =>
      new Promise<string>((resolveWorker, rejectWorker) => {
        const child = spawn(process.execPath, [workerScript, stateFile], {
          stdio: ["ignore", "pipe", "pipe"],
        })
        let out = ""
        let err = ""
        child.stdout?.on("data", (d: Buffer) => {
          out += d.toString("utf8")
        })
        child.stderr?.on("data", (d: Buffer) => {
          err += d.toString("utf8")
        })
        child.once("exit", (code) => {
          if (code !== 0) {
            rejectWorker(new Error(`worker exit ${String(code)}: ${err}`))
          } else {
            resolveWorker(out.trim())
          }
        })
      })

    const results = await Promise.all([runWorker(), runWorker()])
    const winners = results.filter((r) => r === "WON")
    const rejected = results.filter((r) => r === "LOCKED:CheckpointLockError")
    expect(winners).toHaveLength(1)
    expect(rejected).toHaveLength(1)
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

  it("prevents permanent miss on issues under strict > and inclusive >=, static same-second ties, previous-second noise, and double shift-left during verification (R1-a & R1-b)", async () => {
    const { dir, gatewayUrl } = await setupGateway([
      "gh-r1-strict",
      "gh-r1-inclusive",
      "gh-r1-r1b",
    ])

    const makeIssuesServer = (
      issuesDb: Array<Record<string, unknown>>,
      sinceMode: "strict" | "inclusive",
      onFetch?: (page: number, since: string) => Response | undefined,
    ): typeof fetch => {
      return async (input) => {
        const url = new URL(fetchInputToUrlString(input))
        if (url.pathname === "/repos/acme/app") {
          return jsonResponse({
            id: 701,
            full_name: "acme/app",
            private: false,
          })
        }
        if (url.pathname === "/repos/acme/app/pulls") {
          return jsonResponse([])
        }
        if (url.pathname === "/repos/acme/app/issues") {
          const since = url.searchParams.get("since") ?? "1970-01-01T00:00:00Z"
          const perPage = Number(url.searchParams.get("per_page") ?? "1")
          const page = Number(url.searchParams.get("page") ?? "1")
          const override = onFetch?.(page, since)
          if (override !== undefined) {
            return override
          }
          const sinceMs = Date.parse(since)
          const filtered = issuesDb
            .filter((i) => {
              const ms = Date.parse(String(i.updated_at))
              return sinceMode === "strict" ? ms > sinceMs : ms >= sinceMs
            })
            .sort((a, b) => {
              const cmp =
                Date.parse(String(a.updated_at)) -
                Date.parse(String(b.updated_at))
              return cmp !== 0 ? cmp : Number(a.number) - Number(b.number)
            })
          const start = (page - 1) * perPage
          const slice = filtered.slice(start, start + perPage)
          const hasNext = start + perPage < filtered.length
          const nextUrl = new URL(url.href)
          nextUrl.searchParams.set("page", String(page + 1))
          return jsonResponse(
            slice,
            hasNext
              ? { headers: { link: `<${nextUrl.href}>; rel="next"` } }
              : {},
          )
        }
        return jsonResponse({ message: "Not Found" }, { status: 404 })
      }
    }

    const readIssuesState = (path: string) =>
      (
        JSON.parse(readFileSync(path, "utf8")) as {
          repos: Record<
            string,
            { issues: { watermark?: string; resume?: unknown } }
          >
        }
      ).repos["acme/app"]?.issues

    // 1. R1-a (strict `>`): 3 static same-second issues (#1,#2,#3 @ 10:00:00Z), per_page=1, maxPagesPerStream=1.
    // Must ingest all 3, converge with watermark=10:00:00Z and resume=undefined (never loop!).
    const strictState = join(dir, "r1-strict.json")
    const strictDb = [
      makeIssue(1, { updated_at: "2026-12-14T10:00:00Z" }),
      makeIssue(2, { updated_at: "2026-12-14T10:00:00Z" }),
      makeIssue(3, { updated_at: "2026-12-14T10:00:00Z" }),
    ]
    const strictNow = new Date("2026-12-14T10:20:00Z")
    const strictFetch = makeIssuesServer(strictDb, "strict")
    for (let i = 0; i < 12; i += 1) {
      const r = await new GitHubSourceSyncer({
        postperchUrl: gatewayUrl,
        sourceId: "gh-r1-strict",
        repos: ["acme/app"],
        stateFilePath: strictState,
        initialLookbackMs: 60 * 60 * 1000,
        overlapMs: 60_000,
        perPage: 1,
        maxPagesPerStream: 1,
        fetchImpl: strictFetch,
        logger: () => {},
        now: () => strictNow,
      }).syncOnce()
      expect(r.errors).toBe(0)
      if (readIssuesState(strictState)?.resume === undefined) {
        break
      }
    }
    expect(readIssuesState(strictState)?.resume).toBeUndefined()
    expect(readIssuesState(strictState)?.watermark).toBe(
      "2026-12-14T10:00:00.000Z",
    )
    const strictMsgs = await listAllMessages(gatewayUrl, "gh-r1-strict")
    expect(strictMsgs).toHaveLength(3)

    // 2. R1-a (inclusive `>=` + previous-second multi-page noise + 429 pause + restart):
    // Previous-second items (#101,#102 @ 09:59:59Z) precede anchor (#1,#2 @ 10:00:00Z) and #3 @ 10:05:00Z.
    // Mutating #101 -> 10:10:00Z shifts #1 left across pages!
    const incState = join(dir, "r1-inc.json")
    const incDb = [
      makeIssue(101, { updated_at: "2026-12-14T09:59:59Z" }),
      makeIssue(102, { updated_at: "2026-12-14T09:59:59Z" }),
      makeIssue(1, { updated_at: "2026-12-14T10:00:00Z" }),
      makeIssue(2, { updated_at: "2026-12-14T10:00:00Z" }),
      makeIssue(3, { updated_at: "2026-12-14T10:05:00Z" }),
    ]
    let incNow = new Date("2026-12-14T10:20:00Z")
    let incStep = 0
    let inject429 = false
    const incFetch = makeIssuesServer(incDb, "inclusive", () => {
      if (inject429) {
        inject429 = false
        return jsonResponse(
          { message: "secondary rate limit" },
          { status: 429, headers: { "retry-after": "30" } },
        )
      }
      return undefined
    })
    for (; incStep < 50; incStep += 1) {
      if (incStep === 2) {
        // Move previous-second #101 to 10:10:00Z and pause via 429!
        incDb[0] = makeIssue(101, { updated_at: "2026-12-14T10:10:00Z" })
        inject429 = true
      }
      const r = await new GitHubSourceSyncer({
        postperchUrl: gatewayUrl,
        sourceId: "gh-r1-inclusive",
        repos: ["acme/app"],
        stateFilePath: incState,
        initialLookbackMs: 20 * 60 * 1000, // floor = 10:00:00Z (#102 @ 09:59:59Z stays below floor!)
        overlapMs: 60_000,
        perPage: 1,
        maxPagesPerStream: 1,
        fetchImpl: incFetch,
        logger: () => {},
        now: () => incNow,
      }).syncOnce()
      if (r.errors > 0) {
        incNow = new Date(incNow.getTime() + 35_000)
        continue
      }
      if (readIssuesState(incState)?.resume === undefined) {
        break
      }
    }
    expect(readIssuesState(incState)?.resume).toBeUndefined()
    expect(readIssuesState(incState)?.watermark).toBe(
      "2026-12-14T10:10:00.000Z",
    )
    const incMsgs = await listAllMessages(gatewayUrl, "gh-r1-inclusive")
    const incTitles = incMsgs.map((m) => m.title)
    expect(incTitles.some((t) => t.includes("#1 "))).toBe(true)
    expect(incTitles.some((t) => t.includes("#2 "))).toBe(true)
    expect(incTitles.some((t) => t.includes("#3 "))).toBe(true)
    expect(incTitles.some((t) => t.includes("#101 "))).toBe(true)
    // #102 stayed at 09:59:59Z (< history_floor 10:00:00Z) so it was never ingested.
    expect(incTitles.some((t) => t.includes("#102 "))).toBe(false)

    // 3. R1-b exact repro: #1..#4 @ 10:00:00Z, #5 @ 10:05:00Z, per_page=1, maxPagesPerStream=1.
    // Mutate #1 -> 10:10:00Z after reading page 2 (#2) in pass 1, AND mutate #2 -> 10:11:00Z
    // after reading page 1 (#2) in pass 2 (verification pass itself shifts #3 left!).
    // Must STILL catch #3, converge with watermark=10:11:00.000Z and resume=undefined!
    const r1bState = join(dir, "r1b.json")
    const r1bDb = [
      makeIssue(1, { updated_at: "2026-12-14T10:00:00Z" }),
      makeIssue(2, { updated_at: "2026-12-14T10:00:00Z" }),
      makeIssue(3, { updated_at: "2026-12-14T10:00:00Z" }),
      makeIssue(4, { updated_at: "2026-12-14T10:00:00Z" }),
      makeIssue(5, { updated_at: "2026-12-14T10:05:00Z" }),
    ]
    const r1bNow = new Date("2026-12-14T10:20:00Z")
    let mutatedOne = false
    let mutatedTwo = false
    let seenAnchorPage2 = false
    const r1bFetch = makeIssuesServer(r1bDb, "strict", (page, since) => {
      if (since === "2026-12-14T09:59:59Z") {
        if (!mutatedOne && page === 3) {
          // Right after pass 1 read page 2 (#2), move #1 to 10:10:00Z so page 3 returns #4 (skipping #3).
          r1bDb[0] = makeIssue(1, { updated_at: "2026-12-14T10:10:00Z" })
          mutatedOne = true
        } else if (mutatedOne && !mutatedTwo && seenAnchorPage2 && page === 2) {
          // During pass 2 (verification pass), right after reading page 1 (#2), move #2 to 10:11:00Z
          // so page 2 returns #4 (skipping #3 a SECOND time!).
          r1bDb[1] = makeIssue(2, { updated_at: "2026-12-14T10:11:00Z" })
          mutatedTwo = true
        }
        if (mutatedOne && page === 1) {
          seenAnchorPage2 = true
        }
      }
      return undefined
    })

    for (let i = 0; i < 60; i += 1) {
      const r = await new GitHubSourceSyncer({
        postperchUrl: gatewayUrl,
        sourceId: "gh-r1-r1b",
        repos: ["acme/app"],
        stateFilePath: r1bState,
        initialLookbackMs: 60 * 60 * 1000,
        overlapMs: 60_000,
        perPage: 1,
        maxPagesPerStream: 1,
        fetchImpl: r1bFetch,
        logger: () => {},
        now: () => r1bNow,
      }).syncOnce()
      expect(r.errors).toBe(0)
      if (readIssuesState(r1bState)?.resume === undefined) {
        break
      }
    }
    expect(mutatedOne).toBe(true)
    expect(mutatedTwo).toBe(true)
    expect(readIssuesState(r1bState)?.resume).toBeUndefined()
    expect(readIssuesState(r1bState)?.watermark).toBe(
      "2026-12-14T10:11:00.000Z",
    )
    const r1bMsgs = await listAllMessages(gatewayUrl, "gh-r1-r1b")
    const r1bTitles = r1bMsgs.map((m) => m.title)
    for (const num of [1, 2, 3, 4, 5]) {
      expect(r1bTitles.some((t) => t.includes(`#${String(num)} `))).toBe(true)
    }
  })

  it("never skips the first issue after a converged multi-page anchor when an anchor item moves before the verification trailing page (R1-c)", async () => {
    const { dir, gatewayUrl } = await setupGateway([
      "gh-r1c-strict",
      "gh-r1c-inclusive",
      "gh-r1c-429",
    ])

    const runR1cScenario = async (options: {
      sourceId: string
      sinceMode: "strict" | "inclusive"
      inject429DuringVerify: boolean
    }) => {
      const stateFile = join(dir, `${options.sourceId}.json`)
      // Exact R1-c repro data: #1,#2 @ 10:00, #3 @ 10:05, #4 @ 10:10; per_page=1, maxPagesPerStream=1.
      const db = [
        makeIssue(1, { updated_at: "2026-12-14T10:00:00Z" }),
        makeIssue(2, { updated_at: "2026-12-14T10:00:00Z" }),
        makeIssue(3, { updated_at: "2026-12-14T10:05:00Z" }),
        makeIssue(4, { updated_at: "2026-12-14T10:10:00Z" }),
      ]
      let currentNow = new Date("2026-12-14T10:20:00Z")
      let anchorPage3Calls = 0
      let mutated = false
      let injected429 = false

      const mockFetch: typeof fetch = async (input) => {
        const url = new URL(fetchInputToUrlString(input))
        if (url.pathname === "/repos/acme/app") {
          return jsonResponse({
            id: 702,
            full_name: "acme/app",
            private: false,
          })
        }
        if (url.pathname === "/repos/acme/app/pulls") {
          return jsonResponse([])
        }
        if (url.pathname === "/repos/acme/app/issues") {
          const since = url.searchParams.get("since") ?? "1970-01-01T00:00:00Z"
          const perPage = Number(url.searchParams.get("per_page") ?? "1")
          const page = Number(url.searchParams.get("page") ?? "1")

          if (since === "2026-12-14T09:59:59Z" && page === 3) {
            anchorPage3Calls += 1
            // On the 2nd pass's trailing page 3 (after reading #1 and #2 in pass 2):
            if (anchorPage3Calls === 2) {
              if (options.inject429DuringVerify && !injected429) {
                injected429 = true
                return jsonResponse(
                  { message: "secondary rate limit" },
                  { status: 429, headers: { "retry-after": "30" } },
                )
              }
              if (!mutated) {
                // Move #1 from 10:00 -> 10:15 right before page 3 so page 3 returns #4 (10:10) instead of #3 (10:05)!
                db[0] = makeIssue(1, { updated_at: "2026-12-14T10:15:00Z" })
                mutated = true
              }
            } else if (
              options.inject429DuringVerify &&
              anchorPage3Calls === 3 &&
              !mutated
            ) {
              db[0] = makeIssue(1, { updated_at: "2026-12-14T10:15:00Z" })
              mutated = true
            }
          }

          const sinceMs = Date.parse(since)
          const filtered = db
            .filter((i) => {
              const ms = Date.parse(String(i.updated_at))
              return options.sinceMode === "strict"
                ? ms > sinceMs
                : ms >= sinceMs
            })
            .sort((a, b) => {
              const cmp =
                Date.parse(String(a.updated_at)) -
                Date.parse(String(b.updated_at))
              return cmp !== 0 ? cmp : Number(a.number) - Number(b.number)
            })
          const start = (page - 1) * perPage
          const slice = filtered.slice(start, start + perPage)
          const hasNext = start + perPage < filtered.length
          const nextUrl = new URL(url.href)
          nextUrl.searchParams.set("page", String(page + 1))
          return jsonResponse(
            slice,
            hasNext
              ? { headers: { link: `<${nextUrl.href}>; rel="next"` } }
              : {},
          )
        }
        return jsonResponse({ message: "Not Found" }, { status: 404 })
      }

      const readIssuesState = () =>
        (
          JSON.parse(readFileSync(stateFile, "utf8")) as {
            repos: Record<
              string,
              { issues: { watermark?: string; resume?: unknown } }
            >
          }
        ).repos["acme/app"]?.issues

      const createSyncer = () =>
        new GitHubSourceSyncer({
          postperchUrl: gatewayUrl,
          sourceId: options.sourceId,
          repos: ["acme/app"],
          stateFilePath: stateFile,
          initialLookbackMs: 60 * 60 * 1000,
          overlapMs: 60_000,
          perPage: 1,
          maxPagesPerStream: 1,
          fetchImpl: mockFetch,
          logger: () => {},
          now: () => currentNow,
        })

      // Run fresh restarted syncer instances (1 page per cycle) until resume clears.
      for (let step = 0; step < 60; step += 1) {
        const res = await createSyncer().syncOnce()
        if (res.errors > 0) {
          // Advance past 429 Retry-After backoff window.
          currentNow = new Date(currentNow.getTime() + 35_000)
          continue
        }
        if (readIssuesState()?.resume === undefined) {
          break
        }
      }

      expect(mutated).toBe(true)
      expect(injected429).toBe(options.inject429DuringVerify)
      expect(readIssuesState()?.resume).toBeUndefined()
      expect(readIssuesState()?.watermark).toBe("2026-12-14T10:15:00.000Z")

      // Run one extra follow-up cycle to confirm zero duplicates and clean steady-state convergence.
      for (let step = 0; step < 20; step += 1) {
        const follow = await createSyncer().syncOnce()
        expect(follow.errors).toBe(0)
        expect(follow.created).toBe(0)
        if (readIssuesState()?.resume === undefined) {
          break
        }
      }
      expect(readIssuesState()?.resume).toBeUndefined()
      expect(readIssuesState()?.watermark).toBe("2026-12-14T10:15:00.000Z")

      const msgs = await listAllMessages(gatewayUrl, options.sourceId)
      // Exactly 4 messages (#1, #2, #3, #4): complete ingestion with zero duplicates.
      expect(msgs).toHaveLength(4)
      const ingestedNumbers = msgs
        .map((m) => Number(m.metadata?.number))
        .sort((a, b) => a - b)
      expect(ingestedNumbers).toEqual([1, 2, 3, 4])
    }

    await runR1cScenario({
      sourceId: "gh-r1c-strict",
      sinceMode: "strict",
      inject429DuringVerify: false,
    })
    await runR1cScenario({
      sourceId: "gh-r1c-inclusive",
      sinceMode: "inclusive",
      inject429DuringVerify: false,
    })
    await runR1cScenario({
      sourceId: "gh-r1c-429",
      sinceMode: "strict",
      inject429DuringVerify: true,
    })
  })

  it("replays persisted pending emission across unknown/malformed responses and supports true identical-fingerprint A->B->A->B on both issues and pulls (R2 & R6)", async () => {
    const { dir, gatewayUrl } = await setupGateway(["gh-r2"])
    const stateFile = join(dir, "r2.json")
    let currentNow = new Date("2026-12-14T12:00:00Z")

    // Track exact upstream states (note: A and B have IDENTICAL fingerprints across cycles:
    // issue: state_reason is null in both open phases and "completed" in both closed phases;
    // pull: draft=true vs draft=false with identical reviewers).
    let issuePhase: "open1" | "closed1" | "open2" | "closed2" = "open1"
    let prPhase: "draft1" | "ready1" | "draft2" | "ready2" = "draft1"

    const ghFetch: typeof fetch = async (input) => {
      const url = new URL(fetchInputToUrlString(input))
      if (url.pathname === "/repos/acme/app") {
        return jsonResponse({ id: 808, full_name: "acme/app", private: false })
      }
      if (url.pathname === "/repos/acme/app/issues") {
        if (issuePhase === "open1") {
          return jsonResponse([
            makeIssue(1, {
              state: "open",
              state_reason: null,
              updated_at: "2026-12-14T11:10:00Z",
            }),
          ])
        }
        if (issuePhase === "closed1") {
          return jsonResponse([
            makeIssue(1, {
              state: "closed",
              state_reason: "completed",
              updated_at: "2026-12-14T11:20:00Z",
            }),
          ])
        }
        if (issuePhase === "open2") {
          return jsonResponse([
            makeIssue(1, {
              state: "open",
              state_reason: null,
              updated_at: "2026-12-14T11:30:00Z",
            }),
          ])
        }
        return jsonResponse([
          makeIssue(1, {
            state: "closed",
            state_reason: "completed",
            updated_at: "2026-12-14T11:40:00Z",
          }),
        ])
      }
      if (url.pathname === "/repos/acme/app/pulls") {
        if (prPhase === "draft1") {
          return jsonResponse([
            makePr(10, {
              draft: true,
              updated_at: "2026-12-14T11:10:00Z",
            }),
          ])
        }
        if (prPhase === "ready1") {
          return jsonResponse([
            makePr(10, {
              draft: false,
              updated_at: "2026-12-14T11:20:00Z",
            }),
          ])
        }
        if (prPhase === "draft2") {
          return jsonResponse([
            makePr(10, {
              draft: true,
              updated_at: "2026-12-14T11:30:00Z",
            }),
          ])
        }
        return jsonResponse([
          makePr(10, {
            draft: false,
            updated_at: "2026-12-14T11:40:00Z",
          }),
        ])
      }
      return jsonResponse({ message: "Not Found" }, { status: 404 })
    }

    // Intercept MCP HTTP traffic to real gateway:
    // - mode "drop_after_commit": forwards message_create to REAL gateway so DB commits, then throws network error!
    // - mode "malformed_after_commit": forwards message_create to REAL gateway so DB commits, then returns {content: []} (R6)!
    let mcpFaultMode: "none" | "drop_after_commit" | "malformed_after_commit" =
      "none"
    const faultMcpFetch: typeof fetch = async (input, init) => {
      const bodyStr = typeof init?.body === "string" ? init.body : ""
      const isMessageCreate = bodyStr.includes('"message_create"')
      const realResponse = await fetch(input, init)
      if (!isMessageCreate || mcpFaultMode === "none") {
        return realResponse
      }
      const mode = mcpFaultMode
      mcpFaultMode = "none"
      // Consume realResponse so gateway has definitively committed!
      const rawText = await realResponse.text()
      if (mode === "drop_after_commit") {
        throw new Error("simulated connection reset after core commit")
      }
      // Return a JSON-RPC success envelope with `{ content: [] }` (missing message & deduplicated per R6).
      const parsedRpc = JSON.parse(rawText) as { id?: unknown }
      return new Response(
        JSON.stringify({
          jsonrpc: "2.0",
          id: parsedRpc.id ?? 1,
          result: { content: [] },
        }),
        {
          status: 200,
          headers: { "content-type": "application/json" },
        },
      )
    }

    const createSyncer = () =>
      new GitHubSourceSyncer({
        postperchUrl: gatewayUrl,
        sourceId: "gh-r2",
        repos: ["acme/app"],
        stateFilePath: stateFile,
        fetchImpl: ghFetch,
        mcpFetchImpl: faultMcpFetch,
        logger: () => {},
        now: () => currentNow,
      })

    // Step 1: A (open1, draft1) -> seq 1 committed for both.
    const r1 = await createSyncer().syncOnce()
    expect(r1.errors).toBe(0)
    expect(r1.created).toBe(2)

    // Step 2: B (closed1, ready1) -> Issue #1 commits on gateway, then drops response!
    // Pulls stream still runs independently and commits PR #10 ready1 (seq:2) without touching issues.pending!
    issuePhase = "closed1"
    prPhase = "ready1"
    mcpFaultMode = "drop_after_commit"
    currentNow = new Date("2026-12-14T12:05:00Z")
    const r2 = await createSyncer().syncOnce()
    expect(r2.errors).toBe(1) // Issue #1 unknown outcome -> issues.pending saved!
    expect(r2.created).toBe(1) // PR #10 ready1 (seq:2) committed independently!

    // Upstream flips BACK to A (open2, exact same fingerprint as open1!) BEFORE Issue #1 pending is replayed!
    issuePhase = "open2"
    mcpFaultMode = "none"
    currentNow = new Date("2026-12-14T12:10:00Z")
    const r3 = await createSyncer().syncOnce()
    expect(r3.errors).toBe(0)
    expect(r3.deduplicated).toBe(1) // Issue #1 closed1 seq:2 confirmed via idempotency!
    expect(r3.created).toBe(1) // Issue #1 open2 (seq:3) created!

    // Step 4: Issue #1 -> closed2 (B again, exact same fingerprint as closed1 -> must get seq:4!),
    // PR #10 -> draft2 (A again, exact same fingerprint as draft1) with R6 `{content: []}` malformed response!
    issuePhase = "closed2"
    prPhase = "draft2"
    currentNow = new Date("2026-12-14T12:15:00Z")
    // Trigger R6 malformed on the 2nd message_create of this cycle (PR #10 draft2)!
    let createCalls = 0
    const r6McpFetch: typeof fetch = async (input, init) => {
      const bodyStr = typeof init?.body === "string" ? init.body : ""
      const isCreate = bodyStr.includes('"message_create"')
      const resp = await fetch(input, init)
      if (isCreate) {
        createCalls += 1
        if (createCalls === 2) {
          const text = await resp.text()
          const parsedRpc = JSON.parse(text) as { id?: unknown }
          return new Response(
            JSON.stringify({
              jsonrpc: "2.0",
              id: parsedRpc.id ?? 1,
              result: { content: [] },
            }),
            { status: 200, headers: { "content-type": "application/json" } },
          )
        }
      }
      return resp
    }

    const r4 = await new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-r2",
      repos: ["acme/app"],
      stateFilePath: stateFile,
      fetchImpl: ghFetch,
      mcpFetchImpl: r6McpFetch,
      logger: () => {},
      now: () => currentNow,
    }).syncOnce()
    expect(r4.created).toBe(1) // Issue #1 closed2 (seq:4) confirmed!
    expect(r4.errors).toBe(1) // PR #10 draft2 (seq:3) got malformed {content: []} -> NOT counted as created, pending kept!

    // Upstream PR flips BACK to ready2 (exact same fingerprint as ready1!) BEFORE PR #10 pending is replayed!
    prPhase = "ready2"
    currentNow = new Date("2026-12-14T12:20:00Z")
    const r5 = await createSyncer().syncOnce()
    expect(r5.errors).toBe(0)
    expect(r5.deduplicated).toBe(1) // PR #10 draft2 (seq:3) replayed & confirmed via core idempotency!
    expect(r5.created).toBe(1) // PR #10 ready2 (seq:4) created cleanly!

    const msgs = await listAllMessages(gatewayUrl, "gh-r2")
    const issueSeqs = msgs
      .filter((m) => m.kind === "github.issue")
      .map((m) => m.external_id)
      .sort()
    const prSeqs = msgs
      .filter((m) => m.kind === "github.pull_request")
      .map((m) => m.external_id)
      .sort()
    // Exactly 4 distinct messages for Issue #1 (seq 1,2,3,4) and 4 distinct messages for PR #10 (seq 1,2,3,4)!
    expect(issueSeqs).toHaveLength(4)
    expect(prSeqs).toHaveLength(4)
    expect(issueSeqs.map((id) => /:seq:(\d+):/.exec(id)?.[1])).toEqual([
      "1",
      "2",
      "3",
      "4",
    ])
    expect(prSeqs.map((id) => /:seq:(\d+):/.exec(id)?.[1])).toEqual([
      "1",
      "2",
      "3",
      "4",
    ])
  })

  it("isolates repo_id recreation and private->public visibility flips without leaking private reviewers or mislabeling pending private data (R7), and blocks PAT echo everywhere (R4)", async () => {
    const { dir, gatewayUrl } = await setupGateway(["gh-r7"])
    const stateFile = join(dir, "r7.json")
    const secretToken = "github_pat_ECHO_SECRET_GUARD_9876543210"
    const logs: GitHubLogRecord[] = []
    let currentNow = new Date("2026-12-14T14:00:00Z")

    let repoMeta = { id: 501, full_name: "acme/app", private: true }
    let prReviewers: Array<{ login: string }> = [{ login: "secret-reviewer" }]
    let prTeams: Array<{ slug: string }> = [{ slug: "secret-team" }]
    const pctEncodedToken = secretToken.replaceAll("_", "%5F")
    const lowerPctToken = secretToken.replaceAll("_", "%5f")
    let issueBody = `Normal body with PAT echo ${secretToken} and ${lowerPctToken}`
    let issueTitle = `Title echoing ${pctEncodedToken}`
    let prUpdatedAt = "2026-12-14T13:10:00Z"
    let issueUpdatedAt = "2026-12-14T13:10:00Z"
    let returnErrorWithBoundaryToken = false

    const mockFetch: typeof fetch = async (input) => {
      const url = new URL(fetchInputToUrlString(input))
      if (url.pathname === "/repos/acme/app") {
        if (returnErrorWithBoundaryToken) {
          returnErrorWithBoundaryToken = false
          // Place secretToken straddling the 240-char error-summary truncation boundary!
          const prefix = "E".repeat(230)
          return jsonResponse(
            { message: `${prefix}${secretToken}SUFFIX` },
            { status: 500 },
          )
        }
        return jsonResponse(repoMeta)
      }
      if (url.pathname === "/repos/acme/app/issues") {
        return jsonResponse([
          makeIssue(1, {
            state: "open",
            title: issueTitle,
            body: issueBody,
            updated_at: issueUpdatedAt,
            html_url: "https://github.com/acme/app/issues/1",
          }),
        ])
      }
      if (url.pathname === "/repos/acme/app/pulls") {
        return jsonResponse([
          makePr(10, {
            draft: false,
            requested_reviewers: prReviewers,
            requested_teams: prTeams,
            updated_at: prUpdatedAt,
            html_url: "https://github.com/acme/app/pull/10",
          }),
        ])
      }
      return jsonResponse({ message: "Not Found" }, { status: 404 })
    }

    const createSyncer = (allowPrivate = true, mcpFetch?: typeof fetch) =>
      new GitHubSourceSyncer({
        postperchUrl: gatewayUrl,
        sourceId: "gh-r7",
        repos: ["acme/app"],
        stateFilePath: stateFile,
        token: secretToken,
        allowPrivate,
        fetchImpl: mockFetch,
        ...(mcpFetch !== undefined ? { mcpFetchImpl: mcpFetch } : {}),
        logger: (r) => logs.push(r),
        now: () => currentNow,
      })

    // 1. Error summary with PAT straddling 240-char slice boundary must redact FIRST, never leaking a partial fragment!
    returnErrorWithBoundaryToken = true
    const errRes = await createSyncer(true).syncOnce()
    expect(errRes.errors).toBe(1)
    expect(JSON.stringify(logs)).not.toContain("github_pat_")
    expect(JSON.stringify(logs)).not.toContain(secretToken.slice(0, 15))
    currentNow = new Date(currentNow.getTime() + 60_000)

    // 2. Private repo sync ingests Issue #1 (with echoed PAT redacted!) + PR #10 (with secret-reviewer / secret-team).
    const s1 = await createSyncer(true).syncOnce()
    expect(s1.errors).toBe(0)
    expect(s1.created).toBe(2)

    // Human triages Issue #1 to ensure old triage stays preserved.
    const msgsAfterPriv = await listAllMessages(gatewayUrl, "gh-r7")
    const privIssue = msgsAfterPriv.find((m) => m.kind === "github.issue")
    await triageMessage(
      gatewayUrl,
      privIssue?.id ?? "",
      "triaged",
      "kept triage",
    )

    // 2b. While still private, Issue #1 closes and its MCP response drops after gateway commit -> leaves private pending!
    let dropOnce = true
    const dropOnceMcpFetch: typeof fetch = async (input, init) => {
      const bodyStr = typeof init?.body === "string" ? init.body : ""
      const resp = await fetch(input, init)
      if (dropOnce && bodyStr.includes('"message_create"')) {
        dropOnce = false
        await resp.text()
        throw new Error("simulated drop leaving private pending emission")
      }
      return resp
    }
    let issueState: "open" | "closed" = "closed"
    issueUpdatedAt = "2026-12-14T13:15:00Z"
    currentNow = new Date(currentNow.getTime() + 60_000)
    // Patch mockFetch to serve current issueState via closure below:
    const sPending = await new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-r7",
      repos: ["acme/app"],
      stateFilePath: stateFile,
      token: secretToken,
      allowPrivate: true,
      fetchImpl: async (input, init) => {
        const url = new URL(fetchInputToUrlString(input))
        if (url.pathname === "/repos/acme/app/issues") {
          return jsonResponse([
            makeIssue(1, {
              state: issueState,
              title: issueTitle,
              body: issueBody,
              updated_at: issueUpdatedAt,
              html_url: "https://github.com/acme/app/issues/1",
            }),
          ])
        }
        return mockFetch(input, init)
      },
      mcpFetchImpl: dropOnceMcpFetch,
      logger: (r) => logs.push(r),
      now: () => currentNow,
    }).syncOnce()
    expect(sPending.errors).toBe(1)

    // 3. Private -> Public flip (same repo_id 501, private: true -> false) with reviewers cleared!
    // First, running WITHOUT --allow-private MUST refuse to replay private pending data (never mislabel as public!).
    repoMeta = { id: 501, full_name: "acme/app", private: false }
    issueState = "open"
    prReviewers = []
    prTeams = []
    prUpdatedAt = "2026-12-14T13:20:00Z"
    issueUpdatedAt = "2026-12-14T13:20:00Z"
    currentNow = new Date(currentNow.getTime() + 60_000)

    const sRefusedPending = await createSyncer(false).syncOnce()
    expect(sRefusedPending.errors).toBe(1)
    expect(logs.some((l) => l.event === "pending_private_not_allowed")).toBe(
      true,
    )

    // Now with --allow-private enabled: replays private pending with original [私有] badge & e1 external_id (deduplicated: 1),
    // THEN resets visibility baseline (e1 -> e2) and ingests clean public snapshots without leaking secret-reviewer / secret-team!
    const s2 = await createSyncer(true).syncOnce()
    expect(s2.errors).toBe(0)
    expect(s2.deduplicated).toBe(1)
    expect(s2.created).toBe(2)
    expect(logs.some((l) => l.event === "repo_visibility_reset")).toBe(true)

    const msgsAfterPublic = await listAllMessages(gatewayUrl, "gh-r7")
    expect(msgsAfterPublic).toHaveLength(5)
    // Verify the replayed private closed issue kept its [私有] label and was NOT mislabeled as public!
    expect(
      msgsAfterPublic.some(
        (m) =>
          m.kind === "github.issue" &&
          m.title.includes("[私有]") &&
          m.title.includes("已关闭"),
      ),
    ).toBe(true)
    const publicPr = msgsAfterPublic.find(
      (m) => m.kind === "github.pull_request" && !m.title.includes("[私有]"),
    )
    expect(publicPr).toBeDefined()
    expect(publicPr?.content).toContain("[公开仓库]")
    expect(publicPr?.title).not.toContain("secret-reviewer")
    expect(publicPr?.title).not.toContain("secret-team")
    expect(publicPr?.content).not.toContain("secret-reviewer")
    expect(publicPr?.content).not.toContain("secret-team")

    // 4. Repo deleted & recreated with NEW repo_id (501 -> 902), same Issue #1 & PR #10 numbers/states!
    repoMeta = { id: 902, full_name: "acme/app", private: false }
    issueTitle = "Brand new issue 1 on recreated repo"
    issueBody = "Clean body"
    issueUpdatedAt = "2026-12-14T13:30:00Z"
    prUpdatedAt = "2026-12-14T13:30:00Z"
    currentNow = new Date(currentNow.getTime() + 60_000)

    const s3 = await createSyncer(false).syncOnce()
    expect(s3.errors).toBe(0)
    expect(s3.created).toBe(2) // Must NOT be skipped or core-deduplicated against repo 501!
    expect(logs.some((l) => l.event === "repo_identity_reset")).toBe(true)

    const allMsgs = await listAllMessages(gatewayUrl, "gh-r7")
    expect(allMsgs).toHaveLength(7)
    expect(
      allMsgs.some((m) => m.external_id.includes("github:v1:repo:902:e1:")),
    ).toBe(true)

    // R4 & R4-a: Zero trace of raw OR percent-encoded secretToken in messages, logs, or checkpoint file!
    expect(JSON.stringify(allMsgs)).not.toContain(secretToken)
    expect(JSON.stringify(allMsgs)).not.toContain(pctEncodedToken)
    expect(JSON.stringify(allMsgs)).not.toContain(lowerPctToken)
    expect(JSON.stringify(logs)).not.toContain(secretToken)
    expect(JSON.stringify(logs)).not.toContain(pctEncodedToken)
    const rawStateText = readFileSync(stateFile, "utf8")
    expect(rawStateText).not.toContain(secretToken)
    expect(rawStateText).not.toContain(pctEncodedToken)
    expect(rawStateText).not.toContain(lowerPctToken)
  })

  it("binds repo metadata ETag 1-to-1 on 304 across public->private flips (R7-a), recovers same syncer after lock contention on syncOnce/runPolling (R5-a), and redacts CLI --token-env errors (R4)", async () => {
    const { dir, gatewayUrl } = await setupGateway(["gh-r7a", "gh-r5a"])
    const currentNow = new Date("2026-12-14T16:00:00Z")

    // 1. R7-a: Same syncer instance with allowPrivate=false:
    //    Cycle 1: public (200, ETag "e1") -> syncs cleanly.
    //    Cycle 2: flips private (200, ETag "e2", private: true) -> refused!
    //    Cycle 3: receives 304 Not Modified for ETag "e2" -> MUST reuse private: true and STILL refuse!
    let metaPhase: "public" | "private_200" | "private_304" = "public"
    let issuesHitsAfterPrivate = 0
    let lastIfNoneMatch: string | null = null
    const r7aLogs: GitHubLogRecord[] = []
    const r7aSyncer = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-r7a",
      repos: ["acme/app"],
      stateFilePath: join(dir, "r7a.json"),
      token: "github_pat_FAKE_R7A_TOKEN",
      allowPrivate: false,
      fetchImpl: async (input, init) => {
        const url = new URL(fetchInputToUrlString(input))
        const headers = new Headers(init?.headers)
        if (url.pathname === "/repos/acme/app") {
          lastIfNoneMatch = headers.get("if-none-match")
          if (metaPhase === "public") {
            return jsonResponse(
              { id: 601, full_name: "acme/app", private: false },
              { headers: { etag: '"e1"' } },
            )
          }
          if (metaPhase === "private_200") {
            return jsonResponse(
              { id: 601, full_name: "acme/app", private: true },
              { headers: { etag: '"e2"' } },
            )
          }
          return new Response(null, { status: 304, headers: { etag: '"e2"' } })
        }
        if (metaPhase !== "public") {
          issuesHitsAfterPrivate += 1
        }
        return jsonResponse([])
      },
      logger: (r) => r7aLogs.push(r),
      now: () => currentNow,
    })

    expect((await r7aSyncer.syncOnce()).errors).toBe(0)
    metaPhase = "private_200"
    expect((await r7aSyncer.syncOnce()).errors).toBe(1)
    metaPhase = "private_304"
    const res304 = await r7aSyncer.syncOnce()
    expect(lastIfNoneMatch).toBe('"e2"')
    expect(res304.errors).toBe(1)
    expect(res304.created).toBe(0)
    expect(issuesHitsAfterPrivate).toBe(0)
    expect(
      r7aLogs.filter((l) => l.event === "repo_private_not_allowed"),
    ).toHaveLength(2)

    // 2. R5-a: Both syncOnce() and runPolling() recover cleanly on the SAME syncer instance after lock contention.
    const r5aState = join(dir, "r5a.json")
    const externalStore = new CheckpointStore(r5aState, "gh-r5a")
    const r5aSyncer = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-r5a",
      repos: ["acme/app"],
      stateFilePath: r5aState,
      fetchImpl: async (input) => {
        const url = new URL(fetchInputToUrlString(input))
        if (url.pathname === "/repos/acme/app") {
          return jsonResponse({
            id: 602,
            full_name: "acme/app",
            private: false,
          })
        }
        return jsonResponse([])
      },
      logger: () => {},
      now: () => currentNow,
    })

    const held1 = externalStore.acquireLock()
    try {
      await expect(r5aSyncer.syncOnce()).rejects.toThrow(CheckpointLockError)
    } finally {
      held1.release()
    }
    // Same syncer instance must succeed immediately after lock release!
    expect((await r5aSyncer.syncOnce()).errors).toBe(0)

    const held2 = externalStore.acquireLock()
    try {
      await expect(r5aSyncer.runPolling(50)).rejects.toThrow(
        CheckpointLockError,
      )
    } finally {
      held2.release()
    }
    const abortCtrl = new AbortController()
    abortCtrl.abort()
    await expect(
      r5aSyncer.runPolling(50, abortCtrl.signal),
    ).resolves.toBeUndefined()

    // 3. R4 CLI early exception redaction with explicit --token-env (real CLI subprocess).
    const fakeCliToken = "github_pat_CLI_CUSTOM_ENV_LEAK_777"
    const cliResult = await new Promise<{
      code: number | null
      stderr: string
    }>((resolveCli) => {
      const child = spawn(
        process.execPath,
        [
          PLUGIN_DIST_CLI,
          "--postperch-url",
          "http://127.0.0.1:3721/mcp",
          "--source-id",
          "gh-cli-err",
          "--token-env",
          "MY_CUSTOM_PAT",
          "--repo",
          fakeCliToken,
          "--state-file",
          join(dir, "cli-err.json"),
        ],
        {
          env: { ...process.env, MY_CUSTOM_PAT: fakeCliToken },
          stdio: ["ignore", "pipe", "pipe"],
        },
      )
      let stderr = ""
      child.stderr?.on("data", (d: Buffer) => {
        stderr += d.toString("utf8")
      })
      child.once("exit", (code) => resolveCli({ code, stderr }))
    })
    expect(cliResult.code).toBe(1)
    expect(cliResult.stderr).toContain("[REDACTED]")
    expect(cliResult.stderr).not.toContain(fakeCliToken)
  })

  it("blocks MCP loopback redirects from escaping localhost (R3) and rejects overlapping same-instance syncOnce (R5)", async () => {
    const dir = mkdtempSync(join(tmpdir(), "postperch-gh-r3-"))
    tempDirs.push(dir)
    const stateFile = join(dir, "r3.json")

    // Start a local loopback HTTP server that attempts to 302-redirect MCP requests to a remote host!
    const redirectServer = createServer((_req, res) => {
      res.writeHead(302, { Location: "https://remote.invalid/mcp" })
      res.end()
    })
    await new Promise<void>((resolveListen) =>
      redirectServer.listen(0, "127.0.0.1", () => resolveListen()),
    )
    const port = (redirectServer.address() as AddressInfo).port
    const logs: GitHubLogRecord[] = []
    try {
      const syncer = new GitHubSourceSyncer({
        postperchUrl: `http://127.0.0.1:${String(port)}/mcp`,
        sourceId: "gh-r3",
        repos: ["acme/app"],
        stateFilePath: stateFile,
        logger: (r) => logs.push(r),
      })
      const summary = await syncer.syncOnce()
      expect(summary.errors).toBe(1)
      expect(
        logs.some(
          (l) =>
            l.event === "gateway_connect_error" &&
            typeof l.error === "string" &&
            l.error.includes("redirects are rejected"),
        ),
      ).toBe(true)
    } finally {
      await new Promise<void>((resolveClose) => {
        redirectServer.close(() => resolveClose())
        redirectServer.closeAllConnections()
      })
    }

    // R5: Same-instance concurrent syncOnce must reject the overlapping run immediately.
    let releaseSlowFetch!: () => void
    const slowFetch: typeof fetch = async () =>
      new Promise<Response>((resolveResp) => {
        releaseSlowFetch = () =>
          resolveResp(new Response("{}", { status: 500 }))
      })
    const concurrentSyncer = new GitHubSourceSyncer({
      postperchUrl: "http://127.0.0.1:1/mcp",
      sourceId: "gh-r5",
      repos: ["acme/app"],
      stateFilePath: join(dir, "r5.json"),
      mcpFetchImpl: slowFetch,
      logger: () => {},
    })
    const firstRun = concurrentSyncer.syncOnce()
    await expect(concurrentSyncer.syncOnce()).rejects.toThrow(
      CheckpointLockError,
    )
    releaseSlowFetch()
    await firstRun
  })

  it("enforces private opt-in, PR exclusion on /issues, comment-jitter skip, redirect/timeout/size rejection, and 401/403/404/429 persisted backoff", async () => {
    const { dir, gatewayUrl } = await setupGateway([
      "gh-pub",
      "gh-err",
      "gh-401",
      "gh-rl",
    ])
    const currentNow = new Date("2026-12-14T15:00:00Z")

    // 1. Private repo refused by default without --allow-private.
    const pubLogs: GitHubLogRecord[] = []
    let hitIssuesOrPulls = false
    const privRefuseSyncer = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-pub",
      repos: ["acme/secret"],
      stateFilePath: join(dir, "pub.json"),
      token: "github_pat_PRIVATE_TEST",
      allowPrivate: false,
      fetchImpl: async (input) => {
        const url = new URL(fetchInputToUrlString(input))
        if (url.pathname === "/repos/acme/secret") {
          return jsonResponse({
            id: 501,
            full_name: "acme/secret",
            private: true,
          })
        }
        hitIssuesOrPulls = true
        return jsonResponse([])
      },
      logger: (r) => pubLogs.push(r),
      now: () => currentNow,
    })
    const privRefused = await privRefuseSyncer.syncOnce()
    expect(privRefused.errors).toBe(1)
    expect(hitIssuesOrPulls).toBe(false)
    expect(pubLogs.some((l) => l.event === "repo_private_not_allowed")).toBe(
      true,
    )

    // 2. Mixed repo/stream error isolation: 301 redirect, 404, timeout, 403 forbidden, oversized body,
    //    plus valid PR + excluded PR-on-issues + comment jitter.
    let jitterPhase = 1
    const errLogs: GitHubLogRecord[] = []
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
        return new Promise<Response>((_res, reject) => {
          init?.signal?.addEventListener(
            "abort",
            () => reject(init.signal?.reason ?? new Error("aborted")),
            { once: true },
          )
        })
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
      if (url.pathname === "/repos/acme/mixed") {
        return jsonResponse({
          id: 300,
          full_name: "acme/mixed",
          private: false,
        })
      }
      if (url.pathname === "/repos/acme/mixed/issues") {
        return jsonResponse([
          makeIssue(99, {
            pull_request: {
              url: "https://api.github.com/repos/acme/mixed/pulls/99",
            },
            updated_at: "2026-12-14T14:20:00Z",
          }),
          makeIssue(1, {
            state: "open",
            comments: jitterPhase,
            updated_at:
              jitterPhase === 1
                ? "2026-12-14T14:25:00Z"
                : "2026-12-14T14:35:00Z",
            html_url: "https://github.com/acme/mixed/issues/1",
          }),
        ])
      }
      if (url.pathname === "/repos/acme/mixed/pulls") {
        return jsonResponse(
          { message: "Resource not accessible by personal access token" },
          { status: 403 },
        )
      }
      return jsonResponse({ message: "Not Found" }, { status: 404 })
    }

    const errState = join(dir, "err.json")
    const errSyncer = new GitHubSourceSyncer({
      postperchUrl: gatewayUrl,
      sourceId: "gh-err",
      repos: [
        "acme/redirected",
        "acme/missing",
        "acme/slow",
        "acme/big",
        "acme/mixed",
      ],
      stateFilePath: errState,
      maxResponseBytes: 1024,
      fetchTimeoutMs: 50,
      fetchImpl: errFetch,
      logger: (r) => errLogs.push(r),
      now: () => currentNow,
    })
    const e1 = await errSyncer.syncOnce()
    expect(e1.errors).toBe(5)
    expect(e1.created).toBe(1) // Only mixed/issues #1 (PR #99 excluded!)
    expect(errLogs.some((l) => l.event === "github_redirect_rejected")).toBe(
      true,
    )
    expect(errLogs.some((l) => l.event === "github_not_found")).toBe(true)
    expect(errLogs.some((l) => l.event === "github_transient_error")).toBe(true)
    expect(errLogs.some((l) => l.event === "github_response_too_large")).toBe(
      true,
    )
    expect(errLogs.some((l) => l.event === "github_forbidden")).toBe(true)

    // Comment jitter on mixed/issues #1 produces 0 new messages.
    jitterPhase = 2
    const e2 = await errSyncer.syncOnce()
    expect(e2.created).toBe(0)
    expect(e2.unchangedSkipped).toBe(1)

    // 3. 401 & 403 primary rate-limit backoff persist across fresh restarted instances.
    const authState = join(dir, "auth.json")
    let authCalls = 0
    const makeAuthSyncer = (t: Date) =>
      new GitHubSourceSyncer({
        postperchUrl: gatewayUrl,
        sourceId: "gh-401",
        repos: ["acme/a", "acme/b"],
        stateFilePath: authState,
        token: "github_pat_bad",
        fetchImpl: async () => {
          authCalls += 1
          return jsonResponse({ message: "Bad credentials" }, { status: 401 })
        },
        logger: () => {},
        now: () => t,
      })
    expect((await makeAuthSyncer(currentNow).syncOnce()).errors).toBe(1)
    expect(authCalls).toBe(1)
    expect(
      (await makeAuthSyncer(new Date(currentNow.getTime() + 60_000)).syncOnce())
        .backoffSkipped,
    ).toBe(2)
    expect(authCalls).toBe(1)

    const rlState = join(dir, "rl.json")
    let rlCalls = 0
    const resetEpochSec = Math.floor(currentNow.getTime() / 1000) + 180
    const makeRlSyncer = (t: Date) =>
      new GitHubSourceSyncer({
        postperchUrl: gatewayUrl,
        sourceId: "gh-rl",
        repos: ["acme/a", "acme/b"],
        stateFilePath: rlState,
        fetchImpl: async () => {
          rlCalls += 1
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
        },
        logger: () => {},
        now: () => t,
      })
    expect((await makeRlSyncer(currentNow).syncOnce()).errors).toBe(1)
    expect(rlCalls).toBe(1)
    expect(
      (await makeRlSyncer(new Date(currentNow.getTime() + 120_000)).syncOnce())
        .backoffSkipped,
    ).toBe(2)
    expect(rlCalls).toBe(1)
  })
})
