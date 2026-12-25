package evaluator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestMalformedTypedCriteriaFailWithoutDecision1(t *testing.T) {
	var apiCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	eval := NewTypedDecision(TypedDecisionOptions{
		Endpoint: srv.URL,
		APIKey:   "test-key",
	})

	cases := []struct {
		name     string
		criteria string
		wantEv   string
	}{
		{"contains no space before separator", "contains: summary.md:: #issuecomment", "typed contains: invalid syntax (expected '<path> :: <text>')"},
		{"contains empty path", "contains:  :: text", "typed contains: empty path"},
		{"file_exists empty path", "file_exists:   ", "typed file_exists: empty path"},
		{"file_nonempty empty path", "file_nonempty:", "typed file_nonempty: empty path"},
		{"command empty", "command:   ", "typed command: empty command"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := &store.Job{
				ID:                 1,
				Workdir:            t.TempDir(),
				AcceptanceCriteria: tc.criteria + "\nfreeform criterion that would call Decision 1",
			}
			res, err := eval.Evaluate(context.Background(), job, adapter.Evidence{})
			if err != nil {
				t.Fatalf("Evaluate unexpected error: %v", err)
			}
			if res.Passed {
				t.Fatalf("Passed = true, want false")
			}
			if len(res.Criteria) != 1 || res.Criteria[0].Evidence != tc.wantEv {
				t.Fatalf("got criteria %+v, want single failure with evidence %q", res.Criteria, tc.wantEv)
			}
			if strings.Contains(res.Criteria[0].Evidence, "decision1") {
				t.Fatalf("unexpected Decision 1 evidence: %q", res.Criteria[0].Evidence)
			}
		})
	}
	if apiCalls.Load() != 0 {
		t.Fatalf("Decision 1 API calls = %d, want 0", apiCalls.Load())
	}
}
