package api

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
)

func schedulePools(t *testing.T) map[string]config.PoolConfig {
	t.Helper()
	cfg, err := config.Parse([]byte(`pools:
  codex:
    schedule:
      timezone: UTC
      profiles:
        - {name: day, days: [mon], start: "09:00", end: "18:00", reserve_percent: 0}
  agy-gemini: {}
  claude: {}
`))
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg.Validate() // the minimal config has unrelated errors
	return cfg.Pools
}

func TestPaceScheduleReasonsAndPlan(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC) // Monday
	snap := healthySnap(now)
	const want = "profile=day reserve=0 static_weekly_floored=false"
	for _, gate := range []string{config.GateModeOff, config.GateModeEnforce} {
		_, st, ts := newTestServer(t, Options{
			InstanceID: "schedule", GateMode: gate, SelectorMode: config.SelectorModeApply,
			Pace: config.PaceConfig{Mode: "shadow"}, QuotaUsageFormat: config.UsageFormatV1, Pools: schedulePools(t),
			Now: func() time.Time { return now }, SnapshotLoader: func() (*quota.Snapshot, error) { return snap, nil },
		})
		req := CreateJobRequest{RequestID: "s", Title: "t", Role: "implement", Weight: "standard"}
		if gate == config.GateModeEnforce {
			req = CreateJobRequest{RequestID: "s", Title: "t", Pool: quota.PoolCodex}
		}
		status, job, body := postJob(t, ts.URL, req)
		if status != http.StatusCreated || job.Pool != quota.PoolCodex {
			t.Fatalf("POST /jobs: %d %s", status, body)
		}
		reason := getJob(t, ts.URL, job.ID).SelectionReason
		if gate == config.GateModeEnforce {
			decisions, err := st.ListGateDecisions(context.Background(), 1)
			if err != nil || len(decisions) != 1 {
				t.Fatal(decisions, err)
			}
			reason = decisions[0].Reason
		}
		if !strings.Contains(reason, want) {
			t.Errorf("gate %s: reason %q", gate, reason)
		}
	}

	for at, profile := range map[time.Time]string{now: "day", now.Add(8 * time.Hour): "none"} {
		_, _, ts := newTestServer(t, Options{
			InstanceID: "schedule-plan", Pace: config.PaceConfig{Mode: "shadow"}, Pools: schedulePools(t),
			QuotaUsageFormat: config.UsageFormatV1, Now: func() time.Time { return at },
			SnapshotLoader: func() (*quota.Snapshot, error) { return healthySnap(at), nil },
		})
		resp := doJSON(t, http.MethodGet, ts.URL+"/plan/dry-run", "", nil)
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatal(resp.StatusCode, err)
		}
		out := strings.NewReplacer(" ", "", "\n", "").Replace(string(data))
		// Only the scheduled pool reports the two fields, including a zero reserve.
		if !strings.Contains(out, `"profile":"`+profile+`","reserve_percent":0`) ||
			strings.Count(out, `"reserve_percent"`) != 1 || strings.Count(out, `"profile":`) != 1 {
			t.Errorf("plan: %s", data)
		}
	}
}
