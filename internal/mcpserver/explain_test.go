package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestExplainClientProtocol(t *testing.T) {
	const secret = "private-sentinel"
	const prefix = "/proxy/jobs/9223372036854775807/explain"
	var status int
	var contentType, body string
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != prefix || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+secret {
			t.Errorf("unexpected Explain request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Location", "/leaked")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL+"/proxy", secret, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	id := int64(9223372036854775807)
	for _, tc := range []struct {
		status            int
		media, body, want string
	}{
		{200, "application/json", `{"schema_version":1,"observed_at":"2026-12-05T00:00:00Z","target":{"kind":"job","id":9223372036854775807,"state":"queued","stage":"claim"}}`, ""},
		{404, "application/json; charset=utf-8", `{"code":"explain_target_not_found","detail":"private-sentinel"}`, "explain_target_not_found"},
		{404, "text/plain", secret, "explain_unsupported"},
		{404, "application/json", `{"code":"private-sentinel"}`, "failed to retrieve"},
		{404, "application/json", `{"code":"explain_target_not_found"}` + strings.Repeat(" ", maxErrorResponseBytes), "failed to retrieve"},
		{302, "text/plain", secret, "redirect not allowed"},
		{401, "application/json", secret, "HTTP 401"},
		{500, "application/json", secret, "HTTP 500"},
	} {
		status, contentType, body = tc.status, tc.media, tc.body
		before := calls
		out, err := c.ExplainJob(context.Background(), ExplainJobInput{JobID: &id})
		if calls != before+1 {
			t.Fatalf("status=%d calls=%d", status, calls-before)
		}
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), srv.URL) {
				t.Fatalf("status=%d unexpected error %v", status, err)
			}
		} else if err != nil || out.Target.ID != json.Number("9223372036854775807") {
			t.Fatalf("result=%+v err=%v", out, err)
		}
	}
}

func TestExplainMCPTransportsAndScopes(t *testing.T) {
	ctx := context.Background()
	ts, st := newMCPHTTPFixture(t, true)
	job, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "draft", Title: "private-sentinel", Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	held, _, err := st.HoldJob(ctx, store.HoldJobParams{RequestID: "held", Pool: "p", Payload: store.CreateJobParams{Title: "private-sentinel", Pool: "p"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			var session *mcp.ClientSession
			if transport == "stdio" {
				var cleanup func()
				session, _, cleanup = connectIOTransportClient(t, Options{APIURL: ts.URL, Token: "tok-watch"})
				t.Cleanup(cleanup)
			} else {
				session = connectHTTP(t, ts, "tok-watch")
			}
			res, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, tool := range res.Tools {
				if tool.Name == "explain_job" {
					found = tool.Annotations != nil && tool.Annotations.ReadOnlyHint
				}
			}
			if !found || len(res.Tools) != 18 {
				t.Fatalf("tool registration missing or wrong count (%d)", len(res.Tools))
			}
			for _, tc := range []struct {
				args map[string]any
				code string
			}{
				{map[string]any{"job_id": job.ID}, "job_not_queued"},
				{map[string]any{"held_id": held.ID}, "held_auto_release_disabled"},
				{map[string]any{"job_id": job.ID, "held_id": held.ID}, ""},
				{map[string]any{}, ""},
				{map[string]any{"job_id": 0}, ""},
				{map[string]any{"job_id": job.ID, "held_id": nil}, ""},
				{map[string]any{"job_id": nil, "held_id": held.ID}, ""},
				{map[string]any{"held_id": "private-sentinel/.."}, ""},
			} {
				got, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "explain_job", Arguments: tc.args})
				if tc.code == "" {
					if err != nil {
						if strings.Contains(err.Error(), "private-sentinel") {
							t.Fatal("invalid call error exposed a private argument")
						}
					} else {
						if !got.IsError {
							t.Fatalf("invalid call succeeded: %+v", got)
						}
						raw, marshalErr := json.Marshal(got)
						if marshalErr != nil {
							t.Fatal(marshalErr)
						}
						if strings.Contains(string(raw), "private-sentinel") {
							t.Fatal("invalid call result exposed a private argument")
						}
					}
				} else {
					if err != nil || got.IsError {
						t.Fatalf("Explain failed: %+v %v", got, err)
					}
					raw, _ := json.Marshal(got.StructuredContent)
					if !strings.Contains(string(raw), tc.code) || strings.Contains(string(raw), "private-sentinel") {
						t.Fatalf("unexpected Explain result: %s", raw)
					}
				}
			}
		})
	}
	worker := connectHTTP(t, ts, "tok-worker")
	got, err := worker.CallTool(ctx, &mcp.CallToolParams{Name: "explain_job", Arguments: map[string]any{"job_id": job.ID}})
	raw, _ := json.Marshal(got)
	if err != nil || !got.IsError || !strings.Contains(string(raw), "403") {
		t.Fatalf("worker diagnostic: %s err=%v", raw, err)
	}
}
