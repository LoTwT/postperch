package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ToolMessageList   = "message_list"
	ToolMessageGet    = "message_get"
	ToolMessageTriage = "message_triage"
	ToolEventList     = "event_list"
)

var (
	messageListAllowedKeys = map[string]struct{}{
		"source_id":       {},
		"kind":            {},
		"read_status":     {},
		"triage_status":   {},
		"triaged_by":      {},
		"label":           {},
		"received_after":  {},
		"received_before": {},
		"limit":           {},
		"cursor":          {},
	}
	messageGetAllowedKeys = map[string]struct{}{
		"message_id": {},
	}
	messageTriageAllowedKeys = map[string]struct{}{
		"message_id":        {},
		"triage_status":     {},
		"actor":             {},
		"expected_revision": {},
		"summary":           {},
		"labels":            {},
	}
	eventListAllowedKeys = map[string]struct{}{
		"after_seq": {},
		"types":     {},
		"source_id": {},
		"target_id": {},
		"limit":     {},
	}
)

type messageGetArgs struct {
	MessageID string `json:"message_id"`
}

// DeliverySummary is the sanitized delivery projection exposed to external MCP agents (R3).
// Internal execution fields (claim_id, request_id, lease_expires_at, receipt, error,
// target_instance_id, config_revision, target_idempotency, send_attempted, finalized_by)
// are strictly excluded.
type DeliverySummary struct {
	ID           string                `json:"id"`
	TargetID     string                `json:"target_id"`
	Status       domain.DeliveryStatus `json:"status"`
	AttemptCount int                   `json:"attempt_count"`
	MaxAttempts  int                   `json:"max_attempts"`
	CreatedAt    string                `json:"created_at"`
	UpdatedAt    string                `json:"updated_at"`
	DeliveredAt  *string               `json:"delivered_at,omitempty"`
}

// MessageGetMCPOutput is the external MCP response payload for message_get.
type MessageGetMCPOutput struct {
	Message    domain.Message    `json:"message"`
	Deliveries []DeliverySummary `json:"deliveries"`
}

func toDeliverySummary(d domain.Delivery) DeliverySummary {
	summary := DeliverySummary{
		ID:           d.ID,
		TargetID:     d.TargetID,
		Status:       d.Status,
		AttemptCount: d.AttemptCount,
		MaxAttempts:  d.MaxAttempts,
		CreatedAt:    d.CreatedAt,
		UpdatedAt:    d.UpdatedAt,
	}
	if d.Status == domain.DeliveryStatusDelivered {
		deliveredAt := d.UpdatedAt
		summary.DeliveredAt = &deliveredAt
	}
	return summary
}

// messageTriageArgs intentionally excludes override_human so external MCP agents cannot
// pass or bypass human triage protection. Unknown fields and case-folded aliases are
// rejected by decodeStrictJSONObject.
type messageTriageArgs struct {
	MessageID        string                      `json:"message_id"`
	TriageStatus     domain.TriageStatus         `json:"triage_status"`
	Actor            json.RawMessage             `json:"actor,omitempty"`
	ExpectedRevision *int64                      `json:"expected_revision"`
	Summary          domain.FieldPatch[string]   `json:"summary,omitzero"`
	Labels           domain.FieldPatch[[]string] `json:"labels,omitzero"`
}

type messageTriageOutput struct {
	Message domain.Message `json:"message"`
}

type toolErrorEnvelope struct {
	Error *domain.Error `json:"error"`
}

func registerWhitelistedTools(server *mcp.Server, st *store.SQLiteStore) {
	server.AddTool(&mcp.Tool{
		Name:        ToolMessageList,
		Description: "List messages in the inbox with optional filters and stable keyset pagination ordered by (received_at DESC, id DESC).",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"source_id": { "type": "string" },
				"kind": { "type": "string" },
				"read_status": { "type": "string", "enum": ["unread", "read"] },
				"triage_status": { "type": "string", "enum": ["untriaged", "triaged", "archived", "dismissed"] },
				"triaged_by": { "type": "string", "enum": ["human", "agent"] },
				"label": { "type": "string" },
				"received_after": { "type": "string", "description": "Inclusive lower bound RFC 3339 timestamp with timezone." },
				"received_before": { "type": "string", "description": "Inclusive upper bound RFC 3339 timestamp with timezone." },
				"limit": { "type": "integer", "minimum": 1, "maximum": 100 },
				"cursor": { "type": "string" }
			}
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in domain.MessageListInput
		if err := decodeStrictJSONObject(req.Params.Arguments, messageListAllowedKeys, &in, true); err != nil {
			return domainErrorToolResult(err), nil
		}
		out, err := st.MessageList(ctx, in)
		if err != nil {
			return handleStoreToolError(err)
		}
		if out.Messages == nil {
			out.Messages = []domain.Message{}
		}
		return okToolResult(out)
	})

	server.AddTool(&mcp.Tool{
		Name:        ToolMessageGet,
		Description: "Read a single message by primary key message_id along with its associated delivery summaries.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"message_id": { "type": "string", "description": "Message ID." }
			},
			"required": ["message_id"]
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args messageGetArgs
		if err := decodeStrictJSONObject(req.Params.Arguments, messageGetAllowedKeys, &args, false); err != nil {
			return domainErrorToolResult(err), nil
		}
		out, err := st.MessageGet(ctx, args.MessageID)
		if err != nil {
			return handleStoreToolError(err)
		}
		summaries := make([]DeliverySummary, 0, len(out.Deliveries))
		for _, del := range out.Deliveries {
			summaries = append(summaries, toDeliverySummary(del))
		}
		return okToolResult(MessageGetMCPOutput{
			Message:    out.Message,
			Deliveries: summaries,
		})
	})

	server.AddTool(&mcp.Tool{
		Name:        ToolMessageTriage,
		Description: "Atomically update a message's triage status, summary, and labels as agent with expected_revision CAS and human triage protection.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"message_id": { "type": "string" },
				"triage_status": { "type": "string", "enum": ["untriaged", "triaged", "archived", "dismissed"] },
				"actor": { "type": "string", "enum": ["agent"], "description": "Optional; external MCP always enforces actor = \"agent\"." },
				"expected_revision": { "type": "integer", "minimum": 0, "description": "Expected message triage_revision for optimistic concurrency CAS." },
				"summary": { "type": ["string", "null"], "description": "Tri-state patch: omit to preserve, null to clear, non-empty string to set." },
				"labels": {
					"type": ["array", "null"],
					"items": { "type": "string" },
					"description": "Tri-state patch: omit to preserve, null or [] to clear, non-empty string array to replace."
				}
			},
			"required": ["message_id", "triage_status", "expected_revision"]
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args messageTriageArgs
		if err := decodeStrictJSONObject(req.Params.Arguments, messageTriageAllowedKeys, &args, false); err != nil {
			return domainErrorToolResult(err), nil
		}
		if args.Actor != nil {
			var actor string
			if err := json.Unmarshal(args.Actor, &actor); err != nil || actor != string(domain.TriageActorAgent) {
				return domainErrorToolResult(domain.InvalidArgument(`actor must be "agent" (or omitted) on external MCP`)), nil
			}
		}
		if args.ExpectedRevision == nil {
			return domainErrorToolResult(domain.InvalidArgument("expected_revision is required")), nil
		}

		msg, err := st.MessageTriage(ctx, domain.MessageTriageInput{
			MessageID:        args.MessageID,
			TriageStatus:     args.TriageStatus,
			Actor:            domain.TriageActorAgent,
			ExpectedRevision: *args.ExpectedRevision,
			Summary:          args.Summary,
			Labels:           args.Labels,
		})
		if err != nil {
			return handleStoreToolError(err)
		}
		return okToolResult(messageTriageOutput{Message: msg})
	})

	server.AddTool(&mcp.Tool{
		Name:        ToolEventList,
		Description: "Read durable domain events after a sequence cursor within a single read-only snapshot transaction.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"after_seq": { "type": "integer", "minimum": 0 },
				"types": {
					"type": "array",
					"minItems": 1,
					"items": {
						"type": "string",
						"enum": [
							"message.received",
							"message.read_changed",
							"message.triaged",
							"delivery.pending",
							"delivery.claimed",
							"delivery.delivered",
							"delivery.failed",
							"delivery.unknown"
						]
					}
				},
				"source_id": { "type": "string" },
				"target_id": { "type": "string" },
				"limit": { "type": "integer", "minimum": 1, "maximum": 100 }
			}
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in domain.EventListInput
		if err := decodeStrictJSONObject(req.Params.Arguments, eventListAllowedKeys, &in, true); err != nil {
			return domainErrorToolResult(err), nil
		}
		out, err := st.EventList(ctx, in)
		if err != nil {
			return handleStoreToolError(err)
		}
		if out.Events == nil {
			out.Events = []domain.DomainEvent{}
		}
		return okToolResult(out)
	})
}

func okToolResult(payload any) (*mcp.CallToolResult, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("mcpserver: marshal tool result: %w", err)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(encoded)},
		},
		StructuredContent: payload,
	}, nil
}

func handleStoreToolError(err error) (*mcp.CallToolResult, error) {
	var domErr *domain.Error
	if errors.As(err, &domErr) {
		return domainErrorToolResult(domErr), nil
	}
	return nil, err
}

func domainErrorToolResult(err error) *mcp.CallToolResult {
	var domErr *domain.Error
	if !errors.As(err, &domErr) {
		domErr = domain.InvalidArgument(err.Error())
	}
	envelope := toolErrorEnvelope{Error: domErr}
	encoded, marshalErr := json.Marshal(envelope)
	if marshalErr != nil {
		encoded = []byte(`{"error":{"code":"invalid_argument","message":"failed to encode error"}}`)
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(encoded)},
		},
		StructuredContent: envelope,
	}
}
