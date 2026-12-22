package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// fakeReviewer is fakeCodex for chain runs: it writes the verdict the prompt spells out, and
// rate limits one review when $FAKE_STATE/limit-review exists (Issue #207).
const fakeReviewer = `#!/bin/sh
state=$FAKE_STATE
resume= id= skip=
for a in "$@"; do
  if [ -n "$skip" ]; then skip=; continue; fi
  case "$a" in
    exec) ;;
    resume) resume=1 ;;
    --model|-c) skip=1 ;;
    -*) ;;
    *) if [ -z "$id" ]; then id=$a; fi ;;
  esac
done
prompt=$(cat)
vpath=$(printf '%s\n' "$prompt" | sed -n 's/^VPATH=//p' | head -n 1)
if [ -n "$resume" ]; then
  if [ ! -f "$state/$id" ]; then
    echo "Error: thread/resume: thread/resume failed: no rollout found for thread id $id" >&2
    exit 1
  fi
  echo "session id: $id" >&2
else
  id=$(cat /proc/sys/kernel/random/uuid)
  echo "session id: $id" >&2
  : > "$state/$id"
  if [ -n "$vpath" ] && [ -f "$state/limit-review" ]; then
    rm "$state/limit-review"
    echo "usage_limit_reached" >&2
    exit 1
  fi
fi
if [ -n "$vpath" ]; then
  mkdir -p "$(dirname "$vpath")"
  seq=$(basename "$(dirname "$vpath")")
  printf '%s\n' "$prompt" | sed -n 's/^VBODY=//p' | head -n 1 | sed "s/__SEQ__/$seq/" > "$vpath"
fi
`

type reviewEnv struct {
	*sessionEnv
	chain *chainEnv
	run   *store.ChainRun
	logs  *bytes.Buffer
}

func newReviewEnv(t *testing.T, freshReview bool) *reviewEnv {
	t.Helper()
	s := newSessionEnv(t)
	if err := os.WriteFile(s.cfg.Hosts["w"].Agents["codex"].Command, []byte(fakeReviewer), 0o700); err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	s.shepherd = NewShepherd(ShepherdOptions{Config: s.cfg, Store: s.st, Adapter: s.shepherd.adapter,
		Logger: log.New(logs, "", 0), Evaluator: evaluator.NewAlwaysPass()})
	adm := admission.New(admission.Options{GateMode: config.GateModeOff, Pools: s.cfg.Pools, GetJob: s.st.GetJob})
	c := &chainEnv{t: t, ctx: s.ctx, st: s.st, adm: adm, dir: filepath.Dir(s.dbPath)}
	c.drv = NewChainDriver(ChainDriverOptions{Store: s.st, Admission: adm, Notifier: &checkedNotifier{},
		Interval: time.Second, StallAfter: 24 * time.Hour, Logger: discardLogger()})
	step := func(instr string) map[string]any {
		return map[string]any{"title": "s{{round}}", "agent": "codex", "model": "m1", "instructions": instr}
	}
	review := step("review\nVPATH={{verdict.path}}\n" +
		`VBODY={"schema":"` + chain.VerdictSchema + `","run_id":"{{run.id}}","seq":__SEQ__,"nonce":"{{verdict.nonce}}","verdict":"changes_needed","reviewed_commit":"` + testCommit + `"}`)
	if freshReview {
		review["fresh_session"] = true
	}
	raw, _ := json.Marshal(map[string]any{
		"request_id": "review", "title": "review", "scope": "o/r#207",
		"workspace": map[string]any{"host": "w", "workdir": filepath.Join(s.home, "agent-work", "chain")},
		"steps": map[string]any{"implement": step("implement"), "review": review,
			"fix": step("fix {{verdict.reviewed_commit}}"), "publish": step("publish {{verdict.reviewed_commit}}")},
	})
	d, err := chain.ParseDefinition(raw, 10)
	if err != nil {
		t.Fatal(err)
	}
	return &reviewEnv{sessionEnv: s, chain: c, run: c.createDefinedRun(d), logs: logs}
}

func (e *reviewEnv) current() *store.Job { return e.chain.snapshot(e.run.ID).Job }

// step runs the current chain job through run.sh and advances the run.
func (e *reviewEnv) step() *store.Job {
	e.t.Helper()
	done := e.attempt(e.current().ID)
	e.chain.sweep()
	return done
}

// toRound2 finishes implement, the first review and the fix.
func (e *reviewEnv) toRound2() (first, second *store.Job) {
	e.t.Helper()
	e.step()
	first = e.step()
	e.step()
	second = e.current()
	if first.Status != store.StatusDone || first.SessionID == "" || first.SessionSource != store.SessionSourceCaptured ||
		first.SessionFallback != "" || second.ID == first.ID {
		e.t.Fatalf("first review: %+v\nsecond: %+v", first, second)
	}
	return first, second
}

// launchAndHold launches the current job and sweeps until the Shepherd logs want.
func (e *reviewEnv) launchAndHold(id int64, want string) {
	e.t.Helper()
	waitUntil(e.t, 20*time.Second, want, func() bool {
		_ = e.shepherd.SweepOnce(e.ctx)
		return strings.Contains(e.logs.String(), want)
	})
	job, err := e.st.GetJob(e.ctx, id)
	if err != nil || job.Status != store.StatusClaimed {
		e.t.Fatalf("job left claimed: %+v %v", job, err)
	}
}

func (e *reviewEnv) launch() {
	e.t.Helper()
	if n := e.launcher.DrainOnce(e.ctx); n != 1 {
		e.t.Fatalf("launched %d", n)
	}
}

func (e *reviewEnv) finish(id int64) *store.Job {
	e.t.Helper()
	waitUntil(e.t, 20*time.Second, "job to finish", func() bool {
		_ = e.shepherd.SweepOnce(e.ctx)
		j, err := e.st.GetJob(e.ctx, id)
		return err == nil && j.Status != store.StatusClaimed
	})
	j, err := e.st.GetJob(e.ctx, id)
	if err != nil || j.Status != store.StatusDone {
		e.t.Fatalf("job: %+v %v", j, err)
	}
	e.chain.sweep()
	return j
}

func (e *reviewEnv) wantNextRoundInherits(id string) {
	e.t.Helper()
	e.step() // fix
	next := e.current()
	if next.SessionID != id || next.SessionSource != store.SessionSourceInherited {
		e.t.Fatalf("next round = %q %q, want %q inherited", next.SessionID, next.SessionSource, id)
	}
}

// Issue #207 acceptance 1, 3 and 4 through the real run.sh.
func TestChainReviewResumesOwnSession(t *testing.T) {
	t.Run("resumed", func(t *testing.T) {
		e := newReviewEnv(t, false)
		first, second := e.toRound2()
		done := e.step()
		if done.ID != second.ID || done.SessionID != first.SessionID || done.SessionSource != store.SessionSourceInherited ||
			done.SessionFallback != "" {
			t.Fatalf("second review: %+v", done)
		}
		if n := e.chain.countRows(`SELECT count(*) FROM launch_attempts WHERE job_id = ? AND observed_mode = 'resume'`, done.ID); n != 1 {
			t.Fatalf("resumed attempts = %d", n)
		}
		e.wantNextRoundInherits(first.SessionID)
	})
	t.Run("rejected resume", func(t *testing.T) {
		e := newReviewEnv(t, false)
		first, _ := e.toRound2()
		if err := os.Remove(filepath.Join(e.state, first.SessionID)); err != nil {
			t.Fatal(err)
		}
		done := e.step()
		if done.Status != store.StatusDone || done.SessionID == "" || done.SessionID == first.SessionID ||
			done.SessionSource != store.SessionSourceCaptured || done.SessionFallback != "resume_rejected" {
			t.Fatalf("second review: %+v", done)
		}
		e.wantNextRoundInherits(done.SessionID)
	})
	t.Run("fresh_session", func(t *testing.T) {
		e := newReviewEnv(t, true)
		first, second := e.toRound2()
		if second.SessionID != "" || second.SessionSource != "" || second.SessionFallback != "" {
			t.Fatalf("second review inherits: %+v", second)
		}
		done := e.step()
		if done.SessionID == first.SessionID || done.SessionFallback != "" {
			t.Fatalf("second review: %+v", done)
		}
	})
}

// A first review stays fresh when it is re-run after a rate limit, and a failed write of the
// new session never lets the job finish holding the earlier attempt's ID.
func TestChainReviewSessionWriteFailureKeepsClaim(t *testing.T) {
	const trigger = `CREATE TRIGGER no_session BEFORE UPDATE OF session_id ON jobs BEGIN SELECT RAISE(ABORT, 'no'); END`
	t.Run("retried first review", func(t *testing.T) {
		e := newReviewEnv(t, false)
		e.step()
		if err := os.WriteFile(filepath.Join(e.state, "limit-review"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		limited := e.attempt(e.current().ID)
		e.release(limited)
		e.chain.exec(trigger)
		e.launch()
		e.launchAndHold(limited.ID, "record session")
		if s := e.chain.snapshot(e.run.ID); s.Artifact != nil {
			t.Fatalf("verdict captured: %+v", s.Artifact)
		}
		e.chain.exec(`DROP TRIGGER no_session`)
		done := e.finish(limited.ID)
		if done.SessionID == limited.SessionID || done.SessionSource != store.SessionSourceCaptured || done.SessionFallback != "" {
			t.Fatalf("retried review: %+v (first %s)", done, limited.SessionID)
		}
		e.wantNextRoundInherits(done.SessionID)
	})
	t.Run("endpoint mismatch", func(t *testing.T) {
		e := newReviewEnv(t, false)
		first, second := e.toRound2()
		e.chain.exec(`UPDATE jobs SET session_endpoint = 'elsewhere' WHERE id = ?`, second.ID)
		e.chain.exec(trigger)
		e.launch()
		e.launchAndHold(second.ID, "record session")
		e.chain.exec(`DROP TRIGGER no_session`)
		done := e.finish(second.ID)
		if done.SessionID == first.SessionID || done.SessionFallback != "endpoint_mismatch" {
			t.Fatalf("second review: %+v", done)
		}
	})
}

func TestChainReviewLookupFailureKeepsClaim(t *testing.T) {
	for _, tc := range []struct{ table, want string }{
		{"chain_steps", "step lookup"},
		{"launch_attempts", "attempt lookup"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			e := newReviewEnv(t, false)
			first, second := e.toRound2()
			if err := os.Remove(filepath.Join(e.state, first.SessionID)); err != nil {
				t.Fatal(err)
			}
			e.launch()
			e.chain.exec(`ALTER TABLE ` + tc.table + ` RENAME TO hidden`)
			e.launchAndHold(second.ID, tc.want)
			e.chain.exec(`ALTER TABLE hidden RENAME TO ` + tc.table)
			done := e.finish(second.ID)
			if done.SessionID == first.SessionID || done.SessionSource != store.SessionSourceCaptured ||
				done.SessionFallback != "resume_rejected" {
				t.Fatalf("second review: %+v", done)
			}
			// A later evaluation retry records the same evidence again and keeps the reason.
			out, _, err := attemptSessionOutcome(e.ctx, e.st, done, adapter.Evidence{
				LaunchRecord: adapter.LaunchRecordOK, LaunchMode: adapter.LaunchModeFallback, SessionID: done.SessionID})
			if err != nil || out.SessionFallback != nil {
				t.Fatalf("outcome on retry: %+v %v", out, err)
			}
			e.wantNextRoundInherits(done.SessionID)
		})
	}
}

// claimedReview returns the claimed review job of round 1 or 2 of a chainEnv run.
func claimedReview(t *testing.T, e *chainEnv, run *store.ChainRun, round int) *store.Job {
	t.Helper()
	job, _ := reviewAt(t, e, run, round)
	return job
}

type evidenceAdapter struct {
	*adapter.MockAdapter
	ev adapter.Evidence
}

func (a evidenceAdapter) CollectEvidence(context.Context, *store.Job) (adapter.Evidence, error) {
	return a.ev, nil
}

type markFencer struct {
	adapter.AttemptFencer
	marks int
}

func (f *markFencer) MarkStopped(context.Context, *store.Job, string) error {
	f.marks++
	return nil
}

// An interrupted first review is not written off while its step is unknown, and its re-run
// stays fresh.
func TestReconcilerKeepsReviewClaimOnLookupFailure(t *testing.T) {
	const session = "11111111-2222-3333-4444-555555555555"
	e := newChainEnv(t, config.GateModeOff)
	run := e.createRun("interrupted", 0, "")
	job := claimedReview(t, e, run, 1)
	att := store.LaunchAttemptInput{Nonce: store.ClaimNonce(job.ClaimedBy), Fenced: true, PlannedMode: "fresh", EndpointFP: "ep"}
	if err := e.st.BeginLaunch(e.ctx, job, att); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AcknowledgeLaunch(e.ctx, job); err != nil {
		t.Fatal(err)
	}
	row, err := e.st.LaunchAttempt(e.ctx, job.ID, att.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	r := NewReconciler(ReconcilerOptions{Store: e.st, Logger: discardLogger(), Adapter: evidenceAdapter{
		MockAdapter: adapter.NewMock(adapter.MockOptions{}),
		ev: adapter.Evidence{LaunchRecord: adapter.LaunchRecordOK, LaunchMode: adapter.LaunchModeFresh,
			LaunchPinned: adapter.LaunchPinnedYes, SessionID: session},
	}})
	f := &markFencer{}
	e.exec(`ALTER TABLE chain_steps RENAME TO hidden`)
	r.requeueInterrupted(e.ctx, job, row, "acknowledged", f, time.Now())
	if got, err := e.st.GetJob(e.ctx, job.ID); err != nil || got.Status != store.StatusClaimed || f.marks != 0 {
		t.Fatalf("job: %+v %v marks=%d", got, err, f.marks)
	}
	e.exec(`ALTER TABLE hidden RENAME TO chain_steps`)
	r.requeueInterrupted(e.ctx, job, row, "acknowledged", f, time.Now())
	got, err := e.st.GetJob(e.ctx, job.ID)
	if err != nil || got.Status != store.StatusQueued || got.SessionID != session || f.marks != 1 {
		t.Fatalf("job: %+v %v marks=%d", got, err, f.marks)
	}
	if fresh, err := e.st.FreshOnlyStep(e.ctx, got); err != nil || !fresh {
		t.Fatalf("re-run of the first review: fresh=%v %v", fresh, err)
	}

	// A re-run that reports no ID drops the earlier attempt's one.
	out, required, err := attemptSessionOutcome(e.ctx, e.st, got, adapter.Evidence{
		LaunchRecord: adapter.LaunchRecordOK, LaunchMode: adapter.LaunchModeFresh})
	if err != nil || !required || !out.ClearSession {
		t.Fatalf("outcome: %+v required=%v %v", out, required, err)
	}
}

func TestMakerSessionWriteStaysOptional(t *testing.T) {
	e := newChainEnv(t, config.GateModeOff)
	run := e.createRun("maker", 0, "")
	job := e.claimCurrent(run.ID)
	e.exec(`CREATE TRIGGER no_session BEFORE UPDATE OF session_id ON jobs BEGIN SELECT RAISE(ABORT, 'no'); END`)
	sh := e.shepherd(adapter.NewMock(adapter.MockOptions{}))
	if !sh.recordSession(e.ctx, job, adapter.Evidence{LaunchRecord: adapter.LaunchRecordOK,
		LaunchMode: adapter.LaunchModeFresh, SessionID: "11111111-2222-3333-4444-555555555555"}, "test") {
		t.Fatal("a maker's fresh session write must not hold the job")
	}
}

func TestReviewerFallbackReasons(t *testing.T) {
	rec := func(record, mode string) adapter.Evidence {
		return adapter.Evidence{LaunchRecord: record, LaunchMode: mode}
	}
	att := func(policy string) *store.LaunchAttempt {
		return &store.LaunchAttempt{LaunchAttemptInput: store.LaunchAttemptInput{SessionPolicy: policy}}
	}
	for _, tc := range []struct {
		ev      adapter.Evidence
		att     *store.LaunchAttempt
		account bool
		want    string
	}{
		{rec("ok", "resume"), att(""), false, ""},
		{rec("ok", "fresh"), att("endpoint_mismatch"), false, "endpoint_mismatch"},
		{rec("ok", "fresh"), att("account_unverifiable"), false, "account_unverifiable"},
		{rec("ok", "fresh"), att("reviewer_fresh_only"), false, "reviewer_fresh_only"},
		{rec("ok", "fresh"), att(""), false, "resume_unsupported"},
		{rec("ok", "fallback"), att(""), true, "account_mismatch"},
		{rec("ok", "fallback"), att(""), false, "resume_rejected"},
		{rec("missing", ""), att(""), false, "launch_unverified"},
		{rec("invalid", ""), nil, false, "launch_unverified"},
		{rec("unsupported", ""), nil, false, ""},
	} {
		if got := reviewerFallback(tc.ev, tc.att, tc.account); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.ev, got, tc.want)
		}
	}
}

// Issue #207 acceptance 1 and 2: which round-2 reviewer jobs take over the session.
func TestChainReviewInheritance(t *testing.T) {
	const session = "11111111-2222-3333-4444-555555555555"
	custom := func(resume, prefix string) *config.Config {
		return &config.Config{Agents: map[string]config.AgentConfig{"other": {Launch: "other --model {model}",
			Resume: resume, ResumeRejectPrefix: prefix}}}
	}
	for _, stepName := range []string{store.ChainStepReview, store.ChainStepDesignReview} {
		for _, tc := range []struct {
			name, id, source, launched, change, want string
			agent                                    string
			cfg                                      *config.Config
		}{
			{name: "same target"},
			{name: "agent", change: "agent = 'claude'", want: "agent_mismatch"},
			{name: "model", change: "model = 'old'", want: "model_mismatch"},
			{name: "host", change: "host = 'old'", want: "host_mismatch"},
			{name: "no ID", id: "-", want: "no_session"},
			{name: "unpinned", source: store.SessionSourceCapturedUnpinned, want: "no_session"},
			{name: "launched model", launched: "old", want: "launched_model_mismatch"},
			{name: "no resume", agent: "other", cfg: custom("", "gone "), want: "resume_unsupported"},
			{name: "no reject prefix", agent: "other", cfg: custom("other resume {session_id}", ""), want: "resume_unsupported"},
		} {
			t.Run(stepName+"/"+tc.name, func(t *testing.T) {
				e := newChainEnv(t, config.GateModeOff)
				e.drv.config = tc.cfg
				d := e.definition("inherit", 3, "")
				if stepName == store.ChainStepDesignReview {
					d.Version, d.PublishRepo, d.Start = 2, publishRepo, "design"
					d.Steps.Design = &chain.StepTemplate{Title: "design", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "design"}
					d.Steps.DesignReview = &chain.StepTemplate{Title: "dr", Agent: "codex", Model: "gpt-6.2-astra", Instructions: "{{verdict.path}} {{verdict.nonce}} {{step.seq}}"}
					d.Steps.DesignFix = &chain.StepTemplate{Title: "df", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "fix"}
					d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
				}
				if tc.agent != "" {
					d.Step(stepName).Agent = tc.agent
				}
				run := e.createDefinedRun(d)
				e.finishCurrent(run.ID, "")
				e.sweep()

				// review records a session on the current reviewer job and asks for changes.
				sh := e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})})
				review := func(id, source, launched string) {
					t.Helper()
					job := e.claimCurrent(run.ID)
					if err := e.st.RecordJobSession(e.ctx, job, store.JobSessionOutcome{SessionID: id, SessionSource: source,
						LaunchedModel: &launched, SessionEndpoint: "ep", SessionAccount: "acct"}); err != nil {
						t.Fatal(err)
					}
					st, err := e.st.GetChainStep(e.ctx, run.ID, job.ChainSeq)
					if err != nil || st.Step != stepName {
						t.Fatalf("step: %+v %v", st, err)
					}
					body := verdictBody(run.ID, st.Seq, st.VerdictNonce, "changes_needed")
					if stepName == store.ChainStepDesignReview {
						b, _ := json.Marshal(map[string]any{"schema": "qf.design-verdict/1", "run_id": run.ID,
							"seq": st.Seq, "nonce": st.VerdictNonce, "verdict": "changes_needed"})
						body = string(b)
					}
					writeVerdict(t, e.workdir, run.ID, st.Seq, body)
					e.finishWithShepherd(sh, job)
				}
				id, source, launched := session, store.SessionSourceCaptured, "gpt-6.2-astra"
				if tc.id == "-" {
					id = ""
				}
				if tc.source != "" {
					source = tc.source
				}
				if tc.launched != "" {
					launched = tc.launched
				}
				first := e.snapshot(run.ID).Job
				if first.SessionID != "" || first.SessionFallback != "" {
					t.Fatalf("first review: %+v", first)
				}
				review(id, source, launched)
				if tc.change != "" {
					e.exec(`UPDATE jobs SET `+tc.change+` WHERE id = ?`, first.ID)
				}
				e.sweep() // fix
				fix := e.snapshot(run.ID).Job
				if fix.SessionFallback != "" || fix.SessionID == session {
					t.Fatalf("fix takes the reviewer's session: %+v", fix)
				}
				e.finishCurrent(run.ID, "")
				e.sweep()
				second := e.snapshot(run.ID).Job
				if tc.want != "" {
					if second.SessionID != "" || second.SessionSource != "" || second.SessionFallback != tc.want {
						t.Fatalf("second review: %q %q %q, want %q", second.SessionID, second.SessionSource, second.SessionFallback, tc.want)
					}
					return
				}
				inherited := func(j *store.Job) {
					t.Helper()
					if j.SessionID != session || j.SessionSource != store.SessionSourceInherited ||
						j.SessionEndpoint != "ep" || j.SessionAccount != "acct" || j.SessionFallback != "" {
						t.Fatalf("review: %+v", j)
					}
				}
				inherited(second)
				review(session, store.SessionSourceInherited, launched)
				e.sweep()
				e.finishCurrent(run.ID, "")
				e.sweep()
				inherited(e.snapshot(run.ID).Job)
			})
		}
	}
}

// A change of the reviewer's target discards the inherited session and says so, for a queued
// and for a held job.
func TestReviewerReassignRecordsFallback(t *testing.T) {
	const session = "11111111-2222-3333-4444-555555555555"
	for _, held := range []bool{false, true} {
		e := newChainEnv(t, config.GateModeEnforce)
		run := e.createRun("reassign", 3, "codex")
		job := claimedReview(t, e, run, 1)
		launched := job.Model
		if err := e.st.RecordJobSession(e.ctx, job, store.JobSessionOutcome{SessionID: session,
			SessionSource: store.SessionSourceCaptured, LaunchedModel: &launched}); err != nil {
			t.Fatal(err)
		}
		st, _ := e.st.GetChainStep(e.ctx, run.ID, job.ChainSeq)
		a := chain.ParseVerdict([]byte(verdictBody(run.ID, st.Seq, st.VerdictNonce, "changes_needed")), run.ID, st.Seq, st.VerdictNonce)
		a.JobID = job.ID
		if _, err := e.st.CompleteWithArtifact(e.ctx, job.ID, job.ClaimedBy, "ok", &a); err != nil {
			t.Fatal(err)
		}
		e.sweep()
		e.finishCurrent(run.ID, "")
		if held {
			e.snap.set(true)
		}
		e.sweep()
		s := e.snapshot(run.ID)
		change := store.AgentChange{Actor: "operator", Reason: "model", Target: store.AgentTarget{Agent: "codex", Model: "new", Pool: "codex"}}
		if held {
			h, err := e.st.GetHeldJob(e.ctx, s.Step.HeldID)
			if err != nil || h.Payload.SessionSource != store.SessionSourceInherited || h.Payload.SessionID != session {
				t.Fatalf("held: %+v %v", h, err)
			}
			out, err := e.st.ReassignHeldJob(e.ctx, h, change)
			if err != nil || out.Held.Payload.SessionID != "" || out.Held.Payload.SessionFallback != "reassigned" {
				t.Fatalf("reassigned held: %+v %v", out, err)
			}
			continue
		}
		out, err := e.st.ReassignQueuedJob(e.ctx, s.Job, change)
		if err != nil || out.Job.SessionID != "" || out.Job.SessionFallback != "reassigned" {
			t.Fatalf("reassigned job: %+v %v", out, err)
		}
	}
}

// An inherited reviewer whose step cannot be looked up at launch starts fresh and says so.
func TestChainReviewLaunchLookupFailureStartsFresh(t *testing.T) {
	e := newReviewEnv(t, false)
	first, second := e.toRound2()
	e.chain.exec(`ALTER TABLE chain_steps RENAME TO hidden`)
	e.launch()
	e.chain.exec(`ALTER TABLE hidden RENAME TO chain_steps`)
	done := e.finish(second.ID)
	if done.SessionID == first.SessionID || done.SessionSource != store.SessionSourceCaptured ||
		done.SessionFallback != "reviewer_fresh_only" {
		t.Fatalf("second review: %+v", done)
	}
}
