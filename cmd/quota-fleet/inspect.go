package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/inspect"
)

const inspectUsage = `Usage:
  quota-fleet inspect <id> [--include CLASS[,CLASS...]] [--json]
  quota-fleet inspect <id> --include CLASS --show ENTRY
  quota-fleet inspect <id> --bundle [--format dir|tar.gz|zip] [--output PATH]
  quota-fleet inspect <id> --bundle --include CLASS --confirm DIGEST
  common: [--config fleet.yaml] [--db PATH] [--max-log-bytes N]
  <id> is a job ID, a chain run ID or a held ID; CLASS is logs, prompt, evaluation or notes.`

type includeList []string

func (l *includeList) String() string { return strings.Join(*l, ",") }

func (l *includeList) Set(v string) error {
	for _, c := range strings.Split(v, ",") {
		if !slices.Contains(inspect.Includes, c) {
			return errors.New("unknown class")
		}
		*l = append(*l, c)
	}
	return nil
}

func runInspect(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var include includeList
	fs.Var(&include, "include", "")
	cfgPath := fs.String("config", resolveDefaultConfigPath(), "")
	dbPath := fs.String("db", "", "")
	asJSON := fs.Bool("json", false, "")
	show := fs.String("show", "", "")
	bundle := fs.Bool("bundle", false, "")
	format := fs.String("format", "dir", "")
	output := fs.String("output", "", "")
	confirm := fs.String("confirm", "", "")
	maxLog := fs.Int("max-log-bytes", inspect.DefaultMaxLogBytes, "")

	var positional []string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positional, args = args[:1], args[1:]
	}
	usage := func() int {
		fmt.Fprintln(stderr, inspectUsage)
		return 1
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stdout, inspectUsage)
			return 0
		}
		return usage()
	}
	ids := append(positional, fs.Args()...)
	if len(ids) != 1 || *maxLog <= 0 || *maxLog > inspect.MaxLogBytes || !slices.Contains(inspect.Formats, *format) ||
		*show != "" && (*bundle || len(include) == 0) || !*bundle && (*output != "" || *confirm != "") {
		return usage()
	}
	target, err := inspect.ParseTarget(ids[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return usage()
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		// The parser's message can quote configured values.
		fmt.Fprintln(stderr, "inspect: config_invalid (run quota-fleet config check)")
		return 1
	}
	if *dbPath == "" {
		*dbPath = cfg.DBPath()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	home, _ := os.UserHomeDir()
	plan, err := inspect.Build(ctx, target, inspect.Options{Config: cfg, DBPath: *dbPath, Getenv: os.Getenv,
		Home: home, Transport: adapter.NewReadOnlySSHTransport(adapter.SSHTransportOptions{}),
		Include: include, MaxLogBytes: *maxLog})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	if *show != "" {
		e := plan.Entry(*show)
		if e == nil || e.State != inspect.StateIncluded {
			fmt.Fprintln(stderr, "inspect: no such included entry")
			return 1
		}
		fmt.Fprintln(stderr, inspect.Notice)
		if _, err := stdout.Write(e.Data); err != nil {
			return 1
		}
		return 0
	}
	if !*bundle {
		if *asJSON {
			if err := json.NewEncoder(stdout).Encode(map[string]any{"target": plan.Target, "include": plan.Include,
				"plan_digest": plan.Digest, "entries": plan.Entries, "warnings": plan.Warnings,
				"aliases": plan.Aliases, "notice": inspect.Notice}); err != nil {
				return 1
			}
			return 0
		}
		printInspectPlan(stdout, plan)
		return 0
	}

	if len(include) > 0 && *confirm != plan.Digest {
		if *confirm == "" {
			fmt.Fprintln(stderr, "inspect: confirm_required: review with the same --include, then pass --confirm <plan_digest>")
		} else {
			fmt.Fprintln(stderr, "inspect: plan_changed: review again (a running job's log grows; retry after it ends)")
		}
		return 1
	}
	now := time.Now()
	if *output == "" {
		*output = inspect.DefaultName(plan.Target, now)
		if *format != "dir" {
			*output += "." + *format
		}
	}
	if err := plan.Write(ctx, *format, *output, now); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	printInspectPlan(stdout, plan)
	fmt.Fprintf(stdout, "Bundle written to %s\n", *output)
	return 0
}

func printInspectPlan(w io.Writer, p *inspect.Plan) {
	fmt.Fprintf(w, "Target: %s %s\n", p.Target.Kind, p.Target.ID)
	for _, e := range p.Entries {
		fmt.Fprintf(w, "  %-18s %s", e.State, e.Path)
		if e.State == inspect.StateIncluded {
			fmt.Fprintf(w, "  %d bytes", e.Size)
		}
		if e.Reason != "" {
			fmt.Fprintf(w, "  (%s)", e.Reason)
		}
		if e.RawTruncated {
			fmt.Fprint(w, "  raw_truncated")
		}
		if e.OutputTruncated {
			fmt.Fprint(w, "  output_truncated")
		}
		for _, rule := range slices.Sorted(maps.Keys(e.Redactions)) {
			fmt.Fprintf(w, "  %s=%d", rule, e.Redactions[rule])
		}
		if len(e.Notes) > 0 {
			fmt.Fprintf(w, "  [%s]", strings.Join(e.Notes, ","))
		}
		fmt.Fprintln(w)
	}
	for _, alias := range slices.Sorted(maps.Keys(p.Aliases)) {
		fmt.Fprintf(w, "  alias %s = %s\n", alias, p.Aliases[alias])
	}
	for _, warning := range p.Warnings {
		fmt.Fprintf(w, "Warning: %s\n", warning)
	}
	fmt.Fprintf(w, "plan_digest: %s\n%s\n", p.Digest, inspect.Notice)
}
