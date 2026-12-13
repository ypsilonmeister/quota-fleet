package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	st, ts, db := newAgentChangeTestServer(t, Options{
		Config: cfg, Pools: cfg.Pools, Tokens: []config.APITokenConfig{
			{Name: "viewer", Token: "read", Scopes: []string{config.ScopeRead}},
			{Name: "operator", Token: "operate", Scopes: []string{config.ScopeOperate}},
		}, GateMode: config.GateModeEnforce,
		Now: func() time.Time { return now }, SnapshotLoader: func() (*quota.Snapshot, error) { return snap, nil },
	})
	runID, parent, advance := createAgentChangeReview(t, st, true)
	if advance.HeldID == "" {
		t.Fatalf("advance did not create a hold: %+v", advance)
	}
	before, err := st.LoadChainSnapshot(ctx, runID)
	if err != nil || before.Held == nil {
		t.Fatalf("held snapshot: %+v, %v", before, err)
	}
	url := ts.URL + "/gate/held/" + advance.HeldID + "/agent"
	req := map[string]any{
		"agent": "agy", "model": "gemini-4-neon-high", "alt_pools": []string{"agy-alt"},
		"reason": "weekly quota exhausted",
	}
	resp := doJSON(t, http.MethodPatch, url, "read", req)
	if body := decodeResp[ErrorResponse](t, resp); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only PATCH status %d: %+v", resp.StatusCode, body)
	}
	if got, err := st.GetHeldJob(ctx, advance.HeldID); err != nil || !reflect.DeepEqual(got, before.Held) {
		t.Fatalf("read-only PATCH changed hold: %+v, %v", got, err)
	}
	assertAgentChangeCount(t, db, 0)
	started := time.Now().UTC()
	resp = doJSON(t, http.MethodPatch, url, "operate", req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
	}
	out := decodeResp[heldAgentChangeResponse](t, resp)
	if !out.Released || out.Job == nil || out.Held.ID != advance.HeldID || out.ChangeID == 0 ||
		out.Job.Agent != "agy" || out.Job.Model != "gemini-4-neon-high" || out.Job.Pool != "agy-alt" ||
		out.Held.Pool != "agy-gemini" || out.Held.ReleasedJobID == nil || *out.Held.ReleasedJobID != out.Job.ID {
		t.Fatalf("unexpected release: %+v held=%+v job=%+v", out, out.Held, out.Job)
	}
	after, err := st.LoadChainSnapshot(ctx, runID)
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
	var actor, kind, heldID, requestID, auditedRunID, createdAt, reason string
	var fromAgent, fromModel, fromPool, fromAlts, fromEffort, toAgent, toModel, toPool, toAlts, toEffort string
	var auditedJobID int64
	var seq int
	if err := db.QueryRow(`
		SELECT created_at, actor, target_type, held_id, job_id, request_id, chain_run_id, chain_seq,
		       from_agent, from_model, from_pool, from_alt_pools, from_effort,
		       to_agent, to_model, to_pool, to_alt_pools, to_effort, reason
		FROM job_agent_changes WHERE id = ?`, out.ChangeID).Scan(
		&createdAt, &actor, &kind, &heldID, &auditedJobID, &requestID, &auditedRunID, &seq,
		&fromAgent, &fromModel, &fromPool, &fromAlts, &fromEffort,
		&toAgent, &toModel, &toPool, &toAlts, &toEffort, &reason); err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil || at.Before(started) || at.After(time.Now()) {
		t.Fatalf("invalid audit created_at %q: %v", createdAt, err)
	}
	if actor != "operator" || kind != "held" || heldID != advance.HeldID || auditedJobID != got.ID ||
		requestID != got.RequestID || auditedRunID != runID || seq != got.ChainSeq ||
		fromAgent != "claude" || fromModel != "claude-opus" || fromPool != "claude" || fromAlts != "[]" || fromEffort != "" ||
		toAgent != "agy" || toModel != "gemini-4-neon-high" || toPool != "agy-gemini" || toAlts != `["agy-alt"]` ||
		toEffort != "" || reason != "weekly quota exhausted" {
		t.Errorf("unexpected audit row: actor=%q kind=%q held=%q job=%d request=%q run=%q seq=%d from=%q to=%q reason=%q",
			actor, kind, heldID, auditedJobID, requestID, auditedRunID, seq,
			[]string{fromAgent, fromModel, fromPool, fromAlts, fromEffort},
			[]string{toAgent, toModel, toPool, toAlts, toEffort}, reason)
	}
	assertAgentChangeCount(t, db, 1)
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
			pace, err := st.SummarizeGatePace(ctx, now.Add(-time.Minute), now.Add(time.Minute))
			if err != nil || pace.Entries["other"].Decisions != 1 || pace.Entries["registration"].Decisions != 0 {
				t.Fatalf("held reassignment pace attribution: %+v, %v", pace, err)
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
			pace, err := st.SummarizeGatePace(ctx, now.Add(-time.Minute), now.Add(time.Minute))
			if err != nil || pace.Entries["other"].Decisions != 1 || pace.Entries["registration"].Decisions != 0 {
				t.Fatalf("queued reassignment pace attribution: %+v, %v", pace, err)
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

func TestReassignRateLimitRequeuedJobAPI(t *testing.T) {
	for _, tc := range []struct {
		name           string
		weekly         int
		targetCooldown bool
		status         int
	}{
		{"target has quota", 80, false, http.StatusOK},
		{"target exhausted", 0, false, http.StatusConflict},
		{"target in cooldown", 80, true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := agentChangeConfig()
			yes, retries := true, 3
			cfg.Quota = config.QuotaConfig{
				GateMode: config.GateModeEnforce,
				Cooldown: config.CooldownConfig{Enabled: &yes},
				Requeue:  config.RequeueConfig{Enabled: &yes, MaxRetries: &retries},
			}
			now := time.Now().UTC()
			short := 80
			path := filepath.Join(t.TempDir(), "fleet.db")
			_, st, ts := newTestServerAt(t, Options{
				Config: cfg, Pools: cfg.Pools, GateMode: config.GateModeEnforce,
				Now: func() time.Time { return now },
				SnapshotLoader: func() (*quota.Snapshot, error) {
					return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
						"agy-gemini": {MeasuredAt: now, WeeklyRemainingPercent: tc.weekly, ShortRemainingPercent: &short},
					}}, nil
				},
			}, path)
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			job, _, err := st.CreateJob(ctx, store.CreateJobParams{
				RequestID: "limited", Title: "limited", Agent: "claude", Model: "claude-opus", Pool: "claude", Host: "worker",
			})
			if err != nil {
				t.Fatal(err)
			}
			claimed, ok, err := st.ClaimByID(ctx, job.ID, 1)
			if err != nil || !ok {
				t.Fatalf("claim: %t, %v", ok, err)
			}
			requeued, err := st.RequeueOnRateLimit(ctx, job.ID, claimed.ClaimedBy, "usage limit", "overall: FAIL", "claude:quota_limit")
			if err != nil || !requeued.Requeued || requeued.Job.RetryAfter == nil {
				t.Fatalf("requeue: %+v, %v", requeued, err)
			}
			if tc.targetCooldown {
				if _, err := db.Exec(`INSERT INTO pool_cooldowns (pool, active_until, triggered_at, updated_at, consecutive_hits)
					SELECT 'agy-gemini', active_until, triggered_at, updated_at, 1 FROM pool_cooldowns WHERE pool = 'claude'`); err != nil {
					t.Fatal(err)
				}
			}
			before, err := st.GetJob(ctx, job.ID)
			if err != nil {
				t.Fatal(err)
			}
			resp := doJSON(t, http.MethodPatch, fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job.ID), "", map[string]string{
				"agent": "agy", "model": "gemini-4-neon-high", "reason": "source pool exhausted",
			})
			if resp.StatusCode != tc.status {
				t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
			}
			if tc.status == http.StatusConflict {
				if after, err := st.GetJob(ctx, job.ID); err != nil || !reflect.DeepEqual(after, before) {
					t.Fatalf("rejected PATCH changed job: %+v, %v", after, err)
				}
				assertAgentChangeCount(t, db, 0)
				return
			}
			out := decodeResp[queuedAgentChangeResponse](t, resp)
			after, err := st.GetJob(ctx, job.ID)
			if err != nil || out.ChangeID == 0 || after.Pool != "agy-gemini" || after.Agent != "agy" ||
				after.RetryAfter != nil || after.RateLimitRetries != 1 {
				t.Fatalf("PATCH result: %+v, %+v, %v", out, after, err)
			}
			var reason string
			if err := db.QueryRow("SELECT reason FROM job_agent_changes WHERE id = ? AND job_id = ?", out.ChangeID, job.ID).Scan(&reason); err != nil ||
				reason != "source pool exhausted" {
				t.Fatalf("audit reason %q: %v", reason, err)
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

func TestReassignHeldRejectsInvalidParent(t *testing.T) {
	for _, parentExists := range []bool{true, false} {
		t.Run(fmt.Sprintf("parent_exists=%t", parentExists), func(t *testing.T) {
			ctx := context.Background()
			cfg := agentChangeConfig()
			now := time.Now().UTC()
			short := 80
			_, st, ts := newTestServer(t, Options{
				Config: cfg, Pools: cfg.Pools, GateMode: config.GateModeEnforce,
				Now: func() time.Time { return now },
				SnapshotLoader: func() (*quota.Snapshot, error) {
					return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
						"agy-gemini": {MeasuredAt: now, WeeklyRemainingPercent: 80, ShortRemainingPercent: &short},
					}}, nil
				},
			})
			parentID := int64(999)
			if parentExists {
				parent, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "parent", Title: "parent"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.RejectInvalid(ctx, parent.ID, "failed"); err != nil {
					t.Fatal(err)
				}
				parentID = parent.ID
			}
			held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: "held", Pool: "claude", Payload: store.CreateJobParams{
				Title: "held", Agent: "claude", Model: "claude-opus", Host: "worker", ParentID: &parentID,
			}})
			if err != nil {
				t.Fatal(err)
			}
			resp := doJSON(t, http.MethodPatch, ts.URL+"/gate/held/"+held.ID+"/agent", "", map[string]string{
				"agent": "agy", "model": "gemini-4-neon-high", "reason": "switch",
			})
			if body := decodeResp[ErrorResponse](t, resp); resp.StatusCode != http.StatusConflict {
				t.Fatalf("PATCH status %d: %+v", resp.StatusCode, body)
			}
			if got, err := st.GetHeldJob(ctx, held.ID); err != nil || !reflect.DeepEqual(got, held) {
				t.Fatalf("rejected PATCH changed hold: %+v, %v", got, err)
			}
		})
	}
}

func TestReassignUsesLastSuccessfulModelCatalog(t *testing.T) {
	ctx := context.Background()
	cfg := agentChangeConfig()
	_, st, ts := newTestServer(t, Options{Config: cfg, Pools: cfg.Pools})
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{
		RequestID: "catalog", Title: "catalog", Agent: "claude", Model: "claude-opus", Host: "worker",
	})
	if err != nil {
		t.Fatal(err)
	}
	patch := func(model string, want int) {
		t.Helper()
		resp := doJSON(t, http.MethodPatch, fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job.ID), "", map[string]string{
			"agent": "agy", "model": model, "reason": "switch",
		})
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("PATCH model %q: status %d, want %d", model, resp.StatusCode, want)
		}
	}
	recordError := func() {
		t.Helper()
		if err := st.RecordAgentModelsError(ctx, "worker", "agy", "temporarily unavailable", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	recordError()
	patch("gemini-4-neon-high", http.StatusOK)
	if err := st.UpsertAgentModels(ctx, store.AgentModelCatalog{
		Host: "worker", Agent: "agy", Models: []store.AgentModelItem{{ID: "gemini-other"}},
	}); err != nil {
		t.Fatal(err)
	}
	patch("gemini-4-neon-high", http.StatusBadRequest)
	recordError()
	patch("gemini-4-neon-high", http.StatusBadRequest)
	patch("gemini-other", http.StatusOK)
}

func newAgentChangeTestServer(t *testing.T, opts Options) (*store.Store, *httptest.Server, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fleet.db")
	_, st, ts := newTestServerAt(t, opts, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return st, ts, db
}

func assertAgentChangeCount(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var count int
	if err := db.QueryRow("SELECT count(*) FROM job_agent_changes").Scan(&count); err != nil || count != want {
		t.Fatalf("audit row count = %d, want %d: %v", count, want, err)
	}
}

func createAgentChangeReview(t *testing.T, st *store.Store, held bool) (string, *store.Job, *store.AdvanceChainResult) {
	t.Helper()
	ctx := context.Background()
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
			Hold: held, HoldPool: "claude", HoldReason: "exhausted:weekly",
			Params: store.CreateJobParams{
				Title: "review", Instructions: "Review the patch", AcceptanceCriteria: "Write the verdict",
				Agent: "claude", Model: "claude-opus", Pool: "claude", Host: "worker",
				SelectedAgent: "claude", SelectedModel: "claude-opus", SelectedPool: "claude",
				SelectionMode: "explicit", SelectionReason: "original selection",
			},
		},
	})
	if err != nil || !advance.Applied {
		t.Fatalf("advance: %+v, %v", advance, err)
	}
	return run.ID, parent, advance
}

func TestReassignRejectsIneligibleStates(t *testing.T) {
	ctx := context.Background()
	cfg := agentChangeConfig()
	st, ts, db := newAgentChangeTestServer(t, Options{Config: cfg, Pools: cfg.Pools})
	req := map[string]string{"agent": "agy", "model": "gemini-4-neon-high", "reason": "switch"}
	for _, status := range []store.Status{store.StatusDraft, store.StatusWaiting, store.StatusDone, store.StatusFailed, store.StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			params := store.CreateJobParams{
				RequestID: string(status), Title: string(status), Agent: "claude", Model: "claude-opus", Host: "worker", Pool: "claude",
				Draft: status == store.StatusDraft,
			}
			if status == store.StatusWaiting {
				parent, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "waiting-parent", Title: "parent"})
				if err != nil {
					t.Fatal(err)
				}
				params.ParentID = &parent.ID
			}
			job, _, err := st.CreateJob(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			switch status {
			case store.StatusDone:
				claimed, ok, err := st.ClaimByID(ctx, job.ID, 1)
				if err != nil || !ok {
					t.Fatalf("claim: %t, %v", ok, err)
				}
				_, err = st.Complete(ctx, job.ID, claimed.ClaimedBy, "done")
				if err != nil {
					t.Fatal(err)
				}
			case store.StatusFailed:
				if _, err := st.RejectInvalid(ctx, job.ID, "failed"); err != nil {
					t.Fatal(err)
				}
			case store.StatusCancelled:
				if _, err := st.Cancel(ctx, job.ID, "cancelled"); err != nil {
					t.Fatal(err)
				}
			}
			before, err := st.GetJob(ctx, job.ID)
			if err != nil || before.Status != status {
				t.Fatalf("job fixture: %+v, %v", before, err)
			}
			url := fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job.ID)
			for _, patch := range []map[string]string{req, {"agent": "claude"}} {
				resp := doJSON(t, http.MethodPatch, url, "", patch)
				if out := decodeResp[ConflictResponse](t, resp); resp.StatusCode != http.StatusConflict || out.CurrentStatus != string(status) {
					t.Fatalf("PATCH %v status %d: %+v", patch, resp.StatusCode, out)
				}
			}
			if after, err := st.GetJob(ctx, job.ID); err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("rejected PATCH changed job: %+v, %v", after, err)
			}
			assertAgentChangeCount(t, db, 0)
		})
	}

	t.Run("cancelled hold", func(t *testing.T) {
		held := holdForTest(t, st, "cancelled-hold", nil)
		before, err := st.CancelHeldJob(ctx, held.ID, "cancelled")
		if err != nil {
			t.Fatal(err)
		}
		resp := doJSON(t, http.MethodPatch, ts.URL+"/gate/held/"+held.ID+"/agent", "", req)
		if out := decodeResp[HeldConflictResponse](t, resp); resp.StatusCode != http.StatusConflict || out.CurrentStatus != "cancelled" {
			t.Fatalf("PATCH status %d: %+v", resp.StatusCode, out)
		}
		if after, err := st.GetHeldJob(ctx, held.ID); err != nil || !reflect.DeepEqual(after, before) {
			t.Fatalf("rejected PATCH changed hold: %+v, %v", after, err)
		}
		assertAgentChangeCount(t, db, 0)
	})
}

func TestReassignQueuedChainReview(t *testing.T) {
	ctx := context.Background()
	cfg := agentChangeConfig()
	cfg.Agents["codex"] = config.AgentConfig{Models: []config.ModelConfig{{ID: "gpt-5.4"}}}
	st, ts, db := newAgentChangeTestServer(t, Options{Config: cfg, Pools: cfg.Pools})
	runID, parent, advance := createAgentChangeReview(t, st, false)
	before, err := st.LoadChainSnapshot(ctx, runID)
	if err != nil || before.Job == nil || before.Job.ID != advance.JobID || before.Job.ParentID == nil ||
		*before.Job.ParentID != parent.ID || before.Step.Step != store.ChainStepReview {
		t.Fatalf("queued review fixture: %+v, %v", before, err)
	}

	url := fmt.Sprintf("%s/jobs/%d/agent", ts.URL, advance.JobID)
	reject := func(t *testing.T, req map[string]string, status int, message string) {
		t.Helper()
		resp := doJSON(t, http.MethodPatch, url, "", req)
		out := decodeResp[ErrorResponse](t, resp)
		if resp.StatusCode != status || !strings.Contains(out.Error, message) {
			t.Fatalf("PATCH status %d: %+v", resp.StatusCode, out)
		}
		if after, err := st.GetJob(ctx, advance.JobID); err != nil || !reflect.DeepEqual(after, before.Job) {
			t.Fatalf("rejected PATCH changed review: %+v, %v", after, err)
		}
		assertAgentChangeCount(t, db, 0)
	}
	req := map[string]string{"agent": "agy", "model": "gemini-4-neon-high", "reason": "switch"}
	setRun := func(t *testing.T, status store.ChainRunStatus, seq int) {
		t.Helper()
		if _, err := db.Exec("UPDATE chain_runs SET status = ?, current_seq = ? WHERE id = ?", status, seq, runID); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		status store.ChainRunStatus
		seq    int
	}{
		{"non-current step", store.ChainRunRunning, before.Run.CurrentSeq - 1},
		{"non-running chain", store.ChainRunCancelled, before.Run.CurrentSeq},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRun(t, tc.status, tc.seq)
			t.Cleanup(func() { setRun(t, before.Run.Status, before.Run.CurrentSeq) })
			reject(t, req, http.StatusConflict, "current step of running chain")
		})
	}

	resp := doJSON(t, http.MethodPatch, url, "", req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
	}
	out := decodeResp[queuedAgentChangeResponse](t, resp)
	after, err := st.LoadChainSnapshot(ctx, runID)
	if err != nil || after.Job == nil {
		t.Fatalf("updated review: %+v, %v", after, err)
	}
	got, want := *after.Job, *before.Job
	if out.ChangeID == 0 || out.Job.ID != want.ID || got.Agent != "agy" || got.Model != "gemini-4-neon-high" || got.Pool != "agy-gemini" {
		t.Fatalf("queued review was not reassigned: %+v", got)
	}
	got.Agent, got.Model, got.Pool, got.UpdatedAt = want.Agent, want.Model, want.Pool, want.UpdatedAt
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(after.Step, before.Step) {
		t.Fatalf("queued review context changed: got %+v, want %+v", got, want)
	}
	run := after.Run
	run.UpdatedAt = before.Run.UpdatedAt
	wantRun := before.Run
	wantRun.Revision++
	if !reflect.DeepEqual(run, wantRun) {
		t.Fatalf("chain run: got %+v, want %+v", run, wantRun)
	}
	assertAgentChangeCount(t, db, 1)
}

func TestReassignQueuedSessionAndEffortGuards(t *testing.T) {
	for _, tc := range []struct {
		name, session, agent, model, effort, message string
	}{
		{name: "session", session: "existing-session", agent: "agy", model: "gemini-4-neon-high", message: "session_id"},
		{name: "unsupported effort", agent: "agy", model: "gemini-4-neon-high", effort: "high", message: "effort cannot be combined"},
		{name: "claude ultra effort", agent: "claude", model: "claude-opus", effort: "ultra", message: "not supported for agent claude"},
		{name: "claude persistent effort", agent: "claude", model: "claude-opus", effort: "persistent", message: "not supported for agent claude"},
		{name: "host CLI", agent: "claude", model: "claude-opus", effort: "high", message: "not the claude CLI"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := agentChangeConfig()
			if tc.name == "host CLI" {
				cfg.Hosts["worker"] = config.HostConfig{Agents: map[string]config.HostAgentOverride{
					"claude": {Command: "/opt/bin/run-agent.sh"},
				}}
			}
			st, ts, db := newAgentChangeTestServer(t, Options{Config: cfg, Pools: cfg.Pools})
			job, _, err := st.CreateJob(ctx, store.CreateJobParams{
				RequestID: tc.name, Title: tc.name, Agent: "claude", Model: "claude-opus", Host: "worker", SessionID: tc.session,
			})
			if err != nil {
				t.Fatal(err)
			}
			resp := doJSON(t, http.MethodPatch, fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job.ID), "", map[string]string{
				"agent": tc.agent, "model": tc.model, "effort": tc.effort, "reason": "switch",
			})
			out := decodeResp[ErrorResponse](t, resp)
			if resp.StatusCode != http.StatusBadRequest || !strings.Contains(out.Error, tc.message) {
				t.Fatalf("PATCH status %d: %+v", resp.StatusCode, out)
			}
			if after, err := st.GetJob(ctx, job.ID); err != nil || !reflect.DeepEqual(after, job) {
				t.Fatalf("rejected PATCH changed job: %+v, %v", after, err)
			}
			assertAgentChangeCount(t, db, 0)
		})
	}

	t.Run("codex persistent reassigned to claude requires clearing or downgrading effort", func(t *testing.T) {
		ctx := context.Background()
		cfg := agentChangeConfig()
		cfg.Agents["codex"] = config.AgentConfig{Models: []config.ModelConfig{{ID: "gpt-6.3-astra"}}}
		cfg.Pools["codex"] = config.PoolConfig{AppliesTo: []config.PoolTarget{{Agent: "codex"}}}
		st, ts, db := newAgentChangeTestServer(t, Options{Config: cfg, Pools: cfg.Pools})
		job, _, err := st.CreateJob(ctx, store.CreateJobParams{
			RequestID: "codex-persistent", Title: "codex persistent", Agent: "codex", Model: "gpt-6.3-astra", Pool: "codex", Host: "worker", Effort: "persistent",
		})
		if err != nil {
			t.Fatal(err)
		}
		url := fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job.ID)

		// Omitting effort inherits "persistent", which claude does not support.
		resp := doJSON(t, http.MethodPatch, url, "", map[string]string{
			"agent": "claude", "model": "claude-opus", "reason": "switch to claude",
		})
		out := decodeResp[ErrorResponse](t, resp)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(out.Error, `send effort: ""`) {
			t.Fatalf("PATCH without effort status %d: %+v", resp.StatusCode, out)
		}
		assertAgentChangeCount(t, db, 0)

		// Changing effort to a claude-supported value ("max") succeeds.
		resp = doJSON(t, http.MethodPatch, url, "", map[string]string{
			"agent": "claude", "model": "claude-opus", "effort": "max", "reason": "switch to claude max",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PATCH with effort=max status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
		}
		res := decodeResp[queuedAgentChangeResponse](t, resp)
		if res.Job.Agent != "claude" || res.Job.Effort != "max" {
			t.Fatalf("reassigned job = %+v, want claude/max", res.Job)
		}
		assertAgentChangeCount(t, db, 1)

		// Clearing effort on another codex persistent job also succeeds.
		job2, _, err := st.CreateJob(ctx, store.CreateJobParams{
			RequestID: "codex-persistent-2", Title: "codex persistent 2", Agent: "codex", Model: "gpt-6.3-astra", Pool: "codex", Host: "worker", Effort: "persistent",
		})
		if err != nil {
			t.Fatal(err)
		}
		resp = doJSON(t, http.MethodPatch, fmt.Sprintf("%s/jobs/%d/agent", ts.URL, job2.ID), "", map[string]string{
			"agent": "claude", "model": "claude-opus", "effort": "", "reason": "clear effort",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PATCH with effort=\"\" status %d: %+v", resp.StatusCode, decodeResp[ErrorResponse](t, resp))
		}
		res2 := decodeResp[queuedAgentChangeResponse](t, resp)
		if res2.Job.Agent != "claude" || res2.Job.Effort != "" {
			t.Fatalf("reassigned job2 = %+v, want claude with empty effort", res2.Job)
		}
		assertAgentChangeCount(t, db, 2)
	})
}
