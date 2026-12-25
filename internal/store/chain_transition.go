package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// stopChainRunTx moves a running run (at revision rev) to stopped and records the stop
// notification in the same transaction (docs/22 §8). It returns false when the run moved
// on (another writer won).
func stopChainRunTx(ctx context.Context, conn *sql.Conn, snap *ChainSnapshot, reason, detail, nowStr string) (bool, error) {
	run := snap.Run
	res, err := conn.ExecContext(ctx, `
		UPDATE chain_runs
		SET status = 'stopped', stop_reason = ?, stop_detail = ?, revision = revision + 1,
			next_check_at = NULL, check_failures = 0, updated_at = ?
		WHERE id = ? AND status = 'running' AND revision = ?
	`, reason, truncateBytes(detail, maxHeldErrorBytes), nowStr, run.ID, run.Revision)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := cancelPendingApprovalTx(ctx, conn, run.ID, nowStr); err != nil {
		return false, err
	}
	payload := newChainPayload(snap, ChainRunStopped, reason, detail)
	if payload.Outcome == "decision_required" {
		payload.DecisionAtStop = "pending"
		if SecretStopReason(reason) {
			if payload.SecretScan, err = chainSecretStop(ctx, conn, run); err != nil {
				return false, err
			}
		} else {
			if payload.RoundLimit, err = chainRoundLimit(ctx, conn, snap, reason); err != nil {
				return false, err
			}
			payload.Verdict = payload.RoundLimit.FinalVerdict
		}
	}
	if err := insertChainNotificationTx(ctx, conn, run.ID, run.Revision+1, ChainNotifyStopped, payload.json(), nowStr); err != nil {
		return false, err
	}
	return true, nil
}

func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// AdvanceChain applies one transition of a run in a single BEGIN IMMEDIATE transaction
// (docs/22 §4.3). It re-reads the snapshot, requires the fingerprint read before admission
// to be unchanged (revision, status, current_seq, the step's job and its terminal status,
// the captured verdict hash), re-evaluates the branch function and requires the same
// decision. If any check fails nothing is written and Applied is false.
func (s *Store) AdvanceChain(ctx context.Context, p AdvanceChainParams) (*AdvanceChainResult, error) {
	if p.Decide == nil {
		return nil, fmt.Errorf("%w: Decide must be set", ErrInvalidInput)
	}
	out := &AdvanceChainResult{}
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		*out = AdvanceChainResult{}
		snap, err := loadChainSnapshot(ctx, conn, p.RunID)
		if err != nil {
			return err
		}
		out.Run = snap.Run
		if snap.Run.Status != ChainRunRunning {
			out.Skipped = "run is " + string(snap.Run.Status)
			return nil
		}
		if snap.Fingerprint() != p.Fingerprint {
			out.Skipped = "snapshot changed"
			return nil
		}
		again := p.Decide(*snap)
		if again.Key() != p.Planned.Key() {
			out.Skipped = "decision changed"
			return nil
		}
		decision := p.Planned
		if p.StopOverride != nil {
			decision = *p.StopOverride
		}
		run := snap.Run
		nowStr := formatTime(time.Now().UTC())

		// The checks are the ones evaluated inside this transaction.
		if decision.Action == ChainActionStop || decision.Action == ChainActionAdvance {
			effective := decision
			if decision.Action == ChainActionAdvance && run.CurrentSeq+1 > run.MaxSteps {
				effective = ChainDecision{Action: ChainActionStop, StopReason: ChainStopStepBudgetExceeded}
			}
			if err := insertChainChecksTx(ctx, conn, run.ID, run.CurrentSeq, effective, again.Checks, nowStr); err != nil {
				return err
			}
		}

		switch decision.Action {
		case ChainActionRequestApproval:
			ok, err := requestChainApprovalTx(ctx, conn, snap, decision.NextStep, nowStr)
			if err != nil {
				return err
			}
			if !ok {
				out.Skipped = "run moved on"
				return nil
			}
			if err := s.fault(ChainFaultApprovalAfterWrite); err != nil {
				return err
			}
		case ChainActionStop:
			ok, err := stopChainRunTx(ctx, conn, snap, decision.StopReason, decision.StopDetail, nowStr)
			if err != nil {
				return err
			}
			if !ok {
				// Roll back the check rows written above.
				return fmt.Errorf("%w: run %s moved on during stop", ErrConflict, run.ID)
			}
			if err := s.fault(ChainFaultStopAfterWrite); err != nil {
				return err
			}
		case ChainActionComplete:
			res, err := conn.ExecContext(ctx, `
				UPDATE chain_runs SET status = 'completed', revision = revision + 1,
					next_check_at = NULL, check_failures = 0, updated_at = ?
				WHERE id = ? AND status = 'running' AND revision = ?
			`, nowStr, run.ID, run.Revision)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				out.Skipped = "run moved on"
				return nil
			}
			if err := insertChainNotificationTx(ctx, conn, run.ID, run.Revision+1, ChainNotifyCompleted,
				buildChainPayload(snap, ChainRunCompleted, "", ""), nowStr); err != nil {
				return err
			}
		case ChainActionLink:
			if snap.Step == nil || decision.LinkJobID <= 0 {
				return fmt.Errorf("%w: link without a step or job", ErrInvalidInput)
			}
			// The in-transaction Decide already required OwnershipProblem() == "", so the
			// released job exists and is unowned or owned by this step.
			if prob := snap.OwnershipProblem(); prob != "" || snap.ReleasedJob == nil || snap.ReleasedJob.ID != decision.LinkJobID {
				return fmt.Errorf("%w: link of run %s rejected: %s", ErrConflict, run.ID, prob)
			}
			if res, err := conn.ExecContext(ctx, `
				UPDATE chain_steps SET job_id = ? WHERE run_id = ? AND seq = ? AND job_id IS NULL
			`, decision.LinkJobID, run.ID, snap.Step.Seq); err != nil {
				return err
			} else if n, _ := res.RowsAffected(); n != 1 {
				return fmt.Errorf("%w: step %d of run %s was linked concurrently", ErrConflict, snap.Step.Seq, run.ID)
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE jobs SET chain_run_id = ?, chain_seq = ? WHERE id = ? AND chain_run_id IS NULL
			`, run.ID, snap.Step.Seq, decision.LinkJobID); err != nil {
				return err
			}
			res, err := conn.ExecContext(ctx, `
				UPDATE chain_runs SET revision = revision + 1, next_check_at = NULL, check_failures = 0, updated_at = ?
				WHERE id = ? AND status = 'running' AND revision = ?
			`, nowStr, run.ID, run.Revision)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return fmt.Errorf("%w: run %s moved on during link", ErrConflict, run.ID)
			}
		case ChainActionAdvance:
			if p.Next == nil || snap.Step == nil || snap.Job == nil {
				return fmt.Errorf("%w: advance needs the next step and a done current job", ErrInvalidInput)
			}
			nextSeq := run.CurrentSeq + 1
			if nextSeq > run.MaxSteps {
				// Second guard (docs/22 §3.2): the fixed shape never gets here.
				ok, err := stopChainRunTx(ctx, conn, snap, ChainStopStepBudgetExceeded,
					fmt.Sprintf("seq %d would exceed max_steps %d", nextSeq, run.MaxSteps), nowStr)
				if err != nil {
					return err
				}
				if !ok {
					out.Skipped = "run moved on"
				}
				out.Applied = ok
				out.Run, _ = queryChainRun(ctx, conn, run.ID)
				return nil
			}
			if decision.NextStep == ChainStepPublish && run.DefinitionVersion == 2 {
				x := p.Next.Publish
				a := snap.Artifact
				if x == nil || a == nil || snap.Target == nil || x.RepoID != run.PublishRepoID ||
					x.Repo != a.Repo || x.PR != snap.Target.PR || x.ExpectedSHA != a.ReviewedCommit || x.VerdictHash != a.RawSHA256 {
					return fmt.Errorf("%w: publish plan differs from saved review", ErrConflict)
				}
			}
			if err := verifyStepStateChecks(snap, decision.NextStep, p.Next.Params); err != nil {
				return err
			}
			if err := verifyStepPreconditions(snap, decision.NextStep, p.Next.Params); err != nil {
				return err
			}
			parent := snap.Job.ID
			from := snap.Step.Seq
			jobID, heldID, err := s.insertChainStepTx(ctx, conn, changes, run, nextSeq, decision.NextStep,
				decision.NextRound, &parent, &from, decision.Branch, *p.Next, nowStr)
			if err != nil {
				return err
			}
			if err := s.fault(ChainFaultAdvanceAfterStep); err != nil {
				return err
			}
			res, err := conn.ExecContext(ctx, `
				UPDATE chain_runs SET current_seq = ?, round = ?, revision = revision + 1,
					next_check_at = NULL, check_failures = 0, updated_at = ?
				WHERE id = ? AND status = 'running' AND revision = ?
			`, nextSeq, decision.NextRound, nowStr, run.ID, run.Revision)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return fmt.Errorf("%w: run %s moved on during advance", ErrConflict, run.ID)
			}
			if err := s.fault(ChainFaultAdvanceAfterPointer); err != nil {
				return err
			}
			out.JobID = jobID
			out.HeldID = heldID
		default:
			out.Skipped = "nothing to apply for action " + string(decision.Action)
			return nil
		}
		out.Applied = true
		r, err := queryChainRun(ctx, conn, run.ID)
		if err != nil {
			return err
		}
		out.Run = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RecordChainStall records one chain_stalled notification per revision (docs/22 §6 R1/R8).
// Nothing is written when the run is no longer running at that revision.
func (s *Store) RecordChainStall(ctx context.Context, runID string, revision int, detail string) (bool, error) {
	var inserted bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		inserted = false
		snap, err := loadChainSnapshot(ctx, conn, runID)
		if err != nil {
			return err
		}
		if snap.Run.Status != ChainRunRunning || snap.Run.Revision != revision {
			return nil
		}
		nowStr := formatTime(time.Now().UTC())
		res, err := conn.ExecContext(ctx, `
			INSERT OR IGNORE INTO chain_notifications (run_id, revision, kind, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, runID, revision, ChainNotifyStalled, buildChainPayload(snap, ChainRunRunning, "stalled", detail), nowStr)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		inserted = n > 0
		return err
	})
	return inserted, err
}

// RecordChainCheckError defers the next check of a run after a transient error
// (docs/22 §6: exponential next_check_at).
func (s *Store) RecordChainCheckError(ctx context.Context, runID string, base, maxDelay time.Duration, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var failures int
		err := conn.QueryRowContext(ctx, `SELECT check_failures FROM chain_runs WHERE id = ? AND status = 'running'`, runID).Scan(&failures)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		failures++
		delay := base
		for i := 1; i < failures && delay < maxDelay; i++ {
			delay *= 2
		}
		if delay > maxDelay {
			delay = maxDelay
		}
		_, err = conn.ExecContext(ctx, `
			UPDATE chain_runs SET check_failures = ?, next_check_at = ? WHERE id = ? AND status = 'running'
		`, failures, formatTime(now.Add(delay)), runID)
		return err
	})
}

const (
	// ChainFaultCreateAfterStep: CreateChainRun wrote the run, the first step's job or
	// hold, its Outbox row and gate decision, and the step history.
	ChainFaultCreateAfterStep = "create:after-step"
	// ChainFaultAdvanceAfterStep: AdvanceChain wrote the next step's job or hold, Outbox,
	// gate decision and step history, but not yet the run pointer.
	ChainFaultAdvanceAfterStep = "advance:after-step"
	// ChainFaultAdvanceAfterPointer: AdvanceChain also moved current_seq/revision.
	ChainFaultAdvanceAfterPointer = "advance:after-pointer"
	// ChainFaultStopAfterWrite: AdvanceChain stopped the run and wrote the notification.
	ChainFaultStopAfterWrite = "stop:after-write"
	// ChainFaultApprovalAfterWrite: AdvanceChain wrote the approval row, revision and notification.
	ChainFaultApprovalAfterWrite = "approval:after-write"
	// ChainFaultReleaseAfterLink: ReleaseHeld created the job and Outbox row, released the
	// hold, linked the step, bumped the revision and wrote the gate decision.
	ChainFaultReleaseAfterLink = "release:after-link"
)

// SetChainFaultHookForTest installs f to run at the ChainFault* points; a non-nil error
// aborts (rolls back) that transaction. For tests only; pass nil to remove it.
func (s *Store) SetChainFaultHookForTest(f func(stage string) error) { s.chainFault = f }

func (s *Store) fault(stage string) error {
	if s.chainFault == nil {
		return nil
	}
	return s.chainFault(stage)
}
