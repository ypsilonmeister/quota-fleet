package runtime

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// fakeGitHub answers the token request and the fixed query.
type fakeGitHub struct {
	mu      sync.Mutex
	queries int
	status  int
	header  http.Header
	body    string
}

func (f *fakeGitHub) set(status int, header http.Header, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.header, f.body = status, header, body
}

func (f *fakeGitHub) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries
}

func (f *fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, header http.Header, body string) (*http.Response, error) {
		if header == nil {
			header = http.Header{}
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	if r.URL.Host != "api.github.com" {
		return nil, errors.New("unexpected destination")
	}
	if strings.HasSuffix(r.URL.Path, "/access_tokens") {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "write") {
			return nil, errors.New("write permission requested")
		}
		return reply(201, nil, `{"token":"t"}`)
	}
	f.queries++
	return reply(f.status, f.header, f.body)
}

func prJSON(number int, draft bool) string {
	return `{"number":` + strconv.Itoa(number) + `,"state":"OPEN","isDraft":` + strconv.FormatBool(draft) +
		`,"headRefOid":"` + testCommit + `","headRefName":"fix/x","mergeable":"MERGEABLE","headRepository":{"id":"R_1"}}`
}

func repoJSON(fields string) string {
	return `{"data":{"repository":{"id":"R_1",` + fields + `}}}`
}

func stateConfig(t *testing.T) *config.Config {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &config.Config{
		API: config.APIConfig{Tokens: []config.APITokenConfig{{Name: "owner", Token: "x", Scopes: []string{config.ScopeRegister, config.ScopeRead}}}},
		StateChecks: config.StateChecksConfig{Enabled: true, AppID: 1, InstallationID: 2, PrivateKeyFile: path,
			Repositories: map[string]config.StateCheckRepository{"o/r": {NodeID: "R_1", RegisterTokens: []string{"owner"}}}},
	}
}

type countingAdapter struct {
	localFAAdapter
	mu       sync.Mutex
	collects int
}

func (a *countingAdapter) CollectEvidence(ctx context.Context, job *store.Job) (adapter.Evidence, error) {
	a.mu.Lock()
	a.collects++
	a.mu.Unlock()
	return a.localFAAdapter.CollectEvidence(ctx, job)
}

type countingEvaluator struct {
	evaluator.Evaluator
	mu sync.Mutex
	n  int
}

func (c *countingEvaluator) Evaluate(ctx context.Context, job *store.Job, ev adapter.Evidence) (evaluator.Result, error) {
	c.mu.Lock()
	c.n++
	c.mu.Unlock()
	return c.Evaluator.Evaluate(ctx, job, ev)
}

type stateEnv struct {
	*chainEnv
	gh   *fakeGitHub
	cfg  *config.Config
	ad   *countingAdapter
	eval *countingEvaluator
	sh   *Shepherd
}

func newStateEnv(t *testing.T) *stateEnv {
	e := &stateEnv{
		chainEnv: newChainEnv(t, config.GateModeOff), gh: &fakeGitHub{status: 200}, cfg: stateConfig(t),
		ad:   &countingAdapter{localFAAdapter: localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})}},
		eval: &countingEvaluator{Evaluator: evaluator.NewAlwaysPass()},
	}
	e.restart()
	return e
}

// restart replaces the Shepherd, as a process restart does.
func (e *stateEnv) restart() {
	e.sh = NewShepherd(ShepherdOptions{
		Config: e.cfg, Store: e.st, Adapter: e.ad, Evaluator: e.eval, Notifier: &recordingNotifier{},
		Now: e.nowFn, Logger: discardLogger(),
	})
	e.sh.stateGitHub.http.Transport = e.gh
}

func (e *stateEnv) finish(job *store.Job) *store.Job {
	e.t.Helper()
	e.sh.finishExitedJob(e.ctx, job, adapter.RunState{State: adapter.StateExited})
	e.sh.WaitStateChecks()
	got, err := e.st.GetJob(e.ctx, job.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *stateEnv) checkedJob(reqID string) *store.Job {
	e.t.Helper()
	checks, err := statecheck.Parse([]byte(`[{"kind":"github_pr","repo":"o/r","pr":32,"state":"OPEN","is_draft":false,"head_sha":"` + testCommit + `"}]`))
	if err != nil {
		e.t.Fatal(err)
	}
	job, _, err := e.st.CreateJob(e.ctx, store.CreateJobParams{RequestID: reqID, Title: "publish", Agent: "codex",
		Workdir: e.workdir, StateChecks: checks, StateCheckBy: "owner"})
	if err != nil {
		e.t.Fatal(err)
	}
	claimed, ok, err := e.st.ClaimByID(e.ctx, job.ID, 100)
	if err != nil || !ok {
		e.t.Fatal(ok, err)
	}
	return claimed
}

func (e *stateEnv) evidence(jobID int64) []statecheck.Evidence {
	e.t.Helper()
	raw, err := e.st.ListStateEvidence(e.ctx, jobID)
	if err != nil {
		e.t.Fatal(err)
	}
	out := make([]statecheck.Evidence, len(raw))
	for i := range raw {
		if err := json.Unmarshal(raw[i], &out[i]); err != nil {
			e.t.Fatal(err)
		}
	}
	return out
}

func TestStateCheckDecidesDone(t *testing.T) {
	e := newStateEnv(t)

	job := e.checkedJob("pass")
	if _, err := e.st.Complete(e.ctx, job.ID, job.ClaimedBy, "manual"); !errors.Is(err, store.ErrStateCheckRequired) {
		t.Fatalf("manual complete: %v", err)
	}
	if _, err := e.st.CompleteWithArtifact(e.ctx, job.ID, job.ClaimedBy, "manual", nil); !errors.Is(err, store.ErrStateCheckRequired) {
		t.Fatalf("artifact complete: %v", err)
	}
	e.gh.set(200, nil, repoJSON(`"pullRequest":`+prJSON(32, false)))
	if got := e.finish(job); got.Status != store.StatusDone || !strings.Contains(got.ResultText, "check=1 result=pass reason=ok") {
		t.Fatalf("pass: %s %q %q", got.Status, got.ResultText, got.LastError)
	}

	job = e.checkedJob("draft")
	e.gh.set(200, nil, repoJSON(`"pullRequest":`+prJSON(32, true)))
	got := e.finish(job)
	if got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, statecheck.FailMismatch) ||
		!strings.Contains(got.ResultText, "reason=draft_mismatch") || strings.Contains(got.ResultText, testCommit) {
		t.Fatalf("draft: %s %q %q", got.Status, got.ResultText, got.LastError)
	}
	ev := e.evidence(job.ID)
	if len(ev) != 1 || ev[0].Schema != statecheck.EvidenceSchema || ev[0].Location != "serve" ||
		ev[0].Checks[0].Observed.PR == nil || !ev[0].Checks[0].Observed.PR.IsDraft || *ev[0].Checks[0].Expected.IsDraft {
		t.Fatalf("evidence: %+v", ev)
	}

	job = e.checkedJob("missing")
	e.gh.set(200, nil, `{"data":{"repository":{"id":"R_1","pullRequest":null}},"errors":[{"type":"NOT_FOUND","path":["repository","pullRequest"],"message":"secret text"}]}`)
	got = e.finish(job)
	if got.Status != store.StatusFailed || !strings.Contains(got.ResultText, "reason=pr_missing") {
		t.Fatalf("missing: %s %q", got.Status, got.ResultText)
	}
	raw, _ := e.st.ListStateEvidence(e.ctx, job.ID)
	if strings.Contains(string(raw[0]), "secret text") {
		t.Fatal("free-form error text was stored")
	}

	for name, tc := range map[string]struct {
		status int
		body   string
		reason statecheck.Reason
	}{
		"hidden":    {404, `{}`, statecheck.ReasonRepoUnconfirmed},
		"auth":      {401, `{}`, statecheck.ReasonAuth},
		"redirect":  {302, ``, statecheck.ReasonResponseInvalid},
		"too large": {200, strings.Repeat(" ", maxStateResponseBytes+1), statecheck.ReasonResponseInvalid},
		"other id":  {200, `{"data":{"repository":{"id":"R_2","pullRequest":` + prJSON(32, false) + `}}}`, statecheck.ReasonRepoID},
		"no repo":   {200, `{"data":{"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`, statecheck.ReasonRepoUnconfirmed},
		"partial":   {200, `{"data":{"repository":{"id":"R_1","pullRequest":` + prJSON(32, false) + `}},"errors":[{"type":"SOMETHING"}]}`, statecheck.ReasonResponseInvalid},
	} {
		job := e.checkedJob(name)
		e.gh.set(tc.status, nil, tc.body)
		got := e.finish(job)
		if got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, statecheck.FailUnavailable) ||
			!strings.Contains(got.ResultText, "reason="+string(tc.reason)) {
			t.Fatalf("%s: %s %q %q", name, got.Status, got.LastError, got.ResultText)
		}
	}

	job = e.checkedJob("revoked")
	queries := e.gh.count()
	e.cfg.StateChecks.Enabled = false
	if got := e.finish(job); got.Status != store.StatusFailed || !strings.Contains(got.LastError, "grant_revoked") || e.gh.count() != queries {
		t.Fatalf("revoked: %s %q", got.Status, got.LastError)
	}
}

func TestStateCheckRetryKeepsEvaluationAndBudget(t *testing.T) {
	e := newStateEnv(t)
	job := e.checkedJob("retry")
	e.gh.set(502, nil, ``)
	if got := e.finish(job); got.Status != store.StatusClaimed {
		t.Fatalf("first attempt: %s", got.Status)
	}
	// Waiting: neither evidence collection, evaluation nor GitHub is repeated.
	e.finish(job)
	if e.eval.n != 1 || e.ad.collects != 1 || e.gh.count() != 1 {
		t.Fatalf("waiting repeated work: eval=%d collect=%d queries=%d", e.eval.n, e.ad.collects, e.gh.count())
	}
	e.now = e.now.Add(5 * time.Second)
	e.restart()
	e.finish(job)
	e.now = e.now.Add(14 * time.Second)
	e.finish(job)
	if e.gh.count() != 2 {
		t.Fatalf("third attempt started early: %d", e.gh.count())
	}
	e.now = e.now.Add(time.Second)
	e.restart()
	got := e.finish(job)
	if got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, statecheck.FailUnavailable) ||
		e.gh.count() != 3 || e.eval.n != 1 || e.ad.collects != 1 || len(e.evidence(job.ID)) != 3 {
		t.Fatalf("exhaustion: %s %q queries=%d eval=%d collect=%d", got.Status, got.LastError, e.gh.count(), e.eval.n, e.ad.collects)
	}

	// An expired lease of the last attempt (crash) is settled without another query.
	job = e.checkedJob("crash")
	if err := e.st.PrepareStateEvaluation(e.ctx, job.ID, job.ClaimedBy, store.StatePrepared{ResultText: "overall: PASS"}); err != nil {
		t.Fatal(err)
	}
	var stale *store.StateAttempt
	for range statecheck.MaxAttempts {
		tr, err := e.st.BeginStateAttempt(e.ctx, job.ID, job.ClaimedBy, e.now)
		if err != nil || tr.Attempt == nil {
			t.Fatal(tr, err)
		}
		if again, err := e.st.BeginStateAttempt(e.ctx, job.ID, job.ClaimedBy, e.now); err != nil || again.Attempt != nil {
			t.Fatal("a live lease was taken twice", err)
		}
		stale = tr.Attempt
		e.now = e.now.Add(time.Minute)
	}
	if _, err := e.st.FinishStateAttempt(e.ctx, stale, store.StateOutcome{}, e.now); !errors.Is(err, store.ErrStateAttemptStale) {
		t.Fatalf("expired result accepted: %v", err)
	}
	queries := e.gh.count()
	if got := e.finish(job); got.Status != store.StatusFailed || !strings.Contains(got.LastError, "attempts_exhausted") || e.gh.count() != queries {
		t.Fatalf("crash recovery: %s %q", got.Status, got.LastError)
	}
}

func TestStateCheckRetryAfterBoundaryAndReset(t *testing.T) {
	e := newStateEnv(t)
	job := e.checkedJob("sixty")
	e.gh.set(429, http.Header{"Retry-After": {"60"}}, ``)
	if got := e.finish(job); got.Status != store.StatusClaimed {
		t.Fatalf("60s: %s %q", got.Status, got.LastError)
	}
	e.gh.set(200, nil, repoJSON(`"pullRequest":`+prJSON(32, false)))
	e.now = e.now.Add(59 * time.Second)
	e.finish(job)
	if e.gh.count() != 1 {
		t.Fatal("retried before Retry-After")
	}
	e.now = e.now.Add(time.Second)
	if got := e.finish(job); got.Status != store.StatusDone {
		t.Fatalf("after wait: %s %q", got.Status, got.LastError)
	}

	job = e.checkedJob("sixty-one")
	e.gh.set(429, http.Header{"Retry-After": {"61"}}, ``)
	got := e.finish(job)
	if got.Status != store.StatusFailed || !strings.Contains(got.LastError, "retry_after_too_long") || len(e.evidence(job.ID)) != 1 {
		t.Fatalf("61s: %s %q", got.Status, got.LastError)
	}

	// A reset claim cannot be completed by the old attempt; the new claim starts afresh.
	job = e.checkedJob("reset")
	if err := e.st.PrepareStateEvaluation(e.ctx, job.ID, job.ClaimedBy, store.StatePrepared{}); err != nil {
		t.Fatal(err)
	}
	tr, err := e.st.BeginStateAttempt(e.ctx, job.ID, job.ClaimedBy, e.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Reset(e.ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.FinishStateAttempt(e.ctx, tr.Attempt, store.StateOutcome{}, e.now); err == nil {
		t.Fatal("attempt of a reset claim was accepted")
	}
	claimed, ok, err := e.st.ClaimByID(e.ctx, job.ID, 100)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := e.st.Complete(e.ctx, claimed.ID, claimed.ClaimedBy, "x"); !errors.Is(err, store.ErrStateCheckRequired) {
		t.Fatal(err)
	}
}

func (e *stateEnv) stateRun(reqID string) *store.ChainRun {
	e.t.Helper()
	base := e.definition(reqID, 3, "")
	var m map[string]any
	js, _, _ := base.CanonicalJSON()
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		e.t.Fatal(err)
	}
	m["state_target"] = map[string]any{"repo": "O/R", "branch": "fix/x"}
	steps := m["steps"].(map[string]any)
	step := func(name string) map[string]any { return steps[name].(map[string]any) }
	headRef := map[string]any{"from": "implement.head_sha"}
	prRef := map[string]any{"from": "implement.pr"}
	step("implement")["instructions"] = "write {{state_target.path}} nonce {{state_target.nonce}} run {{run.id}}"
	step("implement")["state_checks"] = []any{
		map[string]any{"kind": "github_branch", "repo": "o/r", "branch": "fix/x", "head_sha": headRef},
		map[string]any{"kind": "github_pr", "repo": "o/r", "pr": prRef, "state": "OPEN", "is_draft": true, "head_branch": "fix/x", "head_sha": headRef},
	}
	step("review")["instructions"] = "{{verdict.path}} {{verdict.nonce}} PR {{state_target.pr}}"
	step("publish")["state_checks"] = []any{
		map[string]any{"kind": "github_pr", "repo": "o/r", "pr": prRef, "state": "OPEN", "is_draft": false,
			"head_sha": map[string]any{"from": "verdict.reviewed_commit"}},
	}
	raw, _ := json.Marshal(m)
	d, err := chain.ParseDefinition(raw, 10)
	if err != nil {
		e.t.Fatalf("ParseDefinition: %v", err)
	}
	return e.createDefinedRun(d)
}

func writeStateTarget(t *testing.T, e *stateEnv, runID string, nonce string) {
	t.Helper()
	p := filepath.Join(e.workdir, filepath.FromSlash(statecheck.TargetPath(runID, 1)))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"schema": "qf.state-target/1", "run_id": runID, "seq": 1, "nonce": nonce, "pr": 17, "head_sha": testCommit})
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

const refJSON = `"ref":{"name":"fix/x","prefix":"refs/heads/","target":{"__typename":"Commit","oid":"` + testCommit + `"}}`

func TestChainStateTargetFlow(t *testing.T) {
	e := newStateEnv(t)
	run := e.stateRun("flow")
	job := e.claimCurrent(run.ID)
	step, err := e.st.GetChainStep(e.ctx, run.ID, 1)
	if err != nil || !strings.Contains(job.Instructions, statecheck.TargetPath(run.ID, 1)) || !strings.Contains(job.Instructions, step.VerdictNonce) {
		t.Fatalf("implement instructions: %q %v", job.Instructions, err)
	}
	if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
		t.Fatal(err)
	}
	job.LaunchedModel = job.Model
	writeStateTarget(t, e, run.ID, step.VerdictNonce)

	// First attempt: transient. The target is frozen, so a later file change is ignored.
	e.gh.set(500, nil, ``)
	e.finish(job)
	writeStateTarget(t, e, run.ID, "changed")
	e.now = e.now.Add(5 * time.Second)
	e.gh.set(200, nil, repoJSON(`"pullRequest":`+prJSON(17, true)+`,`+refJSON))
	queries := e.gh.count()
	if got := e.finish(job); got.Status != store.StatusDone {
		t.Fatalf("implement: %s %q", got.Status, got.ResultText)
	}
	if e.gh.count() != queries+1 {
		t.Fatalf("branch and PR must be read by one query")
	}
	snap := e.snapshot(run.ID)
	if snap.StateTarget == nil || snap.StateTarget.PR != 17 || snap.StateTarget.HeadSHA != testCommit || snap.StateTarget.RawSHA256 == "" {
		t.Fatalf("saved target: %+v", snap.StateTarget)
	}

	e.sweep()
	review := e.claimCurrent(run.ID)
	if !strings.Contains(review.Instructions, "PR 17") {
		t.Fatalf("review instructions: %q", review.Instructions)
	}
	rs, _ := e.st.GetChainStep(e.ctx, run.ID, review.ChainSeq)
	writeVerdict(t, e.workdir, run.ID, review.ChainSeq, verdictBody(run.ID, review.ChainSeq, rs.VerdictNonce, "ok_to_merge"))
	e.finish(review)
	e.sweep()
	publish := e.claimCurrent(run.ID)
	checks, err := e.st.GetJobStateChecks(e.ctx, publish.ID)
	if err != nil || checks == nil || checks.Checks.HasRefs() || checks.Checks[0].PR.N != 17 || checks.Checks[0].HeadSHA.SHA != testCommit || checks.Registrant != "owner" {
		t.Fatalf("publish checks: %+v %v", checks, err)
	}
	e.gh.set(200, nil, repoJSON(`"pullRequest":`+prJSON(17, false)))
	if got := e.finish(publish); got.Status != store.StatusDone {
		t.Fatalf("publish: %s %q", got.Status, got.LastError)
	}
	e.sweep()
	mustStatus(t, e.run(run.ID), store.ChainRunCompleted, "")
}

func TestChainStateCheckFailureStopsRun(t *testing.T) {
	e := newStateEnv(t)

	// Push and PR were held back: no artifact.
	run := e.stateRun("no-artifact")
	got := e.finish(e.claimCurrent(run.ID))
	if got.Status != store.StatusFailed || !strings.HasPrefix(got.LastError, statecheck.FailTargetMissing) {
		t.Fatalf("missing: %s %q", got.Status, got.LastError)
	}
	e.sweep()
	mustStatus(t, e.run(run.ID), store.ChainRunStopped, store.ChainStopStepFailed)
	if len(e.steps(run.ID)) != 1 {
		t.Fatal("a successor was created")
	}

	run = e.stateRun("bad-artifact")
	job := e.claimCurrent(run.ID)
	writeStateTarget(t, e, run.ID, "wrong")
	if got := e.finish(job); !strings.HasPrefix(got.LastError, statecheck.FailTargetInvalid) {
		t.Fatalf("invalid: %q", got.LastError)
	}

	run = e.stateRun("no-ref")
	job = e.claimCurrent(run.ID)
	step, _ := e.st.GetChainStep(e.ctx, run.ID, 1)
	writeStateTarget(t, e, run.ID, step.VerdictNonce)
	e.gh.set(200, nil, repoJSON(`"pullRequest":`+prJSON(17, true)+`,"ref":null`))
	if got := e.finish(job); got.Status != store.StatusFailed || !strings.Contains(got.ResultText, "check=1 result=mismatch reason=ref_missing") {
		t.Fatalf("no ref: %s %q", got.Status, got.ResultText)
	}
	if e.snapshot(run.ID).StateTarget != nil {
		t.Fatal("a failed implement saved its target")
	}

	// Cancel wins over a waiting evaluation.
	run = e.stateRun("cancel")
	job = e.claimCurrent(run.ID)
	step, _ = e.st.GetChainStep(e.ctx, run.ID, 1)
	writeStateTarget(t, e, run.ID, step.VerdictNonce)
	e.gh.set(500, nil, ``)
	e.finish(job)
	if _, err := e.st.CancelChainRun(e.ctx, run.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(time.Minute)
	if got := e.finish(job); got.Status != store.StatusCancelled {
		t.Fatalf("cancelled run: %s", got.Status)
	}
}

func TestStateClientIsolation(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	c := newStateGitHub(nil)
	if c.http.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("proxy must be disabled")
	}
	if err := c.http.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatal("redirects must be refused", err)
	}
}
