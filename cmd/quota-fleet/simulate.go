package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/selector"
	"github.com/ypsilonmeister/quota-fleet/internal/simulate"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type repeatableStrings []string

func (r *repeatableStrings) String() string { return strings.Join(*r, ", ") }
func (r *repeatableStrings) Set(v string) error {
	*r = append(*r, v)
	return nil
}

func runSimulate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("simulate", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		fromStr            string
		toStr              string
		lastStr            string
		cfgPath            string
		dbPath             string
		candCfgPath        string
		gateMode           string
		selectorMode       string
		selectorTablePath  string
		usageFormat        string
		staleAfterStr      string
		gateIntervalStr    string
		paceMode           string
		paceUrgent         float64
		paceTie            float64
		reserveFlags       repeatableStrings
		altPoolFlags       repeatableStrings
		projectBudgetMode  string
		ignoreCooldown     bool
		baselineMode       string
		missingSnapshot    string
		snapshotFormatMode string
		details            bool
		maxDiffs           int
		asJSON             bool
	)

	fs.StringVar(&fromStr, "from", "", "replay window start timestamp (RFC3339)")
	fs.StringVar(&toStr, "to", "", "replay window end timestamp (RFC3339; default now)")
	fs.StringVar(&lastStr, "last", "", "replay window duration ending at --to (e.g. 24h, 7d)")
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to baseline fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to baseline fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "override SQLite database path (opened strictly read-only)")
	fs.StringVar(&candCfgPath, "candidate-config", "", "path to candidate fleet.yaml")
	fs.StringVar(&gateMode, "gate-mode", "", "override quota.gate_mode (off|dry-run|enforce)")
	fs.StringVar(&selectorMode, "selector-mode", "", "override selector.mode (off|record|apply)")
	fs.StringVar(&selectorTablePath, "selector-table", "", "path to custom Selector role x weight table (YAML/JSON)")
	fs.StringVar(&usageFormat, "usage-format", "", "override quota.usage_format (legacy|v1)")
	fs.StringVar(&staleAfterStr, "stale-after", "", "override quota.stale_after duration")
	fs.StringVar(&gateIntervalStr, "gate-check-interval", "", "override quota.gate_check_interval duration")
	fs.StringVar(&paceMode, "pace-mode", "", "override pace mode (off|shadow|apply)")
	fs.Float64Var(&paceUrgent, "pace-urgent", 0, "override quota.pace.urgent_pace")
	fs.Float64Var(&paceTie, "pace-tie", 0, "override quota.pace.tie")
	fs.Var(&reserveFlags, "reserve-percent", "override pool reserve percent (pool=pct,...; repeatable)")
	fs.Var(&altPoolFlags, "alt-pools", "override alt_pools (primary=alt1,alt2, primary= to clear, *=a,b wildcard; repeatable)")
	fs.StringVar(&projectBudgetMode, "project-budget-mode", "", "override quota.project_budget.mode (off|shadow|enforce)")
	fs.BoolVar(&ignoreCooldown, "ignore-cooldown", false, "ignore historical cooldown_events during simulation")
	fs.StringVar(&baselineMode, "baseline", simulate.BaselineRecorded, "comparison baseline (recorded|config)")
	fs.StringVar(&missingSnapshot, "missing-snapshot", simulate.MissingSnapshotSkip, "unobserved snapshot gap policy (skip|carry-forward|error)")
	fs.StringVar(&snapshotFormatMode, "snapshot-format-mode", simulate.FormatModeRecorded, "how snapshot format reconciles with policy (recorded|policy|strict)")
	fs.BoolVar(&details, "details", false, "include per-registration diff entries")
	fs.IntVar(&maxDiffs, "max-diffs", 0, "maximum number of per-registration diffs to emit (0 = unlimited)")
	fs.BoolVar(&asJSON, "json", false, "format output as structured JSON")

	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quota-fleet simulate (--from RFC3339 | --last DURATION) [--to RFC3339] [options]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if len(fs.Args()) > 0 {
		fmt.Fprintf(stderr, "simulate: unexpected positional arguments: %v\n", fs.Args())
		return 1
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	// Validate time window (--from XOR --last).
	if (fromStr == "" && lastStr == "") || (fromStr != "" && lastStr != "") {
		fmt.Fprintln(stderr, "simulate: specify exactly one of --from or --last")
		return 1
	}
	toTime := time.Now().UTC()
	if toStr != "" {
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(toStr))
		if err != nil {
			fmt.Fprintf(stderr, "simulate: invalid --to %q: %v\n", toStr, err)
			return 1
		}
		toTime = t.UTC()
	}
	var fromTime time.Time
	if fromStr != "" {
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(fromStr))
		if err != nil {
			fmt.Fprintf(stderr, "simulate: invalid --from %q: %v\n", fromStr, err)
			return 1
		}
		fromTime = t.UTC()
	} else {
		dur, err := simulate.ParseDurationWithDays(lastStr)
		if err != nil {
			fmt.Fprintf(stderr, "simulate: invalid --last %q: %v\n", lastStr, err)
			return 1
		}
		fromTime = toTime.Add(-dur)
	}
	if !fromTime.Before(toTime) {
		fmt.Fprintf(stderr, "simulate: --from (%s) must be before --to (%s)\n", fromTime.Format(time.RFC3339), toTime.Format(time.RFC3339))
		return 1
	}

	// Validate mode flags.
	switch baselineMode {
	case simulate.BaselineRecorded, simulate.BaselineConfig:
	default:
		fmt.Fprintf(stderr, "simulate: invalid --baseline %q (allowed: recorded, config)\n", baselineMode)
		return 1
	}
	switch missingSnapshot {
	case simulate.MissingSnapshotSkip, simulate.MissingSnapshotCarryForward, simulate.MissingSnapshotError:
	default:
		fmt.Fprintf(stderr, "simulate: invalid --missing-snapshot %q (allowed: skip, carry-forward, error)\n", missingSnapshot)
		return 1
	}
	// Precedence rule (design.md §3): explicit --usage-format without explicit --snapshot-format-mode
	// defaults --snapshot-format-mode to "policy" so --usage-format always takes effect.
	if explicit["usage-format"] && !explicit["snapshot-format-mode"] {
		snapshotFormatMode = simulate.FormatModePolicy
	}
	switch snapshotFormatMode {
	case simulate.FormatModeRecorded, simulate.FormatModePolicy, simulate.FormatModeStrict:
	default:
		fmt.Fprintf(stderr, "simulate: invalid --snapshot-format-mode %q (allowed: recorded, policy, strict)\n", snapshotFormatMode)
		return 1
	}
	if maxDiffs < 0 {
		fmt.Fprintln(stderr, "simulate: --max-diffs must be >= 0")
		return 1
	}

	// Load baseline config.
	baseCfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "simulate: load config: %v\n", err)
		return 1
	}
	// Load candidate config if provided; otherwise start from baseCfg.
	candBase := baseCfg
	if candCfgPath != "" {
		candBase, err = config.Load(candCfgPath)
		if err != nil {
			fmt.Fprintf(stderr, "simulate: load candidate config: %v\n", err)
			return 1
		}
	}

	// Build policy overrides.
	ov := simulate.ConfigOverrides{
		GateMode:          gateMode,
		SelectorMode:      selectorMode,
		UsageFormat:       usageFormat,
		PaceMode:          paceMode,
		ProjectBudgetMode: projectBudgetMode,
	}
	if staleAfterStr != "" {
		d, err := time.ParseDuration(strings.TrimSpace(staleAfterStr))
		if err != nil || d <= 0 {
			fmt.Fprintf(stderr, "simulate: invalid --stale-after %q\n", staleAfterStr)
			return 1
		}
		ov.StaleAfter = &d
	}
	if gateIntervalStr != "" {
		d, err := time.ParseDuration(strings.TrimSpace(gateIntervalStr))
		if err != nil || d <= 0 {
			fmt.Fprintf(stderr, "simulate: invalid --gate-check-interval %q\n", gateIntervalStr)
			return 1
		}
		ov.GateCheckInterval = &d
	}
	if explicit["pace-urgent"] {
		v := paceUrgent
		ov.PaceUrgent = &v
	}
	if explicit["pace-tie"] {
		v := paceTie
		ov.PaceTie = &v
	}
	if len(reserveFlags) > 0 {
		ov.ReservePercents = make(map[string]float64)
		for _, rf := range reserveFlags {
			parsed, err := simulate.ParseReservePercentOverrides(rf)
			if err != nil {
				fmt.Fprintf(stderr, "simulate: %v\n", err)
				return 1
			}
			for p, pct := range parsed {
				ov.ReservePercents[p] = pct
			}
		}
	}

	candCfg, paceApply, err := simulate.ApplyOverrides(candBase, ov)
	if err != nil {
		fmt.Fprintf(stderr, "simulate: %v\n", err)
		return 1
	}

	var selTable map[string]map[string][]selector.Candidate
	if selectorTablePath != "" {
		selTable, err = simulate.LoadSelectorTable(selectorTablePath)
		if err != nil {
			fmt.Fprintf(stderr, "simulate: %v\n", err)
			return 1
		}
	}

	var altOverrides map[string][]string
	if len(altPoolFlags) > 0 {
		altOverrides = make(map[string][]string, len(altPoolFlags))
		for _, raw := range altPoolFlags {
			primary, alts, err := simulate.ParseAltPoolOverride(raw)
			if err != nil {
				fmt.Fprintf(stderr, "simulate: %v\n", err)
				return 1
			}
			altOverrides[primary] = alts
		}
	}

	if dbPath == "" {
		dbPath = baseCfg.DBPath()
	}
	reader, err := store.NewSimulateReader(dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "simulate: open read-only db %q: %v\n", dbPath, err)
		return 1
	}
	defer reader.Close()

	resolvePool := func(pool, agent, model string) string {
		pool = strings.TrimSpace(pool)
		if pool != "" {
			return pool
		}
		return quota.ResolvePoolByAppliesTo(baseCfg.Pools, agent, model)
	}
	ds, err := reader.Read(context.Background(), store.SimReadOptions{
		InstanceID:  baseCfg.InstanceID,
		From:        fromTime,
		To:          toTime,
		ResolvePool: resolvePool,
	})
	if err != nil {
		fmt.Fprintf(stderr, "simulate: read db: %v\n", err)
		return 1
	}

	report, err := simulate.Run(ds, simulate.Options{
		From:                fromTime,
		To:                  toTime,
		BaseConfig:          baseCfg,
		CandidateConfig:     candCfg,
		CandidatePaceApply:  paceApply,
		SelectorTable:       selTable,
		AltPoolOverrides:    altOverrides,
		IgnoreCooldown:      ignoreCooldown,
		BaselineMode:        baselineMode,
		MissingSnapshotMode: missingSnapshot,
		SnapshotFormatMode:  snapshotFormatMode,
		IncludeDetails:      details,
		MaxDiffs:            maxDiffs,
	})
	if err != nil {
		fmt.Fprintf(stderr, "simulate: %v\n", err)
		return 1
	}

	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintf(stderr, "simulate: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	printSimulateReport(stdout, report)
	return 0
}

func printSimulateReport(w io.Writer, r *simulate.Report) {
	fmt.Fprintf(w, "Window: %s .. %s\n", r.Window.From.Format(time.RFC3339), r.Window.To.Format(time.RFC3339))
	fmt.Fprintf(w, "Baseline: %s  Missing-snapshot: %s  Format-mode: %s\n", r.BaselineMode, r.MissingSnapshotMode, r.SnapshotFormatMode)
	fmt.Fprintf(w, "Policy (baseline -> candidate): gate=%s->%s selector=%s->%s pace=%s->%s format=%s->%s sweep=%ds->%ds\n",
		r.PolicySummary.Baseline.GateMode, r.PolicySummary.Candidate.GateMode,
		r.PolicySummary.Baseline.SelectorMode, r.PolicySummary.Candidate.SelectorMode,
		r.PolicySummary.Baseline.PaceMode, r.PolicySummary.Candidate.PaceMode,
		r.PolicySummary.Baseline.UsageFormat, r.PolicySummary.Candidate.UsageFormat,
		r.PolicySummary.Baseline.GateCheckIntervalSeconds, r.PolicySummary.Candidate.GateCheckIntervalSeconds,
	)
	fmt.Fprintf(w, "Coverage: replayed=%d/%d (%.1f%% snapshot coverage) skipped_no_admission=%d skipped_unobserved=%d skipped_format=%d backlog=%d gaps=%d\n",
		r.Coverage.ReplayedRegistrations, r.Coverage.TotalRegistrations,
		r.Coverage.CoverageRatio*100,
		r.Coverage.SkippedNoAdmissionRequest, r.Coverage.SkippedUnobservedSnapshot, r.Coverage.SkippedFormatMismatch,
		r.Coverage.InitialHeldBacklog, len(r.Coverage.MissingSnapshotGaps),
	)
	if len(r.FormatSummary.FormatsSeen) > 0 {
		mixedLabel := ""
		if r.FormatSummary.MixedPeriod {
			mixedLabel = " [mixed_period]"
		}
		fmt.Fprintf(w, "Formats: %s%s cross_format_decisions=%d\n",
			strings.Join(r.FormatSummary.FormatsSeen, ", "), mixedLabel, r.FormatSummary.CrossFormatDecisions)
	}

	fmt.Fprintln(w, "\nHold / Release Diff:")
	printHoldRelease(w, "  ", r.HoldRelease)

	fmt.Fprintln(w, "\nSelected Pool Diff:")
	printSelectedPool(w, "  ", r.SelectedPool)

	fmt.Fprintln(w, "\nWait-Time Distribution Diff (seconds):")
	printWaitTime(w, "  ", r.WaitTime)

	fmt.Fprintln(w, "\nExecution & Consumption (#108):")
	ed := r.ExecutionAndConsumption.ExecutionDuration
	fmt.Fprintf(w, "  execution_duration: recorded=%d estimated=%d unmeasurable=%d\n",
		ed.RecordedCount, ed.EstimatedCount, ed.UnmeasurableCount)
	pools := make([]string, 0, len(r.ExecutionAndConsumption.ConsumptionByPool))
	for p := range r.ExecutionAndConsumption.ConsumptionByPool {
		pools = append(pools, p)
	}
	sort.Strings(pools)
	for _, p := range pools {
		pair := r.ExecutionAndConsumption.ConsumptionByPool[p]
		fmt.Fprintf(w, "  pool=%-12s baseline=%s  candidate=%s\n",
			p, formatPoolConsumption(pair.Baseline), formatPoolConsumption(pair.Candidate))
	}

	if r.FormatSummary.MixedPeriod && len(r.ByFormat) > 0 {
		fmt.Fprintln(w, "\nBy-Format Breakdown:")
		for _, f := range r.FormatSummary.FormatsSeen {
			fb, ok := r.ByFormat[f]
			if !ok {
				continue
			}
			fmt.Fprintf(w, "  [%s]\n", f)
			printHoldRelease(w, "    ", fb.HoldRelease)
			fmt.Fprintf(w, "    pool_changes: changed=%d unchanged=%d\n", fb.SelectedPool.ChangedCount, fb.SelectedPool.UnchangedCount)
			fmt.Fprintf(w, "    hold_wait: baseline=%s candidate=%s\n",
				formatDist(fb.WaitTime.HoldWaitSeconds.Baseline), formatDist(fb.WaitTime.HoldWaitSeconds.Candidate))
		}
	}

	if len(r.Assumptions) > 0 {
		fmt.Fprintln(w, "\nAssumptions:")
		for _, a := range r.Assumptions {
			fmt.Fprintf(w, "  - %s\n", a)
		}
	}
	if len(r.Uncertainties) > 0 {
		fmt.Fprintln(w, "\nUncertainties:")
		for _, u := range r.Uncertainties {
			fmt.Fprintf(w, "  - %s\n", u)
		}
	}
	if len(r.Warnings) > 0 {
		fmt.Fprintln(w, "\nWarnings:")
		for _, warn := range r.Warnings {
			fmt.Fprintf(w, "  - %s\n", warn)
		}
	}
	if len(r.Diffs) > 0 {
		fmt.Fprintf(w, "\nDetails (%d):\n", len(r.Diffs))
		for _, d := range r.Diffs {
			est := ""
			if d.Estimated {
				est = fmt.Sprintf(" [estimated: %s]", strings.Join(d.EstimationReasons, ","))
			}
			fmt.Fprintf(w, "  %s (%s fmt=%s) baseline(held=%t pool=%s) -> candidate(held=%t rejected=%t pool=%s)%s\n",
				d.RegistrationID, d.RegisteredAt.Format(time.RFC3339), d.SnapshotFormat,
				d.Baseline.Held, d.Baseline.Pool,
				d.Candidate.Held, d.Candidate.Rejected, d.Candidate.Pool, est)
		}
	}
}

func printHoldRelease(w io.Writer, indent string, h simulate.HoldReleaseDiff) {
	fmt.Fprintf(w, "%sbaseline:  held=%d released=%d still_held=%d cancelled=%d rejected=%d\n",
		indent, h.Baseline.Held, h.Baseline.Released, h.Baseline.StillHeld, h.Baseline.CancelledWhileHeld, h.Baseline.Rejected)
	fmt.Fprintf(w, "%scandidate: held=%d released=%d still_held=%d cancelled=%d rejected=%d\n",
		indent, h.Candidate.Held, h.Candidate.Released, h.Candidate.StillHeld, h.Candidate.CancelledWhileHeld, h.Candidate.Rejected)
	fmt.Fprintf(w, "%sdelta:     held=%+d released=%+d still_held=%+d rejected=%+d\n",
		indent, h.Delta.Held, h.Delta.Released, h.Delta.StillHeld, h.Delta.Rejected)
	fmt.Fprintf(w, "%stransitions: held->pass=%d pass->held=%d held_both=%d pass_both=%d\n",
		indent, h.Transitions.HeldToPass, h.Transitions.PassToHeld, h.Transitions.HeldInBoth, h.Transitions.PassInBoth)
	rt := h.ReleaseTimeDiffSeconds
	fmt.Fprintf(w, "%srelease_time_diff: compared=%d earlier=%d later=%d unchanged=%d estimated=%d dist=%s\n",
		indent, rt.ComparedCount, rt.EarlierCount, rt.LaterCount, rt.UnchangedCount, rt.EstimatedCount, formatDist(rt.Distribution))
}

func printSelectedPool(w io.Writer, indent string, sp simulate.SelectedPoolDiff) {
	fmt.Fprintf(w, "%schanged=%d unchanged=%d\n", indent, sp.ChangedCount, sp.UnchangedCount)
	pools := make([]string, 0, len(sp.ByPool))
	for p := range sp.ByPool {
		pools = append(pools, p)
	}
	sort.Strings(pools)
	for _, p := range pools {
		d := sp.ByPool[p]
		fmt.Fprintf(w, "%s%-12s baseline=%-4d candidate=%-4d delta=%+d\n", indent, p, d.Baseline, d.Candidate, d.Delta)
	}
	if len(sp.Transitions) > 0 {
		limit := min(len(sp.Transitions), 10)
		parts := make([]string, 0, limit)
		for _, tr := range sp.Transitions[:limit] {
			parts = append(parts, fmt.Sprintf("%s->%s(%d)", tr.From, tr.To, tr.Count))
		}
		fmt.Fprintf(w, "%stransitions: %s\n", indent, strings.Join(parts, ", "))
	}
}

func printWaitTime(w io.Writer, indent string, wt simulate.WaitTimeDiff) {
	hw := wt.HoldWaitSeconds
	fmt.Fprintf(w, "%shold_wait (all):       baseline=%s  candidate=%s  delta(%s)\n",
		indent, formatDist(hw.Baseline), formatDist(hw.Candidate), formatWaitDelta(hw.DeltaSeconds))
	fmt.Fprintf(w, "%shold_wait (held_only): baseline=%s  candidate=%s\n",
		indent, formatDist(hw.HeldOnly.Baseline), formatDist(hw.HeldOnly.Candidate))
	tw := wt.TotalWaitSeconds
	fmt.Fprintf(w, "%stotal_wait [estimated]: baseline=%s  candidate=%s  delta(%s)\n",
		indent, formatDist(tw.Baseline), formatDist(tw.Candidate), formatWaitDelta(tw.DeltaSeconds))
}

func formatDist(d simulate.DistributionStats) string {
	if d.Status != "ok" || d.Median == nil {
		return fmt.Sprintf("%s(n=%d)", d.Status, d.SampleCount)
	}
	return fmt.Sprintf("n=%d min=%.1f p25=%.1f med=%.1f p75=%.1f p90=%.1f max=%.1f",
		d.SampleCount, *d.Min, *d.P25, *d.Median, *d.P75, *d.P90, *d.Max)
}

func formatWaitDelta(d simulate.WaitDeltaSeconds) string {
	var parts []string
	if d.Median != nil {
		parts = append(parts, fmt.Sprintf("med=%+.1f", *d.Median))
	}
	if d.P90 != nil {
		parts = append(parts, fmt.Sprintf("p90=%+.1f", *d.P90))
	}
	if d.Max != nil {
		parts = append(parts, fmt.Sprintf("max=%+.1f", *d.Max))
	}
	if len(parts) == 0 {
		return "n/a"
	}
	return strings.Join(parts, " ")
}

func formatPoolConsumption(c simulate.PoolConsumptionSummary) string {
	if c.Status != "ok" {
		return fmt.Sprintf("[unmeasurable] (rec=%d est=%d unmeas=%d)", c.RecordedJobs, c.EstimatedJobs, c.UnmeasurableJobs)
	}
	wStr, sStr := "unmeasurable", "unmeasurable"
	if c.WeeklyPctSum != nil {
		wStr = fmt.Sprintf("%.2f%%", *c.WeeklyPctSum)
	}
	if c.ShortPctSum != nil {
		sStr = fmt.Sprintf("%.2f%%", *c.ShortPctSum)
	}
	tag := ""
	if c.Estimated {
		tag = " [estimated]"
	}
	return fmt.Sprintf("weekly=%s short=%s%s (rec=%d est=%d unmeas=%d)",
		wStr, sStr, tag, c.RecordedJobs, c.EstimatedJobs, c.UnmeasurableJobs)
}
