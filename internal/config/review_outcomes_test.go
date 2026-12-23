package config

import (
	"testing"
	"time"
)

func TestReviewOutcomesConfig(t *testing.T) {
	var c Config
	if c.Chains.Outcomes.Enabled || c.Chains.Outcomes.EffectiveCheckInterval() != time.Hour {
		t.Fatal("defaults")
	}
	if err := c.validateReviewOutcomes(); err != nil {
		t.Fatal(err)
	}
	c.Chains.Outcomes.Enabled = true
	if c.validateReviewOutcomes() == nil {
		t.Fatal("enabled without an App must fail")
	}
	c.Chains.Publish = ChainPublishConfig{AppID: 1, InstallationID: 2, PrivateKeyFile: "/k"}
	if err := c.validateReviewOutcomes(); err != nil {
		t.Fatalf("publish.enabled=false is allowed: %v", err)
	}
	for _, bad := range []string{"x", "5m", "-1h"} {
		c.Chains.Outcomes.CheckInterval = bad
		if c.validateReviewOutcomes() == nil {
			t.Errorf("check_interval %q must fail", bad)
		}
	}
	c.Chains.Outcomes.CheckInterval = "10m"
	if err := c.validateReviewOutcomes(); err != nil {
		t.Fatal(err)
	}
}
