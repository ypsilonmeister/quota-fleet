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
