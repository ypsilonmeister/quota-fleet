package store

import (
	"fmt"
	"slices"
	"strings"
)

// Per-job reasoning effort values (docs/21).
const (
	EffortLow        = "low"
	EffortMedium     = "medium"
	EffortHigh       = "high"
	EffortXHigh      = "xhigh"
	EffortMax        = "max"
	EffortUltra      = "ultra"
	EffortPersistent = "persistent"
)

// ValidEfforts lists all known effort values in declaration order.
var ValidEfforts = []string{
	EffortLow,
	EffortMedium,
	EffortHigh,
	EffortXHigh,
	EffortMax,
	EffortUltra,
	EffortPersistent,
}

// EffortAgents lists the agents whose launch command can carry an effort (docs/21).
var EffortAgents = []string{"claude", "codex"}

var validEffortsByAgent = map[string][]string{
	"claude": {EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	"codex":  {EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax, EffortUltra, EffortPersistent},
}

// ValidateEffort checks a job's effort against its agent (docs/21).
// An empty effort is always valid (the agent's own default is used). Otherwise the agent must
// support effort on launch (claude, codex) and the effort must be in that agent's allowed set
// (claude: low..max; codex: low..persistent). agy is rejected because its effort is part of
// the model ID; any other or empty agent is rejected because the effort could not be applied.
// Errors wrap ErrInvalidInput.
func ValidateEffort(agent, effort string) error {
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return nil
	}
	agent = strings.TrimSpace(agent)
	allowed, ok := validEffortsByAgent[agent]
	if !ok {
		switch agent {
		case "agy":
			return fmt.Errorf("%w: effort cannot be combined with agent agy (agy selects effort through the model ID, e.g. gemini-4-neon-medium)", ErrInvalidInput)
		case "":
			return fmt.Errorf("%w: effort %q requires an agent (%s); the job has no agent", ErrInvalidInput, effort, strings.Join(EffortAgents, "|"))
		default:
			return fmt.Errorf("%w: effort is not supported for agent %q (supported: %s)", ErrInvalidInput, agent, strings.Join(EffortAgents, "|"))
		}
	}
	if !slices.Contains(allowed, effort) {
		return fmt.Errorf("%w: effort %q is not supported for agent %s (supported: %s)", ErrInvalidInput, effort, agent, strings.Join(allowed, "|"))
	}
	return nil
}
