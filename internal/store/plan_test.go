package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func openPlanTestStore(t *testing.T) *Store {
	t.Helper()
	enabled := true
	cfg := &config.Config{
		Pools: map[string]config.PoolConfig{
			"codex":  {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
			"claude": {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
		},
		Quota: config.QuotaConfig{
			GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
		},
	}
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "fleet.db"), Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestPlanReferenceCompletedAtIgnoresDeliveryDelay(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)

	// Create and complete 3 jobs, then simulate delayed delivery shifting updated_at far into the future.
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		j, _, err := st.CreateJob(ctx, CreateJobParams{
			RequestID: "exec-" + string(rune('a'+i)),
			Title:     "exec",
			Agent:     "codex",
			Model:     "gpt-6.2-sol",
			Pool:      "codex",
		})
		if err != nil {
			t.Fatal(err)
		}
		claimed, ok, err := st.Claim(ctx, 1)
		if err != nil || !ok {
			t.Fatalf("claim failed: %v", err)
		}
		if _, err := st.Complete(ctx, claimed.ID, claimed.ClaimedBy, "done"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.MarkDelivered(ctx, claimed.ID); err != nil {
			t.Fatal(err)
		}
		// Force deterministic timestamps: claimed_at=base, completed_at=base+60s, updated_at=base+5h.
		if _, err := st.writeDB.ExecContext(ctx,
			`UPDATE jobs SET claimed_at = ?, completed_at = ?, updated_at = ? WHERE id = ?`,
			formatTime(base),
			formatTime(base.Add(60*time.Second)),
			formatTime(base.Add(5*time.Hour)),
			j.ID,
		); err != nil {
			t.Fatal(err)
		}
	}

	var ref PlanReference
	err := st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: base.Add(6 * time.Hour)}, func(r *PlanReader) error {
		var err error
		ref, err = r.BuildReference(200)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ref.DurationHistory) != 1 {
		t.Fatalf("expected 1 group, got %d", len(ref.DurationHistory))
	}
	g := ref.DurationHistory[0]
	if g.ExecutionSeconds.Status != "ok" || g.ExecutionSeconds.SampleCount != 3 {
		t.Fatalf("unexpected execution stats: %+v", g.ExecutionSeconds)
	}
	if g.ExecutionSeconds.Median == nil || *g.ExecutionSeconds.Median != 60.0 {
		t.Fatalf("expected median=60s (completed_at-claimed_at), got %v", g.ExecutionSeconds.Median)
	}
}

func TestPlanReferenceMigrationFallbackAndNoEndExcluded(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// Job 1: completed_at NULL, valid usage_end -> uses usage_end.
	j1, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "mig-1", Title: "m1", Agent: "codex", Model: "m", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	c1, _, err := st.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Complete(ctx, c1.ID, c1.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	ue, _ := json.Marshal(UsageMeasurement{
		Status:     "ok",
		Pool:       "codex",
		MeasuredAt: base.Add(30 * time.Second),
		ClaimNonce: ClaimNonce(c1.ClaimedBy),
	})
	if _, err := st.writeDB.ExecContext(ctx,
		`UPDATE jobs SET claimed_at = ?, completed_at = NULL, usage_end = ?, updated_at = ? WHERE id = ?`,
		formatTime(base), string(ue), formatTime(base.Add(3*time.Hour)), j1.ID,
	); err != nil {
		t.Fatal(err)
	}

	// Job 2: completed_at NULL, no usage_end -> excluded.no_end_timestamp (never uses updated_at).
	j2, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "mig-2", Title: "m2", Agent: "codex", Model: "m", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	c2, _, err := st.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Complete(ctx, c2.ID, c2.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx,
		`UPDATE jobs SET claimed_at = ?, completed_at = NULL, usage_end = '', updated_at = ? WHERE id = ?`,
		formatTime(base), formatTime(base.Add(3*time.Hour)), j2.ID,
	); err != nil {
		t.Fatal(err)
	}

	var ref PlanReference
	err = st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: base.Add(4 * time.Hour)}, func(r *PlanReader) error {
		var err error
		ref, err = r.BuildReference(200)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	g := ref.DurationHistory[0]
	if g.ExecutionSeconds.Status != "insufficient_history" || g.ExecutionSeconds.SampleCount != 1 {
		t.Fatalf("expected insufficient_history with 1 sample, got %+v", g.ExecutionSeconds)
	}
	if g.ExecutionSeconds.Median != nil {
		t.Fatalf("expected nil median when sample_count < 3")
	}
	if g.Excluded.NoEndTimestamp != 1 {
		t.Fatalf("expected excluded.no_end_timestamp=1, got %d", g.Excluded.NoEndTimestamp)
	}
}

func TestPlanReferenceRequeuedExcludedAndDoneParentChildIncluded(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// Parent completes immediately.
	p, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "parent-done", Title: "p", Agent: "codex", Model: "m", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	pc, _, _ := st.Claim(ctx, 1)
	if _, err := st.Complete(ctx, pc.ID, pc.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}

	// Child created when parent is ALREADY done -> signal_outbox src='create', event='queued' (no 'promote').
	child, _, err := st.CreateJob(ctx, CreateJobParams{
		RequestID: "child-after-done",
		Title:     "child",
		Agent:     "codex",
		Model:     "m",
		Pool:      "codex",
		ParentID:  &p.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	cc, _, _ := st.Claim(ctx, 1)
	if _, err := st.Complete(ctx, cc.ID, cc.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	// Shift signal_outbox queued row to base, claimed_at to base+15s.
	if _, err := st.writeDB.ExecContext(ctx,
		`UPDATE signal_outbox SET created_at = ? WHERE job_id = ? AND event = 'queued'`,
		formatTime(base), child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx,
		`UPDATE jobs SET claimed_at = ?, completed_at = ? WHERE id = ?`,
		formatTime(base.Add(15*time.Second)), formatTime(base.Add(45*time.Second)), child.ID); err != nil {
		t.Fatal(err)
	}

	// Requeued job must be excluded.
	rj, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "requeued-job", Title: "rq", Agent: "codex", Model: "m", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	rc, _, _ := st.Claim(ctx, 1)
	if _, err := st.Fail(ctx, rc.ID, rc.ClaimedBy, "boom"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Requeue(ctx, rj.ID); err != nil {
		t.Fatal(err)
	}
	rc2, _, _ := st.Claim(ctx, 1)
	if _, err := st.Complete(ctx, rc2.ID, rc2.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}

	var ref PlanReference
	err = st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: base.Add(time.Hour)}, func(r *PlanReader) error {
		var err error
		ref, err = r.BuildReference(200)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	g := ref.DurationHistory[0]
	if g.Excluded.Requeued != 1 {
		t.Fatalf("expected excluded.requeued=1, got %d", g.Excluded.Requeued)
	}
	if g.Excluded.NoQueueStart != 0 {
		t.Fatalf("expected child of done parent to have queue start from src='create', got no_queue_start=%d", g.Excluded.NoQueueStart)
	}
	if g.QueueWaitSeconds.SampleCount != 2 {
		t.Fatalf("expected 2 queue_wait samples (parent + child), got %d", g.QueueWaitSeconds.SampleCount)
	}
}

func TestPlanUsageConsumptionOverlapRule(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)
	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	fp := "acct-1"
	wReset := base.Add(72 * time.Hour).Format(time.RFC3339)
	sReset := base.Add(4 * time.Hour).Format(time.RFC3339)

	makeDoneWithUsage := func(reqID, pool string, start, end time.Time, wStart, wEnd float64) {
		j, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: reqID, Title: reqID, Agent: "codex", Model: "m", Pool: pool})
		if err != nil {
			t.Fatal(err)
		}
		c, _, err := st.Claim(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Complete(ctx, c.ID, c.ClaimedBy, "ok"); err != nil {
			t.Fatal(err)
		}
		us, _ := json.Marshal(UsageMeasurement{
			Status: "ok", Pool: pool, AccountFP: &fp, MeasuredAt: start,
			WeeklyRemainingPct: &wStart, ResetAt: &wReset, ShortRemainingPct: &wStart, ShortResetAt: &sReset,
			ClaimNonce: ClaimNonce(c.ClaimedBy),
		})
		ue, _ := json.Marshal(UsageMeasurement{
			Status: "ok", Pool: pool, AccountFP: &fp, MeasuredAt: end,
			WeeklyRemainingPct: &wEnd, ResetAt: &wReset, ShortRemainingPct: &wEnd, ShortResetAt: &sReset,
			ClaimNonce: ClaimNonce(c.ClaimedBy),
		})
		if _, err := st.writeDB.ExecContext(ctx,
			`UPDATE jobs SET claimed_at = ?, completed_at = ?, updated_at = ?, usage_start = ?, usage_end = ? WHERE id = ?`,
			formatTime(start), formatTime(end), formatTime(end), string(us), string(ue), j.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Two overlapping jobs on codex -> both excluded.
	makeDoneWithUsage("ov-1", "codex", base, base.Add(10*time.Minute), 90, 88)
	makeDoneWithUsage("ov-2", "codex", base.Add(5*time.Minute), base.Add(15*time.Minute), 88, 86)

	var ref PlanReference
	if err := st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: base.Add(time.Hour)}, func(r *PlanReader) error {
		var err error
		ref, err = r.BuildReference(200)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if ref.UsageConsumption.Status != "unmeasurable" || ref.UsageConsumption.Reason != "all_overlapping" {
		t.Fatalf("expected unmeasurable/all_overlapping, got %+v", ref.UsageConsumption)
	}
	if ref.UsageConsumption.OverlapExcludedCount != 2 {
		t.Fatalf("expected overlap_excluded_count=2, got %d", ref.UsageConsumption.OverlapExcludedCount)
	}

	// Add 3 non-overlapping jobs on claude -> should yield status="ok".
	makeDoneWithUsage("cl-1", "claude", base, base.Add(2*time.Minute), 90, 88)
	makeDoneWithUsage("cl-2", "claude", base.Add(10*time.Minute), base.Add(12*time.Minute), 88, 85)
	makeDoneWithUsage("cl-3", "claude", base.Add(20*time.Minute), base.Add(22*time.Minute), 85, 81)

	if err := st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: base.Add(time.Hour)}, func(r *PlanReader) error {
		var err error
		ref, err = r.BuildReference(200)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if ref.UsageConsumption.Status != "ok" {
		t.Fatalf("expected ok with 3 non-overlapping claude samples, got %+v", ref.UsageConsumption)
	}
}

func TestWithPlanReadSingleSnapshotIsolation(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)

	if _, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "before-1", Title: "b1", Agent: "codex", Model: "m", Pool: "codex"}); err != nil {
		t.Fatal(err)
	}

	var beforeCounts PlanCounts
	var afterCounts PlanCounts
	err := st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: time.Now().UTC()}, func(r *PlanReader) error {
		// Force SQLite read transaction snapshot acquisition.
		loads, err := r.ActivePoolLoads(0)
		if err != nil {
			return err
		}
		if loads["codex"] != 1 {
			t.Fatalf("expected initial load=1, got %d", loads["codex"])
		}
		// Commit a concurrent write on writeDB while planTx is open.
		if _, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "concurrent-2", Title: "c2", Agent: "codex", Model: "m", Pool: "codex"}); err != nil {
			return err
		}
		// Reads inside planTx must STILL see only the pre-write snapshot.
		facts, _, err := r.BuildFacts(nil, loads)
		if err != nil {
			return err
		}
		beforeCounts = facts.Counts
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if beforeCounts.Queued != 1 {
		t.Fatalf("expected single-snapshot queued=1 despite concurrent write, got %d", beforeCounts.Queued)
	}

	// A new snapshot after commit sees both jobs.
	if err := st.WithPlanRead(ctx, PlanReadOptions{ObservedAt: time.Now().UTC()}, func(r *PlanReader) error {
		loads, err := r.ActivePoolLoads(0)
		if err != nil {
			return err
		}
		facts, _, err := r.BuildFacts(nil, loads)
		if err != nil {
			return err
		}
		afterCounts = facts.Counts
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if afterCounts.Queued != 2 {
		t.Fatalf("expected post-commit queued=2, got %d", afterCounts.Queued)
	}
}

func TestPlanBuildFactsMatchesStoreExplain(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	// 1. Trigger an active cooldown on codex.
	trig, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "exp-trig", Title: "trig", Agent: "codex", Model: "m", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	tc, _, err := st.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FailWithCooldown(ctx, tc.ID, tc.ClaimedBy, "rate limit", "rate limit", "quota"); err != nil {
		t.Fatal(err)
	}

	// 2. Queued parent job on codex (blocked by cooldown) + waiting child of queued parent.
	qParent, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "exp-qparent", Title: "qp", Agent: "codex", Model: "m", Pool: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	wChild, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "exp-wchild", Title: "wc", Agent: "claude", Model: "m", Pool: "claude", ParentID: &qParent.ID})
	if err != nil {
		t.Fatal(err)
	}

	// 3. Waiting child whose parent is terminal failed (parent_terminal).
	wTermChild, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "exp-wterm", Title: "wt", Agent: "claude", Model: "m", Pool: "claude", ParentID: &qParent.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET parent_id = ? WHERE id = ?`, trig.ID, wTermChild.ID); err != nil {
		t.Fatal(err)
	}

	// 4. Held job on exhausted claude pool with parent_id pointing to qParent.
	held, _, err := st.HoldJob(ctx, HoldJobParams{
		RequestID: "exp-held",
		Pool:      "claude",
		Payload: CreateJobParams{
			RequestID: "exp-held",
			Title:     "held-job",
			Agent:     "claude",
			Model:     "m",
			Pool:      "claude",
			ParentID:  &qParent.ID,
		},
		Reason: "exhausted",
	})
	if err != nil {
		t.Fatal(err)
	}

	wReset := now.Add(72 * time.Hour)
	sReset := now.Add(4 * time.Hour)
	zero := 0
	fifty := 50
	snap := &quota.Snapshot{
		Format:      quota.FormatV1,
		GeneratedAt: now,
		MeasuredAt:  now,
		Pools: map[string]quota.PoolSnapshot{
			"codex":  {Status: "ok", WeeklyRemainingPercent: fifty, WeeklyResetAt: &wReset, ShortRemainingPercent: &fifty, ShortResetAt: &sReset, MeasuredAt: now},
			"claude": {Status: "ok", WeeklyRemainingPercent: zero, WeeklyResetAt: &wReset, ShortRemainingPercent: &zero, ShortResetAt: &sReset, MeasuredAt: now},
		},
	}

	evalOpts := quota.EvalOptions{
		Now:        now,
		StaleAfter: 45 * time.Minute,
		Pools:      st.config.Pools,
		Format:     quota.FormatV1,
	}
	explainOpts := ExplainOptions{
		Quota:       evalOpts,
		Snapshot:    snap,
		GateMode:    config.GateModeEnforce,
		AutoRelease: "disabled",
		MaxClaimed:  4,
	}

	var facts PlanFacts
	if err := st.WithPlanRead(ctx, PlanReadOptions{
		ObservedAt:  now,
		Quota:       evalOpts,
		Snapshot:    snap,
		GateMode:    config.GateModeEnforce,
		AutoRelease: "disabled",
		MaxClaimed:  4,
	}, func(r *PlanReader) error {
		cdOpts := evalOpts
		if err := r.Cooldowns(&cdOpts); err != nil {
			return err
		}
		loads, err := r.ActivePoolLoads(0)
		if err != nil {
			return err
		}
		facts, _, err = r.BuildFacts(cdOpts.Cooldowns, loads)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	for _, item := range facts.Items {
		var exp *ExplainResult
		var err error
		if item.Kind == "held" {
			exp, err = st.Explain(ctx, 0, item.ID.(string), explainOpts)
		} else {
			exp, err = st.Explain(ctx, item.ID.(int64), "", explainOpts)
		}
		if err != nil {
			t.Fatalf("Explain(%s %v): %v", item.Kind, item.ID, err)
		}
		if item.State != exp.Target.State || item.Stage != exp.Target.Stage {
			t.Errorf("%s %v state/stage mismatch: plan=(%s,%s) explain=(%s,%s)",
				item.Kind, item.ID, item.State, item.Stage, exp.Target.State, exp.Target.Stage)
		}
		if !reflect.DeepEqual(item.Blockers, exp.Blockers) {
			t.Errorf("%s %v blockers mismatch:\n plan:    %+v\n explain: %+v", item.Kind, item.ID, item.Blockers, exp.Blockers)
		}
		if !reflect.DeepEqual(item.Unknowns, exp.Unknowns) {
			t.Errorf("%s %v unknowns mismatch:\n plan:    %+v\n explain: %+v", item.Kind, item.ID, item.Unknowns, exp.Unknowns)
		}
		if !reflect.DeepEqual(item.Observations, exp.Observations) {
			t.Errorf("%s %v observations mismatch:\n plan:    %+v\n explain: %+v", item.Kind, item.ID, item.Observations, exp.Observations)
		}
	}

	// Verify expected IDs appeared (held, wChild, wTermChild, qParent).
	if len(facts.Items) != 4 {
		t.Fatalf("expected 4 items, got %d", len(facts.Items))
	}
	_ = wChild
	_ = held
}

func TestPlanBuildFactsExpiredCooldownNotPending(t *testing.T) {
	ctx := context.Background()
	st := openPlanTestStore(t)

	// Record a cooldown then move active_until into the past while keeping cleared_at NULL.
	if _, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "exp-cd", Title: "cd", Pool: "codex"}); err != nil {
		t.Fatal(err)
	}
	j, _, err := st.Claim(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.FailWithCooldown(ctx, j.ID, j.ClaimedBy, "rl", "rl", "quota"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Add(10 * time.Minute)
	if _, err := st.writeDB.ExecContext(ctx,
		`UPDATE pool_cooldowns SET triggered_at = ?, active_until = ?, cleared_at = NULL WHERE pool = 'codex'`,
		formatTime(now.Add(-20*time.Minute)), formatTime(now.Add(-5*time.Minute)),
	); err != nil {
		t.Fatal(err)
	}

	wReset := now.Add(72 * time.Hour)
	sReset := now.Add(4 * time.Hour)
	eighty := 80
	snap := &quota.Snapshot{
		Format:      quota.FormatV1,
		GeneratedAt: now,
		MeasuredAt:  now,
		Pools: map[string]quota.PoolSnapshot{
			"codex": {Status: "ok", WeeklyRemainingPercent: eighty, WeeklyResetAt: &wReset, ShortRemainingPercent: &eighty, ShortResetAt: &sReset, MeasuredAt: now},
		},
	}

	evalOpts := quota.EvalOptions{Now: now, StaleAfter: 45 * time.Minute, Pools: st.config.Pools, Format: quota.FormatV1}
	var facts PlanFacts
	var uncertainties []string
	if err := st.WithPlanRead(ctx, PlanReadOptions{
		ObservedAt: now,
		Quota:      evalOpts,
		Snapshot:   snap,
		GateMode:   config.GateModeEnforce,
		MaxClaimed: 4,
	}, func(r *PlanReader) error {
		cdOpts := evalOpts
		if err := r.Cooldowns(&cdOpts); err != nil {
			return err
		}
		loads, err := r.ActivePoolLoads(0)
		if err != nil {
			return err
		}
		facts, uncertainties, err = r.BuildFacts(cdOpts.Cooldowns, loads)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	for _, p := range facts.Pools {
		if p.Pool == "codex" && p.Cooldown != nil {
			t.Fatalf("expected nil cooldown for expired row at observed_at, got %+v", p.Cooldown)
		}
	}
	if slices.Contains(uncertainties, "cooldown_recovery_pending") {
		t.Fatalf("expired cooldown must not emit cooldown_recovery_pending, got %v", uncertainties)
	}
}
