package plugins

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"golang.org/x/net/http/httpproxy"
)

func TestNetworkGuardTUNFakeIPControlledPolicy(t *testing.T) {
	t.Parallel()

	fakeIPResolver := staticResolver{
		"api.github.com": {
			{IP: net.ParseIP("198.18.0.81")},
		},
		"mixed.github.com": {
			{IP: net.ParseIP("198.18.0.81")},
			{IP: net.ParseIP("10.0.0.1")},
		},
	}

	t.Run("disabled_blocks_with_chinese_guidance_and_deduplicated_prefix", func(t *testing.T) {
		g, err := NewNetworkGuard(NetworkPolicy{
			InstanceID:     "gh-1",
			AllowedHosts:   []string{"api.github.com"},
			ProxyMode:      domain.NetworkProxyModeDirect,
			AllowTUNFakeIP: false,
			Resolver:       fakeIPResolver,
		})
		if err != nil {
			t.Fatalf("NewNetworkGuard: %v", err)
		}

		req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/owner/repo", nil)
		_, err = g.Client().Do(req)
		if !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked, got %v", err)
		}
		phase, mayHaveSent := ClassifyNetworkError(err)
		if phase != PhaseSSRFBlocked || mayHaveSent {
			t.Fatalf("ClassifyNetworkError = (%q, %v), want (%q, false)", phase, mayHaveSent, PhaseSSRFBlocked)
		}
		if !strings.Contains(err.Error(), "198.18.0.0/15") || !strings.Contains(err.Error(), "通用设置 → 网络与代理") {
			t.Fatalf("expected Chinese Fake-IP guidance in error, got: %s", err.Error())
		}
		if strings.Count(err.Error(), "ssrf_blocked:") > 1 {
			t.Fatalf("duplicate ssrf_blocked prefix in error: %s", err.Error())
		}
	})

	t.Run("enabled_allows_only_https_allowlisted_domain_and_blocks_http_rawip_and_all_other_restricted_ips", func(t *testing.T) {
		g, err := NewNetworkGuard(NetworkPolicy{
			InstanceID:     "gh-2",
			AllowedHosts:   []string{"api.github.com", "mixed.github.com", "198.18.0.81"},
			ProxyMode:      domain.NetworkProxyModeDirect,
			AllowTUNFakeIP: true,
			DialTimeout:    50 * time.Millisecond,
			Resolver:       fakeIPResolver,
		})
		if err != nil {
			t.Fatalf("NewNetworkGuard: %v", err)
		}

		// 1. Direct validateDialIP check: allowlisted HTTPS domain + 198.18.0.81 -> ALLOWED.
		fakeAddr := netip.MustParseAddr("198.18.0.81")
		httpsMeta := requestDialMeta{scheme: "https", origHost: "api.github.com"}
		if err := g.validateDialIP("api.github.com", fakeAddr, "443", false, httpsMeta, true, true); err != nil {
			t.Fatalf("expected allowlisted HTTPS domain to pass TUN Fake-IP check, got %v", err)
		}
		// Upper end of 198.18.0.0/15 (198.19.255.254) also allowed for HTTPS domain.
		if err := g.validateDialIP("api.github.com", netip.MustParseAddr("198.19.255.254"), "443", false, httpsMeta, true, true); err != nil {
			t.Fatalf("expected 198.19.255.254 to pass TUN Fake-IP check, got %v", err)
		}

		// 2. Plaintext HTTP MUST be rejected even when AllowTUNFakeIP == true.
		httpReq, _ := http.NewRequest(http.MethodGet, "http://api.github.com/repos/owner/repo", nil)
		if _, err := g.Client().Do(httpReq); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("plaintext HTTP to TUN Fake-IP must return ErrSSRFBlocked, got %v", err)
		}

		// 3. Raw IP literal (https://198.18.0.81/...) MUST be rejected even if in AllowedHosts.
		rawIPReq, _ := http.NewRequest(http.MethodGet, "https://198.18.0.81/repos/owner/repo", nil)
		if _, err := g.Client().Do(rawIPReq); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("raw IP literal 198.18.0.81 must return ErrSSRFBlocked, got %v", err)
		}

		// 4. Mixed DNS record (198.18.0.81 + 10.0.0.1) MUST still be rejected.
		mixedReq, _ := http.NewRequest(http.MethodGet, "https://mixed.github.com/repos/owner/repo", nil)
		if _, err := g.Client().Do(mixedReq); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("mixed Fake-IP + private IP must return ErrSSRFBlocked, got %v", err)
		}

		// 5. All other restricted ranges MUST remain 100% blocked even when AllowTUNFakeIP == true.
		restrictedSamples := []string{
			"127.0.0.1",
			"127.0.0.2",
			"10.0.0.1",
			"172.16.0.1",
			"192.168.1.1",
			"169.254.169.254",
			"100.64.0.1",
			"0.0.0.1",
			"198.20.0.1", // outside 198.18.0.0/15 -> public, skip below; test 198.51.100.1 instead
			"::1",
			"fc00::1",
			"fd12:3456::1",
			"fe80::1",
			"::ffff:127.0.0.1",
			"::ffff:169.254.169.254",
			"::ffff:10.0.0.1",
		}
		for _, sample := range restrictedSamples {
			if sample == "198.20.0.1" {
				continue
			}
			addr := netip.MustParseAddr(sample)
			if err := g.validateDialIP("api.github.com", addr, "443", false, httpsMeta, true, true); !errors.Is(err, ErrSSRFBlocked) {
				t.Errorf("restricted IP %s must remain blocked with ErrSSRFBlocked, got %v", sample, err)
			}
		}

		// 6. Unlisted domain MUST be rejected with ErrDomainDenied before DNS/dial.
		unlistedReq, _ := http.NewRequest(http.MethodGet, "https://evil.example.com/", nil)
		if _, err := g.Client().Do(unlistedReq); !errors.Is(err, ErrDomainDenied) {
			t.Fatalf("unlisted domain must return ErrDomainDenied, got %v", err)
		}
	})
}

func TestSandboxNoDuplicateSSRFPrefixInHostHTTPRequest(t *testing.T) {
	t.Parallel()

	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "test.fakeip-err",
  "name": "FakeIP Error Check",
  "version": "1.0.0",
  "role": "source",
  "entry": "fakeip.js",
  "entry_lang": "js",
  "permissions": {
    "network": { "hosts": ["api.github.com"] }
  }
}
*/
export async function sync() {
  host.http.request({ url: "https://api.github.com/repos/owner/repo" });
  return { committed: 0 };
}
`
	manifest, err := ParseEmbeddedManifest([]byte(src))
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	approval, err := NewApprovalRecord(manifest, []byte(src), nil, time.Now())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}

	sb, err := NewSandbox(SandboxOptions{
		InstanceID:     "fakeip-err-inst",
		Manifest:       manifest,
		Source:         []byte(src),
		Approval:       approval,
		ProxyMode:      domain.NetworkProxyModeDirect,
		AllowTUNFakeIP: false,
		Resolver: staticResolver{
			"api.github.com": {{IP: net.ParseIP("198.18.0.81")}},
		},
	})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}
	defer sb.Close()

	_, err = sb.Call(context.Background(), "sync")
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked, got %v", err)
	}
	msg := err.Error()
	if strings.Count(msg, "ssrf_blocked:") != 1 {
		t.Fatalf("expected exactly one ssrf_blocked: prefix, got: %s", msg)
	}
	if strings.Contains(msg, "plugins: SSRF blocked:") {
		t.Fatalf("expected redundant 'plugins: SSRF blocked:' stripped from UI-facing message, got: %s", msg)
	}
	if !strings.Contains(msg, "通用设置 → 网络与代理") {
		t.Fatalf("expected Fake-IP Chinese guidance in sandbox error, got: %s", msg)
	}
}

func TestSystemProxyDetectorMacOSScutilExceptionsCacheAndEnvFallback(t *testing.T) {
	t.Parallel()

	sampleScutil := `
<dictionary> {
  ExceptionsList : <array> {
    0 : *.local
    1 : 169.254/16
    2 : localhost
    3 : 127.0.0.1
    4 : 10.0.0.0/8
    5 : 192.168.*
    6 : *internal.example
  }
  HTTPEnable : 1
  HTTPPort : 7890
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7891
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 7892
  SOCKSProxy : 127.0.0.1
}
`
	var reads atomic.Int32
	curTime := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	var timeMu sync.Mutex
	isDarwin := true

	detector := NewSystemProxyDetector(SystemProxyDetectorOptions{
		CacheTTL: 5 * time.Second,
		IsDarwin: &isDarwin,
		Now: func() time.Time {
			timeMu.Lock()
			defer timeMu.Unlock()
			return curTime
		},
		ReadScutil: func(_ context.Context) ([]byte, error) {
			reads.Add(1)
			return []byte(sampleScutil), nil
		},
		EnvLookup: func(string) string { return "" },
		EnvProxyFunc: func(*http.Request) (*url.URL, error) {
			return nil, nil
		},
	})

	reqHTTPS, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/a/b", nil)
	u, err := detector.ProxyForRequest(reqHTTPS)
	if err != nil || u == nil || u.String() != "http://127.0.0.1:7891" {
		t.Fatalf("HTTPS proxy = (%v, %v), want http://127.0.0.1:7891", u, err)
	}

	reqHTTP, _ := http.NewRequest(http.MethodGet, "http://feeds.example.com/rss", nil)
	u, err = detector.ProxyForRequest(reqHTTP)
	if err != nil || u == nil || u.String() != "http://127.0.0.1:7890" {
		t.Fatalf("HTTP proxy = (%v, %v), want http://127.0.0.1:7890", u, err)
	}

	// Verify TTL cache prevented a second scutil read.
	if got := reads.Load(); got != 1 {
		t.Fatalf("expected 1 cached scutil read, got %d", got)
	}

	// ExceptionsList entries must bypass proxy.
	bypassURLs := []string{
		"https://printer.local/status",
		"http://169.254.169.254/latest",
		"http://localhost:8080/hook",
		"http://127.0.0.1:9000/hook",
		"http://10.1.2.3/api",
		"http://192.168.1.50/api",
		"https://svc.internal.example/v1",
	}
	for _, raw := range bypassURLs {
		req, _ := http.NewRequest(http.MethodGet, raw, nil)
		got, err := detector.ProxyForRequest(req)
		if err != nil || got != nil {
			t.Errorf("ExceptionsList target %s expected bypass (nil, nil), got (%v, %v)", raw, got, err)
		}
	}

	// Advance past TTL -> re-reads scutil.
	timeMu.Lock()
	curTime = curTime.Add(6 * time.Second)
	timeMu.Unlock()
	if _, err := detector.ProxyForRequest(reqHTTPS); err != nil {
		t.Fatalf("ProxyForRequest after TTL: %v", err)
	}
	if got := reads.Load(); got != 2 {
		t.Fatalf("expected 2 scutil reads after TTL expiry, got %d", got)
	}

	// SOCKS-only macOS config falls back to socks5://.
	socksOnlyDetector := NewSystemProxyDetector(SystemProxyDetectorOptions{
		IsDarwin: &isDarwin,
		ReadScutil: func(_ context.Context) ([]byte, error) {
			return []byte(`<dictionary> {
  SOCKSEnable : 1
  SOCKSProxy : 127.0.0.1
  SOCKSPort : 1080
}`), nil
		},
		EnvProxyFunc: func(*http.Request) (*url.URL, error) { return nil, nil },
		EnvLookup:    func(string) string { return "" },
	})
	u, err = socksOnlyDetector.ProxyForRequest(reqHTTPS)
	if err != nil || u == nil || u.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("SOCKS-only proxy = (%v, %v), want socks5://127.0.0.1:1080", u, err)
	}

	// Disabled macOS proxy falls back to EnvProxyFunc / ALL_PROXY (respecting NO_PROXY).
	envMap := map[string]string{
		"ALL_PROXY": "socks5h://127.0.0.1:7897",
		"NO_PROXY":  "bypass.example.com,10.0.0.0/8",
	}
	envFallbackDetector := NewSystemProxyDetector(SystemProxyDetectorOptions{
		IsDarwin: &isDarwin,
		ReadScutil: func(_ context.Context) ([]byte, error) {
			return []byte(`<dictionary> { HTTPEnable : 0
  HTTPSEnable : 0
  SOCKSEnable : 0
}`), nil
		},
		EnvProxyFunc: func(*http.Request) (*url.URL, error) { return nil, nil },
		EnvLookup:    func(k string) string { return envMap[k] },
	})
	u, err = envFallbackDetector.ProxyForRequest(reqHTTPS)
	if err != nil || u == nil || u.String() != "socks5h://127.0.0.1:7897" {
		t.Fatalf("ALL_PROXY fallback = (%v, %v), want socks5h://127.0.0.1:7897", u, err)
	}
	reqNoProxy, _ := http.NewRequest(http.MethodGet, "https://bypass.example.com/x", nil)
	if u, err := envFallbackDetector.ProxyForRequest(reqNoProxy); err != nil || u != nil {
		t.Fatalf("NO_PROXY target expected bypass, got (%v, %v)", u, err)
	}

	// Non-macOS skips scutil and uses environment proxy.
	notDarwin := false
	nonMacReads := 0
	nonMacDetector := NewSystemProxyDetector(SystemProxyDetectorOptions{
		IsDarwin: &notDarwin,
		ReadScutil: func(_ context.Context) ([]byte, error) {
			nonMacReads++
			return nil, errors.New("should not call scutil on non-darwin")
		},
		EnvProxyFunc: func(*http.Request) (*url.URL, error) {
			return url.Parse("http://proxy.corp.local:3128")
		},
	})
	u, err = nonMacDetector.ProxyForRequest(reqHTTPS)
	if err != nil || u == nil || u.String() != "http://proxy.corp.local:3128" || nonMacReads != 0 {
		t.Fatalf("non-macOS proxy = (%v, %v, scutilReads=%d)", u, err, nonMacReads)
	}
}

func TestSystemProxyDetectorAllProxyRespectsStdlibNoProxyMatrix(t *testing.T) {
	t.Parallel()
	notDarwin := false

	// Exact R3 scenario: HTTPS_PROXY + ALL_PROXY + NO_PROXY=example.org -> api.example.org MUST go direct.
	t.Run("https_proxy_with_all_proxy_and_no_proxy_subdomain", func(t *testing.T) {
		env := map[string]string{
			"HTTPS_PROXY": "http://proxy.example:8080",
			"ALL_PROXY":   "socks5://proxy.example:8888",
			"NO_PROXY":    "example.org",
		}
		stdProxyFn := (&httpproxy.Config{
			HTTPProxy:  env["HTTP_PROXY"],
			HTTPSProxy: env["HTTPS_PROXY"],
			NoProxy:    env["NO_PROXY"],
		}).ProxyFunc()
		detector := NewSystemProxyDetector(SystemProxyDetectorOptions{
			IsDarwin:  &notDarwin,
			EnvLookup: func(k string) string { return env[k] },
			EnvProxyFunc: func(req *http.Request) (*url.URL, error) {
				return stdProxyFn(req.URL)
			},
		})

		for _, directURL := range []string{
			"https://example.org/repos",
			"https://api.example.org/repos",
			"https://a.b.example.org/repos",
		} {
			req, _ := http.NewRequest(http.MethodGet, directURL, nil)
			got, err := detector.ProxyForRequest(req)
			if err != nil || got != nil {
				t.Errorf("target %s expected direct (nil, nil), got (%v, %v)", directURL, got, err)
			}
		}

		// Non-matching HTTPS domain still prefers HTTPS_PROXY over ALL_PROXY.
		reqOther, _ := http.NewRequest(http.MethodGet, "https://notexample.org/repos", nil)
		got, err := detector.ProxyForRequest(reqOther)
		if err != nil || got == nil || got.String() != "http://proxy.example:8080" {
			t.Fatalf("notexample.org proxy = (%v, %v), want http://proxy.example:8080", got, err)
		}

		// Plain HTTP request (HTTP_PROXY unset, not excluded by NO_PROXY) falls back to ALL_PROXY.
		reqHTTP, _ := http.NewRequest(http.MethodGet, "http://notexample.org/repos", nil)
		got, err = detector.ProxyForRequest(reqHTTP)
		if err != nil || got == nil || got.String() != "socks5://proxy.example:8888" {
			t.Fatalf("http notexample.org proxy = (%v, %v), want socks5://proxy.example:8888", got, err)
		}
	})

	// Go 1.27.3 stdlib http.ProxyFromEnvironment prioritizes uppercase NO_PROXY over lowercase
	// no_proxy. When both are set alongside HTTPS_PROXY + ALL_PROXY, ALL_PROXY fallback must follow
	// the same uppercase-first precedence so https://api.example.org goes direct.
	t.Run("uppercase_NO_PROXY_precedence_over_lowercase_no_proxy", func(t *testing.T) {
		env := map[string]string{
			"HTTPS_PROXY": "http://proxy.example:8080",
			"ALL_PROXY":   "socks5://proxy.example:8888",
			"NO_PROXY":    "example.org",
			"no_proxy":    "elsewhere.example",
		}
		// Mirror Go 1.27.3 net/http.ProxyFromEnvironment uppercase-first lookup.
		getUpperFirst := func(upper, lower string) string {
			if v := env[upper]; v != "" {
				return v
			}
			return env[lower]
		}
		stdProxyFn := (&httpproxy.Config{
			HTTPProxy:  getUpperFirst("HTTP_PROXY", "http_proxy"),
			HTTPSProxy: getUpperFirst("HTTPS_PROXY", "https_proxy"),
			NoProxy:    getUpperFirst("NO_PROXY", "no_proxy"),
		}).ProxyFunc()
		detector := NewSystemProxyDetector(SystemProxyDetectorOptions{
			IsDarwin:  &notDarwin,
			EnvLookup: func(k string) string { return env[k] },
			EnvProxyFunc: func(req *http.Request) (*url.URL, error) {
				return stdProxyFn(req.URL)
			},
		})

		reqDirect, _ := http.NewRequest(http.MethodGet, "https://api.example.org/repos", nil)
		got, err := detector.ProxyForRequest(reqDirect)
		if err != nil || got != nil {
			t.Fatalf("https://api.example.org expected direct (nil, nil) matching uppercase NO_PROXY, got (%v, %v)", got, err)
		}

		// Lowercase no_proxy is shadowed by non-empty NO_PROXY, so elsewhere.example uses HTTPS_PROXY.
		reqShadowed, _ := http.NewRequest(http.MethodGet, "https://api.elsewhere.example/repos", nil)
		got, err = detector.ProxyForRequest(reqShadowed)
		if err != nil || got == nil || got.String() != "http://proxy.example:8080" {
			t.Fatalf("https://api.elsewhere.example expected HTTPS_PROXY, got (%v, %v)", got, err)
		}
	})

	// Full NO_PROXY matrix for ALL_PROXY fallback matching Go stdlib httpproxy semantics.
	cases := []struct {
		name       string
		noProxy    string
		targetURL  string
		wantBypass bool
	}{
		{"bare_domain_matches_exact", "example.org", "https://example.org/a", true},
		{"bare_domain_matches_subdomain", "example.org", "https://api.example.org/a", true},
		{"bare_domain_matches_deep_subdomain", "example.org", "https://v2.api.example.org/a", true},
		{"bare_domain_does_not_match_suffix_collision", "example.org", "https://notexample.org/a", false},
		{"leading_dot_matches_subdomain", ".example.org", "https://api.example.org/a", true},
		{"leading_dot_does_not_match_bare_domain", ".example.org", "https://example.org/a", false},
		{"wildcard_dot_matches_subdomain", "*.example.org", "https://api.example.org/a", true},
		{"wildcard_dot_does_not_match_bare_domain", "*.example.org", "https://example.org/a", false},
		{"domain_with_port_matches_default_443", "example.org:443", "https://api.example.org/a", true},
		{"domain_with_port_rejects_other_port", "example.org:443", "http://api.example.org/a", false},
		{"domain_with_port_rejects_explicit_8443", "example.org:443", "https://api.example.org:8443/a", false},
		{"cidr_matches_ip", "10.0.0.0/8", "http://10.1.2.3/a", true},
		{"cidr_does_not_match_other_ip", "10.0.0.0/8", "http://11.1.2.3/a", false},
		{"ip_with_port_matches", "192.168.1.5:8080", "http://192.168.1.5:8080/a", true},
		{"ip_with_port_rejects_other_port", "192.168.1.5:8080", "http://192.168.1.5:9090/a", false},
		{"star_matches_all", "*", "https://api.github.com/a", true},
		{"idna_unicode_no_proxy_matches_punycode_target", "bücher.example", "https://api.xn--bcher-kva.example/a", true},
		{"idna_punycode_no_proxy_matches_unicode_target", "xn--bcher-kva.example", "https://api.bücher.example/a", true},
		{"ipv4_mapped_ipv6_cidr_matches_ipv4_target", "::ffff:192.0.2.0/120", "https://192.0.2.3/a", true},
		{"bracketed_ipv6_no_proxy_uses_proxy_like_stdlib", "[2001:db8::1]", "https://[2001:db8::1]/a", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const allProxy = "socks5://127.0.0.1:8888"
			env := map[string]string{
				"ALL_PROXY": allProxy,
				"NO_PROXY":  tc.noProxy,
			}
			detector := NewSystemProxyDetector(SystemProxyDetectorOptions{
				IsDarwin:     &notDarwin,
				EnvLookup:    func(k string) string { return env[k] },
				EnvProxyFunc: func(*http.Request) (*url.URL, error) { return nil, nil },
			})
			req, err := http.NewRequest(http.MethodGet, tc.targetURL, nil)
			if err != nil {
				t.Fatalf("http.NewRequest(%s): %v", tc.targetURL, err)
			}
			got, err := detector.ProxyForRequest(req)
			if err != nil {
				t.Fatalf("ProxyForRequest(%s): %v", tc.targetURL, err)
			}
			wantStd, stdErr := (&httpproxy.Config{
				HTTPProxy:  allProxy,
				HTTPSProxy: allProxy,
				NoProxy:    tc.noProxy,
			}).ProxyFunc()(req.URL)
			if stdErr != nil {
				t.Fatalf("httpproxy.Config.ProxyFunc(%s): %v", tc.targetURL, stdErr)
			}
			gotStr := ""
			if got != nil {
				gotStr = got.String()
			}
			wantStdStr := ""
			if wantStd != nil {
				wantStdStr = wantStd.String()
			}
			if gotStr != wantStdStr {
				t.Fatalf("NO_PROXY=%q target=%s diverged from stdlib httpproxy: got=%q stdlib=%q", tc.noProxy, tc.targetURL, gotStr, wantStdStr)
			}
			if tc.wantBypass && got != nil {
				t.Fatalf("NO_PROXY=%q target=%s expected bypass (nil), got %v", tc.noProxy, tc.targetURL, got)
			}
			if !tc.wantBypass && gotStr != allProxy {
				t.Fatalf("NO_PROXY=%q target=%s expected ALL_PROXY %q, got %q", tc.noProxy, tc.targetURL, allProxy, gotStr)
			}
		})
	}
}

func TestSystemProxyDetectorInvalidatePreventsStaleScutilOverwrite(t *testing.T) {
	t.Parallel()

	isDarwin := true
	oldScutil := `<dictionary> {
  HTTPSEnable : 1
  HTTPSProxy : 127.0.0.1
  HTTPSPort : 1111
}`
	newScutil := `<dictionary> {
  HTTPSEnable : 1
  HTTPSProxy : 127.0.0.1
  HTTPSPort : 9999
}`

	var callNum atomic.Int32
	reader1Entered := make(chan struct{})
	releaseReader1 := make(chan struct{})

	detector := NewSystemProxyDetector(SystemProxyDetectorOptions{
		CacheTTL: 30 * time.Second,
		IsDarwin: &isDarwin,
		ReadScutil: func(_ context.Context) ([]byte, error) {
			n := callNum.Add(1)
			if n == 1 {
				close(reader1Entered)
				<-releaseReader1
				return []byte(oldScutil), nil
			}
			return []byte(newScutil), nil
		},
		EnvProxyFunc: func(*http.Request) (*url.URL, error) { return nil, nil },
		EnvLookup:    func(string) string { return "" },
	})

	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/a/b", nil)

	// 1. Reader 1 starts and pauses inside slow scutil read.
	r1Done := make(chan *url.URL, 1)
	go func() {
		u, _ := detector.ProxyForRequest(req)
		r1Done <- u
	}()
	<-reader1Entered

	// 2. Invalidate() bumps cacheGen before Reader 1 returns.
	detector.Invalidate()

	// 3. Reader 2 reads new config (9999) and caches it.
	u2, err := detector.ProxyForRequest(req)
	if err != nil || u2 == nil || u2.String() != "http://127.0.0.1:9999" {
		t.Fatalf("Reader 2 proxy = (%v, %v), want http://127.0.0.1:9999", u2, err)
	}

	// 4. Release stale Reader 1; its old result (1111) MUST NOT overwrite the newer cache (9999).
	close(releaseReader1)
	<-r1Done

	// 5. Reader 3 MUST observe cached new config (9999) without invoking scutil a 3rd time.
	u3, err := detector.ProxyForRequest(req)
	if err != nil || u3 == nil || u3.String() != "http://127.0.0.1:9999" {
		t.Fatalf("Reader 3 after stale Reader 1 completion = (%v, %v), want http://127.0.0.1:9999", u3, err)
	}
	if gotCalls := callNum.Load(); gotCalls != 2 {
		t.Fatalf("expected exactly 2 scutil reads (cached new config preserved), got %d", gotCalls)
	}
}

func TestNetworkGuardManualHTTPAndSOCKS5ProxiesAndSecurityInvariants(t *testing.T) {
	t.Parallel()

	secretVal := "ghp_proxy_test_secret_987654321"

	// 1. Local HTTP proxy server that records target requests and echoes headers/body.
	var httpProxyHits atomic.Int32
	var lastAuthHeader atomic.Value
	httpProxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpProxyHits.Add(1)
		lastAuthHeader.Store(r.Header.Get("Authorization"))
		if r.URL.Path == "/redirect-secret" {
			http.Redirect(w, r, "http://api.example.test/leaked", http.StatusFound)
			return
		}
		if r.URL.Path == "/echo-secret" {
			w.Header().Set("X-Echo", secretVal)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("proxied:" + r.Host + ":" + secretVal))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("http-proxy-ok:" + r.Host + r.URL.Path))
	}))
	defer httpProxySrv.Close()

	// 2. Local loopback target server that MUST bypass proxy.
	var loopbackHits atomic.Int32
	loopbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopbackHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("loopback-direct-ok"))
	}))
	defer loopbackSrv.Close()
	loopURL, _ := url.Parse(loopbackSrv.URL)

	redactor := NewRedactor(secretVal)
	guard, err := NewNetworkGuard(NetworkPolicy{
		InstanceID:           "proxy-sec-inst",
		AllowedHosts:         []string{"api.example.test", "169.254.169.254", loopURL.Hostname()},
		AllowPublicRedirects: false,
		AllowLoopbackConfig:  true,
		AllowedLoopbackAddrs: []string{loopURL.Host},
		DeclaredSecrets:      []string{"api_token"},
		AuthBindings: []AuthBinding{
			{
				SecretRef:      "api_token",
				Scheme:         "http",
				Host:           "api.example.test",
				Port:           "80",
				Methods:        []string{"GET"},
				ExactPaths:     []string{"/auth-ok", "/redirect-secret"},
				HeaderName:     "Authorization",
				HeaderTemplate: "Bearer {{secret}}",
			},
		},
		SecretProvider: MapSecretProvider{"api_token": secretVal},
		Redactor:       redactor,
		ProxyMode:      domain.NetworkProxyModeManual,
		ProxyURL:       httpProxySrv.URL,
	})
	if err != nil {
		t.Fatalf("NewNetworkGuard(manual HTTP proxy): %v", err)
	}
	defer guard.CloseIdleConnections()

	// 2a. Allowed host routes through manual HTTP proxy on 127.0.0.1:<port> with 5-tuple auth injected.
	reqAuth, _ := http.NewRequest(http.MethodGet, "http://api.example.test/auth-ok", nil)
	resp, err := guard.Client().Do(reqAuth)
	if err != nil {
		t.Fatalf("proxied request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), "http-proxy-ok:api.example.test/auth-ok") {
		t.Fatalf("unexpected proxied body: %q", string(body))
	}
	if gotAuth, _ := lastAuthHeader.Load().(string); gotAuth != "Bearer "+secretVal {
		t.Fatalf("expected 5-tuple Authorization injected through proxy, got %q", gotAuth)
	}

	// 2b. Non-matching path does NOT inject credentials through proxy, and response secret is redacted.
	lastAuthHeader.Store("")
	reqNoAuth, _ := http.NewRequest(http.MethodGet, "http://api.example.test/echo-secret", nil)
	resp, err = guard.Client().Do(reqNoAuth)
	if err != nil {
		t.Fatalf("proxied echo request failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if gotAuth, _ := lastAuthHeader.Load().(string); gotAuth != "" {
		t.Fatalf("non-matching path must NOT receive credentials, got %q", gotAuth)
	}
	if strings.Contains(string(body), secretVal) || strings.Contains(resp.Header.Get("X-Echo"), secretVal) {
		t.Fatalf("secret leaked in proxied response! body=%q header=%q", string(body), resp.Header.Get("X-Echo"))
	}

	// 2c. Credentialed redirect MUST still be blocked in proxy mode.
	hitsBeforeRedirect := httpProxyHits.Load()
	reqRedir, _ := http.NewRequest(http.MethodGet, "http://api.example.test/redirect-secret", nil)
	if _, err := guard.Client().Do(reqRedir); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked on credentialed proxied redirect, got %v", err)
	}
	if httpProxyHits.Load() != hitsBeforeRedirect+1 {
		t.Fatalf("redirect target must NOT be followed in proxy mode (hits=%d, want %d)", httpProxyHits.Load(), hitsBeforeRedirect+1)
	}

	// 2d. Disallowed domain MUST be blocked before reaching proxy (0 proxy hits).
	hitsBeforeDenied := httpProxyHits.Load()
	reqDenied, _ := http.NewRequest(http.MethodGet, "http://forbidden.example.test/data", nil)
	if _, err := guard.Client().Do(reqDenied); !errors.Is(err, ErrDomainDenied) {
		t.Fatalf("expected ErrDomainDenied, got %v", err)
	}
	if httpProxyHits.Load() != hitsBeforeDenied {
		t.Fatalf("disallowed domain must never hit proxy")
	}

	// 2e. Raw restricted IP literal (cloud metadata 169.254.169.254) MUST bypass proxy & fail SSRF (0 proxy hits).
	hitsBeforeMeta := httpProxyHits.Load()
	reqMeta, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data", nil)
	if _, err := guard.Client().Do(reqMeta); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("raw metadata IP in proxy mode must return ErrSSRFBlocked, got %v", err)
	}
	if httpProxyHits.Load() != hitsBeforeMeta {
		t.Fatalf("raw metadata IP must never hit proxy")
	}

	// 2f. Approved loopback target MUST bypass proxy completely and hit local server directly.
	hitsBeforeLoop := httpProxyHits.Load()
	reqLoop, _ := http.NewRequest(http.MethodGet, loopbackSrv.URL+"/hook", nil)
	resp, err = guard.Client().Do(reqLoop)
	if err != nil {
		t.Fatalf("loopback direct request failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "loopback-direct-ok" {
		t.Fatalf("unexpected loopback body: %q", string(body))
	}
	if loopbackHits.Load() != 1 || httpProxyHits.Load() != hitsBeforeLoop {
		t.Fatalf("loopback target must bypass proxy (loopbackHits=%d, proxyDelta=%d)", loopbackHits.Load(), httpProxyHits.Load()-hitsBeforeLoop)
	}

	// 3. Real local SOCKS5 proxy test (RFC 1928 no-auth CONNECT forwarding to local upstream).
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("socks5-upstream-ok:" + r.URL.Path))
	}))
	defer upstream.Close()
	upURL, _ := url.Parse(upstream.URL)

	socksAddr, socksHits, closeSocks := startTestSOCKS5Proxy(t, upURL.Host)
	defer closeSocks()

	socksGuard, err := NewNetworkGuard(NetworkPolicy{
		InstanceID:   "socks-inst",
		AllowedHosts: []string{"api.socks.test"},
		ProxyMode:    domain.NetworkProxyModeManual,
		ProxyURL:     "socks5://" + socksAddr,
	})
	if err != nil {
		t.Fatalf("NewNetworkGuard(socks5): %v", err)
	}
	defer socksGuard.CloseIdleConnections()

	reqSocks, _ := http.NewRequest(http.MethodGet, "http://api.socks.test/v1/items", nil)
	resp, err = socksGuard.Client().Do(reqSocks)
	if err != nil {
		t.Fatalf("SOCKS5 proxied request failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "socks5-upstream-ok:/v1/items" {
		t.Fatalf("unexpected SOCKS5 body: %q", string(body))
	}
	if socksHits.Load() != 1 {
		t.Fatalf("expected 1 SOCKS5 proxy hit, got %d", socksHits.Load())
	}

	// 4. Env/system proxy URL with userinfo MUST be scrubbed in diagnostics and returned errors.
	proxyPass := "ultra-secret-proxy-pass-xyz"
	notDarwin := false
	userinfoDetector := NewSystemProxyDetector(SystemProxyDetectorOptions{
		IsDarwin: &notDarwin,
		EnvProxyFunc: func(*http.Request) (*url.URL, error) {
			return url.Parse("http://proxyuser:" + proxyPass + "@127.0.0.1:1")
		},
	})
	leakGuard, err := NewNetworkGuard(NetworkPolicy{
		InstanceID:          "userinfo-scrub-inst",
		AllowedHosts:        []string{"api.example.test"},
		ProxyMode:           domain.NetworkProxyModeSystem,
		SystemProxyDetector: userinfoDetector,
		DialTimeout:         500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNetworkGuard(userinfo): %v", err)
	}
	reqLeak, _ := http.NewRequest(http.MethodGet, "http://api.example.test/ping", nil)
	_, err = leakGuard.Client().Do(reqLeak)
	if err == nil {
		t.Fatalf("expected connection error to dead proxy port")
	}
	if strings.Contains(err.Error(), proxyPass) || strings.Contains(err.Error(), "proxyuser:") {
		t.Fatalf("proxy userinfo leaked in error: %s", err.Error())
	}
	for _, d := range leakGuard.Diagnostics().Snapshot() {
		if strings.Contains(d.Message, proxyPass) || strings.Contains(d.Message, "proxyuser:") {
			t.Fatalf("proxy userinfo leaked in diagnostic: %+v", d)
		}
	}
}

// startTestSOCKS5Proxy starts a minimal pure-Go RFC 1928 SOCKS5 server (no-auth CONNECT)
// that forwards every CONNECT destination to fixedBackendAddr for hermetic unit testing.
func startTestSOCKS5Proxy(t *testing.T, fixedBackendAddr string) (string, *atomic.Int32, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}
	var hits atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleTestSOCKS5Conn(conn, fixedBackendAddr, &hits)
		}
	}()
	return ln.Addr().String(), &hits, func() { _ = ln.Close() }
}

func handleTestSOCKS5Conn(conn net.Conn, backendAddr string, hits *atomic.Int32) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)

	// Method negotiation: VER, NMETHODS, METHODS...
	header := make([]byte, 2)
	if _, err := io.ReadFull(br, header); err != nil || header[0] != 0x05 {
		return
	}
	methods := make([]byte, int(header[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	_, _ = conn.Write([]byte{0x05, 0x00}) // NO AUTH

	// CONNECT request: VER, CMD, RSV, ATYP, DST.ADDR, DST.PORT
	reqHdr := make([]byte, 4)
	if _, err := io.ReadFull(br, reqHdr); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
		return
	}
	switch reqHdr[3] {
	case 0x01: // IPv4
		buf := make([]byte, 4+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
	case 0x03: // DOMAINNAME
		l, err := br.ReadByte()
		if err != nil {
			return
		}
		buf := make([]byte, int(l)+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
	case 0x04: // IPv6
		buf := make([]byte, 16+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
	default:
		return
	}

	upstream, err := net.DialTimeout("tcp", backendAddr, 2*time.Second)
	if err != nil {
		_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = upstream.Close() }()
	hits.Add(1)

	reply := make([]byte, 10)
	reply[0] = 0x05
	reply[1] = 0x00
	reply[3] = 0x01
	binary.BigEndian.PutUint16(reply[8:10], 0)
	if _, err := conn.Write(reply); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, br)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(conn, upstream)
		done <- struct{}{}
	}()
	<-done
}
