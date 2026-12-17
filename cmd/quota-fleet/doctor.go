package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/doctor"
)

func runDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	// Suppress flag.FlagSet output so invalid CLI input fragments are never echoed (§5.1).
	fs.SetOutput(io.Discard)

	var (
		cfgPath     string
		dbPath      string
		apiURL      string
		jsonOut     bool
		strict      bool
		timeout     time.Duration
		probeHosts  bool
		probeAgents bool
		probeAPI    bool
		probeGitHub bool
		probeAll    bool
		probeRepos  bool
	)

	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "path to SQLite database (defaults to state_dir/fleet.db)")
	fs.BoolVar(&jsonOut, "json", false, "output machine-readable JSON")
	fs.BoolVar(&strict, "strict", false, "exit 2 when warnings are present and no failures occur")
	fs.DurationVar(&timeout, "timeout", doctor.DefaultTimeout, "per-probe timeout for explicit active probes")
	fs.StringVar(&apiURL, "url", "", "API base URL for --probe-api")
	fs.BoolVar(&probeHosts, "probe-hosts", false, "run explicit read-only host probes")
	fs.BoolVar(&probeAgents, "probe-agents", false, "run explicit read-only agent CLI probes")
	fs.BoolVar(&probeAPI, "probe-api", false, "probe running serve HTTP API (read-only endpoints only)")
	fs.BoolVar(&probeGitHub, "probe-github", false, "probe configured GitHub App API via GET only")
	fs.BoolVar(&probeRepos, "probe-github-repos", false, "also list App installation repositories with a temporary metadata:read token")
	fs.BoolVar(&probeAll, "probe-all", false, "enable all explicit read-only probes")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printDoctorUsage(stdout)
			return 0
		}
		fmt.Fprintln(stderr, "doctor: invalid CLI arguments; run quota-fleet doctor --help for usage")
		return 1
	}
	if fs.NArg() > 0 || timeout <= 0 {
		fmt.Fprintln(stderr, "doctor: invalid CLI arguments; run quota-fleet doctor --help for usage")
		return 1
	}

	if probeAll {
		probeHosts = true
		probeAgents = true
		probeAPI = true
		probeGitHub = true
	}

	// Not part of --probe-all: it mints a token.
	if probeRepos {
		probeGitHub = true
	}

	rep := doctor.Run(context.Background(), doctor.Options{
		ConfigPath:  cfgPath,
		DBPath:      dbPath,
		APIURL:      apiURL,
		ProbeHosts:  probeHosts,
		ProbeAgents: probeAgents,
		ProbeAPI:    probeAPI,
		ProbeGitHub: probeGitHub,

		ProbeGitHubRepos: probeRepos,
		Strict:           strict,
		Timeout:          timeout,
	})

	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintln(stderr, "doctor: failed to encode JSON report")
			return 1
		}
		return rep.Summary.ExitCode
	}

	renderDoctorHuman(stdout, rep)
	return rep.Summary.ExitCode
}

func printDoctorUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  quota-fleet doctor [options]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Options:")
	fmt.Fprintln(w, "  --config, -c <path>   path to fleet.yaml (default: $QUOTA_FLEET_CONFIG or fleet.yaml)")
	fmt.Fprintln(w, "  --db <path>           override SQLite database path")
	fmt.Fprintln(w, "  --json                output stable JSON (schema_version: 1)")
	fmt.Fprintln(w, "  --strict              exit 2 if warnings are present and no failures occur")
	fmt.Fprintln(w, "  --timeout <duration>  per-probe timeout (default: 10s)")
	fmt.Fprintln(w, "  --url <url>           API base URL for --probe-api")
	fmt.Fprintln(w, "  --probe-hosts         explicit read-only host probe")
	fmt.Fprintln(w, "  --probe-agents        explicit read-only agent CLI probe")
	fmt.Fprintln(w, "  --probe-api           explicit read-only HTTP API probe")
	fmt.Fprintln(w, "  --probe-github        explicit read-only GitHub App GET probe")
	fmt.Fprintln(w, "  --probe-github-repos  --probe-github plus publish App repositories (mints a metadata:read token)")
	fmt.Fprintln(w, "  --probe-all           enable all explicit read-only probes")
}

func renderDoctorHuman(w io.Writer, rep doctor.Report) {
	fmt.Fprintf(w, "quota-fleet doctor (%s/%s) at %s\n", rep.HostOS, rep.HostArch, rep.CheckedAt)
	for _, c := range rep.Checks {
		if c.Target != "" {
			fmt.Fprintf(w, "[%-4s] %s (%s) target=%s: %s\n", c.Status, c.ID, c.ReasonCode, c.Target, c.Message)
		} else {
			fmt.Fprintf(w, "[%-4s] %s (%s): %s\n", c.Status, c.ID, c.ReasonCode, c.Message)
		}
		if c.Hint != "" {
			fmt.Fprintf(w, "       hint: %s\n", c.Hint)
		}
	}
	fmt.Fprintf(w, "Summary: total=%d pass=%d warn=%d fail=%d skip=%d exit=%d\n",
		rep.Summary.Total, rep.Summary.Pass, rep.Summary.Warn, rep.Summary.Fail, rep.Summary.Skip, rep.Summary.ExitCode)
}
