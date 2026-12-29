package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func openRoughTestStore(t *testing.T, cfg *config.Config) *Store {
	t.Helper()
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "fleet.db"), Options{Config: cfg})
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestRoughTaskCRUDAndItems(t *testing.T) {
	ctx := context.Background()
	st := openRoughTestStore(t, nil)

	task, items, err := st.CreateRoughTask(ctx, CreateRoughTaskParams{
		Title:   "3D Print Bracket",
		Host:    "linux1",
		Workdir: "/work/bracket/",
		Items: []CreateRoughTaskItemInput{
			{Title: "Draft OpenSCAD model"},
			{Title: "Export STL"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRoughTask: %v", err)
	}
	if task.WorkdirKey != "/work/bracket" || task.Status != RoughTaskIdle || len(items) != 2 {
		t.Fatalf("unexpected task/items: %+v, len=%d", task, len(items))
	}

	// Duplicate (host, normalized workdir) returns ErrConflict (1:1 Folder=Session).
	if _, _, err := st.CreateRoughTask(ctx, CreateRoughTaskParams{
		Title:   "Duplicate",
		Host:    "linux1",
		Workdir: "/work/bracket",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate workdir err = %v, want ErrConflict", err)
	}

	// Add, edit, reorder, delete items (AC 1).
	added, err := st.AddRoughTaskItem(ctx, task.ID, CreateRoughTaskItemInput{Title: "Check tolerances"})
	if err != nil {
		t.Fatalf("AddRoughTaskItem: %v", err)
	}
	newTitle := "Check 0.2mm tolerances"
	updated, err := st.UpdateRoughTaskItem(ctx, task.ID, added.ID, UpdateRoughTaskItemParams{Title: &newTitle})
	if err != nil || updated.Title != newTitle {
		t.Fatalf("UpdateRoughTaskItem: %+v, %v", updated, err)
	}
	reordered, err := st.ReorderRoughTaskItems(ctx, task.ID, []string{added.ID, items[1].ID, items[0].ID})
	if err != nil {
		t.Fatalf("ReorderRoughTaskItems: %v", err)
	}
	if reordered[0].ID != added.ID || reordered[1].ID != items[1].ID || reordered[2].ID != items[0].ID {
		t.Fatalf("unexpected reorder: %+v", reordered)
	}
	if err := st.DeleteRoughTaskItem(ctx, task.ID, items[1].ID); err != nil {
		t.Fatalf("DeleteRoughTaskItem: %v", err)
	}
	afterDel, err := st.ListRoughTaskItems(ctx, task.ID)
	if err != nil || len(afterDel) != 2 {
		t.Fatalf("ListRoughTaskItems after delete: len=%d, err=%v", len(afterDel), err)
	}

	// Reserved rough: prefix rejected in CreateJob & HoldJob.
	if _, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "rough:abc:1", Title: "bad"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("CreateJob with rough: prefix err = %v, want ErrInvalidInput", err)
	}
	if _, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "rough:abc:1", Pool: "codex", Payload: CreateJobParams{Title: "bad"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("HoldJob with rough: prefix err = %v, want ErrInvalidInput", err)
	}
}

func TestRoughTaskUnlimitedRequeueAndNoFailover(t *testing.T) {
	ctx := context.Background()
	// Cooldown disabled and gate off: rough task must STILL requeue indefinitely without overflow.
	cfg := &config.Config{
		Quota: config.QuotaConfig{
			GateMode: config.GateModeOff,
			Requeue:  config.RequeueConfig{MaxRetries: intPtr(2)},
		},
		Pools: map[string]config.PoolConfig{
			"codex": {WeeklyHours: 168},
		},
	}
	st := openRoughTestStore(t, cfg)
	task, items, err := st.CreateRoughTask(ctx, CreateRoughTaskParams{
		Title:     "Long Simulation",
		Host:      "linux1",
		Workdir:   "/work/sim",
		Items:     []CreateRoughTaskItemInput{{Title: "Solve bug"}},
		AutoStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	disp, err := st.DispatchRoughTurn(ctx, DispatchRoughTurnParams{
		TaskID:           task.ID,
		ExpectedRevision: task.Revision,
		ItemID:           items[0].ID,
		ItemKind:         RoughItemTodo,
		PromptText:       "Solve bug",
		Agent:            "codex",
		Model:            "gpt-6.2-sol",
		Pool:             "codex",
		LockProvider:     true,
		JobParams:        CreateJobParams{Title: "turn 1"},
	})
	if err != nil || disp.Job == nil {
		t.Fatalf("DispatchRoughTurn: %+v, %v", disp, err)
	}

	// Simulate 10 consecutive rate-limit requeues (> max_retries=2).
	for i := 1; i <= 10; i++ {
		// Clear retry_after so we can immediately re-claim in test.
		if i > 1 {
			if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET retry_after = NULL WHERE id = ?`, disp.Job.ID); err != nil {
				t.Fatal(err)
			}
		}
		claimed, ok, err := st.ClaimForLaunchSkipping(ctx, 1, nil)
		if err != nil || !ok || claimed.ID != disp.Job.ID {
			t.Fatalf("iter %d claim: ok=%v err=%v", i, ok, err)
		}
		res, err := st.RequeueOnRateLimitWithRetryAfter(ctx, claimed.ID, claimed.ClaimedBy, "usage limit", "", "codex_usage_limit", nil)
		if err != nil {
			t.Fatalf("iter %d RequeueOnRateLimit: %v", i, err)
		}
		if !res.Requeued || res.Job.Status != StatusQueued || res.Job.RateLimitRetries != i {
			t.Fatalf("iter %d expected requeued #%d, got %+v", i, i, res)
		}
		if res.Job.RetryAfter == nil {
			t.Fatalf("iter %d expected non-nil fallback retry_after", i)
		}
		// Backoff must never overflow and must cap at <= 61m from now.
		if d := time.Until(*res.Job.RetryAfter); d <= 0 || d > 61*time.Minute {
			t.Fatalf("iter %d unexpected retry_after delta: %s", i, d)
		}
	}

	// Task must be quota_waiting, never stopped/failed.
	gotTask, err := st.GetRoughTask(ctx, task.ID)
	if err != nil || gotTask.Status != RoughTaskQuotaWaiting {
		t.Fatalf("task status = %s, want quota_waiting (err=%v)", gotTask.Status, err)
	}

	// Pause cancels the parked requeued job.
	pauseRes, err := st.PauseRoughTask(ctx, task.ID, false)
	if err != nil || pauseRes.Task.Status != RoughTaskPaused || len(pauseRes.CancelledJobIDs) != 1 {
		t.Fatalf("PauseRoughTask = %+v, err=%v", pauseRes, err)
	}
}

func TestRoughTaskHeldReleaseAndSessionEpochFencing(t *testing.T) {
	ctx := context.Background()
	st := openRoughTestStore(t, nil)
	task, items, err := st.CreateRoughTask(ctx, CreateRoughTaskParams{
		Title:     "Held Turn",
		Host:      "linux1",
		Workdir:   "/work/held",
		Items:     []CreateRoughTaskItemInput{{Title: "Step 1"}},
		AutoStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Dispatch as held job.
	disp, err := st.DispatchRoughTurn(ctx, DispatchRoughTurnParams{
		TaskID:           task.ID,
		ExpectedRevision: task.Revision,
		ItemID:           items[0].ID,
		ItemKind:         RoughItemTodo,
		PromptText:       "Step 1",
		Agent:            "claude",
		Model:            "claude-sonnet-5-5",
		Pool:             "claude",
		LockProvider:     true,
		Hold:             true,
		HoldPool:         "claude",
		HoldReason:       "exhausted",
		JobParams:        CreateJobParams{Title: "turn 1"},
	})
	if err != nil || disp.Held == nil || disp.Held.RoughTaskID != task.ID {
		t.Fatalf("DispatchRoughTurn hold: %+v, %v", disp, err)
	}

	// ReleaseHeld links rough_task_runs.job_id and transitions to queued.
	rel, err := st.ReleaseHeld(ctx, ReleaseHeldParams{
		HeldID:          disp.Held.ID,
		ExpectedVersion: disp.Held.Version,
		SelectedPool:    "claude",
	})
	if err != nil || !rel.Released || rel.Job == nil || rel.Job.RoughTaskID != task.ID {
		t.Fatalf("ReleaseHeld: %+v, %v", rel, err)
	}

	// Claim job, pause with cancel_running=false, then switch provider with new_session=true
	// (increments session_epoch from 1 -> 2). Completing epoch-1 job must NOT overwrite epoch-2 session_id.
	claimed, ok, err := st.ClaimForLaunchSkipping(ctx, 1, nil)
	if err != nil || !ok {
		t.Fatalf("claim failed: %v", err)
	}
	lm := "claude-sonnet-5-5"
	if err := st.RecordJobSession(ctx, claimed, JobSessionOutcome{
		SessionID:       "11111111-1111-1111-1111-111111111111",
		SessionSource:   SessionSourceCaptured,
		SessionEndpoint: "ep",
		SessionAccount:  "acct",
		LaunchedModel:   &lm,
	}); err != nil {
		t.Fatalf("RecordJobSession: %v", err)
	}

	// Settings rejected while running.
	m2 := "claude-opus-5-5"
	if _, err := st.UpdateRoughTaskSettings(ctx, task.ID, UpdateRoughTaskSettingsParams{Model: &m2}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict updating settings while running, got %v", err)
	}

	// Pause with cancel_running=false; start while claimed must return ErrConflict.
	if _, err := st.PauseRoughTask(ctx, task.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartRoughTask(ctx, task.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict starting while previous job still claimed, got %v", err)
	}

	// Switch provider with new_session=true (bumps session_epoch to 2).
	newAgent, newModel, newPool := "codex", "gpt-6.2-sol", "codex"
	updated, err := st.UpdateRoughTaskSettings(ctx, task.ID, UpdateRoughTaskSettingsParams{
		Agent:       &newAgent,
		Model:       &newModel,
		Pool:        &newPool,
		NewSession:  true,
		HandoffNote: "Switching to codex",
	})
	if err != nil || updated.SessionEpoch != 2 || updated.SessionID != "" || updated.PendingHandoffNote != "Switching to codex" {
		t.Fatalf("UpdateRoughTaskSettings: %+v, err=%v", updated, err)
	}

	// Finish epoch-1 job and settle run: session_id must remain empty due to session_epoch fencing!
	if _, err := st.Complete(ctx, claimed.ID, claimed.ClaimedBy, "done"); err != nil {
		t.Fatal(err)
	}
	settled, err := st.SettleRoughRun(ctx, SettleRoughRunParams{
		TaskID:            task.ID,
		RunSeq:            1,
		SelfReportStatus:  "done",
		SelfReportSummary: "finished",
		SelfReportExplicit: true,
	})
	if err != nil || !settled {
		t.Fatalf("SettleRoughRun: settled=%v err=%v", settled, err)
	}
	after, err := st.GetRoughTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.SessionID != "" {
		t.Fatalf("session_epoch fencing failed: epoch-1 session_id %q leaked into epoch-2 task", after.SessionID)
	}
	if after.Status != RoughTaskPaused {
		t.Fatalf("expected paused task to remain paused after in-flight run settled, got %s", after.Status)
	}
}

func TestNextRetryAfterIgnoresExpired(t *testing.T) {
	ctx := context.Background()
	st := openRoughTestStore(t, nil)

	jobPast, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "req-past", Title: "Past"})
	if err != nil {
		t.Fatal(err)
	}
	jobFuture, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "req-future", Title: "Future"})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	past := now.Add(-5 * time.Minute)
	future := now.Add(5 * time.Minute)
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET retry_after = ? WHERE id = ?`, formatTime(past), jobPast.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET retry_after = ? WHERE id = ?`, formatTime(future), jobFuture.ID); err != nil {
		t.Fatal(err)
	}

	// NextRetryAfter(ctx, now) must ignore expired timestamps (<= now) and return only future,
	// preventing a 0ms busy-loop in Launcher.Run.
	got, err := st.NextRetryAfter(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(future) {
		t.Fatalf("NextRetryAfter(now) = %v, want %v", got, future)
	}

	// At startup (Unix(0,0)), the expired timestamp is returned once.
	gotStartup, err := st.NextRetryAfter(ctx, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !gotStartup.Equal(past) {
		t.Fatalf("NextRetryAfter(0) = %v, want %v", gotStartup, past)
	}

	// With only expired retry_after rows, NextRetryAfter(now) returns zero (no timer).
	if _, err := st.writeDB.ExecContext(ctx, `UPDATE jobs SET retry_after = NULL WHERE id = ?`, jobFuture.ID); err != nil {
		t.Fatal(err)
	}
	gotNone, err := st.NextRetryAfter(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if !gotNone.IsZero() {
		t.Fatalf("NextRetryAfter(now) with only expired = %v, want zero", gotNone)
	}
}

func intPtr(v int) *int { return &v }
