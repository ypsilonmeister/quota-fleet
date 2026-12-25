package chain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func weightedBody(version int, implement map[string]any) []byte {
	step := func(m map[string]any) map[string]any {
		out := map[string]any{"title": "t", "instructions": "{{verdict.path}} {{verdict.nonce}}"}
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	steps := map[string]any{
		"implement": step(implement),
		"review":    step(map[string]any{"agent": "codex"}),
		"fix":       step(map[string]any{"agent": "claude", "instructions": "f"}),
	}
	body := map[string]any{"request_id": "r", "title": "t", "workspace": map[string]any{"workdir": "/w"}, "steps": steps}
	if version == 2 {
		body["definition_version"], body["publish_repo"] = 2, "o/r"
		implement["instructions"] = "{{publish_target.path}} {{publish_target.nonce}}"
		steps["implement"] = step(implement)
		steps["review"] = step(map[string]any{"agent": "codex", "instructions": "{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"})
		steps["publish"] = map[string]any{"action": "gh_pr_ready"}
	} else {
		steps["publish"] = step(map[string]any{"agent": "codex"})
	}
	b, _ := json.Marshal(body)
	return b
}

func TestWeightAndOptionalAgent(t *testing.T) {
	hash := func(m map[string]any) string {
		d, err := ParseDefinition(weightedBody(2, m), 10)
		if err != nil {
			t.Fatal(err)
		}
		_, h, _ := d.CanonicalJSON()
		return h
	}
	plain := hash(map[string]any{"agent": "claude"})
	for _, w := range []string{"", "standard"} {
		if hash(map[string]any{"agent": "claude", "weight": w}) != plain {
			t.Errorf("weight %q changed the hash", w)
		}
	}
	if hash(map[string]any{"agent": "claude", "weight": "heavy"}) == plain {
		t.Error("heavy did not change the hash")
	}
	for _, bad := range []any{"huge", 1, nil, true} {
		if _, err := ParseDefinition(weightedBody(2, map[string]any{"agent": "claude", "weight": bad}), 10); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("weight %v: %v", bad, err)
		}
	}
	if _, err := ParseDefinition(weightedBody(1, map[string]any{"agent": "claude", "weight": "heavy"}), 10); err == nil {
		t.Error("v1 accepted weight")
	}
	if _, err := ParseDefinition(weightedBody(1, map[string]any{}), 10); err == nil {
		t.Error("v1 accepted a missing agent")
	}
	d, err := ParseDefinition(weightedBody(2, map[string]any{"effort": "high"}), 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.CheckAgentsPresent(); err == nil || !strings.Contains(err.Error(), "steps.implement.agent is required in C1") {
		t.Errorf("err = %v", err)
	}
	if _, err := ParseDefinition(weightedBody(2, map[string]any{"effort": "bogus"}), 10); err == nil {
		t.Error("unknown effort accepted")
	}
}

func TestEffectiveDefinitionDoesNotChangeTheSource(t *testing.T) {
	d, err := ParseDefinition(weightedBody(2, map[string]any{"effort": "high"}), 10)
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := d.CanonicalJSON()
	sel, _ := json.Marshal(ModelSelection{Steps: []StepSelection{{Step: "implement", Agent: "claude", Model: "m", Effort: "low", Auto: true, Reason: "why"}}})
	effective := ApplySelection(d, &ModelSelection{Steps: []StepSelection{{Step: "implement", Agent: "claude", Model: "m", Effort: "low", Auto: true, Reason: "why"}}})
	if after, _, _ := d.CanonicalJSON(); after != before {
		t.Fatal("source definition changed")
	}
	got, err := EffectiveDefinition(&store.ChainRun{DefinitionJSON: before, SelectionJSON: string(sel)})
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range []*Definition{effective, got} {
		if s := def.Steps.Implement; s.Agent != "claude" || s.Model != "m" || s.Effort != "high" || s.Selection != "why" {
			t.Fatalf("implement: %+v", s)
		}
	}
}
