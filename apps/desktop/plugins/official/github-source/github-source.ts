/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.github-source",
  "name": "GitHub 公开仓库来源",
  "version": "1.0.0",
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
        "type": "array",
        "title": "公开仓库列表（owner/repo）",
        "description": "每行填写一个公开 GitHub 仓库（格式：owner/repo，最多 20 个，严格仅限公开仓）",
        "minItems": 1,
        "maxItems": 20,
        "items": { "type": "string" }
      },
      "include_issues": {
        "type": "boolean",
        "title": "同步 Issues",
        "description": "同步公开仓库 Issue 的新增、关闭、重开与关闭原因变更（排除评论噪音）",
        "default": true
      },
      "include_pull_requests": {
        "type": "boolean",
        "title": "同步 Pull Requests",
        "description": "同步公开仓库 PR 的新增、合并、关闭、重开、草稿切换与评审人请求变更",
        "default": true
      },
      "include_releases": {
        "type": "boolean",
        "title": "同步 Releases",
        "description": "同步公开仓库 GitHub Release 新发布与预发布转正式状态变更（不含裸 Git Tags）",
        "default": true
      },
      "include_prereleases": {
        "type": "boolean",
        "title": "包含预发布版本（Prerelease）",
        "description": "开启后同步标记为 prerelease 的 Release；草稿（draft）始终过滤",
        "default": false
      },
      "poll_interval_seconds": {
        "type": "integer",
        "title": "轮询间隔（秒）",
        "description": "正常同步完成后的轮询间隔（60–86400 秒，默认 300 秒）",
        "default": 300,
        "minimum": 60,
        "maximum": 86400
      },
      "initial_lookback_hours": {
        "type": "integer",
        "title": "首次同步回看窗口（小时）",
        "description": "首次同步某仓库流时回看的历史窗口（1–168 小时，默认 24 小时）",
        "default": 24,
        "minimum": 1,
        "maximum": 168
      },
      "max_content_bytes": {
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
  include_pull_requests: boolean;
  include_releases: boolean;
  include_prereleases: boolean;
  poll_interval_seconds: number;
  initial_lookback_hours: number;
  max_content_bytes: number;
}

interface ItemFingerprint {
  s: number;
  h: string;
  t: number;
  c: boolean;
}

interface IssuesResume {
  kind: "issues";
  logical_since: string;
  next_url: string | null;
  page_count: number;
  anchor_pages: number;
  pass_ids: number[];
  prev_pass_ids: number[] | null;
  has_later: boolean;
  max_updated_at: string | null;
}

interface PullsResume {
  kind: "pulls";
  stop_before: string;
  candidate_watermark: string | null;
  next_url: string | null;
  page_count: number;
}

interface ReleasesResume {
  kind: "releases";
  stop_before: string;
  candidate_watermark: string | null;
  next_url: string | null;
  page_count: number;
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

interface RunState {
  startMs: number;
  nowMs: number;
  requestCount: number;
  requestBudget: number;
  authMode: string;
  currentRev: number;
  totalCommitted: number;
  totalDeduplicated: number;
  checkpointDirty: boolean;
  rateLimited: RateLimitSignal | null;
  budgetYielded: boolean;
  hasMoreWork: boolean;
  diagErrors: string[];
  checkpoint: CheckpointState;
}

const API_BASE = "https://api.github.com";
const USER_AGENT = "PostPerch-GitHub-Source/1.0.0";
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
const MAX_BATCH_BYTES = 1572864; // 1.5 MiB
const MAX_PASS_IDS = 2000;
const MAX_ITEMS_PER_STREAM = 300;
const MAX_ITEMS_TOTAL = 3000;
const MAX_TITLE_CHARS = 240;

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
      total += 3; // replacement U+FFFD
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
    include_pull_requests: readBoolConfig("include_pull_requests", true),
    include_releases: readBoolConfig("include_releases", true),
    include_prereleases: readBoolConfig("include_prereleases", false),
    poll_interval_seconds: readIntConfig("poll_interval_seconds", 300, 60, 86400),
    initial_lookback_hours: readIntConfig("initial_lookback_hours", 24, 1, 168),
    max_content_bytes: readIntConfig("max_content_bytes", 16384, 1024, 65536),
  };
}

// --- Checkpoint State Management ---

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

function normalizeItemsMap(raw: unknown): Record<string, ItemFingerprint> {
  const out: Record<string, ItemFingerprint> = {};
  if (!raw || typeof raw !== "object") return out;
  const obj = raw as Record<string, unknown>;
  const keys = Object.keys(obj);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    const entry = obj[k] as Record<string, unknown> | null;
    if (!entry || typeof entry !== "object") continue;
    const s = typeof entry["s"] === "number" && Number.isFinite(entry["s"]) && entry["s"] >= 1 ? Math.floor(entry["s"] as number) : 1;
    const h = typeof entry["h"] === "string" ? (entry["h"] as string) : "";
    const t = typeof entry["t"] === "number" && Number.isFinite(entry["t"]) ? Math.floor(entry["t"] as number) : 0;
    const c = Boolean(entry["c"]);
    if (h) {
      out[k] = { s, h, t, c };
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
    typeof obj["baseline_epoch"] === "number" && Number.isFinite(obj["baseline_epoch"]) && (obj["baseline_epoch"] as number) >= 1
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
        logical_since: r["logical_since"] as string,
        next_url: typeof r["next_url"] === "string" ? (r["next_url"] as string) : null,
        page_count: typeof r["page_count"] === "number" ? Math.max(0, Math.floor(r["page_count"] as number)) : 0,
        anchor_pages: typeof r["anchor_pages"] === "number" ? Math.max(0, Math.floor(r["anchor_pages"] as number)) : 0,
        pass_ids: passIds,
        prev_pass_ids: prevPassIds,
        has_later: Boolean(r["has_later"]),
        max_updated_at: typeof r["max_updated_at"] === "string" ? (r["max_updated_at"] as string) : null,
      };
    } else if (r["kind"] === "pulls" && typeof r["stop_before"] === "string") {
      resume = {
        kind: "pulls",
        stop_before: r["stop_before"] as string,
        candidate_watermark: typeof r["candidate_watermark"] === "string" ? (r["candidate_watermark"] as string) : null,
        next_url: typeof r["next_url"] === "string" ? (r["next_url"] as string) : null,
        page_count: typeof r["page_count"] === "number" ? Math.max(0, Math.floor(r["page_count"] as number)) : 0,
      };
    } else if (r["kind"] === "releases" && typeof r["stop_before"] === "string") {
      resume = {
        kind: "releases",
        stop_before: r["stop_before"] as string,
        candidate_watermark: typeof r["candidate_watermark"] === "string" ? (r["candidate_watermark"] as string) : null,
        next_url: typeof r["next_url"] === "string" ? (r["next_url"] as string) : null,
        page_count: typeof r["page_count"] === "number" ? Math.max(0, Math.floor(r["page_count"] as number)) : 0,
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

function loadCheckpoint(raw: unknown, configuredRepos: string[]): CheckpointState {
  const cp: CheckpointState = {
    schema_version: 1,
    next_repo_index: 0,
    repos: {},
  };
  if (raw && typeof raw === "object") {
    const obj = raw as Record<string, unknown>;
    if (typeof obj["next_repo_index"] === "number" && Number.isFinite(obj["next_repo_index"])) {
      cp.next_repo_index = Math.max(0, Math.floor(obj["next_repo_index"] as number));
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
          typeof entry["baseline_epoch"] === "number" && Number.isFinite(entry["baseline_epoch"]) && (entry["baseline_epoch"] as number) >= 1
            ? Math.floor(entry["baseline_epoch"] as number)
            : 1;
        cp.repos[key] = {
          repo_id: typeof entry["repo_id"] === "number" && Number.isFinite(entry["repo_id"]) && (entry["repo_id"] as number) > 0 ? Math.floor(entry["repo_id"] as number) : null,
          full_name: typeof entry["full_name"] === "string" ? (entry["full_name"] as string) : null,
          baseline_epoch: epoch,
          backoff_until: typeof entry["backoff_until"] === "number" && Number.isFinite(entry["backoff_until"]) ? Math.floor(entry["backoff_until"] as number) : 0,
          consecutive_failures:
            typeof entry["consecutive_failures"] === "number" && Number.isFinite(entry["consecutive_failures"])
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
  }
  return cp;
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
  const streams: Array<"issues" | "pulls" | "releases"> = ["issues", "pulls", "releases"];
  let evictedPerStream = 0;
  for (let r = 0; r < repoKeys.length; r++) {
    const rk = repoKeys[r];
    const rs = cp.repos[rk];
    for (let s = 0; s < streams.length; s++) {
      const sn = streams[s];
      evictedPerStream += evictStreamMap(rk, sn, rs[sn].items, MAX_ITEMS_PER_STREAM);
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

// --- URL, Link Pagination & Rate-Limit Helpers ---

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

function validateNextPaginationURL(
  rawUrl: string,
  currentUrl: string,
  canonicalRepo: string,
  repoId: number,
  stream: "issues" | "pulls" | "releases"
): string | null {
  const trimmed = rawUrl.trim();
  if (!trimmed || trimmed === currentUrl) return null;
  if (!trimmed.startsWith("https://api.github.com/")) return null;
  if (trimmed.indexOf("#") >= 0 || trimmed.indexOf("@") >= 0) return null;

  const rest = trimmed.slice("https://api.github.com".length);
  const qIdx = rest.indexOf("?");
  const rawPath = qIdx >= 0 ? rest.slice(0, qIdx) : rest;
  const rawQuery = qIdx >= 0 ? rest.slice(qIdx + 1) : "";

  if (hasUnsafePathToken(rawPath)) return null;
  const lowerPath = rawPath.toLowerCase();
  const expectedRepoPath = "/repos/" + canonicalRepo + "/" + stream;
  const expectedIdPath = "/repositories/" + repoId + "/" + stream;
  if (lowerPath !== expectedRepoPath && lowerPath !== expectedIdPath) {
    return null;
  }

  if (rawQuery !== "") {
    const pairs = rawQuery.split("&");
    for (let i = 0; i < pairs.length; i++) {
      const pair = pairs[i];
      if (!pair) continue;
      const eq = pair.indexOf("=");
      const key = eq >= 0 ? pair.slice(0, eq) : pair;
      if (!ALLOWED_QUERY_PARAMS[key]) {
        return null;
      }
    }
  }
  return trimmed;
}

function parseNextLink(
  linkHeader: string,
  currentUrl: string,
  canonicalRepo: string,
  repoId: number,
  stream: "issues" | "pulls" | "releases"
): string | null {
  if (!linkHeader) return null;
  const parts = linkHeader.split(",");
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i].trim();
    const match = part.match(/^<([^>]+)>(.*)$/);
    if (!match) continue;
    const urlStr = match[1];
    const params = match[2];
    if (/;\s*rel\s*=\s*"?next"?/i.test(params)) {
      const validated = validateNextPaginationURL(urlStr, currentUrl, canonicalRepo, repoId, stream);
      if (!validated) {
        host.log("warn", "github-source rejected unsafe next pagination link for " + canonicalRepo + "/" + stream);
        return null;
      }
      return validated;
    }
  }
  return null;
}

function validateSafeGitHubHtmlURL(raw: unknown, canonicalRepo: string, fallbackUrl: string): string {
  if (typeof raw !== "string") return fallbackUrl;
  const trimmed = raw.trim();
  if (!trimmed || /[\r\n\t\x00\s]/.test(trimmed)) return fallbackUrl;
  if (!trimmed.startsWith("https://github.com/")) return fallbackUrl;
  if (trimmed.indexOf("@") >= 0) return fallbackUrl;
  const pathPart = trimmed.slice("https://github.com/".length);
  if (hasUnsafePathToken("/" + pathPart)) return fallbackUrl;
  if (!pathPart.toLowerCase().startsWith(canonicalRepo + "/")) {
    return fallbackUrl;
  }
  return trimmed;
}

// --- Message Formatting ---

function extractGitHubLabels(rawLabels: unknown): string[] {
  if (!Array.isArray(rawLabels)) return [];
  const seen: Record<string, boolean> = {};
  const out: string[] = [];
  for (let i = 0; i < rawLabels.length; i++) {
    const entry = rawLabels[i];
    let name = "";
    if (typeof entry === "string") {
      name = sanitizeInline(entry);
    } else if (entry && typeof entry === "object") {
      name = sanitizeInline((entry as Record<string, unknown>)["name"]);
    }
    if (name && !seen[name]) {
      seen[name] = true;
      out.push(name);
    }
  }
  return out;
}

function extractReviewers(rawReviewers: unknown, rawTeams: unknown): { reviewers: string[]; teams: string[]; display: string[] } {
  const revSeen: Record<string, boolean> = {};
  const reviewers: string[] = [];
  if (Array.isArray(rawReviewers)) {
    for (let i = 0; i < rawReviewers.length; i++) {
      const entry = rawReviewers[i] as Record<string, unknown> | null;
      const login = entry ? sanitizeInline(entry["login"]).toLowerCase() : "";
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
      const slug = entry ? sanitizeInline(entry["slug"] || entry["name"]).toLowerCase() : "";
      if (slug && !teamSeen[slug]) {
        teamSeen[slug] = true;
        teams.push(slug);
      }
    }
  }
  teams.sort();

  const display: string[] = [];
  for (let i = 0; i < reviewers.length; i++) {
    display.push("@" + reviewers[i]);
  }
  for (let i = 0; i < teams.length; i++) {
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

function estimateMessageBytes(msg: OutgoingMessage): number {
  return (
    utf8ByteLength(msg.external_id) +
    utf8ByteLength(msg.kind) +
    utf8ByteLength(msg.title) +
    utf8ByteLength(msg.content) +
    utf8ByteLength(msg.original_url) +
    utf8ByteLength(msg.occurred_at) +
    utf8ByteLength(JSON.stringify(msg.metadata)) +
    128
  );
}

// --- Segmented Atomic Batch Commit & CAS ---

function isCASConflictError(err: unknown): boolean {
  const msg = String(err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err).toLowerCase();
  return msg.indexOf("revision mismatch") >= 0 || msg.indexOf("conflict") >= 0;
}

function isRunExpiredError(err: unknown): boolean {
  const msg = String(err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err).toLowerCase();
  return msg.indexOf("run context expired") >= 0 || msg.indexOf("generation superseded") >= 0 || msg.indexOf("instance is disabled") >= 0 || msg.indexOf("instance is closed") >= 0;
}

function commitBatchSegment(run: RunState, messages: OutgoingMessage[], cpSnapshot: CheckpointState): void {
  enforceItemCaps(cpSnapshot);
  try {
    const res = host.commitBatch(messages, cpSnapshot, {
      expected_revision: run.currentRev,
    }) as CommitBatchResult;
    run.currentRev = res.revision;
    run.totalCommitted += res.committed;
    run.totalDeduplicated += res.deduplicated || 0;
    run.checkpointDirty = false;
  } catch (err) {
    if (isCASConflictError(err)) {
      host.log("warn", "github-source commitBatch CAS conflict at revision=" + run.currentRev + "; aborting run");
    }
    throw err;
  }
}

function commitPageUpdates(
  run: RunState,
  repoKey: string,
  streamName: "issues" | "pulls" | "releases",
  updates: PendingItemUpdate[],
  applyPostPageState: () => void
): void {
  const streamState = run.checkpoint.repos[repoKey][streamName];
  const prevWatermark = streamState.watermark;
  const prevHasResume = streamState.resume !== null;

  let hasMessages = false;
  for (let i = 0; i < updates.length; i++) {
    if (updates[i].message !== null) {
      hasMessages = true;
      break;
    }
  }

  if (!hasMessages) {
    for (let i = 0; i < updates.length; i++) {
      streamState.items[updates[i].key] = updates[i].fp;
    }
    applyPostPageState();
    run.checkpointDirty = true;
    const stateChanged =
      streamState.watermark !== prevWatermark ||
      streamState.resume !== null ||
      prevHasResume;
    if (stateChanged) {
      commitBatchSegment(run, [], run.checkpoint);
    }
    return;
  }

  let batchMsgs: OutgoingMessage[] = [];
  let batchBytes = 0;

  for (let i = 0; i < updates.length; i++) {
    const upd = updates[i];
    if (upd.message !== null) {
      const msgBytes = estimateMessageBytes(upd.message);
      if (
        batchMsgs.length > 0 &&
        (batchMsgs.length >= MAX_BATCH_COUNT || batchBytes + msgBytes > MAX_BATCH_BYTES)
      ) {
        // Flush intermediate batch BEFORE advancing post-page stream watermark/resume
        commitBatchSegment(run, batchMsgs, run.checkpoint);
        batchMsgs = [];
        batchBytes = 0;
      }
      batchMsgs.push(upd.message);
      batchBytes += msgBytes;
    }
    streamState.items[upd.key] = upd.fp;
  }

  // Apply post-page stream watermark/resume atomically with the final sub-batch of this page
  applyPostPageState();
  run.checkpointDirty = true;
  commitBatchSegment(run, batchMsgs, run.checkpoint);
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

function buildIssuesPage1URL(canonicalRepo: string, logicalSinceMs: number): string {
  const querySince = formatISOSeconds(logicalSinceMs - 1000);
  return (
    API_BASE +
    "/repos/" +
    canonicalRepo +
    "/issues?state=all&sort=updated&direction=asc&per_page=" +
    PER_PAGE +
    "&since=" +
    encodeURIComponent(querySince)
  );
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
  meta: GitHubRepoMeta
): void {
  const repoState = run.checkpoint.repos[canonicalRepo];
  const st = repoState.issues;
  const epoch = repoState.baseline_epoch;
  st.baseline_epoch = epoch;

  if (!st.history_floor) {
    st.history_floor = formatISOSeconds(run.nowMs - cfg.initial_lookback_hours * 3600 * 1000);
  }
  const historyFloorMs = parseISOMs(st.history_floor);

  let resume: IssuesResume;
  if (st.resume && st.resume.kind === "issues") {
    resume = st.resume;
    if (!resume.next_url) {
      const lsMs = parseISOMs(resume.logical_since);
      resume.next_url = buildIssuesPage1URL(canonicalRepo, Number.isFinite(lsMs) ? lsMs : historyFloorMs);
    }
  } else {
    let logicalSinceMs = historyFloorMs;
    if (st.watermark) {
      const wmMs = parseISOMs(st.watermark);
      if (Number.isFinite(wmMs)) {
        const overlapped = wmMs - OVERLAP_MS;
        logicalSinceMs = overlapped > historyFloorMs ? overlapped : historyFloorMs;
      }
    }
    const logicalSinceISO = formatISOSeconds(logicalSinceMs);
    st.scan_anchor = logicalSinceISO;
    resume = {
      kind: "issues",
      logical_since: logicalSinceISO,
      next_url: buildIssuesPage1URL(canonicalRepo, logicalSinceMs),
      page_count: 0,
      anchor_pages: 0,
      pass_ids: [],
      prev_pass_ids: null,
      has_later: false,
      max_updated_at: null,
    };
  }

  let pagesThisRun = 0;
  while (pagesThisRun < MAX_PAGES_PER_STREAM) {
    if (isBudgetExhausted(run)) {
      run.budgetYielded = true;
      run.hasMoreWork = true;
      return;
    }

    const reqUrl = resume.next_url as string;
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

    const logicalSinceMs = parseISOMs(resume.logical_since);
    const nowSec = Math.floor(Date.now() / 1000);
    const updates: PendingItemUpdate[] = [];
    let pageHadAnchorItem = false;

    for (let i = 0; i < rawItems.length; i++) {
      const item = rawItems[i] as Record<string, unknown> | null;
      if (!item || typeof item !== "object") continue;
      const num = item["number"];
      if (typeof num !== "number" || !Number.isInteger(num) || num <= 0) continue;
      const updatedMs = parseISOMs(item["updated_at"]);
      if (!Number.isFinite(updatedMs)) continue;
      const updatedISO = formatISOSeconds(updatedMs);

      if (updatedMs <= logicalSinceMs) {
        pageHadAnchorItem = true;
        if (resume.pass_ids.length < MAX_PASS_IDS) {
          resume.pass_ids.push(num);
        }
      } else {
        resume.has_later = true;
      }
      resume.max_updated_at = maxISO(resume.max_updated_at, updatedISO);

      // Exclude PR items returned by GitHub's /issues endpoint
      if (item["pull_request"] != null) {
        continue;
      }
      // Ignore buffer-prefix items strictly older than history_floor
      if (updatedMs < historyFloorMs) {
        continue;
      }

      const state = sanitizeInline(item["state"]).toLowerCase() || "open";
      const stateReason = sanitizeInline(item["state_reason"]).toLowerCase();
      const canonicalSnap = JSON.stringify({ k: "issue", s: state, r: stateReason });
      const snapHash12 = host.crypto.sha256(canonicalSnap).slice(0, 12);
      const itemKey = String(num);
      const prev = st.items[itemKey];
      const closed = state === "closed";

      if (prev && prev.h === snapHash12) {
        updates.push({
          key: itemKey,
          fp: { s: prev.s, h: prev.h, t: nowSec, c: closed },
          message: null,
        });
        continue;
      }

      const nextSeq = prev ? prev.s + 1 : 1;
      let reasonText = "新 Issue";
      if (prev) {
        if (closed) {
          reasonText = stateReason ? "已关闭（" + stateReason + "）" : "已关闭";
        } else if (prev.c) {
          reasonText = "已重新打开";
        } else {
          reasonText = "状态变更";
        }
      } else if (closed) {
        reasonText = stateReason ? "已关闭（" + stateReason + "）" : "已关闭";
      }

      const rawTitle = sanitizeInline(item["title"]) || "(无标题)";
      const statusLabel = closed && stateReason ? state + "/" + stateReason : state;
      const msgTitle = truncateCodePoints(
        meta.full_name + "#" + num + " [Issue/" + statusLabel + "] " + rawTitle,
        MAX_TITLE_CHARS,
        "…"
      );

      const userObj = item["user"] as Record<string, unknown> | null;
      const author = userObj ? sanitizeInline(userObj["login"]) : "";
      const ghLabels = extractGitHubLabels(item["labels"]);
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
        "github:" + meta.id + ":issue:" + num + ":e" + epoch + ":s" + nextSeq + ":" + snapHash12;

      updates.push({
        key: itemKey,
        fp: { s: nextSeq, h: snapHash12, t: nowSec, c: closed },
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
            seq: nextSeq,
          },
        },
      });
    }

    const nextUrl = parseNextLink(
      getHeaderCI(resp.headers, "link"),
      reqUrl,
      canonicalRepo,
      meta.id,
      "issues"
    );
    resume.page_count += 1;
    if (pageHadAnchorItem) {
      resume.anchor_pages += 1;
    }
    pagesThisRun += 1;

    if (nextUrl) {
      resume.next_url = nextUrl;
      commitPageUpdates(run, canonicalRepo, "issues", updates, () => {
        st.candidate_watermark = resume.max_updated_at;
        st.resume = resume;
      });
      continue;
    }

    // Reached end of pagination for this pass
    const multiPageAnchor = resume.anchor_pages > 1;
    if (multiPageAnchor) {
      const currentPassIds = sortedUniqueNumbers(resume.pass_ids);
      const converged =
        resume.prev_pass_ids !== null &&
        numberArraysEqual(currentPassIds, resume.prev_pass_ids);

      if (!converged && currentPassIds.length < MAX_PASS_IDS) {
        // Need verification pass to guarantee no left-shift loss at same-second boundary
        const verifyResume: IssuesResume = {
          kind: "issues",
          logical_since: resume.logical_since,
          next_url: buildIssuesPage1URL(canonicalRepo, logicalSinceMs),
          page_count: 0,
          anchor_pages: 0,
          pass_ids: [],
          prev_pass_ids: currentPassIds,
          has_later: false,
          max_updated_at: null,
        };
        commitPageUpdates(run, canonicalRepo, "issues", updates, () => {
          st.candidate_watermark = resume.max_updated_at;
          st.resume = verifyResume;
        });
        resume = verifyResume;
        continue;
      }

      if (resume.has_later) {
        // Converged on anchor second and later items exist: advance logical anchor by +1s safely
        const nextAnchorISO = formatISOSeconds(logicalSinceMs + 1000);
        const reanchorResume: IssuesResume = {
          kind: "issues",
          logical_since: nextAnchorISO,
          next_url: buildIssuesPage1URL(canonicalRepo, logicalSinceMs + 1000),
          page_count: 0,
          anchor_pages: 0,
          pass_ids: [],
          prev_pass_ids: null,
          has_later: false,
          max_updated_at: null,
        };
        commitPageUpdates(run, canonicalRepo, "issues", updates, () => {
          st.scan_anchor = nextAnchorISO;
          st.candidate_watermark = resume.max_updated_at;
          st.resume = reanchorResume;
        });
        resume = reanchorResume;
        continue;
      }
    }

    // Complete! Advance watermark and clear resume.
    const nextWatermark = maxISO(st.watermark, resume.max_updated_at || resume.logical_since);
    commitPageUpdates(run, canonicalRepo, "issues", updates, () => {
      st.watermark = nextWatermark;
      st.candidate_watermark = null;
      st.resume = null;
    });
    return;
  }

  // Hit MAX_PAGES_PER_STREAM while resume still active
  if (st.resume !== null) {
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

function syncPullsStream(
  run: RunState,
  cfg: PluginConfig,
  canonicalRepo: string,
  meta: GitHubRepoMeta
): void {
  const repoState = run.checkpoint.repos[canonicalRepo];
  const st = repoState.pulls;
  const epoch = repoState.baseline_epoch;
  st.baseline_epoch = epoch;

  if (!st.history_floor) {
    st.history_floor = formatISOSeconds(run.nowMs - cfg.initial_lookback_hours * 3600 * 1000);
  }
  const historyFloorMs = parseISOMs(st.history_floor);

  let resume: PullsResume;
  if (st.resume && st.resume.kind === "pulls" && st.resume.next_url) {
    resume = st.resume;
  } else {
    let stopBeforeMs = historyFloorMs;
    if (st.watermark) {
      const wmMs = parseISOMs(st.watermark);
      if (Number.isFinite(wmMs)) {
        const overlapped = wmMs - OVERLAP_MS;
        stopBeforeMs = overlapped > historyFloorMs ? overlapped : historyFloorMs;
      }
    }
    const stopBeforeISO = formatISOSeconds(stopBeforeMs);
    st.scan_anchor = stopBeforeISO;
    resume = {
      kind: "pulls",
      stop_before: stopBeforeISO,
      candidate_watermark: null,
      next_url: buildPullsPage1URL(canonicalRepo),
      page_count: 0,
    };
  }

  let pagesThisRun = 0;
  while (pagesThisRun < MAX_PAGES_PER_STREAM) {
    if (isBudgetExhausted(run)) {
      run.budgetYielded = true;
      run.hasMoreWork = true;
      return;
    }

    const reqUrl = resume.next_url as string;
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

    const stopBeforeMs = parseISOMs(resume.stop_before);
    const nowSec = Math.floor(Date.now() / 1000);
    const updates: PendingItemUpdate[] = [];
    let reachedStopBefore = false;

    for (let i = 0; i < rawItems.length; i++) {
      const pr = rawItems[i] as Record<string, unknown> | null;
      if (!pr || typeof pr !== "object") continue;
      const num = pr["number"];
      if (typeof num !== "number" || !Number.isInteger(num) || num <= 0) continue;
      const updatedMs = parseISOMs(pr["updated_at"]);
      if (!Number.isFinite(updatedMs)) continue;
      const updatedISO = formatISOSeconds(updatedMs);

      resume.candidate_watermark = maxISO(resume.candidate_watermark, updatedISO);

      if (updatedMs < stopBeforeMs) {
        reachedStopBefore = true;
        break;
      }

      const state = sanitizeInline(pr["state"]).toLowerCase() || "open";
      const draft = Boolean(pr["draft"]);
      const merged = Boolean(pr["merged_at"]);
      const revInfo = extractReviewers(pr["requested_reviewers"], pr["requested_teams"]);

      const canonicalSnap = JSON.stringify({
        k: "pr",
        s: state,
        d: draft,
        m: merged,
        r: revInfo.reviewers,
        t: revInfo.teams,
      });
      const snapHash12 = host.crypto.sha256(canonicalSnap).slice(0, 12);
      const itemKey = String(num);
      const prev = st.items[itemKey];
      const closed = state === "closed" || merged;

      if (prev && prev.h === snapHash12) {
        updates.push({
          key: itemKey,
          fp: { s: prev.s, h: prev.h, t: nowSec, c: closed },
          message: null,
        });
        continue;
      }

      const nextSeq = prev ? prev.s + 1 : 1;
      const effectiveStatus = merged ? "merged" : closed ? "closed" : draft ? "draft" : "open";
      let reasonText = draft ? "新草稿 PR" : "新 PR";
      if (prev) {
        if (merged) {
          reasonText = "已合并";
        } else if (closed) {
          reasonText = "已关闭（未合并）";
        } else if (prev.c) {
          reasonText = "已重新打开";
        } else if (draft) {
          reasonText = "转为草稿或评审变更";
        } else {
          reasonText = "就绪或评审变更";
        }
      } else if (merged) {
        reasonText = "已合并";
      } else if (closed) {
        reasonText = "已关闭（未合并）";
      }

      const rawTitle = sanitizeInline(pr["title"]) || "(无标题)";
      const msgTitle = truncateCodePoints(
        meta.full_name + "#" + num + " [PR/" + effectiveStatus + "] " + rawTitle,
        MAX_TITLE_CHARS,
        "…"
      );

      const userObj = pr["user"] as Record<string, unknown> | null;
      const author = userObj ? sanitizeInline(userObj["login"]) : "";
      const ghLabels = extractGitHubLabels(pr["labels"]);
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
        "github:" + meta.id + ":pr:" + num + ":e" + epoch + ":s" + nextSeq + ":" + snapHash12;

      updates.push({
        key: itemKey,
        fp: { s: nextSeq, h: snapHash12, t: nowSec, c: closed },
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
            seq: nextSeq,
          },
        },
      });
    }

    const nextUrl = reachedStopBefore
      ? null
      : parseNextLink(getHeaderCI(resp.headers, "link"), reqUrl, canonicalRepo, meta.id, "pulls");
    resume.page_count += 1;
    pagesThisRun += 1;

    if (reachedStopBefore || !nextUrl) {
      const nextWatermark = maxISO(st.watermark, resume.candidate_watermark || resume.stop_before);
      commitPageUpdates(run, canonicalRepo, "pulls", updates, () => {
        st.watermark = nextWatermark;
        st.candidate_watermark = null;
        st.resume = null;
      });
      return;
    }

    resume.next_url = nextUrl;
    commitPageUpdates(run, canonicalRepo, "pulls", updates, () => {
      st.candidate_watermark = resume.candidate_watermark;
      st.resume = resume;
    });
  }

  if (st.resume !== null) {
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
  meta: GitHubRepoMeta
): void {
  const repoState = run.checkpoint.repos[canonicalRepo];
  const st = repoState.releases;
  const epoch = repoState.baseline_epoch;
  st.baseline_epoch = epoch;

  if (!st.history_floor) {
    st.history_floor = formatISOSeconds(run.nowMs - cfg.initial_lookback_hours * 3600 * 1000);
  }
  const historyFloorMs = parseISOMs(st.history_floor);

  let resume: ReleasesResume;
  if (st.resume && st.resume.kind === "releases" && st.resume.next_url) {
    resume = st.resume;
  } else {
    let stopBeforeMs = historyFloorMs;
    if (st.watermark) {
      const wmMs = parseISOMs(st.watermark);
      if (Number.isFinite(wmMs)) {
        const overlapped = wmMs - OVERLAP_MS;
        stopBeforeMs = overlapped > historyFloorMs ? overlapped : historyFloorMs;
      }
    }
    const stopBeforeISO = formatISOSeconds(stopBeforeMs);
    st.scan_anchor = stopBeforeISO;
    resume = {
      kind: "releases",
      stop_before: stopBeforeISO,
      candidate_watermark: null,
      next_url: buildReleasesPage1URL(canonicalRepo),
      page_count: 0,
    };
  }

  let pagesThisRun = 0;
  while (pagesThisRun < MAX_PAGES_PER_STREAM) {
    if (isBudgetExhausted(run)) {
      run.budgetYielded = true;
      run.hasMoreWork = true;
      return;
    }

    const reqUrl = resume.next_url as string;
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

    const stopBeforeMs = parseISOMs(resume.stop_before);
    const nowSec = Math.floor(Date.now() / 1000);
    const updates: PendingItemUpdate[] = [];

    let validCount = 0;
    let allValidOlderThanStopBefore = true;

    for (let i = 0; i < rawItems.length; i++) {
      const rel = rawItems[i] as Record<string, unknown> | null;
      if (!rel || typeof rel !== "object") continue;

      const relId = rel["id"];
      if (typeof relId !== "number" || !Number.isInteger(relId) || relId <= 0) continue;

      // Always filter drafts; filter prereleases unless include_prereleases is true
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

      validCount += 1;
      if (effectiveMs < stopBeforeMs) {
        // Non-monotonic /releases: do NOT break early; inspect rest of page
        continue;
      }

      allValidOlderThanStopBefore = false;
      resume.candidate_watermark = maxISO(resume.candidate_watermark, effectiveISO);

      const tagName = sanitizeInline(rel["tag_name"]);
      const releaseName = sanitizeInline(rel["name"]);
      const canonicalSnap = JSON.stringify({
        k: "release",
        p: isPrerelease,
        t: tagName,
      });
      const snapHash12 = host.crypto.sha256(canonicalSnap).slice(0, 12);
      const itemKey = String(relId);
      const prev = st.items[itemKey];
      const closed = !isPrerelease; // stable releases have higher eviction priority when cap is reached

      if (prev && prev.h === snapHash12) {
        updates.push({
          key: itemKey,
          fp: { s: prev.s, h: prev.h, t: nowSec, c: closed },
          message: null,
        });
        continue;
      }

      const nextSeq = prev ? prev.s + 1 : 1;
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
      const author = authorObj ? sanitizeInline(authorObj["login"]) : "";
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
        "github:" + meta.id + ":release:" + relId + ":e" + epoch + ":s" + nextSeq + ":" + snapHash12;

      updates.push({
        key: itemKey,
        fp: { s: nextSeq, h: snapHash12, t: nowSec, c: closed },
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
            seq: nextSeq,
          },
        },
      });
    }

    const wholePageOlder = validCount > 0 && allValidOlderThanStopBefore;
    const emptyRawPage = rawItems.length === 0;
    const nextUrl =
      wholePageOlder || emptyRawPage
        ? null
        : parseNextLink(getHeaderCI(resp.headers, "link"), reqUrl, canonicalRepo, meta.id, "releases");

    resume.page_count += 1;
    pagesThisRun += 1;

    if (wholePageOlder || emptyRawPage || !nextUrl) {
      const nextWatermark = maxISO(st.watermark, resume.candidate_watermark || resume.stop_before);
      commitPageUpdates(run, canonicalRepo, "releases", updates, () => {
        st.watermark = nextWatermark;
        st.candidate_watermark = null;
        st.resume = null;
      });
      return;
    }

    resume.next_url = nextUrl;
    commitPageUpdates(run, canonicalRepo, "releases", updates, () => {
      st.candidate_watermark = resume.candidate_watermark;
      st.resume = resume;
    });
  }

  if (st.resume !== null) {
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

  const cp = loadCheckpoint(ctx ? ctx.checkpoint : null, cfg.repos);
  const run: RunState = {
    startMs,
    nowMs: startMs,
    requestCount: 0,
    requestBudget: MAX_REQUESTS_AUTHED,
    authMode: "unknown",
    currentRev: initialRev,
    totalCommitted: 0,
    totalDeduplicated: 0,
    checkpointDirty: false,
    rateLimited: null,
    budgetYielded: false,
    hasMoreWork: false,
    diagErrors: [],
    checkpoint: cp,
  };

  const repoCount = cfg.repos.length;
  const startIdx = cp.next_repo_index % repoCount;
  let healthyRepos = 0;
  let failedRepos = 0;
  let skippedBackoffRepos = 0;
  let lastFatalErr: unknown = null;
  let authFailedAll = false;

  for (let offset = 0; offset < repoCount; offset++) {
    const idx = (startIdx + offset) % repoCount;
    const canonicalRepo = cfg.repos[idx];
    const repoState = cp.repos[canonicalRepo];

    if (isBudgetExhausted(run)) {
      cp.next_repo_index = idx;
      run.checkpointDirty = true;
      run.budgetYielded = true;
      run.hasMoreWork = true;
      break;
    }

    if (trigger !== "manual" && repoState.backoff_until > Date.now()) {
      skippedBackoffRepos += 1;
      continue;
    }

    // Step 1: Full public-repo metadata preflight (NEVER send If-None-Match)
    let meta: GitHubRepoMeta;
    try {
      const metaResp = doGitHubGet(run, API_BASE + "/repos/" + canonicalRepo);
      const rl = detectRateLimit(metaResp, Date.now());
      if (rl) {
        cp.next_repo_index = idx;
        run.checkpointDirty = true;
        run.rateLimited = rl;
        break;
      }
      if (metaResp.status === 401) {
        const authErr = new Error("GitHub 认证失败（HTTP 401），请检查或更新 PAT");
        run.diagErrors.push(canonicalRepo + ": HTTP 401");
        host.log("error", "github-source auth failed (401) on " + canonicalRepo);
        lastFatalErr = authErr;
        failedRepos += 1;
        authFailedAll = true;
        break;
      }
      meta = parseRepoMeta(metaResp, canonicalRepo);
    } catch (err) {
      if (isCASConflictError(err) || isRunExpiredError(err)) {
        throw err;
      }
      const errMsg = String(err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err);
      failedRepos += 1;
      lastFatalErr = err;
      repoState.consecutive_failures += 1;
      const backoffMs = Math.min(30 * 60 * 1000, 30 * 1000 * Math.pow(2, Math.min(5, repoState.consecutive_failures - 1)));
      repoState.backoff_until = Date.now() + backoffMs;
      run.checkpointDirty = true;
      run.diagErrors.push(canonicalRepo + ": " + errMsg);
      host.log("warn", "github-source skipping repo " + canonicalRepo + " after preflight failure: " + errMsg);
      continue;
    }

    // Handle repo identity (repo_id) reset if repository was recreated
    if (repoState.repo_id !== null && repoState.repo_id !== meta.id) {
      host.log(
        "warn",
        "github-source repo_id changed for " +
          canonicalRepo +
          " (" +
          repoState.repo_id +
          " -> " +
          meta.id +
          "); resetting stream baselines"
      );
      repoState.repo_id = meta.id;
      repoState.full_name = meta.full_name;
      repoState.baseline_epoch = 1;
      repoState.issues = emptyStreamState(1);
      repoState.pulls = emptyStreamState(1);
      repoState.releases = emptyStreamState(1);
      run.checkpointDirty = true;
    } else {
      repoState.repo_id = meta.id;
      repoState.full_name = meta.full_name;
      if (repoState.baseline_epoch < 1) {
        repoState.baseline_epoch = 1;
      }
    }
    repoState.consecutive_failures = 0;
    repoState.backoff_until = 0;

    // Step 2: Run enabled streams sequentially with stream-level error isolation
    const enabledStreams: Array<"issues" | "pulls" | "releases"> = [];
    if (cfg.include_issues) enabledStreams.push("issues");
    if (cfg.include_pull_requests) enabledStreams.push("pulls");
    if (cfg.include_releases) enabledStreams.push("releases");

    let streamSuccesses = 0;
    let streamFailures = 0;
    let lastStreamErr: unknown = null;

    for (let s = 0; s < enabledStreams.length; s++) {
      const streamName = enabledStreams[s];
      try {
        if (streamName === "issues") {
          syncIssuesStream(run, cfg, canonicalRepo, meta);
        } else if (streamName === "pulls") {
          syncPullsStream(run, cfg, canonicalRepo, meta);
        } else {
          syncReleasesStream(run, cfg, canonicalRepo, meta);
        }
        if (run.rateLimited || run.budgetYielded) {
          break;
        }
        streamSuccesses += 1;
      } catch (err) {
        if (isCASConflictError(err) || isRunExpiredError(err)) {
          throw err;
        }
        const errMsg = String(err && (err as { message?: unknown }).message ? (err as { message?: unknown }).message : err);
        streamFailures += 1;
        lastStreamErr = err;
        run.diagErrors.push(canonicalRepo + "/" + streamName + ": " + errMsg);
        host.log("warn", "github-source stream error on " + canonicalRepo + "/" + streamName + ": " + errMsg);
      }
    }

    if (run.rateLimited) {
      cp.next_repo_index = (idx + 1) % repoCount;
      run.checkpointDirty = true;
      break;
    }

    if (run.budgetYielded) {
      cp.next_repo_index = (idx + 1) % repoCount;
      run.checkpointDirty = true;
      break;
    }

    if (enabledStreams.length === 0 || streamSuccesses > 0) {
      healthyRepos += 1;
    } else if (streamFailures > 0) {
      failedRepos += 1;
      lastFatalErr = lastStreamErr;
      repoState.consecutive_failures += 1;
      const backoffMs = Math.min(30 * 60 * 1000, 30 * 1000 * Math.pow(2, Math.min(5, repoState.consecutive_failures - 1)));
      repoState.backoff_until = Date.now() + backoffMs;
      run.checkpointDirty = true;
    }

    // Advance round-robin cursor past this repo
    cp.next_repo_index = (idx + 1) % repoCount;
    run.checkpointDirty = true;
  }

  // Case 1: Rate limited — commit remaining checkpoint state and return normally with retry_after_ms
  if (run.rateLimited) {
    if (run.checkpointDirty) {
      commitBatchSegment(run, [], cp);
    }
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

  // Case 2: All attempted repositories failed (including 401 PAT failure) — throw so UI reflects error state
  if (healthyRepos === 0 && failedRepos > 0) {
    if (authFailedAll && lastFatalErr) {
      throw lastFatalErr;
    }
    if (failedRepos === 1 && lastFatalErr) {
      throw lastFatalErr;
    }
    throw new Error("github-source 全部配置仓库同步失败：" + run.diagErrors.join("; "));
  }

  // Persist final checkpoint pointer / backoff updates if dirty
  if (run.checkpointDirty) {
    commitBatchSegment(run, [], cp);
  }

  const nextDelayMs =
    run.budgetYielded || run.hasMoreWork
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
        cp.next_repo_index +
        " next_delay_ms=" +
        nextDelayMs
    );
  } else {
    host.log(
      "info",
      "github-source sync complete: repos_ok=" +
        healthyRepos +
        " repos_failed=" +
        failedRepos +
        " repos_backoff=" +
        skippedBackoffRepos +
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
