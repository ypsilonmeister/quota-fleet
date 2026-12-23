package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

// Managed worktrees (docs/28, Issue #118).

const (
	WorktreeCleanupOff        = "off"
	WorktreeCleanupReportOnly = "report-only"
	WorktreeCleanupEnforce    = "enforce"

	DefaultWorktreeKeepCompleted = 72 * time.Hour
	DefaultWorktreeSweepInterval = 10 * time.Minute

	// ManagedWorktreeDir and ManagedArchiveDir are the directories below workdir_root.
	ManagedWorktreeDir = "qf-worktrees"
	ManagedArchiveDir  = "qf-worktree-archive"
)

// WorktreesConfig is the `worktrees` section of fleet.yaml.
type WorktreesConfig struct {
	Cleanup         string   `yaml:"cleanup"`
	KeepCompleted   string   `yaml:"keep_completed"`
	KeepFailed      string   `yaml:"keep_failed"`
	SweepInterval   string   `yaml:"sweep_interval"`
	DisposablePaths []string `yaml:"disposable_paths"`
	MinFreeMB       int      `yaml:"min_free_mb"`
}

// EffectiveCleanup returns off, report-only or enforce.
func (w WorktreesConfig) EffectiveCleanup() string {
	if w.Cleanup == "" {
		return WorktreeCleanupOff
	}
	return w.Cleanup
}

func positiveDuration(value string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(value); err == nil && d > 0 {
		return d
	}
	return fallback
}

// KeepCompletedFor is how long a successfully finished worktree is kept.
func (w WorktreesConfig) KeepCompletedFor() time.Duration {
	if d, err := time.ParseDuration(w.KeepCompleted); err == nil && d >= 0 {
		return d
	}
	return DefaultWorktreeKeepCompleted
}

// KeepFailedFor is how long any other worktree is kept; false means it is never removed
// automatically.
func (w WorktreesConfig) KeepFailedFor() (time.Duration, bool) {
	d, err := time.ParseDuration(w.KeepFailed)
	return d, err == nil && d >= 0
}

func (w WorktreesConfig) SweepEvery() time.Duration {
	return positiveDuration(w.SweepInterval, DefaultWorktreeSweepInterval)
}

func (w WorktreesConfig) validate() error {
	var errs []error
	switch w.EffectiveCleanup() {
	case WorktreeCleanupOff, WorktreeCleanupReportOnly, WorktreeCleanupEnforce:
	default:
		errs = append(errs, errors.New("worktrees.cleanup must be off, report-only or enforce"))
	}
	for _, f := range []struct{ name, value string }{
		{"keep_completed", w.KeepCompleted}, {"keep_failed", w.KeepFailed}, {"sweep_interval", w.SweepInterval},
	} {
		if f.value == "" {
			continue
		}
		if d, err := time.ParseDuration(f.value); err != nil || d < 0 {
			errs = append(errs, fmt.Errorf("worktrees.%s must be a non-negative duration (got %q)", f.name, f.value))
		}
	}
	for _, p := range w.DisposablePaths {
		if !validDisposablePath(p) {
			errs = append(errs, fmt.Errorf("worktrees.disposable_paths: %q must be a relative path without '.', '..' or .git", p))
		}
	}
	if w.MinFreeMB < 0 {
		errs = append(errs, errors.New("worktrees.min_free_mb must be >= 0"))
	}
	return errors.Join(errs...)
}

func validDisposablePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\n") {
		return false
	}
	for _, part := range strings.Split(strings.TrimSuffix(p, "/"), "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// EndpointSnapshot identifies the machine a managed worktree was allocated on.
func EndpointSnapshot(h HostConfig) string {
	os := strings.ToLower(strings.TrimSpace(h.OS))
	if os == "" {
		os = "linux"
	}
	b, _ := json.Marshal(struct {
		Transport string `json:"transport"`
		SSH       string `json:"ssh"`
		OS        string `json:"os"`
	}{h.Transport, h.SSH, os})
	return string(b)
}

// ManagedRoot is the cleaned workdir_root of a host that can hold managed worktrees.
func ManagedRoot(h HostConfig) (string, bool) {
	root := strings.TrimSpace(h.WorkdirRoot)
	if !h.HostGateProbes() || !path.IsAbs(root) {
		return "", false
	}
	return path.Clean(root), true
}
