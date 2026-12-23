package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// runWorktree manages the fleet's managed worktrees through the HTTP API (docs/28).
func runWorktree(args []string, stdout, stderr io.Writer) int {
	usage := func(w io.Writer) {
		fmt.Fprintln(w, "Usage (talks to the HTTP API; token from $QUOTA_FLEET_TOKEN, URL from $QUOTA_FLEET_API_URL or --url):")
		fmt.Fprintln(w, "  quota-fleet worktree list [--state reserved|present|removing|removed] [--url URL]")
		fmt.Fprintln(w, "  quota-fleet worktree show <id> [--url URL]")
		fmt.Fprintln(w, "  quota-fleet worktree cleanup <id> [--apply] [--url URL]   (without --apply: judge only)")
		fmt.Fprintln(w, "  quota-fleet worktree forget <id> [--url URL]              (after removing it by hand)")
	}
	if len(args) == 0 {
		usage(stderr)
		return 1
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		usage(stdout)
		return 0
	case "list", "show", "cleanup", "forget":
	default:
		fmt.Fprintf(stderr, "unknown worktree subcommand %q\n\n", sub)
		usage(stderr)
		return 1
	}
	fs, apiURL := newChainFlagSet("worktree "+sub, stderr)
	var state *string
	var apply *bool
	if sub == "list" {
		state = fs.String("state", "", "state filter")
		if err := fs.Parse(rest); err != nil {
			return 1
		}
		path := "/worktrees"
		if *state != "" {
			path += "?" + url.Values{"state": {*state}}.Encode()
		}
		return newChainClient(*apiURL).do(http.MethodGet, path, nil, stdout, stderr)
	}
	if sub == "cleanup" {
		apply = fs.Bool("apply", false, "remove the worktree when every check passes")
	}
	id, ok := chainIDArg(fs, rest, stderr)
	if !ok {
		return 1
	}
	client := newChainClient(*apiURL)
	path := "/worktrees/" + id
	switch sub {
	case "show":
		return client.do(http.MethodGet, path, nil, stdout, stderr)
	case "forget":
		return client.do(http.MethodPost, path+"/forget", nil, stdout, stderr)
	}
	request := map[string]any{"apply": *apply}
	if *apply {
		// The removal is bound to the generation the operator is looking at.
		var out, errOut strings.Builder
		if code := client.do(http.MethodGet, path, nil, &out, &errOut); code != 0 {
			fmt.Fprint(stderr, errOut.String())
			return code
		}
		var current struct {
			Generation int64 `json:"generation"`
		}
		if err := json.Unmarshal([]byte(out.String()), &current); err != nil {
			fmt.Fprintf(stderr, "worktree cleanup failed: %v\n", err)
			return 1
		}
		request["generation"] = current.Generation
	}
	body, _ := json.Marshal(request)
	// A removal can outlast the default request timeout.
	client.http.Timeout = 0
	return client.do(http.MethodPost, path+"/cleanup", body, stdout, stderr)
}
