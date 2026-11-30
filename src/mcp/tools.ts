import type { Tool } from "@modelcontextprotocol/sdk/types.js"
import type { RequestContext } from "../domain/types.js"

export function getToolDefinitions(context: RequestContext = {}): Tool[] {
  const submitRequired =
    context.boundSourceId === undefined
      ? ["source_id", "external_id", "kind", "title", "content", "content_type"]
      : ["external_id", "kind", "title", "content", "content_type"]

  return [
    {
      name: "submit_message",
      description:
        "Submit an inbound message to PostPerch with idempotent deduplication on (source_id, external_id).",
      inputSchema: {
        type: "object",
        properties: {
          source_id: {
            type: "string",
            description:
              "Configured source instance identifier. Optional when the connection/process has a trusted source binding.",
          },
          external_id: {
            type: "string",
            description: "Stable message identifier within the source.",
          },
          kind: { type: "string", description: "Message kind." },
          title: { type: "string", description: "Message title." },
          content: { type: "string", description: "Message content body." },
          content_type: {
            type: "string",
            enum: ["text/plain", "text/markdown", "text/html"],
            description: "Content MIME type.",
          },
          occurred_at: {
            type: "string",
            description: "Optional RFC 3339 timestamp with timezone.",
          },
          original_url: {
            type: "string",
            description: "Optional source URL.",
          },
          metadata: {
            type: "object",
            description: "Optional JSON object metadata.",
          },
        },
        required: submitRequired,
      },
    },
    {
      name: "get_message",
      description:
        "Read a stored message and its associated deliveries after settling any expired leases.",
      inputSchema: {
        type: "object",
        properties: {
          message_id: { type: "string", description: "Message ID." },
        },
        required: ["message_id"],
      },
    },
    {
      name: "create_delivery",
      description:
        "Explicitly create a pending delivery for a message to a configured target with global request_id idempotency.",
      inputSchema: {
        type: "object",
        properties: {
          message_id: { type: "string", description: "Message ID." },
          target_id: {
            type: "string",
            description: "Configured target identifier.",
          },
          request_id: {
            type: "string",
            description: "Globally unique idempotency key for this delivery.",
          },
        },
        required: ["message_id", "target_id", "request_id"],
      },
    },
    {
      name: "claim_delivery",
      description:
        "Settle expired leases for a configured target and atomically claim the earliest pending delivery.",
      inputSchema: {
        type: "object",
        properties: {
          target_id: {
            type: "string",
            description: "Configured target identifier.",
          },
        },
        required: ["target_id"],
      },
    },
    {
      name: "report_delivery",
      description:
        "Report the terminal outcome (delivered, failed, or unknown) of an active delivery claim.",
      inputSchema: {
        type: "object",
        properties: {
          delivery_id: { type: "string", description: "Delivery ID." },
          claim_id: { type: "string", description: "Active claim ID." },
          outcome: {
            type: "string",
            enum: ["delivered", "failed", "unknown"],
            description: "Terminal delivery outcome.",
          },
          receipt: {
            type: "object",
            description:
              "Required non-empty JSON object when outcome is delivered; forbidden otherwise.",
          },
          error: {
            type: "object",
            properties: {
              code: { type: "string" },
              message: { type: "string" },
              details: {},
            },
            required: ["code", "message"],
            description:
              "Required when outcome is failed, optional when unknown, forbidden when delivered.",
          },
        },
        required: ["delivery_id", "claim_id", "outcome"],
      },
    },
  ]
}
