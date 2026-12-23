package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const maxPlanBodyBytes = 64 << 10 // 64 KiB

type planDryRunRequest struct {
	Candidates   []store.PlanCandidateInput `json:"candidates"`
	HistoryLimit *int                       `json:"history_limit"`
}

func (s *Server) handlePlanDryRun(w http.ResponseWriter, r *http.Request) {
	historyLimit := store.DefaultPlanHistoryLimit
	var candidates []store.PlanCandidateInput

	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if raw := r.URL.Query().Get("history_limit"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < store.MinPlanHistoryLimit || v > store.MaxPlanHistoryLimit {
				writeJSON(w, http.StatusBadRequest, map[string]string{"code": "plan_invalid_input"})
				return
			}
			historyLimit = v
		}
	} else {
		// POST /plan/dry-run (read-only POST under ScopeRead)
		var req planDryRunRequest
		body := io.LimitReader(r.Body, maxPlanBodyBytes+1)
		data, err := io.ReadAll(body)
		if err != nil || len(data) > maxPlanBodyBytes {
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": "plan_invalid_input"})
			return
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(data)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"code": "plan_invalid_input"})
				return
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				writeJSON(w, http.StatusBadRequest, map[string]string{"code": "plan_invalid_input"})
				return
			}
		}
		if req.HistoryLimit != nil {
			if *req.HistoryLimit < store.MinPlanHistoryLimit || *req.HistoryLimit > store.MaxPlanHistoryLimit {
				writeJSON(w, http.StatusBadRequest, map[string]string{"code": "plan_invalid_input"})
				return
			}
			historyLimit = *req.HistoryLimit
		}
		if len(req.Candidates) > store.MaxPlanCandidates {
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": "plan_invalid_input"})
			return
		}
		for _, c := range req.Candidates {
			if !validatePlanCandidate(c) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"code": "plan_invalid_input"})
				return
			}
		}
		candidates = req.Candidates
	}

	out, err := s.executePlanDryRun(r, historyLimit, candidates)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "plan_failed"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func validatePlanCandidate(c store.PlanCandidateInput) bool {
	if !selector.ValidRole(strings.TrimSpace(c.Role)) {
		return false
	}
	if !selector.ValidWeight(strings.TrimSpace(c.Weight)) {
		return false
	}
	if len(c.AltPools) > store.MaxPlanAltPools {
		return false
	}
	if c.Project != "" && !config.ValidProjectName(c.Project) {
		return false
	}
	if c.ParentID != nil && *c.ParentID <= 0 {
		return false
	}
	return true
}

func (s *Server) executePlanDryRun(r *http.Request, historyLimit int, candidates []store.PlanCandidateInput) (*store.PlanResult, error) {
	now := s.nowFn().UTC()
	cfg := s.cfg
	policy := s.adm.Policy()
	auto := "disabled"
	if s.explainAutoRelease != nil {
		auto = s.explainAutoRelease()
	}
	snap, snapErr := s.loadUsageSnapshot()
	if snapErr != nil {
		snap = nil
	}

	paceMode := "off"
	if policy.Pace.ShadowEnabled() {
		paceMode = "shadow"
	}
	staleAfter := policy.StaleAfter
	if staleAfter <= 0 {
		staleAfter = config.DefaultQuotaStaleAfter
	}

	evalOpts := quota.EvalOptions{
		Now:        now,
		StaleAfter: staleAfter,
		Pools:      policy.Pools,
		Format:     policy.UsageFormat,
	}

	var result *store.PlanResult
	err := s.store.WithPlanRead(r.Context(), store.PlanReadOptions{
		ObservedAt:  now,
		Quota:       evalOpts,
		Snapshot:    snap,
		SnapshotErr: snapErr,
		GateMode:    policy.GateMode,
		AutoRelease: auto,
		MaxClaimed:  s.maxClaimed,
		Pace:        policy.Pace,
	}, func(pr *store.PlanReader) error {
		if s.planAfterFirstReadHook != nil {
			s.planAfterFirstReadHook()
		}
		cdOpts := evalOpts
		cdOpts.Now = pr.ObservedAt()
		if err := pr.Cooldowns(&cdOpts); err != nil {
			return err
		}
		cooldowns := cdOpts.Cooldowns

		activeLoads, err := pr.ActivePoolLoads(0)
		if err != nil {
			return err
		}

		facts, uncertainties, err := pr.BuildFacts(cooldowns, activeLoads)
		if err != nil {
			return err
		}

		ref, err := pr.BuildReference(historyLimit)
		if err != nil {
			return err
		}

		var paceLoad map[string]int
		if policy.Pace.ShadowEnabled() && snap != nil && snapErr == nil {
			paceLoad = activeLoads
		}

		var candCooldowns map[string]quota.CooldownState
		if s.store.CooldownsEnabled() {
			candCooldowns = cooldowns
		}

		checkModelLaunch := func(job *store.Job) error {
			return adapter.CheckModelLaunch(cfg, job)
		}

		candResults := make([]store.PlanCandidateResult, 0, len(candidates))
		for i, c := range candidates {
			var parent *store.Job
			if c.ParentID != nil {
				p, err := pr.Parent(*c.ParentID)
				if err != nil {
					return err
				}
				parent = p
			}

			alts := c.AltPools
			if alts == nil {
				alts = []string{}
			}
			c.AltPools = alts

			project := c.Project
			if project == "" && parent != nil {
				project = parent.Project
			}
			budgets, err := pr.ReachedBudgets(project)
			if err != nil {
				return err
			}

			in := admission.DecideInput{
				Budgets: budgets,
				Policy:  policy,
				Now:     pr.ObservedAt(),
				Request: admission.Request{
					Params: store.CreateJobParams{
						Agent:     strings.TrimSpace(c.Agent),
						Model:     strings.TrimSpace(c.Model),
						Pool:      strings.TrimSpace(c.Pool),
						AltPools:  alts,
						Effort:    strings.TrimSpace(c.Effort),
						Host:      strings.TrimSpace(c.Host),
						ParentID:  c.ParentID,
						SessionID: strings.TrimSpace(c.SessionID),
						Project:   c.Project,
					},
					Role:   strings.TrimSpace(c.Role),
					Weight: strings.TrimSpace(c.Weight),
				},
				Parent:           parent,
				Snapshot:         snap,
				SnapshotErr:      snapErr,
				Cooldowns:        candCooldowns,
				PreserveCooldown: false,
				SelectorPaceLoad: paceLoad,
				GatePaceLoad:     paceLoad,
				CheckModelLaunch: checkModelLaunch,
			}

			pureOut := admission.DecidePure(in)
			cr := store.PlanCandidateResult{
				Index:                        i,
				Input:                        c,
				Outcome:                      string(pureOut.Decision.Kind),
				GuaranteesImmediateExecution: false,
				Uncertainties:                []string{},
			}
			if pureOut.Decision.Reject != nil {
				cr.RejectReason = pureOut.Decision.Reject.Error()
			}
			cr.Resolved = store.PlanCandidateResolved{
				Agent:  pureOut.Decision.Params.Agent,
				Model:  pureOut.Decision.Params.Model,
				Pool:   pureOut.Decision.Params.Pool,
				Effort: pureOut.Decision.Params.Effort,
			}
			if pureOut.SelectResult != nil {
				shadowPool := ""
				if pureOut.SelectResult.Shadow != nil {
					shadowPool = pureOut.SelectResult.Shadow.Pool
				}
				cr.Selector = &store.PlanCandidateSelector{
					Mode:          pureOut.Decision.Params.SelectionMode,
					SelectedAgent: pureOut.Decision.Params.SelectedAgent,
					SelectedModel: pureOut.Decision.Params.SelectedModel,
					SelectedPool:  pureOut.Decision.Params.SelectedPool,
					Fallback:      pureOut.SelectResult.Fallback,
					Abstain:       pureOut.SelectResult.Abstain,
					ShadowPool:    shadowPool,
					PaceDiff:      pureOut.SelectResult.PaceDiff,
					Reason:        pureOut.Decision.Params.SelectionReason,
				}
			}
			if pureOut.GateEval != nil {
				ev := pureOut.GateEval
				cr.Gate = &store.PlanCandidateGate{
					Mode:         policy.GateMode,
					Decision:     string(ev.Decision),
					SelectedPool: ev.SelectedPool,
					BlockedBy:    ev.BlockedBy,
					Bypassed:     ev.Bypassed,
					MeasuredAt:   ev.MeasuredAt,
					Pools:        store.ProjectCandidatePoolEvaluations(ev.Pools),
				}
			}
			if len(pureOut.RecoveredCooldownPools) > 0 {
				cr.Uncertainties = append(cr.Uncertainties, "cooldown_recovery_pending")
			}
			if strings.TrimSpace(c.Effort) != "" {
				cr.Uncertainties = append(cr.Uncertainties, "effort_host_probe_skipped")
			}
			candResults = append(candResults, cr)
		}

		limitsMode, priorityMode := pr.SchedulingModes()
		result = &store.PlanResult{
			SchemaVersion: 1,
			ObservedAt:    pr.ObservedAt(),
			Mode: store.PlanMode{
				GateMode:          policy.GateMode,
				SelectorMode:      policy.SelectorMode,
				PaceMode:          paceMode,
				HostGateMode:      pr.HostGateMode(),
				ProjectLimitsMode: limitsMode,
				PriorityMode:      priorityMode,
				PrepareRetry:      pr.PrepareRetryEnabled(),
				UsageFormat:       policy.UsageFormat,
				StaleAfterSeconds: int64(staleAfter / time.Second),
				AutoRelease:       auto,
				MaxClaimed:        s.maxClaimed,
				ProjectBudgetMode: s.store.ProjectBudgetMode(),
			},
			Assumptions: []string{
				"read_only_single_snapshot",
				"facts_preserve_stored_cooldowns",
				"candidates_apply_in_memory_cooldown_recovery_without_writes",
				"no_future_scheduling_or_reservation",
				"candidate_evaluation_does_not_guarantee_immediate_execution",
			},
			Facts:         facts,
			Reference:     ref,
			Candidates:    candResults,
			Uncertainties: uncertainties,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
