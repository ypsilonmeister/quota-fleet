package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func TestChainModelSelectionAPI(t *testing.T) {
	now := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	tokens := []config.APITokenConfig{{Name: "p", Token: "tok", Scopes: []string{config.ScopeRegister, config.ScopePublish, config.ScopeRead}}}
	pools := map[string]config.PoolConfig{
		"claude": {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
		"codex":  {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
	}
	candidates := func(c ...config.ModelCandidate) config.ModelSelectionStep {
		return config.ModelSelectionStep{Candidates: c}
	}
	claude := config.ModelCandidate{Agent: "claude", Model: "claude-sonnet-5-5", Effort: "medium"}
	codex := config.ModelCandidate{Agent: "codex", Model: "gpt-6.3-astra", Effort: "medium"}
	cfg := &config.Config{
		API:   config.APIConfig{Tokens: tokens},
		Pools: pools,
		Chains: config.ChainsConfig{
			Publish: config.ChainPublishConfig{Enabled: true},
			ModelSelection: config.ModelSelectionConfig{Mode: "apply", Steps: map[string]config.ModelSelectionStep{
				"implement": candidates(claude, codex), "review": candidates(codex, claude), "fix": {Follow: "implement", Effort: "low"},
			}},
		},
	}
	remaining := 80
	load := func() (*quota.Snapshot, error) {
		reset := now.Add(72 * time.Hour)
		p := quota.PoolSnapshot{WeeklyRemainingPercent: remaining, WeeklyResetAt: &reset, MeasuredAt: now}
		return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{"claude": p, "codex": p}}, nil
	}
	cfg.Hosts = map[string]config.HostConfig{"h1": {OS: "linux", Transport: "local", WorkdirRoot: "/srv/wt"}}
	_, st, ts := newTestServer(t, Options{Config: cfg, Tokens: tokens, Pools: pools, SnapshotLoader: load,
		Now:           func() time.Time { return now },
		PublishGrants: &fakeGrants{repos: map[string]string{"owner/repo": "repo-node"}}})
	body := func(id string) map[string]any {
		m := chainBody(id, nil)
		m["definition_version"], m["publish_repo"] = 2, "owner/repo"
		m["workspace"] = map[string]any{"host": "h1", "workdir": "/srv/" + id}
		steps := m["steps"].(map[string]any)
		for _, n := range []string{"implement", "review", "fix"} {
			delete(steps[n].(map[string]any), "agent")
		}
		steps["implement"].(map[string]any)["instructions"] = "{{publish_target.path}} {{publish_target.nonce}}"
		steps["review"].(map[string]any)["instructions"] = "{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"
		steps["fix"].(map[string]any)["effort"] = "high"
		steps["publish"] = map[string]any{"action": "gh_pr_ready"}
		return m
	}
	post := func(m map[string]any, status int) ChainDetailResponse {
		t.Helper()
		resp := doJSON(t, http.MethodPost, ts.URL+"/chains", "tok", m)
		if resp.StatusCode != status {
			defer resp.Body.Close()
			t.Fatalf("status %d, want %d: %s", resp.StatusCode, status, decodeResp[ErrorResponse](t, resp).Error)
		}
		return decodeResp[ChainDetailResponse](t, resp)
	}

	created := post(body("auto"), http.StatusCreated)
	if created.ModelSelection == nil || len(created.ModelSelection.Steps) != 3 {
		t.Fatalf("selection: %+v", created.ModelSelection)
	}
	job, err := st.GetJob(context.Background(), *created.Steps[0].JobID)
	if err != nil {
		t.Fatal(err)
	}
	if job.Agent != "claude" || job.Model != "claude-sonnet-5-5" || job.Effort != "medium" ||
		job.SelectionMode != chain.SelectionModeChain || job.SelectionReason == "" {
		t.Fatalf("job: %+v", job)
	}
	run, err := st.GetChainRun(context.Background(), created.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The stored definition is what the user sent.
	def, err := chain.DecodeStored(run.DefinitionJSON)
	if err != nil || def.Steps.Implement.Agent != "" {
		t.Fatalf("definition: %+v %v", def.Steps.Implement, err)
	}

	// A resend keeps the choice although the pools changed.
	remaining = 0
	again := post(body("auto"), http.StatusOK)
	if again.Run.ID != created.Run.ID || again.ModelSelection.Steps[0].Reason != created.ModelSelection.Steps[0].Reason {
		t.Fatalf("resend: %+v", again.ModelSelection)
	}

	// An exhausted pool holds the job and keeps the reason.
	held := post(body("held"), http.StatusCreated)
	if held.Steps[0].HeldID == "" && held.Steps[0].JobStatus != "queued" {
		t.Fatalf("held: %+v", held.Steps[0])
	}

	// Explicit definitions answer as before.
	explicit := body("explicit")
	for n, agent := range map[string]string{"implement": "claude", "review": "codex", "fix": "claude"} {
		s := explicit["steps"].(map[string]any)[n].(map[string]any)
		s["agent"], s["model"] = agent, map[string]string{"claude": "claude-sonnet-5-5", "codex": "gpt-6.3-astra"}[agent]
		delete(s, "effort")
	}
	plain := post(explicit, http.StatusCreated)
	if plain.ModelSelection != nil {
		t.Fatalf("explicit selection: %+v", plain.ModelSelection)
	}
	stored, err := st.GetChainRun(context.Background(), plain.Run.ID)
	if err != nil || stored.SelectionJSON != "" {
		t.Fatalf("selection_json: %q %v", stored.SelectionJSON, err)
	}

	// A managed worktree gets the selected model and keeps both on the run.
	managed := body("managed")
	managed["workspace"] = map[string]any{"host": "h1", "worktree_spec": map[string]any{"repo_path": "/srv/repo", "managed": true}}
	remaining = 80
	wt := post(managed, http.StatusCreated)
	if wt.Run.Worktree == nil || wt.ModelSelection == nil {
		t.Fatalf("managed: %+v %+v", wt.Run.Worktree, wt.ModelSelection)
	}
	wtRun, err := st.GetChainRun(context.Background(), wt.Run.ID)
	if err != nil || wtRun.WorktreeAllocationID != wt.Run.Worktree.ID || wtRun.SelectionJSON == "" {
		t.Fatalf("managed run: %+v %v", wtRun, err)
	}
	wtJob, err := st.GetJob(context.Background(), *wt.Steps[0].JobID)
	if err != nil || wtJob.Model != wt.ModelSelection.Steps[0].Model || wtJob.Workdir != wt.Run.Worktree.Path ||
		wtJob.WorktreeAllocationID != wt.Run.Worktree.ID {
		t.Fatalf("managed job: %+v %v", wtJob, err)
	}

	// Switching off: the existing run is still answered, a new open definition is not.
	cfg.Chains.ModelSelection.Mode = "off"
	if off := post(body("auto"), http.StatusOK); off.Run.ID != created.Run.ID {
		t.Fatal("resend after off")
	}
	post(body("off"), http.StatusBadRequest)
}
