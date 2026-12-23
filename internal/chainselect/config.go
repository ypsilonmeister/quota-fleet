package chainselect

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// stepOrder is the decision order; a step may only follow an earlier one.
var stepOrder = []string{store.ChainStepDesign, store.ChainStepDesignReview, store.ChainStepDesignFix,
	store.ChainStepImplement, store.ChainStepFix, store.ChainStepReview}

var weights = []string{chain.WeightLight, chain.WeightStandard, chain.WeightHeavy}

// ValidateConfig checks the candidate table of an enabled model selection.
func ValidateConfig(cfg *config.Config) error {
	if cfg == nil || !cfg.Chains.ModelSelection.Apply() {
		return nil
	}
	m := cfg.Chains.ModelSelection
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("chains.model_selection."+format, args...))
	}
	names := make([]string, 0, len(m.Steps))
	for name := range m.Steps {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !slices.Contains(stepOrder, name) {
			fail("steps.%s: unknown step", name)
		}
	}
	agents := append([]string{"claude", "codex", "agy"}, cfg.AllAgents()...)
	for i, name := range stepOrder {
		step, ok := m.Steps[name]
		if !ok || (step.Follow == "") == (len(step.Candidates) == 0) {
			fail("steps.%s: needs either candidates or follow", name)
			continue
		}
		if step.Follow != "" && (name == store.ChainStepImplement || name == store.ChainStepReview) {
			// Selection pairs these two and reads their own candidates.
			fail("steps.%s: needs candidates; follow is not supported", name)
			continue
		}
		if step.Follow != "" {
			from := slices.Index(stepOrder, step.Follow)
			if from < 0 || from >= i || m.Steps[step.Follow].Follow != "" {
				fail("steps.%s.follow must name an earlier step with candidates", name)
			}
			if step.Effort != "" && !slices.Contains(store.ValidEfforts, step.Effort) {
				fail("steps.%s.effort: unknown effort %q", name, step.Effort)
			}
			continue
		}
		for n, c := range step.Candidates {
			switch {
			case c.Model == "" || !slices.Contains(agents, c.Agent):
				fail("steps.%s.candidates[%d]: needs a configured agent and a model", name, n)
				continue
			case store.ValidateEffort(c.Agent, c.Effort) != nil:
				fail("steps.%s.candidates[%d]: %v", name, n, store.ValidateEffort(c.Agent, c.Effort))
			case quota.ResolvePoolByAppliesTo(cfg.Pools, c.Agent, c.Model) == "":
				fail("steps.%s.candidates[%d]: no pool applies to %s/%s", name, n, c.Agent, c.Model)
			}
			for _, w := range c.Weights {
				if !slices.Contains(weights, w) {
					fail("steps.%s.candidates[%d]: unknown weight %q", name, n, w)
				}
			}
		}
	}
	if m.EffectiveSeparateImplementReview() {
		for _, name := range []string{store.ChainStepImplement, store.ChainStepReview} {
			for _, w := range weights {
				families := map[string]bool{}
				for _, c := range m.Steps[name].Candidates {
					if len(c.Weights) == 0 || slices.Contains(c.Weights, w) {
						families[quota.ModelFamily(c.Model)] = true
					}
				}
				if len(families) < 2 {
					fail("steps.%s: separate_implement_review needs candidates of two model families for weight %s", name, w)
				}
			}
		}
	}
	return errors.Join(errs...)
}
