import { readFileSync } from "node:fs"
import {
  DEFAULT_FETCH_TIMEOUT_MS,
  DEFAULT_MAX_RESPONSE_BYTES,
  GITHUB_API_ORIGIN,
  GITHUB_API_VERSION,
  type GitHubRepoSpec,
  type GitHubStreamKind,
} from "./types.js"

const OWNER_RE = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$/
const REPO_RE = /^[A-Za-z0-9._-]{1,100}$/
const UNSAFE_PATH_RE = /(?:^|\/)\.\.(?:\/|$)|%2e|%2f|%5c|\\|\/\//i
const ERROR_BODY_MAX_BYTES = 64 * 1024
const LOOPBACK_HOSTNAMES = new Set(["127.0.0.1", "localhost", "::1", "[::1]"])
const ALLOWED_PAGINATION_PARAMS = new Set([
  "state",
  "sort",
  "direction",
  "per_page",
  "since",
  "page",
  "after",
  "before",
  "cursor",
])
const POSITIVE_INT_RE = /^[1-9]\d{0,9}$/

function hasControlChar(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i)
    if (code <= 0x1f || code === 0x7f) {
      return true
    }
  }
  return false
}

function readPackageVersion(): string {
  const raw = readFileSync(new URL("../package.json", import.meta.url), "utf8")
  const parsed = JSON.parse(raw) as { version?: unknown }
  if (
    typeof parsed.version !== "string" ||
    parsed.version.trim().length === 0
  ) {
    throw new Error("Invalid package.json: missing non-empty version")
  }
  return parsed.version
}

export const GITHUB_SOURCE_VERSION = readPackageVersion()

export type GitHubErrorCategory =
  | "auth_failed"
  | "rate_limited"
  | "forbidden"
  | "not_found"
  | "stream_disabled"
  | "redirect_rejected"
  | "invalid_pagination_target"
  | "response_too_large"
  | "invalid_response"
  | "transient_error"
  | "client_error"

export class GitHubRequestError extends Error {
  readonly category: GitHubErrorCategory
  readonly status?: number
  readonly retryAfterMs?: number
  readonly globalRateLimit: boolean

  constructor(
    category: GitHubErrorCategory,
    message: string,
    options?: {
      status?: number
      retryAfterMs?: number
      globalRateLimit?: boolean
      cause?: unknown
    },
  ) {
    super(message, options?.cause !== undefined ? { cause: options.cause } : {})
    this.name = "GitHubRequestError"
    this.category = category
    if (options?.status !== undefined) {
      this.status = options.status
    }
    if (options?.retryAfterMs !== undefined) {
      this.retryAfterMs = options.retryAfterMs
    }
    this.globalRateLimit = options?.globalRateLimit ?? false
  }
}

function escapeRegExpChar(ch: string): string {
  return ch.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")
}

function byteToHexPattern(byte: number): string {
  const hex = byte.toString(16).padStart(2, "0")
  const hi = hex[0] ?? "0"
  const lo = hex[1] ?? "0"
  const hiClass = /[a-f]/.test(hi) ? `[${hi}${hi.toUpperCase()}]` : hi
  const loClass = /[a-f]/.test(lo) ? `[${lo}${lo.toUpperCase()}]` : lo
  return `${hiClass}${loClass}`
}

const SECRET_REGEX_CACHE = new Map<string, RegExp>()

function getSecretMatchRegex(token: string): RegExp {
  const cached = SECRET_REGEX_CACHE.get(token)
  if (cached !== undefined) {
    return cached
  }
  const parts: string[] = []
  for (const ch of token) {
    const bytes = Buffer.from(ch, "utf8")
    const pctSeq = Array.from(bytes, (b) => `%${byteToHexPattern(b)}`).join("")
    const doublePctSeq = Array.from(
      bytes,
      (b) => `%25${byteToHexPattern(b)}`,
    ).join("")
    parts.push(`(?:${escapeRegExpChar(ch)}|${pctSeq}|${doublePctSeq})`)
  }
  const compiled = new RegExp(parts.join(""), "g")
  if (SECRET_REGEX_CACHE.size >= 32) {
    SECRET_REGEX_CACHE.clear()
  }
  SECRET_REGEX_CACHE.set(token, compiled)
  return compiled
}

export function containsSecret(text: string, token?: string): boolean {
  if (token === undefined || token.length === 0) {
    return false
  }
  if (text.includes(token)) {
    return true
  }
  const regex = getSecretMatchRegex(token)
  regex.lastIndex = 0
  return regex.test(text)
}

export function redactSecret(text: string, token?: string): string {
  if (token === undefined || token.length === 0) {
    return text
  }
  const regex = getSecretMatchRegex(token)
  regex.lastIndex = 0
  return text.replace(regex, "[REDACTED]")
}

export function redactSecrets(text: string, tokens: readonly string[]): string {
  let out = text
  for (const token of tokens) {
    out = redactSecret(out, token)
  }
  return out
}

export function validateLocalPostPerchUrl(rawUrl: string): URL {
  const trimmed = rawUrl.trim()
  if (trimmed.length === 0 || hasControlChar(trimmed)) {
    throw new Error(`Invalid postperchUrl "${rawUrl}"`)
  }
  let parsed: URL
  try {
    parsed = new URL(trimmed)
  } catch {
    throw new Error(`Invalid postperchUrl "${rawUrl}"`)
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new Error(`Invalid postperchUrl "${rawUrl}": expected http or https`)
  }
  if (parsed.username !== "" || parsed.password !== "") {
    throw new Error(
      "Invalid postperchUrl: embedded credentials are not allowed",
    )
  }
  if (parsed.hash !== "") {
    throw new Error("Invalid postperchUrl: URL fragments are not allowed")
  }
  const hostLower = parsed.hostname.toLowerCase()
  if (!LOOPBACK_HOSTNAMES.has(hostLower)) {
    throw new Error(
      `Invalid postperchUrl "${rawUrl}": only local loopback hosts (127.0.0.1, ::1, localhost) are allowed`,
    )
  }
  return parsed
}

export function parseRepoSpec(raw: string): GitHubRepoSpec {
  const trimmed = raw.trim()
  const parts = trimmed.split("/")
  if (parts.length !== 2) {
    throw new Error(
      `Invalid repository "${raw}": expected "<owner>/<repo>" format`,
    )
  }
  const owner = parts[0] ?? ""
  const repo = parts[1] ?? ""
  if (!OWNER_RE.test(owner)) {
    throw new Error(`Invalid repository owner "${owner}" in "${raw}"`)
  }
  if (!REPO_RE.test(repo) || repo === "." || repo === "..") {
    throw new Error(`Invalid repository name "${repo}" in "${raw}"`)
  }
  const fullName = `${owner}/${repo}`
  return {
    owner,
    repo,
    fullName,
    key: fullName.toLowerCase(),
  }
}

export function parseRepoWhitelist(
  rawRepos: readonly string[],
): GitHubRepoSpec[] {
  if (rawRepos.length === 0) {
    throw new Error("At least one --repo <owner>/<repo> is required")
  }
  const result: GitHubRepoSpec[] = []
  const seen = new Set<string>()
  for (const raw of rawRepos) {
    const spec = parseRepoSpec(raw)
    if (!seen.has(spec.key)) {
      seen.add(spec.key)
      result.push(spec)
    }
  }
  return result
}

export function buildRepoMetaUrl(spec: GitHubRepoSpec): string {
  return `${GITHUB_API_ORIGIN}/repos/${spec.owner}/${spec.repo}`
}

export function buildIssuesPageUrl(
  spec: GitHubRepoSpec,
  params: { since: string; perPage: number },
): string {
  const url = new URL(
    `${GITHUB_API_ORIGIN}/repos/${spec.owner}/${spec.repo}/issues`,
  )
  url.searchParams.set("state", "all")
  url.searchParams.set("sort", "updated")
  url.searchParams.set("direction", "asc")
  url.searchParams.set("per_page", String(params.perPage))
  url.searchParams.set("since", params.since)
  return url.href
}

export function buildPullsPageUrl(
  spec: GitHubRepoSpec,
  params: { perPage: number },
): string {
  const url = new URL(
    `${GITHUB_API_ORIGIN}/repos/${spec.owner}/${spec.repo}/pulls`,
  )
  url.searchParams.set("state", "all")
  url.searchParams.set("sort", "updated")
  url.searchParams.set("direction", "desc")
  url.searchParams.set("per_page", String(params.perPage))
  return url.href
}

export interface ExpectedGitHubTarget {
  spec: GitHubRepoSpec
  repoId?: number
  stream: "meta" | GitHubStreamKind
}

function validatePaginationQueryParams(
  parsed: URL,
  rawUrl: string,
  stream: GitHubStreamKind,
  token?: string,
): void {
  if (containsSecret(rawUrl, token)) {
    throw new GitHubRequestError(
      "invalid_pagination_target",
      "GitHub API pagination URL must not contain credentials",
    )
  }

  for (const [key, value] of parsed.searchParams.entries()) {
    const lowerKey = key.toLowerCase()
    if (!ALLOWED_PAGINATION_PARAMS.has(lowerKey)) {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        `Disallowed query parameter "${key}" in GitHub API URL`,
      )
    }
    if (containsSecret(key, token) || containsSecret(value, token)) {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        "GitHub API pagination URL query parameter must not contain credentials",
      )
    }
    if (hasControlChar(key) || hasControlChar(value)) {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        "GitHub API pagination URL query parameter contains control characters",
      )
    }
    if (lowerKey === "state" && value !== "all") {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        `Unexpected state parameter "${value}" in pagination URL`,
      )
    }
    if (lowerKey === "sort" && value !== "updated") {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        `Unexpected sort parameter "${value}" in pagination URL`,
      )
    }
    if (lowerKey === "direction") {
      const expectedDir = stream === "issues" ? "asc" : "desc"
      if (value !== expectedDir) {
        throw new GitHubRequestError(
          "invalid_pagination_target",
          `Unexpected direction parameter "${value}" for ${stream} stream`,
        )
      }
    }
    if (lowerKey === "per_page") {
      const n = Number(value)
      if (!POSITIVE_INT_RE.test(value) || n < 1 || n > 100) {
        throw new GitHubRequestError(
          "invalid_pagination_target",
          `Invalid per_page parameter "${value}" in pagination URL`,
        )
      }
    }
    if (lowerKey === "page" && !POSITIVE_INT_RE.test(value)) {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        `Invalid page parameter "${value}" in pagination URL`,
      )
    }
    if (lowerKey === "since") {
      if (stream !== "issues" || !Number.isFinite(Date.parse(value))) {
        throw new GitHubRequestError(
          "invalid_pagination_target",
          `Invalid since parameter in ${stream} pagination URL`,
        )
      }
    }
    if (
      (lowerKey === "after" ||
        lowerKey === "before" ||
        lowerKey === "cursor") &&
      (value.length === 0 || value.length > 256)
    ) {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        `Invalid cursor parameter "${key}" in pagination URL`,
      )
    }
  }
}

export function validateGitHubApiUrl(
  rawUrl: string,
  expected: ExpectedGitHubTarget,
  token?: string,
): URL {
  if (rawUrl.length === 0 || hasControlChar(rawUrl) || /\s/.test(rawUrl)) {
    throw new GitHubRequestError(
      "invalid_pagination_target",
      "GitHub API URL contains whitespace or control characters",
    )
  }
  if (containsSecret(rawUrl, token)) {
    throw new GitHubRequestError(
      "invalid_pagination_target",
      "GitHub API URL must not contain credentials",
    )
  }
  if (!rawUrl.startsWith(`${GITHUB_API_ORIGIN}/`)) {
    throw new GitHubRequestError(
      "invalid_pagination_target",
      `GitHub API URL must start with "${GITHUB_API_ORIGIN}/"`,
    )
  }

  let parsed: URL
  try {
    parsed = new URL(rawUrl)
  } catch {
    throw new GitHubRequestError(
      "invalid_pagination_target",
      "Malformed GitHub API URL",
    )
  }

  if (
    parsed.protocol !== "https:" ||
    parsed.hostname !== "api.github.com" ||
    parsed.port !== "" ||
    parsed.username !== "" ||
    parsed.password !== "" ||
    parsed.hash !== ""
  ) {
    throw new GitHubRequestError(
      "invalid_pagination_target",
      "GitHub API URL must target https://api.github.com without port, credentials, or fragment",
    )
  }

  // Inspect raw path substring before URL normalization can collapse `..` segments.
  const afterOrigin = rawUrl.slice(GITHUB_API_ORIGIN.length)
  const queryIndex = afterOrigin.indexOf("?")
  const rawPath =
    queryIndex >= 0 ? afterOrigin.slice(0, queryIndex) : afterOrigin
  if (UNSAFE_PATH_RE.test(rawPath)) {
    throw new GitHubRequestError(
      "invalid_pagination_target",
      "GitHub API URL path contains unsafe traversal or encoded separator sequences",
    )
  }

  const lowerPath = parsed.pathname.toLowerCase()
  if (expected.stream === "meta") {
    if (lowerPath !== `/repos/${expected.spec.key}` || parsed.search !== "") {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        `Unexpected repository metadata URL "${parsed.pathname}"`,
      )
    }
    return parsed
  }

  const expectedRepoPath = `/repos/${expected.spec.key}/${expected.stream}`
  const expectedIdPath =
    expected.repoId !== undefined
      ? `/repositories/${String(expected.repoId)}/${expected.stream}`
      : undefined
  if (
    lowerPath !== expectedRepoPath &&
    (expectedIdPath === undefined || parsed.pathname !== expectedIdPath)
  ) {
    throw new GitHubRequestError(
      "invalid_pagination_target",
      `Pagination URL path "${parsed.pathname}" does not match whitelisted repository stream "${expected.spec.fullName}/${expected.stream}"`,
    )
  }

  validatePaginationQueryParams(parsed, rawUrl, expected.stream, token)
  return parsed
}

function splitLinkHeaderEntries(header: string): string[] {
  const entries: string[] = []
  let current = ""
  let inQuotes = false
  let inAngles = false
  for (let i = 0; i < header.length; i += 1) {
    const ch = header[i]
    if (ch === undefined) {
      continue
    }
    if (ch === "<" && !inQuotes) {
      inAngles = true
      current += ch
    } else if (ch === ">" && !inQuotes) {
      inAngles = false
      current += ch
    } else if (ch === '"' && !inAngles) {
      inQuotes = !inQuotes
      current += ch
    } else if (ch === "," && !inQuotes && !inAngles) {
      if (current.trim().length > 0) {
        entries.push(current.trim())
      }
      current = ""
    } else {
      current += ch
    }
  }
  if (current.trim().length > 0) {
    entries.push(current.trim())
  }
  return entries
}

export function parseNextLinkUrl(
  linkHeader: string | null,
  currentUrl: string,
  expected: { spec: GitHubRepoSpec; repoId?: number; stream: GitHubStreamKind },
  token?: string,
): string | undefined {
  if (linkHeader === null || linkHeader.trim().length === 0) {
    return undefined
  }
  for (const entry of splitLinkHeaderEntries(linkHeader)) {
    const match = /^<([^>]+)>\s*(.*)$/.exec(entry)
    if (!match) {
      continue
    }
    const candidateUrl = (match[1] ?? "").trim()
    const paramsPart = match[2] ?? ""
    const relMatch = /;\s*rel\s*=\s*(?:"([^"]*)"|([^\s;,]+))/i.exec(paramsPart)
    const relRaw = relMatch?.[1] ?? relMatch?.[2]
    if (relRaw === undefined) {
      continue
    }
    const relTokens = relRaw
      .trim()
      .toLowerCase()
      .split(/\s+/)
      .filter((t) => t.length > 0)
    if (!relTokens.includes("next")) {
      continue
    }
    const validated = validateGitHubApiUrl(candidateUrl, expected, token)
    if (validated.href === currentUrl) {
      throw new GitHubRequestError(
        "invalid_pagination_target",
        "Pagination next URL repeats the current request URL",
      )
    }
    return validated.href
  }
  return undefined
}

function parseRetryAfterMs(
  headerValue: string | null,
  nowMs: number,
): number | undefined {
  if (headerValue === null) {
    return undefined
  }
  const trimmed = headerValue.trim()
  if (trimmed.length === 0) {
    return undefined
  }
  if (/^\d+$/.test(trimmed)) {
    const seconds = Number(trimmed)
    if (Number.isFinite(seconds) && seconds >= 0) {
      return Math.max(1_000, seconds * 1000)
    }
  }
  const parsedDate = Date.parse(trimmed)
  if (Number.isFinite(parsedDate)) {
    return Math.max(1_000, parsedDate - nowMs)
  }
  return undefined
}

function parseRateLimitResetMs(
  resetHeader: string | null,
  nowMs: number,
): number | undefined {
  if (resetHeader === null) {
    return undefined
  }
  const trimmed = resetHeader.trim()
  if (!/^\d+$/.test(trimmed)) {
    return undefined
  }
  const epochSec = Number(trimmed)
  if (!Number.isFinite(epochSec) || epochSec <= 0) {
    return undefined
  }
  // Add a 1-second safety margin so the window has definitively reset.
  return Math.max(1_000, epochSec * 1000 - nowMs + 1_000)
}

async function readBoundedText(
  response: Response,
  maxBytes: number,
  onTooLarge: () => Error,
): Promise<string> {
  const contentLengthHeader = response.headers.get("content-length")
  if (
    contentLengthHeader !== null &&
    /^\d+$/.test(contentLengthHeader.trim())
  ) {
    const declared = Number(contentLengthHeader.trim())
    if (Number.isFinite(declared) && declared > maxBytes) {
      await response.body?.cancel().catch(() => {})
      throw onTooLarge()
    }
  }

  if (response.body === null) {
    return ""
  }

  const reader = response.body.getReader()
  const chunks: Uint8Array[] = []
  let total = 0
  try {
    for (;;) {
      const { done, value } = await reader.read()
      if (done) {
        break
      }
      if (value !== undefined && value.byteLength > 0) {
        total += value.byteLength
        if (total > maxBytes) {
          throw onTooLarge()
        }
        chunks.push(value)
      }
    }
  } finally {
    await reader.cancel().catch(() => {})
  }
  return new TextDecoder("utf-8").decode(Buffer.concat(chunks))
}

async function readErrorSummary(
  response: Response,
  maxBytes: number,
  token?: string,
): Promise<string> {
  try {
    const rawBody = await readBoundedText(
      response,
      Math.min(maxBytes, ERROR_BODY_MAX_BYTES),
      () => new Error("error body truncated"),
    )
    // Always redact BEFORE parsing or truncating so a secret straddling the slice boundary cannot leak.
    const body = redactSecret(rawBody, token)
    if (body.trim().length === 0) {
      return ""
    }
    try {
      const parsed = JSON.parse(body) as { message?: unknown }
      if (
        typeof parsed.message === "string" &&
        parsed.message.trim().length > 0
      ) {
        return redactSecret(parsed.message.trim(), token).slice(0, 240)
      }
    } catch {
      // Non-JSON error body; keep a bounded redacted excerpt.
    }
    return redactSecret(body.replace(/\s+/g, " ").trim(), token).slice(0, 240)
  } catch {
    return ""
  }
}

export interface GitHubFetchResult<T> {
  notModified: boolean
  status: number
  data?: T
  linkHeader: string | null
  etag: string | null
}

export interface GitHubApiClientOptions {
  token?: string
  fetchTimeoutMs?: number
  maxResponseBytes?: number
  fetchImpl?: typeof fetch
  now?: () => Date
}

export class GitHubApiClient {
  private readonly token: string | undefined
  private readonly fetchTimeoutMs: number
  private readonly maxResponseBytes: number
  private readonly fetchImpl: typeof fetch
  private readonly now: () => Date

  constructor(options: GitHubApiClientOptions = {}) {
    if (options.token !== undefined && hasControlChar(options.token)) {
      throw new Error("GitHub token contains invalid control characters")
    }
    this.token =
      options.token !== undefined && options.token.length > 0
        ? options.token
        : undefined
    this.fetchTimeoutMs = options.fetchTimeoutMs ?? DEFAULT_FETCH_TIMEOUT_MS
    this.maxResponseBytes =
      options.maxResponseBytes ?? DEFAULT_MAX_RESPONSE_BYTES
    this.fetchImpl = options.fetchImpl ?? fetch
    this.now = options.now ?? (() => new Date())
  }

  hasToken(): boolean {
    return this.token !== undefined
  }

  containsToken(text: string): boolean {
    return containsSecret(text, this.token)
  }

  redact(text: string): string {
    return redactSecret(text, this.token)
  }

  parseNextLink(
    linkHeader: string | null,
    currentUrl: string,
    expected: {
      spec: GitHubRepoSpec
      repoId?: number
      stream: GitHubStreamKind
    },
  ): string | undefined {
    return parseNextLinkUrl(linkHeader, currentUrl, expected, this.token)
  }

  async fetchJson<T>(
    rawUrl: string,
    options: {
      expected: ExpectedGitHubTarget
      etag?: string
      signal?: AbortSignal
    },
  ): Promise<GitHubFetchResult<T>> {
    const validatedUrl = validateGitHubApiUrl(
      rawUrl,
      options.expected,
      this.token,
    )

    const headers: Record<string, string> = {
      "Accept": "application/vnd.github+json",
      "X-GitHub-Api-Version": GITHUB_API_VERSION,
      "User-Agent": `PostPerch-GitHub-Source/${GITHUB_SOURCE_VERSION}`,
    }
    if (this.token !== undefined) {
      headers.Authorization = `Bearer ${this.token}`
    }
    if (options.etag !== undefined && options.etag.length > 0) {
      headers["If-None-Match"] = options.etag
    }

    const fetchSignal =
      options.signal !== undefined
        ? AbortSignal.any([
            options.signal,
            AbortSignal.timeout(this.fetchTimeoutMs),
          ])
        : AbortSignal.timeout(this.fetchTimeoutMs)

    let response: Response
    try {
      response = await this.fetchImpl(validatedUrl.href, {
        method: "GET",
        headers,
        redirect: "manual",
        signal: fetchSignal,
      })
    } catch (error) {
      if (options.signal?.aborted) {
        throw error
      }
      const msg = this.redact(
        error instanceof Error ? error.message : String(error),
      )
      throw new GitHubRequestError(
        "transient_error",
        `GitHub request failed: ${msg}`,
        { cause: error },
      )
    }

    if (response.status === 304 && options.etag !== undefined) {
      await response.body?.cancel().catch(() => {})
      return {
        notModified: true,
        status: 304,
        linkHeader: response.headers.get("link"),
        etag: response.headers.get("etag") ?? options.etag,
      }
    }

    if (
      response.type === "opaqueredirect" ||
      (response.status >= 300 && response.status < 400)
    ) {
      await response.body?.cancel().catch(() => {})
      throw new GitHubRequestError(
        "redirect_rejected",
        `GitHub API returned redirect HTTP ${String(response.status)}; redirects are rejected`,
        { status: response.status },
      )
    }

    const nowMs = this.now().getTime()
    if (!response.ok) {
      const errorDetail = await readErrorSummary(
        response,
        this.maxResponseBytes,
        this.token,
      )
      const suffix = errorDetail.length > 0 ? `: ${errorDetail}` : ""

      if (response.status === 401) {
        throw new GitHubRequestError(
          "auth_failed",
          `GitHub API authentication failed (HTTP 401)${suffix}`,
          { status: 401 },
        )
      }

      const retryAfterMs = parseRetryAfterMs(
        response.headers.get("retry-after"),
        nowMs,
      )
      const remaining = response.headers.get("x-ratelimit-remaining")?.trim()
      const resetMs = parseRateLimitResetMs(
        response.headers.get("x-ratelimit-reset"),
        nowMs,
      )
      const isPrimaryExhausted = remaining === "0"
      const isSecondaryRateLimit =
        response.status === 429 ||
        retryAfterMs !== undefined ||
        /rate limit|abuse detection/i.test(errorDetail)

      if (
        response.status === 429 ||
        (response.status === 403 &&
          (isPrimaryExhausted || isSecondaryRateLimit))
      ) {
        const waitMs =
          retryAfterMs ?? (isPrimaryExhausted ? resetMs : undefined) ?? 60_000
        throw new GitHubRequestError(
          "rate_limited",
          `GitHub API rate limit exceeded (HTTP ${String(response.status)})${suffix}`,
          {
            status: response.status,
            retryAfterMs: waitMs,
            globalRateLimit: true,
          },
        )
      }

      if (response.status === 403) {
        throw new GitHubRequestError(
          "forbidden",
          `GitHub API access forbidden (HTTP 403)${suffix}`,
          { status: 403 },
        )
      }

      if (response.status === 404) {
        throw new GitHubRequestError(
          "not_found",
          `GitHub repository or resource not found (HTTP 404)${suffix}`,
          { status: 404 },
        )
      }

      if (response.status === 410) {
        throw new GitHubRequestError(
          "stream_disabled",
          `GitHub repository stream unavailable (HTTP 410)${suffix}`,
          { status: 410 },
        )
      }

      if (response.status >= 500 || response.status === 408) {
        throw new GitHubRequestError(
          "transient_error",
          `GitHub API server error (HTTP ${String(response.status)})${suffix}`,
          { status: response.status },
        )
      }

      throw new GitHubRequestError(
        "client_error",
        `GitHub API returned HTTP ${String(response.status)}${suffix}`,
        { status: response.status },
      )
    }

    const text = await readBoundedText(
      response,
      this.maxResponseBytes,
      () =>
        new GitHubRequestError(
          "response_too_large",
          `GitHub API response exceeded max size of ${String(this.maxResponseBytes)} bytes`,
        ),
    )

    let data: T
    try {
      data = JSON.parse(text) as T
    } catch (error) {
      throw new GitHubRequestError(
        "invalid_response",
        "GitHub API returned malformed JSON",
        { cause: error },
      )
    }

    return {
      notModified: false,
      status: response.status,
      data,
      linkHeader: response.headers.get("link"),
      etag: response.headers.get("etag"),
    }
  }
}
