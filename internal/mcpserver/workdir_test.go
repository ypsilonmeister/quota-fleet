package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
