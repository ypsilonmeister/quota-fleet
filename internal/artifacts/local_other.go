//go:build !unix

package artifacts

import (
	"errors"
	"os"
)

func openRootFileNoFollow(root *os.Root, name string, flag int, perm os.FileMode) (*os.File, error) {
	return root.OpenFile(name, flag, perm)
}

func flockExclusiveNB(_ *os.File) error {
	return nil
}

func unlockFile(_ *os.File) error {
	return nil
}

func acquireWorktreeLock() (func(), error) {
	return func() {}, nil
}

func procAvailable() error {
	return errors.New("procfs unavailable on this platform")
}

func pidAlive(_ int, _, _ string) (bool, string) {
	return true, "process_check_failed"
}

func anyNonceRunningInProc(_ map[string]struct{}) (bool, string) {
	return true, "process_check_failed"
}
