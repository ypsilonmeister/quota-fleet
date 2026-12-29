package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// CancelHeldJob transitions a held entry from status='held' to status='cancelled' without
// deleting the row so audit history and request_id uniqueness remain intact.
// reason is optional; it is stored trimmed as cancel_reason, capped at maxHeldErrorBytes.
// When the hold is the current step of a running chain run, the run is stopped with
// step_cancelled (and its notification row written) in the same transaction (docs/22 §5.2).
func (s *Store) CancelHeldJob(ctx context.Context, heldID, reason string) (*HeldJob, error) {
	heldID = strings.TrimSpace(heldID)
	if heldID == "" {
		return nil, fmt.Errorf("%w: held_id must not be empty", ErrInvalidInput)
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > maxHeldErrorBytes {
		// Drop a rune split by the cut so the stored text stays valid UTF-8.
		reason = strings.ToValidUTF8(reason[:maxHeldErrorBytes], "")
	}

	var out *HeldJob
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		nowStr := formatTime(time.Now().UTC())
		res, err := conn.ExecContext(ctx, `
			UPDATE held_jobs
			SET status = 'cancelled',
				cancel_reason = ?,
				cancelled_at = ?,
				updated_at = ?
			WHERE id = ? AND status = 'held'
		`, reason, nowStr, nowStr, heldID)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return classifyHeldConflict(ctx, conn, heldID, "held")
		}
		h, err := queryHeldJobByID(ctx, conn, heldID)
		if err != nil {
			return err
		}
		if h.ChainRunID != "" {
			snap, err := loadChainSnapshot(ctx, conn, h.ChainRunID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if snap != nil && snap.Run.Status == ChainRunRunning && snap.Step != nil &&
				snap.Step.Seq == h.ChainSeq && snap.Step.HeldID == h.ID {
				detail := fmt.Sprintf("held %s cancelled via gate API", h.ID)
				if reason != "" {
					detail += ": " + reason
				}
				if _, err := stopChainRunTx(ctx, conn, snap, ChainStopStepCancelled, detail, nowStr); err != nil {
					return err
				}
			}
		}
		if h.RoughTaskID != "" {
			detail := fmt.Sprintf("held %s cancelled via gate API", h.ID)
			if reason != "" {
				detail += ": " + reason
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_task_runs
				SET status = 'cancelled', last_error = ?, retry_after = NULL, wait_reason = '', completed_at = ?, updated_at = ?
				WHERE held_id = ? AND status IN ('queued', 'quota_waiting')
			`, detail, nowStr, nowStr, h.ID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_task_items SET status = 'pending', updated_at = ?
				WHERE status = 'running' AND id IN (SELECT item_id FROM rough_task_runs WHERE held_id = ?)
			`, nowStr, h.ID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE rough_tasks
				SET status = 'paused', last_error = ?, revision = revision + 1, updated_at = ?
				WHERE id = ? AND status IN ('running', 'quota_waiting')
			`, detail, nowStr, h.RoughTaskID); err != nil {
				return err
			}
		}
		out = h
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// isPermanentReleaseError reports whether a job insert failed for a reason a retry will
// not fix (docs/22 §5.1 step 5).
func isPermanentReleaseError(err error) bool {
	return errors.Is(err, ErrParentNotFound) || errors.Is(err, ErrParentTerminal) || errors.Is(err, ErrInvalidInput)
}

// ReleaseHeld releases a hold in one transaction (docs/22 §5.1): it re-checks that the
// hold is still 'held'; for a chain hold it checks that the run is running and still points
// at this hold (otherwise, if the run is terminal, the hold is cancelled with reason
// "chain <status>"); it creates the job (or reuses one already created under the same
// request_id), marks the hold released, links the chain step, bumps the run revision and
// records the gate decision. A permanent insert error is recorded on the hold and, for a
// chain hold, stops the run with release_failed in the same transaction. Any other error
// rolls everything back.
//
// When the hold is not 'held' (cancel won the race) nothing is written and ErrConflict is
// returned together with the current row.
func (s *Store) ReleaseHeld(ctx context.Context, p ReleaseHeldParams) (*ReleaseHeldOutcome, error) {
	heldID := strings.TrimSpace(p.HeldID)
	if heldID == "" {
		return nil, fmt.Errorf("%w: held_id must not be empty", ErrInvalidInput)
	}
	out := &ReleaseHeldOutcome{}
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		*out = ReleaseHeldOutcome{}
		held, err := queryHeldJobByID(ctx, conn, heldID)
		if err != nil {
			return err
		}
		out.Held = held
		if held.Status != HeldStatusHeld {
			return fmt.Errorf("%w: held job %s is %s (expected held)", ErrConflict, held.ID, held.Status)
		}
		if p.ExpectedVersion != held.Version {
			return fmt.Errorf("%w: held job %s changed during gate evaluation", ErrConflict, held.ID)
		}
		now := time.Now().UTC()
		// Before the cooldown check: a superseded hold is never released (docs/20).
		old, newer, err := heldSupersederTx(ctx, conn, held.ID)
		if err != nil {
			return err
		}
		if newer != nil {
			if err := supersedeTx(ctx, conn, changes, newer, old); err != nil {
				return err
			}
			out.SupersededReason = supersededReason(newer)
			out.Held, err = queryHeldJobByID(ctx, conn, held.ID)
			return err
		}
		blocked, err := s.blockedCooldownPools(ctx, conn, now, true, held.Payload.Project)
		if err != nil {
			return err
		}
		if out.AtProjectLimit, err = s.projectAtLimit(ctx, conn, held.Payload.Project); err != nil {
			return err
		}
		selected := strings.TrimSpace(p.SelectedPool)
		block, isBlocked := blocked[selected]
		if s.PriorityMode() != config.SchedulingOff {
			probe, err := s.awaitingProbe(ctx, conn, selected, now)
			if err != nil {
				return err
			}
			if probe {
				out.ProbePool, out.ProbeWait = selected, isBlocked
			}
		}
		if isBlocked {
			return fmt.Errorf("%w: %s", ErrCooldownBlocked, block.message(now))
		}
		nowStr := formatTime(time.Now().UTC())

		var snap *ChainSnapshot
		if held.ChainRunID != "" {
			snap, err = loadChainSnapshot(ctx, conn, held.ChainRunID)
			if err != nil {
				return err
			}
			if snap.Run.Status != ChainRunRunning {
				if _, err := conn.ExecContext(ctx, `
					UPDATE held_jobs SET status = 'cancelled', cancel_reason = ?, cancelled_at = ?, updated_at = ?
					WHERE id = ? AND status = 'held'
				`, "chain "+string(snap.Run.Status), nowStr, nowStr, held.ID); err != nil {
					return err
				}
				out.CancelledForChain = true
				out.Held, err = queryHeldJobByID(ctx, conn, held.ID)
				return err
			}
			if !chainOwnsHeld(snap, held) {
				return fmt.Errorf("%w: held job %s is not the current step of chain run %s", ErrConflict, held.ID, held.ChainRunID)
			}
		}

		if held.RoughTaskID != "" {
			rt, rerr := queryRoughTaskByID(ctx, conn, held.RoughTaskID)
			cancelReason := ""
			if errors.Is(rerr, ErrNotFound) {
				cancelReason = "rough task deleted"
			} else if rerr != nil {
				return rerr
			} else if rt.Status == RoughTaskPaused || rt.Status == RoughTaskStopped || rt.Status == RoughTaskIdle {
				cancelReason = "rough task " + string(rt.Status)
			}
			if cancelReason != "" {
				if _, err := conn.ExecContext(ctx, `
					UPDATE held_jobs SET status = 'cancelled', cancel_reason = ?, cancelled_at = ?, updated_at = ?
					WHERE id = ? AND status = 'held'
				`, cancelReason, nowStr, nowStr, held.ID); err != nil {
					return err
				}
				if _, err := conn.ExecContext(ctx, `
					UPDATE rough_task_runs SET status = 'cancelled', last_error = ?, completed_at = ?, updated_at = ?
					WHERE held_id = ? AND status IN ('queued', 'quota_waiting')
				`, cancelReason, nowStr, nowStr, held.ID); err != nil {
					return err
				}
				if _, err := conn.ExecContext(ctx, `
					UPDATE rough_task_items SET status = 'pending', updated_at = ?
					WHERE status = 'running' AND id IN (SELECT item_id FROM rough_task_runs WHERE held_id = ?)
				`, nowStr, held.ID); err != nil {
					return err
				}
				out.CancelledForRough = true
				out.Held, err = queryHeldJobByID(ctx, conn, held.ID)
				return err
			}
		}

		return s.releaseHeldTx(ctx, conn, changes, held, snap, p, out, nowStr, false)
	})
	if err != nil {
		if (errors.Is(err, ErrConflict) || errors.Is(err, ErrCooldownBlocked)) && out.Held != nil {
			return out, err
		}
		return nil, err
	}
	return out, nil
}

func (s *Store) releaseHeldTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange,
	held *HeldJob, snap *ChainSnapshot, p ReleaseHeldParams, out *ReleaseHeldOutcome, nowStr string, reassigned bool,
) error {
	params := held.Payload
	params.RequestID = held.RequestID
	if sel := strings.TrimSpace(p.SelectedPool); sel != "" {
		params.Pool = sel
	}

	job, err := queryJobByRequestID(ctx, conn, held.RequestID)
	createdJob := false
	switch {
	case err == nil:
		if reassigned {
			return ErrConflict
		}
		// A job from an interrupted pre-§5.1 release already exists: adopt it.
		if snap != nil && snap.Run.StateTargetKey != "" {
			if job.CreatedBy != snap.Run.Owner {
				return ErrConflict
			}
			if err := matchJobStateChecks(ctx, conn, job.ID, params); err != nil {
				return err
			}
		}
		if err := MatchScheduling(job.Project, job.Priority, params); err != nil {
			return err
		}
		// Preconditions gate the launch, so an adopted job must carry exactly the hold's.
		if err := matchJobPreconditions(ctx, conn, job.ID, params); err != nil {
			return err
		}
		// Nor may a guard be dropped or changed by adopting a job.
		if err := matchJobChangeGuard(ctx, conn, job.ID, params); err != nil {
			return err
		}
	case errors.Is(err, ErrNotFound):
		altJSON, wtJSON, effort, validationErr := heldInsertInputs(params)
		if validationErr != nil {
			err = validationErr
			break
		}
		job, err = s.insertJobWithOwnerTx(ctx, conn, changes, params, altJSON, wtJSON, effort, held.ChainRunID, held.ChainSeq, held.RoughTaskID, held.RoughRunSeq)
		createdJob = err == nil
	}
	if err != nil {
		if reassigned || !isPermanentReleaseError(err) {
			return err
		}
		// Permanent: record on the hold (and stop the run) and commit.
		msg := truncateBytes(strings.TrimSpace(err.Error()), maxHeldErrorBytes)
		// Same dedupe as RecordHeldReleaseError: an identical error only refreshes updated_at.
		if _, uerr := conn.ExecContext(ctx, `
			UPDATE held_jobs
			SET error_count = CASE WHEN last_error = ? THEN error_count ELSE error_count + 1 END,
				last_error = ?, updated_at = ?
			WHERE id = ? AND status = 'held'
		`, msg, msg, nowStr, held.ID); uerr != nil {
			return uerr
		}
		if snap != nil {
			if _, serr := stopChainRunTx(ctx, conn, snap, ChainStopReleaseFailed, msg, nowStr); serr != nil {
				return serr
			}
		}
		out.PermanentErr = err
		out.Held, err = queryHeldJobByID(ctx, conn, held.ID)
		return err
	}

	if _, err := conn.ExecContext(ctx, `UPDATE supersede_registrations SET job_id = ? WHERE held_id = ?`, job.ID, held.ID); err != nil {
		return err
	}

	res, err := conn.ExecContext(ctx, `
		UPDATE held_jobs SET status = 'released', released_job_id = ?, released_pool = ?, released_at = ?,
			last_error = '', updated_at = ?
		WHERE id = ? AND status = 'held' AND version = ?
	`, job.ID, strings.TrimSpace(p.SelectedPool), nowStr, nowStr, held.ID, held.Version)
	if err := requireAgentChangeRow(res, err); err != nil {
		return err
	}
	if snap != nil {
		if _, err := conn.ExecContext(ctx, `
			UPDATE chain_steps SET job_id = ? WHERE run_id = ? AND seq = ?
		`, job.ID, snap.Run.ID, held.ChainSeq); err != nil {
			return err
		}
		if err := bumpRunningChainRevision(ctx, conn, snap, nowStr); err != nil {
			return err
		}
	}
	if held.RoughTaskID != "" {
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_task_runs
			SET job_id = ?, status = 'queued', wait_reason = '', updated_at = ?
			WHERE rough_task_id = ? AND seq = ? AND held_id = ?
		`, job.ID, nowStr, held.RoughTaskID, held.RoughRunSeq, held.ID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE rough_tasks
			SET status = 'running', revision = revision + 1, updated_at = ?
			WHERE id = ? AND status = 'quota_waiting'
		`, nowStr, held.RoughTaskID); err != nil {
			return err
		}
	}
	if p.Gate != nil {
		d := *p.Gate
		d.JobID = job.ID
		d.HeldID = held.ID
		d.Held = false
		if err := insertGateDecisionTx(ctx, conn, d); err != nil {
			return err
		}
	}
	if snap != nil {
		if err := s.fault(ChainFaultReleaseAfterLink); err != nil {
			return err
		}
	}
	out.Job = job
	out.Created = createdJob
	out.Released = true
	out.Held, err = queryHeldJobByID(ctx, conn, held.ID)
	return err
}

func chainOwnsHeld(snap *ChainSnapshot, held *HeldJob) bool {
	if len(held.Payload.Preconditions) > 0 &&
		(held.Payload.CreatedBy != snap.Run.Owner || held.Payload.PreconditionBy != snap.Run.Owner) {
		return false
	}
	return snap.Run.CurrentSeq == held.ChainSeq && snap.Step != nil && snap.Step.HeldID == held.ID &&
		(snap.Run.StateTargetKey == "" || (held.Payload.CreatedBy == snap.Run.Owner &&
			(len(held.Payload.StateChecks) == 0 || held.Payload.StateCheckBy == snap.Run.Owner)))
}

func heldInsertInputs(params CreateJobParams) (string, string, string, error) {
	altJSON, err := encodeAltPools(params.AltPools)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: encode alt_pools: %v", ErrInvalidInput, err)
	}
	wtJSON, err := encodeWorktreeSpec(params.WorktreeSpec)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: encode worktree_spec: %v", ErrInvalidInput, err)
	}
	effort := strings.TrimSpace(params.Effort)
	return altJSON, wtJSON, effort, ValidateEffort(params.Agent, effort)
}
