package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func approvalRun(e *chainEnv, id string, maxRounds int) *store.ChainRun {
	d := e.definition(id, maxRounds, "codex")
	d.Version, d.PublishRepo, d.ReuseVerdictOnSameHead = 2, publishRepo, true
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}} prev={{prev_review.verdict}} human={{approval.comment}}"
	d.Steps.Fix.Instructions += " human={{approval.comment}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	d.Steps.PublishApproval = &chain.StepTemplate{Action: chain.ApprovalAction}
	return e.createDefinedRun(d)
}

// toApproval drives a new run to the pending publish approval.
func toApproval(e *chainEnv, r *store.ChainRun) {
	e.t.Helper()
	capturePublishTarget(e, r, 17)
	e.sweep()
	capturePublishReview(e, r, 17, "ok_to_merge")
	e.sweep()
}

func (e *chainEnv) decide(runID, decision, comment string) {
	e.t.Helper()
	seq := e.run(runID).CurrentSeq
	if _, err := e.st.DecideChainApproval(e.ctx, runID, seq, decision, comment, "human"); err != nil {
		e.t.Fatalf("DecideChainApproval: %v", err)
	}
}

func (e *chainEnv) kinds(runID, kind string) int {
	return e.countRows(`SELECT COUNT(*) FROM chain_notifications WHERE run_id=? AND kind=?`, runID, kind)
}

func TestChainApprovalApprove(t *testing.T) {
	e := newChainEnv(t, "off")
	var pushed []string
	e.drv.approvalPush = func(title, gate string) { pushed = append(pushed, gate) }
	r := approvalRun(e, "approve", 3)
	toApproval(e, r)
	gates := e.countRows(`SELECT COUNT(*) FROM gate_decisions`)
	e.sweep()
	s := e.snapshot(r.ID)
	if s.Step.Step != store.ChainStepReview || s.Approval == nil || s.Approval.State != store.ChainApprovalPending {
		t.Fatalf("not waiting: %+v %+v", s.Step, s.Approval)
	}
	if e.kinds(r.ID, store.ChainNotifyApprovalRequested) != 1 || len(pushed) != 1 || e.countRows(`SELECT COUNT(*) FROM gate_decisions`) != gates {
		t.Fatalf("pushed=%v", pushed)
	}
	var msg string
	for _, rep := range e.notifier.Reports() {
		if rep.Kind == store.ChainNotifyApprovalRequested {
			msg = rep.Message
		}
	}
	if !strings.Contains(msg, "chain approve "+r.ID+" --seq 2") || !strings.Contains(msg, testCommit) {
		t.Fatalf("message = %q", msg)
	}
	// Stalls are reported once and do not stop the run.
	e.now = time.Now().Add(48 * time.Hour)
	e.sweep()
	e.sweep()
	if e.kinds(r.ID, store.ChainNotifyStalled) != 1 || e.run(r.ID).Status != store.ChainRunRunning {
		t.Fatal("expected one stall report on a running run")
	}
	if _, err := e.st.DecideChainApproval(e.ctx, r.ID, 2, "approve", "", "owner"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("self approval: %v", err)
	}
	e.decide(r.ID, "approve", "")
	if already, err := e.st.DecideChainApproval(e.ctx, r.ID, 2, "approve", "", "human"); err != nil || !already {
		t.Fatalf("resend: %v %v", already, err)
	}
	if _, err := e.st.DecideChainApproval(e.ctx, r.ID, 2, "reject", "no", "human"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("conflicting decision: %v", err)
	}
	e.sweep()
	s = e.snapshot(r.ID)
	if s.Publish == nil || s.OwnershipProblem() != "" {
		t.Fatalf("no publish step: %+v %s", s.Step, s.OwnershipProblem())
	}
	// Without the approval the publish step may not be claimed.
	for _, q := range []string{`UPDATE chain_approvals SET state='pending' WHERE run_id=?`, `DELETE FROM chain_approvals WHERE run_id=?`} {
		e.exec(q, r.ID)
		if s := e.snapshot(r.ID); s.OwnershipProblem() == "" {
			t.Fatalf("publish allowed after %q", q)
		}
		if claim, err := e.st.ClaimChainPublish(e.ctx, "a"); claim != nil || !errors.Is(err, store.ErrConflict) {
			t.Fatalf("claim = %+v, %v", claim, err)
		}
	}
}

func TestChainApprovalReject(t *testing.T) {
	for _, tc := range []struct {
		name, head, stop string
	}{
		{name: "new head is approved again", head: strings.Repeat("b", 40)},
		{name: "same head cannot be accepted", head: testCommit, stop: store.ChainStopVerdictUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChainEnv(t, "off")
			r := approvalRun(e, "reject", 3)
			toApproval(e, r)
			comment := "rename it\n{{run.id}}"
			e.decide(r.ID, "reject", comment)
			e.sweep()
			s := e.snapshot(r.ID)
			if s.Step.Step != store.ChainStepFix || s.Step.DecidedBranch != store.ChainBranchApprovalRejected || !strings.Contains(s.Job.Instructions, "human="+comment) {
				t.Fatalf("fix: %+v %q", s.Step, s.Job.Instructions)
			}
			e.finishCurrent(r.ID, "")
			e.sweep()
			s = e.snapshot(r.ID)
			if s.Step.Step != store.ChainStepReview || !strings.Contains(s.Job.Instructions, "prev=changes_needed human="+comment) {
				t.Fatalf("re-review: %+v %q", s.Step, s.Job.Instructions)
			}
			capturePublishReviewAt(e, r, 17, "ok_to_merge", tc.head)
			e.sweep()
			s = e.snapshot(r.ID)
			if tc.stop != "" {
				mustStatus(t, s.Run, store.ChainRunStopped, tc.stop)
				return
			}
			if s.Approval == nil || s.Approval.State != store.ChainApprovalPending || s.Approval.Seq != 4 {
				t.Fatalf("second approval: %+v", s.Approval)
			}
			e.decide(r.ID, "approve", "ok")
			e.sweep()
			if s = e.snapshot(r.ID); s.Publish == nil || s.Publish.ExpectedSHA != tc.head {
				t.Fatalf("publish: %+v", s.Publish)
			}
		})
	}
}

func TestChainApprovalFaultAndCancel(t *testing.T) {
	e := newChainEnv(t, "off")
	r := approvalRun(e, "fault", 3)
	capturePublishTarget(e, r, 17)
	e.sweep()
	capturePublishReview(e, r, 17, "ok_to_merge")
	before := e.run(r.ID).Revision
	e.st.SetChainFaultHookForTest(func(stage string) error {
		if stage == store.ChainFaultApprovalAfterWrite {
			return errors.New("injected")
		}
		return nil
	})
	e.sweep()
	if e.run(r.ID).Revision != before || e.countRows(`SELECT COUNT(*) FROM chain_approvals`) != 0 || e.kinds(r.ID, store.ChainNotifyApprovalRequested) != 0 {
		t.Fatal("fault left writes behind")
	}
	e.st.SetChainFaultHookForTest(nil)
	e.now = e.now.Add(time.Hour)
	e.sweep()
	if _, err := e.st.CancelChainRun(e.ctx, r.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	if e.countRows(`SELECT COUNT(*) FROM chain_approvals WHERE state='cancelled'`) != 1 {
		t.Fatal("pending approval was not cancelled")
	}
	if _, err := e.st.DecideChainApproval(e.ctx, r.ID, 2, "approve", "", "human"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("decision after cancel: %v", err)
	}
}

func TestChainDesignApproval(t *testing.T) {
	e := newChainEnv(t, "off")
	d := e.definition("design-approval", 2, "codex")
	d.Version, d.PublishRepo, d.Start = 2, publishRepo, "design"
	d.Steps.Design = &chain.StepTemplate{Title: "design", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "design it"}
	d.Steps.DesignReview = &chain.StepTemplate{Title: "design review", Agent: "codex", Model: "gpt-6.2-astra", Instructions: "{{verdict.path}} {{verdict.nonce}} {{approval.comment}}"}
	d.Steps.DesignFix = &chain.StepTemplate{Title: "design fix", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "human={{approval.comment}}"}
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	d.Steps.DesignApproval = &chain.StepTemplate{Action: chain.ApprovalAction}
	r := e.createDefinedRun(d)
	sh := e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})})
	finish := func() {
		t.Helper()
		job := e.claimCurrent(r.ID)
		if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
			t.Fatal(err)
		}
		if s := e.snapshot(r.ID); s.Step.Step == store.ChainStepDesignReview {
			writeVerdict(t, e.workdir, r.ID, s.Step.Seq, `{"schema":"qf.design-verdict/1","run_id":"`+r.ID+`","seq":`+strconv.Itoa(s.Step.Seq)+`,"nonce":"`+s.Step.VerdictNonce+`","verdict":"approved"}`)
		}
		e.finishWithShepherd(sh, job)
		e.sweep()
	}
	finish() // design
	finish() // review: approved, waits for a person
	e.decide(r.ID, "reject", "split the change")
	e.sweep()
	s := e.snapshot(r.ID)
	if s.Step.Step != store.ChainStepDesignFix || s.Job.Instructions != "human=split the change" {
		t.Fatalf("design fix: %+v %q", s.Step, s.Job.Instructions)
	}
	finish()
	if s = e.snapshot(r.ID); !strings.Contains(s.Job.Instructions, "split the change") {
		t.Fatalf("design re-review: %q", s.Job.Instructions)
	}
	finish()
	// The last round: the second rejection would stop the run.
	if s = e.snapshot(r.ID); s.Approval == nil || s.Approval.ReworkAvailable(s.Run.MaxRounds) {
		t.Fatalf("approval: %+v", s.Approval)
	}
	e.decide(r.ID, "approve", "")
	e.sweep()
	if s = e.snapshot(r.ID); s.Step.Step != store.ChainStepImplement {
		t.Fatalf("implement: %+v", s.Run)
	}
}

func TestChainApprovalRollbackTriggers(t *testing.T) {
	e := newChainEnv(t, "off")
	r := approvalRun(e, "trigger", 3)
	toApproval(e, r)
	db := e.raw()
	insertStep := func() error {
		_, err := db.Exec(`INSERT INTO chain_steps (run_id,seq,step,round,request_id,decided_from_seq,decided_branch,created_at,kind)
			VALUES (?,3,'publish',1,'x',2,'ok_to_merge','2026-01-01T00:00:00Z','gh_pr_ready')`, r.ID)
		return err
	}
	for _, state := range []string{"pending", "rejected", "cancelled"} {
		e.exec(`UPDATE chain_approvals SET state=?`, state)
		if err := insertStep(); err == nil || !strings.Contains(err.Error(), "chain approval is required") {
			t.Fatalf("%s: %v", state, err)
		}
	}
	// An old binary resumes with the unknown step dropped, even with nothing running.
	e.exec(`UPDATE chain_runs SET status='stopped'`)
	_, err := db.Exec(`INSERT INTO chain_runs (id,request_id,owner,title,definition_json,definition_hash,definition_version,status,current_seq,revision,round,max_rounds,max_steps,created_at,updated_at,resumed_from_run_id)
		SELECT 'new','new',owner,title,json_remove(definition_json,'$.steps.publish_approval'),'h',2,'running',1,1,1,3,6,created_at,updated_at,id FROM chain_runs WHERE id=?`, r.ID)
	if err == nil || !strings.Contains(err.Error(), "dropped from the resumed definition") {
		t.Fatalf("resume trigger: %v", err)
	}
	e.exec(`UPDATE chain_approvals SET state='approved'`)
	if err := insertStep(); err != nil {
		t.Fatalf("approved: %v", err)
	}
}

func TestChainApprovalMigration(t *testing.T) {
	e := newChainEnv(t, "off")
	e.exec(`DROP TRIGGER trg_chain_approval_step`)
	e.exec(`DROP TABLE chain_notifications`)
	e.exec(`CREATE TABLE chain_notifications (run_id TEXT NOT NULL, revision INTEGER NOT NULL,
		kind TEXT NOT NULL CHECK(kind IN ('chain_stopped','chain_stalled','chain_completed','chain_publish_cancel_outcome','chain_cancelled')),
		payload_json TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '', next_attempt_at TEXT NULL,
		sent_at TEXT NULL, created_at TEXT NOT NULL, PRIMARY KEY (run_id, revision, kind))`)
	e.exec(`INSERT INTO chain_notifications (run_id,revision,kind,payload_json,attempts,created_at) VALUES ('old',1,'chain_stopped','{}',2,'2026-01-01T00:00:00Z')`)
	e.reopen()
	e.reopen()
	if e.countRows(`SELECT attempts FROM chain_notifications WHERE run_id='old'`) != 2 ||
		e.countRows(`SELECT COUNT(*) FROM sqlite_schema WHERE type='trigger' AND name LIKE 'trg_chain_approval_%'`) != 2 {
		t.Fatal("migration lost rows or triggers")
	}
	toApproval(e, approvalRun(e, "after-migration", 3))
	if e.countRows(`SELECT COUNT(*) FROM chain_notifications WHERE kind='chain_approval_requested'`) != 1 {
		t.Fatal("new notification kind rejected")
	}
}

func TestChainApprovalAPIAndResume(t *testing.T) {
	e := newResumeEnv(t, "off")
	r := approvalRun(e.chainEnv, "api", 1)
	capturePublishTarget(e.chainEnv, r, 17)
	e.sweep()
	e.report(r.ID, "1-review.md", "findings\n")
	capturePublishReviewAt(e.chainEnv, r, 17, "ok_to_merge", e.head)
	e.sweep()
	body := map[string]any{"seq": 2, "decision": "reject", "comment": "not yet"}
	// The owner (no approve scope) may not decide.
	if status, raw := e.call(http.MethodPost, "/chains/"+r.ID+"/approval", body); status != http.StatusForbidden {
		t.Fatalf("owner: %d %s", status, raw)
	}
	approver := []config.APITokenConfig{{Name: "human", Token: "approver-token", Scopes: []string{config.ScopeRead, config.ScopeApprove}}}
	e.extraTokens = approver
	e.serve()
	postRaw := func(b []byte) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, e.url+"/chains/"+r.ID+"/approval", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer approver-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.String()
	}
	post := func(body any) (int, string) {
		t.Helper()
		b, _ := json.Marshal(body)
		return postRaw(b)
	}
	// Bytes the decoder would turn into U+FFFD are refused and the approval stays open.
	for _, comment := range []string{"\xff", `\ud800`, `\udc00x`, `\\\udfff`} {
		status, out := postRaw([]byte(`{"seq":2,"decision":"reject","comment":"` + comment + `"}`))
		if status != http.StatusBadRequest {
			t.Fatalf("comment %q: %d %s", comment, status, out)
		}
	}
	if s := e.snapshot(r.ID); s.Approval.State != store.ChainApprovalPending {
		t.Fatalf("approval = %+v", s.Approval)
	}
	for _, bad := range []map[string]any{
		{"decision": "approve"}, {"seq": 2, "decision": "reject"}, {"seq": 2, "decision": "approve", "extra": 1},
		{"seq": 2, "decision": "reject", "comment": strings.Repeat("a", store.MaxChainApprovalCommentBytes+1)},
	} {
		if status, out := post(bad); status != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", bad, status, out)
		}
	}
	status, raw := e.call(http.MethodGet, "/chains?awaiting_approval=true", nil)
	if status != 200 || !bytes.Contains(raw, []byte(`"rework_available":false`)) || !bytes.Contains(raw, []byte(`"approver_available":true`)) {
		t.Fatalf("list: %d %s", status, raw)
	}
	if status, out := post(map[string]any{"seq": 1, "decision": "approve"}); status != http.StatusConflict {
		t.Fatalf("wrong seq: %d %s", status, out)
	}
	if status, out := post(body); status != http.StatusOK {
		t.Fatalf("reject: %d %s", status, out)
	}
	if status, out := post(body); status != http.StatusOK || !strings.Contains(out, `"already_decided":true`) {
		t.Fatalf("resend: %d %s", status, out)
	}
	e.sweep()
	mustStatus(t, e.run(r.ID), store.ChainRunStopped, store.ChainStopMaxRoundsExceeded)
	status, raw = e.call(http.MethodGet, "/chains/"+r.ID, nil)
	if status != 200 || !bytes.Contains(raw, []byte(`"approval_comment":"not yet"`)) {
		t.Fatalf("detail: %d %s", status, raw)
	}

	// Without an approver for the new owner, nothing is created.
	e.extraTokens = nil
	e.serve()
	runs := e.countRows(`SELECT COUNT(*) FROM chain_runs`)
	code, _, bad := e.resume(r.ID, map[string]any{"request_id": "again"})
	if code != http.StatusConflict || bad.Code != "approver_unavailable" || e.countRows(`SELECT COUNT(*) FROM chain_runs`) != runs {
		t.Fatalf("resume without approver: %d %+v", code, bad)
	}
	e.extraTokens = approver
	e.serve()
	next := e.mustResume(r.ID, "again", nil)
	s := e.snapshot(next.Run.ID)
	if s.Step.Step != store.ChainStepFix || !strings.Contains(s.Job.Instructions, "human=not yet") {
		t.Fatalf("resumed fix: %+v %q", s.Step, s.Job.Instructions)
	}
}

// A human rejection is rework, not a reviewer's finding: it never stops as non_convergence,
// and the accepted review it rejects still ends the unresolved streak.
func TestChainApprovalRejectWithConvergenceGuard(t *testing.T) {
	e := newChainEnv(t, "off")
	d := guardDefinition(e, "guardreject", chain.ConvergenceStop, 6)
	d.Steps.Fix.Instructions += " human={{approval.comment}}"
	d.Steps.PublishApproval = &chain.StepTemplate{Action: chain.ApprovalAction}
	r := e.createDefinedRun(d)
	capturePublishTarget(e, r, 17)
	e.sweep()
	for _, commit := range []string{commitA, commitB} {
		guardReview(e, r.ID, commit, []string{"r1-1"})
		completeFix(e, r.ID, "")
		e.sweep()
	}
	capturePublishReviewAt(e, e.run(r.ID), 17, store.ChainBranchOKToMerge, commitC)
	e.sweep()
	checks := len(e.checks(r.ID))
	e.decide(r.ID, "reject", "rename it")
	e.sweep()
	s := e.snapshot(r.ID)
	if s.Run.Status != store.ChainRunRunning || s.Step.Step != store.ChainStepFix || !strings.Contains(s.Job.Instructions, "human=rename it") {
		t.Fatalf("no rework: %+v %+v", s.Run, s.Step)
	}
	if got := len(e.checks(r.ID)); got != checks {
		t.Fatalf("the rejection was evaluated: %d checks, want %d", got, checks)
	}
	completeFix(e, r.ID, "")
	e.sweep()
	guardReview(e, r.ID, strings.Repeat("d", 40), []string{"r1-1"})
	if s = e.snapshot(r.ID); s.Run.Status != store.ChainRunRunning || s.Step.Step != store.ChainStepFix {
		t.Fatalf("streak survived an accepted review: %+v %+v", s.Run, s.Step)
	}
}
