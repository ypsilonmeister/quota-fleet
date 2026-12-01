package selector

import (
	"strings"
	"testing"
)

func TestCheckReviewLineage(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		implementation, review Candidate
		reason                 string
	}{
		{"model ID wins across agents", Candidate{Agent: "agy", Model: "claude-opus-5-5"}, Candidate{Agent: "claude", Model: "claude-sonnet-5-5"}, "same review lineage"},
		{"different families via same agent", Candidate{Agent: "agy", Model: "gemini-4-neon-medium"}, Candidate{Agent: "agy", Model: "claude-opus-5-5"}, ""},
		{"sol and astra", Candidate{Agent: "codex", Model: " GPT-6.2-SOL "}, Candidate{Agent: "codex", Model: "gpt-6.2-astra"}, ""},
		{"unlisted GPT models overlap sol", Candidate{Agent: "codex", Model: "gpt-5"}, Candidate{Agent: "codex", Model: "gpt-6.2-sol"}, "same review lineage"},
		{"missing model leaves lineage unknown", Candidate{Agent: "agy"}, Candidate{Agent: "codex", Model: "gemini-4-neon-medium"}, "review lineage unknown"},
		{"unrecognized agy model leaves lineage unknown", Candidate{Agent: "agy", Model: "custom"}, Candidate{Agent: "claude", Model: "claude-sonnet-5-5"}, "review lineage unknown"},
		{"unresolved family blocks review", Candidate{Agent: "custom", Model: "custom"}, Candidate{Agent: "codex", Model: "gpt-6.2-sol"}, "review lineage unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckReviewLineage(tc.implementation, tc.review)
			if tc.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("error=%v, want %q", err, tc.reason)
			}
		})
	}
}
