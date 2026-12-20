package plugins

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/MoeForge/moejs/engine"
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
	if escaped := escapeIMAPQuotedString(secret); escaped != secret {
		addPattern(escaped)
	}
	rawBytes := []byte(secret)
	addPattern(base64.StdEncoding.EncodeToString(rawBytes))
	addPattern(base64.RawStdEncoding.EncodeToString(rawBytes))
	addPattern(base64.URLEncoding.EncodeToString(rawBytes))
	addPattern(base64.RawURLEncoding.EncodeToString(rawBytes))

	if !added {
		return
	}

	r.rebuildPatternsLocked()
}

// AddIMAPCredentials registers an IMAP password (raw, Base64, IMAP LOGIN quoted-string escaped)
// and the combined SASL PLAIN base64("\x00"+username+"\x00"+password) payload variants (padded
// and unpadded) without redacting the non-secret username itself.
func (r *Redactor) AddIMAPCredentials(username, password string) {
	if r == nil || password == "" {
		return
	}
	r.AddSecret(password)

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

	if escaped := escapeIMAPQuotedString(password); escaped != password {
		addPattern(escaped)
	}

	saslPlain := []byte("\x00" + username + "\x00" + password)
	addPattern(base64.StdEncoding.EncodeToString(saslPlain))
	addPattern(base64.RawStdEncoding.EncodeToString(saslPlain))
	addPattern(base64.URLEncoding.EncodeToString(saslPlain))
	addPattern(base64.RawURLEncoding.EncodeToString(saslPlain))

	if username != "" {
		saslWithAuthzid := []byte(username + "\x00" + username + "\x00" + password)
		addPattern(base64.StdEncoding.EncodeToString(saslWithAuthzid))
		addPattern(base64.RawStdEncoding.EncodeToString(saslWithAuthzid))
	}

	if added {
		r.rebuildPatternsLocked()
	}
}

func (r *Redactor) rebuildPatternsLocked() {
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

func escapeIMAPQuotedString(s string) string {
	if !strings.ContainsAny(s, `\"`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' || s[i] == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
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

// RedactHeaderName redacts secrets in HTTP header names case-insensitively so Go's
// textproto.CanonicalMIMEHeaderKey casing transformations cannot bypass redaction.
func (r *Redactor) RedactHeaderName(name string) string {
	if r == nil || name == "" {
		return name
	}
	r.mu.RLock()
	patterns := r.patterns
	r.mu.RUnlock()
	if len(patterns) == 0 {
		return name
	}
	out, changed := redactBytesWithPatternsFold([]byte(name), patterns)
	if !changed {
		return name
	}
	return string(out)
}

// RedactHeaders returns a new http.Header with every key and every value redacted.
// Header keys are matched case-insensitively to account for net/http header canonicalization,
// and redacted keys preserve exact [REDACTED] casing rather than being re-canonicalized.
func (r *Redactor) RedactHeaders(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	out := make(http.Header, len(h))
	for k, vals := range h {
		rk := r.RedactHeaderName(k)
		for _, v := range vals {
			rv := r.RedactString(v)
			if rk == k {
				out.Add(k, rv)
			} else {
				out[rk] = append(out[rk], rv)
			}
		}
	}
	return out
}

// RedactJSON redacts secrets inside raw JSON bytes while strictly preserving valid JSON
// structure: for valid JSON inputs, ONLY string values and object keys are redacted so
// numbers, booleans, and nulls are never corrupted into invalid JSON tokens.
func (r *Redactor) RedactJSON(raw json.RawMessage) json.RawMessage {
	if r == nil || len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err == nil {
		if err2 := dec.Decode(&struct{}{}); err2 == io.EOF {
			redacted := r.RedactValue(parsed)
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(redacted); err == nil {
				out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
				return json.RawMessage(out)
			}
		}
	}
	return json.RawMessage(r.RedactBytes(raw))
}

// RedactValue recursively redacts strings, map keys/values, slices, JS Map pairs,
// Symbols, and unknown values so secrets cannot bypass exit redaction.
func (r *Redactor) RedactValue(v any) any {
	if r == nil || v == nil {
		return v
	}
	switch x := v.(type) {
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number, time.Time, *big.Int:
		return x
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
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, elem := range x {
			if elem == nil {
				continue
			}
			m, _ := r.RedactValue(elem).(map[string]any)
			out[i] = m
		}
		return out
	case [][2]any:
		out := make([][2]any, len(x))
		for i, pair := range x {
			out[i] = [2]any{r.RedactValue(pair[0]), r.RedactValue(pair[1])}
		}
		return out
	case [2]any:
		return [2]any{r.RedactValue(x[0]), r.RedactValue(x[1])}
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
	case map[string][]string:
		out := make(map[string][]string, len(x))
		for k, vals := range x {
			outVals := make([]string, len(vals))
			for i, item := range vals {
				outVals[i] = r.RedactString(item)
			}
			out[r.RedactString(k)] = outVals
		}
		return out
	case *engine.Symbol:
		if x == nil {
			return nil
		}
		desc := ""
		if d := x.Description(); d != nil {
			desc = r.RedactString(d.String())
		}
		if desc == "" {
			return "Symbol()"
		}
		return "Symbol(" + desc + ")"
	case *engine.Object:
		return "[Function]"
	case error:
		return r.RedactError(x)
	default:
		return r.RedactString(fmt.Sprint(x))
	}
}

// RedactError returns a RedactedError with its message redacted while preserving Unwrap().
func (r *Redactor) RedactError(err error) error {
	return WrapRedactedError(err, r)
}

func redactBytesWithPatterns(src []byte, patterns [][]byte) ([]byte, bool) {
	return redactBytesWithPatternsMode(src, patterns, false)
}

func redactBytesWithPatternsFold(src []byte, patterns [][]byte) ([]byte, bool) {
	return redactBytesWithPatternsMode(src, patterns, true)
}

func redactBytesWithPatternsMode(src []byte, patterns [][]byte, foldASCII bool) ([]byte, bool) {
	n := len(src)
	var out []byte
	lastEmit := 0
	changed := false

	for i := 0; i < n; {
		matchedEnd := -1
		for _, pat := range patterns {
			if end, ok := matchEncodedPatternMode(src, i, pat, foldASCII); ok {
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

func bytesEqualMode(a, b byte, foldASCII bool) bool {
	if a == b {
		return true
	}
	if !foldASCII {
		return false
	}
	if a >= 'A' && a <= 'Z' {
		a += 'a' - 'A'
	}
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return a == b
}

// matchEncodedPatternMode matches pat against src starting at pos, allowing each byte of pat
// to appear literally, as single percent-encoding (%XX, case-insensitive), as double
// percent-encoding (%25XX, case-insensitive), as '+' for literal space 0x20, or as RFC 8259
// JSON string escapes (\", \\, \/, \b, \f, \n, \r, \t, \uXXXX, and UTF-16 surrogate pairs).
// When want == '%' and src[cur] == '%', or want == '\\' and src[cur] == '\\', backtracking
// with memoization handles literal vs escaped ambiguity without exponential blowup.
func matchEncodedPatternMode(src []byte, pos int, pat []byte, foldASCII bool) (int, bool) {
	if len(pat) == 0 || pos >= len(src) {
		return 0, false
	}
	// Fast reject on first byte.
	first := src[pos]
	if !bytesEqualMode(first, pat[0], foldASCII) && first != '%' && first != '\\' && !(pat[0] == ' ' && first == '+') {
		return 0, false
	}
	cur := pos
	for pi := 0; pi < len(pat); {
		if cur >= len(src) {
			return 0, false
		}
		want := pat[pi]
		b := src[cur]
		if b == '%' {
			if want == '%' {
				var failed map[uint64]struct{}
				return matchEncodedBacktrack(src, cur, pat, pi, foldASCII, &failed)
			}
			// Check double percent-encoding: %25XX
			if cur+4 < len(src) && src[cur+1] == '2' && src[cur+2] == '5' {
				if decoded, ok := parseHexByte(src[cur+3], src[cur+4]); ok && bytesEqualMode(decoded, want, foldASCII) {
					cur += 5
					pi++
					continue
				}
			}
			// Check single percent-encoding: %XX
			if cur+2 < len(src) {
				if decoded, ok := parseHexByte(src[cur+1], src[cur+2]); ok && bytesEqualMode(decoded, want, foldASCII) {
					cur += 3
					pi++
					continue
				}
			}
		} else if b == '\\' {
			if want == '\\' {
				var failed map[uint64]struct{}
				return matchEncodedBacktrack(src, cur, pat, pi, foldASCII, &failed)
			}
			if decodedBuf, n, consumed, ok := decodeJSONEscape(src, cur); ok && matchDecodedBytes(decodedBuf[:n], pat, pi, foldASCII) {
				cur += consumed
				pi += n
				continue
			}
		}
		if bytesEqualMode(b, want, foldASCII) {
			cur++
			pi++
			continue
		}
		if want == ' ' && b == '+' {
			cur++
			pi++
			continue
		}
		return 0, false
	}
	return cur, true
}

func matchEncodedBacktrack(src []byte, cur int, pat []byte, pi int, foldASCII bool, failed *map[uint64]struct{}) (int, bool) {
	for pi < len(pat) {
		if cur >= len(src) {
			return 0, false
		}
		want := pat[pi]
		b := src[cur]
		if b == '%' && want == '%' {
			stateKey := (uint64(pi) << 32) | uint64(cur)
			if *failed != nil {
				if _, seen := (*failed)[stateKey]; seen {
					return 0, false
				}
			}
			// Prefer longest encoding match first (%2525 -> %25 -> literal %), backtracking on mismatch.
			if cur+4 < len(src) && src[cur+1] == '2' && src[cur+2] == '5' && src[cur+3] == '2' && src[cur+4] == '5' {
				if end, ok := matchEncodedBacktrack(src, cur+5, pat, pi+1, foldASCII, failed); ok {
					return end, true
				}
			}
			if cur+2 < len(src) && src[cur+1] == '2' && src[cur+2] == '5' {
				if end, ok := matchEncodedBacktrack(src, cur+3, pat, pi+1, foldASCII, failed); ok {
					return end, true
				}
			}
			if end, ok := matchEncodedBacktrack(src, cur+1, pat, pi+1, foldASCII, failed); ok {
				return end, true
			}
			if *failed == nil {
				*failed = make(map[uint64]struct{})
			}
			(*failed)[stateKey] = struct{}{}
			return 0, false
		}
		if b == '\\' && want == '\\' {
			stateKey := (uint64(pi) << 32) | uint64(cur)
			if *failed != nil {
				if _, seen := (*failed)[stateKey]; seen {
					return 0, false
				}
			}
			// Prefer longest JSON escape match (\u005c or \\) before literal \, backtracking on mismatch.
			if decodedBuf, n, consumed, ok := decodeJSONEscape(src, cur); ok && n == 1 && decodedBuf[0] == '\\' {
				if end, ok := matchEncodedBacktrack(src, cur+consumed, pat, pi+1, foldASCII, failed); ok {
					return end, true
				}
			}
			if end, ok := matchEncodedBacktrack(src, cur+1, pat, pi+1, foldASCII, failed); ok {
				return end, true
			}
			if *failed == nil {
				*failed = make(map[uint64]struct{})
			}
			(*failed)[stateKey] = struct{}{}
			return 0, false
		}
		if b == '%' {
			if cur+4 < len(src) && src[cur+1] == '2' && src[cur+2] == '5' {
				if decoded, ok := parseHexByte(src[cur+3], src[cur+4]); ok && bytesEqualMode(decoded, want, foldASCII) {
					cur += 5
					pi++
					continue
				}
			}
			if cur+2 < len(src) {
				if decoded, ok := parseHexByte(src[cur+1], src[cur+2]); ok && bytesEqualMode(decoded, want, foldASCII) {
					cur += 3
					pi++
					continue
				}
			}
		} else if b == '\\' {
			if decodedBuf, n, consumed, ok := decodeJSONEscape(src, cur); ok && matchDecodedBytes(decodedBuf[:n], pat, pi, foldASCII) {
				cur += consumed
				pi += n
				continue
			}
		}
		if bytesEqualMode(b, want, foldASCII) || (want == ' ' && b == '+') {
			cur++
			pi++
			continue
		}
		return 0, false
	}
	return cur, true
}

// decodeJSONEscape decodes a single RFC 8259 JSON escape sequence starting at src[cur] ('\\')
// into its UTF-8 byte sequence in buf[:n], returning (buf, n, consumed, true).
func decodeJSONEscape(src []byte, cur int) (buf [4]byte, n int, consumed int, ok bool) {
	if cur+1 >= len(src) || src[cur] != '\\' {
		return buf, 0, 0, false
	}
	switch src[cur+1] {
	case '"':
		buf[0] = '"'
		return buf, 1, 2, true
	case '\\':
		buf[0] = '\\'
		return buf, 1, 2, true
	case '/':
		buf[0] = '/'
		return buf, 1, 2, true
	case 'b':
		buf[0] = '\b'
		return buf, 1, 2, true
	case 'f':
		buf[0] = '\f'
		return buf, 1, 2, true
	case 'n':
		buf[0] = '\n'
		return buf, 1, 2, true
	case 'r':
		buf[0] = '\r'
		return buf, 1, 2, true
	case 't':
		buf[0] = '\t'
		return buf, 1, 2, true
	case 'u':
		u1, ok1 := parseHexUint16(src, cur+2)
		if !ok1 {
			return buf, 0, 0, false
		}
		if u1 >= 0xD800 && u1 <= 0xDBFF {
			if cur+11 < len(src) && src[cur+6] == '\\' && src[cur+7] == 'u' {
				if u2, ok2 := parseHexUint16(src, cur+8); ok2 && u2 >= 0xDC00 && u2 <= 0xDFFF {
					r := utf16.DecodeRune(rune(u1), rune(u2))
					n = utf8.EncodeRune(buf[:], r)
					return buf, n, 12, true
				}
			}
			return buf, 0, 0, false
		}
		if u1 >= 0xDC00 && u1 <= 0xDFFF {
			return buf, 0, 0, false
		}
		n = utf8.EncodeRune(buf[:], rune(u1))
		return buf, n, 6, true
	default:
		return buf, 0, 0, false
	}
}

func parseHexUint16(src []byte, pos int) (uint16, bool) {
	if pos+3 >= len(src) {
		return 0, false
	}
	hi, ok1 := parseHexByte(src[pos], src[pos+1])
	lo, ok2 := parseHexByte(src[pos+2], src[pos+3])
	if !ok1 || !ok2 {
		return 0, false
	}
	return (uint16(hi) << 8) | uint16(lo), true
}

func matchDecodedBytes(decoded []byte, pat []byte, pi int, foldASCII bool) bool {
	if pi+len(decoded) > len(pat) {
		return false
	}
	for k, db := range decoded {
		if !bytesEqualMode(db, pat[pi+k], foldASCII) {
			return false
		}
	}
	return true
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
