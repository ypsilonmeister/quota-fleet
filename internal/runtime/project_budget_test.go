package runtime

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// A chain whose implement step uses up the project's cap holds the review, lets another
// project run in the same pool, and resumes by itself after the window reset.
func TestProjectBudgetChainHoldAndReset(t *testing.T) {
	ctx := context.Background()
	e := newChainEnv(t, config.GateModeEnforce)
	e.pools = map[string]config.PoolConfig{"codex": {UsagePlugin: "/p.py"}}
	cfg := &config.Config{
		Quota: config.QuotaConfig{GateMode: config.GateModeEnforce, ProjectBudget: config.ProjectBudgetConfig{Mode: config.ProjectBudgetEnforce}},
		Pools: e.pools,
		Projects: map[string]config.ProjectConfig{
			"fleet": {Budgets: map[string]config.ProjectPoolBudget{"codex": {WeeklyPercent: 30}}},
			"blog":  {},
		},
	}
	_ = e.st.Close()
	st, err := store.Open(ctx, filepath.Join(e.dir, "fleet.db"), store.Options{InstanceID: "chain-test", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	st.SetPreconditionClockForTest(e.nowFn)
	e.st, e.admStore = st, st
	e.rebuild()

	d := e.definition("budget", 0, "codex")
	d.Project = "fleet"
	run := e.createDefinedRun(d)

	reset := e.now.Add(12 * time.Hour).Format(time.RFC3339)
	measure := func(rem float64) *store.UsageMeasurement {
		fp := "fp"
		return &store.UsageMeasurement{Status: "ok", Pool: "codex", MeasuredAt: e.now, WeeklyRemainingPct: &rem, AccountFP: &fp, ResetAt: &reset}
	}
	impl := e.claimCurrent(run.ID)
	if err := e.st.RecordLaunchedModel(ctx, impl, impl.Model); err != nil {
		t.Fatal(err)
	}
	if err := e.st.RecordUsageStart(ctx, impl, measure(100)); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(10 * time.Minute)
	if err := e.st.RecordUsageEnd(ctx, impl, measure(65)); err != nil {
		t.Fatal(err)
	}
	// The running job is not stopped.
	if _, err := e.st.Complete(ctx, impl.ID, impl.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	s := e.snapshot(run.ID)
	if s.Step.Step != store.ChainStepReview || s.Step.HeldID == "" || s.Run.Status != store.ChainRunRunning {
		t.Fatalf("review: step=%+v run=%+v", s.Step, s.Run)
	}
	held, err := e.st.GetHeldJob(ctx, s.Step.HeldID)
	if err != nil || !strings.HasPrefix(held.Reason, "project_budget: project=fleet pool=codex used=35.0% cap=30%") || held.Payload.Project != "fleet" {
		t.Fatalf("held: %+v %v", held, err)
	}

	other, _, err := e.st.CreateJob(ctx, store.CreateJobParams{RequestID: "other", Title: "other", Pool: "codex", Project: "blog"})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := e.st.Claim(ctx, 100); err != nil || !ok || got.ID != other.ID {
		t.Fatalf("other project: %+v %v %v", got, ok, err)
	}

	notify := make(chan struct{}, 1)
	checker := NewGateChecker(GateCheckerOptions{
		Store: e.st, GateMode: config.GateModeEnforce, Pools: e.pools, Now: e.nowFn, LauncherNotify: notify, Logger: discardLogger(),
		SnapshotLoader: func() (*quota.Snapshot, error) {
			e.snap.measured = e.now
			return e.snap.load()
		},
	})
	e.snap.measured = e.now
	if err := checker.CheckOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h, _ := e.st.GetHeldJob(ctx, held.ID); h.Status != store.HeldStatusHeld {
		t.Fatalf("released before reset: %+v", h)
	}
	<-notify
	e.now = e.now.Add(13 * time.Hour)
	if err := checker.CheckOnce(ctx); err != nil {
		t.Fatal(err)
	}
	<-notify
	review := e.claimCurrent(run.ID)
	if review.Project != "fleet" || review.ChainSeq != 2 {
		t.Fatalf("review job: %+v", review)
	}
}
