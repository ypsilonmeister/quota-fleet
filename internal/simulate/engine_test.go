package simulate

import (
	"slices"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func baseTestConfig() *config.Config {
	yes := true
	return &config.Config{
		InstanceID: "sim-test",
		Limits:     config.LimitsConfig{MaxClaimed: 3, AttemptsCap: 3},
		Quota: config.QuotaConfig{
			GateMode:          config.GateModeEnforce,
			UsageFormat:       config.UsageFormatV1,
			StaleAfter:        "45m",
			GateCheckInterval: "1m",
			Cooldown:          config.CooldownConfig{Enabled: &yes},
		},
		Selector: config.SelectorConfig{Mode: config.SelectorModeOff},
		Pools: map[string]config.PoolConfig{
			"codex":      {AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
			"claude":     {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
			"agy-gemini": {AppliesTo: []config.PoolTarget{{Agent: "agy", ModelFamily: "gemini"}}},
			"local":      {Unmeasured: true, AppliesTo: []config.PoolTarget{{Agent: "local"}}},
		},
	}
}

func TestEngineCalibrationZeroDiffAndWindowExpirySweep(t *testing.T) {
	from := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	to := from.Add(10 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	// Short window resets at 10:02:30 -> held job submitted at 10:00:20 should release at 10:03:00 sweep!
	sReset := from.Add(2*time.Minute + 30*time.Second)

	snapExhausted := makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex": {
			Status:                 "ok",
			WeeklyRemainingPercent: 50,
			WeeklyResetAt:          &wReset,
			ShortRemainingPercent:  intPtr(0),
			ShortResetAt:           &sReset,
			MeasuredAt:             from,
		},
		"claude": {
			Status:                 "ok",
			WeeklyRemainingPercent: 80,
			WeeklyResetAt:          &wReset,
			ShortRemainingPercent:  intPtr(80),
			ShortResetAt:           &wReset,
			MeasuredAt:             from,
		},
	})
	relTime := from.Add(3 * time.Minute)
	doneTime := from.Add(5 * time.Minute)

	ds := &store.SimDataset{
		WindowFrom: from,
		WindowTo:   to,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: from.Add(9 * time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snapExhausted)},
		},
		Registrations: []store.SimRegistration{
			{
				RegistrationID:       "held:h1",
				SourceKind:           "held",
				HeldID:               "h1",
				RegisteredAt:         from.Add(20 * time.Second),
				AdmissionRequest:     &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
				RequestedPool:        "codex",
				RequestedAgent:       "codex",
				RequestedModel:       "gpt-6.2-sol",
				RecordedHeld:         true,
				RecordedHeldStatus:   store.HeldStatusReleased,
				RecordedReleasedAt:   &relTime,
				RecordedReleasedPool: "codex",
				Job: &store.SimJobRecord{
					ID:          10,
					Status:      store.StatusDone,
					Agent:       "codex",
					Model:       "gpt-6.2-sol",
					Pool:        "codex",
					Attempts:    1,
					ClaimedAt:   &relTime,
					CompletedAt: &doneTime,
				},
			},
			{
				RegistrationID:   "job:11",
				SourceKind:       "job",
				JobID:            11,
				RegisteredAt:     from.Add(40 * time.Second),
				AdmissionRequest: &store.AdmissionRequest{Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude"},
				RequestedPool:    "claude",
				RecordedHeld:     false,
				Job: &store.SimJobRecord{
					ID:     11,
					Status: store.StatusDone,
					Agent:  "claude",
					Model:  "claude-sonnet-5-5",
					Pool:   "claude",
				},
			},
		},
	}

	cfg := baseTestConfig()
	rep, err := Run(ds, Options{
		From:                from,
		To:                  to,
		BaseConfig:          cfg,
		CandidateConfig:     cfg,
		BaselineMode:        BaselineRecorded,
		MissingSnapshotMode: MissingSnapshotSkip,
		SnapshotFormatMode:  FormatModeRecorded,
		IncludeDetails:      true,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Calibration check: identical policy -> zero hold, pool, or release-time diff!
	if rep.HoldRelease.Delta.Held != 0 || rep.HoldRelease.Delta.Released != 0 {
		t.Fatalf("expected zero hold/release delta, got %+v", rep.HoldRelease)
	}
	if rep.HoldRelease.ReleaseTimeDiffSeconds.UnchangedCount != 1 || rep.HoldRelease.ReleaseTimeDiffSeconds.EarlierCount != 0 || rep.HoldRelease.ReleaseTimeDiffSeconds.LaterCount != 0 {
		t.Fatalf("expected exact 0s release-time diff, got %+v", rep.HoldRelease.ReleaseTimeDiffSeconds)
	}
	if rep.SelectedPool.ChangedCount != 0 {
		t.Fatalf("expected 0 pool changes, got %+v", rep.SelectedPool)
	}

	// Changing --gate-check-interval to 2m shifts release from 10:03:00 to 10:04:00 (+60s).
	iv2m := 2 * time.Minute
	cand2m, _, err := ApplyOverrides(cfg, ConfigOverrides{GateCheckInterval: &iv2m})
	if err != nil {
		t.Fatal(err)
	}
	rep2m, err := Run(ds, Options{
		From:            from,
		To:              to,
		BaseConfig:      cfg,
		CandidateConfig: cand2m,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep2m.HoldRelease.ReleaseTimeDiffSeconds.LaterCount != 1 || *rep2m.HoldRelease.ReleaseTimeDiffSeconds.Distribution.Median != 60 {
		t.Fatalf("expected +60s release shift with 2m sweep interval, got %+v", rep2m.HoldRelease.ReleaseTimeDiffSeconds)
	}

	// Adding --alt-pools codex=claude detours the exhausted primary, eliminating the hold!
	repAlt, err := Run(ds, Options{
		From:             from,
		To:               to,
		BaseConfig:       cfg,
		CandidateConfig:  cfg,
		AltPoolOverrides: map[string][]string{"codex": {"claude"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if repAlt.HoldRelease.Transitions.HeldToPass != 1 || repAlt.HoldRelease.Candidate.Held != 0 {
		t.Fatalf("expected --alt-pools to eliminate hold, got %+v", repAlt.HoldRelease)
	}
	if repAlt.SelectedPool.ChangedCount != 1 || repAlt.SelectedPool.ByPool["claude"].Candidate != 2 {
		t.Fatalf("expected codex->claude detour, got %+v", repAlt.SelectedPool)
	}
}

func TestEngineMixedPeriodCutoverAndStrictMode(t *testing.T) {
	from := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	cutover := from.Add(5 * time.Minute)
	to := from.Add(10 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	sReset := from.Add(4 * time.Hour)

	// Pre-cutover Legacy snapshot: codex exhausted (0%), claude healthy.
	legSnap := makeLegacySnap(from, map[string]quota.PoolSnapshot{
		"codex":  {WeeklyRemainingPercent: 0, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(0), ShortResetAt: &sReset, MeasuredAt: from},
		"claude": {WeeklyRemainingPercent: 70, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(70), ShortResetAt: &sReset, MeasuredAt: from},
	})
	// Post-cutover v1 snapshot: codex recovered (80%), claude healthy.
	v1Snap := makeV1Snap(cutover, map[string]quota.PoolSnapshot{
		"codex":  {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: cutover},
		"claude": {Status: "ok", WeeklyRemainingPercent: 70, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(70), ShortResetAt: &sReset, MeasuredAt: cutover},
	})

	ds := &store.SimDataset{
		WindowFrom: from,
		WindowTo:   to,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: cutover.Add(-time.Minute), PollSeconds: 60, Format: quota.FormatLegacy, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, legSnap)},
			{ID: 2, FirstSeenAt: cutover, LastSeenAt: to.Add(-time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, v1Snap)},
		},
		Registrations: []store.SimRegistration{
			{
				RegistrationID:   "job:1",
				SourceKind:       "job",
				JobID:            1,
				RegisteredAt:     from.Add(2 * time.Minute), // held under Legacy, released at cutover under v1!
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
				RequestedPool:    "codex",
			},
			{
				RegistrationID:   "job:2",
				SourceKind:       "job",
				JobID:            2,
				RegisteredAt:     cutover.Add(1 * time.Minute), // passes under v1
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
				RequestedPool:    "codex",
			},
		},
	}

	cfg := baseTestConfig()
	rep, err := Run(ds, Options{
		From:               from,
		To:                 to,
		BaseConfig:         cfg,
		CandidateConfig:    cfg,
		SnapshotFormatMode: FormatModeRecorded,
		IncludeDetails:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.FormatSummary.MixedPeriod || len(rep.FormatSummary.FormatsSeen) != 2 {
		t.Fatalf("expected mixed period [legacy v1], got %+v", rep.FormatSummary)
	}
	if len(rep.ByFormat) != 2 {
		t.Fatalf("expected by_format breakdown for legacy and v1, got %+v", rep.ByFormat)
	}
	// Job 1 held at 00:02 under legacy, released at 00:05 sweep under v1!
	if !rep.Diffs[0].Candidate.Held || rep.Diffs[0].Candidate.ReleasedAt == nil || !rep.Diffs[0].Candidate.ReleasedAt.Equal(cutover) {
		t.Fatalf("expected job 1 held under legacy and released at cutover %v, got %+v", cutover, rep.Diffs[0].Candidate)
	}

	// Strict mode with v1 policy skips legacy registration.
	repStrict, err := Run(ds, Options{
		From:               from,
		To:                 to,
		BaseConfig:         cfg,
		CandidateConfig:    cfg,
		SnapshotFormatMode: FormatModeStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repStrict.Coverage.SkippedFormatMismatch != 1 || repStrict.Coverage.ReplayedRegistrations != 1 {
		t.Fatalf("strict mode coverage = %+v", repStrict.Coverage)
	}
}

func TestEnginePaceApplySelectorTableInvalidHintAndHasSession(t *testing.T) {
	from := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	to := from.Add(30 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	sReset := from.Add(4 * time.Hour)

	snap := makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex":      {Status: "ok", WeeklyRemainingPercent: 40, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(40), ShortResetAt: &sReset, MeasuredAt: from},
		"agy-gemini": {Status: "ok", WeeklyRemainingPercent: 95, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(95), ShortResetAt: &sReset, MeasuredAt: from},
		"claude":     {Status: "ok", WeeklyRemainingPercent: 50, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(50), ShortResetAt: &sReset, MeasuredAt: from},
	})

	ds := &store.SimDataset{
		WindowFrom: from,
		WindowTo:   to,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: to.Add(-time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snap)},
		},
		Registrations: []store.SimRegistration{
			{
				RegistrationID:   "job:1",
				SourceKind:       "job",
				JobID:            1,
				RegisteredAt:     from.Add(time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Role: "implement", Weight: "standard"},
				Job:              &store.SimJobRecord{ID: 1, Pool: "codex", Agent: "codex", Model: "gpt-6.2-sol"},
			},
			{
				RegistrationID:   "job:2",
				SourceKind:       "job",
				JobID:            2,
				RegisteredAt:     from.Add(2 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Role: "implement", Weight: "standard", HasSession: true},
				Job:              &store.SimJobRecord{ID: 2, Pool: "codex", Agent: "codex", Model: "gpt-6.2-sol"},
			},
			{
				RegistrationID:   "job:3",
				SourceKind:       "job",
				JobID:            3,
				RegisteredAt:     from.Add(3 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{InvalidHint: true},
				Job:              &store.SimJobRecord{ID: 3, Pool: "codex", Agent: "codex", Model: "gpt-6.2-sol"},
			},
		},
	}

	cfg := baseTestConfig()
	cand, paceApply, err := ApplyOverrides(cfg, ConfigOverrides{
		SelectorMode: config.SelectorModeApply,
		PaceMode:     "apply",
	})
	if err != nil || !paceApply {
		t.Fatalf("ApplyOverrides: paceApply=%t err=%v", paceApply, err)
	}

	rep, err := Run(ds, Options{
		From:               from,
		To:                 to,
		BaseConfig:         cfg,
		CandidateConfig:    cand,
		CandidatePaceApply: paceApply,
		IncludeDetails:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// job:1 picks agy-gemini via pace apply; job:2 has_session suppresses selector pace -> codex; job:3 rejected for invalid_hint.
	if rep.Diffs[0].Candidate.Pool != "agy-gemini" {
		t.Fatalf("job:1 expected pace apply -> agy-gemini, got %+v", rep.Diffs[0].Candidate)
	}
	if rep.Diffs[1].Candidate.Pool != "codex" {
		t.Fatalf("job:2 expected has_session pace suppression -> codex, got %+v", rep.Diffs[1].Candidate)
	}
	if !rep.Diffs[2].Candidate.Rejected {
		t.Fatalf("job:3 expected invalid_hint reject, got %+v", rep.Diffs[2].Candidate)
	}

	// Custom --selector-table redirects implement/standard to claude.
	customTable := map[string]map[string][]selector.Candidate{
		selector.RoleImplement: {
			selector.WeightStandard: {{Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude"}},
		},
	}
	candNoPace, _, err := ApplyOverrides(cfg, ConfigOverrides{SelectorMode: config.SelectorModeApply})
	if err != nil {
		t.Fatal(err)
	}
	repTable, err := Run(ds, Options{
		From:            from,
		To:              to,
		BaseConfig:      cfg,
		CandidateConfig: candNoPace,
		SelectorTable:   customTable,
		IncludeDetails:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repTable.Diffs[0].Candidate.Pool != "claude" {
		t.Fatalf("custom selector table expected claude, got %+v", repTable.Diffs[0].Candidate)
	}
}

func TestEngineMissingSnapshotSkipPauseAndUnmeasuredBypass(t *testing.T) {
	from := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	to := from.Add(15 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	sReset := from.Add(4 * time.Hour)

	// Row 1 covers [10:00, 10:03) (exhausted). Gap is [10:03, 10:10). Row 2 covers [10:10, 10:15) (healthy).
	snapExh := makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex": {Status: "ok", WeeklyRemainingPercent: 0, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(0), ShortResetAt: &sReset, MeasuredAt: from},
	})
	snapOK := makeV1Snap(from.Add(10*time.Minute), map[string]quota.PoolSnapshot{
		"codex": {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from.Add(10 * time.Minute)},
	})

	ds := &store.SimDataset{
		WindowFrom: from,
		WindowTo:   to,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: from.Add(2 * time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snapExh)},
			{ID: 2, FirstSeenAt: from.Add(10 * time.Minute), LastSeenAt: from.Add(14 * time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snapOK)},
		},
		Registrations: []store.SimRegistration{
			{
				// Held before gap, spans gap, released when observations resume at 10:10!
				RegistrationID:   "job:1",
				SourceKind:       "job",
				JobID:            1,
				RegisteredAt:     from.Add(1 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
			},
			{
				// Measured job during gap -> skipped in skip mode!
				RegistrationID:   "job:2",
				SourceKind:       "job",
				JobID:            2,
				RegisteredAt:     from.Add(5 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
			},
			{
				// Unmeasured pool job during gap -> evaluated normally even in skip mode!
				RegistrationID:   "job:3",
				SourceKind:       "job",
				JobID:            3,
				RegisteredAt:     from.Add(6 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "local", Model: "local-m", Pool: "local"},
			},
		},
	}

	cfg := baseTestConfig()
	repSkip, err := Run(ds, Options{
		From:                from,
		To:                  to,
		BaseConfig:          cfg,
		CandidateConfig:     cfg,
		MissingSnapshotMode: MissingSnapshotSkip,
		IncludeDetails:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repSkip.Coverage.SkippedUnobservedSnapshot != 1 || repSkip.Coverage.ReplayedRegistrations != 2 {
		t.Fatalf("skip mode coverage = %+v", repSkip.Coverage)
	}
	if !repSkip.Diffs[0].Estimated || !slices.Contains(repSkip.Diffs[0].EstimationReasons, "spanned_unobserved_gap") {
		t.Fatalf("expected spanned_unobserved_gap flag on job:1, got %+v", repSkip.Diffs[0])
	}
	if repSkip.Diffs[1].RegistrationID != "job:3" || repSkip.Diffs[1].Candidate.Held {
		t.Fatalf("expected unmeasured job:3 to pass during gap, got %+v", repSkip.Diffs[1])
	}

	// Error mode turns gap registration job:2 into v1 fail-closed hold marked estimated!
	repErr, err := Run(ds, Options{
		From:                from,
		To:                  to,
		BaseConfig:          cfg,
		CandidateConfig:     cfg,
		MissingSnapshotMode: MissingSnapshotError,
		IncludeDetails:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repErr.Coverage.ErrorFallbackDecisions == 0 || repErr.Coverage.ReplayedRegistrations != 3 {
		t.Fatalf("error mode coverage = %+v", repErr.Coverage)
	}
	if !repErr.Diffs[1].Candidate.Held || !slices.Contains(repErr.Diffs[1].EstimationReasons, "unobserved_as_error") {
		t.Fatalf("expected job:2 held with unobserved_as_error, got %+v", repErr.Diffs[1])
	}
}

func TestEngineCooldownProbeSlotAndIgnoreCooldown(t *testing.T) {
	from := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	to := from.Add(20 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	sReset := from.Add(4 * time.Hour)

	// Healthy snapshot measured BEFORE cooldown trigger (so SnapshotRecovered is false).
	snap := makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex": {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from},
	})
	cStart := from.Add(1 * time.Minute)
	cUntil := from.Add(5 * time.Minute)

	// Job 1 takes 4 minutes to complete (occupies probe slot from 10:05 to 10:09).
	j1Start := cUntil
	j1End := cUntil.Add(4 * time.Minute)

	ds := &store.SimDataset{
		WindowFrom: from,
		WindowTo:   to,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: to.Add(-time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snap)},
		},
		CooldownEvents: []store.CooldownEventRow{
			{ID: 1, Pool: "codex", Event: "triggered", At: cStart, ActiveUntil: cUntil, TriggeredAt: cStart, ConsecutiveHits: 1},
		},
		Registrations: []store.SimRegistration{
			{
				RegistrationID:   "job:1",
				SourceKind:       "job",
				JobID:            1,
				RegisteredAt:     from.Add(2 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
				Job:              &store.SimJobRecord{ID: 1, Status: store.StatusDone, Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex", Attempts: 1, ClaimedAt: &j1Start, CompletedAt: &j1End},
			},
			{
				RegistrationID:   "job:2",
				SourceKind:       "job",
				JobID:            2,
				RegisteredAt:     from.Add(2*time.Minute + 10*time.Second),
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
				Job:              &store.SimJobRecord{ID: 2, Status: store.StatusDone, Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex", Attempts: 1, ClaimedAt: &j1Start, CompletedAt: &j1End},
			},
		},
	}

	cfg := baseTestConfig()
	rep, err := Run(ds, Options{
		From:            from,
		To:              to,
		BaseConfig:      cfg,
		CandidateConfig: cfg,
		IncludeDetails:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Both held at 10:02. At 10:05 sweep, job:1 takes the single probe slot; job:2 must wait until job:1 completes (10:09) -> releases at 10:09!
	if !rep.Diffs[0].Candidate.Held || !rep.Diffs[1].Candidate.Held {
		t.Fatalf("expected both jobs held during cooldown: %+v", rep.Diffs)
	}
	if rep.Diffs[0].Candidate.ReleasedAt == nil || !rep.Diffs[0].Candidate.ReleasedAt.Equal(cUntil) {
		t.Fatalf("job:1 expected release at %v, got %v", cUntil, rep.Diffs[0].Candidate.ReleasedAt)
	}
	if rep.Diffs[1].Candidate.ReleasedAt == nil || !rep.Diffs[1].Candidate.ReleasedAt.Equal(j1End) {
		t.Fatalf("job:2 expected deferred probe release at %v, got %v", j1End, rep.Diffs[1].Candidate.ReleasedAt)
	}

	// With --ignore-cooldown, neither job is held!
	repIgn, err := Run(ds, Options{
		From:            from,
		To:              to,
		BaseConfig:      cfg,
		CandidateConfig: cfg,
		IgnoreCooldown:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repIgn.HoldRelease.Candidate.Held != 0 {
		t.Fatalf("expected 0 holds with IgnoreCooldown, got %+v", repIgn.HoldRelease.Candidate)
	}
}

func TestEngineBaselineConfigInheritedProjectAndAlteredCooldown(t *testing.T) {
	from := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	to := from.Add(20 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	sReset := from.Add(4 * time.Hour)
	snap := makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex":  {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from},
		"claude": {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from},
	})
	parentID := int64(50)
	cStart := from.Add(1 * time.Minute)
	cUntil := from.Add(6 * time.Minute) // 5m initial in base config

	ds := &store.SimDataset{
		WindowFrom: from,
		WindowTo:   to,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: to.Add(-time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snap)},
		},
		CooldownEvents: []store.CooldownEventRow{
			{ID: 1, Pool: "codex", Event: "triggered", At: cStart, ActiveUntil: cUntil, TriggeredAt: cStart, ConsecutiveHits: 1},
		},
		ReferencedJobs: map[int64]*store.Job{
			parentID: {ID: parentID, Status: store.StatusDone, Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude", Project: "legacy-proj"},
		},
		Registrations: []store.SimRegistration{
			{
				// Child inherits "legacy-proj" from parent even though candidate config removed "legacy-proj" from projects:.
				RegistrationID:   "job:51",
				SourceKind:       "job",
				JobID:            51,
				RegisteredAt:     from.Add(2 * time.Minute),
				ParentID:         &parentID,
				Project:          "legacy-proj",
				AdmissionRequest: &store.AdmissionRequest{Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude"},
			},
			{
				// Hits codex cooldown: base waits until 10:06 (5m), candidate with 2m cooldown waits until 10:03 (-180s).
				RegistrationID:   "job:52",
				SourceKind:       "job",
				JobID:            52,
				RegisteredAt:     from.Add(2 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
			},
		},
	}

	baseCfg := baseTestConfig()
	baseCfg.Quota.UsageFile = "usage.json"
	candCfg, err := CloneConfig(baseCfg)
	if err != nil {
		t.Fatal(err)
	}
	candCfg.Quota.ProjectBudget.Mode = config.ProjectBudgetEnforce
	candCfg.Projects = map[string]config.ProjectConfig{"other-proj": {}}
	init2m := "2m"
	candCfg.Quota.Cooldown.Initial = &init2m

	rep, err := Run(ds, Options{
		From:            from,
		To:              to,
		BaseConfig:      baseCfg,
		CandidateConfig: candCfg,
		BaselineMode:    BaselineConfig,
		IncludeDetails:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Child job:51 must NOT be rejected even though legacy-proj is absent from candCfg.Projects!
	if rep.Diffs[0].Candidate.Rejected {
		t.Fatalf("expected inherited project to bypass ProjectAllowed, got rejected: %+v", rep.Diffs[0].Candidate)
	}
	// Job:52 should release 180s earlier under altered 2m cooldown and be flagged estimated (cooldown_retry_after_unknown).
	if rep.HoldRelease.ReleaseTimeDiffSeconds.EarlierCount != 1 || *rep.HoldRelease.ReleaseTimeDiffSeconds.Distribution.Median != -180 {
		t.Fatalf("expected -180s release diff with altered cooldown, got %+v", rep.HoldRelease.ReleaseTimeDiffSeconds)
	}
	if !rep.Diffs[1].Estimated || !slices.Contains(rep.Diffs[1].EstimationReasons, "cooldown_retry_after_unknown") {
		t.Fatalf("expected cooldown_retry_after_unknown estimation flag on job:52, got %+v", rep.Diffs[1])
	}
}

func TestEngineInitialActiveJobsTwoPassMaxClaimedAndProbeSlot(t *testing.T) {
	from := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	to := from.Add(20 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	sReset := from.Add(4 * time.Hour)

	snap := makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex":  {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from},
		"claude": {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: intPtr(80), ShortResetAt: &sReset, MeasuredAt: from},
	})

	// 1. Older queued job A followed by newer claimed job B under limits.max_claimed = 1.
	// B completes at from+5m, so a new in-window registration C at from+1m must wait until
	// A (which was queued before C) finishes, rather than A and B running concurrently.
	claimedAt := from.Add(-2 * time.Minute)
	bEnd := from.Add(5 * time.Minute)
	aExec := 3 * time.Minute
	aClaim := bEnd
	aDone := aClaim.Add(aExec)

	cfg := baseTestConfig()
	cfg.Limits.MaxClaimed = 1

	dsMax := &store.SimDataset{
		WindowFrom: from,
		WindowTo:   to,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: to.Add(-time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snap)},
		},
		InitialActiveJobs: []store.SimJobRecord{
			// Sorted oldest-first: A (queued at t=from, claimed later at bEnd) before B (claimed before from).
			{ID: 1, Status: store.StatusDone, Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude", Attempts: 1, CreatedAt: from.Add(-4 * time.Minute), ClaimedAt: &aClaim, CompletedAt: &aDone},
			{ID: 2, Status: store.StatusDone, Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude", Attempts: 1, CreatedAt: from.Add(-3 * time.Minute), ClaimedAt: &claimedAt, CompletedAt: &bEnd},
		},
		Registrations: []store.SimRegistration{
			{
				RegistrationID:   "job:3",
				SourceKind:       "job",
				JobID:            3,
				RegisteredAt:     from.Add(1 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude"},
			},
		},
	}

	repMax, err := Run(dsMax, Options{
		From:            from,
		To:              to,
		BaseConfig:      cfg,
		CandidateConfig: cfg,
		BaselineMode:    BaselineConfig,
		IncludeDetails:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// If A had been wrongly claimed at t=from (violating max_claimed=1), A would finish at from+3m
	// and C would start at from+5m (queue_wait=240s). With two-pass seeding, B runs [from, from+5m),
	// A runs [from+5m, from+8m), and C starts at from+8m (queue_wait=420s)!
	if repMax.Diffs[0].Candidate.TotalWaitSeconds == nil || *repMax.Diffs[0].Candidate.TotalWaitSeconds != 420 {
		t.Fatalf("expected job:3 to wait 420s (until B at +5m then A +3m), got %+v", repMax.Diffs[0].Candidate)
	}

	// 2. Already-claimed probe job in InitialActiveJobs under an expired uncleared cooldown at t=from
	// must reserve probeJobKey so an in-window registration on the same pool cannot start a second probe.
	cfgProbe := baseTestConfig()
	cfgProbe.Limits.MaxClaimed = 3
	probeEnd := from.Add(4 * time.Minute)
	dsProbe := &store.SimDataset{
		WindowFrom: from,
		WindowTo:   to,
		Snapshots: []store.UsageSnapshotRow{
			{ID: 1, FirstSeenAt: from, LastSeenAt: to.Add(-time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, snap)},
		},
		InitialCooldowns: map[string]quota.CooldownState{
			"codex": {
				Pool:            "codex",
				TriggeredAt:     from.Add(-10 * time.Minute),
				ActiveUntil:     from.Add(-1 * time.Minute), // expired, uncleared!
				ConsecutiveHits: 1,
			},
		},
		InitialActiveJobs: []store.SimJobRecord{
			{ID: 10, Status: store.StatusDone, Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex", Attempts: 1, CreatedAt: from.Add(-3 * time.Minute), ClaimedAt: &claimedAt, CompletedAt: &probeEnd},
		},
		Registrations: []store.SimRegistration{
			{
				RegistrationID:   "job:11",
				SourceKind:       "job",
				JobID:            11,
				RegisteredAt:     from.Add(1 * time.Minute),
				AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
			},
		},
	}

	repProbe, err := Run(dsProbe, Options{
		From:            from,
		To:              to,
		BaseConfig:      cfgProbe,
		CandidateConfig: cfgProbe,
		BaselineMode:    BaselineConfig,
		IncludeDetails:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Job:11 registers at +1m, must wait for initial probe job:10 to complete at +4m -> queue_wait = 180s.
	if repProbe.Diffs[0].Candidate.TotalWaitSeconds == nil || *repProbe.Diffs[0].Candidate.TotalWaitSeconds != 180 {
		t.Fatalf("expected job:11 to wait 180s for in-flight initial probe, got %+v", repProbe.Diffs[0].Candidate)
	}
}
