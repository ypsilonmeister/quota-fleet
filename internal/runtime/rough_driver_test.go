package runtime

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func intPtr(v int) *int   { return &v }
func boolPtr(v bool) *bool { return &v }

func newRoughRuntimeHarness(t *testing.T, cfg *config.Config, ad adapter.Adapter, snapLoader func() (*quota.Snapshot, error), nowFn func() time.Time) (*store.Store, *Runtime, *rough.ResultsStore) {
	t.Helper()
	stateDir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(stateDir, "fleet.db"), store.Options{
		Config:     cfg,
		InstanceID: "test-rough",
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	results := rough.NewResultsStore(config.EffectiveRoughResultsDir(stateDir))
	rt, err := New(Options{
		Store:              st,
		Adapter:            ad,
		Evaluator:          evaluator.NewTypedDecision(evaluator.TypedDecisionOptions{TypedOnly: true}),
		Config:             cfg,
		InstanceID:         "test-rough",
		StateDir:           stateDir,
		MaxClaimed:         2,
		GateMode:           cfg.Quota.EffectiveGateMode(),
		QuotaUsageFormat:   cfg.Quota.EffectiveUsageFormat(),
		Pools:              cfg.Pools,
		SnapshotLoader:     snapLoader,
		Now:                nowFn,
		RoughResults:       results,
		RoughSweepInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	return st, rt, results
}

func TestRoughDriver_SequentialSameSessionIdleAndManualPromptInterrupt(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{"linux1": {OS: "linux"}},
		Pools: map[string]config.PoolConfig{
			quota.PoolCodex:  {WeeklyHours: 168},
			quota.PoolClaude: {WeeklyHours: 168},
		},
	}
	mockAd := adapter.NewMock(adapter.MockOptions{
		Default: adapter.MockBehavior{
			ExitAfterPolls: 1,
			ExitCode:       0,
		},
	})
	st, rt, results := newRoughRuntimeHarness(t, cfg, mockAd, nil, nil)

	task, items, err := st.CreateRoughTask(ctx, store.CreateRoughTaskParams{
		Title: "3-Step Project",
		Host:  "linux1",
		Workdir: "/work/seq",
		Agent: "codex",
		Model: "gpt-6.2-sol",
		Pool:  quota.PoolCodex,
		Items: []store.CreateRoughTaskItemInput{
			{Title: "Item 1"},
			{Title: "Item 2"},
			{Title: "Item 3"},
		},
		AutoStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	const capturedSession = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

	// Execute all 3 Todo items sequentially (AC 2).
	for step := 1; step <= 3; step++ {
		if err := rt.RoughDriver.SweepOnce(ctx); err != nil {
			t.Fatalf("step %d RoughDriver.SweepOnce: %v", step, err)
		}
		run, err := st.GetRoughTaskRun(ctx, task.ID, step)
		if err != nil || run.JobID == nil {
			t.Fatalf("step %d run missing job: %+v, err=%v", step, run, err)
		}
		job, err := st.GetJob(ctx, *run.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if step > 1 && job.SessionID != capturedSession {
			t.Fatalf("step %d expected inherited session %q, got %q", step, capturedSession, job.SessionID)
		}
		mockAd.SetJobBehavior(job.ID, adapter.MockBehavior{
			ExitAfterPolls: 1,
			ExitCode:       0,
			Evidence: &adapter.Evidence{
				LaunchRecord: adapter.LaunchRecordOK,
				LaunchMode:   adapter.LaunchModeFresh,
				LaunchPinned: adapter.LaunchPinnedYes,
				SessionID:    capturedSession,
				FinalReport:  "Output for step " + items[step-1].Title + "\n[QF_ITEM_STATUS: done]\n[QF_ITEM_SUMMARY: Completed " + items[step-1].Title + "]",
			},
			RoughPostRun: &adapter.RoughPostRunResult{
				OutputRaw: []byte("Output for step " + items[step-1].Title + "\n[QF_ITEM_STATUS: done]\n[QF_ITEM_SUMMARY: Completed " + items[step-1].Title + "]"),
				Files: []adapter.RoughCapturedFile{
					{Path: "notes.txt", ChangeType: "modified", SizeBytes: 10, ContentStored: true, Data: []byte("v" + string(rune('0'+step)))},
				},
			},
		})
		if n := rt.Launcher.DrainOnce(ctx); n != 1 {
			t.Fatalf("step %d Launcher.DrainOnce = %d, want 1", step, n)
		}
		if err := rt.Shepherd.SweepOnce(ctx); err != nil {
			t.Fatalf("step %d Shepherd.SweepOnce: %v", step, err)
		}
	}

	// Final sweep settles item 3 and transitions rough task to idle.
	if err := rt.RoughDriver.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	afterTask, err := st.GetRoughTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterTask.Status != store.RoughTaskIdle {
		t.Fatalf("status after 3 items = %s, want idle", afterTask.Status)
	}
	if afterTask.SessionID != capturedSession || !afterTask.ProviderLocked {
		t.Fatalf("unexpected session/lock state: %+v", afterTask)
	}
	afterItems, err := st.ListRoughTaskItems(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range afterItems {
		if it.Status != store.RoughItemDone || it.CompletionSource != store.RoughCompletionExplicitSelfReport {
			t.Fatalf("item[%d] = %+v, want done/explicit_self_report", i, it)
		}
	}

	// AC 6: Per-run results for Run #1, #2, #3 remain individually readable even though
	// all 3 runs modified the same file "notes.txt".
	for seq := 1; seq <= 3; seq++ {
		run, err := st.GetRoughTaskRun(ctx, task.ID, seq)
		if err != nil {
			t.Fatal(err)
		}
		txt, ok, err := results.ReadOutput(run.ArtifactsRelDir)
		if err != nil || !ok || !strings.Contains(txt, items[seq-1].Title) {
			t.Fatalf("run #%d output = (%q, %v, %v)", seq, txt, ok, err)
		}
		f, err := st.GetRoughTaskRunFile(ctx, run.ID, "notes.txt")
		if err != nil || !f.ContentStored {
			t.Fatalf("run #%d file = %+v, err=%v", seq, f, err)
		}
		blob, err := results.ReadFileBlob(run.ArtifactsRelDir, f.BlobName)
		if err != nil || string(blob) != "v"+string(rune('0'+seq)) {
			t.Fatalf("run #%d notes.txt blob = %q, want v%d", seq, string(blob), seq)
		}
	}

	// AC 4: Submit manual prompt in idle state -> resumes SAME session!
	_, _, err = st.EnqueueRoughPrompt(ctx, task.ID, "Tweak output", "Please tweak notes.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.RoughDriver.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	run4, err := st.GetRoughTaskRun(ctx, task.ID, 4)
	if err != nil || run4.JobID == nil || run4.Kind != store.RoughItemPrompt {
		t.Fatalf("run4 = %+v, err=%v", run4, err)
	}
	job4, err := st.GetJob(ctx, *run4.JobID)
	if err != nil || job4.SessionID != capturedSession {
		t.Fatalf("manual prompt job4 session = %q, want %q", job4.SessionID, capturedSession)
	}

	// AC 4 (interrupt): Add a pending Todo AND another manual prompt while run4 is active;
	// after run4 finishes, the manual prompt MUST run BEFORE the pending Todo!
	todo4, err := st.AddRoughTaskItem(ctx, task.ID, store.CreateRoughTaskItemInput{Title: "Later Todo"})
	if err != nil {
		t.Fatal(err)
	}
	interruptPrompt, _, err := st.EnqueueRoughPrompt(ctx, task.ID, "Urgent Interrupt", "Do this first", boolPtr(true))
	if err != nil || interruptPrompt == nil {
		t.Fatal(err)
	}
	_ = todo4
	mockAd.SetJobBehavior(job4.ID, adapter.MockBehavior{
		ExitAfterPolls: 1,
		ExitCode:       0,
		Evidence:       &adapter.Evidence{FinalReport: "Tweaked"},
	})
	if n := rt.Launcher.DrainOnce(ctx); n != 1 {
		t.Fatalf("run4 drain = %d", n)
	}
	if err := rt.Shepherd.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rt.RoughDriver.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	run5, err := st.GetRoughTaskRun(ctx, task.ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if run5.Kind != store.RoughItemPrompt {
		t.Fatalf("expected manual prompt to interrupt ahead of pending todo, got run5.Kind=%s", run5.Kind)
	}
}

func TestRoughDriver_QuotaExhaustionUnlimitedRetriesAndSnapshotRecovery(t *testing.T) {
	ctx := context.Background()
	var (
		mu       sync.Mutex
		now      = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		shortRem = 100
		weekRem  = 100
		resetAt  = now.Add(5 * time.Hour)
	)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	snapLoader := func() (*quota.Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		sr := shortRem
		ra := resetAt
		return &quota.Snapshot{
			MeasuredAt:  now,
			GeneratedAt: now,
			Pools: map[string]quota.PoolSnapshot{
				quota.PoolCodex: {
					Status:                 "ok",
					WeeklyRemainingPercent: weekRem,
					ShortRemainingPercent:  &sr,
					ShortResetAt:           &ra,
					WeeklyResetAt:          &ra,
					MeasuredAt:             now,
				},
			},
		}, nil
	}

	maxRetries := 2
	initDur, maxDur := "5m", "60m"
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{"linux1": {OS: "linux"}},
		Quota: config.QuotaConfig{
			GateMode:    config.GateModeEnforce,
			UsageFormat: config.UsageFormatV1,
			Cooldown:    config.CooldownConfig{Enabled: boolPtr(true), Initial: &initDur, Max: &maxDur},
			Requeue:     config.RequeueConfig{Enabled: boolPtr(false), MaxRetries: &maxRetries},
		},
		Pools: map[string]config.PoolConfig{
			quota.PoolCodex: {WeeklyHours: 168},
		},
	}
	mockAd := adapter.NewMock(adapter.MockOptions{})
	st, rt, _ := newRoughRuntimeHarness(t, cfg, mockAd, snapLoader, nowFn)

	task, _, err := st.CreateRoughTask(ctx, store.CreateRoughTaskParams{
		Title:     "Quota Recovery Task",
		Host:      "linux1",
		Workdir:   "/work/quota",
		Agent:     "codex",
		Model:     "gpt-6.2-sol",
		Pool:      quota.PoolCodex,
		Items:     []store.CreateRoughTaskItemInput{{Title: "Long work"}},
		AutoStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.RoughDriver.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := st.GetRoughTaskRun(ctx, task.ID, 1)
	if err != nil || run.JobID == nil {
		t.Fatalf("run = %+v, err=%v", run, err)
	}
	jobID := *run.JobID
	const sid = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

	// Hit rate limit 4 times (> max_retries=2). Every time: stays queued/quota_waiting, never failed!
	for attempt := 1; attempt <= 4; attempt++ {
		mockAd.SetJobBehavior(jobID, adapter.MockBehavior{
			ExitAfterPolls: 1,
			ExitCode:       1,
			Evidence: &adapter.Evidence{
				LaunchRecord: adapter.LaunchRecordOK,
				LaunchMode:   adapter.LaunchModeFresh,
				LaunchPinned: adapter.LaunchPinnedYes,
				SessionID:    sid,
				FinalReport:  "You've hit your usage limit. Try again later.",
			},
		})
		if n := rt.Launcher.DrainOnce(ctx); n != 1 {
			t.Fatalf("attempt %d DrainOnce = %d, want 1", attempt, n)
		}
		if err := rt.Shepherd.SweepOnce(ctx); err != nil {
			t.Fatalf("attempt %d Shepherd.SweepOnce: %v", attempt, err)
		}
		gotTask, err := st.GetRoughTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotTask.Status != store.RoughTaskQuotaWaiting {
			t.Fatalf("attempt %d task status = %s, want quota_waiting", attempt, gotTask.Status)
		}
		gotJob, err := st.GetJob(ctx, jobID)
		if err != nil || gotJob.Status != store.StatusQueued || gotJob.RateLimitRetries != attempt || gotJob.SessionID != sid {
			t.Fatalf("attempt %d job = %+v, want queued retries=%d sid=%s", attempt, gotJob, attempt, sid)
		}

		// Simulate window recovery in usage snapshot (remaining jumps / reset_at advances).
		mu.Lock()
		now = now.Add(2 * time.Hour)
		shortRem = 100
		resetAt = now.Add(5 * time.Hour)
		mu.Unlock()
		if err := rt.GateChecker.CheckOnce(ctx); err != nil {
			t.Fatalf("attempt %d GateChecker.CheckOnce: %v", attempt, err)
		}
	}

	// 5th attempt succeeds on the exact same session!
	mockAd.SetJobBehavior(jobID, adapter.MockBehavior{
		ExitAfterPolls: 1,
		ExitCode:       0,
		Evidence: &adapter.Evidence{
			LaunchRecord: adapter.LaunchRecordOK,
			LaunchMode:   adapter.LaunchModeResume,
			LaunchPinned: adapter.LaunchPinnedYes,
			SessionID:    sid,
			FinalReport:  "Finally done!\n[QF_ITEM_STATUS: done]\n[QF_ITEM_SUMMARY: Survived 4 quota waits]",
		},
		RoughPostRun: &adapter.RoughPostRunResult{
			OutputRaw: []byte("Finally done!\n[QF_ITEM_STATUS: done]\n[QF_ITEM_SUMMARY: Survived 4 quota waits]"),
		},
	})
	if n := rt.Launcher.DrainOnce(ctx); n != 1 {
		t.Fatalf("final DrainOnce = %d, want 1", n)
	}
	if err := rt.Shepherd.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rt.RoughDriver.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	finalTask, err := st.GetRoughTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalTask.Status != store.RoughTaskIdle || finalTask.SessionID != sid {
		t.Fatalf("final task = %+v, want idle with session %s", finalTask, sid)
	}
}

func TestRoughDriver_AutoSelectLocksSoonestHealthyAndGateOffTimerWakeup(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	early := now.Add(3 * time.Hour)
	late := now.Add(72 * time.Hour)

	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{"linux1": {OS: "linux"}},
		Quota: config.QuotaConfig{
			GateMode:    config.GateModeOff,
			UsageFormat: config.UsageFormatV1,
		},
		Pools: map[string]config.PoolConfig{
			quota.PoolCodex:     {WeeklyHours: 168},
			quota.PoolAgyGemini: {WeeklyHours: 168},
			quota.PoolClaude:    {WeeklyHours: 168},
		},
	}
	snapLoader := func() (*quota.Snapshot, error) {
		return &quota.Snapshot{
			MeasuredAt:  now,
			GeneratedAt: now,
			Pools: map[string]quota.PoolSnapshot{
				quota.PoolCodex:     {Status: "ok", WeeklyRemainingPercent: 0, ShortRemainingPercent: intPtr(0), WeeklyResetAt: &early, MeasuredAt: now},
				quota.PoolAgyGemini: {Status: "ok", WeeklyRemainingPercent: 90, ShortRemainingPercent: intPtr(90), WeeklyResetAt: &late, MeasuredAt: now},
				quota.PoolClaude:    {Status: "ok", WeeklyRemainingPercent: 70, ShortRemainingPercent: intPtr(70), WeeklyResetAt: &early, MeasuredAt: now},
			},
		}, nil
	}
	mockAd := adapter.NewMock(adapter.MockOptions{})
	st, rt, _ := newRoughRuntimeHarness(t, cfg, mockAd, snapLoader, func() time.Time { return now })

	// Create rough task WITHOUT specifying agent or model -> auto-selected at turn 1!
	task, _, err := st.CreateRoughTask(ctx, store.CreateRoughTaskParams{
		Title:     "Auto Select Task",
		Host:      "linux1",
		Workdir:   "/work/auto",
		Items:     []store.CreateRoughTaskItemInput{{Title: "First item"}},
		AutoStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.RoughDriver.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	updated, err := st.GetRoughTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.ProviderLocked || updated.Agent != "claude" || updated.Pool != quota.PoolClaude || updated.SelectionMode != rough.SelectionApplied {
		t.Fatalf("expected auto-select claude/claude (soonest healthy), got %+v", updated)
	}

	// Verify NextRetryAfter reports the earliest retry_after for Launcher's gate_mode=off wakeup timer.
	run, err := st.GetRoughTaskRun(ctx, task.ID, 1)
	if err != nil || run.JobID == nil {
		t.Fatal(err)
	}
	mockAd.SetJobBehavior(*run.JobID, adapter.MockBehavior{
		ExitAfterPolls: 1,
		ExitCode:       1,
		Evidence:       &adapter.Evidence{FinalReport: "You've hit your limit · resets 5pm (UTC)"},
	})
	if n := rt.Launcher.DrainOnce(ctx); n != 1 {
		t.Fatalf("drain = %d", n)
	}
	if err := rt.Shepherd.SweepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	nextDue, err := st.NextRetryAfter(ctx, time.Unix(0, 0))
	if err != nil || nextDue.IsZero() {
		t.Fatalf("NextRetryAfter = (%v, %v), want non-zero deadline", nextDue, err)
	}
}
