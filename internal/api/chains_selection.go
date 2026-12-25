package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/chainselect"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func (s *Server) modelSelection() config.ModelSelectionConfig {
	if s.cfg == nil {
		return config.ModelSelectionConfig{}
	}
	return s.cfg.Chains.ModelSelection
}

// selectChainModels reads the usage snapshot, statistics, cooldowns and pending work
// once and decides the models a v2 definition leaves open (docs/28).
func (s *Server) selectChainModels(ctx context.Context, def *chain.Definition) (*chain.ModelSelection, error) {
	snap := s.loadSnapshotForMeta()
	eval, err := s.cooldownEvaluationReadOnly(ctx)
	if err != nil {
		return nil, err
	}
	eval = eval.ForGate(false)
	stats, err := s.store.ListUsageStats(ctx)
	if err != nil {
		return nil, err
	}
	steps, err := s.store.LoadPendingSteps(ctx, chainselect.MeasuredSince(snap))
	if err != nil {
		return nil, err
	}
	runs, err := s.store.ListRunningChains(ctx)
	if err != nil {
		return nil, err
	}
	pending, err := chainselect.Pending(steps, runs, snap, s.pools)
	if err != nil {
		return nil, err
	}
	return chainselect.Select(chainselect.Input{
		Def: def, Config: s.modelSelection(), Pools: s.pools, Pace: s.pace, Now: eval.Now,
		Snapshot: snap, Eval: eval, Stats: stats, Pending: pending,
		Usable: s.candidateUsable(ctx, def.Workspace.Host),
	})
}

// candidateUsable reports why host cannot run agent with model.
func (s *Server) candidateUsable(ctx context.Context, host string) func(agent, model string) error {
	return func(agent, model string) error {
		if s.cfg == nil {
			return nil
		}
		if hc, ok := s.cfg.Hosts[host]; ok && len(hc.Agents) > 0 {
			if _, ok := hc.Agents[agent]; !ok {
				return fmt.Errorf("agent %s is not configured on host %s", agent, host)
			}
		}
		job := &store.Job{Host: host, Agent: agent, Model: model, Status: store.StatusQueued}
		if err := adapter.CheckModelLaunch(s.cfg, job); err != nil {
			return err
		}
		if strings.TrimSpace(host) == "" {
			return nil
		}
		// A configured catalog is not a check of the machine, so only probed ones exclude.
		cat, err := s.store.GetAgentModels(ctx, host, agent)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if cat.Status == store.AgentModelStatus("ok") && cat.Source != "config" && len(cat.Models) > 0 &&
			!slices.ContainsFunc(cat.Models, func(m store.AgentModelItem) bool { return m.ID == model }) {
			return fmt.Errorf("model is not in the %s model list of host %s", agent, host)
		}
		return nil
	}
}
