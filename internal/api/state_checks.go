package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// GitHub state acceptance checks at the API boundary (docs/25).

// authorizeStateRepos requires a named register token granted on every repository. It
// writes 401 or 403 and returns false otherwise.
func (s *Server) authorizeStateRepos(w http.ResponseWriter, r *http.Request, repos []string) bool {
	p, _ := authPrincipalFromContext(r.Context())
	if p.tokenID == "" {
		writeError(w, http.StatusUnauthorized, "state_checks require a named bearer token")
		return false
	}
	for _, repo := range repos {
		if s.cfg.StateCheckRepoID(p.name, repo) == "" {
			writeError(w, http.StatusForbidden, "state_checks are not authorized for this repository")
			return false
		}
	}
	return true
}

// parseJobStateChecks validates a POST /jobs declaration: literals only.
func parseJobStateChecks(body, raw []byte) (statecheck.List, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if err := statecheck.RejectDuplicateKeys(body); err != nil {
		return nil, err
	}
	checks, err := statecheck.Parse(raw)
	if err != nil {
		return nil, err
	}
	if checks.HasRefs() {
		return nil, errors.Join(statecheck.ErrInvalid, errors.New("references are only available to chain runs with state_target"))
	}
	return checks, nil
}

// existingStateRepos returns the repositories of the job or hold already registered
// under requestID, with either lookup key of the create path.
func (s *Server) existingStateRepos(ctx context.Context, requestIDs ...string) ([]string, error) {
	var all statecheck.List
	addPreconditions := func(p statecheck.Preconditions) {
		for _, repo := range p.Repos() {
			all = append(all, statecheck.Check{Repo: repo})
		}
	}
	for _, id := range requestIDs {
		job, err := s.store.GetJobByExactRequestID(ctx, id)
		if err == nil {
			cur, err := s.store.GetJobStateChecks(ctx, job.ID)
			if err != nil {
				return nil, err
			}
			if cur != nil {
				all = append(all, cur.Checks...)
			}
			pre, err := s.store.GetJobPreconditions(ctx, job.ID)
			if err != nil {
				return nil, err
			}
			if pre != nil {
				addPreconditions(pre.Checks)
			}
		} else if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
			return nil, err
		}
		held, err := s.store.GetHeldJobByRequestID(ctx, id)
		if err == nil {
			all = append(all, held.Payload.StateChecks...)
			addPreconditions(held.Payload.Preconditions)
		} else if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
			return nil, err
		}
	}
	return all.Repos(), nil
}

// matchExistingJob applies the resend rule before an existing job is returned.
func (s *Server) matchExistingJob(w http.ResponseWriter, ctx context.Context, jobID int64, params store.CreateJobParams) bool {
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if err := store.MatchProject(job.Project, params); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return false
	}
	cur, err := s.store.GetJobStateChecks(ctx, jobID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if cur == nil {
		cur = &store.JobStateChecks{}
	}
	if err := store.MatchStateChecks(cur.Checks, cur.Registrant, params); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return false
	}
	pre, err := s.store.GetJobPreconditions(ctx, jobID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if pre == nil {
		pre = &store.JobPreconditions{}
	}
	if err := store.MatchPreconditions(pre.Checks, pre.Registrant, params); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return false
	}
	guard, err := s.store.GetJobChangeGuard(ctx, jobID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	if guard == nil {
		guard = &store.JobChangeGuard{}
	}
	if err := store.MatchChangeGuard(guard.Guard, params); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return false
	}
	if err := s.store.MatchJobSupersedeKey(ctx, job, params); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrConflict) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return false
	}
	return true
}

// stateEvidence returns the evidence only to a named read token explicitly allowed on
// every repository of the job.
func (s *Server) stateEvidence(r *http.Request, jobID int64) ([]json.RawMessage, error) {
	p, _ := authPrincipalFromContext(r.Context())
	if p.tokenID == "" || !p.hasScope(config.ScopeRead) {
		return nil, nil
	}
	cur, err := s.store.GetJobStateChecks(r.Context(), jobID)
	if err != nil || cur == nil {
		return nil, err
	}
	for _, repo := range cur.Checks.Repos() {
		if !s.cfg.StateCheckEvidenceAllowed(p.name, repo) {
			return nil, nil
		}
	}
	return s.store.ListStateEvidence(r.Context(), jobID)
}
