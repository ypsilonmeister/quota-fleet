package selector

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

var now = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func pool(weekly, short int) quota.PoolSnapshot {
	s := short
	return quota.PoolSnapshot{WeeklyRemainingPercent: weekly, ShortRemainingPercent: &s, MeasuredAt: now}
}

func snap(pools map[string]quota.PoolSnapshot) *quota.Snapshot {
	return &quota.Snapshot{MeasuredAt: now, Pools: pools}
}

func input(role, weight string, s *quota.Snapshot) Input {
	return Input{Role: role, Weight: weight, Usage: s, Eval: quota.EvalOptions{Now: now, StaleAfter: 45 * time.Minute}}
}

func TestSelectFollowsTableWhenHealthy(t *testing.T) {
	s := snap(map[string]quota.PoolSnapshot{"codex": pool(50, 50), "claude": pool(50, 50), "agy-gemini": pool(50, 50)})
	cases := []struct {
		role, weight, agent, model string
	}{
		{"", "", "codex", "gpt-6.2-sol"},
		{RoleImplement, WeightHeavy, "claude", "claude-opus-5-5"},
		{RoleReview, WeightLight, "agy", "gemini-4-neon-medium"},
		{RoleFix, WeightStandard, "codex", "gpt-6.2-sol"},
		{RoleJudge, WeightHeavy, "agy", "gemini-4-neon-xhigh"}, // docs/10 §4: judge routes to agy Gemini (Neon)
		{RoleMisc, WeightLight, "agy", "gemini-4-neon-medium"},
	}
	for _, c := range cases {
		got := Select(input(c.role, c.weight, s))
		if got.Agent != c.agent || got.Model != c.model || got.Fallback {
			t.Errorf("%s/%s = %+v, want %s/%s", c.role, c.weight, got, c.agent, c.model)
		}
	}
}

func TestSelectAvoidsExhaustedPoolAndRecordsWhy(t *testing.T) {
	s := snap(map[string]quota.PoolSnapshot{"codex": pool(0, 0), "claude": pool(50, 50), "agy-gemini": pool(40, 40)})
	got := Select(input(RoleImplement, WeightStandard, s))
	if got.Agent != "agy" || got.Pool != quota.PoolAgyGemini {
		t.Fatalf("got %+v, want agy on agy-gemini (codex exhausted)", got)
	}
	if got.Fallback {
		t.Errorf("a healthy candidate exists; must not be a fallback")
	}
	if !strings.Contains(got.Reason, "codex: exhausted(weekly") || !strings.Contains(got.Reason, "excluded") {
		t.Errorf("reason does not record the excluded pool: %s", got.Reason)
	}
}

func TestSelectStaleFallsBackToDefaultOrderWithReason(t *testing.T) {
	old := pool(50, 50)
	old.MeasuredAt = now.Add(-3 * time.Hour)
	s := snap(map[string]quota.PoolSnapshot{"codex": old, "claude": old, "agy-gemini": old})
	s.MeasuredAt = old.MeasuredAt
	got := Select(input(RoleImplement, WeightStandard, s))
	if got.Agent != "codex" || got.Model != "gpt-6.2-sol" || !got.Fallback {
		t.Fatalf("got %+v, want deterministic default codex/gpt-6.2-sol as fallback", got)
	}
	if !strings.Contains(got.Reason, "FALLBACK") || !strings.Contains(got.Reason, "stale") {
		t.Errorf("fallback reason missing: %s", got.Reason)
	}
}

func TestSelectMissingUsageFallsBack(t *testing.T) {
	in := input(RoleReview, WeightStandard, nil)
	in.UsageErr = errors.New("no such file")
	got := Select(in)
	if !got.Fallback || got.Agent != "codex" || !strings.Contains(got.Reason, "usage_unavailable") {
		t.Fatalf("got %+v", got)
	}
}

func TestSelectNeverOverridesExplicitFields(t *testing.T) {
	s := snap(map[string]quota.PoolSnapshot{"codex": pool(0, 0), "claude": pool(50, 50), "agy-gemini": pool(50, 50)})

	// Explicit agent only: model/pool filled from candidates of that agent.
	in := input(RoleImplement, WeightStandard, s)
	in.Agent = "claude"
	got := Select(in)
	if got.Agent != "claude" || got.Model != "claude-sonnet-5-5" || got.Pool != "claude" {
		t.Errorf("explicit agent: got %+v", got)
	}

	// Explicit exhausted pool is kept even though it is exhausted (Gate decides).
	in = input(RoleImplement, WeightStandard, s)
	in.Agent, in.Model = "codex", "gpt-6.2-sol"
	got = Select(in)
	if got.Agent != "codex" || got.Model != "gpt-6.2-sol" || got.Pool != "codex" {
		t.Errorf("explicit exhausted: got %+v", got)
	}

	// Explicit values outside the table are kept verbatim.
	in = input(RoleImplement, WeightStandard, s)
	in.Agent, in.Model = "custom", "my-model"
	got = Select(in)
	if got.Agent != "custom" || got.Model != "my-model" || !strings.Contains(got.Reason, "no table candidate") {
		t.Errorf("out-of-table: got %+v", got)
	}
}

func TestSelectAllExhaustedKeepsFirstCandidateForGate(t *testing.T) {
	s := snap(map[string]quota.PoolSnapshot{"codex": pool(0, 0), "claude": pool(0, 0), "agy-gemini": pool(0, 0)})
	got := Select(input(RoleImplement, WeightStandard, s))
	if got.Agent != "codex" || !got.Fallback || !strings.Contains(got.Reason, "all candidate pools exhausted") {
		t.Fatalf("got %+v", got)
	}
}

// Issue #42: the Selector shares the Gate's reading of a window whose reset has passed.
func TestSelectTreatsExpiredWindowAsHealthyLikeGate(t *testing.T) {
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	expired := pool(50, 0)
	expired.ShortResetAt = &past
	s := snap(map[string]quota.PoolSnapshot{"codex": expired, "claude": pool(50, 50), "agy-gemini": pool(50, 50)})
	if got := Select(input(RoleImplement, WeightStandard, s)); got.Pool != quota.PoolCodex || got.Fallback {
		t.Errorf("expired window: got %+v, want codex chosen as healthy", got)
	}

	expired.ShortResetAt = &future
	s.Pools["codex"] = expired
	if got := Select(input(RoleImplement, WeightStandard, s)); got.Pool != quota.PoolAgyGemini {
		t.Errorf("running window: got %+v, want codex excluded", got)
	}
}

func TestDefaults(t *testing.T) {
	d := Defaults("", "", "", nil)
	if d != DefaultCandidate {
		t.Errorf("Defaults() = %+v", d)
	}
	d = Defaults("claude", "", "", nil)
	if d.Agent != "claude" || d.Model != "" || d.Pool != "" {
		t.Errorf("explicit agent must not get a codex model/pool: %+v", d)
	}
}

func TestValidators(t *testing.T) {
	if !ValidRole("") || !ValidRole("review") || ValidRole("nope") || !ValidWeight("heavy") || ValidWeight("huge") {
		t.Error("validators misbehave")
	}
}

func TestCustomTableWideningSwitchTargetAndValidation(t *testing.T) {
	customA := Candidate{Agent: "claude", Model: "claude-custom-1", Pool: "custom-claude"}
	customB := Candidate{Agent: "codex", Model: "gpt-custom-1", Pool: "custom-codex"}
	customTable := map[string]map[string][]Candidate{
		RoleImplement: {
			WeightStandard: {customA},
			WeightHeavy:    {customB},
		},
	}
	if err := ValidateTable(customTable); err != nil {
		t.Fatalf("valid table rejected: %v", err)
	}
	if err := ValidateTable(nil); err == nil {
		t.Fatal("expected empty table error")
	}
	if err := ValidateTable(map[string]map[string][]Candidate{"bad": {WeightStandard: {customA}}}); err == nil {
		t.Fatal("expected unsupported role error")
	}
	if err := ValidateTable(map[string]map[string][]Candidate{RoleImplement: {"bad": {customA}}}); err == nil {
		t.Fatal("expected unsupported weight error")
	}
	if err := ValidateTable(map[string]map[string][]Candidate{RoleImplement: {WeightStandard: {{Agent: "codex"}}}}); err == nil {
		t.Fatal("expected incomplete candidate error")
	}

	s := snap(map[string]quota.PoolSnapshot{
		"custom-claude": pool(50, 50),
		"custom-codex":  pool(60, 60),
	})
	// fix falls back to implement row in custom table.
	in := input(RoleFix, WeightStandard, s)
	in.Table = customTable
	got := Select(in)
	if got.Candidate != customA {
		t.Fatalf("custom fix fallback = %+v, want %+v", got.Candidate, customA)
	}

	// Widening searches customTable candidates (not built-in allCandidates).
	in = input(RoleImplement, WeightStandard, s)
	in.Table = customTable
	in.Agent = "codex"
	got = Select(in)
	if got.Candidate != customB {
		t.Fatalf("custom widening = %+v, want %+v", got.Candidate, customB)
	}

	// SwitchTargetWithTable uses customTable.
	s.Pools["custom-claude"] = pool(0, 0)
	alt, ok := SwitchTargetWithTable(customTable, RoleFix, WeightStandard, customA, s, quota.EvalOptions{Now: now, StaleAfter: 45 * time.Minute})
	if !ok || alt != customB {
		t.Fatalf("SwitchTargetWithTable = (%+v, %t), want (%+v, true)", alt, ok, customB)
	}
}

func TestSelectApplyPace(t *testing.T) {
	wReset := now.Add(72 * time.Hour)
	sReset := now.Add(4 * time.Hour)
	mkPool := func(pct int) quota.PoolSnapshot {
		return quota.PoolSnapshot{
			WeeklyRemainingPercent: pct,
			WeeklyResetAt:          &wReset,
			ShortRemainingPercent:  &pct,
			ShortResetAt:           &sReset,
			MeasuredAt:             now,
		}
	}
	s := snap(map[string]quota.PoolSnapshot{
		quota.PoolCodex:     mkPool(50),
		quota.PoolAgyGemini: mkPool(90),
		quota.PoolClaude:    mkPool(50),
	})
	in := input(RoleImplement, WeightStandard, s)
	in.PaceLoad = map[string]int{quota.PoolCodex: 5, quota.PoolAgyGemini: 0, quota.PoolClaude: 5}

	shadowOnly := Select(in)
	if shadowOnly.Pool != quota.PoolCodex || shadowOnly.Shadow == nil || shadowOnly.Shadow.Pool != quota.PoolAgyGemini {
		t.Fatalf("shadow-only = %+v (shadow=%+v)", shadowOnly.Candidate, shadowOnly.Shadow)
	}

	in.ApplyPace = true
	applied := Select(in)
	if applied.Pool != quota.PoolAgyGemini {
		t.Fatalf("apply-pace selected = %+v, want agy-gemini", applied.Candidate)
	}
	if !strings.Contains(applied.Reason, "pace_applied") {
		t.Fatalf("expected pace_applied in reason, got %s", applied.Reason)
	}
	if applied.PaceDiff == "" {
		t.Fatalf("expected PaceDiff to record difference from table order")
	}
}
