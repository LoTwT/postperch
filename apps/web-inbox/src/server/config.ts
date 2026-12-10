export const DEFAULT_POSTPERCH_URL = "http://127.0.0.1:3721/mcp"
export const DEFAULT_WEB_HOST = "127.0.0.1"
export const DEFAULT_WEB_PORT = 3722

const ALLOWED_BIND_HOSTS = new Set(["127.0.0.1", "::1", "localhost"])

export interface WebInboxCliOptions {
  postperchUrl: string
  host: string
  port: number
}

export interface NormalizedWebInboxConfig {
  postperchUrl: URL
  sanitizedPostperchUrl: string
  host: string
  port: number
}

export function sanitizePostperchUrl(url: URL): string {
  return `${url.origin}${url.pathname}`
}

export function formatListenUrl(host: string, port: number): string {
  const formattedHost = host.includes(":") ? `[${host}]` : host
  return `http://${formattedHost}:${port}`
}

export function validateWebInboxConfig(
  raw: Partial<WebInboxCliOptions>,
): NormalizedWebInboxConfig {
  const postperchUrlRaw = raw.postperchUrl ?? DEFAULT_POSTPERCH_URL
  let postperchUrl: URL
  try {
    postperchUrl = new URL(postperchUrlRaw)
  } catch {
    throw new Error(`Invalid --postperch-url "${postperchUrlRaw}"`)
  }
  if (postperchUrl.protocol !== "http:" && postperchUrl.protocol !== "https:") {
    throw new Error(
      `Invalid --postperch-url "${postperchUrlRaw}": expected http or https`,
    )
  }
  if (postperchUrl.username.length > 0 || postperchUrl.password.length > 0) {
    throw new Error(
      `Invalid --postperch-url "${postperchUrlRaw}": embedded credentials are not allowed`,
    )
  }

  const host = (raw.host ?? DEFAULT_WEB_HOST).trim().toLowerCase()
  if (!ALLOWED_BIND_HOSTS.has(host)) {
    throw new Error(
      `Invalid --host "${raw.host ?? ""}": only loopback hosts (127.0.0.1, ::1, localhost) are allowed`,
    )
  }

  const port = raw.port ?? DEFAULT_WEB_PORT
  if (!Number.isInteger(port) || port < 0 || port > 65_535) {
    throw new Error(
      `Invalid --port "${String(port)}": expected an integer in 0..65535`,
    )
  }

  return {
    postperchUrl,
    sanitizedPostperchUrl: sanitizePostperchUrl(postperchUrl),
    host,
    port,
  }
}

export function parseCliArgs(
  argv: readonly string[],
  env: NodeJS.ProcessEnv = process.env,
): NormalizedWebInboxConfig {
  let postperchUrl = env.POSTPERCH_URL ?? DEFAULT_POSTPERCH_URL
  let host = env.POSTPERCH_WEB_HOST ?? DEFAULT_WEB_HOST
  let portRaw = env.POSTPERCH_WEB_PORT

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i]
    if (arg === undefined) {
      continue
    }
    if (arg === "--postperch-url") {
      const value = argv[i + 1]
      if (value === undefined) {
        throw new Error("Missing value for --postperch-url")
      }
      postperchUrl = value
      i += 1
    } else if (arg.startsWith("--postperch-url=")) {
      postperchUrl = arg.slice("--postperch-url=".length)
    } else if (arg === "--host") {
      const value = argv[i + 1]
      if (value === undefined) {
        throw new Error("Missing value for --host")
      }
      host = value
      i += 1
    } else if (arg.startsWith("--host=")) {
      host = arg.slice("--host=".length)
    } else if (arg === "--port") {
      const value = argv[i + 1]
      if (value === undefined) {
        throw new Error("Missing value for --port")
      }
      portRaw = value
      i += 1
    } else if (arg.startsWith("--port=")) {
      portRaw = arg.slice("--port=".length)
    } else {
      throw new Error(`Unknown CLI argument: "${arg}"`)
    }
  }

  let port = DEFAULT_WEB_PORT
  if (portRaw !== undefined) {
    if (!/^\d+$/.test(portRaw.trim())) {
      throw new Error(`Invalid --port "${portRaw}": expected an integer`)
    }
    port = Number.parseInt(portRaw.trim(), 10)
  }

  return validateWebInboxConfig({ postperchUrl, host, port })
}
