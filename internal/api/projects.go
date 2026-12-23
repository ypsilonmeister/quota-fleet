package api

import (
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

// ProjectUsageDTO is the consumption of one project in one pool (docs/29). An empty project
// is the jobs registered without one.
type ProjectUsageDTO struct {
	Project       string     `json:"project"`
	Pool          string     `json:"pool"`
	WeeklyPercent *float64   `json:"weekly_percent,omitempty"`
	Used          float64    `json:"used"`
	UsedMin       float64    `json:"used_min"`
	UsedMax       float64    `json:"used_max"`
	ResetAt       *time.Time `json:"reset_at,omitempty"`
	Reached       bool       `json:"reached"`
	Status        string     `json:"status"`
	Running       int        `json:"running"`
}

// PoolUsageDTO is what a pool consumed while no tracked job ran.
type PoolUsageDTO struct {
	Pool         string     `json:"pool"`
	Status       string     `json:"status"`
	ResetAt      *time.Time `json:"reset_at,omitempty"`
	Unattributed float64    `json:"unattributed"`
}

// ProjectsResponse is returned by GET /projects.
type ProjectsResponse struct {
	Mode     string            `json:"mode"`
	Projects []ProjectUsageDTO `json:"projects"`
	Pools    []PoolUsageDTO    `json:"pools"`
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	now := s.nowFn().UTC()
	usages, err := s.store.PoolUsages(r.Context(), now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	declared := s.store.Projects()
	out := ProjectsResponse{Mode: s.store.ProjectBudgetMode(), Projects: []ProjectUsageDTO{}, Pools: []PoolUsageDTO{}}
	optional := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	for _, pool := range slices.Sorted(maps.Keys(usages)) {
		u := usages[pool]
		out.Pools = append(out.Pools, PoolUsageDTO{Pool: pool, Status: u.Status, ResetAt: optional(u.ResetAt), Unattributed: u.Unattributed})
		names := map[string]bool{}
		for name := range u.Projects {
			names[name] = true
		}
		for name, p := range declared {
			if _, ok := p.Budgets[pool]; ok {
				names[name] = true
			}
		}
		for _, name := range slices.Sorted(maps.Keys(names)) {
			p := u.Projects[name]
			row := ProjectUsageDTO{Project: name, Pool: pool, Used: p.Used, UsedMin: p.Min, UsedMax: p.Max,
				ResetAt: optional(p.ResetAt), Status: u.Status, Running: p.Running}
			if budget, ok := declared[name].Budgets[pool]; ok {
				limit := budget.WeeklyPercent
				row.WeeklyPercent = &limit
				row.Reached = u.Status != quota.UsageNoData && quota.BudgetReached(p.Used, limit)
			}
			out.Projects = append(out.Projects, row)
		}
	}
	writeJSON(w, http.StatusOK, out)
}
