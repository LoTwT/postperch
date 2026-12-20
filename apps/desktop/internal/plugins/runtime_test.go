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
		o.RunTimeout = 150 * time.Millisecond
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
	goroutineSamples := make([]int, segments)
	heapSamples := make([]uint64, segments)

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
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		goroutineSamples[seg] = runtime.NumGoroutine()
		heapSamples[seg] = ms.HeapAlloc
	}

	t.Logf("F6 stability across %d segments (%d calls): goroutines=%v heapAlloc=%v",
		segments, segments*roundsPerSegment, goroutineSamples, heapSamples)

	// Verify goroutines do not exhibit monotonic climb or unbounded growth.
	monotonicGoroutines := true
	for i := 1; i < segments; i++ {
		if goroutineSamples[i] <= goroutineSamples[i-1] {
			monotonicGoroutines = false
			break
		}
	}
	if monotonicGoroutines || goroutineSamples[segments-1]-goroutineSamples[0] > 4 {
		t.Fatalf("goroutine trend indicates leak: samples=%v", goroutineSamples)
	}

	// Verify heap memory remains stable across segments (no unbounded growth).
	if heapSamples[segments-1] > heapSamples[0]+(16<<20) {
		t.Fatalf("heapAlloc grew unexpectedly across segments: samples=%v", heapSamples)
	}

	// F17: verify ring buffers actually filled and evicted oldest entries when exceeding capacity.
	logSnap := sb.Logs().Snapshot()
	if len(logSnap) != 8 {
		t.Fatalf("expected log ring buffer to be full at cap=8, got len=%d", len(logSnap))
	}
	diagSnap := sb.NetworkGuard().Diagnostics().Snapshot()
	if len(diagSnap) != 8 {
		t.Fatalf("expected diagnostic ring buffer to be full at cap=8, got len=%d", len(diagSnap))
	}
}

func TestF17RingBufferEvictsOldestEntries(t *testing.T) {
	src := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.f17-evict","name":"F17","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export function emitLogsAndBlocked() {
  for (let i = 0; i < 20; i++) {
    host.log("info", "msg-" + i);
  }
  for (let i = 0; i < 15; i++) {
    try {
      host.http.request({ url: "http://blocked-" + i + ".example/test" });
    } catch (_e) {}
  }
  return true;
}
`
	sb := buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
		o.LogCapacity = 8
		o.DiagnosticCapacity = 6
	})

	if _, err := sb.Call(context.Background(), "emitLogsAndBlocked"); err != nil {
		t.Fatalf("emitLogsAndBlocked failed: %v", err)
	}

	logs := sb.Logs().Snapshot()
	if len(logs) != 8 {
		t.Fatalf("expected 8 retained logs, got %d", len(logs))
	}
	for i, entry := range logs {
		want := fmt.Sprintf("msg-%d", 12+i)
		if entry.Message != want {
			t.Fatalf("log[%d]: got %q, want %q (oldest entries must be evicted)", i, entry.Message, want)
		}
	}

	diags := sb.NetworkGuard().Diagnostics().Snapshot()
	if len(diags) != 6 {
		t.Fatalf("expected 6 retained diagnostics, got %d", len(diags))
	}
	for i, d := range diags {
		wantSub := fmt.Sprintf("blocked-%d.example", 9+i)
		if !strings.Contains(d.URL, wantSub) {
			t.Fatalf("diag[%d]: got URL %q, want substring %q", i, d.URL, wantSub)
		}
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
  // Real single oversized allocation (> 2 MiB MemoryLimit) triggers catchable RangeError in moejs.
  let u8Err = "";
  try {
    new Uint8Array(10 * 1024 * 1024);
  } catch (e) {
    u8Err = e.name;
  }
  let abErr = "";
  try {
    new ArrayBuffer(10 * 1024 * 1024);
  } catch (e) {
    abErr = e.name;
  }
  return u8Err + ":" + abErr;
}

export function uncaughtRangeError() {
  new Uint8Array(10 * 1024 * 1024);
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

	// 2. Catchable RangeError from real single oversized Uint8Array & ArrayBuffer allocations.
	res, err = sb.Call(context.Background(), "catchableRangeError")
	if err != nil {
		t.Fatalf("catchableRangeError failed: %v", err)
	}
	if res != "RangeError:RangeError" {
		t.Fatalf("expected RangeError:RangeError caught by JS on oversized single allocations, got %v", res)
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

type lockObserverKVStore struct {
	inner     *MemoryKVStore
	onAttempt chan struct{}
}

func (l *lockObserverKVStore) Get(ctx context.Context, instanceID, key string) (string, bool, error) {
	return l.inner.Get(ctx, instanceID, key)
}

func (l *lockObserverKVStore) Set(ctx context.Context, instanceID, key, value string) error {
	select {
	case l.onAttempt <- struct{}{}:
	default:
	}
	return l.inner.Set(ctx, instanceID, key, value)
}

func (l *lockObserverKVStore) Delete(ctx context.Context, instanceID, key string) error {
	select {
	case l.onAttempt <- struct{}{}:
	default:
	}
	return l.inner.Delete(ctx, instanceID, key)
}

func TestR02KVWriteLockWaitCancellationAndRunGenDrift(t *testing.T) {
	// Verify that MemoryKVStore honors ctx/runGen AFTER acquiring its write lock:
	// if cancellation or runGen drift happens while waiting for the store write lock,
	// neither Set nor Delete mutates the underlying store.
	t.Run("set_blocked_on_lock_then_runGen_drifts", func(t *testing.T) {
		memKV := NewMemoryKVStore()
		attemptCh := make(chan struct{}, 1)
		obsKV := &lockObserverKVStore{inner: memKV, onAttempt: attemptCh}

		src := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.r02-kv-set","name":"R02Set","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export function writeKV() {
  host.kv.set("etag", "v2");
  return "ok";
}
`
		sb := buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
			o.KVStore = obsKV
			o.RunTimeout = 5 * time.Second
		})

		// Hold MemoryKVStore write lock so Set blocks waiting for it.
		memKV.mu.Lock()
		errCh := make(chan error, 1)
		go func() {
			_, err := sb.Call(context.Background(), "writeKV")
			errCh <- err
		}()

		select {
		case <-attemptCh:
		case <-time.After(3 * time.Second):
			memKV.mu.Unlock()
			t.Fatalf("timed out waiting for kv.set to reach storage lock")
		}
		// Give Set a brief moment to block on memKV.mu.Lock(), then drift runGen without canceling ctx.
		time.Sleep(15 * time.Millisecond)
		sb.bumpRunGenOnly()
		memKV.mu.Unlock()

		select {
		case err := <-errCh:
			if !errors.Is(err, ErrRunExpired) {
				t.Fatalf("expected ErrRunExpired when runGen drifted while waiting for KV lock, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for writeKV call")
		}

		if val, found, err := memKV.Get(context.Background(), sb.instanceID, "etag"); err != nil || found {
			t.Fatalf("expected 0 persisted writes after lock-wait runGen drift, got found=%v val=%q err=%v", found, val, err)
		}
	})

	t.Run("delete_blocked_on_lock_then_ctx_canceled", func(t *testing.T) {
		memKV := NewMemoryKVStore()
		attemptCh := make(chan struct{}, 1)
		obsKV := &lockObserverKVStore{inner: memKV, onAttempt: attemptCh}

		src := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.r02-kv-del","name":"R02Del","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export function deleteKV() {
  host.kv.delete("keep_me");
  return "ok";
}
`
		sb := buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
			o.KVStore = obsKV
			o.RunTimeout = 5 * time.Second
		})
		if err := memKV.Set(context.Background(), sb.instanceID, "keep_me", "original"); err != nil {
			t.Fatalf("seed KV: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		memKV.mu.Lock()
		errCh := make(chan error, 1)
		go func() {
			_, err := sb.Call(ctx, "deleteKV")
			errCh <- err
		}()

		select {
		case <-attemptCh:
		case <-time.After(3 * time.Second):
			memKV.mu.Unlock()
			t.Fatalf("timed out waiting for kv.delete to reach storage lock")
		}
		time.Sleep(15 * time.Millisecond)
		cancel()
		memKV.mu.Unlock()

		select {
		case err := <-errCh:
			if !errors.Is(err, ErrRunExpired) || !errors.Is(err, context.Canceled) {
				t.Fatalf("expected BOTH ErrRunExpired and context.Canceled when ctx canceled while waiting for KV delete lock, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for deleteKV call")
		}

		val, found, err := memKV.Get(context.Background(), sb.instanceID, "keep_me")
		if err != nil || !found || val != "original" {
			t.Fatalf("expected pre-existing key preserved after canceled lock-wait delete, got found=%v val=%q err=%v", found, val, err)
		}
	})

	t.Run("async_hook_delete_blocked_on_lock_then_ctx_canceled", func(t *testing.T) {
		memKV := NewMemoryKVStore()
		attemptCh := make(chan struct{}, 1)
		obsKV := &lockObserverKVStore{inner: memKV, onAttempt: attemptCh}

		src := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.r02-async-kv-del","name":"R02AsyncDel","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export async function deleteKVAsync() {
  await Promise.resolve();
  host.kv.delete("keep_async");
  return "ok";
}
`
		sb := buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
			o.KVStore = obsKV
			o.RunTimeout = 5 * time.Second
		})
		if err := memKV.Set(context.Background(), sb.instanceID, "keep_async", "original"); err != nil {
			t.Fatalf("seed KV: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		memKV.mu.Lock()
		errCh := make(chan error, 1)
		go func() {
			_, err := sb.Call(ctx, "deleteKVAsync")
			errCh <- err
		}()

		select {
		case <-attemptCh:
		case <-time.After(3 * time.Second):
			memKV.mu.Unlock()
			t.Fatalf("timed out waiting for async kv.delete to reach storage lock")
		}
		time.Sleep(15 * time.Millisecond)
		cancel()
		memKV.mu.Unlock()

		select {
		case err := <-errCh:
			if !errors.Is(err, ErrRunExpired) || !errors.Is(err, context.Canceled) {
				t.Fatalf("async hook expected BOTH ErrRunExpired and context.Canceled when ctx canceled while waiting for KV lock, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for deleteKVAsync call")
		}

		val, found, err := memKV.Get(context.Background(), sb.instanceID, "keep_async")
		if err != nil || !found || val != "original" {
			t.Fatalf("expected pre-existing key preserved after canceled async lock-wait delete, got found=%v val=%q err=%v", found, val, err)
		}
	})

	t.Run("plain_unbound_canceled_ctx_keeps_plain_context_canceled", func(t *testing.T) {
		memKV := NewMemoryKVStore()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := memKV.Set(ctx, "inst-plain", "k", "v")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on plain canceled ctx, got %v", err)
		}
		if errors.Is(err, ErrRunExpired) {
			t.Fatalf("plain unbound ctx must not wrap ErrRunExpired, got %v", err)
		}
	})
}

func TestR05TestConnectionReadOnlyEnforcement(t *testing.T) {
	committer := &recordingBatchCommitter{}
	kv := NewMemoryKVStore()

	src := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.r05-readonly","name":"R05","version":"1.0.0","role":"source","entry_lang":"js","permissions":{"network":{}}}
*/
export function sync() {
  host.kv.set("cursor", "c1");
  return host.commitBatch([{ external_id: "m1", title: "ok" }], { cursor: "c1" }, 0);
}

export function testConnection() {
  const cached = host.kv.get("cursor");
  const commitType = typeof host.commitBatch;
  let kvSetBlocked = false;
  try {
    host.kv.set("cursor", "mutated");
  } catch (_e) {
    kvSetBlocked = true;
  }
  let kvDelBlocked = false;
  try {
    host.kv.delete("cursor");
  } catch (_e) {
    kvDelBlocked = true;
  }
  return {
    cached: cached,
    commit_batch_typeof: commitType,
    kv_set_blocked: kvSetBlocked,
    kv_del_blocked: kvDelBlocked,
  };
}
`
	sb := buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
		o.KVStore = kv
		o.BatchCommitter = committer
	})

	// 1. sync() can commit batches and write KV.
	if _, err := sb.Call(context.Background(), "sync"); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	committer.mu.Lock()
	syncCommits := committer.calls
	committer.mu.Unlock()
	if syncCommits != 1 {
		t.Fatalf("expected 1 commitBatch call during sync, got %d", syncCommits)
	}

	// 2. testConnection() MUST NOT expose commitBatch or allow KV writes.
	res, err := sb.Call(context.Background(), "testConnection")
	if err != nil {
		t.Fatalf("testConnection failed: %v", err)
	}
	m := res.(map[string]any)
	if m["cached"] != "c1" {
		t.Fatalf("testConnection should still be able to read host.kv.get, got %v", m["cached"])
	}
	if m["commit_batch_typeof"] != "undefined" {
		t.Fatalf("testConnection must not expose host.commitBatch, got typeof=%v", m["commit_batch_typeof"])
	}
	if m["kv_set_blocked"] != true || m["kv_del_blocked"] != true {
		t.Fatalf("testConnection must block kv.set/kv.delete, got %#v", m)
	}

	committer.mu.Lock()
	afterCommits := committer.calls
	committer.mu.Unlock()
	if afterCommits != 1 {
		t.Fatalf("expected 0 commitBatch calls during testConnection, total calls=%d", afterCommits)
	}
	val, found, err := kv.Get(context.Background(), sb.instanceID, "cursor")
	if err != nil || !found || val != "c1" {
		t.Fatalf("expected KV value unchanged after testConnection, got found=%v val=%q err=%v", found, val, err)
	}
}

// TestCompiledModuleCacheConcurrentLoadAndBound verifies that cached *moejs.Module instances
// are safely reused across concurrent moejs.Runtime executions with zero data races and that
// the cache enforces its bounded capacity.
func TestCompiledModuleCacheConcurrentLoadAndBound(t *testing.T) {
	src := `/* @postperch-manifest
{"schema_version":1,"id":"postperch.cache-race","name":"CacheRace","version":"1.0.0","role":"source","entry_lang":"ts","permissions":{"network":{}}}
*/
let moduleLocalCounter: number = 0;
export function compute(x: number): { sum: number; local: number } {
  moduleLocalCounter += 1;
  return { sum: x * 2 + 1, local: moduleLocalCounter };
}
`
	m, err := ParseEmbeddedManifest([]byte(src))
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	approval, err := NewApprovalRecord(m, []byte(src), nil, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}

	// Build two sandboxes and verify they share the exact cached *moejs.Module pointer.
	sb1, err := NewSandbox(SandboxOptions{
		InstanceID: "cache-race-1",
		Manifest:   m,
		Source:     []byte(src),
		Approval:   approval,
	})
	if err != nil {
		t.Fatalf("NewSandbox 1: %v", err)
	}
	defer sb1.Close()

	sb2, err := NewSandbox(SandboxOptions{
		InstanceID: "cache-race-2",
		Manifest:   m,
		Source:     []byte(src),
		Approval:   approval,
	})
	if err != nil {
		t.Fatalf("NewSandbox 2: %v", err)
	}
	defer sb2.Close()

	if sb1.module != sb2.module {
		t.Fatalf("expected second NewSandbox to reuse cached *moejs.Module pointer")
	}

	// Execute 16 concurrent sandboxes sharing the cached *moejs.Module to verify race-free
	// multi-runtime isolation (each runtime gets its own fresh moduleLocalCounter == 1).
	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sb, err := NewSandbox(SandboxOptions{
				InstanceID: fmt.Sprintf("cache-worker-%d", idx),
				Manifest:   m,
				Source:     []byte(src),
				Approval:   approval,
			})
			if err != nil {
				errCh <- fmt.Errorf("worker %d NewSandbox: %w", idx, err)
				return
			}
			defer sb.Close()
			for round := 0; round < 3; round++ {
				res, err := sb.Call(context.Background(), "compute", idx+round)
				if err != nil {
					errCh <- fmt.Errorf("worker %d round %d Call: %w", idx, round, err)
					return
				}
				got, ok := res.(map[string]any)
				if !ok {
					errCh <- fmt.Errorf("worker %d unexpected result %T", idx, res)
					return
				}
				wantSum := int64((idx+round)*2 + 1)
				gotSum, okSum := got["sum"].(int64)
				gotLocal, okLocal := got["local"].(int64)
				if !okSum || !okLocal || gotSum != wantSum || gotLocal != 1 {
					errCh <- fmt.Errorf("worker %d round %d got %#v, want sum=%d local=1", idx, round, got, wantSum)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Verify bounded LRU eviction on an isolated cache instance.
	smallCache := newCompiledModuleCache(3)
	for i := 0; i < 6; i++ {
		modSrc := fmt.Sprintf("export function f() { return %d; }\n", i)
		mod, err := compilePluginModule(fmt.Sprintf("m%d.ts", i), EntryLangTS, []byte(modSrc))
		if err != nil {
			t.Fatalf("compilePluginModule(%d): %v", i, err)
		}
		smallCache.put(compiledModuleCacheKey{
			entryName:      fmt.Sprintf("m%d.ts", i),
			entryLang:      EntryLangTS,
			artifactSHA256: ComputeArtifactHash([]byte(modSrc)),
		}, mod)
	}
	if got := smallCache.len(); got != 3 {
		t.Fatalf("bounded cache len = %d, want 3", got)
	}
	if got := defaultCompiledModuleCache.len(); got > maxCompiledModuleCacheEntries {
		t.Fatalf("default cache len = %d exceeds cap %d", got, maxCompiledModuleCacheEntries)
	}
}
