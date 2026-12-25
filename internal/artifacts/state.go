package artifacts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// StateSchemaVersion is the current schema_version for artifact-retention.json.
	StateSchemaVersion = 1
	// StateFileName is the persisted artifact retention state filename under state_dir.
	StateFileName = "artifact-retention.json"
	// LockFileName is the cross-process lock filename under state_dir.
	LockFileName = ".artifact-retention.lock"
	// MaxStateFileBytes bounds the size of artifact-retention.json when reading.
	MaxStateFileBytes = 1 << 20 // 1 MiB
)

var (
	// ErrLockBusy is returned when another process already holds .artifact-retention.lock.
	ErrLockBusy = errors.New("artifacts: retention lock is busy")
	// ErrWorktreeBusy is returned when worktree-prepare.lock is held by another operation.
	ErrWorktreeBusy = errors.New("artifacts: worktree-prepare.lock is busy")
)

// InventoryStats aggregates run artifact size and count statistics without host names or paths.
type InventoryStats struct {
	TotalBytes          int64 `json:"total_bytes"`
	FileCount           int64 `json:"file_count"`
	JobDirCount         int64 `json:"job_dir_count"`
	CompressedFileCount int64 `json:"compressed_file_count"`
	HostsScanned        int   `json:"hosts_scanned"`
	HostsSkipped        int   `json:"hosts_skipped"`
}

// Add accumulates other into s.
func (s *InventoryStats) Add(other InventoryStats) {
	s.TotalBytes += other.TotalBytes
	s.FileCount += other.FileCount
	s.JobDirCount += other.JobDirCount
	s.CompressedFileCount += other.CompressedFileCount
	s.HostsScanned += other.HostsScanned
	s.HostsSkipped += other.HostsSkipped
}

// InventoryBreakdown splits artifact inventory across local and remote hosts.
type InventoryBreakdown struct {
	Total  InventoryStats `json:"total"`
	Local  InventoryStats `json:"local"`
	Remote InventoryStats `json:"remote"`
}

// RunResult summarizes the outcome of a single retention sweep.
type RunResult struct {
	EvaluatedJobs   int   `json:"evaluated_jobs"`
	ProtectedJobs   int   `json:"protected_jobs"`
	KeptJobs        int   `json:"kept_jobs"`
	CompressedJobs  int   `json:"compressed_jobs"`
	CompressedFiles int   `json:"compressed_files"`
	DeletedJobs     int   `json:"deleted_jobs"`
	SkippedJobs     int   `json:"skipped_jobs"`
	ReclaimedBytes  int64 `json:"reclaimed_bytes"`
	Errors          int   `json:"errors"`
}

// PolicySnapshot captures the effective durations used for a sweep.
type PolicySnapshot struct {
	CompressAfter string `json:"compress_after"`
	KeepCompleted string `json:"keep_completed"`
	KeepFailed    string `json:"keep_failed"`
}

// State is the JSON structure persisted to <state_dir>/artifact-retention.json.
type State struct {
	SchemaVersion int                `json:"schema_version"`
	InstanceID    string             `json:"instance_id"`
	LastCleanupAt *time.Time         `json:"last_cleanup_at,omitempty"`
	LastScanAt    *time.Time         `json:"last_scan_at,omitempty"`
	Mode          string             `json:"mode"`
	Policy        PolicySnapshot     `json:"policy"`
	Inventory     InventoryBreakdown `json:"inventory"`
	LastResult    RunResult          `json:"last_result"`
}

// ReadState safely reads and validates <state_dir>/artifact-retention.json.
// It returns (nil, os.ErrNotExist) when stateDir or the state file does not exist.
func ReadState(stateDir, expectedInstanceID string) (*State, error) {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return nil, os.ErrNotExist
	}
	dirInfo, err := os.Lstat(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("stat state dir: %w", err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("unsafe state dir %q: expected non-symlink directory", stateDir)
	}

	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, fmt.Errorf("open state dir root: %w", err)
	}
	defer root.Close()

	openedDir, err := root.Stat(".")
	if err != nil {
		return nil, fmt.Errorf("stat opened state dir: %w", err)
	}
	if !os.SameFile(dirInfo, openedDir) {
		return nil, fmt.Errorf("state dir %q changed while opening", stateDir)
	}

	linfo, err := root.Lstat(StateFileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("lstat state file: %w", err)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("unsafe state file %q: not a regular file", StateFileName)
	}
	if linfo.Size() > MaxStateFileBytes {
		return nil, fmt.Errorf("state file %q exceeds %d bytes", StateFileName, MaxStateFileBytes)
	}

	f, err := openRootFileNoFollow(root, StateFileName, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("open state file: %w", err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("fstat state file: %w", err)
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return nil, fmt.Errorf("state file %q changed while opening", StateFileName)
	}
	if finfo.Size() > MaxStateFileBytes {
		return nil, fmt.Errorf("state file %q exceeds %d bytes", StateFileName, MaxStateFileBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, MaxStateFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read state file: %w", err)
	}
	if int64(len(data)) > MaxStateFileBytes {
		return nil, fmt.Errorf("state file %q exceeds %d bytes", StateFileName, MaxStateFileBytes)
	}

	var st State
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&st); err != nil {
		return nil, fmt.Errorf("decode state file: %w", err)
	}
	if st.SchemaVersion != StateSchemaVersion {
		return nil, fmt.Errorf("unsupported state schema_version %d", st.SchemaVersion)
	}
	if exp := strings.TrimSpace(expectedInstanceID); exp != "" && strings.TrimSpace(st.InstanceID) != exp {
		return nil, fmt.Errorf("state instance_id mismatch: got %q, want %q", st.InstanceID, exp)
	}
	return &st, nil
}

// WriteState atomically writes st to <state_dir>/artifact-retention.json with mode 0600.
func WriteState(stateDir string, st *State) error {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return errors.New("artifacts: state dir must not be empty")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("mkdir state dir: %w", err)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(stateDir, ".artifact-retention-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	target := filepath.Join(stateDir, StateFileName)
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("rename state file: %w", err)
	}
	cleanup = false
	return nil
}

// AcquireRetentionLock acquires a non-blocking exclusive cross-process lock on
// <state_dir>/.artifact-retention.lock. When stateDir is empty it returns a no-op unlock.
func AcquireRetentionLock(stateDir string) (func(), error) {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir state dir: %w", err)
	}
	dirInfo, err := os.Lstat(stateDir)
	if err != nil {
		return nil, fmt.Errorf("lstat state dir: %w", err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("unsafe state dir %q: expected non-symlink directory", stateDir)
	}
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, fmt.Errorf("open state dir root: %w", err)
	}
	f, err := openRootFileNoFollow(root, LockFileName, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("open retention lock: %w", err)
	}
	if err := flockExclusiveNB(f); err != nil {
		_ = f.Close()
		_ = root.Close()
		return nil, err
	}
	return func() {
		_ = unlockFile(f)
		_ = f.Close()
		_ = root.Close()
	}, nil
}
