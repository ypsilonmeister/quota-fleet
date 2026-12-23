package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type agentChangeRequest struct {
	Agent    string    `json:"agent"`
	Model    *string   `json:"model"`
	Pool     string    `json:"pool"`
	AltPools *[]string `json:"alt_pools"`
	Effort   *string   `json:"effort"`
	Reason   string    `json:"reason"`
}

type heldAgentChangeResponse struct {
	Held          *HeldJobDTO `json:"held"`
	Released      bool        `json:"released"`
	Job           *JobDTO     `json:"job,omitempty"`
	ReleaseReason string      `json:"release_reason"`
	ChangeID      int64       `json:"change_id,omitempty"`
	// SessionDiscarded is set when the change dropped the job's recorded agent session.
	SessionDiscarded bool `json:"session_discarded,omitempty"`
}

type queuedAgentChangeResponse struct {
	Job          *JobDTO          `json:"job"`
	GateDecision *GateDecisionDTO `json:"gate_decision,omitempty"`
	ChangeID     int64            `json:"change_id,omitempty"`
	// SessionDiscarded is set when the change dropped the job's recorded agent session.
	SessionDiscarded bool `json:"session_discarded,omitempty"`
}

func readAgentChange(w http.ResponseWriter, r *http.Request) (agentChangeRequest, bool) {
	var req agentChangeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return req, false
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid JSON body: expected one object")
		return req, false
	}
	req.Agent = strings.TrimSpace(req.Agent)
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Agent == "" {
		writeError(w, http.StatusBadRequest, "agent is required")
		return req, false
	}
	return req, true
}

func (s *Server) handleReassignHeldJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := strings.TrimSpace(r.PathValue("id"))
	req, ok := readAgentChange(w, r)
	if !ok {
		return
	}
	held, err := s.store.GetHeldJob(ctx, id)
	if err != nil {
		s.writeHeldAgentChangeError(w, r, id, 0, err)
		return
	}
	if held.Status != store.HeldStatusHeld {
		s.writeHeldAgentChangeError(w, r, id, 0, fmt.Errorf("%w: held job %s is %s", store.ErrConflict, id, held.Status))
		return
	}
	change, status, err := s.prepareAgentChange(ctx, req, held.AgentTarget(), held.Payload, held.ChainRunID, held.ChainSeq, held.ID, 0)
	if err != nil {
		if status != 0 {
			writeError(w, status, err.Error())
		} else {
			s.writeHeldAgentChangeError(w, r, id, 0, err)
		}
		return
	}
	if s.gateMode == config.GateModeEnforce {
		s.evaluateAgentChange(ctx, &change, true, 0, held.Payload.Project)
	}
	out, err := s.store.ReassignHeldJob(ctx, held, change)
	if err != nil {
		s.writeHeldAgentChangeError(w, r, id, out.ExistingJobID, err)
		return
	}
	resp := heldAgentChangeResponse{
		Held: toHeldJobDTO(out.Held, s.nowFn()), Released: out.Released,
		ReleaseReason: out.ReleaseReason, ChangeID: out.ChangeID, SessionDiscarded: out.SessionDiscarded,
	}
	if out.Released {
		resp.Job = toJobDTO(out.Job)
		s.notifyAgentChangeLauncher()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleReassignQueuedJob(w http.ResponseWriter, r *http.Request) {
	id, ok := parseJobID(w, r)
	if !ok {
		return
	}
	req, ok := readAgentChange(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	job, err := s.store.GetJob(ctx, id)
	if err != nil {
		s.writeTransitionError(w, r, id, err)
		return
	}
	if !job.CanReassignAgent() {
		s.writeTransitionError(w, r, id, fmt.Errorf("%w: job %d is %s or has already executed", store.ErrConflict, id, job.Status))
		return
	}
	params := store.CreateJobParams{Host: job.Host, SessionID: job.SessionID, SessionSource: job.SessionSource,
		SessionEndpoint: job.SessionEndpoint, SessionAccount: job.SessionAccount, ParentID: job.ParentID, Project: job.Project}
	change, status, err := s.prepareAgentChange(ctx, req, job.AgentTarget(), params, job.ChainRunID, job.ChainSeq, "", id)
	if err != nil {
		if status != 0 {
			writeError(w, status, err.Error())
		} else {
			s.writeTransitionError(w, r, id, err)
		}
		return
	}
	if !job.AgentTarget().Equal(change.Target) && s.gateMode != config.GateModeOff {
		s.evaluateAgentChange(ctx, &change, false, id, job.Project)
	}
	out, err := s.store.ReassignQueuedJob(ctx, job, change)
	if err != nil {
		s.writeTransitionError(w, r, id, err)
		return
	}
	if out.ChangeID != 0 {
		s.notifyAgentChangeLauncher()
	}
	writeJSON(w, http.StatusOK, queuedAgentChangeResponse{
		Job: toJobDTO(out.Job), GateDecision: toGateDecisionDTO(out.Gate), ChangeID: out.ChangeID,
		SessionDiscarded: out.SessionDiscarded,
	})
}

func (s *Server) prepareAgentChange(ctx context.Context, req agentChangeRequest, from store.AgentTarget,
	params store.CreateJobParams, runID string, seq int, heldID string, jobID int64,
) (store.AgentChange, int, error) {
	var change store.AgentChange
	var reviewParent *store.Job
	if runID != "" {
		snap, err := s.store.LoadChainSnapshot(ctx, runID)
		if errors.Is(err, store.ErrNotFound) {
			return change, 0, fmt.Errorf("%w: chain run %s is missing", store.ErrConflict, runID)
		}
		if err != nil {
			return change, 0, err
		}
		if snap.Run.Status != store.ChainRunRunning || snap.Run.CurrentSeq != seq || snap.Step == nil ||
			(heldID != "" && snap.Step.HeldID != heldID) ||
			(jobID != 0 && (snap.Step.JobID == nil || *snap.Step.JobID != jobID)) {
			return change, 0, fmt.Errorf("%w: target is not the current step of running chain %s", store.ErrConflict, runID)
		}
		if snap.Step.Step == store.ChainStepReview || snap.Step.Step == store.ChainStepDesignReview {
			if params.ParentID == nil {
				return change, http.StatusBadRequest, errors.New("review lineage unknown: preceding job is missing")
			}
			reviewParent, err = s.store.GetJob(ctx, *params.ParentID)
			if errors.Is(err, store.ErrNotFound) {
				return change, http.StatusBadRequest, errors.New("review lineage unknown: preceding job is missing")
			}
			if err != nil {
				return change, 0, err
			}
			if reviewParent.Status != store.StatusDone {
				return change, http.StatusBadRequest, errors.New("review lineage unknown: preceding job has not completed")
			}
		}
	}
	target := from
	target.Agent = req.Agent
	if req.Model != nil {
		target.Model = strings.TrimSpace(*req.Model)
	}
	// A session recorded by the fleet is dropped with the old agent or model.
	if store.DiscardsSession(params.SessionSource, from, target) {
		params.SessionID, params.SessionSource, params.SessionEndpoint, params.SessionAccount = "", "", "", ""
	}
	if target.Agent != from.Agent {
		if req.Model == nil || target.Model == "" {
			return change, http.StatusBadRequest, errors.New("model is required when changing agent")
		}
		if params.SessionID != "" {
			return change, http.StatusBadRequest, errors.New("cannot change the agent of a job with a session_id")
		}
		target.AltPools = nil
	}
	if req.AltPools != nil {
		target.AltPools = *req.AltPools
	}
	if req.Effort != nil {
		target.Effort = strings.TrimSpace(*req.Effort)
	}
	target.Pool = strings.TrimSpace(req.Pool)
	var explicitAlts []string
	if req.AltPools != nil {
		explicitAlts = target.AltPools
	}
	if err := s.adm.ValidateExplicitPools(target.Pool, explicitAlts); err != nil {
		return change, http.StatusBadRequest, err
	}
	if target.Pool == "" {
		target.Pool = quota.ResolvePoolByAppliesTo(s.pools, target.Agent, target.Model)
	}
	if !from.Equal(target) && req.Reason == "" {
		return change, http.StatusBadRequest, errors.New("reason is required to change the execution target")
	}
	if err := store.ValidateEffort(target.Agent, target.Effort); err != nil {
		if req.Effort == nil {
			err = fmt.Errorf("%w (send effort: \"\" to clear the previous value)", err)
		}
		return change, http.StatusBadRequest, err
	}
	params.Agent, params.Model, params.Effort = target.Agent, target.Model, target.Effort
	if status, err := s.validateAgentChangeHosts(ctx, params, reviewParent); err != nil {
		return change, status, err
	}
	principal, _ := authPrincipalFromContext(ctx)
	return store.AgentChange{Target: target, Actor: principal.name, Reason: req.Reason}, 0, nil
}

func (s *Server) validateAgentChangeHosts(ctx context.Context, params store.CreateJobParams, parent *store.Job) (int, error) {
	var hosts []string
	if params.Host != "" {
		hosts = []string{params.Host}
	} else if s.cfg != nil && s.cfg.Runtime.EffectiveAdapter() != "ssh" {
		for host, hc := range s.cfg.Hosts {
			if len(hc.Agents) > 0 {
				if _, ok := hc.Agents[params.Agent]; !ok {
					continue
				}
			}
			hosts = append(hosts, host)
		}
		slices.Sort(hosts)
	}
	if len(hosts) == 0 {
		return http.StatusBadRequest, fmt.Errorf("no eligible host is configured for agent %q", params.Agent)
	}
	for _, host := range hosts {
		var hc config.HostConfig
		if s.cfg != nil {
			var known bool
			hc, known = s.cfg.Hosts[host]
			if !known {
				return http.StatusBadRequest, fmt.Errorf("host %q is not configured", host)
			}
		}
		if _, ok := hc.Agents[params.Agent]; len(hc.Agents) > 0 && !ok {
			return http.StatusBadRequest, fmt.Errorf("agent %q is unavailable on host %q", params.Agent, host)
		}
		if _, err := adapter.ResolveDriver(s.cfg, hc, params.Agent); err != nil {
			return http.StatusBadRequest, err
		}

		var probed []store.AgentModelItem
		if !s.usesConfiguredCatalog(params.Agent) {
			catalog, err := s.store.GetAgentModels(ctx, host, params.Agent)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return http.StatusServiceUnavailable, fmt.Errorf("cannot read model catalog for %s on %s: %w", params.Agent, host, err)
			}
			// Failed probes retain the last successful catalog used by /meta.
			if catalog != nil {
				probed = catalog.Models
			}
		}
		models := s.resolveModelCatalog(params.Agent, probed)
		if len(models) == 0 {
			return http.StatusBadRequest, fmt.Errorf("no available model catalog for agent %q on host %q", params.Agent, host)
		}
		if !slices.ContainsFunc(models, func(item store.AgentModelItem) bool { return item.ID == params.Model }) {
			ids := make([]string, 0, len(models))
			for _, item := range models {
				ids = append(ids, item.ID)
			}
			return http.StatusBadRequest, fmt.Errorf("model %q is unavailable for agent %q on host %q (valid models: %s)",
				params.Model, params.Agent, host, strings.Join(ids, ", "))
		}

		params.Host = host
		if status, err := s.checkEffortLaunch(ctx, params); err != nil {
			return status, err
		}
		if parent != nil {
			if err := s.adm.ValidateReview(&params, parent); err != nil {
				return http.StatusBadRequest, err
			}
		}
	}
	return 0, nil
}

func (s *Server) evaluateAgentChange(ctx context.Context, change *store.AgentChange, held bool, jobID int64, project string) {
	eval, err := s.adm.EvaluateAgentChange(ctx, change.Target.Pool, change.Target.AltPools, held, jobID, project)
	if err != nil && eval.CanRelease() {
		eval.Decision, eval.SelectedPool, eval.Bypassed = quota.DecisionUnknown, "", false
		eval.Reason, eval.Detail = quota.ReasonSnapshotError, err.Error()
	}
	change.Gate = admission.GateRecord(s.gateMode, eval)
	if !eval.CanRelease() {
		change.HoldReason = quota.FormatHoldReason(eval)
	}
	change.SnapshotSummary = quota.SummarizeEvaluation(eval)
}

func (s *Server) writeHeldAgentChangeError(w http.ResponseWriter, r *http.Request, id string, existingJobID int64, err error) {
	switch {
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrParentTerminal), errors.Is(err, store.ErrParentNotFound):
		resp := HeldConflictResponse{Error: err.Error(), ExistingJobID: existingJobID}
		if held, err := s.store.GetHeldJob(r.Context(), id); err == nil {
			resp.Held, resp.CurrentStatus = toHeldJobDTO(held, s.nowFn()), string(held.Status)
			resp.ReleasedJobID = held.ReleasedJobID
		}
		writeJSON(w, http.StatusConflict, resp)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) notifyAgentChangeLauncher() {
	if notifier, ok := s.gateReleaser.(interface{ NotifyLauncher() }); ok {
		notifier.NotifyLauncher()
	}
}
