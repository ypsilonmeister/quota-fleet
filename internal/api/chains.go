package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/chainselect"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Chain run endpoints (docs/22 §9).

// ChainRunDTO is a chain run.
type ChainRunDTO struct {
	store.ChainDecisionStatus
	Project           string        `json:"project,omitempty"`
	Outcome           string        `json:"outcome"`
	CurrentStep       *ChainStepDTO `json:"current_step,omitempty"`
	ID                string        `json:"id"`
	RequestID         string        `json:"request_id"`
	Owner             string        `json:"owner"`
	Title             string        `json:"title"`
	Scope             string        `json:"scope,omitempty"`
	DefinitionHash    string        `json:"definition_hash"`
	DefinitionVersion int           `json:"definition_version"`
	Status            string        `json:"status"`
	CurrentSeq        int           `json:"current_seq"`
	Revision          int           `json:"revision"`
	Round             int           `json:"round"`
	MaxRounds         int           `json:"max_rounds"`
	MaxSteps          int           `json:"max_steps"`
	StopReason        string        `json:"stop_reason,omitempty"`
	StopDetail        string        `json:"stop_detail,omitempty"`
	NextCheckAt       *time.Time    `json:"next_check_at,omitempty"`
	CreatedAt         time.Time     `json:"created_at"`
	UpdatedAt         time.Time     `json:"updated_at"`
	ResumedFromRunID  string        `json:"resumed_from_run_id,omitempty"`
	// IntegrationEntryID is set on a run serve created to resolve a conflict (docs/30).
	IntegrationEntryID int64  `json:"integration_entry_id,omitempty"`
	ResumedFromSeq     int    `json:"resumed_from_seq,omitempty"`
	Priority           string `json:"priority,omitempty"`
	// PendingApproval is set while the run waits for a person (docs/29).
	PendingApproval *ChainPendingApprovalDTO `json:"pending_approval,omitempty"`
	// Worktree is the managed worktree of the run (docs/28); only the ID in lists.
	Worktree *WorktreeRefDTO `json:"worktree,omitempty"`
}

func toChainRunDTO(r *store.ChainRun) *ChainRunDTO {
	if r == nil {
		return nil
	}
	var worktree *WorktreeRefDTO
	if r.WorktreeAllocationID != "" {
		worktree = &WorktreeRefDTO{ID: r.WorktreeAllocationID}
	}
	project, priority := "", ""
	if def, err := chain.DecodeStored(r.DefinitionJSON); err == nil {
		project, priority = def.Project, def.Priority
	}
	return &ChainRunDTO{
		Project: project, Priority: priority,
		Worktree: worktree,
		ID:       r.ID, RequestID: r.RequestID, Owner: r.Owner, Title: r.Title, Scope: r.Scope,
		DefinitionHash: r.DefinitionHash, DefinitionVersion: r.DefinitionVersion,
		Status: string(r.Status), Outcome: store.ChainOutcome(r.Status, r.StopReason), CurrentSeq: r.CurrentSeq, Revision: r.Revision, Round: r.Round,
		MaxRounds: r.MaxRounds, MaxSteps: r.MaxSteps, StopReason: r.StopReason, StopDetail: r.StopDetail,
		NextCheckAt: r.NextCheckAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		ResumedFromRunID: r.ResumedFromRunID, ResumedFromSeq: r.ResumedFromSeq,
		IntegrationEntryID: r.IntegrationEntryID,
	}
}

// ChainVerdictDTO is a captured review verdict.
type ChainVerdictDTO struct {
	Status         string    `json:"status"`
	Verdict        string    `json:"verdict,omitempty"`
	ReviewedCommit string    `json:"reviewed_commit,omitempty"`
	RawSHA256      string    `json:"raw_sha256,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	CapturedAt     time.Time `json:"captured_at"`
}

// ChainStepDTO is one step of a run with the state of its job or hold.
type ChainStepDTO struct {
	StateCheck     *chainStateCheckDTO `json:"state_check,omitempty"`
	Precondition   *preconditionDTO    `json:"precondition,omitempty"`
	Kind           string              `json:"kind"`
	Publish        *store.ChainPublish `json:"publish,omitempty"`
	HostGate       *store.HostGateJob  `json:"host_gate,omitempty"`
	Seq            int                 `json:"seq"`
	Step           string              `json:"step"`
	Round          int                 `json:"round"`
	RequestID      string              `json:"request_id"`
	JobID          *int64              `json:"job_id,omitempty"`
	JobStatus      string              `json:"job_status,omitempty"`
	HeldID         string              `json:"held_id,omitempty"`
	HeldStatus     string              `json:"held_status,omitempty"`
	DecidedFromSeq *int                `json:"decided_from_seq,omitempty"`
	DecidedBranch  string              `json:"decided_branch,omitempty"`
	Verdict        *ChainVerdictDTO    `json:"verdict,omitempty"`
	CreatedAt      time.Time           `json:"created_at"`
}

// chainStateCheckDTO exposes only the verdict summary, never query inputs or results.
type chainStateCheckDTO struct {
	Attempts  int                   `json:"attempts"`
	Reason    statecheck.Reason     `json:"reason,omitempty"`
	Checks    []chainCheckResultDTO `json:"checks,omitempty"`
	HeadSHA   string                `json:"head_sha,omitempty"`
	RawSHA256 string                `json:"raw_sha256,omitempty"`
}

type chainCheckResultDTO struct {
	Index  int               `json:"index"`
	Result string            `json:"result"`
	Reason statecheck.Reason `json:"reason"`
}

func (s *Server) chainStateSummary(ctx context.Context, st *store.ChainStep, art *store.ChainArtifact) (*chainStateCheckDTO, error) {
	if st.JobID == nil {
		return nil, nil
	}
	raw, err := s.store.ListStateEvidence(ctx, *st.JobID)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var evidence statecheck.Evidence
	if err := json.Unmarshal(raw[len(raw)-1], &evidence); err != nil {
		return nil, err
	}
	summary := &chainStateCheckDTO{Attempts: evidence.Attempt, Reason: evidence.Reason}
	for _, c := range evidence.Checks {
		summary.Checks = append(summary.Checks, chainCheckResultDTO{Index: c.Index, Result: c.Result, Reason: c.Reason})
	}
	head, err := s.store.GetChainStateHead(ctx, st.RunID, st.Seq)
	if err != nil {
		return nil, err
	}
	if head != nil {
		summary.HeadSHA = head.HeadSHA
	}
	if art != nil {
		summary.RawSHA256 = art.RawSHA256
	} else if head != nil && head.Seq == st.Seq {
		summary.RawSHA256 = head.RawSHA256
	}
	return summary, nil
}

func toChainStepDTO(view *store.ChainStepView) ChainStepDTO {
	st := view.Step
	dto := ChainStepDTO{
		Kind: st.Kind, Seq: st.Seq, Step: st.Step, Round: st.Round, RequestID: st.RequestID, JobID: st.JobID,
		HeldID: st.HeldID, DecidedFromSeq: st.DecidedFromSeq, DecidedBranch: st.DecidedBranch, CreatedAt: st.CreatedAt,
		Publish: view.Publish, JobStatus: string(view.JobStatus), HeldStatus: string(view.HeldStatus), HostGate: view.HostGate,
	}
	if a := view.Artifact; a != nil {
		dto.Verdict = &ChainVerdictDTO{Status: a.Status, Verdict: a.Verdict, ReviewedCommit: a.ReviewedCommit,
			RawSHA256: a.RawSHA256, Reason: a.Reason, CapturedAt: a.CapturedAt}
	}
	return dto
}

// ChainNotificationDTO is the delivery state of one chain notification.
type ChainNotificationDTO struct {
	EventID       string     `json:"event_id"`
	Kind          string     `json:"kind"`
	Revision      int        `json:"revision"`
	Attempts      int        `json:"attempts"`
	LastError     string     `json:"last_error,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	SentAt        *time.Time `json:"sent_at,omitempty"`
}

// ChainDetailResponse is returned by GET /chains/{id} and POST /chains.
type ChainDetailResponse struct {
	Warnings      []string               `json:"warnings,omitempty"`
	RoundLimit    *store.ChainRoundLimit `json:"round_limit,omitempty"`
	SecretScan    *store.ChainSecretScan `json:"secret_scan,omitempty"`
	Run           *ChainRunDTO           `json:"run"`
	Steps         []ChainStepDTO         `json:"steps"`
	Notifications []ChainNotificationDTO `json:"notifications"`
	Created       *bool                  `json:"created,omitempty"`
	// ResumeProvenance is set on a run created by POST /chains/{id}/resume.
	ResumeProvenance *store.ChainResumeProvenance `json:"resume_provenance,omitempty"`
	// ResumedByRunIDs lists the runs created from this run by a resume.
	ResumedByRunIDs []string `json:"resumed_by_run_ids,omitempty"`
	// ModelSelection is set when the server chose any step's model (docs/28).
	ModelSelection *chain.ModelSelection `json:"model_selection,omitempty"`
	// PROutcome is the last observed state of the run's pull request (docs/29).
	PROutcome *PROutcomeDTO `json:"pr_outcome,omitempty"`
	// Approvals is the history of human approvals of this run.
	Approvals []ChainApprovalDTO `json:"approvals,omitempty"`
	// ConvergenceChecks are the convergence_guard rule evaluations (Issue #120).
	ConvergenceChecks []store.ChainConvergenceCheck `json:"convergence_checks,omitempty"`
	// Path prediction (docs/30): a warning only.
	PredictedPaths        *PredictedPathsDTO `json:"predicted_paths,omitempty"`
	PathComparison        *PathComparisonDTO `json:"path_comparison,omitempty"`
	PathOverlaps          []PathOverlapDTO   `json:"path_overlaps,omitempty"`
	PathOverlapsRefreshed string             `json:"path_overlaps_refreshed_at,omitempty"`
}

// ListChainsResponse is returned by GET /chains.
type ListChainsResponse struct {
	Runs       []*ChainRunDTO `json:"runs"`
	NextCursor string         `json:"next_cursor,omitempty"`
	HasMore    bool           `json:"has_more"`
}

// CancelChainResponse is returned by POST /chains/{id}/cancel.
type CancelChainResponse struct {
	Run              *ChainRunDTO `json:"run"`
	AlreadyCancelled bool         `json:"already_cancelled"`
	CancelledJobIDs  []int64      `json:"cancelled_job_ids"`
	CancelledHeldID  string       `json:"cancelled_held_id,omitempty"`
	RunningJobID     *int64       `json:"running_job_id,omitempty"`
	Warning          string       `json:"warning,omitempty"`
}

// ChainStatusDTO is the chains section of GET /status.
type ChainStatusDTO struct {
	Counts                    map[string]int64 `json:"counts"`
	DriverLastSweepAt         *time.Time       `json:"driver_last_sweep_at,omitempty"`
	DriverStale               bool             `json:"driver_stale"`
	PendingNotifications      int64            `json:"pending_notifications"`
	OldestPendingNotification *time.Time       `json:"oldest_pending_notification_at,omitempty"`
	PendingApprovals          int64            `json:"pending_approvals"`
	OldestPendingApproval     *time.Time       `json:"oldest_pending_approval_at,omitempty"`
}

func (s *Server) chainStatus(ctx context.Context) *ChainStatusDTO {
	out := &ChainStatusDTO{Counts: map[string]int64{}}
	for _, st := range []store.ChainRunStatus{store.ChainRunRunning, store.ChainRunCompleted, store.ChainRunStopped, store.ChainRunCancelled} {
		out.Counts[string(st)] = 0
	}
	if counts, err := s.store.CountChainRunsByStatus(ctx); err == nil {
		for k, v := range counts {
			out.Counts[string(k)] = v
		}
	}
	if raw, err := s.store.GetMeta(ctx, store.MetaKeyChainDriverLastSweep); err == nil {
		if t, perr := time.Parse(time.RFC3339Nano, raw); perr == nil {
			out.DriverLastSweepAt = &t
			if s.chains.DriverStaleAfter > 0 && s.nowFn().Sub(t) > s.chains.DriverStaleAfter {
				out.DriverStale = true
			}
		}
	} else if s.chains.DriverStaleAfter > 0 && out.Counts[string(store.ChainRunRunning)] > 0 {
		out.DriverStale = true
	}
	if st, err := s.store.ChainNotificationPendingStats(ctx); err == nil {
		out.PendingNotifications = st.Pending
		out.OldestPendingNotification = st.OldestPending
	}
	if n, oldest, err := s.store.ChainApprovalStats(ctx); err == nil {
		out.PendingApprovals, out.OldestPendingApproval = n, oldest
	}
	return out
}

func (s *Server) chainMaxRoundsCap() int {
	if s.chains.MaxRoundsCap > 0 {
		return s.chains.MaxRoundsCap
	}
	return chain.DefaultMaxRoundsCap
}

func (s *Server) handleCreateChain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	requireVersion := false
	for field := range strings.SplitSeq(r.URL.RawQuery, "&") {
		key, value, _ := strings.Cut(field, "=")
		key, _ = url.QueryUnescape(key)
		if key != "require_definition_version" {
			continue
		}
		version, err := url.QueryUnescape(value)
		if err != nil || requireVersion || version != "2" {
			writeError(w, http.StatusBadRequest, "require_definition_version must be specified once with value 2")
			return
		}
		requireVersion = true
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, chain.MaxDefinitionBytes+1))
	if err != nil || len(body) > chain.MaxDefinitionBytes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: definition exceeds %d bytes or could not be read", chain.ErrInvalidDefinition, chain.MaxDefinitionBytes))
		return
	}
	scan, ok := s.scanRegistration(w, r, body, &chain.Definition{})
	if !ok {
		return
	}
	w = scan
	def, err := chain.ParseDefinition(body, s.chainMaxRoundsCap(), s.cfg.V2StateChecksEnabled())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if requireVersion && def.EffectiveVersion() != 2 {
		writeError(w, http.StatusBadRequest, "require_definition_version=2 requires a v2 chain definition")
		return
	}
	defJSON, defHash, err := def.CanonicalJSON()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	owner := ""
	if p, ok := authPrincipalFromContext(ctx); ok {
		owner = p.name
	}

	if def.Priority == store.PriorityUrgent && !s.authorizeUrgent(w, r) {
		return
	}

	// Only local checks come before the request_id lookup, so a resend of an existing run
	// is answered while GitHub is unreachable.
	if def.Version == 2 {
		p, _ := authPrincipalFromContext(ctx)
		if p.tokenID == "" {
			writeError(w, http.StatusUnauthorized, "publish requires a named bearer token")
			return
		}
		refusal := s.publishRefusal(p.name)
		if refusal == "" && (!p.hasScope(config.ScopePublish) || !p.hasScope(config.ScopeRegister)) {
			refusal = publishTokenMessage
		}
		if refusal != "" {
			writeError(w, http.StatusForbidden, refusal)
			return
		}
	}
	const stateRefusal = "state checks are not authorized for the publish repository"
	if def.Version == 2 && def.StateTarget != nil && s.cfg.StateCheckRepoID(owner, def.PublishRepo) == "" {
		writeError(w, http.StatusForbidden, stateRefusal)
		return
	}
	// docs/25: every repository the run may query needs a grant, before any lookup.
	if def.HasStateChecks() && !s.authorizeStateRepos(w, r, def.StateRepos()) {
		return
	}
	if def.HasPreconditions() && !s.authorizePreconditions(w, r, def.PreconditionRepos()) {
		return
	}
	if existing, err := s.store.GetChainRunByRequestID(ctx, def.RequestID); err == nil {
		if existing.ResumedFromRunID != "" || existing.DefinitionHash != defHash || existing.Owner != owner || existing.DefinitionVersion != def.EffectiveVersion() {
			writeError(w, http.StatusConflict, fmt.Sprintf("%v: this request_id is already registered with a different definition or owner (run %s)", store.ErrConflict, existing.ID))
			return
		}
		s.writeChainDetail(w, r, existing.ID, http.StatusOK, boolPtr(false))
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// After the lookup: a run registered before the prefix was reserved is still answered.
	if store.IsIntegrationRequestID(def.RequestID) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: request_id must not start with %q", chain.ErrInvalidDefinition, store.IntegrationRequestIDPrefix))
		return
	}

	apply := def.Version == 2 && s.modelSelection().Apply()
	if !apply {
		if err := def.CheckAgentsPresent(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	// Before GitHub, a hold or a run: a secret is rejected (docs/28).
	if scan.blocked {
		scan.reject()
		return
	}
	scan.pass()

	// A run nobody can approve would only ever wait.
	if len(chain.ReachableApprovals(def, def.Start)) > 0 && !s.cfg.HasApprover(owner) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: %s", chain.ErrInvalidDefinition, approverUnavailableMessage))
		return
	}

	// Issue #34: every step runs in workspace.workdir, so it is checked once here, before
	// any run, hold or job is created. It comes after the request_id lookup so a resend of
	// an existing run keeps its 200 / 409 result (docs/22, review r1).
	if !def.Managed() {
		if err := store.ValidateWorkdir(store.WorkdirOSForHost(s.cfg, def.Workspace.Host), def.Workspace.Workdir); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: workspace.workdir: %v", chain.ErrInvalidDefinition, err))
			return
		}
	}

	if err := def.ValidateAcceptanceCriteria(); err != nil {
		msg := err.Error()
		var se *chain.StepCriteriaError
		if scan.withhold && errors.As(err, &se) {
			msg = se.RedactedError()
		}
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	if def.ChangeGuard != nil && store.WorkdirOSForHost(s.cfg, def.Workspace.Host) == store.WorkdirOSWindows {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: %s", chain.ErrInvalidDefinition, changeGuardWindowsMessage))
		return
	}

	// effective has the blanks filled; definition_json and its hash keep the request.
	effective, selectionJSON := def, ""
	if apply {
		selection, err := s.selectChainModels(ctx, def)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, chainselect.ErrNoCandidate) {
				status = http.StatusBadRequest
			}
			writeError(w, status, err.Error())
			return
		}
		if selection.HasAuto() {
			effective = chain.ApplySelection(def, selection)
			raw, err := json.Marshal(selection)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			selectionJSON = string(raw)
		}
		for _, name := range effective.JobSteps() {
			t := effective.Step(name)
			if err := store.ValidateEffort(t.Agent, t.Effort); err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: steps.%s.effort: %v", chain.ErrInvalidDefinition, name, err))
				return
			}
		}
	}

	if def.Project != "" && !s.store.ProjectAllowed(def.Project) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%v: unknown project %q (declare it in projects)", chain.ErrInvalidDefinition, def.Project))
		return
	}

	if status, err := s.checkChainEffort(ctx, effective); err != nil {
		writeError(w, status, err.Error())
		return
	}

	repoID := ""
	if def.Version == 2 {
		id, status, msg := s.resolvePublishGrant(ctx, def.PublishRepo)
		if status != 0 {
			writeError(w, status, msg)
			return
		}
		if (def.StateTarget != nil || def.HasPreconditions()) && s.cfg.StateCheckRepoID(owner, def.PublishRepo) != id {
			writeError(w, http.StatusForbidden, stateRefusal)
			return
		}
		repoID = id
	}

	runID, err := chain.NewRunID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stub := &store.ChainRun{ID: runID, Scope: def.Scope, Owner: owner}
	in := chain.StepInput{Run: stub, Step: def.Start, Seq: 1, Round: 0}
	// The ID, path and branch are decided before the first step is expanded; nothing is
	// written until CreateChainRun (docs/28).
	var alloc *store.WorktreeAllocation
	workspaceKey := store.ChainWorkspaceKey(def.Workspace.Host, def.Workspace.Workdir)
	if def.Managed() {
		stateBranch := ""
		if def.StateTarget != nil {
			stateBranch = def.StateTarget.Branch
		}
		if alloc, err = s.store.PlanWorktree(def.Workspace.Host, def.Workspace.WorktreeSpec, stateBranch); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		ws := chain.ResolveWorkspace(def, alloc)
		in.Workspace = &ws
		workspaceKey = store.ChainWorkspaceKey(ws.Host, ws.Workdir)
	}
	first, reject, err := chain.PlanStep(ctx, scan.admission(s.adm), effective, in)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if reject != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("admission rejected the %s step: %v", def.Start, reject))
		return
	}
	run, created, err := s.store.CreateChainRun(ctx, store.CreateChainRunParams{
		RequestID:         def.RequestID,
		Owner:             owner,
		Title:             def.Title,
		Scope:             def.Scope,
		DefinitionJSON:    defJSON,
		DefinitionHash:    defHash,
		DefinitionVersion: def.EffectiveVersion(),
		SelectionJSON:     selectionJSON,
		PublishRepoID:     repoID,
		WorkspaceKey:      workspaceKey,
		Worktree:          alloc,
		MaxRounds:         def.MaxRounds,
		MaxSteps:          def.StepBudget(),
		RunID:             runID,
		FirstStep:         def.Start,
		First:             first,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrConflict):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, store.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeChainDetail(w, r, run.ID, status, boolPtr(created))
}

func boolPtr(b bool) *bool { return &b }

func (s *Server) handleListChains(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.ListChainRunsFilter{
		Status:             store.ChainRunStatus(strings.TrimSpace(q.Get("status"))),
		IncludeCurrentStep: q.Get("include_current_step") == "true",
		Scope:              q.Get("scope"),
		Cursor:             q.Get("cursor"),
		AwaitingApproval:   q.Get("awaiting_approval") == "true",
	}
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid limit %q", v))
			return
		}
		f.Limit = n
	}
	page, err := s.store.ListChainRunsPage(r.Context(), f)
	if err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := ListChainsResponse{Runs: []*ChainRunDTO{}, NextCursor: page.NextCursor, HasMore: page.HasMore}
	for _, run := range page.Runs {
		dto := toChainRunDTO(run)
		dto.ChainDecisionStatus = page.Decisions[run.ID]
		dto.PendingApproval = s.pendingApprovalDTO(run, page.Approvals[run.ID])
		if view := page.CurrentSteps[run.ID]; view != nil {
			step := toChainStepDTO(view)
			dto.CurrentStep = &step
		}
		out.Runs = append(out.Runs, dto)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetChain(w http.ResponseWriter, r *http.Request) {
	s.writeChainDetail(w, r, r.PathValue("id"), http.StatusOK, nil)
}

func (s *Server) writeChainDetail(w http.ResponseWriter, r *http.Request, runID string, status int, created *bool) {
	ctx := r.Context()
	outcome, err := s.store.GetChainOutcome(ctx, runID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
		} else {
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	run := outcome.Run
	steps, err := s.store.ListChainSteps(ctx, run.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := ChainDetailResponse{Run: toChainRunDTO(run), Steps: []ChainStepDTO{}, Notifications: []ChainNotificationDTO{}, Created: created}
	if warning := s.store.ProjectWarning(toChainRunDTO(run).Project); created != nil && warning != "" {
		out.Warnings = []string{warning}
	}
	if a, err := s.store.ChainWorktree(ctx, run); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	} else if a != nil {
		out.Run.Worktree = &WorktreeRefDTO{ID: a.ID, Path: a.Path, Branch: a.Branch, State: a.State}
	}
	out.Run.ChainDecisionStatus = outcome.ChainDecisionStatus
	if out.ModelSelection, err = chain.DecodeSelection(run.SelectionJSON); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	approvals, err := s.store.ListChainApprovals(ctx, run.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read approvals")
		return
	}
	for _, a := range approvals {
		out.Approvals = append(out.Approvals, ChainApprovalDTO{Gate: a.Gate, Seq: a.Seq, Round: a.Round, State: a.State,
			Comment: a.Comment, DecidedBy: a.DecidedBy, RequestedAt: a.RequestedAt, DecidedAt: a.DecidedAt})
	}
	pending, err := s.store.GetPendingChainApproval(ctx, run)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read approvals")
		return
	}
	out.Run.PendingApproval = s.pendingApprovalDTO(run, pending)
	out.RoundLimit, out.SecretScan = outcome.RoundLimit, outcome.SecretScan
	out.ResumedByRunIDs = outcome.ResumedByRunIDs
	if run.ResumedFromRunID != "" {
		if pv, err := s.store.GetChainResumeProvenance(ctx, run.ID); err == nil {
			out.ResumeProvenance = pv
		} else if !errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusInternalServerError, "could not read resume provenance")
			return
		}
	}
	if out.PROutcome, err = s.chainPROutcome(ctx, run.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "could not read pull request outcome")
		return
	}
	jobs := make([]*store.Job, 0, len(steps))
	for _, st := range steps {
		view := &store.ChainStepView{Step: st}
		if st.Kind == store.ChainKindPublish {
			view.Publish, err = s.store.GetChainPublish(ctx, run.ID, st.Seq)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "could not read publish execution")
				return
			}
		}
		if st.JobID != nil {
			if job, err := s.store.GetJob(ctx, *st.JobID); err == nil {
				view.JobStatus = job.Status
				jobs = append(jobs, job)
			}
			if a, err := s.store.GetChainArtifact(ctx, *st.JobID); err == nil {
				view.Artifact = a
			}
		}
		if st.HeldID != "" {
			if h, err := s.store.GetHeldJob(ctx, st.HeldID); err == nil {
				view.HeldStatus = h.Status
			}
		}
		dto := toChainStepDTO(view)
		if run.StateTargetKey != "" {
			dto.StateCheck, err = s.chainStateSummary(ctx, st, view.Artifact)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "could not read state check summary")
				return
			}
		}
		if st.JobID != nil {
			dto.Precondition, _, _, err = s.preconditionSummary(ctx, *st.JobID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "could not read precondition summary")
				return
			}
		}
		out.Steps = append(out.Steps, dto)
	}
	if err := s.addPathPrediction(ctx, &out, run); err != nil {
		writeError(w, http.StatusInternalServerError, "could not read path overlaps")
		return
	}
	if out.ConvergenceChecks, err = s.store.ListChainConvergenceChecks(ctx, run.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "could not read convergence checks")
		return
	}
	info, err := s.store.DescribeHostGate(ctx, jobs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range out.Steps {
		if id := out.Steps[i].JobID; id != nil {
			out.Steps[i].HostGate = info[*id]
		}
	}
	if ns, err := s.store.ListChainNotifications(ctx, run.ID); err == nil {
		for _, n := range ns {
			out.Notifications = append(out.Notifications, ChainNotificationDTO{
				EventID: n.EventID(), Kind: n.Kind, Revision: n.Revision, Attempts: n.Attempts,
				LastError: n.LastError, NextAttemptAt: n.NextAttemptAt, SentAt: n.SentAt,
			})
		}
	}
	writeJSON(w, status, out)
}

func (s *Server) handleCancelChain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := authPrincipalFromContext(ctx)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	run, err := s.store.GetChainRun(ctx, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// docs/22 §9 / §15-4 (decided 2026-11-26): operate, or the token that registered the run.
	if !p.hasScope(config.ScopeOperate) && (run.Owner == "" || p.name != run.Owner) {
		writeJSON(w, http.StatusForbidden, ForbiddenResponse{
			Error:         "forbidden: cancelling a chain run needs the operate scope or the token that registered it",
			RequiredScope: config.ScopeOperate,
		})
		return
	}
	var req ReasonRequest
	if err := decodeJSON(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.store.CancelChainRun(ctx, run.ID, req.effectiveReason())
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			resp := map[string]any{"error": err.Error()}
			if res != nil {
				resp["run"] = toChainRunDTO(res.Run)
			}
			writeJSON(w, http.StatusConflict, resp)
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := CancelChainResponse{
		Run:              toChainRunDTO(res.Run),
		AlreadyCancelled: res.AlreadyCancelled,
		CancelledJobIDs:  res.CancelledJobIDs,
		CancelledHeldID:  res.CancelledHeldID,
		RunningJobID:     res.RunningJobID,
	}
	if out.CancelledJobIDs == nil {
		out.CancelledJobIDs = []int64{}
	}
	if res.PublishMayRun {
		out.Warning = "The pull request may become ready after cancellation. The verification result will be reported."
	}
	if res.RunningJobID != nil {
		out.Warning = fmt.Sprintf("job #%d is already running and was not stopped; its external side effects may remain. The run will not create further steps.", *res.RunningJobID)
	}
	writeJSON(w, http.StatusOK, out)
}

// All jobs share a host. Fixes and reviewers may also resume an inherited session, whose
// launch template can use a different executable.
func (s *Server) checkChainEffort(ctx context.Context, def *chain.Definition) (int, error) {
	type launch struct {
		agent  string
		resume bool
	}
	checked := make(map[launch]bool)
	for _, name := range def.JobSteps() {
		step := def.Step(name)
		if step.Effort == "" {
			continue
		}
		modes := []launch{{agent: step.Agent}}
		if name == store.ChainStepFix || name == store.ChainStepDesignFix ||
			(store.IsReviewerStepName(name) && !step.FreshSession) {
			modes = append(modes, launch{agent: step.Agent, resume: true})
		}
		for _, mode := range modes {
			if checked[mode] {
				continue
			}
			checked[mode] = true
			p := store.CreateJobParams{Host: def.Workspace.Host, Agent: step.Agent, Effort: step.Effort}
			if mode.resume {
				p.SessionID = "probe"
			}
			if status, err := s.checkEffortLaunch(ctx, p); err != nil {
				return status, fmt.Errorf("steps.%s.effort: %w", name, err)
			}
		}
	}
	return 0, nil
}
