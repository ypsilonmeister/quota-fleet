package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// integration commands are a thin HTTP layer over /integration (docs/30). There is no
// command that merges a pull request.

func runIntegration(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printIntegrationUsage(stderr)
		return 1
	}
	switch args[0] {
	case "list":
		fs, apiURL := newChainFlagSet("integration list", stderr)
		repo := fs.String("repo", "", "owner/repo filter")
		if err := fs.Parse(args[1:]); err != nil {
			return 1
		}
		return newChainClient(*apiURL).do(http.MethodGet, "/integration"+repoQuery(*repo), nil, stdout, stderr)
	case "move", "park", "retry", "withdraw":
		return runIntegrationChange(args[0], args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printIntegrationUsage(stdout)
		return 0
	}
	fmt.Fprintf(stderr, "unknown integration subcommand %q\n\n", args[0])
	printIntegrationUsage(stderr)
	return 1
}

func repoQuery(repo string) string {
	if repo == "" {
		return ""
	}
	return "?" + url.Values{"repo": {repo}}.Encode()
}

func runIntegrationChange(op string, args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("integration "+op, stderr)
	revision := fs.Int("revision", 0, "entry revision from integration list")
	var before *int64
	var last *bool
	if op == "move" {
		before = fs.Int64("before", 0, "put the entry before this entry ID")
		last = fs.Bool("last", false, "put the entry last")
	}
	id, ok := chainIDArg(fs, args, stderr)
	if !ok {
		return 1
	}
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 || *revision <= 0 {
		fmt.Fprintf(stderr, "integration %s: an entry ID and --revision are required\n", op)
		return 1
	}
	body := map[string]any{"revision": *revision}
	if op == "move" {
		if *before > 0 {
			body["before"] = *before
		}
		if *last {
			body["last"] = true
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		fmt.Fprintf(stderr, "integration %s: %v\n", op, err)
		return 1
	}
	return newChainClient(*apiURL).do(http.MethodPost, "/integration/entries/"+id+"/"+op, raw, stdout, stderr)
}

func printIntegrationUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage (talks to the HTTP API like the chain commands):")
	fmt.Fprintln(w, "  quota-fleet integration list [--repo owner/repo] [--url URL]")
	fmt.Fprintln(w, "  quota-fleet integration move <entry_id> --revision N (--before ID | --last) [--url URL]")
	fmt.Fprintln(w, "  quota-fleet integration park|retry|withdraw <entry_id> --revision N [--url URL]")
}
