package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func (r explainRead) claim(d *ExplainSubject, j *Job, later bool) error {
	dst := &d.Blockers
	if later {
		dst = &d.Observations
	}
	hosts, err := r.hostGateStates(r.ctx, r.tx)
	if err != nil {
		return err
	}
	claimed, err := r.hostGateClaimed(r.ctx, r.tx, hosts)
	if err != nil {
		return err
	}
	if claimed >= r.opts.MaxClaimed {
		addExplain(dst, "claim", "global_capacity", "wait_dependency",
			ExplainEvidence{Source: "jobs", Used: &claimed, Limit: &r.opts.MaxClaimed})
	}
	if err = r.hostReasons(d, dst, j, hosts[j.Host], later); err != nil {
		return err
	}
	if err = r.schedulingReasons(d, dst, j, later); err != nil {
		return err
	}

	if !later && j.ID != 0 {
		if err = r.preconditionReason(d, j); err != nil {
			return err
		}
	}
	if !later {
		if err = r.claimQuota(d, j); err != nil {
			return err
		}
	}
	hold, err := findWorkspaceConflict(r.ctx, r.tx, j.ID, r.workspaceKey(j))
	if err != nil || hold == nil {
		return err
	}
	action := "operator_review"
	if hold.JobID != j.ID {
		var active bool
		err = r.tx.QueryRowContext(r.ctx, `SELECT EXISTS(SELECT 1 FROM jobs j
   JOIN host_gate_attempts a ON a.job_id=j.id AND a.token=j.claimed_by
   JOIN workspace_holds w ON w.job_id=j.id AND w.hold_id=? AND w.claim_token=j.claimed_by
   WHERE j.id=? AND j.status='claimed' AND j.claimed_by <> '' AND a.unknown=0)
   `, hold.HoldID, hold.JobID).Scan(&active)
		if err != nil {
			return err
		}
		if active {
			action = "wait_dependency"
		}
	}
	addExplain(dst, "claim", "workspace_conflict", action, ExplainEvidence{Source: "workspace_holds",
		JobID: &hold.JobID, ObservedAt: explainTime(hold.AcquiredAt)})
	return nil
}

// schedulingReasons explains the project limit and, for a queued job, its place in the
// priority order (docs/29). Both are silent while the feature is off.
func (r explainRead) schedulingReasons(d *ExplainSubject, dst *[]ExplainReason, j *Job, later bool) error {
	if mode := r.ProjectLimitsMode(); mode != config.SchedulingOff && j.Project != "" {
		used, err := projectUsage(r.ctx, r.tx)
		if err != nil {
			return err
		}
		if r.projectFull(used, j.Project) {
			if mode != config.SchedulingEnforce {
				dst = &d.Observations
			}
			n, limit := used[j.Project], 0
			limit, _ = r.config.ProjectLimit(j.Project)
			addExplain(dst, "claim", "project_capacity", "wait_dependency",
				ExplainEvidence{Source: "jobs", Label: &j.Project, Used: &n, Limit: &limit})
		}
	}
	if later || j.ID == 0 || r.PriorityMode() == config.SchedulingOff {
		return nil
	}
	rows, err := r.tx.QueryContext(r.ctx, `SELECT id, priority, created_at FROM jobs WHERE status='queued' ORDER BY created_at, id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	level := effectivePriority(j.Priority, j.CreatedAt, r.now, r.config.PriorityAging())
	ahead, older := 0, true
	for rows.Next() {
		var id int64
		var priority, at string
		if err := rows.Scan(&id, &priority, &at); err != nil {
			return err
		}
		if id == j.ID {
			older = false
			continue
		}
		created, err := parseTime(at)
		if err != nil {
			created = time.Time{}
		}
		if other := effectivePriority(priority, created, r.now, r.config.PriorityAging()); other > level || (other == level && older) {
			ahead++
		}
	}
	addExplain(&d.Observations, "claim", "priority_order", "none",
		ExplainEvidence{Source: "jobs", Classification: priorityName(level), Used: &ahead})
	return rows.Err()
}

func (r explainRead) hostReasons(d *ExplainSubject, dst *[]ExplainReason, j *Job, h HostGateState, later bool) error {
	var state prepState
	var prepReason string
	err := r.tx.QueryRowContext(r.ctx, "SELECT failures,repair,retry_at,reason FROM host_gate_preparations WHERE job_id=?", j.ID).
		Scan(&state.failures, &state.repair, &state.retryAt, &prepReason)
	state.managed = j.WorktreeAllocationID != ""
	failures, repair := state.failures, state.repair
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	e := ExplainEvidence{Source: "host_gate", ObservedAt: explainUnix(h.ObservedAt)}
	if r.config != nil {
		if _, ok := r.config.Hosts[j.Host]; ok {
			e.Label = &j.Host
		}
	}
	e.Attempts, e.Repair = &failures, &repair
	prep, _ := prepareGateReasonWith(h, state, r.now, r.prepareRetry)
	if prep == "prepare_review" {
		evidence := e
		evidence.Source, evidence.ObservedAt = "host_gate_preparations", nil
		evidence.Classification = prepReason
		addExplain(dst, "claim", prep, "operator_review", evidence)
	}
	backoff := r.prepareRetry && h.BackoffUntil > r.now.Unix()
	if backoff {
		evidence := e
		evidence.ObservedAt, evidence.NotBefore = explainUnix(h.BackoffAt), explainUnix(h.BackoffUntil)
		addExplain(dst, "claim", "prepare_backoff", "wait_dependency", evidence)
	}
	if state.managed && state.retryAt > r.now.Unix() {
		evidence := e
		evidence.Source, evidence.ObservedAt, evidence.NotBefore = "host_gate_preparations", nil, explainUnix(state.retryAt)
		evidence.Classification = prepReason
		addExplain(dst, "claim", "prepare_backoff", "wait_dependency", evidence)
	}

	mode := r.hostGateMode
	if h.Host == "" {
		if j.Host != "" {
			unknown := &d.Unknowns
			if later || mode == "report-only" {
				unknown = &d.Observations
			}
			e.Classification = "host_not_configured"
			if e.Label != nil {
				e.Classification = "missing"
			}
			addExplain(unknown, "claim", "host_observation_unknown", "unknown", e)
		}
		return nil
	}
	if mode != "enforce" && mode != "report-only" {
		return nil
	}
	if mode != "enforce" {
		dst = &d.Observations
	}
	if h.PausedAt != 0 {
		evidence := e
		evidence.ObservedAt = explainUnix(h.PausedAt)
		addExplain(dst, "claim", "host_paused", "operator_review", evidence)
	}
	reason, _ := hostReachabilityReason(h, r.now)
	switch reason {
	case "observation_stale":
		e.Classification = "stale"
		if h.ObservedAt == 0 {
			e.Classification = "missing"
		}
		addExplain(dst, "claim", "host_observation_unknown", "unknown", e)
	case "unreachable":
		addExplain(dst, "claim", "host_unreachable", "operator_review", e)
	case "reconciling":
		addExplain(dst, "claim", "host_reconciling", "operator_review", e)
	case "recovering":
		if !backoff || h.Successes < config.HostGateRecoveryThreshold {
			e.Attempts = &h.Successes
			addExplain(dst, "claim", "host_recovering", "operator_review", e)
		}
	}
	if h.Claimed >= h.Limit {
		evidence := ExplainEvidence{Source: "host_gate", Label: e.Label, Used: &h.Claimed, Limit: &h.Limit}
		addExplain(dst, "claim", "host_capacity", "wait_dependency", evidence)
	}
	return nil
}

func (r explainRead) claimQuota(d *ExplainSubject, j *Job) error {
	pool := r.cooldownPool(j.Pool, j.Agent, j.Model)
	gated := r.requeueGate.Load() != nil
	selected := ""
	checkPool := true
	if j.RateLimitRetries > 0 {
		if r.ungatedRequeueEnforce(gated) {
			addExplain(&d.Blockers, "claim", "requeue_gate_unavailable", "operator_review", ExplainEvidence{Source: "requeue_gate"})
		}
		if r.opts.GateMode == config.GateModeEnforce || r.ungatedRequeueEnforce(gated) {
			var alts []string
			if r.requeueFailover(pool) {
				alts = j.AltPools
			}
			if pool != "" || len(alts) > 0 {
				eval, err := r.quotaGate(d, pool, alts, false, gated, j.Project)
				if err != nil {
					return err
				}
				if gated {
					checkPool = !quota.ShouldHoldOnEnforce(eval)
					if eval.Decision == quota.DecisionWouldPass {
						selected = eval.SelectedPool
					}
				}
			}
		}
	}
	if !checkPool {
		return nil
	}
	blocked, err := r.blockedCooldownPools(r.ctx, r.tx, r.now, false, "")
	if err != nil {
		return err
	}
	waiting := j.RetryAfter != nil && j.RetryAfter.After(r.now)
	retry, b, cooldown := claimPoolConstraints(pool, selected, waiting, blocked)
	if retry {
		addExplain(&d.Blockers, "claim", "retry_after", "wait_dependency",
			ExplainEvidence{Source: "jobs", ObservedAt: explainTime(j.UpdatedAt), NotBefore: j.RetryAfter})
	}
	if cooldown {
		r.cooldownReason(d, "claim", b, true)
	}
	reached, err := r.reachedBudgets(j.Project)
	if err != nil {
		return err
	}
	target := pool
	if selected != "" {
		target = selected
	}
	reported := slices.ContainsFunc(d.Blockers, func(x ExplainReason) bool { return x.Code == quota.BlockedByBudget })
	if block, over := reached[target]; over && !reported {
		r.budgetReason(&d.Blockers, "claim", "wait_dependency", block)
	}
	return nil
}

func (r explainRead) execution(d *ExplainSubject, j *Job) error {
	var phase string
	var unknown bool
	var epoch int64
	err := r.tx.QueryRowContext(r.ctx, `SELECT phase,unknown,reconciled_epoch FROM host_gate_attempts
  WHERE job_id=? AND token=?`, j.ID, j.ClaimedBy).Scan(&phase, &unknown, &epoch)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	e := ExplainEvidence{Source: "jobs", ObservedAt: j.ClaimedAt}
	if p := allowed(phase, "preparing", phaseChecking, "intent", "acknowledged"); p != "" {
		e.Source, e.ObservedAt, e.Phase = "host_gate_attempts", nil, &p
		e.ClaimedAt = j.ClaimedAt
		addExplain(&d.Observations, "execution", p, "none", e)
	} else {
		addExplain(&d.Observations, "execution", "claimed", "none", e)
	}
	hosts, err := r.hostGateStates(r.ctx, r.tx)
	if err != nil {
		return err
	}
	h := hosts[j.Host]
	if h.unreconciled(unknown, epoch) {
		e := ExplainEvidence{Source: "host_gate", ObservedAt: explainUnix(h.ObservedAt), Classification: "isolation_epoch_mismatch"}
		switch {
		case unknown:
			e.Source, e.ObservedAt, e.Classification = "host_gate_attempts", nil, "attempt_unknown"
		case h.Probed && !h.Responded && h.ObservedAt != 0:
			e.Classification = "unreachable"
		}
		addExplain(&d.Unknowns, "execution", "execution_unknown", "unknown", e)
	}
	if phase == "intent" {
		if err := r.launchUnconfirmed(d, j, unknown); err != nil {
			return err
		}
	}
	var attempts int
	var next int64
	err = r.tx.QueryRowContext(r.ctx, `SELECT attempts,next_attempt_at FROM state_check_runs
  WHERE job_id=? AND claim_token=? AND passed=0`, j.ID, j.ClaimedBy).Scan(&attempts, &next)
	switch {
	case err == nil:
		addExplain(&d.Observations, "execution", "state_check_pending", "none",
			ExplainEvidence{Source: "state_check_runs", Attempts: &attempts, NotBefore: explainUnix(next)})
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	return nil
}

// launchUnconfirmed explains a fenced attempt whose launch could not be settled: the worker
// could not be asked, so the claim is kept because its CLI may still start.
func (r explainRead) launchUnconfirmed(d *ExplainSubject, j *Job, unknown bool) error {
	nonce := ClaimNonce(j.ClaimedBy)
	var fenced bool
	var revokeErr string
	err := r.tx.QueryRowContext(r.ctx, `SELECT fenced, revoke_error FROM launch_attempts WHERE job_id=? AND nonce=?`,
		j.ID, nonce).Scan(&fenced, &revokeErr)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!fenced || (!unknown && revokeErr == ""))) {
		return nil
	}
	if err != nil {
		return err
	}
	label := nonce
	addExplain(&d.Unknowns, "execution", "launch_unconfirmed", "resolve_stopped", ExplainEvidence{
		Source: "launch_attempts", ObservedAt: nil, ClaimedAt: j.ClaimedAt, Classification: "launch_unconfirmed",
		Label: &label, Nonce: nonce, Error: revokeErr,
		Next: fmt.Sprintf("restore the worker connection (it is retried automatically); if the worker process is gone, run `quota-fleet job resolve-stopped %d`", j.ID),
	})
	return nil
}

// preconditionReason reports a queued job waiting for its next precondition evaluation.
func (r explainRead) preconditionReason(d *ExplainSubject, j *Job) error {
	p, err := queryJobPreconditions(r.ctx, r.tx, j.ID)
	if err != nil || p == nil || p.NextAttemptAt <= r.now.Unix() {
		return err
	}
	// A job that did not fail itself was delayed by another job's App-wide failure.
	class, action, failures := "github_backoff", "wait_dependency", 0
	if p.State == PreconditionWaiting {
		class, failures = string(p.Reason), p.Failures
		if !p.Reason.Retryable() {
			action = "operator_review"
		}
	}
	addExplain(&d.Blockers, "claim", "precondition_waiting", action, ExplainEvidence{Source: "job_preconditions",
		Classification: class, Attempts: &failures, ObservedAt: explainUnix(p.ObservedAt), NotBefore: explainTime(time.Unix(p.NextAttemptAt, 0))})
	return nil
}

func (r explainRead) stalePrecondition(d *ExplainSubject, j *Job) error {
	p, err := queryJobPreconditions(r.ctx, r.tx, j.ID)
	if err != nil || p == nil || p.State != PreconditionStale || j.Status != StatusCancelled {
		return err
	}
	addExplain(&d.Observations, "lifecycle", p.Code, "terminal", ExplainEvidence{Source: "job_preconditions",
		Classification: string(p.Reason), ObservedAt: explainUnix(p.ObservedAt)})
	return nil
}
