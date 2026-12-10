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
