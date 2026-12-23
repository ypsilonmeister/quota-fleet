package runtime

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const publishRepo = "owner/repo"

func newPublishRun(e *chainEnv, id string) *store.ChainRun {
	d := e.definition(id, 3, "codex")
	d.Version, d.PublishRepo = 2, publishRepo
	d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
	d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}}"
	d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready"}
	return e.createDefinedRun(d)
}

func capturePublishTarget(e *chainEnv, r *store.ChainRun, pr int) string {
	e.t.Helper()
	job := e.claimCurrent(r.ID)
	if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
		e.t.Fatal(err)
	}
	st := e.snapshot(r.ID).Step
	raw := fmt.Sprintf(`{"schema":"qf.publish-target/1","run_id":%q,"seq":%d,"nonce":%q,"pr":%d}`, r.ID, st.Seq, st.VerdictNonce, pr)
	path := filepath.Join(e.workdir, chain.PublishTargetPath(r.ID, st.Seq))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		e.t.Fatal(err)
	}
	e.finishWithShepherd(e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})}), job)
	return path
}

func capturePublishReview(e *chainEnv, r *store.ChainRun, pr int, verdict string) {
	e.t.Helper()
	capturePublishReviewAt(e, r, pr, verdict, testCommit)
}

func capturePublishReviewAt(e *chainEnv, r *store.ChainRun, pr int, verdict, commit string, findings ...string) {
	e.t.Helper()
	job := e.claimCurrent(r.ID)
	st := e.snapshot(r.ID).Step
	if err := e.st.RecordLaunchedModel(e.ctx, job, job.Model); err != nil {
		e.t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"schema":"qf.review-verdict/2","run_id":%q,"seq":%d,"nonce":%q,"repo":%q,"pr":%d,"verdict":%q,"reviewed_commit":%q}`,
		r.ID, st.Seq, st.VerdictNonce, publishRepo, pr, verdict, commit)
	if len(findings) > 0 {
		list, err := json.Marshal(findings)
		if err != nil {
			e.t.Fatal(err)
		}
		raw = strings.TrimSuffix(raw, "}") + `,"unresolved_findings":` + string(list) + "}"
	}
	writeVerdict(e.t, e.workdir, r.ID, st.Seq, raw)
	e.finishWithShepherd(e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})}), job)
}

func advancePublish(e *chainEnv, id string) *store.ChainRun {
	e.t.Helper()
	r := newPublishRun(e, id)
	capturePublishTarget(e, r, 17)
	e.sweep()
	if current := e.snapshot(r.ID); current.Step.Step != store.ChainStepReview {
		e.t.Fatalf("implement did not advance: %+v, target=%+v", current.Run, current.Target)
	}
	capturePublishReview(e, r, 17, "ok_to_merge")
	e.sweep()
	snap := e.snapshot(r.ID)
	if snap.Publish == nil || snap.Publish.State != "pending" || snap.Step.JobID != nil || snap.Step.HeldID != "" || snap.OwnershipProblem() != "" {
		e.t.Fatalf("unexpected publish step: %+v %+v", snap.Step, snap.Publish)
	}
	return r
}

type publishRoundTripper func(*http.Request) (*http.Response, error)

func (f publishRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type githubPublishStub struct {
	Read               func(int) string
	Mutate             func() (string, error)
	Queries, Mutations int
}

func installGitHubStub(e *chainEnv, f *githubPublishStub, cfg *config.Config) {
	e.t.Helper()
	e.drv.config = cfg
	e.drv.github = newGitHubPublishClient(cfg)
	e.drv.github.http.Transport = publishRoundTripper(func(r *http.Request) (*http.Response, error) {
		e.t.Helper()
		if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" || r.Method != "POST" || r.GetBody != nil {
			e.t.Fatalf("unexpected GitHub request: %s", r.URL)
		}
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		if err != nil {
			e.t.Fatal(err)
		}
		body := ""
		switch r.URL.Path {
		case "/app/installations/1/access_tokens":
			if !strings.Contains(string(b), `"repositories":["repo"]`) ||
				!strings.Contains(string(b), `"pull_requests":"write"`) ||
				!strings.Contains(string(b), `"contents":"write"`) {
				e.t.Fatalf("token scope: %s", b)
			}
			body = `{"token":"fake-private-token"}`
		case "/graphql":
			if r.Header.Get("Authorization") != "Bearer fake-private-token" {
				e.t.Fatal("incorrect auth")
			}
			var req struct {
				Query     string
				Variables map[string]any
			}
			if err := json.Unmarshal(b, &req); err != nil {
				e.t.Fatal(err)
			}
			if strings.HasPrefix(req.Query, "mutation") {
				f.Mutations++
				if req.Variables["id"] != "pr-node" || r.Header.Get("Idempotency-Key") != "" {
					e.t.Fatalf("incorrect mutation input: %+v", req.Variables)
				}
				body, err = f.Mutate()
				if err != nil {
					return nil, err
				}
			} else {
				f.Queries++
				if req.Variables["owner"] != "owner" || req.Variables["name"] != "repo" || req.Variables["number"] != float64(17) {
					e.t.Fatalf("incorrect query: %+v", req.Variables)
				}
				body = f.Read(f.Queries)
			}
		default:
			e.t.Fatalf("unexpected path %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
}

func publishConfig(t *testing.T) *config.Config {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)}), 0600); err != nil {
		t.Fatal(err)
	}
	return &config.Config{
		// The scan has its own tests (secret_scan_test.go).
		SecretScan: config.SecretScanConfig{Mode: config.SecretScanOff},
		API:        config.APIConfig{Tokens: []config.APITokenConfig{{Name: "owner", Token: "registration-token", Scopes: []string{config.ScopeRegister, config.ScopePublish}}}},
		Chains: config.ChainsConfig{Publish: config.ChainPublishConfig{
			Enabled: true, AppID: 1, InstallationID: 1, PrivateKeyFile: key,
		}},
	}
}

const mutationSuccess = `{"data":{"markPullRequestReadyForReview":{"pullRequest":{"id":"pr-node"}}}}`

func publishObservation(repoID, head string, draft bool) string {
	return fmt.Sprintf(`{"data":{"repository":{"id":%q,"pullRequest":{"id":"pr-node","number":17,"state":"OPEN","headRefOid":%q,"isDraft":%t}}}}`, repoID, head, draft)
}

const missingPullRequest = `{"data":{"repository":{"id":"repo-node"}}}`

func TestPublishOutcomes(t *testing.T) {
	cfg := publishConfig(t)
	draft := publishObservation("repo-node", testCommit, true)
	ready := publishObservation("repo-node", testCommit, false)
	wrongRepo := publishObservation("other-repo", testCommit, true)
	wrongHead := publishObservation("repo-node", strings.Repeat("a", 40), false)
	closed := strings.Replace(draft, `"OPEN"`, `"CLOSED"`, 1)
	wrongPR := strings.Replace(draft, `"number":17`, `"number":19`, 1)
	differentNode := strings.Replace(ready, `"pr-node"`, `"other-pr-node"`, 1)
	for _, tc := range []struct {
		name, before, after, response, reason, detail string
		mutations                                     int
	}{
		{"confirmed", draft, ready, mutationSuccess, "", "ready_confirmed", 1},
		{"already ready", ready, "", "", "", "already_ready", 0},
		{"success then draft", draft, draft, mutationSuccess, "publish_target_changed", "draft_after_success", 1},
		{"response lost then ready", draft, ready, "", "", "ready_observed", 1},
		{"response lost then draft", draft, draft, "", "publish_outcome_unknown", "draft_after_uncertain_mutation", 1},
		{"rejected", draft, draft, `{"errors":[{"type":"UNPROCESSABLE","message":"fake-private-token"}]}`, "publish_rejected", "draft_after_rejection", 1},
		{"wrong repo before", wrongRepo, "", "", "publish_precondition_failed", "target_mismatch", 0},
		{"wrong PR before", wrongPR, "", "", "publish_precondition_failed", "target_mismatch", 0},
		{"closed before", closed, "", "", "publish_precondition_failed", "target_mismatch", 0},
		{"PR identity changed after", draft, differentNode, mutationSuccess, "publish_target_changed", "postcheck_target_mismatch", 1},
		{"missing PR before", missingPullRequest, "", "", "publish_precondition_failed", "target_unavailable", 0},
		{"missing PR after success", draft, missingPullRequest, mutationSuccess, "publish_outcome_unknown", "postcheck_unavailable", 1},
		{"missing after", draft, `{"data":{"repository":null}}`, "", "publish_outcome_unknown", "postcheck_unavailable", 1},
		{"head changed after", draft, wrongHead, mutationSuccess, "publish_target_changed", "postcheck_target_mismatch", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChainEnv(t, "enforce")
			r := advancePublish(e, "test")
			e.snap.set(true)
			f := &githubPublishStub{
				Read: func(query int) string {
					if query == 1 {
						return tc.before
					}
					return tc.after
				},
				Mutate: func() (string, error) {
					if tc.response == "" {
						return "", errors.New("fake-private-token")
					}
					return tc.response, nil
				},
			}
			installGitHubStub(e, f, cfg)
			if err := e.drv.publishOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
			snap := e.snapshot(r.ID)
			expected := store.ChainRunCompleted
			if tc.reason != "" {
				expected = store.ChainRunStopped
			}
			if snap.Run.Status != expected || snap.Run.StopReason != tc.reason || snap.Publish.Detail != tc.detail || f.Mutations != tc.mutations || f.Queries != 1+tc.mutations {
				t.Fatalf("run=%+v publish=%+v queries=%d mutations=%d", snap.Run, snap.Publish, f.Queries, f.Mutations)
			}
			notes, err := e.st.ListChainNotifications(e.ctx, r.ID)
			if err != nil || len(notes) != 1 || !strings.Contains(notes[0].PayloadJSON, tc.detail) || strings.Contains(notes[0].PayloadJSON, "fake-private-token") {
				t.Fatalf("notifications: %+v %v", notes, err)
			}
		})
	}
}

func TestPublishFrozenTarget(t *testing.T) {
	e := newChainEnv(t, "off")
	r := newPublishRun(e, "frozen")
	path := capturePublishTarget(e, r, 17)
	if err := os.WriteFile(path, []byte("modified after capture"), 0600); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	capturePublishReview(e, r, 17, "changes_needed")
	e.sweep()
	e.finishCurrent(r.ID, "")
	e.sweep()
	snap := e.snapshot(r.ID)
	if snap.Target == nil || snap.Target.PR != 17 || snap.Step.Seq != 4 || !strings.Contains(snap.Job.Instructions, "owner/repo 17") {
		t.Fatalf("fix changed frozen target: %+v %+v %+v", snap.Target, snap.Step, snap.Job)
	}
	capturePublishReview(e, r, 18, "ok_to_merge")
	e.sweep()
	if snap = e.snapshot(r.ID); snap.Run.StopReason != "verdict_unavailable" || snap.Publish != nil {
		t.Fatalf("mismatched verdict accepted: %+v %+v", snap.Run, snap.Publish)
	}
}

func TestPublishTargetUnavailable(t *testing.T) {
	for _, mode := range []string{"missing", "invalid", "manual"} {
		t.Run(mode, func(t *testing.T) {
			e := newChainEnv(t, "off")
			r := newPublishRun(e, "no-target")
			switch mode {
			case "manual":
				e.finishCurrent(r.ID, "")
			case "invalid":
				capturePublishTarget(e, r, 2147483648)
			case "missing":
				job := e.claimCurrent(r.ID)
				e.finishWithShepherd(e.shepherd(&localFAAdapter{MockAdapter: adapter.NewMock(adapter.MockOptions{})}), job)
			}
			e.sweep()
			if s := e.snapshot(r.ID); s.Run.StopReason != "publish_target_unavailable" || s.Run.CurrentSeq != 1 {
				t.Fatalf("run advanced: %+v", s.Run)
			}
		})
	}
}

func TestPublishRequiresCurrentGrant(t *testing.T) {
	cfg := publishConfig(t)
	e := newChainEnv(t, "off")
	r := advancePublish(e, "revoked")
	cfg.API.Tokens[0].Scopes = []string{config.ScopeRegister}
	f := &githubPublishStub{}
	installGitHubStub(e, f, cfg)
	if err := e.drv.publishOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	if s := e.snapshot(r.ID); s.Run.StopReason != "publish_precondition_failed" || s.Publish.Detail != "grant_unavailable" || f.Queries != 0 || f.Mutations != 0 {
		t.Fatalf("revoked grant: %+v %+v", s.Run, s.Publish)
	}
}

func TestPublishRevokedInstallationAndChangedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		status       int
	}{
		{"app removed", "github_auth_unavailable", http.StatusUnprocessableEntity},
		{"repository recreated", "target_mismatch", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := publishConfig(t)
			e := newChainEnv(t, "off")
			r := advancePublish(e, "gone")
			f := &githubPublishStub{Read: func(int) string { return publishObservation("new-node", testCommit, true) }}
			installGitHubStub(e, f, cfg)
			if tc.status != http.StatusOK {
				e.drv.github.http.Transport = publishRoundTripper(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
				})
			}
			if err := e.drv.publishOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
			if s := e.snapshot(r.ID); s.Publish.Detail != tc.detail || f.Mutations != 0 {
				t.Fatalf("publish: %+v %+v", s.Run, s.Publish)
			}
		})
	}
}

func TestPublishCancelBeforeIntentAndExpiredClaim(t *testing.T) {
	e := newChainEnv(t, "off")
	r := advancePublish(e, "cancel")
	other := advancePublish(e, "other")
	claim := func(id string) *store.ChainPublishClaim {
		t.Helper()
		p, err := e.st.ClaimChainPublish(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := claim("first")
	if first == nil || first.RunID != r.ID || claim("concurrent") != nil {
		t.Fatal("global slot was not exclusive")
	}
	e.exec("UPDATE chain_publish SET deadline=1 WHERE run_id=?", r.ID)
	fresh := claim("new")
	if fresh == nil || fresh.RunID != r.ID || fresh.AttemptID == first.AttemptID {
		t.Fatal("expired check was not reclaimed")
	}
	allowed := func(_, _, _ string) bool { return true }
	if ok, err := e.st.MarkChainPublishIntent(e.ctx, first, "pr-node", allowed); ok || err != nil {
		t.Fatalf("old owner could send: %v %v", ok, err)
	}
	if res, err := e.st.CancelChainRun(e.ctx, r.ID, "test"); err != nil || res.PublishMayRun {
		t.Fatalf("cancellation: %+v %v", res, err)
	}
	if ok, err := e.st.MarkChainPublishIntent(e.ctx, fresh, "pr-node", allowed); ok || err != nil {
		t.Fatalf("cancelled owner could send: %v %v", ok, err)
	}
	if next := claim("other"); next == nil || next.RunID != other.ID {
		t.Fatalf("slot was not released: %+v", next)
	}
}

func TestPublishQuarantinesExpiredOwnershipMismatch(t *testing.T) {
	e := newChainEnv(t, "off")
	r := advancePublish(e, "invalid")
	other := advancePublish(e, "other")
	first, err := e.st.ClaimChainPublish(e.ctx, "first")
	if err != nil || first == nil || first.RunID != r.ID {
		t.Fatalf("first claim: %+v %v", first, err)
	}
	e.exec("UPDATE chain_publish SET verdict_hash='invalid' WHERE run_id=?", r.ID)
	e.sweep()
	if snap := e.snapshot(r.ID); snap.Run.Status != store.ChainRunStopped {
		t.Fatalf("invalid run was not stopped: %+v", snap.Run)
	}
	if p, err := e.st.ClaimChainPublish(e.ctx, "unexpired"); err != nil || p != nil {
		t.Fatalf("unexpired lease: %+v %v", p, err)
	}
	e.exec("UPDATE chain_publish SET deadline=1 WHERE run_id=?", r.ID)
	if p, err := e.st.ClaimChainPublish(e.ctx, "recover"); err != nil || p != nil {
		t.Fatalf("recover invalid claim: %+v %v", p, err)
	}
	p, err := e.st.GetChainPublish(e.ctx, r.ID, first.Seq)
	if err != nil || p.State != "stopped" || p.FinishedAt == "" || p.Reason != store.ChainStopInternalInconsistency {
		t.Fatalf("invalid claim was not quarantined: %+v %v", p, err)
	}
	next, err := e.st.ClaimChainPublish(e.ctx, "next")
	if err != nil || next == nil || next.RunID != other.ID {
		t.Fatalf("waiting run could not claim the slot: %+v %v", next, err)
	}
}

func TestPublishMigratesOutboxAndRecoversCancelledIntent(t *testing.T) {
	e := newChainEnv(t, "off")
	old := e.createRun("old", 0, "codex")
	e.finishCurrent(old.ID, "")
	e.sweep()
	// Restore the legacy outbox constraint with a pending event and retry data.
	e.exec(`DROP TABLE chain_publish;
  DROP TABLE chain_publish_targets;
  ALTER TABLE chain_steps DROP COLUMN kind;
  ALTER TABLE chain_runs DROP COLUMN publish_repo_id;
  ALTER TABLE chain_artifacts DROP COLUMN repo;
  ALTER TABLE chain_artifacts DROP COLUMN pr;
  DROP INDEX idx_chain_notifications_pending;
  DROP TABLE chain_notifications;
  CREATE TABLE chain_notifications (
    run_id TEXT NOT NULL, revision INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('chain_stopped','chain_stalled','chain_completed')),
    payload_json TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '',
    next_attempt_at TEXT, sent_at TEXT, created_at TEXT NOT NULL, PRIMARY KEY(run_id,revision,kind)
  );
  CREATE INDEX idx_chain_notifications_pending ON chain_notifications(sent_at,next_attempt_at) WHERE sent_at IS NULL;`)
	due := "2026-11-26T00:00:00Z"
	e.exec(`INSERT INTO chain_notifications VALUES (?,2,'chain_stalled','{}',3,'previous failure',?,NULL,?)`, old.ID, due, due)
	read := func(id string, kind string) *store.ChainNotification {
		t.Helper()
		notes, err := e.st.ListChainNotifications(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range notes {
			if n.Kind == kind {
				return n
			}
		}
		t.Fatalf("missing %s notification for %s", kind, id)
		return nil
	}
	oldNote := read(old.ID, store.ChainNotifyStalled)
	e.reopen()
	migrated := read(old.ID, store.ChainNotifyStalled)
	if migrated.EventID() != oldNote.EventID() || migrated.Attempts != 3 || migrated.LastError != "previous failure" || migrated.SentAt != nil ||
		migrated.NextAttemptAt == nil || !migrated.NextAttemptAt.Equal(*oldNote.NextAttemptAt) {
		t.Fatalf("migration changed retry state: %+v", migrated)
	}
	e.finishCurrent(old.ID, "ok_to_merge")
	e.notifier.setFail(errors.New("simulated delivery failure"))
	e.sweep()
	if snap := e.snapshot(old.ID); snap.Step.Step != store.ChainStepPublish || snap.Job == nil || snap.Publish != nil {
		t.Fatalf("v1 did not retain its publish job: %+v", snap)
	}
	r := advancePublish(e, "new")
	p, err := e.st.ClaimChainPublish(e.ctx, "before-restart")
	if err != nil || p == nil {
		t.Fatalf("claim: %+v %v", p, err)
	}
	ok, err := e.st.MarkChainPublishIntent(e.ctx, p, "pr-node", func(_, _, _ string) bool { return true })
	if !ok || err != nil {
		t.Fatalf("intent: %t %v", ok, err)
	}
	res, err := e.st.CancelChainRun(e.ctx, r.ID, "operator")
	if err != nil || !res.PublishMayRun {
		t.Fatalf("intent cancellation: %+v %v", res, err)
	}
	e.exec("UPDATE chain_publish SET deadline=1 WHERE run_id=?", r.ID)
	e.reopen()
	f := &githubPublishStub{Read: func(int) string { return publishObservation("repo-node", testCommit, false) }}
	installGitHubStub(e, f, publishConfig(t))
	if err := e.drv.publishOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	n := read(r.ID, store.ChainNotifyPublishCancelOutcome)
	if run := e.run(r.ID); run.Status != store.ChainRunCancelled || f.Queries != 1 || f.Mutations != 0 || !strings.Contains(n.PayloadJSON, "ready_observed") {
		t.Fatalf("recovery: %+v queries=%d mutations=%d payload=%s", run, f.Queries, f.Mutations, n.PayloadJSON)
	}
	e.reopen()
	e.notifier.setFail(nil)
	e.now = e.now.Add(2 * time.Hour)
	e.drv.sendNotifications(e.ctx)
	for _, expected := range []*store.ChainNotification{oldNote, n} {
		delivered := read(expected.RunID, expected.Kind)
		if delivered.SentAt == nil || delivered.EventID() != expected.EventID() {
			t.Fatalf("delivery changed after restart: %+v", delivered)
		}
		found := false
		for _, report := range e.notifier.Reports() {
			if report.EventID == expected.EventID() && report.DedupKey == expected.EventID() {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing delivery %s", expected.EventID())
		}
	}
}

func TestPublishIntentWriteFailureDoesNotSend(t *testing.T) {
	e := newChainEnv(t, "off")
	r := advancePublish(e, "intent-failure")
	cfg := publishConfig(t)
	f := &githubPublishStub{Read: func(int) string { return publishObservation("repo-node", testCommit, true) }}
	installGitHubStub(e, f, cfg)
	e.exec(`CREATE TRIGGER fail_intent BEFORE UPDATE ON chain_publish WHEN new.state='mutation_intent'
  BEGIN SELECT RAISE(ABORT,'injected write failure'); END;`)
	if err := e.drv.publishOnce(e.ctx); err == nil {
		t.Fatal("expected injected failure")
	}
	if s := e.snapshot(r.ID); s.Publish.State != "checking" || f.Mutations != 0 {
		t.Fatalf("mutation after failed commit: %+v", s.Publish)
	}
	e.exec("DROP TRIGGER fail_intent")
	e.exec("UPDATE chain_publish SET deadline=1 WHERE run_id=?", r.ID)
	e.reopen()
	f = &githubPublishStub{Read: func(int) string { return publishObservation("repo-node", testCommit, false) }}
	installGitHubStub(e, f, cfg)
	if err := e.drv.publishOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	if s := e.snapshot(r.ID); s.Run.Status != store.ChainRunCompleted || f.Mutations != 0 || f.Queries != 1 {
		t.Fatalf("read-only recovery from checking: %+v", s.Publish)
	}
}

func TestPublishDoesNotResendAfterTerminalWriteFailure(t *testing.T) {
	e := newChainEnv(t, "off")
	r := advancePublish(e, "finish-failure")
	cfg := publishConfig(t)
	f := &githubPublishStub{
		Read:   func(i int) string { return publishObservation("repo-node", testCommit, i == 1) },
		Mutate: func() (string, error) { return mutationSuccess, nil },
	}
	installGitHubStub(e, f, cfg)
	e.exec(`CREATE TRIGGER fail_finish BEFORE UPDATE ON chain_publish WHEN new.state='completed'
  BEGIN SELECT RAISE(ABORT,'injected write failure'); END;`)
	if err := e.drv.publishOnce(e.ctx); err == nil {
		t.Fatal("expected injected failure")
	}
	if s := e.snapshot(r.ID); s.Run.Status != store.ChainRunRunning || s.Publish.State != "mutation_intent" || f.Mutations != 1 {
		t.Fatalf("state after failed commit: %+v %+v", s.Run, s.Publish)
	}
	e.exec("DROP TRIGGER fail_finish")
	e.exec("UPDATE chain_publish SET deadline=1 WHERE run_id=?", r.ID)
	e.reopen()
	installGitHubStub(e, f, cfg)
	if err := e.drv.publishOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	if s := e.snapshot(r.ID); s.Run.Status != store.ChainRunCompleted || s.Publish.Detail != "ready_observed" || f.Mutations != 1 {
		t.Fatalf("recovery resent a mutation or failed to complete: %+v %+v", s.Run, s.Publish)
	}
}

func TestPublishDoesNotBlockChainSweep(t *testing.T) {
	e := newChainEnv(t, "enforce")
	r := advancePublish(e, "busy")
	other := advancePublish(e, "waiting")
	v1 := e.createRun("v1", 0, "codex")
	e.finishCurrent(v1.ID, "")
	// The publish request remains in flight while another driver reads the same DB.
	entered, release := make(chan struct{}), make(chan struct{})
	f := &githubPublishStub{
		Read: func(int) string {
			close(entered)
			<-release
			return publishObservation("repo-node", testCommit, false)
		},
	}
	installGitHubStub(e, f, publishConfig(t))
	done := make(chan error, 1)
	go func() { done <- e.drv.publishOnce(e.ctx) }()
	released := false
	defer func() {
		if !released {
			close(release)
			<-done
		}
	}()
	select {
	case <-entered:
	case err := <-done:
		released = true
		t.Fatalf("publish returned before precheck: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("publish did not enter precheck")
	}
	second := NewChainDriver(ChainDriverOptions{Store: e.st, Admission: e.adm, Now: e.nowFn, Logger: discardLogger()})
	if err := second.publishOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := second.SweepOnce(e.ctx); err != nil {
		t.Fatal(err)
	}
	s := e.snapshot(v1.ID)
	if s.Step.Step != store.ChainStepReview || s.Job == nil || e.snapshot(other.ID).Publish.State != "pending" {
		t.Fatalf("normal sweep was blocked or a second publish was claimed: %+v", s)
	}
	close(release)
	released = true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if run := e.run(r.ID); run.Status != store.ChainRunCompleted {
		t.Fatalf("publish did not finish: %+v", run)
	}
}
