package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type fakePRReader struct {
	mu    sync.Mutex
	state chain.PRState
	err   error
	// onRead runs once, during a resume's verification (after the workdir git checks).
	onRead func()
}

func (f *fakePRReader) ReadPR(context.Context, string, int) (chain.PRState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, err := f.state, f.err
	if hook := f.onRead; hook != nil {
		f.onRead = nil
		hook()
	}
	return state, err
}

type localWorkdirs struct{}

func (localWorkdirs) FileAccessForWorkdir(_, wd string) (adapter.FileAccess, error) {
	return adapter.NewLocalFileAccess(wd), nil
}

type resumeEnv struct {
	*chainEnv
	head string
	pr   *fakePRReader
	url  string

	grant       chain.PublishGrant
	extraTokens []config.APITokenConfig
}

func newResumeEnv(t *testing.T, gateMode string) *resumeEnv {
	t.Helper()
	e := &resumeEnv{chainEnv: newChainEnv(t, gateMode)}
	e.git("init", "-q")
	if err := os.WriteFile(filepath.Join(e.workdir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.git("add", "a.txt")
	e.git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "a")
	e.head = e.git("rev-parse", "HEAD")
	e.pr = &fakePRReader{state: chain.PRState{RepoID: "repo-node", Number: 17, State: "OPEN", Head: e.head, Draft: true}}
	e.grant = chain.PublishGrant{Status: chain.PublishGrantOK, RepoID: "repo-node"}
	e.serve()
	return e
}

func (e *resumeEnv) git(args ...string) string {
	e.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", e.workdir}, args...)...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *resumeEnv) ResolvePublishRepo(context.Context, string) chain.PublishGrant { return e.grant }

// serve (re)starts the API on the current store.
func (e *resumeEnv) serve() {
	cfg := publishConfig(e.t)
	cfg.API.Tokens[0].Scopes = append(cfg.API.Tokens[0].Scopes, config.ScopeRead)
	cfg.API.Tokens = append(cfg.API.Tokens, e.extraTokens...)
	srv := api.NewServer(e.st, api.Options{
		Config: cfg, Tokens: cfg.API.Tokens, GateMode: e.gateMode, Pools: e.pools,
		Now: e.nowFn, SnapshotLoader: e.snap.load, Logger: discardLogger(),
		PRReader: e.pr, WorkdirAccess: localWorkdirs{}, PublishGrants: e,
	})
	ts := httptest.NewServer(srv.Handler())
	e.t.Cleanup(ts.Close)
	e.url = ts.URL
}

func (e *resumeEnv) call(method, path string, body any) (int, []byte) {
	e.t.Helper()
	b, _ := json.Marshal(body)
	req, err := http.NewRequest(method, e.url+path, bytes.NewReader(b))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer registration-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Error(err)
		return 0, nil
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (e *resumeEnv) resume(source string, body map[string]any) (int, api.ChainDetailResponse, api.ResumeErrorResponse) {
	e.t.Helper()
	status, raw := e.call(http.MethodPost, "/chains/"+source+"/resume", body)
	var ok api.ChainDetailResponse
	var bad api.ResumeErrorResponse
	if status == http.StatusOK || status == http.StatusCreated {
		if err := json.Unmarshal(raw, &ok); err != nil {
			e.t.Error(err)
		}
	} else if err := json.Unmarshal(raw, &bad); err != nil {
		e.t.Errorf("HTTP %d: %s", status, raw)
	}
	return status, ok, bad
}

func (e *resumeEnv) mustResume(source, reqID string, extra map[string]any) api.ChainDetailResponse {
	e.t.Helper()
	body := map[string]any{"request_id": reqID}
	for k, v := range extra {
		body[k] = v
	}
	status, ok, bad := e.resume(source, body)
	if status != http.StatusCreated {
		e.t.Fatalf("resume: HTTP %d %+v", status, bad)
	}
	return ok
}

func (e *resumeEnv) report(runID, name, body string) {
	e.t.Helper()
	p := filepath.Join(e.workdir, ".qf-chain", runID, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// newReuseRun is newPublishRun with the standard same-head verdict reuse setting.
func newReuseRun(e *chainEnv, id string) *store.ChainRun {
	d := e.definition(id, 3, "codex")
	d.Steps.Fix.Effort, d.Steps.Review.Effort = "high", "medium"
	d.Version, d.PublishRepo, d.ReuseVerdictOnSameHead = 2, publishRepo, true
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}} prev={{prev_review.verdict}}@{{prev_review.reviewed_commit}} findings={{prev_review.unresolved_findings}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	return e.createDefinedRun(d)
}

// commit moves the workdir and the pull request to a new head.
func (e *resumeEnv) commit() string {
	e.t.Helper()
	e.git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "moved")
	e.pr.state.Head = e.git("rev-parse", "HEAD")
	return e.pr.state.Head
}

// stoppedAtFix runs implement → review (changes_needed) → fix (failed).
func (e *resumeEnv) stoppedAtFix(id string) *store.ChainRun {
	e.t.Helper()
	r := newReuseRun(e.chainEnv, id)
	capturePublishTarget(e.chainEnv, r, 17)
	e.sweep()
	e.report(r.ID, "1-review.md", "findings\n")
	capturePublishReviewAt(e.chainEnv, r, 17, "changes_needed", e.head)
	e.sweep()
	e.failCurrent(r.ID)
	e.sweep()
	mustStatus(e.t, e.run(r.ID), store.ChainRunStopped, store.ChainStopStepFailed)
	return e.run(r.ID)
}

// sourceRows dumps every row that belongs to a run, to prove a resume never changes them.
func (e *resumeEnv) sourceRows(runID string) string {
	e.t.Helper()
	db := e.raw()
	var out strings.Builder
	for _, q := range []string{
		`SELECT * FROM chain_runs WHERE id=?`, `SELECT * FROM chain_steps WHERE run_id=?`,
		`SELECT * FROM chain_artifacts WHERE run_id=?`, `SELECT * FROM chain_publish_targets WHERE run_id=?`,
		`SELECT * FROM chain_publish WHERE run_id=?`, `SELECT run_id,revision,kind,payload_json FROM chain_notifications WHERE run_id=?`,
		`SELECT d.* FROM chain_report_digests d JOIN jobs j ON j.id=d.job_id WHERE j.chain_run_id=?`,
		`SELECT * FROM jobs WHERE chain_run_id=?`, `SELECT * FROM held_jobs WHERE chain_run_id=?`,
	} {
		rows, err := db.Query(q, runID)
		if err != nil {
			e.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				e.t.Fatal(err)
			}
			b, _ := json.Marshal(vals)
			out.Write(b)
			out.WriteByte('\n')
		}
		rows.Close()
	}
	return out.String()
}

func TestResumeFixToReady(t *testing.T) {
	e := newResumeEnv(t, "off")
	src := e.stoppedAtFix("resume-main")
	e.report(".", "../.fleet/runs/1/agent.log", "runtime files do not make the workdir dirty")
	// The saved model selection is carried over, never chosen again (docs/28).
	const selection = `{"steps":[]}`
	e.exec(`UPDATE chain_runs SET selection_json = ? WHERE id = ?`, selection, src.ID)
	before := e.sourceRows(src.ID)

	got := e.mustResume(src.ID, "resume-main-1", map[string]any{"reason": "worker outage"})
	id := got.Run.ID
	if got.Run.ResumedFromRunID != src.ID || got.Run.ResumedFromSeq != 3 || len(got.Steps) != 1 || got.Steps[0].Step != store.ChainStepFix {
		t.Fatalf("resumed run: %+v %+v", got.Run, got.Steps)
	}
	if carried := e.run(id).SelectionJSON; carried != selection {
		t.Fatalf("selection_json = %q", carried)
	}
	pv := got.ResumeProvenance
	if pv == nil || pv.CheckpointStep != "review" || pv.VerifiedHeadSHA != e.head || len(pv.ReusedArtifacts) != 1 || len(pv.ReusedArtifacts[0].SHA256) != 64 {
		t.Fatalf("provenance: %+v", pv)
	}
	copied, err := os.ReadFile(filepath.Join(e.workdir, ".qf-chain", id, "1-review.md"))
	if err != nil || string(copied) != "findings\n" {
		t.Fatalf("copied report: %q %v", copied, err)
	}
	if _, err := os.Stat(filepath.Join(e.workdir, ".qf-chain", id, "2")); !os.IsNotExist(err) {
		t.Fatalf("verdict directory must not be copied: %v", err)
	}

	// A resend, also after a restart, returns the same run without touching GitHub.
	e.pr.err = errors.New("down")
	e.reopen()
	e.serve()
	status, again, _ := e.resume(src.ID, map[string]any{"request_id": "resume-main-1", "reason": "worker outage"})
	if status != http.StatusOK || again.Run.ID != id || again.Created == nil || *again.Created {
		t.Fatalf("resend: %d %+v", status, again.Run)
	}
	if status, _, bad := e.resume(src.ID, map[string]any{"request_id": "resume-main-1", "reason": "other"}); status != 409 || bad.Code != "request_id_conflict" {
		t.Fatalf("changed resend: %d %+v", status, bad)
	}
	e.pr.err = nil
	if status, _, bad := e.resume(src.ID, map[string]any{"request_id": "resume-main-2"}); status != 409 || bad.Code != "active_resumed_run_exists" {
		t.Fatalf("second resume: %d %+v", status, bad)
	}
	// POST /chains never treats a resumed run as its own earlier registration.
	r := e.run(id)
	if _, _, err := e.st.CreateChainRun(e.ctx, store.CreateChainRunParams{
		RequestID: r.RequestID, Owner: r.Owner, Title: r.Title, DefinitionJSON: r.DefinitionJSON,
		DefinitionHash: r.DefinitionHash, DefinitionVersion: r.DefinitionVersion, MaxRounds: 1, MaxSteps: 3,
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("shared request_id: %v", err)
	}
	session := connectChainMCP(t, e.ctx, e.url, "stdio", "registration-token")
	detail := callChainMCP[api.ChainDetailResponse](t, e.ctx, session, "get_chain", map[string]string{"id": id})
	source := callChainMCP[api.ChainDetailResponse](t, e.ctx, session, "get_chain", map[string]string{"id": src.ID})
	if detail.ResumeProvenance == nil || detail.ResumeProvenance.VerifiedHeadSHA != pv.VerifiedHeadSHA ||
		len(source.ResumedByRunIDs) != 1 || source.ResumedByRunIDs[0] != id {
		t.Fatalf("MCP lost resume links: %+v / %+v", detail.ResumeProvenance, source.ResumedByRunIDs)
	}
	var definition map[string]any
	if err := json.Unmarshal([]byte(r.DefinitionJSON), &definition); err != nil {
		t.Fatal(err)
	}
	definition["request_id"] = r.RequestID
	collision, err := session.CallTool(e.ctx, &mcp.CallToolParams{
		Name: "create_chain", Arguments: map[string]any{"definition": definition},
	})
	if err != nil || !collision.IsError || !strings.Contains(collision.Content[0].(*mcp.TextContent).Text, "HTTP 409") {
		t.Fatalf("MCP reused a resume request_id: %+v %v", collision, err)
	}
	if status, _ := e.call(http.MethodPost, "/jobs/"+strconv.FormatInt(*e.steps(id)[0].JobID, 10)+"/requeue", nil); status == http.StatusOK {
		t.Fatal("requeue of a resumed chain job succeeded")
	}

	if job := e.finishCurrent(id, ""); job.Effort != "high" {
		t.Fatalf("resumed fix effort: %q", job.Effort)
	}
	fixed := e.commit()
	e.sweep()
	e.wantPriorReview(id, e.head)
	if job := e.snapshot(id).Job; job.Effort != "medium" {
		t.Fatalf("resumed review effort: %q", job.Effort)
	}
	capturePublishReviewAt(e.chainEnv, e.run(id), 17, "ok_to_merge", fixed)
	e.sweep()
	f := &githubPublishStub{
		Read:   func(n int) string { return publishObservation("repo-node", fixed, n == 1) },
		Mutate: func() (string, error) { return mutationSuccess, nil },
	}
	installGitHubStub(e.chainEnv, f, publishConfig(t))
	if err := e.drv.publishOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	mustStatus(t, e.run(id), store.ChainRunCompleted, "")
	if f.Mutations != 1 {
		t.Fatalf("mutations=%d", f.Mutations)
	}
	steps := e.steps(id)
	if len(steps) != 3 || steps[0].Step != "fix" || steps[1].Step != "review" || steps[2].Step != "publish" {
		t.Fatalf("steps: %+v", steps)
	}
	if after := e.sourceRows(src.ID); after != before {
		t.Fatalf("source changed:\n%s\n---\n%s", before, after)
	}
	_, raw := e.call(http.MethodGet, "/chains/"+src.ID, nil)
	if !strings.Contains(string(raw), `"resumed_by_run_ids":["`+id+`"]`) {
		t.Fatalf("source detail: %s", raw)
	}
}

// wantPriorReview checks that the current review was told about the source verdict.
func (e *resumeEnv) wantPriorReview(runID, sha string) {
	e.t.Helper()
	snap := e.snapshot(runID)
	if snap.Step.Step != store.ChainStepReview || !strings.Contains(snap.Job.Instructions, "prev=changes_needed@"+sha) {
		e.t.Fatalf("review context: %+v %q", snap.Step, snap.Job.Instructions)
	}
}

// A fix that leaves the head unchanged cannot turn the source verdict into ok_to_merge,
// also not through a later resume of the stopped resumed run.
func TestResumeSameHeadVerdictGuard(t *testing.T) {
	e := newResumeEnv(t, "off")
	src := e.stoppedAtFix("resume-guard")
	id := e.mustResume(src.ID, "guard-1", nil).Run.ID
	e.finishCurrent(id, "") // fix without a new commit
	e.sweep()
	for i, reqID := range []string{"guard-2", "guard-3", ""} {
		e.wantPriorReview(id, e.head)
		capturePublishReviewAt(e.chainEnv, e.run(id), 17, "ok_to_merge", e.head)
		e.sweep()
		mustStatus(t, e.run(id), store.ChainRunStopped, store.ChainStopVerdictUnavailable)
		if reqID == "" {
			break
		}
		if i == 0 { // resume at review, with the stopped fix run as the checkpoint
			id = e.mustResume(id, reqID, nil).Run.ID
		} else { // seq 1 stopped: resume the original run, moved back to review
			id = e.mustResume(src.ID, reqID, map[string]any{"entry_step": "review"}).Run.ID
		}
	}
	if n := e.countRows(`SELECT COUNT(*) FROM chain_publish`); n != 0 {
		t.Fatalf("publish rows: %d", n)
	}
	// The same verdict on the same head is accepted.
	id = e.mustResume(src.ID, "guard-4", map[string]any{"entry_step": "review"}).Run.ID
	capturePublishReviewAt(e.chainEnv, e.run(id), 17, "changes_needed", e.head)
	e.sweep()
	if st := e.snapshot(id).Step; st.Step != store.ChainStepFix {
		t.Fatalf("same verdict: %+v %+v", st, e.run(id))
	}
}

func TestResumeRequiresCheckpointEvidence(t *testing.T) {
	e := newResumeEnv(t, "off")
	src := e.stoppedAtFix("resume-evidence")
	e.report(src.ID, "1-review.md", "edited findings\n")
	e.report(src.ID, "design.md", "written after the checkpoint\n")
	status, _, bad := e.resume(src.ID, map[string]any{"request_id": "edited"})
	if status != 409 || bad.Code != "artifact_changed" || bad.Details["recommended_entry_step"] != "review" {
		t.Fatalf("edited report: %d %+v", status, bad)
	}
	got := e.mustResume(src.ID, "edited-reverify", map[string]any{"on_stale_checkpoint": "reverify"})
	if got.Steps[0].Step != "review" || len(got.ResumeProvenance.ReusedArtifacts) != 0 {
		t.Fatalf("reverify: %+v", got.ResumeProvenance)
	}
	if _, err := e.st.CancelChainRun(e.ctx, got.Run.ID, "test"); err != nil {
		t.Fatal(err)
	}

	e.report(src.ID, "1-review.md", "findings\n")
	if _, err := e.raw().Exec(`DELETE FROM chain_report_digests`); err != nil {
		t.Fatal(err)
	}
	status, _, bad = e.resume(src.ID, map[string]any{"request_id": "no-evidence"})
	if status != 409 || bad.Code != "artifact_unverified" {
		t.Fatalf("no evidence: %d %+v", status, bad)
	}
}

// A normal run and a resumed run never share a workspace, whichever commits first.
func TestResumeWorkspaceExclusionBothOrders(t *testing.T) {
	e := newResumeEnv(t, "off")
	src := e.stoppedAtFix("resume-workspace")
	create := func(reqID string) (*store.ChainRun, error) {
		first, err := e.st.GetChainRun(e.ctx, src.ID)
		if err != nil {
			t.Fatal(err)
		}
		job := e.steps(src.ID)[0]
		run, _, err := e.st.CreateChainRun(e.ctx, store.CreateChainRunParams{
			RequestID: reqID, Owner: first.Owner, Title: first.Title, DefinitionJSON: first.DefinitionJSON,
			DefinitionHash: first.DefinitionHash, DefinitionVersion: 2, MaxRounds: 3, MaxSteps: 6,
			WorkspaceKey: first.WorkspaceKey, FirstStep: job.Step,
			First: store.ChainStepWrite{Params: store.CreateJobParams{Title: "t", Agent: "codex", Workdir: e.workdir}},
		})
		return run, err
	}

	resumed := e.mustResume(src.ID, "workspace-resume", nil).Run.ID
	if _, err := create("workspace-late"); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "workspace_in_use") {
		t.Fatalf("create after resume: %v", err)
	}
	if _, err := e.st.CancelChainRun(e.ctx, resumed, "test"); err != nil {
		t.Fatal(err)
	}

	normal, err := create("workspace-early")
	if err != nil {
		t.Fatal(err)
	}
	status, _, bad := e.resume(src.ID, map[string]any{"request_id": "workspace-blocked"})
	if status != 409 || bad.Code != "workspace_in_use" || bad.Details["run_id"] != normal.ID {
		t.Fatalf("resume after create: %d %+v", status, bad)
	}
}

// Chain work that starts, or is still claimed, while a resume verifies the workspace keeps
// it from enqueuing a fix for a checkout that is no longer the verified one.
func TestResumeRejectsWorkspaceActivityDuringVerification(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		claimed    bool
	}{
		{"competing run ran and ended", "workspace_changed", false},
		{"cancelled run still has a claimed job", "workspace_in_use", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newResumeEnv(t, "off")
			src := e.stoppedAtFix("resume-window")
			verified := e.head
			e.pr.onRead = func() {
				other := newReuseRun(e.chainEnv, "resume-window-other")
				if tc.claimed {
					e.claimCurrent(other.ID)
				}
				if _, err := e.st.CancelChainRun(e.ctx, other.ID, "test"); err != nil {
					t.Error(err)
				}
				e.git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "competing")
			}
			status, _, bad := e.resume(src.ID, map[string]any{"request_id": "window"})
			if status != 409 || bad.Code != tc.code {
				t.Fatalf("HTTP %d %+v, want 409 %s", status, bad, tc.code)
			}
			if e.git("rev-parse", "HEAD") == verified {
				t.Fatal("the competing run did not move the checkout")
			}
			if n := e.countRows(`SELECT COUNT(*) FROM chain_runs WHERE resumed_from_run_id != ''`); n != 0 {
				t.Fatalf("stale resume was enqueued: %d", n)
			}
			dirs, err := os.ReadDir(filepath.Join(e.workdir, ".qf-chain"))
			if err != nil || len(dirs) != 1 || dirs[0].Name() != src.ID {
				t.Fatalf("a rejected resume left files: %v %v", dirs, err)
			}
			// The retry verifies again and sees the moved checkout.
			status, _, bad = e.resume(src.ID, map[string]any{"request_id": "window"})
			if status != 409 || bad.Code != "head_sha_workdir_mismatch" {
				t.Fatalf("retry: %d %+v", status, bad)
			}
		})
	}
}

func TestResumeRejectsStaleState(t *testing.T) {
	e := newResumeEnv(t, "off")
	src := e.stoppedAtFix("resume-stale")
	before := e.sourceRows(src.ID)
	good := e.pr.state
	other := strings.Repeat("a", 40)
	reviewPath := filepath.Join(e.workdir, ".qf-chain", src.ID, "1-review.md")
	report := func() { e.report(src.ID, "1-review.md", "findings\n") }
	for _, tc := range []struct {
		name   string
		setup  func()
		extra  map[string]any
		status int
		code   string
	}{
		{"publish entry", nil, map[string]any{"entry_step": "publish"}, 409, "publish_resume_disallowed"},
		{"forward entry", nil, map[string]any{"entry_step": "implement"}, 409, "entry_step_not_allowed"},
		{"unknown key", nil, map[string]any{"command": "x"}, 400, "invalid_request"},
		{"github down", func() { e.pr.err = chain.ErrPRUnavailable }, nil, 503, "github_unavailable"},
		{"app not installed", func() { e.grant = chain.PublishGrant{Status: chain.PublishGrantNotInstalled} }, nil, 403, "forbidden"},
		{"grant unavailable", func() { e.grant = chain.PublishGrant{Status: chain.PublishGrantUnavailable} }, nil, 503, "publish_grant_unavailable"},
		{"repository recreated", func() { e.grant.RepoID = "new-node" }, nil, 403, "forbidden"},
		{"repo mismatch", func() { e.pr.state.RepoID = "other" }, nil, 409, "publish_target_mismatch"},
		{"closed", func() { e.pr.state.State = "CLOSED" }, nil, 409, "pr_not_open"},
		{"ready", func() { e.pr.state.Draft = false }, nil, 409, "pr_already_ready"},
		{"workdir behind", func() { e.pr.state.Head = other }, map[string]any{"on_stale_checkpoint": "reverify"}, 409, "head_sha_workdir_mismatch"},
		{"dirty", func() { _ = os.WriteFile(filepath.Join(e.workdir, "b.txt"), []byte("b"), 0o644) }, nil, 409, "workdir_dirty"},
		{"report missing", func() { _ = os.Remove(reviewPath) }, nil, 409, "artifact_missing"},
		{"report link", func() {
			_ = os.Remove(reviewPath)
			_ = os.Symlink(filepath.Join(e.workdir, "a.txt"), reviewPath)
		}, map[string]any{"on_stale_checkpoint": "reverify"}, 409, "artifact_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.pr.state, e.pr.err = good, nil
			e.grant = chain.PublishGrant{Status: chain.PublishGrantOK, RepoID: "repo-node"}
			_ = os.Remove(filepath.Join(e.workdir, "b.txt"))
			_ = os.Remove(reviewPath)
			report()
			if tc.setup != nil {
				tc.setup()
			}
			body := map[string]any{"request_id": "stale-" + tc.name}
			for k, v := range tc.extra {
				body[k] = v
			}
			status, _, bad := e.resume(src.ID, body)
			if status != tc.status || bad.Code != tc.code {
				t.Fatalf("HTTP %d %+v, want %d %s", status, bad, tc.status, tc.code)
			}
			if n := e.countRows(`SELECT COUNT(*) FROM chain_runs`); n != 1 {
				t.Fatalf("a rejected resume wrote a run: %d", n)
			}
		})
	}
	e.pr.err = nil
	e.grant = chain.PublishGrant{Status: chain.PublishGrantOK, RepoID: "repo-node"}
	_ = os.Remove(reviewPath)

	// A missing review report falls back to a new review only when asked.
	e.pr.state = good
	got := e.mustResume(src.ID, "fallback-report", map[string]any{"on_stale_checkpoint": "reverify"})
	if got.Steps[0].Step != "review" || got.ResumeProvenance.EntryReason != chain.EntryReasonFallbackReverify {
		t.Fatalf("fallback: %+v", got.ResumeProvenance)
	}
	if _, err := e.st.CancelChainRun(e.ctx, got.Run.ID, "test"); err != nil {
		t.Fatal(err)
	}
	// A resend is answered without asking GitHub.
	e.grant = chain.PublishGrant{Status: chain.PublishGrantUnavailable}
	status0, again, _ := e.resume(src.ID, map[string]any{"request_id": "fallback-report", "on_stale_checkpoint": "reverify"})
	if status0 != http.StatusOK || again.Run.ID != got.Run.ID {
		t.Fatalf("resend: HTTP %d %+v", status0, again.Run)
	}
	e.grant = chain.PublishGrant{Status: chain.PublishGrantOK, RepoID: "repo-node"}

	// The head moved after the review (workdir and PR agree).
	report()
	e.git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "moved")
	e.pr.state.Head = e.git("rev-parse", "HEAD")
	status, _, bad := e.resume(src.ID, map[string]any{"request_id": "moved-1"})
	if status != 409 || bad.Code != "head_sha_changed" || bad.Details["recommended_entry_step"] != "review" {
		t.Fatalf("moved head: %d %+v", status, bad)
	}
	moved := e.mustResume(src.ID, "moved-2", map[string]any{"on_stale_checkpoint": "reverify"})
	if moved.Steps[0].Step != "review" || moved.ResumeProvenance.VerifiedHeadSHA != e.pr.state.Head {
		t.Fatalf("reverify: %+v", moved.ResumeProvenance)
	}
	if after := e.sourceRows(src.ID); after != before {
		t.Fatal("source changed")
	}
}

// A resumed run that started at review can itself be resumed and moved back to review.
func TestResumeOfResumedRunKeepsReviewedJob(t *testing.T) {
	e := newResumeEnv(t, "off")
	src := newPublishRun(e.chainEnv, "resume-twice")
	capturePublishTarget(e.chainEnv, src, 17)
	e.sweep()
	e.failCurrent(src.ID) // review
	e.sweep()
	implJob := *e.steps(src.ID)[0].JobID

	first := e.mustResume(src.ID, "twice-1", nil)
	capturePublishReviewAt(e.chainEnv, e.run(first.Run.ID), 17, "changes_needed", e.head)
	e.report(first.Run.ID, "1-review.md", "findings\n")
	e.sweep()
	e.failCurrent(first.Run.ID) // fix
	e.sweep()

	second := e.mustResume(first.Run.ID, "twice-2", map[string]any{"entry_step": "review"})
	third := second.Run.ID
	if second.Steps[0].Step != "review" || second.ResumeProvenance.EntryReason != chain.EntryReasonOperatorOverride {
		t.Fatalf("second: %+v", second.ResumeProvenance)
	}
	if n := e.countRows(`SELECT job_id FROM chain_publish_targets WHERE run_id=?`, third); int64(n) != implJob {
		t.Fatalf("inherited target job=%d, want %d", n, implJob)
	}
	loaded, err := e.st.LoadChainResumeSource(e.ctx, third)
	if err != nil || loaded.FirstReviewed == nil || loaded.FirstReviewed.ID != implJob {
		t.Fatalf("reviewed job: %+v %v", loaded.FirstReviewed, err)
	}

	// A verdict of another run is not accepted by the new review.
	job := e.claimCurrent(third)
	old, err := os.ReadFile(filepath.Join(e.workdir, chain.VerdictPath(first.Run.ID, 1)))
	if err != nil {
		t.Fatal(err)
	}
	writeVerdict(t, e.workdir, third, 1, string(old))
	e.finishWithShepherd(e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})}), job)
	e.sweep()
	mustStatus(t, e.run(third), store.ChainRunStopped, store.ChainStopVerdictUnavailable)
	if status, _, bad := e.resume(third, map[string]any{"request_id": "twice-3"}); status != 409 || bad.Code != "no_reusable_checkpoint" {
		t.Fatalf("seq 1 stop: %d %+v", status, bad)
	}
}

func TestResumeConcurrencyRollbackAndGate(t *testing.T) {
	e := newResumeEnv(t, "enforce")
	src := e.stoppedAtFix("resume-race")
	before := e.sourceRows(src.ID)
	counts := func() [5]int {
		var c [5]int
		for i, table := range []string{"chain_runs", "chain_steps", "jobs", "chain_publish_targets", "chain_resume_provenance"} {
			c[i] = e.countRows("SELECT COUNT(*) FROM " + table)
		}
		return c
	}
	start := counts()

	e.st.SetChainFaultHookForTest(func(point string) error {
		if point == store.ChainFaultResumeAfterStep {
			return errors.New("injected")
		}
		return nil
	})
	if status, _, _ := e.resume(src.ID, map[string]any{"request_id": "race-fault"}); status != 500 {
		t.Fatalf("fault: HTTP %d", status)
	}
	e.st.SetChainFaultHookForTest(nil)
	if got := counts(); got != start {
		t.Fatalf("rollback: %v, want %v", got, start)
	}
	if dirs, _ := os.ReadDir(filepath.Join(e.workdir, ".qf-chain")); len(dirs) != 1 {
		t.Fatalf("report directory of the failed resume remains: %v", dirs)
	}

	e.snap.set(true) // no quota: the first step is held
	var wg sync.WaitGroup
	status := make([]int, 6)
	for i := range status {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status[i], _, _ = e.resume(src.ID, map[string]any{"request_id": "race-" + strconv.FormatInt(int64(i), 10)})
		}()
	}
	wg.Wait()
	created := 0
	for _, s := range status {
		switch s {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
		default:
			t.Fatalf("statuses %v", status)
		}
	}
	got := counts()
	if created != 1 || got[0] != start[0]+1 || got[1] != start[1]+1 || got[4] != 1 {
		t.Fatalf("created=%d counts %v from %v", created, got, start)
	}
	ids, err := e.st.ListResumedByRunIDs(e.ctx, src.ID)
	if err != nil || len(ids) != 1 {
		t.Fatalf("%v %v", ids, err)
	}
	if st := e.steps(ids[0])[0]; st.HeldID == "" || st.JobID != nil {
		t.Fatalf("first step is not held: %+v", st)
	}
	if _, err := e.st.CancelChainRun(e.ctx, ids[0], "test"); err != nil {
		t.Fatal(err)
	}
	if after := e.sourceRows(src.ID); after != before {
		t.Fatal("source changed")
	}
}

func TestResumePRReaderUsesReadOnlyToken(t *testing.T) {
	r := NewResumePRReader(publishConfig(t))
	r.client.http.Transport = publishRoundTripper(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		body := publishObservation("repo-node", testCommit, true)
		if strings.HasSuffix(req.URL.Path, "/access_tokens") {
			if strings.Contains(string(b), `"write"`) || !strings.Contains(string(b), `"pull_requests":"read"`) {
				t.Errorf("token scope: %s", b)
			}
			body = `{"token":"fake-private-token"}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	got, err := r.ReadPR(context.Background(), publishRepo, 17)
	if err != nil || got != (chain.PRState{RepoID: "repo-node", Number: 17, State: "OPEN", Head: testCommit, Draft: true}) {
		t.Fatalf("%+v %v", got, err)
	}
}

// publish stopped before the mutation intent is resumed from a new review, and so is the
// resumed run (whose first step is that review).
func TestResumePublishPrecondition(t *testing.T) {
	e := newResumeEnv(t, "off")
	src := newPublishRun(e.chainEnv, "resume-publish")
	capturePublishTarget(e.chainEnv, src, 17)
	e.sweep()
	stopAtPublish := func(id string) {
		t.Helper()
		capturePublishReviewAt(e.chainEnv, e.run(id), 17, "ok_to_merge", e.head)
		e.sweep()
		installGitHubStub(e.chainEnv, &githubPublishStub{
			Read: func(int) string { return publishObservation("repo-node", testCommit, true) },
		}, publishConfig(t))
		if err := e.drv.publishOnce(e.ctx); err != nil {
			t.Fatal(err)
		}
		mustStatus(t, e.run(id), store.ChainRunStopped, "publish_precondition_failed")
	}
	stopAtPublish(src.ID)
	id := src.ID
	for _, reqID := range []string{"publish-1", "publish-2"} {
		got := e.mustResume(id, reqID, nil)
		if got.Steps[0].Step != "review" {
			t.Fatalf("%s: %+v", reqID, got.ResumeProvenance)
		}
		id = got.Run.ID
		stopAtPublish(id)
	}
}
