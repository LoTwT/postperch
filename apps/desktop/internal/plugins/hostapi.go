package plugins

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

// KVStore provides per-instance isolated key-value storage (e.g., ETag/Last-Modified cache).
// PR-3b implements this interface backed by SQLite plugin_kv.
type KVStore interface {
	Get(ctx context.Context, instanceID, key string) (value string, found bool, err error)
	Set(ctx context.Context, instanceID, key, value string) error
	Delete(ctx context.Context, instanceID, key string) error
}

// MemoryKVStore is an in-memory instance-isolated KVStore implementation for tests and headless runs.
type MemoryKVStore struct {
	mu   sync.RWMutex
	data map[string]map[string]string
}

func NewMemoryKVStore() *MemoryKVStore {
	return &MemoryKVStore{data: make(map[string]map[string]string)}
}

func (m *MemoryKVStore) Get(ctx context.Context, instanceID, key string) (string, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := checkRunValidator(ctx); err != nil {
		return "", false, err
	}
	ns, ok := m.data[instanceID]
	if !ok {
		return "", false, nil
	}
	v, exists := ns[key]
	return v, exists, nil
}

func (m *MemoryKVStore) Set(ctx context.Context, instanceID, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := checkRunValidator(ctx); err != nil {
		return err
	}
	ns, ok := m.data[instanceID]
	if !ok {
		ns = make(map[string]string)
		m.data[instanceID] = ns
	}
	ns[key] = value
	return nil
}

func (m *MemoryKVStore) Delete(ctx context.Context, instanceID, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := checkRunValidator(ctx); err != nil {
		return err
	}
	if ns, ok := m.data[instanceID]; ok {
		delete(ns, key)
	}
	return nil
}

// BatchCommitRequest carries a redacted batch of messages and checkpoint for atomic persistence.
type BatchCommitRequest struct {
	InstanceID         string           `json:"instance_id"`
	Messages           []map[string]any `json:"messages"`
	Checkpoint         json.RawMessage  `json:"checkpoint"`
	HasCheckpoint      bool             `json:"has_checkpoint,omitempty"`
	ExpectedRevision   int64            `json:"expected_revision"`
	HasExpectedRev     bool             `json:"has_expected_revision,omitempty"`
	ExpectedCheckpoint json.RawMessage  `json:"expected_checkpoint,omitempty"`
	HasExpectedCP      bool             `json:"has_expected_checkpoint,omitempty"`
	CheckpointKVKey    string           `json:"checkpoint_kv_key,omitempty"`
}

// BatchCommitResult reports the result of an atomic source batch commit.
type BatchCommitResult struct {
	Committed       int   `json:"committed"`
	Deduplicated    int   `json:"deduplicated,omitempty"`
	ObservedUpdated int   `json:"observed_updated,omitempty"`
	Revision        int64 `json:"revision"`
}

// BatchCommitter persists source batches atomically.
// PR-3b implements this interface backed by SQLite BEGIN IMMEDIATE transactions.
type BatchCommitter interface {
	CommitBatch(ctx context.Context, req BatchCommitRequest) (BatchCommitResult, error)
}

// EntityLookupStore provides synchronous read-only lookup of existing entities bound to the
// current source plugin instance's active source_key.
type EntityLookupStore interface {
	LookupEntities(ctx context.Context, instanceID string, keys []string) (map[string]domain.EntityLookupSnapshot, error)
}

// runState tracks per-Call execution context, generation, and thrown host errors so Go callers
// can still inspect sentinel errors via errors.Is when a host error propagates uncaught out of JS.
type runState struct {
	ctx            context.Context
	gen            uint64
	readOnly       bool
	mu             sync.Mutex
	hostErrors     map[*engine.Object]error
	lastExpiredErr error
	imapSess       *imapRunSession
}

func (rs *runState) getOrCreateIMAPSession() *imapRunSession {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.imapSess == nil {
		rs.imapSess = newIMAPRunSession()
	}
	return rs.imapSess
}

func (rs *runState) tryGracefulIMAPLogout(s *Sandbox) {
	if rs == nil {
		return
	}
	rs.mu.Lock()
	sess := rs.imapSess
	rs.mu.Unlock()
	if sess != nil {
		sess.tryGracefulLogout(s, rs)
	}
}

func (rs *runState) forceCloseIMAPTeardown() {
	if rs == nil {
		return
	}
	rs.mu.Lock()
	sess := rs.imapSess
	rs.mu.Unlock()
	if sess != nil {
		sess.forceCloseTeardown()
	}
}

func isReadOnlyHook(hookName string) bool {
	return hookName == "testConnection"
}

func newRunState(ctx context.Context, gen uint64, readOnly bool) *runState {
	return &runState{
		ctx:        ctx,
		gen:        gen,
		readOnly:   readOnly,
		hostErrors: make(map[*engine.Object]error),
	}
}

func (rs *runState) recordHostError(obj *engine.Object, err error) {
	if rs == nil || obj == nil || err == nil {
		return
	}
	rs.mu.Lock()
	rs.hostErrors[obj] = err
	if errors.Is(err, ErrRunExpired) {
		rs.lastExpiredErr = err
	}
	rs.mu.Unlock()
}

func (rs *runState) lastExpiredError() error {
	if rs == nil {
		return nil
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.lastExpiredErr
}

func (rs *runState) lookupHostError(v engine.Value) (error, bool) {
	if rs == nil || !v.IsObject() {
		return nil, false
	}
	rs.mu.Lock()
	err, ok := rs.hostErrors[v.AsObject()]
	rs.mu.Unlock()
	return err, ok
}

func installHostAPI(rt *moejs.Runtime, s *Sandbox, rs *runState) error {
	realm := rt.Realm()
	bufIntrinsics, err := captureIntrinsicBufferHelpers(realm)
	if err != nil {
		return err
	}

	hostObj := realm.NewObject()
	setFrozenProp(realm, hostObj, "instanceId", moejs.String(s.instanceID))

	// host.config
	configObj := realm.NewObject()
	setFrozenProp(realm, configObj, "get", rt.Function("get", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		keyStr, err := r.ToString(engine.Arg(args, 0))
		if err != nil {
			return engine.Undefined(), err
		}
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		val, ok := lookupConfigValue(s.config, keyStr.String())
		if !ok {
			return engine.Undefined(), nil
		}
		return rt.FromGo(s.redactor.RedactValue(val))
	}))
	configObj.Freeze(realm)
	setFrozenProp(realm, hostObj, "config", engine.ObjectValue(configObj))

	// host.http
	httpObj := realm.NewObject()
	setFrozenProp(realm, httpObj, "request", rt.Function("request", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		return handleHostHTTPRequest(rt, r, s, rs, bufIntrinsics, engine.Arg(args, 0))
	}))
	httpObj.Freeze(realm)
	setFrozenProp(realm, hostObj, "http", engine.ObjectValue(httpObj))

	// host.crypto
	cryptoObj := realm.NewObject()
	setFrozenProp(realm, cryptoObj, "sha256", rt.Function("sha256", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		data, err := extractBytesArg(r, engine.Arg(args, 0), bufIntrinsics, s.maxDecodeBytes)
		if err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		sum := sha256.Sum256(data)
		return moejs.String(hex.EncodeToString(sum[:])), nil
	}))
	setFrozenProp(realm, cryptoObj, "hasHmacSecret", rt.Function("hasHmacSecret", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if len(args) != 1 {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.crypto.hasHmacSecret requires exactly 1 non-empty string argument"))
		}
		refVal := args[0]
		if !refVal.IsString() {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.crypto.hasHmacSecret: secret_ref must be a string"))
		}
		secretRef := strings.TrimSpace(refVal.AsString().String())
		if secretRef == "" {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.crypto.hasHmacSecret: secret_ref must be a non-empty string"))
		}
		if !slices.Contains(s.manifest.Permissions.CryptoHMACSecrets, secretRef) {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: %q is not authorized in crypto_hmac_secrets", ErrSecretNotAuthorized, secretRef))
		}
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if s.secrets == nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: secret provider unavailable", ErrSecretNotAuthorized))
		}
		secretVal, err := s.secrets.GetSecret(rs.ctx, s.instanceID, secretRef)
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if err != nil {
			if errors.Is(err, ErrSecretNotFound) || errors.Is(err, secrets.ErrSecretNotFound) {
				return engine.Bool(false), nil
			}
			// Fail closed on Keychain lock or backend storage errors without exposing backend details or secret material.
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: hmac secret backend unavailable for %q", ErrRedactionUnavailable, secretRef))
		}
		if secretVal == "" {
			return engine.Bool(false), nil
		}
		s.redactor.AddSecret(secretVal)
		return engine.Bool(true), nil
	}))
	setFrozenProp(realm, cryptoObj, "hmacSha256", rt.Function("hmacSha256", 2, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if len(args) != 2 {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.crypto.hmacSha256 requires exactly 2 arguments (secret_ref, payload)"))
		}
		refVal := args[0]
		if !refVal.IsString() {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.crypto.hmacSha256: secret_ref must be a string"))
		}
		secretRef := strings.TrimSpace(refVal.AsString().String())
		if secretRef == "" {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.crypto.hmacSha256: secret_ref must be a non-empty string"))
		}
		payload, err := extractStrictBytesArg(r, args[1], bufIntrinsics, s.maxDecodeBytes, "host.crypto.hmacSha256: payload")
		if err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if !slices.Contains(s.manifest.Permissions.CryptoHMACSecrets, secretRef) {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: %q is not authorized in crypto_hmac_secrets", ErrSecretNotAuthorized, secretRef))
		}
		if s.secrets == nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: secret provider unavailable", ErrSecretNotAuthorized))
		}
		secretVal, err := s.secrets.GetSecret(rs.ctx, s.instanceID, secretRef)
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if err != nil {
			if errors.Is(err, ErrSecretNotFound) || errors.Is(err, secrets.ErrSecretNotFound) {
				return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: %w: secret %q not configured", ErrSecretNotAuthorized, ErrSecretNotFound, secretRef))
			}
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: hmac secret backend unavailable for %q", ErrRedactionUnavailable, secretRef))
		}
		if secretVal == "" {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: secret %q is empty", ErrSecretNotAuthorized, secretRef))
		}
		s.redactor.AddSecret(secretVal)
		mac := hmac.New(sha256.New, []byte(secretVal))
		_, _ = mac.Write(payload)
		return moejs.String(hex.EncodeToString(mac.Sum(nil))), nil
	}))
	cryptoObj.Freeze(realm)
	setFrozenProp(realm, hostObj, "crypto", engine.ObjectValue(cryptoObj))

	// host.text
	textObj := realm.NewObject()
	setFrozenProp(realm, textObj, "decode", rt.Function("decode", 2, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		rawBytes, err := extractBytesArg(r, engine.Arg(args, 0), bufIntrinsics, s.maxDecodeBytes)
		if err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		encStr, err := r.ToString(engine.Arg(args, 1))
		if err != nil {
			return engine.Undefined(), err
		}
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		decoded, err := decodeTextWithEncoding(rawBytes, encStr.String(), s.maxDecodeBytes)
		if err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		// Always redact decoded text and charge realm memory before returning to JS.
		redacted := s.redactor.RedactString(decoded)
		if err := r.ChargeMemory(len(redacted)); err != nil {
			return engine.Undefined(), err
		}
		return moejs.String(redacted), nil
	}))
	textObj.Freeze(realm)
	setFrozenProp(realm, hostObj, "text", engine.ObjectValue(textObj))

	// host.kv
	kvObj := realm.NewObject()
	setFrozenProp(realm, kvObj, "get", rt.Function("get", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		keyStr, err := r.ToString(engine.Arg(args, 0))
		if err != nil {
			return engine.Undefined(), err
		}
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if s.kv == nil {
			return engine.Null(), nil
		}
		val, found, err := s.kv.Get(rs.ctx, s.instanceID, keyStr.String())
		if err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if !found {
			return engine.Null(), nil
		}
		redacted := s.redactor.RedactString(val)
		if err := r.ChargeMemory(len(redacted)); err != nil {
			return engine.Undefined(), err
		}
		return moejs.String(redacted), nil
	}))
	setFrozenProp(realm, kvObj, "set", rt.Function("set", 2, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if rs.readOnly {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: host.kv.set is disabled in read-only hook", ErrUnsupportedRoleCapability))
		}
		// Entry check before any JS conversion (which may trigger user-defined toString()).
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		keyStr, err := r.ToString(engine.Arg(args, 0))
		if err != nil {
			return engine.Undefined(), err
		}
		valStr, err := r.ToString(engine.Arg(args, 1))
		if err != nil {
			return engine.Undefined(), err
		}
		key := keyStr.String()
		val := valStr.String()
		if len(key)+len(val) > s.maxDecodeBytes {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: kv entry exceeds %d bytes", ErrInputTooLarge, s.maxDecodeBytes))
		}
		redactedKey := s.redactor.RedactString(key)
		redactedVal := s.redactor.RedactString(val)
		// Write-point re-check AFTER conversion & redaction, immediately before persistence (R1-b / R02).
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if s.kv == nil {
			return engine.Undefined(), nil
		}
		if err := s.kv.Set(rs.ctx, s.instanceID, redactedKey, redactedVal); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		return engine.Undefined(), nil
	}))
	setFrozenProp(realm, kvObj, "delete", rt.Function("delete", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if rs.readOnly {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: host.kv.delete is disabled in read-only hook", ErrUnsupportedRoleCapability))
		}
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		keyStr, err := r.ToString(engine.Arg(args, 0))
		if err != nil {
			return engine.Undefined(), err
		}
		redactedKey := s.redactor.RedactString(keyStr.String())
		// Write-point re-check AFTER conversion & redaction, immediately before persistence (R02).
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		if s.kv == nil {
			return engine.Undefined(), nil
		}
		if err := s.kv.Delete(rs.ctx, s.instanceID, redactedKey); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		return engine.Undefined(), nil
	}))
	kvObj.Freeze(realm)
	setFrozenProp(realm, hostObj, "kv", engine.ObjectValue(kvObj))

	// host.commitBatch & host.entities — ONLY exposed for Source role outside read-only hooks like testConnection (R05).
	if s.manifest.Role == RoleSource && !rs.readOnly {
		setFrozenProp(realm, hostObj, "commitBatch", rt.Function("commitBatch", 3, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
			return handleCommitBatch(rt, r, s, rs, args)
		}))

		entitiesObj := realm.NewObject()
		setFrozenProp(realm, entitiesObj, "lookup", rt.Function("lookup", 1, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
			return handleEntitiesLookup(rt, r, s, rs, args)
		}))
		entitiesObj.Freeze(realm)
		setFrozenProp(realm, hostObj, "entities", engine.ObjectValue(entitiesObj))
	}

	// host.imap — ONLY exposed for Source plugins declaring permissions.imap.
	installHostIMAPAPI(rt, realm, hostObj, s, rs)

	// host.log
	setFrozenProp(realm, hostObj, "log", rt.Function("log", 2, func(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		levelStr, err := r.ToString(engine.Arg(args, 0))
		if err != nil {
			return engine.Undefined(), err
		}
		msgStr, err := r.ToString(engine.Arg(args, 1))
		if err != nil {
			return engine.Undefined(), err
		}
		// Write-point re-check after JS argument conversion.
		if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
		level := strings.ToLower(strings.TrimSpace(levelStr.String()))
		switch level {
		case "info", "warn", "error":
		default:
			level = "info"
		}
		// ALWAYS redact BEFORE truncating (R2-b).
		entry := LogEntry{
			Timestamp: time.Now().UTC(),
			Level:     level,
			Message:   s.redactor.RedactAndTruncate(msgStr.String(), s.maxLogBytes),
		}
		s.logs.Push(entry)
		if s.logSink != nil {
			s.logSink(entry)
		}
		return engine.Undefined(), nil
	}))

	hostObj.Freeze(realm)
	// Define global `host` as non-writable, non-configurable so plugin code cannot replace it.
	desc := engine.DataDescriptor(engine.ObjectValue(hostObj), 0)
	desc.SetWritable(false)
	desc.SetConfigurable(false)
	desc.SetEnumerable(true)
	if err := realm.Global.DefinePropertyOrThrow(realm, engine.InternKey("host"), desc); err != nil {
		return err
	}
	return nil
}

func setFrozenProp(r *engine.Realm, obj *engine.Object, name string, val engine.Value) {
	desc := engine.DataDescriptor(val, 0)
	desc.SetWritable(false)
	desc.SetConfigurable(false)
	desc.SetEnumerable(true)
	_, _ = obj.DefineOwnProperty(r, engine.InternKey(name), desc)
}

func handleHostHTTPRequest(rt *moejs.Runtime, r *engine.Realm, s *Sandbox, rs *runState, intr *bufferIntrinsics, optsVal engine.Value) (engine.Value, error) {
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}
	if !optsVal.IsObject() {
		return engine.Undefined(), r.TypeError("host.http.request requires an options object")
	}
	optsObj := optsVal.AsObject()

	urlVal, err := optsObj.GetProp(r, engine.InternKey("url"))
	if err != nil {
		return engine.Undefined(), err
	}
	urlStr, err := r.ToString(urlVal)
	if err != nil {
		return engine.Undefined(), err
	}
	rawURL := strings.TrimSpace(urlStr.String())
	if rawURL == "" {
		return engine.Undefined(), r.TypeError("host.http.request: url is required")
	}

	method := http.MethodGet
	if mVal, err := optsObj.GetProp(r, engine.InternKey("method")); err != nil {
		return engine.Undefined(), err
	} else if !mVal.IsUndefined() && !mVal.IsNull() {
		mStr, err := r.ToString(mVal)
		if err != nil {
			return engine.Undefined(), err
		}
		if m := strings.ToUpper(strings.TrimSpace(mStr.String())); m != "" {
			method = m
		}
	}

	reqHeaders := make(http.Header)
	if hVal, err := optsObj.GetProp(r, engine.InternKey("headers")); err != nil {
		return engine.Undefined(), err
	} else if !hVal.IsUndefined() && !hVal.IsNull() {
		rawHdrs, err := rt.ToGoWith(hVal, moejs.DecodeOptions{MaxBytes: s.maxDecodeBytes})
		if err != nil {
			return engine.Undefined(), wrapDecodeHostError(r, rs, s.redactor, "host.http.request: headers", err)
		}
		hdrMap, ok := rawHdrs.(map[string]any)
		if !ok {
			return engine.Undefined(), r.TypeError("host.http.request: headers must be an object")
		}
		for k, v := range hdrMap {
			if v == nil {
				continue
			}
			reqHeaders.Set(k, fmt.Sprint(v))
		}
	}

	var bodyBytes []byte
	if bVal, err := optsObj.GetProp(r, engine.InternKey("body")); err != nil {
		return engine.Undefined(), err
	} else if !bVal.IsUndefined() && !bVal.IsNull() {
		bodyBytes, err = extractBytesArg(r, bVal, intr, s.maxDecodeBytes)
		if err != nil {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
		}
	}

	var timeoutMs int64
	if tVal, err := optsObj.GetProp(r, engine.InternKey("timeoutMs")); err != nil {
		return engine.Undefined(), err
	} else if !tVal.IsUndefined() && !tVal.IsNull() {
		f, err := r.ToNumber(tVal)
		if err != nil {
			return engine.Undefined(), err
		}
		if f > 0 {
			timeoutMs = int64(f)
		}
	}

	asBytes := false
	if abVal, err := optsObj.GetProp(r, engine.InternKey("asBytes")); err != nil {
		return engine.Undefined(), err
	} else if !abVal.IsUndefined() && !abVal.IsNull() {
		asBytes = abVal.AsBool()
	}

	// Re-check runCtx & runGen after all JS property reads/conversions.
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	// Derive request context from runCtx: plugin timeoutMs may ONLY shorten the remaining host budget.
	reqCtx := rs.ctx
	var reqCancel context.CancelFunc
	if timeoutMs > 0 {
		reqCtx, reqCancel = context.WithTimeout(rs.ctx, time.Duration(timeoutMs)*time.Millisecond)
		defer reqCancel()
	}

	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, fmt.Errorf("%w: invalid URL: %v", ErrDomainDenied, err))
	}

	var bodyReader io.Reader
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, parsedURL.String(), bodyReader)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}
	for k, vals := range reqHeaders {
		if strings.EqualFold(k, "Host") {
			if len(vals) > 0 {
				req.Host = vals[0]
			}
			continue
		}
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	resp, err := s.netGuard.Client().Do(req)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return engine.Undefined(), throwNetworkError(r, rs, s.redactor, err)
	}

	// Re-check runCtx & runGen before handing response back into JS.
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	// Build JS response object (statusText, headers, url, body are already redacted by NetworkGuard).
	resObj := r.NewObject()
	_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("status"), engine.IntValue(resp.StatusCode))
	statusText := strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)+" ")
	_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("status_text"), moejs.String(statusText))
	_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("statusText"), moejs.String(statusText))
	_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("ok"), engine.Bool(resp.StatusCode >= 200 && resp.StatusCode < 300))

	finalURL := rawURL
	redirected := false
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
		if resp.Request.Response != nil {
			redirected = true
		}
	}
	_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("url"), moejs.String(s.redactor.RedactString(finalURL)))
	_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("redirected"), engine.Bool(redirected))

	hdrObj := r.NewObject()
	for k, vals := range resp.Header {
		_ = hdrObj.CreateDataPropertyOrThrow(r, engine.InternKey(strings.ToLower(k)), moejs.String(strings.Join(vals, ", ")))
	}
	_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("headers"), engine.ObjectValue(hdrObj))

	if asBytes {
		copied := append([]byte(nil), respBytes...)
		if err := r.ChargeMemory(len(copied)); err != nil {
			return engine.Undefined(), err
		}
		u8, err := r.NewUint8Array(copied, nil)
		if err != nil {
			return engine.Undefined(), err
		}
		_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("body"), engine.ObjectValue(u8))
		_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("body_bytes"), engine.ObjectValue(u8))
	} else {
		bodyStr := string(respBytes)
		if err := r.ChargeMemory(len(bodyStr)); err != nil {
			return engine.Undefined(), err
		}
		_ = resObj.CreateDataPropertyOrThrow(r, engine.InternKey("body"), moejs.String(bodyStr))
	}

	return engine.ObjectValue(resObj), nil
}

func handleEntitiesLookup(rt *moejs.Runtime, r *engine.Realm, s *Sandbox, rs *runState, args []engine.Value) (engine.Value, error) {
	if s.manifest.Role != RoleSource || rs.readOnly {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: host.entities.lookup is only available to source plugins outside read-only hooks", ErrUnsupportedRoleCapability))
	}
	// Check 1: Before JS parameter decoding.
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}
	if s.entityLookup == nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: entity lookup is not configured", ErrUnsupportedRoleCapability))
	}
	if len(args) != 1 {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.entities.lookup requires exactly 1 entity_key array argument"))
	}

	keysVal := engine.Arg(args, 0)
	isArr, err := r.IsArray(keysVal)
	if err != nil {
		return engine.Undefined(), err
	}
	if !isArr {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.entities.lookup: keys must be an array of strings"))
	}

	rawVal, err := rt.ToGoWith(keysVal, moejs.DecodeOptions{MaxBytes: domain.MaxEntityLookupInputBytes})
	if err != nil {
		if isFatalEngineError(err) {
			return engine.Undefined(), err
		}
		var exc *engine.Exception
		if errors.As(err, &exc) {
			return engine.Undefined(), err
		}
		if errors.Is(err, moejs.ErrTooLarge) {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: %w", ErrInputTooLarge, domain.InvalidArgument(fmt.Sprintf("host.entities.lookup: keys input exceeds %d bytes", domain.MaxEntityLookupInputBytes))))
		}
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.entities.lookup: decode keys: %v", err)))
	}
	rawSlice, ok := rawVal.([]any)
	if !ok {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.entities.lookup: keys must be an array of strings"))
	}
	if len(rawSlice) > domain.MaxEntityLookupKeys {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.entities.lookup: %d keys exceeds limit of %d", len(rawSlice), domain.MaxEntityLookupKeys)))
	}

	keys := make([]string, len(rawSlice))
	totalBytes := 0
	for i, item := range rawSlice {
		k, ok := item.(string)
		if !ok {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.entities.lookup: keys[%d] must be a string", i)))
		}
		if strings.TrimSpace(k) == "" {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.entities.lookup: keys[%d] must be a non-empty string", i)))
		}
		if len(k) > domain.MaxEntityKeyBytes {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.entities.lookup: keys[%d] exceeds %d bytes", i, domain.MaxEntityKeyBytes)))
		}
		totalBytes += len(k)
		if totalBytes > domain.MaxEntityLookupInputBytes {
			return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: %w", ErrInputTooLarge, domain.InvalidArgument(fmt.Sprintf("host.entities.lookup: total key bytes exceeds %d bytes", domain.MaxEntityLookupInputBytes))))
		}
		keys[i] = k
	}

	// Check 2: After JS conversion/getters, immediately before SQLite WAL read query.
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	snaps, err := s.entityLookup.LookupEntities(rs.ctx, s.instanceID, keys)
	if err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	// Check 3: Before constructing/returning JS object so expired/uninstalled runs never return partial data.
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	// Construct null-prototype object and define own data properties via CreateDataPropertyOrThrow
	// so sensitive keys (__proto__, constructor, toString, etc.) can never cause prototype pollution.
	outObj := r.NewObjectWithProto(nil)
	if len(snaps) > 0 {
		sortedKeys := make([]string, 0, len(snaps))
		for k := range snaps {
			sortedKeys = append(sortedKeys, k)
		}
		slices.Sort(sortedKeys)
		for _, k := range sortedKeys {
			snap := snaps[k]
			itemObj := r.NewObject()
			if err := itemObj.CreateDataPropertyOrThrow(r, engine.InternKey("state"), moejs.String(s.redactor.RedactString(snap.State))); err != nil {
				return engine.Undefined(), err
			}
			if err := itemObj.CreateDataPropertyOrThrow(r, engine.InternKey("hash"), moejs.String(s.redactor.RedactString(snap.Hash))); err != nil {
				return engine.Undefined(), err
			}
			if err := itemObj.CreateDataPropertyOrThrow(r, engine.InternKey("seq"), engine.Int64Value(snap.Seq)); err != nil {
				return engine.Undefined(), err
			}
			if err := outObj.CreateDataPropertyOrThrow(r, engine.InternKey(k), engine.ObjectValue(itemObj)); err != nil {
				return engine.Undefined(), err
			}
		}
	}

	return engine.ObjectValue(outObj), nil
}

func parseStrictNonNegativeIntJS(v engine.Value, fieldName string) (int64, error) {
	if !v.IsNumber() {
		return 0, domain.InvalidArgument(fmt.Sprintf("%s must be a non-negative integer", fieldName))
	}
	f := v.AsNumber()
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f || f > 9007199254740991 {
		return 0, domain.InvalidArgument(fmt.Sprintf("%s must be a non-negative integer", fieldName))
	}
	return int64(f), nil
}

func handleCommitBatch(rt *moejs.Runtime, r *engine.Realm, s *Sandbox, rs *runState, args []engine.Value) (engine.Value, error) {
	if s.manifest.Role != RoleSource || rs.readOnly {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: host.commitBatch is disabled in read-only hook", ErrUnsupportedRoleCapability))
	}
	// Entry check before JS argument decoding.
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}
	if s.committer == nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: no batch committer configured", ErrUnsupportedRoleCapability))
	}

	messagesVal := engine.Arg(args, 0)
	checkpointVal := engine.Arg(args, 1)
	expectedRevVal := engine.Arg(args, 2)

	isArr, err := r.IsArray(messagesVal)
	if err != nil {
		return engine.Undefined(), err
	}
	if !isArr {
		return engine.Undefined(), r.TypeError("host.commitBatch: messages must be an array")
	}

	decodeOpts := moejs.DecodeOptions{MaxBytes: s.maxDecodeBytes}
	rawMessages, err := rt.ToGoWith(messagesVal, decodeOpts)
	if err != nil {
		return engine.Undefined(), wrapDecodeHostError(r, rs, s.redactor, "host.commitBatch: messages", err)
	}
	msgSlice, ok := rawMessages.([]any)
	if !ok {
		return engine.Undefined(), r.TypeError("host.commitBatch: messages must be an array")
	}
	if len(msgSlice) > domain.MaxBatchEntryCount {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.commitBatch: batch contains %d entries, exceeding limit of %d", len(msgSlice), domain.MaxBatchEntryCount)))
	}

	messages := make([]map[string]any, 0, len(msgSlice))
	for i, item := range msgSlice {
		m, ok := item.(map[string]any)
		if !ok || m == nil {
			return engine.Undefined(), r.TypeError("host.commitBatch: messages[%d] must be an object", i)
		}
		redactedMap, _ := s.redactor.RedactValue(m).(map[string]any)
		messages = append(messages, redactedMap)
	}

	serializedBatch, err := json.Marshal(messages)
	if err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.commitBatch: encode messages: %v", err)))
	}
	if len(serializedBatch) > domain.MaxBatchSerializedBytes {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, fmt.Errorf("%w: %w", ErrInputTooLarge, domain.InvalidArgument(fmt.Sprintf("host.commitBatch: serialized batch %d bytes exceeds limit %d", len(serializedBatch), domain.MaxBatchSerializedBytes))))
	}

	var (
		checkpointJSON json.RawMessage
		hasCheckpoint  bool
	)
	if !checkpointVal.IsUndefined() {
		hasCheckpoint = true
		if checkpointVal.IsNull() {
			checkpointJSON = json.RawMessage("null")
		} else {
			if err := rt.UnmarshalWith(checkpointVal, &checkpointJSON, decodeOpts); err != nil {
				return engine.Undefined(), wrapDecodeHostError(r, rs, s.redactor, "host.commitBatch: checkpoint", err)
			}
			checkpointJSON = s.redactor.RedactJSON(checkpointJSON)
		}
	}

	var (
		expectedRevision   int64
		hasExpectedRev     bool
		expectedCheckpoint json.RawMessage
		hasExpectedCP      bool
		checkpointKVKey    string
	)
	if !expectedRevVal.IsUndefined() && !expectedRevVal.IsNull() {
		if expectedRevVal.IsObject() {
			isOptsArr, err := r.IsArray(expectedRevVal)
			if err != nil {
				return engine.Undefined(), err
			}
			if isOptsArr {
				return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument("host.commitBatch: options must be a plain object or non-negative integer"))
			}
			optsObj := expectedRevVal.AsObject()
			for _, pk := range optsObj.OwnEnumerableStringKeys() {
				keyName := pk.ToJSString(r).String()
				switch keyName {
				case "expected_revision", "expected_checkpoint", "checkpoint_kv_key":
				default:
					return engine.Undefined(), throwHostError(r, rs, s.redactor, domain.InvalidArgument(fmt.Sprintf("host.commitBatch: unknown option %q", keyName)))
				}
			}
			if revProp, err := optsObj.GetProp(r, engine.InternKey("expected_revision")); err != nil {
				return engine.Undefined(), err
			} else if !revProp.IsUndefined() && !revProp.IsNull() {
				rev, revErr := parseStrictNonNegativeIntJS(revProp, "expected_revision")
				if revErr != nil {
					return engine.Undefined(), throwHostError(r, rs, s.redactor, revErr)
				}
				expectedRevision = rev
				hasExpectedRev = true
			}
			if cpProp, err := optsObj.GetProp(r, engine.InternKey("expected_checkpoint")); err != nil {
				return engine.Undefined(), err
			} else if !cpProp.IsUndefined() {
				hasExpectedCP = true
				if cpProp.IsNull() {
					expectedCheckpoint = json.RawMessage("null")
				} else {
					if err := rt.UnmarshalWith(cpProp, &expectedCheckpoint, decodeOpts); err != nil {
						return engine.Undefined(), wrapDecodeHostError(r, rs, s.redactor, "host.commitBatch: expected_checkpoint", err)
					}
					expectedCheckpoint = s.redactor.RedactJSON(expectedCheckpoint)
				}
			}
			if kvKeyProp, err := optsObj.GetProp(r, engine.InternKey("checkpoint_kv_key")); err != nil {
				return engine.Undefined(), err
			} else if !kvKeyProp.IsUndefined() && !kvKeyProp.IsNull() {
				kvKeyStr, err := r.ToString(kvKeyProp)
				if err != nil {
					return engine.Undefined(), err
				}
				checkpointKVKey = s.redactor.RedactString(strings.TrimSpace(kvKeyStr.String()))
			}
		} else {
			rev, revErr := parseStrictNonNegativeIntJS(expectedRevVal, "expected_revision")
			if revErr != nil {
				return engine.Undefined(), throwHostError(r, rs, s.redactor, revErr)
			}
			expectedRevision = rev
			hasExpectedRev = true
		}
	}

	// Write-point re-check AFTER all JS conversions/getters/toJSON (R1-b).
	if err := s.checkRunActive(rs.ctx, rs.gen); err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	res, err := s.committer.CommitBatch(rs.ctx, BatchCommitRequest{
		InstanceID:         s.instanceID,
		Messages:           messages,
		Checkpoint:         checkpointJSON,
		HasCheckpoint:      hasCheckpoint,
		ExpectedRevision:   expectedRevision,
		HasExpectedRev:     hasExpectedRev,
		ExpectedCheckpoint: expectedCheckpoint,
		HasExpectedCP:      hasExpectedCP,
		CheckpointKVKey:    checkpointKVKey,
	})
	if err != nil {
		return engine.Undefined(), throwHostError(r, rs, s.redactor, err)
	}

	outObj := r.NewObject()
	_ = outObj.CreateDataPropertyOrThrow(r, engine.InternKey("committed"), engine.IntValue(res.Committed))
	_ = outObj.CreateDataPropertyOrThrow(r, engine.InternKey("deduplicated"), engine.IntValue(res.Deduplicated))
	_ = outObj.CreateDataPropertyOrThrow(r, engine.InternKey("observed_updated"), engine.IntValue(res.ObservedUpdated))
	_ = outObj.CreateDataPropertyOrThrow(r, engine.InternKey("revision"), engine.Int64Value(res.Revision))
	return engine.ObjectValue(outObj), nil
}

type bufferIntrinsics struct {
	taTagGetter     *engine.Object
	taBufferGetter  *engine.Object
	taAtMethod      *engine.Object
	dvBufferGetter  *engine.Object
	dvByteLenGetter *engine.Object
}

func captureIntrinsicBufferHelpers(realm *engine.Realm) (*bufferIntrinsics, error) {
	probe, err := realm.NewUint8Array(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("capture Uint8Array intrinsic: %w", err)
	}
	u8Proto := probe.Proto()
	if u8Proto == nil {
		return nil, fmt.Errorf("capture Uint8Array intrinsic: missing Uint8Array.prototype")
	}
	taProto := u8Proto.Proto()
	if taProto == nil {
		return nil, fmt.Errorf("capture Uint8Array intrinsic: missing TypedArray.prototype")
	}
	tagDesc, ok := taProto.GetOwnProperty(engine.SymbolKey(engine.SymToStringTag))
	if !ok || !tagDesc.HasGet() || tagDesc.GetterObject() == nil {
		return nil, fmt.Errorf("capture Uint8Array intrinsic: missing TypedArray.prototype[Symbol.toStringTag] getter")
	}
	bufDesc, ok := taProto.GetOwnProperty(engine.InternKey("buffer"))
	if !ok || !bufDesc.HasGet() || bufDesc.GetterObject() == nil {
		return nil, fmt.Errorf("capture Uint8Array intrinsic: missing TypedArray.prototype.buffer getter")
	}
	atDesc, ok := taProto.GetOwnProperty(engine.InternKey("at"))
	if !ok || !atDesc.IsDataDescriptor() || !atDesc.Value.IsObject() {
		return nil, fmt.Errorf("capture Uint8Array intrinsic: missing TypedArray.prototype.at method")
	}

	intr := &bufferIntrinsics{
		taTagGetter:    tagDesc.GetterObject(),
		taBufferGetter: bufDesc.GetterObject(),
		taAtMethod:     atDesc.Value.AsObject(),
	}
	if dvCtorVal, ok := realm.Global.GetOwnDataValue(engine.InternKey("DataView")); ok && dvCtorVal.IsObject() {
		if dvProtoVal, ok := dvCtorVal.AsObject().GetOwnDataValue(engine.InternKey("prototype")); ok && dvProtoVal.IsObject() {
			dvProto := dvProtoVal.AsObject()
			if d, ok := dvProto.GetOwnProperty(engine.InternKey("buffer")); ok && d.HasGet() && d.GetterObject() != nil {
				intr.dvBufferGetter = d.GetterObject()
			}
			if d, ok := dvProto.GetOwnProperty(engine.InternKey("byteLength")); ok && d.HasGet() && d.GetterObject() != nil {
				intr.dvByteLenGetter = d.GetterObject()
			}
		}
	}
	return intr, nil
}

func validateTypedArrayView(r *engine.Realm, obj *engine.Object, intr *bufferIntrinsics, label string) error {
	if intr == nil || intr.taBufferGetter == nil || intr.taAtMethod == nil {
		return domain.InvalidArgument(label + " buffer validator unavailable")
	}
	bufVal, err := r.Call(engine.ObjectValue(intr.taBufferGetter), engine.ObjectValue(obj), nil)
	if err != nil {
		if isFatalEngineError(err) {
			return err
		}
		return domain.InvalidArgument(label + " buffer is invalid")
	}
	if bufVal.IsObject() && bufVal.AsObject().IsDetachedBuffer() {
		return domain.InvalidArgument(label + " buffer is detached")
	}
	// %TypedArray%.prototype.at(0) validates out-of-bounds ResizableArrayBuffer views
	// while succeeding with undefined on valid empty views (e.g. new Uint8Array(0)).
	if _, err := r.Call(engine.ObjectValue(intr.taAtMethod), engine.ObjectValue(obj), []engine.Value{engine.IntValue(0)}); err != nil {
		if isFatalEngineError(err) {
			return err
		}
		return domain.InvalidArgument(label + " buffer is detached or out of bounds")
	}
	return nil
}

func validateDataViewBuffer(r *engine.Realm, obj *engine.Object, intr *bufferIntrinsics) error {
	if intr == nil || intr.dvBufferGetter == nil || intr.dvByteLenGetter == nil {
		return domain.InvalidArgument("DataView buffer validator unavailable")
	}
	bufVal, err := r.Call(engine.ObjectValue(intr.dvBufferGetter), engine.ObjectValue(obj), nil)
	if err != nil {
		if isFatalEngineError(err) {
			return err
		}
		return domain.InvalidArgument("DataView buffer is invalid")
	}
	if bufVal.IsObject() && bufVal.AsObject().IsDetachedBuffer() {
		return domain.InvalidArgument("DataView buffer is detached")
	}
	if _, err := r.Call(engine.ObjectValue(intr.dvByteLenGetter), engine.ObjectValue(obj), nil); err != nil {
		if isFatalEngineError(err) {
			return err
		}
		return domain.InvalidArgument("DataView buffer is detached or out of bounds")
	}
	return nil
}

func extractStrictBytesArg(r *engine.Realm, v engine.Value, intr *bufferIntrinsics, maxBytes int, label string) ([]byte, error) {
	if v.IsString() {
		str := v.AsString().String()
		if maxBytes > 0 && len(str) > maxBytes {
			return nil, fmt.Errorf("%w: string input %d bytes exceeds limit %d", ErrInputTooLarge, len(str), maxBytes)
		}
		return []byte(str), nil
	}
	if !v.IsObject() {
		return nil, domain.InvalidArgument(label + " must be a string or Uint8Array")
	}
	obj := v.AsObject()
	if obj.Class() != engine.ClassTypedArray {
		return nil, domain.InvalidArgument(label + " must be a string or Uint8Array")
	}
	// Verify the immutable internal [[TypedArrayName]] slot via the intrinsic
	// %TypedArray%.prototype[Symbol.toStringTag] getter captured before any plugin
	// code runs, rejecting Uint8ClampedArray even if globalThis.Uint8Array or
	// object prototypes are tampered with.
	if intr == nil || intr.taTagGetter == nil {
		return nil, domain.InvalidArgument(label + " must be a string or Uint8Array")
	}
	tagVal, err := r.Call(engine.ObjectValue(intr.taTagGetter), engine.ObjectValue(obj), nil)
	if err != nil {
		if isFatalEngineError(err) {
			return nil, err
		}
		return nil, domain.InvalidArgument(label + " must be a string or Uint8Array")
	}
	if !tagVal.IsString() || tagVal.AsString().String() != "Uint8Array" {
		return nil, domain.InvalidArgument(label + " must be a string or Uint8Array")
	}
	if err := validateTypedArrayView(r, obj, intr, label+" Uint8Array"); err != nil {
		return nil, err
	}
	elems, ok := obj.TypedArrayElements()
	if !ok {
		return nil, domain.InvalidArgument(label + " must be a string or Uint8Array")
	}
	u8Data, isU8 := elems.([]uint8)
	if !isU8 {
		return nil, domain.InvalidArgument(label + " must be a string or Uint8Array")
	}
	if maxBytes > 0 && len(u8Data) > maxBytes {
		return nil, fmt.Errorf("%w: binary input %d bytes exceeds limit %d", ErrInputTooLarge, len(u8Data), maxBytes)
	}
	copied := make([]byte, len(u8Data))
	copy(copied, u8Data)
	return copied, nil
}

func extractBytesArg(r *engine.Realm, v engine.Value, intr *bufferIntrinsics, maxBytes int) ([]byte, error) {
	if v.IsObject() {
		obj := v.AsObject()
		switch obj.Class() {
		case engine.ClassArrayBuffer:
			if obj.IsDetachedBuffer() {
				return nil, domain.InvalidArgument("ArrayBuffer is detached")
			}
		case engine.ClassTypedArray:
			if err := validateTypedArrayView(r, obj, intr, "TypedArray"); err != nil {
				return nil, err
			}
		case engine.ClassDataView:
			if err := validateDataViewBuffer(r, obj, intr); err != nil {
				return nil, err
			}
		}
		if data, ok := obj.BufferData(); ok {
			if maxBytes > 0 && len(data) > maxBytes {
				return nil, fmt.Errorf("%w: binary input %d bytes exceeds limit %d", ErrInputTooLarge, len(data), maxBytes)
			}
			copied := make([]byte, len(data))
			copy(copied, data)
			return copied, nil
		}
	}
	s, err := r.ToString(v)
	if err != nil {
		return nil, err
	}
	str := s.String()
	if maxBytes > 0 && len(str) > maxBytes {
		return nil, fmt.Errorf("%w: string input %d bytes exceeds limit %d", ErrInputTooLarge, len(str), maxBytes)
	}
	return []byte(str), nil
}

func decodeTextWithEncoding(raw []byte, encName string, maxOutputBytes int) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(encName))
	if norm == "" {
		norm = "utf-8"
	}

	var enc encoding.Encoding
	switch norm {
	case "utf-8", "utf8":
		enc = unicode.UTF8
	case "gbk":
		enc = simplifiedchinese.GBK
	case "gb18030":
		enc = simplifiedchinese.GB18030
	case "gb2312", "gb_2312-80":
		enc = simplifiedchinese.GBK
	case "shift_jis", "shift-jis", "sjis", "x-sjis":
		enc = japanese.ShiftJIS
	case "euc-jp", "eucjp":
		enc = japanese.EUCJP
	case "iso-8859-1", "iso_8859-1", "latin1", "latin-1":
		enc = charmap.ISO8859_1
	case "windows-1252", "cp1252":
		enc = charmap.Windows1252
	default:
		var err error
		if enc, err = htmlindex.Get(norm); err != nil {
			if enc, err = ianaindex.IANA.Encoding(norm); err != nil || enc == nil {
				return "", fmt.Errorf("%w: unsupported text encoding %q", ErrUnsupportedEncoding, encName)
			}
		}
	}

	reader := transform.NewReader(bytes.NewReader(raw), enc.NewDecoder())
	limit := int64(maxOutputBytes)
	if limit <= 0 {
		limit = DefaultMaxDecodeBytes
	}
	out, err := readBounded(reader, limit)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return "", fmt.Errorf("%w: decoded text exceeds %d bytes", ErrInputTooLarge, limit)
		}
		return "", err
	}
	return string(out), nil
}

func isFatalEngineError(err error) bool {
	if err == nil {
		return false
	}
	var intr *engine.InterruptedError
	if errors.As(err, &intr) {
		return true
	}
	var mem *engine.MemoryLimitError
	if errors.As(err, &mem) {
		return true
	}
	return errors.Is(err, moejs.ErrMemoryLimit)
}

func wrapDecodeHostError(r *engine.Realm, rs *runState, redactor *Redactor, label string, err error) error {
	if isFatalEngineError(err) {
		return err
	}
	var exc *engine.Exception
	if errors.As(err, &exc) {
		return err
	}
	if errors.Is(err, moejs.ErrTooLarge) {
		return throwHostError(r, rs, redactor, fmt.Errorf("%w: %s: %w", ErrInputTooLarge, label, err))
	}
	return throwHostError(r, rs, redactor, domain.InvalidArgument(fmt.Sprintf("%s: %v", label, err)))
}

func throwHostError(r *engine.Realm, rs *runState, redactor *Redactor, err error) error {
	if isFatalEngineError(err) {
		return err
	}
	redacted := WrapRedactedError(err, redactor)
	errObj := r.NewError(engine.KindError, "%s", redacted.Error())
	rs.recordHostError(errObj, redacted)
	return r.Throw(engine.ObjectValue(errObj))
}

func throwNetworkError(r *engine.Realm, rs *runState, redactor *Redactor, err error) error {
	if isFatalEngineError(err) {
		return err
	}
	phase, mayHaveSent := ClassifyNetworkError(err)
	redacted := WrapRedactedError(err, redactor)
	var existing *NetworkError
	msgSource := redacted.Error()
	if errors.As(err, &existing) && existing != nil {
		if existing.Phase != "" {
			phase = existing.Phase
		}
		mayHaveSent = existing.MayHaveSent
		if existing.Message != "" {
			msgSource = existing.Message
			if redactor != nil {
				msgSource = redactor.RedactString(msgSource)
			}
		}
	}
	cleanMsg := cleanNetworkErrorMessage(phase, msgSource)
	netErr := &NetworkError{
		Phase:       phase,
		Message:     cleanMsg,
		MayHaveSent: mayHaveSent,
		Err:         redacted,
	}
	errObj := r.NewError(engine.KindError, "%s", netErr.Error())
	_ = errObj.CreateDataPropertyOrThrow(r, engine.InternKey("error_phase"), moejs.String(string(phase)))
	_ = errObj.CreateDataPropertyOrThrow(r, engine.InternKey("code"), moejs.String(string(phase)))
	_ = errObj.CreateDataPropertyOrThrow(r, engine.InternKey("may_have_sent"), engine.Bool(mayHaveSent))
	rs.recordHostError(errObj, netErr)
	return r.Throw(engine.ObjectValue(errObj))
}
