package quota

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// Per-project budgets (docs/29). Consumption is derived from the measurements taken at the
// boundaries of job attempts: the drop between two neighbouring points of one account is
// shared by the attempts that ran in that interval, in proportion to their overlap.

// PoolBudget marks a pool in which the request's project reached its weekly cap.
const PoolBudget PoolHealthStatus = "project_budget"

// BlockedByBudget is the blocked_by value and reason prefix of a budget block.
const BlockedByBudget = "project_budget"

// budgetWindowSlack is how far the reset_at of neighbouring points may differ within one window.
const budgetWindowSlack = time.Hour

// Status values of PoolUsage.
const (
	UsageOK      = "ok"
	UsagePartial = "partial"
	UsageNoData  = "no_data"
)

// BudgetState is a reached cap of one project in one pool.
type BudgetState struct {
	Project string    `json:"project"`
	Pool    string    `json:"pool"`
	Cap     float64   `json:"weekly_percent"`
	Used    float64   `json:"used"`
	ResetAt time.Time `json:"reset_at"`
}

// Reason is the human and machine readable form used on holds and gate decisions.
func (b BudgetState) Reason() string {
	return fmt.Sprintf("%s: project=%s pool=%s used=%.1f%% cap=%g%% reset_at=%s",
		BlockedByBudget, b.Project, b.Pool, b.Used, b.Cap, b.ResetAt.UTC().Format(time.RFC3339))
}

// BudgetReached reports whether used reaches cap (with a float rounding tolerance).
func BudgetReached(used, limit float64) bool { return limit > 0 && used >= limit-1e-9 }

// UsageSample is one boundary measurement of an attempt.
type UsageSample struct {
	OK              bool
	MeasuredAt      time.Time
	WeeklyRemaining *float64
	AccountFP       string
	ResetAt         time.Time
}

func (s *UsageSample) point() bool {
	return s != nil && s.OK && !s.MeasuredAt.IsZero() && s.WeeklyRemaining != nil && s.AccountFP != "" && !s.ResetAt.IsZero()
}

// UsageAttempt is one claim of a job in one pool.
type UsageAttempt struct {
	JobID     int64
	Project   string
	StartedAt time.Time
	EndedAt   time.Time // zero while running
	Start     *UsageSample
	End       *UsageSample
}

// ProjectUsage is the consumption of one project (empty name: unspecified) in the current window.
type ProjectUsage struct {
	Used    float64
	Min     float64 // intervals in which only this project ran
	Max     float64 // Min plus the whole of every interval shared with another project
	ResetAt time.Time
	Running int
}

// PoolUsage is the consumption of one pool.
type PoolUsage struct {
	Status   string
	ResetAt  time.Time
	Projects map[string]ProjectUsage
	// Unattributed was consumed while no tracked attempt ran.
	Unattributed float64
}

type usagePoint struct {
	at    time.Time
	jobID int64
	end   int // 0 start, 1 end
	rem   float64
	reset time.Time
}

// ComputePoolUsage attributes the consumption of one pool's current window to projects.
// With several accounts, each project is reported from the account where it used most,
// because registration cannot know which account a job will run on.
func ComputePoolUsage(attempts []UsageAttempt, now time.Time) PoolUsage {
	out := PoolUsage{Status: UsageNoData, Projects: map[string]ProjectUsage{}}
	series := map[string][]usagePoint{}
	for _, a := range attempts {
		for i, s := range []*UsageSample{a.Start, a.End} {
			if s.point() {
				series[s.AccountFP] = append(series[s.AccountFP], usagePoint{s.MeasuredAt, a.JobID, i, *s.WeeklyRemaining, s.ResetAt})
			}
		}
	}
	accounts := make([]string, 0, len(series))
	var latest time.Time
	for fp, pts := range series {
		sort.Slice(pts, func(i, j int) bool {
			x, y := pts[i], pts[j]
			if !x.at.Equal(y.at) {
				return x.at.Before(y.at)
			}
			if x.jobID != y.jobID {
				return x.jobID < y.jobID
			}
			return x.end < y.end
		})
		first := len(pts) - 1
		for first > 0 && pts[first].reset.Sub(pts[first-1].reset).Abs() <= budgetWindowSlack {
			first--
		}
		last := pts[len(pts)-1]
		if !last.reset.After(now) {
			continue
		}
		series[fp] = pts[first:]
		accounts = append(accounts, fp)
		if last.at.After(latest) {
			latest, out.ResetAt = last.at, last.reset
		}
	}
	for _, a := range attempts {
		if a.EndedAt.IsZero() {
			p := out.Projects[a.Project]
			p.Running++
			out.Projects[a.Project] = p
		}
	}
	if len(accounts) == 0 {
		return out
	}
	out.Status = UsageOK
	sort.Strings(accounts)

	activeUntil := func(a UsageAttempt) time.Time {
		end := a.EndedAt
		if end.IsZero() {
			end = now
		}
		if end.Before(a.StartedAt) {
			return a.StartedAt
		}
		return end
	}
	for _, fp := range accounts {
		pts := series[fp]
		var members []UsageAttempt
		for _, a := range attempts {
			start, end := sampleAccount(a.Start), sampleAccount(a.End)
			var in, unsure bool
			switch {
			case start == "" && end == "":
				in, unsure = len(accounts) == 1, true
			case start != "" && end != "" && start != end:
				in, unsure = fp == start || fp == end, true
			default:
				in = fp == start || fp == end
			}
			affected := in || (start == "" && end == "")
			if affected && activeUntil(a).After(pts[0].at) {
				incomplete := !a.EndedAt.IsZero() && (!a.Start.point() || !a.End.point())
				earlier := a.Start.point() && a.Start.MeasuredAt.Before(pts[0].at)
				if unsure || incomplete || earlier {
					out.Status = UsagePartial
				}
			}
			if in {
				members = append(members, a)
			}
		}

		used, lower, upper := map[string]float64{}, map[string]float64{}, map[string]float64{}
		low := pts[0].rem
		for i := 1; i < len(pts); i++ {
			consumed := math.Max(0, low-pts[i].rem)
			low = math.Min(low, pts[i].rem)
			if consumed == 0 {
				continue
			}
			from, to := pts[i-1].at, pts[i].at
			overlap := map[string]time.Duration{}
			var total time.Duration
			for _, a := range members {
				s, e := a.StartedAt, activeUntil(a)
				if s.Before(from) {
					s = from
				}
				if e.After(to) {
					e = to
				}
				if d := e.Sub(s); d > 0 {
					overlap[a.Project] += d
					total += d
				}
			}
			if total == 0 {
				out.Unattributed += consumed
				continue
			}
			for project, d := range overlap {
				used[project] += consumed * (float64(d) / float64(total))
				upper[project] += consumed
				if len(overlap) == 1 {
					lower[project] += consumed
				}
			}
		}
		reset := pts[len(pts)-1].reset
		for project, v := range used {
			p := out.Projects[project]
			if v > p.Used {
				p.Used, p.Min, p.Max, p.ResetAt = v, lower[project], upper[project], reset
				out.Projects[project] = p
			}
		}
	}
	for name, p := range out.Projects {
		if p.ResetAt.IsZero() {
			p.ResetAt = out.ResetAt
			out.Projects[name] = p
		}
	}
	return out
}

func sampleAccount(s *UsageSample) string {
	if s == nil {
		return ""
	}
	return s.AccountFP
}
