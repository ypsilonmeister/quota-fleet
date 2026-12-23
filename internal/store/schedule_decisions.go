package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// Fixed width, so that the text order of decided_at is the time order.
const scheduleTimeFormat = "2006-01-02T15:04:05.000000000Z"

// ScheduleDecision is one row of schedule_decisions (docs/29).
type ScheduleDecision struct {
	ID                int64                      `json:"id"`
	DecidedAt         time.Time                  `json:"decided_at"`
	Kind              string                     `json:"kind"` // claim | claim_by_id | limit_blocked | held_probe
	JobID             *int64                     `json:"job_id"`
	Project           string                     `json:"project,omitempty"`
	Priority          string                     `json:"priority,omitempty"`
	EffectivePriority string                     `json:"effective_priority,omitempty"`
	WaitedMS          *int64                     `json:"waited_ms"`
	ProjectUsed       *int                       `json:"project_used"`
	ProjectLimit      *int                       `json:"project_limit"`
	FIFOJobID         *int64                     `json:"fifo_job_id"`
	LimitJobID        *int64                     `json:"limit_job_id"`
	ShadowJobID       *int64                     `json:"shadow_job_id"`
	StrictJobID       *int64                     `json:"strict_job_id"`
	Pool              string                     `json:"pool,omitempty"`
	HeldID            string                     `json:"held_id,omitempty"`
	FIFOHeldID        string                     `json:"fifo_held_id,omitempty"`
	ShadowHeldID      string                     `json:"shadow_held_id,omitempty"`
	StrictHeldID      string                     `json:"strict_held_id,omitempty"`
	LimitsMode        string                     `json:"limits_mode"`
	PriorityMode      string                     `json:"priority_mode"`
	Traces            map[string]*SelectionTrace `json:"traces,omitempty"`
}

const scheduleColumns = `decided_at, kind, job_id, project, priority, effective_priority, waited_ms,
	project_used, project_limit, fifo_job_id, limit_job_id, shadow_job_id, strict_job_id,
	pool, held_id, fifo_held_id, shadow_held_id, strict_held_id, limits_mode, priority_mode, traces_json`

func insertScheduleDecision(ctx context.Context, conn *sql.Conn, d *ScheduleDecision) error {
	traces, err := json.Marshal(d.Traces)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO schedule_decisions (`+scheduleColumns+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		d.DecidedAt.UTC().Format(scheduleTimeFormat), d.Kind, d.JobID, d.Project, d.Priority, d.EffectivePriority, d.WaitedMS,
		d.ProjectUsed, d.ProjectLimit, d.FIFOJobID, d.LimitJobID, d.ShadowJobID, d.StrictJobID,
		d.Pool, d.HeldID, d.FIFOHeldID, d.ShadowHeldID, d.StrictHeldID, d.LimitsMode, d.PriorityMode, string(traces))
	return err
}

// waitedMS is the time since the job last became queued.
func waitedMS(ctx context.Context, conn *sql.Conn, jobID int64, now time.Time) (*int64, error) {
	var since string
	err := conn.QueryRowContext(ctx, `SELECT coalesce(
		(SELECT created_at FROM signal_outbox WHERE job_id=jobs.id AND event='queued' ORDER BY id DESC LIMIT 1),
		created_at) FROM jobs WHERE id=?`, jobID).Scan(&since)
	if err != nil {
		return nil, err
	}
	t, err := parseTime(since)
	if err != nil {
		return nil, nil // unreadable time: unknown wait, never a failed claim
	}
	ms := max(now.Sub(t).Milliseconds(), 0)
	return &ms, nil
}

func recordClaimDecision(ctx context.Context, conn *sql.Conn, d *scheduleDecision, jobID int64, now time.Time) error {
	if d == nil {
		return nil
	}
	d.JobID, d.DecidedAt = &jobID, now
	var err error
	if d.WaitedMS, err = waitedMS(ctx, conn, jobID, now); err != nil {
		return err
	}
	return insertScheduleDecision(ctx, conn, &d.ScheduleDecision)
}

// recordLimitBlocked writes only when the state changes: not while the latest row already
// reports the same set of blocked projects.
func recordLimitBlocked(ctx context.Context, conn *sql.Conn, d *scheduleDecision, now time.Time) error {
	if d == nil || d.Kind != "limit_blocked" {
		return nil
	}
	var kind, project string
	err := conn.QueryRowContext(ctx, `SELECT kind, project FROM schedule_decisions ORDER BY id DESC LIMIT 1`).Scan(&kind, &project)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if kind == d.Kind && project == d.Project {
		return nil
	}
	d.DecidedAt = now
	return insertScheduleDecision(ctx, conn, &d.ScheduleDecision)
}

// RecordHeldProbe records that candidates competed for the probe of pool during one
// periodic sweep and winner took it (released as jobID). It changes no release result.
func (s *Store) RecordHeldProbe(ctx context.Context, pool string, winner *HeldJob, jobID int64, candidates []*HeldJob, now time.Time) error {
	if s.PriorityMode() == config.SchedulingOff || winner == nil || len(candidates) < 2 {
		return nil
	}
	fifo := slices.Clone(candidates)
	slices.SortStableFunc(fifo, func(a, b *HeldJob) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	shadow, strict := slices.Clone(fifo), slices.Clone(fifo)
	s.SortHeldByPriority(shadow, now, true)
	s.SortHeldByPriority(strict, now, false)
	priority := winner.Payload.Priority
	d := &ScheduleDecision{
		DecidedAt: now, Kind: "held_probe", JobID: &jobID, Project: winner.Payload.Project,
		Priority:          priorityName(effectivePriority(priority, winner.CreatedAt, now, 0)),
		EffectivePriority: priorityName(effectivePriority(priority, winner.CreatedAt, now, s.config.PriorityAging())),
		Pool:              pool, HeldID: winner.ID,
		FIFOHeldID: fifo[0].ID, ShadowHeldID: shadow[0].ID, StrictHeldID: strict[0].ID,
		LimitsMode: s.ProjectLimitsMode(), PriorityMode: s.PriorityMode(),
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return insertScheduleDecision(ctx, conn, d)
	})
}

// ScheduleDecisionsPage is one page, newest first.
type ScheduleDecisionsPage struct {
	Decisions  []*ScheduleDecision `json:"decisions"`
	NextCursor int64               `json:"next_cursor,omitempty"`
	HasMore    bool                `json:"has_more"`
}

func (s *Store) queryScheduleDecisions(ctx context.Context, tail string, args ...any) ([]*ScheduleDecision, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT id, `+scheduleColumns+` FROM schedule_decisions `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ScheduleDecision{}
	for rows.Next() {
		d := &ScheduleDecision{}
		var at, traces string
		if err := rows.Scan(&d.ID, &at, &d.Kind, &d.JobID, &d.Project, &d.Priority, &d.EffectivePriority, &d.WaitedMS,
			&d.ProjectUsed, &d.ProjectLimit, &d.FIFOJobID, &d.LimitJobID, &d.ShadowJobID, &d.StrictJobID,
			&d.Pool, &d.HeldID, &d.FIFOHeldID, &d.ShadowHeldID, &d.StrictHeldID, &d.LimitsMode, &d.PriorityMode, &traces); err != nil {
			return nil, err
		}
		if d.DecidedAt, err = parseTime(at); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(traces), &d.Traces); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListScheduleDecisions returns decisions newest first; cursor is the last seen ID.
func (s *Store) ListScheduleDecisions(ctx context.Context, cursor int64, limit int) (*ScheduleDecisionsPage, error) {
	if cursor < 0 {
		return nil, fmt.Errorf("%w: invalid cursor %d", ErrInvalidInput, cursor)
	}
	if limit <= 0 {
		limit = DefaultListLimit
	}
	limit = min(limit, MaxListLimit)
	out, err := s.queryScheduleDecisions(ctx, `WHERE ?=0 OR id<? ORDER BY id DESC LIMIT ?`, cursor, cursor, limit+1)
	if err != nil {
		return nil, err
	}
	page := &ScheduleDecisionsPage{Decisions: out}
	if len(out) > limit {
		page.Decisions, page.HasMore, page.NextCursor = out[:limit], true, out[limit-1].ID
	}
	return page, nil
}

// Ratio is a count over its population; Rate is null when the population is empty.
type Ratio struct {
	Count int      `json:"count"`
	Total int      `json:"total"`
	Rate  *float64 `json:"rate"`
}

func (r *Ratio) add(hit bool) {
	r.Total++
	if hit {
		r.Count++
	}
	rate := float64(r.Count) / float64(r.Total)
	r.Rate = &rate
}

// WaitSummary describes waited_ms of the claims of one project and priority.
type WaitSummary struct {
	Project  string `json:"project"`
	Priority string `json:"priority"`
	Claims   int    `json:"claims"`
	P50MS    int64  `json:"p50_ms"`
	P95MS    int64  `json:"p95_ms"`
	MaxMS    int64  `json:"max_ms"`
}

// SchedulePeriod aggregates the rows recorded under one pair of modes.
type SchedulePeriod struct {
	LimitsMode          string            `json:"limits_mode"`
	PriorityMode        string            `json:"priority_mode"`
	Claims              int               `json:"claims"`
	OverLimit           map[string]*Ratio `json:"over_limit"`
	LimitDifference     Ratio             `json:"limit_difference"`
	PriorityDifference  Ratio             `json:"priority_difference"`
	AgingDifference     Ratio             `json:"aging_difference"`
	BackgroundMaxWaitMS int64             `json:"background_max_wait_ms"`
	Idle                Ratio             `json:"idle"`
	HeldProbeDifference Ratio             `json:"held_probe_difference"`
	Waits               []WaitSummary     `json:"waits"`
}

func differs(a, b *int64) bool {
	if a == nil || b == nil {
		return a != b
	}
	return *a != *b
}

// SummarizeScheduleDecisions computes the shadow comparison metrics for [from, to). A zero
// bound is open. Periods with different modes are never mixed.
func (s *Store) SummarizeScheduleDecisions(ctx context.Context, from, to time.Time) ([]*SchedulePeriod, error) {
	lo, hi := "", "9999"
	if !from.IsZero() {
		lo = from.UTC().Format(scheduleTimeFormat)
	}
	if !to.IsZero() {
		hi = to.UTC().Format(scheduleTimeFormat)
	}
	rows, err := s.queryScheduleDecisions(ctx, `WHERE decided_at>=? AND decided_at<? ORDER BY id`, lo, hi)
	if err != nil {
		return nil, err
	}
	out := []*SchedulePeriod{}
	periods := map[[2]string]*SchedulePeriod{}
	waits := map[*SchedulePeriod]map[[2]string][]int64{}
	for _, d := range rows {
		key := [2]string{d.LimitsMode, d.PriorityMode}
		p := periods[key]
		if p == nil {
			p = &SchedulePeriod{LimitsMode: d.LimitsMode, PriorityMode: d.PriorityMode, OverLimit: map[string]*Ratio{}, Waits: []WaitSummary{}}
			periods[key], waits[p] = p, map[[2]string][]int64{}
			out = append(out, p)
		}
		if d.Kind == "held_probe" {
			if d.PriorityMode != config.SchedulingOff {
				p.HeldProbeDifference.add(d.ShadowHeldID != d.FIFOHeldID)
			}
			continue
		}
		if d.Kind != "claim" {
			continue
		}
		p.Claims++
		if d.LimitsMode != config.SchedulingOff {
			if d.ProjectUsed != nil && d.ProjectLimit != nil {
				r := p.OverLimit[d.Project]
				if r == nil {
					r = &Ratio{}
					p.OverLimit[d.Project] = r
				}
				r.add(*d.ProjectUsed >= *d.ProjectLimit)
			}
			p.LimitDifference.add(differs(d.LimitJobID, d.FIFOJobID))
			p.Idle.add(d.LimitJobID == nil)
		}
		if d.PriorityMode != config.SchedulingOff {
			p.PriorityDifference.add(differs(d.ShadowJobID, d.LimitJobID))
			p.AgingDifference.add(differs(d.StrictJobID, d.ShadowJobID))
		}
		if d.WaitedMS != nil {
			group := [2]string{d.Project, d.Priority}
			waits[p][group] = append(waits[p][group], *d.WaitedMS)
			if d.Priority == PriorityBackground {
				p.BackgroundMaxWaitMS = max(p.BackgroundMaxWaitMS, *d.WaitedMS)
			}
		}
	}
	for _, p := range out {
		for group, v := range waits[p] {
			slices.Sort(v)
			// Nearest-rank percentile.
			rank := func(percent int) int64 { return v[(len(v)*percent+99)/100-1] }
			p.Waits = append(p.Waits, WaitSummary{Project: group[0], Priority: group[1], Claims: len(v),
				P50MS: rank(50), P95MS: rank(95), MaxMS: v[len(v)-1]})
		}
		slices.SortFunc(p.Waits, func(a, b WaitSummary) int {
			if c := strings.Compare(a.Project, b.Project); c != 0 {
				return c
			}
			return strings.Compare(a.Priority, b.Priority)
		})
	}
	return out, nil
}
