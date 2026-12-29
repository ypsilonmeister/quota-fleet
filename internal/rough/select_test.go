package rough

import (
	"errors"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func intPtr(v int) *int { return &v }

func TestSelectInitialProvider_SoonestResetHealthy(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	resetEarly := now.Add(6 * time.Hour)
	resetLate := now.Add(48 * time.Hour)
	resetExhausted := now.Add(1 * time.Hour)

	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"linux1": {OS: "linux"},
		},
		Pools: map[string]config.PoolConfig{
			quota.PoolCodex:     {WeeklyHours: 168},
			quota.PoolAgyGemini: {WeeklyHours: 168},
			quota.PoolClaude:    {WeeklyHours: 168},
		},
	}
	snap := &quota.Snapshot{
		MeasuredAt:  now,
		GeneratedAt: now,
		Pools: map[string]quota.PoolSnapshot{
			quota.PoolCodex: {
				Status:                 "ok",
				WeeklyRemainingPercent: 0, // exhausted!
				ShortRemainingPercent:  intPtr(0),
				WeeklyResetAt:          &resetExhausted,
				ShortResetAt:           &resetExhausted,
				MeasuredAt:             now,
			},
			quota.PoolAgyGemini: {
				Status:                 "ok",
				WeeklyRemainingPercent: 80,
				ShortRemainingPercent:  intPtr(90),
				WeeklyResetAt:          &resetLate,
				MeasuredAt:             now,
			},
			quota.PoolClaude: {
				Status:                 "ok",
				WeeklyRemainingPercent: 60,
				ShortRemainingPercent:  intPtr(70),
				WeeklyResetAt:          &resetEarly, // soonest healthy reset!
				MeasuredAt:             now,
			},
		},
	}

	res, err := SelectInitialProvider(SelectInput{
		Host:     "linux1",
		Config:   cfg,
		Usage:    snap,
		Eval:     quota.EvalOptions{Now: now, Pools: cfg.Pools, Format: config.UsageFormatV1},
		GateMode: config.GateModeEnforce,
	})
	if err != nil {
		t.Fatalf("SelectInitialProvider error: %v", err)
	}
	if res.WaitForQuota {
		t.Fatalf("unexpected WaitForQuota: %+v", res)
	}
	if res.Pool != quota.PoolClaude || res.Agent != "claude" {
		t.Fatalf("got %s/%s (pool=%s), want claude on pool %s (soonest healthy reset)", res.Agent, res.Model, res.Pool, quota.PoolClaude)
	}
	if res.SelectionMode != SelectionApplied {
		t.Fatalf("selection_mode = %q, want %q", res.SelectionMode, SelectionApplied)
	}
}

func TestSelectInitialProvider_ExplicitAlwaysWins(t *testing.T) {
	cfg := &config.Config{
		Pools: map[string]config.PoolConfig{
			quota.PoolClaude: {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
		},
	}
	res, err := SelectInitialProvider(SelectInput{
		Host:   "linux1",
		Model:  "claude-opus-5-5",
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Agent != "claude" || res.Model != "claude-opus-5-5" || res.Pool != quota.PoolClaude || res.SelectionMode != SelectionExplicit {
		t.Fatalf("got %+v", res)
	}
}

func TestSelectInitialProvider_AllExhaustedEnforceWaitsWithoutLocking(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	reset := now.Add(2 * time.Hour)
	cfg := &config.Config{
		Pools: map[string]config.PoolConfig{
			quota.PoolCodex:     {WeeklyHours: 168},
			quota.PoolAgyGemini: {WeeklyHours: 168},
			quota.PoolClaude:    {WeeklyHours: 168},
		},
	}
	snap := &quota.Snapshot{
		MeasuredAt:  now,
		GeneratedAt: now,
		Pools: map[string]quota.PoolSnapshot{
			quota.PoolCodex:     {Status: "ok", WeeklyRemainingPercent: 0, ShortRemainingPercent: intPtr(0), WeeklyResetAt: &reset, ShortResetAt: &reset, MeasuredAt: now},
			quota.PoolAgyGemini: {Status: "ok", WeeklyRemainingPercent: 0, ShortRemainingPercent: intPtr(0), WeeklyResetAt: &reset, ShortResetAt: &reset, MeasuredAt: now},
			quota.PoolClaude:    {Status: "ok", WeeklyRemainingPercent: 0, ShortRemainingPercent: intPtr(0), WeeklyResetAt: &reset, ShortResetAt: &reset, MeasuredAt: now},
		},
	}
	res, err := SelectInitialProvider(SelectInput{
		Host:     "linux1",
		Config:   cfg,
		Usage:    snap,
		Eval:     quota.EvalOptions{Now: now, Pools: cfg.Pools, Format: config.UsageFormatV1},
		GateMode: config.GateModeEnforce,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.WaitForQuota || res.Agent != "" {
		t.Fatalf("expected WaitForQuota=true without locking provider, got %+v", res)
	}
}

func TestSelectInitialProvider_StaleSnapshotFallsBackDeterministically(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cfg := &config.Config{
		Pools: map[string]config.PoolConfig{
			quota.PoolCodex:     {WeeklyHours: 168},
			quota.PoolAgyGemini: {WeeklyHours: 168},
			quota.PoolClaude:    {WeeklyHours: 168},
		},
	}
	res, err := SelectInitialProvider(SelectInput{
		Host:     "linux1",
		Config:   cfg,
		Usage:    nil,
		UsageErr: errors.New("missing usage.json"),
		Eval:     quota.EvalOptions{Now: now, Pools: cfg.Pools, Format: config.UsageFormatV1},
		GateMode: config.GateModeOff,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.SelectionMode != SelectionFallback || res.Agent != "codex" {
		t.Fatalf("got %+v, want fallback to codex", res)
	}
}
