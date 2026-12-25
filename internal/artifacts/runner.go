package artifacts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// SweepOptions configures a single retention sweep.
type SweepOptions struct {
	Config    *config.Config
	DB        *sql.DB
	Store     *store.Store
	Transport adapter.Transport
	StateDir  string
	Mode      string // enforce | report-only
	DryRun    bool
	Now       func() time.Time
	Logger    *log.Logger
}

// JobOutcome records the decision and outcome for a single evaluated job.
type JobOutcome struct {
	JobID          int64  `json:"job_id"`
	Host           string `json:"host"`
	Action         string `json:"action"`
	Outcome        string `json:"outcome"`
	Reason         string `json:"reason,omitempty"`
	Compressed     int    `json:"compressed_files,omitempty"`
	ReclaimedBytes int64  `json:"reclaimed_bytes,omitempty"`
}

// SweepReport summarizes a completed retention sweep.
type SweepReport struct {
	Mode      string             `json:"mode"`
	DryRun    bool               `json:"dry_run"`
	RanAt     time.Time          `json:"ran_at"`
	Result    RunResult          `json:"result"`
	Inventory InventoryBreakdown `json:"inventory"`
	Jobs      []JobOutcome       `json:"jobs,omitempty"`
}

var processSweepMu sync.Mutex

// RunSweep executes one retention sweep (enforce or report-only, optionally dry-run).
// It is read-only against SQLite and shares .artifact-retention.lock across serve and CLI.
func RunSweep(ctx context.Context, opts SweepOptions) (SweepReport, error) {
	if opts.Config == nil {
		return SweepReport{}, errors.New("artifacts: config must not be nil")
	}
	if opts.DB == nil && opts.Store == nil {
		return SweepReport{}, errors.New("artifacts: store or db must be provided")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	mode := strings.TrimSpace(opts.Mode)
	if mode == "" {
		mode = opts.Config.Artifacts.EffectiveMode()
	}
	enforce := mode == config.ArtifactModeEnforce && !opts.DryRun

	report := SweepReport{
		Mode:   mode,
		DryRun: opts.DryRun,
		RanAt:  now,
	}

	if !opts.DryRun {
		if !processSweepMu.TryLock() {
			return report, ErrLockBusy
		}
		defer processSweepMu.Unlock()

		unlock, err := AcquireRetentionLock(opts.StateDir)
		if err != nil {
			return report, err
		}
		defer unlock()
	}

	listJobs := func() ([]store.ArtifactRetentionJob, error) {
		if opts.Store != nil {
			return opts.Store.ListArtifactRetentionJobs(ctx)
		}
		return store.QueryArtifactRetentionJobs(ctx, opts.DB)
	}
	getJob := func(jobID int64) (*store.ArtifactRetentionJob, error) {
		if opts.Store != nil {
			return opts.Store.GetArtifactRetentionJob(ctx, jobID)
		}
		return store.QueryArtifactRetentionJob(ctx, opts.DB, jobID)
	}

	jobs, err := listJobs()
	if err != nil {
		return report, err
	}

	// Collect extra workdirs per host so inventory scan includes explicit workdirs outside workdir_root.
	localExtraWorkdirs := make(map[string]struct{})
	remoteExtraWorkdirs := make(map[string]map[string]struct{})
	addExtraWorkdir := func(hostName, wd string) {
		wd = strings.TrimSpace(wd)
		if wd == "" {
			return
		}
		hostCfg, ok := opts.Config.Hosts[hostName]
		if !ok || strings.EqualFold(strings.TrimSpace(hostCfg.OS), "windows") {
			return
		}
		if IsLocalHost(hostCfg) {
			localExtraWorkdirs[wd] = struct{}{}
			return
		}
		m := remoteExtraWorkdirs[hostName]
		if m == nil {
			m = make(map[string]struct{})
			remoteExtraWorkdirs[hostName] = m
		}
		m[wd] = struct{}{}
	}

	for _, j := range jobs {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if strings.TrimSpace(j.Workdir) != "" {
			addExtraWorkdir(j.Host, j.Workdir)
		}
		if targets, _ := ResolveJobTargets(opts.Config, j); len(targets) > 0 {
			for _, t := range targets {
				addExtraWorkdir(t.HostName, t.BaseDir)
			}
		}

		report.Result.EvaluatedJobs++
		action, _, reason := DecideAction(j, opts.Config.Artifacts, now)
		if j.Protected {
			report.Result.ProtectedJobs++
			report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "protected", Reason: reason})
			continue
		}
		if action == ActionKeep {
			report.Result.KeptJobs++
			report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "kept", Reason: reason})
			continue
		}

		targets, skipReason := ResolveJobTargets(opts.Config, j)
		if skipReason != "" {
			report.Result.SkippedJobs++
			report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "skipped", Reason: skipReason})
			continue
		}

		jobCompressed := 0
		jobDeleted := false
		jobReclaimed := int64(0)
		jobSkipped := false
		jobSkipReason := ""
		jobErr := false

		for _, t := range targets {
			recheck := func(rctx context.Context) (Action, bool, string, error) {
				fresh, err := getJob(j.ID)
				if errors.Is(err, store.ErrNotFound) {
					return ActionKeep, false, "job_missing", nil
				}
				if err != nil {
					return ActionKeep, false, "", err
				}
				act, _, r := DecideAction(*fresh, opts.Config.Artifacts, nowFn().UTC())
				if fresh.Protected {
					return act, false, r, nil
				}
				return act, true, r, nil
			}

			var out targetOutcome
			if t.Local {
				out = applyLocalJobTarget(ctx, t, j.ID, action, enforce, j.Nonces, j.OperatorStopped, recheck)
			} else {
				// Re-query DB right before remote operation to close TOCTOU window.
				freshAction, ok, r, rerr := recheck(ctx)
				if rerr != nil {
					out = targetOutcome{Err: rerr}
				} else if !ok || freshAction != action {
					if r == "" {
						r = "db_state_changed"
					}
					out = targetOutcome{Skipped: true, SkipReason: r}
				} else {
					out = applyRemoteJobTarget(ctx, opts.Transport, t, j.ID, action, enforce, j.Nonces, j.OperatorStopped)
				}
			}

			if out.Err != nil {
				jobErr = true
				report.Result.Errors++
				if opts.Logger != nil {
					opts.Logger.Printf("artifacts %s job %d on %s: %v", action, j.ID, j.Host, out.Err)
				}
				continue
			}
			if out.Skipped {
				jobSkipped = true
				jobSkipReason = out.SkipReason
				continue
			}
			jobCompressed += out.CompressedFiles
			if out.Deleted {
				jobDeleted = true
			}
			jobReclaimed += out.ReclaimedBytes
		}

		switch {
		case jobErr:
			report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "error"})
		case jobSkipped && jobCompressed == 0 && !jobDeleted:
			report.Result.SkippedJobs++
			report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "skipped", Reason: jobSkipReason})
		case action == ActionCompress:
			if jobCompressed > 0 {
				report.Result.CompressedJobs++
				report.Result.CompressedFiles += jobCompressed
				report.Result.ReclaimedBytes += jobReclaimed
				report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "compressed", Compressed: jobCompressed, ReclaimedBytes: jobReclaimed})
			} else {
				report.Result.KeptJobs++
				report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "noop", Reason: "already_compressed"})
			}
		case action == ActionDelete:
			if jobDeleted {
				report.Result.DeletedJobs++
				report.Result.ReclaimedBytes += jobReclaimed
				report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "deleted", ReclaimedBytes: jobReclaimed})
			} else {
				report.Result.KeptJobs++
				report.Jobs = append(report.Jobs, JobOutcome{JobID: j.ID, Host: j.Host, Action: string(action), Outcome: "noop", Reason: "already_deleted"})
			}
		}
	}

	// Inventory scan (local + remote).
	localExtras := sortedKeys(localExtraWorkdirs)
	localInv, _, err := ScanLocalInventory(opts.Config, localExtras)
	if err != nil && opts.Logger != nil {
		opts.Logger.Printf("artifacts local inventory: %v", err)
	}
	report.Inventory.Local = localInv

	hostNames := make([]string, 0, len(opts.Config.Hosts))
	for name := range opts.Config.Hosts {
		hostNames = append(hostNames, name)
	}
	sort.Strings(hostNames)
	for _, name := range hostNames {
		host := opts.Config.Hosts[name]
		if strings.EqualFold(strings.TrimSpace(host.OS), "windows") || IsLocalHost(host) {
			continue
		}
		if opts.Transport == nil {
			report.Inventory.Remote.HostsSkipped++
			continue
		}
		remExtras := sortedKeys(remoteExtraWorkdirs[name])
		s, err := scanRemoteInventory(ctx, opts.Transport, host, remExtras)
		if err != nil {
			report.Inventory.Remote.HostsSkipped++
			if opts.Logger != nil {
				opts.Logger.Printf("artifacts remote inventory on %s: %v", name, err)
			}
			continue
		}
		report.Inventory.Remote.Add(s)
	}
	report.Inventory.Total = InventoryStats{}
	report.Inventory.Total.Add(report.Inventory.Local)
	report.Inventory.Total.Add(report.Inventory.Remote)

	// Persist state unless dry-run or state_dir is empty.
	if !opts.DryRun && strings.TrimSpace(opts.StateDir) != "" {
		var prevCleanup *time.Time
		if prev, err := ReadState(opts.StateDir, opts.Config.InstanceID); err == nil && prev != nil {
			prevCleanup = prev.LastCleanupAt
		} else if err != nil && !errors.Is(err, os.ErrNotExist) && opts.Logger != nil {
			opts.Logger.Printf("artifacts previous state unreadable, overwriting: %v", err)
		}
		scanAt := now
		st := &State{
			SchemaVersion: StateSchemaVersion,
			InstanceID:    strings.TrimSpace(opts.Config.InstanceID),
			LastCleanupAt: prevCleanup,
			LastScanAt:    &scanAt,
			Mode:          mode,
			Policy: PolicySnapshot{
				CompressAfter: opts.Config.Artifacts.EffectiveCompressAfter().String(),
				KeepCompleted: opts.Config.Artifacts.EffectiveKeepCompleted().String(),
				KeepFailed:    opts.Config.Artifacts.EffectiveKeepFailed().String(),
			},
			Inventory:  report.Inventory,
			LastResult: report.Result,
		}
		if enforce {
			cleanupAt := now
			st.LastCleanupAt = &cleanupAt
		}
		if err := WriteState(opts.StateDir, st); err != nil {
			return report, fmt.Errorf("persist artifact retention state: %w", err)
		}
	}

	return report, nil
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
