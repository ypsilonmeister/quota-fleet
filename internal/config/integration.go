package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	DefaultIntegrationCheckInterval = time.Minute
	MinIntegrationCheckInterval     = 30 * time.Second
)

// IntegrationConfig enables the integration queue for the listed repositories (docs/30).
type IntegrationConfig struct {
	Repositories  []string `yaml:"repositories"`
	CheckInterval string   `yaml:"check_interval"`
}

// EffectiveCheckInterval returns check_interval or its default.
func (c IntegrationConfig) EffectiveCheckInterval() time.Duration {
	return parseDurationOrDefault(c.CheckInterval, DefaultIntegrationCheckInterval)
}

// IntegrationRepositories returns the enabled repositories in lower case.
func (c *Config) IntegrationRepositories() []string {
	if c == nil {
		return nil
	}
	var out []string
	for _, r := range c.Chains.Integration.Repositories {
		out = append(out, strings.ToLower(strings.TrimSpace(r)))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

var integrationRepoPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?/[A-Za-z0-9_.-]{1,100}$`)

func (c *Config) validateIntegration() error {
	in := c.Chains.Integration
	if v := strings.TrimSpace(in.CheckInterval); v != "" {
		if d, err := time.ParseDuration(v); err != nil || d < MinIntegrationCheckInterval {
			return fmt.Errorf("chains.integration.check_interval must be a duration of at least %s (got %q)", MinIntegrationCheckInterval, v)
		}
	}
	for _, r := range c.IntegrationRepositories() {
		if !integrationRepoPattern.MatchString(r) {
			return fmt.Errorf("chains.integration.repositories: %q is not owner/repo", r)
		}
	}
	if len(in.Repositories) > 0 && !c.Chains.Publish.Enabled {
		return errors.New("chains.integration requires chains.publish.enabled and its GitHub App")
	}
	return nil
}
