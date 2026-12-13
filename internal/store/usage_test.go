package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func ptrFloat(v float64) *float64 { return &v }
func ptrStr(v string) *string     { return &v }

func TestUsageMeasurementMigrationAndCAS(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Create a legacy jobs table without usage_start / usage_end to verify migration.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	legacySQL := `
CREATE TABLE jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT NOT NULL UNIQUE,
    title TEXT NOT NULL CHECK(length(trim(title)) > 0),
    status TEXT NOT NULL CHECK(status IN ('draft','queued','claimed','waiting','done','failed','cancelled')),
    agent TEXT NOT NULL DEFAULT '',
    host TEXT NOT NULL DEFAULT '',
    workdir TEXT NOT NULL DEFAULT '',
    worktree_spec TEXT NOT NULL DEFAULT '',
    target_ref TEXT NOT NULL DEFAULT '',
    instructions TEXT NOT NULL DEFAULT '',
    acceptance_criteria TEXT NOT NULL DEFAULT '',
    parent_id INTEGER NULL REFERENCES jobs(id),
    claimed_by TEXT NOT NULL DEFAULT '',
    claimed_at TEXT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    result_text TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    delivered_at TEXT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    model TEXT NOT NULL DEFAULT '',
    pool TEXT NOT NULL DEFAULT '',
    alt_pools TEXT NOT NULL DEFAULT '[]',
    session_id TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    selected_agent TEXT NOT NULL DEFAULT '',
    selected_model TEXT NOT NULL DEFAULT '',
    selected_pool TEXT NOT NULL DEFAULT '',
    selection_reason TEXT NOT NULL DEFAULT '',
    selection_mode TEXT NOT NULL DEFAULT '',
    effort TEXT NOT NULL DEFAULT '',
    launched_model TEXT NOT NULL DEFAULT ''
);`
	if _, err := rawDB.ExecContext(ctx, legacySQL); err != nil {
		t.Fatalf("create legacy jobs: %v", err)
	}
	rawDB.Close()

	st, err := Open(ctx, dbPath, Options{})
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer st.Close()

	j, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "u-1", Title: "usage", Agent: "agy", Host: "h", Pool: "agy-gemini"})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	claimed, ok, err := st.ClaimForLaunch(ctx, 5)
	if err != nil || !ok {
		t.Fatalf("ClaimNext: ok=%v err=%v", ok, err)
	}

	t0 := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	startM := &UsageMeasurement{
		Pool:               "agy-gemini",
		Status:             "ok",
		MeasuredAt:         t0,
		WeeklyRemainingPct: ptrFloat(95.5),
		ShortRemainingPct:  ptrFloat(80.25),
		ResetAt:            ptrStr("2026-12-19T23:04:43Z"),
		ShortResetAt:       ptrStr("2026-12-13T04:00:00Z"),
		AccountFP:          ptrStr("fp-1"),
		Granularity:        "fractional",
	}
	if err := st.RecordUsageStart(ctx, claimed, startM); err != nil {
		t.Fatalf("RecordUsageStart: %v", err)
	}

	// Token mismatch must return ErrTokenMismatch.
	wrongTokenJob := *claimed
	wrongTokenJob.ClaimedBy = "forged-token"
	if err := st.RecordUsageEnd(ctx, &wrongTokenJob, startM); !errors.Is(err, ErrTokenMismatch) {
		t.Fatalf("RecordUsageEnd wrong token = %v, want ErrTokenMismatch", err)
	}

	endM := &UsageMeasurement{
		Pool:               "agy-gemini",
		Status:             "ok",
		MeasuredAt:         t0.Add(15 * time.Second),
		WeeklyRemainingPct: ptrFloat(94.0),
		ShortRemainingPct:  ptrFloat(78.0),
		ResetAt:            ptrStr("2026-12-19T23:04:43Z"),
		ShortResetAt:       ptrStr("2026-12-13T04:00:00Z"),
		AccountFP:          ptrStr("fp-1"),
		Granularity:        "fractional",
	}
	if err := st.RecordUsageEnd(ctx, claimed, endM); err != nil {
		t.Fatalf("RecordUsageEnd: %v", err)
	}

	got, err := st.GetJob(ctx, j.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if got.UsageStart == nil || got.UsageEnd == nil {
		t.Fatalf("missing UsageStart/UsageEnd: %+v", got)
	}
	if got.UsageStart.ClaimNonce != ClaimNonce(claimed.ClaimedBy) {
		t.Errorf("UsageStart.ClaimNonce = %q, want %q", got.UsageStart.ClaimNonce, ClaimNonce(claimed.ClaimedBy))
	}
	if got.UsageEnd.ClaimNonce != ClaimNonce(claimed.ClaimedBy) {
		t.Errorf("UsageEnd.ClaimNonce = %q, want %q", got.UsageEnd.ClaimNonce, ClaimNonce(claimed.ClaimedBy))
	}

	// RecordUsageStart on the same claim clears usage_end.
	if err := st.RecordUsageStart(ctx, claimed, startM); err != nil {
		t.Fatalf("RecordUsageStart second: %v", err)
	}
	got, _ = st.GetJob(ctx, j.ID)
	if got.UsageEnd != nil {
		t.Fatalf("expected UsageEnd cleared by RecordUsageStart, got %+v", got.UsageEnd)
	}
}

func TestUsageClearedAcrossRequeueAndResetPaths(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "clear.db"), Options{
		Config: &config.Config{HostGate: config.HostGateConfig{PrepareRetry: true}},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	recordBoth := func(j *Job) {
		t.Helper()
		m := &UsageMeasurement{
			Pool:               "p",
			Status:             "ok",
			MeasuredAt:         time.Now().UTC(),
			WeeklyRemainingPct: ptrFloat(90),
			AccountFP:          ptrStr("fp"),
		}
		if err := st.RecordUsageStart(ctx, j, m); err != nil {
			t.Fatalf("RecordUsageStart: %v", err)
		}
		if err := st.RecordUsageEnd(ctx, j, m); err != nil {
			t.Fatalf("RecordUsageEnd: %v", err)
		}
	}
	assertCleared := func(id int64, label string) {
		t.Helper()
		got, err := st.GetJob(ctx, id)
		if err != nil {
			t.Fatalf("GetJob(%s): %v", label, err)
		}
		if got.UsageStart != nil || got.UsageEnd != nil {
			t.Fatalf("%s: expected UsageStart and UsageEnd nil, got start=%+v end=%+v", label, got.UsageStart, got.UsageEnd)
		}
	}

	// 1. Reset
	_, _, _ = st.CreateJob(ctx, CreateJobParams{RequestID: "clr-1", Title: "t1", Agent: "claude", Host: "h"})
	c1, _, _ := st.ClaimForLaunch(ctx, 5)
	recordBoth(c1)
	if _, err := st.Reset(ctx, c1.ID); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	assertCleared(c1.ID, "Reset")

	// 2. RetryPreparation
	c1, _, _ = st.ClaimForLaunch(ctx, 5)
	recordBoth(c1)
	if _, err := st.RetryPreparation(ctx, c1, false); err != nil {
		t.Fatalf("RetryPreparation: %v", err)
	}
	assertCleared(c1.ID, "RetryPreparation")

	// 3. RetryLaunchStaging
	c1, _, _ = st.ClaimForLaunch(ctx, 5)
	recordBoth(c1)
	if err := st.BeginLaunch(ctx, c1, LaunchAttemptInput{Nonce: ClaimNonce(c1.ClaimedBy)}); err != nil {
		t.Fatalf("BeginLaunch: %v", err)
	}
	if _, err := st.RetryLaunchStaging(ctx, c1); err != nil {
		t.Fatalf("RetryLaunchStaging: %v", err)
	}
	assertCleared(c1.ID, "RetryLaunchStaging")

	// 4. ResetMissing
	c1, _, _ = st.ClaimForLaunch(ctx, 5)
	recordBoth(c1)
	if _, err := st.ResetMissing(ctx, c1, "preparing", true); err != nil {
		t.Fatalf("ResetMissing: %v", err)
	}
	assertCleared(c1.ID, "ResetMissing")

	// 5. RequeueInterrupted
	c1, _, _ = st.ClaimForLaunch(ctx, 5)
	recordBoth(c1)
	if _, err := st.RequeueInterrupted(ctx, c1, "preparing", JobSessionOutcome{}); err != nil {
		t.Fatalf("RequeueInterrupted: %v", err)
	}
	assertCleared(c1.ID, "RequeueInterrupted")

	// 6. Requeue after Fail
	c1, _, _ = st.ClaimForLaunch(ctx, 5)
	recordBoth(c1)
	if _, err := st.Fail(ctx, c1.ID, c1.ClaimedBy, "boom"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if _, err := st.Requeue(ctx, c1.ID); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	assertCleared(c1.ID, "Requeue")

	// 7. CancelClaimed preserves usage_start and keeps usage_end nil
	c1, _, _ = st.ClaimForLaunch(ctx, 5)
	if err := st.RecordUsageStart(ctx, c1, &UsageMeasurement{
		Pool: "p", Status: "ok", MeasuredAt: time.Now().UTC(), WeeklyRemainingPct: ptrFloat(80),
	}); err != nil {
		t.Fatalf("RecordUsageStart cancel: %v", err)
	}
	if _, err := st.CancelClaimed(ctx, c1.ID, c1.ClaimedBy, "cancelled by user"); err != nil {
		t.Fatalf("CancelClaimed: %v", err)
	}
	gotCancelled, _ := st.GetJob(ctx, c1.ID)
	if gotCancelled.UsageStart == nil || gotCancelled.UsageEnd != nil {
		t.Fatalf("CancelClaimed: want UsageStart kept and UsageEnd nil, got start=%+v end=%+v", gotCancelled.UsageStart, gotCancelled.UsageEnd)
	}
}

func TestRequeueOnRateLimitClearsUsage(t *testing.T) {
	e := newRequeueEnv(t, true, 3)
	e.add(CreateJobParams{RequestID: "rl-1", Title: "rl", Agent: "codex", Host: "h", Pool: "p"})
	c, _, _ := e.st.ClaimForLaunch(e.ctx, 5)
	m := &UsageMeasurement{Pool: "p", Status: "ok", MeasuredAt: time.Now().UTC(), WeeklyRemainingPct: ptrFloat(80)}
	if err := e.st.RecordUsageStart(e.ctx, c, m); err != nil {
		t.Fatalf("RecordUsageStart: %v", err)
	}
	if err := e.st.RecordUsageEnd(e.ctx, c, m); err != nil {
		t.Fatalf("RecordUsageEnd: %v", err)
	}
	res, err := e.st.RequeueOnRateLimitWithRetryAfter(e.ctx, c.ID, c.ClaimedBy, "rate limit", "rate limit", "rate limit", nil)
	if err != nil || !res.Requeued {
		t.Fatalf("RequeueOnRateLimitWithRetryAfter: res=%+v err=%v", res, err)
	}
	if res.Job.UsageStart != nil || res.Job.UsageEnd != nil {
		t.Fatalf("expected usage cleared after rate-limit requeue, got start=%+v end=%+v", res.Job.UsageStart, res.Job.UsageEnd)
	}
}

func TestComputeUsageDelta(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	baseStart := func() *UsageMeasurement {
		return &UsageMeasurement{
			Pool:               "agy-gemini",
			Status:             "ok",
			MeasuredAt:         t0,
			WeeklyRemainingPct: ptrFloat(95.73),
			ShortRemainingPct:  ptrFloat(85.52),
			ResetAt:            ptrStr("2026-12-19T23:04:43Z"),
			ShortResetAt:       ptrStr("2026-12-13T04:00:00Z"),
			AccountFP:          ptrStr("fp1"),
			Granularity:        "fractional",
		}
	}
	baseEnd := func() *UsageMeasurement {
		return &UsageMeasurement{
			Pool:               "agy-gemini",
			Status:             "ok",
			MeasuredAt:         t0.Add(42500 * time.Millisecond),
			WeeklyRemainingPct: ptrFloat(94.23),
			ShortRemainingPct:  ptrFloat(83.02),
			ResetAt:            ptrStr("2026-12-19T23:04:43Z"),
			ShortResetAt:       ptrStr("2026-12-13T04:00:00Z"),
			AccountFP:          ptrStr("fp1"),
			Granularity:        "fractional",
		}
	}

	if d := ComputeUsageDelta(nil, baseEnd()); d != nil {
		t.Fatalf("expected nil delta when start is nil, got %+v", d)
	}
	if d := ComputeUsageDelta(baseStart(), nil); d != nil {
		t.Fatalf("expected nil delta when end is nil, got %+v", d)
	}

	// Normal fractional delta.
	d := ComputeUsageDelta(baseStart(), baseEnd())
	if d == nil || d.Reason != "" || d.DurationSeconds != 42.5 || d.Granularity != "fractional" {
		t.Fatalf("unexpected delta: %+v", d)
	}
	if d.WeeklyUsedPct == nil || *d.WeeklyUsedPct != 1.5 || d.ShortUsedPct == nil || *d.ShortUsedPct != 2.5 {
		t.Fatalf("unexpected pcts: %+v", d)
	}

	// Integer percent granularity preserved even when delta is 0.
	sInt, eInt := baseStart(), baseEnd()
	sInt.Granularity, eInt.Granularity = "integer_percent", "integer_percent"
	eInt.WeeklyRemainingPct = ptrFloat(95.73)
	dInt := ComputeUsageDelta(sInt, eInt)
	if dInt.Granularity != "integer_percent" || dInt.WeeklyUsedPct == nil || *dInt.WeeklyUsedPct != 0 {
		t.Fatalf("unexpected integer_percent delta: %+v", dInt)
	}

	// Incomplete measurement.
	eErr := baseEnd()
	eErr.Status = "timeout"
	if d := ComputeUsageDelta(baseStart(), eErr); d.Reason != "incomplete_measurement" || d.WeeklyUsedPct != nil || d.ShortUsedPct != nil {
		t.Fatalf("expected incomplete_measurement, got %+v", d)
	}

	// Pool mismatch.
	ePool := baseEnd()
	ePool.Pool = "agy-3p"
	if d := ComputeUsageDelta(baseStart(), ePool); d.Reason != "pool_mismatch" {
		t.Fatalf("expected pool_mismatch, got %+v", d)
	}

	// Account unknown.
	sNoFP := baseStart()
	sNoFP.AccountFP = nil
	if d := ComputeUsageDelta(sNoFP, baseEnd()); d.Reason != "account_unknown" {
		t.Fatalf("expected account_unknown, got %+v", d)
	}

	// Account mismatch.
	eOtherFP := baseEnd()
	eOtherFP.AccountFP = ptrStr("fp2")
	if d := ComputeUsageDelta(baseStart(), eOtherFP); d.Reason != "account_mismatch" {
		t.Fatalf("expected account_mismatch, got %+v", d)
	}

	// Reset crossed on short window while weekly remains valid.
	eCross := baseEnd()
	eCross.ShortResetAt = ptrStr("2026-12-13T09:00:00Z")
	dCross := ComputeUsageDelta(baseStart(), eCross)
	if dCross.WeeklyUsedPct == nil || *dCross.WeeklyUsedPct != 1.5 || dCross.ShortUsedPct != nil || dCross.ShortSkipReason != "reset_crossed" {
		t.Fatalf("expected weekly ok + short reset_crossed, got %+v", dCross)
	}

	// Reset unknown.
	eNoReset := baseEnd()
	eNoReset.ResetAt = nil
	dNoReset := ComputeUsageDelta(baseStart(), eNoReset)
	if dNoReset.WeeklyUsedPct != nil || dNoReset.WeeklySkipReason != "reset_at_unknown" {
		t.Fatalf("expected reset_at_unknown, got %+v", dNoReset)
	}

	// Value increased -> value_increased (never negative).
	eInc := baseEnd()
	eInc.WeeklyRemainingPct = ptrFloat(99.0)
	dInc := ComputeUsageDelta(baseStart(), eInc)
	if dInc.WeeklyUsedPct != nil || dInc.WeeklySkipReason != "value_increased" {
		t.Fatalf("expected value_increased, got %+v", dInc)
	}

	// Value missing.
	eMiss := baseEnd()
	eMiss.ShortRemainingPct = nil
	dMiss := ComputeUsageDelta(baseStart(), eMiss)
	if dMiss.ShortUsedPct != nil || dMiss.ShortSkipReason != "value_missing" {
		t.Fatalf("expected value_missing, got %+v", dMiss)
	}
}
