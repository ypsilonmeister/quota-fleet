package chain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func integrationOrigin(change func(map[string]any)) ([]byte, map[string]any) {
	step := func(instr string) map[string]any {
		return map[string]any{"title": "t {{round}}", "agent": "codex", "instructions": instr}
	}
	m := map[string]any{
		"definition_version": 2, "publish_repo": "o/r", "request_id": "r", "title": "title",
		"workspace":       map[string]any{"workdir": "/w"},
		"predicted_paths": []string{"a.go"},
		"steps": map[string]any{
			"implement": step("{{publish_target.path}} {{publish_target.nonce}}"),
			"review":    step("{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"),
			"fix":       step("fix {{publish.pr}} {{approval.comment}} {{verdict.reviewed_commit}}"),
			"publish":   map[string]any{"action": "gh_pr_ready", "require_body_head": true},
		},
	}
	if change != nil {
		change(m)
	}
	b, _ := json.Marshal(m)
	return b, m
}

func TestComposeIntegration(t *testing.T) {
	sha := strings.Repeat("a", 40)
	in := IntegrationInput{EntryID: 3, Attempt: 2, BaseRef: "main", BaseSHA: sha, HeadSHA: sha}
	for name, change := range map[string]func(map[string]any){
		"standard": nil,
		"convergence": func(m map[string]any) {
			m["stop_on_unchanged_fix"] = true
			m["convergence_guard"] = map[string]any{"mode": "stop"}
			m["steps"].(map[string]any)["review"].(map[string]any)["instructions"] = "{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}} {{prev_review.finding_ids}}"
		},
		"approval": func(m map[string]any) {
			m["steps"].(map[string]any)["publish_approval"] = map[string]any{"action": "approval"}
		},
		"managed": func(m map[string]any) {
			m["workspace"] = map[string]any{"host": "h", "worktree_spec": map[string]any{"managed": true, "repo_path": "/repo", "base_ref": "main", "branch": "b"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := integrationOrigin(change)
			origin, err := ParseDefinition(raw, 10)
			if err != nil {
				t.Fatal(err)
			}
			d, err := ComposeIntegration(origin, in, 10)
			if err != nil {
				t.Fatal(err)
			}
			if d.RequestID != "integration:3:2" || d.Start != "resolve" || d.MaxRounds != 1 || d.StepBudget() != 3 ||
				d.Steps.Implement != nil || d.PredictedPaths != nil || (d.Steps.PublishApproval != nil) != (name == "approval") {
				t.Fatalf("composed %+v", d)
			}
			js, _, err := d.CanonicalJSON()
			if err != nil {
				t.Fatal(err)
			}
			stored, err := DecodeStored(js)
			if err != nil {
				t.Fatal(err)
			}
			run := &store.ChainRun{ID: "run", Owner: "o"}
			for seq, step := range []string{"resolve", "review", "fix"} {
				si := StepInput{Run: run, Step: step, Seq: seq + 1, PublishPR: 17, ReviewedCommit: sha, VerdictNonce: "n",
					Workspace: &EffectiveWorkspace{Workdir: "/w", Branch: "b"}}
				p, err := BuildStepParams(stored, si)
				if err != nil {
					t.Fatalf("%s: %v", step, err)
				}
				if strings.Contains(p.Instructions, "{{") {
					t.Fatalf("%s: unexpanded %s", step, p.Instructions)
				}
			}
		})
	}
	raw, _ := integrationOrigin(nil)
	origin, err := ParseDefinition(raw, 10)
	if err != nil {
		t.Fatal(err)
	}
	origin.ChangeGuard = &changeguard.Guard{}
	if _, err := ComposeIntegration(origin, in, 10); !errors.Is(err, ErrChangeGuardIntegration) {
		t.Fatalf("change guard: %v", err)
	}
	origin.ChangeGuard = nil
	bad := in
	bad.BaseRef = "{{x}}"
	if _, err := ComposeIntegration(origin, bad, 10); err == nil {
		t.Fatal("a base name with a placeholder was accepted")
	}
}

func TestParseDefinitionReservesResolveAndChecksPaths(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"start":      func(m map[string]any) { m["start"] = "Resolve" },
		"step":       func(m map[string]any) { m["steps"].(map[string]any)["ReSolve"] = map[string]any{} },
		"bad path":   func(m map[string]any) { m["predicted_paths"] = []string{"../a"} },
		"paths v1":   func(m map[string]any) { delete(m, "definition_version"); delete(m, "publish_repo") },
		"paths null": func(m map[string]any) { m["predicted_paths"] = "a" },
	} {
		raw, _ := integrationOrigin(change)
		if _, err := ParseDefinition(raw, 10); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParsePredictedPaths(t *testing.T) {
	good := `{"schema":"qf.predicted-paths/1","run_id":"r","seq":2,"paths":["a.go"]}`
	if p := ParsePredictedPaths([]byte(good), "r", 2); p.Status != store.ChainArtifactCaptured {
		t.Fatalf("%+v", p)
	}
	for name, raw := range map[string]string{
		"stale":     strings.Replace(good, `"seq":2`, `"seq":1`, 1),
		"run":       strings.Replace(good, `"r"`, `"x"`, 1),
		"unknown":   strings.Replace(good, `}`, `,"x":1}`, 1),
		"duplicate": strings.Replace(good, `"seq":2`, `"seq":2,"seq":2`, 1),
		"path":      strings.Replace(good, `a.go`, `/a.go`, 1),
	} {
		if p := ParsePredictedPaths([]byte(raw), "r", 2); p.Status != store.ChainArtifactInvalid || len(p.Paths) != 0 {
			t.Errorf("%s: %+v", name, p)
		}
	}
}

func TestResumeAfterResolve(t *testing.T) {
	for _, tc := range []struct {
		steps  []string
		reason string
		entry  string
		code   string
	}{
		{[]string{"resolve", "review"}, store.ChainStopStepFailed, "review", ""},
		{[]string{"resolve", "review", "publish"}, "publish_target_changed", "", "publish_mutation_reached"},
		{[]string{"resolve"}, store.ChainStopStepFailed, "", "no_reusable_checkpoint"},
	} {
		src, def := resumeSource(tc.steps...)
		src.Run.StopReason = tc.reason
		src.Target = &store.ChainPublishTarget{Seq: 0, Status: store.ChainArtifactCaptured, PR: 17}
		p, err := PlanResumeCheckpoint(src, def, ResumeRequest{})
		if resumeCode(err) != tc.code || (err == nil && (p.EntryStep != tc.entry || p.Checkpoint.Step != "resolve")) {
			t.Errorf("%v: %v %+v", tc.steps, err, p)
		}
	}
	src, def := resumeSource("resolve", "review")
	src.Run.StopReason = store.ChainStopAdmissionRejected
	src.Run.CurrentSeq = 1
	src.Jobs[1].Status = store.StatusDone
	src.Target = &store.ChainPublishTarget{Seq: 0, Status: store.ChainArtifactCaptured, PR: 17}
	p, err := PlanResumeCheckpoint(src, def, ResumeRequest{})
	if err != nil || p.EntryStep != "review" {
		t.Fatalf("admission_rejected after resolve: %v", err)
	}
}
