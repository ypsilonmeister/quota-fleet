package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

var ErrCooldownBlocked = errors.New("cooldown blocks release")

const cooldownColumns = "pool, active_until, triggered_at, consecutive_hits, last_job_id, last_agent, last_pattern, cleared_at, cleared_reason, updated_at"

func scanCooldown(row interface{ Scan(...any) error }) (quota.CooldownState, error) {
	var c quota.CooldownState
	var until, triggered, updated string
	var cleared *string
	err := row.Scan(&c.Pool, &until, &triggered, &c.ConsecutiveHits, &c.LastJobID, &c.LastAgent, &c.LastPattern, &cleared, &c.ClearedReason, &updated)
	if err != nil {
		return c, err
	}
	for _, dst := range []struct {
		raw string
		dst *time.Time
	}{
		{until, &c.ActiveUntil}, {triggered, &c.TriggeredAt}, {updated, &c.UpdatedAt},
	} {
		if *dst.dst, err = parseTime(dst.raw); err != nil {
			return c, err
		}
	}
	if cleared != nil {
		t, err := parseTime(*cleared)
		if err != nil {
			return c, err
		}
		c.ClearedAt = &t
	}
	return c, nil
}

func (s *Store) ListCooldowns(ctx context.Context) ([]quota.CooldownState, error) {
	return listCooldowns(ctx, s.readDB)
}

func listCooldowns(ctx context.Context, db hostGateReader) ([]quota.CooldownState, error) {
	rows, err := db.QueryContext(ctx, "SELECT "+cooldownColumns+" FROM pool_cooldowns ORDER BY pool")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []quota.CooldownState{}
	for rows.Next() {
		c, err := scanCooldown(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) ClearCooldown(ctx context.Context, pool string) (bool, error) {
	var cleared bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		cleared, err = s.clearCooldown(ctx, conn, pool, "manual", time.Now(), "")
		if err != nil || !cleared {
			return err
		}
		return s.clearRetryAfterForPool(ctx, conn, pool)
	})
	return cleared, err
}

func (s *Store) clearCooldown(ctx context.Context, conn *sql.Conn, pool, reason string, now time.Time, expected string) (bool, error) {
	at := formatTime(now)
	q := `UPDATE pool_cooldowns SET cleared_at=?, cleared_reason=?, consecutive_hits=0, updated_at=? WHERE pool=? AND cleared_at IS NULL`
	args := []any{at, reason, at, pool}
	if expected != "" {
		q += " AND triggered_at=?"
		args = append(args, expected)
	}
	res, err := conn.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	return true, s.recordCooldownEvent(ctx, conn, pool, "cleared", now, nil, reason)
}

func (s *Store) cooldownPool(pool, agent, model string) string {
	if pool == "" && s.config != nil {
		return quota.ResolvePoolByAppliesTo(s.config.Pools, agent, model)
	}
	return pool
}

func (s *Store) CooldownPolicy(pool string) (config.CooldownPolicy, bool) {
	if s.config != nil {
		if _, ok := s.config.Pools[pool]; ok {
			p := s.config.CooldownFor(pool)
			return p, p.Enabled
		}
	}
	return config.CooldownPolicy{}, false
}

func (s *Store) CooldownsEnabled() bool {
	return s.config != nil && s.config.HasCooldown() && s.config.Quota.EffectiveGateMode() != config.GateModeOff
}

func (s *Store) enforceCooldown() bool {
	return s.CooldownsEnabled() && s.config.Quota.EffectiveGateMode() == config.GateModeEnforce
}

// ReadCooldowns populates evaluation options without changing persisted state.
func (s *Store) ReadCooldowns(ctx context.Context, opts *quota.EvalOptions) error {
	return s.readCooldowns(ctx, s.readDB, opts)
}

func (s *Store) readCooldowns(ctx context.Context, db hostGateReader, opts *quota.EvalOptions) error {
	if !s.CooldownsEnabled() {
		return nil
	}
	rows, err := listCooldowns(ctx, db)
	if err != nil {
		return err
	}
	opts.Cooldowns = make(map[string]quota.CooldownState)
	for _, c := range rows {
		if _, enabled := s.CooldownPolicy(c.Pool); enabled && c.ClearedAt == nil {
			opts.Cooldowns[c.Pool] = c
		}
	}
	return nil
}

// LoadCooldowns applies snapshot recovery with a compare-and-set on the trigger.
func (s *Store) LoadCooldowns(ctx context.Context, snap *quota.Snapshot, opts *quota.EvalOptions) error {
	if err := s.ReadCooldowns(ctx, opts); err != nil {
		return err
	}
	return s.RecoverCooldowns(ctx, snap, opts)
}

func (s *Store) RecoverCooldowns(ctx context.Context, snap *quota.Snapshot, opts *quota.EvalOptions) error {
	if snap == nil {
		return nil
	}
	for pool, c := range opts.Cooldowns {
		if quota.SnapshotRecovered(quota.EvaluatePool(c.Pool, snap, *opts), snap, c) {
			var cleared bool
			expected := formatTime(c.TriggeredAt)
			err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
				var err error
				cleared, err = s.clearCooldown(ctx, conn, c.Pool, "snapshot_recovered", time.Now(), expected)
				if err != nil {
					return err
				}
				if cleared {
					return s.clearRetryAfterForPool(ctx, conn, c.Pool)
				}
				c, err = scanCooldown(conn.QueryRowContext(ctx, "SELECT "+cooldownColumns+" FROM pool_cooldowns WHERE pool=?", c.Pool))
				return err
			})
			if err != nil {
				return err
			}
			if cleared || c.ClearedAt != nil {
				delete(opts.Cooldowns, pool)
				continue
			}
		}
		opts.Cooldowns[pool] = c
	}
	return nil
}

func (s *Store) recordCooldown(ctx context.Context, conn *sql.Conn, job *Job, pattern string, now time.Time, retryAfter *time.Time) (*quota.CooldownState, bool, error) {
	pool := s.cooldownPool(job.Pool, job.Agent, job.Model)
	p, enabled := s.CooldownPolicy(pool)
	if !enabled {
		return nil, false, nil
	}
	var parsedUntil time.Time
	hasRetryAfter := retryAfter != nil && retryAfter.After(now)
	if hasRetryAfter {
		parsedUntil = retryAfter.UTC()
	}
	c, err := scanCooldown(conn.QueryRowContext(ctx, "SELECT "+cooldownColumns+" FROM pool_cooldowns WHERE pool=?", pool))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	at := formatTime(now)
	if c.Active(now) && (job.ClaimedAt == nil || !job.ClaimedAt.After(c.TriggeredAt)) {
		if hasRetryAfter && parsedUntil.After(c.ActiveUntil) {
			c.ActiveUntil = parsedUntil
			_, err = conn.ExecContext(ctx, `UPDATE pool_cooldowns SET active_until=?, last_job_id=?, last_agent=?, last_pattern=?, updated_at=? WHERE pool=?`, formatTime(parsedUntil), job.ID, job.Agent, pattern, at, pool)
			if err == nil {
				err = s.recordCooldownEvent(ctx, conn, pool, "extended", now, job.ID, "")
			}
			return &c, false, err
		}
		_, err = conn.ExecContext(ctx, `UPDATE pool_cooldowns SET last_job_id=?, last_agent=?, last_pattern=?, updated_at=? WHERE pool=?`, job.ID, job.Agent, pattern, at, pool)
		return &c, false, err
	}

	hits := 1
	if c.ClearedAt == nil && (p.StreakResetAfter == 0 || now.Sub(c.ActiveUntil) < p.StreakResetAfter) {
		hits += c.ConsecutiveHits
	}
	duration := p.Initial
	if hits > 1 {
		backoff := float64(p.Initial) * math.Pow(p.Multiplier, float64(hits-1))
		duration = p.Max
		if backoff < float64(p.Max) {
			duration = time.Duration(backoff)
		}
	}
	until := now.Add(duration)
	if hasRetryAfter && parsedUntil.After(until) {
		until = parsedUntil
	}
	c = quota.CooldownState{Pool: pool, ActiveUntil: until, TriggeredAt: now, ConsecutiveHits: hits, LastJobID: &job.ID, LastAgent: job.Agent, LastPattern: pattern, UpdatedAt: now}
	_, err = conn.ExecContext(ctx, `INSERT INTO pool_cooldowns (`+cooldownColumns+`) VALUES (?,?,?,?,?,?,?,NULL,'',?)
	ON CONFLICT(pool) DO UPDATE SET active_until=excluded.active_until, triggered_at=excluded.triggered_at,
	consecutive_hits=excluded.consecutive_hits, last_job_id=excluded.last_job_id, last_agent=excluded.last_agent,
	last_pattern=excluded.last_pattern, cleared_at=NULL, cleared_reason='', updated_at=excluded.updated_at`,
		pool, formatTime(until), at, hits, job.ID, job.Agent, pattern, at)
	if err == nil {
		err = s.recordCooldownEvent(ctx, conn, pool, "triggered", now, job.ID, "")
	}
	if err == nil && s.config.Quota.EffectiveGateMode() == config.GateModeDryRun {
		_, err = conn.ExecContext(ctx, `INSERT INTO gate_decisions (job_id, mode, requested_pool, decision, blocked_by, reason, decided_at) VALUES (?,'dry-run',?,'would_hold','cooldown',?,?)`, job.ID, pool, c.Reason(), at)
	}
	return &c, true, err
}

type cooldownBlock struct {
	state  quota.CooldownState
	active bool
}

func (b cooldownBlock) message(now time.Time) string {
	if b.active {
		return fmt.Sprintf("pool %s is in cooldown until %s (remaining %s); clear cooldown to force release", b.state.Pool, formatTime(b.state.ActiveUntil), b.state.ActiveUntil.Sub(now).Round(time.Second))
	}
	return fmt.Sprintf("pool %s is waiting for its cooldown probe", b.state.Pool)
}

func claimPoolConstraints(pool, selected string, waitingRetry bool, blocked map[string]cooldownBlock) (bool, cooldownBlock, bool) {
	target := pool
	if selected != "" {
		target = selected
	}
	b, blockedPool := blocked[target]
	return target == pool && waitingRetry, b, blockedPool
}

func (s *Store) ungatedRequeueEnforce(gated bool) bool {
	return !gated && s.config != nil && s.config.Quota.EffectiveGateMode() == config.GateModeEnforce
}

// blockedCooldownPools runs under the same write transaction as claim or release.
// A released job remains queued until it can take the probe slot.
func (s *Store) blockedCooldownPools(ctx context.Context, conn hostGateReader, now time.Time, release bool) (map[string]cooldownBlock, error) {
	if !s.enforceCooldown() {
		return nil, nil
	}
	rows, err := conn.QueryContext(ctx, "SELECT "+cooldownColumns+" FROM pool_cooldowns WHERE cleared_at IS NULL")
	if err != nil {
		return nil, err
	}
	blocked := make(map[string]cooldownBlock)
	probes := make(map[string]quota.CooldownState)
	for rows.Next() {
		c, err := scanCooldown(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if _, enabled := s.CooldownPolicy(c.Pool); !enabled {
			continue
		}
		if c.Active(now) {
			blocked[c.Pool] = cooldownBlock{state: c, active: true}
		} else if c.ConsecutiveHits > 0 {
			probes[c.Pool] = c
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(probes) == 0 {
		return blocked, err
	}
	var reached *ProjectBudgets
	if s.enforceProjectBudget() {
		if reached, err = s.projectBudgets(ctx, conn, s.preconditionNow()); err != nil {
			return nil, err
		}
	}
	rows, err = conn.QueryContext(ctx, `
		SELECT jobs.pool, jobs.agent, jobs.model, jobs.status, jobs.project,
			CASE WHEN jobs.status='waiting' THEN held_jobs.released_at ELSE jobs.claimed_at END
		FROM jobs
		LEFT JOIN held_jobs ON ? AND jobs.status='waiting'
			AND held_jobs.released_job_id=jobs.id AND held_jobs.status='released'
		WHERE jobs.status='claimed' OR (? AND jobs.status='queued') OR held_jobs.released_at IS NOT NULL
	`, release, release)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pool, agent, model, status, project string
		var probeAt *string
		if err := rows.Scan(&pool, &agent, &model, &status, &project, &probeAt); err != nil {
			return nil, err
		}
		pool = s.cooldownPool(pool, agent, model)
		c, ok := probes[pool]
		if !ok {
			continue
		}
		if _, over := reached.Reached(project)[pool]; over && status == "queued" {
			continue // it cannot be claimed, so it must not hold the probe slot
		}
		if status != "queued" {
			if probeAt == nil {
				continue
			}
			at, err := parseTime(*probeAt)
			if err != nil {
				return nil, err
			}
			if !at.After(c.TriggeredAt) {
				continue
			}
		}
		blocked[pool] = cooldownBlock{state: c}
	}
	return blocked, rows.Err()
}

// claimCandidate picks the oldest claimable queued job (or checks jobID when non-zero).
// A rate-limit requeued job is claimable only when its pre-computed Gate verdict allows
// it; otherwise it waits for retry_after and the cooldown of its pool.
func (s *Store) claimCandidate(ctx context.Context, conn *sql.Conn, now time.Time, id int64, verdicts map[int64]RequeueGateVerdict, hosts map[string]HostGateState, workspace *workspaceKey, skip map[int64]struct{}) (int64, *RequeueGateVerdict, error) {
	blocked, err := s.blockedCooldownPools(ctx, conn, now, false)
	if err != nil {
		return 0, nil, err
	}
	var budgets *ProjectBudgets
	if s.enforceProjectBudget() {
		if budgets, err = s.projectBudgets(ctx, conn, s.preconditionNow()); err != nil {
			return 0, nil, err
		}
	}
	gated := s.requeueGate.Load() != nil
	// Under enforce a requeued job must pass the Gate (snapshot + cooldowns) before it is
	// claimed again; without an installed Gate it stays queued (fail-closed, Issue #56 §3.2).
	ungatedEnforce := s.ungatedRequeueEnforce(gated)
	// retry_after is compared in Go (RFC3339Nano text does not sort reliably), so LIMIT 1
	// is only safe when no queued job carries one; otherwise a waiting job at the head
	// would shadow a claimable one.
	var waiting int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE status='queued' AND retry_after IS NOT NULL)`).Scan(&waiting); err != nil {
		return 0, nil, err
	}
	// A backed off or unavailable managed job at the head must not shadow younger jobs.
	var managed bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE status='queued' AND worktree_allocation_id <> '')`).Scan(&managed); err != nil {
		return 0, nil, err
	}
	q := `SELECT j.id, j.pool, j.agent, j.model, j.rate_limit_retries, j.retry_after, j.updated_at, j.host,
		coalesce(p.failures,0), coalesce(p.repair,0), coalesce(p.retry_at,0), j.worktree_allocation_id <> '',
		coalesce((SELECT state FROM worktree_allocations w WHERE w.id = j.worktree_allocation_id), ''),
		j.project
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
	if workspace == nil && len(blocked) == 0 && !gated && !ungatedEnforce && waiting == 0 && s.HostGateMode() != "enforce" && !s.PrepareRetryEnabled() && len(skip) == 0 && !managed && !s.enforceProjectBudget() {
		q += " LIMIT 1"
	}
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	byID := id != 0
	for rows.Next() {
		var pool, agent, model, host string
		var prep prepState
		var allocState, project string
		var retries int
		var retryAfter *string
		var updatedAt string
		if err := rows.Scan(&id, &pool, &agent, &model, &retries, &retryAfter, &updatedAt, &host, &prep.failures, &prep.repair, &prep.retryAt, &prep.managed, &allocState, &project); err != nil {
			return 0, nil, err
		}
		if _, ok := skip[id]; ok && !byID {
			continue
		}
		if reason, _ := s.hostGateReason(hosts[host], prep, now, false); reason != "" {
			if byID {
				return 0, nil, fmt.Errorf("%w: %s", ErrHostGateBlocked, reason)
			}
			continue
		}
		// Only the launcher can use a managed worktree, and only one that is not being removed.
		if prep.managed && ((workspace == nil && !byID) || (allocState != WorktreeReserved && allocState != WorktreePresent)) {
			continue
		}
		pool = s.cooldownPool(pool, agent, model)
		waitingRetry := false
		if retryAfter != nil {
			t, err := parseTime(*retryAfter)
			if err != nil {
				return 0, nil, fmt.Errorf("parse retry_after: %w", err)
			}
			waitingRetry = t.After(now)
		}
		if ungatedEnforce && retries > 0 {
			continue
		}
		var verdict *RequeueGateVerdict
		if gated && retries > 0 {
			v, ok := verdicts[id]
			if !ok || !v.Allow {
				// Fail closed: no verdict means the job was requeued after the evaluation.
				continue
			}
			// The verdict was evaluated before this transaction began. Honour it only
			// for the queue state it judged; if the job was claimed and requeued again
			// (or moved pools) since, skip it until a fresh evaluation decides.
			ut, err := parseTime(updatedAt)
			if err != nil {
				return 0, nil, fmt.Errorf("parse updated_at: %w", err)
			}
			if !v.matches(retries, pool, ut) {
				continue
			}
			target := pool
			if v.SelectedPool != "" {
				target = v.SelectedPool
			}
			if retry, _, cooldown := claimPoolConstraints(pool, target, waitingRetry, blocked); retry || cooldown {
				continue
			}
			if target != pool {
				verdict = &v
			}
		} else if retry, _, cooldown := claimPoolConstraints(pool, "", waitingRetry, blocked); retry || cooldown {
			continue
		}
		claimPool := pool
		if verdict != nil {
			claimPool = verdict.SelectedPool
		}
		if _, over := budgets.Reached(project)[claimPool]; over {
			continue // stays queued until the window resets (docs/29)
		}
		if workspace != nil {
			job, err := queryJobByID(ctx, conn, id)
			if err != nil {
				return 0, nil, err
			}
			key := s.workspaceKey(job)
			hold, err := findWorkspaceConflict(ctx, conn, id, key)
			if err != nil {
				return 0, nil, err
			}
			if hold != nil {
				continue
			}
			*workspace = key
		}
		return id, verdict, nil
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	return 0, nil, sql.ErrNoRows
}
