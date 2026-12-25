package chain

import (
	"fmt"
	"strconv"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Resume planning (Issue #104, docs/22 §15). PlanResumeCheckpoint is a pure function of
// the stored evidence of a stopped run: it performs no I/O and never trusts anything
// that a worker host or GitHub must confirm; the API verifies those before it commits.

// Stale checkpoint policies of a resume request.
const (
	OnStaleReject   = "reject"
	OnStaleReverify = "reverify"
)

// Entry reasons recorded in chain_resume_provenance.entry_reason.
const (
	EntryReasonDefault          = "default"
	EntryReasonOperatorOverride = "operator_override"
	EntryReasonFallbackReverify = "fallback_reverify"
)

// ResumeRequest is the normalized body of POST /chains/{id}/resume.
type ResumeRequest struct {
	EntryStep string
	OnStale   string
	MaxRounds int
}

// ResumeError is a rejected resume (HTTP status, stable code, optional details).
type ResumeError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (e *ResumeError) Error() string { return e.Code + ": " + e.Message }

func resumeErr(status int, code, format string, args ...any) *ResumeError {
	return &ResumeError{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// ResumeArtifact is one report file under .qf-chain/<source_run_id>/ a resume reuses.
type ResumeArtifact struct {
	// Name is the file name below .qf-chain/<run_id>/.
	Name     string
	Required bool
	// FallbackEntry is the earlier entry step that regenerates the file when it is
	// missing and on_stale_checkpoint is "reverify" ("" = never falls back).
	FallbackEntry string
}

// ResumePlan is the outcome of PlanResumeCheckpoint.
type ResumePlan struct {
	SourceRun  *store.ChainRun
	StopStep   *store.ChainStep
	StopReason string
	// Checkpoint is the last verified, completed step the resume builds on.
	Checkpoint    *store.ChainStep
	CheckpointJob *store.Job
	DefaultEntry  string
	EntryStep     string
	EntryReason   string
	InitialRound  int
	MaxRounds     int
	MaxSteps      int
	// NeedsCode is true for review and fix (they need the PR and the workdir HEAD).
	NeedsCode bool
	// ReviewOf is the completed job a review / design_review step reviews.
	ReviewOf *store.Job
	// SourceReviewRound and ReviewedCommit are set for fix.
	SourceReviewRound int
	ReviewedCommit    string
	// PriorReview is the latest changes_needed review of the source lineage (review and
	// fix only). The new run's first review must not reverse it on the same commit.
	PriorReview *store.ChainArtifact
	Artifacts   []ResumeArtifact
	// Backward lists the earlier entry steps an operator may choose.
	Backward []string

	def *Definition
	src *store.ChainResumeSource
}

var resumeAllowedReasons = map[string]bool{
	store.ChainStopStepFailed:          true,
	store.ChainStopVerdictUnavailable:  true,
	"publish_target_unavailable":       true,
	store.ChainStopReleaseFailed:       true,
	store.ChainStopAdmissionRejected:   true,
	store.ChainStopStepCancelled:       true,
	store.ChainStopStaleTarget:         true,
	store.ChainStopWorkdirRepoMismatch: true,
	store.ChainStopMaxRoundsExceeded:   true,
	store.ChainStopFixNoChange:         true,
	store.ChainStopNonConvergence:      true,
	"publish_precondition_failed":      true,
	"publish_target_changed":           true,
	store.ChainStopSecretDetected:      true,
	store.ChainStopSecretIncomplete:    true,
}

// Pre-intent publish details (runtime/chain_publish.go): the run stopped before any
// mutation was allowed. Anything else may have changed GitHub.
var resumePrePublishDetails = map[string]bool{
	"grant_unavailable": true, "github_auth_unavailable": true, "target_unavailable": true,
	"target_mismatch": true, "intent_unavailable": true,
	"pr_body_stale": true, "secret_scan_unavailable": true,
}

// resumeBackward returns the earlier entry steps allowed for a default entry step.
func resumeBackward(entry string) []string {
	switch entry {
	case store.ChainStepDesignFix, store.ChainStepImplement:
		return []string{store.ChainStepDesignReview}
	case store.ChainStepFix:
		return []string{store.ChainStepReview}
	}
	return nil
}

// PlanResumeCheckpoint decides whether src may be resumed and from where.
func PlanResumeCheckpoint(src *store.ChainResumeSource, def *Definition, req ResumeRequest) (*ResumePlan, error) {
	run := src.Run
	if run.Status != store.ChainRunStopped {
		return nil, resumeErr(409, "source_not_stopped", "chain run is %s; only a stopped run can be resumed", run.Status)
	}
	if run.DefinitionVersion != 2 {
		return nil, resumeErr(409, "unsupported_definition_version", "only definition_version 2 runs can be resumed")
	}
	if src.ClaimedJobs > 0 {
		return nil, resumeErr(409, "source_job_still_running", "%d job(s) of the run are still running", src.ClaimedJobs)
	}
	if src.Snapshot != nil {
		if problem := src.Snapshot.OwnershipProblem(); problem != "" {
			return nil, resumeErr(409, "stop_reason_not_resumable", "the stopped run is inconsistent: %s", problem)
		}
	}
	if req.OnStale != "" && req.OnStale != OnStaleReject && req.OnStale != OnStaleReverify {
		return nil, resumeErr(400, "invalid_request", "on_stale_checkpoint must be %q or %q", OnStaleReject, OnStaleReverify)
	}
	switch req.EntryStep {
	case "", store.ChainStepDesignReview, store.ChainStepDesignFix, store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix:
	case store.ChainStepPublish:
		return nil, resumeErr(409, "publish_resume_disallowed", "publish is never resumed directly; resume from review")
	default:
		return nil, resumeErr(400, "invalid_entry_step", "unknown entry_step %q", req.EntryStep)
	}
	if !resumeAllowedReasons[run.StopReason] {
		return nil, resumeErr(409, "stop_reason_not_resumable", "stop_reason %q cannot be resumed", run.StopReason)
	}

	steps := map[int]*store.ChainStep{}
	for _, st := range src.Steps {
		steps[st.Seq] = st
	}
	stop := steps[run.CurrentSeq]
	if stop == nil {
		return nil, resumeErr(409, "no_reusable_checkpoint", "chain_steps(seq=%d) does not exist", run.CurrentSeq)
	}
	p := &ResumePlan{SourceRun: run, StopStep: stop, StopReason: run.StopReason, def: def, src: src}
	p.MaxRounds = run.MaxRounds
	if req.MaxRounds > 0 {
		p.MaxRounds = req.MaxRounds
	}

	var (
		cp    *store.ChainStep
		entry string
	)
	jobDone := func(st *store.ChainStep) bool {
		if st == nil || st.JobID == nil {
			return false
		}
		j := src.Jobs[*st.JobID]
		return j != nil && j.Status == store.StatusDone
	}
	switch run.StopReason {
	case store.ChainStopMaxRoundsExceeded:
		a := p.artifact(stop)
		if !jobDone(stop) || a == nil || a.Status != store.ChainArtifactCaptured || a.EffectiveVerdict() != store.ChainBranchChangesNeeded {
			return nil, resumeErr(409, "stop_reason_not_resumable", "max_rounds_exceeded without a captured changes_needed verdict")
		}
		switch stop.Step {
		case store.ChainStepDesignReview:
			cp, entry = stop, store.ChainStepDesignFix
		case store.ChainStepReview:
			cp, entry = stop, store.ChainStepFix
		default:
			return nil, resumeErr(409, "stop_reason_not_resumable", "max_rounds_exceeded at step %s", stop.Step)
		}
	case store.ChainStopAdmissionRejected:
		if !jobDone(stop) {
			return nil, resumeErr(409, "stop_reason_not_resumable", "admission_rejected but step %d is not complete", stop.Seq)
		}
		a := p.artifact(stop)
		switch stop.Step {
		case store.ChainStepDesign, store.ChainStepDesignFix:
			entry = store.ChainStepDesignReview
		case store.ChainStepDesignReview:
			switch {
			case a != nil && a.Status == store.ChainArtifactCaptured && a.EffectiveVerdict() == store.ChainBranchApproved:
				entry = store.ChainStepImplement
			case a != nil && a.Status == store.ChainArtifactCaptured && a.EffectiveVerdict() == store.ChainBranchChangesNeeded:
				entry = store.ChainStepDesignFix
			}
		case store.ChainStepImplement, store.ChainStepFix, store.ChainStepResolve:
			entry = store.ChainStepReview
		case store.ChainStepReview:
			if a != nil && a.Status == store.ChainArtifactCaptured && a.EffectiveVerdict() == store.ChainBranchChangesNeeded {
				entry = store.ChainStepFix
			}
		}
		if entry == "" {
			return nil, resumeErr(409, "stop_reason_not_resumable", "admission_rejected after step %s has no resumable next step", stop.Step)
		}
		cp = stop
	case store.ChainStopNonConvergence:
		// A review stop (unresolved_streak) continues with its fix. A fix stop
		// (tree_repeat) moved the head, so the completed fix itself is reviewed again.
		a := p.artifact(stop)
		switch {
		case stop.Step == store.ChainStepReview && jobDone(stop) && a != nil && a.Status == store.ChainArtifactCaptured && a.EffectiveVerdict() == store.ChainBranchChangesNeeded:
			cp, entry = stop, store.ChainStepFix
		case stop.Step == store.ChainStepFix && jobDone(stop):
			cp, entry = stop, store.ChainStepReview
		default:
			return nil, resumeErr(409, "stop_reason_not_resumable", "non_convergence without a completed review or fix step")
		}
	case store.ChainStopFixNoChange:
		if stop.Step != store.ChainStepFix || !jobDone(stop) {
			return nil, resumeErr(409, "stop_reason_not_resumable", "fix_no_change without a completed fix step")
		}
		cp, entry = steps[stop.Seq-1], store.ChainStepFix
		if cp == nil {
			// The review this fix answered belongs to the run this one was resumed from.
			e := resumeErr(409, "no_reusable_checkpoint", "step %d (%s) is the first step; there is no completed step to reuse", stop.Seq, stop.Step)
			if prior := src.PriorReview; prior != nil && prior.RunID != "" {
				e.Details = map[string]any{"checkpoint_run_id": prior.RunID,
					"hint": "retry the resume from run " + prior.RunID}
			}
			return nil, e
		}
	default:
		// The stopped step itself did not produce a usable result; resume at it, on top of
		// the step before it.
		switch stop.Step {
		case store.ChainStepDesignReview, store.ChainStepDesignFix, store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix:
			entry = stop.Step
		case store.ChainStepPublish:
			// A secret stop (docs/28) happens before intent; its detail is free text.
			secretStop := store.SecretStopReason(run.StopReason)
			if run.StopReason != "publish_precondition_failed" && run.StopReason != "publish_target_changed" && !secretStop {
				return nil, resumeErr(409, "stop_reason_not_resumable", "stop_reason %q at publish cannot be resumed", run.StopReason)
			}
			pub := src.Publish
			if pub == nil || pub.PRNode != "" || pub.State == "mutation_intent" || pub.State == "reconciling" || pub.State == "completed" ||
				(!secretStop && !resumePrePublishDetails[pub.Detail]) {
				return nil, resumeErr(409, "publish_mutation_reached", "the publish step may have reached GitHub; it cannot be resumed")
			}
			entry = store.ChainStepReview
		default:
			return nil, resumeErr(409, "no_reusable_checkpoint", "step %s has no earlier completed step to resume from", stop.Step)
		}
		if run.StopReason == "publish_target_unavailable" && stop.Step != store.ChainStepImplement {
			return nil, resumeErr(409, "stop_reason_not_resumable", "publish_target_unavailable at step %s", stop.Step)
		}
		cp = steps[stop.Seq-1]
		// publish follows a review: the checkpoint is the implement / fix that was
		// reviewed. A resumed run that started at that review has none.
		if stop.Step == store.ChainStepPublish && steps[stop.Seq-2] != nil {
			cp = steps[stop.Seq-2]
		}
		if cp == nil {
			e := resumeErr(409, "no_reusable_checkpoint", "step %d (%s) is the first step; there is no completed step to reuse", stop.Seq, stop.Step)
			if run.ResumedFromRunID != "" {
				e.Details = map[string]any{"resumed_from_run_id": run.ResumedFromRunID,
					"hint": "retry the resume from the original run " + run.ResumedFromRunID}
			}
			return nil, e
		}
	}
	p.Checkpoint = cp
	if cp.JobID != nil {
		p.CheckpointJob = src.Jobs[*cp.JobID]
	}
	p.DefaultEntry = entry
	if err := p.verifyCheckpoint(entry); err != nil {
		return nil, err
	}

	p.Backward = resumeBackward(entry)
	p.EntryReason = EntryReasonDefault
	chosen := entry
	if req.EntryStep != "" && req.EntryStep != entry {
		ok := false
		for _, b := range p.Backward {
			ok = ok || b == req.EntryStep
		}
		if !ok {
			return nil, resumeErr(409, "entry_step_not_allowed", "entry_step %q is not allowed; default is %q, allowed earlier steps: %v", req.EntryStep, entry, p.Backward)
		}
		chosen = req.EntryStep
		p.EntryReason = EntryReasonOperatorOverride
	}
	if err := p.derive(chosen); err != nil {
		return nil, err
	}
	return p, nil
}

// Reverify moves the plan back to the re-verifying step (on_stale_checkpoint=reverify).
func (p *ResumePlan) Reverify(entry string) error {
	ok := false
	for _, b := range p.Backward {
		ok = ok || b == entry
	}
	if !ok {
		return resumeErr(409, "entry_step_not_allowed", "no earlier step %q to fall back to", entry)
	}
	p.EntryReason = EntryReasonFallbackReverify
	return p.derive(entry)
}

func (p *ResumePlan) artifact(st *store.ChainStep) *store.ChainArtifact {
	if st == nil || st.JobID == nil {
		return nil
	}
	return p.src.Artifacts[*st.JobID]
}

func (p *ResumePlan) jobOfSeq(seq int) *store.Job {
	for _, st := range p.src.Steps {
		if st.Seq == seq && st.JobID != nil {
			return p.src.Jobs[*st.JobID]
		}
	}
	return nil
}

// verifyCheckpoint checks the DB evidence of the checkpoint for the default entry step.
func (p *ResumePlan) verifyCheckpoint(entry string) error {
	cp := p.Checkpoint
	bad := func(format string, args ...any) error {
		return resumeErr(409, "checkpoint_unverified", "checkpoint step %d (%s): %s", cp.Seq, cp.Step, fmt.Sprintf(format, args...))
	}
	if cp.Kind == store.ChainKindPublish || p.CheckpointJob == nil || p.CheckpointJob.Status != store.StatusDone {
		return bad("job is not complete")
	}
	art := p.artifact(cp)
	captured := func(verdict string) error {
		if art == nil || art.Status != store.ChainArtifactCaptured || art.RunID != p.SourceRun.ID || art.Seq != cp.Seq {
			return bad("no captured verdict")
		}
		if art.EffectiveVerdict() != verdict {
			return bad("verdict is %q, expected %q", art.EffectiveVerdict(), verdict)
		}
		return nil
	}
	target := func() error {
		t := p.src.Target
		if t == nil || t.Status != store.ChainArtifactCaptured || t.PR <= 0 {
			return bad("no captured publish target")
		}
		if cp.Step == store.ChainStepImplement && (t.Seq != cp.Seq || t.JobID != p.CheckpointJob.ID) {
			return bad("publish target belongs to another step")
		}
		return nil
	}
	switch entry {
	case store.ChainStepDesignReview:
		if cp.Step != store.ChainStepDesign && cp.Step != store.ChainStepDesignFix {
			return bad("expected design or design_fix")
		}
	case store.ChainStepDesignFix:
		if cp.Step != store.ChainStepDesignReview {
			return bad("expected design_review")
		}
		return captured(store.ChainBranchChangesNeeded)
	case store.ChainStepImplement:
		if cp.Step != store.ChainStepDesignReview {
			return bad("expected design_review")
		}
		if err := captured(store.ChainBranchApproved); err != nil {
			return err
		}
		if p.def.Steps.DesignApproval != nil && art.ApprovalState != store.ChainApprovalApproved {
			return bad("the design has no human approval")
		}
	case store.ChainStepReview:
		firstReview := cp.Step == store.ChainStepReview && p.StopStep.Step == store.ChainStepPublish
		if cp.Step != store.ChainStepImplement && cp.Step != store.ChainStepFix && cp.Step != store.ChainStepResolve && !firstReview {
			return bad("expected implement or fix")
		}
		return target()
	case store.ChainStepFix:
		if cp.Step != store.ChainStepReview {
			return bad("expected review")
		}
		if err := captured(store.ChainBranchChangesNeeded); err != nil {
			return err
		}
		if !commitRe.MatchString(art.ReviewedCommit) {
			return bad("reviewed_commit is not a full SHA")
		}
		if art.Repo != p.def.PublishRepo || p.src.Target == nil || art.PR != p.src.Target.PR {
			return bad("verdict does not match the frozen publish target")
		}
		return target()
	}
	return nil
}

// derive fills the entry-dependent fields (round, budget, reviewed job, report files).
func (p *ResumePlan) derive(entry string) error {
	p.EntryStep = entry
	p.NeedsCode = entry == store.ChainStepReview || entry == store.ChainStepFix
	p.ReviewOf, p.ReviewedCommit, p.SourceReviewRound, p.Artifacts = nil, "", 0, nil
	p.PriorReview = nil
	if p.NeedsCode {
		p.PriorReview = p.priorReview()
	}
	m := p.MaxRounds
	cp := p.Checkpoint
	switch entry {
	case store.ChainStepDesignReview:
		p.InitialRound = 0
		p.MaxSteps = 2*m + 2
		if p.def.Steps.DesignFix != nil {
			p.MaxSteps = 4 * m
		}
		p.Artifacts = []ResumeArtifact{{Name: "design.md", Required: true}}
		if cp.Step == store.ChainStepDesignReview { // moved back from design_fix / implement
			p.ReviewOf = p.parentJob(cp)
		} else {
			p.ReviewOf = p.CheckpointJob
		}
		if p.ReviewOf == nil {
			return resumeErr(409, "lineage_source_unknown", "the job reviewed by design_review is unknown")
		}
	case store.ChainStepDesignFix:
		p.InitialRound = 0
		p.MaxSteps = 4*m + 1
		p.Artifacts = []ResumeArtifact{{Name: "design.md", Required: true},
			{Name: "design-review.md", Required: true, FallbackEntry: store.ChainStepDesignReview}}
	case store.ChainStepImplement:
		p.InitialRound = 0
		p.MaxSteps = 2*m + 1
		p.Artifacts = []ResumeArtifact{{Name: "design.md", Required: true},
			{Name: "design-review.md", Required: true, FallbackEntry: store.ChainStepDesignReview}}
	case store.ChainStepReview:
		p.InitialRound = 1
		p.MaxSteps = 2 * m
		p.Artifacts = []ResumeArtifact{{Name: "design.md"}, {Name: "design-review.md"}}
		if cp.Step == store.ChainStepResolve {
			p.Artifacts = append(p.Artifacts, ResumeArtifact{Name: ResolveReportName})
		}
		if cp.Step == store.ChainStepReview { // moved back from fix
			p.ReviewOf = p.parentJob(cp)
		} else {
			p.ReviewOf = p.CheckpointJob
		}
		if p.ReviewOf == nil {
			return resumeErr(409, "lineage_source_unknown", "the job reviewed by review is unknown")
		}
	case store.ChainStepFix:
		p.InitialRound = 1
		p.MaxSteps = 2*m + 1
		p.SourceReviewRound = cp.Round
		if a := p.artifact(cp); a != nil {
			p.ReviewedCommit = a.ReviewedCommit
		}
		p.Artifacts = []ResumeArtifact{
			{Name: strconv.Itoa(cp.Round) + "-review.md", Required: true, FallbackEntry: store.ChainStepReview},
			{Name: "design.md"}, {Name: "design-review.md"},
		}
	default:
		return resumeErr(400, "invalid_entry_step", "unsupported entry_step %q", entry)
	}
	return nil
}

func (p *ResumePlan) priorReview() *store.ChainArtifact {
	for i := len(p.src.Steps) - 1; i >= 0; i-- {
		st := p.src.Steps[i]
		if st.Step != store.ChainStepReview {
			continue
		}
		a := p.artifact(st)
		if a != nil && a.Status == store.ChainArtifactCaptured && a.EffectiveVerdict() == store.ChainBranchChangesNeeded &&
			a.RunID == p.SourceRun.ID && a.Seq == st.Seq && a.Repo == p.def.PublishRepo && commitRe.MatchString(a.ReviewedCommit) {
			return a
		}
	}
	return p.src.PriorReview
}

// Evidence is the digest a report had when the checkpoint job completed.
func (p *ResumePlan) Evidence(name string) (store.ChainReportDigest, bool) {
	if p.CheckpointJob == nil {
		return store.ChainReportDigest{}, false
	}
	d, ok := p.src.Reports[p.CheckpointJob.ID][name]
	return d, ok
}

// parentJob is the job of the step a step was decided from (decided_from_seq).
func (p *ResumePlan) parentJob(st *store.ChainStep) *store.Job {
	if st.DecidedFromSeq == nil {
		if st.Seq == 1 { // the first step of an already resumed run
			return p.src.FirstReviewed
		}
		return nil
	}
	return p.jobOfSeq(*st.DecidedFromSeq)
}
