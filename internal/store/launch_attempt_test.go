package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func attemptInput(job *Job, fenced bool) LaunchAttemptInput {
	return LaunchAttemptInput{
		Nonce: ClaimNonce(job.ClaimedBy), Fenced: fenced, PlannedMode: "resume", PlannedModel: "m1", Pinned: true,
		FallbackModel: "m2", FallbackPinned: true, ResumeSessionID: "sid", CaptureMethod: "agy_json_dir",
		BindingJSON: `{"os":"linux"}`, EndpointFP: "fp",
	}
}

// T-B1-1 / T-B1-1w: a fenced attempt is always tracked, an unfenced one follows the old rule.
func TestBeginLaunchTrackingFollowsFencing(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		fenced  bool
		tracked bool
	}{{"fenced", true, true}, {"unfenced", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "", false)
			job := hostGateClaim(t, st, hostGateJob(t, st, "j", "a", nil).ID, 3)
			if err := st.BeginLaunch(ctx, job, attemptInput(job, tc.fenced)); err != nil {
				t.Fatal(err)
			}
			if job.LaunchTracked != tc.tracked {
				t.Fatalf("LaunchTracked = %v, want %v", job.LaunchTracked, tc.tracked)
			}
			_, tracked, err := st.JobLaunchAttempt(ctx, job.ID)
			if err != nil || tracked != tc.tracked {
				t.Fatalf("stored tracked = %v err=%v, want %v", tracked, err, tc.tracked)
			}
			a, err := st.LaunchAttempt(ctx, job.ID, ClaimNonce(job.ClaimedBy))
			if err != nil {
				t.Fatal(err)
			}
			if a.Fenced != tc.fenced || a.PlannedModel != "m1" || !a.Pinned || a.FallbackModel != "m2" || !a.FallbackPinned ||
				a.ResumeSessionID != "sid" || a.CaptureMethod != "agy_json_dir" || a.EndpointFP != "fp" || a.PlannedMode != "resume" {
				t.Fatalf("attempt = %+v", a)
			}
		})
	}
}

// The attempt row and the intent are written together: a rejected intent leaves no row.
func TestBeginLaunchRejectedIntentWritesNoAttempt(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "", false)
	job := hostGateClaim(t, st, hostGateJob(t, st, "j", "a", nil).ID, 3)
	forged := *job
	forged.ClaimedBy = "forged"
	if err := st.BeginLaunch(ctx, &forged, attemptInput(&forged, true)); err == nil {
		t.Fatal("forged claim began a launch")
	}
	if _, err := st.LaunchAttempt(ctx, job.ID, ClaimNonce("forged")); err != ErrNotFound {
		t.Fatalf("attempt row of a rejected intent: %v", err)
	}
}

// RecordJobSession updates the attempt row in the same call, even when the job's session is
// left alone (a reviewer's ID goes to launch_attempts only).
func TestRecordJobSessionUpdatesAttempt(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "", false)
	job := hostGateClaim(t, st, hostGateJob(t, st, "j", "a", nil).ID, 3)
	if err := st.BeginLaunch(ctx, job, attemptInput(job, false)); err != nil {
		t.Fatal(err)
	}
	nonce := ClaimNonce(job.ClaimedBy)
	if err := st.RecordJobSession(ctx, job, JobSessionOutcome{Attempt: &LaunchAttemptResult{
		Nonce: nonce, ObservedMode: "fallback", SessionID: "rev-id", RejectedLog: true, Outcome: AttemptOutcomeExited}}); err != nil {
		t.Fatal(err)
	}
	a, err := st.LaunchAttempt(ctx, job.ID, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if a.ObservedMode != "fallback" || a.SessionID != "rev-id" || !a.RejectedLog || a.Outcome != AttemptOutcomeExited {
		t.Fatalf("attempt = %+v", a)
	}
	if job.SessionID != "" {
		t.Fatalf("job session = %q, want untouched", job.SessionID)
	}
}

// T-B1-8 (store part): resolving a stopped claim records operator_stopped on that attempt.
func TestResolveStoppedClaimRecordsOperatorStopped(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "", false)
	job := hostGateClaim(t, st, hostGateJob(t, st, "j", "a", nil).ID, 3)
	if err := st.BeginLaunch(ctx, job, attemptInput(job, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveStoppedClaim(ctx, job.ID, job.ClaimedBy); err != nil {
		t.Fatal(err)
	}
	got, err := st.OperatorStoppedNonces(ctx, job.ID)
	if err != nil || len(got) != 1 || got[0] != ClaimNonce(job.ClaimedBy) {
		t.Fatalf("operator stopped = %v err=%v", got, err)
	}
	if n := st.LastLaunchNonce(ctx, job.ID); n != ClaimNonce(job.ClaimedBy) {
		t.Fatalf("last nonce = %q", n)
	}
}

// T-B1-6 (explain): a fenced intent whose revoke failed is explained as launch_unconfirmed
// with the nonce, the reason and the operator's next step.
func TestExplainLaunchUnconfirmed(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "", false)
	job := hostGateClaim(t, st, hostGateJob(t, st, "j", "a", nil).ID, 3)
	if err := st.BeginLaunch(ctx, job, attemptInput(job, true)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordLaunchRevokeError(ctx, job.ID, ClaimNonce(job.ClaimedBy), "ssh: connection refused"); err != nil {
		t.Fatal(err)
	}
	d, err := st.Explain(ctx, job.ID, "", ExplainOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var found *ExplainEvidence
	for _, u := range d.Unknowns {
		if u.Code == "launch_unconfirmed" {
			found = &u.Evidence[0]
		}
	}
	if found == nil || found.Nonce != ClaimNonce(job.ClaimedBy) || found.Error != "ssh: connection refused" ||
		!strings.Contains(found.Next, "job resolve-stopped") {
		t.Fatalf("unknowns = %+v", d.Unknowns)
	}
}

// T-B2-11: two attempts recorded in the same instant resolve by insertion order, and reading
// the job never touches launch_attempts.
func TestLatestLaunchAttemptTieBreaksByInsertion(t *testing.T) {
	ctx := context.Background()
	st := hostGateTestStore(t, filepath.Join(t.TempDir(), "fleet.db"), "", false)
	job := hostGateClaim(t, st, hostGateJob(t, st, "j", "a", nil).ID, 3)
	now := time.Now().UTC()
	for _, n := range []string{"zzzz", "aaaa"} { // the later insert has the smaller nonce
		in := LaunchAttemptInput{Nonce: n, PlannedMode: "fresh", BindingJSON: `{"ssh":"` + n + `"}`}
		if err := st.withImmediateTx(ctx, func(conn *sql.Conn) error { return insertLaunchAttempt(ctx, conn, job.ID, in, now) }); err != nil {
			t.Fatal(err)
		}
	}
	a, err := st.LatestLaunchAttempt(ctx, job.ID)
	if err != nil || a.Nonce != "aaaa" || a.BindingJSON != `{"ssh":"aaaa"}` {
		t.Fatalf("latest = %+v %v", a, err)
	}
	if strings.Contains(jobColumns, "launch_attempts") {
		t.Fatal("job reads join launch_attempts")
	}
}
