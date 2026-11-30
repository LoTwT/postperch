import { Server } from "@modelcontextprotocol/sdk/server/index.js"
import {
  CallToolRequestSchema,
  type CallToolResult,
  ListToolsRequestSchema,
} from "@modelcontextprotocol/sdk/types.js"
import { PostPerchError } from "../domain/errors.js"
import type { RequestContext } from "../domain/types.js"
import type { PostPerchService } from "../service/postperch-service.js"
import { getToolDefinitions } from "./tools.js"

export const SERVER_INFO = {
  name: "postperch",
  version: "0.1.0",
} as const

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
  context: RequestContext = {},
): Server {
  const server = new Server(SERVER_INFO, {
    capabilities: {
      tools: {},
    },
  })

  server.setRequestHandler(ListToolsRequestSchema, () => ({
    tools: getToolDefinitions(context),
  }))

  server.setRequestHandler(CallToolRequestSchema, (request) => {
    const { name, arguments: rawArgs } = request.params
    const args: unknown = rawArgs ?? {}

    try {
      switch (name) {
        case "submit_message":
          return okResult(service.submitMessage(args, context))
        case "get_message":
          return okResult(service.getMessage(args))
        case "create_delivery":
          return okResult(service.createDelivery(args))
        case "claim_delivery":
          return okResult(service.claimDelivery(args))
        case "report_delivery":
          return okResult(service.reportDelivery(args))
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

  return server
}
