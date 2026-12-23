package api

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func admissionServer(t *testing.T, gate, sel string, history bool, snap func() *quota.Snapshot, now time.Time) (*store.Store, string) {
	t.Helper()
	pools := map[string]config.PoolConfig{
		"claude": {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
		"codex":  {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
	}
	_, st, ts := newTestServer(t, Options{
		InstanceID:      "admission-request",
		GateMode:        gate,
		SelectorMode:    sel,
		QuotaStaleAfter: 45 * time.Minute,
		Pools:           pools,
		Config: &config.Config{Pools: pools, Hosts: map[string]config.HostConfig{"worker": {}},
			Agents: map[string]config.AgentConfig{"codex": {Models: []config.ModelConfig{{ID: "gpt-x"}}}}, Quota: config.QuotaConfig{GateMode: gate, History: config.HistoryConfig{Enabled: &history}}},
		Now:            func() time.Time { return now },
		SnapshotLoader: func() (*quota.Snapshot, error) { return snap(), nil },
	})
	return st, ts.URL
}

func TestAdmissionRequestRecordedInEveryMode(t *testing.T) {
	now := time.Now().UTC()
	for _, gate := range []string{config.GateModeOff, config.GateModeDryRun, config.GateModeEnforce} {
		for _, sel := range []string{config.SelectorModeOff, config.SelectorModeRecord, config.SelectorModeApply} {
			for _, explicit := range []bool{true, false} {
				var verdicts []string
				for _, history := range []bool{true, false} {
					st, url := admissionServer(t, gate, sel, history, func() *quota.Snapshot { return healthySnap(now) }, now)
					req := CreateJobRequest{RequestID: "r", Title: "t", Role: " implement ", Weight: "heavy",
						AltPools: []string{"claude"}, Effort: "high", SessionID: "session-secret"}
					want := &store.AdmissionRequest{Role: "implement", Weight: "heavy", AltPools: []string{"claude"}, Effort: "high", HasSession: true}
					if explicit {
						req.Agent, req.Model, req.Pool = "codex", "gpt-x", "codex"
						want.Agent, want.Model, want.Pool = "codex", "gpt-x", "codex"
					} else {
						req.Effort, want.Effort = "", ""
					}
					code, dto, body := postJob(t, url, req)
					if code != http.StatusCreated {
						t.Fatalf("%s/%s/%t: %d %s", gate, sel, explicit, code, body)
					}
					job, err := st.GetJob(context.Background(), dto.ID)
					if err != nil || !reflect.DeepEqual(job.AdmissionRequest, want) {
						t.Fatalf("%s/%s/%t: admission_request = %+v (%v), want %+v", gate, sel, explicit, job.AdmissionRequest, err, want)
					}
					verdicts = append(verdicts, job.Agent+"/"+job.Model+"/"+job.Pool+"/"+job.SelectionMode)
				}
				if verdicts[0] != verdicts[1] {
					t.Errorf("%s/%s/%t: history changed the registration: %v", gate, sel, explicit, verdicts)
				}
			}
		}
	}
}

func TestAdmissionRequestSurvivesHoldAndIsNotExposed(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	st, url := admissionServer(t, config.GateModeEnforce, config.SelectorModeOff, true,
		func() *quota.Snapshot { return healthySnap(now, "claude") }, now)
	hold := func(id string) *store.HeldJob {
		t.Helper()
		resp := doJSON(t, http.MethodPost, url+"/jobs", "", CreateJobRequest{
			RequestID: id, Title: id, Agent: "claude", Role: "free text", Weight: "huge"})
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("status %d", resp.StatusCode)
		}
		out := decodeResp[HoldJobResponse](t, resp)
		if out.Held.Payload.AdmissionRequest != nil {
			t.Errorf("admission_request exposed: %+v", out.Held.Payload.AdmissionRequest)
		}
		held, err := st.GetHeldJob(ctx, out.HeldID)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	// Selector off accepts any role and weight; they are not stored.
	want := &store.AdmissionRequest{Agent: "claude", InvalidHint: true}
	check := func(label string, got *store.AdmissionRequest) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: admission_request = %+v, want %+v", label, got, want)
		}
	}

	held := hold("released")
	check("held", held.Payload.AdmissionRequest)
	out, err := st.ReleaseHeld(ctx, store.ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version, SelectedPool: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	job, err := st.GetJobByRequestID(ctx, "released")
	if err != nil {
		t.Fatalf("%+v: %v", out, err)
	}
	check("released", job.AdmissionRequest)

	held = hold("cancelled")
	cancelled, err := st.CancelHeldJob(ctx, held.ID, "no")
	if err != nil {
		t.Fatal(err)
	}
	check("cancelled", cancelled.Payload.AdmissionRequest)

	held = hold("reassigned")
	resp := doJSON(t, http.MethodPatch, url+"/gate/held/"+held.ID+"/agent", "", map[string]any{"agent": "codex", "model": "gpt-x", "reason": "r"})
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("reassign status %d %s", resp.StatusCode, b)
	}
	held, err = st.GetHeldJob(ctx, held.ID)
	if err != nil || held.Payload.Agent != "codex" {
		t.Fatalf("reassigned: %+v %v", held, err)
	}
	check("reassigned", held.Payload.AdmissionRequest)

	// The API decodes its own request type: the field cannot be injected.
	resp = doJSON(t, http.MethodPost, url+"/jobs", "", map[string]any{"request_id": "injected", "title": "t",
		"agent": "codex", "admission_request": map[string]any{"role": "judge"}})
	if resp.StatusCode == http.StatusCreated {
		job, err = st.GetJobByRequestID(ctx, "injected")
		if err != nil || job.AdmissionRequest.Role != "" {
			t.Errorf("injected: %+v %v", job, err)
		}
	}
}

func TestAdmissionRequestOnChainSteps(t *testing.T) {
	st, base := newChainAPI(t)
	resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainBody("c1", nil))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status %d", resp.StatusCode)
	}
	created := decodeResp[ChainDetailResponse](t, resp)
	job, err := st.GetJob(context.Background(), *created.Steps[0].JobID)
	if err != nil || job.AdmissionRequest == nil || job.AdmissionRequest.Agent != "codex" || job.AdmissionRequest.Model != "" {
		t.Fatalf("chain step: %+v %v", job, err)
	}
}
