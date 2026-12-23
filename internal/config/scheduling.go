package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Scheduling modes (docs/29). Both features default to off.
const (
	SchedulingOff        = "off"
	SchedulingReportOnly = "report-only"
	SchedulingEnforce    = "enforce"

	DefaultPriorityAging = 12 * time.Hour
	MinPriorityAging     = time.Minute
)

var projectNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidProjectName reports whether s is an accepted project label.
func ValidProjectName(s string) bool { return projectNamePattern.MatchString(s) }

// SchedulingConfig is the scheduling section of fleet.yaml. Unlike the rest of the file,
// unknown keys are rejected so that a typo cannot silently disable a limit.
type SchedulingConfig struct {
	ProjectLimits ProjectLimitsConfig `yaml:"project_limits"`
	Priority      PriorityConfig      `yaml:"priority"`
}

// ProjectLimitsConfig bounds claimed jobs per project.
type ProjectLimitsConfig struct {
	Mode       string         `yaml:"mode"`
	MaxClaimed map[string]int `yaml:"max_claimed"`
}

// PriorityConfig orders queued jobs by priority.
type PriorityConfig struct {
	Mode  string `yaml:"mode"`
	Aging string `yaml:"aging"`
}

func knownKeys(value *yaml.Node, section string, keys ...string) error {
	if value.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		if k := value.Content[i].Value; !slices.Contains(keys, k) {
			return fmt.Errorf("line %d: unknown key %q in %s", value.Content[i].Line, k, section)
		}
	}
	return nil
}

// UnmarshalYAML rejects unknown keys.
func (c *SchedulingConfig) UnmarshalYAML(value *yaml.Node) error {
	if err := knownKeys(value, "scheduling", "project_limits", "priority"); err != nil {
		return err
	}
	type raw SchedulingConfig
	return value.Decode((*raw)(c))
}

// UnmarshalYAML rejects unknown keys.
func (c *ProjectLimitsConfig) UnmarshalYAML(value *yaml.Node) error {
	if err := knownKeys(value, "scheduling.project_limits", "mode", "max_claimed"); err != nil {
		return err
	}
	// Decoded untyped first: decoding into int would silently truncate 1.9 to 1.
	var raw struct {
		Mode       string         `yaml:"mode"`
		MaxClaimed map[string]any `yaml:"max_claimed"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	c.Mode, c.MaxClaimed = raw.Mode, nil
	for name, v := range raw.MaxClaimed {
		n, ok := v.(int)
		if !ok {
			return fmt.Errorf("scheduling.project_limits.max_claimed.%s must be an integer (got %v)", name, v)
		}
		if c.MaxClaimed == nil {
			c.MaxClaimed = make(map[string]int, len(raw.MaxClaimed))
		}
		c.MaxClaimed[name] = n
	}
	return nil
}

// UnmarshalYAML rejects unknown keys.
func (c *PriorityConfig) UnmarshalYAML(value *yaml.Node) error {
	if err := knownKeys(value, "scheduling.priority", "mode", "aging"); err != nil {
		return err
	}
	type raw PriorityConfig
	return value.Decode((*raw)(c))
}

func effectiveSchedulingMode(mode string) string {
	if mode = strings.TrimSpace(mode); mode == SchedulingReportOnly || mode == SchedulingEnforce {
		return mode
	}
	return SchedulingOff
}

// ProjectLimitsMode returns off, report-only or enforce. It is safe on a nil Config.
func (c *Config) ProjectLimitsMode() string {
	if c == nil {
		return SchedulingOff
	}
	return effectiveSchedulingMode(c.Scheduling.ProjectLimits.Mode)
}

// PriorityMode returns off, report-only or enforce. It is safe on a nil Config.
func (c *Config) PriorityMode() string {
	if c == nil {
		return SchedulingOff
	}
	return effectiveSchedulingMode(c.Scheduling.Priority.Mode)
}

// PriorityAging is how long a job waits before its effective priority rises one level.
func (c *Config) PriorityAging() time.Duration {
	if c != nil {
		if d, err := time.ParseDuration(strings.TrimSpace(c.Scheduling.Priority.Aging)); err == nil && d >= MinPriorityAging {
			return d
		}
	}
	return DefaultPriorityAging
}

// ProjectLimit returns the configured limit of a project.
func (c *Config) ProjectLimit(project string) (int, bool) {
	if c == nil || project == "" {
		return 0, false
	}
	n, ok := c.Scheduling.ProjectLimits.MaxClaimed[project]
	return n, ok
}

func (c *Config) validateScheduling() error {
	var errs []error
	for _, m := range []struct{ field, mode string }{
		{"scheduling.project_limits.mode", c.Scheduling.ProjectLimits.Mode},
		{"scheduling.priority.mode", c.Scheduling.Priority.Mode},
	} {
		switch strings.TrimSpace(m.mode) {
		case "", SchedulingOff, SchedulingReportOnly, SchedulingEnforce:
		default:
			errs = append(errs, fmt.Errorf("%s %q is not supported (allowed: off, report-only, enforce)", m.field, m.mode))
		}
	}
	for name, n := range c.Scheduling.ProjectLimits.MaxClaimed {
		if !ValidProjectName(name) {
			errs = append(errs, fmt.Errorf("scheduling.project_limits.max_claimed: invalid project name %q (want %s)", name, projectNamePattern))
		}
		if n < 1 {
			errs = append(errs, fmt.Errorf("scheduling.project_limits.max_claimed.%s must be >= 1 (got %d)", name, n))
		}
	}
	if raw := strings.TrimSpace(c.Scheduling.Priority.Aging); raw != "" {
		if d, err := time.ParseDuration(raw); err != nil || d < MinPriorityAging {
			errs = append(errs, fmt.Errorf("scheduling.priority.aging must be a duration of at least %s (got %q)", MinPriorityAging, raw))
		}
	}
	return errors.Join(errs...)
}
