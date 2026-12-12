package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type fencedRig struct {
	t      *testing.T
	ctx    context.Context
	st     *store.Store
	mock   *adapter.MockAdapter
	notif  *recordingNotifier
	rec    *Reconciler
	job    *store.Job
	nonce  string
	cap    int
	fakeAt time.Time
}

// newFencedRig claims a job on a mock launcher (fenced or not) whose launch answers
// launchErr, so the job stays at the intent (launch outcome unknown) or acknowledged phase.
func newFencedRig(t *testing.T, beh adapter.MockBehavior, cap int) *fencedRig {
	t.Helper()
	r := &fencedRig{t: t, ctx: context.Background(), notif: &recordingNotifier{}, cap: cap}
	r.st, _ = openTestStore(t, "fenced")
	r.mock = adapter.NewMock(adapter.MockOptions{Default: beh})
	if _, _, err := r.st.CreateJob(r.ctx, store.CreateJobParams{RequestID: "j", Title: "j", Agent: "claude", Host: "worker", Workdir: "/w"}); err != nil {
		t.Fatal(err)
	}
	launcher := NewLauncher(LauncherOptions{Store: r.st, Adapter: r.mock, MaxClaimed: 2, Logger: discardLogger()})
	launcher.DrainOnce(r.ctx)
	jobs, err := listAllByStatus(r.ctx, r.st, store.StatusClaimed)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claimed jobs: %v %v", jobs, err)
	}
	r.job = jobs[0]
	r.nonce = store.ClaimNonce(r.job.ClaimedBy)
	r.fakeAt = time.Now().UTC().Add(25 * time.Minute)
	r.rec = NewReconciler(ReconcilerOptions{Store: r.st, Adapter: r.mock, Notifier: r.notif,
		StaleClaimedAfter: 10 * time.Minute, AttemptsCap: cap, Now: func() time.Time { return r.fakeAt }, Logger: discardLogger()})
	return r
}

func (r *fencedRig) reconcile() {
	r.t.Helper()
	if err := r.rec.ReconcileOnce(r.ctx); err != nil {
		r.t.Fatal(err)
	}
}

func (r *fencedRig) status() store.Status {
	r.t.Helper()
	j, err := r.st.GetJob(r.ctx, r.job.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	return j.Status
}

func (r *fencedRig) attempt() *store.LaunchAttempt {
	r.t.Helper()
	a, err := r.st.LaunchAttempt(r.ctx, r.job.ID, r.nonce)
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func (r *fencedRig) reportKinds() map[string]int {
	out := map[string]int{}
	for _, rep := range r.notif.Reports() {
		out[rep.Kind]++
	}
	return out
}

var lostDetach = adapter.MockBehavior{Fenced: true, ForceMissing: true, LaunchErr: adapter.ErrLaunchOutcomeUnknown}

// T-B1-1 (launcher): a fenced attempt is tracked, and the plan's row is written with the intent.
func TestLauncherRecordsFencedAttempt(t *testing.T) {
	r := newFencedRig(t, lostDetach, 3)
	if !r.attempt().Fenced {
		t.Fatal("attempt row not fenced")
	}
	tracked, _ := func() (bool, error) { _, tr, err := r.st.JobLaunchAttempt(r.ctx, r.job.ID); return tr, err }()
	if !tracked {
		t.Fatal("fenced intent is not tracked")
	}
}

// T-B1-1w: an unfenced launcher keeps the classic rules: the reconciler resets a missing
// intent without any revoke command.
func TestUnfencedAttemptIsNotRevoked(t *testing.T) {
	r := newFencedRig(t, adapter.MockBehavior{ForceMissing: true}, 3)
	if r.attempt().Fenced {
		t.Fatal("attempt row fenced")
	}
	r.reconcile()
	if len(r.mock.RevokeCalls()) != 0 {
		t.Fatalf("revoke commands issued for an unfenced attempt: %v", r.mock.RevokeCalls())
	}
	if r.status() != store.StatusQueued {
		t.Fatalf("status = %s, want the classic reset to queued", r.status())
	}
}

// T-B3-1 / T-B3-2: an attempt that never took the start right is revoked and the claim is
// reset in the same pass; the attempt records outcome=revoked.
func TestReconcilerRevokesLostIntent(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  adapter.RevokeResult
	}{
		{"created now", adapter.RevokeResult{Owner: "revoked", Created: true, Stopped: true}},
		{"revoked before", adapter.RevokeResult{Owner: "revoked", Stopped: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beh := lostDetach
			beh.Revoke = &tc.res
			r := newFencedRig(t, beh, 3)
			r.reconcile()
			if r.status() != store.StatusQueued {
				t.Fatalf("status = %s, want queued", r.status())
			}
			if got := r.attempt().Outcome; got != store.AttemptOutcomeRevoked {
				t.Fatalf("outcome = %q", got)
			}
			if calls := r.mock.RevokeCalls(); len(calls) != 1 || calls[0] != r.nonce {
				t.Fatalf("revoke calls = %v", calls)
			}
		})
	}
}

// T-B3-3: the CLI was started and only the process record was lost: the claim is kept, the
// process is recorded again and the launch is acknowledged.
func TestReconcilerRecoversLostProcessRecord(t *testing.T) {
	beh := lostDetach
	beh.Revoke = &adapter.RevokeResult{Owner: "run", Processes: []adapter.AttemptProcess{{PID: 900, StartTime: "9"}, {PID: 500, StartTime: "5"}}}
	r := newFencedRig(t, beh, 3)
	r.reconcile()
	if r.status() != store.StatusClaimed {
		t.Fatalf("status = %s, want claimed", r.status())
	}
	if pids := r.mock.RecordedPIDs(); len(pids) != 1 || pids[0].PID != 500 {
		t.Fatalf("recorded pids = %+v, want the lowest pid", pids)
	}
	if _, phase, err := r.st.HostStatusTarget(r.ctx, r.job, time.Now()); err != nil || phase != "acknowledged" {
		t.Fatalf("phase = %q %v", phase, err)
	}
}

// T-B3-4: owner=run, no process, no done: interrupted. The stopped marker is written, then
// the claim is reset with outcome=interrupted (T-B7-1 shape).
func TestReconcilerRequeuesInterruptedAttempt(t *testing.T) {
	beh := lostDetach
	beh.Revoke = &adapter.RevokeResult{Owner: "run"}
	r := newFencedRig(t, beh, 3)
	r.reconcile()
	if r.status() != store.StatusQueued {
		t.Fatalf("status = %s, want queued", r.status())
	}
	if got := r.mock.StoppedMarks(); len(got) != 1 || got[0] != r.nonce {
		t.Fatalf("stopped marks = %v", got)
	}
	if got := r.attempt().Outcome; got != store.AttemptOutcomeInterrupted {
		t.Fatalf("outcome = %q", got)
	}
}

// T-B3-5: owner=run, done present but no exit observed yet: the claim is kept.
func TestReconcilerKeepsDoneAttemptWithoutExit(t *testing.T) {
	beh := lostDetach
	beh.Revoke = &adapter.RevokeResult{Owner: "run", Done: true}
	r := newFencedRig(t, beh, 3)
	r.reconcile()
	if r.status() != store.StatusClaimed || len(r.mock.StoppedMarks()) != 0 {
		t.Fatalf("status = %s marks=%v", r.status(), r.mock.StoppedMarks())
	}
}

// T-B1-6 (worker unreachable): the intent is kept, the reason is recorded for `job explain`,
// and after three stale periods the stuck report fires exactly once.
func TestReconcilerKeepsUnreachableIntentAndReportsStuck(t *testing.T) {
	beh := lostDetach
	beh.RevokeErr = errors.New("ssh: connection refused")
	r := newFencedRig(t, beh, 3)
	r.reconcile()
	if r.status() != store.StatusClaimed {
		t.Fatalf("status = %s, want claimed", r.status())
	}
	if got := r.attempt().RevokeError; got != "ssh: connection refused" {
		t.Fatalf("revoke error = %q", got)
	}
	if r.reportKinds()["launch_unconfirmed_stuck"] != 0 {
		t.Fatal("stuck reported too early")
	}
	r.fakeAt = time.Now().UTC().Add(31 * time.Minute)
	r.reconcile()
	r.reconcile()
	if r.reportKinds()["launch_unconfirmed_stuck"] != 1 {
		t.Fatalf("reports = %v", r.reportKinds())
	}
	// Declaring the attempt stopped settles the claim and records the operator's word.
	if _, err := r.st.ResolveStoppedClaim(r.ctx, r.job.ID, r.job.ClaimedBy); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.st.OperatorStoppedNonces(r.ctx, r.job.ID); len(got) != 1 || got[0] != r.nonce {
		t.Fatalf("operator stopped = %v", got)
	}
}

// T-B1-6 (worker cut off entirely): the status probe itself fails, so the revoke is never
// reached. The claim is kept, and the stuck report still fires exactly once after three stale periods.
func TestReconcilerReportsStuckWhenStatusProbeFails(t *testing.T) {
	beh := lostDetach
	beh.StatusErr = errors.New("ssh transport error (exit 255): connection timed out")
	r := newFencedRig(t, beh, 3)
	r.reconcile()
	if r.status() != store.StatusClaimed {
		t.Fatalf("status = %s, want claimed", r.status())
	}
	if r.reportKinds()["launch_unconfirmed_stuck"] != 0 {
		t.Fatal("stuck reported too early")
	}
	r.fakeAt = time.Now().UTC().Add(31 * time.Minute)
	r.reconcile()
	r.reconcile()
	if r.reportKinds()["launch_unconfirmed_stuck"] != 1 {
		t.Fatalf("reports = %v", r.reportKinds())
	}
	if r.status() != store.StatusClaimed {
		t.Fatalf("status = %s, want claimed", r.status())
	}
}

// T-B7-2: if the stopped marker cannot be written, the claim is not reset.
func TestReconcilerKeepsClaimWhenStoppedMarkerFails(t *testing.T) {
	beh := lostDetach
	beh.Revoke = &adapter.RevokeResult{Owner: "run"}
	beh.MarkStoppedErr = errors.New("read-only")
	r := newFencedRig(t, beh, 3)
	r.reconcile()
	if r.status() != store.StatusClaimed {
		t.Fatalf("status = %s, want claimed", r.status())
	}
}

// T-B7-3: at attempts_cap the interrupted attempt is marked stopped, not reset, and the cap is
// reported once.
func TestReconcilerInterruptedAtAttemptsCap(t *testing.T) {
	beh := lostDetach
	beh.Revoke = &adapter.RevokeResult{Owner: "run"}
	r := newFencedRig(t, beh, 1)
	r.reconcile()
	r.reconcile()
	if r.status() != store.StatusClaimed {
		t.Fatalf("status = %s, want claimed", r.status())
	}
	if len(r.mock.StoppedMarks()) == 0 {
		t.Fatal("stopped marker not written at the cap")
	}
	if r.reportKinds()["stale_claimed_attempts_cap"] != 1 {
		t.Fatalf("reports = %v", r.reportKinds())
	}
}

// T-A-15: an interrupted attempt that never wrote agent.session still hands its session to the
// next attempt when the sampler had seen it (the evidence comes from agent.session.cand).
func TestReconcilerKeepsSessionFromCandidate(t *testing.T) {
	const id = "12121212-2222-3333-4444-555555555555"
	beh := lostDetach
	beh.Revoke = &adapter.RevokeResult{Owner: "run"}
	beh.Evidence = &adapter.Evidence{LaunchRecord: adapter.LaunchRecordOK, LaunchMode: adapter.LaunchModeFresh,
		LaunchPinned: adapter.LaunchPinnedYes, SessionID: id, SessionFromCandidate: true}
	r := newFencedRig(t, beh, 3)
	r.reconcile()
	if r.status() != store.StatusQueued {
		t.Fatalf("status = %s, want queued", r.status())
	}
	job, err := r.st.GetJob(r.ctx, r.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.SessionID != id || job.SessionSource != store.SessionSourceCaptured {
		t.Fatalf("session = %q (%s)", job.SessionID, job.SessionSource)
	}
	if a := r.attempt(); a.SessionID != id || a.Outcome != store.AttemptOutcomeInterrupted {
		t.Fatalf("attempt: %+v", a)
	}
}

type endpointMock struct {
	*adapter.MockAdapter
	fp string
}

func (e endpointMock) CurrentEndpointFP(*store.Job) (string, error) { return e.fp, nil }

// T-B2-7: a changed endpoint is reported once per attempt, and does not stop the observation.
func TestReconcilerReportsEndpointChangedOnce(t *testing.T) {
	for _, tc := range []struct {
		name, now string
		want      int
	}{{"changed", "fp-new", 1}, {"unchanged", "fp-old", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, _ := openTestStore(t, "ep")
			if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "j", Title: "j", Agent: "claude", Host: "w", Workdir: "/w"}); err != nil {
				t.Fatal(err)
			}
			job, ok, err := st.Claim(ctx, 1)
			if err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
			if err := st.BeginLaunch(ctx, job, store.LaunchAttemptInput{Nonce: store.ClaimNonce(job.ClaimedBy), Fenced: true, PlannedMode: "fresh", EndpointFP: "fp-old"}); err != nil {
				t.Fatal(err)
			}
			if err := st.AcknowledgeLaunch(ctx, job); err != nil {
				t.Fatal(err)
			}
			notif := &recordingNotifier{}
			mock := adapter.NewMock(adapter.MockOptions{Default: adapter.MockBehavior{Fenced: true}})
			rec := NewReconciler(ReconcilerOptions{Store: st, Adapter: endpointMock{mock, tc.now}, Notifier: notif,
				StaleClaimedAfter: 10 * time.Minute, AttemptsCap: 3, Logger: discardLogger()})
			for i := 0; i < 3; i++ {
				if err := rec.ReconcileOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			n := 0
			for _, rep := range notif.Reports() {
				if rep.Kind == "endpoint_changed" {
					n++
				}
			}
			if n != tc.want {
				t.Fatalf("endpoint_changed reports = %d, want %d", n, tc.want)
			}
			if got, _ := st.GetJob(ctx, job.ID); got.Status != store.StatusClaimed {
				t.Fatalf("status = %s", got.Status)
			}
		})
	}
}
