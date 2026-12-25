package chain

import (
	"fmt"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Decide is the branch function (docs/22 §6, rows R1–R12). It looks only at the snapshot
// (DB rows), never at worker files. The Driver calls it outside the transaction to plan
// admission, and AdvanceChain calls it again inside the transaction; for equal inputs it
// returns an equal Key().
//
// now and stallAfter only set Stalled on wait decisions (excluded from Key).
func Decide(s store.ChainSnapshot, now time.Time, stallAfter time.Duration) store.ChainDecision {
	run := s.Run
	if run == nil || run.Status != store.ChainRunRunning {
		return store.ChainDecision{Action: store.ChainActionWait}
	}
	stop := func(reason, detail string) store.ChainDecision {
		return store.ChainDecision{Action: store.ChainActionStop, StopReason: reason, StopDetail: detail}
	}
	wait := func() store.ChainDecision {
		d := store.ChainDecision{Action: store.ChainActionWait}
		if stallAfter > 0 && s.Step != nil && now.Sub(s.Step.CreatedAt) > stallAfter {
			d.Stalled = true
		}
		return d
	}

	// R12: missing step or entity.
	if s.Step == nil {
		return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("chain_steps(seq=%d) does not exist", run.CurrentSeq))
	}
	st := s.Step
	if st.Kind != store.ChainKindPublish && st.JobID == nil && st.HeldID == "" {
		return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("step %d has neither job_id nor held_id", st.Seq))
	}
	if s.JobMissing {
		return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("step %d references missing job #%d", st.Seq, *st.JobID))
	}
	if problem := s.OwnershipProblem(); problem != "" {
		return stop(store.ChainStopInternalInconsistency, problem) // R10/R12: ownership
	}

	if st.Kind == store.ChainKindPublish {
		return wait()
	}
	if st.JobID != nil {
		job := s.Job
		if job == nil {
			return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("step %d job could not be read", st.Seq))
		}
		switch job.Status {
		case store.StatusQueued, store.StatusClaimed, store.StatusWaiting, store.StatusDraft:
			return wait() // R1
		case store.StatusFailed:
			return stop(store.ChainStopStepFailed, fmt.Sprintf("%s job #%d failed: %s", st.Step, job.ID, truncate(job.LastError, 300))) // R6
		case store.StatusCancelled:
			if s.StaleCode != "" {
				return stop(s.StaleCode, fmt.Sprintf("%s job #%d was not launched: %s (%s)", st.Step, job.ID, s.StaleCode, s.StaleReason))
			}
			return stop(store.ChainStopStepCancelled, fmt.Sprintf("%s job #%d was cancelled", st.Step, job.ID)) // R7
		case store.StatusDone:
		default:
			return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("job #%d has unknown status %q", job.ID, job.Status))
		}
		return decideDone(s, now, stallAfter, stop, wait)
	}

	// Current step is a hold.
	if s.HeldMissing || s.Held == nil {
		return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("step %d references missing held job %s", st.Seq, st.HeldID))
	}
	h := s.Held
	switch h.Status {
	case store.HeldStatusHeld:
		if h.LastError != "" {
			return stop(store.ChainStopReleaseFailed, fmt.Sprintf("held %s could not be released: %s", h.ID, truncate(h.LastError, 300))) // R9
		}
		return wait() // R8
	case store.HeldStatusReleased:
		if h.ReleasedJobID == nil {
			return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("held %s is released without a job", h.ID))
		}
		return store.ChainDecision{Action: store.ChainActionLink, LinkJobID: *h.ReleasedJobID} // R10
	case store.HeldStatusCancelled:
		return stop(store.ChainStopStepCancelled, fmt.Sprintf("held %s was cancelled (%s)", h.ID, h.CancelReason)) // R11
	}
	return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("held %s has unknown status %q", h.ID, h.Status))
}

func decideDone(s store.ChainSnapshot, now time.Time, stallAfter time.Duration, stop func(string, string) store.ChainDecision, wait func() store.ChainDecision) store.ChainDecision {
	run, st := s.Run, s.Step
	advance := func(next string, round int, branch string) store.ChainDecision {
		if run.CurrentSeq+1 > run.MaxSteps {
			return stop(store.ChainStopStepBudgetExceeded, fmt.Sprintf("seq %d would exceed max_steps %d", run.CurrentSeq+1, run.MaxSteps))
		}
		return store.ChainDecision{Action: store.ChainActionAdvance, NextStep: next, NextRound: round, Branch: branch}
	}
	// approval holds back an accepting verdict until a person decides. A rejection takes
	// the changes_needed branch (rework).
	approval := func(gate string, pass func() store.ChainDecision, rework func(comment string) store.ChainDecision) store.ChainDecision {
		if !store.DeclaresApprovalGate(run.DefinitionJSON, gate) {
			return pass()
		}
		g := s.Approval
		if g == nil {
			return store.ChainDecision{Action: store.ChainActionRequestApproval, NextStep: gate}
		}
		if g.Gate != gate || g.Seq != st.Seq || g.VerdictHash != s.Artifact.RawSHA256 {
			return stop(store.ChainStopInternalInconsistency, "saved approval does not match the review verdict")
		}
		switch g.State {
		case store.ChainApprovalPending:
			return store.ChainDecision{Action: store.ChainActionWait, Stalled: stallAfter > 0 && now.Sub(g.RequestedAt) > stallAfter}
		case store.ChainApprovalApproved:
			return pass()
		case store.ChainApprovalRejected:
			return rework(fmt.Sprintf("; %s rejected by %s: %s", gate, g.DecidedBy, truncate(g.Comment, 1000)))
		}
		return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("approval at seq %d is %s", st.Seq, g.State))
	}
	// A v1 run with state_target keeps one PR: the one saved with its implement step.
	if run.DefinitionVersion != 2 && strings.Contains(run.DefinitionJSON, `"state_target"`) {
		d, err := DecodeStored(run.DefinitionJSON)
		if err != nil {
			return stop(store.ChainStopInternalInconsistency, err.Error())
		}
		t := s.StateTarget
		if d.StateTarget != nil && (t == nil || t.RunID != run.ID || t.Seq != 1 || t.PR <= 0 ||
			(st.Step == store.ChainStepImplement && t.JobID != s.Job.ID)) {
			return stop(store.ChainStopInternalInconsistency, "saved state target is missing or belongs to another step")
		}
	}
	if run.DefinitionVersion == 2 && (st.Step == store.ChainStepImplement || st.Step == store.ChainStepFix) && strings.Contains(run.DefinitionJSON, `"state_target"`) {
		d, err := DecodeStored(run.DefinitionJSON)
		if err != nil || (d.StateTarget != nil && (s.StateHead == nil || s.StateHead.Seq != st.Seq || s.StateHead.JobID != s.Job.ID || s.StateHead.Source != st.Step || !commitRe.MatchString(s.StateHead.HeadSHA))) {
			return stop(store.ChainStopInternalInconsistency, "saved state head is missing or belongs to another step")
		}
	}
	switch st.Step {
	case store.ChainStepResolve:
		if s.Target == nil || s.Target.Status != store.ChainArtifactCaptured {
			return stop("publish_target_unavailable", "the integration run has no inherited publish target")
		}
		return advance(store.ChainStepReview, 1, store.ChainBranchDone)
	case store.ChainStepDesign:
		return advance(store.ChainStepDesignReview, 0, store.ChainBranchDone)
	case store.ChainStepDesignFix:
		return advance(store.ChainStepDesignReview, st.Round, store.ChainBranchDone)
	case store.ChainStepDesignReview:
		a := s.Artifact
		if a == nil || a.Status != store.ChainArtifactCaptured || a.RunID != run.ID || a.Seq != st.Seq || a.JobID != s.Job.ID {
			return stop(store.ChainStopVerdictUnavailable, "design review did not capture a valid verdict")
		}
		designFix := func(branch, why string) store.ChainDecision {
			d, err := DecodeStored(run.DefinitionJSON)
			if err != nil {
				return stop(store.ChainStopInternalInconsistency, err.Error())
			}
			if d.Steps.DesignFix == nil {
				return stop(store.ChainStopDesignChangesNeeded, "design review requested changes")
			}
			reviewCount := st.Round + 1
			if reviewCount >= run.MaxRounds {
				return stop(store.ChainStopMaxRoundsExceeded, fmt.Sprintf("design review count %d reached max_rounds %d", reviewCount, run.MaxRounds)+why)
			}
			return advance(store.ChainStepDesignFix, reviewCount, branch)
		}
		switch a.Verdict {
		case store.ChainBranchApproved:
			return approval(store.ChainGateDesign,
				func() store.ChainDecision {
					return advance(store.ChainStepImplement, 0, store.ChainBranchApproved)
				},
				func(why string) store.ChainDecision { return designFix(store.ChainBranchApprovalRejected, why) })
		case store.ChainBranchChangesNeeded:
			return designFix(store.ChainBranchChangesNeeded, "")
		}
		return stop(store.ChainStopVerdictUnavailable, "unknown design verdict")

	case store.ChainStepImplement:
		if run.DefinitionVersion == 2 && (s.Target == nil || s.Target.Seq != st.Seq || s.Target.JobID != s.Job.ID || s.Target.Status != store.ChainArtifactCaptured) {
			return stop("publish_target_unavailable", "implement did not capture a valid PR number")
		}
		return advance(store.ChainStepReview, 1, store.ChainBranchDone) // R2
	case store.ChainStepFix:
		if run.DefinitionVersion == 2 {
			d, err := DecodeStored(run.DefinitionJSON)
			if err != nil {
				return stop(store.ChainStopInternalInconsistency, err.Error())
			}
			if p := UnchangedFixReview(s.PrevReview); d.StopOnUnchangedFix && p != nil {
				h := s.FixHead
				switch {
				case h == nil:
					return wait() // the Driver has not settled the head yet
				case h.Result == store.ChainFixUnchanged && h.ComparedCommit == p.ReviewedCommit && h.HeadSHA == p.ReviewedCommit:
					return stop(store.ChainStopFixNoChange, fmt.Sprintf("fix round %d made no change: head %s equals reviewed commit (%s)", st.Round, h.HeadSHA, h.Source))
				case h.Source == store.ChainFixHeadUnavailable && s.FixDeclared == store.ChainFixOutcomeNoChange:
					return stop(store.ChainStopFixNoChange, fmt.Sprintf("fix round %d made no change: head not verified, declared by the fix report", st.Round))
				}
			}
			if g := d.ConvergenceGuard; g != nil && d.StopOnUnchangedFix {
				h := s.FixHead
				if h == nil || (s.FixTree == nil && h.Result != store.ChainFixUnchanged) {
					return wait() // the Driver has not observed the tree yet
				}
				if s.FixTree != nil {
					check := treeRepeatCheck(s.FixTree, g.Mode)
					if check.Result == store.ChainCheckMatch && g.Mode == ConvergenceStop {
						dec := stop(store.ChainStopNonConvergence, treeRepeatDetail(st.Round, s.FixTree))
						dec.Checks = []store.ChainConvergenceCheck{check}
						return dec
					}
					dec := advance(store.ChainStepReview, run.Round, store.ChainBranchDone)
					dec.Checks = []store.ChainConvergenceCheck{check}
					return dec
				}
			}
		}
		return advance(store.ChainStepReview, run.Round, store.ChainBranchDone) // R2
	case store.ChainStepPublish:
		return store.ChainDecision{Action: store.ChainActionComplete} // R5
	case store.ChainStepReview:
		a := s.Artifact
		if a == nil {
			return stop(store.ChainStopVerdictUnavailable, "no verdict was captured for review job") // R4
		}
		if a.Status != store.ChainArtifactCaptured {
			return stop(store.ChainStopVerdictUnavailable, fmt.Sprintf("verdict %s: %s", a.Status, truncate(a.Reason, 300))) // R4
		}
		if a.RunID != run.ID || a.Seq != st.Seq {
			return stop(store.ChainStopVerdictUnavailable, "captured verdict belongs to another step") // R4
		}
		var guard *ConvergenceGuard
		if run.DefinitionVersion == 2 {
			d, err := DecodeStored(run.DefinitionJSON)
			if err == nil {
				guard = d.ConvergenceGuard
			}
			if err != nil || s.Target == nil || s.Target.Status != store.ChainArtifactCaptured || a.Repo != d.PublishRepo || a.PR != s.Target.PR {
				return stop(store.ChainStopVerdictUnavailable, "verdict does not match frozen publish target")
			}
			if d.StateTarget != nil && (s.StateHead == nil || s.StateHead.Seq >= st.Seq || a.JobID != s.Job.ID || a.ReviewedCommit != s.StateHead.HeadSHA) {
				return stop(store.ChainStopVerdictUnavailable, "reviewed_commit differs from the recorded head")
			}
			// Round 1 has a previous review only in a resumed run (carried from its source).
			if d.ReuseVerdictOnSameHead && (st.Round > 1 || s.PrevReview != nil) {
				p := s.PrevReview
				if p == nil || p.Repo != a.Repo || p.PR != a.PR || p.EffectiveVerdict() != store.ChainBranchChangesNeeded || !commitRe.MatchString(p.ReviewedCommit) {
					return stop(store.ChainStopVerdictUnavailable, "previous review verdict is unavailable")
				}
				if p.ReviewedCommit == a.ReviewedCommit && p.EffectiveVerdict() != a.Verdict {
					return stop(store.ChainStopVerdictUnavailable, "verdict changed for the same reviewed commit")
				}
			}

		}
		fix := func(branch, why string) store.ChainDecision {
			// convergence_guard judges the reviewer's verdicts. A human rejection of an
			// accepted review is never evaluated, so it cannot stop as non_convergence.
			var (
				checks []store.ChainConvergenceCheck
				streak StreakResult
			)
			evaluate := guard != nil && branch == store.ChainBranchChangesNeeded
			if evaluate {
				streak = EvaluateUnresolvedStreak(s.ReviewHistory, guard.UnresolvedStreak)
				checks = []store.ChainConvergenceCheck{streak.check(guard.Mode)}
			}
			var dec store.ChainDecision
			switch {
			case run.Round+1 > run.MaxRounds:
				dec = stop(store.ChainStopMaxRoundsExceeded, fmt.Sprintf("round %d reached max_rounds %d", run.Round, run.MaxRounds)+why) // R3
			case evaluate && guard.Mode == ConvergenceStop && streak.Match:
				dec = stop(store.ChainStopNonConvergence, streak.detail())
			default:
				dec = advance(store.ChainStepFix, run.Round+1, branch) // R3
			}
			dec.Checks = checks
			return dec
		}
		switch a.Verdict {
		case store.ChainBranchOKToMerge:
			return approval(store.ChainGatePublish,
				func() store.ChainDecision {
					return advance(store.ChainStepPublish, run.Round, store.ChainBranchOKToMerge) // R3
				},
				func(why string) store.ChainDecision { return fix(store.ChainBranchApprovalRejected, why) })
		case store.ChainBranchChangesNeeded:
			return fix(store.ChainBranchChangesNeeded, "")
		}
		return stop(store.ChainStopVerdictUnavailable, fmt.Sprintf("unknown verdict %q", a.Verdict)) // R4
	}
	return stop(store.ChainStopInternalInconsistency, fmt.Sprintf("unknown step %q", st.Step))
}

// UnchangedFixReview returns prev when it is a review a fix head can be compared with.
func UnchangedFixReview(prev *store.ChainArtifact) *store.ChainArtifact {
	if prev == nil || prev.EffectiveVerdict() != store.ChainBranchChangesNeeded || !commitRe.MatchString(prev.ReviewedCommit) {
		return nil
	}
	return prev
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
