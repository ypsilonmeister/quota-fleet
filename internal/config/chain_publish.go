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
	Enabled        bool                              `yaml:"enabled"`
	AppID          int64                             `yaml:"app_id"`
	InstallationID int64                             `yaml:"installation_id"`
	PrivateKeyFile string                            `yaml:"private_key_file"`
	Repositories   map[string]ChainPublishRepository `yaml:"repositories"`
}

type ChainPublishRepository struct {
	NodeID string   `yaml:"node_id"`
	Tokens []string `yaml:"tokens"`
}

// PublishRepoID checks the current configuration's grant, including token scopes.
func (c *Config) PublishRepoID(owner, repo string) string {
	if c == nil || !c.Chains.Publish.Enabled || owner == "" || owner == LegacyTokenName || owner == "mcp-register" {
		return ""
	}
	r := c.Chains.Publish.Repositories[repo]
	if !slices.Contains(r.Tokens, owner) {
		return ""
	}
	for _, token := range c.API.Tokens {
		if strings.TrimSpace(token.Name) == owner && strings.TrimSpace(token.Token) != "" && slices.Contains(token.Scopes, ScopeRegister) && slices.Contains(token.Scopes, ScopePublish) {
			return r.NodeID
		}
	}
	return ""
}

func (c *Config) validateChainPublish() error {
	p := c.Chains.Publish
	if p.Enabled && (p.AppID <= 0 || p.InstallationID <= 0 || !filepath.IsAbs(p.PrivateKeyFile) || len(p.Repositories) == 0) {
		return errors.New("chains.publish requires app_id, installation_id, an absolute private_key_file, and repositories")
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
