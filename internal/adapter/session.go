package adapter

// Session resume support of the Linux launcher (Issue #176): run.sh records what it ran
// (agent.launch) and the session ID of the run (agent.session), and CollectEvidence reads them.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// runPlan is what run.sh runs for one attempt.
type runPlan struct {
	claim   string // claimDigest of the attempt
	command string // resume or fresh invocation
	resume  bool
	// fallbackCommand is the fresh invocation run when the CLI rejects sessionID.
	// Empty disables the fallback.
	fallbackCommand string
	sessionID       string
	// pinned says whether the fresh invocation (command, or fallbackCommand on resume)
	// passes the model.
	pinned bool
	// fenced makes run.sh claim the owner marker of its attempt directory before it starts
	// the CLI, and mark the attempt done after it wrote agent.exit.
	fenced bool
	// procRoot and samplerMax are the test knobs of the session sampler (/proc and its
	// lifetime in seconds). Production leaves them zero.
	procRoot   string
	samplerMax int
	// expectedAccount is the account fingerprint of the session being resumed. When run.sh
	// computes another one it starts the fallback invocation instead of the resume.
	expectedAccount string
}

// BuildRunScript generates the POSIX shell wrapper script (run.sh) that sets per-host env vars,
// enters workdir, runs the agent command, atomically records the exit code to runDir/agent.exit, and exits.
// If runDir is empty, it defaults to workdir.
func BuildRunScript(workdir, runDir string, driver AgentDriver, launchCmd string) string {
	return buildRunScript(workdir, runDir, driver, runPlan{command: launchCmd})
}

func buildRunScript(workdir, runDir string, driver AgentDriver, plan runPlan) string {
	if strings.TrimSpace(runDir) == "" {
		runDir = workdir
	}
	file := func(name string) string { return fleetShellPath(joinRemotePath(runDir, name)) }
	logFile, exitFile, exitTmp := file(logFileName), file(exitFileName), file(exitTmpFileName)
	launchFile, launchTmp := file(launchFileName), file(launchTmpFileName)
	sessionFile, sessionTmp := file(sessionFileName), file(sessionTmpFileName)
	startFile := file(startFileName)

	pin := LaunchPinnedNo
	if plan.pinned {
		pin = LaunchPinnedYes
	}
	mode := LaunchModeFresh + " " + pin
	if plan.resume {
		mode = LaunchModeResume + " -"
	}

	capture := sessionCaptureScript(driver, logFile, startFile, plan.candidate(runDir))
	sampler := samplerEnabled(driver, plan, capture)
	// The account fingerprint is recorded for the runs of capturing drivers (fenced attempts).
	account := plan.fenced && len(capture) > 0
	lines := []string{"#!/bin/sh", "set -u", "qf_home=${HOME:?}"}
	lines = append(lines, formatEnvExports(driver.Env)...)
	lines = append(lines,
		fmt.Sprintf("cd %s || exit 1", fleetShellPath(workdir)),
		"qf_cwd_l=$PWD",
		"qf_cwd_p=$(pwd -P)",
	)
	if plan.fenced {
		// The start right is taken here, atomically. A fleet that revoked this attempt made
		// the link first, so a late run.sh never starts the CLI and leaves no agent.exit.
		lines = append(lines,
			"qf_a="+fleetShellPath(runDir),
			`if ln -s run "$qf_a/owner" 2>/dev/null; then :; else`,
			`echo 'quota-fleet: launch revoked; agent not started' >> "$qf_a/agent.log"`,
			`: > "$qf_a/revoked-ack"`,
			"exit 0",
			"fi",
			fmt.Sprintf("echo %s >> %s", shellQuote("quota-fleet: launch "+plan.claim), logFile),
		)
	}
	if account {
		lines = append(lines, accountFingerprintLines(driver)...)
	}
	if sampler {
		lines = append(lines, samplerPreamble(driver, plan, runDir)...)
	}
	lines = append(lines,
		fmt.Sprintf("rm -f %s %s %s %s %s %s", exitFile, exitTmp, launchFile, launchTmp, sessionFile, sessionTmp),
		// The launch record is written before each invocation; without it nothing is run.
		qfLaunchFunc(plan, launchTmp, launchFile, account),
	)
	// The first invocation: the resume of the plan, or its fresh command.
	first := []string{"true > " + startFile}
	if sampler {
		first = append(first, "qf_sampler_start")
	}
	first = append(first, plan.command, "rc=$?")
	if sampler {
		first = append(first, "qf_sampler_stop")
	}
	startFirst := func() []string {
		out := []string{"if qf_launch " + mode + "; then"}
		out = append(out, first...)
		return append(out, "else", "echo 'quota-fleet: cannot record launch provenance; agent not started' >> "+logFile, "rc=1", "fi")
	}
	switch {
	case plan.fallbackCommand == "":
		lines = append(lines, startFirst()...)
	case !plan.fenced:
		// The unfenced script of Issue #176, unchanged.
		lines = append(lines, startFirst()...)
		fallback := []string{
			fmt.Sprintf("if qf_launch %s %s; then", LaunchModeFallback, pin),
			fmt.Sprintf("mv -f %s %s", logFile, file(rejectedLogFileName)),
			"true > " + startFile,
			plan.fallbackCommand,
			"rc=$?",
			"fi",
		}
		lines = append(lines, fmt.Sprintf(`if [ "$rc" -eq 1 ] && [ -f %s ]; then`, startFile))
		lines = append(lines, rejectBlock(driver, plan.sessionID, logFile, fallback)...)
		lines = append(lines, "fi")
	default:
		// qf_fallback runs the fresh invocation instead of the resume: after the CLI rejected
		// the session ("rejected": its log is set aside) or before it was even started
		// because the account is not the session's (the log holds nothing yet).
		fb := []string{
			"qf_fallback() {",
			fmt.Sprintf("if qf_launch %s %s; then", LaunchModeFallback, pin),
			`if [ "${1:-}" = rejected ]; then`,
			fmt.Sprintf("mv -f %s %s", logFile, file(rejectedLogFileName)),
			// The log was moved aside; keep the launch header so the log still names its attempt.
			fmt.Sprintf("echo %s >> %s", shellQuote("quota-fleet: launch "+plan.claim), logFile),
			"fi",
			"true > " + startFile,
		}
		if sampler {
			// What the rejected invocation showed is not this run's session: start over.
			fb = append(fb, "qf_sampler_start")
		}
		fb = append(fb, plan.fallbackCommand, "rc=$?")
		if sampler {
			fb = append(fb, "qf_sampler_stop")
		}
		fb = append(fb, "else", "echo 'quota-fleet: cannot record launch provenance; agent not started' >> "+logFile, "rc=1", "fi", "}")
		lines = append(lines, fb...)
		rejected := []string{`if [ "$rc" -eq 1 ] && [ -f ` + startFile + ` ]; then`}
		rejected = append(rejected, rejectBlock(driver, plan.sessionID, logFile, []string{"qf_fallback rejected"})...)
		rejected = append(rejected, "fi")
		if plan.expectedAccount != "" && account {
			// Another account than the session's: the session cannot be resumed here.
			lines = append(lines, fmt.Sprintf(`if [ -n "$qf_acct" ] && [ "$qf_acct" != %s ]; then`, shellQuote(plan.expectedAccount)), "qf_fallback", "else")
			lines = append(lines, startFirst()...)
			lines = append(lines, rejected...)
			lines = append(lines, "fi")
		} else {
			lines = append(lines, startFirst()...)
			lines = append(lines, rejected...)
		}
	}
	if len(capture) > 0 {
		lines = append(lines, capture...)
		lines = append(lines,
			fmt.Sprintf(`if printf '%%s %%s\n' %s "$qf_sid" > %s && mv -f %s %s; then :; else rm -f %s %s; fi`,
				shellQuote(plan.claim), sessionTmp, sessionTmp, sessionFile, sessionFile, sessionTmp))
	}
	lines = append(lines,
		fmt.Sprintf("printf '%%d\\n' \"$rc\" > %s && mv %s %s", exitTmp, exitTmp, exitFile))
	if plan.fenced {
		lines = append(lines, "true > "+file(doneFileName))
	}
	lines = append(lines, "exit \"$rc\"")
	return strings.Join(lines, "\n") + "\n"
}

// rejectBlock wraps the fallback lines in the check that the CLI rejected the resumed
// session: one of the last ResumeRejectScanLines non-empty log lines is the prefix, then
// the session ID. One line emits exactly the script of Issue #176.
func rejectBlock(driver AgentDriver, sessionID, logFile string, fallback []string) []string {
	pattern := shellQuote(driver.ResumeRejectPrefix) + "*" + shellQuote(sessionID) + "*)"
	n := driver.ResumeRejectScanLines
	if n <= 1 {
		out := []string{
			fmt.Sprintf(`last=$(tr -d '\r' < %s | awk 'NF { l = $0 } END { print l }')`, logFile),
			`case "$last" in`,
			pattern,
		}
		out = append(out, fallback...)
		return append(out, ";;", "esac")
	}
	out := []string{
		fmt.Sprintf(`qf_rej=$(tr -d '\r' < %s | awk 'NF' | tail -n %d)`, logFile, n),
		"qf_hit=",
		"while IFS= read -r last; do",
		`case "$last" in`,
		pattern + " qf_hit=1 ;;",
		"esac",
		"done <<QF_REJ_EOF",
		"$qf_rej",
		"QF_REJ_EOF",
		`if [ -n "$qf_hit" ]; then`,
	}
	out = append(out, fallback...)
	return append(out, "fi")
}

// sessionCaptureScript sets $qf_sid to the session ID of the run, or "-". It runs in the
// agent's environment, so session files are looked up where the agent wrote them.
func sessionCaptureScript(driver AgentDriver, logFile, startFile string, cand candidateRef) []string {
	isUUID := "grep -E -x -q " + shellQuote(sessionUUIDPattern)
	switch driver.SessionCapture {
	case sessionCaptureAgy:
		glob := `"$HOME"/.gemini/antigravity-cli/conversations/*.db`
		if g := strings.TrimSpace(driver.SessionLogGlob); g != "" {
			if !config.ValidSessionLogGlob(g) {
				return nil
			}
			glob = g
			if rest, ok := strings.CutPrefix(g, "~/"); ok {
				glob = `"$HOME"/` + rest
			}
		}
		out := []string{
			// Primary: the CLI reports its conversation in the JSON of its last output line.
			fmt.Sprintf(`qf_last=$(tr -d '\r' < %s | awk 'NF { l = $0 } END { print l }')`, logFile),
			`qf_sid=$(printf '%s\n' "$qf_last" | sed -n 's/.*"conversation_id" *: *"\([^"]*\)".*/\1/p' | head -n 1)`,
			// A zero-turn ERROR run whose log carries the CLI's rejection of that very ID
			// (a rejected --conversation) names an ID that never became a conversation.
			// A zero-turn failure without it (a usage limit before the first turn) keeps
			// its ID: the conversation exists.
			fmt.Sprintf(`if [ -n "$qf_sid" ] && [ -n %s ]; then`, shellQuote(driver.ResumeRejectPrefix)),
			`if printf '%s\n' "$qf_last" | grep -E -q '"status" *: *"ERROR"' && printf '%s\n' "$qf_last" | grep -E -q '"num_turns" *: *0 *[,}]'; then`,
			fmt.Sprintf(`if tr -d '\r' < %s | grep -F -q -e %s"\"$qf_sid\""; then qf_sid=; fi`, logFile, shellQuote(driver.ResumeRejectPrefix)),
			`fi`,
			`fi`,
			`printf '%s\n' "$qf_sid" | ` + isUUID + ` || qf_sid=-`,
		}
		out = append(out, cand.agyLines(logFile)...)
		return append(out,
			// Fallback: exactly one conversation written since the CLI started. Another
			// conversation of the same account makes it ambiguous, so none is taken.
			`if [ "$qf_sid" = - ]; then`,
			`qf_n=0`,
			`for qf_f in `+glob+`; do`,
			`[ -f "$qf_f" ] || continue`,
			fmt.Sprintf(`[ -n "$(find "$qf_f" -newer %s 2>/dev/null)" ] || continue`, startFile),
			`qf_stem=${qf_f##*/}`,
			`qf_stem=${qf_stem%.db}`,
			`printf '%s\n' "$qf_stem" | `+isUUID+` || continue`,
			`qf_n=$((qf_n + 1))`,
			`qf_found=$qf_stem`,
			`done`,
			`if [ "$qf_n" -eq 1 ]; then qf_sid=$qf_found; fi`,
			`fi`,
		)
	case sessionCaptureCodex:
		out := []string{
			fmt.Sprintf(`qf_sid=$(tr -d '\r' < %s | head -n 40 | sed -n 's/^session id: //p' | head -n 1)`, logFile),
			fmt.Sprintf(`printf '%%s\n' "$qf_sid" | %s || qf_sid=-`, isUUID),
		}
		return append(out, cand.lines()...)
	case sessionCaptureClaude:
		glob := claudeGlob(driver)
		if glob == "" {
			return nil
		}
		out := []string{`qf_sid=-`}
		out = append(out, claudeScanLines(glob, startFile)...)
		// Two candidates cannot be told apart, so none is taken.
		out = append(out, `if [ "$qf_n" -eq 1 ]; then qf_sid=$qf_found; fi`)
		return append(out, cand.lines()...)
	}
	return nil
}

// shellPathList quotes the named files of dir for one transport command.
func shellPathList(dir string, names ...string) string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = shellPath(joinRemotePath(dir, name))
	}
	return strings.Join(out, " ")
}

// collectSessionRecords fills ev from agent.launch and agent.session. Records written by
// another attempt (the claim digest differs) are not used.
func (l *linuxLauncher) collectSessionRecords(ctx context.Context, host config.HostConfig, job *store.Job, runDir string, ev *Evidence) error {
	read := func(name string) (CommandResult, error) {
		p := shellPath(joinRemotePath(runDir, name))
		res, err := l.transport.Run(ctx, host, fmt.Sprintf("if [ -f %s ]; then cat < %s; else exit 42; fi", p, p))
		if err != nil {
			return res, fmt.Errorf("collect %s: %w", name, err)
		}
		return res, nil
	}
	res, err := read(launchFileName)
	if err != nil {
		return err
	}
	claim := claimDigest(job)
	ev.LaunchRecord = LaunchRecordInvalid
	switch {
	case res.ExitCode == 42:
		ev.LaunchRecord = LaunchRecordMissing
	case res.ExitCode == 0:
		f := strings.Fields(res.Stdout)
		acct := ""
		if len(f) == 4 {
			// The fourth field is the account fingerprint of the worker (stage 6): a record
			// of the earlier three-field form is as valid.
			var ok bool
			if acct, ok = strings.CutPrefix(f[3], "acct="); !ok {
				break
			}
			f = f[:3]
		}
		if len(f) != 3 || f[0] != claim {
			break
		}
		ev.AccountFP = acct
		fresh := (f[1] == LaunchModeFresh || f[1] == LaunchModeFallback) && (f[2] == LaunchPinnedYes || f[2] == LaunchPinnedNo)
		if !fresh && !(f[1] == LaunchModeResume && f[2] == "-") {
			break
		}
		ev.LaunchRecord, ev.LaunchMode = LaunchRecordOK, f[1]
		if fresh {
			ev.LaunchPinned = f[2]
		}
	}
	if ev.LaunchRecord != LaunchRecordOK {
		return nil
	}
	if ev.LaunchMode == LaunchModeFallback {
		p := shellPath(joinRemotePath(runDir, rejectedLogFileName))
		rej, err := l.transport.Run(ctx, host, fmt.Sprintf("if [ -f %s ]; then exit 0; else exit 42; fi", p))
		if err != nil {
			return fmt.Errorf("collect %s: %w", rejectedLogFileName, err)
		}
		ev.RejectedLog = rej.ExitCode == 0
	}
	res, err = read(sessionFileName)
	if err != nil {
		return err
	}
	switch res.ExitCode {
	case 0:
		if f := strings.Fields(res.Stdout); len(f) == 2 && f[0] == claim && sessionUUIDRe.MatchString(f[1]) {
			ev.SessionID = f[1]
		}
	case 42:
		// run.sh never recorded the session (it was killed with its CLI): what the sampler
		// had seen is all there is.
		res, err = read(sessionCandFileName)
		if err != nil {
			return err
		}
		if f := strings.Fields(res.Stdout); res.ExitCode == 0 && len(f) == 2 && f[0] == claim && sessionUUIDRe.MatchString(f[1]) {
			ev.SessionID, ev.SessionFromCandidate = f[1], true
		}
	}
	return nil
}

// agyJSONResponse returns the `response` text of agy's JSON output (`--output-format json`)
// from the last non-empty line of the log tail. Output without a usable response, or with
// an error field (which rate-limit detection must still see), is left as it is.
func agyJSONResponse(agent, tail string) (string, bool) {
	if a := strings.ToLower(strings.TrimSpace(agent)); a != "agy" && a != "gemini" {
		return "", false
	}
	lines := strings.Split(strings.TrimRight(tail, "\r\n \t"), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if !strings.HasPrefix(last, "{") {
		return "", false
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal([]byte(last), &doc) != nil {
		return "", false
	}
	if _, hasErr := doc["error"]; hasErr {
		return "", false
	}
	var resp string
	if json.Unmarshal(doc["response"], &resp) != nil || strings.TrimSpace(resp) == "" {
		return "", false
	}
	return strings.TrimSpace(resp), true
}

// claudeGlob is the shell glob of the transcripts of a claude run, or "" when the configured
// one is not valid.
func claudeGlob(driver AgentDriver) string {
	glob := `"${CLAUDE_CONFIG_DIR:-$HOME/.claude}"/projects/*/*.jsonl`
	if g := strings.TrimSpace(driver.SessionLogGlob); g != "" {
		if !config.ValidSessionLogGlob(g) {
			return ""
		}
		glob = g
		if rest, ok := strings.CutPrefix(g, "~/"); ok {
			glob = `"$HOME"/` + rest
		}
	}
	return glob
}

// claudeScanLines counts (qf_n) the transcripts written since startFile whose session ID and
// working directory are this run's; qf_found is the last of them.
func claudeScanLines(glob, startFile string) []string {
	return []string{
		// A cwd that JSON would escape cannot be compared literally.
		`case "$qf_cwd_l" in *'"'*|*'\'*|*[[:cntrl:]]*) qf_cwd_l= ;; esac`,
		`case "$qf_cwd_p" in *'"'*|*'\'*|*[[:cntrl:]]*) qf_cwd_p= ;; esac`,
		`qf_n=0`,
		`for qf_f in ` + glob + `; do`,
		`[ -f "$qf_f" ] || continue`,
		// A host keeps thousands of transcripts: drop older ones without a process each.
		fmt.Sprintf(`[ "$qf_f" -ot %s ] && continue`, startFile),
		fmt.Sprintf(`[ -n "$(find "$qf_f" -newer %s 2>/dev/null)" ] || continue`, startFile),
		`qf_stem=${qf_f##*/}`,
		`qf_stem=${qf_stem%.jsonl}`,
		`printf '%s\n' "$qf_stem" | grep -E -x -q ` + shellQuote(sessionUUIDPattern) + ` || continue`,
		`qf_head=$(head -c 65536 "$qf_f" 2>/dev/null | tr -d '\000')`,
		`case "$qf_head" in *"\"sessionId\":\"$qf_stem\""*) ;; *) continue ;; esac`,
		`qf_hit=`,
		`if [ -n "$qf_cwd_p" ]; then case "$qf_head" in *"\"cwd\":\"$qf_cwd_p\""*) qf_hit=1 ;; esac; fi`,
		`if [ -n "$qf_cwd_l" ]; then case "$qf_head" in *"\"cwd\":\"$qf_cwd_l\""*) qf_hit=1 ;; esac; fi`,
		`[ -n "$qf_hit" ] || continue`,
		`qf_n=$((qf_n + 1))`,
		`qf_found=$qf_stem`,
		`done`,
	}
}

// candidateRef is where the sampler of an attempt wrote its observation (agent.session.cand).
// The zero value (no sampler) adds nothing to the capture.
type candidateRef struct {
	file  string // shell-quoted path
	claim string
}

// candidate returns the reference for plan's attempt, or the zero value without a sampler.
func (p runPlan) candidate(runDir string) candidateRef {
	if !p.fenced {
		return candidateRef{}
	}
	return candidateRef{file: fleetShellPath(joinRemotePath(runDir, sessionCandFileName)), claim: p.claim}
}

// read sets $qf_cand to the UUID the sampler observed, or "-".
func (c candidateRef) read() []string {
	return []string{
		`qf_cand_id=-`,
		fmt.Sprintf(`if [ -f %s ] && read -r qf_cc qf_cu < %s && [ "$qf_cc" = %s ] && printf '%%s\n' "$qf_cu" | grep -E -x -q %s; then qf_cand_id=$qf_cu; fi`,
			c.file, c.file, shellQuote(c.claim), shellQuote(sessionUUIDPattern)),
	}
}

// lines make the observation the session of a run whose own capture found none.
func (c candidateRef) lines() []string {
	if c.file == "" {
		return nil
	}
	out := c.read()
	return append(out, `if [ "$qf_sid" = - ]; then qf_sid=$qf_cand_id; fi`)
}

// agyLines come after the primary capture of agy: the observation fills in a missing ID and
// is reported when it disagrees with the CLI's own.
func (c candidateRef) agyLines(logFile string) []string {
	if c.file == "" {
		return nil
	}
	out := c.read()
	return append(out,
		`if [ "$qf_sid" = - ]; then qf_sid=$qf_cand_id`,
		`elif [ "$qf_cand_id" != - ] && [ "$qf_cand_id" != "$qf_sid" ]; then`,
		fmt.Sprintf(`echo "quota-fleet: session candidate $qf_cand_id differs from reported $qf_sid" >> %s`, logFile),
		`fi`)
}

// qfLaunchFunc defines qf_launch, which writes the launch record (agent.launch) before each
// invocation. A capturing fenced run adds the account fingerprint as a fourth field.
func qfLaunchFunc(plan runPlan, launchTmp, launchFile string, account bool) string {
	if account {
		return fmt.Sprintf(`qf_launch() { printf '%%s %%s %%s acct=%%s\n' %s "$1" "$2" "$qf_acct" > %s && mv -f %s %s; }`,
			shellQuote(plan.claim), launchTmp, launchTmp, launchFile)
	}
	return fmt.Sprintf(`qf_launch() { printf '%%s %%s %%s\n' %s "$1" "$2" > %s && mv -f %s %s; }`,
		shellQuote(plan.claim), launchTmp, launchTmp, launchFile)
}

// accountStateDir is the shell expression of the directory the CLI keeps its login and
// conversations in.
func accountStateDir(driver AgentDriver) string {
	switch driver.SessionCapture {
	case sessionCaptureClaude:
		return `"${CLAUDE_CONFIG_DIR:-$HOME/.claude}"`
	case sessionCaptureCodex:
		return `"${CODEX_HOME:-$HOME/.codex}"`
	case sessionCaptureAgy:
		return agyConversationDir(driver)
	}
	return ""
}

// accountFingerprintLines set $qf_acct: a digest of the user, home and state directory of the
// worker account the CLI runs as. It is empty when sha256sum is missing (no comparison).
func accountFingerprintLines(driver AgentDriver) []string {
	return []string{
		`qf_acct=`,
		`if command -v sha256sum >/dev/null 2>&1; then`,
		`qf_sd=` + accountStateDir(driver),
		`qf_sdp=$(cd "$qf_sd" 2>/dev/null && pwd -P) || qf_sdp=$qf_sd`,
		`qf_acct=$(printf '%s|%s|%s' "$(id -u)" "$HOME" "$qf_sdp" | sha256sum | cut -c1-32)`,
		`fi`,
	}
}
