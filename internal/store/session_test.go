package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestRecordJobSessionRequiresClaim(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "fleet.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, _, err := st.CreateJob(ctx, CreateJobParams{
		RequestID: "r", Title: "r", Agent: "codex", SessionID: "old", SessionSource: SessionSourceInherited,
	}); err != nil {
		t.Fatal(err)
	}
	job, ok, err := st.Claim(ctx, 1)
	if err != nil || !ok || job.SessionSource != SessionSourceInherited {
		t.Fatalf("claim: %+v %v", job, err)
	}
	model := "m"
	outcome := JobSessionOutcome{SessionID: "new", SessionSource: SessionSourceCaptured, LaunchedModel: &model}
	stale := *job
	stale.ClaimedBy = "someone-else"
	if err := st.RecordJobSession(ctx, &stale, outcome); err == nil {
		t.Fatal("a stale claim wrote the session")
	}
	if got, _ := st.GetJob(ctx, job.ID); got.SessionID != "old" || got.LaunchedModel != "" {
		t.Fatalf("stale write: %+v", got)
	}
	if err := st.RecordJobSession(ctx, job, outcome); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetJob(ctx, job.ID); got.SessionID != "new" || got.SessionSource != SessionSourceCaptured || got.LaunchedModel != "m" {
		t.Fatalf("written: %+v", got)
	}
	if err := st.RecordJobSession(ctx, job, JobSessionOutcome{ClearSession: true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetJob(ctx, job.ID); got.SessionID != "" || got.SessionSource != "" || got.LaunchedModel != "m" {
		t.Fatalf("cleared: %+v", got)
	}
}

// T-B2-8 (store): the endpoint and account of a session are stored with it, cleared with it,
// copied by RequeueInterrupted and never invented for an ID given through the API.
func TestSessionEndpointAndAccountFollowTheSession(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "fleet.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "api", Title: "r", Agent: "codex", SessionID: "given"}); err != nil {
		t.Fatal(err)
	}
	job, ok, err := st.Claim(ctx, 1)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if job.SessionEndpoint != "" || job.SessionAccount != "" {
		t.Fatalf("API session carries fingerprints: %+v", job)
	}
	out := JobSessionOutcome{SessionID: "new", SessionSource: SessionSourceCaptured, SessionEndpoint: "ep", SessionAccount: "acct"}
	if err := st.RecordJobSession(ctx, job, out); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetJob(ctx, job.ID); got.SessionEndpoint != "ep" || got.SessionAccount != "acct" {
		t.Fatalf("stored: %+v", got)
	}
	// An outcome that keeps the session leaves the fingerprints alone.
	model := "m"
	if err := st.RecordJobSession(ctx, job, JobSessionOutcome{LaunchedModel: &model}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetJob(ctx, job.ID); got.SessionEndpoint != "ep" || got.SessionAccount != "acct" {
		t.Fatalf("changed by a model-only outcome: %+v", got)
	}
	if err := st.RecordJobSession(ctx, job, JobSessionOutcome{ClearSession: true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetJob(ctx, job.ID); got.SessionID != "" || got.SessionEndpoint != "" || got.SessionAccount != "" {
		t.Fatalf("cleared: %+v", got)
	}
	// RequeueInterrupted writes them through the same outcome.
	if err := st.BeginLaunch(ctx, job, LaunchAttemptInput{Nonce: ClaimNonce(job.ClaimedBy), Fenced: true, PlannedMode: "fresh", ExpectedAccount: "want"}); err != nil {
		t.Fatal(err)
	}
	if a, err := st.LaunchAttempt(ctx, job.ID, ClaimNonce(job.ClaimedBy)); err != nil || a.ExpectedAccount != "want" {
		t.Fatalf("expected account: %+v %v", a, err)
	}
	if err := st.AcknowledgeLaunch(ctx, job); err != nil {
		t.Fatal(err)
	}
	got, err := st.RequeueInterrupted(ctx, job, "acknowledged", JobSessionOutcome{SessionID: "cand", SessionSource: SessionSourceCaptured,
		SessionEndpoint: "ep2", SessionAccount: "acct2", Attempt: &LaunchAttemptResult{AccountFP: "acct2", SessionPolicy: SessionPolicyAccountMismatch}})
	if err != nil {
		t.Fatal(err)
	}
	if got.SessionEndpoint != "ep2" || got.SessionAccount != "acct2" {
		t.Fatalf("requeued: %+v", got)
	}
	a, _ := st.LaunchAttempt(ctx, job.ID, ClaimNonce(job.ClaimedBy))
	if a.AccountFP != "acct2" || a.SessionPolicy != SessionPolicyAccountMismatch || a.Outcome != AttemptOutcomeInterrupted {
		t.Fatalf("attempt: %+v", a)
	}
}
