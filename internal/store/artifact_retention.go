package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ArtifactRetentionRequiredTables lists every SQLite table referenced by artifact retention queries.
// All 15 must be present or the query fails closed.
var ArtifactRetentionRequiredTables = []string{
	"meta",
	"jobs",
	"leases",
	"workspace_holds",
	"host_gate_attempts",
	"launch_attempts",
	"worktree_allocations",
	"chain_runs",
	"chain_steps",
	"chain_resume_provenance",
	"chain_approvals",
	"held_jobs",
	"integration_entries",
	"integration_attempts",
	"gate_decisions",
}

// ArtifactRetentionBinding captures one launch_attempts row's binding snapshot for a job.
type ArtifactRetentionBinding struct {
	Nonce       string
	BindingJSON string
	EndpointFP  string
	Outcome     string
}

// ArtifactRetentionJob is a read-only projection of a job and all retention protection signals.
type ArtifactRetentionJob struct {
	ID                   int64
	Status               string
	Host                 string
	Workdir              string
	WorktreeAllocationID string
	WorktreeState        string
	WorktreeEndpointJSON string
	WorktreeArchivePath  string
	ChainRunID           string
	CompletedAt          *time.Time
	UpdatedAt            time.Time

	Protected         bool
	ProtectionReasons []string
	ChainFailed       bool
	ChainMaxUpdatedAt *time.Time

	Bindings        []ArtifactRetentionBinding
	Nonces          []string
	OperatorStopped []string
}

// VerifyArtifactRetentionSchema checks that every table required by artifact retention exists in db.
func VerifyArtifactRetentionSchema(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("store: database handle must not be nil")
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'table'`)
	if err != nil {
		return fmt.Errorf("store: inspect sqlite_schema: %w", err)
	}
	defer rows.Close()

	present := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("store: scan sqlite_schema row: %w", err)
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: iterate sqlite_schema: %w", err)
	}

	var missing []string
	for _, tbl := range ArtifactRetentionRequiredTables {
		if !present[tbl] {
			missing = append(missing, tbl)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("store: missing required tables for artifact retention: %s", strings.Join(missing, ", "))
	}
	return nil
}

// QueryMetaInstanceID reads meta.instance_id from a read-only *sql.DB handle.
func QueryMetaInstanceID(ctx context.Context, db *sql.DB) (string, error) {
	if db == nil {
		return "", errors.New("store: database handle must not be nil")
	}
	var value string
	err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'instance_id'`).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: read meta instance_id: %w", err)
	}
	return value, nil
}

// ListArtifactRetentionJobs queries all jobs for artifact retention using the store's read-only pool.
func (s *Store) ListArtifactRetentionJobs(ctx context.Context) ([]ArtifactRetentionJob, error) {
	return QueryArtifactRetentionJobs(ctx, s.readDB)
}

// GetArtifactRetentionJob queries a single job for artifact retention using the store's read-only pool.
func (s *Store) GetArtifactRetentionJob(ctx context.Context, jobID int64) (*ArtifactRetentionJob, error) {
	return QueryArtifactRetentionJob(ctx, s.readDB, jobID)
}

// QueryArtifactRetentionJobs loads all jobs and their retention/protection metadata via read-only SELECTs.
func QueryArtifactRetentionJobs(ctx context.Context, db *sql.DB) ([]ArtifactRetentionJob, error) {
	if err := VerifyArtifactRetentionSchema(ctx, db); err != nil {
		return nil, err
	}
	return queryArtifactRetentionJobs(ctx, db, 0)
}

// QueryArtifactRetentionJob loads a single job and its retention/protection metadata via read-only SELECTs.
func QueryArtifactRetentionJob(ctx context.Context, db *sql.DB, jobID int64) (*ArtifactRetentionJob, error) {
	if jobID <= 0 {
		return nil, ErrNotFound
	}
	if err := VerifyArtifactRetentionSchema(ctx, db); err != nil {
		return nil, err
	}
	jobs, err := queryArtifactRetentionJobs(ctx, db, jobID)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, ErrNotFound
	}
	return &jobs[0], nil
}

func queryArtifactRetentionJobs(ctx context.Context, db *sql.DB, onlyJobID int64) ([]ArtifactRetentionJob, error) {
	// 1. Load base job rows with worktree metadata and direct (non-chain) protection flags.
	var (
		args  []any
		where string
	)
	if onlyJobID > 0 {
		where = `WHERE j.id = ?`
		args = append(args, onlyJobID)
	}
	baseSQL := `
SELECT
	j.id,
	j.status,
	j.host,
	j.workdir,
	COALESCE(j.worktree_allocation_id, ''),
	COALESCE(wa.state, ''),
	COALESCE(wa.endpoint_json, ''),
	COALESCE(wa.archive_path, ''),
	COALESCE(j.chain_run_id, ''),
	COALESCE(j.completed_at, ''),
	j.updated_at,
	EXISTS (SELECT 1 FROM leases l WHERE l.job_id = j.id),
	EXISTS (SELECT 1 FROM workspace_holds wh WHERE wh.job_id = j.id),
	EXISTS (SELECT 1 FROM host_gate_attempts hga WHERE hga.job_id = j.id AND hga.unknown != 0),
	EXISTS (SELECT 1 FROM launch_attempts la WHERE la.job_id = j.id AND la.revoke_error != ''),
	CASE WHEN COALESCE(j.worktree_allocation_id, '') != '' AND COALESCE(wa.state, '') = 'removing' THEN 1 ELSE 0 END,
	EXISTS (SELECT 1 FROM jobs c WHERE c.parent_id = j.id AND c.status IN ('draft', 'queued', 'waiting', 'claimed')),
	CASE WHEN COALESCE(j.worktree_allocation_id, '') != '' AND EXISTS (
		SELECT 1 FROM integration_entries ie
		WHERE ie.state != 'done' AND ie.worktree_allocation_id = j.worktree_allocation_id
	) THEN 1 ELSE 0 END
FROM jobs j
LEFT JOIN worktree_allocations wa ON wa.id = j.worktree_allocation_id
` + where + `
ORDER BY j.id ASC`

	rows, err := db.QueryContext(ctx, baseSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query artifact retention jobs: %w", err)
	}
	defer rows.Close()

	jobs := make([]ArtifactRetentionJob, 0)
	byID := make(map[int64]int)
	for rows.Next() {
		var (
			j               ArtifactRetentionJob
			completedRaw    string
			updatedRaw      string
			hasLease        bool
			hasHold         bool
			hasUnknownHG    bool
			hasRevokeErr    bool
			wtRemoving      bool
			hasActiveChild  bool
			wtInIntegration bool
		)
		if err := rows.Scan(
			&j.ID,
			&j.Status,
			&j.Host,
			&j.Workdir,
			&j.WorktreeAllocationID,
			&j.WorktreeState,
			&j.WorktreeEndpointJSON,
			&j.WorktreeArchivePath,
			&j.ChainRunID,
			&completedRaw,
			&updatedRaw,
			&hasLease,
			&hasHold,
			&hasUnknownHG,
			&hasRevokeErr,
			&wtRemoving,
			&hasActiveChild,
			&wtInIntegration,
		); err != nil {
			return nil, fmt.Errorf("store: scan artifact retention job: %w", err)
		}
		if completedRaw != "" {
			if t, err := parseTime(completedRaw); err == nil {
				j.CompletedAt = &t
			}
		}
		if t, err := parseTime(updatedRaw); err == nil {
			j.UpdatedAt = t
		} else {
			// Fail closed if updated_at cannot be parsed: treat as protected.
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "invalid_updated_at")
		}
		switch j.Status {
		case string(StatusDone), string(StatusFailed), string(StatusCancelled):
		default:
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "non_terminal")
		}
		if hasLease {
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "leased")
		}
		if hasHold {
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "workspace_hold")
		}
		if hasUnknownHG {
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "host_gate_unknown")
		}
		if hasRevokeErr {
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "revoke_error")
		}
		if wtRemoving {
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "worktree_removing")
		}
		if hasActiveChild {
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "active_child")
		}
		if wtInIntegration {
			j.Protected = true
			j.ProtectionReasons = append(j.ProtectionReasons, "integration_pending")
		}

		byID[j.ID] = len(jobs)
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate artifact retention jobs: %w", err)
	}
	if len(jobs) == 0 {
		return jobs, nil
	}

	// 2. Load launch_attempts metadata (bindings, nonces, operator_stopped).
	laSQL := `SELECT job_id, nonce, COALESCE(binding_json, ''), COALESCE(endpoint_fp, ''), COALESCE(outcome, '') FROM launch_attempts`
	var laArgs []any
	if onlyJobID > 0 {
		laSQL += ` WHERE job_id = ?`
		laArgs = append(laArgs, onlyJobID)
	}
	laSQL += ` ORDER BY job_id ASC, created_at ASC, nonce ASC`

	laRows, err := db.QueryContext(ctx, laSQL, laArgs...)
	if err != nil {
		return nil, fmt.Errorf("store: query launch_attempts for retention: %w", err)
	}
	defer laRows.Close()
	for laRows.Next() {
		var (
			jobID       int64
			nonce       string
			bindingJSON string
			endpointFP  string
			outcome     string
		)
		if err := laRows.Scan(&jobID, &nonce, &bindingJSON, &endpointFP, &outcome); err != nil {
			return nil, fmt.Errorf("store: scan launch_attempt for retention: %w", err)
		}
		idx, ok := byID[jobID]
		if !ok {
			continue
		}
		if nonce != "" {
			jobs[idx].Nonces = append(jobs[idx].Nonces, nonce)
			if outcome == AttemptOutcomeOperatorStopped {
				jobs[idx].OperatorStopped = append(jobs[idx].OperatorStopped, nonce)
			}
		}
		if strings.TrimSpace(bindingJSON) != "" {
			jobs[idx].Bindings = append(jobs[idx].Bindings, ArtifactRetentionBinding{
				Nonce:       nonce,
				BindingJSON: bindingJSON,
				EndpointFP:  endpointFP,
				Outcome:     outcome,
			})
		}
	}
	if err := laRows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate launch_attempts for retention: %w", err)
	}

	// 3. Resolve related chain runs via WITH RECURSIVE CTE (handles multi-hop resume A -> B -> C).
	chainFilter := ""
	var chainArgs []any
	if onlyJobID > 0 {
		chainFilter = "WHERE j.id = ?"
		chainArgs = append(chainArgs, onlyJobID)
	}
	chainSQL := `
WITH RECURSIVE
seed(job_id, run_id) AS (
	SELECT j.id, j.chain_run_id
	FROM jobs j
	` + chainFilter + `
	` + func() string {
		if chainFilter == "" {
			return "WHERE COALESCE(j.chain_run_id, '') != ''"
		}
		return "AND COALESCE(j.chain_run_id, '') != ''"
	}() + `
	UNION
	SELECT cs.job_id, cs.run_id
	FROM chain_steps cs
	WHERE cs.job_id IS NOT NULL` + func() string {
		if onlyJobID > 0 {
			return " AND cs.job_id = ?"
		}
		return ""
	}() + `
	UNION
	SELECT p.checkpoint_job_id, p.run_id
	FROM chain_resume_provenance p
	WHERE p.checkpoint_job_id IS NOT NULL` + func() string {
		if onlyJobID > 0 {
			return " AND p.checkpoint_job_id = ?"
		}
		return ""
	}() + `
	UNION
	SELECT p.checkpoint_job_id, p.source_run_id
	FROM chain_resume_provenance p
	WHERE p.checkpoint_job_id IS NOT NULL` + func() string {
		if onlyJobID > 0 {
			return " AND p.checkpoint_job_id = ?"
		}
		return ""
	}() + `
	UNION
	SELECT p.prior_review_job_id, p.run_id
	FROM chain_resume_provenance p
	WHERE p.prior_review_job_id IS NOT NULL` + func() string {
		if onlyJobID > 0 {
			return " AND p.prior_review_job_id = ?"
		}
		return ""
	}() + `
	UNION
	SELECT p.prior_review_job_id, p.source_run_id
	FROM chain_resume_provenance p
	WHERE p.prior_review_job_id IS NOT NULL` + func() string {
		if onlyJobID > 0 {
			return " AND p.prior_review_job_id = ?"
		}
		return ""
	}() + `
),
rel(job_id, run_id) AS (
	SELECT job_id, run_id FROM seed WHERE COALESCE(run_id, '') != ''
	UNION
	SELECT rel.job_id, cr.id
	FROM rel
	JOIN chain_runs cr ON cr.resumed_from_run_id = rel.run_id
	UNION
	SELECT rel.job_id, p.run_id
	FROM rel
	JOIN chain_resume_provenance p ON p.source_run_id = rel.run_id
)
SELECT
	rel.job_id,
	rel.run_id,
	COALESCE(cr.status, ''),
	COALESCE(cr.updated_at, ''),
	EXISTS (SELECT 1 FROM chain_approvals ca WHERE ca.run_id = rel.run_id AND ca.state = 'pending'),
	EXISTS (SELECT 1 FROM held_jobs hj WHERE hj.chain_run_id = rel.run_id AND hj.status = 'held'),
	EXISTS (SELECT 1 FROM integration_entries ie WHERE ie.state != 'done' AND (ie.origin_run_id = rel.run_id OR ie.last_publish_run_id = rel.run_id)),
	EXISTS (SELECT 1 FROM integration_attempts ia WHERE ia.run_id = rel.run_id AND ia.phase IN ('verifying', 'draft_intent', 'drafted', 'run_created'))
FROM rel
LEFT JOIN chain_runs cr ON cr.id = rel.run_id`
	if onlyJobID > 0 {
		for i := 0; i < 5; i++ {
			chainArgs = append(chainArgs, onlyJobID)
		}
	}

	cRows, err := db.QueryContext(ctx, chainSQL, chainArgs...)
	if err != nil {
		return nil, fmt.Errorf("store: query related chain runs for retention: %w", err)
	}
	defer cRows.Close()

	reasonSeen := make(map[int64]map[string]bool)
	addReason := func(idx int, jobID int64, reason string) {
		m := reasonSeen[jobID]
		if m == nil {
			m = make(map[string]bool)
			reasonSeen[jobID] = m
			for _, existing := range jobs[idx].ProtectionReasons {
				m[existing] = true
			}
		}
		if !m[reason] {
			m[reason] = true
			jobs[idx].ProtectionReasons = append(jobs[idx].ProtectionReasons, reason)
		}
		jobs[idx].Protected = true
	}

	for cRows.Next() {
		var (
			jobID             int64
			runID             string
			status            string
			updatedRaw        string
			hasPendingAppr    bool
			hasHeld           bool
			hasIntegration    bool
			hasActiveIntAttmp bool
		)
		if err := cRows.Scan(&jobID, &runID, &status, &updatedRaw, &hasPendingAppr, &hasHeld, &hasIntegration, &hasActiveIntAttmp); err != nil {
			return nil, fmt.Errorf("store: scan related chain run for retention: %w", err)
		}
		idx, ok := byID[jobID]
		if !ok {
			continue
		}
		if updatedRaw != "" {
			if t, err := parseTime(updatedRaw); err == nil {
				if jobs[idx].ChainMaxUpdatedAt == nil || t.After(*jobs[idx].ChainMaxUpdatedAt) {
					tt := t
					jobs[idx].ChainMaxUpdatedAt = &tt
				}
			} else {
				addReason(idx, jobID, "invalid_chain_updated_at")
			}
		}
		if status == string(ChainRunRunning) {
			addReason(idx, jobID, "chain_running")
		}
		if status == string(ChainRunStopped) {
			jobs[idx].ChainFailed = true
		}
		if hasPendingAppr {
			addReason(idx, jobID, "chain_approval_pending")
		}
		if hasHeld {
			addReason(idx, jobID, "chain_held_job")
		}
		if hasIntegration {
			addReason(idx, jobID, "integration_pending")
		}
		if hasActiveIntAttmp {
			addReason(idx, jobID, "integration_attempt_active")
		}
	}
	if err := cRows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate related chain runs for retention: %w", err)
	}

	return jobs, nil
}
