export interface Clock {
  now(): Date
}

export const systemClock: Clock = {
  now: () => new Date(),
}

const RFC3339_PATTERN =
  /^(\d{4})-(\d{2})-(\d{2})[Tt](\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?(?:[Zz]|([+-])(\d{2}):(\d{2}))$/

export function isValidRfc3339WithTimezone(value: string): boolean {
  const match = RFC3339_PATTERN.exec(value)
  if (!match) {
    return false
  }
  const year = Number(match[1])
  const month = Number(match[2])
  const day = Number(match[3])
  const hour = Number(match[4])
  const minute = Number(match[5])
  const second = Number(match[6])
  const offsetHour = match[9] === undefined ? 0 : Number(match[9])
  const offsetMinute = match[10] === undefined ? 0 : Number(match[10])

  if (month < 1 || month > 12 || day < 1 || day > 31) {
    return false
  }
  if (hour > 23 || minute > 59 || second > 59) {
    return false
  }
  if (offsetHour > 23 || offsetMinute > 59) {
    return false
  }
  const probe = new Date(Date.UTC(year, month - 1, day))
  if (
    probe.getUTCFullYear() !== year ||
    probe.getUTCMonth() !== month - 1 ||
    probe.getUTCDate() !== day
  ) {
    return false
  }
  return !Number.isNaN(Date.parse(value))
}

export function formatUtcRfc3339(date: Date): string {
  return date.toISOString()
}

export function parseTimestampMs(rfc3339: string): number {
  const ms = Date.parse(rfc3339)
  if (Number.isNaN(ms)) {
    throw new Error(`Invalid RFC 3339 timestamp: ${rfc3339}`)
  }
  return ms
}
