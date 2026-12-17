package domain

import (
	"errors"
	"fmt"
)

// ErrorCode identifies structured domain and storage errors.
type ErrorCode string

const (
	ErrCodeInvalidArgument          ErrorCode = "invalid_argument"
	ErrCodeNotFound                 ErrorCode = "not_found"
	ErrCodeConflict                 ErrorCode = "conflict"
	ErrCodeClaimNotActive           ErrorCode = "claim_not_active"
	ErrCodeTriageConflict           ErrorCode = "triage_conflict"
	ErrCodeHumanTriageProtected     ErrorCode = "human_triage_protected"
	ErrCodeStaleObservation         ErrorCode = "stale_observation"
	ErrCodeUnsupportedSchemaVersion ErrorCode = "unsupported_schema_version"
)

// Error represents a structured domain error with a stable machine-readable code.
type Error struct {
	Code          ErrorCode `json:"code"`
	Message       string    `json:"message"`
	Current       *Message  `json:"current,omitempty"`
	CurrentEntity *Entity   `json:"current_entity,omitempty"`
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// ErrorCodeOf extracts the domain ErrorCode from err, if present.
func ErrorCodeOf(err error) (ErrorCode, bool) {
	var domErr *Error
	if errors.As(err, &domErr) {
		return domErr.Code, true
	}
	return "", false
}

// IsErrorCode reports whether err carries the specified domain ErrorCode.
func IsErrorCode(err error, code ErrorCode) bool {
	got, ok := ErrorCodeOf(err)
	return ok && got == code
}

func InvalidArgument(message string) *Error {
	return &Error{Code: ErrCodeInvalidArgument, Message: message}
}

func NotFound(message string) *Error {
	return &Error{Code: ErrCodeNotFound, Message: message}
}

func Conflict(message string) *Error {
	return &Error{Code: ErrCodeConflict, Message: message}
}

func ClaimNotActive(message string) *Error {
	return &Error{Code: ErrCodeClaimNotActive, Message: message}
}

func TriageConflict(message string, current Message) *Error {
	snapshot := current.Clone()
	return &Error{
		Code:    ErrCodeTriageConflict,
		Message: message,
		Current: &snapshot,
	}
}

func HumanTriageProtected(message string, current *Message) *Error {
	var snapshot *Message
	if current != nil {
		cloned := current.Clone()
		snapshot = &cloned
	}
	return &Error{
		Code:    ErrCodeHumanTriageProtected,
		Message: message,
		Current: snapshot,
	}
}

func EntityTriageConflict(message string, current Entity) *Error {
	snapshot := current.Clone()
	return &Error{
		Code:          ErrCodeTriageConflict,
		Message:       message,
		CurrentEntity: &snapshot,
	}
}

func EntityHumanTriageProtected(message string, current *Entity) *Error {
	var snapshot *Entity
	if current != nil {
		cloned := current.Clone()
		snapshot = &cloned
	}
	return &Error{
		Code:          ErrCodeHumanTriageProtected,
		Message:       message,
		CurrentEntity: snapshot,
	}
}

func StaleObservation(message string, current Entity) *Error {
	snapshot := current.Clone()
	return &Error{
		Code:          ErrCodeStaleObservation,
		Message:       message,
		CurrentEntity: &snapshot,
	}
}

func UnsupportedSchemaVersion(found, maxSupported int) *Error {
	return &Error{
		Code: ErrCodeUnsupportedSchemaVersion,
		Message: fmt.Sprintf(
			"unsupported desktop database schema version %d (max supported: %d)",
			found,
			maxSupported,
		),
	}
}

func UnsupportedSchema(message string) *Error {
	return &Error{
		Code:    ErrCodeUnsupportedSchemaVersion,
		Message: message,
	}
}
