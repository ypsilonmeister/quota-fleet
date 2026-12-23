package chain

import (
	"errors"
	"strings"
	"testing"
)

func TestManagedDefinition(t *testing.T) {
	def := func(workspace, instructions string) string {
		return `{"request_id":"r","title":"t","workspace":` + workspace + `,"steps":{
			"implement":{"title":"i","agent":"codex","instructions":"` + instructions + `"},
			"review":{"title":"r","agent":"codex","instructions":"{{verdict.path}} {{verdict.nonce}}"},
			"fix":{"title":"f","agent":"codex","instructions":"f"},
			"publish":{"title":"p","agent":"codex","instructions":"p"}}}`
	}
	managed := `{"host":"w","worktree_spec":{"repo_path":"/repo","managed":true}}`
	if _, err := ParseDefinition([]byte(def(managed, "in {{workspace.workdir}} on {{workspace.branch}}")), 10); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"workdir":       def(`{"host":"w","workdir":"/x","worktree_spec":{"repo_path":"/repo","managed":true}}`, "x"),
		"no host":       def(`{"worktree_spec":{"repo_path":"/repo","managed":true}}`, "x"),
		"relative repo": def(`{"host":"w","worktree_spec":{"repo_path":"repo","managed":true}}`, "x"),
		"unmanaged var": def(`{"workdir":"/x"}`, "{{workspace.workdir}}"),
	} {
		if _, err := ParseDefinition([]byte(body), 10); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The definition_hash of existing definitions does not change.
	d, err := ParseDefinition([]byte(def(`{"host":"w","workdir":"/x","worktree_spec":{"repo_path":"/repo"}}`, "x")), 10)
	if err != nil {
		t.Fatal(err)
	}
	js, _, err := d.CanonicalJSON()
	if err != nil || strings.Contains(js, "managed") {
		t.Fatalf("canonical form: %s %v", js, err)
	}
}
