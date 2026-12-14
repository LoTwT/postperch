export const GITHUB_API_ORIGIN = "https://api.github.com"
export const GITHUB_WEB_ORIGIN = "https://github.com"
export const GITHUB_API_VERSION = "2022-11-28"

export const DEFAULT_TOKEN_ENV = "POSTPERCH_GITHUB_TOKEN"
export const DEFAULT_INITIAL_LOOKBACK_MS = 24 * 60 * 60 * 1000
export const DEFAULT_OVERLAP_MS = 60 * 1000
export const DEFAULT_PER_PAGE = 100
export const DEFAULT_MAX_PAGES_PER_STREAM = 5
export const DEFAULT_MAX_CONTENT_BYTES = 2048
export const MIN_MAX_CONTENT_BYTES = 512
export const DEFAULT_MAX_RESPONSE_BYTES = 5 * 1024 * 1024
export const DEFAULT_FETCH_TIMEOUT_MS = 15_000
export const CHECKPOINT_VERSION = 1

export type GitHubStreamKind = "issues" | "pulls"

export interface GitHubRepoSpec {
  owner: string
  repo: string
  /** Preserves configured casing, e.g. "LoTwT/postperch" */
  fullName: string
  /** Canonical lowercase key, e.g. "lotwt/postperch" */
  key: string
}

export interface NormalizedIssueSnapshot {
  kind: "issue"
  state: "open" | "closed"
  state_reason: string | null
}

export interface NormalizedPrSnapshot {
  kind: "pull_request"
  state: "open" | "closed"
  draft: boolean
  merged: boolean
  requested_reviewers: string[]
  requested_teams: string[]
}

export type NormalizedSnapshot = NormalizedIssueSnapshot | NormalizedPrSnapshot

export interface TrackedItemState {
  seq: number
  snapshot: NormalizedSnapshot
}

export interface PendingMessagePayload {
  external_id: string
  kind: "github.issue" | "github.pull_request"
  title: string
  content: string
  content_type: "text/plain"
  occurred_at?: string
  original_url: string
  metadata: Record<string, unknown>
}

export interface PendingEmission {
  repo_id: number
  private: boolean
  baseline_epoch: number
  stream: GitHubStreamKind
  item_key: string
  seq: number
  snapshot: NormalizedSnapshot
  message: PendingMessagePayload
}

export interface IssuesResumeState {
  /** Inclusive logical lower-bound timestamp currently being swept */
  logical_since: string
  /** Exact validated URL for the next page fetch (queried from logical_since - 1s) */
  next_url: string
  /** 1-based page index within the current pass */
  page_index: number
  candidate_watermark?: string
  /** Complete sorted set of raw item numbers with updated_at <= logical_since from the previous multi-page pass */
  previous_pass_ids?: number[]
  /** Raw item numbers with updated_at <= logical_since observed so far in the current pass */
  current_pass_ids?: number[]
}

export interface PullsResumeState {
  next_url: string
  stop_before: string
  candidate_watermark: string
}

export interface IssuesStreamState {
  history_floor?: string
  watermark?: string
  resume?: IssuesResumeState
  pending?: PendingEmission
  backoff_until?: string
  consecutive_errors: number
}

export interface PullsStreamState {
  history_floor?: string
  watermark?: string
  resume?: PullsResumeState
  pending?: PendingEmission
  backoff_until?: string
  consecutive_errors: number
}

export interface RepoCheckpointState {
  repo_id?: number
  canonical_name?: string
  private?: boolean
  baseline_epoch?: number
  meta_backoff_until?: string
  meta_consecutive_errors?: number
  issues: IssuesStreamState
  pulls: PullsStreamState
  items: Record<string, TrackedItemState>
}

export interface CheckpointState {
  version: typeof CHECKPOINT_VERSION
  source_id: string
  rate_limit_until?: string
  auth_backoff_until?: string
  auth_consecutive_errors?: number
  repos: Record<string, RepoCheckpointState>
}

export interface GitHubLogRecord {
  level: "info" | "warn" | "error"
  event: string
  [key: string]: unknown
}

export type GitHubLogger = (record: GitHubLogRecord) => void

export interface GitHubSyncSummary {
  reposChecked: number
  pagesFetched: number
  itemsScanned: number
  created: number
  deduplicated: number
  unchangedSkipped: number
  backoffSkipped: number
  errors: number
}
