package quota

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestHistorySnapshotRoundTripKeepsDecisions(t *testing.T) {
	v1 := `{"schema_version":1,"generated_at":"2026-11-26T20:30:12+09:00",
		"collector":{"name":"c","host":"secret-host"},
		"pools":{
		 "a":{"measured_at":"2026-11-26T20:30:10+09:00","weekly":{"remaining_percent":0,"reset_at":"2026-12-03T00:00:00Z","reset_at_approx":true},"short":{"remaining_percent":60,"reset_at":"2026-11-27T01:30:00Z","window":"5h","weekly_ratio_percent":12.5,"weekly_ratio_source":"observed"}},
		 "b":{"measured_at":"2026-11-26T20:30:10+09:00","weekly":{"remaining_percent":50},"short":{"remaining_percent":null}},
		 "c":{"measured_at":"2026-11-26T20:30:10+09:00","weekly":{"remaining_percent":90},"short":{"applicable":false}},
		 "d":{"status":"error","error":"probe_timeout","measured_at":null,"weekly":null}}}`
	legacy := `{"updatedAt":"2026-11-26T20:30:00+09:00","services":{
		"claude":{"remainingPercent":0,"resetAt":"2026-12-03T00:00:00+09:00","subText":"5h 40%","subResetAt":"2026-11-27T01:00:00+09:00","stale":true,"fetchedAt":"2026-11-26T20:29:00+09:00"},
		"codex":{"remainingPercent":70,"subText":""}}}`
	for format, raw := range map[string]string{FormatV1: v1, FormatLegacy: legacy} {
		orig, err := ParseUsageJSONWithFormat([]byte(raw), format)
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		data, err := EncodeHistorySnapshot(orig)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "secret-host") || strings.Contains(string(data), "collector") {
			t.Errorf("%s: collector stored: %s", format, data)
		}
		got, err := DecodeHistorySnapshot(data)
		if err != nil {
			t.Fatal(err)
		}
		again, _ := EncodeHistorySnapshot(got)
		if string(again) != string(data) {
			t.Errorf("%s: encoding is not stable:\n%s\n%s", format, data, again)
		}

		now := time.Date(2026, 11, 26, 11, 40, 0, 0, time.UTC)
		pools := map[string]config.PoolConfig{}
		for name := range orig.Pools {
			pools[name] = config.PoolConfig{}
		}
		opts := EvalOptions{Now: now, StaleAfter: time.Hour, Pools: pools, Format: format}
		var before, after []PoolEvaluation
		for name := range orig.Pools {
			a, b := EvaluatePool(name, orig, opts), EvaluatePool(name, got, opts)
			// The evaluation embeds the pool snapshot; compare the verdict separately.
			a.Snapshot, b.Snapshot = nil, nil
			if !reflect.DeepEqual(a, b) {
				t.Errorf("%s: EvaluatePool(%s) = %+v, want %+v", format, name, b, a)
			}
			ga, gb := EvaluateGate(name, nil, orig, opts), EvaluateGate(name, nil, got, opts)
			if ga.Decision != gb.Decision || ga.BlockedBy != gb.BlockedBy || ga.Reason != gb.Reason || ga.SelectedPool != gb.SelectedPool {
				t.Errorf("%s: EvaluateGate(%s) = %+v, want %+v", format, name, gb, ga)
			}
			before = append(before, EvaluatePool(name, orig, opts))
			after = append(after, EvaluatePool(name, got, opts))
		}
		pace := config.PaceConfig{Mode: "shadow"}
		a, b := RankHealthy(before, opts, pace, nil), RankHealthy(after, opts, pace, nil)
		if a.Index != b.Index {
			t.Errorf("%s: RankHealthy index %d, want %d", format, b.Index, a.Index)
		}
	}
}

// Every PoolSnapshot field except the diagnostic-only ratio list has to survive storage.
func TestHistorySnapshotCoversEveryPoolField(t *testing.T) {
	var p PoolSnapshot
	v := reflect.ValueOf(&p).Elem()
	at := time.Date(2026, 11, 1, 2, 3, 4, 5, time.UTC)
	for i := range v.NumField() {
		f := v.Field(i)
		switch f.Interface().(type) {
		case string:
			f.SetString("probe_timeout")
		case bool:
			f.SetBool(true)
		case int:
			f.SetInt(7)
		case time.Time:
			f.Set(reflect.ValueOf(at))
		case *time.Time:
			f.Set(reflect.ValueOf(&at))
		case *bool:
			b := true
			f.Set(reflect.ValueOf(&b))
		case *int:
			n := 3
			f.Set(reflect.ValueOf(&n))
		case *float64:
			n := 1.5
			f.Set(reflect.ValueOf(&n))
		case []string:
		default:
			t.Fatalf("unhandled field %s: add it to the history DTO and to this test", v.Type().Field(i).Name)
		}
	}
	data, err := EncodeHistorySnapshot(&Snapshot{Pools: map[string]PoolSnapshot{"p": p}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeHistorySnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Pools["p"], p) {
		t.Errorf("round trip = %+v, want %+v", got.Pools["p"], p)
	}
}

func TestHistorySnapshotWeeklyAbsentAndErrorText(t *testing.T) {
	data, err := EncodeHistorySnapshot(&Snapshot{Pools: map[string]PoolSnapshot{
		"p": {Status: PoolEntryStatusError, WeeklyAbsent: true, Error: "token sk-secret"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeHistorySnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Pools["p"].WeeklyAbsent || got.Pools["p"].Error != RedactedCollectorError || strings.Contains(string(data), "sk-secret") {
		t.Errorf("stored %s", data)
	}
}
