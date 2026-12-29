package adapter

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	runArtifactsDirName = ".fleet"
	runArtifactsRunsRel = ".fleet/runs"

	promptFileName   = "prompt.txt"
	runScriptName    = "run.sh"
	winRunScriptName = "agent-run.cmd"
	legacyLaunchPS1  = "launch.ps1"
	pidFileName      = "agent.pid"
	exitFileName     = "agent.exit"
	exitTmpFileName  = "agent.exit.tmp"
	logFileName      = "agent.log"
	errLogFileName   = "agent.err.log"

	launchFileName      = "agent.launch"
	launchTmpFileName   = "agent.launch.tmp"
	sessionFileName     = "agent.session"
	sessionTmpFileName  = "agent.session.tmp"
	startFileName       = "agent.start"
	rejectedLogFileName = "agent.resume-rejected.log"

	defaultLogTailLines = 100
	defaultLogMaxBytes  = 16 * 1024
)

// DefaultArtifactFiles lists the standard files checked during CollectEvidence.
var DefaultArtifactFiles = []string{
	logFileName,
	exitFileName,
	"summary.md",
	"result.txt",
}

// adapterControlFiles are ignored when determining whether git status --porcelain shows real diffs,
// and are routed to the per-job run artifacts directory (<workdir>/.fleet/runs/<job_id>/).
var adapterControlFiles = map[string]bool{
	promptFileName:   true,
	runScriptName:    true,
	winRunScriptName: true,
	legacyLaunchPS1:  true,
	pidFileName:      true,
	exitFileName:     true,
	exitTmpFileName:  true,
	logFileName:      true,
	errLogFileName:   true,
}

func isRunArtifactFile(name string) bool {
	return adapterControlFiles[strings.TrimSpace(name)]
}

func isAdapterControlPath(filePath string) bool {
	norm := strings.ReplaceAll(strings.TrimSpace(filePath), `\`, "/")
	norm = strings.TrimPrefix(norm, "./")
	if adapterControlFiles[norm] {
		return true
	}
	return norm == runArtifactsDirName || strings.HasPrefix(norm, runArtifactsDirName+"/")
}

func linuxRunDir(workdir string, job *store.Job) (string, error) {
	if job == nil {
		return "", ErrNilJob
	}
	if job.ID <= 0 {
		return "", errors.New("adapter: job id must be positive")
	}
	dir := joinRemotePath(workdir, fmt.Sprintf("%s/%d", runArtifactsRunsRel, job.ID))
	if job.LaunchTracked {
		dir = joinRemotePath(dir, attemptDirName(job))
	}
	return dir, nil
}

// ErrUnsupportedOS is returned when a host's OS has no OSLauncher implementation yet.
var ErrUnsupportedOS = errors.New("adapter: host OS is not yet implemented")

// ErrDeniedPath is returned when a job's workdir or repo_path touches host.DenyPaths.
var ErrDeniedPath = errors.New("adapter: path is denied by host deny_paths")

// LaunchSpec bundles resolved agent driver and policy inputs passed to an OSLauncher.
type LaunchSpec struct {
	Driver       AgentDriver
	AllowSandbox bool
}

// OSLauncher abstracts OS-specific workdir setup, detached process launch, liveness inspection,
// and evidence collection over a Transport.
type OSLauncher interface {
	PrepareWorkdir(ctx context.Context, host config.HostConfig, job *store.Job, workdir string) error
	PlanLaunch(ctx context.Context, host config.HostConfig, job *store.Job, workdir string, spec LaunchSpec) (LaunchPlan, error)
	// SupportsLaunchFencing reports whether the launcher implements the launch fencing of docs/22.
	SupportsLaunchFencing() bool
	Launch(ctx context.Context, host config.HostConfig, job *store.Job, workdir string, spec LaunchSpec, plan LaunchPlan) (LaunchInfo, error)
	Status(ctx context.Context, host config.HostConfig, job *store.Job, workdir string) (RunState, error)
	CollectEvidence(ctx context.Context, host config.HostConfig, job *store.Job, workdir string) (Evidence, error)
}

type linuxLauncher struct {
	transport     Transport
	artifactFiles []string
	logTailLines  int
	logMaxBytes   int
}

func newLinuxLauncher(transport Transport, artifactFiles []string, logTailLines, logMaxBytes int) *linuxLauncher {
	if len(artifactFiles) == 0 {
		artifactFiles = append([]string(nil), DefaultArtifactFiles...)
	} else {
		artifactFiles = append([]string(nil), artifactFiles...)
	}
	if logTailLines <= 0 {
		logTailLines = defaultLogTailLines
	}
	if logMaxBytes <= 0 {
		logMaxBytes = defaultLogMaxBytes
	}
	return &linuxLauncher{
		transport:     transport,
		artifactFiles: artifactFiles,
		logTailLines:  logTailLines,
		logMaxBytes:   logMaxBytes,
	}
}

func (l *linuxLauncher) PrepareWorkdir(ctx context.Context, host config.HostConfig, job *store.Job, workdir string) error {
	// Before the plain mkdir path: a job that names a managed worktree has no worktree_spec,
	// and a missing worktree must not be replaced by an empty directory (docs/28).
	if job.WorktreeAllocationID != "" {
		return l.prepareManagedWorktree(ctx, host, job, workdir)
	}
	if job.WorktreeSpec == nil || strings.TrimSpace(job.WorktreeSpec.RepoPath) == "" {
		cmd := fmt.Sprintf("mkdir -p %s", shellPath(workdir))
		res, err := l.transport.Run(ctx, host, cmd)
		if err != nil {
			return preparationTransportError("prepare workdir mkdir", err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("prepare workdir mkdir failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return nil
	}

	repoPath := strings.TrimSpace(job.WorktreeSpec.RepoPath)
	baseRef := strings.TrimSpace(job.WorktreeSpec.BaseRef)
	branch := strings.TrimSpace(job.WorktreeSpec.Branch)

	parentDir := remoteDir(workdir)
	var addCmd string
	switch {
	case branch != "" && baseRef != "":
		addCmd = fmt.Sprintf(
			"mkdir -p %s && if git -C %s show-ref --verify --quiet %s; then git -C %s worktree add %s %s; else git -C %s worktree add -b %s %s %s; fi",
			shellPath(parentDir),
			shellPath(repoPath), shellQuote("refs/heads/"+branch),
			shellPath(repoPath), shellPath(workdir), shellQuote(branch),
			shellPath(repoPath), shellQuote(branch), shellPath(workdir), shellQuote(baseRef),
		)
	case branch != "":
		addCmd = fmt.Sprintf(
			"mkdir -p %s && if git -C %s show-ref --verify --quiet %s; then git -C %s worktree add %s %s; else git -C %s worktree add -b %s %s; fi",
			shellPath(parentDir),
			shellPath(repoPath), shellQuote("refs/heads/"+branch),
			shellPath(repoPath), shellPath(workdir), shellQuote(branch),
			shellPath(repoPath), shellQuote(branch), shellPath(workdir),
		)
	case baseRef != "":
		addCmd = fmt.Sprintf(
			"mkdir -p %s && git -C %s worktree add --detach %s %s",
			shellPath(parentDir), shellPath(repoPath), shellPath(workdir), shellQuote(baseRef),
		)
	default:
		addCmd = fmt.Sprintf(
			"mkdir -p %s && git -C %s worktree add --detach %s HEAD",
			shellPath(parentDir), shellPath(repoPath), shellPath(workdir),
		)
	}

	if job.SafePreparation {
		return l.prepareLockedWorktree(ctx, host, workdir, repoPath, branch, baseRef, addCmd)
	}

	// Worktree mode: reuse existing git worktree if workdir/.git already exists.
	checkCmd := fmt.Sprintf("test -e %s", shellPath(joinRemotePath(workdir, ".git")))
	checkRes, err := l.transport.Run(ctx, host, checkCmd)
	if err != nil {
		return preparationTransportError("check existing worktree", err)
	}
	if checkRes.ExitCode == 0 {
		return nil
	}

	res, err := l.transport.Run(ctx, host, addCmd)
	if err != nil {
		return preparationTransportError("git worktree add", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("git worktree add failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (l *linuxLauncher) SupportsLaunchFencing() bool { return true }

func (l *linuxLauncher) PlanLaunch(ctx context.Context, host config.HostConfig, job *store.Job, workdir string, spec LaunchSpec) (LaunchPlan, error) {
	runDir, err := linuxBaseRunDir(workdir, job)
	if err != nil {
		return LaunchPlan{}, err
	}
	attemptDir, err := linuxAttemptDir(workdir, job)
	if err != nil {
		return LaunchPlan{}, err
	}
	promptPath := joinRemotePath(attemptDir, promptFileName)
	logPath := joinRemotePath(attemptDir, logFileName)
	// A stored session is resumed only where it was recorded: on the same execution target
	// and, when its account is known, under the same account. The order of the checks is
	// reviewer fresh-only, endpoint, account; any of them starts a fresh run instead.
	policy := ""
	planJob := job
	withoutSession := func(why string) {
		fresh := *job
		fresh.SessionID, fresh.SessionSource = "", ""
		planJob, policy = &fresh, why
	}
	switch {
	case job.FreshOnly && strings.TrimSpace(job.SessionID) != "":
		policy = store.SessionPolicyReviewerFreshOnly
	case strings.TrimSpace(job.SessionID) != "" && job.SessionEndpoint != "" && job.SessionEndpoint != endpointFingerprint(host, workdir):
		withoutSession(store.SessionPolicyEndpointMismatch)
	}
	if _, resume := spec.Driver.selectLaunchTemplate(planJob); resume && planJob.SessionAccount != "" && spec.Driver.ResumeRejectPrefix == "" {
		// Without a fresh fallback there is nowhere to switch to when the account differs.
		withoutSession(store.SessionPolicyAccountUnverifiable)
	}
	launchCmd, err := spec.Driver.BuildLaunchCommand(planJob, workdir, promptPath, logPath, spec.AllowSandbox)
	if err != nil {
		return LaunchPlan{}, err
	}
	plan := LaunchPlan{
		Nonce:         claimDigest(job),
		AttemptDir:    attemptDir,
		Fenced:        true,
		Command:       appendLogRedirect(launchCmd, logPath),
		Mode:          LaunchModeFresh,
		Pinned:        spec.Driver.launchPinsModel(planJob, false),
		CaptureMethod: spec.Driver.SessionCapture,
		CaptureTarget: spec.Driver.SessionLogGlob,
		SessionPolicy: policy,
	}
	if plan.Pinned {
		plan.Model = strings.TrimSpace(job.Model)
	}
	if _, resume := spec.Driver.selectLaunchTemplate(planJob); resume {
		plan.Mode = LaunchModeResume
		if spec.Driver.ResumeRejectPrefix != "" {
			plan.ExpectedAccount = planJob.SessionAccount
			fresh := *job
			fresh.SessionID, fresh.SessionSource = "", ""
			fallbackCmd, err := spec.Driver.BuildLaunchCommand(&fresh, workdir, promptPath, logPath, spec.AllowSandbox)
			if err != nil {
				return LaunchPlan{}, err
			}
			plan.FallbackCommand = appendLogRedirect(fallbackCmd, logPath)
			plan.FallbackPinned = spec.Driver.launchPinsModel(&fresh, false)
			if plan.FallbackPinned {
				plan.FallbackModel = strings.TrimSpace(job.Model)
			}
			plan.ResumeSessionID = strings.TrimSpace(planJob.SessionID)
		}
	}
	bindPlan(&plan, host, workdir, runDir)
	return plan, nil
}

func (l *linuxLauncher) Launch(ctx context.Context, host config.HostConfig, job *store.Job, workdir string, spec LaunchSpec, plan LaunchPlan) (LaunchInfo, error) {
	if plan.Command == "" || plan.AttemptDir == "" {
		var err error
		if plan, err = l.PlanLaunch(ctx, host, job, workdir, spec); err != nil {
			return LaunchInfo{}, err
		}
	}
	baseDir, err := linuxBaseRunDir(workdir, job)
	if err != nil {
		return LaunchInfo{}, err
	}
	attemptDir := plan.AttemptDir
	runShPath := joinRemotePath(attemptDir, runScriptName)
	pidPath := joinRemotePath(attemptDir, pidFileName)

	runScript := buildRunScript(workdir, attemptDir, spec.Driver, runPlan{
		claim:           plan.Nonce,
		command:         plan.Command,
		resume:          plan.Mode == LaunchModeResume,
		fallbackCommand: plan.FallbackCommand,
		sessionID:       plan.ResumeSessionID,
		pinned:          plan.runPinned(),
		fenced:          true,
		expectedAccount: plan.ExpectedAccount,
	})
	promptB64 := base64.StdEncoding.EncodeToString([]byte(BuildPromptText(job)))
	scriptB64 := base64.StdEncoding.EncodeToString([]byte(runScript))

	// A rate-limit re-run drops this step's stale verdict first (after the exclusion check:
	// it touches the workdir).
	prep, err := linuxRetryPrepCommand(workdir, baseDir, job)
	if err != nil {
		return LaunchInfo{}, err
	}
	stageCmd := linuxFencedStageScript(workdir, baseDir, attemptDir, plan.Nonce, plan.OperatorStopped, prep, promptB64, scriptB64)
	stageRes, err := l.transport.Run(ctx, host, stageCmd)
	if err != nil {
		return LaunchInfo{}, preparationTransportError("stage prompt.txt and run.sh", err)
	}
	if stageRes.ExitCode != 0 {
		return LaunchInfo{}, fmt.Errorf("stage prompt.txt and run.sh failed (exit %d): %s", stageRes.ExitCode, strings.TrimSpace(stageRes.Stderr))
	}
	switch out := strings.TrimSpace(stageRes.Stdout); {
	case out == stageOK:
	case strings.HasPrefix(out, stageBlocked):
		// Another attempt of this job may still be running: nothing was staged or started.
		return LaunchInfo{}, preparationTransportError("stage prompt.txt and run.sh",
			fmt.Errorf("%w: %s", ErrStagingBlocked, strings.TrimPrefix(out, stageBlocked)))
	default:
		return LaunchInfo{}, fmt.Errorf("stage prompt.txt and run.sh: unexpected output %q", out)
	}

	// Detach via setsid + nohup so the agent survives SSH disconnect. The nonce is in the
	// exec-time environment of run.sh and everything it starts; agent.pid holds the PID and
	// the start time that tell a reused PID apart.
	detachCmd := linuxFencedDetachCommand(plan.Nonce, runShPath, pidPath)
	pauseBeforeDetach(ctx)
	launchRes, err := l.transport.Run(ctx, host, detachCmd)
	if err != nil {
		return LaunchInfo{}, launchOutcomeUnknown("detach launch", err)
	}
	if launchRes.ExitCode != 0 {
		return LaunchInfo{}, launchOutcomeUnknown("detach launch", fmt.Errorf("exit %d: %s", launchRes.ExitCode, strings.TrimSpace(launchRes.Stderr)))
	}

	pidStr := strings.TrimSpace(launchRes.Stdout)
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return LaunchInfo{}, launchOutcomeUnknown("detach launch", fmt.Errorf("invalid pid %q", pidStr))
	}

	return LaunchInfo{
		PID: pid,
		Meta: map[string]string{
			"adapter":         "ssh",
			"os":              "linux",
			"agent":           job.Agent,
			"host":            job.Host,
			"workdir":         workdir,
			"run_dir":         baseDir,
			"attempt_dir":     attemptDir,
			"sandbox_relaxed": strconv.FormatBool(spec.AllowSandbox),
		},
	}, nil
}

func (l *linuxLauncher) Status(ctx context.Context, host config.HostConfig, job *store.Job, workdir string) (RunState, error) {
	attemptDir, err := linuxAttemptDir(workdir, job)
	if err != nil {
		return RunState{}, err
	}
	legacyDir, err := linuxRunDir(workdir, job)
	if err != nil {
		return RunState{}, err
	}
	cmd := linuxStatusScript(attemptDir, legacyDir, claimDigest(job))

	res, err := l.transport.Run(ctx, host, cmd)
	if err != nil {
		return RunState{}, fmt.Errorf("status probe: %w", err)
	}
	if res.ExitCode != 0 {
		return RunState{}, fmt.Errorf("status probe failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	stdout := res.Stdout
	switch {
	case strings.HasPrefix(stdout, "EXITED:"):
		rawCode := strings.TrimPrefix(stdout, "EXITED:")
		code, err := parseExitCode(rawCode)
		if err != nil {
			return RunState{
				State:  StateMissing,
				Detail: fmt.Sprintf("invalid_exit_file:%q", rawCode),
			}, nil
		}
		return RunState{
			State:    StateExited,
			ExitCode: code,
			Detail:   fmt.Sprintf("agent.exit=%d", code),
		}, nil
	case strings.HasPrefix(stdout, "RUNNING:"):
		pid, note, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(stdout, "RUNNING:")), ":")
		detail := "pid=" + pid
		if note != "" {
			// pid_unverified: the start time could not be checked (no /proc or an old agent.pid).
			detail += " " + note
		}
		return RunState{
			State:  StateRunning,
			Detail: detail,
		}, nil
	case strings.HasPrefix(stdout, "MISSING:"):
		detail := strings.TrimSpace(strings.TrimPrefix(stdout, "MISSING:"))
		return RunState{
			State:  StateMissing,
			Detail: detail,
		}, nil
	default:
		return RunState{}, fmt.Errorf("unexpected status probe output: %q", strings.TrimSpace(stdout))
	}
}

// attemptFilesDir is where the files of job's current attempt are: its attempt directory,
// or, for a run that began before launch fencing, the old per-job run directory.
func (l *linuxLauncher) attemptFilesDir(ctx context.Context, host config.HostConfig, job *store.Job, workdir string) (string, error) {
	attemptDir, err := linuxAttemptDir(workdir, job)
	if err != nil {
		return "", err
	}
	res, err := l.transport.Run(ctx, host, fmt.Sprintf("if [ -d %s ]; then printf 1; else printf 0; fi", shellPath(attemptDir)))
	if err != nil {
		return "", fmt.Errorf("locate attempt directory: %w", err)
	}
	if res.ExitCode == 0 && strings.TrimSpace(res.Stdout) == "1" {
		return attemptDir, nil
	}
	return linuxRunDir(workdir, job)
}

func (l *linuxLauncher) CollectEvidence(ctx context.Context, host config.HostConfig, job *store.Job, workdir string) (Evidence, error) {
	runDir, err := l.attemptFilesDir(ctx, host, job, workdir)
	if err != nil {
		return Evidence{}, err
	}
	ev := Evidence{
		Artifacts: make(map[string]bool, len(l.artifactFiles)),
	}

	// 1. Collect git status --porcelain (non-git dirs yield non-zero exit and HasDiff=false).
	gitCmd := fmt.Sprintf("git -C %s status --porcelain", shellPath(workdir))
	gitRes, err := l.transport.Run(ctx, host, gitCmd)
	if err != nil {
		return Evidence{}, fmt.Errorf("collect git status: %w", err)
	}
	if gitRes.ExitCode == 0 {
		diffLines := filterPorcelainLines(gitRes.Stdout)
		if len(diffLines) > 0 {
			ev.HasDiff = true
			ev.DiffSummary = strings.Join(diffLines, "\n")
		}
	}

	// 2. Check artifact files existence (run artifacts in runDir, deliverables in workdir).
	if len(l.artifactFiles) > 0 {
		var checks []string
		for _, name := range l.artifactFiles {
			base := workdir
			if isRunArtifactFile(name) {
				base = runDir
			}
			full := joinRemotePath(base, name)
			checks = append(checks, fmt.Sprintf("if [ -e %s ]; then printf '1:%s\\n'; else printf '0:%s\\n'; fi",
				shellPath(full), escapePrintfLiteral(name), escapePrintfLiteral(name)))
		}
		artCmd := strings.Join(checks, "; ")
		artRes, err := l.transport.Run(ctx, host, artCmd)
		if err != nil {
			return Evidence{}, fmt.Errorf("collect artifacts: %w", err)
		}
		for _, line := range strings.Split(strings.TrimSpace(artRes.Stdout), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			flag, name, ok := strings.Cut(line, ":")
			if !ok || name == "" {
				continue
			}
			ev.Artifacts[name] = (flag == "1")
		}
	}

	// 3. Collect tail of per-job agent.log into FinalReport.
	logPath := joinRemotePath(runDir, logFileName)
	logCmd := fmt.Sprintf("if [ -f %s ]; then tail -n %d %s; fi", shellPath(logPath), l.logTailLines, shellPath(logPath))
	logRes, err := l.transport.Run(ctx, host, logCmd)
	if err != nil {
		return Evidence{}, fmt.Errorf("collect agent.log tail: %w", err)
	}
	report := strings.TrimSpace(logRes.Stdout)
	if isClaudeAgent(job.Agent) {
		// Convert before the byte limit, which could cut the result line.
		report = trimLogTailUTF8(claudeReport(report), l.logMaxBytes)
	} else if len(report) > l.logMaxBytes {
		report = report[len(report)-l.logMaxBytes:]
	}
	if text, ok := agyJSONResponse(job.Agent, report); ok {
		report = text
	}
	ev.FinalReport = report

	// 4. Read per-job agent.exit if present (preserving raw bytes so NUL/control chars cannot collapse).
	exitPath := joinRemotePath(runDir, exitFileName)
	exitCmd := fmt.Sprintf("if [ -f %s ]; then cat 2>/dev/null < %s; else exit 42; fi", shellPath(exitPath), shellPath(exitPath))
	exitRes, err := l.transport.Run(ctx, host, exitCmd)
	if err != nil {
		return Evidence{}, fmt.Errorf("collect agent.exit: %w", err)
	}
	switch {
	case exitRes.ExitCode == 42:
		ev.ExitCodeUnknown = true
		ev.Notes = append(ev.Notes, "exit code unknown: agent.exit not found")
	case exitRes.ExitCode != 0:
		ev.ExitCodeUnknown = true
		ev.Notes = append(ev.Notes, "exit code unknown: unreadable agent.exit")
	default:
		if code, perr := parseExitCode(exitRes.Stdout); perr == nil {
			ev.ExitCode = code
		} else {
			ev.ExitCodeUnknown = true
			ev.Notes = append(ev.Notes, fmt.Sprintf("exit code unknown: unparseable agent.exit (%q)", exitRes.Stdout))
		}
	}

	// 5. Read run.sh's records of what it ran and which session it used (Issue #176).
	if err := l.collectSessionRecords(ctx, host, job, runDir, &ev); err != nil {
		return Evidence{}, err
	}

	return ev, nil
}

// BuildPromptText builds the UTF-8 (BOM-free) contents of prompt.txt from job.Instructions
// (falling back to job.Title if Instructions is empty, and appending AcceptanceCriteria if present).
func BuildPromptText(job *store.Job) string {
	if job == nil {
		return ""
	}
	body := strings.TrimPrefix(job.Instructions, "\xef\xbb\xbf")
	body = strings.ReplaceAll(body, "\r\n", "\n")
	if strings.TrimSpace(body) == "" {
		body = strings.TrimPrefix(job.Title, "\xef\xbb\xbf")
	}

	ac := strings.TrimPrefix(job.AcceptanceCriteria, "\xef\xbb\xbf")
	ac = strings.ReplaceAll(ac, "\r\n", "\n")
	ac = strings.TrimSpace(ac)
	if ac != "" && !strings.Contains(body, ac) {
		body = strings.TrimRight(body, "\n") + "\n\nAcceptance Criteria:\n" + ac
	}
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	if job.RateLimitRetries > 0 {
		if job.RoughTaskID != "" {
			body = roughRateLimitRetryNote(job.RateLimitRetries) + body
		} else {
			body = rateLimitRetryNote(job.RateLimitRetries) + body
		}
	}
	return body
}

// roughRateLimitRetryNote is prepended on automatic rate-limit resumes for rough task jobs
// without assuming a git repository or summary.md (Issue #240).
func roughRateLimitRetryNote(retry int) string {
	return fmt.Sprintf("[quota-fleet] This is automatic resume %d after a provider usage/rate limit on the same session. "+
		"Check the current working directory state, preserve valid partial work, and continue completing the task.\n\n", retry)
}

// rateLimitRetryNote is prepended to the prompt of a run that follows a rate-limit requeue
// (Issue #56 §5). The workdir is kept as is, so the agent is told to check it first.
func rateLimitRetryNote(retry int) string {
	return fmt.Sprintf("[quota-fleet] This is automatic re-run %d of this job: the previous run stopped on a provider usage/rate limit (429). "+
		"The working directory was kept, so it may contain partial changes or half-written output files (for example summary.md) from the previous run. "+
		"Before starting, check `git status` and the existing files, keep valid partial work, overwrite incomplete outputs, and make sure every acceptance criterion is met.\n\n", retry)
}

func filterPorcelainLines(stdout string) []string {
	var out []string
	for _, raw := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		// git status --porcelain format: "XY path" (or "XY old -> new").
		filePath := raw
		if len(raw) >= 3 {
			filePath = strings.TrimSpace(raw[3:])
		}
		filePath = strings.Trim(filePath, `"`)
		if isAdapterControlPath(filePath) {
			continue
		}
		out = append(out, raw)
	}
	return out
}

func joinRemotePath(base, elem string) string { return config.JoinRemotePath(base, elem) }

func remoteDir(p string) string {
	norm := normalizeRemotePath(p)
	if norm == "~" || norm == "" {
		return "~"
	}
	if strings.HasPrefix(norm, "~/") {
		d := path.Dir(norm[2:])
		if d == "." {
			return "~"
		}
		return "~/" + d
	}
	return path.Dir(norm)
}

func escapePrintfLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `%%`)
	s = strings.ReplaceAll(s, `'`, `'\''`)
	return s
}
