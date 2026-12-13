#!/usr/bin/env node
import { globSync, readFileSync, realpathSync, writeFileSync } from "node:fs"
import { dirname, join, relative, resolve } from "node:path"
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

function parseWorkspacePatterns(yamlText) {
  const patterns = []
  let inPackages = false

  for (const rawLine of yamlText.split(/\r?\n/)) {
    const trimmed = rawLine.trim()
    if (trimmed.length === 0 || trimmed.startsWith("#")) {
      continue
    }

    if (!rawLine.startsWith(" ") && !rawLine.startsWith("\t")) {
      if (trimmed === "packages:") {
        inPackages = true
        continue
      }
      if (inPackages) {
        break
      }
      continue
    }

    if (!inPackages) {
      continue
    }

    const match = /^-\s+(.+)$/.exec(trimmed)
    if (!match) {
      continue
    }

    let entry = match[1].trim()
    if (
      (entry.startsWith('"') && entry.endsWith('"')) ||
      (entry.startsWith("'") && entry.endsWith("'"))
    ) {
      entry = entry.slice(1, -1)
    } else {
      entry = entry.replace(/\s+#.*$/, "").trim()
    }

    if (entry.length > 0) {
      patterns.push(entry)
    }
  }

  return patterns
}

export function discoverWorkspacePackagePaths(rootDir = REPO_ROOT) {
  const workspacePath = join(rootDir, "pnpm-workspace.yaml")
  const patterns = parseWorkspacePatterns(readFileSync(workspacePath, "utf8"))
  if (patterns.length === 0) {
    throw new Error(`No workspace package patterns found in ${workspacePath}`)
  }

  const included = new Set()
  const excluded = new Set()

  for (const rawPattern of patterns) {
    const isNegated = rawPattern.startsWith("!")
    const clean = (isNegated ? rawPattern.slice(1) : rawPattern).replace(
      /\/+$/,
      "",
    )
    const globPattern = clean.endsWith("/package.json")
      ? clean
      : `${clean}/package.json`

    for (const match of globSync(globPattern, { cwd: rootDir })) {
      const normalized = match.replaceAll("\\", "/")
      if (normalized.split("/").includes("node_modules")) {
        continue
      }
      if (isNegated) {
        excluded.add(normalized)
      } else {
        included.add(normalized)
      }
    }
  }

  const paths = [...included]
    .filter((entry) => !excluded.has(entry))
    .sort((a, b) => (a < b ? -1 : a > b ? 1 : 0))
    .map((entry) => join(rootDir, entry))

  if (paths.length === 0) {
    throw new Error(
      `No workspace package.json files matched patterns in ${workspacePath}`,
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
  const root = readRootManifest(rootDir)
  const workspacePaths = discoverWorkspacePackagePaths(rootDir)
  const mismatches = []

  for (const pkgPath of workspacePaths) {
    const pkg = readJson(pkgPath)
    if (pkg.version !== root.version) {
      mismatches.push({
        path: relative(rootDir, pkgPath).replaceAll("\\", "/"),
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
  const root = readRootManifest(rootDir)
  const workspacePaths = discoverWorkspacePackagePaths(rootDir)
  const updated = []

  for (const pkgPath of workspacePaths) {
    const pkg = readJson(pkgPath)
    if (pkg.version !== root.version) {
      pkg.version = root.version
      writeJson(pkgPath, pkg)
      updated.push(relative(rootDir, pkgPath).replaceAll("\\", "/"))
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

  const rootPath = join(rootDir, "package.json")
  const rootPkg = readJson(rootPath)
  const updated = []

  if (rootPkg.version !== nextVersion) {
    rootPkg.version = nextVersion
    writeJson(rootPath, rootPkg)
    updated.push("package.json")
  }

  const synced = syncVersions(rootDir)
  return {
    version: nextVersion,
    workspaceCount: synced.workspaceCount,
    updated: [...updated, ...synced.updated],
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
