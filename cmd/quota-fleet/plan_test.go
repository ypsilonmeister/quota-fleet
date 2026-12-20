package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestRunPlanRequiresDryRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runPlan(nil, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 without --dry-run, got %d", code)
	}
	if !strings.Contains(stderr.String(), "--dry-run") {
		t.Fatalf("expected usage message on stderr, got %q", stderr.String())
	}
}

func TestRunPlanDryRunJSON(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/plan/dry-run" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&store.PlanResult{
			SchemaVersion: 1,
			ObservedAt:    now,
		})
	}))
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	code := runPlan([]string{"--dry-run", "--json", "--url", ts.URL}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
	}
	var out store.PlanResult
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid JSON output: %v (%s)", err, stdout.String())
	}
	if out.SchemaVersion != 1 {
		t.Fatalf("expected schema_version=1, got %d", out.SchemaVersion)
	}
}
