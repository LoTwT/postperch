package mcpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

func callToolJSON(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%s) transport error: %v", name, err)
	}
	if len(res.Content) == 0 {
		t.Fatalf("CallTool(%s) returned empty content", name)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("CallTool(%s) unexpected content type %T", name, res.Content[0])
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(tc.Text), &payload); err != nil {
		t.Fatalf("CallTool(%s) unmarshal JSON %q: %v", name, tc.Text, err)
	}
	return res, payload
}

// TestMCPSourceLevelVisibilityAllFiveToolsAndIMAPDefaults (Gate 8):
//   - Installing a Source plugin declaring permissions.imap atomically excludes its source_key from MCP;
//     non-IMAP sources remain visible by default.
//   - All 5 MCP tools (entity_list, entity_get, entity_triage, message_get, event_list) hide excluded sources
//     with exact indistinguishable not_found responses and zero side effects.
//   - Uninstalling (tombstoned) preserves exclusion so historical emails never leak.
//   - Explicitly flipping SetSourceMCPExcluded(..., false) exposes all 5 tools immediately.
func TestMCPSourceLevelVisibilityAllFiveToolsAndIMAPDefaults(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	// 1. Create an IMAP source plugin instance (Phase 1 + Phase 2) and a non-IMAP source instance.
	imapManifest := json.RawMessage(`{"schema_version":1,"id":"official.imap","name":"IMAP","version":"1.0.0","role":"source","entry_lang":"js","exports":["sync"],"permissions":{"secrets":["imap_password"],"imap":{"from_config_host_key":"imap_host","from_config_port_key":"imap_port","from_config_username_key":"imap_username","secret_ref":"imap_password","require_tls":true}}}`)
	rssManifest := json.RawMessage(`{"schema_version":1,"id":"official.rss","name":"RSS","version":"1.0.0","role":"source","entry_lang":"js","exports":["sync"],"permissions":{"network":{"hosts":["feeds.example.com"]}}}`)
	dummyApproval := json.RawMessage(`{"artifact_hash":"aaa","manifest_hash":"bbb"}`)

	_, imapTok, err := h.store.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "src-imap-1",
		PluginID:             "official.imap",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Work Email",
		ArtifactPath:         "/tmp/imap.ts",
		ApprovedSHA256:       "aaa",
		ApprovedManifestJSON: imapManifest,
		ApprovalRecordJSON:   dummyApproval,
	}, nil)
	if err != nil {
		t.Fatalf("reserve imap: %v", err)
	}
	if _, _, err := h.store.PluginInstanceActivateWithSourceAndTarget(ctx, "src-imap-1", imapTok, true, false, "", nil); err != nil {
		t.Fatalf("activate imap: %v", err)
	}

	_, rssTok, err := h.store.PluginInstanceReserveInstall(ctx, domain.PluginInstance{
		InstanceID:           "src-rss-1",
		PluginID:             "official.rss",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Tech RSS",
		ArtifactPath:         "/tmp/rss.ts",
		ApprovedSHA256:       "bbb",
		ApprovedManifestJSON: rssManifest,
		ApprovalRecordJSON:   dummyApproval,
	}, nil)
	if err != nil {
		t.Fatalf("reserve rss: %v", err)
	}
	if _, _, err := h.store.PluginInstanceActivateWithSourceAndTarget(ctx, "src-rss-1", rssTok, true, false, "", nil); err != nil {
		t.Fatalf("activate rss: %v", err)
	}

	excluded, err := h.store.GetMCPExcludedSourceKeys(ctx)
	if err != nil {
		t.Fatalf("GetMCPExcludedSourceKeys: %v", err)
	}
	if !slices.Contains(excluded, "src-imap-1") || slices.Contains(excluded, "src-rss-1") {
		t.Fatalf("expected only src-imap-1 auto-excluded, got %v", excluded)
	}

	// Seed one visible RSS entity and one hidden IMAP entity.
	rssObs, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-rss-1",
		EntityKey:     "rss:1",
		ObservedState: "open",
		ObservedHash:  "h1",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "ext-rss-1",
			Change:      domain.ObservationChangeCreated,
			Kind:        "article",
			Title:       "Public RSS News",
			Content:     "Public body",
			ContentType: domain.ContentTypePlain,
		},
	})
	if err != nil {
		t.Fatalf("observe rss: %v", err)
	}
	imapObs, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
		SourceKey:     "src-imap-1",
		EntityKey:     "imap:1",
		ObservedState: "received",
		ObservedHash:  "h2",
		Emit: &domain.EntityObserveEmit{
			ExternalID:  "ext-imap-1",
			Change:      domain.ObservationChangeCreated,
			Kind:        "email",
			Title:       "OTP Code 998877",
			Content:     "Private bank OTP 998877",
			ContentType: domain.ContentTypePlain,
		},
	})
	if err != nil {
		t.Fatalf("observe imap: %v", err)
	}
	// Mark IMAP entity human-triaged to prove entity_triage intercepts BEFORE Step 3 (human_triage_protected)!
	humanIMAP, err := h.store.EntityTriage(ctx, domain.EntityTriageInput{
		EntityID:         imapObs.Entity.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: imapObs.Entity.TriageRevision,
		ExplicitStatus:   true,
	})
	if err != nil {
		t.Fatalf("human triage imap: %v", err)
	}

	// Start real MCP server & connect Go MCP client.
	st, err := h.ctrl.Enable(ctx, EnableOptions{})
	if err != nil {
		t.Fatalf("Enable MCP: %v", err)
	}
	token, err := h.ctrl.RotateToken(ctx)
	if err != nil {
		t.Fatalf("RotateToken: %v", err)
	}
	session, cleanupSession := connectGoMCPClient(t, st.Endpoint, token, nil)
	defer cleanupSession()

	// Tool 1: entity_list without filter returns ONLY RSS; explicit source_key="src-imap-1" returns []
	resList, listPayload := callToolJSON(t, session, ToolEntityList, map[string]any{})
	if resList.IsError {
		t.Fatalf("entity_list failed: %#v", listPayload)
	}
	entities := listPayload["entities"].([]any)
	if len(entities) != 1 || entities[0].(map[string]any)["id"] != rssObs.Entity.ID {
		t.Fatalf("expected only RSS entity visible, got %#v", entities)
	}
	_, explicitListPayload := callToolJSON(t, session, ToolEntityList, map[string]any{"source_key": "src-imap-1"})
	if len(explicitListPayload["entities"].([]any)) != 0 {
		t.Fatalf("expected empty list for explicit excluded source_key, got %#v", explicitListPayload)
	}

	// Tool 2: entity_get on excluded entity returns EXACT same not_found envelope as non-existent entity
	resHiddenGet, hiddenGetPayload := callToolJSON(t, session, ToolEntityGet, map[string]any{"entity_id": imapObs.Entity.ID})
	resMissingGet, missingGetPayload := callToolJSON(t, session, ToolEntityGet, map[string]any{"entity_id": "ent-does-not-exist"})
	if !resHiddenGet.IsError || !resMissingGet.IsError {
		t.Fatalf("expected IsError=true for both hidden and missing entity_get")
	}
	assertIndistinguishableNotFoundEnvelope(t, "entity_get", hiddenGetPayload, imapObs.Entity.ID, missingGetPayload, "ent-does-not-exist")
	// Verify zero leakage of private title/content in error payload.
	rawHiddenGet, _ := json.Marshal(hiddenGetPayload)
	for _, secret := range []string{"998877", "OTP Code", "Private bank"} {
		if strings.Contains(string(rawHiddenGet), secret) {
			t.Fatalf("hidden entity_get leaked %q in payload: %s", secret, string(rawHiddenGet))
		}
	}

	// Tool 3: entity_triage on excluded human-triaged entity with WRONG revision MUST return exact not_found
	// identical to non-existent entity (NOT human_triage_protected or triage_conflict!) and make ZERO writes!
	resHiddenTriage, hiddenTriagePayload := callToolJSON(t, session, ToolEntityTriage, map[string]any{
		"entity_id":         imapObs.Entity.ID,
		"triage_status":     "dismissed",
		"expected_revision": 999,
	})
	resMissingTriage, missingTriagePayload := callToolJSON(t, session, ToolEntityTriage, map[string]any{
		"entity_id":         "ent-does-not-exist",
		"triage_status":     "dismissed",
		"expected_revision": 999,
	})
	if !resHiddenTriage.IsError || !resMissingTriage.IsError {
		t.Fatalf("expected IsError=true for both hidden and missing entity_triage")
	}
	assertIndistinguishableNotFoundEnvelope(t, "entity_triage", hiddenTriagePayload, imapObs.Entity.ID, missingTriagePayload, "ent-does-not-exist")
	reloadedIMAP, err := h.store.EntityGet(ctx, domain.EntityGetInput{EntityID: imapObs.Entity.ID})
	if err != nil || reloadedIMAP.Entity.TriageRevision != humanIMAP.TriageRevision || reloadedIMAP.Entity.TriageStatus != domain.TriageStatusArchived {
		t.Fatalf("hidden entity_triage mutated DB! before=%+v after=%+v", humanIMAP, reloadedIMAP.Entity)
	}

	// Tool 4: message_get on excluded message returns exact not_found envelope identical to non-existent message
	resHiddenMsg, hiddenMsgPayload := callToolJSON(t, session, ToolMessageGet, map[string]any{"message_id": imapObs.Message.ID})
	resMissingMsg, missingMsgPayload := callToolJSON(t, session, ToolMessageGet, map[string]any{"message_id": "msg-does-not-exist"})
	if !resHiddenMsg.IsError || !resMissingMsg.IsError {
		t.Fatalf("expected IsError=true for both hidden and missing message_get")
	}
	assertIndistinguishableNotFoundEnvelope(t, "message_get", hiddenMsgPayload, imapObs.Message.ID, missingMsgPayload, "msg-does-not-exist")

	// Tool 5: event_list hides IMAP events and freezes latest_seq/next_after_seq at the visible RSS event seq!
	resEv, evPayload := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 0})
	if resEv.IsError {
		t.Fatalf("event_list failed: %#v", evPayload)
	}
	evList := evPayload["events"].([]any)
	if len(evList) != 1 || evList[0].(map[string]any)["source_id"] != "src-rss-1" {
		t.Fatalf("expected only 1 visible RSS event, got %#v", evList)
	}
	rssSeq := int64(evList[0].(map[string]any)["seq"].(float64))
	if int64(evPayload["latest_seq"].(float64)) != rssSeq || int64(evPayload["next_after_seq"].(float64)) != rssSeq {
		t.Fatalf("expected latest_seq & next_after_seq pinned to visible rssSeq=%d, got %#v", rssSeq, evPayload)
	}

	// Uninstall IMAP plugin (source becomes tombstoned) -> MUST RETAIN exclusion!
	if err := h.store.PluginInstanceDelete(ctx, "src-imap-1"); err != nil {
		t.Fatalf("PluginInstanceDelete imap: %v", err)
	}
	excludedAfterUninstall, err := h.store.GetMCPExcludedSourceKeys(ctx)
	if err != nil || !slices.Contains(excludedAfterUninstall, "src-imap-1") {
		t.Fatalf("expected tombstoned IMAP source to stay excluded, got %v (err=%v)", excludedAfterUninstall, err)
	}
	resAfterUninstall, _ := callToolJSON(t, session, ToolEntityGet, map[string]any{"entity_id": imapObs.Entity.ID})
	if !resAfterUninstall.IsError {
		t.Fatal("historical IMAP entity leaked to MCP after uninstall!")
	}

	// Explicitly allow IMAP source -> all 5 tools can now read it!
	if _, err := h.store.SetSourceMCPExcluded(ctx, "src-imap-1", false); err != nil {
		t.Fatalf("SetSourceMCPExcluded false: %v", err)
	}
	resNowGet, nowGetPayload := callToolJSON(t, session, ToolEntityGet, map[string]any{"entity_id": imapObs.Entity.ID})
	if resNowGet.IsError || nowGetPayload["entity"].(map[string]any)["id"] != imapObs.Entity.ID {
		t.Fatalf("expected IMAP entity accessible after explicitly enabling MCP visibility, got %#v", nowGetPayload)
	}
	resNowMsg, nowMsgPayload := callToolJSON(t, session, ToolMessageGet, map[string]any{"message_id": imapObs.Message.ID})
	if resNowMsg.IsError || nowMsgPayload["message"].(map[string]any)["id"] != imapObs.Message.ID {
		t.Fatalf("expected IMAP message accessible after enabling MCP visibility, got %#v", nowMsgPayload)
	}
}

// TestMCPEventListVisibilityEdgeCasesAndPruneFourBranches (Gate 8 dedicated event_list tests):
//  1. Hidden-only activity produces zero watermark / cursor drift (both with and without prior visible events).
//  2. Interleaved visible & hidden events return only visible events preserving original seq & cursor pagination.
//  3. Post-prune 4 sub-scenarios:
//     (a) visible_latest_seq > 0 (pruned = min(global_pruned, visible_latest_seq))
//     (b) visible_latest_seq == 0 && after_seq == 0 -> pruned=0, gap=false
//     (c) visible_latest_seq == 0 && 0 < after_seq < global_pruned -> pruned=global_pruned, gap=true
//     (d) visible_latest_seq == 0 && after_seq >= global_pruned (100 and 120) -> pruned=0, gap=false
func TestMCPEventListVisibilityEdgeCasesAndPruneFourBranches(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	// Create two active sources: hidden-mail (IMAP -> auto-excluded) and visible-gh (non-IMAP -> visible).
	imapManifest := json.RawMessage(`{"schema_version":1,"id":"official.imap","name":"IMAP","version":"1.0.0","role":"source","entry_lang":"js","exports":["sync"],"permissions":{"secrets":["imap_password"],"imap":{"from_config_host_key":"imap_host","from_config_port_key":"imap_port","from_config_username_key":"imap_username","secret_ref":"imap_password","require_tls":true}}}`)
	ghManifest := json.RawMessage(`{"schema_version":1,"id":"official.gh","name":"GH","version":"1.0.0","role":"source","entry_lang":"js","exports":["sync"],"permissions":{"network":{"hosts":["api.github.com"]}}}`)
	dummyApproval := json.RawMessage(`{"artifact_hash":"aaa","manifest_hash":"bbb"}`)

	if _, err := h.store.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "hidden-mail",
		PluginID:             "official.imap",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Hidden Mail",
		ArtifactPath:         "/tmp/imap.ts",
		ApprovedSHA256:       "aaa",
		ApprovedManifestJSON: imapManifest,
		ApprovalRecordJSON:   dummyApproval,
		Enabled:              true,
	}); err != nil {
		t.Fatalf("create hidden-mail source: %v", err)
	}
	if _, err := h.store.PluginInstanceCreate(ctx, domain.PluginInstance{
		InstanceID:           "visible-gh",
		PluginID:             "official.gh",
		Kind:                 domain.PluginKindSource,
		DisplayName:          "Visible GitHub",
		ArtifactPath:         "/tmp/gh.ts",
		ApprovedSHA256:       "bbb",
		ApprovedManifestJSON: ghManifest,
		ApprovalRecordJSON:   dummyApproval,
		Enabled:              true,
	}); err != nil {
		t.Fatalf("create visible-gh source: %v", err)
	}

	st, err := h.ctrl.Enable(ctx, EnableOptions{})
	if err != nil {
		t.Fatalf("Enable MCP: %v", err)
	}
	token, err := h.ctrl.RotateToken(ctx)
	if err != nil {
		t.Fatalf("RotateToken: %v", err)
	}
	session, cleanupSession := connectGoMCPClient(t, st.Endpoint, token, nil)
	defer cleanupSession()

	emit := func(sourceKey, key, title string) {
		t.Helper()
		if _, err := h.store.EntityObserve(ctx, domain.EntityObserveInput{
			SourceKey:     sourceKey,
			EntityKey:     key,
			ObservedState: "open",
			ObservedHash:  key,
			Emit: &domain.EntityObserveEmit{
				ExternalID:  "ext-" + key,
				Change:      domain.ObservationChangeCreated,
				Kind:        "item",
				Title:       title,
				Content:     title,
				ContentType: domain.ContentTypePlain,
			},
		}); err != nil {
			t.Fatalf("observe %s/%s: %v", sourceKey, key, err)
		}
	}

	// Case 1a: Only hidden events exist -> events=[], latest_seq=0, next_after_seq=0
	emit("hidden-mail", "m1", "Hidden 1")
	emit("hidden-mail", "m2", "Hidden 2")
	_, p0 := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 0})
	if len(p0["events"].([]any)) != 0 || int64(p0["latest_seq"].(float64)) != 0 || int64(p0["next_after_seq"].(float64)) != 0 {
		t.Fatalf("Case 1a hidden-only drift: %#v", p0)
	}

	// Case 2: Interleaved visible & hidden events (seq 1,2=hidden, 3=vis, 4=hidden, 5=vis, 6=hidden)
	emit("visible-gh", "g1", "Visible 1") // seq 3
	emit("hidden-mail", "m3", "Hidden 3") // seq 4
	emit("visible-gh", "g2", "Visible 2") // seq 5
	emit("hidden-mail", "m4", "Hidden 4") // seq 6

	// Page 1 with limit=1 -> returns seq 3, has_more=true, next_after_seq=3, latest_seq=5 (NOT 6!)
	_, page1 := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 0, "limit": 1})
	evs1 := page1["events"].([]any)
	if len(evs1) != 1 || int64(evs1[0].(map[string]any)["seq"].(float64)) != 3 ||
		page1["has_more"] != true ||
		int64(page1["next_after_seq"].(float64)) != 3 ||
		int64(page1["latest_seq"].(float64)) != 5 {
		t.Fatalf("Case 2 page 1 mismatch: %#v", page1)
	}

	// Page 2 with after_seq=3, limit=1 -> returns seq 5, has_more=false, next_after_seq=5, latest_seq=5
	_, page2 := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 3, "limit": 1})
	evs2 := page2["events"].([]any)
	if len(evs2) != 1 || int64(evs2[0].(map[string]any)["seq"].(float64)) != 5 ||
		page2["has_more"] != false ||
		int64(page2["next_after_seq"].(float64)) != 5 ||
		int64(page2["latest_seq"].(float64)) != 5 {
		t.Fatalf("Case 2 page 2 mismatch: %#v", page2)
	}

	// Case 1b: More hidden events arrive after visible seq 5 -> polling after_seq=5 sees ZERO drift!
	emit("hidden-mail", "m5", "Hidden 5") // seq 7
	emit("hidden-mail", "m6", "Hidden 6") // seq 8
	_, pAfterHidden := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 5})
	if len(pAfterHidden["events"].([]any)) != 0 ||
		int64(pAfterHidden["latest_seq"].(float64)) != 5 ||
		int64(pAfterHidden["next_after_seq"].(float64)) != 5 {
		t.Fatalf("Case 1b hidden-only after visible drifted: %#v", pAfterHidden)
	}

	// Case 3: Post-prune 4 sub-scenarios
	// Set global events_pruned_through_seq = 100 in app_settings via direct SQL on the test SQLite file.
	setPrunedThroughSeqForTest(t, h.dbPath, 100)

	// Sub-scenario 3a: visible_latest_seq == 5 > 0 (< global 100) -> pruned_through_seq = min(100, 5) = 5
	_, p3a := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 2})
	if int64(p3a["pruned_through_seq"].(float64)) != 5 || p3a["gap_detected"] != true {
		t.Fatalf("Sub-scenario 3a (visible_latest_seq=5, after_seq=2) mismatch: %#v", p3a)
	}
	_, p3aNoGap := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 5})
	if int64(p3aNoGap["pruned_through_seq"].(float64)) != 5 || p3aNoGap["gap_detected"] != false {
		t.Fatalf("Sub-scenario 3a (visible_latest_seq=5, after_seq=5) mismatch: %#v", p3aNoGap)
	}

	// Now exclude visible-gh too so visible_latest_seq == 0!
	if _, err := h.store.SetSourceMCPExcluded(ctx, "visible-gh", true); err != nil {
		t.Fatalf("exclude visible-gh: %v", err)
	}

	// Sub-scenario 3b: visible_latest_seq == 0 && after_seq == 0 -> pruned_through_seq=0, gap_detected=false
	_, p3b := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 0})
	if int64(p3b["latest_seq"].(float64)) != 0 ||
		int64(p3b["pruned_through_seq"].(float64)) != 0 ||
		p3b["gap_detected"] != false {
		t.Fatalf("Sub-scenario 3b (visible=0, after=0) mismatch: %#v", p3b)
	}

	// Sub-scenario 3c: visible_latest_seq == 0 && 0 < after_seq < global_pruned (after_seq=50 < 100)
	// -> pruned_through_seq=100, gap_detected=true
	_, p3c := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": 50})
	if int64(p3c["latest_seq"].(float64)) != 0 ||
		int64(p3c["pruned_through_seq"].(float64)) != 100 ||
		p3c["gap_detected"] != true {
		t.Fatalf("Sub-scenario 3c (visible=0, after=50<100) mismatch: %#v", p3c)
	}

	// Sub-scenario 3d: visible_latest_seq == 0 && after_seq >= global_pruned (after_seq=100 and 120)
	// -> pruned_through_seq=0, gap_detected=false
	for _, cursor := range []int64{100, 120} {
		_, p3d := callToolJSON(t, session, ToolEventList, map[string]any{"after_seq": cursor})
		if int64(p3d["latest_seq"].(float64)) != 0 ||
			int64(p3d["pruned_through_seq"].(float64)) != 0 ||
			p3d["gap_detected"] != false ||
			int64(p3d["next_after_seq"].(float64)) != cursor {
			t.Fatalf("Sub-scenario 3d (visible=0, after=%d>=100) mismatch: %#v", cursor, p3d)
		}
	}
}

func setPrunedThroughSeqForTest(t *testing.T, dbPath string, seq int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(
		`INSERT INTO app_settings (key, value, updated_at) VALUES (?, ?, '2026-01-01T00:00:00.000Z')
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		domain.SettingKeyEventsPrunedThroughSeq,
		strconv.FormatInt(seq, 10),
	); err != nil {
		t.Fatalf("set events_pruned_through_seq: %v", err)
	}
}

// assertIndistinguishableNotFoundEnvelope verifies that an excluded-source error response matches
// a genuine non-existent ID error response byte-for-byte (after normalizing the queried ID) and
// carries code=="not_found" with zero extra metadata or leakage.
func assertIndistinguishableNotFoundEnvelope(
	t *testing.T,
	tool string,
	hiddenPayload map[string]any,
	hiddenID string,
	missingPayload map[string]any,
	missingID string,
) {
	t.Helper()
	hiddenErr, ok1 := hiddenPayload["error"].(map[string]any)
	missingErr, ok2 := missingPayload["error"].(map[string]any)
	if !ok1 || !ok2 {
		t.Fatalf("%s: expected error envelopes, got hidden=%#v missing=%#v", tool, hiddenPayload, missingPayload)
	}
	if hiddenErr["code"] != "not_found" || missingErr["code"] != "not_found" {
		t.Fatalf("%s: expected not_found codes, got hidden=%#v missing=%#v", tool, hiddenPayload, missingPayload)
	}
	rawHidden, err := json.Marshal(hiddenPayload)
	if err != nil {
		t.Fatalf("%s: marshal hidden payload: %v", tool, err)
	}
	rawMissing, err := json.Marshal(missingPayload)
	if err != nil {
		t.Fatalf("%s: marshal missing payload: %v", tool, err)
	}
	normHidden := strings.ReplaceAll(string(rawHidden), hiddenID, "<ID>")
	normMissing := strings.ReplaceAll(string(rawMissing), missingID, "<ID>")
	if normHidden != normMissing {
		t.Fatalf("%s: hidden and non-existent error envelopes differ:\n hidden: %s\nmissing: %s", tool, normHidden, normMissing)
	}
}
