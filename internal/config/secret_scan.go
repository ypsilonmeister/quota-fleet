package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
)

// Secret scan modes (docs/28).
const (
	SecretScanOff     = "off"
	SecretScanDryRun  = "dry_run"
	SecretScanEnforce = "enforce"
)

const maxEnvFileBytes = 1 << 20

// SecretScanConfig configures the secret scan at registration and before publish.
type SecretScanConfig struct {
	Mode          string           `yaml:"mode"`
	EnvFiles      []string         `yaml:"env_files"`
	InternalHosts []string         `yaml:"internal_hosts"`
	Rules         []SecretScanRule `yaml:"rules"`
}

// SecretScanRule is a custom rule.
type SecretScanRule struct {
	ID      string   `yaml:"id"`
	Pattern string   `yaml:"pattern"`
	Phases  []string `yaml:"phases"`
}

// EffectiveSecretScanMode is secret_scan.mode, or enforce when omitted.
func (c *Config) EffectiveSecretScanMode() string {
	if c == nil || strings.TrimSpace(c.SecretScan.Mode) == "" {
		return SecretScanEnforce
	}
	return strings.TrimSpace(c.SecretScan.Mode)
}

func (c *Config) secretScanRules() []secretscan.Rule {
	var out []secretscan.Rule
	for _, r := range c.SecretScan.Rules {
		out = append(out, secretscan.Rule{ID: r.ID, Pattern: r.Pattern, Phases: r.Phases})
	}
	return out
}

func (c *Config) validateSecretScan() error {
	var errs []error
	switch c.EffectiveSecretScanMode() {
	case SecretScanOff, SecretScanDryRun, SecretScanEnforce:
	default:
		errs = append(errs, errors.New("secret_scan.mode must be off, dry_run or enforce"))
	}
	for i, p := range c.SecretScan.EnvFiles {
		if !filepath.IsAbs(p) {
			errs = append(errs, fmt.Errorf("secret_scan.env_files[%d] must be an absolute path", i))
		}
	}
	if err := secretscan.ValidateRules(c.secretScanRules()); err != nil {
		errs = append(errs, fmt.Errorf("secret_scan.%w", err))
	}
	return errors.Join(errs...)
}

// SecretScanOptions reads env_files and gathers the secrets the server already holds. The
// caller adds the fingerprint key. A nil config has the built-in rules only. Errors never
// quote file contents.
func (c *Config) SecretScanOptions() (secretscan.Options, error) {
	var o secretscan.Options
	if c == nil {
		return o, nil
	}
	o.InternalHosts, o.Rules = c.SecretScan.InternalHosts, c.secretScanRules()
	for _, path := range c.SecretScan.EnvFiles {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxEnvFileBytes {
			return o, fmt.Errorf("secret_scan.env_files: cannot read %s as a regular file of at most %d bytes", path, maxEnvFileBytes)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return o, fmt.Errorf("secret_scan.env_files: cannot read %s", path)
		}
		o.KnownValues = append(o.KnownValues, envValues(data)...)
	}
	o.KnownValues = append(o.KnownValues, c.API.Token, c.Evaluator.ResolveAPIKey(nil))
	for _, t := range c.API.Tokens {
		o.KnownValues = append(o.KnownValues, t.Token)
	}
	for _, h := range c.Hosts {
		for _, a := range h.Agents {
			for name, value := range a.Env {
				upper := strings.ToUpper(name)
				for _, word := range []string{"TOKEN", "SECRET", "PASSWORD", "KEY"} {
					if strings.Contains(upper, word) {
						o.KnownValues = append(o.KnownValues, value)
						break
					}
				}
			}
		}
	}
	return o, nil
}

func envValues(data []byte) []string {
	var out []string
	for _, line := range bytes.Split(data, []byte("\n")) {
		s := strings.TrimSpace(string(line))
		if strings.HasPrefix(s, "#") {
			continue
		}
		_, v, ok := strings.Cut(strings.TrimPrefix(s, "export "), "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') {
			if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
				v = v[1 : end+1]
			}
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		out = append(out, v)
	}
	return out
}
