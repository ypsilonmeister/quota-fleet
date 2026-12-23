package config

import (
	"strings"
	"testing"
)

func TestValidateProjects(t *testing.T) {
	base := func() *Config {
		return &Config{
			Quota: QuotaConfig{GateMode: GateModeEnforce, ProjectBudget: ProjectBudgetConfig{Mode: ProjectBudgetEnforce}},
			Pools: map[string]PoolConfig{"codex": {UsagePlugin: "/p.py"}, "plain": {}},
			Projects: map[string]ProjectConfig{
				"fleet": {Budgets: map[string]ProjectPoolBudget{"codex": {WeeklyPercent: 30}}},
				"blog":  {},
			},
		}
	}
	if errs := base().validateProjects(); len(errs) != 0 {
		t.Fatalf("valid: %v", errs)
	}
	budget := func(pool string, v float64) func(*Config) {
		return func(c *Config) {
			c.Projects["fleet"] = ProjectConfig{Budgets: map[string]ProjectPoolBudget{pool: {WeeklyPercent: v}}}
		}
	}
	for want, mutate := range map[string]func(*Config){
		"name must match":                    func(c *Config) { c.Projects["Bad Name"] = ProjectConfig{} },
		"(0, 100]":                           budget("codex", 0),
		"got 101":                            budget("codex", 101),
		"not defined":                        budget("nope", 1),
		"no usage_plugin":                    budget("plain", 1),
		"not supported":                      func(c *Config) { c.Quota.ProjectBudget.Mode = "on" },
		`requires quota.gate_mode "enforce"`: func(c *Config) { c.Quota.GateMode = GateModeDryRun },
		`requires quota.gate_mode "dry-run"`: func(c *Config) {
			c.Quota.GateMode, c.Quota.ProjectBudget.Mode = GateModeOff, ProjectBudgetShadow
		},
	} {
		c := base()
		mutate(c)
		errs := c.validateProjects()
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), want) {
			t.Errorf("want %q, got %v", want, errs)
		}
	}
}
