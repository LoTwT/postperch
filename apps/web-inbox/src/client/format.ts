import type { DeliveryStatus, Message, TriageStatus } from "../shared/types.js"

export function parseSafeExternalUrl(raw: string | undefined): string | null {
  if (typeof raw !== "string" || raw.trim().length === 0) {
    return null
  }
  try {
    const parsed = new URL(raw)
    if (parsed.protocol === "http:" || parsed.protocol === "https:") {
      return parsed.href
    }
    return null
  } catch {
    return null
  }
}

export function formatTimestamp(iso: string | undefined): string {
  if (iso === undefined || iso.length === 0) {
    return "—"
  }
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) {
    return iso
  }
  const pad = (n: number) => String(n).padStart(2, "0")
  const month = pad(date.getMonth() + 1)
  const day = pad(date.getDate())
  const hours = pad(date.getHours())
  const minutes = pad(date.getMinutes())
  const seconds = pad(date.getSeconds())
  return `${month}-${day} ${hours}:${minutes}:${seconds}`
}

export function parseLabelsInput(raw: string): string[] {
  const parts = raw
    .split(/[,，\n]/)
    .map((part) => part.trim())
    .filter((part) => part.length > 0)
  const seen = new Set<string>()
  const result: string[] = []
  for (const part of parts) {
    if (!seen.has(part)) {
      seen.add(part)
      result.push(part)
    }
  }
  return result
}

export function mergeLabelsWithInput(
  existingLabels: readonly string[],
  rawInput: string,
): string[] {
  const added = parseLabelsInput(rawInput)
  if (added.length === 0) {
    return [...existingLabels]
  }
  const seen = new Set(existingLabels)
  const result = [...existingLabels]
  for (const label of added) {
    if (!seen.has(label)) {
      seen.add(label)
      result.push(label)
    }
  }
  return result
}

export function labelsEqual(
  left: readonly string[],
  right: readonly string[],
): boolean {
  if (left.length !== right.length) {
    return false
  }
  for (let i = 0; i < left.length; i += 1) {
    if (left[i] !== right[i]) {
      return false
    }
  }
  return true
}

export type MessageUpdateScope = "full" | "read" | "triage"

export function hasReadFieldsChanged(
  baseline: Message,
  incoming: Message,
): boolean {
  return (
    baseline.read_status !== incoming.read_status ||
    (baseline.read_at ?? null) !== (incoming.read_at ?? null)
  )
}

export function mergeReadFields(base: Message, source: Message): Message {
  const next: Message = {
    ...base,
    read_status: source.read_status,
  }
  if (source.read_at !== undefined) {
    next.read_at = source.read_at
  } else {
    delete next.read_at
  }
  return next
}

export function mergeTriageFields(base: Message, source: Message): Message {
  const next: Message = {
    ...base,
    triage_status: source.triage_status,
    labels: [...source.labels],
  }
  if (source.summary !== undefined) {
    next.summary = source.summary
  } else {
    delete next.summary
  }
  if (source.triaged_by !== undefined) {
    next.triaged_by = source.triaged_by
  } else {
    delete next.triaged_by
  }
  if (source.triaged_at !== undefined) {
    next.triaged_at = source.triaged_at
  } else {
    delete next.triaged_at
  }
  return next
}

export function hasTriageBaselineChanged(
  baseline: Message,
  incoming: Message,
): boolean {
  if (baseline.triage_status !== incoming.triage_status) {
    return true
  }
  if ((baseline.summary ?? "") !== (incoming.summary ?? "")) {
    return true
  }
  if (!labelsEqual(baseline.labels, incoming.labels)) {
    return true
  }
  if ((baseline.triaged_at ?? null) !== (incoming.triaged_at ?? null)) {
    return true
  }
  if ((baseline.triaged_by ?? null) !== (incoming.triaged_by ?? null)) {
    return true
  }
  return false
}

export interface TriageDraftState {
  triageStatus: TriageStatus
  summary: string
  labels: readonly string[]
  labelDraftInput?: string
}

export function hasUnsavedTriageDraft(
  baseline: Message,
  draft: TriageDraftState,
): boolean {
  if (draft.triageStatus !== baseline.triage_status) {
    return true
  }
  if (draft.summary !== (baseline.summary ?? "")) {
    return true
  }
  const effectiveLabels = mergeLabelsWithInput(
    draft.labels,
    draft.labelDraftInput ?? "",
  )
  if (!labelsEqual(effectiveLabels, baseline.labels)) {
    return true
  }
  return false
}

export function triageStatusLabel(status: TriageStatus): string {
  switch (status) {
    case "untriaged":
      return "待分拣"
    case "triaged":
      return "跟进中"
    case "archived":
      return "已归档"
    case "dismissed":
      return "已忽略"
  }
}

export function deliveryStatusLabel(status: DeliveryStatus): string {
  switch (status) {
    case "pending":
      return "待领"
    case "claimed":
      return "发送中"
    case "delivered":
      return "已送达"
    case "failed":
      return "失败"
    case "unknown":
      return "未知"
  }
}

export function deliveryStatusChipClass(status: DeliveryStatus): string {
  switch (status) {
    case "delivered":
      return "chip chip-ok"
    case "unknown":
      return "chip chip-warn"
    case "failed":
      return "chip chip-danger"
    case "pending":
    case "claimed":
      return "chip"
  }
}

export function formatJsonPretty(value: unknown): string {
  try {
    return JSON.stringify(value, null, 2)
  } catch {
    return String(value)
  }
}
