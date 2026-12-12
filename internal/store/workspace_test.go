package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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
			if err := st.BeginLaunch(ctx, &forged, LaunchAttemptInput{}); !errors.Is(err, ErrConflict) {
				t.Fatalf("BeginLaunch with mismatched hold = %v", err)
			}
			if err := st.BeginLaunch(ctx, claimed, LaunchAttemptInput{}); err != nil {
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

func requireWorkspaceReleased(t *testing.T, st *Store, job *Job) {
	t.Helper()
	ctx := context.Background()
	blocker, err := st.WorkspaceConflict(ctx, job)
	if err != nil || blocker != nil {
		t.Fatalf("blocker after release = %+v, %v", blocker, err)
	}
	events, err := st.ListPendingOutbox(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.JobID == job.ID && event.Src == "workspace_release" && event.Event == "workspace_released" {
			return
		}
	}
	t.Fatalf("missing workspace release event for job %d", job.ID)
}

func requireNewWorkspaceHold(t *testing.T, claim, previous *Job) {
	t.Helper()
	if claim.WorkspaceHoldID == "" || claim.WorkspaceHoldID == previous.WorkspaceHoldID {
		t.Fatalf("successor hold ID = %q, previous = %q", claim.WorkspaceHoldID, previous.WorkspaceHoldID)
	}
}

func requireWorkspaceStillClaimed(t *testing.T, st *Store, previous *Job) {
	t.Helper()
	job, err := st.GetJob(context.Background(), previous.ID)
	if err != nil || job.Status != StatusClaimed || job.ClaimedBy != previous.ClaimedBy ||
		job.WorkspaceHoldID == "" || job.WorkspaceHoldID != previous.WorkspaceHoldID ||
		job.RateLimitRetries != previous.RateLimitRetries || job.Attempts != previous.Attempts || job.RetryAfter != nil {
		t.Fatalf("claim changed from %+v to %+v (%v)", previous, job, err)
	}
}

func TestWorkspaceResetReleasesHoldAndRejectsStaleAttempts(t *testing.T) {
	ctx := context.Background()
	for _, phase := range []string{"preparing", "acknowledged", "intent"} {
		t.Run(phase, func(t *testing.T) {
			st := openTestStore(t)
			owner := createWorkspaceJob(t, st, "owner", "alpha", "/repo", "refs/heads/main", nil)
			attempt := requireWorkspaceClaim(t, st, owner.ID)
			if phase != "preparing" {
				if err := st.BeginLaunch(ctx, attempt, LaunchAttemptInput{}); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "acknowledged" {
				if err := st.AcknowledgeLaunch(ctx, attempt); err != nil {
					t.Fatal(err)
				}
			}
			requeued, err := st.Reset(ctx, owner.ID)
			if phase == "intent" {
				if !errors.Is(err, ErrLaunchUnconfirmed) {
					t.Fatalf("tracked intent reset = %v", err)
				}
				requireWorkspaceStillClaimed(t, st, attempt)
				requeued, err = st.ResolveStoppedClaim(ctx, owner.ID, attempt.ClaimedBy)
			}
			if err != nil || requeued.Status != StatusQueued {
				t.Fatalf("reset = %+v, %v", requeued, err)
			}
			requireWorkspaceReleased(t, st, requeued)
			successor := requireWorkspaceClaim(t, st, owner.ID)
			requireNewWorkspaceHold(t, successor, attempt)
			if err := st.ReleaseWorkspace(ctx, owner.ID, attempt.WorkspaceHoldID); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale release = %v", err)
			}
			if _, err := st.Complete(ctx, owner.ID, attempt.ClaimedBy, "stale"); !errors.Is(err, ErrTokenMismatch) {
				t.Fatalf("stale completion = %v", err)
			}
			follower := createWorkspaceJob(t, st, "follower", "alpha", "/repo", "refs/heads/main", nil)
			blocker, err := st.WorkspaceConflict(ctx, follower)
			if err != nil || blocker == nil || blocker.HoldID != successor.WorkspaceHoldID {
				t.Fatalf("successor blocker = %+v, %v", blocker, err)
			}
			if job, ok, err := st.ClaimForLaunch(ctx, 20); err != nil || ok {
				t.Fatalf("conflicting claim = %+v, %v, %v", job, ok, err)
			}
		})
	}
}

func TestWorkspacePreparationRetryReleasesHold(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"preparation", "repair", "staging"} {
		t.Run(mode, func(t *testing.T) {
			st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "report-only", true)
			job := createWorkspaceJob(t, st, "owner", "a", "/repo", "refs/heads/main", nil)
			attempt := requireWorkspaceClaim(t, st, job.ID)
			var queued *Job
			var err error
			if mode == "staging" {
				if err := st.BeginLaunch(ctx, attempt, LaunchAttemptInput{}); err != nil {
					t.Fatal(err)
				}
				queued, err = st.RetryLaunchStaging(ctx, attempt)
			} else {
				queued, err = st.RetryPreparation(ctx, attempt, mode == "repair")
			}
			if err != nil || queued.Status != StatusQueued || queued.Attempts != 0 {
				t.Fatalf("retry = %+v, %v", queued, err)
			}
			requireWorkspaceReleased(t, st, queued)
			states, err := st.HostGateStates(ctx)
			if host := states["a"]; err != nil || host.BackoffUntil-host.BackoffAt != 60 {
				t.Fatalf("preparation backoff = %+v, %v", host, err)
			}
			if job, ok, err := st.ClaimForLaunch(ctx, 20); err != nil || ok {
				t.Fatalf("claim during backoff = %+v, %v, %v", job, ok, err)
			}
			if _, err := st.writeDB.ExecContext(ctx, `UPDATE host_gate SET backoff_until=0 WHERE host='a'`); err != nil {
				t.Fatal(err)
			}
			if mode == "repair" {
				if job, ok, err := st.ClaimForLaunch(ctx, 20); err != nil || ok {
					t.Fatalf("claim pending inspection = %+v, %v, %v", job, ok, err)
				}
				if err := st.ResumePreparation(ctx, job.ID); err != nil {
					t.Fatal(err)
				}
			}
			requireNewWorkspaceHold(t, requireWorkspaceClaim(t, st, job.ID), attempt)
		})
	}
}

func TestWorkspaceManualRequeueAfterTerminalRelease(t *testing.T) {
	ctx := context.Background()
	for _, terminal := range []string{"failed", "cancelled"} {
		t.Run(terminal, func(t *testing.T) {
			st := openTestStore(t)
			job := createWorkspaceJob(t, st, "owner", "alpha", "/repo", "refs/heads/main", nil)
			attempt := requireWorkspaceClaim(t, st, job.ID)
			var err error
			if terminal == "failed" {
				_, err = st.Fail(ctx, job.ID, attempt.ClaimedBy, "failed")
			} else {
				_, err = st.CancelClaimed(ctx, job.ID, attempt.ClaimedBy, "cancelled")
			}
			if err != nil {
				t.Fatal(err)
			}
			requireWorkspaceReleased(t, st, job)
			if _, err := st.Requeue(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			requireNewWorkspaceHold(t, requireWorkspaceClaim(t, st, job.ID), attempt)
		})
	}
}

func rejectWorkspaceRelease(t *testing.T, st *Store) {
	t.Helper()
	_, err := st.writeDB.Exec(`CREATE TRIGGER reject_workspace_release BEFORE INSERT ON signal_outbox
		WHEN NEW.src = 'workspace_release' AND NEW.event = 'workspace_released'
		BEGIN SELECT RAISE(ABORT, 'test workspace release rejected'); END`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceResetRollsBackOnReleaseFailure(t *testing.T) {
	ctx := context.Background()
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			st := openTestStore(t)
			job := createWorkspaceJob(t, st, "owner", "alpha", "/repo", "refs/heads/main", nil)
			attempt := requireWorkspaceClaim(t, st, job.ID)
			rejectWorkspaceRelease(t, st)
			var err error
			if retry {
				_, err = st.RetryPreparation(ctx, attempt, true)
			} else {
				_, err = st.Reset(ctx, job.ID)
			}
			if err == nil || !strings.Contains(err.Error(), "test workspace release rejected") {
				t.Fatalf("reset error = %v", err)
			}
			requireWorkspaceStillClaimed(t, st, attempt)
			var records int
			err = st.writeDB.QueryRowContext(ctx, `SELECT count(*) FROM host_gate_preparations WHERE job_id = ?`, job.ID).Scan(&records)
			if err != nil || records != 0 {
				t.Fatalf("preparation records after rollback = %d, %v", records, err)
			}
		})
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
	if err := st.BeginLaunch(ctx, claimed, LaunchAttemptInput{}); !errors.Is(err, ErrConflict) {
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
