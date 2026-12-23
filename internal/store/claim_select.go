package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"
)

type claimRow struct {
	id                       int64
	pool, agent, model, host string
	failures                 int
	repair                   bool
	retries                  int
	retryAfter               *string
	updatedAt                string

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
	gated, ungatedEnfoce bool
}

// claimCandidate picks the claimable queued job to claim (or checks jobID when non-zero).
// A rate-limit requeued job is claimable only when its pre-computed Gate verdict allows
// it; otherwise it waits for retry_after and the cooldown of its pool.
func (s *Store) claimCandidate(ctx context.Context, conn *sql.Conn, now time.Time, id int64, verdicts map[int64]RequeueGateVerdict, hosts map[string]HostGateState, workspace *workspaceKey, skip map[int64]struct{}) (int64, *RequeueGateVerdict, error) {
	blocked, err := s.blockedCooldownPools(ctx, conn, now, false)
	if err != nil {
		return 0, nil, err
	}
	gated := s.requeueGate.Load() != nil
	in := claimInput{
		now: now, byID: id, verdicts: verdicts, hosts: hosts, workspace: workspace != nil, skip: skip,
		blocked: blocked, gated: gated,
		// Under enforce a requeued job must pass the Gate (snapshot + cooldowns) before it is
		// claimed again; without an installed Gate it stays queued (fail-closed, Issue #56 §3.2).
		ungatedEnfoce: s.ungatedRequeueEnforce(gated),
	}
	// retry_after is compared in Go (RFC3339Nano text does not sort reliably), so LIMIT 1
	// is only safe when no queued job carries one; otherwise a waiting job at the head
	// would shadow a claimable one.
	var waiting int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE status='queued' AND retry_after IS NOT NULL)`).Scan(&waiting); err != nil {
		return 0, nil, err
	}
	q := `SELECT j.id, j.pool, j.agent, j.model, j.rate_limit_retries, j.retry_after, j.updated_at, j.host,
		coalesce(p.failures,0), coalesce(p.repair,0)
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
	if workspace == nil && len(blocked) == 0 && !gated && !in.ungatedEnfoce && waiting == 0 && s.HostGateMode() != "enforce" && !s.PrepareRetryEnabled() && len(skip) == 0 {
		q += " LIMIT 1"
	}
	queue, err := loadClaimRows(ctx, conn, q, args)
	if err != nil {
		return 0, nil, err
	}

	for _, row := range queue {
		e, err := s.claimEligible(ctx, conn, row, in)
		if err != nil {
			return 0, nil, err
		}
		if e.reason == "" {
			if workspace != nil {
				*workspace = e.key
			}
			return row.id, e.verdict, nil
		}
	}
	return 0, nil, sql.ErrNoRows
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
		if err := rows.Scan(&r.id, &r.pool, &r.agent, &r.model, &r.retries, &r.retryAfter, &r.updatedAt, &r.host,
			&r.failures, &r.repair); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return slices.Clip(out), rows.Err()
}

// claimEligible applies the admission rules to one row. The result is
// kept on the row, apart from choosing among the rows.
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
	if reason, _ := s.hostGateReason(in.hosts[row.host], row.failures, row.repair, in.now, false); reason != "" {
		if in.byID != 0 {
			return nil, fmt.Errorf("%w: %s", ErrHostGateBlocked, reason)
		}
		return done("host:" + reason)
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
