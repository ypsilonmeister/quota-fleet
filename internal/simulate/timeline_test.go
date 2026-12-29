package simulate

import (
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func mustEncodeSnap(t *testing.T, snap *quota.Snapshot) string {
	t.Helper()
	b, err := quota.EncodeHistorySnapshot(snap)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func makeV1Snap(at time.Time, pools map[string]quota.PoolSnapshot) *quota.Snapshot {
	return &quota.Snapshot{
		Format:        quota.FormatV1,
		SchemaVersion: 1,
		GeneratedAt:   at,
		MeasuredAt:    at,
		Pools:         pools,
	}
}

func makeLegacySnap(at time.Time, pools map[string]quota.PoolSnapshot) *quota.Snapshot {
	return &quota.Snapshot{
		Format:     quota.FormatLegacy,
		MeasuredAt: at,
		Pools:      pools,
	}
}

func intPtr(v int) *int { return &v }

func TestSnapshotTimelineContinuityAndGaps(t *testing.T) {
	from := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	to := from.Add(20 * time.Minute)

	s1 := mustEncodeSnap(t, makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex": {Status: "ok", WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(80), MeasuredAt: from},
	}))
	s2 := mustEncodeSnap(t, makeV1Snap(from.Add(6*time.Minute), map[string]quota.PoolSnapshot{
		"codex": {Status: "ok", WeeklyRemainingPercent: 75, ShortRemainingPercent: intPtr(75), MeasuredAt: from.Add(6 * time.Minute)},
	}))
	s3 := mustEncodeSnap(t, makeV1Snap(from.Add(15*time.Minute), map[string]quota.PoolSnapshot{
		"codex": {Status: "ok", WeeklyRemainingPercent: 70, ShortRemainingPercent: intPtr(70), MeasuredAt: from.Add(15 * time.Minute)},
	}))

	rows := []store.UsageSnapshotRow{
		// Row 1 -> Row 2: 60s between last_seen_at (10:05) and next first_seen_at (10:06) <= 2*60s -> continuous, NO gap!
		{ID: 1, FirstSeenAt: from, LastSeenAt: from.Add(5 * time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: s1},
		// Row 2 -> Row 3: 5m between last_seen_at (10:10) and next first_seen_at (10:15) > 2*60s -> gap (10:11, 10:15)!
		{ID: 2, FirstSeenAt: from.Add(6 * time.Minute), LastSeenAt: from.Add(10 * time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: s2},
		// Row 3 covers [10:15, 10:20] -> no trailing gap!
		{ID: 3, FirstSeenAt: from.Add(15 * time.Minute), LastSeenAt: from.Add(19 * time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: s3},
	}

	tl := BuildSnapshotTimeline(from, to, rows)
	if len(tl.Gaps()) != 1 {
		t.Fatalf("expected exactly 1 gap, got %+v", tl.Gaps())
	}
	g := tl.Gaps()[0]
	if !g.Start.Equal(from.Add(11*time.Minute)) || !g.End.Equal(from.Add(15*time.Minute)) {
		t.Fatalf("gap = [%v, %v), want [10:11, 10:15)", g.Start, g.End)
	}

	// Inside the continuous boundary (10:05:30): covered by row 1, NOT a gap.
	lkCont := tl.At(from.Add(5*time.Minute+30*time.Second), quota.FormatV1, MissingSnapshotSkip, FormatModeRecorded)
	if lkCont.InGap || lkCont.Snap == nil || lkCont.Snap.Pools["codex"].WeeklyRemainingPercent != 80 {
		t.Fatalf("continuous transition wrongly treated as gap: %+v", lkCont)
	}

	// Inside the true gap (10:12): test all 3 missing-snapshot modes.
	tGap := from.Add(12 * time.Minute)
	lkSkip := tl.At(tGap, quota.FormatV1, MissingSnapshotSkip, FormatModeRecorded)
	if !lkSkip.InGap || !lkSkip.GapEnd.Equal(from.Add(15*time.Minute)) {
		t.Fatalf("skip mode lookup = %+v", lkSkip)
	}

	lkCarry := tl.At(tGap, quota.FormatV1, MissingSnapshotCarryForward, FormatModeRecorded)
	if !lkCarry.InGap || !lkCarry.CarriedForward || lkCarry.Snap == nil || lkCarry.Snap.Pools["codex"].WeeklyRemainingPercent != 75 || lkCarry.EstimationReason != "carry_forward_snapshot" {
		t.Fatalf("carry-forward lookup = %+v", lkCarry)
	}

	lkErr := tl.At(tGap, quota.FormatV1, MissingSnapshotError, FormatModeRecorded)
	if !lkErr.InGap || !lkErr.ErrorFallback || lkErr.SnapErr == nil || lkErr.EstimationReason != "unobserved_as_error" {
		t.Fatalf("error mode lookup = %+v", lkErr)
	}
}

func TestSnapshotTimelineRecordedErrorAlwaysPassed(t *testing.T) {
	from := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	to := from.Add(5 * time.Minute)
	rows := []store.UsageSnapshotRow{
		{ID: 1, FirstSeenAt: from, LastSeenAt: from.Add(4 * time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryError, ErrorCode: "read_error"},
	}
	tl := BuildSnapshotTimeline(from, to, rows)
	for _, mode := range []string{MissingSnapshotSkip, MissingSnapshotCarryForward, MissingSnapshotError} {
		lk := tl.At(from.Add(2*time.Minute), quota.FormatV1, mode, FormatModeRecorded)
		if lk.InGap || lk.Snap != nil || lk.SnapErr == nil {
			t.Fatalf("mode=%s: expected recorded error (not gap), got %+v", mode, lk)
		}
		if quota.ParseErrorCode(lk.SnapErr) != "read_error" {
			t.Fatalf("mode=%s: ParseErrorCode=%q want read_error", mode, quota.ParseErrorCode(lk.SnapErr))
		}
	}
}

func TestSnapshotTimelineV1ToLegacyProjectionSafety(t *testing.T) {
	from := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	to := from.Add(5 * time.Minute)
	// Schema v1 snapshot with collector error + WeeklyAbsent (WeeklyRemainingPercent=0)
	// and another pool with collector error + retained weekly value.
	v1Snap := makeV1Snap(from, map[string]quota.PoolSnapshot{
		"codex": {
			Status:                 quota.PoolEntryStatusError,
			Error:                  "probe_timeout",
			WeeklyAbsent:           true,
			WeeklyRemainingPercent: 0,
			MeasuredAt:             from,
		},
		"claude": {
			Status:                 quota.PoolEntryStatusError,
			Error:                  "probe_timeout",
			WeeklyAbsent:           false,
			WeeklyRemainingPercent: 60,
			ShortRemainingPercent:  intPtr(60),
			MeasuredAt:             from,
		},
	})
	rows := []store.UsageSnapshotRow{
		{ID: 1, FirstSeenAt: from, LastSeenAt: from.Add(4 * time.Minute), PollSeconds: 60, Format: quota.FormatV1, Status: store.UsageHistoryOK, SnapshotJSON: mustEncodeSnap(t, v1Snap)},
	}
	tl := BuildSnapshotTimeline(from, to, rows)

	lk := tl.At(from.Add(time.Minute), quota.FormatLegacy, MissingSnapshotSkip, FormatModePolicy)
	if !lk.CrossFormat || lk.EstimationReason != "cross_format_v1_to_legacy" || lk.EffectiveFormat != quota.FormatLegacy {
		t.Fatalf("cross-format v1->legacy metadata wrong: %+v", lk)
	}

	opts := quota.EvalOptions{
		Now:        from.Add(time.Minute),
		StaleAfter: 45 * time.Minute,
		Format:     quota.FormatLegacy,
		Pools:      map[string]config.PoolConfig{"codex": {}, "claude": {}},
	}
	evCodex := quota.EvaluatePool("codex", lk.Snap, opts)
	if evCodex.Status == quota.PoolExhausted {
		t.Fatalf("v1 error+weekly_absent MUST NOT evaluate as 0%% exhausted under legacy: %+v", evCodex)
	}
	if evCodex.Status != quota.PoolUnknown || evCodex.Reason != quota.ReasonPoolNotFound {
		t.Fatalf("expected pool_not_found for v1 error+weekly_absent projected to legacy, got %+v", evCodex)
	}

	evClaude := quota.EvaluatePool("claude", lk.Snap, opts)
	if evClaude.Status != quota.PoolUnknown || evClaude.Reason != quota.ReasonStale {
		t.Fatalf("expected stale for v1 error+retained weekly projected to legacy, got %+v", evClaude)
	}
}
