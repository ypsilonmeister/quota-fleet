package store

// Overlap detection, sample selection and per-step aggregation of pool consumption
// (#108, docs/29). The job detail, plan --dry-run and GET /usage/consumption share it, so
// that the same history cannot yield two different numbers.

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"time"
)

const maxOverlapJobIDs = 20

// Reasons a job is left out of the consumption statistics, in the order they are applied.
const (
	usageExcludedRetried       = "retried"
	usageExcludedNotComparable = "not_comparable"
	usageExcludedOverlapped    = "overlapped"
)

type usageQueryer interface {
	queryRower
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type poolResolver func(pool, agent, model string) string

type usageInterval struct {
	jobID      int64
	pool       string
	start, end time.Time
}

func (a usageInterval) overlaps(b usageInterval) bool {
	return a.jobID != b.jobID && a.pool == b.pool && !a.start.After(b.end) && !b.start.After(a.end)
}

// ownUsageInterval is the interval over which a job's delta was measured.
func ownUsageInterval(j *Job, resolve poolResolver) (usageInterval, bool) {
	if j.UsageStart == nil || j.UsageEnd == nil {
		return usageInterval{}, false
	}
	iv := usageInterval{jobID: j.ID, pool: usagePool(j, resolve)}
	iv.start = minNonZeroTime(j.ClaimedAt, ptrTime(j.UsageStart.MeasuredAt))
	end := j.CompletedAt
	if end == nil || end.IsZero() {
		end = ptrTime(j.UsageEnd.MeasuredAt)
	}
	iv.end = maxNonZeroTime(end, ptrTime(j.UsageEnd.MeasuredAt))
	return iv, !iv.start.IsZero() && !iv.end.IsZero()
}

func usagePool(j *Job, resolve poolResolver) string {
	if j.UsageStart != nil && j.UsageStart.Pool != "" {
		return j.UsageStart.Pool
	}
	return resolve(j.Pool, j.Agent, j.Model)
}

// loadUsageIntervals returns the intervals that may reach into [from, to]: the union of what
// jobs still records and of usage_intervals, which keeps the attempts jobs has erased.
// The SQL bounds are whole seconds, since formatTime's fraction has a variable width and does
// not sort as text; the exact comparison is made on time.Time.
func loadUsageIntervals(ctx context.Context, q usageQueryer, resolve poolResolver, now, from, to time.Time) ([]usageInterval, error) {
	const second = "2006-01-02T15:04:05"
	fromSec, toSec := from.UTC().Format(second), to.UTC().Format(second)

	var out []usageInterval
	rows, err := q.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE claimed_at IS NOT NULL AND status IN ('done', 'failed', 'cancelled', 'claimed')
		AND (status = 'claimed' OR substr(updated_at, 1, 19) >= ? OR substr(completed_at, 1, 19) >= ?)`, fromSec, fromSec)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		k, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		iv := usageInterval{jobID: k.ID, pool: usagePool(k, resolve)}
		var uStart, uEnd *time.Time
		if k.UsageStart != nil {
			uStart = ptrTime(k.UsageStart.MeasuredAt)
		}
		if k.UsageEnd != nil {
			uEnd = ptrTime(k.UsageEnd.MeasuredAt)
		}
		iv.start = minNonZeroTime(k.ClaimedAt, uStart)
		switch {
		case k.Status == StatusClaimed:
			iv.end = now
		case k.Status == StatusDone && k.CompletedAt != nil && !k.CompletedAt.IsZero():
			// updated_at moves again on delivery, long after the job stopped using the pool.
			iv.end = maxNonZeroTime(k.CompletedAt, uEnd)
		default:
			iv.end = maxNonZeroTime(k.CompletedAt, uEnd, &k.UpdatedAt)
		}
		out = append(out, iv)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	irows, err := q.QueryContext(ctx, `SELECT job_id, pool, started_at, ended_at FROM usage_intervals
		WHERE substr(started_at, 1, 19) <= ? AND (ended_at IS NULL OR substr(ended_at, 1, 19) >= ?)`, toSec, fromSec)
	if err != nil {
		return nil, err
	}
	defer irows.Close()
	for irows.Next() {
		var iv usageInterval
		var started string
		var ended sql.NullString
		if err := irows.Scan(&iv.jobID, &iv.pool, &started, &ended); err != nil {
			return nil, err
		}
		if iv.start, err = parseTime(started); err != nil {
			return nil, err
		}
		iv.end = now
		if ended.Valid {
			if iv.end, err = parseTime(ended.String); err != nil {
				return nil, err
			}
		}
		out = append(out, iv)
	}
	return out, irows.Err()
}

// overlappingJobIDs returns the other jobs that overlap self, ascending and without repeats.
func overlappingJobIDs(self usageInterval, others []usageInterval) []int64 {
	ids := []int64{}
	for _, o := range others {
		if self.overlaps(o) {
			ids = append(ids, o.jobID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// UsageOverlap reports the fleet jobs that used the same pool while job's delta was measured.
// It returns nil when the job has no measured interval, which is "not determined".
func (s *Store) UsageOverlap(ctx context.Context, job *Job) (*UsageOverlap, error) {
	if job == nil {
		return nil, ErrInvalidInput
	}
	self, ok := ownUsageInterval(job, s.cooldownPool)
	if !ok {
		return nil, nil
	}
	others, err := loadUsageIntervals(ctx, s.readDB, s.cooldownPool, s.preconditionNow(), self.start, self.end)
	if err != nil {
		return nil, err
	}
	ids := overlappingJobIDs(self, others)
	out := &UsageOverlap{Overlapped: len(ids) > 0, JobIDs: ids, JobCount: len(ids)}
	if len(ids) > maxOverlapJobIDs {
		out.JobIDs = ids[:maxOverlapJobIDs]
	}
	return out, nil
}

// usageSample is one done job with both measurements, classified.
type usageSample struct {
	job      *Job
	pool     string
	delta    *UsageDelta
	excluded string // "" or one of usageExcluded*
}

// usageWindow is where one window of an included job counts: exactly one field is set.
type usageWindow struct {
	sample    *float64
	unchanged bool
	skipped   string
}

func classifyUsageWindow(used *float64, unchanged bool, skip string) usageWindow {
	switch {
	case unchanged:
		return usageWindow{unchanged: true}
	case skip == "" && used != nil:
		return usageWindow{sample: used}
	}
	return usageWindow{skipped: skip}
}

func (u usageSample) weekly() usageWindow {
	return classifyUsageWindow(u.delta.WeeklyUsedPct, u.delta.WeeklyUnchanged, u.delta.WeeklySkipReason)
}

func (u usageSample) short() usageWindow {
	return classifyUsageWindow(u.delta.ShortUsedPct, u.delta.ShortUnchanged, u.delta.ShortSkipReason)
}

// classifyUsageJobs classifies the jobs of doneJobs that have both measurements.
func classifyUsageJobs(ctx context.Context, q usageQueryer, resolve poolResolver, now time.Time, doneJobs []*Job) ([]usageSample, error) {
	var samples []usageSample
	var from, to time.Time
	for _, j := range doneJobs {
		if j.UsageStart == nil || j.UsageEnd == nil {
			continue
		}
		u := usageSample{job: j, pool: usagePool(j, resolve), delta: ComputeUsageDelta(j.UsageStart, j.UsageEnd)}
		// Only the last attempt's measurements survive, so a retried job reads too low.
		var retried bool
		if err := q.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM signal_outbox WHERE job_id = ? AND src IN ('requeue', 'rate_limit_requeue', 'reset'))
			OR (SELECT count(*) FROM usage_intervals WHERE job_id = ?) >= 2`, j.ID, j.ID).Scan(&retried); err != nil {
			return nil, err
		}
		iv, ok := ownUsageInterval(j, resolve)
		switch {
		case retried || j.Attempts != 1:
			u.excluded = usageExcludedRetried
		case u.delta.Reason != "" || !ok:
			u.excluded = usageExcludedNotComparable
		default:
			from = minNonZeroTime(ptrTime(from), &iv.start)
			to = maxNonZeroTime(ptrTime(to), &iv.end)
		}
		samples = append(samples, u)
	}
	if from.IsZero() {
		return samples, nil
	}
	others, err := loadUsageIntervals(ctx, q, resolve, now, from, to)
	if err != nil {
		return nil, err
	}
	for i := range samples {
		if samples[i].excluded != "" {
			continue
		}
		self, _ := ownUsageInterval(samples[i].job, resolve)
		if len(overlappingJobIDs(self, others)) > 0 {
			samples[i].excluded = usageExcludedOverlapped
		}
	}
	return samples, nil
}

// UsageConsumptionReport aggregates measured pool consumption per step and model.
type UsageConsumptionReport struct {
	Limit           int                     `json:"limit"`
	ScannedDoneJobs int                     `json:"scanned_done_jobs"`
	MeasuredJobs    int                     `json:"measured_jobs"`
	Groups          []UsageConsumptionGroup `json:"groups"`
}

type UsageConsumptionKey struct {
	Step   string `json:"step"` // "" outside chains
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Pool   string `json:"pool"`
	Effort string `json:"effort"`
}

type UsageConsumptionExcluded struct {
	Retried       int `json:"retried"`
	NotComparable int `json:"not_comparable"`
	Overlapped    int `json:"overlapped"`
}

// UsageConsumptionWindow is one window's statistics. SampleCount, UnchangedCount and the
// Skipped counts add up to the group's jobs that were not excluded.
type UsageConsumptionWindow struct {
	PlanUsageWindowStats
	UnchangedCount int            `json:"unchanged_count"`
	Skipped        map[string]int `json:"skipped"`
}

type UsageConsumptionGroup struct {
	Key      UsageConsumptionKey      `json:"key"`
	JobCount int                      `json:"job_count"`
	Excluded UsageConsumptionExcluded `json:"excluded"`
	Weekly   UsageConsumptionWindow   `json:"weekly"`
	Short    UsageConsumptionWindow   `json:"short"`
}

type usageWindowAccum struct {
	vals      []float64
	unchanged int
	skipped   map[string]int
}

func (a *usageWindowAccum) add(w usageWindow) {
	switch {
	case w.sample != nil:
		a.vals = append(a.vals, *w.sample)
	case w.unchanged:
		a.unchanged++
	default:
		a.skipped[w.skipped]++
	}
}

func (a *usageWindowAccum) result() UsageConsumptionWindow {
	return UsageConsumptionWindow{
		PlanUsageWindowStats: computeUsageWindowStats(a.vals),
		UnchangedCount:       a.unchanged,
		Skipped:              a.skipped,
	}
}

// UsageConsumption aggregates the latest limit done jobs.
func (s *Store) UsageConsumption(ctx context.Context, limit int) (*UsageConsumptionReport, error) {
	out := &UsageConsumptionReport{Limit: limit, Groups: []UsageConsumptionGroup{}}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE status = 'done' ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var done []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		done = append(done, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	out.ScannedDoneJobs = len(done)

	samples, err := classifyUsageJobs(ctx, tx, s.cooldownPool, s.preconditionNow(), done)
	if err != nil {
		return nil, err
	}
	out.MeasuredJobs = len(samples)

	type accum struct {
		jobs          int
		excluded      UsageConsumptionExcluded
		weekly, short usageWindowAccum
	}
	groups := map[UsageConsumptionKey]*accum{}
	for _, u := range samples {
		key := UsageConsumptionKey{Agent: u.job.Agent, Model: u.job.Model, Pool: u.pool, Effort: u.job.Effort}
		if u.job.ChainRunID != "" {
			err := tx.QueryRowContext(ctx, `SELECT step FROM chain_steps WHERE run_id = ? AND seq = ?`,
				u.job.ChainRunID, u.job.ChainSeq).Scan(&key.Step)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		g := groups[key]
		if g == nil {
			g = &accum{weekly: usageWindowAccum{skipped: map[string]int{}}, short: usageWindowAccum{skipped: map[string]int{}}}
			groups[key] = g
		}
		g.jobs++
		switch u.excluded {
		case usageExcludedRetried:
			g.excluded.Retried++
		case usageExcludedNotComparable:
			g.excluded.NotComparable++
		case usageExcludedOverlapped:
			g.excluded.Overlapped++
		default:
			g.weekly.add(u.weekly())
			g.short.add(u.short())
		}
	}
	for key, g := range groups {
		out.Groups = append(out.Groups, UsageConsumptionGroup{
			Key: key, JobCount: g.jobs, Excluded: g.excluded,
			Weekly: g.weekly.result(), Short: g.short.result(),
		})
	}
	sort.Slice(out.Groups, func(i, j int) bool {
		a, b := out.Groups[i].Key, out.Groups[j].Key
		return slices.Compare([]string{a.Pool, a.Step, a.Agent, a.Model, a.Effort},
			[]string{b.Pool, b.Step, b.Agent, b.Model, b.Effort}) < 0
	})
	return out, nil
}
