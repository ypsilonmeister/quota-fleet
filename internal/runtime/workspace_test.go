package runtime

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func createWorkspaceJob(t *testing.T, st *store.Store, id string) *store.Job {
	t.Helper()
	job, _, err := st.CreateJob(context.Background(), store.CreateJobParams{
		RequestID: id,
		Title:     id,
		Host:      "worker",
		Workdir:   "/srv/repo",
		TargetRef: "refs/heads/topic",
	})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestLauncherWorkspaceReleaseWakesQueuedJob(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, "workspace-release")
	owner := createWorkspaceJob(t, st, "owner")
	waiting := createWorkspaceJob(t, st, "waiting")
	wake := make(chan struct{}, 1)
	worker := adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{StayRunning: true}})
	launcher := NewLauncher(LauncherOptions{Store: st, Adapter: worker, MaxClaimed: 2, Logger: discardLogger()})
	dispatcher := NewDispatcher(DispatcherOptions{Store: st, NotifyCh: wake, Logger: discardLogger()})

	if _, err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("job creation did not wake the launcher")
	}
	if got := launcher.DrainOnce(ctx); got != 1 {
		t.Fatalf("initial launches = %d", got)
	}
	if worker.LaunchCalls(owner.ID) != 1 || worker.PrepareCalls(waiting.ID) != 0 {
		t.Fatal("the blocked attempt reached workspace preparation")
	}
	claimed, err := st.GetJob(ctx, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Complete(ctx, owner.ID, claimed.ClaimedBy, "finished"); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatcher.DispatchOnce(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("terminal release did not wake the launcher")
	}
	if got := launcher.DrainOnce(ctx); got != 1 || worker.LaunchCalls(waiting.ID) != 1 {
		t.Fatalf("launches after terminal release = %d", got)
	}
}

func TestLauncherWorkspaceUnknownOutcomeSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	st, stateDir := openTestStore(t, "workspace-unknown")
	owner := createWorkspaceJob(t, st, "unknown")
	waiting := createWorkspaceJob(t, st, "blocked")
	worker := adapter.NewMock(adapter.MockOptions{})
	worker.SetJobBehavior(owner.ID, adapter.MockBehavior{LaunchErr: adapter.ErrLaunchOutcomeUnknown})
	launcher := NewLauncher(LauncherOptions{Store: st, Adapter: worker, MaxClaimed: 2, Logger: discardLogger()})
	if got := launcher.DrainOnce(ctx); got != 0 || worker.LaunchCalls(owner.ID) != 1 {
		t.Fatalf("launches after uncertain detach = %d", got)
	}
	claimed, err := st.GetJob(ctx, owner.ID)
	if err != nil || claimed.Status != store.StatusClaimed || claimed.WorkspaceHoldID == "" {
		t.Fatalf("uncertain attempt lost its claim or hold: %#v %v", claimed, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(ctx, filepath.Join(stateDir, "fleet.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	launcher = NewLauncher(LauncherOptions{Store: reopened, Adapter: worker, MaxClaimed: 2, Logger: discardLogger()})
	reconciler := NewReconciler(ReconcilerOptions{
		Store: reopened, Adapter: worker,
		Now: func() time.Time { return time.Now().Add(time.Hour) }, Logger: discardLogger(),
	})
	if err := reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := launcher.DrainOnce(ctx); got != 0 || worker.PrepareCalls(waiting.ID) != 0 {
		t.Fatalf("the reopened launcher prepared or launched a conflicting attempt")
	}
	if err := reopened.ReleaseWorkspace(ctx, owner.ID, claimed.WorkspaceHoldID); err != nil {
		t.Fatal(err)
	}
	if got := launcher.DrainOnce(ctx); got != 1 || worker.LaunchCalls(waiting.ID) != 1 {
		t.Fatalf("launches after manual release = %d", got)
	}
}

func TestLauncherWorkspaceFailedClaimDoesNotPrepare(t *testing.T) {
	ctx := context.Background()
	st, stateDir := openTestStore(t, "workspace-rollback")
	job := createWorkspaceJob(t, st, "rollback")
	db, err := sql.Open("sqlite", filepath.Join(stateDir, "fleet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER fail_workspace_hold BEFORE INSERT ON workspace_holds
		BEGIN SELECT RAISE(ABORT, 'cannot save workspace hold'); END`); err != nil {
		t.Fatal(err)
	}
	worker := adapter.NewMock(adapter.MockOptions{})
	launcher := NewLauncher(LauncherOptions{Store: st, Adapter: worker, MaxClaimed: 2, Logger: discardLogger()})
	if got := launcher.DrainOnce(ctx); got != 0 || worker.PrepareCalls(job.ID) != 0 {
		t.Fatalf("failed claim reached workspace preparation")
	}
	queued, err := st.GetJob(ctx, job.ID)
	if err != nil || queued.Status != store.StatusQueued || queued.ClaimedBy != "" {
		t.Fatalf("claim did not roll back: %#v %v", queued, err)
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER fail_workspace_hold`); err != nil {
		t.Fatal(err)
	}
	if got := launcher.DrainOnce(ctx); got != 1 {
		t.Fatalf("launches after retry = %d", got)
	}
}
