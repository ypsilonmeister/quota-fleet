package config

import (
	"strings"
	"testing"
	"time"
)

func TestSchedulingConfigValidation(t *testing.T) {
	check := func(yaml string) error {
		c, err := Parse([]byte(yaml))
		if err != nil {
			return err
		}
		return c.validateScheduling()
	}
	if err := check("scheduling:\n  project_limits:\n    mode: enforce\n    max_claimed: {a: 1}\n  priority:\n    mode: report-only\n    aging: 1m\n"); err != nil {
		t.Fatal(err)
	}
	for yaml, want := range map[string]string{
		"scheduling: {limits: {}}":                               "unknown key",
		"scheduling: {project_limits: {max_claim: {a: 1}}}":      "unknown key",
		"scheduling: {priority: {age: 1h}}":                      "unknown key",
		"scheduling: {project_limits: {max_claimed: {a: 0}}}":    ">= 1",
		"scheduling: {project_limits: {max_claimed: {A: 1}}}":    "invalid project",
		"scheduling: {project_limits: {mode: on-please}}":        "not supported",
		"scheduling: {priority: {aging: 59s}}":                   "at least",
		"scheduling: {priority: {mode: enforced, aging: nope}}": "not supported",
	} {
		if err := check(yaml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err=%v, want %q", yaml, err, want)
		}
	}
	var none *Config
	if none.ProjectLimitsMode() != SchedulingOff || none.PriorityMode() != SchedulingOff || none.PriorityAging() != 12*time.Hour {
		t.Fatal("unexpected defaults")
	}
}
