package usagestats

import (
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

var base = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

func at(min int) time.Time { return base.Add(time.Duration(min) * time.Minute) }

func measurement(pool, account string, min int, weekly float64) *store.UsageMeasurement {
	reset, short := "2026-12-27T00:00:00Z", weekly
	return &store.UsageMeasurement{Pool: pool, Status: "ok", MeasuredAt: at(min), WeeklyRemainingPct: &weekly,
		ShortRemainingPct: &short, ResetAt: &reset, ShortResetAt: &reset, AccountFP: &account, Granularity: "integer_percent"}
}

// done is a finished implement job that used delta points between start and end.
func done(id int64, start, end int, delta float64) store.UsageSampleJob {
	claimed := at(start)
	completed := at(end)
	return store.UsageSampleJob{Step: "implement", Job: &store.Job{ID: id, Status: store.StatusDone, Agent: "claude",
		Model: "m", ClaimedAt: &claimed, CompletedAt: &completed, UpdatedAt: completed,
		UsageStart: measurement("claude", "a", start, 50), UsageEnd: measurement("claude", "a", end, 50-delta)}}
}

func other(id int64, status store.Status, pool string, start, end int) store.UsageSampleJob {
	claimed := at(start)
	return store.UsageSampleJob{Job: &store.Job{ID: id, Status: status, Pool: pool, ClaimedAt: &claimed, UpdatedAt: at(end)}}
}

func one(t *testing.T, jobs []store.UsageSampleJob, launches []store.LaunchPoint) store.UsageStat {
	t.Helper()
	res := Aggregate(jobs, launches, Options{Now: at(1000), Window: 14 * 24 * time.Hour, Pools: map[string]config.PoolConfig{}})
	if len(res.Stats) != 1 {
		t.Fatalf("stats: %+v", res.Stats)
	}
	return res.Stats[0]
}

func TestMedianAndExclusions(t *testing.T) {
	crossed := done(4, 100, 110, 1)
	reset := "2026-11-03T00:00:00Z"
	crossed.Job.UsageEnd.ResetAt, crossed.Job.UsageEnd.ShortResetAt = &reset, &reset
	increased := done(5, 120, 130, -3)
	oldAccount := done(6, -20, -10, 9)
	b := "b"
	oldAccount.Job.UsageStart.AccountFP, oldAccount.Job.UsageEnd.AccountFP = &b, &b
	u := one(t, []store.UsageSampleJob{done(1, 0, 10, 1), done(2, 20, 30, 2), done(3, 40, 50, 6), crossed, increased, oldAccount}, nil)
	if u.SoloWeekly != (store.WindowStat{N: 3, Median: 2, Max: 6}) || u.AllWeekly.N != 3 || u.StepKind != "implement" {
		t.Fatalf("%+v", u)
	}
}

func TestOverlap(t *testing.T) {
	for name, tc := range map[string]struct {
		others   []store.UsageSampleJob
		launches []store.LaunchPoint
		solo     int
	}{
		"touching boundary":        {others: []store.UsageSampleJob{other(2, store.StatusFailed, "claude", 20, 30)}, solo: 1},
		"other pool":               {others: []store.UsageSampleJob{other(2, store.StatusDone, "codex", 12, 18)}, solo: 1},
		"failed without completed": {others: []store.UsageSampleJob{other(2, store.StatusFailed, "claude", 5, 12)}},
		"cancelled":                {others: []store.UsageSampleJob{other(2, store.StatusCancelled, "claude", 12, 18)}},
		"claimed":                  {others: []store.UsageSampleJob{other(2, store.StatusClaimed, "claude", 5, 5)}},
		"queued has no interval":   {others: []store.UsageSampleJob{other(2, store.StatusQueued, "claude", 12, 18)}, solo: 1},
		"waiting has no interval":  {others: []store.UsageSampleJob{other(2, store.StatusWaiting, "claude", 12, 18)}, solo: 1},
		"earlier attempt inside": {others: []store.UsageSampleJob{other(2, store.StatusDone, "claude", 500, 510)},
			launches: []store.LaunchPoint{{JobID: 2, CreatedAt: at(15)}, {JobID: 2, CreatedAt: at(500)}}},
		"idle wait between attempts": {others: []store.UsageSampleJob{other(2, store.StatusDone, "claude", 500, 510)},
			launches: []store.LaunchPoint{{JobID: 2, CreatedAt: at(1)}, {JobID: 2, CreatedAt: at(500)}}, solo: 1},
		"requeued attempt": {others: []store.UsageSampleJob{other(2, store.StatusQueued, "claude", 0, 0)},
			launches: []store.LaunchPoint{{JobID: 2, CreatedAt: at(15)}}},
	} {
		t.Run(name, func(t *testing.T) {
			u := one(t, append([]store.UsageSampleJob{done(1, 10, 20, 1)}, tc.others...), tc.launches)
			if u.SoloWeekly.N != tc.solo || u.AllWeekly.N != 1 {
				t.Fatalf("solo=%d all=%d", u.SoloWeekly.N, u.AllWeekly.N)
			}
		})
	}
}

// A requeued claim that the job no longer shows still makes an overlapping sample mixed.
func TestRecordedAttemptOverlaps(t *testing.T) {
	jobs := []store.UsageSampleJob{done(1, 10, 20, 1), other(2, store.StatusQueued, "claude", 0, 0)}
	for name, tc := range map[string]struct {
		a    store.AttemptInterval
		solo int
	}{
		"started before, ran into": {a: store.AttemptInterval{JobID: 2, Pool: "claude", Start: at(5), End: at(12)}},
		"open":                     {a: store.AttemptInterval{JobID: 2, Pool: "claude", Start: at(5)}},
		"ended before":             {a: store.AttemptInterval{JobID: 2, Pool: "claude", Start: at(1), End: at(9)}, solo: 1},
		"own earlier claim":        {a: store.AttemptInterval{JobID: 1, Pool: "claude", Start: at(1), End: at(15)}, solo: 1},
	} {
		res := Aggregate(jobs, nil, Options{Now: at(1000), Attempts: []store.AttemptInterval{tc.a}})
		if len(res.Stats) != 1 || res.Stats[0].SoloWeekly.N != tc.solo || res.Stats[0].AllWeekly.N != 1 {
			t.Errorf("%s: %+v", name, res.Stats)
		}
	}
}

// The record of a job's last claim starts before its measurement; it must not widen the
// interval the job already gives.
func TestRecordedLastAttemptIsNotAddedTwice(t *testing.T) {
	a, b := done(1, 10, 20, 1), done(2, 21, 30, 1)
	a.Job.ClaimedBy, b.Job.ClaimedBy = "a", "b"
	a.Job.UsageStart.ClaimNonce, a.Job.UsageEnd.ClaimNonce = store.ClaimNonce("a"), store.ClaimNonce("a")
	b.Job.UsageStart.ClaimNonce, b.Job.UsageEnd.ClaimNonce = store.ClaimNonce("b"), store.ClaimNonce("b")
	claimed := at(19)
	b.Job.ClaimedAt = &claimed
	res := Aggregate([]store.UsageSampleJob{a, b}, nil, Options{Now: at(1000), Attempts: []store.AttemptInterval{
		{JobID: 1, ClaimNonce: store.ClaimNonce("a"), Pool: "claude", Start: at(10), End: at(20)},
		{JobID: 2, ClaimNonce: store.ClaimNonce("b"), Pool: "claude", Start: at(19), End: at(30)},
	}})
	if len(res.Stats) != 1 || res.Stats[0].SoloWeekly.N != 2 || res.Stats[0].AllWeekly.N != 2 {
		t.Fatalf("%+v", res.Stats)
	}
}

func TestClaimNonceMismatchIsIgnored(t *testing.T) {
	// A measurement of an earlier claim does not widen the interval of the last one.
	stale := other(2, store.StatusFailed, "claude", 30, 40)
	stale.Job.ClaimedBy = "now"
	stale.Job.UsageStart = &store.UsageMeasurement{Pool: "claude", MeasuredAt: at(0), ClaimNonce: "old"}
	if u := one(t, []store.UsageSampleJob{done(1, 10, 20, 1), stale}, nil); u.SoloWeekly.N != 1 {
		t.Fatalf("%+v", u)
	}
}

func TestStepKind(t *testing.T) {
	for _, tc := range []struct {
		step  string
		round int
		want  string
	}{{"review", 1, "review"}, {"review", 2, "review_r2"}, {"design_review", 0, "design_review"}, {"design_review", 1, "design_review_r2"}, {"fix", 2, "fix"}} {
		if got := StepKind(tc.step, tc.round); got != tc.want {
			t.Errorf("%s/%d = %s", tc.step, tc.round, got)
		}
	}
}
