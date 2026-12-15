package mcpserver

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

const (
	DefaultHost           = "127.0.0.1"
	DefaultPath           = "/mcp"
	DefaultSecretKey      = "mcp.external.bearer_token"
	DefaultServerName     = "postperch"
	DefaultSessionTimeout = 30 * time.Minute

	tokenEntropyBytes = 32 // 256 bits of cryptographic entropy
	minStoredTokenLen = 43 // base64.RawURLEncoding length for 32 bytes
)

// EnableOptions configures the local loopback Streamable HTTP MCP listener.
type EnableOptions struct {
	// Host must be empty (defaults to 127.0.0.1) or one of "127.0.0.1", "::1", or "localhost".
	Host string
	// Port selects the TCP port to bind. Zero lets the OS assign an ephemeral loopback port.
	Port int
	// Path sets the HTTP endpoint path (defaults to "/mcp").
	Path string
}

type normalizedListenConfig struct {
	canonicalHost string
	network       string
	bindIP        string
	port          int
	path          string
}

func normalizeEnableOptions(opts EnableOptions) (normalizedListenConfig, error) {
	canonicalHost, network, bindIP, err := validateListenHost(opts.Host)
	if err != nil {
		return normalizedListenConfig{}, err
	}
	if opts.Port < 0 || opts.Port > 65535 {
		return normalizedListenConfig{}, domain.InvalidArgument("port must be between 0 and 65535")
	}
	path, err := normalizeListenPath(opts.Path)
	if err != nil {
		return normalizedListenConfig{}, err
	}
	return normalizedListenConfig{
		canonicalHost: canonicalHost,
		network:       network,
		bindIP:        bindIP,
		port:          opts.Port,
		path:          path,
	}, nil
}

func validateListenHost(raw string) (canonicalHost, network, bindIP string, err error) {
	if raw == "" {
		return DefaultHost, "tcp4", DefaultHost, nil
	}
	if strings.TrimSpace(raw) != raw {
		return "", "", "", domain.InvalidArgument(fmt.Sprintf("host %q must be a loopback address (127.0.0.1, ::1, or localhost)", raw))
	}
	switch strings.ToLower(raw) {
	case "127.0.0.1":
		return "127.0.0.1", "tcp4", "127.0.0.1", nil
	case "::1", "[::1]":
		return "::1", "tcp6", "::1", nil
	case "localhost":
		return "localhost", "tcp4", "127.0.0.1", nil
	default:
		return "", "", "", domain.InvalidArgument(fmt.Sprintf("non-loopback host %q is forbidden; only 127.0.0.1, ::1, or localhost is allowed", raw))
	}
}

func normalizeListenPath(raw string) (string, error) {
	if raw == "" {
		return DefaultPath, nil
	}
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n?#") || !strings.HasPrefix(raw, "/") {
		return "", domain.InvalidArgument(fmt.Sprintf("invalid MCP endpoint path %q", raw))
	}
	return raw, nil
}

func formatEndpoint(canonicalHost string, port int, path string) string {
	hostPart := canonicalHost
	if canonicalHost == "::1" {
		hostPart = "[::1]"
	}
	return fmt.Sprintf("http://%s:%d%s", hostPart, port, path)
}

func buildAllowedHosts(canonicalHost string, port int) []string {
	portStr := strconv.Itoa(port)
	switch canonicalHost {
	case "::1":
		return []string{
			"[::1]:" + portStr,
			"localhost:" + portStr,
		}
	case "localhost":
		return []string{
			"localhost:" + portStr,
			"127.0.0.1:" + portStr,
		}
	default:
		return []string{
			"127.0.0.1:" + portStr,
			"localhost:" + portStr,
		}
	}
}

// isAllowedHost verifies that the HTTP Host header exactly matches the actual bound
// loopback address and port (rejecting DNS rebinding, wrong ports, missing ports, and
// non-loopback hosts).
func isAllowedHost(reqHost string, allowedHosts []string) bool {
	if reqHost == "" || strings.TrimSpace(reqHost) != reqHost {
		return false
	}
	for _, allowed := range allowedHosts {
		if strings.HasPrefix(allowed, "localhost:") {
			if strings.EqualFold(reqHost, allowed) {
				return true
			}
			continue
		}
		if reqHost == allowed {
			return true
		}
	}
	return false
}

// isAllowedOrigin allows missing Origin headers (local CLI / desktop agent clients) and
// strictly validates any present Origin header to be an http/https loopback origin
// (127.0.0.1, localhost, or [::1], with an optional valid TCP port). Rejects "null",
// multiple Origin headers, paths/queries/fragments, and all non-loopback origins.
func isAllowedOrigin(origins []string) bool {
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	raw := origins[0]
	if raw == "" || strings.TrimSpace(raw) != raw || strings.EqualFold(raw, "null") {
		return false
	}
	if strings.ContainsAny(raw, "?#\\\r\n\t ") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.Host == "" {
		return false
	}
	prefixLen := len(scheme) + len("://")
	if len(raw) <= prefixLen || !strings.EqualFold(raw[:prefixLen], scheme+"://") || raw[prefixLen:] != u.Host {
		return false
	}
	return isLoopbackOriginHost(u.Host)
}

func isLoopbackOriginHost(hostPort string) bool {
	if hostPort == "" || strings.HasSuffix(hostPort, ":") {
		return false
	}
	if strings.HasPrefix(hostPort, "[") {
		if hostPort == "[::1]" {
			return true
		}
		if strings.HasPrefix(hostPort, "[::1]:") {
			return isValidPortString(hostPort[len("[::1]:"):])
		}
		return false
	}
	host, port, hasPort := strings.Cut(hostPort, ":")
	if hasPort {
		if strings.Contains(port, ":") || !isValidPortString(port) {
			return false
		}
	}
	return host == "127.0.0.1" || strings.EqualFold(host, "localhost")
}

func isValidPortString(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func generateBearerToken() (string, error) {
	buf := make([]byte, tokenEntropyBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("mcpserver: generate random bearer token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func isValidStoredToken(token string) bool {
	if len(token) < minStoredTokenLen {
		return false
	}
	return !strings.ContainsAny(token, " \t\r\n")
}

func verifyBearerToken(authHeaders []string, expected string) bool {
	if expected == "" || len(authHeaders) != 1 {
		return false
	}
	scheme, presented, ok := strings.Cut(authHeaders[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || presented == "" {
		return false
	}
	if strings.ContainsAny(presented, " \t\r\n") {
		return false
	}
	gotDigest := sha256.Sum256([]byte(presented))
	wantDigest := sha256.Sum256([]byte(expected))
	digestMatch := subtle.ConstantTimeCompare(gotDigest[:], wantDigest[:])
	exactMatch := subtle.ConstantTimeCompare([]byte(presented), []byte(expected))
	return digestMatch == 1 && exactMatch == 1
}

// decodeStrictJSONObject decodes raw tool arguments strictly as a single JSON object,
// rejecting unknown fields, non-object payloads (including null/arrays/primitives),
// and trailing JSON tokens.
func decodeStrictJSONObject(raw json.RawMessage, dst any, allowEmpty bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if allowEmpty {
			return nil
		}
		return domain.InvalidArgument("arguments must be a JSON object")
	}
	if trimmed[0] != '{' {
		return domain.InvalidArgument("arguments must be a JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return domain.InvalidArgument(fmt.Sprintf("invalid arguments: %v", err))
	}

	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return domain.InvalidArgument("invalid arguments: unexpected trailing JSON token")
	}
	return nil
}
