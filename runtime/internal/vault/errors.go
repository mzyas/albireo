// Package vault implements Albiagent's encrypted credential store, provider
// endpoint configuration store, scoped secret resolver, and OS key protectors
// with byte-level compatibility with @albiagent/vault.
package vault

import "errors"

// ErrorCode classifies vault and provider configuration failures.
type ErrorCode string

const (
	ErrUninitialized ErrorCode = "uninitialized"
	ErrLocked        ErrorCode = "locked"
	ErrBadKey        ErrorCode = "bad_key"
	ErrInvalid       ErrorCode = "invalid"
	ErrUnavailable   ErrorCode = "unavailable"
	ErrCorrupt       ErrorCode = "corrupt"
)

// Error is a user-safe vault error; its message never includes key material or subprocess output.
type Error struct {
	Code    ErrorCode
	Message string
}

func (e *Error) Error() string {
	return e.Message
}

// NewError creates a typed vault Error.
func NewError(code ErrorCode, message string) *Error {
	return &Error{Code: code, Message: message}
}

// IsCode reports whether err is a *Error with the given code.
func IsCode(err error, code ErrorCode) bool {
	var ve *Error
	return errors.As(err, &ve) && ve.Code == code
}
