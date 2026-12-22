package runtime

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/admission"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// fakeCodex keeps a per-session secret that only a resumed run can print (Issue #176).
const fakeCodex = `#!/bin/sh
state=$FAKE_STATE
resume= id= positional=0 skip= pinned=
for a in "$@"; do
  if [ -n "$skip" ]; then skip=; continue; fi
  case "$a" in
    exec) ;;
    resume) resume=1 ;;
    --model) skip=1; pinned=1 ;;
    -c) skip=1 ;;
    --*) ;;
    *) positional=$((positional + 1)); if [ -z "$id" ]; then id=$a; else last=$a; fi ;;
  esac
done
if [ "${FAKE_ARGUMENT:-}" ]; then prompt=$last; else prompt=$(cat); fi
if [ -n "$resume" ]; then
  if [ "$positional" -ne 2 ]; then echo "usage: unexpected arguments" >&2; exit 2; fi
  if [ ! -f "$state/$id" ]; then
    echo "Error: thread/resume: thread/resume failed: no rollout found for thread id $id" >&2
    exit 1
  fi
  echo "session id: $id" >&2
  cat "$state/$id"
else
  id=$(cat /proc/sys/kernel/random/uuid)
  echo "session id: $id" >&2
  head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$state/$id"
  if [ ! -f "$state/limited" ]; then
    : > "$state/limited"
    echo "usage_limit_reached" >&2
    exit 1
  fi
fi
case "$prompt" in *ok.txt*) echo done > ok.txt ;; esac
`

type sessionEnv struct {
	t                   *testing.T
	ctx                 context.Context
	cfg                 *config.Config
	st                  *store.Store
	launcher            *Launcher
	shepherd            *Shepherd
	home, state, dbPath string
}

func newSessionEnv(t *testing.T) *sessionEnv {
	t.Helper()
	home, state, bin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	fake := filepath.Join(bin, "codex")
	if err := os.WriteFile(fake, []byte(fakeCodex), 0o700); err != nil {
		t.Fatal(err)
	}
	yes := true
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{"w": {Transport: "local", OS: "linux", WorkdirRoot: filepath.Join(home, "agent-work"),
			Agents: map[string]config.HostAgentOverride{"codex": {Command: fake, Env: map[string]string{"FAKE_STATE": state}}}}},
		Agents: map[string]config.AgentConfig{"codex": {RateLimitPatterns: []string{"usage_limit_reached"}}},
		Pools:  map[string]config.PoolConfig{"codex": {Provider: "codex-usage", AppliesTo: []config.PoolTarget{{Agent: "codex"}}}},
		Quota: config.QuotaConfig{GateMode: config.GateModeEnforce,
			Cooldown: config.CooldownConfig{Enabled: &yes}, Requeue: config.RequeueConfig{Enabled: &yes}},
	}
	e := &sessionEnv{t: t, ctx: context.Background(), cfg: cfg, home: home, state: state}
	e.dbPath = filepath.Join(t.TempDir(), "fleet.db")
	st, err := store.Open(e.ctx, e.dbPath, store.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st
	// The claim of a requeued job asks the gate; keep its measurement healthy and current.
	adm := admission.New(admission.Options{
		Store: st, GateMode: config.GateModeEnforce, Pools: cfg.Pools, StaleAfter: 45 * time.Minute,
		LoadSnapshot: func() (*quota.Snapshot, error) {
			now := time.Now().UTC()
			reset := now.Add(24 * time.Hour)
			short := 90
			return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{"codex": {
				WeeklyRemainingPercent: 80, WeeklyResetAt: &reset, ShortRemainingPercent: &short, MeasuredAt: now}}}, nil
		},
	})
	st.SetRequeueGate(NewRequeueGate(adm, discardLogger()))
	ad := adapter.NewSSHAdapter(cfg, adapter.SSHAdapterOptions{Transport: adapter.NewLocalTransport(adapter.LocalTransportOptions{})})
	e.launcher = NewLauncher(LauncherOptions{Store: st, Adapter: ad, MaxClaimed: 1, Logger: discardLogger()})
	e.shepherd = NewShepherd(ShepherdOptions{Config: cfg, Store: st, Adapter: ad, Logger: discardLogger(),
		Evaluator: evaluator.NewTypedDecision(evaluator.TypedDecisionOptions{})})
	return e
}

func (e *sessionEnv) create(p store.CreateJobParams) *store.Job {
	e.t.Helper()
	p.RequestID, p.Title, p.Agent, p.Host = "r", "r", "codex", "w"
	if p.Model == "" {
		p.Model = "m1"
	}
	p.Instructions, p.AcceptanceCriteria = "write ok.txt", "file_nonempty: ok.txt"
	job, _, err := e.st.CreateJob(e.ctx, p)
	if err != nil {
		e.t.Fatal(err)
	}
	return job
}

// attempt launches the job through run.sh and lets the Shepherd settle it.
func (e *sessionEnv) attempt(id int64) *store.Job {
	e.t.Helper()
	if n := e.launcher.DrainOnce(e.ctx); n != 1 {
		j, _ := e.st.GetJob(e.ctx, id)
		e.t.Fatalf("launched %d jobs, want 1: %+v", n, j)
	}
	waitUntil(e.t, 20*time.Second, "job to leave claimed", func() bool {
		if err := e.shepherd.SweepOnce(e.ctx); err != nil {
			e.t.Fatal(err)
		}
		j, err := e.st.GetJob(e.ctx, id)
		return err == nil && j.Status != store.StatusClaimed
	})
	j, err := e.st.GetJob(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

// release lifts the rate-limit wait of a requeued job.
func (e *sessionEnv) release(job *store.Job) {
	e.t.Helper()
	if job.Status != store.StatusQueued || job.RateLimitRetries != 1 {
		e.t.Fatalf("job was not requeued: %+v", job)
	}
	if _, err := e.st.ClearCooldown(e.ctx, "codex"); err != nil {
		e.t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+e.dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		e.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(e.ctx, "UPDATE jobs SET retry_after = NULL WHERE id = ?", job.ID); err != nil {
		e.t.Fatal(err)
	}
}

// runFile returns the content of the only run artifact of that name, "" when absent.
func (e *sessionEnv) runFile(id int64, name string) string {
	e.t.Helper()
	base := filepath.Join(e.home, "agent-work", "job-"+strconv.FormatInt(id, 10), ".fleet", "runs", strconv.FormatInt(id, 10))
	paths, _ := filepath.Glob(filepath.Join(base, "*", name))
	paths2, _ := filepath.Glob(filepath.Join(base, name))
	paths = append(paths, paths2...)
	var newest string
	var at time.Time
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && info.ModTime().After(at) {
			newest, at = p, info.ModTime()
		}
	}
	if newest == "" {
		return ""
	}
	b, err := os.ReadFile(newest)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *sessionEnv) secret(session string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.state, session))
	if err != nil || len(b) == 0 {
		e.t.Fatalf("session %s has no secret: %v", session, err)
	}
	return string(b)
}

func TestResumeAfterRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name, resume, style, launch, source, launched string
	}{
		{name: "built-in stdin", source: store.SessionSourceCaptured, launched: "m1"},
		{name: "built-in argument", style: config.PromptStyleArgument, source: store.SessionSourceCaptured, launched: "m1"},
		{name: "explicit template with its own dash", resume: "codex exec resume --skip-git-repo-check {session_id} -",
			source: store.SessionSourceCaptured, launched: "m1"},
		{name: "launch without a model", launch: "codex exec --skip-git-repo-check", source: store.SessionSourceCapturedUnpinned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSessionEnv(t)
			ac := e.cfg.Agents["codex"]
			ac.Resume, ac.PromptStyle, ac.Launch = tc.resume, tc.style, tc.launch
			e.cfg.Agents["codex"] = ac
			if tc.style == config.PromptStyleArgument {
				e.cfg.Hosts["w"].Agents["codex"].Env["FAKE_ARGUMENT"] = "1"
			}
			job := e.create(store.CreateJobParams{})

			first := e.attempt(job.ID)
			e.release(first)
			if first.SessionID == "" || first.SessionSource != tc.source {
				t.Fatalf("session after first attempt: %q %q", first.SessionID, first.SessionSource)
			}
			secret := e.secret(first.SessionID)

			done := e.attempt(job.ID)
			if done.Status != store.StatusDone || done.SessionID != first.SessionID ||
				done.SessionSource != tc.source || done.LaunchedModel != tc.launched {
				t.Fatalf("second attempt: %+v", done)
			}
			script := e.runFile(job.ID, "run.sh")
			if !strings.Contains(script, "exec resume") || !strings.Contains(script, first.SessionID) {
				t.Fatalf("second run.sh does not resume:\n%s", script)
			}
			if log := e.runFile(job.ID, "agent.log"); !strings.Contains(log, secret) {
				t.Fatalf("context was not carried over: %q", log)
			}
			prompt := e.runFile(job.ID, "prompt.txt")
			if !strings.Contains(prompt, "automatic re-run 1") || !strings.Contains(prompt, "write ok.txt") ||
				!strings.Contains(prompt, "file_nonempty: ok.txt") {
				t.Fatalf("prompt of the re-run: %q", prompt)
			}
		})
	}
}

func TestResumeRejectedFallsBackToFreshRun(t *testing.T) {
	for _, tc := range []struct {
		name, launch, source, launched, record string
		forget                                 bool
	}{
		{name: "pinned fallback", forget: true, source: store.SessionSourceCaptured, launched: "m1", record: "fallback pinned"},
		{name: "unpinned fallback after template change", forget: true, launch: "codex exec --skip-git-repo-check",
			source: store.SessionSourceCapturedUnpinned, record: "fallback unpinned"},
		{name: "resume after template change", launch: "codex exec --skip-git-repo-check",
			source: store.SessionSourceCaptured, launched: "m1", record: "resume -"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSessionEnv(t)
			job := e.create(store.CreateJobParams{})
			first := e.attempt(job.ID)
			e.release(first)
			ac := e.cfg.Agents["codex"]
			ac.Launch = tc.launch
			e.cfg.Agents["codex"] = ac
			if tc.forget {
				if err := os.Remove(filepath.Join(e.state, first.SessionID)); err != nil {
					t.Fatal(err)
				}
			}

			done := e.attempt(job.ID)
			if done.Status != store.StatusDone || done.SessionSource != tc.source || done.LaunchedModel != tc.launched {
				t.Fatalf("second attempt: %+v", done)
			}
			if (done.SessionID == first.SessionID) == tc.forget {
				t.Fatalf("session ID: first %s, now %s", first.SessionID, done.SessionID)
			}
			// The record ends with the account fingerprint field (stage 6), which this test does not pin.
			rec := strings.TrimSpace(e.runFile(job.ID, "agent.launch"))
			if i := strings.LastIndex(rec, " acct="); i >= 0 {
				rec = rec[:i]
			}
			if !strings.HasSuffix(rec, tc.record) {
				t.Fatalf("agent.launch = %q, want %q", rec, tc.record)
			}
			rejected := e.runFile(job.ID, "agent.resume-rejected.log")
			if tc.forget != strings.Contains(rejected, "no rollout found for thread id "+first.SessionID) {
				t.Fatalf("rejected log = %q", rejected)
			}
		})
	}
}

// An ID given through the API that cannot be opened is replaced by the fresh run's ID.
func TestResumeRejectedAPISession(t *testing.T) {
	e := newSessionEnv(t)
	if err := os.WriteFile(filepath.Join(e.state, "limited"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const missing = "00000000-0000-0000-0000-000000000000"
	job := e.create(store.CreateJobParams{SessionID: missing})
	done := e.attempt(job.ID)
	if done.Status != store.StatusDone || done.SessionID == missing || done.SessionSource != store.SessionSourceCaptured ||
		done.LaunchedModel != "m1" {
		t.Fatalf("job: %+v", done)
	}
}

func TestSessionOutcome(t *testing.T) {
	ev := func(record, mode, pin, id string) adapter.Evidence {
		return adapter.Evidence{LaunchRecord: record, LaunchMode: mode, LaunchPinned: pin, SessionID: id}
	}
	model, none := "m1", ""
	captured := func(id, source string, m *string) store.JobSessionOutcome {
		return store.JobSessionOutcome{SessionID: id, SessionSource: source, LaunchedModel: m}
	}
	cleared := func(m *string) store.JobSessionOutcome {
		return store.JobSessionOutcome{ClearSession: true, LaunchedModel: m}
	}
	for _, tc := range []struct {
		name     string
		session  string
		ev       adapter.Evidence
		want     store.JobSessionOutcome
		required bool
	}{
		{"fresh pinned", "", ev("ok", "fresh", "pinned", "n"), captured("n", "captured", nil), false},
		{"fresh unpinned", "", ev("ok", "fresh", "unpinned", "n"), captured("n", "captured_unpinned", nil), false},
		{"fresh without ID", "", ev("ok", "fresh", "pinned", ""), store.JobSessionOutcome{}, false},
		{"fallback pinned", "o", ev("ok", "fallback", "pinned", "n"), captured("n", "captured", &model), true},
		{"fallback pinned without ID", "o", ev("ok", "fallback", "pinned", ""), cleared(&model), true},
		{"fallback unpinned", "o", ev("ok", "fallback", "unpinned", "n"), captured("n", "captured_unpinned", &none), true},
		{"fallback unpinned without ID", "o", ev("ok", "fallback", "unpinned", ""), cleared(&none), true},
		{"resume", "o", ev("ok", "resume", "", "n"), store.JobSessionOutcome{}, false},
		{"missing with session", "o", ev("missing", "", "", ""), cleared(&none), true},
		{"invalid with session", "o", ev("invalid", "", "", ""), cleared(&none), true},
		{"missing without session", "", ev("missing", "", "", ""), store.JobSessionOutcome{}, false},
		{"unsupported", "o", ev("unsupported", "", "", ""), store.JobSessionOutcome{}, false},
		{"not reported", "o", ev("", "", "", ""), store.JobSessionOutcome{}, false},
	} {
		got, required := sessionOutcome(&store.Job{Model: "m1", SessionID: tc.session}, tc.ev)
		same := got.SessionID == tc.want.SessionID && got.SessionSource == tc.want.SessionSource &&
			got.ClearSession == tc.want.ClearSession && (got.LaunchedModel == nil) == (tc.want.LaunchedModel == nil) &&
			(got.LaunchedModel == nil || *got.LaunchedModel == *tc.want.LaunchedModel)
		if !same || required != tc.required {
			t.Errorf("%s: got %+v required=%v", tc.name, got, required)
		}
	}
}

func TestChainFixInheritsSession(t *testing.T) {
	const session = "11111111-2222-3333-4444-555555555555"
	for _, tc := range []struct {
		name, source, launched string
		inherit                bool
	}{
		{"captured", store.SessionSourceCaptured, "gpt-6.2-sol", true},
		{"unpinned", store.SessionSourceCapturedUnpinned, "gpt-6.2-sol", false},
		{"API session", "", "gpt-6.2-sol", false},
		{"other launched model", store.SessionSourceCaptured, "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChainEnv(t, config.GateModeOff)
			d := e.definition("inherit", 0, "")
			d.Steps.Fix.Effort = "high"
			run := e.createDefinedRun(d)
			impl := e.claimCurrent(run.ID)
			if err := e.st.RecordJobSession(e.ctx, impl, store.JobSessionOutcome{
				SessionID: session, SessionSource: tc.source, LaunchedModel: &tc.launched,
				SessionEndpoint: "ep", SessionAccount: "acct",
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.st.CompleteWithArtifact(e.ctx, impl.ID, impl.ClaimedBy, "ok", nil); err != nil {
				t.Fatal(err)
			}
			e.sweep()
			if review := e.snapshot(run.ID).Job; review.SessionID != "" {
				t.Fatalf("review has a session: %+v", review)
			}
			e.finishCurrent(run.ID, "changes_needed")
			e.sweep()
			s := e.snapshot(run.ID)
			if s.Step.Step != store.ChainStepFix {
				t.Fatalf("step = %s", s.Step.Step)
			}
			want, wantSource := "", ""
			if tc.inherit {
				want, wantSource = session, store.SessionSourceInherited
				driver, err := adapter.ResolveDriver(nil, config.HostConfig{}, "codex")
				if err != nil {
					t.Fatal(err)
				}
				cmd, err := driver.BuildLaunchCommand(s.Job, "/tmp/work", "/tmp/prompt", "/tmp/log", false)
				if err != nil || !strings.Contains(cmd, "exec resume") || !strings.Contains(cmd, "model_reasoning_effort=high") {
					t.Fatalf("resume: %s %v", cmd, err)
				}
			}
			if s.Job.SessionID != want || s.Job.SessionSource != wantSource {
				t.Fatalf("fix session = %q %q", s.Job.SessionID, s.Job.SessionSource)
			}
			// T-B2-8: the endpoint and account go along with an inherited session, so the
			// fix attempt compares them when it launches.
			wantEP, wantAcct := "", ""
			if tc.inherit {
				wantEP, wantAcct = "ep", "acct"
			}
			if s.Job.SessionEndpoint != wantEP || s.Job.SessionAccount != wantAcct {
				t.Fatalf("fix endpoint/account = %q %q", s.Job.SessionEndpoint, s.Job.SessionAccount)
			}
		})
	}
}

func TestSessionOutcomeFreshOnlyKeepsStoredSession(t *testing.T) {
	job := &store.Job{Model: "m", SessionID: "old", SessionSource: store.SessionSourceInherited, FreshOnly: true}
	for _, ev := range []adapter.Evidence{
		{LaunchRecord: adapter.LaunchRecordOK, LaunchMode: adapter.LaunchModeFresh, LaunchPinned: adapter.LaunchPinnedYes, SessionID: "11111111-2222-3333-4444-555555555555"},
		{LaunchRecord: adapter.LaunchRecordMissing},
	} {
		out, required := sessionOutcome(job, ev)
		if required || out.SessionID != "" || out.ClearSession || out.LaunchedModel != nil {
			t.Fatalf("fresh-only outcome = %+v required=%v", out, required)
		}
	}
}

// T-B4-1: a fallback run's launch-time model comes from the attempt record, so a later change
// of the job's model or of the templates cannot rewrite what was planned.
func TestSessionOutcomeFallbackModelFromAttempt(t *testing.T) {
	job := &store.Job{Model: "changed-later", SessionID: "old", SessionSource: store.SessionSourceCaptured}
	ev := adapter.Evidence{LaunchRecord: adapter.LaunchRecordOK, LaunchMode: adapter.LaunchModeFallback, LaunchPinned: adapter.LaunchPinnedYes}
	att := &store.LaunchAttempt{LaunchAttemptInput: store.LaunchAttemptInput{FallbackPinned: true, FallbackModel: "planned"}}
	out, required := sessionOutcomeFor(job, ev, att)
	if !required || out.LaunchedModel == nil || *out.LaunchedModel != "planned" {
		t.Fatalf("with attempt: %+v required=%v", out, required)
	}
	// No attempt row (an attempt that began before the upgrade): the old rule.
	out, _ = sessionOutcomeFor(job, ev, nil)
	if out.LaunchedModel == nil || *out.LaunchedModel != "changed-later" {
		t.Fatalf("without attempt: %+v", out)
	}
}

// T-B2-10, T-B4-4: account_mismatch is decided from the attempt row's expected_account, so it
// does not depend on what the same attempt writes to jobs.session_account, and it is the same
// for a finished attempt (RecordJobSession) and an interrupted one (RequeueInterrupted).
func TestAccountMismatchFromAttemptRow(t *testing.T) {
	const old, fresh = "11111111-2222-3333-4444-555555555555", "99999999-2222-3333-4444-555555555555"
	for _, tc := range []struct {
		name     string
		ev       adapter.Evidence
		policy   string
		interupt bool
	}{
		{"fallback under another account", adapter.Evidence{LaunchMode: adapter.LaunchModeFallback, AccountFP: "acct-new"}, store.SessionPolicyAccountMismatch, false},
		{"same, interrupted", adapter.Evidence{LaunchMode: adapter.LaunchModeFallback, AccountFP: "acct-new"}, store.SessionPolicyAccountMismatch, true},
		{"fallback under the same account (CLI rejection)", adapter.Evidence{LaunchMode: adapter.LaunchModeFallback, AccountFP: "acct-old"}, "", false},
		{"fallback without a fingerprint", adapter.Evidence{LaunchMode: adapter.LaunchModeFallback}, "", false},
		{"resume", adapter.Evidence{LaunchMode: adapter.LaunchModeResume, AccountFP: "acct-new"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, _ := openTestStore(t, "acct")
			if _, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "j", Title: "j", Agent: "codex", Host: "w",
				SessionID: old, SessionSource: store.SessionSourceCaptured, SessionEndpoint: "ep", SessionAccount: "acct-old"}); err != nil {
				t.Fatal(err)
			}
			job, ok, err := st.Claim(ctx, 1)
			if err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
			nonce := store.ClaimNonce(job.ClaimedBy)
			if err := st.BeginLaunch(ctx, job, store.LaunchAttemptInput{Nonce: nonce, Fenced: true, PlannedMode: "resume",
				ResumeSessionID: old, EndpointFP: "ep2", ExpectedAccount: "acct-old"}); err != nil {
				t.Fatal(err)
			}
			if err := st.AcknowledgeLaunch(ctx, job); err != nil {
				t.Fatal(err)
			}
			ev := tc.ev
			ev.LaunchRecord, ev.LaunchPinned, ev.SessionID = adapter.LaunchRecordOK, adapter.LaunchPinnedYes, fresh
			out, _, err := attemptSessionOutcome(ctx, st, job, ev)
			if err != nil {
				t.Fatal(err)
			}
			if tc.interupt {
				if _, err := st.RequeueInterrupted(ctx, job, "acknowledged", out); err != nil {
					t.Fatal(err)
				}
			} else if err := st.RecordJobSession(ctx, job, out); err != nil {
				t.Fatal(err)
			}
			a, err := st.LaunchAttempt(ctx, job.ID, nonce)
			if err != nil {
				t.Fatal(err)
			}
			if a.SessionPolicy != tc.policy || a.AccountFP != tc.ev.AccountFP {
				t.Fatalf("attempt policy=%q account_fp=%q, want %q / %q", a.SessionPolicy, a.AccountFP, tc.policy, tc.ev.AccountFP)
			}
			got, _ := st.GetJob(ctx, job.ID)
			if tc.ev.LaunchMode == adapter.LaunchModeFallback && (got.SessionID != fresh || got.SessionEndpoint != "ep2" || got.SessionAccount != tc.ev.AccountFP) {
				t.Fatalf("job session: %+v", got)
			}
		})
	}
}
