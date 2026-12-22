package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const otherCommit = "1111111111111111111111111111111111111111"

// originAdapter answers the one worker command of the preconditions.
type originAdapter struct {
	*adapter.MockAdapter
	mu       sync.Mutex
	origin   string
	exit     int
	err      error
	commands []string
}

type originFA struct {
	adapter.FileAccess
	a *originAdapter
}

func (a *originAdapter) FileAccessFor(*store.Job) (adapter.FileAccess, error) {
	return originFA{a: a}, nil
}

func (f originFA) RunCommand(_ context.Context, command string) (adapter.ExecResult, error) {
	f.a.mu.Lock()
	defer f.a.mu.Unlock()
	f.a.commands = append(f.a.commands, command)
	return adapter.ExecResult{ExitCode: f.a.exit, Stdout: f.a.origin + "\n"}, f.a.err
}

type preEnv struct {
	*chainEnv
	gh       *fakeGitHub
	cfg      *config.Config
	ad       *originAdapter
	l        *Launcher
	notifier *checkedNotifier
	clock    time.Time
}

func newPreEnv(t *testing.T) *preEnv {
	e := &preEnv{
		chainEnv: newChainEnv(t, config.GateModeOff), gh: &fakeGitHub{status: 200}, cfg: stateConfig(t),
		ad:       &originAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{}), origin: "git@github.com:O/R.git"},
		notifier: &checkedNotifier{}, clock: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
	}
	e.cfg.StateChecks.PreconditionsEnabled = true
	e.gh.body = repoJSON(`"pullRequest":` + prJSON(32, false))
	e.boot()
	return e
}

func (e *preEnv) boot() {
	e.st.SetPreconditionClockForTest(func() time.Time { return e.clock })
	e.l = NewLauncher(LauncherOptions{Config: e.cfg, Store: e.st, Adapter: e.ad, MaxClaimed: 10,
		Now: func() time.Time { return e.clock }, Logger: discardLogger()})
	e.l.stateGitHub.http.Transport = e.gh
	e.l.recheckDelay = 0
}

const prCondition = `{"kind":"github_pr","repo":"o/r","pr":32,"state":"OPEN","head_branch":"fix/x","head_sha":"` + testCommit + `"}`
const workdirCondition = `{"kind":"workdir_repo","repo":"o/r"}`

func (e *preEnv) job(reqID string, conditions ...string) *store.Job {
	e.t.Helper()
	p := store.CreateJobParams{RequestID: reqID, Title: reqID, Agent: "codex", Workdir: filepath.Join(e.workdir, reqID)}
	if len(conditions) > 0 {
		parsed, err := statecheck.ParsePreconditions([]byte("[" + strings.Join(conditions, ",") + "]"))
		if err != nil {
			e.t.Fatal(err)
		}
		p.Preconditions, p.PreconditionBy = parsed, "owner"
	}
	job, _, err := e.st.CreateJob(e.ctx, p)
	if err != nil {
		e.t.Fatal(err)
	}
	return job
}

func (e *preEnv) get(id int64) (*store.Job, *store.JobPreconditions) {
	e.t.Helper()
	job, err := e.st.GetJob(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	pre, err := e.st.GetJobPreconditions(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return job, pre
}

func (e *preEnv) attempts(id int64) int {
	e.t.Helper()
	var n int
	if err := e.raw().QueryRow(`SELECT count(*) FROM launch_attempts WHERE job_id=?`, id).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestNoPreconditionsUnchanged(t *testing.T) {
	e := newPreEnv(t)
	job := e.job("plain")
	if n := e.l.DrainOnce(e.ctx); n != 1 {
		t.Fatalf("launched %d", n)
	}
	if e.gh.count() != 0 || len(e.ad.commands) != 0 {
		t.Fatal("a job without preconditions was observed")
	}
	if _, pre := e.get(job.ID); pre != nil {
		t.Fatal("row added")
	}
}

func TestPreconditionPassLaunches(t *testing.T) {
	e := newPreEnv(t)
	job := e.job("pass", workdirCondition, prCondition)
	if n := e.l.DrainOnce(e.ctx); n != 1 || e.ad.LaunchCalls(job.ID) != 1 {
		t.Fatalf("launched %d", n)
	}
	got, pre := e.get(job.ID)
	if got.Status != store.StatusClaimed || pre.State != store.PreconditionPassed {
		t.Fatalf("%s %+v", got.Status, pre)
	}
	if !slices.Equal(e.ad.commands, []string{"git remote get-url origin"}) {
		t.Fatalf("commands %v", e.ad.commands)
	}
}

func TestPreconditionStaleDoesNotLaunch(t *testing.T) {
	pr := func(mutate func(string) string) string { return repoJSON(`"pullRequest":` + mutate(prJSON(32, false))) }
	replace := func(a, b string) func(string) string {
		return func(s string) string { return strings.Replace(s, a, b, 1) }
	}
	branch := `{"kind":"github_branch","repo":"o/r","branch":"fix/x"}`
	for _, tc := range []struct {
		name, condition, body, origin, code string
		reason                              statecheck.Reason
	}{
		{"merged", prCondition, pr(replace(`"OPEN"`, `"MERGED"`)), "", "stale_target", statecheck.ReasonState},
		{"closed", prCondition, pr(replace(`"OPEN"`, `"CLOSED"`)), "", "stale_target", statecheck.ReasonState},
		{"head", prCondition, pr(replace(testCommit, otherCommit)), "", "stale_target", statecheck.ReasonHeadSHA},
		{"branch", prCondition, pr(replace(`fix/x`, `fix/y`)), "", "stale_target", statecheck.ReasonHeadBranch},
		{"deleted", branch, repoJSON(`"ref":null`), "", "stale_target", statecheck.ReasonRefMissing},
		{"workdir", workdirCondition, "", "https://user:secret@github.com/o/other", "workdir_repo_mismatch", statecheck.ReasonWorkdirRepo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPreEnv(t)
			e.gh.body = tc.body
			if tc.origin != "" {
				e.ad.origin = tc.origin
			}
			job := e.job(tc.name, tc.condition)
			if n := e.l.DrainOnce(e.ctx); n != 0 || e.ad.LaunchCalls(job.ID) != 0 || e.attempts(job.ID) != 0 {
				t.Fatalf("launched %d", n)
			}
			got, pre := e.get(job.ID)
			if got.Status != store.StatusCancelled || pre.Code != tc.code || pre.Reason != tc.reason {
				t.Fatalf("%s %+v", got.Status, pre)
			}
			if want := tc.code + ": job="; !strings.HasPrefix(got.LastError, want) || !strings.HasSuffix(got.LastError, string(tc.reason)) {
				t.Fatalf("last_error %q", got.LastError)
			}
			evidence, _ := e.st.ListPreconditionEvidence(e.ctx, job.ID)
			raw, _ := json.Marshal(evidence)
			if len(evidence) != 1 || strings.Contains(string(raw), "secret") {
				t.Fatalf("evidence %s", raw)
			}
			// The last job went stale: the report must still be sent, once.
			r := NewReconciler(ReconcilerOptions{Store: e.st, Adapter: e.ad, Notifier: e.notifier,
				Now: func() time.Time { return e.clock }, Logger: discardLogger()})
			for range 2 {
				if err := r.ReconcileOnce(e.ctx); err != nil {
					t.Fatal(err)
				}
			}
			reports := e.notifier.Reports()
			if len(reports) != 1 || reports[0].Kind != "precondition_stale" || reports[0].EventID == "" {
				t.Fatalf("reports %+v", reports)
			}
			// A requeue evaluates again with a new key.
			if _, err := e.st.Requeue(e.ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if _, pre := e.get(job.ID); pre.State != store.PreconditionPending || pre.Code != "" || pre.Generation != 1 {
				t.Fatalf("after requeue %+v", pre)
			}
			e.l.DrainOnce(e.ctx)
			if err := r.ReconcileOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
			if reports := e.notifier.Reports(); len(reports) != 2 || reports[0].EventID == reports[1].EventID {
				t.Fatalf("reports %+v", reports)
			}
		})
	}
}

func TestPreconditionUnavailableWaits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(e *preEnv)
		cond  string
		want  statecheck.Reason
	}{
		{"server", func(e *preEnv) { e.gh.status = 500 }, prCondition, statecheck.ReasonServer},
		{"unauthorized", func(e *preEnv) { e.gh.status = 401 }, prCondition, statecheck.ReasonAuth},
		{"forbidden", func(e *preEnv) { e.gh.status = 403 }, prCondition, statecheck.ReasonForbidden},
		{"not found", func(e *preEnv) { e.gh.status = 404 }, prCondition, statecheck.ReasonRepoUnconfirmed},
		{"rate", func(e *preEnv) { e.gh.status = 429 }, prCondition, statecheck.ReasonRateLimited},
		{"bad json", func(e *preEnv) { e.gh.body = "{" }, prCondition, statecheck.ReasonResponseInvalid},
		{"node id", func(e *preEnv) { e.gh.body = strings.Replace(e.gh.body, "R_1", "R_2", 1) }, prCondition, statecheck.ReasonRepoID},
		{"no key", func(e *preEnv) { e.l.stateGitHub.settings.PrivateKeyFile = "/nonexistent" }, prCondition, statecheck.ReasonAuth},
		{"revoked", func(e *preEnv) { e.cfg.StateChecks.PreconditionsEnabled = false }, prCondition, statecheck.ReasonGrantRevoked},
		{"ssh", func(e *preEnv) { e.ad.err = errors.New("connection lost") }, workdirCondition, statecheck.ReasonWorkdirUnreadable},
		{"alias", func(e *preEnv) { e.ad.origin = "gh-alias:o/r.git" }, workdirCondition, statecheck.ReasonWorkdirUnrecognized},
		{"no origin", func(e *preEnv) { e.ad.exit = 2 }, workdirCondition, statecheck.ReasonWorkdirUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPreEnv(t)
			tc.setup(e)
			job := e.job("w", tc.cond)
			if n := e.l.DrainOnce(e.ctx); n != 0 || e.ad.LaunchCalls(job.ID) != 0 {
				t.Fatalf("launched %d", n)
			}
			got, pre := e.get(job.ID)
			if got.Status != store.StatusQueued || got.Attempts != 0 || pre.State != store.PreconditionWaiting ||
				pre.Reason != tc.want || pre.NextAttemptAt <= e.clock.Unix() {
				t.Fatalf("%s attempts=%d %+v", got.Status, got.Attempts, pre)
			}
		})
	}
}

func TestPreconditionBackoffAndRecovery(t *testing.T) {
	e := newPreEnv(t)
	e.gh.status = 503
	first, second := e.job("first", prCondition), e.job("second", prCondition)
	plain := e.job("plain")
	if n := e.l.DrainOnce(e.ctx); n != 1 || e.ad.LaunchCalls(plain.ID) != 1 {
		t.Fatalf("launched %d", n)
	}
	// An App-wide failure delays the other GitHub job in the same pass, without a failure count.
	_, p1 := e.get(first.ID)
	_, p2 := e.get(second.ID)
	if e.gh.count() != 1 || p1.Failures != 1 || p2.Failures != 0 || p2.State != store.PreconditionPending ||
		p2.NextAttemptAt != e.clock.Add(time.Minute).Unix() {
		t.Fatalf("queries=%d %+v %+v", e.gh.count(), p1, p2)
	}
	next, err := e.st.NextPreconditionAttempt(e.ctx, e.clock)
	if err != nil || !next.Equal(e.clock.Add(time.Minute)) {
		t.Fatal(next, err)
	}
	e.gh.status = 200
	e.clock = e.clock.Add(time.Minute)
	if n := e.l.DrainOnce(e.ctx); n != 2 {
		t.Fatalf("recovered %d", n)
	}
}

// A push that has not reached the read side yet is read again.
func TestPreconditionRecheck(t *testing.T) {
	e := newPreEnv(t)
	good := e.gh.body
	old := strings.Replace(good, testCommit, otherCommit, 1)
	e.l.stateGitHub.http.Transport = &sequenceGitHub{fakeGitHub: e.gh, bodies: []string{old, good}}
	job := e.job("lag", prCondition)
	if n := e.l.DrainOnce(e.ctx); n != 1 || e.ad.LaunchCalls(job.ID) != 1 || e.gh.count() != 2 {
		t.Fatalf("launched %d queries %d", n, e.gh.count())
	}
}

type sequenceGitHub struct {
	*fakeGitHub
	bodies []string
}

func (s *sequenceGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/access_tokens") && len(s.bodies) > 0 {
		s.set(200, nil, s.bodies[0])
		s.bodies = s.bodies[1:]
	}
	return s.fakeGitHub.RoundTrip(r)
}

func TestPreconditionFirstLaunchScope(t *testing.T) {
	e := newPreEnv(t)
	cond := strings.Replace(prCondition, `"state":"OPEN"`, `"state":"OPEN","head_sha_scope":"first_launch"`, 1)
	job := e.job("relaunch", cond)
	if n := e.l.DrainOnce(e.ctx); n != 1 {
		t.Fatalf("launched %d", n)
	}
	claimed, _ := e.get(job.ID)
	if _, err := e.st.ResolveStoppedClaim(e.ctx, job.ID, claimed.ClaimedBy); err != nil {
		t.Fatal(err)
	}
	// The job pushed its own commit before it was requeued.
	e.gh.body = strings.Replace(e.gh.body, testCommit, otherCommit, 1)
	if n := e.l.DrainOnce(e.ctx); n != 1 {
		t.Fatalf("relaunched %d", n)
	}
}

// BeginLaunch is the gate: no path around the evaluation starts a CLI.
func TestPreconditionGate(t *testing.T) {
	e := newPreEnv(t)
	job := e.job("gate", prCondition)
	claimed, ok, err := e.st.ClaimForLaunch(e.ctx, 10)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	launch := func() error {
		return e.st.BeginLaunch(e.ctx, claimed, store.LaunchAttemptInput{Nonce: store.ClaimNonce(claimed.ClaimedBy)})
	}
	refused := func(label string) {
		t.Helper()
		if err := launch(); !errors.Is(err, store.ErrPreconditionRequired) {
			t.Fatalf("%s: %v", label, err)
		}
		if e.attempts(job.ID) != 0 {
			t.Fatalf("%s: attempt written", label)
		}
	}
	refused("not evaluated")
	if err := e.st.BeginPreconditions(e.ctx, claimed); err != nil {
		t.Fatal(err)
	}
	refused("evaluating")
	if _, err := e.st.FinishPreconditions(e.ctx, claimed, store.PreconditionOutcome{Result: statecheck.ResultPass}); err != nil {
		t.Fatal(err)
	}
	e.clock = e.clock.Add(61 * time.Second)
	refused("expired")
	e.clock = e.clock.Add(-61 * time.Second)
	e.exec(`UPDATE job_preconditions SET claim_token='other'`)
	refused("another claim")
	e.exec(`UPDATE job_preconditions SET claim_token=?`, claimed.ClaimedBy)
	if err := launch(); err != nil {
		t.Fatal(err)
	}
	// A late result of the same claim writes nothing.
	if _, err := e.st.AbandonPreconditions(e.ctx, claimed); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("abandon after launch: %v", err)
	}
}

func TestPreconditionExternalClaim(t *testing.T) {
	e := newPreEnv(t)
	checked := e.job("checked", prCondition)
	plain := e.job("plain")
	if _, _, err := e.st.ClaimByID(e.ctx, checked.ID, 10); !errors.Is(err, store.ErrPreconditionRequiresLauncher) {
		t.Fatal(err)
	}
	job, ok, err := e.st.Claim(e.ctx, 10)
	if err != nil || !ok || job.ID != plain.ID {
		t.Fatal(job, ok, err)
	}
	if got, _ := e.get(checked.ID); got.Attempts != 0 {
		t.Fatal("attempts consumed")
	}
}

func TestPreconditionReconcilerPhases(t *testing.T) {
	for _, started := range []bool{true, false} {
		e := newPreEnv(t)
		job := e.job("phase", prCondition)
		claimed, ok, err := e.st.ClaimForLaunch(e.ctx, 10)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		if started {
			if err := e.st.BeginPreconditions(e.ctx, claimed); err != nil {
				t.Fatal(err)
			}
		}
		now := e.clock.Add(time.Minute)
		if !started {
			now = time.Now().Add(24 * time.Hour)
		}
		r := NewReconciler(ReconcilerOptions{Store: e.st, Adapter: e.ad, Notifier: e.notifier,
			Now: func() time.Time { return now }, Logger: discardLogger()})
		if err := r.ReconcileOnce(e.ctx); err != nil {
			t.Fatal(err)
		}
		if started {
			if got, _ := e.get(job.ID); got.Status != store.StatusClaimed {
				t.Fatalf("taken back too early: %s", got.Status)
			}
			now = e.clock.Add(2 * time.Minute)
			if err := r.ReconcileOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
		}
		got, pre := e.get(job.ID)
		if got.Status != store.StatusQueued || e.ad.TotalStatusCalls() != 0 || e.ad.CollectCalls(job.ID) != 0 {
			t.Fatalf("started=%v: %s status calls %d", started, got.Status, e.ad.TotalStatusCalls())
		}
		if started && (pre.Reason != statecheck.ReasonCheckInterrupted || got.Attempts != 0) {
			t.Fatalf("%+v attempts %d", pre, got.Attempts)
		}
	}
}

// A v1 chain resolves the reviewed commit into the fix step and stops as cancelled when it
// is no longer the head.
func TestPreconditionChain(t *testing.T) {
	e := newPreEnv(t)
	d := e.definition("pre-chain", 3, "")
	parsed, err := statecheck.ParsePreconditions([]byte(`[{"kind":"github_pr","repo":"o/r","pr":32,"state":"OPEN","head_sha":{"from":"verdict.reviewed_commit"}}]`))
	if err != nil {
		t.Fatal(err)
	}
	d.Steps.Fix.Preconditions = parsed
	run := e.createDefinedRun(d)
	e.finishCurrent(run.ID, "")
	e.sweep()
	e.finishCurrent(run.ID, store.ChainBranchChangesNeeded)
	e.sweep()
	snap := e.snapshot(run.ID)
	pre, err := e.st.GetJobPreconditions(e.ctx, snap.Job.ID)
	if err != nil || pre == nil || pre.Registrant != "owner" || pre.Checks[0].HeadSHA.SHA != testCommit {
		t.Fatalf("%+v %v", pre, err)
	}
	e.gh.body = repoJSON(`"pullRequest":` + strings.Replace(prJSON(32, false), testCommit, otherCommit, 1))
	if n := e.l.DrainOnce(e.ctx); n != 0 {
		t.Fatalf("launched %d", n)
	}
	e.sweep()
	got := e.run(run.ID)
	if got.Status != store.ChainRunStopped || got.StopReason != store.ChainStopStaleTarget ||
		store.ChainOutcome(got.Status, got.StopReason) != "cancelled" {
		t.Fatalf("%s %s", got.Status, got.StopReason)
	}
}

func TestPreconditionReferenceUnavailable(t *testing.T) {
	d := newPreEnv(t).definition("refs", 3, "")
	parsed, err := statecheck.ParsePreconditions([]byte(`[{"kind":"github_pr","repo":"o/r","pr":1,"state":"OPEN","head_sha":{"from":"verdict.reviewed_commit"}}]`))
	if err != nil {
		t.Fatal(err)
	}
	d.Steps.Fix.Preconditions = parsed
	_, err = chain.BuildStepParams(d, chain.StepInput{Run: &store.ChainRun{ID: "r", Owner: "owner"}, Step: store.ChainStepFix})
	if !errors.Is(err, chain.ErrPreconditionReference) {
		t.Fatal(err)
	}
}
