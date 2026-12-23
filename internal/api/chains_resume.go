package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/jsonsafe"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// POST /chains/{id}/resume (Issue #104, docs/22 §15). The source run is never modified: a
// new run is created after the stopped run's reusable results were re-verified against
// the DB, the worker host and GitHub.

const (
	resumeExternalTimeout = 60 * time.Second
	maxResumeRequestIDLen = 256
	maxResumeReasonLen    = 1000
)

var resumeHeadRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ChainResumeRequest is the body of POST /chains/{id}/resume.
type ChainResumeRequest struct {
	RequestID         string `json:"request_id"`
	EntryStep         string `json:"entry_step"`
	OnStaleCheckpoint string `json:"on_stale_checkpoint"`
	MaxRounds         int    `json:"max_rounds"`
	Reason            string `json:"reason"`
}

// ResumeErrorResponse is the structured error body of a rejected resume.
type ResumeErrorResponse struct {
	Error   string         `json:"error"`
	Code    string         `json:"code"`
	Details map[string]any `json:"details,omitempty"`
}

func writeResumeError(w http.ResponseWriter, status int, code, msg string, details map[string]any) {
	writeJSON(w, status, ResumeErrorResponse{Error: msg, Code: code, Details: details})
}

func (s *Server) handleResumeChain(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), resumeExternalTimeout)
	defer cancel()
	p, ok := authPrincipalFromContext(ctx)
	if !ok || p.tokenID == "" {
		writeResumeError(w, http.StatusUnauthorized, "unauthorized", "resume requires a named bearer token", nil)
		return
	}
	if !p.hasScope(config.ScopeRegister) || !p.hasScope(config.ScopePublish) {
		writeResumeError(w, http.StatusForbidden, "forbidden", "resume needs the register and publish scopes", nil)
		return
	}
	srcRun, err := s.store.GetChainRun(ctx, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeResumeError(w, http.StatusNotFound, "not_found", err.Error(), nil)
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !p.hasScope(config.ScopeOperate) && (srcRun.Owner == "" || p.name != srcRun.Owner) {
		writeResumeError(w, http.StatusForbidden, "forbidden", "resuming a chain run needs the operate scope or the token that registered it", nil)
		return
	}

	var req ChainResumeRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeResumeError(w, http.StatusBadRequest, "invalid_request", "could not read the request body", nil)
		return
	}
	scan, ok := s.scanRegistration(w, r, body, &req)
	if !ok {
		return
	}
	w = scan
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeResumeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+jsonsafe.Describe(err, body, &ChainResumeRequest{}), nil)
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeResumeError(w, http.StatusBadRequest, "invalid_request", "trailing data after the request", nil)
		return
	}
	req.RequestID = strings.TrimSpace(req.RequestID)
	req.EntryStep = strings.TrimSpace(req.EntryStep)
	req.OnStaleCheckpoint = strings.TrimSpace(req.OnStaleCheckpoint)
	req.Reason = strings.TrimSpace(req.Reason)
	switch {
	case req.RequestID == "" || strings.HasPrefix(req.RequestID, store.ReservedRequestIDPrefix) || len(req.RequestID) > maxResumeRequestIDLen:
		writeResumeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("request_id is required, at most %d bytes and must not start with %q", maxResumeRequestIDLen, store.ReservedRequestIDPrefix), nil)
		return
	case len(req.Reason) > maxResumeReasonLen:
		writeResumeError(w, http.StatusBadRequest, "invalid_request", "reason is too long", nil)
		return
	case req.MaxRounds < 0 || req.MaxRounds > s.chainMaxRoundsCap():
		writeResumeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("max_rounds must be between 0 and %d", s.chainMaxRoundsCap()), nil)
		return
	case req.OnStaleCheckpoint != "" && req.OnStaleCheckpoint != chain.OnStaleReject && req.OnStaleCheckpoint != chain.OnStaleReverify:
		writeResumeError(w, http.StatusBadRequest, "invalid_request", "on_stale_checkpoint must be \"reject\" or \"reverify\"", nil)
		return
	}
	if req.OnStaleCheckpoint == "" {
		req.OnStaleCheckpoint = chain.OnStaleReject
	}

	if srcRun.StateTargetKey != "" {
		def, err := chain.DecodeStored(srcRun.DefinitionJSON)
		if err != nil {
			writeResumeError(w, http.StatusConflict, "stop_reason_not_resumable", err.Error(), nil)
			return
		}
		// Compared with the stored node ID: no GitHub call before the request_id lookup.
		if !s.cfg.PublishTokenAllowed(p.name) || srcRun.PublishRepoID == "" || !s.cfg.V2StateChecksEnabled() || s.cfg.StateCheckRepoID(p.name, def.PublishRepo) != srcRun.PublishRepoID {
			writeResumeError(w, http.StatusForbidden, "forbidden", "v2 state checks are not authorized for this repository", nil)
			return
		}
	}

	if def, err := chain.DecodeStored(srcRun.DefinitionJSON); err != nil {
		writeResumeError(w, http.StatusConflict, "stop_reason_not_resumable", err.Error(), nil)
		return
	} else if !s.authorizeResumePreconditions(p, def, srcRun.PublishRepoID) {
		writeResumeError(w, http.StatusForbidden, "forbidden", "preconditions are not authorized for this repository", nil)
		return
	}

	hashInput, _ := json.Marshal(struct {
		Source    string `json:"source_run_id"`
		EntryStep string `json:"entry_step"`
		OnStale   string `json:"on_stale_checkpoint"`
		MaxRounds int    `json:"max_rounds"`
		Reason    string `json:"reason"`
	}{srcRun.ID, req.EntryStep, req.OnStaleCheckpoint, req.MaxRounds, req.Reason})
	sum := sha256.Sum256(hashInput)
	reqHash := hex.EncodeToString(sum[:])

	// Idempotent resend: answered before any external verification.
	if existing, err := s.store.GetChainRunByRequestID(ctx, req.RequestID); err == nil {
		if existing.ResumedFromRunID != srcRun.ID || existing.ResumeRequestHash != reqHash || existing.Owner != p.name {
			writeResumeError(w, http.StatusConflict, "request_id_conflict", fmt.Sprintf("this request_id is already used by another request (run %s)", existing.ID), nil)
			return
		}
		s.writeChainDetail(w, r, existing.ID, http.StatusOK, boolPtr(false))
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if scan.blocked {
		scan.reject()
		return
	}
	scan.pass()

	// Read before the checkpoint and the checkout: the commit rejects the resume when chain
	// work happened in this workspace after this point.
	srcDef, err := chain.DecodeStored(srcRun.DefinitionJSON)
	if err != nil {
		writeResumeError(w, http.StatusConflict, "stop_reason_not_resumable", err.Error(), nil)
		return
	}
	// A managed worktree is checked before the worker is touched, and again in the commit.
	alloc, err := s.store.ChainWorktree(ctx, srcRun)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if alloc != nil {
		if err := alloc.ResumeConflict(); err != nil {
			var ce *store.ChainResumeError
			if errors.As(err, &ce) {
				writeResumeError(w, http.StatusConflict, ce.Code, ce.Message, ce.Details)
				return
			}
		}
	}
	location := chain.ResolveWorkspace(srcDef, alloc)
	workspaceKey := store.ChainWorkspaceKey(location.Host, location.Workdir)
	activity, err := s.store.ChainWorkspaceActivity(ctx, workspaceKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	src, err := s.store.LoadChainResumeSource(ctx, srcRun.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	def, err := chain.DecodeStored(src.Run.DefinitionJSON)
	if err != nil {
		writeResumeError(w, http.StatusConflict, "stop_reason_not_resumable", err.Error(), nil)
		return
	}
	effective, err := chain.EffectiveDefinition(src.Run)
	if err != nil {
		writeResumeError(w, http.StatusConflict, "stop_reason_not_resumable", err.Error(), nil)
		return
	}
	plan, err := chain.PlanResumeCheckpoint(src, effective, chain.ResumeRequest{EntryStep: req.EntryStep, OnStale: req.OnStaleCheckpoint, MaxRounds: req.MaxRounds})
	if err != nil {
		s.writePlanError(w, err)
		return
	}
	guardBase, ok := s.resumeGuardBase(ctx, w, def, src.Run.ID)
	if !ok {
		return
	}
	// The grant is checked against the current token scopes and App installation.
	if refusal := s.publishRefusal(p.name); refusal != "" {
		writeResumeError(w, http.StatusForbidden, "forbidden", refusal, nil)
		return
	}
	repoID, grantStatus, msg := s.resolvePublishGrant(ctx, def.PublishRepo)
	if grantStatus != 0 {
		code := "forbidden"
		if grantStatus == http.StatusServiceUnavailable {
			code = "publish_grant_unavailable"
		}
		writeResumeError(w, grantStatus, code, msg, nil)
		return
	}
	if repoID != src.Run.PublishRepoID {
		writeResumeError(w, http.StatusForbidden, "forbidden", "publish is not authorized for this repository", nil)
		return
	}

	// --- external state verification (nothing is written before it passes) ---
	if s.workdirAccess == nil {
		writeResumeError(w, http.StatusServiceUnavailable, "host_access_unavailable", "worker host access is not configured", nil)
		return
	}
	fa, err := s.workdirAccess.FileAccessForWorkdir(location.Host, location.Workdir)
	if err != nil {
		writeResumeError(w, http.StatusServiceUnavailable, "host_unavailable", err.Error(), nil)
		return
	}
	st, err := fa.Stat(ctx, location.Workdir)
	if err != nil {
		writeResumeError(w, http.StatusServiceUnavailable, "host_unavailable", err.Error(), nil)
		return
	}
	if !st.Exists || !st.IsDir {
		writeResumeError(w, http.StatusConflict, "workdir_missing", "workspace.workdir does not exist on the worker host", nil)
		return
	}

	var pr chain.PRState
	if plan.NeedsCode {
		head, ok := s.verifyWorkdirGit(ctx, w, fa)
		if !ok {
			return
		}
		pr, ok = s.verifyPullRequest(ctx, w, src, def, plan, req, head)
		if !ok {
			return
		}
	}

	reused, ok := s.collectResumeArtifacts(ctx, w, fa, src, plan, req)
	if !ok {
		return
	}

	if !s.verifyResumeWorkdirRepo(ctx, w, fa, def, plan.EntryStep) {
		return
	}

	// plan.EntryStep is final here: a reverify above may have moved a fix to review.
	// The new run belongs to this token, which cannot approve its own run.
	if len(chain.ReachableApprovals(def, plan.EntryStep)) > 0 && !s.cfg.HasApprover(p.name) {
		writeResumeError(w, http.StatusConflict, "approver_unavailable", approverUnavailableMessage, nil)
		return
	}

	// plan.EntryStep is final here: a reverify above may have moved a fix to review.
	if guardBase != nil && plan.EntryStep == store.ChainStepReview &&
		!s.verifyResumeChangeGuard(ctx, w, fa, def, guardBase, location.Branch, pr.Head) {
		return
	}

	// --- plan the first step (admission) ---
	runID, err := chain.NewRunID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	nd := *def
	nd.RequestID = req.RequestID
	nd.MaxRounds = plan.MaxRounds
	defJSON, defHash, err := nd.CanonicalJSON()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stub := &store.ChainRun{ID: runID, Scope: def.Scope, Owner: p.name}
	in := chain.StepInput{Run: stub, Step: plan.EntryStep, Seq: 1, Round: plan.InitialRound, ReviewOf: plan.ReviewOf}
	if plan.CheckpointJob != nil {
		in.PrevJobID = plan.CheckpointJob.ID
	}
	if alloc != nil {
		in.Workspace = &location
	}
	if plan.NeedsCode {
		in.PublishPR = src.Target.PR
		in.LatestHead = pr.Head
	}
	switch plan.EntryStep {
	case store.ChainStepReview:
		in.PrevReview = plan.PriorReview
	case store.ChainStepFix:
		in.PrevRound = plan.SourceReviewRound
		in.ReviewedCommit = pr.Head
		if def.StateTarget != nil && (plan.Checkpoint.Step != store.ChainStepReview || plan.CheckpointJob == nil ||
			!store.MatchesStateFixCheckpoint(src.Run.ID, plan.Checkpoint.Seq, plan.CheckpointJob.ID, plan.PriorReview, def.PublishRepo, src.Target.PR, pr.Head)) {
			writeResumeError(w, http.StatusConflict, "checkpoint_unverified", "the source review does not match the verified PR head", nil)
			return
		}
	case store.ChainStepDesignFix:
		in.PrevRound = plan.Checkpoint.Round
	}
	if in.ApprovalComment, err = s.resumeApprovalComment(ctx, src, plan); err != nil {
		writeError(w, http.StatusInternalServerError, "could not read the approval comment")
		return
	}
	first, reject, err := chain.PlanStep(ctx, scan.admission(s.adm), effective, in)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if reject != nil {
		writeResumeError(w, http.StatusBadRequest, "admission_rejected", fmt.Sprintf("admission rejected the %s step: %v", plan.EntryStep, reject), nil)
		return
	}

	// --- materialize the reused report files under the new run's directory ---
	written, ok := s.writeResumeArtifacts(ctx, w, fa, runID, reused)
	if !ok {
		return
	}

	pv := store.ChainResumeProvenance{
		SourceStoppedSeq: plan.StopStep.Seq, SourceStoppedStep: plan.StopStep.Step, SourceStopReason: plan.StopReason,
		CheckpointSeq: plan.Checkpoint.Seq, CheckpointStep: plan.Checkpoint.Step, EntryStep: plan.EntryStep,
		EntryReason: plan.EntryReason, OperatorReason: req.Reason, ReusedArtifacts: written,
	}
	if plan.CheckpointJob != nil {
		id := plan.CheckpointJob.ID
		pv.CheckpointJobID = &id
	}
	if plan.PriorReview != nil && plan.PriorReview.JobID > 0 {
		id := plan.PriorReview.JobID
		pv.PriorReviewJobID = &id
	}
	params := store.CreateResumedChainRunParams{
		CreateChainRunParams: store.CreateChainRunParams{
			RequestID: req.RequestID, Owner: p.name, Title: def.Title, Scope: def.Scope,
			DefinitionJSON: defJSON, DefinitionHash: defHash, DefinitionVersion: def.EffectiveVersion(),
			SelectionJSON: src.Run.SelectionJSON,
			PublishRepoID: repoID, WorkspaceKey: workspaceKey,
			MaxRounds: plan.MaxRounds, MaxSteps: plan.MaxSteps, RunID: runID, FirstStep: plan.EntryStep, First: first,
		},
		SourceRunID: src.Run.ID, ExpectedSourceRevision: src.Run.Revision, ResumeRequestHash: reqHash,
		ExpectedWorkspaceActivity: activity, InitialRound: plan.InitialRound, Provenance: pv,
	}
	if plan.NeedsCode {
		t := src.Target
		params.InheritTarget = &store.ChainPublishTarget{
			JobID: t.JobID, Status: store.ChainArtifactCaptured, PR: t.PR, RawSHA256: t.RawSHA256,
			InheritedFromRunID: src.Run.ID, InheritedFromSeq: t.Seq, VerifiedHeadSHA: pr.Head,
		}
		params.Provenance.VerifiedHeadSHA = pr.Head
		params.Provenance.VerifiedRepo = def.PublishRepo
		params.Provenance.VerifiedPR = t.PR
	}
	if alloc != nil {
		params.WorktreeAllocationID, params.WorktreeGeneration = alloc.ID, alloc.Generation
	}
	run, created, err := s.store.CreateResumedChainRun(ctx, params)
	if err != nil || !created {
		s.removeResumeDir(fa, runID)
	}
	if err != nil {
		var ce *store.ChainResumeError
		switch {
		case errors.As(err, &ce):
			writeResumeError(w, http.StatusConflict, ce.Code, ce.Message, ce.Details)
		case errors.Is(err, store.ErrStateTargetInUse):
			writeResumeError(w, http.StatusConflict, "state_target_in_use", err.Error(), nil)
		case errors.Is(err, store.ErrConflict):
			writeResumeError(w, http.StatusConflict, "conflict", err.Error(), nil)
		case errors.Is(err, store.ErrInvalidInput):
			writeResumeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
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

// resumeApprovalComment finds the human rejection the first step of a resumed run works from.
func (s *Server) resumeApprovalComment(ctx context.Context, src *store.ChainResumeSource, plan *chain.ResumePlan) (string, error) {
	cp := plan.Checkpoint
	switch plan.EntryStep {
	case store.ChainStepFix, store.ChainStepDesignFix:
		return s.store.ChainReworkComment(ctx, src.Run.ID, cp.Seq)
	case store.ChainStepReview:
		if p := plan.PriorReview; p != nil && p.ApprovalState == store.ChainApprovalRejected {
			return s.store.ChainReworkComment(ctx, p.RunID, p.Seq)
		}
	case store.ChainStepDesignReview:
		if cp.Step == store.ChainStepDesignReview {
			return s.store.ChainReworkComment(ctx, src.Run.ID, cp.Seq)
		}
		if cp.Step == store.ChainStepDesignFix {
			return s.store.ChainDesignReworkComment(ctx, cp)
		}
	}
	return "", nil
}

func (s *Server) writePlanError(w http.ResponseWriter, err error) {
	var re *chain.ResumeError
	if errors.As(err, &re) {
		writeResumeError(w, re.Status, re.Code, re.Message, re.Details)
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

// verifyWorkdirGit returns the workdir HEAD after checking git state (§3.1).
func (s *Server) verifyWorkdirGit(ctx context.Context, w http.ResponseWriter, fa adapter.FileAccess) (string, bool) {
	res, err := fa.RunCommand(ctx, "git rev-parse --verify HEAD")
	if err != nil {
		writeResumeError(w, http.StatusServiceUnavailable, "host_unavailable", err.Error(), nil)
		return "", false
	}
	head := strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 || !resumeHeadRe.MatchString(head) {
		writeResumeError(w, http.StatusConflict, "git_state_invalid", "git rev-parse --verify HEAD did not return a commit SHA", nil)
		return "", false
	}
	// .qf-chain (chain files) and .fleet (the runtime's per-job files) are written into
	// every workdir by the fleet itself.
	res, err = fa.RunCommand(ctx, "git status --porcelain -- ':(exclude).qf-chain' ':(exclude).fleet'")
	if err != nil {
		writeResumeError(w, http.StatusServiceUnavailable, "host_unavailable", err.Error(), nil)
		return "", false
	}
	if res.ExitCode != 0 {
		writeResumeError(w, http.StatusConflict, "git_state_invalid", "git status failed in the workdir", nil)
		return "", false
	}
	if strings.TrimSpace(res.Stdout) != "" {
		writeResumeError(w, http.StatusConflict, "workdir_dirty", "the workdir has uncommitted changes outside .qf-chain and .fleet", nil)
		return "", false
	}
	return head, true
}

// verifyPullRequest re-reads the PR from GitHub and compares it with the frozen target,
// the workdir HEAD and (fix) the reviewed commit (§3.2).
func (s *Server) verifyPullRequest(ctx context.Context, w http.ResponseWriter, src *store.ChainResumeSource, def *chain.Definition,
	plan *chain.ResumePlan, req ChainResumeRequest, workdirHead string) (chain.PRState, bool) {
	if s.prReader == nil {
		writeResumeError(w, http.StatusServiceUnavailable, "github_unavailable", "GitHub access is not configured", nil)
		return chain.PRState{}, false
	}
	pr, err := s.prReader.ReadPR(ctx, def.PublishRepo, src.Target.PR)
	if err != nil {
		writeResumeError(w, http.StatusServiceUnavailable, "github_unavailable", err.Error(), nil)
		return chain.PRState{}, false
	}
	switch {
	case pr.RepoID != src.Run.PublishRepoID || pr.Number != src.Target.PR:
		writeResumeError(w, http.StatusConflict, "publish_target_mismatch", "the pull request does not match the frozen publish target", nil)
	case pr.State != "OPEN":
		writeResumeError(w, http.StatusConflict, "pr_not_open", fmt.Sprintf("pull request is %s", pr.State), nil)
	case !pr.Draft:
		writeResumeError(w, http.StatusConflict, "pr_already_ready", "pull request is already ready for review", nil)
	case !resumeHeadRe.MatchString(pr.Head):
		writeResumeError(w, http.StatusServiceUnavailable, "github_unavailable", "GitHub returned an invalid head SHA", nil)
	case pr.Head != workdirHead:
		writeResumeError(w, http.StatusConflict, "head_sha_workdir_mismatch", "the workdir HEAD differs from the pull request head", map[string]any{
			"workdir_head_sha": workdirHead, "pr_head_sha": pr.Head})
	default:
		if plan.EntryStep == store.ChainStepFix && pr.Head != plan.ReviewedCommit {
			if req.OnStaleCheckpoint == chain.OnStaleReverify {
				if err := plan.Reverify(store.ChainStepReview); err != nil {
					s.writePlanError(w, err)
					return chain.PRState{}, false
				}
				return pr, true
			}
			writeResumeError(w, http.StatusConflict, "head_sha_changed", "the pull request head moved after the review", map[string]any{
				"expected_sha": plan.ReviewedCommit, "observed_sha": pr.Head, "recommended_entry_step": store.ChainStepReview})
			return chain.PRState{}, false
		}
		return pr, true
	}
	return chain.PRState{}, false
}

type resumeFile struct {
	name string
	src  string
	data []byte
}

// collectResumeArtifacts reads the report files a resume reuses without following links.
// A report is reused only when its bytes match the digest recorded when the checkpoint job
// completed; an optional report without a matching digest is left out.
func (s *Server) collectResumeArtifacts(ctx context.Context, w http.ResponseWriter, fa adapter.FileAccess, src *store.ChainResumeSource,
	plan *chain.ResumePlan, req ChainResumeRequest) ([]resumeFile, bool) {
	nf, ok := fa.(adapter.NoFollowReader)
	if !ok {
		writeResumeError(w, http.StatusServiceUnavailable, "host_unavailable", "the host cannot read files without following links", nil)
		return nil, false
	}
	for attempt := 0; attempt < 2; attempt++ {
		var out []resumeFile
		fallback := ""
		for _, a := range plan.Artifacts {
			path := chain.ReportPath(src.Run.ID, a.Name)
			rd, err := nf.ReadFileNoFollow(ctx, path, chain.MaxReportBytes)
			if err != nil {
				writeResumeError(w, http.StatusServiceUnavailable, "host_unavailable", err.Error(), nil)
				return nil, false
			}
			if rd.Symlink || rd.Changed || rd.TooLarge || (rd.Exists && !rd.IsRegular) {
				writeResumeError(w, http.StatusConflict, "artifact_invalid", fmt.Sprintf("%s is a link, a directory, changed while read or too large", path), map[string]any{"path": path})
				return nil, false
			}
			code, problem := "", ""
			evidence, recorded := plan.Evidence(a.Name)
			sum := sha256.Sum256(rd.Data)
			switch {
			case !rd.Exists || len(rd.Data) == 0:
				code, problem = "artifact_missing", "is missing or empty"
			case !recorded:
				code, problem = "artifact_unverified", "has no digest from the completed checkpoint"
			case evidence.SHA256 != hex.EncodeToString(sum[:]):
				code, problem = "artifact_changed", "differs from the completed checkpoint"
			default:
				out = append(out, resumeFile{name: a.Name, src: path, data: rd.Data})
				continue
			}
			if !a.Required {
				continue
			}
			if a.FallbackEntry != "" && req.OnStaleCheckpoint == chain.OnStaleReverify {
				fallback = a.FallbackEntry
				break
			}
			details := map[string]any{"path": path}
			if a.FallbackEntry != "" {
				details["recommended_entry_step"] = a.FallbackEntry
			}
			writeResumeError(w, http.StatusConflict, code, path+" "+problem, details)
			return nil, false
		}
		if fallback == "" {
			return out, true
		}
		if err := plan.Reverify(fallback); err != nil {
			s.writePlanError(w, err)
			return nil, false
		}
	}
	writeResumeError(w, http.StatusConflict, "artifact_missing", "required report files are missing", nil)
	return nil, false
}

func (s *Server) writeResumeArtifacts(ctx context.Context, w http.ResponseWriter, fa adapter.FileAccess, runID string, files []resumeFile) ([]store.ChainResumeArtifact, bool) {
	out := []store.ChainResumeArtifact{}
	if len(files) == 0 {
		return out, true
	}
	nw, ok := fa.(adapter.NoFollowWriter)
	if !ok {
		writeResumeError(w, http.StatusServiceUnavailable, "host_unavailable", "the host cannot write files without following links", nil)
		return nil, false
	}
	for _, f := range files {
		dest := chain.ReportPath(runID, f.name)
		if err := nw.WriteFileNoFollow(ctx, dest, f.data); err != nil {
			s.removeResumeDir(fa, runID)
			code, status := "host_unavailable", http.StatusServiceUnavailable
			if errors.Is(err, adapter.ErrWriteRefused) {
				code, status = "artifact_invalid", http.StatusConflict
			}
			writeResumeError(w, status, code, err.Error(), map[string]any{"path": dest})
			return nil, false
		}
		sum := sha256.Sum256(f.data)
		out = append(out, store.ChainResumeArtifact{SourcePath: f.src, DestPath: dest, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(f.data))})
	}
	return out, true
}

// removeResumeDir best-effort removes .qf-chain/<run_id>/ of a resume that did not commit.
func (s *Server) removeResumeDir(fa adapter.FileAccess, runID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !uuidRe.MatchString(runID) {
		return
	}
	_, _ = fa.RunCommand(ctx, "rm -rf -- '.qf-chain/"+runID+"'")
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
