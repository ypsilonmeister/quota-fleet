package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
)

// runProjects shows per-project consumption through GET /projects (docs/29).
func runProjects(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("projects", stderr)
	asJSON := fs.Bool("json", false, "format output as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: quota-fleet projects [--json] [--url URL]")
		return 1
	}
	var out, errOut strings.Builder
	if code := newChainClient(*apiURL).do(http.MethodGet, "/projects", nil, &out, &errOut); code != 0 {
		fmt.Fprint(stderr, strings.Replace(errOut.String(), "chain:", "projects:", 1))
		return code
	}
	if *asJSON {
		fmt.Fprint(stdout, out.String())
		return 0
	}
	var resp api.ProjectsResponse
	if err := json.Unmarshal([]byte(out.String()), &resp); err != nil {
		fmt.Fprintf(stderr, "projects: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "mode: %s\n", resp.Mode)
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PROJECT\tPOOL\tCAP\tUSED\tMIN\tMAX\tRESET_AT\tREACHED\tSTATUS\tRUNNING")
	for _, p := range resp.Projects {
		name, limit, reset := p.Project, "-", "-"
		if name == "" {
			name = "(unspecified)"
		}
		if p.WeeklyPercent != nil {
			limit = fmt.Sprintf("%g", *p.WeeklyPercent)
		}
		if p.ResetAt != nil {
			reset = p.ResetAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%.1f\t%.1f\t%.1f\t%s\t%t\t%s\t%d\n",
			name, p.Pool, limit, p.Used, p.UsedMin, p.UsedMax, reset, p.Reached, p.Status, p.Running)
	}
	for _, p := range resp.Pools {
		if p.Unattributed > 0 {
			fmt.Fprintf(w, "(no job)\t%s\t-\t%.1f\t-\t-\t-\tfalse\t%s\t0\n", p.Pool, p.Unattributed, p.Status)
		}
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintf(stderr, "projects: %v\n", err)
		return 1
	}
	return 0
}
