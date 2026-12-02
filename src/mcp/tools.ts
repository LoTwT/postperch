import type { Tool } from "@modelcontextprotocol/sdk/types.js"
import { ALL_EVENT_TYPES } from "../domain/events.js"
import type { RequestContext } from "../domain/types.js"

export function getToolDefinitions(context: RequestContext = {}): Tool[] {
  const createRequired =
    context.boundSourceId === undefined
      ? ["source_id", "external_id", "kind", "title", "content", "content_type"]
      : ["external_id", "kind", "title", "content", "content_type"]

  return [
    {
      name: "message_create",
      description:
        "Ingest an inbound message into PostPerch with idempotent deduplication on (source_id, external_id).",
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
        required: createRequired,
      },
    },
    {
      name: "message_get",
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
      name: "message_list",
      description:
        "List messages in the inbox with optional filters and stable keyset pagination ordered by (received_at DESC, id DESC).",
      inputSchema: {
        type: "object",
        properties: {
          source_id: { type: "string" },
          kind: { type: "string" },
          read_status: { type: "string", enum: ["unread", "read"] },
          triage_status: {
            type: "string",
            enum: ["untriaged", "triaged", "archived", "dismissed"],
          },
          triaged_by: { type: "string", enum: ["human", "agent"] },
          label: { type: "string" },
          received_after: {
            type: "string",
            description:
              "Inclusive lower bound RFC 3339 timestamp with timezone.",
          },
          received_before: {
            type: "string",
            description:
              "Inclusive upper bound RFC 3339 timestamp with timezone.",
          },
          limit: { type: "integer", minimum: 1, maximum: 100 },
          cursor: { type: "string" },
        },
      },
    },
    {
      name: "message_set_read",
      description:
        "Mark a message as read or unread without altering triage or delivery state.",
      inputSchema: {
        type: "object",
        properties: {
          message_id: { type: "string" },
          read: { type: "boolean" },
        },
        required: ["message_id", "read"],
      },
    },
    {
      name: "message_triage",
      description:
        "Update a message's triage status, optional summary, and optional labels as human or agent.",
      inputSchema: {
        type: "object",
        properties: {
          message_id: { type: "string" },
          triage_status: {
            type: "string",
            enum: ["untriaged", "triaged", "archived", "dismissed"],
          },
          actor: { type: "string", enum: ["human", "agent"] },
          summary: {
            type: ["string", "null"],
            description:
              'Optional summary text; pass "" or null to clear, omit to preserve.',
          },
          labels: {
            type: "array",
            items: { type: "string" },
            description:
              "Optional labels array; replaces existing labels when provided, omit to preserve.",
          },
          override_human: {
            type: "boolean",
            description:
              "Required true for agent to overwrite a non-untriaged human triage decision.",
          },
        },
        required: ["message_id", "triage_status", "actor"],
      },
    },
    {
      name: "delivery_create",
      description:
        "Explicitly create a pending delivery for a message to a configured target with global request_id idempotency.",
      inputSchema: {
        type: "object",
        properties: {
          message_id: { type: "string" },
          target_id: { type: "string" },
          request_id: { type: "string" },
        },
        required: ["message_id", "target_id", "request_id"],
      },
    },
    {
      name: "delivery_get",
      description:
        "Read a single delivery by ID after settling its lease if expired.",
      inputSchema: {
        type: "object",
        properties: {
          delivery_id: { type: "string" },
        },
        required: ["delivery_id"],
      },
    },
    {
      name: "delivery_list",
      description:
        "Settle expired leases in scope and list deliveries ordered by (created_at DESC, id DESC) with cursor pagination.",
      inputSchema: {
        type: "object",
        properties: {
          message_id: { type: "string" },
          target_id: { type: "string" },
          status: {
            type: "string",
            enum: ["pending", "claimed", "delivered", "failed", "unknown"],
          },
          finalized_by: { type: "string", enum: ["sender", "lease_expired"] },
          limit: { type: "integer", minimum: 1, maximum: 100 },
          cursor: { type: "string" },
        },
      },
    },
    {
      name: "delivery_claim",
      description:
        "Settle expired leases for a configured target and atomically claim the earliest pending delivery by (updated_at ASC, created_at ASC, id ASC).",
      inputSchema: {
        type: "object",
        properties: {
          target_id: { type: "string" },
        },
        required: ["target_id"],
      },
    },
    {
      name: "delivery_report",
      description:
        "Report the terminal outcome (delivered, failed, or unknown) of an active delivery claim.",
      inputSchema: {
        type: "object",
        properties: {
          delivery_id: { type: "string" },
          claim_id: { type: "string" },
          outcome: {
            type: "string",
            enum: ["delivered", "failed", "unknown"],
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
    {
      name: "event_list",
      description:
        "Read durable domain events after a sequence cursor for catch-up or replay.",
      inputSchema: {
        type: "object",
        properties: {
          after_seq: { type: "integer", minimum: 0 },
          types: {
            type: "array",
            minItems: 1,
            items: { type: "string", enum: [...ALL_EVENT_TYPES] },
          },
          source_id: { type: "string" },
          target_id: { type: "string" },
          limit: { type: "integer", minimum: 1, maximum: 100 },
        },
      },
    },
  ]
}
