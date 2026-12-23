package api

import (
	"net/http"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// The project label of #107 and the declared project of #110 are one value.
func TestProjectAcceptanceWithLimitsAndBudgets(t *testing.T) {
	for _, tc := range []struct {
		budget string
		free   int // status for a name that nothing declares
	}{
		{config.ProjectBudgetOff, http.StatusCreated},
		{config.ProjectBudgetShadow, http.StatusBadRequest},
	} {
		cfg := &config.Config{
			Quota:    config.QuotaConfig{ProjectBudget: config.ProjectBudgetConfig{Mode: tc.budget}},
			Projects: map[string]config.ProjectConfig{"declared": {}},
			Scheduling: config.SchedulingConfig{ProjectLimits: config.ProjectLimitsConfig{
				Mode: config.SchedulingEnforce, MaxClaimed: map[string]int{"limited": 1}}},
		}
		_, _, ts := newTestServer(t, Options{Config: cfg})
		post := func(body map[string]any, want int) {
			t.Helper()
			resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", "", body)
			defer resp.Body.Close()
			if resp.StatusCode != want {
				t.Fatalf("budget %s %v: status %d, want %d", tc.budget, body, resp.StatusCode, want)
			}
		}
		post(map[string]any{"request_id": "d", "title": "d", "project": "declared"}, http.StatusCreated)
		post(map[string]any{"request_id": "l", "title": "l", "project": "limited"}, http.StatusCreated)
		post(map[string]any{"request_id": "f", "title": "f", "project": "free"}, tc.free)

		// An explicit project that differs from the parent's survives a resend that omits it.
		child := map[string]any{"request_id": "c", "title": "c", "parent_id": 1, "project": "limited"}
		post(child, http.StatusCreated)
		delete(child, "project")
		post(child, http.StatusOK)
		child["project"] = "declared"
		post(child, http.StatusConflict)
	}
}
