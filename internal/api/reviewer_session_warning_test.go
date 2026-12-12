package api

import (
	"context"
	"net/http"
	"testing"
)

// T-B5-2: a session_id on a reviewer step is accepted and reported; a job that is no chain
// step is not warned about. (POST /jobs cannot create chain steps — their request IDs are
// reserved — so the chain job is built with the store the way the chain driver does.)
func TestReviewerSessionWarnings(t *testing.T) {
	ctx := context.Background()
	cfg := agentChangeConfig()
	st, ts, _ := newAgentChangeTestServer(t, Options{Config: cfg, Pools: cfg.Pools})

	_, _, advance := createAgentChangeReview(t, st, false)
	review, err := st.GetJob(ctx, advance.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewerSessionWarnings(ctx, st, review); got != nil {
		t.Fatalf("reviewer without a session warned: %v", got)
	}
	review.SessionID = "11111111-2222-3333-4444-555555555555"
	if got := reviewerSessionWarnings(ctx, st, review); len(got) != 1 || got[0] != "session_id ignored for reviewer step" {
		t.Fatalf("warnings = %v", got)
	}

	// An ordinary job with a session ID is resumed as asked: no warning, 201.
	res := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", CreateJobRequest{
		RequestID: "plain", Title: "plain", Agent: "claude", Model: "claude-opus", Host: "worker", Pool: "claude",
		SessionID: "11111111-2222-3333-4444-555555555555",
	})
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d", res.StatusCode)
	}
	out := decodeResp[CreateJobResponse](t, res)
	if len(out.Warnings) != 0 {
		t.Fatalf("plain job warned: %v", out.Warnings)
	}
}
