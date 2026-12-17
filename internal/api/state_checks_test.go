package api

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func stateAPIConfig() (*config.Config, []config.APITokenConfig) {
	both := []string{config.ScopeRegister, config.ScopeRead, config.ScopeWorker, config.ScopeOperate}
	tokens := []config.APITokenConfig{
		{Name: "alice", Token: "tok-alice", Scopes: both},
		{Name: "alias", Token: "tok-alias", Scopes: both},
		{Name: "bob", Token: "tok-bob", Scopes: both},
		{Name: "mcp-register", Token: "tok-mcp", Scopes: both},
	}
	cfg := &config.Config{API: config.APIConfig{Tokens: tokens}, StateChecks: config.StateChecksConfig{Enabled: true,
		Repositories: map[string]config.StateCheckRepository{"o/r": {NodeID: "R_1",
			RegisterTokens: []string{"alice", "alias", "mcp-register"}, EvidenceTokens: []string{"alice"}}}}}
	return cfg, tokens
}

func stateJob(reqID string, checks any) map[string]any {
	m := map[string]any{"request_id": reqID, "title": "t", "agent": "codex"}
	if checks != nil {
		m["state_checks"] = checks
	}
	return m
}

func draftCheck(pr int) []any {
	return []any{map[string]any{"kind": "github_pr", "repo": "o/r", "pr": pr, "state": "OPEN", "is_draft": false}}
}

func TestStateCheckJobRegistration(t *testing.T) {
	cfg, tokens := stateAPIConfig()
	_, st, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens})
	post := func(token string, body any) int {
		t.Helper()
		resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", token, body)
		defer resp.Body.Close()
		return resp.StatusCode
	}
	expect := func(label string, got, want int) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: HTTP %d, want %d", label, got, want)
		}
	}
	expect("unauthenticated", post("", stateJob("a", draftCheck(1))), 401)
	expect("not listed", post("tok-bob", stateJob("a", draftCheck(1))), 403)
	expect("reserved name", post("tok-mcp", stateJob("a", draftCheck(1))), 403)
	expect("null", post("tok-alice", map[string]any{"request_id": "a", "title": "t", "state_checks": []any{}}), 400)
	expect("reference", post("tok-alice", stateJob("a", []any{map[string]any{"kind": "github_pr", "repo": "o/r", "pr": map[string]any{"from": "implement.pr"}, "state": "OPEN"}})), 400)
	expect("create", post("tok-alice", stateJob("a", draftCheck(1))), 201)
	expect("resend", post("tok-alice", stateJob("a", draftCheck(1))), 200)
	expect("changed", post("tok-alice", stateJob("a", draftCheck(2))), 409)
	expect("removed", post("tok-alice", stateJob("a", nil)), 409)
	expect("other registrant", post("tok-alias", stateJob("a", draftCheck(1))), 409)
	expect("unauthorized resend", post("tok-bob", stateJob("a", nil)), 403)
	expect("plain", post("tok-bob", stateJob("plain", nil)), 201)
	expect("plain resend", post("tok-alice", stateJob("plain", nil)), 200)
	expect("added", post("tok-alice", stateJob("plain", draftCheck(1))), 409)
	cfg.StateChecks.Enabled = false
	expect("revoked", post("tok-alice", stateJob("a", draftCheck(1))), 403)
	cfg.StateChecks.Enabled = true

	// The CLI and MCP path (Store) applies the same resend rule.
	if _, _, err := st.CreateJob(context.Background(), store.CreateJobParams{RequestID: "a", Title: "t"}); err == nil {
		t.Fatal("store resend without checks was accepted")
	}

	job, err := st.GetJobByRequestID(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := st.ClaimByID(context.Background(), job.ID, 10)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	url := ts.URL + "/jobs/" + strconv.FormatInt(job.ID, 10)
	resp := doJSON(t, http.MethodPost, url+"/complete", "tok-alice", map[string]any{"token": claimed.ClaimedBy})
	resp.Body.Close()
	expect("manual complete", resp.StatusCode, 409)

	if err := st.PrepareStateEvaluation(context.Background(), job.ID, claimed.ClaimedBy, store.StatePrepared{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginStateAttempt(context.Background(), job.ID, claimed.ClaimedBy, claimed.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	for token, visible := range map[string]bool{"tok-alice": true, "tok-alias": false, "tok-bob": false, "tok-mcp": false} {
		resp := doJSON(t, http.MethodGet, url, token, nil)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got := strings.Contains(string(raw), "state_check_evidence"); got != visible {
			t.Fatalf("%s: evidence visible=%v", token, got)
		}
	}
}

func TestStateCheckHeldRegistration(t *testing.T) {
	cfg, tokens := stateAPIConfig()
	_, st, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens, GateMode: config.GateModeEnforce})
	ctx := context.Background()
	checks := stateJob("h", draftCheck(1))
	params := func() store.CreateJobParams {
		l, err := parseJobStateChecks([]byte(`{}`), []byte(`[{"kind":"github_pr","repo":"o/r","pr":1,"state":"OPEN","is_draft":false}]`))
		if err != nil {
			t.Fatal(err)
		}
		return store.CreateJobParams{RequestID: "h", Title: "t", Agent: "codex", StateChecks: l, StateCheckBy: "alice"}
	}()
	held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: "h", Pool: "p", Payload: params})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token  string
		body   any
		status int
	}{
		{"tok-alice", checks, 202}, {"tok-alias", checks, 409},
		{"tok-alice", stateJob("h", nil), 409}, {"tok-bob", stateJob("h", nil), 403},
	} {
		resp := doJSON(t, http.MethodPost, ts.URL+"/jobs", tc.token, tc.body)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.status || strings.Contains(string(raw), `"state_checks":[`) {
			t.Fatalf("%s: HTTP %d %s, want %d", tc.token, resp.StatusCode, raw, tc.status)
		}
	}
	other := params
	other.StateCheckBy = "alias"
	if _, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: "h", Pool: "p", Payload: other}); err == nil {
		t.Fatal("hold resend with another registrant was accepted")
	}
	out, err := st.ReleaseHeld(ctx, store.ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version})
	if err != nil || out.Job == nil {
		t.Fatal(out, err)
	}
	saved, err := st.GetJobStateChecks(ctx, out.Job.ID)
	if err != nil || saved == nil || saved.Registrant != "alice" || saved.Checks.Canonical() != params.StateChecks.Canonical() {
		t.Fatalf("released checks: %+v %v", saved, err)
	}
}

func TestStateCheckChainRegistration(t *testing.T) {
	cfg, tokens := stateAPIConfig()
	_, _, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens})
	body := chainBody("sc", nil)
	body["steps"].(map[string]any)["publish"].(map[string]any)["state_checks"] = draftCheck(1)
	for _, tc := range []struct {
		token  string
		status int
	}{{"", 401}, {"tok-bob", 403}, {"tok-alice", 201}, {"tok-alice", 200}, {"tok-alias", 409}} {
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", tc.token, body)
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("%q: HTTP %d, want %d", tc.token, resp.StatusCode, tc.status)
		}
	}
}

func TestV2StateCheckChainRegistration(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		enabled, grant, match bool
		alter                 func(map[string]any)
		want                  int
	}{
		{"disabled", false, true, true, nil, http.StatusBadRequest},
		{"no state grant", true, false, true, nil, http.StatusForbidden},
		{"node ID mismatch", true, true, false, nil, http.StatusForbidden},
		{"missing fix checks", true, true, true, func(steps map[string]any) { delete(steps["fix"].(map[string]any), "state_checks") }, http.StatusBadRequest},
		{"missing fix PR check", true, true, true, func(steps map[string]any) {
			fix := steps["fix"].(map[string]any)
			fix["state_checks"] = fix["state_checks"].([]any)[:1]
		}, http.StatusBadRequest},
		{"valid with optional review omitted", true, true, true, nil, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, tokens := stateAPIConfig()
			tokens[0].Scopes = append(tokens[0].Scopes, config.ScopePublish)
			cfg.StateChecks.V2Enabled = tc.enabled
			repo := cfg.StateChecks.Repositories["o/r"]
			if !tc.grant {
				repo.RegisterTokens = nil
			}
			if !tc.match {
				repo.NodeID = "different"
			}
			cfg.StateChecks.Repositories["o/r"] = repo
			cfg.Chains.Publish = config.ChainPublishConfig{Enabled: true}
			_, st, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens,
				PublishGrants: &fakeGrants{repos: map[string]string{"o/r": "R_1"}}})
			body := chainBody("v2-state", 2)
			body["definition_version"], body["publish_repo"] = 2, "o/r"
			body["state_target"] = map[string]string{"repo": "o/r", "branch": "fix/x"}
			steps := body["steps"].(map[string]any)
			steps["publish"] = map[string]string{"action": "gh_pr_ready"}
			steps["review"].(map[string]any)["instructions"] = "{{publish.repo}} {{publish.pr}} {{verdict.path}} {{verdict.nonce}}"
			for _, step := range []string{"implement", "fix"} {
				template := steps[step].(map[string]any)
				template["instructions"] = "{{publish_target.path}} {{publish_target.nonce}}"
				head := map[string]string{"from": step + ".head_sha"}
				template["state_checks"] = []any{
					map[string]any{"kind": "github_branch", "repo": "o/r", "branch": "fix/x", "head_sha": head},
					map[string]any{"kind": "github_pr", "repo": "o/r", "pr": map[string]string{"from": "implement.pr"}, "state": "OPEN", "head_branch": "fix/x", "head_sha": head},
				}
			}
			if tc.alter != nil {
				tc.alter(steps)
			}
			resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "tok-alice", body)
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				detail, _ := io.ReadAll(resp.Body)
				t.Fatalf("status %d, want %d: %s", resp.StatusCode, tc.want, detail)
			}
			if tc.want == http.StatusCreated {
				// Removing the state_checks grant also refuses a resend of the run.
				revoked := cfg.StateChecks.Repositories["o/r"]
				revoked.RegisterTokens = nil
				cfg.StateChecks.Repositories["o/r"] = revoked
				again := doJSON(t, http.MethodPost, ts.URL+"/chains", "tok-alice", body)
				defer again.Body.Close()
				if again.StatusCode != http.StatusForbidden {
					t.Fatalf("resend after revocation: HTTP %d", again.StatusCode)
				}
			}
			if tc.want != http.StatusCreated {
				if _, err := st.GetChainRunByRequestID(context.Background(), "v2-state"); err != store.ErrNotFound {
					t.Fatalf("rejected registration wrote a run: %v", err)
				}
			}
		})
	}
}
