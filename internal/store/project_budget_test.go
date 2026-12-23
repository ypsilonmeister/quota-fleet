package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func budgetConfig(mode string) *config.Config {
	return &config.Config{
		Quota: config.QuotaConfig{GateMode: config.GateModeEnforce, ProjectBudget: config.ProjectBudgetConfig{Mode: mode}},
		Pools: map[string]config.PoolConfig{"codex": {UsagePlugin: "/p.py"}},
		Projects: map[string]config.ProjectConfig{
			"fleet": {Budgets: map[string]config.ProjectPoolBudget{"codex": {WeeklyPercent: 30}}},
			"blog":  {},
		},
	}
}

func openBudgetStore(t *testing.T, path, mode string) *Store {
	t.Helper()
	st, err := Open(context.Background(), path, Options{Config: budgetConfig(mode), BusyTimeoutMS: 5000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func budgetJob(t *testing.T, st *Store, id, project string) *Job {
	t.Helper()
	j, _, err := st.CreateJob(context.Background(), CreateJobParams{RequestID: id, Title: id, Pool: "codex", Project: project})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func measurement(at time.Time, rem float64) *UsageMeasurement {
	reset := at.Add(48 * time.Hour).Truncate(24 * time.Hour).Add(24 * time.Hour).Format(time.RFC3339)
	return &UsageMeasurement{Status: "ok", Pool: "codex", MeasuredAt: at, WeeklyRemainingPct: ptrFloat(rem), AccountFP: ptrStr("fp"), ResetAt: &reset}
}

// spend claims jobID and records a drop from 100 to remaining, then completes it.
func spend(t *testing.T, st *Store, jobID int64, remaining float64) {
	t.Helper()
	ctx := context.Background()
	job, ok, err := st.ClaimByID(ctx, jobID, 100)
	if err != nil || !ok {
		t.Fatalf("claim %d: %v %v", jobID, ok, err)
	}
	now := time.Now().UTC()
	if err := st.RecordUsageStart(ctx, job, measurement(now.Add(-time.Minute), 100)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsageEnd(ctx, job, measurement(now, remaining)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Complete(ctx, job.ID, job.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
}

func TestProjectBudgetBlocksClaimOnly(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st := openBudgetStore(t, path, config.ProjectBudgetEnforce)
	first := budgetJob(t, st, "first", "fleet")
	var queued []*Job
	for _, id := range []string{"q1", "q2", "q3"} {
		queued = append(queued, budgetJob(t, st, id, "fleet"))
	}
	other := budgetJob(t, st, "other", "blog")
	spend(t, st, first.ID, 65)

	if _, ok, err := st.ClaimByID(ctx, queued[0].ID, 100); ok {
		t.Fatalf("over budget job claimed by ID: %v", err)
	}
	// Another connection sees the same.
	st2 := openBudgetStore(t, path, config.ProjectBudgetEnforce)
	got, ok, err := st2.Claim(ctx, 100)
	if err != nil || !ok || got.ID != other.ID {
		t.Fatalf("claim behind blocked jobs: %+v %v %v", got, ok, err)
	}
	if _, ok, err := st.Claim(ctx, 100); ok || err != nil {
		t.Fatalf("blocked jobs claimed: %v %v", ok, err)
	}
	// After the reset the jobs are claimable without a new measurement.
	st.SetPreconditionClockForTest(func() time.Time { return time.Now().Add(96 * time.Hour) })
	got, ok, err = st.Claim(ctx, 100)
	if err != nil || !ok || got.ID != queued[0].ID || got.Project != "fleet" {
		t.Fatalf("after reset: %+v %v %v", got, ok, err)
	}
	// shadow and off do not touch claim.
	for _, mode := range []string{config.ProjectBudgetShadow, config.ProjectBudgetOff} {
		s := openBudgetStore(t, path, mode)
		if _, ok, err := s.Claim(ctx, 100); !ok || err != nil {
			t.Fatalf("%s: %v %v", mode, ok, err)
		}
	}
}

func TestUsageAttemptLedger(t *testing.T) {
	ctx := context.Background()
	st := openBudgetStore(t, filepath.Join(t.TempDir(), "fleet.db"), config.ProjectBudgetOff)
	row := func(jobID int64) (n int, ended, endJSON, updated string) {
		t.Helper()
		err := st.readDB.QueryRowContext(ctx, `SELECT count(*), coalesce(max(ended_at),''), coalesce(max(end_json),''),
			(SELECT updated_at FROM jobs WHERE id = ?) FROM usage_intervals WHERE job_id = ?`, jobID, jobID).Scan(&n, &ended, &endJSON, &updated)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	job := budgetJob(t, st, "ledger", "fleet")
	claimed, _, err := st.ClaimByID(ctx, job.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	if err := st.RecordUsageStart(ctx, claimed, measurement(at, 90)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsageEnd(ctx, claimed, measurement(at.Add(time.Second), 80)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsageStart(ctx, claimed, measurement(at, 90)); err != nil {
		t.Fatal(err)
	}
	if n, ended, endJSON, _ := row(job.ID); n != 1 || ended != "" || endJSON != "" {
		t.Fatalf("restart: n=%d ended=%q end=%q", n, ended, endJSON)
	}
	stale := *claimed
	stale.ClaimedBy = "other"
	if err := st.RecordUsageStart(ctx, &stale, measurement(at, 1)); err == nil {
		t.Fatal("stale claim recorded")
	}
	// A claim left without an end measurement is closed with the job's updated_at.
	if _, err := st.Fail(ctx, claimed.ID, claimed.ClaimedBy, "boom"); err != nil {
		t.Fatal(err)
	}
	if n, ended, _, updated := row(job.ID); n != 1 || ended == "" || ended != updated {
		t.Fatalf("closed: n=%d ended=%q updated=%q", n, ended, updated)
	}
	// A requeued attempt keeps the earlier one.
	if _, err := st.Requeue(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	again, _, err := st.ClaimByID(ctx, job.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsageStart(ctx, again, measurement(at, 70)); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _ := row(job.ID); n != 2 {
		t.Fatalf("attempts = %d", n)
	}
	if _, err := st.CancelClaimed(ctx, again.ID, again.ClaimedBy, "x"); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := st.readDB.QueryRowContext(ctx, `SELECT count(*) FROM usage_intervals WHERE ended_at IS NULL`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open = %d %v", open, err)
	}
}

func TestProjectResendAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st := openBudgetStore(t, path, config.ProjectBudgetOff)
	budgetJob(t, st, "r", "fleet")
	for project, conflict := range map[string]bool{"fleet": false, "": false, "blog": true} {
		_, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "r", Title: "r", Pool: "codex", Project: project})
		if errors.Is(err, ErrConflict) != conflict {
			t.Errorf("project %q: %v", project, err)
		}
	}
	held, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "h", Pool: "codex", Reason: "x",
		Payload: CreateJobParams{RequestID: "h", Title: "h", Pool: "codex", Project: "fleet"}})
	if err != nil || held.Payload.Project != "fleet" {
		t.Fatalf("hold: %+v %v", held, err)
	}
	if err := MatchHeldDeclarations(held.Payload, CreateJobParams{Project: "blog"}); !errors.Is(err, ErrConflict) {
		t.Errorf("held mismatch: %v", err)
	}
	out, err := st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version, SelectedPool: "codex"})
	if err != nil || out.Job.Project != "fleet" {
		t.Fatalf("release: %+v %v", out, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openBudgetStore(t, path, config.ProjectBudgetOff)
	j, err := reopened.GetJobByRequestID(ctx, "r")
	if err != nil || j.Project != "fleet" {
		t.Fatalf("reopen: %+v %v", j, err)
	}
}

func TestExplainProjectBudget(t *testing.T) {
	ctx := context.Background()
	st := openBudgetStore(t, filepath.Join(t.TempDir(), "fleet.db"), config.ProjectBudgetEnforce)
	first := budgetJob(t, st, "first", "fleet")
	queued := budgetJob(t, st, "queued", "fleet")
	held, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "h", Pool: "codex", Reason: "x",
		Payload: CreateJobParams{RequestID: "h", Title: "h", Pool: "codex", Project: "fleet"}})
	if err != nil {
		t.Fatal(err)
	}
	spend(t, st, first.ID, 60)
	for _, target := range []struct {
		job  int64
		held string
	}{{job: queued.ID}, {held: held.ID}} {
		res, err := st.Explain(ctx, target.job, target.held, ExplainOptions{GateMode: config.GateModeEnforce, AutoRelease: "enabled", MaxClaimed: 10})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, b := range res.Blockers {
			if b.Code == "project_budget" {
				n += len(b.Evidence)
				if b.Evidence[0].NotBefore == nil {
					t.Error("no not_before")
				}
			}
		}
		if n != 1 {
			t.Errorf("%+v: project_budget evidence = %d, blockers %+v", target, n, res.Blockers)
		}
	}
}

// A database written by #108 alone has usage_intervals without the budget columns.
func TestProjectBudgetColumnsAddedToUsageIntervals(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st := openBudgetStore(t, path, config.ProjectBudgetEnforce)
	job := budgetJob(t, st, "old", "fleet")
	claimed, _, err := st.ClaimByID(ctx, job.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsageStart(ctx, claimed, measurement(time.Now().UTC(), 90)); err != nil {
		t.Fatal(err)
	}
	for _, col := range projectBudgetColumns {
		if _, err := st.writeDB.ExecContext(ctx, `ALTER TABLE usage_intervals DROP COLUMN `+col); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openBudgetStore(t, path, config.ProjectBudgetEnforce)
	var rows int
	if err := st.readDB.QueryRowContext(ctx, `SELECT count(*) FROM usage_intervals WHERE start_json = ''`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("old rows = %d %v", rows, err)
	}
	// Without measurements the old row is charged to nobody.
	pools, err := st.PoolUsages(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for pool, u := range pools {
		if len(u.Projects) != 0 {
			t.Fatalf("%s: %+v", pool, u.Projects)
		}
	}
}
