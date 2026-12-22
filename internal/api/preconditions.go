package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Launch preconditions at the API boundary (docs/28).

const preconditionsDisabledMessage = "preconditions are disabled: set state_checks.enabled and state_checks.preconditions_enabled"

// authorizePreconditions requires the feature (400), a named register token (401) and a
// grant on every repository (403), in that order.
func (s *Server) authorizePreconditions(w http.ResponseWriter, r *http.Request, repos []string) bool {
	if !s.cfg.PreconditionsEnabled() {
		writeError(w, http.StatusBadRequest, preconditionsDisabledMessage)
		return false
	}
	return s.authorizeStateRepos(w, r, repos)
}

// parseJobPreconditions validates a POST /jobs declaration: literals only.
func parseJobPreconditions(body, raw []byte) (statecheck.Preconditions, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if err := statecheck.RejectDuplicateKeys(body); err != nil {
		return nil, err
	}
	p, err := statecheck.ParsePreconditions(raw)
	if err != nil {
		return nil, err
	}
	if p.HasRefs() {
		return nil, errors.Join(statecheck.ErrInvalid, errors.New("references are only available to chain runs"))
	}
	return p, nil
}

// authorizeResumePreconditions rechecks the grants of the token that resumes: it becomes
// the registrant of the new run's conditions.
func (s *Server) authorizeResumePreconditions(p authPrincipal, def *chain.Definition, publishRepoID string) bool {
	if !def.HasPreconditions() {
		return true
	}
	if !s.cfg.PreconditionsEnabled() || p.tokenID == "" {
		return false
	}
	for _, repo := range def.PreconditionRepos() {
		if s.cfg.StateCheckRepoID(p.name, repo) == "" {
			return false
		}
	}
	return def.Version != 2 || s.cfg.StateCheckRepoID(p.name, def.PublishRepo) == publishRepoID
}

// verifyResumeWorkdirRepo refuses to resume into a workdir known to be the wrong one, or
// unreachable. Other unknowns wait at the launch gate.
func (s *Server) verifyResumeWorkdirRepo(ctx context.Context, w http.ResponseWriter, fa adapter.FileAccess, def *chain.Definition, entry string) bool {
	t := def.Step(entry)
	if t == nil {
		return true
	}
	for _, c := range t.Preconditions {
		if c.Kind != statecheck.KindWorkdir {
			continue
		}
		switch adapter.ObserveOrigin(ctx, fa, c.Repo) {
		case statecheck.ReasonWorkdirRepo:
			writeResumeError(w, http.StatusConflict, statecheck.CodeWorkdirRepoMismatch, "the origin of workspace.workdir is another repository", nil)
			return false
		case statecheck.ReasonWorkdirUnreadable, statecheck.ReasonTimeout:
			writeResumeError(w, http.StatusServiceUnavailable, "host_unavailable", "the origin of workspace.workdir could not be read", nil)
			return false
		}
	}
	return true
}

// preconditionDTO is the summary every reader may see: codes only, no expected or
// observed values.
type preconditionDTO struct {
	State         string                 `json:"state"`
	Code          string                 `json:"code,omitempty"`
	Reason        statecheck.Reason      `json:"reason,omitempty"`
	ObservedAt    *time.Time             `json:"observed_at,omitempty"`
	NextAttemptAt *time.Time             `json:"next_attempt_at,omitempty"`
	Failures      int                    `json:"failures"`
	Checks        []preconditionCheckDTO `json:"checks,omitempty"`
}

type preconditionCheckDTO struct {
	Index  int               `json:"index"`
	Result string            `json:"result"`
	Reason statecheck.Reason `json:"reason"`
}

func unixTime(v int64) *time.Time {
	if v == 0 {
		return nil
	}
	t := time.Unix(v, 0).UTC()
	return &t
}

func (s *Server) preconditionSummary(ctx context.Context, jobID int64) (*preconditionDTO, *store.JobPreconditions, []json.RawMessage, error) {
	p, err := s.store.GetJobPreconditions(ctx, jobID)
	if err != nil || p == nil {
		return nil, nil, nil, err
	}
	out := &preconditionDTO{State: p.State, Code: p.Code, Reason: p.Reason, Failures: p.Failures,
		ObservedAt: unixTime(p.ObservedAt), NextAttemptAt: unixTime(p.NextAttemptAt)}
	evidence, err := s.store.ListPreconditionEvidence(ctx, jobID)
	if err != nil {
		return nil, nil, nil, err
	}
	// A requeued job is pending again: its old results no longer describe it.
	if len(evidence) > 0 && p.State != store.PreconditionPending {
		var last statecheck.PreconditionEvidence
		if err := json.Unmarshal(evidence[len(evidence)-1], &last); err != nil {
			return nil, nil, nil, err
		}
		for _, c := range last.Checks {
			out.Checks = append(out.Checks, preconditionCheckDTO{c.Index, c.Result, c.Reason})
		}
	}
	return out, p, evidence, nil
}

// addPrecondition sets the summary, and the evidence for a named read token allowed on
// every repository of the job.
func (s *Server) addPrecondition(r *http.Request, dto *JobDTO, jobID int64) error {
	summary, p, evidence, err := s.preconditionSummary(r.Context(), jobID)
	if err != nil || summary == nil {
		return err
	}
	dto.Precondition = summary
	principal, _ := authPrincipalFromContext(r.Context())
	if principal.tokenID == "" || !principal.hasScope(config.ScopeRead) {
		return nil
	}
	for _, repo := range p.Checks.Repos() {
		if !s.cfg.StateCheckEvidenceAllowed(principal.name, repo) {
			return nil
		}
	}
	dto.PreconditionEvidence = evidence
	return nil
}
