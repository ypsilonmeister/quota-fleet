package runtime

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// TestRetryBoundaryCharacterization records how unknown zones, midnight rollover and
// held summaries are currently interpreted (issue #128). The expected values are
// literals on purpose; they describe current behaviour rather than derive from it.
func TestRetryBoundaryCharacterization(t *testing.T) {
	jst := time.FixedZone("JST", 9*60*60)
	dayUTC := time.Date(2026, 12, 1, 7, 57, 0, 0, time.UTC)
	dayJST := time.Date(2026, 12, 1, 16, 57, 0, 0, jst)
	nightJST := time.Date(2026, 12, 1, 23, 0, 0, 0, jst)

	for _, tc := range []struct {
		name     string
		input    string
		now      time.Time
		detected string // empty: no retry time is parsed
		stored   string // job retry_after, cooldown active_until and held cooldown_until
	}{
		{"explicit +09:00 on UTC clock", "2026-12-01T18:20:00+09:00", dayUTC, "2026-12-01T09:20:00Z", "2026-12-01T09:20:00Z"},
		{"explicit Z on UTC clock", "2026-12-01T09:20:00Z", dayUTC, "2026-12-01T09:20:00Z", "2026-12-01T09:20:00Z"},
		{"explicit +09:00 on JST clock", "2026-12-01T18:20:00+09:00", dayJST, "2026-12-01T09:20:00Z", "2026-12-01T09:20:00Z"},
		{"explicit Z on JST clock", "2026-12-01T09:20:00Z", dayJST, "2026-12-01T09:20:00Z", "2026-12-01T09:20:00Z"},
		{"UTC wall clock", "9:20 AM", dayUTC, "2026-12-01T09:21:00Z", "2026-12-01T09:21:00Z"},
		{"JST wall clock", "6:20 PM", dayJST, "2026-12-01T09:21:00Z", "2026-12-01T09:21:00Z"},
		{"same wall clock read as UTC", "6:20 PM", dayUTC, "2026-12-01T18:21:00Z", "2026-12-01T18:21:00Z"},
		{"unknown zone abbreviation", "6:20 PM JST", dayJST, "", "2026-12-01T08:02:00Z"},
		{"rollover exactly 6h, seconds", "5:00:00 AM", nightJST, "2026-12-01T20:00:00Z", "2026-12-01T20:00:00Z"},
		{"rollover 6h plus 1s", "5:00:01 AM", nightJST, "", "2026-12-01T14:05:00Z"},
		{"rollover exactly 6h, minutes", "5:00 AM", nightJST, "2026-12-01T20:01:00Z", "2026-12-01T20:01:00Z"},
		{"rollover 6h plus 1m", "5:01 AM", nightJST, "", "2026-12-01T14:05:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The Store reads the real clock and drops past retry times, so run each case
			// on the bubble's virtual clock set to tc.now.
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(tc.now))
				e := newRequeueRuntimeEnv(t, config.UsageFormatLegacy)
				e.shepherd.now = func() time.Time { return tc.now }

				state := adapter.RunState{ExitCode: 1}
				ev := adapter.Evidence{FinalReport: "You've hit your usage limit. Try again at " + tc.input + "."}

				match := classifyRateLimit("codex", e.cfg.Agents["codex"], state, ev, false, "", tc.now, nil)
				if match.Pattern != "codex:quota_limit" {
					t.Fatalf("pattern = %q", match.Pattern)
				}
				detected := ""
				if match.RetryAfter != nil {
					detected = match.RetryAfter.Format(time.RFC3339Nano)
				}
				if detected != tc.detected {
					t.Fatalf("detected retry_after = %q, want %q", detected, tc.detected)
				}

				job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: "job", Title: "job", Agent: "codex"})
				if err != nil {
					t.Fatal(err)
				}
				claimed := e.claim()
				if claimed == nil || claimed.ID != job.ID {
					t.Fatalf("claim = %+v", claimed)
				}
				e.mock.SetJobBehavior(job.ID, adapter.MockBehavior{Evidence: &ev})
				if _, err := e.mock.Launch(e.ctx, claimed, nil); err != nil {
					t.Fatal(err)
				}
				got := e.shepherd.finishExitedJobFrom(e.ctx, claimed, state, "shepherd")
				if got == nil || got.Status != store.StatusQueued || got.RateLimitRetries != 1 || got.Attempts != 0 {
					t.Fatalf("finish = %+v", got)
				}

				saved, err := e.st.GetJob(e.ctx, job.ID)
				if err != nil {
					t.Fatal(err)
				}
				if saved.RetryAfter == nil || saved.RetryAfter.Format(time.RFC3339Nano) != tc.stored {
					t.Fatalf("job retry_after = %v, want %s", saved.RetryAfter, tc.stored)
				}
				cooldowns, err := e.st.ListCooldowns(e.ctx)
				if err != nil || len(cooldowns) != 1 {
					t.Fatalf("cooldowns = %+v, err = %v", cooldowns, err)
				}
				if until := cooldowns[0].ActiveUntil.Format(time.RFC3339Nano); until != tc.stored {
					t.Fatalf("cooldown active_until = %s, want %s", until, tc.stored)
				}

				adm := admission.New(admission.Options{
					Store: e.st, GateMode: config.GateModeEnforce, Pools: e.cfg.Pools,
					UsageFormat: config.UsageFormatLegacy, StaleAfter: 45 * time.Minute,
					LoadSnapshot: e.loadSnapshot, Now: func() time.Time { return tc.now },
				})
				params := store.CreateJobParams{RequestID: "held", Title: "held", Agent: "codex", Pool: "codex"}
				decision := adm.Gate(params, nil, adm.NewUsage())
				if decision.Kind != admission.KindHold {
					t.Fatalf("decision = %+v, want hold", decision)
				}
				held, _, err := e.st.HoldJob(e.ctx, store.HoldJobParams{
					RequestID: "held", Pool: decision.HoldPool, Payload: decision.Params,
					Reason: decision.HoldReason, SnapshotSummary: decision.HoldSummary,
				})
				if err != nil {
					t.Fatal(err)
				}
				held, err = e.st.GetHeldJob(e.ctx, held.ID)
				if err != nil {
					t.Fatal(err)
				}
				var summary struct {
					BlockedBy string `json:"blocked_by"`
					Pools     []struct {
						Pool          string `json:"pool"`
						CooldownUntil string `json:"cooldown_until"`
					} `json:"pools"`
				}
				if err := json.Unmarshal([]byte(held.SnapshotSummary), &summary); err != nil {
					t.Fatal(err)
				}
				if summary.BlockedBy != "cooldown" || len(summary.Pools) == 0 ||
					summary.Pools[0].Pool != "codex" || summary.Pools[0].CooldownUntil != tc.stored {
					t.Fatalf("held summary = %s, want codex cooldown_until %s", held.SnapshotSummary, tc.stored)
				}
			})
		})
	}
}
