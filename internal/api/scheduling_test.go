package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type wakeRecorder struct {
	GateReleaser
	wakes int
}

func (w *wakeRecorder) NotifyLauncher() { w.wakes++ }

func TestSchedulingAPI(t *testing.T) {
	wake := &wakeRecorder{}
	cfg := &config.Config{Scheduling: config.SchedulingConfig{
		ProjectLimits: config.ProjectLimitsConfig{Mode: "enforce", MaxClaimed: map[string]int{"a": 1}},
	}}
	_, st, ts := newTestServer(t, Options{
		InstanceID: "sched", Config: cfg, GateReleaser: wake, MaxClaimed: 10,
		Tokens: []config.APITokenConfig{
			{Name: "reg", Token: "tok-reg", Scopes: []string{config.ScopeRegister, config.ScopeRead, config.ScopeWorker}},
			{Name: "ops", Token: "tok-ops", Scopes: []string{config.ScopeRegister, config.ScopeRead, config.ScopeOperate}},
		},
		Chains: ChainOptions{MaxRoundsCap: 10},
	})
	post := func(path, token string, body any, want int) *http.Response {
		t.Helper()
		resp := doJSON(t, http.MethodPost, ts.URL+path, token, body)
		if resp.StatusCode != want {
			t.Fatalf("%s %v status=%d want %d", path, body, resp.StatusCode, want)
		}
		return resp
	}
	job := func(id, project, priority string) map[string]any {
		return map[string]any{"request_id": id, "title": id, "project": project, "priority": priority}
	}
	post("/jobs", "tok-reg", job("u", "a", "urgent"), http.StatusForbidden)
	post("/jobs", "tok-reg", job("bad", "A", ""), http.StatusBadRequest)
	post("/jobs", "tok-reg", job("bad", "a", "high"), http.StatusBadRequest)
	first := decodeResp[CreateJobResponse](t, post("/jobs", "tok-reg", job("one", "a", "background"), http.StatusCreated))
	if first.Job.Project != "a" || first.Job.Priority != "background" || len(first.Warnings) != 0 {
		t.Fatalf("job=%+v warnings=%v", first.Job, first.Warnings)
	}
	warned := decodeResp[CreateJobResponse](t, post("/jobs", "tok-ops", job("typo", "aa", "urgent"), http.StatusCreated))
	if len(warned.Warnings) != 1 || warned.Warnings[0] != "project_not_configured" {
		t.Fatalf("warnings=%v", warned.Warnings)
	}
	// The scope is checked before the request_id lookup.
	post("/jobs", "tok-reg", job("typo", "aa", "urgent"), http.StatusForbidden)

	second := decodeResp[CreateJobResponse](t, post("/jobs", "tok-reg", job("two", "a", ""), http.StatusCreated))
	claim := decodeResp[ClaimResponse](t, post("/jobs/"+itoa(first.Job.ID)+"/claim", "tok-reg", map[string]any{}, http.StatusOK))
	blocked := decodeResp[ClaimResponse](t, post("/jobs/"+itoa(second.Job.ID)+"/claim", "tok-reg", map[string]any{}, http.StatusOK))
	if !claim.Claimed || blocked.Claimed || blocked.Reason != "project_capacity" {
		t.Fatalf("claim=%+v blocked=%+v", claim, blocked)
	}
	status := decodeResp[StatusResponse](t, doJSON(t, http.MethodGet, ts.URL+"/status", "tok-reg", nil))
	if status.Scheduling == nil || status.Scheduling.ProjectLimitsMode != "enforce" {
		t.Fatalf("status=%+v", status.Scheduling)
	}
	post("/jobs/"+itoa(first.Job.ID)+"/complete", "tok-reg", map[string]any{"claim_token": claim.Token}, http.StatusOK)
	if wake.wakes != 1 {
		t.Fatalf("wakes=%d", wake.wakes)
	}
	page := decodeResp[store.ScheduleDecisionsPage](t, doJSON(t, http.MethodGet, ts.URL+"/schedule/decisions", "tok-reg", nil))
	summary := decodeResp[ScheduleSummaryResponse](t, doJSON(t, http.MethodGet, ts.URL+"/schedule/decisions/summary", "tok-reg", nil))
	if len(page.Decisions) == 0 || len(summary.Periods) != 1 {
		t.Fatalf("page=%+v summary=%+v", page, summary)
	}

	// Chains: urgent needs operate; an omitted field on a resend is a different definition.
	chain := func(id string, fields map[string]any) map[string]any {
		m := chainBody(id, nil)
		for k, v := range fields {
			m[k] = v
		}
		return m
	}
	labels := map[string]any{"project": "a", "priority": "background"}
	post("/chains", "tok-reg", chain("c-u", map[string]any{"priority": "urgent"}), http.StatusForbidden)
	created := decodeResp[ChainDetailResponse](t, post("/chains", "tok-reg", chain("c", labels), http.StatusCreated))
	if created.Run.Project != "a" || created.Run.Priority != "background" {
		t.Fatalf("run=%+v", created.Run)
	}
	stepJob, err := st.GetJob(context.Background(), *created.Steps[0].JobID)
	if err != nil || stepJob.Project != "a" || stepJob.Priority != "background" {
		t.Fatalf("step job=%+v err=%v", stepJob, err)
	}
	post("/chains", "tok-reg", chain("c", labels), http.StatusOK)
	for _, other := range []map[string]any{nil, {"project": "a"}, {"project": "b", "priority": "background"}} {
		post("/chains", "tok-reg", chain("c", other), http.StatusConflict)
	}
}

// Under an enforced Quota Gate the API answers a resend from the existing job itself.
func TestSchedulingResendUnderGateEnforce(t *testing.T) {
	_, st, ts := newTestServer(t, Options{
		InstanceID: "sched-gate", GateMode: config.GateModeEnforce,
		Tokens: []config.APITokenConfig{
			{Name: "ops", Token: "tok-ops", Scopes: []string{config.ScopeRegister, config.ScopeRead, config.ScopeOperate}},
		},
	})
	body := func(id, project, priority string) map[string]any {
		return map[string]any{"request_id": id, "title": id, "project": project, "priority": priority}
	}
	ctx := context.Background()
	if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "one", Title: "one", Project: "a", Priority: "background"}); err != nil {
		t.Fatal(err)
	}
	held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: "rel",
		Payload: store.CreateJobParams{Title: "rel", Project: "a", Priority: "background"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReleaseHeld(ctx, store.ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "rel"} {
		for _, c := range []struct {
			project, priority string
			want              int
		}{
			{"a", "background", http.StatusOK},
			{"", "", http.StatusOK},
			{"b", "", http.StatusConflict},
			{"", "normal", http.StatusConflict},
			{"", "urgent", http.StatusConflict},
		} {
			resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "tok-ops", body(id, c.project, c.priority))
			if resp.StatusCode != c.want {
				t.Errorf("%s project=%q priority=%q status=%d want %d", id, c.project, c.priority, resp.StatusCode, c.want)
			}
		}
	}
}
