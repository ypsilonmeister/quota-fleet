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

func requeuedJob(t *testing.T, e *requeueEnv) *Job {
	t.Helper()
	e.add(CreateJobParams{RequestID: "limited", Agent: "codex", Pool: "p"})
	job := e.claim()
	if job == nil {
		t.Fatal("fixture could not claim newly queued job")
	}
	if out := e.hit(job); !out.Requeued {
		t.Fatalf("fixture did not requeue: %+v", out)
	}
	before := e.job(job.ID)
	if before.RateLimitRetries != 1 || before.RetryAfter == nil || !before.RetryAfter.After(time.Now()) ||
		before.LastError == "" || !before.CanReassignAgent() {
		t.Fatalf("missing retry state: %+v", before)
	}
	var outbox int
	if err := e.st.readDB.QueryRow(`SELECT count(*) FROM signal_outbox WHERE job_id = ? AND src = 'rate_limit_requeue'`,
		job.ID).Scan(&outbox); err != nil || outbox != 1 {
		t.Fatalf("rate limit outbox rows = %d: %v", outbox, err)
	}
	return before
}

var otherPoolChange = AgentChange{
	Actor: "operator", Target: AgentTarget{Agent: "agy", Model: "gemini", Pool: "q"}, Reason: "switch",
}

func TestReassignRateLimitRequeuedJob(t *testing.T) {
	e := newRequeueEnv(t, true, 3)
	before := requeuedJob(t, e)
	cooldowns, err := e.st.ListCooldowns(e.ctx)
	if err != nil || len(cooldowns) != 1 {
		t.Fatalf("cooldowns = %+v: %v", cooldowns, err)
	}
	out, err := e.st.ReassignQueuedJob(e.ctx, before, otherPoolChange)
	if err != nil {
		t.Fatal(err)
	}
	if out.ChangeID == 0 || out.Job.ID != before.ID || out.Job.Pool != "q" || out.Job.Agent != "agy" ||
		out.Job.RateLimitRetries != 1 || out.Job.RetryAfter != nil || out.Job.LastError != "" ||
		!out.Job.UpdatedAt.After(before.UpdatedAt) {
		t.Fatalf("reassigned job: %+v", out.Job)
	}
	var actor, fromPool, toPool, reason string
	if err := e.st.readDB.QueryRow(`SELECT actor, from_pool, to_pool, reason FROM job_agent_changes WHERE id = ? AND job_id = ?`,
		out.ChangeID, before.ID).Scan(&actor, &fromPool, &toPool, &reason); err != nil {
		t.Fatal(err)
	}
	if actor != "operator" || fromPool != "p" || toPool != "q" || reason != "switch" || agentChangeAuditCount(t, e.st) != 1 {
		t.Fatalf("audit: actor=%q from=%q to=%q reason=%q", actor, fromPool, toPool, reason)
	}
	if after, err := e.st.ListCooldowns(e.ctx); err != nil || !reflect.DeepEqual(after, cooldowns) {
		t.Fatalf("source cooldown changed: %+v: %v", after, err)
	}
	if got := e.claim(); got == nil || got.ID != before.ID || got.Pool != "q" {
		t.Fatalf("claim before the old deadline: %+v", got)
	}
}

func TestReassignKeepsLastErrorOfNeverRequeuedJob(t *testing.T) {
	e := newRequeueEnv(t, true, 3)
	job := e.add(CreateJobParams{RequestID: "fresh", Agent: "codex", Pool: "p"})
	if _, err := e.st.writeDB.ExecContext(e.ctx, `UPDATE jobs SET last_error = 'unrelated' WHERE id = ?`, job.ID); err != nil {
		t.Fatal(err)
	}
	out, err := e.st.ReassignQueuedJob(e.ctx, e.job(job.ID), otherPoolChange)
	if err != nil || out.Job.LastError != "unrelated" {
		t.Fatalf("reassignment: %+v, %v", out, err)
	}
}

func TestReassignRequeuedJobNoopAndRejections(t *testing.T) {
	// reject asserts that a PATCH with the given snapshot conflicts and leaves no trace.
	reject := func(t *testing.T, e *requeueEnv, snapshot *Job, audits int) {
		t.Helper()
		before := e.job(snapshot.ID)
		if _, err := e.st.ReassignQueuedJob(e.ctx, snapshot, otherPoolChange); !errors.Is(err, ErrConflict) {
			t.Fatalf("PATCH: %v", err)
		}
		if after := e.job(snapshot.ID); !reflect.DeepEqual(after, before) || agentChangeAuditCount(t, e.st) != audits {
			t.Fatalf("rejected PATCH changed job or audit: %+v", after)
		}
	}

	t.Run("same target", func(t *testing.T) {
		e := newRequeueEnv(t, true, 3)
		before := requeuedJob(t, e)
		for _, change := range []AgentChange{
			{Target: before.AgentTarget()},
			// The Gate selects the current pool for a request naming another one.
			{
				Target: AgentTarget{Agent: before.Agent, Model: before.Model, Pool: "q", Effort: before.Effort, AltPools: before.AltPools},
				Reason: "switch",
				Gate:   &GateDecision{Mode: config.GateModeEnforce, Decision: string(quota.DecisionWouldPass), SelectedPool: "q"},
			},
		} {
			if change.Gate != nil {
				// Make the selected pool equal to the current one without an active cooldown.
				if _, err := e.st.ClearCooldown(e.ctx, "p"); err != nil {
					t.Fatal(err)
				}
				if _, err := e.st.writeDB.ExecContext(e.ctx, `UPDATE jobs SET retry_after = ? WHERE id = ?`,
					formatTime(time.Now().Add(time.Hour)), before.ID); err != nil {
					t.Fatal(err)
				}
				before = e.job(before.ID)
				change.Gate.SelectedPool = before.Pool
			}
			out, err := e.st.ReassignQueuedJob(e.ctx, before, change)
			if err != nil || out.ChangeID != 0 || !reflect.DeepEqual(out.Job, before) ||
				!reflect.DeepEqual(e.job(before.ID), before) || agentChangeAuditCount(t, e.st) != 0 {
				t.Fatalf("no-op: %+v, %v", out, err)
			}
		}
	})
	for name, set := range map[string]string{
		"attempts remain":        "attempts = 1",
		"claim time remains":     "claimed_at = updated_at",
		"launched model remains": "launched_model = 'gpt'",
	} {
		t.Run(name, func(t *testing.T) {
			e := newRequeueEnv(t, true, 3)
			job := requeuedJob(t, e)
			if _, err := e.st.writeDB.ExecContext(e.ctx, "UPDATE jobs SET "+set+" WHERE id = ?", job.ID); err != nil {
				t.Fatal(err)
			}
			current := e.job(job.ID)
			if current.CanReassignAgent() {
				t.Fatalf("eligible: %+v", current)
			}
			reject(t, e, current, 0)
		})
	}
	for _, op := range []string{"requeue", "reset"} {
		t.Run("manual "+op, func(t *testing.T) {
			e := newRequeueEnv(t, true, 3)
			job := requeuedJob(t, e)
			e.expire()
			claimed := e.claim()
			if claimed == nil {
				t.Fatal("claim requeued job")
			}
			var err error
			if op == "requeue" {
				if _, err = e.st.Fail(e.ctx, claimed.ID, claimed.ClaimedBy, "failed"); err == nil {
					_, err = e.st.Requeue(e.ctx, job.ID)
				}
			} else {
				_, err = e.st.Reset(e.ctx, job.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			current := e.job(job.ID)
			if current.Status != StatusQueued {
				t.Fatalf("fixture: %+v", current)
			}
			// Even with every counter cleared, the outbox history rejects the job.
			if _, err := e.st.writeDB.ExecContext(e.ctx,
				`UPDATE jobs SET attempts = 0, claimed_at = NULL, launched_model = '' WHERE id = ?`, job.ID); err != nil {
				t.Fatal(err)
			}
			reject(t, e, e.job(job.ID), 0)
		})
	}
	t.Run("claimed after read", func(t *testing.T) {
		e := newRequeueEnv(t, true, 3)
		job := requeuedJob(t, e)
		e.expire()
		snapshot := e.job(job.ID)
		if e.claim() == nil {
			t.Fatal("claim requeued job")
		}
		reject(t, e, snapshot, 0)
	})
	t.Run("patched after read", func(t *testing.T) {
		e := newRequeueEnv(t, true, 3)
		snapshot := requeuedJob(t, e)
		first := otherPoolChange
		first.Target.Model = "first"
		if _, err := e.st.ReassignQueuedJob(e.ctx, snapshot, first); err != nil {
			t.Fatal(err)
		}
		reject(t, e, snapshot, 1)
	})
}

func TestReassignRequeuedJobClaimUsesNewTarget(t *testing.T) {
	// The PATCH lands between the claim-time Gate evaluation and the claim transaction.
	t.Run("stale verdict", func(t *testing.T) {
		e := newRequeueEnv(t, true, 3)
		job := requeuedJob(t, e)
		e.expire()
		snapshot := e.job(job.ID)
		var patched bool
		e.st.SetRequeueGate(func(ctx context.Context, j *Job, pool string, failover bool) RequeueGateVerdict {
			if patched {
				return RequeueGateVerdict{}
			}
			patched = true
			change := otherPoolChange
			// Same pool, so only updated_at can tell the verdict is stale.
			change.Target.Pool = "p"
			if _, err := e.st.ReassignQueuedJob(ctx, snapshot, change); err != nil {
				t.Errorf("reassign: %v", err)
			}
			return RequeueGateVerdict{Allow: true}
		})
		if got := e.claim(); got != nil || !patched {
			t.Fatalf("claimed with the verdict for the old target: %+v", got)
		}
		e.st.SetRequeueGate(allowAllGate)
		if got := e.claim(); got == nil || got.Agent != "agy" {
			t.Fatalf("fresh evaluation: %+v", got)
		}
	})
	t.Run("new target held by Gate", func(t *testing.T) {
		e := newRequeueEnv(t, true, 3)
		job := requeuedJob(t, e)
		if _, err := e.st.ReassignQueuedJob(e.ctx, job, otherPoolChange); err != nil {
			t.Fatal(err)
		}
		var seen string
		e.st.SetRequeueGate(func(_ context.Context, _ *Job, pool string, _ bool) RequeueGateVerdict {
			seen = pool
			return RequeueGateVerdict{}
		})
		if got := e.claim(); got != nil || seen != "q" {
			t.Fatalf("claim = %+v, evaluated pool %q", got, seen)
		}
	})
	t.Run("new target in cooldown", func(t *testing.T) {
		e := newRequeueEnv(t, true, 3)
		job := requeuedJob(t, e)
		if _, err := e.st.ReassignQueuedJob(e.ctx, job, otherPoolChange); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.writeDB.ExecContext(e.ctx, `UPDATE pool_cooldowns SET pool = 'q'`); err != nil {
			t.Fatal(err)
		}
		if got := e.claim(); got != nil {
			t.Fatalf("claimed during cooldown: %+v", got)
		}
	})
}

func TestReassignQueuedRechecksCooldownOfSelectedPool(t *testing.T) {
	e := newRequeueEnv(t, true, 3)
	job := requeuedJob(t, e)
	// The pool the Gate selected is in cooldown by the time the change is saved.
	change := otherPoolChange
	change.Gate = &GateDecision{Mode: config.GateModeEnforce, Decision: string(quota.DecisionWouldPass), SelectedPool: "p"}
	change.Target.Pool = "q"
	if _, err := e.st.ReassignQueuedJob(e.ctx, job, change); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "cooldown") {
		t.Fatalf("PATCH: %v", err)
	}
	if after := e.job(job.ID); !reflect.DeepEqual(after, job) || agentChangeAuditCount(t, e.st) != 0 {
		t.Fatalf("rejected PATCH changed job or audit: %+v", after)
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

// T-B2-8 (agent change): a session the fleet recorded is dropped with the old model, and its
// endpoint and account go with it.
func TestReassignQueuedDropsSessionEndpointAndAccount(t *testing.T) {
	ctx := context.Background()
	st := newAgentChangeStore(t, nil)
	before, _, err := st.CreateJob(ctx, CreateJobParams{
		RequestID: "queued", Title: "queued", Agent: "claude", Model: "claude-opus", Pool: "claude",
		SessionID: "sid", SessionSource: SessionSourceCaptured, SessionEndpoint: "ep", SessionAccount: "acct",
	})
	if err != nil {
		t.Fatal(err)
	}
	if before.SessionEndpoint != "ep" || before.SessionAccount != "acct" {
		t.Fatalf("created: %+v", before)
	}
	target := before.AgentTarget()
	target.Model = "claude-sonnet"
	out, err := st.ReassignQueuedJob(ctx, before, AgentChange{Actor: "operator", Target: target, Reason: "model"})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.Job; got.SessionID != "" || got.SessionSource != "" || got.SessionEndpoint != "" || got.SessionAccount != "" {
		t.Fatalf("session kept: %+v", got)
	}
}
