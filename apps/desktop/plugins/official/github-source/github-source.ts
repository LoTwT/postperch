/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.github-source",
  "name": "GitHub 公开仓库来源",
  "version": "1.1.0",
  "role": "source",
  "entry": "github-source.ts",
  "entry_lang": "ts",
  "exports": ["sync", "testConnection"],
  "permissions": {
    "network": {
      "hosts": ["api.github.com"],
      "allow_public_redirects": false
    },
    "secrets": ["github_pat"],
    "auth_bindings": [
      {
        "secret_ref": "github_pat",
        "repo_config_key": "repos",
        "repo_streams": ["issues", "pulls", "releases"],
        "optional": true,
        "require_public_only": true,
        "scheme": "https",
        "host": "api.github.com",
        "methods": ["GET"],
        "disallow_query_on_exact": true,
        "allowed_query_params": [
          "state",
          "sort",
          "direction",
          "per_page",
          "since",
          "page",
          "after",
          "before",
          "cursor"
        ],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  },
  "limits": {
    "run_timeout_ms": 30000,
    "max_response_bytes": 5242880
  },
  "config_schema": {
    "type": "object",
    "required": ["repos"],
    "properties": {
      "repos": {
        "x-order": 1,
        "type": "array",
        "title": "公开仓库列表（owner/repo）",
        "description": "每行填写一个公开 GitHub 仓库（格式：owner/repo，最多 20 个，严格仅限公开仓）",
        "minItems": 1,
        "maxItems": 20,
        "items": { "type": "string" }
      },
      "include_issues": {
        "x-order": 2,
        "type": "boolean",
        "title": "同步 Issues",
        "description": "同步公开仓库 Issue 的新增、关闭、重开与关闭原因变更（排除评论噪音）",
        "default": true
      },
      "issue_state": {
        "x-order": 3,
        "type": "string",
        "title": "新发现 Issue 状态范围",
        "description": "控制未跟踪 Issue 的入库状态范围；已跟踪开放 Issue 的关闭由下方「已跟踪条目关闭动作」单独控制",
        "enum": ["open", "all"],
        "x-enum-labels": {
          "open": "仅开放 (open)",
          "all": "全部状态 (all)"
        },
        "default": "open"
      },
      "include_pull_requests": {
        "x-order": 4,
        "type": "boolean",
        "title": "同步 Pull Requests",
        "description": "同步公开仓库 PR 的新增、合并、关闭、重开与草稿转正式变更",
        "default": true
      },
      "pr_state": {
        "x-order": 5,
        "type": "string",
        "title": "新发现 PR 状态范围",
        "description": "控制未跟踪 PR 的入库状态范围；已跟踪开放 PR 的关闭/合并由下方「已跟踪条目关闭动作」单独控制",
        "enum": ["open", "all"],
        "x-enum-labels": {
          "open": "仅开放 (open)",
          "all": "全部状态 (all)"
        },
        "default": "open"
      },
      "include_draft_prs": {
        "x-order": 6,
        "type": "boolean",
        "title": "包含草稿 PR（Draft）",
        "description": "关闭时跳过未就绪草稿 PR，待其转为 Ready for Review 时再作为新开放 PR 入库",
        "default": false
      },
      "include_releases": {
        "x-order": 7,
        "type": "boolean",
        "title": "同步 Releases",
        "description": "同步公开仓库 GitHub Release 新发布与预发布转正式状态变更（不含裸 Git Tags）",
        "default": true
      },
      "include_prereleases": {
        "x-order": 8,
        "type": "boolean",
        "title": "包含预发布版本（Prerelease）",
        "description": "开启后同步标记为 prerelease 的 Release；草稿（draft）始终过滤",
        "default": false
      },
      "tracked_close_action": {
        "x-order": 9,
        "type": "string",
        "title": "已跟踪条目关闭/合并动作",
        "description": "当此前已同步的开放 Issue 或 PR 被关闭/合并时的处理方式",
        "enum": ["notify", "ignore"],
        "x-enum-labels": {
          "notify": "推送关闭/合并更新",
          "ignore": "静默忽略关闭"
        },
        "default": "notify"
      },
      "notify_on_metadata_changes": {
        "x-order": 10,
        "type": "boolean",
        "title": "元数据变更时推送更新",
        "description": "关闭时抑制标题、标签与评审人（Reviewer）等纯元数据变动噪音，仅在生命周期状态变化时推送",
        "default": false
      },
      "ignore_bots": {
        "x-order": 11,
        "type": "boolean",
        "title": "忽略机器人账号（Bot）",
        "description": "跳过作者类型为 Bot 或用户名以 [bot] 结尾的 Issue、PR 与 Release（如 dependabot[bot]）",
        "default": true
      },
      "include_labels": {
        "x-order": 12,
        "type": "array",
        "title": "仅包含标签（可选）",
        "description": "每行填写一个 GitHub 标签（大小写不敏感），命中任一标签才同步；留空则不限（不影响 Releases）",
        "default": [],
        "items": { "type": "string" }
      },
      "exclude_labels": {
        "x-order": 13,
        "type": "array",
        "title": "排除标签（可选）",
        "description": "每行填写一个 GitHub 标签（大小写不敏感），命中任一标签则跳过（优先级高于包含标签；不影响 Releases）",
        "default": [],
        "items": { "type": "string" }
      },
      "max_initial_items_per_stream": {
        "x-order": 14,
        "type": "integer",
        "title": "首次扫描每流最多条数",
        "description": "每个仓库流首次建立基线时按最新优先最多入库的匹配条数（1–200，默认 20），不影响后续增量同步",
        "default": 20,
        "minimum": 1,
        "maximum": 200
      },
      "initial_lookback_hours": {
        "x-order": 15,
        "type": "integer",
        "title": "首次同步回看窗口（小时）",
        "description": "首次同步某仓库流时回看的历史窗口（1–168 小时，默认 24 小时）",
        "default": 24,
        "minimum": 1,
        "maximum": 168
      },
      "poll_interval_seconds": {
        "x-order": 16,
        "type": "integer",
        "title": "轮询间隔（秒）",
        "description": "正常同步完成后的轮询间隔（60–86400 秒，默认 300 秒）",
        "default": 300,
        "minimum": 60,
        "maximum": 86400
      },
      "max_content_bytes": {
        "x-order": 17,
        "type": "integer",
        "title": "正文最大字节数（UTF-8）",
        "description": "单条消息正文 UTF-8 字节上限（1024–65536 字节，默认 16384 字节）",
        "default": 16384,
        "minimum": 1024,
        "maximum": 65536
      }
    }
  }
}
*/

interface SyncContext {
  instance_id?: string;
  checkpoint?: unknown;
  revision?: number;
  trigger?: string;
}

interface HttpResponse {
  status: number;
  status_text?: string;
  ok: boolean;
  url: string;
  headers: Record<string, string>;
  body: string;
}

interface CommitBatchResult {
  committed: number;
  deduplicated: number;
  revision: number;
}

interface PluginConfig {
  repos: string[];
  include_issues: boolean;
  issue_state: "open" | "all";
  include_pull_requests: boolean;
  pr_state: "open" | "all";
  include_draft_prs: boolean;
  include_releases: boolean;
  include_prereleases: boolean;
  tracked_close_action: "notify" | "ignore";
  notify_on_metadata_changes: boolean;
  ignore_bots: boolean;
  include_labels: string[];
  exclude_labels: string[];
  max_initial_items_per_stream: number;
  poll_interval_seconds: number;
  initial_lookback_hours: number;
  max_content_bytes: number;
}

interface ItemFingerprint {
  h: string;
  t: number;
  c: boolean;
  u: number;
  k: number;
  ls?: string;
}

type StreamName = "issues" | "pulls" | "releases";

interface IssuesResume {
  kind: "issues";
  direction?: "asc" | "desc";
  logical_since: string;
  next_url: string | null;
  page_count: number;
  anchor_pages: number;
  pass_ids: number[];
  pass_ids_overflow: boolean;
  prev_pass_ids: number[] | null;
  has_later: boolean;
  max_updated_at: string | null;
  initial_emitted?: number;
}

interface PullsResume {
  kind: "pulls";
  stop_before: string;
  candidate_watermark: string | null;
  next_url: string | null;
  page_count: number;
  initial_emitted?: number;
}

interface ReleasesResume {
  kind: "releases";
  stop_before: string;
  candidate_watermark: string | null;
  next_url: string | null;
  page_count: number;
  initial_emitted?: number;
}

type StreamResume = IssuesResume | PullsResume | ReleasesResume;

interface StreamState {
  watermark: string | null;
  candidate_watermark: string | null;
  resume: StreamResume | null;
  history_floor: string | null;
  scan_anchor: string | null;
  baseline_epoch: number;
  items: Record<string, ItemFingerprint>;
}

interface RepoState {
  repo_id: number | null;
  full_name: string | null;
  baseline_epoch: number;
  backoff_until: number;
  consecutive_failures: number;
  issues: StreamState;
  pulls: StreamState;
  releases: StreamState;
}

interface CheckpointState {
  schema_version: number;
  next_repo_index: number;
  sweep_remaining: number;
  sweep_pending: string[];
  sweep_done_streams: Record<string, StreamName[]>;
  sweep_failed_all: boolean;
  repos: Record<string, RepoState>;
}

interface OutgoingMessage {
  external_id: string;
  kind: string;
  title: string;
  content: string;
  content_type: string;
  occurred_at: string;
  original_url: string;
  metadata: Record<string, unknown>;
}

interface PendingItemUpdate {
  key: string;
  fp: ItemFingerprint;
  message: OutgoingMessage | null;
  isInitialNew?: boolean;
}

interface GitHubRepoMeta {
  id: number;
  full_name: string;
  private: boolean;
}

interface RateLimitSignal {
  retryAfterMs: number;
  status: number;
  reason: string;
}

interface RepoBackoffOverlay {
  backoff_until: number;
  consecutive_failures: number;
}

interface RunState {
  startMs: number;
  nowMs: number;
  requestCount: number;
  requestBudget: number;
  authMode: string;
  currentRev: number;
  totalCommitted: number;
  totalDeduplicated: number;
  commitAborted: boolean;
  rateLimited: RateLimitSignal | null;
  budgetYielded: boolean;
  hasMoreWork: boolean;
  diagErrors: string[];
  // committedCheckpoint mirrors the exact latest state committed to SQLite;
  // NEVER mutated in-place before host.commitBatch succeeds.
  committedCheckpoint: CheckpointState;
  // Pending per-repo failure backoffs to fold into the next candidate checkpoint commit.
  pendingBackoffs: Record<string, RepoBackoffOverlay>;
}

interface NextLinkNone {
  kind: "none";
}

interface NextLinkValid {
  kind: "valid";
  url: string;
}

interface NextLinkInvalid {
  kind: "invalid";
  reason: string;
}

type NextLinkResult = NextLinkNone | NextLinkValid | NextLinkInvalid;

interface PaginationExpectation {
  stream: "issues" | "pulls" | "releases";
  expectedSinceISO?: string;
  expectedDirection?: "asc" | "desc";
}

const API_BASE = "https://api.github.com";
const USER_AGENT = "PostPerch-GitHub-Source/1.1.0";
const API_VERSION = "2022-11-28";

const MAX_REPOS = 20;
const TEST_CONN_MAX_REPOS = 5;
const PER_PAGE = 100;
const MAX_PAGES_PER_STREAM = 5;
const OVERLAP_MS = 60 * 1000;
const SOFT_TIMEOUT_MS = 22 * 1000;
const SHORT_RESUME_DELAY_MS = 10 * 1000;
const DEFAULT_RATE_LIMIT_RETRY_MS = 60 * 1000;
const MAX_DELAY_MS = 24 * 60 * 60 * 1000;
const MIN_DELAY_MS = 1000;

const MAX_REQUESTS_AUTHED = 60;
const MAX_REQUESTS_ANON = 16;

const MAX_BATCH_COUNT = 50;
const MAX_BATCH_BYTES = 1572864; // 1.5 MiB exact serialized JSON array cap
const MAX_PASS_IDS = 2000;
const MAX_ITEMS_PER_STREAM = 300;
const MAX_ITEMS_TOTAL = 3000;

const MAX_TITLE_CHARS = 240;
const MAX_AUTHOR_CHARS = 64;
const MAX_TAG_CHARS = 128;
const MAX_RELEASE_NAME_CHARS = 200;
const MAX_LABEL_COUNT = 30;
const MAX_LABEL_CHARS = 64;
const MAX_REVIEWER_COUNT = 30;
const MAX_REVIEWER_CHARS = 64;
const MAX_URL_BYTES = 2048;

const ALLOWED_QUERY_PARAMS: Record<string, boolean> = {
  state: true,
  sort: true,
  direction: true,
  per_page: true,
  since: true,
  page: true,
  after: true,
  before: true,
  cursor: true,
};

function defaultHeaders(): Record<string, string> {
  return {
    Accept: "application/vnd.github+json",
    "X-GitHub-Api-Version": API_VERSION,
    "User-Agent": USER_AGENT,
  };
}

// --- Pure JS UTF-8 & Unicode Helpers (Zero Node Built-ins) ---

function isHighSurrogate(code: number): boolean {
  return code >= 0xd800 && code <= 0xdbff;
}

function isLowSurrogate(code: number): boolean {
  return code >= 0xdc00 && code <= 0xdfff;
}

function utf8CodePointBytes(cp: number): number {
  if (cp <= 0x7f) return 1;
  if (cp <= 0x7ff) return 2;
  if (cp <= 0xffff) return 3;
  return 4;
}

function utf8ByteLength(str: string): number {
  let total = 0;
  let i = 0;
  const len = str.length;
  while (i < len) {
    const c1 = str.charCodeAt(i);
    if (isHighSurrogate(c1) && i + 1 < len) {
      const c2 = str.charCodeAt(i + 1);
      if (isLowSurrogate(c2)) {
        total += 4;
        i += 2;
        continue;
      }
    }
    if (isHighSurrogate(c1) || isLowSurrogate(c1)) {
      total += 3;
      i += 1;
      continue;
    }
    total += utf8CodePointBytes(c1);
    i += 1;
  }
  return total;
}

function truncateUtf8Bytes(str: string, maxBytes: number, suffix: string): string {
  if (maxBytes <= 0) {
    return "";
  }
  if (utf8ByteLength(str) <= maxBytes) {
    return str;
  }
  const suffixBytes = utf8ByteLength(suffix);
  const useSuffix = suffix.length > 0 && maxBytes > suffixBytes;
  const targetBytes = useSuffix ? maxBytes - suffixBytes : maxBytes;

  let used = 0;
  let endIndex = 0;
  const len = str.length;
  while (endIndex < len) {
    const c1 = str.charCodeAt(endIndex);
    let step = 1;
    let cpBytes = 3;
    if (isHighSurrogate(c1) && endIndex + 1 < len && isLowSurrogate(str.charCodeAt(endIndex + 1))) {
      step = 2;
      cpBytes = 4;
    } else if (!isHighSurrogate(c1) && !isLowSurrogate(c1)) {
      cpBytes = utf8CodePointBytes(c1);
    }
    if (used + cpBytes > targetBytes) {
      break;
    }
    used += cpBytes;
    endIndex += step;
  }
  const prefix = str.slice(0, endIndex);
  return useSuffix ? prefix + suffix : prefix;
}

function truncateCodePoints(str: string, maxPoints: number, suffix: string): string {
  if (maxPoints <= 0) return "";
  let points = 0;
  let i = 0;
  const len = str.length;
  while (i < len) {
    const c1 = str.charCodeAt(i);
    const step = isHighSurrogate(c1) && i + 1 < len && isLowSurrogate(str.charCodeAt(i + 1)) ? 2 : 1;
    points += 1;
    i += step;
  }
  if (points <= maxPoints) {
    return str;
  }
  const suffixLen = suffix.length;
  const keep = maxPoints > suffixLen ? maxPoints - suffixLen : maxPoints;
  let kept = 0;
  let end = 0;
  while (end < len && kept < keep) {
    const c1 = str.charCodeAt(end);
    const step = isHighSurrogate(c1) && end + 1 < len && isLowSurrogate(str.charCodeAt(end + 1)) ? 2 : 1;
    end += step;
    kept += 1;
  }
  return maxPoints > suffixLen ? str.slice(0, end) + suffix : str.slice(0, end);
}

function sanitizeControlChars(input: string, allowNewlines: boolean): string {
  const parts: string[] = [];
  let runStart = 0;
  let i = 0;
  const len = input.length;
  while (i < len) {
    const c = input.charCodeAt(i);
    if (isHighSurrogate(c)) {
      if (i + 1 < len && isLowSurrogate(input.charCodeAt(i + 1))) {
        i += 2;
        continue;
      }
      if (i > runStart) parts.push(input.slice(runStart, i));
      parts.push("\uFFFD");
      i += 1;
      runStart = i;
      continue;
    }
    if (isLowSurrogate(c)) {
      if (i > runStart) parts.push(input.slice(runStart, i));
      parts.push("\uFFFD");
      i += 1;
      runStart = i;
      continue;
    }
    if (c === 0x0d) {
      if (i > runStart) parts.push(input.slice(runStart, i));
      if (i + 1 < len && input.charCodeAt(i + 1) === 0x0a) {
        i += 1;
      }
      parts.push(allowNewlines ? "\n" : " ");
      i += 1;
      runStart = i;
      continue;
    }
    if (c === 0x0a) {
      if (!allowNewlines) {
        if (i > runStart) parts.push(input.slice(runStart, i));
        parts.push(" ");
        runStart = i + 1;
      }
      i += 1;
      continue;
    }
    if (c === 0x09) {
      if (!allowNewlines) {
        if (i > runStart) parts.push(input.slice(runStart, i));
        parts.push(" ");
        runStart = i + 1;
      }
      i += 1;
      continue;
    }
    if (c < 0x20 || (c >= 0x7f && c <= 0x9f)) {
      if (i > runStart) parts.push(input.slice(runStart, i));
      i += 1;
      runStart = i;
      continue;
    }
    i += 1;
  }
  if (runStart === 0) return input;
  if (runStart < len) parts.push(input.slice(runStart));
  return parts.join("");
}

function sanitizeInline(raw: unknown): string {
  if (typeof raw !== "string") return "";
  return sanitizeControlChars(raw, false).replace(/\s+/g, " ").trim();
}

function sanitizeBodyText(raw: unknown): string {
  if (typeof raw !== "string") return "";
  return sanitizeControlChars(raw, true).trim();
}

// --- Date & Time Helpers ---

function parseISOMs(raw: unknown): number {
  if (typeof raw !== "string" || raw.trim() === "") return NaN;
  const ms = Date.parse(raw);
  return Number.isFinite(ms) ? ms : NaN;
}

function formatISOSeconds(ms: number): string {
  const secMs = Math.floor(ms / 1000) * 1000;
  const iso = new Date(secMs).toISOString();
  return iso.replace(/\.\d{3}Z$/, "Z");
}

function maxISO(a: string | null, b: string | null): string | null {
  if (!a) return b;
  if (!b) return a;
  const am = parseISOMs(a);
  const bm = parseISOMs(b);
  if (!Number.isFinite(am)) return b;
  if (!Number.isFinite(bm)) return a;
  return bm > am ? b : a;
}

// --- Config & Repository Validation ---

function isValidGitHubOwner(owner: string): boolean {
  if (owner.length < 1 || owner.length > 39) return false;
  for (let i = 0; i < owner.length; i++) {
    const c = owner.charCodeAt(i);
    const isAlnum =
      (c >= 97 && c <= 122) || (c >= 65 && c <= 90) || (c >= 48 && c <= 57);
    if (i === 0 || i === owner.length - 1) {
      if (!isAlnum) return false;
    } else if (!isAlnum && c !== 45) {
      return false;
    }
  }
  return true;
}

function isValidGitHubRepoName(repo: string): boolean {
  if (repo.length < 1 || repo.length > 100) return false;
  if (repo === "." || repo === "..") return false;
  for (let i = 0; i < repo.length; i++) {
    const c = repo.charCodeAt(i);
    const ok =
      (c >= 97 && c <= 122) ||
      (c >= 65 && c <= 90) ||
      (c >= 48 && c <= 57) ||
      c === 46 ||
      c === 95 ||
      c === 45;
    if (!ok) return false;
  }
  return true;
}

function normalizeGitHubRepo(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed || trimmed.indexOf("..") >= 0) {
    throw new Error("无效的仓库格式：" + raw);
  }
  const parts = trimmed.split("/");
  if (parts.length !== 2) {
    throw new Error("仓库必须采用 <owner>/<repo> 格式：" + raw);
  }
  const owner = parts[0];
  const repo = parts[1];
  if (!isValidGitHubOwner(owner) || !isValidGitHubRepoName(repo)) {
    throw new Error("无效的 GitHub 仓库标识：" + raw);
  }
  return owner.toLowerCase() + "/" + repo.toLowerCase();
}

function readBoolConfig(key: string, defaultVal: boolean): boolean {
  const v = host.config.get(key);
  if (typeof v === "boolean") return v;
  return defaultVal;
}

function readIntConfig(key: string, defaultVal: number, minVal: number, maxVal: number): number {
  const v = host.config.get(key);
  let num = defaultVal;
  if (typeof v === "number" && Number.isFinite(v)) {
    num = Math.floor(v);
  } else if (typeof v === "string" && v.trim() !== "") {
    const parsed = Number(v.trim());
    if (Number.isFinite(parsed)) {
      num = Math.floor(parsed);
    }
  }
  if (num < minVal) return minVal;
  if (num > maxVal) return maxVal;
  return num;
}

function readEnumConfig(key: string, allowed: string[], defaultVal: string): string {
  const v = host.config.get(key);
  if (typeof v === "string") {
    const trimmed = v.trim().toLowerCase();
    for (let i = 0; i < allowed.length; i++) {
      if (allowed[i] === trimmed) return trimmed;
    }
  }
  return defaultVal;
}

function newNullProtoMap(): Record<string, boolean> {
  return Object.create(null) as Record<string, boolean>;
}

function hasOwnTrue(map: Record<string, boolean>, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(map, key) && map[key] === true;
}

function readLowerStringArrayConfig(key: string): string[] {
  const raw = host.config.get(key);
  const items: string[] = [];
  if (typeof raw === "string") {
    const lines = raw.replace(/\r\n/g, "\n").split("\n");
    for (let i = 0; i < lines.length; i++) {
      const s = lines[i].trim().toLowerCase();
      if (s) items.push(s);
    }
  } else if (Array.isArray(raw)) {
    for (let i = 0; i < raw.length; i++) {
      if (typeof raw[i] === "string") {
        const s = (raw[i] as string).trim().toLowerCase();
        if (s) items.push(s);
      }
    }
  }
  const seen = newNullProtoMap();
  const out: string[] = [];
  for (let i = 0; i < items.length; i++) {
    const entry = items[i];
    if (!hasOwnTrue(seen, entry)) {
      seen[entry] = true;
      out.push(entry);
    }
  }
  return out;
}

function loadConfig(): PluginConfig {
  const rawRepos = host.config.get("repos");
  const rawList: string[] = [];
  if (typeof rawRepos === "string") {
    const lines = rawRepos.replace(/\r\n/g, "\n").split("\n");
    for (let i = 0; i < lines.length; i++) {
      const s = lines[i].trim();
      if (s) rawList.push(s);
    }
  } else if (Array.isArray(rawRepos)) {
    for (let i = 0; i < rawRepos.length; i++) {
      if (typeof rawRepos[i] === "string") {
        const s = (rawRepos[i] as string).trim();
        if (s) rawList.push(s);
      }
    }
  }

  const seen: Record<string, boolean> = {};
  const repos: string[] = [];
  for (let i = 0; i < rawList.length; i++) {
    const norm = normalizeGitHubRepo(rawList[i]);
    if (!seen[norm]) {
      seen[norm] = true;
      repos.push(norm);
    }
  }
  if (repos.length === 0) {
    throw new Error("至少需要配置 1 个公开 GitHub 仓库（repos）");
  }
  if (repos.length > MAX_REPOS) {
    throw new Error("单实例最多支持配置 " + MAX_REPOS + " 个仓库");
  }

  return {
    repos,
    include_issues: readBoolConfig("include_issues", true),
    issue_state: readEnumConfig("issue_state", ["open", "all"], "open") as "open" | "all",
    include_pull_requests: readBoolConfig("include_pull_requests", true),
    pr_state: readEnumConfig("pr_state", ["open", "all"], "open") as "open" | "all",
    include_draft_prs: readBoolConfig("include_draft_prs", false),
    include_releases: readBoolConfig("include_releases", true),
    include_prereleases: readBoolConfig("include_prereleases", false),
    tracked_close_action: readEnumConfig("tracked_close_action", ["notify", "ignore"], "notify") as "notify" | "ignore",
    notify_on_metadata_changes: readBoolConfig("notify_on_metadata_changes", false),
    ignore_bots: readBoolConfig("ignore_bots", true),
    include_labels: readLowerStringArrayConfig("include_labels"),
    exclude_labels: readLowerStringArrayConfig("exclude_labels"),
    max_initial_items_per_stream: readIntConfig("max_initial_items_per_stream", 20, 1, 200),
    poll_interval_seconds: readIntConfig("poll_interval_seconds", 300, 60, 86400),
    initial_lookback_hours: readIntConfig("initial_lookback_hours", 24, 1, 168),
    max_content_bytes: readIntConfig("max_content_bytes", 16384, 1024, 65536),
  };
}

// --- Checkpoint State Management & Deep Cloning ---

function emptyStreamState(epoch: number): StreamState {
  return {
    watermark: null,
    candidate_watermark: null,
    resume: null,
    history_floor: null,
    scan_anchor: null,
    baseline_epoch: epoch,
    items: {},
  };
}

function emptyRepoState(): RepoState {
  return {
    repo_id: null,
    full_name: null,
    baseline_epoch: 1,
    backoff_until: 0,
    consecutive_failures: 0,
    issues: emptyStreamState(1),
    pulls: emptyStreamState(1),
    releases: emptyStreamState(1),
  };
}

function cloneResume(r: StreamResume | null): StreamResume | null {
  if (!r) return null;
  const initEmitted =
    typeof r.initial_emitted === "number" && Number.isFinite(r.initial_emitted)
      ? Math.max(0, Math.floor(r.initial_emitted))
      : 0;
  if (r.kind === "issues") {
    return {
      kind: "issues",
      direction: r.direction === "desc" ? "desc" : "asc",
      logical_since: r.logical_since,
      next_url: r.next_url,
      page_count: r.page_count,
      anchor_pages: r.anchor_pages,
      pass_ids: r.pass_ids.slice(),
      pass_ids_overflow: r.pass_ids_overflow,
      prev_pass_ids: r.prev_pass_ids ? r.prev_pass_ids.slice() : null,
      has_later: r.has_later,
      max_updated_at: r.max_updated_at,
      initial_emitted: initEmitted,
    };
  }
  if (r.kind === "pulls") {
    return {
      kind: "pulls",
      stop_before: r.stop_before,
      candidate_watermark: r.candidate_watermark,
      next_url: r.next_url,
      page_count: r.page_count,
      initial_emitted: initEmitted,
    };
  }
  return {
    kind: "releases",
    stop_before: r.stop_before,
    candidate_watermark: r.candidate_watermark,
    next_url: r.next_url,
    page_count: r.page_count,
    initial_emitted: initEmitted,
  };
}

function cloneStreamState(st: StreamState): StreamState {
  const itemsCopy: Record<string, ItemFingerprint> = {};
  const keys = Object.keys(st.items);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    const fp = st.items[k];
    itemsCopy[k] = fp.ls
      ? { h: fp.h, t: fp.t, c: fp.c, u: fp.u, k: fp.k, ls: fp.ls }
      : { h: fp.h, t: fp.t, c: fp.c, u: fp.u, k: fp.k };
  }
  return {
    watermark: st.watermark,
    candidate_watermark: st.candidate_watermark,
    resume: cloneResume(st.resume),
    history_floor: st.history_floor,
    scan_anchor: st.scan_anchor,
    baseline_epoch: st.baseline_epoch,
    items: itemsCopy,
  };
}

function cloneSweepDoneStreams(src: Record<string, StreamName[]>): Record<string, StreamName[]> {
  const out: Record<string, StreamName[]> = {};
  const keys = Object.keys(src);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    if (src[k] && src[k].length > 0) {
      out[k] = src[k].slice();
    }
  }
  return out;
}

function cloneCheckpoint(cp: CheckpointState): CheckpointState {
  const reposCopy: Record<string, RepoState> = {};
  const keys = Object.keys(cp.repos);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    const rs = cp.repos[k];
    reposCopy[k] = {
      repo_id: rs.repo_id,
      full_name: rs.full_name,
      baseline_epoch: rs.baseline_epoch,
      backoff_until: rs.backoff_until,
      consecutive_failures: rs.consecutive_failures,
      issues: cloneStreamState(rs.issues),
      pulls: cloneStreamState(rs.pulls),
      releases: cloneStreamState(rs.releases),
    };
  }
  return {
    schema_version: cp.schema_version,
    next_repo_index: cp.next_repo_index,
    sweep_remaining: cp.sweep_remaining,
    sweep_pending: cp.sweep_pending.slice(),
    sweep_done_streams: cloneSweepDoneStreams(cp.sweep_done_streams),
    sweep_failed_all: cp.sweep_failed_all,
    repos: reposCopy,
  };
}

function normalizeItemsMap(raw: unknown): Record<string, ItemFingerprint> {
  const out: Record<string, ItemFingerprint> = {};
  if (!raw || typeof raw !== "object") return out;
  const obj = raw as Record<string, unknown>;
  const keys = Object.keys(obj);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    const entry = obj[k] as Record<string, unknown> | null;
    if (!entry || typeof entry !== "object") continue;
    const h = typeof entry["h"] === "string" ? (entry["h"] as string) : "";
    const t =
      typeof entry["t"] === "number" && Number.isFinite(entry["t"])
        ? Math.floor(entry["t"] as number)
        : 0;
    const c = Boolean(entry["c"]);
    const u =
      typeof entry["u"] === "number" && Number.isFinite(entry["u"]) && (entry["u"] as number) >= 0
        ? Math.floor(entry["u"] as number)
        : 0;
    const sameSecSeq =
      typeof entry["k"] === "number" && Number.isFinite(entry["k"]) && (entry["k"] as number) >= 0
        ? Math.floor(entry["k"] as number)
        : 0;
    const ls = typeof entry["ls"] === "string" && (entry["ls"] as string).trim() !== "" ? (entry["ls"] as string) : "";
    if (h) {
      out[k] = ls ? { h, t, c, u, k: sameSecSeq, ls } : { h, t, c, u, k: sameSecSeq };
    }
  }
  return out;
}

function normalizeStreamState(raw: unknown, defaultEpoch: number): StreamState {
  if (!raw || typeof raw !== "object") {
    return emptyStreamState(defaultEpoch);
  }
  const obj = raw as Record<string, unknown>;
  const epoch =
    typeof obj["baseline_epoch"] === "number" &&
    Number.isFinite(obj["baseline_epoch"]) &&
    (obj["baseline_epoch"] as number) >= 1
      ? Math.floor(obj["baseline_epoch"] as number)
      : defaultEpoch;

  let resume: StreamResume | null = null;
  if (obj["resume"] && typeof obj["resume"] === "object") {
    const r = obj["resume"] as Record<string, unknown>;
    if (r["kind"] === "issues" && typeof r["logical_since"] === "string") {
      const passIds: number[] = [];
      if (Array.isArray(r["pass_ids"])) {
        for (let i = 0; i < (r["pass_ids"] as unknown[]).length && passIds.length < MAX_PASS_IDS; i++) {
          const n = (r["pass_ids"] as unknown[])[i];
          if (typeof n === "number" && Number.isFinite(n)) passIds.push(Math.floor(n));
        }
      }
      let prevPassIds: number[] | null = null;
      if (Array.isArray(r["prev_pass_ids"])) {
        prevPassIds = [];
        for (let i = 0; i < (r["prev_pass_ids"] as unknown[]).length && prevPassIds.length < MAX_PASS_IDS; i++) {
          const n = (r["prev_pass_ids"] as unknown[])[i];
          if (typeof n === "number" && Number.isFinite(n)) prevPassIds.push(Math.floor(n));
        }
      }
      resume = {
        kind: "issues",
        direction: r["direction"] === "desc" ? "desc" : "asc",
        logical_since: r["logical_since"] as string,
        next_url: typeof r["next_url"] === "string" ? (r["next_url"] as string) : null,
        page_count: typeof r["page_count"] === "number" ? Math.max(0, Math.floor(r["page_count"] as number)) : 0,
        anchor_pages: typeof r["anchor_pages"] === "number" ? Math.max(0, Math.floor(r["anchor_pages"] as number)) : 0,
        pass_ids: passIds,
        pass_ids_overflow: Boolean(r["pass_ids_overflow"]),
        prev_pass_ids: prevPassIds,
        has_later: Boolean(r["has_later"]),
        max_updated_at: typeof r["max_updated_at"] === "string" ? (r["max_updated_at"] as string) : null,
        initial_emitted:
          typeof r["initial_emitted"] === "number" && Number.isFinite(r["initial_emitted"])
            ? Math.max(0, Math.floor(r["initial_emitted"] as number))
            : 0,
      };
    } else if (r["kind"] === "pulls" && typeof r["stop_before"] === "string") {
      resume = {
        kind: "pulls",
        stop_before: r["stop_before"] as string,
        candidate_watermark: typeof r["candidate_watermark"] === "string" ? (r["candidate_watermark"] as string) : null,
        next_url: typeof r["next_url"] === "string" ? (r["next_url"] as string) : null,
        page_count: typeof r["page_count"] === "number" ? Math.max(0, Math.floor(r["page_count"] as number)) : 0,
        initial_emitted:
          typeof r["initial_emitted"] === "number" && Number.isFinite(r["initial_emitted"])
            ? Math.max(0, Math.floor(r["initial_emitted"] as number))
            : 0,
      };
    } else if (r["kind"] === "releases" && typeof r["stop_before"] === "string") {
      resume = {
        kind: "releases",
        stop_before: r["stop_before"] as string,
        candidate_watermark: typeof r["candidate_watermark"] === "string" ? (r["candidate_watermark"] as string) : null,
        next_url: typeof r["next_url"] === "string" ? (r["next_url"] as string) : null,
        page_count: typeof r["page_count"] === "number" ? Math.max(0, Math.floor(r["page_count"] as number)) : 0,
        initial_emitted:
          typeof r["initial_emitted"] === "number" && Number.isFinite(r["initial_emitted"])
            ? Math.max(0, Math.floor(r["initial_emitted"] as number))
            : 0,
      };
    }
  }
  return {
    watermark: typeof obj["watermark"] === "string" ? (obj["watermark"] as string) : null,
    candidate_watermark: typeof obj["candidate_watermark"] === "string" ? (obj["candidate_watermark"] as string) : null,
    resume,
    history_floor: typeof obj["history_floor"] === "string" ? (obj["history_floor"] as string) : null,
    scan_anchor: typeof obj["scan_anchor"] === "string" ? (obj["scan_anchor"] as string) : null,
    baseline_epoch: epoch,
    items: normalizeItemsMap(obj["items"]),
  };
}

function isValidStreamName(v: unknown): v is StreamName {
  return v === "issues" || v === "pulls" || v === "releases";
}

function loadCheckpoint(raw: unknown, configuredRepos: string[]): CheckpointState {
  const cp: CheckpointState = {
    schema_version: 1,
    next_repo_index: 0,
    sweep_remaining: 0,
    sweep_pending: [],
    sweep_done_streams: {},
    sweep_failed_all: false,
    repos: {},
  };
  const cfgSet: Record<string, boolean> = {};
  for (let i = 0; i < configuredRepos.length; i++) {
    cfgSet[configuredRepos[i]] = true;
  }
  if (raw && typeof raw === "object") {
    const obj = raw as Record<string, unknown>;
    if (typeof obj["next_repo_index"] === "number" && Number.isFinite(obj["next_repo_index"])) {
      cp.next_repo_index = Math.max(0, Math.floor(obj["next_repo_index"] as number));
    }
    const pendingSet: Record<string, boolean> = {};
    if (Array.isArray(obj["sweep_pending"])) {
      for (let i = 0; i < (obj["sweep_pending"] as unknown[]).length; i++) {
        const entry = (obj["sweep_pending"] as unknown[])[i];
        if (typeof entry === "string" && cfgSet[entry] && !pendingSet[entry]) {
          pendingSet[entry] = true;
          cp.sweep_pending.push(entry);
        }
      }
    }
    cp.sweep_remaining = cp.sweep_pending.length;
    cp.sweep_failed_all = cp.sweep_pending.length > 0 && Boolean(obj["sweep_failed_all"]);

    const rawDone = obj["sweep_done_streams"] as Record<string, unknown> | null;
    if (cp.sweep_pending.length > 0 && rawDone && typeof rawDone === "object") {
      const doneKeys = Object.keys(rawDone);
      for (let i = 0; i < doneKeys.length; i++) {
        const rk = doneKeys[i];
        if (!pendingSet[rk]) continue;
        const arr = rawDone[rk];
        if (!Array.isArray(arr)) continue;
        const seenS: Record<string, boolean> = {};
        const clean: StreamName[] = [];
        for (let j = 0; j < arr.length; j++) {
          const sn = arr[j];
          if (isValidStreamName(sn) && !seenS[sn]) {
            seenS[sn] = true;
            clean.push(sn);
          }
        }
        if (clean.length > 0) {
          cp.sweep_done_streams[rk] = clean;
        }
      }
    }

    const rawRepos = obj["repos"] as Record<string, unknown> | null;
    if (rawRepos && typeof rawRepos === "object") {
      for (let i = 0; i < configuredRepos.length; i++) {
        const key = configuredRepos[i];
        const entry = rawRepos[key] as Record<string, unknown> | null;
        if (!entry || typeof entry !== "object") {
          cp.repos[key] = emptyRepoState();
          continue;
        }
        const epoch =
          typeof entry["baseline_epoch"] === "number" &&
          Number.isFinite(entry["baseline_epoch"]) &&
          (entry["baseline_epoch"] as number) >= 1
            ? Math.floor(entry["baseline_epoch"] as number)
            : 1;
        cp.repos[key] = {
          repo_id:
            typeof entry["repo_id"] === "number" &&
            Number.isFinite(entry["repo_id"]) &&
            (entry["repo_id"] as number) > 0
              ? Math.floor(entry["repo_id"] as number)
              : null,
          full_name: typeof entry["full_name"] === "string" ? (entry["full_name"] as string) : null,
          baseline_epoch: epoch,
          backoff_until:
            typeof entry["backoff_until"] === "number" && Number.isFinite(entry["backoff_until"])
              ? Math.floor(entry["backoff_until"] as number)
              : 0,
          consecutive_failures:
            typeof entry["consecutive_failures"] === "number" &&
            Number.isFinite(entry["consecutive_failures"])
              ? Math.max(0, Math.floor(entry["consecutive_failures"] as number))
              : 0,
          issues: normalizeStreamState(entry["issues"], epoch),
          pulls: normalizeStreamState(entry["pulls"], epoch),
          releases: normalizeStreamState(entry["releases"], epoch),
        };
      }
    }
  }
  for (let i = 0; i < configuredRepos.length; i++) {
    const key = configuredRepos[i];
    if (!cp.repos[key]) {
      cp.repos[key] = emptyRepoState();
    }
  }
  if (configuredRepos.length > 0) {
    cp.next_repo_index = cp.next_repo_index % configuredRepos.length;
  } else {
    cp.next_repo_index = 0;
    cp.sweep_pending = [];
    cp.sweep_done_streams = {};
    cp.sweep_remaining = 0;
    cp.sweep_failed_all = false;
  }
  return cp;
}

function getEnabledStreams(cfg: PluginConfig): StreamName[] {
  const enabled: StreamName[] = [];
  if (cfg.include_issues) enabled.push("issues");
  if (cfg.include_pull_requests) enabled.push("pulls");
  if (cfg.include_releases) enabled.push("releases");
  return enabled;
}

function anyStreamHasActiveResume(cp: CheckpointState, cfg: PluginConfig): boolean {
  const enabled = getEnabledStreams(cfg);
  if (enabled.length === 0) return false;
  for (let i = 0; i < cfg.repos.length; i++) {
    const r = cp.repos[cfg.repos[i]];
    if (!r) continue;
    for (let s = 0; s < enabled.length; s++) {
      if (r[enabled[s]].resume !== null) {
        return true;
      }
    }
  }
  return false;
}

// --- Fingerprint Capacity & Eviction (300/stream, 3000/instance) ---

interface EvictCandidate {
  repoKey: string;
  streamName: "issues" | "pulls" | "releases";
  itemKey: string;
  closed: boolean;
  ts: number;
}

function compareEvictOrder(a: EvictCandidate, b: EvictCandidate): number {
  if (a.closed !== b.closed) {
    return a.closed ? -1 : 1; // closed items evicted first
  }
  if (a.ts !== b.ts) {
    return a.ts - b.ts; // oldest t evicted first
  }
  if (a.repoKey < b.repoKey) return -1;
  if (a.repoKey > b.repoKey) return 1;
  if (a.streamName < b.streamName) return -1;
  if (a.streamName > b.streamName) return 1;
  if (a.itemKey < b.itemKey) return -1;
  if (a.itemKey > b.itemKey) return 1;
  return 0;
}

function evictStreamMap(
  repoKey: string,
  streamName: "issues" | "pulls" | "releases",
  items: Record<string, ItemFingerprint>,
  limit: number
): number {
  const keys = Object.keys(items);
  if (keys.length <= limit) return 0;
  const candidates: EvictCandidate[] = [];
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    const fp = items[k];
    candidates.push({
      repoKey,
      streamName,
      itemKey: k,
      closed: fp.c,
      ts: fp.t,
    });
  }
  candidates.sort(compareEvictOrder);
  const toRemove = keys.length - limit;
  for (let i = 0; i < toRemove; i++) {
    delete items[candidates[i].itemKey];
  }
  return toRemove;
}

function enforceItemCaps(cp: CheckpointState): void {
  const repoKeys = Object.keys(cp.repos);
  const streams: StreamName[] = ["issues", "pulls", "releases"];
  let evictedPerStream = 0;

  for (let r = 0; r < repoKeys.length; r++) {
    const rk = repoKeys[r];
    const rs = cp.repos[rk];
    for (let s = 0; s < streams.length; s++) {
      const sn = streams[s];
      const removed = evictStreamMap(rk, sn, rs[sn].items, MAX_ITEMS_PER_STREAM);
      if (removed > 0) {
        evictedPerStream += removed;
      }
    }
  }

  const all: EvictCandidate[] = [];
  for (let r = 0; r < repoKeys.length; r++) {
    const rk = repoKeys[r];
    const rs = cp.repos[rk];
    for (let s = 0; s < streams.length; s++) {
      const sn = streams[s];
      const map = rs[sn].items;
      const keys = Object.keys(map);
      for (let i = 0; i < keys.length; i++) {
        const k = keys[i];
        const fp = map[k];
        all.push({
          repoKey: rk,
          streamName: sn,
          itemKey: k,
          closed: fp.c,
          ts: fp.t,
        });
      }
    }
  }

  let evictedTotal = 0;
  if (all.length > MAX_ITEMS_TOTAL) {
    all.sort(compareEvictOrder);
    evictedTotal = all.length - MAX_ITEMS_TOTAL;
    for (let i = 0; i < evictedTotal; i++) {
      const c = all[i];
      delete cp.repos[c.repoKey][c.streamName].items[c.itemKey];
    }
  }

  if (evictedPerStream > 0 || evictedTotal > 0) {
    host.log(
      "warn",
      "github-source checkpoint fingerprint cap reached: evicted_per_stream=" +
        evictedPerStream +
        " evicted_global=" +
        evictedTotal
    );
  }
}

// --- URL, Strict 3-State Link Pagination & Rate-Limit Helpers ---

function getHeaderCI(headers: Record<string, string> | undefined, name: string): string {
  if (!headers) return "";
  const lower = name.toLowerCase();
  if (typeof headers[lower] === "string") return headers[lower];
  const keys = Object.keys(headers);
  for (let i = 0; i < keys.length; i++) {
    if (keys[i].toLowerCase() === lower) {
      return headers[keys[i]] || "";
    }
  }
  return "";
}

function updateRateLimitBudget(run: RunState, resp: HttpResponse): void {
  const limitStr = getHeaderCI(resp.headers, "x-ratelimit-limit");
  if (!limitStr) return;
  const limitNum = Number(limitStr.trim());
  if (!Number.isFinite(limitNum) || limitNum <= 0) return;
  if (limitNum <= 100) {
    run.authMode = "anonymous";
    if (run.requestBudget > MAX_REQUESTS_ANON) {
      run.requestBudget = MAX_REQUESTS_ANON;
    }
  } else {
    run.authMode = "pat";
  }
}

function detectRateLimit(resp: HttpResponse, nowMs: number): RateLimitSignal | null {
  const retryAfterHdr = getHeaderCI(resp.headers, "retry-after").trim();
  const remainingHdr = getHeaderCI(resp.headers, "x-ratelimit-remaining").trim();
  const resetHdr = getHeaderCI(resp.headers, "x-ratelimit-reset").trim();

  let isRateLimited = false;
  let reason = "";
  if (resp.status === 429) {
    isRateLimited = true;
    reason = "http_429";
  } else if (resp.status === 403) {
    if (remainingHdr === "0") {
      isRateLimited = true;
      reason = "primary_rate_limit";
    } else if (retryAfterHdr !== "") {
      isRateLimited = true;
      reason = "secondary_rate_limit_header";
    } else {
      const lowerBody = (resp.body || "").toLowerCase();
      if (
        lowerBody.indexOf("secondary rate limit") >= 0 ||
        lowerBody.indexOf("api rate limit exceeded") >= 0 ||
        lowerBody.indexOf("abuse detection") >= 0
      ) {
        isRateLimited = true;
        reason = "secondary_rate_limit_body";
      }
    }
  }
  if (!isRateLimited) return null;

  let retryMs = DEFAULT_RATE_LIMIT_RETRY_MS;
  if (retryAfterHdr !== "") {
    const secs = Number(retryAfterHdr);
    if (Number.isFinite(secs) && secs > 0) {
      retryMs = Math.ceil(secs * 1000);
    } else {
      const parsedDate = Date.parse(retryAfterHdr);
      if (Number.isFinite(parsedDate) && parsedDate > nowMs) {
        retryMs = parsedDate - nowMs;
      }
    }
  } else if (remainingHdr === "0" && resetHdr !== "") {
    const resetSec = Number(resetHdr);
    if (Number.isFinite(resetSec) && resetSec > 0) {
      const delta = resetSec * 1000 - nowMs + 1000;
      retryMs = delta > MIN_DELAY_MS ? delta : MIN_DELAY_MS;
    }
  }

  if (retryMs < MIN_DELAY_MS) retryMs = MIN_DELAY_MS;
  if (retryMs > MAX_DELAY_MS) retryMs = MAX_DELAY_MS;
  return { retryAfterMs: retryMs, status: resp.status, reason };
}

function hasUnsafePathToken(rawPath: string): boolean {
  const lower = rawPath.toLowerCase();
  return (
    lower.indexOf("..") >= 0 ||
    lower.indexOf("\\") >= 0 ||
    lower.indexOf("//") >= 0 ||
    lower.indexOf("%2e") >= 0 ||
    lower.indexOf("%2f") >= 0 ||
    lower.indexOf("%5c") >= 0 ||
    lower.indexOf("%00") >= 0
  );
}

function safeDecodeQueryComponent(raw: string): { ok: boolean; value: string } {
  try {
    return { ok: true, value: decodeURIComponent(raw.replace(/\+/g, " ")) };
  } catch (_e) {
    return { ok: false, value: "" };
  }
}

function validateNextPaginationURL(
  rawUrl: string,
  currentUrl: string,
  canonicalRepo: string,
  repoId: number,
  expect: PaginationExpectation
): NextLinkResult {
  const trimmed = rawUrl.trim();
  if (!trimmed) {
    return { kind: "invalid", reason: "empty next pagination URL" };
  }
  if (trimmed === currentUrl) {
    return { kind: "invalid", reason: "next pagination URL points to current URL (self-loop)" };
  }
  if (!trimmed.startsWith("https://api.github.com/")) {
    return { kind: "invalid", reason: "next pagination URL origin is not https://api.github.com" };
  }
  if (trimmed.indexOf("#") >= 0 || trimmed.indexOf("@") >= 0 || /[\r\n\t\x00\s]/.test(trimmed)) {
    return { kind: "invalid", reason: "next pagination URL contains forbidden fragment, userinfo, or whitespace" };
  }

  const rest = trimmed.slice("https://api.github.com".length);
  const qIdx = rest.indexOf("?");
  const rawPath = qIdx >= 0 ? rest.slice(0, qIdx) : rest;
  const rawQuery = qIdx >= 0 ? rest.slice(qIdx + 1) : "";

  if (hasUnsafePathToken(rawPath)) {
    return { kind: "invalid", reason: "next pagination URL path contains unsafe segment" };
  }
  const lowerPath = rawPath.toLowerCase();
  const expectedRepoPath = "/repos/" + canonicalRepo + "/" + expect.stream;
  const expectedIdPath = "/repositories/" + repoId + "/" + expect.stream;
  if (lowerPath !== expectedRepoPath && lowerPath !== expectedIdPath) {
    return { kind: "invalid", reason: "next pagination URL path does not match active repo/stream" };
  }
  if (rawQuery === "") {
    return { kind: "invalid", reason: "next pagination URL missing query parameters" };
  }

  const params: Record<string, string> = {};
  const pairs = rawQuery.split("&");
  for (let i = 0; i < pairs.length; i++) {
    const pair = pairs[i];
    if (!pair) continue;
    const eq = pair.indexOf("=");
    if (eq <= 0) {
      return { kind: "invalid", reason: "malformed query parameter in next pagination URL" };
    }
    const rawKey = pair.slice(0, eq);
    const rawVal = pair.slice(eq + 1);
    if (!ALLOWED_QUERY_PARAMS[rawKey]) {
      return { kind: "invalid", reason: "disallowed query parameter: " + rawKey };
    }
    const decoded = safeDecodeQueryComponent(rawVal);
    if (!decoded.ok) {
      return { kind: "invalid", reason: "invalid percent-encoding for parameter: " + rawKey };
    }
    if (Object.prototype.hasOwnProperty.call(params, rawKey)) {
      return { kind: "invalid", reason: "duplicate query parameter: " + rawKey };
    }
    params[rawKey] = decoded.value;
  }

  // Must carry an actual pagination cursor or valid positive integer page number.
  const hasPage = typeof params["page"] === "string" && params["page"] !== "";
  const hasAfter = typeof params["after"] === "string" && params["after"] !== "";
  const hasBefore = typeof params["before"] === "string" && params["before"] !== "";
  const hasCursor = typeof params["cursor"] === "string" && params["cursor"] !== "";
  if (!hasPage && !hasAfter && !hasBefore && !hasCursor) {
    return { kind: "invalid", reason: "next pagination URL missing page/after/before/cursor parameter" };
  }
  if (hasPage) {
    if (!/^[1-9][0-9]*$/.test(params["page"])) {
      return { kind: "invalid", reason: "invalid page parameter: " + params["page"] };
    }
  }

  // Strict stream semantic consistency check.
  if (params["per_page"] !== String(PER_PAGE)) {
    return { kind: "invalid", reason: "per_page drifted from " + PER_PAGE };
  }

  if (expect.stream === "issues") {
    if (params["state"] !== "all") {
      return { kind: "invalid", reason: "issues state drifted from all" };
    }
    if (params["sort"] !== "updated") {
      return { kind: "invalid", reason: "issues sort drifted from updated" };
    }
    const wantDir = expect.expectedDirection || "asc";
    if (params["direction"] !== wantDir) {
      return { kind: "invalid", reason: "issues direction drifted from " + wantDir };
    }
    if (!expect.expectedSinceISO) {
      return { kind: "invalid", reason: "issues expected since missing" };
    }
    if (typeof params["since"] !== "string" || params["since"] === "") {
      return { kind: "invalid", reason: "issues next pagination URL missing since parameter" };
    }
    const gotSinceMs = parseISOMs(params["since"]);
    const wantSinceMs = parseISOMs(expect.expectedSinceISO);
    if (!Number.isFinite(gotSinceMs) || gotSinceMs !== wantSinceMs) {
      return { kind: "invalid", reason: "issues since parameter drifted from active scan anchor" };
    }
  } else if (expect.stream === "pulls") {
    if (params["state"] !== "all") {
      return { kind: "invalid", reason: "pulls state drifted from all" };
    }
    if (params["sort"] !== "updated") {
      return { kind: "invalid", reason: "pulls sort drifted from updated" };
    }
    if (params["direction"] !== "desc") {
      return { kind: "invalid", reason: "pulls direction drifted from desc" };
    }
    if (Object.prototype.hasOwnProperty.call(params, "since")) {
      return { kind: "invalid", reason: "unexpected since parameter on pulls pagination URL" };
    }
  } else {
    // releases
    if (
      Object.prototype.hasOwnProperty.call(params, "state") ||
      Object.prototype.hasOwnProperty.call(params, "sort") ||
      Object.prototype.hasOwnProperty.call(params, "direction") ||
      Object.prototype.hasOwnProperty.call(params, "since")
    ) {
      return { kind: "invalid", reason: "unexpected filter parameter on releases pagination URL" };
    }
  }

  return { kind: "valid", url: trimmed };
}

function parseNextLink(
  linkHeader: string,
  currentUrl: string,
  canonicalRepo: string,
  repoId: number,
  expect: PaginationExpectation
): NextLinkResult {
  if (!linkHeader || linkHeader.trim() === "") {
    return { kind: "none" };
  }
  const parts = linkHeader.split(",");
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i].trim();
    if (!part) continue;
    if (/;\s*rel\s*=\s*"?next"?(?:\s*;|\s*$)/i.test(part)) {
      const match = part.match(/^<([^>]+)>(.*)$/);
      if (!match) {
        return { kind: "invalid", reason: "malformed rel=next Link header entry" };
      }
      return validateNextPaginationURL(match[1], currentUrl, canonicalRepo, repoId, expect);
    }
  }
  return { kind: "none" };
}

function validateSafeGitHubHtmlURL(raw: unknown, canonicalRepo: string, fallbackUrl: string): string {
  if (typeof raw !== "string") return fallbackUrl;
  const trimmed = raw.trim();
  if (!trimmed || /[\r\n\t\x00\s]/.test(trimmed)) return fallbackUrl;
  if (utf8ByteLength(trimmed) > MAX_URL_BYTES) return fallbackUrl;
  if (!trimmed.startsWith("https://github.com/")) return fallbackUrl;
  if (trimmed.indexOf("@") >= 0) return fallbackUrl;
  const pathPart = trimmed.slice("https://github.com/".length);
  if (hasUnsafePathToken("/" + pathPart)) return fallbackUrl;
  if (!pathPart.toLowerCase().startsWith(canonicalRepo + "/")) {
    return fallbackUrl;
  }
  return trimmed;
}

// --- Message Formatting & Exact JSON Byte Budgeting ---

function extractGitHubLabels(rawLabels: unknown): string[] {
  if (!Array.isArray(rawLabels)) return [];
  const seen = newNullProtoMap();
  const out: string[] = [];
  for (let i = 0; i < rawLabels.length && out.length < MAX_LABEL_COUNT; i++) {
    const entry = rawLabels[i];
    let name = "";
    if (typeof entry === "string") {
      name = truncateCodePoints(sanitizeInline(entry), MAX_LABEL_CHARS, "…");
    } else if (entry && typeof entry === "object") {
      name = truncateCodePoints(sanitizeInline((entry as Record<string, unknown>)["name"]), MAX_LABEL_CHARS, "…");
    }
    if (name && !hasOwnTrue(seen, name)) {
      seen[name] = true;
      out.push(name);
    }
  }
  return out;
}

function isBotAccount(rawUser: unknown): boolean {
  if (!rawUser || typeof rawUser !== "object") return false;
  const obj = rawUser as Record<string, unknown>;
  const userType = typeof obj["type"] === "string" ? obj["type"].trim().toLowerCase() : "";
  if (userType === "bot") return true;
  const login = typeof obj["login"] === "string" ? obj["login"].trim().toLowerCase() : "";
  if (login.endsWith("[bot]")) return true;
  return false;
}

function extractRawLowerLabelSet(rawLabels: unknown): Record<string, boolean> {
  const out = newNullProtoMap();
  if (!Array.isArray(rawLabels)) return out;
  for (let i = 0; i < rawLabels.length; i++) {
    const entry = rawLabels[i];
    let name = "";
    if (typeof entry === "string") {
      name = sanitizeInline(entry).toLowerCase();
    } else if (entry && typeof entry === "object") {
      name = sanitizeInline((entry as Record<string, unknown>)["name"]).toLowerCase();
    }
    if (name) {
      out[name] = true;
    }
  }
  return out;
}

function sortedLowerLabelKeys(labelSet: Record<string, boolean>): string[] {
  const keys = Object.keys(labelSet);
  keys.sort();
  return keys;
}

function hasExcludedLabel(labelSet: Record<string, boolean>, excludeLabels: string[]): boolean {
  for (let i = 0; i < excludeLabels.length; i++) {
    if (hasOwnTrue(labelSet, excludeLabels[i])) return true;
  }
  return false;
}

function matchesIncludeLabels(labelSet: Record<string, boolean>, includeLabels: string[]): boolean {
  if (includeLabels.length === 0) return true;
  for (let i = 0; i < includeLabels.length; i++) {
    if (hasOwnTrue(labelSet, includeLabels[i])) return true;
  }
  return false;
}

function passesLabelFilter(labelSet: Record<string, boolean>, cfg: PluginConfig): boolean {
  if (hasExcludedLabel(labelSet, cfg.exclude_labels)) return false;
  if (!matchesIncludeLabels(labelSet, cfg.include_labels)) return false;
  return true;
}

function computeCappedHistoryFloor(
  historyFloorISO: string,
  nextWatermark: string | null,
  lastAcceptedMs: number
): string {
  if (!nextWatermark) return historyFloorISO;
  const wmMs = parseISOMs(nextWatermark);
  if (!Number.isFinite(wmMs)) return historyFloorISO;
  if (Number.isFinite(lastAcceptedMs) && lastAcceptedMs < wmMs) {
    return maxISO(historyFloorISO, nextWatermark) || historyFloorISO;
  }
  return maxISO(historyFloorISO, formatISOSeconds(wmMs + 1000)) || historyFloorISO;
}

function computeIncrementalScanFloorMs(wmMs: number, historyFloorMs: number): number {
  const overlapped = wmMs - OVERLAP_MS;
  // Keep watermark's own second inside the scan window even when history_floor was raised to wm + 1s
  // after a same-second initial-cap cutoff, so tracked items changing within watermark's second are caught.
  const effectiveFloor = historyFloorMs > wmMs ? wmMs : historyFloorMs;
  return overlapped > effectiveFloor ? overlapped : effectiveFloor;
}

function extractReviewers(
  rawReviewers: unknown,
  rawTeams: unknown
): { reviewers: string[]; teams: string[]; display: string[] } {
  const revSeen: Record<string, boolean> = {};
  const reviewers: string[] = [];
  if (Array.isArray(rawReviewers)) {
    for (let i = 0; i < rawReviewers.length; i++) {
      const entry = rawReviewers[i] as Record<string, unknown> | null;
      const login = entry ? truncateCodePoints(sanitizeInline(entry["login"]).toLowerCase(), MAX_REVIEWER_CHARS, "") : "";
      if (login && !revSeen[login]) {
        revSeen[login] = true;
        reviewers.push(login);
      }
    }
  }
  reviewers.sort();

  const teamSeen: Record<string, boolean> = {};
  const teams: string[] = [];
  if (Array.isArray(rawTeams)) {
    for (let i = 0; i < rawTeams.length; i++) {
      const entry = rawTeams[i] as Record<string, unknown> | null;
      const slug = entry
        ? truncateCodePoints(sanitizeInline(entry["slug"] || entry["name"]).toLowerCase(), MAX_REVIEWER_CHARS, "")
        : "";
      if (slug && !teamSeen[slug]) {
        teamSeen[slug] = true;
        teams.push(slug);
      }
    }
  }
  teams.sort();

  const display: string[] = [];
  for (let i = 0; i < reviewers.length && display.length < MAX_REVIEWER_COUNT; i++) {
    display.push("@" + reviewers[i]);
  }
  for (let i = 0; i < teams.length && display.length < MAX_REVIEWER_COUNT; i++) {
    display.push("team:" + teams[i]);
  }
  return { reviewers, teams, display };
}

function buildMessageContent(params: {
  displayRepo: string;
  itemType: string;
  refLabel: string;
  statusText: string;
  reasonText: string;
  author: string;
  githubLabels: string[];
  reviewersDisplay: string[];
  originalUrl: string;
  rawBody: string;
  maxContentBytes: number;
}): string {
  const headerLines: string[] = [];
  headerLines.push("仓库: " + params.displayRepo + "（公开）");
  headerLines.push("类型: " + params.itemType + " · " + params.refLabel);
  headerLines.push("状态: " + params.statusText + "（触发原因: " + params.reasonText + "）");
  headerLines.push("作者: " + (params.author ? "@" + params.author : "未知"));
  if (params.githubLabels.length > 0) {
    const labelText = truncateCodePoints(params.githubLabels.join(", "), 200, "…");
    headerLines.push("GitHub 原仓标签: " + labelText);
  }
  if (params.reviewersDisplay.length > 0) {
    const revText = truncateCodePoints(params.reviewersDisplay.join(", "), 200, "…");
    headerLines.push("评审人: " + revText);
  }
  headerLines.push("原文链接: " + params.originalUrl);

  let headerBlock = headerLines.join("\n");
  if (utf8ByteLength(headerBlock) > params.maxContentBytes) {
    headerBlock = truncateUtf8Bytes(headerBlock, params.maxContentBytes, "…");
    return headerBlock;
  }

  const cleanBody = sanitizeBodyText(params.rawBody);
  if (!cleanBody) {
    return headerBlock;
  }

  const sep = "\n\n---\n\n";
  const headerAndSepBytes = utf8ByteLength(headerBlock) + utf8ByteLength(sep);
  const remaining = params.maxContentBytes - headerAndSepBytes;
  if (remaining <= 0) {
    return headerBlock;
  }

  const bodyTruncated = truncateUtf8Bytes(cleanBody, remaining, "\n…（正文已按字节上限截断）");
  const full = headerBlock + sep + bodyTruncated;
  if (utf8ByteLength(full) > params.maxContentBytes) {
    return truncateUtf8Bytes(full, params.maxContentBytes, "");
  }
  return full;
}

// Compute exact UTF-8 serialized JSON byte length matching Go json.Marshal
// (including Go's HTML-safe escaping of '<', '>', '&' -> \u003c/\u003e/\u0026 (+5 B each)
// and U+2028/U+2029 -> \u2028/\u2029 (+3 B each)).
function serializedMsgBytes(msg: OutgoingMessage): number {
  const jsonStr = JSON.stringify(msg);
  let total = utf8ByteLength(jsonStr);
  for (let i = 0; i < jsonStr.length; i++) {
    const c = jsonStr.charCodeAt(i);
    if (c === 0x3c || c === 0x3e || c === 0x26) {
      total += 5;
    } else if (c === 0x2028 || c === 0x2029) {
      total += 3;
    }
  }
  return total;
}

function ensureMessageFitsBatchCap(msg: OutgoingMessage): OutgoingMessage {
  const singleCap = MAX_BATCH_BYTES - 2; // room for surrounding '[' and ']'
  if (serializedMsgBytes(msg) <= singleCap) {
    return msg;
  }
  // Fallback 1: reduce metadata to minimal safe structural fields.
  const trimmedMeta: Record<string, unknown> = {
    provider: msg.metadata["provider"],
    repo_id: msg.metadata["repo_id"],
    repo: msg.metadata["repo"],
    stream: msg.metadata["stream"],
    baseline_epoch: msg.metadata["baseline_epoch"],
    seq: msg.metadata["seq"],
  };
  let cur: OutgoingMessage = {
    external_id: msg.external_id,
    kind: msg.kind,
    title: truncateCodePoints(msg.title, MAX_TITLE_CHARS, "…"),
    content: msg.content,
    content_type: msg.content_type,
    occurred_at: msg.occurred_at,
    original_url: msg.original_url,
    metadata: trimmedMeta,
  };
  let bytes = serializedMsgBytes(cur);
  if (bytes <= singleCap) {
    return cur;
  }
  // Fallback 2: iteratively shrink content until serialized JSON fits strictly within singleCap.
  let targetContentBytes = Math.floor(utf8ByteLength(cur.content) * (singleCap / bytes)) - 256;
  while (bytes > singleCap && targetContentBytes > 0) {
    cur = {
      external_id: cur.external_id,
      kind: cur.kind,
      title: cur.title,
      content: truncateUtf8Bytes(cur.content, targetContentBytes, "\n…（正文已按批量上限截断）"),
      content_type: cur.content_type,
      occurred_at: cur.occurred_at,
      original_url: cur.original_url,
      metadata: cur.metadata,
    };
    bytes = serializedMsgBytes(cur);
    targetContentBytes = Math.floor(targetContentBytes * 0.75);
  }
  if (bytes > singleCap) {
    cur = {
      external_id: cur.external_id,
      kind: cur.kind,
      title: truncateCodePoints(cur.title, 120, "…"),
      content: "",
      content_type: cur.content_type,
      occurred_at: cur.occurred_at,
      original_url: cur.original_url,
      metadata: { provider: "github" },
    };
  }
  return cur;
}

// --- Segmented Atomic Batch Commit & Immutable Committed Checkpoint ---

function isCASConflictError(err: unknown): boolean {
  const msg = String(
    err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err
  ).toLowerCase();
  return msg.indexOf("revision mismatch") >= 0 || msg.indexOf("conflict") >= 0;
}

function isRunExpiredError(err: unknown): boolean {
  const msg = String(
    err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err
  ).toLowerCase();
  return (
    msg.indexOf("run context expired") >= 0 ||
    msg.indexOf("generation superseded") >= 0 ||
    msg.indexOf("instance is disabled") >= 0 ||
    msg.indexOf("instance is closed") >= 0
  );
}

function applyPendingBackoffs(cp: CheckpointState, pending: Record<string, RepoBackoffOverlay>): void {
  const keys = Object.keys(pending);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    if (cp.repos[k]) {
      cp.repos[k].backoff_until = pending[k].backoff_until;
      cp.repos[k].consecutive_failures = pending[k].consecutive_failures;
    }
  }
}

function commitBatchSegment(run: RunState, messages: OutgoingMessage[], candidateCP: CheckpointState): void {
  applyPendingBackoffs(candidateCP, run.pendingBackoffs);
  enforceItemCaps(candidateCP);
  try {
    const res = host.commitBatch(messages, candidateCP, {
      expected_revision: run.currentRev,
    }) as CommitBatchResult;
    // ONLY replace committedCheckpoint AFTER host.commitBatch succeeds!
    run.committedCheckpoint = candidateCP;
    run.pendingBackoffs = {};
    run.currentRev = res.revision;
    run.totalCommitted += res.committed;
    run.totalDeduplicated += res.deduplicated || 0;
  } catch (err) {
    run.commitAborted = true;
    if (isCASConflictError(err)) {
      host.log("warn", "github-source commitBatch CAS conflict at revision=" + run.currentRev + "; aborting run");
    } else {
      host.log("error", "github-source commitBatch failed at revision=" + run.currentRev + "; aborting run");
    }
    throw err;
  }
}

function applyRepoMetaToCandidate(cp: CheckpointState, repoKey: string, meta: GitHubRepoMeta, epoch: number): void {
  const rs = cp.repos[repoKey];
  rs.repo_id = meta.id;
  rs.full_name = meta.full_name;
  rs.baseline_epoch = epoch;
  rs.consecutive_failures = 0;
  rs.backoff_until = 0;
}

function commitPageUpdates(
  run: RunState,
  repoKey: string,
  streamName: "issues" | "pulls" | "releases",
  updates: PendingItemUpdate[],
  applyPreSplitState: (cp: CheckpointState) => void,
  applyPostPageState: (cp: CheckpointState) => void
): void {
  let batchMsgs: OutgoingMessage[] = [];
  let batchUpdates: PendingItemUpdate[] = [];
  let batchJsonBytes = 2; // "[]"
  let committedInitialDelta = 0;

  for (let i = 0; i < updates.length; i++) {
    const upd = updates[i];
    if (upd.message !== null) {
      const safeMsg = ensureMessageFitsBatchCap(upd.message);
      const msgBytes = serializedMsgBytes(safeMsg);
      const addedBytes = (batchMsgs.length === 0 ? 0 : 1) + msgBytes;

      if (
        batchMsgs.length > 0 &&
        (batchMsgs.length >= MAX_BATCH_COUNT || batchJsonBytes + addedBytes > MAX_BATCH_BYTES)
      ) {
        // Intermediate sub-batch: commit ONLY these messages & their fingerprints,
        // keeping resume pointing to the CURRENT page (NEVER next page or advanced watermark!)
        // and atomically advancing resume.initial_emitted by newly emitted initial items in this sub-batch.
        const midCand = cloneCheckpoint(run.committedCheckpoint);
        applyPreSplitState(midCand);
        const midItems = midCand.repos[repoKey][streamName].items;
        let subBatchInitialNew = 0;
        for (let j = 0; j < batchUpdates.length; j++) {
          midItems[batchUpdates[j].key] = batchUpdates[j].fp;
          if (batchUpdates[j].isInitialNew) {
            subBatchInitialNew += 1;
          }
        }
        const midResume = midCand.repos[repoKey][streamName].resume;
        if (midResume && committedInitialDelta + subBatchInitialNew > 0) {
          const baseEmitted = typeof midResume.initial_emitted === "number" ? midResume.initial_emitted : 0;
          midResume.initial_emitted = baseEmitted + committedInitialDelta + subBatchInitialNew;
        }
        commitBatchSegment(run, batchMsgs, midCand);
        committedInitialDelta += subBatchInitialNew;
        batchMsgs = [];
        batchUpdates = [];
        batchJsonBytes = 2;
      }

      batchMsgs.push(safeMsg);
      batchUpdates.push(upd);
      batchJsonBytes += (batchMsgs.length === 1 ? 0 : 1) + msgBytes;
    } else {
      batchUpdates.push(upd);
    }
  }

  // Final sub-batch of this page: atomically persist remaining fingerprints + post-page state transition.
  const prevStream = run.committedCheckpoint.repos[repoKey][streamName];
  const finalCand = cloneCheckpoint(run.committedCheckpoint);
  const finalItems = finalCand.repos[repoKey][streamName].items;
  let fingerprintStateChanged = false;
  let finalSubBatchInitialNew = 0;
  for (let j = 0; j < batchUpdates.length; j++) {
    const upd = batchUpdates[j];
    const oldFp = prevStream.items[upd.key];
    if (!oldFp || oldFp.h !== upd.fp.h || oldFp.c !== upd.fp.c || (oldFp.ls || "") !== (upd.fp.ls || "")) {
      fingerprintStateChanged = true;
    }
    finalItems[upd.key] = upd.fp;
    if (upd.isInitialNew) {
      finalSubBatchInitialNew += 1;
    }
  }
  applyPostPageState(finalCand);
  const nextStream = finalCand.repos[repoKey][streamName];
  if (nextStream.resume && committedInitialDelta + finalSubBatchInitialNew > 0) {
    const baseEmitted = typeof nextStream.resume.initial_emitted === "number" ? nextStream.resume.initial_emitted : 0;
    nextStream.resume.initial_emitted = baseEmitted + committedInitialDelta + finalSubBatchInitialNew;
  }

  const mustCommit =
    batchMsgs.length > 0 ||
    fingerprintStateChanged ||
    nextStream.watermark !== prevStream.watermark ||
    nextStream.history_floor !== prevStream.history_floor ||
    nextStream.resume !== null ||
    prevStream.resume !== null ||
    finalCand.repos[repoKey].repo_id !== run.committedCheckpoint.repos[repoKey].repo_id;

  if (mustCommit) {
    commitBatchSegment(run, batchMsgs, finalCand);
  }
}

// --- Budget & HTTP Execution ---

function isBudgetExhausted(run: RunState): boolean {
  const elapsed = Date.now() - run.startMs;
  return elapsed >= SOFT_TIMEOUT_MS || run.requestCount >= run.requestBudget;
}

function doGitHubGet(run: RunState, url: string): HttpResponse {
  run.requestCount += 1;
  const resp = host.http.request({
    url,
    method: "GET",
    headers: defaultHeaders(),
  }) as HttpResponse;
  updateRateLimitBudget(run, resp);
  return resp;
}

function parseRepoMeta(resp: HttpResponse, canonicalRepo: string): GitHubRepoMeta {
  if (resp.status !== 200) {
    throw new Error("metadata HTTP " + resp.status);
  }
  const doc = JSON.parse(resp.body) as Record<string, unknown>;
  if (!doc || typeof doc !== "object") {
    throw new Error("metadata response is not a JSON object");
  }
  const id = doc["id"];
  const fullName = doc["full_name"];
  const isPrivate = doc["private"];
  if (typeof id !== "number" || !Number.isInteger(id) || id <= 0) {
    throw new Error("metadata missing valid numeric id");
  }
  if (typeof fullName !== "string" || fullName.toLowerCase() !== canonicalRepo) {
    throw new Error("metadata full_name mismatch for " + canonicalRepo);
  }
  if (isPrivate !== false) {
    throw new Error("repository " + canonicalRepo + " is not public");
  }
  return { id, full_name: fullName, private: false };
}

// --- Issues Stream Sync ---

function buildIssuesPage1URL(canonicalRepo: string, logicalSinceMs: number, direction: "asc" | "desc"): string {
  const querySince = formatISOSeconds(logicalSinceMs - 1000);
  return (
    API_BASE +
    "/repos/" +
    canonicalRepo +
    "/issues?state=all&sort=updated&direction=" +
    direction +
    "&per_page=" +
    PER_PAGE +
    "&since=" +
    encodeURIComponent(querySince)
  );
}

function issueLifecycleCode(closed: boolean, stateReason: string): string {
  if (!closed) return "o";
  if (stateReason === "not_planned") return "cn";
  if (stateReason === "duplicate") return "cd";
  if (stateReason === "" || stateReason === "completed") return "c";
  return "c:" + stateReason;
}

function sortedUniqueNumbers(arr: number[]): number[] {
  const seen: Record<number, boolean> = {};
  const out: number[] = [];
  for (let i = 0; i < arr.length; i++) {
    const n = arr[i];
    if (!seen[n]) {
      seen[n] = true;
      out.push(n);
    }
  }
  out.sort((a, b) => a - b);
  return out;
}

function numberArraysEqual(a: number[] | null, b: number[] | null): boolean {
  if (!a || !b) return false;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

function syncIssuesStream(
  run: RunState,
  cfg: PluginConfig,
  canonicalRepo: string,
  meta: GitHubRepoMeta,
  epoch: number
): void {
  const initSt = run.committedCheckpoint.repos[canonicalRepo].issues;
  const historyFloorISO =
    initSt.history_floor || formatISOSeconds(run.nowMs - cfg.initial_lookback_hours * 3600 * 1000);
  const historyFloorMs = parseISOMs(historyFloorISO);

  let workResume: IssuesResume;
  let scanAnchorISO = initSt.scan_anchor;
  const hasLegacyAscInitialResume =
    initSt.watermark === null &&
    initSt.resume !== null &&
    initSt.resume.kind === "issues" &&
    initSt.resume.direction !== "desc";

  if (initSt.resume && initSt.resume.kind === "issues" && !hasLegacyAscInitialResume) {
    workResume = cloneResume(initSt.resume) as IssuesResume;
    const dir: "asc" | "desc" = workResume.direction === "desc" ? "desc" : "asc";
    workResume.direction = dir;
    if (!workResume.next_url) {
      const lsMs = parseISOMs(workResume.logical_since);
      workResume.next_url = buildIssuesPage1URL(canonicalRepo, Number.isFinite(lsMs) ? lsMs : historyFloorMs, dir);
    }
  } else if (initSt.watermark === null) {
    if (hasLegacyAscInitialResume) {
      host.log(
        "info",
        "github-source resetting legacy v1.0.0 asc initial issues resume to v1.1.0 desc baseline on " + canonicalRepo
      );
    }
    // Initial baseline scan: fetch newest first (direction=desc) up to max_initial_items_per_stream.
    const logicalSinceISO = historyFloorISO;
    scanAnchorISO = logicalSinceISO;
    workResume = {
      kind: "issues",
      direction: "desc",
      logical_since: logicalSinceISO,
      next_url: buildIssuesPage1URL(canonicalRepo, historyFloorMs, "desc"),
      page_count: 0,
      anchor_pages: 0,
      pass_ids: [],
      pass_ids_overflow: false,
      prev_pass_ids: null,
      has_later: false,
      max_updated_at: null,
      initial_emitted: 0,
    };
  } else {
    let logicalSinceMs = historyFloorMs;
    const wmMs = parseISOMs(initSt.watermark);
    if (Number.isFinite(wmMs)) {
      logicalSinceMs = computeIncrementalScanFloorMs(wmMs, historyFloorMs);
    }
    const logicalSinceISO = formatISOSeconds(logicalSinceMs);
    scanAnchorISO = logicalSinceISO;
    workResume = {
      kind: "issues",
      direction: "asc",
      logical_since: logicalSinceISO,
      next_url: buildIssuesPage1URL(canonicalRepo, logicalSinceMs, "asc"),
      page_count: 0,
      anchor_pages: 0,
      pass_ids: [],
      pass_ids_overflow: false,
      prev_pass_ids: null,
      has_later: false,
      max_updated_at: null,
      initial_emitted: 0,
    };
  }

  let pagesThisRun = 0;
  while (pagesThisRun < MAX_PAGES_PER_STREAM) {
    if (isBudgetExhausted(run)) {
      run.budgetYielded = true;
      run.hasMoreWork = true;
      return;
    }

    const reqDir: "asc" | "desc" = workResume.direction === "desc" ? "desc" : "asc";
    const isInitialDesc = reqDir === "desc";
    const reqUrl = workResume.next_url as string;
    const pageStartResume = cloneResume(workResume) as IssuesResume;
    const resp = doGitHubGet(run, reqUrl);
    const rl = detectRateLimit(resp, Date.now());
    if (rl) {
      run.rateLimited = rl;
      return;
    }
    if (resp.status !== 200) {
      throw new Error("issues HTTP " + resp.status);
    }

    const rawItems = JSON.parse(resp.body);
    if (!Array.isArray(rawItems)) {
      throw new Error("issues response is not an array");
    }

    const committedSt = run.committedCheckpoint.repos[canonicalRepo].issues;
    const isInitialScan = committedSt.watermark === null && isInitialDesc;
    const emittedBeforePage =
      isInitialScan && typeof workResume.initial_emitted === "number" ? workResume.initial_emitted : 0;
    let newInitialMatched = 0;
    let reachedInitialCap = isInitialScan && emittedBeforePage >= cfg.max_initial_items_per_stream;
    let reachedHistoryFloor = false;
    let lastAcceptedMs = NaN;

    const logicalSinceMs = parseISOMs(workResume.logical_since);
    const expectedSinceISO = formatISOSeconds(logicalSinceMs - 1000);
    const nowTs = Date.now();
    const updates: PendingItemUpdate[] = [];
    const seenPassIds: Record<number, boolean> = {};
    if (!isInitialDesc) {
      for (let i = 0; i < workResume.pass_ids.length; i++) {
        seenPassIds[workResume.pass_ids[i]] = true;
      }
    }
    let pageHadAnchorItem = false;

    for (let i = 0; i < rawItems.length && !reachedInitialCap; i++) {
      const item = rawItems[i] as Record<string, unknown> | null;
      if (!item || typeof item !== "object") continue;
      const num = item["number"];
      if (typeof num !== "number" || !Number.isInteger(num) || num <= 0) continue;
      const rawUpdatedMs = parseISOMs(item["updated_at"]);
      const updatedMs = Number.isFinite(rawUpdatedMs) ? rawUpdatedMs : parseISOMs(item["created_at"]);
      if (!Number.isFinite(updatedMs)) continue;
      const updatedISO = formatISOSeconds(updatedMs);
      const eventTsSec = Math.floor(updatedMs / 1000);

      if (!isInitialDesc) {
        if (updatedMs <= logicalSinceMs) {
          pageHadAnchorItem = true;
          if (!seenPassIds[num]) {
            if (workResume.pass_ids.length < MAX_PASS_IDS) {
              seenPassIds[num] = true;
              workResume.pass_ids.push(num);
            } else if (!workResume.pass_ids_overflow) {
              workResume.pass_ids_overflow = true;
              host.log("warn", "github-source issues pass_ids reached cap (" + MAX_PASS_IDS + ") on " + canonicalRepo);
            }
          }
        } else {
          workResume.has_later = true;
        }
      }
      workResume.max_updated_at = maxISO(workResume.max_updated_at, updatedISO);

      if (isInitialDesc && updatedMs < historyFloorMs) {
        reachedHistoryFloor = true;
        break;
      }
      if (item["pull_request"] != null) {
        continue;
      }

      const state = truncateCodePoints(sanitizeInline(item["state"]).toLowerCase(), 32, "") || "open";
      const stateReason = truncateCodePoints(sanitizeInline(item["state_reason"]).toLowerCase(), 32, "");
      const closed = state === "closed";
      const currentLs = issueLifecycleCode(closed, stateReason);
      const rawTitle = sanitizeInline(item["title"]) || "(无标题)";
      const ghLabels = extractGitHubLabels(item["labels"]);
      const labelSet = extractRawLowerLabelSet(item["labels"]);
      const sortedLabels = sortedLowerLabelKeys(labelSet);
      const isBot = cfg.ignore_bots && isBotAccount(item["user"]);

      const canonicalSnap = JSON.stringify({
        k: "issue",
        s: state,
        r: stateReason,
        ti: rawTitle,
        lb: sortedLabels,
      });
      const snapHash12 = host.crypto.sha256(canonicalSnap).slice(0, 12);
      const itemKey = String(num);
      const prev = committedSt.items[itemKey];

      if (!prev) {
        if (updatedMs < historyFloorMs) continue;
        if (isBot) continue;
        if (cfg.issue_state === "open" && closed) continue;
        if (!passesLabelFilter(labelSet, cfg)) continue;
      } else {
        if (prev.h === snapHash12) {
          updates.push({
            key: itemKey,
            fp: { h: prev.h, ls: currentLs, t: nowTs, c: closed, u: prev.u, k: prev.k },
            message: null,
          });
          continue;
        }

        let prevLs = prev.ls || "";
        if (!prevLs) {
          // v1.0.0 legacy checkpoint compatibility: compare against v1.0.0 hash before inferring lifecycle.
          const legacySnap = JSON.stringify({ k: "issue", s: state, r: stateReason });
          const legacyHash12 = host.crypto.sha256(legacySnap).slice(0, 12);
          if (prev.h === legacyHash12) {
            updates.push({
              key: itemKey,
              fp: { h: snapHash12, ls: currentLs, t: nowTs, c: closed, u: prev.u, k: prev.k },
              message: null,
            });
            continue;
          }
          prevLs = prev.c ? (closed ? "c_legacy" : "c") : "o";
        }

        let shouldNotify = false;
        if (!prev.c && closed) {
          shouldNotify =
            cfg.tracked_close_action === "notify" &&
            !isBot &&
            !hasExcludedLabel(labelSet, cfg.exclude_labels);
        } else if (prev.c && !closed) {
          shouldNotify = !isBot && passesLabelFilter(labelSet, cfg);
        } else if (prev.c && closed && prevLs !== currentLs) {
          shouldNotify =
            cfg.tracked_close_action === "notify" &&
            !isBot &&
            !hasExcludedLabel(labelSet, cfg.exclude_labels);
        } else {
          // Pure metadata change (title / labels) with unchanged lifecycle ls.
          shouldNotify =
            cfg.notify_on_metadata_changes &&
            !isBot &&
            passesLabelFilter(labelSet, cfg) &&
            (!closed || cfg.issue_state === "all");
        }

        if (!shouldNotify) {
          updates.push({
            key: itemKey,
            fp: { h: snapHash12, ls: currentLs, t: nowTs, c: closed, u: prev.u, k: prev.k },
            message: null,
          });
          continue;
        }
      }

      const sameSecSeq = prev && prev.u === eventTsSec ? prev.k + 1 : 0;
      let reasonText = "新 Issue";
      if (prev) {
        const prevLs = prev.ls || (prev.c ? "c" : "o");
        if (!prev.c && closed) {
          reasonText = stateReason ? "已关闭（" + stateReason + "）" : "已关闭";
        } else if (prev.c && !closed) {
          reasonText = "已重新打开";
        } else if (prevLs !== currentLs) {
          reasonText = stateReason ? "关闭原因变更（" + stateReason + "）" : "状态变更";
        } else {
          reasonText = "元数据变更（标题/标签）";
        }
      } else if (closed) {
        reasonText = stateReason ? "已关闭（" + stateReason + "）" : "已关闭";
      }

      const statusLabel = closed && stateReason ? state + "/" + stateReason : state;
      const msgTitle = truncateCodePoints(
        meta.full_name + "#" + num + " [Issue/" + statusLabel + "] " + rawTitle,
        MAX_TITLE_CHARS,
        "…"
      );

      const userObj = item["user"] as Record<string, unknown> | null;
      const author = userObj ? truncateCodePoints(sanitizeInline(userObj["login"]), MAX_AUTHOR_CHARS, "…") : "";
      const fallbackUrl = "https://github.com/" + meta.full_name + "/issues/" + num;
      const originalUrl = validateSafeGitHubHtmlURL(item["html_url"], canonicalRepo, fallbackUrl);
      const content = buildMessageContent({
        displayRepo: meta.full_name,
        itemType: "Issue",
        refLabel: "#" + num,
        statusText: statusLabel,
        reasonText,
        author,
        githubLabels: ghLabels,
        reviewersDisplay: [],
        originalUrl,
        rawBody: typeof item["body"] === "string" ? (item["body"] as string) : "",
        maxContentBytes: cfg.max_content_bytes,
      });

      const externalId =
        "github:" + meta.id + ":issue:" + num + ":e" + epoch + ":u" + eventTsSec + ":k" + sameSecSeq + ":" + snapHash12;

      const isInitialNew = isInitialScan && !prev;
      updates.push({
        key: itemKey,
        fp: { h: snapHash12, ls: currentLs, t: nowTs, c: closed, u: eventTsSec, k: sameSecSeq },
        isInitialNew,
        message: {
          external_id: externalId,
          kind: "github.issue",
          title: msgTitle,
          content,
          content_type: "text/markdown",
          occurred_at: updatedISO,
          original_url: originalUrl,
          metadata: {
            provider: "github",
            repo_id: meta.id,
            repo: meta.full_name,
            stream: "issues",
            number: num,
            state,
            state_reason: stateReason || null,
            author: author || null,
            github_labels: ghLabels,
            baseline_epoch: epoch,
            event_ts: eventTsSec,
            same_sec_seq: sameSecSeq,
          },
        },
      });

      if (isInitialNew) {
        newInitialMatched += 1;
        lastAcceptedMs = updatedMs;
        if (emittedBeforePage + newInitialMatched >= cfg.max_initial_items_per_stream) {
          reachedInitialCap = true;
          break;
        }
      }
    }

    // R6: ALWAYS validate Link: rel="next" on the response BEFORE committing or stopping on initial cap!
    const linkRes = parseNextLink(getHeaderCI(resp.headers, "link"), reqUrl, canonicalRepo, meta.id, {
      stream: "issues",
      expectedSinceISO,
      expectedDirection: reqDir,
    });
    if (linkRes.kind === "invalid") {
      host.log("warn", "github-source rejected invalid issues pagination link on " + canonicalRepo + ": " + linkRes.reason);
      throw new Error("invalid pagination link (issues): " + linkRes.reason);
    }

    workResume.page_count += 1;
    if (pageHadAnchorItem) {
      workResume.anchor_pages += 1;
    }
    pagesThisRun += 1;

    const applyPreSplit = (cp: CheckpointState): void => {
      applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
      const st = cp.repos[canonicalRepo].issues;
      st.baseline_epoch = epoch;
      st.history_floor = historyFloorISO;
      st.scan_anchor = scanAnchorISO;
      const stayResume = cloneResume(pageStartResume) as IssuesResume;
      stayResume.max_updated_at = maxISO(stayResume.max_updated_at, workResume.max_updated_at);
      st.candidate_watermark = stayResume.max_updated_at;
      st.resume = stayResume;
    };

    if (isInitialDesc) {
      if (reachedInitialCap || reachedHistoryFloor || rawItems.length === 0 || linkRes.kind === "none") {
        const nextWatermark = maxISO(
          run.committedCheckpoint.repos[canonicalRepo].issues.watermark,
          workResume.max_updated_at || workResume.logical_since
        );
        const finalHistoryFloor = reachedInitialCap
          ? computeCappedHistoryFloor(historyFloorISO, nextWatermark, lastAcceptedMs)
          : historyFloorISO;
        commitPageUpdates(run, canonicalRepo, "issues", updates, applyPreSplit, (cp) => {
          applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
          const st = cp.repos[canonicalRepo].issues;
          st.baseline_epoch = epoch;
          st.history_floor = finalHistoryFloor;
          st.scan_anchor = scanAnchorISO;
          st.watermark = nextWatermark;
          st.candidate_watermark = null;
          st.resume = null;
        });
        return;
      }

      const nextDescResume = cloneResume(workResume) as IssuesResume;
      nextDescResume.next_url = linkRes.url;
      commitPageUpdates(run, canonicalRepo, "issues", updates, applyPreSplit, (cp) => {
        applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
        const st = cp.repos[canonicalRepo].issues;
        st.baseline_epoch = epoch;
        st.history_floor = historyFloorISO;
        st.scan_anchor = scanAnchorISO;
        st.candidate_watermark = nextDescResume.max_updated_at;
        st.resume = cloneResume(nextDescResume);
      });
      const committedDescResume = run.committedCheckpoint.repos[canonicalRepo].issues.resume;
      workResume =
        committedDescResume && committedDescResume.kind === "issues"
          ? (cloneResume(committedDescResume) as IssuesResume)
          : nextDescResume;
      continue;
    }

    if (linkRes.kind === "valid") {
      const nextResume = cloneResume(workResume) as IssuesResume;
      nextResume.next_url = linkRes.url;
      commitPageUpdates(run, canonicalRepo, "issues", updates, applyPreSplit, (cp) => {
        applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
        const st = cp.repos[canonicalRepo].issues;
        st.baseline_epoch = epoch;
        st.history_floor = historyFloorISO;
        st.scan_anchor = scanAnchorISO;
        st.candidate_watermark = nextResume.max_updated_at;
        st.resume = cloneResume(nextResume);
      });
      workResume = nextResume;
      continue;
    }

    // Reached end of pagination for this asc pass (linkRes.kind === "none")
    const multiPageAnchor = workResume.anchor_pages > 1;
    if (multiPageAnchor) {
      const currentPassIds = sortedUniqueNumbers(workResume.pass_ids);
      const converged =
        workResume.prev_pass_ids !== null && numberArraysEqual(currentPassIds, workResume.prev_pass_ids);

      if (!converged && !workResume.pass_ids_overflow) {
        const verifyResume: IssuesResume = {
          kind: "issues",
          direction: "asc",
          logical_since: workResume.logical_since,
          next_url: buildIssuesPage1URL(canonicalRepo, logicalSinceMs, "asc"),
          page_count: 0,
          anchor_pages: 0,
          pass_ids: [],
          pass_ids_overflow: false,
          prev_pass_ids: currentPassIds,
          has_later: false,
          max_updated_at: null,
        };
        commitPageUpdates(run, canonicalRepo, "issues", updates, applyPreSplit, (cp) => {
          applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
          const st = cp.repos[canonicalRepo].issues;
          st.baseline_epoch = epoch;
          st.history_floor = historyFloorISO;
          st.scan_anchor = scanAnchorISO;
          st.candidate_watermark = workResume.max_updated_at;
          st.resume = cloneResume(verifyResume);
        });
        workResume = verifyResume;
        continue;
      }

      if (workResume.has_later) {
        const nextAnchorISO = formatISOSeconds(logicalSinceMs + 1000);
        const reanchorResume: IssuesResume = {
          kind: "issues",
          direction: "asc",
          logical_since: nextAnchorISO,
          next_url: buildIssuesPage1URL(canonicalRepo, logicalSinceMs + 1000, "asc"),
          page_count: 0,
          anchor_pages: 0,
          pass_ids: [],
          pass_ids_overflow: false,
          prev_pass_ids: null,
          has_later: false,
          max_updated_at: null,
        };
        scanAnchorISO = nextAnchorISO;
        commitPageUpdates(run, canonicalRepo, "issues", updates, applyPreSplit, (cp) => {
          applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
          const st = cp.repos[canonicalRepo].issues;
          st.baseline_epoch = epoch;
          st.history_floor = historyFloorISO;
          st.scan_anchor = nextAnchorISO;
          st.candidate_watermark = workResume.max_updated_at;
          st.resume = cloneResume(reanchorResume);
        });
        workResume = reanchorResume;
        continue;
      }
    }

    // Complete! Advance watermark and clear resume.
    const nextWatermark = maxISO(
      run.committedCheckpoint.repos[canonicalRepo].issues.watermark,
      workResume.max_updated_at || workResume.logical_since
    );
    commitPageUpdates(run, canonicalRepo, "issues", updates, applyPreSplit, (cp) => {
      applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
      const st = cp.repos[canonicalRepo].issues;
      st.baseline_epoch = epoch;
      st.history_floor = historyFloorISO;
      st.scan_anchor = scanAnchorISO;
      st.watermark = nextWatermark;
      st.candidate_watermark = null;
      st.resume = null;
    });
    return;
  }

  if (run.committedCheckpoint.repos[canonicalRepo].issues.resume !== null) {
    run.hasMoreWork = true;
  }
}

// --- Pull Requests Stream Sync ---

function buildPullsPage1URL(canonicalRepo: string): string {
  return (
    API_BASE +
    "/repos/" +
    canonicalRepo +
    "/pulls?state=all&sort=updated&direction=desc&per_page=" +
    PER_PAGE
  );
}

function prLifecycleCode(merged: boolean, closed: boolean, draft: boolean): string {
  if (merged) return "m";
  if (closed) return "c";
  if (draft) return "d";
  return "o";
}

function syncPullsStream(
  run: RunState,
  cfg: PluginConfig,
  canonicalRepo: string,
  meta: GitHubRepoMeta,
  epoch: number
): void {
  const initSt = run.committedCheckpoint.repos[canonicalRepo].pulls;
  const historyFloorISO =
    initSt.history_floor || formatISOSeconds(run.nowMs - cfg.initial_lookback_hours * 3600 * 1000);
  const historyFloorMs = parseISOMs(historyFloorISO);

  let workResume: PullsResume;
  let scanAnchorISO = initSt.scan_anchor;
  if (initSt.resume && initSt.resume.kind === "pulls" && initSt.resume.next_url) {
    workResume = cloneResume(initSt.resume) as PullsResume;
  } else {
    let stopBeforeMs = historyFloorMs;
    if (initSt.watermark) {
      const wmMs = parseISOMs(initSt.watermark);
      if (Number.isFinite(wmMs)) {
        stopBeforeMs = computeIncrementalScanFloorMs(wmMs, historyFloorMs);
      }
    }
    const stopBeforeISO = formatISOSeconds(stopBeforeMs);
    scanAnchorISO = stopBeforeISO;
    workResume = {
      kind: "pulls",
      stop_before: stopBeforeISO,
      candidate_watermark: null,
      next_url: buildPullsPage1URL(canonicalRepo),
      page_count: 0,
      initial_emitted: 0,
    };
  }

  let pagesThisRun = 0;
  while (pagesThisRun < MAX_PAGES_PER_STREAM) {
    if (isBudgetExhausted(run)) {
      run.budgetYielded = true;
      run.hasMoreWork = true;
      return;
    }

    const reqUrl = workResume.next_url as string;
    const pageStartResume = cloneResume(workResume) as PullsResume;
    const resp = doGitHubGet(run, reqUrl);
    const rl = detectRateLimit(resp, Date.now());
    if (rl) {
      run.rateLimited = rl;
      return;
    }
    if (resp.status !== 200) {
      throw new Error("pulls HTTP " + resp.status);
    }

    const rawItems = JSON.parse(resp.body);
    if (!Array.isArray(rawItems)) {
      throw new Error("pulls response is not an array");
    }

    const committedSt = run.committedCheckpoint.repos[canonicalRepo].pulls;
    const isInitialScan = committedSt.watermark === null;
    const emittedBeforePage =
      isInitialScan && typeof workResume.initial_emitted === "number" ? workResume.initial_emitted : 0;
    let newInitialMatched = 0;
    let reachedInitialCap = isInitialScan && emittedBeforePage >= cfg.max_initial_items_per_stream;
    let lastAcceptedMs = NaN;

    const stopBeforeMs = parseISOMs(workResume.stop_before);
    const nowTs = Date.now();
    const updates: PendingItemUpdate[] = [];
    let reachedStopBefore = false;
    let nextCandidateWM = workResume.candidate_watermark;

    for (let i = 0; i < rawItems.length && !reachedInitialCap; i++) {
      const pr = rawItems[i] as Record<string, unknown> | null;
      if (!pr || typeof pr !== "object") continue;
      const num = pr["number"];
      if (typeof num !== "number" || !Number.isInteger(num) || num <= 0) continue;
      const rawUpdatedMs = parseISOMs(pr["updated_at"]);
      const updatedMs = Number.isFinite(rawUpdatedMs) ? rawUpdatedMs : parseISOMs(pr["created_at"]);
      if (!Number.isFinite(updatedMs)) continue;
      const updatedISO = formatISOSeconds(updatedMs);
      const eventTsSec = Math.floor(updatedMs / 1000);

      nextCandidateWM = maxISO(nextCandidateWM, updatedISO);

      if (updatedMs < stopBeforeMs) {
        reachedStopBefore = true;
        break;
      }

      const state = truncateCodePoints(sanitizeInline(pr["state"]).toLowerCase(), 32, "") || "open";
      const draft = Boolean(pr["draft"]);
      const merged = Boolean(pr["merged_at"]);
      const closed = state === "closed" || merged;
      const currentLs = prLifecycleCode(merged, closed, draft);
      const rawTitle = sanitizeInline(pr["title"]) || "(无标题)";
      const ghLabels = extractGitHubLabels(pr["labels"]);
      const labelSet = extractRawLowerLabelSet(pr["labels"]);
      const sortedLabels = sortedLowerLabelKeys(labelSet);
      const revInfo = extractReviewers(pr["requested_reviewers"], pr["requested_teams"]);
      const isBot = cfg.ignore_bots && isBotAccount(pr["user"]);

      const canonicalSnap = JSON.stringify({
        k: "pr",
        s: state,
        d: draft,
        m: merged,
        ti: rawTitle,
        lb: sortedLabels,
        r: revInfo.reviewers,
        t: revInfo.teams,
      });
      const snapHash12 = host.crypto.sha256(canonicalSnap).slice(0, 12);
      const itemKey = String(num);
      const prev = committedSt.items[itemKey];
      let resolvedPrevLs = "";

      if (!prev) {
        if (updatedMs < historyFloorMs) continue;
        if (isBot) continue;
        if (draft && !cfg.include_draft_prs) continue;
        if (cfg.pr_state === "open" && closed) continue;
        if (!passesLabelFilter(labelSet, cfg)) continue;
      } else {
        if (prev.h === snapHash12) {
          updates.push({
            key: itemKey,
            fp: { h: prev.h, ls: currentLs, t: nowTs, c: closed, u: prev.u, k: prev.k },
            message: null,
          });
          continue;
        }

        let prevLs = prev.ls || "";
        if (!prevLs) {
          // v1.0.0 legacy checkpoint compatibility: compare against v1.0.0 hash before inferring lifecycle.
          const legacySnap = JSON.stringify({
            k: "pr",
            s: state,
            d: draft,
            m: merged,
            r: revInfo.reviewers,
            t: revInfo.teams,
          });
          const legacyHash12 = host.crypto.sha256(legacySnap).slice(0, 12);
          if (prev.h === legacyHash12) {
            updates.push({
              key: itemKey,
              fp: { h: snapHash12, ls: currentLs, t: nowTs, c: closed, u: prev.u, k: prev.k },
              message: null,
            });
            continue;
          }
          if (prev.c) {
            prevLs = closed ? currentLs : "c";
          } else {
            const altDraftSnap = JSON.stringify({
              k: "pr",
              s: "open",
              d: !draft,
              m: false,
              r: revInfo.reviewers,
              t: revInfo.teams,
            });
            const altDraftHash12 = host.crypto.sha256(altDraftSnap).slice(0, 12);
            if (!closed && prev.h === altDraftHash12) {
              prevLs = draft ? "o" : "d";
            } else {
              prevLs = closed ? "o" : currentLs;
            }
          }
        }
        resolvedPrevLs = prevLs;

        let shouldNotify = false;
        if (!prev.c && closed) {
          shouldNotify =
            cfg.tracked_close_action === "notify" &&
            !isBot &&
            !hasExcludedLabel(labelSet, cfg.exclude_labels);
        } else if (prev.c && !closed) {
          shouldNotify = (!draft || cfg.include_draft_prs) && !isBot && passesLabelFilter(labelSet, cfg);
        } else if (prevLs === "d" && currentLs === "o") {
          shouldNotify = !isBot && passesLabelFilter(labelSet, cfg);
        } else if (prevLs === "o" && currentLs === "d") {
          shouldNotify = cfg.include_draft_prs && !isBot && passesLabelFilter(labelSet, cfg);
        } else if (prev.c && closed && prevLs !== currentLs) {
          shouldNotify =
            cfg.tracked_close_action === "notify" &&
            !isBot &&
            !hasExcludedLabel(labelSet, cfg.exclude_labels);
        } else {
          // Pure metadata change (title / labels / reviewers) with unchanged lifecycle ls.
          shouldNotify =
            cfg.notify_on_metadata_changes &&
            !isBot &&
            passesLabelFilter(labelSet, cfg) &&
            (!draft || cfg.include_draft_prs) &&
            (!closed || cfg.pr_state === "all");
        }

        if (!shouldNotify) {
          updates.push({
            key: itemKey,
            fp: { h: snapHash12, ls: currentLs, t: nowTs, c: closed, u: prev.u, k: prev.k },
            message: null,
          });
          continue;
        }
      }

      const sameSecSeq = prev && prev.u === eventTsSec ? prev.k + 1 : 0;
      const effectiveStatus = merged ? "merged" : closed ? "closed" : draft ? "draft" : "open";
      let reasonText = draft ? "新草稿 PR" : "新 PR";
      if (prev) {
        if (merged && (!prev.c || resolvedPrevLs !== "m")) {
          reasonText = "已合并";
        } else if (closed && !prev.c) {
          reasonText = "已关闭（未合并）";
        } else if (prev.c && !closed) {
          reasonText = "已重新打开";
        } else if (resolvedPrevLs === "d" && currentLs === "o") {
          reasonText = "草稿转为就绪";
        } else if (resolvedPrevLs === "o" && currentLs === "d") {
          reasonText = "转为草稿";
        } else {
          reasonText = "元数据变更（标题/标签/评审人）";
        }
      } else if (merged) {
        reasonText = "已合并";
      } else if (closed) {
        reasonText = "已关闭（未合并）";
      }

      const msgTitle = truncateCodePoints(
        meta.full_name + "#" + num + " [PR/" + effectiveStatus + "] " + rawTitle,
        MAX_TITLE_CHARS,
        "…"
      );

      const userObj = pr["user"] as Record<string, unknown> | null;
      const author = userObj ? truncateCodePoints(sanitizeInline(userObj["login"]), MAX_AUTHOR_CHARS, "…") : "";
      const fallbackUrl = "https://github.com/" + meta.full_name + "/pull/" + num;
      const originalUrl = validateSafeGitHubHtmlURL(pr["html_url"], canonicalRepo, fallbackUrl);
      const content = buildMessageContent({
        displayRepo: meta.full_name,
        itemType: "Pull Request",
        refLabel: "#" + num,
        statusText: effectiveStatus,
        reasonText,
        author,
        githubLabels: ghLabels,
        reviewersDisplay: revInfo.display,
        originalUrl,
        rawBody: typeof pr["body"] === "string" ? (pr["body"] as string) : "",
        maxContentBytes: cfg.max_content_bytes,
      });

      const externalId =
        "github:" + meta.id + ":pr:" + num + ":e" + epoch + ":u" + eventTsSec + ":k" + sameSecSeq + ":" + snapHash12;

      const isInitialNew = isInitialScan && !prev;
      updates.push({
        key: itemKey,
        fp: { h: snapHash12, ls: currentLs, t: nowTs, c: closed, u: eventTsSec, k: sameSecSeq },
        isInitialNew,
        message: {
          external_id: externalId,
          kind: "github.pull_request",
          title: msgTitle,
          content,
          content_type: "text/markdown",
          occurred_at: updatedISO,
          original_url: originalUrl,
          metadata: {
            provider: "github",
            repo_id: meta.id,
            repo: meta.full_name,
            stream: "pulls",
            number: num,
            state,
            effective_status: effectiveStatus,
            draft,
            merged,
            author: author || null,
            github_labels: ghLabels,
            requested_reviewers: revInfo.display,
            baseline_epoch: epoch,
            event_ts: eventTsSec,
            same_sec_seq: sameSecSeq,
          },
        },
      });

      if (isInitialNew) {
        newInitialMatched += 1;
        lastAcceptedMs = updatedMs;
        if (emittedBeforePage + newInitialMatched >= cfg.max_initial_items_per_stream) {
          reachedInitialCap = true;
          break;
        }
      }
    }

    // R6: ALWAYS validate Link: rel="next" on the response BEFORE committing or stopping on initial cap!
    const linkRes = parseNextLink(getHeaderCI(resp.headers, "link"), reqUrl, canonicalRepo, meta.id, {
      stream: "pulls",
    });
    if (linkRes.kind === "invalid") {
      host.log("warn", "github-source rejected invalid pulls pagination link on " + canonicalRepo + ": " + linkRes.reason);
      throw new Error("invalid pagination link (pulls): " + linkRes.reason);
    }

    pagesThisRun += 1;

    const applyPreSplit = (cp: CheckpointState): void => {
      applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
      const st = cp.repos[canonicalRepo].pulls;
      st.baseline_epoch = epoch;
      st.history_floor = historyFloorISO;
      st.scan_anchor = scanAnchorISO;
      // Preserve current page URL (pageStartResume) so any mid-page failure resumes THIS page!
      const stayResume = cloneResume(pageStartResume) as PullsResume;
      stayResume.candidate_watermark = nextCandidateWM;
      st.candidate_watermark = nextCandidateWM;
      st.resume = stayResume;
    };

    if (reachedStopBefore || reachedInitialCap || linkRes.kind === "none") {
      const nextWatermark = maxISO(
        run.committedCheckpoint.repos[canonicalRepo].pulls.watermark,
        nextCandidateWM || workResume.stop_before
      );
      const finalHistoryFloor = reachedInitialCap
        ? computeCappedHistoryFloor(historyFloorISO, nextWatermark, lastAcceptedMs)
        : historyFloorISO;
      commitPageUpdates(run, canonicalRepo, "pulls", updates, applyPreSplit, (cp) => {
        applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
        const st = cp.repos[canonicalRepo].pulls;
        st.baseline_epoch = epoch;
        st.history_floor = finalHistoryFloor;
        st.scan_anchor = scanAnchorISO;
        st.watermark = nextWatermark;
        st.candidate_watermark = null;
        st.resume = null;
      });
      return;
    }

    const nextResume: PullsResume = {
      kind: "pulls",
      stop_before: workResume.stop_before,
      candidate_watermark: nextCandidateWM,
      next_url: linkRes.url,
      page_count: workResume.page_count + 1,
      initial_emitted: emittedBeforePage,
    };
    commitPageUpdates(run, canonicalRepo, "pulls", updates, applyPreSplit, (cp) => {
      applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
      const st = cp.repos[canonicalRepo].pulls;
      st.baseline_epoch = epoch;
      st.history_floor = historyFloorISO;
      st.scan_anchor = scanAnchorISO;
      st.candidate_watermark = nextCandidateWM;
      st.resume = cloneResume(nextResume);
    });
    const committedPullsResume = run.committedCheckpoint.repos[canonicalRepo].pulls.resume;
    workResume =
      committedPullsResume && committedPullsResume.kind === "pulls"
        ? (cloneResume(committedPullsResume) as PullsResume)
        : nextResume;
  }

  if (run.committedCheckpoint.repos[canonicalRepo].pulls.resume !== null) {
    run.hasMoreWork = true;
  }
}

// --- Releases Stream Sync ---

function buildReleasesPage1URL(canonicalRepo: string): string {
  return API_BASE + "/repos/" + canonicalRepo + "/releases?per_page=" + PER_PAGE;
}

function formatReleaseDisplayLabel(tagName: string, releaseName: string, releaseId: number): string {
  if (!releaseName || releaseName === tagName) {
    return tagName || "Release #" + releaseId;
  }
  if (!tagName) {
    return releaseName;
  }
  return tagName + " — " + releaseName;
}

function syncReleasesStream(
  run: RunState,
  cfg: PluginConfig,
  canonicalRepo: string,
  meta: GitHubRepoMeta,
  epoch: number
): void {
  const initSt = run.committedCheckpoint.repos[canonicalRepo].releases;
  const historyFloorISO =
    initSt.history_floor || formatISOSeconds(run.nowMs - cfg.initial_lookback_hours * 3600 * 1000);
  const historyFloorMs = parseISOMs(historyFloorISO);

  let workResume: ReleasesResume;
  let scanAnchorISO = initSt.scan_anchor;
  if (initSt.resume && initSt.resume.kind === "releases" && initSt.resume.next_url) {
    workResume = cloneResume(initSt.resume) as ReleasesResume;
  } else {
    let stopBeforeMs = historyFloorMs;
    if (initSt.watermark) {
      const wmMs = parseISOMs(initSt.watermark);
      if (Number.isFinite(wmMs)) {
        stopBeforeMs = computeIncrementalScanFloorMs(wmMs, historyFloorMs);
      }
    }
    const stopBeforeISO = formatISOSeconds(stopBeforeMs);
    scanAnchorISO = stopBeforeISO;
    workResume = {
      kind: "releases",
      stop_before: stopBeforeISO,
      candidate_watermark: null,
      next_url: buildReleasesPage1URL(canonicalRepo),
      page_count: 0,
      initial_emitted: 0,
    };
  }

  let pagesThisRun = 0;
  while (pagesThisRun < MAX_PAGES_PER_STREAM) {
    if (isBudgetExhausted(run)) {
      run.budgetYielded = true;
      run.hasMoreWork = true;
      return;
    }

    const reqUrl = workResume.next_url as string;
    const pageStartResume = cloneResume(workResume) as ReleasesResume;
    const resp = doGitHubGet(run, reqUrl);
    const rl = detectRateLimit(resp, Date.now());
    if (rl) {
      run.rateLimited = rl;
      return;
    }
    if (resp.status !== 200) {
      throw new Error("releases HTTP " + resp.status);
    }

    const rawItems = JSON.parse(resp.body);
    if (!Array.isArray(rawItems)) {
      throw new Error("releases response is not an array");
    }

    const committedSt = run.committedCheckpoint.repos[canonicalRepo].releases;
    const isInitialScan = committedSt.watermark === null;
    const emittedBeforePage =
      isInitialScan && typeof workResume.initial_emitted === "number" ? workResume.initial_emitted : 0;
    let newInitialMatched = 0;
    let reachedInitialCap = isInitialScan && emittedBeforePage >= cfg.max_initial_items_per_stream;
    let lastAcceptedMs = NaN;

    const stopBeforeMs = parseISOMs(workResume.stop_before);
    const nowTs = Date.now();
    const updates: PendingItemUpdate[] = [];
    let nextCandidateWM = workResume.candidate_watermark;

    let validCount = 0;
    let allValidOlderThanStopBefore = true;

    for (let i = 0; i < rawItems.length && !reachedInitialCap; i++) {
      const rel = rawItems[i] as Record<string, unknown> | null;
      if (!rel || typeof rel !== "object") continue;

      const relId = rel["id"];
      if (typeof relId !== "number" || !Number.isInteger(relId) || relId <= 0) continue;

      if (rel["draft"] === true) continue;
      const isPrerelease = rel["prerelease"] === true;
      if (!cfg.include_prereleases && isPrerelease) continue;

      const effectiveRaw =
        typeof rel["published_at"] === "string" && (rel["published_at"] as string).trim() !== ""
          ? rel["published_at"]
          : rel["created_at"];
      const effectiveMs = parseISOMs(effectiveRaw);
      if (!Number.isFinite(effectiveMs)) continue;
      const effectiveISO = formatISOSeconds(effectiveMs);
      const eventTsSec = Math.floor(effectiveMs / 1000);

      const itemKey = String(relId);
      const prev = committedSt.items[itemKey];

      validCount += 1;
      if (effectiveMs < stopBeforeMs) {
        if (!prev) {
          continue;
        }
      } else {
        allValidOlderThanStopBefore = false;
        nextCandidateWM = maxISO(nextCandidateWM, effectiveISO);
      }

      const tagName = truncateCodePoints(sanitizeInline(rel["tag_name"]), MAX_TAG_CHARS, "…");
      const releaseName = truncateCodePoints(sanitizeInline(rel["name"]), MAX_RELEASE_NAME_CHARS, "…");
      const canonicalSnap = JSON.stringify({
        k: "release",
        p: isPrerelease,
        t: tagName,
      });
      const snapHash12 = host.crypto.sha256(canonicalSnap).slice(0, 12);
      const closed = !isPrerelease;
      const currentLs = isPrerelease ? "p" : "s";
      const isBot = cfg.ignore_bots && isBotAccount(rel["author"]);

      if (!prev) {
        if (effectiveMs < historyFloorMs) continue;
        if (isBot) continue;
      } else {
        if (prev.h === snapHash12) {
          updates.push({
            key: itemKey,
            fp: { h: prev.h, ls: currentLs, t: nowTs, c: closed, u: prev.u, k: prev.k },
            message: null,
          });
          continue;
        }
        if (isBot) {
          updates.push({
            key: itemKey,
            fp: { h: snapHash12, ls: currentLs, t: nowTs, c: closed, u: prev.u, k: prev.k },
            message: null,
          });
          continue;
        }
      }

      const sameSecSeq = prev && prev.u === eventTsSec ? prev.k + 1 : 0;
      const statusText = isPrerelease ? "prerelease" : "stable";
      let reasonText = isPrerelease ? "新预发布版本" : "新正式发布";
      if (prev) {
        if (!isPrerelease && !prev.c) {
          reasonText = "预发布转为正式版";
        } else {
          reasonText = "发布状态或标签变更";
        }
      }

      const displayLabel = formatReleaseDisplayLabel(tagName, releaseName, relId);
      const msgTitle = truncateCodePoints(
        meta.full_name + " [Release/" + statusText + "] " + displayLabel,
        MAX_TITLE_CHARS,
        "…"
      );

      const authorObj = rel["author"] as Record<string, unknown> | null;
      const author = authorObj ? truncateCodePoints(sanitizeInline(authorObj["login"]), MAX_AUTHOR_CHARS, "…") : "";
      const fallbackUrl = tagName
        ? "https://github.com/" + meta.full_name + "/releases/tag/" + encodeURIComponent(tagName)
        : "https://github.com/" + meta.full_name + "/releases";
      const originalUrl = validateSafeGitHubHtmlURL(rel["html_url"], canonicalRepo, fallbackUrl);
      const content = buildMessageContent({
        displayRepo: meta.full_name,
        itemType: "Release",
        refLabel: tagName || "#" + relId,
        statusText,
        reasonText,
        author,
        githubLabels: [],
        reviewersDisplay: [],
        originalUrl,
        rawBody: typeof rel["body"] === "string" ? (rel["body"] as string) : "",
        maxContentBytes: cfg.max_content_bytes,
      });

      const externalId =
        "github:" + meta.id + ":release:" + relId + ":e" + epoch + ":u" + eventTsSec + ":k" + sameSecSeq + ":" + snapHash12;

      const isInitialNew = isInitialScan && !prev;
      updates.push({
        key: itemKey,
        fp: { h: snapHash12, ls: currentLs, t: nowTs, c: closed, u: eventTsSec, k: sameSecSeq },
        isInitialNew,
        message: {
          external_id: externalId,
          kind: "github.release",
          title: msgTitle,
          content,
          content_type: "text/markdown",
          occurred_at: effectiveISO,
          original_url: originalUrl,
          metadata: {
            provider: "github",
            repo_id: meta.id,
            repo: meta.full_name,
            stream: "releases",
            release_id: relId,
            tag_name: tagName || null,
            name: releaseName || null,
            prerelease: isPrerelease,
            author: author || null,
            baseline_epoch: epoch,
            event_ts: eventTsSec,
            same_sec_seq: sameSecSeq,
          },
        },
      });

      if (isInitialNew) {
        newInitialMatched += 1;
        lastAcceptedMs = effectiveMs;
        if (emittedBeforePage + newInitialMatched >= cfg.max_initial_items_per_stream) {
          reachedInitialCap = true;
          break;
        }
      }
    }

    const wholePageOlder = validCount > 0 && allValidOlderThanStopBefore;
    const emptyRawPage = rawItems.length === 0;
    // R6: ALWAYS validate Link: rel="next" on the response BEFORE committing or stopping on initial cap!
    const linkRes = parseNextLink(getHeaderCI(resp.headers, "link"), reqUrl, canonicalRepo, meta.id, {
      stream: "releases",
    });
    if (linkRes.kind === "invalid") {
      host.log("warn", "github-source rejected invalid releases pagination link on " + canonicalRepo + ": " + linkRes.reason);
      throw new Error("invalid pagination link (releases): " + linkRes.reason);
    }

    pagesThisRun += 1;

    const applyPreSplit = (cp: CheckpointState): void => {
      applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
      const st = cp.repos[canonicalRepo].releases;
      st.baseline_epoch = epoch;
      st.history_floor = historyFloorISO;
      st.scan_anchor = scanAnchorISO;
      const stayResume = cloneResume(pageStartResume) as ReleasesResume;
      stayResume.candidate_watermark = nextCandidateWM;
      st.candidate_watermark = nextCandidateWM;
      st.resume = stayResume;
    };

    if (wholePageOlder || emptyRawPage || reachedInitialCap || linkRes.kind === "none") {
      const nextWatermark = maxISO(
        run.committedCheckpoint.repos[canonicalRepo].releases.watermark,
        nextCandidateWM || workResume.stop_before
      );
      const finalHistoryFloor = reachedInitialCap
        ? computeCappedHistoryFloor(historyFloorISO, nextWatermark, lastAcceptedMs)
        : historyFloorISO;
      commitPageUpdates(run, canonicalRepo, "releases", updates, applyPreSplit, (cp) => {
        applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
        const st = cp.repos[canonicalRepo].releases;
        st.baseline_epoch = epoch;
        st.history_floor = finalHistoryFloor;
        st.scan_anchor = scanAnchorISO;
        st.watermark = nextWatermark;
        st.candidate_watermark = null;
        st.resume = null;
      });
      return;
    }

    const nextResume: ReleasesResume = {
      kind: "releases",
      stop_before: workResume.stop_before,
      candidate_watermark: nextCandidateWM,
      next_url: linkRes.url,
      page_count: workResume.page_count + 1,
      initial_emitted: emittedBeforePage,
    };
    commitPageUpdates(run, canonicalRepo, "releases", updates, applyPreSplit, (cp) => {
      applyRepoMetaToCandidate(cp, canonicalRepo, meta, epoch);
      const st = cp.repos[canonicalRepo].releases;
      st.baseline_epoch = epoch;
      st.history_floor = historyFloorISO;
      st.scan_anchor = scanAnchorISO;
      st.candidate_watermark = nextCandidateWM;
      st.resume = cloneResume(nextResume);
    });
    const committedRelResume = run.committedCheckpoint.repos[canonicalRepo].releases.resume;
    workResume =
      committedRelResume && committedRelResume.kind === "releases"
        ? (cloneResume(committedRelResume) as ReleasesResume)
        : nextResume;
  }

  if (run.committedCheckpoint.repos[canonicalRepo].releases.resume !== null) {
    run.hasMoreWork = true;
  }
}

// --- Exported Hooks ---

export async function testConnection(_ctx?: Record<string, unknown>): Promise<Record<string, unknown>> {
  const cfg = loadConfig();
  const checkCount = cfg.repos.length < TEST_CONN_MAX_REPOS ? cfg.repos.length : TEST_CONN_MAX_REPOS;
  const verified: string[] = [];
  const failed: string[] = [];
  let authMode = "unknown";
  let rateLimitRemaining = "";
  let rateLimitLimit = "";
  let lastError: unknown = null;

  for (let i = 0; i < checkCount; i++) {
    const repo = cfg.repos[i];
    const url = API_BASE + "/repos/" + repo;
    try {
      const resp = host.http.request({
        url,
        method: "GET",
        headers: defaultHeaders(),
      }) as HttpResponse;

      const limitHdr = getHeaderCI(resp.headers, "x-ratelimit-limit").trim();
      const remHdr = getHeaderCI(resp.headers, "x-ratelimit-remaining").trim();
      if (limitHdr) {
        rateLimitLimit = limitHdr;
        const limitNum = Number(limitHdr);
        if (Number.isFinite(limitNum) && limitNum > 0) {
          authMode = limitNum > 100 ? "pat" : "anonymous";
        }
      }
      if (remHdr) {
        rateLimitRemaining = remHdr;
      }

      if (resp.status === 401) {
        throw new Error("GitHub 认证失败（HTTP 401），请检查 PAT 是否有效");
      }
      if (resp.status === 429 || (resp.status === 403 && remHdr === "0")) {
        throw new Error("GitHub API 触发限流（HTTP " + resp.status + "）");
      }
      const meta = parseRepoMeta(resp, repo);
      verified.push(meta.full_name);
    } catch (err) {
      lastError = err;
      const msg = String(err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err);
      failed.push(repo + ": " + msg);
    }
  }

  const modeLabel = authMode === "pat" ? "PAT 鉴权" : authMode === "anonymous" ? "匿名公开模式" : "未知";
  const quotaLabel =
    rateLimitRemaining !== ""
      ? rateLimitLimit !== ""
        ? rateLimitRemaining + "/" + rateLimitLimit
        : rateLimitRemaining
      : "未知";

  host.log(
    "info",
    "github-source testConnection verified=" +
      verified.length +
      "/" +
      checkCount +
      " auth_mode=" +
      authMode +
      " remaining=" +
      quotaLabel
  );

  if (verified.length === 0) {
    if (checkCount === 1 && lastError) {
      throw lastError;
    }
    throw new Error("全部测试仓库核验失败：" + failed.join("; "));
  }

  const summary =
    "已核验 " +
    verified.length +
    "/" +
    checkCount +
    " 个公开仓（共配置 " +
    cfg.repos.length +
    " 个）· 鉴权模式: " +
    modeLabel +
    " · 剩余限流配额: " +
    quotaLabel +
    (failed.length > 0 ? " · 异常: " + failed.join("; ") : "");

  return {
    ok: failed.length === 0,
    status: 200,
    verified_count: verified.length,
    checked_count: checkCount,
    total_configured: cfg.repos.length,
    auth_mode: authMode,
    rate_limit_remaining: rateLimitRemaining || null,
    rate_limit_limit: rateLimitLimit || null,
    failed_repos: failed,
    message: summary,
  };
}

export async function sync(ctx?: SyncContext): Promise<Record<string, unknown>> {
  const cfg = loadConfig();
  const startMs = Date.now();
  const initialRev = ctx && typeof ctx.revision === "number" && ctx.revision >= 0 ? Math.floor(ctx.revision) : 0;
  const trigger = ctx && typeof ctx.trigger === "string" ? ctx.trigger : "scheduled";

  const initialCP = loadCheckpoint(ctx ? ctx.checkpoint : null, cfg.repos);
  const run: RunState = {
    startMs,
    nowMs: startMs,
    requestCount: 0,
    requestBudget: MAX_REQUESTS_AUTHED,
    authMode: "unknown",
    currentRev: initialRev,
    totalCommitted: 0,
    totalDeduplicated: 0,
    commitAborted: false,
    rateLimited: null,
    budgetYielded: false,
    hasMoreWork: false,
    diagErrors: [],
    committedCheckpoint: initialCP,
    pendingBackoffs: {},
  };

  const repoCount = cfg.repos.length;
  const repoIndexMap: Record<string, number> = {};
  for (let i = 0; i < repoCount; i++) {
    repoIndexMap[cfg.repos[i]] = i;
  }
  const startIdx = initialCP.next_repo_index % repoCount;
  const resumingSweep = initialCP.sweep_pending.length > 0;
  const sweepQueue: string[] = [];
  let sweepDoneStreams: Record<string, StreamName[]> = {};
  if (resumingSweep) {
    for (let i = 0; i < initialCP.sweep_pending.length; i++) {
      sweepQueue.push(initialCP.sweep_pending[i]);
    }
    sweepDoneStreams = cloneSweepDoneStreams(initialCP.sweep_done_streams);
  } else {
    for (let offset = 0; offset < repoCount; offset++) {
      sweepQueue.push(cfg.repos[(startIdx + offset) % repoCount]);
    }
  }
  let sweepHadHealthy = resumingSweep ? !initialCP.sweep_failed_all : false;

  const markStreamDoneInSweep = (repoKey: string, streamName: StreamName): void => {
    const arr = sweepDoneStreams[repoKey] || [];
    for (let i = 0; i < arr.length; i++) {
      if (arr[i] === streamName) return;
    }
    arr.push(streamName);
    sweepDoneStreams[repoKey] = arr;
  };

  let healthyReposThisRun = 0;
  let failedReposThisRun = 0;
  let skippedBackoffRepos = 0;
  let lastFatalErr: unknown = null;

  while (sweepQueue.length > 0) {
    if (isBudgetExhausted(run)) {
      run.budgetYielded = true;
      run.hasMoreWork = true;
      break;
    }

    const canonicalRepo = sweepQueue[0];
    const committedRepoState = run.committedCheckpoint.repos[canonicalRepo];
    if (repoCount > 1 && trigger !== "manual" && committedRepoState.backoff_until > Date.now()) {
      skippedBackoffRepos += 1;
      delete sweepDoneStreams[canonicalRepo];
      sweepQueue.shift();
      continue;
    }

    // Step 1: Full public-repo metadata preflight (NEVER send If-None-Match)
    let meta: GitHubRepoMeta;
    try {
      const metaResp = doGitHubGet(run, API_BASE + "/repos/" + canonicalRepo);
      const rl = detectRateLimit(metaResp, Date.now());
      if (rl) {
        run.rateLimited = rl;
        break;
      }
      if (metaResp.status === 401) {
        // Single-repo 401: record failure & backoff, do NOT short-circuit remaining healthy repos!
        const authErr = new Error("GitHub 认证失败（HTTP 401），请检查或更新 PAT");
        failedReposThisRun += 1;
        lastFatalErr = authErr;
        const nextFails = committedRepoState.consecutive_failures + 1;
        const backoffMs = Math.min(30 * 60 * 1000, 30 * 1000 * Math.pow(2, Math.min(5, nextFails - 1)));
        run.pendingBackoffs[canonicalRepo] = {
          consecutive_failures: nextFails,
          backoff_until: Date.now() + backoffMs,
        };
        run.diagErrors.push(canonicalRepo + ": HTTP 401");
        host.log("warn", "github-source auth failed (401) on " + canonicalRepo);
        delete sweepDoneStreams[canonicalRepo];
        sweepQueue.shift();
        continue;
      }
      meta = parseRepoMeta(metaResp, canonicalRepo);
    } catch (err) {
      if (run.commitAborted || isCASConflictError(err) || isRunExpiredError(err)) {
        throw err;
      }
      const errMsg = String(err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err);
      failedReposThisRun += 1;
      lastFatalErr = err;
      const nextFails = committedRepoState.consecutive_failures + 1;
      const backoffMs = Math.min(30 * 60 * 1000, 30 * 1000 * Math.pow(2, Math.min(5, nextFails - 1)));
      run.pendingBackoffs[canonicalRepo] = {
        consecutive_failures: nextFails,
        backoff_until: Date.now() + backoffMs,
      };
      run.diagErrors.push(canonicalRepo + ": " + errMsg);
      host.log("warn", "github-source skipping repo " + canonicalRepo + " after preflight failure: " + errMsg);
      delete sweepDoneStreams[canonicalRepo];
      sweepQueue.shift();
      continue;
    }

    // Handle repo identity (repo_id) reset atomically on a candidate checkpoint
    let effectiveEpoch = committedRepoState.baseline_epoch >= 1 ? committedRepoState.baseline_epoch : 1;
    if (committedRepoState.repo_id !== null && committedRepoState.repo_id !== meta.id) {
      host.log(
        "warn",
        "github-source repo_id changed for " +
          canonicalRepo +
          " (" +
          committedRepoState.repo_id +
          " -> " +
          meta.id +
          "); resetting stream baselines"
      );
      effectiveEpoch = 1;
      delete sweepDoneStreams[canonicalRepo];
      const resetCand = cloneCheckpoint(run.committedCheckpoint);
      delete resetCand.sweep_done_streams[canonicalRepo];
      const resetRS = resetCand.repos[canonicalRepo];
      resetRS.repo_id = meta.id;
      resetRS.full_name = meta.full_name;
      resetRS.baseline_epoch = 1;
      resetRS.consecutive_failures = 0;
      resetRS.backoff_until = 0;
      resetRS.issues = emptyStreamState(1);
      resetRS.pulls = emptyStreamState(1);
      resetRS.releases = emptyStreamState(1);
      commitBatchSegment(run, [], resetCand);
    }

    // Step 2: Run remaining enabled streams sequentially with stream-level error isolation.
    // Skip streams already completed for this repo in the current logical sweep, and prioritize
    // unfinished streams with an active resume followed by remaining trailing streams.
    // (commitBatch persistence failures ALWAYS abort immediately via run.commitAborted!)
    const enabledStreams = getEnabledStreams(cfg);
    const priorDoneList = sweepDoneStreams[canonicalRepo] || [];
    const doneSet: Record<string, boolean> = {};
    for (let i = 0; i < priorDoneList.length; i++) {
      doneSet[priorDoneList[i]] = true;
    }
    const latestRepoState = run.committedCheckpoint.repos[canonicalRepo];
    const remainingWithResume: StreamName[] = [];
    const remainingFresh: StreamName[] = [];
    for (let i = 0; i < enabledStreams.length; i++) {
      const sn = enabledStreams[i];
      if (doneSet[sn]) continue;
      if (latestRepoState[sn].resume !== null) {
        remainingWithResume.push(sn);
      } else {
        remainingFresh.push(sn);
      }
    }
    const streamsToRun: StreamName[] = remainingWithResume.concat(remainingFresh);

    let streamSuccesses = 0;
    let streamFailures = 0;
    let lastStreamErr: unknown = null;

    for (let s = 0; s < streamsToRun.length; s++) {
      const streamName = streamsToRun[s];
      try {
        if (streamName === "issues") {
          syncIssuesStream(run, cfg, canonicalRepo, meta, effectiveEpoch);
        } else if (streamName === "pulls") {
          syncPullsStream(run, cfg, canonicalRepo, meta, effectiveEpoch);
        } else {
          syncReleasesStream(run, cfg, canonicalRepo, meta, effectiveEpoch);
        }
        if (run.rateLimited || run.budgetYielded) {
          break;
        }
        streamSuccesses += 1;
        if (run.committedCheckpoint.repos[canonicalRepo][streamName].resume === null) {
          markStreamDoneInSweep(canonicalRepo, streamName);
        }
      } catch (err) {
        if (run.commitAborted || isCASConflictError(err) || isRunExpiredError(err)) {
          throw err;
        }
        const errMsg = String(err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err);
        streamFailures += 1;
        lastStreamErr = err;
        run.diagErrors.push(canonicalRepo + "/" + streamName + ": " + errMsg);
        host.log("warn", "github-source stream error on " + canonicalRepo + "/" + streamName + ": " + errMsg);
      }
    }

    if (run.rateLimited || run.budgetYielded) {
      if (streamSuccesses > 0 || priorDoneList.length > 0) {
        sweepHadHealthy = true;
      }
      // Rotate this unfinished repo to the back of sweepQueue while keeping sweepDoneStreams[canonicalRepo]
      // so tail repos get a fair turn AND resumed rounds skip already-finished streams (no trailing-stream starvation!).
      sweepQueue.shift();
      sweepQueue.push(canonicalRepo);
      break;
    }

    if (enabledStreams.length === 0 || streamSuccesses > 0 || priorDoneList.length > 0) {
      healthyReposThisRun += 1;
      sweepHadHealthy = true;
    } else if (streamFailures > 0) {
      failedReposThisRun += 1;
      lastFatalErr = lastStreamErr;
      const nextFails = run.committedCheckpoint.repos[canonicalRepo].consecutive_failures + 1;
      const backoffMs = Math.min(30 * 60 * 1000, 30 * 1000 * Math.pow(2, Math.min(5, nextFails - 1)));
      run.pendingBackoffs[canonicalRepo] = {
        consecutive_failures: nextFails,
        backoff_until: Date.now() + backoffMs,
      };
    }

    delete sweepDoneStreams[canonicalRepo];
    sweepQueue.shift();
  }

  const nextRepoIndex =
    sweepQueue.length > 0 && typeof repoIndexMap[sweepQueue[0]] === "number"
      ? repoIndexMap[sweepQueue[0]]
      : 0;

  const persistControlCheckpoint = (finalQueue: string[], finalFailedAll: boolean): void => {
    const ctrlCand = cloneCheckpoint(run.committedCheckpoint);
    ctrlCand.next_repo_index = nextRepoIndex % repoCount;
    ctrlCand.sweep_pending = finalQueue.slice();
    ctrlCand.sweep_remaining = finalQueue.length;
    ctrlCand.sweep_failed_all = finalFailedAll;
    const prunedDone: Record<string, StreamName[]> = {};
    if (finalQueue.length > 0) {
      for (let i = 0; i < finalQueue.length; i++) {
        const rk = finalQueue[i];
        if (sweepDoneStreams[rk] && sweepDoneStreams[rk].length > 0) {
          prunedDone[rk] = sweepDoneStreams[rk].slice();
        }
      }
    }
    ctrlCand.sweep_done_streams = prunedDone;
    const prevPendingJSON = JSON.stringify(run.committedCheckpoint.sweep_pending);
    const nextPendingJSON = JSON.stringify(ctrlCand.sweep_pending);
    const prevDoneJSON = JSON.stringify(run.committedCheckpoint.sweep_done_streams);
    const nextDoneJSON = JSON.stringify(ctrlCand.sweep_done_streams);
    const needsControlCommit =
      Object.keys(run.pendingBackoffs).length > 0 ||
      ctrlCand.next_repo_index !== run.committedCheckpoint.next_repo_index ||
      ctrlCand.sweep_remaining !== run.committedCheckpoint.sweep_remaining ||
      ctrlCand.sweep_failed_all !== run.committedCheckpoint.sweep_failed_all ||
      prevPendingJSON !== nextPendingJSON ||
      prevDoneJSON !== nextDoneJSON;
    if (needsControlCommit) {
      commitBatchSegment(run, [], ctrlCand);
    }
  };

  // Case 1: Rate limited — commit remaining control state and return normally with retry_after_ms.
  if (run.rateLimited) {
    persistControlCheckpoint(sweepQueue, !sweepHadHealthy);
    host.log(
      "warn",
      "github-source rate limited (" +
        run.rateLimited.reason +
        ", HTTP " +
        run.rateLimited.status +
        "): retry_after_ms=" +
        run.rateLimited.retryAfterMs +
        " committed=" +
        run.totalCommitted
    );
    const rlOut: Record<string, unknown> = {
      committed: run.totalCommitted,
      deduplicated: run.totalDeduplicated,
      revision: run.currentRev,
      retry_after_ms: run.rateLimited.retryAfterMs,
      rate_limited: true,
    };
    if (run.diagErrors.length > 0) {
      rlOut["errors"] = run.diagErrors;
    }
    return rlOut;
  }

  // Case 2: Entire logical sweep completed AND every configured repo failed (or all remained in backoff) -> persist control state then throw!
  if (sweepQueue.length === 0 && !sweepHadHealthy && (failedReposThisRun > 0 || (healthyReposThisRun === 0 && skippedBackoffRepos > 0))) {
    persistControlCheckpoint([], false);
    if (failedReposThisRun === 1 && repoCount === 1 && lastFatalErr) {
      throw lastFatalErr;
    }
    if (lastFatalErr && run.diagErrors.length === 1) {
      throw lastFatalErr;
    }
    if (failedReposThisRun === 0 && skippedBackoffRepos > 0) {
      throw new Error("github-source 全部配置仓库处于失败退避中，等待重试");
    }
    throw new Error("github-source 全部配置仓库同步失败：" + run.diagErrors.join("; "));
  }

  // Case 3: Partial or full sweep succeeded (or yielded with unattempted/unfinished repos remaining).
  const finalRemaining = sweepQueue.length;
  const finalFailedAll = finalRemaining > 0 ? !sweepHadHealthy : false;
  persistControlCheckpoint(sweepQueue, finalFailedAll);

  const hasPendingWork =
    finalRemaining > 0 ||
    run.budgetYielded ||
    run.hasMoreWork ||
    anyStreamHasActiveResume(run.committedCheckpoint, cfg);
  const nextDelayMs = hasPendingWork
    ? SHORT_RESUME_DELAY_MS
    : cfg.poll_interval_seconds * 1000;

  if (run.budgetYielded) {
    host.log(
      "info",
      "github-source budget yield: requests=" +
        run.requestCount +
        "/" +
        run.requestBudget +
        " next_repo_index=" +
        (nextRepoIndex % repoCount) +
        " sweep_remaining=" +
        finalRemaining +
        " next_delay_ms=" +
        nextDelayMs
    );
  } else {
    host.log(
      "info",
      "github-source sync complete: repos_ok=" +
        healthyReposThisRun +
        " repos_failed=" +
        failedReposThisRun +
        " repos_backoff=" +
        skippedBackoffRepos +
        " sweep_remaining=" +
        finalRemaining +
        " committed=" +
        run.totalCommitted +
        " deduplicated=" +
        run.totalDeduplicated +
        " rev=" +
        run.currentRev
    );
  }

  const out: Record<string, unknown> = {
    committed: run.totalCommitted,
    deduplicated: run.totalDeduplicated,
    revision: run.currentRev,
    next_delay_ms: nextDelayMs,
  };
  if (run.diagErrors.length > 0) {
    out["errors"] = run.diagErrors;
  }
  return out;
}
