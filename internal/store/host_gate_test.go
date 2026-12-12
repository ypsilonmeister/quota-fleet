package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func hostGateTestStore(t *testing.T, path, mode string, prepare bool) *Store {
	t.Helper()
	st, err := Open(context.Background(), path, Options{Config: &config.Config{
		HostGate: config.HostGateConfig{Mode: mode, PrepareRetry: prepare},
		Hosts: map[string]config.HostConfig{
			"a": {OS: "linux", MaxClaimed: 3}, "b": {OS: "linux", MaxClaimed: 3},
			"win": {OS: "windows", MaxClaimed: 1},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func hostGateJob(t *testing.T, st *Store, name, host string, parent *int64) *Job {
	t.Helper()
	job, _, err := st.CreateJob(context.Background(), CreateJobParams{
		RequestID: name, Title: name, Host: host, Pool: "p", ParentID: parent,
	})
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func hostGateClaim(t *testing.T, st *Store, id int64, max int) *Job {
	t.Helper()
	job, ok, err := st.ClaimByID(context.Background(), id, max)
	if err != nil || !ok {
		t.Fatalf("claim %d: job=%v ok=%v err=%v", id, job, ok, err)
	}
	return job
}

func observeHostForTest(t *testing.T, st *Store, host string, at time.Time, up bool) {
	t.Helper()
	ctx := context.Background()
	hosts, err := st.HostGateStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ObserveHost(ctx, host, hosts[host].Generation, at, up, ""); err != nil {
		t.Fatal(err)
	}
}

func TestHostGateIsolationRecoveryAndCapacity(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st := hostGateTestStore(t, path, "enforce", false)
	at := time.Now().Add(-time.Minute)
	for _, host := range []string{"a", "b"} {
		observeHostForTest(t, st, host, at, true)
		observeHostForTest(t, st, host, at.Add(time.Second), true)
	}

	var claimed []*Job
	for i := range 3 {
		j := hostGateJob(t, st, fmt.Sprintf("a%d", i), "a", nil)
		j = hostGateClaim(t, st, j.ID, 3)
		if err := st.BeginLaunch(ctx, j, LaunchAttemptInput{}); err != nil {
			t.Fatal(err)
		}
		if err := st.AcknowledgeLaunch(ctx, j); err != nil {
			t.Fatal(err)
		}
		claimed = append(claimed, j)
	}
	head := hostGateJob(t, st, "blocked-head", "a", nil)
	child := hostGateJob(t, st, "waiting-child", "a", &claimed[0].ID)
	b := hostGateJob(t, st, "b-normal", "b", nil)
	byID := hostGateJob(t, st, "b-by-id", "b", nil)

	observeHostForTest(t, st, "a", at.Add(2*time.Second), false)
	if _, ok, err := st.ClaimByID(ctx, byID.ID, 3); ok || err != nil {
		t.Fatalf("single failure released capacity: %v %v", ok, err)
	}
	if _, ok, err := st.ClaimByID(ctx, head.ID, 3); ok || !errors.Is(err, ErrHostGateBlocked) {
		t.Fatalf("single failure failed to block A: %v %v", ok, err)
	}

	observeHostForTest(t, st, "a", at.Add(3*time.Second), false)
	got, ok, err := st.Claim(ctx, 3)
	if err != nil || !ok || got.ID != b.ID {
		t.Fatalf("claim behind blocked head: %#v %v %v", got, ok, err)
	}
	hostGateClaim(t, st, byID.ID, 3)
	loads, err := st.ActivePoolLoads(ctx)
	if err != nil || loads["p"] != 6 {
		t.Fatalf("pace must count claimed and waiting but exclude blocked queued: %v %v", loads, err)
	}
	info, err := st.DescribeHostGate(ctx, []*Job{head, child, claimed[0]})
	if err != nil || info[head.ID].Reason != "unreachable" || info[child.ID] != nil || !info[claimed[0].ID].Unreconciled {
		t.Fatalf("job annotations: %#v %v", info, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = hostGateTestStore(t, path, "enforce", false)
	states, err := st.HostGateStates(ctx)
	if err != nil || !states["a"].Isolated || states["a"].Claimed != 3 {
		t.Fatalf("isolation after reopen: %#v %v", states["a"], err)
	}

	observeHostForTest(t, st, "a", at.Add(4*time.Second), true)
	epoch, _, err := st.HostStatusTarget(ctx, claimed[0], time.Now())
	if err != nil || epoch != 0 {
		t.Fatalf("one success qualifies for recovery: %v %v", epoch, err)
	}
	observeHostForTest(t, st, "a", at.Add(5*time.Second), false)
	observeHostForTest(t, st, "a", at.Add(6*time.Second), true)
	epoch, _, err = st.HostStatusTarget(ctx, claimed[0], time.Now())
	if err != nil || epoch != 0 {
		t.Fatalf("successes separated by a failure qualify for recovery: %v %v", epoch, err)
	}
	observeHostForTest(t, st, "a", at.Add(7*time.Second), true)
	epoch, _, err = st.HostStatusTarget(ctx, claimed[0], time.Now())
	if err != nil || epoch == 0 {
		t.Fatalf("recovery epoch: %v %v", epoch, err)
	}
	wrong := *claimed[0]
	wrong.ClaimedBy = "old-owner"
	if err := st.RecordHostStatus(ctx, &wrong, epoch, true, false); !errors.Is(err, ErrTokenMismatch) {
		t.Fatalf("wrong owner: %v", err)
	}

	// Even a live status from before recovery cannot release isolation.
	if err := st.RecordHostStatus(ctx, claimed[0], 0, true, false); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ClaimByID(ctx, head.ID, 3); ok || !errors.Is(err, ErrHostGateBlocked) {
		t.Fatalf("claim during reconciliation: %v %v", ok, err)
	}
	for _, j := range claimed[:2] {
		if err := st.RecordHostStatus(ctx, j, epoch, true, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Complete(ctx, claimed[2].ID, claimed[2].ClaimedBy, "done"); err != nil {
		t.Fatal(err)
	}
	states, err = st.HostGateStates(ctx)
	if err != nil || states["a"].Isolated || states["a"].Claimed != 2 {
		t.Fatalf("reconciled state: %#v %v", states["a"], err)
	}
	if _, ok, err := st.ClaimByID(ctx, head.ID, 3); ok || err != nil {
		t.Fatalf("new claim while above global capacity: %v %v", ok, err)
	}
}

func TestHostGateReportOnlyAndWindowsCapacity(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st := hostGateTestStore(t, path, "report-only", false)
	a := hostGateJob(t, st, "a", "a", nil)
	w1 := hostGateJob(t, st, "win1", "win", nil)
	w2 := hostGateJob(t, st, "win2", "win", nil)
	if err := st.PauseHost(ctx, "a", true); err != nil {
		t.Fatal(err)
	}
	info, err := st.DescribeHostGate(ctx, []*Job{a})
	if err != nil || info[a.ID].Reason != "paused" {
		t.Fatalf("report-only projection: %#v %v", info, err)
	}
	hostGateClaim(t, st, a.ID, 3)
	hostGateClaim(t, st, w1.ID, 3)
	if loads, err := st.ActivePoolLoads(ctx); err != nil || loads["p"] != 3 {
		t.Fatalf("report-only pace: %v %v", loads, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = hostGateTestStore(t, path, "enforce", false)
	if _, ok, err := st.ClaimByID(ctx, w2.ID, 3); ok || !errors.Is(err, ErrHostGateBlocked) {
		t.Fatalf("Windows cap: %v %v", ok, err)
	}
	if err := st.PauseHost(ctx, "a", false); err != nil {
		t.Fatal(err)
	}
	states, err := st.HostGateStates(ctx)
	if err != nil || states["a"].PausedAt != 0 {
		t.Fatalf("resume: %#v %v", states["a"], err)
	}
	h := states["a"]
	if err := st.ObserveHost(ctx, "a", h.Generation-1, time.Now(), true, ""); err != nil {
		t.Fatal(err)
	}
	states, err = st.HostGateStates(ctx)
	if err != nil || states["a"].ObservedAt != 0 {
		t.Fatalf("old generation accepted: %#v %v", states["a"], err)
	}
}

func TestHostGatePreparationRetryAndUncertainLaunch(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fleet.db")
	st := hostGateTestStore(t, path, "report-only", true)
	parent := hostGateJob(t, st, "parent", "a", nil)
	child := hostGateJob(t, st, "child", "a", &parent.ID)
	for failure := 1; failure <= config.HostGatePrepareLimit; failure++ {
		j, ok, err := st.Claim(ctx, 3)
		if err != nil || !ok || j.ID != parent.ID {
			t.Fatalf("launcher claim: %v %v %v", j, ok, err)
		}
		reset, err := st.RetryPreparation(ctx, j, false)
		if err != nil || reset.Status != StatusQueued || reset.Attempts != 0 || reset.ID != j.ID || reset.Host != j.Host {
			t.Fatalf("prepare reset: %#v %v", reset, err)
		}
		pending, err := st.PendingPreparationLimitReports(ctx)
		want := 0
		if failure == config.HostGatePrepareLimit {
			want = 1
		}
		if err != nil || len(pending["a"]) != want {
			t.Fatalf("pending after %d failures: %v %v", failure, pending, err)
		}
		h, err := st.HostGateStates(ctx)
		if err != nil || h["a"].BackoffUntil-h["a"].BackoffAt != int64(60<<(failure-1)) {
			t.Fatalf("backoff at failure %d: %#v %v", failure, h["a"], err)
		}
		if _, ok, err := st.ClaimByID(ctx, parent.ID, 3); ok || !errors.Is(err, ErrHostGateBlocked) {
			t.Fatalf("held during backoff: %v %v", ok, err)
		}
		if _, err := st.writeDB.ExecContext(ctx, `UPDATE host_gate SET backoff_until=0 WHERE host='a'`); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := st.ClaimByID(ctx, parent.ID, 3); ok || !errors.Is(err, ErrHostGateBlocked) {
		t.Fatalf("review limit after backoff: %v %v", ok, err)
	}
	pending, err := st.PendingPreparationLimitReports(ctx)
	if err != nil || len(pending["a"]) != 1 || pending["a"][0].JobID != parent.ID {
		t.Fatalf("pending limit: %v %v", pending, err)
	}
	if err := st.MarkPreparationLimitsReported(ctx, pending["a"]); err != nil {
		t.Fatal(err)
	}
	pending, err = st.PendingPreparationLimitReports(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("reported limit is still pending: %v %v", pending, err)
	}
	got, err := st.GetJob(ctx, child.ID)
	if err != nil || got.Status != StatusWaiting || *got.ParentID != parent.ID {
		t.Fatalf("child remains waiting: %#v %v", got, err)
	}
	if err := st.ResumePreparation(ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	j := hostGateClaim(t, st, parent.ID, 3)
	if err := st.BeginLaunch(ctx, j, LaunchAttemptInput{}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = hostGateTestStore(t, path, "report-only", false)
	if _, err := st.ResetMissing(ctx, j, "intent", false); !errors.Is(err, ErrLaunchUnconfirmed) {
		t.Fatalf("intent persists across restart and mode change: %v", err)
	}
	if _, err := st.ResolveStoppedClaim(ctx, j.ID, "old-token"); !errors.Is(err, ErrTokenMismatch) {
		t.Fatalf("resolution accepted old ownership: %v", err)
	}
	if err := st.AcknowledgeLaunch(ctx, j); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResetMissing(ctx, j, "acknowledged", false); err != nil {
		t.Fatalf("acknowledged attempt retains stale reset: %v", err)
	}
}

func TestHostGateParallelWindowsClaim(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "enforce", false)
	var wg sync.WaitGroup
	results := make(chan bool, 8)
	for i := range cap(results) {
		j := hostGateJob(t, st, fmt.Sprintf("parallel-%d", i), "win", nil)
		wg.Go(func() {
			_, ok, err := st.ClaimByID(ctx, j.ID, 3)
			if err != nil && !errors.Is(err, ErrHostGateBlocked) {
				t.Errorf("claim: %v", err)
			}
			results <- ok
		})
	}
	wg.Wait()
	close(results)
	n := 0
	for claimed := range results {
		if claimed {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("claimed %d, want one", n)
	}
}

func TestHostGateStaleObservationDoesNotReleaseSlots(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "enforce", false)
	first := hostGateJob(t, st, "a-running", "a", nil)
	old := time.Now().Add(-2 * config.HostGateTTL)
	observeHostForTest(t, st, "a", time.Now().Add(-time.Minute), true)
	observeHostForTest(t, st, "a", time.Now(), true)
	hostGateClaim(t, st, first.ID, 1)
	observeHostForTest(t, st, "a", old, false)
	queued := hostGateJob(t, st, "a-stale", "a", nil)
	win := hostGateJob(t, st, "win", "win", nil)
	if _, ok, err := st.ClaimByID(ctx, queued.ID, 1); ok || !errors.Is(err, ErrHostGateBlocked) {
		t.Fatalf("claim with stale probe: %v %v", ok, err)
	}
	if _, ok, err := st.ClaimByID(ctx, win.ID, 1); ok || err != nil {
		t.Fatalf("stale probe released global slot: %v %v", ok, err)
	}
	observeHostForTest(t, st, "a", time.Now(), false)
	states, err := st.HostGateStates(ctx)
	if err != nil || states["a"].Isolated || states["a"].Failures != 1 {
		t.Fatalf("failure from old sweep counted in new streak: %#v %v", states["a"], err)
	}
}

func TestHostGatePreparationPreservesChainAndHonorsCancellation(t *testing.T) {
	ctx := context.Background()
	for _, cancelled := range []bool{false, true} {
		st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "report-only", true)
		req := fmt.Sprintf("chain-%v", cancelled)
		run, _, err := st.CreateChainRun(ctx, CreateChainRunParams{
			RequestID: req, Title: req, DefinitionJSON: "{}", DefinitionHash: req, DefinitionVersion: 1,
			MaxRounds: 1, MaxSteps: 4, FirstStep: ChainStepImplement,
			First: ChainStepWrite{Params: CreateJobParams{Title: "implement", Host: "b"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		steps, err := st.ListChainSteps(ctx, run.ID)
		if err != nil || len(steps) != 1 || steps[0].JobID == nil {
			t.Fatalf("steps: %#v %v", steps, err)
		}
		job, ok, err := st.Claim(ctx, 3)
		if err != nil || !ok || *steps[0].JobID != job.ID {
			t.Fatalf("claim: %#v %v %v", job, ok, err)
		}
		want := StatusQueued
		if cancelled {
			if _, err := st.CancelChainRun(ctx, run.ID, "test cancellation"); err != nil {
				t.Fatal(err)
			}
			want = StatusCancelled
		}
		got, err := st.RetryPreparation(ctx, job, false)
		if err != nil || got.ID != job.ID || got.ChainRunID != run.ID || got.ChainSeq != 1 || got.Status != want {
			t.Fatalf("preparation for cancelled=%v: %#v %v", cancelled, got, err)
		}
	}
}

func TestHostGateReleasedQuotaHoldOmittedFromPace(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "enforce", false)
	params := CreateJobParams{RequestID: "held-by-quota", Title: "held by quota", Host: "a", Pool: "p"}
	held, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: params.RequestID, Pool: "p", Payload: params, Reason: "test"})
	if err != nil {
		t.Fatal(err)
	}
	job, _, err := st.CreateJob(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkHeldReleased(ctx, held.ID, job.ID, "p"); err != nil {
		t.Fatal(err)
	}
	if loads, err := st.ActivePoolLoads(ctx); err != nil || loads["p"] != 0 {
		t.Fatalf("released but unobserved host contributed to pace: %v %v", loads, err)
	}
	observeHostForTest(t, st, "a", time.Now().Add(-time.Minute), true)
	observeHostForTest(t, st, "a", time.Now(), true)
	if loads, err := st.ActivePoolLoads(ctx); err != nil || loads["p"] != 1 {
		t.Fatalf("recovered host missing from pace: %v %v", loads, err)
	}
}

func TestHostGateOutageKeepsJobsOnOriginalHostUntilRecovery(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "enforce", true)
	at := time.Now().Add(-time.Minute)
	for i := range 2 {
		observeHostForTest(t, st, "a", at.Add(time.Duration(i)*time.Second), false)
		observeHostForTest(t, st, "b", at.Add(time.Duration(i)*time.Second), true)
	}

	var held []*Job
	for i := range 8 {
		held = append(held, hostGateJob(t, st, fmt.Sprintf("outage-%d", i), "a", nil))
	}
	child := hostGateJob(t, st, "child", "a", &held[0].ID)
	healthy := hostGateJob(t, st, "healthy", "b", nil)
	job, ok, err := st.Claim(ctx, 3)
	if err != nil || !ok || job.ID != healthy.ID {
		t.Fatalf("healthy host claim behind held jobs: %#v %v %v", job, ok, err)
	}
	if job, ok, err := st.Claim(ctx, 3); err != nil || ok {
		t.Fatalf("outage job claimed despite spare capacity: %#v %v %v", job, ok, err)
	}
	for _, original := range held {
		if _, ok, err := st.ClaimByID(ctx, original.ID, 3); ok || !errors.Is(err, ErrHostGateBlocked) {
			t.Fatalf("explicit claim for %d: %v %v", original.ID, ok, err)
		}
		got, err := st.GetJob(ctx, original.ID)
		if err != nil || got.Status != StatusQueued || got.Host != "a" || got.Attempts != 0 {
			t.Fatalf("held job changed: %#v %v", got, err)
		}
	}
	if got, err := st.GetJob(ctx, child.ID); err != nil || got.Status != StatusWaiting {
		t.Fatalf("child changed during outage: %#v %v", got, err)
	}

	observeHostForTest(t, st, "a", at.Add(2*time.Second), true)
	if _, ok, err := st.Claim(ctx, 3); err != nil || ok {
		t.Fatalf("released after a single success: %v %v", ok, err)
	}
	observeHostForTest(t, st, "a", at.Add(3*time.Second), true)
	job, ok, err = st.Claim(ctx, 3)
	if err != nil || !ok || job.ID != held[0].ID || job.Host != "a" {
		t.Fatalf("same job was not released on its original host: %#v %v %v", job, ok, err)
	}
}

func TestJobLaunchAttempt(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "report-only", true)
	job := hostGateJob(t, st, "tracked-log", "a", nil)
	if token, tracked, err := st.JobLaunchAttempt(ctx, job.ID); token != "" || tracked || err != nil {
		t.Fatalf("missing attempt = %q, %t, %v", token, tracked, err)
	}
	job = hostGateClaim(t, st, job.ID, 1)
	if err := st.BeginLaunch(ctx, job, LaunchAttemptInput{}); err != nil {
		t.Fatal(err)
	}
	if token, tracked, err := st.JobLaunchAttempt(ctx, job.ID); token != job.ClaimedBy || !tracked || err != nil {
		t.Fatalf("recorded attempt = %q, %t, %v", token, tracked, err)
	}
}
