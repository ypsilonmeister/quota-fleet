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
