package plugins

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/textproto"
	"github.com/emersion/go-sasl"
	"golang.org/x/net/html"
)

// Hard DoS and resource caps for host.imap (docs/specs/imap-source.md §4.3).
const (
	MaxIMAPCallReadBytes           = int64(6 << 20) // 6 MiB cumulative read cap per Sandbox.Call
	MaxIMAPListMailboxes           = 256
	DefaultIMAPPollLimit           = 50
	MaxIMAPPollLimit               = 100
	MaxIMAPFetchUIDs               = 50
	DefaultIMAPMaxBodyBytes        = 32 << 10 // 32 KiB
	MaxIMAPMaxBodyBytes            = 64 << 10 // 64 KiB
	MaxIMAPFetchTotalBodyBytes     = 1 << 20  // 1 MiB aggregate body_text per fetchMessages call
	MaxIMAPTextPartBytes           = 512 << 10
	MaxIMAPHeaderLiteralBytes      = 128 << 10
	MaxIMAPBodyStructureDepth      = 16
	MaxIMAPBodyStructureParts      = 256
	MaxIMAPSubjectBytes            = 1024
	MaxIMAPHeaderValueBytes        = 1024
	MaxIMAPAddressesPerMessage     = 64
	MaxIMAPAddressBytes            = 256
	MaxIMAPReferencesPerMessage    = 64
	MaxIMAPAttachmentsPerMessage   = 32
	MaxIMAPAttachmentFilenameBytes = 256
	MaxIMAPSearchRanges            = 100000
	MaxIMAPLogoutTimeout           = 1 * time.Second
)

// imapReadBudget enforces a strict cumulative network read byte cap across a single Sandbox.Call.
type imapReadBudget struct {
	limit    int64
	used     atomic.Int64
	exceeded atomic.Bool
}

func newIMAPReadBudget(limit int64) *imapReadBudget {
	if limit <= 0 {
		limit = MaxIMAPCallReadBytes
	}
	return &imapReadBudget{limit: limit}
}

// countingConn wraps a net.Conn to enforce the per-Call cumulative read ceiling and zero-write
// teardown fencing (R01). During the single RFC 2971 ID command in Phase 1 handshake, it also
// normalizes untagged "* ID (...)" server responses to "* ID NIL" to work around an upstream
// go-imap/v2@v2.0.0-beta.10 imapclient/id.go bug where dec.ExpectNIL() errors on '('.
type countingConn struct {
	net.Conn
	rawConn             net.Conn
	budget              *imapReadBudget
	blockWrites         atomic.Bool
	normalizeUntaggedID atomic.Bool
	pending             []byte
	idFilter            untaggedIDNormalizer
}

const maxUntaggedIDResponseBytes = 64 << 10

type idNormState uint8

const (
	idNormLineStart idNormState = iota
	idNormPassthrough
	idNormInIDList
	idNormInIDTail
)

type untaggedIDNormalizer struct {
	state            idNormState
	prefixBuf        [6]byte
	prefixLen        int
	idBytesConsumed  int
	parenDepth       int
	inQuote          bool
	escaped          bool
	inBrace          bool
	braceDigits      [12]byte
	braceLen         int
	braceHasPlus     bool
	expectLiteralLF  bool
	pendingLitLen    int
	literalRemaining int
}

const untaggedIDPrefix = "* ID ("

func (f *untaggedIDNormalizer) resetLine() {
	f.state = idNormLineStart
	f.prefixLen = 0
	f.idBytesConsumed = 0
	f.parenDepth = 0
	f.inQuote = false
	f.escaped = false
	f.inBrace = false
	f.braceLen = 0
	f.braceHasPlus = false
	f.expectLiteralLF = false
	f.pendingLitLen = 0
	f.literalRemaining = 0
}

func (f *untaggedIDNormalizer) flushPendingPrefix(dst []byte) []byte {
	if f.prefixLen > 0 {
		dst = append(dst, f.prefixBuf[:f.prefixLen]...)
		f.prefixLen = 0
	}
	return dst
}

func (f *untaggedIDNormalizer) trackBraceByte(b byte) (startedLiteral bool, litLen int, err error) {
	if f.expectLiteralLF {
		if b == '\r' {
			return false, 0, nil
		}
		f.expectLiteralLF = false
		if b == '\n' {
			return true, f.pendingLitLen, nil
		}
		f.pendingLitLen = 0
		return false, 0, nil
	}
	if f.inBrace {
		if b >= '0' && b <= '9' && !f.braceHasPlus {
			if f.braceLen < len(f.braceDigits) {
				f.braceDigits[f.braceLen] = b
				f.braceLen++
			} else {
				f.inBrace = false
				f.braceLen = 0
			}
			return false, 0, nil
		}
		if b == '+' && f.braceLen > 0 && !f.braceHasPlus {
			f.braceHasPlus = true
			return false, 0, nil
		}
		if b == '}' && f.braceLen > 0 {
			n := 0
			for i := 0; i < f.braceLen; i++ {
				n = n*10 + int(f.braceDigits[i]-'0')
				if n > maxUntaggedIDResponseBytes {
					if f.state == idNormInIDList {
						return false, 0, fmt.Errorf("IMAP ID response literal exceeds %d bytes", maxUntaggedIDResponseBytes)
					}
					break
				}
			}
			f.inBrace = false
			f.braceLen = 0
			f.braceHasPlus = false
			f.pendingLitLen = n
			f.expectLiteralLF = true
			return false, 0, nil
		}
		f.inBrace = false
		f.braceLen = 0
		f.braceHasPlus = false
		if b == '{' {
			f.inBrace = true
		}
		return false, 0, nil
	}
	if b == '{' {
		f.inBrace = true
		f.braceLen = 0
		f.braceHasPlus = false
	}
	return false, 0, nil
}

func asciiEqualFoldByte(a, b byte) bool {
	if a == b {
		return true
	}
	if a >= 'A' && a <= 'Z' {
		a += 'a' - 'A'
	}
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return a == b
}

func (f *untaggedIDNormalizer) process(chunk []byte) ([]byte, error) {
	out := make([]byte, 0, len(chunk))
	for _, b := range chunk {
		switch f.state {
		case idNormLineStart:
			if asciiEqualFoldByte(b, untaggedIDPrefix[f.prefixLen]) {
				f.prefixBuf[f.prefixLen] = b
				f.prefixLen++
				if f.prefixLen == len(untaggedIDPrefix) {
					// Full "* ID (" prefix matched: consume the entire parenthesized list
					// (respecting quoted strings, escapes, and RFC 3501 {N}\r\n literals).
					f.prefixLen = 0
					f.state = idNormInIDList
					f.idBytesConsumed = len(untaggedIDPrefix)
					f.parenDepth = 1
					f.inQuote = false
					f.escaped = false
					f.inBrace = false
					f.braceLen = 0
					f.braceHasPlus = false
					f.expectLiteralLF = false
					f.pendingLitLen = 0
					f.literalRemaining = 0
				}
				continue
			}
			// Prefix mismatch: flush buffered bytes and stream the rest of this line untouched.
			out = f.flushPendingPrefix(out)
			out = append(out, b)
			if b != '\n' {
				f.state = idNormPassthrough
				f.inBrace = false
				f.braceLen = 0
				f.braceHasPlus = false
				f.expectLiteralLF = false
				f.pendingLitLen = 0
				f.literalRemaining = 0
				_, _, _ = f.trackBraceByte(b)
			}

		case idNormPassthrough:
			out = append(out, b)
			if f.literalRemaining > 0 {
				f.literalRemaining--
				continue
			}
			startedLit, litLen, _ := f.trackBraceByte(b)
			if startedLit {
				f.literalRemaining = litLen
				continue
			}
			if b == '\n' {
				f.resetLine()
			}

		case idNormInIDList:
			f.idBytesConsumed++
			if f.idBytesConsumed > maxUntaggedIDResponseBytes {
				return nil, fmt.Errorf("IMAP ID response exceeds %d bytes", maxUntaggedIDResponseBytes)
			}
			if f.literalRemaining > 0 {
				f.literalRemaining--
				continue
			}
			if f.inQuote {
				if f.escaped {
					f.escaped = false
					continue
				}
				if b == '\\' {
					f.escaped = true
					continue
				}
				if b == '"' {
					f.inQuote = false
					continue
				}
				if b == '\n' {
					return nil, fmt.Errorf("IMAP ID response has unterminated quoted string")
				}
				continue
			}
			startedLit, litLen, err := f.trackBraceByte(b)
			if err != nil {
				return nil, err
			}
			if startedLit {
				if f.idBytesConsumed+litLen > maxUntaggedIDResponseBytes {
					return nil, fmt.Errorf("IMAP ID response literal exceeds %d bytes", maxUntaggedIDResponseBytes)
				}
				f.literalRemaining = litLen
				continue
			}
			switch b {
			case '"':
				f.inQuote = true
			case '(':
				f.parenDepth++
			case ')':
				f.parenDepth--
				if f.parenDepth == 0 {
					f.state = idNormInIDTail
				}
			}

		case idNormInIDTail:
			f.idBytesConsumed++
			if f.idBytesConsumed > maxUntaggedIDResponseBytes {
				return nil, fmt.Errorf("IMAP ID response exceeds %d bytes", maxUntaggedIDResponseBytes)
			}
			if b == '\n' {
				out = append(out, "* ID NIL\r\n"...)
				f.resetLine()
			}
		}
	}
	return out, nil
}

func (c *countingConn) Read(p []byte) (int, error) {
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		return n, nil
	}
	if !c.normalizeUntaggedID.Load() && c.idFilter.prefixLen > 0 {
		flushed := c.idFilter.flushPendingPrefix(nil)
		c.idFilter.resetLine()
		n := copy(p, flushed)
		if n < len(flushed) {
			c.pending = append(c.pending[:0], flushed[n:]...)
		}
		return n, nil
	}
	for {
		if c.budget.exceeded.Load() {
			c.forceCloseRaw()
			return 0, fmt.Errorf("%w: exceeded %d bytes", ErrIMAPReadLimitExceeded, c.budget.limit)
		}
		remaining := c.budget.limit - c.budget.used.Load()
		if remaining <= 0 {
			c.budget.exceeded.Store(true)
			c.forceCloseRaw()
			return 0, fmt.Errorf("%w: exceeded %d bytes", ErrIMAPReadLimitExceeded, c.budget.limit)
		}
		readBuf := p
		// Cap single read to remaining+1 so crossing the limit is detected immediately without over-reading.
		if int64(len(readBuf)) > remaining+1 {
			readBuf = readBuf[:remaining+1]
		}
		n, err := c.Conn.Read(readBuf)
		if n > 0 {
			total := c.budget.used.Add(int64(n))
			if total > c.budget.limit {
				c.budget.exceeded.Store(true)
				c.forceCloseRaw()
				return 0, fmt.Errorf("%w: exceeded %d bytes", ErrIMAPReadLimitExceeded, c.budget.limit)
			}
			if c.normalizeUntaggedID.Load() || c.idFilter.state != idNormLineStart || c.idFilter.prefixLen > 0 {
				rewritten, rErr := c.idFilter.process(readBuf[:n])
				if rErr != nil {
					return 0, rErr
				}
				if err != nil {
					rewritten = c.idFilter.flushPendingPrefix(rewritten)
					c.idFilter.resetLine()
				}
				if len(rewritten) == 0 && err == nil {
					continue
				}
				copied := copy(p, rewritten)
				if copied < len(rewritten) {
					c.pending = append(c.pending[:0], rewritten[copied:]...)
				}
				return copied, err
			}
		} else if err != nil && c.idFilter.prefixLen > 0 {
			flushed := c.idFilter.flushPendingPrefix(nil)
			c.idFilter.resetLine()
			copied := copy(p, flushed)
			if copied < len(flushed) {
				c.pending = append(c.pending[:0], flushed[copied:]...)
			}
			return copied, err
		}
		return n, err
	}
}

func (c *countingConn) Write(p []byte) (int, error) {
	if c.blockWrites.Load() {
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *countingConn) forceCloseRaw() {
	c.blockWrites.Store(true)
	target := c.rawConn
	if target == nil {
		target = c.Conn
	}
	_ = target.SetDeadline(time.Now())
	_ = target.Close()
}

// readOnlyIMAPClient is the post-authentication thin whitelist wrapper.
// At compile time it exposes ONLY read-only commands: CAPABILITY, LIST, EXAMINE (ReadOnly=true),
// UID SEARCH, UID FETCH ... BODY.PEEK[...] (never whole-message BODY.PEEK[]), and active-only LOGOUT.
// Write commands (SELECT, STORE, EXPUNGE, APPEND, COPY, MOVE, CREATE, DELETE, RENAME) are unreachable.
type readOnlyIMAPClient struct {
	client          *imapclient.Client
	conn            *countingConn
	checkActive     func() error
	examinedMailbox string
}

func (c *readOnlyIMAPClient) Capability() (imap.CapSet, error) {
	if err := c.checkActive(); err != nil {
		return nil, err
	}
	caps, err := c.client.Capability().Wait()
	if err != nil {
		return nil, c.checkAbortErr(err)
	}
	return caps, nil
}

func (c *readOnlyIMAPClient) List(ref, pattern string, maxMailboxes int) ([]*imap.ListData, error) {
	if err := c.checkActive(); err != nil {
		return nil, err
	}
	if maxMailboxes <= 0 || maxMailboxes > MaxIMAPListMailboxes {
		maxMailboxes = MaxIMAPListMailboxes
	}
	cmd := c.client.List(ref, pattern, nil)
	defer func() {
		_ = cmd.Close()
	}()
	var out []*imap.ListData
	for {
		if err := c.checkActive(); err != nil {
			return nil, err
		}
		item := cmd.Next()
		if item == nil {
			break
		}
		if len(out) < maxMailboxes {
			cp := *item
			cp.Attrs = slices.Clone(item.Attrs)
			out = append(out, &cp)
		}
	}
	if err := cmd.Close(); err != nil {
		return nil, c.checkAbortErr(err)
	}
	return out, nil
}

func (c *readOnlyIMAPClient) Examine(mailbox string) (*imap.SelectData, error) {
	if err := c.checkActive(); err != nil {
		return nil, err
	}
	// Strictly ReadOnly: true -> always sends EXAMINE on the wire, NEVER SELECT.
	data, err := c.client.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return nil, c.checkAbortErr(err)
	}
	c.examinedMailbox = mailbox
	return data, nil
}

func (c *readOnlyIMAPClient) UIDSearch(criteria *imap.SearchCriteria, opts *imap.SearchOptions) (*imap.SearchData, error) {
	if err := c.checkActive(); err != nil {
		return nil, err
	}
	data, err := c.client.UIDSearch(criteria, opts).Wait()
	if err != nil {
		return nil, c.checkAbortErr(err)
	}
	return data, nil
}

func (c *readOnlyIMAPClient) UIDFetchPeek(uids imap.UIDSet, opts *imap.FetchOptions) (*imapclient.FetchCommand, error) {
	if err := c.checkActive(); err != nil {
		return nil, err
	}
	if opts == nil {
		return nil, fmt.Errorf("imap: fetch options required")
	}
	// Enforce read-only PEEK and prohibit whole-message BODY.PEEK[] fallback at the wrapper boundary.
	for _, sec := range opts.BodySection {
		if sec == nil {
			return nil, fmt.Errorf("imap: nil body section")
		}
		if !sec.Peek {
			return nil, fmt.Errorf("imap: non-PEEK BODY fetch is forbidden")
		}
		if len(sec.Part) == 0 && sec.Specifier == imap.PartSpecifierNone {
			return nil, fmt.Errorf("imap: whole-message BODY.PEEK[] fetch is forbidden")
		}
	}
	if len(opts.BinarySection) > 0 {
		return nil, fmt.Errorf("imap: binary section fetch is forbidden")
	}
	return c.client.Fetch(uids, opts), nil
}

func (c *readOnlyIMAPClient) Logout(timeout time.Duration) error {
	if err := c.checkActive(); err != nil {
		return err
	}
	if timeout <= 0 || timeout > MaxIMAPLogoutTimeout {
		timeout = MaxIMAPLogoutTimeout
	}
	_ = c.conn.SetDeadline(time.Now().Add(timeout))
	return c.client.Logout().Wait()
}

func (c *readOnlyIMAPClient) checkAbortErr(err error) error {
	if err == nil {
		return nil
	}
	if c.conn != nil && c.conn.budget != nil && c.conn.budget.exceeded.Load() {
		return fmt.Errorf("%w: exceeded %d bytes", ErrIMAPReadLimitExceeded, c.conn.budget.limit)
	}
	if activeErr := c.checkActive(); activeErr != nil {
		return activeErr
	}
	return err
}

// imapRunSession manages the single read-only IMAP connection allowed per Sandbox.Call,
// enforcing context.AfterFunc <= 1s abort and R01 teardown zero-write-byte closure.
type imapRunSession struct {
	mu           sync.Mutex
	budget       *imapReadBudget
	ro           *readOnlyIMAPClient
	conn         *countingConn
	stopAfterCtx func() bool
	closed       bool
	dialed       bool
}

func newIMAPRunSession() *imapRunSession {
	return &imapRunSession{
		budget: newIMAPReadBudget(MaxIMAPCallReadBytes),
	}
}

func (sess *imapRunSession) getOrDial(s *Sandbox, rs *runState) (*readOnlyIMAPClient, error) {
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return nil, ErrRunExpired
	}
	if sess.ro != nil {
		ro := sess.ro
		sess.mu.Unlock()
		return ro, nil
	}
	if sess.dialed {
		sess.mu.Unlock()
		return nil, fmt.Errorf("imap: single connection per call already closed")
	}
	sess.dialed = true
	sess.mu.Unlock()

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return nil, err
	}
	ep, username, err := ResolveIMAPConfig(&s.manifest, s.config)
	if err != nil {
		return nil, err
	}
	if s.secrets == nil {
		return nil, fmt.Errorf("%w: secret provider unavailable", ErrSecretNotAuthorized)
	}
	password, err := s.secrets.GetSecret(rs.ctx, s.instanceID, ep.SecretRef)
	if err != nil {
		if errors.Is(err, ErrSecretNotFound) || errors.Is(err, secrets.ErrSecretNotFound) {
			return nil, fmt.Errorf("%w: %w: 尚未配置 %s 凭据，请先在插件详情页保存密码", ErrSecretNotAuthorized, ErrSecretNotFound, ep.SecretRef)
		}
		return nil, fmt.Errorf("%w: IMAP 凭据后端不可用（详情已脱敏）", ErrRedactionUnavailable)
	}
	if password == "" {
		return nil, fmt.Errorf("%w: %w: %s 凭据为空，请先输入并保存密码", ErrSecretNotAuthorized, ErrSecretNotFound, ep.SecretRef)
	}
	// Register raw, Base64, IMAP quoted-string, and SASL PLAIN variants before touching the network.
	s.redactor.AddIMAPCredentials(username, password)

	tlsConn, err := s.netGuard.DialGuardedTLS(rs.ctx, *ep)
	if err != nil {
		return nil, err
	}

	var rawConn net.Conn = tlsConn
	if p, ok := tlsConn.(interface{ underlyingRawConn() net.Conn }); ok && p.underlyingRawConn() != nil {
		rawConn = p.underlyingRawConn()
	}

	cc := &countingConn{
		Conn:    tlsConn,
		rawConn: rawConn,
		budget:  sess.budget,
	}

	// Immediately register context.AfterFunc so Disable/Pause/Uninstall/Manager.Close/timeout
	// interrupts any blocked read in <= 1s with zero bytes written.
	stopAfter := context.AfterFunc(rs.ctx, func() {
		cc.forceCloseRaw()
	})

	abortAndClose := func() {
		stopAfter()
		cc.forceCloseRaw()
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		abortAndClose()
		return nil, err
	}

	// Phase 1: Host-internal authentication handshake (NEVER exposed to JS).
	// DebugWriter is strictly nil to forbid protocol plaintext/credential logging.
	client := imapclient.New(cc, &imapclient.Options{
		DebugWriter: nil,
		WordDecoder: hostMIMEWordDecoder(),
	})

	if err := client.WaitGreeting(); err != nil {
		abortAndClose()
		return nil, checkIMAPHandshakeErr(cc, s, rs, fmt.Errorf("IMAP greeting failed: %w", err))
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		abortAndClose()
		return nil, err
	}

	caps, err := client.Capability().Wait()
	if err != nil {
		abortAndClose()
		return nil, checkIMAPHandshakeErr(cc, s, rs, fmt.Errorf("IMAP CAPABILITY failed: %w", err))
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		abortAndClose()
		return nil, err
	}

	// Authenticate using LOGIN or AUTHENTICATE PLAIN according to server capabilities.
	if caps.Has(imap.CapLoginDisabled) && caps.Has(imap.AuthCap(sasl.Plain)) {
		if err := client.Authenticate(sasl.NewPlainClient("", username, password)); err != nil {
			abortAndClose()
			return nil, checkIMAPHandshakeErr(cc, s, rs, wrapIMAPAuthError("IMAP AUTHENTICATE PLAIN", err))
		}
	} else {
		if err := client.Login(username, password).Wait(); err != nil {
			abortAndClose()
			return nil, checkIMAPHandshakeErr(cc, s, rs, wrapIMAPAuthError("IMAP LOGIN", err))
		}
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		abortAndClose()
		return nil, err
	}

	// Check post-auth capabilities; if server advertises RFC 2971 ID, send ID before EXAMINE
	// (required by providers such as 163 / 126 Mail).
	postCaps := client.Caps()
	if postCaps == nil || !postCaps.Has(imap.CapID) {
		if refreshed, capErr := client.Capability().Wait(); capErr == nil {
			postCaps = refreshed
		}
	}
	if postCaps != nil && postCaps.Has(imap.CapID) {
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			abortAndClose()
			return nil, err
		}
		ver := buildinfo.Current().ProductVersion
		if ver == "" {
			ver = buildinfo.DevFallbackVersion
		}
		cc.normalizeUntaggedID.Store(true)
		_, idErr := client.ID(&imap.IDData{
			Name:    "PostPerch",
			Version: ver,
		}).Wait()
		cc.normalizeUntaggedID.Store(false)
		if idErr != nil {
			abortAndClose()
			return nil, checkIMAPHandshakeErr(cc, s, rs, fmt.Errorf("IMAP ID handshake failed: %w", idErr))
		}
	}

	// Phase 2: Construct post-auth read-only thin wrapper.
	ro := &readOnlyIMAPClient{
		client: client,
		conn:   cc,
		checkActive: func() error {
			return s.checkRunActive(rs.ctx, rs.gen)
		},
	}

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		abortAndClose()
		return nil, ErrRunExpired
	}
	sess.ro = ro
	sess.conn = cc
	sess.stopAfterCtx = stopAfter
	sess.mu.Unlock()

	return ro, nil
}

func checkIMAPHandshakeErr(cc *countingConn, s *Sandbox, rs *runState, err error) error {
	if cc != nil && cc.budget != nil && cc.budget.exceeded.Load() {
		return fmt.Errorf("%w: exceeded %d bytes", ErrIMAPReadLimitExceeded, cc.budget.limit)
	}
	if activeErr := s.checkRunActive(rs.ctx, rs.gen); activeErr != nil {
		return activeErr
	}
	return err
}

// isIMAPAuthRejection reports whether an IMAP LOGIN / AUTHENTICATE error is an explicit
// server-side rejection (NO/BAD status response, excluding transient server codes) rather
// than a transport, DNS, EOF, or timeout error.
func isIMAPAuthRejection(err error) bool {
	if err == nil {
		return false
	}
	var imapErr *imap.Error
	if !errors.As(err, &imapErr) || imapErr == nil {
		return false
	}
	respType := imap.StatusResponseType(strings.ToUpper(strings.TrimSpace(string(imapErr.Type))))
	switch respType {
	case imap.StatusResponseTypeNo, imap.StatusResponseTypeBad:
		code := imap.ResponseCode(strings.ToUpper(strings.TrimSpace(string(imapErr.Code))))
		switch code {
		case imap.ResponseCodeUnavailable, imap.ResponseCodeServerBug, imap.ResponseCodeTryCreate:
			return false
		default:
			return true
		}
	default:
		return false
	}
}

func wrapIMAPAuthError(method string, err error) error {
	if isIMAPAuthRejection(err) {
		return fmt.Errorf("%s 认证失败: %w: %w", method, ErrIMAPAuthFailed, err)
	}
	return fmt.Errorf("%s 失败: %w", method, err)
}

// tryGracefulLogout attempts a best-effort LOGOUT ONLY while the run is still active,
// BEFORE entering Sandbox.Call defer teardown (R01).
func (sess *imapRunSession) tryGracefulLogout(s *Sandbox, rs *runState) {
	if sess == nil {
		return
	}
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return
	}
	sess.mu.Lock()
	ro := sess.ro
	closed := sess.closed
	sess.mu.Unlock()
	if closed || ro == nil {
		return
	}
	timeout := MaxIMAPLogoutTimeout
	if deadline, ok := rs.ctx.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return
		}
		if rem < timeout {
			timeout = rem
		}
	}
	_ = ro.Logout(timeout)
}

// forceCloseTeardown enforces the R01 teardown zero-write-byte invariant:
// after invalidateRun, NEVER send LOGOUT or TLS close_notify — block all writes and close rawConn.
func (sess *imapRunSession) forceCloseTeardown() {
	if sess == nil {
		return
	}
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return
	}
	sess.closed = true
	cc := sess.conn
	stop := sess.stopAfterCtx
	sess.ro = nil
	sess.conn = nil
	sess.stopAfterCtx = nil
	sess.mu.Unlock()

	if cc != nil {
		cc.blockWrites.Store(true)
	}
	if stop != nil {
		stop()
	}
	if cc != nil {
		cc.forceCloseRaw()
	}
}

func hostMIMEWordDecoder() *mime.WordDecoder {
	return &mime.WordDecoder{
		CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
			// Strip RFC 2231 language suffix (e.g. "GBK*zh-CN" -> "GBK").
			charset, _, _ = strings.Cut(strings.TrimSpace(charset), "*")
			raw, err := readBounded(input, MaxIMAPTextPartBytes)
			if err != nil {
				return nil, err
			}
			decoded, err := decodeTextWithEncoding(raw, charset, MaxIMAPTextPartBytes*4)
			if err != nil {
				return bytes.NewReader(raw), nil
			}
			return strings.NewReader(decoded), nil
		},
	}
}

type parsedRFC2047Word struct {
	start   int
	end     int
	charset string // RFC 2231 language suffix already stripped
	enc     byte   // 'B' or 'Q' (uppercase)
	payload string
}

func parseRFC2047WordAt(s string, start int) (parsedRFC2047Word, bool) {
	if start+8 > len(s) || s[start] != '=' || s[start+1] != '?' {
		return parsedRFC2047Word{}, false
	}
	csStart := start + 2
	q1 := strings.IndexByte(s[csStart:], '?')
	if q1 <= 0 {
		return parsedRFC2047Word{}, false
	}
	q1 += csStart
	rawCharset := s[csStart:q1]
	if strings.ContainsAny(rawCharset, " \t\r\n") {
		return parsedRFC2047Word{}, false
	}
	if q1+3 >= len(s) || s[q1+2] != '?' {
		return parsedRFC2047Word{}, false
	}
	enc := s[q1+1]
	switch enc {
	case 'b', 'B':
		enc = 'B'
	case 'q', 'Q':
		enc = 'Q'
	default:
		return parsedRFC2047Word{}, false
	}
	payStart := q1 + 3
	endRel := strings.Index(s[payStart:], "?=")
	if endRel < 0 {
		return parsedRFC2047Word{}, false
	}
	payEnd := payStart + endRel
	payload := s[payStart:payEnd]
	if strings.ContainsAny(payload, " \t\r\n?") {
		return parsedRFC2047Word{}, false
	}
	charset, _, _ := strings.Cut(rawCharset, "*")
	if charset == "" {
		return parsedRFC2047Word{}, false
	}
	return parsedRFC2047Word{
		start:   start,
		end:     payEnd + 2,
		charset: charset,
		enc:     enc,
		payload: payload,
	}, true
}

func isOnlyLinearWhitespace(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
		default:
			return false
		}
	}
	return true
}

func decodeBase64WordPayload(payload string) ([]byte, error) {
	if payload == "" {
		return nil, nil
	}
	if rem := len(payload) % 4; rem == 2 || rem == 3 {
		if payload[len(payload)-1] != '=' {
			payload += strings.Repeat("=", 4-rem)
		}
	}
	return base64.StdEncoding.DecodeString(payload)
}

// mergeAdjacentRFC2047Words strips RFC 2231 language tags from encoded-word charsets and
// merges consecutive RFC 2047 encoded words that share the same charset and encoding and are
// separated only by linear whitespace, preventing multibyte GBK/GB18030/Shift_JIS/UTF-8
// characters split across adjacent encoded-word boundaries from turning into U+FFFD.
func mergeAdjacentRFC2047Words(s string) string {
	if !strings.Contains(s, "=?") {
		return s
	}
	var words []parsedRFC2047Word
	for i := 0; i < len(s); {
		rel := strings.Index(s[i:], "=?")
		if rel < 0 {
			break
		}
		pos := i + rel
		if w, ok := parseRFC2047WordAt(s, pos); ok {
			words = append(words, w)
			i = w.end
			continue
		}
		i = pos + 2
	}
	if len(words) == 0 {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	cursor := 0
	for i := 0; i < len(words); {
		j := i + 1
		for j < len(words) {
			between := s[words[j-1].end:words[j].start]
			if !isOnlyLinearWhitespace(between) {
				break
			}
			if !strings.EqualFold(words[i].charset, words[j].charset) || words[i].enc != words[j].enc {
				break
			}
			j++
		}
		b.WriteString(s[cursor:words[i].start])
		if j == i+1 {
			// Single word: normalize charset (strip RFC 2231 *lang suffix).
			w := words[i]
			b.WriteString("=?")
			b.WriteString(w.charset)
			b.WriteByte('?')
			b.WriteByte(w.enc)
			b.WriteByte('?')
			b.WriteString(w.payload)
			b.WriteString("?=")
		} else if words[i].enc == 'Q' {
			b.WriteString("=?")
			b.WriteString(words[i].charset)
			b.WriteString("?Q?")
			for k := i; k < j; k++ {
				b.WriteString(words[k].payload)
			}
			b.WriteString("?=")
		} else {
			// Base64: decode each word's raw bytes, concatenate, and re-encode into one word
			// so per-word '=' padding never corrupts the merged base64 stream.
			var mergedRaw []byte
			mergeOK := true
			for k := i; k < j; k++ {
				decBytes, err := decodeBase64WordPayload(words[k].payload)
				if err != nil {
					mergeOK = false
					break
				}
				mergedRaw = append(mergedRaw, decBytes...)
			}
			if mergeOK {
				b.WriteString("=?")
				b.WriteString(words[i].charset)
				b.WriteString("?B?")
				b.WriteString(base64.StdEncoding.EncodeToString(mergedRaw))
				b.WriteString("?=")
			} else {
				b.WriteString(s[words[i].start:words[j-1].end])
			}
		}
		cursor = words[j-1].end
		i = j
	}
	b.WriteString(s[cursor:])
	return b.String()
}

func decodeRFC2047Header(dec *mime.WordDecoder, raw string) string {
	normalized := mergeAdjacentRFC2047Words(raw)
	if decoded, err := dec.DecodeHeader(normalized); err == nil {
		return decoded
	}
	return normalized
}

func installHostIMAPAPI(rt *moejs.Runtime, realm *engine.Realm, hostObj *engine.Object, s *Sandbox, rs *runState) {
	if s.manifest.Role != RoleSource || s.manifest.Permissions.IMAP == nil {
		return
	}

	imapObj := realm.NewObject()

	// 1. host.imap.listMailboxes() — ONLY exposed in testConnection (read-only hook).
	if rs.readOnly {
		setFrozenProp(realm, imapObj, "listMailboxes", rt.Function("listMailboxes", 0, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
			return handleHostIMAPListMailboxes(rt, r, s, rs)
		}))
	}

	// 2. host.imap.poll(opts) — exposed in both testConnection and sync.
	setFrozenProp(realm, imapObj, "poll", rt.Function("poll", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		return handleHostIMAPPoll(rt, r, s, rs, engine.Arg(args, 0))
	}))

	// 3. host.imap.fetchMessages(opts) — ONLY exposed in sync (non-read-only hook).
	if !rs.readOnly {
		setFrozenProp(realm, imapObj, "fetchMessages", rt.Function("fetchMessages", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
			return handleHostIMAPFetchMessages(rt, r, s, rs, engine.Arg(args, 0))
		}))
	}

	imapObj.Freeze(realm)
	setFrozenProp(realm, hostObj, "imap", engine.ObjectValue(imapObj))
}

func handleHostIMAPListMailboxes(rt *moejs.Runtime, r *engine.Realm, s *Sandbox, rs *runState) (engine.Value, error) {
	if s.manifest.Role != RoleSource || s.manifest.Permissions.IMAP == nil || !rs.readOnly {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: host.imap.listMailboxes is only available in read-only testConnection hook", ErrUnsupportedRoleCapability))
	}
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	ro, err := rs.getOrCreateIMAPSession().getOrDial(s, rs)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}

	boxes, err := ro.List("", "*", MaxIMAPListMailboxes)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	items := make([]map[string]any, 0, len(boxes))
	chargeBytes := 0
	for _, b := range boxes {
		if b == nil {
			continue
		}
		name := s.redactor.RedactAndTruncate(b.Mailbox, MaxIMAPHeaderValueBytes)
		delim := ""
		if b.Delim != 0 {
			delim = s.redactor.RedactString(string(b.Delim))
		}
		attrs := make([]string, 0, len(b.Attrs))
		for _, a := range b.Attrs {
			as := s.redactor.RedactAndTruncate(string(a), 128)
			attrs = append(attrs, as)
			chargeBytes += len(as)
		}
		chargeBytes += len(name) + len(delim) + 64
		items = append(items, map[string]any{
			"name":       name,
			"delimiter":  delim,
			"attributes": attrs,
		})
	}
	if err := r.ChargeMemory(chargeBytes); err != nil {
		return engine.Undefined(), err
	}
	return rt.FromGo(items)
}

func handleHostIMAPPoll(rt *moejs.Runtime, r *engine.Realm, s *Sandbox, rs *runState, optsVal engine.Value) (engine.Value, error) {
	if s.manifest.Role != RoleSource || s.manifest.Permissions.IMAP == nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: host.imap.poll is not authorized", ErrUnsupportedRoleCapability))
	}
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}
	if !optsVal.IsObject() {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.poll requires an options object"))
	}
	optsObj := optsVal.AsObject()

	mbVal, err := optsObj.GetProp(r, engine.InternKey("mailbox"))
	if err != nil {
		return engine.Undefined(), err
	}
	if !mbVal.IsString() {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.poll: mailbox must be a non-empty string"))
	}
	mailbox := mbVal.AsString().String()
	if err := validateIMAPMailboxName(mailbox); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.poll: "+err.Error()))
	}

	var afterUID *uint32
	if afterVal, err := optsObj.GetProp(r, engine.InternKey("after_uid")); err != nil {
		return engine.Undefined(), err
	} else if !afterVal.IsUndefined() {
		u, parseErr := parseStrictUint32JS(afterVal, "host.imap.poll: after_uid", true)
		if parseErr != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, parseErr)
		}
		afterUID = &u
	}

	var sinceTime time.Time
	hasSince := false
	if sinceVal, err := optsObj.GetProp(r, engine.InternKey("since_date")); err != nil {
		return engine.Undefined(), err
	} else if !sinceVal.IsUndefined() && !sinceVal.IsNull() {
		if !sinceVal.IsString() {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.poll: since_date must be a YYYY-MM-DD string"))
		}
		rawSince := strings.TrimSpace(sinceVal.AsString().String())
		if rawSince != "" {
			if len(rawSince) != 10 {
				return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.poll: since_date must be formatted as YYYY-MM-DD"))
			}
			parsed, tErr := time.Parse("2006-01-02", rawSince)
			if tErr != nil {
				return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.poll: since_date must be a valid YYYY-MM-DD date"))
			}
			sinceTime = parsed.UTC()
			hasSince = true
		}
	}

	limit := DefaultIMAPPollLimit
	if limVal, err := optsObj.GetProp(r, engine.InternKey("limit")); err != nil {
		return engine.Undefined(), err
	} else if !limVal.IsUndefined() && !limVal.IsNull() {
		l, parseErr := parseStrictIntRangeJS(limVal, "host.imap.poll: limit", 1, MaxIMAPPollLimit)
		if parseErr != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, parseErr)
		}
		limit = l
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	ro, err := rs.getOrCreateIMAPSession().getOrDial(s, rs)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}

	res, err := executeIMAPPoll(ro, mailbox, afterUID, hasSince, sinceTime, limit)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	res.Mailbox = s.redactor.RedactAndTruncate(res.Mailbox, MaxIMAPHeaderValueBytes)
	uidsAny := make([]any, len(res.UIDs))
	for i, u := range res.UIDs {
		uidsAny[i] = int64(u)
	}
	if err := r.ChargeMemory(len(res.Mailbox) + len(uidsAny)*16 + 128); err != nil {
		return engine.Undefined(), err
	}
	return rt.FromGo(map[string]any{
		"mailbox":       res.Mailbox,
		"uid_validity":  int64(res.UIDValidity),
		"uid_next":      int64(res.UIDNext),
		"exists":        int64(res.Exists),
		"watermark_uid": int64(res.WatermarkUID),
		"uids":          uidsAny,
		"truncated":     res.Truncated,
	})
}

type imapPollResult struct {
	Mailbox      string
	UIDValidity  uint32
	UIDNext      uint32
	Exists       uint32
	WatermarkUID uint32
	UIDs         []uint32
	Truncated    bool
}

func executeIMAPPoll(
	ro *readOnlyIMAPClient,
	mailbox string,
	afterUID *uint32,
	hasSince bool,
	sinceTime time.Time,
	limit int,
) (imapPollResult, error) {
	sel, err := ro.Examine(mailbox)
	if err != nil {
		return imapPollResult{}, err
	}
	if sel == nil || sel.UIDValidity == 0 {
		return imapPollResult{}, fmt.Errorf("IMAP 服务器未返回有效的非零 UIDVALIDITY（文件夹 %q）", mailbox)
	}

	var baselineMaxUID uint32
	if sel.UIDNext > 0 {
		baselineMaxUID = uint32(sel.UIDNext) - 1
	} else {
		// Server omitted UIDNEXT (or returned 0): fall back to ESEARCH MAX (if supported) or UID SEARCH ALL.
		caps := ro.client.Caps()
		var searchData *imap.SearchData
		if caps != nil && (caps.Has(imap.CapESearch) || caps.Has(imap.CapIMAP4rev2)) {
			searchData, err = ro.UIDSearch(&imap.SearchCriteria{}, &imap.SearchOptions{ReturnMax: true})
			if err != nil {
				return imapPollResult{}, err
			}
			baselineMaxUID = searchData.Max
			if baselineMaxUID == 0 {
				baselineMaxUID, err = maxUIDFromSearchData(searchData)
				if err != nil {
					return imapPollResult{}, err
				}
			}
		} else {
			searchData, err = ro.UIDSearch(&imap.SearchCriteria{}, nil)
			if err != nil {
				return imapPollResult{}, err
			}
			baselineMaxUID, err = maxUIDFromSearchData(searchData)
			if err != nil {
				return imapPollResult{}, err
			}
		}
	}

	out := imapPollResult{
		Mailbox:     mailbox,
		UIDValidity: sel.UIDValidity,
		UIDNext:     uint32(sel.UIDNext),
		Exists:      sel.NumMessages,
		UIDs:        []uint32{},
	}

	// Mode 1: Initialization mode (after_uid omitted / nil).
	if afterUID == nil {
		if !hasSince {
			// initial_lookback_days == 0: record watermark only, zero historical backfill.
			out.WatermarkUID = baselineMaxUID
			out.Truncated = false
			return out, nil
		}
		searchData, err := ro.UIDSearch(&imap.SearchCriteria{Since: sinceTime}, nil)
		if err != nil {
			return imapPollResult{}, err
		}
		uids, maxFound, truncated, err := extractNewestUIDsFromSearch(searchData, limit)
		if err != nil {
			return imapPollResult{}, err
		}
		out.UIDs = uids
		out.Truncated = truncated
		out.WatermarkUID = max(baselineMaxUID, maxFound)
		return out, nil
	}

	// Mode 2: Incremental mode (after_uid explicitly provided, >= 0 including explicit 0).
	after := *afterUID
	if sel.UIDNext > 0 && after >= uint32(sel.UIDNext)-1 {
		out.WatermarkUID = after
		out.Truncated = false
		return out, nil
	}
	if after == math.MaxUint32 {
		out.WatermarkUID = after
		out.Truncated = false
		return out, nil
	}

	var uidSet imap.UIDSet
	uidSet.AddRange(imap.UID(after+1), 0) // <after+1>:* (for after == 0, queries 1:*)
	searchData, err := ro.UIDSearch(&imap.SearchCriteria{
		UID: []imap.UIDSet{uidSet},
	}, nil)
	if err != nil {
		return imapPollResult{}, err
	}

	// Unconditionally filter uid > after to eliminate RFC 3501 n:* returning max old UID trap.
	uids, maxFoundAfter, truncated, err := extractOldestUIDsAfterFromSearch(searchData, after, limit)
	if err != nil {
		return imapPollResult{}, err
	}
	out.UIDs = uids
	out.Truncated = truncated
	if truncated && len(uids) > 0 {
		out.WatermarkUID = uids[len(uids)-1]
	} else {
		out.WatermarkUID = max(after, max(baselineMaxUID, maxFoundAfter))
	}
	return out, nil
}

type uidSpan struct {
	start uint32
	stop  uint32
}

func normalizeUIDSetSpans(raw imap.NumSet) ([]uidSpan, error) {
	if raw == nil {
		return nil, nil
	}
	uidSet, ok := raw.(imap.UIDSet)
	if !ok {
		return nil, nil
	}
	if len(uidSet) > MaxIMAPSearchRanges {
		return nil, fmt.Errorf("IMAP SEARCH response exceeded maximum range count (%d)", MaxIMAPSearchRanges)
	}
	spans := make([]uidSpan, 0, len(uidSet))
	for _, r := range uidSet {
		start := uint32(r.Start)
		stop := uint32(r.Stop)
		if start == 0 || stop == 0 {
			continue
		}
		if start > stop {
			start, stop = stop, start
		}
		spans = append(spans, uidSpan{start: start, stop: stop})
	}
	if len(spans) <= 1 {
		return spans, nil
	}
	slices.SortFunc(spans, func(a, b uidSpan) int {
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		if a.stop < b.stop {
			return -1
		}
		if a.stop > b.stop {
			return 1
		}
		return 0
	})
	merged := spans[:0]
	for _, sp := range spans {
		if len(merged) == 0 {
			merged = append(merged, sp)
			continue
		}
		last := &merged[len(merged)-1]
		if sp.start <= last.stop || (last.stop < math.MaxUint32 && sp.start == last.stop+1) {
			if sp.stop > last.stop {
				last.stop = sp.stop
			}
		} else {
			merged = append(merged, sp)
		}
	}
	return merged, nil
}

func maxUIDFromSearchData(data *imap.SearchData) (uint32, error) {
	if data == nil {
		return 0, nil
	}
	spans, err := normalizeUIDSetSpans(data.All)
	if err != nil {
		return 0, err
	}
	var maxUID uint32
	if data.Max > maxUID {
		maxUID = data.Max
	}
	for _, sp := range spans {
		if sp.stop > maxUID {
			maxUID = sp.stop
		}
	}
	return maxUID, nil
}

// extractNewestUIDsFromSearch returns the newest up to limit UIDs in ascending order without
// expanding unbounded UID ranges into memory.
func extractNewestUIDsFromSearch(data *imap.SearchData, limit int) ([]uint32, uint32, bool, error) {
	if data == nil || limit <= 0 {
		return []uint32{}, 0, false, nil
	}
	spans, err := normalizeUIDSetSpans(data.All)
	if err != nil {
		return nil, 0, false, err
	}
	if len(spans) == 0 {
		return []uint32{}, 0, false, nil
	}
	maxFound := spans[len(spans)-1].stop
	rev := make([]uint32, 0, min(limit, 100))
	truncated := false
	for i := len(spans) - 1; i >= 0; i-- {
		sp := spans[i]
		for cur := sp.stop; ; {
			if len(rev) < limit {
				rev = append(rev, cur)
			} else {
				truncated = true
				break
			}
			if cur == sp.start {
				break
			}
			cur--
		}
		if truncated {
			break
		}
	}
	slices.Reverse(rev)
	return rev, maxFound, truncated, nil
}

// extractOldestUIDsAfterFromSearch filters uid > afterUID and returns the oldest up to limit
// UIDs in ascending order without expanding unbounded UID ranges into memory.
func extractOldestUIDsAfterFromSearch(data *imap.SearchData, afterUID uint32, limit int) ([]uint32, uint32, bool, error) {
	if data == nil || limit <= 0 || afterUID == math.MaxUint32 {
		return []uint32{}, 0, false, nil
	}
	spans, err := normalizeUIDSetSpans(data.All)
	if err != nil {
		return nil, 0, false, err
	}
	minAllowed := afterUID + 1
	out := make([]uint32, 0, min(limit, 100))
	var maxFound uint32
	truncated := false
	for _, sp := range spans {
		if sp.stop < minAllowed {
			continue
		}
		if sp.stop > maxFound {
			maxFound = sp.stop
		}
		start := sp.start
		if start < minAllowed {
			start = minAllowed
		}
		for cur := start; ; {
			if len(out) < limit {
				out = append(out, cur)
			} else {
				truncated = true
				break
			}
			if cur == sp.stop {
				break
			}
			cur++
		}
	}
	return out, maxFound, truncated, nil
}

func handleHostIMAPFetchMessages(rt *moejs.Runtime, r *engine.Realm, s *Sandbox, rs *runState, optsVal engine.Value) (engine.Value, error) {
	if s.manifest.Role != RoleSource || s.manifest.Permissions.IMAP == nil || rs.readOnly {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: host.imap.fetchMessages is only available in sync mode", ErrUnsupportedRoleCapability))
	}
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}
	if !optsVal.IsObject() {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.fetchMessages requires an options object"))
	}
	optsObj := optsVal.AsObject()

	mbVal, err := optsObj.GetProp(r, engine.InternKey("mailbox"))
	if err != nil {
		return engine.Undefined(), err
	}
	if !mbVal.IsString() {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.fetchMessages: mailbox must be a non-empty string"))
	}
	mailbox := mbVal.AsString().String()
	if err := validateIMAPMailboxName(mailbox); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.fetchMessages: "+err.Error()))
	}

	uidsVal, err := optsObj.GetProp(r, engine.InternKey("uids"))
	if err != nil {
		return engine.Undefined(), err
	}
	isArr, err := r.IsArray(uidsVal)
	if err != nil {
		return engine.Undefined(), err
	}
	if !isArr {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.imap.fetchMessages: uids must be a non-empty array of positive integers"))
	}
	rawUIDsVal, err := rt.ToGoWith(uidsVal, moejs.DecodeOptions{MaxBytes: 16 << 10})
	if err != nil {
		return engine.Undefined(), wrapDecodeHostError(r, rs, s.redactor, "host.imap.fetchMessages: uids", err)
	}
	rawUIDSlice, ok := rawUIDsVal.([]any)
	if !ok || len(rawUIDSlice) < 1 || len(rawUIDSlice) > MaxIMAPFetchUIDs {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.imap.fetchMessages: uids must contain between 1 and %d positive integers", MaxIMAPFetchUIDs)))
	}
	uids := make([]uint32, 0, len(rawUIDSlice))
	seenUID := make(map[uint32]struct{}, len(rawUIDSlice))
	for i, item := range rawUIDSlice {
		u, parseErr := parseStrictPositiveUint32Go(item)
		if parseErr != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.imap.fetchMessages: uids[%d] %v", i, parseErr)))
		}
		if _, dup := seenUID[u]; !dup {
			seenUID[u] = struct{}{}
			uids = append(uids, u)
		}
	}

	maxBodyBytes := DefaultIMAPMaxBodyBytes
	if mbBytesVal, err := optsObj.GetProp(r, engine.InternKey("max_body_bytes")); err != nil {
		return engine.Undefined(), err
	} else if !mbBytesVal.IsUndefined() && !mbBytesVal.IsNull() {
		v, parseErr := parseStrictIntRangeJS(mbBytesVal, "host.imap.fetchMessages: max_body_bytes", 1, MaxIMAPMaxBodyBytes)
		if parseErr != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, parseErr)
		}
		maxBodyBytes = v
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	ro, err := rs.getOrCreateIMAPSession().getOrDial(s, rs)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}

	uidValidity, messages, chargeBytes, err := executeIMAPFetchMessages(ro, mailbox, uids, maxBodyBytes, s.redactor)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}

	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	if err := r.ChargeMemory(chargeBytes); err != nil {
		return engine.Undefined(), err
	}
	return rt.FromGo(map[string]any{
		"uid_validity": int64(uidValidity),
		"messages":     messages,
	})
}

var stage1HeaderFields = []string{
	"Message-ID",
	"In-Reply-To",
	"References",
	"Subject",
	"From",
	"To",
	"Cc",
	"Date",
	"List-Id",
	"List-Unsubscribe",
	"Auto-Submitted",
	"Precedence",
	"Content-Type",
}

type imapStage1Message struct {
	uid          uint32
	internalDate string
	size         int64
	headerRaw    []byte
	bodyStruct   imap.BodyStructure
	hasBS        bool
	plan         bodyStructurePlan
	bodyText     string
	bodySource   string
	bodyTrunc    bool
}

type imapSelectedPart struct {
	part     []int
	source   string // "plain" or "html"
	size     uint32
	encoding string
	charset  string
}

type imapAttachmentMeta struct {
	Filename    string
	ContentType string
	Size        uint32
}

type bodyStructurePlan struct {
	plain       *imapSelectedPart
	html        *imapSelectedPart
	attachments []imapAttachmentMeta
	degraded    bool
}

// inspectBodyStructure iteratively walks bs with strict depth (<= 16) and part count (<= 256)
// guards to prevent stack overflow and DoS bombs. It never triggers whole-message fallback.
func inspectBodyStructure(bs imap.BodyStructure) bodyStructurePlan {
	if bs == nil {
		return bodyStructurePlan{degraded: true}
	}

	type stackEntry struct {
		node  imap.BodyStructure
		path  []int
		depth int
		// insideRFC822 tracks nested message/rfc822 structures: still counted for DoS guards,
		// but never promoted as top-level body text.
		insideRFC822 bool
	}

	var plan bodyStructurePlan
	stack := []stackEntry{{node: bs, path: nil, depth: 1}}
	totalParts := 0

	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if cur.node == nil {
			plan.degraded = true
			return plan
		}
		if cur.depth > MaxIMAPBodyStructureDepth {
			plan.degraded = true
			return plan
		}
		totalParts++
		if totalParts > MaxIMAPBodyStructureParts {
			plan.degraded = true
			return plan
		}

		switch n := cur.node.(type) {
		case *imap.BodyStructureMultiPart:
			if n == nil {
				plan.degraded = true
				return plan
			}
			if cur.depth+1 > MaxIMAPBodyStructureDepth && len(n.Children) > 0 {
				plan.degraded = true
				return plan
			}
			// Push children in reverse order so DFS visits 1..N in ascending order.
			for i := len(n.Children) - 1; i >= 0; i-- {
				childPath := make([]int, len(cur.path)+1)
				copy(childPath, cur.path)
				childPath[len(cur.path)] = i + 1
				stack = append(stack, stackEntry{
					node:         n.Children[i],
					path:         childPath,
					depth:        cur.depth + 1,
					insideRFC822: cur.insideRFC822,
				})
			}

		case *imap.BodyStructureSinglePart:
			if n == nil {
				plan.degraded = true
				return plan
			}
			partPath := cur.path
			if len(partPath) == 0 {
				partPath = []int{1}
			}

			// Guard nested message/rfc822 embedded BODYSTRUCTURE against depth/part bombs too.
			if n.MessageRFC822 != nil && n.MessageRFC822.BodyStructure != nil {
				if cur.depth+1 > MaxIMAPBodyStructureDepth {
					plan.degraded = true
					return plan
				}
				stack = append(stack, stackEntry{
					node:         n.MessageRFC822.BodyStructure,
					path:         partPath,
					depth:        cur.depth + 1,
					insideRFC822: true,
				})
			}
			if cur.insideRFC822 {
				continue
			}

			mediaType := strings.ToLower(strings.TrimSpace(n.MediaType()))
			dispVal := ""
			if disp := n.Disposition(); disp != nil {
				dispVal = strings.ToLower(strings.TrimSpace(disp.Value))
			}
			rawFilename := extractPartFilename(n)
			isAttachment := dispVal == "attachment"

			if !isAttachment && (mediaType == "text/plain" || mediaType == "text/html") {
				charset := ""
				for k, v := range n.Params {
					if strings.EqualFold(k, "charset") {
						charset = strings.TrimSpace(v)
						break
					}
				}
				sel := &imapSelectedPart{
					part:     slices.Clone(partPath),
					size:     n.Size,
					encoding: strings.ToLower(strings.TrimSpace(n.Encoding)),
					charset:  charset,
				}
				if mediaType == "text/plain" {
					sel.source = "plain"
					if plan.plain == nil {
						plan.plain = sel
					}
				} else {
					sel.source = "html"
					if plan.html == nil {
						plan.html = sel
					}
				}
				continue
			}

			// Non-body binary/attachment leaf: record metadata only (NEVER fetch its bytes).
			if isAttachment || rawFilename != "" || (mediaType != "" && !strings.HasPrefix(mediaType, "text/")) {
				if len(plan.attachments) < MaxIMAPAttachmentsPerMessage {
					fname := decodeMIMEFilename(rawFilename)
					plan.attachments = append(plan.attachments, imapAttachmentMeta{
						Filename:    fname,
						ContentType: truncateUTF8Plain(mediaType, 128),
						Size:        n.Size,
					})
				}
			}

		default:
			plan.degraded = true
			return plan
		}
	}

	return plan
}

func (p bodyStructurePlan) preferredTextPart() *imapSelectedPart {
	if p.degraded {
		return nil
	}
	if p.plain != nil {
		return p.plain
	}
	return p.html
}

func extractPartFilename(sp *imap.BodyStructureSinglePart) string {
	if sp == nil {
		return ""
	}
	if disp := sp.Disposition(); disp != nil && len(disp.Params) > 0 {
		if v := extractParamRFC2231(disp.Params, "filename"); v != "" {
			return v
		}
	}
	if len(sp.Params) > 0 {
		if v := extractParamRFC2231(sp.Params, "name"); v != "" {
			return v
		}
	}
	return sp.Filename()
}

// extractParamRFC2231 extracts a parameter value with RFC 2231 charset'lang'value
// and mixed extended/plain continuation support (e.g. filename* / filename*0* + filename*1).
// Only segments with a trailing '*' undergo percent-decoding (with charset'lang' parsed from
// the first extended segment); plain segments keep literal bytes verbatim (e.g. "100%20.txt").
func extractParamRFC2231(params map[string]string, baseName string) string {
	lowerMap := make(map[string]string, len(params))
	for k, v := range params {
		lowerMap[strings.ToLower(strings.TrimSpace(k))] = v
	}
	// Check single extended parameter: filename*
	if ext, ok := lowerMap[baseName+"*"]; ok && ext != "" {
		return decodeRFC2231Value(ext)
	}
	// Check split RFC 2231 continuations: filename*0 / filename*0*, filename*1 / filename*1*, ...
	type rfc2231Seg struct {
		val      string
		extended bool
	}
	var segs []rfc2231Seg
	hasExtended := false
	for idx := 0; idx < 64; idx++ {
		kPlain := fmt.Sprintf("%s*%d", baseName, idx)
		kExt := fmt.Sprintf("%s*%d*", baseName, idx)
		if v, ok := lowerMap[kExt]; ok {
			hasExtended = true
			segs = append(segs, rfc2231Seg{val: v, extended: true})
			continue
		}
		if v, ok := lowerMap[kPlain]; ok {
			segs = append(segs, rfc2231Seg{val: v, extended: false})
			continue
		}
		break
	}
	if len(segs) > 0 {
		if !hasExtended {
			var plain strings.Builder
			for _, seg := range segs {
				plain.WriteString(seg.val)
			}
			return plain.String()
		}
		var rawBytes []byte
		charset := ""
		parsedHeader := false
		for _, seg := range segs {
			if seg.extended {
				val := seg.val
				if !parsedHeader {
					parsedHeader = true
					if cs, rest, ok := strings.Cut(val, "'"); ok {
						if _, encoded, ok2 := strings.Cut(rest, "'"); ok2 {
							charset = cs
							val = encoded
						}
					}
				}
				rawBytes = appendPercentDecodedBytes(rawBytes, val)
			} else {
				rawBytes = append(rawBytes, seg.val...)
			}
		}
		return decodeRFC2231Bytes(rawBytes, charset)
	}
	if v, ok := lowerMap[baseName]; ok && v != "" {
		return v
	}
	return ""
}

func decodeRFC2231Value(raw string) string {
	charset, rest, ok := strings.Cut(raw, "'")
	if !ok {
		return decodeRFC2231Bytes(appendPercentDecodedBytes(nil, raw), "utf-8")
	}
	_, encoded, ok := strings.Cut(rest, "'")
	if !ok {
		return decodeRFC2231Bytes(appendPercentDecodedBytes(nil, raw), "utf-8")
	}
	return decodeRFC2231Bytes(appendPercentDecodedBytes(nil, encoded), charset)
}

func appendPercentDecodedBytes(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if b, ok := parseHexByte(s[i+1], s[i+2]); ok {
				dst = append(dst, b)
				i += 2
				continue
			}
		}
		dst = append(dst, s[i])
	}
	return dst
}

func decodeRFC2231Bytes(buf []byte, charset string) string {
	cs := strings.TrimSpace(charset)
	if cs == "" || strings.EqualFold(cs, "utf-8") || strings.EqualFold(cs, "us-ascii") {
		return string(buf)
	}
	decoded, err := decodeTextWithEncoding(buf, cs, MaxIMAPAttachmentFilenameBytes*4)
	if err != nil {
		return string(buf)
	}
	return decoded
}

func decodeMIMEFilename(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	dec := hostMIMEWordDecoder()
	trimmed = decodeRFC2047Header(dec, trimmed)
	// Strip CR/LF/NUL control characters.
	cleaned := strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, trimmed)
	return truncateUTF8Plain(strings.TrimSpace(cleaned), MaxIMAPAttachmentFilenameBytes)
}

func executeIMAPFetchMessages(
	ro *readOnlyIMAPClient,
	mailbox string,
	uids []uint32,
	maxBodyBytes int,
	redactor *Redactor,
) (uint32, []map[string]any, int, error) {
	sel, err := ro.Examine(mailbox)
	if err != nil {
		return 0, nil, 0, err
	}
	if sel == nil || sel.UIDValidity == 0 {
		return 0, nil, 0, fmt.Errorf("IMAP 服务器未返回有效的非零 UIDVALIDITY（文件夹 %q）", mailbox)
	}

	var uidSet imap.UIDSet
	for _, u := range uids {
		uidSet.AddNum(imap.UID(u))
	}

	// Stage 1: Fetch UID, INTERNALDATE, RFC822.SIZE, BODYSTRUCTURE, and HEADER.FIELDS (strictly PEEK).
	hdrSection := &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: stage1HeaderFields,
		Peek:         true,
	}
	stage1Cmd, err := ro.UIDFetchPeek(uidSet, &imap.FetchOptions{
		UID:           true,
		InternalDate:  true,
		RFC822Size:    true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{hdrSection},
	})
	if err != nil {
		return 0, nil, 0, err
	}

	byUID := make(map[uint32]*imapStage1Message, len(uids))
	var order []uint32
	for {
		msg := stage1Cmd.Next()
		if msg == nil {
			break
		}
		entry := &imapStage1Message{
			bodySource: "none",
		}
		for {
			item := msg.Next()
			if item == nil {
				break
			}
			switch data := item.(type) {
			case imapclient.FetchItemDataUID:
				entry.uid = uint32(data.UID)
			case imapclient.FetchItemDataInternalDate:
				if !data.Time.IsZero() {
					entry.internalDate = domain.FormatUTC(data.Time)
				}
			case imapclient.FetchItemDataRFC822Size:
				entry.size = data.Size
			case imapclient.FetchItemDataBodyStructure:
				entry.bodyStruct = data.BodyStructure
				entry.hasBS = data.BodyStructure != nil
			case imapclient.FetchItemDataBodySection:
				if data.Literal != nil {
					hdrBytes, readErr := readBoundedSoft(data.Literal, MaxIMAPHeaderLiteralBytes)
					if readErr != nil {
						_ = stage1Cmd.Close()
						return 0, nil, 0, ro.checkAbortErr(readErr)
					}
					entry.headerRaw = hdrBytes
				}
			}
		}
		if entry.uid == 0 {
			continue
		}
		if _, exists := byUID[entry.uid]; !exists {
			order = append(order, entry.uid)
		}
		byUID[entry.uid] = entry
	}
	if err := stage1Cmd.Close(); err != nil {
		return 0, nil, 0, ro.checkAbortErr(err)
	}

	// Inspect BODYSTRUCTURE iteratively for each message (strictly zero BODY.PEEK[] fallback).
	partGroups := make(map[string][]uint32)
	var partGroupKeys []string
	for _, uid := range order {
		entry := byUID[uid]
		if !entry.hasBS || entry.bodyStruct == nil {
			// Missing BODYSTRUCTURE: safe degradation, ZERO whole-message BODY.PEEK[] fallback.
			entry.plan = bodyStructurePlan{degraded: true}
			entry.bodyText = ""
			entry.bodySource = "none"
			entry.bodyTrunc = true
			continue
		}
		entry.plan = inspectBodyStructure(entry.bodyStruct)
		if entry.plan.degraded {
			entry.bodyText = ""
			entry.bodySource = "none"
			entry.bodyTrunc = true
			continue
		}
		selPart := entry.plan.preferredTextPart()
		if selPart == nil {
			entry.bodyText = ""
			entry.bodySource = "none"
			entry.bodyTrunc = false
			continue
		}
		if int64(selPart.size) > MaxIMAPTextPartBytes {
			// Text part exceeds 512 KiB cap: skip fetching it, mark truncated.
			entry.bodyText = ""
			entry.bodySource = "none"
			entry.bodyTrunc = true
			continue
		}
		partKey := formatPartPath(selPart.part)
		if _, seen := partGroups[partKey]; !seen {
			partGroupKeys = append(partGroupKeys, partKey)
		}
		partGroups[partKey] = append(partGroups[partKey], uid)
	}

	// Stage 2: Fetch ONLY the selected single text part per message (grouped by identical part path),
	// enforcing 512 KiB per-part cap and 1 MiB aggregate body_text budget.
	remainingTotalBody := MaxIMAPFetchTotalBodyBytes
	for _, partKey := range partGroupKeys {
		groupUIDs := partGroups[partKey]
		if len(groupUIDs) == 0 {
			continue
		}
		if remainingTotalBody <= 0 {
			for _, u := range groupUIDs {
				e := byUID[u]
				e.bodyText = ""
				e.bodySource = "none"
				e.bodyTrunc = true
			}
			continue
		}

		// All messages in this group share the exact same non-empty part path.
		firstPart := byUID[groupUIDs[0]].plan.preferredTextPart()
		if firstPart == nil || len(firstPart.part) == 0 {
			continue
		}

		var grpSet imap.UIDSet
		for _, u := range groupUIDs {
			grpSet.AddNum(imap.UID(u))
		}
		partSec := &imap.FetchItemBodySection{
			Part: slices.Clone(firstPart.part),
			Peek: true,
		}
		stage2Cmd, err := ro.UIDFetchPeek(grpSet, &imap.FetchOptions{
			UID:         true,
			BodySection: []*imap.FetchItemBodySection{partSec},
		})
		if err != nil {
			return 0, nil, 0, err
		}

		for {
			msg := stage2Cmd.Next()
			if msg == nil {
				break
			}
			var (
				msgUID     uint32
				rawPart    []byte
				partOverSz bool
			)
			for {
				item := msg.Next()
				if item == nil {
					break
				}
				switch data := item.(type) {
				case imapclient.FetchItemDataUID:
					msgUID = uint32(data.UID)
				case imapclient.FetchItemDataBodySection:
					if data.Literal != nil {
						buf, truncated, readErr := readBoundedWithFlag(data.Literal, MaxIMAPTextPartBytes)
						if readErr != nil {
							_ = stage2Cmd.Close()
							return 0, nil, 0, ro.checkAbortErr(readErr)
						}
						rawPart = buf
						partOverSz = truncated
					}
				}
			}
			entry := byUID[msgUID]
			if entry == nil {
				continue
			}
			selPart := entry.plan.preferredTextPart()
			if selPart == nil {
				continue
			}

			if partOverSz {
				// Server sent more than 512 KiB despite BODYSTRUCTURE size: safely degrade.
				entry.bodyText = ""
				entry.bodySource = "none"
				entry.bodyTrunc = true
				continue
			}

			decodedCTE, cteTrunc := decodeContentTransferEncoding(rawPart, selPart.encoding, MaxIMAPTextPartBytes)
			textStr := decodeBodyCharset(decodedCTE, selPart.charset, MaxIMAPTextPartBytes*4)
			if selPart.source == "html" {
				textStr = extractPlainTextFromHTML(textStr)
			}

			// Always redact BEFORE truncating (R2-b).
			redacted := redactor.RedactString(textStr)
			allowed := min(maxBodyBytes, remainingTotalBody)
			if allowed <= 0 {
				entry.bodyText = ""
				entry.bodySource = selPart.source
				entry.bodyTrunc = true
				continue
			}
			bodyTrunc := cteTrunc
			if len(redacted) > allowed {
				redacted = truncateUTF8Plain(redacted, allowed)
				bodyTrunc = true
			}
			remainingTotalBody -= len(redacted)
			entry.bodyText = redacted
			entry.bodySource = selPart.source
			entry.bodyTrunc = bodyTrunc
		}
		if err := stage2Cmd.Close(); err != nil {
			return 0, nil, 0, ro.checkAbortErr(err)
		}
	}

	// Assemble final bounded, redacted message summaries in requested UID order.
	result := make([]map[string]any, 0, len(uids))
	chargeBytes := 256
	for _, u := range uids {
		entry, ok := byUID[u]
		if !ok {
			continue
		}
		summary, nBytes := buildIMAPMessageSummaryMap(entry, redactor)
		result = append(result, summary)
		chargeBytes += nBytes
	}
	return sel.UIDValidity, result, chargeBytes, nil
}

func buildIMAPMessageSummaryMap(entry *imapStage1Message, redactor *Redactor) (map[string]any, int) {
	hdr := parseStage1Headers(entry.headerRaw)
	wordDec := hostMIMEWordDecoder()

	decodeHdr := func(key string, maxBytes int) string {
		val := strings.TrimSpace(hdr.Get(key))
		if val == "" {
			return ""
		}
		val = decodeRFC2047Header(wordDec, val)
		val = sanitizeSingleLineHeader(val)
		redacted := redactor.RedactString(val)
		return truncateUTF8Plain(redacted, maxBytes)
	}

	subject := decodeHdr("Subject", MaxIMAPSubjectBytes)
	messageID := decodeHdr("Message-ID", MaxIMAPHeaderValueBytes)
	inReplyTo := decodeHdr("In-Reply-To", MaxIMAPHeaderValueBytes)
	dateStr := decodeHdr("Date", MaxIMAPHeaderValueBytes)
	listID := decodeHdr("List-Id", MaxIMAPHeaderValueBytes)
	listUnsub := decodeHdr("List-Unsubscribe", MaxIMAPHeaderValueBytes)
	autoSubmitted := decodeHdr("Auto-Submitted", MaxIMAPHeaderValueBytes)
	precedence := decodeHdr("Precedence", MaxIMAPHeaderValueBytes)

	references := parseBoundedReferences(hdr.Get("References"), redactor)

	addrBudget := MaxIMAPAddressesPerMessage
	fromAddrs := parseBoundedAddressList(hdr.Get("From"), wordDec, redactor, &addrBudget)
	toAddrs := parseBoundedAddressList(hdr.Get("To"), wordDec, redactor, &addrBudget)
	ccAddrs := parseBoundedAddressList(hdr.Get("Cc"), wordDec, redactor, &addrBudget)

	attachments := make([]map[string]any, 0, len(entry.plan.attachments))
	charge := len(subject) + len(messageID) + len(inReplyTo) + len(dateStr) +
		len(listID) + len(listUnsub) + len(autoSubmitted) + len(precedence) +
		len(entry.bodyText) + len(entry.internalDate) + 256
	for _, r := range references {
		charge += len(r)
	}
	for _, a := range fromAddrs {
		charge += len(a)
	}
	for _, a := range toAddrs {
		charge += len(a)
	}
	for _, a := range ccAddrs {
		charge += len(a)
	}
	for _, att := range entry.plan.attachments {
		fname := truncateUTF8Plain(redactor.RedactString(att.Filename), MaxIMAPAttachmentFilenameBytes)
		ctype := truncateUTF8Plain(redactor.RedactString(att.ContentType), 128)
		attachments = append(attachments, map[string]any{
			"filename":     fname,
			"content_type": ctype,
			"size":         int64(att.Size),
		})
		charge += len(fname) + len(ctype) + 32
	}

	return map[string]any{
		"uid":           int64(entry.uid),
		"internal_date": entry.internalDate,
		"size":          entry.size,
		"message_id":    messageID,
		"in_reply_to":   inReplyTo,
		"references":    references,
		"subject":       subject,
		"from":          fromAddrs,
		"to":            toAddrs,
		"cc":            ccAddrs,
		"date":          dateStr,
		"headers": map[string]any{
			"list_id":          listID,
			"list_unsubscribe": listUnsub,
			"auto_submitted":   autoSubmitted,
			"precedence":       precedence,
		},
		"body_text":      entry.bodyText,
		"body_source":    entry.bodySource,
		"body_truncated": entry.bodyTrunc,
		"attachments":    attachments,
	}, charge
}

func parseStage1Headers(raw []byte) textproto.Header {
	if len(raw) == 0 {
		return textproto.Header{}
	}
	// Ensure header terminates with CRLF CRLF so textproto.ReadHeader succeeds even on truncated headers.
	buf := raw
	if !bytes.HasSuffix(buf, []byte("\r\n\r\n")) && !bytes.HasSuffix(buf, []byte("\n\n")) {
		buf = append(append([]byte(nil), buf...), []byte("\r\n\r\n")...)
	}
	hdr, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(buf)))
	if err != nil && hdr.Len() == 0 {
		return textproto.Header{}
	}
	return hdr
}

func parseBoundedReferences(raw string, redactor *Redactor) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}
	}
	fields := strings.Fields(trimmed)
	out := make([]string, 0, min(len(fields), MaxIMAPReferencesPerMessage))
	for _, f := range fields {
		if len(out) >= MaxIMAPReferencesPerMessage {
			break
		}
		clean := sanitizeSingleLineHeader(f)
		if clean == "" {
			continue
		}
		out = append(out, truncateUTF8Plain(redactor.RedactString(clean), MaxIMAPHeaderValueBytes))
	}
	return out
}

func parseBoundedAddressList(raw string, dec *mime.WordDecoder, redactor *Redactor, budget *int) []string {
	if *budget <= 0 {
		return []string{}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}
	}
	trimmed = mergeAdjacentRFC2047Words(trimmed)
	parser := &mail.AddressParser{WordDecoder: dec}
	addrs, err := parser.ParseList(trimmed)
	if err == nil && len(addrs) > 0 {
		out := make([]string, 0, min(len(addrs), *budget))
		for _, a := range addrs {
			if *budget <= 0 || a == nil {
				break
			}
			var formatted string
			name := sanitizeSingleLineHeader(strings.TrimSpace(a.Name))
			addr := sanitizeSingleLineHeader(strings.TrimSpace(a.Address))
			if name != "" && addr != "" {
				formatted = name + " <" + addr + ">"
			} else if addr != "" {
				formatted = addr
			} else {
				formatted = name
			}
			if formatted == "" {
				continue
			}
			out = append(out, truncateUTF8Plain(redactor.RedactString(formatted), MaxIMAPAddressBytes))
			*budget--
		}
		return out
	}

	// Fallback when header uses non-RFC5322 syntax: split by comma with strict budget.
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, min(len(parts), *budget))
	for _, p := range parts {
		if *budget <= 0 {
			break
		}
		s := strings.TrimSpace(p)
		if s == "" {
			continue
		}
		s = decodeRFC2047Header(dec, s)
		s = sanitizeSingleLineHeader(s)
		if s == "" {
			continue
		}
		out = append(out, truncateUTF8Plain(redactor.RedactString(s), MaxIMAPAddressBytes))
		*budget--
	}
	return out
}

func decodeContentTransferEncoding(raw []byte, encoding string, maxBytes int) ([]byte, bool) {
	fallback := func() ([]byte, bool) {
		if maxBytes > 0 && len(raw) > maxBytes {
			return raw[:maxBytes], true
		}
		return raw, false
	}
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		cleaned := make([]byte, 0, len(raw))
		for _, b := range raw {
			if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
				cleaned = append(cleaned, b)
			}
		}
		// Tolerate missing trailing '=' padding common in automated/transactional mails.
		if len(cleaned) > 0 && cleaned[len(cleaned)-1] != '=' {
			if rem := len(cleaned) % 4; rem == 2 || rem == 3 {
				for i := 0; i < 4-rem; i++ {
					cleaned = append(cleaned, '=')
				}
			}
		}
		dec := base64.NewDecoder(base64.StdEncoding, bytes.NewReader(cleaned))
		out, truncated, err := readBoundedWithFlag(dec, maxBytes)
		if err != nil {
			if len(out) > 0 {
				return out, truncated
			}
			return fallback()
		}
		return out, truncated
	case "quoted-printable":
		qp := quotedprintable.NewReader(bytes.NewReader(raw))
		out, truncated, err := readBoundedWithFlag(qp, maxBytes)
		if err != nil {
			if len(out) > 0 {
				return out, truncated
			}
			return fallback()
		}
		return out, truncated
	default:
		return fallback()
	}
}

func decodeBodyCharset(raw []byte, charset string, maxBytes int) string {
	if len(raw) == 0 {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = MaxIMAPTextPartBytes * 4
	}
	charset, _, _ = strings.Cut(strings.TrimSpace(charset), "*")
	decoded, err := decodeTextWithEncoding(raw, charset, maxBytes)
	if err != nil {
		return string(bytes.ToValidUTF8(raw, []byte("\uFFFD")))
	}
	return decoded
}

// extractPlainTextFromHTML strips all HTML tags, scripts, styles, and tracking images
// using golang.org/x/net/html tokenizer, returning readable plain text with preserved paragraph breaks.
func extractPlainTextFromHTML(src string) string {
	if strings.TrimSpace(src) == "" {
		return ""
	}
	z := html.NewTokenizer(strings.NewReader(src))
	var out strings.Builder
	skipDepth := 0
	lastWasSpace := false
	newlineCount := 0

	emitNewline := func() {
		if out.Len() == 0 || newlineCount >= 2 {
			return
		}
		out.WriteByte('\n')
		newlineCount++
		lastWasSpace = true
	}

	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return strings.TrimSpace(out.String())
		case html.StartTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if isSkippedHTMLTag(tag) {
				skipDepth++
				continue
			}
			if skipDepth > 0 {
				continue
			}
			if isBlockHTMLTag(tag) {
				emitNewline()
			}
		case html.EndTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if isSkippedHTMLTag(tag) {
				if skipDepth > 0 {
					skipDepth--
				}
				continue
			}
			if skipDepth > 0 {
				continue
			}
			if isBlockHTMLTag(tag) {
				emitNewline()
			}
		case html.SelfClosingTagToken:
			if skipDepth > 0 {
				continue
			}
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if tag == "br" || tag == "hr" {
				emitNewline()
			}
		case html.TextToken:
			if skipDepth > 0 {
				continue
			}
			// html.Tokenizer.Text() already unescapes HTML entities once; never double-unescape.
			text := string(z.Text())
			for _, r := range text {
				if r == '\r' || r == '\n' || r == '\t' || unicode.IsSpace(r) {
					if !lastWasSpace && out.Len() > 0 {
						out.WriteByte(' ')
						lastWasSpace = true
					}
					continue
				}
				if unicode.IsControl(r) {
					continue
				}
				out.WriteRune(r)
				lastWasSpace = false
				newlineCount = 0
			}
		}
	}
}

func isSkippedHTMLTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "head", "title", "svg", "iframe", "object", "template":
		return true
	default:
		return false
	}
}

func isBlockHTMLTag(tag string) bool {
	switch tag {
	case "p", "div", "br", "hr", "li", "ul", "ol", "tr", "table", "blockquote", "pre",
		"h1", "h2", "h3", "h4", "h5", "h6", "section", "article", "header", "footer", "aside", "nav":
		return true
	default:
		return false
	}
}

func sanitizeSingleLineHeader(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || r == ' ' {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if r == 0 || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

func truncateUTF8Plain(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func readBoundedSoft(r io.Reader, maxBytes int) ([]byte, error) {
	buf, _, err := readBoundedWithFlag(r, maxBytes)
	return buf, err
}

func readBoundedWithFlag(r io.Reader, maxBytes int) ([]byte, bool, error) {
	if maxBytes <= 0 {
		return nil, false, nil
	}
	lr := io.LimitReader(r, int64(maxBytes)+1)
	data, err := io.ReadAll(lr)
	truncated := len(data) > maxBytes
	if truncated {
		data = data[:maxBytes]
	}
	if err != nil {
		if len(data) > 0 {
			return data, truncated, err
		}
		return nil, false, err
	}
	return data, truncated, nil
}

func formatPartPath(part []int) string {
	var b strings.Builder
	for i, n := range part {
		if i > 0 {
			b.WriteByte('.')
		}
		fmt.Fprintf(&b, "%d", n)
	}
	return b.String()
}

func validateIMAPMailboxName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("mailbox must be a non-empty string")
	}
	if len(name) > MaxIMAPHeaderValueBytes {
		return fmt.Errorf("mailbox exceeds maximum length of %d bytes", MaxIMAPHeaderValueBytes)
	}
	for _, r := range name {
		if r == 0 || r == '\r' || r == '\n' || unicode.IsControl(r) {
			return fmt.Errorf("mailbox must not contain control characters")
		}
	}
	return nil
}

func parseStrictUint32JS(v engine.Value, fieldName string, allowZero bool) (uint32, error) {
	if !v.IsNumber() {
		return 0, domain.InvalidArgument(fmt.Sprintf("%s must be an integer", fieldName))
	}
	f := v.AsNumber()
	minVal := float64(1)
	if allowZero {
		minVal = 0
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < minVal || f > math.MaxUint32 || math.Trunc(f) != f {
		return 0, domain.InvalidArgument(fmt.Sprintf("%s out of range", fieldName))
	}
	return uint32(f), nil
}

func parseStrictIntRangeJS(v engine.Value, fieldName string, minVal, maxVal int) (int, error) {
	if !v.IsNumber() {
		return 0, domain.InvalidArgument(fmt.Sprintf("%s must be an integer between %d and %d", fieldName, minVal, maxVal))
	}
	f := v.AsNumber()
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < float64(minVal) || f > float64(maxVal) {
		return 0, domain.InvalidArgument(fmt.Sprintf("%s must be an integer between %d and %d", fieldName, minVal, maxVal))
	}
	return int(f), nil
}

func parseStrictPositiveUint32Go(v any) (uint32, error) {
	switch n := v.(type) {
	case int:
		if n < 1 || int64(n) > math.MaxUint32 {
			return 0, fmt.Errorf("must be a positive 32-bit integer")
		}
		return uint32(n), nil
	case int64:
		if n < 1 || n > math.MaxUint32 {
			return 0, fmt.Errorf("must be a positive 32-bit integer")
		}
		return uint32(n), nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < 1 || n > math.MaxUint32 {
			return 0, fmt.Errorf("must be a positive 32-bit integer")
		}
		return uint32(n), nil
	default:
		return 0, fmt.Errorf("must be a positive 32-bit integer")
	}
}
