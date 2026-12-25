package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/integration"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type queuePR struct {
	state, head, mergeable string
	draft                  bool
}

// queueGitHub answers the publish step and the integration queue. Any mutation other than
// ready and draft, and any REST request but the token one, fails the test.
type queueGitHub struct {
	t    *testing.T
	prs  map[int]*queuePR
	main string
	// mergeableReads counts the queries that asked for mergeable, per pull request.
	mergeableReads map[int]int
	ready, drafts  int
	// dropDraftResponse applies the draft mutation and loses the response once.
	dropDraftResponse, rejectDraft bool
}

func (g *queueGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	reply := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	}
	if r.URL.Path == "/app/installations/1/access_tokens" {
		return reply(`{"token":"t"}`)
	}
	if r.URL.Path != "/graphql" || r.Method != http.MethodPost {
		g.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, errors.New("unexpected")
	}
	var req struct {
		Query     string
		Variables map[string]any
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if strings.HasPrefix(req.Query, "mutation") {
		var n int
		if _, err := fmt.Sscanf(req.Variables["id"].(string), "node-%d", &n); err != nil {
			return nil, err
		}
		switch {
		case strings.Contains(req.Query, "markPullRequestReadyForReview"):
			g.ready++
			g.prs[n].draft = false
			return reply(fmt.Sprintf(`{"data":{"markPullRequestReadyForReview":{"pullRequest":{"id":"node-%d"}}}}`, n))
		case strings.Contains(req.Query, "convertPullRequestToDraft"):
			g.drafts++
			if g.rejectDraft {
				return reply(`{"data":{"convertPullRequestToDraft":null},"errors":[{"type":"FORBIDDEN"}]}`)
			}
			g.prs[n].draft = true
			if g.dropDraftResponse {
				g.dropDraftResponse = false
				return nil, errors.New("connection lost")
			}
			return reply(fmt.Sprintf(`{"data":{"convertPullRequestToDraft":{"pullRequest":{"id":"node-%d"}}}}`, n))
		}
		g.t.Errorf("unexpected mutation %s", req.Query)
		return nil, errors.New("unexpected")
	}
	n := int(req.Variables["number"].(float64))
	p := g.prs[n]
	if strings.Contains(req.Query, "files(") {
		return reply(`{"data":{"repository":{"id":"repo-node","pullRequest":{"files":{"totalCount":1,"pageInfo":{"hasNextPage":false},"nodes":[{"path":"internal/a.go"}]}}}}}`)
	}
	mergeable := ""
	if strings.Contains(req.Query, "mergeable") {
		g.mergeableReads[n]++
		mergeable = fmt.Sprintf(`,"mergeable":%q`, p.mergeable)
	}
	return reply(fmt.Sprintf(`{"data":{"repository":{"id":"repo-node","defaultBranchRef":{"name":"main","target":{"oid":%q}},"pullRequest":{"id":"node-%d","number":%d,"state":%q,"isDraft":%t,"headRefOid":%q,"baseRefName":"main"%s}}}}`,
		g.main, n, n, p.state, p.draft, p.head, mergeable))
}

type fakeWorkdirs struct {
	heads map[string]string
	dirty bool
}

type fakeCheckout struct {
	*adapter.LocalFileAccess
	head  string
	dirty bool
}

func (f fakeCheckout) RunCommand(_ context.Context, command string) (adapter.ExecResult, error) {
	switch {
	case strings.HasPrefix(command, "git rev-parse"):
		return adapter.ExecResult{Stdout: f.head + "\n"}, nil
	case f.dirty:
		return adapter.ExecResult{Stdout: " M a.go\n"}, nil
	}
	return adapter.ExecResult{}, nil
}

func (f *fakeWorkdirs) FileAccessForWorkdir(_, workdir string) (adapter.FileAccess, error) {
	return fakeCheckout{adapter.NewLocalFileAccess(workdir), f.heads[workdir], f.dirty}, nil
}

type integrationEnv struct {
	*chainEnv
	cfg      *config.Config
	gh       *queueGitHub
	workdirs *fakeWorkdirs
	queue    *IntegrationQueue
	dirs     map[int]string
	runs     map[int]*store.ChainRun
}

var (
	mainA = strings.Repeat("a", 40)
	mainB = strings.Repeat("b", 40)
	headC = strings.Repeat("c", 40)
)

func newIntegrationEnv(t *testing.T) *integrationEnv {
	t.Helper()
	e := &integrationEnv{chainEnv: newChainEnv(t, config.GateModeOff), cfg: publishConfig(t),
		gh:       &queueGitHub{t: t, prs: map[int]*queuePR{}, main: mainA, mergeableReads: map[int]int{}},
		workdirs: &fakeWorkdirs{heads: map[string]string{}},
		dirs:     map[int]string{}, runs: map[int]*store.ChainRun{}}
	e.cfg.Chains.Integration.Repositories = []string{publishRepo}
	e.wire()
	return e
}

// wire connects a fresh driver and queue (also after a reopen).
func (e *integrationEnv) wire() {
	e.drv.config = e.cfg
	e.drv.github = newGitHubPublishClient(e.cfg)
	e.drv.github.http.Transport = e.gh
	e.queue = NewIntegrationQueue(e.drv, e.workdirs)
}

// publish runs a whole chain up to Ready for one pull request.
func (e *integrationEnv) publish(pr int, change func(*chain.Definition)) *store.ChainRun {
	e.t.Helper()
	e.workdir = filepath.Join(e.t.TempDir(), "wt")
	e.dirs[pr] = e.workdir
	e.workdirs.heads[e.workdir] = testCommit
	e.gh.prs[pr] = &queuePR{state: "OPEN", head: testCommit, mergeable: "MERGEABLE", draft: true}
	d := e.definition(fmt.Sprintf("pr-%d", pr), 3, "codex")
	d.Version, d.PublishRepo = 2, publishRepo
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	if change != nil {
		change(d)
	}
	r := e.createDefinedRun(d)
	e.runs[pr] = r
	capturePublishTarget(e.chainEnv, r, pr)
	e.sweep()
	capturePublishReview(e.chainEnv, r, pr, "ok_to_merge")
	e.finishPublish(r)
	return r
}

func (e *integrationEnv) finishPublish(r *store.ChainRun) {
	e.t.Helper()
	e.sweep()
	if err := e.drv.publishOnce(e.ctx); err != nil {
		e.t.Fatal(err)
	}
	e.sweep()
	if got := e.run(r.ID); got.Status != store.ChainRunCompleted {
		e.t.Fatalf("run not completed: %+v", got)
	}
}

// pass moves the clock past every interval and sweeps the queue.
func (e *integrationEnv) pass(n int) {
	e.t.Helper()
	for range n {
		e.now = e.now.Add(11 * time.Minute)
		e.snap.measured = e.now.Add(-time.Minute)
		if err := e.queue.SweepOnce(e.ctx); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *integrationEnv) entry(pr int) *store.IntegrationEntry {
	e.t.Helper()
	got, err := e.st.OpenIntegrationEntry(e.ctx, "repo-node", pr)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *integrationEnv) wantEntry(pr int, state, reason string) *store.IntegrationEntry {
	e.t.Helper()
	got := e.entry(pr)
	if got == nil || got.State != state || got.Reason != reason {
		e.t.Fatalf("PR %d: entry %+v, want %s %q", pr, got, state, reason)
	}
	return got
}

func (e *integrationEnv) attempt(pr int) *store.IntegrationAttempt {
	e.t.Helper()
	a, err := e.st.LatestIntegrationAttempt(e.ctx, e.entry(pr).ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *integrationEnv) runCount() int {
	e.t.Helper()
	var n int
	if err := e.raw().QueryRow(`SELECT COUNT(*) FROM chain_runs`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// conflict makes a pull request conflict and returns the integration run.
func (e *integrationEnv) conflict(pr int) *store.ChainRun {
	e.t.Helper()
	e.gh.main = mainB
	e.gh.prs[pr].mergeable = "CONFLICTING"
	e.pass(2)
	a := e.attempt(pr)
	if a == nil || a.RunID == "" {
		e.t.Fatalf("no integration run: %+v %+v", a, e.entry(pr))
	}
	return e.run(a.RunID)
}

// resolve completes the resolve job and re-reviews the new head with verdict.
func (e *integrationEnv) resolve(pr int, run *store.ChainRun, verdict string) {
	e.t.Helper()
	e.workdir = e.dirs[pr]
	job := e.claimCurrent(run.ID)
	if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
		e.t.Fatal(err)
	}
	e.finishWithShepherd(e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})}), job)
	e.gh.prs[pr].head, e.gh.prs[pr].mergeable = headC, "MERGEABLE"
	e.workdirs.heads[e.dirs[pr]] = headC
	e.sweep()
	capturePublishReviewAt(e.chainEnv, run, pr, verdict, headC)
	e.sweep()
}

func TestIntegrationQueueSerializesAndResolves(t *testing.T) {
	e := newIntegrationEnv(t)
	e.publish(17, nil)
	e.publish(18, nil)
	e.publish(19, nil)
	e.pass(2)
	e.wantEntry(17, integration.StateMergeable, "")
	e.wantEntry(18, integration.StateWaiting, "")
	e.wantEntry(19, integration.StateWaiting, "")

	// main moves: the waiting pull requests get no attempt and are never asked for
	// mergeable.
	e.gh.main = mainB
	e.pass(3)
	if e.gh.mergeableReads[18]+e.gh.mergeableReads[19] != 0 || e.attempt(18) != nil || e.runCount() != 3 {
		t.Fatalf("waiting entries were touched: reads %v", e.gh.mergeableReads)
	}

	// The target is merged: only the next one is checked.
	e.gh.prs[17].state = "MERGED"
	e.gh.prs[18].mergeable = "CONFLICTING"
	e.pass(1)
	if e.entry(17) != nil {
		t.Fatal("merged entry is still queued")
	}
	e.wantEntry(18, integration.StateChecking, "")
	if e.gh.mergeableReads[19] != 0 || e.gh.drafts != 0 {
		t.Fatalf("after one read: reads %v drafts %d", e.gh.mergeableReads, e.gh.drafts)
	}
	ready := e.gh.ready
	e.pass(2)
	e.pass(3)
	a := e.attempt(18)
	if a.Phase != integration.PhaseRunCreated || a.Attempt != 1 || e.runCount() != 4 || e.gh.drafts != 1 || !e.gh.prs[18].draft {
		t.Fatalf("attempt %+v runs %d drafts %d", a, e.runCount(), e.gh.drafts)
	}
	run := e.run(a.RunID)
	if run.IntegrationEntryID != e.entry(18).ID || !strings.HasPrefix(run.RequestID, store.IntegrationRequestIDPrefix) {
		t.Fatalf("run %+v", run)
	}
	e.resolve(18, run, "ok_to_merge")
	e.finishPublish(run)
	e.pass(2)
	e.wantEntry(18, integration.StateMergeable, "")
	if e.gh.prs[18].draft || e.gh.ready != ready+1 || e.attempt(18).Phase != integration.PhaseSucceeded {
		t.Fatalf("not Ready again: %+v ready=%d", e.gh.prs[18], e.gh.ready)
	}
	var steps []string
	for _, s := range e.steps(run.ID) {
		steps = append(steps, s.Step)
	}
	if !slices.Equal(steps, []string{"resolve", "review", "publish"}) || e.runCount() != 4 {
		t.Fatalf("steps %v runs %d", steps, e.runCount())
	}
	e.wantEntry(19, integration.StateWaiting, "")
}

// A run registered with its models left open keeps them in selection_json; the integration
// run must be composed with those models.
func TestIntegrationUsesSelectedModels(t *testing.T) {
	e := newIntegrationEnv(t)
	origin := e.publish(17, nil)
	d, err := chain.DecodeStored(origin.DefinitionJSON)
	if err != nil {
		t.Fatal(err)
	}
	sel := &chain.ModelSelection{}
	for name, t := range map[string]*chain.StepTemplate{"implement": d.Steps.Implement, "review": d.Steps.Review, "fix": d.Steps.Fix} {
		t.Agent, t.Model = "", ""
		sel.Steps = append(sel.Steps, chain.StepSelection{Step: name, Agent: "codex", Model: "picked-" + name, Auto: true, Reason: "why " + name})
	}
	js, _, err := d.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(sel)
	if _, err := e.raw().Exec(`UPDATE chain_runs SET definition_json = ?, selection_json = ? WHERE id = ?`, js, string(raw), origin.ID); err != nil {
		t.Fatal(err)
	}
	run := e.conflict(17)
	got, err := chain.DecodeStored(run.DefinitionJSON)
	if err != nil {
		t.Fatal(err)
	}
	for name, step := range map[string]*chain.StepTemplate{"fix": got.Steps.Resolve, "review": got.Steps.Review} {
		if step.Agent != "codex" || step.Model != "picked-"+name {
			t.Errorf("%s: %s/%s", name, step.Agent, step.Model)
		}
	}
	if job := e.snapshot(run.ID).Job; job.Agent != "codex" || job.Model != "picked-fix" {
		t.Fatalf("resolve job: %s/%s", job.Agent, job.Model)
	}
}

func TestIntegrationChangesNeededParksAndRetries(t *testing.T) {
	e := newIntegrationEnv(t)
	e.publish(17, nil)
	e.publish(18, nil)
	e.pass(1)
	run := e.conflict(17)
	e.resolve(17, run, "changes_needed")
	if got := e.run(run.ID); got.StopReason != store.ChainStopMaxRoundsExceeded {
		t.Fatalf("run %+v", got)
	}
	e.pass(20)
	parked := e.wantEntry(17, integration.StateParked, store.ChainStopMaxRoundsExceeded)
	if !e.gh.prs[17].draft || e.attempt(17).Attempt != 1 || e.attempt(17).Phase != integration.PhaseFailed {
		t.Fatalf("parked: %+v %+v", e.gh.prs[17], e.attempt(17))
	}
	e.wantEntry(18, integration.StateMergeable, "")
	// A retry keeps its place, does not interrupt the target and, with nothing to
	// resolve, asks for a review instead of making an unreviewed head Ready.
	if _, err := e.st.RetryIntegrationEntry(e.ctx, parked.ID, parked.Revision); err != nil {
		t.Fatal(err)
	}
	e.pass(2)
	e.wantEntry(17, integration.StateWaiting, "")
	e.wantEntry(18, integration.StateMergeable, "")
	e.gh.prs[18].state = "CLOSED"
	e.pass(2)
	e.wantEntry(17, integration.StateParked, integration.ReasonReviewRequired)
	if e.gh.drafts != 1 || !e.gh.prs[17].draft {
		t.Fatalf("drafts %d", e.gh.drafts)
	}
}

func TestIntegrationRetryMakesANewAttempt(t *testing.T) {
	e := newIntegrationEnv(t)
	e.publish(17, nil)
	e.pass(1)
	run := e.conflict(17)
	if _, err := e.st.CancelChainRun(e.ctx, run.ID, "test"); err != nil {
		t.Fatal(err)
	}
	e.pass(1)
	parked := e.wantEntry(17, integration.StateParked, integration.ReasonRunCancelled)
	if _, err := e.st.RetryIntegrationEntry(e.ctx, parked.ID, parked.Revision); err != nil {
		t.Fatal(err)
	}
	e.pass(3)
	a := e.attempt(17)
	if a.Attempt != 2 || a.RunID == "" || a.RunID == run.ID || e.gh.drafts != 1 {
		t.Fatalf("attempt %+v drafts %d", a, e.gh.drafts)
	}
	// Merged during the resolution: the run is cancelled.
	e.gh.prs[17].state = "MERGED"
	e.pass(1)
	if e.entry(17) != nil || e.run(a.RunID).Status != store.ChainRunCancelled {
		t.Fatalf("entry %+v run %+v", e.entry(17), e.run(a.RunID))
	}
}

func TestIntegrationBlockedBeforeDraft(t *testing.T) {
	cases := []struct {
		name, reason string
		setup        func(*integrationEnv)
		change       func(*chain.Definition)
		reviewed     bool
	}{
		{name: "dirty", reason: integration.ReasonWorkdirDirty, setup: func(e *integrationEnv) { e.workdirs.dirty = true }},
		{name: "head", reason: integration.ReasonHeadMismatch, setup: func(e *integrationEnv) { e.workdirs.heads[e.dirs[17]] = headC }},
		{name: "no host access", reason: integration.ReasonHostUnsupported, setup: func(e *integrationEnv) { e.queue.workdirs = nil }},
		{name: "publish revoked", reason: integration.ReasonPublishNotAllowed, setup: func(e *integrationEnv) { e.cfg.API.Tokens[0].Scopes = nil }},
		{name: "workspace busy for an hour", reason: integration.ReasonWorkspaceInUse, setup: func(e *integrationEnv) {
			e.workdir = e.dirs[17]
			d := e.definition("busy", 3, "codex")
			e.createDefinedRun(d)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newIntegrationEnv(t)
			e.publish(17, tc.change)
			e.pass(1)
			tc.setup(e)
			e.gh.prs[17].mergeable = "CONFLICTING"
			e.pass(2)
			if tc.reason == integration.ReasonWorkspaceInUse {
				e.wantEntry(17, integration.StateResolving, "")
				e.pass(6)
			}
			e.wantEntry(17, integration.StateParked, tc.reason)
			e.pass(20)
			e.wantEntry(17, integration.StateParked, tc.reason)
			if e.gh.drafts != 0 || e.gh.prs[17].draft || e.attempt(17).Attempt != 1 {
				t.Fatalf("drafts %d attempt %+v", e.gh.drafts, e.attempt(17))
			}
		})
	}
}

func TestIntegrationDraftResponseLostAndRejected(t *testing.T) {
	e := newIntegrationEnv(t)
	e.publish(17, nil)
	e.pass(1)
	e.gh.dropDraftResponse = true
	run := e.conflict(17)
	if e.gh.drafts != 1 || run.Status != store.ChainRunRunning {
		t.Fatalf("drafts %d run %+v", e.gh.drafts, run)
	}

	r := newIntegrationEnv(t)
	r.publish(17, nil)
	r.pass(1)
	r.gh.rejectDraft = true
	r.gh.prs[17].mergeable = "CONFLICTING"
	r.pass(2)
	r.wantEntry(17, integration.StateParked, integration.ReasonPublishNotAllowed)
	if r.gh.prs[17].draft || r.runCount() != 1 {
		t.Fatal("rejected draft left a run or a draft")
	}
}

func TestIntegrationSurvivesRestart(t *testing.T) {
	e := newIntegrationEnv(t)
	e.publish(17, nil)
	e.pass(1)
	e.conflict(17)
	runs := e.runCount()
	e.reopen()
	e.wire()
	e.pass(3)
	if e.runCount() != runs || e.gh.drafts != 1 || !e.gh.prs[17].draft {
		t.Fatalf("runs %d drafts %d", e.runCount(), e.gh.drafts)
	}
}

func TestIntegrationParkedReturnsOnlyAfterDraft(t *testing.T) {
	e := newIntegrationEnv(t)
	e.publish(17, nil)
	e.pass(1)
	e.gh.prs[17].draft = true
	e.pass(1)
	e.wantEntry(17, integration.StateParked, integration.ReasonNotReady)
	e.gh.prs[17].draft = false
	e.pass(2)
	e.wantEntry(17, integration.StateMergeable, "")

	operator := e.entry(17)
	if _, err := e.st.ParkIntegrationEntry(e.ctx, operator.ID, operator.Revision); err != nil {
		t.Fatal(err)
	}
	e.gh.prs[17].draft = true
	e.pass(1)
	e.gh.prs[17].draft = false
	e.pass(2)
	e.wantEntry(17, integration.StateParked, integration.ReasonOperator)
}

func TestIntegrationDisabledRepositoryIsUntouched(t *testing.T) {
	e := newIntegrationEnv(t)
	e.publish(17, nil)
	e.cfg.Chains.Integration.Repositories = nil
	if NewIntegrationQueue(e.drv, e.workdirs) != nil {
		t.Fatal("queue without repositories")
	}
}
