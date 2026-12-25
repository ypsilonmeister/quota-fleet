//go:build unix

package artifacts

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func openRootFileNoFollow(root *os.Root, name string, flag int, perm os.FileMode) (*os.File, error) {
	return root.OpenFile(name, flag|syscall.O_NOFOLLOW, perm)
}

func flockExclusiveNB(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return ErrLockBusy
	}
	return err
}

func unlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

func acquireWorktreeLock() (func(), error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, fmt.Errorf("resolve home dir for worktree lock: %w", err)
	}
	lockDir := filepath.Join(home, ".cache", "quota-fleet")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir worktree lock dir: %w", err)
	}
	lockPath := filepath.Join(lockDir, "worktree-prepare.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open worktree-prepare.lock: %w", err)
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrWorktreeBusy
		}
		return nil, fmt.Errorf("flock worktree-prepare.lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func procStatStartTime(stat string) (string, bool) {
	i := strings.LastIndex(stat, ") ")
	if i < 0 {
		return "", false
	}
	fields := strings.Fields(stat[i+2:])
	if len(fields) < 20 {
		return "", false
	}
	return fields[19], true
}

func procAvailable() error {
	data, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return err
	}
	if _, ok := procStatStartTime(string(data)); !ok {
		return errors.New("unparseable /proc/self/stat")
	}
	entries, err := os.ReadDir("/proc")
	if err != nil || len(entries) == 0 {
		return errors.New("/proc is unreadable")
	}
	return nil
}

func pidAlive(pid int, expectedStart, nonce string) (alive bool, reason string) {
	if pid <= 0 {
		return false, ""
	}
	if expectedStart != "" {
		statPath := filepath.Join("/proc", strconv.Itoa(pid), "stat")
		data, err := os.ReadFile(statPath)
		if errors.Is(err, os.ErrNotExist) {
			return false, ""
		}
		if err != nil {
			return true, "process_check_failed"
		}
		curStart, ok := procStatStartTime(string(data))
		if !ok {
			return true, "process_check_failed"
		}
		if curStart != expectedStart {
			// PID was reused by a different process.
			return false, ""
		}
		if nonce != "" {
			envPath := filepath.Join("/proc", strconv.Itoa(pid), "environ")
			envData, err := os.ReadFile(envPath)
			if err != nil {
				// Start time matched and environ cannot be read: fail closed.
				return true, "process_running"
			}
			needle := []byte("QF_LAUNCH_NONCE=" + nonce)
			for _, kv := range bytes.Split(envData, []byte{0}) {
				if bytes.Equal(kv, needle) {
					return true, "process_running"
				}
			}
			return false, ""
		}
		return true, "process_running"
	}

	// Legacy "<pid>" without starttime: fall back to kill(pid, 0).
	err := syscall.Kill(pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true, "process_running"
	}
	return false, ""
}

func anyNonceRunningInProc(nonces map[string]struct{}) (bool, string) {
	if len(nonces) == 0 {
		return false, ""
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true, "process_check_failed"
	}
	prefix := []byte("QF_LAUNCH_NONCE=")
	for _, entry := range entries {
		name := entry.Name()
		if !isAllDigits(name) {
			continue
		}
		envData, err := os.ReadFile(filepath.Join("/proc", name, "environ"))
		if err != nil {
			continue
		}
		for _, kv := range bytes.Split(envData, []byte{0}) {
			if !bytes.HasPrefix(kv, prefix) {
				continue
			}
			val := string(kv[len(prefix):])
			if _, hit := nonces[val]; hit {
				return true, "process_running"
			}
		}
	}
	return false, ""
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
