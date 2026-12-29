package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultRoughMaxOutputBytes   = 512 * 1024      // 512 KiB
	DefaultRoughMaxDiffBytes     = 1024 * 1024     // 1 MiB
	DefaultRoughMaxFileBytes     = 512 * 1024      // 512 KiB
	DefaultRoughMaxRunFilesBytes = 4 * 1024 * 1024 // 4 MiB
	DefaultRoughMaxTrackedFiles  = 2000
)

// RoughTasksConfig configures Rough Task Mode (Issue #240).
type RoughTasksConfig struct {
	SweepInterval    string `yaml:"sweep_interval"`
	MaxOutputBytes   int    `yaml:"max_output_bytes"`
	MaxDiffBytes     int    `yaml:"max_diff_bytes"`
	MaxFileBytes     int    `yaml:"max_file_bytes"`
	MaxRunFilesBytes int    `yaml:"max_run_files_bytes"`
	MaxTrackedFiles  int    `yaml:"max_tracked_files"`
	MaxRunsRetained  int    `yaml:"max_runs_retained"`
}

// EffectiveRoughSweepInterval returns rough_tasks.sweep_interval or the Shepherd interval.
func (c *Config) EffectiveRoughSweepInterval() time.Duration {
	if c == nil {
		return DefaultShepherdInterval
	}
	return parseDurationOrDefault(c.RoughTasks.SweepInterval, c.Runtime.EffectiveShepherdInterval())
}

// EffectiveMaxOutputBytes returns rough_tasks.max_output_bytes or DefaultRoughMaxOutputBytes.
func (r RoughTasksConfig) EffectiveMaxOutputBytes() int {
	if r.MaxOutputBytes <= 0 {
		return DefaultRoughMaxOutputBytes
	}
	return r.MaxOutputBytes
}

// EffectiveMaxDiffBytes returns rough_tasks.max_diff_bytes or DefaultRoughMaxDiffBytes.
func (r RoughTasksConfig) EffectiveMaxDiffBytes() int {
	if r.MaxDiffBytes <= 0 {
		return DefaultRoughMaxDiffBytes
	}
	return r.MaxDiffBytes
}

// EffectiveMaxFileBytes returns rough_tasks.max_file_bytes or DefaultRoughMaxFileBytes.
func (r RoughTasksConfig) EffectiveMaxFileBytes() int {
	if r.MaxFileBytes <= 0 {
		return DefaultRoughMaxFileBytes
	}
	return r.MaxFileBytes
}

// EffectiveMaxRunFilesBytes returns rough_tasks.max_run_files_bytes or DefaultRoughMaxRunFilesBytes.
func (r RoughTasksConfig) EffectiveMaxRunFilesBytes() int {
	if r.MaxRunFilesBytes <= 0 {
		return DefaultRoughMaxRunFilesBytes
	}
	return r.MaxRunFilesBytes
}

// EffectiveMaxTrackedFiles returns rough_tasks.max_tracked_files or DefaultRoughMaxTrackedFiles.
func (r RoughTasksConfig) EffectiveMaxTrackedFiles() int {
	if r.MaxTrackedFiles <= 0 {
		return DefaultRoughMaxTrackedFiles
	}
	return r.MaxTrackedFiles
}

// EffectiveMaxRunsRetained returns rough_tasks.max_runs_retained (0 means unlimited).
func (r RoughTasksConfig) EffectiveMaxRunsRetained() int {
	if r.MaxRunsRetained < 0 {
		return 0
	}
	return r.MaxRunsRetained
}

// EffectiveRoughResultsDir returns the directory for per-run Rough Task results under stateDir.
func EffectiveRoughResultsDir(stateDir string) string {
	sd := strings.TrimSpace(stateDir)
	if sd == "" {
		return "rough-results"
	}
	return filepath.Join(sd, "rough-results")
}

func (r RoughTasksConfig) validate() error {
	if err := validatePositiveDuration("rough_tasks.sweep_interval", r.SweepInterval); err != nil {
		return err
	}
	if r.MaxOutputBytes < 0 {
		return fmt.Errorf("rough_tasks.max_output_bytes must be >= 0 (got %d)", r.MaxOutputBytes)
	}
	if r.MaxDiffBytes < 0 {
		return fmt.Errorf("rough_tasks.max_diff_bytes must be >= 0 (got %d)", r.MaxDiffBytes)
	}
	if r.MaxFileBytes < 0 {
		return fmt.Errorf("rough_tasks.max_file_bytes must be >= 0 (got %d)", r.MaxFileBytes)
	}
	if r.MaxRunFilesBytes < 0 {
		return fmt.Errorf("rough_tasks.max_run_files_bytes must be >= 0 (got %d)", r.MaxRunFilesBytes)
	}
	if r.MaxTrackedFiles < 0 {
		return fmt.Errorf("rough_tasks.max_tracked_files must be >= 0 (got %d)", r.MaxTrackedFiles)
	}
	if r.MaxRunsRetained < 0 {
		return fmt.Errorf("rough_tasks.max_runs_retained must be >= 0 (got %d)", r.MaxRunsRetained)
	}
	return nil
}
