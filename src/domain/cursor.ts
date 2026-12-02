import { isValidRfc3339WithTimezone } from "./clock.js"
import { invalidArgument } from "./errors.js"
import { isPlainJsonObject } from "./json.js"
import type { KeysetCursor } from "./types.js"

export type CursorKind = "message" | "delivery"

export function encodeKeysetCursor(
  kind: CursorKind,
  ts: string,
  id: string,
): string {
  return Buffer.from(JSON.stringify({ k: kind, ts, id }), "utf8").toString(
    "base64url",
  )
}

export function decodeKeysetCursor(
  kind: CursorKind,
  raw: string,
): KeysetCursor {
  if (raw.trim().length === 0) {
    throw invalidArgument("cursor must be a non-empty string")
  }
  let parsed: unknown
  try {
    const decoded = Buffer.from(raw, "base64url").toString("utf8")
    if (
      Buffer.from(decoded, "utf8").toString("base64url") !==
      raw.replace(/=+$/, "")
    ) {
      throw new Error("Non-canonical base64url")
    }
    parsed = JSON.parse(decoded)
  } catch {
    throw invalidArgument("cursor is malformed")
  }

  if (!isPlainJsonObject(parsed)) {
    throw invalidArgument("cursor is malformed")
  }
  const keys = Object.keys(parsed)
  if (keys.length !== 3) {
    throw invalidArgument("cursor is malformed")
  }
  if (parsed.k !== kind) {
    throw invalidArgument(`cursor does not match ${kind} list`)
  }
  if (
    typeof parsed.ts !== "string" ||
    !isValidRfc3339WithTimezone(parsed.ts) ||
    typeof parsed.id !== "string" ||
    parsed.id.trim().length === 0
  ) {
    throw invalidArgument("cursor is malformed")
  }

  return {
    ts: parsed.ts,
    id: parsed.id,
  }
}
