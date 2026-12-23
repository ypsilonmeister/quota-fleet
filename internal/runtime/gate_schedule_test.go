package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Periodic and manual release record the profile, survive a restart and leave
// claimed jobs alone across a profile boundary.
func TestGateReleasePaceSchedule(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 17, 59, 0, 0, time.UTC) // Monday
	run := func() []string {
		cfg, err := config.Parse([]byte(`pools:
  codex:
    schedule:
      timezone: UTC
      profiles:
        - {name: day, days: [mon], start: "09:00", end: "18:00", reserve_percent: 50}
`))
		if err != nil {
			t.Fatal(err)
		}
		_ = cfg.Validate() // the minimal config has unrelated errors
		st, _ := openTestStore(t, "schedule")
		if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "running", Title: "t"}); err != nil {
			t.Fatal(err)
		}
		claimed, ok, err := st.Claim(ctx, 1)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		clock := now
		checker := NewGateChecker(GateCheckerOptions{
			Store: st, GateMode: config.GateModeEnforce, Pools: cfg.Pools, Pace: config.PaceConfig{Mode: "shadow"},
			Now: func() time.Time { return clock }, Logger: discardLogger(),
			SnapshotLoader: func() (*quota.Snapshot, error) {
				short := 50
				return &quota.Snapshot{MeasuredAt: clock, Pools: map[string]quota.PoolSnapshot{
					"codex": {WeeklyRemainingPercent: 40, ShortRemainingPercent: &short, MeasuredAt: clock},
				}}, nil
			},
		})
		hold := func(id string) *store.HeldJob {
			held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: id, Pool: "codex", Payload: store.CreateJobParams{RequestID: id, Title: id}})
			if err != nil {
				t.Fatal(err)
			}
			return held
		}
		var reasons []string
		record := func() {
			decisions, err := st.ListGateDecisions(ctx, 1)
			if err != nil || len(decisions) != 1 {
				t.Fatal(decisions, err)
			}
			reasons = append(reasons, decisions[0].Reason)
		}
		hold("periodic")
		if err := checker.CheckOnce(ctx); err != nil {
			t.Fatal(err)
		}
		record()
		clock = now.Add(time.Minute)
		if res, err := checker.ReleaseByID(ctx, hold("manual").ID); err != nil || !res.Released {
			t.Fatal(res, err)
		}
		record()
		if err := checker.CheckOnce(ctx); err != nil {
			t.Fatal(err)
		}
		job, err := st.GetJob(ctx, claimed.ID)
		if err != nil || job.Status != claimed.Status || job.Attempts != claimed.Attempts {
			t.Fatalf("claimed job changed: %+v %v", job, err)
		}
		return reasons
	}

	first, again := run(), run()
	for i, want := range []string{"profile=day reserve=50 static_weekly_floored=false", "profile=none reserve=0 static_weekly_floored=false"} {
		if !strings.Contains(first[i], want) || first[i] != again[i] {
			t.Errorf("reason %q / %q, want %q", first[i], again[i], want)
		}
	}
}
