package chain

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestApprovalDefinition(t *testing.T) {
	base := func() map[string]any {
		step := func(instr string) map[string]any {
			return map[string]any{"title": "t", "agent": "codex", "instructions": instr}
		}
		return map[string]any{
			"definition_version": 2, "publish_repo": "o/r", "request_id": "r", "title": "t",
			"workspace": map[string]any{"workdir": "/w"},
			"steps": map[string]any{
				"implement":        step("{{publish_target.path}} {{publish_target.nonce}}"),
				"review":           step("{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"),
				"fix":              step("{{approval.comment}}"),
				"publish":          map[string]any{"action": "gh_pr_ready"},
				"publish_approval": map[string]any{"action": "approval"},
			},
		}
	}
	parse := func(m map[string]any) (*Definition, error) {
		b, _ := json.Marshal(m)
		return ParseDefinition(b, 10)
	}
	d, err := parse(base())
	if err != nil {
		t.Fatal(err)
	}
	if got := ReachableApprovals(d, store.ChainStepReview); !slices.Equal(got, []string{store.ChainGatePublish}) {
		t.Fatalf("reachable = %v", got)
	}
	steps := func(m map[string]any) map[string]any { return m["steps"].(map[string]any) }
	for name, mutate := range map[string]func(map[string]any){
		"null":         func(m map[string]any) { steps(m)["publish_approval"] = nil },
		"wrong action": func(m map[string]any) { steps(m)["publish_approval"] = map[string]any{"action": "x"} },
		"unknown key": func(m map[string]any) {
			steps(m)["publish_approval"] = map[string]any{"action": "approval", "agent": "codex"}
		},
		"case": func(m map[string]any) {
			steps(m)["Publish_Approval"] = steps(m)["publish_approval"]
			delete(steps(m), "publish_approval")
		},
		"v1": func(m map[string]any) {
			delete(m, "definition_version")
			delete(m, "publish_repo")
		},
		"fix without comment": func(m map[string]any) { steps(m)["fix"].(map[string]any)["instructions"] = "fix" },
		"comment in title":    func(m map[string]any) { steps(m)["fix"].(map[string]any)["title"] = "{{approval.comment}}" },
		"comment in criteria": func(m map[string]any) {
			steps(m)["fix"].(map[string]any)["acceptance_criteria"] = "{{approval.comment}}"
		},
		"design gate without design": func(m map[string]any) {
			steps(m)["design_approval"] = map[string]any{"action": "approval"}
		},
	} {
		m := base()
		mutate(m)
		if _, err := parse(m); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestReachableApprovals(t *testing.T) {
	gate := &StepTemplate{Action: ApprovalAction}
	d := &Definition{Steps: Steps{DesignApproval: gate}}
	for entry, want := range map[string]int{"design": 1, "design_review": 1, "design_fix": 1, "implement": 0, "review": 0, "fix": 0} {
		if got := len(ReachableApprovals(d, entry)); got != want {
			t.Errorf("%s: %d gates, want %d", entry, got, want)
		}
	}
}
