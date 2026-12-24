package runtime

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// fixHeadStub serves the publish App's token and the head query of a fix step.
type fixHeadStub struct {
	ref, pr, branch string
	status          int
	tokenStatus     int
	nullRef         bool
	tokens, queries int
}

func (f *fixHeadStub) install(e *chainEnv, cfg *config.Config) {
	e.drv.github = newGitHubPublishClient(cfg)
	e.drv.github.http.Transport = publishRoundTripper(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		status, body := 200, ""
		switch r.URL.Path {
		case "/app/installations/1/access_tokens":
			f.tokens++
			var request struct{ Permissions map[string]string }
			_ = json.Unmarshal(raw, &request)
			if len(request.Permissions) != 3 || request.Permissions["pull_requests"] != "read" ||
				request.Permissions["contents"] != "read" || request.Permissions["metadata"] != "read" {
				e.t.Errorf("token permissions: %s", raw)
			}
			body = `{"token":"read-token"}`
			if f.tokenStatus != 0 {
				status = f.tokenStatus
			}
		case "/graphql":
			f.queries++
			if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > fixHeadReadLimit {
				e.t.Errorf("head query has no %s deadline", fixHeadReadLimit)
			}
			headRef := `{"target":{"oid":"` + f.ref + `"}}`
			if f.nullRef {
				headRef = "null"
			}
			body = `{"data":{"repository":{"id":"repo-node","pullRequest":{"state":"OPEN","headRefName":"` + f.branch +
				`","headRefOid":"` + f.pr + `","headRepository":{"id":"repo-node"},"headRef":` + headRef + `}}}}`
			if f.status != 0 {
				status = f.status
			}
		default:
			e.t.Errorf("unexpected path %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
}

var newHead = strings.Repeat("b", 40)

func stopDefinition(e *chainEnv, id string) *chain.Definition {
	d := e.definition(id, 3, "codex")
	d.Version, d.PublishRepo, d.ReuseVerdictOnSameHead, d.StopOnUnchangedFix = 2, publishRepo, true, true
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	return d
}

// completeFix finishes the current fix job with an optional report declaration.
func completeFix(e *chainEnv, id, declared string) {
	job := e.claimCurrent(id)
	if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
		e.t.Fatal(err)
	}
	step := e.snapshot(id).Step
	reports := []store.ChainReportDigest{{Name: chain.FixReportName(step.Round), SHA256: strings.Repeat("0", 64), Size: 1, FixOutcome: declared}}
	if _, err := e.st.CompleteWithEvidence(e.ctx, job.ID, job.ClaimedBy, "ok", nil, reports, nil); err != nil {
		e.t.Fatal(err)
	}
}

// fixDone runs implement → review (changes_needed at head) → fix (done).
func fixDone(e *chainEnv, d *chain.Definition, head, declared string) *store.ChainRun {
	r := e.createDefinedRun(d)
	capturePublishTarget(e, r, 17)
	e.sweep()
	capturePublishReviewAt(e, r, 17, "changes_needed", head, "owner must decide the API")
	e.sweep()
	completeFix(e, r.ID, declared)
	return r
}

func (e *chainEnv) sweepAfter(d time.Duration) {
	e.now = e.now.Add(d)
	e.sweep()
}

func (e *chainEnv) wantWaiting(id string) {
	e.t.Helper()
	if run := e.run(id); run.Status != store.ChainRunRunning || len(e.steps(id)) != 3 {
		e.t.Fatalf("run moved early: %s %s, %d steps", run.Status, run.StopReason, len(e.steps(id)))
	}
}

func (e *chainEnv) fixHead(id string) *store.ChainFixHead {
	e.t.Helper()
	h, err := e.st.GetChainFixHead(e.ctx, id, 3)
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

func (e *chainEnv) wantReview(id string) {
	e.t.Helper()
	steps := e.steps(id)
	if e.run(id).Status != store.ChainRunRunning || len(steps) != 4 || steps[3].Step != store.ChainStepReview {
		e.t.Fatalf("no re-review: %+v, %d steps", e.run(id), len(steps))
	}
}

func TestFixNoChangeSettlesThenStops(t *testing.T) {
	e := newChainEnv(t, "off")
	stub := &fixHeadStub{ref: testCommit, pr: testCommit, branch: "work"}
	r := fixDone(e, stopDefinition(e, "unchanged"), testCommit, "")
	stub.install(e, publishConfig(t))

	for _, wait := range []time.Duration{0, 30 * time.Second} { // before the settle time
		e.sweepAfter(wait)
		e.wantWaiting(r.ID)
		if h := e.fixHead(r.ID); h.State != store.ChainFixHeadPending || h.LastObservedSHA != "" {
			t.Fatalf("counted before settle: %+v", h)
		}
	}
	e.sweepAfter(time.Second) // next_attempt_at not reached
	if stub.queries != 2 {
		t.Fatalf("queries = %d", stub.queries)
	}
	e.sweepAfter(29 * time.Second) // first match after settle
	e.wantWaiting(r.ID)
	stub.status = 502
	e.sweepAfter(30 * time.Second)
	stub.status = 0
	e.sweepAfter(30 * time.Second) // counts as the first match again
	e.wantWaiting(r.ID)
	e.sweepAfter(30 * time.Second)

	mustStatus(t, e.run(r.ID), store.ChainRunStopped, store.ChainStopFixNoChange)
	if h := e.fixHead(r.ID); h.Result != store.ChainFixUnchanged || h.HeadSHA != testCommit || h.Source != store.ChainFixHeadGitHub {
		t.Fatalf("fix head: %+v", h)
	}
	if len(e.steps(r.ID)) != 3 {
		t.Fatal("a review was created")
	}
	var stopped []*store.ChainNotification
	for _, n := range e.notifications(r.ID) {
		if n.Kind == store.ChainNotifyStopped {
			stopped = append(stopped, n)
		}
	}
	if len(stopped) != 1 {
		t.Fatalf("notifications: %d", len(stopped))
	}
	outcome, err := e.st.GetChainOutcome(e.ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	limit := outcome.RoundLimit
	if outcome.Decision != "pending" || limit.Cause != store.ChainStopFixNoChange || limit.FixRound != 2 || limit.Seq != 3 ||
		limit.RoundsCompleted != 0 || limit.ReviewSeq != 2 || limit.ReviewRunID != r.ID || limit.ReviewJobID == 0 ||
		limit.FinalVerdict != store.ChainBranchChangesNeeded || limit.FindingsStatus != "reported" || limit.FixHeadSHA != testCommit {
		t.Fatalf("evidence: %s %+v", outcome.Decision, limit)
	}
	var payload struct {
		RoundLimit json.RawMessage `json:"round_limit"`
	}
	_ = json.Unmarshal([]byte(stopped[0].PayloadJSON), &payload)
	shown, _ := json.Marshal(limit)
	if string(shown) != string(payload.RoundLimit) {
		t.Fatalf("notification and show differ:\n%s\n%s", payload.RoundLimit, shown)
	}
	message := chainNotificationMessage(stopped[0])
	for _, want := range []string{
		"fix round 2（seq 3、ジョブ #", "は変更なし（head " + testCommit + " はレビュー済み commit と同一、github）。再レビューは省略しました。",
		"owner must decide the API", "quota-fleet chain resume " + r.ID, "既定の開始工程は fix です。",
	} {
		if !strings.Contains(message, want) {
			t.Errorf("message lacks %q:\n%s", want, message)
		}
	}
}

func TestFixNoChangeObservedChanges(t *testing.T) {
	for _, tc := range []struct{ name, ref, pr, head string }{
		{"push not yet on the PR", newHead, testCommit, newHead},
		{"stale branch ref", testCommit, newHead, newHead},
		{"both moved", newHead, newHead, newHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChainEnv(t, "off")
			stub := &fixHeadStub{ref: tc.ref, pr: tc.pr}
			r := fixDone(e, stopDefinition(e, "moved"), testCommit, store.ChainFixOutcomeNoChange)
			stub.install(e, publishConfig(t))
			e.sweep()
			e.wantReview(r.ID)
			if h := e.fixHead(r.ID); h.Result != store.ChainFixChanged || h.HeadSHA != tc.head || h.RefSHA != tc.ref || h.PRHeadSHA != tc.pr || stub.queries != 1 {
				t.Fatalf("fix head: %+v", h)
			}
		})
	}
	t.Run("ref moves between the two matches", func(t *testing.T) {
		e := newChainEnv(t, "off")
		stub := &fixHeadStub{ref: testCommit, pr: testCommit}
		r := fixDone(e, stopDefinition(e, "late"), testCommit, "")
		stub.install(e, publishConfig(t))
		e.sweep()
		e.sweepAfter(time.Minute)
		e.wantWaiting(r.ID)
		stub.ref = newHead
		e.sweepAfter(30 * time.Second)
		e.wantReview(r.ID)
	})
}

func TestFixNoChangeUnobservedHead(t *testing.T) {
	for _, tc := range []struct {
		name, declared string
		stub           fixHeadStub
		stops          bool
	}{
		{"server errors", "", fixHeadStub{status: 502}, false},
		{"server errors with declaration", store.ChainFixOutcomeNoChange, fixHeadStub{status: 502}, true},
		{"token failure", "", fixHeadStub{tokenStatus: 500}, false},
		{"deleted branch", store.ChainFixOutcomeNoChange, fixHeadStub{ref: testCommit, pr: testCommit, nullRef: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChainEnv(t, "off")
			stub := tc.stub
			r := fixDone(e, stopDefinition(e, "errors"), testCommit, tc.declared)
			stub.install(e, publishConfig(t))
			e.sweep()
			e.wantWaiting(r.ID)
			e.sweepAfter(11 * time.Minute)
			if h := e.fixHead(r.ID); h.Source != store.ChainFixHeadUnavailable || h.HeadSHA != "" {
				t.Fatalf("fix head: %+v", h)
			}
			if !tc.stops {
				e.wantReview(r.ID)
				return
			}
			mustStatus(t, e.run(r.ID), store.ChainRunStopped, store.ChainStopFixNoChange)
			n := e.notifications(r.ID)
			if m := chainNotificationMessage(n[len(n)-1]); !strings.Contains(m, "head 未検証、fix の申告による") {
				t.Fatalf("message: %s", m)
			}
		})
	}
}

func TestFixNoChangeWithoutObservation(t *testing.T) {
	t.Run("app not configured", func(t *testing.T) {
		e := newChainEnv(t, "off")
		r := fixDone(e, stopDefinition(e, "no-app"), testCommit, "")
		e.sweep()
		e.wantReview(r.ID)
	})
	t.Run("workspace branch differs", func(t *testing.T) {
		e := newChainEnv(t, "off")
		stub := &fixHeadStub{ref: testCommit, pr: testCommit, branch: "other"}
		d := stopDefinition(e, "branch")
		d.Workspace.WorktreeSpec = &store.WorktreeSpec{RepoPath: e.workdir, BaseRef: "main", Branch: "work"}
		r := fixDone(e, d, testCommit, "")
		stub.install(e, publishConfig(t))
		e.sweep()
		e.wantReview(r.ID)
		if h := e.fixHead(r.ID); h.Source != store.ChainFixHeadUnavailable || !strings.Contains(h.Detail, "other") {
			t.Fatalf("fix head: %+v", h)
		}
	})
	t.Run("flag off", func(t *testing.T) {
		e := newChainEnv(t, "off")
		d := stopDefinition(e, "off")
		d.StopOnUnchangedFix = false
		r := fixDone(e, d, testCommit, store.ChainFixOutcomeNoChange)
		e.sweep()
		e.wantReview(r.ID)
		if _, err := e.st.GetChainFixHead(e.ctx, r.ID, 3); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("observed without the flag: %v", err)
		}
	})
}

func TestFixHeadRowIsStable(t *testing.T) {
	e := newChainEnv(t, "off")
	first, err := e.st.EnsureChainFixHead(e.ctx, "run", 3, 7, testCommit, e.now)
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.st.EnsureChainFixHead(e.ctx, "run", 3, 7, newHead, e.now.Add(time.Hour))
	if err != nil || !again.DoneSeenAt.Equal(first.DoneSeenAt) || again.ComparedCommit != testCommit {
		t.Fatalf("pending row changed: %+v %v", again, err)
	}
	again.State, again.Source = store.ChainFixHeadFinal, store.ChainFixHeadUnavailable
	if err := e.st.SaveChainFixHead(e.ctx, again); err != nil {
		t.Fatal(err)
	}
	again.Source, again.Result = store.ChainFixHeadGitHub, store.ChainFixUnchanged
	if err := e.st.SaveChainFixHead(e.ctx, again); err != nil {
		t.Fatal(err)
	}
	if h := e.fixHead("run"); h.Source != store.ChainFixHeadUnavailable || h.Result != "" {
		t.Fatalf("final row changed: %+v", h)
	}
}

func TestFixOutcomeCapture(t *testing.T) {
	e := newResumeEnv(t, "off")
	r := e.createDefinedRun(stopDefinition(e.chainEnv, "capture"))
	capturePublishTarget(e.chainEnv, r, 17)
	e.sweep()
	capturePublishReviewAt(e.chainEnv, r, 17, "changes_needed", e.head)
	e.sweep()
	job := e.claimCurrent(r.ID)
	sh := e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})})
	for body, want := range map[string]string{
		" qf-fix-outcome: no_change \r\nwhy\n": store.ChainFixOutcomeNoChange,
		"done\nqf-fix-outcome: no_change\n":    "",
		"qf-fix-outcome: no_changes":           "",
	} {
		e.report(r.ID, "2-fix.md", body)
		reports, err := sh.captureReports(e.ctx, job)
		i := slices.IndexFunc(reports, func(d store.ChainReportDigest) bool { return d.Name == "2-fix.md" })
		if err != nil || i < 0 || reports[i].FixOutcome != want {
			t.Fatalf("%q: %+v %v", body, reports, err)
		}
	}
	e.report(r.ID, "2-fix.md", "qf-fix-outcome: no_change\n")
	e.finishWithShepherd(sh, job)
	if got := e.snapshot(r.ID).FixDeclared; got != store.ChainFixOutcomeNoChange {
		t.Fatalf("declared = %q", got)
	}
}

// A resumed run that stops again at its first step points its resume at the run that has
// the review, and resuming that run answers the decision.
func TestFixNoChangeResumeChain(t *testing.T) {
	e := newResumeEnv(t, "off")
	stub := &fixHeadStub{ref: e.head, pr: e.head}
	cfg := publishConfig(t)
	settle := func(id string) {
		t.Helper()
		stub.install(e.chainEnv, cfg)
		e.sweep()
		e.sweepAfter(time.Minute)
		e.sweepAfter(30 * time.Second)
		mustStatus(t, e.run(id), store.ChainRunStopped, store.ChainStopFixNoChange)
	}
	a := e.createDefinedRun(stopDefinition(e.chainEnv, "chain-a"))
	capturePublishTarget(e.chainEnv, a, 17)
	e.sweep()
	e.report(a.ID, "1-review.md", "findings\n")
	capturePublishReviewAt(e.chainEnv, a, 17, "changes_needed", e.head, "decide")
	e.sweep()
	completeFix(e.chainEnv, a.ID, "")
	settle(a.ID)

	b := e.mustResume(a.ID, "resume-b", nil).Run.ID
	completeFix(e.chainEnv, b, "")
	settle(b)
	outcome, err := e.st.GetChainOutcome(e.ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	limit := outcome.RoundLimit
	if !strings.HasPrefix(limit.ResumeCommand, "quota-fleet chain resume "+a.ID+" ") || limit.ReviewRunID != a.ID ||
		limit.ReportPath != ".qf-chain/"+b+"/1-review.md" || len(limit.ReportSHA256) != 64 {
		t.Fatalf("evidence of the resumed run: %+v", limit)
	}
	status, _, bad := e.resume(b, map[string]any{"request_id": "resume-b-itself"})
	if status != 409 || bad.Code != "no_reusable_checkpoint" || bad.Details["checkpoint_run_id"] != a.ID {
		t.Fatalf("resume of b: %d %+v", status, bad)
	}

	c := e.mustResume(a.ID, "resume-c", nil).Run.ID
	_, raw := e.call(http.MethodGet, "/chains/"+b, nil)
	var detail api.ChainDetailResponse
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Run.Decision != "resumed" || detail.Run.ResumedRunID != c || detail.Run.ResolvedByRunID != c {
		t.Fatalf("b decision: %s", raw)
	}
	_, raw = e.call(http.MethodGet, "/chains?status=stopped", nil)
	var list api.ListChainsResponse
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	for _, run := range list.Runs {
		if run.Decision != "resumed" {
			t.Fatalf("list: %s", raw)
		}
	}

	completeFix(e.chainEnv, c, "")
	settle(c)
	outcome, err = e.st.GetChainOutcome(e.ctx, c)
	if err != nil || outcome.Decision != "pending" || !strings.Contains(outcome.RoundLimit.ResumeCommand, a.ID) {
		t.Fatalf("c: %+v %v", outcome, err)
	}
}
