package api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestPublishRegistration(t *testing.T) {
	tokens := []config.APITokenConfig{
		{Name: "publisher", Token: "publish-token", Scopes: []string{config.ScopeRegister, config.ScopePublish}},
		{Name: "register", Token: "register-token", Scopes: []string{config.ScopeRegister}},
		{Name: "mcp-register", Token: "mcp-token", Scopes: []string{config.ScopeRegister, config.ScopePublish}},
	}
	cfg := &config.Config{
		API: config.APIConfig{Tokens: tokens},
		Chains: config.ChainsConfig{Publish: config.ChainPublishConfig{Enabled: true, Repositories: map[string]config.ChainPublishRepository{
			"owner/repo": {NodeID: "repo-node", Tokens: []string{"publisher", "register", "legacy", "mcp-register"}},
		}}},
	}
	_, st, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens, Token: "legacy-token"})
	endpoint := ts.URL + "/chains"
	body := func() map[string]any {
		m := chainBody("publish", nil)
		m["definition_version"] = 2
		m["publish_repo"] = "Owner/Repo"
		steps := m["steps"].(map[string]any)
		steps["implement"].(map[string]any)["instructions"] = "{{publish_target.path}} {{publish_target.nonce}}"
		steps["review"].(map[string]any)["instructions"] = "{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"
		steps["publish"] = map[string]any{"action": "gh_pr_ready"}
		return m
	}
	for _, tc := range []struct {
		name, token string
		modify      func(map[string]any)
		status      int
	}{
		{"anonymous", "", nil, 401},
		{"legacy", "legacy-token", nil, 403},
		{"register", "register-token", nil, 403},
		{"mcp", "mcp-token", nil, 403},
		{"unlisted repo", "publish-token", func(m map[string]any) { m["publish_repo"] = "owner/other" }, 403},
		{"version", "publish-token", func(m map[string]any) { m["definition_version"] = 3 }, 400},
		{"unknown key", "publish-token", func(m map[string]any) { m["command"] = "x" }, 400},
		{"job fields", "publish-token", func(m map[string]any) { m["steps"].(map[string]any)["publish"].(map[string]any)["instructions"] = "" }, 400},
		{"repo URL", "publish-token", func(m map[string]any) { m["publish_repo"] = "https://github.com/owner/repo" }, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := body()
			if tc.modify != nil {
				tc.modify(m)
			}
			resp := doJSON(t, http.MethodPost, endpoint, tc.token, m)
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("HTTP %d, want %d", resp.StatusCode, tc.status)
			}
			p, err := st.ListChainRunsPage(context.Background(), store.ListChainRunsFilter{})
			if err != nil || len(p.Runs) != 0 {
				t.Fatalf("denied request persisted a run: %+v %v", p, err)
			}
		})
	}
	t.Run("version constraint precedes publish authorization", func(t *testing.T) {
		resp := doJSON(t, http.MethodPost, endpoint+"?require_definition_version=1", "register-token", body())
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid constraint with register-only token: HTTP %d", resp.StatusCode)
		}
	})
	resp := doJSON(t, http.MethodPost, endpoint, "publish-token", body())
	if resp.StatusCode != 201 {
		t.Fatalf("allowed request: HTTP %d", resp.StatusCode)
	}
	first := decodeResp[ChainDetailResponse](t, resp)
	m := body()
	m["publish_repo"] = "owner/repo"
	resp = doJSON(t, http.MethodPost, endpoint, "publish-token", m)
	if resp.StatusCode != 200 {
		t.Fatalf("repeat: HTTP %d", resp.StatusCode)
	}
	if repeat := decodeResp[ChainDetailResponse](t, resp); repeat.Run.ID != first.Run.ID {
		t.Fatalf("duplicate run %+v", repeat.Run)
	}
	t.Run("design revision lineage", func(t *testing.T) {
		ctx := context.Background()
		d := body()
		d["start"] = "design"
		d["request_id"] = "design-revision"
		steps := d["steps"].(map[string]any)
		steps["design"] = map[string]any{"title": "Design", "agent": "codex", "model": "gpt-6.2-sol", "instructions": "Design"}
		steps["design_review"] = map[string]any{"title": "Review design", "agent": "codex", "model": "gpt-6.2-astra", "instructions": "{{verdict.path}} {{verdict.nonce}}"}
		steps["design_fix"] = map[string]any{"title": "Revise design", "agent": "codex", "model": "gpt-6.2-astra", "instructions": "Revise the design"}
		rejected := doJSON(t, http.MethodPost, endpoint, "publish-token", d)
		raw, err := io.ReadAll(rejected.Body)
		rejected.Body.Close()
		if err != nil || rejected.StatusCode != 400 || !strings.Contains(string(raw), "design_fix → design_review: same review lineage") {
			t.Fatalf("invalid design revision: HTTP %d, body %s, err %v", rejected.StatusCode, raw, err)
		}
		runs, runErr := st.ListChainRunsPage(ctx, store.ListChainRunsFilter{})
		counts, jobErr := st.CountByStatus(ctx)
		var jobs int64
		for _, count := range counts {
			jobs += count
		}
		holds, holdErr := st.ListHeldJobs(ctx, "", 10)
		if runErr != nil || jobErr != nil || holdErr != nil || len(runs.Runs) != 1 || jobs != 1 || len(holds) != 0 {
			t.Fatalf("rejection changed runs, jobs, or holds: %v %v %v", runErr, jobErr, holdErr)
		}
		steps["design_fix"].(map[string]any)["model"] = "gpt-6.2-sol"
		accepted := doJSON(t, http.MethodPost, endpoint, "publish-token", d)
		if accepted.StatusCode != 201 {
			raw, _ := io.ReadAll(accepted.Body)
			accepted.Body.Close()
			t.Fatalf("valid design revision: HTTP %d, body %s", accepted.StatusCode, raw)
		}
		created := decodeResp[ChainDetailResponse](t, accepted)
		if created.Run.MaxSteps != 4*created.Run.MaxRounds+1 || len(created.Steps) != 1 || created.Steps[0].Step != store.ChainStepDesign {
			t.Fatalf("unexpected initial chain: %+v", created)
		}
	})
	cfg.Chains.Publish.Enabled = false
	resp = doJSON(t, http.MethodPost, endpoint, "publish-token", m)
	defer resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("revoked repeat: HTTP %d", resp.StatusCode)
	}
}
