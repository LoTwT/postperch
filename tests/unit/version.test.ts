import { spawnSync } from "node:child_process"
import {
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs"
import { tmpdir } from "node:os"
import { join, resolve } from "node:path"
import { afterEach, describe, expect, it } from "vitest"

const VERSION_SCRIPT = resolve(import.meta.dirname, "../../scripts/version.mjs")

function writeJson(filePath: string, data: Record<string, unknown>): void {
  writeFileSync(filePath, `${JSON.stringify(data, null, 2)}\n`, "utf8")
}

function runVersionCli(args: string[], rootDir: string) {
  return spawnSync(
    process.execPath,
    [VERSION_SCRIPT, ...args, "--root", rootDir],
    { encoding: "utf8" },
  )
}

function createWorkspaceFixture(
  workspaceYaml: string,
  webInboxVersion = "0.0.1-dev.0",
): string {
  const dir = mkdtempSync(join(tmpdir(), "postperch-version-test-"))
  writeFileSync(join(dir, "pnpm-workspace.yaml"), workspaceYaml, "utf8")
  writeJson(join(dir, "package.json"), {
    name: "postperch",
    version: "0.0.1-dev.0",
    private: true,
  })
  const workspaces: Array<[string, string, string]> = [
    ["plugins/target-worker", "@postperch/target-worker", "0.0.1-dev.0"],
    ["plugins/webhook-target", "@postperch/webhook-target", "0.0.1-dev.0"],
    ["plugins/rss-source", "@postperch/rss-source", "0.0.1-dev.0"],
    ["apps/web-inbox", "@postperch/web-inbox", webInboxVersion],
  ]
  for (const [relDir, name, version] of workspaces) {
    mkdirSync(join(dir, relDir), { recursive: true })
    writeJson(join(dir, relDir, "package.json"), {
      name,
      version,
      private: true,
    })
  }
  return dir
}

describe("scripts/version.mjs workspace enumeration and drift checks", () => {
  const tempDirs: string[] = []

  afterEach(() => {
    while (tempDirs.length > 0) {
      const dir = tempDirs.pop()
      if (dir !== undefined) {
        rmSync(dir, { recursive: true, force: true })
      }
    }
  })

  it("handles inline YAML comments on quoted workspace globs across check, sync, and set without side-effect writes", () => {
    const rootDir = createWorkspaceFixture(
      [
        "packages:",
        '  - "plugins/*"',
        '  - "apps/*" # local applications',
        "",
      ].join("\n"),
      "1.2.3",
    )
    tempDirs.push(rootDir)

    const driftedCheck = runVersionCli(["check"], rootDir)
    expect(driftedCheck.status).toBe(1)
    expect(driftedCheck.stderr).toContain("apps/web-inbox/package.json")
    expect(driftedCheck.stderr).toContain("1.2.3")

    const sync1 = runVersionCli(["sync"], rootDir)
    expect(sync1.status).toBe(0)
    expect(sync1.stdout).toContain("Synced 1 workspace package(s)")
    const webManifestAfterSync1 = readFileSync(
      join(rootDir, "apps/web-inbox/package.json"),
      "utf8",
    )

    const sync2 = runVersionCli(["sync"], rootDir)
    expect(sync2.status).toBe(0)
    expect(sync2.stdout).toContain("already synced")
    expect(
      readFileSync(join(rootDir, "apps/web-inbox/package.json"), "utf8"),
    ).toBe(webManifestAfterSync1)

    const alignedCheck = runVersionCli(["check"], rootDir)
    expect(alignedCheck.status).toBe(0)
    expect(alignedCheck.stdout).toContain("root + 4 workspace packages")

    const set1 = runVersionCli(["set", "0.0.1-dev.1"], rootDir)
    expect(set1.status).toBe(0)
    expect(set1.stdout).toContain("updated 5 file(s)")
    expect(
      (
        JSON.parse(
          readFileSync(join(rootDir, "apps/web-inbox/package.json"), "utf8"),
        ) as { version: string }
      ).version,
    ).toBe("0.0.1-dev.1")

    const set2 = runVersionCli(["set", "0.0.1-dev.1"], rootDir)
    expect(set2.status).toBe(0)
    expect(set2.stdout).toContain("already at 0.0.1-dev.1")

    // Must not implicitly install dependencies or create lockfiles/node_modules.
    expect(
      readdirSync(rootDir).sort((a, b) => (a < b ? -1 : a > b ? 1 : 0)),
    ).toEqual(["apps", "package.json", "plugins", "pnpm-workspace.yaml"])
  })

  it("fails explicitly when workspace enumeration fails and does not mutate root package.json on set", () => {
    const brokenDir = createWorkspaceFixture("packages:\n  - [unterminated\n")
    tempDirs.push(brokenDir)
    const originalRoot = readFileSync(join(brokenDir, "package.json"), "utf8")

    const checkBroken = runVersionCli(["check"], brokenDir)
    expect(checkBroken.status).toBe(1)

    const setBroken = runVersionCli(["set", "0.0.1"], brokenDir)
    expect(setBroken.status).toBe(1)
    expect(readFileSync(join(brokenDir, "package.json"), "utf8")).toBe(
      originalRoot,
    )

    const missingWorkspaceDir = mkdtempSync(
      join(tmpdir(), "postperch-no-ws-test-"),
    )
    tempDirs.push(missingWorkspaceDir)
    writeJson(join(missingWorkspaceDir, "package.json"), {
      name: "postperch",
      version: "0.0.1-dev.0",
      private: true,
    })
    const checkMissing = runVersionCli(["check"], missingWorkspaceDir)
    expect(checkMissing.status).toBe(1)
    expect(checkMissing.stderr).toContain("Missing workspace file")
  })
})
