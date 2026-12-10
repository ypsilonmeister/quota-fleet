package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// A session recorded by the fleet belongs to its agent and model (Issue #176).
func TestReassignQueuedDiscardsFleetSession(t *testing.T) {
	for _, tc := range []struct {
		name, source, agent, model string
		discard                    bool
	}{
		{"captured, new agent", store.SessionSourceCaptured, "agy", "gemini-4-neon-high", true},
		{"unpinned, new agent", store.SessionSourceCapturedUnpinned, "agy", "gemini-4-neon-high", true},
		{"inherited, same target", store.SessionSourceInherited, "claude", "claude-opus", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := agentChangeConfig()
			st, ts, _ := newAgentChangeTestServer(t, Options{Config: cfg, Pools: cfg.Pools})
			job, _, err := st.CreateJob(ctx, store.CreateJobParams{
				RequestID: tc.name, Title: tc.name, Agent: "claude", Model: "claude-opus", Host: "worker",
				SessionID: "11111111-2222-3333-4444-555555555555", SessionSource: tc.source,
			})
			if err != nil {
				t.Fatal(err)
			}
			resp := doJSON(t, http.MethodPatch, fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job.ID), "", map[string]string{
				"agent": tc.agent, "model": tc.model, "reason": "switch",
			})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
			}
			out := decodeResp[queuedAgentChangeResponse](t, resp)
			after, err := st.GetJob(ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if out.SessionDiscarded != tc.discard || (after.SessionID == "") != tc.discard || (after.SessionSource == "") != tc.discard {
				t.Fatalf("discarded=%v job=%q %q", out.SessionDiscarded, after.SessionID, after.SessionSource)
			}
		})
	}
}

// A model-only change of a hold must not carry the old model's session into the released job.
func TestReassignHeldDiscardsFleetSession(t *testing.T) {
	ctx := context.Background()
	cfg := agentChangeConfig()
	_, st, ts := newTestServer(t, Options{Config: cfg, Pools: cfg.Pools})
	params := store.CreateJobParams{RequestID: "hold", Title: "hold", Agent: "agy", Model: "gemini-4-neon-high", Host: "worker",
		SessionID: "11111111-2222-3333-4444-555555555555", SessionSource: store.SessionSourceInherited}
	held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: params.RequestID, Pool: "agy-gemini", Payload: params, Reason: "wait"})
	if err != nil {
		t.Fatal(err)
	}
	resp := doJSON(t, http.MethodPatch, ts.URL+"/gate/held/"+held.ID+"/agent", "", map[string]string{
		"agent": "claude", "model": "claude-opus", "reason": "switch",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
	}
	out := decodeResp[heldAgentChangeResponse](t, resp)
	after, err := st.GetHeldJob(ctx, held.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !out.SessionDiscarded || after.Payload.SessionID != "" || after.Payload.SessionSource != "" {
		t.Fatalf("hold keeps a session: %+v", after.Payload)
	}
}
