package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// rough commands are a thin HTTP layer over /rough-tasks (Issue #240).

func runRough(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printRoughUsage(stderr)
		return 1
	}
	switch args[0] {
	case "create":
		return runRoughCreate(args[1:], stdout, stderr)
	case "list":
		return runRoughList(args[1:], stdout, stderr)
	case "show", "get":
		return runRoughShow(args[1:], stdout, stderr)
	case "start":
		return runRoughStart(args[1:], stdout, stderr)
	case "pause":
		return runRoughPause(args[1:], stdout, stderr)
	case "prompt":
		return runRoughPrompt(args[1:], stdout, stderr)
	case "settings":
		return runRoughSettings(args[1:], stdout, stderr)
	case "item":
		return runRoughItem(args[1:], stdout, stderr)
	case "runs":
		return runRoughRuns(args[1:], stdout, stderr)
	case "run":
		return runRoughRunDetail(args[1:], stdout, stderr)
	case "delete":
		return runRoughDelete(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printRoughUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown rough subcommand %q\n\n", args[0])
		printRoughUsage(stderr)
		return 1
	}
}

func printRoughUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage (talks to the HTTP API; token from $QUOTA_FLEET_TOKEN, URL from $QUOTA_FLEET_API_URL or --url):")
	fmt.Fprintln(w, "  quota-fleet rough create --title TITLE --host HOST --workdir PATH [--agent A] [--model M] [--effort E] [--weight W] [--auto-start] [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough list [--status idle|running|quota_waiting|paused|stopped] [--limit N] [--cursor C] [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough show <task_id> [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough start <task_id> [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough pause <task_id> [--cancel-running] [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough prompt <task_id> --prompt TEXT [--title T] [--resume-todos] [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough settings <task_id> [--agent A] [--model M] [--effort E] [--new-session] [--handoff-note TEXT] [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough item add <task_id> --title TITLE [--body BODY] [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough item delete <task_id> <item_id> [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough runs <task_id> [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough run <task_id> <seq> [--include-files] [--url URL]")
	fmt.Fprintln(w, "  quota-fleet rough delete <task_id> [--force] [--url URL]")
}

func runRoughCreate(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough create", stderr)
	title := fs.String("title", "", "rough task title")
	host := fs.String("host", "", "target linux host name")
	workdir := fs.String("workdir", "", "absolute workdir path on host")
	agent := fs.String("agent", "", "optional agent name")
	model := fs.String("model", "", "optional model ID")
	pool := fs.String("pool", "", "optional quota pool")
	effort := fs.String("effort", "", "optional reasoning effort")
	weight := fs.String("weight", "", "optional auto-select weight (light|standard|heavy)")
	autoStart := fs.Bool("auto-start", false, "start immediately if items are provided")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	payload := map[string]any{
		"title":      strings.TrimSpace(*title),
		"host":       strings.TrimSpace(*host),
		"workdir":    strings.TrimSpace(*workdir),
		"agent":      strings.TrimSpace(*agent),
		"model":      strings.TrimSpace(*model),
		"pool":       strings.TrimSpace(*pool),
		"effort":     strings.TrimSpace(*effort),
		"weight":     strings.TrimSpace(*weight),
		"auto_start": *autoStart,
	}
	raw, _ := json.Marshal(payload)
	return newChainClient(*apiURL).do(http.MethodPost, "/rough-tasks", raw, stdout, stderr)
}

func runRoughList(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough list", stderr)
	status := fs.String("status", "", "filter by status")
	limit := fs.Int("limit", 0, "page size")
	cursor := fs.String("cursor", "", "pagination cursor")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	q := url.Values{}
	if strings.TrimSpace(*status) != "" {
		q.Set("status", strings.TrimSpace(*status))
	}
	if *limit > 0 {
		q.Set("limit", strconv.Itoa(*limit))
	}
	if strings.TrimSpace(*cursor) != "" {
		q.Set("cursor", strings.TrimSpace(*cursor))
	}
	path := "/rough-tasks"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return newChainClient(*apiURL).do(http.MethodGet, path, nil, stdout, stderr)
}

func runRoughShow(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough show", stderr)
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough show <task_id> [--url URL]")
		return 1
	}
	return newChainClient(*apiURL).do(http.MethodGet, "/rough-tasks/"+url.PathEscape(fs.Arg(0)), nil, stdout, stderr)
}

func runRoughStart(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough start", stderr)
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough start <task_id> [--url URL]")
		return 1
	}
	return newChainClient(*apiURL).do(http.MethodPost, "/rough-tasks/"+url.PathEscape(fs.Arg(0))+"/start", nil, stdout, stderr)
}

func runRoughPause(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough pause", stderr)
	cancelRunning := fs.Bool("cancel-running", false, "cancel currently running job")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough pause <task_id> [--cancel-running] [--url URL]")
		return 1
	}
	raw, _ := json.Marshal(map[string]any{"cancel_running": *cancelRunning})
	return newChainClient(*apiURL).do(http.MethodPost, "/rough-tasks/"+url.PathEscape(fs.Arg(0))+"/pause", raw, stdout, stderr)
}

func runRoughPrompt(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough prompt", stderr)
	prompt := fs.String("prompt", "", "manual prompt text")
	title := fs.String("title", "", "optional short title")
	resumeTodos := fs.Bool("resume-todos", false, "also continue pending Todo items after this prompt")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough prompt <task_id> --prompt TEXT [--title T] [--resume-todos] [--url URL]")
		return 1
	}
	payload := map[string]any{
		"prompt": *prompt,
		"title":  *title,
	}
	if *resumeTodos {
		payload["resume_todos"] = true
	}
	raw, _ := json.Marshal(payload)
	return newChainClient(*apiURL).do(http.MethodPost, "/rough-tasks/"+url.PathEscape(fs.Arg(0))+"/prompt", raw, stdout, stderr)
}

func runRoughSettings(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough settings", stderr)
	agent := fs.String("agent", "", "agent name")
	model := fs.String("model", "", "model ID")
	effort := fs.String("effort", "", "reasoning effort")
	newSession := fs.Bool("new-session", false, "start a new session (required when switching providers)")
	handoffNote := fs.String("handoff-note", "", "manual handoff note for the new session")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough settings <task_id> [--agent A] [--model M] [--effort E] [--new-session] [--handoff-note TEXT] [--url URL]")
		return 1
	}
	payload := map[string]any{"new_session": *newSession}
	if *agent != "" {
		payload["agent"] = *agent
	}
	if *model != "" {
		payload["model"] = *model
	}
	if *effort != "" {
		payload["effort"] = *effort
	}
	if *handoffNote != "" {
		payload["handoff_note"] = *handoffNote
	}
	raw, _ := json.Marshal(payload)
	return newChainClient(*apiURL).do(http.MethodPatch, "/rough-tasks/"+url.PathEscape(fs.Arg(0))+"/settings", raw, stdout, stderr)
}

func runRoughItem(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough item <add|delete> ...")
		return 1
	}
	switch args[0] {
	case "add":
		fs, apiURL := newChainFlagSet("rough item add", stderr)
		title := fs.String("title", "", "item title")
		body := fs.String("body", "", "item body")
		if err := fs.Parse(args[1:]); err != nil {
			return 1
		}
		if fs.NArg() != 1 {
			fmt.Fprintln(stderr, "Usage: quota-fleet rough item add <task_id> --title TITLE [--body BODY] [--url URL]")
			return 1
		}
		raw, _ := json.Marshal(map[string]any{"title": *title, "body": *body})
		return newChainClient(*apiURL).do(http.MethodPost, "/rough-tasks/"+url.PathEscape(fs.Arg(0))+"/items", raw, stdout, stderr)
	case "delete":
		fs, apiURL := newChainFlagSet("rough item delete", stderr)
		if err := fs.Parse(args[1:]); err != nil {
			return 1
		}
		if fs.NArg() != 2 {
			fmt.Fprintln(stderr, "Usage: quota-fleet rough item delete <task_id> <item_id> [--url URL]")
			return 1
		}
		return newChainClient(*apiURL).do(http.MethodDelete, "/rough-tasks/"+url.PathEscape(fs.Arg(0))+"/items/"+url.PathEscape(fs.Arg(1)), nil, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown rough item subcommand %q\n", args[0])
		return 1
	}
}

func runRoughRuns(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough runs", stderr)
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough runs <task_id> [--url URL]")
		return 1
	}
	return newChainClient(*apiURL).do(http.MethodGet, "/rough-tasks/"+url.PathEscape(fs.Arg(0))+"/runs", nil, stdout, stderr)
}

func runRoughRunDetail(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough run", stderr)
	includeFiles := fs.Bool("include-files", false, "inline non-git changed file contents")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 2 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough run <task_id> <seq> [--include-files] [--url URL]")
		return 1
	}
	p := "/rough-tasks/" + url.PathEscape(fs.Arg(0)) + "/runs/" + url.PathEscape(fs.Arg(1))
	if *includeFiles {
		p += "?include_file_contents=true"
	}
	return newChainClient(*apiURL).do(http.MethodGet, p, nil, stdout, stderr)
}

func runRoughDelete(args []string, stdout, stderr io.Writer) int {
	fs, apiURL := newChainFlagSet("rough delete", stderr)
	force := fs.Bool("force", false, "force delete even if active")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: quota-fleet rough delete <task_id> [--force] [--url URL]")
		return 1
	}
	p := "/rough-tasks/" + url.PathEscape(fs.Arg(0))
	if *force {
		p += "?force=true"
	}
	return newChainClient(*apiURL).do(http.MethodDelete, p, nil, stdout, stderr)
}
