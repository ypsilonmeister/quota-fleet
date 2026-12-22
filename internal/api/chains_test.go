package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func chainBody(reqID string, maxRounds any) map[string]any {
	step := func(instr string) map[string]any {
		return map[string]any{"title": "t", "agent": "codex", "instructions": instr}
	}
	m := map[string]any{
		"request_id": reqID,
		"title":      "chain " + reqID,
		"scope":      "o/r#26",
		"workspace":  map[string]any{"host": "h1", "workdir": "/srv/w"},
		"steps": map[string]any{
			"implement": step("implement"),
			"review":    step("write {{verdict.path}} nonce {{verdict.nonce}}"),
			"fix":       step("fix {{verdict.reviewed_commit}}"),
			"publish":   step("publish {{verdict.reviewed_commit}}"),
		},
	}
	if maxRounds != nil {
		m["max_rounds"] = maxRounds
	}
	return m
}

func newChainAPI(t *testing.T) (*store.Store, string) {
	t.Helper()
	_, st, ts := newTestServer(t, Options{
		InstanceID: "chains",
		Tokens: []config.APITokenConfig{
			{Name: "alice", Token: "tok-alice", Scopes: []string{config.ScopeRegister, config.ScopeRead}},
			{Name: "bob", Token: "tok-bob", Scopes: []string{config.ScopeRegister, config.ScopeRead}},
			{Name: "ops", Token: "tok-ops", Scopes: []string{config.ScopeRead, config.ScopeOperate}},
		},
		Chains: ChainOptions{MaxRoundsCap: 10},
	})
	return st, ts.URL
}

func TestChainsAPI(t *testing.T) {
	st, base := newChainAPI(t)

	resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainBody("c1", nil))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status %d", resp.StatusCode)
	}
	created := decodeResp[ChainDetailResponse](t, resp)
	if created.Run.Owner != "alice" || created.Run.MaxRounds != 3 || created.Run.MaxSteps != 7 || len(created.Steps) != 1 ||
		created.Steps[0].JobStatus != "queued" || created.Created == nil || !*created.Created {
		t.Fatalf("created: %+v steps=%+v", created.Run, created.Steps)
	}
	job, err := st.GetJob(context.Background(), *created.Steps[0].JobID)
	if err != nil || job.CreatedBy != "alice" || job.Host != "h1" || job.Workdir != "/srv/w" || job.ChainRunID != created.Run.ID {
		t.Fatalf("first job: %+v %v", job, err)
	}

	// GET /jobs/{id} exposes the chain columns.
	jresp := doJSON(t, http.MethodGet, base+"/jobs/"+itoa(job.ID), "tok-alice", nil)
	jdto := decodeResp[JobDTO](t, jresp)
	if jdto.ChainRunID != created.Run.ID || jdto.ChainSeq != 1 {
		t.Fatalf("job dto chain fields: %+v", jdto)
	}

	// Idempotent registration.
	resp = doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainBody("c1", nil))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat create status %d", resp.StatusCode)
	}
	if again := decodeResp[ChainDetailResponse](t, resp); again.Run.ID != created.Run.ID || *again.Created {
		t.Fatalf("repeat create: %+v", again.Run)
	}
	// Same key, other definition or other owner → 409.
	if resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainBody("c1", 2)); resp.StatusCode != http.StatusConflict {
		t.Fatalf("different definition status %d", resp.StatusCode)
	}
	if resp := doJSON(t, http.MethodPost, base+"/chains", "tok-bob", chainBody("c1", nil)); resp.StatusCode != http.StatusConflict {
		t.Fatalf("different owner status %d", resp.StatusCode)
	}
	// max_rounds: 11 > cap → 400; 10 ok.
	if resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainBody("c-11", 11)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("max_rounds 11 status %d", resp.StatusCode)
	}
	if resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainBody("c-10", 10)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("max_rounds 10 status %d", resp.StatusCode)
	}
	// Server-owned fields and deferred start points → 400.
	b := chainBody("c-bad", nil)
	b["steps"].(map[string]any)["fix"].(map[string]any)["parent_id"] = 1
	if resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", b); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("parent_id in template status %d", resp.StatusCode)
	}
	b = chainBody("c-bad2", nil)
	b["start"] = "review"
	b["start_after_job_id"] = job.ID
	if resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", b); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("start review status %d", resp.StatusCode)
	}
	// Scope: ops has no register.
	if resp := doJSON(t, http.MethodPost, base+"/chains", "tok-ops", chainBody("c-ops", nil)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("ops create status %d", resp.StatusCode)
	}

	// List and filter.
	list := decodeResp[ListChainsResponse](t, doJSON(t, http.MethodGet, base+"/chains?status=running&scope=o/r%2326", "tok-alice", nil))
	if len(list.Runs) != 2 {
		t.Fatalf("list: %d runs", len(list.Runs))
	}
	page := decodeResp[ListChainsResponse](t, doJSON(t, http.MethodGet, base+"/chains?limit=1", "tok-alice", nil))
	if len(page.Runs) != 1 || !page.HasMore || page.NextCursor == "" {
		t.Fatalf("page: %+v", page)
	}
	if resp := doJSON(t, http.MethodGet, base+"/chains?status=bogus", "tok-alice", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad status filter %d", resp.StatusCode)
	}
	if resp := doJSON(t, http.MethodGet, base+"/chains/nope", "tok-alice", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing run %d", resp.StatusCode)
	}

	// Status section.
	status := decodeResp[StatusResponse](t, doJSON(t, http.MethodGet, base+"/status", "tok-alice", nil))
	if status.Chains == nil || status.Chains.Counts["running"] != 2 {
		t.Fatalf("status chains: %+v", status.Chains)
	}

	// Cancel: bob (not owner, no operate) → 403; alice (owner, no operate) → 200; again → 200.
	cancelURL := base + "/chains/" + created.Run.ID + "/cancel"
	if resp := doJSON(t, http.MethodPost, cancelURL, "tok-bob", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob cancel %d", resp.StatusCode)
	}
	resp = doJSON(t, http.MethodPost, cancelURL, "tok-alice", map[string]string{"reason": "not needed"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("owner cancel %d", resp.StatusCode)
	}
	cr := decodeResp[CancelChainResponse](t, resp)
	if cr.Run.Status != "cancelled" || len(cr.CancelledJobIDs) != 1 || cr.CancelledJobIDs[0] != job.ID {
		t.Fatalf("cancel: %+v", cr)
	}
	resp = doJSON(t, http.MethodPost, cancelURL, "tok-ops", nil)
	if resp.StatusCode != http.StatusOK || !decodeResp[CancelChainResponse](t, resp).AlreadyCancelled {
		t.Fatalf("operate cancel again %d", resp.StatusCode)
	}
}

func TestPostJobsRejectsChainPrefixAndRequeueOfChainJobs(t *testing.T) {
	st, base := newChainAPI(t)
	resp := doJSON(t, http.MethodPost, base+"/jobs", "tok-alice", map[string]any{"request_id": "chain:abc:1", "title": "t"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("chain: prefix status %d", resp.StatusCode)
	}
	if e := decodeResp[ErrorResponse](t, resp); !strings.Contains(e.Error, "reserved") {
		t.Fatalf("error: %q", e.Error)
	}

	created := decodeResp[ChainDetailResponse](t, doJSON(t, http.MethodPost, base+"/chains", "tok-alice", chainBody("rq", nil)))
	ctx := context.Background()
	job, ok, err := st.ClaimByID(ctx, *created.Steps[0].JobID, 10)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := st.Fail(ctx, job.ID, job.ClaimedBy, "x"); err != nil {
		t.Fatal(err)
	}
	resp = doJSON(t, http.MethodPost, base+"/jobs/"+itoa(job.ID)+"/requeue", "tok-ops", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("requeue chain job %d", resp.StatusCode)
	}
	if e := decodeResp[ConflictResponse](t, resp); !strings.Contains(e.Error, "chain-managed") {
		t.Fatalf("error: %q", e.Error)
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// Issue #56: POST /chains accepts on_rate_limit per step; the first step's job carries it
// and the stored definition hands it to later steps (publish stays "" by default).
func TestChainsAPIStepOnRateLimit(t *testing.T) {
	st, base := newChainAPI(t)
	ctx := context.Background()

	b := chainBody("orl", nil)
	steps := b["steps"].(map[string]any)
	steps["implement"].(map[string]any)["on_rate_limit"] = "fail"
	steps["fix"].(map[string]any)["on_rate_limit"] = "fail"
	resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", b)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status %d", resp.StatusCode)
	}
	created := decodeResp[ChainDetailResponse](t, resp)
	jdto := decodeResp[JobDTO](t, doJSON(t, http.MethodGet, base+"/jobs/"+itoa(*created.Steps[0].JobID), "tok-alice", nil))
	if jdto.OnRateLimit != store.OnRateLimitFail {
		t.Fatalf("implement job on_rate_limit = %q", jdto.OnRateLimit)
	}

	run, err := st.GetChainRun(ctx, created.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	def, err := chain.DecodeStored(run.DefinitionJSON)
	if err != nil {
		t.Fatal(err)
	}
	for step, want := range map[string]string{store.ChainStepFix: store.OnRateLimitFail, store.ChainStepPublish: "", store.ChainStepReview: ""} {
		p, err := chain.BuildStepParams(def, chain.StepInput{Run: run, Step: step, Seq: 2, Round: 1, VerdictNonce: "n", ReviewedCommit: "c"})
		if err != nil {
			t.Fatal(err)
		}
		if p.OnRateLimit != want {
			t.Errorf("%s: on_rate_limit = %q, want %q", step, p.OnRateLimit, want)
		}
	}

	bad := chainBody("orl-bad", nil)
	bad["steps"].(map[string]any)["publish"].(map[string]any)["on_rate_limit"] = "sometimes"
	if resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", bad); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid on_rate_limit status %d", resp.StatusCode)
	}
}

func TestPostChainsAllowsSameModelReview(t *testing.T) {
	_, base := newChainAPI(t)
	for _, tc := range []struct {
		name, implementAgent, implement, review, reviewAgent string
	}{
		{"same model across agents", "codex", "gpt-6.2-sol", "gpt-6.2-sol", "agy"},
		{"distinct GPT series", "codex", "gpt-6.2-sol", "gpt-6.2-astra", "codex"},
		{"unknown model", "codex", "gpt-6.2-sol", "custom-id", "codex"},
		{"unknown agent and model", "codex", "gpt-6.2-sol", "custom-id", "custom-agent"},
		{"implicit review model", "codex", "gpt-6.2-sol", "", "codex"},
		{"same claude model", "claude", "claude-opus-5-5", "claude-opus-5-5", "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := chainBody(tc.name, nil)
			steps := body["steps"].(map[string]any)
			steps["implement"].(map[string]any)["agent"] = tc.implementAgent
			steps["implement"].(map[string]any)["model"] = tc.implement
			steps["review"].(map[string]any)["model"] = tc.review
			steps["review"].(map[string]any)["agent"] = tc.reviewAgent
			resp := doJSON(t, http.MethodPost, base+"/chains", "tok-alice", body)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("status=%d, want 201: %s", resp.StatusCode, raw)
			}
		})
	}
}

func TestRequireChainDefinitionVersionOrder(t *testing.T) {
	st, base := newChainAPI(t)
	endpoint := base + "/chains"
	checked := endpoint + "?require_definition_version=2"
	body := chainBody("used", nil)
	resp := doJSON(t, http.MethodPost, endpoint, "tok-alice", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("unconstrained v1: HTTP %d", resp.StatusCode)
	}
	created := decodeResp[ChainDetailResponse](t, resp)
	for _, tc := range []struct {
		name, endpoint, token string
		body                  any
		status                int
		message               string
	}{
		{"authentication first", checked, "", body, 401, ""},
		{"register scope first", checked, "tok-ops", body, 403, "register"},
		{"empty", endpoint + "?require_definition_version=", "tok-alice", body, 400, "specified once"},
		{"unknown", endpoint + "?require_definition_version=1", "tok-alice", body, 400, "specified once"},
		{"duplicate", checked + "&require_definition_version=2", "tok-alice", body, 400, "specified once"},
		{"parser first", checked, "tok-alice", map[string]any{"definition_version": "2"}, 400, "cannot unmarshal"},
		{"before matching key", checked, "tok-alice", body, 400, "requires a v2 chain definition"},
		{"before owner conflict", checked, "tok-bob", body, 400, "requires a v2 chain definition"},
		{"before new registration", checked, "tok-alice", chainBody("new", nil), 400, "requires a v2 chain definition"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doJSON(t, http.MethodPost, tc.endpoint, tc.token, tc.body)
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.status || !strings.Contains(string(raw), tc.message) {
				t.Fatalf("HTTP %d: %s, err %v", resp.StatusCode, raw, err)
			}
		})
	}
	ctx := context.Background()
	page, runErr := st.ListChainRunsPage(ctx, store.ListChainRunsFilter{})
	counts, jobErr := st.CountByStatus(ctx)
	holds, holdErr := st.ListHeldJobs(ctx, "", 10)
	if runErr != nil || jobErr != nil || holdErr != nil {
		t.Fatalf("read state: runs %v, jobs %v, holds %v", runErr, jobErr, holdErr)
	}
	var jobCount int64
	for _, count := range counts {
		jobCount += count
	}
	if len(page.Runs) != 1 || page.Runs[0].ID != created.Run.ID || jobCount != 1 || len(holds) != 0 {
		t.Fatalf("constrained requests changed state: %d runs, %d jobs, %d holds", len(page.Runs), jobCount, len(holds))
	}
}

func TestListChainsCurrentStep(t *testing.T) {
	_, base := newChainAPI(t)
	endpoint := base + "/chains"
	for _, key := range []string{"one", "two"} {
		resp := doJSON(t, http.MethodPost, endpoint, "tok-alice", chainBody(key, nil))
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s: HTTP %d", key, resp.StatusCode)
		}
		decodeResp[ChainDetailResponse](t, resp)
	}
	legacy := decodeResp[ListChainsResponse](t, doJSON(t, "GET", endpoint, "tok-alice", nil))
	if len(legacy.Runs) != 2 || legacy.Runs[0].CurrentStep != nil || legacy.Runs[1].CurrentStep != nil {
		t.Fatalf("default list shape changed: %+v", legacy)
	}
	query := "?include_current_step=true&status=running&scope=o%2Fr%2326&limit=1"
	seen := map[string]bool{}
	for range 2 {
		page := decodeResp[ListChainsResponse](t, doJSON(t, "GET", endpoint+query, "tok-alice", nil))
		if len(page.Runs) != 1 {
			t.Fatalf("page: %+v", page)
		}
		run := page.Runs[0]
		detail := decodeResp[ChainDetailResponse](t, doJSON(t, "GET", endpoint+"/"+run.ID, "tok-alice", nil))
		if seen[run.ID] || run.CurrentStep == nil || run.CurrentStep.Seq != run.CurrentSeq ||
			!reflect.DeepEqual(*run.CurrentStep, detail.Steps[0]) {
			t.Fatalf("unexpected current step %+v, detail %+v", run.CurrentStep, detail.Steps)
		}
		seen[run.ID] = true
		if page.HasMore != (len(seen) == 1) {
			t.Fatalf("unexpected page metadata: %+v", page)
		}
		query += "&cursor=" + url.QueryEscape(page.NextCursor)
	}
	empty := decodeResp[ListChainsResponse](t, doJSON(t, "GET", endpoint+"?include_current_step=true&scope=other", "tok-alice", nil))
	if empty.Runs == nil || len(empty.Runs) != 0 || empty.HasMore {
		t.Fatalf("empty page: %+v", empty)
	}
	resp := doJSON(t, "GET", endpoint+"?include_current_step=true&cursor=invalid", "tok-alice", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid cursor: HTTP %d", resp.StatusCode)
	}
}

func TestChainEffortRegistration(t *testing.T) {
	st, base := newChainAPI(t)
	body := chainBody("effort", nil)
	steps := body["steps"].(map[string]any)
	steps["implement"].(map[string]any)["effort"] = "high"
	steps["review"].(map[string]any)["effort"] = "medium"
	fix := steps["fix"].(map[string]any)
	fix["agent"], fix["effort"] = "claude", "persistent"
	resp := doJSON(t, "POST", base+"/chains", "tok-alice", body)
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 400 || !strings.Contains(string(raw), "steps.fix.effort") {
		t.Fatalf("HTTP %d: %s %v", resp.StatusCode, raw, err)
	}
	ctx := context.Background()
	page, err := st.ListChainRunsPage(ctx, store.ListChainRunsFilter{})
	if err != nil || len(page.Runs) != 0 {
		t.Fatalf("runs: %+v %v", page, err)
	}
	holds, err := st.ListHeldJobs(ctx, "", 10)
	if err != nil || len(holds) != 0 {
		t.Fatalf("holds: %+v %v", holds, err)
	}
	counts, err := st.CountByStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range counts {
		if count != 0 {
			t.Fatalf("jobs: %v", counts)
		}
	}
	fix["effort"] = "max"
	for _, effort := range []string{"high", ""} {
		body["request_id"] = "effort-" + effort
		steps["implement"].(map[string]any)["effort"] = effort
		resp := doJSON(t, "POST", base+"/chains", "tok-alice", body)
		if resp.StatusCode != 201 {
			t.Fatalf("create: %d", resp.StatusCode)
		}
		run := decodeResp[ChainDetailResponse](t, resp)
		job := decodeResp[map[string]any](t, doJSON(t, "GET", base+"/jobs/"+itoa(*run.Steps[0].JobID), "tok-alice", nil))
		if got, ok := job["effort"]; ok != (effort != "") || ok && got != effort {
			t.Fatalf("effort: %v, present: %v", got, ok)
		}
	}
}

// Issue #207: a reviewer resumes from the second round, so its effort is probed against the
// resume launch too, unless the step always starts fresh.
func TestChainEffortReviewerResume(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		cfg := &config.Config{Hosts: map[string]config.HostConfig{"h1": {OS: "linux"}},
			Agents: map[string]config.AgentConfig{"codex": {Launch: "codex exec", Resume: "wrapper resume"}}}
		_, _, ts := newTestServer(t, Options{Config: cfg, Hosts: []string{"h1"}, Agents: []string{"codex"}})
		body := chainBody("probe", nil)
		review := body["steps"].(map[string]any)["review"].(map[string]any)
		review["effort"], review["fresh_session"] = "high", fresh
		resp := doJSON(t, "POST", ts.URL+"/chains", "", body)
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := 400
		if fresh {
			want = 201
		}
		if err != nil || resp.StatusCode != want {
			t.Fatalf("fresh=%v: HTTP %d: %s %v", fresh, resp.StatusCode, raw, err)
		}
	}
}

func TestChainEffortLaunch(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "codex")
	writeFakeCLI(t, legacy, "Usage: codex [OPTIONS]", filepath.Join(dir, "calls"))
	for _, tc := range []struct {
		name, command, resume string
		status                int
	}{
		{"wrapper", "wrapper", "", 400},
		{"relative", "./codex", "", 400},
		{"legacy", legacy, "", 400},
		{"down", "codex", "", 503},
		{"resume", "", "wrapper resume", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "legacy" && runtime.GOOS == "windows" {
				t.Skip("fake CLI is a shell script")
			}
			cfg := &config.Config{Hosts: map[string]config.HostConfig{
				"h1": {OS: "linux", Agents: map[string]config.HostAgentOverride{"codex": {Command: tc.command}}},
			}}
			opts := Options{Config: cfg, Hosts: []string{"h1"}, Agents: []string{"codex"}}
			if tc.resume != "" {
				cfg.Agents = map[string]config.AgentConfig{"codex": {Launch: "codex exec", Resume: tc.resume}}
			} else {
				opts.HostAccess = fakeHostAccess{up: map[string]bool{"h1": tc.name != "down"}}
			}
			_, st, ts := newTestServer(t, opts)
			body := chainBody("probe", nil)
			fix := body["steps"].(map[string]any)["fix"].(map[string]any)
			fix["effort"] = "high"
			resp := doJSON(t, "POST", ts.URL+"/chains", "", body)
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != tc.status || !strings.Contains(string(raw), "steps.fix.effort") {
				t.Fatalf("HTTP %d: %s %v", resp.StatusCode, raw, err)
			}
			// Register against the same store without the failing host checks.
			// Retrying on the original server must bypass the probe.
			other := httptest.NewServer(NewServer(st, Options{}).Handler())
			defer other.Close()
			for _, request := range []struct {
				base, effort string
				status       int
			}{
				{other.URL, "high", 201},
				{ts.URL, "high", 200},
				{ts.URL, "low", 409},
				{ts.URL, "", 201},
			} {
				if request.effort == "" {
					body["request_id"] = "blank"
				}
				fix["effort"] = request.effort
				resp := doJSON(t, "POST", request.base+"/chains", "", body)
				resp.Body.Close()
				if resp.StatusCode != request.status {
					t.Fatalf("effort %q: HTTP %d, want %d", request.effort, resp.StatusCode, request.status)
				}
			}
		})
	}
}
