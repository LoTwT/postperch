import { readFileSync } from "node:fs"
import { Server } from "@modelcontextprotocol/sdk/server/index.js"
import {
  CallToolRequestSchema,
  type CallToolResult,
  ErrorCode as McpErrorCode,
  ListResourcesRequestSchema,
  ListResourceTemplatesRequestSchema,
  ListToolsRequestSchema,
  McpError,
  ReadResourceRequestSchema,
  SubscribeRequestSchema,
  UnsubscribeRequestSchema,
} from "@modelcontextprotocol/sdk/types.js"
import { PostPerchError } from "../domain/errors.js"
import {
  buildTargetPendingUri,
  canonicalResourceUri,
  parseResourceUri,
  RESOURCE_TEMPLATE_TARGET_PENDING,
  RESOURCE_URI_EVENTS,
  RESOURCE_URI_INBOX,
} from "../domain/events.js"
import type { RequestContext } from "../domain/types.js"
import type { PostPerchService } from "../service/postperch-service.js"
import { getToolDefinitions } from "./tools.js"

function readPackageVersion(): string {
  const raw = readFileSync(
    new URL("../../package.json", import.meta.url),
    "utf8",
  )
  const parsed = JSON.parse(raw) as { version?: unknown }
  if (
    typeof parsed.version !== "string" ||
    parsed.version.trim().length === 0
  ) {
    throw new Error("Invalid package.json: missing non-empty version")
  }
  return parsed.version
}

export const SERVER_INFO = {
  name: "postperch",
  version: readPackageVersion(),
} as const

export interface CreateMcpServerOptions {
  context?: RequestContext
  onClose?: () => void
}

function okResult(payload: object): CallToolResult {
  return {
    content: [{ type: "text", text: JSON.stringify(payload) }],
    structuredContent: payload as Record<string, unknown>,
  }
}

function errorResult(code: string, message: string): CallToolResult {
  const payload = { error: { code, message } }
  return {
    isError: true,
    content: [{ type: "text", text: JSON.stringify(payload) }],
    structuredContent: payload,
  }
}

export function createMcpServer(
  service: PostPerchService,
  options: CreateMcpServerOptions = {},
): Server {
  const context = options.context ?? {}
  // Keyed by canonical URI so alternate percent-encodings cannot double-subscribe the same resource.
  const subscriptions = new Map<
    string,
    { clientUri: string; unsubscribe: () => void }
  >()

  const server = new Server(SERVER_INFO, {
    capabilities: {
      tools: {},
      resources: {
        subscribe: true,
      },
    },
  })

  const cleanupSubscriptions = () => {
    for (const entry of subscriptions.values()) {
      entry.unsubscribe()
    }
    subscriptions.clear()
  }

  server.onclose = () => {
    cleanupSubscriptions()
    options.onClose?.()
  }

  server.setRequestHandler(ListToolsRequestSchema, () => ({
    tools: getToolDefinitions(context),
  }))

  server.setRequestHandler(CallToolRequestSchema, (request) => {
    const { name, arguments: rawArgs } = request.params
    const args: unknown = rawArgs ?? {}

    try {
      switch (name) {
        case "message_create":
          return okResult(service.messageCreate(args, context))
        case "message_get":
          return okResult(service.messageGet(args))
        case "message_list":
          return okResult(service.messageList(args))
        case "message_set_read":
          return okResult(service.messageSetRead(args))
        case "message_triage":
          return okResult(service.messageTriage(args))
        case "delivery_create":
          return okResult(service.deliveryCreate(args))
        case "delivery_get":
          return okResult(service.deliveryGet(args))
        case "delivery_list":
          return okResult(service.deliveryList(args))
        case "delivery_claim":
          return okResult(service.deliveryClaim(args))
        case "delivery_report":
          return okResult(service.deliveryReport(args))
        case "event_list":
          return okResult(service.eventList(args))
        default:
          return errorResult("invalid_argument", `Unknown tool: "${name}"`)
      }
    } catch (error) {
      if (error instanceof PostPerchError) {
        return errorResult(error.code, error.message)
      }
      throw error
    }
  })

  server.setRequestHandler(ListResourcesRequestSchema, () => {
    const resources = [
      {
        uri: RESOURCE_URI_EVENTS,
        name: "events",
        description: "Global PostPerch event watermark.",
        mimeType: "application/json",
      },
      {
        uri: RESOURCE_URI_INBOX,
        name: "inbox",
        description: "Message inbox event watermark (message.*).",
        mimeType: "application/json",
      },
      ...[...service.config.targets.keys()].map((targetId) => ({
        uri: buildTargetPendingUri(targetId),
        name: `target-pending:${targetId}`,
        description: `Pending delivery watermark for target "${targetId}".`,
        mimeType: "application/json",
      })),
    ]
    return { resources }
  })

  server.setRequestHandler(ListResourceTemplatesRequestSchema, () => ({
    resourceTemplates: [
      {
        uriTemplate: RESOURCE_TEMPLATE_TARGET_PENDING,
        name: "target-pending",
        description:
          "Pending delivery watermark for a configured target (target_id must be percent-encoded).",
        mimeType: "application/json",
      },
    ],
  }))

  server.setRequestHandler(ReadResourceRequestSchema, (request) => {
    const { uri } = request.params
    try {
      const watermark = service.readResource(uri)
      return {
        contents: [
          {
            uri,
            mimeType: "application/json",
            text: JSON.stringify(watermark),
          },
        ],
      }
    } catch (error) {
      if (error instanceof PostPerchError) {
        throw new McpError(McpErrorCode.InvalidParams, error.message)
      }
      throw error
    }
  })

  server.setRequestHandler(SubscribeRequestSchema, (request) => {
    const { uri } = request.params
    let canonicalUri: string
    try {
      canonicalUri = canonicalResourceUri(service.resolveResourceUri(uri))
    } catch (error) {
      if (error instanceof PostPerchError) {
        throw new McpError(McpErrorCode.InvalidParams, error.message)
      }
      throw error
    }

    const existing = subscriptions.get(canonicalUri)
    if (existing !== undefined) {
      existing.clientUri = uri
    } else {
      const unsubscribe = service.subscribeResource(canonicalUri, () => {
        const active = subscriptions.get(canonicalUri)
        if (active === undefined) {
          return
        }
        void server.sendResourceUpdated({ uri: active.clientUri }).catch(() => {
          // Ignore transient send errors when client SSE stream is disconnected; client catches up via event_list / delivery_claim.
        })
      })
      subscriptions.set(canonicalUri, { clientUri: uri, unsubscribe })
    }
    return {}
  })

  server.setRequestHandler(UnsubscribeRequestSchema, (request) => {
    const { uri } = request.params
    const parsed = parseResourceUri(uri)
    if (parsed !== null) {
      const canonicalUri = canonicalResourceUri(parsed)
      const entry = subscriptions.get(canonicalUri)
      if (entry !== undefined) {
        entry.unsubscribe()
        subscriptions.delete(canonicalUri)
      }
    }
    return {}
  })

  return server
}
