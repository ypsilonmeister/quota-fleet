package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
