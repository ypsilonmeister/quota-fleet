package store

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

const maxPassedOver = 20

// PassedOver is one job a selection did not take.
type PassedOver struct {
	JobID  int64  `json:"job_id"`
	Reason string `json:"reason"`
	Used   *int   `json:"used,omitempty"`
	Limit  *int   `json:"limit,omitempty"`
}

// SelectionTrace explains one selection of a scheduling decision.
type SelectionTrace struct {
	JobID             *int64       `json:"job_id"`
	Priority          string       `json:"priority,omitempty"`
	EffectivePriority string       `json:"effective_priority,omitempty"`
	Reasons           []string     `json:"reasons"`
	PassedOver        []PassedOver `json:"passed_over"`
	PassedOverTotal   int          `json:"passed_over_total"`
}

type scheduleOrder int

const (
	orderFIFO scheduleOrder = iota
	orderAged
	orderStrict
)

type selector struct {
	s     *Store
	ctx   context.Context
	conn  *sql.Conn
	queue []*claimRow // oldest first
	in    claimInput
	used  map[string]int
}

func (s *Store) newSelector(ctx context.Context, conn *sql.Conn, queue []*claimRow, in claimInput) (*selector, error) {
	used, err := projectUsage(ctx, conn)
	if err != nil {
		return nil, err
	}
	return &selector{s: s, ctx: ctx, conn: conn, queue: queue, in: in, used: used}, nil
}

func (x *selector) level(row *claimRow, order scheduleOrder) int {
	aging := time.Duration(0)
	if order != orderStrict {
		aging = x.s.config.PriorityAging()
	}
	return effectivePriority(row.priority, row.created, x.in.now, aging)
}

func (x *selector) ordered(order scheduleOrder) []*claimRow {
	if order == orderFIFO {
		return x.queue
	}
	out := slices.Clone(x.queue)
	slices.SortStableFunc(out, func(a, b *claimRow) int { return x.level(b, order) - x.level(a, order) })
	return out
}

// skipReason is why row cannot be taken under the given limit condition.
func (x *selector) skipReason(row *claimRow, limits bool) (string, error) {
	e, err := x.s.claimEligible(x.ctx, x.conn, row, x.in)
	if err != nil {
		return "", err
	}
	if e.reason == "" && limits && x.s.projectFull(x.used, row.project) {
		return "project_capacity", nil
	}
	return e.reason, nil
}

func (x *selector) pick(limits bool, order scheduleOrder) (*claimRow, error) {
	for _, row := range x.ordered(order) {
		reason, err := x.skipReason(row, limits)
		if err != nil {
			return nil, err
		}
		if reason == "" {
			return row, nil
		}
	}
	return nil, nil
}

// trace runs one selection and explains it.
func (x *selector) trace(limits bool, order scheduleOrder) (*claimRow, *SelectionTrace, error) {
	winner, err := x.pick(limits, order)
	if err != nil {
		return nil, nil, err
	}
	t := &SelectionTrace{Reasons: []string{}, PassedOver: []PassedOver{}}
	age := make(map[*claimRow]int, len(x.queue))
	for i, row := range x.queue {
		age[row] = i
	}
	add := func(p PassedOver) {
		t.PassedOverTotal++
		if len(t.PassedOver) < maxPassedOver {
			t.PassedOver = append(t.PassedOver, p)
		}
	}
	var olderLimit, olderBlocked, seen bool
	for _, row := range x.ordered(order) {
		if row == winner {
			seen = true
			continue
		}
		older := winner == nil || age[row] < age[winner]
		if seen {
			if older {
				add(PassedOver{JobID: row.id, Reason: "lower_priority"})
			}
			continue
		}
		reason, err := x.skipReason(row, limits)
		if err != nil {
			return nil, nil, err
		}
		p := PassedOver{JobID: row.id, Reason: reason}
		if reason == "project_capacity" {
			used := x.used[row.project]
			limit, _ := x.s.config.ProjectLimit(row.project)
			p.Used, p.Limit = &used, &limit
			olderLimit = olderLimit || older
		} else {
			olderBlocked = olderBlocked || older
		}
		add(p)
	}
	if winner == nil {
		reason := "none_eligible"
		if limits {
			unlimited, err := x.pick(false, order)
			if err != nil {
				return nil, nil, err
			}
			if unlimited != nil {
				reason = "project_capacity"
			}
		}
		t.Reasons = append(t.Reasons, reason)
		return nil, t, nil
	}
	t.JobID = &winner.id
	level := effectivePriority(winner.priority, time.Time{}, x.in.now, 0) // without aging
	t.Priority = priorityName(level)
	if order != orderFIFO {
		level = x.level(winner, order)
		if order == orderAged {
			strict, err := x.pick(limits, orderStrict)
			if err != nil {
				return nil, nil, err
			}
			if strict != winner {
				t.Reasons = append(t.Reasons, "aged")
			}
		}
		fifo, err := x.pick(limits, orderFIFO)
		if err != nil {
			return nil, nil, err
		}
		if fifo != winner {
			t.Reasons = append(t.Reasons, "priority")
		}
	}
	t.EffectivePriority = priorityName(level)
	if olderLimit {
		t.Reasons = append(t.Reasons, "older_over_limit")
	}
	if olderBlocked {
		t.Reasons = append(t.Reasons, "older_blocked")
	}
	if len(t.Reasons) == 0 {
		t.Reasons = append(t.Reasons, "fifo")
	}
	return winner, t, nil
}

// scheduleDecision is one schedule_decisions row before it is written.
type scheduleDecision struct {
	ScheduleDecision
	blocked []string // projects whose limit left nothing to claim
}

func (x *selector) newDecision(kind string) *scheduleDecision {
	return &scheduleDecision{ScheduleDecision: ScheduleDecision{
		Kind: kind, LimitsMode: x.s.ProjectLimitsMode(), PriorityMode: x.s.PriorityMode(),
		Traces: map[string]*SelectionTrace{},
	}}
}

func (x *selector) describe(d *scheduleDecision, row *claimRow) {
	d.Project, d.Priority = row.project, priorityName(effectivePriority(row.priority, time.Time{}, x.in.now, 0))
	d.EffectivePriority = d.Priority
	if d.PriorityMode != config.SchedulingOff {
		d.EffectivePriority = priorityName(x.level(row, orderAged))
	}
	if limit, ok := x.s.config.ProjectLimit(row.project); ok {
		used := x.used[row.project]
		d.ProjectUsed, d.ProjectLimit = &used, &limit
	}
}

// decide makes the actual selection (enforced features only) and the comparison selections.
func (x *selector) decide() (*claimRow, *scheduleDecision, error) {
	d := x.newDecision("claim")
	limitsOn := d.LimitsMode != config.SchedulingOff
	priorityOrder := func(on bool, order scheduleOrder) scheduleOrder {
		if on {
			return order
		}
		return orderFIFO
	}
	winner, actual, err := x.trace(d.LimitsMode == config.SchedulingEnforce,
		priorityOrder(d.PriorityMode == config.SchedulingEnforce, orderAged))
	if err != nil {
		return nil, nil, err
	}
	d.Traces["actual"] = actual
	priorityOn := d.PriorityMode != config.SchedulingOff
	for _, c := range []struct {
		name   string
		limits bool
		order  scheduleOrder
		dst    **int64
	}{
		{"fifo", false, orderFIFO, &d.FIFOJobID},
		{"limit", limitsOn, orderFIFO, &d.LimitJobID},
		{"shadow", limitsOn, priorityOrder(priorityOn, orderAged), &d.ShadowJobID},
	} {
		_, t, err := x.trace(c.limits, c.order)
		if err != nil {
			return nil, nil, err
		}
		d.Traces[c.name], *c.dst = t, t.JobID
	}
	strict, err := x.pick(limitsOn, priorityOrder(priorityOn, orderStrict))
	if err != nil {
		return nil, nil, err
	}
	if strict != nil {
		d.StrictJobID = &strict.id
	}
	if winner != nil {
		x.describe(d, winner)
		return winner, d, nil
	}
	if !slices.Contains(actual.Reasons, "project_capacity") {
		return nil, nil, nil
	}
	d.Kind = "limit_blocked"
	for _, row := range x.queue {
		if row.checked != nil && row.checked.reason == "" && x.s.projectFull(x.used, row.project) && !slices.Contains(d.blocked, row.project) {
			d.blocked = append(d.blocked, row.project)
		}
	}
	slices.Sort(d.blocked)
	d.Project = strings.Join(d.blocked, ",")
	return nil, d, nil
}

func (x *selector) byIDDecision(row *claimRow) *scheduleDecision {
	d := x.newDecision("claim_by_id")
	x.describe(d, row)
	d.Traces["actual"] = &SelectionTrace{JobID: &row.id, Priority: d.Priority, EffectivePriority: d.EffectivePriority,
		Reasons: []string{"by_id"}, PassedOver: []PassedOver{}}
	return d
}
