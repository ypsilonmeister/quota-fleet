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
	// LaunchedModel, when not nil, replaces the launch-time model record.
	LaunchedModel *string
	// Attempt, when set, updates the launch_attempts row in the same transaction.
	Attempt *LaunchAttemptResult
}

// RecordJobSession writes outcome in one update, only while job's claim still owns the job,
// and mirrors it into job.
func (s *Store) RecordJobSession(ctx context.Context, job *Job, outcome JobSessionOutcome) error {
	if job == nil {
		return ErrInvalidInput
	}
	next := *job
	var sets []string
	var args []any
	if outcome.SessionID != "" || outcome.ClearSession {
		next.SessionID, next.SessionSource = outcome.SessionID, outcome.SessionSource
		if outcome.SessionID == "" {
			next.SessionSource = ""
		}
		sets = append(sets, "session_id = ?", "session_source = ?")
		args = append(args, next.SessionID, next.SessionSource)
	}
	if outcome.LaunchedModel != nil {
		next.LaunchedModel = strings.TrimSpace(*outcome.LaunchedModel)
		sets = append(sets, "launched_model = ?")
		args = append(args, next.LaunchedModel)
	}
	if len(sets) == 0 && outcome.Attempt == nil {
		return nil
	}
	if len(sets) == 0 {
		return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			if err := verifyHostClaim(ctx, conn, job); err != nil {
				return err
			}
			return updateLaunchAttempt(ctx, conn, job.ID, *outcome.Attempt)
		})
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, formatTime(time.Now().UTC()), job.ID, job.ClaimedBy)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE jobs SET `+strings.Join(sets, ", ")+
			` WHERE id = ? AND status = 'claimed' AND claimed_by = ?`, args...); err != nil {
			return err
		}
		if outcome.Attempt != nil {
			return updateLaunchAttempt(ctx, conn, job.ID, *outcome.Attempt)
		}
		return nil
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

// FreshOnlyStep reports whether job is a chain step that always starts a fresh session:
// reviewers must not see the implementer's conversation (Issue #177).
func (s *Store) FreshOnlyStep(ctx context.Context, job *Job) (bool, error) {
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
	return step.Step == ChainStepReview || step.Step == ChainStepDesignReview, nil
}
