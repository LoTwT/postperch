import { randomBytes } from "node:crypto"
import {
  chmodSync,
  closeSync,
  constants as fsConstants,
  existsSync,
  fsyncSync,
  lstatSync,
  mkdirSync,
  openSync,
  readdirSync,
  readFileSync,
  renameSync,
  rmdirSync,
  rmSync,
  unlinkSync,
  writeFileSync,
} from "node:fs"
import { hostname } from "node:os"
import { dirname, join, resolve } from "node:path"
import { containsSecret } from "./github-api.js"
import {
  CHECKPOINT_VERSION,
  type CheckpointState,
  type RepoCheckpointState,
} from "./types.js"

const FILE_MODE = 0o600
const DIR_MODE = 0o700
const OWNER_FILE_RE = /^owner\.[0-9a-f]{24}\.json$/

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

interface ActiveLockInternal {
  readonly store: CheckpointStore
  readonly ownerFilePath: string
  released: boolean
}

const ACTIVE_LOCKS = new WeakMap<CheckpointLockHandle, ActiveLockInternal>()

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

function ensureSafeStateFilePath(filePath: string): void {
  try {
    const st = lstatSync(filePath)
    if (st.isSymbolicLink()) {
      throw new Error(
        `Checkpoint state file "${filePath}" must not be a symbolic link`,
      )
    }
    if (st.isDirectory()) {
      throw new Error(
        `Checkpoint state file "${filePath}" must not be a directory`,
      )
    }
  } catch (error) {
    if (isErrno(error, "ENOENT")) {
      return
    }
    throw error
  }
}

function ensureSafeLockDirPath(lockDirPath: string): void {
  try {
    const st = lstatSync(lockDirPath)
    if (st.isSymbolicLink()) {
      throw new Error(
        `Checkpoint lock path "${lockDirPath}" must not be a symbolic link`,
      )
    }
    if (!st.isDirectory()) {
      throw new Error(
        `Checkpoint lock path "${lockDirPath}" must be a directory (found non-directory file)`,
      )
    }
  } catch (error) {
    if (isErrno(error, "ENOENT")) {
      return
    }
    throw error
  }
}

function tryReadLockRecord(ownerFilePath: string): LockFileRecord | undefined {
  try {
    const st = lstatSync(ownerFilePath)
    if (st.isSymbolicLink() || st.isDirectory()) {
      return undefined
    }
    const raw = readFileSync(ownerFilePath, "utf8")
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

interface InspectedLockHolder {
  ownerFileName?: string
  record?: LockFileRecord
}

function inspectLockDir(lockDirPath: string): InspectedLockHolder {
  try {
    const entries = readdirSync(lockDirPath)
    if (entries.length !== 1) {
      return {}
    }
    const only = entries[0]
    if (only === undefined || !OWNER_FILE_RE.test(only)) {
      return {}
    }
    const record = tryReadLockRecord(join(lockDirPath, only))
    if (record === undefined || only !== `owner.${record.lock_id}.json`) {
      return { ownerFileName: only }
    }
    return { ownerFileName: only, record }
  } catch {
    return {}
  }
}

/**
 * Race-free stale lock reclamation: only unlinks the exact unique dead-owner file
 * (`owner.<deadLockId>.json`) inside `lockDirPath`. Because a newer concurrent winner
 * atomically renames its own staging directory with a DIFFERENT `owner.<newLockId>.json`
 * over `lockDirPath`, this unlink can NEVER remove another live writer's lock file, and a
 * subsequent `renameSync(stagingDir, lockDirPath)` will atomically fail with `ENOTEMPTY`
 * if another writer won first.
 */
function tryUnlinkDeadOwnerFile(lockDirPath: string): boolean {
  const inspected = inspectLockDir(lockDirPath)
  if (inspected.ownerFileName === undefined || inspected.record === undefined) {
    return false
  }
  const { record, ownerFileName } = inspected
  // Never reclaim a lock owned by the current process (blocks concurrent same-process writers),
  // a different host, or a still-alive PID.
  if (record.hostname !== hostname() || record.pid === process.pid) {
    return false
  }
  if (isProcessAlive(record.pid)) {
    return false
  }
  try {
    unlinkSync(join(lockDirPath, ownerFileName))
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

function validatePendingEmission(
  rawPending: unknown,
  repoKey: string,
  stateFilePath: string,
): void {
  if (!isPlainRecord(rawPending)) {
    throw new Error(
      `Corrupted checkpoint file "${stateFilePath}": repo "${repoKey}" has invalid pending entry`,
    )
  }
  if (
    typeof rawPending.repo_id !== "number" ||
    !Number.isSafeInteger(rawPending.repo_id) ||
    rawPending.repo_id <= 0 ||
    typeof rawPending.private !== "boolean" ||
    typeof rawPending.baseline_epoch !== "number" ||
    !Number.isInteger(rawPending.baseline_epoch) ||
    rawPending.baseline_epoch < 1 ||
    (rawPending.stream !== "issues" && rawPending.stream !== "pulls") ||
    typeof rawPending.item_key !== "string" ||
    rawPending.item_key.trim().length === 0 ||
    typeof rawPending.seq !== "number" ||
    !Number.isInteger(rawPending.seq) ||
    rawPending.seq < 1 ||
    !isPlainRecord(rawPending.snapshot) ||
    !isPlainRecord(rawPending.message)
  ) {
    throw new Error(
      `Corrupted checkpoint file "${stateFilePath}": repo "${repoKey}" pending entry is malformed`,
    )
  }
  const msg = rawPending.message
  if (
    typeof msg.external_id !== "string" ||
    msg.external_id.trim().length === 0 ||
    (msg.kind !== "github.issue" && msg.kind !== "github.pull_request") ||
    typeof msg.title !== "string" ||
    msg.title.trim().length === 0 ||
    typeof msg.content !== "string" ||
    msg.content_type !== "text/plain" ||
    typeof msg.original_url !== "string" ||
    msg.original_url.trim().length === 0 ||
    !isPlainRecord(msg.metadata)
  ) {
    throw new Error(
      `Corrupted checkpoint file "${stateFilePath}": repo "${repoKey}" pending message payload is malformed`,
    )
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
    if (
      repoVal.baseline_epoch !== undefined &&
      (typeof repoVal.baseline_epoch !== "number" ||
        !Number.isInteger(repoVal.baseline_epoch) ||
        repoVal.baseline_epoch < 1)
    ) {
      throw new Error(
        `Corrupted checkpoint file "${stateFilePath}": repo "${repoKey}" has invalid baseline_epoch`,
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
      if (streamObj.pending !== undefined) {
        validatePendingEmission(streamObj.pending, repoKey, stateFilePath)
      }
      if (streamName === "issues" && streamObj.resume !== undefined) {
        const res = streamObj.resume
        if (
          !isPlainRecord(res) ||
          typeof res.logical_since !== "string" ||
          !Number.isFinite(Date.parse(res.logical_since)) ||
          typeof res.next_url !== "string" ||
          res.next_url.trim().length === 0 ||
          typeof res.page_index !== "number" ||
          !Number.isInteger(res.page_index) ||
          res.page_index < 1
        ) {
          throw new Error(
            `Corrupted checkpoint file "${stateFilePath}": repo "${repoKey}" has invalid issues resume state`,
          )
        }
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
  private readonly secretToken: string | undefined

  constructor(
    stateFilePath: string,
    sourceId: string,
    options?: { secretToken?: string },
  ) {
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
    this.secretToken =
      options?.secretToken !== undefined && options.secretToken.length > 0
        ? options.secretToken
        : undefined
  }

  acquireLock(): CheckpointLockHandle {
    const dir = dirname(this.stateFilePath)
    mkdirSync(dir, { recursive: true, mode: DIR_MODE })
    ensureSafeStateFilePath(this.stateFilePath)
    ensureSafeLockDirPath(this.lockFilePath)

    const lockId = randomBytes(12).toString("hex")
    const ownerFileName = `owner.${lockId}.json`
    const stagingDir = `${this.lockFilePath}.tmp.${String(process.pid)}.${lockId}`
    const stagingOwnerPath = join(stagingDir, ownerFileName)
    const liveOwnerPath = join(this.lockFilePath, ownerFileName)

    const record: LockFileRecord = {
      pid: process.pid,
      hostname: hostname(),
      lock_id: lockId,
      source_id: this.sourceId,
      acquired_at: new Date().toISOString(),
    }

    mkdirSync(stagingDir, { mode: DIR_MODE })
    let fd: number | undefined
    try {
      fd = openSync(
        stagingOwnerPath,
        fsConstants.O_CREAT | fsConstants.O_EXCL | fsConstants.O_WRONLY,
        FILE_MODE,
      )
      writeFileSync(fd, `${JSON.stringify(record, null, 2)}\n`, "utf8")
      fsyncSync(fd)
      closeSync(fd)
      fd = undefined
      chmodSync(stagingOwnerPath, FILE_MODE)

      let acquired = false
      for (let attempt = 0; attempt < 2; attempt += 1) {
        try {
          // Atomically publishes populated stagingDir -> lockFilePath.
          // Fails atomically with ENOTEMPTY/EEXIST if lockFilePath is non-empty.
          renameSync(stagingDir, this.lockFilePath)
          acquired = true
          break
        } catch (error) {
          if (!isErrno(error, "ENOTEMPTY") && !isErrno(error, "EEXIST")) {
            throw error
          }
          if (attempt === 0 && tryUnlinkDeadOwnerFile(this.lockFilePath)) {
            continue
          }
          const holder = inspectLockDir(this.lockFilePath).record
          const holderInfo =
            holder !== undefined
              ? ` (pid=${String(holder.pid)}, source_id=${holder.source_id}, acquired_at=${holder.acquired_at})`
              : ""
          throw new CheckpointLockError(
            `Checkpoint state file "${this.stateFilePath}" is already locked by another writer${holderInfo}`,
          )
        }
      }

      if (!acquired) {
        throw new CheckpointLockError(
          `Failed to acquire exclusive lock for "${this.stateFilePath}"`,
        )
      }
      chmodSync(this.lockFilePath, DIR_MODE)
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
        rmSync(stagingDir, { recursive: true, force: true })
      } catch {
        // Ignore cleanup error.
      }
      throw error
    }

    const internal: ActiveLockInternal = {
      store: this,
      ownerFilePath: liveOwnerPath,
      released: false,
    }

    const handle: CheckpointLockHandle = {
      lockPath: this.lockFilePath,
      release: () => {
        if (internal.released) {
          return
        }
        internal.released = true
        try {
          unlinkSync(internal.ownerFilePath)
        } catch {
          // Owner file already removed.
        }
        try {
          rmdirSync(this.lockFilePath)
        } catch {
          // ENOTEMPTY is safe if another writer atomically claimed the directory after unlink.
        }
      },
    }

    ACTIVE_LOCKS.set(handle, internal)
    return handle
  }

  assertLockValid(handle: CheckpointLockHandle): void {
    const internal = ACTIVE_LOCKS.get(handle)
    if (
      internal === undefined ||
      internal.store !== this ||
      internal.released
    ) {
      throw new CheckpointLockError(
        `Invalid or released checkpoint lock handle for "${this.stateFilePath}"`,
      )
    }
    if (!existsSync(internal.ownerFilePath)) {
      throw new CheckpointLockError(
        `Checkpoint lock for "${this.stateFilePath}" is no longer active on disk`,
      )
    }
  }

  load(lock: CheckpointLockHandle): CheckpointState {
    this.assertLockValid(lock)
    ensureSafeStateFilePath(this.stateFilePath)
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

  saveAtomic(state: CheckpointState, lock: CheckpointLockHandle): void {
    this.assertLockValid(lock)
    validateCheckpointState(state, this.sourceId, this.stateFilePath)
    const dir = dirname(this.stateFilePath)
    mkdirSync(dir, { recursive: true, mode: DIR_MODE })
    ensureSafeStateFilePath(this.stateFilePath)

    const payload = `${JSON.stringify(state, null, 2)}\n`
    if (containsSecret(payload, this.secretToken)) {
      throw new Error(
        "Refusing to write checkpoint state: detected secret token in serialized state payload",
      )
    }

    const tmpPath = `${this.stateFilePath}.tmp.${String(process.pid)}.${randomBytes(8).toString("hex")}`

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
