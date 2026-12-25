package chain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/criteria"
)

func baseV2DesignDef() map[string]any {
	step := func(instr string) map[string]any {
		return map[string]any{"title": "t", "agent": "codex", "instructions": instr}
	}
	return map[string]any{
		"definition_version": 2,
		"publish_repo":       "o/r",
		"request_id":         "r2",
		"title":              "chain v2",
		"start":              "design",
		"workspace":          map[string]any{"host": "h1", "workdir": "/srv/w"},
		"steps": map[string]any{
			"design":        step("design"),
			"design_review": step("write {{verdict.path}} {{verdict.nonce}}"),
			"design_fix":    step("fix design"),
			"implement":     step("{{publish_target.path}} {{publish_target.nonce}}"),
			"review":        step("{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}"),
			"fix":           step("{{verdict.reviewed_commit}}"),
			"publish":       map[string]any{"action": "gh_pr_ready"},
		},
	}
}

func TestValidateAcceptanceCriteriaValid(t *testing.T) {
	v1, err := parse(t, func(m map[string]any) {
		steps := m["steps"].(map[string]any)
		steps["implement"].(map[string]any)["acceptance_criteria"] = "file_nonempty: out.md\ncontains: out.md :: done"
		steps["review"].(map[string]any)["acceptance_criteria"] = "file_nonempty: {{verdict.path}}\ncontains: .qf-chain/{{run.id}}/review.md :: https://example.com"
		steps["fix"].(map[string]any)["acceptance_criteria"] = "command: go test ./..."
		steps["publish"].(map[string]any)["acceptance_criteria"] = "freeform summary"
	})
	if err != nil {
		t.Fatalf("parse v1: %v", err)
	}
	if err := v1.ValidateAcceptanceCriteria(); err != nil {
		t.Fatalf("v1 ValidateAcceptanceCriteria: %v", err)
	}

	b, _ := json.Marshal(baseV2DesignDef())
	v2, err := ParseDefinition(b, 10)
	if err != nil {
		t.Fatalf("parse v2: %v", err)
	}
	if err := v2.ValidateAcceptanceCriteria(); err != nil {
		t.Fatalf("v2 ValidateAcceptanceCriteria: %v", err)
	}
}

func TestValidateAcceptanceCriteriaInvalidAllSteps(t *testing.T) {
	t.Run("v1 steps", func(t *testing.T) {
		for _, stepName := range []string{"implement", "review", "fix", "publish"} {
			t.Run(stepName, func(t *testing.T) {
				badLine := "contains: .qf-chain/{{run.id}}/design.md:: https://example.com"
				d, err := parse(t, func(m map[string]any) {
					m["steps"].(map[string]any)[stepName].(map[string]any)["acceptance_criteria"] = "file_exists: ok.txt\n" + badLine
				})
				if err != nil {
					t.Fatalf("parse: %v", err)
				}
				err = d.ValidateAcceptanceCriteria()
				if err == nil {
					t.Fatalf("expected error for step %s", stepName)
				}
				if !errors.Is(err, ErrInvalidDefinition) {
					t.Fatalf("err does not wrap ErrInvalidDefinition: %v", err)
				}
				var se *StepCriteriaError
				if !errors.As(err, &se) {
					t.Fatalf("err type = %T, want *StepCriteriaError", err)
				}
				var syn *criteria.SyntaxError
				if !errors.As(err, &syn) {
					t.Fatalf("err does not unwrap *criteria.SyntaxError: %v", err)
				}
				if se.Step != stepName {
					t.Fatalf("Step = %q, want %q", se.Step, stepName)
				}
				msg := se.Error()
				if !strings.Contains(msg, "steps."+stepName+".") || !strings.Contains(msg, "line 2") || !strings.Contains(msg, badLine) || !strings.Contains(msg, "contains: <path> :: <text>") {
					t.Fatalf("unexpected Error(): %q", msg)
				}
				red := se.RedactedError()
				if !strings.Contains(red, "steps."+stepName+".") || !strings.Contains(red, "line 2") || !strings.Contains(red, "contains: <path> :: <text>") || strings.Contains(red, badLine) {
					t.Fatalf("unexpected RedactedError(): %q", red)
				}
			})
		}
	})

	t.Run("v2 design steps", func(t *testing.T) {
		for _, stepName := range []string{"design", "design_review", "design_fix"} {
			t.Run(stepName, func(t *testing.T) {
				m := baseV2DesignDef()
				badLine := "contains: summary.md:: #issuecomment"
				m["steps"].(map[string]any)[stepName].(map[string]any)["acceptance_criteria"] = badLine
				b, _ := json.Marshal(m)
				d, err := ParseDefinition(b, 10)
				if err != nil {
					t.Fatalf("parse: %v", err)
				}
				err = d.ValidateAcceptanceCriteria()
				var se *StepCriteriaError
				if !errors.As(err, &se) || se.Step != stepName {
					t.Fatalf("got err=%v, want *StepCriteriaError for %s", err, stepName)
				}
				if !strings.Contains(se.RedactedError(), "steps."+stepName+".") || strings.Contains(se.RedactedError(), badLine) {
					t.Fatalf("unexpected RedactedError(): %q", se.RedactedError())
				}
			})
		}
	})
}
