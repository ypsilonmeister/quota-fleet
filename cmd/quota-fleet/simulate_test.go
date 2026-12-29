package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/simulate"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestSimulateCLIEndToEndTextAndJSON(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "fleet.yaml")
	dbPath := filepath.Join(dir, "fleet.db")
	cfgYAML := `
instance_id: sim-cli-test
state_dir: ` + dir + `
limits:
  max_claimed: 2
  attempts_cap: 3
quota:
  gate_mode: enforce
  usage_format: v1
  usage_file: ` + filepath.Join(dir, "usage.json") + `
  stale_after: 45m
  gate_check_interval: 1m
selector:
  mode: off
pools:
  codex:
    applies_to:
      - agent: codex
  claude:
    applies_to:
      - agent: claude
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, dbPath, store.Options{InstanceID: "sim-cli-test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InitInstanceID(ctx, "sim-cli-test"); err != nil {
		t.Fatal(err)
	}

	from := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	to := from.Add(10 * time.Minute)
	wReset := from.Add(72 * time.Hour)
	sReset := from.Add(4 * time.Hour)
	zero := 0
	eighty := 80
	snapBytes, err := quota.EncodeHistorySnapshot(&quota.Snapshot{
		Format:        quota.FormatV1,
		SchemaVersion: 1,
		GeneratedAt:   from,
		MeasuredAt:    from,
		Pools: map[string]quota.PoolSnapshot{
			"codex":  {Status: "ok", WeeklyRemainingPercent: 0, WeeklyResetAt: &wReset, ShortRemainingPercent: &zero, ShortResetAt: &sReset, MeasuredAt: from},
			"claude": {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset, ShortRemainingPercent: &eighty, ShortResetAt: &sReset, MeasuredAt: from},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	obsID, err := st.InsertUsageObservation(ctx, store.UsageObservation{
		At:           from,
		PollSeconds:  60,
		Format:       quota.FormatV1,
		Status:       store.UsageHistoryOK,
		ContentHash:  "h1",
		SnapshotJSON: string(snapBytes),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExtendUsageObservation(ctx, obsID, to.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	h, _, err := st.HoldJob(ctx, store.HoldJobParams{
		RequestID: "req-1",
		Pool:      "codex",
		Payload: store.CreateJobParams{
			RequestID:        "req-1",
			Title:            "secret task title",
			Agent:            "codex",
			Model:            "gpt-6.2-sol",
			Pool:             "codex",
			AdmissionRequest: &store.AdmissionRequest{Agent: "codex", Model: "gpt-6.2-sol", Pool: "codex"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Backdate held_jobs.created_at into [from, to) via raw SQL? We can't access unexported st.writeDB from main,
	// so use the current time window or update via a quick sqlite handle before closing!
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Update held_jobs.created_at into the deterministic test window [from, to).
	rawReader, err := store.NewSimulateReader(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rawReader.Close()
	// Actually shift window to surround h.CreatedAt!
	from = h.CreatedAt.Add(-1 * time.Minute).UTC()
	to = h.CreatedAt.Add(5 * time.Minute).UTC()

	// Re-open store briefly to insert a snapshot covering the actual h.CreatedAt window.
	st2, err := store.Open(ctx, dbPath, store.Options{InstanceID: "sim-cli-test"})
	if err != nil {
		t.Fatal(err)
	}
	wReset2 := from.Add(72 * time.Hour)
	sReset2 := from.Add(4 * time.Hour)
	snapBytes2, err := quota.EncodeHistorySnapshot(&quota.Snapshot{
		Format:        quota.FormatV1,
		SchemaVersion: 1,
		GeneratedAt:   from,
		MeasuredAt:    from,
		Pools: map[string]quota.PoolSnapshot{
			"codex":  {Status: "ok", WeeklyRemainingPercent: 0, WeeklyResetAt: &wReset2, ShortRemainingPercent: &zero, ShortResetAt: &sReset2, MeasuredAt: from},
			"claude": {Status: "ok", WeeklyRemainingPercent: 80, WeeklyResetAt: &wReset2, ShortRemainingPercent: &eighty, ShortResetAt: &sReset2, MeasuredAt: from},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	obs2, err := st2.InsertUsageObservation(ctx, store.UsageObservation{
		At:           from,
		PollSeconds:  60,
		Format:       quota.FormatV1,
		Status:       store.UsageHistoryOK,
		ContentHash:  "h2",
		SnapshotJSON: string(snapBytes2),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.ExtendUsageObservation(ctx, obs2, to); err != nil {
		t.Fatal(err)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. JSON run with --alt-pools codex=claude eliminates hold.
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"simulate",
		"--config", cfgPath,
		"--from", from.Format(time.RFC3339Nano),
		"--to", to.Format(time.RFC3339Nano),
		"--alt-pools", "codex=claude",
		"--details",
		"--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("simulate --json exit=%d stderr=%s", code, stderr.String())
	}
	var rep simulate.Report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, stdout.String())
	}
	if rep.SchemaVersion != 1 || rep.Coverage.ReplayedRegistrations != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if rep.HoldRelease.Transitions.HeldToPass != 1 || rep.SelectedPool.ByPool["claude"].Candidate != 1 {
		t.Fatalf("expected alt-pools detour held->pass onto claude, got hold=%+v pool=%+v", rep.HoldRelease, rep.SelectedPool)
	}
	// Ensure sensitive title never leaks into output.
	if strings.Contains(stdout.String(), "secret task title") {
		t.Fatal("sensitive job title leaked into simulate output")
	}

	// 2. Text output run + precedence check: explicit --usage-format without --snapshot-format-mode -> "policy".
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"simulate",
		"--config", cfgPath,
		"--from", from.Format(time.RFC3339Nano),
		"--to", to.Format(time.RFC3339Nano),
		"--usage-format", "legacy",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("simulate text exit=%d stderr=%s", code, stderr.String())
	}
	textOut := stdout.String()
	for _, want := range []string{"Hold / Release Diff:", "Selected Pool Diff:", "Wait-Time Distribution Diff", "Execution & Consumption (#108):", "Format-mode: policy"} {
		if !strings.Contains(textOut, want) {
			t.Errorf("text output missing %q:\n%s", want, textOut)
		}
	}

	// 3. Invalid flag combinations exit 1.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"simulate", "--config", cfgPath}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected exit 1 when neither --from nor --last supplied, got %d", code)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"simulate", "--config", cfgPath, "--from", from.Format(time.RFC3339), "--last", "1h"}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected exit 1 when both --from and --last supplied, got %d", code)
	}
}
