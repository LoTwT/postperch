package domain

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

type CursorKind string

const (
	CursorKindMessage  CursorKind = "message"
	CursorKindEntity   CursorKind = "entity"
	CursorKindDelivery CursorKind = "delivery"
)

// KeysetCursor represents a decoded stable pagination cursor for (ts DESC, id DESC).
type KeysetCursor struct {
	TS string `json:"ts"`
	ID string `json:"id"`
}

type rawKeysetCursor struct {
	Kind CursorKind `json:"k"`
	TS   string     `json:"ts"`
	ID   string     `json:"id"`
}

// EncodeKeysetCursor encodes a stable keyset cursor as unpadded base64url JSON.
func EncodeKeysetCursor(kind CursorKind, ts, id string) string {
	payload, err := json.Marshal(rawKeysetCursor{
		Kind: kind,
		TS:   ts,
		ID:   id,
	})
	if err != nil {
		panic(fmt.Sprintf("marshal keyset cursor: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(payload)
}

// DecodeKeysetCursor strictly validates and decodes a keyset cursor for the expected kind.
func DecodeKeysetCursor(kind CursorKind, raw string) (KeysetCursor, error) {
	if strings.TrimSpace(raw) == "" {
		return KeysetCursor{}, InvalidArgument("cursor must be a non-empty string")
	}

	unpadded := strings.TrimRight(raw, "=")
	if len(raw)-len(unpadded) > 2 || (len(unpadded) != len(raw) && len(raw)%4 != 0) {
		return KeysetCursor{}, InvalidArgument("cursor is malformed")
	}

	decoded, err := base64.RawURLEncoding.DecodeString(unpadded)
	if err != nil || !utf8.Valid(decoded) {
		return KeysetCursor{}, InvalidArgument("cursor is malformed")
	}
	if base64.RawURLEncoding.EncodeToString(decoded) != unpadded {
		return KeysetCursor{}, InvalidArgument("cursor is malformed")
	}

	parsed, err := ParseStrictJSON(decoded)
	if err != nil {
		return KeysetCursor{}, InvalidArgument("cursor is malformed")
	}

	obj, ok := parsed.(map[string]any)
	if !ok || len(obj) != 3 {
		return KeysetCursor{}, InvalidArgument("cursor is malformed")
	}

	k, ok := obj["k"].(string)
	if !ok {
		return KeysetCursor{}, InvalidArgument("cursor is malformed")
	}
	if CursorKind(k) != kind {
		return KeysetCursor{}, InvalidArgument(fmt.Sprintf("cursor does not match %s list", kind))
	}

	ts, ok := obj["ts"].(string)
	if !ok || !IsValidRFC3339(ts) {
		return KeysetCursor{}, InvalidArgument("cursor is malformed")
	}

	id, ok := obj["id"].(string)
	if !ok || strings.TrimSpace(id) == "" {
		return KeysetCursor{}, InvalidArgument("cursor is malformed")
	}

	return KeysetCursor{TS: ts, ID: id}, nil
}
