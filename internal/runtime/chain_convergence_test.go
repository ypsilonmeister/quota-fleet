package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

var (
	commitA, commitB, commitC = testCommit, strings.Repeat("b", 40), strings.Repeat("c", 40)
	tree1, tree2, tree3       = strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	treeAliasRe               = regexp.MustCompile(`(c[0-9]+):object\(oid:\\"([0-9a-f]{40})`)
)

// treeStub answers the head and tree queries of a fix step.
type treeStub struct {
	ref, pr string
	trees   map[string]string
	fail    bool
	queries int // tree queries only
	onQuery func()
}

func (f *treeStub) install(e *chainEnv, cfg *config.Config) {
	e.drv.github = newGitHubPublishClient(cfg)
	e.drv.github.http.Transport = publishRoundTripper(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		status, body := 200, `{"token":"read-token"}`
		if r.URL.Path == "/graphql" {
			var request struct{ Query string }
			_ = json.Unmarshal(raw, &request)
			if err := checkQueryNesting(request.Query); err != nil {
				e.t.Errorf("invalid query: %v: %s", err, request.Query)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"errors":[{"message":"parse error"}]}`)), Header: make(http.Header)}, nil
			}
			repository := map[string]any{"id": "repo-node", "pullRequest": map[string]any{
				"state": "OPEN", "headRefName": "work", "headRefOid": f.pr, "headRepository": map[string]any{"id": "repo-node"},
				"headRef": map[string]any{"target": map[string]any{"oid": f.ref, "tree": map[string]any{"oid": f.trees[f.ref]}}},
			}}
			aliases := treeAliasRe.FindAllStringSubmatch(string(raw), -1)
			for _, m := range aliases {
				if tree := f.trees[m[2]]; tree != "" {
					repository[m[1]] = map[string]any{"oid": m[2], "tree": map[string]any{"oid": tree}}
				} else {
					repository[m[1]] = nil
				}
			}
			b, _ := json.Marshal(map[string]any{"data": map[string]any{"repository": repository}})
			body = string(b)
			if len(aliases) > 0 {
				f.queries++
				if f.fail {
					status = 502
				}
				if hook := f.onQuery; hook != nil {
					f.onQuery = nil
					hook()
				}
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
}

func guardDefinition(e *chainEnv, id, mode string, maxRounds int) *chain.Definition {
	d := stopDefinition(e, id)
	d.MaxRounds = maxRounds
	d.ConvergenceGuard = &chain.ConvergenceGuard{Mode: mode, UnresolvedStreak: 2}
	d.Steps.Review.Instructions += " ids={{prev_review.finding_ids}} report={{prev_review.report_path}} sha={{prev_review.report_sha256}}"
	return d
}

func guardedRun(e *chainEnv, id, mode string, maxRounds int) *store.ChainRun {
	r := e.createDefinedRun(guardDefinition(e, id, mode, maxRounds))
	capturePublishTarget(e, r, 17)
	e.sweep()
	return r
}

// guardReview completes the current review with finding IDs and, unless report is given,
// a matching table, then sweeps.
func guardReview(e *chainEnv, id, commit string, ids []string, report ...string) {
	e.t.Helper()
	job := e.claimCurrent(id)
	st := e.snapshot(id).Step
	if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
		e.t.Fatal(err)
	}
	table := "## Finding IDs\n"
	var findings []string
	for _, f := range ids {
		table += "- " + f + ": finding " + f + "\n"
		findings = append(findings, "finding "+f)
	}
	if len(report) > 0 {
		table = report[0]
	}
	path := filepath.Join(e.workdir, chain.ReportPath(id, fmt.Sprintf("%d-review.md", st.Round)))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		e.t.Fatal(err)
	}
	v := map[string]any{"schema": "qf.review-verdict/2", "run_id": id, "seq": st.Seq, "nonce": st.VerdictNonce,
		"repo": publishRepo, "pr": 17, "verdict": "changes_needed", "reviewed_commit": commit}
	if len(ids) > 0 {
		v["finding_ids"], v["unresolved_findings"] = ids, findings
	}
	raw, _ := json.Marshal(v)
	writeVerdict(e.t, e.workdir, id, st.Seq, string(raw))
	e.finishWithShepherd(e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})}), job)
	e.sweep()
}

func (e *chainEnv) checks(id string) []store.ChainConvergenceCheck {
	e.t.Helper()
	c, err := e.st.ListChainConvergenceChecks(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *chainEnv) lastCheck(id, rule string) store.ChainConvergenceCheck {
	e.t.Helper()
	all := e.checks(id)
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Rule == rule {
			return all[i]
		}
	}
	e.t.Fatalf("no %s check in %+v", rule, all)
	return store.ChainConvergenceCheck{}
}

func (e *chainEnv) tree(id string, seq int) *store.ChainFixTree {
	e.t.Helper()
	row, err := e.st.GetChainFixTree(e.ctx, id, seq)
	if err != nil {
		e.t.Fatal(err)
	}
	return row
}

func (e *chainEnv) instructions(id string) string {
	e.t.Helper()
	return e.snapshot(id).Job.Instructions
}

// twoUnresolved runs a guarded chain up to the third review (seq 6), not yet completed.
func twoUnresolved(e *chainEnv, id, mode string, maxRounds int) *store.ChainRun {
	r := guardedRun(e, id, mode, maxRounds)
	for _, commit := range []string{commitA, commitB} {
		guardReview(e, r.ID, commit, []string{"r1-1"})
		completeFix(e, r.ID, "")
		e.sweep()
	}
	return r
}

func TestConvergenceUnresolvedStreak(t *testing.T) {
	t.Run("stop", func(t *testing.T) {
		e := newChainEnv(t, "off")
		r := twoUnresolved(e, "streak", chain.ConvergenceStop, 5)
		for _, want := range []string{`ids=["r1-1"]`, "report=.qf-chain/" + r.ID + "/2-review.md", "sha="} {
			if !strings.Contains(e.instructions(r.ID), want) {
				t.Fatalf("instructions lack %q: %s", want, e.instructions(r.ID))
			}
		}
		jobs := e.countRows(`SELECT COUNT(*) FROM jobs`)
		guardReview(e, r.ID, commitC, []string{"r1-1", "r3-1"})
		mustStatus(t, e.run(r.ID), store.ChainRunStopped, store.ChainStopNonConvergence)
		if len(e.steps(r.ID)) != 6 || e.countRows(`SELECT COUNT(*) FROM jobs`) != jobs || e.countRows(`SELECT COUNT(*) FROM held_jobs`) != 0 {
			t.Fatal("a step was created after the stop")
		}
		c := e.lastCheck(r.ID, store.ChainRuleUnresolvedStreak)
		if c.Action != store.ChainActionStopped || c.Observed != 2 || len(c.Evidence.Reviews) != 3 || c.Evidence.Findings[0].Text != "finding r1-1" {
			t.Fatalf("%+v", c)
		}
		outcome, err := e.st.GetChainOutcome(e.ctx, r.ID)
		if err != nil || outcome.Decision != "pending" || outcome.RoundLimit.Convergence.Rule != store.ChainRuleUnresolvedStreak ||
			outcome.RoundLimit.FinalVerdict != store.ChainBranchChangesNeeded || outcome.RoundLimit.ReportPath == "" {
			t.Fatalf("%+v %v", outcome, err)
		}
		n := e.notifications(r.ID)
		var payload struct {
			RoundLimit json.RawMessage `json:"round_limit"`
		}
		_ = json.Unmarshal([]byte(n[len(n)-1].PayloadJSON), &payload)
		shown, _ := json.Marshal(outcome.RoundLimit)
		if string(shown) != string(payload.RoundLimit) {
			t.Fatalf("notification and show differ:\n%s\n%s", payload.RoundLimit, shown)
		}
		message := chainNotificationMessage(n[len(n)-1])
		for _, want := range []string{"unresolved_streak", "r1-1 が 2 回連続", "finding r1-1", "quota-fleet chain resume " + r.ID} {
			if !strings.Contains(message, want) {
				t.Errorf("message lacks %q:\n%s", want, message)
			}
		}
	})
	t.Run("record", func(t *testing.T) {
		e := newChainEnv(t, "off")
		r := twoUnresolved(e, "record", chain.ConvergenceRecord, 5)
		guardReview(e, r.ID, commitC, []string{"r1-1"})
		if e.run(r.ID).Status != store.ChainRunRunning || len(e.steps(r.ID)) != 7 {
			t.Fatalf("%+v", e.run(r.ID))
		}
		if c := e.lastCheck(r.ID, store.ChainRuleUnresolvedStreak); c.Action != store.ChainActionRecorded {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("max_rounds wins", func(t *testing.T) {
		e := newChainEnv(t, "off")
		r := twoUnresolved(e, "limit", chain.ConvergenceStop, 3)
		guardReview(e, r.ID, commitC, []string{"r1-1"})
		mustStatus(t, e.run(r.ID), store.ChainRunStopped, store.ChainStopMaxRoundsExceeded)
		if c := e.lastCheck(r.ID, store.ChainRuleUnresolvedStreak); c.Action != store.ChainActionSuperseded {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("report without the table", func(t *testing.T) {
		e := newChainEnv(t, "off")
		r := guardedRun(e, "table", chain.ConvergenceStop, 5)
		guardReview(e, r.ID, commitA, []string{"r1-1"}, "findings\n")
		completeFix(e, r.ID, "")
		e.sweep()
		if !strings.Contains(e.instructions(r.ID), "ids=null report=null sha=null") {
			t.Fatal(e.instructions(r.ID))
		}
		a, err := e.st.GetChainArtifact(e.ctx, *e.steps(r.ID)[1].JobID)
		if err != nil || a.Status != store.ChainArtifactCaptured || a.FindingIDs != nil {
			t.Fatalf("%+v %v", a, err)
		}
	})
}

type treeRun struct {
	*chainEnv
	stub *treeStub
	id   string
}

// fixedTo runs a guarded chain to a done fix after a review of commit A.
func fixedTo(t *testing.T, mode string, stub *treeStub) *treeRun {
	e := newChainEnv(t, "off")
	r := guardedRun(e, "tree", mode, 5)
	guardReview(e, r.ID, commitA, []string{"r1-1"})
	completeFix(e, r.ID, "")
	stub.install(e, publishConfig(t))
	return &treeRun{e, stub, r.ID}
}

func (r *treeRun) head(sha string) { r.stub.ref, r.stub.pr = sha, sha }

func TestConvergenceTreeRepeat(t *testing.T) {
	t.Run("empty change stops after two matches", func(t *testing.T) {
		e := fixedTo(t, chain.ConvergenceStop, &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree1}})
		e.sweep() // before the settle time: not counted
		e.sweepAfter(time.Minute)
		if row := e.tree(e.id, 3); row.State != store.ChainTreePending || row.ConfirmSHA != commitB {
			t.Fatalf("%+v", row)
		}
		jobs := e.countRows(`SELECT COUNT(*) FROM jobs`)
		e.sweepAfter(30 * time.Second)
		mustStatus(t, e.run(e.id), store.ChainRunStopped, store.ChainStopNonConvergence)
		if len(e.steps(e.id)) != 3 || e.countRows(`SELECT COUNT(*) FROM jobs`) != jobs {
			t.Fatal("a review was created")
		}
		if row := e.tree(e.id, 3); row.Result != store.ChainTreeRepeated || row.Kind != store.ChainTreeEmptyChange || !row.Confirmed {
			t.Fatalf("%+v", row)
		}
		outcome, err := e.st.GetChainOutcome(e.ctx, e.id)
		if err != nil || outcome.RoundLimit.Convergence.Kind != store.ChainTreeEmptyChange || outcome.RoundLimit.FixHeadSHA != commitB || outcome.RoundLimit.ReviewSeq != 2 {
			t.Fatalf("%+v %v", outcome.RoundLimit, err)
		}
		n := e.notifications(e.id)
		if m := chainNotificationMessage(n[len(n)-1]); !strings.Contains(m, "tree_repeat（empty_change）") {
			t.Fatal(m)
		}
	})
	t.Run("A to B to A", func(t *testing.T) {
		e := fixedTo(t, chain.ConvergenceStop, &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree2, commitC: tree1}})
		e.sweep()
		e.wantReview(e.id)
		guardReview(e.chainEnv, e.id, commitB, []string{"r2-1"})
		completeFix(e.chainEnv, e.id, "")
		e.head(commitC)
		e.sweep()
		e.sweepAfter(time.Minute)
		e.sweepAfter(30 * time.Second)
		mustStatus(t, e.run(e.id), store.ChainRunStopped, store.ChainStopNonConvergence)
		if row := e.tree(e.id, 5); row.Kind != store.ChainTreeStateRepeat || row.MatchedCommit != commitA {
			t.Fatalf("%+v", row)
		}
	})
	t.Run("record decides on one observation", func(t *testing.T) {
		e := fixedTo(t, chain.ConvergenceRecord, &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree1}})
		e.sweep()
		e.wantReview(e.id)
		c := e.lastCheck(e.id, store.ChainRuleTreeRepeat)
		if c.Action != store.ChainActionRecorded || *c.Evidence.Confirmed || e.stub.queries != 1 {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("missing commit goes to review", func(t *testing.T) {
		e := fixedTo(t, chain.ConvergenceStop, &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitB: tree2}})
		e.sweep()
		e.wantReview(e.id)
		if c := e.lastCheck(e.id, store.ChainRuleTreeRepeat); c.Result != store.ChainCheckUnavailable {
			t.Fatalf("%+v", c)
		}
	})
}

func TestConvergenceTreeObservation(t *testing.T) {
	// B is the half-pushed head; the response is first ref=B, PR=A.
	half := func(t *testing.T, mode string, treeB, treeC string) *treeRun {
		e := fixedTo(t, mode, &treeStub{ref: commitB, pr: commitA, trees: map[string]string{commitA: tree1, commitB: treeB, commitC: treeC}})
		e.sweep()
		return e
	}
	t.Run("a repeated intermediate head is ignored", func(t *testing.T) {
		e := half(t, chain.ConvergenceStop, tree1, tree3)
		e.wantWaiting(e.id)
		e.head(commitC)
		e.sweepAfter(time.Minute)
		e.wantReview(e.id)
		if row := e.tree(e.id, 3); row.Result != store.ChainTreeDistinct || row.HeadSHA != commitC {
			t.Fatalf("%+v", row)
		}
	})
	t.Run("a repeated final head stops", func(t *testing.T) {
		e := half(t, chain.ConvergenceStop, tree2, tree1)
		e.head(commitC)
		e.sweepAfter(time.Minute)
		e.wantWaiting(e.id)
		e.sweepAfter(30 * time.Second)
		mustStatus(t, e.run(e.id), store.ChainRunStopped, store.ChainStopNonConvergence)
	})
	t.Run("record does not retry", func(t *testing.T) {
		e := half(t, chain.ConvergenceRecord, tree1, tree3)
		e.wantReview(e.id)
		if row := e.tree(e.id, 3); row.Result != store.ChainTreeUnavailable || e.stub.queries != 1 {
			t.Fatalf("%+v", row)
		}
	})
	t.Run("a moving head times out", func(t *testing.T) {
		e := half(t, chain.ConvergenceStop, tree2, tree3)
		for i := 0; i < 30 && e.run(e.id).CurrentSeq == 3; i++ {
			e.sweepAfter(30 * time.Second)
		}
		e.wantReview(e.id)
		if row := e.tree(e.id, 3); row.Result != store.ChainTreeUnavailable {
			t.Fatalf("%+v", row)
		}
	})
	t.Run("three tries after a long stop", func(t *testing.T) {
		e := half(t, chain.ConvergenceStop, tree2, tree3)
		e.sweepAfter(24 * time.Hour)
		e.wantWaiting(e.id)
		e.sweepAfter(30 * time.Second)
		e.wantReview(e.id)
		if e.stub.queries != 3 {
			t.Fatalf("queries = %d", e.stub.queries)
		}
	})
	for _, between := range []string{"failure", "mismatch", "another repeated head"} {
		t.Run("matches are not consecutive across a "+between, func(t *testing.T) {
			e := fixedTo(t, chain.ConvergenceStop, &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree1, commitC: tree1}})
			e.sweep()
			e.sweepAfter(time.Minute) // first match
			switch between {
			case "failure":
				e.stub.fail = true
			case "mismatch":
				e.stub.pr = commitA
			default:
				e.head(commitC)
			}
			e.sweepAfter(30 * time.Second)
			e.stub.fail = false
			e.head(commitB)
			e.sweepAfter(30 * time.Second)
			e.wantWaiting(e.id)
			e.sweepAfter(30 * time.Second)
			mustStatus(t, e.run(e.id), store.ChainRunStopped, store.ChainStopNonConvergence)
		})
	}
}

func TestConvergenceConcurrencyAndRestart(t *testing.T) {
	trees := func() *treeStub {
		return &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree1, commitC: tree1}}
	}
	t.Run("a late response is discarded", func(t *testing.T) {
		e := fixedTo(t, chain.ConvergenceStop, trees())
		e.sweep()
		e.sweepAfter(time.Minute) // first match of B
		e.stub.onQuery = func() {
			// The first Driver holds its claim: a second one does not call GitHub.
			before := e.stub.queries
			e.sweep()
			if e.stub.queries != before {
				t.Error("claimed row was observed twice")
			}
			e.head(commitC)
			e.sweepAfter(31 * time.Second)
		}
		e.sweepAfter(30 * time.Second) // would confirm B
		e.wantWaiting(e.id)
		if row := e.tree(e.id, 3); row.State != store.ChainTreePending || row.ConfirmSHA != commitC {
			t.Fatalf("%+v", row)
		}
		if len(e.notifications(e.id)) != 0 {
			t.Fatal("notified")
		}
	})
	t.Run("restart and stop fault", func(t *testing.T) {
		e := fixedTo(t, chain.ConvergenceStop, trees())
		e.sweep()
		e.sweepAfter(time.Minute)
		e.reopen()
		e.stub.install(e.chainEnv, publishConfig(t))
		boom := errors.New("boom")
		e.st.SetChainFaultHookForTest(func(s string) error {
			if s == store.ChainFaultStopAfterWrite {
				return boom
			}
			return nil
		})
		e.now = e.now.Add(30 * time.Second)
		if err := e.drv.ProcessRun(e.ctx, e.id); !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		if e.run(e.id).Status != store.ChainRunRunning || len(e.notifications(e.id)) != 0 ||
			e.countRows(`SELECT COUNT(*) FROM chain_convergence_checks WHERE rule='tree_repeat'`) != 0 {
			t.Fatal("partial stop survived")
		}
		e.st.SetChainFaultHookForTest(nil)
		e.sweep()
		e.sweep()
		mustStatus(t, e.run(e.id), store.ChainRunStopped, store.ChainStopNonConvergence)
		if len(e.notifications(e.id)) != 1 || e.countRows(`SELECT COUNT(*) FROM chain_convergence_checks WHERE rule='tree_repeat'`) != 1 {
			t.Fatal("expected one notification and one check")
		}
	})
	t.Run("cancel wins", func(t *testing.T) {
		e := fixedTo(t, chain.ConvergenceRecord, trees())
		e.drv.beforeAdvance = func(id string) {
			if _, err := e.st.CancelChainRun(e.ctx, id, "operator"); err != nil {
				t.Fatal(err)
			}
		}
		e.sweep()
		if e.run(e.id).Status != store.ChainRunCancelled || e.countRows(`SELECT COUNT(*) FROM chain_convergence_checks WHERE rule='tree_repeat'`) != 0 {
			t.Fatalf("%+v", e.run(e.id))
		}
	})
}

func TestConvergenceResume(t *testing.T) {
	e := newResumeEnv(t, "off")
	r := guardedRun(e.chainEnv, "resume", chain.ConvergenceStop, 5)
	var head string
	for i := range 3 {
		head = e.head
		if i > 0 {
			head = e.commit()
		}
		guardReview(e.chainEnv, r.ID, head, []string{"r1-1"})
		if i < 2 {
			completeFix(e.chainEnv, r.ID, "")
			e.sweep()
		}
	}
	mustStatus(t, e.run(r.ID), store.ChainRunStopped, store.ChainStopNonConvergence)
	_, raw := e.call(http.MethodGet, "/chains/"+r.ID, nil)
	var detail api.ChainDetailResponse
	if err := json.Unmarshal(raw, &detail); err != nil || len(detail.ConvergenceChecks) != 5 || detail.Run.Outcome != "decision_required" {
		t.Fatalf("%v %s", err, raw)
	}

	// Default entry is fix; the streak starts again.
	b := e.mustResume(r.ID, "resume-fix", nil).Run.ID
	if s := e.snapshot(b); s.Step.Step != store.ChainStepFix {
		t.Fatalf("%+v", s.Step)
	}
	// The fix at seq 1 returns the tree the source review rejected.
	next := e.commit()
	stub := &treeStub{ref: next, pr: next, trees: map[string]string{head: tree1, next: tree1}}
	completeFix(e.chainEnv, b, "")
	stub.install(e.chainEnv, publishConfig(t))
	e.sweep()
	e.sweepAfter(time.Minute)
	e.sweepAfter(30 * time.Second)
	mustStatus(t, e.run(b), store.ChainRunStopped, store.ChainStopNonConvergence)
	c := e.mustResume(b, "resume-review", nil).Run.ID
	if s := e.snapshot(c); s.Step.Step != store.ChainStepReview || !strings.Contains(s.Job.Instructions, "ids=null report=null sha=null") {
		t.Fatalf("%+v %s", s.Step, s.Job.Instructions)
	}
	// An ID carried from another run is unknown in the new one.
	guardReview(e.chainEnv, c, next, []string{"r3-1"})
	completeFix(e.chainEnv, c, "")
	moved := e.commit()
	stub.ref, stub.pr, stub.trees[moved] = moved, moved, tree2
	e.sweep()
	if s := e.snapshot(c); s.Step.Step != store.ChainStepReview || !strings.Contains(s.Job.Instructions, "ids=null") {
		t.Fatalf("%+v %+v", e.run(c), s.Step)
	}
}

func TestConvergenceGuardOffAsksNothing(t *testing.T) {
	e := newChainEnv(t, "off")
	stub := &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree1}}
	r := fixDone(e, stopDefinition(e, "plain"), commitA, "")
	stub.install(e, publishConfig(t))
	e.sweep()
	e.wantReview(r.ID)
	if stub.queries != 0 || len(e.checks(r.ID)) != 0 || e.countRows(`SELECT COUNT(*) FROM chain_fix_trees`) != 0 {
		t.Fatal("guard ran without being configured")
	}
}

// With a state check one observation decides, but only of the head that was checked.
func TestConvergenceTreeRepeatStateTarget(t *testing.T) {
	e := newStateEnv(t)
	d := e.v2StateDefinition("guard-state", false)
	d.ConvergenceGuard = &chain.ConvergenceGuard{Mode: chain.ConvergenceStop, UnresolvedStreak: 2}
	run := e.createDefinedRun(d)
	implement := e.v2Claim(run.ID)
	e.writeHeadReport(implement, 17, commitA)
	e.v2Observation(commitA)
	e.finish(implement)
	e.sweep()
	e.v2Review(run.ID, store.ChainBranchChangesNeeded, commitA)
	e.sweep()
	fix := e.v2Claim(run.ID)
	e.writeHeadReport(fix, 17, commitB)
	e.v2Observation(commitB)
	if got := e.finish(fix); got.Status != store.StatusDone {
		t.Fatalf("fix: %s %q", got.Status, got.LastError)
	}
	stub := &treeStub{ref: commitC, pr: commitC, trees: map[string]string{commitA: tree1, commitB: tree1, commitC: tree1}}
	stub.install(e.chainEnv, publishConfig(t))
	e.sweep()
	e.wantWaiting(run.ID) // C is not the checked state head
	stub.ref, stub.pr = commitB, commitB
	e.sweepAfter(30 * time.Second)
	mustStatus(t, e.run(run.ID), store.ChainRunStopped, store.ChainStopNonConvergence)
	if row := e.tree(run.ID, 3); !row.Confirmed || row.HeadSHA != commitB {
		t.Fatalf("%+v", row)
	}
}

// A process that dies after claiming an observation loses the pending confirmation.
func TestConvergenceLostClaimResetsConfirmation(t *testing.T) {
	e := fixedTo(t, chain.ConvergenceStop, &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree1}})
	e.sweep()
	e.sweepAfter(time.Minute) // first match
	e.now = e.now.Add(30 * time.Second)
	if ok, err := e.st.ClaimChainFixTree(e.ctx, e.tree(e.id, 3), e.now.Add(30*time.Second)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	e.sweepAfter(31 * time.Second)
	e.wantWaiting(e.id)
	e.sweepAfter(30 * time.Second)
	mustStatus(t, e.run(e.id), store.ChainRunStopped, store.ChainStopNonConvergence)
}

var objectAliasRe = regexp.MustCompile(`^c[0-9]+:object\(`)

// checkQueryNesting requires balanced braces that close only at the end of the query, and
// every compared commit to be selected directly under repository.
func checkQueryNesting(query string) error {
	var open []string // the text before each open brace
	start := 0
	for i := 0; i < len(query); i++ {
		if objectAliasRe.MatchString(query[i:]) && (i == 0 || query[i-1] == ' ') {
			if len(open) != 2 || !strings.HasPrefix(open[1], "repository(") {
				return fmt.Errorf("object at byte %d is not a field of repository", i)
			}
		}
		switch query[i] {
		case '{':
			open = append(open, strings.TrimSpace(query[start:i]))
			start = i + 1
		case '}':
			if len(open) == 0 {
				return fmt.Errorf("unmatched } at byte %d", i)
			}
			open = open[:len(open)-1]
			if len(open) == 0 && i != len(query)-1 {
				return fmt.Errorf("query ends early at byte %d", i)
			}
			start = i + 1
		}
	}
	if len(open) != 0 {
		return fmt.Errorf("%d unclosed braces", len(open))
	}
	return nil
}

func TestConvergenceQueries(t *testing.T) {
	for _, q := range []string{fixHeadQuery, fixTreeQuery([]string{commitA}), fixTreeQuery([]string{commitA, commitB, commitC})} {
		if err := checkQueryNesting(q); err != nil {
			t.Errorf("%v: %s", err, q)
		}
	}
}

// approve completes the current review with ok_to_merge and expects the publish step.
func approve(e *chainEnv, id, commit string) {
	e.t.Helper()
	capturePublishReviewAt(e, e.run(id), 17, store.ChainBranchOKToMerge, commit)
	e.sweep()
	if s := e.snapshot(id); s.Run.Status != store.ChainRunRunning || s.Step.Step != store.ChainStepPublish || s.Publish == nil || s.Publish.ExpectedSHA != commit {
		e.t.Fatalf("not published: %+v %+v", s.Run, s.Step)
	}
}

// A stop-mode guard leaves loops that converge alone.
func TestConvergenceLegitimateRuns(t *testing.T) {
	t.Run("approved at the first review", func(t *testing.T) {
		e := newChainEnv(t, "off")
		r := guardedRun(e, "one", chain.ConvergenceStop, 5)
		approve(e, r.ID, commitA)
	})
	t.Run("approved after one fix", func(t *testing.T) {
		e := fixedTo(t, chain.ConvergenceStop, &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree2}})
		e.sweep()
		e.wantReview(e.id)
		if row := e.tree(e.id, 3); row.Result != store.ChainTreeDistinct {
			t.Fatalf("%+v", row)
		}
		approve(e.chainEnv, e.id, commitB)
	})
	t.Run("the same file fixed three times", func(t *testing.T) {
		e := newResumeEnv(t, "off")
		stub := &treeStub{trees: map[string]string{}}
		// change commits new content of one file and moves the fake pull request to it.
		change := func(content string) string {
			if err := os.WriteFile(filepath.Join(e.workdir, "a.txt"), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			e.git("add", "a.txt")
			e.git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "change")
			sha := e.git("rev-parse", "HEAD")
			stub.ref, stub.pr, stub.trees[sha] = sha, sha, e.git("rev-parse", "HEAD^{tree}")
			return sha
		}
		head := change("v0\n")
		r := guardedRun(e.chainEnv, "same-file", chain.ConvergenceStop, 5)
		stub.install(e.chainEnv, publishConfig(t))
		// Each finding is resolved by the next fix but one at most.
		for i, ids := range [][]string{{"r1-1"}, {"r1-1", "r2-1"}, {"r2-1"}} {
			guardReview(e.chainEnv, r.ID, head, ids)
			head = change(fmt.Sprintf("v%d\n", i+1))
			completeFix(e.chainEnv, r.ID, "")
			e.sweep()
			seq := 3 + 2*i
			if row := e.tree(r.ID, seq); row.Result != store.ChainTreeDistinct || row.HeadSHA != head {
				t.Fatalf("seq %d: %+v", seq, row)
			}
		}
		approve(e.chainEnv, r.ID, head)
		checks := e.checks(r.ID)
		if len(checks) != 6 {
			t.Fatalf("%+v", checks)
		}
		for _, c := range checks {
			if c.Result != store.ChainCheckClear || c.Action != store.ChainActionNone {
				t.Fatalf("%+v", c)
			}
		}
	})
}

// A managed worktree's branch is not in the definition: the tree observation takes it from
// the run's allocation (Issue #118). The fix head is settled first by failing the first tree
// query, so only the tree observation sees the allocation's branch.
func TestConvergenceTreeUsesAllocationBranch(t *testing.T) {
	for branch, want := range map[string]bool{"work": true, "other": false} {
		t.Run(branch, func(t *testing.T) {
			stub := &treeStub{ref: commitB, pr: commitB, trees: map[string]string{commitA: tree1, commitB: tree2}, fail: true}
			e := fixedTo(t, chain.ConvergenceStop, stub)
			e.sweep()
			if stub.queries != 1 || e.tree(e.id, 3).Result == store.ChainTreeDistinct {
				t.Fatalf("queries %d: %+v", stub.queries, e.tree(e.id, 3))
			}
			const alloc = "11111111-1111-4111-8111-111111111111"
			now := time.Now().UTC().Format(time.RFC3339Nano)
			e.exec(`INSERT INTO worktree_allocations(id, host, endpoint_json, root, path, repo_path, branch, state, created_at, updated_at)
				VALUES (?, '', '{}', ?, ?, ?, ?, 'present', ?, ?)`, alloc, e.workdir, e.workdir, e.workdir, branch, now, now)
			e.exec(`UPDATE chain_runs SET worktree_allocation_id = ? WHERE id = ?`, alloc, e.id)
			stub.fail = false
			e.now = e.now.Add(time.Minute)
			e.sweep()
			if got := e.tree(e.id, 3).Result == store.ChainTreeDistinct; got != want {
				t.Fatalf("distinct = %v: %+v", got, e.tree(e.id, 3))
			}
		})
	}
}
