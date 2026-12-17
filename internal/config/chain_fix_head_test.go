package config

import (
	"strings"
	"testing"
)

func TestFixHeadSettleMustBeShorterThanTimeout(t *testing.T) {
	for _, chains := range []ChainsConfig{
		{FixHeadSettle: "10m"},
		{FixHeadSettle: "2m", FixHeadTimeout: "1m"},
	} {
		c := &Config{Chains: chains}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "must be shorter than chains.fix_head_timeout") {
			t.Errorf("%+v: %v", chains, err)
		}
	}
}
