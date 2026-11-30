import type { JsonObject } from "./types.js"

export function isPlainJsonObject(value: unknown): value is JsonObject {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

export function isNonEmptyJsonObject(value: unknown): value is JsonObject {
  return isPlainJsonObject(value) && Object.keys(value).length > 0
}

export function deepJsonEqual(a: unknown, b: unknown): boolean {
  if (a === b) {
    return true
  }
  if (a === null || b === null || typeof a !== typeof b) {
    return false
  }
  if (Array.isArray(a)) {
    if (!Array.isArray(b) || a.length !== b.length) {
      return false
    }
    for (let i = 0; i < a.length; i += 1) {
      if (!deepJsonEqual(a[i], b[i])) {
        return false
      }
    }
    return true
  }
  if (isPlainJsonObject(a) && isPlainJsonObject(b)) {
    const aKeys = Object.keys(a).filter((k) => a[k] !== undefined)
    const bKeys = Object.keys(b).filter((k) => b[k] !== undefined)
    if (aKeys.length !== bKeys.length) {
      return false
    }
    for (const key of aKeys) {
      if (!Object.hasOwn(b, key) || !deepJsonEqual(a[key], b[key])) {
        return false
      }
    }
    return true
  }
  return false
}
