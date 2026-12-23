package store

import (
	"regexp"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func (r explainRead) poolEvidence(pool, source string, at *time.Time) ExplainEvidence {
	e := ExplainEvidence{Source: source, ObservedAt: at}
	if _, ok := r.opts.Quota.Pools[pool]; ok && pool != "" {
		e.Label = &pool
	} else if pool != "" {
		e.Classification = "pool_not_configured"
	}
	return e
}

func (r explainRead) cooldownReason(d *ExplainSubject, stage string, b cooldownBlock, applied bool) {
	dst, action := &d.Observations, "none"
	if applied {
		dst, action = &d.Blockers, "wait_dependency"
	}
	c := b.state
	e := r.poolEvidence(c.Pool, "pool_cooldowns", explainTime(c.TriggeredAt))
	code := "quota_probe_pending"
	if b.active {
		code = "quota_cooldown"
		e.NotBefore = explainTime(c.ActiveUntil)
	}
	addExplain(dst, stage, code, action, e)
	if b.active {
		r.snapshotRecovery(d, stage, c)
	}
}

func (r explainRead) snapshotRecovery(d *ExplainSubject, stage string, c quota.CooldownState) {
	opts := r.opts.Quota
	opts.Cooldowns = nil
	ev := quota.EvaluatePool(c.Pool, r.opts.Snapshot, opts)
	if quota.SnapshotRecovered(ev, r.opts.Snapshot, c) {
		measured := r.opts.Snapshot.MeasuredAt
		if ev.Snapshot != nil && !ev.Snapshot.MeasuredAt.IsZero() {
			measured = ev.Snapshot.MeasuredAt
		}
		e := r.poolEvidence(c.Pool, "usage_snapshot", explainTime(measured))
		addExplain(&d.Observations, stage, "quota_snapshot_recovered", "none", e)
	}
}

func (r explainRead) quotaGate(d *ExplainSubject, pool string, alts []string, release, applied bool, project string) (quota.GateEvaluation, error) {
	opts := r.opts.Quota.ForGate(release)
	budgets, err := r.reachedBudgets(project)
	if err != nil {
		return quota.GateEvaluation{}, err
	}
	opts.Budgets = budgets
	if err := r.readCooldowns(r.ctx, r.tx, &opts); err != nil {
		return quota.GateEvaluation{}, err
	}
	snap := r.opts.Snapshot
	eval := quota.EvaluateGate(pool, alts, snap, opts)
	stage := "claim"
	reject := quota.ShouldHoldOnEnforce(eval)
	if release {
		stage, reject = "release", !eval.CanRelease()
	}
	evidence := ExplainEvidence{Source: "usage_snapshot", State: string(eval.Decision), ObservedAt: eval.MeasuredAt, Bypassed: &eval.Bypassed}
	if eval.Decision == quota.DecisionWouldPass {
		evidence = r.poolEvidence(eval.SelectedPool, "usage_snapshot", eval.MeasuredAt)
		evidence.Bypassed = &eval.Bypassed
		addExplain(&d.Observations, stage, "quota_selected", "none", evidence)
	}
	candidates := append([]string{pool}, alts...)
	candidateIndex := make(map[string]int, len(candidates))
	for i, name := range candidates {
		name = strings.TrimSpace(name)
		if _, ok := candidateIndex[name]; !ok {
			candidateIndex[name] = i
		}
	}
	for _, ev := range eval.Pools {
		e := r.poolEvidence(ev.Pool, "usage_snapshot", eval.MeasuredAt)
		i := candidateIndex[ev.Pool]
		e.CandidateIndex = &i
		e.State = string(ev.Status)
		if ev.Snapshot != nil {
			e.ObservedAt = explainTime(ev.Snapshot.MeasuredAt)
		}
		if ev.Cooldown != nil {
			r.snapshotRecovery(d, stage, *ev.Cooldown)
		}
		dst, action := &d.Observations, "none"
		if applied && reject {
			dst, action = &d.Blockers, "wait_dependency"
		}
		switch ev.Status {
		case quota.PoolUnknown:
			unknownDst := dst
			if applied && !reject {
				unknownDst = &d.Unknowns
			}
			if e.Classification == "" {
				e.Classification = r.quotaReason(ev.Reason)
			}
			addExplain(unknownDst, stage, "quota_unknown", "unknown", e)
		case quota.PoolExhausted:
			e.Classification = explainQuotaWindow(ev.BlockedBy)
			if ev.Snapshot != nil && e.Classification == "" {
				e.Classification = "short"
				if strings.HasPrefix(ev.BlockedBy, "weekly,") {
					e.Classification = "both"
				}
			}
			if ev.Snapshot != nil {
				switch e.Classification {
				case "weekly":
					if !ev.Snapshot.WeeklyResetAtApprox {
						e.NotBefore = ev.Snapshot.WeeklyResetAt
					}
				case "short":
					if !ev.Snapshot.ShortResetAtApprox {
						e.NotBefore = ev.Snapshot.ShortResetAt
					}
				case "both":
					if w, sh := ev.Snapshot.WeeklyResetAt, ev.Snapshot.ShortResetAt; w != nil && sh != nil && !ev.Snapshot.WeeklyResetAtApprox && !ev.Snapshot.ShortResetAtApprox {
						e.NotBefore = w
						if sh.After(*w) {
							e.NotBefore = sh
						}
					}
				}
			}
			addExplain(dst, stage, "quota_exhausted", action, e)
		case quota.PoolBudget:
			r.budgetReason(dst, stage, action, *ev.Budget)
		case quota.PoolUnmeasured:
			addExplain(&d.Observations, stage, "quota_unmeasured", "none", e)
		}
		if ev.Cooldown != nil {
			cooldown := r.poolEvidence(ev.Pool, "pool_cooldowns", explainTime(ev.Cooldown.TriggeredAt))
			cooldown.CandidateIndex = &i
			cooldown.NotBefore = explainTime(ev.Cooldown.ActiveUntil)
			cooldown.State = string(quota.PoolCooldown)
			addExplain(dst, stage, "quota_cooldown", action, cooldown)
		}
	}
	if eval.Bypassed {
		for _, name := range eval.UndefinedPools {
			e := r.poolEvidence(name, "fleet_config", nil)
			i := candidateIndex[name]
			e.CandidateIndex = &i
			addExplain(&d.Observations, stage, "quota_unknown", "unknown", e)
		}
	}

	if len(eval.Pools) == 0 && eval.Decision == quota.DecisionUnknown {
		dst := &d.Unknowns
		if !applied {
			dst = &d.Observations
		} else if reject {
			dst = &d.Blockers
		}
		for i, name := range candidates {
			name = strings.TrimSpace(name)
			if name != "" {
				if _, ok := opts.Pools[name]; !ok {
					e := r.poolEvidence(name, "fleet_config", nil)
					e.CandidateIndex = &i
					addExplain(dst, stage, "quota_unknown", "unknown", e)
				}
			}
		}
		if len(eval.UndefinedPools) == 0 {
			evidence.Classification = r.quotaReason(eval.Reason)
			addExplain(dst, stage, "quota_unknown", "unknown", evidence)
		}
	}
	return eval, nil
}

// reachedBudgets returns the enforced budget blocks of project.
func (r explainRead) reachedBudgets(project string) (map[string]quota.BudgetState, error) {
	if project == "" || !r.enforceProjectBudget() {
		return nil, nil
	}
	b, err := r.projectBudgets(r.ctx, r.tx, r.now)
	return b.Reached(project), err
}

func (r explainRead) budgetReason(dst *[]ExplainReason, stage, action string, b quota.BudgetState) {
	e := r.poolEvidence(b.Pool, "usage_intervals", nil)
	used, limit := int(b.Used), int(b.Cap)
	e.Used, e.Limit, e.NotBefore = &used, &limit, explainTime(b.ResetAt)
	addExplain(dst, stage, quota.BlockedByBudget, action, e)
}

func (r explainRead) quotaReason(value string) string {
	if value == quota.ReasonSnapshotError {
		if r.opts.SnapshotError == nil && r.opts.Snapshot == nil {
			return "snapshot_missing"
		}
		if code := allowed(quota.ParseErrorCode(r.opts.SnapshotError), quota.ReasonFormatMismatch,
			"read_error", "invalid_json", "duplicate_key", "schema_violation"); code != "" {
			return code
		}
	}
	return safeQuotaReason(value)
}

func safeQuotaReason(value string) string {
	return allowed(value, quota.ReasonUnmeasured, quota.ReasonStale, quota.ReasonShortWindowNull,
		quota.ReasonShortWindowMissing, quota.ReasonShortWindowMismatch, quota.ReasonPoolNotFound,
		quota.ReasonPoolNotConfigured, quota.ReasonSnapshotError, quota.ReasonFormatMismatch,
		quota.ReasonTimestampFuture, quota.ReasonTimestampInconsistent, quota.ReasonCollectorError,
		quota.ReasonNoCandidatePools)
}

var explainShortWindow = regexp.MustCompile(`^[1-9][0-9]*[hm]$`)

func explainQuotaWindow(value string) string {
	if kind := allowed(value, "weekly", "short", "both", "cooldown"); kind != "" {
		return kind
	}
	short, both := strings.CutPrefix(value, "weekly,")
	if explainShortWindow.MatchString(short) {
		if both {
			return "both"
		}
		return "short"
	}
	return ""
}
