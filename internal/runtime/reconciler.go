package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// ReconcilerOptions configures a Reconciler.
type ReconcilerOptions struct {
	Store             *store.Store
	Adapter           adapter.Adapter
	Shepherd          *Shepherd
	Evaluator         evaluator.Evaluator
	LauncherNotify    chan<- struct{}
	MaxEvalRetries    int
	Notifier          Notifier
	Interval          time.Duration
	StaleClaimedAfter time.Duration
	AttemptsCap       int
	Now               func() time.Time
	Logger            *log.Logger
	// ChainDriverStaleAfter reports a Chain Driver whose last sweep is older than this
	// (3 × chains.sweep_interval, docs/22 §6). Zero disables the check.
	ChainDriverStaleAfter time.Duration
}

// Reconciler periodically checks for:
//
//	(a) undelivered done/failed jobs and delivers them via Notifier,
//	(b) claimed jobs older than StaleClaimedAfter:
//	    - if Adapter.Status is Exited, recovers completion without re-running the agent
//	      (collecting evidence, running acceptance evaluation, committing done/failed),
//	    - if Adapter.Status is Missing, resets them to queued (or cancels if chain ended),
//	(c) waiting jobs whose parent is already in a terminal state (reporting once per dedup key).
type Reconciler struct {
	probeHost         func(string)
	hostHeartbeat     time.Time
	store             *store.Store
	adapter           adapter.Adapter
	shepherd          *Shepherd
	notifier          Notifier
	interval          time.Duration
	staleClaimedAfter time.Duration
	attemptsCap       int
	now               func() time.Time
	logger            *log.Logger
	chainStaleAfter   time.Duration
}

// NewReconciler constructs a Reconciler.
func NewReconciler(opts ReconcilerOptions) *Reconciler {
	interval := opts.Interval
	if interval <= 0 {
		interval = config.DefaultReconcileInterval
	}
	staleAfter := opts.StaleClaimedAfter
	if staleAfter <= 0 {
		staleAfter = config.DefaultStaleClaimedAfter
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.Default()
	}
	shepherd := opts.Shepherd
	if shepherd == nil && opts.Evaluator != nil {
		shepherd = NewShepherd(ShepherdOptions{
			Store:          opts.Store,
			Adapter:        opts.Adapter,
			Evaluator:      opts.Evaluator,
			Notifier:       opts.Notifier,
			LauncherNotify: opts.LauncherNotify,
			MaxEvalRetries: opts.MaxEvalRetries,
			Logger:         logger,
		})
	}
	return &Reconciler{
		store:             opts.Store,
		adapter:           opts.Adapter,
		shepherd:          shepherd,
		notifier:          opts.Notifier,
		interval:          interval,
		staleClaimedAfter: staleAfter,
		attemptsCap:       opts.AttemptsCap,
		now:               nowFn,
		logger:            logger,
		chainStaleAfter:   opts.ChainDriverStaleAfter,
	}
}

// Run periodically executes ReconcileOnce until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil {
				r.logger.Printf("reconciler error: %v", err)
			}
		}
	}
}

// ReconcileOnce performs one reconciliation pass. When all active Store counts
// (claimed, queued, waiting, undelivered done/failed) are zero, detailed checks are skipped.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	r.checkChainDriver(ctx)
	r.checkHostHeartbeat(ctx)

	// Before the idle exit: the last job may be the one that went stale.
	r.reportPreconditions(ctx)

	counts, hasUndel, err := checkActiveWork(ctx, r.store)
	if err != nil {
		return err
	}
	if !hasAnyActive(counts, hasUndel) {
		return nil
	}

	if hasUndel {
		if err := r.reconcileUndelivered(ctx); err != nil {
			return err
		}
	}
	if counts[store.StatusClaimed] > 0 {
		if err := r.reconcileStaleClaimed(ctx); err != nil {
			return err
		}
	}
	if counts[store.StatusWaiting] > 0 {
		if err := r.reconcileOrphanWaiting(ctx); err != nil {
			return err
		}
	}
	if counts[store.StatusQueued] > 0 {
		if err := r.reconcileStalledRequeue(ctx); err != nil {
			return err
		}
	}
	return nil
}

// reconcileStalledRequeue reports (once per requeue) a rate-limit requeued job that is still
// queued stall_after after its last requeue (Issue #56 decision 2: report only, no failure).
func (r *Reconciler) reconcileStalledRequeue(ctx context.Context) error {
	now := r.now().UTC()
	jobs, err := r.store.ListStalledRateLimitRequeued(ctx, now)
	if err != nil {
		return fmt.Errorf("list stalled rate-limit requeues: %w", err)
	}
	for _, job := range jobs {
		r.reportOnce(ctx, Report{
			DedupKey:  fmt.Sprintf("job-rate-limit-requeue-stalled:%d:%d", job.ID, job.RateLimitRetries),
			Kind:      "job_rate_limit_requeue_stalled",
			JobID:     job.ID,
			ParentID:  job.ParentID,
			Message:   fmt.Sprintf("job #%d (%q) has been waiting since %s after rate-limit requeue %d: %s", job.ID, job.Title, job.UpdatedAt.Format(time.RFC3339), job.RateLimitRetries, job.LastError),
			Timestamp: now,
		})
	}
	return nil
}

func (r *Reconciler) reconcileUndelivered(ctx context.Context) error {
	jobs, err := r.store.ListUndelivered(ctx, store.MaxListLimit)
	if err != nil {
		return fmt.Errorf("list undelivered: %w", err)
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := deliverAndMark(ctx, r.store, r.notifier, job); err != nil && ctx.Err() == nil {
			r.logger.Printf("reconciler deliver job #%d error: %v", job.ID, err)
		}
	}
	return nil
}

func (r *Reconciler) reconcileStaleClaimed(ctx context.Context) error {
	claimedJobs, err := listAllByStatus(ctx, r.store, store.StatusClaimed)
	if err != nil {
		return fmt.Errorf("list claimed jobs: %w", err)
	}
	now := r.now().UTC()

	for _, job := range claimedJobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if job.ClaimedAt == nil {
			continue
		}
		r.checkEndpointChanged(ctx, job, now)
		// Before the stale threshold: an abandoned evaluation is known not to have launched.
		if since, ok, err := r.store.CheckingSince(ctx, job); err != nil {
			r.logger.Printf("reconciler precondition phase of job #%d: %v", job.ID, err)
			continue
		} else if ok {
			if now.Sub(since) >= statecheck.PreconditionAbandonAfter {
				if _, err := r.store.AbandonPreconditions(ctx, job); err != nil &&
					!errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrTokenMismatch) {
					r.logger.Printf("reconciler abandon preconditions of job #%d: %v", job.ID, err)
				}
			}
			continue
		}
		if now.Sub(*job.ClaimedAt) < r.staleClaimedAfter {
			continue
		}

		prepareRetry := r.store.PrepareRetryEnabled() || job.WorktreeAllocationID != ""
		state, epoch, phase, err := inspectHostJob(ctx, r.store, r.adapter, job, !prepareRetry)
		if phase == "preparing" && prepareRetry {
			repair := r.store.PreparationNeedsInspection(job)
			if _, err := r.store.RetryPreparation(ctx, job, repair); err != nil &&
				!errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrTokenMismatch) {
				r.logger.Printf("reconciler hold interrupted preparation for job #%d: %v", job.ID, err)
			}
			continue
		}
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				noteHostStatusError(ctx, r.store, job, r.probeHost, r.logger)
				r.logger.Printf("reconciler status check error for job #%d: %v", job.ID, err)
				r.reportUnreachableIntent(ctx, job, phase, err, now)
			}
			continue
		}
		if state.State == adapter.StateExited {
			if r.shepherd == nil {
				r.logger.Printf("reconciler observed exited claimed job #%d (%s) but no evaluator/shepherd is configured; skipping recovery", job.ID, state.Detail)
				continue
			}
			terminalJob := r.shepherd.finishExitedJobFrom(ctx, job, state, "reconciler")
			if terminalJob == nil {
				continue
			}
			if terminalJob.Status == store.StatusQueued {
				// Rate-limit requeue (Issue #56): not a terminal recovery.
				r.logger.Printf("reconciler requeued exited claimed job #%d after rate limit (%s)", job.ID, state.Detail)
				r.reportOnce(ctx, Report{
					DedupKey:  fmt.Sprintf("stale-claimed-requeued:%d:%s", job.ID, job.ClaimedBy),
					Kind:      "stale_claimed_requeued",
					JobID:     job.ID,
					Message:   fmt.Sprintf("job #%d (%q) remained claimed after exit (%s); requeued after rate limit (retry %d)", job.ID, job.Title, state.Detail, terminalJob.RateLimitRetries),
					Timestamp: now,
				})
				continue
			}
			r.logger.Printf("reconciler recovered exited claimed job #%d -> %s (exit_code=%d, exit_code_unknown=%v, detail=%s)",
				job.ID, terminalJob.Status, state.ExitCode, state.ExitCodeUnknown, state.Detail)
			dedupKey := fmt.Sprintf("stale-claimed-recovered:%d:%s", job.ID, job.ClaimedBy)
			r.reportOnce(ctx, Report{
				DedupKey:  dedupKey,
				Kind:      "stale_claimed_recovered",
				JobID:     job.ID,
				Message:   fmt.Sprintf("job #%d (%q) remained claimed after exit (%s); recovered without relaunch to %s", job.ID, job.Title, state.Detail, terminalJob.Status),
				Timestamp: now,
			})
			continue
		}
		if state.State == adapter.StateRunning {
			if epoch != 0 {
				recordHostStatus(ctx, r.store, job, epoch, true, false, r.logger)
			}
			continue
		}
		if state.State != adapter.StateMissing {
			continue
		}

		if r.reconcileFencedMissing(ctx, job, state, phase, now) {
			continue
		}

		pidStopped := strings.HasPrefix(state.Detail, "pid_dead:") || strings.HasPrefix(state.Detail, "pid_dead_no_logs:")
		if job.LaunchTracked && phase == "intent" && !pidStopped {
			recordHostStatus(ctx, r.store, job, 0, false, true, r.logger)
			continue
		}

		if r.attemptsCap > 0 && job.Attempts >= r.attemptsCap {
			dedupKey := fmt.Sprintf("stale-claimed-attempts-cap:%d:%d", job.ID, job.Attempts)
			r.reportOnce(ctx, Report{
				DedupKey:  dedupKey,
				Kind:      "stale_claimed_attempts_cap",
				JobID:     job.ID,
				Message:   fmt.Sprintf("job #%d (%q) missing on worker and reached attempts_cap (%d/%d); skipping auto-reset", job.ID, job.Title, job.Attempts, r.attemptsCap),
				Timestamp: now,
			})
			continue
		}

		reset, err := r.store.ResetMissing(ctx, job, phase, pidStopped)
		if err != nil {
			if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrTokenMismatch) || errors.Is(err, store.ErrLaunchUnconfirmed) {
				continue
			}
			r.logger.Printf("reconciler reset job #%d error: %v", job.ID, err)
			continue
		}
		if reset != nil && reset.Status == store.StatusCancelled {
			// A step of a chain run that is no longer running: Reset cancelled it instead.
			r.logger.Printf("reconciler cancelled missing claimed job #%d: %s", job.ID, reset.LastError)
			r.reportOnce(ctx, Report{
				DedupKey:  fmt.Sprintf("stale-claimed-chain-cancelled:%d", job.ID),
				Kind:      "stale_claimed_cancelled",
				JobID:     job.ID,
				Message:   fmt.Sprintf("job #%d (%q) missing on worker after %s; %s", job.ID, job.Title, r.staleClaimedAfter, reset.LastError),
				Timestamp: now,
			})
			continue
		}
		r.logger.Printf("reconciler reset missing claimed job #%d back to queued (attempts=%d)", job.ID, job.Attempts)
		dedupKey := fmt.Sprintf("stale-claimed-reset:%d:%d", job.ID, job.Attempts)
		r.reportOnce(ctx, Report{
			DedupKey:  dedupKey,
			Kind:      "stale_claimed_reset",
			JobID:     job.ID,
			Message:   fmt.Sprintf("job #%d (%q) missing on worker after %s; reset to queued (attempts=%d)", job.ID, job.Title, r.staleClaimedAfter, job.Attempts),
			Timestamp: now,
		})
	}
	return nil
}

func (r *Reconciler) reconcileOrphanWaiting(ctx context.Context) error {
	waitingJobs, err := listAllByStatus(ctx, r.store, store.StatusWaiting)
	if err != nil {
		return fmt.Errorf("list waiting jobs: %w", err)
	}
	now := r.now().UTC()

	for _, job := range waitingJobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if job.ParentID == nil {
			continue
		}
		parent, err := r.store.GetJob(ctx, *job.ParentID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				dedupKey := fmt.Sprintf("orphan-waiting:%d:parent-%d-missing", job.ID, *job.ParentID)
				r.reportOnce(ctx, Report{
					DedupKey:  dedupKey,
					Kind:      "orphan_waiting",
					JobID:     job.ID,
					ParentID:  job.ParentID,
					Message:   fmt.Sprintf("waiting job #%d (%q) references missing parent #%d", job.ID, job.Title, *job.ParentID),
					Timestamp: now,
				})
				continue
			}
			r.logger.Printf("reconciler get parent #%d for waiting job #%d error: %v", *job.ParentID, job.ID, err)
			continue
		}

		if parent.Status == store.StatusDone || parent.Status == store.StatusFailed || parent.Status == store.StatusCancelled {
			dedupKey := fmt.Sprintf("orphan-waiting:%d:parent-%d-%s", job.ID, parent.ID, parent.Status)
			r.reportOnce(ctx, Report{
				DedupKey:  dedupKey,
				Kind:      "orphan_waiting",
				JobID:     job.ID,
				ParentID:  job.ParentID,
				Message:   fmt.Sprintf("waiting job #%d (%q) has terminal parent #%d in status %s", job.ID, job.Title, parent.ID, parent.Status),
				Timestamp: now,
			})
		}
	}
	return nil
}

func (r *Reconciler) reportOnce(ctx context.Context, rep Report) {
	isNew, err := r.store.RecordReconcilerDedup(ctx, rep.DedupKey)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.Printf("reconciler dedup record error for %q: %v", rep.DedupKey, err)
		}
		return
	}
	if !isNew {
		return
	}
	if r.notifier != nil {
		if err := r.notifier.Report(ctx, rep); err != nil && ctx.Err() == nil {
			r.logger.Printf("reconciler report error for %q: %v", rep.DedupKey, err)
		}
	}
}

// checkChainDriver reports, once per last-sweep value, a Chain Driver whose last sweep is
// older than chainStaleAfter while chain runs are running (docs/22 §6).
func (r *Reconciler) checkChainDriver(ctx context.Context) {
	if r.chainStaleAfter <= 0 {
		return
	}
	counts, err := r.store.CountChainRunsByStatus(ctx)
	if err != nil || counts[store.ChainRunRunning] == 0 {
		return
	}
	now := r.now().UTC()
	last := "never"
	raw, err := r.store.GetMeta(ctx, store.MetaKeyChainDriverLastSweep)
	if err == nil {
		t, perr := time.Parse(time.RFC3339Nano, raw)
		if perr == nil && now.Sub(t) <= r.chainStaleAfter {
			return
		}
		last = raw
	} else if !errors.Is(err, store.ErrNotFound) {
		return
	}
	r.reportOnce(ctx, Report{
		DedupKey:  "chain-driver-stale:" + last,
		Kind:      "chain_driver_stale",
		Message:   fmt.Sprintf("chain driver has not swept since %s (threshold %s) while %d chain runs are running", last, r.chainStaleAfter, counts[store.ChainRunRunning]),
		Timestamp: now,
	})
}

// checkEndpointChanged reports, once per attempt, that the configuration now points the job's
// host somewhere else than where its attempt was launched. The attempt keeps being observed
// at its own endpoint (the adapter resolves it from the attempt's snapshot), so this is only
// information for the operator.
func (r *Reconciler) checkEndpointChanged(ctx context.Context, job *store.Job, now time.Time) {
	fp, ok := r.adapter.(adapter.EndpointFingerprinter)
	if !ok {
		return
	}
	nonce := store.ClaimNonce(job.ClaimedBy)
	att, err := r.store.LaunchAttempt(ctx, job.ID, nonce)
	if err != nil || att.EndpointFP == "" {
		return
	}
	cur, err := fp.CurrentEndpointFP(job)
	if err != nil || cur == att.EndpointFP {
		return
	}
	r.reportOnce(ctx, Report{
		DedupKey:  fmt.Sprintf("endpoint-changed:%d:%s", job.ID, nonce),
		Kind:      "endpoint_changed",
		JobID:     job.ID,
		Message:   fmt.Sprintf("job #%d (%q): the configuration of host %q changed while its attempt runs; the attempt is still observed where it was launched", job.ID, job.Title, job.Host),
		Timestamp: now,
	})
}

// reportPreconditions sends the precondition notifications. The key is recorded only after
// a successful send, so a failed one is retried (receivers drop duplicates by EventID).
func (r *Reconciler) reportPreconditions(ctx context.Context) {
	if r.notifier == nil {
		return
	}
	now := r.now().UTC()
	pending, err := r.store.PendingPreconditionReports(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.Printf("reconciler list precondition reports: %v", err)
		}
		return
	}
	for _, p := range pending {
		message := fmt.Sprintf("job #%d (%q) was cancelled before launch: %s (%s)", p.JobID, p.Title, p.Code, p.Reason)
		if p.Kind == "precondition_blocked" {
			message = fmt.Sprintf("job #%d (%q) is waiting: its preconditions cannot be observed (%s)", p.JobID, p.Title, p.Reason)
		}
		if err := reportChecked(ctx, r.notifier, Report{
			DedupKey: p.Key, EventID: p.Key, Kind: p.Kind, JobID: p.JobID, Message: message, Timestamp: now,
		}); err != nil {
			r.logger.Printf("reconciler report %q: %v", p.Key, err)
			continue
		}
		if err := r.store.MarkPreconditionReported(ctx, p.JobID, p.Key); err != nil {
			r.logger.Printf("reconciler record report %q: %v", p.Key, err)
		}
	}
}
