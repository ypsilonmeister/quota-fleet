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

func TestRunPlanDryRunJSONPreservesNullableWeekly(t *testing.T) {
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

	var stdout, stderr bytes.Buffer
	code := runPlan([]string{"--dry-run", "--json", "--url", ts.URL, "--candidate", `[{"pool":"codex"},{"pool":"claude"}]`}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		t.Fatalf("invalid JSON output: %v (%s)", err, stdout.String())
	}
	cands := raw["candidates"].([]any)
	c0Snap := cands[0].(map[string]any)["gate"].(map[string]any)["pools"].([]any)[0].(map[string]any)["snapshot"].(map[string]any)
	if v, ok := c0Snap["weekly_remaining_percent"]; !ok || v != nil {
		t.Fatalf("CLI JSON absent weekly must be null, got ok=%t val=%#v", ok, v)
	}
	c1Snap := cands[1].(map[string]any)["gate"].(map[string]any)["pools"].([]any)[0].(map[string]any)["snapshot"].(map[string]any)
	if v, ok := c1Snap["weekly_remaining_percent"].(float64); !ok || v != 0 {
		t.Fatalf("CLI JSON observed zero weekly must be 0, got %#v", c1Snap["weekly_remaining_percent"])
	}
}

func TestRunPlanDryRunTextShowsItemsBlockersAndHistory(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	p40 := int64(40)
	f := func(v float64) *float64 { return &v }

	payload := &store.PlanResult{
		SchemaVersion: 1,
		ObservedAt:    now,
		Mode: store.PlanMode{
			GateMode:     "enforce",
			SelectorMode: "apply",
			PaceMode:     "shadow",
			HostGateMode: "enforce",
			UsageFormat:  "v1",
		},
		Facts: store.PlanFacts{
			Snapshot: store.PlanSnapshot{Status: "ok", Stale: false},
			Counts:   store.PlanCounts{Waiting: 1, Queued: 2, Claimed: 0, Held: 1},
			Items: []store.PlanItem{
				{
					Kind:     "held",
					ID:       "held-0123456789abcdef",
					State:    "held",
					Stage:    "release",
					Pool:     "claude",
					ParentID: &p40,
					Blockers: []store.ExplainReason{
						{Stage: "release", Code: "quota_exhausted", NextAction: "wait_dependency"},
					},
				},
				{
					Kind:     "job",
					ID:       42,
					State:    "queued",
					Stage:    "claim",
					Pool:     "codex",
					AltPools: []string{"agy-gemini"},
					Host:     "linux-a",
					Blockers: []store.ExplainReason{
						{Stage: "claim", Code: "quota_cooldown", NextAction: "wait_dependency"},
					},
				},
				{
					Kind:     "job",
					ID:       43,
					State:    "queued",
					Stage:    "claim",
					Pool:     "claude",
					ParentID: &p40,
					Unknowns: []store.ExplainReason{
						{Stage: "claim", Code: "host_observation_unknown", NextAction: "unknown"},
					},
				},
			},
			Dependencies: []store.PlanDependency{
				{ChildKind: "held", ChildID: "held-0123456789abcdef", ParentID: 40, ParentState: "waiting"},
				{ChildKind: "job", ChildID: 43, ParentID: 40, ParentState: "waiting"},
			},
		},
		Reference: store.PlanReference{
			HistoryLimit:    200,
			ScannedDoneJobs: 14,
			DurationHistory: []store.PlanDurationGroup{
				{
					GroupKey: store.PlanDurationGroupKey{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
					ExecutionSeconds: store.PlanDurationStats{
						Status: "ok", SampleCount: 12, Median: f(320.0), Min: f(110.0), P25: f(240.0), P75: f(480.0), Max: f(910.0),
					},
					QueueWaitSeconds: store.PlanDurationStats{
						Status: "ok", SampleCount: 12, Median: f(45.0), Min: f(2.0), P25: f(10.0), P75: f(120.0), Max: f(600.0),
					},
				},
				{
					GroupKey: store.PlanDurationGroupKey{Agent: "claude", Model: "claude-sonnet-5-5", Pool: "claude"},
					ExecutionSeconds: store.PlanDurationStats{
						Status: "insufficient_history", SampleCount: 2,
					},
					QueueWaitSeconds: store.PlanDurationStats{
						Status: "insufficient_history", SampleCount: 2,
					},
				},
			},
			UsageConsumption: store.PlanUsageConsumption{
				Status: "unmeasurable",
				Reason: "insufficient_samples",
			},
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer ts.Close()

	var stdout, stderr bytes.Buffer
	code := runPlan([]string{"--dry-run", "--url", ts.URL}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"Items:",
		"held held-0123456789abcdef",
		"parent=#40(waiting)",
		"release:quota_exhausted(wait_dependency)",
		"job #42",
		"pool=codex",
		"claim:quota_cooldown(wait_dependency)",
		"job #43",
		"pool=claude",
		"claim:host_observation_unknown(unknown)",
		"Dependencies:",
		"Reference (historical only; not a forecast; scanned=14/200 done jobs):",
		"codex/gpt-6.2-sol pool=codex",
		"execution: status=ok n=12 median=320.0s range=110.0..910.0s",
		"queue_wait: status=ok n=12 median=45.0s range=2.0..600.0s",
		"claude/claude-sonnet-5-5 pool=claude",
		"execution: status=insufficient_history n=2",
		"Usage consumption: status=unmeasurable reason=insufficient_samples",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("default text output missing %q\nfull output:\n%s", want, out)
		}
	}
}
