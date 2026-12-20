package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestPlanDryRunClientAndUnsupported(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plan/dry-run":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(&store.PlanResult{
				SchemaVersion: 1,
				ObservedAt:    now,
			})
		default:
			w.Header().Set("Content-Type", "text/plain")
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	client, err := NewClient(ts.URL, "tok", nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := client.PlanDryRun(context.Background(), PlanDryRunInput{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.SchemaVersion != 1 {
		t.Fatalf("unexpected schema version: %d", out.SchemaVersion)
	}

	// Non-JSON 404 -> plan_unsupported
	unsupported := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		http.NotFound(w, r)
	}))
	defer unsupported.Close()

	uClient, err := NewClient(unsupported.URL, "tok", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = uClient.PlanDryRun(context.Background(), PlanDryRunInput{})
	if err == nil || !strings.Contains(err.Error(), "plan_unsupported") {
		t.Fatalf("expected plan_unsupported, got %v", err)
	}
}

func TestPlanDryRunMCPToolNullableWeeklyParity(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	zero := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/plan/dry-run" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&store.PlanResult{
			SchemaVersion: 1,
			ObservedAt:    now,
			Candidates: []store.PlanCandidateResult{
				{
					Index:   0,
					Outcome: "hold",
					Gate: &store.PlanCandidateGate{
						Mode:     "enforce",
						Decision: "unknown",
						Pools: []store.PlanCandidatePoolEvaluation{
							{
								Pool:   "codex",
								Status: "unknown",
								Snapshot: &store.PlanCandidatePoolSnapshot{
									Status:                 "error",
									Error:                  "probe_timeout",
									WeeklyRemainingPercent: nil,
								},
							},
						},
					},
				},
				{
					Index:   1,
					Outcome: "hold",
					Gate: &store.PlanCandidateGate{
						Mode:     "enforce",
						Decision: "would_hold",
						Pools: []store.PlanCandidatePoolEvaluation{
							{
								Pool:   "claude",
								Status: "exhausted",
								Snapshot: &store.PlanCandidatePoolSnapshot{
									Status:                 "ok",
									WeeklyRemainingPercent: &zero,
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	srv, err := NewServer(Options{APIURL: ts.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	cTransport, sTransport := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = srv.Run(ctx, sTransport)
	}()

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, cTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "plan_dry_run",
		Arguments: map[string]any{
			"candidates": []map[string]any{
				{"agent": "codex", "model": "gpt-6.2-sol", "pool": "codex"},
				{"agent": "claude", "model": "claude-sonnet-5-5", "pool": "claude"},
			},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("CallTool failed: err=%v isError=%t content=%+v", err, res.IsError, res.Content)
	}
	txt := res.Content[0].(*mcp.TextContent).Text
	var raw map[string]any
	if err := json.Unmarshal([]byte(txt), &raw); err != nil {
		t.Fatalf("unmarshal MCP text: %v", err)
	}
	cands := raw["candidates"].([]any)
	c0Snap := cands[0].(map[string]any)["gate"].(map[string]any)["pools"].([]any)[0].(map[string]any)["snapshot"].(map[string]any)
	if v, ok := c0Snap["weekly_remaining_percent"]; !ok || v != nil {
		t.Fatalf("MCP absent weekly must be JSON null, got ok=%t val=%#v", ok, v)
	}
	c1Snap := cands[1].(map[string]any)["gate"].(map[string]any)["pools"].([]any)[0].(map[string]any)["snapshot"].(map[string]any)
	if v, ok := c1Snap["weekly_remaining_percent"].(float64); !ok || v != 0 {
		t.Fatalf("MCP observed zero weekly must be JSON 0, got %#v", c1Snap["weekly_remaining_percent"])
	}
}
