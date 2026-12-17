package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

type stubEntityLookupStore struct {
	mu        sync.Mutex
	snapshots map[string]domain.EntityLookupSnapshot
	hook      func(ctx context.Context, instanceID string, keys []string) (map[string]domain.EntityLookupSnapshot, error)
	calls     int
}

func (s *stubEntityLookupStore) LookupEntities(
	ctx context.Context,
	instanceID string,
	keys []string,
) (map[string]domain.EntityLookupSnapshot, error) {
	s.mu.Lock()
	s.calls++
	hook := s.hook
	snapCopy := make(map[string]domain.EntityLookupSnapshot, len(s.snapshots))
	for k, v := range s.snapshots {
		snapCopy[k] = v
	}
	s.mu.Unlock()

	if hook != nil {
		return hook(ctx, instanceID, keys)
	}
	out := make(map[string]domain.EntityLookupSnapshot, len(keys))
	for _, k := range keys {
		if v, ok := snapCopy[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

func buildLookupTestSandbox(
	t *testing.T,
	role PluginRole,
	exports []string,
	src string,
	lookupStore EntityLookupStore,
	secrets map[string]string,
) *Sandbox {
	t.Helper()
	exportsJSON, _ := json.Marshal(exports)
	manifestSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.test-lookup",
  "name": "Test Lookup Plugin",
  "version": "1.0.0",
  "role": "` + string(role) + `",
  "entry": "plugin.js",
  "entry_lang": "js",
  "exports": ` + string(exportsJSON) + `,
  "permissions": {
    "secrets": ["api_key"]
  }
}
*/
` + src

	manifest, err := ParseEmbeddedManifest([]byte(manifestSrc))
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	approval, err := NewApprovalRecord(manifest, []byte(manifestSrc), map[string]any{}, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	var secProv SecretProvider = MapSecretProvider{}
	if len(secrets) > 0 {
		secProv = MapSecretProvider(secrets)
	}
	sb, err := NewSandbox(SandboxOptions{
		InstanceID:     "inst-lookup-test",
		Manifest:       manifest,
		Source:         []byte(manifestSrc),
		Approval:       approval,
		Config:         map[string]any{},
		EntityLookup:   lookupStore,
		SecretProvider: secProv,
	})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	t.Cleanup(sb.Close)
	return sb
}

func TestHostEntitiesLookupRoleAndReadOnlyVisibility(t *testing.T) {
	ctx := context.Background()
	lookup := &stubEntityLookupStore{
		snapshots: map[string]domain.EntityLookupSnapshot{
			"k1": {State: "open", Hash: "h1", Seq: 1},
		},
	}

	t.Run("target_plugin_cannot_see_host_entities", func(t *testing.T) {
		sb := buildLookupTestSandbox(t, RoleTarget, []string{"deliver", "testConnection"}, `
export async function deliver() {
  return {
    hasEntities: typeof host.entities !== "undefined",
    hasKey: Object.prototype.hasOwnProperty.call(host, "entities"),
  };
}
export async function testConnection() {
  return { ok: typeof host.entities === "undefined" };
}
`, lookup, nil)

		res, err := sb.Call(ctx, "deliver", map[string]any{})
		if err != nil {
			t.Fatalf("deliver: %v", err)
		}
		m := res.(map[string]any)
		if m["hasEntities"] != false || m["hasKey"] != false {
			t.Fatalf("target plugin must NOT see host.entities, got %+v", m)
		}
		if lookup.calls != 0 {
			t.Fatalf("target plugin must never invoke entity lookup store, got %d calls", lookup.calls)
		}
	})

	t.Run("source_testConnection_readonly_cannot_see_host_entities", func(t *testing.T) {
		sb := buildLookupTestSandbox(t, RoleSource, []string{"sync", "testConnection"}, `
export async function sync() {
  const snap = host.entities.lookup(["k1"]);
  return { ok: true, seq: snap.k1.seq };
}
export async function testConnection() {
  return {
    hasEntities: typeof host.entities !== "undefined",
    hasKey: Object.prototype.hasOwnProperty.call(host, "entities"),
  };
}
`, lookup, nil)

		resRO, err := sb.Call(ctx, "testConnection", map[string]any{})
		if err != nil {
			t.Fatalf("Call(testConnection): %v", err)
		}
		mRO := resRO.(map[string]any)
		if mRO["hasEntities"] != false || mRO["hasKey"] != false {
			t.Fatalf("testConnection read-only run must NOT see host.entities, got %+v", mRO)
		}

		resSync, err := sb.Call(ctx, "sync", map[string]any{})
		if err != nil {
			t.Fatalf("Call(sync): %v", err)
		}
		if resSync.(map[string]any)["seq"] != int64(1) {
			t.Fatalf("sync lookup expected seq=1, got %+v", resSync)
		}
	})
}

func TestHostEntitiesLookupInputValidationAndLimits(t *testing.T) {
	ctx := context.Background()
	lookup := &stubEntityLookupStore{
		snapshots: map[string]domain.EntityLookupSnapshot{
			"ok-key": {State: "open", Hash: "abc", Seq: 2},
		},
	}

	sb := buildLookupTestSandbox(t, RoleSource, []string{"sync"}, `
export async function sync(input) {
  switch (input.case) {
    case "missing_arg":
      return host.entities.lookup();
    case "null_arg":
      return host.entities.lookup(null);
    case "obj_arg":
      return host.entities.lookup({ "0": "ok-key", length: 1 });
    case "str_arg":
      return host.entities.lookup("ok-key");
    case "extra_source_arg":
      return host.entities.lookup(["ok-key"], "other-source-key");
    case "explicit_undefined_second_arg":
      return host.entities.lookup(["ok-key"], undefined);
    case "three_args_with_undefined_second":
      return host.entities.lookup(["ok-key"], undefined, "other-source-key");
    case "too_many_keys": {
      const keys = [];
      for (let i = 0; i < 101; i++) keys.push("k-" + i);
      return host.entities.lookup(keys);
    }
    case "key_too_long":
      return host.entities.lookup(["x".repeat(513)]);
    case "total_bytes_over_64kib":
      return host.entities.lookup(["z".repeat(70000)]);
    case "empty_key":
      return host.entities.lookup([""]);
    case "whitespace_key":
      return host.entities.lookup(["   \t\n "]);
    case "non_string_number":
      return host.entities.lookup([123]);
    case "non_string_null":
      return host.entities.lookup([null]);
    case "non_string_obj":
      return host.entities.lookup([{}]);
    case "empty_array": {
      const r = host.entities.lookup([]);
      return {
        isNullProto: Object.getPrototypeOf(r) === null,
        count: Object.keys(r).length,
      };
    }
    case "exact_100_keys_and_512b": {
      const keys = [];
      for (let i = 0; i < 99; i++) keys.push("k-" + i);
      keys.push("a".repeat(512));
      const r = host.entities.lookup(keys);
      return { count: Object.keys(r).length };
    }
    default:
      throw new Error("unknown case");
  }
}
`, lookup, nil)

	rejectCases := []string{
		"missing_arg",
		"null_arg",
		"obj_arg",
		"str_arg",
		"extra_source_arg",
		"explicit_undefined_second_arg",
		"three_args_with_undefined_second",
		"too_many_keys",
		"key_too_long",
		"total_bytes_over_64kib",
		"empty_key",
		"whitespace_key",
		"non_string_number",
		"non_string_null",
		"non_string_obj",
	}
	for _, tc := range rejectCases {
		t.Run("reject_"+tc, func(t *testing.T) {
			if _, err := sb.Call(ctx, "sync", map[string]any{"case": tc}); err == nil {
				t.Fatalf("case %s expected rejection, got nil error", tc)
			}
		})
	}

	resEmpty, err := sb.Call(ctx, "sync", map[string]any{"case": "empty_array"})
	if err != nil {
		t.Fatalf("empty_array: %v", err)
	}
	mEmpty := resEmpty.(map[string]any)
	if mEmpty["isNullProto"] != true || mEmpty["count"] != int64(0) {
		t.Fatalf("empty_array unexpected result: %+v", mEmpty)
	}

	resMax, err := sb.Call(ctx, "sync", map[string]any{"case": "exact_100_keys_and_512b"})
	if err != nil {
		t.Fatalf("exact_100_keys_and_512b: %v", err)
	}
	if resMax.(map[string]any)["count"] != int64(0) {
		t.Fatalf("exact_100_keys_and_512b unexpected result: %+v", resMax)
	}
}

func TestHostEntitiesLookupPrototypePollutionRedactionAndMinimalShape(t *testing.T) {
	ctx := context.Background()
	secretVal := "ghp_SUPERSECRETTOKEN99887766"
	lookup := &stubEntityLookupStore{
		snapshots: map[string]domain.EntityLookupSnapshot{
			"__proto__":   {State: "open:" + secretVal, Hash: "hash:" + secretVal, Seq: 7},
			"constructor": {State: "closed", Hash: "h-ctor", Seq: 3},
			"toString":    {State: "merged", Hash: "h-tostr", Seq: 9},
		},
	}

	sb := buildLookupTestSandbox(t, RoleSource, []string{"sync"}, `
export async function sync() {
  const res = host.entities.lookup(["__proto__", "constructor", "toString", "missing"]);
  const protoDesc = Object.getOwnPropertyDescriptor(res, "__proto__");
  const ctorDesc = Object.getOwnPropertyDescriptor(res, "constructor");
  const toStrDesc = Object.getOwnPropertyDescriptor(res, "toString");
  const entryKeys = Object.keys(protoDesc.value).sort();
  return {
    isNullProto: Object.getPrototypeOf(res) === null,
    objectProtoPolluted: ({}).state !== undefined || ({}).seq !== undefined,
    hasMissing: Object.prototype.hasOwnProperty.call(res, "missing"),
    protoState: protoDesc.value.state,
    protoHash: protoDesc.value.hash,
    protoSeq: protoDesc.value.seq,
    ctorState: ctorDesc.value.state,
    toStrSeq: toStrDesc.value.seq,
    entryKeys,
  };
}
`, lookup, map[string]string{"api_key": secretVal})

	raw, err := sb.Call(ctx, "sync", map[string]any{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	m := raw.(map[string]any)
	if m["isNullProto"] != true {
		t.Fatalf("lookup result must have null prototype, got %+v", m)
	}
	if m["objectProtoPolluted"] != false {
		t.Fatalf("Object.prototype was polluted! %+v", m)
	}
	if m["hasMissing"] != false {
		t.Fatalf("missing keys must be omitted from lookup result, got %+v", m)
	}
	if strings.Contains(m["protoState"].(string), secretVal) || strings.Contains(m["protoHash"].(string), secretVal) {
		t.Fatalf("Redactor failed to redact secret from lookup output: state=%q hash=%q", m["protoState"], m["protoHash"])
	}
	if !strings.Contains(m["protoState"].(string), "[REDACTED]") || !strings.Contains(m["protoHash"].(string), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in lookup output: state=%q hash=%q", m["protoState"], m["protoHash"])
	}
	if m["protoSeq"] != int64(7) || m["ctorState"] != "closed" || m["toStrSeq"] != int64(9) {
		t.Fatalf("unexpected sensitive-key lookup values: %+v", m)
	}
	keysSlice := m["entryKeys"].([]any)
	if len(keysSlice) != 3 || keysSlice[0] != "hash" || keysSlice[1] != "seq" || keysSlice[2] != "state" {
		t.Fatalf("lookup entry must contain ONLY {state, hash, seq}, got keys=%v", keysSlice)
	}
}

func TestHostEntitiesLookupLifecycleGuardsAtAllThreeCheckpoints(t *testing.T) {
	t.Run("checkpoint_1_pre_decode_cancelled_context", func(t *testing.T) {
		lookup := &stubEntityLookupStore{
			snapshots: map[string]domain.EntityLookupSnapshot{"k1": {State: "open", Hash: "h1", Seq: 1}},
		}
		sb := buildLookupTestSandbox(t, RoleSource, []string{"sync"}, `
export async function sync() {
  return host.entities.lookup(["k1"]);
}
`, lookup, nil)

		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := sb.Call(cctx, "sync", map[string]any{}); err == nil {
			t.Fatalf("expected cancelled context failure before decode")
		}
		if lookup.calls != 0 {
			t.Fatalf("cancelled run must never reach entity lookup store, got %d calls", lookup.calls)
		}
	})

	t.Run("checkpoint_2_and_3_runGen_invalidated_during_lookup_returns_no_partial_data", func(t *testing.T) {
		var sb *Sandbox
		lookup := &stubEntityLookupStore{
			hook: func(_ context.Context, _ string, _ []string) (map[string]domain.EntityLookupSnapshot, error) {
				// Simulate concurrent uninstall / upgrade / disable bumping runGen during lookup.
				sb.bumpRunGenOnly()
				return map[string]domain.EntityLookupSnapshot{
					"k1": {State: "open", Hash: "h1", Seq: 1},
				}, nil
			},
		}
		sb = buildLookupTestSandbox(t, RoleSource, []string{"sync"}, `
export async function sync() {
  try {
    const r = host.entities.lookup(["k1"]);
    return { leaked: true, r };
  } catch (e) {
    return { leaked: false, err: String(e) };
  }
}
`, lookup, nil)

		res, err := sb.Call(context.Background(), "sync", map[string]any{})
		if err == nil {
			m := res.(map[string]any)
			if m["leaked"] != false {
				t.Fatalf("stale runGen during lookup must NOT leak partial data: %+v", m)
			}
		}
	})

	t.Run("store_error_propagates_without_partial_data", func(t *testing.T) {
		lookup := &stubEntityLookupStore{
			hook: func(_ context.Context, _ string, _ []string) (map[string]domain.EntityLookupSnapshot, error) {
				return nil, errors.New("db locked")
			},
		}
		sb := buildLookupTestSandbox(t, RoleSource, []string{"sync"}, `
export async function sync() {
  return host.entities.lookup(["k1"]);
}
`, lookup, nil)

		if _, err := sb.Call(context.Background(), "sync", map[string]any{}); err == nil {
			t.Fatalf("expected lookup store error to fail sync")
		}
	})
}
