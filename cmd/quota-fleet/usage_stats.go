package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
	"github.com/ypsilonmeister/quota-fleet/internal/usagestats"
)

// runUsageStats aggregates the consumption statistics from the DB without saving them.
func runUsageStats(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("usage stats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to fleet.yaml")
	dbPath := fs.String("db", "", "database path (default: the configured one)")
	asJSON := fs.Bool("json", false, "output as JSON")
	overlap := fs.String("overlap", "", "claimed-completed reproduces the study's overlap rule (reconciliation only)")
	until := fs.String("until", "", "ignore samples measured after this time (RFC3339)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "usage stats failed: %v\n", err)
		return 1
	}
	if fs.NArg() > 0 {
		return fail(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	if *overlap != "" && *overlap != usagestats.OverlapClaimedCompleted {
		return fail(fmt.Errorf("--overlap must be %s", usagestats.OverlapClaimedCompleted))
	}
	path := strings.TrimSpace(*cfgPath)
	if path == "" {
		path = resolveDefaultConfigPath()
	}
	cfg, err := config.Load(path)
	if err != nil {
		return fail(err)
	}
	sel := cfg.Chains.ModelSelection
	opts := usagestats.Options{Now: time.Now(), Window: sel.EffectiveWindow(), Pools: cfg.Pools, Overlap: *overlap}
	if *until != "" {
		if opts.Until, err = time.Parse(time.RFC3339, *until); err != nil {
			return fail(fmt.Errorf("--until: %w", err))
		}
		opts.Now = opts.Until
	}
	db := *dbPath
	if db == "" {
		db = cfg.DBPath()
	}
	if *overlap == usagestats.OverlapClaimedCompleted {
		opts.Window = 0 // the study used every sample
	}
	ctx := context.Background()
	st, err := store.Open(ctx, db, store.Options{InstanceID: cfg.InstanceID, Config: cfg})
	if err != nil {
		return fail(err)
	}
	defer st.Close()
	res, err := usagestats.Compute(ctx, st, opts)
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(res); err != nil {
			return fail(err)
		}
		return 0
	}
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "POOL\tAGENT\tMODEL\tEFFORT\tSTEP\tSOLO WEEKLY n/med/max\tSOLO SHORT\tALL WEEKLY\tALL SHORT")
	cell := func(s store.WindowStat) string { return fmt.Sprintf("%d/%g/%g", s.N, s.Median, s.Max) }
	for _, u := range res.Stats {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", u.Pool, u.Agent, u.Model, u.Effort, u.StepKind,
			cell(u.SoloWeekly), cell(u.SoloShort), cell(u.AllWeekly), cell(u.AllShort))
	}
	if err := w.Flush(); err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "jobs without a usable occupancy interval: %d\n", res.NoInterval)
	return 0
}
