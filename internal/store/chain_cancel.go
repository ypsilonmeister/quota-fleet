package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CancelChainRun cancels a run (docs/22 §5.2) in one transaction: the run becomes
// cancelled (revision+1); a held current step is cancelled; a draft/queued/waiting job is
// cancelled with the usual cascade. A claimed job is left running and reported.
func (s *Store) CancelChainRun(ctx context.Context, runID, reason string) (*CancelChainRunResult, error) {
	out := &CancelChainRunResult{}
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		*out = CancelChainRunResult{}
		snap, err := loadChainSnapshot(ctx, conn, runID)
		if err != nil {
			return err
		}
		run := snap.Run
		switch run.Status {
		case ChainRunCancelled:
			out.Run = run
			out.AlreadyCancelled = true
			out.PublishMayRun = snap.Publish != nil && (snap.Publish.State == "mutation_intent" || snap.Publish.State == "reconciling")
			return nil
		case ChainRunRunning:
		default:
			out.Run = run
			return fmt.Errorf("%w: chain run %s is %s", ErrConflict, run.ID, run.Status)
		}
		nowStr := formatTime(time.Now().UTC())
		if _, err := conn.ExecContext(ctx, `
			UPDATE chain_runs SET status = 'cancelled', stop_detail = ?, revision = revision + 1,
				next_check_at = NULL, updated_at = ?
			WHERE id = ? AND status = 'running' AND revision = ?
		`, truncateBytes(strings.TrimSpace(reason), maxHeldErrorBytes), nowStr, run.ID, run.Revision); err != nil {
			return err
		}
		if err := cancelPendingApprovalTx(ctx, conn, run.ID, nowStr); err != nil {
			return err
		}
		// Only rows that provably belong to this step are written. A hold of another run
		// or seq is left alone, and so is the job of a failing ownership check (another
		// run's job, a missing row, a job reached through a foreign hold).
		problem := snap.OwnershipProblem()
		out.Inconsistency = problem
		if snap.Publish != nil && problem == "" {
			out.PublishMayRun = snap.Publish.State == "mutation_intent" || snap.Publish.State == "reconciling"
			if !out.PublishMayRun {
				if _, err := conn.ExecContext(ctx, `UPDATE chain_publish SET state='cancelled', finished_at=? WHERE run_id=? AND seq=?`, nowStr, run.ID, snap.Step.Seq); err != nil {
					return err
				}
			}
		}
		if snap.Held != nil && snap.Held.Status == HeldStatusHeld && snap.HeldOwnershipProblem() == "" {
			if _, err := conn.ExecContext(ctx, `
				UPDATE held_jobs SET status = 'cancelled', cancel_reason = 'chain cancelled', cancelled_at = ?, updated_at = ?
				WHERE id = ? AND status = 'held'
			`, nowStr, nowStr, snap.Held.ID); err != nil {
				return err
			}
			out.CancelledHeldID = snap.Held.ID
		}
		// The target is the step's job, or the job of a released hold not yet linked (R10).
		target := snap.Job
		if snap.Job == nil {
			target = snap.ReleasedJob
		}
		if problem != "" {
			target = nil
		}
		if target != nil && snap.Step != nil && snap.Step.JobID == nil {
			// R10: record the released job on the step and the job, as the link action
			// would, so a later Reset of a job claimed before the cancel sees the
			// terminal run and does not make the job claimable again (§5.2).
			if _, err := conn.ExecContext(ctx, `
				UPDATE chain_steps SET job_id = ? WHERE run_id = ? AND seq = ? AND job_id IS NULL
			`, target.ID, run.ID, snap.Step.Seq); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE jobs SET chain_run_id = ?, chain_seq = ? WHERE id = ? AND chain_run_id IS NULL
			`, run.ID, snap.Step.Seq, target.ID); err != nil {
				return err
			}
			out.LinkedJobID = &target.ID
		}
		if target != nil {
			switch target.Status {
			case StatusDraft, StatusQueued, StatusWaiting:
				jobReason := "chain run cancelled"
				if r := strings.TrimSpace(reason); r != "" {
					jobReason += ": " + r
				}
				ids, err := cancelJobTx(ctx, conn, changes, target.ID, target.Status, jobReason, nowStr)
				if err != nil {
					return err
				}
				out.CancelledJobIDs = ids
			case StatusClaimed:
				id := target.ID
				out.RunningJobID = &id
			}
		}
		r, err := queryChainRun(ctx, conn, run.ID)
		if err != nil {
			return err
		}
		out.Run = r
		payload := newChainPayload(snap, ChainRunCancelled, "", r.StopDetail)
		payload.RunningJobID = out.RunningJobID
		payload.PublishMayRun = &out.PublishMayRun
		if out.LinkedJobID != nil {
			payload.JobID = *out.LinkedJobID
		}
		return insertChainNotificationTx(ctx, conn, r.ID, r.Revision, ChainNotifyCancelled, payload.json(), nowStr)
	})
	if err != nil {
		if errors.Is(err, ErrConflict) && out.Run != nil {
			return out, err
		}
		return nil, err
	}
	return out, nil
}

// cancelJobTx performs the same writes as Cancel for one draft/queued/waiting job and
// returns the job ID followed by the cascaded descendants.
func cancelJobTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange, jobID int64, prev Status, reason, nowStr string) ([]int64, error) {
	res, err := conn.ExecContext(ctx, `
		UPDATE jobs SET status = 'cancelled', last_error = ?, updated_at = ?
		WHERE id = ? AND status IN ('draft', 'queued', 'waiting')
	`, reason, nowStr, jobID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, classifyStatusConflict(ctx, conn, jobID, "draft|queued|waiting")
	}
	cascaded, err := cascadeCancelWaitingDescendants(ctx, conn, jobID, formatCascadeReason(jobID, "cancelled", reason), nowStr)
	if err != nil {
		return nil, err
	}
	*changes = append(*changes, statusChange{jobID: jobID, prev: prev, next: StatusCancelled})
	*changes = appendCascadeChanges(*changes, cascaded)
	return append([]int64{jobID}, cascaded...), nil
}

// CancelOrphanChainHolds cancels holds still 'held' whose run is no longer running
// (docs/22 §6 T1). It returns the IDs it cancelled.
func (s *Store) CancelOrphanChainHolds(ctx context.Context) ([]string, error) {
	var pending int
	if err := s.readDB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM held_jobs h JOIN chain_runs r ON r.id = h.chain_run_id
		WHERE h.status = 'held' AND r.status != 'running'
	`).Scan(&pending); err != nil {
		return nil, err
	}
	if pending == 0 {
		return nil, nil // no write transaction on an idle sweep
	}
	var ids []string
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		ids = ids[:0]
		rows, err := conn.QueryContext(ctx, `
			SELECT h.id, r.status FROM held_jobs h JOIN chain_runs r ON r.id = h.chain_run_id
			WHERE h.status = 'held' AND r.status != 'running'
			ORDER BY h.created_at ASC, h.id ASC LIMIT ?
		`, MaxListLimit)
		if err != nil {
			return err
		}
		type item struct{ id, status string }
		var items []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.id, &it.status); err != nil {
				rows.Close()
				return err
			}
			items = append(items, it)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		nowStr := formatTime(time.Now().UTC())
		for _, it := range items {
			if _, err := conn.ExecContext(ctx, `
				UPDATE held_jobs SET status = 'cancelled', cancel_reason = ?, cancelled_at = ?, updated_at = ?
				WHERE id = ? AND status = 'held'
			`, "chain "+it.status, nowStr, nowStr, it.id); err != nil {
				return err
			}
			ids = append(ids, it.id)
		}
		return nil
	})
	return ids, err
}

// jobChainRunTerminal reports whether jobID is a step job of a chain run that is no longer
// running, and that run's status.
func jobChainRunTerminal(ctx context.Context, conn *sql.Conn, jobID int64) (bool, ChainRunStatus, error) {
	var runStatus sql.NullString
	err := conn.QueryRowContext(ctx, `
		SELECT r.status FROM jobs j JOIN chain_runs r ON r.id = j.chain_run_id WHERE j.id = ?
	`, jobID).Scan(&runStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	st := ChainRunStatus(runStatus.String)
	return st != ChainRunRunning, st, nil
}

// cancelClaimedChainJobTx moves a claimed step job of a terminal chain run to cancelled
// (instead of back to queued) and cascades to waiting descendants.
func (s *Store) cancelClaimedChainJobTx(ctx context.Context, conn *sql.Conn, changes *[]statusChange, jobID int64, claimToken string, runStatus ChainRunStatus, nowStr string) (*Job, error) {
	reason := fmt.Sprintf("chain run is %s; not reset to queued", runStatus)
	res, err := conn.ExecContext(ctx, `
		UPDATE jobs
		SET status = 'cancelled', claimed_by = '', claimed_at = NULL, last_error = ?, updated_at = ?
		WHERE id = ? AND status = 'claimed' AND claimed_by = ?
	`, reason, nowStr, jobID, claimToken)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, classifyStatusConflict(ctx, conn, jobID, "claimed")
	}
	if err := s.releaseWorkspaceTx(ctx, conn, jobID, claimToken, nowStr); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM leases WHERE job_id = ?`, jobID); err != nil {
		return nil, err
	}
	cascaded, err := cascadeCancelWaitingDescendants(ctx, conn, jobID, formatCascadeReason(jobID, "cancelled", reason), nowStr)
	if err != nil {
		return nil, err
	}
	*changes = append(*changes, statusChange{jobID: jobID, prev: StatusClaimed, next: StatusCancelled})
	*changes = appendCascadeChanges(*changes, cascaded)
	return queryJobByID(ctx, conn, jobID)
}

// Fault points inside chain transactions (tests only, see SetChainFaultHookForTest). Each
