package plugins

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultSystemProxyCacheTTL = 5 * time.Second
	defaultScutilTimeout       = 1 * time.Second
)

// SystemProxyReader reads raw macOS `scutil --proxy` output (injectable for deterministic tests).
type SystemProxyReader func(ctx context.Context) ([]byte, error)

// SystemProxyConfig holds parsed macOS `scutil --proxy` values.
type SystemProxyConfig struct {
	HTTPProxy      string
	HTTPSProxy     string
	SOCKSProxy     string
	ExceptionsList []string
}

// HasAnyProxy reports whether at least one system proxy endpoint is enabled.
func (c SystemProxyConfig) HasAnyProxy() bool {
	return c.HTTPProxy != "" || c.HTTPSProxy != "" || c.SOCKSProxy != ""
}

// SystemProxyDetectorOptions configures a SystemProxyDetector (all fields optional).
type SystemProxyDetectorOptions struct {
	CacheTTL       time.Duration
	CommandTimeout time.Duration
	Now            func() time.Time
	IsDarwin       *bool
	ReadScutil     SystemProxyReader
	EnvLookup      func(string) string
	EnvProxyFunc   func(*http.Request) (*url.URL, error)
}

// SystemProxyDetector detects the active system proxy in pure Go (CGO_ENABLED=0):
//   - On macOS, parses `scutil --proxy` with a short timeout and short TTL cache.
//   - When no macOS system proxy is enabled (or on non-macOS), falls back to environment proxy
//     variables (`HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY` / `NO_PROXY`).
type SystemProxyDetector struct {
	mu           sync.Mutex
	cacheTTL     time.Duration
	cmdTimeout   time.Duration
	now          func() time.Time
	isDarwin     bool
	readScutil   SystemProxyReader
	envLookup    func(string) string
	envProxyFunc func(*http.Request) (*url.URL, error)

	hasCached  bool
	cacheGen   uint64
	cachedAt   time.Time
	cachedConf SystemProxyConfig
}

// NewSystemProxyDetector builds a SystemProxyDetector with safe pure-Go defaults.
func NewSystemProxyDetector(opts SystemProxyDetectorOptions) *SystemProxyDetector {
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = defaultSystemProxyCacheTTL
	}
	timeout := opts.CommandTimeout
	if timeout <= 0 {
		timeout = defaultScutilTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	isDarwin := runtime.GOOS == "darwin"
	if opts.IsDarwin != nil {
		isDarwin = *opts.IsDarwin
	}
	readScutil := opts.ReadScutil
	if readScutil == nil {
		readScutil = readMacOSScutilProxy
	}
	envLookup := opts.EnvLookup
	if envLookup == nil {
		envLookup = os.Getenv
	}
	d := &SystemProxyDetector{
		cacheTTL:     ttl,
		cmdTimeout:   timeout,
		now:          nowFn,
		isDarwin:     isDarwin,
		readScutil:   readScutil,
		envLookup:    envLookup,
		envProxyFunc: opts.EnvProxyFunc,
	}
	return d
}

// Invalidate clears the cached `scutil --proxy` snapshot and bumps cacheGen so any older
// in-flight scutil read cannot overwrite newer cache entries upon completion.
func (d *SystemProxyDetector) Invalidate() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.cacheGen++
	d.hasCached = false
	d.cachedConf = SystemProxyConfig{}
	d.mu.Unlock()
}

// ProxyForRequest resolves the effective upstream proxy URL for req, or (nil, nil) for direct.
// Loopback destinations MUST be bypassed by callers (and are also respected via exceptions/NO_PROXY).
func (d *SystemProxyDetector) ProxyForRequest(req *http.Request) (*url.URL, error) {
	if d == nil || req == nil || req.URL == nil {
		return nil, nil
	}
	scheme := strings.ToLower(req.URL.Scheme)
	host := strings.ToLower(req.URL.Hostname())
	port := effectiveURLPort(req.URL)
	if host == "" {
		return nil, nil
	}

	if d.isDarwin {
		cfg, ok := d.loadMacOSSystemProxy(req.Context())
		if ok && cfg.HasAnyProxy() {
			if matchesProxyExceptions(host, port, cfg.ExceptionsList) {
				return nil, nil
			}
			var rawProxy string
			switch scheme {
			case "https":
				if cfg.HTTPSProxy != "" {
					rawProxy = cfg.HTTPSProxy
				} else if cfg.SOCKSProxy != "" {
					rawProxy = cfg.SOCKSProxy
				}
			case "http":
				if cfg.HTTPProxy != "" {
					rawProxy = cfg.HTTPProxy
				} else if cfg.SOCKSProxy != "" {
					rawProxy = cfg.SOCKSProxy
				}
			default:
				rawProxy = cfg.SOCKSProxy
			}
			if rawProxy != "" {
				return parseResolvedProxyURL(rawProxy)
			}
			// macOS proxy is enabled for another scheme (e.g. only HTTP enabled for an HTTPS request);
			// fall through to environment fallback if present.
		}
	}

	return d.proxyFromEnv(req)
}

func (d *SystemProxyDetector) loadMacOSSystemProxy(reqCtx context.Context) (SystemProxyConfig, bool) {
	now := d.now()
	d.mu.Lock()
	if d.hasCached && now.Sub(d.cachedAt) < d.cacheTTL {
		cfg := d.cachedConf
		d.mu.Unlock()
		return cfg, true
	}
	startGen := d.cacheGen
	d.mu.Unlock()

	baseCtx := reqCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(baseCtx, d.cmdTimeout)
	defer cancel()

	out, err := d.readScutil(cmdCtx)
	if err != nil {
		// On transient scutil error fall back to env without poisoning cache.
		return SystemProxyConfig{}, false
	}
	cfg := ParseScutilProxyOutput(out)

	d.mu.Lock()
	if d.cacheGen == startGen {
		d.cachedConf = cfg
		d.cachedAt = d.now()
		d.hasCached = true
	}
	d.mu.Unlock()
	return cfg, true
}

func (d *SystemProxyDetector) proxyFromEnv(req *http.Request) (*url.URL, error) {
	if d.envProxyFunc != nil {
		u, err := d.envProxyFunc(req)
		if err != nil || u != nil {
			return u, err
		}
	} else {
		u, err := http.ProxyFromEnvironment(req)
		if err != nil || u != nil {
			return u, err
		}
	}

	// Fallback to ALL_PROXY / all_proxy (respecting NO_PROXY / no_proxy with Go stdlib httpproxy
	// semantics) when standard HTTP_PROXY / HTTPS_PROXY did not match.
	allProxy := strings.TrimSpace(d.getEnvCaseInsensitive("ALL_PROXY"))
	if allProxy == "" {
		return nil, nil
	}
	noProxy := d.getEnvCaseInsensitive("NO_PROXY")
	host := strings.ToLower(req.URL.Hostname())
	port := effectiveURLPort(req.URL)
	if host == "localhost" || isLoopbackHost(strings.TrimSuffix(host, ".")) {
		return nil, nil
	}
	if noProxy != "" && matchesEnvNoProxy(host, port, noProxy) {
		return nil, nil
	}
	return parseResolvedProxyURL(allProxy)
}

func (d *SystemProxyDetector) getEnvCaseInsensitive(upperKey string) string {
	if v := d.envLookup(upperKey); v != "" {
		return v
	}
	return d.envLookup(strings.ToLower(upperKey))
}

func readMacOSScutilProxy(ctx context.Context) ([]byte, error) {
	scutilPath := "/usr/sbin/scutil"
	if _, err := os.Stat(scutilPath); err != nil {
		scutilPath = "scutil"
	}
	cmd := exec.CommandContext(ctx, scutilPath, "--proxy")
	return cmd.Output()
}

// ParseScutilProxyOutput parses the `<dictionary> { ... }` output of macOS `scutil --proxy`.
func ParseScutilProxyOutput(raw []byte) SystemProxyConfig {
	var (
		httpEnable, httpsEnable, socksEnable bool
		httpHost, httpsHost, socksHost       string
		httpPort, httpsPort, socksPort       string
		exceptions                           []string
		inExceptionsArray                    bool
	)

	lines := strings.Split(string(raw), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if inExceptionsArray {
			if trimmed == "}" {
				inExceptionsArray = false
				continue
			}
			if _, val, ok := strings.Cut(trimmed, ":"); ok {
				entry := strings.TrimSpace(val)
				if entry != "" {
					exceptions = append(exceptions, entry)
				}
			}
			continue
		}

		if strings.HasPrefix(trimmed, "ExceptionsList") && strings.Contains(trimmed, "<array>") && strings.Contains(trimmed, "{") {
			inExceptionsArray = true
			continue
		}

		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "HTTPEnable":
			httpEnable = val == "1"
		case "HTTPProxy":
			httpHost = val
		case "HTTPPort":
			httpPort = val
		case "HTTPSEnable":
			httpsEnable = val == "1"
		case "HTTPSProxy":
			httpsHost = val
		case "HTTPSPort":
			httpsPort = val
		case "SOCKSEnable":
			socksEnable = val == "1"
		case "SOCKSProxy":
			socksHost = val
		case "SOCKSPort":
			socksPort = val
		}
	}

	var cfg SystemProxyConfig
	cfg.ExceptionsList = exceptions
	if httpEnable {
		cfg.HTTPProxy = formatScutilProxyEndpoint("http", httpHost, httpPort)
	}
	if httpsEnable {
		// macOS HTTPSProxy is an HTTP CONNECT proxy unless the configured value explicitly specifies https://.
		cfg.HTTPSProxy = formatScutilProxyEndpoint("http", httpsHost, httpsPort)
	}
	if socksEnable {
		cfg.SOCKSProxy = formatScutilProxyEndpoint("socks5", socksHost, socksPort)
	}
	return cfg
}

func formatScutilProxyEndpoint(defaultScheme, rawHost, rawPort string) string {
	host := strings.TrimSpace(rawHost)
	port := strings.TrimSpace(rawPort)
	if host == "" {
		return ""
	}
	if strings.Contains(host, "://") {
		if u, err := url.Parse(host); err == nil && u.Hostname() != "" {
			if u.Port() == "" && isValidPortString(port) {
				u.Host = net.JoinHostPort(u.Hostname(), port)
			}
			if u.Port() != "" {
				return u.String()
			}
		}
		return ""
	}
	if !isValidPortString(port) {
		return ""
	}
	return fmt.Sprintf("%s://%s", defaultScheme, net.JoinHostPort(host, port))
}

func isValidPortString(p string) bool {
	if p == "" {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

func parseResolvedProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL: %s", ScrubURLUserinfo(err.Error()))
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
		u.Scheme = scheme
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("proxy URL missing host")
	}
	return u, nil
}

// matchesEnvNoProxy implements Go standard library httpproxy.Config / http.ProxyFromEnvironment
// NO_PROXY matching semantics independently of macOS scutil ExceptionsList:
//   - "*" matches all targets
//   - CIDR (e.g. "10.0.0.0/8", "fe80::/10") matches target IP literals
//   - IP or IP:port matches exact IP (and port if specified)
//   - "example.org" or "example.org:443" matches "example.org" AND all subdomains ("api.example.org")
//   - ".example.org" or "*.example.org" (with optional :port) matches subdomains ("api.example.org")
func matchesEnvNoProxy(host, port, noProxy string) bool {
	if strings.TrimSpace(noProxy) == "" {
		return false
	}
	normHost := strings.ToLower(strings.TrimSpace(host))
	if normHost == "" {
		return false
	}
	hostIP, hostIsIP := parseAddrUnmapped(normHost)

	for _, rawEntry := range strings.Split(noProxy, ",") {
		p := strings.ToLower(strings.TrimSpace(rawEntry))
		if p == "" {
			continue
		}
		if p == "*" {
			return true
		}

		// Standard CIDR match.
		if prefix, err := netip.ParsePrefix(p); err == nil {
			if hostIsIP && prefix.Contains(hostIP) {
				return true
			}
			continue
		}

		// Optional host:port splitting (IPv4:port, [IPv6]:port, domain:port).
		pHost := p
		pPort := ""
		if h, pt, err := net.SplitHostPort(p); err == nil {
			if h == "" {
				continue
			}
			pHost = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
			pPort = pt
		} else {
			pHost = strings.TrimSuffix(strings.TrimPrefix(p, "["), "]")
		}
		if pHost == "" {
			continue
		}

		// Exact IP / IP:port match.
		if entryIP, ok := parseAddrUnmapped(pHost); ok {
			if hostIsIP && entryIP == hostIP && (pPort == "" || pPort == port) {
				return true
			}
			continue
		}

		// Domain match (never matches IP literals, mirroring Go stdlib httpproxy domainMatch).
		if hostIsIP {
			continue
		}
		if strings.HasPrefix(pHost, "*.") {
			pHost = pHost[1:]
		}
		matchExact := false
		if !strings.HasPrefix(pHost, ".") {
			matchExact = true
			pHost = "." + pHost
		}
		if (strings.HasSuffix(normHost, pHost) || (matchExact && normHost == pHost[1:])) &&
			(pPort == "" || pPort == port) {
			return true
		}
	}
	return false
}

func matchesProxyExceptions(host, port string, exceptions []string) bool {
	normHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if normHost == "" {
		return false
	}
	hostIP, hostIsIP := parseAddrUnmapped(normHost)

	for _, rawEntry := range exceptions {
		entry := strings.ToLower(strings.TrimSpace(rawEntry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}

		// Check CIDR / macOS short IPv4 CIDR (e.g., 169.254/16, 10/8, 192.168.0.0/16, fe80::/10).
		if strings.Contains(entry, "/") {
			if prefix, ok := parseFlexibleCIDR(entry); ok && hostIsIP && prefix.Contains(hostIP) {
				return true
			}
			continue
		}

		// Optional host:port matching (avoid confusing bare IPv6 addresses like "::1" with host:port).
		entryHost := entry
		entryPort := ""
		if h, p, err := net.SplitHostPort(entry); err == nil {
			entryHost = strings.TrimSuffix(strings.ToLower(h), ".")
			entryPort = p
		} else {
			entryHost = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(entry, "["), "]"), ".")
		}
		if entryPort != "" && entryPort != port {
			continue
		}

		// Leading dot suffix match (e.g. ".local", ".example.com") per NO_PROXY convention.
		if strings.HasPrefix(entryHost, ".") {
			bare := strings.TrimPrefix(entryHost, ".")
			if normHost == bare || strings.HasSuffix(normHost, entryHost) {
				return true
			}
			continue
		}

		// Wildcard glob match (e.g. "*.local", "*zhihu.com", "127.*", "172.2*", "192.168.*").
		if strings.Contains(entryHost, "*") {
			if wildcardMatch(entryHost, normHost) {
				return true
			}
			continue
		}

		// Exact IP or hostname match.
		if hostIsIP {
			if entryIP, ok := parseAddrUnmapped(entryHost); ok && entryIP == hostIP {
				return true
			}
		}
		if normHost == entryHost {
			return true
		}
	}
	return false
}

func parseAddrUnmapped(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// parseFlexibleCIDR parses both standard CIDRs (169.254.0.0/16, fe80::/10) and macOS
// shorthand IPv4 CIDRs commonly found in `scutil --proxy` ExceptionsList (e.g. 169.254/16, 10/8).
func parseFlexibleCIDR(raw string) (netip.Prefix, bool) {
	if p, err := netip.ParsePrefix(raw); err == nil {
		return p, true
	}
	addrPart, bitsPart, ok := strings.Cut(raw, "/")
	if !ok || strings.Contains(addrPart, ":") {
		return netip.Prefix{}, false
	}
	octets := strings.Split(addrPart, ".")
	if len(octets) < 1 || len(octets) >= 4 {
		return netip.Prefix{}, false
	}
	for _, oct := range octets {
		n, err := strconv.Atoi(oct)
		if err != nil || n < 0 || n > 255 {
			return netip.Prefix{}, false
		}
	}
	for len(octets) < 4 {
		octets = append(octets, "0")
	}
	p, err := netip.ParsePrefix(strings.Join(octets, ".") + "/" + bitsPart)
	if err != nil {
		return netip.Prefix{}, false
	}
	return p, true
}

// wildcardMatch matches s against pattern supporting '*' wildcards (case-insensitive inputs).
func wildcardMatch(pattern, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pattern) && pattern[pi] == s[si] {
			pi++
			si++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

var reProxyURLUserinfo = regexp.MustCompile(`(?i)\b((?:https?|socks5h?)://)([^/\s@]+)@`)

// ScrubURLUserinfo masks any embedded credentials (`user:pass@` or `user@`) in proxy or HTTP URLs
// inside error messages and diagnostic records so secrets never leak to UI or logs.
func ScrubURLUserinfo(s string) string {
	if s == "" || !strings.Contains(s, "@") {
		return s
	}
	return reProxyURLUserinfo.ReplaceAllString(s, "${1}"+RedactedPlaceholder+"@")
}
