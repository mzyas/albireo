// Package store implements append-only v1/v2 session persistence and offloaded
// artifact storage compatible with @albiagent/store.
package store

import "errors"

// ErrorCode classifies session and artifact store errors.
type ErrorCode string

const (
	ErrInvalidID   ErrorCode = "invalid_id"
	ErrNotFound    ErrorCode = "not_found"
	ErrCorrupt     ErrorCode = "corrupt"
	ErrUnsupported ErrorCode = "unsupported"
)

// Error is a user-safe store error; its message never quotes file contents.
type Error struct {
	Code    ErrorCode
	Message string
}

func (e *Error) Error() string {
	return e.Message
}

// NewError constructs a typed store Error.
func NewError(code ErrorCode, message string) *Error {
	return &Error{Code: code, Message: message}
}

// IsCode reports whether err is a *Error with the given code.
func IsCode(err error, code ErrorCode) bool {
	var se *Error
	return errors.As(err, &se) && se.Code == code
}
