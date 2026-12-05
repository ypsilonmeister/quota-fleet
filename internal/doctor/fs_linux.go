//go:build linux

package doctor

import (
	"errors"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrFSUnsupported is returned when the OS or filesystem does not support a check.
var ErrFSUnsupported = errors.New("filesystem check unsupported")

func checkAccess(path string, read, write, exec bool) (bool, error) {
	var mode uint32
	if read {
		mode |= unix.R_OK
	}
	if write {
		mode |= unix.W_OK
	}
	if exec {
		mode |= unix.X_OK
	}
	if mode == 0 {
		mode = unix.F_OK
	}
	err := unix.Access(path, mode)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EPERM) {
		return false, nil
	}
	if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) {
		return false, ErrFSUnsupported
	}
	return false, err
}

func statfsPath(path string) (DiskUsage, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) {
			return DiskUsage{}, ErrFSUnsupported
		}
		return DiskUsage{}, err
	}
	bsize := uint64(st.Bsize)
	if st.Bsize <= 0 {
		return DiskUsage{}, ErrFSUnsupported
	}
	total := st.Blocks * bsize
	if total == 0 {
		return DiskUsage{}, ErrFSUnsupported
	}
	return DiskUsage{
		TotalBytes:     total,
		AvailableBytes: st.Bavail * bsize,
		FilesTotal:     st.Files,
		FilesFree:      st.Ffree,
	}, nil
}

func detectWSL() bool {
	data, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(data))
	return strings.Contains(lower, "microsoft") || strings.Contains(lower, "wsl")
}
