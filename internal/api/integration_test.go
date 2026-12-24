package api

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestPathOverlapsAndIntegrationRoutes(t *testing.T) {
	tokens := []config.APITokenConfig{{Name: "publisher", Token: "publish-token",
		Scopes: []string{config.ScopeRegister, config.ScopePublish, config.ScopeRead, config.ScopeOperate}}}
	cfg := &config.Config{
		API: config.APIConfig{Tokens: tokens},
		Chains: config.ChainsConfig{Publish: config.ChainPublishConfig{Enabled: true},
			Integration: config.IntegrationConfig{Repositories: []string{"owner/repo"}}},
	}
	_, st, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens,
		PublishGrants: &fakeGrants{repos: map[string]string{"owner/repo": "repo-node", "owner/other": "other-node"}}})
	body := func(id, repo string, paths ...string) map[string]any {
		m := chainBody(id, nil)
		m["definition_version"], m["publish_repo"] = 2, repo
		m["workspace"] = map[string]any{"workdir": "/srv/" + id}
		if len(paths) > 0 {
			m["predicted_paths"] = paths
		}
		steps := m["steps"].(map[string]any)
		steps["implement"].(map[string]any)["instructions"] = "{{publish_target.path}} {{publish_target.nonce}}"
		steps["review"].(map[string]any)["instructions"] = "{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"
		steps["publish"] = map[string]any{"action": "gh_pr_ready"}
		return m
	}
	create := func(m map[string]any) ChainDetailResponse {
		t.Helper()
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "publish-token", m)
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("HTTP %d %s", resp.StatusCode, raw)
		}
		return decodeResp[ChainDetailResponse](t, resp)
	}
	a := create(body("a", "owner/repo", "x.go", "shared/a.go"))
	b := create(body("b", "owner/repo", "shared/**", "y.go"))
	c := create(body("c", "owner/repo", "y.go"))
	create(body("d", "owner/other", "x.go"))
	create(body("e", "owner/repo"))
	if len(b.PathOverlaps) != 1 || b.PathOverlaps[0].RunID != a.Run.ID || b.PathOverlaps[0].Path != "shared/a.go" || len(a.PathOverlaps) != 0 {
		t.Fatalf("registration overlaps: a %+v b %+v", a.PathOverlaps, b.PathOverlaps)
	}
	if len(c.PathOverlaps) != 1 || c.PathOverlaps[0].RunID != b.Run.ID {
		t.Fatalf("c overlaps %+v", c.PathOverlaps)
	}
	get := decodeResp[PathOverlapsResponse](t, doJSON(t, http.MethodGet, ts.URL+"/path-overlaps?repo=owner/repo", "publish-token", nil))
	if len(get.Repositories) != 1 {
		t.Fatalf("%+v", get)
	}
	repo := get.Repositories[0]
	if len(repo.Groups) != 2 || repo.Groups[0].Path != "shared/a.go" || repo.Groups[0].Count != 2 || repo.Groups[1].Path != "y.go" ||
		repo.Groups[1].Count != 2 || len(repo.Undeclared) != 1 {
		t.Fatalf("groups %+v", repo)
	}
	// Cancelling a run clears its overlaps at the next refresh.
	if _, err := st.CancelChainRun(context.Background(), b.Run.ID, "x"); err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshPathOverlaps(context.Background(), a.Run.CreatedAt); err != nil {
		t.Fatal(err)
	}
	if rows, err := st.ListPathOverlaps(context.Background(), ""); err != nil || len(rows) != 0 {
		t.Fatalf("%+v %v", rows, err)
	}

	reserved := body("f", "owner/repo")
	reserved["request_id"] = "integration:1:1"
	start := body("g", "owner/repo")
	start["start"] = "resolve"
	for name, m := range map[string]map[string]any{"request_id": reserved, "start": start} {
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "publish-token", m)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: HTTP %d", name, resp.StatusCode)
		}
	}
	list := decodeResp[IntegrationResponse](t, doJSON(t, http.MethodGet, ts.URL+"/integration", "publish-token", nil))
	if len(list.Repositories) != 1 || list.Repositories[0].Target != nil || !list.Repositories[0].Enabled {
		t.Fatalf("%+v", list)
	}
	for path, want := range map[string]int{"/integration/entries/9/park": 404, "/integration/entries/9/merge": 404} {
		resp := doJSON(t, http.MethodPost, ts.URL+path, "publish-token", map[string]any{"revision": 1})
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: HTTP %d", path, resp.StatusCode)
		}
	}
}
