package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

func ensureUsageColumns(ctx context.Context, db *sql.DB) error {
	for _, col := range []string{"usage_start", "usage_end"} {
		if err := ensureJobsColumn(ctx, db, col, `ALTER TABLE jobs ADD COLUMN `+col+` TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

// usageIntervalSchemaSQL keeps the measured interval of every claim. requeue and reset erase
// claimed_at and the measurements from jobs, but the attempt still consumed the pool (#108).
const usageIntervalSchemaSQL = `
CREATE TABLE IF NOT EXISTS usage_intervals (
    job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    claim_nonce TEXT NOT NULL,
    pool TEXT NOT NULL,
    started_at TEXT NOT NULL,
    ended_at TEXT NULL,
    PRIMARY KEY (job_id, claim_nonce)
);
CREATE INDEX IF NOT EXISTS idx_usage_intervals_pool ON usage_intervals(pool);
CREATE TRIGGER IF NOT EXISTS trg_usage_intervals_close
AFTER UPDATE OF status, claimed_by ON jobs
FOR EACH ROW
WHEN OLD.status = 'claimed'
    AND (NEW.status <> 'claimed' OR NEW.claimed_by <> OLD.claimed_by)
BEGIN
    UPDATE usage_intervals SET ended_at = NEW.updated_at
    WHERE job_id = NEW.id AND ended_at IS NULL;
END;
`

func decodeUsageMeasurement(raw string) (*UsageMeasurement, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var m UsageMeasurement
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func cloneUsageMeasurement(m *UsageMeasurement) *UsageMeasurement {
	if m == nil {
		return nil
	}
	cp := *m
	if m.WeeklyRemainingPct != nil {
		v := *m.WeeklyRemainingPct
		cp.WeeklyRemainingPct = &v
	}
	if m.ShortRemainingPct != nil {
		v := *m.ShortRemainingPct
		cp.ShortRemainingPct = &v
	}
	if m.ResetAt != nil {
		v := *m.ResetAt
		cp.ResetAt = &v
	}
	if m.ShortResetAt != nil {
		v := *m.ShortResetAt
		cp.ShortResetAt = &v
	}
	if m.AccountFP != nil {
		v := *m.AccountFP
		cp.AccountFP = &v
	}
	return &cp
}

// RecordUsageStart persists the start-boundary pool usage measurement for a claimed job
// and clears any stale usage_end from a previous attempt under a claim-token CAS guard.
func (s *Store) RecordUsageStart(ctx context.Context, job *Job, m *UsageMeasurement) error {
	if job == nil || m == nil {
		return ErrInvalidInput
	}
	cp := cloneUsageMeasurement(m)
	cp.ClaimNonce = ClaimNonce(job.ClaimedBy)
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx,
			`UPDATE jobs SET usage_start = ?, usage_end = '' WHERE id = ? AND status = 'claimed' AND claimed_by = ?`,
			string(raw), job.ID, job.ClaimedBy,
		)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			// An orphan ledger row would distort the attribution of other attempts.
			return cmp.Or(err, fmt.Errorf("%w: job %d is no longer claimed", ErrConflict, job.ID))
		}
		return s.openUsageIntervalTx(ctx, conn, job, cp, string(raw))
	})
	if err != nil {
		return err
	}
	job.UsageStart = cp
	job.UsageEnd = nil
	return nil
}

// RecordUsageEnd persists the end-boundary pool usage measurement for a claimed job
// under a claim-token CAS guard.
func (s *Store) RecordUsageEnd(ctx context.Context, job *Job, m *UsageMeasurement) error {
	if job == nil || m == nil {
		return ErrInvalidInput
	}
	cp := cloneUsageMeasurement(m)
	cp.ClaimNonce = ClaimNonce(job.ClaimedBy)
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := verifyHostClaim(ctx, conn, job); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx,
			`UPDATE jobs SET usage_end = ? WHERE id = ? AND status = 'claimed' AND claimed_by = ?`,
			string(raw), job.ID, job.ClaimedBy,
		)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return cmp.Or(err, fmt.Errorf("%w: job %d is no longer claimed", ErrConflict, job.ID))
		}
		return recordUsageIntervalEndTx(ctx, conn, job.ID, cp.ClaimNonce, string(raw))
	})
	if err != nil {
		return err
	}
	job.UsageEnd = cp
	return nil
}

// ComputeUsageDelta derives the pool quota consumption between start and end measurements.
// It returns nil when either boundary measurement is absent, and suppresses numeric deltas
// (populating Reason or per-window SkipReason) whenever comparability cannot be established.
func ComputeUsageDelta(start, end *UsageMeasurement) *UsageDelta {
	if start == nil || end == nil {
		return nil
	}
	var dur float64
	if !start.MeasuredAt.IsZero() && !end.MeasuredAt.IsZero() {
		dur = math.Round(end.MeasuredAt.Sub(start.MeasuredAt).Seconds()*1000) / 1000
	}
	if start.Status != "ok" || end.Status != "ok" {
		return &UsageDelta{
			DurationSeconds: dur,
			Reason:          "incomplete_measurement",
		}
	}
	if start.Pool == "" || start.Pool != end.Pool {
		return &UsageDelta{
			DurationSeconds: dur,
			Reason:          "pool_mismatch",
		}
	}
	if start.AccountFP == nil || end.AccountFP == nil || *start.AccountFP == "" || *end.AccountFP == "" {
		return &UsageDelta{
			DurationSeconds: dur,
			Reason:          "account_unknown",
		}
	}
	if *start.AccountFP != *end.AccountFP {
		return &UsageDelta{
			DurationSeconds: dur,
			Reason:          "account_mismatch",
		}
	}

	var granularity string
	if start.Granularity == "integer_percent" || end.Granularity == "integer_percent" {
		granularity = "integer_percent"
	} else if start.Granularity == "fractional" && end.Granularity == "fractional" {
		granularity = "fractional"
	}

	weeklyUsed, weeklySkip := computeWindowUsageDelta(start.WeeklyRemainingPct, end.WeeklyRemainingPct, start.ResetAt, end.ResetAt)
	shortUsed, shortSkip := computeWindowUsageDelta(start.ShortRemainingPct, end.ShortRemainingPct, start.ShortResetAt, end.ShortResetAt)

	return &UsageDelta{
		AccountFP:        *start.AccountFP,
		DurationSeconds:  dur,
		WeeklyUsedPct:    weeklyUsed,
		ShortUsedPct:     shortUsed,
		Granularity:      granularity,
		WeeklySkipReason: weeklySkip,
		ShortSkipReason:  shortSkip,
		WeeklyUnchanged:  weeklyUsed != nil && *weeklyUsed == 0,
		ShortUnchanged:   shortUsed != nil && *shortUsed == 0,
	}
}

func computeWindowUsageDelta(startPct, endPct *float64, startReset, endReset *string) (*float64, string) {
	if startPct == nil || endPct == nil {
		return nil, "value_missing"
	}
	if startReset == nil || endReset == nil || *startReset == "" || *endReset == "" {
		return nil, "reset_at_unknown"
	}
	if !sameResetTimestamp(*startReset, *endReset) {
		return nil, "reset_crossed"
	}
	if *endPct > *startPct {
		return nil, "value_increased"
	}
	used := math.Round((*startPct-*endPct)*10000) / 10000
	return &used, ""
}

func sameResetTimestamp(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		return ta.Equal(tb)
	}
	return a == b
}

func init() {
	registerInspectColumns("usage_intervals", map[string]string{
		"never": "job_id claim_nonce pool started_at ended_at",
	})
}
