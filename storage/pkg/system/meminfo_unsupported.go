//go:build !linux && !windows && !solaris && !darwin && !(freebsd && cgo)

package system

// ReadMemInfo is not supported on platforms other than linux and windows.
func ReadMemInfo() (*MemInfo, error) {
	return nil, ErrNotSupportedPlatform
}
