package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/jobexplain"
	"github.com/ypsilonmeister/quota-fleet/internal/mcpserver"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func runJobExplain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job explain", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	held := fs.String("held-id", "", "held job ID")
	asJSON := fs.Bool("json", false, "format output as JSON")
	url := fs.String("url", "", "quota-fleet API URL")
	cfg := fs.String("config", "fleet.yaml", "fleet configuration")
	// Support the documented positional ID before the flags, and flag-first invocations.
	var positional []string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positional, args = args[:1], args[1:]
	}
	invalid := func() int {
		fmt.Fprintln(stderr, "usage: quota-fleet job explain <id> | --held-id <held_id> [--json] [--url URL] [--config fleet.yaml]")
		return 1
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printJobUsage(stdout)
			return 0
		}
		return invalid()
	}
	ids := append(positional, fs.Args()...)
	var in mcpserver.ExplainJobInput
	heldSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "held-id" {
			heldSet = true
		}
	})
	switch {
	case len(ids) == 0 && heldSet && jobexplain.ValidHeldID(*held):
		in.HeldID = held
	case len(ids) == 1 && !heldSet:
		id, ok := jobexplain.ParseJobID(ids[0])
		if !ok {
			return invalid()
		}
		in.JobID = &id
	default:
		return invalid()
	}

	apiURL, token, err := jobAPIConnection(*cfg, jobConfigExplicit(fs), *url)
	if err != nil {
		fmt.Fprintln(stderr, "could not load Explain API connection configuration")
		return 1
	}
	client, err := mcpserver.NewClient(apiURL, token, nil)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	out, err := client.ExplainJob(context.Background(), in)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(out); err != nil {
			fmt.Fprintln(stderr, "could not write Explain JSON")
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "Observed at %s\n", out.ObservedAt.Format(time.RFC3339Nano))
	printExplainSubject(stdout, &out.ExplainSubject)
	if out.ReleasedJob != nil {
		fmt.Fprintln(stdout, "Released job")
		printExplainSubject(stdout, out.ReleasedJob)
	}
	return 0
}

func printExplainSubject(w io.Writer, d *store.ExplainSubject) {
	fmt.Fprintf(w, "%s %v  %s (%s)\n", d.Target.Kind, d.Target.ID, d.Target.State, d.Target.Stage)
	if d.Chain != nil {
		fmt.Fprintf(w, "Chain %s  step %d / current %d  %s (%s)", d.Chain.RunID, d.Chain.TargetSeq, d.Chain.CurrentSeq, d.Chain.Status, d.Chain.Outcome)
		if d.Chain.Decision != nil {
			fmt.Fprintf(w, "  %s", *d.Chain.Decision)
		}
		fmt.Fprintln(w)
	}
	for _, group := range []struct {
		name    string
		reasons []store.ExplainReason
	}{
		{"Blockers", d.Blockers}, {"Unknowns", d.Unknowns}, {"Observations", d.Observations},
	} {
		if len(group.reasons) == 0 {
			continue
		}
		fmt.Fprintln(w, group.name)
		for _, reason := range group.reasons {
			fmt.Fprintf(w, "  %s  %s  %s\n", reason.Stage, reason.Code, reason.NextAction)
			for _, e := range reason.Evidence {
				fmt.Fprintf(w, "    %s", e.Source)
				if e.Label != nil {
					fmt.Fprintf(w, " %s", *e.Label)
				}
				if e.JobID != nil {
					fmt.Fprintf(w, " job %d", *e.JobID)
				}
				if e.State != "" {
					fmt.Fprintf(w, " %s", e.State)
				}
				if e.Classification != "" {
					fmt.Fprintf(w, " %s", e.Classification)
				}
				if e.Used != nil && e.Limit != nil {
					fmt.Fprintf(w, " %d/%d", *e.Used, *e.Limit)
				}
				if e.Attempts != nil {
					fmt.Fprintf(w, " attempts %d", *e.Attempts)
				}
				if e.ObservedAt != nil {
					fmt.Fprintf(w, " observed %s", e.ObservedAt.Format(time.RFC3339Nano))
				}
				if e.ClaimedAt != nil {
					fmt.Fprintf(w, " claimed %s", e.ClaimedAt.Format(time.RFC3339Nano))
				}
				if e.NotBefore != nil {
					fmt.Fprintf(w, " not before %s", e.NotBefore.Format(time.RFC3339Nano))
				}
				if e.Error != "" {
					fmt.Fprintf(w, " last revoke error: %s", e.Error)
				}
				fmt.Fprintln(w)
				if e.Next != "" {
					fmt.Fprintf(w, "      next: %s\n", e.Next)
				}
			}
		}
	}
	if d.History.ReleaseErrors != nil {
		e := d.History.ReleaseErrors
		fmt.Fprint(w, "Release errors")
		if e.Attempts != nil {
			fmt.Fprintf(w, "  %d", *e.Attempts)
		}
		if e.ObservedAt != nil {
			fmt.Fprintf(w, "  row updated %s", e.ObservedAt.Format(time.RFC3339Nano))
		}
		fmt.Fprintln(w)
	}
	if len(d.History.GateDecisions) > 0 {
		fmt.Fprintln(w, "Gate history")
		for _, record := range d.History.GateDecisions {
			fmt.Fprintf(w, "  %d  %s  %s", record.ID, record.Mode, record.Decision)
			if record.DecidedAt != nil {
				fmt.Fprintf(w, "  decided %s", record.DecidedAt.Format(time.RFC3339Nano))
			}
			if record.MeasuredAt != nil {
				fmt.Fprintf(w, "  measured %s", record.MeasuredAt.Format(time.RFC3339Nano))
			}
			fmt.Fprintln(w)
		}
		if d.History.Truncated {
			fmt.Fprintln(w, "  Earlier decisions omitted")
		}
	}
}
