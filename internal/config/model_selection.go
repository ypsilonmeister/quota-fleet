package config

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Chain model selection modes (docs/28).
const (
	ModelSelectionOff   = "off"
	ModelSelectionApply = "apply"
)

// Defaults of chains.model_selection.
const (
	DefaultModelSelectionMinSamples = 5
	DefaultModelSelectionWindow     = 14 * 24 * time.Hour
	DefaultModelSelectionRefresh    = time.Hour
)

// ModelSelectionConfig is chains.model_selection. The urgency threshold and tolerance
// are quota.pace.urgent_pace and quota.pace.tie.
type ModelSelectionConfig struct {
	Mode                    string                        `yaml:"mode"`
	MinSamples              int                           `yaml:"min_samples"`
	Window                  string                        `yaml:"window"`
	RefreshInterval         string                        `yaml:"refresh_interval"`
	SeparateImplementReview *bool                         `yaml:"separate_implement_review"`
	Steps                   map[string]ModelSelectionStep `yaml:"steps"`
}

// ModelSelectionStep is either a candidate list in quality order (the first one is the
// default) or a step to follow.
type ModelSelectionStep struct {
	Candidates []ModelCandidate `yaml:"candidates"`
	Follow     string           `yaml:"follow"`
	Effort     string           `yaml:"effort"`
}

// ModelCandidate is one model a step may run. Empty Weights means every weight.
type ModelCandidate struct {
	Agent   string   `yaml:"agent"`
	Model   string   `yaml:"model"`
	Effort  string   `yaml:"effort"`
	Weights []string `yaml:"weights"`
}

// EffectiveMode returns the mode, defaulting to "off".
func (m ModelSelectionConfig) EffectiveMode() string {
	if v := strings.TrimSpace(m.Mode); v != "" {
		return v
	}
	return ModelSelectionOff
}

// Apply reports whether registration selects models.
func (m ModelSelectionConfig) Apply() bool { return m.EffectiveMode() == ModelSelectionApply }

// EffectiveMinSamples returns min_samples, defaulting to 5.
func (m ModelSelectionConfig) EffectiveMinSamples() int {
	if m.MinSamples <= 0 {
		return DefaultModelSelectionMinSamples
	}
	return m.MinSamples
}

// EffectiveWindow returns the statistics window, defaulting to 14 days.
func (m ModelSelectionConfig) EffectiveWindow() time.Duration {
	return parseDurationOrDefault(m.Window, DefaultModelSelectionWindow)
}

// EffectiveRefreshInterval returns the aggregation period, defaulting to 1h.
func (m ModelSelectionConfig) EffectiveRefreshInterval() time.Duration {
	return parseDurationOrDefault(m.RefreshInterval, DefaultModelSelectionRefresh)
}

// EffectiveSeparateImplementReview defaults to true.
func (m ModelSelectionConfig) EffectiveSeparateImplementReview() bool {
	return m.SeparateImplementReview == nil || *m.SeparateImplementReview
}

// validate checks the scalar fields. The candidate table is checked by
// chainselect.ValidateConfig, which knows efforts and model families.
func (m ModelSelectionConfig) validate() error {
	var errs []error
	if mode := m.EffectiveMode(); mode != ModelSelectionOff && mode != ModelSelectionApply {
		errs = append(errs, fmt.Errorf("chains.model_selection.mode must be off or apply (got %q)", mode))
	}
	if m.MinSamples < 0 {
		errs = append(errs, errors.New("chains.model_selection.min_samples must be >= 0"))
	}
	errs = append(errs,
		validatePositiveDuration("chains.model_selection.window", m.Window),
		validatePositiveDuration("chains.model_selection.refresh_interval", m.RefreshInterval))
	return errors.Join(errs...)
}
