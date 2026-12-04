package quota

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func boolPtr(b bool) *bool { return &b }

func TestParseUsageJSONV1ValidAndNormalization(t *testing.T) {
	raw := `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:30:12Z",
		"collector": {
			"name": "quota-fleet-collector",
			"version": "1.0.0",
			"host": "collector-vm",
			"interval_seconds": 1800
		},
		"pools": {
			"demo-pool": {
				"status": "ok",
				"measured_at": "2026-11-26T20:30:10Z",
				"weekly": { "remaining_percent": 80, "reset_at": "2026-12-03T00:00:00Z" },
				"short":  { "remaining_percent": 60, "reset_at": "2026-11-27T01:30:00Z", "window": "5h" }
			},
			"short-null": {
				"measured_at": "2026-11-26T20:30:10Z",
				"weekly": { "remaining_percent": 50 },
				"short": null
			},
			"short-empty-obj": {
				"measured_at": "2026-11-26T20:30:10Z",
				"weekly": { "remaining_percent": 50 },
				"short": {}
			},
			"short-pct-null": {
				"measured_at": "2026-11-26T20:30:10Z",
				"weekly": { "remaining_percent": 50 },
				"short": { "remaining_percent": null, "window": "5h" }
			},
			"weekly-only": {
				"measured_at": "2026-11-26T20:30:11Z",
				"weekly": { "remaining_percent": 90, "reset_at": "2026-12-03T00:00:00Z", "reset_at_approx": true },
				"short": { "applicable": false }
			},
			"initial-err": {
				"status": "error",
				"error": "probe_timeout",
				"measured_at": null,
				"weekly": null
			}
		}
	}`

	snap, err := ParseUsageJSONWithFormat([]byte(raw), FormatV1)
	if err != nil {
		t.Fatalf("ParseUsageJSONWithFormat(v1): %v", err)
	}
	if snap.Format != FormatV1 || snap.SchemaVersion != 1 {
		t.Fatalf("snap metadata = format:%q sv:%d", snap.Format, snap.SchemaVersion)
	}
	if snap.Collector == nil || snap.Collector.Name != "quota-fleet-collector" || *snap.Collector.IntervalSeconds != 1800 {
		t.Fatalf("unexpected collector: %+v", snap.Collector)
	}

	demo := snap.Pools["demo-pool"]
	if demo.WeeklyRemainingPercent != 80 || demo.ShortRemainingPercent == nil || *demo.ShortRemainingPercent != 60 {
		t.Fatalf("demo-pool = %+v", demo)
	}
	for _, k := range []string{"short-null", "short-empty-obj", "short-pct-null"} {
		p := snap.Pools[k]
		if p.ShortRemainingPercent != nil {
			t.Errorf("%s ShortRemainingPercent = %v, want nil", k, *p.ShortRemainingPercent)
		}
	}
	if !snap.Pools["short-empty-obj"].ShortNormalized || !snap.Pools["short-pct-null"].ShortNormalized {
		t.Errorf("expected ShortNormalized=true for short:{} and short:{remaining_percent:null}")
	}
	if snap.Pools["short-null"].ShortNormalized {
		t.Errorf("canonical short:null should have ShortNormalized=false")
	}

	wo := snap.Pools["weekly-only"]
	if wo.ShortApplicable == nil || *wo.ShortApplicable || !wo.WeeklyResetAtApprox {
		t.Errorf("weekly-only = %+v", wo)
	}

	ie := snap.Pools["initial-err"]
	if ie.EffectiveStatus() != PoolEntryStatusError || ie.Error != "probe_timeout" || !ie.WeeklyAbsent || !ie.MeasuredAt.IsZero() {
		t.Errorf("initial-err = %+v", ie)
	}
}

func TestParseUsageJSONStrictRejectionsAndNoFallback(t *testing.T) {
	v1Valid := `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"p":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":50}}}}`
	legacyValid := `{"updatedAt":"2026-11-26T20:30:12Z","services":{"claude":{"remainingPercent":80,"subText":"5h 50%"}}}`

	// v1 parser rejects legacy file (no fallback).
	if _, err := ParseUsageJSONWithFormat([]byte(legacyValid), FormatV1); err == nil || ParseErrorCode(err) != ReasonFormatMismatch {
		t.Errorf("v1 on legacy = %v (code=%s), want format_mismatch", err, ParseErrorCode(err))
	}

	// Legacy parser rejects valid v1 AND invalid schema_version (no fallback, Decision 3).
	for _, raw := range []string{
		v1Valid,
		`{"schema_version":null,"updatedAt":"2026-11-26T20:30:12Z","services":{}}`,
		`{"schema_version":"1","updatedAt":"2026-11-26T20:30:12Z","services":{}}`,
		`{"schema_version":2,"updatedAt":"2026-11-26T20:30:12Z","services":{}}`,
	} {
		if _, err := ParseUsageJSONWithFormat([]byte(raw), FormatLegacy); err == nil || ParseErrorCode(err) != ReasonFormatMismatch {
			t.Errorf("legacy on %s = %v (code=%s), want format_mismatch", raw, err, ParseErrorCode(err))
		}
	}

	// Item A: Legacy without schema_version preserves json.Unmarshal (does NOT reject duplicate keys at runtime).
	legacyDup := `{"updatedAt":"2026-11-26T20:30:12Z","services":{"claude":{"remainingPercent":80,"remainingPercent":0,"subText":"5h 50%"}}}`
	if snap, err := ParseUsageJSONWithFormat([]byte(legacyDup), FormatLegacy); err != nil {
		t.Errorf("legacy duplicate key should still parse in legacy runtime mode (Item A), got err=%v", err)
	} else if snap.Pools["claude"].WeeklyRemainingPercent != 0 {
		t.Errorf("legacy dup remainingPercent = %d, want 0", snap.Pools["claude"].WeeklyRemainingPercent)
	}

	// Schema v1 strict rejections.
	badV1 := []struct {
		name     string
		raw      string
		wantCode string
	}{
		{"duplicate pool key", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80}},"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":10}}}}`, "duplicate_key"},
		{"schema_version null", `{"schema_version":null,"generated_at":"2026-11-26T20:30:12Z","pools":{}}`, "schema_violation"},
		{"schema_version float", `{"schema_version":1.0,"generated_at":"2026-11-26T20:30:12Z","pools":{}}`, "schema_violation"},
		{"schema_version string", `{"schema_version":"1","generated_at":"2026-11-26T20:30:12Z","pools":{}}`, "schema_violation"},
		{"schema_version 2", `{"schema_version":2,"generated_at":"2026-11-26T20:30:12Z","pools":{}}`, "schema_violation"},
		{"weekly missing remaining_percent", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{}}}}`, "schema_violation"},
		{"weekly null remaining_percent", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":null}}}}`, "schema_violation"},
		{"weekly float remaining_percent", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":12.5}}}}`, "schema_violation"},
		{"short remaining_percent > 100", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":101}}}}`, "schema_violation"},
		{"short remaining_percent < 0", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":-1}}}}`, "schema_violation"},
		{"short remaining_percent float", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":12.5}}}}`, "schema_violation"},
		{"short remaining_percent string", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":"80"}}}}`, "schema_violation"},
		{"short remaining_percent bool", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":true}}}}`, "schema_violation"},
		{"short applicable false with remaining_percent", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"applicable":false,"remaining_percent":50}}}}`, "schema_violation"},
		{"short applicable false with null window", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"applicable":false,"window":null}}}}`, "schema_violation"},
		{"short non-object scalar", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":100}}}`, "schema_violation"},
		{"ok status null measured_at", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"status":"ok","measured_at":null,"weekly":{"remaining_percent":80}}}}`, "schema_violation"},
		{"ok status null weekly", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"a":{"status":"ok","measured_at":"2026-11-26T20:30:10Z","weekly":null}}}`, "schema_violation"},
		{"whitespace pool key", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{" a":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80}}}}`, "schema_violation"},
	}
	for _, tc := range badV1 {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseUsageJSONWithFormat([]byte(tc.raw), FormatV1); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			} else if got := ParseErrorCode(err); got != tc.wantCode {
				t.Errorf("error code = %q, want %q (err=%v)", got, tc.wantCode, err)
			}
		})
	}
}

func TestEvaluateGateV1RulesPrioritiesAndItemsABD(t *testing.T) {
	now := time.Date(2026, 11, 26, 20, 35, 0, 0, time.UTC)
	genAt := now.Add(-2 * time.Minute)
	poolsCfg := map[string]config.PoolConfig{
		"demo-pool":       {},
		"demo-alt":        {},
		"weekly-only":     {ShortWindow: boolPtr(false)},
		"demo-unmeasured": {Unmeasured: true},
	}

	opts := EvalOptions{
		Now:             now,
		StaleAfter:      45 * time.Minute,
		Pools:           poolsCfg,
		Format:          FormatV1,
		CheckPoolConfig: true,
	}

	t.Run("generated_at future skew blocks entire file including healthy sibling", func(t *testing.T) {
		snap := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: now.Add(6 * time.Minute),
			Pools: map[string]PoolSnapshot{
				"demo-pool": {WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(60), MeasuredAt: now},
				"demo-alt":  {WeeklyRemainingPercent: 90, ShortRemainingPercent: intPtr(90), MeasuredAt: now},
			},
		}
		ev := EvaluateGate("demo-alt", nil, snap, opts)
		if ev.Decision != DecisionUnknown || ev.Reason != ReasonSnapshotError || !strings.Contains(ev.Detail, ReasonTimestampFuture) || !ShouldHoldOnEnforce(ev) {
			t.Fatalf("unexpected eval: %+v", ev)
		}
	})

	t.Run("per-pool measured_at anomaly is localized and 4a timestamp_future beats 4b timestamp_inconsistent (Item D)", func(t *testing.T) {
		snap := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: now,
			Pools: map[string]PoolSnapshot{
				// measured_at = now+6m violates BOTH > now+5m (4a) AND > generated_at+60s (4b).
				"demo-pool": {WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(60), MeasuredAt: now.Add(6 * time.Minute)},
				"demo-alt":  {WeeklyRemainingPercent: 90, ShortRemainingPercent: intPtr(90), MeasuredAt: now.Add(-1 * time.Minute)},
			},
		}
		evSingle := EvaluateGate("demo-pool", nil, snap, opts)
		if evSingle.Decision != DecisionUnknown || evSingle.Reason != ReasonTimestampFuture || !ShouldHoldOnEnforce(evSingle) {
			t.Fatalf("expected localized timestamp_future (4a > 4b), got: %+v", evSingle)
		}
		// Healthy sibling pool B is unaffected.
		evAlt := EvaluateGate("demo-pool", []string{"demo-alt"}, snap, opts)
		if evAlt.Decision != DecisionWouldPass || evAlt.SelectedPool != "demo-alt" {
			t.Fatalf("healthy sibling should pass, got: %+v", evAlt)
		}
	})

	t.Run("multi-candidate unknown aggregation picks lowest rank (collector_error rank 5 over pool_stale rank 6)", func(t *testing.T) {
		snap := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool": {Status: PoolEntryStatusOK, WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(60), MeasuredAt: now.Add(-60 * time.Minute)},       // rank 6 pool_stale
				"demo-alt":  {Status: PoolEntryStatusError, Error: "probe_timeout", WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(60), MeasuredAt: genAt}, // rank 5 collector_error
			},
		}
		ev := EvaluateGate("demo-pool", []string{"demo-alt"}, snap, opts)
		if ev.Decision != DecisionUnknown || ev.Reason != ReasonCollectorError || ev.PoolError != "probe_timeout" || !ShouldHoldOnEnforce(ev) {
			t.Fatalf("expected primary reason collector_error (rank 5 < rank 6), got: %+v", ev)
		}
	})

	t.Run("short window missing: weekly>0 holds or picks healthy alt; weekly==0 is exhausted and allows unmeasured detour", func(t *testing.T) {
		snapPos := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool": {WeeklyRemainingPercent: 80, ShortRemainingPercent: nil, MeasuredAt: genAt},
				"demo-alt":  {WeeklyRemainingPercent: 70, ShortRemainingPercent: intPtr(50), MeasuredAt: genAt},
			},
		}
		evHold := EvaluateGate("demo-pool", nil, snapPos, opts)
		if evHold.Decision != DecisionUnknown || evHold.Reason != ReasonShortWindowMissing || !ShouldHoldOnEnforce(evHold) {
			t.Fatalf("weekly>0 + short missing single: %+v", evHold)
		}
		evAlt := EvaluateGate("demo-pool", []string{"demo-alt"}, snapPos, opts)
		if evAlt.Decision != DecisionWouldPass || evAlt.SelectedPool != "demo-alt" {
			t.Fatalf("weekly>0 + short missing with healthy alt: %+v", evAlt)
		}

		snapZero := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool": {WeeklyRemainingPercent: 0, ShortRemainingPercent: nil, MeasuredAt: genAt},
			},
		}
		evZero := EvaluateGate("demo-pool", nil, snapZero, opts)
		if evZero.Decision != DecisionWouldHold || evZero.BlockedBy != BlockedByWeekly {
			t.Fatalf("weekly==0 + short missing should be exhausted:weekly, got %+v", evZero)
		}
		evZeroDetour := EvaluateGate("demo-pool", []string{"demo-unmeasured"}, snapZero, opts)
		if evZeroDetour.Decision != DecisionWouldPass || evZeroDetour.SelectedPool != "demo-unmeasured" || !evZeroDetour.Bypassed {
			t.Fatalf("weekly==0 + short missing + unmeasured alt should detour, got %+v", evZeroDetour)
		}
	})

	t.Run("Decision 6: exhausted + short_window_missing + unmeasured alt holds without detour; all exhausted detours", func(t *testing.T) {
		snapMixed := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool": {WeeklyRemainingPercent: 0, ShortRemainingPercent: intPtr(50), MeasuredAt: genAt}, // exhausted
				"demo-alt":  {WeeklyRemainingPercent: 80, ShortRemainingPercent: nil, MeasuredAt: genAt},       // short_window_missing
			},
		}
		ev := EvaluateGate("demo-pool", []string{"demo-alt", "demo-unmeasured"}, snapMixed, opts)
		if ev.Decision != DecisionUnknown || ev.Reason != ReasonShortWindowMissing || ev.Bypassed || !ShouldHoldOnEnforce(ev) {
			t.Fatalf("mixed exhausted + unknown + unmeasured must NOT detour, got %+v", ev)
		}

		snapAllExh := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool": {WeeklyRemainingPercent: 0, ShortRemainingPercent: intPtr(50), MeasuredAt: genAt},
				"demo-alt":  {WeeklyRemainingPercent: 50, ShortRemainingPercent: intPtr(0), MeasuredAt: genAt},
			},
		}
		evDetour := EvaluateGate("demo-pool", []string{"demo-alt", "demo-unmeasured"}, snapAllExh, opts)
		if evDetour.Decision != DecisionWouldPass || evDetour.SelectedPool != "demo-unmeasured" || !evDetour.Bypassed {
			t.Fatalf("all measured exhausted should detour to demo-unmeasured, got %+v", evDetour)
		}
	})

	t.Run("short_window authority in fleet.yaml", func(t *testing.T) {
		snap := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool":   {WeeklyRemainingPercent: 80, ShortApplicable: boolPtr(false), MeasuredAt: genAt},
				"weekly-only": {WeeklyRemainingPercent: 80, ShortApplicable: boolPtr(false), MeasuredAt: genAt},
			},
		}
		evMismatch := EvaluateGate("demo-pool", nil, snap, opts)
		if evMismatch.Decision != DecisionUnknown || evMismatch.Reason != ReasonShortWindowMismatch || !ShouldHoldOnEnforce(evMismatch) {
			t.Fatalf("short_window_mismatch expected, got %+v", evMismatch)
		}
		evExempt := EvaluateGate("weekly-only", nil, snap, opts)
		if evExempt.Decision != DecisionWouldPass || evExempt.SelectedPool != "weekly-only" {
			t.Fatalf("weekly-only should pass, got %+v", evExempt)
		}
	})

	t.Run("Step 1 undefined pool runs before bypass and snapshot error (Item B)", func(t *testing.T) {
		// Unmeasured primary + undefined alt -> pool_not_configured (NOT bypass!).
		ev1 := EvaluateGate("demo-unmeasured", []string{"typo-pool"}, nil, opts)
		if ev1.Decision != DecisionUnknown || ev1.Reason != ReasonPoolNotConfigured || ev1.Bypassed {
			t.Fatalf("unmeasured + undefined alt should yield pool_not_configured, got %+v", ev1)
		}
		// Measured primary + undefined alt + nil (corrupt/missing) snapshot -> pool_not_configured (NOT snapshot_error!).
		ev2 := EvaluateGate("demo-pool", []string{"typo-pool"}, nil, opts)
		if ev2.Decision != DecisionUnknown || ev2.Reason != ReasonPoolNotConfigured {
			t.Fatalf("measured + undefined alt + nil snap should yield pool_not_configured, got %+v", ev2)
		}
		// Zero measured candidates + all defined unmeasured alts -> bypass pass (§4.2 ②-b).
		ev3 := EvaluateGate("", []string{"demo-unmeasured"}, nil, opts)
		if ev3.Decision != DecisionWouldPass || ev3.SelectedPool != "demo-unmeasured" || !ev3.Bypassed {
			t.Fatalf("empty primary + unmeasured alt only should bypass, got %+v", ev3)
		}
	})

	t.Run("v1 weekly reset ordering ignores past and approx resets (§3.5)", func(t *testing.T) {
		past := now.Add(-1 * time.Hour)
		soonApprox := now.Add(2 * time.Hour)
		realFuture := now.Add(24 * time.Hour)
		snap := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool":   {WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(80), WeeklyResetAt: &past, MeasuredAt: genAt},
				"demo-alt":    {WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(80), WeeklyResetAt: &realFuture, MeasuredAt: genAt},
				"weekly-only": {WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(80), WeeklyResetAt: &soonApprox, WeeklyResetAtApprox: true, MeasuredAt: genAt},
			},
		}
		evV1 := EvaluateGate("demo-pool", []string{"weekly-only", "demo-alt"}, snap, opts)
		if evV1.SelectedPool != "demo-alt" {
			t.Fatalf("v1 should prefer realFuture demo-alt over past and approx, got %q", evV1.SelectedPool)
		}
		// Legacy keeps old resetBefore (past wins) and CompareLegacyWithV1 surfaces the diff.
		legacyOpts := opts
		legacyOpts.Format = FormatLegacy
		legacyOpts.CheckPoolConfig = false
		evLeg := EvaluateGate("demo-pool", []string{"demo-alt"}, snap, legacyOpts)
		if evLeg.SelectedPool != "demo-pool" {
			t.Fatalf("legacy should keep past resetBefore selecting demo-pool, got %q", evLeg.SelectedPool)
		}
		diffs := CompareLegacyWithV1("demo-pool", []string{"demo-alt"}, snap, legacyOpts, evLeg)
		if len(diffs) == 0 || !strings.Contains(strings.Join(diffs, ";"), "selected_pool_diff") {
			t.Errorf("expected selected_pool_diff in legacy diffs, got %v", diffs)
		}
	})

	t.Run("HeldRelease config-change rules (Item B & §4.2.C)", func(t *testing.T) {
		relOpts := opts
		relOpts.HeldRelease = true
		snap := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool": {WeeklyRemainingPercent: 80, ShortRemainingPercent: intPtr(80), MeasuredAt: genAt},
			},
		}
		// Primary changed to unmeasured + alt deleted -> bypass release to primary with UndefinedPools recorded!
		evUnm := EvaluateGate("demo-unmeasured", []string{"deleted-alt"}, snap, relOpts)
		if evUnm.Decision != DecisionWouldPass || evUnm.SelectedPool != "demo-unmeasured" || !evUnm.Bypassed || len(evUnm.UndefinedPools) != 1 {
			t.Fatalf("held primary unmeasured + deleted alt should bypass with warning list, got %+v", evUnm)
		}
		// All candidates deleted -> pool_not_configured.
		evAllDel := EvaluateGate("deleted-a", []string{"deleted-b"}, snap, relOpts)
		if evAllDel.Decision != DecisionUnknown || evAllDel.Reason != ReasonPoolNotConfigured {
			t.Fatalf("all deleted held candidates should yield pool_not_configured, got %+v", evAllDel)
		}
		// Partial deletion with healthy remaining candidate -> release to healthy candidate.
		evPartOK := EvaluateGate("deleted-a", []string{"demo-pool"}, snap, relOpts)
		if evPartOK.Decision != DecisionWouldPass || evPartOK.SelectedPool != "demo-pool" || len(evPartOK.UndefinedPools) != 1 {
			t.Fatalf("partial deletion with healthy remaining should release, got %+v", evPartOK)
		}
		// Partial deletion with exhausted remaining + unmeasured alt -> deleted unknown blocks detour!
		snapExh := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: genAt,
			Pools: map[string]PoolSnapshot{
				"demo-pool": {WeeklyRemainingPercent: 0, ShortRemainingPercent: intPtr(80), MeasuredAt: genAt},
			},
		}
		evPartBlock := EvaluateGate("deleted-a", []string{"demo-pool", "demo-unmeasured"}, snapExh, relOpts)
		if evPartBlock.Decision != DecisionUnknown || evPartBlock.Reason != ReasonPoolNotConfigured || evPartBlock.Bypassed {
			t.Fatalf("partial deletion with no healthy measured must not detour to unmeasured, got %+v", evPartBlock)
		}
	})
}

func TestValidateUsageFileModesAndItemsCD(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)

	writeFile := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
		return p
	}

	cfg := &config.Config{
		InstanceID: "val-test",
		Agents: map[string]config.AgentConfig{
			"claude": {Launch: "claude -p"},
			"codex":  {Launch: "codex exec"},
		},
		Pools: map[string]config.PoolConfig{
			"demo-pool": {AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
			"demo-alt":  {},
		},
		Quota: config.QuotaConfig{
			UsageFormat: config.UsageFormatV1,
			StaleAfter:  "45m",
		},
	}

	// 1. Partial failure (status=error + healthy sibling): normal=exit 2 (even --ignore-stale), --check-deploy=exit 0 (degraded).
	partialPath := writeFile("partial.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:55:00Z",
		"pools": {
			"demo-pool": {"status":"error","error":"probe_timeout","measured_at":"2026-11-26T20:50:00Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}},
			"demo-alt":  {"status":"ok","measured_at":"2026-11-26T20:54:50Z","weekly":{"remaining_percent":90},"short":{"remaining_percent":80}}
		}
	}`)
	rNorm := ValidateUsageFile(ValidateOptions{File: partialPath, Config: cfg, Format: FormatV1, Now: now})
	if rNorm.ExitCode != 2 || !rNorm.Degraded || !rNorm.Deployable {
		t.Errorf("partial normal = exit %d degraded=%t deployable=%t, want 2/true/true", rNorm.ExitCode, rNorm.Degraded, rNorm.Deployable)
	}
	rIgn := ValidateUsageFile(ValidateOptions{File: partialPath, Config: cfg, Format: FormatV1, IgnoreStale: true, Now: now})
	if rIgn.ExitCode != 2 {
		t.Errorf("partial --ignore-stale = exit %d, want 2", rIgn.ExitCode)
	}
	rDeploy := ValidateUsageFile(ValidateOptions{File: partialPath, Config: cfg, Format: FormatV1, CheckDeploy: true, Now: now})
	if rDeploy.ExitCode != 0 || !rDeploy.Degraded || !rDeploy.Deployable {
		t.Errorf("partial --check-deploy = exit %d degraded=%t, want 0/true", rDeploy.ExitCode, rDeploy.Degraded)
	}

	// 2. Item D: snapshot_stale + per-pool timestamp_inconsistent -> exit 1 in normal, --ignore-stale, AND --check-deploy!
	staleAndInconsistent := writeFile("stale_inconsistent.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T19:00:00Z",
		"pools": {
			"demo-pool": {"status":"ok","measured_at":"2026-11-26T19:05:00Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}},
			"demo-alt":  {"status":"ok","measured_at":"2026-11-26T18:59:50Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}}
		}
	}`)
	for _, tc := range []struct {
		name string
		opts ValidateOptions
	}{
		{"normal", ValidateOptions{File: staleAndInconsistent, Format: FormatV1, Now: now}},
		{"ignore-stale", ValidateOptions{File: staleAndInconsistent, Format: FormatV1, IgnoreStale: true, Now: now}},
		{"check-deploy", ValidateOptions{File: staleAndInconsistent, Format: FormatV1, CheckDeploy: true, Now: now}},
	} {
		r := ValidateUsageFile(tc.opts)
		if r.ExitCode != 1 {
			t.Errorf("Item D (%s): exit=%d, want 1; diags=%+v", tc.name, r.ExitCode, r.Diagnostics)
		}
	}

	// 3. snapshot_stale + missing configured pool -> exit 1 (exit 1 > exit 2).
	staleMissingPool := writeFile("stale_missing.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T19:00:00Z",
		"pools": {
			"demo-pool": {"status":"ok","measured_at":"2026-11-26T18:59:50Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}}
		}
	}`)
	if r := ValidateUsageFile(ValidateOptions{File: staleMissingPool, Config: cfg, Format: FormatV1, Now: now}); r.ExitCode != 1 {
		t.Errorf("stale + pool_not_found: exit=%d, want 1", r.ExitCode)
	}

	// 4. Weekly 0 + short missing -> exit 0 (info only). Without --config, applicable=false -> exit 0 (info unverified).
	weeklyZeroPath := writeFile("weekly_zero.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:55:00Z",
		"pools": {
			"demo-pool": {"status":"ok","measured_at":"2026-11-26T20:54:50Z","weekly":{"remaining_percent":0},"short":{}},
			"demo-alt":  {"status":"ok","measured_at":"2026-11-26T20:54:50Z","weekly":{"remaining_percent":80},"short":{"applicable":false}}
		}
	}`)
	if r := ValidateUsageFile(ValidateOptions{File: weeklyZeroPath, Format: FormatV1, Now: now}); r.ExitCode != 0 {
		t.Errorf("weekly 0 + applicable=false without --config: exit=%d, want 0; diags=%+v", r.ExitCode, r.Diagnostics)
	}
	if r := ValidateUsageFile(ValidateOptions{File: weeklyZeroPath, Config: cfg, Format: FormatV1, Now: now}); r.ExitCode != 1 {
		t.Errorf("applicable=false with --config (short_window=true): exit=%d, want 1 (short_window_mismatch)", r.ExitCode)
	}

	// 5. Item C: --reject-older-than (older rejected, equal+same SHA256 ok, equal+diff SHA256 conflict, future-clock existing skipped, stale/error existing still protects).
	existingPath := writeFile("existing.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:55:00Z",
		"pools": {
			"demo-pool": {"status":"ok","measured_at":"2026-11-26T20:54:50Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}}
		}
	}`)
	olderPath := writeFile("older.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:50:00Z",
		"pools": {
			"demo-pool": {"status":"ok","measured_at":"2026-11-26T20:49:50Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}}
		}
	}`)
	sameTimeDiffContent := writeFile("same_time_diff.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:55:00Z",
		"pools": {
			"demo-pool": {"status":"ok","measured_at":"2026-11-26T20:54:50Z","weekly":{"remaining_percent":10},"short":null}
		}
	}`)
	futureExisting := writeFile("future_existing.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T22:00:00Z",
		"pools": {
			"demo-pool": {"status":"ok","measured_at":"2026-11-26T20:54:50Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}}
		}
	}`)
	staleExisting := writeFile("stale_existing.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T19:50:00Z",
		"pools": {
			"demo-pool": {"status":"error","error":"probe_timeout","measured_at":"2026-11-26T19:49:00Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}}
		}
	}`)
	evenOlderPath := writeFile("even_older.json", `{
		"schema_version": 1,
		"generated_at": "2026-11-26T19:40:00Z",
		"pools": {
			"demo-pool": {"status":"ok","measured_at":"2026-11-26T19:39:50Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":60}}
		}
	}`)

	if r := ValidateUsageFile(ValidateOptions{File: olderPath, Format: FormatV1, CheckDeploy: true, RejectOlderThan: existingPath, Now: now}); r.ExitCode != 1 {
		t.Errorf("older generation: exit=%d, want 1", r.ExitCode)
	}
	if r := ValidateUsageFile(ValidateOptions{File: existingPath, Format: FormatV1, CheckDeploy: true, RejectOlderThan: existingPath, Now: now}); r.ExitCode != 0 {
		t.Errorf("equal timestamp + identical SHA256: exit=%d, want 0", r.ExitCode)
	}
	if r := ValidateUsageFile(ValidateOptions{File: sameTimeDiffContent, Format: FormatV1, CheckDeploy: true, RejectOlderThan: existingPath, Now: now}); r.ExitCode != 1 {
		t.Errorf("Item C equal timestamp + different content: exit=%d, want 1 (generation_conflict); diags=%+v", r.ExitCode, r.Diagnostics)
	}
	if r := ValidateUsageFile(ValidateOptions{File: existingPath, Format: FormatV1, CheckDeploy: true, RejectOlderThan: futureExisting, Now: now}); r.ExitCode != 0 {
		t.Errorf("Item C clock recovery over future-skewed existing: exit=%d, want 0; diags=%+v", r.ExitCode, r.Diagnostics)
	}
	if r := ValidateUsageFile(ValidateOptions{File: evenOlderPath, Format: FormatV1, CheckDeploy: true, RejectOlderThan: staleExisting, Now: now}); r.ExitCode != 1 {
		t.Errorf("Item C stale/error existing must still reject older generation: exit=%d, want 1", r.ExitCode)
	}
}

func TestSanitizeCollectorErrorAndEndToEnd(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", ""},
		{"whitespace only", "  \t\n ", ""},
		{"known probe_timeout", "probe_timeout", "probe_timeout"},
		{"known probe_auth_expired", "probe_auth_expired", "probe_auth_expired"},
		{"known probe_parse_failed", "probe_parse_failed", "probe_parse_failed"},
		{"known sample_probe_error", "sample_probe_error", "sample_probe_error"},
		{"single-line dummy api key", "sk-proj-DummySecretToken1234567890", RedactedCollectorError},
		{"single-line dummy pat", "ghp_1234567890abcdef1234567890abcdef", RedactedCollectorError},
		{"single-line unknown code", "provider.api:http-503", RedactedCollectorError},
		{"single-line padded known code", " probe_timeout ", RedactedCollectorError},
		{"single-line wrong case", "PROBE_TIMEOUT", RedactedCollectorError},
		{"newline raw upstream", "probe_timeout\nREVIEW_TEST_RAW_UPSTREAM_LINE", RedactedCollectorError},
		{"crlf credential", "probe_timeout\r\nAuthorization: Bearer sk-secret", RedactedCollectorError},
		{"single line raw upstream text", "HTTP 502 Bad Gateway: <html>raw body</html>", RedactedCollectorError},
		{"key value secret", "token=secret123", RedactedCollectorError},
		{"ansi escape", "\x1b[31mprobe_timeout\x1b[0m", RedactedCollectorError},
		{"oversized", strings.Repeat("a", 128), RedactedCollectorError},
		{"already redacted idempotent", RedactedCollectorError, RedactedCollectorError},
	}
	for _, tc := range cases {
		if got := SanitizeCollectorError(tc.raw); got != tc.want {
			t.Errorf("%s: SanitizeCollectorError(%q) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
	}

	dir := t.TempDir()
	now := time.Date(2026, 11, 26, 21, 0, 0, 0, time.UTC)
	const dummySingleLineCred = "sk-proj-DummySecretToken1234567890"
	rawJSON := `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:55:00Z",
		"pools": {
			"demo-pool": {
				"status": "error",
				"error": "probe_timeout\nREVIEW_TEST_RAW_UPSTREAM_LINE",
				"measured_at": "2026-11-26T20:54:00Z",
				"weekly": {"remaining_percent": 80},
				"short": {"remaining_percent": 60}
			},
			"raw-single": {
				"status": "error",
				"error": "HTTP 502 Bad Gateway: Bearer sk-raw-upstream-secret",
				"measured_at": "2026-11-26T20:54:00Z",
				"weekly": {"remaining_percent": 80},
				"short": {"remaining_percent": 60}
			},
			"cred-single": {
				"status": "error",
				"error": "` + dummySingleLineCred + `",
				"measured_at": "2026-11-26T20:54:00Z",
				"weekly": {"remaining_percent": 80},
				"short": {"remaining_percent": 60}
			}
		}
	}`
	p := filepath.Join(dir, "raw-error.json")
	if err := os.WriteFile(p, []byte(rawJSON), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	snap, err := ParseUsageJSONWithFormat([]byte(rawJSON), FormatV1)
	if err != nil {
		t.Fatalf("ParseUsageJSONWithFormat: %v", err)
	}
	for _, name := range []string{"demo-pool", "raw-single", "cred-single"} {
		if got := snap.Pools[name].Error; got != RedactedCollectorError {
			t.Errorf("parsed %s.Error = %q, want %q", name, got, RedactedCollectorError)
		}
	}

	// Gate evaluation preserves ReasonCollectorError and never leaks raw text or single-line credentials,
	// even if Snapshot was built directly in memory.
	for _, rawVal := range []string{"probe_timeout\nREVIEW_TEST_RAW_UPSTREAM_LINE", dummySingleLineCred} {
		rawSnap := &Snapshot{
			Format:      FormatV1,
			GeneratedAt: now.Add(-1 * time.Minute),
			Pools: map[string]PoolSnapshot{
				"demo-pool": {
					Status:                 PoolEntryStatusError,
					Error:                  rawVal,
					MeasuredAt:             now.Add(-2 * time.Minute),
					WeeklyRemainingPercent: 80,
					ShortRemainingPercent:  intPtr(60),
				},
			},
		}
		ev := EvaluateGate("demo-pool", nil, rawSnap, EvalOptions{Now: now, StaleAfter: 45 * time.Minute, Format: FormatV1})
		if ev.Decision != DecisionUnknown || ev.Reason != ReasonCollectorError || ev.PoolError != RedactedCollectorError || ev.Detail != RedactedCollectorError {
			t.Fatalf("EvaluateGate unsanitized collector error (%q) = %+v", rawVal, ev)
		}
		if len(ev.Pools) != 1 || ev.Pools[0].Snapshot == nil || ev.Pools[0].Snapshot.Error != RedactedCollectorError {
			t.Fatalf("EvaluateGate pool snapshot copy leaked raw error (%q): %+v", rawVal, ev.Pools)
		}
		for label, s := range map[string]string{
			"HoldReason":     FormatHoldReason(ev),
			"DecisionReason": FormatDecisionReason(ev),
			"Summary":        SummarizeEvaluation(ev),
		} {
			if strings.Contains(s, "REVIEW_TEST_RAW_UPSTREAM_LINE") || strings.Contains(s, dummySingleLineCred) || strings.Contains(s, "\n") {
				t.Errorf("%s leaked raw error (%q): %q", label, rawVal, s)
			}
			if !strings.Contains(s, RedactedCollectorError) {
				t.Errorf("%s missing %q: %q", label, RedactedCollectorError, s)
			}
		}
	}

	// ValidateUsageFile keeps collector_error and expected exit codes (normal=2, --ignore-stale=2, --check-deploy=0).
	for _, tc := range []struct {
		name     string
		opts     ValidateOptions
		wantExit int
	}{
		{"normal", ValidateOptions{File: p, Format: FormatV1, Now: now}, 2},
		{"ignore-stale", ValidateOptions{File: p, Format: FormatV1, IgnoreStale: true, Now: now}, 2},
		{"check-deploy", ValidateOptions{File: p, Format: FormatV1, CheckDeploy: true, Now: now}, 0},
	} {
		res := ValidateUsageFile(tc.opts)
		if res.ExitCode != tc.wantExit {
			t.Errorf("ValidateUsageFile(%s) exit=%d, want %d", tc.name, res.ExitCode, tc.wantExit)
		}
		for _, ps := range res.Pools {
			if strings.Contains(ps.PoolError, "REVIEW_TEST_RAW_UPSTREAM_LINE") ||
				strings.Contains(ps.PoolError, "sk-raw-upstream-secret") ||
				strings.Contains(ps.PoolError, dummySingleLineCred) ||
				strings.Contains(ps.PoolError, "\n") {
				t.Errorf("ValidateUsageFile(%s) pool %s leaked raw error: %q", tc.name, ps.Pool, ps.PoolError)
			}
			if ps.Reason != ReasonCollectorError || ps.PoolError != RedactedCollectorError {
				t.Errorf("ValidateUsageFile(%s) pool %s = reason:%q error:%q", tc.name, ps.Pool, ps.Reason, ps.PoolError)
			}
		}
		for _, d := range res.Diagnostics {
			if strings.Contains(d.Message, "REVIEW_TEST_RAW_UPSTREAM_LINE") ||
				strings.Contains(d.Message, "sk-raw-upstream-secret") ||
				strings.Contains(d.Message, dummySingleLineCred) ||
				strings.Contains(d.Message, "\n") {
				t.Errorf("ValidateUsageFile(%s) diagnostic leaked raw error: %+v", tc.name, d)
			}
		}
	}
}

func TestParseUsageJSONV1ResetTimesPreserved(t *testing.T) {
	raw := `{
		"schema_version": 1,
		"generated_at": "2026-11-26T20:30:12Z",
		"pools": {
			"claude": {
				"status": "ok",
				"measured_at": "2026-11-26T20:29:48Z",
				"weekly": { "remaining_percent": 100, "reset_at": "2026-12-03T11:00:00Z" },
				"short": { "remaining_percent": 100, "reset_at": null, "window": "5h" }
			},
			"codex": {
				"status": "error",
				"error": "probe_auth_expired",
				"measured_at": "2026-11-26T19:59:44Z",
				"weekly": { "remaining_percent": 62, "reset_at": "2026-12-01T05:54:42Z" },
				"short": { "remaining_percent": 63, "reset_at": "2026-11-26T22:54:25Z", "window": "5h" }
			},
			"agy-gemini": {
				"status": "ok",
				"measured_at": "2026-11-26T20:30:10Z",
				"weekly": { "remaining_percent": 94, "reset_at": "2026-12-03T09:29:03Z", "reset_at_approx": false },
				"short": { "remaining_percent": 79, "reset_at": "2026-11-26T23:29:03Z", "reset_at_approx": true, "window": "1h" }
			},
			"agy-3p": {
				"status": "ok",
				"measured_at": "2026-11-26T20:30:10Z",
				"weekly": { "remaining_percent": 0, "reset_at": "2026-12-02T08:24:03Z", "reset_at_approx": false },
				"short": null
			},
			"weekly-only-plan": {
				"status": "ok",
				"measured_at": "2026-11-26T20:30:11Z",
				"weekly": { "remaining_percent": 80, "reset_at": "2026-12-03T00:00:00+09:00", "reset_at_approx": true },
				"short": { "applicable": false }
			},
			"initial-err": {
				"status": "error",
				"error": "probe_timeout",
				"measured_at": null,
				"weekly": null
			}
		}
	}`

	snap, err := ParseUsageJSONWithFormat([]byte(raw), FormatV1)
	if err != nil {
		t.Fatalf("ParseUsageJSONWithFormat(v1): %v", err)
	}

	assertExact := func(label string, got *time.Time, want string) {
		t.Helper()
		if got == nil {
			t.Fatalf("%s = nil, want %s", label, want)
		}
		if gotStr := got.Format(time.RFC3339); gotStr != want {
			t.Errorf("%s = %q, want verbatim %q", label, gotStr, want)
		}
	}

	// claude: weekly present, short.reset_at explicitly null
	assertExact("claude.WeeklyResetAt", snap.Pools["claude"].WeeklyResetAt, "2026-12-03T11:00:00Z")
	if snap.Pools["claude"].ShortResetAt != nil {
		t.Errorf("claude.ShortResetAt = %v, want nil", snap.Pools["claude"].ShortResetAt)
	}
	if snap.Pools["claude"].ShortWindow != "5h" {
		t.Errorf("claude.ShortWindow = %q, want 5h", snap.Pools["claude"].ShortWindow)
	}

	// codex: status=error retains prior weekly/short reset timestamps
	assertExact("codex.WeeklyResetAt", snap.Pools["codex"].WeeklyResetAt, "2026-12-01T05:54:42Z")
	assertExact("codex.ShortResetAt", snap.Pools["codex"].ShortResetAt, "2026-11-26T22:54:25Z")

	// agy-gemini: both present + short approx & custom window
	assertExact("agy-gemini.WeeklyResetAt", snap.Pools["agy-gemini"].WeeklyResetAt, "2026-12-03T09:29:03Z")
	assertExact("agy-gemini.ShortResetAt", snap.Pools["agy-gemini"].ShortResetAt, "2026-11-26T23:29:03Z")
	if !snap.Pools["agy-gemini"].ShortResetAtApprox || snap.Pools["agy-gemini"].ShortWindow != "1h" {
		t.Errorf("agy-gemini short metadata = approx:%v window:%q", snap.Pools["agy-gemini"].ShortResetAtApprox, snap.Pools["agy-gemini"].ShortWindow)
	}

	// agy-3p: weekly present, short null
	assertExact("agy-3p.WeeklyResetAt", snap.Pools["agy-3p"].WeeklyResetAt, "2026-12-02T08:24:03Z")
	if snap.Pools["agy-3p"].ShortResetAt != nil {
		t.Errorf("agy-3p.ShortResetAt = %v, want nil", snap.Pools["agy-3p"].ShortResetAt)
	}

	// weekly-only-plan: preserves +09:00 offset and approx flag, short applicable=false
	assertExact("weekly-only-plan.WeeklyResetAt", snap.Pools["weekly-only-plan"].WeeklyResetAt, "2026-12-03T00:00:00+09:00")
	if !snap.Pools["weekly-only-plan"].WeeklyResetAtApprox {
		t.Errorf("weekly-only-plan.WeeklyResetAtApprox = false, want true")
	}
	if snap.Pools["weekly-only-plan"].ShortApplicable == nil || *snap.Pools["weekly-only-plan"].ShortApplicable || snap.Pools["weekly-only-plan"].ShortResetAt != nil {
		t.Errorf("weekly-only-plan short = applicable:%v reset:%v", snap.Pools["weekly-only-plan"].ShortApplicable, snap.Pools["weekly-only-plan"].ShortResetAt)
	}

	// initial-err: weekly null -> WeeklyAbsent=true, both reset times nil
	if !snap.Pools["initial-err"].WeeklyAbsent || snap.Pools["initial-err"].WeeklyResetAt != nil || snap.Pools["initial-err"].ShortResetAt != nil {
		t.Errorf("initial-err = %+v", snap.Pools["initial-err"])
	}

	// docs/23-usage-snapshot.md: empty string "" for reset_at is a schema violation
	for _, tc := range []struct {
		name string
		body string
	}{
		{"empty weekly.reset_at", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"p":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80,"reset_at":""}}}}`},
		{"empty short.reset_at", `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{"p":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":{"remaining_percent":50,"reset_at":""}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseUsageJSONWithFormat([]byte(tc.body), FormatV1); err == nil || ParseErrorCode(err) != "schema_violation" {
				t.Errorf("%s: err=%v (code=%s), want schema_violation", tc.name, err, ParseErrorCode(err))
			}
		})
	}
}

func TestDecodeShortWeeklyRatio(t *testing.T) {
	const pct, src = "weekly_ratio_percent", "weekly_ratio_source"
	for _, tc := range []struct {
		raw     string
		ratio   float64 // 0 means dropped or absent
		source  string
		ignored string // comma-joined keys
	}{
		{`{}`, 0, "", ""},
		{`{"weekly_ratio_percent":null,"weekly_ratio_source":null}`, 0, "", ""},
		{`{"weekly_ratio_percent":100}`, 100, "", ""},
		{`{"weekly_ratio_percent":15.5,"weekly_ratio_source":null}`, 15.5, "", ""},
		{`{"weekly_ratio_percent":10,"weekly_ratio_source":"initial"}`, 10, "initial", ""},
		{`{"weekly_ratio_source":"measured"}`, 0, "", src},
		{`{"weekly_ratio_percent":null,"weekly_ratio_source":"measured"}`, 0, "", src},
		{`{"weekly_ratio_percent":0}`, 0, "", pct},
		{`{"weekly_ratio_percent":-5}`, 0, "", pct},
		{`{"weekly_ratio_percent":100.1,"weekly_ratio_source":"measured"}`, 0, "", pct},
		{`{"weekly_ratio_percent":"16"}`, 0, "", pct},
		{`{"weekly_ratio_percent":true}`, 0, "", pct},
		{`{"weekly_ratio_percent":1e400}`, 0, "", pct},
		{`{"weekly_ratio_percent":{"v":1}}`, 0, "", pct},
		{`{"weekly_ratio_percent":10,"weekly_ratio_source":"Bad source"}`, 0, "", src},
		{`{"weekly_ratio_percent":10,"weekly_ratio_source":""}`, 0, "", src},
		{`{"weekly_ratio_percent":10,"weekly_ratio_source":42}`, 0, "", src},
		{`{"weekly_ratio_percent":0,"weekly_ratio_source":42}`, 0, "", pct + "," + src},
		{`{"applicable":false}`, 0, "", ""},
		{`{"applicable":false,"weekly_ratio_percent":null,"weekly_ratio_source":null}`, 0, "", ""},
		{`{"applicable":false,"weekly_ratio_percent":10}`, 0, "", pct},
		{`{"applicable":false,"weekly_ratio_source":"measured"}`, 0, "", src},
		{`{"applicable":false,"weekly_ratio_percent":"x","weekly_ratio_source":42}`, 0, "", pct + "," + src},
	} {
		var ps PoolSnapshot
		if err := decodeShortV1("test", json.RawMessage(tc.raw), &ps); err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		var got float64
		if ps.ShortWeeklyRatioPercent != nil {
			got = *ps.ShortWeeklyRatioPercent
		}
		if ignored := strings.Join(ps.ShortWeeklyRatioIgnored, ","); got != tc.ratio || ps.ShortWeeklyRatioSource != tc.source || ignored != tc.ignored {
			t.Errorf("%s: ratio=%v source=%q ignored=%q", tc.raw, got, ps.ShortWeeklyRatioSource, ignored)
		}
	}
	for _, key := range []string{"remaining_percent", "reset_at", "reset_at_approx", "window"} {
		var ps PoolSnapshot
		raw := `{"applicable":false,"` + key + `":null}`
		if err := decodeShortV1("test", json.RawMessage(raw), &ps); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestShortWeeklyRatioFaultIsolation(t *testing.T) {
	now := time.Date(2026, 11, 26, 20, 35, 0, 0, time.UTC)
	body := func(short string) string {
		return `{"schema_version":1,"generated_at":"2026-11-26T20:30:12Z","pools":{` +
			`"p":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":80},"short":` + short + `},` +
			`"q":{"measured_at":"2026-11-26T20:30:10Z","weekly":{"remaining_percent":70},"short":{"remaining_percent":60,"weekly_ratio_percent":16,"weekly_ratio_source":"measured"}}}}`
	}
	path := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(path, []byte(body(`{"remaining_percent":50,"weekly_ratio_percent":1e400,"weekly_ratio_source":"secretvalue"}`)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, deploy := range []bool{false, true} {
		for _, unmeasured := range []bool{false, true} {
			cfg := &config.Config{Pools: map[string]config.PoolConfig{"p": {Unmeasured: unmeasured}, "q": {}}}
			res := ValidateUsageFile(ValidateOptions{File: path, Format: FormatV1, Config: cfg, Now: now, CheckDeploy: deploy})
			found := false
			for _, d := range res.Diagnostics {
				if d.Code == "short_weekly_ratio_ignored" {
					found = d.Pool == "p" && d.Severity == SeverityWarning && !strings.Contains(d.Message, "secretvalue")
				}
			}
			if !found || res.ExitCode != 0 || res.Degraded {
				t.Errorf("deploy=%v unmeasured=%v: exit=%d degraded=%v diags=%+v", deploy, unmeasured, res.ExitCode, res.Degraded, res.Diagnostics)
			}
		}
	}
	snap, err := ParseUsageJSONV1([]byte(body(`{"remaining_percent":50,"weekly_ratio_percent":0}`)))
	if err != nil {
		t.Fatal(err)
	}
	if q := snap.Pools["q"]; q.ShortWeeklyRatioPercent == nil || *q.ShortWeeklyRatioPercent != 16 {
		t.Errorf("sibling ratio lost: %+v", q)
	}
	for _, short := range []string{
		`{"remaining_percent":101,"weekly_ratio_percent":10}`,
		`{"remaining_percent":50,"weekly_ratio_percent":10,"weekly_ratio_percent":11}`,
	} {
		if _, err := ParseUsageJSONV1([]byte(body(short))); err == nil {
			t.Errorf("accepted %s", short)
		}
	}
}

// The fixture is the exact output of examples/usage-collector/collect.py
// (asserted by its test_collect.py), covering first-failure and error codes.
func TestCollectorSampleFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/collector_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := ParseUsageJSONV1(data)
	if err != nil {
		t.Fatal(err)
	}
	if p := snap.Pools["claude"]; p.ShortWeeklyRatioPercent == nil || p.ShortWeeklyRatioSource != "initial" || len(p.ShortWeeklyRatioIgnored) != 0 {
		t.Errorf("claude ratio: %+v", p)
	}
	if p := snap.Pools["codex"]; p.Status != PoolEntryStatusError || p.Error != "probe_timeout" || !p.WeeklyAbsent || !p.MeasuredAt.IsZero() {
		t.Errorf("codex first failure: %+v", p)
	}
	for _, key := range []string{`"measured_at": null,`, `"weekly": null,`} {
		broken := strings.Replace(string(data), key, "", 1)
		if _, err := ParseUsageJSONV1([]byte(broken)); broken == string(data) || ParseErrorCode(err) != "schema_violation" {
			t.Errorf("without %s: err=%v", key, err)
		}
	}
	for _, code := range []string{"probe_timeout", "probe_command_failed", "probe_invalid_output", "probe_parse_failed", "probe_missing_pool", "probe_invalid_timestamp", "probe_failed"} {
		if got := SanitizeCollectorError(code); got != code {
			t.Errorf("%s redacted to %s", code, got)
		}
	}
}
