package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Per-model consumption statistics (Issue #211, docs/28).

const usageStatsSchema = `
CREATE TABLE IF NOT EXISTS usage_stats (
	pool TEXT NOT NULL,
	agent TEXT NOT NULL,
	model TEXT NOT NULL,
	effort TEXT NOT NULL,
	step_kind TEXT NOT NULL,
	solo_weekly_n INTEGER NOT NULL, solo_weekly_median REAL NOT NULL, solo_weekly_max REAL NOT NULL,
	solo_short_n INTEGER NOT NULL, solo_short_median REAL NOT NULL, solo_short_max REAL NOT NULL,
	all_weekly_n INTEGER NOT NULL, all_weekly_median REAL NOT NULL, all_weekly_max REAL NOT NULL,
	all_short_n INTEGER NOT NULL, all_short_median REAL NOT NULL, all_short_max REAL NOT NULL,
	granularity TEXT NOT NULL,
	computed_at TEXT NOT NULL,
	PRIMARY KEY (pool, agent, model, effort, step_kind)
);`

// WindowStat summarizes the percentage points one window lost per job.
type WindowStat struct {
	N      int     `json:"n"`
	Median float64 `json:"median"`
	Max    float64 `json:"max"`
}

// UsageStat is one (pool, agent, model, effort, step_kind) group. Solo counts only jobs
// that did not overlap another job of the same pool; All counts solo and mixed.
type UsageStat struct {
	Pool        string     `json:"pool"`
	Agent       string     `json:"agent"`
	Model       string     `json:"model"`
	Effort      string     `json:"effort"`
	StepKind    string     `json:"step_kind"`
	SoloWeekly  WindowStat `json:"solo_weekly"`
	SoloShort   WindowStat `json:"solo_short"`
	AllWeekly   WindowStat `json:"all_weekly"`
	AllShort    WindowStat `json:"all_short"`
	Granularity string     `json:"granularity"`
	ComputedAt  time.Time  `json:"computed_at"`
}

// UsageSampleJob is a job with the chain step it ran, if any.
type UsageSampleJob struct {
	Job   *Job
	Step  string
	Round int
}

// LaunchPoint is the start of one launch attempt.
type LaunchPoint struct {
	JobID     int64
	CreatedAt time.Time
}

// AttemptInterval is one row of usage_intervals: the pool one claim of a job occupied. It
// outlives a requeue, unlike the measurements on the job. A zero End is still open.
type AttemptInterval struct {
	JobID      int64
	ClaimNonce string
	Pool       string
	Start, End time.Time
}

// LoadUsageSamples returns every job with its chain step, every launch attempt in launch
// order per job, and the recorded interval of every claim (#108).
func (s *Store) LoadUsageSamples(ctx context.Context) ([]UsageSampleJob, []LaunchPoint, []AttemptInterval, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	jobs, err := queryJobs(ctx, tx, `SELECT `+jobColumns+` FROM jobs ORDER BY id`)
	if err != nil {
		return nil, nil, nil, err
	}
	type stepRef struct {
		step  string
		round int
	}
	steps := map[int64]stepRef{}
	rows, err := tx.QueryContext(ctx, `SELECT job_id, step, round FROM chain_steps WHERE job_id IS NOT NULL`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id  int64
			ref stepRef
		)
		if err := rows.Scan(&id, &ref.step, &ref.round); err != nil {
			return nil, nil, nil, err
		}
		steps[id] = ref
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	out := make([]UsageSampleJob, 0, len(jobs))
	for _, j := range jobs {
		ref := steps[j.ID]
		out = append(out, UsageSampleJob{Job: j, Step: ref.step, Round: ref.round})
	}

	points, err := tx.QueryContext(ctx, `SELECT job_id, created_at FROM launch_attempts ORDER BY job_id, created_at, rowid`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer points.Close()
	var launches []LaunchPoint
	for points.Next() {
		var (
			p   LaunchPoint
			raw string
		)
		if err := points.Scan(&p.JobID, &raw); err != nil {
			return nil, nil, nil, err
		}
		if p.CreatedAt, err = parseTime(raw); err != nil {
			return nil, nil, nil, fmt.Errorf("parse launch attempt created_at: %w", err)
		}
		launches = append(launches, p)
	}
	if err := points.Err(); err != nil {
		return nil, nil, nil, err
	}

	rows, err = tx.QueryContext(ctx, `SELECT job_id, claim_nonce, pool, started_at, ended_at FROM usage_intervals`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	var intervals []AttemptInterval
	for rows.Next() {
		var (
			a       AttemptInterval
			started string
			ended   sql.NullString
		)
		if err := rows.Scan(&a.JobID, &a.ClaimNonce, &a.Pool, &started, &ended); err != nil {
			return nil, nil, nil, err
		}
		if a.Start, err = parseTime(started); err != nil {
			return nil, nil, nil, fmt.Errorf("parse usage interval started_at: %w", err)
		}
		if ended.Valid {
			if a.End, err = parseTime(ended.String); err != nil {
				return nil, nil, nil, fmt.Errorf("parse usage interval ended_at: %w", err)
			}
		}
		intervals = append(intervals, a)
	}
	return out, launches, intervals, rows.Err()
}

// ReplaceUsageStats swaps the whole table in one transaction.
func (s *Store) ReplaceUsageStats(ctx context.Context, stats []UsageStat) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM usage_stats`); err != nil {
			return err
		}
		for _, u := range stats {
			if _, err := conn.ExecContext(ctx, `INSERT INTO usage_stats VALUES (?,?,?,?,?, ?,?,?, ?,?,?, ?,?,?, ?,?,?, ?,?)`,
				u.Pool, u.Agent, u.Model, u.Effort, u.StepKind,
				u.SoloWeekly.N, u.SoloWeekly.Median, u.SoloWeekly.Max,
				u.SoloShort.N, u.SoloShort.Median, u.SoloShort.Max,
				u.AllWeekly.N, u.AllWeekly.Median, u.AllWeekly.Max,
				u.AllShort.N, u.AllShort.Median, u.AllShort.Max,
				u.Granularity, formatTime(u.ComputedAt)); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListUsageStats returns the saved statistics in key order.
func (s *Store) ListUsageStats(ctx context.Context) ([]UsageStat, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT * FROM usage_stats ORDER BY pool, agent, model, effort, step_kind`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageStat{}
	for rows.Next() {
		var (
			u   UsageStat
			raw string
		)
		if err := rows.Scan(&u.Pool, &u.Agent, &u.Model, &u.Effort, &u.StepKind,
			&u.SoloWeekly.N, &u.SoloWeekly.Median, &u.SoloWeekly.Max,
			&u.SoloShort.N, &u.SoloShort.Median, &u.SoloShort.Max,
			&u.AllWeekly.N, &u.AllWeekly.Median, &u.AllWeekly.Max,
			&u.AllShort.N, &u.AllShort.Median, &u.AllShort.Max,
			&u.Granularity, &raw); err != nil {
			return nil, err
		}
		if u.ComputedAt, err = parseTime(raw); err != nil {
			return nil, fmt.Errorf("parse usage_stats computed_at: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func init() {
	registerInspectColumns("usage_stats", map[string]string{
		"never": "pool agent model effort step_kind solo_weekly_n solo_weekly_median " +
			"solo_weekly_max solo_short_n solo_short_median solo_short_max all_weekly_n all_weekly_median all_weekly_max " +
			"all_short_n all_short_median all_short_max granularity computed_at",
	})
}
