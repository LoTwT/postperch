package plugins

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

type auditFuncCommitter func(ctx context.Context, req BatchCommitRequest) (BatchCommitResult, error)

func (f auditFuncCommitter) CommitBatch(ctx context.Context, req BatchCommitRequest) (BatchCommitResult, error) {
	return f(ctx, req)
}

func mustNewApprovedSandbox(t *testing.T, opts SandboxOptions) *Sandbox {
	t.Helper()
	if opts.Approval == nil {
		approval, err := NewApprovalRecord(opts.Manifest, opts.Source, opts.Config, time.Now().UTC())
		if err != nil {
			t.Fatalf("NewApprovalRecord: %v", err)
		}
		opts.Approval = approval
	}
	sb, err := NewSandbox(opts)
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	t.Cleanup(sb.Close)
	return sb
}

func TestP01DetachedAndOutOfBoundsTypedArrayRejected(t *testing.T) {
	secret := "hmac-detached-guard-secret"
	m := &Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            "p01.buffer.guard",
		Name:          "P01 Buffer Guard",
		Version:       "1.0.0",
		Role:          RoleTarget,
		Entry:         "p01.js",
		EntryLang:     EntryLangJS,
		Permissions: ManifestPermissions{
			Secrets:           []string{"hmac_key"},
			CryptoHMACSecrets: []string{"hmac_key"},
		},
	}
	src := []byte(`
export function emptyUint8Hmac() {
	return host.crypto.hmacSha256("hmac_key", new Uint8Array(0));
}
export function detachedUint8Hmac() {
	const ab = new ArrayBuffer(8);
	const u8 = new Uint8Array(ab);
	ab.transfer();
	// Tamper with own/prototype properties on the view to verify host uses captured intrinsics.
	Object.defineProperty(u8, "buffer", { get() { return new ArrayBuffer(8); }, configurable: true });
	Object.setPrototypeOf(u8, { get buffer() { return new ArrayBuffer(8); }, at() { return 0; } });
	return host.crypto.hmacSha256("hmac_key", u8);
}
export function resizedOOBUint8Hmac() {
	const rab = new ArrayBuffer(16, { maxByteLength: 32 });
	const view = new Uint8Array(rab, 8, 4);
	rab.resize(4);
	return host.crypto.hmacSha256("hmac_key", view);
}
export function detachedArrayBufferSha256() {
	const ab = new ArrayBuffer(4);
	ab.transfer();
	return host.crypto.sha256(ab);
}
export function detachedUint8TextDecode() {
	const ab = new ArrayBuffer(4);
	const u8 = new Uint8Array(ab);
	ab.transfer();
	return host.text.decode(u8, "utf-8");
}
export function detachedDataViewSha256() {
	const ab = new ArrayBuffer(8);
	const dv = new DataView(ab, 0, 4);
	ab.transfer();
	return host.crypto.sha256(dv);
}
export function resizedOOBDataViewSha256() {
	const rab = new ArrayBuffer(16, { maxByteLength: 32 });
	const dv = new DataView(rab, 8, 4);
	rab.resize(4);
	return host.crypto.sha256(dv);
}
export function validEmptySha256() {
	return host.crypto.sha256(new Uint8Array(0));
}
`)
	sb := mustNewApprovedSandbox(t, SandboxOptions{
		InstanceID:     "inst-p01",
		Manifest:       m,
		Source:         src,
		SecretProvider: MapSecretProvider{"hmac_key": secret},
	})

	// Valid empty Uint8Array(0) must still succeed and match Go HMAC-SHA256.
	emptyMac := hmac.New(sha256.New, []byte(secret))
	wantEmptyHMAC := hex.EncodeToString(emptyMac.Sum(nil))
	gotEmpty, err := sb.Call(context.Background(), "emptyUint8Hmac")
	if err != nil {
		t.Fatalf("emptyUint8Hmac unexpected err: %v", err)
	}
	if gotEmpty != wantEmptyHMAC {
		t.Fatalf("emptyUint8Hmac = %v, want %s", gotEmpty, wantEmptyHMAC)
	}

	emptySum := sha256.Sum256(nil)
	gotEmptySha, err := sb.Call(context.Background(), "validEmptySha256")
	if err != nil || gotEmptySha != hex.EncodeToString(emptySum[:]) {
		t.Fatalf("validEmptySha256 = (%v, %v), want %s", gotEmptySha, err, hex.EncodeToString(emptySum[:]))
	}

	// All detached and shrunk out-of-bounds views must be rejected.
	for _, hook := range []string{
		"detachedUint8Hmac",
		"resizedOOBUint8Hmac",
		"detachedArrayBufferSha256",
		"detachedUint8TextDecode",
		"detachedDataViewSha256",
		"resizedOOBDataViewSha256",
	} {
		t.Run(hook, func(t *testing.T) {
			res, err := sb.Call(context.Background(), hook)
			if err == nil {
				t.Fatalf("%s expected error, got nil (res=%v)", hook, res)
			}
			if !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
				t.Fatalf("%s expected domain InvalidArgument, got %v", hook, err)
			}
		})
	}
}

func TestP02RedactorRedactValueMapSymbolAndComplexContainers(t *testing.T) {
	secret := "ghp_secretTokenLeakViaMap987654321"
	r := NewRedactor(secret)

	type opaqueStruct struct{ Token string }

	// Direct RedactValue checks across Map pairs, []map[string]any, map[string][]string, Symbol, opaque struct.
	sym := engine.NewSymbol(moejs.String(secret).AsString())
	complexVal := map[string]any{
		"mapPairs": [][2]any{
			{"k-" + secret, "v-" + secret},
			{sym, []string{"item-" + secret}},
		},
		"sliceMaps": []map[string]any{
			{"inner": "nested-" + secret},
		},
		"headerMap": map[string][]string{
			"X-" + secret: {"val-" + secret},
		},
		"sym":    sym,
		"opaque": opaqueStruct{Token: secret},
	}
	redacted := r.RedactValue(complexVal)
	rendered := fmt.Sprintf("%#v", redacted)
	if strings.Contains(rendered, secret) {
		t.Fatalf("RedactValue leaked secret in %s", rendered)
	}
	if !strings.Contains(rendered, RedactedPlaceholder) {
		t.Fatalf("RedactValue expected %s in %s", RedactedPlaceholder, rendered)
	}

	// End-to-end Sandbox.Call returning JS Map + Symbol and host.commitBatch with JS Map + Symbol metadata.
	var committed []BatchCommitRequest
	committer := auditFuncCommitter(func(_ context.Context, req BatchCommitRequest) (BatchCommitResult, error) {
		committed = append(committed, req)
		return BatchCommitResult{Committed: len(req.Messages), Revision: 1}, nil
	})
	m := &Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            "p02.map.redaction",
		Name:          "P02 Map Redaction",
		Version:       "1.0.0",
		Role:          RoleSource,
		Entry:         "p02.js",
		EntryLang:     EntryLangJS,
		Permissions: ManifestPermissions{
			Secrets: []string{"api_token"},
		},
	}
	src := []byte(`
export function leakViaMap(tok) {
	const m = new Map();
	m.set("leaked", tok);
	m.set(Symbol(tok), tok);
	return m;
}
export function leakViaCommitBatch(tok) {
	const meta = new Map([["secret_key", tok], [Symbol(tok), "val-" + tok]]);
	host.commitBatch([{
		entity_key: "e1",
		title: "ok",
		metadata: { nested_map: meta, sym: Symbol(tok), fn: function secretFn() {} }
	}], { cursor: "c1" });
	return { ok: true };
}
`)
	sb := mustNewApprovedSandbox(t, SandboxOptions{
		InstanceID:     "inst-p02",
		Manifest:       m,
		Source:         src,
		SecretProvider: MapSecretProvider{"api_token": secret},
		BatchCommitter: committer,
	})

	val, err := sb.Call(context.Background(), "leakViaMap", secret)
	if err != nil {
		t.Fatalf("leakViaMap err: %v", err)
	}
	if s := fmt.Sprintf("%#v", val); strings.Contains(s, secret) || !strings.Contains(s, RedactedPlaceholder) {
		t.Fatalf("leakViaMap leaked or missed redaction: %s", s)
	}

	if _, err := sb.Call(context.Background(), "leakViaCommitBatch", secret); err != nil {
		t.Fatalf("leakViaCommitBatch err: %v", err)
	}
	if len(committed) != 1 {
		t.Fatalf("expected 1 committed batch, got %d", len(committed))
	}
	if s := fmt.Sprintf("%#v", committed[0]); strings.Contains(s, secret) {
		t.Fatalf("commitBatch leaked secret through Map/Symbol metadata: %s", s)
	}
}

func TestP03RedactorPercent25SecretBacktracking(t *testing.T) {
	cases := []struct {
		name   string
		secret string
		input  string
		want   string
	}{
		{
			name:   "literal_percent25_in_secret",
			secret: "tok%25xyz",
			input:  "prefix tok%25xyz suffix",
			want:   "prefix [REDACTED] suffix",
		},
		{
			name:   "single_encoded_percent25_in_secret",
			secret: "tok%25xyz",
			input:  "prefix tok%2525xyz suffix",
			want:   "prefix [REDACTED] suffix",
		},
		{
			name:   "double_encoded_percent25_in_secret",
			secret: "tok%25xyz",
			input:  "prefix tok%252525xyz suffix",
			want:   "prefix [REDACTED] suffix",
		},
		{
			name:   "trailing_percent25_literal",
			secret: "abc%25",
			input:  "x=abc%25&y=1",
			want:   "x=[REDACTED]&y=1",
		},
		{
			name:   "trailing_percent25_single_encoded",
			secret: "abc%25",
			input:  "x=abc%2525&y=1",
			want:   "x=[REDACTED]&y=1",
		},
		{
			name:   "trailing_percent25_double_encoded",
			secret: "abc%25",
			input:  "x=abc%252525&y=1",
			want:   "x=[REDACTED]&y=1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRedactor(tc.secret)
			got := r.RedactString(tc.input)
			if got != tc.want {
				t.Fatalf("RedactString(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if strings.Contains(got, tc.secret) {
				t.Fatalf("secret leaked in %q", got)
			}
		})
	}

	// Adversarial repeated '%' must complete rapidly without exponential blowup.
	advSecret := strings.Repeat("%", 30)
	advInput := strings.Repeat("%25", 30) + "X"
	r := NewRedactor(advSecret)
	start := time.Now()
	got := r.RedactString(advInput)
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("adversarial backtracking took too long: %v", elapsed)
	}
	if got != RedactedPlaceholder+"X" {
		t.Fatalf("adversarial redaction = %q, want %q", got, RedactedPlaceholder+"X")
	}
}

func TestP11FinalizeRejectedPromiseNoDupNoGetterNoCrossCallDiag(t *testing.T) {
	m := &Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            "p11.reject.guard",
		Name:          "P11 Reject Guard",
		Version:       "1.0.0",
		Role:          RoleSource,
		Entry:         "p11.js",
		EntryLang:     EntryLangJS,
		Permissions: ManifestPermissions{
			Network: NetworkPermissions{
				Hosts: []string{"allowed.example"},
			},
		},
	}
	src := []byte(`
export async function rejectSimple() {
	throw new Error("GitHub API 触发限流（HTTP 403）");
}
export async function rejectWithAdversarialGetters() {
	const evil = {
		get cause() {
			host.log("error", "GETTER_RAN_AFTER_LOOP");
			return { message: "boom" };
		},
		toString() {
			host.log("error", "TOSTRING_RAN_AFTER_LOOP");
			return "evil-string";
		}
	};
	return Promise.reject(evil);
}
export async function triggerDeniedFetch() {
	await fetch("https://denied.example/test");
}
export async function rejectWithStaleCause(staleDiagText) {
	const err = new Error("unrelated business error");
	err.cause = { message: staleDiagText };
	throw err;
}
`)
	sb := mustNewApprovedSandbox(t, SandboxOptions{
		InstanceID: "inst-p11",
		Manifest:   m,
		Source:     src,
	})

	// 1. No duplicated error message.
	_, err := sb.Call(context.Background(), "rejectSimple")
	if err == nil {
		t.Fatalf("expected error from rejectSimple")
	}
	if strings.Count(err.Error(), "GitHub API 触发限流（HTTP 403）") != 1 {
		t.Fatalf("expected single occurrence of error message, got %q", err.Error())
	}

	// 2. Adversarial cause getter and toString must NOT execute after loop.Run.
	_, err = sb.Call(context.Background(), "rejectWithAdversarialGetters")
	if err == nil {
		t.Fatalf("expected error from rejectWithAdversarialGetters")
	}
	for _, entry := range sb.Logs().Snapshot() {
		if strings.Contains(entry.Message, "RAN_AFTER_LOOP") {
			t.Fatalf("untrusted JS executed after loop.Run: %+v", entry)
		}
	}

	// 3. Same-call fetch denial still maps to ErrDomainDenied.
	_, err = sb.Call(context.Background(), "triggerDeniedFetch")
	if !errors.Is(err, ErrDomainDenied) {
		t.Fatalf("triggerDeniedFetch expected ErrDomainDenied, got %v", err)
	}
	diags := sb.NetworkGuard().Diagnostics().Snapshot()
	if len(diags) == 0 || diags[len(diags)-1].Err == nil {
		t.Fatalf("expected recorded network diagnostic")
	}
	staleDiagMsg := diags[len(diags)-1].Err.Error()

	// 4. Subsequent Call rejecting with a cause quoting previous call's diagnostic must NOT inherit ErrDomainDenied.
	_, err = sb.Call(context.Background(), "rejectWithStaleCause", staleDiagMsg)
	if err == nil {
		t.Fatalf("expected error from rejectWithStaleCause")
	}
	if errors.Is(err, ErrDomainDenied) {
		t.Fatalf("stale diagnostic from previous Call bled into next Call: %v", err)
	}
}

func TestP14FatalEngineErrorsBypassTryCatchAndDecodeErrorClassification(t *testing.T) {
	committer := auditFuncCommitter(func(_ context.Context, req BatchCommitRequest) (BatchCommitResult, error) {
		return BatchCommitResult{Committed: len(req.Messages), Revision: 1}, nil
	})
	m := &Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            "p14.fatal.guard",
		Name:          "P14 Fatal Guard",
		Version:       "1.0.0",
		Role:          RoleSource,
		Entry:         "p14.js",
		EntryLang:     EntryLangJS,
		Permissions: ManifestPermissions{
			Network: NetworkPermissions{Hosts: []string{"example.com"}},
		},
	}
	src := []byte(`
export function trySwallowOOMInCommitBatch() {
	const arr = [];
	const badMsg = {
		get title() {
			for (let i = 0; i < 200; i++) {
				arr.push("x".repeat(64 * 1024));
			}
			return "never";
		}
	};
	try {
		host.commitBatch([badMsg], null);
		return "no-error";
	} catch (e) {
		return "swallowed:" + String(e);
	}
}
export function trySwallowTimeoutInSha256() {
	const spin = {
		toString() {
			while (true) {}
		}
	};
	try {
		host.crypto.sha256(spin);
		return "no-error";
	} catch (e) {
		return "swallowed:" + String(e);
	}
}
export function revokedProxyDecodeNotTooLarge() {
	const { proxy, revoke } = Proxy.revocable({}, {});
	revoke();
	host.commitBatch([proxy], null);
}
`)
	sb := mustNewApprovedSandbox(t, SandboxOptions{
		InstanceID:       "inst-p14",
		Manifest:         m,
		Source:           src,
		BatchCommitter:   committer,
		MemoryLimitBytes: 2 * 1024 * 1024,
		RunTimeout:       120 * time.Millisecond,
	})

	// 1. OOM inside commitBatch getter must NOT be catchable by JS try/catch.
	res, err := sb.Call(context.Background(), "trySwallowOOMInCommitBatch")
	if !errors.Is(err, moejs.ErrMemoryLimit) {
		t.Fatalf("trySwallowOOMInCommitBatch expected moejs.ErrMemoryLimit, got res=%v err=%v", res, err)
	}

	// 2. Timeout inside sha256 toString() must NOT be catchable by JS try/catch.
	res, err = sb.Call(context.Background(), "trySwallowTimeoutInSha256")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("trySwallowTimeoutInSha256 expected context.DeadlineExceeded, got res=%v err=%v", res, err)
	}

	// 3. Non-size decode error (revoked Proxy) must NOT be misclassified as ErrInputTooLarge.
	_, err = sb.Call(context.Background(), "revokedProxyDecodeNotTooLarge")
	if err == nil {
		t.Fatalf("revokedProxyDecodeNotTooLarge expected error")
	}
	if errors.Is(err, ErrInputTooLarge) {
		t.Fatalf("revokedProxyDecodeNotTooLarge must not wrap ErrInputTooLarge, got %v", err)
	}
}

func TestP15IsRestrictedIPZonedIPv6AndIANAReservedPrefixes(t *testing.T) {
	restricted := []string{
		"64:ff9b::169.254.169.254%en0",
		"2001:db8::1%en0",
		"2606:4700:4700::1111%en0",                // public IPv6 with zone still rejected
		"2002:7f00:0001::1",                       // 6to4 embedding 127.0.0.1
		"2001:0000:4136:e378:8000:63bf:3fff:fdd2", // Teredo
		"fec0::1",     // deprecated site-local
		"2001:10::1",  // 2001::/23 IETF protocol assignments
		"192.88.99.1", // 192.88.99.0/24 6to4 relay anycast
	}
	for _, raw := range restricted {
		addr := netip.MustParseAddr(raw)
		if !isRestrictedIP(addr) {
			t.Fatalf("isRestrictedIP(%q) = false, want true", raw)
		}
	}
	if isRestrictedIP(netip.MustParseAddr("8.8.8.8")) {
		t.Fatalf("isRestrictedIP(8.8.8.8) = true, want false")
	}
	if isRestrictedIP(netip.MustParseAddr("2606:4700:4700::1111")) {
		t.Fatalf("isRestrictedIP(2606:4700:4700::1111) = true, want false")
	}

	// Verify NetworkGuard dialer also blocks zoned DNS results and 6to4 addresses.
	for _, tc := range []struct {
		name string
		ip   net.IPAddr
	}{
		{"zoned_public_ipv6", net.IPAddr{IP: net.ParseIP("2606:4700:4700::1111"), Zone: "en0"}},
		{"6to4_loopback", net.IPAddr{IP: net.ParseIP("2002:7f00:1::1")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ng, err := NewNetworkGuard(NetworkPolicy{
				AllowedHosts: []string{"evil.example"},
				Resolver: staticResolver{
					"evil.example": {tc.ip},
				},
			})
			if err != nil {
				t.Fatalf("NewNetworkGuard: %v", err)
			}
			req, _ := http.NewRequest(http.MethodGet, "https://evil.example/test", nil)
			_, err = ng.Client().Do(req)
			if !errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("expected ErrSSRFBlocked for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestP16CheckPublicRepoPreSendBlocksUnapprovedRepoMetadata(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":99,"private":false,"full_name":"unapproved/secret"}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	ng, err := NewNetworkGuard(NetworkPolicy{
		InstanceID:           "inst-p16",
		AllowedHosts:         []string{u.Hostname()},
		AllowLoopbackConfig:  true,
		AllowedLoopbackAddrs: []string{net.JoinHostPort(u.Hostname(), u.Port())},
		DeclaredSecrets:      []string{"pat"},
		SecretProvider:       MapSecretProvider{"pat": "tok_p16"},
		AuthBindings: []AuthBinding{{
			SecretRef:          "pat",
			Scheme:             u.Scheme,
			Host:               u.Hostname(),
			Port:               u.Port(),
			Methods:            []string{http.MethodGet},
			ExactPaths:         []string{"/repos/approved/repo"},
			PathPrefixes:       []string{"/repos/approved/repo/issues"},
			HeaderName:         "Authorization",
			HeaderTemplate:     "Bearer {{secret}}",
			RequirePublicOnly:  true,
			DisallowQueryExact: true,
		}},
	})
	if err != nil {
		t.Fatalf("NewNetworkGuard: %v", err)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/repos/unapproved/secret", nil)
	_, err = ng.Client().Do(req)
	if !errors.Is(err, ErrRepoNotVerifiedPublic) {
		t.Fatalf("expected ErrRepoNotVerifiedPublic for unapproved metadata endpoint, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("unapproved metadata endpoint reached upstream (%d hits)", hits.Load())
	}
}

func TestP17SubdomainLocalhostLoopbackSymmetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-app-localhost"))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	port := u.Port()
	targetURL := fmt.Sprintf("http://app.localhost:%s/hook", port)

	m := &Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            "p17.localhost.symmetry",
		Name:          "P17 Localhost Symmetry",
		Version:       "1.0.0",
		Role:          RoleTarget,
		Entry:         "p17.js",
		EntryLang:     EntryLangJS,
		Permissions: ManifestPermissions{
			Network: NetworkPermissions{
				DeriveHostsFromConfig: []string{"endpoint"},
				AllowLoopbackConfig:   true,
			},
		},
	}
	src := []byte(`
export function hit(u) {
	const r = host.http.request({ url: u });
	return r.body;
}
`)
	sb := mustNewApprovedSandbox(t, SandboxOptions{
		InstanceID: "inst-p17",
		Manifest:   m,
		Source:     src,
		Config:     map[string]any{"endpoint": targetURL},
		Resolver: staticResolver{
			"app.localhost":   {{IP: net.ParseIP("127.0.0.1")}},
			"other.localhost": {{IP: net.ParseIP("127.0.0.1")}},
		},
	})

	got, err := sb.Call(context.Background(), "hit", targetURL)
	if err != nil {
		t.Fatalf("hit(%s) failed: %v", targetURL, err)
	}
	if got != "ok-app-localhost" || hits.Load() != 1 {
		t.Fatalf("hit = %v (hits=%d), want ok-app-localhost (hits=1)", got, hits.Load())
	}

	// Unapproved sibling subdomain must be denied.
	_, err = sb.Call(context.Background(), "hit", fmt.Sprintf("http://other.localhost:%s/hook", port))
	if !errors.Is(err, ErrDomainDenied) {
		t.Fatalf("other.localhost expected ErrDomainDenied, got %v", err)
	}

	// Unapproved port on app.localhost must be blocked by SSRF policy.
	_, err = sb.Call(context.Background(), "hit", "http://app.localhost:65530/hook")
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("app.localhost wrong port expected ErrSSRFBlocked, got %v", err)
	}

	// Non-loopback IP resolution for app.localhost must still be blocked.
	sbPriv := mustNewApprovedSandbox(t, SandboxOptions{
		InstanceID: "inst-p17-priv",
		Manifest:   m,
		Source:     src,
		Config:     map[string]any{"endpoint": targetURL},
		Resolver: staticResolver{
			"app.localhost": {{IP: net.ParseIP("10.0.0.1")}},
		},
	})
	_, err = sbPriv.Call(context.Background(), "hit", targetURL)
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("app.localhost->10.0.0.1 expected ErrSSRFBlocked, got %v", err)
	}
}

func TestP21HostStringReturnChargesMemoryLimit(t *testing.T) {
	largePayload := strings.Repeat("A", 512*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(largePayload))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	kv := NewMemoryKVStore()
	if err := kv.Set(context.Background(), "inst-p21", "big", largePayload); err != nil {
		t.Fatalf("kv.Set: %v", err)
	}

	m := &Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            "p21.charge.memory",
		Name:          "P21 Charge Memory",
		Version:       "1.0.0",
		Role:          RoleSource,
		Entry:         "p21.js",
		EntryLang:     EntryLangJS,
		Permissions: ManifestPermissions{
			Network: NetworkPermissions{
				DeriveHostsFromConfig: []string{"url"},
				AllowLoopbackConfig:   true,
			},
		},
	}
	src := []byte(`
export function readHTTPText(target) {
	const arr = [];
	for (let i = 0; i < 12; i++) {
		arr.push(host.http.request({ url: target, asBytes: false }).body);
	}
	return arr.length;
}
export function readKV() {
	const arr = [];
	for (let i = 0; i < 12; i++) {
		arr.push(host.kv.get("big"));
	}
	return arr.length;
}
export function decodeText() {
	const raw = new Uint8Array(256 * 1024);
	raw.fill(65);
	const arr = [];
	for (let i = 0; i < 20; i++) {
		arr.push(host.text.decode(raw, "utf-8"));
	}
	return arr.length;
}
`)
	sb := mustNewApprovedSandbox(t, SandboxOptions{
		InstanceID:       "inst-p21",
		Manifest:         m,
		Source:           src,
		Config:           map[string]any{"url": srv.URL},
		KVStore:          kv,
		MemoryLimitBytes: 2 * 1024 * 1024,
		MaxResponseBytes: 1024 * 1024,
		MaxDecodeBytes:   1024 * 1024,
	})

	if _, err := sb.Call(context.Background(), "readHTTPText", fmt.Sprintf("http://%s:%s/", u.Hostname(), u.Port())); !errors.Is(err, moejs.ErrMemoryLimit) {
		t.Fatalf("readHTTPText expected moejs.ErrMemoryLimit, got %v", err)
	}
	if _, err := sb.Call(context.Background(), "readKV"); !errors.Is(err, moejs.ErrMemoryLimit) {
		t.Fatalf("readKV expected moejs.ErrMemoryLimit, got %v", err)
	}
	if _, err := sb.Call(context.Background(), "decodeText"); !errors.Is(err, moejs.ErrMemoryLimit) {
		t.Fatalf("decodeText expected moejs.ErrMemoryLimit, got %v", err)
	}
}

func TestP22ProxyFromEnvUsesEnvLookupAndValidatesScheme(t *testing.T) {
	env := map[string]string{
		"HTTPS_PROXY": "http://127.0.0.1:7890",
		"NO_PROXY":    "internal.example",
	}
	isDarwin := false
	det := NewSystemProxyDetector(SystemProxyDetectorOptions{
		IsDarwin:  &isDarwin,
		EnvLookup: func(k string) string { return env[k] },
	})

	reqExt, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/a/b", nil)
	got, err := det.ProxyForRequest(reqExt)
	if err != nil || got == nil || got.String() != "http://127.0.0.1:7890" {
		t.Fatalf("ProxyForRequest(external) = (%v, %v), want http://127.0.0.1:7890", got, err)
	}

	// NO_PROXY bypasses proxy.
	reqBypass, _ := http.NewRequest(http.MethodGet, "https://internal.example/feed", nil)
	got, err = det.ProxyForRequest(reqBypass)
	if err != nil || got != nil {
		t.Fatalf("ProxyForRequest(NO_PROXY) = (%v, %v), want (nil, nil)", got, err)
	}

	// Changing env dynamically takes effect (not frozen by http.ProxyFromEnvironment sync.Once).
	env["HTTPS_PROXY"] = "socks5://127.0.0.1:1080"
	got, err = det.ProxyForRequest(reqExt)
	if err != nil || got == nil || got.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("ProxyForRequest(updated) = (%v, %v), want socks5://127.0.0.1:1080", got, err)
	}

	// Unsupported scheme in HTTPS_PROXY is rejected via parseResolvedProxyURL.
	env["HTTPS_PROXY"] = "ftp://proxy.example:21"
	got, err = det.ProxyForRequest(reqExt)
	if err == nil || got != nil {
		t.Fatalf("ProxyForRequest(ftp) = (%v, %v), want error", got, err)
	}
}

func TestP23ScrubURLUserinfoPasswordWithAtSign(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   "dial proxy http://user:p@ss@127.0.0.1:7890/path failed",
			want: "dial proxy http://[REDACTED]@127.0.0.1:7890/path failed",
		},
		{
			in:   "https://u:a@b@c@example.com:8443/hook?email=x@y.com",
			want: "https://[REDACTED]@example.com:8443/hook?email=x@y.com",
		},
		{
			in:   "socks5h://alice:p@ssword@proxy.local:1080",
			want: "socks5h://[REDACTED]@proxy.local:1080",
		},
		{
			in:   "https://example.com/@alice/feed",
			want: "https://example.com/@alice/feed",
		},
	}
	for _, tc := range cases {
		if got := ScrubURLUserinfo(tc.in); got != tc.want {
			t.Fatalf("ScrubURLUserinfo(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestP24PreSendErrorsMapMayHaveSentFalse(t *testing.T) {
	for _, err := range []error{
		ErrRunExpired,
		ErrSecretNotAuthorized,
		ErrRedactionUnavailable,
		fmt.Errorf("%w: missing key", ErrSecretNotAuthorized),
	} {
		_, mayHaveSent := ClassifyNetworkError(err)
		if mayHaveSent {
			t.Fatalf("ClassifyNetworkError(%v) mayHaveSent = true, want false", err)
		}
	}

	// Pre-send injectCredentials failure must record MayHaveSent == false.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	ng, err := NewNetworkGuard(NetworkPolicy{
		InstanceID:           "inst-p24",
		AllowedHosts:         []string{u.Hostname()},
		AllowLoopbackConfig:  true,
		AllowedLoopbackAddrs: []string{net.JoinHostPort(u.Hostname(), u.Port())},
		DeclaredSecrets:      []string{"req_key"},
		SecretProvider:       MapSecretProvider{},
		AuthBindings: []AuthBinding{{
			SecretRef:      "req_key",
			Scheme:         u.Scheme,
			Host:           u.Hostname(),
			Port:           u.Port(),
			Methods:        []string{http.MethodPost},
			ExactPaths:     []string{"/hook"},
			HeaderName:     "Authorization",
			HeaderTemplate: "Bearer {{secret}}",
			Optional:       false,
		}},
	})
	if err != nil {
		t.Fatalf("NewNetworkGuard: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/hook", nil)
	_, err = ng.Client().Do(req)
	if !errors.Is(err, ErrSecretNotAuthorized) {
		t.Fatalf("expected ErrSecretNotAuthorized, got %v", err)
	}
	_, mayHaveSent := ClassifyNetworkError(err)
	if mayHaveSent {
		t.Fatalf("pre-send ErrSecretNotAuthorized must have mayHaveSent=false, got true (err=%v)", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits, got %d", hits.Load())
	}
}

func TestP25SandboxTighteningSuite(t *testing.T) {
	t.Run("a_optional_auth_binding_without_secret_allows_public_redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				http.Redirect(w, r, "/final", http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("redirect-ok"))
		}))
		defer srv.Close()
		u, _ := url.Parse(srv.URL)

		makeGuard := func(sec MapSecretProvider) *NetworkGuard {
			ng, err := NewNetworkGuard(NetworkPolicy{
				InstanceID:           "inst-p25a",
				AllowedHosts:         []string{u.Hostname()},
				AllowPublicRedirects: true,
				MaxRedirects:         3,
				AllowLoopbackConfig:  true,
				AllowedLoopbackAddrs: []string{net.JoinHostPort(u.Hostname(), u.Port())},
				DeclaredSecrets:      []string{"opt_pat"},
				SecretProvider:       sec,
				AuthBindings: []AuthBinding{{
					SecretRef:      "opt_pat",
					Scheme:         u.Scheme,
					Host:           u.Hostname(),
					Port:           u.Port(),
					Methods:        []string{http.MethodGet},
					PathPrefixes:   []string{"/"},
					HeaderName:     "Authorization",
					HeaderTemplate: "Bearer {{secret}}",
					Optional:       true,
				}},
			})
			if err != nil {
				t.Fatalf("NewNetworkGuard: %v", err)
			}
			return ng
		}

		// Without secret configured -> redirect succeeds!
		ngNoSec := makeGuard(MapSecretProvider{})
		req1, _ := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
		resp, err := ngNoSec.Client().Do(req1)
		if err != nil {
			t.Fatalf("optional auth without secret should allow public redirect, got %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		// With secret configured -> redirect is blocked!
		ngWithSec := makeGuard(MapSecretProvider{"opt_pat": "real_pat_123"})
		req2, _ := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
		_, err = ngWithSec.Client().Do(req2)
		if !errors.Is(err, ErrRedirectBlocked) {
			t.Fatalf("optional auth WITH secret must block redirect, got %v", err)
		}
	})

	t.Run("b_plain_http_fakeip_does_not_suggest_enabling_fakeip_setting", func(t *testing.T) {
		ng, err := NewNetworkGuard(NetworkPolicy{
			AllowedHosts:   []string{"feed.example"},
			AllowTUNFakeIP: false,
			Resolver: staticResolver{
				"feed.example": {{IP: net.ParseIP("198.18.0.5")}},
			},
		})
		if err != nil {
			t.Fatalf("NewNetworkGuard: %v", err)
		}
		req, _ := http.NewRequest(http.MethodGet, "http://feed.example/rss.xml", nil)
		_, err = ng.Client().Do(req)
		if !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked, got %v", err)
		}
		if strings.Contains(err.Error(), "开启 Fake-IP 放行") {
			t.Fatalf("plain HTTP Fake-IP error must not suggest enabling Fake-IP setting, got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "only allowlisted HTTPS domains are permitted") {
			t.Fatalf("plain HTTP Fake-IP error should explain HTTPS-only restriction, got %q", err.Error())
		}
	})

	t.Run("c_commitBatch_rejects_unknown_option_keys", func(t *testing.T) {
		committer := auditFuncCommitter(func(_ context.Context, req BatchCommitRequest) (BatchCommitResult, error) {
			return BatchCommitResult{Committed: len(req.Messages), Revision: 1}, nil
		})
		m := &Manifest{
			SchemaVersion: SupportedManifestVersion,
			ID:            "p25c.commit.opts",
			Name:          "P25c Commit Opts",
			Version:       "1.0.0",
			Role:          RoleSource,
			Entry:         "p25c.js",
			EntryLang:     EntryLangJS,
		}
		src := []byte(`
export function typoKey() {
	return host.commitBatch([], null, { expectedRevision: 1 });
}
export function arrayOpts() {
	return host.commitBatch([], null, [1]);
}
export function validOpts() {
	return host.commitBatch([], null, { expected_revision: 0 });
}
`)
		sb := mustNewApprovedSandbox(t, SandboxOptions{
			InstanceID:     "inst-p25c",
			Manifest:       m,
			Source:         src,
			BatchCommitter: committer,
		})

		for _, hook := range []string{"typoKey", "arrayOpts"} {
			if _, err := sb.Call(context.Background(), hook); err == nil {
				t.Fatalf("%s expected error for invalid options", hook)
			} else if !domain.IsErrorCode(err, domain.ErrCodeInvalidArgument) {
				t.Fatalf("%s expected InvalidArgument, got %v", hook, err)
			}
		}
		if _, err := sb.Call(context.Background(), "validOpts"); err != nil {
			t.Fatalf("validOpts unexpected err: %v", err)
		}
	})

	t.Run("d_reject_single_label_tld_wildcard", func(t *testing.T) {
		m := &Manifest{
			SchemaVersion: SupportedManifestVersion,
			ID:            "p25d.wildcard",
			Name:          "P25d Wildcard",
			Version:       "1.0.0",
			Role:          RoleSource,
			Entry:         "p25d.js",
			EntryLang:     EntryLangJS,
			Permissions: ManifestPermissions{
				Network: NetworkPermissions{Hosts: []string{"*.com"}},
			},
		}
		if err := m.Validate(); !errors.Is(err, ErrManifestInvalid) {
			t.Fatalf("manifest with *.com expected ErrManifestInvalid, got %v", err)
		}
		if _, err := NewNetworkGuard(NetworkPolicy{AllowedHosts: []string{"*.com"}}); !errors.Is(err, ErrManifestInvalid) {
			t.Fatalf("NewNetworkGuard with *.com expected ErrManifestInvalid, got %v", err)
		}
		m.Permissions.Network.Hosts = []string{"*.example.com"}
		if err := m.Validate(); err != nil {
			t.Fatalf("manifest with *.example.com should be valid, got %v", err)
		}
	})

	t.Run("e_newSandbox_scrubs_userinfo_in_derived_config_errors", func(t *testing.T) {
		m := &Manifest{
			SchemaVersion: SupportedManifestVersion,
			ID:            "p25e.scrub",
			Name:          "P25e Scrub",
			Version:       "1.0.0",
			Role:          RoleSource,
			Entry:         "p25e.js",
			EntryLang:     EntryLangJS,
			Permissions: ManifestPermissions{
				Network: NetworkPermissions{
					DeriveHostsFromConfig: []string{"feed_url"},
					AllowLoopbackConfig:   false,
				},
			},
		}
		srcBytes := []byte(`export function sync() {}`)
		approval, err := NewApprovalRecord(m, srcBytes, map[string]any{"feed_url": "https://feeds.example.com/rss.xml"}, time.Now().UTC())
		if err != nil {
			t.Fatalf("NewApprovalRecord: %v", err)
		}
		_, err = NewSandbox(SandboxOptions{
			InstanceID: "inst-p25e",
			Manifest:   m,
			Source:     srcBytes,
			Approval:   approval,
			Config:     map[string]any{"feed_url": "http://alice:s3cr@tpass@127.0.0.1:8080/feed.xml"},
		})
		if !errors.Is(err, ErrDerivedHostNotAuthorized) {
			t.Fatalf("expected ErrDerivedHostNotAuthorized, got %v", err)
		}
		if strings.Contains(err.Error(), "s3cr@tpass") || strings.Contains(err.Error(), "alice:") {
			t.Fatalf("NewSandbox error leaked URL userinfo: %q", err.Error())
		}
		if !strings.Contains(err.Error(), RedactedPlaceholder) {
			t.Fatalf("NewSandbox error missing [REDACTED]: %q", err.Error())
		}
	})
}

// TestP11InboundJSONEscapedSecretEchoRedactedEndToEnd verifies end-to-end via webapi.fetch
// and JS JSON.parse + host.crypto.sha256 that secrets containing '/', '&', '<', '>' echoed
// back in HTTP JSON responses with PHP '\/', Go '\u0026'/'\u003c'/'\u003e', mixed-case '\u002F',
// and partial escaped+unescaped forms are completely redacted before entering moejs.
func TestP11InboundJSONEscapedSecretEchoRedactedEndToEnd(t *testing.T) {
	secret := "sec/part&amp<tag>end"
	secretHash := sha256Hex(secret)
	redactedHash := sha256Hex(RedactedPlaceholder)

	goEscapedSecret, err := json.Marshal(secret)
	if err != nil {
		t.Fatalf("json.Marshal(secret): %v", err)
	}
	phpEscapedSecret := `"sec\/part&amp<tag>end"`
	mixedCaseEscapedSecret := `"sec\u002Fpart\u0026amp\u003Ctag\u003eend"`
	partialMixedSecret := `"sec\/part\u0026amp<tag\u003Eend"`
	responseBody := fmt.Sprintf(
		`{"go_marshal":%s,"php_slash":%s,"mixed_case":%s,"partial_mixed":%s,"benign":"https:\/\/example.com\/a\u0026b=\u003cok\u003e"}`,
		string(goEscapedSecret),
		phpEscapedSecret,
		mixedCaseEscapedSecret,
		partialMixedSecret,
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(responseBody))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}

	// JS contains ZERO occurrences of the secret and verifies via one-way SHA-256 after JSON.parse.
	src := fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.p11-json-escape-probe",
  "name": "P1-1 JSON Escape Probe",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["base"],
      "allow_loopback_config": true
    },
    "secrets": ["api_token"],
    "auth_bindings": [
      {
        "secret_ref": "api_token",
        "scheme": "http",
        "host": %q,
        "port": %q,
        "methods": ["GET"],
        "exact_paths": ["/echo-json"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  }
}
*/
export async function probe(baseUrl, secretHash, redactedHash) {
  const resp = await fetch(baseUrl + "/echo-json");
  if (!resp.ok) {
    throw new Error("HTTP_" + resp.status);
  }
  const raw = await resp.text();
  const parsed = JSON.parse(raw);
  for (const key of ["go_marshal", "php_slash", "mixed_case", "partial_mixed"]) {
    const val = parsed[key];
    const h = host.crypto.sha256(val);
    if (h === secretHash) {
      throw new Error("JSON_ESCAPE_LEAK:" + key);
    }
    if (h !== redactedHash) {
      throw new Error("UNEXPECTED_VALUE:" + key + ":" + val);
    }
  }
  if (parsed.benign !== "https://example.com/a&b=<ok>") {
    throw new Error("BENIGN_CORRUPTED:" + parsed.benign);
  }
  return { ok: true };
}
`, u.Hostname(), u.Port())

	m, err := ParseEmbeddedManifest([]byte(src))
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	cfg := map[string]any{"base": srv.URL}
	approval, err := NewApprovalRecord(m, []byte(src), cfg, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	sb, err := NewSandbox(SandboxOptions{
		InstanceID:     "p11-json-escape-inst",
		Manifest:       m,
		Source:         []byte(src),
		Approval:       approval,
		Config:         cfg,
		SecretProvider: MapSecretProvider{"api_token": secret},
	})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer sb.Close()

	res, err := sb.Call(context.Background(), "probe", srv.URL, secretHash, redactedHash)
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}
	outMap, ok := res.(map[string]any)
	if !ok || outMap["ok"] != true {
		t.Fatalf("unexpected probe result: %#v", res)
	}
}
