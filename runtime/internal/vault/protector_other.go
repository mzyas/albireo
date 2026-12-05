//go:build !windows && !darwin && !linux

package vault

// DefaultProtector returns nil on platforms without a supported OS credential store.
func DefaultProtector(string) KeyProtector {
	return nil
}
