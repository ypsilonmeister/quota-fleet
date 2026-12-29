package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

// Resuming a stopped chain run (Issue #104). A resume never touches the source run: it
// creates a new run (seq 1) whose provenance row names the source, the verified
// checkpoint and the reused report files. All writes happen in one BEGIN IMMEDIATE
// transaction (CreateResumedChainRun).

// ChainBranchResume is chain_steps.decided_branch of the first step of a resumed run.
const ChainBranchResume = "resume"

// ChainFaultResumeAfterStep: CreateResumedChainRun wrote the run, provenance, inherited
// target and the first step; the transaction rolls back when the hook returns an error.
const ChainFaultResumeAfterStep = "resume:after-step"

const chainResumeSchema = `
CREATE TABLE IF NOT EXISTS chain_resume_provenance (
    run_id TEXT PRIMARY KEY REFERENCES chain_runs(id),
    source_run_id TEXT NOT NULL REFERENCES chain_runs(id),
    source_stopped_seq INTEGER NOT NULL,
    source_stopped_step TEXT NOT NULL,
    source_stop_reason TEXT NOT NULL,
    checkpoint_seq INTEGER NOT NULL,
    checkpoint_step TEXT NOT NULL,
    checkpoint_job_id INTEGER NULL REFERENCES jobs(id),
    entry_step TEXT NOT NULL,
    entry_reason TEXT NOT NULL,
    operator_reason TEXT NOT NULL DEFAULT '',
    verified_head_sha TEXT NOT NULL DEFAULT '',
    verified_repo TEXT NOT NULL DEFAULT '',
    verified_pr INTEGER NOT NULL DEFAULT 0,
    reused_artifacts_json TEXT NOT NULL DEFAULT '[]',
    verified_at TEXT NOT NULL,
    prior_review_job_id INTEGER NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS chain_report_digests (
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    name TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    size INTEGER NOT NULL,
    PRIMARY KEY (job_id, name)
);
CREATE INDEX IF NOT EXISTS idx_chain_resume_provenance_source ON chain_resume_provenance(source_run_id);
`

// migrateChainResume adds the Issue #104 columns, the provenance table and the unique
// index that stops two running resumes of one source. It is idempotent.
func migrateChainResume(ctx context.Context, db *sql.DB) error {
	for _, col := range []struct{ table, name, def string }{
		{"chain_runs", "resumed_from_run_id", "TEXT NOT NULL DEFAULT ''"},
		{"chain_runs", "resumed_from_seq", "INTEGER NOT NULL DEFAULT 0"},
		{"chain_runs", "resume_request_hash", "TEXT NOT NULL DEFAULT ''"},
		{"chain_runs", "workspace_key", "TEXT NOT NULL DEFAULT ''"},
		{"chain_runs", "state_target_key", "TEXT NOT NULL DEFAULT ''"},
		{"chain_publish_targets", "inherited_from_run_id", "TEXT NOT NULL DEFAULT ''"},
		{"chain_publish_targets", "inherited_from_seq", "INTEGER NOT NULL DEFAULT 0"},
		{"chain_publish_targets", "verified_at", "TEXT NOT NULL DEFAULT ''"},
		{"chain_publish_targets", "verified_head_sha", "TEXT NOT NULL DEFAULT ''"},
	} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info(?) WHERE name=?`, col.table, col.name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.ExecContext(ctx, "ALTER TABLE "+col.table+" ADD COLUMN "+col.name+" "+col.def); err != nil {
				return err
			}
		}
	}
	if _, err := db.ExecContext(ctx, chainResumeSchema); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_chain_runs_active_resume_source
		ON chain_runs(resumed_from_run_id) WHERE resumed_from_run_id != '' AND status = 'running'`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_chain_runs_workspace ON chain_runs(workspace_key, status)`); err != nil {
		return err
	}
	return backfillWorkspaceKeys(ctx, db)
}

// backfillWorkspaceKeys fills workspace_key of runs created before the column existed.
func backfillWorkspaceKeys(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id, definition_json FROM chain_runs WHERE workspace_key = ''`)
	if err != nil {
		return err
	}
	type item struct{ id, key string }
	var items []item
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var d struct {
			Workspace struct {
				Host    string `json:"host"`
				Workdir string `json:"workdir"`
			} `json:"workspace"`
		}
		if json.Unmarshal([]byte(raw), &d) != nil {
			continue
		}
		items = append(items, item{id, ChainWorkspaceKey(d.Workspace.Host, d.Workspace.Workdir)})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, it := range items {
		if _, err := db.ExecContext(ctx, `UPDATE chain_runs SET workspace_key = ? WHERE id = ?`, it.key, it.id); err != nil {
			return err
		}
	}
	return nil
}

// ChainWorkspaceKey normalizes (host, workdir) for the exclusive workspace check.
func ChainWorkspaceKey(host, workdir string) string {
	w := strings.ReplaceAll(strings.TrimSpace(workdir), `\`, "/")
	if w != "" {
		w = path.Clean(w)
	}
	return strings.TrimSpace(host) + "|" + w
}

// ChainWorkspaceActivity summarizes the chain work recorded for one workspace. Runs are
// never deleted and every status change or advance bumps a revision, so two equal values
// mean no chain run was registered or moved in between.
type ChainWorkspaceActivity struct {
	Runs        int
	Revisions   int
	ClaimedJobs int // includes the jobs a cancelled run leaves running
}

// ChainWorkspaceActivity reads the activity a resume must still see when it commits.
func (s *Store) ChainWorkspaceActivity(ctx context.Context, workspaceKey string) (ChainWorkspaceActivity, error) {
	return queryChainWorkspaceActivity(ctx, s.readDB, workspaceKey)
}

func queryChainWorkspaceActivity(ctx context.Context, q queryRower, workspaceKey string) (ChainWorkspaceActivity, error) {
	var a ChainWorkspaceActivity
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(revision), 0),
			(SELECT COUNT(*) FROM jobs j JOIN chain_runs r ON r.id = j.chain_run_id
				WHERE r.workspace_key = ? AND j.status = 'claimed')
		FROM chain_runs WHERE workspace_key = ?`, workspaceKey, workspaceKey).Scan(&a.Runs, &a.Revisions, &a.ClaimedJobs)
	return a, err
}

// ChainResumeArtifact is one report file a resume copied into the new run's directory.
type ChainResumeArtifact struct {
	SourcePath string `json:"source_path"`
	DestPath   string `json:"dest_path"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
}

// ChainReportDigest is the digest of one report file under .qf-chain/<run_id>/ as it was
// when a chain job completed. A resume reuses a report only when its bytes still match.
type ChainReportDigest struct {
	Name   string
	SHA256 string
	Size   int64
	// FindingTable lists the IDs of a review report's "## Finding IDs" section. It is only
	// used while the job is being completed and is not stored.
	FindingTable []string `json:"-"`
	// FixOutcome is what a fix report declared; it survives prepared_json.
	FixOutcome string `json:",omitempty"`
}

// CompleteWithEvidence is CompleteWithArtifact plus the report digests of a chain job,
// written in the completion transaction.
func (s *Store) CompleteWithEvidence(ctx context.Context, jobID int64, claimToken, resultText string, artifact *ChainArtifact, reports []ChainReportDigest, predicted *ChainPredictedPaths) (*CompleteResult, error) {
	if artifact == nil && len(reports) == 0 && predicted == nil {
		return s.Complete(ctx, jobID, claimToken, resultText)
	}
	return s.complete(ctx, jobID, claimToken, resultText, func(conn *sql.Conn) error {
		return insertEvidenceTx(ctx, conn, jobID, artifact, reports, predicted)
	})
}

// insertEvidenceTx writes the report digests, declared paths and artifact of a completing
// job.
func insertEvidenceTx(ctx context.Context, conn *sql.Conn, jobID int64, artifact *ChainArtifact, reports []ChainReportDigest, predicted *ChainPredictedPaths) error {
	if predicted != nil {
		if err := capturePredictedPathsTx(ctx, conn, predicted); err != nil {
			return err
		}
	}
	for _, r := range reports {
		if _, err := conn.ExecContext(ctx, `INSERT INTO chain_report_digests (job_id, name, sha256, size, fix_outcome) VALUES (?, ?, ?, ?, ?)`,
			jobID, r.Name, r.SHA256, r.Size, r.FixOutcome); err != nil {
			return err
		}
	}
	if artifact == nil {
		return nil
	}
	return insertChainArtifactTx(ctx, conn, jobID, artifact)
}

func (s *Store) chainReportDigests(ctx context.Context, jobID int64) (map[string]ChainReportDigest, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT name, sha256, size FROM chain_report_digests WHERE job_id = ?`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ChainReportDigest{}
	for rows.Next() {
		var d ChainReportDigest
		if err := rows.Scan(&d.Name, &d.SHA256, &d.Size); err != nil {
			return nil, err
		}
		out[d.Name] = d
	}
	return out, rows.Err()
}

// loadResumePriorReview returns the review verdict a resumed run carries over from its
// source lineage, or nil when there is none. A recorded but unreadable verdict is returned
// as an empty artifact so that the same-head guard fails closed.
func loadResumePriorReview(ctx context.Context, q queryRower, runID string) (*ChainArtifact, error) {
	var jobID sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT prior_review_job_id FROM chain_resume_provenance WHERE run_id = ?`, runID).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !jobID.Valid) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a, err := queryChainArtifact(ctx, q, jobID.Int64)
	if errors.Is(err, ErrNotFound) || (err == nil && a.Status != ChainArtifactCaptured) {
		return &ChainArtifact{}, nil
	}
	return a, err
}

// ChainResumeProvenance is the immutable provenance row of a resumed run.
type ChainResumeProvenance struct {
	RunID             string                `json:"run_id"`
	SourceRunID       string                `json:"source_run_id"`
	SourceStoppedSeq  int                   `json:"source_stopped_seq"`
	SourceStoppedStep string                `json:"source_stopped_step"`
	SourceStopReason  string                `json:"source_stop_reason"`
	CheckpointSeq     int                   `json:"checkpoint_seq"`
	CheckpointStep    string                `json:"checkpoint_step"`
	CheckpointJobID   *int64                `json:"checkpoint_job_id,omitempty"`
	EntryStep         string                `json:"entry_step"`
	EntryReason       string                `json:"entry_reason"`
	OperatorReason    string                `json:"operator_reason,omitempty"`
	VerifiedHeadSHA   string                `json:"verified_head_sha,omitempty"`
	VerifiedRepo      string                `json:"verified_repo,omitempty"`
	VerifiedPR        int                   `json:"verified_pr,omitempty"`
	ReusedArtifacts   []ChainResumeArtifact `json:"reused_artifacts"`
	VerifiedAt        time.Time             `json:"verified_at"`
	// PriorReviewJobID is the review job whose changes_needed verdict the new run compares
	// its first review against (same-head guard).
	PriorReviewJobID *int64 `json:"prior_review_job_id,omitempty"`
}

// ChainResumeError is a rejected resume with a stable machine code. It matches ErrConflict.
type ChainResumeError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e *ChainResumeError) Error() string { return e.Code + ": " + e.Message }

// Is makes errors.Is(err, ErrConflict) true.
func (e *ChainResumeError) Is(target error) bool { return target == ErrConflict }

func resumeConflict(code, format string, args ...any) *ChainResumeError {
	return &ChainResumeError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// CreateResumedChainRunParams is everything CreateResumedChainRun writes.
type CreateResumedChainRunParams struct {
	CreateChainRunParams
	SourceRunID string
	// ExpectedSourceRevision is the revision of the source run the plan was made on.
	ExpectedSourceRevision int
	ResumeRequestHash      string
	// ExpectedWorkspaceActivity was read before the checkout and reports were verified.
	ExpectedWorkspaceActivity ChainWorkspaceActivity
	InitialRound              int
	Provenance                ChainResumeProvenance
	// InheritTarget, when set, is recorded as the new run's frozen publish target (seq 0).
	InheritTarget *ChainPublishTarget
	// WorktreeAllocationID / WorktreeGeneration are the source run's managed worktree as
	// observed before the worker was touched; the commit re-checks them (docs/28).
	WorktreeAllocationID string
	WorktreeGeneration   int64
}

// CreateResumedChainRun creates the resumed run, its provenance, the inherited target and
// the first step (seq 1) in one transaction. An existing request_id with the same source,
// request hash and owner returns that run with created=false.
func (s *Store) CreateResumedChainRun(ctx context.Context, p CreateResumedChainRunParams) (*ChainRun, bool, error) {
	reqID := strings.TrimSpace(p.RequestID)
	if reqID == "" || strings.HasPrefix(reqID, ReservedRequestIDPrefix) || IsIntegrationRequestID(reqID) || IsRoughRequestID(reqID) {
		return nil, false, fmt.Errorf("%w: request_id must not be empty or use the %q prefix", ErrInvalidInput, ReservedRequestIDPrefix)
	}
	if p.MaxRounds <= 0 || p.MaxSteps <= 0 || p.SourceRunID == "" || p.RunID == "" || strings.TrimSpace(p.Title) == "" {
		return nil, false, fmt.Errorf("%w: incomplete resume parameters", ErrInvalidInput)
	}
	var (
		out     *ChainRun
		created bool
	)
	err := s.withJobTx(ctx, func(conn *sql.Conn, changes *[]statusChange) error {
		out, created = nil, false
		existing, err := queryChainRunByRequestID(ctx, conn, reqID)
		if err == nil {
			if existing.ResumedFromRunID != p.SourceRunID || existing.ResumeRequestHash != p.ResumeRequestHash || existing.Owner != p.Owner {
				return resumeConflict("request_id_conflict", "request_id %s is already used by another request", reqID)
			}
			out = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}

		src, err := queryChainRun(ctx, conn, p.SourceRunID)
		if err != nil {
			return err
		}
		if src.Status != ChainRunStopped || src.Revision != p.ExpectedSourceRevision {
			return resumeConflict("source_not_stopped", "source run is %s at revision %d; it changed since the plan was made", src.Status, src.Revision)
		}
		var claimed int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE chain_run_id = ? AND status = 'claimed'`, src.ID).Scan(&claimed); err != nil {
			return err
		}
		if claimed > 0 {
			return resumeConflict("source_job_still_running", "%d job(s) of the source run are still running", claimed)
		}
		var active string
		err = conn.QueryRowContext(ctx, `SELECT id FROM chain_runs WHERE resumed_from_run_id = ? AND status = 'running' LIMIT 1`, src.ID).Scan(&active)
		if err == nil {
			return &ChainResumeError{Code: "active_resumed_run_exists", Message: "a resumed run of this source is still running",
				Details: map[string]any{"run_id": active}}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if p.WorkspaceKey != "" {
			err = conn.QueryRowContext(ctx, `SELECT id FROM chain_runs WHERE workspace_key = ? AND status = 'running' LIMIT 1`, p.WorkspaceKey).Scan(&active)
			if err == nil {
				return &ChainResumeError{Code: "workspace_in_use", Message: "another running chain run uses this workspace",
					Details: map[string]any{"run_id": active}}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		// A run that started and ended during verification is no longer running but may
		// have changed the checkout.
		activity, err := queryChainWorkspaceActivity(ctx, conn, p.WorkspaceKey)
		if err != nil {
			return err
		}
		if activity.ClaimedJobs > 0 {
			return resumeConflict("workspace_in_use", "%d chain job(s) are still running in this workspace", activity.ClaimedJobs)
		}
		if activity != p.ExpectedWorkspaceActivity {
			return resumeConflict("workspace_changed", "chain activity in this workspace changed during verification; send the request again")
		}

		if src.WorktreeAllocationID != p.WorktreeAllocationID {
			return resumeConflict("workspace_changed", "the managed worktree of the source run changed; send the request again")
		}
		if p.WorktreeAllocationID != "" {
			alloc, err := queryAllocation(ctx, conn, p.WorktreeAllocationID)
			if err != nil {
				return err
			}
			if err := alloc.ResumeConflict(); err != nil {
				return err
			}
			if alloc.Generation != p.WorktreeGeneration {
				return resumeConflict("workspace_changed", "the managed worktree changed during verification; send the request again")
			}
		}
		key, err := chainStateTargetKey(p.DefinitionVersion, p.DefinitionJSON)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		nowStr := formatTime(now)
		run := &ChainRun{ID: p.RunID, DefinitionVersion: p.DefinitionVersion}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO chain_runs (
				id, request_id, owner, title, scope, definition_json, definition_hash, definition_version,
				status, current_seq, revision, round, max_rounds, max_steps, stop_reason, stop_detail,
				next_check_at, check_failures, created_at, updated_at, publish_repo_id,
				resumed_from_run_id, resumed_from_seq, resume_request_hash, workspace_key, state_target_key, selection_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'running', 1, 1, ?, ?, ?, '', '', NULL, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, p.RunID, reqID, p.Owner, strings.TrimSpace(p.Title), strings.TrimSpace(p.Scope), p.DefinitionJSON,
			p.DefinitionHash, p.DefinitionVersion, p.InitialRound, p.MaxRounds, p.MaxSteps, nowStr, nowStr, p.PublishRepoID,
			src.ID, p.Provenance.SourceStoppedSeq, p.ResumeRequestHash, p.WorkspaceKey, key, p.SelectionJSON); err != nil {
			return classifyChainStateTargetConflict(err)
		}
		if p.WorktreeAllocationID != "" {
			if _, err := conn.ExecContext(ctx, `UPDATE chain_runs SET worktree_allocation_id = ? WHERE id = ?`, p.WorktreeAllocationID, p.RunID); err != nil {
				return err
			}
		}

		pv := p.Provenance
		artifacts := pv.ReusedArtifacts
		if artifacts == nil {
			artifacts = []ChainResumeArtifact{}
		}
		artJSON, err := json.Marshal(artifacts)
		if err != nil {
			return err
		}
		var cpJob any
		if pv.CheckpointJobID != nil {
			cpJob = *pv.CheckpointJobID
		}
		var priorJob any
		if pv.PriorReviewJobID != nil {
			priorJob = *pv.PriorReviewJobID
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO chain_resume_provenance (run_id, source_run_id, source_stopped_seq, source_stopped_step, source_stop_reason,
				checkpoint_seq, checkpoint_step, checkpoint_job_id, entry_step, entry_reason, operator_reason,
				verified_head_sha, verified_repo, verified_pr, reused_artifacts_json, verified_at, prior_review_job_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, p.RunID, src.ID, pv.SourceStoppedSeq, pv.SourceStoppedStep, pv.SourceStopReason,
			pv.CheckpointSeq, pv.CheckpointStep, cpJob, pv.EntryStep, pv.EntryReason, pv.OperatorReason,
			pv.VerifiedHeadSHA, pv.VerifiedRepo, pv.VerifiedPR, string(artJSON), nowStr, priorJob); err != nil {
			return err
		}
		if err := resolveChainDecisionsTx(ctx, conn, src.ID, p.RunID, nowStr); err != nil {
			return err
		}
		if t := p.InheritTarget; t != nil {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO chain_publish_targets (run_id, seq, job_id, status, pr, raw_sha256,
					inherited_from_run_id, inherited_from_seq, verified_at, verified_head_sha)
				VALUES (?, 0, ?, ?, ?, ?, ?, ?, ?, ?)
			`, p.RunID, t.JobID, t.Status, t.PR, t.RawSHA256, t.InheritedFromRunID, t.InheritedFromSeq, nowStr, t.VerifiedHeadSHA); err != nil {
				return err
			}
		}
		if key != "" {
			if err := initializeResumedStateHead(ctx, conn, src, p, now); err != nil {
				return err
			}
		}
		if err := inheritChangeBaseTx(ctx, conn, src.ID, p.RunID, nowStr); err != nil {
			return err
		}
		if err := verifyResumedPreconditions(ctx, conn, p); err != nil {
			return err
		}
		if err := registerPredictedPathsTx(ctx, conn, p.RunID, p.PublishRepoID, p.DefinitionJSON, nowStr); err != nil {
			return err
		}
		if _, _, err := s.insertChainStepTx(ctx, conn, changes, run, 1, p.FirstStep, p.InitialRound, nil, nil, ChainBranchResume, p.First, nowStr); err != nil {
			return err
		}
		if err := s.fault(ChainFaultResumeAfterStep); err != nil {
			return err
		}
		r, err := queryChainRun(ctx, conn, p.RunID)
		if err != nil {
			return err
		}
		out, created = r, true
		return nil
	})
	if err != nil {
		var ce *ChainResumeError
		if errors.As(err, &ce) {
			return nil, false, err
		}
		// The unique index is the last guard against a concurrent double resume.
		if strings.Contains(err.Error(), "idx_chain_runs_active_resume_source") ||
			strings.Contains(err.Error(), "chain_runs.resumed_from_run_id") {
			return nil, false, &ChainResumeError{Code: "active_resumed_run_exists", Message: "a resumed run of this source is still running"}
		}
		return nil, false, err
	}
	return out, created, nil
}

// verifyResumedPreconditions re-derives the first step's conditions from what the resume
// verified and inherited.
func verifyResumedPreconditions(ctx context.Context, conn *sql.Conn, p CreateResumedChainRunParams) error {
	snap := &ChainSnapshot{Run: &ChainRun{ID: p.RunID, Owner: p.Owner, DefinitionVersion: p.DefinitionVersion, DefinitionJSON: p.DefinitionJSON},
		Target: p.InheritTarget}
	if head := p.Provenance.VerifiedHeadSHA; head != "" {
		snap.StateHead = &ChainStateHead{HeadSHA: head}
	}
	if p.FirstStep == ChainStepFix && p.Provenance.PriorReviewJobID != nil {
		art, err := queryChainArtifact(ctx, conn, *p.Provenance.PriorReviewJobID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		snap.Artifact = art
	}
	if err := verifyStepPreconditions(snap, p.FirstStep, p.First.Params); err != nil {
		return resumeConflict("checkpoint_unverified", "the preconditions do not match the verified checkpoint")
	}
	return nil
}

// GetChainResumeProvenance returns the provenance of a resumed run, or ErrNotFound.
func (s *Store) GetChainResumeProvenance(ctx context.Context, runID string) (*ChainResumeProvenance, error) {
	var (
		pv       ChainResumeProvenance
		cpJob    sql.NullInt64
		priorJob sql.NullInt64
		artJSON  string
		verified string
	)
	err := s.readDB.QueryRowContext(ctx, `
		SELECT run_id, source_run_id, source_stopped_seq, source_stopped_step, source_stop_reason,
			checkpoint_seq, checkpoint_step, checkpoint_job_id, entry_step, entry_reason, operator_reason,
			verified_head_sha, verified_repo, verified_pr, reused_artifacts_json, verified_at, prior_review_job_id
		FROM chain_resume_provenance WHERE run_id = ?`, runID).
		Scan(&pv.RunID, &pv.SourceRunID, &pv.SourceStoppedSeq, &pv.SourceStoppedStep, &pv.SourceStopReason,
			&pv.CheckpointSeq, &pv.CheckpointStep, &cpJob, &pv.EntryStep, &pv.EntryReason, &pv.OperatorReason,
			&pv.VerifiedHeadSHA, &pv.VerifiedRepo, &pv.VerifiedPR, &artJSON, &verified, &priorJob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if cpJob.Valid {
		v := cpJob.Int64
		pv.CheckpointJobID = &v
	}
	if priorJob.Valid {
		v := priorJob.Int64
		pv.PriorReviewJobID = &v
	}
	if err := json.Unmarshal([]byte(artJSON), &pv.ReusedArtifacts); err != nil {
		return nil, fmt.Errorf("decode reused artifacts: %w", err)
	}
	if pv.ReusedArtifacts == nil {
		pv.ReusedArtifacts = []ChainResumeArtifact{}
	}
	if pv.VerifiedAt, err = parseTime(verified); err != nil {
		return nil, fmt.Errorf("parse verified_at: %w", err)
	}
	return &pv, nil
}

// ListResumedByRunIDs returns the IDs of runs created from sourceRunID, oldest first.
func (s *Store) ListResumedByRunIDs(ctx context.Context, sourceRunID string) ([]string, error) {
	return listResumedByRunIDs(ctx, s.readDB, sourceRunID)
}

func listResumedByRunIDs(ctx context.Context, db hostGateReader, sourceRunID string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT r.id FROM chain_resume_provenance p JOIN chain_runs r ON r.id = p.run_id
		WHERE p.source_run_id = ? ORDER BY r.created_at ASC, r.id ASC`, sourceRunID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ChainResumeSource is the read-only evidence the resume planner needs for a source run.
type ChainResumeSource struct {
	Run       *ChainRun
	Steps     []*ChainStep
	Jobs      map[int64]*Job
	Artifacts map[int64]*ChainArtifact
	Target    *ChainPublishTarget
	Publish   *ChainPublish // execution row of the stopped publish step, if any
	Snapshot  *ChainSnapshot
	// FirstReviewed is the job reviewed by seq 1 when the source is itself a resumed run
	// that started at a review step (seq 1 has no decided_from_seq).
	FirstReviewed *Job
	ClaimedJobs   int
	// PriorReview is the review verdict the source run itself carried over from its own
	// source, when it is a resumed run.
	PriorReview *ChainArtifact
	// Reports are the report digests recorded when each job completed.
	Reports map[int64]map[string]ChainReportDigest
}

// LoadChainResumeSource reads the source run's evidence. The reads are not one
// transaction: CreateResumedChainRun rejects the plan if the run's revision changed.
func (s *Store) LoadChainResumeSource(ctx context.Context, runID string) (*ChainResumeSource, error) {
	snap, err := loadChainSnapshot(ctx, s.readDB, runID)
	if err != nil {
		return nil, err
	}
	steps, err := s.ListChainSteps(ctx, runID)
	if err != nil {
		return nil, err
	}
	src := &ChainResumeSource{
		Run: snap.Run, Steps: steps, Snapshot: snap, Target: snap.Target,
		Jobs: map[int64]*Job{}, Artifacts: map[int64]*ChainArtifact{},
		Reports: map[int64]map[string]ChainReportDigest{},
	}
	if src.Target == nil && snap.Run.DefinitionVersion == 2 {
		if src.Target, err = queryChainTarget(ctx, s.readDB, runID); err != nil {
			return nil, err
		}
	}
	for _, st := range steps {
		if st.JobID == nil {
			continue
		}
		job, err := queryJobByID(ctx, s.readDB, *st.JobID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		src.Jobs[job.ID] = job
		if src.Reports[job.ID], err = s.chainReportDigests(ctx, job.ID); err != nil {
			return nil, err
		}
		if a, err := queryChainArtifact(ctx, s.readDB, job.ID); err == nil {
			src.Artifacts[job.ID] = a
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	if snap.Step != nil && snap.Step.Kind == ChainKindPublish {
		if src.Publish, err = queryChainPublish(ctx, s.readDB, runID, snap.Step.Seq); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE chain_run_id = ? AND status = 'claimed'`, runID).Scan(&src.ClaimedJobs); err != nil {
		return nil, err
	}
	if snap.Run.ResumedFromRunID != "" {
		if src.FirstReviewed, err = s.firstReviewedJob(ctx, runID); err != nil {
			return nil, err
		}
		if src.PriorReview, err = loadResumePriorReview(ctx, s.readDB, runID); err != nil {
			return nil, err
		}
	}
	return src, nil
}

// firstReviewedJob follows the provenance of a resumed run to the job its first step
// reviews, or returns nil when that step is not a review.
func (s *Store) firstReviewedJob(ctx context.Context, runID string) (*Job, error) {
	pv, err := s.GetChainResumeProvenance(ctx, runID)
	if err != nil {
		return nil, err
	}
	isReview := func(step string) bool { return step == ChainStepReview || step == ChainStepDesignReview }
	if !isReview(pv.EntryStep) {
		return nil, nil
	}
	if !isReview(pv.CheckpointStep) {
		if pv.CheckpointJobID == nil {
			return nil, nil
		}
		return queryJobByID(ctx, s.readDB, *pv.CheckpointJobID)
	}
	// The resume moved back to repeat the source's review: reviewed is what that reviewed.
	st, err := s.GetChainStep(ctx, pv.SourceRunID, pv.CheckpointSeq)
	if err != nil {
		return nil, err
	}
	if st.DecidedFromSeq == nil {
		return s.firstReviewedJob(ctx, pv.SourceRunID)
	}
	prev, err := s.GetChainStep(ctx, pv.SourceRunID, *st.DecidedFromSeq)
	if err != nil || prev.JobID == nil {
		return nil, err
	}
	return queryJobByID(ctx, s.readDB, *prev.JobID)
}

func init() {
	registerInspectColumns("chain_resume_provenance", map[string]string{
		"default": "run_id source_run_id source_stopped_seq source_stopped_step source_stop_reason checkpoint_seq " +
			"checkpoint_step checkpoint_job_id entry_step entry_reason verified_head_sha verified_repo verified_pr " +
			"verified_at prior_review_job_id",
		"notes":  "operator_reason",
		"parsed": "reused_artifacts_json",
	})
	registerInspectColumns("chain_report_digests", map[string]string{
		"default": "job_id name sha256 size",
	})
	registerInspectColumns("chain_runs", map[string]string{
		"default": "resumed_from_run_id resumed_from_seq",
		"match":   "workspace_key state_target_key",
		"never":   "resume_request_hash",
	})
	registerInspectColumns("chain_publish_targets", map[string]string{
		"default": "inherited_from_run_id inherited_from_seq verified_at verified_head_sha",
	})
}
