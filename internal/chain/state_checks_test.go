package chain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func stateDefinition() map[string]any {
	step := func(instr string) map[string]any {
		return map[string]any{"title": "t", "agent": "codex", "instructions": instr}
	}
	head := map[string]any{"from": "implement.head_sha"}
	pr := map[string]any{"from": "implement.pr"}
	implement := step("{{state_target.path}} {{state_target.nonce}}")
	implement["state_checks"] = []any{
		map[string]any{"kind": "github_branch", "repo": "o/r", "branch": "fix/x", "head_sha": head},
		map[string]any{"kind": "github_pr", "repo": "o/r", "pr": pr, "state": "OPEN", "head_branch": "fix/x", "head_sha": head},
	}
	return map[string]any{
		"request_id": "r", "title": "t", "workspace": map[string]any{"workdir": "/w"},
		"state_target": map[string]any{"repo": "o/r", "branch": "fix/x"},
		"steps": map[string]any{
			"implement": implement,
			"review":    step("{{verdict.path}} {{verdict.nonce}} {{state_target.pr}}"),
			"fix":       step("fix"),
			"publish":   step("publish"),
		},
	}
}

func TestStateDefinitionValidation(t *testing.T) {
	parse := func(m map[string]any) error {
		raw, _ := json.Marshal(m)
		_, err := ParseDefinition(raw, 10)
		return err
	}
	step := func(m map[string]any, name string) map[string]any {
		return m["steps"].(map[string]any)[name].(map[string]any)
	}
	prRef := func(repo string) []any {
		return []any{map[string]any{"kind": "github_pr", "repo": repo, "pr": map[string]any{"from": "implement.pr"}, "state": "OPEN"}}
	}
	for _, name := range []string{"review", "fix", "publish"} {
		m := stateDefinition()
		step(m, name)["state_checks"] = prRef("o/r")
		if err := parse(m); err != nil {
			t.Fatalf("%s same repo: %v", name, err)
		}
		step(m, name)["state_checks"] = prRef("o/other")
		if err := parse(m); !errors.Is(err, ErrInvalidDefinition) {
			t.Fatalf("%s other repo: %v", name, err)
		}
	}
	for label, modify := range map[string]func(map[string]any){
		"no path placeholder":  func(m map[string]any) { step(m, "implement")["instructions"] = "{{state_target.nonce}}" },
		"no nonce placeholder": func(m map[string]any) { step(m, "implement")["instructions"] = "{{state_target.path}}" },
		"no checks":            func(m map[string]any) { delete(step(m, "implement"), "state_checks") },
		"branch only": func(m map[string]any) {
			step(m, "implement")["state_checks"] = step(m, "implement")["state_checks"].([]any)[:1]
		},
		"v2":          func(m map[string]any) { m["definition_version"] = 2 },
		"null target": func(m map[string]any) { m["state_target"] = nil },
		"null checks": func(m map[string]any) { step(m, "fix")["state_checks"] = nil },
		"reviewed outside publish": func(m map[string]any) {
			step(m, "fix")["state_checks"] = []any{map[string]any{"kind": "github_branch", "repo": "o/r", "branch": "b", "head_sha": map[string]any{"from": "verdict.reviewed_commit"}}}
		},
		"implement head outside implement": func(m map[string]any) {
			step(m, "publish")["state_checks"] = []any{map[string]any{"kind": "github_branch", "repo": "o/r", "branch": "b", "head_sha": map[string]any{"from": "implement.head_sha"}}}
		},
		"refs without target": func(m map[string]any) {
			delete(m, "state_target")
			step(m, "implement")["instructions"] = "x"
			step(m, "review")["instructions"] = "{{verdict.path}} {{verdict.nonce}}"
		},
	} {
		m := stateDefinition()
		modify(m)
		if err := parse(m); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("%s: %v", label, err)
		}
	}
	raw, _ := json.Marshal(stateDefinition())
	dup := strings.Replace(string(raw), `"state_target":`, `"state_target":{"repo":"o/r","branch":"y"},"state_target":`, 1)
	if _, err := ParseDefinition([]byte(dup), 10); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("duplicate state_target: %v", err)
	}

	// Omitted fields leave the canonical form, and so the definition hash, unchanged.
	m := stateDefinition()
	delete(m, "state_target")
	delete(step(m, "implement"), "state_checks")
	step(m, "implement")["instructions"] = "x"
	step(m, "review")["instructions"] = "{{verdict.path}} {{verdict.nonce}}"
	raw, _ = json.Marshal(m)
	d, err := ParseDefinition(raw, 10)
	if err != nil {
		t.Fatal(err)
	}
	js, _, _ := d.CanonicalJSON()
	if strings.Contains(js, "state_") {
		t.Fatalf("canonical form changed: %s", js)
	}
}
