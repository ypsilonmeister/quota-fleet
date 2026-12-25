package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const chainRunColumns = `
	id, request_id, owner, title, scope, definition_json, definition_hash, definition_version,
	status, current_seq, revision, round, max_rounds, max_steps, stop_reason, stop_detail,
	next_check_at, check_failures, created_at, updated_at, publish_repo_id,
	resumed_from_run_id, resumed_from_seq, resume_request_hash, workspace_key, state_target_key, selection_json, worktree_allocation_id,
	integration_entry_id
`

const chainStepColumns = `
	run_id, seq, step, round, request_id, job_id, held_id, verdict_nonce,
	decided_from_seq, decided_branch, created_at, kind
`

func scanChainRun(s rowScanner) (*ChainRun, error) {
	var (
		r         ChainRun
		status    string
		nextCheck sql.NullString
		createdAt string
		updatedAt string
	)
	if err := s.Scan(&r.ID, &r.RequestID, &r.Owner, &r.Title, &r.Scope, &r.DefinitionJSON, &r.DefinitionHash,
		&r.DefinitionVersion, &status, &r.CurrentSeq, &r.Revision, &r.Round, &r.MaxRounds, &r.MaxSteps,
		&r.StopReason, &r.StopDetail, &nextCheck, &r.CheckFailures, &createdAt, &updatedAt, &r.PublishRepoID,
		&r.ResumedFromRunID, &r.ResumedFromSeq, &r.ResumeRequestHash, &r.WorkspaceKey, &r.StateTargetKey, &r.SelectionJSON, &r.WorktreeAllocationID, &r.IntegrationEntryID); err != nil {
		return nil, err
	}
	r.Status = ChainRunStatus(status)
	if nextCheck.Valid {
		t, err := parseTime(nextCheck.String)
		if err != nil {
			return nil, fmt.Errorf("parse next_check_at: %w", err)
		}
		r.NextCheckAt = &t
	}
	var err error
	if r.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, fmt.Errorf("parse chain created_at: %w", err)
	}
	if r.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, fmt.Errorf("parse chain updated_at: %w", err)
	}
	return &r, nil
}

func scanChainStep(s rowScanner) (*ChainStep, error) {
	var (
		st        ChainStep
		jobID     sql.NullInt64
		heldID    sql.NullString
		fromSeq   sql.NullInt64
		createdAt string
	)
	if err := s.Scan(&st.RunID, &st.Seq, &st.Step, &st.Round, &st.RequestID, &jobID, &heldID,
		&st.VerdictNonce, &fromSeq, &st.DecidedBranch, &createdAt, &st.Kind); err != nil {
		return nil, err
	}
	if jobID.Valid {
		v := jobID.Int64
		st.JobID = &v
	}
	st.HeldID = heldID.String
	if fromSeq.Valid {
		v := int(fromSeq.Int64)
		st.DecidedFromSeq = &v
	}
	t, err := parseTime(createdAt)
	if err != nil {
		return nil, fmt.Errorf("parse chain step created_at: %w", err)
	}
	st.CreatedAt = t
	return &st, nil
}

func queryChainRun(ctx context.Context, q queryRower, runID string) (*ChainRun, error) {
	r, err := scanChainRun(q.QueryRowContext(ctx, `SELECT `+chainRunColumns+` FROM chain_runs WHERE id = ?`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: chain run %s", ErrNotFound, runID)
	}
	return r, err
}

func queryChainRunByRequestID(ctx context.Context, q queryRower, requestID string) (*ChainRun, error) {
	r, err := scanChainRun(q.QueryRowContext(ctx, `SELECT `+chainRunColumns+` FROM chain_runs WHERE request_id = ?`, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func queryChainStep(ctx context.Context, q queryRower, runID string, seq int) (*ChainStep, error) {
	st, err := scanChainStep(q.QueryRowContext(ctx, `SELECT `+chainStepColumns+` FROM chain_steps WHERE run_id = ? AND seq = ?`, runID, seq))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return st, err
}

const chainArtifactColumns = `job_id, run_id, seq, status, verdict, reviewed_commit, raw_sha256, reason, captured_at, repo, pr, unresolved_findings_json, finding_ids_json,
	COALESCE((SELECT p.state FROM chain_approvals p WHERE p.run_id = chain_artifacts.run_id AND p.seq = chain_artifacts.seq), '')`

func queryChainArtifact(ctx context.Context, q queryRower, jobID int64) (*ChainArtifact, error) {
	a, err := scanChainArtifact(q.QueryRowContext(ctx, `SELECT `+chainArtifactColumns+` FROM chain_artifacts WHERE job_id = ?`, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

func scanChainArtifact(row rowScanner) (*ChainArtifact, error) {
	var (
		a          ChainArtifact
		findings   sql.NullString
		findingIDs sql.NullString
		capturedAt string
	)
	err := row.Scan(&a.JobID, &a.RunID, &a.Seq, &a.Status, &a.Verdict, &a.ReviewedCommit, &a.RawSHA256, &a.Reason, &capturedAt, &a.Repo, &a.PR, &findings, &findingIDs, &a.ApprovalState)
	if err != nil {
		return nil, err
	}
	if findings.Valid && json.Valid([]byte(findings.String)) {
		a.UnresolvedFindings = json.RawMessage(findings.String)
	}
	if findingIDs.Valid && json.Valid([]byte(findingIDs.String)) {
		a.FindingIDs = json.RawMessage(findingIDs.String)
	}
	if a.CapturedAt, err = parseTime(capturedAt); err != nil {
		return nil, fmt.Errorf("parse captured_at: %w", err)
	}
	return &a, nil
}

// loadChainSnapshot reads the run, its current step and the step's entity through q (the
// read pool outside a transaction, the write connection inside one).
func loadChainSnapshot(ctx context.Context, q queryRower, runID string) (*ChainSnapshot, error) {
	run, err := queryChainRun(ctx, q, runID)
	if err != nil {
		return nil, err
	}
	snap := &ChainSnapshot{Run: run}
	step, err := queryChainStep(ctx, q, runID, run.CurrentSeq)
	if errors.Is(err, ErrNotFound) {
		return snap, nil
	}
	if err != nil {
		return nil, err
	}
	snap.Step = step
	if run.DefinitionVersion == 2 {
		snap.Target, err = queryChainTarget(ctx, q, run.ID)
		if err != nil {
			return nil, err
		}
	}
	if run.DefinitionVersion == 2 {
		snap.StateHead, err = queryChainStateHead(ctx, q, run.ID, run.CurrentSeq)
		if err != nil {
			return nil, err
		}
	} else {
		snap.StateTarget, err = queryChainStateTarget(ctx, q, run.ID)
		if err != nil {
			return nil, err
		}
	}
	resumedFirstRound := run.ResumedFromRunID != "" && step.Round == 1
	if run.DefinitionVersion == 2 && (step.Step == ChainStepFix || (step.Step == ChainStepReview && (step.Round > 1 || resumedFirstRound))) {
		snap.PrevReview, err = loadPreviousReview(ctx, q, step)
		if err != nil {
			return nil, err
		}
		// The first round of a resumed run has no earlier review of its own.
		if snap.PrevReview == nil && resumedFirstRound {
			if snap.PrevReview, err = loadResumePriorReview(ctx, q, run.ID); err != nil {
				return nil, err
			}
		}
	}
	if run.DefinitionVersion == 2 && step.Step == ChainStepFix && step.JobID != nil {
		if err := loadChainFixEvidence(ctx, q, snap); err != nil {
			return nil, err
		}
	}
	if err := loadChainConvergence(ctx, q, snap); err != nil {
		return nil, err
	}
	if step.Kind == ChainKindPublish {
		snap.Publish, err = queryChainPublish(ctx, q, run.ID, step.Seq)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	if snap.Publish != nil && snap.Publish.ReviewSeq == step.Seq-1 {
		review, err := queryChainStep(ctx, q, runID, snap.Publish.ReviewSeq)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		if review != nil && review.Step == ChainStepReview && review.Round == step.Round && review.JobID != nil {
			snap.Artifact, err = queryChainArtifact(ctx, q, *review.JobID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
	}
	approvalSeq := step.Seq
	if snap.Publish != nil {
		approvalSeq = snap.Publish.ReviewSeq
	}
	if snap.Approval, err = queryChainApproval(ctx, q, runID, approvalSeq); err != nil {
		return nil, err
	}
	if step.JobID != nil {
		job, err := queryJobByID(ctx, q, *step.JobID)
		switch {
		case errors.Is(err, ErrNotFound):
			snap.JobMissing = true
		case err != nil:
			return nil, err
		default:
			snap.Job = job
			if job.Status == StatusCancelled {
				pre, err := queryJobPreconditions(ctx, q, job.ID)
				if err != nil {
					return nil, err
				}
				if pre != nil && pre.State == PreconditionStale {
					snap.StaleCode, snap.StaleReason = pre.Code, string(pre.Reason)
				}
			}
			art, err := queryChainArtifact(ctx, q, job.ID)
			switch {
			case errors.Is(err, ErrNotFound):
			case err != nil:
				return nil, err
			default:
				snap.Artifact = art
			}
		}
	}
	if step.HeldID != "" {
		// Also read for a step that already has its job, so that OwnershipProblem can
		// check that the hold points at the same job.
		held, err := queryHeldJobByID(ctx, q, step.HeldID)
		switch {
		case errors.Is(err, ErrNotFound):
			snap.HeldMissing = true
		case err != nil:
			return nil, err
		default:
			snap.Held = held
		}
		if step.JobID == nil && snap.Held != nil && snap.Held.Status == HeldStatusReleased && snap.Held.ReleasedJobID != nil {
			job, err := queryJobByID(ctx, q, *snap.Held.ReleasedJobID)
			switch {
			case errors.Is(err, ErrNotFound):
				snap.ReleasedJobMissing = true
			case err != nil:
				return nil, err
			default:
				snap.ReleasedJob = job
			}
		}
	}
	return snap, nil
}

// LoadChainSnapshot returns the branch function's input for one run.
func (s *Store) LoadChainSnapshot(ctx context.Context, runID string) (*ChainSnapshot, error) {
	return loadChainSnapshot(ctx, s.readDB, runID)
}

// GetChainRun returns a run by ID.
func (s *Store) GetChainRun(ctx context.Context, runID string) (*ChainRun, error) {
	return queryChainRun(ctx, s.readDB, strings.TrimSpace(runID))
}

// GetChainRunByRequestID returns a run by its registration request_id.
func (s *Store) GetChainRunByRequestID(ctx context.Context, requestID string) (*ChainRun, error) {
	return queryChainRunByRequestID(ctx, s.readDB, strings.TrimSpace(requestID))
}

// GetChainStep returns one step of a run.
func (s *Store) GetChainStep(ctx context.Context, runID string, seq int) (*ChainStep, error) {
	return queryChainStep(ctx, s.readDB, runID, seq)
}

// A fix points to the review that requested it. A re-review points to that fix.
func loadPreviousReview(ctx context.Context, q queryRower, step *ChainStep) (*ChainArtifact, error) {
	fix := step
	if step.Step == ChainStepReview {
		if step.DecidedFromSeq == nil || *step.DecidedFromSeq != step.Seq-1 {
			return nil, nil
		}
		var err error
		fix, err = queryChainStep(ctx, q, step.RunID, *step.DecidedFromSeq)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if fix.Step != ChainStepFix || fix.Round != step.Round || fix.DecidedFromSeq == nil || *fix.DecidedFromSeq != fix.Seq-1 {
		return nil, nil
	}
	review, err := queryChainStep(ctx, q, step.RunID, *fix.DecidedFromSeq)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if review.Step != ChainStepReview || review.Round != step.Round-1 || review.JobID == nil {
		return nil, nil
	}
	a, err := queryChainArtifact(ctx, q, *review.JobID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if a.RunID != step.RunID || a.Seq != review.Seq || a.Status != ChainArtifactCaptured {
		return nil, nil
	}
	return a, nil
}

// GetChainArtifact returns the captured verdict of a review job.
func (s *Store) GetChainArtifact(ctx context.Context, jobID int64) (*ChainArtifact, error) {
	return queryChainArtifact(ctx, s.readDB, jobID)
}

// ListChainSteps returns every step of a run in seq order.
func (s *Store) ListChainSteps(ctx context.Context, runID string) ([]*ChainStep, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT `+chainStepColumns+` FROM chain_steps WHERE run_id = ? ORDER BY seq ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ChainStep
	for rows.Next() {
		st, err := scanChainStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ListRunningChainRunsAfter returns up to limit running runs ordered by (created_at, id)
// strictly after the given key (empty key = from the start). The sweep walks every page.
func (s *Store) ListRunningChainRunsAfter(ctx context.Context, afterCreated time.Time, afterID string, limit int) ([]*ChainRun, error) {
	if limit <= 0 || limit > MaxListLimit {
		limit = MaxListLimit
	}
	q := `SELECT ` + chainRunColumns + ` FROM chain_runs WHERE status = 'running'`
	var args []any
	if afterID != "" {
		ts := formatTime(afterCreated)
		q += ` AND (created_at > ? OR (created_at = ? AND id > ?))`
		args = append(args, ts, ts, afterID)
	}
	q += ` ORDER BY created_at ASC, id ASC LIMIT ?`
	args = append(args, limit)
	rows, err := s.readDB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ChainRun
	for rows.Next() {
		r, err := scanChainRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CountChainRunsByStatus returns the number of runs per status.
func (s *Store) CountChainRunsByStatus(ctx context.Context) (map[ChainRunStatus]int64, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT status, COUNT(*) FROM chain_runs GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[ChainRunStatus]int64{}
	for rows.Next() {
		var (
			st string
			n  int64
		)
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[ChainRunStatus(st)] = n
	}
	return out, rows.Err()
}
