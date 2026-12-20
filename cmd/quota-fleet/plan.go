package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/mcpserver"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func runPlan(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "run read-only plan dry-run")
	candJSON := fs.String("candidate", "", "candidate job JSON object or array")
	candFile := fs.String("candidate-file", "", "path to JSON file containing candidate job object or array")
	historyLimit := fs.Int("history-limit", 0, "maximum number of done jobs to scan (1..1000)")
	asJSON := fs.Bool("json", false, "format output as JSON")
	url := fs.String("url", "", "quota-fleet API URL")
	cfg := fs.String("config", "fleet.yaml", "fleet configuration")

	usage := func() int {
		fmt.Fprintln(stderr, "usage: quota-fleet plan --dry-run [--candidate <json> | --candidate-file <path>] [--history-limit N] [--json] [--url URL] [--config fleet.yaml]")
		return 1
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stdout, "usage: quota-fleet plan --dry-run [--candidate <json> | --candidate-file <path>] [--history-limit N] [--json] [--url URL] [--config fleet.yaml]")
			return 0
		}
		return usage()
	}
	if len(fs.Args()) > 0 || !*dryRun {
		return usage()
	}
	if *candJSON != "" && *candFile != "" {
		return usage()
	}

	var in mcpserver.PlanDryRunInput
	var histSet bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "history-limit" {
			histSet = true
		}
	})
	if histSet {
		if *historyLimit < store.MinPlanHistoryLimit || *historyLimit > store.MaxPlanHistoryLimit {
			fmt.Fprintln(stderr, "plan_invalid_input: history-limit must be between 1 and 1000")
			return 1
		}
		in.HistoryLimit = historyLimit
	}

	var rawCand []byte
	if *candJSON != "" {
		rawCand = []byte(*candJSON)
	} else if *candFile != "" {
		data, err := os.ReadFile(*candFile)
		if err != nil {
			fmt.Fprintln(stderr, "could not read candidate file")
			return 1
		}
		rawCand = data
	}
	if len(bytes.TrimSpace(rawCand)) > 0 {
		trimmed := bytes.TrimSpace(rawCand)
		if trimmed[0] == '[' {
			var list []store.PlanCandidateInput
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&list); err != nil {
				fmt.Fprintln(stderr, "plan_invalid_input: invalid candidate JSON")
				return 1
			}
			in.Candidates = list
		} else {
			var single store.PlanCandidateInput
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&single); err != nil {
				fmt.Fprintln(stderr, "plan_invalid_input: invalid candidate JSON")
				return 1
			}
			in.Candidates = []store.PlanCandidateInput{single}
		}
	}

	apiURL, token, err := jobAPIConnection(*cfg, jobConfigExplicit(fs), *url)
	if err != nil {
		fmt.Fprintln(stderr, "could not load Plan API connection configuration")
		return 1
	}
	client, err := mcpserver.NewClient(apiURL, token, nil)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	out, err := client.PlanDryRun(context.Background(), in)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(out); err != nil {
			fmt.Fprintln(stderr, "could not write Plan JSON")
			return 1
		}
		return 0
	}
	printPlanResult(stdout, out)
	return 0
}

func printPlanResult(w io.Writer, out *store.PlanResult) {
	fmt.Fprintf(w, "Observed at %s\n", out.ObservedAt.Format(time.RFC3339Nano))
	fmt.Fprintf(w, "Mode: gate=%s selector=%s pace=%s host_gate=%s format=%s\n",
		out.Mode.GateMode, out.Mode.SelectorMode, out.Mode.PaceMode, out.Mode.HostGateMode, out.Mode.UsageFormat)
	fmt.Fprintf(w, "Snapshot: status=%s stale=%t", out.Facts.Snapshot.Status, out.Facts.Snapshot.Stale)
	if out.Facts.Snapshot.AgeSeconds != nil {
		fmt.Fprintf(w, " age=%ds", *out.Facts.Snapshot.AgeSeconds)
	}
	if out.Facts.Snapshot.ErrorCode != nil {
		fmt.Fprintf(w, " error=%s", *out.Facts.Snapshot.ErrorCode)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "Counts: waiting=%d queued=%d claimed=%d held=%d\n",
		out.Facts.Counts.Waiting, out.Facts.Counts.Queued, out.Facts.Counts.Claimed, out.Facts.Counts.Held)

	if len(out.Facts.Pools) > 0 {
		fmt.Fprintln(w, "Pools:")
		for _, p := range out.Facts.Pools {
			fmt.Fprintf(w, "  %s  status=%s load=%d", p.Pool, p.Status, p.ActiveLoad)
			if p.WeeklyRemainingPct != nil {
				fmt.Fprintf(w, " weekly=%d%%", *p.WeeklyRemainingPct)
			}
			if p.ShortRemainingPct != nil {
				fmt.Fprintf(w, " short=%d%%", *p.ShortRemainingPct)
			}
			if p.Cooldown != nil {
				fmt.Fprintf(w, " cooldown_until=%s", p.Cooldown.ActiveUntil.Format(time.RFC3339))
				if p.Cooldown.RecoveryPending {
					fmt.Fprint(w, "(recovery_pending)")
				}
			}
			if p.Reason != "" {
				fmt.Fprintf(w, " reason=%s", p.Reason)
			}
			fmt.Fprintln(w)
		}
	}
	if len(out.Facts.Items) > 0 {
		parentStates := make(map[string]string, len(out.Facts.Dependencies))
		for _, dep := range out.Facts.Dependencies {
			parentStates[fmt.Sprintf("%s:%v", dep.ChildKind, dep.ChildID)] = dep.ParentState
		}
		fmt.Fprintln(w, "Items:")
		for _, item := range out.Facts.Items {
			idLabel := fmt.Sprintf("%v", item.ID)
			if item.Kind == "job" {
				idLabel = "#" + idLabel
			}
			fmt.Fprintf(w, "  %s %s  %s (%s)", item.Kind, idLabel, item.State, item.Stage)
			if item.Pool != "" {
				fmt.Fprintf(w, "  pool=%s", item.Pool)
			} else {
				fmt.Fprint(w, "  pool=(none)")
			}
			if len(item.AltPools) > 0 {
				fmt.Fprintf(w, "  alt=%s", strings.Join(item.AltPools, ","))
			}
			if item.Host != "" {
				fmt.Fprintf(w, "  host=%s", item.Host)
			}
			if item.ParentID != nil {
				pState := parentStates[fmt.Sprintf("%s:%v", item.Kind, item.ID)]
				if pState != "" {
					fmt.Fprintf(w, "  parent=#%d(%s)", *item.ParentID, pState)
				} else {
					fmt.Fprintf(w, "  parent=#%d", *item.ParentID)
				}
			}
			fmt.Fprintln(w)
			if len(item.Blockers) > 0 {
				fmt.Fprintf(w, "    blockers: %s\n", formatExplainReasons(item.Blockers))
			}
			if len(item.Unknowns) > 0 {
				fmt.Fprintf(w, "    unknowns: %s\n", formatExplainReasons(item.Unknowns))
			}
		}
	}
	if len(out.Facts.Dependencies) > 0 {
		fmt.Fprintln(w, "Dependencies:")
		for _, dep := range out.Facts.Dependencies {
			childLabel := fmt.Sprintf("%v", dep.ChildID)
			if dep.ChildKind == "job" {
				childLabel = "#" + childLabel
			}
			fmt.Fprintf(w, "  %s %s -> parent #%d (%s)\n", dep.ChildKind, childLabel, dep.ParentID, dep.ParentState)
		}
	}
	if len(out.Facts.ResetWindows) > 0 {
		fmt.Fprintln(w, "Reset windows:")
		for _, rw := range out.Facts.ResetWindows {
			approx := ""
			if rw.Approx {
				approx = " (approx)"
			}
			fmt.Fprintf(w, "  %s%s  %s  pools=%s jobs=%d held=%d\n",
				rw.ResetAt.Format(time.RFC3339), approx, rw.Window, strings.Join(rw.Pools, ","), rw.RelatedJobCount, rw.RelatedHeldCount)
		}
	}

	fmt.Fprintf(w, "Reference (historical only; not a forecast; scanned=%d/%d done jobs):\n",
		out.Reference.ScannedDoneJobs, out.Reference.HistoryLimit)
	if len(out.Reference.DurationHistory) == 0 {
		fmt.Fprintln(w, "  Duration history: none")
	} else {
		fmt.Fprintln(w, "  Duration history:")
		for _, g := range out.Reference.DurationHistory {
			fmt.Fprintf(w, "    %s/%s pool=%s", g.GroupKey.Agent, g.GroupKey.Model, g.GroupKey.Pool)
			if g.GroupKey.Effort != "" {
				fmt.Fprintf(w, " effort=%s", g.GroupKey.Effort)
			}
			fmt.Fprintln(w)
			fmt.Fprintf(w, "      execution: %s\n", formatDurationStats(g.ExecutionSeconds))
			fmt.Fprintf(w, "      queue_wait: %s\n", formatDurationStats(g.QueueWaitSeconds))
			if g.Excluded.Requeued > 0 || g.Excluded.NoEndTimestamp > 0 || g.Excluded.NoQueueStart > 0 || g.Excluded.MissingClaimedAt > 0 || g.Excluded.InvalidInterval > 0 {
				fmt.Fprintf(w, "      excluded: requeued=%d no_end=%d no_queue_start=%d missing_claimed=%d invalid=%d\n",
					g.Excluded.Requeued, g.Excluded.NoEndTimestamp, g.Excluded.NoQueueStart, g.Excluded.MissingClaimedAt, g.Excluded.InvalidInterval)
			}
		}
	}
	fmt.Fprintf(w, "  Usage consumption: status=%s", out.Reference.UsageConsumption.Status)
	if out.Reference.UsageConsumption.Reason != "" {
		fmt.Fprintf(w, " reason=%s", out.Reference.UsageConsumption.Reason)
	}
	if out.Reference.UsageConsumption.OverlapExcludedCount > 0 || out.Reference.UsageConsumption.NonComparableCount > 0 {
		fmt.Fprintf(w, " overlap_excluded=%d non_comparable=%d",
			out.Reference.UsageConsumption.OverlapExcludedCount, out.Reference.UsageConsumption.NonComparableCount)
	}
	fmt.Fprintln(w)
	for _, ug := range out.Reference.UsageConsumption.Groups {
		fmt.Fprintf(w, "    %s/%s pool=%s weekly=%s short=%s\n",
			ug.GroupKey.Agent, ug.GroupKey.Model, ug.GroupKey.Pool,
			formatUsageWindowStats(ug.Weekly), formatUsageWindowStats(ug.Short))
	}

	if len(out.Candidates) > 0 {
		fmt.Fprintln(w, "Candidates:")
		for _, c := range out.Candidates {
			fmt.Fprintf(w, "  [%d] outcome=%s agent=%s model=%s pool=%s",
				c.Index, c.Outcome, c.Resolved.Agent, c.Resolved.Model, c.Resolved.Pool)
			if c.Gate != nil {
				fmt.Fprintf(w, " gate=%s(%s)", c.Gate.Decision, c.Gate.SelectedPool)
			}
			if c.RejectReason != "" {
				fmt.Fprintf(w, " reject=%s", c.RejectReason)
			}
			if len(c.Uncertainties) > 0 {
				fmt.Fprintf(w, " uncertainties=%s", strings.Join(c.Uncertainties, ","))
			}
			fmt.Fprintln(w)
		}
	}
	if len(out.Uncertainties) > 0 {
		fmt.Fprintf(w, "Uncertainties: %s\n", strings.Join(out.Uncertainties, ", "))
	}
}

func formatExplainReasons(reasons []store.ExplainReason) string {
	parts := make([]string, 0, len(reasons))
	for _, r := range reasons {
		part := fmt.Sprintf("%s:%s", r.Stage, r.Code)
		if r.NextAction != "" && r.NextAction != "none" {
			part += "(" + r.NextAction + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

func formatDurationStats(s store.PlanDurationStats) string {
	if s.Status == "ok" && s.Median != nil && s.Min != nil && s.Max != nil {
		out := fmt.Sprintf("status=ok n=%d median=%.1fs range=%.1f..%.1fs", s.SampleCount, *s.Median, *s.Min, *s.Max)
		if s.P25 != nil && s.P75 != nil {
			out += fmt.Sprintf(" (p25=%.1fs p75=%.1fs)", *s.P25, *s.P75)
		}
		return out
	}
	return fmt.Sprintf("status=%s n=%d", s.Status, s.SampleCount)
}

func formatUsageWindowStats(s store.PlanUsageWindowStats) string {
	if s.Status == "ok" && s.Median != nil && s.Min != nil && s.Max != nil {
		return fmt.Sprintf("ok(n=%d median=%.2f%% range=%.2f..%.2f%%)", s.SampleCount, *s.Median, *s.Min, *s.Max)
	}
	if s.Reason != "" {
		return fmt.Sprintf("%s(%s n=%d)", s.Status, s.Reason, s.SampleCount)
	}
	return fmt.Sprintf("%s(n=%d)", s.Status, s.SampleCount)
}
