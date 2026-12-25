package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/criteria"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func runJob(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printJobUsage(stderr)
		return 1
	}

	switch args[0] {
	case "create":
		return runJobCreate(args[1:], stdout, stderr)
	case "list":
		return runJobList(args[1:], stdout, stderr)
	case "explain":
		return runJobExplain(args[1:], stdout, stderr)
	case "get":
		return runJobGet(args[1:], stdout, stderr)
	case "cancel":
		return runJobCancel(args[1:], stdout, stderr)
	case "requeue":
		return runJobRequeue(args[1:], stdout, stderr)
	case "release-workspace":
		return runJobReleaseWorkspace(args[1:], stdout, stderr)
	case "resolve-stopped":
		return runJobResolveStopped(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printJobUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown job subcommand %q\n\n", args[0])
		printJobUsage(stderr)
		return 1
	}
}

func printJobUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  quota-fleet job create --title <title> [--agent ...] [--host ...] [--workdir ...] [--instructions ...] [--acceptance ...] [--request-id ...] [--parent <id>] [--target-ref ...] [--model ...] [--pool ...] [--project ...] [--priority urgent|normal|background] [--draft] [--supersede-key key] [--url URL] [--config fleet.yaml] [--direct [--db path]]")
	fmt.Fprintln(w, "  quota-fleet job list --status <status> [--limit N] [--cursor ID] [--db path] [--config fleet.yaml]")
	fmt.Fprintln(w, "  quota-fleet job explain <id> | --held-id <held_id> [--json] [--url URL] [--config fleet.yaml]")
	fmt.Fprintln(w, "  quota-fleet job get <id> [--db path] [--config fleet.yaml]")
	fmt.Fprintln(w, "  quota-fleet job cancel <id> [--reason ...] [--db path] [--config fleet.yaml]")
	fmt.Fprintln(w, "  quota-fleet job requeue <id> [--db path] [--config fleet.yaml]")
	fmt.Fprintln(w, "  quota-fleet job release-workspace <id> --hold-id <id> [--url URL] [--config fleet.yaml]")
	fmt.Fprintln(w, "  quota-fleet job resolve-stopped <id> [--token CLAIM_TOKEN] [--url URL] [--config fleet.yaml] [--db path]")
}

func openLocalStore(ctx context.Context, cfgPath, dbPath string) (*store.Store, string, error) {
	var instanceID string
	cfg, loadErr := config.Load(cfgPath)
	if dbPath == "" {
		if loadErr != nil {
			return nil, "", loadErr
		}
		dbPath = cfg.DBPath()
		instanceID = cfg.InstanceID
	}

	st, err := store.Open(ctx, dbPath, store.Options{InstanceID: instanceID, Config: cfg})
	if err != nil {
		return nil, "", fmt.Errorf("open store %q: %w", dbPath, err)
	}

	if instanceID != "" {
		if err := st.VerifyInstanceID(ctx, instanceID); err != nil && !errors.Is(err, store.ErrNotFound) {
			_ = st.Close()
			return nil, "", fmt.Errorf("instance_id check failed: %w", err)
		}
	}
	return st, dbPath, nil
}

func runJobCreate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job create", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		cfgPath      string
		dbPath       string
		title        string
		agent        string
		host         string
		workdir      string
		instructions string
		acceptance   string
		requestID    string
		parentID     int64
		targetRef    string
		model        string
		pool         string
		project      string
		draft        bool
		direct       bool
		apiURL       string
		priority     string
		supersedeKey string
	)

	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "override SQLite database path (requires --direct)")
	fs.BoolVar(&direct, "direct", false, "write to SQLite, bypassing Quota Gate and Selector")
	fs.StringVar(&apiURL, "url", "", "quota-fleet HTTP API URL (overrides QUOTA_FLEET_API_URL; not allowed with --direct)")
	fs.StringVar(&title, "title", "", "job title (required)")
	fs.StringVar(&agent, "agent", "", "agent name")
	fs.StringVar(&host, "host", "", "target worker host")
	fs.StringVar(&workdir, "workdir", "", "absolute working directory on the host (~ and relative paths are rejected; empty uses <workdir_root>/job-<id>)")
	fs.StringVar(&instructions, "instructions", "", "job instructions")
	fs.StringVar(&acceptance, "acceptance", "", "acceptance criteria")
	fs.StringVar(&requestID, "request-id", "", "idempotency request_id (auto-generated if omitted)")
	fs.Int64Var(&parentID, "parent", 0, "parent job ID")
	fs.StringVar(&targetRef, "target-ref", "", "target git ref/branch")
	fs.StringVar(&model, "model", "", "model name")
	fs.StringVar(&pool, "pool", "", "quota pool name")
	fs.BoolVar(&draft, "draft", false, "create job in draft status")
	fs.StringVar(&project, "project", "", "project for quota attribution and per-project limits (docs/29; inherited from --parent)")
	fs.StringVar(&priority, "priority", "", "urgent, normal or background (urgent needs the operate scope)")
	fs.StringVar(&supersedeKey, "supersede-key", "", "cancel older unstarted registrations with the same key (docs/20)")

	if err := fs.Parse(args); err != nil {
		return 1
	}

	if strings.TrimSpace(title) == "" {
		fmt.Fprintln(stderr, "job create failed: --title is required")
		return 1
	}
	if parentID < 0 {
		fmt.Fprintf(stderr, "job create failed: invalid --parent %d\n", parentID)
		return 1
	}
	if strings.TrimSpace(requestID) == "" {
		gen, err := generateCLIRequestID()
		if err != nil {
			fmt.Fprintf(stderr, "job create failed: generate request-id: %v\n", err)
			return 1
		}
		requestID = gen
	}

	ctx := context.Background()
	params := store.CreateJobParams{
		RequestID:          requestID,
		Title:              title,
		Draft:              draft,
		Agent:              agent,
		Host:               host,
		Workdir:            workdir,
		TargetRef:          targetRef,
		Instructions:       instructions,
		AcceptanceCriteria: acceptance,
		Model:              model,
		Pool:               pool,
		Project:            project,
		Priority:           priority,
		SupersedeKey:       supersedeKey,
	}
	if parentID > 0 {
		p := parentID
		params.ParentID = &p
	}

	if !direct {
		if dbPath != "" {
			fmt.Fprintln(stderr, "job create failed: --db requires --direct")
			return 1
		}
		if err := createJobViaAPI(ctx, cfgPath, jobConfigExplicit(fs), apiURL, params, stdout); err != nil {
			fmt.Fprintf(stderr, "job create failed: %v\n", err)
			return 1
		}
		return 0
	}

	if strings.TrimSpace(apiURL) != "" {
		fmt.Fprintln(stderr, "job create failed: --url cannot be combined with --direct")
		return 1
	}

	st, _, err := openLocalStore(ctx, cfgPath, dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "job create failed: %v\n", err)
		return 1
	}
	defer st.Close()

	// Issue #34: --direct bypasses the API, so the workdir is checked here with the same
	// rule as POST /jobs. Without a readable fleet.yaml the host's OS is unknown and either
	// absolute form is accepted. Like POST /jobs, a request_id that already names a job
	// keeps returning that job (review r1). The lookup uses the key store.CreateJob uses,
	// the request_id as sent (review r2); a lookup error is reported, not skipped.
	localCfg, _ := config.Load(cfgPath)
	// docs/28: the same scan as POST /jobs, with the same resend rule.
	withhold, err := checkDirectSecrets(ctx, st, localCfg, params, stderr)
	if err != nil {
		if _, gerr := st.GetJobByExactRequestID(ctx, requestID); gerr != nil {
			if !errors.Is(gerr, store.ErrNotFound) {
				err = gerr
			}
			fmt.Fprintf(stderr, "job create failed: %v\n", err)
			return 1
		}
	}
	if err := store.ValidateWorkdir(store.WorkdirOSForHost(localCfg, host), workdir); err != nil {
		if _, gerr := st.GetJobByExactRequestID(ctx, requestID); gerr != nil {
			if !errors.Is(gerr, store.ErrNotFound) {
				err = gerr
			}
			fmt.Fprintf(stderr, "job create failed: %v\n", err)
			return 1
		}
	}
	// Issue #232: validate acceptance_criteria with the same grammar and resend rule as POST /jobs.
	if err := criteria.Validate(params.AcceptanceCriteria); err != nil {
		if _, gerr := st.GetJobByExactRequestID(ctx, requestID); gerr != nil {
			msg := err.Error()
			var se *criteria.SyntaxError
			if withhold && errors.As(err, &se) {
				msg = se.RedactedError()
			}
			if !errors.Is(gerr, store.ErrNotFound) {
				msg = gerr.Error()
			}
			fmt.Fprintf(stderr, "job create failed: %s\n", msg)
			return 1
		}
	}

	// docs/29: same rules as POST /jobs for an explicit and an inherited project.
	if params.Project != "" {
		params.Project = strings.TrimSpace(params.Project)
		declared := localCfg != nil && config.ProjectAllowed(params.Project, localCfg.Quota.ProjectBudget.EffectiveMode(), localCfg.Projects, localCfg.Scheduling.ProjectLimits)
		if !declared {
			if _, gerr := st.GetJobByExactRequestID(ctx, requestID); gerr != nil {
				fmt.Fprintf(stderr, "job create failed: unknown project %q (declare it in projects)\n", params.Project)
				return 1
			}
		}
	} else if params.ParentID != nil {
		if parent, gerr := st.GetJob(ctx, *params.ParentID); gerr == nil {
			params.Project, params.ProjectInherited = parent.Project, true
		}
	}

	fmt.Fprintln(stderr, "WARNING: --direct writes to the local SQLite store and bypasses the Quota Gate and Selector")
	job, created, err := st.CreateJob(ctx, params)
	if err != nil {
		fmt.Fprintf(stderr, "job create failed: %v\n", err)
		return 1
	}

	printCreatedJob(stdout, job.ID, string(job.Status), job.Title, job.RequestID, created)
	fmt.Fprintln(stdout, "  --direct: bypassed Quota Gate and Selector")
	return 0
}

// createJobViaAPI registers the job through POST /jobs so the server applies the same
// Quota Gate and Selector as API/UI registration. It never falls back to the local store.
// URL: --url > $QUOTA_FLEET_API_URL > api.listen in fleet.yaml > default.
// Token: $QUOTA_FLEET_TOKEN > legacy api.token in fleet.yaml (no flag, to keep it out of argv).
func createJobViaAPI(ctx context.Context, cfgPath string, explicitConfig bool, apiURL string, params store.CreateJobParams, stdout io.Writer) error {
	resp, err := postJobJSON(ctx, cfgPath, explicitConfig, apiURL, "/jobs", api.CreateJobRequest{
		RequestID: params.RequestID, Title: params.Title, Draft: params.Draft,
		Agent: params.Agent, Host: params.Host, Workdir: params.Workdir,
		TargetRef: params.TargetRef, Instructions: params.Instructions,
		AcceptanceCriteria: params.AcceptanceCriteria, ParentID: params.ParentID,
		Model: params.Model, Pool: params.Pool, SupersedeKey: params.SupersedeKey,
		Project: params.Project, Priority: params.Priority,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	dec := json.NewDecoder(io.LimitReader(resp.Body, 8<<20))
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var result api.CreateJobResponse
		if err := dec.Decode(&result); err != nil {
			return fmt.Errorf("decode POST /jobs response: %w", err)
		}
		if result.Job == nil || result.Job.ID <= 0 {
			return errors.New("POST /jobs response is missing a valid job ID")
		}
		job := result.Job
		printCreatedJob(stdout, job.ID, job.Status, job.Title, job.RequestID, result.Created)
		printWorkspaceBlocker(stdout, job.WorkspaceConflict)
		printSchedulingWarning(stdout, result.Warnings, params.Project)
	case http.StatusAccepted:
		var result api.HoldJobResponse
		if err := dec.Decode(&result); err != nil {
			return fmt.Errorf("decode POST /jobs hold response: %w", err)
		}
		if result.HeldID == "" {
			return errors.New("POST /jobs hold response is missing held_id")
		}
		verb := "job held by Quota Gate"
		if !result.Created {
			verb = "job already held by Quota Gate"
		}
		requestID := strings.TrimSpace(params.RequestID)
		fmt.Fprintf(stdout, "%s\n  held_id: %s\n", verb, result.HeldID)
		if result.Held != nil {
			if result.Held.Reason != "" {
				fmt.Fprintf(stdout, "  reason: %s\n", result.Held.Reason)
			}
			if result.Held.RequestID != "" {
				requestID = result.Held.RequestID
			}
		}
		fmt.Fprintf(stdout, "  request_id: %s\n", requestID)
		if result.Held != nil {
			printWorkspaceBlocker(stdout, result.Held.WorkspaceConflict)
		}
		printSchedulingWarning(stdout, result.Warnings, params.Project)
	default:
		return jobAPIResponseError("/jobs", resp)
	}
	return nil
}

func printSchedulingWarning(w io.Writer, warnings []string, project string) {
	if slices.Contains(warnings, "project_not_configured") {
		fmt.Fprintf(w, "  warning: project %q has no limit in fleet.yaml (project_not_configured)\n", project)
	}
}

func jobConfigExplicit(fs *flag.FlagSet) bool {
	explicit := os.Getenv("QUOTA_FLEET_CONFIG") != ""
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" || f.Name == "c" {
			explicit = true
		}
	})
	return explicit
}

func jobAPIConnection(cfgPath string, explicitConfig bool, apiURL string) (string, string, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil && (explicitConfig || !errors.Is(err, os.ErrNotExist)) {
		return "", "", err
	}
	apiURL = strings.TrimSpace(apiURL)
	if apiURL == "" {
		apiURL = strings.TrimSpace(os.Getenv("QUOTA_FLEET_API_URL"))
	}
	token := strings.TrimSpace(os.Getenv("QUOTA_FLEET_TOKEN"))
	if cfg != nil {
		if apiURL == "" {
			addr := cfg.API.ListenAddr()
			if host, port, err := net.SplitHostPort(addr); err == nil && (host == "" || net.ParseIP(host).IsUnspecified()) {
				addr = net.JoinHostPort("localhost", port)
			}
			apiURL = "http://" + addr
		}
		if token == "" {
			token = strings.TrimSpace(cfg.API.Token)
		}
	}
	if apiURL == "" {
		apiURL = "http://" + config.DefaultAPIListen
	}

	return apiURL, token, nil
}

func postJobJSON(ctx context.Context, cfgPath string, explicitConfig bool, apiURL, path string, payload any) (*http.Response, error) {
	apiURL, token, err := jobAPIConnection(cfgPath, explicitConfig, apiURL)
	if err != nil {
		return nil, err
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(apiURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach API (POST %s): %w", path, err)
	}
	return resp, nil
}

func jobAPIResponseError(path string, resp *http.Response) error {
	dec := json.NewDecoder(io.LimitReader(resp.Body, 8<<20))
	var result api.ErrorResponse
	if err := dec.Decode(&result); err == nil && result.Error != "" {
		return fmt.Errorf("POST %s returned HTTP %d: %s", path, resp.StatusCode, result.Error)
	}
	return fmt.Errorf("POST %s returned HTTP %d", path, resp.StatusCode)
}

func printCreatedJob(w io.Writer, id int64, status, title, requestID string, created bool) {
	verb := "created"
	if !created {
		verb = "existing"
	}
	fmt.Fprintf(w, "%s job #%d [%s] %s\n", verb, id, status, title)
	fmt.Fprintf(w, "  request_id: %s\n", requestID)
}

func runJobList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job list", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		cfgPath   string
		dbPath    string
		statusStr string
		limit     int
		cursor    int64
		desc      bool
	)
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "override SQLite database path")
	fs.StringVar(&statusStr, "status", "", "job status filter (required)")
	fs.IntVar(&limit, "limit", 0, "maximum number of jobs to return")
	fs.Int64Var(&cursor, "cursor", 0, "pagination cursor (job ID)")
	fs.BoolVar(&desc, "desc", false, "order descending by ID")

	if err := fs.Parse(args); err != nil {
		return 1
	}

	status := store.Status(strings.TrimSpace(statusStr))
	if !status.Valid() {
		fmt.Fprintf(stderr, "job list failed: valid --status is required (got %q)\n", statusStr)
		return 1
	}

	ctx := context.Background()
	st, _, err := openLocalStore(ctx, cfgPath, dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "job list failed: %v\n", err)
		return 1
	}
	defer st.Close()

	page, err := st.ListJobs(ctx, store.ListJobsFilter{
		Status:     status,
		Cursor:     cursor,
		Limit:      limit,
		Descending: desc,
	})
	if err != nil {
		fmt.Fprintf(stderr, "job list failed: %v\n", err)
		return 1
	}

	if len(page.Jobs) == 0 {
		fmt.Fprintf(stdout, "no jobs with status %s\n", status)
		return 0
	}

	for _, j := range page.Jobs {
		blocker, err := st.WorkspaceConflict(ctx, j)
		if err != nil {
			fmt.Fprintf(stderr, "job list failed: %v\n", err)
			return 1
		}
		var meta []string
		if j.Agent != "" {
			meta = append(meta, "agent="+j.Agent)
		}
		if j.Host != "" {
			meta = append(meta, "host="+j.Host)
		}
		if len(meta) > 0 {
			fmt.Fprintf(stdout, "#%d\t%-9s\t%s\t(%s)\n", j.ID, j.Status, j.Title, strings.Join(meta, ", "))
		} else {
			fmt.Fprintf(stdout, "#%d\t%-9s\t%s\n", j.ID, j.Status, j.Title)
		}
		printWorkspaceBlocker(stdout, blocker)
	}
	if page.HasMore {
		fmt.Fprintf(stdout, "next_cursor: %d\n", page.NextCursor)
	}
	return 0
}

func runJobGet(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job get", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		cfgPath string
		dbPath  string
	)
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "override SQLite database path")

	jobID, err := parseIDAndFlags(fs, args)
	if err != nil {
		fmt.Fprintf(stderr, "job get failed: %v\n", err)
		return 1
	}

	ctx := context.Background()
	st, _, err := openLocalStore(ctx, cfgPath, dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "job get failed: %v\n", err)
		return 1
	}
	defer st.Close()

	job, err := st.GetJob(ctx, jobID)
	if err != nil {
		fmt.Fprintf(stderr, "job get failed: %v\n", err)
		return 1
	}

	blocker, err := st.WorkspaceConflict(ctx, job)
	if err != nil {
		fmt.Fprintf(stderr, "job get failed: %v\n", err)
		return 1
	}
	var overlap *store.UsageOverlap
	if store.ComputeUsageDelta(job.UsageStart, job.UsageEnd) != nil {
		if overlap, err = st.UsageOverlap(ctx, job); err != nil {
			fmt.Fprintf(stderr, "job get failed: %v\n", err)
			return 1
		}
	}
	printJobDetails(stdout, job)
	printUsageOverlap(stdout, overlap)
	printWorkspaceBlocker(stdout, blocker)
	return 0
}

func runJobCancel(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job cancel", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		cfgPath string
		dbPath  string
		reason  string
	)
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "override SQLite database path")
	fs.StringVar(&reason, "reason", "", "cancellation reason")

	jobID, err := parseIDAndFlags(fs, args)
	if err != nil {
		fmt.Fprintf(stderr, "job cancel failed: %v\n", err)
		return 1
	}

	ctx := context.Background()
	st, _, err := openLocalStore(ctx, cfgPath, dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "job cancel failed: %v\n", err)
		return 1
	}
	defer st.Close()

	res, err := st.Cancel(ctx, jobID, reason)
	if err != nil {
		fmt.Fprintf(stderr, "job cancel failed: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "cancelled job #%d [%s] %s\n", res.Job.ID, res.Job.Status, res.Job.Title)
	if len(res.CancelledChildIDs) > 0 {
		fmt.Fprintf(stdout, "  cancelled_children: %v\n", res.CancelledChildIDs)
	}
	return 0
}

func runJobRequeue(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job requeue", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		cfgPath string
		dbPath  string
	)
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "override SQLite database path")

	jobID, err := parseIDAndFlags(fs, args)
	if err != nil {
		fmt.Fprintf(stderr, "job requeue failed: %v\n", err)
		return 1
	}

	ctx := context.Background()
	st, _, err := openLocalStore(ctx, cfgPath, dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "job requeue failed: %v\n", err)
		return 1
	}
	defer st.Close()

	job, err := st.Requeue(ctx, jobID)
	if err != nil {
		fmt.Fprintf(stderr, "job requeue failed: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "requeued job #%d [%s] %s\n", job.ID, job.Status, job.Title)
	return 0
}

func runJobReleaseWorkspace(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job release-workspace", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfgPath, apiURL, holdID string
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&apiURL, "url", "", "quota-fleet HTTP API URL (overrides QUOTA_FLEET_API_URL)")
	fs.StringVar(&holdID, "hold-id", "", "workspace hold ID shown on the blocked job (required)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quota-fleet job release-workspace <owner-job-id> --hold-id <id> [flags]")
		fmt.Fprintln(stderr, "Verify that the owning attempt and its launch operation have stopped before releasing its workspace.")
		fmt.Fprintln(stderr, "The command releases the database hold only.")
		fs.PrintDefaults()
	}

	jobID, err := parseIDAndFlags(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "job release-workspace failed: %v\n", err)
		return 1
	}
	if strings.TrimSpace(holdID) == "" {
		fmt.Fprintln(stderr, "job release-workspace failed: --hold-id is required")
		return 1
	}

	path := fmt.Sprintf("/jobs/%d/release-workspace", jobID)
	resp, err := postJobJSON(context.Background(), cfgPath, jobConfigExplicit(fs), apiURL, path, api.ReleaseWorkspaceRequest{HoldID: holdID})
	if err != nil {
		fmt.Fprintf(stderr, "job release-workspace failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		fmt.Fprintf(stderr, "job release-workspace failed: %v\n", jobAPIResponseError(path, resp))
		return 1
	}
	fmt.Fprintf(stdout, "released workspace hold %s for job #%d\n", holdID, jobID)
	return 0
}

// runJobResolveStopped declares that the attempt of a claimed job is stopped (the launch could
// not be confirmed, see `job explain` launch_unconfirmed). The operator is responsible: if the
// agent still runs on the worker, the next attempt will run beside it.
func runJobResolveStopped(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("job resolve-stopped", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfgPath, dbPath, apiURL, token string
	fs.StringVar(&cfgPath, "config", resolveDefaultConfigPath(), "path to fleet.yaml")
	fs.StringVar(&cfgPath, "c", resolveDefaultConfigPath(), "path to fleet.yaml (shorthand)")
	fs.StringVar(&dbPath, "db", "", "override SQLite database path (used to read the claim token)")
	fs.StringVar(&apiURL, "url", "", "quota-fleet HTTP API URL (overrides QUOTA_FLEET_API_URL)")
	fs.StringVar(&token, "token", "", "claim token of the attempt (default: the job's current claim)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: quota-fleet job resolve-stopped <id> [flags]")
		fmt.Fprintln(stderr, "Declare that the claimed attempt is no longer running on its worker and requeue the job.")
		fmt.Fprintln(stderr, "Verify this on the worker first: the next attempt does not wait for the old one.")
		fs.PrintDefaults()
	}

	jobID, err := parseIDAndFlags(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "job resolve-stopped failed: %v\n", err)
		return 1
	}
	ctx := context.Background()
	if strings.TrimSpace(token) == "" {
		st, _, err := openLocalStore(ctx, cfgPath, dbPath)
		if err != nil {
			fmt.Fprintf(stderr, "job resolve-stopped failed: %v\n", err)
			return 1
		}
		job, err := st.GetJob(ctx, jobID)
		_ = st.Close()
		if err != nil {
			fmt.Fprintf(stderr, "job resolve-stopped failed: %v\n", err)
			return 1
		}
		token = job.ClaimedBy
	}
	if strings.TrimSpace(token) == "" {
		fmt.Fprintln(stderr, "job resolve-stopped failed: the job has no claim")
		return 1
	}
	path := fmt.Sprintf("/jobs/%d/resolve-stopped-claim", jobID)
	resp, err := postJobJSON(ctx, cfgPath, jobConfigExplicit(fs), apiURL, path, map[string]string{"token": token})
	if err != nil {
		fmt.Fprintf(stderr, "job resolve-stopped failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(stderr, "job resolve-stopped failed: %v\n", jobAPIResponseError(path, resp))
		return 1
	}
	fmt.Fprintf(stdout, "declared the attempt of job #%d stopped; the job is requeued\n", jobID)
	return 0
}

// parseIDAndFlags allows both `<id> [--flags...]` and `[--flags...] <id>`.
func parseIDAndFlags(fs *flag.FlagSet, args []string) (int64, error) {
	var idRaw string
	flagArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		idRaw = args[0]
		flagArgs = args[1:]
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 0, err
	}
	if idRaw == "" {
		if fs.NArg() == 0 {
			return 0, errors.New("job id is required")
		}
		idRaw = fs.Arg(0)
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(idRaw, "#"), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid job id %q", idRaw)
	}
	return id, nil
}

func printJobDetails(w io.Writer, j *store.Job) {
	fmt.Fprintf(w, "id:          %d\n", j.ID)
	fmt.Fprintf(w, "status:      %s\n", j.Status)
	fmt.Fprintf(w, "title:       %s\n", j.Title)
	fmt.Fprintf(w, "request_id:  %s\n", j.RequestID)
	if j.Agent != "" {
		fmt.Fprintf(w, "agent:       %s\n", j.Agent)
	}
	if j.Host != "" {
		fmt.Fprintf(w, "host:        %s\n", j.Host)
	}
	if j.Workdir != "" {
		fmt.Fprintf(w, "workdir:     %s\n", j.Workdir)
	}
	if j.TargetRef != "" {
		fmt.Fprintf(w, "target_ref:  %s\n", j.TargetRef)
	}
	if j.Model != "" {
		fmt.Fprintf(w, "model:       %s\n", j.Model)
	}
	if j.Pool != "" {
		fmt.Fprintf(w, "pool:        %s\n", j.Pool)
	}
	if j.Project != "" {
		fmt.Fprintf(w, "project:     %s\n", j.Project)
	}
	if len(j.AltPools) > 0 {
		fmt.Fprintf(w, "alt_pools:   %s\n", strings.Join(j.AltPools, ", "))
	}
	if j.ParentID != nil {
		fmt.Fprintf(w, "parent_id:   %d\n", *j.ParentID)
	}
	fmt.Fprintf(w, "attempts:    %d\n", j.Attempts)
	if j.ClaimedBy != "" {
		fmt.Fprintf(w, "claimed_by:  %s\n", j.ClaimedBy)
	}
	if j.ClaimedAt != nil {
		fmt.Fprintf(w, "claimed_at:  %s\n", j.ClaimedAt.Format(time.RFC3339))
	}
	if j.Instructions != "" {
		fmt.Fprintf(w, "instructions: %s\n", j.Instructions)
	}
	if j.AcceptanceCriteria != "" {
		fmt.Fprintf(w, "acceptance:  %s\n", j.AcceptanceCriteria)
	}
	if j.ResultText != "" {
		fmt.Fprintf(w, "result_text: %s\n", j.ResultText)
	}
	if j.LastError != "" {
		fmt.Fprintf(w, "last_error:  %s\n", j.LastError)
	}
	if j.DeliveredAt != nil {
		fmt.Fprintf(w, "delivered_at: %s\n", j.DeliveredAt.Format(time.RFC3339))
	}
	if j.UsageStart != nil {
		fmt.Fprintf(w, "usage_start: %s\n", formatUsageMeasurementLine(j.UsageStart))
	}
	if j.UsageEnd != nil {
		fmt.Fprintf(w, "usage_end:   %s\n", formatUsageMeasurementLine(j.UsageEnd))
	} else if j.UsageStart != nil {
		if j.Status == store.StatusClaimed {
			fmt.Fprintf(w, "usage_end:   pending (running; end measurement not yet recorded)\n")
		} else {
			fmt.Fprintf(w, "usage_end:   none (no end measurement: cancelled, interrupted, or plugin removed)\n")
		}
	}
	if delta := store.ComputeUsageDelta(j.UsageStart, j.UsageEnd); delta != nil {
		fmt.Fprintf(w, "usage_delta: %s\n", formatUsageDeltaLine(delta))
	}
	fmt.Fprintf(w, "created_at:  %s\n", j.CreatedAt.Format(time.RFC3339))
	fmt.Fprintf(w, "updated_at:  %s\n", j.UpdatedAt.Format(time.RFC3339))
}

func printUsageOverlap(w io.Writer, o *store.UsageOverlap) {
	if o == nil || !o.Overlapped {
		return
	}
	ids := make([]string, len(o.JobIDs))
	for i, id := range o.JobIDs {
		ids[i] = "#" + strconv.FormatInt(id, 10)
	}
	line := strings.Join(ids, ", ")
	if more := o.JobCount - len(o.JobIDs); more > 0 {
		line += fmt.Sprintf(" (+%d more)", more)
	}
	fmt.Fprintf(w, "usage_overlap: %s\n", line)
}

func formatUsageMeasurementLine(m *store.UsageMeasurement) string {
	parts := []string{
		"pool=" + m.Pool,
		"status=" + m.Status,
		"measured_at=" + m.MeasuredAt.UTC().Format(time.RFC3339),
	}
	if m.WeeklyRemainingPct != nil {
		parts = append(parts, "weekly_remaining="+strconv.FormatFloat(*m.WeeklyRemainingPct, 'f', -1, 64)+"%")
	}
	if m.ShortRemainingPct != nil {
		parts = append(parts, "short_remaining="+strconv.FormatFloat(*m.ShortRemainingPct, 'f', -1, 64)+"%")
	}
	if m.ResetAt != nil {
		parts = append(parts, "reset_at="+*m.ResetAt)
	}
	if m.ShortResetAt != nil {
		parts = append(parts, "short_reset_at="+*m.ShortResetAt)
	}
	if m.AccountFP != nil {
		parts = append(parts, "account_fp="+*m.AccountFP)
	}
	if m.Granularity != "" {
		parts = append(parts, "granularity="+m.Granularity)
	}
	if m.Error != "" {
		parts = append(parts, "error="+m.Error)
	}
	if m.Stderr != "" {
		parts = append(parts, fmt.Sprintf("stderr=%q", m.Stderr))
	}
	return strings.Join(parts, " ")
}

func formatUsageDeltaLine(d *store.UsageDelta) string {
	if d.Reason != "" {
		return fmt.Sprintf("unavailable (reason=%s, duration=%.1fs)", d.Reason, d.DurationSeconds)
	}
	var parts []string
	if d.WeeklyUsedPct != nil {
		parts = append(parts, "weekly_used="+strconv.FormatFloat(*d.WeeklyUsedPct, 'f', -1, 64)+"%")
	} else if d.WeeklySkipReason != "" {
		parts = append(parts, "weekly=skipped("+d.WeeklySkipReason+")")
	}
	if d.ShortUsedPct != nil {
		parts = append(parts, "short_used="+strconv.FormatFloat(*d.ShortUsedPct, 'f', -1, 64)+"%")
	} else if d.ShortSkipReason != "" {
		parts = append(parts, "short=skipped("+d.ShortSkipReason+")")
	}
	parts = append(parts, fmt.Sprintf("duration=%.1fs", d.DurationSeconds))
	if d.AccountFP != "" {
		parts = append(parts, "account_fp="+d.AccountFP)
	}
	if d.Granularity != "" {
		parts = append(parts, "granularity="+d.Granularity)
	}
	if d.WeeklyUnchanged {
		parts = append(parts, "weekly_unchanged=true")
	}
	if d.ShortUnchanged {
		parts = append(parts, "short_unchanged=true")
	}
	line := strings.Join(parts, " ")
	if d.Granularity == "integer_percent" && (d.WeeklyUsedPct != nil || d.ShortUsedPct != nil) {
		line += " (note: 1% integer granularity; 0% includes usage under 1%)"
	}
	return line
}

func printWorkspaceBlocker(w io.Writer, blocker *store.WorkspaceBlocker) {
	if blocker == nil {
		return
	}
	fmt.Fprintf(w, "  workspace_conflict: host=%q workdir=%q branch=%q owner=#%d hold_id=%s since=%s\n",
		blocker.Host, blocker.Workdir, blocker.Branch, blocker.JobID, blocker.HoldID, blocker.AcquiredAt.Format(time.RFC3339))
}

func generateCLIRequestID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "cli-" + hex.EncodeToString(b[:]), nil
}
