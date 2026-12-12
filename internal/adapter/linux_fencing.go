package adapter

// Launch fencing of the Linux launcher (Issue #177, docs/22): every attempt owns the
// directory <run dir>/attempts/<nonce>, and an `owner` symlink in it decides, atomically,
// whether that attempt's run.sh may start the agent CLI.

import (
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	attemptsDirName   = "attempts"
	currentLinkName   = "current"
	ownerFileName     = "owner"
	doneFileName      = "done"
	stoppedFileName   = "stopped"
	revokedAckName    = "revoked-ack"
	ownerRun          = "run"
	ownerRevoked      = "revoked"
	launchNonceEnvVar = "QF_LAUNCH_NONCE"

	stageOK      = "STAGE_OK"
	stageBlocked = "STAGE_BLOCKED:"
)

// linuxBaseRunDir is the per-job run directory shared by the attempts of the job.
func linuxBaseRunDir(workdir string, job *store.Job) (string, error) {
	if job == nil {
		return "", ErrNilJob
	}
	if job.ID <= 0 {
		return "", fmt.Errorf("adapter: job id must be positive")
	}
	return joinRemotePath(workdir, fmt.Sprintf("%s/%d", runArtifactsRunsRel, job.ID)), nil
}

// linuxAttemptDir is where the attempt of job's current claim keeps its files.
func linuxAttemptDir(workdir string, job *store.Job) (string, error) {
	base, err := linuxBaseRunDir(workdir, job)
	if err != nil {
		return "", err
	}
	return joinRemotePath(joinRemotePath(base, attemptsDirName), claimDigest(job)), nil
}

// qfStartTimeFunc defines qf_stt PID, which prints the start time (field 22 of
// /proc/PID/stat, in clock ticks since boot) of a process. The command name (field 2) may
// hold spaces and parentheses, so fields are counted after the last ")". This function and
// procStatStartTime are the only two places that parse the stat line.
const qfStartTimeFunc = `qf_stt() { qf_s=$(cat "/proc/$1/stat" 2>/dev/null) || return 1; qf_s=${qf_s##*) }; set -- $qf_s; [ "$#" -ge 20 ] || return 1; shift 19; printf '%s' "$1"; }`

// procStatStartTime is the Go counterpart of qf_stt for a stat line.
func procStatStartTime(stat string) (string, bool) {
	i := strings.LastIndex(stat, ") ")
	if i < 0 {
		return "", false
	}
	f := strings.Fields(stat[i+2:])
	if len(f) < 20 {
		return "", false
	}
	return f[19], true
}

// appendLogRedirect makes the agent command append to its log, so the launch header run.sh
// writes stays the first line of agent.log.
func appendLogRedirect(cmd, logFile string) string {
	suffix := " > " + fleetShellPath(logFile) + " 2>&1"
	if strings.HasSuffix(cmd, suffix) {
		return strings.TrimSuffix(cmd, suffix) + " >> " + fleetShellPath(logFile) + " 2>&1"
	}
	return cmd
}

// linuxFencedStageScript stages one attempt: it refuses to touch the workdir while another
// attempt of the job may still start or run the agent (rules 1-5 of the exclusion), then
// creates this attempt's directory and writes prompt.txt and run.sh into it.
func linuxFencedStageScript(workdir, baseDir, attemptDir, nonce string, operatorStopped []string, prep, promptB64, scriptB64 string) string {
	attempts := joinRemotePath(baseDir, attemptsDirName)
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("qf_nonce=%s", shellQuote(nonce))
	line("qf_att=%s", shellPath(attempts))
	line("qf_op=%s", shellQuote(" "+strings.Join(operatorStopped, " ")+" "))
	line("mkdir -p %s \"$qf_att\" || exit 1", shellPath(workdir))
	line(`qf_blocked=`)
	line(`for qf_x in "$qf_att"/*; do`)
	line(`[ -d "$qf_x" ] || continue`)
	line(`qf_n=${qf_x##*/}`)
	line(`[ "$qf_n" = "$qf_nonce" ] && continue`)
	line(`qf_o=$(readlink "$qf_x/owner" 2>/dev/null) || qf_o=`)
	// Rule 1: an attempt that never took the start right is revoked for good.
	line(`if [ -z "$qf_o" ]; then`)
	line(`if ln -s revoked "$qf_x/owner" 2>/dev/null; then : > "$qf_x/stopped" 2>/dev/null; continue; fi`)
	line(`qf_o=$(readlink "$qf_x/owner" 2>/dev/null) || qf_o=`)
	line(`fi`)
	line(`case "$qf_o" in`)
	line(`revoked) continue ;;`)
	line(`run)`)
	line(`if [ -e "$qf_x/done" ] || [ -e "$qf_x/stopped" ] || [ -e "$qf_x/agent.exit" ]; then continue; fi`)
	// Rule 4': the operator declared this attempt stopped.
	line(`case "$qf_op" in *" $qf_n "*) if : > "$qf_x/stopped"; then continue; fi ;; esac`)
	line(`qf_blocked="$qf_n:run_not_finished"; break ;;`)
	line(`*) qf_blocked="$qf_n:unreadable_owner"; break ;;`)
	line(`esac`)
	line(`done`)
	// Rule 5: an attempt written by a build without fencing, still running.
	line(`if [ -z "$qf_blocked" ]; then`)
	line(`for qf_f in %s %s/attempt-*/agent.pid; do`, shellPath(joinRemotePath(baseDir, pidFileName)), shellPath(baseDir))
	line(`[ -f "$qf_f" ] || continue`)
	line(`qf_d=${qf_f%%/agent.pid}`)
	line(`[ -f "$qf_d/agent.exit" ] && continue`)
	line(`qf_p=; read -r qf_p _ < "$qf_f" 2>/dev/null`)
	line(`case "$qf_p" in ''|*[!0-9]*) continue ;; esac`)
	line(`if kill -0 "$qf_p" 2>/dev/null; then qf_blocked="legacy:legacy_attempt_running"; break; fi`)
	line(`done`)
	line(`fi`)
	line(`if [ -n "$qf_blocked" ]; then printf '%s%%s\n' "$qf_blocked"; exit 0; fi`, stageBlocked)
	if prep != "" {
		line("%s || exit 1", prep)
	}
	line(`mkdir %s 2>/dev/null || { printf '%s%%s:attempt_dir_exists\n' "$qf_nonce"; exit 0; }`, shellPath(attemptDir), stageBlocked)
	line(`printf '%%s' %s | base64 -d > %s || exit 1`, shellQuote(promptB64), shellPath(joinRemotePath(attemptDir, promptFileName)))
	line(`printf '%%s' %s | base64 -d > %s || exit 1`, shellQuote(scriptB64), shellPath(joinRemotePath(attemptDir, runScriptName)))
	line(`chmod 700 %s || exit 1`, shellPath(joinRemotePath(attemptDir, runScriptName)))
	line(`ln -sfn %s %s 2>/dev/null || true`, shellQuote(attemptsDirName+"/"+nonce), shellPath(joinRemotePath(baseDir, currentLinkName)))
	line(`printf '%s\n'`, stageOK)
	return "sh -c " + shellQuote(b.String())
}

// linuxFencedDetachCommand detaches run.sh with the nonce in its exec-time environment and
// records "<pid> <starttime>" in agent.pid. Only the pid goes to stdout.
func linuxFencedDetachCommand(nonce, runShPath, pidPath string) string {
	return fmt.Sprintf(
		"%s; %s=%s setsid nohup sh %s >/dev/null 2>&1 </dev/null & pid=$!; "+
			"st=$(qf_stt \"$pid\") || st=; "+
			"if [ -n \"$st\" ]; then printf '%%d %%s\\n' \"$pid\" \"$st\" > %s; else printf '%%d\\n' \"$pid\" > %s; fi; "+
			"printf '%%d\\n' \"$pid\"",
		qfStartTimeFunc, launchNonceEnvVar, shellQuote(nonce), shellPath(runShPath), shellPath(pidPath), shellPath(pidPath))
}

// linuxStatusScript classifies the run of an attempt. attemptDir is used when it exists;
// otherwise legacyDir (a run that began before launch fencing) with the old rules.
//
// Output: EXITED:<code> | RUNNING:<pid>[:pid_unverified] | MISSING:<detail>.
func linuxStatusScript(attemptDir, legacyDir, nonce string) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("%s", qfStartTimeFunc)
	line("qf_d=%s; qf_n=%s", shellPath(attemptDir), shellQuote(nonce))
	line(`if [ ! -d "$qf_d" ]; then qf_d=%s; qf_n=; fi`, shellPath(legacyDir))
	line(`if [ -f "$qf_d/agent.exit" ]; then`)
	line(`if { printf 'EXITED:'; cat; } 2>/dev/null < "$qf_d/agent.exit"; then :; else printf 'MISSING:unreadable_exit_file\n'; fi`)
	line(`elif [ -f "$qf_d/agent.pid" ]; then`)
	line(`if raw="$(LC_ALL=C tr '\000' '?' 2>/dev/null < "$qf_d/agent.pid")"; then`)
	line(`qf_nl=$(printf '\nx'); qf_nl=${qf_nl%%x}`)
	line(`set -f; IFS=$(printf ' \t\r\nx'); IFS=${IFS%%x}; set -- $raw`)
	// One line: "<pid>" or "<pid> <starttime>" separated by a single space.
	line(`if [ "$#" -lt 1 ] || [ "$#" -gt 2 ] || { [ "$#" -eq 2 ] && [ "$raw" != "$1 $2" ]; } || [ "$raw" != "${raw%%%%"$qf_nl"*}" ]; then printf 'MISSING:invalid_pid:%%s\n' "$*"`)
	line(`else pid="$1"; st="${2:-}"`)
	line(`case "$pid" in ''|0*|*[!0123456789]*|??????????*) printf 'MISSING:invalid_pid:%%s\n' "$pid" ;;`)
	line(`*) case "$st" in *[!0123456789]*) printf 'MISSING:invalid_pid:%%s\n' "$*" ;;`)
	line(`*) if [ -n "$st" ]; then`)
	line(`if cur=$(qf_stt "$pid"); then`)
	line(`if [ "$cur" != "$st" ]; then printf 'MISSING:pid_dead:%%s\n' "$pid"`)
	line(`elif [ -n "$qf_n" ] && qf_env=$(LC_ALL=C tr '\000' '\n' < "/proc/$pid/environ" 2>/dev/null); then`)
	line(`if printf '%%s\n' "$qf_env" | grep -F -x -q -e "%s=$qf_n"; then printf 'RUNNING:%%s\n' "$pid"; else printf 'MISSING:pid_mismatch:%%s\n' "$pid"; fi`, launchNonceEnvVar)
	line(`else printf 'RUNNING:%%s\n' "$pid"; fi`)
	line(`elif [ -r /proc/self/stat ]; then printf 'MISSING:pid_dead:%%s\n' "$pid"`)
	line(`elif [ "$pid" -gt 0 ] && kill -0 "$pid" 2>/dev/null; then printf 'RUNNING:%%s:pid_unverified\n' "$pid"`)
	line(`else printf 'MISSING:pid_dead:%%s\n' "$pid"; fi`)
	line(`else`)
	line(`if [ "$pid" -gt 0 ] && kill -0 "$pid" 2>/dev/null; then if [ -n "$qf_n" ]; then printf 'RUNNING:%%s:pid_unverified\n' "$pid"; else printf 'RUNNING:%%s\n' "$pid"; fi`)
	line(`else printf 'MISSING:pid_dead:%%s\n' "$pid"; fi`)
	line(`fi ;; esac ;; esac`)
	line(`fi`)
	line(`else printf 'MISSING:unreadable_pid_file\n'; fi`)
	line(`else printf 'MISSING:no_files\n'; fi`)
	return "sh -c " + shellQuote(b.String())
}
