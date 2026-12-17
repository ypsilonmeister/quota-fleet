package api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// fakeGrants maps lower-case repositories to node IDs; a missing one is not installed.
type fakeGrants struct {
	repos       map[string]string
	unavailable bool
	calls       int
}

func (f *fakeGrants) ResolvePublishRepo(_ context.Context, repo string) chain.PublishGrant {
	f.calls++
	switch id := f.repos[repo]; {
	case f.unavailable:
		return chain.PublishGrant{Status: chain.PublishGrantUnavailable}
	case id == "":
		return chain.PublishGrant{Status: chain.PublishGrantNotInstalled}
	default:
		return chain.PublishGrant{Status: chain.PublishGrantOK, RepoID: id}
	}
}

func TestPublishGrantResponsesAndResend(t *testing.T) {
	tokens := []config.APITokenConfig{{Name: "publisher", Token: "publish-token", Scopes: []string{config.ScopeRegister, config.ScopePublish}}}
	cfg := &config.Config{API: config.APIConfig{Tokens: tokens},
		Chains: config.ChainsConfig{Publish: config.ChainPublishConfig{Enabled: true}}}
	grants := &fakeGrants{repos: map[string]string{"owner/repo": "repo-node"}}
	_, st, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens, PublishGrants: grants})
	body := func(id, repo string) map[string]any {
		m := chainBody(id, nil)
		m["definition_version"], m["publish_repo"] = 2, repo
		steps := m["steps"].(map[string]any)
		steps["implement"].(map[string]any)["instructions"] = "{{publish_target.path}} {{publish_target.nonce}}"
		steps["review"].(map[string]any)["instructions"] = "{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"
		steps["publish"] = map[string]any{"action": "gh_pr_ready"}
		return m
	}
	post := func(m map[string]any, status int, contains string) {
		t.Helper()
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "publish-token", m)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != status || !strings.Contains(string(raw), contains) {
			t.Fatalf("HTTP %d %s, want %d %q", resp.StatusCode, raw, status, contains)
		}
	}
	post(body("missing", "owner/other"), http.StatusForbidden, "not installed on owner/other")
	grants.unavailable = true
	post(body("down", "owner/repo"), http.StatusServiceUnavailable, "could not be verified")
	grants.unavailable = false
	post(body("ok", "owner/repo"), http.StatusCreated, "")
	run, err := st.GetChainRunByRequestID(context.Background(), "ok")
	if err != nil || run.PublishRepoID != "repo-node" {
		t.Fatalf("stored run: %+v %v", run, err)
	}
	calls := grants.calls
	grants.unavailable = true
	post(body("ok", "owner/repo"), http.StatusOK, "")
	grants.unavailable, grants.repos = false, nil
	post(body("ok", "owner/repo"), http.StatusOK, "")
	tokens[0].Scopes = []string{config.ScopeRegister}
	post(body("ok", "owner/repo"), http.StatusForbidden, "register and publish")
	if grants.calls != calls {
		t.Fatalf("resolver called on resend or unqualified token: %d != %d", grants.calls, calls)
	}
}

func TestPublishWithoutResolverIsRefused(t *testing.T) {
	cfg := &config.Config{Chains: config.ChainsConfig{Publish: config.ChainPublishConfig{Enabled: true}}}
	s := &Server{cfg: cfg}
	if got := s.publishRefusal("publisher"); got != publishDisabledMessage {
		t.Fatalf("refusal = %q", got)
	}
}
