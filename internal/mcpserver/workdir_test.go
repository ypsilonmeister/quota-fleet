package mcpserver

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// Issue #34: create_job goes through POST /jobs, so the same workdir rule applies.
func TestMCPCreateJobWorkdirValidation(t *testing.T) {
	ts, st := newMCPHTTPFixture(t, true)
	sess := connectHTTP(t, ts, "tok-registrar")

	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "create_job",
		Arguments: map[string]any{"title": "tilde", "request_id": "req-mcp-tilde", "workdir": "~/agent-work/x"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !res.IsError || len(res.Content) != 1 {
		t.Fatalf("want a tool error, got %+v", res)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content type = %T", res.Content[0])
	}
	for _, want := range []string{"HTTP 400", "workdir", "absolute path"} {
		if !strings.Contains(tc.Text, want) {
			t.Errorf("tool error %q does not contain %q", tc.Text, want)
		}
	}
	if jobs := queuedJobs(t, st); len(jobs) != 0 {
		t.Fatalf("job created despite invalid workdir: %d", len(jobs))
	}

	res, err = sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "create_job",
		Arguments: map[string]any{"title": "abs", "request_id": "req-mcp-abs", "workdir": "/home/worker/agent-work/x"},
	})
	if err != nil || res.IsError {
		t.Fatalf("create_job with absolute workdir: err=%v res=%+v", err, res)
	}
	if jobs := queuedJobs(t, st); len(jobs) != 1 || jobs[0].Workdir != "/home/worker/agent-work/x" {
		t.Fatalf("jobs = %+v, want one with the absolute workdir", jobs)
	}
}

// Review r2: create_job sends request_id as given, and POST /jobs matches it with the key
// of its gate mode (off here: as sent, like store.CreateJob). A legacy job stored with
// surrounding spaces and a ~ workdir is returned again; the trimmed id is a new
// registration and is rejected.
func TestMCPCreateJobResendPaddedLegacyRequestID(t *testing.T) {
	ts, st := newMCPHTTPFixture(t, true)
	sess := connectHTTP(t, ts, "tok-registrar")
	legacy, created, err := st.CreateJob(context.Background(), store.CreateJobParams{
		RequestID: " req-mcp-legacy ", Title: "legacy", Workdir: "~/agent-work/example",
	})
	if err != nil || !created {
		t.Fatalf("seed: created=%v err=%v", created, err)
	}
	call := func(id string) *mcp.CallToolResult {
		res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "create_job",
			Arguments: map[string]any{"title": "legacy", "request_id": id, "workdir": "~/agent-work/example"},
		})
		if err != nil {
			t.Fatalf("CallTool(%q): %v", id, err)
		}
		return res
	}
	res := call(" req-mcp-legacy ")
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("padded resend: want the existing job, got %+v", res)
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); !ok || !strings.Contains(tc.Text, `"id":`+strconv.FormatInt(legacy.ID, 10)) {
		t.Fatalf("padded resend content %+v does not name job %d", res.Content[0], legacy.ID)
	}
	if res := call("req-mcp-legacy"); !res.IsError {
		t.Fatalf("trimmed id (a new key in gate off): want a tool error, got %+v", res)
	}
	if jobs := queuedJobs(t, st); len(jobs) != 1 {
		t.Fatalf("jobs = %d, want only the seeded one", len(jobs))
	}
}
