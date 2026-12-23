package selector

import (
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func TestSelectKeepsProjectBudgetCandidate(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	block := quota.BudgetState{Project: "p", Cap: 1, Used: 2, ResetAt: now.Add(time.Hour)}
	budgets := map[string]quota.BudgetState{}
	for _, pool := range []string{quota.PoolCodex, quota.PoolClaude, quota.PoolAgyGemini} {
		b := block
		b.Pool = pool
		budgets[pool] = b
	}
	cooling := map[string]quota.CooldownState{quota.PoolCodex: {Pool: quota.PoolCodex, ActiveUntil: now.Add(time.Hour), ConsecutiveHits: 1}}
	for name, cooldowns := range map[string]map[string]quota.CooldownState{"budget only": nil, "with cooldown": cooling} {
		for _, weight := range []string{WeightStandard, WeightLight} {
			in := Input{Role: RoleReview, Weight: weight, Eval: quota.EvalOptions{Now: now, Budgets: budgets, Cooldowns: cooldowns, PreserveCooldown: true}}
			if weight == WeightLight {
				in.ReviewOf = &Candidate{Agent: "claude", Model: "claude-sonnet-5-5"}
			}
			res := Select(in)
			if res.Abstain || res.ReviewBlocked || res.Pool == "" {
				t.Errorf("%s weight=%s: %+v", name, weight, res)
			}
		}
	}
	// A healthy candidate still wins.
	delete(budgets, quota.PoolClaude)
	reset := now.Add(time.Hour)
	short := 90
	snap := &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
		quota.PoolClaude: {WeeklyRemainingPercent: 50, WeeklyResetAt: &reset, ShortRemainingPercent: &short, MeasuredAt: now},
	}}
	res := Select(Input{Role: RoleReview, Usage: snap, Eval: quota.EvalOptions{Now: now, Budgets: budgets}})
	if res.Pool != quota.PoolClaude {
		t.Errorf("healthy: %+v", res)
	}
}
