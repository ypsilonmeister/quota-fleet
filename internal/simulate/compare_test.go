package simulate

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func floatPtr(v float64) *float64 { return &v }

func TestConsumptionRecordedEstimatedAndUnmeasurable(t *testing.T) {
	from := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	to := from.Add(30 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	sReset := from.Add(4 * time.Hour)

	snap := makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex":      {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from},
		"claude":     {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from},
		"agy-gemini": {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from},
	})

	// 3 historical samples for claude/sonnet -> median weekly=4.0, short=10.0.
	// Only 2 historical samples for agy-gemini -> < 3 -> MUST be unmeasurable (never 0).
	hist := []store.SimJobRecord{
		{ID: 100, Status: store.StatusDone, Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude", Attempts: 1, UsageDelta: &store.UsageDelta{WeeklyUsedPct: floatPtr(2.0), ShortUsedPct: floatPtr(8.0)}},
		{ID: 101, Status: store.StatusDone, Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude", Attempts: 1, UsageDelta: &store.UsageDelta{WeeklyUsedPct: floatPtr(4.0), ShortUsedPct: floatPtr(10.0)}},
		{ID: 102, Status: store.StatusDone, Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude", Attempts: 1, UsageDelta: &store.UsageDelta{WeeklyUsedPct: floatPtr(6.0), ShortUsedPct: floatPtr(12.0)}},
		{ID: 103, Status: store.StatusDone, Agent: "agy", Model: "gemini-4-neon-medium", Pool: "agy-gemini", Attempts: 1, UsageDelta: &store.UsageDelta{WeeklyUsedPct: floatPtr(3.0), ShortUsedPct: floatPtr(5.0)}},
		{ID: 104, Status: store.StatusDone, Agent: "agy", Model: "gemini-4-neon-medium", Pool: "agy-gemini", Attempts: 1, UsageDelta: &store.UsageDelta{WeeklyUsedPct: floatPtr(5.0), ShortUsedPct: floatPtr(7.0)}},
	}

	ds := &store.SimDataset{
		WindowFrom:         from,
		WindowTo:           to,
		HistoricalDoneJobs: hist,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: to.Add(-time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snap)},
		},
		Registrations: []store.SimRegistration{
			{
				// Recorded comparable #108 consumption on codex.
				RegistrationID:   "job:1",
				SourceKind:       "job",
				JobID:            1,
				RegisteredAt:     from.Add(time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
				Job: &store.SimJobRecord{
					ID: 1, Status: store.StatusDone, Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex", Attempts: 1,
					UsageDelta: &store.UsageDelta{WeeklyUsedPct: floatPtr(3.5), ShortUsedPct: floatPtr(7.0)},
				},
			},
			{
				// Overlapped on claude -> falls back to group median (4.0 / 10.0), marked estimated.
				RegistrationID:   "job:2",
				SourceKind:       "job",
				JobID:            2,
				RegisteredAt:     from.Add(2 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude"},
				Job: &store.SimJobRecord{
					ID: 2, Status: store.StatusDone, Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude", Attempts: 1,
					UsageExcluded: store.UsageExcludedOverlapped,
					UsageDelta:    &store.UsageDelta{WeeklyUsedPct: floatPtr(9.0), ShortUsedPct: floatPtr(15.0)},
				},
			},
			{
				// Unchanged on agy-gemini with only 2 historical samples -> unmeasurable (never 0)!
				RegistrationID:   "job:3",
				SourceKind:       "job",
				JobID:            3,
				RegisteredAt:     from.Add(3 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "agy", Model: "gemini-4-neon-medium", Pool: "agy-gemini"},
				Job: &store.SimJobRecord{
					ID: 3, Status: store.StatusDone, Agent: "agy", Model: "gemini-4-neon-medium", Pool: "agy-gemini", Attempts: 1,
					UsageDelta: &store.UsageDelta{WeeklyUsedPct: floatPtr(0), WeeklyUnchanged: true, ShortUsedPct: floatPtr(0), ShortUnchanged: true},
				},
			},
		},
	}

	cfg := baseTestConfig()
	rep, err := Run(ds, Options{From: from, To: to, BaseConfig: cfg, CandidateConfig: cfg})
	if err != nil {
		t.Fatal(err)
	}

	codexCons := rep.ExecutionAndConsumption.ConsumptionByPool["codex"].Candidate
	if codexCons.Status != "ok" || codexCons.RecordedJobs != 1 || codexCons.Estimated || *codexCons.WeeklyPctSum != 3.5 || *codexCons.ShortPctSum != 7.0 {
		t.Fatalf("codex consumption = %+v", codexCons)
	}

	claudeCons := rep.ExecutionAndConsumption.ConsumptionByPool["claude"].Candidate
	if claudeCons.Status != "ok" || claudeCons.EstimatedJobs != 1 || !claudeCons.Estimated || *claudeCons.WeeklyPctSum != 4.0 || *claudeCons.ShortPctSum != 10.0 {
		t.Fatalf("claude consumption = %+v", claudeCons)
	}

	agyCons := rep.ExecutionAndConsumption.ConsumptionByPool["agy-gemini"].Candidate
	if agyCons.Status != "unmeasurable" || agyCons.UnmeasurableJobs != 1 || agyCons.WeeklyPctSum != nil || agyCons.ShortPctSum != nil {
		t.Fatalf("agy-gemini consumption MUST be unmeasurable (nil sums, never 0), got %+v", agyCons)
	}
}

func TestConfigAndParserHelpers(t *testing.T) {
	if d, err := ParseDurationWithDays("7d"); err != nil || d != 7*24*time.Hour {
		t.Fatalf("ParseDurationWithDays(7d) = (%v, %v)", d, err)
	}
	if d, err := ParseDurationWithDays("24h"); err != nil || d != 24*time.Hour {
		t.Fatalf("ParseDurationWithDays(24h) = (%v, %v)", d, err)
	}
	if _, err := ParseDurationWithDays("-5d"); err == nil {
		t.Fatal("expected error for negative days")
	}

	p, alts, err := ParseAltPoolOverride("codex=claude,agy-gemini")
	if err != nil || p != "codex" || len(alts) != 2 {
		t.Fatalf("ParseAltPoolOverride = (%q, %v, %v)", p, alts, err)
	}
	p2, alts2, err := ParseAltPoolOverride("codex=")
	if err != nil || p2 != "codex" || len(alts2) != 0 {
		t.Fatalf("ParseAltPoolOverride clear = (%q, %v, %v)", p2, alts2, err)
	}
	ov := map[string][]string{"codex": {}, "*": {"agy-gemini"}}
	if got := ApplyAltPoolOverrides(ov, "codex", []string{"claude"}); len(got) != 0 {
		t.Fatalf("exact clear override failed: %v", got)
	}
	if got := ApplyAltPoolOverrides(ov, "claude", []string{"codex"}); len(got) != 1 || got[0] != "agy-gemini" {
		t.Fatalf("wildcard override failed: %v", got)
	}

	rp, err := ParseReservePercentOverrides("codex=15,claude=25.5")
	if err != nil || rp["codex"] != 15 || rp["claude"] != 25.5 {
		t.Fatalf("ParseReservePercentOverrides = (%v, %v)", rp, err)
	}

	// LoadSelectorTable YAML
	tblPath := filepath.Join(t.TempDir(), "table.yaml")
	if err := os.WriteFile(tblPath, []byte(`
implement:
  standard:
    - agent: claude
      model: claude-sonnet-5-5
      pool: claude
`), 0o600); err != nil {
		t.Fatal(err)
	}
	tbl, err := LoadSelectorTable(tblPath)
	if err != nil || len(tbl["implement"]["standard"]) != 1 {
		t.Fatalf("LoadSelectorTable = (%v, %v)", tbl, err)
	}
}
