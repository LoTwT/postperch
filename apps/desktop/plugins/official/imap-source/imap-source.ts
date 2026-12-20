/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.imap-source",
  "name": "IMAP 只读邮箱来源",
  "version": "1.0.0",
  "role": "source",
  "entry": "imap-source.ts",
  "entry_lang": "ts",
  "exports": ["sync", "testConnection"],
  "kind_labels": {
    "mail.direct": "直达邮件",
    "mail.newsletter": "订阅通讯",
    "mail.automated": "自动通知"
  },
  "permissions": {
    "network": {
      "hosts": [],
      "allow_public_redirects": false
    },
    "secrets": ["imap_password"],
    "imap": {
      "from_config_host_key": "imap_host",
      "from_config_port_key": "imap_port",
      "from_config_username_key": "username",
      "secret_ref": "imap_password",
      "require_tls": true
    }
  },
  "limits": {
    "run_timeout_ms": 30000
  },
  "config_schema": {
    "type": "object",
    "required": ["imap_host", "username"],
    "properties": {
      "imap_host": {
        "x-order": 1,
        "type": "string",
        "title": "IMAP 服务器域名",
        "description": "公网 IMAP 服务器域名（Implicit TLS）。常见参考：Gmail imap.gmail.com（需开启两步验证 2SV + 16 位应用专用密码）、iCloud imap.mail.me.com、QQ imap.qq.com（IMAP 授权码）、163 imap.163.com（客户端授权密码）、Fastmail imap.fastmail.com、Yahoo imap.mail.yahoo.com。暂不支持 Outlook.com / Microsoft 365（OAuth2）与 Proton Mail Bridge。"
      },
      "imap_port": {
        "x-order": 2,
        "type": "integer",
        "title": "IMAP 端口（Implicit TLS）",
        "description": "强制使用 Implicit TLS 加密连接并校验系统根证书（默认 993，允许 1–65535，不支持明文或 STARTTLS）",
        "default": 993,
        "minimum": 1,
        "maximum": 65535
      },
      "username": {
        "x-order": 3,
        "type": "string",
        "title": "邮箱登录账号",
        "description": "用于 IMAP 登录的邮箱账号（通常为完整邮箱地址）"
      },
      "mailboxes": {
        "x-order": 4,
        "type": "array",
        "title": "待同步文件夹列表",
        "description": "每行填写一个待只读同步的 IMAP 文件夹（1–10 个，默认 INBOX；只读 EXAMINE + BODY.PEEK，绝不修改远端已读状态）",
        "default": ["INBOX"],
        "minItems": 1,
        "maxItems": 10,
        "items": { "type": "string" }
      },
      "initial_lookback_days": {
        "x-order": 5,
        "type": "integer",
        "title": "首次同步回看天数",
        "description": "首次同步或 UIDVALIDITY 重置时回看的天数（0–30，默认 3）。填 0 表示仅记录当前水位、不导入任何历史邮件",
        "default": 3,
        "minimum": 0,
        "maximum": 30
      },
      "max_initial_messages_per_mailbox": {
        "x-order": 6,
        "type": "integer",
        "title": "首次同步单文件夹最多拉取封数",
        "description": "首次同步每个文件夹最多拉取的最新邮件封数（1–100，默认 30）",
        "default": 30,
        "minimum": 1,
        "maximum": 100
      },
      "max_messages_per_run": {
        "x-order": 7,
        "type": "integer",
        "title": "单轮同步最多拉取总封数",
        "description": "单次 sync 最多拉取的邮件总封数（1–100，默认 30）；超出时自动推进已提交水位并在 60 秒后平滑续传",
        "default": 30,
        "minimum": 1,
        "maximum": 100
      },
      "thread_grouping": {
        "x-order": 8,
        "type": "string",
        "title": "邮件事项归并模式",
        "description": "默认每封邮件独立入箱，确保每封新邮件都能进入待分拣且不受 References 伪造归并影响",
        "enum": ["single", "thread"],
        "x-enum-labels": {
          "single": "每封邮件独立事项（推荐）",
          "thread": "按邮件线程归并（已归档会话收新回复不自动回箱）"
        },
        "default": "single"
      },
      "poll_interval_seconds": {
        "x-order": 9,
        "type": "integer",
        "title": "轮询间隔（秒）",
        "description": "正常同步完成后的下次轮询间隔秒数（300–86400，默认 900 秒 / 15 分钟，兼顾 Gmail / iCloud / QQ / 163 防限流；建议 Gmail 使用固定代理节点、国内邮箱（QQ / 163）优先直连）",
        "default": 900,
        "minimum": 300,
        "maximum": 86400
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

interface CommitBatchResult {
  committed: number;
  deduplicated?: number;
  observed_updated?: number;
  revision: number;
}

type ObservationChange = "created" | "terminal" | "revive" | "lifecycle_other" | "update";

interface EntityLookupSnapshot {
  state: string;
  hash: string;
  seq: number;
}

interface EntityObservedPayload {
  state: string;
  hash: string;
}

interface EntityExpectPayload {
  exists?: boolean;
  state?: string;
  hash?: string;
  seq?: number;
}

interface EntityEmitPayload {
  external_id?: string;
  change: ObservationChange;
  kind: string;
  title: string;
  content: string;
  content_type: string;
  occurred_at?: string;
  metadata: Record<string, unknown>;
}

interface EntityBatchEntry {
  entity_key: string;
  observed: EntityObservedPayload;
  expect?: EntityExpectPayload;
  emit?: EntityEmitPayload;
}

interface IMAPMailboxInfo {
  name: string;
  delimiter: string;
  attributes: string[];
}

interface IMAPPollOptions {
  mailbox: string;
  after_uid?: number;
  since_date?: string;
  limit?: number;
}

interface IMAPPollResult {
  mailbox: string;
  uid_validity: number;
  uid_next: number;
  exists: number;
  watermark_uid: number;
  uids: number[];
  truncated: boolean;
}

interface IMAPAttachmentMeta {
  filename: string;
  content_type: string;
  size: number;
}

interface IMAPMessageHeaders {
  list_id: string;
  list_unsubscribe: string;
  auto_submitted: string;
  precedence: string;
}

interface IMAPMessageSummary {
  uid: number;
  internal_date: string;
  size: number;
  message_id: string;
  in_reply_to: string;
  references: string[];
  subject: string;
  from: string[];
  to: string[];
  cc: string[];
  date: string;
  headers: IMAPMessageHeaders;
  body_text: string;
  body_source: "plain" | "html" | "none";
  body_truncated: boolean;
  attachments: IMAPAttachmentMeta[];
}

interface IMAPFetchResult {
  uid_validity: number;
  messages: IMAPMessageSummary[];
}

type ThreadGroupingMode = "single" | "thread";

interface PluginConfig {
  imap_host: string;
  imap_port: number;
  username: string;
  mailboxes: string[];
  initial_lookback_days: number;
  max_initial_messages_per_mailbox: number;
  max_messages_per_run: number;
  thread_grouping: ThreadGroupingMode;
  poll_interval_seconds: number;
}

interface MailboxCheckpoint {
  uid_validity: number;
  last_uid: number;
  initialized: boolean;
  init_pending_uids?: number[];
  init_cutoff_utc?: string;
  init_watermark_uid?: number;
}

interface ImapCheckpoint {
  schema_version: 1;
  mailboxes: Record<string, MailboxCheckpoint>;
  next_mailbox_index?: number;
}

interface CandidateEmail {
  uid: number;
  externalId: string;
  entityKey: string;
  msg: IMAPMessageSummary;
}

const DEFAULT_IMAP_PORT = 993;
const MIN_IMAP_PORT = 1;
const MAX_IMAP_PORT = 65535;

const DEFAULT_MAILBOXES = ["INBOX"];
const MIN_MAILBOXES = 1;
const MAX_MAILBOXES = 10;

const DEFAULT_INITIAL_LOOKBACK_DAYS = 3;
const MIN_INITIAL_LOOKBACK_DAYS = 0;
const MAX_INITIAL_LOOKBACK_DAYS = 30;

const DEFAULT_MAX_INITIAL_MESSAGES_PER_MAILBOX = 30;
const MIN_MAX_INITIAL_MESSAGES_PER_MAILBOX = 1;
const MAX_MAX_INITIAL_MESSAGES_PER_MAILBOX = 100;

const DEFAULT_MAX_MESSAGES_PER_RUN = 30;
const MIN_MAX_MESSAGES_PER_RUN = 1;
const MAX_MAX_MESSAGES_PER_RUN = 100;

const DEFAULT_POLL_INTERVAL_SECONDS = 900;
const MIN_POLL_INTERVAL_SECONDS = 300;
const MAX_POLL_INTERVAL_SECONDS = 86400;

const SOFT_TIME_BUDGET_MS = 22000;
const CONTINUATION_DELAY_MS = 60000;

const FETCH_CHUNK_SIZE = 6;
const DEFAULT_MAX_BODY_BYTES = 32768;

const MAX_TITLE_BYTES = 512;
const MAX_BATCH_ENTRY_COUNT = 100;
const MAX_BATCH_EMIT_COUNT = 50;
// Keep a generous safety margin below host's 1.5 MiB (1572864 B) hard ceiling.
const SAFE_BATCH_MAX_BYTES = 1441792; // 1.375 MiB
const SAFE_SINGLE_ENTRY_MAX_BYTES = SAFE_BATCH_MAX_BYTES - 2;

const OBSERVED_STATE_RECEIVED = "received";
const KIND_MAIL_DIRECT = "mail.direct";
const KIND_MAIL_NEWSLETTER = "mail.newsletter";
const KIND_MAIL_AUTOMATED = "mail.automated";

const TEST_CONN_MAX_SUGGESTED_MAILBOXES = 8;

const MONTH_MAP: Record<string, number> = {
  jan: 0,
  feb: 1,
  mar: 2,
  apr: 3,
  may: 4,
  jun: 5,
  jul: 6,
  aug: 7,
  sep: 8,
  oct: 9,
  nov: 10,
  dec: 11,
};

const TZ_OFFSET_MINUTES: Record<string, number> = {
  gmt: 0,
  utc: 0,
  ut: 0,
  z: 0,
  est: -300,
  edt: -240,
  cst: -360,
  cdt: -300,
  mst: -420,
  mdt: -360,
  pst: -480,
  pdt: -420,
  cet: 60,
  cest: 120,
  jst: 540,
  ist: 330,
};

const AUTOMATED_LOCAL_PART_EXACT: Record<string, boolean> = {
  noreply: true,
  "no-reply": true,
  no_reply: true,
  "do-not-reply": true,
  donotreply: true,
  do_not_reply: true,
  notifications: true,
  notification: true,
  notify: true,
  "mailer-daemon": true,
  mailer_daemon: true,
  postmaster: true,
  automated: true,
  "auto-confirm": true,
  "auto-notify": true,
  autoreply: true,
  "auto-reply": true,
  bounce: true,
  bounces: true,
  daemon: true,
};

const AUTOMATED_LOCAL_PART_PREFIXES = [
  "noreply+",
  "noreply-",
  "noreply.",
  "noreply_",
  "no-reply+",
  "no-reply-",
  "no-reply.",
  "no-reply_",
  "do-not-reply+",
  "do-not-reply-",
  "donotreply+",
  "donotreply-",
  "notifications+",
  "notifications-",
  "notification+",
  "notification-",
  "mailer-daemon+",
  "mailer-daemon-",
  "bounces+",
  "bounce+",
];

// --- Null-prototype Map, UTF-8 & Go JSON Byte Helpers ---

function newNullProtoMap<T>(): Record<string, T> {
  return Object.create(null) as Record<string, T>;
}

function hasOwn(obj: Record<string, unknown>, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(obj, key);
}

function utf8UnitBytes(str: string, i: number): { bytes: number; step: number } {
  const c = str.charCodeAt(i);
  if (c <= 0x7f) return { bytes: 1, step: 1 };
  if (c <= 0x7ff) return { bytes: 2, step: 1 };
  if (c >= 0xd800 && c <= 0xdbff && i + 1 < str.length) {
    const next = str.charCodeAt(i + 1);
    if (next >= 0xdc00 && next <= 0xdfff) return { bytes: 4, step: 2 };
  }
  return { bytes: 3, step: 1 };
}

function utf8ByteLength(str: string): number {
  let total = 0;
  for (let i = 0; i < str.length; ) {
    const u = utf8UnitBytes(str, i);
    total += u.bytes;
    i += u.step;
  }
  return total;
}

function truncateUTF8Bytes(str: string, maxBytes: number, ellipsis: string): string {
  if (maxBytes <= 0) return "";
  if (str.length * 3 <= maxBytes) return str;
  if (utf8ByteLength(str) <= maxBytes) return str;
  const ellLen = utf8ByteLength(ellipsis);
  const useEllipsis = ellLen > 0 && maxBytes > ellLen;
  const budget = useEllipsis ? maxBytes - ellLen : maxBytes;
  let used = 0;
  let endIdx = 0;
  for (let i = 0; i < str.length; ) {
    const u = utf8UnitBytes(str, i);
    if (used + u.bytes > budget) break;
    used += u.bytes;
    endIdx = i + u.step;
    i += u.step;
  }
  return str.slice(0, endIdx) + (useEllipsis ? ellipsis : "");
}

// Compute exact UTF-8 byte length matching Go encoding/json.Marshal (which additionally
// escapes <, >, &, U+2028, and U+2029 as 6-byte \uXXXX sequences).
function goJSONEncodedStringBytes(str: string): number {
  let total = 2; // surrounding quotes
  for (let i = 0; i < str.length; ) {
    const c = str.charCodeAt(i);
    if (c === 0x22 || c === 0x5c || c === 0x08 || c === 0x0c || c === 0x0a || c === 0x0d || c === 0x09) {
      total += 2;
      i += 1;
    } else if (c < 0x20 || c === 0x3c || c === 0x3e || c === 0x26 || c === 0x2028 || c === 0x2029) {
      total += 6;
      i += 1;
    } else {
      const u = utf8UnitBytes(str, i);
      total += u.bytes;
      i += u.step;
    }
  }
  return total;
}

function serializedEntryBytes(entry: EntityBatchEntry): number {
  const jsonStr = JSON.stringify(entry);
  // Go encoding/json escapes <, >, &, U+2028, and U+2029 as 6-byte \uXXXX sequences.
  const goExpanded = jsonStr.replace(/[<>&\u2028\u2029]/g, "123456");
  if (!/[^\x00-\x7f]/.test(goExpanded)) {
    return goExpanded.length;
  }
  const nonAsciiOnly = goExpanded.replace(/[\x00-\x7f]+/g, "");
  return goExpanded.length - nonAsciiOnly.length + utf8ByteLength(nonAsciiOnly);
}

// Truncates str on UTF-8 code-point boundaries so its Go JSON-encoded form (including quotes)
// fits within maxJSONBytes.
function truncateForGoJSONBytes(str: string, maxJSONBytes: number, suffix: string): string {
  if (maxJSONBytes <= 2) return "";
  if (goJSONEncodedStringBytes(str) <= maxJSONBytes) return str;
  const suffixContentBytes = goJSONEncodedStringBytes(suffix) - 2;
  const useSuffix = suffixContentBytes > 0 && maxJSONBytes > 2 + suffixContentBytes;
  const budget = useSuffix ? maxJSONBytes - 2 - suffixContentBytes : maxJSONBytes - 2;

  let used = 0;
  let endIdx = 0;
  for (let i = 0; i < str.length; ) {
    const c = str.charCodeAt(i);
    let unitBytes: number;
    let step = 1;
    if (c === 0x22 || c === 0x5c || c === 0x08 || c === 0x0c || c === 0x0a || c === 0x0d || c === 0x09) {
      unitBytes = 2;
    } else if (c < 0x20 || c === 0x3c || c === 0x3e || c === 0x26 || c === 0x2028 || c === 0x2029) {
      unitBytes = 6;
    } else {
      const u = utf8UnitBytes(str, i);
      unitBytes = u.bytes;
      step = u.step;
    }
    if (used + unitBytes > budget) break;
    used += unitBytes;
    endIdx = i + step;
    i += step;
  }
  return str.slice(0, endIdx) + (useSuffix ? suffix : "");
}

function cleanSingleLine(raw: string): string {
  const len = raw.length;
  const parts: string[] = [];
  let segStart = -1;
  let needSpace = false;
  for (let i = 0; i < len; i++) {
    const c = raw.charCodeAt(i);
    if (c === 0x09 || c === 0x0a || c === 0x0d || c === 0x20 || c === 0xa0) {
      if (segStart !== -1) {
        parts.push(raw.slice(segStart, i));
        segStart = -1;
      }
      if (parts.length > 0) {
        needSpace = true;
      }
    } else if (c < 0x20 || c === 0x7f) {
      if (segStart !== -1) {
        parts.push(raw.slice(segStart, i));
        segStart = -1;
      }
    } else {
      if (needSpace) {
        parts.push(" ");
        needSpace = false;
      }
      if (segStart === -1) {
        segStart = i;
      }
    }
  }
  if (segStart !== -1) {
    parts.push(raw.slice(segStart, len));
  }
  return parts.join("");
}

function normalizeMultilineText(raw: string): string {
  if (!/[\x00-\x08\x0b-\x1f\x7f]/.test(raw)) {
    return raw;
  }
  return raw.replace(/\r\n?/g, "\n").replace(/[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]+/g, "");
}

// --- Configuration Parsing ---

function parseStrictIntConfig(
  raw: unknown,
  fieldName: string,
  defaultVal: number,
  minVal: number,
  maxVal: number
): number {
  if (raw === undefined || raw === null || raw === "") {
    return defaultVal;
  }
  let num: number;
  if (typeof raw === "number") {
    num = raw;
  } else if (typeof raw === "string" && /^-?\d+$/.test(raw.trim())) {
    num = Number(raw.trim());
  } else {
    throw new Error("配置项 " + fieldName + " 必须为整数");
  }
  if (!Number.isFinite(num) || Math.floor(num) !== num || num < minVal || num > maxVal) {
    throw new Error(
      "配置项 " + fieldName + " 超出有效范围（允许 " + minVal + ".." + maxVal + "）"
    );
  }
  return num;
}

function parseClampedMinIntConfig(
  raw: unknown,
  fieldName: string,
  defaultVal: number,
  minVal: number,
  maxVal: number
): number {
  if (raw === undefined || raw === null || raw === "") {
    return defaultVal;
  }
  let num: number;
  if (typeof raw === "number") {
    num = raw;
  } else if (typeof raw === "string" && /^-?\d+$/.test(raw.trim())) {
    num = Number(raw.trim());
  } else {
    throw new Error("配置项 " + fieldName + " 必须为整数");
  }
  if (!Number.isFinite(num) || Math.floor(num) !== num || num > maxVal) {
    throw new Error(
      "配置项 " + fieldName + " 超出有效范围（允许 " + minVal + ".." + maxVal + "）"
    );
  }
  return num < minVal ? minVal : num;
}

function parseMailboxesConfig(raw: unknown): string[] {
  if (raw === undefined || raw === null) {
    return DEFAULT_MAILBOXES.slice();
  }
  let rawItems: unknown[];
  if (Array.isArray(raw)) {
    rawItems = raw;
  } else if (typeof raw === "string") {
    const trimmed = raw.trim();
    if (trimmed === "") {
      return DEFAULT_MAILBOXES.slice();
    }
    rawItems = trimmed.split(/\r?\n/);
  } else {
    throw new Error("配置项 mailboxes 必须为文件夹名称数组");
  }

  const out: string[] = [];
  const seen = newNullProtoMap<boolean>();
  for (let i = 0; i < rawItems.length; i++) {
    const item = rawItems[i];
    if (typeof item !== "string") {
      throw new Error("配置项 mailboxes 中第 " + (i + 1) + " 项必须为字符串");
    }
    const name = item.trim();
    if (name === "") continue;
    for (let j = 0; j < name.length; j++) {
      const c = name.charCodeAt(j);
      if (c < 0x20 || c === 0x7f) {
        throw new Error("配置项 mailboxes 包含非法控制字符");
      }
    }
    if (!hasOwn(seen, name)) {
      seen[name] = true;
      out.push(name);
    }
  }
  if (out.length < MIN_MAILBOXES || out.length > MAX_MAILBOXES) {
    throw new Error(
      "配置项 mailboxes 数量需在 " + MIN_MAILBOXES + ".." + MAX_MAILBOXES + " 之间"
    );
  }
  return out;
}

function loadConfig(): PluginConfig {
  const rawHost = host.config.get("imap_host");
  if (typeof rawHost !== "string" || rawHost.trim() === "") {
    throw new Error("配置项 imap_host 不能为空，请填写 IMAP 服务器域名（如 imap.gmail.com）");
  }
  const imapHost = rawHost.trim().toLowerCase();

  const imapPort = parseStrictIntConfig(
    host.config.get("imap_port"),
    "imap_port",
    DEFAULT_IMAP_PORT,
    MIN_IMAP_PORT,
    MAX_IMAP_PORT
  );

  const rawUser = host.config.get("username");
  if (typeof rawUser !== "string" || rawUser.trim() === "") {
    throw new Error("配置项 username 不能为空，请填写邮箱登录账号");
  }
  const username = rawUser.trim();

  const mailboxes = parseMailboxesConfig(host.config.get("mailboxes"));

  const initialLookbackDays = parseStrictIntConfig(
    host.config.get("initial_lookback_days"),
    "initial_lookback_days",
    DEFAULT_INITIAL_LOOKBACK_DAYS,
    MIN_INITIAL_LOOKBACK_DAYS,
    MAX_INITIAL_LOOKBACK_DAYS
  );

  const maxInitialPerMailbox = parseStrictIntConfig(
    host.config.get("max_initial_messages_per_mailbox"),
    "max_initial_messages_per_mailbox",
    DEFAULT_MAX_INITIAL_MESSAGES_PER_MAILBOX,
    MIN_MAX_INITIAL_MESSAGES_PER_MAILBOX,
    MAX_MAX_INITIAL_MESSAGES_PER_MAILBOX
  );

  const maxMessagesPerRun = parseStrictIntConfig(
    host.config.get("max_messages_per_run"),
    "max_messages_per_run",
    DEFAULT_MAX_MESSAGES_PER_RUN,
    MIN_MAX_MESSAGES_PER_RUN,
    MAX_MAX_MESSAGES_PER_RUN
  );

  const rawGrouping = host.config.get("thread_grouping");
  let threadGrouping: ThreadGroupingMode = "single";
  if (rawGrouping !== undefined && rawGrouping !== null && rawGrouping !== "") {
    if (typeof rawGrouping !== "string") {
      throw new Error("配置项 thread_grouping 必须为 single 或 thread");
    }
    const g = rawGrouping.trim();
    if (g !== "single" && g !== "thread") {
      throw new Error("配置项 thread_grouping 仅支持 single 或 thread");
    }
    threadGrouping = g;
  }

  // Safely clamp legacy saved poll_interval_seconds < 300 up to MIN_POLL_INTERVAL_SECONDS.
  const pollIntervalSeconds = parseClampedMinIntConfig(
    host.config.get("poll_interval_seconds"),
    "poll_interval_seconds",
    DEFAULT_POLL_INTERVAL_SECONDS,
    MIN_POLL_INTERVAL_SECONDS,
    MAX_POLL_INTERVAL_SECONDS
  );

  return {
    imap_host: imapHost,
    imap_port: imapPort,
    username,
    mailboxes,
    initial_lookback_days: initialLookbackDays,
    max_initial_messages_per_mailbox: maxInitialPerMailbox,
    max_messages_per_run: maxMessagesPerRun,
    thread_grouping: threadGrouping,
    poll_interval_seconds: pollIntervalSeconds,
  };
}

// --- Checkpoint Schema v1 ---

function normalizeUniqueSortedUIDs(raw: unknown, maxLen: number): number[] {
  if (!Array.isArray(raw) || raw.length === 0) {
    return [];
  }
  const nums: number[] = [];
  for (let i = 0; i < raw.length; i++) {
    const v = raw[i];
    if (typeof v === "number" && Number.isFinite(v) && Math.floor(v) === v && v > 0) {
      nums.push(v);
    }
  }
  if (nums.length === 0) {
    return [];
  }
  nums.sort((a, b) => a - b);
  const out: number[] = [];
  for (let i = 0; i < nums.length && out.length < maxLen; i++) {
    if (i === 0 || nums[i] !== nums[i - 1]) {
      out.push(nums[i]);
    }
  }
  return out;
}

function cloneMailboxCheckpoint(v: MailboxCheckpoint): MailboxCheckpoint {
  const cp: MailboxCheckpoint = {
    uid_validity: v.uid_validity,
    last_uid: v.last_uid,
    initialized: v.initialized,
  };
  if (!v.initialized && Array.isArray(v.init_pending_uids) && v.init_pending_uids.length > 0) {
    cp.init_pending_uids = v.init_pending_uids.slice();
    if (typeof v.init_cutoff_utc === "string" && v.init_cutoff_utc.trim() !== "") {
      cp.init_cutoff_utc = v.init_cutoff_utc.trim();
    }
    if (
      typeof v.init_watermark_uid === "number" &&
      Number.isFinite(v.init_watermark_uid) &&
      Math.floor(v.init_watermark_uid) === v.init_watermark_uid &&
      v.init_watermark_uid >= 0
    ) {
      cp.init_watermark_uid = v.init_watermark_uid;
    }
  }
  return cp;
}

function parseCheckpoint(raw: unknown): ImapCheckpoint {
  const out: ImapCheckpoint = {
    schema_version: 1,
    mailboxes: newNullProtoMap<MailboxCheckpoint>(),
  };
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
    return out;
  }
  const obj = raw as Record<string, unknown>;
  if (obj["schema_version"] !== 1) {
    return out;
  }
  const rawNextIdx = obj["next_mailbox_index"];
  if (
    typeof rawNextIdx === "number" &&
    Number.isFinite(rawNextIdx) &&
    Math.floor(rawNextIdx) === rawNextIdx &&
    rawNextIdx >= 0
  ) {
    out.next_mailbox_index = rawNextIdx;
  }
  const rawBoxes = obj["mailboxes"];
  if (!rawBoxes || typeof rawBoxes !== "object" || Array.isArray(rawBoxes)) {
    return out;
  }
  const boxMap = rawBoxes as Record<string, unknown>;
  const keys = Object.keys(boxMap);
  for (let i = 0; i < keys.length; i++) {
    const mb = keys[i];
    const entry = boxMap[mb];
    if (!entry || typeof entry !== "object" || Array.isArray(entry)) {
      continue;
    }
    const rec = entry as Record<string, unknown>;
    const uv = rec["uid_validity"];
    const lu = rec["last_uid"];
    const init = rec["initialized"];
    if (
      typeof uv === "number" &&
      Number.isFinite(uv) &&
      Math.floor(uv) === uv &&
      uv > 0 &&
      typeof lu === "number" &&
      Number.isFinite(lu) &&
      Math.floor(lu) === lu &&
      lu >= 0 &&
      typeof init === "boolean"
    ) {
      const mbCP: MailboxCheckpoint = {
        uid_validity: uv,
        last_uid: lu,
        initialized: init,
      };
      if (!init) {
        const pending = normalizeUniqueSortedUIDs(
          rec["init_pending_uids"],
          MAX_MAX_INITIAL_MESSAGES_PER_MAILBOX
        );
        if (pending.length > 0) {
          mbCP.init_pending_uids = pending;
          const cutoff = rec["init_cutoff_utc"];
          if (typeof cutoff === "string" && cutoff.trim() !== "") {
            mbCP.init_cutoff_utc = cutoff.trim();
          }
          const wm = rec["init_watermark_uid"];
          if (typeof wm === "number" && Number.isFinite(wm) && Math.floor(wm) === wm && wm >= 0) {
            mbCP.init_watermark_uid = wm;
          }
        }
      }
      out.mailboxes[mb] = mbCP;
    }
  }
  return out;
}

function cloneCheckpointWithMailbox(
  cp: ImapCheckpoint,
  mailbox: string,
  nextMbCP: MailboxCheckpoint,
  nextMailboxIndex?: number
): ImapCheckpoint {
  const boxes = newNullProtoMap<MailboxCheckpoint>();
  const keys = Object.keys(cp.mailboxes);
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    boxes[k] = cloneMailboxCheckpoint(cp.mailboxes[k]);
  }
  boxes[mailbox] = cloneMailboxCheckpoint(nextMbCP);
  const out: ImapCheckpoint = {
    schema_version: 1,
    mailboxes: boxes,
  };
  if (typeof nextMailboxIndex === "number" && nextMailboxIndex >= 0) {
    out.next_mailbox_index = nextMailboxIndex;
  } else if (typeof cp.next_mailbox_index === "number" && cp.next_mailbox_index >= 0) {
    out.next_mailbox_index = cp.next_mailbox_index;
  }
  return out;
}

function serializeCheckpointPayload(cp: ImapCheckpoint): Record<string, unknown> {
  const boxes: Record<string, unknown> = Object.create(null) as Record<string, unknown>;
  const keys = Object.keys(cp.mailboxes).sort();
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    const v = cp.mailboxes[k];
    const rec: Record<string, unknown> = {
      uid_validity: v.uid_validity,
      last_uid: v.last_uid,
      initialized: v.initialized,
    };
    if (!v.initialized && Array.isArray(v.init_pending_uids) && v.init_pending_uids.length > 0) {
      rec["init_pending_uids"] = v.init_pending_uids.slice();
      if (typeof v.init_cutoff_utc === "string" && v.init_cutoff_utc !== "") {
        rec["init_cutoff_utc"] = v.init_cutoff_utc;
      }
      if (typeof v.init_watermark_uid === "number" && v.init_watermark_uid >= 0) {
        rec["init_watermark_uid"] = v.init_watermark_uid;
      }
    }
    boxes[k] = rec;
  }
  const out: Record<string, unknown> = {
    schema_version: 1,
    mailboxes: boxes,
  };
  if (typeof cp.next_mailbox_index === "number" && cp.next_mailbox_index >= 0) {
    out["next_mailbox_index"] = cp.next_mailbox_index;
  }
  return out;
}

function numberArraysEqual(a: number[] | undefined, b: number[] | undefined): boolean {
  const la = a ? a.length : 0;
  const lb = b ? b.length : 0;
  if (la !== lb) return false;
  for (let i = 0; i < la; i++) {
    if ((a as number[])[i] !== (b as number[])[i]) return false;
  }
  return true;
}

function mailboxCheckpointEqual(
  a: MailboxCheckpoint | undefined,
  b: MailboxCheckpoint
): boolean {
  if (!a) return false;
  if (
    a.uid_validity !== b.uid_validity ||
    a.last_uid !== b.last_uid ||
    a.initialized !== b.initialized
  ) {
    return false;
  }
  if (!a.initialized) {
    return (
      numberArraysEqual(a.init_pending_uids, b.init_pending_uids) &&
      (a.init_cutoff_utc || "") === (b.init_cutoff_utc || "") &&
      (a.init_watermark_uid ?? -1) === (b.init_watermark_uid ?? -1)
    );
  }
  return true;
}

// --- Date Parsing & Formatting ---

function pad2(n: number): string {
  return n < 10 ? "0" + String(n) : String(n);
}

function formatUTCDateYMD(ms: number): string {
  const d = new Date(ms);
  return (
    String(d.getUTCFullYear()) +
    "-" +
    pad2(d.getUTCMonth() + 1) +
    "-" +
    pad2(d.getUTCDate())
  );
}

function stripParenthesizedComments(raw: string): string {
  let depth = 0;
  const parts: string[] = [];
  let segStart = 0;
  for (let i = 0; i < raw.length; i++) {
    const ch = raw.charCodeAt(i);
    if (ch === 0x28) {
      // '('
      if (depth === 0 && i > segStart) {
        parts.push(raw.slice(segStart, i));
      }
      depth += 1;
    } else if (ch === 0x29) {
      // ')'
      if (depth > 0) {
        depth -= 1;
        if (depth === 0) {
          parts.push(" ");
          segStart = i + 1;
        }
      }
    }
  }
  if (depth === 0 && segStart < raw.length) {
    parts.push(raw.slice(segStart));
  }
  return parts.join("");
}

function isSaneTimestampMs(ms: number): boolean {
  if (!Number.isFinite(ms)) return false;
  // Valid range: 1970-01-01T00:00:00Z through 2100-12-31T23:59:59Z
  return ms >= 0 && ms <= 4133980799000;
}

function parseRFC5322DateMs(raw: string): number | null {
  const cleaned = cleanSingleLine(stripParenthesizedComments(raw));
  if (!cleaned) return null;

  // Match: [Day,] DD Mon YYYY HH:MM[:SS] [TZ]
  const m =
    /^(?:[A-Za-z]{3,9},?\s+)?(\d{1,2})\s+([A-Za-z]{3})\s+(\d{2,4})\s+(\d{1,2}):(\d{2})(?::(\d{2}))?(?:\s+([+-]\d{4}|[A-Za-z]{1,5}))?$/.exec(
      cleaned
    );
  if (m) {
    const day = Number(m[1]);
    const monKey = m[2].toLowerCase();
    const mon = hasOwn(MONTH_MAP, monKey) ? MONTH_MAP[monKey] : -1;
    let year = Number(m[3]);
    if (m[3].length === 2) {
      year = year >= 70 ? 1900 + year : 2000 + year;
    }
    const hour = Number(m[4]);
    const minute = Number(m[5]);
    const second = m[6] ? Number(m[6]) : 0;
    if (
      mon < 0 ||
      day < 1 ||
      day > 31 ||
      hour > 23 ||
      minute > 59 ||
      second > 60 ||
      year < 1970 ||
      year > 2100
    ) {
      return null;
    }

    let tzOffsetMin = 0;
    if (m[7]) {
      const tz = m[7];
      if (/^[+-]\d{4}$/.test(tz)) {
        const sign = tz.charCodeAt(0) === 0x2d ? -1 : 1;
        const tzH = Number(tz.slice(1, 3));
        const tzM = Number(tz.slice(3, 5));
        if (tzH > 23 || tzM > 59) return null;
        tzOffsetMin = sign * (tzH * 60 + tzM);
      } else {
        const tzLower = tz.toLowerCase();
        if (hasOwn(TZ_OFFSET_MINUTES, tzLower)) {
          tzOffsetMin = TZ_OFFSET_MINUTES[tzLower];
        } else {
          return null;
        }
      }
    }

    const clampedSec = second === 60 ? 59 : second;
    const utcMs = Date.UTC(year, mon, day, hour, minute, clampedSec) - tzOffsetMin * 60000;
    // Validate no calendar rollover (e.g. Feb 31 -> Mar 3)
    const check = new Date(Date.UTC(year, mon, day));
    if (
      check.getUTCFullYear() !== year ||
      check.getUTCMonth() !== mon ||
      check.getUTCDate() !== day
    ) {
      return null;
    }
    return isSaneTimestampMs(utcMs) ? utcMs : null;
  }

  // Fallback for ISO-8601 timestamps
  const isoMs = Date.parse(cleaned);
  return isSaneTimestampMs(isoMs) ? isoMs : null;
}

function resolveOccurredAt(msg: IMAPMessageSummary): string | undefined {
  if (msg.date && msg.date.trim() !== "") {
    const parsed = parseRFC5322DateMs(msg.date);
    if (parsed !== null) {
      return new Date(parsed).toISOString();
    }
  }
  if (msg.internal_date && msg.internal_date.trim() !== "") {
    const internalMs = parseRFC5322DateMs(msg.internal_date);
    if (internalMs !== null) {
      return new Date(internalMs).toISOString();
    }
  }
  return undefined;
}

// --- Address, Classification & Identity Helpers ---

function extractEmailAddress(formatted: string): string {
  const s = formatted.trim();
  if (!s) return "";
  const lt = s.lastIndexOf("<");
  const gt = s.lastIndexOf(">");
  if (lt >= 0 && gt > lt + 1) {
    return s.slice(lt + 1, gt).trim().toLowerCase();
  }
  return s.toLowerCase();
}

function getFirstFromAddress(msg: IMAPMessageSummary): string {
  if (!Array.isArray(msg.from) || msg.from.length === 0) {
    return "";
  }
  for (let i = 0; i < msg.from.length; i++) {
    const addr = extractEmailAddress(msg.from[i] || "");
    if (addr !== "") return addr;
  }
  return "";
}

function isAutomatedSenderAddress(addr: string): boolean {
  if (!addr) return false;
  const atIdx = addr.indexOf("@");
  const local = (atIdx > 0 ? addr.slice(0, atIdx) : addr).toLowerCase().trim();
  if (!local) return false;
  if (hasOwn(AUTOMATED_LOCAL_PART_EXACT, local)) {
    return true;
  }
  for (let i = 0; i < AUTOMATED_LOCAL_PART_PREFIXES.length; i++) {
    if (local.startsWith(AUTOMATED_LOCAL_PART_PREFIXES[i])) {
      return true;
    }
  }
  return false;
}

function classifyEmailKind(msg: IMAPMessageSummary): string {
  const hdrs = msg.headers || {
    list_id: "",
    list_unsubscribe: "",
    auto_submitted: "",
    precedence: "",
  };
  const listUnsub = (hdrs.list_unsubscribe || "").trim();
  const listId = (hdrs.list_id || "").trim();
  const precedence = (hdrs.precedence || "").trim().toLowerCase();
  const autoSubmitted = (hdrs.auto_submitted || "").trim().toLowerCase();

  // 1. Newsletter: List-Unsubscribe / List-Id / Precedence: list | bulk
  if (listUnsub !== "" || listId !== "" || precedence === "list" || precedence === "bulk") {
    return KIND_MAIL_NEWSLETTER;
  }

  // 2. Automated: Auto-Submitted (non-empty and != "no") / Precedence: auto_reply | junk / automated sender
  if (
    (autoSubmitted !== "" && autoSubmitted !== "no") ||
    precedence === "auto_reply" ||
    precedence === "auto-reply" ||
    precedence === "junk"
  ) {
    return KIND_MAIL_AUTOMATED;
  }

  const firstFrom = getFirstFromAddress(msg);
  if (isAutomatedSenderAddress(firstFrom)) {
    return KIND_MAIL_AUTOMATED;
  }

  // 3. Direct human mail
  return KIND_MAIL_DIRECT;
}

function computeExternalId(
  mailbox: string,
  uidValidity: number,
  msg: IMAPMessageSummary
): string {
  const messageId = (msg.message_id || "").trim();
  if (messageId !== "") {
    const internalDate = (msg.internal_date || "").trim();
    const firstFromAddr = getFirstFromAddress(msg);
    const seed =
      messageId.toLowerCase() + "\x00" + internalDate + "\x00" + firstFromAddr.toLowerCase();
    const digest = host.crypto.sha256(seed).slice(0, 32);
    return "mail:msg:" + digest;
  }
  const mbHash = host.crypto.sha256(mailbox).slice(0, 16);
  return "mail:uid:" + mbHash + ":" + String(uidValidity) + ":" + String(msg.uid);
}

function computeEntityKey(
  mode: ThreadGroupingMode,
  externalId: string,
  msg: IMAPMessageSummary
): string {
  if (mode === "single") {
    return externalId;
  }
  let rootId = "";
  if (Array.isArray(msg.references)) {
    for (let i = 0; i < msg.references.length; i++) {
      const ref = (msg.references[i] || "").trim();
      if (ref !== "") {
        rootId = ref;
        break;
      }
    }
  }
  if (!rootId && msg.in_reply_to) {
    rootId = msg.in_reply_to.trim();
  }
  if (!rootId && msg.message_id) {
    rootId = msg.message_id.trim();
  }
  if (!rootId) {
    return externalId;
  }
  const digest = host.crypto.sha256(rootId.toLowerCase()).slice(0, 32);
  return "mail:thread:" + digest;
}

// --- Safe Markdown Formatting & Escaping ---

function isAsciiAlphaCode(c: number): boolean {
  return (c >= 0x41 && c <= 0x5a) || (c >= 0x61 && c <= 0x7a);
}

function isHtmlTagNameCode(c: number): boolean {
  return isAsciiAlphaCode(c) || (c >= 0x30 && c <= 0x39) || c === 0x2d;
}

function isMarkdownWhitespaceCode(c: number): boolean {
  return c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d || c === 0x0c;
}

// Returns true when raw[ltIndex] == '<' begins a CommonMark raw HTML tag, closing tag,
// comment, declaration, or processing instruction (e.g. <img ...>, <svg>, </p>, <!--, <?),
// while leaving email autolinks (<alice_dev@example.com>), URI autolinks (<https://...>),
// and ordinary comparisons (a < b) untouched.
function isUnsafeHtmlTriggerAt(raw: string, ltIndex: number): boolean {
  const len = raw.length;
  if (ltIndex + 1 >= len) {
    return false;
  }
  const next = raw.charCodeAt(ltIndex + 1);
  if (next === 0x2f || next === 0x21 || next === 0x3f) {
    return true;
  }
  if (!isAsciiAlphaCode(next)) {
    return false;
  }
  let j = ltIndex + 2;
  while (j < len && isHtmlTagNameCode(raw.charCodeAt(j))) {
    j++;
  }
  if (j >= len) {
    return true;
  }
  const after = raw.charCodeAt(j);
  return isMarkdownWhitespaceCode(after) || after === 0x2f || after === 0x3e;
}

// Narrow linear O(N) Markdown neutralization aligned with rss-source's escapeRawMarkdownText:
// neutralizes CommonMark image triggers (![) and raw HTML tags (<img, <svg, </..., <!--, etc.)
// with backslash-parity safety so zero external <img> nodes can ever be rendered, while leaving
// URLs, email addresses, attachment names, '_', '~', '(', ')', standalone '!', and leading
// '-', '+', '=' untouched for direct copy-paste readability.
function neutralizeUnsafeMarkdown(raw: string): string {
  const len = raw.length;
  let parts: string[] | null = null;
  let segStart = 0;

  for (let i = 0; i < len; i++) {
    const c = raw.charCodeAt(i);
    const isImgTrigger = c === 0x21 && i + 1 < len && raw.charCodeAt(i + 1) === 0x5b;
    const isHtmlTrigger = !isImgTrigger && c === 0x3c && isUnsafeHtmlTriggerAt(raw, i);
    if (!isImgTrigger && !isHtmlTrigger) {
      continue;
    }

    let slashStart = i;
    while (slashStart > segStart && raw.charCodeAt(slashStart - 1) === 0x5c) {
      slashStart--;
    }
    if (!parts) parts = [];
    if (slashStart > segStart) {
      parts.push(raw.slice(segStart, slashStart));
    }
    if (i > slashStart) {
      const slashes = raw.slice(slashStart, i);
      parts.push(slashes, slashes);
    }
    if (isImgTrigger) {
      parts.push("\\!\\[");
      segStart = i + 2;
      i++;
    } else {
      parts.push("\\<");
      segStart = i + 1;
    }
  }

  if (!parts) return raw;
  if (segStart < len) parts.push(raw.slice(segStart));
  return parts.join("");
}

function escapeMarkdownInline(raw: string): string {
  return neutralizeUnsafeMarkdown(raw);
}

// Neutralizes untrusted plain-text email body against external Markdown images (![...])
// and raw HTML tags (<img ...>) without breaking URLs, addresses, or plain text copyability.
function escapeMarkdownBody(raw: string): string {
  return neutralizeUnsafeMarkdown(normalizeMultilineText(raw));
}

function formatByteSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return "未知大小";
  if (bytes < 1024) return String(Math.floor(bytes)) + " B";
  if (bytes < 1048576) return (bytes / 1024).toFixed(1) + " KiB";
  return (bytes / 1048576).toFixed(2) + " MiB";
}

function formatEmailMarkdown(
  mailbox: string,
  occurredAt: string | undefined,
  msg: IMAPMessageSummary
): string {
  const sections: string[] = [];

  // 1. Structured metadata header block
  const metaLines: string[] = [];
  if (Array.isArray(msg.from) && msg.from.length > 0) {
    metaLines.push("**发件人**：" + escapeMarkdownInline(cleanSingleLine(msg.from.join(", "))));
  } else {
    metaLines.push("**发件人**：（未知）");
  }
  if (Array.isArray(msg.to) && msg.to.length > 0) {
    metaLines.push("**收件人**：" + escapeMarkdownInline(cleanSingleLine(msg.to.join(", "))));
  }
  if (Array.isArray(msg.cc) && msg.cc.length > 0) {
    metaLines.push("**抄送**：" + escapeMarkdownInline(cleanSingleLine(msg.cc.join(", "))));
  }
  const displayTime = occurredAt || cleanSingleLine(msg.date || msg.internal_date || "");
  if (displayTime !== "") {
    metaLines.push("**时间**：" + escapeMarkdownInline(displayTime));
  }
  metaLines.push("**文件夹**：" + escapeMarkdownInline(cleanSingleLine(mailbox)));
  if (msg.body_source === "none" && msg.body_truncated) {
    metaLines.push("**提示**：正文已安全降级省略（邮件结构受限或正文超过宿主安全上限）");
  } else if (msg.body_truncated) {
    metaLines.push("**提示**：正文已按宿主安全上限截断");
  }
  sections.push(metaLines.join("\n"));

  // 2. Safe plain-text body
  const rawBody = typeof msg.body_text === "string" ? msg.body_text : "";
  const trimmedBody = rawBody.trim();
  if (trimmedBody !== "") {
    sections.push("---\n\n" + escapeMarkdownBody(trimmedBody));
  } else if (msg.body_source === "none" && msg.body_truncated) {
    sections.push("---\n\n（正文已安全降级省略，请在原邮箱客户端查看完整内容）");
  } else {
    sections.push("---\n\n（无纯文本正文）");
  }

  // 3. Read-only attachment metadata list
  if (Array.isArray(msg.attachments) && msg.attachments.length > 0) {
    const attLines: string[] = [];
    attLines.push("---");
    attLines.push("**附件清单（共 " + String(msg.attachments.length) + " 个）**");
    for (let i = 0; i < msg.attachments.length; i++) {
      const att = msg.attachments[i];
      const fname = escapeMarkdownInline(cleanSingleLine(att.filename || "未命名附件"));
      const ctype = escapeMarkdownInline(
        cleanSingleLine(att.content_type || "application/octet-stream")
      );
      const sz = formatByteSize(att.size);
      attLines.push("- " + fname + "（" + ctype + "，" + sz + "）");
    }
    attLines.push("");
    attLines.push("> PostPerch 仅同步附件清单，不自动下载邮件附件。");
    sections.push(attLines.join("\n"));
  }

  return sections.join("\n\n");
}

function buildEmitPayload(
  mailbox: string,
  uidValidity: number,
  cfg: PluginConfig,
  externalId: string,
  change: ObservationChange,
  msg: IMAPMessageSummary
): EntityEmitPayload {
  const cleanSubject = cleanSingleLine(msg.subject || "");
  const title =
    cleanSubject !== ""
      ? truncateUTF8Bytes(cleanSubject, MAX_TITLE_BYTES, "…")
      : "（无主题）";
  const kind = classifyEmailKind(msg);
  const occurredAt = resolveOccurredAt(msg);
  const content = formatEmailMarkdown(mailbox, occurredAt, msg);

  const metadata: Record<string, unknown> = {
    provider: "imap",
    mailbox,
    uid: msg.uid,
    uid_validity: uidValidity,
    message_id: msg.message_id || "",
    in_reply_to: msg.in_reply_to || "",
    from: Array.isArray(msg.from) ? msg.from : [],
    to: Array.isArray(msg.to) ? msg.to : [],
    cc: Array.isArray(msg.cc) ? msg.cc : [],
    body_source: msg.body_source || "none",
    body_truncated: Boolean(msg.body_truncated),
    attachment_count: Array.isArray(msg.attachments) ? msg.attachments.length : 0,
    thread_grouping: cfg.thread_grouping,
  };

  const emit: EntityEmitPayload = {
    external_id: externalId,
    change,
    kind,
    title,
    content,
    content_type: "text/markdown",
    metadata,
  };
  if (occurredAt) {
    emit.occurred_at = occurredAt;
  }
  return emit;
}

// Guarantees a single Entry fits strictly within SAFE_SINGLE_ENTRY_MAX_BYTES even under
// adversarial worst-case Markdown + Go JSON escaping expansion, returning both entry and exact size.
function fitEntryToByteBudget(
  entry: EntityBatchEntry,
  maxBytes: number
): { entry: EntityBatchEntry; bytes: number } {
  const initialSize = serializedEntryBytes(entry);
  if (initialSize <= maxBytes || !entry.emit) {
    return { entry, bytes: initialSize };
  }

  const truncSuffix = "\n\n…（正文经安全转义后超出单批字节上限已截断）";
  const currentContentJSONBytes = goJSONEncodedStringBytes(entry.emit.content);
  const overheadBytes = initialSize - currentContentJSONBytes;
  const contentBudget = maxBytes - overheadBytes;

  if (contentBudget > goJSONEncodedStringBytes(truncSuffix) + 64) {
    const trimmedContent = truncateForGoJSONBytes(entry.emit.content, contentBudget, truncSuffix);
    const candidate: EntityBatchEntry = {
      entity_key: entry.entity_key,
      observed: entry.observed,
      emit: {
        external_id: entry.emit.external_id,
        change: entry.emit.change,
        kind: entry.emit.kind,
        title: entry.emit.title,
        content: trimmedContent,
        content_type: entry.emit.content_type,
        occurred_at: entry.emit.occurred_at,
        metadata: entry.emit.metadata,
      },
    };
    if (entry.expect) {
      candidate.expect = entry.expect;
    }
    const candSize = serializedEntryBytes(candidate);
    if (candSize <= maxBytes) {
      return { entry: candidate, bytes: candSize };
    }
  }

  // Defensive fallback: strip non-essential metadata arrays and re-truncate content to fit.
  const minimalMeta: Record<string, unknown> = {
    provider: "imap",
    mailbox: entry.emit.metadata["mailbox"],
    uid: entry.emit.metadata["uid"],
    uid_validity: entry.emit.metadata["uid_validity"],
    content_truncated_for_batch_budget: true,
  };
  const fallbackEmit: EntityEmitPayload = {
    external_id: entry.emit.external_id,
    change: entry.emit.change,
    kind: entry.emit.kind,
    title: truncateUTF8Bytes(entry.emit.title, MAX_TITLE_BYTES, "…"),
    content: "",
    content_type: entry.emit.content_type,
    metadata: minimalMeta,
  };
  if (entry.emit.occurred_at) {
    fallbackEmit.occurred_at = entry.emit.occurred_at;
  }
  const skeleton: EntityBatchEntry = {
    entity_key: entry.entity_key,
    observed: entry.observed,
    emit: fallbackEmit,
  };
  if (entry.expect) {
    skeleton.expect = entry.expect;
  }
  const skeletonSize = serializedEntryBytes(skeleton);
  const remBudget = maxBytes - (skeletonSize - 2);
  if (remBudget > 2) {
    fallbackEmit.content = truncateForGoJSONBytes(entry.emit.content, remBudget, truncSuffix);
  }
  return { entry: skeleton, bytes: serializedEntryBytes(skeleton) };
}

// --- Error Formatting & Chinese Diagnostics ---

function isIMAPAuthError(raw: string, lower: string): boolean {
  return (
    lower.indexOf("authenticationfailed") >= 0 ||
    lower.indexOf("authentication failed") >= 0 ||
    lower.indexOf("invalid credentials") >= 0 ||
    lower.indexOf("login failed") >= 0 ||
    raw.indexOf("IMAP LOGIN 认证失败") >= 0 ||
    raw.indexOf("IMAP AUTHENTICATE PLAIN 认证失败") >= 0
  );
}

function formatImapError(
  err: unknown,
  cfg: PluginConfig,
  preserveHostAuthError = false
): unknown {
  const raw = err instanceof Error ? err.message : String(err);
  const lower = raw.toLowerCase();

  // 1. Preserve original host error object verbatim for lifecycle, credential-endpoint rebind,
  //    missing secret, read-limit, and (in sync) auth-failure errors so Go's errors.Is() sentinel
  //    checks stay intact.
  if (
    raw.indexOf("IMAP 服务器端点已变更") >= 0 ||
    lower.indexOf("credential endpoint binding mismatch") >= 0 ||
    raw.indexOf("尚未配置") >= 0 ||
    raw.indexOf("凭据为空") >= 0 ||
    lower.indexOf("run expired") >= 0 ||
    lower.indexOf("instance closed") >= 0 ||
    lower.indexOf("read byte limit exceeded") >= 0 ||
    (preserveHostAuthError && isIMAPAuthError(raw, lower))
  ) {
    return err;
  }

  // 2. HTTP / HTTPS proxy CONNECT 403 / 405 rejection on port 993 (or custom IMAP port).
  if (
    raw.indexOf("CONNECT 隧道") >= 0 ||
    (lower.indexOf("connect") >= 0 &&
      (lower.indexOf("403") >= 0 || lower.indexOf("405") >= 0))
  ) {
    if (raw.indexOf("SOCKS5") >= 0 || raw.indexOf("TUN") >= 0) {
      return err;
    }
    return new Error(
      "HTTP 代理拒绝建立到 " +
        cfg.imap_host +
        ":" +
        String(cfg.imap_port) +
        " 的 CONNECT 隧道，多数 HTTP 代理仅放行 443 端口，建议改用 SOCKS5 代理或开启 TUN 模式。原始错误：" +
        raw
    );
  }

  // 3. Proxy 407 authentication error.
  if (lower.indexOf("407") >= 0 && lower.indexOf("proxy") >= 0) {
    return new Error("代理服务器要求认证（HTTP 407），请检查本地代理配置。原始错误：" + raw);
  }

  // 4. IMAP authentication failures (Gmail 2SV App Password / QQ & 163 Auth Code guidance).
  if (isIMAPAuthError(raw, lower)) {
    return new Error(
      "IMAP 登录认证失败：请确认账号与专用密码/授权码是否正确（Gmail 需先开启两步验证 2SV 并使用 16 位应用专用密码；QQ/163/126 邮箱请使用 IMAP 客户端授权码而非网页登录密码；暂不支持 Outlook.com / Microsoft 365 OAuth2）。原始错误：" +
        raw
    );
  }

  // Preserve original error object for all other host errors.
  return err;
}

function isMailboxMissingError(errMsg: string): boolean {
  const lower = errMsg.toLowerCase();
  return (
    lower.indexOf("nonexistent") >= 0 ||
    lower.indexOf("doesn't exist") >= 0 ||
    lower.indexOf("does not exist") >= 0 ||
    lower.indexOf("no such mailbox") >= 0 ||
    lower.indexOf("unknown mailbox") >= 0 ||
    lower.indexOf("mailbox not found") >= 0 ||
    lower.indexOf("trycreate") >= 0 ||
    lower.indexOf("select") >= 0 ||
    lower.indexOf("examine") >= 0
  );
}

// --- Exported Hook: testConnection (strictly read-only) ---

export async function testConnection(): Promise<Record<string, unknown>> {
  const cfg = loadConfig();

  // 1. List available mailboxes first (read-only LIST) so missing-mailbox diagnostics can suggest names.
  let availableMailboxes: IMAPMailboxInfo[];
  try {
    availableMailboxes = host.imap.listMailboxes() as IMAPMailboxInfo[];
  } catch (err) {
    throw formatImapError(err, cfg);
  }

  const availableNames: string[] = [];
  const availableSet = newNullProtoMap<boolean>();
  if (Array.isArray(availableMailboxes)) {
    for (let i = 0; i < availableMailboxes.length; i++) {
      const name = (availableMailboxes[i] && availableMailboxes[i].name) || "";
      if (name !== "" && !hasOwn(availableSet, name)) {
        availableSet[name] = true;
        availableNames.push(name);
      }
    }
  }

  // 2. Verify every configured mailbox via read-only EXAMINE + watermark check (omit after_uid & since_date).
  const checkedSummaries: Array<Record<string, unknown>> = [];
  const summaryParts: string[] = [];

  for (let i = 0; i < cfg.mailboxes.length; i++) {
    const mb = cfg.mailboxes[i];
    let pollRes: IMAPPollResult;
    try {
      pollRes = host.imap.poll({
        mailbox: mb,
        limit: 1,
      }) as IMAPPollResult;
    } catch (err) {
      const formatted = formatImapError(err, cfg);
      const msg = formatted instanceof Error ? formatted.message : String(formatted);
      const lowerMsg = msg.toLowerCase();
      const isLifecycleOrBindingErr =
        msg.indexOf("IMAP 服务器端点已变更") >= 0 ||
        lowerMsg.indexOf("run expired") >= 0 ||
        lowerMsg.indexOf("instance closed") >= 0;
      const missingInList =
        availableNames.length > 0 &&
        !hasOwn(availableSet, mb) &&
        !(mb.toUpperCase() === "INBOX" && hasOwn(availableSet, "INBOX"));
      if (!isLifecycleOrBindingErr && (missingInList || isMailboxMissingError(msg))) {
        const sample = availableNames.slice(0, TEST_CONN_MAX_SUGGESTED_MAILBOXES);
        let hint = "";
        if (sample.length > 0) {
          hint =
            "；服务端可用文件夹参考：" +
            sample.join("、") +
            (availableNames.length > sample.length
              ? " 等共 " + String(availableNames.length) + " 个"
              : "");
        }
        throw new Error("文件夹「" + mb + "」不存在或无法只读打开：" + msg + hint);
      }
      throw formatted;
    }

    checkedSummaries.push({
      mailbox: mb,
      uid_validity: pollRes.uid_validity,
      exists: pollRes.exists,
      watermark_uid: pollRes.watermark_uid,
    });
    summaryParts.push(
      mb + "（共 " + String(pollRes.exists) + " 封，UIDVALIDITY=" + String(pollRes.uid_validity) + "）"
    );
  }

  const summary =
    "已连接 " +
    cfg.imap_host +
    ":" +
    String(cfg.imap_port) +
    "（已校验 " +
    String(checkedSummaries.length) +
    " 个文件夹：" +
    summaryParts.join("；") +
    "；只读 EXAMINE 模式，不会修改远端已读状态）";

  return {
    ok: true,
    mailboxes_checked: checkedSummaries,
    available_mailbox_count: availableNames.length,
    message: summary,
  };
}

// --- Exported Hook: sync ---

function buildInitPollOptions(
  mailbox: string,
  limit: number,
  lookbackDays: number,
  cutoffMs: number
): IMAPPollOptions {
  // MUST omit after_uid in initialization mode (and omit since_date when initial_lookback_days == 0).
  const opts: IMAPPollOptions = {
    mailbox,
    limit,
  };
  if (lookbackDays > 0) {
    // Pad IMAP SINCE by 1 day earlier so server-local timezone differences (UTC-12..UTC+14)
    // never drop messages inside the UTC lookback window; exact cutoffMs filtering happens below.
    opts.since_date = formatUTCDateYMD(cutoffMs - 86400000);
  }
  return opts;
}

function isIMAPReadLimitError(err: unknown): boolean {
  const raw = err instanceof Error ? err.message : String(err);
  const lower = raw.toLowerCase();
  return (
    lower.indexOf("read byte limit exceeded") >= 0 ||
    lower.indexOf("response_too_large") >= 0
  );
}

export async function sync(ctx?: SyncContext): Promise<Record<string, unknown>> {
  const runStartMs = Date.now();
  const cfg = loadConfig();

  let currentRev =
    ctx && typeof ctx.revision === "number" && Number.isFinite(ctx.revision) && ctx.revision >= 0
      ? Math.floor(ctx.revision)
      : 0;

  let curCP = parseCheckpoint(ctx ? ctx.checkpoint : null);
  let totalCommitted = 0;
  let totalDeduplicated = 0;
  let totalObservedUpdated = 0;
  let totalFetchedMessages = 0;
  let totalBatches = 0;
  let maxBatchBytes = 0;
  let runProgressed = false;
  let needsContinuation = false;

  const isSoftBudgetExceeded = (): boolean => Date.now() - runStartMs >= SOFT_TIME_BUDGET_MS;

  const commitBatchAtomic = (
    entries: EntityBatchEntry[],
    mailbox: string,
    nextMbCP: MailboxCheckpoint,
    nextMailboxIdx?: number
  ): void => {
    const nextCP = cloneCheckpointWithMailbox(curCP, mailbox, nextMbCP, nextMailboxIdx);
    const res = host.commitBatch(entries, serializeCheckpointPayload(nextCP), {
      expected_revision: currentRev,
    }) as CommitBatchResult;
    currentRev = res.revision;
    totalCommitted += res.committed;
    totalDeduplicated += res.deduplicated || 0;
    totalObservedUpdated += res.observed_updated || 0;
    totalBatches += 1;
    runProgressed = true;
    curCP = nextCP;
  };

  const mailboxCount = cfg.mailboxes.length;
  const startIdx =
    mailboxCount > 1 && typeof curCP.next_mailbox_index === "number"
      ? curCP.next_mailbox_index % mailboxCount
      : 0;

  for (let step = 0; step < mailboxCount; step++) {
    const mbIdx = (startIdx + step) % mailboxCount;
    const mailbox = cfg.mailboxes[mbIdx];
    const nextRRIdx = mailboxCount > 1 ? (mbIdx + 1) % mailboxCount : undefined;

    if (isSoftBudgetExceeded()) {
      needsContinuation = true;
      break;
    }

    const remainingRunBudgetAtStart = cfg.max_messages_per_run - totalFetchedMessages;
    if (remainingRunBudgetAtStart <= 0) {
      needsContinuation = true;
      break;
    }

    const prevMbCP = hasOwn(curCP.mailboxes, mailbox) ? curCP.mailboxes[mailbox] : undefined;
    const hasResumableInit = Boolean(
      prevMbCP &&
        !prevMbCP.initialized &&
        prevMbCP.uid_validity > 0 &&
        Array.isArray(prevMbCP.init_pending_uids) &&
        prevMbCP.init_pending_uids.length > 0
    );

    let inInitPhase = false;
    let activeUidValidity = 0;
    let trackedLastUID = 0;
    let pendingInitUIDs: number[] = [];
    let initWatermarkUID = 0;
    let initCutoffISO: string | undefined = undefined;
    let initCutoffMs: number | null = null;

    let incUIDs: number[] = [];
    let incWatermarkUID = 0;
    let hitReadLimitOnPoll = false;

    const runFreshInitPoll = (): boolean => {
      const freshCutoffMs =
        cfg.initial_lookback_days > 0
          ? runStartMs - cfg.initial_lookback_days * 86400000
          : null;
      const freshCutoffISO =
        freshCutoffMs !== null ? new Date(freshCutoffMs).toISOString() : undefined;

      // R1: ALWAYS pass full max_initial_messages_per_mailbox (never shrink by remainingRunBudget).
      let initPoll: IMAPPollResult;
      try {
        initPoll = host.imap.poll(
          buildInitPollOptions(
            mailbox,
            cfg.max_initial_messages_per_mailbox,
            cfg.initial_lookback_days,
            freshCutoffMs || 0
          )
        ) as IMAPPollResult;
      } catch (err) {
        if (isIMAPReadLimitError(err) && runProgressed) {
          host.log(
            "warn",
            "imap-source: hit 6 MiB read limit during init poll for " +
              mailbox +
              " after making progress; scheduling continuation"
          );
          hitReadLimitOnPoll = true;
          needsContinuation = true;
          return false;
        }
        throw formatImapError(err, cfg, true);
      }

      const sortedInitUIDs = normalizeUniqueSortedUIDs(
        initPoll.uids,
        MAX_MAX_INITIAL_MESSAGES_PER_MAILBOX
      );
      if (sortedInitUIDs.length === 0) {
        // Empty mailbox, initial_lookback_days == 0, or empty lookback window: finalize immediately.
        const doneCP: MailboxCheckpoint = {
          uid_validity: initPoll.uid_validity,
          last_uid: initPoll.watermark_uid,
          initialized: true,
        };
        if (!mailboxCheckpointEqual(curCP.mailboxes[mailbox], doneCP)) {
          commitBatchAtomic([], mailbox, doneCP, nextRRIdx);
        }
        return false;
      }

      inInitPhase = true;
      activeUidValidity = initPoll.uid_validity;
      trackedLastUID = 0;
      pendingInitUIDs = sortedInitUIDs;
      initWatermarkUID = initPoll.watermark_uid;
      initCutoffISO = freshCutoffISO;
      initCutoffMs = freshCutoffMs;
      return true;
    };

    let shouldProcessQueue = true;

    if (hasResumableInit) {
      const resumable = prevMbCP as MailboxCheckpoint;
      // Lightweight UIDVALIDITY verification (omit after_uid & since_date -> EXAMINE only).
      let checkPoll: IMAPPollResult;
      try {
        checkPoll = host.imap.poll({ mailbox, limit: 1 }) as IMAPPollResult;
      } catch (err) {
        if (isIMAPReadLimitError(err) && runProgressed) {
          host.log(
            "warn",
            "imap-source: hit 6 MiB read limit verifying UIDVALIDITY for " +
              mailbox +
              "; scheduling continuation"
          );
          needsContinuation = true;
          break;
        }
        throw formatImapError(err, cfg, true);
      }

      if (checkPoll.uid_validity !== resumable.uid_validity) {
        host.log(
          "warn",
          "imap-source: UIDVALIDITY changed while resuming init for " +
            mailbox +
            " (" +
            String(resumable.uid_validity) +
            " -> " +
            String(checkPoll.uid_validity) +
            "); restarting initialization"
        );
        shouldProcessQueue = runFreshInitPoll();
      } else {
        inInitPhase = true;
        activeUidValidity = resumable.uid_validity;
        trackedLastUID = resumable.last_uid;
        pendingInitUIDs = (resumable.init_pending_uids as number[]).slice();
        initWatermarkUID =
          typeof resumable.init_watermark_uid === "number"
            ? resumable.init_watermark_uid
            : resumable.last_uid;
        initCutoffISO = resumable.init_cutoff_utc;
        initCutoffMs = initCutoffISO ? parseRFC5322DateMs(initCutoffISO) : null;
      }
    } else if (!prevMbCP || !prevMbCP.initialized || prevMbCP.uid_validity <= 0) {
      shouldProcessQueue = runFreshInitPoll();
    } else {
      // Incremental mode: MUST explicitly pass after_uid (including explicit 0 after empty-mailbox init).
      let incPoll: IMAPPollResult;
      try {
        incPoll = host.imap.poll({
          mailbox,
          after_uid: prevMbCP.last_uid,
          limit: remainingRunBudgetAtStart,
        }) as IMAPPollResult;
      } catch (err) {
        if (isIMAPReadLimitError(err) && runProgressed) {
          host.log(
            "warn",
            "imap-source: hit 6 MiB read limit during incremental poll for " +
              mailbox +
              "; scheduling continuation"
          );
          needsContinuation = true;
          break;
        }
        throw formatImapError(err, cfg, true);
      }

      if (incPoll.uid_validity !== prevMbCP.uid_validity) {
        host.log(
          "warn",
          "imap-source: UIDVALIDITY changed for mailbox " +
            mailbox +
            " (" +
            String(prevMbCP.uid_validity) +
            " -> " +
            String(incPoll.uid_validity) +
            "); resetting checkpoint and re-initializing"
        );
        shouldProcessQueue = runFreshInitPoll();
      } else {
        inInitPhase = false;
        activeUidValidity = incPoll.uid_validity;
        trackedLastUID = prevMbCP.last_uid;
        incUIDs = normalizeUniqueSortedUIDs(incPoll.uids, MAX_MAX_MESSAGES_PER_RUN);
        incWatermarkUID = incPoll.watermark_uid;
        if (incPoll.truncated) {
          needsContinuation = true;
        }
      }
    }

    if (hitReadLimitOnPoll) {
      break;
    }
    if (!shouldProcessQueue) {
      continue;
    }

    const buildMailboxCPAfterUID = (
      cutoffUID: number,
      isFinalIncrementalChunk: boolean
    ): { cp: MailboxCheckpoint; nextPending: number[] } => {
      if (inInitPhase) {
        const remPending = pendingInitUIDs.filter((u) => u > cutoffUID);
        if (remPending.length > 0) {
          const cp: MailboxCheckpoint = {
            uid_validity: activeUidValidity,
            last_uid: Math.max(trackedLastUID, cutoffUID),
            initialized: false,
            init_pending_uids: remPending,
            init_watermark_uid: initWatermarkUID,
          };
          if (initCutoffISO) {
            cp.init_cutoff_utc = initCutoffISO;
          }
          return { cp, nextPending: remPending };
        }
        return {
          cp: {
            uid_validity: activeUidValidity,
            last_uid: Math.max(trackedLastUID, cutoffUID, initWatermarkUID),
            initialized: true,
          },
          nextPending: [],
        };
      }
      const nextLast = isFinalIncrementalChunk
        ? Math.max(trackedLastUID, cutoffUID, incWatermarkUID)
        : Math.max(trackedLastUID, cutoffUID);
      return {
        cp: {
          uid_validity: activeUidValidity,
          last_uid: nextLast,
          initialized: true,
        },
        nextPending: [],
      };
    };

    let mailboxAbortedEarly = false;
    let uidValidityRotatedMidSync = false;
    let incOffset = 0;

    // Fetch in small R3-safe chunks (<= FETCH_CHUNK_SIZE = 6 UIDs per fetchMessages call)
    // so large 450-512 KiB messages always make durable prefix progress well below 6 MiB.
    while (true) {
      const queueLen = inInitPhase ? pendingInitUIDs.length : incUIDs.length - incOffset;
      if (queueLen <= 0) {
        break;
      }

      if (isSoftBudgetExceeded()) {
        needsContinuation = true;
        mailboxAbortedEarly = true;
        break;
      }

      const remRunBudget = cfg.max_messages_per_run - totalFetchedMessages;
      if (remRunBudget <= 0) {
        needsContinuation = true;
        mailboxAbortedEarly = true;
        break;
      }

      const chunkSize = Math.min(FETCH_CHUNK_SIZE, remRunBudget, queueLen);
      const chunkUIDs = inInitPhase
        ? pendingInitUIDs.slice(0, chunkSize)
        : incUIDs.slice(incOffset, incOffset + chunkSize);
      const isLastChunkOfInc = !inInitPhase && incOffset + chunkUIDs.length >= incUIDs.length;

      let fetchRes: IMAPFetchResult;
      try {
        fetchRes = host.imap.fetchMessages({
          mailbox,
          uids: chunkUIDs,
          max_body_bytes: DEFAULT_MAX_BODY_BYTES,
        }) as IMAPFetchResult;
      } catch (err) {
        if (isIMAPReadLimitError(err) && runProgressed) {
          host.log(
            "warn",
            "imap-source: hit 6 MiB read limit while fetching " +
              mailbox +
              " after advancing prefix; scheduling continuation"
          );
          needsContinuation = true;
          mailboxAbortedEarly = true;
          break;
        }
        throw formatImapError(err, cfg, true);
      }

      if (fetchRes.uid_validity !== activeUidValidity) {
        host.log(
          "warn",
          "imap-source: UIDVALIDITY rotated mid-sync for mailbox " +
            mailbox +
            " (" +
            String(activeUidValidity) +
            " -> " +
            String(fetchRes.uid_validity) +
            "); scheduling continuation"
        );
        needsContinuation = true;
        mailboxAbortedEarly = true;
        uidValidityRotatedMidSync = true;
        break;
      }

      totalFetchedMessages += chunkUIDs.length;
      if (!inInitPhase) {
        incOffset += chunkUIDs.length;
      }

      const fetchedMsgs: IMAPMessageSummary[] = Array.isArray(fetchRes.messages)
        ? fetchRes.messages.slice().sort((a, b) => a.uid - b.uid)
        : [];

      // Filter by exact locked UTC cutoff during initialization (including resumed init_pending_uids).
      const candidates: CandidateEmail[] = [];
      let chunkMaxSeenUID = chunkUIDs[chunkUIDs.length - 1];
      for (let i = 0; i < fetchedMsgs.length; i++) {
        const msg = fetchedMsgs[i];
        if (msg.uid > chunkMaxSeenUID) {
          chunkMaxSeenUID = msg.uid;
        }
        if (inInitPhase && initCutoffMs !== null) {
          const internalMs = parseRFC5322DateMs(msg.internal_date || "");
          if (internalMs !== null && internalMs < initCutoffMs) {
            continue;
          }
        }
        const externalId = computeExternalId(mailbox, activeUidValidity, msg);
        const entityKey = computeEntityKey(cfg.thread_grouping, externalId, msg);
        candidates.push({
          uid: msg.uid,
          externalId,
          entityKey,
          msg,
        });
      }

      // Deterministic R6 + R4 commit loop:
      // - At most 1 observation per entity_key within any single commitBatch call;
      // - Before constructing each batch, call host.entities.lookup(keys) to read real DB state;
      // - Dynamically split by actual Go encoding/json UTF-8 byte length (< 1.5 MiB with headroom).
      let cursor = 0;
      while (cursor < candidates.length) {
        if (isSoftBudgetExceeded()) {
          needsContinuation = true;
          mailboxAbortedEarly = true;
          break;
        }

        const sliceCands: CandidateEmail[] = [];
        const sliceEntityKeys: string[] = [];
        const seenEK = newNullProtoMap<boolean>();
        const seenExt = newNullProtoMap<boolean>();

        for (let idx = cursor; idx < candidates.length; idx++) {
          const cand = candidates[idx];
          if (
            sliceCands.length >= MAX_BATCH_EMIT_COUNT ||
            hasOwn(seenEK, cand.entityKey) ||
            hasOwn(seenExt, cand.externalId)
          ) {
            break;
          }
          seenEK[cand.entityKey] = true;
          seenExt[cand.externalId] = true;
          sliceCands.push(cand);
          sliceEntityKeys.push(cand.entityKey);
        }

        const existingMap =
          sliceEntityKeys.length > 0
            ? (host.entities.lookup(sliceEntityKeys) as Record<string, EntityLookupSnapshot>)
            : newNullProtoMap<EntityLookupSnapshot>();

        const batchEntries: EntityBatchEntry[] = [];
        let batchBytes = 2; // "[]"
        let batchEmitCount = 0;
        let consumed = 0;
        let batchPrefixLastUID = trackedLastUID;

        for (let sIdx = 0; sIdx < sliceCands.length; sIdx++) {
          const cand = sliceCands[sIdx];
          const existing = hasOwn(existingMap, cand.entityKey)
            ? existingMap[cand.entityKey]
            : null;

          let entry: EntityBatchEntry | null = null;
          if (cfg.thread_grouping === "single") {
            if (existing) {
              consumed += 1;
              if (cand.uid > batchPrefixLastUID) {
                batchPrefixLastUID = cand.uid;
              }
              continue;
            }
            entry = {
              entity_key: cand.entityKey,
              observed: { state: OBSERVED_STATE_RECEIVED, hash: cand.externalId },
              expect: { exists: false },
              emit: buildEmitPayload(
                mailbox,
                activeUidValidity,
                cfg,
                cand.externalId,
                "created",
                cand.msg
              ),
            };
          } else {
            if (!existing) {
              entry = {
                entity_key: cand.entityKey,
                observed: { state: OBSERVED_STATE_RECEIVED, hash: cand.externalId },
                expect: { exists: false },
                emit: buildEmitPayload(
                  mailbox,
                  activeUidValidity,
                  cfg,
                  cand.externalId,
                  "created",
                  cand.msg
                ),
              };
            } else if (existing.hash === cand.externalId) {
              consumed += 1;
              if (cand.uid > batchPrefixLastUID) {
                batchPrefixLastUID = cand.uid;
              }
              continue;
            } else {
              entry = {
                entity_key: cand.entityKey,
                observed: { state: OBSERVED_STATE_RECEIVED, hash: cand.externalId },
                expect: {
                  exists: true,
                  state: existing.state,
                  hash: existing.hash,
                  seq: existing.seq,
                },
                emit: buildEmitPayload(
                  mailbox,
                  activeUidValidity,
                  cfg,
                  cand.externalId,
                  "update",
                  cand.msg
                ),
              };
            }
          }

          const fitted = fitEntryToByteBudget(entry, SAFE_SINGLE_ENTRY_MAX_BYTES);
          const safeEntry = fitted.entry;
          const entryBytes = fitted.bytes;
          const addedBytes = (batchEntries.length === 0 ? 0 : 1) + entryBytes;

          if (
            batchEntries.length > 0 &&
            (batchEntries.length >= MAX_BATCH_ENTRY_COUNT ||
              batchEmitCount >= MAX_BATCH_EMIT_COUNT ||
              batchBytes + addedBytes > SAFE_BATCH_MAX_BYTES)
          ) {
            break;
          }

          batchEntries.push(safeEntry);
          batchEmitCount += 1;
          batchBytes += addedBytes;
          consumed += 1;
          if (cand.uid > batchPrefixLastUID) {
            batchPrefixLastUID = cand.uid;
          }
        }

        const isLastSubBatchOfChunk = cursor + consumed >= candidates.length;
        const prefixCutoffUID = isLastSubBatchOfChunk
          ? Math.max(batchPrefixLastUID, chunkMaxSeenUID)
          : batchPrefixLastUID;

        const nextState = buildMailboxCPAfterUID(
          prefixCutoffUID,
          isLastChunkOfInc && isLastSubBatchOfChunk
        );

        if (batchEntries.length > 0) {
          if (batchBytes > maxBatchBytes) {
            maxBatchBytes = batchBytes;
          }
          commitBatchAtomic(batchEntries, mailbox, nextState.cp, nextRRIdx);
          trackedLastUID = nextState.cp.last_uid;
          if (inInitPhase) {
            pendingInitUIDs = nextState.nextPending;
          }
        } else {
          trackedLastUID = nextState.cp.last_uid;
          if (inInitPhase) {
            pendingInitUIDs = nextState.nextPending;
          }
        }

        cursor += consumed;
      }

      if (mailboxAbortedEarly) {
        break;
      }

      // Persist chunk-level progress even when all messages in this chunk were filtered out or deduped.
      const endState = buildMailboxCPAfterUID(chunkMaxSeenUID, isLastChunkOfInc);
      trackedLastUID = endState.cp.last_uid;
      if (inInitPhase) {
        pendingInitUIDs = endState.nextPending;
      }
      if (!mailboxCheckpointEqual(curCP.mailboxes[mailbox], endState.cp)) {
        commitBatchAtomic([], mailbox, endState.cp, nextRRIdx);
      }
    }

    // Finalize mailbox checkpoint state at end of mailbox processing.
    if (inInitPhase) {
      if (pendingInitUIDs.length > 0) {
        needsContinuation = true;
        if (!uidValidityRotatedMidSync) {
          const pendingCP: MailboxCheckpoint = {
            uid_validity: activeUidValidity,
            last_uid: trackedLastUID,
            initialized: false,
            init_pending_uids: pendingInitUIDs.slice(),
            init_watermark_uid: initWatermarkUID,
          };
          if (initCutoffISO) {
            pendingCP.init_cutoff_utc = initCutoffISO;
          }
          if (!mailboxCheckpointEqual(curCP.mailboxes[mailbox], pendingCP)) {
            commitBatchAtomic([], mailbox, pendingCP, nextRRIdx);
          }
        }
      }
    } else if (!mailboxAbortedEarly) {
      const finalIncCP: MailboxCheckpoint = {
        uid_validity: activeUidValidity,
        last_uid: Math.max(trackedLastUID, incWatermarkUID),
        initialized: true,
      };
      if (!mailboxCheckpointEqual(curCP.mailboxes[mailbox], finalIncCP)) {
        commitBatchAtomic([], mailbox, finalIncCP, nextRRIdx);
      }
    }

    if (mailboxAbortedEarly) {
      break;
    }
  }

  const nextDelayMs = needsContinuation
    ? CONTINUATION_DELAY_MS
    : cfg.poll_interval_seconds * 1000;

  host.log(
    "info",
    "imap-source: sync complete mailboxes=" +
      String(cfg.mailboxes.length) +
      " fetched=" +
      String(totalFetchedMessages) +
      " committed=" +
      String(totalCommitted) +
      " deduplicated=" +
      String(totalDeduplicated) +
      " batches=" +
      String(totalBatches) +
      " max_batch_bytes=" +
      String(maxBatchBytes) +
      " continuation=" +
      String(needsContinuation) +
      " next_delay_ms=" +
      String(nextDelayMs) +
      " rev=" +
      String(currentRev)
  );

  return {
    committed: totalCommitted,
    deduplicated: totalDeduplicated,
    observed_updated: totalObservedUpdated,
    revision: currentRev,
    fetched: totalFetchedMessages,
    batches: totalBatches,
    max_batch_bytes: maxBatchBytes,
    continuation: needsContinuation,
    next_delay_ms: nextDelayMs,
  };
}
