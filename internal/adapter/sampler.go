package adapter

// The session sampler of run.sh (Issue #177, stage 5). A CLI that is killed together with
// run.sh never reaches the post-run session capture, so a small background loop watches for
// the session ID while the CLI runs and writes it to agent.session.cand. The loop stops as
// soon as it has seen the ID, and whenever its run.sh is gone.

import (
	"fmt"
	"path"
	"strings"
)

const (
	sessionCandFileName    = "agent.session.cand"
	sessionCandTmpFileName = "agent.session.cand.tmp"

	// samplerMaxSeconds bounds the lifetime of one sampler: a CLI that has not shown its
	// session ID in 10 minutes will not show it later.
	samplerMaxSeconds = 600
)

// sessionUUIDGlob is sessionUUIDPattern as a case pattern.
func sessionUUIDGlob() string {
	h := "[0-9A-Fa-f]"
	rep := func(n int) string { return strings.Repeat(h, n) }
	return rep(8) + "-" + rep(4) + "-" + rep(4) + "-" + rep(4) + "-" + rep(12)
}

// samplerEnabled says whether run.sh of plan starts a sampler.
func samplerEnabled(driver AgentDriver, plan runPlan, capture []string) bool {
	return plan.fenced && len(capture) > 0 && driver.SessionCapture != ""
}

// samplerPreamble defines the variables the sampler reads and the start and stop helpers.
func samplerPreamble(driver AgentDriver, plan runPlan, runDir string) []string {
	proc := "/proc"
	if plan.procRoot != "" {
		proc = plan.procRoot
	}
	max := samplerMaxSeconds
	if plan.samplerMax > 0 {
		max = plan.samplerMax
	}
	file := func(name string) string { return fleetShellPath(joinRemotePath(runDir, name)) }
	lines := []string{
		qfStartTimeFunc,
		`qf_t0=$(qf_stt $$) || qf_t0=`,
		`qf_rs=$$`,
		`qf_me=`,
		`qf_sp=`,
		"qf_proc=" + shellQuote(proc),
		"qf_nonce=" + shellQuote(plan.claim),
		"qf_cmd=" + shellQuote(path.Base(driver.ResolveBaseCommand())),
		"qf_dir=" + fleetShellPath(runDir),
		"qf_log=" + file(logFileName),
		"qf_startf=" + file(startFileName),
		"qf_cand=" + file(sessionCandFileName),
		"qf_cand_tmp=" + file(sessionCandTmpFileName),
		fmt.Sprintf("qf_max=%d", max),
	}
	lines = append(lines, samplerFunctions(driver)...)
	lines = append(lines,
		// stdout and stderr go to /dev/null so a held ssh pipe cannot keep a connection open; a
		// background command of a non-interactive sh reads /dev/null as its stdin.
		// A previous observation never leaks into a new invocation of the CLI.
		`qf_sampler_start() { rm -f "$qf_cand" "$qf_cand_tmp"; qf_sp=; if [ -n "$qf_t0" ]; then qf_sampler >/dev/null 2>&1 & qf_sp=$!; fi; }`,
		`qf_sampler_stop() { if [ -n "$qf_sp" ]; then kill "$qf_sp" 2>/dev/null; wait "$qf_sp" 2>/dev/null; fi; qf_sp=; }`,
	)
	return lines
}

// samplerFunctions defines qf_sweep (what one observation looks at) and qf_sampler (the loop).
func samplerFunctions(driver AgentDriver) []string {
	uuid := sessionUUIDGlob()
	var sweep []string
	switch driver.SessionCapture {
	case sessionCaptureAgy:
		sweep = agySweep(driver, uuid)
	case sessionCaptureCodex:
		sweep = []string{
			`qf_sweep() {`,
			`qf_found=`,
			`qf_c=$(tr -d '\r' < "$qf_log" 2>/dev/null | head -n 40 | sed -n 's/^session id: //p' | head -n 1)`,
			`case "$qf_c" in ` + uuid + `) qf_found=$qf_c ;; esac`,
			`}`,
		}
	case sessionCaptureClaude:
		sweep = claudeSweep(driver)
	}
	loop := []string{
		`qf_sampler() {`,
		`qf_skip=`,
		`qf_t_start=$(date +%s)`,
	}
	if driver.SessionCapture == sessionCaptureAgy {
		// The physical conversation directory is looked up once, not by every sweep.
		d := agyConversationDir(driver)
		loop = append(loop, `qf_cd=$(cd `+d+` 2>/dev/null && pwd -P) || qf_cd=`+d)
	}
	loop = append(loop,
		`if [ -z "${qf_me:-}" ]; then read -r qf_me_st < /proc/self/stat || return 0; qf_me=${qf_me_st%% *}; fi`,
		`while :; do`,
		// The sampler lives only as long as its run.sh: same pid and same start time.
		`read -r qf_pst < "$qf_proc/$qf_rs/stat" || return 0`,
		`qf_pst=${qf_pst##*) }`,
		`set -- $qf_pst`,
		`[ "$#" -ge 20 ] || return 0`,
		`shift 19`,
		`[ "$1" = "$qf_t0" ] || return 0`,
		`if [ -e "$qf_dir/`+exitFileName+`" ] || [ -e "$qf_dir/`+doneFileName+`" ]; then return 0; fi`,
		`qf_now=$(date +%s)`,
		`if [ $((qf_now - qf_t_start)) -ge "$qf_max" ]; then return 0; fi`,
		`qf_sweep`,
		`if [ -n "$qf_found" ]; then`,
		`if printf '%s %s\n' "$qf_nonce" "$qf_found" > "$qf_cand_tmp" && mv -f "$qf_cand_tmp" "$qf_cand"; then :; else rm -f "$qf_cand_tmp"; fi`,
		`return 0`,
		`fi`,
		`if [ $((qf_now - qf_t_start)) -lt 30 ]; then sleep 0.5; else sleep 2; fi`,
		`done`,
		`}`,
	)
	return append(sweep, loop...)
}

// agySweep looks for the conversation database of the CLI process itself: a process that
// carries the launch nonce, whose argv[0] or argv[1] is the CLI command, and that holds
// <conversations>/<UUID>.db open. Descendants (tool runs) inherit the nonce but not the
// database, and are told apart by their argv as well.
func agySweep(driver AgentDriver, uuid string) []string {
	return []string{
		`qf_sweep() {`,
		`qf_found=`,
		`qf_uu=`,
		`qf_nu=0`,
		`qf_nl='`,
		`'`,
		`for qf_p in "$qf_proc"/[0-9]*; do`,
		`qf_pid=${qf_p##*/}`,
		// run.sh and the sampler itself carry the nonce but are not the CLI.
		`if [ "$qf_pid" = "$qf_rs" ] || [ "$qf_pid" = "$qf_me" ]; then continue; fi`,
		`read -r qf_st < "$qf_p/stat" || continue`,
		`qf_comm=${qf_st#*(}`,
		`qf_comm=${qf_comm%)*}`,
		`qf_st=${qf_st##*) }`,
		`set -- $qf_st`,
		`[ "$#" -ge 20 ] || continue`,
		`shift 19`,
		`qf_s1=$1`,
		// Everything that started before run.sh is not ours; no process is needed to know it.
		`if [ "$qf_s1" -lt "$qf_t0" ]; then continue; fi`,
		`qf_key="$qf_pid:$qf_s1:$qf_comm"`,
		`case " $qf_skip " in *" $qf_key "*) continue ;; esac`,
		`if tr '\000' '\n' < "$qf_p/environ" 2>/dev/null | grep -F -x -q "QF_LAUNCH_NONCE=$qf_nonce"; then :; else qf_skip="$qf_skip $qf_key"; continue; fi`,
		`qf_argv=$(tr '\000' '\n' < "$qf_p/cmdline" 2>/dev/null | head -n 2)`,
		`qf_a0=${qf_argv%%"$qf_nl"*}`,
		`qf_a1=${qf_argv#*"$qf_nl"}`,
		`if [ "${qf_a0##*/}" = "$qf_cmd" ] || [ "${qf_a1##*/}" = "$qf_cmd" ]; then :; else qf_skip="$qf_skip $qf_key"; continue; fi`,
		`qf_fds=$(ls -l "$qf_p/fd" 2>/dev/null | sed -n 's/.* -> //p')`,
		`qf_pu=`,
		`while IFS= read -r qf_l; do`,
		`[ "${qf_l%/*}" = "$qf_cd" ] || continue`,
		`qf_u=${qf_l##*/}`,
		`case "$qf_u" in *.db) ;; *) continue ;; esac`,
		`qf_u=${qf_u%.db}`,
		`case "$qf_u" in ` + uuid + `) qf_pu="$qf_pu $qf_u" ;; esac`,
		`done <<QF_FD_EOF`,
		`$qf_fds`,
		`QF_FD_EOF`,
		// The process may have exited and its PID been reused while its fds were read.
		`read -r qf_st2 < "$qf_p/stat" || continue`,
		`qf_st2=${qf_st2##*) }`,
		`set -- $qf_st2`,
		`[ "$#" -ge 20 ] || continue`,
		`shift 19`,
		`[ "$1" = "$qf_s1" ] || continue`,
		`for qf_u in $qf_pu; do`,
		`case " $qf_uu " in *" $qf_u "*) ;; *) qf_uu="$qf_uu $qf_u"; qf_nu=$((qf_nu + 1)) ;; esac`,
		`done`,
		`done`,
		// The first sweep that sees a conversation decides: one is the main conversation, more
		// than one cannot be told apart (a sub-agent opened in the same interval).
		`if [ "$qf_nu" -eq 1 ]; then qf_found=${qf_uu# }; elif [ "$qf_nu" -gt 1 ]; then qf_found=-; fi`,
		`}`,
	}
}

// claudeSweep is the transcript scan of the post-run capture, run while the CLI is alive.
func claudeSweep(driver AgentDriver) []string {
	lines := []string{`qf_sweep() {`, `qf_found=`}
	lines = append(lines, claudeScanLines(claudeGlob(driver), "$qf_startf")...)
	lines = append(lines,
		`if [ "$qf_n" -gt 1 ]; then qf_found=-; fi`,
		`}`)
	return lines
}

// agyConversationDir is the shell expression of the directory holding agy's conversation
// databases (the directory part of a configured session_log_glob).
func agyConversationDir(driver AgentDriver) string {
	if g := strings.TrimSpace(driver.SessionLogGlob); g != "" {
		dir := path.Dir(g)
		if rest, ok := strings.CutPrefix(dir, "~/"); ok {
			return `"$HOME"/` + rest
		}
		return shellQuote(dir)
	}
	return `"$HOME"/.gemini/antigravity-cli/conversations`
}
