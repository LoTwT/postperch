package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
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

func TestMCPEntityListQueryStrictValidationAndEventListGapDetected(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	// Seed two entities for Chinese/English/short-term search tests.
	m1, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-q",
		ExternalID:  "q-1",
		Kind:        "note",
		Title:       "代理设置网络诊断",
		Content:     "Fake-IP 代理检查 Go",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate #1: %v", err)
	}
	if _, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "src-q",
		ExternalID:  "q-2",
		Kind:        "note",
		Title:       "无关标题",
		Content:     "普通文本",
		ContentType: domain.ContentTypePlain,
	}); err != nil {
		t.Fatalf("MessageCreate #2: %v", err)
	}

	st, err := h.ctrl.Enable(ctx, EnableOptions{})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, _ := h.ctrl.Token()
	session, cleanup := connectGoMCPClient(t, st.Endpoint, token, nil)
	defer cleanup()

	// 1. Verify exact 5-tool whitelist (NO batch tools exposed on MCP).
	toolsRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	wantTools := map[string]bool{
		ToolEntityList:   true,
		ToolEntityGet:    true,
		ToolEntityTriage: true,
		ToolMessageGet:   true,
		ToolEventList:    true,
	}
	if len(toolsRes.Tools) != len(wantTools) {
		t.Fatalf("MCP tool count = %d, want exact 5 whitelist", len(toolsRes.Tools))
	}
	for _, tool := range toolsRes.Tools {
		if !wantTools[tool.Name] {
			t.Fatalf("unexpected MCP tool exposed: %q", tool.Name)
		}
	}

	// 2. Valid query (Chinese trigram + 2-rune short term + English).
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolEntityList,
		Arguments: map[string]any{"query": "代理设置 Go Fake-IP"},
	})
	if err != nil || res.IsError {
		t.Fatalf("entity_list(query) failed: res=%+v err=%v", res, err)
	}
	listOut := parseToolJSON[domain.EntityListOutput](t, res)
	if len(listOut.Entities) != 1 || listOut.Entities[0].ID != m1.Message.EntityID {
		t.Fatalf("entity_list(query) = %+v, want m1", listOut.Entities)
	}

	// 3. Strict JSON validation on entity_list(query): reject null, non-string, duplicate keys, case-folded aliases, unknown keys, >200 runes, >10 terms.
	invalidPayloads := []string{
		`{"query": null}`,
		`{"query": 123}`,
		`{"query": ["代理"]}`,
		`{"query": "a", "query": "b"}`,
		`{"Query": "代理"}`,
		`{"QUERY": "代理"}`,
		`{"query": "代理", "unknown_field": true}`,
		fmt.Sprintf(`{"query": %q}`, strings.Repeat("字", 201)),
		`{"query": "a1 a2 a3 a4 a5 a6 a7 a8 a9 a10 a11"}`,
	}
	for _, raw := range invalidPayloads {
		err := decodeStrictJSONObject(json.RawMessage(raw), entityListAllowedKeys, nil, &domain.EntityListInput{}, true)
		if err == nil {
			// If decode passed (e.g., >200 runes or >10 terms), ValidateEntityListInput must reject it via CallTool.
			var parsed map[string]any
			_ = json.Unmarshal([]byte(raw), &parsed)
			callRes, callErr := session.CallTool(ctx, &mcp.CallToolParams{
				Name:      ToolEntityList,
				Arguments: parsed,
			})
			if callErr != nil {
				t.Fatalf("CallTool(%s) transport error: %v", raw, callErr)
			}
			domErr := parseToolError(t, callRes)
			if domErr.Code != domain.ErrCodeInvalidArgument {
				t.Fatalf("CallTool(%s) code = %q, want invalid_argument", raw, domErr.Code)
			}
			continue
		}
		if !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("decodeStrictJSONObject(%s) err = %v, want invalid_argument", raw, err)
		}
	}

	// 4. event_list exposes pruned_through_seq and gap_detected when older events have been pruned.
	for i := 0; i < 6; i++ {
		_, _ = h.store.MessageCreate(ctx, domain.MessageCreateInput{
			SourceID:    "src-ev-gap",
			ExternalID:  fmt.Sprintf("ev-%d", i),
			Kind:        "note",
			Title:       fmt.Sprintf("Ev %d", i),
			Content:     "c",
			ContentType: domain.ContentTypePlain,
		})
	}
	// Prune older events with a future cutoff and keep floor 4 -> prunes oldest contiguous prefix.
	futureCutoff := domain.FormatUTC(time.Now().UTC().Add(24 * time.Hour))
	pruned, err := h.store.PruneExpiredEventsBatch(ctx, futureCutoff, 4, 500)
	if err != nil || pruned.EventsDeleted == 0 || pruned.PrunedThroughSeq <= 0 {
		t.Fatalf("PruneExpiredEventsBatch = (%+v, %v), want deleted > 0", pruned, err)
	}

	gapRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolEventList,
		Arguments: map[string]any{"after_seq": 1},
	})
	if err != nil || gapRes.IsError {
		t.Fatalf("event_list(after_seq=1) failed: %+v, %v", gapRes, err)
	}
	gapOut := parseToolJSON[domain.EventListOutput](t, gapRes)
	if gapOut.PrunedThroughSeq != pruned.PrunedThroughSeq || !gapOut.GapDetected {
		t.Fatalf("event_list gap output = (pruned=%d, gap=%v), want (%d, true)", gapOut.PrunedThroughSeq, gapOut.GapDetected, pruned.PrunedThroughSeq)
	}

	okRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolEventList,
		Arguments: map[string]any{"after_seq": pruned.PrunedThroughSeq},
	})
	if err != nil || okRes.IsError {
		t.Fatalf("event_list(after_seq=pruned) failed: %+v, %v", okRes, err)
	}
	okOut := parseToolJSON[domain.EventListOutput](t, okRes)
	if okOut.PrunedThroughSeq != pruned.PrunedThroughSeq || okOut.GapDetected {
		t.Fatalf("event_list caught-up output = (pruned=%d, gap=%v), want (%d, false)", okOut.PrunedThroughSeq, okOut.GapDetected, pruned.PrunedThroughSeq)
	}
}

func TestMCPEntityListKindFilterAndValidation(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	for _, src := range []struct {
		id, pluginID, name string
	}{
		{id: "src-gh", pluginID: "postperch.github-source", name: "MCP GitHub"},
		{id: "src-rss", pluginID: "postperch.rss-source", name: "MCP RSS"},
	} {
		if _, err := h.store.PluginInstanceCreate(ctx, domain.PluginInstance{
			InstanceID:           src.id,
			PluginID:             src.pluginID,
			Kind:                 domain.PluginKindSource,
			DisplayName:          src.name,
			ArtifactPath:         "/p/" + src.id + ".ts",
			ApprovedSHA256:       "aaa",
			ApprovedManifestJSON: json.RawMessage(`{"id":"` + src.pluginID + `","role":"source"}`),
			ApprovalRecordJSON:   json.RawMessage(`{}`),
			Enabled:              true,
		}); err != nil {
			t.Fatalf("PluginInstanceCreate(%s): %v", src.id, err)
		}
	}

	seed := []struct {
		source string
		key    string
		kind   string
		title  string
	}{
		{source: "src-gh", key: "gh:issue:1", kind: "github.issue", title: "Alpha issue"},
		{source: "src-gh", key: "gh:pr:2", kind: "github.pull_request", title: "Alpha PR one"},
		{source: "src-gh", key: "gh:pr:3", kind: "github.pull_request", title: "Alpha PR two"},
		{source: "src-gh", key: "gh:rel:4", kind: "github.release", title: "Alpha release"},
		{source: "src-rss", key: "rss:1", kind: "rss.item", title: "Alpha RSS"},
	}
	for i, item := range seed {
		if _, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     item.source,
			EntityKey:     item.key,
			ObservedState: "open",
			ObservedHash:  fmt.Sprintf("hash-%d", i),
			Emit: &domain.EntityObserveEmit{
				ExternalID:  fmt.Sprintf("ext-%d", i),
				Change:      domain.ObservationChangeCreated,
				Kind:        item.kind,
				Title:       item.title,
				Content:     "body " + item.title,
				ContentType: domain.ContentTypePlain,
			},
		}); err != nil {
			t.Fatalf("EntityObserve(%s): %v", item.key, err)
		}
	}

	st, err := h.ctrl.Enable(ctx, EnableOptions{})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token, _ := h.ctrl.Token()
	session, cleanup := connectGoMCPClient(t, st.Endpoint, token, nil)
	defer cleanup()

	// 1. Verify entity_list schema advertises optional kind parameter.
	toolsRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	foundKindProp := false
	for _, tool := range toolsRes.Tools {
		if tool.Name != ToolEntityList {
			continue
		}
		rawSchema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal entity_list InputSchema: %v", err)
		}
		var doc struct {
			Properties map[string]struct {
				Type      string `json:"type"`
				MaxLength int    `json:"maxLength"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(rawSchema, &doc); err != nil {
			t.Fatalf("unmarshal entity_list InputSchema: %v", err)
		}
		if prop, ok := doc.Properties["kind"]; ok && prop.Type == "string" && prop.MaxLength == domain.MaxEntityKindRunes {
			foundKindProp = true
		}
	}
	if !foundKindProp {
		t.Fatalf("entity_list InputSchema missing kind string property with maxLength=%d", domain.MaxEntityKindRunes)
	}

	// 2. Filter by source_key + kind + pagination (limit=1) + query.
	p1Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolEntityList,
		Arguments: map[string]any{
			"source_key": "src-gh",
			"kind":       "github.pull_request",
			"query":      "Alpha",
			"limit":      1,
		},
	})
	if err != nil || p1Res.IsError {
		t.Fatalf("entity_list(kind=github.pull_request) p1 failed: %+v, %v", p1Res, err)
	}
	p1 := parseToolJSON[domain.EntityListOutput](t, p1Res)
	if len(p1.Entities) != 1 || p1.Entities[0].HeadKind != "github.pull_request" || p1.NextCursor == nil {
		t.Fatalf("unexpected page1 for kind=github.pull_request: %+v", p1)
	}

	p2Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolEntityList,
		Arguments: map[string]any{
			"source_key": "src-gh",
			"kind":       "github.pull_request",
			"query":      "Alpha",
			"limit":      1,
			"cursor":     *p1.NextCursor,
		},
	})
	if err != nil || p2Res.IsError {
		t.Fatalf("entity_list(kind=github.pull_request) p2 failed: %+v, %v", p2Res, err)
	}
	p2 := parseToolJSON[domain.EntityListOutput](t, p2Res)
	if len(p2.Entities) != 1 || p2.Entities[0].HeadKind != "github.pull_request" || p2.Entities[0].ID == p1.Entities[0].ID || p2.NextCursor != nil {
		t.Fatalf("unexpected page2 for kind=github.pull_request: %+v", p2)
	}

	// 3. Filter by kind alone across sources works cleanly.
	rssRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      ToolEntityList,
		Arguments: map[string]any{"kind": "rss.item"},
	})
	if err != nil || rssRes.IsError {
		t.Fatalf("entity_list(kind=rss.item) failed: %+v, %v", rssRes, err)
	}
	rssOut := parseToolJSON[domain.EntityListOutput](t, rssRes)
	if len(rssOut.Entities) != 1 || rssOut.Entities[0].SourceKey != "src-rss" {
		t.Fatalf("unexpected rss.item entities: %+v", rssOut.Entities)
	}

	// 4. Reject invalid kind inputs with standard invalid_argument.
	badKinds := []any{
		"",
		"   ",
		"github\x00issue",
		"github.issue\n",
		"github\x1bissue",
		strings.Repeat("x", domain.MaxEntityKindRunes+1),
		nil,
	}
	for _, bad := range badKinds {
		callRes, callErr := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      ToolEntityList,
			Arguments: map[string]any{"kind": bad},
		})
		if callErr != nil {
			t.Fatalf("CallTool(kind=%#v) transport error: %v", bad, callErr)
		}
		domErr := parseToolError(t, callRes)
		if domErr.Code != domain.ErrCodeInvalidArgument {
			t.Fatalf("CallTool(kind=%#v) code = %q, want invalid_argument", bad, domErr.Code)
		}
	}
}
