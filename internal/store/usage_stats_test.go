package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageStatsRoundTripAndMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st, err := Open(ctx, path, Options{InstanceID: "stats"})
	if err != nil {
		t.Fatal(err)
	}
	// A database from before Issue #211.
	for _, q := range []string{`DROP TABLE usage_stats`, `ALTER TABLE chain_runs DROP COLUMN selection_json`} {
		if _, err := st.writeDB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()
	if st, err = Open(ctx, path, Options{InstanceID: "stats"}); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	want := UsageStat{Pool: "claude", Agent: "claude", Model: "m", Effort: "medium", StepKind: "review",
		SoloShort: WindowStat{N: 3, Median: 3.5, Max: 7}, Granularity: "integer_percent",
		ComputedAt: time.Date(2026, 12, 22, 1, 2, 3, 0, time.UTC)}
	for range 2 { // replacing, not appending
		if err := st.ReplaceUsageStats(ctx, []UsageStat{want}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ListUsageStats(ctx)
	if err != nil || len(got) != 1 || !got[0].ComputedAt.Equal(want.ComputedAt) || got[0].SoloShort != want.SoloShort {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := st.ListRunningChains(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LoadPendingSteps(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
}
