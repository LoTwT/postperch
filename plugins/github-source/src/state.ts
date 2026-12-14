import { randomBytes } from "node:crypto"
import {
  chmodSync,
  closeSync,
  constants as fsConstants,
  fstatSync,
  fsyncSync,
  lstatSync,
  mkdirSync,
  openSync,
  readFileSync,
  renameSync,
  unlinkSync,
  writeFileSync,
} from "node:fs"
import { hostname } from "node:os"
import { dirname, resolve } from "node:path"
import {
  CHECKPOINT_VERSION,
  type CheckpointState,
  type RepoCheckpointState,
} from "./types.js"

const FILE_MODE = 0o600
const DIR_MODE = 0o700

export class CheckpointLockError extends Error {
  constructor(message: string) {
    super(message)
    this.name = "CheckpointLockError"
  }
}

interface LockFileRecord {
  pid: number
  hostname: string
  lock_id: string
  source_id: string
  acquired_at: string
}

export interface CheckpointLockHandle {
  readonly lockPath: string
  release(): void
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function isErrno(error: unknown, code: string): boolean {
  return (
    typeof error === "object" &&
    error !== null &&
    "code" in error &&
    (error as { code?: unknown }).code === code
  )
}

function isProcessAlive(pid: number): boolean {
  try {
    process.kill(pid, 0)
    return true
  } catch (error) {
    if (isErrno(error, "EPERM")) {
      return true
    }
    return false
  }
}

function ensureSafeFilePath(filePath: string, label: string): void {
  try {
    const st = lstatSync(filePath)
    if (st.isSymbolicLink()) {
      throw new Error(`${label} "${filePath}" must not be a symbolic link`)
    }
    if (st.isDirectory()) {
      throw new Error(`${label} "${filePath}" must not be a directory`)
    }
  } catch (error) {
    if (isErrno(error, "ENOENT")) {
      return
    }
    throw error
  }
}

function tryReadLockRecord(lockPath: string): LockFileRecord | undefined {
  try {
    const raw = readFileSync(lockPath, "utf8")
    const parsed: unknown = JSON.parse(raw)
    if (!isPlainRecord(parsed)) {
      return undefined
    }
    if (
      typeof parsed.pid !== "number" ||
      !Number.isInteger(parsed.pid) ||
      parsed.pid <= 0 ||
      typeof parsed.hostname !== "string" ||
      typeof parsed.lock_id !== "string" ||
      typeof parsed.source_id !== "string" ||
      typeof parsed.acquired_at !== "string"
    ) {
      return undefined
    }
    return {
      pid: parsed.pid,
      hostname: parsed.hostname,
      lock_id: parsed.lock_id,
      source_id: parsed.source_id,
      acquired_at: parsed.acquired_at,
    }
  } catch {
    return undefined
  }
}

function tryReclaimStaleLock(lockPath: string): boolean {
  let beforeStat
  try {
    beforeStat = lstatSync(lockPath)
  } catch {
    return false
  }
  if (beforeStat.isSymbolicLink() || beforeStat.isDirectory()) {
    return false
  }
  const record = tryReadLockRecord(lockPath)
  if (record === undefined) {
    return false
  }
  // Never reclaim a lock owned by this process (blocks concurrent writers in-process)
  // or by a different host or a still-running process.
  if (record.hostname !== hostname() || record.pid === process.pid) {
    return false
  }
  if (isProcessAlive(record.pid)) {
    return false
  }
  try {
    const afterStat = lstatSync(lockPath)
    if (afterStat.ino !== beforeStat.ino || afterStat.dev !== beforeStat.dev) {
      return false
    }
    unlinkSync(lockPath)
    return true
  } catch {
    return false
  }
}

function syncDirectoryBestEffort(dirPath: string): void {
  let dirFd: number | undefined
  try {
    dirFd = openSync(dirPath, fsConstants.O_RDONLY)
    fsyncSync(dirFd)
  } catch {
    // Some filesystems or OSes do not support fsync on directory descriptors.
  } finally {
    if (dirFd !== undefined) {
      try {
        closeSync(dirFd)
      } catch {
        // Ignore close error.
      }
    }
  }
}

export function createEmptyRepoState(): RepoCheckpointState {
  return {
    issues: { consecutive_errors: 0 },
    pulls: { consecutive_errors: 0 },
    items: {},
  }
}

export function createEmptyCheckpointState(sourceId: string): CheckpointState {
  return {
    version: CHECKPOINT_VERSION,
    source_id: sourceId,
    repos: {},
  }
}

function validateCheckpointState(
  raw: unknown,
  expectedSourceId: string,
  stateFilePath: string,
): CheckpointState {
  if (!isPlainRecord(raw)) {
    throw new Error(
      `Corrupted checkpoint file "${stateFilePath}": root value must be a JSON object`,
    )
  }
  if (raw.version !== CHECKPOINT_VERSION) {
    throw new Error(
      `Unsupported checkpoint version ${JSON.stringify(raw.version)} in "${stateFilePath}" (expected ${String(CHECKPOINT_VERSION)})`,
    )
  }
  if (typeof raw.source_id !== "string" || raw.source_id.trim().length === 0) {
    throw new Error(
      `Corrupted checkpoint file "${stateFilePath}": missing valid source_id`,
    )
  }
  if (raw.source_id !== expectedSourceId) {
    throw new Error(
      `Checkpoint file "${stateFilePath}" belongs to source_id "${raw.source_id}", but this instance is configured with "${expectedSourceId}"`,
    )
  }
  if (!isPlainRecord(raw.repos)) {
    throw new Error(
      `Corrupted checkpoint file "${stateFilePath}": missing repos map`,
    )
  }

  for (const [repoKey, repoVal] of Object.entries(raw.repos)) {
    if (!isPlainRecord(repoVal)) {
      throw new Error(
        `Corrupted checkpoint file "${stateFilePath}": invalid repo entry "${repoKey}"`,
      )
    }
    if (
      !isPlainRecord(repoVal.issues) ||
      !isPlainRecord(repoVal.pulls) ||
      !isPlainRecord(repoVal.items)
    ) {
      throw new Error(
        `Corrupted checkpoint file "${stateFilePath}": repo "${repoKey}" is missing issues/pulls/items`,
      )
    }
    for (const streamName of ["issues", "pulls"] as const) {
      const streamObj = repoVal[streamName] as Record<string, unknown>
      if (
        typeof streamObj.consecutive_errors !== "number" ||
        !Number.isInteger(streamObj.consecutive_errors) ||
        streamObj.consecutive_errors < 0
      ) {
        throw new Error(
          `Corrupted checkpoint file "${stateFilePath}": repo "${repoKey}" stream "${streamName}" has invalid consecutive_errors`,
        )
      }
    }
    for (const [itemKey, itemVal] of Object.entries(repoVal.items)) {
      if (
        !isPlainRecord(itemVal) ||
        typeof itemVal.seq !== "number" ||
        !Number.isInteger(itemVal.seq) ||
        itemVal.seq < 1 ||
        !isPlainRecord(itemVal.snapshot)
      ) {
        throw new Error(
          `Corrupted checkpoint file "${stateFilePath}": repo "${repoKey}" has invalid tracked item "${itemKey}"`,
        )
      }
    }
  }

  return raw as unknown as CheckpointState
}

export class CheckpointStore {
  readonly stateFilePath: string
  readonly lockFilePath: string
  private readonly sourceId: string

  constructor(stateFilePath: string, sourceId: string) {
    const trimmedPath = stateFilePath.trim()
    if (trimmedPath.length === 0) {
      throw new Error("Missing required checkpoint stateFilePath")
    }
    if (sourceId.trim().length === 0) {
      throw new Error("Missing required sourceId")
    }
    this.stateFilePath = resolve(trimmedPath)
    this.lockFilePath = `${this.stateFilePath}.lock`
    this.sourceId = sourceId
  }

  acquireLock(): CheckpointLockHandle {
    const dir = dirname(this.stateFilePath)
    mkdirSync(dir, { recursive: true, mode: DIR_MODE })
    ensureSafeFilePath(this.stateFilePath, "Checkpoint state file")
    ensureSafeFilePath(this.lockFilePath, "Checkpoint lock file")

    const lockId = randomBytes(12).toString("hex")
    const record: LockFileRecord = {
      pid: process.pid,
      hostname: hostname(),
      lock_id: lockId,
      source_id: this.sourceId,
      acquired_at: new Date().toISOString(),
    }

    let fd: number | undefined
    for (let attempt = 0; attempt < 2; attempt += 1) {
      try {
        fd = openSync(
          this.lockFilePath,
          fsConstants.O_CREAT | fsConstants.O_EXCL | fsConstants.O_RDWR,
          FILE_MODE,
        )
        break
      } catch (error) {
        if (!isErrno(error, "EEXIST")) {
          throw error
        }
        if (attempt === 0 && tryReclaimStaleLock(this.lockFilePath)) {
          continue
        }
        const holder = tryReadLockRecord(this.lockFilePath)
        const holderInfo =
          holder !== undefined
            ? ` (pid=${String(holder.pid)}, source_id=${holder.source_id}, acquired_at=${holder.acquired_at})`
            : ""
        throw new CheckpointLockError(
          `Checkpoint state file "${this.stateFilePath}" is already locked by another writer${holderInfo}`,
        )
      }
    }

    if (fd === undefined) {
      throw new CheckpointLockError(
        `Failed to acquire exclusive lock for "${this.stateFilePath}"`,
      )
    }

    let lockIno: number
    let lockDev: number
    try {
      const stat = fstatSync(fd)
      lockIno = stat.ino
      lockDev = stat.dev
      writeFileSync(fd, `${JSON.stringify(record, null, 2)}\n`, "utf8")
      fsyncSync(fd)
      chmodSync(this.lockFilePath, FILE_MODE)
    } catch (error) {
      try {
        closeSync(fd)
      } catch {
        // Ignore close error.
      }
      try {
        unlinkSync(this.lockFilePath)
      } catch {
        // Ignore cleanup error.
      }
      throw error
    }

    closeSync(fd)
    let released = false

    return {
      lockPath: this.lockFilePath,
      release: () => {
        if (released) {
          return
        }
        released = true
        try {
          const current = lstatSync(this.lockFilePath)
          if (current.ino === lockIno && current.dev === lockDev) {
            unlinkSync(this.lockFilePath)
          }
        } catch {
          // Lock file already removed or inaccessible.
        }
      },
    }
  }

  load(): CheckpointState {
    ensureSafeFilePath(this.stateFilePath, "Checkpoint state file")
    let raw: string
    try {
      raw = readFileSync(this.stateFilePath, "utf8")
    } catch (error) {
      if (isErrno(error, "ENOENT")) {
        return createEmptyCheckpointState(this.sourceId)
      }
      throw error
    }

    let parsed: unknown
    try {
      parsed = JSON.parse(raw)
    } catch (error) {
      throw new Error(
        `Corrupted checkpoint file "${this.stateFilePath}": invalid JSON`,
        { cause: error },
      )
    }
    return validateCheckpointState(parsed, this.sourceId, this.stateFilePath)
  }

  saveAtomic(state: CheckpointState): void {
    validateCheckpointState(state, this.sourceId, this.stateFilePath)
    const dir = dirname(this.stateFilePath)
    mkdirSync(dir, { recursive: true, mode: DIR_MODE })
    ensureSafeFilePath(this.stateFilePath, "Checkpoint state file")

    const tmpPath = `${this.stateFilePath}.tmp.${String(process.pid)}.${randomBytes(8).toString("hex")}`
    const payload = `${JSON.stringify(state, null, 2)}\n`

    let fd: number | undefined
    try {
      fd = openSync(
        tmpPath,
        fsConstants.O_CREAT | fsConstants.O_EXCL | fsConstants.O_WRONLY,
        FILE_MODE,
      )
      writeFileSync(fd, payload, "utf8")
      fsyncSync(fd)
      closeSync(fd)
      fd = undefined

      chmodSync(tmpPath, FILE_MODE)
      renameSync(tmpPath, this.stateFilePath)
      chmodSync(this.stateFilePath, FILE_MODE)
      syncDirectoryBestEffort(dir)
    } catch (error) {
      if (fd !== undefined) {
        try {
          closeSync(fd)
        } catch {
          // Ignore close error.
        }
      }
      try {
        unlinkSync(tmpPath)
      } catch {
        // Ignore temp file cleanup error.
      }
      throw error
    }
  }
}
