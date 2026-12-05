#!/usr/bin/env node
import { spawn } from "node:child_process"
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs"
import { createServer } from "node:http"
import { join, resolve } from "node:path"
import { parseArgs } from "node:util"

const SAMPLE_RSS = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>PostPerch Local Demo Feed</title>
    <item>
      <guid>demo-security-1</guid>
      <title>Critical: PostPerch Demo Security Notice</title>
      <link>https://example.com/security/demo-1</link>
      <pubDate>Sat, 05 Dec 2026 08:00:00 GMT</pubDate>
      <description><![CDATA[<p>Action required: review permissions and notify on-call via <b>webhook-local</b>.</p>]]></description>
      <category>security</category>
    </item>
    <item>
      <guid>demo-noise-1</guid>
      <title>Weekly Digest: 10 Productivity Tips</title>
      <link>https://example.com/blog/tips</link>
      <pubDate>Sat, 05 Dec 2026 07:00:00 GMT</pubDate>
      <description><![CDATA[<p>General newsletter noise suitable for站内归档或忽略 (dismissed).</p>]]></description>
      <category>digest</category>
    </item>
  </channel>
</rss>`

const { values } = parseArgs({
  args: process.argv.slice(2),
  strict: true,
  options: {
    "dir": { type: "string", default: resolve(".postperch-demo") },
    "port": { type: "string", default: "3721" },
    "feed": { type: "string" },
    "webhook-url": { type: "string" },
    "webhook-idempotent": { type: "boolean", default: false },
    "reset-config": { type: "boolean", default: false },
  },
})

const demoDir = resolve(values.dir)
mkdirSync(demoDir, { recursive: true })
const configPath = join(demoDir, "config.json")
const dbPath = join(demoDir, "postperch.sqlite")

// External webhook URLs default to "unknown" unless explicitly opted into delivery_id idempotency.
const isExternalWebhook = values["webhook-url"] !== undefined
const webhookIdempotency =
  !isExternalWebhook || values["webhook-idempotent"] ? "delivery_id" : "unknown"

if (!existsSync(configPath) || values["reset-config"]) {
  writeFileSync(
    configPath,
    JSON.stringify(
      {
        sources: [{ source_id: "rss-demo" }],
        targets: [
          webhookIdempotency === "delivery_id"
            ? {
                target_id: "webhook-local",
                idempotency: "delivery_id",
                max_attempts: 3,
              }
            : {
                target_id: "webhook-local",
                idempotency: "unknown",
              },
        ],
        lease_ttl: "30s",
      },
      null,
      2,
    ),
    "utf8",
  )
} else {
  let existingConfig
  try {
    existingConfig = JSON.parse(readFileSync(configPath, "utf8"))
  } catch (error) {
    console.error(
      `[demo] Failed to read existing ${configPath}: ${error instanceof Error ? error.message : String(error)}. Pass --reset-config to recreate it.`,
    )
    process.exit(1)
  }
  const existingTargets = Array.isArray(existingConfig?.targets)
    ? existingConfig.targets
    : []
  const existingWebhookTarget = existingTargets.find(
    (t) => t && typeof t === "object" && t.target_id === "webhook-local",
  )
  if (existingWebhookTarget === undefined) {
    console.error(
      `[demo] Existing ${configPath} does not define target "webhook-local". Pass --reset-config to overwrite it.`,
    )
    process.exit(1)
  }
  const configuredIdempotency =
    existingWebhookTarget.idempotency === "delivery_id"
      ? "delivery_id"
      : "unknown"
  if (configuredIdempotency !== webhookIdempotency) {
    console.error(
      `[demo] Idempotency mismatch for target "webhook-local": ${configPath} has "${configuredIdempotency}" but current flags expect "${webhookIdempotency}". Pass --reset-config or matching --webhook-url / --webhook-idempotent flags.`,
    )
    process.exit(1)
  }
  console.error(
    `[demo] Reusing existing ${configPath} (pass --reset-config to overwrite).`,
  )
}

const demoServer = createServer((req, res) => {
  const chunks = []
  req.on("data", (c) => chunks.push(c))
  req.on("end", () => {
    if (req.method === "GET" && req.url === "/feed.xml") {
      res.writeHead(200, {
        "Content-Type": "application/rss+xml; charset=utf-8",
      })
      res.end(SAMPLE_RSS)
      return
    }
    if (req.method === "POST" && req.url === "/sink") {
      const body = Buffer.concat(chunks).toString("utf8")
      console.error(
        `\n[demo-sink] received POST /sink (X-PostPerch-Delivery-Id=${String(req.headers["x-postperch-delivery-id"])}):\n${body}\n`,
      )
      res.writeHead(200, { "Content-Type": "application/json" })
      res.end(JSON.stringify({ ok: true }))
      return
    }
    res.writeHead(404)
    res.end("not found")
  })
})

await new Promise((r) => demoServer.listen(0, "127.0.0.1", () => r(undefined)))
const demoAddr = demoServer.address()
const demoPort =
  typeof demoAddr === "object" && demoAddr !== null ? demoAddr.port : 0
const feedUrl = values.feed ?? `http://127.0.0.1:${demoPort}/feed.xml`
const webhookUrl = values["webhook-url"] ?? `http://127.0.0.1:${demoPort}/sink`

const coreCli = resolve("dist/cli.js")
const rssCli = resolve("plugins/rss-source/dist/cli.js")
const webhookCli = resolve("plugins/webhook-target/dist/cli.js")

let shuttingDown = false
const procs = {
  gateway: undefined,
  webhookWorker: undefined,
  rssOnce: undefined,
}

function stopChild(child, timeoutMs = 3000) {
  if (
    child === undefined ||
    child.exitCode !== null ||
    child.signalCode !== null
  ) {
    return Promise.resolve()
  }
  return new Promise((resolveStop) => {
    const timer = setTimeout(() => {
      if (child.exitCode === null && child.signalCode === null) {
        child.kill("SIGKILL")
      }
      resolveStop(undefined)
    }, timeoutMs)
    child.once("exit", () => {
      clearTimeout(timer)
      resolveStop(undefined)
    })
    child.kill("SIGTERM")
  })
}

async function shutdown(exitCode = 0) {
  if (shuttingDown) {
    return
  }
  shuttingDown = true
  // Stop worker first so in-flight delivery_report can reach the gateway before gateway/sink close.
  // Allow 16s to cover the worker's default 15s graceful shutdown window (min(30s, 10s + 5s)).
  await stopChild(procs.rssOnce, 1000)
  await stopChild(procs.webhookWorker, 16_000)
  await stopChild(procs.gateway, 3000)
  demoServer.close()
  demoServer.closeAllConnections()
  process.exit(exitCode)
}

process.once("SIGINT", () => {
  void shutdown(0)
})
process.once("SIGTERM", () => {
  void shutdown(0)
})

const gateway = spawn(
  process.execPath,
  [
    coreCli,
    "--config",
    configPath,
    "--db",
    dbPath,
    "--transport",
    "http",
    "--host",
    "127.0.0.1",
    "--port",
    values.port,
  ],
  { stdio: ["ignore", "inherit", "pipe"] },
)
procs.gateway = gateway

const postperchUrl = await new Promise((resolveUrl, rejectUrl) => {
  let buf = ""
  let ready = false
  gateway.stderr.on("data", (chunk) => {
    const text = chunk.toString("utf8")
    process.stderr.write(`[gateway] ${text}`)
    if (ready) {
      return
    }
    buf += text
    for (const line of buf.split("\n")) {
      if (!line.trim().startsWith("{")) {
        continue
      }
      try {
        const parsed = JSON.parse(line)
        if (
          parsed.event === "postperch_ready" &&
          typeof parsed.url === "string"
        ) {
          ready = true
          buf = ""
          resolveUrl(parsed.url)
          return
        }
      } catch {
        // Wait for complete JSON line.
      }
    }
  })
  gateway.once("exit", (code) => {
    if (!ready) {
      rejectUrl(new Error(`Gateway exited early with code ${String(code)}`))
    } else if (!shuttingDown) {
      console.error(`[demo] Gateway exited unexpectedly (code=${String(code)})`)
    }
  })
})

const webhookWorker = spawn(
  process.execPath,
  [
    webhookCli,
    "--postperch-url",
    postperchUrl,
    "--target-id",
    "webhook-local",
    "--webhook-url",
    webhookUrl,
    "--idempotency",
    webhookIdempotency,
    "--lease-ttl",
    "30s",
  ],
  { stdio: ["ignore", "inherit", "inherit"] },
)
procs.webhookWorker = webhookWorker
webhookWorker.once("exit", (code) => {
  if (!shuttingDown) {
    console.error(
      `[demo] webhook-target exited unexpectedly (code=${String(code)})`,
    )
  }
})

const rssOnce = spawn(
  process.execPath,
  [
    rssCli,
    "--postperch-url",
    postperchUrl,
    "--source-id",
    "rss-demo",
    "--feed",
    feedUrl,
    "--once",
  ],
  { stdio: ["ignore", "inherit", "inherit"] },
)
procs.rssOnce = rssOnce
const rssExitCode = await new Promise((resolveExit) => {
  rssOnce.once("exit", (code) => resolveExit(code ?? 1))
})
if (rssExitCode !== 0) {
  console.error(`[demo] Initial RSS sync failed (exit code ${rssExitCode})`)
  await shutdown(1)
}

console.error(`
=== PostPerch v0.3 Local Demo Ready ===
MCP Gateway URL : ${postperchUrl}
RSS Feed Synced : ${feedUrl} (source_id=rss-demo)
Webhook Target  : ${webhookUrl} (target_id=webhook-local, idempotency=${webhookIdempotency})
Demo Directory  : ${demoDir}

Connect your MCP Agent to ${postperchUrl} and try:
  1. message_list({ source_id: "rss-demo", triage_status: "untriaged" })
  2. message_triage(...) to dismiss noise / summarize & label important items
  3. delivery_create({ message_id: "...", target_id: "webhook-local", request_id: "demo-1" })
     -> watch [demo-sink] receive the postperch.delivery.v1 webhook immediately!

Press Ctrl+C to stop all processes.
`)
