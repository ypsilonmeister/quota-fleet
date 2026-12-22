package adapter

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type LogStream string

const (
	LogStreamStdout LogStream = "stdout"
	LogStreamStderr LogStream = "stderr"
)

// Reasons a log was not read (JobLogChunk.State).
const (
	LogStateMissing    = "missing"
	LogStateSymlink    = "symlink"
	LogStateNotRegular = "not_regular"
	LogStateChanged    = "changed_during_read"
)

func remoteLogState(status string) string {
	switch status {
	case "LINK":
		return LogStateSymlink
	case "DIR", "OTHER":
		return LogStateNotRegular
	case "CHANGED":
		return LogStateChanged
	}
	return LogStateMissing
}

type JobLogChunk struct {
	// State says why an unavailable log was not read.
	State     string
	Available bool
	Content   string
	SizeBytes int64
	Truncated bool
	HasStderr bool
	ModTime   time.Time
}

type JobLogReader interface {
	ReadJobLog(context.Context, *store.Job, LogStream, int) (JobLogChunk, error)
}

type logTailer interface {
	readJobLog(context.Context, config.HostConfig, string, *store.Job, LogStream, int) (JobLogChunk, error)
}

func (a *SSHAdapter) ReadJobLog(ctx context.Context, job *store.Job, stream LogStream, maxBytes int) (JobLogChunk, error) {
	if stream != LogStreamStdout && stream != LogStreamStderr || maxBytes <= 0 {
		return JobLogChunk{}, fmt.Errorf("adapter: invalid job log stream or byte limit")
	}
	host, launcher, wd, err := a.resolveTarget(ctx, job)
	if err != nil {
		return JobLogChunk{}, err
	}
	// After a managed worktree is cleaned up its run artifacts are in the archive. Only the
	// directory changes; the endpoint stays the one of the launch (docs/28).
	if job.AllocationState == store.WorktreeRemoved && job.AllocationArchive != "" {
		wd = job.AllocationArchive
	}
	chunk, err := a.readJobLogFrom(ctx, host, launcher, wd, job, stream, maxBytes)
	if err == nil && !chunk.Available && job.AllocationState == store.WorktreeRemoving && job.AllocationArchive != "" {
		return a.readJobLogFrom(ctx, host, launcher, job.AllocationArchive, job, stream, maxBytes)
	}
	return chunk, err
}

func (a *SSHAdapter) readJobLogFrom(ctx context.Context, host config.HostConfig, launcher OSLauncher, wd string, job *store.Job, stream LogStream, maxBytes int) (JobLogChunk, error) {
	if err := checkDeniedPaths(host, job, wd); err != nil {
		return JobLogChunk{}, err
	}
	reader, ok := launcher.(logTailer)
	if !ok {
		return JobLogChunk{}, nil
	}
	if stream != LogStreamStdout || !isClaudeAgent(job.Agent) {
		return reader.readJobLog(ctx, host, wd, job, stream, maxBytes)
	}
	// Read more than asked for: the rendered text is much shorter than the events.
	chunk, err := reader.readJobLog(ctx, host, wd, job, stream, max(maxBytes, claudeLiveReadBytes))
	if err != nil || !chunk.Available {
		return chunk, err
	}
	content, ok := renderClaudeStream(chunk.Content, chunk.Truncated)
	if !ok {
		content = stripClaudeFragment(chunk.Content)
	}
	chunk.Content = trimLogTailUTF8(content, maxBytes)
	chunk.Truncated = chunk.Truncated || len(chunk.Content) < len(content)
	return chunk, nil
}

func (l *linuxLauncher) readJobLog(ctx context.Context, host config.HostConfig, wd string, job *store.Job, stream LogStream, maxBytes int) (JobLogChunk, error) {
	if stream == LogStreamStderr {
		return JobLogChunk{}, nil
	}
	// The log of an attempt is attempts/<nonce>/agent.log (the link `current` is never
	// followed: this read refuses symbolic links). A run that began before launch fencing
	// kept its log in the run directory itself.
	var rels []string
	if job.ClaimedBy != "" {
		if attempt, err := linuxAttemptDir("", job); err == nil {
			rels = append(rels, attempt+"/"+logFileName)
		}
	}
	legacy, err := linuxRunDir("", job)
	if err != nil {
		return JobLogChunk{}, err
	}
	rels = append(rels, legacy+"/"+logFileName)
	var chunk JobLogChunk
	for _, rel := range rels {
		if chunk, err = l.readJobLogAt(ctx, host, wd, rel, maxBytes); err != nil || chunk.Available {
			return chunk, err
		}
	}
	return chunk, nil
}

func (l *linuxLauncher) readJobLogAt(ctx context.Context, host config.HostConfig, wd, rel string, maxBytes int) (JobLogChunk, error) {
	if isPathDenied(joinRemotePath(wd, rel), host.DenyPaths) {
		return JobLogChunk{}, ErrDeniedPath
	}
	parts := strings.Split(rel, "/")
	if isLocalTarget(l.transport, host) {
		if chunk, err, supported := readLocalJobLog(ctx, wd, parts, maxBytes); supported {
			return chunk, err
		}
	}
	res, err := l.transport.Run(ctx, host, linuxNoFollowReadScript(wd, parts, int64(maxBytes), linuxNoFollowOptions{tail: true}))
	if err != nil {
		return JobLogChunk{}, err
	}
	if res.ExitCode != 0 {
		return JobLogChunk{}, fmt.Errorf("remote log read failed (exit %d)", res.ExitCode)
	}
	return parseLinuxJobLog(res.Stdout, maxBytes)
}

func parseLinuxJobLog(stdout string, maxBytes int) (JobLogChunk, error) {
	header, data, _ := strings.Cut(stdout, "\n")
	switch strings.TrimSpace(header) {
	case "MISSING", "LINK", "DIR", "OTHER", "CHANGED":
		return JobLogChunk{State: remoteLogState(strings.TrimSpace(header))}, nil
	}
	fields := strings.Fields(header)
	end := strings.LastIndex(data, "\n"+noFollowEndMarker+" ")
	if len(fields) != 3 || fields[0] != "TAIL" || end < 0 || strings.TrimSpace(data[end+1:]) != noFollowEndMarker+" OK" {
		return JobLogChunk{}, fmt.Errorf("invalid remote log response")
	}
	size, sizeErr := strconv.ParseInt(fields[1], 10, 64)
	ns, timeErr := strconv.ParseInt(fields[2], 10, 64)
	if sizeErr != nil || timeErr != nil || size < 0 || end > maxBytes {
		return JobLogChunk{}, fmt.Errorf("invalid remote log metadata")
	}
	return makeJobLogChunk(data[:end], size, time.Unix(0, ns), maxBytes), nil
}

func (l *windowsLauncher) readJobLog(ctx context.Context, host config.HostConfig, wd string, job *store.Job, stream LogStream, maxBytes int) (JobLogChunk, error) {
	dir, err := windowsRunDir("", job)
	if err != nil {
		return JobLogChunk{}, err
	}
	filename := logFileName
	if stream == LogStreamStderr {
		filename = errLogFileName
	}
	rel := dir + `\` + filename
	if isPathDenied(joinWindowsPath(wd, rel), host.DenyPaths) {
		return JobLogChunk{}, ErrDeniedPath
	}
	probe := errLogFileName
	if isPathDenied(joinWindowsPath(wd, dir+`\`+probe), host.DenyPaths) {
		probe = ""
	}
	parts := strings.Split(rel, `\`)
	res, err := l.transport.Run(ctx, host, windowsTailCommand(wd, parts, maxBytes, probe))
	if err != nil {
		return JobLogChunk{}, err
	}
	if res.ExitCode != 0 {
		return JobLogChunk{}, fmt.Errorf("remote Windows log read failed (exit %d)", res.ExitCode)
	}
	return parseWindowsJobLog(res.Stdout, maxBytes)
}

func windowsTailCommand(wd string, parts []string, maxBytes int, probe string) string {
	items := make([]string, len(parts))
	for i, part := range parts {
		items[i] = psSafeExpr(part)
	}
	script := fmt.Sprintf("try { Add-Type -TypeDefinition %s -ErrorAction Stop; [QfNoFollow]::Read(%s, [string[]]@(%s), %d, $true, %s) } catch { exit 4 }",
		psSafeExpr(windowsNoFollowSource), psSafeExpr(normalizeWindowsPath(wd)), strings.Join(items, ", "), maxBytes, psSafeExpr(probe))
	return wrapPowerShellCommand(script)
}

func parseWindowsJobLog(stdout string, maxBytes int) (JobLogChunk, error) {
	fields := strings.SplitN(strings.TrimSpace(stdout), "|", 4)
	switch fields[0] {
	case "MISSING", "LINK", "DIR", "OTHER", "CHANGED":
		return JobLogChunk{State: remoteLogState(fields[0]), HasStderr: len(fields) == 2 && fields[1] == "true"}, nil
	}
	if len(fields) != 4 || fields[0] != "TAIL" || len(fields[3]) > base64.StdEncoding.EncodedLen(maxBytes) {
		return JobLogChunk{}, fmt.Errorf("invalid remote Windows log response")
	}
	size, sizeErr := strconv.ParseInt(fields[1], 10, 64)
	stderr, stderrErr := strconv.ParseBool(fields[2])
	data, dataErr := base64.StdEncoding.DecodeString(fields[3])
	if sizeErr != nil || stderrErr != nil || dataErr != nil || size < 0 || len(data) > maxBytes {
		return JobLogChunk{}, fmt.Errorf("invalid remote Windows log metadata")
	}
	chunk := makeJobLogChunk(string(data), size, time.Time{}, maxBytes)
	chunk.HasStderr = stderr
	return chunk, nil
}

func makeJobLogChunk(data string, size int64, modTime time.Time, maxBytes int) JobLogChunk {
	truncated := size > int64(maxBytes)
	if truncated {
		for len(data) > 0 && !utf8.RuneStart(data[0]) {
			data = data[1:]
		}
	}
	data = strings.ReplaceAll(strings.ReplaceAll(data, "\x00", ""), "\r\n", "\n")
	// Drop invalid bytes so UTF-8 normalization cannot expand the byte budget.
	data = strings.ToValidUTF8(data, "")
	return JobLogChunk{Available: true, Content: data, SizeBytes: size, Truncated: truncated, ModTime: modTime}
}
