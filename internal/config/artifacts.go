package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const (
	// ArtifactModeEnforce automatically compresses and deletes expired run artifacts.
	ArtifactModeEnforce = "enforce"
	// ArtifactModeReportOnly scans and records inventory without modifying files or last_cleanup_at.
	ArtifactModeReportOnly = "report-only"
	// ArtifactModeOff disables the periodic ArtifactJanitor in serve.
	ArtifactModeOff = "off"

	// DefaultArtifactCompressAfter is the default age before run artifact logs are gzipped (7 days).
	DefaultArtifactCompressAfter = 168 * time.Hour
	// DefaultArtifactKeepCompleted is the default retention for done/cancelled jobs (14 days).
	DefaultArtifactKeepCompleted = 336 * time.Hour
	// DefaultArtifactKeepFailed is the default retention for failed jobs / stopped chains (30 days).
	DefaultArtifactKeepFailed = 720 * time.Hour
	// DefaultArtifactSweepInterval is the default periodic sweep interval for ArtifactJanitor (6 hours).
	DefaultArtifactSweepInterval = 6 * time.Hour
)

// ArtifactsConfig is the `artifacts` section of fleet.yaml controlling run artifact retention.
type ArtifactsConfig struct {
	Mode          string `yaml:"mode"`
	CompressAfter string `yaml:"compress_after"`
	KeepCompleted string `yaml:"keep_completed"`
	KeepFailed    string `yaml:"keep_failed"`
	SweepInterval string `yaml:"sweep_interval"`
}

// EffectiveMode returns the configured artifacts.mode, defaulting to "enforce".
func (a ArtifactsConfig) EffectiveMode() string {
	v := strings.TrimSpace(a.Mode)
	if v == "" {
		return ArtifactModeEnforce
	}
	return v
}

// EffectiveCompressAfter returns the configured compression threshold (default 168h).
// Explicit "0" / "0s" returns 0, disabling the compression phase.
func (a ArtifactsConfig) EffectiveCompressAfter() time.Duration {
	return parseNonNegativeDurationOrDefault(a.CompressAfter, DefaultArtifactCompressAfter)
}

// EffectiveKeepCompleted returns the configured retention for completed/cancelled jobs (default 336h).
func (a ArtifactsConfig) EffectiveKeepCompleted() time.Duration {
	return parseDurationOrDefault(a.KeepCompleted, DefaultArtifactKeepCompleted)
}

// EffectiveKeepFailed returns the configured retention for failed jobs and stopped chains.
// When omitted, it defaults to max(720h, EffectiveKeepCompleted()).
func (a ArtifactsConfig) EffectiveKeepFailed() time.Duration {
	if strings.TrimSpace(a.KeepFailed) == "" {
		completed := a.EffectiveKeepCompleted()
		if completed > DefaultArtifactKeepFailed {
			return completed
		}
		return DefaultArtifactKeepFailed
	}
	return parseDurationOrDefault(a.KeepFailed, DefaultArtifactKeepFailed)
}

// EffectiveSweepInterval returns the configured periodic sweep interval (default 6h).
func (a ArtifactsConfig) EffectiveSweepInterval() time.Duration {
	return parseDurationOrDefault(a.SweepInterval, DefaultArtifactSweepInterval)
}

func (a ArtifactsConfig) validate() error {
	var errs []error
	switch a.EffectiveMode() {
	case ArtifactModeEnforce, ArtifactModeReportOnly, ArtifactModeOff:
	default:
		errs = append(errs, fmt.Errorf("artifacts.mode %q is not supported (allowed: %q, %q, %q)", a.Mode, ArtifactModeEnforce, ArtifactModeReportOnly, ArtifactModeOff))
	}
	if err := validateNonNegativeDuration("artifacts.compress_after", a.CompressAfter); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("artifacts.keep_completed", a.KeepCompleted); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("artifacts.keep_failed", a.KeepFailed); err != nil {
		errs = append(errs, err)
	}
	if err := validatePositiveDuration("artifacts.sweep_interval", a.SweepInterval); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// EffectiveArtifactStateDir resolves the shared directory holding artifact-retention.json
// and .artifact-retention.lock across serve, CLI artifacts prune, and doctor.
func EffectiveArtifactStateDir(cfg *Config, dbPath string) string {
	dbPath = strings.TrimSpace(dbPath)
	stateDir := ""
	if cfg != nil {
		stateDir = strings.TrimSpace(cfg.StateDir)
	}
	if dbPath != "" && (cfg == nil || stateDir == "" || filepath.Clean(dbPath) != filepath.Clean(cfg.DBPath())) {
		return filepath.Dir(dbPath)
	}
	if stateDir != "" {
		return stateDir
	}
	return ""
}
