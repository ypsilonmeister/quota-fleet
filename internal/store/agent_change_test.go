package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func newAgentChangeStore(t *testing.T, cfg *config.Config) *Store {
	t.Helper()
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "fleet.db"), Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func agentChangeAuditCount(t *testing.T, st *Store) int {
	t.Helper()
	var count int
	if err := st.readDB.QueryRow("SELECT count(*) FROM job_agent_changes").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestReassignHeldInvalidatesOldGateEvaluation(t *testing.T) {
	ctx := context.Background()
	st := newAgentChangeStore(t, nil)
	params := CreateJobParams{RequestID: "held", Title: "held", Agent: "claude", Model: "claude-opus", Pool: "claude"}
	held, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: params.RequestID, Pool: params.Pool, Payload: params})
	if err != nil {
		t.Fatal(err)
	}
	oldPass := ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version, SelectedPool: "claude"}
	reassigned, err := st.ReassignHeldJob(ctx, held, AgentChange{
		Target: AgentTarget{Agent: "agy", Model: "gemini-4-neon-high", Pool: "agy-gemini"}, Reason: "switch agent",
	})
	if err != nil || reassigned.Held.Version != held.Version+1 {
		t.Fatalf("reassignment: %+v, %v", reassigned, err)
	}
	if _, err := st.ReleaseHeld(ctx, oldPass); !errors.Is(err, ErrConflict) {
		t.Fatalf("old Gate result: %v", err)
	}
	if _, _, err := st.RecordHeldReleaseError(ctx, held.ID, held.Version, "stale error"); !errors.Is(err, ErrConflict) {
		t.Fatalf("old Gate error: %v", err)
	}
	if _, err := st.GetJobByRequestID(ctx, params.RequestID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("job exists after stale release: %v", err)
	}
	out, err := st.ReleaseHeld(ctx, ReleaseHeldParams{
		HeldID: held.ID, ExpectedVersion: reassigned.Held.Version, SelectedPool: "agy-gemini",
	})
	if err != nil || !out.Released || out.Job.Agent != "agy" || out.Job.Pool != "agy-gemini" {
		t.Fatalf("new Gate result: %+v, %v", out, err)
	}
	if _, err := st.ReassignHeldJob(ctx, reassigned.Held, AgentChange{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("reassign after release: %v", err)
	}
	if count := agentChangeAuditCount(t, st); count != 1 {
		t.Fatalf("audit count %d, want 1", count)
	}
}

func TestReassignHeldRejectsLegacyExistingJob(t *testing.T) {
	for _, decision := range []quota.DecisionKind{quota.DecisionWouldHold, quota.DecisionWouldPass} {
		t.Run(string(decision), func(t *testing.T) {
			ctx := context.Background()
			st := newAgentChangeStore(t, nil)
			params := CreateJobParams{RequestID: "legacy", Title: "legacy", Agent: "claude"}
			held, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: params.RequestID, Pool: "claude", Payload: params})
			if err != nil {
				t.Fatal(err)
			}
			job, _, err := st.CreateJob(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			change := AgentChange{
				Target: AgentTarget{Agent: "agy", Model: "gemini-4-neon-high", Pool: "agy-gemini"}, Reason: "new target",
				Gate: &GateDecision{Mode: config.GateModeEnforce, Decision: string(decision), SelectedPool: "agy-gemini"},
			}
			out, err := st.ReassignHeldJob(ctx, held, change)
			if !errors.Is(err, ErrConflict) || out.ExistingJobID != job.ID {
				t.Fatalf("legacy conflict: %+v, %v", out, err)
			}
			after, err := st.GetHeldJob(ctx, held.ID)
			if err != nil || !reflect.DeepEqual(after, held) || agentChangeAuditCount(t, st) != 0 {
				t.Fatalf("legacy conflict changed hold or audit: %+v, %v", after, err)
			}
			decisions, err := st.ListGateDecisions(ctx, 10)
			if err != nil || len(decisions) != 0 {
				t.Fatalf("unexpected Gate decisions: %+v, %v", decisions, err)
			}
		})
	}
}

func TestReassignQueuedRejectsStalePatchAndRecordsAudit(t *testing.T) {
	ctx := context.Background()
	st := newAgentChangeStore(t, nil)
	before, _, err := st.CreateJob(ctx, CreateJobParams{
		RequestID: "queued", Title: "queued", Agent: "claude", Model: "claude-opus", Pool: "claude", AltPools: []string{"previous"},
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.GetJob(ctx, before.ID)
	if err != nil {
		t.Fatal(err)
	}
	change := AgentChange{
		Actor: "operator", Target: AgentTarget{Agent: "agy", Model: "gemini-4-neon-high", Pool: "agy-gemini"},
		Reason: "  " + strings.Repeat("a", 2047) + "枠  ",
	}
	out, err := st.ReassignQueuedJob(ctx, before, change)
	if err != nil || out.Job.ID != before.ID || out.ChangeID == 0 || out.Gate != nil {
		t.Fatalf("first PATCH: %+v, %v", out, err)
	}
	stale := second.AgentTarget()
	stale.Model = "claude-sonnet"
	if _, err := st.ReassignQueuedJob(ctx, second, AgentChange{Target: stale, Reason: "stale"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale PATCH: %v", err)
	}
	after, err := st.GetJob(ctx, before.ID)
	if err != nil || !reflect.DeepEqual(after, out.Job) || agentChangeAuditCount(t, st) != 1 {
		t.Fatalf("stale PATCH changed job or audit: %+v, %v", after, err)
	}
	var actor, kind, fromAgent, fromModel, fromPool, fromAlt, toAgent, toModel, toPool, toAlt, reason string
	if err := st.readDB.QueryRow(`
		SELECT actor, target_type, from_agent, from_model, from_pool, from_alt_pools,
			to_agent, to_model, to_pool, to_alt_pools, reason
		FROM job_agent_changes WHERE id = ? AND job_id = ?
	`, out.ChangeID, before.ID).Scan(&actor, &kind, &fromAgent, &fromModel, &fromPool, &fromAlt,
		&toAgent, &toModel, &toPool, &toAlt, &reason); err != nil {
		t.Fatal(err)
	}
	if actor != "operator" || kind != "job" || fromAgent != "claude" || fromModel != "claude-opus" ||
		fromPool != "claude" || fromAlt != `["previous"]` || toAgent != "agy" || toModel != "gemini-4-neon-high" ||
		toPool != "agy-gemini" || toAlt != "[]" || reason != strings.Repeat("a", 2047) || !utf8.ValidString(reason) {
		t.Fatal("audit values differ from the original target, committed target or trimmed reason")
	}
}

func TestReassignRejectsRateLimitRequeueWithoutChangingRetry(t *testing.T) {
	e := newRequeueEnv(t, true, 3)
	e.add(CreateJobParams{RequestID: "limited", Agent: "codex", Pool: "p"})
	job := e.claim()
	if job == nil {
		t.Fatal("fixture could not claim newly queued job")
	}
	if out := e.hit(job); !out.Requeued {
		t.Fatalf("fixture did not requeue: %+v", out)
	}
	before := e.job(job.ID)
	if before.RateLimitRetries == 0 || before.RetryAfter == nil {
		t.Fatalf("missing retry state: %+v", before)
	}
	change := AgentChange{Target: AgentTarget{Agent: "agy", Model: "gemini", Pool: "other"}, Reason: "switch"}
	if _, err := e.st.ReassignQueuedJob(e.ctx, before, change); !errors.Is(err, ErrConflict) {
		t.Fatalf("requeue PATCH: %v", err)
	}
	if after := e.job(job.ID); !reflect.DeepEqual(after, before) || agentChangeAuditCount(t, e.st) != 0 {
		t.Fatalf("requeue PATCH changed retry or audit: %+v", after)
	}
}

func TestReassignHeldRechecksCooldownOfSelectedAlternate(t *testing.T) {
	ctx := context.Background()
	enabled := true
	st := newAgentChangeStore(t, &config.Config{
		Quota: config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &enabled}},
		Pools: map[string]config.PoolConfig{"alt": {}, "primary": {}, "old": {}},
	})
	params := CreateJobParams{RequestID: "held", Title: "held", Agent: "claude", Pool: "old"}
	held, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: params.RequestID, Pool: params.Pool, Payload: params})
	if err != nil {
		t.Fatal(err)
	}
	pass := AgentChange{
		Target: AgentTarget{Agent: "agy", Model: "gemini", Pool: "primary", AltPools: []string{"alt"}}, Reason: "switch",
		Gate: &GateDecision{Mode: config.GateModeEnforce, Decision: string(quota.DecisionWouldPass), SelectedPool: "alt"},
	}
	// A different job opens the selected pool's cooldown after quota evaluation.
	now := time.Now().UTC()
	if _, err := st.writeDB.ExecContext(ctx, `
		INSERT INTO pool_cooldowns (pool, active_until, triggered_at, updated_at, consecutive_hits)
		VALUES ('alt', ?, ?, ?, 1)
	`, formatTime(now.Add(time.Hour)), formatTime(now), formatTime(now)); err != nil {
		t.Fatal(err)
	}
	out, err := st.ReassignHeldJob(ctx, held, pass)
	if err != nil || out.Released || out.Held.Pool != "primary" || !strings.Contains(out.ReleaseReason, "pool alt is in cooldown") {
		t.Fatalf("hold during alternate cooldown: %+v, %v", out, err)
	}
	decisions, err := st.ListGateDecisions(ctx, 10)
	if err != nil || len(decisions) != 1 || decisions[0].BlockedBy != "cooldown" || !decisions[0].Held {
		t.Fatalf("cooldown decision: %+v, %v", decisions, err)
	}
}
