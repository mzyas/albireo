//go:build !windows

package fsutil

// IsTransientErr reports whether err is a transient Windows file-locking error.
func IsTransientErr(error) bool {
	return false
}
