package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Issue #207: the job response says where the session came from and why it was not reused.
func TestJobDTOSessionFields(t *testing.T) {
	b, err := json.Marshal(toJobDTO(&store.Job{SessionSource: "inherited", SessionFallback: "model_mismatch"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"session_source":"inherited"`, `"session_fallback":"model_mismatch"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("%s lacks %s", b, want)
		}
	}
	b, _ = json.Marshal(toJobDTO(&store.Job{}))
	if strings.Contains(string(b), "session_") {
		t.Fatalf("empty fields are not omitted: %s", b)
	}
}
