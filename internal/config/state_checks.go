package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

// StateChecksConfig enables the GitHub state acceptance checks (docs/25). It uses a
// dedicated read-only GitHub App, separate from chains.publish.
type StateChecksConfig struct {
	V2Enabled bool `yaml:"v2_enabled"`
	Enabled   bool `yaml:"enabled"`
	// PreconditionsEnabled turns on the launch preconditions (docs/28); it needs Enabled.
	PreconditionsEnabled bool                            `yaml:"preconditions_enabled"`
	AppID                int64                           `yaml:"app_id"`
	InstallationID       int64                           `yaml:"installation_id"`
	PrivateKeyFile       string                          `yaml:"private_key_file"`
	Repositories         map[string]StateCheckRepository `yaml:"repositories"`
}

// StateCheckRepository grants named tokens access to one repository.
type StateCheckRepository struct {
	NodeID         string   `yaml:"node_id"`
	RegisterTokens []string `yaml:"register_tokens"`
	EvidenceTokens []string `yaml:"evidence_tokens"`
}

func reservedStateCheckToken(name string) bool {
	return name == "" || name == LegacyTokenName || name == "mcp-register"
}

func (c *Config) namedTokenHasScope(name, scope string) bool {
	for _, t := range c.API.Tokens {
		if strings.TrimSpace(t.Name) == name && strings.TrimSpace(t.Token) != "" && slices.Contains(t.Scopes, scope) {
			return true
		}
	}
	return false
}

// StateCheckRepoID returns the configured node ID when the named token may currently
// register checks on repo, and "" otherwise.
func (c *Config) StateCheckRepoID(token, repo string) string {
	if c == nil || !c.StateChecks.Enabled || reservedStateCheckToken(token) {
		return ""
	}
	r := c.StateChecks.Repositories[repo]
	if !slices.Contains(r.RegisterTokens, token) || !c.namedTokenHasScope(token, ScopeRegister) {
		return ""
	}
	return r.NodeID
}

// StateCheckEvidenceAllowed reports whether the named token may read evidence of repo.
func (c *Config) StateCheckEvidenceAllowed(token, repo string) bool {
	if c == nil || !c.StateChecks.Enabled || reservedStateCheckToken(token) {
		return false
	}
	return slices.Contains(c.StateChecks.Repositories[repo].EvidenceTokens, token) && c.namedTokenHasScope(token, ScopeRead)
}

// PreconditionsEnabled controls registration, resume and evaluation of launch
// preconditions (docs/28).
func (c *Config) PreconditionsEnabled() bool {
	return c != nil && c.StateChecks.Enabled && c.StateChecks.PreconditionsEnabled
}

// V2StateChecksEnabled controls registration, resume and evaluation of v2 checks.
func (c *Config) V2StateChecksEnabled() bool {
	return c != nil && c.StateChecks.Enabled && c.StateChecks.V2Enabled
}

func (c *Config) validateStateChecks() error {
	p := c.StateChecks
	if p.Enabled && (p.AppID <= 0 || p.InstallationID <= 0 || !filepath.IsAbs(p.PrivateKeyFile) || len(p.Repositories) == 0) {
		return errors.New("state_checks requires app_id, installation_id, an absolute private_key_file, and repositories")
	}
	for repo, r := range p.Repositories {
		if !statecheck.ValidRepo(repo) || strings.TrimSpace(r.NodeID) == "" {
			return fmt.Errorf("state_checks.repositories.%s requires a lower-case owner/repo key and node_id", repo)
		}
		for _, name := range append(append([]string(nil), r.RegisterTokens...), r.EvidenceTokens...) {
			if reservedStateCheckToken(name) {
				return errors.New("state_checks grants require dedicated named tokens")
			}
		}
	}
	if p.PrivateKeyFile == "" {
		return nil
	}
	publish := c.Chains.Publish
	if (publish.AppID > 0 && publish.AppID == p.AppID) ||
		(publish.PrivateKeyFile != "" && filepath.Clean(publish.PrivateKeyFile) == filepath.Clean(p.PrivateKeyFile)) {
		return errors.New("state_checks requires a read-only GitHub App separate from chains.publish")
	}
	// A local transport launches jobs under the same identity as serve.
	if c.Runtime.EffectiveAdapter() == RuntimeAdapterSSH {
		for _, h := range c.Hosts {
			if h.Transport == "local" {
				return errors.New("state_checks credentials require worker isolation from serve; local transport shares the serve identity")
			}
		}
	}
	return nil
}
