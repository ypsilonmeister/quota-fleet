package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func createWorkspaceJob(t *testing.T, st *Store, name, host, dir, ref string, worktree *WorktreeSpec) *Job {
	t.Helper()
	job, _, err := st.CreateJob(context.Background(), CreateJobParams{
		RequestID: name, Title: name, Host: host, Workdir: dir, TargetRef: ref, WorktreeSpec: worktree,
	})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func requireWorkspaceClaim(t *testing.T, st *Store, wantID int64) *Job {
	t.Helper()
	job, ok, err := st.ClaimForLaunch(context.Background(), 20)
	if err != nil || !ok || job.ID != wantID {
		t.Fatalf("ClaimForLaunch = (%+v, %v, %v), want job %d", job, ok, err, wantID)
	}
	return job
}

func TestWorkspaceConcurrentClaims(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	first, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(ctx, path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	j1 := createWorkspaceJob(t, first, "first", "alpha", "/repo", "refs/heads/main", nil)
	j2 := createWorkspaceJob(t, first, "second", "alpha", "/repo", "refs/heads/main", nil)

	type claimResult struct {
		job *Job
		ok  bool
		err error
	}
	ready := make(chan struct{})
	results := make(chan claimResult, 2)
	for _, st := range []*Store{first, second} {
		go func() {
			<-ready
			job, ok, err := st.ClaimForLaunch(ctx, 20)
			results <- claimResult{job, ok, err}
		}()
	}
	close(ready)
	claimed := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.ok {
			claimed++
			if result.job.ID != j1.ID || result.job.WorkspaceHoldID == "" || result.job.LaunchWorkdir != "/repo" {
				t.Fatalf("claimed job = %+v", result.job)
			}
		}
	}
	if claimed != 1 {
		t.Fatalf("concurrent successes = %d, want 1", claimed)
	}

	for _, different := range []struct{ name, host, dir, ref string }{
		{"host", "beta", "/repo", "refs/heads/main"},
		{"workdir", "alpha", "/other", "refs/heads/main"},
		{"branch", "alpha", "/repo", "refs/heads/feature"},
		{"keyless", "alpha", "/repo", ""},
	} {
		job := createWorkspaceJob(t, first, different.name, different.host, different.dir, different.ref, nil)
		requireWorkspaceClaim(t, second, job.ID)
	}
	if _, ok, err := second.ClaimByID(ctx, j2.ID, 20); err != nil || !ok {
		t.Fatalf("external claim should bypass serve holds: ok=%v, err=%v", ok, err)
	}
}

func TestWorkspaceKeyUsesDeclaredBranchAndEffectiveWorkdir(t *testing.T) {
	cfg := &config.Config{Hosts: map[string]config.HostConfig{
		"alpha": {WorkdirRoot: "/jobs"},
		"win":   {OS: "windows", WorkdirRoot: `C:\jobs`},
	}}
	st := &Store{config: cfg}
	for _, tc := range []struct {
		name string
		job  Job
		want workspaceKey
	}{
		{"explicit", Job{Host: "alpha", Workdir: " /repo ", TargetRef: "refs/heads/main"}, workspaceKey{"alpha", "/repo", "refs/heads/main"}},
		{"generated", Job{ID: 12, Host: "alpha", TargetRef: "refs/heads/dev"}, workspaceKey{"alpha", "/jobs/job-12", "refs/heads/dev"}},
		{"windows", Job{ID: 12, Host: "win", TargetRef: "refs/heads/dev"}, workspaceKey{"win", `C:\jobs\job-12`, "refs/heads/dev"}},
		{"worktree", Job{Host: "alpha", Workdir: "/repo", TargetRef: "refs/heads/main", WorktreeSpec: &WorktreeSpec{Branch: "feature"}}, workspaceKey{"alpha", "/repo", "feature"}},
		{"detached", Job{Host: "alpha", Workdir: "/repo", TargetRef: "refs/heads/main", WorktreeSpec: &WorktreeSpec{BaseRef: "main"}}, workspaceKey{"alpha", "/repo", ""}},
		{"bare", Job{Host: "alpha", Workdir: "/repo", TargetRef: "main"}, workspaceKey{"alpha", "/repo", ""}},
		{"tag", Job{Host: "alpha", Workdir: "/repo", TargetRef: "refs/tags/main"}, workspaceKey{"alpha", "/repo", ""}},
		{"sha", Job{Host: "alpha", Workdir: "/repo", TargetRef: "1234567890abcdef"}, workspaceKey{"alpha", "/repo", ""}},
		{"held with generated path", Job{Host: "alpha", TargetRef: "refs/heads/main"}, workspaceKey{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := st.workspaceKey(&tc.job); got != tc.want {
				t.Fatalf("workspace key = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestWorkspaceReleasePaths(t *testing.T) {
	ctx := context.Background()
	for _, terminal := range []string{"completed", "failed", "cancelled", "manual"} {
		t.Run(terminal, func(t *testing.T) {
			st := openTestStore(t)
			owner := createWorkspaceJob(t, st, "owner", "alpha", "/repo", "refs/heads/main", nil)
			follower := createWorkspaceJob(t, st, "follower", "alpha", "/repo", "refs/heads/main", nil)
			claimed := requireWorkspaceClaim(t, st, owner.ID)
			blocker, err := st.WorkspaceConflict(ctx, follower)
			if err != nil || blocker == nil || blocker.JobID != owner.ID || blocker.HoldID != claimed.WorkspaceHoldID || blocker.HoldID == claimed.ClaimedBy {
				t.Fatalf("blocker = %+v, %v", blocker, err)
			}
			forged := *claimed
			forged.WorkspaceHoldID = "forged"
			if err := st.BeginLaunch(ctx, &forged); !errors.Is(err, ErrConflict) {
				t.Fatalf("BeginLaunch with mismatched hold = %v", err)
			}
			if err := st.BeginLaunch(ctx, claimed); err != nil {
				t.Fatal(err)
			}
			switch terminal {
			case "completed":
				_, err = st.Complete(ctx, owner.ID, claimed.ClaimedBy, "ok")
			case "failed":
				_, err = st.Fail(ctx, owner.ID, claimed.ClaimedBy, "failed")
			case "cancelled":
				_, err = st.CancelClaimed(ctx, owner.ID, claimed.ClaimedBy, "cancelled")
			case "manual":
				if err = st.ReleaseWorkspace(ctx, follower.ID, blocker.HoldID); !errors.Is(err, ErrConflict) {
					t.Fatalf("release with mismatched owner = %v", err)
				}
				err = st.ReleaseWorkspace(ctx, owner.ID, blocker.HoldID)
			}
			if err != nil {
				t.Fatal(err)
			}
			blocker, err = st.WorkspaceConflict(ctx, follower)
			if err != nil || blocker != nil {
				t.Fatalf("blocker after release = %+v, %v", blocker, err)
			}
			queued := requireWorkspaceClaim(t, st, follower.ID)
			if queued.WorkspaceHoldID == "" || queued.WorkspaceHoldID == claimed.WorkspaceHoldID {
				t.Fatalf("successor hold ID = %q", queued.WorkspaceHoldID)
			}
			events, err := st.ListPendingOutbox(ctx, 20)
			if err != nil {
				t.Fatal(err)
			}
			last := events[len(events)-1]
			if last.JobID != owner.ID || last.Event != "workspace_released" {
				t.Fatalf("missing release wake-up: %+v", last)
			}
		})
	}
}

func TestWorkspaceRequeueKeepsHoldAndRejectsStaleAttempts(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	owner := createWorkspaceJob(t, st, "owner", "alpha", "/repo", "refs/heads/main", nil)
	attempt := requireWorkspaceClaim(t, st, owner.ID)
	requeued, err := st.Reset(ctx, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := st.WorkspaceConflict(ctx, requeued)
	if err != nil || blocker == nil || blocker.JobID != owner.ID || blocker.HoldID != attempt.WorkspaceHoldID {
		t.Fatalf("self blocker = %+v, %v", blocker, err)
	}
	if _, ok, err := st.ClaimForLaunch(ctx, 20); err != nil || ok {
		t.Fatalf("requeued job with stale hold claimed: %v, %v", ok, err)
	}
	if _, err := st.Cancel(ctx, owner.ID, "cancel queued job"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Requeue(ctx, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ClaimForLaunch(ctx, 20); err != nil || ok {
		t.Fatalf("cancel/requeue released previous attempt: %v, %v", ok, err)
	}
	if err := st.ReleaseWorkspace(ctx, owner.ID, attempt.WorkspaceHoldID); err != nil {
		t.Fatal(err)
	}
	successor := requireWorkspaceClaim(t, st, owner.ID)
	if err := st.ReleaseWorkspace(ctx, owner.ID, attempt.WorkspaceHoldID); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale release = %v", err)
	}
	if _, err := st.Complete(ctx, owner.ID, attempt.ClaimedBy, "stale"); !errors.Is(err, ErrTokenMismatch) {
		t.Fatalf("stale completion = %v", err)
	}
	follower := createWorkspaceJob(t, st, "follower", "alpha", "/repo", "refs/heads/main", nil)
	blocker, err = st.WorkspaceConflict(ctx, follower)
	if err != nil || blocker == nil || blocker.HoldID != successor.WorkspaceHoldID {
		t.Fatalf("successor blocker = %+v, %v", blocker, err)
	}
}

func TestWorkspaceRollbacksAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	open := func(root string) *Store {
		t.Helper()
		st, err := Open(ctx, path, Options{Config: &config.Config{Hosts: map[string]config.HostConfig{"alpha": {WorkdirRoot: root}}}})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open("/jobs")
	owner := createWorkspaceJob(t, st, "owner", "alpha", "", "refs/heads/main", nil)
	pathForOwner := fmt.Sprintf("/jobs/job-%d", owner.ID)
	follower := createWorkspaceJob(t, st, "follower", "alpha", pathForOwner, "refs/heads/main", nil)
	held, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "held", Reason: "quota", Payload: CreateJobParams{
		Title: "held", Host: "alpha", Workdir: pathForOwner, TargetRef: "refs/heads/main",
	}})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := st.writeDB.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}

	// This write happens after the hold insert, but before the claim commits.
	exec(`CREATE TRIGGER reject_attempt BEFORE INSERT ON host_gate_attempts
		BEGIN SELECT RAISE(ABORT, 'claim write failed'); END`)
	if job, ok, err := st.ClaimForLaunch(ctx, 20); err == nil || ok || job != nil {
		t.Fatalf("failed claim = (%+v, %v, %v)", job, ok, err)
	}
	if blocker, err := st.WorkspaceConflict(ctx, follower); err != nil || blocker != nil {
		t.Fatalf("failed claim left a hold: %+v, %v", blocker, err)
	}
	exec(`DROP TRIGGER reject_attempt`)
	claimed := requireWorkspaceClaim(t, st, owner.ID)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = open("/different")
	defer st.Close()
	fresh, err := st.GetJob(ctx, owner.ID)
	if err != nil || fresh.LaunchWorkdir != pathForOwner || fresh.WorkspaceHoldID != claimed.WorkspaceHoldID {
		t.Fatalf("reopened claim = %+v, %v", fresh, err)
	}
	if blocker, err := st.HeldWorkspaceConflict(ctx, held); err != nil || blocker == nil || blocker.HoldID != claimed.WorkspaceHoldID {
		t.Fatalf("held gate job blocker = %+v, %v", blocker, err)
	}

	exec(`CREATE TRIGGER reject_release BEFORE INSERT ON signal_outbox
		WHEN NEW.event = 'workspace_released'
		BEGIN SELECT RAISE(ABORT, 'release signal failed'); END`)
	if _, err := st.Complete(ctx, owner.ID, claimed.ClaimedBy, "ok"); err == nil {
		t.Fatal("terminal transaction succeeded after outbox write failure")
	}
	fresh, err = st.GetJob(ctx, owner.ID)
	if err != nil || fresh.Status != StatusClaimed || fresh.WorkspaceHoldID != claimed.WorkspaceHoldID {
		t.Fatalf("failed terminal transaction changed claim or hold: %+v, %v", fresh, err)
	}
	exec(`DROP TRIGGER reject_release`)
	if err := st.ReleaseWorkspace(ctx, owner.ID, claimed.WorkspaceHoldID); err != nil {
		t.Fatal(err)
	}
	if blocker, err := st.HeldWorkspaceConflict(ctx, held); err != nil || blocker != nil {
		t.Fatalf("held blocker after release = %+v, %v", blocker, err)
	}
}

func TestWorkspaceChainCancellationKeepsClaimAndHold(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	run, _, err := st.CreateChainRun(ctx, CreateChainRunParams{
		RequestID: "chain", Title: "chain", DefinitionJSON: "{}", DefinitionHash: "hash", DefinitionVersion: 1,
		MaxRounds: 1, MaxSteps: 4, FirstStep: ChainStepImplement,
		First: ChainStepWrite{Params: CreateJobParams{
			Title: "implement", Host: "alpha", Workdir: "/repo", TargetRef: "refs/heads/main",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	steps, err := st.ListChainSteps(ctx, run.ID)
	if err != nil || len(steps) != 1 || steps[0].JobID == nil {
		t.Fatalf("chain steps = %+v, %v", steps, err)
	}
	claimed := requireWorkspaceClaim(t, st, *steps[0].JobID)
	if _, err := st.CancelChainRun(ctx, run.ID, "stop parent"); err != nil {
		t.Fatal(err)
	}
	if err := st.BeginLaunch(ctx, claimed); !errors.Is(err, ErrConflict) {
		t.Fatalf("BeginLaunch after parent cancellation = %v", err)
	}
	if _, err := st.ResetMissing(ctx, claimed, "preparing", true); !errors.Is(err, ErrLaunchUnconfirmed) {
		t.Fatalf("ResetMissing after parent cancellation = %v", err)
	}
	if _, err := st.BeginStateAttempt(ctx, claimed.ID, claimed.ClaimedBy, time.Now()); !errors.Is(err, ErrStateAttemptStale) {
		t.Fatalf("BeginStateAttempt without prepared output after parent cancellation = %v", err)
	}
	follower := createWorkspaceJob(t, st, "follower", "alpha", "/repo", "refs/heads/main", nil)
	blocker, err := st.WorkspaceConflict(ctx, follower)
	if err != nil || blocker == nil || blocker.HoldID != claimed.WorkspaceHoldID {
		t.Fatalf("parent cancellation released claim hold: %+v, %v", blocker, err)
	}
	if _, err := st.Complete(ctx, claimed.ID, claimed.ClaimedBy, "result"); err != nil {
		t.Fatal(err)
	}
	requireWorkspaceClaim(t, st, follower.ID)
}
