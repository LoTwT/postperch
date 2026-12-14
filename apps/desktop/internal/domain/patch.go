package domain

import (
	"bytes"
	"encoding/json"
)

// PatchOp describes the tri-state intent of a FieldPatch.
type PatchOp uint8

const (
	PatchPreserve PatchOp = iota
	PatchClear
	PatchSet
)

// FieldPatch distinguishes omitting a field (Preserve), explicitly clearing it (Clear),
// and assigning a new value (Set). Its zero value is PatchPreserve.
type FieldPatch[T any] struct {
	Op    PatchOp
	Value T
}

func Preserve[T any]() FieldPatch[T] {
	return FieldPatch[T]{Op: PatchPreserve}
}

func Clear[T any]() FieldPatch[T] {
	return FieldPatch[T]{Op: PatchClear}
}

func Set[T any](value T) FieldPatch[T] {
	return FieldPatch[T]{Op: PatchSet, Value: value}
}

func (p FieldPatch[T]) IsPreserve() bool { return p.Op == PatchPreserve }
func (p FieldPatch[T]) IsClear() bool    { return p.Op == PatchClear }
func (p FieldPatch[T]) IsSet() bool      { return p.Op == PatchSet }
func (p FieldPatch[T]) IsZero() bool     { return p.Op == PatchPreserve }

func (p *FieldPatch[T]) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		var zero T
		p.Op = PatchClear
		p.Value = zero
		return nil
	}
	var value T
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return err
	}
	p.Op = PatchSet
	p.Value = value
	return nil
}

func (p FieldPatch[T]) MarshalJSON() ([]byte, error) {
	if p.Op == PatchClear || p.Op == PatchPreserve {
		return []byte("null"), nil
	}
	return json.Marshal(p.Value)
}
