//go:build !linux

package doctor

import "errors"

// ErrFSUnsupported is returned when the OS or filesystem does not support a check.
var ErrFSUnsupported = errors.New("filesystem check unsupported")

func checkAccess(_ string, _, _, _ bool) (bool, error) {
	return false, ErrFSUnsupported
}

func statfsPath(_ string) (DiskUsage, error) {
	return DiskUsage{}, ErrFSUnsupported
}

func detectWSL() bool {
	return false
}
