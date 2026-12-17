package runtime

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func bodyMarker(value string) string { return "<!-- qf-pr-body-head: " + value + " -->" }

func publishObservationBody(head string, draft bool, body string) string {
	b, _ := json.Marshal(body)
	return strings.Replace(publishObservation("repo-node", head, draft), `"isDraft"`, `"body":`+string(b)+`,"isDraft"`, 1)
}

func TestBodyHeadMarker(t *testing.T) {
	old := strings.Repeat("a", 40)
	for _, tc := range []struct{ name, body, want string }{
		{"sha", "text\n" + bodyMarker(testCommit), testCommit},
		{"only line", bodyMarker(testCommit), testCommit},
		{"pending", "text\n" + bodyMarker("pending"), "pending"},
		{"trailing blanks and CRLF", "text\r\n" + bodyMarker(testCommit) + " \r\n\r\n", testCommit},
		{"not last", bodyMarker(testCommit) + "\nGenerated with a tool", "missing"},
		{"last of two", bodyMarker(old) + "\n" + bodyMarker(testCommit), testCommit},
		{"quoted", "> " + bodyMarker(testCommit), "missing"},
		{"upper case", bodyMarker(strings.ToUpper(testCommit)), "missing"},
		{"39 digits", bodyMarker(old[1:]), "missing"},
		{"41 digits", bodyMarker(old + "a"), "missing"},
		{"none", "text", "missing"},
		{"empty", "", "missing"},
	} {
		if got := bodyHeadMarker(tc.body); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func requireBodyHead(e *chainEnv, id string) *store.ChainRun {
	e.t.Helper()
	r := newPublishRun(e, id)
	e.exec(`UPDATE chain_runs SET definition_json=replace(definition_json,'"action":"gh_pr_ready"','"action":"gh_pr_ready","require_body_head":true') WHERE id=?`, r.ID)
	return r
}

func TestPublishBodyHead(t *testing.T) {
	cfg := publishConfig(t)
	old := strings.Repeat("a", 40)
	// Larger than the limit of every other GitHub response.
	large := strings.Repeat("本", 65000) + "\n" + bodyMarker(testCommit)
	for _, tc := range []struct {
		name, body, observed string
		draft                bool
		mutations            int
	}{
		{"current", "text\n" + bodyMarker(testCommit), "", true, 1},
		{"large body", large, "", true, 1},
		{"already ready and current", bodyMarker(testCommit), "", false, 0},
		{"old sha", bodyMarker(old), old, true, 0},
		{"pending", bodyMarker("pending"), "pending", true, 0},
		{"no marker", "text", "missing", true, 0},
		{"already ready and stale", bodyMarker("pending"), "pending", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChainEnv(t, "off")
			r := requireBodyHead(e, "body")
			capturePublishTarget(e, r, 17)
			e.sweep()
			capturePublishReview(e, r, 17, "ok_to_merge")
			e.sweep()
			f := &githubPublishStub{
				Read:   func(n int) string { return publishObservationBody(testCommit, tc.draft && n == 1, tc.body) },
				Mutate: func() (string, error) { return mutationSuccess, nil },
			}
			installGitHubStub(e, f, cfg)
			if err := e.drv.publishOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
			snap := e.snapshot(r.ID)
			p := snap.Publish
			if !p.RequireBodyHead || p.ObservedBodyHead != tc.observed || f.Mutations != tc.mutations {
				t.Fatalf("publish=%+v mutations=%d", p, f.Mutations)
			}
			if tc.observed == "" {
				mustStatus(t, snap.Run, store.ChainRunCompleted, "")
				return
			}
			mustStatus(t, snap.Run, store.ChainRunStopped, "publish_precondition_failed")
			notes, err := e.st.ListChainNotifications(e.ctx, r.ID)
			if err != nil || len(notes) != 1 || !strings.Contains(notes[0].PayloadJSON, "body_head="+tc.observed) {
				t.Fatalf("notifications: %+v %v", notes, err)
			}
			if p.Detail != "pr_body_stale" || p.PRNode != "" || p.ObservedSHA != testCommit {
				t.Fatalf("publish: %+v", p)
			}
		})
	}
}

// Rows written before the columns existed keep the previous behavior.
func TestPublishBodyHeadMigration(t *testing.T) {
	e := newChainEnv(t, "off")
	r := advancePublish(e, "old-row")
	e.exec(`ALTER TABLE chain_publish DROP COLUMN require_body_head;
  ALTER TABLE chain_publish DROP COLUMN observed_body_head;`)
	e.reopen()
	p := e.snapshot(r.ID).Publish
	if p.RequireBodyHead || p.ObservedBodyHead != "" {
		t.Fatalf("migrated row: %+v", p)
	}
}

// A run stopped because of the body completes from a new review, with the head unchanged
// or after a changes_needed round (Issue #173).
func TestResumeStaleBodyToReady(t *testing.T) {
	for _, withFix := range []bool{false, true} {
		t.Run(map[bool]string{false: "first review", true: "after fix"}[withFix], func(t *testing.T) {
			e := newResumeEnv(t, "off")
			d := e.definition("stale-body", 3, "codex")
			d.Version, d.PublishRepo, d.ReuseVerdictOnSameHead = 2, publishRepo, true
			d.Steps.Implement.Instructions = "{{publish_target.path}} {{publish_target.nonce}}"
			d.Steps.Review.Instructions += " {{publish.repo}} {{publish.pr}} prev={{prev_review.verdict}}@{{prev_review.reviewed_commit}}"
			d.Steps.Publish = &chain.StepTemplate{Action: "gh_pr_ready", RequireBodyHead: true}
			src := e.createDefinedRun(d)
			capturePublishTarget(e.chainEnv, src, 17)
			e.sweep()
			head, first := e.head, e.head
			if withFix {
				e.report(src.ID, "1-review.md", "findings\n")
				capturePublishReviewAt(e.chainEnv, src, 17, "changes_needed", first)
				e.sweep()
				e.finishCurrent(src.ID, "")
				head = e.commit()
				e.sweep()
			}
			capturePublishReviewAt(e.chainEnv, src, 17, "ok_to_merge", head)
			e.sweep()
			marker, draft := "pending", true
			f := &githubPublishStub{Mutate: func() (string, error) { draft = false; return mutationSuccess, nil }}
			f.Read = func(int) string { return publishObservationBody(head, draft, bodyMarker(marker)) }
			installGitHubStub(e.chainEnv, f, publishConfig(t))
			if err := e.drv.publishOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
			mustStatus(t, e.run(src.ID), store.ChainRunStopped, "publish_precondition_failed")

			// A Ready pull request cannot be resumed until it is a draft again.
			e.pr.state.Draft = false
			if status, _, bad := e.resume(src.ID, map[string]any{"request_id": "ready"}); status != 409 || bad.Code != "pr_already_ready" {
				t.Fatalf("ready resume: %d %+v", status, bad)
			}
			e.pr.state.Draft = true
			got := e.mustResume(src.ID, "draft", nil)
			id := got.Run.ID
			if got.Steps[0].Step != store.ChainStepReview || !strings.Contains(e.run(id).DefinitionJSON, `"require_body_head":true`) {
				t.Fatalf("resumed: %+v %s", got.Steps, e.run(id).DefinitionJSON)
			}
			want := "prev=@"
			if withFix {
				want = "prev=changes_needed@" + first
			}
			if job := e.snapshot(id).Job; !strings.HasSuffix(job.Instructions, want) && !strings.Contains(job.Instructions, want+"\n") {
				t.Fatalf("prior review, want %q: %q", want, job.Instructions)
			}
			capturePublishReviewAt(e.chainEnv, e.run(id), 17, "ok_to_merge", head)
			marker = head
			e.sweep()
			if err := e.drv.publishOnce(e.ctx); err != nil {
				t.Fatal(err)
			}
			mustStatus(t, e.run(id), store.ChainRunCompleted, "")
			if p := e.snapshot(id).Publish; p.Detail != "ready_confirmed" || f.Mutations != 1 {
				t.Fatalf("publish: %+v mutations=%d", p, f.Mutations)
			}
		})
	}
}
