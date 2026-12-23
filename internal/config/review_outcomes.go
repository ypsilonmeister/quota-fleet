package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultReviewOutcomeCheckInterval = time.Hour
	MinReviewOutcomeCheckInterval     = 10 * time.Minute
)

// ReviewOutcomesConfig enables reading what happened to reviewed pull requests
// (docs/29). It reads with the chains.publish App; chains.publish.enabled may be false.
type ReviewOutcomesConfig struct {
	Enabled       bool   `yaml:"enabled"`
	CheckInterval string `yaml:"check_interval"`
}

// EffectiveCheckInterval returns check_interval or its default.
func (c ReviewOutcomesConfig) EffectiveCheckInterval() time.Duration {
	return parseDurationOrDefault(c.CheckInterval, DefaultReviewOutcomeCheckInterval)
}

func (c *Config) validateReviewOutcomes() error {
	o := c.Chains.Outcomes
	if v := strings.TrimSpace(o.CheckInterval); v != "" {
		if d, err := time.ParseDuration(v); err != nil || d < MinReviewOutcomeCheckInterval {
			return fmt.Errorf("chains.outcomes.check_interval must be a duration of at least %s (got %q)", MinReviewOutcomeCheckInterval, v)
		}
	}
	p := c.Chains.Publish
	if o.Enabled && (p.AppID <= 0 || p.InstallationID <= 0 || !filepath.IsAbs(p.PrivateKeyFile)) {
		return errors.New("chains.outcomes requires chains.publish app_id, installation_id, and an absolute private_key_file")
	}
	return nil
}
