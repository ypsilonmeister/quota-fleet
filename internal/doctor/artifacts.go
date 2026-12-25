package doctor

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/artifacts"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func checkArtifacts(cfg *config.Config, dbPath string, isLinux bool) Check {
	check := Check{
		ID:       "storage.artifacts",
		Category: "storage",
		Status:   StatusSkip,
	}
	if cfg == nil {
		check.ReasonCode = ReasonArtifactInventorySkipped
		check.Message = "configuration unavailable; run artifact inventory skipped"
		return check
	}

	stateDir := config.EffectiveArtifactStateDir(cfg, dbPath)
	state, stateErr := artifacts.ReadState(stateDir, cfg.InstanceID)
	if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
		check.Status = StatusWarn
		check.ReasonCode = ReasonArtifactStateUnreadable
		check.Message = "unable to safely read artifact retention state file"
		check.Hint = "Inspect or remove invalid artifact-retention.json in state_dir and re-run quota-fleet artifacts prune"
		return check
	}

	hasRemote := false
	for _, h := range cfg.Hosts {
		if strings.EqualFold(strings.TrimSpace(h.OS), "windows") {
			continue
		}
		if !artifacts.IsLocalHost(h) {
			hasRemote = true
			break
		}
	}

	var (
		liveLocal   artifacts.InventoryStats
		hasLiveLoc  bool
	)
	if isLinux {
		liveLocal, hasLiveLoc, _ = artifacts.ScanLocalInventory(cfg, nil)
	}

	var (
		chosen          artifacts.InventoryStats
		source          string
		remoteUnscanned bool
		localBytes      int64
		remoteBytes     int64
		hasCombined     bool
	)
	switch {
	case hasLiveLoc && !hasRemote:
		chosen = liveLocal
		source = "live_local"
	case hasLiveLoc && hasRemote && state != nil:
		chosen = liveLocal
		chosen.Add(state.Inventory.Remote)
		source = "combined"
		localBytes = liveLocal.TotalBytes
		remoteBytes = state.Inventory.Remote.TotalBytes
		hasCombined = true
	case !hasLiveLoc && state != nil:
		chosen = state.Inventory.Total
		source = "state"
	case hasLiveLoc && hasRemote && state == nil:
		chosen = liveLocal
		source = "live_local"
		remoteUnscanned = true
	default:
		check.Status = StatusSkip
		check.ReasonCode = ReasonArtifactInventoryUnavail
		check.Message = "no artifact retention state or scannable local workdir_root found"
		return check
	}

	lastCleanup := ""
	if state != nil && state.LastCleanupAt != nil && !state.LastCleanupAt.IsZero() {
		lastCleanup = state.LastCleanupAt.UTC().Format(time.RFC3339)
	}

	cleanupPhrase := "last cleanup: never"
	if lastCleanup != "" {
		cleanupPhrase = "last cleanup at " + lastCleanup
	}

	check.Status = StatusPass
	check.ReasonCode = ReasonOK
	check.Message = fmt.Sprintf(
		"run artifacts total %s (%d bytes, %d jobs); %s",
		formatBytesHuman(chosen.TotalBytes),
		chosen.TotalBytes,
		chosen.JobDirCount,
		cleanupPhrase,
	)

	detail := map[string]any{
		"total_bytes":           chosen.TotalBytes,
		"file_count":            chosen.FileCount,
		"job_dir_count":         chosen.JobDirCount,
		"compressed_file_count": chosen.CompressedFileCount,
		"mode":                  cfg.Artifacts.EffectiveMode(),
		"compress_after":        cfg.Artifacts.EffectiveCompressAfter().String(),
		"keep_completed":        cfg.Artifacts.EffectiveKeepCompleted().String(),
		"keep_failed":           cfg.Artifacts.EffectiveKeepFailed().String(),
		"source":                source,
	}
	if lastCleanup != "" {
		detail["last_cleanup_at"] = lastCleanup
	}
	if hasCombined {
		detail["local_bytes"] = localBytes
		detail["remote_bytes"] = remoteBytes
	}
	if remoteUnscanned {
		detail["remote_unscanned"] = true
	}
	check.Detail = detail
	return check
}

func formatBytesHuman(b int64) string {
	const (
		kib = 1024.0
		mib = 1024.0 * kib
		gib = 1024.0 * mib
	)
	fb := float64(b)
	switch {
	case fb >= gib:
		return fmt.Sprintf("%.1f GiB", fb/gib)
	case fb >= mib:
		return fmt.Sprintf("%.1f MiB", fb/mib)
	case fb >= kib:
		return fmt.Sprintf("%.1f KiB", fb/kib)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
