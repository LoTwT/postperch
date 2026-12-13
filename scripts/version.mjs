#!/usr/bin/env node
import { spawnSync } from "node:child_process"
import { existsSync, readFileSync, realpathSync, writeFileSync } from "node:fs"
import { dirname, join, relative, resolve, sep } from "node:path"
import { fileURLToPath, pathToFileURL } from "node:url"

const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), "..")

// Official SemVer 2.0.0 grammar (https://semver.org/).
const SEMVER_PATTERN =
  /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$/

export function isValidSemver(value) {
  return typeof value === "string" && SEMVER_PATTERN.test(value)
}

function readJson(filePath) {
  const raw = readFileSync(filePath, "utf8")
  return JSON.parse(raw)
}

function writeJson(filePath, data) {
  writeFileSync(filePath, `${JSON.stringify(data, null, 2)}\n`, "utf8")
}

function runPnpmWorkspaceList(rootDir) {
  const pnpmBin = process.platform === "win32" ? "pnpm.cmd" : "pnpm"
  const result = spawnSync(pnpmBin, ["-r", "list", "--depth", "-1", "--json"], {
    cwd: rootDir,
    encoding: "utf8",
    shell: process.platform === "win32",
    stdio: ["ignore", "pipe", "pipe"],
    env: {
      ...process.env,
      pnpm_config_verify_deps_before_run: "false",
      pnpm_config_manage_package_manager_versions: "false",
    },
  })

  if (result.error) {
    throw new Error(
      `Failed to run "${pnpmBin} -r list --depth -1 --json": ${result.error.message}`,
      { cause: result.error },
    )
  }
  if (result.status !== 0) {
    const details = (result.stderr || result.stdout || "").trim()
    const statusText =
      result.status !== null
        ? `exit ${String(result.status)}`
        : `signal ${String(result.signal)}`
    throw new Error(
      `Failed to enumerate pnpm workspace packages (${statusText})${details.length > 0 ? `: ${details}` : ""}`,
    )
  }

  let parsed
  try {
    parsed = JSON.parse(result.stdout)
  } catch (error) {
    throw new Error(
      `Failed to parse JSON from "${pnpmBin} -r list --depth -1 --json": ${error instanceof Error ? error.message : String(error)}`,
      { cause: error },
    )
  }

  if (!Array.isArray(parsed)) {
    throw new Error(
      `Unexpected output from "${pnpmBin} -r list --depth -1 --json": expected a JSON array`,
    )
  }

  return parsed
}

export function discoverWorkspacePackagePaths(rootDir = REPO_ROOT) {
  const workspacePath = join(rootDir, "pnpm-workspace.yaml")
  if (!existsSync(workspacePath)) {
    throw new Error(`Missing workspace file: ${workspacePath}`)
  }

  const canonicalRoot = realpathSync(rootDir)
  const entries = runPnpmWorkspaceList(canonicalRoot)
  const workspacePaths = new Set()
  let sawRoot = false

  for (const entry of entries) {
    if (
      entry === null ||
      typeof entry !== "object" ||
      typeof entry.path !== "string" ||
      entry.path.length === 0
    ) {
      throw new Error(
        `Unexpected workspace entry from pnpm list: ${JSON.stringify(entry)}`,
      )
    }

    const entryDir = realpathSync(entry.path)
    if (entryDir === canonicalRoot) {
      sawRoot = true
      continue
    }
    if (!entryDir.startsWith(`${canonicalRoot}${sep}`)) {
      throw new Error(
        `Workspace entry resolves outside root directory: ${entryDir}`,
      )
    }

    const pkgPath = join(entryDir, "package.json")
    if (!existsSync(pkgPath)) {
      throw new Error(`Missing workspace package manifest: ${pkgPath}`)
    }
    workspacePaths.add(pkgPath)
  }

  if (!sawRoot) {
    throw new Error(
      `pnpm workspace enumeration did not include root package at ${canonicalRoot}`,
    )
  }

  const paths = [...workspacePaths].sort((a, b) => {
    const relA = relative(canonicalRoot, a).replaceAll("\\", "/")
    const relB = relative(canonicalRoot, b).replaceAll("\\", "/")
    return relA < relB ? -1 : relA > relB ? 1 : 0
  })

  if (paths.length === 0) {
    throw new Error(
      `No workspace packages discovered by pnpm from ${workspacePath}`,
    )
  }

  return paths
}

function readRootManifest(rootDir) {
  const rootPath = join(rootDir, "package.json")
  const pkg = readJson(rootPath)
  if (!isValidSemver(pkg.version)) {
    throw new Error(
      `Invalid version in root package.json: ${JSON.stringify(pkg.version)} (expected valid SemVer 2.0.0 without leading "v")`,
    )
  }
  return { path: rootPath, pkg, version: pkg.version }
}

export function checkVersions(rootDir = REPO_ROOT) {
  const canonicalRoot = realpathSync(rootDir)
  const root = readRootManifest(canonicalRoot)
  const workspacePaths = discoverWorkspacePackagePaths(canonicalRoot)
  const mismatches = []

  for (const pkgPath of workspacePaths) {
    const pkg = readJson(pkgPath)
    if (pkg.version !== root.version) {
      mismatches.push({
        path: relative(canonicalRoot, pkgPath).replaceAll("\\", "/"),
        name: typeof pkg.name === "string" ? pkg.name : "(unnamed)",
        actual: pkg.version,
        expected: root.version,
      })
    }
  }

  return {
    version: root.version,
    workspaceCount: workspacePaths.length,
    mismatches,
  }
}

export function syncVersions(rootDir = REPO_ROOT) {
  const canonicalRoot = realpathSync(rootDir)
  const root = readRootManifest(canonicalRoot)
  const workspacePaths = discoverWorkspacePackagePaths(canonicalRoot)
  const updated = []

  for (const pkgPath of workspacePaths) {
    const pkg = readJson(pkgPath)
    if (pkg.version !== root.version) {
      pkg.version = root.version
      writeJson(pkgPath, pkg)
      updated.push(relative(canonicalRoot, pkgPath).replaceAll("\\", "/"))
    }
  }

  return {
    version: root.version,
    workspaceCount: workspacePaths.length,
    updated,
  }
}

export function setVersions(nextVersion, rootDir = REPO_ROOT) {
  if (!isValidSemver(nextVersion)) {
    const hint =
      typeof nextVersion === "string" && nextVersion.startsWith("v")
        ? ' (omit the leading "v")'
        : ""
    throw new Error(
      `Invalid version ${JSON.stringify(nextVersion)}: expected valid SemVer 2.0.0${hint}`,
    )
  }

  const canonicalRoot = realpathSync(rootDir)
  const rootPath = join(canonicalRoot, "package.json")
  const rootPkg = readJson(rootPath)
  const workspacePaths = discoverWorkspacePackagePaths(canonicalRoot)
  const updated = []

  if (rootPkg.version !== nextVersion) {
    rootPkg.version = nextVersion
    writeJson(rootPath, rootPkg)
    updated.push("package.json")
  }

  for (const pkgPath of workspacePaths) {
    const pkg = readJson(pkgPath)
    if (pkg.version !== nextVersion) {
      pkg.version = nextVersion
      writeJson(pkgPath, pkg)
      updated.push(relative(canonicalRoot, pkgPath).replaceAll("\\", "/"))
    }
  }

  return {
    version: nextVersion,
    workspaceCount: workspacePaths.length,
    updated,
  }
}

function parseCliArgs(argv) {
  const positional = []
  let rootDir = REPO_ROOT

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i]
    if (arg === "--") {
      continue
    }
    if (arg === "--root") {
      const value = argv[i + 1]
      if (value === undefined || value.length === 0) {
        throw new Error("Missing value for --root")
      }
      rootDir = resolve(value)
      i += 1
      continue
    }
    if (arg.startsWith("-")) {
      throw new Error(`Unknown option "${arg}"`)
    }
    positional.push(arg)
  }

  return { command: positional[0], rest: positional.slice(1), rootDir }
}

function printUsage() {
  console.error(
    [
      "Usage:",
      "  node ./scripts/version.mjs check [--root <dir>]",
      "  node ./scripts/version.mjs sync [--root <dir>]",
      "  node ./scripts/version.mjs set <semver> [--root <dir>]",
    ].join("\n"),
  )
}

function main() {
  const { command, rest, rootDir } = parseCliArgs(process.argv.slice(2))

  if (command === "check") {
    if (rest.length > 0) {
      throw new Error(`Unexpected arguments for check: ${rest.join(" ")}`)
    }
    const result = checkVersions(rootDir)
    if (result.mismatches.length > 0) {
      console.error(
        `Version drift detected (authoritative root package.json version: ${result.version}):`,
      )
      for (const item of result.mismatches) {
        console.error(
          `  - ${item.path} (${item.name}): expected ${item.expected}, found ${JSON.stringify(item.actual)}`,
        )
      }
      console.error(
        'Run "pnpm version:sync" to align workspace packages with root package.json.',
      )
      process.exit(1)
    }
    process.stdout.write(
      `Version check passed: ${result.version} (root + ${result.workspaceCount} workspace packages)\n`,
    )
    return
  }

  if (command === "sync") {
    if (rest.length > 0) {
      throw new Error(`Unexpected arguments for sync: ${rest.join(" ")}`)
    }
    const result = syncVersions(rootDir)
    if (result.updated.length === 0) {
      process.stdout.write(
        `All ${result.workspaceCount} workspace packages are already synced to ${result.version}\n`,
      )
      return
    }
    process.stdout.write(
      `Synced ${result.updated.length} workspace package(s) to ${result.version}: ${result.updated.join(", ")}\n`,
    )
    return
  }

  if (command === "set") {
    if (rest.length !== 1) {
      throw new Error("Expected exactly one SemVer argument: set <semver>")
    }
    const result = setVersions(rest[0], rootDir)
    if (result.updated.length === 0) {
      process.stdout.write(
        `Root and all ${result.workspaceCount} workspace packages are already at ${result.version}\n`,
      )
      return
    }
    process.stdout.write(
      `Set version to ${result.version}; updated ${result.updated.length} file(s): ${result.updated.join(", ")}\n`,
    )
    return
  }

  printUsage()
  process.exit(1)
}

function isDirectEntrypoint() {
  const entry = process.argv[1]
  if (entry === undefined || entry.length === 0) {
    return false
  }
  try {
    return pathToFileURL(realpathSync(entry)).href === import.meta.url
  } catch {
    return false
  }
}

if (isDirectEntrypoint()) {
  try {
    main()
  } catch (error) {
    console.error(error instanceof Error ? error.message : String(error))
    process.exit(1)
  }
}
