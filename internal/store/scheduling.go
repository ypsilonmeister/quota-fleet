package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// Job priorities (docs/29). "" is normal.
const (
	PriorityUrgent     = "urgent"
	PriorityNormal     = "normal"
	PriorityBackground = "background"
)

// ValidateScheduling trims project and priority in place and rejects unknown values. An
// explicit "normal" is kept so that a resend can be compared; storage uses "".
func ValidateScheduling(p *CreateJobParams) error {
	p.Project, p.Priority = strings.TrimSpace(p.Project), strings.TrimSpace(p.Priority)
	if p.Project != "" && !config.ValidProjectName(p.Project) {
		return fmt.Errorf("%w: project must match ^[a-z0-9][a-z0-9._-]{0,63}$ (got %q)", ErrInvalidInput, p.Project)
	}
	switch p.Priority {
	case "", PriorityUrgent, PriorityNormal, PriorityBackground:
		return nil
	}
	return fmt.Errorf("%w: priority must be urgent, normal or background (got %q)", ErrInvalidInput, p.Priority)
}

func storedPriority(v string) string {
	if v = strings.TrimSpace(v); v == PriorityNormal {
		return ""
	}
	return v
}

// MatchScheduling applies the single-job resend rule: an omitted value is accepted, an
// explicit value must equal the saved one.
func MatchScheduling(project, priority string, p CreateJobParams) error {
	if err := MatchProject(project, p); err != nil {
		return err
	}
	if strings.TrimSpace(p.Priority) != "" && storedPriority(p.Priority) != storedPriority(priority) {
		return fmt.Errorf("%w: request_id is already registered with a different priority", ErrConflict)
	}
	return nil
}

func matchJobScheduling(ctx context.Context, q queryRower, jobID int64, p CreateJobParams) error {
	if strings.TrimSpace(p.Project) == "" && strings.TrimSpace(p.Priority) == "" {
		return nil
	}
	var project, priority string
	if err := q.QueryRowContext(ctx, `SELECT project, priority FROM jobs WHERE id=?`, jobID).Scan(&project, &priority); err != nil {
		return err
	}
	return MatchScheduling(project, priority, p)
}

// inheritProject fills an omitted project from the parent job. Priority is deliberately not
// inherited: a child of an urgent job must not bypass the scope that urgent requires.
func inheritProject(ctx context.Context, q queryRower, p CreateJobParams) (CreateJobParams, error) {
	if p.Project != "" || p.ParentID == nil {
		return p, nil
	}
	err := q.QueryRowContext(ctx, `SELECT project FROM jobs WHERE id=?`, *p.ParentID).Scan(&p.Project)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil // the insert reports the missing parent
	}
	return p, err
}

// ProjectLimitsMode returns off, report-only or enforce.
func (s *Store) ProjectLimitsMode() string { return s.config.ProjectLimitsMode() }

// PriorityMode returns off, report-only or enforce.
func (s *Store) PriorityMode() string { return s.config.PriorityMode() }

// SchedulingActive reports whether either scheduling feature is on.
func (s *Store) SchedulingActive() bool {
	return s.ProjectLimitsMode() != config.SchedulingOff || s.PriorityMode() != config.SchedulingOff
}

// projectUsage counts claimed jobs per project, including attempts on isolated hosts: they
// may still be running, so leaving them out could exceed the limit on recovery.
func projectUsage(ctx context.Context, q hostGateReader) (map[string]int, error) {
	rows, err := q.QueryContext(ctx, `SELECT project, COUNT(*) FROM jobs WHERE status='claimed' AND project<>'' GROUP BY project`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var project string
		var n int
		if err := rows.Scan(&project, &n); err != nil {
			return nil, err
		}
		out[project] = n
	}
	return out, rows.Err()
}

func (s *Store) projectFull(used map[string]int, project string) bool {
	limit, ok := s.config.ProjectLimit(project)
	return ok && used[project] >= limit
}

// projectAtLimit is projectFull under enforced limits, read in the caller's transaction.
func (s *Store) projectAtLimit(ctx context.Context, q hostGateReader, project string) (bool, error) {
	if s.ProjectLimitsMode() != config.SchedulingEnforce || project == "" {
		return false, nil
	}
	used, err := projectUsage(ctx, q)
	return s.projectFull(used, project), err
}

// awaitingProbe reports whether pool is past its cooldown but has not recovered yet.
func (s *Store) awaitingProbe(ctx context.Context, q queryRower, pool string, now time.Time) (bool, error) {
	if pool == "" || !s.enforceCooldown() {
		return false, nil
	}
	if _, enabled := s.CooldownPolicy(pool); !enabled {
		return false, nil
	}
	c, err := scanCooldown(q.QueryRowContext(ctx, "SELECT "+cooldownColumns+" FROM pool_cooldowns WHERE pool=? AND cleared_at IS NULL", pool))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && !c.Active(now) && c.ConsecutiveHits > 0, err
}

// effectivePriority raises the level by one for every aging period waited, up to urgent.
// aging <= 0 disables it. The wait counts from created_at, which is also the FIFO key, so
// jobs of one priority stay in FIFO order.
func effectivePriority(priority string, created, now time.Time, aging time.Duration) int {
	level := 1
	switch priority {
	case PriorityUrgent:
		level = 2
	case PriorityBackground:
		level = 0
	}
	if aging > 0 && !created.IsZero() && now.After(created) {
		level += int(min(now.Sub(created)/aging, 2))
	}
	return min(level, 2)
}

func priorityName(level int) string {
	return [...]string{PriorityBackground, PriorityNormal, PriorityUrgent}[level]
}

// SortHeldByPriority orders holds (given oldest first) by effective priority.
func (s *Store) SortHeldByPriority(held []*HeldJob, now time.Time, withAging bool) {
	aging := time.Duration(0)
	if withAging {
		aging = s.config.PriorityAging()
	}
	slices.SortStableFunc(held, func(a, b *HeldJob) int {
		return effectivePriority(b.Payload.Priority, b.CreatedAt, now, aging) -
			effectivePriority(a.Payload.Priority, a.CreatedAt, now, aging)
	})
}

// ProjectStatus is one project's usage for status, metadata and doctor output.
type ProjectStatus struct {
	Project string `json:"project"`
	Used    int    `json:"used"`
	Limit   *int   `json:"limit,omitempty"`
	Queued  int    `json:"queued"`
	Held    int    `json:"held"`
}

// SchedulingStatus is omitted entirely while both features are off.
type SchedulingStatus struct {
	ProjectLimitsMode string          `json:"project_limits_mode"`
	PriorityMode      string          `json:"priority_mode"`
	Projects          []ProjectStatus `json:"projects"`
}

// SchedulingStatus returns nil while scheduling is off.
func (s *Store) SchedulingStatus(ctx context.Context) (*SchedulingStatus, error) {
	if !s.SchedulingActive() {
		return nil, nil
	}
	projects := map[string]*ProjectStatus{}
	get := func(name string) *ProjectStatus {
		p := projects[name]
		if p == nil {
			p = &ProjectStatus{Project: name}
			if n, ok := s.config.ProjectLimit(name); ok {
				p.Limit = &n
			}
			projects[name] = p
		}
		return p
	}
	for name := range s.config.Scheduling.ProjectLimits.MaxClaimed {
		get(name)
	}
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT project, status, COUNT(*) FROM jobs WHERE status IN ('claimed','queued') AND project<>'' GROUP BY project, status
		UNION ALL
		SELECT coalesce(json_extract(payload_json,'$.project'),''), 'held', COUNT(*) FROM held_jobs
		WHERE status='held' AND json_valid(payload_json) GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, status string
		var n int
		if err := rows.Scan(&name, &status, &n); err != nil {
			return nil, err
		}
		if name == "" {
			continue
		}
		switch p := get(name); status {
		case "claimed":
			p.Used = n
		case "queued":
			p.Queued = n
		default:
			p.Held = n
		}
	}
	out := &SchedulingStatus{ProjectLimitsMode: s.ProjectLimitsMode(), PriorityMode: s.PriorityMode(), Projects: []ProjectStatus{}}
	for _, p := range projects {
		out.Projects = append(out.Projects, *p)
	}
	slices.SortFunc(out.Projects, func(a, b ProjectStatus) int { return strings.Compare(a.Project, b.Project) })
	return out, rows.Err()
}

// ProjectWarning returns "project_not_configured" for a label that no limit names while
// project limits are on. It helps to notice typos; the registration still succeeds.
func (s *Store) ProjectWarning(project string) string {
	if project == "" || s.ProjectLimitsMode() == config.SchedulingOff {
		return ""
	}
	if _, ok := s.config.ProjectLimit(project); ok {
		return ""
	}
	return "project_not_configured"
}

const schedulingSchemaSQL = `
CREATE TABLE IF NOT EXISTS schedule_decisions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	decided_at TEXT NOT NULL,
	kind TEXT NOT NULL,
	job_id INTEGER NULL,
	project TEXT NOT NULL DEFAULT '',
	priority TEXT NOT NULL DEFAULT '',
	effective_priority TEXT NOT NULL DEFAULT '',
	waited_ms INTEGER NULL,
	project_used INTEGER NULL,
	project_limit INTEGER NULL,
	fifo_job_id INTEGER NULL,
	limit_job_id INTEGER NULL,
	shadow_job_id INTEGER NULL,
	strict_job_id INTEGER NULL,
	pool TEXT NOT NULL DEFAULT '',
	held_id TEXT NOT NULL DEFAULT '',
	fifo_held_id TEXT NOT NULL DEFAULT '',
	shadow_held_id TEXT NOT NULL DEFAULT '',
	strict_held_id TEXT NOT NULL DEFAULT '',
	limits_mode TEXT NOT NULL,
	priority_mode TEXT NOT NULL,
	traces_json TEXT NOT NULL DEFAULT '{}'
)`

func ensureSchedulingSchema(ctx context.Context, db *sql.DB) error {
	for _, col := range []string{"project", "priority"} {
		if err := ensureJobsColumn(ctx, db, col, `ALTER TABLE jobs ADD COLUMN `+col+` TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, schedulingSchemaSQL)
	return err
}

func init() {
	registerInspectColumns("schedule_decisions", map[string]string{
		"default": "id decided_at kind job_id project priority effective_priority waited_ms project_used project_limit " +
			"fifo_job_id limit_job_id shadow_job_id strict_job_id pool held_id fifo_held_id shadow_held_id strict_held_id " +
			"limits_mode priority_mode",
		"never": "traces_json",
	})
	// jobs.project is classified as "default" per docs/29-project-scheduling.md:71 and
	// internal/inspect/sections.go:208 (matching schedule_decisions.project). project_budget.go
	// also runs ALTER TABLE jobs ADD COLUMN project, so it is registered once here.
	registerInspectColumns("jobs", map[string]string{
		"default": "project priority",
	})
}
