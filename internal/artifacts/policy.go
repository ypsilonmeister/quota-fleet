package artifacts

import (
	"errors"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Action is the retention decision for a single job's run artifacts.
type Action string

const (
	ActionKeep     Action = "keep"
	ActionCompress Action = "compress"
	ActionDelete   Action = "delete"
)

// JobTarget describes one resolved worker base directory whose .fleet/runs/<job_id>/
// may be compressed or deleted.
type JobTarget struct {
	HostName             string
	Host                 config.HostConfig
	BaseDir              string
	Local                bool
	RequiresWorktreeLock bool
}

// IsCompressibleFile reports whether name is in the allowlist of run artifact files
// that may be gzip-compressed during the compression phase.
func IsCompressibleFile(name string) bool {
	switch name {
	case "agent.log", "agent.err.log", "agent.resume-rejected.log", "prompt.txt":
		return true
	}
	return strings.HasPrefix(name, "agent.retry-") &&
		strings.HasSuffix(name, ".log") &&
		len(name) > len("agent.retry-.log")
}

// IsCompressedArtifactFile reports whether name is a gzipped file produced from the allowlist.
func IsCompressedArtifactFile(name string) bool {
	if !strings.HasSuffix(name, ".gz") {
		return false
	}
	return IsCompressibleFile(strings.TrimSuffix(name, ".gz"))
}

// DecideAction evaluates the retention policy for a single job at now.
// It returns the action, anchor timestamp, and a short reason string.
func DecideAction(j store.ArtifactRetentionJob, cfg config.ArtifactsConfig, now time.Time) (Action, time.Time, string) {
	if j.Protected {
		reason := "protected"
		if len(j.ProtectionReasons) > 0 {
			reason = j.ProtectionReasons[0]
		}
		return ActionKeep, time.Time{}, reason
	}

	jobTerminalAt := j.UpdatedAt
	if j.Status == string(store.StatusDone) && j.CompletedAt != nil && !j.CompletedAt.IsZero() {
		jobTerminalAt = *j.CompletedAt
	}
	anchorAt := jobTerminalAt
	if j.ChainMaxUpdatedAt != nil && j.ChainMaxUpdatedAt.After(anchorAt) {
		anchorAt = *j.ChainMaxUpdatedAt
	}

	age := now.Sub(anchorAt)
	if age < 0 {
		return ActionKeep, anchorAt, "future_timestamp"
	}

	isFailed := j.Status == string(store.StatusFailed) || j.ChainFailed
	keep := cfg.EffectiveKeepCompleted()
	if isFailed {
		keep = cfg.EffectiveKeepFailed()
	}
	if age >= keep {
		return ActionDelete, anchorAt, "expired"
	}

	compressAfter := cfg.EffectiveCompressAfter()
	if compressAfter > 0 && age >= compressAfter {
		return ActionCompress, anchorAt, "compress_due"
	}
	return ActionKeep, anchorAt, "within_retention"
}

// IsLocalHost reports whether h routes to the local machine (no SSH target).
func IsLocalHost(h config.HostConfig) bool {
	mode := strings.ToLower(strings.TrimSpace(h.Transport))
	switch mode {
	case "local":
		return true
	case "ssh":
		return false
	case "":
		return strings.TrimSpace(h.SSH) == ""
	default:
		return false
	}
}

// ResolveJobTargets resolves candidate base directories for j using exclusive, fail-closed
// priority rules (managed archive -> launch bindings -> current ResolveWorkdir).
// It returns (nil, skipReason) when the job must be skipped.
func ResolveJobTargets(cfg *config.Config, j store.ArtifactRetentionJob) ([]JobTarget, string) {
	if cfg == nil {
		return nil, "host_not_configured"
	}
	hostCfg, ok := cfg.Hosts[j.Host]
	if !ok {
		return nil, "host_not_configured"
	}
	if strings.EqualFold(strings.TrimSpace(hostCfg.OS), "windows") {
		return nil, "unsupported_os"
	}
	local := IsLocalHost(hostCfg)

	var baseDirs []string
	var requiresLock bool

	switch {
	case j.WorktreeAllocationID != "" && j.WorktreeState == store.WorktreeRemoved && strings.TrimSpace(j.WorktreeArchivePath) != "":
		// Rule 1: removed managed worktree archive. Never fall back on endpoint mismatch.
		if j.WorktreeEndpointJSON != config.EndpointSnapshot(hostCfg) {
			return nil, "endpoint_changed"
		}
		baseDirs = []string{strings.TrimSpace(j.WorktreeArchivePath)}
		requiresLock = true

	case len(j.Bindings) > 0:
		// Rule 2: launch attempt bindings exist. Every binding must match; never fall back to Rule 3.
		seen := make(map[string]struct{}, len(j.Bindings))
		for _, b := range j.Bindings {
			wd, err := adapter.VerifyLaunchBinding(hostCfg, b.BindingJSON, b.EndpointFP)
			if err != nil {
				if errors.Is(err, adapter.ErrBindingInvalid) {
					return nil, "binding_invalid"
				}
				return nil, "endpoint_changed"
			}
			wd = strings.TrimSpace(wd)
			if _, dup := seen[wd]; dup {
				continue
			}
			seen[wd] = struct{}{}
			baseDirs = append(baseDirs, wd)
		}
		requiresLock = j.WorktreeAllocationID != ""

	default:
		// Rule 3: legacy job without launch attempt bindings.
		wd, err := config.ResolveWorkdir(hostCfg, j.Workdir, j.ID)
		if err != nil {
			return nil, "invalid_workdir"
		}
		baseDirs = []string{wd}
		requiresLock = j.WorktreeAllocationID != ""
	}

	targets := make([]JobTarget, 0, len(baseDirs))
	jobIDStr := strconv.FormatInt(j.ID, 10)
	for _, base := range baseDirs {
		if base == "" {
			return nil, "invalid_workdir"
		}
		runDir := path.Join(base, ".fleet", "runs", jobIDStr)
		if config.PathDenied(base, hostCfg.DenyPaths) || config.PathDenied(runDir, hostCfg.DenyPaths) {
			return nil, "deny_paths"
		}
		if local {
			expandedBase := adapter.ExpandLocalTilde(base)
			expandedRunDir := filepath.Join(expandedBase, ".fleet", "runs", jobIDStr)
			if config.PathDenied(expandedBase, hostCfg.DenyPaths) || config.PathDenied(expandedRunDir, hostCfg.DenyPaths) {
				return nil, "deny_paths"
			}
		}
		needLock := requiresLock || isManagedWorktreeBase(hostCfg, base, local)
		targets = append(targets, JobTarget{
			HostName:             j.Host,
			Host:                 hostCfg,
			BaseDir:              base,
			Local:                local,
			RequiresWorktreeLock: needLock,
		})
	}
	return targets, ""
}

func isManagedWorktreeBase(host config.HostConfig, baseDir string, local bool) bool {
	root := strings.TrimSpace(host.WorkdirRoot)
	if root == "" {
		return false
	}
	cleanBase := config.NormalizeRemotePath(baseDir)
	cleanRoot := config.NormalizeRemotePath(root)
	if local {
		cleanBase = filepath.ToSlash(filepath.Clean(adapter.ExpandLocalTilde(baseDir)))
		cleanRoot = filepath.ToSlash(filepath.Clean(adapter.ExpandLocalTilde(root)))
	}
	for _, sub := range []string{config.ManagedWorktreeDir, config.ManagedArchiveDir} {
		prefix := strings.TrimSuffix(cleanRoot, "/") + "/" + sub + "/"
		if strings.HasPrefix(cleanBase, prefix) {
			return true
		}
	}
	return false
}
