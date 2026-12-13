package runtime

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestDesignChainV2(t *testing.T) {
	for _, tc := range []struct {
		name, design, first, next, head, stop string
		wantPublish                           bool
		maxRounds, revisions                  int
		sameModelRevision, staleVerdict       bool
	}{
		{name: "approved after revision", maxRounds: 2, revisions: 1, design: "approved", first: "ok_to_merge", wantPublish: true},
		{name: "last round in both loops", maxRounds: 2, revisions: 1, design: "approved", first: "changes_needed", next: "ok_to_merge", head: strings.Repeat("b", 40), wantPublish: true},
		{name: "single round cap", maxRounds: 1, design: "changes_needed", stop: store.ChainStopMaxRoundsExceeded},
		{name: "three round cap", maxRounds: 3, revisions: 2, design: "changes_needed", stop: store.ChainStopMaxRoundsExceeded},
		{name: "revision on the reviewer model continues", maxRounds: 2, revisions: 1, sameModelRevision: true, design: "approved", first: "ok_to_merge", wantPublish: true},
		{name: "stale design verdict", maxRounds: 2, revisions: 1, design: "approved", staleVerdict: true, stop: store.ChainStopVerdictUnavailable},
		{name: "design rejected", design: "changes_needed", stop: store.ChainStopDesignChangesNeeded},
		{name: "design verdict missing", stop: store.ChainStopVerdictUnavailable},
		{name: "publish without fix", design: "approved", first: "ok_to_merge", wantPublish: true},
		{name: "publish changed head", design: "approved", first: "changes_needed", next: "ok_to_merge", head: strings.Repeat("b", 40), wantPublish: true},
		{name: "same head inherits changes", design: "approved", first: "changes_needed", next: "changes_needed", head: testCommit, stop: store.ChainStopMaxRoundsExceeded},
		{name: "same head cannot flip verdict", design: "approved", first: "changes_needed", next: "ok_to_merge", head: testCommit, stop: store.ChainStopVerdictUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChainEnv(t, "off")
			rounds := tc.maxRounds
			if rounds == 0 {
				rounds = 2
			}
			d := e.definition(tc.name, rounds, "codex")
			d.Version, d.PublishRepo, d.Start = 2, publishRepo, "design"
			d.ReuseVerdictOnSameHead = true
			d.Steps.Design = &chain.StepTemplate{Title: "design", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "design it"}
			d.Steps.DesignReview = &chain.StepTemplate{Title: "design review", Agent: "codex", Model: "gpt-6.2-astra", Instructions: "{{verdict.path}} {{verdict.nonce}} {{step.seq}}"}
			wantBudget := 2*rounds + 3
			if tc.maxRounds > 0 {
				d.Steps.DesignFix = &chain.StepTemplate{Title: "design fix", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "revise {{run.id}} at round {{round}}"}
				if tc.sameModelRevision {
					d.Steps.Design.Model, d.Steps.DesignFix.Model = "gpt-6.2-astra", "gpt-6.2-astra"
				}
				wantBudget = 4*rounds + 1
			}
			d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}} seq={{step.seq}}"
			d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}} previous={{prev_review.verdict}}:{{prev_review.reviewed_commit}}"
			d.Steps.Fix.Instructions += " round={{prev.round}} PR={{publish.repo}}#{{publish.pr}}"
			d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
			efforts := map[string]string{"design": "high", "design_review": "medium", "design_fix": "max", "implement": "xhigh", "review": "low", "fix": "ultra"}
			for name, effort := range efforts {
				if step := d.Step(name); step != nil {
					step.Effort = effort
				}
			}
			raw, _, err := d.CanonicalJSON()
			if err != nil {
				t.Fatal(err)
			}
			d, err = chain.ParseDefinition([]byte(raw), 10)
			if err != nil {
				t.Fatal(err)
			}
			r := e.createDefinedRun(d)
			if r.MaxSteps != wantBudget {
				t.Fatalf("max_steps = %d, want %d", r.MaxSteps, wantBudget)
			}
			sh := e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})})
			finish := func(job *store.Job) {
				t.Helper()
				if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
					t.Fatal(err)
				}
				e.finishWithShepherd(sh, job)
				e.sweep()
			}
			finish(e.claimCurrent(r.ID))
			review := func(st *store.ChainStep, verdict string) {
				t.Helper()
				j := e.claimCurrent(r.ID)
				if verdict != "" {
					writeVerdict(t, e.workdir, r.ID, j.ChainSeq, fmt.Sprintf(
						`{"schema":"qf.design-verdict/1","run_id":%q,"seq":%d,"nonce":%q,"verdict":%q}`, r.ID, st.Seq, st.VerdictNonce, verdict))
				}
				finish(j)
			}
			initial := e.snapshot(r.ID).Step
			if initial.Step != store.ChainStepDesignReview || initial.Round != 0 || initial.Seq != 2 || initial.VerdictNonce == "" {
				t.Fatalf("expected design review in round 0: %+v", initial)
			}
			st := initial
			for round := 1; round <= tc.revisions; round++ {
				review(st, "changes_needed")
				e.sweep()
				s := e.snapshot(r.ID)
				if s.Run.Status != store.ChainRunRunning || s.Step.Step != store.ChainStepDesignFix || s.Step.Round != round || s.Step.Seq != 2*round+1 {
					t.Fatalf("expected design revision in round %d: %+v, %+v", round, s.Run, s.Step)
				}
				fix := e.claimCurrent(r.ID)
				finish(fix)
				s = e.snapshot(r.ID)
				if s.Step.Step != store.ChainStepDesignReview || s.Step.Round != round || s.Step.Seq != 2*round+2 ||
					s.Step.VerdictNonce == "" || s.Step.VerdictNonce == st.VerdictNonce ||
					s.Job == nil || s.Job.ParentID == nil || *s.Job.ParentID != fix.ID {
					t.Fatalf("expected re-review with new nonce and revision parent: %+v, %+v", s.Step, s.Job)
				}
				st = s.Step
			}
			if tc.staleVerdict {
				review(initial, tc.design)
			} else {
				review(st, tc.design)
			}
			if tc.first != "" {
				s := e.snapshot(r.ID)
				seq := 3 + 2*tc.revisions
				if s.Step.Step != store.ChainStepImplement || s.Step.Seq != seq || s.Step.Round != 0 || !strings.Contains(s.Job.Instructions, fmt.Sprintf("seq=%d", seq)) {
					t.Fatalf("design did not advance to implementation at seq %d: %+v", seq, s.Step)
				}
				capturePublishTarget(e, r, 17)
				e.sweep()
				if s := e.snapshot(r.ID); s.Step.Step != store.ChainStepReview || s.Step.Round != 1 || s.Target == nil || s.Target.Seq != seq {
					t.Fatalf("expected implementation review round 1 and captured target at seq %d: %+v", seq, s)
				}
				capturePublishReview(e, r, 17, tc.first)
				e.sweep()
			}
			if tc.next != "" {
				s := e.snapshot(r.ID)
				if s.Step.Step != "fix" || !strings.Contains(s.Job.Instructions, "round=1 PR=owner/repo#17") {
					t.Fatalf("expected fix linked to previous round and PR: %+v", s.Step)
				}
				finish(e.claimCurrent(r.ID))
				s = e.snapshot(r.ID)
				if s.Step.Step != "review" || !strings.Contains(s.Job.Instructions, "previous=changes_needed:"+testCommit) {
					t.Fatalf("previous verdict missing from re-review: %+v", s.Step)
				}
				capturePublishReviewAt(e, r, 17, tc.next, tc.head)
				e.sweep()
			}
			s := e.snapshot(r.ID)
			if tc.maxRounds > 0 && tc.stop == store.ChainStopMaxRoundsExceeded {
				wantDetail := fmt.Sprintf("design review count %d reached max_rounds %d", rounds, rounds)
				if s.Run.StopDetail != wantDetail || len(e.steps(r.ID)) != 2*rounds {
					t.Fatalf("expected design stop at limit with no extra revision: %+v", s.Run)
				}
			}
			if tc.revisions > 0 && tc.next == "ok_to_merge" && s.Step.Seq != wantBudget {
				t.Fatalf("publish seq = %d, want final seq %d", s.Step.Seq, wantBudget)
			}
			for _, step := range e.steps(r.ID) {
				if step.JobID == nil {
					continue
				}
				job, err := e.st.GetJob(e.ctx, *step.JobID)
				if err != nil || job.Effort != efforts[step.Step] {
					t.Fatalf("%s seq %d: %+v %v", step.Step, step.Seq, job, err)
				}
			}
			f := &githubPublishStub{
				Read: func(query int) string {
					return publishObservation("repo-node", s.Publish.ExpectedSHA, query == 1)
				},
				Mutate: func() (string, error) { return mutationSuccess, nil },
			}
			installGitHubStub(e, f, publishConfig(t))
			if tc.wantPublish {
				if s.Publish == nil || s.Step.JobID != nil || s.Step.HeldID != "" || s.OwnershipProblem() != "" {
					t.Fatalf("expected jobless publish step: %+v", s)
				}
				wantSHA := testCommit
				if tc.head != "" {
					wantSHA = tc.head
				}
				if s.Publish.ExpectedSHA != wantSHA {
					t.Fatalf("publish SHA = %q, want %q", s.Publish.ExpectedSHA, wantSHA)
				}
			} else if s.Publish != nil || s.Run.StopReason != tc.stop {
				t.Fatalf("expected stop %q without publish: %+v", tc.stop, s.Run)
			}
			if err := e.drv.publishOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
			if tc.wantPublish {
				if f.Mutations != 1 || e.run(r.ID).Status != store.ChainRunCompleted {
					t.Fatalf("expected one Ready mutation and completed chain, got %d mutations, run=%+v", f.Mutations, e.run(r.ID))
				}
			} else if f.Mutations != 0 || f.Queries != 0 {
				t.Fatalf("stopped chain called GitHub: %+v", f)
			}
		})
	}
}
