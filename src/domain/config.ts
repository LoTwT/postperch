import { isPlainJsonObject } from "./json.js"
import type { TargetIdempotency } from "./types.js"

export const DEFAULT_MAX_ATTEMPTS = 3

export interface SourceConfig {
  source_id: string
}

export interface TargetConfig {
  target_id: string
  idempotency?: TargetIdempotency
  max_attempts?: number
}

export interface RawPostPerchConfig {
  sources: SourceConfig[]
  targets: TargetConfig[]
  lease_ttl: number | string
  default_max_attempts?: number
}

export interface TargetRuntimeConfig {
  idempotency: TargetIdempotency
  maxAttempts: number
}

export interface PostPerchConfig {
  sources: ReadonlySet<string>
  targets: ReadonlyMap<string, TargetRuntimeConfig>
  leaseTtlMs: number
  defaultMaxAttempts: number
}

const DURATION_PATTERN = /^(\d+(?:\.\d+)?)(ms|s|m|h)$/

const DURATION_MULTIPLIERS: Record<string, number> = {
  ms: 1,
  s: 1000,
  m: 60_000,
  h: 3_600_000,
}

function parsePositiveInteger(raw: unknown, fieldName: string): number {
  if (typeof raw !== "number" || !Number.isInteger(raw) || raw < 1) {
    throw new Error(
      `Invalid config: ${fieldName} must be a positive integer (>= 1), got ${JSON.stringify(raw)}`,
    )
  }
  return raw
}

export function parseLeaseTtlMs(raw: unknown): number {
  if (typeof raw === "number") {
    if (!Number.isFinite(raw) || raw <= 0) {
      throw new Error("Invalid config: lease_ttl must be a positive number")
    }
    return Math.round(raw)
  }
  if (typeof raw === "string") {
    const match = DURATION_PATTERN.exec(raw.trim())
    if (!match) {
      throw new Error(
        `Invalid config: lease_ttl "${raw}" must be a positive duration (e.g. "30s", "500ms") or positive milliseconds`,
      )
    }
    const amount = Number(match[1])
    const unit = match[2]
    const multiplier =
      unit === undefined ? undefined : DURATION_MULTIPLIERS[unit]
    if (!Number.isFinite(amount) || amount <= 0 || multiplier === undefined) {
      throw new Error(`Invalid config: lease_ttl "${raw}" must be positive`)
    }
    const ms = Math.round(amount * multiplier)
    if (ms <= 0) {
      throw new Error(`Invalid config: lease_ttl "${raw}" rounds to 0ms`)
    }
    return ms
  }
  throw new Error(
    "Invalid config: lease_ttl must be a positive number (ms) or duration string",
  )
}

export function parsePostPerchConfig(raw: unknown): PostPerchConfig {
  if (!isPlainJsonObject(raw)) {
    throw new Error("Invalid config: root must be a JSON object")
  }
  if (!Array.isArray(raw.sources)) {
    throw new Error("Invalid config: sources must be an array")
  }
  if (!Array.isArray(raw.targets)) {
    throw new Error("Invalid config: targets must be an array")
  }

  const defaultMaxAttempts =
    raw.default_max_attempts === undefined
      ? DEFAULT_MAX_ATTEMPTS
      : parsePositiveInteger(raw.default_max_attempts, "default_max_attempts")

  const sources = new Set<string>()
  for (const entry of raw.sources) {
    if (
      !isPlainJsonObject(entry) ||
      typeof entry.source_id !== "string" ||
      entry.source_id.trim().length === 0
    ) {
      throw new Error(
        "Invalid config: each source must have a non-empty string source_id",
      )
    }
    if (sources.has(entry.source_id)) {
      throw new Error(
        `Invalid config: duplicate source_id "${entry.source_id}"`,
      )
    }
    sources.add(entry.source_id)
  }

  const targets = new Map<string, TargetRuntimeConfig>()
  for (const entry of raw.targets) {
    if (
      !isPlainJsonObject(entry) ||
      typeof entry.target_id !== "string" ||
      entry.target_id.trim().length === 0
    ) {
      throw new Error(
        "Invalid config: each target must have a non-empty string target_id",
      )
    }
    if (targets.has(entry.target_id)) {
      throw new Error(
        `Invalid config: duplicate target_id "${entry.target_id}"`,
      )
    }

    let idempotency: TargetIdempotency = "unknown"
    if (entry.idempotency !== undefined) {
      if (
        entry.idempotency !== "delivery_id" &&
        entry.idempotency !== "unknown"
      ) {
        throw new Error(
          `Invalid config: target "${entry.target_id}" has invalid idempotency ${JSON.stringify(entry.idempotency)}`,
        )
      }
      idempotency = entry.idempotency
    }

    let maxAttempts: number
    if (idempotency === "unknown") {
      if (entry.max_attempts !== undefined && entry.max_attempts !== 1) {
        throw new Error(
          `Invalid config: target "${entry.target_id}" with idempotency "unknown" only allows max_attempts to be omitted or 1, got ${JSON.stringify(entry.max_attempts)}`,
        )
      }
      maxAttempts = 1
    } else {
      maxAttempts =
        entry.max_attempts === undefined
          ? defaultMaxAttempts
          : parsePositiveInteger(
              entry.max_attempts,
              `targets["${entry.target_id}"].max_attempts`,
            )
    }

    targets.set(entry.target_id, { idempotency, maxAttempts })
  }

  const leaseTtlMs = parseLeaseTtlMs(raw.lease_ttl)

  return {
    sources,
    targets,
    leaseTtlMs,
    defaultMaxAttempts,
  }
}

export function resolveTargetIdempotency(
  config: PostPerchConfig,
  targetId: string,
): TargetIdempotency {
  return config.targets.get(targetId)?.idempotency ?? "unknown"
}

export function resolveTargetMaxAttempts(
  config: PostPerchConfig,
  targetId: string,
): number {
  const target = config.targets.get(targetId)
  if (!target || target.idempotency === "unknown") {
    return 1
  }
  return target.maxAttempts
}

export function validateBoundSourceId(
  config: PostPerchConfig,
  boundSourceId: string | undefined,
): void {
  if (boundSourceId === undefined) {
    return
  }
  if (boundSourceId.trim().length === 0) {
    throw new Error("Invalid boundSourceId: must be a non-empty string")
  }
  if (!config.sources.has(boundSourceId)) {
    throw new Error(
      `Invalid boundSourceId: "${boundSourceId}" is not in configured sources`,
    )
  }
}
