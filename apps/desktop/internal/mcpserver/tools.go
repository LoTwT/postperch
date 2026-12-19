package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ToolEntityList   = "entity_list"
	ToolEntityGet    = "entity_get"
	ToolEntityTriage = "entity_triage"
	ToolMessageGet   = "message_get"
	ToolEventList    = "event_list"
)

var (
	entityListAllowedKeys = map[string]struct{}{
		"source_key":    {},
		"kind":          {},
		"read_status":   {},
		"triage_status": {},
		"triaged_by":    {},
		"label":         {},
		"query":         {},
		"limit":         {},
		"cursor":        {},
	}
	entityGetAllowedKeys = map[string]struct{}{
		"entity_id":              {},
		"observations_limit":     {},
		"before_observation_seq": {},
	}
	entityTriageAllowedKeys = map[string]struct{}{
		"entity_id":         {},
		"triage_status":     {},
		"actor":             {},
		"expected_revision": {},
		"based_on_seq":      {},
		"summary":           {},
		"labels":            {},
	}
	entityTriageNullableKeys = map[string]struct{}{
		"summary": {},
		"labels":  {},
	}
	messageGetAllowedKeys = map[string]struct{}{
		"message_id": {},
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

// MessageGetMCPOutput is the external MCP response payload for message_get,
// with bounded delivery summaries (LIMIT 50 + has_more).
type MessageGetMCPOutput struct {
	Message    domain.Message    `json:"message"`
	Deliveries []DeliverySummary `json:"deliveries"`
	HasMore    bool              `json:"has_more"`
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

// entityTriageArgs intentionally excludes override_human so external MCP agents cannot
// pass or bypass human triage protection. Unknown fields, duplicate keys, case-folded aliases,
// and unexpected nulls are rejected by decodeStrictJSONObject.
type entityTriageArgs struct {
	EntityID         string                      `json:"entity_id"`
	TriageStatus     domain.TriageStatus         `json:"triage_status"`
	Actor            json.RawMessage             `json:"actor,omitempty"`
	ExpectedRevision *int64                      `json:"expected_revision"`
	BasedOnSeq       *int64                      `json:"based_on_seq,omitempty"`
	Summary          domain.FieldPatch[string]   `json:"summary,omitzero"`
	Labels           domain.FieldPatch[[]string] `json:"labels,omitzero"`
}

type entityTriageOutput struct {
	Entity domain.Entity `json:"entity"`
}

type toolErrorEnvelope struct {
	Error *domain.Error `json:"error"`
}

func registerWhitelistedTools(server *mcp.Server, st *store.SQLiteStore, logger *slog.Logger) {
	server.AddTool(&mcp.Tool{
		Name:        ToolEntityList,
		Description: "List inbox entities with optional filters, full-text search query, and stable keyset pagination ordered by (last_activity_at DESC, id DESC).",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"source_key": { "type": "string" },
				"kind": { "type": "string", "minLength": 1, "maxLength": 128, "description": "Optional head message kind exact-match filter (1..128 characters, no control characters)." },
				"read_status": { "type": "string", "enum": ["unread", "read"] },
				"triage_status": { "type": "string", "enum": ["untriaged", "triaged", "archived", "dismissed"] },
				"triaged_by": { "type": "string", "enum": ["human", "agent", "system"] },
				"label": { "type": "string" },
				"query": { "type": "string", "maxLength": 200, "description": "Optional full-text search query across title, content, summary, and labels (max 200 runes, max 10 distinct terms, space-separated AND)." },
				"limit": { "type": "integer", "minimum": 1, "maximum": 100 },
				"cursor": { "type": "string" }
			}
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in domain.EntityListInput
		if err := decodeStrictJSONObject(req.Params.Arguments, entityListAllowedKeys, nil, &in, true); err != nil {
			return domainErrorToolResult(err), nil
		}
		excluded, err := st.GetMCPExcludedSourceKeys(ctx)
		if err != nil {
			return handleStoreToolError(logger, ToolEntityList, err)
		}
		in.ExcludeSourceKeys = excluded
		out, err := st.EntityList(ctx, in)
		if err != nil {
			return handleStoreToolError(logger, ToolEntityList, err)
		}
		if out.Entities == nil {
			out.Entities = []domain.EntityListItem{}
		}
		return okToolResult(logger, ToolEntityList, out)
	})

	server.AddTool(&mcp.Tool{
		Name:        ToolEntityGet,
		Description: "Read a single entity by entity_id together with its head message snapshot and bounded recent observations ordered by observation_seq DESC (pure read, zero side effects).",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"entity_id": { "type": "string", "description": "Entity ID." },
				"observations_limit": { "type": "integer", "minimum": 1, "maximum": 50, "description": "Maximum recent observations to return (default 10, max 50)." },
				"before_observation_seq": { "type": "integer", "minimum": 1, "description": "Exclusive upper bound observation_seq for reverse pagination." }
			},
			"required": ["entity_id"]
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in domain.EntityGetInput
		if err := decodeStrictJSONObject(req.Params.Arguments, entityGetAllowedKeys, nil, &in, false); err != nil {
			return domainErrorToolResult(err), nil
		}
		out, err := st.EntityGet(ctx, in)
		if err != nil {
			return handleStoreToolError(logger, ToolEntityGet, err)
		}
		excluded, err := st.GetMCPExcludedSourceKeys(ctx)
		if err != nil {
			return handleStoreToolError(logger, ToolEntityGet, err)
		}
		if slices.Contains(excluded, out.Entity.SourceKey) {
			return domainErrorToolResult(domain.NotFound(fmt.Sprintf("entity %q not found", in.EntityID))), nil
		}
		if out.Observations == nil {
			out.Observations = []domain.EntityObservationSummary{}
		}
		return okToolResult(logger, ToolEntityGet, out)
	})

	server.AddTool(&mcp.Tool{
		Name:        ToolEntityTriage,
		Description: "Atomically update an entity's triage status, summary, and labels as agent with expected_revision CAS, optional based_on_seq staleness guard, and human triage protection.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"entity_id": { "type": "string" },
				"triage_status": { "type": "string", "enum": ["untriaged", "triaged", "archived", "dismissed"] },
				"actor": { "type": "string", "enum": ["agent"], "description": "Optional; external MCP always enforces actor = \"agent\"." },
				"expected_revision": { "type": "integer", "minimum": 0, "description": "Expected entity triage_revision for optimistic concurrency CAS." },
				"based_on_seq": { "type": "integer", "minimum": 1, "description": "Optional entity observation_seq the agent inspected; rejects stale writes with stale_observation." },
				"summary": { "type": ["string", "null"], "description": "Tri-state patch: omit to preserve, null to clear, non-empty string to set." },
				"labels": {
					"type": ["array", "null"],
					"items": { "type": "string" },
					"description": "Tri-state patch: omit to preserve, null or [] to clear, non-empty string array to replace."
				}
			},
			"required": ["entity_id", "triage_status", "expected_revision"]
		}`),
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args entityTriageArgs
		if err := decodeStrictJSONObject(req.Params.Arguments, entityTriageAllowedKeys, entityTriageNullableKeys, &args, false); err != nil {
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

		ent, err := st.EntityTriage(ctx, domain.EntityTriageInput{
			EntityID:            args.EntityID,
			TriageStatus:        args.TriageStatus,
			Actor:               domain.TriageActorAgent,
			ExpectedRevision:    *args.ExpectedRevision,
			BasedOnSeq:          args.BasedOnSeq,
			Summary:             args.Summary,
			Labels:              args.Labels,
			EnforceMCPExclusion: true,
		})
		if err != nil {
			return handleStoreToolError(logger, ToolEntityTriage, err)
		}
		return okToolResult(logger, ToolEntityTriage, entityTriageOutput{Entity: ent})
	})

	server.AddTool(&mcp.Tool{
		Name:        ToolMessageGet,
		Description: "Read a single immutable message observation snapshot by message_id along with bounded delivery summaries (max 50 + has_more; pure read, zero side effects).",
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
		if err := decodeStrictJSONObject(req.Params.Arguments, messageGetAllowedKeys, nil, &args, false); err != nil {
			return domainErrorToolResult(err), nil
		}
		out, err := st.MessageGetBoundedDeliveries(ctx, args.MessageID, domain.DefaultMessageGetDeliveriesLimit)
		if err != nil {
			return handleStoreToolError(logger, ToolMessageGet, err)
		}
		excluded, err := st.GetMCPExcludedSourceKeys(ctx)
		if err != nil {
			return handleStoreToolError(logger, ToolMessageGet, err)
		}
		if slices.Contains(excluded, out.Message.SourceID) {
			return domainErrorToolResult(domain.NotFound(fmt.Sprintf("message %q not found", args.MessageID))), nil
		}
		summaries := make([]DeliverySummary, 0, len(out.Deliveries))
		for _, del := range out.Deliveries {
			summaries = append(summaries, toDeliverySummary(del))
		}
		return okToolResult(logger, ToolMessageGet, MessageGetMCPOutput{
			Message:    out.Message,
			Deliveries: summaries,
			HasMore:    out.DeliveriesHasMore,
		})
	})

	server.AddTool(&mcp.Tool{
		Name:        ToolEventList,
		Description: "Read durable domain events after a sequence cursor within a single read-only snapshot transaction, including pruned_through_seq and gap_detected when older history has been pruned.",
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
							"entity.observed",
							"entity.triaged",
							"entity.resurfaced",
							"entity.read_changed",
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
		if err := decodeStrictJSONObject(req.Params.Arguments, eventListAllowedKeys, nil, &in, true); err != nil {
			return domainErrorToolResult(err), nil
		}
		excluded, err := st.GetMCPExcludedSourceKeys(ctx)
		if err != nil {
			return handleStoreToolError(logger, ToolEventList, err)
		}
		in.ExcludeSourceIDs = excluded
		out, err := st.EventList(ctx, in)
		if err != nil {
			return handleStoreToolError(logger, ToolEventList, err)
		}
		if out.Events == nil {
			out.Events = []domain.DomainEvent{}
		}
		return okToolResult(logger, ToolEventList, out)
	})
}

var errInternalSanitized = &domain.Error{
	Code:    domain.ErrorCode("internal_error"),
	Message: "internal error",
}

func okToolResult(logger *slog.Logger, toolName string, payload any) (*mcp.CallToolResult, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		if logger != nil {
			logger.Error("mcpserver tool marshal internal error", "tool", toolName, "error", err)
		}
		return domainErrorToolResult(errInternalSanitized), nil
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(encoded)},
		},
		StructuredContent: payload,
	}, nil
}

func handleStoreToolError(logger *slog.Logger, toolName string, err error) (*mcp.CallToolResult, error) {
	var domErr *domain.Error
	if errors.As(err, &domErr) {
		return domainErrorToolResult(domErr), nil
	}
	if logger != nil {
		logger.Error("mcpserver tool internal error", "tool", toolName, "error", err)
	}
	return domainErrorToolResult(errInternalSanitized), nil
}

func domainErrorToolResult(err error) *mcp.CallToolResult {
	var domErr *domain.Error
	if !errors.As(err, &domErr) {
		domErr = errInternalSanitized
	}
	envelope := toolErrorEnvelope{Error: domErr}
	encoded, marshalErr := json.Marshal(envelope)
	if marshalErr != nil {
		encoded = []byte(`{"error":{"code":"internal_error","message":"internal error"}}`)
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(encoded)},
		},
		StructuredContent: envelope,
	}
}
