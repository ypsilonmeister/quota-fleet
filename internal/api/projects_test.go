package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestProjectRegistration(t *testing.T) {
	cfg := &config.Config{
		Quota: config.QuotaConfig{ProjectBudget: config.ProjectBudgetConfig{Mode: config.ProjectBudgetOff}},
		Pools: map[string]config.PoolConfig{"codex": {UsagePlugin: "/p.py"}},
		Projects: map[string]config.ProjectConfig{
			"fleet": {Budgets: map[string]config.ProjectPoolBudget{"codex": {WeeklyPercent: 30}}},
		},
	}
	_, _, ts := newTestServer(t, Options{Config: cfg})
	post := func(body map[string]any, want int) *JobDTO {
		t.Helper()
		resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", body)
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%v: status %d, want %d", body, resp.StatusCode, want)
		}
		var out CreateJobResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.Job
	}
	post(map[string]any{"request_id": "x", "title": "x", "project": "typo"}, http.StatusBadRequest)
	post(map[string]any{"request_id": "x", "title": "x", "project": "Bad Name"}, http.StatusBadRequest)
	parent := post(map[string]any{"request_id": "p", "title": "p", "project": "fleet"}, http.StatusCreated)
	child := post(map[string]any{"request_id": "c", "title": "c", "parent_id": parent.ID}, http.StatusCreated)
	if child.Project != "fleet" {
		t.Fatalf("inherited project = %q", child.Project)
	}
	post(map[string]any{"request_id": "c", "title": "c", "parent_id": parent.ID}, http.StatusOK)

	// Removed from fleet.yaml: resends and inherited children keep working.
	delete(cfg.Projects, "fleet")
	post(map[string]any{"request_id": "p", "title": "p", "project": "fleet"}, http.StatusOK)
	if got := post(map[string]any{"request_id": "c2", "title": "c2", "parent_id": parent.ID}, http.StatusCreated); got.Project != "fleet" {
		t.Fatalf("child after removal = %q", got.Project)
	}
	post(map[string]any{"request_id": "n", "title": "n", "project": "fleet"}, http.StatusBadRequest)

	resp := doJSON(t, http.MethodGet, ts.URL+"/projects", "", nil)
	defer resp.Body.Close()
	var out ProjectsResponse
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil || out.Mode != "off" {
		t.Fatalf("projects: %d %+v", resp.StatusCode, out)
	}
}

func TestProjectBudgetAdmissionAndPlan(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{config.ProjectBudgetEnforce, config.ProjectBudgetShadow} {
		t.Run(mode, func(t *testing.T) {
			cfg := &config.Config{
				Quota: config.QuotaConfig{GateMode: config.GateModeEnforce, ProjectBudget: config.ProjectBudgetConfig{Mode: mode}},
				Pools: map[string]config.PoolConfig{"codex": {UsagePlugin: "/p.py"}, "claude": {UsagePlugin: "/p.py"}},
				Projects: map[string]config.ProjectConfig{
					"fleet": {Budgets: map[string]config.ProjectPoolBudget{"codex": {WeeklyPercent: 30}}},
				},
			}
			srv, st, ts := newTestServer(t, Options{Config: cfg, GateMode: config.GateModeEnforce, Pools: cfg.Pools})
			post := func(path string, body any, want int, out any) {
				t.Helper()
				resp := doJSON(t, http.MethodPost, ts.URL+path, "", body)
				defer resp.Body.Close()
				raw, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != want {
					t.Fatalf("%s %v: status %d, want %d: %s", path, body, resp.StatusCode, want, raw)
				}
				if out != nil {
					if err := json.Unmarshal(raw, out); err != nil {
						t.Fatal(err)
					}
				}
			}
			var parent CreateJobResponse
			post("/jobs", map[string]any{"request_id": "p", "title": "p", "pool": "codex", "project": "fleet"}, http.StatusCreated, &parent)
			job, _, err := st.ClaimByID(ctx, parent.Job.ID, 10)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			reset := now.Add(48 * time.Hour).Format(time.RFC3339)
			measure := func(at time.Time, rem float64) *store.UsageMeasurement {
				fp := "fp"
				return &store.UsageMeasurement{Status: "ok", Pool: "codex", MeasuredAt: at, WeeklyRemainingPct: &rem, AccountFP: &fp, ResetAt: &reset}
			}
			if err := st.RecordUsageStart(ctx, job, measure(now.Add(-time.Minute), 100)); err != nil {
				t.Fatal(err)
			}
			if err := st.RecordUsageEnd(ctx, job, measure(now, 50)); err != nil {
				t.Fatal(err)
			}

			enforce := mode == config.ProjectBudgetEnforce
			var plan struct {
				Candidates []store.PlanCandidateResult `json:"candidates"`
			}
			post("/plan/dry-run", map[string]any{"candidates": []map[string]any{
				{"pool": "codex", "parent_id": parent.Job.ID},
				{"pool": "codex", "project": "typo"},
			}}, http.StatusOK, &plan)
			wantOutcome, wantStatus := "create", http.StatusCreated
			if enforce {
				wantOutcome, wantStatus = "hold", http.StatusAccepted
			}
			if plan.Candidates[0].Outcome != wantOutcome || plan.Candidates[1].Outcome != "reject" {
				t.Fatalf("plan = %+v", plan.Candidates)
			}
			post("/jobs", map[string]any{"request_id": "c", "title": "c", "pool": "codex", "parent_id": parent.Job.ID}, wantStatus, nil)
			// The same request resent is answered from the saved row.
			status := http.StatusOK
			if enforce {
				status = http.StatusAccepted
			}
			post("/jobs", map[string]any{"request_id": "c", "title": "c", "pool": "codex", "parent_id": parent.Job.ID}, status, nil)
			post("/jobs", map[string]any{"request_id": "c", "title": "c", "pool": "codex", "project": "other"}, http.StatusConflict, nil)

			decisions, err := st.ListGateDecisions(ctx, 50)
			if err != nil {
				t.Fatal(err)
			}
			noted := false
			for _, d := range decisions {
				noted = noted || strings.Contains(d.Reason, "project_budget_shadow: would_hold")
			}
			if noted == enforce {
				t.Fatalf("shadow note = %v in mode %s", noted, mode)
			}

			// Moving to another pool is judged with that pool's budget.
			for pool, pass := range map[string]bool{"codex": !enforce, "claude": true} {
				eval, _ := srv.adm.EvaluateAgentChange(ctx, pool, nil, false, 0, "fleet")
				if quota.ShouldHoldOnEnforce(eval) == pass {
					t.Errorf("agent change to %s: %+v", pool, eval)
				}
			}

			var projects ProjectsResponse
			resp := doJSON(t, http.MethodGet, ts.URL+"/projects", "", nil)
			defer resp.Body.Close()
			if err := json.NewDecoder(resp.Body).Decode(&projects); err != nil {
				t.Fatal(err)
			}
			if len(projects.Projects) != 1 || !projects.Projects[0].Reached || projects.Projects[0].Used != 50 {
				t.Fatalf("projects = %+v", projects)
			}

			chainBody := map[string]any{"request_id": "ch", "title": "ch", "project": "typo",
				"workspace": map[string]any{"workdir": "/w"}, "steps": map[string]any{}}
			for name, instr := range map[string]string{"implement": "x", "review": "{{verdict.path}} {{verdict.nonce}}", "fix": "{{verdict.reviewed_commit}}", "publish": "{{verdict.reviewed_commit}}"} {
				chainBody["steps"].(map[string]any)[name] = map[string]any{"title": name, "agent": "codex", "instructions": instr}
			}
			resp = doJSON(t, http.MethodPost, ts.URL+"/chains", "", chainBody)
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "unknown project") {
				t.Fatalf("chain: %d %s", resp.StatusCode, raw)
			}
		})
	}
}
