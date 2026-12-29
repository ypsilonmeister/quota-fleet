package admission

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func testSnapshot(now time.Time, codexPct, claudePct int) *quota.Snapshot {
	wReset := now.Add(72 * time.Hour)
	sReset := now.Add(4 * time.Hour)
	return &quota.Snapshot{
		Format:      quota.FormatV1,
		GeneratedAt: now,
		MeasuredAt:  now,
		Pools: map[string]quota.PoolSnapshot{
			"codex": {
				Status:                 "ok",
				WeeklyRemainingPercent: codexPct,
				WeeklyResetAt:          &wReset,
				ShortRemainingPercent:  &codexPct,
				ShortResetAt:           &sReset,
				MeasuredAt:             now,
			},
			"claude": {
				Status:                 "ok",
				WeeklyRemainingPercent: claudePct,
				WeeklyResetAt:          &wReset,
				ShortRemainingPercent:  &claudePct,
				ShortResetAt:           &sReset,
				MeasuredAt:             now,
			},
		},
	}
}

func testPools() map[string]config.PoolConfig {
	return map[string]config.PoolConfig{
		"codex":  {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
		"claude": {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
	}
}

func TestDecidePureParityWithLiveAdmission(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	snap := testSnapshot(now, 80, 60)
	pools := testPools()
	enabled := true
	pace := config.PaceConfig{Mode: "shadow"}
	cfg := &config.Config{
		Pools: pools,
		Quota: config.QuotaConfig{
			GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
		},
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "fleet.db"), store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	adm := New(Options{
		Store:        st,
		GateMode:     config.GateModeEnforce,
		SelectorMode: config.SelectorModeApply,
		Pace:         pace,
		Pools:        pools,
		StaleAfter:   45 * time.Minute,
		UsageFormat:  quota.FormatV1,
		Now:          func() time.Time { return now },
		LoadSnapshot: func() (*quota.Snapshot, error) { return snap, nil },
		GetJob:       st.GetJob,
	})

	req := Request{
		Role:   "implement",
		Weight: "standard",
		Params: store.CreateJobParams{
			Agent:     "codex",
			Model:     "gpt-6.2-sol",
			Pool:      "codex",
			AltPools:  []string{"claude"},
			SessionID: "sess-1",
		},
	}

	live := adm.Decide(context.Background(), req)
	pure := DecidePure(DecideInput{
		Policy:           adm.Policy(),
		Now:              now,
		Request:          req,
		Snapshot:         snap,
		SelectorPaceLoad: map[string]int{"codex": 5, "claude": 0},
		GatePaceLoad:     map[string]int{"codex": 5, "claude": 0},
	})

	if pure.Decision.Kind != live.Kind {
		t.Fatalf("kind mismatch: pure=%s live=%s", pure.Decision.Kind, live.Kind)
	}
	if pure.Decision.Params.Pool != live.Params.Pool {
		t.Fatalf("pool mismatch: pure=%s live=%s", pure.Decision.Params.Pool, live.Params.Pool)
	}
	if pure.Decision.Gate == nil || live.Gate == nil {
		t.Fatalf("expected non-nil gate records: pure=%v live=%v", pure.Decision.Gate, live.Gate)
	}
	if pure.Decision.Gate.Decision != live.Gate.Decision {
		t.Fatalf("gate decision mismatch: pure=%s live=%s", pure.Decision.Gate.Decision, live.Gate.Decision)
	}
	if pure.Decision.Gate.SelectedPool != live.Gate.SelectedPool {
		t.Fatalf("selected pool mismatch: pure=%s live=%s", pure.Decision.Gate.SelectedPool, live.Gate.SelectedPool)
	}
	if pure.PaceRanking == nil {
		t.Fatalf("expected Gate PaceRanking to run even when session_id is set")
	}
}

func TestDecidePureRecoverableCooldownDoesNotWrite(t *testing.T) {
	ctx := context.Background()
	enabled := true
	pools := testPools()
	cfg := &config.Config{
		Pools: pools,
		Quota: config.QuotaConfig{
			GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &enabled},
		},
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "fleet.db"), store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "trigger", Title: "trigger", Pool: "codex"}); err != nil {
		t.Fatal(err)
	}
	j, ok, err := st.Claim(ctx, 1)
	if err != nil || !ok {
		t.Fatalf("claim failed: ok=%t err=%v", ok, err)
	}
	if _, err := st.FailWithCooldown(ctx, j.ID, j.ClaimedBy, "failed", "failed", "quota"); err != nil {
		t.Fatal(err)
	}

	// Snapshot measured strictly after cooldown triggered_at with healthy quota => SnapshotRecovered.
	future := time.Now().UTC().Add(2 * time.Minute)
	snap := testSnapshot(future, 80, 60)

	evalOpts := quota.EvalOptions{Now: future, StaleAfter: 45 * time.Minute, Pools: pools, Format: quota.FormatV1}
	if err := st.ReadCooldowns(ctx, &evalOpts); err != nil {
		t.Fatal(err)
	}
	if len(evalOpts.Cooldowns) != 1 {
		t.Fatalf("expected 1 active cooldown, got %d", len(evalOpts.Cooldowns))
	}

	policy := Policy{
		GateMode:     config.GateModeEnforce,
		SelectorMode: config.SelectorModeOff,
		UsageFormat:  quota.FormatV1,
		StaleAfter:   45 * time.Minute,
		Pools:        pools,
	}
	pure := DecidePure(DecideInput{
		Policy:           policy,
		Now:              future,
		Request:          Request{Params: store.CreateJobParams{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"}},
		Snapshot:         snap,
		Cooldowns:        evalOpts.Cooldowns,
		PreserveCooldown: false,
	})
	if pure.Decision.Kind != KindCreate {
		t.Fatalf("expected KindCreate with in-memory recovery, got %s (hold=%s)", pure.Decision.Kind, pure.Decision.HoldReason)
	}
	if len(pure.RecoveredCooldownPools) != 1 || pure.RecoveredCooldownPools[0] != "codex" {
		t.Fatalf("expected recovered cooldown [codex], got %v", pure.RecoveredCooldownPools)
	}

	// Verify pool_cooldowns was NOT cleared in DB.
	var after quota.EvalOptions
	if err := st.ReadCooldowns(ctx, &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Cooldowns) != 1 {
		t.Fatalf("expected DB cooldown to remain untouched, got %d", len(after.Cooldowns))
	}

	// With PreserveCooldown: true (used for facts.pools), the pool stays held.
	preserved := DecidePure(DecideInput{
		Policy:           policy,
		Now:              future,
		Request:          Request{Params: store.CreateJobParams{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"}},
		Snapshot:         snap,
		Cooldowns:        evalOpts.Cooldowns,
		PreserveCooldown: true,
	})
	if preserved.Decision.Kind != KindHold {
		t.Fatalf("expected KindHold when PreserveCooldown=true, got %s", preserved.Decision.Kind)
	}
}

func TestDecidePureReviewLineageAndModes(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	snap := testSnapshot(now, 80, 60)
	pools := testPools()
	parentID := int64(1)
	waitingParent := &store.Job{
		ID:     parentID,
		Status: store.StatusWaiting,
		Agent:  "codex",
		Model:  "gpt-6.2-sol",
		Host:   "local",
	}
	checkFn := func(j *store.Job) error {
		if j.Agent == "codex" {
			return errors.New("template does not pin model")
		}
		return nil
	}

	// Apply mode with review of waiting parent whose template does not pin model -> reject.
	applyOut := DecidePure(DecideInput{
		Policy: Policy{
			GateMode:     config.GateModeOff,
			SelectorMode: config.SelectorModeApply,
			UsageFormat:  quota.FormatV1,
			Pools:        pools,
		},
		Now:              now,
		Parent:           waitingParent,
		Snapshot:         snap,
		CheckModelLaunch: checkFn,
		Request: Request{
			Role: "review",
			Params: store.CreateJobParams{
				Agent:    "claude",
				Model:    "claude-sonnet-4-6",
				Host:     "local",
				ParentID: &parentID,
			},
		},
	})
	if applyOut.Decision.Kind != KindReject {
		t.Fatalf("expected apply review with unpinned waiting parent to reject, got %s", applyOut.Decision.Kind)
	}

	// Record and off modes skip review parent lookup when ReviewOf is nil.
	for _, mode := range []string{config.SelectorModeRecord, config.SelectorModeOff} {
		out := DecidePure(DecideInput{
			Policy: Policy{
				GateMode:     config.GateModeOff,
				SelectorMode: mode,
				UsageFormat:  quota.FormatV1,
				Pools:        pools,
			},
			Now:              now,
			Parent:           waitingParent,
			Snapshot:         snap,
			CheckModelLaunch: checkFn,
			Request: Request{
				Role: "review",
				Params: store.CreateJobParams{
					Agent:    "claude",
					Model:    "claude-sonnet-4-6",
					Host:     "local",
					ParentID: &parentID,
				},
			},
		})
		if out.Decision.Kind != KindCreate {
			t.Fatalf("mode=%s expected create when parent lookup skipped, got %s (%v)", mode, out.Decision.Kind, out.Decision.Reject)
		}
		if out.ParentUsed {
			t.Fatalf("mode=%s expected ParentUsed=false", mode)
		}
	}
}

func TestDecidePureCooldownRecoveryScopingAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 10, 0, 0, time.UTC)
	snap := testSnapshot(now, 80, 60)
	pools := testPools()
	policy := Policy{
		GateMode:     config.GateModeEnforce,
		SelectorMode: config.SelectorModeApply,
		UsageFormat:  quota.FormatV1,
		StaleAfter:   45 * time.Minute,
		Pools:        pools,
	}

	activeCD := map[string]quota.CooldownState{
		"codex": {
			Pool:        "codex",
			TriggeredAt: now.Add(-5 * time.Minute),
			ActiveUntil: now.Add(10 * time.Minute),
		},
	}

	// Unrelated claude-only candidate must not receive codex cooldown recovery uncertainty.
	claudeOut := DecidePure(DecideInput{
		Policy:    policy,
		Now:       now,
		Snapshot:  snap,
		Cooldowns: activeCD,
		Request: Request{
			Params: store.CreateJobParams{
				Agent: "claude",
				Model: "claude-sonnet-5-5",
				Pool:  "claude",
			},
		},
	})
	if claudeOut.Decision.Kind != KindCreate {
		t.Fatalf("expected claude create, got %s", claudeOut.Decision.Kind)
	}
	if len(claudeOut.RecoveredCooldownPools) != 0 {
		t.Fatalf("expected no recovered cooldown pools for unrelated claude candidate, got %v", claudeOut.RecoveredCooldownPools)
	}

	// Affected codex-only candidate must report codex.
	codexOut := DecidePure(DecideInput{
		Policy:    policy,
		Now:       now,
		Snapshot:  snap,
		Cooldowns: activeCD,
		Request: Request{
			Params: store.CreateJobParams{
				Agent: "codex",
				Model: "gpt-6.2-sol",
				Pool:  "codex",
			},
		},
	})
	if codexOut.Decision.Kind != KindCreate {
		t.Fatalf("expected codex create, got %s", codexOut.Decision.Kind)
	}
	if len(codexOut.RecoveredCooldownPools) != 1 || codexOut.RecoveredCooldownPools[0] != "codex" {
		t.Fatalf("expected recovered cooldown [codex] for codex candidate, got %v", codexOut.RecoveredCooldownPools)
	}

	// Selector-driven candidate consulting codex must report codex.
	selOut := DecidePure(DecideInput{
		Policy:    policy,
		Now:       now,
		Snapshot:  snap,
		Cooldowns: activeCD,
		Request:   Request{Role: "implement", Weight: "standard"},
	})
	if selOut.Decision.Kind != KindCreate {
		t.Fatalf("expected selector create, got %s", selOut.Decision.Kind)
	}
	if len(selOut.RecoveredCooldownPools) != 1 || selOut.RecoveredCooldownPools[0] != "codex" {
		t.Fatalf("expected recovered cooldown [codex] for selector-driven candidate, got %v", selOut.RecoveredCooldownPools)
	}

	// Rejected candidate (unknown pool) before selector/gate must report no recovered cooldowns.
	rejOut := DecidePure(DecideInput{
		Policy:    policy,
		Now:       now,
		Snapshot:  snap,
		Cooldowns: activeCD,
		Request:   Request{Params: store.CreateJobParams{Pool: "unknown-pool"}},
	})
	if rejOut.Decision.Kind != KindReject {
		t.Fatalf("expected reject, got %s", rejOut.Decision.Kind)
	}
	if len(rejOut.RecoveredCooldownPools) != 0 {
		t.Fatalf("expected no recovered cooldown pools on pre-validation reject, got %v", rejOut.RecoveredCooldownPools)
	}

	// Expired uncleared cooldown (ClearedAt == nil, ActiveUntil <= now) must NOT qualify as pending recovery.
	expiredCD := map[string]quota.CooldownState{
		"codex": {
			Pool:        "codex",
			TriggeredAt: now.Add(-20 * time.Minute),
			ActiveUntil: now.Add(-1 * time.Minute),
		},
	}
	if got := RecoveredCooldownPools(policy, now, snap, nil, expiredCD); len(got) != 0 {
		t.Fatalf("expected expired cooldown not to qualify as recovered, got %v", got)
	}
	expOut := DecidePure(DecideInput{
		Policy:    policy,
		Now:       now,
		Snapshot:  snap,
		Cooldowns: expiredCD,
		Request: Request{
			Params: store.CreateJobParams{
				Agent: "codex",
				Model: "gpt-6.2-sol",
				Pool:  "codex",
			},
		},
	})
	if len(expOut.RecoveredCooldownPools) != 0 {
		t.Fatalf("expected no recovered cooldown pools for expired row, got %v", expOut.RecoveredCooldownPools)
	}
}

func TestSelectPureRecordsReviewTarget(t *testing.T) {
	params := store.CreateJobParams{Agent: "codex", Model: "gpt-x"}
	req := Request{Params: params, Role: "review",
		ReviewOf: &store.Job{ID: 7, Agent: "claude", Model: "m", LaunchedModel: "m", Status: store.StatusDone}}
	if _, _, err := SelectPure(DecideInput{Request: req, Now: time.Now()}, &params); err != nil {
		t.Fatal(err)
	}
	if got := params.AdmissionRequest; got == nil || got.ReviewOfJobID != 7 || got.Role != "review" {
		t.Fatalf("admission_request = %+v", got)
	}
}

func TestDecidePureSimulationExtensions(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	snap := testSnapshot(now, 40, 90)
	pools := testPools()

	// 1. PaceApply applies in both Selector and Gate; HasSession suppresses Selector pace only.
	policy := Policy{
		GateMode:     config.GateModeEnforce,
		SelectorMode: config.SelectorModeApply,
		UsageFormat:  quota.FormatV1,
		StaleAfter:   45 * time.Minute,
		Pools:        pools,
		PaceApply:    true,
	}
	// Selector pace picks claude when codex has high load and lower remaining.
	out := DecidePure(DecideInput{
		Policy:           policy,
		Now:              now,
		Snapshot:         snap,
		SelectorPaceLoad: map[string]int{"codex": 4, "claude": 0},
		GatePaceLoad:     map[string]int{"codex": 4, "claude": 0},
		Request:          Request{Role: "implement", Weight: "standard"},
	})
	if out.Decision.Kind != KindCreate || out.Decision.Params.Pool != "claude" {
		t.Fatalf("selector pace apply: kind=%s pool=%s", out.Decision.Kind, out.Decision.Params.Pool)
	}

	// HasSession suppresses Selector pace (picks table-order codex) without needing raw SessionID.
	outSess := DecidePure(DecideInput{
		Policy:           policy,
		Now:              now,
		Snapshot:         snap,
		SelectorPaceLoad: map[string]int{"codex": 4, "claude": 0},
		GatePaceLoad:     map[string]int{"codex": 4, "claude": 0},
		Request:          Request{Role: "implement", Weight: "standard", HasSession: true},
	})
	if outSess.Decision.Kind != KindCreate || outSess.Decision.Params.Pool != "codex" {
		t.Fatalf("has_session selector pace suppression: kind=%s pool=%s", outSess.Decision.Kind, outSess.Decision.Params.Pool)
	}

	// Gate pace apply picks claude over codex even with explicit codex + alt claude.
	outGate := DecidePure(DecideInput{
		Policy:       policy,
		Now:          now,
		Snapshot:     snap,
		GatePaceLoad: map[string]int{"codex": 4, "claude": 0},
		Request: Request{
			Params: store.CreateJobParams{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex", AltPools: []string{"claude"}},
		},
	})
	if outGate.Decision.Kind != KindCreate || outGate.Decision.Params.Pool != "claude" {
		t.Fatalf("gate pace apply: kind=%s pool=%s", outGate.Decision.Kind, outGate.Decision.Params.Pool)
	}

	// 2. ResolveAltPools applies after SelectPure and validates overridden pools under v1+enforce.
	exhaustedSnap := testSnapshot(now, 0, 80)
	outAlt := DecidePure(DecideInput{
		Policy: Policy{
			GateMode:     config.GateModeEnforce,
			SelectorMode: config.SelectorModeOff,
			UsageFormat:  quota.FormatV1,
			StaleAfter:   45 * time.Minute,
			Pools:        pools,
		},
		Now:      now,
		Snapshot: exhaustedSnap,
		Request: Request{
			Params: store.CreateJobParams{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
		},
		ResolveAltPools: func(primary string, existing []string) []string {
			if primary == "codex" {
				return []string{"claude"}
			}
			return existing
		},
	})
	if outAlt.Decision.Kind != KindCreate || outAlt.Decision.Params.Pool != "claude" {
		t.Fatalf("ResolveAltPools detour: kind=%s pool=%s", outAlt.Decision.Kind, outAlt.Decision.Params.Pool)
	}

	// Invalid pool injected by ResolveAltPools is rejected under v1+enforce.
	outBadAlt := DecidePure(DecideInput{
		Policy: Policy{
			GateMode:     config.GateModeEnforce,
			SelectorMode: config.SelectorModeOff,
			UsageFormat:  quota.FormatV1,
			StaleAfter:   45 * time.Minute,
			Pools:        pools,
		},
		Now:      now,
		Snapshot: exhaustedSnap,
		Request: Request{
			Params: store.CreateJobParams{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
		},
		ResolveAltPools: func(primary string, existing []string) []string {
			return []string{"nonexistent"}
		},
	})
	if outBadAlt.Decision.Kind != KindReject {
		t.Fatalf("expected reject for undefined pool from ResolveAltPools, got %s", outBadAlt.Decision.Kind)
	}
}
