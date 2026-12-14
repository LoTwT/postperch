import { createHash } from "node:crypto"
import { redactSecret } from "./github-api.js"
import {
  DEFAULT_MAX_CONTENT_BYTES,
  GITHUB_WEB_ORIGIN,
  type GitHubRepoSpec,
  MIN_MAX_CONTENT_BYTES,
  type NormalizedIssueSnapshot,
  type NormalizedPrSnapshot,
  type NormalizedSnapshot,
  type PendingMessagePayload,
} from "./types.js"

const MAX_TITLE_CHARS = 240
const MAX_AUTHOR_CHARS = 39
const MAX_STATUS_REASON_CHARS = 32

export interface GitHubRepoMeta {
  id: number
  fullName: string
  private: boolean
}

export interface ParsedGitHubIssue {
  number: number
  title: string
  body: string
  author: string
  updatedAt: string
  createdAt?: string
  htmlUrl?: string
  snapshot: NormalizedIssueSnapshot
}

export interface ParsedGitHubPullRequest {
  number: number
  title: string
  body: string
  author: string
  updatedAt: string
  createdAt?: string
  htmlUrl?: string
  snapshot: NormalizedPrSnapshot
}

export type FormattedGitHubMessage = PendingMessagePayload

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function parseNonEmptyIsoTimestamp(value: unknown): string | undefined {
  if (typeof value !== "string") {
    return undefined
  }
  const trimmed = value.trim()
  if (trimmed.length === 0) {
    return undefined
  }
  const ms = Date.parse(trimmed)
  if (!Number.isFinite(ms)) {
    return undefined
  }
  return new Date(ms).toISOString()
}

export function sanitizeSingleLine(raw: string): string {
  let out = ""
  for (let i = 0; i < raw.length; i += 1) {
    const code = raw.charCodeAt(i)
    out += code <= 0x1f || code === 0x7f ? " " : (raw[i] ?? "")
  }
  return out.replace(/\s+/g, " ").trim()
}

export function sanitizeBodyText(raw: string): string {
  const normalized = raw.replace(/\r\n?/g, "\n")
  let out = ""
  for (let i = 0; i < normalized.length; i += 1) {
    const code = normalized.charCodeAt(i)
    if ((code <= 0x1f && code !== 0x09 && code !== 0x0a) || code === 0x7f) {
      continue
    }
    out += normalized[i] ?? ""
  }
  return out.trim()
}

export function truncateUtf8(text: string, maxBytes: number): string {
  if (Buffer.byteLength(text, "utf8") <= maxBytes) {
    return text
  }
  if (maxBytes <= 0) {
    return ""
  }
  const ellipsis = "..."
  const ellipsisBytes = Buffer.byteLength(ellipsis, "utf8")
  const budget = maxBytes > ellipsisBytes ? maxBytes - ellipsisBytes : maxBytes
  let out = ""
  let used = 0
  for (const ch of text) {
    const chBytes = Buffer.byteLength(ch, "utf8")
    if (used + chBytes > budget) {
      break
    }
    out += ch
    used += chBytes
  }
  return maxBytes > ellipsisBytes ? `${out.trimEnd()}${ellipsis}` : out
}

function truncateChars(text: string, maxChars: number): string {
  const chars = Array.from(text)
  if (chars.length <= maxChars) {
    return text
  }
  return `${chars
    .slice(0, Math.max(1, maxChars - 3))
    .join("")
    .trimEnd()}...`
}

export function parseRepoMetaPayload(
  raw: unknown,
  spec: GitHubRepoSpec,
): GitHubRepoMeta {
  if (!isPlainRecord(raw)) {
    throw new Error("Invalid repository metadata payload: expected JSON object")
  }
  const id = raw.id
  if (typeof id !== "number" || !Number.isSafeInteger(id) || id <= 0) {
    throw new Error("Invalid repository metadata payload: missing positive id")
  }
  const fullName = raw.full_name
  if (typeof fullName !== "string" || fullName.trim().length === 0) {
    throw new Error("Invalid repository metadata payload: missing full_name")
  }
  if (fullName.trim().toLowerCase() !== spec.key) {
    throw new Error(
      `Repository metadata full_name "${fullName}" does not match configured "${spec.fullName}"`,
    )
  }
  if (typeof raw.private !== "boolean") {
    throw new Error(
      "Invalid repository metadata payload: missing boolean private field",
    )
  }
  return {
    id,
    fullName: fullName.trim(),
    private: raw.private,
  }
}

export function isPullRequestOnIssuesEndpoint(raw: unknown): boolean {
  if (!isPlainRecord(raw)) {
    return false
  }
  return (
    Object.hasOwn(raw, "pull_request") &&
    raw.pull_request !== undefined &&
    raw.pull_request !== null
  )
}

function extractAuthorLogin(rawUser: unknown, token?: string): string {
  if (isPlainRecord(rawUser) && typeof rawUser.login === "string") {
    const clean = sanitizeSingleLine(redactSecret(rawUser.login, token))
    if (clean.length > 0) {
      return truncateChars(clean, MAX_AUTHOR_CHARS)
    }
  }
  return "unknown"
}

function normalizeState(rawState: unknown): "open" | "closed" {
  if (typeof rawState !== "string") {
    throw new Error("Missing item state")
  }
  const lower = rawState.trim().toLowerCase()
  if (lower !== "open" && lower !== "closed") {
    throw new Error(`Unsupported GitHub state "${rawState}"`)
  }
  return lower
}

export function parseIssueItem(
  raw: unknown,
  token?: string,
): ParsedGitHubIssue {
  if (!isPlainRecord(raw)) {
    throw new Error("Invalid GitHub issue payload: expected object")
  }
  const num = raw.number
  if (typeof num !== "number" || !Number.isSafeInteger(num) || num <= 0) {
    throw new Error("Invalid GitHub issue payload: missing positive number")
  }
  const updatedAt = parseNonEmptyIsoTimestamp(raw.updated_at)
  if (updatedAt === undefined) {
    throw new Error(
      `Invalid GitHub issue #${String(num)}: missing valid updated_at`,
    )
  }
  const state = normalizeState(raw.state)
  const rawReason =
    typeof raw.state_reason === "string" && raw.state_reason.trim().length > 0
      ? truncateChars(
          sanitizeSingleLine(
            redactSecret(raw.state_reason, token),
          ).toLowerCase(),
          MAX_STATUS_REASON_CHARS,
        )
      : null
  const rawTitle =
    typeof raw.title === "string"
      ? sanitizeSingleLine(redactSecret(raw.title, token))
      : ""
  const title =
    rawTitle.length > 0 ? rawTitle : `(untitled issue #${String(num)})`
  const body =
    typeof raw.body === "string"
      ? sanitizeBodyText(redactSecret(raw.body, token))
      : ""
  const createdAt = parseNonEmptyIsoTimestamp(raw.created_at)

  const result: ParsedGitHubIssue = {
    number: num,
    title,
    body,
    author: extractAuthorLogin(raw.user, token),
    updatedAt,
    snapshot: {
      kind: "issue",
      state,
      state_reason: rawReason,
    },
  }
  if (createdAt !== undefined) {
    result.createdAt = createdAt
  }
  if (typeof raw.html_url === "string") {
    result.htmlUrl = raw.html_url
  }
  return result
}

function normalizeReviewerLogins(rawList: unknown, token?: string): string[] {
  if (!Array.isArray(rawList)) {
    return []
  }
  const set = new Set<string>()
  for (const entry of rawList) {
    if (isPlainRecord(entry) && typeof entry.login === "string") {
      const normalized = sanitizeSingleLine(
        redactSecret(entry.login, token),
      ).toLowerCase()
      if (normalized.length > 0) {
        set.add(normalized)
      }
    }
  }
  return [...set].sort((a, b) => (a < b ? -1 : a > b ? 1 : 0))
}

function normalizeRequestedTeams(rawList: unknown, token?: string): string[] {
  if (!Array.isArray(rawList)) {
    return []
  }
  const set = new Set<string>()
  for (const entry of rawList) {
    if (!isPlainRecord(entry)) {
      continue
    }
    const rawSlug =
      typeof entry.slug === "string" && entry.slug.trim().length > 0
        ? entry.slug
        : typeof entry.name === "string"
          ? entry.name
          : ""
    const normalized = sanitizeSingleLine(
      redactSecret(rawSlug, token),
    ).toLowerCase()
    if (normalized.length > 0) {
      set.add(normalized)
    }
  }
  return [...set].sort((a, b) => (a < b ? -1 : a > b ? 1 : 0))
}

export function parsePullRequestItem(
  raw: unknown,
  token?: string,
): ParsedGitHubPullRequest {
  if (!isPlainRecord(raw)) {
    throw new Error("Invalid GitHub pull request payload: expected object")
  }
  const num = raw.number
  if (typeof num !== "number" || !Number.isSafeInteger(num) || num <= 0) {
    throw new Error(
      "Invalid GitHub pull request payload: missing positive number",
    )
  }
  const updatedAt = parseNonEmptyIsoTimestamp(raw.updated_at)
  if (updatedAt === undefined) {
    throw new Error(
      `Invalid GitHub PR #${String(num)}: missing valid updated_at`,
    )
  }
  const state = normalizeState(raw.state)
  const merged =
    typeof raw.merged_at === "string" && raw.merged_at.trim().length > 0
  const draft = raw.draft === true
  const requestedReviewers = normalizeReviewerLogins(
    raw.requested_reviewers,
    token,
  )
  const requestedTeams = normalizeRequestedTeams(raw.requested_teams, token)
  const rawTitle =
    typeof raw.title === "string"
      ? sanitizeSingleLine(redactSecret(raw.title, token))
      : ""
  const title = rawTitle.length > 0 ? rawTitle : `(untitled PR #${String(num)})`
  const body =
    typeof raw.body === "string"
      ? sanitizeBodyText(redactSecret(raw.body, token))
      : ""
  const createdAt = parseNonEmptyIsoTimestamp(raw.created_at)

  const result: ParsedGitHubPullRequest = {
    number: num,
    title,
    body,
    author: extractAuthorLogin(raw.user, token),
    updatedAt,
    snapshot: {
      kind: "pull_request",
      state,
      draft,
      merged,
      requested_reviewers: requestedReviewers,
      requested_teams: requestedTeams,
    },
  }
  if (createdAt !== undefined) {
    result.createdAt = createdAt
  }
  if (typeof raw.html_url === "string") {
    result.htmlUrl = raw.html_url
  }
  return result
}

export function canonicalizeSnapshot(snapshot: NormalizedSnapshot): string {
  if (snapshot.kind === "issue") {
    return JSON.stringify({
      kind: snapshot.kind,
      state: snapshot.state,
      state_reason: snapshot.state_reason,
    })
  }
  return JSON.stringify({
    kind: snapshot.kind,
    state: snapshot.state,
    draft: snapshot.draft,
    merged: snapshot.merged,
    requested_reviewers: snapshot.requested_reviewers,
    requested_teams: snapshot.requested_teams,
  })
}

export function snapshotsEqual(
  a: NormalizedSnapshot | undefined,
  b: NormalizedSnapshot,
): boolean {
  if (a === undefined) {
    return false
  }
  return canonicalizeSnapshot(a) === canonicalizeSnapshot(b)
}

export function computeSnapshotHash(snapshot: NormalizedSnapshot): string {
  return createHash("sha256")
    .update(canonicalizeSnapshot(snapshot), "utf8")
    .digest("hex")
    .slice(0, 16)
}

export function buildStableExternalId(params: {
  repoId: number
  baselineEpoch: number
  repoKey: string
  kind: "issue" | "pr"
  number: number
  seq: number
  snapshot: NormalizedSnapshot
}): string {
  return `github:v1:repo:${String(params.repoId)}:e${String(params.baselineEpoch)}:${params.repoKey}:${params.kind}:${String(params.number)}:seq:${String(params.seq)}:${computeSnapshotHash(params.snapshot)}`
}

export function resolveSafeGitHubHtmlUrl(
  rawHtmlUrl: unknown,
  spec: GitHubRepoSpec,
  canonicalFullName: string,
  kind: "issue" | "pr",
  number: number,
): string {
  const segment = kind === "issue" ? "issues" : "pull"
  const fallback = `${GITHUB_WEB_ORIGIN}/${canonicalFullName}/${segment}/${String(number)}`
  if (typeof rawHtmlUrl !== "string" || rawHtmlUrl.trim().length === 0) {
    return fallback
  }
  let parsed: URL
  try {
    parsed = new URL(rawHtmlUrl.trim())
  } catch {
    return fallback
  }
  if (
    parsed.protocol !== "https:" ||
    parsed.hostname !== "github.com" ||
    parsed.port !== "" ||
    parsed.username !== "" ||
    parsed.password !== ""
  ) {
    return fallback
  }
  const expectedPathLower = `/${spec.key}/${segment}/${String(number)}`
  if (parsed.pathname.toLowerCase() !== expectedPathLower) {
    return fallback
  }
  return `${GITHUB_WEB_ORIGIN}${parsed.pathname}`
}

function formatReviewerEntries(
  reviewers: readonly string[],
  teams: readonly string[],
): string[] {
  const items: string[] = []
  for (const login of reviewers) {
    items.push(`@${login}`)
  }
  for (const team of teams) {
    items.push(`team:${team}`)
  }
  return items
}

export interface TransitionDescription {
  effectiveStatus: string
  changeTypes: string[]
  changeSummary: string
  compactChangeSummary: string
}

export function describeIssueTransition(
  prev: NormalizedIssueSnapshot | undefined,
  next: NormalizedIssueSnapshot,
): TransitionDescription {
  const effectiveStatus =
    next.state === "closed" && next.state_reason !== null
      ? `closed(${next.state_reason})`
      : next.state

  if (prev === undefined) {
    if (next.state === "open") {
      return {
        effectiveStatus,
        changeTypes: ["opened"],
        changeSummary: "新增 Issue",
        compactChangeSummary: "新增 Issue",
      }
    }
    const reasonSuffix =
      next.state_reason !== null ? `（${next.state_reason}）` : ""
    return {
      effectiveStatus,
      changeTypes: ["closed"],
      changeSummary: `已关闭 Issue 快照${reasonSuffix}`,
      compactChangeSummary: "已关闭快照",
    }
  }

  if (prev.state === "open" && next.state === "closed") {
    const reasonSuffix =
      next.state_reason !== null ? `（${next.state_reason}）` : ""
    return {
      effectiveStatus,
      changeTypes: ["closed"],
      changeSummary: `已关闭${reasonSuffix}`,
      compactChangeSummary: "已关闭",
    }
  }

  if (prev.state === "closed" && next.state === "open") {
    return {
      effectiveStatus,
      changeTypes: ["reopened"],
      changeSummary: "已重新打开",
      compactChangeSummary: "已重开",
    }
  }

  return {
    effectiveStatus,
    changeTypes: ["state_reason_changed"],
    changeSummary: `关闭原因变更（${prev.state_reason ?? "none"} -> ${next.state_reason ?? "none"}）`,
    compactChangeSummary: "关闭原因变更",
  }
}

export function describePrTransition(
  prev: NormalizedPrSnapshot | undefined,
  next: NormalizedPrSnapshot,
): TransitionDescription {
  const effectiveStatus = next.merged
    ? "merged"
    : next.state === "closed"
      ? "closed"
      : next.draft
        ? "draft"
        : "open"

  const nextTargets = formatReviewerEntries(
    next.requested_reviewers,
    next.requested_teams,
  )

  if (prev === undefined) {
    const changeTypes: string[] = []
    const parts: string[] = []
    const compactParts: string[] = []
    if (next.merged) {
      changeTypes.push("merged")
      parts.push("已合并 PR 快照")
      compactParts.push("已合并")
    } else if (next.state === "closed") {
      changeTypes.push("closed")
      parts.push("已关闭 PR 快照")
      compactParts.push("已关闭")
    } else if (next.draft) {
      changeTypes.push("opened_draft")
      parts.push("新增草稿 PR")
      compactParts.push("新增草稿")
    } else {
      changeTypes.push("opened")
      parts.push("新增 PR")
      compactParts.push("新增 PR")
    }
    if (nextTargets.length > 0) {
      changeTypes.push("review_requested")
      parts.push(`请求评审: ${nextTargets.join(", ")}`)
      compactParts.push(`评审(${String(nextTargets.length)})`)
    }
    return {
      effectiveStatus,
      changeTypes,
      changeSummary: parts.join("；"),
      compactChangeSummary: compactParts.join("+"),
    }
  }

  const changeTypes: string[] = []
  const parts: string[] = []
  const compactParts: string[] = []

  if (!prev.merged && next.merged) {
    changeTypes.push("merged")
    parts.push("已合并")
    compactParts.push("已合并")
  } else if (prev.state === "open" && next.state === "closed" && !next.merged) {
    changeTypes.push("closed")
    parts.push("已关闭")
    compactParts.push("已关闭")
  } else if (prev.state === "closed" && next.state === "open") {
    changeTypes.push("reopened")
    parts.push(next.draft ? "已重新打开（草稿）" : "已重新打开")
    compactParts.push("已重开")
  }

  if (prev.state === "open" && next.state === "open") {
    if (prev.draft && !next.draft) {
      changeTypes.push("ready_for_review")
      parts.push("草稿转为就绪")
      compactParts.push("转为就绪")
    } else if (!prev.draft && next.draft) {
      changeTypes.push("converted_to_draft")
      parts.push("转为草稿")
      compactParts.push("转为草稿")
    }
  }

  const prevSet = new Set(
    formatReviewerEntries(prev.requested_reviewers, prev.requested_teams),
  )
  const nextSet = new Set(nextTargets)
  const added = nextTargets.filter((entry) => !prevSet.has(entry))
  const removed = [...prevSet].filter((entry) => !nextSet.has(entry))

  if (added.length > 0) {
    changeTypes.push("review_requested")
  }
  if (removed.length > 0) {
    changeTypes.push("review_request_removed")
  }
  if (added.length > 0 && removed.length === 0) {
    parts.push(`请求评审: ${added.join(", ")}`)
    compactParts.push(`+评审(${String(added.length)})`)
  } else if (added.length === 0 && removed.length > 0) {
    parts.push(`移除评审请求: ${removed.join(", ")}`)
    compactParts.push(`-评审(${String(removed.length)})`)
  } else if (added.length > 0 && removed.length > 0) {
    const diff = [
      ...added.map((entry) => `+${entry}`),
      ...removed.map((entry) => `-${entry}`),
    ]
    parts.push(`评审请求变更: ${diff.join(", ")}`)
    compactParts.push(`评审+${String(added.length)}/-${String(removed.length)}`)
  }

  if (parts.length === 0) {
    changeTypes.push("updated")
    parts.push("状态已更新")
    compactParts.push("已更新")
  }

  return {
    effectiveStatus,
    changeTypes,
    changeSummary: parts.join("；"),
    compactChangeSummary: compactParts.join("+"),
  }
}

function buildGuaranteedFirstLine(params: {
  visibilityLabel: string
  canonicalFullName: string
  number: number
  typeLabel: string
  effectiveStatus: string
  author: string
  changeSummary: string
  compactChangeSummary: string
  safeUrl: string
  maxContentBytes: number
}): string {
  const prefix = `[${params.visibilityLabel}] ${params.canonicalFullName}#${String(params.number)} | ${params.typeLabel} | 状态: ${params.effectiveStatus} | 作者: @${params.author} | 变化: `
  const suffix = ` | 链接: ${params.safeUrl}`
  const fixedBytes = Buffer.byteLength(prefix + suffix, "utf8")
  const availableForChange = params.maxContentBytes - fixedBytes

  if (availableForChange <= 0) {
    throw new Error(
      `maxContentBytes (${String(params.maxContentBytes)}) is too small to preserve mandatory plain-text first line and complete original_url (requires at least ${String(fixedBytes + 16)} bytes)`,
    )
  }

  let fittedChange: string
  if (Buffer.byteLength(params.changeSummary, "utf8") <= availableForChange) {
    fittedChange = params.changeSummary
  } else if (
    Buffer.byteLength(params.compactChangeSummary, "utf8") <= availableForChange
  ) {
    fittedChange = params.compactChangeSummary
  } else {
    fittedChange = truncateUtf8(params.compactChangeSummary, availableForChange)
  }

  return `${prefix}${fittedChange}${suffix}`
}

export function formatGitHubMessage(params: {
  spec: GitHubRepoSpec
  repoId: number
  baselineEpoch: number
  canonicalFullName: string
  isPrivate: boolean
  item: ParsedGitHubIssue | ParsedGitHubPullRequest
  prevSnapshot: NormalizedSnapshot | undefined
  seq: number
  maxContentBytes?: number
  token?: string
}): FormattedGitHubMessage {
  const maxContentBytes = params.maxContentBytes ?? DEFAULT_MAX_CONTENT_BYTES
  if (
    !Number.isInteger(maxContentBytes) ||
    maxContentBytes < MIN_MAX_CONTENT_BYTES
  ) {
    throw new Error(
      `Invalid maxContentBytes (${String(maxContentBytes)}): must be an integer >= ${String(MIN_MAX_CONTENT_BYTES)} bytes`,
    )
  }

  const snapshot = params.item.snapshot
  const isIssue = snapshot.kind === "issue"
  const shortKind: "issue" | "pr" = isIssue ? "issue" : "pr"
  const typeLabel = isIssue ? "Issue" : "PR"
  const messageKind = isIssue ? "github.issue" : "github.pull_request"

  const transition =
    snapshot.kind === "issue"
      ? describeIssueTransition(
          params.prevSnapshot?.kind === "issue"
            ? params.prevSnapshot
            : undefined,
          snapshot,
        )
      : describePrTransition(
          params.prevSnapshot?.kind === "pull_request"
            ? params.prevSnapshot
            : undefined,
          snapshot,
        )

  const safeUrl = resolveSafeGitHubHtmlUrl(
    params.item.htmlUrl,
    params.spec,
    params.canonicalFullName,
    shortKind,
    params.item.number,
  )

  const externalId = buildStableExternalId({
    repoId: params.repoId,
    baselineEpoch: params.baselineEpoch,
    repoKey: params.spec.key,
    kind: shortKind,
    number: params.item.number,
    seq: params.seq,
    snapshot,
  })

  // Redact BEFORE truncating so secrets straddling any truncation boundary cannot leak.
  const redactedItemTitle = sanitizeSingleLine(
    redactSecret(params.item.title, params.token),
  )
  const redactedBody = sanitizeBodyText(
    redactSecret(params.item.body, params.token),
  )
  const redactedAuthor = truncateChars(
    sanitizeSingleLine(redactSecret(params.item.author, params.token)) ||
      "unknown",
    MAX_AUTHOR_CHARS,
  )
  const redactedChangeSummary = redactSecret(
    transition.changeSummary,
    params.token,
  )
  const redactedCompactChange = redactSecret(
    transition.compactChangeSummary,
    params.token,
  )

  const visibilityBadge = params.isPrivate ? "[私有] " : ""
  const visibilityLabel = params.isPrivate ? "私有仓库" : "公开仓库"
  const rawTitle = `${visibilityBadge}${params.canonicalFullName}#${String(params.item.number)} [${typeLabel}/${transition.effectiveStatus}] ${redactedChangeSummary} — ${redactedItemTitle}`
  const title = truncateChars(rawTitle, MAX_TITLE_CHARS)

  // Always preserve the complete mandatory first line (including intact safeUrl).
  const firstLine = buildGuaranteedFirstLine({
    visibilityLabel,
    canonicalFullName: params.canonicalFullName,
    number: params.item.number,
    typeLabel,
    effectiveStatus: transition.effectiveStatus,
    author: redactedAuthor,
    changeSummary: redactedChangeSummary,
    compactChangeSummary: redactedCompactChange,
    safeUrl,
    maxContentBytes,
  })

  let content = firstLine
  const appendLineIfFits = (line: string): void => {
    const candidate = `${content}\n${line}`
    if (Buffer.byteLength(candidate, "utf8") <= maxContentBytes) {
      content = candidate
      return
    }
    const remaining =
      maxContentBytes - Buffer.byteLength(`${content}\n`, "utf8")
    if (remaining >= 16) {
      content = `${content}\n${truncateUtf8(line, remaining)}`
    }
  }

  if (snapshot.kind === "pull_request") {
    const reviewers = formatReviewerEntries(
      snapshot.requested_reviewers,
      snapshot.requested_teams,
    )
    if (reviewers.length > 0) {
      appendLineIfFits(
        `当前请求评审: ${redactSecret(reviewers.join(", "), params.token)}`,
      )
    }
  }
  appendLineIfFits(`标题: ${redactedItemTitle}`)

  if (redactedBody.length > 0) {
    const separator = "\n\n---\n"
    const sepBytes = Buffer.byteLength(content + separator, "utf8")
    if (sepBytes < maxContentBytes) {
      const remaining = maxContentBytes - sepBytes
      if (remaining >= 16) {
        content = `${content}${separator}${truncateUtf8(redactedBody, remaining)}`
      }
    }
  }

  const metadata: Record<string, unknown> = {
    provider: "github.com",
    repo_id: params.repoId,
    repo: params.canonicalFullName,
    private: params.isPrivate,
    baseline_epoch: params.baselineEpoch,
    kind: snapshot.kind,
    number: params.item.number,
    state: snapshot.state,
    effective_status: transition.effectiveStatus,
    author: redactedAuthor,
    change_types: transition.changeTypes,
    transition_seq: params.seq,
  }
  if (snapshot.kind === "issue") {
    metadata.state_reason = snapshot.state_reason
  } else {
    metadata.draft = snapshot.draft
    metadata.merged = snapshot.merged
    metadata.requested_reviewers = snapshot.requested_reviewers
    metadata.requested_teams = snapshot.requested_teams
  }

  return {
    external_id: externalId,
    kind: messageKind,
    title: redactSecret(title, params.token),
    content: redactSecret(content, params.token),
    content_type: "text/plain",
    occurred_at: params.item.updatedAt,
    original_url: safeUrl,
    metadata,
  }
}
