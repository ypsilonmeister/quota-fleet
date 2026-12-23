package store

import (
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func TestGatePaceProfiles(t *testing.T) {
	entry := GatePaceEntry{Pools: map[string]*GatePacePool{}}
	for _, reserve := range []float64{0, 2.5, 0.00001, 100} {
		ranking := quota.PaceRanking{Mode: "equal", Candidates: []quota.PaceCandidate{
			{Pool: "a", Profile: "day", ReservePercent: reserve, Floored: true, WeeklyFloored: true},
		}}
		entry.observe("dry-run", "a", ranking.Describe("a", "a"))
	}
	duplicate := quota.PaceRanking{Mode: "equal", Candidates: []quota.PaceCandidate{
		{Pool: "a", Profile: "day"}, {Pool: "a", Profile: "day"}, {Pool: "b"},
	}}
	entry.observe("enforce", "a", duplicate.Describe("a", "a"))
	if entry.ShadowSamples != 5 {
		t.Fatalf("shadow samples = %d", entry.ShadowSamples)
	}
	if got := *entry.Profiles["a/day"]; got != (GatePaceProfile{Eligible: 5, WeeklyFloored: 4, FloorChanged: 4}) || len(entry.Profiles) != 1 {
		t.Fatalf("profiles = %+v", got)
	}

	line := duplicate.Describe("a", "a")
	for _, broken := range []string{
		strings.ReplaceAll(line, " static_weekly_floored=false", ""),
		strings.ReplaceAll(line, " reserve=0", ""),
		strings.ReplaceAll(line, " weekly_floored=false short_floored=false", ""),
	} {
		entry.observe("enforce", "a", broken)
	}
	if entry.ShadowSamples != 5 {
		t.Fatalf("partial lines were counted: %d", entry.ShadowSamples)
	}
}
