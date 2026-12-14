package plugins

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

func buildApprovedSandbox(t *testing.T, src string, cfg map[string]any, customize func(*SandboxOptions)) *Sandbox {
	t.Helper()
	sourceBytes := []byte(src)
	m, err := ParseEmbeddedManifest(sourceBytes)
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	approval, err := NewApprovalRecord(m, sourceBytes, cfg, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	opts := SandboxOptions{
		InstanceID: m.ID + "-inst",
		Manifest:   m,
		Source:     sourceBytes,
		Approval:   approval,
		Config:     cfg,
		KVStore:    NewMemoryKVStore(),
	}
	if customize != nil {
		customize(&opts)
	}
	sb, err := NewSandbox(opts)
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	t.Cleanup(func() { sb.Close() })
	return sb
}

func TestSandboxInterpreterModeNoDynamicCodeAndTSExecution(t *testing.T) {
	// Explicit pure-Go interpreter assertion (CGO_ENABLED=0).
	if moejs.JITEnabled() {
		t.Fatalf("expected moejs.JITEnabled() == false")
	}

	// Single-file TypeScript execution with type annotations + dynamic code checks + role checks.
	tsSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.ts-check",
  "name": "TS Check",
  "version": "1.0.0",
  "role": "target",
  "entry_lang": "ts",
  "permissions": {
    "network": {}
  }
}
*/
interface InputPayload {
  label: string;
  count: number;
}

export async function run(input: InputPayload): Promise<Record<string, unknown>> {
  let evalBlocked = false;
  try {
    eval("1 + 1");
  } catch (e: any) {
    evalBlocked = e && e.name === "EvalError";
  }

  let fnBlocked = false;
  try {
    new Function("return 42")();
  } catch (e: any) {
    fnBlocked = e && e.name === "EvalError";
  }

  let dynamicImportBlocked = false;
  try {
    await import("./nope.js");
  } catch (e: any) {
    dynamicImportBlocked = Boolean(e);
  }

  let hostFrozen = false;
  try {
    (host as any).injected = 123;
  } catch (_e) {
    hostFrozen = true;
  }

  return {
    greeting: input.label + ":" + (input.count * 2),
    eval_blocked: evalBlocked,
    fn_blocked: fnBlocked,
    dynamic_import_blocked: dynamicImportBlocked,
    commit_batch_typeof: typeof (host as any).commitBatch,
    host_frozen: hostFrozen,
    instance_id: host.instanceId,
  };
}
`
	sb := buildApprovedSandbox(t, tsSrc, nil, nil)
	res, err := sb.Call(context.Background(), "run", map[string]any{"label": "ok", "count": 21})
	if err != nil {
		t.Fatalf("Call(run) failed: %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T (%v)", res, res)
	}
	if m["greeting"] != "ok:42" {
		t.Fatalf("unexpected greeting: %v", m["greeting"])
	}
	if m["eval_blocked"] != true {
		t.Fatalf("expected eval to be blocked with EvalError, got %v", m["eval_blocked"])
	}
	if m["fn_blocked"] != true {
		t.Fatalf("expected new Function to be blocked with EvalError, got %v", m["fn_blocked"])
	}
	if m["dynamic_import_blocked"] != true {
		t.Fatalf("expected dynamic import() to be blocked, got %v", m["dynamic_import_blocked"])
	}
	if m["commit_batch_typeof"] != "undefined" {
		t.Fatalf("target role must not expose host.commitBatch, got %v", m["commit_batch_typeof"])
	}
	if m["host_frozen"] != true {
		t.Fatalf("expected host global object to be frozen, got %v", m["host_frozen"])
	}

	// Static import must be rejected at NewSandbox time.
	staticImportSrc := []byte(`/* @postperch-manifest
{"schema_version":1,"id":"postperch.static-imp","name":"Imp","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
import foo from "./other.js";
export function sync() { return foo; }
`)
	impManifest, err := ParseEmbeddedManifest(staticImportSrc)
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	impApproval, err := NewApprovalRecord(impManifest, staticImportSrc, nil, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	if _, err := NewSandbox(SandboxOptions{
		Manifest: impManifest,
		Source:   staticImportSrc,
		Approval: impApproval,
	}); !errors.Is(err, ErrDynamicImportDisallowed) {
		t.Fatalf("expected ErrDynamicImportDisallowed for static import, got %v", err)
	}
}

func TestSandboxConcurrentCallRejected(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("done"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	src := fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.concurrent",
  "name": "Concurrent",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["endpoint"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function sync() {
  const resp = await fetch(%q);
  return await resp.text();
}
`, srv.URL)

	sb := buildApprovedSandbox(t, src, map[string]any{"endpoint": srv.URL}, func(o *SandboxOptions) {
		o.RunTimeout = 5 * time.Second
	})

	// F18: never call t.Fatalf inside child goroutine; communicate via buffered error channel.
	firstDone := make(chan error, 1)
	go func() {
		_, err := sb.Call(context.Background(), "sync")
		firstDone <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first Call to start HTTP request")
	}

	_, secondErr := sb.Call(context.Background(), "sync")
	if !errors.Is(secondErr, ErrConcurrentCall) {
		close(release)
		t.Fatalf("expected ErrConcurrentCall on overlapping Call, got %v", secondErr)
	}

	close(release)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first Call failed unexpectedly: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for first Call to complete")
	}
}

func TestSandboxTimeoutsCancellationAndSyncHTTPBudget(t *testing.T) {
	// 1. CPU infinite loop timeout & active cancellation.
	cpuSrc := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.cpu-loop","name":"CPU","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export function spin() {
  let n = 0;
  while (true) { n++; }
}
`
	sbCPU := buildApprovedSandbox(t, cpuSrc, nil, func(o *SandboxOptions) {
		o.RunTimeout = 120 * time.Millisecond
	})
	start := time.Now()
	_, err := sbCPU.Call(context.Background(), "spin")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded for CPU loop, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("CPU loop timeout took too long: %v", elapsed)
	}

	// Active cancellation via parent context.
	sbCancel := buildApprovedSandbox(t, cpuSrc, nil, func(o *SandboxOptions) {
		o.RunTimeout = 10 * time.Second
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	_, err = sbCancel.Call(ctx, "spin")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for active cancel, got %v", err)
	}

	// Active cancellation via Disable(), then rejected until Enable().
	sbDisable := buildApprovedSandbox(t, cpuSrc, nil, func(o *SandboxOptions) {
		o.RunTimeout = 10 * time.Second
	})
	go func() {
		time.Sleep(60 * time.Millisecond)
		sbDisable.Disable()
	}()
	_, err = sbDisable.Call(context.Background(), "spin")
	if !errors.Is(err, ErrInstanceDisabled) {
		t.Fatalf("expected ErrInstanceDisabled on Disable(), got %v", err)
	}
	_, err = sbDisable.Call(context.Background(), "spin")
	if !errors.Is(err, ErrInstanceDisabled) {
		t.Fatalf("expected ErrInstanceDisabled while disabled, got %v", err)
	}
	if err := sbDisable.Enable(); err != nil {
		t.Fatalf("Enable() failed: %v", err)
	}

	// 2. Slow server for async fetch() timeout AND sync host.http.request(timeoutMs: 60000) budget test.
	var activeHandlers atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		activeHandlers.Add(1)
		defer activeHandlers.Add(-1)
		select {
		case <-time.After(30 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	httpSrc := fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.slow-http",
  "name": "SlowHTTP",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["endpoint"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function slowFetch() {
  const r = await fetch(%q);
  return await r.text();
}

export function slowSyncHTTP() {
  // Plugin tries to request 60s timeout, exceeding host 150ms budget.
  return host.http.request({ url: %q, timeoutMs: 60000 });
}
`, srv.URL, srv.URL)

	sbHTTP := buildApprovedSandbox(t, httpSrc, map[string]any{"endpoint": srv.URL}, func(o *SandboxOptions) {
		o.RunTimeout = 150 * time.Millisecond
	})

	start = time.Now()
	_, err = sbHTTP.Call(context.Background(), "slowFetch")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded for slowFetch, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("slowFetch timeout took too long: %v", elapsed)
	}

	start = time.Now()
	_, err = sbHTTP.Call(context.Background(), "slowSyncHTTP")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded when sync HTTP requests 60s > 150ms host budget, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("slowSyncHTTP should not honor plugin 60s timeout beyond host budget; elapsed=%v", elapsed)
	}

	// Wait briefly for server handlers to observe closed connections and drop back to 0.
	deadline := time.Now().Add(2 * time.Second)
	for activeHandlers.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := activeHandlers.Load(); got != 0 {
		t.Fatalf("expected 0 active server handlers after timeout cleanup, got %d", got)
	}
}

func TestSandboxMultiRoundGoroutineStabilityTrend(t *testing.T) {
	// F6: Multi-segment sampling (>= 3 segments) confirming no monotonic goroutine leak
	// across repeated async fetch timeouts and normal calls, plus F17 bounded ring buffers.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-time.After(5 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	src := fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.stability",
  "name": "Stability",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["endpoint"],
      "allow_loopback_config": true
    }
  }
}
*/
export async function fast() {
  host.log("info", "fast-tick");
  const r = await fetch(%q + "/fast");
  return await r.text();
}
export async function slow() {
  const r = await fetch(%q + "/slow");
  return await r.text();
}
`, srv.URL, srv.URL)

	sb := buildApprovedSandbox(t, src, map[string]any{"endpoint": srv.URL}, func(o *SandboxOptions) {
		o.RunTimeout = 40 * time.Millisecond
		o.LogCapacity = 8
		o.DiagnosticCapacity = 8
	})

	// Warm up one cycle so transport/httptest goroutines settle.
	if _, err := sb.Call(context.Background(), "fast"); err != nil {
		t.Fatalf("warmup fast failed: %v", err)
	}
	runtime.GC()
	time.Sleep(30 * time.Millisecond)

	const segments = 4
	const roundsPerSegment = 10
	samples := make([]int, segments)

	for seg := 0; seg < segments; seg++ {
		for r := 0; r < roundsPerSegment; r++ {
			if r%2 == 0 {
				if _, err := sb.Call(context.Background(), "fast"); err != nil {
					t.Fatalf("segment %d round %d fast failed: %v", seg, r, err)
				}
			} else {
				_, err := sb.Call(context.Background(), "slow")
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("segment %d round %d slow expected DeadlineExceeded, got %v", seg, r, err)
				}
			}
		}
		sb.NetworkGuard().CloseIdleConnections()
		runtime.GC()
		time.Sleep(40 * time.Millisecond)
		samples[seg] = runtime.NumGoroutine()
	}

	t.Logf("goroutine samples across %d segments (%d total calls): %v", segments, segments*roundsPerSegment, samples)
	// Verify no unbounded monotonic growth across segments (final segment must not climb linearly with calls).
	delta := samples[segments-1] - samples[0]
	if delta > 8 {
		t.Fatalf("suspected goroutine leak across segments: samples=%v (delta=%d)", samples, delta)
	}

	// F17: verify bounded ring buffers did not exceed fixed capacity.
	if sb.Logs().Len() > sb.Logs().Cap() || sb.Logs().Cap() != 8 {
		t.Fatalf("log ring buffer exceeded capacity: len=%d cap=%d", sb.Logs().Len(), sb.Logs().Cap())
	}
	if sb.NetworkGuard().Diagnostics().Len() > sb.NetworkGuard().Diagnostics().Cap() || sb.NetworkGuard().Diagnostics().Cap() != 8 {
		t.Fatalf("diagnostic ring buffer exceeded capacity: len=%d cap=%d", sb.NetworkGuard().Diagnostics().Len(), sb.NetworkGuard().Diagnostics().Cap())
	}
}

type recordingKVStore struct {
	mu       sync.Mutex
	setCalls int
	data     map[string]string
}

func (r *recordingKVStore) Get(_ context.Context, _, key string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.data[key]
	return v, ok, nil
}

func (r *recordingKVStore) Set(_ context.Context, _, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setCalls++
	if r.data == nil {
		r.data = make(map[string]string)
	}
	r.data[key] = value
	return nil
}

func (r *recordingKVStore) Delete(_ context.Context, _, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.data, key)
	return nil
}

type recordingBatchCommitter struct {
	mu       sync.Mutex
	calls    int
	requests []BatchCommitRequest
}

func (r *recordingBatchCommitter) CommitBatch(_ context.Context, req BatchCommitRequest) (BatchCommitResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.requests = append(r.requests, req)
	return BatchCommitResult{
		Committed: len(req.Messages),
		Revision:  req.ExpectedRevision + 1,
	}, nil
}

func TestSandboxExpiredRunGenRejectsKVSetToStringDriftAndCommitBatchIndependently(t *testing.T) {
	// R1-b: Verify independently (WITHOUT interrupting JS or canceling runCtx) that:
	// 1. runGen drift occurring INSIDE value.toString() during host.kv.set rejects write with ErrRunExpired (0 KV writes).
	// 2. runGen drift occurring INSIDE getter/toJSON during host.commitBatch rejects commit with ErrRunExpired (0 commits).

	// Subtest 1: kv.set toString() runGen drift.
	t.Run("kv.set_toString_drift", func(t *testing.T) {
		kv := &recordingKVStore{}
		var sb *Sandbox
		src := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.kv-drift","name":"KVDrift","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export function writeWithToStringDrift() {
  host.kv.set("etag", {
    toString() {
      host.log("info", "trigger-kv-drift");
      return "stale-etag-value";
    }
  });
  return "unexpected-success";
}
`
		sb = buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
			o.KVStore = kv
			o.LogSink = func(entry LogEntry) {
				if entry.Message == "trigger-kv-drift" && sb != nil {
					// Advance runGen WITHOUT interrupting JS or canceling runCtx.
					sb.bumpRunGenOnly()
				}
			}
		})

		_, err := sb.Call(context.Background(), "writeWithToStringDrift")
		if !errors.Is(err, ErrRunExpired) {
			t.Fatalf("expected ErrRunExpired on kv.set after toString runGen drift, got %v", err)
		}
		kv.mu.Lock()
		writes := kv.setCalls
		kv.mu.Unlock()
		if writes != 0 {
			t.Fatalf("expected 0 KV writes after runGen drift, got %d", writes)
		}
	})

	// Subtest 2: commitBatch getter/toJSON runGen drift (completely independent from kv.set).
	t.Run("commitBatch_drift", func(t *testing.T) {
		committer := &recordingBatchCommitter{}
		var sb *Sandbox
		src := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.commit-drift","name":"CommitDrift","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export function commitWithDrift() {
  const checkpoint = {
    toJSON() {
      host.log("info", "trigger-commit-drift");
      return { cursor: "stale-cursor" };
    }
  };
  return host.commitBatch([{ external_id: "m1", title: "hi" }], checkpoint, 0);
}
`
		sb = buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
			o.BatchCommitter = committer
			o.LogSink = func(entry LogEntry) {
				if entry.Message == "trigger-commit-drift" && sb != nil {
					sb.bumpRunGenOnly()
				}
			}
		})

		_, err := sb.Call(context.Background(), "commitWithDrift")
		if !errors.Is(err, ErrRunExpired) {
			t.Fatalf("expected ErrRunExpired on commitBatch after runGen drift, got %v", err)
		}
		committer.mu.Lock()
		calls := committer.calls
		committer.mu.Unlock()
		if calls != 0 {
			t.Fatalf("expected 0 BatchCommitter calls after runGen drift, got %d", calls)
		}
	})
}

func TestSandboxDualTrackMemoryGuardrailsAndReturnCap(t *testing.T) {
	// Track 1: Uncatchable *moejs.MemoryLimitError (JS try/catch MUST NOT swallow it).
	memSrc := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.mem-guard","name":"MemGuard","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export function oomLoop() {
  try {
    const junk = [];
    for (let i = 0; i < 1000000; i++) {
      junk.push("x".repeat(4096));
    }
    return "finished";
  } catch (e) {
    return "caught:" + String(e);
  }
}

export function catchableRangeError() {
  try {
    new Array(-1);
    return "no-error";
  } catch (e) {
    return e.name;
  }
}

export function uncaughtRangeError() {
  new Array(-1);
}

export function bigReturn() {
  return "a".repeat(8192);
}
`
	sb := buildApprovedSandbox(t, memSrc, nil, func(o *SandboxOptions) {
		o.MemoryLimitBytes = 2 << 20 // 2 MiB
		o.MaxReturnBytes = 1024      // 1 KiB
		o.RunTimeout = 5 * time.Second
	})

	// 1. Uncatchable MemoryLimitError
	res, err := sb.Call(context.Background(), "oomLoop")
	if err == nil {
		t.Fatalf("expected MemoryLimitError, got result=%v", res)
	}
	if !errors.Is(err, moejs.ErrMemoryLimit) {
		t.Fatalf("expected errors.Is(err, moejs.ErrMemoryLimit), got %v", err)
	}
	var mle *moejs.MemoryLimitError
	if !errors.As(err, &mle) {
		t.Fatalf("expected errors.As(err, *moejs.MemoryLimitError), got %T: %v", err, err)
	}

	// 2. Catchable RangeError (caught inside JS)
	res, err = sb.Call(context.Background(), "catchableRangeError")
	if err != nil {
		t.Fatalf("catchableRangeError failed: %v", err)
	}
	if res != "RangeError" {
		t.Fatalf("expected RangeError caught by JS, got %v", res)
	}

	// 3. Uncaught RangeError returns JS *moejs.Exception (not MemoryLimitError)
	_, err = sb.Call(context.Background(), "uncaughtRangeError")
	if err == nil {
		t.Fatalf("expected error from uncaughtRangeError")
	}
	if errors.Is(err, moejs.ErrMemoryLimit) {
		t.Fatalf("uncaught RangeError must not be misclassified as MemoryLimitError: %v", err)
	}
	var exc *moejs.Exception
	if !errors.As(err, &exc) || exc.Name() != "RangeError" {
		t.Fatalf("expected *moejs.Exception(RangeError), got %T: %v", err, err)
	}

	// 4. ToGoWith(MaxReturnBytes) hard return byte cap
	_, err = sb.Call(context.Background(), "bigReturn")
	if !errors.Is(err, ErrReturnTooLarge) || !errors.Is(err, moejs.ErrTooLarge) {
		t.Fatalf("expected ErrReturnTooLarge + moejs.ErrTooLarge, got %v", err)
	}
	if strings.Contains(err.Error(), strings.Repeat("a", 500)) {
		t.Fatalf("error message should not dump full oversized payload")
	}
}
