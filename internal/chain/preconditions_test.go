package chain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPreconditionDefinitionValidation(t *testing.T) {
	parse := func(step string, condition map[string]any) error {
		m := stateDefinition()
		steps := m["steps"].(map[string]any)
		steps[step].(map[string]any)["preconditions"] = []any{condition}
		raw, _ := json.Marshal(m)
		_, err := ParseDefinition(raw, 10)
		return err
	}
	pr := func(repo string, number, head any) map[string]any {
		c := map[string]any{"kind": "github_pr", "repo": repo, "pr": number, "state": "OPEN"}
		if head != nil {
			c["head_sha"] = head
		}
		return c
	}
	ref := map[string]any{"from": "implement.pr"}
	reviewed := map[string]any{"from": "verdict.reviewed_commit"}
	for name, tc := range map[string]struct {
		step string
		c    map[string]any
		ok   bool
	}{
		"workdir":          {"implement", map[string]any{"kind": "workdir_repo", "repo": "o/r"}, true},
		"implement ref":    {"implement", pr("o/r", ref, nil), false},
		"review pr ref":    {"review", pr("o/r", ref, nil), true},
		"other repo ref":   {"review", pr("o/x", ref, nil), false},
		"v1 review head":   {"review", pr("o/r", 1, map[string]any{"from": "head.latest"}), false},
		"v1 fix reviewed":  {"fix", pr("o/r", 1, reviewed), true},
		"v1 publish":       {"publish", pr("o/r", 1, reviewed), true},
		"review reviewed":  {"review", pr("o/r", 1, reviewed), false},
		"implement review": {"implement", pr("o/r", 1, reviewed), false},
	} {
		if err := parse(tc.step, tc.c); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A duplicate key is rejected on a definition without any state check.
	m := stateDefinition()
	delete(m, "state_target")
	steps := m["steps"].(map[string]any)
	delete(steps["implement"].(map[string]any), "state_checks")
	steps["implement"].(map[string]any)["instructions"] = "x"
	steps["review"].(map[string]any)["instructions"] = "{{verdict.path}} {{verdict.nonce}}"
	steps["fix"].(map[string]any)["preconditions"] = []any{map[string]any{"kind": "workdir_repo", "repo": "o/r"}}
	raw, _ := json.Marshal(m)
	d, err := ParseDefinition(raw, 10)
	if err != nil || !d.HasPreconditions() || d.HasStateChecks() {
		t.Fatal(err)
	}
	dup := strings.Replace(string(raw), `"kind":"workdir_repo"`, `"kind":"workdir_repo","kind":"workdir_repo"`, 1)
	if _, err := ParseDefinition([]byte(dup), 10); err == nil {
		t.Fatal("duplicate key accepted")
	}
}
