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

// Chain run persistence (docs/22, Issue #26).
//
// Every state change of a run happens inside one BEGIN IMMEDIATE transaction that also
// writes the step history, the job or hold of a new step and the notification row of a
// stop. Writers are serialized (F17), so a check followed by an insert inside the
// transaction cannot be interleaved with another writer.

// ErrChainManaged is returned for generic operations a chain-managed job does not allow
// (POST /jobs/{id}/requeue, docs/22 §5.3).
var ErrChainManaged = errors.New("chain-managed job; register a new chain run")

const chainStepsDDL = `CREATE TABLE IF NOT EXISTS chain_steps (
    run_id TEXT NOT NULL REFERENCES chain_runs(id),
    seq INTEGER NOT NULL,
    step TEXT NOT NULL CHECK(step IN ('design','design_review','design_fix','implement','review','fix','publish','resolve')),
    round INTEGER NOT NULL,
    request_id TEXT NOT NULL UNIQUE,
    job_id INTEGER NULL REFERENCES jobs(id),
    held_id TEXT NULL REFERENCES held_jobs(id),
    verdict_nonce TEXT NOT NULL DEFAULT '',
    decided_from_seq INTEGER NULL,
    decided_branch TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT 'job' CHECK(kind IN ('job','gh_pr_ready')),
    PRIMARY KEY (run_id, seq)
);`

const chainSchemaSQL = `
CREATE TABLE IF NOT EXISTS chain_runs (
    id TEXT PRIMARY KEY,
    request_id TEXT NOT NULL UNIQUE,
    owner TEXT NOT NULL,
    title TEXT NOT NULL,
    scope TEXT NOT NULL DEFAULT '',
    definition_json TEXT NOT NULL,
    definition_hash TEXT NOT NULL,
    definition_version INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('running','completed','stopped','cancelled')),
    current_seq INTEGER NOT NULL,
    revision INTEGER NOT NULL,
    round INTEGER NOT NULL,
    max_rounds INTEGER NOT NULL,
    max_steps INTEGER NOT NULL,
    stop_reason TEXT NOT NULL DEFAULT '',
    stop_detail TEXT NOT NULL DEFAULT '',
    next_check_at TEXT NULL,
    check_failures INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_chain_runs_status_created ON chain_runs(status, created_at, id);

` + chainStepsDDL + `

CREATE TABLE IF NOT EXISTS chain_artifacts (
    job_id INTEGER PRIMARY KEY REFERENCES jobs(id),
    run_id TEXT NOT NULL,
    seq INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('captured','missing','invalid','unavailable')),
    verdict TEXT NOT NULL DEFAULT '',
    reviewed_commit TEXT NOT NULL DEFAULT '',
    raw_sha256 TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    captured_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS chain_approvals (
    run_id TEXT NOT NULL REFERENCES chain_runs(id),
    seq INTEGER NOT NULL,
    gate TEXT NOT NULL CHECK(gate IN ('design_approval','publish_approval')),
    state TEXT NOT NULL CHECK(state IN ('pending','approved','rejected','cancelled')),
    verdict_hash TEXT NOT NULL,
    reviewed_commit TEXT NOT NULL DEFAULT '',
    comment TEXT NOT NULL DEFAULT '',
    decided_by TEXT NOT NULL DEFAULT '',
    requested_at TEXT NOT NULL,
    decided_at TEXT NULL,
    PRIMARY KEY (run_id, seq)
);

CREATE TABLE IF NOT EXISTS chain_notifications (
    run_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('chain_stopped','chain_stalled','chain_completed','chain_publish_cancel_outcome','chain_cancelled','chain_approval_requested')),
    payload_json TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    next_attempt_at TEXT NULL,
    sent_at TEXT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (run_id, revision, kind)
);

CREATE INDEX IF NOT EXISTS idx_chain_notifications_pending
    ON chain_notifications(sent_at, next_attempt_at)
    WHERE sent_at IS NULL;
`

// MetaKeyChainDriverLastSweep is the meta key the Chain Driver writes after every sweep.
const MetaKeyChainDriverLastSweep = "chain_driver_last_sweep_at"

// ensureChainColumns adds the chain columns to jobs, creates the chain tables and checks
// that no request_id outside a chain run uses the reserved prefix (docs/22 §4.2).
func ensureChainColumns(ctx context.Context, db *sql.DB) error {
	if err := ensureJobsColumn(ctx, db, "chain_run_id", `ALTER TABLE jobs ADD COLUMN chain_run_id TEXT NULL`); err != nil {
		return err
	}
	if err := ensureJobsColumn(ctx, db, "chain_seq", `ALTER TABLE jobs ADD COLUMN chain_seq INTEGER NULL`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, chainSchemaSQL); err != nil {
		return err
	}
	if err := migrateChainPublish(ctx, db); err != nil {
		return err
	}
	if err := migrateChainDesignSteps(ctx, db); err != nil {
		return err
	}
	if err := migrateChainResume(ctx, db); err != nil {
		return err
	}
	if err := migrateChainFixNoChange(ctx, db); err != nil {
		return err
	}
	if err := ensureTableColumn(ctx, db, "chain_runs", "selection_json", `ALTER TABLE chain_runs ADD COLUMN selection_json TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := migrateSecretScan(ctx, db); err != nil {
		return err
	}
	if err := migrateChainConvergence(ctx, db); err != nil {
		return err
	}
	if err := migrateIntegration(ctx, db); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_jobs_chain_run ON jobs(chain_run_id, chain_seq)`); err != nil {
		return err
	}
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs WHERE substr(request_id, 1, 6) = 'chain:' AND chain_run_id IS NULL`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d existing jobs use the reserved request_id prefix %q; rename them before upgrading (docs/22 §4.2)", n, ReservedRequestIDPrefix)
	}
	// Last, so that no table rebuild above drops them.
	if _, err := db.ExecContext(ctx, chainApprovalTriggers); err != nil {
		return fmt.Errorf("create chain approval triggers: %w", err)
	}
	return nil
}

// ensureHeldChainPrefixFree is the held_jobs half of the prefix check; it runs after the
// held_jobs columns exist.
func ensureHeldChainPrefixFree(ctx context.Context, db *sql.DB) error {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM held_jobs WHERE substr(request_id, 1, 6) = 'chain:' AND chain_run_id IS NULL`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d existing held jobs use the reserved request_id prefix %q; rename them before upgrading (docs/22 §4.2)", n, ReservedRequestIDPrefix)
	}
	_, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_held_jobs_chain_run ON held_jobs(chain_run_id, status)`)
	return err
}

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

// ListChainRunsPage lists runs newest first; the cursor is "<created_at>|<id>".
func (s *Store) ListChainRunsPage(ctx context.Context, f ListChainRunsFilter) (*ListChainRunsPage, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	load := listChainRunsPage
	if f.IncludeCurrentStep {
		load = s.listChainRunsWithCurrentSteps
	}
	page, err := load(ctx, tx, f)
	if err != nil {
		return nil, err
	}
	page.Decisions, err = loadChainDecisions(ctx, tx, page.Runs)
	if err != nil {
		return nil, err
	}
	page.Approvals, err = loadPendingApprovals(ctx, tx, page.Runs)
	if err != nil {
		return nil, err
	}
	return page, tx.Commit()
}

func (s *Store) listChainRunsWithCurrentSteps(ctx context.Context, db hostGateReader, f ListChainRunsFilter) (*ListChainRunsPage, error) {
	page, err := listChainRunsPage(ctx, db, f)
	if err != nil {
		return nil, err
	}
	page.CurrentSteps, err = s.loadCurrentChainSteps(ctx, db, page.Runs)
	return page, err
}

func listChainRunsPage(ctx context.Context, db hostGateReader, f ListChainRunsFilter) (*ListChainRunsPage, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	var (
		conds []string
		args  []any
	)
	if f.Status != "" {
		if !f.Status.Valid() {
			return nil, fmt.Errorf("%w: invalid chain status %q", ErrInvalidInput, f.Status)
		}
		conds = append(conds, "status = ?")
		args = append(args, string(f.Status))
	}
	if f.AwaitingApproval {
		conds = append(conds, "status = 'running' AND EXISTS (SELECT 1 FROM chain_approvals p WHERE p.run_id = chain_runs.id AND p.state = 'pending')")
	}
	scope := f.Scope
	if !f.IncludeCurrentStep {
		scope = strings.TrimSpace(scope)
	}
	if scope != "" {
		conds = append(conds, "scope = ?")
		args = append(args, scope)
	}
	if c := strings.TrimSpace(f.Cursor); c != "" {
		ts, id, err := parseCompositeTimeStringCursor(c)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid cursor %q: %v", ErrInvalidInput, c, err)
		}
		conds = append(conds, "(created_at < ? OR (created_at = ? AND id < ?))")
		args = append(args, ts, ts, id)
	}
	q := `SELECT ` + chainRunColumns + ` FROM chain_runs`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []*ChainRun
	for rows.Next() {
		r, err := scanChainRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page := &ListChainRunsPage{}
	if len(runs) > limit {
		page.HasMore = true
		runs = runs[:limit]
	}
	page.Runs = runs
	if page.HasMore {
		last := runs[len(runs)-1]
		page.NextCursor = formatCompositeTimeStringCursor(last.CreatedAt, last.ID)
	}
	return page, nil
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

// --- writes ---

// insertChainStepTx writes the jobs or held_jobs row of a new step plus its chain_steps
// row and gate decision. The request_id chain:<run>:<seq> is checked against both tables
// first (F12): the two UNIQUE constraints are separate, so a single INSERT would not see
// a row in the other table.
func (s *Store) insertChainStepTx(
	ctx context.Context,
	conn *sql.Conn,
	changes *[]statusChange,
	run *ChainRun,
	seq int,
	stepName string,
	round int,
	parentJobID *int64,
	fromSeq *int,
	branch string,
	w ChainStepWrite,
	nowStr string,
) (jobID int64, heldID string, err error) {
	reqID := ChainStepRequestID(run.ID, seq)
	if _, err := queryJobByRequestID(ctx, conn, reqID); err == nil {
		return 0, "", fmt.Errorf("%w: a job already uses this request_id", ErrConflict)
	} else if !errors.Is(err, ErrNotFound) {
		return 0, "", err
	}
	if _, err := queryHeldJobByRequestID(ctx, conn, reqID); err == nil {
		return 0, "", fmt.Errorf("%w: a held job already uses this request_id", ErrConflict)
	} else if !errors.Is(err, ErrNotFound) {
		return 0, "", err
	}

	if w.Publish != nil {
		if run.DefinitionVersion != 2 || stepName != ChainStepPublish || fromSeq == nil {
			return 0, "", ErrInvalidInput
		}
		return 0, "", insertChainPublishTx(ctx, conn, run, seq, round, *fromSeq, w.Publish, nowStr)
	}
	p := w.Params
	p.RequestID = reqID
	p.ParentID = parentJobID
	p.Draft = false
	if strings.TrimSpace(p.Title) == "" {
		return 0, "", fmt.Errorf("%w: step title must not be empty", ErrInvalidInput)
	}
	effort := strings.TrimSpace(p.Effort)
	if err := ValidateEffort(p.Agent, effort); err != nil {
		return 0, "", err
	}
	p.Effort = effort

	var (
		jobArg  any
		heldArg any
	)
	if w.Hold {
		if err := conn.QueryRowContext(ctx, `SELECT worktree_allocation_id FROM chain_runs WHERE id = ?`, run.ID).Scan(&p.WorktreeAllocationID); err != nil {
			return 0, "", err
		}
		altJSON, err := encodeAltPools(w.HoldAltPools)
		if err != nil {
			return 0, "", fmt.Errorf("%w: encode alt_pools: %v", ErrInvalidInput, err)
		}
		payloadBytes, err := json.Marshal(p)
		if err != nil {
			return 0, "", fmt.Errorf("%w: encode payload: %v", ErrInvalidInput, err)
		}
		heldID, err = insertHeldTx(ctx, conn, reqID, HoldJobParams{
			Pool:            w.HoldPool,
			Reason:          w.HoldReason,
			SnapshotSummary: w.HoldSnapshotSummary,
		}, altJSON, string(payloadBytes), run.ID, seq)
		if err != nil {
			return 0, "", err
		}
		if p.WorktreeAllocationID != "" {
			if _, err := conn.ExecContext(ctx, `UPDATE held_jobs SET worktree_allocation_id = ? WHERE id = ?`, p.WorktreeAllocationID, heldID); err != nil {
				return 0, "", err
			}
		}
		heldArg = heldID
	} else {
		altJSON, err := encodeAltPools(p.AltPools)
		if err != nil {
			return 0, "", fmt.Errorf("%w: encode alt_pools: %v", ErrInvalidInput, err)
		}
		wtJSON, err := encodeWorktreeSpec(p.WorktreeSpec)
		if err != nil {
			return 0, "", fmt.Errorf("%w: encode worktree_spec: %v", ErrInvalidInput, err)
		}
		job, err := s.insertJobTx(ctx, conn, changes, p, altJSON, wtJSON, effort, run.ID, seq)
		if err != nil {
			return 0, "", err
		}
		jobID = job.ID
		jobArg = jobID
	}

	var fromArg any
	if fromSeq != nil {
		fromArg = *fromSeq
	}
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO chain_steps (run_id, seq, step, round, request_id, job_id, held_id, verdict_nonce,
			decided_from_seq, decided_branch, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, run.ID, seq, stepName, round, reqID, jobArg, heldArg, w.VerdictNonce, fromArg, branch, nowStr); err != nil {
		return 0, "", err
	}

	if w.Gate != nil {
		d := *w.Gate
		d.JobID = jobID
		d.HeldID = heldID
		d.Held = w.Hold
		if err := insertGateDecisionTx(ctx, conn, d); err != nil {
			return 0, "", err
		}
	}
	return jobID, heldID, nil
}

// CreateChainRun registers a run and its first step (seq 1) in one transaction
// (docs/22 §4.3, last row of the counterexample table). When request_id already exists
// with the same definition_hash and owner, the existing run is returned with
// created=false; otherwise ErrConflict.
func (s *Store) CreateChainRun(ctx context.Context, p CreateChainRunParams) (*ChainRun, bool, error) {
	reqID := strings.TrimSpace(p.RequestID)
	if reqID == "" {
		return nil, false, fmt.Errorf("%w: request_id must not be empty", ErrInvalidInput)
	}
	if strings.TrimSpace(p.Title) == "" {
		return nil, false, fmt.Errorf("%w: title must not be empty", ErrInvalidInput)
	}
	if p.MaxRounds <= 0 || p.MaxSteps <= 0 {
		return nil, false, fmt.Errorf("%w: max_rounds and max_steps must be positive", ErrInvalidInput)
	}
	runID := strings.TrimSpace(p.RunID)
	if runID == "" {
		id, err := newUUIDv4()
		if err != nil {
			return nil, false, err
		}
		runID = id
	}

	var (
		out     *ChainRun
		created bool
	)
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		existing, err := queryChainRunByRequestID(ctx, conn, reqID)
		if err == nil {
			// A resumed run shares the request_id namespace but is never a resend of POST /chains.
			if existing.ResumedFromRunID != "" || existing.DefinitionHash != p.DefinitionHash || existing.Owner != p.Owner || existing.DefinitionVersion != p.DefinitionVersion {
				out = existing
				return fmt.Errorf("%w: this request_id is already registered with a different definition or owner (run %s)", ErrConflict, existing.ID)
			}
			out = existing
			created = false
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if IsIntegrationRequestID(reqID) {
			return fmt.Errorf("%w: request_id must not use the reserved %q prefix", ErrInvalidInput, IntegrationRequestIDPrefix)
		}
		// The other half of CreateResumedChainRun's workspace check: a resumed run verified
		// its checkout, so nothing else may start in it while it runs (docs/22 §15).
		if p.WorkspaceKey != "" {
			var active string
			err := conn.QueryRowContext(ctx, `SELECT id FROM chain_runs WHERE workspace_key = ? AND status = 'running' AND (resumed_from_run_id != '' OR integration_entry_id != 0) LIMIT 1`, p.WorkspaceKey).Scan(&active)
			if err == nil {
				return fmt.Errorf("%w: workspace_in_use: resumed or integration chain run %s is running in this workspace", ErrConflict, active)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		key, err := chainStateTargetKey(p.DefinitionVersion, p.DefinitionJSON)
		if err != nil {
			return err
		}
		nowStr := formatTime(time.Now().UTC())
		// The allocation row, the run and its first step commit together (docs/28).
		first := p.First
		allocID := ""
		if p.Worktree != nil {
			alloc := *p.Worktree
			if err := s.insertAllocationTx(ctx, conn, &alloc); err != nil {
				return err
			}
			allocID = alloc.ID
		} else {
			bound := first.Params
			bound.WorktreeAllocationID = ""
			if err := s.bindExplicitWorkdirTx(ctx, conn, &bound); err != nil {
				return err
			}
			allocID = bound.WorktreeAllocationID
		}
		first.Params.WorktreeAllocationID = allocID
		run := &ChainRun{ID: runID, Owner: p.Owner, DefinitionVersion: p.DefinitionVersion, DefinitionJSON: p.DefinitionJSON, StateTargetKey: key}
		if key != "" {
			if err := verifyStepStateChecks(&ChainSnapshot{Run: run}, p.FirstStep, first.Params); err != nil {
				return err
			}
		}
		if err := verifyStepPreconditions(&ChainSnapshot{Run: run}, p.FirstStep, p.First.Params); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO chain_runs (
				id, request_id, owner, title, scope, definition_json, definition_hash, definition_version,
				status, current_seq, revision, round, max_rounds, max_steps, stop_reason, stop_detail,
				next_check_at, check_failures, created_at, updated_at, publish_repo_id, workspace_key, state_target_key, selection_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'running', 1, 1, 0, ?, ?, '', '', NULL, 0, ?, ?, ?, ?, ?, ?)
		`, runID, reqID, p.Owner, strings.TrimSpace(p.Title), strings.TrimSpace(p.Scope), p.DefinitionJSON,
			p.DefinitionHash, p.DefinitionVersion, p.MaxRounds, p.MaxSteps, nowStr, nowStr, p.PublishRepoID, p.WorkspaceKey, key, p.SelectionJSON); err != nil {
			return classifyChainStateTargetConflict(err)
		}
		if allocID != "" {
			if _, err := conn.ExecContext(ctx, `UPDATE chain_runs SET worktree_allocation_id = ? WHERE id = ?`, allocID, runID); err != nil {
				return err
			}
		}
		if _, _, err := s.insertChainStepTx(ctx, conn, changes, run, 1, p.FirstStep, 0, nil, nil, ChainBranchStart, first, nowStr); err != nil {
			return err
		}
		if err := registerPredictedPathsTx(ctx, conn, runID, p.PublishRepoID, p.DefinitionJSON, nowStr); err != nil {
			return err
		}
		if err := s.fault(ChainFaultCreateAfterStep); err != nil {
			return err
		}
		r, err := queryChainRun(ctx, conn, runID)
		if err != nil {
			return err
		}
		out = r
		created = true
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrConflict) && out != nil {
			return out, false, err
		}
		return nil, false, err
	}
	return out, created, nil
}

// chainStopPayload is the JSON body of chain notifications.
type chainStopPayload struct {
	Outcome        string           `json:"outcome"`
	DecisionAtStop string           `json:"decision_at_stop,omitempty"`
	RoundLimit     *ChainRoundLimit `json:"round_limit,omitempty"`
	SecretScan     *ChainSecretScan `json:"secret_scan,omitempty"`
	RunningJobID   *int64           `json:"running_job_id,omitempty"`
	PublishMayRun  *bool            `json:"publish_may_run,omitempty"`
	RunID          string           `json:"run_id"`
	Title          string           `json:"title"`
	Scope          string           `json:"scope,omitempty"`
	Status         string           `json:"status"`
	StopReason     string           `json:"stop_reason,omitempty"`
	StopDetail     string           `json:"stop_detail,omitempty"`
	Seq            int              `json:"seq"`
	Step           string           `json:"step,omitempty"`
	Round          int              `json:"round"`
	JobID          int64            `json:"job_id,omitempty"`
	HeldID         string           `json:"held_id,omitempty"`
	Verdict        string           `json:"verdict,omitempty"`
	// Approval is set on chain_approval_requested.
	Approval *chainApprovalPayload `json:"approval,omitempty"`
}

func newChainPayload(snap *ChainSnapshot, status ChainRunStatus, reason, detail string) chainStopPayload {
	p := chainStopPayload{
		RunID:      snap.Run.ID,
		Title:      snap.Run.Title,
		Scope:      snap.Run.Scope,
		Status:     string(status),
		Outcome:    ChainOutcome(status, reason),
		StopReason: reason,
		StopDetail: detail,
		Seq:        snap.Run.CurrentSeq,
		Round:      snap.Run.Round,
	}
	if snap.Step != nil {
		p.Step = snap.Step.Step
		if snap.Step.JobID != nil {
			p.JobID = *snap.Step.JobID
		}
		p.HeldID = snap.Step.HeldID
	}
	if snap.Artifact != nil {
		p.Verdict = snap.Artifact.Verdict
	}
	return p
}

func (p chainStopPayload) json() string {
	b, _ := json.Marshal(p)
	return string(b)
}

func buildChainPayload(snap *ChainSnapshot, status ChainRunStatus, reason, detail string) string {
	return newChainPayload(snap, status, reason, detail).json()
}

func insertChainNotificationTx(ctx context.Context, conn *sql.Conn, runID string, revision int, kind, payload, nowStr string) error {
	_, err := conn.ExecContext(ctx, `
		INSERT INTO chain_notifications (run_id, revision, kind, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(run_id, revision, kind) DO NOTHING
	`, runID, revision, kind, payload, nowStr)
	return err
}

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

// CompleteWithArtifact is Complete plus the review verdict captured by Shepherd, written in
// the same transaction (docs/22 §7.1 step 4). artifact may be nil (non-review jobs).
func (s *Store) CompleteWithArtifact(ctx context.Context, jobID int64, claimToken, resultText string, artifact *ChainArtifact) (*CompleteResult, error) {
	return s.CompleteWithEvidence(ctx, jobID, claimToken, resultText, artifact, nil, nil)
}

func insertChainArtifactTx(ctx context.Context, conn *sql.Conn, jobID int64, artifact *ChainArtifact) error {
	capturedAt := artifact.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = time.Now().UTC()
	}
	if artifact.PublishTarget {
		_, err := conn.ExecContext(ctx, `INSERT INTO chain_publish_targets (run_id,seq,job_id,status,pr,raw_sha256) VALUES (?,?,?,?,?,?)`,
			artifact.RunID, artifact.Seq, jobID, artifact.Status, artifact.PR, artifact.RawSHA256)
		return err
	}
	_, err := conn.ExecContext(ctx, `
		INSERT INTO chain_artifacts (job_id, run_id, seq, status, verdict, reviewed_commit, raw_sha256, reason, captured_at, repo, pr, unresolved_findings_json, finding_ids_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, jobID, artifact.RunID, artifact.Seq, artifact.Status, artifact.Verdict, artifact.ReviewedCommit,
		artifact.RawSHA256, truncateBytes(artifact.Reason, maxHeldErrorBytes), formatTime(capturedAt), artifact.Repo, artifact.PR, sql.NullString{String: string(artifact.UnresolvedFindings), Valid: artifact.Status == ChainArtifactCaptured && len(artifact.UnresolvedFindings) > 0},
		sql.NullString{String: string(artifact.FindingIDs), Valid: artifact.Status == ChainArtifactCaptured && len(artifact.FindingIDs) > 0})
	return err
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
// is reached after the transaction already wrote rows.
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
