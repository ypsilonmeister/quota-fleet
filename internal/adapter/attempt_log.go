package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// Reading the log of one attempt for the inspection bundle (docs/28, Issue #123). Unlike
// ReadJobLog it takes nothing that names a file from the database, and it connects only
// with the current configuration.

// Manifest states of an attempt log.
const (
	AttemptLogIncluded      = "included"
	AttemptLogExcluded      = "excluded"
	AttemptLogNotApplicable = "not_applicable"
	AttemptLogNotRecorded   = "not_recorded"
	AttemptLogMissing       = "missing"
	AttemptLogDenied        = "denied"
	AttemptLogReadFailed    = "read_failed"
)

// DefaultAttemptLogTimeout bounds one remote read.
const DefaultAttemptLogTimeout = 60 * time.Second

// AttemptLogRequest identifies one log.
type AttemptLogRequest struct {
	JobID    int64
	Agent    string
	Host     string
	Workdir  string // jobs.workdir, "" when the host's workdir_root decides
	RepoPath string // jobs.worktree_spec.repo_path
	// Nonce is the launch nonce, "" when no attempt is recorded.
	Nonce string
	// Fenced is launch_attempts.fenced.
	Fenced      bool
	BindingJSON string
	EndpointFP  string
	Stream      LogStream
	// AllowRunDir permits the run directory itself, which later attempts may overwrite.
	AllowRunDir bool
}

// AttemptLogLimits bound one log.
type AttemptLogLimits struct {
	Raw     int // bytes read from the worker
	Output  int // bytes after rendering and masking
	Timeout time.Duration
}

// AttemptLogResult is a log or why there is none.
type AttemptLogResult struct {
	State, Reason   string
	Content         string
	SizeBytes       int64
	RawBytes        int
	RawTruncated    bool
	OutputTruncated bool
	// Notes are workdir_drift and endpoint_unverified.
	Notes []string
}

type attemptTarget struct {
	host    config.HostConfig
	windows bool
	workdir string
	notes   []string
}

// resolveAttemptTarget checks the recorded endpoint against the current configuration
// before anything is opened or connected to.
func resolveAttemptTarget(cfg *config.Config, req AttemptLogRequest) (attemptTarget, string, string) {
	var t attemptTarget
	host, ok := cfg.Hosts[strings.TrimSpace(req.Host)]
	if !ok {
		return t, AttemptLogDenied, "host_not_configured"
	}
	t.host = host
	switch strings.ToLower(strings.TrimSpace(host.OS)) {
	case "", "linux":
	case "windows":
		t.windows = true
	default:
		return t, AttemptLogReadFailed, "unsupported_os"
	}
	current, currentErr := config.ResolveWorkdir(host, req.Workdir, req.JobID)
	if req.BindingJSON == "" {
		if currentErr != nil {
			return t, AttemptLogReadFailed, "workdir_unresolved"
		}
		t.workdir, t.notes = current, []string{"endpoint_unverified"}
		return t, "", ""
	}
	var b launchBinding
	if json.Unmarshal([]byte(req.BindingJSON), &b) != nil || req.EndpointFP == "" ||
		endpointFingerprint(config.HostConfig{Transport: b.Transport, SSH: b.SSH, OS: b.OS}, b.Workdir) != req.EndpointFP {
		return t, AttemptLogDenied, "binding_invalid"
	}
	if b.Transport != host.Transport || b.SSH != host.SSH || b.OS != host.OS {
		return t, AttemptLogDenied, "endpoint_changed"
	}
	if !usableWorkdir(b.Workdir, t.windows) && b.Workdir != current {
		return t, AttemptLogDenied, "binding_invalid"
	}
	t.workdir = b.Workdir
	if currentErr != nil || current != b.Workdir {
		t.notes = []string{"workdir_drift"}
	}
	return t, "", ""
}

func usableWorkdir(wd string, windows bool) bool {
	if wd == "~" || strings.HasPrefix(wd, "~/") || strings.HasPrefix(wd, `~\`) {
		return true
	}
	if windows {
		return len(wd) >= 3 && wd[1] == ':' && (wd[2] == '\\' || wd[2] == '/')
	}
	return path.IsAbs(wd)
}

// attemptLogPaths are the candidates of one stream, tried in order (design §4). The
// parts are fixed names, the job ID and a checked nonce.
func attemptLogPaths(windows bool, req AttemptLogRequest) (paths [][]string, runDirSkipped bool) {
	name := logFileName
	if req.Stream == LogStreamStderr {
		name = errLogFileName
	}
	run := append(strings.Split(runArtifactsRunsRel, "/"), fmt.Sprint(req.JobID))
	at := func(parts ...string) []string { return append(append([]string(nil), run...), parts...) }
	if req.Nonce != "" {
		if !windows && req.Fenced {
			return [][]string{at(attemptsDirName, req.Nonce, name)}, false
		}
		paths = append(paths, at("attempt-"+req.Nonce, name))
	}
	if !req.AllowRunDir {
		return paths, true
	}
	return append(paths, at(name)), false
}

// ReadAttemptLog reads one stream of one attempt. transport must be read-only; it is used
// for remote hosts only. filter masks text and is applied before anything is cut.
func ReadAttemptLog(ctx context.Context, cfg *config.Config, transport Transport, req AttemptLogRequest,
	limits AttemptLogLimits, filter func(string) string) AttemptLogResult {
	res := AttemptLogResult{}
	fail := func(state, reason string) AttemptLogResult {
		res.State, res.Reason = state, reason
		return res
	}
	if req.JobID <= 0 || req.Nonce != "" && !validNonce(req.Nonce) {
		return fail(AttemptLogDenied, "invalid_identifier")
	}
	if limits.Raw <= 0 || limits.Output <= 0 || req.Stream != LogStreamStdout && req.Stream != LogStreamStderr {
		return fail(AttemptLogReadFailed, "invalid_request")
	}
	target, state, reason := resolveAttemptTarget(cfg, req)
	res.Notes = target.notes
	if state != "" {
		return fail(state, reason)
	}
	if req.Stream == LogStreamStderr && !target.windows {
		return fail(AttemptLogNotApplicable, "merged_into_stdout")
	}
	host, wd := target.host, target.workdir
	if isPathDenied(wd, host.DenyPaths) || req.RepoPath != "" && isPathDenied(req.RepoPath, host.DenyPaths) {
		return fail(AttemptLogDenied, "deny_paths")
	}
	paths, skipped := attemptLogPaths(target.windows, req)
	local := isLocalTarget(nil, host)
	var chunk JobLogChunk
	chunk.State = LogStateMissing
	for _, parts := range paths {
		full := joinRemotePath(wd, strings.Join(parts, "/"))
		if target.windows {
			full = joinWindowsPath(wd, strings.Join(parts, `\`))
		}
		if isPathDenied(full, host.DenyPaths) {
			return fail(AttemptLogDenied, "deny_paths")
		}
		if !local && host.ProxyCommand != nil && strings.TrimSpace(*host.ProxyCommand) != "" &&
			strings.TrimSpace(*host.ProxyCommand) != "none" {
			return fail(AttemptLogReadFailed, "proxy_unsupported")
		}
		var reason string
		chunk, reason = readAttemptFile(ctx, transport, host, target.windows, local, wd, parts, limits)
		if reason != "" {
			return fail(AttemptLogReadFailed, reason)
		}
		if chunk.Available || chunk.State != LogStateMissing {
			break
		}
	}
	if !chunk.Available {
		switch {
		case chunk.State != LogStateMissing:
			return fail(AttemptLogDenied, chunk.State)
		case skipped:
			return fail(AttemptLogNotRecorded, "ambiguous_attempt")
		}
		return fail(AttemptLogMissing, "")
	}
	res.SizeBytes, res.RawBytes, res.RawTruncated = chunk.SizeBytes, len(chunk.Content), chunk.Truncated
	content := chunk.Content
	if chunk.Truncated && !strings.Contains(content, "\n") {
		return fail(AttemptLogExcluded, "no_line_boundary")
	}
	if filter == nil {
		filter = func(s string) string { return s }
	}
	if req.Stream == LogStreamStdout && isClaudeAgent(req.Agent) {
		rendered, ok := renderClaudeStreamFiltered(content, chunk.Truncated, filter)
		if !ok {
			rendered = stripClaudeFragment(content)
		}
		content = rendered
	} else if chunk.Truncated {
		_, content, _ = strings.Cut(content, "\n")
	}
	// The whole text once more, for matches spanning lines or elements; only then cut.
	content = filter(content)
	if len(content) > limits.Output {
		res.OutputTruncated = true
		start := len(content) - limits.Output
		if content[start-1] != '\n' {
			i := strings.IndexByte(content[start:], '\n')
			if i < 0 || start+i+1 >= len(content) {
				return fail(AttemptLogExcluded, "no_line_boundary")
			}
			start += i + 1
		}
		content = content[start:]
	}
	res.State, res.Content = AttemptLogIncluded, content
	return res
}

// readAttemptFile returns a fixed reason code on failure: an error text of SSH can hold
// configured values.
func readAttemptFile(ctx context.Context, transport Transport, host config.HostConfig, windows, local bool,
	wd string, parts []string, limits AttemptLogLimits) (JobLogChunk, string) {
	timeout := limits.Timeout
	if timeout <= 0 {
		timeout = DefaultAttemptLogTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	failed := func() (JobLogChunk, string) {
		if ctx.Err() != nil {
			return JobLogChunk{}, "timeout"
		}
		return JobLogChunk{}, "io_error"
	}
	if local {
		if windows {
			return JobLogChunk{}, "unsupported_os"
		}
		chunk, err, supported := readLocalJobLog(ctx, wd, parts, limits.Raw)
		if !supported {
			return JobLogChunk{}, "unsupported_os"
		}
		if err != nil {
			return failed()
		}
		return chunk, ""
	}
	if transport == nil {
		return JobLogChunk{}, "no_transport"
	}
	var cmd string
	if windows {
		cmd = windowsTailCommand(wd, parts, limits.Raw, "")
	} else {
		cmd = linuxNoFollowReadScript(wd, parts, int64(limits.Raw), linuxNoFollowOptions{tail: true})
	}
	out, err := transport.Run(ctx, host, cmd)
	if err != nil {
		return failed()
	}
	if out.ExitCode != 0 {
		return JobLogChunk{}, "remote_exit"
	}
	parse := parseLinuxJobLog
	if windows {
		parse = parseWindowsJobLog
	}
	chunk, err := parse(out.Stdout, limits.Raw)
	if err != nil {
		return JobLogChunk{}, "invalid_response"
	}
	return chunk, ""
}
