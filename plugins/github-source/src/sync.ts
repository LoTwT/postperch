import { Client } from "@modelcontextprotocol/sdk/client/index.js"
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js"
import {
  buildIssuesPageUrl,
  buildPullsPageUrl,
  buildRepoMetaUrl,
  GITHUB_SOURCE_VERSION,
  GitHubApiClient,
  GitHubRequestError,
  parseNextLinkUrl,
  parseRepoWhitelist,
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
  type GitHubSyncSummary,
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
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) {
    return undefined
  }
  const value = (raw as Record<string, unknown>).updated_at
  if (typeof value !== "string" || value.trim().length === 0) {
    return undefined
  }
  const ms = Date.parse(value)
  return Number.isFinite(ms) ? new Date(ms).toISOString() : undefined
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
  logger?: GitHubLogger
  now?: () => Date
}

type CycleControl = "continue" | "stop_cycle"

export class GitHubSourceSyncer {
  private readonly postperchUrl: URL
  private readonly sourceId: string
  private readonly repos: GitHubRepoSpec[]
  private readonly allowPrivate: boolean
  private readonly initialLookbackMs: number
  private readonly overlapMs: number
  private readonly perPage: number
  private readonly maxPagesPerStream: number
  private readonly maxContentBytes: number
  private readonly apiClient: GitHubApiClient
  private readonly store: CheckpointStore
  private readonly logger: GitHubLogger
  private readonly now: () => Date
  private readonly repoMetaEtags = new Map<string, string>()

  constructor(options: GitHubSyncerOptions) {
    let parsedUrl: URL
    try {
      parsedUrl = new URL(options.postperchUrl)
    } catch {
      throw new Error(`Invalid postperchUrl "${options.postperchUrl}"`)
    }
    if (parsedUrl.protocol !== "http:" && parsedUrl.protocol !== "https:") {
      throw new Error(
        `Invalid postperchUrl "${options.postperchUrl}": expected http or https`,
      )
    }
    if (options.sourceId.trim().length === 0) {
      throw new Error("Invalid sourceId: must be a non-empty string")
    }

    this.repos = parseRepoWhitelist(options.repos)
    this.allowPrivate = options.allowPrivate ?? false

    const trimmedToken = options.token?.trim()
    if (
      this.allowPrivate &&
      (trimmedToken === undefined || trimmedToken.length === 0)
    ) {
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
    if (!Number.isInteger(this.maxContentBytes) || this.maxContentBytes < 256) {
      throw new Error(
        "Invalid maxContentBytes: must be an integer >= 256 bytes",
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
    this.store = new CheckpointStore(options.stateFilePath, this.sourceId)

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
    if (trimmedToken !== undefined && trimmedToken.length > 0) {
      apiOptions.token = trimmedToken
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

  acquireInstanceLock(): CheckpointLockHandle {
    return this.store.acquireLock()
  }

  async syncOnce(
    signal?: AbortSignal,
    options?: { heldLock?: CheckpointLockHandle },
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

    const ownLock =
      options?.heldLock === undefined ? this.store.acquireLock() : undefined

    try {
      const state = this.store.load()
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
      const transport = new StreamableHTTPClientTransport(this.postperchUrl)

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

          const issuesControl = await this.syncIssuesStream(
            client,
            spec,
            metaResult.meta,
            state,
            repoState,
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
    } finally {
      ownLock?.release()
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

  private handleGitHubError(
    error: unknown,
    context: {
      spec: GitHubRepoSpec
      stream: "meta" | "issues" | "pulls"
      state: CheckpointState
      repoState: RepoCheckpointState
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
      this.store.saveAtomic(context.state)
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
      this.store.saveAtomic(context.state)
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

    this.store.saveAtomic(context.state)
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

    const canUseCachedMeta =
      repoState.repo_id !== undefined &&
      repoState.canonical_name !== undefined &&
      typeof repoState.private === "boolean"
    const cachedEtag = canUseCachedMeta
      ? this.repoMetaEtags.get(spec.key)
      : undefined

    try {
      const fetchOptions: {
        expected: { spec: GitHubRepoSpec; stream: "meta" }
        etag?: string
        signal?: AbortSignal
      } = {
        expected: { spec, stream: "meta" },
      }
      if (cachedEtag !== undefined) {
        fetchOptions.etag = cachedEtag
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

      if (res.notModified && canUseCachedMeta) {
        return {
          control: "continue",
          meta: {
            id: repoState.repo_id as number,
            fullName: repoState.canonical_name as string,
            private: repoState.private as boolean,
          },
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
        this.repoMetaEtags.set(spec.key, res.etag)
      }
      repoState.repo_id = meta.id
      repoState.canonical_name = meta.fullName
      repoState.private = meta.private
      this.store.saveAtomic(state)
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
        summary,
      })
      return { control }
    }
  }

  private async ingestMessage(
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
    const payload: unknown =
      res.structuredContent ??
      (first?.type === "text" && typeof first.text === "string"
        ? JSON.parse(first.text)
        : undefined)

    if (res.isError) {
      throw new Error(
        `message_create failed for "${message.external_id}": ${JSON.stringify(payload)}`,
      )
    }

    const parsed = payload as { deduplicated?: boolean } | undefined
    if (parsed?.deduplicated === true) {
      summary.deduplicated += 1
    } else {
      summary.created += 1
    }
  }

  private async syncIssuesStream(
    client: Client,
    spec: GitHubRepoSpec,
    meta: GitHubRepoMeta,
    state: CheckpointState,
    repoState: RepoCheckpointState,
    summary: GitHubSyncSummary,
    signal?: AbortSignal,
  ): Promise<CycleControl> {
    const nowIso = this.now().toISOString()
    const nowMs = Date.parse(nowIso)
    const streamState = repoState.issues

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

    let currentUrl: string
    let sweepSince: string
    let candidateWatermark: string | undefined

    if (streamState.resume !== undefined) {
      currentUrl = streamState.resume.next_url
      sweepSince = streamState.resume.sweep_since
      candidateWatermark = streamState.resume.candidate_watermark
    } else {
      const historyFloor =
        streamState.history_floor ??
        subtractMsIso(nowIso, this.initialLookbackMs)
      streamState.history_floor = historyFloor
      sweepSince =
        streamState.watermark !== undefined
          ? (maxIso(
              subtractMsIso(streamState.watermark, this.overlapMs),
              historyFloor,
            ) ?? historyFloor)
          : historyFloor
      currentUrl = buildIssuesPageUrl(spec, {
        since: sweepSince,
        perPage: this.perPage,
      })
      candidateWatermark = streamState.watermark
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
        nextUrl = parseNextLinkUrl(res.linkHeader, currentUrl, {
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
          summary,
        })
      }

      summary.pagesFetched += 1
      let pageMaxUpdatedAt: string | undefined

      for (const rawItem of res.data) {
        if (signal?.aborted) {
          return "stop_cycle"
        }
        const rawUpdated = extractRawUpdatedAt(rawItem)
        pageMaxUpdatedAt = maxIso(pageMaxUpdatedAt, rawUpdated)

        if (isPullRequestOnIssuesEndpoint(rawItem)) {
          continue
        }

        let item
        try {
          item = parseIssueItem(rawItem)
        } catch (parseError) {
          return this.handleGitHubError(
            new GitHubRequestError(
              "invalid_response",
              parseError instanceof Error
                ? parseError.message
                : String(parseError),
              { cause: parseError },
            ),
            { spec, stream: "issues", state, repoState, summary },
          )
        }

        summary.itemsScanned += 1
        pageMaxUpdatedAt = maxIso(pageMaxUpdatedAt, item.updatedAt)

        const itemKey = `issue:${String(item.number)}`
        const prev = repoState.items[itemKey]
        if (snapshotsEqual(prev?.snapshot, item.snapshot)) {
          summary.unchangedSkipped += 1
          continue
        }

        const nextSeq = (prev?.seq ?? 0) + 1
        const message = formatGitHubMessage({
          spec,
          canonicalFullName: meta.fullName,
          isPrivate: meta.private,
          item,
          prevSnapshot: prev?.snapshot,
          seq: nextSeq,
          maxContentBytes: this.maxContentBytes,
        })

        try {
          await this.ingestMessage(client, message, summary)
        } catch (ingestError) {
          summary.errors += 1
          streamState.resume = {
            next_url: currentUrl,
            sweep_since: sweepSince,
            ...(candidateWatermark !== undefined
              ? { candidate_watermark: candidateWatermark }
              : {}),
          }
          this.store.saveAtomic(state)
          this.logger({
            level: "error",
            event: "item_ingest_error",
            source_id: this.sourceId,
            repo: meta.fullName,
            stream: "issues",
            external_id: message.external_id,
            error:
              ingestError instanceof Error
                ? ingestError.message
                : String(ingestError),
          })
          return "continue"
        }

        repoState.items[itemKey] = {
          seq: nextSeq,
          snapshot: item.snapshot,
        }
        streamState.resume = {
          next_url: currentUrl,
          sweep_since: sweepSince,
          ...(candidateWatermark !== undefined
            ? { candidate_watermark: candidateWatermark }
            : {}),
        }
        this.store.saveAtomic(state)
      }

      candidateWatermark = maxIso(candidateWatermark, pageMaxUpdatedAt)
      streamState.consecutive_errors = 0
      delete streamState.backoff_until

      if (nextUrl !== undefined) {
        streamState.resume = {
          next_url: nextUrl,
          sweep_since: sweepSince,
          ...(candidateWatermark !== undefined
            ? { candidate_watermark: candidateWatermark }
            : {}),
        }
        this.store.saveAtomic(state)
        currentUrl = nextUrl
      } else {
        streamState.watermark =
          maxIso(
            streamState.watermark,
            candidateWatermark,
            streamState.history_floor,
          ) ?? nowIso
        delete streamState.resume
        this.store.saveAtomic(state)
        break
      }
    }

    return "continue"
  }

  private async syncPullsStream(
    client: Client,
    spec: GitHubRepoSpec,
    meta: GitHubRepoMeta,
    state: CheckpointState,
    repoState: RepoCheckpointState,
    summary: GitHubSyncSummary,
    signal?: AbortSignal,
  ): Promise<CycleControl> {
    const nowIso = this.now().toISOString()
    const nowMs = Date.parse(nowIso)
    const streamState = repoState.pulls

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
        nextUrl = parseNextLinkUrl(res.linkHeader, currentUrl, {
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
          summary,
        })
      }

      summary.pagesFetched += 1

      const parsedItems = []
      try {
        for (const rawItem of res.data) {
          parsedItems.push(parsePullRequestItem(rawItem))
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
          { spec, stream: "pulls", state, repoState, summary },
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
          canonicalFullName: meta.fullName,
          isPrivate: meta.private,
          item,
          prevSnapshot: prev?.snapshot,
          seq: nextSeq,
          maxContentBytes: this.maxContentBytes,
        })

        try {
          await this.ingestMessage(client, message, summary)
        } catch (ingestError) {
          summary.errors += 1
          streamState.resume = {
            next_url: currentUrl,
            stop_before: stopBefore,
            candidate_watermark: candidateWatermark,
          }
          this.store.saveAtomic(state)
          this.logger({
            level: "error",
            event: "item_ingest_error",
            source_id: this.sourceId,
            repo: meta.fullName,
            stream: "pulls",
            external_id: message.external_id,
            error:
              ingestError instanceof Error
                ? ingestError.message
                : String(ingestError),
          })
          return "continue"
        }

        repoState.items[itemKey] = {
          seq: nextSeq,
          snapshot: item.snapshot,
        }
        streamState.resume = {
          next_url: currentUrl,
          stop_before: stopBefore,
          candidate_watermark: candidateWatermark,
        }
        this.store.saveAtomic(state)
      }

      streamState.consecutive_errors = 0
      delete streamState.backoff_until

      if (reachedBoundary || nextUrl === undefined) {
        streamState.watermark =
          maxIso(streamState.watermark, candidateWatermark) ?? nowIso
        delete streamState.resume
        this.store.saveAtomic(state)
        break
      }

      streamState.resume = {
        next_url: nextUrl,
        stop_before: stopBefore,
        candidate_watermark: candidateWatermark,
      }
      this.store.saveAtomic(state)
      currentUrl = nextUrl
    }

    return "continue"
  }
}
