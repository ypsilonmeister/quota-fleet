package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// planNextStep prepares the next step write (or a stop override) for a ChainActionAdvance decision.
func (d *ChainDriver) planNextStep(ctx context.Context, snap *store.ChainSnapshot, planned store.ChainDecision) (*store.ChainStepWrite, *store.ChainDecision, error) {
	runID := snap.Run.ID
	def, err := chain.DecodeStored(snap.Run.DefinitionJSON)
	if err != nil {
		stop := store.ChainDecision{Action: store.ChainActionStop, StopReason: store.ChainStopInternalInconsistency, StopDetail: err.Error()}
		return nil, &stop, nil
	}
	if def.Version == 2 && planned.NextStep == store.ChainStepPublish {
		next := &store.ChainStepWrite{Publish: &store.ChainPublish{
			Repo: def.PublishRepo, RepoID: snap.Run.PublishRepoID, PR: snap.Target.PR,
			VerdictHash: snap.Artifact.RawSHA256, ExpectedSHA: snap.Artifact.ReviewedCommit,
		}}
		return next, nil, nil
	}
	in := chain.StepInput{
		Run:        snap.Run,
		Step:       planned.NextStep,
		Seq:        snap.Run.CurrentSeq + 1,
		Round:      planned.NextRound,
		PrevJobID:  snap.Job.ID,
		PrevRound:  snap.Step.Round,
		PrevReview: snap.PrevReview,
	}
	if planned.NextStep == store.ChainStepReview || planned.NextStep == store.ChainStepDesignReview {
		in.ReviewOf = snap.Job
	}
	if in.ApprovalComment, err = d.approvalComment(ctx, snap, planned.NextStep); err != nil {
		return nil, nil, err
	}
	if g := def.ConvergenceGuard; g != nil && planned.NextStep == store.ChainStepReview {
		in.PrevFindings = chain.PreviousFindings(runID, snap.ReviewHistory, g.UnresolvedStreak)
	}
	if snap.StateTarget != nil {
		in.StatePR = snap.StateTarget.PR
	}
	if snap.StateHead != nil {
		in.LatestHead = snap.StateHead.HeadSHA
	}
	if snap.Target != nil {
		in.PublishPR = snap.Target.PR
	}
	if snap.Artifact != nil && (planned.NextStep == store.ChainStepFix || planned.NextStep == store.ChainStepPublish) {
		in.ReviewedCommit = snap.Artifact.ReviewedCommit
	}
	alloc, err := d.store.ChainWorktree(ctx, snap.Run)
	if err != nil {
		return nil, nil, err
	}
	if alloc != nil {
		ws := chain.ResolveWorkspace(def, alloc)
		in.Workspace = &ws
	}
	adm := d.adm
	if d.withholdDefinition(ctx, def) {
		adm = adm.Withholding()
	}
	w, reject, err := chain.PlanStep(ctx, adm, def, in)
	if err != nil {
		return nil, nil, err
	}
	if reject != nil {
		reason := store.ChainStopAdmissionRejected
		if errors.Is(reject, chain.ErrPreconditionReference) {
			reason = store.ChainStopInternalInconsistency
		}
		stop := store.ChainDecision{Action: store.ChainActionStop, StopReason: reason,
			StopDetail: fmt.Sprintf("%s step: %v", planned.NextStep, reject)}
		return nil, &stop, nil
	}
	if err := d.inheritSession(ctx, runID, def, planned.NextStep, &w.Params); err != nil {
		return nil, nil, err
	}
	return &w, nil, nil
}

// approvalComment is the human rejection the next step works from: the one on the review
// a fix answers, also for the re-review after that fix.
func (d *ChainDriver) approvalComment(ctx context.Context, snap *store.ChainSnapshot, next string) (string, error) {
	var review *store.ChainArtifact
	switch next {
	case store.ChainStepFix, store.ChainStepDesignFix:
		review = snap.Artifact
	case store.ChainStepReview:
		review = snap.PrevReview
	case store.ChainStepDesignReview:
		if snap.Step.Step == store.ChainStepDesignFix {
			return d.store.ChainDesignReworkComment(ctx, snap.Step)
		}
	}
	if review == nil || review.ApprovalState != store.ChainApprovalRejected {
		return "", nil
	}
	return d.store.ChainReworkComment(ctx, review.RunID, review.Seq)
}

// inheritSession lets a fix step continue the session of the job it fixes (Issue #176), and
// a reviewer step the session of its own earlier round (Issue #207). The two sides never
// share a lineage. Only a session started with the same agent, host and model is taken over;
// a reviewer that had an earlier round records why it was not.
func (d *ChainDriver) inheritSession(ctx context.Context, runID string, def *chain.Definition, step string, p *store.CreateJobParams) error {
	reviewer := store.IsReviewerStepName(step)
	var lineage []string
	switch step {
	case store.ChainStepFix:
		lineage = []string{store.ChainStepImplement, store.ChainStepFix, store.ChainStepResolve}
	case store.ChainStepDesignFix:
		lineage = []string{store.ChainStepDesign, store.ChainStepDesignFix}
	case store.ChainStepReview, store.ChainStepDesignReview:
		if t := def.Step(step); t != nil && t.FreshSession {
			return nil
		}
		lineage = []string{step}
	default:
		return nil
	}
	prev, err := d.store.LatestChainLineageJob(ctx, runID, lineage...)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if reason := d.sessionMismatch(prev, p, reviewer); reason != "" {
		if reviewer {
			p.SessionFallback = reason
		}
		return nil
	}
	p.SessionID, p.SessionSource = prev.SessionID, store.SessionSourceInherited
	p.SessionEndpoint, p.SessionAccount = prev.SessionEndpoint, prev.SessionAccount
	return nil
}

// sessionMismatch names why the job p cannot continue the session of prev, or returns "".
func (d *ChainDriver) sessionMismatch(prev *store.Job, p *store.CreateJobParams, reviewer bool) string {
	switch {
	case prev.Agent != p.Agent:
		return sessionFallbackAgentMismatch
	case prev.Model != p.Model:
		return sessionFallbackModelMismatch
	case prev.Host != p.Host:
		return sessionFallbackHostMismatch
	case prev.SessionID == "" ||
		(prev.SessionSource != store.SessionSourceCaptured && prev.SessionSource != store.SessionSourceInherited):
		return sessionFallbackNoSession
	case p.Model != "" && prev.LaunchedModel != p.Model:
		return sessionFallbackLaunchedModelMismatch
	}
	var host config.HostConfig
	if d.config != nil {
		host = d.config.Hosts[p.Host]
	}
	driver, err := adapter.ResolveDriver(d.config, host, p.Agent)
	// A reviewer also needs the fresh fallback for a resume the CLI rejects.
	if err != nil || driver.Resume == "" || (reviewer && strings.TrimSpace(driver.ResumeRejectPrefix) == "") {
		return sessionFallbackResumeUnsupported
	}
	return ""
}
