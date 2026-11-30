import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js"
import type { RequestContext } from "../domain/types.js"
import type { PostPerchService } from "../service/postperch-service.js"
import { createMcpServer } from "./server.js"

export interface StdioServerOptions {
  context?: RequestContext
  onClose?: () => void
}

export interface StdioServerHandle {
  close(): Promise<void>
}

export async function startStdioServer(
  service: PostPerchService,
  options: StdioServerOptions = {},
): Promise<StdioServerHandle> {
  const server = createMcpServer(service, options.context ?? {})
  const transport = new StdioServerTransport()
  if (options.onClose) {
    server.onclose = options.onClose
  }
  await server.connect(transport)

  return {
    async close() {
      await server.close()
    },
  }
}
