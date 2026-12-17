package plugins

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
)

func TestHostCryptoHasHmacSecretMatrix(t *testing.T) {
	const (
		realSecret  = "hmac_super_secret_val_987654321"
		backendLeak = "keychain_internal_pin_leak_4242"
		otherSecret = "other_secret_not_hmac_12345"
	)

	pluginSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.hmac-probe",
  "name": "HMAC Probe",
  "version": "1.0.0",
  "role": "target",
  "entry_lang": "js",
  "permissions": {
    "network": {},
    "secrets": ["hmac_secret", "other_secret"],
    "crypto_hmac_secrets": ["hmac_secret"]
  }
}
*/
export function check(ref) {
  return host.crypto.hasHmacSecret(ref);
}
export function checkNoArgs() {
  return host.crypto.hasHmacSecret();
}
export function checkTwoArgs() {
  return host.crypto.hasHmacSecret("hmac_secret", "extra");
}
export function checkNonString(v) {
  return host.crypto.hasHmacSecret(v);
}
`

	// 1. Present non-empty secret -> returns true, never leaks plaintext; undeclared secret rejected.
	t.Run("present_and_unauthorized_and_arg_validation", func(t *testing.T) {
		sb := buildApprovedSandbox(t, pluginSrc, nil, func(o *SandboxOptions) {
			o.SecretProvider = MapSecretProvider{
				"hmac_secret":  realSecret,
				"other_secret": otherSecret,
			}
		})

		got, err := sb.Call(context.Background(), "check", "hmac_secret")
		if err != nil {
			t.Fatalf("check(hmac_secret) unexpected err: %v", err)
		}
		if got != true {
			t.Fatalf("check(hmac_secret) = %#v, want true", got)
		}

		// Undeclared in crypto_hmac_secrets (even though in permissions.secrets) -> ErrSecretNotAuthorized.
		_, err = sb.Call(context.Background(), "check", "other_secret")
		if !errors.Is(err, ErrSecretNotAuthorized) {
			t.Fatalf("check(other_secret) expected ErrSecretNotAuthorized, got %v", err)
		}
		if strings.Contains(err.Error(), otherSecret) || strings.Contains(err.Error(), realSecret) {
			t.Fatalf("error leaked secret plaintext: %v", err)
		}

		// Unknown secret ref -> ErrSecretNotAuthorized.
		_, err = sb.Call(context.Background(), "check", "unknown_ref")
		if !errors.Is(err, ErrSecretNotAuthorized) {
			t.Fatalf("check(unknown_ref) expected ErrSecretNotAuthorized, got %v", err)
		}

		// Argument count and type validation.
		if _, err := sb.Call(context.Background(), "checkNoArgs"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("checkNoArgs expected invalid_argument, got %v", err)
		}
		if _, err := sb.Call(context.Background(), "checkTwoArgs"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("checkTwoArgs expected invalid_argument, got %v", err)
		}
		if _, err := sb.Call(context.Background(), "check", ""); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("check('') expected invalid_argument, got %v", err)
		}
		if _, err := sb.Call(context.Background(), "check", "   "); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("check('   ') expected invalid_argument, got %v", err)
		}
		if _, err := sb.Call(context.Background(), "checkNonString", 123); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("checkNonString(123) expected invalid_argument, got %v", err)
		}
		if _, err := sb.Call(context.Background(), "checkNonString", nil); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("checkNonString(null) expected invalid_argument, got %v", err)
		}
	})

	// 2. Missing secret (plugins.ErrSecretNotFound and secrets.ErrSecretNotFound) -> returns false.
	t.Run("missing_returns_false", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"plugins_not_found", ErrSecretNotFound},
			{"secrets_not_found", secrets.ErrSecretNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sb := buildApprovedSandbox(t, pluginSrc, nil, func(o *SandboxOptions) {
					o.SecretProvider = funcSecretProvider(func(_ context.Context, _, _ string) (string, error) {
						return "", tc.err
					})
				})
				got, err := sb.Call(context.Background(), "check", "hmac_secret")
				if err != nil {
					t.Fatalf("expected nil error for missing secret, got %v", err)
				}
				if got != false {
					t.Fatalf("check(missing) = %#v, want false", got)
				}
			})
		}
	})

	// 3. Empty string secret -> returns false (never signs with empty key).
	t.Run("empty_string_returns_false", func(t *testing.T) {
		sb := buildApprovedSandbox(t, pluginSrc, nil, func(o *SandboxOptions) {
			o.SecretProvider = MapSecretProvider{
				"hmac_secret": "",
			}
		})
		got, err := sb.Call(context.Background(), "check", "hmac_secret")
		if err != nil {
			t.Fatalf("expected nil error for empty secret, got %v", err)
		}
		if got != false {
			t.Fatalf("check(empty) = %#v, want false", got)
		}
	})

	// 4. Keychain locked / backend failure during call -> MUST throw ErrRedactionUnavailable (never degrade to false, never leak details).
	t.Run("backend_failure_throws_fail_closed", func(t *testing.T) {
		var calls atomic.Int32
		sb := buildApprovedSandbox(t, pluginSrc, nil, func(o *SandboxOptions) {
			// Succeed during sandbox construction (preRegisterSecrets), then fail when hasHmacSecret is invoked
			// (simulating Keychain locking between sandbox creation and delivery execution).
			o.SecretProvider = funcSecretProvider(func(_ context.Context, _, ref string) (string, error) {
				n := calls.Add(1)
				if n <= 2 {
					return "", secrets.ErrSecretNotFound
				}
				return "", fmt.Errorf("keychain locked: %s %s", backendLeak, realSecret)
			})
		})
		_, err := sb.Call(context.Background(), "check", "hmac_secret")
		if !errors.Is(err, ErrRedactionUnavailable) {
			t.Fatalf("expected ErrRedactionUnavailable on backend failure, got %v", err)
		}
		if strings.Contains(err.Error(), backendLeak) || strings.Contains(err.Error(), realSecret) {
			t.Fatalf("backend error leaked details/plaintext: %v", err)
		}
	})
}

func TestRedirectBlockedMayHaveSentSemantics(t *testing.T) {
	// 1. Bare ErrRedirectBlocked (pre-send / synthetic) retains MayHaveSent == false.
	phase, mayHaveSent := ClassifyNetworkError(ErrRedirectBlocked)
	if phase != PhaseRedirectBlocked || mayHaveSent {
		t.Fatalf("bare ErrRedirectBlocked: got (%s, %v), want (%s, false)", phase, mayHaveSent, PhaseRedirectBlocked)
	}

	// 2. Post-POST 302 from upstream -> ErrRedirectBlocked with MayHaveSent == true, 0 hits on redirect target!
	var postHits, redirectTargetHits atomic.Int32
	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.redir-may-have-sent",
  "name": "Redir Probe",
  "version": "1.0.0",
  "role": "target",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["webhook_url"],
      "allow_public_redirects": false,
      "allow_loopback_config": false
    }
  }
}
*/
export function postAndCatch() {
  try {
    host.http.request({
      url: host.config.get("webhook_url"),
      method: "POST",
      body: "{\"hello\":\"world\"}"
    });
    return { threw: false };
  } catch (err) {
    return {
      threw: true,
      phase: err && err.error_phase,
      may_have_sent: Boolean(err && err.may_have_sent),
    };
  }
}
export function postUncaught() {
  return host.http.request({
    url: host.config.get("webhook_url"),
    method: "POST",
    body: "{\"hello\":\"world\"}"
  });
}
`
	sb := buildApprovedSandbox(t, src, map[string]any{"webhook_url": "https://hooks.example.com/notify"}, func(o *SandboxOptions) {
		o.BaseTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/notify" {
				postHits.Add(1)
				h := make(http.Header)
				h.Set("Location", "https://hooks.example.com/redirected")
				return &http.Response{
					StatusCode: http.StatusFound,
					Status:     "302 Found",
					Header:     h,
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
			redirectTargetHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("should-not-follow")),
				Request:    req,
			}, nil
		})
	})

	caught, err := sb.Call(context.Background(), "postAndCatch")
	if err != nil {
		t.Fatalf("postAndCatch failed: %v", err)
	}
	m := caught.(map[string]any)
	if m["threw"] != true || m["phase"] != "redirect_blocked" || m["may_have_sent"] != true {
		t.Fatalf("postAndCatch expected threw=true phase=redirect_blocked may_have_sent=true, got %#v", m)
	}

	_, uncaughtErr := sb.Call(context.Background(), "postUncaught")
	if !errors.Is(uncaughtErr, ErrRedirectBlocked) {
		t.Fatalf("postUncaught expected ErrRedirectBlocked, got %v", uncaughtErr)
	}
	uPhase, uMayHaveSent := ClassifyNetworkError(uncaughtErr)
	if uPhase != PhaseRedirectBlocked || !uMayHaveSent {
		t.Fatalf("postUncaught ClassifyNetworkError = (%s, %v), want (%s, true)", uPhase, uMayHaveSent, PhaseRedirectBlocked)
	}
	if postHits.Load() != 2 {
		t.Fatalf("expected 2 initial POST hits, got %d", postHits.Load())
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("redirect target must receive 0 requests, got %d", redirectTargetHits.Load())
	}
}

func TestHostCryptoHmacSha256StrictArgValidation(t *testing.T) {
	const hmacSecret = "hmac_strict_validation_key_9988"

	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.hmac-strict-args",
  "name": "HMAC Strict Args",
  "version": "1.0.0",
  "role": "target",
  "entry_lang": "js",
  "permissions": {
    "network": {},
    "secrets": ["hmac_secret"],
    "optional_secrets": ["hmac_secret"],
    "crypto_hmac_secrets": ["hmac_secret"]
  }
}
*/
export function signString(ref, payload) {
  return host.crypto.hmacSha256(ref, payload);
}
export function signBytes(ref, arr) {
  return host.crypto.hmacSha256(ref, new Uint8Array(arr));
}
export function signSubarray(ref, arr, start, end) {
  const full = new Uint8Array(arr);
  return host.crypto.hmacSha256(ref, full.subarray(start, end));
}
export function signOffsetView(ref, arr, offset, length) {
  const full = new Uint8Array(arr);
  return host.crypto.hmacSha256(ref, new Uint8Array(full.buffer, offset, length));
}
export function signEmptyUint8Array(ref) {
  return host.crypto.hmacSha256(ref, new Uint8Array(0));
}
export function signArrayBuffer() {
  return host.crypto.hmacSha256("hmac_secret", new ArrayBuffer(4));
}
export function signDataView() {
  return host.crypto.hmacSha256("hmac_secret", new DataView(new ArrayBuffer(4)));
}
export function signUint16Array() {
  return host.crypto.hmacSha256("hmac_secret", new Uint16Array([1, 2]));
}
export function signInt8Array() {
  return host.crypto.hmacSha256("hmac_secret", new Int8Array([1, 2]));
}
export function signUint8ClampedArray() {
  return host.crypto.hmacSha256("hmac_secret", new Uint8ClampedArray([1, 2, 3]));
}
export function signSpoofedClampedArray() {
  const clamped = new Uint8ClampedArray([1, 2, 3]);
  Object.setPrototypeOf(clamped, Uint8Array.prototype);
  Object.defineProperty(clamped, Symbol.toStringTag, { value: "Uint8Array" });
  return host.crypto.hmacSha256("hmac_secret", clamped);
}
export function signArrayRef() {
  return host.crypto.hmacSha256(["hmac_secret"], "test");
}
export function signObjRef() {
  return host.crypto.hmacSha256({ toString() { return "hmac_secret"; } }, "test");
}
export function signOneArg() {
  return host.crypto.hmacSha256("hmac_secret");
}
export function signThreeArgs() {
  return host.crypto.hmacSha256("hmac_secret", "test", "extra");
}
`
	sb := buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
		o.SecretProvider = MapSecretProvider{"hmac_secret": hmacSecret}
	})

	// Valid string payload.
	gotStr, err := sb.Call(context.Background(), "signString", "hmac_secret", "hello-world")
	if err != nil {
		t.Fatalf("signString valid failed: %v", err)
	}
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac.Write([]byte("hello-world"))
	wantStr := hex.EncodeToString(mac.Sum(nil))
	if gotStr != wantStr {
		t.Fatalf("signString = %v, want %s", gotStr, wantStr)
	}

	// Valid Uint8Array payload (including empty, subarray with byteOffset > 0, and explicit byteOffset view).
	gotU8, err := sb.Call(context.Background(), "signBytes", "hmac_secret", []int{1, 2, 3})
	if err != nil {
		t.Fatalf("signBytes valid failed: %v", err)
	}
	mac2 := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac2.Write([]byte{1, 2, 3})
	wantU8 := hex.EncodeToString(mac2.Sum(nil))
	if gotU8 != wantU8 {
		t.Fatalf("signBytes = %v, want %s", gotU8, wantU8)
	}

	gotSub, err := sb.Call(context.Background(), "signSubarray", "hmac_secret", []int{10, 20, 30, 40, 50, 60}, 2, 5)
	if err != nil {
		t.Fatalf("signSubarray valid failed: %v", err)
	}
	macSub := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = macSub.Write([]byte{30, 40, 50})
	wantSub := hex.EncodeToString(macSub.Sum(nil))
	if gotSub != wantSub {
		t.Fatalf("signSubarray = %v, want %s", gotSub, wantSub)
	}

	gotOff, err := sb.Call(context.Background(), "signOffsetView", "hmac_secret", []int{10, 20, 30, 40, 50, 60}, 1, 3)
	if err != nil {
		t.Fatalf("signOffsetView valid failed: %v", err)
	}
	macOff := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = macOff.Write([]byte{20, 30, 40})
	wantOff := hex.EncodeToString(macOff.Sum(nil))
	if gotOff != wantOff {
		t.Fatalf("signOffsetView = %v, want %s", gotOff, wantOff)
	}

	gotEmpty, err := sb.Call(context.Background(), "signEmptyUint8Array", "hmac_secret")
	if err != nil {
		t.Fatalf("signEmptyUint8Array valid failed: %v", err)
	}
	macEmpty := hmac.New(sha256.New, []byte(hmacSecret))
	wantEmpty := hex.EncodeToString(macEmpty.Sum(nil))
	if gotEmpty != wantEmpty {
		t.Fatalf("signEmptyUint8Array = %v, want %s", gotEmpty, wantEmpty)
	}

	// Non-Uint8Array binary types (ArrayBuffer, DataView, Uint16Array, Int8Array, Uint8ClampedArray,
	// and prototype/globalThis spoofed Uint8ClampedArray) MUST all be rejected with invalid_argument.
	for _, fn := range []string{
		"signArrayBuffer",
		"signDataView",
		"signUint16Array",
		"signInt8Array",
		"signUint8ClampedArray",
		"signSpoofedClampedArray",
	} {
		if _, err := sb.Call(context.Background(), fn); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("%s expected invalid_argument, got %v", fn, err)
		}
	}

	// Strict rejection of coerced/invalid secret_ref, wrong arg counts, and invalid payload types.
	if _, err := sb.Call(context.Background(), "signArrayRef"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("signArrayRef expected invalid_argument, got %v", err)
	}
	if _, err := sb.Call(context.Background(), "signObjRef"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("signObjRef expected invalid_argument, got %v", err)
	}
	if _, err := sb.Call(context.Background(), "signOneArg"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("signOneArg expected invalid_argument, got %v", err)
	}
	if _, err := sb.Call(context.Background(), "signThreeArgs"); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
		t.Fatalf("signThreeArgs expected invalid_argument, got %v", err)
	}
	for _, tc := range []struct {
		name string
		ref  any
		body any
	}{
		{"num_ref", 123, "test"},
		{"null_ref", nil, "test"},
		{"empty_ref", "", "test"},
		{"space_ref", "   ", "test"},
		{"num_payload", "hmac_secret", 456},
		{"null_payload", "hmac_secret", nil},
		{"array_payload", "hmac_secret", []string{"a"}},
	} {
		if _, err := sb.Call(context.Background(), "signString", tc.ref, tc.body); !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
			t.Fatalf("%s expected invalid_argument, got %v", tc.name, err)
		}
	}
}

func TestManifestOptionalSecretsValidation(t *testing.T) {
	validJSON := []byte(`{
		"schema_version": 1,
		"id": "postperch.opt-sec-valid",
		"name": "OptSec",
		"version": "1.0.0",
		"role": "target",
		"entry_lang": "ts",
		"permissions": {
			"network": {},
			"secrets": ["hmac_secret", "auth_secret"],
			"optional_secrets": ["hmac_secret", "hmac_secret"],
			"crypto_hmac_secrets": ["hmac_secret"]
		}
	}`)
	m, err := ParseManifestJSON(validJSON)
	if err != nil {
		t.Fatalf("ParseManifestJSON valid optional_secrets failed: %v", err)
	}
	if !slices.Equal(m.Permissions.OptionalSecrets, []string{"hmac_secret"}) {
		t.Fatalf("expected deduplicated optional_secrets [hmac_secret], got %v", m.Permissions.OptionalSecrets)
	}

	// Undeclared entry in optional_secrets must fail.
	undeclaredJSON := []byte(`{
		"schema_version": 1,
		"id": "postperch.opt-sec-bad",
		"name": "OptSec",
		"version": "1.0.0",
		"role": "target",
		"entry_lang": "ts",
		"permissions": {
			"network": {},
			"secrets": ["hmac_secret"],
			"optional_secrets": ["unknown_secret"]
		}
	}`)
	if _, err := ParseManifestJSON(undeclaredJSON); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("expected ErrManifestInvalid for undeclared optional_secrets, got %v", err)
	}

	// Empty or whitespace entry in optional_secrets must fail.
	for _, rawVal := range []string{`""`, `"   "`} {
		emptyJSON := []byte(fmt.Sprintf(`{
			"schema_version": 1,
			"id": "postperch.opt-sec-empty",
			"name": "OptSec",
			"version": "1.0.0",
			"role": "target",
			"entry_lang": "ts",
			"permissions": {
				"network": {},
				"secrets": ["hmac_secret"],
				"optional_secrets": [%s]
			}
		}`, rawVal))
		if _, err := ParseManifestJSON(emptyJSON); !errors.Is(err, ErrManifestInvalid) {
			t.Fatalf("expected ErrManifestInvalid for empty optional_secrets %s, got %v", rawVal, err)
		}
	}

	// Direct Manifest.Validate() rejects duplicate entries and empty entries.
	dupM := *m
	dupM.Permissions.OptionalSecrets = []string{"hmac_secret", "hmac_secret"}
	if err := dupM.Validate(); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("expected ErrManifestInvalid for duplicate optional_secrets in Validate(), got %v", err)
	}
}
