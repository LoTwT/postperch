package plugins

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type staticResolver map[string][]net.IPAddr

func (r staticResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := r[strings.ToLower(host)]; ok {
		return ips, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func mustGzip(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func mustZlib(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("zlib write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	return buf.Bytes()
}

func mustRawFlate(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("flate new: %v", err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("flate write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("flate close: %v", err)
	}
	return buf.Bytes()
}

func TestSSRFDomainAllowlistAndExactLoopbackGuard(t *testing.T) {
	var blockedTargetHits atomic.Int64
	blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blockedTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer blockedSrv.Close()

	blockedURL, err := url.Parse(blockedSrv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	blockedPort := blockedURL.Port()

	resolver := staticResolver{
		"rebind-loopback.example": {{IP: net.ParseIP("127.0.0.1")}},
		"rebind-private.example":  {{IP: net.ParseIP("10.0.0.5")}},
		"rebind-meta.example":     {{IP: net.ParseIP("169.254.169.254")}},
		"rebind-cgnat.example":    {{IP: net.ParseIP("100.64.0.9")}},
		"rebind-v4v6.example":     {{IP: net.ParseIP("::ffff:127.0.0.1")}},
		"rebind-zero.example":     {{IP: net.ParseIP("0.0.0.0")}},
	}

	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.ssrf-test",
  "name": "SSRF Test",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "hosts": [
        "127.0.0.1",
        "rebind-loopback.example",
        "rebind-private.example",
        "rebind-meta.example",
        "rebind-cgnat.example",
        "rebind-v4v6.example",
        "rebind-zero.example"
      ],
      "allow_loopback_config": false
    }
  }
}
*/
export async function doFetch(targetUrl) {
  const r = await fetch(targetUrl);
  return await r.text();
}
export function doSync(targetUrl) {
  return host.http.request({ url: targetUrl });
}
`
	sb := buildApprovedSandbox(t, src, nil, func(o *SandboxOptions) {
		o.Resolver = resolver
		o.RunTimeout = 5 * time.Second
	})

	ssrfTargets := []string{
		blockedSrv.URL,
		"http://rebind-loopback.example:" + blockedPort + "/probe",
		"http://rebind-private.example/probe",
		"http://rebind-meta.example/latest/meta-data/",
		"http://rebind-cgnat.example/probe",
		"http://rebind-v4v6.example:" + blockedPort + "/probe",
		"http://rebind-zero.example/probe",
	}

	for _, target := range ssrfTargets {
		for _, fn := range []string{"doSync", "doFetch"} {
			_, err := sb.Call(context.Background(), fn, target)
			if !errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("%s(%s): expected ErrSSRFBlocked, got %v", fn, target, err)
			}
			phase, mayHaveSent := ClassifyNetworkError(err)
			if phase != PhaseSSRFBlocked || mayHaveSent {
				t.Fatalf("%s(%s): expected phase=%s mayHaveSent=false, got phase=%s mayHaveSent=%v", fn, target, PhaseSSRFBlocked, phase, mayHaveSent)
			}
		}
	}

	// Undeclared domain must return ErrDomainDenied.
	for _, fn := range []string{"doSync", "doFetch"} {
		_, err := sb.Call(context.Background(), fn, "http://undeclared.example/secret")
		if !errors.Is(err, ErrDomainDenied) {
			t.Fatalf("%s(undeclared): expected ErrDomainDenied, got %v", fn, err)
		}
		phase, mayHaveSent := ClassifyNetworkError(err)
		if phase != PhaseDomainDenied || mayHaveSent {
			t.Fatalf("%s(undeclared): expected phase=%s mayHaveSent=false, got phase=%s mayHaveSent=%v", fn, PhaseDomainDenied, phase, mayHaveSent)
		}
	}

	// Pre-send rejections MUST result in 0 actual requests to blocked target.
	if got := blockedTargetHits.Load(); got != 0 {
		t.Fatalf("blocked target must receive 0 requests, got %d", got)
	}

	// Explicit exact loopback ip:port authorization allows ONLY that port and rejects other loopback ports.
	var allowedHits atomic.Int64
	allowedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("allowed-loopback"))
	}))
	defer allowedSrv.Close()

	loopSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.loopback-exact",
  "name": "Loopback Exact",
  "version": "1.0.0",
  "role": "target",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["webhook_url"],
      "allow_loopback_config": true
    }
  }
}
*/
export function ping(u) {
  return host.http.request({ url: u }).body;
}
`
	sbLoop := buildApprovedSandbox(t, loopSrc, map[string]any{"webhook_url": allowedSrv.URL}, nil)
	body, err := sbLoop.Call(context.Background(), "ping", allowedSrv.URL)
	if err != nil || body != "allowed-loopback" {
		t.Fatalf("authorized loopback port failed: body=%v err=%v", body, err)
	}
	if allowedHits.Load() != 1 {
		t.Fatalf("expected 1 hit on authorized loopback port, got %d", allowedHits.Load())
	}

	// Different loopback port MUST still be blocked with ErrSSRFBlocked and 0 hits!
	_, err = sbLoop.Call(context.Background(), "ping", blockedSrv.URL)
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("unauthorized loopback port expected ErrSSRFBlocked, got %v", err)
	}
	if got := blockedTargetHits.Load(); got != 0 {
		t.Fatalf("unauthorized loopback port must receive 0 requests, got %d", got)
	}
}

func TestLayeredRedirectsAndConditional304(t *testing.T) {
	var redirectDestHits atomic.Int64
	destSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectDestHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("dest-reached"))
	}))
	defer destSrv.Close()
	destURL, err := url.Parse(destSrv.URL)
	if err != nil {
		t.Fatalf("url.Parse dest: %v", err)
	}

	var originSrv *httptest.Server
	originSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cond-304":
			// Conditional 304 even with a malicious Location header must return 304 and never follow Location.
			w.Header().Set("ETag", `"etag-v1"`)
			w.Header().Set("Location", destSrv.URL+"/should-not-follow")
			w.WriteHeader(http.StatusNotModified)
		case "/cred-302":
			w.Header().Set("Location", destSrv.URL+"/steal")
			w.WriteHeader(http.StatusFound)
		case "/pub-hop1":
			w.Header().Set("Location", originSrv.URL+"/pub-hop2")
			w.WriteHeader(http.StatusFound)
		case "/pub-hop2":
			w.Header().Set("Location", originSrv.URL+"/pub-final")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/pub-final":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("public-redirect-ok"))
		case "/pub-to-unlisted":
			w.Header().Set("Location", "http://unlisted.evil.example/x")
			w.WriteHeader(http.StatusFound)
		case "/pub-to-ssrf-domain":
			w.Header().Set("Location", fmt.Sprintf("http://ssrf-next.example:%s/leak", destURL.Port()))
			w.WriteHeader(http.StatusFound)
		case "/pub-loop":
			w.Header().Set("Location", originSrv.URL+"/pub-loop")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer originSrv.Close()

	originURL, err := url.Parse(originSrv.URL)
	if err != nil {
		t.Fatalf("url.Parse origin: %v", err)
	}

	// 1. Credentialed plugin: conditional 304 allowed; 302 blocked with 0 hits on destSrv.
	credSrc := fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.cred-redir",
  "name": "CredRedir",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["urls"],
      "allow_public_redirects": false,
      "allow_loopback_config": true
    },
    "secrets": ["pat"],
    "auth_bindings": [
      {
        "secret_ref": "pat",
        "scheme": "http",
        "host": %q,
        "port": %q,
        "methods": ["GET"],
        "exact_paths": ["/cond-304", "/cred-302"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  }
}
*/
export function syncCond304(u) {
  const r = host.http.request({ url: u, headers: { "If-None-Match": '"etag-v1"' } });
  return { status: r.status, etag: r.headers["etag"] };
}
export async function fetchCond304(u) {
  const r = await fetch(u, { headers: { "If-None-Match": '"etag-v1"' } });
  return { status: r.status, etag: r.headers.get("etag") };
}
export function syncCred302(u) {
  return host.http.request({ url: u });
}
export async function fetchCred302(u) {
  const r = await fetch(u, { redirect: "manual" });
  return r.status;
}
`, originURL.Hostname(), originURL.Port())

	sbCred := buildApprovedSandbox(t, credSrc, map[string]any{
		"urls": []string{originSrv.URL, destSrv.URL},
	}, func(o *SandboxOptions) {
		o.SecretProvider = MapSecretProvider{"pat": "tok_random_cred_test_98765"}
	})

	// Compliant conditional 304 succeeds on both sync HTTP and async fetch.
	res304, err := sbCred.Call(context.Background(), "syncCond304", originSrv.URL+"/cond-304")
	if err != nil {
		t.Fatalf("syncCond304 failed: %v", err)
	}
	if m := res304.(map[string]any); m["status"] != int64(304) && m["status"] != float64(304) && m["status"] != 304 {
		t.Fatalf("expected status 304, got %#v", m)
	}
	res304Fetch, err := sbCred.Call(context.Background(), "fetchCond304", originSrv.URL+"/cond-304")
	if err != nil {
		t.Fatalf("fetchCond304 failed: %v", err)
	}
	if m := res304Fetch.(map[string]any); m["status"] != int64(304) && m["status"] != float64(304) && m["status"] != 304 {
		t.Fatalf("expected fetch status 304, got %#v", m)
	}

	// Credentialed 302 MUST be rejected on both sync HTTP and fetch (even redirect: manual!), with 0 hits on destSrv.
	if _, err := sbCred.Call(context.Background(), "syncCred302", originSrv.URL+"/cred-302"); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("syncCred302 expected ErrRedirectBlocked, got %v", err)
	}
	if _, err := sbCred.Call(context.Background(), "fetchCred302", originSrv.URL+"/cred-302"); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("fetchCred302 expected ErrRedirectBlocked, got %v", err)
	}
	if got := redirectDestHits.Load(); got != 0 {
		t.Fatalf("credentialed redirect target must receive 0 requests, got %d", got)
	}

	// 2. Uncredentialed public source with allow_public_redirects: true, max_redirects: 2.
	pubSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.pub-redir",
  "name": "PubRedir",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "hosts": ["ssrf-next.example"],
      "derive_hosts_from_config": ["feed_url"],
      "allow_public_redirects": true,
      "max_redirects": 2,
      "allow_loopback_config": true
    }
  }
}
*/
export function syncGet(u) {
  return host.http.request({ url: u }).body;
}
export async function fetchGet(u) {
  const r = await fetch(u);
  return await r.text();
}
`
	sbPub := buildApprovedSandbox(t, pubSrc, map[string]any{"feed_url": originSrv.URL}, func(o *SandboxOptions) {
		o.Resolver = staticResolver{
			"ssrf-next.example": {{IP: net.ParseIP("127.0.0.1")}}, // resolves to unauthorized loopback port (destSrv)
		}
	})

	// 2 hops within max_redirects=2 succeeds.
	for _, fn := range []string{"syncGet", "fetchGet"} {
		out, err := sbPub.Call(context.Background(), fn, originSrv.URL+"/pub-hop1")
		if err != nil || out != "public-redirect-ok" {
			t.Fatalf("%s valid 2-hop redirect failed: out=%v err=%v", fn, out, err)
		}
	}

	// Redirect to non-allowlisted domain rejected with ErrDomainDenied.
	for _, fn := range []string{"syncGet", "fetchGet"} {
		if _, err := sbPub.Call(context.Background(), fn, originSrv.URL+"/pub-to-unlisted"); !errors.Is(err, ErrDomainDenied) {
			t.Fatalf("%s unlisted redirect expected ErrDomainDenied, got %v", fn, err)
		}
	}

	// Redirect to allowlisted domain whose DNS resolves to restricted loopback IP rejected with ErrSSRFBlocked & 0 hits!
	for _, fn := range []string{"syncGet", "fetchGet"} {
		if _, err := sbPub.Call(context.Background(), fn, originSrv.URL+"/pub-to-ssrf-domain"); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("%s SSRF redirect hop expected ErrSSRFBlocked, got %v", fn, err)
		}
	}
	if got := redirectDestHits.Load(); got != 0 {
		t.Fatalf("SSRF redirect target must receive 0 requests, got %d", got)
	}

	// Exceeding max_redirects=2 rejected with ErrRedirectBlocked.
	for _, fn := range []string{"syncGet", "fetchGet"} {
		if _, err := sbPub.Call(context.Background(), fn, originSrv.URL+"/pub-loop"); !errors.Is(err, ErrRedirectBlocked) {
			t.Fatalf("%s redirect loop expected ErrRedirectBlocked, got %v", fn, err)
		}
	}
}

func TestR2AControlledDecompressionAndF20Matrix(t *testing.T) {
	const (
		maxCompBytes   = int64(256)
		maxDecompBytes = int64(512)
		secretToken    = "sec_r2a_super_secret_token_9911"
	)

	// Build exact multi-member gzip payloads:
	// 1. member1 + member2 where len(member1) == maxCompBytes (EXACT boundary!) and member2 starts at maxCompBytes+1.
	buildExactSizedGzipMember := func(plain []byte, targetCompressedSize int) []byte {
		base := mustGzip(t, plain)
		if len(base) > targetCompressedSize {
			t.Fatalf("base gzip len %d > target %d", len(base), targetCompressedSize)
		}
		if len(base) == targetCompressedSize {
			return base
		}
		// Gzip Extra field adds 2 bytes (XLEN) + len(Extra) bytes to the header.
		diff := targetCompressedSize - len(base)
		if diff < 2 {
			t.Fatalf("cannot pad diff=%d (<2) with FEXTRA", diff)
		}
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		w.Extra = bytes.Repeat([]byte("P"), diff-2)
		if _, err := w.Write(plain); err != nil {
			t.Fatalf("gzip extra write: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("gzip extra close: %v", err)
		}
		out := buf.Bytes()
		if len(out) != targetCompressedSize {
			t.Fatalf("expected exact compressed size %d, got %d", targetCompressedSize, len(out))
		}
		return out
	}

	member1Exact := buildExactSizedGzipMember([]byte("member1-ok"), int(maxCompBytes))
	member2Extra := mustGzip(t, []byte("member2-overflow"))
	multiMemberBoundary := append(append([]byte(nil), member1Exact...), member2Extra...)

	// R06: Multi-member gzip whose TOTAL compressed byte length is EXACTLY maxCompBytes + 1 (257 bytes).
	exactPlusOneM1 := mustGzip(t, []byte("m1"))
	exactPlusOneM2 := buildExactSizedGzipMember([]byte("m2"), int(maxCompBytes)+1-len(exactPlusOneM1))
	multiMemberTotalExactPlusOne := append(append([]byte(nil), exactPlusOneM1...), exactPlusOneM2...)
	if int64(len(multiMemberTotalExactPlusOne)) != maxCompBytes+1 {
		t.Fatalf("expected multiMemberTotalExactPlusOne len=%d, got %d", maxCompBytes+1, len(multiMemberTotalExactPlusOne))
	}

	// Valid multi-member gzip well within both compressed & decompressed limits, with secret in member 2!
	validM1 := mustGzip(t, []byte("part-one:"))
	validM2 := mustGzip(t, []byte("part-two:"+secretToken+":end"))
	validMultiMember := append(append([]byte(nil), validM1...), validM2...)
	if int64(len(validMultiMember)) > maxCompBytes {
		t.Fatalf("validMultiMember unexpectedly exceeded maxCompBytes: %d", len(validMultiMember))
	}

	// Compressed == maxCompBytes (exact boundary, valid) and maxCompBytes+1 (overflow).
	gzipExactComp := buildExactSizedGzipMember([]byte("exact-comp-ok"), int(maxCompBytes))
	gzipOverComp := buildExactSizedGzipMember([]byte("over-comp-fail"), int(maxCompBytes)+1)

	// Zip bomb: small compressed gzip that decompresses to maxDecompBytes vs maxDecompBytes+1.
	gzipExactDecomp := mustGzip(t, bytes.Repeat([]byte("A"), int(maxDecompBytes)))
	gzipOverDecomp := mustGzip(t, bytes.Repeat([]byte("A"), int(maxDecompBytes)+1))

	// Deflate (zlib & raw flate)
	zlibValid := mustZlib(t, []byte("zlib-hello-"+secretToken))
	zlibOverDecomp := mustZlib(t, bytes.Repeat([]byte("Z"), int(maxDecompBytes)+1))
	// Incompressible payload whose zlib output exceeds maxCompBytes.
	zlibOverComp := make([]byte, maxCompBytes+128)
	for i := range zlibOverComp {
		zlibOverComp[i] = byte((i*73 + i*i*19) & 0xff)
	}
	zlibOverComp = mustZlib(t, zlibOverComp)
	if int64(len(zlibOverComp)) <= maxCompBytes {
		t.Fatalf("expected zlibOverComp > %d bytes, got %d", maxCompBytes, len(zlibOverComp))
	}
	rawFlateValid := mustRawFlate(t, []byte("raw-deflate-"+secretToken))

	var upstreamHits atomic.Int64
	var followupHits atomic.Int64

	// Use raw TCP / hijacked status line for custom statusText test with secret!
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/followup" {
			followupHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("followup"))
			return
		}
		upstreamHits.Add(1)
		switch r.URL.Path {
		case "/identity-exact":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("I"), int(maxDecompBytes)))
		case "/identity-over":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("I"), int(maxDecompBytes)+1))
		case "/gzip-comp-exact":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipExactComp)
		case "/gzip-comp-over":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipOverComp)
		case "/gzip-decomp-exact":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipExactDecomp)
		case "/gzip-decomp-over":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipOverDecomp)
		case "/gzip-multimember-exact-plus-one":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(multiMemberTotalExactPlusOne)
		case "/gzip-multimember-boundary":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(multiMemberBoundary)
		case "/gzip-multimember-boundary-chunked":
			// Flush member 1 (exact maxCompBytes) first, then send member 2 in a second TCP chunk!
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write(member1Exact)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(15 * time.Millisecond)
			_, _ = w.Write(member2Extra)
		case "/gzip-multimember-valid":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validMultiMember)
		case "/deflate-zlib-valid":
			w.Header().Set("Content-Encoding", "deflate")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zlibValid)
		case "/deflate-zlib-over":
			w.Header().Set("Content-Encoding", "deflate")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zlibOverDecomp)
		case "/deflate-comp-over":
			w.Header().Set("Content-Encoding", "deflate")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zlibOverComp)
		case "/deflate-raw-valid":
			w.Header().Set("Content-Encoding", "deflate")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(rawFlateValid)
		case "/x-gzip-valid":
			w.Header().Set("Content-Encoding", "X-GZIP")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validMultiMember)
		case "/enc-multi-header-gzip-gzip":
			// F20: Two separate Content-Encoding headers.
			w.Header().Add("Content-Encoding", "gzip")
			w.Header().Add("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipExactComp)
		case "/enc-multi-header-gzip-br":
			w.Header().Add("Content-Encoding", "gzip")
			w.Header().Add("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipExactComp)
		case "/enc-stacked-comma":
			w.Header().Set("Content-Encoding", "gzip, deflate")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipExactComp)
		case "/enc-unknown-br":
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("fake-brotli"))
		case "/head-valid-gzip":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
		case "/head-bad-br":
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
		case "/no-content-bad-enc":
			w.Header().Add("Content-Encoding", "gzip")
			w.Header().Add("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusNoContent)
		case "/cond-304-bad-enc":
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusNotModified)
		case "/cond-304-valid-gzip":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusNotModified)
		case "/status-text-secret":
			// Hijack connection to write a custom HTTP reason phrase containing the secret!
			hj, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			rawResp := fmt.Sprintf("HTTP/1.1 200 OK leaked=%s\r\nContent-Type: text/plain\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok", secretToken)
			_, _ = rw.WriteString(rawResp)
			_ = rw.Flush()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r2a-test",
  "name": "R2A Test",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["base"],
      "allow_loopback_config": true
    },
    "secrets": ["api_token"]
  }
}
*/
export function syncReq(u) {
  const r = host.http.request({ url: u });
  return { status: r.status, status_text: r.status_text, body: r.body, len: r.body.length };
}
export async function fetchReq(u) {
  const r = await fetch(u);
  const body = await r.text();
  return { status: r.status, status_text: r.statusText, body: body, len: body.length };
}
// R06: Verify JS receives 0 response bytes and never triggers a follow-up request on post-response rejection.
export function syncRejectProbe(u, followupUrl) {
  let exposedBytes = 0;
  try {
    const r = host.http.request({ url: u });
    exposedBytes = r.body ? r.body.length : 1;
    host.http.request({ url: followupUrl });
    return { rejected: false, exposed_bytes: exposedBytes };
  } catch (err) {
    return { rejected: true, exposed_bytes: exposedBytes, phase: err.error_phase };
  }
}
export async function fetchRejectProbe(u, followupUrl) {
  let exposedBytes = 0;
  try {
    const r = await fetch(u);
    const txt = await r.text();
    exposedBytes = txt.length;
    await fetch(followupUrl);
    return { rejected: false, exposed_bytes: exposedBytes };
  } catch (_err) {
    return { rejected: true, exposed_bytes: exposedBytes };
  }
}
`
	sb := buildApprovedSandbox(t, src, map[string]any{"base": srv.URL}, func(o *SandboxOptions) {
		o.MaxCompressedBytes = maxCompBytes
		o.MaxResponseBytes = maxDecompBytes
		o.SecretProvider = MapSecretProvider{"api_token": secretToken}
	})

	// 1. Positive boundary cases (both sync HTTP and async fetch must agree).
	okCases := []struct {
		path     string
		wantBody string
		wantLen  int
		noSecret bool
	}{
		{"/identity-exact", "", int(maxDecompBytes), false},
		{"/gzip-comp-exact", "exact-comp-ok", len("exact-comp-ok"), false},
		{"/gzip-decomp-exact", "", int(maxDecompBytes), false},
		{"/gzip-multimember-valid", "part-one:part-two:[REDACTED]:end", 0, true},
		{"/x-gzip-valid", "part-one:part-two:[REDACTED]:end", 0, true},
		{"/deflate-zlib-valid", "zlib-hello-[REDACTED]", 0, true},
		{"/deflate-raw-valid", "raw-deflate-[REDACTED]", 0, true},
	}

	for _, tc := range okCases {
		for _, fn := range []string{"syncReq", "fetchReq"} {
			res, err := sb.Call(context.Background(), fn, srv.URL+tc.path)
			if err != nil {
				t.Fatalf("%s(%s) expected success, got %v", fn, tc.path, err)
			}
			m := res.(map[string]any)
			gotBody, _ := m["body"].(string)
			if tc.wantBody != "" && gotBody != tc.wantBody {
				t.Fatalf("%s(%s): got body %q, want %q", fn, tc.path, gotBody, tc.wantBody)
			}
			if tc.wantLen > 0 && len(gotBody) != tc.wantLen {
				t.Fatalf("%s(%s): got len %d, want %d", fn, tc.path, len(gotBody), tc.wantLen)
			}
			if tc.noSecret && strings.Contains(gotBody, secretToken) {
				t.Fatalf("%s(%s): secret leaked in decompressed body!", fn, tc.path)
			}
		}
	}

	// 2. Post-response size rejections (ErrResponseTooLarge, MayHaveSent == true, upstream hit == 1, followup == 0, 0 bytes exposed to JS).
	tooLargePaths := []string{
		"/identity-over",
		"/gzip-comp-over",
		"/gzip-decomp-over",
		"/gzip-multimember-exact-plus-one",
		"/gzip-multimember-boundary",
		"/gzip-multimember-boundary-chunked",
		"/deflate-zlib-over",
		"/deflate-comp-over",
	}
	for _, p := range tooLargePaths {
		for _, fn := range []string{"syncReq", "fetchReq"} {
			hitsBefore := upstreamHits.Load()
			res, err := sb.Call(context.Background(), fn, srv.URL+p)
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Fatalf("%s(%s): expected ErrResponseTooLarge, got res=%v err=%v", fn, p, res, err)
			}
			phase, mayHaveSent := ClassifyNetworkError(err)
			if phase != PhaseResponseTooLarge || !mayHaveSent {
				t.Fatalf("%s(%s): expected phase=%s mayHaveSent=true, got phase=%s mayHaveSent=%v", fn, p, PhaseResponseTooLarge, phase, mayHaveSent)
			}
			if got := upstreamHits.Load() - hitsBefore; got != 1 {
				t.Fatalf("%s(%s): expected upstreamHits delta=1 for post-response rejection, got %d", fn, p, got)
			}
		}
		// In-JS zero-byte exposure + zero follow-up requests probe.
		for _, probeFn := range []string{"syncRejectProbe", "fetchRejectProbe"} {
			res, err := sb.Call(context.Background(), probeFn, srv.URL+p, srv.URL+"/followup")
			if err != nil {
				t.Fatalf("%s(%s) failed: %v", probeFn, p, err)
			}
			pm := res.(map[string]any)
			if pm["rejected"] != true || (pm["exposed_bytes"] != int64(0) && pm["exposed_bytes"] != float64(0) && pm["exposed_bytes"] != 0) {
				t.Fatalf("%s(%s): expected rejected=true exposed_bytes=0, got %#v", probeFn, p, pm)
			}
		}
	}

	// 3. F20 multi-header, comma-stacked, and unknown Content-Encoding rejections (ErrUnsupportedEncoding, MayHaveSent == true, 0 bytes exposed).
	badEncodingPaths := []string{
		"/enc-multi-header-gzip-gzip",
		"/enc-multi-header-gzip-br",
		"/enc-stacked-comma",
		"/enc-unknown-br",
	}
	for _, p := range badEncodingPaths {
		for _, fn := range []string{"syncReq", "fetchReq"} {
			hitsBefore := upstreamHits.Load()
			res, err := sb.Call(context.Background(), fn, srv.URL+p)
			if !errors.Is(err, ErrUnsupportedEncoding) {
				t.Fatalf("%s(%s): expected ErrUnsupportedEncoding, got res=%v err=%v", fn, p, res, err)
			}
			phase, mayHaveSent := ClassifyNetworkError(err)
			if phase != PhaseUnsupportedEncoding || !mayHaveSent {
				t.Fatalf("%s(%s): expected phase=%s mayHaveSent=true, got phase=%s mayHaveSent=%v", fn, p, PhaseUnsupportedEncoding, phase, mayHaveSent)
			}
			if got := upstreamHits.Load() - hitsBefore; got != 1 {
				t.Fatalf("%s(%s): expected upstreamHits delta=1 for post-response rejection, got %d", fn, p, got)
			}
		}
		for _, probeFn := range []string{"syncRejectProbe", "fetchRejectProbe"} {
			res, err := sb.Call(context.Background(), probeFn, srv.URL+p, srv.URL+"/followup")
			if err != nil {
				t.Fatalf("%s(%s) failed: %v", probeFn, p, err)
			}
			pm := res.(map[string]any)
			if pm["rejected"] != true || (pm["exposed_bytes"] != int64(0) && pm["exposed_bytes"] != float64(0) && pm["exposed_bytes"] != 0) {
				t.Fatalf("%s(%s): expected rejected=true exposed_bytes=0, got %#v", probeFn, p, pm)
			}
		}
	}
	if got := followupHits.Load(); got != 0 {
		t.Fatalf("expected 0 follow-up requests after post-response rejections, got %d", got)
	}

	// 3b. Direct RoundTrip checks: resp.Uncompressed == true, Content-Encoding cleared, and bodyless HEAD/204/304 validate Content-Encoding (R06).
	for _, tc := range []struct {
		method string
		path   string
		hdrs   map[string]string
	}{
		{http.MethodGet, "/gzip-multimember-valid", nil},
		{http.MethodGet, "/deflate-zlib-valid", nil},
		{http.MethodHead, "/head-valid-gzip", nil},
		{http.MethodGet, "/cond-304-valid-gzip", map[string]string{"If-None-Match": `"v1"`}},
	} {
		req, err := http.NewRequestWithContext(context.Background(), tc.method, srv.URL+tc.path, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s %s): %v", tc.method, tc.path, err)
		}
		for k, v := range tc.hdrs {
			req.Header.Set(k, v)
		}
		resp, err := sb.NetworkGuard().Client().Do(req)
		if err != nil {
			t.Fatalf("Client.Do(%s %s): %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if !resp.Uncompressed {
			t.Fatalf("%s %s: expected resp.Uncompressed == true", tc.method, tc.path)
		}
		if vals := resp.Header.Values("Content-Encoding"); len(vals) != 0 {
			t.Fatalf("%s %s: expected Content-Encoding cleared, got %v", tc.method, tc.path, vals)
		}
	}

	for _, tc := range []struct {
		method string
		path   string
		hdrs   map[string]string
	}{
		{http.MethodHead, "/head-bad-br", nil},
		{http.MethodGet, "/no-content-bad-enc", nil},
		{http.MethodGet, "/cond-304-bad-enc", map[string]string{"If-None-Match": `"v1"`}},
	} {
		req, err := http.NewRequestWithContext(context.Background(), tc.method, srv.URL+tc.path, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s %s): %v", tc.method, tc.path, err)
		}
		for k, v := range tc.hdrs {
			req.Header.Set(k, v)
		}
		resp, err := sb.NetworkGuard().Client().Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, ErrUnsupportedEncoding) {
			t.Fatalf("%s %s: expected ErrUnsupportedEncoding on bodyless response with bad Content-Encoding, got %v", tc.method, tc.path, err)
		}
	}

	// 4. statusText (resp.Status) redaction on BOTH sync HTTP and async fetch.
	for _, fn := range []string{"syncReq", "fetchReq"} {
		res, err := sb.Call(context.Background(), fn, srv.URL+"/status-text-secret")
		if err != nil {
			t.Fatalf("%s(/status-text-secret) failed: %v", fn, err)
		}
		m := res.(map[string]any)
		st, _ := m["status_text"].(string)
		if strings.Contains(st, secretToken) {
			t.Fatalf("%s: secret leaked in statusText: %q", fn, st)
		}
		if !strings.Contains(st, RedactedPlaceholder) {
			t.Fatalf("%s: expected [REDACTED] in statusText, got %q", fn, st)
		}
	}
}

type countingResolver struct {
	inner IPResolver
	calls atomic.Int64
}

func (c *countingResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	c.calls.Add(1)
	return c.inner.LookupIPAddr(ctx, host)
}

func TestR08IsolatedRedirectPoliciesAndUnlistedDomainZeroHits(t *testing.T) {
	var destHits atomic.Int64
	destSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("dest"))
	}))
	defer destSrv.Close()
	destURL, err := url.Parse(destSrv.URL)
	if err != nil {
		t.Fatalf("url.Parse dest: %v", err)
	}

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cred-302":
			w.Header().Set("Location", destSrv.URL+"/leaked")
			w.WriteHeader(http.StatusFound)
		case "/pub-304":
			w.Header().Set("ETag", `"rss-etag-1"`)
			w.Header().Set("Location", destSrv.URL+"/must-not-follow")
			w.WriteHeader(http.StatusNotModified)
		case "/default-302":
			w.Header().Set("Location", destSrv.URL+"/blocked")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer originSrv.Close()
	originURL, err := url.Parse(originSrv.URL)
	if err != nil {
		t.Fatalf("url.Parse origin: %v", err)
	}

	// 1. Credentialed request MUST still block 302 EVEN WHEN allow_public_redirects is true!
	credWithPubOnSrc := fmt.Sprintf(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r08-cred-pubon",
  "name": "R08CredPubOn",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["urls"],
      "allow_public_redirects": true,
      "max_redirects": 3,
      "allow_loopback_config": true
    },
    "secrets": ["pat"],
    "auth_bindings": [
      {
        "secret_ref": "pat",
        "scheme": "http",
        "host": %q,
        "port": %q,
        "methods": ["GET"],
        "exact_paths": ["/cred-302"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  }
}
*/
export function syncGet(u, hdrs) {
  return host.http.request({ url: u, headers: hdrs || {} }).status;
}
export async function fetchGet(u, hdrs) {
  const r = await fetch(u, { headers: hdrs || {} });
  return r.status;
}
`, originURL.Hostname(), originURL.Port())

	sbCredPubOn := buildApprovedSandbox(t, credWithPubOnSrc, map[string]any{
		"urls": []string{originSrv.URL, destSrv.URL},
	}, func(o *SandboxOptions) {
		o.SecretProvider = MapSecretProvider{"pat": "tok_r08_secret_val"}
	})

	// Matched AuthBinding -> blocked despite allow_public_redirects == true.
	for _, fn := range []string{"syncGet", "fetchGet"} {
		if _, err := sbCredPubOn.Call(context.Background(), fn, originSrv.URL+"/cred-302", nil); !errors.Is(err, ErrRedirectBlocked) {
			t.Fatalf("allow_public_redirects=true + AuthBinding %s: expected ErrRedirectBlocked, got %v", fn, err)
		}
	}
	// Explicit Authorization header on non-bound path -> ALSO blocked despite allow_public_redirects == true.
	for _, fn := range []string{"syncGet", "fetchGet"} {
		if _, err := sbCredPubOn.Call(context.Background(), fn, originSrv.URL+"/default-302", map[string]any{"Authorization": "Bearer manual"}); !errors.Is(err, ErrRedirectBlocked) {
			t.Fatalf("allow_public_redirects=true + explicit Authorization %s: expected ErrRedirectBlocked, got %v", fn, err)
		}
	}

	// 2. Uncredentialed public source (RSS-like, allow_public_redirects: true, no secrets): conditional 304 allowed, Location not followed.
	pubRSSSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r08-pub-rss",
  "name": "R08PubRSS",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["feed_url"],
      "allow_public_redirects": true,
      "max_redirects": 3,
      "allow_loopback_config": true
    }
  }
}
*/
export function syncCond(u, hdrs) {
  return host.http.request({ url: u, headers: hdrs }).status;
}
export async function fetchCond(u, hdrs) {
  const r = await fetch(u, { headers: hdrs });
  return r.status;
}
`
	sbPubRSS := buildApprovedSandbox(t, pubRSSSrc, map[string]any{"feed_url": originSrv.URL}, nil)
	for _, hdrs := range []map[string]any{
		{"If-None-Match": `"rss-etag-1"`},
		{"If-Modified-Since": "Mon, 14 Dec 2026 00:00:00 GMT"},
	} {
		for _, fn := range []string{"syncCond", "fetchCond"} {
			st, err := sbPubRSS.Call(context.Background(), fn, originSrv.URL+"/pub-304", hdrs)
			if err != nil {
				t.Fatalf("public RSS %s(%v) conditional 304 failed: %v", fn, hdrs, err)
			}
			if st != int64(304) && st != float64(304) && st != 304 {
				t.Fatalf("public RSS %s expected status 304, got %#v", fn, st)
			}
		}
	}

	// 3. Default uncredentialed plugin (allow_public_redirects: false) blocks 302 with 0 hits on destSrv.
	// 4. Undeclared domain mapped to a real local counter server receives 0 DNS lookups and 0 HTTP requests.
	defaultSrc := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r08-default",
  "name": "R08Default",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["urls"],
      "allow_public_redirects": false,
      "allow_loopback_config": true
    }
  }
}
*/
export function syncGet(u) { return host.http.request({ url: u }).status; }
export async function fetchGet(u) { const r = await fetch(u); return r.status; }
`
	cRes := &countingResolver{
		inner: staticResolver{
			"unlisted-counter.example": {{IP: net.ParseIP("127.0.0.1")}},
		},
	}
	sbDef := buildApprovedSandbox(t, defaultSrc, map[string]any{
		"urls": []string{originSrv.URL, destSrv.URL},
	}, func(o *SandboxOptions) {
		o.Resolver = cRes
	})

	for _, fn := range []string{"syncGet", "fetchGet"} {
		if _, err := sbDef.Call(context.Background(), fn, originSrv.URL+"/default-302"); !errors.Is(err, ErrRedirectBlocked) {
			t.Fatalf("default uncredentialed %s: expected ErrRedirectBlocked, got %v", fn, err)
		}
	}
	for _, fn := range []string{"syncGet", "fetchGet"} {
		if _, err := sbDef.Call(context.Background(), fn, fmt.Sprintf("http://unlisted-counter.example:%s/probe", destURL.Port())); !errors.Is(err, ErrDomainDenied) {
			t.Fatalf("unlisted domain %s: expected ErrDomainDenied, got %v", fn, err)
		}
	}

	if got := cRes.calls.Load(); got != 0 {
		t.Fatalf("unlisted domain must be rejected before DNS lookup, got %d resolver calls", got)
	}
	if got := destHits.Load(); got != 0 {
		t.Fatalf("blocked redirect/unlisted targets must receive 0 HTTP requests, got %d", got)
	}
}

func TestR01RunGenDriftBlocksSyncAndAsyncHTTPAndRedirectHop(t *testing.T) {
	// R01: Verify that when ONLY runGen drifts (while runCtx remains active/uncanceled),
	// sync host.http.request, async fetch(), and redirect hop-2 are all rejected with ErrRunExpired
	// and the target receives 0 requests.
	var targetHits atomic.Int64
	var hop2Hits atomic.Int64
	var hop1Srv *httptest.Server
	var activeSandbox atomic.Pointer[Sandbox]

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hop2" {
			hop2Hits.Add(1)
		} else {
			targetHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("should-not-arrive"))
	}))
	defer targetSrv.Close()

	hop1Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Trigger runGen drift mid-redirect BEFORE hop-2 is followed (runCtx stays valid!).
		if sb := activeSandbox.Load(); sb != nil {
			sb.bumpRunGenOnly()
		}
		w.Header().Set("Location", targetSrv.URL+"/hop2")
		w.WriteHeader(http.StatusFound)
	}))
	defer hop1Srv.Close()

	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r01-rungen-http",
  "name": "R01RunGenHTTP",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["urls"],
      "allow_public_redirects": true,
      "max_redirects": 3,
      "allow_loopback_config": true
    }
  }
}
*/
export function syncDrifted(targetUrl) {
  return host.http.request({
    url: {
      toString() {
        host.log("info", "drift-now");
        return targetUrl;
      }
    }
  }).status;
}

export async function fetchDrifted(targetUrl) {
  host.log("info", "drift-now");
  const r = await fetch(targetUrl);
  return await r.text();
}

export function syncRedirectDrift(hop1Url) {
  return host.http.request({ url: hop1Url }).body;
}

export async function fetchRedirectDrift(hop1Url) {
  const r = await fetch(hop1Url);
  return await r.text();
}
`
	var sb *Sandbox
	sb = buildApprovedSandbox(t, src, map[string]any{
		"urls": []string{targetSrv.URL, hop1Srv.URL},
	}, func(o *SandboxOptions) {
		o.LogSink = func(entry LogEntry) {
			if entry.Message == "drift-now" && sb != nil {
				sb.bumpRunGenOnly()
			}
		}
	})
	activeSandbox.Store(sb)

	// 1. Sync HTTP: runGen drifted during opts.url.toString() -> rejected with ErrRunExpired, 0 target hits.
	if _, err := sb.Call(context.Background(), "syncDrifted", targetSrv.URL+"/direct"); !errors.Is(err, ErrRunExpired) {
		t.Fatalf("syncDrifted: expected ErrRunExpired, got %v", err)
	}

	// 2. Async fetch: runGen drifted before fetch() -> rejected with ErrRunExpired, 0 target hits.
	if _, err := sb.Call(context.Background(), "fetchDrifted", targetSrv.URL+"/direct"); !errors.Is(err, ErrRunExpired) {
		t.Fatalf("fetchDrifted: expected ErrRunExpired, got %v", err)
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("drifted direct HTTP target must receive 0 requests, got %d", got)
	}

	// 3. Redirect hop-2: runGen drifts during hop-1 response -> hop-2 blocked with ErrRunExpired, 0 hop2 hits.
	if _, err := sb.Call(context.Background(), "syncRedirectDrift", hop1Srv.URL+"/hop1"); !errors.Is(err, ErrRunExpired) {
		t.Fatalf("syncRedirectDrift: expected ErrRunExpired, got %v", err)
	}
	if _, err := sb.Call(context.Background(), "fetchRedirectDrift", hop1Srv.URL+"/hop1"); !errors.Is(err, ErrRunExpired) {
		t.Fatalf("fetchRedirectDrift: expected ErrRunExpired, got %v", err)
	}
	if got := hop2Hits.Load(); got != 0 {
		t.Fatalf("drifted redirect hop-2 target must receive 0 requests, got %d", got)
	}
}
