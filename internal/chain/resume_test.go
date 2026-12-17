package chain

import (
	"errors"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// resumeSource builds a stopped v2 run whose steps are all done jobs except the last one,
// which failed.
func resumeSource(steps ...string) (*store.ChainResumeSource, *Definition) {
	run := &store.ChainRun{ID: "run", Status: store.ChainRunStopped, DefinitionVersion: 2, StopReason: store.ChainStopStepFailed,
		CurrentSeq: len(steps), Round: 1, MaxRounds: 3}
	src := &store.ChainResumeSource{Run: run, Jobs: map[int64]*store.Job{}, Artifacts: map[int64]*store.ChainArtifact{}}
	for i, name := range steps {
		seq, id := i+1, int64(i+1)
		st := &store.ChainStep{RunID: "run", Seq: seq, Step: name, Round: 1, JobID: &id, Kind: "job"}
		if i > 0 {
			from := i
			st.DecidedFromSeq = &from
		}
		src.Steps = append(src.Steps, st)
		job := &store.Job{ID: id, Status: store.StatusDone}
		if seq == len(steps) {
			job.Status = store.StatusFailed
		}
		src.Jobs[id] = job
		if i == len(steps)-1 {
			continue
		}
		switch name {
		case store.ChainStepImplement:
			src.Target = &store.ChainPublishTarget{Seq: seq, JobID: id, Status: store.ChainArtifactCaptured, PR: 17}
		case store.ChainStepReview, store.ChainStepDesignReview:
			verdict := store.ChainBranchChangesNeeded
			if name == store.ChainStepDesignReview && steps[i+1] == store.ChainStepImplement {
				verdict = store.ChainBranchApproved
			}
			src.Artifacts[id] = &store.ChainArtifact{RunID: "run", Seq: seq, Status: store.ChainArtifactCaptured, Verdict: verdict,
				ReviewedCommit: "0123456789abcdef0123456789abcdef01234567", Repo: "owner/repo", PR: 17}
		}
	}
	return src, &Definition{PublishRepo: "owner/repo", Steps: Steps{DesignFix: &StepTemplate{}}}
}

func resumeCode(err error) string {
	var re *ResumeError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

func TestPlanResumeCheckpointSteps(t *testing.T) {
	const d, dr, df, im, rv, fx = "design", "design_review", "design_fix", "implement", "review", "fix"
	for _, tc := range []struct {
		steps           []string
		entry, backward string
		round, budget   int
	}{
		{[]string{d, dr}, dr, "", 0, 12},
		{[]string{d, dr, df}, df, dr, 0, 13},
		{[]string{d, dr, im}, im, dr, 0, 7},
		{[]string{im, rv}, rv, "", 1, 6},
		{[]string{im, rv, fx}, fx, rv, 1, 7},
	} {
		src, def := resumeSource(tc.steps...)
		p, err := PlanResumeCheckpoint(src, def, ResumeRequest{})
		if err != nil {
			t.Fatalf("%v: %v", tc.steps, err)
		}
		if p.EntryStep != tc.entry || p.InitialRound != tc.round || p.MaxSteps != tc.budget || p.Checkpoint.Seq != len(tc.steps)-1 {
			t.Fatalf("%v: entry=%s round=%d budget=%d checkpoint=%d", tc.steps, p.EntryStep, p.InitialRound, p.MaxSteps, p.Checkpoint.Seq)
		}
		if tc.backward == "" {
			continue
		}
		p, err = PlanResumeCheckpoint(src, def, ResumeRequest{EntryStep: tc.backward})
		if err != nil || p.EntryStep != tc.backward || p.EntryReason != EntryReasonOperatorOverride {
			t.Fatalf("%v backward: %+v %v", tc.steps, p, err)
		}
	}
}

func TestPlanResumeCheckpointRejects(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		modify     func(*store.ChainResumeSource, *ResumeRequest)
	}{
		{"running", "source_not_stopped", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Run.Status = store.ChainRunRunning }},
		{"completed", "source_not_stopped", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Run.Status = store.ChainRunCompleted }},
		{"cancelled", "source_not_stopped", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Run.Status = store.ChainRunCancelled }},
		{"v1", "unsupported_definition_version", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Run.DefinitionVersion = 1 }},
		{"claimed", "source_job_still_running", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.ClaimedJobs = 1 }},
		{"inconsistent", "stop_reason_not_resumable", func(s *store.ChainResumeSource, _ *ResumeRequest) {
			s.Run.StopReason = store.ChainStopInternalInconsistency
		}},
		{"budget", "stop_reason_not_resumable", func(s *store.ChainResumeSource, _ *ResumeRequest) {
			s.Run.StopReason = store.ChainStopStepBudgetExceeded
		}},
		{"design changes", "stop_reason_not_resumable", func(s *store.ChainResumeSource, _ *ResumeRequest) {
			s.Run.StopReason = store.ChainStopDesignChangesNeeded
		}},
		{"publish rejected", "stop_reason_not_resumable", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Run.StopReason = "publish_rejected" }},
		{"publish unknown", "stop_reason_not_resumable", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Run.StopReason = "publish_outcome_unknown" }},
		{"unknown reason", "stop_reason_not_resumable", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Run.StopReason = "new_reason" }},
		{"first step", "no_reusable_checkpoint", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Run.CurrentSeq = 1 }},
		{"no target", "checkpoint_unverified", func(s *store.ChainResumeSource, _ *ResumeRequest) { s.Target = nil }},
		{"publish entry", "publish_resume_disallowed", func(_ *store.ChainResumeSource, r *ResumeRequest) { r.EntryStep = "publish" }},
		{"skip forward", "entry_step_not_allowed", func(_ *store.ChainResumeSource, r *ResumeRequest) { r.EntryStep = "fix" }},
	} {
		src, def := resumeSource("implement", "review")
		var req ResumeRequest
		tc.modify(src, &req)
		if _, err := PlanResumeCheckpoint(src, def, req); resumeCode(err) != tc.code {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.code)
		}
	}
}

// A stopped publish step is resumable (from review) only before the mutation intent.
func TestPlanResumeCheckpointPublish(t *testing.T) {
	for _, tc := range []struct {
		reason, node, detail, code string
	}{
		{"publish_precondition_failed", "", "target_mismatch", ""},
		{"publish_precondition_failed", "pr-node", "target_mismatch", "publish_mutation_reached"},
		{"publish_target_changed", "pr-node", "postcheck_target_mismatch", "publish_mutation_reached"},
		{"publish_precondition_failed", "", "pr_body_stale", ""},
	} {
		src, def := resumeSource("implement", "review", "publish")
		src.Run.StopReason = tc.reason
		last := src.Steps[2]
		last.Kind, last.JobID = store.ChainKindPublish, nil
		src.Artifacts[2].Verdict = store.ChainBranchOKToMerge
		src.Publish = &store.ChainPublish{State: "stopped", PRNode: tc.node, Detail: tc.detail}
		p, err := PlanResumeCheckpoint(src, def, ResumeRequest{})
		if resumeCode(err) != tc.code || (tc.code == "" && (err != nil || p.EntryStep != "review")) {
			t.Errorf("%+v: %+v %v", tc, p, err)
		}
	}
}
