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

func TestPublishTokenAllowed(t *testing.T) {
	both := []string{ScopeRegister, ScopePublish}
	cfg := &Config{
		API: APIConfig{Tokens: []APITokenConfig{
			{Name: "publisher", Token: "a", Scopes: both},
			{Name: "register", Token: "b", Scopes: []string{ScopeRegister}},
			{Name: "publish", Token: "c", Scopes: []string{ScopePublish}},
			{Name: "mcp-register", Token: "d", Scopes: both},
			{Name: LegacyTokenName, Token: "e", Scopes: both},
		}},
		Chains: ChainsConfig{Publish: ChainPublishConfig{Enabled: true, AppID: 1, InstallationID: 1, PrivateKeyFile: "/k/publish.pem"}},
	}
	for name, want := range map[string]bool{"publisher": true, "register": false, "publish": false, "mcp-register": false, LegacyTokenName: false, "": false, "other": false} {
		if got := cfg.PublishTokenAllowed(name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
	cfg.Chains.Publish.Enabled = false
	if cfg.PublishTokenAllowed("publisher") {
		t.Error("disabled publish allowed")
	}
	cfg.API.Tokens = cfg.API.Tokens[:1]
	cfg.Chains.Publish.Enabled = true
	if err := cfg.validateChainPublish(); err != nil {
		t.Errorf("config without repositories rejected: %v", err)
	}
}
