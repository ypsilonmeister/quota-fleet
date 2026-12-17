package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func (e *stateEnv) v2StateDefinition(id string, reviewChecks bool) *chain.Definition {
	e.t.Helper()
	d := e.definition(id, 2, "codex")
	d.Version, d.PublishRepo, d.StopOnUnchangedFix = 2, publishRepo, true
	d.StateTarget = &chain.StateTarget{Repo: publishRepo, Branch: "fix/x"}
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
	d.Steps.Fix.Instructions += " {{publish_target.path}} {{publish_target.nonce}}"
	profile, err := os.ReadFile("../../scripts/chain_v2_state_template.json")
	if err != nil {
		e.t.Fatal(err)
	}
	profile = []byte(strings.NewReplacer("$repo", publishRepo, "$branch", "fix/x", "$base_sha", strings.Repeat("f", 40)).Replace(string(profile)))
	var checks map[string]struct {
		Checks statecheck.List `json:"state_checks"`
	}
	if err := json.Unmarshal(profile, &checks); err != nil {
		e.t.Fatal(err)
	}
	d.Steps.Implement.StateChecks = checks["implement"].Checks
	d.Steps.Fix.StateChecks = checks["fix"].Checks
	if reviewChecks {
		d.Steps.Review.StateChecks = checks["review"].Checks
	}
	raw, _, err := d.CanonicalJSON()
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := chain.ParseDefinition([]byte(raw), 10); err == nil {
		e.t.Fatal("disabled v2 profile accepted")
	}
	d, err = chain.ParseDefinition([]byte(raw), 10, true)
	if err != nil {
		e.t.Fatal(err)
	}
	e.cfg.StateChecks.V2Enabled = true
	e.cfg.StateChecks.Repositories[publishRepo] = e.cfg.StateChecks.Repositories["o/r"]
	grant := e.cfg.StateChecks.Repositories[publishRepo]
	grant.NodeID = "repo-node"
	e.cfg.StateChecks.Repositories[publishRepo] = grant
	return d
}

func (e *stateEnv) v2Observation(head string) {
	body := repoJSON(`"pullRequest":` + prJSON(17, true) + "," + refJSON)
	e.gh.set(200, nil, strings.NewReplacer(testCommit, head, "R_1", "repo-node").Replace(body))
}

func (e *stateEnv) v2Claim(runID string) *store.Job {
	e.t.Helper()
	job := e.claimCurrent(runID)
	if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
		e.t.Fatal(err)
	}
	job.LaunchedModel = job.Model
	return job
}

func (e *stateEnv) writeHeadReport(job *store.Job, pr int, head string) {
	e.t.Helper()
	step := e.snapshot(job.ChainRunID).Step
	raw := fmt.Sprintf(`{"schema":"qf.publish-target/2","run_id":%q,"seq":%d,"nonce":%q,"pr":%d,"head_sha":%q}`,
		job.ChainRunID, step.Seq, step.VerdictNonce, pr, head)
	path := filepath.Join(e.workdir, chain.PublishTargetPath(job.ChainRunID, step.Seq))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *stateEnv) v2Review(runID, verdict, head string) *store.Job {
	e.t.Helper()
	job := e.v2Claim(runID)
	step := e.snapshot(runID).Step
	raw := fmt.Sprintf(`{"schema":"qf.review-verdict/2","run_id":%q,"seq":%d,"nonce":%q,"repo":%q,"pr":17,"verdict":%q,"reviewed_commit":%q}`,
		runID, step.Seq, step.VerdictNonce, publishRepo, verdict, head)
	writeVerdict(e.t, e.workdir, runID, step.Seq, raw)
	return e.finish(job)
}

func TestChainV2StateHeadFlow(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reviewChecks bool
		staleVerdict string
	}{
		{"review checks and publish", true, ""},
		{"unchecked review and publish", false, ""},
		{"checked stale verdict", true, store.ChainBranchOKToMerge},
		{"unchecked stale approval", false, store.ChainBranchOKToMerge},
		{"unchecked stale changes at round limit", false, store.ChainBranchChangesNeeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newStateEnv(t)
			run := e.createDefinedRun(e.v2StateDefinition("v2-flow", tc.reviewChecks))
			implement := e.v2Claim(run.ID)
			e.writeHeadReport(implement, 17, testCommit)

			// A retry uses the frozen prepared artifact even if the file changes.
			e.gh.set(502, nil, "")
			if got := e.finish(implement); got.Status != store.StatusClaimed {
				t.Fatalf("implement retry: %+v", got)
			}
			e.writeHeadReport(implement, 18, testCommit)
			e.now = e.now.Add(5 * time.Second)
			e.v2Observation(testCommit)
			if got := e.finish(implement); got.Status != store.StatusDone {
				t.Fatalf("implement: %s %q", got.Status, got.LastError)
			}
			snap := e.snapshot(run.ID)
			if snap.Target == nil || snap.Target.PR != 17 || snap.StateHead == nil || snap.StateHead.HeadSHA != testCommit || snap.StateHead.RawSHA256 == "" {
				t.Fatalf("target=%+v head=%+v", snap.Target, snap.StateHead)
			}
			e.sweep()
			queries := e.gh.count()
			if got := e.v2Review(run.ID, store.ChainBranchChangesNeeded, testCommit); got.Status != store.StatusDone {
				t.Fatalf("review: %s %q", got.Status, got.LastError)
			}
			if tc.reviewChecks && e.gh.count() != queries+1 {
				t.Fatal("review checks did not share one query")
			}
			e.sweep()

			fixed := strings.Repeat("b", 40)
			fix := e.v2Claim(run.ID)
			checks, err := e.st.GetJobStateChecks(e.ctx, fix.ID)
			if err != nil || checks.Checks[0].NotHeadSHA != nil {
				t.Fatalf("fix checks: %+v %v", checks, err)
			}
			e.writeHeadReport(fix, 17, fixed)
			e.v2Observation(fixed)
			if got := e.finish(fix); got.Status != store.StatusDone {
				t.Fatalf("fix: %s %q", got.Status, got.LastError)
			}
			snap = e.snapshot(run.ID)
			if snap.StateHead == nil || snap.StateHead.Seq != fix.ChainSeq || snap.StateHead.HeadSHA != fixed || snap.Target.JobID != implement.ID {
				t.Fatalf("target=%+v head=%+v", snap.Target, snap.StateHead)
			}
			e.sweep()
			if tc.staleVerdict != "" {
				review := e.v2Review(run.ID, tc.staleVerdict, testCommit)
				e.sweep()
				if tc.reviewChecks {
					if review.Status != store.StatusFailed || !strings.Contains(review.LastError, "head_sha_mismatch") {
						t.Fatalf("stale review: %+v", review)
					}
					mustStatus(t, e.run(run.ID), store.ChainRunStopped, store.ChainStopStepFailed)
				} else {
					mustStatus(t, e.run(run.ID), store.ChainRunStopped, store.ChainStopVerdictUnavailable)
				}
				if len(e.steps(run.ID)) != 4 {
					t.Fatal("stale review created a successor")
				}
				return
			}
			if got := e.v2Review(run.ID, store.ChainBranchOKToMerge, fixed); got.Status != store.StatusDone {
				t.Fatalf("final review: %s %q", got.Status, got.LastError)
			}
			e.sweep()
			snap = e.snapshot(run.ID)
			if snap.Publish == nil || snap.Publish.ExpectedSHA != fixed {
				t.Fatalf("publish: %+v", snap.Publish)
			}
			stub := &githubPublishStub{Read: func(query int) string { return publishObservation("repo-node", fixed, query == 1) },
				Mutate: func() (string, error) { return mutationSuccess, nil }}
			installGitHubStub(e.chainEnv, stub, publishConfig(t))
			if err := e.drv.publishOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
			mustStatus(t, e.run(run.ID), store.ChainRunCompleted, "")
		})
	}
}

func TestChainV2StateTargetExclusivityAndFailure(t *testing.T) {
	e := newStateEnv(t)
	d := e.v2StateDefinition("v2-exclusive", true)
	run := e.createDefinedRun(d)
	other := *d
	other.RequestID = "other"
	raw, hash, err := other.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	params := store.CreateChainRunParams{RunID: "other", RequestID: other.RequestID, Owner: "owner",
		Title: other.Title, DefinitionVersion: 2, DefinitionJSON: raw, DefinitionHash: hash, PublishRepoID: "repo-node",
		FirstStep: other.Start, MaxRounds: other.MaxRounds, MaxSteps: other.StepBudget()}
	params.First, _, err = chain.PlanStep(e.ctx, e.adm, &other, chain.StepInput{Run: &store.ChainRun{ID: "other", Owner: "owner"}, Step: other.Start, Seq: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.CreateChainRun(e.ctx, params); !errors.Is(err, store.ErrStateTargetInUse) {
		t.Fatalf("duplicate branch: %v", err)
	}
	job := e.v2Claim(run.ID)
	if got := e.finish(job); got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, statecheck.FailTargetMissing) {
		t.Fatalf("missing target: %s %s", got.Status, got.LastError)
	}
	if snap := e.snapshot(run.ID); snap.StateHead != nil || snap.Target != nil {
		t.Fatal("failed job stored a verified head or target")
	}
	e.sweep()
	mustStatus(t, e.run(run.ID), store.ChainRunStopped, store.ChainStopStepFailed)
	if _, created, err := e.st.CreateChainRun(e.ctx, params); err != nil || !created {
		t.Fatalf("released target: created=%v %v", created, err)
	}
}

func TestChainV2StateResumeFix(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held=%v", held), func(t *testing.T) {
			e := newStateEnv(t)
			d := e.v2StateDefinition("source", true)
			run := e.createDefinedRun(d)
			implement := e.v2Claim(run.ID)
			e.writeHeadReport(implement, 17, testCommit)
			e.v2Observation(testCommit)
			if got := e.finish(implement); got.Status != store.StatusDone {
				t.Fatalf("implement: %+v", got)
			}
			e.sweep()
			review := e.v2Review(run.ID, store.ChainBranchChangesNeeded, testCommit)
			if review.Status != store.StatusDone {
				t.Fatalf("review: %+v", review)
			}
			e.sweep()
			fix := e.v2Claim(run.ID)
			e.writeHeadReport(fix, 17, testCommit)
			e.v2Observation(testCommit)
			if got := e.finish(fix); got.Status != store.StatusDone {
				t.Fatalf("fix without push: %+v", got)
			}
			queries := e.gh.count()
			e.sweep()
			source := e.snapshot(run.ID)
			mustStatus(t, source.Run, store.ChainRunStopped, store.ChainStopFixNoChange)
			if h := source.FixHead; h == nil || h.Source != store.ChainFixHeadStateHead || h.Result != store.ChainFixUnchanged || h.HeadSHA != testCommit {
				t.Fatalf("fix head: %+v", h)
			}
			if e.gh.count() != queries || len(e.steps(run.ID)) != 3 {
				t.Fatal("state profile read GitHub again or created a review")
			}
			d.RequestID = "resume"
			raw, hash, err := d.CanonicalJSON()
			if err != nil {
				t.Fatal(err)
			}
			activity, err := e.st.ChainWorkspaceActivity(e.ctx, source.Run.WorkspaceKey)
			if err != nil {
				t.Fatal(err)
			}
			priorID := review.ID
			target := *source.Target
			target.InheritedFromRunID, target.InheritedFromSeq, target.VerifiedHeadSHA = run.ID, target.Seq, testCommit
			p := store.CreateResumedChainRunParams{
				CreateChainRunParams: store.CreateChainRunParams{RunID: "resume", RequestID: d.RequestID, Title: d.Title, Owner: "owner",
					DefinitionVersion: 2, DefinitionJSON: raw, DefinitionHash: hash, PublishRepoID: source.Run.PublishRepoID,
					WorkspaceKey: source.Run.WorkspaceKey, MaxRounds: 2, MaxSteps: 5, FirstStep: store.ChainStepFix},
				SourceRunID: run.ID, ExpectedSourceRevision: source.Run.Revision, ResumeRequestHash: "test",
				ExpectedWorkspaceActivity: activity, InitialRound: 1, InheritTarget: &target,
				Provenance: store.ChainResumeProvenance{SourceStoppedSeq: fix.ChainSeq, SourceStoppedStep: store.ChainStepFix,
					CheckpointSeq: review.ChainSeq, CheckpointStep: store.ChainStepReview, CheckpointJobID: &review.ID,
					EntryStep: store.ChainStepFix, VerifiedHeadSHA: testCommit, VerifiedRepo: publishRepo, VerifiedPR: 17, PriorReviewJobID: &priorID},
			}
			first, reject, err := chain.PlanStep(e.ctx, e.adm, d, chain.StepInput{Run: &store.ChainRun{ID: p.RunID, Owner: "owner"},
				Step: store.ChainStepFix, Seq: 1, Round: 1, PrevRound: 1, ReviewedCommit: testCommit, PublishPR: 17})
			if err != nil || reject != nil {
				t.Fatal(err, reject)
			}
			first.Hold, first.HoldPool = held, "codex"
			p.First = first
			if held {
				p.First.HoldReason = "test hold"
			}

			// Even the right SHA cannot substitute for the expected source review.
			priorID = implement.ID
			_, _, err = e.st.CreateResumedChainRun(e.ctx, p)
			var resumeErr *store.ChainResumeError
			if !errors.As(err, &resumeErr) || resumeErr.Code != "checkpoint_unverified" {
				t.Fatalf("prior review mismatch: %v", err)
			}
			if _, err := e.st.GetChainRun(e.ctx, p.RunID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("resume transaction leaked a run: %v", err)
			}

			priorID = review.ID
			resumed, created, err := e.st.CreateResumedChainRun(e.ctx, p)
			if err != nil || !created {
				t.Fatalf("resume: %v %v", created, err)
			}
			snap := e.snapshot(resumed.ID)
			if snap.StateHead == nil || snap.StateHead.Seq != 0 || snap.StateHead.HeadSHA != testCommit {
				t.Fatalf("resume head: %+v", snap.StateHead)
			}
			if held {
				h := snap.Held
				if h == nil || h.Payload.StateChecks[0].NotHeadSHA != nil || h.Payload.StateCheckBy != "owner" {
					t.Fatalf("held payload: %+v", h)
				}
				if _, err := e.st.ReleaseHeld(e.ctx, store.ReleaseHeldParams{HeldID: h.ID, ExpectedVersion: h.Version, SelectedPool: "codex"}); err != nil {
					t.Fatal(err)
				}
			}
			job := e.v2Claim(resumed.ID)
			newHead := strings.Repeat("b", 40)
			e.writeHeadReport(job, 17, newHead)
			e.v2Observation(newHead)
			if got := e.finish(job); got.Status != store.StatusDone {
				t.Fatalf("resumed fix: %+v", got)
			}
			e.sweep()
			snap = e.snapshot(resumed.ID)
			if snap.StateHead == nil || snap.StateHead.Seq != 1 || snap.StateHead.HeadSHA != newHead {
				t.Fatalf("fixed head: %+v", snap.StateHead)
			}
			checks, err := e.st.GetJobStateChecks(e.ctx, *snap.Step.JobID)
			if err != nil || checks.Checks[0].HeadSHA.SHA != newHead {
				t.Fatalf("review checks: %+v %v", checks, err)
			}
		})
	}
}

func TestChainV2StateCompletionTransaction(t *testing.T) {
	for _, tc := range []struct {
		name    string
		disrupt func(*stateEnv, *store.Job)
	}{
		{"database failure", func(e *stateEnv, _ *store.Job) {
			e.exec(`CREATE TRIGGER reject_publish_target AFTER INSERT ON chain_publish_targets BEGIN SELECT RAISE(ABORT, 'injected target write failure'); END`)
		}},
		{"cancel", func(e *stateEnv, job *store.Job) {
			if _, err := e.st.CancelChainRun(e.ctx, job.ChainRunID, "test"); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"reset", func(e *stateEnv, job *store.Job) {
			if _, err := e.st.Reset(e.ctx, job.ID); err != nil {
				e.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newStateEnv(t)
			run := e.createDefinedRun(e.v2StateDefinition(tc.name, true))
			job := e.v2Claim(run.ID)
			e.writeHeadReport(job, 17, testCommit)
			artifact, err := e.sh.captureVerdict(e.ctx, job)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.st.PrepareStateEvaluation(e.ctx, job.ID, job.ClaimedBy, store.StatePrepared{Artifact: artifact}); err != nil {
				t.Fatal(err)
			}
			tr, err := e.st.BeginStateAttempt(e.ctx, job.ID, job.ClaimedBy, e.now)
			if err != nil || tr.Attempt == nil {
				t.Fatal(tr, err)
			}
			e.v2Observation(testCommit)
			outcome, err := e.sh.evaluateState(e.ctx, tr.Attempt)
			if err != nil || outcome.Evidence.Reason != statecheck.ReasonOK {
				t.Fatalf("evaluation: %+v %v", outcome, err)
			}
			tc.disrupt(e, job)
			_, err = e.st.FinishStateAttempt(e.ctx, tr.Attempt, outcome, e.now)
			switch tc.name {
			case "database failure":
				if err == nil || !strings.Contains(err.Error(), "injected target write failure") {
					t.Fatalf("finish: %v", err)
				}
			case "cancel":
				if err != nil {
					t.Fatalf("cancelled finish: %v", err)
				}
			case "reset":
				if err == nil {
					t.Fatal("old claim completed after reset")
				}
			}
			snap := e.snapshot(run.ID)
			evidence := e.evidence(job.ID)
			if snap.Job.Status == store.StatusDone || snap.Target != nil || snap.StateHead != nil || len(evidence) != 1 || evidence[0].Reason != statecheck.ReasonIncomplete {
				t.Fatalf("partial completion: job=%s target=%+v head=%+v evidence=%+v", snap.Job.Status, snap.Target, snap.StateHead, evidence)
			}
			if tc.name == "database failure" {
				e.exec("DROP TRIGGER reject_publish_target")
				if _, err := e.st.FinishStateAttempt(e.ctx, tr.Attempt, outcome, e.now); err != nil {
					t.Fatal(err)
				}
				if snap := e.snapshot(run.ID); snap.Job.Status != store.StatusDone || snap.Target == nil || snap.StateHead == nil {
					t.Fatalf("retry: job=%s target=%+v head=%+v", snap.Job.Status, snap.Target, snap.StateHead)
				}
			}
		})
	}
}

func TestChainV2StateConcurrentRegistration(t *testing.T) {
	e := newStateEnv(t)
	d := e.v2StateDefinition("v2-race", false)
	type result struct {
		run     *store.ChainRun
		created bool
		err     error
	}
	for i := range 25 {
		start := make(chan struct{})
		results := make(chan result, 2)
		for j := range 2 {
			def := *d
			id := fmt.Sprintf("race-%d-%d", i, j)
			def.RequestID = id
			raw, hash, err := def.CanonicalJSON()
			if err != nil {
				t.Fatal(err)
			}
			first, reject, err := chain.PlanStep(e.ctx, e.adm, &def, chain.StepInput{Run: &store.ChainRun{ID: id, Owner: "owner"}, Step: def.Start, Seq: 1})
			if err != nil || reject != nil {
				t.Fatal(err, reject)
			}
			go func() {
				<-start
				run, created, err := e.st.CreateChainRun(e.ctx, store.CreateChainRunParams{RunID: id, RequestID: id, Owner: "owner", Title: def.Title,
					DefinitionVersion: 2, DefinitionJSON: raw, DefinitionHash: hash, PublishRepoID: "repo-node", MaxRounds: def.MaxRounds, MaxSteps: def.StepBudget(),
					FirstStep: def.Start, First: first})
				results <- result{run, created, err}
			}()
		}
		close(start)
		var winner *store.ChainRun
		conflicts := 0
		for range 2 {
			r := <-results
			switch {
			case r.created && r.err == nil:
				winner = r.run
			case errors.Is(r.err, store.ErrStateTargetInUse):
				conflicts++
			default:
				t.Fatalf("registration: %+v", r)
			}
		}
		if winner == nil || conflicts != 1 {
			t.Fatalf("winner=%+v conflicts=%d", winner, conflicts)
		}
		if _, err := e.st.CancelChainRun(e.ctx, winner.ID, "test"); err != nil {
			t.Fatal(err)
		}
	}
}
