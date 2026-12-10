#!/usr/bin/env node
import {
  defaultStderrLogger,
  parseCliArgs,
  startWebInboxServer,
} from "./server/index.js"

async function main(): Promise<void> {
  const config = parseCliArgs(process.argv.slice(2), process.env)
  const running = await startWebInboxServer({
    postperchUrl: config.postperchUrl.toString(),
    host: config.host,
    port: config.port,
    logger: defaultStderrLogger,
  })

  defaultStderrLogger({
    event: "web_inbox_ready",
    url: running.url,
    postperch_url: config.sanitizedPostperchUrl,
    gateway_connected: running.hub.isConnected,
  })

  let shuttingDown = false
  const shutdown = (signal: string) => {
    if (shuttingDown) {
      return
    }
    shuttingDown = true
    defaultStderrLogger({
      level: "info",
      event: "web_inbox_stopping",
      signal,
    })
    void running.close().finally(() => {
      process.exit(0)
    })
  }

  process.once("SIGINT", () => {
    shutdown("SIGINT")
  })
  process.once("SIGTERM", () => {
    shutdown("SIGTERM")
  })
}

main().catch((error: unknown) => {
  defaultStderrLogger({
    level: "error",
    event: "web_inbox_fatal",
    error: error instanceof Error ? error.message : String(error),
  })
  process.exit(1)
})
