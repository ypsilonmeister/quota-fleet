package quota

import (
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

var budgetT0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func minute(n int) time.Time { return budgetT0.Add(time.Duration(n) * time.Minute) }

func sample(at int, rem float64, fp string, reset time.Time) *UsageSample {
	return &UsageSample{OK: true, MeasuredAt: minute(at), WeeklyRemaining: &rem, AccountFP: fp, ResetAt: reset}
}

func attempt(id int64, project string, from, to int, startRem, endRem float64) UsageAttempt {
	reset := budgetT0.Add(72 * time.Hour)
	return UsageAttempt{JobID: id, Project: project, StartedAt: minute(from), EndedAt: minute(to),
		Start: sample(from, startRem, "a", reset), End: sample(to, endRem, "a", reset)}
}

func near(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func TestPoolUsageSharesOverlaps(t *testing.T) {
	u := ComputePoolUsage([]UsageAttempt{attempt(1, "A", 0, 10, 100, 90), attempt(2, "B", 5, 15, 96, 88)}, minute(20))
	a, b := u.Projects["A"], u.Projects["B"]
	near(t, "A used", a.Used, 7)
	near(t, "A min", a.Min, 4)
	near(t, "A max", a.Max, 10)
	near(t, "B used", b.Used, 5)
	near(t, "B min", b.Min, 2)
	near(t, "B max", b.Max, 8)
	if u.Status != UsageOK {
		t.Errorf("status = %s", u.Status)
	}
	// Concurrency inside one project carries no error.
	same := ComputePoolUsage([]UsageAttempt{attempt(1, "A", 0, 10, 100, 90), attempt(2, "A", 5, 15, 96, 88)}, minute(20)).Projects["A"]
	near(t, "same used", same.Used, 12)
	near(t, "same min", same.Min, 12)
	near(t, "same max", same.Max, 12)
}

func TestPoolUsageEdges(t *testing.T) {
	now := minute(100)
	reset := budgetT0.Add(72 * time.Hour)
	// A recovered value and repeated integer readings are not counted twice; idle drops
	// belong to nobody.
	u := ComputePoolUsage([]UsageAttempt{attempt(1, "A", 0, 10, 50, 48), attempt(2, "A", 20, 30, 49, 47), attempt(3, "A", 50, 60, 40, 40)}, now)
	near(t, "used", u.Projects["A"].Used, 3)
	near(t, "unattributed", u.Unattributed, 7)

	// reset_at drifting by 50 minutes between neighbours keeps one window.
	drift := []UsageAttempt{attempt(1, "A", 0, 10, 100, 90), attempt(2, "B", 20, 30, 90, 90)}
	drift[0].End.ResetAt = reset.Add(50 * time.Minute)
	drift[1].Start.ResetAt = reset.Add(100 * time.Minute)
	drift[1].End.ResetAt = reset.Add(150 * time.Minute)
	near(t, "drift", ComputePoolUsage(drift, now).Projects["A"].Used, 10)

	// The window of the latest measurement wins, even when its reset_at is earlier.
	corrected := []UsageAttempt{attempt(1, "A", 0, 10, 100, 90), attempt(2, "B", 20, 30, 80, 75)}
	corrected[1].Start.ResetAt = reset.Add(-24 * time.Hour)
	corrected[1].End.ResetAt = reset.Add(-24 * time.Hour)
	cu := ComputePoolUsage(corrected, now)
	near(t, "old window", cu.Projects["A"].Used, 0)
	near(t, "new window", cu.Projects["B"].Used, 5)

	// Past reset_at frees the pool without a new measurement.
	after := ComputePoolUsage([]UsageAttempt{attempt(1, "A", 0, 10, 100, 60)}, reset.Add(time.Second))
	if after.Status != UsageNoData || after.Projects["A"].Used != 0 {
		t.Errorf("after reset = %+v", after)
	}
	if got := ComputePoolUsage([]UsageAttempt{{JobID: 1, StartedAt: minute(0)}}, now); got.Status != UsageNoData {
		t.Errorf("no points = %+v", got)
	}
	// A running attempt with only its start point is ok.
	running := UsageAttempt{JobID: 1, Project: "A", StartedAt: minute(0), Start: sample(0, 100, "a", reset)}
	if got := ComputePoolUsage([]UsageAttempt{running}, now); got.Status != UsageOK || got.Projects["A"].Running != 1 {
		t.Errorf("running = %+v", got)
	}
	// A missing end is partial; a later measurement still attributes the drop to it.
	missing := attempt(1, "A", 0, 10, 100, 0)
	missing.End = &UsageSample{MeasuredAt: minute(10)}
	mu := ComputePoolUsage([]UsageAttempt{missing, attempt(2, "B", 20, 30, 94, 94)}, now)
	if mu.Status != UsagePartial {
		t.Errorf("status = %s, want partial", mu.Status)
	}
	// End only is a point as well.
	endOnly := attempt(1, "A", 0, 10, 100, 90)
	endOnly.Start = nil
	eu := ComputePoolUsage([]UsageAttempt{endOnly, attempt(2, "B", 10, 20, 90, 80)}, now)
	near(t, "end only B", eu.Projects["B"].Used, 10)
}

func TestPoolUsageAccounts(t *testing.T) {
	now := minute(100)
	reset := budgetT0.Add(72 * time.Hour)
	b := attempt(2, "B", 0, 10, 100, 70)
	b.Start.AccountFP, b.End.AccountFP = "b", "b"
	two := []UsageAttempt{attempt(1, "A", 0, 10, 100, 90), b}
	u := ComputePoolUsage(two, now)
	near(t, "A", u.Projects["A"].Used, 10)
	near(t, "B", u.Projects["B"].Used, 30)

	switched := attempt(3, "C", 0, 10, 100, 90)
	switched.End.AccountFP = "b"
	su := ComputePoolUsage(append(two, switched), now)
	if su.Status != UsagePartial {
		t.Errorf("switch status = %s", su.Status)
	}
	// Per account the shares never exceed the observed drop.
	for _, p := range su.Projects {
		if p.Used > 30+1e-6 {
			t.Errorf("used above the observed drop: %+v", su.Projects)
		}
	}

	unknown := UsageAttempt{JobID: 4, Project: "D", StartedAt: minute(0), EndedAt: minute(10)}
	one := ComputePoolUsage([]UsageAttempt{attempt(1, "A", 0, 10, 100, 90), unknown}, now)
	near(t, "single series takes unknown", one.Projects["D"].Used, 5)
	many := ComputePoolUsage(append([]UsageAttempt{unknown}, two...), now)
	near(t, "several series ignore unknown", many.Projects["D"].Used, 0)
	if one.Status != UsagePartial || many.Status != UsagePartial {
		t.Errorf("unknown account status = %s %s", one.Status, many.Status)
	}
	_ = reset
}

func TestPoolUsageNeverExceedsObservedDrop(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	projects := []string{"", "A", "B", "C"}
	for round := range 300 {
		var attempts []UsageAttempt
		rem, lowest := 100.0, 100.0
		var all []UsageSample
		for i := range 8 {
			from := rng.Intn(100)
			attempts = append(attempts, attempt(int64(i), projects[rng.Intn(len(projects))], from, from+rng.Intn(20), 0, 0))
		}
		_ = all
		// One remaining value per instant, mostly falling.
		values := map[int]float64{}
		for at := range 121 {
			rem = math.Min(100, math.Max(0, rem-float64(rng.Intn(3))+float64(rng.Intn(8)/7)))
			values[at] = rem
			lowest = math.Min(lowest, rem)
		}
		for i := range attempts {
			for _, s := range []*UsageSample{attempts[i].Start, attempts[i].End} {
				v := values[int(s.MeasuredAt.Sub(budgetT0)/time.Minute)]
				s.WeeklyRemaining = &v
			}
		}
		u := ComputePoolUsage(attempts, minute(200))
		total := u.Unattributed
		for name, p := range u.Projects {
			total += p.Used
			if p.Min > p.Used+1e-6 || p.Used > p.Max+1e-6 {
				t.Fatalf("round %d %q: min %v used %v max %v", round, name, p.Min, p.Used, p.Max)
			}
		}
		if total > 100-lowest+1e-6 {
			t.Fatalf("round %d: total %v exceeds drop %v", round, total, 100-lowest)
		}
	}
}

func TestBudgetBoundary(t *testing.T) {
	if !BudgetReached(30, 30) || BudgetReached(29.9, 30) {
		t.Fatal("boundary")
	}
}

func TestGateProjectBudget(t *testing.T) {
	now := budgetT0
	reset := now.Add(24 * time.Hour)
	short := 90
	healthy := PoolSnapshot{WeeklyRemainingPercent: 80, WeeklyResetAt: &reset, ShortRemainingPercent: &short, MeasuredAt: now}
	exhausted := healthy
	exhausted.WeeklyRemainingPercent = 0
	snap := &Snapshot{MeasuredAt: now, GeneratedAt: now, Pools: map[string]PoolSnapshot{"a": healthy, "b": healthy, "x": exhausted}}
	pools := map[string]config.PoolConfig{"a": {}, "b": {}, "x": {}, "u": {Unmeasured: true}, "gone": {}}
	block := func(pool string) BudgetState {
		return BudgetState{Project: "fleet", Pool: pool, Cap: 30, Used: 31.2, ResetAt: reset}
	}
	for _, format := range []string{FormatLegacy, FormatV1} {
		opts := EvalOptions{Now: now, Format: format, Pools: pools, Budgets: map[string]BudgetState{"a": block("a")}}
		if got := EvaluateGate("a", []string{"b"}, snap, opts); got.SelectedPool != "b" {
			t.Errorf("%s alt: %+v", format, got)
		}
		for _, alts := range [][]string{nil, {"x"}, {"gone"}} {
			got := EvaluateGate("a", alts, snap, opts)
			if !ShouldHoldOnEnforce(got) {
				t.Errorf("%s alts=%v must hold: %+v", format, alts, got)
			}
		}
		got := EvaluateGate("a", nil, snap, opts)
		if got.BlockedBy != BlockedByBudget || !strings.HasPrefix(FormatHoldReason(got), "project_budget: project=fleet pool=a used=31.2% cap=30%") {
			t.Errorf("%s reason: %q %+v", format, FormatHoldReason(got), got)
		}
		// A stale or missing snapshot does not hide the block.
		if got := EvaluateGate("a", nil, nil, opts); !ShouldHoldOnEnforce(got) {
			t.Errorf("%s no snapshot: %+v", format, got)
		}
		// An unmeasured primary over budget is not bypassed.
		opts.Budgets = map[string]BudgetState{"u": block("u")}
		if got := EvaluateGate("u", nil, snap, opts); !ShouldHoldOnEnforce(got) {
			t.Errorf("%s unmeasured: %+v", format, got)
		}
		// Exhausted keeps its own status.
		opts.Budgets = map[string]BudgetState{"x": block("x")}
		if ev := EvaluatePool("x", snap, opts); ev.Status != PoolExhausted {
			t.Errorf("%s exhausted: %+v", format, ev)
		}
		// An expired block does nothing.
		late := opts
		late.Budgets = map[string]BudgetState{"a": {ResetAt: now}}
		if ev := EvaluatePool("a", snap, late); ev.Status != PoolHealthy {
			t.Errorf("%s expired: %+v", format, ev)
		}
	}
}

func TestEvaluateWithBudgetsShadowOnlyAnnotates(t *testing.T) {
	now := budgetT0
	reset := now.Add(24 * time.Hour)
	short := 90
	snap := &Snapshot{MeasuredAt: now, Pools: map[string]PoolSnapshot{"a": {WeeklyRemainingPercent: 80, WeeklyResetAt: &reset, ShortRemainingPercent: &short, MeasuredAt: now}}}
	budgets := map[string]BudgetState{"a": {Project: "p", Pool: "a", Cap: 1, Used: 2, ResetAt: reset}}
	eval := func(o EvalOptions) GateEvaluation { return EvaluateGate("a", nil, snap, o) }
	got := EvaluateWithBudgets(config.ProjectBudgetShadow, budgets, EvalOptions{Now: now}, eval)
	if got.Decision != DecisionWouldPass || got.SelectedPool != "a" || got.Reason != "" {
		t.Fatalf("shadow changed the verdict: %+v", got)
	}
	if !strings.HasPrefix(FormatDecisionReason(got), "project_budget_shadow: would_hold project_budget: project=p") {
		t.Fatalf("note = %q", FormatDecisionReason(got))
	}
	off := EvaluateWithBudgets(config.ProjectBudgetOff, budgets, EvalOptions{Now: now}, eval)
	if off.Decision != DecisionWouldPass || off.BudgetShadow != "" {
		t.Fatalf("off: %+v", off)
	}
}
