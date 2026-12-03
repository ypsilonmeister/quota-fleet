package store

import (
	"context"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func TestSummarizeGatePace(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	job, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "pace", Title: "Pace"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 1, 1, 0, 0, 1, time.UTC)
	end := start.Add(time.Second)
	single := quota.PaceRanking{Mode: "equal", Candidates: []quota.PaceCandidate{{Pool: "a"}}}
	multi := quota.PaceRanking{Mode: "urgent", Candidates: []quota.PaceCandidate{
		{Pool: "a", Floored: true, WeeklyFloored: true, ShortFloored: true},
		{Pool: "b", InBand: true},
	}}
	legacy := "pace_shadow current=a shadow=a mode=equal candidates=[a(pace=0.0000 floored=true in_band=true load=0)]"
	for _, tc := range []struct {
		at                 time.Time
		held, mode, reason string
	}{
		{start.Add(-time.Nanosecond), "", "enforce", single.Describe("a", "a")},
		{start, "", "enforce", single.Describe("a", "a")},
		{start, "", "enforce", "no shadow"},
		{start, "periodic", "enforce", GatePeriodicReleasePrefix + " healthy; " + multi.Describe("a", "b")},
		{start, "periodic", "enforce", GatePeriodicReleasePrefix + " " + single.Describe("a", "a")},
		{start, "manual", "enforce", GateManualReleasePrefix + " " + multi.Describe("a", "b")},
		{start, "historical", "enforce", legacy},
		{start, "", "dry-run", multi.Describe("a", "b")},
		{start, "", "enforce", "rate_limit_requeue_failover: " + multi.Describe("a", "b")},
		{start, "", "enforce", gateAgentReassignPrefix + " " + multi.Describe("a", "b")},
		{end.Add(-time.Nanosecond), "", "enforce", single.Describe("a", "a")},
		{end, "", "enforce", multi.Describe("a", "b")},
	} {
		_, err := st.RecordGateDecision(ctx, GateDecision{
			JobID: job.ID, HeldID: tc.held, Mode: tc.mode, Decision: "would_pass",
			SelectedPool: "a", Reason: tc.reason, DecidedAt: tc.at,
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	report, err := st.SummarizeGatePace(ctx, start, end)
	if err != nil {
		t.Fatal(err)
	}
	reg := report.Entries["registration"]
	if reg.Decisions != 4 || reg.ShadowSamples != 3 || reg.MultipleHealthy != 1 ||
		reg.ComparedToActual != 2 || reg.DifferentFromActual != 0 || reg.Pools["a"].Actual != 2 {
		t.Fatalf("registration = %+v, pool a = %+v", reg, reg.Pools["a"])
	}
	periodic := report.Entries["periodic_release"]
	if periodic.ShadowSamples != 2 || periodic.MultipleHealthy != 1 ||
		periodic.MultipleHealthyPercent == nil || *periodic.MultipleHealthyPercent != 50 ||
		periodic.DifferentFromActual != 1 || periodic.WeeklyFloored != 1 || periodic.ShortFloored != 1 {
		t.Fatalf("periodic release = %+v", periodic)
	}
	if got := *periodic.Pools["a"]; got != (GatePacePool{Eligible: 2, Actual: 2, Shadow: 1, MultiActual: 1}) {
		t.Errorf("periodic pool a = %+v", got)
	}
	if got := *periodic.Pools["b"]; got != (GatePacePool{Eligible: 1, Shadow: 1, MultiShadow: 1}) {
		t.Errorf("periodic pool b = %+v", got)
	}
	if manual := report.Entries["manual_release"]; manual.ShadowSamples != 1 || manual.DifferentFromActual != 1 {
		t.Errorf("manual release = %+v", manual)
	}
	if historical := report.Entries["unclassified_release"]; historical.UnspecifiedFloor != 1 ||
		historical.WeeklyFloored != 0 || historical.ShortFloored != 0 {
		t.Errorf("unclassified release = %+v", historical)
	}
	if other := report.Entries["other"]; other.Decisions != 2 || other.ShadowSamples != 2 {
		t.Errorf("other = %+v", other)
	}
}

func TestGatePaceSingleHealthy(t *testing.T) {
	entry := GatePaceEntry{Pools: map[string]*GatePacePool{}}
	ranking := quota.PaceRanking{Mode: "equal", Candidates: []quota.PaceCandidate{{Pool: "a"}}}
	entry.observe("enforce", "a", ranking.Describe("a", "a"))
	if entry.ShadowSamples != 1 || entry.ComparedToActual != 1 || entry.MultipleHealthy != 0 ||
		entry.DifferentFromActual != 0 || entry.WeeklyFloored != 0 || entry.ShortFloored != 0 {
		t.Fatalf("single candidate = %+v", entry)
	}
}
