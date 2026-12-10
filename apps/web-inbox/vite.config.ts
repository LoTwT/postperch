import type { IncomingMessage, ServerResponse } from "node:http"
import type { AddressInfo } from "node:net"
import { defineConfig, type Plugin, type UserConfig } from "vite"

const LOOPBACK_HOSTS = new Set(["127.0.0.1", "localhost", "[::1]"])
export const DEV_API_PROXY_PATTERN = "^/api(?:/|$)"
const DEV_API_PROXY_REGEX = /^\/api(?:\/|$|\?)/

export function isDevApiProxyPath(url: string): boolean {
  return DEV_API_PROXY_REGEX.test(url)
}

function isAllowedDevHost(
  hostHeader: string | undefined,
  port: number,
): boolean {
  if (typeof hostHeader !== "string" || hostHeader.length === 0) {
    return false
  }
  const normalized = hostHeader.toLowerCase()
  for (const host of LOOPBACK_HOSTS) {
    if (normalized === `${host}:${port}`) {
      return true
    }
  }
  return false
}

function sendJsonError(
  res: ServerResponse,
  status: number,
  code: string,
  message: string,
): void {
  res.statusCode = status
  res.setHeader("content-type", "application/json; charset=utf-8")
  res.end(JSON.stringify({ error: { code, message } }))
}

export function createDevProxySecurityPlugin(fallbackPort: number): Plugin {
  return {
    name: "postperch-dev-proxy-security",
    configureServer(server) {
      server.middlewares.use(
        (req: IncomingMessage, res: ServerResponse, next: () => void) => {
          const url = req.url ?? ""
          if (!isDevApiProxyPath(url)) {
            next()
            return
          }

          const addr = server.httpServer?.address()
          const actualPort =
            addr !== null && typeof addr === "object"
              ? (addr as AddressInfo).port
              : fallbackPort

          const hostHeader = req.headers.host
          if (!isAllowedDevHost(hostHeader, actualPort)) {
            sendJsonError(
              res,
              403,
              "forbidden_host",
              "Host header is not an allowed loopback dev origin",
            )
            return
          }

          const method = (req.method ?? "GET").toUpperCase()
          if (method !== "GET" && method !== "HEAD") {
            const origin = req.headers.origin
            const expectedOrigin = `http://${hostHeader?.toLowerCase()}`
            if (
              typeof origin !== "string" ||
              origin.toLowerCase() !== expectedOrigin
            ) {
              sendJsonError(
                res,
                403,
                "forbidden_origin",
                "Write request requires exact same-origin dev Origin header",
              )
              return
            }
          }

          next()
        },
      )
    },
  }
}

export function createWebInboxViteConfig(options?: {
  devHost?: string
  devPort?: number
  bffOrigin?: string
}): UserConfig {
  const devHost =
    options?.devHost ?? process.env.POSTPERCH_WEB_DEV_HOST ?? "127.0.0.1"
  const devPort =
    options?.devPort ??
    Number.parseInt(process.env.POSTPERCH_WEB_DEV_PORT ?? "5173", 10)
  const bffOrigin =
    options?.bffOrigin ??
    process.env.POSTPERCH_WEB_BFF_URL ??
    "http://127.0.0.1:3722"

  return {
    plugins: [createDevProxySecurityPlugin(devPort)],
    oxc: {
      jsx: {
        runtime: "automatic",
        importSource: "preact",
      },
    },
    build: {
      outDir: "dist/public",
      emptyOutDir: true,
    },
    server: {
      host: devHost,
      port: devPort,
      strictPort: devPort !== 0,
      proxy: {
        [DEV_API_PROXY_PATTERN]: {
          target: bffOrigin,
          changeOrigin: true,
          configure(proxy) {
            proxy.on("proxyReq", (proxyReq, req) => {
              // Origin has already been strictly validated by createDevProxySecurityPlugin.
              if (typeof req.headers.origin === "string") {
                proxyReq.setHeader("origin", bffOrigin)
              }
            })
          },
        },
      },
    },
  }
}

export default defineConfig(() => createWebInboxViteConfig())
