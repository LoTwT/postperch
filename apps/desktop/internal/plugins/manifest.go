package plugins

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// PluginRole identifies the sandbox capability profile ("source" or "target").
type PluginRole string

const (
	RoleSource PluginRole = "source"
	RoleTarget PluginRole = "target"
)

func (r PluginRole) IsValid() bool {
	return r == RoleSource || r == RoleTarget
}

// EntryLang identifies the single-file plugin source language ("js" or "ts").
type EntryLang string

const (
	EntryLangJS EntryLang = "js"
	EntryLangTS EntryLang = "ts"
)

func (l EntryLang) IsValid() bool {
	return l == EntryLangJS || l == EntryLangTS
}

// Host ceiling defaults (plugins may only tighten limits, never exceed host ceilings).
const (
	DefaultRunTimeout         = 15 * time.Second
	MaxRunTimeout             = 60 * time.Second
	DefaultMemoryLimitBytes   = int64(32 << 20) // 32 MiB
	MaxMemoryLimitBytes       = int64(64 << 20) // 64 MiB
	DefaultMaxResponseBytes   = int64(4 << 20)  // 4 MiB
	MaxResponseBytesCeiling   = int64(16 << 20) // 16 MiB
	DefaultMaxReturnBytes     = 2 << 20         // 2 MiB
	MaxReturnBytesCeiling     = 4 << 20         // 4 MiB
	DefaultMaxDecodeBytes     = 4 << 20         // 4 MiB
	DefaultMaxRedirects       = 3
	MaxPublicRedirectsCeil    = 5
	DefaultMaxLogBytes        = 4096
	DefaultDiagnosticCap      = 64
	SupportedManifestVersion  = 1
	MaxManifestKindLabels     = 32
	MaxManifestKindKeyBytes   = 128
	MaxManifestKindLabelRunes = 64
)

// Manifest is the static, zero-execution declaration of a single-file plugin.
type Manifest struct {
	SchemaVersion int                 `json:"schema_version"`
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Version       string              `json:"version"`
	Role          PluginRole          `json:"role"`
	Entry         string              `json:"entry,omitempty"`
	EntryLang     EntryLang           `json:"entry_lang,omitempty"`
	Exports       []string            `json:"exports,omitempty"`
	Permissions   ManifestPermissions `json:"permissions"`
	KindLabels    map[string]string   `json:"kind_labels,omitempty"`
	ConfigSchema  json.RawMessage     `json:"config_schema,omitempty"`
	Limits        ManifestLimits      `json:"limits,omitempty"`
}

// ManifestPermissions declares all static network, credential, HMAC, and read-only IMAP permissions.
type ManifestPermissions struct {
	Network           NetworkPermissions `json:"network"`
	Secrets           []string           `json:"secrets,omitempty"`
	OptionalSecrets   []string           `json:"optional_secrets,omitempty"`
	AuthBindings      []AuthBinding      `json:"auth_bindings,omitempty"`
	CryptoHMACSecrets []string           `json:"crypto_hmac_secrets,omitempty"`
	IMAP              *IMAPPermissions   `json:"imap,omitempty"`
}

// IMAPPermissions declares read-only Implicit-TLS IMAP access orthogonal to permissions.network.
// v1 intentionally omits allow_starttls and allow_loopback_config.
type IMAPPermissions struct {
	FromConfigHostKey     string `json:"from_config_host_key"`
	FromConfigPortKey     string `json:"from_config_port_key"`
	FromConfigUsernameKey string `json:"from_config_username_key"`
	SecretRef             string `json:"secret_ref"`
	RequireTLS            bool   `json:"require_tls"`
}

// ApprovedIMAPEndpoint records the canonicalized IMAP server endpoint approved by the user.
type ApprovedIMAPEndpoint struct {
	Host      string `json:"host"`
	Port      int    `json:"port"`
	SecretRef string `json:"secret_ref"`
}

// EndpointKey returns the canonical "<host_lower>:<port>" projection used for credential binding.
func (e ApprovedIMAPEndpoint) EndpointKey() string {
	return fmt.Sprintf("%s:%d", strings.ToLower(strings.TrimSpace(e.Host)), e.Port)
}

// NetworkPermissions declares static hosts, config-derived host keys, redirect policy, and loopback opt-in.
type NetworkPermissions struct {
	Hosts                 []string `json:"hosts,omitempty"`
	DeriveHostsFromConfig []string `json:"derive_hosts_from_config,omitempty"`
	AllowPublicRedirects  bool     `json:"allow_public_redirects,omitempty"`
	MaxRedirects          int      `json:"max_redirects,omitempty"`
	AllowLoopbackConfig   bool     `json:"allow_loopback_config,omitempty"`
}

// AuthBinding defines a 5-tuple credential injection rule:
// (Scheme, Host, Port, Methods, PathRules) -> HeaderName: HeaderTemplate.
// When FromConfigKey is set, Scheme/Host/Port/ExactPaths are derived strictly from the
// user-approved URL in config[FromConfigKey] (which must be listed in derive_hosts_from_config).
// When RepoConfigKey is set, each user-approved <owner>/<repo> in config[RepoConfigKey]
// derives one unified public-only GitHub AuthBinding covering both metadata exact path
// (/repos/<owner_lower>/<repo_lower>) and whitelisted stream prefixes.
type AuthBinding struct {
	SecretRef          string   `json:"secret_ref"`
	FromConfigKey      string   `json:"from_config_key,omitempty"`
	RepoConfigKey      string   `json:"repo_config_key,omitempty"`
	RepoStreams        []string `json:"repo_streams,omitempty"`
	Optional           bool     `json:"optional,omitempty"`
	RequirePublicOnly  bool     `json:"require_public_only,omitempty"`
	Scheme             string   `json:"scheme,omitempty"`
	Host               string   `json:"host,omitempty"`
	Port               string   `json:"port,omitempty"`
	Methods            []string `json:"methods"`
	ExactPaths         []string `json:"exact_paths,omitempty"`
	DisallowQueryExact bool     `json:"disallow_query_on_exact,omitempty"`
	PathPrefix         string   `json:"path_prefix,omitempty"`
	PathPrefixes       []string `json:"path_prefixes,omitempty"`
	AllowedQueryParams []string `json:"allowed_query_params,omitempty"`
	HeaderName         string   `json:"header_name"`
	HeaderTemplate     string   `json:"header_template"`
}

// ManifestLimits lets a plugin tighten execution budgets below host ceilings.
type ManifestLimits struct {
	RunTimeoutMS     int   `json:"run_timeout_ms,omitempty"`
	MemoryLimitBytes int64 `json:"memory_limit_bytes,omitempty"`
	MaxResponseBytes int64 `json:"max_response_bytes,omitempty"`
	MaxReturnBytes   int   `json:"max_return_bytes,omitempty"`
}

// ApprovalRecord persists the user's explicit authorization bound to an exact artifact SHA-256
// and approved permission/derived-host snapshot.
type ApprovalRecord struct {
	PluginID                     string                `json:"plugin_id"`
	ApprovedRole                 PluginRole            `json:"approved_role,omitempty"`
	ArtifactHash                 string                `json:"artifact_hash"`
	ManifestHash                 string                `json:"manifest_hash"`
	ApprovedPermissions          ManifestPermissions   `json:"approved_permissions"`
	ApprovedHosts                []string              `json:"approved_hosts"`
	ApprovedLoopbackAddrs        []string              `json:"approved_loopback_addrs,omitempty"`
	ApprovedDerivedAuthBinding   []AuthBinding         `json:"approved_derived_auth_bindings,omitempty"`
	ApprovedIMAPEndpoint         *ApprovedIMAPEndpoint `json:"approved_imap_endpoint,omitempty"`
	IMAPCredentialBoundEndpoint  string                `json:"imap_credential_bound_endpoint,omitempty"`
	IMAPCredentialBoundSecretRef string                `json:"imap_credential_bound_secret_ref,omitempty"`
	ApprovedAt                   time.Time             `json:"approved_at"`
}

// BindIMAPCredential binds the stored IMAP secret slot to the currently approved endpoint key.
func (a *ApprovalRecord) BindIMAPCredential(ep ApprovedIMAPEndpoint) {
	if a == nil {
		return
	}
	a.IMAPCredentialBoundEndpoint = ep.EndpointKey()
	a.IMAPCredentialBoundSecretRef = strings.TrimSpace(ep.SecretRef)
}

// IsIMAPCredentialBound reports whether the IMAP credential binding matches the approved endpoint
// and secret slot without drift.
func (a *ApprovalRecord) IsIMAPCredentialBound() bool {
	if a == nil || a.ApprovedIMAPEndpoint == nil {
		return false
	}
	return a.IMAPCredentialBoundEndpoint == a.ApprovedIMAPEndpoint.EndpointKey() &&
		a.IMAPCredentialBoundSecretRef == strings.TrimSpace(a.ApprovedIMAPEndpoint.SecretRef) &&
		a.IMAPCredentialBoundSecretRef != ""
}

// manifestWire accepts the canonical docs/specs/moejs-plugins.md schema plus convenient
// alias fields (kind, allowed_hosts, secret_slots) so callers using either form parse cleanly.
type manifestWire struct {
	SchemaVersion *int                 `json:"schema_version"`
	ID            string               `json:"id"`
	Name          string               `json:"name"`
	Version       string               `json:"version"`
	Role          PluginRole           `json:"role"`
	Kind          PluginRole           `json:"kind"`
	Entry         string               `json:"entry"`
	EntryLang     EntryLang            `json:"entry_lang"`
	Exports       []string             `json:"exports"`
	Permissions   *ManifestPermissions `json:"permissions"`
	AllowedHosts  []string             `json:"allowed_hosts"`
	SecretSlots   []string             `json:"secret_slots"`
	KindLabels    map[string]string    `json:"kind_labels"`
	ConfigSchema  json.RawMessage      `json:"config_schema"`
	Limits        ManifestLimits       `json:"limits"`
}

// ParseManifestJSON parses and validates a standalone JSON manifest without executing any JS/TS.
func ParseManifestJSON(data []byte) (*Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var wire manifestWire
	if err := dec.Decode(&wire); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing content after manifest JSON", ErrManifestInvalid)
	}

	m := &Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            strings.TrimSpace(wire.ID),
		Name:          strings.TrimSpace(wire.Name),
		Version:       strings.TrimSpace(wire.Version),
		Role:          wire.Role,
		Entry:         strings.TrimSpace(wire.Entry),
		EntryLang:     wire.EntryLang,
		Exports:       wire.Exports,
		KindLabels:    maps.Clone(wire.KindLabels),
		ConfigSchema:  wire.ConfigSchema,
		Limits:        wire.Limits,
	}
	if wire.SchemaVersion != nil {
		m.SchemaVersion = *wire.SchemaVersion
	}
	if m.Role == "" && wire.Kind != "" {
		m.Role = wire.Kind
	}
	if wire.Permissions != nil {
		m.Permissions = *wire.Permissions
	}
	if len(wire.AllowedHosts) > 0 && len(m.Permissions.Network.Hosts) == 0 {
		m.Permissions.Network.Hosts = wire.AllowedHosts
	}
	if len(wire.SecretSlots) > 0 && len(m.Permissions.Secrets) == 0 {
		m.Permissions.Secrets = wire.SecretSlots
	}

	for _, rawOpt := range m.Permissions.OptionalSecrets {
		if strings.TrimSpace(rawOpt) == "" {
			return nil, fmt.Errorf("%w: optional_secrets entry cannot be empty", ErrManifestInvalid)
		}
	}
	m.normalize()
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}

const embeddedManifestMarker = "@postperch-manifest"

// ParseEmbeddedManifest statically extracts and validates the top-of-file JSON manifest block
// (`/* @postperch-manifest ... */`) from a single-file JS/TS plugin WITHOUT compiling or
// executing any JavaScript/TypeScript code.
func ParseEmbeddedManifest(source []byte) (*Manifest, error) {
	s := strings.TrimPrefix(string(source), "\xef\xbb\xbf") // strip optional UTF-8 BOM

	// Skip optional shebang, leading whitespace, and leading // comments before the manifest block.
	i := 0
	if strings.HasPrefix(s, "#!") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			i = nl + 1
		} else {
			return nil, fmt.Errorf("%w: missing embedded %s header block", ErrManifestInvalid, embeddedManifestMarker)
		}
	}
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		if strings.HasPrefix(s[i:], "//") {
			nl := strings.IndexByte(s[i:], '\n')
			if nl < 0 {
				break
			}
			i += nl + 1
			continue
		}
		break
	}

	if !strings.HasPrefix(s[i:], "/*") {
		return nil, fmt.Errorf("%w: missing leading /* %s ... */ header block", ErrManifestInvalid, embeddedManifestMarker)
	}
	end := strings.Index(s[i+2:], "*/")
	if end < 0 {
		return nil, fmt.Errorf("%w: unterminated manifest header comment", ErrManifestInvalid)
	}
	commentBody := s[i+2 : i+2+end]
	// Handle optional /** doc-comment style leading '*' lines.
	commentBody = strings.TrimPrefix(commentBody, "*")
	lines := strings.Split(commentBody, "\n")
	cleaned := make([]string, 0, len(lines))
	foundMarker := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "*") {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "*"))
		}
		if !foundMarker {
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, embeddedManifestMarker) {
				foundMarker = true
				rest := strings.TrimSpace(strings.TrimPrefix(trimmed, embeddedManifestMarker))
				if rest != "" {
					cleaned = append(cleaned, rest)
				}
				continue
			}
			return nil, fmt.Errorf("%w: leading comment does not begin with %s", ErrManifestInvalid, embeddedManifestMarker)
		}
		cleaned = append(cleaned, trimmed)
	}
	if !foundMarker {
		return nil, fmt.Errorf("%w: missing %s marker", ErrManifestInvalid, embeddedManifestMarker)
	}
	rawJSON := strings.TrimSpace(strings.Join(cleaned, "\n"))
	if rawJSON == "" {
		return nil, fmt.Errorf("%w: empty embedded manifest JSON", ErrManifestInvalid)
	}
	return ParseManifestJSON([]byte(rawJSON))
}

func (m *Manifest) normalize() {
	m.Role = PluginRole(strings.ToLower(strings.TrimSpace(string(m.Role))))
	m.EntryLang = EntryLang(strings.ToLower(strings.TrimSpace(string(m.EntryLang))))
	if m.EntryLang == "" && m.Entry != "" {
		switch strings.ToLower(filepath.Ext(m.Entry)) {
		case ".ts", ".mts":
			m.EntryLang = EntryLangTS
		case ".js", ".mjs":
			m.EntryLang = EntryLangJS
		}
	}
	if m.EntryLang == "" {
		m.EntryLang = EntryLangJS
	}

	m.Exports = normalizeStringList(m.Exports, false)
	m.Permissions = normalizeManifestPermissions(m.Permissions)
}

func normalizeManifestPermissions(p ManifestPermissions) ManifestPermissions {
	p = cloneManifestPermissions(p)
	p.Network.Hosts = normalizeHostList(p.Network.Hosts)
	p.Network.DeriveHostsFromConfig = normalizeStringList(p.Network.DeriveHostsFromConfig, false)
	p.Secrets = normalizeStringList(p.Secrets, false)
	p.OptionalSecrets = normalizeStringList(p.OptionalSecrets, false)
	p.CryptoHMACSecrets = normalizeStringList(p.CryptoHMACSecrets, false)
	for i := range p.AuthBindings {
		p.AuthBindings[i] = normalizeAuthBinding(p.AuthBindings[i])
	}
	if p.IMAP != nil {
		cp := *p.IMAP
		cp.FromConfigHostKey = strings.TrimSpace(cp.FromConfigHostKey)
		cp.FromConfigPortKey = strings.TrimSpace(cp.FromConfigPortKey)
		cp.FromConfigUsernameKey = strings.TrimSpace(cp.FromConfigUsernameKey)
		cp.SecretRef = strings.TrimSpace(cp.SecretRef)
		p.IMAP = &cp
	}
	return p
}

func normalizeAuthBinding(b AuthBinding) AuthBinding {
	b.SecretRef = strings.TrimSpace(b.SecretRef)
	b.FromConfigKey = strings.TrimSpace(b.FromConfigKey)
	b.RepoConfigKey = strings.TrimSpace(b.RepoConfigKey)
	b.RepoStreams = normalizeStringList(b.RepoStreams, false)
	b.Scheme = strings.ToLower(strings.TrimSpace(b.Scheme))
	b.Host = strings.ToLower(strings.TrimSpace(b.Host))
	b.Port = strings.TrimSpace(b.Port)
	if b.FromConfigKey == "" && b.Port == "" {
		b.Port = defaultPortForScheme(b.Scheme)
	}
	methods := make([]string, 0, len(b.Methods))
	for _, m := range b.Methods {
		m = strings.ToUpper(strings.TrimSpace(m))
		if m != "" && !slices.Contains(methods, m) {
			methods = append(methods, m)
		}
	}
	slices.Sort(methods)
	b.Methods = methods

	// R2: Preserve URL path bytes losslessly (NEVER TrimSpace on exact_paths or path_prefixes).
	b.ExactPaths = normalizePathList(b.ExactPaths)

	prefixes := make([]string, 0, len(b.PathPrefixes)+1)
	if b.PathPrefix != "" {
		prefixes = append(prefixes, b.PathPrefix)
	}
	for _, p := range b.PathPrefixes {
		if p != "" && !slices.Contains(prefixes, p) {
			prefixes = append(prefixes, p)
		}
	}
	slices.Sort(prefixes)
	b.PathPrefix = ""
	b.PathPrefixes = prefixes

	b.AllowedQueryParams = normalizeStringList(b.AllowedQueryParams, false)
	b.HeaderName = strings.TrimSpace(b.HeaderName)
	b.HeaderTemplate = strings.TrimSpace(b.HeaderTemplate)
	return b
}

// Validate checks all static security invariants of the manifest.
func (m *Manifest) Validate() error {
	if m == nil {
		return fmt.Errorf("%w: nil manifest", ErrManifestInvalid)
	}
	if m.SchemaVersion != SupportedManifestVersion {
		return fmt.Errorf("%w: unsupported schema_version %d", ErrManifestInvalid, m.SchemaVersion)
	}
	if m.ID == "" {
		return fmt.Errorf("%w: id is required", ErrManifestInvalid)
	}
	if strings.ContainsAny(m.ID, " \t\r\n/\\") {
		return fmt.Errorf("%w: invalid id %q", ErrManifestInvalid, m.ID)
	}
	if m.Name == "" {
		return fmt.Errorf("%w: name is required", ErrManifestInvalid)
	}
	if m.Version == "" {
		return fmt.Errorf("%w: version is required", ErrManifestInvalid)
	}
	if !m.Role.IsValid() {
		return fmt.Errorf("%w: role must be %q or %q, got %q", ErrManifestInvalid, RoleSource, RoleTarget, m.Role)
	}
	if !m.EntryLang.IsValid() {
		return fmt.Errorf("%w: entry_lang must be %q or %q, got %q", ErrManifestInvalid, EntryLangJS, EntryLangTS, m.EntryLang)
	}
	if m.Role == RoleTarget && m.Permissions.Network.AllowPublicRedirects {
		return fmt.Errorf("%w: target plugins cannot enable allow_public_redirects", ErrManifestInvalid)
	}
	if m.Permissions.Network.MaxRedirects < 0 {
		return fmt.Errorf("%w: max_redirects must be >= 0", ErrManifestInvalid)
	}
	hostSet := make(map[string]struct{}, len(m.Permissions.Network.Hosts))
	for _, host := range m.Permissions.Network.Hosts {
		if err := validateAllowlistHostPattern(host); err != nil {
			return fmt.Errorf("%w: invalid host %q: %v", ErrManifestInvalid, host, err)
		}
		hostSet[strings.ToLower(strings.TrimSpace(host))] = struct{}{}
	}
	secretSet := make(map[string]struct{}, len(m.Permissions.Secrets))
	for _, s := range m.Permissions.Secrets {
		if s == "" {
			return fmt.Errorf("%w: secret name cannot be empty", ErrManifestInvalid)
		}
		secretSet[s] = struct{}{}
	}
	optionalSeen := make(map[string]struct{}, len(m.Permissions.OptionalSecrets))
	for _, optRef := range m.Permissions.OptionalSecrets {
		trimmed := strings.TrimSpace(optRef)
		if trimmed == "" {
			return fmt.Errorf("%w: optional_secrets entry cannot be empty", ErrManifestInvalid)
		}
		if _, dup := optionalSeen[trimmed]; dup {
			return fmt.Errorf("%w: optional_secrets contains duplicate entry %q", ErrManifestInvalid, trimmed)
		}
		optionalSeen[trimmed] = struct{}{}
		if _, ok := secretSet[trimmed]; !ok {
			return fmt.Errorf("%w: optional_secrets entry %q must be declared in permissions.secrets", ErrManifestInvalid, trimmed)
		}
	}
	for _, hmacRef := range m.Permissions.CryptoHMACSecrets {
		if _, ok := secretSet[hmacRef]; !ok {
			return fmt.Errorf("%w: crypto_hmac_secrets entry %q must be declared in permissions.secrets", ErrManifestInvalid, hmacRef)
		}
	}
	deriveKeySet := make(map[string]struct{}, len(m.Permissions.Network.DeriveHostsFromConfig))
	for _, dk := range m.Permissions.Network.DeriveHostsFromConfig {
		deriveKeySet[dk] = struct{}{}
	}
	for i, b := range m.Permissions.AuthBindings {
		if err := validateAuthBindingWithDeriveKeys(b, secretSet, deriveKeySet, hostSet); err != nil {
			return fmt.Errorf("%w: auth_bindings[%d]: %v", ErrManifestInvalid, i, err)
		}
	}
	if m.Permissions.IMAP != nil {
		if err := validateIMAPPermissions(m.Role, m.Permissions.IMAP, secretSet, optionalSeen); err != nil {
			return err
		}
	}
	if m.Limits.RunTimeoutMS < 0 || m.Limits.MemoryLimitBytes < 0 || m.Limits.MaxResponseBytes < 0 || m.Limits.MaxReturnBytes < 0 {
		return fmt.Errorf("%w: limits must be non-negative", ErrManifestInvalid)
	}
	if err := validateManifestKindLabels(m.Role, m.KindLabels); err != nil {
		return err
	}
	if len(m.ConfigSchema) > 0 && !json.Valid(m.ConfigSchema) {
		return fmt.Errorf("%w: config_schema must be valid JSON", ErrManifestInvalid)
	}
	return nil
}

func hasManifestControlOrNUL(s string) bool {
	for _, r := range s {
		if r == 0 || (r >= 0 && r < 0x20) || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validateIMAPPermissions(
	role PluginRole,
	imapPerm *IMAPPermissions,
	secretSet map[string]struct{},
	optionalSet map[string]struct{},
) error {
	if imapPerm == nil {
		return nil
	}
	if role != RoleSource {
		return fmt.Errorf("%w: permissions.imap is only allowed for %q plugins", ErrManifestInvalid, RoleSource)
	}
	if !imapPerm.RequireTLS {
		return fmt.Errorf("%w: permissions.imap.require_tls must be true", ErrManifestInvalid)
	}
	for name, val := range map[string]string{
		"from_config_host_key":     imapPerm.FromConfigHostKey,
		"from_config_port_key":     imapPerm.FromConfigPortKey,
		"from_config_username_key": imapPerm.FromConfigUsernameKey,
		"secret_ref":               imapPerm.SecretRef,
	} {
		if val == "" || hasManifestControlOrNUL(val) {
			return fmt.Errorf("%w: permissions.imap.%s must be a non-empty string without control characters", ErrManifestInvalid, name)
		}
	}
	if _, ok := secretSet[imapPerm.SecretRef]; !ok {
		return fmt.Errorf("%w: permissions.imap.secret_ref %q must be declared in permissions.secrets", ErrManifestInvalid, imapPerm.SecretRef)
	}
	if _, isOpt := optionalSet[imapPerm.SecretRef]; isOpt {
		return fmt.Errorf("%w: permissions.imap.secret_ref %q cannot be listed in permissions.optional_secrets", ErrManifestInvalid, imapPerm.SecretRef)
	}
	return nil
}

const (
	DefaultIMAPPort      = 993
	MaxIMAPUsernameBytes = 256
)

// ValidateIMAPHost validates and normalizes an IMAP server domain name (rejecting IP literals,
// loopback names, schemes, ports, paths, whitespace, and control characters).
func ValidateIMAPHost(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("IMAP host is required")
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == 0 {
			return "", fmt.Errorf("IMAP host must not contain whitespace or control characters")
		}
	}
	if strings.Contains(trimmed, "://") || strings.ContainsAny(trimmed, ":/\\?#@*[]") {
		return "", fmt.Errorf("IMAP host %q must be a bare domain name without scheme, port, or path", trimmed)
	}
	if _, err := netip.ParseAddr(trimmed); err == nil {
		return "", fmt.Errorf("IMAP host %q must be a domain name, not an IP literal", trimmed)
	}
	if net.ParseIP(trimmed) != nil {
		return "", fmt.Errorf("IMAP host %q must be a domain name, not an IP literal", trimmed)
	}
	host := strings.TrimSuffix(strings.ToLower(trimmed), ".")
	if host == "" || strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return "", fmt.Errorf("IMAP host %q is not a valid domain name", trimmed)
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil || ascii == "" {
		return "", fmt.Errorf("IMAP host %q is not a valid domain name", trimmed)
	}
	ascii = strings.ToLower(strings.TrimSuffix(ascii, "."))
	if len(ascii) > 253 {
		return "", fmt.Errorf("IMAP host %q exceeds maximum domain length", trimmed)
	}
	if _, err := netip.ParseAddr(ascii); err == nil {
		return "", fmt.Errorf("IMAP host %q must be a domain name, not an IP literal", trimmed)
	}
	if isLoopbackHost(ascii) {
		return "", fmt.Errorf("IMAP host %q cannot be a loopback address", trimmed)
	}
	labels := strings.Split(ascii, ".")
	if len(labels) < 2 {
		return "", fmt.Errorf("IMAP host %q must be a fully-qualified domain name", trimmed)
	}
	for _, label := range labels {
		if len(label) < 1 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("IMAP host %q contains invalid domain label %q", trimmed, label)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return "", fmt.Errorf("IMAP host %q contains invalid character in label %q", trimmed, label)
			}
		}
	}
	// Reject all-numeric final labels (which also blocks shorthand IPv4 literals like 127.1 or 10.1).
	lastLabel := labels[len(labels)-1]
	allDigits := true
	for i := 0; i < len(lastLabel); i++ {
		if lastLabel[i] < '0' || lastLabel[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return "", fmt.Errorf("IMAP host %q must be a domain name, not an IP literal", trimmed)
	}
	return ascii, nil
}

// ValidateIMAPPort validates an IMAP port value (integer in 1..65535).
func ValidateIMAPPort(val any) (int, error) {
	var port int64
	switch n := val.(type) {
	case int:
		port = int64(n)
	case int32:
		port = int64(n)
	case int64:
		port = n
	case uint:
		if uint64(n) > 65535 {
			return 0, fmt.Errorf("IMAP port must be between 1 and 65535")
		}
		port = int64(n)
	case uint32:
		port = int64(n)
	case uint64:
		if n > 65535 {
			return 0, fmt.Errorf("IMAP port must be between 1 and 65535")
		}
		port = int64(n)
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < 1 || n > 65535 {
			return 0, fmt.Errorf("IMAP port must be an integer between 1 and 65535")
		}
		port = int64(n)
	case json.Number:
		parsed, err := strconv.ParseInt(strings.TrimSpace(n.String()), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("IMAP port must be an integer between 1 and 65535")
		}
		port = parsed
	default:
		return 0, fmt.Errorf("IMAP port must be an integer between 1 and 65535, got %T", val)
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("IMAP port %d must be between 1 and 65535", port)
	}
	return int(port), nil
}

// ValidateIMAPUsername validates an IMAP login username (non-empty after trim, <= 256 bytes, no CR/LF/NUL).
func ValidateIMAPUsername(raw string) (string, error) {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return "", fmt.Errorf("IMAP username must not contain CR, LF, or NUL characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("IMAP username is required")
	}
	if len(trimmed) > MaxIMAPUsernameBytes {
		return "", fmt.Errorf("IMAP username exceeds maximum length of %d bytes", MaxIMAPUsernameBytes)
	}
	return trimmed, nil
}

// ResolveIMAPConfig validates the backend IMAP config fields declared by permissions.imap
// (independent of UI validation) and returns the canonical ApprovedIMAPEndpoint and username.
func ResolveIMAPConfig(m *Manifest, config map[string]any) (*ApprovedIMAPEndpoint, string, error) {
	if m == nil || m.Permissions.IMAP == nil {
		return nil, "", nil
	}
	imapPerm := m.Permissions.IMAP

	rawHostVal, ok := lookupConfigValue(config, imapPerm.FromConfigHostKey)
	if !ok || rawHostVal == nil {
		return nil, "", fmt.Errorf("%w: config key %q (IMAP host) is required", ErrManifestInvalid, imapPerm.FromConfigHostKey)
	}
	rawHostStr, ok := rawHostVal.(string)
	if !ok {
		return nil, "", fmt.Errorf("%w: config key %q must be a string", ErrManifestInvalid, imapPerm.FromConfigHostKey)
	}
	host, err := ValidateIMAPHost(rawHostStr)
	if err != nil {
		return nil, "", fmt.Errorf("%w: config key %q: %v", ErrManifestInvalid, imapPerm.FromConfigHostKey, err)
	}

	port := DefaultIMAPPort
	if rawPortVal, hasPort := lookupConfigValue(config, imapPerm.FromConfigPortKey); hasPort && rawPortVal != nil {
		p, err := ValidateIMAPPort(rawPortVal)
		if err != nil {
			return nil, "", fmt.Errorf("%w: config key %q: %v", ErrManifestInvalid, imapPerm.FromConfigPortKey, err)
		}
		port = p
	}

	rawUserVal, ok := lookupConfigValue(config, imapPerm.FromConfigUsernameKey)
	if !ok || rawUserVal == nil {
		return nil, "", fmt.Errorf("%w: config key %q (IMAP username) is required", ErrManifestInvalid, imapPerm.FromConfigUsernameKey)
	}
	rawUserStr, ok := rawUserVal.(string)
	if !ok {
		return nil, "", fmt.Errorf("%w: config key %q must be a string", ErrManifestInvalid, imapPerm.FromConfigUsernameKey)
	}
	username, err := ValidateIMAPUsername(rawUserStr)
	if err != nil {
		return nil, "", fmt.Errorf("%w: config key %q: %v", ErrManifestInvalid, imapPerm.FromConfigUsernameKey, err)
	}

	return &ApprovedIMAPEndpoint{
		Host:      host,
		Port:      port,
		SecretRef: imapPerm.SecretRef,
	}, username, nil
}

// DeriveIMAPEndpointFromConfig validates and derives the canonical ApprovedIMAPEndpoint from config.
func DeriveIMAPEndpointFromConfig(m *Manifest, config map[string]any) (*ApprovedIMAPEndpoint, error) {
	ep, _, err := ResolveIMAPConfig(m, config)
	return ep, err
}

func validateManifestKindLabels(role PluginRole, kindLabels map[string]string) error {
	if len(kindLabels) == 0 {
		return nil
	}
	if role != RoleSource {
		return fmt.Errorf("%w: kind_labels is only allowed for %q plugins", ErrManifestInvalid, RoleSource)
	}
	if len(kindLabels) > MaxManifestKindLabels {
		return fmt.Errorf("%w: kind_labels exceeds maximum of %d entries", ErrManifestInvalid, MaxManifestKindLabels)
	}
	for k, v := range kindLabels {
		if k == "" {
			return fmt.Errorf("%w: kind_labels key cannot be empty", ErrManifestInvalid)
		}
		if k != strings.TrimSpace(k) {
			return fmt.Errorf("%w: kind_labels key %q must not have leading or trailing whitespace", ErrManifestInvalid, k)
		}
		if hasManifestControlOrNUL(k) {
			return fmt.Errorf("%w: kind_labels key %q must not contain control characters", ErrManifestInvalid, k)
		}
		if len(k) > MaxManifestKindKeyBytes {
			return fmt.Errorf("%w: kind_labels key %q exceeds %d bytes", ErrManifestInvalid, k, MaxManifestKindKeyBytes)
		}
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: kind_labels value for %q must be non-empty", ErrManifestInvalid, k)
		}
		if hasManifestControlOrNUL(v) {
			return fmt.Errorf("%w: kind_labels value for %q must not contain control characters", ErrManifestInvalid, k)
		}
		if utf8.RuneCountInString(v) > MaxManifestKindLabelRunes {
			return fmt.Errorf("%w: kind_labels value for %q exceeds %d characters", ErrManifestInvalid, k, MaxManifestKindLabelRunes)
		}
	}
	return nil
}

func validateAuthBinding(b AuthBinding, secretSet map[string]struct{}) error {
	return validateAuthBindingWithDeriveKeys(b, secretSet, nil, nil)
}

func isAllowedGitHubRepoStream(stream string) bool {
	switch stream {
	case "issues", "pulls", "releases":
		return true
	default:
		return false
	}
}

func validateAuthBindingWithDeriveKeys(
	b AuthBinding,
	secretSet map[string]struct{},
	deriveKeySet map[string]struct{},
	allowedHostSet map[string]struct{},
) error {
	if b.SecretRef == "" {
		return fmt.Errorf("secret_ref is required")
	}
	if secretSet != nil {
		if _, ok := secretSet[b.SecretRef]; !ok {
			return fmt.Errorf("secret_ref %q not declared in permissions.secrets", b.SecretRef)
		}
	}
	if len(b.Methods) == 0 {
		return fmt.Errorf("methods must not be empty")
	}
	if b.HeaderName == "" {
		return fmt.Errorf("header_name is required")
	}
	if !strings.Contains(b.HeaderTemplate, "{{secret}}") {
		return fmt.Errorf("header_template must contain {{secret}}")
	}
	if b.FromConfigKey != "" && b.RepoConfigKey != "" {
		return fmt.Errorf("from_config_key and repo_config_key are mutually exclusive")
	}
	if b.FromConfigKey != "" {
		if deriveKeySet != nil {
			if _, ok := deriveKeySet[b.FromConfigKey]; !ok {
				return fmt.Errorf("from_config_key %q must be declared in permissions.network.derive_hosts_from_config", b.FromConfigKey)
			}
		}
		if len(b.RepoStreams) > 0 {
			return fmt.Errorf("from_config_key binding must not specify repo_streams")
		}
		if b.RequirePublicOnly {
			return fmt.Errorf("from_config_key binding must not specify require_public_only")
		}
		if b.Scheme != "" || b.Host != "" || b.Port != "" || len(b.ExactPaths) > 0 || b.PathPrefix != "" || len(b.PathPrefixes) > 0 {
			return fmt.Errorf("from_config_key binding must not specify static scheme/host/port/path rules")
		}
		return nil
	}
	if b.RepoConfigKey != "" {
		if len(b.ExactPaths) > 0 || b.PathPrefix != "" || len(b.PathPrefixes) > 0 {
			return fmt.Errorf("repo_config_key binding must not specify static exact_paths/path_prefix/path_prefixes")
		}
		if b.Scheme != "https" {
			return fmt.Errorf("repo_config_key binding requires scheme https, got %q", b.Scheme)
		}
		if b.Host != "api.github.com" {
			return fmt.Errorf("repo_config_key binding requires host api.github.com, got %q", b.Host)
		}
		if allowedHostSet != nil {
			if _, ok := allowedHostSet[b.Host]; !ok {
				return fmt.Errorf("repo_config_key host %q must be declared in permissions.network.hosts", b.Host)
			}
		}
		if b.Port != "" && b.Port != "443" {
			return fmt.Errorf("repo_config_key binding requires port 443, got %q", b.Port)
		}
		if len(b.Methods) != 1 || b.Methods[0] != "GET" {
			return fmt.Errorf("repo_config_key binding only permits methods [\"GET\"], got %v", b.Methods)
		}
		if !b.DisallowQueryExact {
			return fmt.Errorf("repo_config_key binding requires disallow_query_on_exact=true")
		}
		if !b.RequirePublicOnly {
			return fmt.Errorf("repo_config_key binding requires require_public_only=true")
		}
		if len(b.RepoStreams) == 0 {
			return fmt.Errorf("repo_config_key binding requires non-empty repo_streams")
		}
		for _, stream := range b.RepoStreams {
			if !isAllowedGitHubRepoStream(stream) {
				return fmt.Errorf("repo_config_key binding contains disallowed stream %q", stream)
			}
		}
		if len(b.AllowedQueryParams) == 0 {
			return fmt.Errorf("repo_config_key binding requires non-empty allowed_query_params")
		}
		return nil
	}
	if len(b.RepoStreams) > 0 {
		return fmt.Errorf("repo_streams is only allowed when repo_config_key is set")
	}
	if b.Scheme != "http" && b.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https, got %q", b.Scheme)
	}
	if b.Host == "" || strings.ContainsAny(b.Host, "/* \t\r\n") {
		return fmt.Errorf("host %q must be an exact hostname", b.Host)
	}
	if b.Port == "" {
		return fmt.Errorf("port is required")
	}
	if len(b.ExactPaths) == 0 && len(b.PathPrefixes) == 0 {
		return fmt.Errorf("at least one exact_paths or path_prefixes rule is required")
	}
	for _, p := range b.ExactPaths {
		if !strings.HasPrefix(p, "/") || hasUnsafeRawPath(p) {
			return fmt.Errorf("invalid exact path %q", p)
		}
	}
	for _, p := range b.PathPrefixes {
		if !strings.HasPrefix(p, "/") || hasUnsafeRawPath(p) {
			return fmt.Errorf("invalid path prefix %q", p)
		}
	}
	return nil
}

func validateAllowlistHostPattern(h string) error {
	if h == "" || h == "*" || strings.ContainsAny(h, " \t\r\n/:@") {
		return fmt.Errorf("disallowed host pattern")
	}
	if strings.HasPrefix(h, "*.") {
		rest := h[2:]
		if rest == "" || strings.Contains(rest, "*") || strings.HasPrefix(rest, ".") || strings.HasSuffix(rest, ".") || strings.Contains(rest, "..") {
			return fmt.Errorf("malformed wildcard host")
		}
		if !strings.Contains(rest, ".") {
			return fmt.Errorf("wildcard host %q must include at least two domain labels", h)
		}
		return nil
	}
	if strings.Contains(h, "*") {
		return fmt.Errorf("wildcard only allowed as leading '*.'")
	}
	return nil
}

// ComputeArtifactHash returns the lowercase hex SHA-256 digest of the raw single-file plugin bytes.
func ComputeArtifactHash(artifactBytes []byte) string {
	sum := sha256.Sum256(artifactBytes)
	return hex.EncodeToString(sum[:])
}

// ComputeManifestHash returns a deterministic SHA-256 digest of the normalized manifest.
func ComputeManifestHash(m *Manifest) (string, error) {
	if err := m.Validate(); err != nil {
		return "", err
	}
	cp := *m
	cp.KindLabels = maps.Clone(m.KindLabels)
	cp.normalize()
	raw, err := json.Marshal(cp)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// DeriveNetworkTargetsFromConfig extracts authorized dynamic hosts and exact loopback ip:port
// addresses from user configuration keys listed in permissions.network.derive_hosts_from_config.
func DeriveNetworkTargetsFromConfig(m *Manifest, config map[string]any) (hosts []string, loopbackAddrs []string, err error) {
	if m == nil || len(m.Permissions.Network.DeriveHostsFromConfig) == 0 || len(config) == 0 {
		return nil, nil, nil
	}
	hostSet := make(map[string]struct{})
	loopSet := make(map[string]struct{})

	for _, key := range m.Permissions.Network.DeriveHostsFromConfig {
		val, ok := lookupConfigValue(config, key)
		if !ok || val == nil {
			continue
		}
		urls, err := extractStringValues(val)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: config key %q: %v", ErrManifestInvalid, key, err)
		}
		for _, rawURL := range urls {
			if rawURL == "" {
				continue
			}
			if rawURL != strings.TrimSpace(rawURL) {
				return nil, nil, fmt.Errorf("%w: config key %q URL %q must not have leading/trailing whitespace", ErrManifestInvalid, key, ScrubURLUserinfo(rawURL))
			}
			u, err := url.Parse(rawURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
				return nil, nil, fmt.Errorf("%w: config key %q contains invalid URL %q", ErrManifestInvalid, key, ScrubURLUserinfo(rawURL))
			}
			host := strings.ToLower(u.Hostname())
			port := u.Port()
			if port == "" {
				port = defaultPortForScheme(u.Scheme)
			}
			if isLoopbackHost(host) {
				if !m.Permissions.Network.AllowLoopbackConfig {
					return nil, nil, fmt.Errorf("%w: loopback URL %q requires allow_loopback_config", ErrDerivedHostNotAuthorized, ScrubURLUserinfo(rawURL))
				}
				// Record exact host/ip:port for loopback authorization.
				loopTarget := normalizeLoopbackAddr(host, port)
				loopSet[loopTarget] = struct{}{}
				hostSet[strings.TrimSuffix(host, ".")] = struct{}{}
				continue
			}
			hostSet[host] = struct{}{}
		}
	}

	hosts = make([]string, 0, len(hostSet))
	for h := range hostSet {
		hosts = append(hosts, h)
	}
	slices.Sort(hosts)

	loopbackAddrs = make([]string, 0, len(loopSet))
	for a := range loopSet {
		loopbackAddrs = append(loopbackAddrs, a)
	}
	slices.Sort(loopbackAddrs)
	return hosts, loopbackAddrs, nil
}

// ResolveAuthBindings resolves static and config-derived (from_config_key / repo_config_key)
// 5-tuple auth bindings into concrete exact-match AuthBindings for approval and NetworkGuard enforcement.
func ResolveAuthBindings(m *Manifest, config map[string]any) (staticBindings []AuthBinding, derivedBindings []AuthBinding, err error) {
	if m == nil || len(m.Permissions.AuthBindings) == 0 {
		return nil, nil, nil
	}
	for _, b := range m.Permissions.AuthBindings {
		nb := normalizeAuthBinding(b)
		if nb.FromConfigKey == "" && nb.RepoConfigKey == "" {
			staticBindings = append(staticBindings, nb)
			continue
		}
		if len(config) == 0 {
			continue
		}
		if nb.RepoConfigKey != "" {
			val, ok := lookupConfigValue(config, nb.RepoConfigKey)
			if !ok || val == nil {
				continue
			}
			rawRepos, err := extractStringValues(val)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: auth_binding repo_config_key %q: %v", ErrManifestInvalid, nb.RepoConfigKey, err)
			}
			repoSet := make(map[string]struct{}, len(rawRepos))
			canonicalRepos := make([]string, 0, len(rawRepos))
			for _, rawRepo := range rawRepos {
				canonical, err := parseAndNormalizeGitHubRepo(rawRepo)
				if err != nil {
					return nil, nil, fmt.Errorf("%w: auth_binding repo_config_key %q: %v", ErrManifestInvalid, nb.RepoConfigKey, err)
				}
				if _, seen := repoSet[canonical]; !seen {
					repoSet[canonical] = struct{}{}
					canonicalRepos = append(canonicalRepos, canonical)
				}
			}
			slices.Sort(canonicalRepos)
			for _, canonical := range canonicalRepos {
				metaPath := "/repos/" + canonical
				prefixes := make([]string, 0, len(nb.RepoStreams))
				for _, stream := range nb.RepoStreams {
					prefixes = append(prefixes, metaPath+"/"+stream)
				}
				concrete := normalizeAuthBinding(AuthBinding{
					SecretRef:          nb.SecretRef,
					Optional:           nb.Optional,
					RequirePublicOnly:  nb.RequirePublicOnly,
					Scheme:             nb.Scheme,
					Host:               nb.Host,
					Port:               nb.Port,
					Methods:            slices.Clone(nb.Methods),
					ExactPaths:         []string{metaPath},
					DisallowQueryExact: nb.DisallowQueryExact,
					PathPrefixes:       prefixes,
					AllowedQueryParams: slices.Clone(nb.AllowedQueryParams),
					HeaderName:         nb.HeaderName,
					HeaderTemplate:     nb.HeaderTemplate,
				})
				derivedBindings = append(derivedBindings, concrete)
			}
			continue
		}
		val, ok := lookupConfigValue(config, nb.FromConfigKey)
		if !ok || val == nil {
			continue
		}
		urls, err := extractStringValues(val)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: auth_binding from_config_key %q: %v", ErrManifestInvalid, nb.FromConfigKey, err)
		}
		for _, rawURL := range urls {
			if rawURL == "" {
				continue
			}
			if rawURL != strings.TrimSpace(rawURL) {
				return nil, nil, fmt.Errorf("%w: auth_binding from_config_key %q URL %q must not have leading/trailing whitespace", ErrManifestInvalid, nb.FromConfigKey, rawURL)
			}
			u, err := url.Parse(rawURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
				return nil, nil, fmt.Errorf("%w: auth_binding from_config_key %q invalid URL %q", ErrManifestInvalid, nb.FromConfigKey, rawURL)
			}
			host := strings.ToLower(u.Hostname())
			port := u.Port()
			if port == "" {
				port = defaultPortForScheme(u.Scheme)
			}
			if isLoopbackHost(host) && !m.Permissions.Network.AllowLoopbackConfig {
				return nil, nil, fmt.Errorf("%w: loopback URL %q requires allow_loopback_config", ErrDerivedHostNotAuthorized, rawURL)
			}
			exactPath := u.Path
			if exactPath == "" {
				exactPath = "/"
			}
			if !strings.HasPrefix(exactPath, "/") || hasUnsafeRawPath(exactPath) || (u.RawPath != "" && hasUnsafeRawPath(u.RawPath)) {
				return nil, nil, fmt.Errorf("%w: auth_binding from_config_key %q has unsafe path %q", ErrManifestInvalid, nb.FromConfigKey, exactPath)
			}
			concrete := normalizeAuthBinding(AuthBinding{
				SecretRef:          nb.SecretRef,
				Optional:           nb.Optional,
				RequirePublicOnly:  nb.RequirePublicOnly,
				Scheme:             u.Scheme,
				Host:               host,
				Port:               port,
				Methods:            slices.Clone(nb.Methods),
				ExactPaths:         []string{exactPath},
				DisallowQueryExact: nb.DisallowQueryExact,
				AllowedQueryParams: slices.Clone(nb.AllowedQueryParams),
				HeaderName:         nb.HeaderName,
				HeaderTemplate:     nb.HeaderTemplate,
			})
			derivedBindings = append(derivedBindings, concrete)
		}
	}
	return staticBindings, derivedBindings, nil
}

func parseAndNormalizeGitHubRepo(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("repository entry must not be empty")
	}
	if raw != strings.TrimSpace(raw) || strings.ContainsAny(raw, " \t\r\n%?#@\\:") {
		return "", fmt.Errorf("invalid repository %q", raw)
	}
	if strings.Contains(raw, "..") {
		return "", fmt.Errorf("repository %q must not contain '..'", raw)
	}
	if strings.Count(raw, "/") != 1 {
		return "", fmt.Errorf("repository %q must be formatted as <owner>/<repo>", raw)
	}
	owner, repo, _ := strings.Cut(raw, "/")
	if !isValidGitHubOwner(owner) || !isValidGitHubRepoName(repo) {
		return "", fmt.Errorf("invalid repository %q", raw)
	}
	return strings.ToLower(owner) + "/" + strings.ToLower(repo), nil
}

func isValidGitHubOwner(owner string) bool {
	if len(owner) < 1 || len(owner) > 39 {
		return false
	}
	for i := 0; i < len(owner); i++ {
		c := owner[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if i == 0 || i == len(owner)-1 {
			if !isAlnum {
				return false
			}
		} else if !isAlnum && c != '-' {
			return false
		}
	}
	return true
}

func isValidGitHubRepoName(repo string) bool {
	if len(repo) < 1 || len(repo) > 100 || repo == "." || repo == ".." || strings.Contains(repo, "..") {
		return false
	}
	for i := 0; i < len(repo); i++ {
		c := repo[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlnum && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// NormalizeAuthBinding returns a canonicalized copy of b with normalized casing,
// default ports, sorted unique lists, and lossless URL paths (R2).
func NormalizeAuthBinding(b AuthBinding) AuthBinding {
	return normalizeAuthBinding(b)
}

// CanonicalAuthBindingKey encodes every normalized field of a 5-tuple AuthBinding
// into a deterministic JSON string without ambiguity.
func CanonicalAuthBindingKey(b AuthBinding) string {
	n := normalizeAuthBinding(b)
	raw, err := json.Marshal(n)
	if err != nil {
		return fmt.Sprintf("%+v", n)
	}
	return string(raw)
}

// DerivedTargetsPreview captures the canonical, deterministic set of config-derived
// network hosts, exact loopback ip:port targets, resolved 5-tuple auth bindings,
// and approved read-only IMAP endpoint for a normalized manifest + config pair,
// bound to a canonical SHA-256 Fingerprint (N1).
type DerivedTargetsPreview struct {
	Hosts        []string              `json:"hosts"`
	Loopbacks    []string              `json:"loopbacks"`
	AuthBindings []AuthBinding         `json:"auth_bindings"`
	IMAPEndpoint *ApprovedIMAPEndpoint `json:"imap_endpoint,omitempty"`
	Fingerprint  string                `json:"fingerprint"`
}

type derivedTargetsFingerprintPayload struct {
	Hosts        []string              `json:"hosts"`
	Loopbacks    []string              `json:"loopbacks"`
	AuthBindings []AuthBinding         `json:"auth_bindings"`
	IMAPEndpoint *ApprovedIMAPEndpoint `json:"imap_endpoint,omitempty"`
}

// PreviewDerivedTargets normalizes a copy of m identically to backend approval logic,
// resolves all config-derived hosts, exact loopback addresses, 5-tuple auth bindings, and
// IMAP endpoint, and computes a deterministic SHA-256 hex fingerprint covering the complete derived set (N1).
func PreviewDerivedTargets(m *Manifest, config map[string]any) (DerivedTargetsPreview, error) {
	if m == nil {
		return DerivedTargetsPreview{}, fmt.Errorf("%w: nil manifest", ErrManifestInvalid)
	}
	cp := *m
	cp.Exports = slices.Clone(m.Exports)
	cp.Permissions = cloneManifestPermissions(m.Permissions)
	cp.KindLabels = maps.Clone(m.KindLabels)
	cp.normalize()
	if err := cp.Validate(); err != nil {
		return DerivedTargetsPreview{}, err
	}

	hosts, loopbacks, err := DeriveNetworkTargetsFromConfig(&cp, config)
	if err != nil {
		return DerivedTargetsPreview{}, err
	}
	_, derivedAuthBindings, err := ResolveAuthBindings(&cp, config)
	if err != nil {
		return DerivedTargetsPreview{}, err
	}
	imapEndpoint, err := DeriveIMAPEndpointFromConfig(&cp, config)
	if err != nil {
		return DerivedTargetsPreview{}, err
	}

	canonicalAuth := canonicalizeAuthBindings(derivedAuthBindings)
	payloadHosts := hosts
	if payloadHosts == nil {
		payloadHosts = []string{}
	}
	payloadLoopbacks := loopbacks
	if payloadLoopbacks == nil {
		payloadLoopbacks = []string{}
	}
	payloadAuth := canonicalAuth
	if payloadAuth == nil {
		payloadAuth = []AuthBinding{}
	}

	raw, err := json.Marshal(derivedTargetsFingerprintPayload{
		Hosts:        payloadHosts,
		Loopbacks:    payloadLoopbacks,
		AuthBindings: payloadAuth,
		IMAPEndpoint: imapEndpoint,
	})
	if err != nil {
		return DerivedTargetsPreview{}, fmt.Errorf("marshal derived targets fingerprint payload: %w", err)
	}
	sum := sha256.Sum256(raw)

	return DerivedTargetsPreview{
		Hosts:        hosts,
		Loopbacks:    loopbacks,
		AuthBindings: canonicalAuth,
		IMAPEndpoint: imapEndpoint,
		Fingerprint:  hex.EncodeToString(sum[:]),
	}, nil
}

// ComputeDerivedTargetsFingerprint returns the canonical SHA-256 fingerprint for all
// config-derived targets of (m, config).
func ComputeDerivedTargetsFingerprint(m *Manifest, config map[string]any) (string, error) {
	preview, err := PreviewDerivedTargets(m, config)
	if err != nil {
		return "", err
	}
	return preview.Fingerprint, nil
}

func canonicalizeAuthBindings(bindings []AuthBinding) []AuthBinding {
	if len(bindings) == 0 {
		return nil
	}
	type keyedBinding struct {
		key     string
		binding AuthBinding
	}
	seen := make(map[string]struct{}, len(bindings))
	items := make([]keyedBinding, 0, len(bindings))
	for _, b := range bindings {
		nb := normalizeAuthBinding(b)
		key := CanonicalAuthBindingKey(nb)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, keyedBinding{key: key, binding: nb})
	}
	slices.SortFunc(items, func(a, b keyedBinding) int {
		return strings.Compare(a.key, b.key)
	})
	out := make([]AuthBinding, len(items))
	for i, item := range items {
		out[i] = item.binding
	}
	return out
}

// NewApprovalRecord builds a user approval snapshot bound to the exact artifact SHA-256,
// normalized manifest permissions, and current config-derived hosts/loopback addresses.
func NewApprovalRecord(m *Manifest, artifactBytes []byte, config map[string]any, now time.Time) (*ApprovalRecord, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	cp := *m
	cp.Exports = slices.Clone(m.Exports)
	cp.Permissions = cloneManifestPermissions(m.Permissions)
	cp.KindLabels = maps.Clone(m.KindLabels)
	cp.normalize()

	manifestHash, err := ComputeManifestHash(&cp)
	if err != nil {
		return nil, err
	}
	preview, err := PreviewDerivedTargets(&cp, config)
	if err != nil {
		return nil, err
	}
	allHosts := mergeUniqueSorted(cp.Permissions.Network.Hosts, preview.Hosts)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return &ApprovalRecord{
		PluginID:                   cp.ID,
		ApprovedRole:               cp.Role,
		ArtifactHash:               ComputeArtifactHash(artifactBytes),
		ManifestHash:               manifestHash,
		ApprovedPermissions:        cloneManifestPermissions(cp.Permissions),
		ApprovedHosts:              allHosts,
		ApprovedLoopbackAddrs:      preview.Loopbacks,
		ApprovedDerivedAuthBinding: preview.AuthBindings,
		ApprovedIMAPEndpoint:       cloneApprovedIMAPEndpoint(preview.IMAPEndpoint),
		ApprovedAt:                 now.UTC(),
	}, nil
}

// UpdateApprovalDerivedTargets incrementally updates ONLY the config-derived hosts, loopback
// addresses, and derived auth bindings on an existing ApprovalRecord (R3).
// It strictly requires the artifact SHA-256, plugin ID, role, and normalized static manifest hash
// to match the previously approved snapshot; any static manifest modification or permission
// expansion is rejected so the user must perform a full re-authorization flow.
func UpdateApprovalDerivedTargets(
	m *Manifest,
	artifactBytes []byte,
	config map[string]any,
	current *ApprovalRecord,
	now time.Time,
) (*ApprovalRecord, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if current == nil {
		return nil, ErrApprovalRequired
	}
	cp := *m
	cp.normalize()

	if current.PluginID != cp.ID {
		return nil, fmt.Errorf("%w: %w: approval plugin_id %q does not match manifest id %q", ErrApprovalRequired, ErrPermissionExpanded, current.PluginID, cp.ID)
	}
	if current.ApprovedRole != "" && current.ApprovedRole != cp.Role {
		return nil, fmt.Errorf("%w: %w: role changed from %q to %q", ErrApprovalRequired, ErrPermissionExpanded, current.ApprovedRole, cp.Role)
	}
	actualArtifactHash := ComputeArtifactHash(artifactBytes)
	if !strings.EqualFold(actualArtifactHash, current.ArtifactHash) {
		return nil, fmt.Errorf("%w: %w: expected %s, got %s", ErrApprovalRequired, ErrArtifactHashMismatch, current.ArtifactHash, actualArtifactHash)
	}
	actualManifestHash, err := ComputeManifestHash(&cp)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(actualManifestHash, current.ManifestHash) {
		return nil, fmt.Errorf("%w: %w: static manifest changed (expected hash %s, got %s); full re-authorization required", ErrApprovalRequired, ErrPermissionExpanded, current.ManifestHash, actualManifestHash)
	}

	approvedPerms := normalizeManifestPermissions(current.ApprovedPermissions)
	if reason, expanded := checkPermissionsExpanded(approvedPerms, cp.Permissions); expanded {
		return nil, fmt.Errorf("%w: %w: %s", ErrApprovalRequired, ErrPermissionExpanded, reason)
	}

	preview, err := PreviewDerivedTargets(&cp, config)
	if err != nil {
		return nil, err
	}
	allHosts := mergeUniqueSorted(approvedPerms.Network.Hosts, preview.Hosts)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return &ApprovalRecord{
		PluginID:                     current.PluginID,
		ApprovedRole:                 current.ApprovedRole,
		ArtifactHash:                 current.ArtifactHash,
		ManifestHash:                 current.ManifestHash,
		ApprovedPermissions:          cloneManifestPermissions(current.ApprovedPermissions),
		ApprovedHosts:                allHosts,
		ApprovedLoopbackAddrs:        preview.Loopbacks,
		ApprovedDerivedAuthBinding:   preview.AuthBindings,
		ApprovedIMAPEndpoint:         cloneApprovedIMAPEndpoint(preview.IMAPEndpoint),
		IMAPCredentialBoundEndpoint:  current.IMAPCredentialBoundEndpoint,
		IMAPCredentialBoundSecretRef: current.IMAPCredentialBoundSecretRef,
		ApprovedAt:                   now.UTC(),
	}, nil
}

// VerifyApproval enforces zero-trust re-authorization checks before compiling or executing
// a plugin. It rejects if:
//  1. the single-file artifact SHA-256 hash differs from approval;
//  2. the manifest expands any permission (hosts, redirects, loopback, secrets, auth bindings, HMAC, derived keys);
//  3. the normalized static manifest SHA-256 hash differs from approval.ManifestHash;
//  4. user config derives any host or loopback address not present in the approved snapshot.
func VerifyApproval(m *Manifest, artifactBytes []byte, config map[string]any, approval *ApprovalRecord) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if approval == nil {
		return ErrApprovalRequired
	}
	cp := *m
	cp.KindLabels = maps.Clone(m.KindLabels)
	cp.normalize()

	if approval.PluginID != cp.ID {
		return fmt.Errorf("%w: approval plugin_id %q does not match manifest id %q", ErrApprovalRequired, approval.PluginID, cp.ID)
	}
	if approval.ApprovedRole != "" && approval.ApprovedRole != cp.Role {
		return fmt.Errorf("%w: %w: role changed from %q to %q", ErrApprovalRequired, ErrPermissionExpanded, approval.ApprovedRole, cp.Role)
	}
	actualHash := ComputeArtifactHash(artifactBytes)
	if !strings.EqualFold(actualHash, approval.ArtifactHash) {
		return fmt.Errorf("%w: %w: expected %s, got %s", ErrApprovalRequired, ErrArtifactHashMismatch, approval.ArtifactHash, actualHash)
	}

	approvedPerms := normalizeManifestPermissions(approval.ApprovedPermissions)

	if reason, expanded := checkPermissionsExpanded(approvedPerms, cp.Permissions); expanded {
		return fmt.Errorf("%w: %w: %s", ErrApprovalRequired, ErrPermissionExpanded, reason)
	}

	if expectedManifestHash := strings.TrimSpace(approval.ManifestHash); expectedManifestHash != "" {
		actualManifestHash, err := ComputeManifestHash(&cp)
		if err != nil {
			return err
		}
		if !strings.EqualFold(actualManifestHash, expectedManifestHash) {
			return fmt.Errorf("%w: %w: static manifest changed (expected hash %s, got %s)", ErrApprovalRequired, ErrManifestHashMismatch, expectedManifestHash, actualManifestHash)
		}
	}

	derivedHosts, derivedLoopbacks, err := DeriveNetworkTargetsFromConfig(&cp, config)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrApprovalRequired, err)
	}

	approvedHostSet := make(map[string]struct{}, len(approval.ApprovedHosts))
	for _, h := range approval.ApprovedHosts {
		approvedHostSet[strings.ToLower(strings.TrimSpace(h))] = struct{}{}
	}
	for _, h := range derivedHosts {
		if _, ok := approvedHostSet[h]; !ok {
			return fmt.Errorf("%w: %w: host %q", ErrApprovalRequired, ErrDerivedHostNotAuthorized, h)
		}
	}

	approvedLoopSet := make(map[string]struct{}, len(approval.ApprovedLoopbackAddrs))
	for _, addr := range approval.ApprovedLoopbackAddrs {
		approvedLoopSet[strings.ToLower(strings.TrimSpace(addr))] = struct{}{}
	}
	for _, addr := range derivedLoopbacks {
		if _, ok := approvedLoopSet[addr]; !ok {
			return fmt.Errorf("%w: %w: loopback %q", ErrApprovalRequired, ErrDerivedHostNotAuthorized, addr)
		}
	}

	_, derivedAuthBindings, err := ResolveAuthBindings(&cp, config)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrApprovalRequired, err)
	}
	if len(derivedAuthBindings) > 0 {
		approvedDerived := make([]AuthBinding, len(approval.ApprovedDerivedAuthBinding))
		for i, b := range approval.ApprovedDerivedAuthBinding {
			approvedDerived[i] = normalizeAuthBinding(b)
		}
		for _, cur := range derivedAuthBindings {
			if !authBindingCoveredBy(cur, approvedDerived) {
				return fmt.Errorf("%w: %w: derived auth binding for %s://%s:%s", ErrApprovalRequired, ErrDerivedHostNotAuthorized, cur.Scheme, cur.Host, cur.Port)
			}
		}
	}

	if cp.Permissions.IMAP != nil {
		derivedIMAP, err := DeriveIMAPEndpointFromConfig(&cp, config)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrApprovalRequired, err)
		}
		if approval.ApprovedIMAPEndpoint == nil ||
			!strings.EqualFold(derivedIMAP.Host, strings.TrimSpace(approval.ApprovedIMAPEndpoint.Host)) ||
			derivedIMAP.Port != approval.ApprovedIMAPEndpoint.Port ||
			derivedIMAP.SecretRef != strings.TrimSpace(approval.ApprovedIMAPEndpoint.SecretRef) {
			return fmt.Errorf("%w: %w: imap endpoint %s:%d", ErrApprovalRequired, ErrDerivedHostNotAuthorized, derivedIMAP.Host, derivedIMAP.Port)
		}
	}
	return nil
}

func checkPermissionsExpanded(approved, current ManifestPermissions) (string, bool) {
	if !isSubset(current.Network.Hosts, approved.Network.Hosts) {
		return "static network hosts expanded", true
	}
	if !isSubset(current.Network.DeriveHostsFromConfig, approved.Network.DeriveHostsFromConfig) {
		return "derive_hosts_from_config keys expanded", true
	}
	if current.Network.AllowPublicRedirects && !approved.Network.AllowPublicRedirects {
		return "allow_public_redirects enabled", true
	}
	if current.Network.AllowPublicRedirects && effectiveMaxRedirects(current.Network) > effectiveMaxRedirects(approved.Network) {
		return "max_redirects increased", true
	}
	if current.Network.AllowLoopbackConfig && !approved.Network.AllowLoopbackConfig {
		return "allow_loopback_config enabled", true
	}
	if !isSubset(current.Secrets, approved.Secrets) {
		return "secrets expanded", true
	}
	if !isSubset(current.CryptoHMACSecrets, approved.CryptoHMACSecrets) {
		return "crypto_hmac_secrets expanded", true
	}
	for _, cur := range current.AuthBindings {
		if !authBindingCoveredBy(cur, approved.AuthBindings) {
			return fmt.Sprintf("auth_binding for secret %q on %s://%s expanded", cur.SecretRef, cur.Scheme, cur.Host), true
		}
	}
	if current.IMAP != nil {
		if approved.IMAP == nil {
			return "imap permission added", true
		}
		if *current.IMAP != *approved.IMAP {
			return "imap permission changed", true
		}
	}
	return "", false
}

func authBindingCoveredBy(cur AuthBinding, approved []AuthBinding) bool {
	for _, a := range approved {
		if a.SecretRef != cur.SecretRef ||
			a.FromConfigKey != cur.FromConfigKey ||
			a.RepoConfigKey != cur.RepoConfigKey ||
			a.Optional != cur.Optional ||
			a.Scheme != cur.Scheme ||
			a.Host != cur.Host ||
			a.Port != cur.Port ||
			!strings.EqualFold(a.HeaderName, cur.HeaderName) ||
			a.HeaderTemplate != cur.HeaderTemplate {
			continue
		}
		if a.RequirePublicOnly && !cur.RequirePublicOnly {
			continue
		}
		if !isSubset(cur.RepoStreams, a.RepoStreams) {
			continue
		}
		if !isSubset(cur.Methods, a.Methods) {
			continue
		}
		if !isSubset(cur.ExactPaths, a.ExactPaths) {
			continue
		}
		if !isSubset(cur.PathPrefixes, a.PathPrefixes) {
			continue
		}
		if a.DisallowQueryExact && !cur.DisallowQueryExact {
			continue
		}
		if len(a.AllowedQueryParams) > 0 {
			if len(cur.AllowedQueryParams) == 0 || !isSubset(cur.AllowedQueryParams, a.AllowedQueryParams) {
				continue
			}
		}
		return true
	}
	return false
}

func effectiveMaxRedirects(n NetworkPermissions) int {
	if !n.AllowPublicRedirects {
		return 0
	}
	if n.MaxRedirects <= 0 {
		return DefaultMaxRedirects
	}
	if n.MaxRedirects > MaxPublicRedirectsCeil {
		return MaxPublicRedirectsCeil
	}
	return n.MaxRedirects
}

func cloneManifestPermissions(p ManifestPermissions) ManifestPermissions {
	out := ManifestPermissions{
		Network: NetworkPermissions{
			Hosts:                 slices.Clone(p.Network.Hosts),
			DeriveHostsFromConfig: slices.Clone(p.Network.DeriveHostsFromConfig),
			AllowPublicRedirects:  p.Network.AllowPublicRedirects,
			MaxRedirects:          p.Network.MaxRedirects,
			AllowLoopbackConfig:   p.Network.AllowLoopbackConfig,
		},
		Secrets:           slices.Clone(p.Secrets),
		OptionalSecrets:   slices.Clone(p.OptionalSecrets),
		CryptoHMACSecrets: slices.Clone(p.CryptoHMACSecrets),
		AuthBindings:      make([]AuthBinding, len(p.AuthBindings)),
	}
	if p.IMAP != nil {
		cp := *p.IMAP
		out.IMAP = &cp
	}
	for i, b := range p.AuthBindings {
		out.AuthBindings[i] = AuthBinding{
			SecretRef:          b.SecretRef,
			FromConfigKey:      b.FromConfigKey,
			RepoConfigKey:      b.RepoConfigKey,
			RepoStreams:        slices.Clone(b.RepoStreams),
			Optional:           b.Optional,
			RequirePublicOnly:  b.RequirePublicOnly,
			Scheme:             b.Scheme,
			Host:               b.Host,
			Port:               b.Port,
			Methods:            slices.Clone(b.Methods),
			ExactPaths:         slices.Clone(b.ExactPaths),
			DisallowQueryExact: b.DisallowQueryExact,
			PathPrefix:         b.PathPrefix,
			PathPrefixes:       slices.Clone(b.PathPrefixes),
			AllowedQueryParams: slices.Clone(b.AllowedQueryParams),
			HeaderName:         b.HeaderName,
			HeaderTemplate:     b.HeaderTemplate,
		}
	}
	return out
}

func cloneApprovedIMAPEndpoint(ep *ApprovedIMAPEndpoint) *ApprovedIMAPEndpoint {
	if ep == nil {
		return nil
	}
	cp := *ep
	return &cp
}

func isSubset(sub, super []string) bool {
	if len(sub) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(super))
	for _, s := range super {
		set[s] = struct{}{}
	}
	for _, s := range sub {
		if _, ok := set[s]; !ok {
			return false
		}
	}
	return true
}

func normalizeHostList(items []string) []string {
	return normalizeStringList(items, true)
}

func normalizePathList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func normalizeStringList(items []string, lower bool) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, s := range items {
		s = strings.TrimSpace(s)
		if lower {
			s = strings.ToLower(s)
		}
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func mergeUniqueSorted(a, b []string) []string {
	set := make(map[string]struct{}, len(a)+len(b))
	for _, s := range a {
		if s != "" {
			set[s] = struct{}{}
		}
	}
	for _, s := range b {
		if s != "" {
			set[s] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func lookupConfigValue(cfg map[string]any, key string) (any, bool) {
	if v, ok := cfg[key]; ok {
		return v, true
	}
	parts := strings.Split(key, ".")
	if len(parts) <= 1 {
		return nil, false
	}
	var cur any = cfg
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, exists := m[p]
		if !exists {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func extractStringValues(val any) ([]string, error) {
	switch x := val.(type) {
	case string:
		return []string{x}, nil
	case []string:
		return x, nil
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("expected string element, got %T", item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string or string slice, got %T", val)
	}
}

func defaultPortForScheme(scheme string) string {
	switch strings.ToLower(scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func isLocalhostName(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" {
		return true
	}
	if !strings.HasSuffix(h, ".localhost") {
		return false
	}
	prefix := strings.TrimSuffix(h, ".localhost")
	if prefix == "" || strings.HasPrefix(prefix, ".") || strings.HasSuffix(prefix, ".") {
		return false
	}
	for _, label := range strings.Split(prefix, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

func isLoopbackHost(host string) bool {
	if isLocalhostName(host) {
		return true
	}
	h := strings.ToLower(strings.TrimSpace(host))
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

func normalizeLoopbackAddr(host, port string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if addr, err := netip.ParseAddr(h); err == nil {
		h = addr.Unmap().String()
	}
	return net.JoinHostPort(h, port)
}
