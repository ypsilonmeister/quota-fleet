package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// JobSessionOutcome is what a finished attempt changes about the job's session (Issue #176).
type JobSessionOutcome struct {
	// SessionID and SessionSource replace the stored session when SessionID is not empty.
	SessionID     string
	SessionSource string
	// ClearSession removes the stored session (it is ignored when SessionID is set).
	ClearSession bool
	// SessionEndpoint and SessionAccount are stored with SessionID (the fingerprints of the
	// attempt that recorded it) and cleared with it.
	SessionEndpoint string
	SessionAccount  string
	// LaunchedModel, when not nil, replaces the launch-time model record.
	LaunchedModel *string
	// SessionFallback, when not nil, replaces the fallback reason (nil keeps it).
	SessionFallback *string
	// Attempt, when set, updates the launch_attempts row in the same transaction.
	Attempt *LaunchAttemptResult
}

// sessionUpdate returns the SET clauses and arguments that apply outcome to job, and the job
// as it will look afterwards. It is empty when the outcome changes nothing on the job row.
func sessionUpdate(job *Job, outcome JobSessionOutcome) (sets []string, args []any, next Job) {
	next = *job
	if outcome.SessionID != "" || outcome.ClearSession {
		next.SessionID, next.SessionSource = outcome.SessionID, outcome.SessionSource
		next.SessionEndpoint, next.SessionAccount = outcome.SessionEndpoint, outcome.SessionAccount
		if outcome.SessionID == "" {
			next.SessionSource, next.SessionEndpoint, next.SessionAccount = "", "", ""
		}
		sets = append(sets, "session_id = ?", "session_source = ?", "session_endpoint = ?", "session_account = ?")
		args = append(args, next.SessionID, next.SessionSource, next.SessionEndpoint, next.SessionAccount)
	}
	if outcome.LaunchedModel != nil {
		next.LaunchedModel = strings.TrimSpace(*outcome.LaunchedModel)
		sets = append(sets, "launched_model = ?")
		args = append(args, next.LaunchedModel)
	}
	if outcome.SessionFallback != nil {
		next.SessionFallback = *outcome.SessionFallback
		sets = append(sets, "session_fallback = ?")
		args = append(args, next.SessionFallback)
	}
	return sets, args, next
}

// applySessionOutcome writes outcome (job row and attempt row) inside a transaction.
func applySessionOutcome(ctx context.Context, conn *sql.Conn, job *Job, outcome JobSessionOutcome) (Job, error) {
	sets, args, next := sessionUpdate(job, outcome)
	if len(sets) > 0 {
		sets = append(sets, "updated_at = ?")
		args = append(args, formatTime(time.Now().UTC()), job.ID, job.ClaimedBy)
		if _, err := conn.ExecContext(ctx, `UPDATE jobs SET `+strings.Join(sets, ", ")+
			` WHERE id = ? AND status = 'claimed' AND claimed_by = ?`, args...); err != nil {
			return next, err
		}
	}
	if outcome.Attempt != nil {
		if err := updateLaunchAttempt(ctx, conn, job.ID, *outcome.Attempt); err != nil {
			return next, err
		}
	}
	return next, nil
}

// RecordJobSession writes outcome in one update, only while job's claim still owns the job,
// and mirrors it into job.
func (s *Store) RecordJobSession(ctx context.Context, job *Job, outcome JobSessionOutcome) error {
	if job == nil {
		return ErrInvalidInput
	}
	if sets, _, _ := sessionUpdate(job, outcome); len(sets) == 0 && outcome.Attempt == nil {
		return nil
	}
	var next Job
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		var err error
		next, err = applySessionOutcome(ctx, conn, job, outcome)
		return err
	})
	if err == nil {
		*job = next
	}
	return err
}

// LatestChainLineageJob returns the newest done job of the run whose step is one of steps,
// or ErrNotFound.
func (s *Store) LatestChainLineageJob(ctx context.Context, runID string, steps ...string) (*Job, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT cs.step, j.id FROM chain_steps cs JOIN jobs j ON j.id = cs.job_id
		WHERE cs.run_id = ? AND j.status = 'done' ORDER BY cs.seq DESC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var step string
		var id int64
		if err := rows.Scan(&step, &id); err != nil {
			return nil, err
		}
		if slices.Contains(steps, step) {
			if err := rows.Close(); err != nil {
				return nil, err
			}
			job, err := queryJobByID(ctx, s.readDB, id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrNotFound
			}
			return job, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, ErrNotFound
}

// ReviewerStep reports whether job is a review or design_review step of a chain run.
func (s *Store) ReviewerStep(ctx context.Context, job *Job) (bool, error) {
	if job == nil || job.ChainRunID == "" {
		return false, nil
	}
	step, err := queryChainStep(ctx, s.readDB, job.ChainRunID, job.ChainSeq)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return IsReviewerStepName(step.Step), nil
}

// IsReviewerStepName reports whether a chain step name is a reviewer's.
func IsReviewerStepName(step string) bool {
	return step == ChainStepReview || step == ChainStepDesignReview
}

// FreshOnlyStep reports whether job must start a fresh session: reviewers must not see the
// implementer's conversation (Issue #177). A reviewer resumes only the session the Chain
// Driver handed on from its own earlier round (Issue #207).
func (s *Store) FreshOnlyStep(ctx context.Context, job *Job) (bool, error) {
	reviewer, err := s.ReviewerStep(ctx, job)
	return reviewer && job.SessionSource != SessionSourceInherited, err
}
