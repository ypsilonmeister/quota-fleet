package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/criteria"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	var req CreateJobRequest
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes)); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	scan, ok := s.scanRegistration(w, r, body, &req)
	if !ok {
		return
	}
	w = scan
	adm := scan.admission(s.adm)
	if err := decodeJSON(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if store.IsReservedRequestID(req.RequestID) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: request_id prefix %q is reserved for chain runs (docs/22)", store.ErrInvalidInput, store.ReservedRequestIDPrefix))
		return
	}
	if store.IsRoughRequestID(req.RequestID) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: request_id prefix %q is reserved for rough tasks", store.ErrInvalidInput, store.RoughRequestIDPrefix))
		return
	}

	createdBy := callerName(r.Context())
	admReq := admission.Request{
		Params: store.CreateJobParams{
			RequestID:          req.RequestID,
			Title:              req.Title,
			Draft:              req.Draft,
			Agent:              req.Agent,
			Host:               req.Host,
			Workdir:            req.Workdir,
			WorktreeSpec:       req.WorktreeSpec,
			TargetRef:          req.TargetRef,
			Instructions:       req.Instructions,
			AcceptanceCriteria: req.AcceptanceCriteria,
			ParentID:           req.ParentID,
			Model:              req.Model,
			Pool:               req.Pool,
			AltPools:           req.AltPools,
			SessionID:          req.SessionID,
			CreatedBy:          createdBy,
			Effort:             strings.TrimSpace(req.Effort),
			OnRateLimit:        strings.TrimSpace(req.OnRateLimit),
			Project:            req.Project,
			Priority:           req.Priority,
		},
		Role:   req.Role,
		Weight: req.Weight,
	}
	key, err := store.NormalizeSupersedeKey(req.SupersedeKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if key != "" {
		admReq.Params.SupersedeKey = key
		// docs/12: without operate, a token cancels only what it registered.
		p, _ := authPrincipalFromContext(r.Context())
		admReq.Params.SupersedeOwnOnly = !p.hasScope(config.ScopeOperate)
		if err := store.ValidateSupersede(admReq.Params); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if err := adm.ValidateRequest(admReq); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := store.ValidateOnRateLimit(admReq.Params.OnRateLimit); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := store.ValidateScheduling(&admReq.Params); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Before any request_id lookup: urgent needs operate in addition to register.
	if admReq.Params.Priority == store.PriorityUrgent && !s.authorizeUrgent(w, r) {
		return
	}
	// docs/29: an omitted project is inherited from the parent before anything reads it.
	// A missing parent is left to the existing error path. ValidateScheduling has already
	// trimmed and checked an explicit name.
	explicitProject := admReq.Params.Project != ""
	if !explicitProject && req.ParentID != nil {
		parent, err := s.store.GetJob(r.Context(), *req.ParentID)
		if err == nil {
			admReq.Params.Project, admReq.Params.ProjectInherited = parent.Project, true
		} else if !errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	// docs/25: authorization of the declared and of the already registered repositories
	// comes before any request_id lookup returns a row.
	stateChecks, err := parseJobStateChecks(body, req.StateChecks)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(stateChecks) > 0 {
		if !s.authorizeStateRepos(w, r, stateChecks.Repos()) {
			return
		}
		admReq.Params.StateChecks, admReq.Params.StateCheckBy = stateChecks, createdBy
	}
	preconditions, err := parseJobPreconditions(body, req.Preconditions)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(preconditions) > 0 {
		if !s.authorizePreconditions(w, r, preconditions.Repos()) {
			return
		}
		admReq.Params.Preconditions, admReq.Params.PreconditionBy = preconditions, createdBy
	}
	if admReq.Params.ChangeGuard, err = parseJobChangeGuard(body, req.ChangeGuard); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.RequestID) != "" {
		repos, err := s.existingStateRepos(r.Context(), req.RequestID, strings.TrimSpace(req.RequestID))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if len(repos) > 0 {
			if !s.authorizeStateRepos(w, r, repos) {
				return
			}
		}
	}
	// A secret is rejected here, before anything is written. As for the workdir below, a
	// resend that is answered from an existing row keeps its result (docs/28).
	var deferred func(http.ResponseWriter)
	if scan.blocked {
		match, err := s.existingRequestMatch(r.Context(), req.RequestID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		switch match {
		case requestMatchAnswered:
		case requestMatchUntrimmedJob:
			deferred = func(http.ResponseWriter) { scan.reject() }
		default:
			scan.reject()
			return
		}
	}
	scan.pass()
	// Issue #34: checked before the Selector and the Gate, so an invalid workdir never
	// creates a hold, a gate decision or a job. The rule applies to new registrations only:
	// a resend that main answers from an existing row keeps the idempotent result of docs/02
	// (review r1/r2), even when that row was registered before the rule existed.
	hostOS, werr := s.validateRegistrationWorkdir(req.Host, req.Workdir, false)
	if werr == nil {
		werr = validateChangeGuardHost(hostOS, admReq.Params.ChangeGuard != nil)
	}
	// Like the workdir rule, an undeclared project rejects new registrations only, so a
	// resend after the project was removed from fleet.yaml keeps its result.
	if werr == nil {
		if perr := s.validateRegistrationProject(admReq.Params.Project, explicitProject); perr != nil {
			werr = fmt.Errorf("%w: %v", store.ErrInvalidInput, perr)
		}
	}
	// Issue #232: validate acceptance_criteria before Selector and Gate, sharing the
	// evaluator's grammar and withholding raw text whenever secret scanning did not
	// complete cleanly with zero findings.
	if werr == nil {
		if cerr := criteria.Validate(admReq.Params.AcceptanceCriteria); cerr != nil {
			werr = fmt.Errorf("%w: %s", store.ErrInvalidInput, formatCriteriaError(cerr, scan.withhold))
		}
	}
	// A deferred secret rejection stays: it is not to be replaced by this error.
	if werr != nil && deferred == nil {
		match, err := s.existingRequestMatch(r.Context(), req.RequestID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		switch match {
		case requestMatchAnswered:
			// The existing row is returned below; nothing new can be written.
		case requestMatchUntrimmedJob:
			// enforce only: decided after the Gate (handleCreateJobEnforce).
			deferred = func(w http.ResponseWriter) { writeError(w, http.StatusBadRequest, werr.Error()) }
		default:
			writeError(w, http.StatusBadRequest, werr.Error())
			return
		}
	}
	if err := adm.ValidateExplicitPools(req.Pool, req.AltPools); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	params := admReq.Params
	params.Pool = adm.ResolvePool(req.Agent, req.Model, req.Pool)

	// One usage snapshot per request, shared by the Selector and the Gate.
	usage := adm.NewUsage()
	if err := adm.Select(r.Context(), &params, admReq, usage); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrInvalidInput) {
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}

	// docs/21: effort is checked against the agent the job will actually run on (after the
	// Selector filled it), before the Gate may hold the payload. Never silently dropped.
	if err := store.ValidateEffort(params.Agent, params.Effort); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if status, err := s.checkEffortLaunch(r.Context(), params); err != nil {
		writeError(w, status, err.Error())
		return
	}

	if s.gateMode == config.GateModeEnforce {
		s.handleCreateJobEnforce(w, r, adm, req, params, usage, deferred)
		return
	}

	job, created, err := s.store.CreateJob(r.Context(), params)
	if err != nil {
		s.writeCreateJobError(w, err)
		return
	}

	if created && s.gateMode == config.GateModeDryRun {
		s.recordDryRunGateDecision(r.Context(), adm, job, params, req.AltPools, usage)
	}

	s.writeCreatedJob(w, r.Context(), job, created)
}

// requestMatch is how a request_id relates to rows that already exist, judged with the
// same key the create path of the current gate mode uses to find them.
type requestMatch int

const (
	// requestMatchNone: the request would register something new.
	requestMatchNone requestMatch = iota
	// requestMatchAnswered: the create path returns an existing job or held entry (or the
	// existing 409) for this request_id before anything can be written.
	requestMatchAnswered
	// requestMatchUntrimmedJob (enforce only): no job or hold under the trimmed id, but a
	// job stored under the id as sent. The enforce pass path returns that job through
	// store.CreateJob, while a hold would be a new entry under the trimmed id.
	requestMatchUntrimmedJob
)

// existingRequestMatch reports whether request_id already names an entry the create path
// would return, using that path's own lookup key (review r2):
//   - off / dry_run: store.CreateJob looks the request_id up as sent (untrimmed);
//   - enforce: the job and held_jobs lookups before the Gate use the trimmed request_id.
//
// A blank request_id never matches. A lookup error other than not-found is returned, so
// the caller does not treat it as a match.
func (s *Server) existingRequestMatch(ctx context.Context, requestID string) (requestMatch, error) {
	trimmed := strings.TrimSpace(requestID)
	if trimmed == "" {
		return requestMatchNone, nil
	}
	if s.gateMode != config.GateModeEnforce {
		return matchIf(requestMatchAnswered, lookupErr(s.store.GetJobByExactRequestID(ctx, requestID)))
	}
	if m, err := matchIf(requestMatchAnswered, lookupErr(s.store.GetJobByRequestID(ctx, trimmed))); err != nil || m != requestMatchNone {
		return m, err
	}
	// Any held row under the trimmed id is answered (202, 200 or 409) without a new write.
	if m, err := matchIf(requestMatchAnswered, lookupErr(s.store.GetHeldJobByRequestID(ctx, trimmed))); err != nil || m != requestMatchNone {
		return m, err
	}
	if requestID != trimmed {
		return matchIf(requestMatchUntrimmedJob, lookupErr(s.store.GetJobByExactRequestID(ctx, requestID)))
	}
	return requestMatchNone, nil
}

// lookupErr drops the row of a store lookup and keeps its error.
func lookupErr[T any](_ T, err error) error { return err }

// matchIf maps a lookup error to m (found), requestMatchNone (not found) or the error.
func matchIf(m requestMatch, err error) (requestMatch, error) {
	switch {
	case err == nil:
		return m, nil
	case errors.Is(err, store.ErrNotFound):
		return requestMatchNone, nil
	default:
		return requestMatchNone, err
	}
}

// deferred is a registration error held back for requestMatchUntrimmedJob: a hold is then
// refused with it, and the pass path returns the existing job store.CreateJob would
// return, writing nothing.
func (s *Server) handleCreateJobEnforce(w http.ResponseWriter, r *http.Request, adm *admission.Admission, req CreateJobRequest, params store.CreateJobParams, usage *admission.Usage, deferred func(http.ResponseWriter)) {
	ctx := r.Context()

	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: request_id must not be empty", store.ErrInvalidInput))
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: title must not be empty", store.ErrInvalidInput))
		return
	}

	// Idempotency #1: if a job already exists for request_id, return it immediately without holding.
	if existingJob, err := s.store.GetJobByRequestID(ctx, reqID); err == nil {
		if !s.matchExistingJob(w, ctx, existingJob, params) {
			return
		}
		s.writeCreatedJob(w, ctx, existingJob, false)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Idempotency #2: if a held_jobs entry already exists for request_id, return it without duplicate holds.
	if existingHeld, err := s.store.GetHeldJobByRequestID(ctx, reqID); err == nil {
		if err := store.MatchHeldDeclarations(existingHeld.Payload, params); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		switch existingHeld.Status {
		case store.HeldStatusHeld:
			s.writeHeldJob(w, ctx, existingHeld, false)
			return
		case store.HeldStatusReleased:
			if existingHeld.ReleasedJobID != nil {
				if job, jerr := s.store.GetJob(ctx, *existingHeld.ReleasedJobID); jerr == nil {
					s.writeCreatedJob(w, ctx, job, false)
					return
				}
			}
			writeJSON(w, http.StatusConflict, HeldConflictResponse{
				Error:         fmt.Sprintf("%v: held job %s for this request_id was already released", store.ErrConflict, existingHeld.ID),
				CurrentStatus: string(existingHeld.Status),
				Held:          toHeldJobDTO(existingHeld, s.nowFn()),
			})
			return
		default:
			writeJSON(w, http.StatusConflict, HeldConflictResponse{
				Error:         fmt.Sprintf("%v: held job %s for this request_id is %s", store.ErrConflict, existingHeld.ID, existingHeld.Status),
				CurrentStatus: string(existingHeld.Status),
				Held:          toHeldJobDTO(existingHeld, s.nowFn()),
			})
			return
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Gate input is the pool the job will actually run on (after the Selector).
	dec := adm.Gate(params, req.AltPools, usage)
	if dec.Kind == admission.KindReject {
		writeError(w, http.StatusBadRequest, dec.Reject.Error())
		return
	}
	if dec.SnapshotErr != nil {
		logID := reqID
		if scan, ok := w.(*registrationScan); ok && scan.withhold {
			logID = "[withheld]"
		}
		s.logger.Printf("WARNING: quota gate enforce evaluation for request_id=%s failed to load snapshot: %v", logID, dec.SnapshotErr)
	}

	if dec.Kind == admission.KindHold && deferred != nil {
		// Issue #34: the hold would be a new entry under the trimmed request_id.
		deferred(w)
		return
	}

	if dec.Kind == admission.KindHold {
		held, heldCreated, err := s.store.HoldJob(ctx, store.HoldJobParams{
			RequestID:       reqID,
			Pool:            dec.HoldPool,
			AltPools:        dec.HoldAltPools,
			Payload:         params,
			Reason:          dec.HoldReason,
			SnapshotSummary: dec.HoldSummary,
		})
		if err != nil {
			switch {
			case errors.Is(err, store.ErrJobAlreadyExists):
				if existingJob, jerr := s.store.GetJobByRequestID(ctx, reqID); jerr == nil {
					if !s.matchExistingJob(w, ctx, existingJob, params) {
						return
					}
					s.writeCreatedJob(w, ctx, existingJob, false)
					return
				}
				writeError(w, http.StatusConflict, err.Error())
			case errors.Is(err, store.ErrParentNotFound), errors.Is(err, store.ErrParentTerminal):
				// Only a keyed hold checks its parent at registration (docs/20).
				writeError(w, http.StatusBadRequest, err.Error())
			case errors.Is(err, store.ErrConflict):
				resp := HeldConflictResponse{Error: err.Error()}
				if held != nil {
					resp.CurrentStatus = string(held.Status)
					resp.Held = toHeldJobDTO(held, s.nowFn())
				}
				writeJSON(w, http.StatusConflict, resp)
			case errors.Is(err, store.ErrInvalidInput):
				writeError(w, http.StatusBadRequest, err.Error())
			default:
				writeError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}

		if heldCreated && dec.Gate != nil {
			rec := *dec.Gate
			rec.HeldID = held.ID
			if _, derr := s.store.RecordGateDecision(ctx, rec); derr != nil {
				s.logger.Printf("WARNING: failed to record enforce hold gate decision for held %s: %v", held.ID, derr)
			}
		}

		s.writeHeldJob(w, ctx, held, heldCreated)
		return
	}

	// Not held (healthy pool selected, unmeasured bypass, or provisional unknown only).
	// When a healthy/bypassed pool is selected, Gate already assigned it to the job.
	if deferred != nil {
		// Issue #34: only the existing job under the untrimmed request_id may be returned.
		job, err := s.store.GetJobByExactRequestID(ctx, req.RequestID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				deferred(w)
			} else {
				writeError(w, http.StatusInternalServerError, err.Error())
			}
			return
		}
		if !s.matchExistingJob(w, ctx, job, params) {
			return
		}
		s.writeCreatedJob(w, ctx, job, false)
		return
	}

	job, created, err := s.store.CreateJob(ctx, dec.Params)
	if err != nil {
		s.writeCreateJobError(w, err)
		return
	}

	if created && dec.Gate != nil {
		rec := *dec.Gate
		rec.JobID = job.ID
		if _, derr := s.store.RecordGateDecision(ctx, rec); derr != nil {
			s.logger.Printf("WARNING: failed to record enforce pass gate decision for job #%d: %v", job.ID, derr)
		}
	}

	s.writeCreatedJob(w, ctx, job, created)
}

func (s *Server) writeCreatedJob(w http.ResponseWriter, ctx context.Context, job *store.Job, created bool) {
	blocker, err := s.store.WorkspaceConflict(ctx, job)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	dto := toJobDTO(job)
	dto.WorkspaceConflict = blocker
	if dto.SupersedeInfo, err = s.store.JobSupersedeInfo(ctx, job.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.addChangeGuard(ctx, dto, job.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	var warnings []string
	if created {
		warnings = reviewerSessionWarnings(ctx, s.store, job)
	}
	if warning := s.store.ProjectWarning(job.Project); warning != "" {
		warnings = append(warnings, warning)
	}
	writeJSON(w, status, CreateJobResponse{
		Job:      dto,
		Created:  created,
		Warnings: warnings,
	})
}

// reviewerSessionWarningText is the warning for a session_id given to a reviewer step: the
// request is accepted, and the launcher starts a fresh session regardless (Issue #177).
const reviewerSessionWarningText = "session_id ignored for reviewer step"

// reviewerSessionWarnings reports that job, a review or design_review step of a chain run,
// carries a session_id that its launch will not resume. The enforcement is at launch time;
// this only tells the caller, and the server log records it.
func reviewerSessionWarnings(ctx context.Context, st *store.Store, job *store.Job) []string {
	if job == nil || strings.TrimSpace(job.SessionID) == "" {
		return nil
	}
	if fresh, err := st.FreshOnlyStep(ctx, job); err != nil || !fresh {
		return nil
	}
	log.Printf("api: job #%d: %s", job.ID, reviewerSessionWarningText)
	return []string{reviewerSessionWarningText}
}

func (s *Server) writeHeldJob(w http.ResponseWriter, ctx context.Context, held *store.HeldJob, created bool) {
	blocker, err := s.store.HeldWorkspaceConflict(ctx, held)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	dto := toHeldJobDTO(held, s.nowFn())
	dto.WorkspaceConflict = blocker
	var warnings []string
	if warning := s.store.ProjectWarning(held.Payload.Project); warning != "" {
		warnings = []string{warning}
	}
	infos, err := s.store.HeldSupersedeInfo(ctx, []string{held.ID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	dto.SupersedeInfo = infos[held.ID]
	writeJSON(w, http.StatusAccepted, HoldJobResponse{
		Warnings: warnings,
		HeldID:   held.ID,
		Held:     dto,
		Created:  created,
	})
}

func (s *Server) writeCreateJobError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalidInput),
		errors.Is(err, store.ErrParentNotFound),
		errors.Is(err, store.ErrParentTerminal):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) recordDryRunGateDecision(ctx context.Context, adm *admission.Admission, job *store.Job, params store.CreateJobParams, altPools []string, usage *admission.Usage) {
	usage.ExcludeJobFromGatePaceLoad(job.ID)
	dec := adm.Gate(params, altPools, usage)
	if dec.Gate == nil {
		return
	}
	if dec.SnapshotErr != nil {
		s.logger.Printf("WARNING: quota gate dry-run evaluation for job #%d failed to load snapshot: %v", job.ID, dec.SnapshotErr)
	}
	rec := *dec.Gate
	rec.JobID = job.ID
	if _, err := s.store.RecordGateDecision(ctx, rec); err != nil {
		s.logger.Printf("WARNING: failed to record dry-run gate decision for job #%d: %v", job.ID, err)
	}
}
