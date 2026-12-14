import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import {
  buildIssuesPageUrl,
  buildPullsPageUrl,
  buildRepoMetaUrl,
  GITHUB_SOURCE_VERSION,
  GitHubApiClient,
  GitHubRequestError,
  parseRepoWhitelist,
  validateLocalPostPerchUrl,
} from "./github-api.js"
import {
  type FormattedGitHubMessage,
  formatGitHubMessage,
  type GitHubRepoMeta,
  isPullRequestOnIssuesEndpoint,
  parseIssueItem,
  parsePullRequestItem,
  parseRepoMetaPayload,
  snapshotsEqual,
} from "./snapshot.js"
import {
  CheckpointLockError,
  type CheckpointLockHandle,
  CheckpointStore,
  createEmptyRepoState,
} from "./state.js"
import {
  type CheckpointState,
  DEFAULT_FETCH_TIMEOUT_MS,
  DEFAULT_INITIAL_LOOKBACK_MS,
  DEFAULT_MAX_CONTENT_BYTES,
  DEFAULT_MAX_PAGES_PER_STREAM,
  DEFAULT_MAX_RESPONSE_BYTES,
  DEFAULT_OVERLAP_MS,
  DEFAULT_PER_PAGE,
  type GitHubLogger,
  type GitHubLogRecord,
  type GitHubRepoSpec,
  type GitHubStreamKind,
  type GitHubSyncSummary,
  MIN_MAX_CONTENT_BYTES,
  type NormalizedSnapshot,
  type RepoCheckpointState,
} from "./types.js"

const TRANSIENT_BASE_BACKOFF_MS = 5_000
const TRANSIENT_MAX_BACKOFF_MS = 15 * 60 * 1000
const HARD_BASE_BACKOFF_MS = 60_000
const HARD_MAX_BACKOFF_MS = 30 * 60 * 1000
const AUTH_BASE_BACKOFF_MS = 5 * 60 * 1000
const AUTH_MAX_BACKOFF_MS = 60 * 60 * 1000

function defaultLogger(record: GitHubLogRecord): void {
  console.error(JSON.stringify({ ts: new Date().toISOString(), ...record }))
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function compareIso(a: string, b: string): number {
  const msA = Date.parse(a)
  const msB = Date.parse(b)
  if (msA < msB) {
    return -1
  }
  if (msA > msB) {
    return 1
  }
  return 0
}

function maxIso(...values: Array<string | undefined>): string | undefined {
  let best: string | undefined
  for (const value of values) {
    if (value === undefined) {
      continue
    }
    if (best === undefined || compareIso(value, best) > 0) {
      best = value
    }
  }
  return best
}

function subtractMsIso(iso: string, deltaMs: number): string {
  const ms = Math.max(0, Date.parse(iso) - deltaMs)
  return new Date(ms).toISOString()
}

function floorToSecondIso(iso: string): string {
  const ms = Math.floor(Date.parse(iso) / 1000) * 1000
  return new Date(Math.max(0, ms)).toISOString()
}

function addSecondsIso(iso: string, seconds: number): string {
  const flooredMs = Math.floor(Date.parse(iso) / 1000) * 1000
  return new Date(Math.max(0, flooredMs + seconds * 1000)).toISOString()
}

function toGitHubSinceParam(logicalSinceIso: string): string {
  // Separate logical lower bound from HTTP query `since` by subtracting 1 full second so
  // both GitHub's documented strict `>` and inclusive `>=` boundaries include the entire anchor second.
  const flooredMs = Math.floor(Date.parse(logicalSinceIso) / 1000) * 1000
  const queryMs = Math.max(0, flooredMs - 1000)
  return new Date(queryMs).toISOString().replace(/\.\d{3}Z$/, "Z")
}

function extractRawItemNumber(raw: unknown): number | undefined {
  if (!isPlainRecord(raw)) {
    return undefined
  }
  const num = raw.number
  return typeof num === "number" && Number.isSafeInteger(num) && num > 0
    ? num
    : undefined
}

function numberArraysEqual(
  a: readonly number[],
  b: readonly number[],
): boolean {
  if (a.length !== b.length) {
    return false
  }
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) {
      return false
    }
  }
  return true
}

function isBackoffActive(
  backoffUntil: string | undefined,
  nowMs: number,
): boolean {
  if (backoffUntil === undefined) {
    return false
  }
  const untilMs = Date.parse(backoffUntil)
  return Number.isFinite(untilMs) && untilMs > nowMs
}

function computeExponentialBackoffMs(
  consecutiveErrors: number,
  baseMs: number,
  maxMs: number,
): number {
  const exponent = Math.min(Math.max(0, consecutiveErrors - 1), 10)
  return Math.min(maxMs, baseMs * 2 ** exponent)
}

function extractRawUpdatedAt(raw: unknown): string | undefined {
  if (!isPlainRecord(raw)) {
    return undefined
  }
  const value = raw.updated_at
  if (typeof value !== "string" || value.trim().length === 0) {
    return undefined
  }
  const ms = Date.parse(value)
  return Number.isFinite(ms) ? new Date(ms).toISOString() : undefined
}

function createLoopbackMcpFetch(baseFetch: typeof fetch): typeof fetch {
  return async (input, init) => {
    const rawUrl =
      typeof input === "string"
        ? input
        : input instanceof URL
          ? input.href
          : input.url
    validateLocalPostPerchUrl(rawUrl)
    const response = await baseFetch(input, {
      ...init,
      redirect: "manual",
    })
    if (
      response.type === "opaqueredirect" ||
      (response.status >= 300 && response.status < 400)
    ) {
      await response.body?.cancel().catch(() => {})
      throw new Error(
        `PostPerch MCP gateway returned redirect HTTP ${String(response.status)}; redirects are rejected`,
      )
    }
    return response
  }
}

export interface GitHubSyncerOptions {
  postperchUrl: string
  sourceId: string
  repos: readonly string[]
  stateFilePath: string
  token?: string
  allowPrivate?: boolean
  initialLookbackMs?: number
  overlapMs?: number
  perPage?: number
  maxPagesPerStream?: number
  maxContentBytes?: number
  maxResponseBytes?: number
  fetchTimeoutMs?: number
  fetchImpl?: typeof fetch
  mcpFetchImpl?: typeof fetch
  logger?: GitHubLogger
  now?: () => Date
}

type CycleControl = "continue" | "stop_cycle"

export class GitHubSourceSyncer {
  private readonly postperchUrl: URL
  private readonly sourceId: string
  private readonly repos: GitHubRepoSpec[]
  private readonly token: string | undefined
  private readonly allowPrivate: boolean
  private readonly initialLookbackMs: number
  private readonly overlapMs: number
  private readonly perPage: number
  private readonly maxPagesPerStream: number
  private readonly maxContentBytes: number
  private readonly apiClient: GitHubApiClient
  private readonly mcpFetchImpl: typeof fetch
  private readonly store: CheckpointStore
  private readonly logger: GitHubLogger
  private readonly now: () => Date
  private readonly repoMetaCache = new Map<
    string,
    { etag: string; meta: GitHubRepoMeta }
  >()
  private activeRun = false

  constructor(options: GitHubSyncerOptions) {
    const parsedUrl = validateLocalPostPerchUrl(options.postperchUrl)
    if (options.sourceId.trim().length === 0) {
      throw new Error("Invalid sourceId: must be a non-empty string")
    }

    this.repos = parseRepoWhitelist(options.repos)
    this.allowPrivate = options.allowPrivate ?? false

    const trimmedToken = options.token?.trim()
    this.token =
      trimmedToken !== undefined && trimmedToken.length > 0
        ? trimmedToken
        : undefined
    if (this.allowPrivate && this.token === undefined) {
      throw new Error(
        "Private repositories (--allow-private) require a non-empty GitHub token via the dedicated environment variable",
      )
    }

    this.initialLookbackMs =
      options.initialLookbackMs ?? DEFAULT_INITIAL_LOOKBACK_MS
    if (
      !Number.isFinite(this.initialLookbackMs) ||
      this.initialLookbackMs <= 0
    ) {
      throw new Error("Invalid initialLookbackMs: must be > 0")
    }

    this.overlapMs = options.overlapMs ?? DEFAULT_OVERLAP_MS
    if (!Number.isFinite(this.overlapMs) || this.overlapMs < 0) {
      throw new Error("Invalid overlapMs: must be >= 0")
    }

    this.perPage = options.perPage ?? DEFAULT_PER_PAGE
    if (
      !Number.isInteger(this.perPage) ||
      this.perPage < 1 ||
      this.perPage > 100
    ) {
      throw new Error("Invalid perPage: must be an integer between 1 and 100")
    }

    this.maxPagesPerStream =
      options.maxPagesPerStream ?? DEFAULT_MAX_PAGES_PER_STREAM
    if (
      !Number.isInteger(this.maxPagesPerStream) ||
      this.maxPagesPerStream < 1 ||
      this.maxPagesPerStream > 50
    ) {
      throw new Error(
        "Invalid maxPagesPerStream: must be an integer between 1 and 50",
      )
    }

    this.maxContentBytes = options.maxContentBytes ?? DEFAULT_MAX_CONTENT_BYTES
    if (
      !Number.isInteger(this.maxContentBytes) ||
      this.maxContentBytes < MIN_MAX_CONTENT_BYTES
    ) {
      throw new Error(
        `Invalid maxContentBytes: must be an integer >= ${String(MIN_MAX_CONTENT_BYTES)} bytes`,
      )
    }

    const maxResponseBytes =
      options.maxResponseBytes ?? DEFAULT_MAX_RESPONSE_BYTES
    if (!Number.isInteger(maxResponseBytes) || maxResponseBytes < 1024) {
      throw new Error(
        "Invalid maxResponseBytes: must be an integer >= 1024 bytes",
      )
    }

    const fetchTimeoutMs = options.fetchTimeoutMs ?? DEFAULT_FETCH_TIMEOUT_MS
    if (!Number.isFinite(fetchTimeoutMs) || fetchTimeoutMs <= 0) {
      throw new Error("Invalid fetchTimeoutMs: must be > 0")
    }

    this.postperchUrl = parsedUrl
    this.sourceId = options.sourceId.trim()
    this.now = options.now ?? (() => new Date())
    this.mcpFetchImpl = createLoopbackMcpFetch(options.mcpFetchImpl ?? fetch)
    this.store = new CheckpointStore(
      options.stateFilePath,
      this.sourceId,
      this.token !== undefined ? { secretToken: this.token } : undefined,
    )

    const apiOptions: {
      token?: string
      fetchTimeoutMs: number
      maxResponseBytes: number
      fetchImpl?: typeof fetch
      now: () => Date
    } = {
      fetchTimeoutMs,
      maxResponseBytes,
      now: this.now,
    }
    if (this.token !== undefined) {
      apiOptions.token = this.token
    }
    if (options.fetchImpl !== undefined) {
      apiOptions.fetchImpl = options.fetchImpl
    }
    this.apiClient = new GitHubApiClient(apiOptions)

    const rawLogger = options.logger ?? defaultLogger
    this.logger = (record: GitHubLogRecord) => {
      const sanitized: GitHubLogRecord = {
        level: record.level,
        event: record.event,
      }
      for (const [key, value] of Object.entries(record)) {
        if (key === "level" || key === "event") {
          continue
        }
        sanitized[key] =
          typeof value === "string" ? this.apiClient.redact(value) : value
      }
      rawLogger(sanitized)
    }
  }

  async syncOnce(signal?: AbortSignal): Promise<GitHubSyncSummary> {
    if (this.activeRun) {
      throw new CheckpointLockError(
        `Syncer for source_id "${this.sourceId}" already has an active run in progress`,
      )
    }
    this.activeRun = true
    let lock: CheckpointLockHandle | undefined
    try {
      lock = this.store.acquireLock()
      return await this.syncOnceLocked(lock, signal)
    } finally {
      lock?.release()
      this.activeRun = false
    }
  }

  async runPolling(
    pollIntervalMs: number,
    signal?: AbortSignal,
  ): Promise<void> {
    if (!Number.isFinite(pollIntervalMs) || pollIntervalMs <= 0) {
      throw new Error("Invalid pollIntervalMs: must be > 0")
    }
    if (this.activeRun) {
      throw new CheckpointLockError(
        `Syncer for source_id "${this.sourceId}" already has an active run in progress`,
      )
    }
    this.activeRun = true
    let daemonLock: CheckpointLockHandle | undefined
    try {
      daemonLock = this.store.acquireLock()
      while (!signal?.aborted) {
        try {
          await this.syncOnceLocked(daemonLock, signal)
        } catch (error) {
          this.logger({
            level: "error",
            event: "poll_cycle_failed",
            source_id: this.sourceId,
            error: error instanceof Error ? error.message : String(error),
          })
        }
        if (signal?.aborted) {
          break
        }
        await new Promise<void>((resolveWait) => {
          let timer: ReturnType<typeof setTimeout> | undefined
          const onAbort = () => {
            if (timer !== undefined) {
              clearTimeout(timer)
              timer = undefined
            }
            resolveWait()
          }
          signal?.addEventListener("abort", onAbort, { once: true })
          timer = setTimeout(() => {
            timer = undefined
            signal?.removeEventListener("abort", onAbort)
            resolveWait()
          }, pollIntervalMs)
        })
      }
    } finally {
      daemonLock?.release()
      this.activeRun = false
    }
  }

  private async syncOnceLocked(
    lock: CheckpointLockHandle,
    signal?: AbortSignal,
  ): Promise<GitHubSyncSummary> {
    const summary: GitHubSyncSummary = {
      reposChecked: this.repos.length,
      pagesFetched: 0,
      itemsScanned: 0,
      created: 0,
      deduplicated: 0,
      unchangedSkipped: 0,
      backoffSkipped: 0,
      errors: 0,
    }

    if (signal?.aborted) {
      return summary
    }

    const state = this.store.load(lock)
    const nowMs = this.now().getTime()

    if (isBackoffActive(state.auth_backoff_until, nowMs)) {
      summary.backoffSkipped += this.repos.length
      this.logger({
        level: "warn",
        event: "auth_backoff_active",
        source_id: this.sourceId,
        backoff_until: state.auth_backoff_until,
      })
      return summary
    }

    if (isBackoffActive(state.rate_limit_until, nowMs)) {
      summary.backoffSkipped += this.repos.length
      this.logger({
        level: "warn",
        event: "rate_limit_backoff_active",
        source_id: this.sourceId,
        backoff_until: state.rate_limit_until,
      })
      return summary
    }

    const client = new Client({
      name: "postperch-github-source",
      version: GITHUB_SOURCE_VERSION,
    })
    const transport = new StreamableHTTPClientTransport(this.postperchUrl, {
      fetch: this.mcpFetchImpl,
      requestInit: { redirect: "manual" },
    })

    try {
      try {
        await client.connect(transport)
      } catch (error) {
        summary.errors += 1
        this.logger({
          level: "error",
          event: "gateway_connect_error",
          source_id: this.sourceId,
          error: error instanceof Error ? error.message : String(error),
        })
        return summary
      }

      for (const spec of this.repos) {
        if (signal?.aborted) {
          break
        }
        const repoState = this.getOrCreateRepoState(state, spec.key)
        const metaResult = await this.fetchAndValidateRepoMeta(
          spec,
          state,
          repoState,
          lock,
          summary,
          signal,
        )
        if (metaResult.control === "stop_cycle") {
          break
        }
        if (metaResult.meta === undefined) {
          continue
        }

        if (metaResult.meta.private && !this.allowPrivate) {
          summary.errors += 1
          this.logger({
            level: "error",
            event: "repo_private_not_allowed",
            source_id: this.sourceId,
            repo: metaResult.meta.fullName,
            message:
              "Private repository refused because --allow-private is not enabled",
          })
          continue
        }

        // Flush any unknown-outcome pending emissions across both streams BEFORE baseline resets or
        // scanning GitHub, preserving each pending record's original repo_id, visibility badge, and external_id.
        const flushedAll = await this.flushRepoPendingEmissions(
          client,
          metaResult.meta.fullName,
          state,
          repoState,
          lock,
          summary,
        )
        if (!flushedAll) {
          continue
        }

        this.reconcileRepoBaseline(metaResult.meta, state, repoState, lock)

        const issuesControl = await this.syncIssuesStream(
          client,
          spec,
          metaResult.meta,
          state,
          repoState,
          lock,
          summary,
          signal,
        )
        if (issuesControl === "stop_cycle" || signal?.aborted) {
          break
        }

        const pullsControl = await this.syncPullsStream(
          client,
          spec,
          metaResult.meta,
          state,
          repoState,
          lock,
          summary,
          signal,
        )
        if (pullsControl === "stop_cycle" || signal?.aborted) {
          break
        }
      }
    } finally {
      try {
        await transport.terminateSession()
      } catch {
        // Best-effort session cleanup.
      }
      await Promise.allSettled([client.close(), transport.close()])
    }

    this.logger({
      level: "info",
      event: "sync_completed",
      source_id: this.sourceId,
      ...summary,
    })
    return summary
  }

  private getOrCreateRepoState(
    state: CheckpointState,
    repoKey: string,
  ): RepoCheckpointState {
    let repoState = state.repos[repoKey]
    if (repoState === undefined) {
      repoState = createEmptyRepoState()
      state.repos[repoKey] = repoState
    }
    return repoState
  }

  private reconcileRepoBaseline(
    meta: GitHubRepoMeta,
    state: CheckpointState,
    repoState: RepoCheckpointState,
    lock: CheckpointLockHandle,
  ): void {
    const repoIdChanged =
      repoState.repo_id !== undefined && repoState.repo_id !== meta.id
    const visibilityChanged =
      repoState.private !== undefined && repoState.private !== meta.private

    if (repoIdChanged) {
      const previousRepoId = repoState.repo_id
      repoState.repo_id = meta.id
      repoState.canonical_name = meta.fullName
      repoState.private = meta.private
      repoState.baseline_epoch = 1
      repoState.issues = { consecutive_errors: 0 }
      repoState.pulls = { consecutive_errors: 0 }
      repoState.items = {}
      this.store.saveAtomic(state, lock)
      this.logger({
        level: "warn",
        event: "repo_identity_reset",
        source_id: this.sourceId,
        repo: meta.fullName,
        previous_repo_id: previousRepoId,
        repo_id: meta.id,
      })
      return
    }

    if (visibilityChanged) {
      const previousPrivate = repoState.private
      repoState.repo_id = meta.id
      repoState.canonical_name = meta.fullName
      repoState.private = meta.private
      repoState.baseline_epoch = (repoState.baseline_epoch ?? 1) + 1
      repoState.issues = { consecutive_errors: 0 }
      repoState.pulls = { consecutive_errors: 0 }
      repoState.items = {}
      this.store.saveAtomic(state, lock)
      this.logger({
        level: "warn",
        event: "repo_visibility_reset",
        source_id: this.sourceId,
        repo: meta.fullName,
        previous_private: previousPrivate,
        private: meta.private,
        baseline_epoch: repoState.baseline_epoch,
      })
      return
    }

    const needsInit =
      repoState.repo_id !== meta.id ||
      repoState.canonical_name !== meta.fullName ||
      repoState.private !== meta.private ||
      repoState.baseline_epoch === undefined
    if (needsInit) {
      repoState.repo_id = meta.id
      repoState.canonical_name = meta.fullName
      repoState.private = meta.private
      repoState.baseline_epoch = repoState.baseline_epoch ?? 1
      this.store.saveAtomic(state, lock)
    }
  }

  private handleGitHubError(
    error: unknown,
    context: {
      spec: GitHubRepoSpec
      stream: "meta" | GitHubStreamKind
      state: CheckpointState
      repoState: RepoCheckpointState
      lock: CheckpointLockHandle
      summary: GitHubSyncSummary
    },
  ): CycleControl {
    context.summary.errors += 1
    const nowMs = this.now().getTime()
    const ghError =
      error instanceof GitHubRequestError
        ? error
        : new GitHubRequestError(
            "transient_error",
            error instanceof Error ? error.message : String(error),
          )

    if (ghError.category === "auth_failed") {
      const nextCount = (context.state.auth_consecutive_errors ?? 0) + 1
      const waitMs = computeExponentialBackoffMs(
        nextCount,
        AUTH_BASE_BACKOFF_MS,
        AUTH_MAX_BACKOFF_MS,
      )
      context.state.auth_consecutive_errors = nextCount
      context.state.auth_backoff_until = new Date(nowMs + waitMs).toISOString()
      this.store.saveAtomic(context.state, context.lock)
      this.logger({
        level: "error",
        event: "github_auth_error",
        source_id: this.sourceId,
        repo: context.spec.fullName,
        stream: context.stream,
        status: ghError.status,
        backoff_until: context.state.auth_backoff_until,
        error: ghError.message,
      })
      return "stop_cycle"
    }

    if (ghError.category === "rate_limited") {
      const waitMs = ghError.retryAfterMs ?? HARD_BASE_BACKOFF_MS
      context.state.rate_limit_until = new Date(nowMs + waitMs).toISOString()
      this.store.saveAtomic(context.state, context.lock)
      this.logger({
        level: "warn",
        event: "github_rate_limited",
        source_id: this.sourceId,
        repo: context.spec.fullName,
        stream: context.stream,
        status: ghError.status,
        backoff_until: context.state.rate_limit_until,
        error: ghError.message,
      })
      return "stop_cycle"
    }

    const isTransient =
      ghError.category === "transient_error" ||
      ghError.category === "response_too_large" ||
      ghError.category === "invalid_response"
    const baseMs = isTransient
      ? TRANSIENT_BASE_BACKOFF_MS
      : HARD_BASE_BACKOFF_MS
    const maxMs = isTransient ? TRANSIENT_MAX_BACKOFF_MS : HARD_MAX_BACKOFF_MS

    let backoffUntil: string
    if (context.stream === "meta") {
      const nextCount = (context.repoState.meta_consecutive_errors ?? 0) + 1
      const waitMs = computeExponentialBackoffMs(nextCount, baseMs, maxMs)
      backoffUntil = new Date(nowMs + waitMs).toISOString()
      context.repoState.meta_consecutive_errors = nextCount
      context.repoState.meta_backoff_until = backoffUntil
    } else {
      const streamState =
        context.stream === "issues"
          ? context.repoState.issues
          : context.repoState.pulls
      const nextCount = streamState.consecutive_errors + 1
      const waitMs = computeExponentialBackoffMs(nextCount, baseMs, maxMs)
      backoffUntil = new Date(nowMs + waitMs).toISOString()
      streamState.consecutive_errors = nextCount
      streamState.backoff_until = backoffUntil
    }

    this.store.saveAtomic(context.state, context.lock)
    this.logger({
      level: "error",
      event: `github_${ghError.category}`,
      source_id: this.sourceId,
      repo: context.spec.fullName,
      stream: context.stream,
      status: ghError.status,
      backoff_until: backoffUntil,
      error: ghError.message,
    })
    return "continue"
  }

  private async fetchAndValidateRepoMeta(
    spec: GitHubRepoSpec,
    state: CheckpointState,
    repoState: RepoCheckpointState,
    lock: CheckpointLockHandle,
    summary: GitHubSyncSummary,
    signal?: AbortSignal,
  ): Promise<{ control: CycleControl; meta?: GitHubRepoMeta }> {
    const nowMs = this.now().getTime()
    if (isBackoffActive(repoState.meta_backoff_until, nowMs)) {
      summary.backoffSkipped += 1
      this.logger({
        level: "warn",
        event: "repo_meta_backoff_active",
        source_id: this.sourceId,
        repo: spec.fullName,
        backoff_until: repoState.meta_backoff_until,
      })
      return { control: "continue" }
    }

    const cachedEntry = this.repoMetaCache.get(spec.key)

    try {
      const fetchOptions: {
        expected: { spec: GitHubRepoSpec; stream: "meta" }
        etag?: string
        signal?: AbortSignal
      } = {
        expected: { spec, stream: "meta" },
      }
      if (cachedEntry !== undefined) {
        fetchOptions.etag = cachedEntry.etag
      }
      if (signal !== undefined) {
        fetchOptions.signal = signal
      }
      const res = await this.apiClient.fetchJson<unknown>(
        buildRepoMetaUrl(spec),
        fetchOptions,
      )

      delete state.auth_backoff_until
      delete state.auth_consecutive_errors
      delete state.rate_limit_until
      delete repoState.meta_backoff_until
      delete repoState.meta_consecutive_errors

      if (res.notModified && cachedEntry !== undefined) {
        // Strictly reuse the exact verified metadata bound 1-to-1 to this ETag (never stale checkpoint fields).
        if (res.etag !== null && res.etag.length > 0) {
          this.repoMetaCache.set(spec.key, {
            etag: res.etag,
            meta: cachedEntry.meta,
          })
        }
        return {
          control: "continue",
          meta: cachedEntry.meta,
        }
      }

      let meta: GitHubRepoMeta
      try {
        meta = parseRepoMetaPayload(res.data, spec)
      } catch (parseError) {
        throw new GitHubRequestError(
          "invalid_response",
          parseError instanceof Error ? parseError.message : String(parseError),
          { cause: parseError },
        )
      }

      if (res.etag !== null && res.etag.length > 0) {
        this.repoMetaCache.set(spec.key, { etag: res.etag, meta })
      } else {
        this.repoMetaCache.delete(spec.key)
      }
      return { control: "continue", meta }
    } catch (error) {
      if (signal?.aborted) {
        return { control: "stop_cycle" }
      }
      const control = this.handleGitHubError(error, {
        spec,
        stream: "meta",
        state,
        repoState,
        lock,
        summary,
      })
      return { control }
    }
  }

  private async ingestMessageStrict(
    client: Client,
    message: FormattedGitHubMessage,
    summary: GitHubSyncSummary,
  ): Promise<void> {
    const args: Record<string, unknown> = {
      source_id: this.sourceId,
      external_id: message.external_id,
      kind: message.kind,
      title: message.title,
      content: message.content,
      content_type: message.content_type,
      original_url: message.original_url,
      metadata: message.metadata,
    }
    if (message.occurred_at !== undefined) {
      args.occurred_at = message.occurred_at
    }

    const res = await client.callTool({
      name: "message_create",
      arguments: args,
    })

    const contentList = Array.isArray(res.content) ? res.content : []
    const first = contentList[0] as { type?: string; text?: string } | undefined
    let payload: unknown = res.structuredContent
    if (
      payload === undefined &&
      first?.type === "text" &&
      typeof first.text === "string"
    ) {
      try {
        payload = JSON.parse(first.text)
      } catch {
        throw new Error(
          `Invalid message_create response JSON for "${message.external_id}"`,
        )
      }
    }

    if (res.isError) {
      throw new Error(
        `message_create failed for "${message.external_id}": ${JSON.stringify(payload)}`,
      )
    }

    if (!isPlainRecord(payload)) {
      throw new Error(
        `Unconfirmed message_create response for "${message.external_id}": missing response payload`,
      )
    }
    if (typeof payload.deduplicated !== "boolean") {
      throw new Error(
        `Unconfirmed message_create response for "${message.external_id}": missing boolean deduplicated`,
      )
    }
    if (!isPlainRecord(payload.message)) {
      throw new Error(
        `Unconfirmed message_create response for "${message.external_id}": missing message object`,
      )
    }
    const confirmed = payload.message
    if (
      typeof confirmed.id !== "string" ||
      confirmed.id.trim().length === 0 ||
      confirmed.source_id !== this.sourceId ||
      confirmed.external_id !== message.external_id ||
      confirmed.kind !== message.kind
    ) {
      throw new Error(
        `Unconfirmed message_create response for "${message.external_id}": returned message identity mismatch`,
      )
    }

    if (payload.deduplicated) {
      summary.deduplicated += 1
    } else {
      summary.created += 1
    }
  }

  private async flushRepoPendingEmissions(
    client: Client,
    repoFullName: string,
    state: CheckpointState,
    repoState: RepoCheckpointState,
    lock: CheckpointLockHandle,
    summary: GitHubSyncSummary,
  ): Promise<boolean> {
    for (const streamName of ["issues", "pulls"] as const) {
      const streamState = repoState[streamName]
      const pending = streamState.pending
      if (pending === undefined) {
        continue
      }
      if (pending.private && !this.allowPrivate) {
        summary.errors += 1
        this.logger({
          level: "error",
          event: "pending_private_not_allowed",
          source_id: this.sourceId,
          repo: repoFullName,
          stream: streamName,
          message:
            "Refusing to replay pending private-repository message while --allow-private is disabled",
        })
        return false
      }
      try {
        await this.ingestMessageStrict(client, pending.message, summary)
      } catch (ingestError) {
        summary.errors += 1
        this.logger({
          level: "error",
          event: "pending_replay_error",
          source_id: this.sourceId,
          repo: repoFullName,
          stream: pending.stream,
          external_id: pending.message.external_id,
          error:
            ingestError instanceof Error
              ? ingestError.message
              : String(ingestError),
        })
        return false
      }

      repoState.items[pending.item_key] = {
        seq: pending.seq,
        snapshot: pending.snapshot,
      }
      delete streamState.pending
      this.store.saveAtomic(state, lock)
    }
    return true
  }

  private async emitWithConfirmation(params: {
    client: Client
    meta: GitHubRepoMeta
    baselineEpoch: number
    stream: GitHubStreamKind
    itemKey: string
    seq: number
    snapshot: NormalizedSnapshot
    message: FormattedGitHubMessage
    state: CheckpointState
    repoState: RepoCheckpointState
    lock: CheckpointLockHandle
    summary: GitHubSyncSummary
  }): Promise<boolean> {
    const streamState = params.repoState[params.stream]
    // Persist the exact pending emission on this stream BEFORE calling message_create so an unknown
    // outcome or crash can always replay the exact same external_id even if GitHub changes afterward.
    streamState.pending = {
      repo_id: params.meta.id,
      private: params.meta.private,
      baseline_epoch: params.baselineEpoch,
      stream: params.stream,
      item_key: params.itemKey,
      seq: params.seq,
      snapshot: params.snapshot,
      message: params.message,
    }
    this.store.saveAtomic(params.state, params.lock)

    try {
      await this.ingestMessageStrict(
        params.client,
        params.message,
        params.summary,
      )
    } catch (ingestError) {
      params.summary.errors += 1
      this.logger({
        level: "error",
        event: "item_ingest_error",
        source_id: this.sourceId,
        repo: params.meta.fullName,
        stream: params.stream,
        external_id: params.message.external_id,
        error:
          ingestError instanceof Error
            ? ingestError.message
            : String(ingestError),
      })
      return false
    }

    params.repoState.items[params.itemKey] = {
      seq: params.seq,
      snapshot: params.snapshot,
    }
    delete streamState.pending
    this.store.saveAtomic(params.state, params.lock)
    return true
  }

  private async syncIssuesStream(
    client: Client,
    spec: GitHubRepoSpec,
    meta: GitHubRepoMeta,
    state: CheckpointState,
    repoState: RepoCheckpointState,
    lock: CheckpointLockHandle,
    summary: GitHubSyncSummary,
    signal?: AbortSignal,
  ): Promise<CycleControl> {
    const nowIso = this.now().toISOString()
    const nowMs = Date.parse(nowIso)
    const streamState = repoState.issues
    const baselineEpoch = repoState.baseline_epoch ?? 1

    if (isBackoffActive(streamState.backoff_until, nowMs)) {
      summary.backoffSkipped += 1
      this.logger({
        level: "warn",
        event: "stream_backoff_active",
        source_id: this.sourceId,
        repo: meta.fullName,
        stream: "issues",
        backoff_until: streamState.backoff_until,
      })
      return "continue"
    }

    const historyFloor =
      streamState.history_floor ??
      floorToSecondIso(subtractMsIso(nowIso, this.initialLookbackMs))
    streamState.history_floor = historyFloor

    let logicalSince: string
    let currentUrl: string
    let pageIndex: number
    let candidateWatermark: string | undefined
    let previousPassIds: number[] | undefined
    let currentPassIds: Set<number>

    if (streamState.resume !== undefined) {
      logicalSince = streamState.resume.logical_since
      currentUrl = streamState.resume.next_url
      pageIndex = streamState.resume.page_index
      candidateWatermark = streamState.resume.candidate_watermark
      previousPassIds =
        streamState.resume.previous_pass_ids !== undefined
          ? [...streamState.resume.previous_pass_ids]
          : undefined
      currentPassIds = new Set(streamState.resume.current_pass_ids ?? [])
    } else {
      logicalSince =
        streamState.watermark !== undefined
          ? (maxIso(
              floorToSecondIso(
                subtractMsIso(streamState.watermark, this.overlapMs),
              ),
              historyFloor,
            ) ?? historyFloor)
          : historyFloor
      pageIndex = 1
      currentUrl = buildIssuesPageUrl(spec, {
        since: toGitHubSinceParam(logicalSince),
        perPage: this.perPage,
      })
      candidateWatermark = streamState.watermark
      previousPassIds = undefined
      currentPassIds = new Set()
    }

    const persistResume = (targetUrl: string): void => {
      const resumeState: NonNullable<typeof streamState.resume> = {
        logical_since: logicalSince,
        next_url: targetUrl,
        page_index: pageIndex,
      }
      if (candidateWatermark !== undefined) {
        resumeState.candidate_watermark = candidateWatermark
      }
      if (previousPassIds !== undefined) {
        resumeState.previous_pass_ids = [...previousPassIds]
      }
      if (currentPassIds.size > 0) {
        resumeState.current_pass_ids = [...currentPassIds].sort((a, b) => a - b)
      }
      streamState.resume = resumeState
    }

    for (
      let pageCount = 0;
      pageCount < this.maxPagesPerStream;
      pageCount += 1
    ) {
      if (signal?.aborted) {
        return "stop_cycle"
      }

      let res
      let nextUrl: string | undefined
      try {
        const fetchOptions: {
          expected: { spec: GitHubRepoSpec; repoId: number; stream: "issues" }
          signal?: AbortSignal
        } = {
          expected: { spec, repoId: meta.id, stream: "issues" },
        }
        if (signal !== undefined) {
          fetchOptions.signal = signal
        }
        res = await this.apiClient.fetchJson<unknown>(currentUrl, fetchOptions)
        if (!Array.isArray(res.data)) {
          throw new GitHubRequestError(
            "invalid_response",
            "GitHub issues response must be a JSON array",
          )
        }
        nextUrl = this.apiClient.parseNextLink(res.linkHeader, currentUrl, {
          spec,
          repoId: meta.id,
          stream: "issues",
        })
      } catch (error) {
        if (signal?.aborted) {
          return "stop_cycle"
        }
        return this.handleGitHubError(error, {
          spec,
          stream: "issues",
          state,
          repoState,
          lock,
          summary,
        })
      }

      summary.pagesFetched += 1
      let pageMaxUpdatedAt: string | undefined
      let pageMaxAtOrBeforeAnchor: string | undefined
      let crossedAnchorOnMultiPage = false

      for (const rawItem of res.data) {
        if (signal?.aborted) {
          return "stop_cycle"
        }
        const rawUpdated = extractRawUpdatedAt(rawItem)
        const rawNum = extractRawItemNumber(rawItem)
        pageMaxUpdatedAt = maxIso(pageMaxUpdatedAt, rawUpdated)

        if (rawUpdated !== undefined) {
          const cmpAnchor = compareIso(rawUpdated, logicalSince)
          if (cmpAnchor > 0) {
            // On a multi-page pass over `<= logicalSince`, stop at the first item `> logicalSince`
            // without jumping to this cross-page timestamp (which could skip left-shifted items).
            if (pageIndex > 1) {
              crossedAnchorOnMultiPage = true
              break
            }
          } else {
            pageMaxAtOrBeforeAnchor = maxIso(
              pageMaxAtOrBeforeAnchor,
              rawUpdated,
            )
            if (rawNum !== undefined) {
              // Track every raw item number (both issues and PRs) occupying slots in `<= logicalSince`.
              currentPassIds.add(rawNum)
            }
          }
        }

        if (isPullRequestOnIssuesEndpoint(rawItem)) {
          continue
        }

        let item
        try {
          item = parseIssueItem(rawItem, this.token)
        } catch (parseError) {
          return this.handleGitHubError(
            new GitHubRequestError(
              "invalid_response",
              parseError instanceof Error
                ? parseError.message
                : String(parseError),
              { cause: parseError },
            ),
            { spec, stream: "issues", state, repoState, lock, summary },
          )
        }

        pageMaxUpdatedAt = maxIso(pageMaxUpdatedAt, item.updatedAt)
        const cmpAnchor = compareIso(item.updatedAt, logicalSince)
        if (cmpAnchor <= 0) {
          pageMaxAtOrBeforeAnchor = maxIso(
            pageMaxAtOrBeforeAnchor,
            item.updatedAt,
          )
          currentPassIds.add(item.number)
        } else if (pageIndex > 1) {
          crossedAnchorOnMultiPage = true
          break
        }

        // Items returned from the `logical_since - 1s` query buffer older than `history_floor`
        // participate in page-slot tracking above, but are never ingested.
        if (compareIso(item.updatedAt, historyFloor) < 0) {
          continue
        }

        summary.itemsScanned += 1

        const itemKey = `issue:${String(item.number)}`
        const prev = repoState.items[itemKey]
        if (snapshotsEqual(prev?.snapshot, item.snapshot)) {
          summary.unchangedSkipped += 1
          continue
        }

        const nextSeq = (prev?.seq ?? 0) + 1
        const message = formatGitHubMessage({
          spec,
          repoId: meta.id,
          baselineEpoch,
          canonicalFullName: meta.fullName,
          isPrivate: meta.private,
          item,
          prevSnapshot: prev?.snapshot,
          seq: nextSeq,
          maxContentBytes: this.maxContentBytes,
          ...(this.token !== undefined ? { token: this.token } : {}),
        })

        // Save current page cursor alongside pending emission before calling message_create.
        persistResume(currentUrl)
        const ok = await this.emitWithConfirmation({
          client,
          meta,
          baselineEpoch,
          stream: "issues",
          itemKey,
          seq: nextSeq,
          snapshot: item.snapshot,
          message,
          state,
          repoState,
          lock,
          summary,
        })
        if (!ok) {
          return "continue"
        }
      }

      streamState.consecutive_errors = 0
      delete streamState.backoff_until

      // Single atomic HTTP response on page 1 cannot suffer cross-page left-shifts.
      if (pageIndex === 1) {
        candidateWatermark = maxIso(candidateWatermark, pageMaxUpdatedAt)
        if (nextUrl === undefined) {
          streamState.watermark =
            maxIso(streamState.watermark, candidateWatermark, historyFloor) ??
            nowIso
          delete streamState.resume
          this.store.saveAtomic(state, lock)
          break
        }
        if (
          pageMaxUpdatedAt !== undefined &&
          compareIso(pageMaxUpdatedAt, logicalSince) > 0
        ) {
          // Single atomic page already covered every item `< pageMaxUpdatedAt`.
          // Re-anchor cleanly to `logicalSince = pageMaxUpdatedAt` (queried from `pageMaxUpdatedAt - 1s`).
          logicalSince = floorToSecondIso(pageMaxUpdatedAt)
          pageIndex = 1
          previousPassIds = undefined
          currentPassIds = new Set()
          currentUrl = buildIssuesPageUrl(spec, {
            since: toGitHubSinceParam(logicalSince),
            perPage: this.perPage,
          })
          persistResume(currentUrl)
          this.store.saveAtomic(state, lock)
          continue
        }
        // Entire page 1 stayed `<= logicalSince` and more pages exist -> enter multi-page pass.
        pageIndex = 2
        currentUrl = nextUrl
        persistResume(currentUrl)
        this.store.saveAtomic(state, lock)
        continue
      }

      // Multi-page pass (`pageIndex >= 2`) over `<= logicalSince`.
      candidateWatermark = maxIso(candidateWatermark, pageMaxAtOrBeforeAnchor)
      if (crossedAnchorOnMultiPage || nextUrl === undefined) {
        const sortedCurrent = [...currentPassIds].sort((a, b) => a - b)
        const converged =
          previousPassIds !== undefined &&
          numberArraysEqual(previousPassIds, sortedCurrent)

        if (!converged) {
          // Compare complete anchor sets across consecutive full passes (never cumulative)
          // so any left-shift during scan or verification forces another full pass until stable.
          previousPassIds = sortedCurrent
          currentPassIds = new Set()
          pageIndex = 1
          currentUrl = buildIssuesPageUrl(spec, {
            since: toGitHubSinceParam(logicalSince),
            perPage: this.perPage,
          })
          persistResume(currentUrl)
          this.store.saveAtomic(state, lock)
          continue
        }

        // Fixed point reached for `<= logicalSince`.
        // Never jump to a cross-page timestamp observed on page >= 2 (which could have skipped an item
        // if an anchor item moved right before that trailing page); advance to `logicalSince + 1s`
        // from page 1 and let the atomic first page advance safely across any sparse gap.
        if (crossedAnchorOnMultiPage) {
          logicalSince = addSecondsIso(logicalSince, 1)
          pageIndex = 1
          previousPassIds = undefined
          currentPassIds = new Set()
          currentUrl = buildIssuesPageUrl(spec, {
            since: toGitHubSinceParam(logicalSince),
            perPage: this.perPage,
          })
          persistResume(currentUrl)
          this.store.saveAtomic(state, lock)
          continue
        }

        streamState.watermark =
          maxIso(streamState.watermark, candidateWatermark, historyFloor) ??
          nowIso
        delete streamState.resume
        this.store.saveAtomic(state, lock)
        break
      }

      pageIndex += 1
      currentUrl = nextUrl
      persistResume(currentUrl)
      this.store.saveAtomic(state, lock)
    }

    return "continue"
  }

  private async syncPullsStream(
    client: Client,
    spec: GitHubRepoSpec,
    meta: GitHubRepoMeta,
    state: CheckpointState,
    repoState: RepoCheckpointState,
    lock: CheckpointLockHandle,
    summary: GitHubSyncSummary,
    signal?: AbortSignal,
  ): Promise<CycleControl> {
    const nowIso = this.now().toISOString()
    const nowMs = Date.parse(nowIso)
    const streamState = repoState.pulls
    const baselineEpoch = repoState.baseline_epoch ?? 1

    if (isBackoffActive(streamState.backoff_until, nowMs)) {
      summary.backoffSkipped += 1
      this.logger({
        level: "warn",
        event: "stream_backoff_active",
        source_id: this.sourceId,
        repo: meta.fullName,
        stream: "pulls",
        backoff_until: streamState.backoff_until,
      })
      return "continue"
    }

    let currentUrl: string
    let stopBefore: string
    let candidateWatermark: string
    let isFirstPageOfSweep: boolean

    if (streamState.resume !== undefined) {
      currentUrl = streamState.resume.next_url
      stopBefore = streamState.resume.stop_before
      candidateWatermark = streamState.resume.candidate_watermark
      isFirstPageOfSweep = false
    } else {
      const historyFloor =
        streamState.history_floor ??
        subtractMsIso(nowIso, this.initialLookbackMs)
      streamState.history_floor = historyFloor
      stopBefore =
        streamState.watermark !== undefined
          ? (maxIso(
              subtractMsIso(streamState.watermark, this.overlapMs),
              historyFloor,
            ) ?? historyFloor)
          : historyFloor
      candidateWatermark = streamState.watermark ?? historyFloor
      currentUrl = buildPullsPageUrl(spec, { perPage: this.perPage })
      isFirstPageOfSweep = true
    }

    for (
      let pageCount = 0;
      pageCount < this.maxPagesPerStream;
      pageCount += 1
    ) {
      if (signal?.aborted) {
        return "stop_cycle"
      }

      let res
      let nextUrl: string | undefined
      try {
        const fetchOptions: {
          expected: { spec: GitHubRepoSpec; repoId: number; stream: "pulls" }
          signal?: AbortSignal
        } = {
          expected: { spec, repoId: meta.id, stream: "pulls" },
        }
        if (signal !== undefined) {
          fetchOptions.signal = signal
        }
        res = await this.apiClient.fetchJson<unknown>(currentUrl, fetchOptions)
        if (!Array.isArray(res.data)) {
          throw new GitHubRequestError(
            "invalid_response",
            "GitHub pulls response must be a JSON array",
          )
        }
        nextUrl = this.apiClient.parseNextLink(res.linkHeader, currentUrl, {
          spec,
          repoId: meta.id,
          stream: "pulls",
        })
      } catch (error) {
        if (signal?.aborted) {
          return "stop_cycle"
        }
        return this.handleGitHubError(error, {
          spec,
          stream: "pulls",
          state,
          repoState,
          lock,
          summary,
        })
      }

      summary.pagesFetched += 1

      const parsedItems = []
      try {
        for (const rawItem of res.data) {
          parsedItems.push(parsePullRequestItem(rawItem, this.token))
        }
      } catch (parseError) {
        return this.handleGitHubError(
          new GitHubRequestError(
            "invalid_response",
            parseError instanceof Error
              ? parseError.message
              : String(parseError),
            { cause: parseError },
          ),
          { spec, stream: "pulls", state, repoState, lock, summary },
        )
      }

      if (isFirstPageOfSweep) {
        let pageMaxUpdatedAt: string | undefined
        for (const item of parsedItems) {
          pageMaxUpdatedAt = maxIso(pageMaxUpdatedAt, item.updatedAt)
        }
        if (
          pageMaxUpdatedAt !== undefined &&
          compareIso(pageMaxUpdatedAt, stopBefore) >= 0
        ) {
          candidateWatermark =
            maxIso(streamState.watermark, pageMaxUpdatedAt) ?? pageMaxUpdatedAt
        } else {
          candidateWatermark =
            maxIso(
              streamState.watermark,
              streamState.history_floor,
              stopBefore,
            ) ?? stopBefore
        }
        isFirstPageOfSweep = false
      }

      let reachedBoundary = false

      for (const item of parsedItems) {
        if (signal?.aborted) {
          return "stop_cycle"
        }

        // Strict `<` ensures items sharing the exact `stopBefore` second across pages are never skipped.
        if (compareIso(item.updatedAt, stopBefore) < 0) {
          reachedBoundary = true
          break
        }

        summary.itemsScanned += 1

        const itemKey = `pr:${String(item.number)}`
        const prev = repoState.items[itemKey]
        if (snapshotsEqual(prev?.snapshot, item.snapshot)) {
          summary.unchangedSkipped += 1
          continue
        }

        const nextSeq = (prev?.seq ?? 0) + 1
        const message = formatGitHubMessage({
          spec,
          repoId: meta.id,
          baselineEpoch,
          canonicalFullName: meta.fullName,
          isPrivate: meta.private,
          item,
          prevSnapshot: prev?.snapshot,
          seq: nextSeq,
          maxContentBytes: this.maxContentBytes,
          ...(this.token !== undefined ? { token: this.token } : {}),
        })

        streamState.resume = {
          next_url: currentUrl,
          stop_before: stopBefore,
          candidate_watermark: candidateWatermark,
        }
        const ok = await this.emitWithConfirmation({
          client,
          meta,
          baselineEpoch,
          stream: "pulls",
          itemKey,
          seq: nextSeq,
          snapshot: item.snapshot,
          message,
          state,
          repoState,
          lock,
          summary,
        })
        if (!ok) {
          return "continue"
        }
      }

      streamState.consecutive_errors = 0
      delete streamState.backoff_until

      if (reachedBoundary || nextUrl === undefined) {
        streamState.watermark =
          maxIso(streamState.watermark, candidateWatermark) ?? nowIso
        delete streamState.resume
        this.store.saveAtomic(state, lock)
        break
      }

      streamState.resume = {
        next_url: nextUrl,
        stop_before: stopBefore,
        candidate_watermark: candidateWatermark,
      }
      this.store.saveAtomic(state, lock)
      currentUrl = nextUrl
    }

    return "continue"
  }
}
