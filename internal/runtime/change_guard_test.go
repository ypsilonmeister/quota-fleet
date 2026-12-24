package runtime

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// guardAdapter runs inspections in a real checkout and can lose the connection.
type guardAdapter struct {
	*adapter.MockAdapter
	runs int
	// lost reports whether the n-th command (from 1) fails.
	lost func(n int) bool
}

type guardFA struct {
	*adapter.LocalFileAccess
	a *guardAdapter
}

func (a *guardAdapter) FileAccessFor(job *store.Job) (adapter.FileAccess, error) {
	return guardFA{LocalFileAccess: adapter.NewLocalFileAccess(job.Workdir), a: a}, nil
}

func (f guardFA) RunCommand(ctx context.Context, command string) (adapter.ExecResult, error) {
	f.a.runs++
	if f.a.lost != nil && f.a.lost(f.a.runs) {
		return adapter.ExecResult{}, errors.New("connection lost")
	}
	return f.LocalFileAccess.RunCommand(ctx, command)
}

type guardEvaluator struct {
	calls int
	// during runs inside the evaluation, like a command: criterion.
	during func()
}

func (e *guardEvaluator) Evaluate(ctx context.Context, job *store.Job, ev adapter.Evidence) (evaluator.Result, error) {
	e.calls++
	if e.during != nil {
		e.during()
	}
	return evaluator.NewAlwaysPass().Evaluate(ctx, job, ev)
}

type guardEnv struct {
	*chainEnv
	ad *guardAdapter
	ev *guardEvaluator
	l  *Launcher
	sh *Shepherd
}

func newGuardEnv(t *testing.T) *guardEnv {
	e := &guardEnv{chainEnv: newChainEnv(t, config.GateModeOff),
		ad: &guardAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})}, ev: &guardEvaluator{}}
	e.git("init", "-q")
	e.write("go.sum", "a\n")
	e.commit("base")
	e.l = NewLauncher(LauncherOptions{Config: &config.Config{}, Store: e.st, Adapter: e.ad, MaxClaimed: 10, Logger: discardLogger()})
	e.sh = NewShepherd(ShepherdOptions{Store: e.st, Adapter: e.ad, Evaluator: e.ev, Notifier: &recordingNotifier{},
		MaxEvalRetries: 2, Logger: discardLogger()})
	return e
}

func (e *guardEnv) git(args ...string) string {
	e.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", e.workdir, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *guardEnv) write(name, body string) {
	e.t.Helper()
	p := filepath.Join(e.workdir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *guardEnv) commit(message string) {
	e.git("add", "-A", "--", ".", ":(exclude).qf-chain")
	e.git("commit", "-q", "--allow-empty", "-m", message)
}

func guardOf(t *testing.T, raw string) *changeguard.Guard {
	t.Helper()
	g, err := changeguard.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func (e *guardEnv) job(reqID string) *store.Job {
	e.t.Helper()
	job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: reqID, Title: reqID, Agent: "codex",
		Workdir: e.workdir, ChangeGuard: guardOf(e.t, `{"forbidden_paths":["go.sum"]}`)})
	if err != nil {
		e.t.Fatal(err)
	}
	return job
}

func (e *guardEnv) get(id int64) *store.Job {
	e.t.Helper()
	job, err := e.st.GetJob(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return job
}

func (e *guardEnv) launch(id int64) *store.Job {
	e.t.Helper()
	e.l.DrainOnce(e.ctx)
	job := e.get(id)
	if job.Status != store.StatusClaimed || e.ad.LaunchCalls(id) == 0 {
		e.t.Fatalf("not launched: %s %s", job.Status, job.LastError)
	}
	if job.Model != "" {
		if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
			e.t.Fatal(err)
		}
		job.LaunchedModel = job.Model
	}
	return job
}

func (e *guardEnv) finish(job *store.Job) *store.Job {
	e.t.Helper()
	e.sh.finishExitedJob(e.ctx, job, adapter.RunState{State: adapter.StateExited})
	return e.get(job.ID)
}

func (e *guardEnv) base(id int64) string {
	e.t.Helper()
	g, err := e.st.GetJobChangeGuard(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	if g.Base == nil {
		return ""
	}
	return g.Base.SHA
}

func TestChangeGuardPass(t *testing.T) {
	e := newGuardEnv(t)
	job := e.launch(e.job("pass").ID)
	if e.base(job.ID) != e.git("rev-parse", "HEAD") {
		t.Fatal("base not saved before the launch")
	}
	if _, err := e.st.Complete(e.ctx, job.ID, job.ClaimedBy, "manual"); !errors.Is(err, store.ErrChangeGuardRequired) || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("manual completion: %v", err)
	}
	e.write("ok", "1\n")
	if got := e.finish(job); got.Status != store.StatusDone {
		t.Fatalf("%s %s", got.Status, got.LastError)
	}
	passed, evidence, err := e.st.LatestChangeGuardResult(e.ctx, job.ID)
	if err != nil || !passed || !strings.Contains(string(evidence), changeguard.EvidenceSchema) {
		t.Fatalf("%v %s %v", passed, evidence, err)
	}
}

func TestChangeGuardViolationSkipsTheEvaluator(t *testing.T) {
	e := newGuardEnv(t)
	job := e.launch(e.job("violation").ID)
	e.write("go.sum", "changed\n")
	got := e.finish(job)
	if got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, "change_guard_failed: rule=forbidden_path path=go.sum") || e.ev.calls != 0 {
		t.Fatalf("%s %q evaluator=%d", got.Status, got.LastError, e.ev.calls)
	}
}

func TestChangeGuardSecondCheck(t *testing.T) {
	e := newGuardEnv(t)
	job := e.launch(e.job("during").ID)
	e.ev.during = func() { e.write("go.sum", "changed by a criterion\n") }
	if got := e.finish(job); got.Status != store.StatusFailed || e.ev.calls != 1 {
		t.Fatalf("%s %s", got.Status, got.LastError)
	}
}

func TestChangeGuardBase(t *testing.T) {
	t.Run("kept across a requeue", func(t *testing.T) {
		e := newGuardEnv(t)
		job := e.launch(e.job("requeue").ID)
		base := e.base(job.ID)
		e.write("go.sum", "committed by the first attempt\n")
		e.commit("first attempt")
		if _, err := e.st.Fail(e.ctx, job.ID, job.ClaimedBy, "boom"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.Requeue(e.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
		job = e.launch(job.ID)
		if e.base(job.ID) != base {
			t.Fatal("base moved")
		}
		if got := e.finish(job); got.Status != store.StatusFailed {
			t.Fatal("the earlier commit passed")
		}
	})
	for name, break_ := range map[string]func(e *guardEnv){
		"dirty":          func(e *guardEnv) { e.write("stray", "1\n") },
		"not git":        func(e *guardEnv) { os.RemoveAll(filepath.Join(e.workdir, ".git")) },
		"other worktree": func(e *guardEnv) { e.git("config", "core.worktree", e.t.TempDir()) },
		"lost":           func(e *guardEnv) { e.ad.lost = func(int) bool { return true } },
	} {
		t.Run(name, func(t *testing.T) {
			e := newGuardEnv(t)
			job := e.job(name)
			break_(e)
			e.l.DrainOnce(e.ctx)
			got := e.get(job.ID)
			want := "change_base_unavailable: "
			if name == "lost" {
				want = "prepare workdir failed: "
			}
			if got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, want) || e.ad.LaunchCalls(job.ID) != 0 {
				t.Fatalf("%s %q launches=%d", got.Status, got.LastError, e.ad.LaunchCalls(job.ID))
			}
		})
	}
}

func TestChangeGuardRetries(t *testing.T) {
	t.Run("recovers", func(t *testing.T) {
		e := newGuardEnv(t)
		job := e.launch(e.job("recovers").ID)
		n := e.ad.runs
		e.ad.lost = func(i int) bool { return i == n+1 }
		if got := e.finish(job); got.Status != store.StatusClaimed {
			t.Fatalf("%s %s", got.Status, got.LastError)
		}
		if got := e.finish(job); got.Status != store.StatusDone {
			t.Fatalf("%s %s", got.Status, got.LastError)
		}
	})
	// Only check B keeps failing: successful evaluations must not reset its count.
	t.Run("second check reaches the limit", func(t *testing.T) {
		e := newGuardEnv(t)
		job := e.launch(e.job("limit").ID)
		n := e.ad.runs
		e.ad.lost = func(i int) bool { return (i-n)%2 == 0 }
		if got := e.finish(job); got.Status != store.StatusClaimed {
			t.Fatalf("%s %s", got.Status, got.LastError)
		}
		if got := e.finish(job); got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, "change_guard_unavailable: ") {
			t.Fatalf("%s %s", got.Status, got.LastError)
		}
	})
	t.Run("a new claim starts again", func(t *testing.T) {
		e := newGuardEnv(t)
		if e.sh.recordGuardFailure(1, "a"); e.sh.recordGuardFailure(1, "b") != 1 {
			t.Fatal("count carried over")
		}
	})
	t.Run("missing base object", func(t *testing.T) {
		e := newGuardEnv(t)
		job := e.launch(e.job("gone").ID)
		e.exec(`UPDATE job_change_guards SET base_sha = ?`, testCommit)
		if got := e.finish(job); got.Status != store.StatusFailed || got.LastError != "change_guard_unavailable: reason=base_missing" {
			t.Fatalf("%s %s", got.Status, got.LastError)
		}
	})
}

func TestChangeGuardResultIsAtomic(t *testing.T) {
	e := newGuardEnv(t)
	job := e.launch(e.job("atomic").ID)
	pass := &store.ChangeGuardResult{Passed: true, Evidence: &changeguard.Evidence{}}
	e.exec(`CREATE TRIGGER refuse BEFORE UPDATE OF status ON jobs WHEN new.status = 'done' BEGIN SELECT RAISE(ABORT, 'no'); END`)
	if _, err := e.st.CompleteGuarded(e.ctx, job.ID, job.ClaimedBy, "x", nil, nil, nil, pass); err == nil {
		t.Fatal("completed")
	}
	if n := e.countRows(`SELECT count(*) FROM change_guard_results`); n != 0 {
		t.Fatal("an orphan pass was kept")
	}
	e.exec(`DROP TRIGGER refuse`)
	// A pass of an earlier claim does not complete the current one.
	e.exec(`INSERT INTO change_guard_results VALUES (?, 'earlier', 1, '{}', '')`, job.ID)
	if _, err := e.st.Complete(e.ctx, job.ID, job.ClaimedBy, "x"); !errors.Is(err, store.ErrChangeGuardRequired) {
		t.Fatalf("%v", err)
	}
	if _, err := e.st.CompleteGuarded(e.ctx, job.ID, "stale", "x", nil, nil, nil, pass); err == nil {
		t.Fatal("a lost claim wrote")
	}
}

// A run is judged cumulatively from the base of its first step.
func TestChangeGuardChain(t *testing.T) {
	setup := func(t *testing.T, id string) (*guardEnv, *store.ChainRun) {
		e := newGuardEnv(t)
		d := e.definition(id, 3, "codex")
		d.ChangeGuard = guardOf(t, `{"forbidden_paths":["go.sum"],"max_files_changed":1}`)
		return e, e.createDefinedRun(d)
	}
	current := func(e *guardEnv, run *store.ChainRun) *store.Job {
		s := e.snapshot(run.ID)
		if s.Job.Status != store.StatusQueued {
			e.t.Helper()
			e.t.Fatalf("no next step: %s %s %s %+v", s.Run.Status, s.Run.StopReason, s.Run.StopDetail, s.Step)
		}
		return e.launch(s.Job.ID)
	}
	t.Run("implement", func(t *testing.T) {
		e, run := setup(t, "guard-implement")
		job := current(e, run)
		e.write("go.sum", "x\n")
		e.commit("x")
		e.finish(job)
		e.sweep()
		mustStatus(t, e.run(run.ID), store.ChainRunStopped, store.ChainStopStepFailed)
		if len(e.steps(run.ID)) != 1 {
			t.Fatal("a review was created")
		}
	})
	t.Run("later steps", func(t *testing.T) {
		e, run := setup(t, "guard-fix")
		job := current(e, run)
		e.write("one", "1\n")
		e.commit("one")
		if got := e.finish(job); got.Status != store.StatusDone {
			t.Fatal(got.LastError)
		}
		e.sweep()
		base := e.base(job.ID)
		review := current(e, run)
		if e.base(review.ID) != base {
			t.Fatal("the review has another base")
		}
		st := e.snapshot(run.ID).Step
		writeVerdict(t, e.workdir, run.ID, st.Seq, verdictBodyAt(run.ID, st.Seq, st.VerdictNonce, "changes_needed", e.git("rev-parse", "HEAD")))
		if got := e.finish(review); got.Status != store.StatusDone {
			t.Fatal(got.LastError)
		}
		e.sweep()
		fix := current(e, run)
		e.write("two", "2\n")
		if got := e.finish(fix); got.Status != store.StatusFailed || !strings.Contains(got.LastError, "rule=max_files_changed") {
			t.Fatalf("%s %s", got.Status, got.LastError)
		}
	})
	t.Run("reported commit only", func(t *testing.T) {
		e, run := setup(t, "guard-reported")
		job := current(e, run)
		e.finish(job)
		e.sweep()
		review := current(e, run)
		head := e.git("rev-parse", "HEAD")
		e.write("go.sum", "x\n")
		e.commit("elsewhere")
		other := e.git("rev-parse", "HEAD")
		e.git("reset", "-q", "--hard", head)
		st := e.snapshot(run.ID).Step
		writeVerdict(t, e.workdir, run.ID, st.Seq, verdictBodyAt(run.ID, st.Seq, st.VerdictNonce, "ok_to_merge", other))
		if got := e.finish(review); got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, "change_guard_failed") {
			t.Fatalf("%s %s", got.Status, got.LastError)
		}
	})
}

func verdictBodyAt(runID string, seq int, nonce, verdict, commit string) string {
	return strings.Replace(verdictBody(runID, seq, nonce, verdict), testCommit, commit, 1)
}

func TestResumeChangeGuard(t *testing.T) {
	// The store-level helpers complete jobs without a shepherd, so their claims pass here.
	const autoPass = `CREATE TRIGGER auto_pass AFTER UPDATE OF status ON jobs WHEN new.status = 'claimed'
		BEGIN INSERT OR IGNORE INTO change_guard_results SELECT new.id, new.claimed_by, 1, '{}', ''
		WHERE EXISTS(SELECT 1 FROM job_change_guards WHERE job_id = new.id); END`
	stopped := func(t *testing.T, saveBase bool) (*resumeEnv, *store.ChainRun, string) {
		e := newResumeEnv(t, "off")
		base := e.head
		e.exec(autoPass)
		d := e.definition("guard-resume", 3, "codex")
		d.Version, d.PublishRepo, d.ReuseVerdictOnSameHead = 2, publishRepo, true
		d.Steps.Fix.Effort, d.Steps.Review.Effort = "high", "medium"
		d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
		d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
		d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
		d.ChangeGuard = guardOf(t, `{"forbidden_paths":["secret"]}`)
		r := e.createDefinedRun(d)
		if err := os.WriteFile(filepath.Join(e.workdir, "secret"), []byte("s\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		e.git("add", "secret")
		e.git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "secret")
		e.head = e.git("rev-parse", "HEAD")
		e.pr.state.Head = e.head
		// The steps run from the current head; the base is moved back before the resume, so
		// only the resume sees the forbidden file.
		e.exec(`INSERT INTO chain_change_bases (run_id, base_sha, repo_root, recorded_at) VALUES (?, ?, ?, '')`, r.ID, e.head, e.workdir)
		capturePublishTarget(e.chainEnv, r, 17)
		e.sweep()
		e.report(r.ID, "1-review.md", "findings\n")
		capturePublishReviewAt(e.chainEnv, r, 17, "changes_needed", e.head)
		e.sweep()
		e.failCurrent(r.ID)
		e.sweep()
		if saveBase {
			e.exec(`UPDATE chain_change_bases SET base_sha = ?`, base)
		} else {
			e.exec(`DELETE FROM chain_change_bases`)
		}
		return e, e.run(r.ID), base
	}
	refused := func(t *testing.T, e *resumeEnv, src *store.ChainRun, body map[string]any, code string) {
		t.Helper()
		runs := e.countRows(`SELECT count(*) FROM chain_runs`)
		dirs, _ := os.ReadDir(filepath.Join(e.workdir, ".qf-chain"))
		status, _, bad := e.resume(src.ID, body)
		after, _ := os.ReadDir(filepath.Join(e.workdir, ".qf-chain"))
		if status != http.StatusConflict || bad.Code != code || e.countRows(`SELECT count(*) FROM chain_runs`) != runs || len(after) != len(dirs) {
			t.Fatalf("HTTP %d %+v", status, bad)
		}
	}
	t.Run("no base", func(t *testing.T) {
		e, src, _ := stopped(t, false)
		e.pr.err = errors.New("GitHub must not be read")
		refused(t, e, src, map[string]any{"request_id": "g1"}, "change_base_unavailable")
	})
	t.Run("review", func(t *testing.T) {
		e, src, _ := stopped(t, true)
		refused(t, e, src, map[string]any{"request_id": "g2", "entry_step": "review"}, "change_guard_failed")
	})
	t.Run("fix moved to review by the head", func(t *testing.T) {
		e, src, _ := stopped(t, true)
		e.commit()
		refused(t, e, src, map[string]any{"request_id": "g3", "on_stale_checkpoint": "reverify"}, "change_guard_failed")
	})
	t.Run("fix moved to review by a report", func(t *testing.T) {
		e, src, _ := stopped(t, true)
		e.report(src.ID, "1-review.md", "edited\n")
		refused(t, e, src, map[string]any{"request_id": "g4", "on_stale_checkpoint": "reverify"}, "change_guard_failed")
	})
	t.Run("fix passes and inherits the base", func(t *testing.T) {
		e, src, base := stopped(t, true)
		got := e.mustResume(src.ID, "g5", nil)
		saved, err := e.st.GetChainChangeBase(e.ctx, got.Run.ID)
		if err != nil || saved == nil || saved.SHA != base {
			t.Fatalf("%+v %v", saved, err)
		}
		job := e.snapshot(got.Run.ID).Job
		g, err := e.st.GetJobChangeGuard(e.ctx, job.ID)
		if err != nil || g == nil || g.Base.SHA != base {
			t.Fatalf("%+v %v", g, err)
		}
	})
}
