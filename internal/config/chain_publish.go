package config

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
)

// ChainPublishConfig is server-only configuration. Enable it on an isolated
// serve host with a dedicated GitHub App installed on the permitted repositories.
type ChainPublishConfig struct {
	Enabled        bool   `yaml:"enabled"`
	AppID          int64  `yaml:"app_id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyFile string `yaml:"private_key_file"`
	// LegacyRepositories is the removed per-repository grant list. It authorizes nothing;
	// doctor compares it with the App installation during migration (docs/22 §13).
	LegacyRepositories map[string]ChainPublishRepository `yaml:"repositories"`
}

type ChainPublishRepository struct {
	NodeID string   `yaml:"node_id"`
	Tokens []string `yaml:"tokens"`
}

// PublishTokenAllowed reports whether the named token may currently publish. Which
// repositories it reaches is decided by the publish GitHub App installation.
func (c *Config) PublishTokenAllowed(owner string) bool {
	if c == nil || !c.Chains.Publish.Enabled || owner == "" || owner == LegacyTokenName || owner == "mcp-register" {
		return false
	}
	for _, t := range c.API.Tokens {
		if strings.TrimSpace(t.Name) == owner && strings.TrimSpace(t.Token) != "" && slices.Contains(t.Scopes, ScopeRegister) && slices.Contains(t.Scopes, ScopePublish) {
			return true
		}
	}
	return false
}

func (c *Config) validateChainPublish() error {
	p := c.Chains.Publish
	if p.Enabled && (p.AppID <= 0 || p.InstallationID <= 0 || !filepath.IsAbs(p.PrivateKeyFile)) {
		return errors.New("chains.publish requires app_id, installation_id, and an absolute private_key_file")
	}
	// A local transport launches jobs under the same identity as serve.
	if p.PrivateKeyFile != "" && c.Runtime.EffectiveAdapter() == RuntimeAdapterSSH {
		for _, h := range c.Hosts {
			if h.Transport == "local" {
				return errors.New("chains.publish credentials require worker isolation from serve; local transport shares the serve identity")
			}
		}
	}
	for _, t := range c.API.Tokens {
		name := strings.TrimSpace(t.Name)
		if (name == LegacyTokenName || name == "mcp-register") && slices.Contains(t.Scopes, ScopePublish) {
			return errors.New("publish scope requires a dedicated named token")
		}
	}
	return nil
}

// HasApprover reports whether some configured token may decide the approvals of a run
// owned by owner: it holds the approve scope and has another name (docs/29).
func (c *Config) HasApprover(owner string) bool {
	if c == nil {
		return false
	}
	for _, t := range c.API.Tokens {
		name := strings.TrimSpace(t.Name)
		if name != "" && name != owner && strings.TrimSpace(t.Token) != "" && slices.Contains(t.Scopes, ScopeApprove) {
			return true
		}
	}
	return false
}
