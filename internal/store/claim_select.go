package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// ErrProjectCapacity reports a claim by ID refused by the project limit.
var ErrProjectCapacity = errors.New("project_capacity")

type claimRow struct {
	id                       int64
	pool, agent, model, host string
	prep                     prepState
	allocState               string
	retries                  int
	retryAfter               *string
	updatedAt                string
	project, priority        string
	created                  time.Time // zero when unreadable: no aging, never a failed claim

	checked *claimEligibility
}

// claimEligibility is the verdict of the existing admission rules for one queued job.
type claimEligibility struct {
	reason  string // empty: claimable
	verdict *RequeueGateVerdict
	key     workspaceKey
}

type claimInput struct {
	now       time.Time
	byID      int64
	verdicts  map[int64]RequeueGateVerdict
	hosts     map[string]HostGateState
	workspace bool
	skip      map[int64]struct{}

	blocked              map[string]cooldownBlock
	budgets              *ProjectBudgets // nil unless project budgets are enforced
	gated, ungatedEnfoce bool
}

// claimCandidate picks the claimable queued job to claim (or checks jobID when non-zero).
// A rate-limit requeued job is claimable only when its pre-computed Gate verdict allows
// it; otherwise it waits for retry_after and the cooldown of its pool. Project limits and
// priority (docs/29) are applied on top of those rules and never change them. The returned
// decision is nil when scheduling is off.
func (s *Store) claimCandidate(ctx context.Context, conn *sql.Conn, now time.Time, id int64, verdicts map[int64]RequeueGateVerdict, hosts map[string]HostGateState, workspace *workspaceKey, skip map[int64]struct{}) (int64, *RequeueGateVerdict, *scheduleDecision, error) {
	blocked, err := s.blockedCooldownPools(ctx, conn, now, false, "")
	if err != nil {
		return 0, nil, nil, err
	}
	var budgets *ProjectBudgets
	if s.enforceProjectBudget() {
		if budgets, err = s.projectBudgets(ctx, conn, s.preconditionNow()); err != nil {
			return 0, nil, nil, err
		}
	}
	gated := s.requeueGate.Load() != nil
	in := claimInput{
		now: now, byID: id, verdicts: verdicts, hosts: hosts, workspace: workspace != nil, skip: skip,
		blocked: blocked, budgets: budgets, gated: gated,
		// Under enforce a requeued job must pass the Gate (snapshot + cooldowns) before it is
		// claimed again; without an installed Gate it stays queued (fail-closed, Issue #56 §3.2).
		ungatedEnfoce: s.ungatedRequeueEnforce(gated),
	}
	scheduling := s.SchedulingActive()
	// retry_after is compared in Go (RFC3339Nano text does not sort reliably), so LIMIT 1
	// is only safe when no queued job carries one; otherwise a waiting job at the head
	// would shadow a claimable one.
	var waiting int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE status='queued' AND retry_after IS NOT NULL)`).Scan(&waiting); err != nil {
		return 0, nil, nil, err
	}
	// A backed off or unavailable managed job at the head must not shadow younger jobs.
	var managed bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE status='queued' AND worktree_allocation_id <> '')`).Scan(&managed); err != nil {
		return 0, nil, nil, err
	}
	q := `SELECT j.id, j.pool, j.agent, j.model, j.rate_limit_retries, j.retry_after, j.updated_at, j.host,
		coalesce(p.failures,0), coalesce(p.repair,0), coalesce(p.retry_at,0), j.worktree_allocation_id <> '',
		coalesce((SELECT state FROM worktree_allocations w WHERE w.id = j.worktree_allocation_id), ''), j.project, j.priority, j.created_at
		FROM jobs j LEFT JOIN host_gate_preparations p ON p.job_id=j.id
		WHERE j.status='queued' AND (?=0 OR j.id=?)`
	args := []any{id, id}
	switch {
	case workspace != nil:
		// A job waiting for its next precondition evaluation is passed over.
		q += ` AND NOT EXISTS(SELECT 1 FROM job_preconditions c WHERE c.job_id=j.id AND c.next_attempt_at > ?)`
		args = append(args, s.preconditionNow().Unix())
	case id == 0:
		// Only the launcher passes the precondition gate.
		q += ` AND NOT EXISTS(SELECT 1 FROM job_preconditions c WHERE c.job_id=j.id)`
	}
	q += ` ORDER BY j.created_at,j.id`
	if !scheduling && workspace == nil && len(blocked) == 0 && !gated && !in.ungatedEnfoce && waiting == 0 && s.HostGateMode() != "enforce" && !s.PrepareRetryEnabled() && len(skip) == 0 && !managed && !s.enforceProjectBudget() {
		q += " LIMIT 1"
	}
	queue, err := loadClaimRows(ctx, conn, q, args)
	if err != nil {
		return 0, nil, nil, err
	}

	take := func(row *claimRow) (int64, *RequeueGateVerdict) {
		if workspace != nil {
			*workspace = row.checked.key
		}
		return row.id, row.checked.verdict
	}
	if !scheduling {
		for _, row := range queue {
			e, err := s.claimEligible(ctx, conn, row, in)
			if err != nil {
				return 0, nil, nil, err
			}
			if e.reason == "" {
				jobID, verdict := take(row)
				return jobID, verdict, nil, nil
			}
		}
		return 0, nil, nil, sql.ErrNoRows
	}

	sel, err := s.newSelector(ctx, conn, queue, in)
	if err != nil {
		return 0, nil, nil, err
	}
	enforceLimits := s.ProjectLimitsMode() == config.SchedulingEnforce
	if id != 0 {
		// The named job: the limit applies, priority does not.
		if len(queue) == 0 {
			return 0, nil, nil, sql.ErrNoRows
		}
		row := queue[0]
		e, err := s.claimEligible(ctx, conn, row, in)
		if err != nil {
			return 0, nil, nil, err
		}
		if e.reason != "" {
			return 0, nil, nil, sql.ErrNoRows
		}
		if enforceLimits && s.projectFull(sel.used, row.project) {
			return 0, nil, nil, ErrProjectCapacity
		}
		jobID, verdict := take(row)
		return jobID, verdict, sel.byIDDecision(row), nil
	}

	row, decision, err := sel.decide()
	if err != nil {
		return 0, nil, nil, err
	}
	if row == nil {
		return 0, nil, decision, sql.ErrNoRows
	}
	jobID, verdict := take(row)
	return jobID, verdict, decision, nil
}

func loadClaimRows(ctx context.Context, conn *sql.Conn, q string, args []any) ([]*claimRow, error) {
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*claimRow
	for rows.Next() {
		r := &claimRow{}
		var created string
		if err := rows.Scan(&r.id, &r.pool, &r.agent, &r.model, &r.retries, &r.retryAfter, &r.updatedAt, &r.host,
			&r.prep.failures, &r.prep.repair, &r.prep.retryAt, &r.prep.managed, &r.allocState, &r.project, &r.priority, &created); err != nil {
			return nil, err
		}
		if t, err := parseTime(created); err == nil {
			r.created = t
		}
		out = append(out, r)
	}
	return slices.Clip(out), rows.Err()
}

// claimEligible applies the admission rules that exist without scheduling. The result is
// kept on the row, so every selection of one transaction sees the same verdict.
func (s *Store) claimEligible(ctx context.Context, conn *sql.Conn, row *claimRow, in claimInput) (*claimEligibility, error) {
	if row.checked != nil {
		return row.checked, nil
	}
	e := &claimEligibility{}
	done := func(reason string) (*claimEligibility, error) {
		e.reason = reason
		row.checked = e
		return e, nil
	}
	if _, ok := in.skip[row.id]; ok && in.byID == 0 {
		return done("staging_skip")
	}
	if reason, _ := s.hostGateReason(in.hosts[row.host], row.prep, in.now, false); reason != "" {
		if in.byID != 0 {
			return nil, fmt.Errorf("%w: %s", ErrHostGateBlocked, reason)
		}
		return done("host:" + reason)
	}
	// Only the launcher can use a managed worktree, and only one that is not being removed.
	if row.prep.managed && ((!in.workspace && in.byID == 0) || (row.allocState != WorktreeReserved && row.allocState != WorktreePresent)) {
		return done("worktree")
	}
	pool := s.cooldownPool(row.pool, row.agent, row.model)
	waitingRetry := false
	if row.retryAfter != nil {
		t, err := parseTime(*row.retryAfter)
		if err != nil {
			return nil, fmt.Errorf("parse retry_after: %w", err)
		}
		waitingRetry = t.After(in.now)
	}
	if in.ungatedEnfoce && row.retries > 0 {
		return done("requeue_gate")
	}
	target := ""
	if in.gated && row.retries > 0 {
		v, ok := in.verdicts[row.id]
		if !ok || !v.Allow {
			// Fail closed: no verdict means the job was requeued after the evaluation.
			return done("requeue_gate")
		}
		// The verdict was evaluated before this transaction began. Honour it only
		// for the queue state it judged; if the job was claimed and requeued again
		// (or moved pools) since, skip it until a fresh evaluation decides.
		ut, err := parseTime(row.updatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse updated_at: %w", err)
		}
		if !v.matches(row.retries, pool, ut) {
			return done("requeue_gate")
		}
		target = pool
		if v.SelectedPool != "" {
			target = v.SelectedPool
		}
		if target != pool {
			e.verdict = &v
		}
	}
	if retry, _, cooldown := claimPoolConstraints(pool, target, waitingRetry, in.blocked); retry {
		return done("retry_after")
	} else if cooldown {
		return done("cooldown")
	}
	claimPool := pool
	if e.verdict != nil {
		claimPool = e.verdict.SelectedPool
	}
	if _, over := in.budgets.Reached(row.project)[claimPool]; over {
		return done("project_budget") // stays queued until the window resets
	}
	if in.workspace {
		job, err := queryJobByID(ctx, conn, row.id)
		if err != nil {
			return nil, err
		}
		e.key = s.workspaceKey(job)
		hold, err := findWorkspaceConflict(ctx, conn, row.id, e.key)
		if err != nil {
			return nil, err
		}
		if hold != nil {
			return done("workspace")
		}
	}
	return done("")
}
