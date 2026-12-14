package plugins

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const RedactedPlaceholder = "[REDACTED]"

// Redactor replaces registered secrets and their encoded variants with [REDACTED].
// It handles raw values, composed header values, case-insensitive mixed byte-by-byte %XX
// and double-encoded %25XX sequences, and Base64 variants (Std/RawStd/URL/RawURL).
type Redactor struct {
	mu       sync.RWMutex
	rawSet   map[string]struct{}
	patterns [][]byte // deduplicated raw + base64 patterns, sorted longest-first
}

// NewRedactor creates a Redactor initialized with the given secret values.
func NewRedactor(secrets ...string) *Redactor {
	r := &Redactor{
		rawSet: make(map[string]struct{}),
	}
	for _, s := range secrets {
		r.AddSecret(s)
	}
	return r
}

// AddSecret registers a secret (or composed credential header value) and its Base64 variants.
func (r *Redactor) AddSecret(secret string) {
	if r == nil || secret == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	added := false
	addPattern := func(p string) {
		if p == "" {
			return
		}
		if _, exists := r.rawSet[p]; exists {
			return
		}
		r.rawSet[p] = struct{}{}
		added = true
	}

	addPattern(secret)
	rawBytes := []byte(secret)
	addPattern(base64.StdEncoding.EncodeToString(rawBytes))
	addPattern(base64.RawStdEncoding.EncodeToString(rawBytes))
	addPattern(base64.URLEncoding.EncodeToString(rawBytes))
	addPattern(base64.RawURLEncoding.EncodeToString(rawBytes))

	if !added {
		return
	}

	patterns := make([][]byte, 0, len(r.rawSet))
	for p := range r.rawSet {
		patterns = append(patterns, []byte(p))
	}
	sort.Slice(patterns, func(i, j int) bool {
		if len(patterns[i]) != len(patterns[j]) {
			return len(patterns[i]) > len(patterns[j])
		}
		return string(patterns[i]) < string(patterns[j])
	})
	r.patterns = patterns
}

// RedactString replaces all occurrences of registered secrets (including mixed-case %XX,
// %25XX, and Base64 forms) with [REDACTED].
func (r *Redactor) RedactString(s string) string {
	if r == nil || s == "" {
		return s
	}
	r.mu.RLock()
	patterns := r.patterns
	r.mu.RUnlock()
	if len(patterns) == 0 {
		return s
	}
	out, changed := redactBytesWithPatterns([]byte(s), patterns)
	if !changed {
		return s
	}
	return string(out)
}

// RedactBytes redacts secrets in a byte slice, returning a newly allocated slice when modified
// or a copy when unchanged if needed. Callers may safely expose the returned slice to JS.
func (r *Redactor) RedactBytes(b []byte) []byte {
	if r == nil || len(b) == 0 {
		return b
	}
	r.mu.RLock()
	patterns := r.patterns
	r.mu.RUnlock()
	if len(patterns) == 0 {
		return b
	}
	out, changed := redactBytesWithPatterns(b, patterns)
	if !changed {
		return b
	}
	return out
}

// RedactAndTruncate ALWAYS redacts secrets before truncating to maxBytes, preventing
// truncation from splitting a secret and leaking its unredacted prefix/suffix.
func (r *Redactor) RedactAndTruncate(s string, maxBytes int) string {
	redacted := r.RedactString(s)
	if maxBytes <= 0 || len(redacted) <= maxBytes {
		return redacted
	}
	return truncateUTF8(redacted, maxBytes)
}

// RedactStatus redacts the reason phrase of an HTTP resp.Status string while preserving
// the leading "<statusCode> " prefix expected by net/http and moejs/webapi statusText().
func (r *Redactor) RedactStatus(status string, statusCode int) string {
	if r == nil || status == "" {
		return status
	}
	prefix := strconv.Itoa(statusCode) + " "
	if strings.HasPrefix(status, prefix) {
		reason := status[len(prefix):]
		return prefix + r.RedactString(reason)
	}
	return r.RedactString(status)
}

// RedactHeaders returns a new http.Header with every key and every value redacted.
func (r *Redactor) RedactHeaders(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	out := make(http.Header, len(h))
	for k, vals := range h {
		rk := r.RedactString(k)
		for _, v := range vals {
			out.Add(rk, r.RedactString(v))
		}
	}
	return out
}

// RedactJSON redacts secrets inside raw JSON bytes while attempting to preserve valid JSON.
// If the input is valid JSON, strings/keys are recursively redacted and re-marshaled;
// otherwise raw text redaction is applied.
func (r *Redactor) RedactJSON(raw json.RawMessage) json.RawMessage {
	if r == nil || len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err == nil {
		redacted := r.RedactValue(parsed)
		if encoded, err := json.Marshal(redacted); err == nil {
			// Also apply a final pass in case JSON escaping split or encoded a pattern.
			return json.RawMessage(r.RedactBytes(encoded))
		}
	}
	return json.RawMessage(r.RedactBytes(raw))
}

// RedactValue recursively redacts strings, map keys/values, slices, and json.RawMessage.
func (r *Redactor) RedactValue(v any) any {
	if r == nil || v == nil {
		return v
	}
	switch x := v.(type) {
	case string:
		return r.RedactString(x)
	case []byte:
		return r.RedactBytes(x)
	case json.RawMessage:
		return r.RedactJSON(x)
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = r.RedactValue(elem)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, elem := range x {
			out[i] = r.RedactString(elem)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[r.RedactString(k)] = r.RedactValue(val)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, val := range x {
			out[r.RedactString(k)] = r.RedactString(val)
		}
		return out
	default:
		return v
	}
}

// RedactError returns a RedactedError with its message redacted while preserving Unwrap().
func (r *Redactor) RedactError(err error) error {
	return WrapRedactedError(err, r)
}

func redactBytesWithPatterns(src []byte, patterns [][]byte) ([]byte, bool) {
	n := len(src)
	var out []byte
	lastEmit := 0
	changed := false

	for i := 0; i < n; {
		matchedEnd := -1
		for _, pat := range patterns {
			if end, ok := matchEncodedPattern(src, i, pat); ok {
				matchedEnd = end
				break
			}
		}
		if matchedEnd > i {
			if !changed {
				out = make([]byte, 0, n)
				changed = true
			}
			out = append(out, src[lastEmit:i]...)
			out = append(out, RedactedPlaceholder...)
			i = matchedEnd
			lastEmit = i
			continue
		}
		i++
	}

	if !changed {
		return src, false
	}
	out = append(out, src[lastEmit:]...)
	return out, true
}

// matchEncodedPattern matches pat against src starting at pos, allowing each byte of pat
// to appear literally, as single percent-encoding (%XX, case-insensitive), or as double
// percent-encoding (%25XX, case-insensitive). Also allows '+' for literal space 0x20.
func matchEncodedPattern(src []byte, pos int, pat []byte) (int, bool) {
	if len(pat) == 0 || pos >= len(src) {
		return 0, false
	}
	// Fast reject on first byte.
	first := src[pos]
	if first != pat[0] && first != '%' && !(pat[0] == ' ' && first == '+') {
		return 0, false
	}
	cur := pos
	for _, want := range pat {
		if cur >= len(src) {
			return 0, false
		}
		b := src[cur]
		if b == '%' {
			// Check double percent-encoding: %25XX
			if cur+4 < len(src) && src[cur+1] == '2' && src[cur+2] == '5' {
				if decoded, ok := parseHexByte(src[cur+3], src[cur+4]); ok && decoded == want {
					cur += 5
					continue
				}
			}
			// Check single percent-encoding: %XX
			if cur+2 < len(src) {
				if decoded, ok := parseHexByte(src[cur+1], src[cur+2]); ok && decoded == want {
					cur += 3
					continue
				}
			}
		}
		if b == want {
			cur++
			continue
		}
		if want == ' ' && b == '+' {
			cur++
			continue
		}
		return 0, false
	}
	return cur, true
}

func parseHexByte(hi, lo byte) (byte, bool) {
	h, ok1 := fromHex(hi)
	l, ok2 := fromHex(lo)
	if !ok1 || !ok2 {
		return 0, false
	}
	return (h << 4) | l, true
}

func fromHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}
