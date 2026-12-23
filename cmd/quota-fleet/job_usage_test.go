package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func ptrF(v float64) *float64 { return &v }
func ptrS(v string) *string   { return &v }

func TestPrintJobDetailsUsageMeasurement(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)

	t.Run("ok integer_percent with 0% delta note", func(t *testing.T) {
		j := &store.Job{
			ID:        42,
			RequestID: "req-1",
			Title:     "job",
			Status:    store.StatusDone,
			CreatedAt: t0,
			UpdatedAt: t0.Add(10 * time.Second),
			UsageStart: &store.UsageMeasurement{
				Pool:               "claude",
				Status:             "ok",
				MeasuredAt:         t0,
				WeeklyRemainingPct: ptrF(94),
				ShortRemainingPct:  ptrF(62),
				ResetAt:            ptrS("2026-12-17T11:00:00Z"),
				ShortResetAt:       ptrS("2026-12-13T05:20:00Z"),
				AccountFP:          ptrS("fp1"),
				Granularity:        "integer_percent",
			},
			UsageEnd: &store.UsageMeasurement{
				Pool:               "claude",
				Status:             "ok",
				MeasuredAt:         t0.Add(10 * time.Second),
				WeeklyRemainingPct: ptrF(94),
				ShortRemainingPct:  ptrF(61),
				ResetAt:            ptrS("2026-12-17T11:00:00Z"),
				ShortResetAt:       ptrS("2026-12-13T05:20:00Z"),
				AccountFP:          ptrS("fp1"),
				Granularity:        "integer_percent",
			},
		}
		var buf bytes.Buffer
		printJobDetails(&buf, j)
		out := buf.String()
		for _, want := range []string{
			"usage_start: pool=claude status=ok",
			"usage_end:   pool=claude status=ok",
			"usage_delta: weekly_used=0% short_used=1%",
			"1% integer granularity",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("running job with usage_start only", func(t *testing.T) {
		j := &store.Job{
			ID:        43,
			RequestID: "req-2",
			Title:     "running",
			Status:    store.StatusClaimed,
			CreatedAt: t0,
			UpdatedAt: t0,
			UsageStart: &store.UsageMeasurement{
				Pool:       "agy-gemini",
				Status:     "ok",
				MeasuredAt: t0,
			},
		}
		var buf bytes.Buffer
		printJobDetails(&buf, j)
		if !strings.Contains(buf.String(), "usage_end:   pending (running; end measurement not yet recorded)") {
			t.Fatalf("unexpected output:\n%s", buf.String())
		}
	})

	t.Run("cancelled job with usage_start only", func(t *testing.T) {
		j := &store.Job{
			ID:        44,
			RequestID: "req-3",
			Title:     "cancelled",
			Status:    store.StatusCancelled,
			CreatedAt: t0,
			UpdatedAt: t0,
			UsageStart: &store.UsageMeasurement{
				Pool:       "agy-gemini",
				Status:     "ok",
				MeasuredAt: t0,
			},
		}
		var buf bytes.Buffer
		printJobDetails(&buf, j)
		if !strings.Contains(buf.String(), "usage_end:   none (no end measurement: cancelled, interrupted, or plugin removed)") {
			t.Fatalf("unexpected output:\n%s", buf.String())
		}
	})
}

func TestPrintUsageUnchangedAndOverlap(t *testing.T) {
	zero, one := 0.0, 1.0
	line := formatUsageDeltaLine(&store.UsageDelta{WeeklyUsedPct: &zero, ShortUsedPct: &one, WeeklyUnchanged: true})
	for _, want := range []string{"weekly_used=0% short_used=1%", "weekly_unchanged=true"} {
		if !strings.Contains(line, want) {
			t.Errorf("line missing %q: %s", want, line)
		}
	}
	var buf bytes.Buffer
	printUsageOverlap(&buf, &store.UsageOverlap{Overlapped: true, JobIDs: []int64{2981, 2984}, JobCount: 2})
	if got := buf.String(); got != "usage_overlap: #2981, #2984\n" {
		t.Errorf("got %q", got)
	}
}
