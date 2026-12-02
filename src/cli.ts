#!/usr/bin/env node
import { readFileSync } from "node:fs"
import { parseArgs } from "node:util"
import { parsePostPerchConfig, validateBoundSourceId } from "./domain/config.js"
import { startHttpServer } from "./mcp/http.js"
import { startStdioServer } from "./mcp/stdio.js"
import { PostPerchService } from "./service/postperch-service.js"
import { SqliteStore } from "./store/sqlite-store.js"

interface CliOptions {
  configPath: string
  dbPath: string
  transport: "stdio" | "http"
  host: string
  port: number
  boundSourceId?: string
}

function parseCliOptions(argv: string[]): CliOptions {
  const { values } = parseArgs({
    args: argv,
    strict: true,
    options: {
      "config": { type: "string" },
      "db": { type: "string" },
      "transport": { type: "string", default: "stdio" },
      "host": { type: "string", default: "127.0.0.1" },
      "port": { type: "string", default: "3721" },
      "bound-source": { type: "string" },
    },
  })

  const configPath = values.config ?? process.env.POSTPERCH_CONFIG
  if (!configPath || configPath.trim().length === 0) {
    throw new Error("Missing required --config <path> (or POSTPERCH_CONFIG)")
  }

  const dbPath = values.db ?? process.env.POSTPERCH_DB
  if (!dbPath || dbPath.trim().length === 0) {
    throw new Error("Missing required --db <path> (or POSTPERCH_DB)")
  }

  const transport = values.transport
  if (transport !== "stdio" && transport !== "http") {
    throw new Error(
      `Invalid --transport "${transport}": expected "stdio" or "http"`,
    )
  }

  const port = Number(values.port)
  if (!Number.isInteger(port) || port < 0 || port > 65535) {
    throw new Error(`Invalid --port "${values.port}"`)
  }

  const envBoundSource = process.env.POSTPERCH_BOUND_SOURCE
  const boundSourceId =
    values["bound-source"] !== undefined
      ? values["bound-source"]
      : envBoundSource !== undefined && envBoundSource.length > 0
        ? envBoundSource
        : undefined

  const result: CliOptions = {
    configPath,
    dbPath,
    transport,
    host: values.host,
    port,
  }
  if (boundSourceId !== undefined) {
    result.boundSourceId = boundSourceId
  }
  return result
}

async function main(): Promise<void> {
  const options = parseCliOptions(process.argv.slice(2))
  const rawConfig: unknown = JSON.parse(
    readFileSync(options.configPath, "utf8"),
  )
  const config = parsePostPerchConfig(rawConfig)
  validateBoundSourceId(config, options.boundSourceId)

  const store = new SqliteStore({
    dbPath: options.dbPath,
    config,
  })
  const service = new PostPerchService(config, store)

  // Settle leases expired during downtime before accepting any MCP traffic.
  const recovered = service.recoverOnStartup()
  const context =
    options.boundSourceId === undefined
      ? {}
      : { boundSourceId: options.boundSourceId }

  let closeTransport: () => Promise<void> = () => Promise.resolve()
  let shuttingDown = false
  const shutdown = async () => {
    if (shuttingDown) {
      return
    }
    shuttingDown = true
    try {
      await closeTransport()
    } finally {
      service.close()
    }
  }

  if (options.transport === "http") {
    service.enableLeaseTimer()
    const handle = await startHttpServer(service, {
      host: options.host,
      port: options.port,
      context,
    })
    closeTransport = () => handle.close()
    console.error(
      JSON.stringify({
        event: "postperch_ready",
        transport: "http",
        url: handle.url,
        recovered_expired_leases: recovered,
      }),
    )
  } else {
    const handle = await startStdioServer(service, {
      context,
      onClose: () => {
        void shutdown().finally(() => process.exit(0))
      },
    })
    closeTransport = () => handle.close()
    console.error(
      JSON.stringify({
        event: "postperch_ready",
        transport: "stdio",
        recovered_expired_leases: recovered,
      }),
    )
  }

  process.once("SIGINT", () => {
    void shutdown().finally(() => process.exit(0))
  })
  process.once("SIGTERM", () => {
    void shutdown().finally(() => process.exit(0))
  })
}

main().catch((error: unknown) => {
  console.error(error instanceof Error ? error.message : String(error))
  process.exit(1)
})
