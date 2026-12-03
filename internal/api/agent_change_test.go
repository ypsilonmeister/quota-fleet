package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func agentChangeConfig() *config.Config {
	return &config.Config{
		Hosts: map[string]config.HostConfig{"worker": {}},
		Agents: map[string]config.AgentConfig{
			"agy":    {Launch: "agy --model {model}", Models: []config.ModelConfig{{ID: "gemini-4-neon-high"}}},
			"claude": {Models: []config.ModelConfig{{ID: "claude-opus"}}},
		},
		Pools: map[string]config.PoolConfig{
			"claude":     {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
			"agy-gemini": {AppliesTo: []config.PoolTarget{{Agent: "agy", ModelFamily: "gemini"}}},
			"agy-alt":    {},
		},
	}
}

func TestReassignHeldReviewReleasesOnNewPool(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	cfg := agentChangeConfig()
	short := 80
	snap := &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
		"claude":     {MeasuredAt: now, WeeklyRemainingPercent: 0, ShortRemainingPercent: &short},
		"agy-gemini": {MeasuredAt: now, WeeklyRemainingPercent: 0, ShortRemainingPercent: &short},
		"agy-alt":    {MeasuredAt: now, WeeklyRemainingPercent: 90, ShortRemainingPercent: &short},
	}}
	_, st, ts := newTestServer(t, Options{
		Config: cfg, Pools: cfg.Pools, Token: "operate", GateMode: config.GateModeEnforce,
		Now: func() time.Time { return now }, SnapshotLoader: func() (*quota.Snapshot, error) { return snap, nil },
	})
	run, _, err := st.CreateChainRun(ctx, store.CreateChainRunParams{
		RequestID: "chain-reassign", Title: "chain", DefinitionJSON: "{}", DefinitionHash: "definition",
		DefinitionVersion: 1, MaxRounds: 1, MaxSteps: 4, FirstStep: store.ChainStepImplement,
		First: store.ChainStepWrite{Params: store.CreateJobParams{Title: "implement", Agent: "codex", Model: "gpt-5.4", Host: "worker"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, ok, err := st.Claim(ctx, 1)
	if err != nil || !ok {
		t.Fatalf("claim implement: %v, %v", ok, err)
	}
	if err := st.RecordLaunchedModel(ctx, parent, "gpt-5.4"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Complete(ctx, parent.ID, parent.ClaimedBy, "done"); err != nil {
		t.Fatal(err)
	}
	beforeAdvance, err := st.LoadChainSnapshot(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	decision := store.ChainDecision{Action: store.ChainActionAdvance, NextStep: store.ChainStepReview}
	advance, err := st.AdvanceChain(ctx, store.AdvanceChainParams{
		RunID: run.ID, Fingerprint: beforeAdvance.Fingerprint(), Planned: decision,
		Decide: func(store.ChainSnapshot) store.ChainDecision { return decision },
		Next: &store.ChainStepWrite{
			Hold: true, HoldPool: "claude", HoldReason: "exhausted:weekly",
			Params: store.CreateJobParams{
				Title: "review", Instructions: "Review the patch", AcceptanceCriteria: "Write the verdict",
				Agent: "claude", Model: "claude-opus", Pool: "claude", Host: "worker",
				SelectedAgent: "claude", SelectedModel: "claude-opus", SelectedPool: "claude",
				SelectionMode: "explicit", SelectionReason: "original selection",
			},
		},
	})
	if err != nil || !advance.Applied || advance.HeldID == "" {
		t.Fatalf("advance: %+v, %v", advance, err)
	}
	before, err := st.LoadChainSnapshot(ctx, run.ID)
	if err != nil || before.Held == nil {
		t.Fatalf("held snapshot: %+v, %v", before, err)
	}
	url := ts.URL + "/gate/held/" + advance.HeldID + "/agent"
	resp := doJSON(t, http.MethodPatch, url, "operate", map[string]any{
		"agent": "agy", "model": "gemini-4-neon-high", "alt_pools": []string{"agy-alt"},
		"reason": "weekly quota exhausted",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
	}
	out := decodeResp[heldAgentChangeResponse](t, resp)
	if !out.Released || out.Job == nil || out.Held.ID != advance.HeldID || out.ChangeID == 0 ||
		out.Job.Agent != "agy" || out.Job.Model != "gemini-4-neon-high" || out.Job.Pool != "agy-alt" ||
		out.Held.Pool != "agy-gemini" || out.Held.ReleasedJobID == nil || *out.Held.ReleasedJobID != out.Job.ID {
		t.Fatalf("unexpected release: %+v held=%+v job=%+v", out, out.Held, out.Job)
	}
	after, err := st.LoadChainSnapshot(ctx, run.ID)
	if err != nil || after.Job == nil || after.Held == nil {
		t.Fatalf("released snapshot: %+v, %v", after, err)
	}
	got, original := after.Job, before.Held.Payload
	if got.ID != out.Job.ID || got.RequestID != before.Held.RequestID || got.Title != original.Title ||
		got.Instructions != original.Instructions || got.AcceptanceCriteria != original.AcceptanceCriteria ||
		got.ParentID == nil || *got.ParentID != parent.ID || !reflect.DeepEqual(got.ParentID, original.ParentID) ||
		got.ChainRunID != before.Held.ChainRunID || got.ChainSeq != before.Held.ChainSeq ||
		got.SelectedAgent != original.SelectedAgent || got.SelectedModel != original.SelectedModel ||
		got.SelectedPool != original.SelectedPool || got.SelectionMode != original.SelectionMode ||
		got.SelectionReason != original.SelectionReason {
		t.Fatalf("job payload or context changed: %+v; original hold %+v", got, before.Held)
	}
	releasedPayload := after.Held.Payload
	releasedPayload.Agent, releasedPayload.Model, releasedPayload.Pool, releasedPayload.AltPools =
		original.Agent, original.Model, original.Pool, original.AltPools
	if !reflect.DeepEqual(releasedPayload, original) || after.Run.DefinitionJSON != before.Run.DefinitionJSON ||
		after.Run.DefinitionHash != before.Run.DefinitionHash || after.Run.Revision != before.Run.Revision+1 ||
		after.Step.JobID == nil || *after.Step.JobID != got.ID || after.Step.HeldID != before.Step.HeldID {
		t.Fatalf("held payload or chain changed unexpectedly: %+v", after)
	}
	decisions, err := st.ListGateDecisionsFiltered(ctx, store.GateDecisionsFilter{HeldID: advance.HeldID})
	if err != nil || len(decisions) != 1 || decisions[0].JobID != got.ID || decisions[0].Held ||
		decisions[0].SelectedPool != "agy-alt" || !strings.HasPrefix(decisions[0].Reason, "gate_manual_release: reassigned") {
		t.Fatalf("release decision: %+v, %v", decisions, err)
	}
	resp = doJSON(t, http.MethodPatch, url, "operate", map[string]string{"agent": "agy"})
	conflict := decodeResp[HeldConflictResponse](t, resp)
	if resp.StatusCode != http.StatusConflict || conflict.CurrentStatus != "released" ||
		conflict.ReleasedJobID == nil || *conflict.ReleasedJobID != got.ID {
		t.Fatalf("released hold PATCH: %d %+v", resp.StatusCode, conflict)
	}
}

func TestReassignHeldKeepsIdentityWhenGateCannotRelease(t *testing.T) {
	for _, scenario := range []string{"exhausted", "snapshot error", "no candidates"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			cfg := agentChangeConfig()
			if scenario == "no candidates" {
				delete(cfg.Pools, "agy-gemini")
			}
			_, st, ts := newTestServer(t, Options{
				Config: cfg, Pools: cfg.Pools, GateMode: config.GateModeEnforce,
				Now: func() time.Time { return now },
				SnapshotLoader: func() (*quota.Snapshot, error) {
					if scenario == "snapshot error" {
						return nil, errors.New("unreadable usage")
					}
					return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
						"agy-gemini": {MeasuredAt: now, WeeklyRemainingPercent: 0},
					}}, nil
				},
			})
			params := store.CreateJobParams{RequestID: "hold", Title: "hold", Agent: "claude", Model: "claude-opus", Host: "worker"}
			held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: params.RequestID, Pool: "claude", Payload: params, Reason: "old reason"})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := st.RecordHeldReleaseError(ctx, held.ID, held.Version, "old error"); err != nil {
				t.Fatal(err)
			}
			resp := doJSON(t, http.MethodPatch, ts.URL+"/gate/held/"+held.ID+"/agent", "", map[string]string{
				"agent": "agy", "model": "gemini-4-neon-high", "reason": "switch pools",
			})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
			}
			out := decodeResp[heldAgentChangeResponse](t, resp)
			after, err := st.GetHeldJob(ctx, held.ID)
			if err != nil || out.Released || out.Job != nil || out.ChangeID == 0 || out.ReleaseReason == "" ||
				after.Status != store.HeldStatusHeld || after.Payload.Agent != "agy" || after.Reason == "old reason" ||
				after.SnapshotSummary == "" || after.ErrorCount != 0 || after.LastError != "" || after.Version != held.Version+1 {
				t.Fatalf("hold after PATCH: %+v, response %+v, err=%v", after, out, err)
			}
			if _, err := st.GetJobByRequestID(ctx, held.RequestID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("unexpected job: %v", err)
			}
		})
	}
}

func TestReassignQueuedValidationAndClaimedConflict(t *testing.T) {
	ctx := context.Background()
	cfg := agentChangeConfig()
	_, st, ts := newTestServer(t, Options{Config: cfg, Pools: cfg.Pools, Tokens: []config.APITokenConfig{
		{Name: "viewer", Token: "read", Scopes: []string{config.ScopeRead}},
		{Name: "operator", Token: "operate", Scopes: []string{config.ScopeOperate}},
	}})
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{
		RequestID: "queued", Title: "unchanged", Agent: "claude", Model: "claude-opus", Pool: "claude",
		AltPools: []string{"old"}, Host: "worker", Instructions: "do this", AcceptanceCriteria: "verify this",
	})
	if err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job.ID)
	for _, test := range []struct {
		name, token, body string
		status            int
	}{
		{"scope", "read", `{"agent":"agy","model":"gemini-4-neon-high","reason":"change"}`, 403},
		{"unknown field", "operate", `{"agent":"claude","title":"mutate"}`, 400},
		{"missing model", "operate", `{"agent":"agy","reason":"change"}`, 400},
		{"invalid model", "operate", `{"agent":"agy","model":"gemini-made-up","reason":"change"}`, 400},
		{"missing reason", "operate", `{"agent":"agy","model":"gemini-4-neon-high","reason":"  "}`, 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPatch, url, strings.NewReader(test.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+test.token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if got := decodeResp[ErrorResponse](t, resp); resp.StatusCode != test.status {
				t.Fatalf("PATCH status %d: %+v", resp.StatusCode, got)
			}
			if got, err := st.GetJob(ctx, job.ID); err != nil || !reflect.DeepEqual(got, job) {
				t.Fatalf("rejected PATCH changed job: %+v, %v", got, err)
			}
		})
	}
	resp := doJSON(t, http.MethodPatch, url, "operate", map[string]string{"agent": "claude"})
	noop := decodeResp[queuedAgentChangeResponse](t, resp)
	if resp.StatusCode != http.StatusOK || noop.ChangeID != 0 || noop.Job.ID != job.ID {
		t.Fatalf("no-op: %d %+v", resp.StatusCode, noop)
	}
	resp = doJSON(t, http.MethodPatch, url, "operate", map[string]string{
		"agent": "agy", "model": "gemini-4-neon-high", "reason": "change agent",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
	}
	out := decodeResp[queuedAgentChangeResponse](t, resp)
	if out.ChangeID == 0 || out.Job.ID != job.ID || out.Job.Agent != "agy" || out.Job.Pool != "agy-gemini" ||
		len(out.Job.AltPools) != 0 || out.Job.Instructions != job.Instructions || out.Job.AcceptanceCriteria != job.AcceptanceCriteria {
		t.Fatalf("queued change: %+v", out.Job)
	}
	claimed, ok, err := st.ClaimByID(ctx, job.ID, 1)
	if err != nil || !ok || claimed.Agent != "agy" {
		t.Fatalf("claim changed job: %+v, %v, %v", claimed, ok, err)
	}
	resp = doJSON(t, http.MethodPatch, url, "operate", map[string]string{
		"agent": "claude", "model": "claude-opus", "reason": "change back",
	})
	if conflict := decodeResp[ConflictResponse](t, resp); resp.StatusCode != http.StatusConflict || conflict.CurrentStatus != "claimed" {
		t.Fatalf("claimed PATCH: %d %+v", resp.StatusCode, conflict)
	}
	if got, err := st.GetJob(ctx, job.ID); err != nil || !reflect.DeepEqual(got, claimed) {
		t.Fatalf("claimed job changed: %+v, %v", got, err)
	}
}

func TestReassignQueuedGateModes(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		alt        bool
		status     int
	}{
		{"enforce rejects exhaustion", config.GateModeEnforce, false, http.StatusConflict},
		{"enforce selects alternate", config.GateModeEnforce, true, http.StatusOK},
		{"dry run records exhaustion", config.GateModeDryRun, false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := agentChangeConfig()
			now := time.Now().UTC()
			short := 80
			_, st, ts := newTestServer(t, Options{
				Config: cfg, Pools: cfg.Pools, GateMode: tc.mode,
				Now: func() time.Time { return now },
				SnapshotLoader: func() (*quota.Snapshot, error) {
					return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
						"agy-gemini": {MeasuredAt: now, ShortRemainingPercent: &short},
						"agy-alt":    {MeasuredAt: now, WeeklyRemainingPercent: 80, ShortRemainingPercent: &short},
					}}, nil
				},
			})
			before, _, err := st.CreateJob(ctx, store.CreateJobParams{
				RequestID: tc.name, Title: tc.name, Agent: "claude", Model: "claude-opus", Pool: "claude", Host: "worker",
			})
			if err != nil {
				t.Fatal(err)
			}
			req := map[string]any{"agent": "agy", "model": "gemini-4-neon-high", "reason": "switch"}
			if tc.alt {
				req["alt_pools"] = []string{"agy-alt"}
			}
			resp := doJSON(t, http.MethodPatch, fmt.Sprintf("%s/jobs/%d/agent", ts.URL, before.ID), "", req)
			if resp.StatusCode != tc.status {
				t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
			}
			decisions, err := st.ListGateDecisions(ctx, 10)
			if err != nil {
				t.Fatal(err)
			}
			if tc.status == http.StatusConflict {
				conflict := decodeResp[ConflictResponse](t, resp)
				after, err := st.GetJob(ctx, before.ID)
				if err != nil || conflict.CurrentStatus != "queued" || !reflect.DeepEqual(after, before) || len(decisions) != 0 {
					t.Fatalf("PATCH changed exhausted job: %+v, %v, %+v", after, err, decisions)
				}
				return
			}
			out := decodeResp[queuedAgentChangeResponse](t, resp)
			pool, verdict := "agy-gemini", quota.DecisionWouldHold
			if tc.alt {
				pool, verdict = "agy-alt", quota.DecisionWouldPass
			}
			if out.ChangeID == 0 || out.Job.ID != before.ID || out.Job.Pool != pool || out.GateDecision == nil ||
				out.GateDecision.Decision != string(verdict) || len(decisions) != 1 || out.GateDecision.ID != decisions[0].ID {
				t.Fatalf("PATCH response job=%+v Gate=%+v, persisted=%+v", out.Job, out.GateDecision, decisions)
			}
		})
	}
}

func TestReassignRejectsUnavailableHostModel(t *testing.T) {
	ctx := context.Background()
	cfg := agentChangeConfig()
	cfg.Hosts["other"] = config.HostConfig{}
	agy := cfg.Agents["agy"]
	agy.Models = nil
	cfg.Agents["agy"] = agy
	_, st, ts := newTestServer(t, Options{Config: cfg, Pools: cfg.Pools})
	if err := st.UpsertAgentModels(ctx, store.AgentModelCatalog{
		Host: "worker", Agent: "agy", Models: []store.AgentModelItem{{ID: "gemini-4-neon-high"}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"other", ""} {
		job, _, err := st.CreateJob(ctx, store.CreateJobParams{
			RequestID: "catalog-" + host, Title: "check host catalog", Host: host, Agent: "claude", Pool: "claude",
		})
		if err != nil {
			t.Fatal(err)
		}
		resp := doJSON(t, http.MethodPatch, fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job.ID), "", map[string]string{
			"agent": "agy", "model": "gemini-4-neon-high", "reason": "switch",
		})
		if body := decodeResp[ErrorResponse](t, resp); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("host %q PATCH status %d: %+v", host, resp.StatusCode, body)
		}
		if got, err := st.GetJob(ctx, job.ID); err != nil || !reflect.DeepEqual(got, job) {
			t.Fatalf("host %q changed job: %+v, %v", host, got, err)
		}
	}
}
