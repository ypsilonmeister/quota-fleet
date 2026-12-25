package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ChainStepView holds the entities observed with a chain step.
type ChainStepView struct {
	Step       *ChainStep
	Publish    *ChainPublish
	Artifact   *ChainArtifact
	JobStatus  Status
	HeldStatus HeldStatus
	HostGate   *HostGateJob
}

func (s *Store) loadCurrentChainSteps(ctx context.Context, db hostGateReader, runs []*ChainRun) (map[string]*ChainStepView, error) {
	views := make(map[string]*ChainStepView, len(runs))
	if len(runs) == 0 {
		return views, nil
	}
	keys := make([]any, 0, 2*len(runs))
	for _, run := range runs {
		keys = append(keys, run.ID, run.CurrentSeq)
	}
	keyFilter := " WHERE (run_id, seq) IN (VALUES " + strings.Repeat("(?,?),", len(runs)-1) + "(?,?))"
	steps, err := scanBatch(ctx, db, "SELECT "+chainStepColumns+" FROM chain_steps"+keyFilter, keys, scanChainStep)
	if err != nil {
		return nil, err
	}
	publishes, err := scanBatch(ctx, db, "SELECT "+chainPublishColumns+" FROM chain_publish"+keyFilter, keys, scanChainPublish)
	if err != nil {
		return nil, err
	}

	byJob := make(map[int64]*ChainStepView)
	byHeld := make(map[string]*ChainStepView)
	var jobIDs, heldIDs []any
	for _, step := range steps {
		view := &ChainStepView{Step: step}
		views[step.RunID] = view
		if step.JobID != nil {
			byJob[*step.JobID] = view
			jobIDs = append(jobIDs, *step.JobID)
		}
		if step.HeldID != "" {
			byHeld[step.HeldID] = view
			heldIDs = append(heldIDs, step.HeldID)
		}
	}
	for _, publish := range publishes {
		if view := views[publish.RunID]; view != nil && view.Step.Kind == ChainKindPublish {
			view.Publish = publish
		}
	}
	for _, view := range views {
		if view.Step.Kind == ChainKindPublish && view.Publish == nil {
			return nil, fmt.Errorf("could not read publish execution for chain %s at seq %d", view.Step.RunID, view.Step.Seq)
		}
	}

	if len(jobIDs) > 0 {
		in := batchPlaceholders(len(jobIDs))
		jobs, err := scanBatch(ctx, db, "SELECT id, status, host, claimed_by, updated_at FROM jobs WHERE id IN "+in, jobIDs, scanChainListJob)
		if err != nil {
			return nil, err
		}
		artifacts, err := scanBatch(ctx, db, "SELECT "+chainArtifactColumns+" FROM chain_artifacts WHERE job_id IN "+in, jobIDs, scanChainArtifact)
		if err != nil {
			return nil, err
		}
		hostGate, err := s.describeHostGate(ctx, db, jobs)
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			byJob[job.ID].JobStatus = job.Status
			byJob[job.ID].HostGate = hostGate[job.ID]
		}
		for _, artifact := range artifacts {
			byJob[artifact.JobID].Artifact = artifact
		}
	}
	if len(heldIDs) > 0 {
		rows, err := db.QueryContext(ctx, "SELECT id, status FROM held_jobs WHERE id IN "+batchPlaceholders(len(heldIDs)), heldIDs...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var status HeldStatus
			if err := rows.Scan(&id, &status); err != nil {
				return nil, err
			}
			byHeld[id].HeldStatus = status
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return views, nil
}

func batchPlaceholders(n int) string {
	return "(" + strings.Repeat("?,", n-1) + "?)"
}

func scanBatch[T any](ctx context.Context, db hostGateReader, query string, args []any, scan func(rowScanner) (*T, error)) ([]*T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []*T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// Only load job fields needed for the status and host gate projection.
func scanChainListJob(row rowScanner) (*Job, error) {
	var job Job
	var updatedAt string
	if err := row.Scan(&job.ID, &job.Status, &job.Host, &job.ClaimedBy, &updatedAt); err != nil {
		return nil, err
	}
	var err error
	job.UpdatedAt, err = parseTime(updatedAt)
	return &job, err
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
