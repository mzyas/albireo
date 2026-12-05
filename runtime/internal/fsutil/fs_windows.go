//go:build windows

package fsutil

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// IsTransientErr reports whether err is a transient Windows file-locking error.
func IsTransientErr(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case windows.ERROR_ACCESS_DENIED,
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		syscall.EPERM,
		syscall.EACCES,
		syscall.EBUSY:
		return true
	default:
		return false
	}
}
