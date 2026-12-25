package chain

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Step weights (docs/28). The canonical form omits the standard weight.
const (
	WeightLight    = "light"
	WeightStandard = "standard"
	WeightHeavy    = "heavy"
)

// SelectionModeChain marks a job whose model was chosen at chain registration.
const SelectionModeChain = "chain"

// SelectionExplicit is the reason code of a step the definition fully specified.
const SelectionExplicit = "explicit"

// ModelSelection is what registration decided, saved as chain_runs.selection_json.
type ModelSelection struct {
	Steps []StepSelection `json:"steps"`
}

// StepSelection is the decision for one job step.
type StepSelection struct {
	Step   string `json:"step"`
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Effort string `json:"effort,omitempty"`
	Pool   string `json:"pool,omitempty"`
	Code   string `json:"code"`
	// Auto is true when the server filled agent, model or effort.
	Auto      bool             `json:"auto"`
	Reason    string           `json:"reason"`
	Cost      *CostEstimate    `json:"cost,omitempty"`
	PoolState *SelectionPool   `json:"pool_state,omitempty"`
	Excluded  []ExcludedOption `json:"excluded,omitempty"`
}

// CostEstimate is the weekly cost used for a candidate and the statistics behind it.
type CostEstimate struct {
	// Weekly is meaningful unless Basis is "insufficient".
	Weekly     float64          `json:"weekly"`
	Basis      string           `json:"basis"` // solo | upper_bound | insufficient
	Converted  bool             `json:"converted"`
	SoloWeekly store.WindowStat `json:"solo_weekly"`
	SoloShort  store.WindowStat `json:"solo_short"`
	AllWeekly  store.WindowStat `json:"all_weekly"`
	AllShort   store.WindowStat `json:"all_short"`
}

// SelectionPool is the state of a pool when the step was decided.
type SelectionPool struct {
	Name             string     `json:"name"`
	Status           string     `json:"status"`
	WeeklyRemaining  int        `json:"weekly_remaining_percent"`
	WeeklyResetAt    *time.Time `json:"weekly_reset_at,omitempty"`
	ShortRemaining   *int       `json:"short_remaining_percent,omitempty"`
	Committed        float64    `json:"committed"`
	CommittedUnknown int        `json:"committed_unknown"`
	Headroom         float64    `json:"headroom"`
	Pace             float64    `json:"pace"`
}

// ExcludedOption is a candidate that was not chosen.
type ExcludedOption struct {
	Agent  string `json:"agent"`
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// HasAuto reports whether the server chose anything.
func (m *ModelSelection) HasAuto() bool {
	if m == nil {
		return false
	}
	for _, s := range m.Steps {
		if s.Auto {
			return true
		}
	}
	return false
}

// DecodeSelection reads chain_runs.selection_json; empty means no selection.
func DecodeSelection(raw string) (*ModelSelection, error) {
	if raw == "" {
		return nil, nil
	}
	var m ModelSelection
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("decode stored model selection: %w", err)
	}
	return &m, nil
}

// ApplySelection returns a copy of d with the blanks the selection decided filled in.
// d and its step templates are not modified.
func ApplySelection(d *Definition, m *ModelSelection) *Definition {
	out := *d
	if m == nil {
		return &out
	}
	for _, s := range m.Steps {
		if !s.Auto {
			continue
		}
		var slot **StepTemplate
		switch s.Step {
		case store.ChainStepDesign:
			slot = &out.Steps.Design
		case store.ChainStepDesignReview:
			slot = &out.Steps.DesignReview
		case store.ChainStepDesignFix:
			slot = &out.Steps.DesignFix
		case store.ChainStepImplement:
			slot = &out.Steps.Implement
		case store.ChainStepReview:
			slot = &out.Steps.Review
		case store.ChainStepFix:
			slot = &out.Steps.Fix
		}
		if slot == nil || *slot == nil {
			continue
		}
		t := **slot
		if t.Agent == "" {
			t.Agent = s.Agent
		}
		if t.Model == "" {
			t.Model = s.Model
		}
		if t.Effort == "" {
			t.Effort = s.Effort
		}
		t.Selection = s.Reason
		*slot = &t
	}
	return &out
}

// EffectiveDefinition is the run's definition with its saved selection applied.
func EffectiveDefinition(run *store.ChainRun) (*Definition, error) {
	d, err := DecodeStored(run.DefinitionJSON)
	if err != nil {
		return nil, err
	}
	m, err := DecodeSelection(run.SelectionJSON)
	if err != nil {
		return nil, err
	}
	return ApplySelection(d, m), nil
}

// CheckAgentsPresent is the agent requirement of definitions registered without model
// selection.
func (d *Definition) CheckAgentsPresent() error {
	for _, name := range d.JobSteps() {
		if t := d.Step(name); t != nil && t.Agent == "" {
			return fmt.Errorf("%w: steps.%s.agent is required in C1", ErrInvalidDefinition, name)
		}
	}
	return nil
}
