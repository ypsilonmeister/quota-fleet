package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// reconcileFencedMissing handles a claimed job whose fenced attempt Status could not find
// running (docs/22 launch fencing, Issue #177). It reports whether the job was dealt with;
// false means the attempt is not fenced and the classic reconciler rules apply.
//
// The one question is whether the attempt's CLI can still run. RevokeAttempt answers it on
// the worker: it takes the start right away from an attempt that never took it (the CLI will
// never start), and reports an attempt that did take it together with the processes that carry
// its nonce. A claim is reset only when the CLI of the attempt can no longer run.
func (r *Reconciler) reconcileFencedMissing(ctx context.Context, job *store.Job, state adapter.RunState, phase string, now time.Time) bool {
	nonce := store.ClaimNonce(job.ClaimedBy)
	att, err := r.store.LaunchAttempt(ctx, job.ID, nonce)
	if err != nil || !att.Fenced {
		return false
	}
	fencer, ok := r.adapter.(adapter.AttemptFencer)
	if !ok {
		return false
	}
	if strings.HasPrefix(state.Detail, "pid_mismatch:") {
		// The process of agent.pid has the recorded start time but belongs to another launch:
		// not a state to act on.
		r.reportOnce(ctx, Report{
			DedupKey:  fmt.Sprintf("launch-pid-mismatch:%d:%s", job.ID, nonce),
			Kind:      "launch_pid_mismatch",
			JobID:     job.ID,
			Message:   fmt.Sprintf("job #%d (%q): agent.pid names a process of another launch (%s); not resetting", job.ID, job.Title, state.Detail),
			Timestamp: now,
		})
		return true
	}

	res, err := fencer.RevokeAttempt(ctx, job, nonce)
	if err != nil {
		if ctx.Err() != nil {
			return true
		}
		r.logger.Printf("reconciler revoke attempt of job #%d: %v", job.ID, err)
		if rerr := r.store.RecordLaunchRevokeError(ctx, job.ID, nonce, err.Error()); rerr != nil {
			r.logger.Printf("reconciler record revoke error of job #%d: %v", job.ID, rerr)
		}
		if phase == "intent" {
			recordHostStatus(ctx, r.store, job, 0, false, true, r.logger)
		}
		r.reportLaunchUnconfirmedStuck(ctx, job, nonce, err.Error(), now)
		return true
	}
	if att.RevokeError != "" {
		_ = r.store.RecordLaunchRevokeError(ctx, job.ID, nonce, "")
	}

	switch {
	case res.Owner == "revoked":
		// The CLI of this attempt never starts (and run.sh wrote no agent.exit).
		r.resetFencedAttempt(ctx, job, phase, now, "revoked", func() (*store.Job, error) {
			return r.store.ResetMissingAttempt(ctx, job, phase, store.AttemptOutcomeRevoked)
		})
	case len(res.Processes) > 0:
		// Started; only the record of its process was lost. Track it again.
		proc := slices.MinFunc(res.Processes, func(a, b adapter.AttemptProcess) int { return a.PID - b.PID })
		if err := fencer.RecordAttemptPID(ctx, job, nonce, proc); err != nil {
			r.logger.Printf("reconciler record pid of job #%d: %v", job.ID, err)
			return true
		}
		if phase == "intent" {
			if err := r.store.AcknowledgeLaunch(ctx, job); err != nil && ctx.Err() == nil {
				r.logger.Printf("reconciler acknowledge launch of job #%d: %v", job.ID, err)
			}
		}
	case res.Done:
		// done is written after agent.exit: Status should have seen the exit. Keep the claim
		// until it does.
		r.logger.Printf("reconciler: job #%d attempt %s is done but reports no exit yet", job.ID, nonce)
	default:
		r.requeueInterrupted(ctx, job, att, phase, fencer, now)
	}
	return true
}

// requeueInterrupted puts an attempt whose process vanished without an exit back to queued.
// What the attempt left (session ID, fallback model) is read first, then the stopped marker is
// written, and only then is the claim reset, so the next staging is never blocked by a marker
// that is missing and never starts beside a CLI that may still run.
func (r *Reconciler) requeueInterrupted(ctx context.Context, job *store.Job, att *store.LaunchAttempt, phase string, fencer adapter.AttemptFencer, now time.Time) {
	ev, err := r.adapter.CollectEvidence(ctx, job)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.Printf("reconciler collect evidence of interrupted job #%d: %v", job.ID, err)
		}
		return
	}
	out, _, err := attemptSessionOutcome(ctx, r.store, job, ev)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.Printf("reconciler session outcome of interrupted job #%d: %v (claim kept)", job.ID, err)
		}
		return
	}
	if err := fencer.MarkStopped(ctx, job, att.Nonce); err != nil {
		if ctx.Err() == nil {
			r.logger.Printf("reconciler mark attempt of job #%d stopped: %v (claim kept)", job.ID, err)
		}
		return
	}
	r.resetFencedAttempt(ctx, job, phase, now, "interrupted", func() (*store.Job, error) {
		return r.store.RequeueInterrupted(ctx, job, phase, out)
	})
}

// resetFencedAttempt applies the attempts cap and then reset.
func (r *Reconciler) resetFencedAttempt(ctx context.Context, job *store.Job, phase string, now time.Time, why string, reset func() (*store.Job, error)) {
	if r.attemptsCap > 0 && job.Attempts >= r.attemptsCap {
		r.reportOnce(ctx, Report{
			DedupKey:  fmt.Sprintf("stale-claimed-attempts-cap:%d:%d", job.ID, job.Attempts),
			Kind:      "stale_claimed_attempts_cap",
			JobID:     job.ID,
			Message:   fmt.Sprintf("job #%d (%q) missing on worker and reached attempts_cap (%d/%d); skipping auto-reset", job.ID, job.Title, job.Attempts, r.attemptsCap),
			Timestamp: now,
		})
		return
	}
	reset2, err := reset()
	if err != nil {
		if ctx.Err() == nil && !isClaimGone(err) {
			r.logger.Printf("reconciler reset (%s) job #%d error: %v", why, job.ID, err)
		}
		return
	}
	if reset2 != nil && reset2.Status == store.StatusCancelled {
		r.reportOnce(ctx, Report{
			DedupKey:  fmt.Sprintf("stale-claimed-chain-cancelled:%d", job.ID),
			Kind:      "stale_claimed_cancelled",
			JobID:     job.ID,
			Message:   fmt.Sprintf("job #%d (%q) missing on worker after %s; %s", job.ID, job.Title, r.staleClaimedAfter, reset2.LastError),
			Timestamp: now,
		})
		return
	}
	r.logger.Printf("reconciler reset %s claimed job #%d back to queued (attempts=%d)", why, job.ID, job.Attempts)
	r.reportOnce(ctx, Report{
		DedupKey:  fmt.Sprintf("stale-claimed-reset:%d:%d", job.ID, job.Attempts),
		Kind:      "stale_claimed_reset",
		JobID:     job.ID,
		Message:   fmt.Sprintf("job #%d (%q) %s attempt missing on worker after %s; reset to queued (attempts=%d)", job.ID, job.Title, why, r.staleClaimedAfter, job.Attempts),
		Timestamp: now,
	})
}

// reportLaunchUnconfirmedStuck reports, once per attempt, an intent that could not be settled
// for three stale_claimed_after periods. The operator can declare the attempt stopped with
// `quota-fleet job resolve-stopped`.
func (r *Reconciler) reportLaunchUnconfirmedStuck(ctx context.Context, job *store.Job, nonce, reason string, now time.Time) {
	if job.ClaimedAt == nil || now.Sub(*job.ClaimedAt) < 3*r.staleClaimedAfter {
		return
	}
	r.reportOnce(ctx, Report{
		DedupKey: fmt.Sprintf("launch-unconfirmed-stuck:%d:%s", job.ID, nonce),
		Kind:     "launch_unconfirmed_stuck",
		JobID:    job.ID,
		Message: fmt.Sprintf("job #%d (%q): the launch of attempt %s cannot be confirmed stopped (%s). "+
			"If its worker process is gone, declare it with `quota-fleet job resolve-stopped %d`", job.ID, job.Title, nonce, reason, job.ID),
		Timestamp: now,
	})
}

func isClaimGone(err error) bool {
	return errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrTokenMismatch) || errors.Is(err, store.ErrLaunchUnconfirmed)
}

// reportUnreachableIntent covers a worker that cannot be asked at all (the status probe
// failed) while a fenced attempt has recorded its intent: the revoke is never reached, so the
// stuck report has to come from here. Other phases and unfenced attempts are left alone.
func (r *Reconciler) reportUnreachableIntent(ctx context.Context, job *store.Job, phase string, probeErr error, now time.Time) {
	if phase != "intent" {
		return
	}
	nonce := store.ClaimNonce(job.ClaimedBy)
	att, err := r.store.LaunchAttempt(ctx, job.ID, nonce)
	if err != nil || !att.Fenced {
		return
	}
	r.reportLaunchUnconfirmedStuck(ctx, job, nonce, probeErr.Error(), now)
}
