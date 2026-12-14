package domain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"strings"
)

// ParseStrictJSON decodes a single JSON value using json.Number (preserving exact numeric
// representations without float64 precision loss) and rejects trailing tokens.
func ParseStrictJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}

	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("unexpected trailing JSON token")
		}
		return nil, err
	}

	return value, nil
}

// ValidateJSONObject verifies that data is a single valid JSON object (not null, array, or scalar).
func ValidateJSONObject(data []byte) error {
	val, err := ParseStrictJSON(data)
	if err != nil {
		return InvalidArgument(fmt.Sprintf("invalid JSON object: %v", err))
	}
	if _, ok := val.(map[string]any); !ok {
		return InvalidArgument("value must be a JSON object")
	}
	return nil
}

// ValidateNonEmptyJSONObject verifies that data is a single valid JSON object with at least one key.
func ValidateNonEmptyJSONObject(data []byte) error {
	val, err := ParseStrictJSON(data)
	if err != nil {
		return InvalidArgument(fmt.Sprintf("invalid JSON object: %v", err))
	}
	obj, ok := val.(map[string]any)
	if !ok || len(obj) == 0 {
		return InvalidArgument("value must be a non-empty JSON object")
	}
	return nil
}

// ValidateDeliveryErrorJSON verifies that data is a JSON object containing non-empty string
// "code" and "message" fields.
func ValidateDeliveryErrorJSON(data []byte) error {
	val, err := ParseStrictJSON(data)
	if err != nil {
		return InvalidArgument(fmt.Sprintf("error must be a valid JSON object: %v", err))
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return InvalidArgument("error must be a JSON object")
	}
	code, ok := obj["code"].(string)
	if !ok || strings.TrimSpace(code) == "" {
		return InvalidArgument("error.code must be a non-empty string")
	}
	message, ok := obj["message"].(string)
	if !ok || strings.TrimSpace(message) == "" {
		return InvalidArgument("error.message must be a non-empty string")
	}
	return nil
}

// DeepJSONEqual compares two JSON documents for deep semantic equality while preserving
// exact arbitrary-precision numeric values (e.g. 9007199254740992 != 9007199254740993).
// Object key order is ignored; array order and missing-key vs explicit null are preserved.
func DeepJSONEqual(a, b []byte) (bool, error) {
	return CanonicalJSONEqual(a, b)
}

// CanonicalJSONEqual compares two JSON documents for deep semantic equality while preserving
// exact arbitrary-precision numeric values (e.g. 9007199254740992 != 9007199254740993).
// Object key order is ignored; array order and missing-key vs explicit null are preserved.
func CanonicalJSONEqual(a, b []byte) (bool, error) {
	va, err := ParseStrictJSON(a)
	if err != nil {
		return false, err
	}
	vb, err := ParseStrictJSON(b)
	if err != nil {
		return false, err
	}
	return jsonValuesEqual(va, vb)
}

func jsonValuesEqual(a, b any) (bool, error) {
	if a == nil || b == nil {
		return a == nil && b == nil, nil
	}

	switch va := a.(type) {
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb, nil
	case string:
		vb, ok := b.(string)
		return ok && va == vb, nil
	case json.Number:
		vb, ok := b.(json.Number)
		if !ok {
			return false, nil
		}
		return jsonNumbersEqual(va.String(), vb.String())
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false, nil
		}
		for i := range va {
			eq, err := jsonValuesEqual(va[i], vb[i])
			if err != nil || !eq {
				return false, err
			}
		}
		return true, nil
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false, nil
		}
		for k, elemA := range va {
			elemB, exists := vb[k]
			if !exists {
				return false, nil
			}
			eq, err := jsonValuesEqual(elemA, elemB)
			if err != nil || !eq {
				return false, err
			}
		}
		return true, nil
	default:
		return false, fmt.Errorf("unsupported JSON value type %T", a)
	}
}

type canonicalDecimal struct {
	zero   bool
	neg    bool
	digits string
	exp    *big.Int
}

// normalizeJSONNumber converts any valid JSON number string into a canonical
// sign * digits * 10^exp form in O(len(s)) time and space without expanding large exponents.
func normalizeJSONNumber(raw string) (canonicalDecimal, error) {
	if raw == "" {
		return canonicalDecimal{}, fmt.Errorf("empty JSON number")
	}

	s := raw
	neg := false
	if s[0] == '-' {
		neg = true
		s = s[1:]
	}

	mantissa := s
	expPart := ""
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		mantissa = s[:idx]
		expPart = s[idx+1:]
	}

	intPart := mantissa
	fracPart := ""
	if dot := strings.IndexByte(mantissa, '.'); dot >= 0 {
		intPart = mantissa[:dot]
		fracPart = mantissa[dot+1:]
	}

	exp := new(big.Int)
	if expPart != "" {
		if _, ok := exp.SetString(expPart, 10); !ok {
			return canonicalDecimal{}, fmt.Errorf("invalid JSON number exponent %q", raw)
		}
	}

	combined := intPart + fracPart
	trimmedLead := strings.TrimLeft(combined, "0")
	if trimmedLead == "" {
		return canonicalDecimal{zero: true}, nil
	}

	exp.Sub(exp, big.NewInt(int64(len(fracPart))))

	trimmedTrail := strings.TrimRight(trimmedLead, "0")
	droppedZeros := len(trimmedLead) - len(trimmedTrail)
	if droppedZeros > 0 {
		exp.Add(exp, big.NewInt(int64(droppedZeros)))
	}

	return canonicalDecimal{
		neg:    neg,
		digits: trimmedTrail,
		exp:    exp,
	}, nil
}

func jsonNumbersEqual(a, b string) (bool, error) {
	ca, err := normalizeJSONNumber(a)
	if err != nil {
		return false, err
	}
	cb, err := normalizeJSONNumber(b)
	if err != nil {
		return false, err
	}
	if ca.zero || cb.zero {
		return ca.zero && cb.zero, nil
	}
	return ca.neg == cb.neg && ca.digits == cb.digits && ca.exp.Cmp(cb.exp) == 0, nil
}
