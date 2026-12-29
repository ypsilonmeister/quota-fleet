package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// LauncherOptions configures a Launcher.
type LauncherOptions struct {
	Config       *config.Config
	Store        *store.Store
	Adapter      adapter.Adapter
	HostAccess   adapter.HostFileAccessProvider
	RoughResults *rough.ResultsStore
	UsageMu      *sync.Mutex
	NotifyCh     <-chan struct{}
	MaxClaimed   int
	Now          func() time.Time
	Logger       *log.Logger
}

// Launcher waits for wakeup notifications, claims the oldest queued jobs up to MaxClaimed,
// prepares their workdir, and launches them through Adapter. It never polls or patrols.
type Launcher struct {
	probeHost    func(string)
	config       *config.Config
	store        *store.Store
	adapter      adapter.Adapter
	hostAccess   adapter.HostFileAccessProvider
	roughResults *rough.ResultsStore
	usageMu      *sync.Mutex
	usageTimeout time.Duration
	notifyCh     <-chan struct{}
	maxClaimed   int
	now          func() time.Time
	logger       *log.Logger
	stateGitHub  *stateGitHub
	recheckDelay time.Duration
}

// NewLauncher constructs a Launcher.
func NewLauncher(opts LauncherOptions) *Launcher {
	maxClaimed := opts.MaxClaimed
	if maxClaimed <= 0 {
		maxClaimed = 1
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	return &Launcher{
		config:       opts.Config,
		store:        opts.Store,
		adapter:      opts.Adapter,
		hostAccess:   opts.HostAccess,
		roughResults: opts.RoughResults,
		usageMu:      opts.UsageMu,
		usageTimeout: DefaultUsagePluginTimeout,
		notifyCh:     opts.NotifyCh,
		maxClaimed:   maxClaimed,
		now:          nowFn,
		logger:       logger,
		stateGitHub:  newStateGitHub(opts.Config),
		recheckDelay: statecheck.PreconditionRecheckDelay,
	}
}

// Run blocks waiting on wakeup notifications until ctx is cancelled. A job waiting for
// its next precondition evaluation has no signal of its own, so one timer covers the
// earliest of them.
func (l *Launcher) Run(ctx context.Context) error {
	var timer *time.Timer
	var due <-chan time.Time
	schedule := func(after time.Time) {
		if timer != nil {
			timer.Stop()
		}
		due = nil
		next, err := l.store.NextPreconditionAttempt(ctx, after)
		if err != nil {
			if ctx.Err() == nil {
				l.logger.Printf("launcher read next precondition attempt: %v", err)
			}
			return
		}
		if retryNext, rerr := l.store.NextRetryAfter(ctx, after); rerr != nil {
			if ctx.Err() == nil {
				l.logger.Printf("launcher read next retry_after: %v", rerr)
			}
		} else if !retryNext.IsZero() && (next.IsZero() || retryNext.Before(next)) {
			next = retryNext
		}
		if !next.IsZero() {
			timer = time.NewTimer(max(next.Sub(l.now()), 0))
			due = timer.C
		}
	}
	// At startup every waiting job counts, including one already due.
	schedule(time.Unix(0, 0))
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-l.notifyCh:
			if !ok {
				return nil
			}
		case <-due:
		}
		started := l.now()
		l.DrainOnce(ctx)
		schedule(started)
	}
}

// DrainOnce claims and launches queued jobs until either MaxClaimed is reached,
// no queued jobs remain, or ctx is cancelled. Returns the number of jobs launched.
func (l *Launcher) DrainOnce(ctx context.Context) int {
	launched := 0
	// Jobs whose staging was blocked this pass; without prepare_retry there is no backoff, so
	// they are passed over here and retried on the next tick instead of shadowing younger jobs.
	skip := map[int64]struct{}{}
	for {
		if ctx.Err() != nil {
			return launched
		}
		// Claim atomically persists the claim token in Store BEFORE launching.
		job, ok, err := l.store.ClaimForLaunchSkipping(ctx, l.maxClaimed, skip)
		if err != nil {
			if ctx.Err() == nil {
				l.logger.Printf("launcher claim error: %v", err)
			}
			return launched
		}
		if !ok || job == nil {
			return launched
		}

		// A managed worktree is always prepared under the worker lock and retried (docs/28).
		managed := job.WorktreeAllocationID != ""
		retry := l.store.PrepareRetryEnabled() || managed
		job.SafePreparation = retry
		if managed {
			alloc, err := l.store.GetWorktree(ctx, job.WorktreeAllocationID)
			if err != nil {
				if ctx.Err() != nil {
					return launched
				}
				l.logger.Printf("launcher job #%d worktree lookup error: %v", job.ID, err)
				if _, retryErr := l.store.RetryPreparation(ctx, job, false); retryErr != nil {
					l.logger.Printf("launcher hold job #%d: %v", job.ID, retryErr)
				}
				continue
			}
			if l.config != nil {
				alloc.MinFreeMB = l.config.Worktrees.MinFreeMB
			}
			job.Allocation = alloc
		}
		if fresh, err := l.store.FreshOnlyStep(ctx, job); err != nil {
			if ctx.Err() == nil {
				l.logger.Printf("launcher job #%d step lookup error: %v", job.ID, err)
			}
			// Fail safe: a chain job whose step is unknown does not resume.
			job.FreshOnly = job.ChainRunID != ""
		} else if fresh {
			job.FreshOnly = true
			if job.SessionID != "" {
				l.logger.Printf("launcher job #%d: reviewer step starts a fresh session, ignoring stored session", job.ID)
			}
		}
		if job.RoughTaskID != "" {
			// Spec #7 (Issue #240): rough tasks pass --model on resume for same-provider model switches.
			job.ResumeWithModel = true
		}
		if err := l.adapter.PrepareWorkdir(ctx, job); err != nil {
			if ctx.Err() != nil {
				return launched
			}
			l.preparationFailed(ctx, job, err)
			continue
		}
		if job.RoughTaskID != "" {
			captureRoughBaseline(ctx, l.config, l.store, l.adapter, l.roughResults, job, l.logger)
		}
		// docs/28-change-guard.md: the base is fixed before any agent can run.
		if err := l.ensureChangeBase(ctx, job); err != nil {
			if ctx.Err() != nil {
				return launched
			}
			l.changeBaseFailed(ctx, job, err)
			continue
		}

		if managed {
			// Recorded before the launch intent: a worktree the agent ran in is present.
			if err := l.store.MarkWorktreePresent(ctx, job, job.Allocation.BaseSHA); err != nil {
				if ctx.Err() != nil {
					return launched
				}
				l.logger.Printf("launcher job #%d record worktree: %v", job.ID, err)
				if _, retryErr := l.store.RetryPreparation(ctx, job, false); retryErr != nil {
					l.logger.Printf("launcher hold job #%d: %v", job.ID, retryErr)
				}
				continue
			}
		}

		plan, err := l.adapter.PlanLaunch(ctx, job)
		if err != nil {
			if ctx.Err() != nil {
				return launched
			}
			// Nothing was recorded or staged yet, so the claim can fail without a launch intent.
			reason := fmt.Sprintf("launch failed: %v", err)
			if _, ferr := l.store.Fail(ctx, job.ID, job.ClaimedBy, reason); ferr != nil {
				l.logger.Printf("launcher fail job #%d after plan error: %v", job.ID, ferr)
			} else {
				l.logger.Printf("launcher failed job #%d: %s", job.ID, reason)
			}
			continue
		}
		if !l.measureUsageStart(ctx, job) {
			return launched
		}
		if plan.Fenced {
			stopped, serr := l.store.OperatorStoppedNonces(ctx, job.ID)
			if serr != nil && ctx.Err() == nil {
				l.logger.Printf("launcher job #%d operator-stopped lookup error: %v", job.ID, serr)
			}
			plan.OperatorStopped = stopped
		}
		if !l.checkPreconditions(ctx, job) {
			if ctx.Err() != nil {
				return launched
			}
			continue
		}
		if err := l.store.BeginLaunch(ctx, job, plan.AttemptInput()); err != nil {
			if errors.Is(err, store.ErrPreconditionRequired) {
				// The pass is older than its lifetime: wait and evaluate again.
				l.finishPreconditions(ctx, job, store.PreconditionOutcome{
					Result: statecheck.ResultUnavailable, Reason: statecheck.ReasonPassExpired})
				continue
			}
			if ctx.Err() == nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrTokenMismatch) {
				l.logger.Printf("launcher persist launch intent for job #%d: %v", job.ID, err)
			}
			continue
		}

		info, err := l.adapter.Launch(ctx, job, &plan)
		if err != nil {
			if ctx.Err() != nil {
				return launched
			}
			if (retry || errors.Is(err, adapter.ErrStagingBlocked)) && errors.Is(err, adapter.ErrPreparationUnconfirmed) {
				if _, retryErr := l.store.RetryLaunchStaging(ctx, job); retryErr != nil {
					l.logger.Printf("launcher hold job #%d after staging error: %v", job.ID, retryErr)
				}
				if l.probeHost != nil {
					l.probeHost(job.Host)
				}
				if !retry {
					skip[job.ID] = struct{}{}
				}
				continue
			}
			if errors.Is(err, adapter.ErrLaunchOutcomeUnknown) {
				if markErr := l.store.RecordHostStatus(ctx, job, 0, false, true); markErr != nil {
					l.logger.Printf("launcher record uncertain launch for job #%d: %v", job.ID, markErr)
				}
				if l.probeHost != nil {
					l.probeHost(job.Host)
				}
				if job.LaunchTracked || job.WorkspaceHoldID != "" {
					continue
				}
			}

			// N-A: only record skipped usage_end when usage_start was already persisted.
			if pool, _, ok := resolveEndUsagePool(l.config, job); ok {
				skipErr := "launch_failed"
				if errors.Is(err, adapter.ErrLaunchOutcomeUnknown) {
					skipErr = "launch_outcome_unknown"
				}
				l.recordSkippedUsageEnd(ctx, job, pool, skipErr)
			}

			reason := fmt.Sprintf("launch failed: %v", err)
			if _, ferr := l.store.Fail(ctx, job.ID, job.ClaimedBy, reason); ferr != nil {
				l.logger.Printf("launcher fail job #%d after launch error: %v", job.ID, ferr)
			} else {
				l.logger.Printf("launcher failed job #%d: %s", job.ID, reason)
			}
			continue
		}

		if info.PID > 0 {
			if pinned := strings.TrimSpace(info.Meta[adapter.LaunchMetaPinnedModel]); pinned != "" {
				if err := l.store.RecordLaunchedModel(ctx, job, pinned); err != nil && ctx.Err() == nil {
					l.logger.Printf("launcher record launched model for job #%d: %v", job.ID, err)
				} else if err == nil {
					job.LaunchedModel = pinned
				}
			}
			if err := l.store.AcknowledgeLaunch(ctx, job); err != nil && ctx.Err() == nil {
				l.logger.Printf("launcher record pid for job #%d: %v", job.ID, err)
			}
		}

		if job.RoughTaskID != "" {
			if err := l.store.MarkRoughRunStarted(ctx, job.RoughTaskID, job.RoughRunSeq, job.SessionID); err != nil && ctx.Err() == nil {
				l.logger.Printf("launcher mark rough run started for job #%d: %v", job.ID, err)
			}
		}

		launched++
		l.logger.Printf("launcher started job #%d (%q) pid=%d", job.ID, job.Title, info.PID)
		if note := info.Meta[adapter.LaunchMetaSandboxNote]; note != "" {
			l.logger.Printf("WARNING: launcher job #%d (agent=%s host=%s): %s", job.ID, job.Agent, job.Host, note)
		}
	}
}

// preparationFailed retries an unconfirmed preparation when prepare_retry allows it and
// fails the job otherwise.
func (l *Launcher) preparationFailed(ctx context.Context, job *store.Job, err error) {
	repair := errors.Is(err, adapter.ErrPreparationRepair)
	// A managed worktree is retried regardless of prepare_retry (docs/28).
	retry := l.store.PrepareRetryEnabled() || job.WorktreeAllocationID != ""
	if retry && (repair || errors.Is(err, adapter.ErrPreparationUnconfirmed)) {
		// Windows worktrees and owner fix-up require inspection after an
		// interrupted command. Linux worktrees use a worker-side lock.
		repair = repair || l.store.PreparationNeedsInspection(job)
		if _, retryErr := l.store.RetryPreparation(ctx, job, repair, adapter.PreparationReason(err)); retryErr != nil {
			l.logger.Printf("launcher hold job #%d: %v", job.ID, retryErr)
		}
		if l.probeHost != nil {
			l.probeHost(job.Host)
		}
		return
	}
	l.failUnlaunched(ctx, job, fmt.Sprintf("prepare workdir failed: %v", err))
}

func (l *Launcher) failUnlaunched(ctx context.Context, job *store.Job, reason string) {
	if _, err := l.store.Fail(ctx, job.ID, job.ClaimedBy, reason); err != nil {
		l.logger.Printf("launcher fail job #%d before launch: %v", job.ID, err)
	} else {
		l.logger.Printf("launcher failed job #%d: %s", job.ID, reason)
	}
}

func (l *Launcher) measureUsageStart(ctx context.Context, job *store.Job) bool {
	pool, pluginCmd, ok := resolveStartUsagePool(l.config, job)
	if !ok {
		return true
	}
	m, err := runUsagePlugin(ctx, l.hostAccess, l.usageMu, l.now, l.usageTimeout, job, pool, pluginCmd, usageBoundaryStart)
	if err != nil {
		return false
	}
	if err := l.store.RecordUsageStart(ctx, job, m); err != nil && ctx.Err() == nil {
		l.logger.Printf("launcher record usage_start for job #%d: %v", job.ID, err)
	}
	return true
}

func (l *Launcher) recordSkippedUsageEnd(ctx context.Context, job *store.Job, pool, skipErr string) {
	m := &store.UsageMeasurement{
		Pool:       pool,
		Status:     "skipped",
		MeasuredAt: l.now().UTC(),
		Error:      skipErr,
	}
	if err := l.store.RecordUsageEnd(ctx, job, m); err != nil && ctx.Err() == nil {
		l.logger.Printf("launcher record usage_end for job #%d: %v", job.ID, err)
	}
}
