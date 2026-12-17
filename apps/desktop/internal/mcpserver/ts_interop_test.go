package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

func requireTSInterop(getenv func(string) string) bool {
	return strings.TrimSpace(getenv("POSTPERCH_REQUIRE_TS_INTEROP")) == "1"
}

func isValidMCPSDKESMDir(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	for _, rel := range []string{
		filepath.Join("client", "streamableHttp.js"),
		filepath.Join("client", "index.js"),
		"types.js",
	} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			return false
		}
	}
	return true
}

func resolveTSInteropDeps(
	desktopDir string,
	getenv func(string) string,
	lookPath func(string) (string, error),
) (nodeBin, sdkBase string, checked []string, err error) {
	nodeBin, err = lookPath("node")
	if err != nil {
		return "", "", nil, fmt.Errorf("node binary not found in PATH: %w", err)
	}

	var candidates []string
	if envDir := strings.TrimSpace(getenv("POSTPERCH_MCP_SDK_DIR")); envDir != "" {
		cleanEnv := filepath.Clean(envDir)
		candidates = append(candidates,
			filepath.Join(cleanEnv, "dist", "esm"),
			cleanEnv,
			filepath.Join(cleanEnv, "@modelcontextprotocol", "sdk", "dist", "esm"),
		)
	}
	candidates = append(candidates,
		filepath.Join(desktopDir, "testdata", "ts-interop", "node_modules", "@modelcontextprotocol", "sdk", "dist", "esm"),
		filepath.Join(desktopDir, "..", "..", "node_modules", "@modelcontextprotocol", "sdk", "dist", "esm"),
	)

	for _, cand := range candidates {
		clean := filepath.Clean(cand)
		checked = append(checked, clean)
		if isValidMCPSDKESMDir(clean) {
			return nodeBin, clean, checked, nil
		}
	}
	return "", "", checked, fmt.Errorf("@modelcontextprotocol/sdk ESM entrypoint not found (checked: %s)", strings.Join(checked, ", "))
}

func TestResolveTSInteropDepsPriorityAndGating(t *testing.T) {
	t.Parallel()

	mkSDK := func(t *testing.T, esmDir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(esmDir, "client"), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", esmDir, err)
		}
		for _, rel := range []string{
			filepath.Join("client", "streamableHttp.js"),
			filepath.Join("client", "index.js"),
			"types.js",
		} {
			if err := os.WriteFile(filepath.Join(esmDir, rel), []byte("export {}\n"), 0o600); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}
	}

	repoDir := t.TempDir()
	desktopDir := filepath.Join(repoDir, "apps", "desktop")
	if err := os.MkdirAll(desktopDir, 0o755); err != nil {
		t.Fatalf("mkdir desktopDir: %v", err)
	}

	fakeLookPath := func(name string) (string, error) { return "/usr/local/bin/" + name, nil }
	missingNode := func(string) (string, error) { return "", exec.ErrNotFound }

	// 1. Missing node fails resolution.
	if _, _, _, err := resolveTSInteropDeps(desktopDir, func(string) string { return "" }, missingNode); err == nil {
		t.Fatalf("expected error when node is missing")
	}

	// 2. Missing SDK in all 3 locations fails resolution.
	if _, _, _, err := resolveTSInteropDeps(desktopDir, func(string) string { return "" }, fakeLookPath); err == nil {
		t.Fatalf("expected error when SDK is absent")
	}

	// 3. Fallback to repo root node_modules.
	rootESM := filepath.Join(repoDir, "node_modules", "@modelcontextprotocol", "sdk", "dist", "esm")
	mkSDK(t, rootESM)
	_, got, _, err := resolveTSInteropDeps(desktopDir, func(string) string { return "" }, fakeLookPath)
	if err != nil || got != rootESM {
		t.Fatalf("root fallback: got (%q, %v), want (%q, nil)", got, err, rootESM)
	}

	// 4. apps/desktop/testdata/ts-interop/node_modules overrides repo root.
	testdataESM := filepath.Join(desktopDir, "testdata", "ts-interop", "node_modules", "@modelcontextprotocol", "sdk", "dist", "esm")
	mkSDK(t, testdataESM)
	_, got, _, err = resolveTSInteropDeps(desktopDir, func(string) string { return "" }, fakeLookPath)
	if err != nil || got != testdataESM {
		t.Fatalf("testdata priority: got (%q, %v), want (%q, nil)", got, err, testdataESM)
	}

	// 5. POSTPERCH_MCP_SDK_DIR overrides both testdata and repo root.
	envPkgDir := filepath.Join(t.TempDir(), "custom-sdk")
	envESM := filepath.Join(envPkgDir, "dist", "esm")
	mkSDK(t, envESM)
	_, got, _, err = resolveTSInteropDeps(desktopDir, func(k string) string {
		if k == "POSTPERCH_MCP_SDK_DIR" {
			return envPkgDir
		}
		return ""
	}, fakeLookPath)
	if err != nil || got != envESM {
		t.Fatalf("env priority: got (%q, %v), want (%q, nil)", got, err, envESM)
	}

	// 6. Explicit gating toggle checks.
	if !requireTSInterop(func(k string) string { return "1" }) {
		t.Fatalf("expected POSTPERCH_REQUIRE_TS_INTEROP=1 to enable strict requirement")
	}
	if requireTSInterop(func(k string) string { return "" }) || requireTSInterop(func(k string) string { return "0" }) {
		t.Fatalf("expected unset/0 POSTPERCH_REQUIRE_TS_INTEROP not to require interop")
	}
}

func TestRealTypeScriptMCPClientInterop(t *testing.T) {
	desktopDir := filepath.Clean(filepath.Join("..", ".."))
	nodeBin, sdkBase, _, err := resolveTSInteropDeps(desktopDir, os.Getenv, exec.LookPath)
	if err != nil {
		if requireTSInterop(os.Getenv) {
			t.Fatalf("POSTPERCH_REQUIRE_TS_INTEROP=1: %v (run pnpm install --frozen-lockfile or set POSTPERCH_MCP_SDK_DIR)", err)
		}
		t.Skipf("skipping TS MCP Client interop test: %v (set POSTPERCH_MCP_SDK_DIR, install under apps/desktop/testdata/ts-interop/node_modules, or run pnpm install --frozen-lockfile at repo root; set POSTPERCH_REQUIRE_TS_INTEROP=1 to fail instead of skip)", err)
	}

	desktopVersion, err := buildinfo.ReadDesktopVersion(desktopDir)
	if err != nil {
		t.Fatalf("ReadDesktopVersion: %v", err)
	}

	h := newTestHarness(t)
	h.ctrl.serverVersion = desktopVersion

	ctx := context.Background()
	if _, err := h.store.TargetConfigCreate(ctx, domain.TargetConfigCreateInput{
		TargetID:         "webhook-1",
		PluginInstanceID: "plug-1",
		Idempotency:      domain.TargetIdempotencyDeliveryID,
	}); err != nil {
		t.Fatalf("TargetConfigCreate: %v", err)
	}

	agentMsg, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "rss-interop",
		ExternalID:  "ts-1",
		Kind:        "article",
		Title:       "Agent triage target",
		Content:     "Body for TS client interop",
		ContentType: domain.ContentTypePlain,
	})
	if err != nil {
		t.Fatalf("MessageCreate agentMsg: %v", err)
	}
	if _, err := h.store.DeliveryCreate(ctx, domain.DeliveryCreateInput{
		MessageID: agentMsg.Message.ID,
		TargetID:  "webhook-1",
		RequestID: "interop-req-1",
	}); err != nil {
		t.Fatalf("DeliveryCreate: %v", err)
	}

	humanMsg, err := h.store.MessageCreate(ctx, domain.MessageCreateInput{
		SourceID:    "rss-interop",
		ExternalID:  "ts-2",
		Kind:        "alert",
		Title:       "Human triaged target",
		Content:     "Protected by human decision",
		ContentType: domain.ContentTypeMarkdown,
	})
	if err != nil {
		t.Fatalf("MessageCreate humanMsg: %v", err)
	}
	if _, err := h.store.MessageTriage(ctx, domain.MessageTriageInput{
		MessageID:        humanMsg.Message.ID,
		TriageStatus:     domain.TriageStatusArchived,
		Actor:            domain.TriageActorHuman,
		ExpectedRevision: 0,
		Summary:          domain.Set("human locked"),
	}); err != nil {
		t.Fatalf("human MessageTriage: %v", err)
	}

	status, err := h.ctrl.Enable(ctx, EnableOptions{Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	token1, err := h.ctrl.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}

	// Local test control server so the TS client can trigger Go-side store mutations and token rotation deterministically.
	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/trigger-message":
			created, err := h.store.MessageCreate(r.Context(), domain.MessageCreateInput{
				SourceID:    "native-ui",
				ExternalID:  "live-push-1",
				Kind:        "note",
				Title:       "Live push message",
				Content:     "Triggers postperch://inbox and postperch://events",
				ContentType: domain.ContentTypePlain,
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"message_id": created.Message.ID})
		case "/trigger-delivery":
			created, err := h.store.DeliveryCreate(r.Context(), domain.DeliveryCreateInput{
				MessageID: agentMsg.Message.ID,
				TargetID:  "webhook-1",
				RequestID: "interop-live-del-1",
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"delivery_id": created.Delivery.ID})
		case "/rotate-token":
			newTok, err := h.ctrl.RotateToken(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"token": newTok})
		case "/check-state":
			activeSSE := 0
			h.ctrl.mu.Lock()
			if h.ctrl.activeEpoch != nil {
				h.ctrl.activeEpoch.mu.Lock()
				for _, n := range h.ctrl.activeEpoch.activeSSE {
					activeSSE += n
				}
				h.ctrl.activeEpoch.mu.Unlock()
			}
			h.ctrl.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]int{
				"active_sse":           activeSSE,
				"active_subscriptions": h.ctrl.ActiveSubscriptions(),
				"bus_subscriptions":    h.bus.SubscriptionCount(),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer controlSrv.Close()

	scriptPath := filepath.Join(t.TempDir(), "interop.mjs")
	if err := os.WriteFile(scriptPath, []byte(tsInteropScript), 0o600); err != nil {
		t.Fatalf("write interop script: %v", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, nodeBin, scriptPath)
	cmd.Env = append(os.Environ(),
		"SDK_BASE="+sdkBase,
		"MCP_ENDPOINT="+status.Endpoint,
		"MCP_TOKEN="+token1,
		"CONTROL_URL="+controlSrv.URL,
		"AGENT_MSG_ID="+agentMsg.Message.ID,
		"AGENT_ENTITY_ID="+agentMsg.Message.EntityID,
		"HUMAN_MSG_ID="+humanMsg.Message.ID,
		"HUMAN_ENTITY_ID="+humanMsg.Message.EntityID,
		"EXPECTED_VERSION="+desktopVersion,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real TypeScript MCP client interop failed: %v\noutput:\n%s", err, string(output))
	}

	waitUntil(t, 2*time.Second, "zero subscriptions after TS client interop completes", func() bool {
		return h.ctrl.ActiveSubscriptions() == 0 && h.bus.SubscriptionCount() == 0
	})
}

const tsInteropScript = `
import assert from "node:assert/strict"
import path from "node:path"
import { pathToFileURL } from "node:url"

const sdkBase = process.env.SDK_BASE
const endpoint = process.env.MCP_ENDPOINT
const token1 = process.env.MCP_TOKEN
const controlUrl = process.env.CONTROL_URL
const agentMsgId = process.env.AGENT_MSG_ID
const agentEntityId = process.env.AGENT_ENTITY_ID
const humanMsgId = process.env.HUMAN_MSG_ID
const humanEntityId = process.env.HUMAN_ENTITY_ID
const expectedVersion = process.env.EXPECTED_VERSION

const { Client } = await import(pathToFileURL(path.join(sdkBase, "client/index.js")).href)
const { StreamableHTTPClientTransport } = await import(pathToFileURL(path.join(sdkBase, "client/streamableHttp.js")).href)
const { ResourceUpdatedNotificationSchema } = await import(pathToFileURL(path.join(sdkBase, "types.js")).href)

function parseToolText(result) {
  assert.ok(Array.isArray(result.content) && result.content.length > 0, "expected tool content")
  return JSON.parse(result.content[0].text)
}

const notifications = []
const waiters = []
function pushNotification(uri) {
  notifications.push(uri)
  for (let i = waiters.length - 1; i >= 0; i--) {
    const w = waiters[i]
    if (w.check()) {
      waiters.splice(i, 1)
      w.resolve()
    }
  }
}
function waitForNotifications(check, timeoutMs = 3000) {
  if (check()) return Promise.resolve()
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      reject(new Error("timed out waiting for notifications; received=" + JSON.stringify(notifications)))
    }, timeoutMs)
    waiters.push({
      check,
      resolve: () => {
        clearTimeout(timer)
        resolve()
      },
    })
  })
}

const transport1 = new StreamableHTTPClientTransport(new URL(endpoint), {
  requestInit: {
    headers: {
      Authorization: "Bearer " + token1,
    },
  },
  reconnectionOptions: {
    maxRetries: 0,
    initialReconnectionDelay: 50,
    maxReconnectionDelay: 100,
    reconnectionDelayGrowFactor: 1,
  },
})

const client1 = new Client({ name: "postperch-ts-interop", version: "1.0.0" })
client1.setNotificationHandler(ResourceUpdatedNotificationSchema, (notif) => {
  pushNotification(notif.params.uri)
})

await client1.connect(transport1)

// 1. Handshake & server metadata
const serverInfo = client1.getServerVersion()
assert.equal(serverInfo?.name, "postperch")
assert.equal(serverInfo?.version, expectedVersion)
const oldSessionId = transport1.sessionId
assert.ok(oldSessionId && oldSessionId.length > 0, "expected Mcp-Session-Id from initialize")

// 2. Exact 5 whitelisted tools
const toolsResp = await client1.listTools()
const toolNames = toolsResp.tools.map((t) => t.name).sort()
assert.deepEqual(toolNames, ["entity_get", "entity_list", "entity_triage", "event_list", "message_get"])

// 3. Exact 2 whitelisted resources
const resourcesResp = await client1.listResources()
const resourceUris = resourcesResp.resources.map((r) => r.uri).sort()
assert.deepEqual(resourceUris, ["postperch://events", "postperch://inbox"])

// 4. entity_list + entity_get
const listRes = await client1.callTool({ name: "entity_list", arguments: { limit: 10 } })
assert.ok(!listRes.isError)
const listData = parseToolText(listRes)
assert.equal(listData.entities.length, 2)

const entGetRes = await client1.callTool({ name: "entity_get", arguments: { entity_id: agentEntityId, observations_limit: 10 } })
assert.ok(!entGetRes.isError)
const entGetData = parseToolText(entGetRes)
assert.equal(entGetData.entity.id, agentEntityId)
assert.equal(entGetData.head_message.id, agentMsgId)
assert.equal(entGetData.observations.length, 1)

// 5. message_get (direct PK lookup + bounded delivery summary)
const getRes = await client1.callTool({ name: "message_get", arguments: { message_id: agentMsgId } })
assert.ok(!getRes.isError)
const getData = parseToolText(getRes)
assert.equal(getData.message.id, agentMsgId)
assert.equal(getData.deliveries.length, 1)
assert.equal(getData.deliveries[0].target_id, "webhook-1")
assert.equal(getData.has_more, false)

// 6. entity_triage: normal agent triage + tri-state patch
const triage1Res = await client1.callTool({
  name: "entity_triage",
  arguments: {
    entity_id: agentEntityId,
    triage_status: "triaged",
    expected_revision: 0,
    based_on_seq: 1,
    summary: "triaged from TS SDK",
    labels: ["ts-sdk", "a, b"],
  },
})
assert.ok(!triage1Res.isError)
const triage1 = parseToolText(triage1Res)
assert.equal(triage1.entity.triaged_by, "agent")
assert.equal(triage1.entity.triage_revision, 1)
assert.equal(triage1.entity.summary, "triaged from TS SDK")
assert.deepEqual(triage1.entity.labels, ["ts-sdk", "a, b"])

const triage2Res = await client1.callTool({
  name: "entity_triage",
  arguments: {
    entity_id: agentEntityId,
    triage_status: "triaged",
    expected_revision: 1,
    summary: null,
  },
})
assert.ok(!triage2Res.isError)
const triage2 = parseToolText(triage2Res)
assert.equal(triage2.entity.triage_revision, 2)
assert.equal(triage2.entity.summary, undefined)
assert.deepEqual(triage2.entity.labels, ["ts-sdk", "a, b"])

// 7. entity_triage: reject overwriting human triage + reject override_human
const protectedRes = await client1.callTool({
  name: "entity_triage",
  arguments: {
    entity_id: humanEntityId,
    triage_status: "dismissed",
    expected_revision: 1,
  },
})
assert.equal(protectedRes.isError, true)
const protectedErr = parseToolText(protectedRes)
assert.equal(protectedErr.error.code, "human_triage_protected")
assert.equal(protectedErr.error.current_entity.triage_status, "archived")

const overrideRes = await client1.callTool({
  name: "entity_triage",
  arguments: {
    entity_id: humanEntityId,
    triage_status: "dismissed",
    expected_revision: 1,
    override_human: true,
  },
})
assert.equal(overrideRes.isError, true)
const overrideErr = parseToolText(overrideRes)
assert.equal(overrideErr.error.code, "invalid_argument")

// 8. event_list single snapshot
const evRes = await client1.callTool({ name: "event_list", arguments: { after_seq: 0, limit: 50 } })
assert.ok(!evRes.isError)
const evData = parseToolText(evRes)
assert.ok(evData.events.length >= 4)
assert.ok(evData.latest_seq >= evData.next_after_seq)

// 9. readResource whitelisted & reject non-whitelisted
const eventsWatermark = JSON.parse((await client1.readResource({ uri: "postperch://events" })).contents[0].text)
const inboxWatermark = JSON.parse((await client1.readResource({ uri: "postperch://inbox" })).contents[0].text)
assert.equal(eventsWatermark.uri, "postperch://events")
assert.equal(inboxWatermark.uri, "postperch://inbox")
assert.ok(eventsWatermark.latest_seq >= inboxWatermark.latest_seq)

await assert.rejects(() => client1.readResource({ uri: "postperch://targets/webhook-1/pending" }))

// 10. subscribeResource & receive real notifications/resources/updated over SSE
await client1.subscribeResource({ uri: "postperch://events" })
await client1.subscribeResource({ uri: "postperch://inbox" })

const msgResp = await fetch(controlUrl + "/trigger-message", { method: "POST" })
assert.equal(msgResp.status, 200)

await waitForNotifications(
  () => notifications.includes("postperch://events") && notifications.includes("postperch://inbox"),
)

// Non-message delivery event pushes postperch://events ONLY (not postperch://inbox)
notifications.length = 0
const delResp = await fetch(controlUrl + "/trigger-delivery", { method: "POST" })
assert.equal(delResp.status, 200)
await waitForNotifications(() => notifications.includes("postperch://events"))
await new Promise((r) => setTimeout(r, 150))
assert.ok(!notifications.includes("postperch://inbox"), "delivery event must not trigger postperch://inbox")

// 11. Rotate token while TS client is connected: old SSE disconnects, old token & old sessionId return 401
const beforeRotate = await (await fetch(controlUrl + "/check-state")).json()
assert.ok(beforeRotate.active_sse >= 1, "expected live TS SSE connection before rotation")
assert.equal(beforeRotate.active_subscriptions, 2)
assert.equal(beforeRotate.bus_subscriptions, 2)

const rotResp = await fetch(controlUrl + "/rotate-token", { method: "POST" })
assert.equal(rotResp.status, 200)
const { token: token2 } = await rotResp.json()
assert.ok(token2 && token2 !== token1)

const afterRotate = await (await fetch(controlUrl + "/check-state")).json()
assert.equal(afterRotate.active_sse, 0, "expected old TS SSE stream terminated immediately on rotation")
assert.equal(afterRotate.active_subscriptions, 0)
assert.equal(afterRotate.bus_subscriptions, 0)

// Old token -> 401
const oldTokResp = await fetch(endpoint, {
  method: "POST",
  headers: {
    Authorization: "Bearer " + token1,
    "Mcp-Session-Id": oldSessionId,
    "Content-Type": "application/json",
    Accept: "application/json, text/event-stream",
  },
  body: JSON.stringify({ jsonrpc: "2.0", id: 99, method: "tools/list" }),
})
assert.equal(oldTokResp.status, 401)

// New token + OLD Mcp-Session-Id -> 401
const reusedSessionResp = await fetch(endpoint, {
  method: "POST",
  headers: {
    Authorization: "Bearer " + token2,
    "Mcp-Session-Id": oldSessionId,
    "Content-Type": "application/json",
    Accept: "application/json, text/event-stream",
  },
  body: JSON.stringify({ jsonrpc: "2.0", id: 100, method: "tools/list" }),
})
assert.equal(reusedSessionResp.status, 401)

// Existing TS client1 request fails after rotation
await assert.rejects(() => client1.listTools())
await client1.close()

// 12. Fresh TS client with rotated token2 works cleanly
const transport2 = new StreamableHTTPClientTransport(new URL(endpoint), {
  requestInit: {
    headers: {
      Authorization: "Bearer " + token2,
    },
  },
  reconnectionOptions: {
    maxRetries: 0,
    initialReconnectionDelay: 50,
    maxReconnectionDelay: 100,
    reconnectionDelayGrowFactor: 1,
  },
})
const client2 = new Client({ name: "postperch-ts-interop-2", version: "1.0.0" })
await client2.connect(transport2)
assert.ok(transport2.sessionId && transport2.sessionId !== oldSessionId)
const toolsAfterRotate = await client2.listTools()
assert.equal(toolsAfterRotate.tools.length, 5)
await transport2.terminateSession()
await client2.close()

console.log("TS_INTEROP_OK")
`
