//go:build !linux

package backup

import (
	"context"
	"errors"
	"os"
	"runtime"
)

func Create(context.Context, string, string, int) (Snapshot, error) {
	return Snapshot{}, errors.New("backup creation is supported on Linux only")
}

func privateDirectory(info os.FileInfo) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o077 == 0
}
