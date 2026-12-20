package plugins

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"golang.org/x/net/proxy"
)

// SecretProvider retrieves secret values on demand inside the Go host.
// Plugin JS never receives direct access to this interface.
type SecretProvider interface {
	GetSecret(ctx context.Context, instanceID, secretRef string) (string, error)
}

// MapSecretProvider is an in-memory SecretProvider helper for tests and simple wiring.
type MapSecretProvider map[string]string

func (m MapSecretProvider) GetSecret(_ context.Context, _, secretRef string) (string, error) {
	v, ok := m[secretRef]
	if !ok {
		return "", fmt.Errorf("%w: %w: secret %q not found", ErrSecretNotAuthorized, ErrSecretNotFound, secretRef)
	}
	return v, nil
}

// IPResolver resolves hostnames to IP addresses. Nil defaults to net.DefaultResolver.
type IPResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// NetworkPolicy configures SSRF protection, domain allowlist, redirects, decompression limits,
// and 5-tuple credential bindings for one plugin instance.
type NetworkPolicy struct {
	InstanceID           string
	AllowedHosts         []string
	AllowPublicRedirects bool
	MaxRedirects         int
	AllowLoopbackConfig  bool
	AllowedLoopbackAddrs []string
	DeclaredSecrets      []string
	AuthBindings         []AuthBinding
	MaxCompressedBytes   int64
	MaxResponseBytes     int64
	DialTimeout          time.Duration
	Resolver             IPResolver
	SecretProvider       SecretProvider
	Redactor             *Redactor
	Diagnostics          *RingBuffer[NetworkDiagnostic]
	DiagnosticHook       func(NetworkDiagnostic)
	// ProxyMode controls upstream proxy routing for non-loopback requests ("system", "manual", or "direct").
	// Empty defaults to "direct" for deterministic standalone NetworkGuard callers/tests.
	ProxyMode domain.NetworkProxyMode
	// ProxyURL is the validated manual proxy endpoint (http/https/socks5/socks5h without userinfo)
	// used only when ProxyMode == "manual".
	ProxyURL string
	// AllowTUNFakeIP permits allowlisted HTTPS hostnames (never plaintext HTTP or raw IP literals)
	// to dial 198.18.0.0/15 (RFC 2544 TUN Fake-IP range) on the direct transport path.
	AllowTUNFakeIP bool
	// SystemProxyDetector optionally overrides macOS/environment system proxy detection (for tests).
	SystemProxyDetector *SystemProxyDetector
	// BaseTransport optionally replaces only the lowest-level http.RoundTripper (for Go tests
	// mocking external origins such as https://api.github.com). When nil, NetworkGuard uses its
	// hardened SSRF-guarded *http.Transport (plus isolated proxyTransport when a proxy applies).
	// All outer NetworkGuard security layers remain enforced either way.
	BaseTransport http.RoundTripper
	// ApprovedIMAPEndpoint is the single approved read-only IMAP server endpoint (orthogonal to AllowedHosts).
	ApprovedIMAPEndpoint *ApprovedIMAPEndpoint
	// IMAPCredentialBoundEndpoint records the "<host_lower>:<port>" endpoint key last bound when the
	// IMAP secret was successfully saved. DialGuardedTLS blocks before dialing if it differs.
	IMAPCredentialBoundEndpoint string
	// IMAPCredentialBoundSecretRef records the secret_ref bound alongside IMAPCredentialBoundEndpoint.
	IMAPCredentialBoundSecretRef string
	// TLSRootCAs optionally overrides system root CAs for offline TLS tests (nil in production => system roots;
	// InsecureSkipVerify is NEVER enabled).
	TLSRootCAs *x509.CertPool
	// RawDialContext optionally replaces only the lowest-level net.Dialer.DialContext AFTER
	// guardedDialContext has completed DNS resolution and per-IP SSRF / TUN Fake-IP validation (for offline tests).
	RawDialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// NetworkGuard enforces SSRF, domain allowlist, layered redirect policy, R2-a decompression,
// 5-tuple credential injection, and response/error redaction for both fetch() and host.http.request.
type NetworkGuard struct {
	instanceID           string
	exactHosts           map[string]struct{}
	wildcardSuffixes     []string
	allowPublicRedirects bool
	maxRedirects         int
	allowLoopbackConfig  bool
	allowedLoopbackAddrs map[string]struct{} // normalized ip:port or localhost:port
	declaredSecrets      map[string]struct{}
	maxCompressedBytes   int64
	maxResponseBytes     int64
	resolver             IPResolver
	secrets              SecretProvider
	redactor             *Redactor
	diagnostics          *RingBuffer[NetworkDiagnostic]
	diagnosticHook       func(NetworkDiagnostic)
	dialer               *net.Dialer
	rawDialContext       func(ctx context.Context, network, addr string) (net.Conn, error)
	tlsRootCAs           *x509.CertPool
	approvedIMAP         *ApprovedIMAPEndpoint
	imapBoundEndpoint    string
	imapBoundSecretRef   string
	customBaseTransport  bool

	mu               sync.RWMutex
	approvedBindings []AuthBinding          // immutable approved base bindings from Manifest
	derivedBindings  map[string]AuthBinding // active host-verified derived binding per canonical repo key
	verifiedPublic   map[string]bool        // runtime per-call public-repo verification state per canonical repo key
	proxyMode        domain.NetworkProxyMode
	manualProxyURL   *url.URL
	allowTUNFakeIP   bool
	networkConfigGen uint64
	systemProxy      *SystemProxyDetector
	proxyTransports  map[string]*http.Transport
	baseTransport    http.RoundTripper
	client           *http.Client
}

type requestDialMetaKey struct{}

type requestDialMeta struct {
	scheme   string
	origHost string
}

const maxCachedProxyTransports = 8

type runValidatorContextKey struct{}
type runValidatorFunc func() error

func withRunValidator(ctx context.Context, fn runValidatorFunc) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, runValidatorContextKey{}, fn)
}

// ValidateRunContext verifies that the plugin run context and generation bound to ctx are still active (R1-b).
// Host storage adapters call this inside BEGIN IMMEDIATE write transactions after acquiring writeMu.
func ValidateRunContext(ctx context.Context) error {
	return checkRunValidator(ctx)
}

func checkRunValidator(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if fn, ok := ctx.Value(runValidatorContextKey{}).(runValidatorFunc); ok && fn != nil {
		if err := fn(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", ErrRunExpired, err)
		}
		return nil
	}
	return ctx.Err()
}

// NewNetworkGuard creates an isolated SSRF-guarded HTTP client and RoundTripper for a plugin instance.
func NewNetworkGuard(policy NetworkPolicy) (*NetworkGuard, error) {
	g := &NetworkGuard{
		instanceID:           policy.InstanceID,
		exactHosts:           make(map[string]struct{}),
		allowPublicRedirects: policy.AllowPublicRedirects,
		maxRedirects:         policy.MaxRedirects,
		allowLoopbackConfig:  policy.AllowLoopbackConfig,
		allowedLoopbackAddrs: make(map[string]struct{}),
		declaredSecrets:      make(map[string]struct{}),
		maxCompressedBytes:   policy.MaxCompressedBytes,
		maxResponseBytes:     policy.MaxResponseBytes,
		resolver:             policy.Resolver,
		secrets:              policy.SecretProvider,
		redactor:             policy.Redactor,
		diagnostics:          policy.Diagnostics,
		diagnosticHook:       policy.DiagnosticHook,
		rawDialContext:       policy.RawDialContext,
		tlsRootCAs:           policy.TLSRootCAs,
		approvedIMAP:         cloneApprovedIMAPEndpoint(policy.ApprovedIMAPEndpoint),
		imapBoundEndpoint:    strings.ToLower(strings.TrimSpace(policy.IMAPCredentialBoundEndpoint)),
		imapBoundSecretRef:   strings.TrimSpace(policy.IMAPCredentialBoundSecretRef),
		derivedBindings:      make(map[string]AuthBinding),
		verifiedPublic:       make(map[string]bool),
		proxyTransports:      make(map[string]*http.Transport),
		systemProxy:          policy.SystemProxyDetector,
	}

	proxyMode := policy.ProxyMode
	if proxyMode == "" {
		proxyMode = domain.NetworkProxyModeDirect
	}
	if err := g.applyNetworkConfigLocked(proxyMode, policy.ProxyURL, policy.AllowTUNFakeIP); err != nil {
		return nil, err
	}

	if g.resolver == nil {
		g.resolver = net.DefaultResolver
	}
	if g.redactor == nil {
		g.redactor = NewRedactor()
	}
	if g.diagnostics == nil {
		g.diagnostics = NewRingBuffer[NetworkDiagnostic](DefaultDiagnosticCap)
	}
	if g.maxResponseBytes <= 0 {
		g.maxResponseBytes = DefaultMaxResponseBytes
	}
	if g.maxResponseBytes > MaxResponseBytesCeiling {
		g.maxResponseBytes = MaxResponseBytesCeiling
	}
	if g.maxCompressedBytes <= 0 {
		g.maxCompressedBytes = g.maxResponseBytes
	}
	if g.allowPublicRedirects {
		if g.maxRedirects <= 0 {
			g.maxRedirects = DefaultMaxRedirects
		}
		if g.maxRedirects > MaxPublicRedirectsCeil {
			g.maxRedirects = MaxPublicRedirectsCeil
		}
	} else {
		g.maxRedirects = 0
	}

	for _, h := range policy.AllowedHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if strings.HasPrefix(h, "*.") {
			if err := validateAllowlistHostPattern(h); err != nil {
				return nil, fmt.Errorf("%w: invalid allowed host %q: %v", ErrManifestInvalid, h, err)
			}
			g.wildcardSuffixes = append(g.wildcardSuffixes, h[1:])
		} else {
			g.exactHosts[h] = struct{}{}
		}
	}

	if g.allowLoopbackConfig {
		for _, addr := range policy.AllowedLoopbackAddrs {
			norm, err := normalizeAllowedLoopbackEntry(addr)
			if err != nil {
				return nil, err
			}
			g.allowedLoopbackAddrs[norm] = struct{}{}
		}
	}

	for _, s := range policy.DeclaredSecrets {
		s = strings.TrimSpace(s)
		if s != "" {
			g.declaredSecrets[s] = struct{}{}
		}
	}

	for _, b := range policy.AuthBindings {
		nb := normalizeAuthBinding(b)
		if err := validateAuthBinding(nb, g.declaredSecrets); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
		}
		g.approvedBindings = append(g.approvedBindings, nb)
	}

	dialTimeout := policy.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	g.dialer = dialer

	if policy.BaseTransport != nil {
		g.customBaseTransport = true
		g.baseTransport = policy.BaseTransport
	} else {
		g.baseTransport = &http.Transport{
			Proxy:                 nil, // Direct path NEVER uses implicit environment proxies; proxy path is isolated in proxyTransports.
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return g.guardedDialContext(ctx, dialer, network, addr)
			},
		}
	}

	g.client = &http.Client{
		Transport:     g,
		CheckRedirect: g.CheckRedirect,
	}

	return g, nil
}

// Client returns the shared SSRF-guarded *http.Client used by both webapi.fetch and host.http.request.
func (g *NetworkGuard) Client() *http.Client {
	return g.client
}

// Diagnostics returns the bounded ring buffer of network error diagnostics (F17).
func (g *NetworkGuard) Diagnostics() *RingBuffer[NetworkDiagnostic] {
	return g.diagnostics
}

// CloseIdleConnections releases idle pooled TCP connections on the direct and proxy transports.
func (g *NetworkGuard) CloseIdleConnections() {
	if g == nil {
		return
	}
	if g.baseTransport != nil {
		if closer, ok := g.baseTransport.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
	g.mu.RLock()
	transports := make([]*http.Transport, 0, len(g.proxyTransports))
	for _, tr := range g.proxyTransports {
		transports = append(transports, tr)
	}
	g.mu.RUnlock()
	for _, tr := range transports {
		tr.CloseIdleConnections()
	}
}

// NetworkConfig returns a consistent snapshot of the guard's active proxy and TUN Fake-IP settings.
func (g *NetworkGuard) NetworkConfig() domain.NetworkSettings {
	if g == nil {
		return domain.NetworkSettings{}
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	proxyURL := ""
	if g.manualProxyURL != nil {
		proxyURL = g.manualProxyURL.String()
	}
	return domain.NetworkSettings{
		ProxyMode:      g.proxyMode,
		ProxyURL:       proxyURL,
		AllowTUNFakeIP: g.allowTUNFakeIP,
	}
}

// UpdateNetworkConfig refreshes proxy mode, manual proxy URL, and TUN Fake-IP allowance live
// without weakening any allowlist, credential-binding, redirect, decompression, or redaction rules.
func (g *NetworkGuard) UpdateNetworkConfig(mode domain.NetworkProxyMode, proxyURL string, allowTUNFakeIP bool) error {
	return g.UpdateNetworkConfigGen(0, mode, proxyURL, allowTUNFakeIP)
}

// UpdateNetworkConfigGen applies a monotonic-generation network configuration update.
// When gen > 0 and an equal-or-newer generation has already been applied, stale out-of-order
// updates are ignored so concurrent updates always converge to the newest settings.
func (g *NetworkGuard) UpdateNetworkConfigGen(gen uint64, mode domain.NetworkProxyMode, proxyURL string, allowTUNFakeIP bool) error {
	if g == nil {
		return nil
	}
	if mode == "" {
		mode = domain.NetworkProxyModeDirect
	}
	g.mu.Lock()
	if gen > 0 && gen < g.networkConfigGen {
		g.mu.Unlock()
		return nil
	}
	if err := g.applyNetworkConfigLocked(mode, proxyURL, allowTUNFakeIP); err != nil {
		g.mu.Unlock()
		return err
	}
	if gen > 0 {
		g.networkConfigGen = gen
	}
	oldTransports := make([]*http.Transport, 0, len(g.proxyTransports))
	for _, tr := range g.proxyTransports {
		oldTransports = append(oldTransports, tr)
	}
	g.proxyTransports = make(map[string]*http.Transport)
	sp := g.systemProxy
	g.mu.Unlock()

	if sp != nil {
		sp.Invalidate()
	}
	for _, tr := range oldTransports {
		tr.CloseIdleConnections()
	}
	if g.baseTransport != nil {
		if closer, ok := g.baseTransport.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
	return nil
}

func (g *NetworkGuard) applyNetworkConfigLocked(mode domain.NetworkProxyMode, proxyURL string, allowTUNFakeIP bool) error {
	validated, err := domain.ValidateNetworkSettings(domain.NetworkSettings{
		ProxyMode:      mode,
		ProxyURL:       proxyURL,
		AllowTUNFakeIP: allowTUNFakeIP,
	})
	if err != nil {
		return err
	}
	var parsedManual *url.URL
	if validated.ProxyMode == domain.NetworkProxyModeManual {
		u, parseErr := url.Parse(validated.ProxyURL)
		if parseErr != nil {
			return parseErr
		}
		parsedManual = u
	}
	g.proxyMode = validated.ProxyMode
	g.manualProxyURL = parsedManual
	g.allowTUNFakeIP = validated.AllowTUNFakeIP
	if g.proxyMode == domain.NetworkProxyModeSystem && g.systemProxy == nil {
		g.systemProxy = NewSystemProxyDetector(SystemProxyDetectorOptions{})
	}
	return nil
}

func (g *NetworkGuard) isAllowTUNFakeIP() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.allowTUNFakeIP
}

func (g *NetworkGuard) resolveEffectiveProxy(req *http.Request) (*url.URL, error) {
	g.mu.RLock()
	mode := g.proxyMode
	manualURL := g.manualProxyURL
	sp := g.systemProxy
	g.mu.RUnlock()

	switch mode {
	case domain.NetworkProxyModeDirect, "":
		return nil, nil
	case domain.NetworkProxyModeManual:
		if manualURL == nil {
			return nil, nil
		}
		cp := *manualURL
		return &cp, nil
	case domain.NetworkProxyModeSystem:
		if sp == nil {
			return nil, nil
		}
		return sp.ProxyForRequest(req)
	default:
		return nil, nil
	}
}

func (g *NetworkGuard) getOrCreateProxyTransport(proxyURL *url.URL) *http.Transport {
	key := proxyURL.String()

	g.mu.RLock()
	if tr, ok := g.proxyTransports[key]; ok {
		g.mu.RUnlock()
		return tr
	}
	g.mu.RUnlock()

	cp := *proxyURL
	if proxyURL.User != nil {
		uCopy := *proxyURL.User
		cp.User = &uCopy
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyURL(&cp),
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext:           g.dialer.DialContext,
	}

	var evicted []*http.Transport
	g.mu.Lock()
	if existing, ok := g.proxyTransports[key]; ok {
		g.mu.Unlock()
		return existing
	}
	if len(g.proxyTransports) >= maxCachedProxyTransports {
		for k, old := range g.proxyTransports {
			evicted = append(evicted, old)
			delete(g.proxyTransports, k)
		}
	}
	g.proxyTransports[key] = tr
	g.mu.Unlock()

	for _, old := range evicted {
		old.CloseIdleConnections()
	}
	return tr
}

func (g *NetworkGuard) registerProxyUserinfoSecrets(proxyURL *url.URL) {
	if g == nil || g.redactor == nil || proxyURL == nil || proxyURL.User == nil {
		return
	}
	userInfoStr := proxyURL.User.String()
	g.redactor.AddSecret(userInfoStr)
	if pass, hasPass := proxyURL.User.Password(); hasPass && pass != "" {
		g.redactor.AddSecret(pass)
		basicVal := "Basic " + base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username()+":"+pass))
		g.redactor.AddSecret(basicVal)
	}
}

// ResetPublicRepoVerification clears all per-run public-repo verification entries and removes
// any RequirePublicOnly derived /repositories/<repo_id>/... bindings so each Sandbox.Call
// must freshly verify GET /repos/<owner>/<repo> with private === false before stream access.
func (g *NetworkGuard) ResetPublicRepoVerification() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	clear(g.verifiedPublic)
	for repoKey, b := range g.derivedBindings {
		if b.RequirePublicOnly {
			delete(g.derivedBindings, repoKey)
		}
	}
}

func (g *NetworkGuard) revokePublicRepo(repoKey string) {
	if g == nil || repoKey == "" {
		return
	}
	g.mu.Lock()
	delete(g.verifiedPublic, repoKey)
	delete(g.derivedBindings, repoKey)
	g.mu.Unlock()
}

// RepoMetadataVerification carries the raw JSON metadata payload returned by an approved
// repository metadata endpoint (GET /repos/<owner>/<repo>) so the host can independently verify
// id > 0 and exact full_name == "<owner>/<repo>" before generating /repositories/<repo_id>/<stream>
// derived credential bindings.
type RepoMetadataVerification struct {
	Scheme       string
	Host         string
	Port         string
	Owner        string
	Repo         string
	MetadataJSON []byte
	Streams      []string // optional subset of streams covered by the approved binding; empty derives all covered streams
}

// RegisterVerifiedRepoDerivedPaths verifies repository metadata fetched from an approved
// /repos/<owner>/<repo> endpoint and generates host-controlled /repositories/<repo_id>/<stream>
// credential bindings that strictly inherit every dimension (Scheme, Host, Port, Methods,
// SecretRef, HeaderName, HeaderTemplate, AllowedQueryParams, DisallowQueryExact) from the
// approved base binding.
func (g *NetworkGuard) RegisterVerifiedRepoDerivedPaths(v RepoMetadataVerification) (int64, error) {
	owner := strings.TrimSpace(v.Owner)
	repo := strings.TrimSpace(v.Repo)
	if !isSafePathSegment(owner) || !isSafePathSegment(repo) {
		return 0, fmt.Errorf("%w: invalid owner/repo %q/%q", ErrManifestInvalid, v.Owner, v.Repo)
	}

	scheme := strings.ToLower(strings.TrimSpace(v.Scheme))
	if scheme != "http" && scheme != "https" {
		return 0, fmt.Errorf("%w: invalid scheme %q", ErrManifestInvalid, v.Scheme)
	}
	host := strings.ToLower(strings.TrimSpace(v.Host))
	if host == "" || !g.isHostAllowed(host) {
		return 0, fmt.Errorf("%w: host %q is not in allowlist", ErrDomainDenied, host)
	}
	port := strings.TrimSpace(v.Port)
	if port == "" {
		port = defaultPortForScheme(scheme)
	}

	metaPath := "/repos/" + owner + "/" + repo

	g.mu.Lock()
	defer g.mu.Unlock()

	if len(g.declaredSecrets) == 0 {
		return 0, fmt.Errorf("%w: no secrets declared in approved permissions.secrets", ErrSecretNotAuthorized)
	}

	var matchedBase *AuthBinding
	for i := range g.approvedBindings {
		base := &g.approvedBindings[i]
		if base.Scheme != scheme || base.Host != host || base.Port != port {
			continue
		}
		if _, ok := g.declaredSecrets[base.SecretRef]; !ok {
			continue
		}
		if base.RequirePublicOnly {
			for _, ep := range base.ExactPaths {
				if strings.EqualFold(ep, metaPath) {
					matchedBase = base
					break
				}
			}
			if matchedBase != nil {
				break
			}
			continue
		}
		if slices.Contains(base.ExactPaths, metaPath) {
			matchedBase = base
			break
		}
	}
	if matchedBase == nil {
		return 0, fmt.Errorf("%w: no approved metadata auth_binding for %s://%s:%s%s", ErrPermissionExpanded, scheme, host, port, metaPath)
	}

	effectiveMetaPath := metaPath
	if matchedBase.RequirePublicOnly {
		effectiveMetaPath = "/repos/" + strings.ToLower(owner) + "/" + strings.ToLower(repo)
	}
	repoKey := fmt.Sprintf("%s://%s:%s%s", scheme, host, port, effectiveMetaPath)
	revokeOnErr := func() {
		if matchedBase.RequirePublicOnly {
			delete(g.verifiedPublic, repoKey)
			delete(g.derivedBindings, repoKey)
		}
	}

	repoID, fullName, hasPrivate, privateIsBool, privateVal, err := parseVerifiedRepoMetadata(v.MetadataJSON)
	if err != nil {
		revokeOnErr()
		return 0, err
	}
	expectedFullName := owner + "/" + repo
	if matchedBase.RequirePublicOnly {
		if !strings.EqualFold(fullName, expectedFullName) {
			revokeOnErr()
			return 0, fmt.Errorf("%w: metadata full_name %q does not match approved repository %q", ErrPermissionExpanded, fullName, expectedFullName)
		}
		if !hasPrivate || !privateIsBool || privateVal {
			revokeOnErr()
			return 0, fmt.Errorf("%w: repository %s metadata requires explicit boolean private=false", ErrRepoPrivateForbidden, strings.ToLower(expectedFullName))
		}
	} else if fullName != expectedFullName {
		return 0, fmt.Errorf("%w: metadata full_name %q does not match approved repository %q", ErrPermissionExpanded, fullName, expectedFullName)
	}

	streamPrefixBase := effectiveMetaPath + "/"

	// Discover the exact stream subpaths covered by the approved binding's PathPrefixes,
	// preserving trailing-slash boundary semantics so a trailing-slash subpath grant
	// (e.g. /repos/<owner>/<repo>/issues/) never widens to allow the stream root.
	approvedStreamSpecs := make(map[string]bool) // canonical stream name -> requires trailing slash
	for _, p := range matchedBase.PathPrefixes {
		candidate := p
		if matchedBase.RequirePublicOnly {
			candidate = strings.ToLower(p)
		}
		if !strings.HasPrefix(candidate, streamPrefixBase) {
			continue
		}
		rawSuffix := strings.TrimPrefix(candidate, streamPrefixBase)
		hasTrailing := strings.HasSuffix(rawSuffix, "/")
		streamName := strings.TrimSuffix(rawSuffix, "/")
		if !isSafeStreamPath(streamName) {
			continue
		}
		if prevTrailing, exists := approvedStreamSpecs[streamName]; !exists {
			approvedStreamSpecs[streamName] = hasTrailing
		} else if prevTrailing && !hasTrailing {
			// A broader approved prefix without trailing slash also covers the stream root.
			approvedStreamSpecs[streamName] = false
		}
	}
	if len(approvedStreamSpecs) == 0 {
		revokeOnErr()
		return 0, fmt.Errorf("%w: approved binding for %s covers no stream path_prefixes", ErrPermissionExpanded, effectiveMetaPath)
	}

	type targetStreamSpec struct {
		name          string
		trailingSlash bool
	}
	var targetStreams []targetStreamSpec
	if len(v.Streams) == 0 {
		names := make([]string, 0, len(approvedStreamSpecs))
		for name := range approvedStreamSpecs {
			names = append(names, name)
		}
		slices.Sort(names)
		targetStreams = make([]targetStreamSpec, 0, len(names))
		for _, name := range names {
			targetStreams = append(targetStreams, targetStreamSpec{
				name:          name,
				trailingSlash: approvedStreamSpecs[name],
			})
		}
	} else {
		selected := make(map[string]bool, len(v.Streams))
		for _, rawStream := range v.Streams {
			trimmed := strings.TrimSpace(rawStream)
			if strings.HasPrefix(trimmed, "/") {
				return 0, fmt.Errorf("%w: stream %q must be a relative stream path", ErrPermissionExpanded, rawStream)
			}
			wantTrailing := strings.HasSuffix(trimmed, "/")
			name := strings.TrimSuffix(trimmed, "/")
			if !isSafeStreamPath(name) {
				return 0, fmt.Errorf("%w: stream %q is not covered by approved binding for %s", ErrPermissionExpanded, rawStream, metaPath)
			}
			reqTrailing, ok := approvedStreamSpecs[name]
			if !ok {
				return 0, fmt.Errorf("%w: stream %q is not covered by approved binding for %s", ErrPermissionExpanded, rawStream, metaPath)
			}
			// Never widen beyond the approved trailing-slash restriction; caller may only tighten.
			effectiveTrailing := reqTrailing || wantTrailing
			if prev, exists := selected[name]; !exists || (prev && !effectiveTrailing) {
				selected[name] = effectiveTrailing
			}
		}
		names := make([]string, 0, len(selected))
		for name := range selected {
			names = append(names, name)
		}
		slices.Sort(names)
		targetStreams = make([]targetStreamSpec, 0, len(names))
		for _, name := range names {
			targetStreams = append(targetStreams, targetStreamSpec{
				name:          name,
				trailingSlash: selected[name],
			})
		}
	}

	derivedPrefixes := make([]string, 0, len(targetStreams))
	for _, ts := range targetStreams {
		prefix := fmt.Sprintf("/repositories/%d/%s", repoID, ts.name)
		if ts.trailingSlash {
			prefix += "/"
		}
		derivedPrefixes = append(derivedPrefixes, prefix)
	}

	derived := normalizeAuthBinding(AuthBinding{
		SecretRef:          matchedBase.SecretRef,
		Optional:           matchedBase.Optional,
		RequirePublicOnly:  matchedBase.RequirePublicOnly,
		Scheme:             matchedBase.Scheme,
		Host:               matchedBase.Host,
		Port:               matchedBase.Port,
		Methods:            slices.Clone(matchedBase.Methods),
		DisallowQueryExact: matchedBase.DisallowQueryExact,
		PathPrefixes:       derivedPrefixes,
		AllowedQueryParams: slices.Clone(matchedBase.AllowedQueryParams),
		HeaderName:         matchedBase.HeaderName,
		HeaderTemplate:     matchedBase.HeaderTemplate,
	})
	if err := validateAuthBinding(derived, g.declaredSecrets); err != nil {
		revokeOnErr()
		return 0, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	if !derivedBindingConformsToApproved(derived, g.approvedBindings) {
		revokeOnErr()
		return 0, fmt.Errorf("%w: generated derived binding violates approved constraints", ErrPermissionExpanded)
	}

	// Atomically replace any previously derived rule for this canonical approved repository identity.
	g.derivedBindings[repoKey] = derived
	if matchedBase.RequirePublicOnly {
		g.verifiedPublic[repoKey] = true
	}
	return repoID, nil
}

func parseVerifiedRepoMetadata(raw []byte) (int64, string, bool, bool, bool, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, "", false, false, false, fmt.Errorf("%w: empty repository metadata response", ErrPermissionExpanded)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return 0, "", false, false, false, fmt.Errorf("%w: invalid repository metadata JSON: %v", ErrPermissionExpanded, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return 0, "", false, false, false, fmt.Errorf("%w: trailing content in repository metadata JSON", ErrPermissionExpanded)
	}
	rawID, ok := doc["id"]
	if !ok {
		return 0, "", false, false, false, fmt.Errorf("%w: repository metadata missing id", ErrPermissionExpanded)
	}
	num, ok := rawID.(json.Number)
	if !ok {
		return 0, "", false, false, false, fmt.Errorf("%w: repository metadata id must be an integer", ErrPermissionExpanded)
	}
	id, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil || id <= 0 {
		return 0, "", false, false, false, fmt.Errorf("%w: repository metadata id must be > 0, got %q", ErrPermissionExpanded, num.String())
	}
	fullName, ok := doc["full_name"].(string)
	if !ok || strings.TrimSpace(fullName) == "" {
		return 0, "", false, false, false, fmt.Errorf("%w: repository metadata missing full_name", ErrPermissionExpanded)
	}
	rawPrivate, hasPrivate := doc["private"]
	var (
		privateIsBool bool
		privateVal    bool
	)
	if hasPrivate {
		privateVal, privateIsBool = rawPrivate.(bool)
	}
	return id, fullName, hasPrivate, privateIsBool, privateVal, nil
}

func isSafePathSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, "/\\?#@% \t\r\n") {
		return false
	}
	return true
}

func isSafeStreamPath(stream string) bool {
	if stream == "" || hasUnsafeRawPath(stream) || strings.ContainsAny(stream, "?#@ \t\r\n") {
		return false
	}
	parts := strings.Split(stream, "/")
	for _, p := range parts {
		if !isSafePathSegment(p) {
			return false
		}
	}
	return true
}

func derivedBindingConformsToApproved(derived AuthBinding, approved []AuthBinding) bool {
	for _, base := range approved {
		if base.SecretRef != derived.SecretRef ||
			base.Optional != derived.Optional ||
			base.Scheme != derived.Scheme ||
			base.Host != derived.Host ||
			base.Port != derived.Port ||
			!strings.EqualFold(base.HeaderName, derived.HeaderName) ||
			base.HeaderTemplate != derived.HeaderTemplate {
			continue
		}
		if base.RequirePublicOnly && !derived.RequirePublicOnly {
			continue
		}
		if base.DisallowQueryExact && !derived.DisallowQueryExact {
			continue
		}
		if !isSubset(derived.Methods, base.Methods) {
			continue
		}
		if len(base.AllowedQueryParams) > 0 {
			if len(derived.AllowedQueryParams) == 0 || !isSubset(derived.AllowedQueryParams, base.AllowedQueryParams) {
				continue
			}
		}
		return true
	}
	return false
}

// AllowRequest validates runCtx/runGen liveness, scheme, and domain allowlist before sending or redirecting.
// It is used as webapi.Options.Allow as well as inside RoundTrip and CheckRedirect.
func (g *NetworkGuard) AllowRequest(req *http.Request) error {
	if req == nil || req.URL == nil {
		return g.recordAndWrapError(req, fmt.Errorf("%w: missing request URL", ErrDomainDenied))
	}
	if err := checkRunValidator(req.Context()); err != nil {
		return g.recordAndWrapError(req, err)
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return g.recordAndWrapError(req, fmt.Errorf("%w: unsupported scheme %q", ErrDomainDenied, req.URL.Scheme))
	}
	host := strings.ToLower(req.URL.Hostname())
	if host == "" || !g.isHostAllowed(host) {
		return g.recordAndWrapError(req, fmt.Errorf("%w: host %q is not allowed", ErrDomainDenied, host))
	}
	if req.Host != "" && !strings.EqualFold(req.Host, req.URL.Host) {
		hdrHost := strings.ToLower(stripHostPort(req.Host))
		if hdrHost == "" || !g.isHostAllowed(hdrHost) {
			return g.recordAndWrapError(req, fmt.Errorf("%w: Host header %q is not allowed", ErrDomainDenied, hdrHost))
		}
	}
	if err := g.checkPublicRepoPreSend(req); err != nil {
		return g.recordAndWrapError(req, err)
	}
	return nil
}

// CheckRedirect enforces runCtx/runGen liveness and the layered redirect policy for http.Client and webapi.fetch.
func (g *NetworkGuard) CheckRedirect(req *http.Request, via []*http.Request) error {
	if err := checkRunValidator(req.Context()); err != nil {
		return g.recordAndWrapError(req, err)
	}
	mayHaveSent := len(via) > 0
	wrapRedirectErr := func(err error) error {
		return g.recordAndWrapPhaseError(req, PhaseRedirectBlocked, mayHaveSent, err)
	}
	if !g.allowPublicRedirects {
		return wrapRedirectErr(fmt.Errorf("%w: redirects are disabled for this plugin", ErrRedirectBlocked))
	}
	if len(via) > g.maxRedirects {
		return wrapRedirectErr(fmt.Errorf("%w: exceeded max redirects (%d)", ErrRedirectBlocked, g.maxRedirects))
	}
	for _, prev := range via {
		if g.requestHasCredentials(prev) {
			return wrapRedirectErr(fmt.Errorf("%w: redirects forbidden on credentialed request", ErrRedirectBlocked))
		}
	}
	if g.requestHasCredentials(req) {
		return wrapRedirectErr(fmt.Errorf("%w: redirects forbidden on credentialed request", ErrRedirectBlocked))
	}
	if err := g.AllowRequest(req); err != nil {
		return err
	}
	return nil
}

// RoundTrip executes one guarded HTTP hop:
//  1. Validates scheme & domain allowlist before dialing.
//  2. Evaluates 5-tuple AuthBindings and injects credentials into a cloned request (never on redirect hops).
//  3. Executes via SSRF-guarded http.Transport (Proxy: nil, DisableCompression: true).
//  4. Enforces layered redirect policy (allows conditional 304 Not Modified; blocks forbidden 3xx before Location is followed).
//  5. Decompresses under R2-a / F20 dual byte caps (compressed + decompressed).
//  6. Redacts resp.Status, all headers, and decompressed body BEFORE returning to webapi/JS.
func (g *NetworkGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := g.AllowRequest(req); err != nil {
		return nil, err
	}

	outReq := req.Clone(req.Context())
	// Ensure identity/gzip/deflate are requested cleanly without advertising unsupported encodings like br.
	if outReq.Header.Get("Accept-Encoding") == "" {
		outReq.Header.Set("Accept-Encoding", "gzip, deflate")
	}

	hasCredentials := hasExplicitAuthHeader(outReq.Header)
	isConditional := isConditionalRequest(outReq)
	metaMatch, hasMetaMatch := g.matchPublicRepoMetadataRequest(req)

	// Never inject credentials on redirect hops (req.Response != nil).
	if req.Response == nil {
		injected, err := g.injectCredentials(outReq)
		if err != nil {
			return nil, g.recordAndWrapError(req, err)
		}
		if injected {
			hasCredentials = true
		}
	}

	// Re-check runCtx & runGen right before transmitting on the wire (R01).
	if err := checkRunValidator(outReq.Context()); err != nil {
		return nil, g.recordAndWrapError(req, err)
	}

	// Pass read-only request metadata (scheme + original hostname) to guardedDialContext
	// so TUN Fake-IP (198.18.0.0/15) can ONLY be permitted for allowlisted HTTPS hostnames.
	origHost := strings.ToLower(outReq.URL.Hostname())
	origScheme := strings.ToLower(outReq.URL.Scheme)
	outReq = outReq.WithContext(context.WithValue(outReq.Context(), requestDialMetaKey{}, requestDialMeta{
		scheme:   origScheme,
		origHost: origHost,
	}))

	var (
		resp *http.Response
		err  error
	)
	transport := g.baseTransport
	normOrigHost := strings.TrimSuffix(origHost, ".")
	bypassProxy := isLoopbackHost(normOrigHost)
	if !bypassProxy {
		if literal, parseErr := netip.ParseAddr(normOrigHost); parseErr == nil && isRestrictedIP(literal.Unmap()) {
			// Never forward raw private/link-local/metadata/Fake-IP literals to an upstream proxy;
			// route through guardedDialContext so SSRF policy rejects them deterministically.
			bypassProxy = true
		}
	}
	if !g.customBaseTransport && !bypassProxy {
		proxyURL, proxyErr := g.resolveEffectiveProxy(outReq)
		if proxyErr != nil {
			if hasMetaMatch {
				g.revokePublicRepo(metaMatch.repoKey)
			}
			return nil, g.recordAndWrapError(req, proxyErr)
		}
		if proxyURL != nil {
			g.registerProxyUserinfoSecrets(proxyURL)
			// Never allow plugin JS to inject or override proxy credentials on the proxy channel.
			outReq.Header.Del("Proxy-Authorization")
			transport = g.getOrCreateProxyTransport(proxyURL)
		}
	}

	resp, err = transport.RoundTrip(outReq)
	if err != nil {
		if hasMetaMatch {
			g.revokePublicRepo(metaMatch.repoKey)
		}
		return nil, g.recordAndWrapError(req, err)
	}

	// Enforce layered 3xx policy before decompression or handing back to http.Client / webapi.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		switch {
		case resp.StatusCode == http.StatusNotModified && isConditional:
			// Compliant conditional 304 Not Modified: allowed, never follow Location.
			// For RequirePublicOnly metadata endpoints, 304 does not prove current publicness, so revoke.
			if hasMetaMatch {
				g.revokePublicRepo(metaMatch.repoKey)
			}
			resp.Header.Del("Location")
		case hasMetaMatch:
			g.revokePublicRepo(metaMatch.repoKey)
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, g.recordAndWrapPhaseError(req, PhaseRedirectBlocked, true, fmt.Errorf("%w: HTTP %d blocked on public-only metadata request", ErrRedirectBlocked, resp.StatusCode))
		case hasCredentials:
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, g.recordAndWrapPhaseError(req, PhaseRedirectBlocked, true, fmt.Errorf("%w: HTTP %d blocked on credentialed request", ErrRedirectBlocked, resp.StatusCode))
		case !g.allowPublicRedirects:
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, g.recordAndWrapPhaseError(req, PhaseRedirectBlocked, true, fmt.Errorf("%w: HTTP %d blocked (allow_public_redirects is false)", ErrRedirectBlocked, resp.StatusCode))
		default:
			// Public source with allow_public_redirects == true and no credentials:
			// Only standard redirect statuses with Location may proceed to http.Client.CheckRedirect.
			if !isFollowableRedirectStatus(resp.StatusCode) || resp.Header.Get("Location") == "" {
				if resp.Body != nil {
					_ = resp.Body.Close()
				}
				return nil, g.recordAndWrapPhaseError(req, PhaseRedirectBlocked, true, fmt.Errorf("%w: HTTP %d is not an allowed redirect", ErrRedirectBlocked, resp.StatusCode))
			}
		}
	}

	// R2-a / F20: ALWAYS validate all Content-Encoding headers even on bodyless HEAD/204/304 responses (R06).
	if _, encErr := parseContentEncoding(resp.Header); encErr != nil {
		if hasMetaMatch {
			g.revokePublicRepo(metaMatch.repoKey)
		}
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, g.recordAndWrapError(req, encErr)
	}

	// R2-a / F20 controlled decompression with dual compressed/decompressed hard byte ceilings.
	var decoded []byte
	if req.Method == http.MethodHead || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		resp.Header.Del("Content-Encoding")
		resp.Uncompressed = true
	} else {
		decoded, err = decompressAndLimitResponse(resp, g.maxCompressedBytes, g.maxResponseBytes)
		if err != nil {
			if hasMetaMatch {
				g.revokePublicRepo(metaMatch.repoKey)
			}
			return nil, g.recordAndWrapError(req, err)
		}
	}

	// Zero-trust host public-repo verification after R2-a decompression and byte-cap checks.
	if hasMetaMatch {
		if resp.StatusCode == http.StatusOK {
			if verifyErr := g.verifyAndRegisterPublicRepoMetadata(metaMatch, decoded); verifyErr != nil {
				return nil, g.recordAndWrapError(req, verifyErr)
			}
		} else {
			g.revokePublicRepo(metaMatch.repoKey)
		}
	}

	// Re-check runCtx & runGen before exposing response to JS/webapi.
	if err := checkRunValidator(outReq.Context()); err != nil {
		return nil, g.recordAndWrapError(req, &NetworkError{
			Phase:       PhaseTimeout,
			MayHaveSent: true,
			Err:         err,
		})
	}

	// Redact statusText, all response headers, and decompressed body BEFORE exposure to JS/webapi.
	resp.Status = g.redactor.RedactStatus(resp.Status, resp.StatusCode)
	resp.Header = g.redactor.RedactHeaders(resp.Header)
	redactedBody := g.redactor.RedactBytes(decoded)

	resp.Body = io.NopCloser(bytes.NewReader(redactedBody))
	resp.ContentLength = int64(len(redactedBody))
	if resp.Header.Get("Content-Length") != "" {
		resp.Header.Set("Content-Length", strconv.Itoa(len(redactedBody)))
	}
	return resp, nil
}

func (g *NetworkGuard) guardedDialContext(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	if err := checkRunValidator(ctx); err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid dial address %q", ErrSSRFBlocked, addr)
	}

	meta, hasMeta := ctx.Value(requestDialMetaKey{}).(requestDialMeta)
	allowTUNFakeIP := g.isAllowTUNFakeIP()

	var (
		resolvedIPs []netip.Addr
		isLiteralIP bool
	)
	if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
		isLiteralIP = true
		resolvedIPs = []netip.Addr{literal.Unmap()}
	} else {
		ipAddrs, lookupErr := g.resolver.LookupIPAddr(ctx, host)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if len(ipAddrs) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		resolvedIPs = make([]netip.Addr, 0, len(ipAddrs))
		for _, ipAddr := range ipAddrs {
			a, ok := netip.AddrFromSlice(ipAddr.IP)
			if !ok {
				return nil, fmt.Errorf("%w: invalid resolved IP for %q", ErrSSRFBlocked, host)
			}
			a = a.Unmap()
			if ipAddr.Zone != "" {
				a = a.WithZone(ipAddr.Zone)
			}
			resolvedIPs = append(resolvedIPs, a)
		}
	}

	// Validate EVERY resolved IP before dialing to prevent DNS rebinding / mixed-record bypasses.
	for _, ip := range resolvedIPs {
		if blockErr := g.validateDialIP(host, ip, port, isLiteralIP, meta, hasMeta, allowTUNFakeIP); blockErr != nil {
			return nil, blockErr
		}
	}

	// Dial the already-validated IP directly to eliminate TOCTOU DNS rebinding.
	var lastErr error
	for _, ip := range resolvedIPs {
		target := net.JoinHostPort(ip.String(), port)
		var (
			conn    net.Conn
			dialErr error
		)
		if g.rawDialContext != nil {
			conn, dialErr = g.rawDialContext(ctx, network, target)
		} else {
			conn, dialErr = dialer.DialContext(ctx, network, target)
		}
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

var tunFakeIPPrefix = netip.MustParsePrefix("198.18.0.0/15")

func isLiteralIPHost(host string) bool {
	h := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(host), "["), "]")
	_, err := netip.ParseAddr(h)
	return err == nil
}

func (g *NetworkGuard) validateDialIP(
	host string,
	ip netip.Addr,
	port string,
	isLiteralIP bool,
	meta requestDialMeta,
	hasMeta bool,
	allowTUNFakeIP bool,
) error {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return fmt.Errorf("%w: target %s resolved to invalid IP", ErrSSRFBlocked, host)
	}
	if !isRestrictedIP(ip) {
		return nil
	}
	// Controlled TUN Fake-IP (198.18.0.0/15) exception requires ALL 4 conditions:
	//   1. allowTUNFakeIP == true
	//   2. Request scheme is strictly "https" (allowlisted HTTP host) OR "imaps" (approved IMAP host),
	//      both with mandatory OS TLS cert chain + ServerName verification
	//   3. Original host is an approved domain name (NEVER a raw IP literal)
	//   4. Resolved IP falls in 198.18.0.0/15
	if tunFakeIPPrefix.Contains(ip) {
		origIsAllowlistedHTTPS := !isLiteralIP &&
			hasMeta &&
			meta.scheme == "https" &&
			meta.origHost != "" &&
			strings.EqualFold(meta.origHost, host) &&
			!isLiteralIPHost(meta.origHost) &&
			g.isHostAllowed(meta.origHost)

		origIsApprovedIMAPS := !isLiteralIP &&
			hasMeta &&
			meta.scheme == "imaps" &&
			meta.origHost != "" &&
			strings.EqualFold(meta.origHost, host) &&
			!isLiteralIPHost(meta.origHost) &&
			g.isApprovedIMAPHost(meta.origHost)

		if allowTUNFakeIP && (origIsAllowlistedHTTPS || origIsApprovedIMAPS) {
			return nil
		}
		if !allowTUNFakeIP && (origIsAllowlistedHTTPS || origIsApprovedIMAPS) {
			return fmt.Errorf(
				"%w: 目标域名 %s 解析到了 %s（疑似本机 TUN Fake-IP 网段 198.18.0.0/15），可在「通用设置 → 网络与代理」开启 Fake-IP 放行或配置代理",
				ErrSSRFBlocked,
				host,
				ip.String(),
			)
		}
		if hasMeta && meta.scheme != "https" && meta.scheme != "imaps" && !isLiteralIP && meta.origHost != "" && strings.EqualFold(meta.origHost, host) && !isLiteralIPHost(meta.origHost) && g.isHostAllowed(meta.origHost) {
			return fmt.Errorf(
				"%w: target %s resolved to TUN Fake-IP range %s (only allowlisted HTTPS domains are permitted)",
				ErrSSRFBlocked,
				host,
				ip.String(),
			)
		}
		return fmt.Errorf("%w: target %s resolved to restricted IP %s", ErrSSRFBlocked, host, ip.String())
	}

	if g.isAllowedLoopbackIP(host, ip, port) {
		return nil
	}
	return fmt.Errorf("%w: target %s resolved to restricted IP %s", ErrSSRFBlocked, host, ip.String())
}

func (g *NetworkGuard) isAllowedLoopbackIP(origHost string, ip netip.Addr, port string) bool {
	// Caller (validateDialIP) already unmapped, validated, and confirmed isRestrictedIP(ip).
	// Restricted IP: ONLY explicitly authorized exact loopback ip:port is permitted.
	if !g.allowLoopbackConfig || !ip.IsLoopback() || ip.Zone() != "" {
		return false
	}
	if _, ok := g.allowedLoopbackAddrs[net.JoinHostPort(ip.String(), port)]; ok {
		return true
	}
	// Also allow localhost / *.localhost:<port> when user explicitly approved that exact host:port.
	normHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(origHost)), ".")
	if isLocalhostName(normHost) {
		if _, ok := g.allowedLoopbackAddrs[net.JoinHostPort(normHost, port)]; ok {
			return true
		}
	}
	return false
}

var restrictedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network"
	netip.MustParsePrefix("10.0.0.0/8"),      // RFC 1918
	netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 CGNAT
	netip.MustParsePrefix("127.0.0.0/8"),     // Loopback
	netip.MustParsePrefix("169.254.0.0/16"),  // Link-local & cloud metadata (169.254.169.254)
	netip.MustParsePrefix("172.16.0.0/12"),   // RFC 1918
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("192.88.99.0/24"),  // 6to4 Relay Anycast (RFC 7526)
	netip.MustParsePrefix("192.168.0.0/16"),  // RFC 1918
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("224.0.0.0/4"),     // Multicast
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved & broadcast
	netip.MustParsePrefix("::/128"),          // Unspecified
	netip.MustParsePrefix("::1/128"),         // Loopback
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 local-use
	netip.MustParsePrefix("100::/64"),        // Discard-only
	netip.MustParsePrefix("2001::/23"),       // IETF protocol assignments (RFC 2928)
	netip.MustParsePrefix("2001::/32"),       // Teredo (RFC 4380)
	netip.MustParsePrefix("2001:db8::/32"),   // Documentation
	netip.MustParsePrefix("2002::/16"),       // 6to4 (RFC 3056)
	netip.MustParsePrefix("fc00::/7"),        // IPv6 ULA
	netip.MustParsePrefix("fe80::/10"),       // IPv6 link-local
	netip.MustParsePrefix("fec0::/10"),       // Deprecated site-local (RFC 3879)
	netip.MustParsePrefix("ff00::/8"),        // IPv6 multicast
}

// isRestrictedIP reports whether ip must be blocked by default SSRF policy.
func isRestrictedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.Zone() != "" {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || !ip.IsGlobalUnicast() {
		return true
	}
	for _, p := range restrictedIPPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func (g *NetworkGuard) isHostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	if _, ok := g.exactHosts[host]; ok {
		return true
	}
	for _, suffix := range g.wildcardSuffixes {
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}

func (g *NetworkGuard) isApprovedIMAPHost(host string) bool {
	if g == nil || g.approvedIMAP == nil {
		return false
	}
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	approved := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(g.approvedIMAP.Host)), ".")
	return h != "" && approved != "" && h == approved
}

// MaxProxyConnectHeaderBytes is the strict upper bound (16 KiB) for HTTP/HTTPS proxy CONNECT response headers.
const MaxProxyConnectHeaderBytes = 16384

type guardedTLSConn struct {
	*tls.Conn
	raw net.Conn
}

func (c *guardedTLSConn) underlyingRawConn() net.Conn {
	return c.raw
}

type proxyTLSConn struct {
	*tls.Conn
	raw net.Conn
}

func (c *proxyTLSConn) underlyingRawConn() net.Conn {
	return c.raw
}

func (g *NetworkGuard) resolveEffectiveTCPProxy(ctx context.Context, host string, port int) (*url.URL, error) {
	g.mu.RLock()
	mode := g.proxyMode
	manualURL := g.manualProxyURL
	sp := g.systemProxy
	g.mu.RUnlock()

	switch mode {
	case domain.NetworkProxyModeDirect, "":
		return nil, nil
	case domain.NetworkProxyModeManual:
		if manualURL == nil {
			return nil, nil
		}
		cp := *manualURL
		return &cp, nil
	case domain.NetworkProxyModeSystem:
		if sp == nil {
			return nil, nil
		}
		return sp.ProxyForTCP(ctx, host, port)
	default:
		return nil, nil
	}
}

// DialGuardedTLS establishes an Implicit TLS (TLS 1.2+, system root CA verification, ServerName == host)
// connection to the single approved read-only IMAP endpoint, enforcing:
//  1. Active runCtx / runGen validation before dialing and before TLS handshake;
//  2. Exact match against ApprovedIMAPEndpoint and IMAPCredentialBoundEndpoint (plus SecretRef);
//  3. Controlled imaps TUN Fake-IP (198.18.0.0/15) and SSRF blocking on direct connections;
//  4. SOCKS5-preferred proxy selection, HTTP CONNECT and HTTPS TLS-over-TLS CONNECT with strict 16 KiB header cap;
//  5. Unified NetworkDiagnostic RingBuffer recording and full redaction.
func (g *NetworkGuard) DialGuardedTLS(ctx context.Context, endpoint ApprovedIMAPEndpoint) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	normHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(endpoint.Host)), ".")
	normSecretRef := strings.TrimSpace(endpoint.SecretRef)
	diagURL := fmt.Sprintf("imaps://%s:%d", normHost, endpoint.Port)
	recordErr := func(err error) error {
		return g.recordIMAPDialError(diagURL, err)
	}
	recordPhaseErr := func(phase NetworkErrorPhase, mayHaveSent bool, err error) error {
		return g.recordIMAPDialPhaseError(diagURL, phase, mayHaveSent, err)
	}

	if err := checkRunValidator(ctx); err != nil {
		return nil, recordErr(err)
	}

	if g.approvedIMAP == nil {
		return nil, recordErr(fmt.Errorf("%w: no IMAP endpoint approved for this plugin", ErrDomainDenied))
	}
	approvedHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(g.approvedIMAP.Host)), ".")
	approvedSecretRef := strings.TrimSpace(g.approvedIMAP.SecretRef)
	if normHost == "" || endpoint.Port < 1 || endpoint.Port > 65535 {
		return nil, recordErr(fmt.Errorf("%w: invalid IMAP endpoint %s:%d", ErrDomainDenied, normHost, endpoint.Port))
	}
	if isLiteralIPHost(normHost) || isLoopbackHost(normHost) {
		return nil, recordErr(fmt.Errorf("%w: IMAP endpoint %q cannot be an IP literal or loopback address", ErrSSRFBlocked, normHost))
	}
	if normHost != approvedHost || endpoint.Port != g.approvedIMAP.Port || normSecretRef != approvedSecretRef {
		return nil, recordErr(fmt.Errorf("%w: IMAP endpoint %s:%d is not approved", ErrDomainDenied, normHost, endpoint.Port))
	}

	expectedBoundKey := g.approvedIMAP.EndpointKey()
	if g.imapBoundEndpoint != expectedBoundKey || g.imapBoundSecretRef != approvedSecretRef || approvedSecretRef == "" {
		return nil, recordPhaseErr(
			PhaseDomainDenied,
			false,
			fmt.Errorf(
				"%w: IMAP 服务器端点已变更，为防止旧密码发往新服务器，请重新输入并保存 %s 凭据",
				ErrIMAPCredentialEndpointMismatch,
				approvedSecretRef,
			),
		)
	}

	dialCtx := context.WithValue(ctx, requestDialMetaKey{}, requestDialMeta{
		scheme:   "imaps",
		origHost: approvedHost,
	})

	var (
		proxyURL *url.URL
		proxyErr error
	)
	bypassProxy := isLoopbackHost(approvedHost)
	if !bypassProxy {
		if literal, parseErr := netip.ParseAddr(approvedHost); parseErr == nil && isRestrictedIP(literal.Unmap()) {
			bypassProxy = true
		}
	}
	if !bypassProxy {
		proxyURL, proxyErr = g.resolveEffectiveTCPProxy(dialCtx, approvedHost, g.approvedIMAP.Port)
		if proxyErr != nil {
			return nil, recordErr(proxyErr)
		}
	}

	targetAddr := net.JoinHostPort(approvedHost, strconv.Itoa(g.approvedIMAP.Port))
	var (
		rawConn net.Conn
		dialErr error
	)
	if proxyURL == nil {
		rawConn, dialErr = g.guardedDialContext(dialCtx, g.dialer, "tcp", targetAddr)
	} else {
		g.registerProxyUserinfoSecrets(proxyURL)
		rawConn, dialErr = g.dialViaTCPProxy(dialCtx, proxyURL, approvedHost, g.approvedIMAP.Port)
	}
	if dialErr != nil {
		return nil, recordErr(dialErr)
	}

	if err := checkRunValidator(dialCtx); err != nil {
		_ = rawConn.Close()
		return nil, recordErr(err)
	}

	// Mandatory Implicit TLS with TLS 1.2+ and full certificate + ServerName verification (NEVER InsecureSkipVerify).
	tlsCfg := &tls.Config{
		ServerName: approvedHost,
		MinVersion: tls.VersionTLS12,
		RootCAs:    g.tlsRootCAs,
	}
	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(dialCtx); err != nil {
		_ = rawConn.Close()
		return nil, recordErr(err)
	}

	if err := checkRunValidator(dialCtx); err != nil {
		_ = rawConn.Close()
		return nil, recordErr(err)
	}

	underlyingRaw := rawConn
	if p, ok := rawConn.(interface{ underlyingRawConn() net.Conn }); ok && p.underlyingRawConn() != nil {
		underlyingRaw = p.underlyingRawConn()
	}
	return &guardedTLSConn{
		Conn: tlsConn,
		raw:  underlyingRaw,
	}, nil
}

type socksHandshakeCancelDialer struct {
	base    *net.Dialer
	mu      sync.Mutex
	conn    net.Conn
	stopFn  func() bool
	aborted bool
}

func (d *socksHandshakeCancelDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := d.base.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		d.mu.Lock()
		d.aborted = true
		d.mu.Unlock()
		_ = conn.SetDeadline(time.Now())
		_ = conn.Close()
	})
	d.mu.Lock()
	d.conn = conn
	d.stopFn = stop
	d.mu.Unlock()
	if ctx.Err() != nil {
		stop()
		_ = conn.SetDeadline(time.Now())
		_ = conn.Close()
		return nil, ctx.Err()
	}
	return conn, nil
}

func (d *socksHandshakeCancelDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (d *socksHandshakeCancelDialer) detachAndVerify(ctx context.Context) error {
	d.mu.Lock()
	stop := d.stopFn
	conn := d.conn
	d.stopFn = nil
	d.mu.Unlock()
	if stop != nil {
		stop()
	}
	d.mu.Lock()
	aborted := d.aborted
	d.mu.Unlock()
	if aborted || ctx.Err() != nil {
		if conn != nil {
			_ = conn.SetDeadline(time.Now())
			_ = conn.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Canceled
	}
	return nil
}

func (g *NetworkGuard) dialViaTCPProxy(
	ctx context.Context,
	proxyURL *url.URL,
	targetHost string,
	targetPort int,
) (net.Conn, error) {
	proxyHost := proxyURL.Hostname()
	proxyPort := proxyURL.Port()
	if proxyPort == "" {
		proxyPort = defaultPortForScheme(proxyURL.Scheme)
	}
	if proxyHost == "" || proxyPort == "" {
		return nil, fmt.Errorf("invalid proxy address: missing host or port")
	}
	proxyAddr := net.JoinHostPort(proxyHost, proxyPort)
	targetAddr := net.JoinHostPort(targetHost, strconv.Itoa(targetPort))

	switch strings.ToLower(proxyURL.Scheme) {
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if proxyURL.User != nil {
			pass, _ := proxyURL.User.Password()
			auth = &proxy.Auth{
				User:     proxyURL.User.Username(),
				Password: pass,
			}
		}
		handshakeDialer := &socksHandshakeCancelDialer{base: g.dialer}
		socksDialer, err := proxy.SOCKS5("tcp", proxyAddr, auth, handshakeDialer)
		if err != nil {
			return nil, fmt.Errorf("configure SOCKS5 proxy: %w", err)
		}
		var conn net.Conn
		if ctxDialer, ok := socksDialer.(proxy.ContextDialer); ok {
			conn, err = ctxDialer.DialContext(ctx, "tcp", targetAddr)
		} else {
			conn, err = socksDialer.Dial("tcp", targetAddr)
		}
		if detachErr := handshakeDialer.detachAndVerify(ctx); detachErr != nil {
			if conn != nil {
				_ = conn.Close()
			}
			if err != nil {
				return nil, err
			}
			return nil, detachErr
		}
		if err != nil {
			return nil, err
		}
		return conn, nil

	case "http", "https":
		baseConn, err := g.dialer.DialContext(ctx, "tcp", proxyAddr)
		if err != nil {
			return nil, err
		}
		proxyConn := baseConn
		if strings.EqualFold(proxyURL.Scheme, "https") {
			outerTLS := tls.Client(baseConn, &tls.Config{
				ServerName: proxyHost,
				MinVersion: tls.VersionTLS12,
				RootCAs:    g.tlsRootCAs,
			})
			if err := outerTLS.HandshakeContext(ctx); err != nil {
				_ = baseConn.Close()
				return nil, err
			}
			proxyConn = outerTLS
		}

		if err := g.performProxyCONNECT(ctx, proxyConn, baseConn, proxyURL, targetAddr, targetPort); err != nil {
			_ = baseConn.Close()
			return nil, err
		}
		if outerTLS, ok := proxyConn.(*tls.Conn); ok {
			return &proxyTLSConn{Conn: outerTLS, raw: baseConn}, nil
		}
		return proxyConn, nil

	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", proxyURL.Scheme)
	}
}

func (g *NetworkGuard) performProxyCONNECT(
	ctx context.Context,
	proxyConn net.Conn,
	rawBaseConn net.Conn,
	proxyURL *url.URL,
	targetAddr string,
	targetPort int,
) error {
	stopAbort := context.AfterFunc(ctx, func() {
		_ = rawBaseConn.SetDeadline(time.Now())
		_ = rawBaseConn.Close()
	})
	defer stopAbort()

	if deadline, ok := ctx.Deadline(); ok {
		_ = proxyConn.SetDeadline(deadline)
	} else {
		_ = proxyConn.SetDeadline(time.Now().Add(g.dialer.Timeout))
	}
	defer func() {
		_ = proxyConn.SetDeadline(time.Time{})
	}()

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetAddr, targetAddr)
	if proxyURL.User != nil {
		pass, _ := proxyURL.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(proxyURL.User.Username() + ":" + pass))
		fmt.Fprintf(&reqBuf, "Proxy-Authorization: Basic %s\r\n", cred)
	}
	reqBuf.WriteString("\r\n")

	if _, err := proxyConn.Write(reqBuf.Bytes()); err != nil {
		return err
	}

	headerBytes, err := readProxyCONNECTHeader(proxyConn, MaxProxyConnectHeaderBytes)
	if err != nil {
		return err
	}

	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(headerBytes)), &http.Request{Method: http.MethodConnect})
	if err != nil {
		return fmt.Errorf("parse proxy CONNECT response: %w", err)
	}
	_ = resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusProxyAuthRequired:
		return &NetworkError{
			Phase:       PhaseNetworkError,
			MayHaveSent: false,
			Err:         fmt.Errorf("代理服务器需要认证（HTTP 407），请检查代理凭据配置或改用无需认证的 SOCKS5 代理/TUN 模式"),
		}
	case http.StatusForbidden, http.StatusMethodNotAllowed:
		return &NetworkError{
			Phase:       PhaseNetworkError,
			MayHaveSent: false,
			Err: fmt.Errorf(
				"HTTP 代理拒绝建立到端口 %d 的 CONNECT 隧道（HTTP %d）。多数 HTTP 代理默认仅允许 443 端口，建议改用 SOCKS5 代理或开启 TUN 模式",
				targetPort,
				resp.StatusCode,
			),
		}
	default:
		return &NetworkError{
			Phase:       PhaseNetworkError,
			MayHaveSent: false,
			Err:         fmt.Errorf("proxy CONNECT tunnel rejected with HTTP %d (%s)", resp.StatusCode, resp.Status),
		}
	}
}

// readProxyCONNECTHeader reads the HTTP CONNECT response header bytes up to and including "\r\n\r\n"
// without consuming a single byte past the header boundary and enforcing a strict maxBytes cap
// (exact maxBytes succeeds; maxBytes+1 fails with ErrResponseTooLarge).
func readProxyCONNECTHeader(r io.Reader, maxBytes int) ([]byte, error) {
	buf := make([]byte, 0, 512)
	var one [1]byte
	for {
		n, err := r.Read(one[:])
		if n > 0 {
			if len(buf) >= maxBytes {
				return nil, fmt.Errorf("%w: proxy CONNECT response headers exceed %d bytes", ErrResponseTooLarge, maxBytes)
			}
			buf = append(buf, one[0])
			l := len(buf)
			if l >= 4 && buf[l-4] == '\r' && buf[l-3] == '\n' && buf[l-2] == '\r' && buf[l-1] == '\n' {
				return buf, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("%w: proxy closed connection before completing CONNECT headers", io.ErrUnexpectedEOF)
			}
			return nil, err
		}
	}
}

func (g *NetworkGuard) recordIMAPDialError(diagURL string, err error) error {
	if err == nil {
		return nil
	}
	phase, mayHaveSent := ClassifyNetworkError(err)
	rawMsg := err.Error()
	var existing *NetworkError
	if errors.As(err, &existing) && existing != nil {
		if existing.Phase != "" {
			phase = existing.Phase
		}
		mayHaveSent = existing.MayHaveSent
		if existing.Message != "" {
			rawMsg = existing.Message
		}
		if existing.Err != nil {
			err = existing.Err
		}
	}
	return g.recordIMAPDialResolvedError(diagURL, phase, mayHaveSent, rawMsg, err)
}

func (g *NetworkGuard) recordIMAPDialPhaseError(diagURL string, phase NetworkErrorPhase, mayHaveSent bool, err error) error {
	if err == nil {
		return nil
	}
	return g.recordIMAPDialResolvedError(diagURL, phase, mayHaveSent, err.Error(), err)
}

func (g *NetworkGuard) recordIMAPDialResolvedError(
	diagURL string,
	phase NetworkErrorPhase,
	mayHaveSent bool,
	rawMsg string,
	err error,
) error {
	redactedMsg := cleanNetworkErrorMessage(phase, g.redactor.RedactString(ScrubURLUserinfo(rawMsg)))
	redactedURL := g.redactor.RedactString(ScrubURLUserinfo(diagURL))
	netErr := &NetworkError{
		Phase:       phase,
		Message:     redactedMsg,
		MayHaveSent: mayHaveSent,
		Err:         WrapRedactedError(err, g.redactor),
	}
	diag := NetworkDiagnostic{
		Timestamp:   time.Now().UTC(),
		Method:      "IMAPS",
		URL:         redactedURL,
		Phase:       phase,
		MayHaveSent: mayHaveSent,
		Message:     redactedMsg,
		Err:         netErr,
	}
	if g.diagnostics != nil {
		g.diagnostics.Push(diag)
	}
	if g.diagnosticHook != nil {
		g.diagnosticHook(diag)
	}
	return netErr
}

func (g *NetworkGuard) allBindingsSnapshot() []AuthBinding {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]AuthBinding, 0, len(g.approvedBindings)+len(g.derivedBindings))
	out = append(out, g.approvedBindings...)
	if len(g.derivedBindings) > 0 {
		keys := make([]string, 0, len(g.derivedBindings))
		for k := range g.derivedBindings {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			out = append(out, g.derivedBindings[k])
		}
	}
	return out
}

func (g *NetworkGuard) requestHasCredentials(req *http.Request) bool {
	if req == nil {
		return false
	}
	if hasExplicitAuthHeader(req.Header) {
		return true
	}
	for _, b := range g.allBindingsSnapshot() {
		if !authBindingMatchesRequest(b, req) {
			continue
		}
		if b.Optional {
			if g.secrets == nil {
				continue
			}
			secretVal, err := g.secrets.GetSecret(req.Context(), g.instanceID, b.SecretRef)
			if err != nil {
				if errors.Is(err, ErrSecretNotFound) || errors.Is(err, secrets.ErrSecretNotFound) {
					continue
				}
				// Fail closed on unexpected secret backend errors.
				return true
			}
			if secretVal == "" {
				continue
			}
		}
		return true
	}
	return false
}

func (g *NetworkGuard) injectCredentials(req *http.Request) (bool, error) {
	bindings := g.allBindingsSnapshot()

	injected := false
	for _, b := range bindings {
		if !authBindingMatchesRequest(b, req) {
			continue
		}
		if g.secrets == nil {
			return false, fmt.Errorf("%w: no secret provider configured for %q", ErrSecretNotAuthorized, b.SecretRef)
		}
		secretVal, err := g.secrets.GetSecret(req.Context(), g.instanceID, b.SecretRef)
		if err != nil {
			if b.Optional && (errors.Is(err, ErrSecretNotFound) || errors.Is(err, secrets.ErrSecretNotFound)) {
				continue
			}
			return false, fmt.Errorf("%w: %w", ErrSecretNotAuthorized, err)
		}
		if secretVal == "" {
			return false, fmt.Errorf("%w: secret %q is empty", ErrSecretNotAuthorized, b.SecretRef)
		}
		headerVal := strings.ReplaceAll(b.HeaderTemplate, "{{secret}}", secretVal)
		// Register both the raw secret and composed header value in the redactor before transmitting.
		g.redactor.AddSecret(secretVal)
		g.redactor.AddSecret(headerVal)
		req.Header.Set(b.HeaderName, headerVal)
		injected = true
	}
	return injected, nil
}

type publicRepoMetaMatch struct {
	scheme  string
	host    string
	port    string
	owner   string
	repo    string
	repoKey string
}

func canonicalRepoKey(scheme, host, port, owner, repo string) string {
	return fmt.Sprintf("%s://%s:%s/repos/%s/%s",
		strings.ToLower(scheme),
		strings.ToLower(host),
		port,
		strings.ToLower(owner),
		strings.ToLower(repo),
	)
}

func splitRepoAPIPath(lowerPath string) (owner, repo, rest string, ok bool) {
	if !strings.HasPrefix(lowerPath, "/repos/") {
		return "", "", "", false
	}
	trimmed := strings.TrimPrefix(lowerPath, "/repos/")
	i := strings.IndexByte(trimmed, '/')
	if i <= 0 {
		return "", "", "", false
	}
	owner = trimmed[:i]
	afterOwner := trimmed[i+1:]
	if afterOwner == "" {
		return "", "", "", false
	}
	j := strings.IndexByte(afterOwner, '/')
	if j < 0 {
		return owner, afterOwner, "", true
	}
	if j == 0 {
		return "", "", "", false
	}
	return owner, afterOwner[:j], afterOwner[j:], true
}

func (g *NetworkGuard) findRequirePublicBindingLocked(scheme, host, port, ownerLower, repoLower string) *AuthBinding {
	targetExact := "/repos/" + ownerLower + "/" + repoLower
	for i := range g.approvedBindings {
		b := &g.approvedBindings[i]
		if !b.RequirePublicOnly || b.Scheme != scheme || b.Host != host || b.Port != port {
			continue
		}
		for _, ep := range b.ExactPaths {
			if strings.ToLower(ep) == targetExact {
				return b
			}
		}
	}
	return nil
}

func (g *NetworkGuard) matchPublicRepoMetadataRequest(req *http.Request) (publicRepoMetaMatch, bool) {
	if req == nil || req.URL == nil || req.Response != nil {
		return publicRepoMetaMatch{}, false
	}
	if requestHasUnsafePath(req) {
		return publicRepoMetaMatch{}, false
	}
	reqPath := req.URL.Path
	if reqPath == "" {
		reqPath = "/"
	}
	owner, repo, rest, ok := splitRepoAPIPath(strings.ToLower(reqPath))
	if !ok || rest != "" {
		return publicRepoMetaMatch{}, false
	}

	g.mu.RLock()
	defer g.mu.RUnlock()
	for i := range g.approvedBindings {
		b := &g.approvedBindings[i]
		if !b.RequirePublicOnly {
			continue
		}
		if authBindingMatchesExact(*b, req) {
			return publicRepoMetaMatch{
				scheme:  b.Scheme,
				host:    b.Host,
				port:    b.Port,
				owner:   owner,
				repo:    repo,
				repoKey: canonicalRepoKey(b.Scheme, b.Host, b.Port, owner, repo),
			}, true
		}
	}
	return publicRepoMetaMatch{}, false
}

func (g *NetworkGuard) checkPublicRepoPreSend(req *http.Request) error {
	scheme := strings.ToLower(req.URL.Scheme)
	host := strings.ToLower(req.URL.Hostname())
	port := effectiveURLPort(req.URL)

	g.mu.RLock()
	defer g.mu.RUnlock()

	hasPublicOnlyOnHost := false
	for i := range g.approvedBindings {
		b := &g.approvedBindings[i]
		if b.RequirePublicOnly && b.Scheme == scheme && b.Host == host && b.Port == port {
			hasPublicOnlyOnHost = true
			break
		}
	}
	if !hasPublicOnlyOnHost {
		return nil
	}

	if requestHasUnsafePath(req) {
		return fmt.Errorf("%w: unsafe path %q", ErrRepoNotVerifiedPublic, req.URL.Path)
	}

	reqPath := req.URL.Path
	if reqPath == "" {
		reqPath = "/"
	}
	lowerPath := strings.ToLower(reqPath)

	// Derived /repositories/<id>/<stream> paths require an active verified public derived binding.
	if lowerPath == "/repositories" || strings.HasPrefix(lowerPath, "/repositories/") {
		for repoKey, derived := range g.derivedBindings {
			if !derived.RequirePublicOnly || !g.verifiedPublic[repoKey] {
				continue
			}
			if derived.Scheme != scheme || derived.Host != host || derived.Port != port {
				continue
			}
			for _, prefix := range derived.PathPrefixes {
				if pathMatchesPrefixBoundary(lowerPath, strings.ToLower(prefix)) {
					return nil
				}
			}
		}
		return fmt.Errorf("%w: derived repository path %q requires verified public metadata in current run", ErrRepoNotVerifiedPublic, req.URL.Path)
	}

	// /repos/<owner>/<repo> (exact metadata) and /repos/<owner>/<repo>/<stream> (stream paths).
	if owner, repo, rest, ok := splitRepoAPIPath(lowerPath); ok {
		matchedBase := g.findRequirePublicBindingLocked(scheme, host, port, owner, repo)
		if matchedBase == nil {
			return fmt.Errorf("%w: repository %s/%s is not an approved verified public repository", ErrRepoNotVerifiedPublic, owner, repo)
		}
		if rest == "" {
			if !authBindingMatchesExact(*matchedBase, req) {
				return fmt.Errorf("%w: metadata request %s %s violates approved public-only binding", ErrRepoNotVerifiedPublic, req.Method, req.URL.Path)
			}
			return nil
		}
		repoKey := canonicalRepoKey(scheme, host, port, owner, repo)
		if !g.verifiedPublic[repoKey] {
			return fmt.Errorf("%w: repository %s/%s must be verified public via GET /repos/%s/%s before stream request %q", ErrRepoNotVerifiedPublic, owner, repo, owner, repo, req.URL.Path)
		}
		return nil
	}

	return nil
}

func (g *NetworkGuard) verifyAndRegisterPublicRepoMetadata(m publicRepoMetaMatch, decoded []byte) error {
	_, err := g.RegisterVerifiedRepoDerivedPaths(RepoMetadataVerification{
		Scheme:       m.scheme,
		Host:         m.host,
		Port:         m.port,
		Owner:        m.owner,
		Repo:         m.repo,
		MetadataJSON: decoded,
	})
	if err == nil {
		return nil
	}
	g.revokePublicRepo(m.repoKey)
	if errors.Is(err, ErrRepoPrivateForbidden) {
		return err
	}
	return &NetworkError{
		Phase:       PhaseDomainDenied,
		MayHaveSent: true,
		Err:         fmt.Errorf("%w: %w", ErrRepoNotVerifiedPublic, err),
	}
}

func authBindingMatchesTargetAndMethod(b AuthBinding, req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if !strings.EqualFold(req.URL.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(req.URL.Hostname(), b.Host) {
		return false
	}
	if effectiveURLPort(req.URL) != b.Port {
		return false
	}
	if req.Host != "" && !strings.EqualFold(req.Host, req.URL.Host) {
		if !strings.EqualFold(stripHostPort(req.Host), b.Host) {
			return false
		}
		if _, p, err := net.SplitHostPort(req.Host); err == nil && p != "" && p != b.Port {
			return false
		}
	}
	if !slices.Contains(b.Methods, strings.ToUpper(req.Method)) {
		return false
	}
	if requestHasUnsafePath(req) {
		return false
	}
	return true
}

func normalizedAuthBindingPath(b AuthBinding, req *http.Request) string {
	reqPath := req.URL.Path
	if reqPath == "" {
		reqPath = "/"
	}
	if b.RequirePublicOnly {
		return strings.ToLower(reqPath)
	}
	return reqPath
}

func authBindingMatchesExactPath(b AuthBinding, req *http.Request) (matchedExact bool, allowed bool) {
	matchPath := normalizedAuthBindingPath(b, req)
	for _, exact := range b.ExactPaths {
		target := exact
		if b.RequirePublicOnly {
			target = strings.ToLower(exact)
		}
		if matchPath == target {
			if b.DisallowQueryExact && req.URL.RawQuery != "" {
				return true, false
			}
			if !queryParamsAllowed(req.URL.RawQuery, b.AllowedQueryParams) {
				return true, false
			}
			return true, true
		}
	}
	return false, false
}

func authBindingMatchesExact(b AuthBinding, req *http.Request) bool {
	if !authBindingMatchesTargetAndMethod(b, req) {
		return false
	}
	_, allowed := authBindingMatchesExactPath(b, req)
	return allowed
}

// authBindingMatchesRequest enforces exact 5-tuple matching:
// (Scheme, Host, Port, Methods, PathRules) with raw path safety and query allowlist checks.
func authBindingMatchesRequest(b AuthBinding, req *http.Request) bool {
	if !authBindingMatchesTargetAndMethod(b, req) {
		return false
	}
	if matchedExact, allowed := authBindingMatchesExactPath(b, req); matchedExact {
		return allowed
	}

	reqPath := normalizedAuthBindingPath(b, req)
	// 2. Check PathPrefixes with strict path-segment boundary protection.
	for _, prefix := range b.PathPrefixes {
		target := prefix
		if b.RequirePublicOnly {
			target = strings.ToLower(prefix)
		}
		if pathMatchesPrefixBoundary(reqPath, target) {
			if !queryParamsAllowed(req.URL.RawQuery, b.AllowedQueryParams) {
				return false
			}
			return true
		}
	}

	return false
}

func pathMatchesPrefixBoundary(reqPath, prefix string) bool {
	if prefix == "/" {
		return strings.HasPrefix(reqPath, "/")
	}
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(reqPath, prefix)
	}
	return reqPath == prefix || strings.HasPrefix(reqPath, prefix+"/")
}

func queryParamsAllowed(rawQuery string, allowed []string) bool {
	if len(allowed) == 0 || rawQuery == "" {
		return true
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false
	}
	for k := range values {
		if !slices.Contains(allowed, k) {
			return false
		}
	}
	return true
}

func requestHasUnsafePath(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return true
	}
	if req.URL.Opaque != "" {
		return true
	}
	if hasUnsafeRawPath(req.URL.Path) {
		return true
	}
	if req.URL.RawPath != "" && hasUnsafeRawPath(req.URL.RawPath) {
		return true
	}
	if hasUnsafeRawPath(req.URL.EscapedPath()) {
		return true
	}
	return false
}

func hasUnsafeRawPath(p string) bool {
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	if strings.Contains(lower, "..") ||
		strings.Contains(lower, "\\") ||
		strings.Contains(lower, "//") ||
		strings.Contains(lower, "%2e") ||
		strings.Contains(lower, "%2f") ||
		strings.Contains(lower, "%5c") ||
		strings.Contains(lower, "%00") ||
		strings.Contains(lower, "%252e") ||
		strings.Contains(lower, "%252f") ||
		strings.Contains(lower, "%255c") {
		return true
	}
	return false
}

func (g *NetworkGuard) recordAndWrapError(req *http.Request, err error) error {
	if err == nil {
		return nil
	}
	phase, mayHaveSent := ClassifyNetworkError(err)
	rawMsg := err.Error()
	var existing *NetworkError
	if errors.As(err, &existing) && existing != nil {
		if existing.Phase != "" {
			phase = existing.Phase
		}
		mayHaveSent = existing.MayHaveSent
		if existing.Message != "" {
			rawMsg = existing.Message
		}
		if existing.Err != nil {
			err = existing.Err
		}
	}
	return g.recordAndWrapResolvedError(req, phase, mayHaveSent, rawMsg, err)
}

func (g *NetworkGuard) recordAndWrapPhaseError(req *http.Request, phase NetworkErrorPhase, mayHaveSent bool, err error) error {
	if err == nil {
		return nil
	}
	return g.recordAndWrapResolvedError(req, phase, mayHaveSent, err.Error(), err)
}

func (g *NetworkGuard) recordAndWrapResolvedError(
	req *http.Request,
	phase NetworkErrorPhase,
	mayHaveSent bool,
	rawMsg string,
	err error,
) error {
	redactedMsg := cleanNetworkErrorMessage(phase, g.redactor.RedactString(ScrubURLUserinfo(rawMsg)))

	var method, rawURL string
	if req != nil {
		method = g.redactor.RedactHeaderName(req.Method)
		if req.URL != nil {
			rawURL = g.redactor.RedactString(ScrubURLUserinfo(req.URL.String()))
		}
	}

	netErr := &NetworkError{
		Phase:       phase,
		Message:     redactedMsg,
		MayHaveSent: mayHaveSent,
		Err:         WrapRedactedError(err, g.redactor),
	}

	diag := NetworkDiagnostic{
		Timestamp:   time.Now().UTC(),
		Method:      method,
		URL:         rawURL,
		Phase:       phase,
		MayHaveSent: mayHaveSent,
		Message:     redactedMsg,
		Err:         netErr,
	}
	if g.diagnostics != nil {
		g.diagnostics.Push(diag)
	}
	if g.diagnosticHook != nil {
		g.diagnosticHook(diag)
	}
	return netErr
}

func hasExplicitAuthHeader(h http.Header) bool {
	if h == nil {
		return false
	}
	return h.Get("Authorization") != "" || h.Get("Proxy-Authorization") != ""
}

func isConditionalRequest(req *http.Request) bool {
	if req == nil || req.Header == nil {
		return false
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	return req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != ""
}

func isFollowableRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func effectiveURLPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	return defaultPortForScheme(u.Scheme)
}

func stripHostPort(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
}

func normalizeAllowedLoopbackEntry(entry string) (string, error) {
	entry = strings.TrimSpace(entry)
	host, port, err := net.SplitHostPort(entry)
	if err != nil {
		return "", fmt.Errorf("%w: allowed loopback entry %q must be host:port", ErrManifestInvalid, entry)
	}
	if port == "" {
		return "", fmt.Errorf("%w: allowed loopback entry %q missing port", ErrManifestInvalid, entry)
	}
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if isLocalhostName(h) {
		return net.JoinHostPort(h, port), nil
	}
	addr, err := netip.ParseAddr(h)
	if err != nil || !addr.Unmap().IsLoopback() || addr.Zone() != "" {
		return "", fmt.Errorf("%w: allowed loopback entry %q is not a loopback address", ErrManifestInvalid, entry)
	}
	return net.JoinHostPort(addr.Unmap().String(), port), nil
}
