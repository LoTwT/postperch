package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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
