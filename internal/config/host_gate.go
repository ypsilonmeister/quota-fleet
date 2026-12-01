package config

import (
	"strings"
	"time"
)

const (
	HostGateProbeInterval     = time.Minute
	HostGateProbeTimeout      = 10 * time.Second
	HostGateTTL               = 3 * time.Minute
	HostGateFailureThreshold  = 2
	HostGateRecoveryThreshold = 2
	HostGatePrepareLimit      = 3
	HostGateLongHold          = 24 * time.Hour
)

type HostGateConfig struct {
	Mode string `yaml:"mode"`
	// PrepareRetry is independent of Mode, including in report-only mode.
	PrepareRetry bool `yaml:"prepare_retry"`
}

func (g HostGateConfig) EffectiveMode() string {
	if g.Mode == "" {
		return "report-only"
	}
	return g.Mode
}

func (h HostConfig) HostGateProbes() bool {
	os := strings.ToLower(strings.TrimSpace(h.OS))
	return os == "" || os == "linux"
}

func (c *Config) HostClaimLimit(host string) int {
	if limit := c.Hosts[host].MaxClaimed; limit > 0 {
		return limit
	}
	return c.Limits.EffectiveMaxClaimed()
}
