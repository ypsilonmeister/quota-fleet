package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestGatePaceSummary(t *testing.T) {
	_, st, ts := newTestServer(t, Options{InstanceID: "test-gate-pace"})
	ranking := quota.PaceRanking{Mode: "equal", Candidates: []quota.PaceCandidate{{Pool: "a"}}}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := st.RecordGateDecision(context.Background(), store.GateDecision{
		HeldID: "test-held", Decision: "would_hold", Mode: "enforce", DecidedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	job, _, err := st.CreateJob(context.Background(), store.CreateJobParams{RequestID: "test-pace", Title: "Pace"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordGateDecision(context.Background(), store.GateDecision{
		JobID: job.ID, Decision: "would_pass", Mode: "enforce", DecidedAt: at,
		SelectedPool: "a", Reason: ranking.Describe("a", "a"),
	}); err != nil {
		t.Fatal(err)
	}

	ranking.Candidates = append(ranking.Candidates, quota.PaceCandidate{Pool: "b"})
	for _, mode := range []string{"enforce", "dry-run"} {
		if _, err := st.RecordGateDecision(context.Background(), store.GateDecision{
			JobID: job.ID, Decision: "would_pass", Mode: mode, DecidedAt: at,
			SelectedPool: "a", Reason: ranking.Describe("a", "b"),
		}); err != nil {
			t.Fatal(err)
		}
	}

	path := ts.URL + "/gate/decisions/pace"
	res := doJSON(t, http.MethodGet, path+"?from=2026-12-01T09:00:00%2B09:00&to=2026-12-01T01:00:00Z", "", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("summary status = %d, want 200", res.StatusCode)
	}
	report := decodeResp[store.GatePaceSummary](t, res)
	reg := report.Entries["registration"]
	if !report.From.Equal(at) || reg == nil || reg.Decisions != 4 || reg.ShadowSamples != 3 ||
		reg.MultipleHealthy != 2 || reg.MultipleHealthyPercent == nil ||
		*reg.MultipleHealthyPercent != 100.0*2/3 || reg.ComparedToActual != 2 || reg.DifferentFromActual != 1 {
		t.Fatalf("summary = %+v, registration = %+v", report, reg)
	}
	if reg.MultiComparedToActual != 1 || reg.MultiDifferentFromActual != 1 {
		t.Fatalf("expected one comparison and one difference among multiple healthy candidates, got %+v", reg)
	}
	for _, query := range []string{"", "?from=bad&to=2026-12-01T00:00:00Z", "?from=2026-12-01T00:00:00Z&to=2026-12-01T00:00:00Z"} {
		res := doJSON(t, http.MethodGet, path+query, "", nil)
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("query %q: status = %d, want 400", query, res.StatusCode)
		}
	}
}
