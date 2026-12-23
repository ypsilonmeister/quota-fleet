package config

import (
	"strings"
	"testing"
	"time"
)

func TestQuotaHistoryConfig(t *testing.T) {
	def := QuotaConfig{}.History
	if !def.IsEnabled() || def.EffectiveRetention() != 2160*time.Hour {
		t.Errorf("default = %t %v", def.IsEnabled(), def.EffectiveRetention())
	}
	cfg, err := Parse([]byte("quota:\n  history:\n    enabled: false\n    retention: 48h\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Quota.History.IsEnabled() || cfg.Quota.History.EffectiveRetention() != 48*time.Hour {
		t.Errorf("parsed = %+v", cfg.Quota.History)
	}
	cfg.Quota.History.Retention = "-1h"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "quota.history.retention") {
		t.Errorf("Validate = %v", err)
	}
}
