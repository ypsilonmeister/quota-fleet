package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func ptrFloat64(v float64) *float64 { return &v }
func ptrString(v string) *string    { return &v }

func TestGetJobUsageMeasurementsAndDelta(t *testing.T) {
	ctx := context.Background()
	_, st, ts := newTestServer(t, Options{})

	// 1. Unconfigured pool: usage_start / usage_end / usage_delta are omitted from JSON.
	plain, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "api-u-plain", Title: "plain", Agent: "claude", Host: "h"})
	if err != nil {
		t.Fatalf("CreateJob plain: %v", err)
	}
	resp, err := http.Get(fmt.Sprintf("%s/jobs/%d", ts.URL, plain.ID))
	if err != nil {
		t.Fatalf("GET plain: %v", err)
	}
	var rawPlain map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&rawPlain); err != nil {
		t.Fatalf("decode plain: %v", err)
	}
	resp.Body.Close()
	for _, k := range []string{"usage_start", "usage_end", "usage_delta"} {
		if _, exists := rawPlain[k]; exists {
			t.Errorf("plain job should omit %s, got %v", k, rawPlain[k])
		}
	}

	// 2. Measured job: null fields preserved, claim_nonce hidden, granularity & delta emitted.
	measured, _, err := st.CreateJob(ctx, store.CreateJobParams{RequestID: "api-u-meas", Title: "measured", Agent: "codex", Host: "h", Pool: "codex"})
	if err != nil {
		t.Fatalf("CreateJob measured: %v", err)
	}
	claimed, ok, err := st.ClaimForLaunch(ctx, 5)
	if err != nil || !ok {
		t.Fatalf("ClaimForLaunch: ok=%v err=%v", ok, err)
	}
	// ClaimForLaunch might pick plain first; advance until measured is claimed.
	if claimed.ID != measured.ID {
		_, _ = st.Fail(ctx, claimed.ID, claimed.ClaimedBy, "skip")
		claimed, ok, err = st.ClaimForLaunch(ctx, 5)
		if err != nil || !ok || claimed.ID != measured.ID {
			t.Fatalf("expected measured job claimed, got %+v err=%v", claimed, err)
		}
	}
	t0 := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	if err := st.RecordUsageStart(ctx, claimed, &store.UsageMeasurement{
		Pool:               "codex",
		Status:             "ok",
		MeasuredAt:         t0,
		WeeklyRemainingPct: ptrFloat64(80),
		ShortRemainingPct:  nil, // partial missing field must serialize as null
		ResetAt:            ptrString("2026-12-19T00:00:00Z"),
		ShortResetAt:       nil,
		AccountFP:          ptrString("fp-codex"),
		Granularity:        "integer_percent",
	}); err != nil {
		t.Fatalf("RecordUsageStart: %v", err)
	}
	if err := st.RecordUsageEnd(ctx, claimed, &store.UsageMeasurement{
		Pool:               "codex",
		Status:             "ok",
		MeasuredAt:         t0.Add(20 * time.Second),
		WeeklyRemainingPct: ptrFloat64(80),
		ShortRemainingPct:  nil,
		ResetAt:            ptrString("2026-12-19T00:00:00Z"),
		ShortResetAt:       nil,
		AccountFP:          ptrString("fp-codex"),
		Granularity:        "integer_percent",
	}); err != nil {
		t.Fatalf("RecordUsageEnd: %v", err)
	}

	resp, err = http.Get(fmt.Sprintf("%s/jobs/%d", ts.URL, measured.ID))
	if err != nil {
		t.Fatalf("GET measured: %v", err)
	}
	var rawMeas map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&rawMeas); err != nil {
		t.Fatalf("decode measured: %v", err)
	}
	resp.Body.Close()

	us, ok := rawMeas["usage_start"].(map[string]any)
	if !ok {
		t.Fatalf("usage_start missing: %v", rawMeas)
	}
	if _, hasNonce := us["claim_nonce"]; hasNonce {
		t.Errorf("claim_nonce must not be exposed in API DTO: %v", us)
	}
	if v, hasShort := us["short_remaining_pct"]; !hasShort || v != nil {
		t.Errorf("missing short_remaining_pct should serialize as null, got present=%v val=%v", hasShort, v)
	}
	if us["granularity"] != "integer_percent" {
		t.Errorf("usage_start.granularity = %v, want integer_percent", us["granularity"])
	}

	ud, ok := rawMeas["usage_delta"].(map[string]any)
	if !ok {
		t.Fatalf("usage_delta missing: %v", rawMeas)
	}
	if ud["granularity"] != "integer_percent" || ud["weekly_used_pct"] != float64(0) || ud["short_skip_reason"] != "value_missing" {
		t.Errorf("unexpected usage_delta: %v", ud)
	}

	// 3. Account mismatch suppresses numeric delta and sets reason.
	if err := st.RecordUsageEnd(ctx, claimed, &store.UsageMeasurement{
		Pool:               "codex",
		Status:             "ok",
		MeasuredAt:         t0.Add(25 * time.Second),
		WeeklyRemainingPct: ptrFloat64(50),
		ResetAt:            ptrString("2026-12-19T00:00:00Z"),
		AccountFP:          ptrString("other-fp"),
	}); err != nil {
		t.Fatalf("RecordUsageEnd mismatch: %v", err)
	}
	gotDTO := getJob(t, ts.URL, measured.ID)
	if gotDTO.UsageDelta == nil || gotDTO.UsageDelta.Reason != "account_mismatch" || gotDTO.UsageDelta.WeeklyUsedPct != nil {
		t.Fatalf("expected account_mismatch delta, got %+v", gotDTO.UsageDelta)
	}
}
