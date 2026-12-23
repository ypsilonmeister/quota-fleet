package quota

import (
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func scheduledPool(t *testing.T, reserve float64) config.PoolConfig {
	t.Helper()
	cfg := &config.Config{Pools: map[string]config.PoolConfig{"p": {Schedule: &config.PoolSchedule{
		Timezone: "UTC", Profiles: []config.ScheduleProfile{
			{Name: "day", Days: []string{"mon"}, Start: "09:00", End: "18:00", ReservePercent: &reserve},
		}}}}}
	_ = cfg.Validate() // the minimal config has unrelated errors
	return cfg.Pools["p"]
}

func TestPaceSchedule(t *testing.T) {
	day := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	night := day.Add(8 * time.Hour)
	pool := scheduledPool(t, 20)
	rank := func(now time.Time, hours int, status PoolHealthStatus, pool config.PoolConfig) PaceRanking {
		reset := now.Add(time.Duration(hours) * time.Hour)
		evals := []PoolEvaluation{{Pool: "p", Status: status, Snapshot: &PoolSnapshot{WeeklyRemainingPercent: 10, WeeklyResetAt: &reset}}}
		return RankHealthy(evals, EvalOptions{Now: now, Pools: map[string]config.PoolConfig{"p": pool}}, config.PaceConfig{}, nil)
	}
	for _, tc := range []struct {
		now   time.Time
		hours int
		want  string
	}{
		{day, 100, "pace_shadow current=p shadow=p mode=equal candidates=[p(pace=-0.1680 floored=true weekly_floored=true short_floored=false in_band=true load=0 profile=day reserve=20 static_weekly_floored=false)]"},
		{night, 100, "pace_shadow current=p shadow=p mode=equal candidates=[p(pace=0.1344 floored=false weekly_floored=false short_floored=false in_band=true load=0 profile=none reserve=0 static_weekly_floored=false)]"},
		// The reserve is waived within two hours of the reset.
		{day, 2, "pace_shadow current=p shadow=p mode=urgent candidates=[p(pace=6.7200 floored=false weekly_floored=false short_floored=false in_band=true load=0 profile=day reserve=20 static_weekly_floored=false)]"},
		{day, 100, ""},
	} {
		p := pool
		if tc.want == "" { // unresolved schedule behaves as no schedule
			p = config.PoolConfig{Schedule: &config.PoolSchedule{Timezone: "UTC"}}
			tc.want = rank(tc.now, tc.hours, PoolHealthy, config.PoolConfig{}).Describe("p", "p")
		}
		if got := rank(tc.now, tc.hours, PoolHealthy, p).Describe("p", "p"); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
	for _, status := range []PoolHealthStatus{PoolExhausted, PoolUnknown, PoolCooldown, PoolUnmeasured} {
		for _, now := range []time.Time{day, night} {
			if got := rank(now, 100, status, pool); got.Index != -1 {
				t.Errorf("%s became eligible: %+v", status, got)
			}
		}
	}
}
