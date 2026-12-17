package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCP5ToolsEntityPaginationBoundedMessageDeliveriesErrorPriorityAndEntityWatermarks(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	if _, err := h.store.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "src-mcp",
		PluginID:             "postperch.github-source",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "MCP GitHub Source",
		ArtifactPath:         "/p/gh.ts",
		ApprovedSHA256:       "aaa",
		ApprovedManifestJSON: json.RawMessage(`{"id":"postperch.github-source","role":"source"}`),
		ApprovalRecordJSON:   json.RawMessage(`{}`),
		Enabled:              true,
	}); err != nil {
		t.Fatalf("PluginInstanceCreate: %v", err)
	}
	if _, err := h.store.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "tgt-mcp",
		PluginInstanceID: "inst-tgt-mcp",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}

	// Seed an entity with 15 observations (testing entity_get default 10 + reverse observation_seq pagination).
	var firstMsgID string
	var entID string
	for i := 1; i <= 15; i++ {
		change := domain.ObservationChangeUpdate
		if i == 1 {
			change = domain.ObservationChangeCreated
		}
		out, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     "src-mcp",
			EntityKey:     "github:1:issue:500",
			ObservedState: "open",
			ObservedHash:  fmt.Sprintf("h-%d", i),
			Emit: &domain.EntityObserveEmit{
				ExternalID:  fmt.Sprintf("i500:%d", i),
				Change:      change,
				Kind:        "github.issue",
				Title:       fmt.Sprintf("Issue 500 obs %d", i),
				Content:     fmt.Sprintf("Body %d", i),
				ContentType: domain.ContentTypePlain,
			},
		})
		if err != nil {
			t.Fatalf("EntityObserve(%d): %v", i, err)
		}
		entID = out.Entity.ID
		if i == 1 {
			firstMsgID = out.Message.ID
		}
	}

	// Seed 55 deliveries on firstMsgID to verify message_get bounds deliveries to 50 + has_more=true.
	for i := 1; i <= 55; i++ {
		if _, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
			MessageID: firstMsgID,
			TargetID:  "tgt-mcp",
			RequestID: fmt.Sprintf("req-bound-%03d", i),
		}); err != nil {
			t.Fatalf("DeliveryCreate(%d): %v", i, err)
		}
	}

	st, err := h.ctrl.Enable(ctx, EnableOptions{})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, _ := h.ctrl.Token()
	notifCh := make(chan string, 32)
	session, cleanup := connectGoMCPClient(t, st.Endpoint, token, func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
		notifCh <- req.Params.URI
	})
	defer cleanup()

	// 1. entity_get reverse observation_seq pagination (default 10, then remaining 5).
	p1Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolEntityGet,
		Arguments: map[string]any{"entity_id": entID},
	})
	if err != nil {
		t.Fatalf("entity_get page1: %v", err)
	}
	p1 := parseToolJSON[domain.EntityGetOutput](t, p1Res)
	if len(p1.Observations) != 10 || !p1.HasMoreObservations || p1.NextBeforeSeq == nil || *p1.NextBeforeSeq != 6 || p1.Observations[0].ObservationSeq != 15 || p1.Observations[9].ObservationSeq != 6 {
		t.Fatalf("unexpected entity_get page1: len=%d hasMore=%v next=%v first=%d last=%d",
			len(p1.Observations), p1.HasMoreObservations, p1.NextBeforeSeq, p1.Observations[0].ObservationSeq, p1.Observations[len(p1.Observations)-1].ObservationSeq)
	}

	p2Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolEntityGet,
		Arguments: map[string]any{
			"entity_id":              entID,
			"observations_limit":     10,
			"before_observation_seq": *p1.NextBeforeSeq,
		},
	})
	if err != nil {
		t.Fatalf("entity_get page2: %v", err)
	}
	p2 := parseToolJSON[domain.EntityGetOutput](t, p2Res)
	if len(p2.Observations) != 5 || p2.HasMoreObservations || p2.NextBeforeSeq != nil || p2.Observations[0].ObservationSeq != 5 || p2.Observations[4].ObservationSeq != 1 {
		t.Fatalf("unexpected entity_get page2: %+v", p2)
	}

	// 2. message_get bounds deliveries to LIMIT 50 + has_more=true, pure read (zero read_status side effect).
	msgGetRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolMessageGet,
		Arguments: map[string]any{"message_id": firstMsgID},
	})
	if err != nil {
		t.Fatalf("message_get: %v", err)
	}
	msgGot := parseToolJSON[MessageGetMCPOutput](t, msgGetRes)
	if len(msgGot.Deliveries) != 50 || !msgGot.HasMore {
		t.Fatalf("message_get expected 50 deliveries + has_more=true, got len=%d has_more=%v", len(msgGot.Deliveries), msgGot.HasMore)
	}
	if msgGot.Message.ReadStatus != domain.ReadStatusUnread {
		t.Fatalf("message_get must be pure read (remain unread), got %q", msgGot.Message.ReadStatus)
	}

	// 3. entity_triage stale_observation vs triage_conflict priority.
	staleObsRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolEntityTriage,
		Arguments: map[string]any{
			"entity_id":         entID,
			"triage_status":     "triaged",
			"expected_revision": 0,
			"based_on_seq":      10, // < 15
		},
	})
	if err != nil {
		t.Fatalf("entity_triage stale_observation: %v", err)
	}
	staleErr := parseToolError(t, staleObsRes)
	if staleErr.Code != domain.ErrCodeStaleObservation || staleErr.CurrentEntity == nil || staleErr.CurrentEntity.ObservationSeq != 15 {
		t.Fatalf("expected stale_observation with obs_seq=15, got %+v", staleErr)
	}

	// 4. Entity events (entity.observed, entity.resurfaced, entity.triaged, entity.read_changed) advance postperch://inbox
	//    watermark, trigger SSE notifications, and are filterable via event_list!
	if err := session.Subscribe(ctx, &mcp.SubscribeParams{URI: domain.ResourceURIInbox}); err != nil {
		t.Fatalf("Subscribe(inbox): %v", err)
	}
	readInboxWM := func() int64 {
		t.Helper()
		res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: domain.ResourceURIInbox})
		if err != nil {
			t.Fatalf("ReadResource(inbox): %v", err)
		}
		var payload resourceWatermarkPayload
		if err := json.Unmarshal([]byte(res.Contents[0].Text), &payload); err != nil {
			t.Fatalf("unmarshal watermark: %v", err)
		}
		return payload.LatestSeq
	}
	wmBefore := readInboxWM()

	// Trigger entity.triaged via MCP entity_triage.
	triageRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolEntityTriage,
		Arguments: map[string]any{
			"entity_id":         entID,
			"triage_status":     "archived",
			"expected_revision": 0,
			"based_on_seq":      15,
		},
	})
	if err != nil || triageRes.IsError {
		t.Fatalf("entity_triage archive failed: res=%+v err=%v", triageRes, err)
	}
	select {
	case uri := <-notifCh:
		if uri != domain.ResourceURIInbox {
			t.Fatalf("unexpected notified uri %q", uri)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SSE notification on entity.triaged")
	}
	wmAfterTriage := readInboxWM()
	if wmAfterTriage <= wmBefore {
		t.Fatalf("entity.triaged must advance inbox watermark: before=%d after=%d", wmBefore, wmAfterTriage)
	}

	// Trigger entity.resurfaced via revive observation -> advances inbox watermark & SSE.
	if _, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey: "src-mcp", EntityKey: "github:1:issue:500", ObservedState: "open", ObservedHash: "h-16",
		Emit: &domain.EntityObserveEmit{
			ExternalID: "i500:16", Change: domain.ObservationChangeRevive,
			Kind: "github.issue", Title: "Reopened", Content: "Reopened", ContentType: domain.ContentTypePlain,
		},
	}); err != nil {
		t.Fatalf("EntityObserve(revive): %v", err)
	}
	select {
	case <-notifCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SSE notification on entity.resurfaced")
	}
	wmAfterResurf := readInboxWM()
	if wmAfterResurf <= wmAfterTriage {
		t.Fatalf("entity.resurfaced must advance inbox watermark: before=%d after=%d", wmAfterTriage, wmAfterResurf)
	}

	// Filter new entity.* events via event_list!
	evRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolEventList,
		Arguments: map[string]any{
			"after_seq": 0,
			"types":     []string{"entity.observed", "entity.triaged", "entity.resurfaced", "entity.read_changed"},
			"limit":     100,
		},
	})
	if err != nil || evRes.IsError {
		t.Fatalf("event_list(entity.*): res=%+v err=%v", evRes, err)
	}
	evOut := parseToolJSON[domain.EventListOutput](t, evRes)
	seenTypes := make(map[domain.EventType]bool)
	for _, ev := range evOut.Events {
		seenTypes[ev.Type] = true
	}
	for _, want := range []domain.EventType{domain.EventEntityObserved, domain.EventEntityTriaged, domain.EventEntityResurfaced} {
		if !seenTypes[want] {
			t.Fatalf("event_list(entity.*) missing %q; got types=%v", want, seenTypes)
		}
	}
}
