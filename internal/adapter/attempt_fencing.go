package adapter

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// ErrFencingUnsupported is returned for a host whose launcher has no launch fencing.
var ErrFencingUnsupported = errors.New("adapter: launcher does not support launch fencing")

// AttemptProcess is a process that carries an attempt's nonce in its environment.
type AttemptProcess struct {
	PID       int
	StartTime string
}

// RevokeResult is what one revoke of an attempt found on the worker.
type RevokeResult struct {
	// Owner is the target of the attempt's owner link after the call: revoked or run.
	Owner string
	// Created is true when this call made the owner link, so the CLI of the attempt never starts.
	Created bool
	// Done and Stopped report the markers of the attempt directory.
	Done    bool
	Stopped bool
	// Processes carry the nonce in their environment (empty when none is alive).
	Processes []AttemptProcess
}

// AttemptFencer is implemented by adapters that can revoke an attempt on the worker.
type AttemptFencer interface {
	// RevokeAttempt makes sure the attempt `nonce` can never start its CLI, or reports that
	// it already did: it creates attempts/<nonce>/owner -> revoked unless the owner link
	// exists, and lists the processes that still carry the nonce.
	RevokeAttempt(ctx context.Context, job *store.Job, nonce string) (RevokeResult, error)
	// MarkStopped records that the attempt's CLI is no longer running.
	MarkStopped(ctx context.Context, job *store.Job, nonce string) error
	// RecordAttemptPID rewrites agent.pid of a running attempt whose record was lost.
	RecordAttemptPID(ctx context.Context, job *store.Job, nonce string, proc AttemptProcess) error
}

type attemptFencerLauncher interface {
	revokeAttempt(ctx context.Context, host config.HostConfig, job *store.Job, workdir, nonce string) (RevokeResult, error)
	markStopped(ctx context.Context, host config.HostConfig, job *store.Job, workdir, nonce string) error
	recordAttemptPID(ctx context.Context, host config.HostConfig, job *store.Job, workdir, nonce string, proc AttemptProcess) error
}

func (a *SSHAdapter) fencer(ctx context.Context, job *store.Job) (attemptFencerLauncher, config.HostConfig, string, error) {
	host, launcher, workdir, err := a.resolveTarget(ctx, job)
	if err != nil {
		return nil, host, "", err
	}
	if err := checkDeniedPaths(host, job, workdir); err != nil {
		return nil, host, "", err
	}
	f, ok := launcher.(attemptFencerLauncher)
	if !ok {
		return nil, host, "", ErrFencingUnsupported
	}
	return f, host, workdir, nil
}

// RevokeAttempt implements AttemptFencer.
func (a *SSHAdapter) RevokeAttempt(ctx context.Context, job *store.Job, nonce string) (RevokeResult, error) {
	f, host, workdir, err := a.fencer(ctx, job)
	if err != nil {
		return RevokeResult{}, err
	}
	return f.revokeAttempt(ctx, host, job, workdir, nonce)
}

// MarkStopped implements AttemptFencer.
func (a *SSHAdapter) MarkStopped(ctx context.Context, job *store.Job, nonce string) error {
	f, host, workdir, err := a.fencer(ctx, job)
	if err != nil {
		return err
	}
	return f.markStopped(ctx, host, job, workdir, nonce)
}

// RecordAttemptPID implements AttemptFencer.
func (a *SSHAdapter) RecordAttemptPID(ctx context.Context, job *store.Job, nonce string, proc AttemptProcess) error {
	f, host, workdir, err := a.fencer(ctx, job)
	if err != nil {
		return err
	}
	return f.recordAttemptPID(ctx, host, job, workdir, nonce, proc)
}

func attemptDirOf(workdir string, job *store.Job, nonce string) (string, error) {
	base, err := linuxBaseRunDir(workdir, job)
	if err != nil {
		return "", err
	}
	if !validNonce(nonce) {
		return "", fmt.Errorf("adapter: invalid launch nonce %q", nonce)
	}
	return joinRemotePath(joinRemotePath(base, attemptsDirName), nonce), nil
}

func validNonce(n string) bool {
	if n == "" || len(n) > 64 {
		return false
	}
	for _, c := range n {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

const revokeEndMarker = "REVOKE_END"

// linuxRevokeScript is the one command of the revoke: it takes the start right away from the
// attempt when nobody took it yet, and reports what is there.
func linuxRevokeScript(attemptDir, nonce string) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("%s", qfStartTimeFunc)
	line("qf_d=%s; qf_n=%s", shellPath(attemptDir), shellQuote(nonce))
	line(`mkdir -p "$qf_d" || { printf 'ERROR:mkdir\n'; exit 0; }`)
	line(`if ln -s revoked "$qf_d/owner" 2>/dev/null; then printf 'CREATED\n'; fi`)
	line(`qf_o=$(readlink "$qf_d/owner" 2>/dev/null) || qf_o=`)
	line(`printf 'OWNER:%%s\n' "$qf_o"`)
	// A revoked attempt never starts its CLI: it is stopped.
	line(`if [ "$qf_o" = revoked ]; then : > "$qf_d/stopped" 2>/dev/null; fi`)
	line(`[ -e "$qf_d/done" ] && printf 'DONE\n'`)
	line(`[ -e "$qf_d/stopped" ] && printf 'STOPPED\n'`)
	line(`for qf_p in /proc/[0-9]*; do`)
	line(`qf_pid=${qf_p#/proc/}`)
	line(`LC_ALL=C tr '\000' '\n' < "$qf_p/environ" 2>/dev/null | grep -F -x -q -e "%s=$qf_n" || continue`, launchNonceEnvVar)
	line(`qf_st=$(qf_stt "$qf_pid") || continue`)
	line(`printf 'PROC:%%s:%%s\n' "$qf_pid" "$qf_st"`)
	line(`done`)
	line(`printf '%s\n'`, revokeEndMarker)
	return "sh -c " + shellQuote(b.String())
}

func parseRevokeOutput(out string) (RevokeResult, error) {
	var r RevokeResult
	ended := false
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case l == "CREATED":
			r.Created = true
		case strings.HasPrefix(l, "OWNER:"):
			r.Owner = strings.TrimPrefix(l, "OWNER:")
		case l == "DONE":
			r.Done = true
		case l == "STOPPED":
			r.Stopped = true
		case strings.HasPrefix(l, "PROC:"):
			parts := strings.Split(l, ":")
			if len(parts) != 3 {
				return RevokeResult{}, fmt.Errorf("revoke: bad process line %q", l)
			}
			pid, err := strconv.Atoi(parts[1])
			if err != nil || pid <= 0 {
				return RevokeResult{}, fmt.Errorf("revoke: bad pid in %q", l)
			}
			r.Processes = append(r.Processes, AttemptProcess{PID: pid, StartTime: parts[2]})
		case strings.HasPrefix(l, "ERROR:"):
			return RevokeResult{}, fmt.Errorf("revoke: %s", strings.TrimPrefix(l, "ERROR:"))
		case l == revokeEndMarker:
			ended = true
		}
	}
	if !ended {
		return RevokeResult{}, fmt.Errorf("revoke: incomplete output %q", out)
	}
	if r.Owner != ownerRun && r.Owner != ownerRevoked {
		return RevokeResult{}, fmt.Errorf("revoke: unexpected owner %q", r.Owner)
	}
	return r, nil
}

func (l *linuxLauncher) revokeAttempt(ctx context.Context, host config.HostConfig, job *store.Job, workdir, nonce string) (RevokeResult, error) {
	dir, err := attemptDirOf(workdir, job, nonce)
	if err != nil {
		return RevokeResult{}, err
	}
	res, err := l.transport.Run(ctx, host, linuxRevokeScript(dir, nonce))
	if err != nil {
		return RevokeResult{}, fmt.Errorf("revoke attempt: %w", err)
	}
	if res.ExitCode != 0 {
		return RevokeResult{}, fmt.Errorf("revoke attempt failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return parseRevokeOutput(res.Stdout)
}

func (l *linuxLauncher) markStopped(ctx context.Context, host config.HostConfig, job *store.Job, workdir, nonce string) error {
	dir, err := attemptDirOf(workdir, job, nonce)
	if err != nil {
		return err
	}
	res, err := l.transport.Run(ctx, host, fmt.Sprintf(": > %s", shellPath(joinRemotePath(dir, stoppedFileName))))
	if err != nil {
		return fmt.Errorf("mark attempt stopped: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("mark attempt stopped failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (l *linuxLauncher) recordAttemptPID(ctx context.Context, host config.HostConfig, job *store.Job, workdir, nonce string, proc AttemptProcess) error {
	dir, err := attemptDirOf(workdir, job, nonce)
	if err != nil {
		return err
	}
	if proc.PID <= 0 || strings.Trim(proc.StartTime, "0123456789") != "" {
		return fmt.Errorf("adapter: invalid process %+v", proc)
	}
	res, err := l.transport.Run(ctx, host, fmt.Sprintf("printf '%%d %%s\\n' %d %s > %s",
		proc.PID, shellQuote(proc.StartTime), shellPath(joinRemotePath(dir, pidFileName))))
	if err != nil {
		return fmt.Errorf("record attempt pid: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("record attempt pid failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}
