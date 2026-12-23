package api

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	s.serveMeta(w, r, false)
}

func (s *Server) handleMetaReadOnly(w http.ResponseWriter, r *http.Request) {
	s.serveMeta(w, r, true)
}

func (s *Server) serveMeta(w http.ResponseWriter, r *http.Request, readOnly bool) {
	poolNames := make([]string, 0, len(s.pools))
	for name := range s.pools {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			poolNames = append(poolNames, trimmed)
		}
	}
	sort.Strings(poolNames)

	var snap *quota.Snapshot
	if len(poolNames) > 0 {
		snap = s.loadSnapshotForMeta()
	}

	var (
		evalOpts quota.EvalOptions
		err      error
	)
	if readOnly {
		evalOpts, err = s.cooldownEvaluationReadOnly(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load meta")
			return
		}
	} else {
		evalOpts, err = s.cooldownEvaluation(r.Context(), snap)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	summaries := make([]PoolSummaryDTO, 0, len(poolNames))
	for _, name := range poolNames {
		ev := quota.EvaluatePool(name, snap, evalOpts)
		pool := s.pools[name]
		summary := PoolSummaryDTO{
			Provider:            strings.TrimSpace(pool.Provider),
			ShortWindowDisabled: !pool.EffectiveShortWindow(),
			Pool:                name,
			Status:              string(ev.Status),
			Unmeasured:          ev.Unmeasured,
			BlockedBy:           ev.BlockedBy,
			Reason:              ev.Reason,
		}
		if c := ev.Cooldown; c != nil {
			summary.Cooldown = &CooldownDTO{CooldownSummaryDTO: cooldownSummary(*c, evalOpts.Now),
				Active: true, TriggeredAt: c.TriggeredAt, LastAgent: c.LastAgent, LastPattern: c.LastPattern}
		}

		if ev.Snapshot != nil {
			if !ev.Snapshot.WeeklyAbsent {
				w := ev.Snapshot.WeeklyRemainingPercent
				summary.WeeklyRemainingPercent = &w
			}
			summary.WeeklyResetAt = ev.Snapshot.WeeklyResetAt
			summary.WeeklyResetAtApprox = ev.Snapshot.WeeklyResetAtApprox
			summary.ShortApplicable = ev.Snapshot.ShortApplicable
			summary.ShortRemainingPercent = ev.Snapshot.ShortRemainingPercent
			summary.ShortResetAt = ev.Snapshot.ShortResetAt
			summary.ShortResetAtApprox = ev.Snapshot.ShortResetAtApprox
			summary.ShortWindow = ev.Snapshot.ShortWindow
			if !ev.Snapshot.MeasuredAt.IsZero() {
				mt := ev.Snapshot.MeasuredAt
				summary.MeasuredAt = &mt
			}
			summary.ServiceStale = ev.Snapshot.ServiceStale
		}
		if !summary.ShortWindowDisabled && (summary.ShortApplicable == nil || *summary.ShortApplicable) {
			switch {
			case ev.Snapshot != nil && ev.Snapshot.ShortWeeklyRatioPercent != nil:
				summary.ShortWeeklyRatioPercent = ev.Snapshot.ShortWeeklyRatioPercent
				summary.ShortWeeklyRatioSource = ev.Snapshot.ShortWeeklyRatioSource
				if summary.ShortWeeklyRatioSource == "" {
					summary.ShortWeeklyRatioSource = "snapshot"
				}
			case pool.ShortWeeklyRatioPercent != nil:
				summary.ShortWeeklyRatioPercent = pool.ShortWeeklyRatioPercent
				summary.ShortWeeklyRatioSource = "config"
			}
		}
		summaries = append(summaries, summary)
	}

	hosts := s.hosts
	if hosts == nil {
		hosts = []string{}
	}
	agents := s.agents
	if agents == nil {
		agents = []string{}
	}

	var hostAgents map[string][]string
	if s.cfg != nil {
		hostAgents = s.cfg.HostAgentsMap()
	}

	models := s.buildMetaModels(r.Context())

	var poolRules map[string][]PoolAppliesToDTO
	if len(s.pools) > 0 {
		poolRules = make(map[string][]PoolAppliesToDTO, len(s.pools))
		for _, name := range poolNames {
			cfg := s.pools[name]
			if len(cfg.AppliesTo) == 0 {
				continue
			}
			rules := make([]PoolAppliesToDTO, 0, len(cfg.AppliesTo))
			for _, t := range cfg.AppliesTo {
				rules = append(rules, PoolAppliesToDTO{
					Agent:       strings.TrimSpace(t.Agent),
					ModelFamily: strings.TrimSpace(t.ModelFamily),
				})
			}
			poolRules[name] = rules
		}
		if len(poolRules) == 0 {
			poolRules = nil
		}
	}

	scopes := []string{}
	if p, ok := authPrincipalFromContext(r.Context()); ok && len(p.scopes) > 0 {
		scopes = append([]string(nil), p.scopes...)
	}

	scheduling, err := s.store.SchedulingStatus(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, MetaResponse{
		Scheduling:      scheduling,
		CooldownEnabled: s.cfg != nil && s.cfg.HasCooldown(),
		Hosts:           hosts,
		Agents:          agents,
		HostAgents:      hostAgents,
		Models:          models,
		Pools:           poolNames,
		PoolRules:       poolRules,
		GateMode:        s.gateMode,
		SelectorMode:    s.selectorMode,
		EvaluatorMode:   s.evaluatorMode,
		ReviewGate:      s.reviewGateMeta(),
		PoolSummaries:   summaries,
		Scopes:          scopes,
	})
}

func (s *Server) buildMetaModels(ctx context.Context) map[string]map[string][]ModelDTO {
	out := make(map[string]map[string][]ModelDTO)

	setModels := func(host, agent string, items []store.AgentModelItem) {
		if host == "" || agent == "" || len(items) == 0 {
			return
		}
		if out[host] == nil {
			out[host] = make(map[string][]ModelDTO)
		}
		dtos := make([]ModelDTO, 0, len(items))
		for _, it := range items {
			dtos = append(dtos, ModelDTO{
				ID:          it.ID,
				DisplayName: it.DisplayName,
				Family:      it.Family,
			})
		}
		out[host][agent] = dtos
	}

	if s.store != nil {
		if rows, err := s.store.ListAgentModels(ctx); err == nil {
			for _, row := range rows {
				if row == nil || len(row.Models) == 0 {
					continue
				}
				// claude's catalog is governed strictly by the current config (docs/11 §3);
				// ignore any stale DB snapshot when config is available so deletions take effect immediately.
				if s.usesConfiguredCatalog(row.Agent) {
					continue
				}
				setModels(row.Host, row.Agent, s.resolveModelCatalog(row.Agent, row.Models))
			}
		} else {
			s.logger.Printf("WARNING: failed to load agent_models for /meta: %v", err)
		}
	}

	// Fill in static config catalogs (e.g. claude in fleet.yaml) for any host×agent
	// not yet populated in agent_models.
	if s.cfg != nil {
		allAgents := s.cfg.AllAgents()
		for _, h := range s.hosts {
			hc := s.cfg.Hosts[h]
			var hostAgents []string
			if len(hc.Agents) > 0 {
				for a := range hc.Agents {
					if name := strings.TrimSpace(a); name != "" {
						hostAgents = append(hostAgents, name)
					}
				}
			} else {
				hostAgents = allAgents
			}
			for _, a := range hostAgents {
				if out[h] != nil && len(out[h][a]) > 0 {
					continue
				}
				if cfgItems := s.resolveModelCatalog(a, nil); len(cfgItems) > 0 {
					setModels(h, a, cfgItems)
				}
			}
		}
	}

	return out
}
