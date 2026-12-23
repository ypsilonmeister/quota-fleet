package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// Project budgets (#110) stay in force on the claim path that scheduling (#107) uses.
func TestProjectBudgetBlocksClaimUnderScheduling(t *testing.T) {
	ctx := context.Background()
	cfg := budgetConfig(config.ProjectBudgetEnforce)
	cfg.Scheduling = config.SchedulingConfig{
		ProjectLimits: config.ProjectLimitsConfig{Mode: config.SchedulingEnforce, MaxClaimed: map[string]int{"blog": 1}},
		Priority:      config.PriorityConfig{Mode: config.SchedulingEnforce},
	}
	st, err := Open(ctx, filepath.Join(t.TempDir(), "fleet.db"), Options{Config: cfg, BusyTimeoutMS: 5000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	first := budgetJob(t, st, "first", "fleet")
	spend(t, st, first.ID, 65)

	over, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "over", Title: "over", Pool: "codex", Project: "fleet", Priority: PriorityUrgent})
	if err != nil {
		t.Fatal(err)
	}
	blog := budgetJob(t, st, "blog", "blog")
	if _, ok, err := st.ClaimByID(ctx, over.ID, 100); ok {
		t.Fatalf("over budget job claimed by ID: %v", err)
	}
	got, ok, err := st.Claim(ctx, 100)
	if err != nil || !ok || got.ID != blog.ID {
		t.Fatalf("claim behind an urgent over-budget job: %+v %v %v", got, ok, err)
	}
	if _, ok, err := st.Claim(ctx, 100); ok || err != nil {
		t.Fatalf("over budget job claimed: %v %v", ok, err)
	}
}
