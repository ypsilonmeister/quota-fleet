package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func explainCodes(reasons []ExplainReason) []string {
	out := make([]string, 0, len(reasons))
	for _, r := range reasons {
		out = append(out, r.Code)
	}
	return out
}

func expectExplainCodes(t *testing.T, got []ExplainReason, want ...string) {
	t.Helper()
	if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(explainCodes(got), want)) {
		t.Fatalf("codes = %v, want %v", explainCodes(got), want)
	}
}

func execExplainFixture(t *testing.T, st *Store, q string, args ...any) {
	t.Helper()
	if _, err := st.writeDB.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func readExplainFixture(t *testing.T, st *Store, id int64, held string, opts ExplainOptions) *ExplainResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := st.Explain(ctx, id, held, opts)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestExplainSimultaneousClaimBlockers(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	short := false
	cfg := &config.Config{
		HostGate: config.HostGateConfig{Mode: "enforce", PrepareRetry: true},
		Hosts:    map[string]config.HostConfig{"linux": {OS: "linux", MaxClaimed: 1}},
		Pools:    map[string]config.PoolConfig{"p": {ShortWindow: &short}},
		Quota:    config.QuotaConfig{GateMode: config.GateModeEnforce},
	}
	st, err := Open(ctx, ":memory:", Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for range config.HostGateRecoveryThreshold {
		observeHostForTest(t, st, "linux", now, true)
	}
	owner := createWorkspaceJob(t, st, "owner", "linux", "/private-sentinel", "refs/heads/private-sentinel", nil)
	owner = requireWorkspaceClaim(t, st, owner.ID)
	queued := createWorkspaceJob(t, st, "queued", "linux", "/private-sentinel", "refs/heads/private-sentinel", nil)
	st.SetRequeueGate(func(context.Context, *Job, string, bool) RequeueGateVerdict {
		t.Error("Explain called the claim Gate callback")
		return RequeueGateVerdict{}
	})
	execExplainFixture(t, st, "UPDATE jobs SET rate_limit_retries=1,pool='p' WHERE id=?", queued.ID)
	execExplainFixture(t, st, "INSERT INTO host_gate_preparations (job_id,failures,repair) VALUES (?,9,1)", queued.ID)
	execExplainFixture(t, st, "UPDATE host_gate SET responded=0,diagnostic='private-sentinel' WHERE host='linux'")
	snap := &quota.Snapshot{Format: quota.FormatV1, GeneratedAt: now, MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
		"p": {MeasuredAt: now, WeeklyRemainingPercent: 0, ShortApplicable: &short},
	}}
	opts := ExplainOptions{Quota: quota.EvalOptions{Now: now, Format: quota.FormatV1, Pools: cfg.Pools}, Snapshot: snap,
		GateMode: config.GateModeEnforce, MaxClaimed: 1}
	out := readExplainFixture(t, st, queued.ID, "", opts)
	expectExplainCodes(t, out.Blockers, "global_capacity", "host_capacity", "host_unreachable", "prepare_review", "quota_exhausted", "workspace_conflict")
	if w := out.Blockers[5]; w.NextAction != "wait_dependency" || *w.Evidence[0].JobID != owner.ID {
		t.Fatalf("workspace = %+v", w)
	}
	raw, err := json.Marshal(out)
	if err != nil || strings.Contains(string(raw), "private-sentinel") || strings.Contains(string(raw), owner.ClaimedBy) {
		t.Fatalf("unexpected diagnostic output: %s (err=%v)", raw, err)
	}

	execExplainFixture(t, st, "UPDATE workspace_holds SET claim_token='older-attempt' WHERE job_id=?", owner.ID)
	execExplainFixture(t, st, "UPDATE host_gate SET isolated=1,observed_at=? WHERE host='linux'", now.Add(-2*config.HostGateTTL).Unix())
	out = readExplainFixture(t, st, queued.ID, "", opts)
	expectExplainCodes(t, out.Blockers, "host_capacity", "host_observation_unknown", "prepare_review", "quota_exhausted", "workspace_conflict")
	if w := out.Blockers[4]; w.NextAction != "operator_review" {
		t.Fatalf("workspace = %+v", w)
	}
}

func TestExplainHeldLifecycleAndHistory(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	parent := hostGateJob(t, st, "parent", "", nil)
	now := time.Now().UTC()
	opts := ExplainOptions{Quota: quota.EvalOptions{Now: now, Pools: map[string]config.PoolConfig{"p": {Unmeasured: true}}},
		GateMode: config.GateModeEnforce, AutoRelease: "enabled", MaxClaimed: 8}
	h, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "held", Pool: "p",
		Payload: CreateJobParams{Title: "held", Pool: "p", ParentID: &parent.ID}})
	if err != nil {
		t.Fatal(err)
	}
	out := readExplainFixture(t, st, 0, h.ID, opts)
	expectExplainCodes(t, out.Blockers)
	expectExplainCodes(t, out.Observations, "held_release_pending", "quota_selected", "quota_unmeasured", "parent_waiting")
	for i := range 21 {
		at := now.Truncate(time.Second)
		if i%2 == 0 {
			at = at.Add(500 * time.Millisecond)
		}
		_, err = st.RecordGateDecision(ctx, GateDecision{HeldID: h.ID, Mode: "enforce", Decision: "unknown", RequestedPool: "private-sentinel",
			Reason: "private-sentinel", DecidedAt: at})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := st.RecordHeldReleaseError(ctx, h.ID, h.Version, "private-sentinel"); err != nil {
		t.Fatal(err)
	}
	h, err = st.GetHeldJob(ctx, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	release, err := st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: h.ID, ExpectedVersion: h.Version, SelectedPool: "p",
		Gate: &GateDecision{Mode: "enforce", Decision: "would_pass", SelectedPool: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	out = readExplainFixture(t, st, 0, h.ID, opts)
	if out.Target.State != "released" || out.ReleasedJob == nil || out.ReleasedJob.Target.ID != release.Job.ID ||
		!out.History.Truncated || len(out.History.GateDecisions) != 20 ||
		len(out.ReleasedJob.History.GateDecisions) != 1 || out.History.ReleaseErrors == nil {
		t.Fatalf("unexpected release diagnostic: %+v", out)
	}
	ids := out.History.GateDecisions
	for i := 1; i < len(ids); i++ {
		if ids[i-1].ID <= ids[i].ID {
			t.Fatal("history not descending by record ID")
		}
	}
	expectExplainCodes(t, out.ReleasedJob.Blockers, "parent_waiting")
	bytes, _ := json.Marshal(out)
	if strings.Contains(string(bytes), "private-sentinel") {
		t.Fatalf("raw storage value in %s", bytes)
	}
}

func TestExplainHeldReleaseConstraints(t *testing.T) {
	for _, tc := range []struct {
		name, mode, loop, parent string
		adopt                    bool
		blocker, unknown         string
	}{
		{"off", "off", "enabled", "done", false, "held_auto_release_disabled", ""},
		{"dry-run", "dry-run", "enabled", "done", false, "held_auto_release_disabled", ""},
		{"standalone", "enforce", "disabled", "done", false, "held_auto_release_disabled", ""},
		{"loop unknown", "enforce", "unknown", "done", false, "", "held_auto_release_unknown"},
		{"missing", "enforce", "enabled", "missing", false, "parent_unknown", ""},
		{"failed", "enforce", "enabled", "failed", false, "parent_terminal", ""},
		{"cancelled", "enforce", "enabled", "cancelled", false, "parent_terminal", ""},
		{"adopt", "enforce", "enabled", "failed", true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := Open(ctx, ":memory:", Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			parent := hostGateJob(t, st, "parent", "", nil).ID
			if tc.parent == "missing" {
				parent += 200
			} else {
				execExplainFixture(t, st, "UPDATE jobs SET status=? WHERE id=?", tc.parent, parent)
			}
			h, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "held", Pool: "p", Payload: CreateJobParams{Title: "held", Pool: "p", ParentID: &parent}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.adopt {
				hostGateJob(t, st, "held", "", nil)
			}
			out := readExplainFixture(t, st, 0, h.ID, ExplainOptions{GateMode: tc.mode, AutoRelease: tc.loop, MaxClaimed: 10,
				Quota: quota.EvalOptions{Format: quota.FormatV1, Pools: map[string]config.PoolConfig{"p": {Unmeasured: true}}}})
			if tc.blocker != "" {
				expectExplainCodes(t, out.Blockers, tc.blocker)
			} else {
				expectExplainCodes(t, out.Blockers)
			}
			if tc.unknown != "" {
				expectExplainCodes(t, out.Unknowns, tc.unknown)
			} else {
				expectExplainCodes(t, out.Unknowns)
			}
		})
	}
}

func TestExplainCurrentClaimAttempts(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	st := hostGateTestStore(t, ":memory:", "enforce", true)
	for range config.HostGateRecoveryThreshold {
		observeHostForTest(t, st, "a", now, true)
	}
	j := hostGateJob(t, st, "claim", "a", nil)
	j = requireWorkspaceClaim(t, st, j.ID)
	opts := ExplainOptions{Quota: quota.EvalOptions{Now: now}, MaxClaimed: 10}
	for _, phase := range []string{"preparing", "intent", "acknowledged"} {
		execExplainFixture(t, st, "UPDATE host_gate_attempts SET phase=? WHERE job_id=?", phase, j.ID)
		out := readExplainFixture(t, st, j.ID, "", opts)
		expectExplainCodes(t, out.Observations, phase)
		expectExplainCodes(t, out.Unknowns)
	}
	next := now.Add(time.Minute)
	execExplainFixture(t, st, `INSERT INTO state_check_runs(job_id,claim_token,generation,prepared_json,next_attempt_at,attempts)
  VALUES (?,'old-token',1,'{}',?,2)`, j.ID, next.Unix())
	out := readExplainFixture(t, st, j.ID, "", opts)
	expectExplainCodes(t, out.Observations, "acknowledged")
	execExplainFixture(t, st, "UPDATE state_check_runs SET claim_token=? WHERE job_id=?", j.ClaimedBy, j.ID)
	execExplainFixture(t, st, "UPDATE host_gate SET responded=0 WHERE host='a'")
	out = readExplainFixture(t, st, j.ID, "", opts)
	expectExplainCodes(t, out.Observations, "acknowledged", "state_check_pending")
	expectExplainCodes(t, out.Unknowns, "execution_unknown")
	if !next.Equal(*out.Observations[1].Evidence[0].NotBefore) {
		t.Fatal("missing next check lower bound")
	}
	execExplainFixture(t, st, "UPDATE host_gate SET responded=1,isolated=1,isolation_epoch=3 WHERE host='a'")
	out = readExplainFixture(t, st, j.ID, "", opts)
	if got := out.Unknowns[0].Evidence[0].Classification; got != "isolation_epoch_mismatch" {
		t.Fatalf("classification=%s", got)
	}
}

func TestExplainReleaseConcurrentSnapshot(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "explain.db"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	opts := ExplainOptions{Quota: quota.EvalOptions{Pools: map[string]config.PoolConfig{"p": {Unmeasured: true}}},
		GateMode: "enforce", AutoRelease: "enabled", MaxClaimed: 10}
	for i := range 10 {
		h, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: fmt.Sprintf("hold-%d", i), Pool: "p", Payload: CreateJobParams{Title: "held", Pool: "p"}})
		if err != nil {
			t.Fatal(err)
		}
		var wait sync.WaitGroup
		wait.Add(1)
		go func() {
			defer wait.Done()
			if _, err := st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: h.ID, ExpectedVersion: h.Version, SelectedPool: "p",
				Gate: &GateDecision{Mode: "enforce", Decision: "would_pass", SelectedPool: "p"}}); err != nil {
				t.Error(err)
			}
		}()
		out, readErr := st.Explain(ctx, 0, h.ID, opts)
		wait.Wait()
		if readErr != nil {
			t.Fatal(readErr)
		}
		switch out.Target.State {
		case "held":
			if out.ReleasedJob != nil || len(out.History.GateDecisions) != 0 {
				t.Fatalf("mixed active snapshot: %+v", out)
			}
		case "released":
			if out.ReleasedJob == nil || len(out.History.GateDecisions) != 1 || len(out.ReleasedJob.History.GateDecisions) != 1 {
				t.Fatalf("mixed released snapshot: %+v", out)
			}
		default:
			t.Fatalf("unexpected state: %s", out.Target.State)
		}
	}
}

func dumpExplainTables(t *testing.T, st *Store) map[string][]string {
	t.Helper()
	out := make(map[string][]string)
	for _, table := range []string{"jobs", "held_jobs", "pool_cooldowns", "gate_decisions", "host_gate_attempts",
		"host_gate_preparations", "workspace_holds", "chain_runs", "chain_steps", "signal_outbox"} {
		rows, err := st.readDB.Query("SELECT * FROM " + table + " ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		for rows.Next() {
			data := make([]sql.NullString, len(cols))
			dest := make([]any, len(cols))
			for i := range dest {
				dest[i] = &data[i]
			}
			if err = rows.Scan(dest...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			out[table] = append(out[table], fmt.Sprint(data))
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestExplainSavedCooldownAndFailover(t *testing.T) {
	ctx := context.Background()
	yes, no := true, false
	cfg := &config.Config{Quota: config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &yes}},
		Pools: map[string]config.PoolConfig{"p": {ShortWindow: &no}, "q": {ShortWindow: &no}}}
	st, err := Open(ctx, ":memory:", Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	j, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "requeued", Title: "requeued", Pool: "p", AltPools: []string{"q"}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	then := now.Add(-time.Minute)
	later := now.Add(time.Minute)
	execExplainFixture(t, st, "INSERT INTO pool_cooldowns(pool,active_until,triggered_at,updated_at) VALUES ('p',?,?,?)", formatTime(later), formatTime(then), formatTime(then))
	execExplainFixture(t, st, "UPDATE jobs SET rate_limit_retries=1,retry_after=? WHERE id=?", formatTime(later), j.ID)
	opts := ExplainOptions{Quota: quota.EvalOptions{Now: now, Format: quota.FormatV1, Pools: cfg.Pools}, GateMode: "enforce", MaxClaimed: 10,
		Snapshot: &quota.Snapshot{Format: quota.FormatV1, GeneratedAt: now, MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
			"p": {MeasuredAt: now, WeeklyRemainingPercent: 90, ShortApplicable: &no},
			"q": {MeasuredAt: now, WeeklyRemainingPercent: 80, ShortApplicable: &no},
		}}}
	out := readExplainFixture(t, st, j.ID, "", opts)
	expectExplainCodes(t, out.Blockers, "quota_cooldown", "requeue_gate_unavailable", "retry_after")
	st.SetRequeueGate(func(context.Context, *Job, string, bool) RequeueGateVerdict {
		t.Error("write-mode Gate callback invoked")
		return RequeueGateVerdict{}
	})
	before := dumpExplainTables(t, st)
	for range 2 {
		out = readExplainFixture(t, st, j.ID, "", opts)
		expectExplainCodes(t, out.Blockers)
		expectExplainCodes(t, out.Observations, "quota_cooldown", "quota_selected", "quota_snapshot_recovered")
		if selected := out.Observations[1].Evidence[0].Label; selected == nil || *selected != "q" {
			t.Fatalf("selected pool=%v", selected)
		}
	}
	if after := dumpExplainTables(t, st); !reflect.DeepEqual(after, before) {
		t.Fatal("Explain changed persisted state")
	}
	execExplainFixture(t, st, "UPDATE jobs SET alt_pools='[]' WHERE id=?", j.ID)
	out = readExplainFixture(t, st, j.ID, "", opts)
	expectExplainCodes(t, out.Blockers, "quota_cooldown")
	expectExplainCodes(t, out.Observations, "quota_snapshot_recovered")
}

func TestExplainHostClassificationBoundaries(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name, mode     string
		prep, isolated bool
		successes      int
		observed       time.Time
		block, obs     []string
	}{
		{"backoff only", "enforce", true, false, 2, now, []string{"prepare_backoff"}, nil},
		{"backoff plus recovery", "enforce", true, false, 1, now, []string{"host_recovering", "prepare_backoff"}, nil},
		{"unapplied preparation limit", "enforce", false, true, 2, now, []string{"host_recovering"}, nil},
		{"report only and independent backoff", "report-only", true, false, 1, now, []string{"prepare_backoff"}, []string{"host_recovering"}},
		{"TTL inclusive", "enforce", true, false, 2, now.Add(-config.HostGateTTL), []string{"prepare_backoff"}, nil},
		{"TTL stale", "enforce", true, false, 2, now.Add(-config.HostGateTTL - time.Second), []string{"host_observation_unknown", "prepare_backoff"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := hostGateTestStore(t, ":memory:", tc.mode, tc.prep)
			j := hostGateJob(t, st, "queued", "a", nil)
			execExplainFixture(t, st, `UPDATE host_gate SET observed_at=?,responded=1,successes=?,isolated=?,backoff_at=?,backoff_until=?
    WHERE host='a'`, tc.observed.Unix(), tc.successes, tc.isolated, now.Add(-time.Second).Unix(), now.Add(time.Minute).Unix())
			out := readExplainFixture(t, st, j.ID, "", ExplainOptions{Quota: quota.EvalOptions{Now: now}, MaxClaimed: 10})
			expectExplainCodes(t, out.Blockers, tc.block...)
			expectExplainCodes(t, out.Observations, tc.obs...)
		})
	}
}

func TestExplainQuotaUnknownPlacement(t *testing.T) {
	for _, tc := range []struct {
		name, format        string
		stale, release, alt bool
		dst                 string
	}{
		{"v1 claim missing", quota.FormatV1, false, false, false, "blockers"},
		{"legacy claim missing", quota.FormatLegacy, false, false, false, "unknowns"},
		{"legacy claim stale", quota.FormatLegacy, true, false, false, "blockers"},
		{"legacy release missing", quota.FormatLegacy, false, true, false, "blockers"},
		{"legacy alt bypass", quota.FormatLegacy, false, true, true, "unknowns"},
		{"v1 measured alt passes", quota.FormatV1, false, true, true, "unknowns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			no := false
			pools := map[string]config.PoolConfig{"p": {ShortWindow: &no}, "q": {ShortWindow: &no, Unmeasured: tc.format == quota.FormatLegacy}}
			cfg := &config.Config{Quota: config.QuotaConfig{GateMode: config.GateModeEnforce}, Pools: pools}
			st, err := Open(ctx, ":memory:", Options{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			opts := ExplainOptions{Quota: quota.EvalOptions{Now: now, Format: tc.format, Pools: pools}, GateMode: "enforce", MaxClaimed: 10, AutoRelease: "enabled"}
			if tc.stale || (tc.alt && tc.format == quota.FormatV1) {
				opts.Snapshot = &quota.Snapshot{Format: tc.format, GeneratedAt: now, MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
					"q": {MeasuredAt: now, WeeklyRemainingPercent: 90, ShortApplicable: &no},
				}}
				if tc.stale {
					opts.Snapshot.MeasuredAt = now.Add(-2 * quota.DefaultStaleAfter)
				}
			}
			var alts []string
			if tc.alt {
				alts = []string{"q"}
			}
			var out *ExplainResult
			if tc.release {
				h, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "held", Pool: "p", AltPools: alts, Payload: CreateJobParams{Title: "held", Pool: "p"}})
				if err != nil {
					t.Fatal(err)
				}
				out = readExplainFixture(t, st, 0, h.ID, opts)
			} else {
				j := hostGateJob(t, st, "queued", "", nil)
				execExplainFixture(t, st, "UPDATE jobs SET rate_limit_retries=1 WHERE id=?", j.ID)
				st.SetRequeueGate(func(context.Context, *Job, string, bool) RequeueGateVerdict {
					t.Error("unexpected Gate callback")
					return RequeueGateVerdict{}
				})
				out = readExplainFixture(t, st, j.ID, "", opts)
			}
			for dst, reasons := range map[string][]ExplainReason{"blockers": out.Blockers, "unknowns": out.Unknowns, "observations": out.Observations} {
				count := 0
				for _, r := range reasons {
					if r.Code == "quota_unknown" {
						count++
					}
				}
				if (dst == tc.dst && count != 1) || (dst != tc.dst && count != 0) {
					t.Fatalf("%s quota_unknown count=%d, want in %s; %+v", dst, count, tc.dst, out)
				}
			}
		})
	}
}

func TestExplainChainOutcomeAndHeldOwnership(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const ts = "2026-12-05T00:00:00Z"
	const source = "e44dcf81-4c64-49f0-a5ef-6db31fc03ca0"
	const resumed = "6037045b-3c51-4a8b-aec3-ea70f6989102"
	for _, id := range []string{source, resumed} {
		execExplainFixture(t, st, `INSERT INTO chain_runs
   (id,request_id,owner,title,definition_json,definition_hash,definition_version,status,current_seq,
    revision,round,max_rounds,max_steps,created_at,updated_at)
   VALUES (?,?,'owner','private-sentinel','{}','hash',2,'running',2,1,2,2,8,?,?)`, id, id, ts, ts)
	}
	j := hostGateJob(t, st, "old-step", "", nil)
	h, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "held", Pool: "p", Payload: CreateJobParams{Title: "held", Pool: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	execExplainFixture(t, st, "UPDATE jobs SET chain_run_id=?,chain_seq=1 WHERE id=?", source, j.ID)
	execExplainFixture(t, st, "UPDATE held_jobs SET chain_run_id=?,chain_seq=2 WHERE id=?", source, h.ID)
	execExplainFixture(t, st, `INSERT INTO chain_steps(run_id,seq,step,round,request_id,job_id,created_at)
  VALUES (?,1,'implement',1,'old-step',?,?)`, source, j.ID, ts)
	execExplainFixture(t, st, `INSERT INTO chain_steps(run_id,seq,step,round,request_id,held_id,created_at)
  VALUES (?,2,'review',2,'held',?,?)`, source, h.ID, ts)
	opts := ExplainOptions{Quota: quota.EvalOptions{Pools: map[string]config.PoolConfig{"p": {Unmeasured: true}}},
		GateMode: "enforce", AutoRelease: "enabled", MaxClaimed: 5}
	out := readExplainFixture(t, st, j.ID, "", opts)
	if !out.Chain.PastStep || out.Chain.Outcome != "running" || out.Chain.Decision != nil {
		t.Fatalf("chain=%+v", out.Chain)
	}
	out = readExplainFixture(t, st, 0, h.ID, opts)
	if out.Chain.PastStep {
		t.Fatalf("chain=%+v", out.Chain)
	}
	expectExplainCodes(t, out.Blockers)
	execExplainFixture(t, st, `UPDATE chain_runs SET status='stopped',stop_reason=?,stop_detail='private-sentinel' WHERE id=?`, ChainStopMaxRoundsExceeded, source)
	out = readExplainFixture(t, st, 0, h.ID, opts)
	expectExplainCodes(t, out.Blockers, "chain_not_running")
	if out.Chain.Outcome != "decision_required" || *out.Chain.Decision != "pending" {
		t.Fatalf("chain=%+v", out.Chain)
	}
	execExplainFixture(t, st, `INSERT INTO chain_resume_provenance(run_id,source_run_id,source_stopped_seq,source_stopped_step,
  source_stop_reason,checkpoint_seq,checkpoint_step,entry_step,entry_reason,verified_at)
  VALUES (?,?,2,'review','max_rounds_exceeded',1,'implement','review','test',?)`, resumed, source, ts)
	out = readExplainFixture(t, st, j.ID, "", opts)
	if out.Chain.Outcome != "decision_required" || *out.Chain.Decision != "resumed" {
		t.Fatalf("chain=%+v", out.Chain)
	}
	expectExplainCodes(t, out.Blockers)
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "private-sentinel") {
		t.Fatalf("raw chain details in %s", raw)
	}
	execExplainFixture(t, st, "UPDATE chain_runs SET status='running',current_seq=1 WHERE id=?", source)
	out = readExplainFixture(t, st, 0, h.ID, opts)
	expectExplainCodes(t, out.Blockers, "chain_link_unknown")
}

func TestExplainSelectedPoolProbeAndRetryBoundary(t *testing.T) {
	ctx := context.Background()
	yes, no := true, false
	cfg := &config.Config{Quota: config.QuotaConfig{GateMode: "enforce", Cooldown: config.CooldownConfig{Enabled: &yes}},
		Pools: map[string]config.PoolConfig{"p": {ShortWindow: &no}, "q": {ShortWindow: &no}, "r": {ShortWindow: &no}}}
	st, err := Open(ctx, ":memory:", Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	q, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "probe", Title: "probe", Pool: "q"})
	if err != nil {
		t.Fatal(err)
	}
	q = hostGateClaim(t, st, q.ID, 10)
	now := time.Now().UTC()
	earlier := now.Add(-time.Minute)
	next := now.Add(time.Minute)
	for pool, until := range map[string]time.Time{"p": next, "q": now} {
		execExplainFixture(t, st, "INSERT INTO pool_cooldowns(pool,active_until,triggered_at,updated_at) VALUES (?,?,?,?)",
			pool, formatTime(until), formatTime(earlier), formatTime(earlier))
	}
	j, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "waiting", Title: "waiting", Pool: "p", AltPools: []string{"q", "r"}})
	if err != nil {
		t.Fatal(err)
	}
	execExplainFixture(t, st, "UPDATE jobs SET rate_limit_retries=1,retry_after=? WHERE id=?", formatTime(next), j.ID)
	st.SetRequeueGate(func(context.Context, *Job, string, bool) RequeueGateVerdict {
		return RequeueGateVerdict{Allow: true, SelectedPool: "q"}
	})
	opts := ExplainOptions{Quota: quota.EvalOptions{Now: now, Format: quota.FormatV1, Pools: cfg.Pools}, GateMode: "enforce", MaxClaimed: 10,
		Snapshot: &quota.Snapshot{Format: quota.FormatV1, GeneratedAt: now, MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
			"p": {MeasuredAt: now, WeeklyRemainingPercent: 90, ShortApplicable: &no},
			"q": {MeasuredAt: now, WeeklyRemainingPercent: 80, ShortApplicable: &no, WeeklyResetAt: &next},
			"r": {MeasuredAt: now, WeeklyRemainingPercent: 70, ShortApplicable: &no},
		}}}
	out := readExplainFixture(t, st, j.ID, "", opts)
	expectExplainCodes(t, out.Blockers, "quota_probe_pending")
	if label := out.Blockers[0].Evidence[0].Label; label == nil || *label != "q" {
		t.Fatalf("probe pool=%v", label)
	}
	if _, ok, err := st.ClaimByID(ctx, j.ID, 10); err != nil || ok {
		t.Fatalf("occupied probe claim ok=%v err=%v", ok, err)
	}
	if _, err := st.Complete(ctx, q.ID, q.ClaimedBy, "ok"); err != nil {
		t.Fatal(err)
	}
	out = readExplainFixture(t, st, j.ID, "", opts)
	expectExplainCodes(t, out.Blockers)
	claimed := hostGateClaim(t, st, j.ID, 10)
	if claimed.Pool != "q" {
		t.Fatalf("expected claim via q, got %s", claimed.Pool)
	}

	plain := hostGateJob(t, st, "retry boundary", "", nil)
	execExplainFixture(t, st, "UPDATE jobs SET retry_after=?, pool='r' WHERE id=?", formatTime(now), plain.ID)
	out = readExplainFixture(t, st, plain.ID, "", opts)
	expectExplainCodes(t, out.Blockers)
	opts.Quota.Now = now.Add(-time.Nanosecond)
	out = readExplainFixture(t, st, plain.ID, "", opts)
	expectExplainCodes(t, out.Blockers, "retry_after")
}

func TestExplainCancelledHeldAndMissingReleasedJob(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, ":memory:", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "held", Pool: "p", Payload: CreateJobParams{Title: "held", Pool: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.CancelHeldJob(ctx, h.ID, "private-sentinel"); err != nil {
		t.Fatal(err)
	}
	opts := ExplainOptions{MaxClaimed: 10}
	out := readExplainFixture(t, st, 0, h.ID, opts)
	if out.Target.State != "cancelled" || out.Target.Stage != "terminal" || out.ReleasedJob != nil {
		t.Fatalf("target=%+v", out.Target)
	}
	expectExplainCodes(t, out.Observations, "held_cancelled")
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "private-sentinel") {
		t.Fatalf("cancel reason leaked: %s", raw)
	}
	execExplainFixture(t, st, "UPDATE held_jobs SET status='released' WHERE id=?", h.ID)
	out = readExplainFixture(t, st, 0, h.ID, opts)
	if out.Target.ReleasedJobID != nil || out.ReleasedJob != nil {
		t.Fatalf("unexpected released link: %+v", out)
	}
	expectExplainCodes(t, out.Unknowns, "released_job_unknown")
}

func TestExplainWaitingParent(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		status                          Status
		blocker, unknown, action, state string
	}{
		{"pending", StatusQueued, "parent_waiting", "", "wait_dependency", "queued"},
		{"done", StatusDone, "", "parent_unknown", "operator_review", "done"},
		{"failed", StatusFailed, "parent_terminal", "", "operator_review", "failed"},
		{"cancelled", StatusCancelled, "parent_terminal", "", "operator_review", "cancelled"},
		{"missing", "", "", "parent_unknown", "unknown", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(context.Background(), ":memory:", Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			parent := hostGateJob(t, st, "parent", "", nil)
			child := hostGateJob(t, st, "child", "", &parent.ID)
			parentID := parent.ID
			now := time.Now().UTC()
			if tc.status == "" {
				parentID += 200
				execExplainFixture(t, st, "PRAGMA foreign_keys = OFF")
				execExplainFixture(t, st, "UPDATE jobs SET parent_id=? WHERE id=?", parentID, child.ID)
				execExplainFixture(t, st, "PRAGMA foreign_keys = ON")
			} else {
				execExplainFixture(t, st, "UPDATE jobs SET status=?, updated_at=? WHERE id=?", tc.status, formatTime(now), parentID)
			}
			out := readExplainFixture(t, st, child.ID, "", ExplainOptions{MaxClaimed: 10, Quota: quota.EvalOptions{Now: now}})
			if out.Target.State != "waiting" {
				t.Fatalf("state=%q, want waiting", out.Target.State)
			}
			reasons := out.Blockers
			if tc.blocker != "" {
				expectExplainCodes(t, out.Blockers, tc.blocker)
				expectExplainCodes(t, out.Unknowns)
			} else {
				expectExplainCodes(t, out.Blockers)
				expectExplainCodes(t, out.Unknowns, tc.unknown)
				reasons = out.Unknowns
			}
			expectExplainCodes(t, out.Observations)
			reason := reasons[0]
			e := reason.Evidence[0]
			wantAt := explainTime(now)
			if tc.status == "" {
				wantAt = nil
			}
			if reason.Stage != "lifecycle" || reason.NextAction != tc.action || e.Source != "jobs" ||
				e.JobID == nil || *e.JobID != parentID || e.State != tc.state || !reflect.DeepEqual(e.ObservedAt, wantAt) {
				t.Fatalf("unexpected parent reason: %+v", reason)
			}
		})
	}
}

func TestExplainUnknownPoolWithSavedCooldown(t *testing.T) {
	for _, tc := range []struct {
		name             string
		configured, pass bool
	}{
		{"configured failover", true, true},
		{"removed failover", false, true},
		{"removed rejected", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			then, later := now.Add(-time.Minute), now.Add(time.Minute)
			yes, no := true, false
			pools := map[string]config.PoolConfig{"q": {ShortWindow: &no}}
			if tc.configured {
				pools["p"] = config.PoolConfig{ShortWindow: &no}
			}
			// Keep the saved row enabled in the store while varying the Explain pool definitions.
			cfg := &config.Config{Quota: config.QuotaConfig{GateMode: config.GateModeEnforce, Cooldown: config.CooldownConfig{Enabled: &yes}},
				Pools: map[string]config.PoolConfig{"p": {ShortWindow: &no}, "q": {ShortWindow: &no}}}
			st, err := Open(ctx, ":memory:", Options{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			h, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "held", Pool: "p", AltPools: []string{"q"},
				Payload: CreateJobParams{Title: "held", Pool: "p"}})
			if err != nil {
				t.Fatal(err)
			}
			execExplainFixture(t, st, "INSERT INTO pool_cooldowns(pool,active_until,triggered_at,updated_at) VALUES ('p',?,?,?)", formatTime(later), formatTime(then), formatTime(then))
			snap := &quota.Snapshot{Format: quota.FormatV1, GeneratedAt: now, MeasuredAt: now}
			if tc.pass {
				snap.Pools = map[string]quota.PoolSnapshot{"q": {MeasuredAt: now, WeeklyRemainingPercent: 90, ShortApplicable: &no}}
			}
			out := readExplainFixture(t, st, 0, h.ID, ExplainOptions{Quota: quota.EvalOptions{Now: now, Format: quota.FormatV1, Pools: pools},
				Snapshot: snap, GateMode: "enforce", AutoRelease: "enabled", MaxClaimed: 10})
			reasons, action := out.Observations, "none"
			if tc.pass {
				expectExplainCodes(t, out.Blockers)
				expectExplainCodes(t, out.Unknowns, "quota_unknown")
				expectExplainCodes(t, out.Observations, "held_release_pending", "quota_cooldown", "quota_selected")
			} else {
				expectExplainCodes(t, out.Unknowns)
				expectExplainCodes(t, out.Observations)
				expectExplainCodes(t, out.Blockers, "quota_cooldown", "quota_unknown")
				if len(out.Blockers[1].Evidence) != 2 {
					t.Fatalf("expected unknown evidence for both candidates: %+v", out.Blockers[1])
				}
				reasons, action = out.Blockers, "wait_dependency"
			}
			for _, reason := range reasons {
				if reason.Code != "quota_cooldown" {
					continue
				}
				e := reason.Evidence[0]
				if reason.NextAction != action || e.Source != "pool_cooldowns" || e.State != string(quota.PoolCooldown) ||
					e.CandidateIndex == nil || *e.CandidateIndex != 0 || !reflect.DeepEqual(e.ObservedAt, explainTime(then)) ||
					!reflect.DeepEqual(e.NotBefore, explainTime(later)) {
					t.Fatalf("unexpected cooldown reason: %+v", reason)
				}
				if tc.configured {
					if e.Label == nil || *e.Label != "p" || e.Classification != "" {
						t.Fatalf("unexpected configured pool evidence: %+v", e)
					}
				} else if e.Label != nil || e.Classification != "pool_not_configured" {
					t.Fatalf("unexpected removed pool evidence: %+v", e)
				}
			}
		})
	}
}
