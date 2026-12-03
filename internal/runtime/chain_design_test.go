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
	}{
		{name: "design rejected", design: "changes_needed", stop: store.ChainStopDesignChangesNeeded},
		{name: "design verdict missing", stop: store.ChainStopVerdictUnavailable},
		{name: "publish without fix", design: "approved", first: "ok_to_merge", wantPublish: true},
		{name: "publish changed head", design: "approved", first: "changes_needed", next: "ok_to_merge", head: strings.Repeat("b", 40), wantPublish: true},
		{name: "same head inherits changes", design: "approved", first: "changes_needed", next: "changes_needed", head: testCommit, stop: store.ChainStopMaxRoundsExceeded},
		{name: "same head cannot flip verdict", design: "approved", first: "changes_needed", next: "ok_to_merge", head: testCommit, stop: store.ChainStopVerdictUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChainEnv(t, "off")
			d := e.definition(tc.name, 2, "codex")
			d.Version, d.PublishRepo, d.Start = 2, publishRepo, "design"
			d.ReuseVerdictOnSameHead = true
			d.Steps.Design = &chain.StepTemplate{Title: "design", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "design it"}
			d.Steps.DesignReview = &chain.StepTemplate{Title: "design review", Agent: "codex", Model: "gpt-6.2-astra", Instructions: "{{verdict.path}} {{verdict.nonce}} {{step.seq}}"}
			d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}} seq={{step.seq}}"
			d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}} previous={{prev_review.verdict}}:{{prev_review.reviewed_commit}}"
			d.Steps.Fix.Instructions += " round={{prev.round}} PR={{publish.repo}}#{{publish.pr}}"
			d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
			raw, _, err := d.CanonicalJSON()
			if err != nil {
				t.Fatal(err)
			}
			d, err = chain.ParseDefinition([]byte(raw), 10)
			if err != nil {
				t.Fatal(err)
			}
			r := e.createDefinedRun(d)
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
			st := e.snapshot(r.ID).Step
			if st.Step != "design_review" || st.Round != 0 || st.Seq != 2 {
				t.Fatalf("expected design review in round 0: %+v", st)
			}
			j := e.claimCurrent(r.ID)
			if tc.design != "" {
				writeVerdict(t, e.workdir, r.ID, st.Seq, fmt.Sprintf(
					`{"schema":"qf.design-verdict/1","run_id":%q,"seq":%d,"nonce":%q,"verdict":%q}`, r.ID, st.Seq, st.VerdictNonce, tc.design))
			}
			finish(j)
			if tc.first != "" {
				s := e.snapshot(r.ID)
				if s.Step.Step != "implement" || s.Step.Seq != 3 || !strings.Contains(s.Job.Instructions, "seq=3") {
					t.Fatalf("design did not advance to implementation at seq 3: %+v", s.Step)
				}
				capturePublishTarget(e, r, 17)
				e.sweep()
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
