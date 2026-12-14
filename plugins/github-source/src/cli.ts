#!/usr/bin/env node
import { realpathSync } from "node:fs"
import { pathToFileURL } from "node:url"
import { parseArgs } from "node:util"
import {
  parseRepoWhitelist,
  redactSecrets,
  validateLocalPostPerchUrl,
} from "./github-api.js"
import { GitHubSourceSyncer } from "./sync.js"
import {
  DEFAULT_FETCH_TIMEOUT_MS,
  DEFAULT_INITIAL_LOOKBACK_MS,
  DEFAULT_MAX_CONTENT_BYTES,
  DEFAULT_MAX_PAGES_PER_STREAM,
  DEFAULT_MAX_RESPONSE_BYTES,
  DEFAULT_OVERLAP_MS,
  DEFAULT_PER_PAGE,
  DEFAULT_TOKEN_ENV,
  MIN_MAX_CONTENT_BYTES,
} from "./types.js"

const DURATION_PATTERN = /^(\d+(?:\.\d+)?)(ms|s|m|h|d)$/
const DURATION_MULTIPLIERS: Record<string, number> = {
  ms: 1,
  s: 1000,
  m: 60_000,
  h: 3_600_000,
  d: 86_400_000,
}
const ENV_NAME_PATTERN = /^[A-Z][A-Z0-9_]*$/

function parseDurationMs(
  raw: string,
  fieldName: string,
  allowZero = false,
): number {
  const match = DURATION_PATTERN.exec(raw.trim())
  if (!match) {
    throw new Error(
      `Invalid ${fieldName} "${raw}": expected duration like "60s", "5m", "24h", or "7d"`,
    )
  }
  const amount = Number(match[1])
  const unit = match[2]
  const mult = unit === undefined ? undefined : DURATION_MULTIPLIERS[unit]
  if (
    !Number.isFinite(amount) ||
    (allowZero ? amount < 0 : amount <= 0) ||
    mult === undefined
  ) {
    throw new Error(`Invalid ${fieldName} "${raw}"`)
  }
  const ms = Math.round(amount * mult)
  if (!allowZero && ms <= 0) {
    throw new Error(`Invalid ${fieldName} "${raw}" rounds to 0ms`)
  }
  return ms
}

function parseEnvBoolean(raw: string | undefined, varName: string): boolean {
  if (raw === undefined || raw.trim().length === 0) {
    return false
  }
  const lower = raw.trim().toLowerCase()
  if (lower === "1" || lower === "true") {
    return true
  }
  if (lower === "0" || lower === "false") {
    return false
  }
  throw new Error(
    `Invalid ${varName} "${raw}": expected "true", "false", "1", or "0"`,
  )
}

export interface GitHubCliOptions {
  postperchUrl: string
  sourceId: string
  repos: string[]
  stateFilePath: string
  tokenEnv: string
  token?: string
  allowPrivate: boolean
  pollIntervalMs?: number
  initialLookbackMs: number
  overlapMs: number
  perPage: number
  maxPagesPerStream: number
  maxContentBytes: number
  maxResponseBytes: number
  fetchTimeoutMs: number
}

export function resolveEffectiveTokenEnv(
  argv: readonly string[],
  env: NodeJS.ProcessEnv = process.env,
): string {
  let cliTokenEnv: string | undefined
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i]
    if (arg === "--") {
      break
    }
    if (arg === "--token-env") {
      const next = argv[i + 1]
      if (next !== undefined) {
        cliTokenEnv = next
        i += 1
      }
    } else if (arg !== undefined && arg.startsWith("--token-env=")) {
      cliTokenEnv = arg.slice("--token-env=".length)
    }
  }
  return (
    cliTokenEnv ??
    env.POSTPERCH_GITHUB_TOKEN_ENV ??
    DEFAULT_TOKEN_ENV
  ).trim()
}

export function collectActiveCliSecrets(
  argv: readonly string[],
  env: NodeJS.ProcessEnv = process.env,
): string[] {
  const candidates = new Set<string>()
  const names = [
    resolveEffectiveTokenEnv(argv, env),
    env.POSTPERCH_GITHUB_TOKEN_ENV?.trim(),
    DEFAULT_TOKEN_ENV,
  ]
  for (const name of names) {
    if (name === undefined || !ENV_NAME_PATTERN.test(name)) {
      continue
    }
    const val = env[name]?.trim()
    if (val !== undefined && val.length > 0) {
      candidates.add(val)
    }
  }
  return [...candidates]
}

export function parseGitHubCliOptions(
  argv: string[],
  env: NodeJS.ProcessEnv = process.env,
): GitHubCliOptions {
  const activeSecrets = collectActiveCliSecrets(argv, env)
  try {
    return parseGitHubCliOptionsInternal(argv, env)
  } catch (error) {
    const rawMsg = error instanceof Error ? error.message : String(error)
    throw new Error(redactSecrets(rawMsg, activeSecrets))
  }
}

function parseGitHubCliOptionsInternal(
  argv: string[],
  env: NodeJS.ProcessEnv,
): GitHubCliOptions {
  for (const arg of argv) {
    if (arg === "--token" || arg.startsWith("--token=")) {
      throw new Error(
        "Passing credentials via --token CLI argument is forbidden; use --token-env <ENV_NAME> (default POSTPERCH_GITHUB_TOKEN) instead",
      )
    }
  }

  const { values } = parseArgs({
    args: argv,
    strict: true,
    options: {
      "postperch-url": { type: "string" },
      "source-id": { type: "string" },
      "repo": { type: "string", multiple: true },
      "state-file": { type: "string" },
      "token-env": { type: "string" },
      "allow-private": { type: "boolean", default: false },
      "once": { type: "boolean", default: false },
      "poll": { type: "string" },
      "initial-lookback": { type: "string" },
      "overlap": { type: "string" },
      "per-page": { type: "string" },
      "max-pages-per-stream": { type: "string" },
      "max-content-bytes": { type: "string" },
      "max-response-bytes": { type: "string" },
      "timeout": { type: "string" },
    },
  })

  if (values.once && values.poll !== undefined) {
    throw new Error("Cannot combine --once and --poll")
  }

  const postperchUrl = values["postperch-url"] ?? env.POSTPERCH_URL
  if (!postperchUrl || postperchUrl.trim().length === 0) {
    throw new Error("Missing required --postperch-url <url> (or POSTPERCH_URL)")
  }
  const validatedPostperchUrl = validateLocalPostPerchUrl(postperchUrl)

  const sourceId = values["source-id"] ?? env.POSTPERCH_SOURCE_ID
  if (!sourceId || sourceId.trim().length === 0) {
    throw new Error(
      "Missing required --source-id <id> (or POSTPERCH_SOURCE_ID)",
    )
  }

  const envRepos =
    env.GITHUB_REPOS !== undefined
      ? env.GITHUB_REPOS.split(",")
          .map((s) => s.trim())
          .filter((s) => s.length > 0)
      : []
  const rawRepos =
    values.repo !== undefined && values.repo.length > 0 ? values.repo : envRepos
  const validatedRepos = parseRepoWhitelist(rawRepos)

  const stateFilePath = values["state-file"] ?? env.POSTPERCH_GITHUB_STATE_FILE
  if (!stateFilePath || stateFilePath.trim().length === 0) {
    throw new Error(
      "Missing required --state-file <path> (or POSTPERCH_GITHUB_STATE_FILE)",
    )
  }

  const tokenEnv = (
    values["token-env"] ??
    env.POSTPERCH_GITHUB_TOKEN_ENV ??
    DEFAULT_TOKEN_ENV
  ).trim()
  if (!ENV_NAME_PATTERN.test(tokenEnv)) {
    throw new Error(
      `Invalid --token-env "${tokenEnv}": expected uppercase environment variable name matching ${ENV_NAME_PATTERN.source}`,
    )
  }
  const rawToken = env[tokenEnv]?.trim()
  const allowPrivate =
    values["allow-private"] ||
    parseEnvBoolean(
      env.POSTPERCH_GITHUB_ALLOW_PRIVATE,
      "POSTPERCH_GITHUB_ALLOW_PRIVATE",
    )

  if (allowPrivate && (rawToken === undefined || rawToken.length === 0)) {
    throw new Error(
      `--allow-private requires a non-empty GitHub token in environment variable "${tokenEnv}"`,
    )
  }

  const initialLookbackMs =
    values["initial-lookback"] !== undefined
      ? parseDurationMs(values["initial-lookback"], "initial-lookback")
      : DEFAULT_INITIAL_LOOKBACK_MS

  const overlapMs =
    values.overlap !== undefined
      ? parseDurationMs(values.overlap, "overlap", true)
      : DEFAULT_OVERLAP_MS

  const perPage =
    values["per-page"] !== undefined
      ? Number(values["per-page"])
      : DEFAULT_PER_PAGE
  if (!Number.isInteger(perPage) || perPage < 1 || perPage > 100) {
    throw new Error("Invalid --per-page: must be an integer between 1 and 100")
  }

  const maxPagesPerStream =
    values["max-pages-per-stream"] !== undefined
      ? Number(values["max-pages-per-stream"])
      : DEFAULT_MAX_PAGES_PER_STREAM
  if (
    !Number.isInteger(maxPagesPerStream) ||
    maxPagesPerStream < 1 ||
    maxPagesPerStream > 50
  ) {
    throw new Error(
      "Invalid --max-pages-per-stream: must be an integer between 1 and 50",
    )
  }

  const maxContentBytes =
    values["max-content-bytes"] !== undefined
      ? Number(values["max-content-bytes"])
      : DEFAULT_MAX_CONTENT_BYTES
  if (
    !Number.isInteger(maxContentBytes) ||
    maxContentBytes < MIN_MAX_CONTENT_BYTES
  ) {
    throw new Error(
      `Invalid --max-content-bytes: must be an integer >= ${String(MIN_MAX_CONTENT_BYTES)} bytes`,
    )
  }

  const maxResponseBytes =
    values["max-response-bytes"] !== undefined
      ? Number(values["max-response-bytes"])
      : DEFAULT_MAX_RESPONSE_BYTES
  if (!Number.isInteger(maxResponseBytes) || maxResponseBytes < 1024) {
    throw new Error(
      "Invalid --max-response-bytes: must be an integer >= 1024 bytes",
    )
  }

  const fetchTimeoutMs =
    values.timeout !== undefined
      ? parseDurationMs(values.timeout, "timeout")
      : DEFAULT_FETCH_TIMEOUT_MS

  const result: GitHubCliOptions = {
    postperchUrl: validatedPostperchUrl.href,
    sourceId: sourceId.trim(),
    repos: validatedRepos.map((spec) => spec.fullName),
    stateFilePath: stateFilePath.trim(),
    tokenEnv,
    allowPrivate,
    initialLookbackMs,
    overlapMs,
    perPage,
    maxPagesPerStream,
    maxContentBytes,
    maxResponseBytes,
    fetchTimeoutMs,
  }
  if (rawToken !== undefined && rawToken.length > 0) {
    result.token = rawToken
  }
  if (values.poll !== undefined) {
    result.pollIntervalMs = parseDurationMs(values.poll, "poll")
  }
  return result
}

async function main(): Promise<void> {
  const options = parseGitHubCliOptions(process.argv.slice(2))
  if (options.token === undefined) {
    console.warn(
      JSON.stringify({
        ts: new Date().toISOString(),
        level: "warn",
        event: "unauthenticated_mode",
        source_id: options.sourceId,
        token_env: options.tokenEnv,
        message:
          "Running without GitHub PAT (public repositories only; unauthenticated API quota is 60 req/hr)",
      }),
    )
  }

  const syncer = new GitHubSourceSyncer({
    postperchUrl: options.postperchUrl,
    sourceId: options.sourceId,
    repos: options.repos,
    stateFilePath: options.stateFilePath,
    ...(options.token !== undefined ? { token: options.token } : {}),
    allowPrivate: options.allowPrivate,
    initialLookbackMs: options.initialLookbackMs,
    overlapMs: options.overlapMs,
    perPage: options.perPage,
    maxPagesPerStream: options.maxPagesPerStream,
    maxContentBytes: options.maxContentBytes,
    maxResponseBytes: options.maxResponseBytes,
    fetchTimeoutMs: options.fetchTimeoutMs,
  })

  const stopController = new AbortController()
  const onSignal = () => {
    stopController.abort()
  }
  process.once("SIGINT", onSignal)
  process.once("SIGTERM", onSignal)

  if (options.pollIntervalMs === undefined) {
    const summary = await syncer.syncOnce(stopController.signal)
    if (summary.errors > 0) {
      process.exitCode = 1
    }
    return
  }

  await syncer.runPolling(options.pollIntervalMs, stopController.signal)
}

function isDirectEntrypoint(): boolean {
  const entry = process.argv[1]
  if (entry === undefined || entry.length === 0) {
    return false
  }
  try {
    return pathToFileURL(realpathSync(entry)).href === import.meta.url
  } catch {
    return false
  }
}

if (isDirectEntrypoint()) {
  main().catch((error: unknown) => {
    const activeSecrets = collectActiveCliSecrets(
      process.argv.slice(2),
      process.env,
    )
    const message = error instanceof Error ? error.message : String(error)
    console.error(redactSecrets(message, activeSecrets))
    process.exit(1)
  })
}
