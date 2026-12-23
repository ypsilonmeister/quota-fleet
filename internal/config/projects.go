package config

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

const (
	// ProjectBudgetOff records consumption but never judges it (default).
	ProjectBudgetOff = "off"
	// ProjectBudgetShadow records on gate_decisions what the caps would have changed.
	ProjectBudgetShadow = "shadow"
	// ProjectBudgetEnforce holds registrations and claims of a project that reached its cap.
	ProjectBudgetEnforce = "enforce"
)

// ProjectBudgetConfig is quota.project_budget (docs/29).
type ProjectBudgetConfig struct {
	Mode string `yaml:"mode"`
}

// EffectiveMode returns the configured mode, defaulting to "off".
func (p ProjectBudgetConfig) EffectiveMode() string {
	if v := strings.TrimSpace(p.Mode); v != "" {
		return v
	}
	return ProjectBudgetOff
}

// ProjectConfig is one entry of projects. Without budgets it is only an attribution name.
type ProjectConfig struct {
	Budgets map[string]ProjectPoolBudget `yaml:"budgets"`
}

// ProjectPoolBudget caps a project in one pool, in points of the whole weekly window.
type ProjectPoolBudget struct {
	WeeklyPercent float64 `yaml:"weekly_percent"`
}

var projectNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidProjectName reports whether name can be used as a project.
func ValidProjectName(name string) bool { return projectNamePattern.MatchString(name) }

// ProjectAllowed reports whether a new registration may name the project explicitly. A
// declared name (projects, or a limit in scheduling.project_limits.max_claimed) is always
// accepted. Any other label is accepted only when project limits are configured, where it is
// self-declared, and budgets are off: under budgets a typo would escape the cap.
func ProjectAllowed(name, budgetMode string, declared map[string]ProjectConfig, limits ProjectLimitsConfig) bool {
	if _, ok := declared[name]; ok {
		return true
	}
	if _, ok := limits.MaxClaimed[name]; ok {
		return true
	}
	budgetsOff := budgetMode == "" || budgetMode == ProjectBudgetOff
	return budgetsOff && (strings.TrimSpace(limits.Mode) != "" || len(limits.MaxClaimed) > 0)
}

func (c *Config) validateProjects() []error {
	var errs []error
	mode := c.Quota.ProjectBudget.EffectiveMode()
	gate := c.Quota.EffectiveGateMode()
	switch mode {
	case ProjectBudgetOff:
	case ProjectBudgetShadow:
		if gate != GateModeDryRun && gate != GateModeEnforce {
			errs = append(errs, fmt.Errorf("quota.project_budget.mode %q requires quota.gate_mode %q or %q (nothing records the comparison otherwise)", mode, GateModeDryRun, GateModeEnforce))
		}
	case ProjectBudgetEnforce:
		if gate != GateModeEnforce {
			errs = append(errs, fmt.Errorf("quota.project_budget.mode %q requires quota.gate_mode %q (holds are never released otherwise)", mode, GateModeEnforce))
		}
	default:
		errs = append(errs, fmt.Errorf("quota.project_budget.mode %q is not supported (allowed: %q, %q, %q)", mode, ProjectBudgetOff, ProjectBudgetShadow, ProjectBudgetEnforce))
	}
	names := make([]string, 0, len(c.Projects))
	for name := range c.Projects {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !ValidProjectName(name) {
			errs = append(errs, fmt.Errorf("projects.%q: name must match %s", name, projectNamePattern))
		}
		budgets := c.Projects[name].Budgets
		pools := make([]string, 0, len(budgets))
		for pool := range budgets {
			pools = append(pools, pool)
		}
		sort.Strings(pools)
		for _, pool := range pools {
			v := budgets[pool].WeeklyPercent
			if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 100 {
				errs = append(errs, fmt.Errorf("projects.%s.budgets.%s.weekly_percent must be in (0, 100] (got %v)", name, pool, v))
			}
			pc, ok := c.Pools[pool]
			if !ok {
				errs = append(errs, fmt.Errorf("projects.%s.budgets.%s: pool is not defined in pools", name, pool))
			} else if strings.TrimSpace(pc.UsagePlugin) == "" {
				errs = append(errs, fmt.Errorf("projects.%s.budgets.%s: pool has no usage_plugin, so the cap could never be measured", name, pool))
			}
		}
	}
	return errs
}
