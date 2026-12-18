package plugins

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Sentinel errors for manifest, approval, runtime lifecycle, and network security guards.
var (
	ErrManifestInvalid            = errors.New("plugins: invalid manifest")
	ErrApprovalRequired           = errors.New("plugins: user approval required")
	ErrArtifactHashMismatch       = errors.New("plugins: artifact SHA-256 hash mismatch")
	ErrPermissionExpanded         = errors.New("plugins: manifest permissions expanded")
	ErrDerivedHostNotAuthorized   = errors.New("plugins: config-derived host not authorized")
	ErrDerivedFingerprintMismatch = errors.New("plugins: derived targets fingerprint mismatch")
	ErrJITEnabled                 = errors.New("plugins: moejs JIT must be disabled")
	ErrDynamicImportDisallowed    = errors.New("plugins: static or dynamic module imports are disallowed")
	ErrConcurrentCall             = errors.New("plugins: concurrent or reentrant call on same instance")
	ErrRunExpired                 = errors.New("plugins: run context expired or generation superseded")
	ErrInstanceDisabled           = errors.New("plugins: plugin instance is disabled")
	ErrInstanceClosed             = errors.New("plugins: plugin instance is closed")
	ErrReturnTooLarge             = errors.New("plugins: return value exceeds max byte limit")
	ErrInputTooLarge              = errors.New("plugins: input value exceeds max byte limit")
	ErrSecretNotAuthorized        = errors.New("plugins: secret reference not authorized")
	ErrSecretNotFound             = errors.New("plugins: secret not configured")
	ErrRedactionUnavailable       = errors.New("plugins: secret backend unavailable for redaction")
	ErrUnsupportedRoleCapability  = errors.New("plugins: capability not available for plugin role")
	ErrPromiseUnsettled           = errors.New("plugins: exported async hook returned an unsettled promise")

	// Pre-send / pre-hop network policy rejections (blocked target receives 0 requests).
	ErrSSRFBlocked           = errors.New("plugins: SSRF blocked")
	ErrDomainDenied          = errors.New("plugins: domain not in allowlist")
	ErrRedirectBlocked       = errors.New("plugins: redirect blocked")
	ErrRepoNotVerifiedPublic = errors.New("plugins: repository not verified public in current run")

	// Post-response network rejections (upstream received request; 0 bytes exposed to JS).
	ErrResponseTooLarge     = errors.New("plugins: response exceeds max byte limit")
	ErrUnsupportedEncoding  = errors.New("plugins: unsupported or stacked Content-Encoding")
	ErrRepoPrivateForbidden = errors.New("plugins: private repository is forbidden")
)

// NetworkErrorPhase is the stable machine-readable phase enum defined in docs/specs/moejs-plugins.md §4.5.
type NetworkErrorPhase string

const (
	PhaseSSRFBlocked         NetworkErrorPhase = "ssrf_blocked"
	PhaseDomainDenied        NetworkErrorPhase = "domain_denied"
	PhaseRedirectBlocked     NetworkErrorPhase = "redirect_blocked"
	PhaseResponseTooLarge    NetworkErrorPhase = "response_too_large"
	PhaseUnsupportedEncoding NetworkErrorPhase = "unsupported_encoding"
	PhaseDNS                 NetworkErrorPhase = "dns"
	PhaseConnectRefused      NetworkErrorPhase = "connect_refused"
	PhaseTLSError            NetworkErrorPhase = "tls_error"
	PhaseTimeout             NetworkErrorPhase = "timeout"
	PhaseReadInterrupted     NetworkErrorPhase = "read_interrupted"
	PhaseNetworkError        NetworkErrorPhase = "network_error"
)

// NetworkError carries a structured error_phase, redacted message, delivery uncertainty flag,
// and an unwrappable underlying sentinel error.
type NetworkError struct {
	Phase       NetworkErrorPhase `json:"error_phase"`
	Message     string            `json:"message"`
	MayHaveSent bool              `json:"may_have_sent"`
	Err         error             `json:"-"`
}

func (e *NetworkError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Message != "" {
		prefix := string(e.Phase) + ": "
		if e.Phase != "" && strings.HasPrefix(e.Message, prefix) {
			return e.Message
		}
		if e.Phase != "" {
			return prefix + e.Message
		}
		return e.Message
	}
	if e.Err != nil {
		msg := cleanNetworkErrorMessage(e.Phase, e.Err.Error())
		if e.Phase != "" {
			return fmt.Sprintf("%s: %s", e.Phase, msg)
		}
		return msg
	}
	return string(e.Phase)
}

func cleanNetworkErrorMessage(phase NetworkErrorPhase, raw string) string {
	msg := strings.TrimSpace(ScrubURLUserinfo(raw))
	if msg == "" {
		return ""
	}
	phasePrefix := string(phase) + ": "
	for phase != "" && strings.HasPrefix(msg, phasePrefix) {
		msg = strings.TrimSpace(strings.TrimPrefix(msg, phasePrefix))
	}
	var redundantPrefixes []string
	switch phase {
	case PhaseSSRFBlocked:
		redundantPrefixes = []string{ErrSSRFBlocked.Error() + ": "}
	case PhaseDomainDenied:
		redundantPrefixes = []string{ErrDomainDenied.Error() + ": "}
	case PhaseRedirectBlocked:
		redundantPrefixes = []string{ErrRedirectBlocked.Error() + ": "}
	case PhaseResponseTooLarge:
		redundantPrefixes = []string{ErrResponseTooLarge.Error() + ": "}
	case PhaseUnsupportedEncoding:
		redundantPrefixes = []string{ErrUnsupportedEncoding.Error() + ": "}
	}
	for _, p := range redundantPrefixes {
		if strings.HasPrefix(msg, p) {
			trimmed := strings.TrimSpace(strings.TrimPrefix(msg, p))
			if trimmed != "" {
				msg = trimmed
			}
		}
	}
	return msg
}

func (e *NetworkError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// RedactedError wraps an error with a redacted Error() message while preserving Unwrap()
// so callers can still match sentinel errors via errors.Is / errors.As.
type RedactedError struct {
	message string
	cause   error
}

// WrapRedactedError returns a RedactedError with the redacted text while preserving err for Unwrap().
func WrapRedactedError(err error, redactor *Redactor) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if redactor != nil {
		msg = redactor.RedactString(msg)
	}
	if existing, ok := err.(*RedactedError); ok && existing.message == msg {
		return existing
	}
	return &RedactedError{
		message: msg,
		cause:   err,
	}
}

func (e *RedactedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return e.message
}

func (e *RedactedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// ClassifyNetworkError maps an HTTP/network error to a stable NetworkErrorPhase and
// reports whether the request may already have reached the upstream server.
func ClassifyNetworkError(err error) (NetworkErrorPhase, bool) {
	if err == nil {
		return "", false
	}
	var netErr *NetworkError
	if errors.As(err, &netErr) && netErr.Phase != "" {
		return netErr.Phase, netErr.MayHaveSent
	}
	switch {
	case errors.Is(err, ErrSSRFBlocked):
		return PhaseSSRFBlocked, false
	case errors.Is(err, ErrDomainDenied), errors.Is(err, ErrRepoNotVerifiedPublic):
		return PhaseDomainDenied, false
	case errors.Is(err, ErrRepoPrivateForbidden):
		return PhaseDomainDenied, true
	case errors.Is(err, ErrRedirectBlocked):
		return PhaseRedirectBlocked, false
	case errors.Is(err, ErrResponseTooLarge):
		return PhaseResponseTooLarge, true
	case errors.Is(err, ErrUnsupportedEncoding):
		return PhaseUnsupportedEncoding, true
	case errors.Is(err, ErrSecretNotAuthorized), errors.Is(err, ErrRedactionUnavailable):
		return PhaseNetworkError, false
	case errors.Is(err, ErrRunExpired):
		return PhaseTimeout, false
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, os.ErrDeadlineExceeded):
		return PhaseTimeout, true
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsTimeout {
			return PhaseTimeout, false
		}
		return PhaseDNS, false
	}

	if errors.Is(err, syscall.ECONNREFUSED) {
		return PhaseConnectRefused, false
	}

	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	if errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || errors.As(err, &certInvalid) {
		return PhaseTLSError, false
	}
	// Check wrapped TLS / record header errors by error text when concrete tls.RecordHeaderError is wrapped.
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "tls:") || strings.Contains(lower, "x509:") {
		return PhaseTLSError, false
	}

	var nErr net.Error
	if errors.As(err, &nErr) && nErr.Timeout() {
		return PhaseTimeout, true
	}

	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return PhaseReadInterrupted, true
	}

	var uErr *url.Error
	if errors.As(err, &uErr) && uErr.Err != nil && uErr.Err != err {
		return ClassifyNetworkError(uErr.Err)
	}

	return PhaseNetworkError, true
}

// NetworkDiagnostic records a bounded diagnostic entry for network rejections/errors (F17).
type NetworkDiagnostic struct {
	Timestamp   time.Time         `json:"timestamp"`
	Method      string            `json:"method"`
	URL         string            `json:"url"`
	Phase       NetworkErrorPhase `json:"error_phase"`
	MayHaveSent bool              `json:"may_have_sent"`
	Message     string            `json:"message"`
	Err         error             `json:"-"`
}

// LogEntry records a redacted, bounded plugin log entry (F17).
type LogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
}

// RingBuffer is a fixed-capacity, goroutine-safe circular buffer used for bounded diagnostics (F17).
type RingBuffer[T any] struct {
	mu    sync.Mutex
	items []T
	cap   int
	start int
	count int
	total uint64
}

// NewRingBuffer creates a fixed-capacity RingBuffer (capacity < 1 defaults to 64).
func NewRingBuffer[T any](capacity int) *RingBuffer[T] {
	if capacity < 1 {
		capacity = 64
	}
	return &RingBuffer[T]{
		items: make([]T, capacity),
		cap:   capacity,
	}
}

// Push appends item, overwriting the oldest entry when full.
func (r *RingBuffer[T]) Push(item T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total++
	if r.count < r.cap {
		idx := (r.start + r.count) % r.cap
		r.items[idx] = item
		r.count++
		return
	}
	r.items[r.start] = item
	r.start = (r.start + 1) % r.cap
}

// TotalPushed returns the monotonic count of items ever pushed into the buffer.
func (r *RingBuffer[T]) TotalPushed() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// SnapshotSince returns a chronological copy of items currently in the buffer pushed after since.
func (r *RingBuffer[T]) SnapshotSince(since uint64) []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.total <= since || r.count == 0 {
		return nil
	}
	delta := r.total - since
	n := r.count
	if delta < uint64(n) {
		n = int(delta)
	}
	skip := r.count - n
	out := make([]T, n)
	for i := 0; i < n; i++ {
		out[i] = r.items[(r.start+skip+i)%r.cap]
	}
	return out
}

// Snapshot returns a chronological copy of all items currently in the buffer.
func (r *RingBuffer[T]) Snapshot() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]T, r.count)
	for i := 0; i < r.count; i++ {
		out[i] = r.items[(r.start+i)%r.cap]
	}
	return out
}

// Len returns the number of items currently stored.
func (r *RingBuffer[T]) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// Cap returns the fixed capacity of the ring buffer.
func (r *RingBuffer[T]) Cap() int {
	return r.cap
}

// Clear resets the ring buffer without reallocating its backing slice.
func (r *RingBuffer[T]) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	var zero T
	for i := range r.items {
		r.items[i] = zero
	}
	r.start = 0
	r.count = 0
}
