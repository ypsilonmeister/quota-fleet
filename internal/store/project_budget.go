package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

// Per-project budgets (docs/29) read the same usage_intervals rows as the consumption
// statistics (#108), one per claim. They add the project and the boundary measurements, which
// jobs.usage_start/usage_end only keep for the latest attempt. Rows written before these
// columns existed have no start_json and are not attributed.
var projectBudgetColumns = []string{"project", "start_json", "end_json"}

// usageLookback bounds the rows read: one weekly window plus a day.
const usageLookback = 8 * 24 * time.Hour

// ensureProjectBudgetSchema runs after usage_intervals is created.
func ensureProjectBudgetSchema(ctx context.Context, db *sql.DB) error {
	if err := ensureJobsColumn(ctx, db, "project", `ALTER TABLE jobs ADD COLUMN project TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	for _, col := range projectBudgetColumns {
		if err := ensureTableColumn(ctx, db, "usage_intervals", col, `ALTER TABLE usage_intervals ADD COLUMN `+col+` TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

// MatchProject is the idempotency rule for a resend. A resend that names no project matches;
// callers pass the value after inheritance from the parent.
func MatchProject(existing string, p CreateJobParams) error {
	if v := strings.TrimSpace(p.Project); !p.ProjectInherited && v != "" && v != existing {
		return fmt.Errorf("%w: request_id %s is registered with a different project", ErrConflict, p.RequestID)
	}
	return nil
}

// openUsageIntervalTx records the start of a claim. started_at is the earlier of the claim and
// the start measurement, as the overlap detection needs; budgets use the measurement's time.
func (s *Store) openUsageIntervalTx(ctx context.Context, conn *sql.Conn, job *Job, m *UsageMeasurement, raw string) error {
	pool := m.Pool
	if pool == "" {
		pool = s.cooldownPool(job.Pool, job.Agent, job.Model)
	}
	startedAt := minNonZeroTime(job.ClaimedAt, ptrTime(m.MeasuredAt))
	if startedAt.IsZero() {
		startedAt = s.preconditionNow()
	}
	_, err := conn.ExecContext(ctx, `
		INSERT INTO usage_intervals (job_id, claim_nonce, project, pool, started_at, start_json)
		SELECT id, ?, project, ?, ?, ? FROM jobs WHERE id = ?
		ON CONFLICT (job_id, claim_nonce) DO UPDATE SET project = excluded.project, pool = excluded.pool,
			started_at = excluded.started_at, start_json = excluded.start_json, ended_at = NULL, end_json = ''
	`, m.ClaimNonce, pool, formatTime(startedAt), raw, job.ID)
	return err
}

// recordUsageIntervalEndTx keeps the end measurement. ended_at stays for the trigger: the claim
// holds the pool until it is left. It may match no row: a job claimed before the upgrade has none.
func recordUsageIntervalEndTx(ctx context.Context, conn *sql.Conn, jobID int64, claimNonce, raw string) error {
	_, err := conn.ExecContext(ctx, `UPDATE usage_intervals SET end_json = ? WHERE job_id = ? AND claim_nonce = ?`,
		raw, jobID, claimNonce)
	return err
}

// ProjectBudgetMode returns quota.project_budget.mode.
func (s *Store) ProjectBudgetMode() string {
	if s.config == nil {
		return config.ProjectBudgetOff
	}
	return s.config.Quota.ProjectBudget.EffectiveMode()
}

// ProjectAllowed reports whether a new registration may name project (docs/29).
func (s *Store) ProjectAllowed(project string) bool {
	return config.ProjectAllowed(project, s.ProjectBudgetMode(), s.Projects(), s.ProjectLimits())
}

// ProjectLimits returns scheduling.project_limits.
func (s *Store) ProjectLimits() config.ProjectLimitsConfig {
	if s.config == nil {
		return config.ProjectLimitsConfig{}
	}
	return s.config.Scheduling.ProjectLimits
}

// Projects returns the declared projects.
func (s *Store) Projects() map[string]config.ProjectConfig {
	if s.config == nil {
		return nil
	}
	return s.config.Projects
}

func (s *Store) enforceProjectBudget() bool {
	return s.ProjectBudgetMode() == config.ProjectBudgetEnforce
}

// ProjectBudgets is the consumption of the budgeted pools at one time. A nil value reaches nothing.
type ProjectBudgets struct {
	projects map[string]config.ProjectConfig
	pools    map[string]quota.PoolUsage
}

// Reached returns the pools in which project reached its cap.
func (b *ProjectBudgets) Reached(project string) map[string]quota.BudgetState {
	if b == nil || project == "" {
		return nil
	}
	var out map[string]quota.BudgetState
	for pool, budget := range b.projects[project].Budgets {
		usage := b.pools[pool]
		u, ok := usage.Projects[project]
		if usage.Status == quota.UsageNoData || !ok || !quota.BudgetReached(u.Used, budget.WeeklyPercent) {
			continue
		}
		if out == nil {
			out = map[string]quota.BudgetState{}
		}
		out[pool] = quota.BudgetState{Project: project, Pool: pool, Cap: budget.WeeklyPercent, Used: u.Used, ResetAt: u.ResetAt}
	}
	return out
}

// ProjectBudgets computes the consumption of every budgeted pool at now.
func (s *Store) ProjectBudgets(ctx context.Context, now time.Time) (*ProjectBudgets, error) {
	return s.projectBudgets(ctx, s.readDB, now)
}

func (s *Store) projectBudgets(ctx context.Context, db hostGateReader, now time.Time) (*ProjectBudgets, error) {
	out := &ProjectBudgets{projects: s.Projects(), pools: map[string]quota.PoolUsage{}}
	var pools []string
	for _, p := range out.projects {
		for pool := range p.Budgets {
			if !slices.Contains(pools, pool) {
				pools = append(pools, pool)
			}
		}
	}
	for _, pool := range pools {
		attempts, err := usageAttempts(ctx, db, pool, now)
		if err != nil {
			return nil, err
		}
		out.pools[pool] = quota.ComputePoolUsage(attempts, now)
	}
	return out, nil
}

// PoolUsages computes the consumption of every pool with a recent attempt or a budget.
func (s *Store) PoolUsages(ctx context.Context, now time.Time) (map[string]quota.PoolUsage, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT DISTINCT pool FROM usage_intervals WHERE start_json <> '' AND (ended_at IS NULL OR ended_at >= ?)`,
		formatTime(now.Add(-usageLookback)))
	if err != nil {
		return nil, err
	}
	var pools []string
	for rows.Next() {
		var pool string
		if err := rows.Scan(&pool); err != nil {
			rows.Close()
			return nil, err
		}
		pools = append(pools, pool)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, p := range s.Projects() {
		for pool := range p.Budgets {
			if !slices.Contains(pools, pool) {
				pools = append(pools, pool)
			}
		}
	}
	out := make(map[string]quota.PoolUsage, len(pools))
	for _, pool := range pools {
		attempts, err := usageAttempts(ctx, s.readDB, pool, now)
		if err != nil {
			return nil, err
		}
		out[pool] = quota.ComputePoolUsage(attempts, now)
	}
	return out, nil
}

func usageAttempts(ctx context.Context, db hostGateReader, pool string, now time.Time) ([]quota.UsageAttempt, error) {
	rows, err := db.QueryContext(ctx, `SELECT job_id, project, started_at, COALESCE(ended_at, ''), start_json, end_json
		FROM usage_intervals WHERE pool = ? AND start_json <> '' AND (ended_at IS NULL OR ended_at >= ?)
		ORDER BY job_id, claim_nonce`,
		pool, formatTime(now.Add(-usageLookback)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []quota.UsageAttempt
	for rows.Next() {
		var a quota.UsageAttempt
		var started, ended, start, end string
		if err := rows.Scan(&a.JobID, &a.Project, &started, &ended, &start, &end); err != nil {
			return nil, err
		}
		if a.StartedAt, err = parseTime(started); err != nil {
			return nil, err
		}
		if ended != "" {
			if a.EndedAt, err = parseTime(ended); err != nil {
				return nil, err
			}
		}
		a.Start, a.End = budgetSample(start), budgetSample(end)
		if a.Start != nil && !a.Start.MeasuredAt.IsZero() {
			a.StartedAt = a.Start.MeasuredAt
		}
		if a.End != nil && !a.End.MeasuredAt.IsZero() {
			a.EndedAt = a.End.MeasuredAt
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// budgetSample decodes a stored measurement; an unreadable one counts as missing.
func budgetSample(raw string) *quota.UsageSample {
	var m UsageMeasurement
	if raw == "" || json.Unmarshal([]byte(raw), &m) != nil {
		return nil
	}
	out := &quota.UsageSample{OK: m.Status == "ok", MeasuredAt: m.MeasuredAt, WeeklyRemaining: m.WeeklyRemainingPct}
	if m.AccountFP != nil {
		out.AccountFP = *m.AccountFP
	}
	if m.ResetAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, *m.ResetAt); err == nil {
			out.ResetAt = t
		}
	}
	return out
}

func init() {
	// jobs.project is also migrated here, but registered once in scheduling.go to avoid duplication.
	registerInspectColumns("usage_intervals", map[string]string{
		"never": "project start_json end_json",
	})
}
