package runtime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestDesignRoundLimitDecisionAndDelivery(t *testing.T) {
	e := newResumeEnv(t, "off")
	dir := t.TempDir()
	var webhookMu sync.Mutex
	var webhookBodies []string
	bodies := func() []string {
		webhookMu.Lock()
		defer webhookMu.Unlock()
		return append([]string(nil), webhookBodies...)
	}
	failReports := true
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Error(err)
		}
		webhookMu.Lock()
		defer webhookMu.Unlock()
		webhookBodies = append(webhookBodies, string(raw))
		if failReports && strings.Contains(string(raw), `"kind":"chain_stopped"`) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(hook.Close)
	file := NewFileNotifier(dir, nil)
	webhook := NewWebhookNotifier(WebhookNotifierOptions{URL: hook.URL, RetriesSet: true, Logger: discardLogger()})
	e.drv.notifier = NewMultiNotifier(file, webhook)

	d := e.definition("design-cap-decision", 3, "codex")
	d.Version, d.PublishRepo, d.Start = 2, publishRepo, "design"
	d.Steps.Design = &chain.StepTemplate{Title: "design", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "design"}
	d.Steps.DesignFix = &chain.StepTemplate{Title: "design fix", Agent: "codex", Model: "gpt-6.2-sol", Instructions: "revise"}
	d.Steps.DesignReview = &chain.StepTemplate{Title: "design review", Agent: "codex", Model: "gpt-6.2-astra", Instructions: "{{verdict.path}} {{verdict.nonce}}",
		AcceptanceCriteria: "file_nonempty: {{verdict.path}}"}
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	run := e.createDefinedRun(d)
	sh := e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})})
	detail := func() api.ChainDetailResponse {
		t.Helper()
		status, raw := e.call(http.MethodGet, "/chains/"+run.ID, nil)
		var response api.ChainDetailResponse
		if err := json.Unmarshal(raw, &response); status != http.StatusOK || err != nil || response.Run == nil {
			t.Fatalf("detail: %d %s (%v)", status, raw, err)
		}
		return response
	}
	list := func() *api.ChainRunDTO {
		t.Helper()
		status, raw := e.call(http.MethodGet, "/chains?status=stopped", nil)
		var response api.ListChainsResponse
		if err := json.Unmarshal(raw, &response); status != http.StatusOK || err != nil || len(response.Runs) != 1 {
			t.Fatalf("list: %d %s (%v)", status, raw, err)
		}
		return response.Runs[0]
	}
	var finalJob *store.Job
	for seq := 1; seq <= 6; seq++ {
		s := e.snapshot(run.ID)
		job := e.claimCurrent(run.ID)
		if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
			t.Fatal(err)
		}
		if seq%2 == 1 {
			e.report(run.ID, "design.md", "design checkpoint\n")
		} else {
			e.report(run.ID, "design-review.md", "review checkpoint\n")
			findings := fmt.Sprintf(`["Earlier finding at seq %d"]`, seq)
			if seq == 6 {
				findings = `["Confirm the launcher exited","Verify ownership before releasing the hold"]`
			}
			writeVerdict(t, e.workdir, run.ID, seq, fmt.Sprintf(
				`{"schema":"qf.design-verdict/1","run_id":%q,"seq":%d,"nonce":%q,"verdict":"changes_needed","unresolved_findings":%s}`,
				run.ID, seq, s.Step.VerdictNonce, findings))
		}
		e.finishWithShepherd(sh, job)
		finalJob = e.snapshot(run.ID).Job
		if seq < 6 {
			e.sweep()
		}
	}
	if finalJob.Status != store.StatusDone {
		t.Fatalf("review job: %+v", finalJob)
	}
	if err := file.Deliver(e.ctx, finalJob); err != nil {
		t.Fatal(err)
	}
	if err := webhook.Deliver(e.ctx, finalJob); err != nil {
		t.Fatal(err)
	}
	jobFile, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("job-%d.json", finalJob.ID)))
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{string(jobFile), bodies()[0]} {
		var p DeliveryPayload
		if err := json.Unmarshal([]byte(body), &p); err != nil || p.ChainRunID != run.ID || p.ChainSeq != 6 ||
			p.Status != "done" || !strings.Contains(p.ChainStatusNote, "quota-fleet chain show "+run.ID) || strings.Contains(body, `"verdict":`) {
			t.Fatalf("job delivery: %s (%v)", body, err)
		}
	}
	if got := detail(); got.Run.Outcome != "running" || got.RoundLimit != nil {
		t.Fatalf("before driver sweep: %+v", got)
	}
	e.sweep()
	stopped := detail()
	limit := stopped.RoundLimit
	if stopped.Run.Outcome != "decision_required" || stopped.Run.Decision != "pending" || stopped.Run.Round != 2 ||
		stopped.Run.StopReason != store.ChainStopMaxRoundsExceeded || len(stopped.Steps) != 6 ||
		limit == nil || limit.Seq != 6 || limit.JobID != finalJob.ID || limit.RoundsCompleted != 3 || limit.MaxRounds != 3 ||
		limit.FinalVerdict != "changes_needed" || len(limit.ArtifactSHA256) != 64 || len(limit.ReportSHA256) != 64 ||
		string(limit.UnresolvedFindings) != `["Confirm the launcher exited","Verify ownership before releasing the hold"]` ||
		!strings.Contains(limit.ResumeCommand, "quota-fleet chain resume "+run.ID) {
		t.Fatalf("stopped: run=%+v limit=%+v", stopped.Run, limit)
	}
	if got := list(); got.Outcome != "decision_required" || got.Decision != "pending" {
		t.Fatalf("pending list: %+v", got)
	}
	notes, err := e.st.ListChainNotifications(e.ctx, run.ID)
	if err != nil || len(notes) != 1 || notes[0].Attempts != 1 || notes[0].SentAt != nil || notes[0].LastError == "" {
		t.Fatalf("failed delivery: %+v (%v)", notes, err)
	}
	event := notes[0]
	e.drv.sendNotifications(e.ctx)
	if len(bodies()) != 2 {
		t.Fatalf("sent before retry was due: %d", len(bodies()))
	}
	resumed := e.mustResume(run.ID, "resume-cap", nil)
	if resumed.ResumeProvenance == nil || resumed.ResumeProvenance.SourceStoppedSeq != 6 || resumed.Steps[0].Step != store.ChainStepDesignFix {
		t.Fatalf("resume: %+v", resumed)
	}
	e.report(resumed.Run.ID, "design-review.md", "later review\n")
	e.report(run.ID, "design-review.md", "changed after resume\n")
	if got := detail(); got.Run.Decision != "resumed" || got.Run.ResumedRunID != resumed.Run.ID ||
		got.Run.Outcome != "decision_required" || got.RoundLimit.ReportSHA256 != limit.ReportSHA256 ||
		string(got.RoundLimit.UnresolvedFindings) != string(limit.UnresolvedFindings) {
		t.Fatalf("resumed source: %+v %+v", got.Run, got.RoundLimit)
	}
	if got := list(); got.Decision != "resumed" || got.ResumedRunID != resumed.Run.ID {
		t.Fatalf("resumed list: %+v", got)
	}

	webhookMu.Lock()
	failReports = false
	webhookMu.Unlock()
	e.now = e.now.Add(time.Hour)
	e.drv.afterSend = func(*store.ChainNotification) bool { return false }
	e.drv.sendNotifications(e.ctx)
	e.drv.afterSend = nil
	e.drv.sendNotifications(e.ctx)
	e.drv.sendNotifications(e.ctx)
	notes, err = e.st.ListChainNotifications(e.ctx, run.ID)
	if err != nil || len(notes) != 1 || notes[0].SentAt == nil || notes[0].EventID() != event.EventID() || notes[0].PayloadJSON != event.PayloadJSON {
		t.Fatalf("retry history: %+v (%v)", notes, err)
	}
	reports, err := os.ReadFile(filepath.Join(dir, "reports.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var report Report
	if err := json.Unmarshal(reports, &report); err != nil || report.EventID != event.EventID() ||
		string(report.Payload) != event.PayloadJSON || !strings.Contains(report.Message, "停止時点で判断待ち") ||
		!strings.Contains(report.Message, "Verify ownership before releasing the hold") ||
		!strings.Contains(report.Message, "changes_needed") || !strings.Contains(report.Message, limit.ResumeCommand) {
		t.Fatalf("file report: %s (%v)", reports, err)
	}
	if got := bodies(); len(got) != 4 || got[1] != got[2] || got[2] != got[3] {
		t.Fatalf("retry changed webhook body or sent after success: %q", got)
	}
}

func TestChainCancelledOutboxAtomic(t *testing.T) {
	e := newChainEnv(t, "off")
	run := e.createDefinedRun(e.definition("cancel-outbox", 1, "codex"))
	job := e.claimCurrent(run.ID)
	e.exec(`CREATE TRIGGER reject_cancel_note BEFORE INSERT ON chain_notifications
		WHEN NEW.kind = 'chain_cancelled' BEGIN SELECT RAISE(ABORT,'test outbox failure'); END`)
	if _, err := e.st.CancelChainRun(e.ctx, run.ID, "operator"); err == nil {
		t.Fatal("cancel succeeded without outbox")
	}
	mustStatus(t, e.run(run.ID), store.ChainRunRunning, "")
	e.exec("DROP TRIGGER reject_cancel_note")
	for i := 0; i < 2; i++ {
		got, err := e.st.CancelChainRun(e.ctx, run.ID, "operator")
		if err != nil || got.AlreadyCancelled != (i == 1) {
			t.Fatalf("cancel: %+v (%v)", got, err)
		}
	}
	notes, err := e.st.ListChainNotifications(e.ctx, run.ID)
	if err != nil || len(notes) != 1 || notes[0].Kind != store.ChainNotifyCancelled ||
		!strings.Contains(notes[0].PayloadJSON, fmt.Sprintf(`"running_job_id":%d`, job.ID)) ||
		!strings.Contains(chainNotificationMessage(notes[0]), "操作による取消") {
		t.Fatalf("cancel notification: %+v (%v)", notes, err)
	}
}

func TestImplementationRoundLimitSameHead(t *testing.T) {
	e := newResumeEnv(t, "off")
	run := newReuseRun(e.chainEnv, "same-head-cap")
	capturePublishTarget(e.chainEnv, run, 17)
	e.sweep()
	const finding = "Reject the stale revision before publishing"
	for round := 1; round <= 3; round++ {
		snap := e.snapshot(run.ID)
		if snap.Step.Round != round || snap.Step.Step != store.ChainStepReview {
			t.Fatalf("round %d: %+v", round, snap.Step)
		}
		if round > 1 && !strings.Contains(snap.Job.Instructions, `findings=["`+finding+`"]`) {
			t.Fatalf("previous findings missing from same-head instructions: %s", snap.Job.Instructions)
		}
		e.report(run.ID, fmt.Sprintf("%d-review.md", round), finding)
		capturePublishReviewAt(e.chainEnv, run, 17, "changes_needed", e.head, finding)
		e.sweep()
		if round < 3 {
			e.finishCurrent(run.ID, "")
			e.sweep()
		}
	}
	stopped := e.snapshot(run.ID)
	if stopped.Run.StopReason != store.ChainStopMaxRoundsExceeded || len(e.steps(run.ID)) != 6 || stopped.Publish != nil {
		t.Fatalf("implementation round limit: %+v", stopped)
	}
	detail, err := e.st.GetChainOutcome(e.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	limit := detail.RoundLimit
	if detail.Decision != "pending" || limit == nil || limit.RoundsCompleted != 3 || limit.PR != 17 || limit.Repo != publishRepo ||
		limit.ReviewedCommit != e.head || limit.FinalVerdict != "changes_needed" ||
		string(limit.UnresolvedFindings) != `["`+finding+`"]` {
		t.Fatalf("implementation evidence: %+v", limit)
	}
	got := e.mustResume(run.ID, "same-head-resume", nil)
	if got.Steps[0].Step != store.ChainStepFix || got.ResumeProvenance.SourceStoppedSeq != 6 || !e.pr.state.Draft {
		t.Fatalf("implementation resume: %+v", got)
	}
}

func TestLegacyRoundLimitUnknownEvidence(t *testing.T) {
	e := newChainEnv(t, "off")
	run := e.createDefinedRun(e.definition("legacy-cap", 1, "codex"))
	e.finishCurrent(run.ID, "")
	e.sweep()
	e.finishCurrent(run.ID, "changes_needed")
	e.sweep()
	out, err := e.st.GetChainOutcome(e.ctx, run.ID)
	if err != nil || out.RoundLimit == nil || out.RoundLimit.ResumeCommand != "" ||
		out.RoundLimit.FinalVerdict != "changes_needed" || out.RoundLimit.FindingsStatus != "unknown" {
		t.Fatalf("v1 limit: %+v (%v)", out, err)
	}
	note := &store.ChainNotification{RunID: run.ID, Kind: store.ChainNotifyStopped,
		PayloadJSON: "{\"status\":\"stopped\",\"stop_reason\":\"max_rounds_exceeded\"}"}
	if message := chainNotificationMessage(note); !strings.Contains(message, "停止時点で判断待ち（詳細は不明）") ||
		!strings.Contains(message, "quota-fleet chain show "+run.ID) {
		t.Fatalf("old notification: %s", message)
	}
	e.exec("UPDATE chain_artifacts SET seq=1 WHERE run_id=?", run.ID)
	out, err = e.st.GetChainOutcome(e.ctx, run.ID)
	if err != nil || out.RoundLimit == nil || out.RoundLimit.FinalVerdict != "unknown" || out.RoundLimit.ArtifactSHA256 != "" {
		t.Fatalf("wrong sequence supplied evidence: %+v (%v)", out, err)
	}
	e.exec("DROP TABLE chain_resume_provenance")
	if _, err := e.st.GetChainOutcome(e.ctx, run.ID); err == nil {
		t.Fatal("detail hid provenance error")
	}
	if _, err := e.st.ListChainRunsPage(e.ctx, store.ListChainRunsFilter{Status: store.ChainRunStopped}); err == nil {
		t.Fatal("list hid provenance error")
	}
}
