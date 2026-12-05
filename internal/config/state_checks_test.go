package config

import (
	"testing"
)

func TestStateChecksValidation(t *testing.T) {
	base := func() *Config {
		return &Config{StateChecks: StateChecksConfig{Enabled: true, AppID: 2, InstallationID: 3, PrivateKeyFile: "/k/state.pem",
			Repositories: map[string]StateCheckRepository{"o/r": {NodeID: "R", RegisterTokens: []string{"a"}}}}}
	}
	if err := base().validateStateChecks(); err != nil {
		t.Fatal(err)
	}
	if err := (&Config{}).validateStateChecks(); err != nil {
		t.Fatal("disabled by default must be valid", err)
	}
	for name, modify := range map[string]func(*Config){
		"legacy": func(c *Config) {
			c.StateChecks.Repositories["o/r"] = StateCheckRepository{NodeID: "R", RegisterTokens: []string{LegacyTokenName}}
		},
		"mcp": func(c *Config) {
			c.StateChecks.Repositories["o/r"] = StateCheckRepository{NodeID: "R", EvidenceTokens: []string{"mcp-register"}}
		},
		"upper repo": func(c *Config) { c.StateChecks.Repositories["O/R"] = StateCheckRepository{NodeID: "R"} },
		"no node":    func(c *Config) { c.StateChecks.Repositories["o/r"] = StateCheckRepository{} },
		"local transport": func(c *Config) {
			c.Runtime.Adapter = RuntimeAdapterSSH
			c.Hosts = map[string]HostConfig{"h": {Transport: "local"}}
		},
		"publish app": func(c *Config) { c.Chains.Publish.AppID = 2 },
		"publish key": func(c *Config) { c.Chains.Publish.PrivateKeyFile = "/k/state.pem" },
	} {
		c := base()
		modify(c)
		if err := c.validateStateChecks(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestV2StateChecksRequireMatchingPublishNodeOnlyWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		state, v2, publish, mismatch, reject bool
	}{
		{true, false, true, true, false},
		{false, true, true, true, false},
		{true, true, false, true, false},
		{true, true, true, true, true},
		{true, true, true, false, false},
	} {
		cfg := &Config{StateChecks: StateChecksConfig{Enabled: tc.state, V2Enabled: tc.v2,
			AppID: 2, InstallationID: 3, PrivateKeyFile: "/k/state.pem",
			Repositories: map[string]StateCheckRepository{"o/r": {NodeID: "R"}}}}
		node := "R"
		if tc.mismatch {
			node = "other"
		}
		cfg.Chains.Publish = ChainPublishConfig{Enabled: tc.publish, Repositories: map[string]ChainPublishRepository{"o/r": {NodeID: node}}}
		if err := cfg.validateStateChecks(); (err != nil) != tc.reject {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
