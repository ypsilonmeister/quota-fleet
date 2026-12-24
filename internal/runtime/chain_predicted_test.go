package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestShepherdCapturesPredictedPaths(t *testing.T) {
	e := newChainEnv(t, "off")
	d := e.definition("predicted", 2, "codex")
	d.Version, d.PublishRepo, d.Start = 2, publishRepo, "design"
	d.Steps.Design = &chain.StepTemplate{Title: "design", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "design it"}
	d.Steps.DesignReview = &chain.StepTemplate{Title: "design review", Agent: "codex", Model: "gpt-6.2-astra", Instructions: "{{verdict.path}} {{verdict.nonce}}"}
	d.Steps.DesignFix = &chain.StepTemplate{Title: "design fix", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "revise"}
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	r := e.createDefinedRun(d)
	sh := e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})})
	declare := func(seq int) {
		t.Helper()
		p := filepath.Join(e.workdir, filepath.FromSlash(chain.PredictedPath(r.ID)))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		body := `{"schema":"qf.predicted-paths/1","run_id":"` + r.ID + `","seq":` + string(rune('0'+seq)) + `,"paths":["a.go"]}`
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(job *store.Job) {
		t.Helper()
		if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
			t.Fatal(err)
		}
		e.finishWithShepherd(sh, job)
	}
	status := func(seq int) (got string) {
		t.Helper()
		if err := e.raw().QueryRow(`SELECT status FROM chain_predicted_paths WHERE run_id=? AND seq=? AND source='design'`,
			r.ID, seq).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	declare(1)
	finish(e.claimCurrent(r.ID))
	if got := status(1); got != store.ChainArtifactCaptured {
		t.Fatalf("design declaration: %s", got)
	}
	e.sweep()
	if s := e.snapshot(r.ID); s.Step.Step != store.ChainStepDesignReview {
		t.Fatalf("after design: %+v %+v", s.Run, s.Step)
	}
	review := e.claimCurrent(r.ID)
	st, err := e.st.GetChainStep(e.ctx, r.ID, review.ChainSeq)
	if err != nil {
		t.Fatal(err)
	}
	writeVerdict(t, e.workdir, r.ID, st.Seq, `{"schema":"qf.design-verdict/1","run_id":"`+r.ID+`","seq":2,"nonce":"`+
		st.VerdictNonce+`","verdict":"changes_needed"}`)
	finish(review)
	e.sweep()
	// The revision left the earlier file in place.
	fix := e.claimCurrent(r.ID)
	finish(fix)
	if got := status(fix.ChainSeq); got != store.ChainArtifactInvalid {
		t.Fatalf("stale declaration: %s", got)
	}
	if job, err := e.st.GetJob(e.ctx, fix.ID); err != nil || job.Status != store.StatusDone {
		t.Fatalf("a bad declaration must not fail the step: %+v %v", job, err)
	}
}
