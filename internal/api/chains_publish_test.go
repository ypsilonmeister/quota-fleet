package api

import (
	"context"
	"net/http"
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
	cfg.Chains.Publish.Enabled = false
	resp = doJSON(t, http.MethodPost, endpoint, "publish-token", m)
	defer resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("revoked repeat: HTTP %d", resp.StatusCode)
	}
}
