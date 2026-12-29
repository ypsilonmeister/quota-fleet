package rough

import (
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
)

// Selection modes recorded on rough_tasks.
const (
	SelectionExplicit = "explicit"
	SelectionApplied  = "applied"
	SelectionFallback = "fallback"
)

// SelectInput describes the inputs for initial provider/pool/model selection at turn 1 start.
type SelectInput struct {
	Host     string
	Agent    string
	Model    string
	Pool     string
	Weight   string
	Config   *config.Config
	Usage    *quota.Snapshot
	UsageErr error
	Eval     quota.EvalOptions
	GateMode string
	// AvailableAgents optionally restricts candidates to agents known to exist on Host.
	// Empty means infer from Config (host.Agents if non-empty, else top-level Agents, else all).
	AvailableAgents []string
}

// SelectResult holds the chosen (agent, model, pool) or indicates that turn 1 must wait
// before locking a provider (when all candidate pools are exhausted under gate_mode=enforce).
type SelectResult struct {
	Agent           string
	Model           string
	Pool            string
	SelectionMode   string
	SelectionReason string
	WaitForQuota    bool
	WaitReason      string
}

// SelectInitialProvider implements Spec #6 / Design §7:
//   - If model is explicitly specified, explicit choice always wins.
//   - If model is omitted, evaluate selector.Candidates(RoleMisc, weight) filtered to the
//     host's configured agents (and explicit agent if provided), exclude exhausted/cooling/
//     budget-capped/unmeasured pools, and prioritize the healthy pool with the soonest reset
//     using quota.EvaluateGate.
//   - When all measured pools are exhausted/cooling under gate_mode=enforce, return
//     WaitForQuota=true without locking a provider so whichever pool recovers first wins.
func SelectInitialProvider(in SelectInput) (SelectResult, error) {
	agent := strings.TrimSpace(in.Agent)
	model := strings.TrimSpace(in.Model)
	pool := strings.TrimSpace(in.Pool)
	weight := strings.TrimSpace(in.Weight)
	if weight == "" {
		weight = selector.WeightStandard
	}

	// 1. Explicit model always wins.
	if model != "" {
		if agent == "" {
			agent = InferAgentForModel(in.Config, in.Host, model)
		}
		if agent == "" {
			return SelectResult{}, fmt.Errorf("cannot infer agent for explicit model %q; specify agent explicitly", model)
		}
		if pool == "" && in.Config != nil {
			pool = quota.ResolvePoolByAppliesTo(in.Config.Pools, agent, model)
		}
		if pool == "" {
			pool = selector.PoolFor(agent, model)
		}
		return SelectResult{
			Agent:           agent,
			Model:           model,
			Pool:            pool,
			SelectionMode:   SelectionExplicit,
			SelectionReason: fmt.Sprintf("explicit model=%s agent=%s pool=%s", model, agent, pool),
		}, nil
	}

	// 2. Auto-selection at turn 1 start.
	cands := filterCandidates(selector.Candidates(selector.RoleMisc, weight), agent, pool, configuredHostAgents(in))
	if len(cands) == 0 {
		// Widen across standard weight if weight=light filtered out the explicit agent.
		if weight != selector.WeightStandard {
			cands = filterCandidates(selector.Candidates(selector.RoleMisc, selector.WeightStandard), agent, pool, configuredHostAgents(in))
		}
	}
	if len(cands) == 0 {
		// Fallback to any known candidate matching agent/pool.
		for _, w := range []string{selector.WeightStandard, selector.WeightHeavy, selector.WeightLight} {
			cands = append(cands, filterCandidates(selector.Candidates(selector.RoleMisc, w), agent, pool, configuredHostAgents(in))...)
		}
		cands = dedupCandidates(cands)
	}
	if len(cands) == 0 {
		if agent != "" {
			if pool == "" && in.Config != nil {
				pool = quota.ResolvePoolByAppliesTo(in.Config.Pools, agent, "")
			}
			return SelectResult{
				Agent:           agent,
				Model:           "",
				Pool:            pool,
				SelectionMode:   SelectionFallback,
				SelectionReason: fmt.Sprintf("explicit agent=%s without table candidate; using agent default", agent),
			}, nil
		}
		return SelectResult{}, fmt.Errorf("no candidate agent/model available on host %q", in.Host)
	}

	var (
		healthy       []selector.Candidate
		unknown       []selector.Candidate
		exhausted     []candEval
		notes         []string
		byPool        = make(map[string]selector.Candidate, len(cands))
		evalForGate   = in.Eval.ForGate(false)
		gateMode      = strings.TrimSpace(in.GateMode)
		allUnmeasured = true
	)
	for _, c := range cands {
		ev := quota.EvaluatePool(c.Pool, in.Usage, in.Eval)
		if ev.Status != quota.PoolUnmeasured {
			allUnmeasured = false
		}
		switch ev.Status {
		case quota.PoolHealthy:
			healthy = append(healthy, c)
			if _, exists := byPool[c.Pool]; !exists {
				byPool[c.Pool] = c
			}
			notes = append(notes, fmt.Sprintf("%s: healthy", c.Pool))
		case quota.PoolExhausted:
			exhausted = append(exhausted, candEval{cand: c, eval: ev})
			notes = append(notes, fmt.Sprintf("%s: exhausted(%s)", c.Pool, ev.BlockedBy))
		case quota.PoolCooldown:
			exhausted = append(exhausted, candEval{cand: c, eval: ev})
			notes = append(notes, fmt.Sprintf("%s: cooldown", c.Pool))
		case quota.PoolBudget:
			exhausted = append(exhausted, candEval{cand: c, eval: ev})
			notes = append(notes, fmt.Sprintf("%s: project_budget", c.Pool))
		case quota.PoolUnmeasured:
			notes = append(notes, fmt.Sprintf("%s: unmeasured", c.Pool))
		default:
			unknown = append(unknown, c)
			why := ev.Reason
			if in.UsageErr != nil {
				why = "usage_unavailable"
			}
			notes = append(notes, fmt.Sprintf("%s: %s(%s)", c.Pool, ev.Status, why))
		}
	}

	// Case A: At least one healthy pool -> use quota.EvaluateGate for soonest-reset ordering.
	if len(healthy) > 0 {
		chosen := healthy[0]
		if len(healthy) > 1 {
			alts := make([]string, 0, len(healthy)-1)
			seen := map[string]struct{}{healthy[0].Pool: {}}
			for _, h := range healthy[1:] {
				if _, dup := seen[h.Pool]; dup {
					continue
				}
				seen[h.Pool] = struct{}{}
				alts = append(alts, h.Pool)
			}
			ge := quota.EvaluateGate(healthy[0].Pool, alts, in.Usage, evalForGate)
			if ge.SelectedPool != "" {
				if c, ok := byPool[ge.SelectedPool]; ok {
					chosen = c
				}
			}
		}
		return SelectResult{
			Agent:           chosen.Agent,
			Model:           chosen.Model,
			Pool:            chosen.Pool,
			SelectionMode:   SelectionApplied,
			SelectionReason: fmt.Sprintf("auto-selected %s/%s on pool %s (soonest-reset healthy); %s", chosen.Agent, chosen.Model, chosen.Pool, strings.Join(notes, ", ")),
		}, nil
	}

	// Case B: Snapshot missing/stale -> deterministic fallback to first unknown (non-excluded) candidate.
	if len(unknown) > 0 {
		chosen := unknown[0]
		return SelectResult{
			Agent:           chosen.Agent,
			Model:           chosen.Model,
			Pool:            chosen.Pool,
			SelectionMode:   SelectionFallback,
			SelectionReason: fmt.Sprintf("fallback to %s/%s on pool %s (usage snapshot unavailable/stale); %s", chosen.Agent, chosen.Model, chosen.Pool, strings.Join(notes, ", ")),
		}, nil
	}

	// Case C: All candidates unmeasured -> deterministic fallback to first candidate.
	if allUnmeasured {
		chosen := cands[0]
		return SelectResult{
			Agent:           chosen.Agent,
			Model:           chosen.Model,
			Pool:            chosen.Pool,
			SelectionMode:   SelectionFallback,
			SelectionReason: fmt.Sprintf("fallback to %s/%s on pool %s (all candidates unmeasured); %s", chosen.Agent, chosen.Model, chosen.Pool, strings.Join(notes, ", ")),
		}, nil
	}

	// Case D: All measured pools are exhausted/cooling/budget-capped.
	if gateMode == config.GateModeEnforce {
		return SelectResult{
			WaitForQuota:    true,
			WaitReason:      fmt.Sprintf("all candidate pools exhausted; %s", strings.Join(notes, ", ")),
			SelectionReason: fmt.Sprintf("waiting for candidate pool recovery; %s", strings.Join(notes, ", ")),
		}, nil
	}

	// Under gate_mode off/dry-run: pick the candidate with the soonest reset, lock it, and launch.
	chosen := pickSoonestResetCandidate(exhausted, cands[0])
	return SelectResult{
		Agent:           chosen.Agent,
		Model:           chosen.Model,
		Pool:            chosen.Pool,
		SelectionMode:   SelectionFallback,
		SelectionReason: fmt.Sprintf("fallback to %s/%s on pool %s (all pools exhausted, gate_mode=%s); %s", chosen.Agent, chosen.Model, chosen.Pool, gateMode, strings.Join(notes, ", ")),
	}, nil
}

type candEval struct {
	cand selector.Candidate
	eval quota.PoolEvaluation
}

func pickSoonestResetCandidate(exhausted []candEval, fallback selector.Candidate) selector.Candidate {
	if len(exhausted) == 0 {
		return fallback
	}
	best := exhausted[0].cand
	var bestReset *time.Time
	for _, ce := range exhausted {
		r := candidateResetTime(ce.eval)
		if r == nil {
			continue
		}
		if bestReset == nil || r.Before(*bestReset) {
			t := *r
			bestReset = &t
			best = ce.cand
		}
	}
	return best
}

func candidateResetTime(ev quota.PoolEvaluation) *time.Time {
	if ev.Cooldown != nil && !ev.Cooldown.ActiveUntil.IsZero() {
		t := ev.Cooldown.ActiveUntil
		return &t
	}
	if ev.Budget != nil && !ev.Budget.ResetAt.IsZero() {
		t := ev.Budget.ResetAt
		return &t
	}
	if ev.Snapshot != nil {
		if ev.Snapshot.ShortResetAt != nil && !ev.Snapshot.ShortResetAt.IsZero() {
			t := *ev.Snapshot.ShortResetAt
			return &t
		}
		if ev.Snapshot.WeeklyResetAt != nil && !ev.Snapshot.WeeklyResetAt.IsZero() {
			t := *ev.Snapshot.WeeklyResetAt
			return &t
		}
	}
	return nil
}

func configuredHostAgents(in SelectInput) map[string]struct{} {
	if len(in.AvailableAgents) > 0 {
		m := make(map[string]struct{}, len(in.AvailableAgents))
		for _, a := range in.AvailableAgents {
			if s := strings.ToLower(strings.TrimSpace(a)); s != "" {
				m[s] = struct{}{}
			}
		}
		return m
	}
	if in.Config == nil {
		return nil
	}
	if h, ok := in.Config.Hosts[strings.TrimSpace(in.Host)]; ok && len(h.Agents) > 0 {
		m := make(map[string]struct{}, len(h.Agents))
		for a := range h.Agents {
			if s := strings.ToLower(strings.TrimSpace(a)); s != "" {
				m[s] = struct{}{}
			}
		}
		return m
	}
	if len(in.Config.Agents) > 0 {
		m := make(map[string]struct{}, len(in.Config.Agents))
		for a := range in.Config.Agents {
			if s := strings.ToLower(strings.TrimSpace(a)); s != "" {
				m[s] = struct{}{}
			}
		}
		return m
	}
	return nil
}

func filterCandidates(cands []selector.Candidate, explicitAgent, explicitPool string, allowedAgents map[string]struct{}) []selector.Candidate {
	var out []selector.Candidate
	for _, c := range cands {
		if explicitAgent != "" && !strings.EqualFold(c.Agent, explicitAgent) {
			continue
		}
		if explicitPool != "" && c.Pool != explicitPool {
			continue
		}
		if len(allowedAgents) > 0 {
			if _, ok := allowedAgents[strings.ToLower(c.Agent)]; !ok {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func dedupCandidates(cands []selector.Candidate) []selector.Candidate {
	seen := make(map[selector.Candidate]struct{}, len(cands))
	var out []selector.Candidate
	for _, c := range cands {
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

// InferAgentForModel infers the agent name for an explicit model ID from config static
// catalogs, selector candidates, or model family heuristics.
func InferAgentForModel(cfg *config.Config, host, model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	// 1. Check static model catalogs in fleet.yaml.
	if cfg != nil {
		hostAgents := map[string]struct{}{}
		if h, ok := cfg.Hosts[strings.TrimSpace(host)]; ok {
			for a := range h.Agents {
				hostAgents[a] = struct{}{}
			}
		}
		var matches []string
		for agentName, ac := range cfg.Agents {
			if len(hostAgents) > 0 {
				if _, ok := hostAgents[agentName]; !ok {
					continue
				}
			}
			for _, m := range ac.Models {
				if m.ID == model {
					matches = append(matches, agentName)
					break
				}
			}
		}
		if len(matches) == 1 {
			return matches[0]
		}
	}
	// 2. Check model family heuristics.
	switch quota.ModelFamily(model) {
	case quota.ModelFamilyClaude:
		return "claude"
	case quota.ModelFamilyGPT:
		return "codex"
	case quota.ModelFamilyGemini:
		return "agy"
	}
	return ""
}
