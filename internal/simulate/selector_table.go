package simulate

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
)

type rawSelectorCandidate struct {
	Agent string `yaml:"agent" json:"agent"`
	Model string `yaml:"model" json:"model"`
	Pool  string `yaml:"pool" json:"pool"`
}

// LoadSelectorTable reads and validates a YAML or JSON Selector candidate table.
func LoadSelectorTable(path string) (map[string]map[string][]selector.Candidate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read selector table %q: %w", path, err)
	}
	var raw map[string]map[string][]rawSelectorCandidate
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse selector table %q: %w", path, err)
	}
	table := make(map[string]map[string][]selector.Candidate, len(raw))
	for role, weights := range raw {
		r := strings.TrimSpace(role)
		table[r] = make(map[string][]selector.Candidate, len(weights))
		for weight, cands := range weights {
			w := strings.TrimSpace(weight)
			out := make([]selector.Candidate, 0, len(cands))
			for _, c := range cands {
				out = append(out, selector.Candidate{
					Agent: strings.TrimSpace(c.Agent),
					Model: strings.TrimSpace(c.Model),
					Pool:  strings.TrimSpace(c.Pool),
				})
			}
			table[r][w] = out
		}
	}
	if err := selector.ValidateTable(table); err != nil {
		return nil, fmt.Errorf("validate selector table %q: %w", path, err)
	}
	return table, nil
}

// ParseAltPoolOverride parses one --alt-pools flag value: "primary=alt1,alt2", "primary=" (clear),
// or "*=alt1,alt2" (wildcard default).
func ParseAltPoolOverride(raw string) (string, []string, error) {
	raw = strings.TrimSpace(raw)
	primary, rhs, ok := strings.Cut(raw, "=")
	if !ok {
		return "", nil, fmt.Errorf("invalid --alt-pools %q: expected primary=alt1,alt2", raw)
	}
	primary = strings.TrimSpace(primary)
	if primary == "" {
		return "", nil, fmt.Errorf("invalid --alt-pools %q: primary pool must not be empty", raw)
	}
	rhs = strings.TrimSpace(rhs)
	if rhs == "" {
		return primary, []string{}, nil
	}
	parts := strings.Split(rhs, ",")
	alts := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		alts = append(alts, p)
	}
	return primary, alts, nil
}

// ApplyAltPoolOverrides resolves alt_pools for primaryPool using exact match before wildcard "*".
func ApplyAltPoolOverrides(overrides map[string][]string, primaryPool string, existing []string) []string {
	if len(overrides) == 0 {
		return existing
	}
	primaryPool = strings.TrimSpace(primaryPool)
	if alts, ok := overrides[primaryPool]; ok {
		return append([]string(nil), alts...)
	}
	if alts, ok := overrides["*"]; ok {
		return append([]string(nil), alts...)
	}
	return existing
}

// ParseReservePercentOverrides parses "pool=pct,pool2=pct2".
func ParseReservePercentOverrides(raw string) (map[string]float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := make(map[string]float64)
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		pool, valStr, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("invalid --reserve-percent entry %q: expected pool=pct", item)
		}
		pool = strings.TrimSpace(pool)
		valStr = strings.TrimSpace(valStr)
		if pool == "" || valStr == "" {
			return nil, fmt.Errorf("invalid --reserve-percent entry %q: expected pool=pct", item)
		}
		pct, err := strconv.ParseFloat(valStr, 64)
		if err != nil || math.IsNaN(pct) || math.IsInf(pct, 0) || pct < 0 || pct > 100 {
			return nil, fmt.Errorf("invalid --reserve-percent for pool %q: %q must be between 0 and 100", pool, valStr)
		}
		out[pool] = pct
	}
	return out, nil
}

// ParseDurationWithDays parses standard Go durations plus day shorthand like "7d" or "30d".
func ParseDurationWithDays(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, fmt.Errorf("duration must not be empty")
	}
	if strings.HasSuffix(raw, "d") && !strings.ContainsAny(raw[:len(raw)-1], "hmsuµn") {
		numStr := strings.TrimSuffix(raw, "d")
		days, err := strconv.ParseFloat(numStr, 64)
		if err != nil || math.IsNaN(days) || math.IsInf(days, 0) || days <= 0 {
			return 0, fmt.Errorf("invalid day duration %q", raw)
		}
		return time.Duration(days * float64(24*time.Hour)), nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid positive duration %q", raw)
	}
	return d, nil
}

// CloneConfig returns an independent deep copy of cfg via YAML round-trip.
func CloneConfig(cfg *config.Config) (*config.Config, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is nil")
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal config clone: %w", err)
	}
	cp, err := config.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse config clone: %w", err)
	}
	return cp, nil
}

// ApplyOverrides clones base, applies CLI overrides, validates the resulting candidate config,
// and returns (candidateCfg, paceApply, err).
// pace.mode="apply" is simulation-only: it sets paceApply=true while keeping config.Validate() strict.
func ApplyOverrides(base *config.Config, ov ConfigOverrides) (*config.Config, bool, error) {
	cand, err := CloneConfig(base)
	if err != nil {
		return nil, false, err
	}
	if cand.Pools == nil {
		cand.Pools = make(map[string]config.PoolConfig)
	}

	if v := strings.TrimSpace(ov.GateMode); v != "" {
		cand.Quota.GateMode = v
	}
	if v := strings.TrimSpace(ov.SelectorMode); v != "" {
		cand.Selector.Mode = v
	}
	if v := strings.TrimSpace(ov.UsageFormat); v != "" {
		if _, err := quota.NormalizeUsageFormat(v); err != nil {
			return nil, false, err
		}
		cand.Quota.UsageFormat = v
	}
	if ov.StaleAfter != nil {
		if *ov.StaleAfter <= 0 {
			return nil, false, fmt.Errorf("--stale-after must be > 0")
		}
		cand.Quota.StaleAfter = ov.StaleAfter.String()
	}
	if ov.GateCheckInterval != nil {
		if *ov.GateCheckInterval <= 0 {
			return nil, false, fmt.Errorf("--gate-check-interval must be > 0")
		}
		cand.Quota.GateCheckInterval = ov.GateCheckInterval.String()
	}

	paceApply := false
	if v := strings.TrimSpace(ov.PaceMode); v != "" {
		switch v {
		case "off":
			cand.Quota.Pace.Mode = "off"
		case "shadow":
			cand.Quota.Pace.Mode = "shadow"
		case "apply":
			// Live fleet.yaml only permits off|shadow; simulation tracks apply out-of-band.
			cand.Quota.Pace.Mode = "shadow"
			paceApply = true
		default:
			return nil, false, fmt.Errorf("unsupported --pace-mode %q (allowed: off, shadow, apply)", v)
		}
	}
	if ov.PaceUrgent != nil {
		v := *ov.PaceUrgent
		cand.Quota.Pace.UrgentPace = &v
	}
	if ov.PaceTie != nil {
		v := *ov.PaceTie
		cand.Quota.Pace.Tie = &v
	}
	if len(ov.ReservePercents) > 0 {
		for pool, pct := range ov.ReservePercents {
			pc, ok := cand.Pools[pool]
			if !ok {
				return nil, false, fmt.Errorf("--reserve-percent references unknown pool %q", pool)
			}
			pc.ReservePercent = pct
			// Clear schedule so the explicit CLI override is not shadowed by a time profile.
			pc.Schedule = nil
			cand.Pools[pool] = pc
		}
	}
	if v := strings.TrimSpace(ov.ProjectBudgetMode); v != "" {
		cand.Quota.ProjectBudget.Mode = v
	}

	// simulate reads snapshots from SQLite usage_snapshot_history rather than quota.usage_file,
	// so allow counterfactual --gate-mode enforce / --usage-format v1 overrides even when
	// the base config had gate_mode=off and an empty usage_file.
	if strings.TrimSpace(cand.Quota.UsageFile) == "" &&
		cand.Quota.EffectiveUsageFormat() == config.UsageFormatV1 &&
		cand.Quota.EffectiveGateMode() == config.GateModeEnforce {
		cand.Quota.UsageFile = "usage-history.json"
	}

	if err := cand.Validate(); err != nil {
		return nil, false, fmt.Errorf("invalid candidate config: %w", err)
	}
	return cand, paceApply, nil
}
